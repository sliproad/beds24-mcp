package signin

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/sliproad/beds24-mcp/internal/secret"
	"github.com/sliproad/beds24-mcp/internal/store"
)

// requestPurpose keeps the signed ticket on the connect page apart from
// every other signed value. See secret.Keyring.SignTicket.
const requestPurpose = "authorize-request"

// authRequest is what the server needs to remember between showing the
// connect page and receiving its form.
//
// It is not kept on the server. It travels in a hidden form field as a
// signed ticket: the browser can read it and send it back, but cannot change
// it. That keeps the server free of half-finished sign-ins to track and
// clean up.
type authRequest struct {
	ClientID      string   `json:"c"`
	RedirectURI   string   `json:"r"`
	State         string   `json:"s,omitempty"`
	CodeChallenge string   `json:"k"`
	Scopes        []string `json:"p"`
	Expires       int64    `json:"e"` // Unix seconds
}

// handleAuthorize is the one address a person visits. GET shows the connect
// page, POST receives its form.
func (s *Server) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.startAuthorize(w, r)
	case http.MethodPost:
		s.submitAuthorize(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// startAuthorize checks an authorization request and shows the connect page.
//
// The order of the checks is deliberate. Until the app and its return
// address are known to be genuine, problems are shown to the person on our
// own page. After that, problems are reported to the app by sending the
// browser back with an error, as OAuth prescribes. Sending anyone to an
// address that has not been verified would turn this server into a tool for
// redirecting people to malicious sites.
func (s *Server) startAuthorize(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()

	// OAuth forbids repeating a parameter. Accepting the first of two
	// values while another part of the system reads the second is a classic
	// way past a check.
	for name, values := range query {
		if len(values) > 1 {
			s.opts.Logger.Info("authorization request refused", "reason", "repeated parameter", "parameter", name)
			s.showError(w, http.StatusBadRequest, "This link is not valid",
				"The app sent a sign-in request that this connector cannot accept. Go back to the app and try connecting again.")
			return
		}
	}

	app, ok := s.knownApp(w, r, query.Get("client_id"))
	if !ok {
		return
	}

	redirectURI := query.Get("redirect_uri")
	if redirectURI == "" && len(app.RedirectURIs) == 1 {
		redirectURI = app.RedirectURIs[0]
	}
	if !redirectAllowed(redirectURI, app.RedirectURIs) {
		s.opts.Logger.Info("authorization request refused", "reason", "redirect URI not registered", "client_id", app.ID)
		s.showError(w, http.StatusBadRequest, "This link is not valid",
			"The app asked for you to be sent back to an address it has not registered. Nothing was connected.")
		return
	}

	// From here on the return address is trusted, so errors go back to the app.
	state := query.Get("state")
	refuse := func(code, description string) {
		s.opts.Logger.Info("authorization request refused", "reason", code, "client_id", app.ID)
		s.sendBack(w, r, redirectURI, state, url.Values{
			"error":             {code},
			"error_description": {description},
		}, http.StatusFound)
	}

	if query.Get("response_type") != "code" {
		refuse("unsupported_response_type", "Only response_type=code is supported.")
		return
	}
	// PKCE (RFC 7636). The app invents a secret, keeps it, and sends only
	// its SHA-256 here. Later, at /token, it must show the secret itself.
	// Someone who steals the code on its way back cannot use it, because
	// they never saw the secret.
	challenge := query.Get("code_challenge")
	if query.Get("code_challenge_method") != "S256" || !validCodeChallenge(challenge) {
		refuse("invalid_request", "PKCE is required: send code_challenge with code_challenge_method=S256.")
		return
	}
	// The app names the server it wants a token for (RFC 8707). We issue
	// tokens for one address only, so anything else is a mistake or a trick.
	if resource := query.Get("resource"); resource != "" && !oauthex.MatchesResource([]string{resource}, s.opts.Resource) {
		refuse("invalid_target", "This server only issues tokens for "+s.opts.Resource+".")
		return
	}
	if len(state) > 1024 {
		refuse("invalid_request", "The state parameter is too long.")
		return
	}
	scopes, ok := s.requestedScopes(query.Get("scope"))
	if !ok {
		refuse("invalid_scope", "None of the requested scopes is offered. Offered: "+strings.Join(s.scopeNames(), " ")+".")
		return
	}

	s.showConnect(w, http.StatusOK, app, authRequest{
		ClientID:      app.ID,
		RedirectURI:   redirectURI,
		State:         state,
		CodeChallenge: challenge,
		Scopes:        scopes,
		Expires:       s.opts.Now().Add(s.opts.PageTTL).Unix(),
	}, "")
}

// submitAuthorize handles the connect page's form: it checks the credential
// with the vendor, stores it, and sends the person back to the app with a
// one-time code.
func (s *Server) submitAuthorize(w http.ResponseWriter, r *http.Request) {
	// Cross-site request forgery: another website could try to submit this
	// form in the visitor's browser with a credential of the attacker's
	// choosing, connecting the visitor's assistant to the attacker's account.
	// Browsers say where a form post comes from (the Sec-Fetch-Site and
	// Origin headers); Check refuses posts that come from another site.
	if err := s.csrf.Check(r); err != nil {
		s.opts.Logger.Warn("connect form refused", "reason", "cross-origin post")
		s.showError(w, http.StatusForbidden, "This request was blocked",
			"The form was not sent from this page. Go back to the app and start connecting again.")
		return
	}

	now := s.opts.Now()
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		s.showError(w, http.StatusBadRequest, "This form could not be read",
			"Go back to the app and start connecting again.")
		return
	}

	request, err := s.openRequest(r.PostForm.Get("request"), now)
	if err != nil {
		s.showError(w, http.StatusBadRequest, "This page has expired",
			"For your safety a sign-in page only works for a few minutes. Go back to the app and start connecting again.")
		return
	}

	// The ticket proves the request was valid when the page was shown.
	// Check the app again anyway: its registration may have changed since.
	app, ok := s.knownApp(w, r, request.ClientID)
	if !ok {
		return
	}
	if !redirectAllowed(request.RedirectURI, app.RedirectURIs) {
		s.showError(w, http.StatusBadRequest, "This link is not valid",
			"The app's registered addresses changed while this page was open. Go back to the app and start again.")
		return
	}

	if r.PostForm.Get("action") != "connect" {
		// The person pressed Cancel. Tell the app so, in OAuth's words.
		s.sendBack(w, r, request.RedirectURI, request.State, url.Values{
			"error":             {"access_denied"},
			"error_description": {"The person chose not to connect."},
		}, http.StatusSeeOther)
		return
	}

	vendor := s.opts.Vendor.Info()

	// Each attempt makes a request to the vendor, and an invite code is
	// short enough to guess at. A limit per address makes guessing useless.
	if !s.authorizeLimit.allow(s.opts.ClientIP(r), now) {
		s.showConnect(w, http.StatusTooManyRequests, app, request, "Too many attempts. Wait a minute, then try again.")
		return
	}

	pasted := strings.TrimSpace(r.PostForm.Get("credential"))
	if pasted == "" {
		s.showConnect(w, http.StatusBadRequest, app, request, "Paste your "+vendor.CredentialName+" first.")
		return
	}

	// A person is waiting in front of this page, so do not let a slow vendor
	// keep them for long.
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	connection, err := s.opts.Vendor.Connect(ctx, pasted)
	if err != nil {
		var userErr *UserError
		if errors.As(err, &userErr) {
			s.showConnect(w, http.StatusBadRequest, app, request, userErr.Message)
			return
		}
		s.opts.Logger.Error("vendor connect failed", "error", err)
		s.showConnect(w, http.StatusBadGateway, app, request,
			vendor.Name+" could not be reached just now. Nothing was connected. Try again in a moment.")
		return
	}

	// Grant only what the app asked for AND the credential can back.
	granted := s.intersectScopes(request.Scopes, connection.Scopes)
	if len(granted) == 0 {
		s.disconnect(connection.Credentials)
		s.showConnect(w, http.StatusBadRequest, app, request,
			"This "+vendor.CredentialName+" does not allow anything the app asked for. Create a new one with the permissions listed above.")
		return
	}

	accountID := secret.NewID("acct_")
	sealed, err := s.opts.Keys.Seal(connection.Credentials, store.CredentialsBinding(accountID))
	if err != nil {
		s.failConnect(w, app, request, connection, "encrypting credentials", err)
		return
	}

	// The code is random and is stored only as a hash. The app has two
	// minutes to swap it for tokens at /token.
	code := secret.NewToken()
	grantID := secret.NewID("grant_")
	err = s.opts.Store.CreateSignIn(ctx,
		store.Account{ID: accountID, VendorAccount: connection.VendorAccount, Credentials: sealed, CreatedAt: now},
		store.Grant{ID: grantID, AccountID: accountID, ClientID: app.ID, ClientName: appLabel(app), Scopes: granted, Resource: s.opts.Resource, CreatedAt: now},
		store.AuthCode{Hash: secret.Hash(code), GrantID: grantID, ClientID: app.ID, RedirectURI: request.RedirectURI, CodeChallenge: request.CodeChallenge, ExpiresAt: now.Add(s.opts.CodeTTL)},
	)
	if err != nil {
		s.failConnect(w, app, request, connection, "saving the sign-in", err)
		return
	}
	if app.Host == "" {
		// A dynamically registered app: note that it is in use, so that
		// housekeeping does not remove its registration.
		if err := s.opts.Store.TouchClient(ctx, app.ID, now); err != nil {
			s.opts.Logger.Warn("updating client", "error", err)
		}
	}

	s.opts.Logger.Info("account connected",
		"account_id", accountID,
		"vendor_account", connection.VendorAccount,
		"client", appLabel(app),
		"scopes", strings.Join(granted, " "))

	// 303 tells the browser to fetch the next address with GET. After a form
	// post that is the correct redirect: 302 is treated the same by browsers
	// but is not required to be, and 307 would re-send the form, credential
	// included, to the app.
	s.sendBack(w, r, request.RedirectURI, request.State, url.Values{"code": {code}}, http.StatusSeeOther)
}

