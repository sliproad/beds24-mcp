package app_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestDiscoveryTellsAnAppWhereToSignIn follows the first three requests an
// app makes when it meets this server for the first time. Claude and ChatGPT
// both start exactly like this.
func TestDiscoveryTellsAnAppWhereToSignIn(t *testing.T) {
	h := newHarness(t)

	// 1. A call without a token is answered with 401 and a pointer.
	req := httptest.NewRequest(http.MethodPost, mcpURL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	unauthenticated := h.do(req)
	wantEqual(t, "status without a token", unauthenticated.Code, http.StatusUnauthorized)
	challenge := unauthenticated.Header().Get("WWW-Authenticate")
	const metadataURL = issuer + "/.well-known/oauth-protected-resource/mcp"
	wantContains(t, challenge, `resource_metadata="`+metadataURL+`"`)

	// 2. The pointer leads to the protected resource metadata. It is served
	//    at the path-specific address and at the general one.
	for _, path := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"} {
		resource := decode(t, h.get(path))
		// Claude requires this to equal the address the person typed.
		wantEqual(t, path+" resource", resource["resource"], any(mcpURL))
		wantEqual(t, path+" authorization server", toText(resource["authorization_servers"]), issuer)
		wantEqual(t, path+" scopes", toText(resource["scopes_supported"]), "bookings:read\nbookings:write")
	}

	// 3. The authorization server describes itself.
	server := decode(t, h.get("/.well-known/oauth-authorization-server"))
	for field, want := range map[string]any{
		"issuer":                 issuer, // must equal the entry in the resource metadata exactly
		"authorization_endpoint": issuer + "/authorize",
		"token_endpoint":         issuer + "/token",
		"registration_endpoint":  issuer + "/register",
		"revocation_endpoint":    issuer + "/revoke",
		// The two values Claude needs before it uses a metadata document,
		// and the one ChatGPT needs for its standard return address.
		"client_id_metadata_document_supported":          true,
		"authorization_response_iss_parameter_supported": true,
	} {
		wantEqual(t, field, server[field], want)
	}
	wantEqual(t, "PKCE methods", toText(server["code_challenge_methods_supported"]), "S256")
	wantEqual(t, "client authentication", toText(server["token_endpoint_auth_methods_supported"]), "none")

	// A token that is not ours is refused the same way, with a reason.
	forged := httptest.NewRequest(http.MethodPost, mcpURL, strings.NewReader(`{}`))
	forged.Header.Set("Authorization", "Bearer not-a-token-we-issued")
	refused := h.do(forged)
	wantEqual(t, "status with a forged token", refused.Code, http.StatusUnauthorized)
	wantContains(t, refused.Header().Get("WWW-Authenticate"), `error="invalid_token"`)
}

// TestConnectPage checks what the person sees, and that the page cannot be
// framed or scripted.
func TestConnectPage(t *testing.T) {
	h := newHarness(t)
	_, challenge := pkce()
	clientID := h.registerApp(appCallback)

	page := h.get(authorizeURL(clientID, appCallback, challenge))
	html := page.Body.String()

	// The labels the demo spec requires wherever the connector shows itself.
	wantContains(t, html, "Demo, not production.")
	wantContains(t, html, "not affiliated with Beds24")
	// Where the browser goes next is always shown.
	wantContains(t, html, "<strong>app.test</strong>")
	// An app that registered itself is not presented as verified.
	wantContains(t, html, "its name has not been checked")
	// Both permissions are explained in words.
	wantContains(t, html, "See your properties")
	wantContains(t, html, "Every change is shown as a preview first")

	policy := page.Header().Get("Content-Security-Policy")
	wantContains(t, policy, "default-src 'none'") // which also means: no scripts at all
	wantContains(t, policy, "frame-ancestors 'none'")
	wantContains(t, policy, "base-uri 'none'")
	// Deliberately absent. Chrome applies form-action to every redirect
	// after the form is sent, including wherever the app's own return
	// address redirects to next, which this server cannot know. A rule here
	// would break sign-in in Chrome for any app that does that.
	if strings.Contains(policy, "form-action") {
		t.Errorf("the connect page restricts form-action, which breaks return redirects in Chrome: %s", policy)
	}
	wantEqual(t, "X-Frame-Options", page.Header().Get("X-Frame-Options"), "DENY")
	wantEqual(t, "Cache-Control", page.Header().Get("Cache-Control"), "no-store")
	if strings.Contains(html, "<script") {
		t.Error("the connect page contains a script")
	}
}

