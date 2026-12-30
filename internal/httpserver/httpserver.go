// Package httpserver assembles the one HTTP handler the server exposes.
//
// The addresses it serves:
//
//	POST /mcp                                the MCP endpoint (needs a token)
//	GET  /.well-known/oauth-protected-resource[/mcp]   "where do I sign in?"
//	GET  /.well-known/oauth-authorization-server       "how do I sign in?"
//	POST /register, GET+POST /authorize, POST /token, POST /revoke   sign-in
//	GET  /healthz                            for the hosting platform
//	GET  /                                   a page for people who open the address
//	GET  /icon.png, /favicon.ico             the picture apps show next to the connector
//
// Everything about signing in lives in package signin and everything about
// tools in package tools. This package only connects them to the network and
// adds what every request needs: a log line, security headers, and recovery
// from a crash in one request.
package httpserver

import (
	"context"
	"embed"
	"encoding/json"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sliproad/beds24-mcp/internal/signin"
	"github.com/sliproad/beds24-mcp/internal/store"
)

//go:embed home.html
var homeFiles embed.FS

// iconPNG is Slip Road's mark, 512 pixels square. Apps show it next to the
// connector's name, and browsers in the tab of its pages.
//
//go:embed icon.png
var iconPNG []byte

// IconPath is where the icon is served.
const IconPath = "/icon.png"

// Options is what New needs.
type Options struct {
	// PublicURL is the server's public address without a trailing slash.
	PublicURL string
	Version   string
	Notice    string // the "demo, unofficial" line shown on the home page
	Links     Links

	Logger *slog.Logger
	Store  *store.Store
	SignIn *signin.Server
	MCP    *mcp.Server
}

// Links are the addresses shown on the home page.
type Links struct {
	Repository string
	Privacy    string
	Support    string // an e-mail address
}

// New returns the handler for the whole server.
// maxMCPRequestBytes is the largest request body the MCP endpoint reads.
const maxMCPRequestBytes = 256 << 10 // 256 KiB

func New(o Options) http.Handler {
	mux := http.NewServeMux()

	// --- Sign-in -------------------------------------------------------------
	o.SignIn.Register(mux)

	// --- The MCP endpoint ----------------------------------------------------
	//
	// Three layers, from the inside out:
	//
	// 1. The SDK's Streamable HTTP handler speaks the MCP protocol.
	//
	//    Stateless: every request stands on its own. The server keeps no
	//    session in memory, so it can be restarted or stopped while idle
	//    without anyone noticing, and the newest protocol revision
	//    (2026-07-28) requires it. Everything a request needs to be
	//    understood (who is asking) comes with it, in the access token.
	//
	//    JSONResponse: answer with one plain JSON document instead of an
	//    event stream. A stream is for servers that send progress messages
	//    while a tool runs; ours answer in one piece, and plain JSON passes
	//    through every proxy without special treatment.
	streamable := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return o.MCP },
		&mcp.StreamableHTTPOptions{
			Stateless:    true,
			JSONResponse: true,
			Logger:       o.Logger,
			// If the app gives up on a request, stop working on it.
			PropagateRequestCancellation: true,
			// The largest thing any tool takes is a note of 500 characters,
			// so a request is a few kilobytes. The SDK's default limit is
			// 4 MB; a tighter one means a caller cannot make the server hold
			// megabytes in memory per request.
			MaxRequestBodyBytes: maxMCPRequestBytes,
		},
	)

	// 2. The SDK's bearer-token check. It reads the Authorization header,
	//    asks our verifier whether the token is good, and hands the answer
	//    (which account, which scopes) to the tools.
	//
	//    Without a valid token it answers 401 with a WWW-Authenticate header
	//    that points to the resource metadata. That 401 is not a failure: it
	//    is how an app that has never seen this server learns that it must
	//    sign in, and where. Claude starts the sign-in from exactly this
	//    response.
	//
	//    No scope is demanded here, on purpose. Which scope a call needs
	//    depends on the tool, and each tool checks its own (tools.bind).
	//    Leaving "scope" out of the challenge makes apps ask for every scope
	//    listed in the resource metadata, which is what a first connection
	//    should request.
	protected := auth.RequireBearerToken(o.SignIn.VerifyToken, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: o.SignIn.ResourceMetadataURL(),
	})(streamable)

	// 3. CORS headers, so that browser-based MCP apps can call the endpoint.
	mux.Handle("/mcp", allowCrossOrigin(protected))

	// --- For the platform and for people ------------------------------------
	mux.HandleFunc("GET /healthz", health(o.Store, o.Version))
	mux.Handle("GET /{$}", home(o)) // {$} matches "/" exactly, not every path
	// The same picture under two addresses: the one the server names when an
	// app asks who it is, and the one a browser asks for without being told.
	mux.HandleFunc("GET "+IconPath, icon)
	mux.HandleFunc("GET /favicon.ico", icon)

	// --- Around everything ----------------------------------------------------
	var handler http.Handler = mux
	handler = securityHeaders(handler, strings.HasPrefix(o.PublicURL, "https://"))
	handler = logRequests(handler, o.Logger)
	handler = recoverFromPanic(handler, o.Logger)
	return handler
}

// health answers the hosting platform's question "are you alive?". It checks
// the one thing the server cannot work without: its database.
func health(st *store.Store, version string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		status, body := http.StatusOK, map[string]string{"status": "ok", "version": version}
		if err := st.Ping(ctx); err != nil {
			// 503 tells the platform to stop sending traffic here and, if it
			// lasts, to restart the machine.
			status, body = http.StatusServiceUnavailable, map[string]string{"status": "unavailable"}
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
}

// icon serves the connector's picture.
func icon(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	// It changes only with a new version of the server; a day is short
	// enough for that and long enough to spare the round trips.
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(iconPNG)
}

// home serves a small page for people who open the server's address in a
// browser. An MCP server has nothing to show there, so the page says what
// this is and how to use it.
func home(o Options) http.Handler {
	page := template.Must(template.ParseFS(homeFiles, "home.html"))
	data := struct {
		Notice     string
		MCPURL     string
		Version    string
		Links      Links
		StyleNonce string
	}{Notice: o.Notice, MCPURL: o.PublicURL + "/mcp", Version: o.Version, Links: o.Links}

	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		view := data
		view.StyleNonce = signin.NewNonce()
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("X-Frame-Options", "DENY")
		// Nothing may be loaded except the page's own style block and
		// pictures from this server, which is the icon in the browser's tab.
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'nonce-"+view.StyleNonce+"'; img-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if err := page.Execute(w, view); err != nil {
			o.Logger.Error("rendering home page", "error", err)
		}
	})
}
