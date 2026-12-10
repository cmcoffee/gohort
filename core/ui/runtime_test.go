package ui

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// NOTE ON THE FILENAME: this cannot be called runtime_js_test.go. Go reads a
// trailing _js as the GOOS build constraint (js/wasm) and silently drops the
// file from the package — `go test` reports "no tests to run" and everything
// here never executes. Same trap for _linux, _windows, _amd64, and friends.
//
// The client runtime is plain JS with no build step, so a regression in it
// cannot be caught by `go build`. These harnesses stub the DOM and drive the
// runtime's pure and near-pure pieces (markdown section parsing, the shared
// document-core builders) under node.
//
// Skipped when node isn't installed: it's a real gate where node exists and a
// non-event where it doesn't, rather than a hard dependency for building.
func TestRuntimeJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping runtime JS tests")
	}
	dir := filepath.Join("assets", "runtime", "testdata")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	ran := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, "_test.js") {
			continue
		}
		ran++
		t.Run(strings.TrimSuffix(name, "_test.js"), func(t *testing.T) {
			cmd := exec.Command(node, filepath.Join(dir, name))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed: %v\n%s", name, err, out)
			}
			// A harness that prints failures but exits 0 would pass silently.
			if strings.Contains(string(out), "FAIL") {
				t.Fatalf("%s reported failures:\n%s", name, out)
			}
		})
	}
	if ran == 0 {
		t.Fatal("no runtime JS harnesses found — did testdata move?")
	}
}

// The runtime is one program split across ordered fragments, so a syntax error
// in any of them only shows up once they're concatenated. assembleRuntimeJS
// already panics on a missing file; this checks the assembled result parses.
func TestRuntimeJSParses(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping runtime parse check")
	}
	f, err := os.CreateTemp(t.TempDir(), "runtime-*.js")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(runtimeJS); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if out, err := exec.Command(node, "--check", f.Name()).CombinedOutput(); err != nil {
		t.Fatalf("assembled runtime does not parse: %v\n%s", err, out)
	}
}

// Full-height panels size themselves as "a viewport minus the page chrome".
// The chrome used to be a hardcoded guess — 70px, 90px, 120px — and the guess
// was wrong on a phone: a 44px tap-target back link plus #ui-root's top and
// bottom padding plus the home-indicator safe area overshoot 120px, so the page
// overflowed the viewport and the composer landed below the fold. It's now
// measured at runtime (syncViewport in 99_epilogue.js) and published as
// --ui-chrome-h. The literals remain as var() fallbacks for the paint before
// the measurement lands, which means a new panel copied from an existing rule
// can silently reintroduce the bug by keeping the fallback and dropping the
// var(). That pairing is what this pins.
//
// Note what is deliberately NOT checked: which viewport a panel measures
// against. --ui-vh (the visual viewport, which shrinks for the on-screen
// keyboard) is right only for a panel that owns exactly one viewport. The
// mobile agent layout instead relies on the document being TALLER than the
// viewport so the header can be scrolled off the top, and sizing it to the
// visual viewport collapsed that surplus the moment the keyboard opened —
// scrollY clamped to 0 and the chrome snapped back over the conversation. So
// 100dvh is a legitimate choice there and must stay allowed; only the chrome
// subtraction is ever a guess.

// stripCSSComments removes /* ... */ runs. Without this the scan below reads a
// comment that merely NAMES --ui-vh as if the rule declared it — which is
// exactly what these rules' comments do.
func stripCSSComments(css string) string {
	var b strings.Builder
	for {
		i := strings.Index(css, "/*")
		if i < 0 {
			b.WriteString(css)
			return b.String()
		}
		b.WriteString(css[:i])
		j := strings.Index(css[i+2:], "*/")
		if j < 0 {
			return b.String() // unterminated; nothing meaningful follows
		}
		css = css[i+2+j+2:]
	}
}

// cssDeclBlocks returns every innermost declaration list in the stylesheet —
// the bodies with no further nested block, i.e. actual rules rather than
// @media wrappers.
func cssDeclBlocks(css string) []string {
	css = stripCSSComments(css)
	var out []string
	var opens []int // stack of '{' positions
	nested := map[int]bool{}
	for i := 0; i < len(css); i++ {
		switch css[i] {
		case '{':
			if len(opens) > 0 {
				nested[opens[len(opens)-1]] = true // parent holds a block
			}
			opens = append(opens, i)
		case '}':
			if len(opens) == 0 {
				continue
			}
			start := opens[len(opens)-1]
			opens = opens[:len(opens)-1]
			if !nested[start] {
				out = append(out, css[start+1:i])
			}
		}
	}
	return out
}

// subtractsPixelsFromViewport reports whether a declaration sizes `height` to a
// viewport MINUS a fixed pixel amount — i.e. it is guessing at the page chrome.
// A bare `height: 100dvh` guesses nothing and is not flagged.
func subtractsPixelsFromViewport(decl string) bool {
	d := strings.TrimSpace(decl)
	if !strings.HasPrefix(d, "height:") {
		return false // min-height/max-height are floors and caps, not the fill
	}
	v := d[len("height:"):]
	if !strings.Contains(v, "100vh") && !strings.Contains(v, "100dvh") {
		return false
	}
	// Any "- <digits>px" term is a chrome constant. The measured form spells it
	// var(--ui-chrome-h, 70px), so the block-level check below still passes.
	for i := strings.Index(v, "- "); i >= 0; i = strings.Index(v, "- ") {
		v = v[i+2:]
		j := 0
		for j < len(v) && v[j] >= '0' && v[j] <= '9' {
			j++
		}
		if j > 0 && strings.HasPrefix(v[j:], "px") {
			return true
		}
	}
	return false
}

