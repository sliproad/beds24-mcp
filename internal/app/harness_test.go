package app_test

// The tests in this package are end-to-end: they build the same server the
// program runs (app.New) and talk to it the way the outside world does.
//
//   - An "app" (standing in for Claude or ChatGPT) goes through sign-in over
//     HTTP: discovery, registration, the connect page, the token exchange.
//   - It then speaks MCP to /mcp with the official SDK's client, with the
//     access token it was given.
//   - Beds24 is replaced by beds24test.Fake, an in-memory copy of the API.
//
// Nothing listens on a network port. Requests are handed to the server's
// handler in-process, which keeps the tests fast and lets them run where
// opening ports is not allowed (a sandbox, some CI runners).

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sliproad/beds24-mcp/internal/app"
	"github.com/sliproad/beds24-mcp/internal/beds24test"
	"github.com/sliproad/beds24-mcp/internal/config"
)

const (
	issuer      = "https://connector.test"    // the server's public address in tests
	mcpURL      = issuer + "/mcp"             // what a person would paste into an app
	appCallback = "https://app.test/callback" // where the test app wants people sent back
)

// Two Beds24 accounts, so that tests can prove one cannot see the other.
const (
	ownerA int64 = 1001
	ownerB int64 = 2002
)

// harness is one running server with its fake Beds24 and its clock.
type harness struct {
	t     *testing.T
	app   *app.App
	fake  *beds24test.Fake
	clock *clock
	// documents are the client metadata documents "published on the
	// internet" in this test: URL -> JSON.
	documents map[string]string

	// ids of the bookings created by newHarness, for use in tests.
	emma, noah, olivia, chloe int64
}

