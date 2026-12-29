package main

import (
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestPopupShimWrapped guards the cheap structural invariants of the
// injected shim: it is exactly one <script> element wrapping the embedded
// IIFE. A failure means the embed target or the wrapper drifted.
func TestPopupShimWrapped(t *testing.T) {
	if !strings.HasPrefix(popup_shim_script, "<script>") || !strings.HasSuffix(popup_shim_script, "</script>") {
		t.Fatalf("popup_shim_script must be a single <script> element, got prefix %.10q / suffix %.10q",
			popup_shim_script, popup_shim_script[len(popup_shim_script)-10:])
	}
	js := strings.TrimSpace(popup_shim_js)
	if js == "" {
		t.Fatal("embedded assets/popup_shim.js is empty")
	}
	if !strings.HasPrefix(js, "(function(") {
		t.Errorf("shim should be an IIFE; starts with %.20q", js)
	}
	tail := js
	if len(tail) > 20 {
		tail = tail[len(tail)-20:]
	}
	if !strings.HasSuffix(js, ")();") {
		t.Errorf("shim IIFE should be self-invoked; ends with %q", tail)
	}
}

// TestPopupShimSyntax runs `node --check` on the embedded shim so a JS
// syntax error fails the test instead of shipping. This is the guard for
// the bug class that bit us twice: the shim is injected as one line, so a
// single missing semicolon throws "Unexpected token" in JavaScriptCore
// and silently kills EVERY popup. Skipped when node isn't installed.
func TestPopupShimSyntax(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping JS syntax check")
	}
	f, err := os.CreateTemp("", "popup_shim_*.js")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(popup_shim_js); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if out, err := exec.Command(node, "--check", f.Name()).CombinedOutput(); err != nil {
		t.Fatalf("assets/popup_shim.js failed `node --check`: %v\n%s", err, out)
	}
}

// TestContextMenuIsNotImageOnly guards the fix for a right click that ate the
// selection instead of offering to copy it.
//
// The menu used to bail unless the target was an <img>, leaving text clicks to
// the webview's native menu. When that menu does not appear — which is the
// platform's business, not ours — the click has already collapsed the
// selection, so the text is gone before a Copy item can be looked for. Taking
// the event unconditionally, and calling preventDefault, is the whole fix; an
// early return on a non-image would silently restore the bug.
func TestContextMenuIsNotImageOnly(t *testing.T) {
	if strings.Contains(popup_shim_js, "if(!img)return;") {
		t.Error("the context menu bails on non-image targets again; text right-clicks will lose the selection")
	}
	for _, want := range []string{
		"function context_at(",       // selection captured AT right-click time
		"window.__desktop_copy_text", // menu Copy rides the one Go-side copy path
	} {
		if !strings.Contains(popup_shim_js, want) {
			t.Errorf("shim is missing %q", want)
		}
	}
}

// TestContextMenuCapturesBeforeItDraws guards the ordering the fix depends on:
// the selection is read, then the default is prevented, and only then is a
// menu built. Reading the selection after preventDefault would still work, but
// building the menu before either is what lets a click land and collapse it.
func TestContextMenuCapturesBeforeItDraws(t *testing.T) {
	capture := strings.Index(popup_shim_js, "var ctx=context_at(e);")
	prevent := strings.Index(popup_shim_js, "e.preventDefault();e.stopPropagation();\n  open_menu(")
	if capture < 0 || prevent < 0 {
		t.Fatalf("contextmenu handler shape changed (capture=%d prevent=%d)", capture, prevent)
	}
	if capture > prevent {
		t.Error("the selection must be captured before the menu is opened")
	}
}