// failConnect handles a failure on our side after the vendor has already
// accepted the credential: cancel it at the vendor, so that it does not stay
// active with nobody holding it, and ask the person to try again.
func (s *Server) failConnect(w http.ResponseWriter, app *client, request authRequest, connection Connection, doing string, err error) {
	s.opts.Logger.Error("connect failed", "while", doing, "error", err)
	s.disconnect(connection.Credentials)
	s.showConnect(w, http.StatusInternalServerError, app, request,
		"Something went wrong on our side and nothing was connected. Create a new "+s.opts.Vendor.Info().CredentialName+" and try again.")
}

// knownApp looks up the app behind a client_id. When the app is not
// acceptable it shows an error page and returns false.
func (s *Server) knownApp(w http.ResponseWriter, r *http.Request, clientID string) (*client, bool) {
	app, err := s.lookupClient(r.Context(), clientID, s.opts.ClientIP(r))
	if err == nil {
		return app, true
	}
	if errors.Is(err, errTooManyLookups) {
		s.opts.Logger.Warn("authorization request refused", "reason", err.Error())
		w.Header().Set("Retry-After", "60")
		s.showError(w, http.StatusTooManyRequests, "Too many requests",
			"This connector received too many sign-in requests from your network. Wait a minute, then go back to the app and try again.")
		return nil, false
	}
	if errors.Is(err, errUnknownClient) {
		s.opts.Logger.Info("authorization request refused", "reason", err.Error())
		s.showError(w, http.StatusBadRequest, "This app is not known here",
			"The app that sent you here did not identify itself in a way this connector accepts. Go back to the app and try connecting again.")
		return nil, false
	}
	s.opts.Logger.Error("looking up client", "error", err)
	s.showError(w, http.StatusInternalServerError, "Something went wrong",
		"The connector could not check the app that sent you here. Try again in a moment.")
	return nil, false
}

