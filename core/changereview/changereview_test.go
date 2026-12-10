package changereview

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// A change goes ahead without an administrator only where that is switched
// on, the check found it low-risk, and the reviewer read it and found it fine.
func TestKeepsNeedsAllThree(t *testing.T) {
	for _, tc := range []struct {
		auto, low bool
		answer    string
		want      bool
	}{
		{true, true, Fine, true},
		{false, true, Fine, false},
		{true, false, Fine, false},
		{true, true, Look, false},
		{true, true, "", false},
	} {
		if got := (Review{Low: tc.low, Answer: tc.answer}).Keeps(tc.auto); got != tc.want {
			t.Errorf("auto %v, low %v, answer %q: keeps %v", tc.auto, tc.low, tc.answer, got)
		}
	}
}

// A fact that widens makes the change not low-risk; lines past the limit do
// too.
func TestCheckFacts(t *testing.T) {
	var c Check
	c.Add(false, "changes its %s", "description")
	c.Lines(3, 40, "script")
	if !c.Low() || len(c.Facts) != 2 || c.Facts[1] != "changes 3 lines of script" {
		t.Errorf("a wording change and a few lines: %v %q", c.Low(), c.Facts)
	}
	c.Lines(41, 40, "script")
	if c.Low() {
		t.Error("lines past the limit left it low-risk")
	}
	var d Check
	d.Add(true, "now names the credential %s", "x")
	if d.Low() {
		t.Error("a widening fact left it low-risk")
	}
}

// The reviewer is asked only when there is something to read, and only its
// two answers count as one.
func TestAskReadsOnlyItsAnswers(t *testing.T) {
	c := Check{Facts: []string{"changes 2 lines of script"}}
	var asked string
	judge := func(answer string, err error) Judge {
		return func(_ context.Context, state string) (Judgement, error) {
			asked = state
			return Judgement{Answer: answer, Notes: map[string]string{"calls": "none"}, Reason: "the same"}, err
		}
	}
	if a, n := c.Ask(context.Background(), judge(Fine, nil), "- a\n+ b", 100, "elsewhere"); a != Fine || !strings.Contains(n, "calls: none") || !strings.Contains(asked, "changes 2 lines") || !strings.Contains(asked, "+ b") {
		t.Errorf("fine: %q %q, asked %q", a, n, asked)
	}
	for name, tc := range map[string]struct {
		judge Judge
		diff  string
		note  string
	}{
		"no reviewer":  {nil, "+ b", "No model"},
		"nothing read": {judge(Fine, nil), "", "Nothing changed"},
		"too large":    {judge(Fine, nil), strings.Repeat("+ b\n", 50), "too large to review here: elsewhere"},
		"an error":     {judge(Fine, errors.New("down")), "+ b", "did not run: down"},
		"no answer":    {judge("maybe", nil), "+ b", "gave no answer"},
	} {
		if a, n := c.Ask(context.Background(), tc.judge, tc.diff, 100, "elsewhere"); a != "" || !strings.Contains(n, tc.note) {
			t.Errorf("%s: %q %q", name, a, n)
		}
	}
}

// The line diff lists what only one side has.
func TestLineDiff(t *testing.T) {
	d, n := LineDiff("a\nb\nc", "a\nx\nc")
	if d != "- b\n+ x" || n != 2 {
		t.Errorf("%q %d", d, n)
	}
	if _, n := LineDiff("", "a\nb"); n != 2 {
		t.Errorf("from nothing: %d", n)
	}
}

// Text says how risky, what was found, and what the reviewer said.
func TestText(t *testing.T) {
	got := Review{Low: true, Facts: []string{"changes its description"}, Answer: Fine, Notes: "the same"}.Text("what the tool does")
	if got != "Low-risk: nothing in it widens what the tool does. It changes its description. Review: fine. the same" {
		t.Errorf("%q", got)
	}
	if got := (Review{}).Text("x"); !strings.HasPrefix(got, "Needs a look") || !strings.HasSuffix(got, "Review: none.") {
		t.Errorf("%q", got)
	}
}
