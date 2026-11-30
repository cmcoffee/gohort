package orchestrate

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/sourcecheck"
)

// Off unless the agent turns it on.
func TestTheSourceCheckIsTheAgentsChoice(t *testing.T) {
	app := &OrchestrateApp{}
	app.LLM = &FakeLLM{}
	if app.turnSourceJudge(context.Background(), AgentRecord{}) != nil {
		t.Error("an agent that has not turned it on got a source check")
	}
	if app.turnSourceJudge(context.Background(), AgentRecord{SourceCheck: true}) == nil {
		t.Error("an agent that turned it on got none")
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
