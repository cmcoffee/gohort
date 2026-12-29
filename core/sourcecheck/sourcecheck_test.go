package sourcecheck

import (
	"strings"
	"testing"
)

func TestWhatIsWorthChecking(t *testing.T) {
	for _, c := range []struct {
		reply string
		want  bool
	}{
		{"Huang testifies on Thursday.", true},
		{"Shares fell 8% this week.", true},
		{"This predates his step-down.", true},
		{"The interim CEO confirmed it.", true},
		{"Happy to dig further if you like.", false},
		{"", false},
	} {
		if got := WorthChecking(c.reply); got != c.want {
			t.Errorf("WorthChecking(%q) = %v, want %v", c.reply, got, c.want)
		}
	}
}

// A finding a correction cannot act on is dropped: nothing to quote, a kind
// nobody knows, a contradiction with no passage. At most three are kept.
func TestOnlyUsableFindingsAreActedOn(t *testing.T) {
	v := Verdict{Findings: []Finding{
		{Kind: Contradicted, Claim: "a", Source: ""},
		{Kind: "maybe", Claim: "b"},
		{Kind: Unsupported, Claim: "  "},
		{Kind: Contradicted, Claim: " c ", Source: " s ", Why: " w "},
		{Kind: Unsupported, Claim: "d"},
		{Kind: Unsupported, Claim: "e"},
		{Kind: Unsupported, Claim: "f"},
	}}
	got := v.Usable()
	if len(got) != MaxFindings || got[0].Claim != "c" || got[0].Source != "s" || got[0].Why != "w" || got[2].Claim != "e" {
		t.Errorf("usable: %+v", got)
	}
	if len((Verdict{}).Usable()) != 0 {
		t.Error("an empty verdict has nothing to act on")
	}
}

// The strike says what was taken back and why; the correction quotes each
// claim, the passage against it, and asks for the reply again, not a note.
func TestTheCorrectionSaysWhatAndWhy(t *testing.T) {
	fs := []Finding{
		{Kind: Contradicted, Claim: "which predates Huang's step-down", Source: "its interim CEO said", Why: "he had already stepped down"},
		{Kind: Unsupported, Claim: "testifying Tuesday"},
	}
	strike := StrikeReason(fs)
	if !strings.Contains(strike, `"which predates Huang's step-down"`) || !strings.Contains(strike, "says otherwise") || !strings.Contains(strike, "1 more") {
		t.Errorf("strike reason: %q", strike)
	}
	c := Correction(fs)
	for _, want := range []string{`"which predates Huang's step-down"`, `"its interim CEO said"`, `"testifying Tuesday"`, "none of the sources read says this", "Send the reply again"} {
		if !strings.Contains(c, want) {
			t.Errorf("correction lacks %q:\n%s", want, c)
		}
	}
	if strings.ContainsAny(c, "\u2014\u2026") || strings.ContainsAny(strike, "\u2014\u2026") {
		t.Error("an em-dash or ellipsis character in text the model reads")
	}
}

// A claim no source gives is looked up before it is called unconfirmed: the
// correction asks for the lookup first, and settles for "not confirmed" only
// when there is no tool for it or the lookup cannot settle it (0.9.1348).
func TestACorrectionAsksForTheLookupFirst(t *testing.T) {
	c := Correction([]Finding{{Kind: Unsupported, Claim: "80% of the bill of materials"}})
	look, unconfirmed := strings.Index(c, "look it up first"), strings.Index(c, "not confirmed")
	if look < 0 || unconfirmed < 0 || look > unconfirmed || !strings.Contains(c, "Only if") {
		t.Errorf("the correction does not put the lookup before not confirmed:\n%s", c)
	}
}
