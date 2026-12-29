// Package signin lets an AI app connect to a vendor account on a person's
// behalf, for vendors that have no OAuth of their own.
//
// # The problem
//
// Claude and ChatGPT connect to an MCP server with OAuth: the person clicks
// "Connect", approves in a browser, and the app receives a token. Beds24 (and
// most of the hotel software this studio targets) has no OAuth. It has an API
// key, or an invite code that is swapped for one. Pasting that key into a
// chat window would be wrong for three reasons: the model would see it, it
// could not be limited or revoked per app, and the directories do not
// accept it.
//
// # What this package does about it
//
// It is a small OAuth 2.1 authorization server that sits between the two
// worlds. The person pastes the vendor credential once, on OUR page, in
// their own browser. We check it with the vendor, store it encrypted, and
// hand the app a token of OUR making. The app never sees the vendor
// credential, and the person can disconnect one app without touching any
// other.
//
// # The flow, step by step
//
//  1. The app calls the MCP endpoint with no token. The answer is 401 with a
//     pointer to a small JSON file ("protected resource metadata").
//  2. That file names this server as the place to sign in. The app reads a
//     second JSON file ("authorization server metadata") to learn our
//     addresses and abilities.
//  3. The app says who it is: either with a URL where its details are
//     published (a "client ID metadata document"), or by registering.
//  4. The app opens /authorize in the person's browser.
//  5. The person pastes the vendor credential and clicks Connect. We verify
//     it with the vendor and send the browser back to the app with a
//     one-time code.
//  6. The app swaps the code for an access token and a refresh token at
//     /token.
//  7. The app calls the MCP endpoint with the access token, and uses the
//     refresh token to get a new one when it runs out.
//
// The package is deliberately free of anything specific to one vendor. The
// vendor is plugged in through the Vendor interface, so the next connector
// (Smoobu, Clock PMS+) reuses this code unchanged.
//
// # Standards followed
//
// OAuth 2.1 (draft 13) with PKCE, RFC 8414 (server metadata), RFC 9728
// (protected resource metadata), RFC 8707 (resource indicators), RFC 9207
// (issuer in the response), RFC 7591 (dynamic registration), RFC 7009
// (revocation), and the OAuth Client ID Metadata Document draft, as required
// by the MCP authorization specification of 2025-11-25 and 2026-07-28.
package signin

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/time/rate"

	"github.com/sliproad/beds24-mcp/internal/secret"
	"github.com/sliproad/beds24-mcp/internal/store"
)

//go:embed pages/*.html
var pageFiles embed.FS

// Vendor is everything this package needs to know about the product behind
// the connector.
type Vendor interface {
	// Info returns the texts for the connect page.
	Info() VendorInfo

	// Connect checks what the person pasted with the vendor and turns it
	// into credentials worth storing.
	//
	// When the fault is the person's (wrong code, expired code, missing
	// permission), return a *UserError: its message is shown on the page.
	// Any other error is logged and the person sees a general message.
	Connect(ctx context.Context, pasted string) (Connection, error)

	// Disconnect tells the vendor to cancel credentials that are no longer
	// needed. It is called after the last app using an account disconnects.
	// It is best effort: a failure is logged and nothing else happens.
	Disconnect(ctx context.Context, credentials []byte) error
}

// VendorInfo holds the vendor-specific texts of the connect page.
type VendorInfo struct {
	// Name is the product's name, for example "Beds24".
	Name string
	// CredentialName is what the person pastes, in lower case, for example
	// "invite code".
	CredentialName string
	// Steps explain how to get the credential. They are shown as a numbered
	// list and may contain links.
	//
	// The type is template.HTML, which means "this text is trusted and is
	// not escaped". Only ever put constants written by the developer here,
	// never anything that came from a request or from the vendor.
	Steps []template.HTML
}

// Connection is the result of a successful Vendor.Connect.
type Connection struct {
	// VendorAccount is the vendor's own identifier for the account. It is
	// kept for log lines and never used to decide anything.
	VendorAccount string
	// Credentials is whatever the vendor code needs to call the vendor
	// later. This package does not look inside; it encrypts and stores it.
	Credentials []byte
	// Scopes lists which of the connector's permissions this credential can
	// back. A credential that may only read cannot be granted a write scope.
	Scopes []string
}

// UserError is an error whose message is safe and useful to show to the
// person on the connect page.
type UserError struct{ Message string }

func (e *UserError) Error() string { return e.Message }

// Scope is one permission an app can be granted.
type Scope struct {
	// Name is the technical name, for example "bookings:read".
	Name string
	// Description is shown on the connect page, completing the sentence
	// "This app will be able to …".
	Description string
}

