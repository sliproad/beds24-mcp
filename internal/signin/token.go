package signin

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/sliproad/beds24-mcp/internal/secret"
	"github.com/sliproad/beds24-mcp/internal/store"
)

// handleToken is the endpoint the app itself calls, never a browser. It does
// two things:
//
//   - grant_type=authorization_code: swap the one-time code from the connect
//     page for an access token and a refresh token.
//   - grant_type=refresh_token: swap a refresh token for a new pair, when
//     the access token has run out.
//
// Claude gives this endpoint 10 seconds to answer (30 for a refresh), so it
// does nothing slow: two short database transactions and no call to the
// vendor.
func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	now := s.opts.Now()
	if !s.tokenLimit.allow(s.opts.ClientIP(r), now) {
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "Too many token requests from this address. Try again shortly.")
		return
	}

	// RFC 6749 section 4.1.3: the body is a form, not JSON. ParseForm only
	// reads a body that says so in its Content-Type header.
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "The request body could not be read as a form.")
		return
	}
	form := r.PostForm

	switch form.Get("grant_type") {
	case "authorization_code":
		s.exchangeCode(w, r, form, now)
	case "refresh_token":
		s.refreshTokens(w, r, form, now)
	case "":
		writeOAuthError(w, http.StatusBadRequest, "invalid_request",
			"grant_type is required. Send the parameters as application/x-www-form-urlencoded.")
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type",
			"Supported grant types: authorization_code, refresh_token.")
	}
}

// exchangeCode turns an authorization code into tokens.
func (s *Server) exchangeCode(w http.ResponseWriter, r *http.Request, form url.Values, now time.Time) {
	code := form.Get("code")
	verifier := form.Get("code_verifier")
	clientID := form.Get("client_id")
	if code == "" || verifier == "" || clientID == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "code, code_verifier and client_id are required.")
		return
	}

	// Redeeming marks the code as used before anything else is checked. A
	// code therefore gets exactly one attempt, right or wrong: nobody can
	// try verifier after verifier against the same code.
	stored, grant, err := s.opts.Store.RedeemAuthCode(r.Context(), secret.Hash(code), now)
	switch {
	case errors.Is(err, store.ErrReused):
		s.opts.Logger.Warn("authorization code used twice; grant revoked")
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "This code was already used.")
		return
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrExpired):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "This code is not valid or has expired.")
		return
	case err != nil:
		s.opts.Logger.Error("redeeming authorization code", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "The code could not be checked.")
		return
	}

	// The code must come back from the same app, with the same return
	// address, that it was issued to.
	if !secret.Equal(clientID, stored.ClientID) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "This code was issued to a different client.")
		return
	}
	// OAuth 2.1 no longer requires redirect_uri here, because PKCE does the
	// same job better. If an app sends it anyway, it has to match.
	if redirectURI := form.Get("redirect_uri"); redirectURI != "" && redirectURI != stored.RedirectURI {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri does not match the authorization request.")
		return
	}
	// PKCE, second half: the app shows the secret whose hash it sent to
	// /authorize. See startAuthorize for the first half.
	if !pkceMatches(verifier, stored.CodeChallenge) {
		s.opts.Logger.Warn("PKCE check failed", "client_id", stored.ClientID)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "code_verifier does not match the code_challenge.")
		return
	}
	if resource := form.Get("resource"); resource != "" && !oauthex.MatchesResource([]string{resource}, grant.Resource) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "This server only issues tokens for "+grant.Resource+".")
		return
	}

	pair, access, refresh := s.newTokenPair(now)
	if err := s.opts.Store.SaveTokens(r.Context(), grant.ID, pair); err != nil {
		s.opts.Logger.Error("saving tokens", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "The tokens could not be saved.")
		return
	}
	s.writeTokens(w, access, refresh, grant.Scopes)
}

// refreshTokens swaps a refresh token for a new access and refresh token.
func (s *Server) refreshTokens(w http.ResponseWriter, r *http.Request, form url.Values, now time.Time) {
	refreshToken := form.Get("refresh_token")
	clientID := form.Get("client_id")
	if refreshToken == "" || clientID == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "refresh_token and client_id are required.")
		return
	}

	// A "scope" parameter is ignored on purpose. The new tokens always carry
	// exactly what the person approved, never more; the answer says which.
	pair, access, refresh := s.newTokenPair(now)
	grant, err := s.opts.Store.RotateRefreshToken(r.Context(), secret.Hash(refreshToken), clientID, now, s.opts.RefreshGrace, pair)
	switch {
	case errors.Is(err, store.ErrReused):
		s.opts.Logger.Warn("refresh token used twice; grant revoked")
		// Claude's guidance: always answer with invalid_grant when a
		// refresh token is no good, so the app knows to ask the person to
		// connect again instead of retrying.
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "This refresh token was already used. Connect again.")
		return
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrExpired):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "This refresh token is not valid or has expired. Connect again.")
		return
	case err != nil:
		s.opts.Logger.Error("rotating refresh token", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "The token could not be refreshed.")
		return
	}
	s.writeTokens(w, access, refresh, grant.Scopes)
}