// sendBack redirects the browser to the app's return address with the given
// parameters added.
func (s *Server) sendBack(w http.ResponseWriter, r *http.Request, redirectURI, state string, params url.Values, status int) {
	target, err := url.Parse(redirectURI)
	if err != nil {
		// Cannot happen: the address passed redirectAllowed, which parses it.
		s.showError(w, http.StatusInternalServerError, "Something went wrong", "The app's return address could not be read.")
		return
	}
	query := target.Query() // keep any parameters the app put in its address
	for name, values := range params {
		query[name] = values
	}
	if state != "" {
		// The app sent "state" and expects it back unchanged. It uses it to
		// match this answer to the request it made.
		query.Set("state", state)
	}
	// RFC 9207: name the server that is answering.
	query.Set("iss", s.opts.Issuer)
	target.RawQuery = query.Encode()

	// The address now contains a one-time code: keep it out of caches and
	// out of the Referer header of whatever loads next.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, target.String(), status)
}

// openRequest reads the signed ticket from the connect page's form.
func (s *Server) openRequest(ticket string, now time.Time) (authRequest, error) {
	body, err := s.opts.Keys.OpenTicket(requestPurpose, ticket)
	if err != nil {
		return authRequest{}, err
	}
	var request authRequest
	if err := json.Unmarshal(body, &request); err != nil {
		return authRequest{}, err
	}
	if !now.Before(time.Unix(request.Expires, 0)) {
		return authRequest{}, errors.New("signin: the connect page has expired")
	}
	return request, nil
}