// TestInviteCodeProblemsAreExplainedOnThePage: when the person's invite code
// is no good, the page says why and nothing is issued.
func TestInviteCodeProblemsAreExplainedOnThePage(t *testing.T) {
	h := newHarness(t)
	_, challenge := pkce()
	clientID := h.registerApp(appCallback)

	t.Run("a code Beds24 does not know", func(t *testing.T) {
		_, ticket := h.openConnectPage(clientID, appCallback, challenge)
		page := h.submitConnectPage(ticket, "no-such-code")
		wantEqual(t, "status", page.Code, http.StatusBadRequest)
		wantContains(t, page.Body.String(), "Beds24 did not accept that invite code")
		wantEqual(t, "redirect", page.Header().Get("Location"), "")
	})

	t.Run("a code without the permissions the tools need", func(t *testing.T) {
		_, ticket := h.openConnectPage(clientID, appCallback, challenge)
		tooNarrow := h.fake.InviteCode(ownerA, "read:bookings", "read:properties")
		page := h.submitConnectPage(ticket, tooNarrow)
		wantEqual(t, "status", page.Code, http.StatusBadRequest)
		wantContains(t, page.Body.String(), "bookings-personal (read)")
		wantContains(t, page.Body.String(), "inventory (read)")
		// Beds24 issued a token for that code. We could not use it, so it
		// must have been cancelled again, not left active.
		wantEqual(t, "Beds24 tokens left active", h.fake.RefreshTokens(), 0)
	})

	t.Run("a code that Beds24 no longer accepts", func(t *testing.T) {
		// The stand-in for Beds24 lets a code be used once. Whether the
		// real one does is not documented; what matters here is that a code
		// Beds24 turns down a second time is explained like any other.
		code := h.fake.InviteCode(ownerA)
		h.connectAs(clientID, appCallback, code)
		_, ticket := h.openConnectPage(clientID, appCallback, challenge)
		page := h.submitConnectPage(ticket, code)
		wantContains(t, page.Body.String(), "Beds24 did not accept that invite code")
	})

	t.Run("cancel sends the person back with access_denied", func(t *testing.T) {
		_, ticket := h.openConnectPage(clientID, appCallback, challenge)
		sent := h.postForm("/authorize", url.Values{"request": {ticket}, "action": {"cancel"}}, sameSite)
		wantEqual(t, "status", sent.Code, http.StatusSeeOther)
		back, _ := url.Parse(sent.Header().Get("Location"))
		wantEqual(t, "error", back.Query().Get("error"), "access_denied")
		wantEqual(t, "state", back.Query().Get("state"), "state-from-the-app")
		wantEqual(t, "iss", back.Query().Get("iss"), issuer)
	})
}

