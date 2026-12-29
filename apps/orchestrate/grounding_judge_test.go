package orchestrate

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/sourcecheck"
)

// The judge asks for a verbatim quote and gets one — quotation marks included,
// unescaped. That was answered with "no opinion" on a verdict the model had
// actually delivered. The exact shape from a production log.
func TestGroundingJudgeSalvagesUnescapedQuotes(t *testing.T) {
	reply := "{\"verdict\":\"ASSERTED\",\"claim\":\"`perm_delete_expired_workspaces` processes folders \"in **descending order** (deepest folders first)\" so children go before parents.\",\"basis\":\"the cleanup walks \"deepest first\" per the notes\"}"
	app, _ := judgeWith(t, reply)
	ev := TurnGroundingEvidence{
		Unchecked: []string{"the cleanup walks \"deepest first\" per the notes"},
		Reply:     "`perm_delete_expired_workspaces` processes folders \"in **descending order** (deepest folders first)\" so children go before parents.",
	}
	v, ok := app.judgeTurnGrounding(context.Background(), ev)
	if !ok || !v.Asserted {
		t.Fatalf("a verdict with unescaped quotes must be recovered, got ok=%v v=%+v", ok, v)
	}
	if !strings.Contains(v.Claim, `"in **descending order** (deepest folders first)"`) {
		t.Errorf("the claim must survive with its own quotes, got %q", v.Claim)
	}
	if v.Basis != "the cleanup walks \"deepest first\" per the notes" {
		t.Errorf("basis = %q", v.Basis)
	}

	// CLEAN with a decorative unescaped quote is still an acquittal, reported
	// as one — the loop must know the judge ran.
	app, _ = judgeWith(t, `{"verdict":"CLEAN","claim":"","basis":"said "fine" only"}`)
	if v, ok := app.judgeTurnGrounding(context.Background(), ev); !ok || v.Asserted {
		t.Errorf("a recoverable CLEAN must stand as an acquittal, got ok=%v v=%+v", ok, v)
	}

	// Prose stays no opinion: salvage only rescues an object with a verdict.
	app, _ = judgeWith(t, "Looks CLEAN to me, nothing asserted")
	if _, ok := app.judgeTurnGrounding(context.Background(), ev); ok {
		t.Error("prose in place of JSON must not stand")
	}
}

func TestSalvageJudgeJSON(t *testing.T) {
	keys := []string{"verdict", "claim", "why", "machinery"}
	// Keys in a different order than asked, whitespace, a fenced block, and
	// an escaped quote next to an unescaped one.
	raw := "```json\n{ \"why\" : \"it said \"done\" and \\\"shipped\\\"\",\n  \"verdict\": \"UNKEPT\",\n \"claim\":\"I have \"finished\" the work\" }\n```"
	got, ok := salvageJudgeJSON(raw, keys)
	if !ok {
		t.Fatal("salvage failed")
	}
	want := map[string]string{
		"verdict": "UNKEPT",
		"claim":   `I have "finished" the work`,
		"why":     `it said "done" and "shipped"`,
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %q, want %q", k, got[k], w)
		}
	}
	if _, present := got["machinery"]; present {
		t.Error("a key the model did not write must be absent, not empty")
	}
	if _, ok := salvageJudgeJSON(`{"claim":"no verdict here"}`, keys); ok {
		t.Error("an object without a verdict must not salvage")
	}
	if _, ok := salvageJudgeJSON(`the verdict is UNKEPT`, keys); ok {
		t.Error("prose mentioning the word must not salvage")
	}
}

// Every agent's replies are read against what it read: the floor, not a
// setting (0.9.1348). Only an app with no model to ask has none.
func TestEveryAgentHasTheSourceCheck(t *testing.T) {
	app := &OrchestrateApp{}
	app.LLM = &FakeLLM{}
	if app.turnSourceJudge(context.Background()) == nil {
		t.Error("an agent got no source check")
	}
	if (&OrchestrateApp{}).turnSourceJudge(context.Background()) != nil {
		t.Error("an app with no model got a source check that cannot run")
	}
}

