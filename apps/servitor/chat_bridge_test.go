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

// A card's plain reading reaches the page as a note on that same card: the
// id a page knows the card by, built as the card's own is.
func TestAPlainReadingFindsItsCard(t *testing.T) {
	card := chatEventFor("note-sess", probeEvent{Kind: "confirm", Text: "uptime", Reason: "asks", Card: "k1"})
	note := chatEventFor("note-sess", probeEvent{Kind: "confirm_note", Text: "uptime", Card: "k1", Note: "In plain words: shows how long the system has run."})
	if note["kind"] != "confirm_note" || note["text"] != "In plain words: shows how long the system has run." {
		t.Fatalf("the note as the page gets it: %v", note)
	}
	if note["id"] != card["id"] {
		t.Errorf("the note should name its card: %v vs %v", note["id"], card["id"])
	}
}
