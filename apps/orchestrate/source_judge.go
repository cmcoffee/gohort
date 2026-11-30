// The source check: does the reply say what its sources say?
//
// Same shape as grounding_judge.go (worker-tier model, JSON verdict, no
// opinion on any doubt), reading different evidence: the pages and results
// the conversation read, against the specifics in the reply. Off unless the
// agent turns it on (AgentRecord.SourceCheck): it costs a model call on every
// reply that carries a specific after the conversation read something.
package orchestrate

import (
	"context"
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/sourcecheck"
)

// sourceJudgeRoute names the source check's call (see turnJudgeRoute).
const sourceJudgeRoute = "app.orchestrate.source_judge"

func init() {
	RegisterJudgeCall(JudgeCall{Key: sourceJudgeRoute, Label: "Source check",
		Help: "Whether a reply's dates, numbers, roles and order of events match the sources it read."})
}

// sourceJudgeSysPrompt asks about specifics only. A judge asked whether a
// reply is "accurate" convicts paraphrase, framing and reasonable inference,
// and the correction that follows teaches hedging.
const sourceJudgeSysPrompt = `You check a reply against the sources the conversation read: search results, pages, documents. You are given those SOURCES and the REPLY about to be sent.

Look only at SPECIFIC facts the reply states: a date or day of the week, a number or amount, a person's role or status (who holds a post now, who stepped down, who is interim), and the order in which things happened (before, after, predates, then).

Report a finding when such a fact is:
- CONTRADICTED: a source says otherwise. Quote the source passage verbatim.
- UNSUPPORTED: the reply presents it as coming from what was read, it is specific enough that a source would have to state it (an exact day, date, figure or name), and no source states it or anything it follows from.

Do NOT report:
- What a source says, said in other words, rounded, or worked out from a source's figures.
- An inference the reply marks as one ("likely", "probably", "suggests"), or a fact it attributes ("reportedly", "according to").
- Opinion, analysis, framing, questions, offers to do more.
- General knowledge that needs no source.
- Anything the user said.
- A fact on which the sources disagree with each other, when the reply follows one of them.

The sources may be ABRIDGED: when the evidence says so, a fact you cannot find may be in the part left out, so report UNSUPPORTED only for a specific the visible sources clearly cover the topic of and do not give.

Return at most three findings, the most consequential first. Quote the reply's sentence verbatim as "claim", the contradicting passage verbatim as "source" (empty for UNSUPPORTED), and one line on what is wrong as "why".

Reply with JSON only: {"findings":[{"kind":"CONTRADICTED"|"UNSUPPORTED","claim":"...","source":"...","why":"..."}]}. No findings: {"findings":[]}.`

// judgeTurnSources is the sourcecheck.Judge implementation. ok=false on any
// doubt about the judgement itself, which the loop reads as no opinion.
func (T *OrchestrateApp) judgeTurnSources(ctx context.Context, ev sourcecheck.Evidence) (sourcecheck.Verdict, bool) {
	if T == nil || T.LLM == nil || len(ev.Sources) == 0 {
		return sourcecheck.Verdict{}, false
	}
	var b strings.Builder
	b.WriteString("SOURCES THE CONVERSATION READ, newest first")
	if ev.Abridged {
		b.WriteString(" (ABRIDGED: some were cut or left out for length)")
	}
	b.WriteString(":\n\n")
	for i, s := range ev.Sources {
		fmt.Fprintf(&b, "[%d] %s\n%s\n\n", i+1, s.Label, s.Text)
	}
	fmt.Fprintf(&b, "THE REPLY:\n%s\n", truncateObs(strings.TrimSpace(ev.Reply), 4000))

	// Temperature 0, as the grounding judge: a coin toss on whether a
	// correction appears is one the user can see being tossed.
	resp, err := T.LLM.Chat(ctx, []Message{{Role: "user", Content: b.String()}},
		WithSystemPrompt(sourceJudgeSysPrompt), WithJSONMode(),
		WithRouteKey(sourceJudgeRoute), WithThink(false), WithTemperature(0))
	if err != nil {
		Debug("[source-judge] LLM error: %v, no opinion", err)
		return sourcecheck.Verdict{}, false
	}
	return parseSourceVerdict(resp.Content)
}

// parseSourceVerdict reads the judge's JSON. Anything unreadable is no
// opinion, never a clean bill.
func parseSourceVerdict(raw string) (sourcecheck.Verdict, bool) {
	var out struct {
		Findings []struct {
			Kind   string `json:"kind"`
			Claim  string `json:"claim"`
			Source string `json:"source"`
			Why    string `json:"why"`
		} `json:"findings"`
	}
	if err := DecodeJSON(raw, &out); err != nil {
		Debug("[source-judge] unparseable verdict %q: no opinion", truncateObs(raw, 120))
		return sourcecheck.Verdict{}, false
	}
	var v sourcecheck.Verdict
	for _, f := range out.Findings {
		kind := ""
		switch strings.ToUpper(strings.TrimSpace(f.Kind)) {
		case "CONTRADICTED":
			kind = sourcecheck.Contradicted
		case "UNSUPPORTED":
			kind = sourcecheck.Unsupported
		default:
			continue
		}
		v.Findings = append(v.Findings, sourcecheck.Finding{Kind: kind, Claim: f.Claim, Source: f.Source, Why: f.Why})
	}
	if n := len(v.Usable()); n > 0 {
		Log("[source-judge] %d finding(s); first: %s %q", n, v.Usable()[0].Kind, truncateObs(v.Usable()[0].Claim, 100))
	} else {
		Debug("[source-judge] CLEAN")
	}
	return v, true
}

// turnSourceJudge binds the app and context into the loop's slot for an agent
// with its source check on, and is nil otherwise, which the loop reads as off.
func (T *OrchestrateApp) turnSourceJudge(ctx context.Context, agent AgentRecord) sourcecheck.Judge {
	if T == nil || T.LLM == nil || !agent.SourceCheck {
		return nil
	}
	return func(ev sourcecheck.Evidence) (sourcecheck.Verdict, bool) {
		return T.judgeTurnSources(ctx, ev)
	}
}
