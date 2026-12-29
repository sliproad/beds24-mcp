package signin

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// Why this file exists
//
// An app can identify itself with a URL ("my details are published at
// https://claude.ai/…"). To read those details, THIS server has to download
// a URL that a stranger chose. Without care, that stranger could point us at
// an address only our server can reach, such as a cloud provider's internal
// metadata service, and use us to read it. That attack is called server-side
// request forgery (SSRF).
//
// The defence is to refuse to connect to anything but a public internet
// address. The check is made at the last possible moment, when the network
// connection is opened, against the IP address actually being dialled.
// Checking the host name earlier is not enough: a name can answer with a
// public address when we look it up and with a private one a moment later
// ("DNS rebinding").

// newPublicOnlyClient returns an HTTP client for downloading documents from
// addresses we do not control. It connects only to public IP addresses on
// port 443, never follows redirects, ignores proxy settings and gives up
// after timeout.
func newPublicOnlyClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout: timeout,
		// Control runs after the host name has been resolved and before the
		// connection is made, with the real IP address and port.
		Control: func(network, address string, _ syscall.RawConn) error {
			addrPort, err := netip.ParseAddrPort(address)
			if err != nil {
				return fmt.Errorf("signin: refusing to connect to %q: %w", address, err)
			}
			if addrPort.Port() != 443 {
				return fmt.Errorf("signin: refusing to connect to port %d", addrPort.Port())
			}
			if !isPublicAddress(addrPort.Addr()) {
				return errors.New("signin: refusing to connect to an address that is not on the public internet")
			}
			return nil
		},
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			// Proxy is deliberately nil: a proxy would make the connection on
			// our behalf, and the address check above would only ever see
			// the proxy.
			Proxy:                  nil,
			DialContext:            dialer.DialContext,
			TLSHandshakeTimeout:    timeout,
			ResponseHeaderTimeout:  timeout,
			MaxResponseHeaderBytes: 16 << 10,
			// One document per host, rarely: keeping connections open would
			// only hold sockets for no benefit.
			DisableKeepAlives: true,
		},
		// A redirect could lead to a private address by another route, and a
		// client metadata document has no reason to redirect.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// notPublic lists address ranges that are valid but are not ordinary public
// internet hosts. The standard library has checks for the common ones
// (loopback, private, link-local); these are the rest.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),   // carrier-grade NAT; also used inside clouds
	netip.MustParsePrefix("192.0.0.0/24"),    // protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // documentation
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // documentation
	netip.MustParsePrefix("203.0.113.0/24"),  // documentation
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved, includes broadcast
	// IPv6 ranges that carry an IPv4 address inside them. Each is a way to
	// write "10.0.0.1" that the IPv4 checks above would not recognise.
	netip.MustParsePrefix("::/96"),          // IPv4-compatible addresses (obsolete)
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64
	netip.MustParsePrefix("64:ff9b:1::/48"), // NAT64, local use
	netip.MustParsePrefix("2002::/16"),      // 6to4
	netip.MustParsePrefix("2001::/23"),      // protocol assignments, includes Teredo
	// Other IPv6 ranges that are not ordinary hosts.
	netip.MustParsePrefix("100::/64"),      // discard only
	netip.MustParsePrefix("2001:db8::/32"), // documentation
	netip.MustParsePrefix("fec0::/10"),     // site-local (obsolete, still routed by some systems)
}

// isPublicAddress reports whether addr is an ordinary address on the public
// internet.
func isPublicAddress(addr netip.Addr) bool {
	// An IPv4 address can be written inside an IPv6 one (::ffff:10.0.0.1).
	// Unmap turns it back, so it cannot be used to slip past the checks.
	addr = addr.Unmap()
	if !addr.IsValid() ||
		addr.IsUnspecified() ||
		addr.IsLoopback() ||
		addr.IsPrivate() || // 10/8, 172.16/12, 192.168/16, fc00::/7
		addr.IsLinkLocalUnicast() || // 169.254/16 (cloud metadata lives here), fe80::/10
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() {
		return false
	}
	for _, prefix := range notPublic {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}