// Options configures a Server. Fields without "optional" are required.
type Options struct {
	// Issuer is the public base address of this server, without a slash at
	// the end, for example "https://beds24.example.com". It identifies the
	// authorization server and must be exactly what apps find in the
	// protected resource metadata.
	Issuer string
	// Resource is the public address of the MCP endpoint, for example
	// "https://beds24.example.com/mcp". Tokens are issued for this address
	// only. It must be exactly the address a person types into Claude or
	// ChatGPT.
	Resource string

	// ServiceName is the connector's name on the pages.
	ServiceName string
	// Notice is a short line shown on every page, such as "Demo, not
	// production." Optional.
	Notice string
	// PrivacyURL and SupportEmail are shown in the page footer. Optional.
	PrivacyURL   string
	SupportEmail string

	// Scopes are the permissions this connector offers, most basic first.
	Scopes []Scope

	Store  *store.Store
	Keys   *secret.Keyring
	Vendor Vendor
	Logger *slog.Logger

	// Now is the clock. Optional; defaults to time.Now. Tests replace it.
	Now func() time.Time
	// Fetcher downloads client metadata documents. Optional; the default
	// refuses to connect to private network addresses (see safehttp.go).
	Fetcher *http.Client
	// ClientIP returns the address a request came from, for rate limiting.
	// Optional; the default uses the network address of the connection,
	// which is wrong behind a proxy. Behind Fly.io, read "Fly-Client-IP".
	ClientIP func(*http.Request) string

	// Lifetimes. All optional, with the defaults shown.
	AccessTokenTTL  time.Duration // 1 hour
	RefreshTokenTTL time.Duration // 30 days, counted from the last use
	CodeTTL         time.Duration // 2 minutes
	PageTTL         time.Duration // 15 minutes to complete the connect page
	RefreshGrace    time.Duration // 60 seconds; see store.RotateRefreshToken
}

// Server is the authorization server. Create one with New, mount it with
// Register, and protect the MCP endpoint with VerifyToken.
type Server struct {
	opts  Options
	pages *template.Template
	// csrf rejects form posts that come from another website. See
	// submitAuthorize.
	csrf    *http.CrossOriginProtection
	clients *documentCache

	// One rate limiter per kind of request that a stranger can trigger.
	registerLimit  *keyedLimiter
	authorizeLimit *keyedLimiter
	tokenLimit     *keyedLimiter
	fetchLimit     *keyedLimiter // downloads of client metadata documents
}

// New checks the options and returns a Server.
func New(opts Options) (*Server, error) {
	if err := checkPublicURL(opts.Issuer); err != nil {
		return nil, fmt.Errorf("signin: Issuer: %w", err)
	}
	if err := checkPublicURL(opts.Resource); err != nil {
		return nil, fmt.Errorf("signin: Resource: %w", err)
	}
	if strings.HasSuffix(opts.Issuer, "/") {
		return nil, errors.New("signin: Issuer must not end with a slash")
	}
	switch {
	case opts.Store == nil:
		return nil, errors.New("signin: Store is required")
	case opts.Keys == nil:
		return nil, errors.New("signin: Keys is required")
	case opts.Vendor == nil:
		return nil, errors.New("signin: Vendor is required")
	case opts.Logger == nil:
		return nil, errors.New("signin: Logger is required")
	case len(opts.Scopes) == 0:
		return nil, errors.New("signin: at least one Scope is required")
	case opts.ServiceName == "":
		return nil, errors.New("signin: ServiceName is required")
	}

	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Fetcher == nil {
		opts.Fetcher = newPublicOnlyClient(5 * time.Second)
	}
	if opts.ClientIP == nil {
		opts.ClientIP = remoteAddrIP
	}
	setDefault(&opts.AccessTokenTTL, time.Hour)
	setDefault(&opts.RefreshTokenTTL, 30*24*time.Hour)
	setDefault(&opts.CodeTTL, 2*time.Minute)
	setDefault(&opts.PageTTL, 15*time.Minute)
	setDefault(&opts.RefreshGrace, time.Minute)

	pages, err := template.ParseFS(pageFiles, "pages/*.html")
	if err != nil {
		return nil, fmt.Errorf("signin: loading pages: %w", err)
	}

	return &Server{
		opts:    opts,
		pages:   pages,
		csrf:    http.NewCrossOriginProtection(),
		clients: newDocumentCache(15*time.Minute, 256),
		// rate.Every(d) allows one request per d on average; the second
		// number is how many may arrive at once. These are generous for a
		// person and tight for a script.
		registerLimit:  newKeyedLimiter(rate.Every(6*time.Second), 10),
		authorizeLimit: newKeyedLimiter(rate.Every(6*time.Second), 8),
		tokenLimit:     newKeyedLimiter(rate.Every(time.Second), 30),
		fetchLimit:     newKeyedLimiter(rate.Every(6*time.Second), 10),
	}, nil
}