// handleRevoke implements token revocation (RFC 7009): the app says "forget
// this token", typically when the person disconnects the connector.
//
// Revoking either token ends the whole grant. If that was the last app using
// the account, the vendor credentials are deleted here and cancelled at the
// vendor.
func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	if err := r.ParseForm(); err != nil || r.PostForm.Get("token") == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "token is required, sent as application/x-www-form-urlencoded.")
		return
	}
	orphan, err := s.opts.Store.RevokeToken(r.Context(), secret.Hash(r.PostForm.Get("token")))
	if err != nil {
		s.opts.Logger.Error("revoking token", "error", err)
		// RFC 7009 section 2.2.1 names 503 for "try again later".
		writeOAuthError(w, http.StatusServiceUnavailable, "server_error", "The token could not be revoked. Try again.")
		return
	}
	if orphan != nil {
		s.forgetAccount(*orphan)
	}
	// RFC 7009: answer 200 whether or not the token existed. Telling the
	// two cases apart would let a caller test whether a guessed token is
	// real.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

// VerifyToken checks the access token on a request to the MCP endpoint. It
// has the signature the MCP SDK's auth middleware expects.
//
// A token is accepted when it is one we issued, has not expired, and was
// issued for this MCP server and no other.
func (s *Server) VerifyToken(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	grant, expires, err := s.opts.Store.LookupAccessToken(ctx, secret.Hash(token), s.opts.Now())
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrExpired) {
		// Wrapping auth.ErrInvalidToken makes the middleware answer 401,
		// which tells the app to refresh its token or sign in again.
		return nil, fmt.Errorf("%w: unknown or expired", auth.ErrInvalidToken)
	}
	if err != nil {
		return nil, err // answered as 500: our fault, not the token's
	}
	// The "audience" check. Every token is stored with the address it was
	// issued for. With one MCP server per deployment this always matches;
	// the check is what keeps that true if two servers ever share a database.
	if !oauthex.MatchesResource([]string{grant.Resource}, s.opts.Resource) {
		return nil, fmt.Errorf("%w: issued for another server", auth.ErrInvalidToken)
	}
	return &auth.TokenInfo{
		Scopes:     grant.Scopes,
		Expiration: expires,
		// UserID is what the tools use to find the right vendor account. It
		// is our own random account id, never the vendor's.
		UserID: grant.AccountID,
		Extra:  map[string]any{"client": grant.ClientName},
	}, nil
}

// Sweep deletes everything that has expired and cancels vendor credentials
// that nothing refers to any more. Call it every few minutes.
func (s *Server) Sweep(ctx context.Context) error {
	// A registration that has backed no connection for 90 days is removed.
	orphans, err := s.opts.Store.Sweep(ctx, s.opts.Now(), 90*24*time.Hour)
	if err != nil {
		return err
	}
	for _, account := range orphans {
		s.forgetAccount(account)
	}
	return nil
}

// forgetAccount finishes the removal of an account whose row is already
// gone: it cancels the credentials at the vendor.
func (s *Server) forgetAccount(account store.Account) {
	credentials, err := s.opts.Keys.Open(account.Credentials, store.CredentialsBinding(account.ID))
	if err != nil {
		s.opts.Logger.Error("decrypting credentials of a removed account", "account_id", account.ID, "error", err)
		return
	}
	s.disconnect(credentials)
	s.opts.Logger.Info("account disconnected", "account_id", account.ID, "vendor_account", account.VendorAccount)
}

// newTokenPair makes a new access and refresh token. It returns the record
// to store (hashes only) and the two token values to send to the app. The
// values exist in this process only until the response is written.
func (s *Server) newTokenPair(now time.Time) (pair store.TokenPair, access, refresh string) {
	access, refresh = secret.NewToken(), secret.NewToken()
	return store.TokenPair{
		AccessHash:     secret.Hash(access),
		AccessExpires:  now.Add(s.opts.AccessTokenTTL),
		RefreshHash:    secret.Hash(refresh),
		RefreshExpires: now.Add(s.opts.RefreshTokenTTL),
	}, access, refresh
}

// writeTokens sends the token response defined in RFC 6749 section 5.1.
func (s *Server) writeTokens(w http.ResponseWriter, access, refresh string, scopes []string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(s.opts.AccessTokenTTL.Seconds()),
		"refresh_token": refresh,
		// Always say what was granted: it can be less than what was asked.
		"scope": strings.Join(scopes, " "),
	})
}

// pkceMatches reports whether verifier is the secret whose SHA-256 is
// challenge (RFC 7636, method S256).
func pkceMatches(verifier, challenge string) bool {
	// RFC 7636 section 4.1: 43 to 128 characters.
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return secret.Equal(base64.RawURLEncoding.EncodeToString(sum[:]), challenge)
}