// TestRequestsThatMustNotBeTrusted covers the checks that protect the person
// from a hostile app or website.
func TestRequestsThatMustNotBeTrusted(t *testing.T) {
	h := newHarness(t)
	_, challenge := pkce()
	clientID := h.registerApp(appCallback)

	t.Run("an unknown app gets an error page, not a redirect", func(t *testing.T) {
		page := h.get(authorizeURL("client_that_never_registered", appCallback, challenge))
		wantEqual(t, "status", page.Code, http.StatusBadRequest)
		wantEqual(t, "redirect", page.Header().Get("Location"), "")
		wantContains(t, page.Body.String(), "This app is not known here")
	})

	t.Run("an unregistered return address gets an error page, not a redirect", func(t *testing.T) {
		// The classic attack: a real client_id with the attacker's address.
		page := h.get(authorizeURL(clientID, "https://attacker.test/collect", challenge))
		wantEqual(t, "status", page.Code, http.StatusBadRequest)
		wantEqual(t, "redirect", page.Header().Get("Location"), "")
		// A near miss is still a miss.
		page = h.get(authorizeURL(clientID, appCallback+"/", challenge))
		wantEqual(t, "status for a near match", page.Code, http.StatusBadRequest)
	})

	t.Run("a request without PKCE is sent back with an error", func(t *testing.T) {
		query := url.Values{"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {appCallback}, "state": {"s1"}}
		sent := h.get("/authorize?" + query.Encode())
		wantEqual(t, "status", sent.Code, http.StatusFound)
		back, _ := url.Parse(sent.Header().Get("Location"))
		wantEqual(t, "error", back.Query().Get("error"), "invalid_request")
		wantEqual(t, "state", back.Query().Get("state"), "s1")
		// Errors name the server too (RFC 9207), or ChatGPT rejects them.
		wantEqual(t, "iss", back.Query().Get("iss"), issuer)
	})

	t.Run("a token for some other server is not offered", func(t *testing.T) {
		query := url.Values{
			"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {appCallback},
			"code_challenge": {challenge}, "code_challenge_method": {"S256"},
			"resource": {"https://some-other-server.test/mcp"},
		}
		sent := h.get("/authorize?" + query.Encode())
		back, _ := url.Parse(sent.Header().Get("Location"))
		wantEqual(t, "error", back.Query().Get("error"), "invalid_target")
	})

	t.Run("a form posted from another website is blocked", func(t *testing.T) {
		_, ticket := h.openConnectPage(clientID, appCallback, challenge)
		form := url.Values{"request": {ticket}, "credential": {h.fake.InviteCode(ownerA)}, "action": {"connect"}}
		blocked := h.postForm("/authorize", form, map[string]string{"Origin": "https://attacker.test", "Sec-Fetch-Site": "cross-site"})
		wantEqual(t, "status", blocked.Code, http.StatusForbidden)
		wantEqual(t, "redirect", blocked.Header().Get("Location"), "")
	})

	t.Run("a tampered or expired page is refused", func(t *testing.T) {
		_, ticket := h.openConnectPage(clientID, appCallback, challenge)
		tampered := h.submitConnectPage(ticket+"x", h.fake.InviteCode(ownerA))
		wantEqual(t, "status for a tampered ticket", tampered.Code, http.StatusBadRequest)

		h.clock.Advance(16 * time.Minute) // a page works for 15
		expired := h.submitConnectPage(ticket, h.fake.InviteCode(ownerA))
		wantEqual(t, "status for an expired ticket", expired.Code, http.StatusBadRequest)
		wantContains(t, expired.Body.String(), "This page has expired")
	})

	t.Run("registration refuses return addresses that are not https or local", func(t *testing.T) {
		for _, bad := range []string{"http://app.test/callback", "javascript:alert(1)", "https://app.test/cb#fragment", "myapp://callback"} {
			resp := h.postJSON("/register", map[string]any{"redirect_uris": []string{bad}})
			wantEqual(t, "status for "+bad, resp.Code, http.StatusBadRequest)
		}
	})
}

// TestCodesAndPKCE checks the token endpoint's own rules.
func TestCodesAndPKCE(t *testing.T) {
	// start returns a fresh one-time code and what is needed to redeem it.
	start := func(h *harness) (clientID, code, verifier string) {
		verifier, challenge := pkce()
		clientID = h.registerApp(appCallback)
		_, ticket := h.openConnectPage(clientID, appCallback, challenge)
		sent := h.submitConnectPage(ticket, h.fake.InviteCode(ownerA))
		back, _ := url.Parse(sent.Header().Get("Location"))
		return clientID, back.Query().Get("code"), verifier
	}
	exchange := func(h *harness, clientID, code, verifier string) *httptest.ResponseRecorder {
		return h.postForm("/token", url.Values{
			"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier},
			"client_id": {clientID}, "redirect_uri": {appCallback},
		}, nil)
	}

	t.Run("the wrong PKCE secret gets nothing", func(t *testing.T) {
		h := newHarness(t)
		clientID, code, _ := start(h)
		resp := exchange(h, clientID, code, "a-different-verifier-that-is-also-long-enough-to-pass")
		wantEqual(t, "status", resp.Code, http.StatusBadRequest)
		wantEqual(t, "error", decode(t, resp)["error"], any("invalid_grant"))
	})

	t.Run("a code works once, and a second use revokes what the first one got", func(t *testing.T) {
		h := newHarness(t)
		clientID, code, verifier := start(h)

		first := exchange(h, clientID, code, verifier)
		wantEqual(t, "first use", first.Code, http.StatusOK)
		access := decode(t, first)["access_token"].(string)
		wantEqual(t, "token works", h.statusWithToken(access), http.StatusOK)

		second := exchange(h, clientID, code, verifier)
		wantEqual(t, "second use", second.Code, http.StatusBadRequest)
		wantEqual(t, "error", decode(t, second)["error"], any("invalid_grant"))
		// Two uses mean the code leaked. The tokens from the first use are
		// withdrawn, because we cannot tell which caller was the real app.
		wantEqual(t, "token after the code was reused", h.statusWithToken(access), http.StatusUnauthorized)
	})

	t.Run("a code expires after two minutes", func(t *testing.T) {
		h := newHarness(t)
		clientID, code, verifier := start(h)
		h.clock.Advance(3 * time.Minute)
		wantEqual(t, "status", exchange(h, clientID, code, verifier).Code, http.StatusBadRequest)
	})

	t.Run("a code cannot be redeemed by another app", func(t *testing.T) {
		h := newHarness(t)
		_, code, verifier := start(h)
		other := h.registerApp(appCallback)
		wantEqual(t, "status", exchange(h, other, code, verifier).Code, http.StatusBadRequest)
	})

	t.Run("JSON is not accepted where a form is required", func(t *testing.T) {
		h := newHarness(t)
		resp := h.postJSON("/token", map[string]string{"grant_type": "authorization_code"})
		wantEqual(t, "status", resp.Code, http.StatusBadRequest)
		wantContains(t, resp.Body.String(), "application/x-www-form-urlencoded")
	})
}

// TestRefreshTokensRotate checks that each refresh token is good for one
// use, that an honest retry is forgiven, and that a late reuse ends the
// connection.
func TestRefreshTokensRotate(t *testing.T) {
	h := newHarness(t)
	first := h.connect(h.fake.InviteCode(ownerA))

	refresh := func(token string) *httptest.ResponseRecorder {
		return h.postForm("/token", url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {token}, "client_id": {first.ClientID},
		}, nil)
	}

	// An access token lasts an hour.
	h.clock.Advance(61 * time.Minute)
	wantEqual(t, "expired access token", h.statusWithToken(first.Access), http.StatusUnauthorized)

	second := refresh(first.Refresh)
	wantEqual(t, "refresh", second.Code, http.StatusOK)
	secondBody := decode(t, second)
	secondAccess, secondRefresh := secondBody["access_token"].(string), secondBody["refresh_token"].(string)
	if secondRefresh == first.Refresh {
		t.Error("the refresh token was not rotated")
	}
	wantEqual(t, "scope after refresh", secondBody["scope"], any("bookings:read bookings:write"))
	wantEqual(t, "new access token", h.statusWithToken(secondAccess), http.StatusOK)

	// The answer got lost and the app tries the old token again at once.
	// That is forgiven.
	retry := refresh(first.Refresh)
	wantEqual(t, "immediate retry with the old refresh token", retry.Code, http.StatusOK)

	// Much later, the old token turns up again. That is what a stolen token
	// looks like, so the whole connection is ended.
	h.clock.Advance(5 * time.Minute)
	stale := refresh(first.Refresh)
	wantEqual(t, "late reuse", stale.Code, http.StatusBadRequest)
	// Claude asks for exactly this error code, so it knows to reconnect.
	wantEqual(t, "error", decode(t, stale)["error"], any("invalid_grant"))
	wantEqual(t, "access token after reuse was detected", h.statusWithToken(secondAccess), http.StatusUnauthorized)
	wantEqual(t, "newest refresh token after reuse was detected", refresh(secondRefresh).Code, http.StatusBadRequest)

	// A refresh token belongs to the app it was issued to.
	other := h.connect(h.fake.InviteCode(ownerA))
	stolen := h.postForm("/token", url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {other.Refresh}, "client_id": {first.ClientID},
	}, nil)
	wantEqual(t, "another app's refresh token", stolen.Code, http.StatusBadRequest)
}

