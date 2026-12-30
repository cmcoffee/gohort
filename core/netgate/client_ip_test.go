package netgate

// A client cannot name its own address: forwarding headers count only from a
// trusted proxy, and then the client is the rightmost hop the proxies did not
// write themselves.

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientIPBelievesOnlyTrustedProxies(t *testing.T) {
	prev := TrustedProxiesFunc
	t.Cleanup(func() { TrustedProxiesFunc = prev })
	// The local proxy is listed: once a list is set, loopback is believed
	// only from it (TestLoopbackIsBelievedOnlyWhenListedOrNothingIs).
	TrustedProxiesFunc = func() string { return "10.0.0.5, 127.0.0.1" }

	cases := []struct {
		name, remote, xff, real, want string
	}{
		{"direct client, spoofed header", "203.0.113.9:4000", "192.0.2.1", "", "203.0.113.9"},
		{"direct client, spoofed real-ip", "203.0.113.9:4000", "", "192.0.2.1", "203.0.113.9"},
		{"local proxy, honest chain", "127.0.0.1:5000", "198.51.100.7", "", "198.51.100.7"},
		{"local proxy, client prepended a lie", "127.0.0.1:5000", "192.0.2.1, 198.51.100.7", "", "198.51.100.7"},
		{"two trusted proxies", "127.0.0.1:5000", "192.0.2.1, 198.51.100.7, 10.0.0.5", "", "198.51.100.7"},
		{"configured proxy with real-ip", "10.0.0.5:5000", "", "198.51.100.8", "198.51.100.8"},
		{"untrusted LAN peer", "10.0.0.6:5000", "198.51.100.7", "", "10.0.0.6"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if c.real != "" {
			r.Header.Set("X-Real-IP", c.real)
		}
		if got := ClientIP(r).String(); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

// A settings page asks what the client address would be under a proxy list
// it has not saved yet: the same reading, with that list in place of the
// saved one. An empty admin list allows anyone; a list allows only its own.
func TestTheClientAddressUnderAProxyListNotYetSaved(t *testing.T) {
	prev := TrustedProxiesFunc
	t.Cleanup(func() { TrustedProxiesFunc = prev })
	TrustedProxiesFunc = func() string { return "" }
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.5:5000"
	r.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got := ClientIP(r).String(); got != "10.0.0.5" {
		t.Fatalf("with no proxies saved the client is the peer: %s", got)
	}
	if got := ClientIPTrusting(r, "10.0.0.0/24").String(); got != "198.51.100.7" {
		t.Errorf("with the proxy listed the client is behind it: %s", got)
	}
	if got := ClientIPTrusting(r, "").String(); got != "10.0.0.5" {
		t.Errorf("with the list emptied the client is the peer again: %s", got)
	}
	ip := ClientIPTrusting(r, "10.0.0.5")
	if !AddressListAllows("", ip) || !AddressListAllows("198.51.100.0/24", ip) || AddressListAllows("192.168.1.0/24", ip) {
		t.Error("an admin list read wrong")
	}
	// The preview reads loopback as the live reading will once the list is
	// saved: a list that leaves out a proxy on this machine shows its saver
	// as 127.0.0.1, so the lockout check catches it before the save does.
	local := httptest.NewRequest("GET", "/", nil)
	local.RemoteAddr = "127.0.0.1:5000"
	local.Header.Set("X-Forwarded-For", "198.51.100.7")
	for list, want := range map[string]string{"": "198.51.100.7", "10.0.0.5": "127.0.0.1", "10.0.0.5, 127.0.0.1": "198.51.100.7"} {
		if got := ClientIPTrusting(local, list).String(); got != want {
			t.Errorf("preview under %q: %s, want %s", list, got, want)
		}
		l := list
		TrustedProxiesFunc = func() string { return l }
		if got := ClientIP(local).String(); got != want {
			t.Errorf("live under %q: %s, want %s", list, got, want)
		}
	}
}

// A listed proxy whose request names no client is warned about once; a
// proxy that forwards, loopback (an SSH tunnel), and an unlisted peer are
// not.
func TestAListedProxyThatForwardsNoClientIsWarnedAboutOnce(t *testing.T) {
	prevList, prevWarn := TrustedProxiesFunc, UnforwardedProxyFunc
	t.Cleanup(func() { TrustedProxiesFunc, UnforwardedProxyFunc = prevList, prevWarn })
	TrustedProxiesFunc = func() string { return "198.51.100.7" }
	var warned []string
	UnforwardedProxyFunc = func(ip net.IP) { warned = append(warned, ip.String()) }
	req := func(remote, xff string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	ClientIP(req("198.51.100.7:4000", "203.0.113.5"))
	ClientIP(req("127.0.0.1:4000", ""))
	ClientIP(req("203.0.113.9:4000", ""))
	if len(warned) != 0 {
		t.Fatalf("warned about a proxy that forwards, a tunnel or an unlisted peer: %v", warned)
	}
	ClientIP(req("198.51.100.7:4000", ""))
	ClientIP(req("198.51.100.7:4001", ""))
	if len(warned) != 1 || warned[0] != "198.51.100.7" {
		t.Errorf("the listed proxy that names no client: %v", warned)
	}
}

// Anything on this host reaches gohort from loopback: a script with raw
// network, a command run outside the sandbox. With no proxy list, loopback is
// the proxy and is believed, as a same-host proxy with nothing configured
// needs. Once a list is set it is the whole list: loopback off it is a client
// like any other, and what it claims is not who it is.
func TestLoopbackIsBelievedOnlyWhenListedOrNothingIs(t *testing.T) {
	prev := TrustedProxiesFunc
	t.Cleanup(func() { TrustedProxiesFunc = prev })
	ask := func() (string, bool) {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set("X-Forwarded-For", "198.51.100.7")
		r.Header.Set("X-Forwarded-Proto", "https")
		return ClientIP(r).String(), ForwardedHTTPS(r)
	}
	for _, c := range []struct {
		list, ip string
		https    bool
	}{
		{"", "198.51.100.7", true},
		{"10.0.0.5", "127.0.0.1", false},
		{"10.0.0.5, 127.0.0.1", "198.51.100.7", true},
		{"10.0.0.5, 127.0.0.0/8", "198.51.100.7", true},
		// Set, with nothing that reads as an address: trusts no one, not
		// the loopback an empty list would.
		{"not-an-address", "127.0.0.1", false},
	} {
		list := c.list
		TrustedProxiesFunc = func() string { return list }
		if ip, https := ask(); ip != c.ip || https != c.https {
			t.Errorf("list %q: client %s https %v, want %s %v", c.list, ip, https, c.ip, c.https)
		}
	}
	TrustedProxiesFunc = nil
	if ip, _ := ask(); ip != "198.51.100.7" {
		t.Errorf("no list func: client %s, want the forwarded one", ip)
	}
}
