package ui

// A dialog's own buttons sit in its footer beside Close.
//
// A dialog's Save (or Stop, or Apply) used to be appended to the end of its
// content, and Close was in the footer under it: two button rows, the one
// that saves scrolling with the fields and the one that leaves pinned below.
// The audit's working window had Cancel in its content and Close beneath; the
// compose chooser had Cancel and Send in its content and Close beneath, so two
// of its three buttons closed it. addAction puts a mount's button in the
// footer, after Close.
//
// Driven rather than read: the real uiOpenModal and uiOpenSimpleModal, run
// over a stub DOM, and what is asserted is where the buttons ended up.

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestADialogsButtonsShareItsFooter(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	prelude := readRuntimeFile(t, "00_prelude.js")
	from := strings.Index(prelude, "  window.uiOpenModal = function(opts) {")
	to := strings.Index(prelude, "  // window.uiOpenArtifactPane")
	if from < 0 || to < from {
		t.Fatal("could not find uiOpenModal and uiOpenSimpleModal in the prelude")
	}
	script := modalStubDOM + prelude[from:to] + `
function footerOf(dlg) { return dlg.children.filter(function(c) { return c.className === 'ui-modal-footer'; })[0]; }
function labels(bar) { return bar.children.map(function(b) { return b.textContent + (/primary/.test(b.className) ? '*' : ''); }).join(','); }

// A Save: after Close in the footer, and the main button, not in the content.
var save = null, body = null;
var m = window.uiOpenSimpleModal({title: 'Edit', mount: function(b, dlg) {
  body = b;
  save = document.createElement('button'); save.className = 'ui-row-btn primary'; save.textContent = 'Save';
  dlg.addAction(save);
}});
var bar = footerOf(m.dialog);
if (labels(bar) !== 'Close,Save*') throw new Error('the footer reads ' + labels(bar));
if (body.children.indexOf(save) >= 0) throw new Error('Save stayed in the content');

// A Stop while something runs: beside Close, which stays the way out, and
// gone from the row when it is removed.
var stop = null;
m = window.uiOpenSimpleModal({title: 'Audit', mount: function(b, dlg) {
  stop = document.createElement('button'); stop.className = 'ui-row-btn'; stop.textContent = 'Stop';
  dlg.addAction(stop);
}});
bar = footerOf(m.dialog);
if (labels(bar) !== 'Close*,Stop') throw new Error('the running footer reads ' + labels(bar));
stop.remove();
if (labels(bar) !== 'Close*') throw new Error('a removed Stop is still in the row: ' + labels(bar));

// A dialog with no footer of its own gets one for the button.
var api = window.uiOpenModal({title: 'Bare', actions: [], mount: function(b, a) {
  var go = document.createElement('button'); go.className = 'ui-row-btn primary'; go.textContent = 'Go';
  a.addAction(go);
}});
bar = footerOf(api.dialog);
if (!bar || labels(bar) !== 'Go*') throw new Error('a footerless dialog put its button ' + (bar ? labels(bar) : 'nowhere'));

// Content that was not handed api reaches the footer through the box: a
// card's own script inside a dialog a ModalButton opened.
api = window.uiOpenModal({title: 'Add', mount: function() {}});
var add = document.createElement('button'); add.className = 'ui-row-btn primary'; add.textContent = 'Add';
if (typeof api.dialog.addAction !== 'function') throw new Error('the dialog box has no addAction');
api.dialog.addAction(add);
bar = footerOf(api.dialog);
if (labels(bar) !== 'Close,Add*') throw new Error('a button added through the box reads ' + labels(bar));
console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "modal_footer.js")
	if err := os.WriteFile(tmp, []byte(script), 0644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("a dialog's buttons are not in its footer:\n%s", out)
	}
}

// modalStubDOM is enough of a DOM for uiOpenModal to build a dialog and for a
// test to read where its buttons went.
const modalStubDOM = `
function node(tag) {
  var n = {
    tagName: String(tag).toUpperCase(), type: '', textContent: '', className: '', style: {}, children: [], isConnected: true,
    appendChild: function(c) { if (c.parentNode) c.remove(); this.children.push(c); c.parentNode = this; return c; },
    removeChild: function(c) { c.remove(); return c; },
    remove: function() { var p = this.parentNode; if (p) { var i = p.children.indexOf(this); if (i >= 0) p.children.splice(i, 1); this.parentNode = null; } },
    setAttribute: function() {}, getAttribute: function() { return null; },
    addEventListener: function() {}, focus: function() {},
    querySelector: function() { return null; }, querySelectorAll: function() { return []; },
    contains: function() { return false; },
  };
  return n;
}
global.document = {
  createElement: node, body: node('body'), activeElement: null,
  addEventListener: function() {}, removeEventListener: function() {},
  querySelectorAll: function() { return []; },
};
global.window = {
  uiNextModalZ: function() { return 1000; }, uiReleaseModalZ: function() {},
  matchMedia: function() { return {matches: false}; },
};
`

// A form opened from a row's button saves from the footer too, beside Close,
// as one opened from a ModalButton does. The row's dialog left its Save at
// the end of the form, a level apart from Close, where a long form or a
// phone scrolled it out of sight.
func TestARowsFormSavesFromTheFooter(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	basics := readRuntimeFile(t, "10_basics.js")
	// The row's button, and a value that opens the same dialog (Col.Opens),
	// both go through openRowModal.
	row := strings.Index(basics, "} else if (act.type === 'modal') {")
	opener := strings.Index(basics, "    function openRowModal(act, rec) {")
	if row < 0 || !strings.Contains(basics[row:row+1500], "openRowModal(act, rec)") ||
		opener < 0 || !strings.Contains(basics[opener:opener+900], "openComponentDialog({") {
		t.Fatal("a row's dialog does not open the way a ModalButton's does")
	}
	prelude := readRuntimeFile(t, "00_prelude.js")
	from := strings.Index(prelude, "  window.uiOpenModal = function(opts) {")
	to := strings.Index(prelude, "  // window.uiOpenArtifactPane")
	at := strings.Index(basics, "  function openComponentDialog(o) {")
	end := strings.Index(basics, "  // ModalButton — a button that")
	if from < 0 || to < from || at < 0 || end < at {
		t.Fatal("could not find uiOpenModal and openComponentDialog")
	}
	// The stub's querySelector finds a dialog's footer, as the form does.
	dom := strings.Replace(modalStubDOM, "querySelector: function() { return null; },",
		"querySelector: function(q) { return this.children.filter(function(c) { return '.' + c.className === q; })[0] || null; },", 1)
	script := dom + prelude[from:to] + basics[at:end] + `
function footerOf(dlg) { return dlg.children.filter(function(c) { return c.className === 'ui-modal-footer'; })[0]; }
function labels(bar) { return bar.children.map(function(b) { return b.textContent + (/primary/.test(b.className) ? '*' : ''); }).join(','); }
var mounted = null;
// The form's own rule: its submit goes to the footer it is handed, else
// after its fields.
function mountComponent(c, parent, ctx) {
  if (c.type === 'stack') { (c.items || []).forEach(function(it) { mountComponent(it, parent, ctx); }); return; }
  mounted = {c: c, ctx: ctx, parent: parent};
  if (c.type !== 'form_panel' || !c.submit_label) return;
  var b = document.createElement('button'); b.textContent = c.submit_label;
  if (ctx.__modalFooter) { b.className = 'ui-row-btn primary'; ctx.__modalFooter.appendChild(b); }
  else { b.className = 'ui-form-submit'; parent.appendChild(b); }
}
var m = openComponentDialog({title: 'Edit', component: {type: 'form_panel', submit_label: 'Save'}, ctx: {name: 'h1'}});
if (labels(footerOf(m.dialog)) !== 'Close,Save*') throw new Error('a form saves from ' + labels(footerOf(m.dialog)));
if (mounted.ctx.name !== 'h1' || typeof mounted.ctx.__closeModal !== 'function') throw new Error('the row and the close hook should reach the form');
// A form that saves as it goes has nothing to put there: Close stays the way out.
m = openComponentDialog({title: 'Edit', component: {type: 'form_panel'}});
if (labels(footerOf(m.dialog)) !== 'Close*') throw new Error('an autosaving form reads ' + labels(footerOf(m.dialog)));
// A wizard is lent the footer too, for its Back, Next and submit.
m = openComponentDialog({title: 'New', component: {type: 'form_panel', submit_label: 'Create', steps: [{}]}});
if (!mounted.ctx.__modalFooter || labels(footerOf(m.dialog)) !== 'Close,Create*') throw new Error('a wizard was not lent the footer: ' + labels(footerOf(m.dialog)));
// A stack with one form among its pickers: that form saves from the footer
// and its save closes the dialog, as a lone form's does.
m = openComponentDialog({title: 'Edit', component: {type: 'stack', items: [{type: 'form_panel', submit_label: 'Save skill'}, {type: 'chip_picker'}]}});
if (labels(footerOf(m.dialog)) !== 'Close,Save skill*') throw new Error('a stacked form saves from ' + labels(footerOf(m.dialog)));
if (typeof mounted.ctx.__closeModal !== 'function') throw new Error('a stacked form lost the close hook');
// Two forms: each saves beside its own fields, and a save closes nothing,
// or the first would close the dialog on the other's changes.
m = openComponentDialog({title: 'Security', component: {type: 'stack', items: [{type: 'form_panel', submit_label: 'Save security'}, {type: 'acl_picker'}, {type: 'form_panel', submit_label: 'Save the calls'}]}});
if (labels(footerOf(m.dialog)) !== 'Close*') throw new Error('two forms put a submit in the footer: ' + labels(footerOf(m.dialog)));
if (mounted.ctx.__closeModal || mounted.ctx.__modalFooter) throw new Error('with two forms a save closes the dialog');
console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "row_form.js")
	if err := os.WriteFile(tmp, []byte(script), 0644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("a row's form does not save from the footer:\n%s", out)
	}
}