// TestDisconnectDeletesEverything: revoking a token ends the connection,
// deletes the stored credentials and cancels them at Beds24. This is the
// promise in the privacy policy.
func TestDisconnectDeletesEverything(t *testing.T) {
	h := newHarness(t)
	granted := h.connect(h.fake.InviteCode(ownerA))
	wantEqual(t, "Beds24 tokens after connecting", h.fake.RefreshTokens(), 1)

	revoked := h.postForm("/revoke", url.Values{"token": {granted.Refresh}}, nil)
	wantEqual(t, "revoke", revoked.Code, http.StatusOK)

	wantEqual(t, "access token after disconnect", h.statusWithToken(granted.Access), http.StatusUnauthorized)
	wantEqual(t, "Beds24 tokens after disconnect", h.fake.RefreshTokens(), 0)

	// Revoking something unknown is also a success: the caller learns
	// nothing about which tokens exist.
	wantEqual(t, "revoke unknown", h.postForm("/revoke", url.Values{"token": {"made-up"}}, nil).Code, http.StatusOK)
}

// TestOneAccountConnectedFromTwoApps is the everyday case for this demo: the
// same Beds24 account connected in Claude and in ChatGPT. Each connection
// has its own invite code and its own tokens, and ending one must leave the
// other working.
func TestOneAccountConnectedFromTwoApps(t *testing.T) {
	h := newHarness(t)
	first := h.connect(h.fake.InviteCode(ownerA))
	second := h.connect(h.fake.InviteCode(ownerA))
	wantEqual(t, "Beds24 tokens with two connections", h.fake.RefreshTokens(), 2)

	// Both see the same property.
	for _, granted := range []tokens{first, second} {
		wantContains(t, toText(h.mustCall(h.mcpSession(granted.Access), "list_properties", nil)), "Villa Jadran")
	}

	// The first app disconnects.
	wantEqual(t, "revoke", h.postForm("/revoke", url.Values{"token": {first.Access}}, nil).Code, http.StatusOK)
	wantEqual(t, "first app's token after it disconnected", h.statusWithToken(first.Access), http.StatusUnauthorized)
	wantEqual(t, "Beds24 tokens with one connection left", h.fake.RefreshTokens(), 1)

	// The second app carries on, including after its Beds24 token has to be
	// renewed, which only works if its own Beds24 credentials are intact.
	h.fake.ExpireAccessTokens()
	found := h.mustCall(h.mcpSession(second.Access), "search_bookings", map[string]any{"guest_name": "Horvat"})
	wantEqual(t, "bookings found by the second app", found["returned"], any(float64(1)))
}

