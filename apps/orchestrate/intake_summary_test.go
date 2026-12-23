package orchestrate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A sent intake shows in the chat as its answers alone, not the whole form
// again: on a phone the redrawn form ran several screens and pushed the
// reply out of view. Each answer sits under its field's label in the form's
// order, a picked option by its label; an unanswered field is left out; an
// answer whose field has left the form is kept under its name. Run in node:
// it is browser code.
func TestASentIntakeShowsAsItsAnswers(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	src := IntakeFormHead
	i := strings.Index(src, "function buildIntakeSummary(")
	if i < 0 {
		t.Fatal("no buildIntakeSummary")
	}
	fn := src[i:]
	fn = fn[:strings.Index(fn, "\n      }\n")+len("\n      }\n")]
	harness := `
function node(tag) {
  return {tag: tag, kids: [], className: '', textContent: '',
    appendChild: function(k) { this.kids.push(k); return k; }};
}
var document = {createElement: node};
` + fn + `
var fields = [
  {name: 'kind', label: 'What to build', type: 'button', options: [{value: 'app', label: 'An app'}, 'Change']},
  {name: 'skip', label: 'Left empty'},
  {name: 'tools', label: 'Tools', type: 'checklist', options: [{value: 'web', label: 'Web search'}, 'Files']},
  {name: 'notes', label: {label: 'Notes'}},
];
var grid = buildIntakeSummary(fields, {kind: 'app', tools: 'web, Files, Other thing', notes: 'Keep it short.', gone: 'Old answer', blank: '  '});
var got = grid.kids.map(function(r) { return r.kids[0].textContent + '=' + r.kids[1].textContent; }).join('|');
var want = 'What to build=An app|Tools=Web search, Files, Other thing|Notes=Keep it short.|gone=Old answer';
if (grid.className !== 'ui-orch-intake-result' || got !== want) { console.log('FAIL ' + grid.className + ' ' + got); process.exit(1); }
console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "summary.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("%v\n%s", err, out)
	}
	// The sent bubble and Edit's Cancel both draw the answers; only Edit
	// draws the form, stretched across the pane while it is open.
	for _, want := range []string{
		"body.appendChild(buildIntakeSummary(fields, valuesByName));\n        bubble.classList.remove('ui-agent-msg-streaming');",
		"body.appendChild(buildIntakeSummary(fields, values));\n              delete ctx.bubble.dataset.uiIntakeEditing;",
		"body.appendChild(built.root);\n            ctx.bubble.dataset.uiIntakeEditing = '1';",
		`.ui-agent-msg-user[data-ui-intake-editing="1"] {`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("the intake script lost %q", want)
		}
	}
	if strings.Contains(src, "buildIntakeFormDOM(fields, valuesByName, true)") || strings.Contains(src, `.ui-agent-msg-user[data-ui-intake="1"] {`) {
		t.Error("a sent intake is still drawn, or stretched, as the whole form")
	}
}