func TestFullHeightPanelsMeasureTheChrome(t *testing.T) {
	for _, block := range cssDeclBlocks(runtimeCSS) {
		var guesses, measured bool
		for _, decl := range strings.Split(block, ";") {
			if subtractsPixelsFromViewport(decl) {
				guesses = true
			}
			if strings.Contains(decl, "--ui-chrome-h") {
				measured = true
			}
		}
		if guesses && !measured {
			t.Errorf("rule subtracts a hardcoded page chrome from the viewport "+
				"without the measured var(--ui-chrome-h, ...):\n%s",
				strings.TrimSpace(block))
		}
	}
}

func TestTheRuntimePublishesTheChrome(t *testing.T) {
	// The runtime must actually publish what everything else reads.
	for _, prop := range []string{"--ui-vh", "--ui-chrome-h"} {
		if !strings.Contains(runtimeJS, "setProperty('"+prop+"'") {
			t.Errorf("runtime never sets %s — every panel falls back to a guess", prop)
		}
	}
}

// On a wide screen the conversation reads in one centred column, and the
// composer pill and its attachment chips sit centred under it, half the pane
// and 52rem at least: reading can use the width, typing a mile across cannot.
func TestTheThreadAndTheComposerAreCentredColumns(t *testing.T) {
	css := stripCSSComments(runtimeCSS)
	if !strings.Contains(css, ".ui-agent { --ui-agent-column:") {
		t.Fatal("the agent panel no longer sets its column width")
	}
	if !strings.Contains(css, ".ui-agent { --ui-agent-composer: min(var(--ui-agent-column, 100%), max(52rem, 50%)); }") {
		t.Error("the composer is no longer kept to a typing width under the column")
	}
	// A phone's own rules set their edges outright: narrower than the
	// column, there is nothing to centre.
	for sel, column := range map[string]string{
		".ui-agent-convo-log":           "calc((100% - var(--ui-agent-column, 100%)) / 2)",
		".ui-agent .ui-agent-input-row": "calc((100% - var(--ui-agent-composer, 100%)) / 2)",
		".ui-agent-attach-strip":        "calc((100% - var(--ui-agent-composer, 100%)) / 2)",
	} {
		on := false
		for _, rule := range strings.Split(css, "}") {
			head, body, ok := strings.Cut(rule, "{")
			if ok && strings.TrimSpace(head) == sel && strings.Contains(body, column) {
				on = true
			}
		}
		if !on {
			t.Errorf("%s is not centred on its column (%s)", sel, column)
		}
	}
}

// No ellipsis character anywhere the UI draws: the owner does not want the
// single-character "…" at all (it does not survive a copy and paste, and
// reads as noise). Cut text fades at its end instead (ui-cut-fade-x and -y in
// runtime.css), so the two CSS cuts that make a browser draw one, an
// ellipsis text-overflow and a line clamp, are not used, and no shipped
// source writes the character itself. Reading it is fine: a pattern that
// matches it in text that arrives is on the list below.
func TestNothingDrawsAnEllipsisCharacter(t *testing.T) {
	root := filepath.Join("..", "..")
	ell := "…"
	readsIt := map[string]bool{
		"core/agent_loop_replyguards.go":         true, // sentence and clause ends, in model output
		"core/ui/assets/runtime/35_ask_cards.js": true, // trims an option label as typed
	}
	cuts := regexp.MustCompile(`text-overflow:\s*ellipsis|line-clamp`)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "testdata", "vendor", "docs":
				return filepath.SkipDir
			}
			return nil
		}
		ext := filepath.Ext(path)
		if ext != ".go" && ext != ".js" && ext != ".html" && ext != ".css" || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		s := string(b)
		if loc := cuts.FindStringIndex(s); loc != nil {
			t.Errorf("%s:%d cuts with the browser's ellipsis (%q): use the fade, ui-cut-fade-x or -y", rel, strings.Count(s[:loc[0]], "\n")+1, s[loc[0]:loc[1]])
		}
		if i := strings.Index(s, ell); i >= 0 && !readsIt[rel] {
			t.Errorf("%s:%d writes the ellipsis character: cut text ends in \"...\" or fades", rel, strings.Count(s[:i], "\n")+1)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The panel rides ahead of the runtime's fragments, so a page inside one is
// marked before its header is drawn, and stands alone at /_ui/panel.js for a
// page without the runtime (the dashboard).
func TestThePanelRidesTheRuntimeAndStandsAlone(t *testing.T) {
	prelude, _ := runtimeJSParts.ReadFile("assets/runtime/00_prelude.js")
	at := strings.Index(runtimeJS, panelScript)
	if panelScript == "" || at < 0 || at > strings.Index(runtimeJS, string(prelude[:200])) {
		t.Fatal("the panel is not in the runtime ahead of its fragments")
	}
	mux := http.NewServeMux()
	MountRuntime(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/_ui/panel.js", nil))
	if w.Code != http.StatusOK || w.Body.String() != panelScript || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/javascript") {
		t.Errorf("/_ui/panel.js: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
}