// No dialog turns its footer off to build its own. actions: [] removes the
// footer, and every dialog that used it then put its buttons in its content:
// a Save under one section, an Apply and its own Close at the end, Cancel in
// one row and Create it in another. A dialog's buttons go in the footer
// beside Close (addAction), the same in every app, so the switch that takes
// the footer away is not used outside the runtime.
func TestNoDialogTurnsItsFooterOff(t *testing.T) {
	off := regexp.MustCompile(`actions\s*:\s*\[\s*\]\s*[,}\n]`)
	root := filepath.Join("..", "..")
	var hits []string
	for _, top := range []string{"apps", "core", "private"} {
		dir, err := filepath.EvalSymlinks(filepath.Join(root, top))
		if err != nil {
			continue // private/ is not in every checkout
		}
		filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				switch d.Name() {
				case "testdata", "node_modules", ".git":
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if strings.HasSuffix(name, "_test.go") || name == "00_prelude.js" {
				return nil
			}
			switch filepath.Ext(name) {
			case ".go", ".js", ".html":
			default:
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			for _, loc := range off.FindAllIndex(b, -1) {
				line := 1 + strings.Count(string(b[:loc[0]]), "\n")
				rel, _ := filepath.Rel(dir, path)
				hits = append(hits, fmt.Sprintf("%s/%s:%d", top, rel, line))
			}
			return nil
		})
	}
	if len(hits) > 0 {
		t.Errorf("a dialog turns its footer off (actions: []); put its buttons in the footer with addAction instead:\n  %s", strings.Join(hits, "\n  "))
	}
}
