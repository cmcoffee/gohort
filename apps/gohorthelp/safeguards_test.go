package gohorthelp

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/sitehelp"
)

// gohort_help answers how a safeguard works from what the code registers:
// each safeguard as one place, and each check a model makes that no
// safeguard covers by its own line, never twice.
func TestASafeguardIsFoundByTheQuestionAPersonAsks(t *testing.T) {
	RegisterJudgeCall(JudgeCall{Key: "test.uncovered_check", Label: "Test lantern check", Help: "Whether the lantern is lit."})
	var sg, uncovered, covered int
	for _, e := range safeguardEntries() {
		switch {
		case e.Group == safeguardsGroup && e.Title == "Check of actions after a flagged result":
			sg++
			if !strings.Contains(e.Steps, "Decided by: code, then a model.") || !strings.Contains(e.Steps, "What you can do:") || e.AdminOnly {
				t.Errorf("the action check's entry: %+v", e)
			}
		case e.Group == checksGroup && e.Title == "Test lantern check":
			uncovered++
		case e.Group == checksGroup && e.Title == "Action after a flagged result":
			covered++
		}
	}
	if sg != 1 || uncovered != 1 || covered != 0 {
		t.Errorf("safeguard %d, uncovered check %d, check a safeguard covers %d: want 1, 1, 0", sg, uncovered, covered)
	}
	hits := sitehelp.Search(context.Background(), "why was my send blocked after content was flagged", 5)
	found := false
	for _, h := range hits {
		found = found || h.Title == "Check of actions after a flagged result"
	}
	if !found {
		t.Errorf("the question does not find the action check: %+v", hits)
	}
}
