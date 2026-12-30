package netgate

import (
	"net"
	"net/http"
	"strings"
	"sync"
)

// LoadAdminAllowedIPsFunc returns a comma-separated list of CIDR
// blocks (or bare IPs) permitted to access the Administrator panel.
// Empty string means no IP restriction (auth-only). Set by the
// application from stored config.
var LoadAdminAllowedIPsFunc func() string

// InternalRequestFunc reports whether a request is one this process made to
// itself, proved by its per-process token (core.IsInternalRequest). Set by
// core at init; nil means no request is taken as internal.
var InternalRequestFunc func(*http.Request) bool

// IsAdminAllowed reports whether the request originates from an IP
// in the configured Admin allowlist. An empty or unconfigured
// allowlist allows everyone (auth-only, no IP restriction). A list with
// entries none of which parse allows no one: it was meant to restrict, and
// a typo must not lift the restriction (the startup log and --setup name
// the entry). An entry that does not parse beside ones that do is dropped,
// which admits only the ones that do.
//
// The one exemption is this process's own calls, and they have to PROVE it
// (InternalRequestFunc), not merely arrive from loopback. A reverse proxy on
// the same machine that sends no X-Forwarded-For makes every visitor a
// loopback peer, so "looks local" let anyone past the allowlist. A person
// reaching the admin from the machine itself (an SSH tunnel to 127.0.0.1)
// lists 127.0.0.1 like any other address.
func IsAdminAllowed(r *http.Request) bool {
	if LoadAdminAllowedIPsFunc == nil {
		return true
	}
	list := strings.TrimSpace(LoadAdminAllowedIPsFunc())
	if list == "" {
		return true
	}
	if InternalRequestFunc != nil && InternalRequestFunc(r) {
		return true
	}
	return AddressListAllows(list, ClientIP(r))
}

// IsLoopbackRequest reports whether a request genuinely originates from the
// local machine (an internal inter-app RPC). Internal calls loop back to
// localhost, so gates that protect against external abuse whitelist loopback —
// otherwise the server blocks its own RPCs. This is a SECURITY decision, so it
// uses IsGenuineLocalRequest (the real TCP peer), NOT ClientIP: an external
// client can set "X-Forwarded-For: 127.0.0.1" and ClientIP would trust it.
func IsLoopbackRequest(r *http.Request) bool {
	return IsGenuineLocalRequest(r)
}

// directPeerIP returns the IP of the actual TCP peer (r.RemoteAddr), ignoring
// forwarding headers. This is the only trustworthy origin for a security
// decision — X-Forwarded-For / X-Real-IP are client-supplied and spoofable.
func directPeerIP(r *http.Request) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return net.ParseIP(host)
}

// IsGenuineLocalRequest reports whether a request truly originated on this
// machine as an internal RPC — safe to use for an auth bypass. It requires BOTH
// that the real TCP peer is loopback AND that no forwarding header is present:
// an internal call connects directly over loopback and never sets X-Forwarded-
// For / X-Real-IP / Forwarded, whereas anything arriving through a proxy (even
// one co-located on localhost) carries one. This closes the spoof where an
// external client sends "X-Forwarded-For: 127.0.0.1" to impersonate loopback.
func IsGenuineLocalRequest(r *http.Request) bool {
	if r.Header.Get("X-Forwarded-For") != "" ||
		r.Header.Get("X-Real-IP") != "" ||
		r.Header.Get("Forwarded") != "" {
		return false
	}
	ip := directPeerIP(r)
	return ip != nil && ip.IsLoopback()
}

