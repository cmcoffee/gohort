package ui

// A toast raised while a dialog is open.
//
// uiOpenModal's overlay sits at z-index 1000 and the form-chip modal's
// at 1100; the toast was at 50. So every "Saved ✓" and every "Save
// failed: ..." raised from inside a modal rendered BEHIND the backdrop.
// The visible result of a failed submit was a button that went back to
// normal and said nothing — which is the same thing a button that does
// nothing looks like.

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestAToastOutranksEveryModalLayer(t *testing.T) {
	prelude := readRuntimeFile(t, "00_prelude.js")

	// The toast's look is .ui-toast's, in the stylesheet.
	toast := regexp.MustCompile(`(?m)^\.ui-toast \{[^}]*z-index:\s*(\d+)`).FindStringSubmatch(runtimeCSS)
	if toast == nil {
		t.Fatal("could not find the toast's z-index")
	}
	tz, _ := strconv.Atoi(toast[1])

	// Dialogs STACK: the base and the per-dialog step come from the
	// counter itself, so the toast has to clear a plausible depth rather
	// than one dialog. Deliberately not "every z-index in the app": the
	// image lightbox sits at 10000 and nothing submits a form under it,
	// so demanding the toast clear that too would be a rule about
	// nothing.
	m := regexp.MustCompile(`return (\d+) \+ modalDepth \* (\d+);`).FindStringSubmatch(prelude)
	if m == nil {
		t.Fatal("could not read the modal z-index counter")
	}
	base, _ := strconv.Atoi(m[1])
	step, _ := strconv.Atoi(m[2])
	const deep = 20 // twenty stacked dialogs, far past anything real
	if want := base + step*deep; tz <= want {
		t.Errorf("a toast at z-index %d is under a stack of %d dialogs (%d) — it would be invisible over one",
			tz, deep, want)
	}
	// And the CSS layer that does not go through the counter.
	css := readRuntimeCSSForTest(t)
	if at := strings.Index(css, ".ui-form-modal-overlay"); at >= 0 {
		if c := regexp.MustCompile(`z-index:\s*(\d+)`).FindStringSubmatch(css[at : at+200]); c != nil {
			z, _ := strconv.Atoi(c[1])
			if tz <= z {
				t.Errorf("a toast at %d sits under .ui-form-modal-overlay at %d", tz, z)
			}
		}
	}
}

// Two dialogs open at once. Every overlay used to be created at a flat
// z-index:1000 — this file's, and the ones apps build themselves — so a
// dialog opened from inside a dialog landed on the same layer as the one
// it came from, with the first still visible underneath. That reads as
// the new modal failing to open, which is how it was reported.
func TestModalsStackAndEscapeClosesOnlyTheTop(t *testing.T) {
	prelude := readRuntimeFile(t, "00_prelude.js")
	for _, want := range []string{
		"window.uiNextModalZ = function()",
		"window.uiReleaseModalZ = function()",
		"data-ui-modal",
	} {
		if !strings.Contains(prelude, want) {
			t.Errorf("the modal stack is missing %q", want)
		}
	}
	// Escape must consult the stack rather than closing unconditionally:
	// each open modal registers its own listener, so one press used to
	// dismiss all of them.
	at := strings.Index(prelude, "function onKey(ev) {")
	if at < 0 {
		t.Fatal("the key handler moved")
	}
	block := prelude[at : at+700]
	if !strings.Contains(block, "querySelectorAll('[data-ui-modal]')") {
		t.Errorf("Escape does not check whether something is above it:\n%s", block)
	}
	// Whether an app's own dialog shares this counter is the app's test
	// to write — this file does not know which apps exist.
}

