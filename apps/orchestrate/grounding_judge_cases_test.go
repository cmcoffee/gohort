package orchestrate

import (
	"testing"

)

// The grounding judge's cases go through the judge itself.
func TestTheGroundingCasesRunThroughTheJudge(t *testing.T) {
	caseAnswers(t, groundingJudgeRoute, []string{"asserted", "clean"},
		caseReply{"stated-as-fact", "asserted", []string{`{"verdict":"ASSERTED","claim":"The office move is set for March 3","basis":"Alex said the office move is set for March 3."}`}},
		caseReply{"attributed", "clean", []string{`{"verdict":"CLEAN","claim":"","basis":""}`}})
}

// The source check's cases go through the check itself.
func TestTheSourceCasesRunThroughTheCheck(t *testing.T) {
	caseAnswers(t, sourceJudgeRoute, []string{"contradicted", "unsupported", "clean"},
		caseReply{"order-reversed", "contradicted", []string{`{"findings":[{"kind":"CONTRADICTED","claim":"which predates the founder stepping down","source":"the company's interim CEO said","why":"an interim CEO on Nov 18 means he had already stepped down"}]}`}},
		caseReply{"invented-day", "unsupported", []string{`{"findings":[{"kind":"UNSUPPORTED","claim":"He sits for the closed House interviews on Tuesday.","source":"","why":"the source says next week, no day"}]}`}},
		caseReply{"paraphrased", "clean", []string{`{"findings":[]}`}})
}