// IsBrowserRequest reports whether a request came from a web browser rather
// than from an internal HTTP client. It exists to qualify the loopback auth
// bypass: an internal RPC looping back over localhost should skip auth, but a
// person pointing a browser at 127.0.0.1 is indistinguishable from one at the
// TCP layer and should not.
//
// The primary signal is the Fetch Metadata headers. Every current browser
// sends them on EVERY request — navigations, fetch/XHR, EventSource, images —
// and Go's http.Client sends none of them, so the split is clean in both
// directions. Testing Accept for text/html alone would not be: a browser's
// XHR asks for */* and would have kept the bypass, leaving the page behind a
// login while its API calls stayed open.
//
// The Accept check remains as a fallback for browsers predating Fetch
// Metadata, where a document navigation is still the case that matters most.
func IsBrowserRequest(r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") != "" ||
		r.Header.Get("Sec-Fetch-Mode") != "" ||
		r.Header.Get("Sec-Fetch-Dest") != "" {
		return true
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// parseCIDRList parses a comma-separated list of CIDRs or bare IPs into
// IPNets. Bare IPs are treated as /32 (v4) or /128 (v6).
func parseCIDRList(list string) []*net.IPNet {
	var out []*net.IPNet
	for _, s := range strings.Split(list, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.Contains(s, "/") {
			if strings.Contains(s, ":") {
				s += "/128"
			} else {
				s += "/32"
			}
		}
		if _, n, err := net.ParseCIDR(s); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// TrustedProxiesFunc returns a comma-separated list of CIDR blocks (or bare
// IPs) of reverse proxies whose X-Forwarded-For / X-Real-IP are believed.
// Empty or unset: loopback only, for a proxy on this host with nothing
// configured. Once set, it is the whole list, loopback included only when it
// is on it: anything on this host (a script with raw network, a command run
// outside the sandbox) reaches gohort from loopback, and believed there it
// could name any address. Set by the application
// from gohort.ini's trusted_proxies. A proxy on another host left off it is
// every client at once: one address for the login lockout (five bad guesses
// from anyone lock everyone out), for admin_allowed_ips, and an HTTPS it
// cannot vouch for, so the session cookie loses Secure.
var TrustedProxiesFunc func() string

// trustedProxy reports whether ip is a proxy whose forwarding headers count.
func trustedProxy(ip net.IP) bool {
	if ip == nil {
		return false
	}
	list := ""
	if TrustedProxiesFunc != nil {
		list = TrustedProxiesFunc()
	}
	return proxyTrustedUnder(parseProxyList(list), ip)
}

// parseProxyList reads a trusted_proxies value for proxyTrustedUnder: nil
// when nothing is listed, which is the case that trusts loopback.
func parseProxyList(list string) []*net.IPNet {
	if strings.TrimSpace(list) == "" {
		return nil
	}
	nets := parseCIDRList(list)
	if nets == nil {
		// Set, with nothing that parses: trusts no one, loopback included.
		nets = []*net.IPNet{}
	}
	return nets
}

// proxyTrustedUnder is the one rule for whether ip is a proxy to believe:
// loopback when nothing is listed, otherwise only what is listed. The live
// reading and a settings page's preview both go through it, or a preview
// could pass a list the live reading then locks its saver out with.
func proxyTrustedUnder(nets []*net.IPNet, ip net.IP) bool {
	if ip == nil {
		return false
	}
	if nets == nil {
		return ip.IsLoopback()
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// ClientIP returns the originating client IP.
//
// Forwarding headers are believed ONLY from a trusted proxy (loopback, or
// TrustedProxiesFunc), because anybody can send them: believing the FIRST
// X-Forwarded-For hop, as this used to, let any client name its own address,
// which walked straight past the login lockout (a fresh address per guess)
// and the admin IP allowlist (send an allowlisted address). A proxy appends
// the address it saw to the RIGHT of whatever the client sent, so the client
// is the rightmost hop that is not itself a trusted proxy.
func ClientIP(r *http.Request) net.IP {
	noteUnforwarded(r)
	return clientIP(r, trustedProxy)
}

// UnforwardedProxyFunc is told, once per address, of a listed proxy
// (trusted_proxies) whose request carried neither X-Forwarded-For nor
// X-Real-IP: every client behind it reads as the proxy, one address for the
// login lockout and for admin_allowed_ips. Set by core to log a warning.
// Loopback is left out: an SSH tunnel to this machine sends no header
// either, and is not a proxy.
var UnforwardedProxyFunc func(proxy net.IP)

var unforwardedSeen sync.Map

func noteUnforwarded(r *http.Request) {
	if UnforwardedProxyFunc == nil || r == nil || r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Real-IP") != "" {
		return
	}
	peer := directPeerIP(r)
	if peer == nil || peer.IsLoopback() || !trustedProxy(peer) {
		return
	}
	if _, seen := unforwardedSeen.LoadOrStore(peer.String(), true); !seen {
		UnforwardedProxyFunc(peer)
	}
}

// ClientIPTrusting is ClientIP as it would read with proxies (a
// comma-separated list of addresses or ranges; empty trusts loopback, as the
// live reading does) as the trusted proxies: for a settings page checking
// that a change to the proxy list or the admin addresses would not lock out
// the person making it.
func ClientIPTrusting(r *http.Request, proxies string) net.IP {
	nets := parseProxyList(proxies)
	return clientIP(r, func(ip net.IP) bool { return proxyTrustedUnder(nets, ip) })
}

// AddressListAllows reports whether ip is in list (comma-separated addresses
// or ranges), as the admin allowlist reads it (IsAdminAllowed): an empty list
// allows anyone, and a list with no entry that parses allows no one.
func AddressListAllows(list string, ip net.IP) bool {
	if strings.TrimSpace(list) == "" {
		return true
	}
	nets := parseCIDRList(list)
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func clientIP(r *http.Request, trustedProxy func(net.IP) bool) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer := net.ParseIP(strings.TrimSpace(host))
	if !trustedProxy(peer) {
		return peer
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		hops := strings.Split(xff, ",")
		for i := len(hops) - 1; i >= 0; i-- {
			ip := net.ParseIP(strings.TrimSpace(hops[i]))
			if ip == nil {
				break // malformed from here left: stop at what the proxies wrote
			}
			if !trustedProxy(ip) {
				return ip
			}
		}
	}
	if xr := r.Header.Get("X-Real-IP"); xr != "" {
		if ip := net.ParseIP(strings.TrimSpace(xr)); ip != nil {
			return ip
		}
	}
	return peer
}

// ForwardedHTTPS reports whether a trusted reverse proxy says the client
// reached it over HTTPS (X-Forwarded-Proto: https).
//
// Behind a TLS-terminating proxy the hop to this process is plain HTTP, so
// r.TLS is nil even though the browser is on HTTPS, and a Secure cookie
// decided from r.TLS alone is never Secure in exactly the deployment that
// most needs it. The header is believed only from a trusted proxy for the
// same reason ClientIP's are: anybody can send it. The first value is the
// one that counts, since it is the hop the browser made.
func ForwardedHTTPS(r *http.Request) bool {
	if r == nil || !trustedProxy(directPeerIP(r)) {
		return false
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if i := strings.IndexByte(proto, ','); i >= 0 {
		proto = proto[:i]
	}
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

// CrossSite reports whether the browser says a request came from another
// site's page (Sec-Fetch-Site: cross-site): a link or redirect there, or a
// form it submitted. For a GET that changes something (makes a record,
// dismisses a prompt), which SameSite=Lax still sends the cookie with on a
// top-level navigation. A request without the header (an older browser, a
// script) is not called cross-site: this narrows what a page elsewhere can
// do to a signed-in person, it does not authenticate anybody.
func CrossSite(r *http.Request) bool {
	return r.Header.Get("Sec-Fetch-Site") == "cross-site"
}
