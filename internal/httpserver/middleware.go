package httpserver

import (
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"
)

// A "middleware" is a function that wraps a handler to do something before
// or after every request. The ones in this file are wrapped around the whole
// server in New.

// allowCrossOrigin adds the CORS headers that let a web page on another
// origin call the MCP endpoint. Browser-based MCP apps, such as the MCP
// Inspector, need them.
//
// Opening the endpoint to every origin is safe because it does not use
// cookies. A request is only accepted with an access token in its
// Authorization header, and a website cannot make a visitor's browser add
// that header: there is no ambient login for a hostile page to ride on.
func allowCrossOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		// Let the page read the two response headers it needs: the sign-in
		// challenge on a 401, and the session id some protocol versions use.
		h.Set("Access-Control-Expose-Headers", "WWW-Authenticate, Mcp-Session-Id")

		if r.Method == http.MethodOptions {
			// The browser asks before the real request ("preflight") which
			// methods and headers are allowed. The request headers it names
			// are echoed back: with no cookies in play, no header is
			// dangerous to allow.
			h.Set("Access-Control-Allow-Methods", "POST, GET, DELETE, OPTIONS")
			if requested := r.Header.Get("Access-Control-Request-Headers"); requested != "" {
				h.Set("Access-Control-Allow-Headers", requested)
			}
			h.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// securityHeaders sets headers that are right for every response.
func securityHeaders(next http.Handler, https bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		// Never let a browser guess a content type other than the one sent.
		h.Set("X-Content-Type-Options", "nosniff")
		// Never tell other sites which page a visitor came from.
		h.Set("Referrer-Policy", "no-referrer")
		// This is a service endpoint, not a website to be found by search.
		h.Set("X-Robots-Tag", "noindex")
		if https {
			// Tell browsers to use HTTPS for this host from now on, even if
			// someone types or links plain http.
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

// logRequests writes one line per request: method, path, status and time
// taken. It logs the path only. Query strings, headers and bodies are never
// logged, because that is where codes, tokens and guest names travel.
func logRequests(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(recorder, r)

		level := slog.LevelInfo
		if r.URL.Path == "/healthz" {
			level = slog.LevelDebug // every few seconds, and never interesting
		}
		logger.Log(r.Context(), level, "request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", recorder.status,
			"ms", time.Since(started).Milliseconds())
	})
}

// statusRecorder remembers the status code a handler sent, for the log.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

// Unwrap lets the standard library reach the real writer through this
// wrapper, so features such as flushing a stream keep working.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// Flush passes a flush through. The MCP SDK asks for it when it streams.
func (r *statusRecorder) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// recoverFromPanic turns a crash inside one request into a 500 for that
// request and a log entry with the stack, so that one bug cannot take down
// the server for everyone.
func recoverFromPanic(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if crash := recover(); crash != nil {
				// http.ErrAbortHandler is the standard library's own signal
				// to drop a connection; pass it on untouched.
				if crash == http.ErrAbortHandler {
					panic(crash)
				}
				logger.Error("panic while handling request",
					"path", r.URL.Path, "panic", crash, "stack", string(debug.Stack()))
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}
