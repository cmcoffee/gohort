package core

// Choosing where pages render, and having every caller follow.
//
// The routing is a swap on BrowserFetchFunc rather than a new call path, so
// browse_page, the sandbox hook, and find_image's render escalation all obey
// the setting without any of them learning that peers exist.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core/media"
)

func TestBrowseRoutesToThePeerAndBackToLocal(t *testing.T) {
	peerImageDB(t)
	prevFetch, prevCfg := BrowserFetchFunc, LoadBrowseConfig()
	t.Cleanup(func() { BrowserFetchFunc = prevFetch; SetBrowseConfig(prevCfg) })

	localCalls := 0
	RegisterBrowserFetch(func(url string, maxChars int) (string, error) {
		localCalls++
		return "local render", nil
	})
	RootDB.Set(remotePeersTable, "gpu-box", RemotePeer{
		Name: "gpu-box", BaseURL: "https://gpu.example", Key: "k", Caps: []string{PeerCapBrowse},
	})

	// Default: local.
	if _, err := BrowserFetchFunc("https://example.com", 100); err != nil {
		t.Fatalf("local browse: %v", err)
	}
	if localCalls != 1 {
		t.Fatalf("default should render locally, local calls = %d", localCalls)
	}

	// Point at the peer. Every existing caller follows, because the variable
	// they all call is the one that changed — that is the whole design.
	SetBrowseConfig(BrowseConfig{Source: PeerProviderValue("gpu-box")})
	if p, ok := BrowsePeer(); !ok || p.Name != "gpu-box" {
		t.Fatalf("the peer is not selected for rendering (ok=%v)", ok)
	}
	// The local browser must now be bypassed. It answers unreachable-host
	// rather than rendering, which is the proof: the call left this machine.
	if _, err := BrowserFetchFunc("https://example.com/article", 100); err == nil {
		t.Error("browsing succeeded against an unreachable peer — the call never left, so routing did not happen")
	}
	if localCalls != 1 {
		t.Errorf("the LOCAL browser was used while a peer was selected (calls = %d)", localCalls)
	}

	// Back to local.
	SetBrowseConfig(BrowseConfig{Source: EmbeddingProviderLocal})
	if _, err := BrowserFetchFunc("https://example.com", 100); err != nil {
		t.Fatal(err)
	}
	if localCalls != 2 {
		t.Errorf("switching back to local did not restore the local browser (calls = %d)", localCalls)
	}
}

// The client half against a REAL serving endpoint. Split from the routing test
// because a single process cannot both borrow rendering and serve it — the
// relay guard refuses, correctly — so this drives peerBrowseFetch directly
// while the global config stays local.
func TestPeerBrowseClientRendersOnTheFarSide(t *testing.T) {
	peerImageDB(t)
	prevFetch := BrowserFetchFunc
	t.Cleanup(func() { BrowserFetchFunc = prevFetch })

	farSide := 0
	RegisterBrowserFetch(func(url string, maxChars int) (string, error) {
		farSide++
		return "rendered on the far side", nil
	})
	pk, _ := MintPeerKey("consumer", []string{PeerCapBrowse}, 0)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/peer/v1/browse", HandlePeerBrowse)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	p := pairedPeer(t, RemotePeer{Name: "gpu-box", BaseURL: srv.URL, Key: pk.Key, Caps: []string{PeerCapBrowse}}, pk)
	out, err := peerBrowseFetch(p, "https://example.com/article", 500)
	if err != nil {
		t.Fatalf("peer browse: %v", err)
	}
	if farSide != 1 {
		t.Errorf("the far side rendered %d times, want 1", farSide)
	}
	if out != "rendered on the far side" {
		t.Errorf("text = %q", out)
	}
}

