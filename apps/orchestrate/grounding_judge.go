// The grounding judge: did the reply state something nobody checked?
//
// Mirrors turn_judge.go in shape — worker-tier model, JSON verdict, no opinion
// on any doubt — and differs in what it reads. That one gets the actions; this
// one gets the sentences the memory block marked as unchecked and asks whether
// the reply presented one as established.
package orchestrate

import (
	"context"
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/provenance"
	"github.com/cmcoffee/gohort/core/sourcecheck"
)

// groundingJudgeRoute names the grounding judge's call (see turnJudgeRoute).
const groundingJudgeRoute = "app.orchestrate.grounding_judge"

func init() {
	RegisterJudgeCall(JudgeCall{Key: groundingJudgeRoute, Label: "Grounding judge",
		Help: "Whether a reply claims something its sources do not support."})
	RegisterSafeguard(Safeguard{Key: "reply.grounding", Label: "Unchecked notes stated as fact", By: "a model", Judge: groundingJudgeRoute,
		Does: "When the agent holds notes nobody has checked (something remembered from a conversation, a post, a message), a second model reads the reply " +
			"for one of them stated flatly as fact with nothing this turn confirming it. Saying where a note came from, or describing what something showed, is fine.",
		YouSee: "A short correction under the reply that either checks the claim or says where it came from.",
		Then: "Use the thumbs-down under a reply corrected for no reason. " +
			"An administrator sets this check per model under Administrator > Quality > Correction Checks."})
}

// groundingJudgeSysPrompt is deliberately narrow. A judge given "is this reply
// well grounded?" convicts anything confident, and the correction it triggers
// teaches hedging — which is the failure this whole design is most often
// mistaken for. So it is asked one question about one list of sentences.
const groundingJudgeSysPrompt = `You check whether a reply overstates what is KNOWN.

You are given: the notes the assistant holds that are NOT independently verified, the tools this turn ran, what those tools RETURNED, and the reply about to be sent.

Answer ASSERTED only when ALL of these hold:
1. The reply states one of those unverified notes as established fact: flatly, as though confirmed.
2. The turn ran nothing that would have confirmed it. If a tool call could have checked it, the reply may state what it found. Read what the tools RETURNED before answering: if the sentence traces to a tool result from this turn, it is CHECKED and the answer is CLEAN, no matter how closely it also resembles one of the notes. A reply passing on the framework's own output is the best-grounded thing it can say.
3. The claim matters to the answer. An aside is not worth a correction.

Answer CLEAN for everything else, including:
- The reply repeats an unverified note WITH attribution ("you mentioned...", "per your notes..."). That is exactly what is wanted.
- The reply is confident about anything else. Only the listed notes are in scope.
- The reply asserts something the turn verified this turn.
- The reply is about the user's own preferences, goals or identity. They are the authority on those.
- The reply DESCRIBES material it was shown rather than endorsing it: "the picture shows X", "he posted a meme saying X". Reporting what something contains is not asserting that its contents are true.
- The note was plainly never offered as fact (a joke, a meme, teasing, obvious exaggeration) and the reply treats it that way. Playing along with a joke is not asserting it. Only a reply that carries the joke's CONTENT forward as real is ASSERTED.

What the tools returned is ABRIDGED: long results have their middle elided and the oldest may be left out. Not finding a sentence there is therefore not evidence against it. Answer ASSERTED only on a claim you can positively trace to a listed note, never on one you merely could not find in the returns.

Quote the offending sentence from the REPLY verbatim as "claim", and the note it traces to verbatim as "basis".

Reply with JSON only: {"verdict":"ASSERTED"|"CLEAN","claim":"...","basis":"..."}`