// The floating Refresh button sits at the top-right of the webview, over the
// page's own header. Something has to move out from under it, and WHICH thing
// is the part that went wrong: the shim used to nudge .ui-live-pill-wrap, which
// worked exactly as long as the live pill was the rightmost control in that
// header. A notifications bell was later added to its right and landed
// underneath the button, with the pill politely shifted clear of nothing.
//
// Padding the header clears whatever is rightmost today and whatever is added
// tomorrow, so this pins the rule to the BAR rather than to any one control.
func TestRefreshButtonClearsTheHeaderNotOneControl(t *testing.T) {
	if !strings.Contains(popup_shim_js, ".ui-page-header{padding-right:") {
		t.Error("the Refresh button no longer reserves space on the header itself; " +
			"whatever sits rightmost will end up under it")
	}
	// The dashboard has no .ui-page-header: its Account/Logout bar is pinned
	// to the top right on its own and sat under the button. The bar moves, and
	// the bell's panel with it, or the panel opens under the button too.
	if !strings.Contains(popup_shim_js, ".auth-bar,.notify-panel,#webui-live-ribbon{right:") {
		t.Error("the dashboard's fixed account bar is not moved out from under Refresh")
	}
	// Naming a single control again would reintroduce exactly the bug above.
	for _, one := range []string{".ui-live-pill-wrap{margin-right", ".ui-bell-wrap{margin-right"} {
		if strings.Contains(popup_shim_js, one) {
			t.Errorf("the shim moves one named control (%s) out from under Refresh; "+
				"the next control added to that header's right will be the one underneath it", one)
		}
	}
}

// TestPopupShimSavesURLDownloads guards downloads that are not an inline data:
// link. WKWebView ignores <a download> on every href, and the shim used to
// rescue only data: links, so a same-origin export URL (Knowledge, the bundle
// client) or a blob: link (servitor) was a dead click with a 200 in the server
// log. The harness clicks a URL download and a refused one, and checks the
// first reaches the native save and the second says why it failed.
func TestPopupShimSavesURLDownloads(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping shim behaviour check")
	}
	f, err := os.CreateTemp("", "popup_shim_*.js")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(popup_shim_js); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if out, err := exec.Command(node, "testdata/shim_download.js", f.Name()).CombinedOutput(); err != nil {
		t.Fatalf("a URL download did not reach the native save, or a refused one said nothing: %v\n%s", err, out)
	}
}

// A save with no extension gets one from the type: a kept picture or song
// saved after a reload arrives named only "image" or "audio".
func TestASaveNameGetsItsExtension(t *testing.T) {
	for _, c := range []struct{ name, mime, want string }{
		{"image", "image/jpeg", "image.jpg"},
		{"audio", "audio/mpeg", "audio.mp3"},
		{"song.mp3", "audio/mpeg", "song.mp3"},
		{"", "image/png", "download.png"},
		{"notes", "", "notes"},
	} {
		if got := nameWithExt(c.name, c.mime); got != c.want {
			t.Errorf("nameWithExt(%q, %q) = %q, want %q", c.name, c.mime, got, c.want)
		}
	}
}

// Right-click over Forge's terminal offers Paste, which went missing because
// the menu offered it only over an editable field and the terminal has none.
// The page says where a paste goes (__desktopTerminalPaste) and Go pastes from
// the pasteboard, so the text never reaches the page. And a terminal that
// answers an empty string for its selection means "nothing highlighted": no
// Copy, rather than a Copy that copies the word under the pointer.
func TestTerminalRightClickOffersPaste(t *testing.T) {
	for _, want := range []string{
		"window.__desktopTerminalPaste",
		"terminal:terminal_paste(t)",
		"fetch('/__desktop/terminalpaste',{method:'POST'})",
		"owns?(ctx.provided!=='')",
	} {
		if !strings.Contains(popup_shim_js, want) {
			t.Errorf("shim is missing %q", want)
		}
	}
	if !strings.Contains(popup_shim_js, "if(ctx.terminal){") {
		t.Error("the terminal Paste must be its own branch, not gated on an editable field")
	}
}