// A peer selection that has gone stale — forgotten, or its grant pulled — must
// fall back to the local browser rather than failing every browse.
func TestBrowseFallsBackWhenThePeerStopsOffering(t *testing.T) {
	peerImageDB(t)
	prevFetch, prevCfg := BrowserFetchFunc, LoadBrowseConfig()
	t.Cleanup(func() { BrowserFetchFunc = prevFetch; SetBrowseConfig(prevCfg) })

	local := 0
	RegisterBrowserFetch(func(url string, maxChars int) (string, error) { local++; return "local", nil })
	RootDB.Set(remotePeersTable, "gpu-box", RemotePeer{
		Name: "gpu-box", BaseURL: "https://gone.example", Key: "k",
		Caps: []string{PeerCapEmbeddings}, // browse no longer granted
	})
	SetBrowseConfig(BrowseConfig{Source: PeerProviderValue("gpu-box")})

	if _, err := BrowserFetchFunc("https://example.com", 100); err != nil {
		t.Fatalf("browse: %v", err)
	}
	if local != 1 {
		t.Error("a peer that no longer grants browsing should fall back to the local browser, not fail")
	}
}

// The non-public-host guard applies to the peer path too, before anything
// leaves — an agent asking for a LAN address gets a straight answer rather than
// a round trip and a remote 400.
func TestPeerBrowseClientRefusesPrivateHostsLocally(t *testing.T) {
	peerImageDB(t)
	prevCfg := LoadBrowseConfig()
	t.Cleanup(func() { SetBrowseConfig(prevCfg) })
	RootDB.Set(remotePeersTable, "gpu-box", RemotePeer{
		Name: "gpu-box", BaseURL: "https://gpu.example", Key: "k", Caps: []string{PeerCapBrowse},
	})
	p, _ := GetRemotePeer("gpu-box")

	if _, err := peerBrowseFetch(p, "http://192.168.1.1/", 100); err == nil {
		t.Error("a private address was sent to the peer")
	}
}

