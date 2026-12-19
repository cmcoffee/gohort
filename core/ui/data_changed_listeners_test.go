package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// uiInvalidate dispatches ui-data-changed on window, and an event sent to
// window never reaches document. The chart panel listened on document, so a
// chart over a data source kept its old drawing after every form save until
// the page was reloaded, while the display beside it refreshed.
func TestDataChangedListenersAreOnWindow(t *testing.T) {
	files, err := filepath.Glob("assets/runtime/*.js")
	if err != nil || len(files) == 0 {
		t.Fatalf("no runtime files: %v", err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "document.addEventListener('ui-data-changed'") {
			t.Errorf("%s listens for ui-data-changed on document, which uiInvalidate's window event never reaches", f)
		}
	}
}

// A write names the record it changed (api/x?name=a) and a list reads the set
// (api/x, or api/x?slug={slug}). Views compared the two exactly, so a list
// beside a form that saved one of its rows kept showing the old row until the
// page was reloaded. uiSourceHit matches the endpoint, whatever the query.
func TestAnAnnouncedChangeReachesTheSameEndpointWhateverItsQuery(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	b, err := os.ReadFile("assets/runtime/00_prelude.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	start := strings.Index(src, "window.uiSourceHit = function")
	if start < 0 {
		t.Fatal("no uiSourceHit")
	}
	end := strings.Index(src[start:], "\n  };")
	fn := src[start : start+end+len("\n  };")]
	script := "var window = {};\n" + fn + `
var hit = window.uiSourceHit, bad = [];
function want(v, s, m, why) { if (v !== hit(s, m)) bad.push(why); }
want(true,  ['api/x'], 'api/x', 'the same URL');
want(true,  ['api/x?name=a'], 'api/x', 'a write naming one record, to the list of them');
want(true,  ['api/x'], 'api/x?slug={slug}', 'a write to the set, to a list filtered by query');
want(true,  ['api/y', 'api/x?a=1'], 'api/x?b=2', 'one of several');
want(false, ['api/x/cards'], 'api/x', 'a longer path is another endpoint');
want(false, ['api/x'], 'api/x/cards', 'a shorter path is another endpoint');
want(false, ['api/xy'], 'api/x', 'a path that only starts the same');
want(false, [], 'api/x', 'nothing announced');
want(false, null, 'api/x', 'no sources');
want(false, ['api/x'], '', 'a view with no source');
want(false, [''], '', 'a view with no source, on an empty announcement');
want(false, [null], 'api/x', 'a null source');
console.log(bad.length ? 'FAIL: ' + bad.join('; ') : 'OK');
`
	tmp := filepath.Join(t.TempDir(), "hit.js")
	if err := os.WriteFile(tmp, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "OK" {
		t.Fatalf("%v: %s", err, out)
	}
}

// The views that read a source (table, display, chart, action list) ask
// uiSourceHit, not an exact comparison of their own.
func TestListsMatchAnnouncedSourcesThroughUISourceHit(t *testing.T) {
	b, err := os.ReadFile("assets/runtime/10_basics.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if strings.Contains(src, "sources.indexOf(cfg.source)") {
		t.Error("a view still compares an announced source to its own exactly")
	}
	if n := strings.Count(src, "window.uiSourceHit(ev.detail && ev.detail.sources, cfg.source)"); n != 4 {
		t.Errorf("%d views ask uiSourceHit, not the table, display, chart and action list", n)
	}
}
