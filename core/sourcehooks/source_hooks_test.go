package sourcehooks

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A source asked again for the same or a near query is answered from its
// caches; what failed is not kept, so the next ask goes live again. A search
// connector asked as a source shares the same caches under its own name.
func TestCachedSearchAnswersRepeatsFromItsCache(t *testing.T) {
	SetHookCacheDB(newMemStore())
	t.Cleanup(func() { SetHookCacheDB(nil) })
	calls := 0
	live := func() (string, error) { calls++; return "1. Gohort\n   https://a.example/1\n   About gohort.\n\n", nil }
	for _, q := range []string{"gohort agents", "agents gohort", "the gohort agents"} {
		if out, err := CachedSearch("finder", q, live); err != nil || out == "" {
			t.Fatalf("%q: %q %v", q, out, err)
		}
	}
	if calls != 1 {
		t.Errorf("asked live %d times for one query said three ways", calls)
	}
	fails := 0
	failing := func() (string, error) { fails++; return "", errors.New("rate limited") }
	CachedSearch("finder", "something else", failing)
	CachedSearch("finder", "something else", failing)
	if fails != 2 {
		t.Errorf("a failure was kept: asked %d times", fails)
	}

	saved := ConnectorSearch
	t.Cleanup(func() { ConnectorSearch = saved })
	asked := 0
	ConnectorSearch = func(_ context.Context, name, query string) (string, error) {
		asked++
		return "1. " + name + "\n   https://b.example/1\n\n", nil
	}
	h := SourceHook{Name: "brave-search", Connector: "brave-search"}
	QuerySourceHook(h, "court rulings on drones")
	if out, _ := QuerySourceHook(h, "drones court rulings"); asked != 1 || out == "" {
		t.Errorf("a connector asked again went live: %d calls, %q", asked, out)
	}
}

// The dialer for an address a person chose reaches this network but never a
// cloud metadata address, however it is written: refused before connecting.
func TestTheNetworkDialerRefusesOnlyMetadataAddresses(t *testing.T) {
	for _, addr := range []string{"169.254.169.254:80", "169.254.1.1:80", "[fe80::1]:80", "[::ffff:169.254.169.254]:80",
		"[64:ff9b::a9fe:a9fe]:80", "100.100.100.200:80", "[fd00:ec2::254]:80"} {
		if _, err := NetworkDialer().DialContext(context.Background(), "tcp", addr); err == nil || !strings.Contains(err.Error(), "metadata") {
			t.Errorf("%s: %v", addr, err)
		}
	}
	for _, ip := range []string{"10.0.0.5", "192.168.1.1", "127.0.0.1", "100.64.0.1", "fd00::5", "8.8.8.8"} {
		if MetadataIP(net.ParseIP(ip)) {
			t.Errorf("%s read as a metadata address", ip)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := NetworkTransport().DialContext(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("a loopback service beside gohort: %v", err)
	}
	c.Close()
}

// FetchHTTPClient keeps a public caller off this network where it dials, and
// lets any other reach it.
func TestFetchHTTPClientPicksItsReach(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("here")) }))
	defer srv.Close()
	resp, err := FetchHTTPClient(false).Get(srv.URL)
	if err != nil {
		t.Fatalf("a caller with this network's reach: %v", err)
	}
	resp.Body.Close()
	if _, err := FetchHTTPClient(true).Get(srv.URL); err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Errorf("a public caller reached this network: %v", err)
	}
	if NetworkReachIn(context.Background()) || !NetworkReachIn(WithNetworkReach(context.Background())) {
		t.Error("the reach mark does not read back")
	}
}