// requestedScopes turns the scope parameter of a request into the list of
// scopes to ask the person for. No parameter means "everything on offer";
// names we do not know are ignored. ok is false when the app asked only for
// things we do not offer.
func (s *Server) requestedScopes(parameter string) (scopes []string, ok bool) {
	asked := strings.Fields(parameter)
	if len(asked) == 0 {
		return s.scopeNames(), true
	}
	scopes = s.intersectScopes(s.scopeNames(), asked)
	return scopes, len(scopes) > 0
}

// intersectScopes returns the scopes present in both lists, in the order
// this connector declares them.
func (s *Server) intersectScopes(a, b []string) []string {
	var both []string
	for _, name := range s.scopeNames() {
		if slices.Contains(a, name) && slices.Contains(b, name) {
			both = append(both, name)
		}
	}
	return both
}

// disconnect asks the vendor to cancel credentials we are not going to keep.
// It never blocks the person: failures are logged and that is all.
func (s *Server) disconnect(credentials []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.opts.Vendor.Disconnect(ctx, credentials); err != nil {
		s.opts.Logger.Warn("cancelling credentials at the vendor", "error", err)
	}
}

// validCodeChallenge reports whether text can be the SHA-256 of something,
// written in URL-safe base64 without padding: exactly 43 characters.
func validCodeChallenge(text string) bool {
	if len(text) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(text)
	return err == nil && len(decoded) == 32
}

// appLabel is how an app is named in logs and stored grants: by its verified
// host when it has one, otherwise by its self-chosen name.
func appLabel(app *client) string {
	switch {
	case app.Host != "":
		return app.Host
	case app.Name != "":
		return app.Name + " (unverified name)"
	default:
		return "unnamed app"
	}
}

// ---------------------------------------------------------------------------
// Pages
// ---------------------------------------------------------------------------

// connectPage is the data for pages/connect.html.
type connectPage struct {
	ServiceName  string
	Notice       string
	PrivacyURL   string
	SupportEmail string
	Vendor       VendorInfo

	// AppName is the best name we have for the app. For an app with a
	// metadata document this is the host we downloaded it from, which is
	// verified. AppNote adds what is not verified.
	AppName string
	AppNote string
	// ReturnHost is where the browser goes next. The MCP specification
	// requires showing it, because it is the one thing about an app that
	// cannot be faked: the code is only ever sent there.
	ReturnHost string
	// Loopback is true when ReturnHost is the person's own computer, which
	// any program running there could be listening on.
	Loopback bool

	Scopes  []Scope
	Ticket  string
	Problem string // shown above the buttons when not empty
	Nonce   string
}

