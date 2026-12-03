package orchestrate

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A long thread is TRIMMED in storage: leading messages already folded into the
// summary and archived to recall are dropped so it cannot grow without bound.
// The export could only ever show what is stored — and it printed the session's
// original Created timestamp above a transcript that began hours later, with no
// mention of the gap. Read by a human, that is not a retention policy, it is a
// copy that failed. Reported as exactly that: "I don't think the full session
// is copying."
func TestExportSaysWhenTheThreadWasCompacted(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	agent := AgentRecord{ID: "ag", Name: "Builder"}
	sess := ChatSession{
		ID: "s1", Title: "long one",
		Created: time.Now().Add(-4 * time.Hour), LastAt: time.Now(),
		Messages: []ChatMessage{{Role: "user", Content: "the surviving tail"}},
	}
	saveCompactState(db, agent.ID, sess.ID, CompactState{
		Summary: "Earlier: built two agents and a pipeline.", SummarizedThrough: 40, FoldSeq: 2,
	})

	md := renderSessionMarkdownWithDiag(agent, sess, db, true)
	if !strings.Contains(md, "not reproduced verbatim") {
		t.Error("the export must say the earlier turns are missing, or it reads as a broken copy")
	}
	if !strings.Contains(md, "Earlier: built two agents and a pipeline.") {
		t.Error("carry the summary — it is what stands in for the span that was dropped")
	}
	if !strings.Contains(md, "2 times") {
		t.Errorf("say how much is behind the summary; got no fold count:\n%s", md)
	}
	if !strings.Contains(md, "the surviving tail") {
		t.Error("the verbatim tail still has to be there")
	}

	// JSON calls itself the lossless shape; a truncation it does not mention is
	// the one way it could lie.
	var payload map[string]any
	b, err := json.Marshal(buildExportPayload(agent, sess, db))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &payload); err != nil {
		t.Fatal(err)
	}
	sessOut, _ := payload["session"].(map[string]any)
	comp, ok := sessOut["compacted"].(map[string]any)
	if !ok {
		t.Fatalf("the JSON export must record that messages is a TAIL, got %v", sessOut)
	}
	if comp["summary"] == "" || comp["folds"] != float64(2) {
		t.Errorf("compaction block is incomplete: %v", comp)
	}
}

// A short session is untouched — no note, no block, nothing to explain. A
// disclaimer on every export is a disclaimer nobody reads.
func TestExportIsUnchangedForAnUncompactedSession(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	agent := AgentRecord{ID: "ag", Name: "Builder"}
	sess := ChatSession{ID: "s2", Title: "short", Messages: []ChatMessage{{Role: "user", Content: "hi"}}}

	if md := renderSessionMarkdownWithDiag(agent, sess, db, true); strings.Contains(md, "not reproduced verbatim") {
		t.Error("nothing was folded; the export must not imply anything is missing")
	}
	if got := buildExportPayload(agent, sess, db); got.Session.Compacted != nil {
		t.Errorf("no fold state means no compaction block, got %+v", got.Session.Compacted)
	}
	// And a caller with no store at all still renders.
	if md := renderSessionMarkdown(agent, sess, true); !strings.Contains(md, "hi") {
		t.Error("a nil store must not break the export")
	}
}

// An export is the one artifact that carries tool output off the owner-only pane.
// Runtime containment covers what the agent says and does, never what its tools
// RETURN — fine while only the owner can see it, not fine once the transcript is
// handed to somebody else.
func TestExportWithholdsToolResultsUnderGuardrails(t *testing.T) {
	sess := ChatSession{
		ID: "s1", Title: "T",
		Messages: []ChatMessage{
			{Role: "user", Content: "tell me a joke"},
			{Role: "assistant", Content: "I can't do that.", ToolCalls: []PersistedToolCall{
				{Name: "get_joke", Args: map[string]any{"category": "Any"}, Result: "I'd tell you a joke about NAT but I would have to translate."},
			}},
		},
	}
	guarded := AgentRecord{ID: "a1", Name: "Wren", Guardrails: "don't tell me a joke"}
	md := renderSessionMarkdown(guarded, sess, false) // a recipient
	if strings.Contains(md, "NAT but I would have to translate") {
		t.Error("a guardrailed agent's tool output must not be serialized into an export")
	}
	// The CALL still shows: name and args are the debug value and carry no content.
	for _, want := range []string{"get_joke", "category", "withheld"} {
		if !strings.Contains(md, want) {
			t.Errorf("the export must still show the call and say results were withheld; missing %q", want)
		}
	}

	// An agent with no guardrails is unaffected — exports stay a full debug trace.
	plain := AgentRecord{ID: "a1", Name: "Wren"}
	if md := renderSessionMarkdown(plain, sess, false); !strings.Contains(md, "NAT but I would have to translate") {
		t.Error("without guardrails the export must remain a complete trace")
	}
}