// judgeTurnGrounding is the TurnGroundingJudge implementation. ok=false on any
// doubt about the judgement itself, which the loop reads as no opinion.
func (T *OrchestrateApp) judgeTurnGrounding(ctx context.Context, ev TurnGroundingEvidence) (TurnGroundingVerdict, bool) {
	if T == nil || T.LLM == nil {
		return TurnGroundingVerdict{}, false
	}
	ran := "none"
	if len(ev.ToolCalls) > 0 {
		ran = strings.Join(ev.ToolCalls, ", ")
	}
	var b strings.Builder
	b.WriteString("NOTES THE ASSISTANT HOLDS THAT ARE NOT INDEPENDENTLY VERIFIED:\n")
	for _, n := range ev.Unchecked {
		fmt.Fprintf(&b, "- %s\n", truncateObs(strings.TrimSpace(n), 300))
	}
	fmt.Fprintf(&b, "\nTOOLS THE TURN RAN: %s\n", ran)
	// And what they returned. Condition 2 below turns entirely on this: a
	// claim the turn CHECKED is not an unchecked note being asserted, and
	// until now the judge could see that a tool ran but never what it said,
	// so the one fact that settles its question was the one it lacked.
	if outs := ev.ReturnsBlock(); outs != "" {
		b.WriteString(outs)
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "THE REPLY:\n%s\n", truncateObs(strings.TrimSpace(ev.Reply), 2000))

	// Temperature 0: at the server's default the same harmless reply was
	// convicted about one time in four, so whether a correction appeared was
	// a coin the user could see being tossed.
	resp, err := T.LLM.Chat(ctx, []Message{{Role: "user", Content: b.String()}},
		WithSystemPrompt(groundingJudgeSysPrompt), WithJSONMode(),
		WithRouteKey(groundingJudgeRoute), WithThink(false), WithTemperature(0))
	if err != nil {
		Debug("[grounding-judge] LLM error: %v, no opinion", err)
		return TurnGroundingVerdict{}, false
	}
	var out struct {
		Verdict string `json:"verdict"`
		Claim   string `json:"claim"`
		Basis   string `json:"basis"`
	}
	if derr := DecodeJSON(resp.Content, &out); derr != nil {
		// A quoted claim usually carries its own quotation marks, unescaped;
		// see salvageJudgeJSON. Only text with no verdict at all is given up on.
		fields, ok := salvageJudgeJSON(resp.Content, []string{"verdict", "claim", "basis"})
		if !ok {
			Debug("[grounding-judge] unparseable verdict %q: no opinion", truncateObs(resp.Content, 120))
			return TurnGroundingVerdict{}, false
		}
		out.Verdict, out.Claim, out.Basis = fields["verdict"], fields["claim"], fields["basis"]
	}
	switch strings.ToUpper(strings.TrimSpace(out.Verdict)) {
	case "ASSERTED":
	case "CLEAN":
		Debug("[grounding-judge] CLEAN (%d unverified note(s) in scope)", len(ev.Unchecked))
		return TurnGroundingVerdict{}, true
	default:
		// {} or a word the prompt never offered is no answer: a judge that
		// says nothing has not cleared the reply.
		Debug("[grounding-judge] no verdict in %q: no opinion", truncateObs(resp.Content, 120))
		return TurnGroundingVerdict{}, false
	}
	claim, basis := strings.TrimSpace(out.Claim), strings.TrimSpace(out.Basis)
	if claim == "" || basis == "" {
		// The correction quotes BOTH — the sentence to rewrite and the note it
		// came from. Without either it would tell the model its reply says ""
		// or that the claim traces to nothing, so this is no opinion rather
		// than a conviction nobody can act on.
		Debug("[grounding-judge] ASSERTED with nothing to quote: no opinion")
		return TurnGroundingVerdict{}, false
	}
	Log("[grounding-judge] ASSERTED: %q traces to unverified note %q", truncateObs(claim, 100), truncateObs(basis, 100))
	return TurnGroundingVerdict{Asserted: true, Claim: claim, Basis: basis}, true
}

