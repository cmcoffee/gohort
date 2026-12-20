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

// Re-map sits under what was learned, one row per tier, and its group is one
// the maintenance list lays out: an unknown group is folded into
// Housekeeping, and the Models page's list would come back empty.
func TestTheModelsPageOffersReMapForEachTier(t *testing.T) {
	l := remapList()
	if !strings.Contains(l.Source, "group=Models") || l.ButtonText != "Re-map" || l.ProgressSource == "" || l.CancelTo == "" {
		t.Errorf("the Re-map list is %+v", l)
	}
	if !maintenanceGroupKnown("Models") {
		t.Error("the Models group is not laid out, so its tasks show under Housekeeping")
	}
	var tiers []string
	for _, f := range ListMaintenanceFuncs() {
		if f.Group == "Models" {
			tiers = append(tiers, f.Label)
		}
	}
	if strings.Join(tiers, ", ") != "Re-map the Worker model, Re-map the Lead model, Re-map the Offload model" {
		t.Errorf("Models tasks: %v", tiers)
	}
}

// How a tier's thinking is switched off sits under a collapsed Advanced
// header, on the worker's and the lead's form alike: gohort learns it from the
// model, so it is out of the way. How much a tier thinks (the thinking switch,
// budget and effort) stays in view, above it.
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
	for _, kept := range []string{`"disable_thinking"`, `"thinking_budget"`, "effortDefaultField(), effortMaxField(),", "leadOnly(effortMaxField()),"} {
		if i, j := strings.LastIndex(s, kept), strings.LastIndex(s, "}, noThinkFields("); i < 0 || i > j {
			t.Errorf("%s is not above the Advanced group", kept)
		}
	}
}
