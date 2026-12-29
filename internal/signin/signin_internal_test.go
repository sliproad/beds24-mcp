package signin

import (
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

// The whole sign-in flow is tested end to end in internal/app. The tests
// here pin down the small decisions inside it, case by case, because each of
// them is a place where "almost right" is a security hole.

func TestRedirectAllowed(t *testing.T) {
	hosted := []string{"https://claude.ai/api/mcp/auth_callback"}
	// Claude Code's real registration: its own computer, in both spellings.
	desktop := []string{"http://localhost/callback", "http://127.0.0.1/callback"}

	cases := []struct {
		name       string
		requested  string
		registered []string
		want       bool
	}{
		{"exact match", "https://claude.ai/api/mcp/auth_callback", hosted, true},

		// Anything short of exact is refused for an internet address.
		{"another host", "https://attacker.test/api/mcp/auth_callback", hosted, false},
		{"a look-alike host", "https://claude.ai.attacker.test/api/mcp/auth_callback", hosted, false},
		{"the host as a user name", "https://claude.ai@attacker.test/api/mcp/auth_callback", hosted, false},
		{"another path", "https://claude.ai/api/mcp/other", hosted, false},
		{"a longer path", "https://claude.ai/api/mcp/auth_callback/extra", hosted, false},
		{"a trailing slash", "https://claude.ai/api/mcp/auth_callback/", hosted, false},
		{"an added query", "https://claude.ai/api/mcp/auth_callback?next=https://attacker.test", hosted, false},
		{"an added port", "https://claude.ai:8443/api/mcp/auth_callback", hosted, false},
		{"http instead of https", "http://claude.ai/api/mcp/auth_callback", hosted, false},
		{"upper case", "https://CLAUDE.AI/api/mcp/auth_callback", hosted, false},
		{"empty", "", hosted, false},
		{"nothing registered", "https://claude.ai/api/mcp/auth_callback", nil, false},

		// On the person's own computer, and only there, the port is free.
		{"localhost, any port", "http://localhost:53124/callback", desktop, true},
		{"127.0.0.1, any port", "http://127.0.0.1:8085/callback", desktop, true},
		{"localhost, no port", "http://localhost/callback", desktop, true},
		{"localhost, another path", "http://localhost:53124/steal", desktop, false},
		{"localhost, added query", "http://localhost:53124/callback?x=1", desktop, false},
		{"localhost over https", "https://localhost:53124/callback", desktop, false},
		{"a host that starts with localhost", "http://localhost.attacker.test:53124/callback", desktop, false},
		{"localhost as a user name", "http://localhost@attacker.test/callback", desktop, false},
		{"another local spelling than registered", "http://[::1]:53124/callback", desktop, false},
		// The port rule must not leak to internet addresses.
		{"any port on an internet host", "https://claude.ai:1234/api/mcp/auth_callback", hosted, false},
		{"local address not registered at all", "http://localhost:53124/callback", hosted, false},
	}
	for _, tc := range cases {
		if got := redirectAllowed(tc.requested, tc.registered); got != tc.want {
			t.Errorf("%s: redirectAllowed(%q) = %v, want %v", tc.name, tc.requested, got, tc.want)
		}
	}
}

func TestCheckRedirectURI(t *testing.T) {
	for _, ok := range []string{
		"https://claude.ai/api/mcp/auth_callback",
		"https://chatgpt.com/connector_platform_oauth_redirect",
		"https://app.example/cb?tenant=1",
		"http://localhost/callback",
		"http://localhost:3118/callback",
		"http://127.0.0.1/callback",
		"http://[::1]:8080/callback",
	} {
		if err := checkRedirectURI(ok); err != nil {
			t.Errorf("%q was refused: %v", ok, err)
		}
	}
	for name, bad := range map[string]string{
		"plain http on the internet":    "http://app.example/cb",
		"a script":                      "javascript:alert(1)",
		"a data URL":                    "data:text/html,hello",
		"a custom scheme":               "myapp://callback",
		"a fragment":                    "https://app.example/cb#token",
		"an empty fragment":             "https://app.example/cb#",
		"a user name":                   "https://user@app.example/cb",
		"no host":                       "https:///cb",
		"a relative path":               "/cb",
		"empty":                         "",
		"far too long":                  "https://app.example/" + strings.Repeat("a", maxURLLength),
		"a local-looking internet name": "http://localhost.attacker.test/cb",
	} {
		if err := checkRedirectURI(bad); err == nil {
			t.Errorf("%s: %q was accepted", name, bad)
		}
	}
}

func TestCheckDocumentURL(t *testing.T) {
	for _, ok := range []string{
		"https://claude.ai/oauth/claude-code-client-metadata",
		"https://chatgpt.com/oauth/client.json",
		"https://app.example:443/client.json",
		"https://app.example/client.json?v=2",
	} {
		if _, err := checkDocumentURL(ok); err != nil {
			t.Errorf("%q was refused: %v", ok, err)
		}
	}
	for name, bad := range map[string]string{
		"http":                       "http://app.example/client.json",
		"no path":                    "https://app.example",
		"only a slash":               "https://app.example/",
		"a fragment":                 "https://app.example/client.json#x",
		"a user name":                "https://user:pass@app.example/client.json",
		"dot segments":               "https://app.example/a/../client.json",
		"encoded dot segments":       "https://app.example/a/%2e%2e/client.json",
		"another port":               "https://app.example:8443/client.json",
		"an IPv4 address":            "https://93.184.216.34/client.json",
		"the cloud metadata address": "https://169.254.169.254/latest/meta-data",
		"an IPv6 address":            "https://[2001:db8::1]/client.json",
		"a name without a dot":       "https://localhost/client.json",
		"an internal short name":     "https://intranet/client.json",
		"not a URL":                  "https://exa mple.com/client.json",
	} {
		if _, err := checkDocumentURL(bad); err == nil {
			t.Errorf("%s: %q was accepted", name, bad)
		}
	}
}

func TestIsPublicAddress(t *testing.T) {
	for _, public := range []string{
		"93.184.216.34",        // an ordinary web server
		"160.79.104.10",        // inside Anthropic's published range
		"2606:4700:4700::1111", // an ordinary IPv6 address
		"2a09:8280:1::1",       // Fly.io's public IPv6 space
	} {
		if !isPublicAddress(netip.MustParseAddr(public)) {
			t.Errorf("%s was treated as not public", public)
		}
	}
	for name, private := range map[string]string{
		"loopback":                    "127.0.0.1",
		"loopback, another":           "127.8.8.8",
		"IPv6 loopback":               "::1",
		"unspecified":                 "0.0.0.0",
		"IPv6 unspecified":            "::",
		"private 10/8":                "10.0.0.1",
		"private 172.16/12":           "172.16.5.4",
		"private 192.168/16":          "192.168.1.1",
		"cloud metadata (link-local)": "169.254.169.254",
		"carrier-grade NAT":           "100.64.0.1",
		"this network":                "0.1.2.3",
		"documentation range":         "203.0.113.9",
		"benchmarking range":          "198.18.0.1",
		"multicast":                   "224.0.0.1",
		"broadcast":                   "255.255.255.255",
		"reserved":                    "240.0.0.1",
		"IPv6 unique local (Fly's private network)": "fdaa:0:1::3",
		"IPv6 link-local":    "fe80::1",
		"IPv6 site-local":    "fec0::1",
		"IPv6 multicast":     "ff02::1",
		"IPv6 documentation": "2001:db8::1",
		// The same private IPv4 addresses, dressed up as IPv6.
		"IPv4-mapped loopback":       "::ffff:127.0.0.1",
		"IPv4-mapped private":        "::ffff:10.0.0.1",
		"IPv4-mapped metadata":       "::ffff:169.254.169.254",
		"IPv4-compatible private":    "::10.0.0.1",
		"NAT64 of a private address": "64:ff9b::a00:1",
		"6to4 of a private address":  "2002:a00:1::1",
		"Teredo":                     "2001:0:4136:e378:8000:63bf:3fff:fdd2",
	} {
		if isPublicAddress(netip.MustParseAddr(private)) {
			t.Errorf("%s (%s) was treated as public", name, private)
		}
	}
	if isPublicAddress(netip.Addr{}) {
		t.Error("the zero address was treated as public")
	}
}

// TestPublicOnlyClientRefusesToConnect drives the real HTTP client that
// downloads client metadata documents. Every address here is refused before
// a connection is opened, so the test sends nothing over the network.
func TestPublicOnlyClientRefusesToConnect(t *testing.T) {
	client := newPublicOnlyClient(2 * time.Second)

	for name, target := range map[string]string{
		"this machine":                      "https://127.0.0.1/client.json",
		"this machine over IPv6":            "https://[::1]/client.json",
		"a private network":                 "https://10.0.0.1/client.json",
		"the cloud metadata service":        "https://169.254.169.254/latest/meta-data/",
		"a private address written as IPv6": "https://[::ffff:192.168.0.1]/client.json",
		"a public address on another port":  "https://93.184.216.34:8443/client.json",
		"plain http, which means port 80":   "http://93.184.216.34/client.json",
	} {
		resp, err := client.Get(target)
		if err == nil {
			resp.Body.Close()
			t.Errorf("%s: %s was fetched", name, target)
			continue
		}
		// The error must come from our check, not from a network that
		// happened to be unreachable.
		if !strings.Contains(err.Error(), "refusing to connect") {
			t.Errorf("%s: failed for another reason: %v", name, err)
		}
	}

	// The two settings that keep the address check from being bypassed.
	transport := client.Transport.(*http.Transport)
	if transport.Proxy != nil {
		t.Error("the client would use a proxy, which hides the real address from the check")
	}
	if err := client.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Error("the client would follow redirects, which could lead to a private address")
	}
}