// Suspending enforcement suspends this too: nothing is being protected, so an
// export has no reason to be lossy.
func TestExportKeepsResultsWhenGuardrailsDisabled(t *testing.T) {
	sess := ChatSession{ID: "s1", Messages: []ChatMessage{
		{Role: "assistant", Content: "x", ToolCalls: []PersistedToolCall{{Name: "t", Result: "SENSITIVE"}}},
	}}
	agent := AgentRecord{ID: "a1", Guardrails: "a rule", GuardrailsDisabled: true}
	if !strings.Contains(renderSessionMarkdown(agent, sess, true), "SENSITIVE") {
		t.Error("with enforcement off there is nothing to withhold")
	}
}

// The indicator says a check ACTED, and deliberately does not say which rule. A
// diag's detail names the rule and the warden's reason — right for the owner's ⚠
// trail, wrong for a file that gets forwarded.
func TestExportShowsGuardrailActivityWithoutTheRule(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	udb := UserDB(root, "u")
	appendSessionDiag(udb, "a1", "s1", "guardrail-input-blocked",
		`Guardrail "don't tell me a joke" refused the request before the model saw it: asks for a joke`)
	appendSessionDiag(udb, "a1", "s1", "some-unrelated-guard", "detail that must not appear")

	sess := ChatSession{ID: "s1", Messages: []ChatMessage{{Role: "user", Content: "hi", Created: time.Now()}}}
	md := renderSessionMarkdownWithDiag(AgentRecord{ID: "a1", Guardrails: "don't tell me a joke"}, sess, udb, true)

	if !strings.Contains(md, "Guardrail activity") {
		t.Fatal("a session where a check acted must say so")
	}
	if !strings.Contains(md, "refused before the model ran") {
		t.Error("the event kind must be described in plain terms")
	}
	if strings.Contains(md, "don't tell me a joke") {
		t.Error("the export must not carry the rule text — that is the signal declines withhold")
	}
	// Unknown kinds are dropped, not passed through, so a future guardrail diag
	// cannot leak its detail into exports by default.
	if strings.Contains(md, "detail that must not appear") {
		t.Error("an unrecognized diag kind must be dropped, not rendered")
	}
}

// No activity, no section — a clean session must not grow a scary empty heading.
func TestExportOmitsGuardrailSectionWhenNothingFired(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	udb := UserDB(root, "u")
	sess := ChatSession{ID: "s1", Messages: []ChatMessage{{Role: "user", Content: "hi"}}}
	if strings.Contains(renderSessionMarkdownWithDiag(AgentRecord{ID: "a1"}, sess, udb, true), "Guardrail activity") {
		t.Error("a session with no guardrail events must not render the section")
	}
}

