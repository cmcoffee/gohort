package servitor

import "testing"

// A command waiting for approval goes to the card with the command alone,
// for its Code Review, beside the detail the person reads.
func TestAnApprovalCardCarriesItsCommandForCodeReview(t *testing.T) {
	ev := translateProbeEvent(probeEvent{Kind: "confirm", Text: "rm -rf /var/cache/app/*", Reason: "deletes files", Card: "abc"})
	if ev["code"] != "rm -rf /var/cache/app/*" {
		t.Errorf("the card's code: %v", ev["code"])
	}
	if lang, _ := ev["code_lang"].(string); lang == "" {
		t.Error("the card does not say what the code is")
	}
}