// Borrowed rendering is not ours to sub-let: an instance that browses on a peer
// must neither advertise browsing nor serve it, or A→B→A becomes a loop.
func TestABorrowingInstanceDoesNotServeBrowse(t *testing.T) {
	peerImageDB(t)
	prevFetch, prevCfg := BrowserFetchFunc, LoadBrowseConfig()
	t.Cleanup(func() { BrowserFetchFunc = prevFetch; SetBrowseConfig(prevCfg) })
	RegisterBrowserFetch(func(url string, maxChars int) (string, error) { return "x", nil })
	RootDB.Set(remotePeersTable, "upstream", RemotePeer{
		Name: "upstream", BaseURL: "https://up.example", Key: "k", Caps: []string{PeerCapBrowse},
	})
	SetBrowseConfig(BrowseConfig{Source: PeerProviderValue("upstream")})

	if peerBrowseServed() {
		t.Error("an instance that borrows rendering still advertises it")
	}
	pk, _ := MintPeerKey("mac", []string{PeerCapBrowse}, 0)
	body, _ := json.Marshal(map[string]any{"url": "https://example.com"})
	r := httptest.NewRequest(http.MethodPost, "/api/peer/v1/browse", strings.NewReader(string(body)))
	r.Header.Set(peerKeyHeader, peerAuth(t, pk))
	w := httptest.NewRecorder()
	HandlePeerBrowse(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("relay → %d, want 503: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "will not relay") {
		t.Errorf("the refusal should say it will not relay: %s", w.Body.String())
	}
}

// Callers fall back to the browser when a guarded plain fetch FAILS, and a
// guarded fetch fails exactly on the URLs its guard refuses. So the routed
// seam refuses them itself: the renderer never sees a file:// or metadata URL
// no matter which caller forgot to re-check.
func TestBrowseSeamRefusesNonPublicURLsBeforeRendering(t *testing.T) {
	prevFetch := BrowserFetchFunc
	browseMu.RLock()
	prevLocal := localBrowse
	browseMu.RUnlock()
	t.Cleanup(func() {
		browseMu.Lock()
		localBrowse = prevLocal
		browseMu.Unlock()
		BrowserFetchFunc = prevFetch
	})

	rendered := 0
	RegisterBrowserFetch(func(url string, maxChars int) (string, error) {
		rendered++
		return "rendered", nil
	})
	for _, u := range []string{
		"file:///etc/passwd",
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:8080/",
		"http://localhost/",
		"javascript:alert(1)",
	} {
		if _, err := BrowserFetchFunc(u, 100); err == nil {
			t.Errorf("%s should be refused at the seam", u)
		}
	}
	if rendered != 0 {
		t.Fatalf("the renderer ran %d time(s) for refused URLs", rendered)
	}
	if _, err := BrowserFetchFunc("https://example.com/", 100); err != nil || rendered != 1 {
		t.Fatalf("a public URL should still render: err=%v rendered=%d", err, rendered)
	}
}

// A connector that renders pages is a source too: every caller of
// BrowserFetchFunc follows it, and the public-web guard still runs first.
func TestBrowseRoutesToAConnector(t *testing.T) {
	prevFetch, prevCfg, prevSvc := BrowserFetchFunc, LoadBrowseConfig(), media.PageService
	t.Cleanup(func() { BrowserFetchFunc = prevFetch; SetBrowseConfig(prevCfg); media.PageService = prevSvc })
	var asked []string
	media.PageService = func(_ context.Context, connector, url string, maxChars int) (string, error) {
		asked = append(asked, connector+" "+url)
		return "rendered by " + connector, nil
	}
	RegisterBrowserFetch(func(url string, maxChars int) (string, error) { return "local render", nil })
	SetBrowseConfig(BrowseConfig{Source: "reader"})
	if out, err := BrowserFetchFunc("https://news.example/a", 100); err != nil || out != "rendered by reader" {
		t.Errorf("through the connector: %q %v", out, err)
	}
	if _, err := BrowserFetchFunc("http://10.0.0.5/", 100); err == nil || len(asked) != 1 {
		t.Errorf("a private address reached the connector: %v %v", err, asked)
	}
	SetBrowseConfig(BrowseConfig{Source: "local"})
	if out, _ := BrowserFetchFunc("https://news.example/a", 100); out != "local render" {
		t.Errorf("back to local: %q", out)
	}
}

// A person's page may be on this network, rendered here: never at a cloud
// metadata address, not on the machine gohort runs on unless the person is an
// administrator, never for a turn of a person outside gohort or unmarked
// work (a peer's), and never sent to a peer renderer, which could not reach
// it and is not told its address.
func TestBrowseForReachesThisNetworkRenderedHere(t *testing.T) {
	peerImageDB(t)
	prevCfg := LoadBrowseConfig()
	t.Cleanup(func() { SetBrowseConfig(prevCfg) })
	local := 0
	RegisterBrowserFetch(func(string, int) (string, error) { local++; return "rendered", nil })
	RootDB.Set(remotePeersTable, "gpu-box", RemotePeer{
		Name: "gpu-box", BaseURL: "https://gpu.invalid", Key: "k", Caps: []string{PeerCapBrowse},
	})

	here := (&ToolSession{Username: "alice"}).FetchContext()
	if out, err := BrowseFor(here, "http://10.0.0.5/", 100); err != nil || out != "rendered" {
		t.Errorf("a person's page on this network: %q %v", out, err)
	}
	if _, err := BrowseFor(here, "http://169.254.169.254/", 100); err == nil || !strings.Contains(err.Error(), "metadata") {
		t.Errorf("the metadata address: %v", err)
	}
	// The machine gohort runs on is an administrator's to render; a person's
	// page there is refused before the renderer is asked.
	before := local
	if _, err := BrowseFor(here, "http://localhost:7001/", 100); err == nil || !strings.Contains(err.Error(), "machine gohort runs on") || local != before {
		t.Errorf("a person's page on this machine: %v (rendered %d)", err, local-before)
	}
	for name, ctx := range map[string]context.Context{
		"unmarked":    context.Background(),
		"an outsider": (&ToolSession{Username: "outside:key1:pat"}).FetchContext(),
	} {
		if _, err := BrowseFor(ctx, "http://10.0.0.5/", 100); err == nil {
			t.Errorf("%s rendered a page on this network", name)
		}
	}
	SetBrowseConfig(BrowseConfig{Source: PeerProviderValue("gpu-box")})
	if _, err := BrowseFor(here, "http://10.0.0.5/", 100); err == nil || !strings.Contains(err.Error(), "sent elsewhere") {
		t.Errorf("a page on this network with a peer renderer: %v", err)
	}
	if local != 1 {
		t.Errorf("the local renderer ran %d times, want 1", local)
	}
}