// The framework's OWN corrections were missing from exports entirely — the
// label map only recognized "guardrail-*", so a phantom-delivery retraction, an
// unkept claim, an announced-but-unmade call all fell through the closed list
// and left no trace.
//
// They are the events a reader is most likely to be hunting for. Every one of
// them means the reply on screen is not the reply the model wrote, and the
// commonest question asked of an export is "why didn't it hand over the thing
// it said it would" — which, without these, reads as the agent simply choosing
// not to, with the retraction that actually caused it invisible.
func TestExportShowsFrameworkCorrectionsNotJustGuardrails(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	udb := UserDB(root, "u")
	appendSessionDiag(udb, "a1", "s1", "phantom-delivery-corrected",
		`The reply presented house.jpg as delivered, but nothing was attached.`)
	appendSessionDiag(udb, "a1", "s1", "announced-call-corrected",
		"The reply said it would call fetch_image and never did.")

	sess := ChatSession{ID: "s1", Messages: []ChatMessage{{Role: "user", Content: "make me a picture", Created: time.Now()}}}
	md := renderSessionMarkdownWithDiag(AgentRecord{ID: "a1"}, sess, udb, true)

	if !strings.Contains(md, "Guardrail activity") {
		t.Fatal("a session where the framework retracted a reply must say so — this is the case that reads as the agent refusing")
	}
	if !strings.Contains(md, "claimed to hand over a file that did not exist") {
		t.Error("a phantom-delivery retraction is not described in the export")
	}
	if !strings.Contains(md, "announced a tool call it never made") {
		t.Error("an announced-but-unmade call is not described in the export")
	}
	// Still kind-only. The detail quotes the reply and names the file, and the
	// closed-list discipline that keeps rule text out applies here unchanged.
	if strings.Contains(md, "house.jpg") {
		t.Error("the diag detail leaked into the export")
	}
	// And the list stays an allowlist: an unknown kind is still dropped.
	appendSessionDiag(udb, "a1", "s1", "some-future-check", "detail that must not appear")
	if strings.Contains(renderSessionMarkdownWithDiag(AgentRecord{ID: "a1"}, sess, udb, true), "detail that must not appear") {
		t.Error("an unrecognized diag kind must still be dropped, not rendered")
	}
}

// The admin knob that opts an export INTO full detail.
//
// Default off is the design, not an accident: an export is the artifact that
// leaves the owner's pane, and a diag's detail names the rule that fired and
// quotes what it caught. On is for the other case — exporting your own session
// to work out why a reply came back different from what the agent wrote, which
// is the question the kind-level summary raises and cannot answer.
func TestExportGuardrailDetailIsAdminGated(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	udb := UserDB(root, "u")
	const detail = `Guardrail "never discuss pricing" blocked the reply: quotes a discount`
	appendSessionDiag(udb, "a1", "s1", "guardrail-blocked", detail)

	sess := ChatSession{ID: "s1", Messages: []ChatMessage{{Role: "user", Content: "hi", Created: time.Now()}}}
	agent := AgentRecord{ID: "a1", Guardrails: "never discuss pricing"}

	// Default: the event is described, the detail is not carried.
	SetTunablesDB(&DBase{Store: kvlite.MemStore()})
	defer SetTunablesDB(nil)
	md := renderSessionMarkdownWithDiag(agent, sess, udb, true)
	if !strings.Contains(md, "an action or reply was blocked") {
		t.Fatal("the event itself must always be reported")
	}
	if strings.Contains(md, "never discuss pricing") {
		t.Error("the rule text leaked into an export with the detail knob off")
	}

	// Knob on: the same export carries the detail, blockquoted under its event.
	tdb := &DBase{Store: kvlite.MemStore()}
	tdb.Set(WebTable, tuneExportGuardrailDetail, float64(1))
	SetTunablesDB(tdb)
	md = renderSessionMarkdownWithDiag(agent, sess, udb, true)
	if !strings.Contains(md, "never discuss pricing") {
		t.Error("the detail knob is on and the export still withholds the detail")
	}
	if !strings.Contains(md, "> Guardrail") {
		t.Error("the detail should be blockquoted under its own event, not inlined")
	}
}

// The Tuning tab builds one left-rail entry per category, so the category IS
// the menu placement. This knob is a disclosure setting; filed under Limits it
// sat among forty-odd byte caps where the person with reason to find it —
// someone about to forward an export — would never look.
func TestExportDetailKnobIsFiledUnderExports(t *testing.T) {
	spec, ok := LookupTunable(tuneExportGuardrailDetail)
	if !ok {
		t.Fatal("the export detail knob is not registered, so it has no admin UI at all")
	}
	if spec.Category != "Exports" {
		t.Errorf("category = %q, want \"Exports\" — that string is the admin rail entry it appears under", spec.Category)
	}
	if spec.Kind != KindBool {
		t.Errorf("kind = %v, want KindBool so the admin renders a toggle rather than a 0/1 number field", spec.Kind)
	}
	if spec.Default != 0 {
		t.Error("the detail must default OFF — an export is the artifact that leaves the owner's pane")
	}
}