// Register mounts every endpoint of the authorization server on mux.
func (s *Server) Register(mux *http.ServeMux) {
	// Discovery: two small JSON files that tell an app where everything is.
	mux.Handle("/.well-known/oauth-authorization-server", s.api(http.MethodGet, s.handleServerMetadata))
	resourceMetadata := auth.ProtectedResourceMetadataHandler(s.resourceMetadata())
	for _, path := range s.resourceMetadataPaths() {
		mux.Handle(path, resourceMetadata)
	}

	// Registration, for apps that do not publish a metadata document.
	mux.Handle("/register", s.api(http.MethodPost, s.handleRegister))

	// The page the person sees. No cross-origin access: it is a web page for
	// a browser tab, not an API.
	mux.HandleFunc("/authorize", s.handleAuthorize)

	// Token exchange, refresh and revocation, called by the app itself.
	mux.Handle("/token", s.api(http.MethodPost, s.handleToken))
	mux.Handle("/revoke", s.api(http.MethodPost, s.handleRevoke))
}

// ResourceMetadataURL is the address of the protected resource metadata. The
// MCP endpoint sends it in the WWW-Authenticate header of a 401 response,
// which is how an app discovers that it has to sign in, and where.
func (s *Server) ResourceMetadataURL() string {
	paths := s.resourceMetadataPaths()
	return s.opts.Issuer + paths[0]
}

// resourceMetadataPaths returns where the protected resource metadata is
// served. RFC 9728 puts it under /.well-known/oauth-protected-resource
// followed by the path of the resource; apps try that address first and the
// bare one second, so both are served.
func (s *Server) resourceMetadataPaths() []string {
	const wellKnown = "/.well-known/oauth-protected-resource"
	paths := []string{wellKnown}
	if u, err := url.Parse(s.opts.Resource); err == nil {
		if path := strings.TrimSuffix(u.Path, "/"); path != "" {
			// Most specific first.
			paths = []string{wellKnown + path, wellKnown}
		}
	}
	return paths
}

func (s *Server) resourceMetadata() *oauthex.ProtectedResourceMetadata {
	return &oauthex.ProtectedResourceMetadata{
		Resource: s.opts.Resource,
		// Claude reads only the first entry, and ChatGPT requires it to
		// equal the "issuer" in the server metadata character for character.
		AuthorizationServers:   []string{s.opts.Issuer},
		ScopesSupported:        s.scopeNames(),
		BearerMethodsSupported: []string{"header"},
		ResourceName:           s.opts.ServiceName,
		ResourcePolicyURI:      s.opts.PrivacyURL,
	}
}

// scopeNames returns the names of all scopes this connector offers.
func (s *Server) scopeNames() []string {
	names := make([]string, len(s.opts.Scopes))
	for i, scope := range s.opts.Scopes {
		names[i] = scope.Name
	}
	return names
}

// api wraps an endpoint that programs call (as opposed to the page a person
// sees). It limits the endpoint to one HTTP method and adds the CORS headers
// that let browser-based apps, such as the MCP Inspector, call it from
// another origin.
//
// Allowing any origin is safe here because these endpoints do not use
// cookies: there is no logged-in browser session for another site to abuse.
// Every request must carry its own proof (a code with its PKCE secret, or a
// token).
func (s *Server) api(method string, handler http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", method+", OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version")
		h.Set("Access-Control-Max-Age", "600")

		switch r.Method {
		case http.MethodOptions:
			// A browser asks first whether it may call ("preflight").
			w.WriteHeader(http.StatusNoContent)
		case method:
			handler(w, r)
		case http.MethodHead:
			if method == http.MethodGet {
				handler(w, r)
				return
			}
			fallthrough
		default:
			h.Set("Allow", method+", OPTIONS")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
}

// checkPublicURL makes sure a configured address is one a browser will
// accept for OAuth: https, or plain http on this computer for development.
func checkPublicURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Host == "" {
		return fmt.Errorf("%q is not a full address", raw)
	}
	if u.Fragment != "" || u.RawQuery != "" {
		return fmt.Errorf("%q must not contain a query or a fragment", raw)
	}
	if u.Scheme == "https" || (u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return nil
	}
	return fmt.Errorf("%q must use https (http is accepted for localhost only)", raw)
}

// isLoopbackHost reports whether host means "this computer".
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// remoteAddrIP is the default Options.ClientIP: the address of the network
// connection itself.
func remoteAddrIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func setDefault(d *time.Duration, value time.Duration) {
	if *d == 0 {
		*d = value
	}
}
