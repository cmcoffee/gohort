package browser

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A framed document's load-time fetch is bridged through the top page by
// message, so it starts after the idle wait has already returned. The check
// used to snapshot the moment nothing was in flight, before that fetch began,
// and reported a page that did fetch its data as never having fetched it.
func TestCheckWaitsForTheNetworkToGoQuiet(t *testing.T) {
	settled := time.Unix(1000, 0)
	at := func(d time.Duration) time.Time { return settled.Add(d) }

	// Nothing ever started after the idle wait: the window still runs from
	// the idle wait, so a late bridged fetch has its chance to begin.
	if checkSettled(at(300*time.Millisecond), settled, at(-5*time.Second), 0) {
		t.Error("an empty network is not yet a quiet one: wait out the window from the idle wait")
	}
	if !checkSettled(at(checkQuietWindow), settled, at(-5*time.Second), 0) {
		t.Error("an already-quiet page should pay the window once and no more")
	}

	// A request started after the idle wait restarts the window.
	if checkSettled(at(1500*time.Millisecond), settled, at(800*time.Millisecond), 0) {
		t.Error("a request started 700ms ago means the page is still loading")
	}
	if !checkSettled(at(1900*time.Millisecond), settled, at(800*time.Millisecond), 0) {
		t.Error("a full quiet window after the last request should settle")
	}

	// In flight never settles; the caller's deadline bounds that case.
	if checkSettled(at(time.Minute), settled, at(-time.Second), 1) {
		t.Error("a request still in flight must not settle")
	}

	// A page that never goes quiet (a fast poll) stops waiting for quiet
	// after checkQuietMax, once nothing is in flight.
	if !checkSettled(at(checkQuietMax), settled, at(checkQuietMax-100*time.Millisecond), 0) {
		t.Error("a chatty page must not hold the check past checkQuietMax")
	}
}

// A page check counts the WebGL contexts a page asks for and is refused, in
// the page and in a sandboxed frame as an app's page is, so a report can say
// a blank 3D view is the checker's (it runs without a GPU), not the page's.
// The pages say themselves whether they got one; the count must agree,
// whether or not this browser has WebGL.
func TestAPageCheckCountsTheWebGLItWasRefused(t *testing.T) {
	b := testBrowser(t)
	const ask = `var c = document.createElement('canvas'); var got = !!(c.getContext('webgl2') || c.getContext('webgl')); document.body.setAttribute('data-got', got ? 'yes' : 'no');`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<!DOCTYPE html><html><body><canvas></canvas><script>` + ask + `</script>` +
			`<iframe sandbox="allow-scripts" srcdoc="<body><script>` + strings.ReplaceAll(ask, "'", "&#39;") + `</script></body>"></iframe></body></html>`))
	}))
	defer srv.Close()
	page := b.MustPage("")
	if _, err := page.EvalOnNewDocument(checkWebGLCounter); err != nil {
		t.Fatal(err)
	}
	page.MustNavigate(srv.URL).MustWaitLoad()
	time.Sleep(300 * time.Millisecond)

	got := page.MustEval(`() => document.body.getAttribute('data-got')`).Str()
	want := 0
	if got == "no" {
		want = 2 // webgl2, then webgl
	}
	if n := page.MustEval(checkWebGLRead).Int(); n != want {
		t.Errorf("the page got WebGL %q and the count is %d, want %d", got, n, want)
	}
	fr := page.MustElement("iframe").MustFrame()
	fgot := fr.MustEval(`() => document.body.getAttribute('data-got')`).Str()
	fwant := 0
	if fgot == "no" {
		fwant = 2
	}
	if n := fr.MustEval(checkWebGLRead).Int(); n != fwant {
		t.Errorf("the sandboxed frame got WebGL %q and the count is %d, want %d", fgot, n, fwant)
	}
	t.Logf("this browser's WebGL: page %s, frame %s", got, fgot)
}

// A request cut by the checking machine's network changing says nothing
// about the page, and is not counted against it: counted, it refused an
// install for the framework's own long poll. A real failure still is.
func TestARequestCutByTheMachinesNetworkIsNotThePages(t *testing.T) {
	for _, e := range []string{"net::ERR_NETWORK_CHANGED", " net::ERR_NETWORK_IO_SUSPENDED "} {
		if !hostNetworkFailure(e) {
			t.Errorf("%q was counted against the page", e)
		}
	}
	for _, e := range []string{"net::ERR_CONNECTION_REFUSED", "net::ERR_NAME_NOT_RESOLVED", "net::ERR_FAILED", ""} {
		if hostNetworkFailure(e) {
			t.Errorf("%q, a real failure, was let off", e)
		}
	}
}