func TestPKCE(t *testing.T) {
	// The worked example from RFC 7636, appendix B.
	const (
		verifier  = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
		challenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	)
	if !pkceMatches(verifier, challenge) {
		t.Error("the RFC 7636 example does not verify")
	}
	if !validCodeChallenge(challenge) {
		t.Error("the RFC 7636 example challenge was refused")
	}

	for name, wrong := range map[string]string{
		"another verifier":         "aBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk",
		"the challenge itself":     challenge, // what a thief who saw the first request would have
		"empty":                    "",
		"too short to be a secret": "short",
		"longer than allowed":      strings.Repeat("a", 129),
	} {
		if pkceMatches(wrong, challenge) {
			t.Errorf("%s was accepted as the verifier", name)
		}
	}
	for name, bad := range map[string]string{
		"empty":                     "",
		"plain method (not hashed)": "abc",
		"42 characters":             challenge[:42],
		"44 characters":             challenge + "A",
		"padded base64":             challenge[:42] + "=",
		"standard base64 alphabet":  strings.Replace(challenge, "-", "+", 1),
	} {
		if validCodeChallenge(bad) {
			t.Errorf("%s was accepted as a code challenge", name)
		}
	}
}

func TestCleanName(t *testing.T) {
	for input, want := range map[string]string{
		"Claude":                 "Claude",
		"  Example   App \n":     "Example App",
		"Line\none\ttab":         "Line one tab",
		"zero\x00byte\x1b[31m":   "zero byte [31m",
		"":                       "",
		strings.Repeat("é", 200): strings.Repeat("é", maxNameLength), // cut by characters, not bytes
	} {
		if got := cleanName(input); got != want {
			t.Errorf("cleanName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestKeyedLimiter(t *testing.T) {
	now := time.Date(2027, 1, 9, 8, 0, 0, 0, time.UTC)
	// Three at once, then one more every ten seconds.
	limiter := newKeyedLimiter(rate.Every(10*time.Second), 3)

	for i := range 3 {
		if !limiter.allow("198.51.100.7", now) {
			t.Fatalf("request %d of the first three was refused", i+1)
		}
	}
	if limiter.allow("198.51.100.7", now) {
		t.Error("a fourth request at the same moment was allowed")
	}
	// Somebody else is not affected.
	if !limiter.allow("198.51.100.8", now) {
		t.Error("another caller was refused because of the first one")
	}
	// Waiting earns exactly one more.
	now = now.Add(10 * time.Second)
	if !limiter.allow("198.51.100.7", now) {
		t.Error("after waiting, the caller was still refused")
	}
	if limiter.allow("198.51.100.7", now) {
		t.Error("waiting ten seconds earned more than one request")
	}
}

func TestKeyedLimiterMemoryIsBounded(t *testing.T) {
	now := time.Date(2027, 1, 9, 8, 0, 0, 0, time.UTC)
	limiter := newKeyedLimiter(rate.Every(time.Second), 5)
	// More distinct callers than the limiter will remember, as an attacker
	// rotating through addresses would produce.
	for i := range maxBuckets + 500 {
		limiter.allow(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}).String(), now)
	}
	if len(limiter.buckets) > maxBuckets {
		t.Errorf("the limiter holds %d entries, more than its limit of %d", len(limiter.buckets), maxBuckets)
	}
}

func TestDocumentCache(t *testing.T) {
	now := time.Date(2027, 1, 9, 8, 0, 0, 0, time.UTC)
	cache := newDocumentCache(15*time.Minute, 2)
	app := &client{ID: "https://app.example/client.json"}

	cache.put(app.ID, app, now)
	if got, ok := cache.get(app.ID, now.Add(14*time.Minute)); !ok || got != app {
		t.Error("a fresh entry was not returned")
	}
	// A document can change (an app may add a return address), so an entry
	// must not live forever.
	if _, ok := cache.get(app.ID, now.Add(15*time.Minute)); ok {
		t.Error("an expired entry was returned")
	}
	// The cache cannot grow without bound.
	for _, id := range []string{"a", "b", "c", "d"} {
		cache.put(id, &client{ID: id}, now)
	}
	if len(cache.entries) > 2 {
		t.Errorf("the cache holds %d entries, more than its limit of 2", len(cache.entries))
	}
}

func TestCheckPublicURL(t *testing.T) {
	for _, ok := range []string{"https://beds24-mcp.sliproad.dev", "https://example.com/mcp", "http://localhost:8080", "http://127.0.0.1:8080/mcp"} {
		if err := checkPublicURL(ok); err != nil {
			t.Errorf("%q was refused: %v", ok, err)
		}
	}
	// The server's own address is configuration, and a wrong value would
	// put every token on the wire unencrypted.
	for _, bad := range []string{"http://example.com", "example.com", "", "https://example.com/mcp?x=1", "https://example.com/#top", "ftp://example.com"} {
		if err := checkPublicURL(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