// TestGuessingInviteCodesIsRateLimited: each attempt on the connect page
// costs a request to Beds24, and an invite code is short. One address gets
// eight attempts, then has to wait.
func TestGuessingInviteCodesIsRateLimited(t *testing.T) {
	h := newHarness(t)
	_, challenge := pkce()
	clientID := h.registerApp(appCallback)
	_, ticket := h.openConnectPage(clientID, appCallback, challenge)

	for attempt := 1; attempt <= 8; attempt++ {
		page := h.submitConnectPage(ticket, "guess-"+strings.Repeat("x", attempt))
		wantEqual(t, "status of a wrong guess", page.Code, http.StatusBadRequest)
	}
	callsBefore := len(h.fake.Calls())

	blocked := h.submitConnectPage(ticket, "guess-number-nine")
	wantEqual(t, "status of the ninth guess", blocked.Code, http.StatusTooManyRequests)
	wantContains(t, blocked.Body.String(), "Too many attempts")
	wantEqual(t, "requests to Beds24 caused by a blocked guess", len(h.fake.Calls()), callsBefore)

	// Even the right code has to wait now; the limit is on the address, not
	// on being wrong.
	real := h.fake.InviteCode(ownerA)
	wantEqual(t, "status of a real code while blocked", h.submitConnectPage(ticket, real).Code, http.StatusTooManyRequests)

	// A short wait earns one more attempt, and the real code then works.
	h.clock.Advance(6 * time.Second)
	wantEqual(t, "status of the real code after waiting", h.submitConnectPage(ticket, real).Code, http.StatusSeeOther)
}

// TestForgottenConnectionsAreCleanedUp: an app that simply stops using its
// connection never tells us. Its credentials must still not be kept forever.
func TestForgottenConnectionsAreCleanedUp(t *testing.T) {
	h := newHarness(t)
	h.connect(h.fake.InviteCode(ownerA))
	wantEqual(t, "Beds24 tokens after connecting", h.fake.RefreshTokens(), 1)

	h.clock.Advance(31 * 24 * time.Hour) // refresh tokens last 30 days
	h.app.Housekeep(context.Background())

	wantEqual(t, "Beds24 tokens after housekeeping", h.fake.RefreshTokens(), 0)
}