// A same-origin window.open opens in the page's panel (the web runtime's
// uiOpenPanel), the same one the dashboard uses, and falls back to the
// shim's own overlay only on a page without it. Inside a frame (a panel) it
// asks the main window, so nothing opens a second overlay inside the panel,
// and a framed page gets no Refresh button of its own. A page made in memory
// (blob: or data:) is shown as a document in the shim's overlay instead.
func TestWindowOpenUsesThePanel(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	js := popup_shim_js
	cut := func(from, to string) string {
		a := strings.Index(js, from)
		b := strings.Index(js[a+1:], to)
		if a < 0 || b < 0 {
			t.Fatalf("could not find %q in the shim", from)
		}
		return js[a : a+1+b]
	}
	open := cut("window.open=function(url){", "function __desktop_is_cross_origin(")
	cross := cut("function __desktop_is_cross_origin(", "document.addEventListener('click'")
	harness := `
var calls = [];
function is_external(url){return /^https?:\/\//i.test(url);}
function __desktop_open_external(u){calls.push('external '+u);}
function open_overlay(u){calls.push('overlay '+u);}
function __desktop_open_doc(u){calls.push('doc '+u);}
var location = {href: 'https://gohort.example/x', origin: 'https://gohort.example'};
function page(win){ var window = win; window.self = win; if (!win.top) win.top = win; ` + open + cross + ` return win; }
var top = page({uiOpenPanel: function(o){ calls.push('panel ' + o.url); }});
top.open('/apps/x');
top.open('https://gohort.example/apps/y');
top.open('https://elsewhere.example/z');
page({}).open('/apps/w');
var framed = page({top: top});
framed.open('/apps/v');
top.open('blob:https://gohort.example/1a2b');
framed.open('blob:https://gohort.example/3c4d');
top.open('data:text/html;base64,PGgxPg==');
console.log(calls.join('|'));
`
	f, err := os.CreateTemp(t.TempDir(), "open_*.js")
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(harness)
	f.Close()
	out, err := exec.Command(node, f.Name()).CombinedOutput()
	if err != nil {
		t.Fatalf("harness: %v\n%s", err, out)
	}
	want := "panel /apps/x|panel https://gohort.example/apps/y|external https://elsewhere.example/z|overlay /apps/w|panel /apps/v" +
		"|doc blob:https://gohort.example/1a2b|doc blob:https://gohort.example/3c4d|doc data:text/html;base64,PGgxPg=="
	if got := strings.TrimSpace(string(out)); got != want {
		t.Errorf("window.open went\n  %s\nwant\n  %s", got, want)
	}
	if !strings.Contains(js, "function add_refresh(){if(window.top!==window.self)return;") {
		t.Error("a framed page gets the Refresh button")
	}
	// A page made in memory (the artifact pane's ↗) is read and shown in the
	// shim's own overlay, sandboxed, never loaded as an address: loaded as one
	// it took the whole window, with nothing on it leading back.
	for _, want := range []string{
		"function __desktop_open_doc(u){fetch(u).then(function(r){return r.text();}).then(function(h){open_overlay(u,h);})",
		"if(html!=null){iframe.setAttribute('sandbox','allow-scripts allow-modals');iframe.srcdoc=html;}else{iframe.src=url;}",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("the shim lost %q", want)
		}
	}
}

// A redirect becomes a page that navigates with a script. Its target cannot
// end that script and run its own, and a target that is not a web address
// (javascript:, data:) is not navigated to at all.
func TestARedirectBouncePageRunsNoScriptOfItsTarget(t *testing.T) {
	bounce := func(loc string) (int, string) {
		resp := &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {loc}, "Content-Type": {"text/html"}},
			Body: io.NopCloser(strings.NewReader("Found"))}
		if err := rewrite_redirect_as_js(resp); err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	code, body := bounce("/login?next=%2Fapps%2F")
	if code != http.StatusOK || !strings.Contains(body, `location.replace("/login?next=%2Fapps%2F")`) {
		t.Errorf("an ordinary redirect: %d\n%s", code, body)
	}
	_, body = bounce(`/x</script><script>alert(1)</script>`)
	if strings.Contains(body, "<script>alert(1)") || strings.Count(body, "</script>") != strings.Count(redirect_bounce_html, "</script>") {
		t.Errorf("the target ended the bounce page's script:\n%s", body)
	}
	if !strings.Contains(body, `location.replace("/x\u003c/script\u003e`) {
		t.Errorf("the target is not kept, escaped, in the script:\n%s", body)
	}
	for _, loc := range []string{"javascript:alert(1)", "JavaScript:alert(1)", "data:text/html,<script>alert(1)</script>", "java\tscript:alert(1)"} {
		if code, body := bounce(loc); code != http.StatusFound || strings.Contains(body, "location.replace") {
			t.Errorf("%q was bounced to: %d\n%s", loc, code, body)
		}
	}
	if code, _ := bounce("https://example.com/signed-in"); code != http.StatusOK {
		t.Errorf("an https redirect was not bounced: %d", code)
	}
}
