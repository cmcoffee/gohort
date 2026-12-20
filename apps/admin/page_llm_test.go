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