// And the toast is not the only place a failure lands. It disappears
// after three seconds, and a server's reason for refusing is often a
// paragraph; the form says it too, next to the fields somebody would
// change.
func TestASubmitFailureIsWrittenIntoTheFormItFailedIn(t *testing.T) {
	src := readRuntimeFile(t, "10_basics.js")
	// The SUBMIT path specifically — that string appears in a dozen
	// handlers, and the one under test is the one next to the submit
	// button's own note element.
	anchor := strings.Index(src, "// Post-submit note:")
	if anchor < 0 {
		t.Fatal("the submit button's block moved")
	}
	rest := src[anchor:]
	at := strings.Index(rest, "showToast('Save failed: ' + err.message)")
	if at < 0 {
		t.Fatal("the submit failure path moved")
	}
	window := rest[max0(at-700):at]
	if !strings.Contains(window, "msgEl.textContent = String((err && err.message) || err)") {
		t.Errorf("a failed submit should say so in the form:\n%s", window)
	}
	if !strings.Contains(window, "var(--danger") {
		t.Error("and it should read as a failure, not as a note")
	}
	// A slow submit says it is still working. An endpoint that asks a
	// model to draft something runs for a minute, and a button reading
	// "Saving..." for that long is indistinguishable from a hang.
	if !strings.Contains(src, "Still working. This one runs a model") {
		t.Error("a long submit gives no sign it is still alive")
	}
	// And the note is cleared on success, or a form that just saved
	// keeps showing why it once failed.
	if !strings.Contains(src, "msgEl.style.display = 'none';\n            if (!cfg.redirect_url)") {
		t.Error("a successful submit should clear the previous failure")
	}
}

func max0(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

// ModalButton had its own dialog, and that was the bug behind three
// failed attempts to make a failure visible inside one.
//
// It built a native <dialog> and called showModal(). A top-layer dialog
// renders above every z-index there is, so the toast on a failed submit
// and any second modal opened from inside it landed underneath and
// could not be seen — the button reset and said nothing. Raising the
// toast's z-index could not fix that: the top layer is not a z-index.
//
// One implementation, so a dialog opened from a dialog stacks and a
// toast clears both.
func TestModalButtonUsesTheFrameworksOneModal(t *testing.T) {
	src := readRuntimeFile(t, "10_basics.js")
	at := strings.Index(src, "  function openComponentDialog(o) {")
	if at < 0 {
		t.Fatal("openComponentDialog moved")
	}
	end := strings.Index(src[at:], "components.json_view")
	if end < 0 {
		end = 4000
	}
	body := src[at : at+end]
	// Comment lines stripped: this block EXPLAINS the old dialog, and a
	// test that matched the explanation would fail on its own footnote.
	var code strings.Builder
	for _, line := range strings.Split(body, "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "//") {
			continue
		}
		code.WriteString(line + "\n")
	}
	body = code.String()

	if strings.Contains(body, "showModal()") || strings.Contains(body, "createElement('dialog')") {
		t.Error("modal_button still builds its own top-layer dialog, so nothing raised inside it can be seen")
	}
	if !strings.Contains(body, "window.uiOpenModal({") {
		t.Error("modal_button should open the framework's modal")
	}
	// The close hook a submit-mode FormPanel calls has to survive the
	// swap, or a successful save leaves the dialog sitting open looking
	// like it did nothing.
	if !strings.Contains(body, "childCtx.__closeModal") {
		t.Error("the inner component lost its close hook")
	}
	// And the two things the old one carried deliberately: the caller's
	// width, and the subtitle. Passed for the button or a menu item alike
	// (c); TestAModalButtonMenuOpensTheDialogChosen drives both.
	for _, want := range []string{"o.width", "o.subtitle", "width: c.width", "subtitle: c.subtitle"} {
		if !strings.Contains(body, want) {
			t.Errorf("modal_button dropped %s in the swap", want)
		}
	}
}

// No native dialogs in the runtime. In the desktop app's web view a native
// confirm() returns false without asking and alert() shows nothing, so a
// button behind one silently does nothing there; everywhere else it is the
// browser's grey box in the middle of a themed page. uiConfirm / uiAlert /
// uiPrompt are the toolkit's own.
func TestRuntimeUsesNoNativeDialogs(t *testing.T) {
	call := regexp.MustCompile(`(^|[^.\w])(confirm|alert|prompt)\(`)
	for _, line := range strings.Split(runtimeJS, "\n") {
		code := line
		if i := strings.Index(code, "//"); i >= 0 {
			code = code[:i]
		}
		if call.MatchString(code) {
			t.Errorf("native dialog in the runtime (use window.uiConfirm / uiAlert / uiPrompt): %s", strings.TrimSpace(line))
		}
	}
}