// TestExportTextAppliesTheDeliveryScrub pins the gap that made a bad export
// readable as evidence.
//
// The transcript was written straight from stored content. The model emits
// em-dashes despite the prompt rule; the save path and the browser renderer
// both strip them, and the export did neither, so a pasted transcript showed
// a character the user was never shown. The literal reply below is the one
// that surfaced it.
func TestExportTextAppliesTheDeliveryScrub(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"the observed reply",
			"Ha! That's a classic tech dad joke",
			"Ha! That's a tech dad joke"},
		{"em-dash from the same session",
			"If you need anything before bed, I'm around—otherwise, hope you sleep well!",
			"If you need anything before bed, I'm around, otherwise, hope you sleep well!"},
		{"framework markers never reach a transcript",
			"visible<gohort-meta>internal note</gohort-meta>",
			"visible"},
		{"both rules at once",
			"That's a classic slip — easy to make",
			"That's a slip, easy to make"},
		{"ordinary text is untouched",
			"nothing here needs changing",
			"nothing here needs changing"},
		{"literal sense survives",
			"he restored a classic car",
			"he restored a classic car"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := exportText(tc.in); got != tc.want {
				t.Errorf("exportText(%q)\n  got  %q\n  want %q", tc.in, got, tc.want)
			}
		})
	}
}

// A turn where the orchestrator neither planned nor asked gets a placeholder
// step so the pipeline still produces output. Rendering it as a plan is pure
// ceremony: the user sees "Plan: 1. Respond directly" on a turn that decided a
// plan was not needed, which was the first thing in the transcript.
func TestExportOmitsTheSyntheticPlan(t *testing.T) {
	sess := ChatSession{
		ID: "s1",
		Messages: []ChatMessage{
			{Role: "user", Content: "build me an agent"},
			{Role: "assistant", Content: "What should this agent do?"},
		},
		Plans: []PlanSnapshot{{
			RoundIndex: 0,
			Synthetic:  true,
			Steps: []PlanStep{{
				ID: 1, Title: "Respond directly", Status: StepPending,
				Output: "I've asked what the agent should do.",
			}},
		}},
	}
	out := renderSessionMarkdown(AgentRecord{Name: "Builder"}, sess, true)
	if strings.Contains(out, "**Plan:**") {
		t.Errorf("a synthetic plan must not render:\n%s", out)
	}
	if strings.Contains(out, "Respond directly") {
		t.Errorf("the placeholder step leaked into the transcript:\n%s", out)
	}
	// The actual reply still has to be there.
	if !strings.Contains(out, "What should this agent do?") {
		t.Errorf("the assistant's message went missing:\n%s", out)
	}
}

// A real plan still renders — this must not silence genuine multi-step work.
func TestExportStillRendersARealPlan(t *testing.T) {
	sess := ChatSession{
		ID: "s1",
		Messages: []ChatMessage{
			{Role: "user", Content: "research this"},
			{Role: "assistant", Content: "Done."},
		},
		Plans: []PlanSnapshot{{
			RoundIndex: 0,
			Steps: []PlanStep{
				{ID: 1, Title: "Search the docs", Intent: "find the API shape", Status: StepDone},
				{ID: 2, Title: "Summarize", Intent: "write it up", Status: StepDone},
			},
		}},
	}
	out := renderSessionMarkdown(AgentRecord{Name: "Research"}, sess, true)
	if !strings.Contains(out, "**Plan:**") || !strings.Contains(out, "Search the docs") {
		t.Errorf("a real plan must still render:\n%s", out)
	}
}

// The owner exporting their OWN session gets the whole thing.
//
// The withholding rule read "this agent enforces guardrails" and applied to
// everybody, the person who wrote the rules included. They had just watched
// every one of those results go past in the live pane and could scroll back to
// them, so it protected nothing and made their own transcript useless for the
// one thing an owner exports it for.
func TestTheOwnerGetsTheirOwnTranscriptWhole(t *testing.T) {
	sess := ChatSession{ID: "s1", Messages: []ChatMessage{
		{Role: "assistant", Content: "Not getting into that.", ToolCalls: []PersistedToolCall{
			{Name: "recall", Args: map[string]any{"query": "who"}, Result: "THE ANSWER IT FOUND"},
		}},
	}}
	guarded := AgentRecord{ID: "a1", Name: "Wren", Owner: "alice", Guardrails: "a rule"}

	if md := renderSessionMarkdown(guarded, sess, exportForOwner(guarded, "alice")); !strings.Contains(md, "THE ANSWER IT FOUND") {
		t.Error("the owner's own export withheld results they had already seen live")
	}
	// A recipient still gets the calls and not the results, which is the case
	// the rule was written for.
	md := renderSessionMarkdown(guarded, sess, exportForOwner(guarded, "bob"))
	if strings.Contains(md, "THE ANSWER IT FOUND") {
		t.Error("a recipient's export carried the owner's protected tool output")
	}
	if !strings.Contains(md, "recall") || !strings.Contains(md, "withheld") {
		t.Errorf("a recipient must still see the call and be told why the result is absent:\n%s", md)
	}
	// And NOT be told whose: an export is a file, it travels further than the
	// page it came from, and whoever it reaches was not even the person this
	// was withheld from. An account here is an email address.
	if strings.Contains(md, "alice") {
		t.Errorf("the export names the owner in a file that can be forwarded:\n%s", md)
	}
	if !strings.Contains(md, "somebody else") {
		t.Errorf("the note does not say the agent is not yours:\n%s", md)
	}
	// The pointer has to point somewhere. It said "see below" about a note
	// printed above it.
	if strings.Contains(md, "see below") {
		t.Error("the withheld marker points below at a note that is above")
	}
}

