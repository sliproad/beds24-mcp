package signin

import (
	"encoding/json"
	"net/http"
)

// handleServerMetadata serves the authorization server metadata (RFC 8414):
// one JSON file that tells an app where our endpoints are and what we
// support. Apps read it before they do anything else, and they decide how to
// behave from what they find. Several of the values below are there because
// Claude or ChatGPT looks for exactly that value.
func (s *Server) handleServerMetadata(w http.ResponseWriter, _ *http.Request) {
	// Apps cache this file for about five minutes anyway; saying so lets
	// proxies and browsers do the same.
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSONCacheable(w, http.StatusOK, map[string]any{
		"issuer":                 s.opts.Issuer,
		"authorization_endpoint": s.opts.Issuer + "/authorize",
		"token_endpoint":         s.opts.Issuer + "/token",
		"registration_endpoint":  s.opts.Issuer + "/register",
		"revocation_endpoint":    s.opts.Issuer + "/revoke",

		"scopes_supported":         s.scopeNames(),
		"response_types_supported": []string{"code"},
		"response_modes_supported": []string{"query"},
		"grant_types_supported":    []string{"authorization_code", "refresh_token"},

		// "none" means apps are public clients: they prove themselves with
		// PKCE, not with a client secret. Claude uses a client metadata
		// document only when it finds both this value and the "…document
		// supported" flag below.
		"token_endpoint_auth_methods_supported":      []string{"none"},
		"revocation_endpoint_auth_methods_supported": []string{"none"},

		// The MCP specification tells apps to refuse a server that does not
		// advertise PKCE with S256.
		"code_challenge_methods_supported": []string{"S256"},

		// Apps may identify themselves with a URL (see clients.go).
		"client_id_metadata_document_supported": true,

		// Every answer from /authorize carries an "iss" parameter naming
		// this server (RFC 9207), so an app talking to several servers can
		// tell which one answered. ChatGPT requires it for its standard
		// return address.
		"authorization_response_iss_parameter_supported": true,
	})
}

// writeJSON sends v as JSON and forbids caching. Almost everything this
// package sends as JSON is, or sits next to, a secret; RFC 6749 section 5.1
// requires these headers on token responses, and they do no harm elsewhere.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSONCacheable(w, status, v)
}

// writeJSONCacheable sends v as JSON without touching the caching headers.
func writeJSONCacheable(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	// Encoding a map of plain values cannot fail; a failure to write means
	// the caller has gone, and there is nobody left to tell.
	_ = json.NewEncoder(w).Encode(v)
}

// writeOAuthError sends an error in the shape OAuth defines (RFC 6749
// section 5.2): a short machine-readable code and a sentence for humans.
func writeOAuthError(w http.ResponseWriter, status int, code, description string) {
	writeJSON(w, status, map[string]string{
		"error":             code,
		"error_description": description,
	})
}
