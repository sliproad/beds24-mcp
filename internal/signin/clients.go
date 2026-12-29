package signin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/sliproad/beds24-mcp/internal/secret"
	"github.com/sliproad/beds24-mcp/internal/store"
)

// Who is asking?
//
// Before the connect page is shown, the server must know which app wants
// access and, above all, where the person may be sent afterwards. An app
// that could name any return address could collect other people's codes.
//
// An app can introduce itself in two ways:
//
//   - With a client ID metadata document. The app's client_id IS a URL, such
//     as https://chatgpt.com/oauth/client.json, and the document at that URL
//     lists the app's name and return addresses. We download it and believe
//     what it says about that URL's owner, because only the owner of
//     chatgpt.com can publish a file there. This is what Claude and ChatGPT
//     prefer, and what the MCP specification recommends.
//
//   - By dynamic registration (RFC 7591). The app posts its name and return
//     addresses to /register and receives a client_id. Anyone can do this,
//     so the name proves nothing; the return addresses are what count. The
//     MCP specification keeps this for older apps.

// Limits on what an app may send us.
const (
	maxURLLength     = 2048
	maxDocumentBytes = 64 << 10 // a client metadata document is under 1 KB in practice
	maxRedirectURIs  = 20
	maxNameLength    = 80
)

// client is an app that wants to connect, however it introduced itself.
type client struct {
	ID string
	// Name is what the app calls itself. Nobody has checked it.
	Name string
	// Host is the host name of the app's metadata URL, for example
	// "claude.ai". Unlike Name it is verified: we fetched the document from
	// that host over HTTPS. It is empty for apps that registered dynamically.
	Host         string
	RedirectURIs []string
}

// errUnknownClient means the client_id does not identify an app we accept.
// The wrapped detail is for the log, not for the person.
var errUnknownClient = errors.New("signin: unknown client")

// errTooManyLookups means the caller has made this server download too many
// client metadata documents in a short time.
var errTooManyLookups = errors.New("signin: too many client metadata lookups from this address")

// lookupClient finds the app behind a client_id. callerIP is who is asking;
// it is used to limit how many downloads one caller can cause.
func (s *Server) lookupClient(ctx context.Context, clientID, callerIP string) (*client, error) {
	if clientID == "" || len(clientID) > maxURLLength {
		return nil, errUnknownClient
	}
	if strings.HasPrefix(clientID, "https://") {
		return s.clientFromDocument(ctx, clientID, callerIP)
	}
	stored, err := s.opts.Store.GetClient(ctx, clientID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errUnknownClient
	}
	if err != nil {
		return nil, err
	}
	return &client{ID: stored.ID, Name: stored.Name, RedirectURIs: stored.RedirectURIs}, nil
}

// clientFromDocument downloads and checks a client ID metadata document.
func (s *Server) clientFromDocument(ctx context.Context, documentURL, callerIP string) (*client, error) {
	now := s.opts.Now()
	if cached, ok := s.clients.get(documentURL, now); ok {
		return cached, nil
	}

	parsed, err := checkDocumentURL(documentURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errUnknownClient, err)
	}

	// Past this point the server makes a request to an address a stranger
	// chose. safehttp.go makes sure that address is on the public internet;
	// this limit makes sure nobody can use the server to send a stream of
	// requests at somebody else's website. A person signing in causes one
	// download at most, and none while the document is cached.
	if !s.fetchLimit.allow(callerIP, now) {
		return nil, errTooManyLookups
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, documentURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errUnknownClient, err)
	}
	req.Header.Set("Accept", "application/json")
	// s.opts.Fetcher refuses private addresses and redirects; see safehttp.go.
	resp, err := s.opts.Fetcher.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: downloading the client metadata document: %v", errUnknownClient, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: the client metadata document answered HTTP %d", errUnknownClient, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: reading the client metadata document: %v", errUnknownClient, err)
	}
	if len(raw) > maxDocumentBytes {
		return nil, fmt.Errorf("%w: the client metadata document is too large", errUnknownClient)
	}

	var document struct {
		ClientID     string   `json:"client_id"`
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		return nil, fmt.Errorf("%w: the client metadata document is not JSON: %v", errUnknownClient, err)
	}
	// The document must name its own address. Without this check, a site
	// that merely hosts files for others could be used to impersonate it.
	if document.ClientID != documentURL {
		return nil, fmt.Errorf("%w: the client metadata document names a different client_id", errUnknownClient)
	}
	if len(document.RedirectURIs) == 0 || len(document.RedirectURIs) > maxRedirectURIs {
		return nil, fmt.Errorf("%w: the client metadata document lists %d redirect URIs", errUnknownClient, len(document.RedirectURIs))
	}
	for _, uri := range document.RedirectURIs {
		if err := checkRedirectURI(uri); err != nil {
			return nil, fmt.Errorf("%w: %v", errUnknownClient, err)
		}
	}

	found := &client{
		ID:           documentURL,
		Name:         cleanName(document.ClientName),
		Host:         parsed.Hostname(),
		RedirectURIs: document.RedirectURIs,
	}
	s.clients.put(documentURL, found, now)
	return found, nil
}

// checkDocumentURL applies the rules for a client_id that is a URL (section
// 3 of the Client ID Metadata Document draft), plus two of our own that
// narrow what a stranger can make this server download: no IP addresses as
// host, and no port other than the default.
func checkDocumentURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("client_id is not a valid URL")
	}
	switch {
	case u.Scheme != "https":
		return nil, errors.New("client_id URL must use https")
	case u.User != nil:
		return nil, errors.New("client_id URL must not contain a user name or password")
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return nil, errors.New("client_id URL must not contain a fragment")
	case u.Path == "" || u.Path == "/":
		return nil, errors.New("client_id URL must contain a path")
	case u.Port() != "" && u.Port() != "443":
		return nil, errors.New("client_id URL must use the default port")
	case net.ParseIP(u.Hostname()) != nil || !strings.Contains(u.Hostname(), "."):
		return nil, errors.New("client_id URL must use a public host name")
	}
	for _, segment := range strings.Split(u.Path, "/") {
		if segment == "." || segment == ".." {
			return nil, errors.New("client_id URL must not contain . or .. path segments")
		}
	}
	return u, nil
}