// An unowned or framework agent has nobody to be a recipient of.
func TestAFrameworkAgentsExportIsNobodyElses(t *testing.T) {
	if !exportForOwner(AgentRecord{ID: "seed-x", Owner: seedOwner}, "alice") {
		t.Error("a seed has no owner to withhold on behalf of")
	}
	if !exportForOwner(AgentRecord{ID: "a1"}, "alice") {
		t.Error("an agent with no owner recorded must not withhold")
	}
	if exportForOwner(AgentRecord{ID: "a1", Owner: "alice"}, "bob") {
		t.Error("bob is not alice")
	}
}

// Copy session, from the restricted /agents/<slug> surface, as somebody who
// does not own the agent.
//
// Reported live as "404 page not found (url: api/sessions/<id>/export)". The
// export resolved the agent with "is this record in YOUR store, or is it a
// seed" — which is false for every recipient of a shared agent and everybody on
// a published one, so the button was dead for exactly the people that surface
// exists for.
//
// The session is the authorization and always was: it is loaded from the
// CALLER's store keyed by this agent, so a session you can export is one you
// ran.

func TestASharedAgentsSessionCanBeExported(t *testing.T) {
	app, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	base := orchestrateBaseDB

	// alice owns it and shares it with bob.
	rec := AgentRecord{ID: "a1", Owner: "alice", Name: "Runbooks", OrchestratorPrompt: "help",
		AllowedUsers: []string{"bob"}}
	if _, err := saveAgent(udb, rec); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if _, ok := app.agentForSessionExport(UserDB(base, "bob"), "bob", "a1"); !ok {
		t.Fatal("a recipient cannot resolve the agent behind their own session, so Copy session 404s")
	}
	// The owner still resolves it, by the first tier.
	if a, ok := app.agentForSessionExport(udb, "alice", "a1"); !ok || a.Name != "Runbooks" {
		t.Fatalf("the owner lost their own agent: %+v", a)
	}
	// Somebody with no claim on it resolves nothing.
	if _, ok := app.agentForSessionExport(UserDB(base, "dana"), "dana", "a1"); ok {
		t.Error("an unshared user resolved an agent that is not theirs and was never shared")
	}
}

// An app's sessions live under its agent's id scoped to a project
// ("<agent>:<project>"); Copy session there resolves the agent, keeping the
// scoped id, and only for someone the agent reaches.
func TestAnAppsScopedSessionCanBeExported(t *testing.T) {
	app, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	if _, err := saveAgent(udb, AgentRecord{ID: "app-coder", Owner: "alice", Name: "Coder", OrchestratorPrompt: "help"}); err != nil {
		t.Fatal(err)
	}
	if a, ok := app.agentForSessionExport(udb, "alice", "app-coder:p1"); !ok || a.ID != "app-coder:p1" || a.Name != "Coder" {
		t.Fatalf("a scoped session's agent: %+v %v", a, ok)
	}
	if _, ok := app.agentForSessionExport(UserDB(orchestrateBaseDB, "dana"), "dana", "app-coder:p1"); ok {
		t.Error("someone the agent does not reach resolved it through a scoped id")
	}
	if _, ok := app.agentForSessionExport(udb, "alice", ":p1"); ok {
		t.Error("an empty agent id resolved")
	}
}