// clock is a clock the tests can move forward.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// newHarness starts a server with two Beds24 accounts and a few invented
// bookings in January 2027. "Today" is 9 January 2027.
func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{
		t:         t,
		clock:     &clock{now: time.Date(2027, 1, 9, 8, 0, 0, 0, time.UTC)},
		documents: map[string]string{},
	}
	h.fake = beds24test.New(h.clock.Now)

	// Account A: a house with two apartments.
	h.fake.AddAccount(ownerA, beds24test.Property{
		ID: 11, Name: "Harbor House", Type: "apartment", City: "Portland", Country: "US", Currency: "USD",
		Rooms: []beds24test.Room{
			{ID: 111, Name: "Sea view apartment", Type: "apartment", Units: 1, MaxGuests: 4},
			{ID: 112, Name: "Garden studio", Type: "studio", Units: 1, MaxGuests: 2},
		},
	})
	// Emma stays 10-14 January; Noah follows on the 15th in the same
	// apartment. The night of the 14th is free between them.
	h.emma = h.fake.AddBooking(ownerA, beds24test.Booking{
		RoomID: 111, Arrival: "2027-01-10", Departure: "2027-01-14",
		FirstName: "Emma", LastName: "Smith", Adults: 2, Price: 480,
		Comments: "We land late, around 10 PM.",
	})
	h.noah = h.fake.AddBooking(ownerA, beds24test.Booking{
		RoomID: 111, Arrival: "2027-01-15", Departure: "2027-01-18",
		FirstName: "Noah", LastName: "Turner", Adults: 2, Price: 360,
	})
	h.olivia = h.fake.AddBooking(ownerA, beds24test.Booking{
		RoomID: 112, Arrival: "2027-01-10", Departure: "2027-01-12",
		FirstName: "Olivia", LastName: "Brown", Adults: 1, Price: 150,
		Channel: "booking", APISource: "Booking.com",
	})

	// Account B: a small hotel that belongs to somebody else.
	h.fake.AddAccount(ownerB, beds24test.Property{
		ID: 22, Name: "Hotel Hudson", Type: "hotel", City: "Albany", Country: "US", Currency: "USD",
		Rooms: []beds24test.Room{{ID: 221, Name: "Double room", Type: "double", Units: 2, MaxGuests: 2}},
	})
	h.chloe = h.fake.AddBooking(ownerB, beds24test.Booking{
		RoomID: 221, Arrival: "2027-01-10", Departure: "2027-01-13",
		FirstName: "Chloe", LastName: "Young", Adults: 2, Price: 270,
	})

	application, err := app.New(app.Options{
		Config: config.Config{
			PublicURL:     issuer,
			DatabasePath:  filepath.Join(t.TempDir(), "test.db"),
			EncryptionKey: []byte("0123456789abcdef0123456789abcdef"), // 32 bytes; a test key
			Beds24BaseURL: "https://api.beds24.test/v2",
			PrivacyURL:    "https://sliproad.dev/privacy/",
			SupportEmail:  "support@sliproad.dev",
			RepositoryURL: "https://github.com/sliproad/beds24-mcp",
		},
		Version:    "test",
		Logger:     slog.New(slog.NewTextHandler(testLog{t}, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Now:        h.clock.Now,
		Beds24HTTP: h.fake.HTTPClient(),
		Fetcher:    &http.Client{Transport: documentServer{h.documents}},
	})
	if err != nil {
		t.Fatalf("building the server: %v", err)
	}
	t.Cleanup(func() { application.Close() })
	h.app = application
	return h
}

// testLog sends the server's log to the test's output, where it is shown
// only for a failing test (or with go test -v).
type testLog struct{ t *testing.T }

func (l testLog) Write(p []byte) (int, error) {
	l.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// documentServer plays the part of the internet for client metadata
// documents: it serves the JSON a test has put in the map, and 404 for
// everything else.
type documentServer struct{ documents map[string]string }

func (d documentServer) RoundTrip(req *http.Request) (*http.Response, error) {
	body, ok := d.documents[req.URL.String()]
	status := http.StatusOK
	if !ok {
		status, body = http.StatusNotFound, "not found"
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

// --- plain HTTP ---------------------------------------------------------------

// do sends a request to the server and returns the recorded response.
func (h *harness) do(req *http.Request) *httptest.ResponseRecorder {
	h.t.Helper()
	recorder := httptest.NewRecorder()
	h.app.Handler.ServeHTTP(recorder, req)
	return recorder
}

func (h *harness) get(path string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.do(httptest.NewRequest(http.MethodGet, issuer+path, nil))
}

// postForm sends a form the way a browser or an OAuth client does.
func (h *harness) postForm(path string, form url.Values, headers map[string]string) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(http.MethodPost, issuer+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	return h.do(req)
}

func (h *harness) postJSON(path string, body any) *httptest.ResponseRecorder {
	h.t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		h.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, issuer+path, strings.NewReader(string(encoded)))
	req.Header.Set("Content-Type", "application/json")
	return h.do(req)
}

// decode reads a JSON response body into a map.
func decode(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
		t.Fatalf("response is not JSON: %v\n%s", err, recorder.Body.String())
	}
	return out
}

// --- signing in -----------------------------------------------------------------

// tokens is what an app holds after a successful sign-in.
type tokens struct {
	ClientID string
	Access   string
	Refresh  string
	Scope    string
}

// sameSite are the headers a browser adds when a page posts a form to its
// own server.
var sameSite = map[string]string{"Origin": issuer, "Sec-Fetch-Site": "same-origin"}

// registerApp registers a test app dynamically and returns its client_id.
func (h *harness) registerApp(redirectURIs ...string) string {
	h.t.Helper()
	resp := h.postJSON("/register", map[string]any{"client_name": "Test app", "redirect_uris": redirectURIs})
	if resp.Code != http.StatusCreated {
		h.t.Fatalf("registering the app: HTTP %d: %s", resp.Code, resp.Body.String())
	}
	return decode(h.t, resp)["client_id"].(string)
}

// pkce returns a PKCE secret and its SHA-256, as an app would create them.
func pkce() (verifier, challenge string) {
	verifier = "test-verifier-that-is-at-least-43-characters-long"
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// authorizeURL builds the address an app opens in the person's browser.
func authorizeURL(clientID, redirectURI, challenge string) string {
	query := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"state":                 {"state-from-the-app"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {mcpURL},
	}
	return "/authorize?" + query.Encode()
}

var ticketField = regexp.MustCompile(`name="request" value="([^"]+)"`)

// openConnectPage loads the connect page and returns its HTML and the signed
// ticket in its hidden form field.
func (h *harness) openConnectPage(clientID, redirectURI, challenge string) (html, ticket string) {
	h.t.Helper()
	page := h.get(authorizeURL(clientID, redirectURI, challenge))
	if page.Code != http.StatusOK {
		h.t.Fatalf("connect page: HTTP %d: %s", page.Code, page.Body.String())
	}
	match := ticketField.FindStringSubmatch(page.Body.String())
	if match == nil {
		h.t.Fatalf("connect page has no request ticket:\n%s", page.Body.String())
	}
	return page.Body.String(), match[1]
}

// submitConnectPage posts the connect page's form, as the browser does when
// the person presses Connect.
func (h *harness) submitConnectPage(ticket, inviteCode string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.postForm("/authorize", url.Values{
		"request": {ticket}, "credential": {inviteCode}, "action": {"connect"},
	}, sameSite)
}

// connect goes through the whole sign-in as a freshly registered app and
// returns its tokens.
func (h *harness) connect(inviteCode string) tokens {
	h.t.Helper()
	return h.connectAs(h.registerApp(appCallback), appCallback, inviteCode)
}

// connectAs goes through the whole sign-in for a known client.
func (h *harness) connectAs(clientID, redirectURI, inviteCode string) tokens {
	h.t.Helper()
	verifier, challenge := pkce()
	_, ticket := h.openConnectPage(clientID, redirectURI, challenge)

	sent := h.submitConnectPage(ticket, inviteCode)
	if sent.Code != http.StatusSeeOther {
		h.t.Fatalf("submitting the connect page: HTTP %d: %s", sent.Code, sent.Body.String())
	}
	back, err := url.Parse(sent.Header().Get("Location"))
	if err != nil {
		h.t.Fatal(err)
	}
	if got := back.Query().Get("state"); got != "state-from-the-app" {
		h.t.Fatalf("state came back as %q", got)
	}
	if got := back.Query().Get("iss"); got != issuer {
		h.t.Fatalf("iss came back as %q, want %q", got, issuer)
	}
	code := back.Query().Get("code")
	if code == "" {
		h.t.Fatalf("no code in the redirect: %s", back)
	}

	exchanged := h.postForm("/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {verifier},
		"client_id":     {clientID},
		"redirect_uri":  {redirectURI},
		"resource":      {mcpURL},
	}, nil)
	if exchanged.Code != http.StatusOK {
		h.t.Fatalf("token exchange: HTTP %d: %s", exchanged.Code, exchanged.Body.String())
	}
	body := decode(h.t, exchanged)
	return tokens{
		ClientID: clientID,
		Access:   body["access_token"].(string),
		Refresh:  body["refresh_token"].(string),
		Scope:    body["scope"].(string),
	}
}

// --- MCP -------------------------------------------------------------------------

// inProcess is an http.RoundTripper that hands requests straight to the
// server's handler, with an access token attached. It lets the SDK's real
// MCP client talk to the real server without a network.
type inProcess struct {
	handler http.Handler
	token   string
}

func (p inProcess) RoundTrip(req *http.Request) (*http.Response, error) {
	server := req.Clone(req.Context())
	if server.Body == nil {
		server.Body = http.NoBody
	}
	server.RequestURI = req.URL.RequestURI()
	server.RemoteAddr = "203.0.113.9:40000"
	if p.token != "" {
		server.Header.Set("Authorization", "Bearer "+p.token)
	}
	recorder := httptest.NewRecorder()
	p.handler.ServeHTTP(recorder, server)
	resp := recorder.Result()
	resp.Request = req
	return resp, nil
}

// mcpSession connects the SDK's MCP client to the server with an access
// token, as an app does after sign-in.
func (h *harness) mcpSession(accessToken string) *mcp.ClientSession {
	h.t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "end-to-end-test", Version: "0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   mcpURL,
		HTTPClient: &http.Client{Transport: inProcess{handler: h.app.Handler, token: accessToken}},
		// The server is stateless and offers no stream of its own messages.
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		h.t.Fatalf("connecting the MCP client: %v", err)
	}
	h.t.Cleanup(func() { session.Close() })
	return session
}

// callTool calls a tool and returns its result. A failed call (isError) is a
// normal result here; only a broken connection fails the test.
func (h *harness) callTool(session *mcp.ClientSession, name string, arguments map[string]any) *mcp.CallToolResult {
	h.t.Helper()
	if arguments == nil {
		arguments = map[string]any{}
	}
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		h.t.Fatalf("calling %s: %v", name, err)
	}
	return result
}

