package websearch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/sourcehooks"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A refusal gets a try in the browser; a page's own answer does not.
func TestBlockedFetchTellsARefusalFromAMiss(t *testing.T) {
	for _, c := range []struct {
		err  error
		text string
		want string
	}{
		{&httpStatusError{code: 403}, "", "HTTP 403"},
		{&httpStatusError{code: 429}, "", "HTTP 429"},
		{&httpStatusError{code: 522}, "", "HTTP 522"},
		{&httpStatusError{code: 404}, "", ""},
		{&httpStatusError{code: 500}, "", ""},
		{nil, "Verify you are human by completing the action below.", "a wall instead of the page"},
		{nil, `{"status":"ok"}`, ""},
		{nil, "", ""},
	} {
		if got := blockedFetch(c.err, c.text); got != c.want {
			t.Errorf("blockedFetch(%v, %q) = %q, want %q", c.err, c.text, got, c.want)
		}
	}
}

// A page answered with a refusal keeps its status code, so the caller can
// tell it from a miss.
func TestARefusedFetchKeepsItsStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer srv.Close()
	_, _, err := fetchArticleInternal(adminFetch(), srv.URL+"/page", 8000)
	if got := blockedFetch(err, ""); got != "HTTP 403" {
		t.Errorf("a 403 read as %q (err %v)", got, err)
	}
}

// An API that serves only JSON answers a request that does not accept it
// with HTTP 415, as api.github.com does. fetch_url accepts it, and keeps the
// JSON as it came, HTML inside its strings included.
func TestAJSONOnlyAPIIsRead(t *testing.T) {
	const body = `[{"tag_name": "v2.0", "body": "Fix <b>prefill</b> & more"}]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept"), "application/json") && !strings.Contains(r.Header.Get("Accept"), "*/*") {
			http.Error(w, "Unsupported Media Type", http.StatusUnsupportedMediaType)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Write([]byte(body + "\n"))
	}))
	defer srv.Close()
	text, _, err := fetchArticleInternal(adminFetch(), srv.URL+"/repos/x/y/releases", 0)
	if err != nil {
		t.Fatalf("the API refused the fetch: %v", err)
	}
	if text != body {
		t.Errorf("the JSON was changed:\n got %s\nwant %s", text, body)
	}
	// And a page is still what it asks for first.
	if !strings.HasPrefix(fetchAccept, "text/html,") {
		t.Errorf("a page should come first: %s", fetchAccept)
	}
}

func TestJSONTypes(t *testing.T) {
	for ct, want := range map[string]bool{
		"application/json": true, "application/json; charset=utf-8": true,
		"application/vnd.github+json": true, "application/ld+json": true,
		"text/html": false, "application/jsonp": false, "": false,
	} {
		if isJSONType(ct) != want {
			t.Errorf("isJSONType(%q) = %v", ct, !want)
		}
	}
}

// adminFetch is an administrator's reach: this network and the machine gohort
// runs on. A test server is on this machine, so it stands in for this network
// only with this reach.
func adminFetch() context.Context {
	return sourcehooks.WithThisMachineReach(context.Background())
}

// A page read reaches this network, and its address is checked where it is
// dialled, redirects included: a page that redirects to the metadata address
// is refused, which the plain client before it followed. The machine gohort
// runs on is an administrator's to read: the pipeline's reach, with no
// person behind it, is refused it. Unmarked work (a peer's) and a turn for a
// person outside gohort keep to public addresses.
func TestAPageReadReachesThisNetworkButNeverMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hop" {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("an internal page"))
	}))
	defer srv.Close()
	if text, _, err := fetchArticleInternal(adminFetch(), srv.URL+"/page", 0); err != nil || !strings.Contains(text, "internal page") {
		t.Errorf("a page on this network: %q %v", text, err)
	}
	if _, _, err := fetchArticleInternal(pipelineFetch(), srv.URL+"/page", 0); err == nil || !strings.Contains(err.Error(), "machine gohort runs on") {
		t.Errorf("the pipeline read a page on this machine: %v", err)
	}
	if _, _, err := fetchArticleInternal(adminFetch(), srv.URL+"/hop", 0); err == nil || !strings.Contains(err.Error(), "metadata") {
		t.Errorf("a redirect to the metadata address: %v", err)
	}
	if _, _, err := fetchArticleInternal(pipelineFetch(), "http://169.254.169.254/latest/", 0); err == nil || !strings.Contains(err.Error(), "metadata") {
		t.Errorf("the metadata address itself: %v", err)
	}
	if _, _, err := fetchArticleInternal(context.Background(), srv.URL+"/page", 0); err == nil {
		t.Error("unmarked work read a page on this network")
	}
	if _, err := (&FetchURLTool{}).runImpl(map[string]any{"url": srv.URL + "/page"}, &ToolSession{Username: "outside:key1:pat"}); err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Errorf("a turn for a person outside gohort: %v", err)
	}

	// fetch_url on a person's turn: an administrator's reads this machine,
	// anyone else's is refused it.
	adb := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(adb, "boss", "pw", true)
	AuthSetUser(adb, "dana", "pw", false)
	prev := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prev })
	if out, err := (&FetchURLTool{}).runImpl(map[string]any{"url": srv.URL + "/page"}, &ToolSession{Username: "boss"}); err != nil || !strings.Contains(out, "internal page") {
		t.Errorf("an administrator's fetch_url on this machine: %q %v", out, err)
	}
	if out, err := (&FetchURLTool{}).runImpl(map[string]any{"url": srv.URL + "/page"}, &ToolSession{Username: "dana"}); err == nil && strings.Contains(out, "internal page") {
		t.Errorf("a person's fetch_url read this machine: %q", out)
	}
}

// A page whose server sends its headers and then nothing is given up after
// the stall limit, not waited on for the rest of the turn.
func TestAStalledPageReadIsGivenUp(t *testing.T) {
	prevStall, prevLimit := pageReadStall, pageReadLimit
	pageReadStall, pageReadLimit = 200*time.Millisecond, 30*time.Second
	t.Cleanup(func() { pageReadStall, pageReadLimit = prevStall, prevLimit })
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("<html><body>the start"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	start := time.Now()
	_, _, err := fetchArticleInternal(pipelineFetch(), srv.URL+"/page", 0)
	// Ended by the stall, long before the overall limit.
	if took := time.Since(start); err == nil || took > 5*time.Second {
		t.Errorf("a stalled read: %v after %s", err, took)
	}

	// A page that trickles a byte at a time, never stalling, still ends at
	// the overall limit.
	pageReadStall = time.Second
	pageReadLimit = 500 * time.Millisecond
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		for {
			if _, err := w.Write([]byte("x")); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-time.After(50 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
	}))
	defer slow.Close()
	start = time.Now()
	_, _, err = fetchArticleInternal(pipelineFetch(), slow.URL+"/page", 0)
	if took := time.Since(start); err == nil || took > 5*time.Second {
		t.Errorf("a trickling read: %v after %s", err, took)
	}
}