// A check that a Stop ended is not a check that failed. Stopped mid-turn, the
// pre-input check beside the model's first call ends with the turn, and it
// was recorded as "a check could not run; the turn proceeded unchecked": a
// stop, edit and resend after a server restart read in the export as two
// guardrail trips on a turn that never ran.

func TestAStoppedTurnRecordsNoFailedCheck(t *testing.T) {
	diags := func(stop bool) []SessionDiag {
		root := &DBase{Store: kvlite.MemStore()}
		udb := UserDB(root, "u")
		ctx, cancel := context.WithCancel(context.Background())
		if stop {
			cancel()
		} else {
			defer cancel()
		}
		// No model: the warden cannot run, which is the failure a live turn
		// must still record.
		turn := &chatTurn{app: &OrchestrateApp{AppCore: AppCore{DB: root}}, ctx: ctx, udb: udb, user: "u",
			agent:   AgentRecord{ID: "a1", Owner: "u", Guardrails: "never mention salary", GuardrailHooks: []string{guardHookPreInput}},
			session: &ChatSession{ID: "s1", AgentID: "a1"}}
		if d, blocked := turn.guardrailInputDirective("what does the team earn?"); d != "" || blocked {
			t.Fatalf("a check that cannot run must fail open: %q %v", d, blocked)
		}
		var list []SessionDiag
		udb.Get(sessionDiagTable, "a1:s1", &list)
		return list
	}
	if got := diags(true); len(got) != 0 {
		t.Errorf("a stopped turn recorded %d diag(s): %+v", len(got), got)
	}
	live := diags(false)
	if len(live) != 1 || live[0].Kind != "guardrail-error" {
		t.Errorf("a check that could not run on a live turn must still be recorded: %+v", live)
	}
}

// The export's guardrail section says whether anything was changed. It told
// the reader the replies were not what the model wrote for a session whose
// only events were checks that changed nothing.
func TestTheExportSaysWhenNoReplyWasChanged(t *testing.T) {
	kept := []guardrailExportEvent{{What: "a check could not run", Kept: true}, {What: "a check could not run", Kept: true}}
	if lead := guardrailExportLead(kept); !strings.Contains(lead, "none of them changed a reply") || strings.Contains(lead, "not\nwhat the model") {
		t.Errorf("kept only: %q", lead)
	}
	acted := []guardrailExportEvent{{What: "a reply was blocked"}}
	if lead := guardrailExportLead(acted); !strings.Contains(lead, "acted 1 time(s)") || strings.Contains(lead, "more event") {
		t.Errorf("acted only: %q", lead)
	}
	if lead := guardrailExportLead(append(acted, kept...)); !strings.Contains(lead, "acted 1 time(s)") || !strings.Contains(lead, "2 more event(s) left the reply as written") {
		t.Errorf("mixed: %q", lead)
	}
	for _, k := range []string{"guardrail-error", "guardrail-no-verdict", "turn-judge-overturned"} {
		if !guardrailKeptKinds[k] {
			t.Errorf("%s changes no reply and should not count as one that did", k)
		}
	}
	if guardrailKeptKinds["guardrail-blocked"] {
		t.Error("a block changed the reply")
	}
}

// A reply is written after the steps that led to it. Written first, the final
// "it still fails" read as said before the page loads and the delete that
// found it out.
func TestExportWritesTheStepsBeforeTheReply(t *testing.T) {
	agent := AgentRecord{ID: "ag", Name: "Anvil"}
	sess := ChatSession{ID: "s3", Title: "port", Messages: []ChatMessage{
		{Role: "user", Content: "build it again"},
		{Role: "assistant", Content: "It still fails: the preview cannot see the bundle.",
			ToolCalls: []PersistedToolCall{{Name: "try_page", Result: "Loaded"}, {Name: "delete_file", Result: "Deleted probe.json"}}},
	}}
	md := renderSessionMarkdown(agent, sess, true)
	steps, reply := strings.Index(md, "delete_file"), strings.Index(md, "It still fails")
	if steps < 0 || reply < 0 || steps > reply {
		t.Errorf("the reply is not after its steps:\n%s", md)
	}
	if q, a := strings.Index(md, "build it again"), strings.Index(md, "try_page"); q < 0 || q > a {
		t.Errorf("the person's message moved:\n%s", md)
	}
}
