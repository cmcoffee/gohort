package gohorthelp

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/replyguard"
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

// Each check on a reply is its own entry, by what it catches, so a question
// about one correction finds the check that made it; a check with nothing to
// say is left out.
func TestEachReplyCheckIsFoundByWhatItCatches(t *testing.T) {
	replyguard.Register(replyguard.Guard{ID: "test-silent", Name: "Test silent check"})
	var midSentence, silent int
	for _, e := range safeguardEntries() {
		if e.Group != replyGroup {
			continue
		}
		switch e.Title {
		case "Stops mid-sentence":
			midSentence++
			if !strings.Contains(e.Purpose, "joining word") || !strings.Contains(e.Steps, "Correction Checks") {
				t.Errorf("the mid-sentence entry: %+v", e)
			}
		case "Test silent check":
			silent++
		}
	}
	if midSentence != 1 || silent != 0 {
		t.Errorf("mid-sentence %d, silent %d: want 1, 0", midSentence, silent)
	}
	hits := sitehelp.Search(context.Background(), "why did my reply get corrected for stopping mid-sentence", 5)
	found := false
	for _, h := range hits {
		found = found || h.Title == "Stops mid-sentence"
	}
	if !found {
		t.Errorf("the question does not find the mid-sentence check: %+v", hits)
	}
}