// TestAppsCanIdentifyWithAMetadataDocument covers the way Claude and ChatGPT
// prefer to introduce themselves: with a URL, not a registration.
func TestAppsCanIdentifyWithAMetadataDocument(t *testing.T) {
	h := newHarness(t)
	_, challenge := pkce()

	const hosted = "https://assistant.example/oauth/client.json"
	h.documents[hosted] = `{
		"client_id": "https://assistant.example/oauth/client.json",
		"client_name": "Example Assistant",
		"redirect_uris": ["https://assistant.example/callback"],
		"token_endpoint_auth_method": "private_key_jwt",
		"something_we_do_not_know": true
	}`
	// A desktop app, shaped like Claude Code's real document: it listens on
	// this computer, on a port it picks when it starts.
	const desktop = "https://assistant.example/oauth/desktop.json"
	h.documents[desktop] = `{
		"client_id": "https://assistant.example/oauth/desktop.json",
		"client_name": "Example Desktop",
		"redirect_uris": ["http://localhost/callback", "http://127.0.0.1/callback"]
	}`
	// A document that claims to be somebody else.
	const impostor = "https://impostor.example/client.json"
	h.documents[impostor] = `{"client_id": "https://assistant.example/oauth/client.json", "redirect_uris": ["https://impostor.example/cb"]}`

	t.Run("a hosted app connects without registering", func(t *testing.T) {
		html, _ := h.openConnectPage(hosted, "https://assistant.example/callback", challenge)
		// The page names the host the document came from, which is
		// verified, and treats the name in the document as a claim.
		wantContains(t, html, "<strong>assistant.example</strong> is asking")
		wantContains(t, html, "calls itself “Example Assistant”")

		granted := h.connectAs(hosted, "https://assistant.example/callback", h.fake.InviteCode(ownerA))
		s := h.mcpSession(granted.Access)
		wantContains(t, toText(h.mustCall(s, "list_properties", nil)), "Villa Jadran")
	})

	t.Run("a desktop app may use any port on this computer", func(t *testing.T) {
		html, _ := h.openConnectPage(desktop, "http://localhost:53124/callback", challenge)
		wantContains(t, html, "<strong>localhost:53124</strong>")
		wantContains(t, html, "That address is this computer")
		// Only the port is flexible: another path is still refused.
		page := h.get(authorizeURL(desktop, "http://localhost:53124/elsewhere", challenge))
		wantEqual(t, "status for another path", page.Code, http.StatusBadRequest)
	})

	t.Run("a caller cannot make the server download without limit", func(t *testing.T) {
		// Each new client_id that is a URL makes this server fetch that
		// URL. One address may cause ten such downloads, then must wait.
		limited := newHarness(t)
		limited.documents[hosted] = h.documents[hosted]
		// The real app is looked up once; its document is then remembered.
		limited.openConnectPage(hosted, "https://assistant.example/callback", challenge)

		status := func(clientID string) int {
			return limited.get(authorizeURL(clientID, "https://assistant.example/callback", challenge)).Code
		}
		for i := range 9 {
			wantEqual(t, "status for a document that does not exist", status(fmt.Sprintf("https://victim.example/page-%d", i)), http.StatusBadRequest)
		}
		wantEqual(t, "status once the limit is reached", status("https://victim.example/one-more"), http.StatusTooManyRequests)

		// An app whose document is already known needs no download, so
		// people signing in with it are not affected by the flood.
		wantEqual(t, "status for the known app meanwhile", status(hosted), http.StatusOK)
	})

	t.Run("documents that cannot be trusted are refused", func(t *testing.T) {
		for name, clientID := range map[string]string{
			"names another client_id":   impostor,
			"does not exist":            "https://assistant.example/missing.json",
			"is not https":              "http://assistant.example/oauth/client.json",
			"has no path":               "https://assistant.example",
			"points at an IP address":   "https://169.254.169.254/latest/meta-data",
			"points at a local machine": "https://localhost/client.json",
		} {
			page := h.get(authorizeURL(clientID, "https://assistant.example/callback", challenge))
			if page.Code != http.StatusBadRequest || page.Header().Get("Location") != "" {
				t.Errorf("a document that %s was accepted (HTTP %d)", name, page.Code)
			}
		}
	})
}

// statusWithToken makes the smallest possible MCP request with an access
// token and returns the HTTP status: 200 when the token is accepted, 401
// when it is not.
func (h *harness) statusWithToken(accessToken string) int {
	h.t.Helper()
	req := httptest.NewRequest(http.MethodPost, mcpURL, strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"status-check","version":"0"}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	return h.do(req).Code
}