// handleRegister implements dynamic client registration (RFC 7591).
//
// Every app is registered as a "public client": it gets no client secret,
// because an app distributed to users cannot keep one. What protects the
// exchange instead is PKCE, checked in handleToken.
func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	now := s.opts.Now()
	if !s.registerLimit.allow(s.opts.ClientIP(r), now) {
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "Too many registrations from this address. Try again in a minute.")
		return
	}

	var request struct {
		RedirectURIs []string `json:"redirect_uris"`
		ClientName   string   `json:"client_name"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxDocumentBytes)
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "The request body must be a JSON object.")
		return
	}
	if len(request.RedirectURIs) == 0 || len(request.RedirectURIs) > maxRedirectURIs {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", fmt.Sprintf("redirect_uris must list between 1 and %d addresses.", maxRedirectURIs))
		return
	}
	for _, uri := range request.RedirectURIs {
		if err := checkRedirectURI(uri); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
	}

	registered := store.Client{
		ID:           secret.NewID("client_"),
		Name:         cleanName(request.ClientName),
		RedirectURIs: request.RedirectURIs,
		CreatedAt:    now,
	}
	if err := s.opts.Store.CreateClient(r.Context(), registered); err != nil {
		s.opts.Logger.Error("saving registered client", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "The registration could not be saved.")
		return
	}
	s.opts.Logger.Info("client registered", "client_id", registered.ID, "redirect_hosts", redirectHosts(registered.RedirectURIs))

	// RFC 7591 section 3.2.1: answer 201 with the client's full registered
	// metadata, including values the server chose.
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  registered.ID,
		"client_id_issued_at":        now.Unix(),
		"client_name":                registered.Name,
		"redirect_uris":              registered.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

// checkRedirectURI decides whether an address may be registered as a place
// to send people back to.
//
// The rule is from the MCP specification: https, or plain http on the
// person's own computer (used by desktop and command-line apps, which listen
// on a local port for the answer).
func checkRedirectURI(raw string) error {
	if raw == "" || len(raw) > maxURLLength {
		return errors.New("a redirect URI is empty or too long")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("redirect URI %q is not a full address", raw)
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("redirect URI %q must not contain a fragment", raw)
	}
	if u.User != nil {
		return fmt.Errorf("redirect URI %q must not contain a user name or password", raw)
	}
	if u.Scheme == "https" || (u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return nil
	}
	return fmt.Errorf("redirect URI %q must use https, or http on localhost", raw)
}

// redirectAllowed reports whether the address in an authorization request is
// one the app registered.
//
// The comparison is exact, character for character: a "close enough" match
// is how redirect attacks work. There is one exception, required by RFC 8252
// section 7.3 and by Claude Code: for an address on the person's own
// computer the port is ignored, because a desktop app picks a free port each
// time it starts and cannot know it in advance.
func redirectAllowed(requested string, registered []string) bool {
	for _, allowed := range registered {
		if requested == allowed {
			return true
		}
	}
	want, err := url.Parse(requested)
	if err != nil || want.Scheme != "http" || !isLoopbackHost(want.Hostname()) {
		return false
	}
	for _, allowed := range registered {
		have, err := url.Parse(allowed)
		if err != nil || have.Scheme != "http" || !isLoopbackHost(have.Hostname()) {
			continue
		}
		if strings.EqualFold(want.Hostname(), have.Hostname()) &&
			want.Path == have.Path &&
			want.RawQuery == have.RawQuery &&
			want.User == nil && want.Fragment == "" {
			return true
		}
	}
	return false
}

// cleanName makes a self-chosen app name safe to store and show: no control
// characters, no runs of spaces, no essays.
func cleanName(name string) string {
	fields := strings.FieldsFunc(name, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
	cleaned := []rune(strings.Join(fields, " "))
	if len(cleaned) > maxNameLength {
		cleaned = cleaned[:maxNameLength]
	}
	return string(cleaned)
}

// redirectHosts returns the host names of a list of addresses, for logging.
func redirectHosts(uris []string) []string {
	hosts := make([]string, 0, len(uris))
	for _, uri := range uris {
		if u, err := url.Parse(uri); err == nil {
			hosts = append(hosts, u.Host)
		}
	}
	return hosts
}

// documentCache remembers downloaded client metadata documents for a short
// time, so that one sign-in does not download the same file three times and
// a busy day does not hammer the app's server.
type documentCache struct {
	ttl time.Duration
	max int

	mu      sync.Mutex
	entries map[string]cachedDocument
}

type cachedDocument struct {
	client  *client
	expires time.Time
}

func newDocumentCache(ttl time.Duration, max int) *documentCache {
	return &documentCache{ttl: ttl, max: max, entries: make(map[string]cachedDocument)}
}

func (c *documentCache) get(key string, now time.Time) (*client, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || !now.Before(entry.expires) {
		delete(c.entries, key)
		return nil, false
	}
	return entry.client, true
}

func (c *documentCache) put(key string, value *client, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.max {
		// Simplest possible bound: forget everything. The only cost is a
		// few repeated downloads.
		c.entries = make(map[string]cachedDocument)
	}
	c.entries[key] = cachedDocument{client: value, expires: now.Add(c.ttl)}
}
