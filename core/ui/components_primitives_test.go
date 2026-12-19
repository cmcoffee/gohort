package ui

import (
	"encoding/json"
	"strings"
	"testing"
)

// Beside puts more for the same item next to an action row's button: it
// travels with the list only when given, and the runtime mounts each piece
// into the row with the row's item as its record.
func TestAnActionListCarriesWhatGoesBesideItsButton(t *testing.T) {
	plain, _ := json.Marshal(ActionList{Source: "s", PostTo: "s"})
	if strings.Contains(string(plain), `"beside"`) {
		t.Errorf("a list with nothing beside its button says it has: %s", plain)
	}
	blob, _ := json.Marshal(ActionList{Source: "s", PostTo: "s", ButtonText: "Run now",
		Beside: []Component{ModalButton{Label: "History", Body: Table{Source: "s/history"}}}})
	out := string(blob)
	for _, want := range []string{`"type":"action_list"`, `"button_text":"Run now"`,
		`"beside":[{"type":"modal_button","label":"History"`, `"source":"s/history"`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in %s", want, out)
		}
	}
	src := readRuntimeFile(t, "10_basics.js")
	if !strings.Contains(src, "cfg.beside.forEach(function(c) { mountComponent(c, beside, item); });") ||
		!strings.Contains(src, "row.appendChild(beside);") {
		t.Error("the runtime does not mount what goes beside the button into the row")
	}
}