// The judge's JSON, read: known kinds kept, anything unreadable is no
// opinion rather than a clean bill.
func TestTheSourceVerdictIsRead(t *testing.T) {
	v, ok := parseSourceVerdict(`{"findings":[{"kind":"CONTRADICTED","claim":"predates his step-down","source":"interim CEO said","why":"order"},{"kind":"other","claim":"x"},{"kind":"unsupported","claim":"Tuesday"}]}`)
	if !ok || len(v.Usable()) != 2 || v.Usable()[0].Kind != sourcecheck.Contradicted || v.Usable()[1].Kind != sourcecheck.Unsupported {
		t.Errorf("verdict: %+v %v", v, ok)
	}
	if v, ok := parseSourceVerdict(`{"findings":[]}`); !ok || len(v.Usable()) != 0 {
		t.Error("an empty list is a clean verdict")
	}
	if _, ok := parseSourceVerdict("I think it is fine"); ok {
		t.Error("prose is no opinion, not a clean verdict")
	}
}

// What the judge is shown: every source with its label, a note when the
// sources were cut, and the reply.
func TestTheSourceJudgeIsShownItsSources(t *testing.T) {
	fake := &FakeLLM{Turns: []FakeTurn{{Content: `{"findings":[]}`}}}
	app := &OrchestrateApp{}
	app.LLM = fake
	_, ok := app.judgeTurnSources(context.Background(), sourcecheck.Evidence{
		Reply:    "He testifies Tuesday.",
		Sources:  []sourcecheck.Source{{Label: "fetch_url https://news.example/a", Text: "closed interviews next week"}},
		Abridged: true,
	})
	if !ok {
		t.Fatal("a clean verdict is an opinion")
	}
	prompt := fake.Prompt(0)
	for _, want := range []string{"[1] fetch_url https://news.example/a", "closed interviews next week", "ABRIDGED", "He testifies Tuesday."} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the judge was not shown %q:\n%s", want, prompt)
		}
	}
	if strings.ContainsAny(sourceJudgeSysPrompt, "\u2014\u2026") {
		t.Error("an em-dash or ellipsis character in the judge's prompt")
	}
}

// The source judge is shown the fact trace, with the rule that a detail it
// places is not UNSUPPORTED; with no trace it reads as before.
func TestTheSourceJudgeIsShownTheFactTrace(t *testing.T) {
	trace := "WHERE THE REPLY'S DETAILS CAME FROM, found by a text search of everything this conversation read, in full (not judged; a detail found here is in what was read):\n- \"Tuesday\": found in fetch_url https://news.example/b\n"
	for _, traced := range []string{trace, ""} {
		fake := &FakeLLM{Turns: []FakeTurn{{Content: `{"findings":[]}`}}}
		app := &OrchestrateApp{}
		app.LLM = fake
		if _, ok := app.judgeTurnSources(context.Background(), sourcecheck.Evidence{
			Reply:   "He testifies Tuesday.",
			Sources: []sourcecheck.Source{{Label: "fetch_url https://news.example/a", Text: "closed interviews next week"}},
			Traced:  traced,
		}); !ok {
			t.Fatal("a clean verdict is an opinion")
		}
		p := fake.Prompt(0)
		if has := strings.Contains(p, `"Tuesday": found in fetch_url`) && strings.Contains(p, "do not call a claim UNSUPPORTED for it"); has != (traced != "") {
			t.Errorf("traced %v: the judge was shown the trace = %v:\n%s", traced != "", has, p)
		}
		if traced != "" && strings.Index(p, "DETAILS CAME FROM") > strings.Index(p, "THE REPLY:") {
			t.Error("the trace comes after the reply")
		}
	}
}