// mustCall calls a tool that is expected to succeed and returns its
// structured result.
func (h *harness) mustCall(session *mcp.ClientSession, name string, arguments map[string]any) map[string]any {
	h.t.Helper()
	result := h.callTool(session, name, arguments)
	if result.IsError {
		h.t.Fatalf("%s failed: %s", name, text(result))
	}
	return structured(h.t, result)
}

// mustRefuse calls a tool that is expected to say no, and returns what it
// said.
func (h *harness) mustRefuse(session *mcp.ClientSession, name string, arguments map[string]any) string {
	h.t.Helper()
	result := h.callTool(session, name, arguments)
	if !result.IsError {
		h.t.Fatalf("%s succeeded, but it should have refused. Result: %s", name, text(result))
	}
	return text(result)
}

// structured returns a result's structuredContent as a map.
func structured(t *testing.T, result *mcp.CallToolResult) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(encoded, &out); err != nil {
		t.Fatalf("structured content is not an object: %v\n%s", err, encoded)
	}
	return out
}

// text returns everything a result says in words.
func text(result *mcp.CallToolResult) string {
	var parts []string
	for _, content := range result.Content {
		if block, ok := content.(*mcp.TextContent); ok {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// session is short for the SDK's client session type.
type session = *mcp.ClientSession

// toText turns a value from a tool result into plain text to search in: a
// list of strings becomes its lines, anything else its JSON.
func toText(v any) string {
	switch value := v.(type) {
	case nil:
		return ""
	case string:
		return value
	case []any:
		lines := make([]string, 0, len(value))
		for _, item := range value {
			lines = append(lines, toText(item))
		}
		return strings.Join(lines, "\n")
	default:
		encoded, _ := json.Marshal(value)
		return string(encoded)
	}
}

// --- small assertions ---------------------------------------------------------------

func wantContains(t *testing.T, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Errorf("expected to find %q in:\n%s", want, got)
	}
}

func wantEqual[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}
