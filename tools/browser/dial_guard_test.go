package browser

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core/sourcehooks"
)

// The browser's proxy refuses an address that is not public, for plain http
// and for a CONNECT tunnel alike, and forwards one it allows.
func TestTheBrowserCannotReachThePrivateNetwork(t *testing.T) {
	inside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "internal secret") }))
	defer inside.Close()

	addr, err := startDialGuard(&dialGuard{})
	if err != nil {
		t.Fatal(err)
	}
	proxied := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: addr})}}
	resp, err := proxied.Get(inside.URL)
	if err == nil {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(body), "internal secret") {
			t.Fatal("plain http reached a loopback server through the guard")
		}
	}

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	host := strings.TrimPrefix(inside.URL, "http://")
	io.WriteString(conn, "CONNECT "+host+" HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
	line, _ := bufio.NewReader(conn).ReadString('\n')
	if strings.Contains(line, " 200 ") {
		t.Fatalf("a tunnel to loopback was opened: %q", line)
	}

	// The same proxy told loopback is fine forwards: the refusal above is
	// the address check, not a broken proxy.
	open, _ := startDialGuard(&dialGuard{allowed: func(net.IP) bool { return true }})
	proxied = &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: open})}}
	resp, err = proxied.Get(inside.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "internal secret" {
		t.Errorf("an allowed address was not forwarded: %q", body)
	}
}

// A page check's guard admits exactly the dashboard address it was sent to
// check, and still refuses every other private address, another port on
// loopback included: the shared guard refused the dashboard too, so every
// check of this server's own pages came back a 502.
func TestAPageCheckReachesOnlyItsOwnPage(t *testing.T) {
	dashboard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "the app page") }))
	defer dashboard.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "something else") }))
	defer other.Close()

	also, err := onlyAddress(dashboard.URL + "/apps/x/")
	if err != nil {
		t.Fatal(err)
	}
	addr, stop, err := serveDialGuard(&dialGuard{also: also})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	proxied := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: addr})}}

	resp, err := proxied.Get(dashboard.URL + "/apps/x/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "the app page" {
		t.Fatalf("the checked page was not reached: %d %q", resp.StatusCode, body)
	}
	if resp, err := proxied.Get(other.URL); err == nil {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(body), "something else") {
			t.Fatal("another loopback port was reached through the page check's guard")
		}
	}
}

// The network guard, for a page that may reach this network, lets in a
// server here and refuses a cloud metadata address where it is dialled. And
// a page is refused before any browser starts: metadata for anybody, a host
// on this network for a request that was not marked to reach it.
func TestTheNetworkGuardRefusesOnlyMetadata(t *testing.T) {
	inside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "internal page") }))
	defer inside.Close()
	g := &dialGuard{allowed: notMetadata}
	c, err := g.dial(context.Background(), "tcp", strings.TrimPrefix(inside.URL, "http://"))
	if err != nil {
		t.Fatalf("the network guard refused a server on this network: %v", err)
	}
	c.Close()
	// Refused by the guard's own check, before any packet: an error that
	// is not the guard's would be a dial that was made.
	if _, err := g.dial(context.Background(), "tcp", "169.254.169.254:80"); err == nil || !strings.Contains(err.Error(), "refusing to connect") {
		t.Errorf("the network guard dialled the metadata address: %v", err)
	}

	marked := sourcehooks.WithNetworkReach(context.Background())
	if _, _, err := FetchPageCtx(marked, "http://169.254.169.254/latest/", 100); err == nil || !strings.Contains(err.Error(), "metadata") {
		t.Errorf("a marked page at the metadata address: %v", err)
	}
	if _, _, err := FetchPageCtx(context.Background(), "http://10.0.0.5/", 100); err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Errorf("an unmarked page on this network: %v", err)
	}
}

// The record guard, for a page that may reach this network but not the
// machine gohort runs on (anyone but an administrator), refuses this machine
// and a cloud metadata address where they are dialled, before any packet. A
// page's guard follows its context: none for unmarked work, the record guard
// for network reach, the network guard for an administrator's.
func TestTheRecordGuardRefusesThisMachine(t *testing.T) {
	inside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "internal page") }))
	defer inside.Close()
	g := &dialGuard{allowed: notMetadataNorThisMachine}
	for _, addr := range []string{strings.TrimPrefix(inside.URL, "http://"), "[::1]:80", "0.0.0.0:80", "169.254.169.254:80"} {
		if _, err := g.dial(context.Background(), "tcp", addr); err == nil || !strings.Contains(err.Error(), "refusing to connect") {
			t.Errorf("the record guard dialled %s: %v", addr, err)
		}
	}
	for _, ip := range []string{"10.0.0.5", "192.168.1.20", "8.8.8.8"} {
		if !notMetadataNorThisMachine(net.ParseIP(ip)) {
			t.Errorf("the record guard refuses %s", ip)
		}
	}

	tool := &BrowsePageTool{networkGuard: "127.0.0.1:1", recordGuard: "127.0.0.1:2"}
	bg := context.Background()
	if g := tool.guardFor(bg); g != "" {
		t.Errorf("unmarked work took guard %q", g)
	}
	if g := tool.guardFor(sourcehooks.WithNetworkReach(bg)); g != "127.0.0.1:2" {
		t.Errorf("network reach took guard %q, want the record guard", g)
	}
	if g := tool.guardFor(sourcehooks.WithThisMachineReach(bg)); g != "127.0.0.1:1" {
		t.Errorf("an administrator's reach took guard %q, want the network guard", g)
	}
	// And a page on this machine is refused with a reason before any
	// browser starts, where the guard would leave only a page that failed.
	if _, _, err := FetchPageCtx(sourcehooks.WithNetworkReach(bg), inside.URL, 100); err == nil || !strings.Contains(err.Error(), "machine gohort runs on") {
		t.Errorf("a person's page on this machine: %v", err)
	}
}
