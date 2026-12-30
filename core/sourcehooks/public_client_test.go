package sourcehooks

// The public-only client checks the address it actually dials, so a name that
// resolves inward, or a public page that redirects inward, is refused.

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestThePublicClientRefusesInwardAddresses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("internal")) }))
	defer srv.Close()
	if _, err := NewPublicHTTPClient().Get(srv.URL); err == nil {
		t.Fatal("the public client reached a loopback server")
	}
	for addr, want := range map[string]bool{
		"127.0.0.1": true, "10.1.2.3": true, "169.254.169.254": true, "100.100.1.1": true,
		"::1": true, "fd00::1": true, "64:ff9b::a00:1": true, "0.0.0.0": true,
		"8.8.8.8": false, "1.1.1.1": false, "2606:4700:4700::1111": false,
	} {
		if got := NonPublicIP(net.ParseIP(addr)); got != want {
			t.Errorf("NonPublicIP(%s) = %v, want %v", addr, got, want)
		}
	}
}

// A write follows a redirect only on the host it was sent to, and not from
// https down to http: a 307 or 308 re-sends its method and body, and the
// write was approved for its first host. A read follows anywhere public.
func TestAWriteFollowsARedirectOnlyOnItsHost(t *testing.T) {
	check := NewPublicHTTPClient().CheckRedirect
	hop := func(method, from, to string) error {
		first, _ := http.NewRequest(method, from, nil)
		next, _ := http.NewRequest(method, to, nil)
		return check(next, []*http.Request{first})
	}
	for _, c := range []struct {
		method, from, to string
		ok               bool
	}{
		{"POST", "https://api.example.com/v1/send", "https://evil.example.net/collect", false},
		{"PUT", "https://api.example.com/v1/x", "https://API.example.com:8443/v2/x", true},
		{"DELETE", "https://api.example.com/v1/x", "https://other.example.com/v1/x", false},
		{"PATCH", "https://api.example.com/v1/x", "http://api.example.com/v1/x", false},
		{"POST", "http://api.example.com/v1/x", "https://api.example.com/v1/x", true},
		{"GET", "https://example.com/a", "https://elsewhere.example.org/b", true},
		{"HEAD", "https://example.com/a", "http://example.com/b", true},
	} {
		err := hop(c.method, c.from, c.to)
		if (err == nil) != c.ok {
			t.Errorf("%s %s -> %s: err=%v, want ok=%v", c.method, c.from, c.to, err, c.ok)
		}
	}
	// Checked against the host it was first sent to, not the last hop.
	first, _ := http.NewRequest("POST", "https://api.example.com/a", nil)
	mid, _ := http.NewRequest("POST", "https://api.example.com/b", nil)
	next, _ := http.NewRequest("POST", "https://evil.example.net/c", nil)
	if check(next, []*http.Request{first, mid}) == nil {
		t.Error("a write was followed off its host on the second hop")
	}
}

// A request gohort sends never says who it was forwarded for: this server
// believes those headers from a local proxy, so one an agent or a script
// asked to send could otherwise come back in from loopback as anyone. The
// caller's own request is left as it was.
func TestARequestGohortSendsCarriesNoForwardingHeaders(t *testing.T) {
	got := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
	}))
	defer srv.Close()
	for name, client := range map[string]*http.Client{
		"bounded": NewBoundedHTTPClient(),
		"network": {Transport: StripForwarding(NetworkTransport())},
	} {
		req, _ := http.NewRequest("GET", srv.URL, nil)
		for _, h := range forwardingHeaders {
			req.Header.Set(h, "198.51.100.7")
		}
		req.Header.Set("X-Kept", "yes")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		resp.Body.Close()
		h := <-got
		for _, f := range forwardingHeaders {
			if v := h.Get(f); v != "" {
				t.Errorf("%s: sent %s: %q", name, f, v)
			}
			if req.Header.Get(f) == "" {
				t.Errorf("%s: the caller's request lost %s", name, f)
			}
		}
		if h.Get("X-Kept") != "yes" {
			t.Errorf("%s: another header was dropped", name)
		}
	}
	// Each client this package makes strips them, whichever dial rule it has.
	for name, c := range map[string]*http.Client{"public": NewPublicHTTPClient(), "fetch": FetchHTTPClient(false)} {
		if _, ok := c.Transport.(stripForwarding); !ok || BaseTransport(c.Transport) == nil {
			t.Errorf("%s client does not strip: %T", name, c.Transport)
		}
	}
}
