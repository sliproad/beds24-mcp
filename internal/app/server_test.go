package app_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestServerBasics covers what surrounds sign-in and the tools: the health
// check the hosting platform calls, the page a curious person sees, and the
// headers on every response.
func TestServerBasics(t *testing.T) {
	h := newHarness(t)

	t.Run("health check", func(t *testing.T) {
		resp := h.get("/healthz")
		wantEqual(t, "status", resp.Code, http.StatusOK)
		wantEqual(t, "body", decode(t, resp)["status"], any("ok"))
	})

	t.Run("health check says so when the database is gone", func(t *testing.T) {
		broken := newHarness(t)
		broken.app.Close() // the database is closed under the running server
		resp := broken.get("/healthz")
		// 503 is what makes the platform stop sending traffic and restart.
		wantEqual(t, "status", resp.Code, http.StatusServiceUnavailable)
	})

	t.Run("home page", func(t *testing.T) {
		resp := h.get("/")
		wantEqual(t, "status", resp.Code, http.StatusOK)
		page := resp.Body.String()
		// The two labels the demo spec requires wherever the demo shows up.
		wantContains(t, page, "Demo, not production.")
		wantContains(t, page, "not affiliated with Beds24")
		// The one thing a visitor needs: the address to paste into an app.
		wantContains(t, page, mcpURL)
		wantContains(t, resp.Header().Get("Content-Security-Policy"), "default-src 'none'")
		wantEqual(t, "X-Frame-Options", resp.Header().Get("X-Frame-Options"), "DENY")
		if strings.Contains(page, "<script") {
			t.Error("the home page contains a script")
		}
	})

	t.Run("the connector has a picture, and says where it is", func(t *testing.T) {
		for _, path := range []string{"/icon.png", "/favicon.ico"} {
			resp := h.get(path)
			wantEqual(t, "status of "+path, resp.Code, http.StatusOK)
			wantEqual(t, "content type of "+path, resp.Header().Get("Content-Type"), "image/png")
			if !strings.HasPrefix(resp.Body.String(), "\x89PNG\r\n") {
				t.Errorf("%s is not a PNG file", path)
			}
		}
		// An app learns the address when it asks the server who it is.
		s := h.mcpSession(h.connect(h.fake.InviteCode(ownerA)).Access)
		info := s.InitializeResult().ServerInfo
		if len(info.Icons) != 1 {
			t.Fatalf("the server names %d icons, want 1", len(info.Icons))
		}
		wantEqual(t, "icon address", info.Icons[0].Source, issuer+"/icon.png")
		wantEqual(t, "icon type", info.Icons[0].MIMEType, "image/png")
		// The pages may load pictures from this server and from nowhere else.
		wantContains(t, h.get("/").Header().Get("Content-Security-Policy"), "img-src 'self'")
	})

	t.Run("every response carries the baseline headers", func(t *testing.T) {
		for _, path := range []string{"/", "/healthz", "/.well-known/oauth-authorization-server", "/no-such-page"} {
			headers := h.get(path).Header()
			wantEqual(t, path+" X-Content-Type-Options", headers.Get("X-Content-Type-Options"), "nosniff")
			wantEqual(t, path+" Referrer-Policy", headers.Get("Referrer-Policy"), "no-referrer")
			wantContains(t, headers.Get("Strict-Transport-Security"), "max-age=31536000")
		}
	})

	t.Run("unknown pages are not found", func(t *testing.T) {
		for _, path := range []string{"/no-such-page", "/mcp/extra", "/healthz/extra", "/.env", "/admin"} {
			wantEqual(t, "status of "+path, h.get(path).Code, http.StatusNotFound)
		}
	})

	t.Run("the MCP endpoint only answers POST", func(t *testing.T) {
		// The server is stateless: there is no stream to open with GET and
		// no session to end with DELETE.
		token := h.connect(h.fake.InviteCode(ownerA)).Access
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			req := httptest.NewRequest(method, mcpURL, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Accept", "application/json, text/event-stream")
			wantEqual(t, "status of "+method, h.do(req).Code, http.StatusMethodNotAllowed)
		}
	})

	t.Run("a web page on another site may call the endpoints", func(t *testing.T) {
		// Browser-based MCP apps (and the MCP Inspector) call from their own
		// origin. That is safe to allow because nothing here uses cookies:
		// a caller without a token gets nothing.
		preflight := httptest.NewRequest(http.MethodOptions, mcpURL, nil)
		preflight.Header.Set("Origin", "https://app.example")
		preflight.Header.Set("Access-Control-Request-Method", "POST")
		preflight.Header.Set("Access-Control-Request-Headers", "authorization, content-type, mcp-protocol-version")
		resp := h.do(preflight)
		wantEqual(t, "preflight status", resp.Code, http.StatusNoContent)
		wantEqual(t, "allowed origin", resp.Header().Get("Access-Control-Allow-Origin"), "*")
		wantContains(t, resp.Header().Get("Access-Control-Allow-Headers"), "authorization")
		// "Allow any origin" must never be combined with credentials.
		wantEqual(t, "Access-Control-Allow-Credentials", resp.Header().Get("Access-Control-Allow-Credentials"), "")

		// A browser must be able to read the sign-in challenge on a 401.
		unauthenticated := httptest.NewRequest(http.MethodPost, mcpURL, strings.NewReader(`{}`))
		unauthenticated.Header.Set("Origin", "https://app.example")
		challenge := h.do(unauthenticated)
		wantEqual(t, "status without a token", challenge.Code, http.StatusUnauthorized)
		wantContains(t, challenge.Header().Get("Access-Control-Expose-Headers"), "WWW-Authenticate")
	})

	t.Run("a request that is too large is refused, not read", func(t *testing.T) {
		token := h.connect(h.fake.InviteCode(ownerA)).Access
		huge := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_booking","arguments":{"pad":"` + strings.Repeat("x", 1<<20) + `"}}}`
		req := httptest.NewRequest(http.MethodPost, mcpURL, strings.NewReader(huge))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		wantEqual(t, "status of a 1 MB request", h.do(req).Code, http.StatusRequestEntityTooLarge)
	})
}