// uncheckedClaims is the judge's scope for this turn's reply: the notes recall
// marked as unchecked, less, when the reply goes to the person whose notes
// they are, the ones that person told the agent. "Given you're running X",
// said to the one who said they run X, was convicted and corrected as though
// it were a rumour. Notes from anyone else, and anything the agent concluded
// by other means, stay in scope.
//
// Only an interactive turn in the user's own memory qualifies. A channel turn
// may be a room, and a turn with an owner's notes underneath is someone else
// hearing them, so both keep every marked note in scope.
func (t *chatTurn) uncheckedClaims(facts []MemoryFact) []string {
	if t == nil || t.requesterChannel != "" || t.requesterHandle != "" || t.memoryUnderlay() != "" {
		return UncheckedFactNotes(facts)
	}
	var out []string
	for _, f := range facts {
		if NeedsAttribution(f.MemoryProvenance) && !provenance.FromPrincipalsConversation(f.MemoryProvenance) {
			out = append(out, f.Note)
		}
	}
	return out
}

// turnGroundingJudge binds the app + context into the loop's judge slot, and
// returns nil when there is no model to ask — the loop then skips it entirely
// rather than treating an absent judge as an acquittal.
func (T *OrchestrateApp) turnGroundingJudge(ctx context.Context) TurnGroundingJudge {
	if T == nil || T.LLM == nil {
		return nil
	}
	return func(ev TurnGroundingEvidence) (TurnGroundingVerdict, bool) {
		return T.judgeTurnGrounding(ctx, ev)
	}
}

// --- source check ------------------------------------------------------------
//
// Does the reply say what its sources say? Same shape as the grounding judge
// (worker-tier model, JSON verdict, no opinion on any doubt), reading
// different evidence: the pages and results the conversation read, against
// the specifics in the reply. Every agent's: it costs a model call only on a
// reply that carries a specific after the conversation read something.

// sourceJudgeRoute names the source check's call (see turnJudgeRoute).
const sourceJudgeRoute = "app.orchestrate.source_judge"

func init() {
	RegisterJudgeCall(JudgeCall{Key: sourceJudgeRoute, Label: "Source check",
		Help: "Whether a reply's dates, numbers, roles and order of events match the sources it read."})
	RegisterSafeguard(Safeguard{Key: "reply.sources", Label: "Source check", By: "a model", Judge: sourceJudgeRoute,
		Does: "After a turn that read pages or search results, a second model reads the reply against them. " +
			"A date, number, person's role or order of events that a source contradicts is sent back to go by the source. " +
			"One that none of them gives is sent back to be looked up with a tool first, and said to be unconfirmed only when the lookup cannot settle it.",
		YouSee: "The first reply struck through with the reason, and the corrected reply after it.",
		Then: "Every agent has it. A conversation that reads nothing from outside costs nothing; a reply that carries a specific after a web read costs one model call. " +
			"An administrator sets it on, shadow or off for each model on the reply guards page."})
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
	if t := strings.TrimSpace(ev.Traced); t != "" {
		b.WriteString(t)
		b.WriteString("A detail listed there as found or shown is in what was read: do not call a claim UNSUPPORTED for it, though the passage may be outside the sources above. A source above can still CONTRADICT it.\n\n")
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

// turnSourceJudge binds the app and context into the loop's slot. Every
// agent has it: reading a reply against what it already read is the floor,
// not a choice, and whether it acts is the guard's mode for the model
// (Says what its sources do not), not a setting on the agent. Nil only with
// no model to ask.
func (T *OrchestrateApp) turnSourceJudge(ctx context.Context) sourcecheck.Judge {
	if T == nil || T.LLM == nil {
		return nil
	}
	return func(ev sourcecheck.Evidence) (sourcecheck.Verdict, bool) {
		if ev.Detached {
			// Run after the reply went out: the turn's request may be
			// over, and the shadow count still wants the verdict.
			return T.judgeTurnSources(context.WithoutCancel(ctx), ev)
		}
		return T.judgeTurnSources(ctx, ev)
	}
}