// showConnect renders the connect page.
func (s *Server) showConnect(w http.ResponseWriter, status int, app *client, request authRequest, problem string) {
	body, err := json.Marshal(request)
	if err != nil {
		s.showError(w, http.StatusInternalServerError, "Something went wrong", "The page could not be prepared.")
		return
	}
	returnTo, err := url.Parse(request.RedirectURI)
	if err != nil {
		s.showError(w, http.StatusInternalServerError, "Something went wrong", "The app's return address could not be read.")
		return
	}

	page := connectPage{
		ServiceName:  s.opts.ServiceName,
		Notice:       s.opts.Notice,
		PrivacyURL:   s.opts.PrivacyURL,
		SupportEmail: s.opts.SupportEmail,
		Vendor:       s.opts.Vendor.Info(),
		ReturnHost:   returnTo.Host,
		Loopback:     isLoopbackHost(returnTo.Hostname()),
		Ticket:       s.opts.Keys.SignTicket(requestPurpose, body),
		Problem:      problem,
		Nonce:        NewNonce(),
	}
	for _, scope := range s.opts.Scopes {
		if slices.Contains(request.Scopes, scope.Name) {
			page.Scopes = append(page.Scopes, scope)
		}
	}
	if app.Host != "" {
		page.AppName = app.Host
		if app.Name != "" {
			page.AppNote = fmt.Sprintf("The app at %s calls itself “%s”.", app.Host, app.Name)
		}
	} else {
		page.AppName = "An app"
		if app.Name != "" {
			page.AppName = "An app calling itself “" + app.Name + "”"
		}
		page.AppNote = "This app registered itself and its name has not been checked. Continue only if you started this from an app you trust, and the return address below is the one you expect."
	}

	// This page deliberately sets no form-action rule (the rule that limits
	// where a form may send data). Chrome applies it not only to the form's
	// own address but to every redirect that follows the post: first to the
	// app's return address, then to wherever the app's server sends the
	// browser next. That second step is the app's business and cannot be
	// known here, so any list would break sign-in for some app. The rest of
	// the policy (see writePage) still forbids all scripts, framing and
	// <base> tags, which is what stops a form from being added or altered.
	s.writePage(w, status, "connect.html", page, page.Nonce, "")
}

// errorPage is the data for pages/error.html.
type errorPage struct {
	ServiceName  string
	Notice       string
	SupportEmail string
	Title        string
	Message      string
	Nonce        string
}

// showError renders a page that explains a problem to the person. It is used
// whenever the browser cannot safely be sent back to the app.
func (s *Server) showError(w http.ResponseWriter, status int, title, message string) {
	page := errorPage{
		ServiceName:  s.opts.ServiceName,
		Notice:       s.opts.Notice,
		SupportEmail: s.opts.SupportEmail,
		Title:        title,
		Message:      message,
		Nonce:        NewNonce(),
	}
	s.writePage(w, status, "error.html", page, page.Nonce, "'none'")
}

// writePage renders a template with the security headers every page of this
// server needs. formTargets says where forms on the page may send data
// ("'none'" for a page without a form); an empty value leaves that rule out.
func (s *Server) writePage(w http.ResponseWriter, status int, name string, data any, nonce, formTargets string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	// The page contains a signed ticket and, after a failed attempt, may be
	// shown again: never store it.
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	// Clickjacking: another site could show this page invisibly inside a
	// frame and trick someone into clicking Connect. Both headers forbid
	// framing; the second is for older browsers.
	h.Set("X-Frame-Options", "DENY")
	// Content-Security-Policy is a list of what the page may load and do.
	// Everything is forbidden (default-src 'none') except the page's own
	// <style> block, identified by a random value that changes on every
	// response, and pictures from this server. The page contains no picture;
	// the rule is for the icon a browser fetches by itself to show in the
	// tab (/favicon.ico), so that the page looks like it belongs to
	// somebody. There is no script on the page and none can be added.
	policy := []string{
		"default-src 'none'",
		"style-src 'nonce-" + nonce + "'",
		"img-src 'self'",
		"frame-ancestors 'none'",
		"base-uri 'none'",
	}
	if formTargets != "" {
		policy = append(policy, "form-action "+formTargets)
	}
	h.Set("Content-Security-Policy", strings.Join(policy, "; "))
	w.WriteHeader(status)
	if err := s.pages.ExecuteTemplate(w, name, data); err != nil {
		s.opts.Logger.Error("rendering page", "page", name, "error", err)
	}
}

// NewNonce returns a random value that marks a page's own <style> block as
// allowed by its Content-Security-Policy. It must be different on every
// response. It is exported so that other pages of the same server can follow
// the same policy.
func NewNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("signin: reading random bytes: %v", err))
	}
	return base64.RawStdEncoding.EncodeToString(b)
}