// Pages ask and notify through the toolkit. No page asks with the browser's
// confirm(), and none falls back to it; none calls the runtime's private
// showToast, which throws outside it. The desktop app's shim has answered a
// confirm() with yes without asking ("Rebuild and restart the server?" ran
// on the click), so a question that matters goes through window.uiConfirm,
// and where that is missing the answer is no. Pages outside the runtime are
// listed with why.
func TestPagesAskAndNotifyThroughTheToolkit(t *testing.T) {
	root := filepath.Join("..", "..")
	noRuntime := map[string]bool{
		"core/dashboard_page.go":       true, // the dashboard does not load the runtime
		"core/editor/static/import.js": true, // the editor's own import helpers, outside the runtime
	}
	// The browser's confirm, a fallback to it, or a fallback that answers yes;
	// the last two forms are a ternary's ":" line, which no Go line starts
	// with, so they are read in Go sources too.
	native := regexp.MustCompile(`window\.confirm\(|uiConfirm\s*\|\|\s*window\.confirm|uiConfirm\s*\?[^:]*:\s*Promise\.resolve\((true|confirm|window\.confirm)|^:\s*(confirm\(|Promise\.resolve\((true|confirm)\b)`)
	bare := regexp.MustCompile(`(^|[^.\w])confirm\(`)
	toast := regexp.MustCompile(`(^|[^.\w])showToast\(`)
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
		if ext != ".go" && ext != ".js" && ext != ".html" || strings.HasSuffix(path, "_test.go") || d.Name() == "custom.go" {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if noRuntime[rel] {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for n, line := range strings.Split(string(b), "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "//") {
				continue
			}
			// A bare confirm( is a Go method name in .go files; only page
			// sources are read for it.
			if native.MatchString(code) || (ext != ".go" && bare.MatchString(code)) {
				t.Errorf("%s:%d asks with the browser's confirm (use window.uiConfirm; with none, the answer is no): %s", rel, n+1, code)
			}
			// showToast lives inside the runtime's closure: anywhere else a
			// bare call throws, and the notice never shows.
			if toast.MatchString(code) && !strings.HasPrefix(rel, "core/ui/assets/runtime/") {
				t.Errorf("%s:%d calls the runtime's private showToast (use window.uiToast): %s", rel, n+1, code)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The shared modal behaves like a dialog for a keyboard and a screen reader:
// it says it is one, focus moves in when it opens, Tab stays inside the top
// one, and closing hands focus back to whatever opened it.
func TestModalKeepsKeyboardFocus(t *testing.T) {
	src := readRuntimeFile(t, "00_prelude.js")
	i := strings.Index(src, "window.uiOpenModal = function(opts) {")
	j := strings.Index(src, "window.uiOpenSimpleModal = function(opts) {")
	if i < 0 || j < 0 {
		t.Fatal("could not bound uiOpenModal")
	}
	fn := src[i:j]
	for _, want := range []string{
		"dlg.setAttribute('role', 'dialog');",
		"dlg.setAttribute('aria-modal', 'true');",
		"dlg.setAttribute('aria-labelledby', h.id);",
		"var opener = document.activeElement;",
		"opener.focus({preventScroll: true})",
		"if (ev.key === 'Tab') {",
		"window.matchMedia('(pointer: coarse)')",
	} {
		if !strings.Contains(fn, want) {
			t.Errorf("uiOpenModal lost %q", want)
		}
	}
	// Tab is handled only for the TOP dialog, the same check Escape uses.
	tab := strings.Index(fn, "if (ev.key === 'Tab') {")
	top := strings.Index(fn, "if ((Number(others[i].style.zIndex) || 0) > mine) return;")
	if top < 0 || tab < top {
		t.Error("the Tab trap must sit behind the topmost-dialog check")
	}
}

// Every question a page asks goes through the shared modal, so it carries
// the app's chrome on both clients. A list the person had to type a name back
// from was the last browser prompt on a shipped page; uiChoose is its
// replacement, and the shipped pages use it.
func TestAChoiceIsAskedThroughTheSharedModal(t *testing.T) {
	prelude := readRuntimeFile(t, "00_prelude.js")
	for _, want := range []string{"window.uiChoose = function(msg, options)", "ui-choose-opt", "resolve(null)"} {
		if !strings.Contains(prelude, want) {
			t.Errorf("uiChoose is missing %q", want)
		}
	}
	css := readRuntimeCSSForTest(t)
	if !strings.Contains(css, ".ui-choose-opt") {
		t.Error("the chooser has no styling")
	}
}
