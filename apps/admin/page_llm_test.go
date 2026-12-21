package admin

import (
	"os"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// The thinking switch on a model reads positively: on lets the model think.
// It stores disable_thinking, so it is inverted, on the worker's and the
// lead's form (the Judge model never thinks, so has none), and the old
// "force think=false" wording is gone.
func TestTheThinkingSwitchReadsPositively(t *testing.T) {
	src, err := os.ReadFile("page_llm.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	if n := strings.Count(s, `{Field: "disable_thinking", Label: "Let the model think", Type: "toggle", Invert: true,`); n != 2 {
		t.Errorf("the thinking switch reads positively on %d of the 2 forms", n)
	}
	if strings.Contains(s, "force think=false") {
		t.Error("the old wording is back")
	}
}

// Re-check sits on each model's own card, one row for that tier's model,
// where somebody looking at the model finds it: under what was learned, far
// down the page, it went unseen. Its group is one the maintenance list lays
// out, and each card's row asks for its own pass by key.
func TestTheModelsPageOffersReCheckForEachTier(t *testing.T) {
	l := recheckRow("models.remap.lead")
	if !strings.Contains(l.Source, "group=Models") || !strings.Contains(l.Source, "key=models.remap.lead") ||
		l.ButtonText != "Re-check" || l.ProgressSource == "" || l.CancelTo == "" {
		t.Errorf("the Re-check row is %+v", l)
	}
	if !maintenanceGroupKnown("Models") {
		t.Error("the Models group is not laid out, so its tasks show under Housekeeping")
	}
	src, err := os.ReadFile("page_llm.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"worker", "lead", "offload"} {
		if strings.Count(string(src), `recheckRow("models.remap.`+key+`")`) != 1 {
			t.Errorf("the %s card has no Re-check row", key)
		}
	}
	var tiers []string
	for _, f := range ListMaintenanceFuncs() {
		if f.Group == "Models" {
			tiers = append(tiers, f.Label)
		}
	}
	if strings.Join(tiers, ", ") != "Re-check the Worker model, Re-check the Lead model, Re-check the Offload model" {
		t.Errorf("Models tasks: %v", tiers)
	}
}

// A tier's thinking settings sit in two collapsed Advanced groups, on the
// worker's and the lead's form alike: how much it thinks (the thinking switch,
// budget and effort), then how its thinking is switched off, which gohort
// learns from the model. Both are set once and out of the way after.
func TestTheNoThinkSwitchesAreUnderAdvanced(t *testing.T) {
	fields := noThinkFields("show", "budget")
	if len(fields) != 6 || fields[0].Type != "header" || !fields[0].Collapsed || fields[0].ShowWhen != "show" {
		t.Fatalf("the Advanced header: %+v", fields[0])
	}
	for _, f := range fields[1:] {
		if !strings.HasPrefix(f.Field, "no_think_") || f.Type == "header" || f.ShowWhen == "" {
			t.Errorf("under Advanced: %+v", f)
		}
	}
	src, err := os.ReadFile("page_llm.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	if strings.Count(s, `"no_think_use_kwarg"`) != 1 || strings.Count(s, "}, noThinkFields(") != 2 {
		t.Error("a form lays out the no-think switches outside the Advanced group")
	}
	if h := thinkingHeader(); h.Type != "header" || !h.Collapsed || !strings.HasPrefix(h.Label, "Advanced: ") {
		t.Errorf("how much a tier thinks is not under Advanced: %+v", h)
	}
	if strings.Count(s, "thinkingHeader(),") != 2 || strings.Contains(s, `Label: "Thinking"}`) {
		t.Error("a form shows how much it thinks outside the Advanced group")
	}
	for _, kept := range []string{`"disable_thinking"`, `"thinking_budget"`, "effortDefaultField(), effortMaxField(),", "leadOnly(effortMaxField()),"} {
		if i, j := strings.LastIndex(s, kept), strings.LastIndex(s, "}, noThinkFields("); i < 0 || i > j {
			t.Errorf("%s is not above the Advanced group", kept)
		}
	}
}
