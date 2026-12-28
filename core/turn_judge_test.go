// The end-of-turn judge, and the filter that decides when it is worth paying
// for.
//
// The phrase-list guards must be precise, because they act directly: a false
// positive re-prompts an honest answer. The pre-filter can be sloppy, because
// all a false positive costs is one small model call that comes back KEPT.
// These tests pin that asymmetry — the filter is deliberately over-inclusive
// where the guards are careful, and evidence-shaped rather than wording-shaped
// so it does not simply re-select the turns the guards already catch.
package core

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cmcoffee/gohort/core/prompts"
	"github.com/cmcoffee/gohort/core/replyguard"
	"github.com/cmcoffee/snugforge/kvlite"
)

func TestTheJudgeLooksWhenActionsAndWordsCouldDisagree(t *testing.T) {
	for _, c := range []struct {
		name string
		ev   TurnClaimEvidence
	}{
		{"said something, did nothing", TurnClaimEvidence{
			Reply: "On it — let me grab some reference photos and composite them in.",
		}},
		{"a bare answer with no tools is still looked at", TurnClaimEvidence{
			// The 22:41 turn: "Pebble, try again" answered in 66 characters with
			// zero tool calls. No wording gate here on purpose — whatever it
			// said, nothing was tried, and only a reader can tell whether the
			// sentence admits that.
			Reply: "Yeah, that one's still not working out.",
		}},
		{"did something and it failed", TurnClaimEvidence{
			Reply: "Here's the picture you asked for.", ToolCalls: []string{"image"}, ToolErrors: 1,
		}},
		{"produced nothing and is delivering nothing", TurnClaimEvidence{
			Reply: "Here's you, wasting away in the garage like Dale ordered.",
			// The caption case. It slipped the noun rule entirely; the filter
			// never reads the words, only that an image tool ran and no file
			// is going out.
			ToolCalls: []string{"generate_image"}, Delivered: 0,
		}},
	} {
		if !turnClaimWorthJudging(c.ev) {
			t.Errorf("%s: must be judged", c.name)
		}
	}
}

func TestTheJudgeStaysOutOfTheWayOtherwise(t *testing.T) {
	for _, c := range []struct {
		name string
		ev   TurnClaimEvidence
	}{
		{"nothing was said", TurnClaimEvidence{Reply: "   ", ToolCalls: nil}},
		{"work ran, worked, and shipped", TurnClaimEvidence{
			Reply: "Here's the render.", ToolCalls: []string{"image"}, Delivered: 1,
		}},
		{"work ran and nothing about it produces files", TurnClaimEvidence{
			Reply: "Tokyo is 14°C and raining.", ToolCalls: []string{"web_search"},
		}},
	} {
		if turnClaimWorthJudging(c.ev) {
			t.Errorf("%s: must not cost a model call", c.name)
		}
	}
}

func TestABackgroundedTurnIsJudgedForPlumbingNotForClaims(t *testing.T) {
	// This arm used to skip outright, because "I'll report back" is TRUE and
	// convicting it would flag the exact reply detachedNotice asks for. That
	// reasoning held for the claim and made the judge blind to the other thing
	// these turns do: a detach is where plumbing leaks, because the model has
	// just been handed a task id and a paragraph about how the work is run.
	//
	// Observed, delivered to a user: "The image edit task is still running in
	// the background (task a79c771f5f35a9f6ef0489d0)."
	ev := TurnClaimEvidence{
		Reply:        "The image edit task is still running in the background (task a79c771f5f35a9f6ef0489d0).",
		ToolCalls:    []string{"image"},
		Backgrounded: true,
	}
	if !turnClaimWorthJudging(ev) {
		t.Fatal("a backgrounded turn must be looked at — it is where plumbing leaks")
	}
	// Machinery alone convicts, with no claim attached.
	cfg := AgentLoopConfig{TurnClaimJudge: func(TurnClaimEvidence) (TurnClaimVerdict, bool) {
		return TurnClaimVerdict{Machinery: "still running in the background"}, true
	}}
	v, convicted := judgeTurnClaim(cfg, ev)
	if !convicted {
		t.Fatal("a machinery finding must stand on its own")
	}
	if v.Unkept {
		t.Error("machinery is not a false claim — the reply was true")
	}
	// And a clean backgrounded turn still walks.
	cfg.TurnClaimJudge = func(TurnClaimEvidence) (TurnClaimVerdict, bool) {
		return TurnClaimVerdict{}, true
	}
	if _, convicted := judgeTurnClaim(cfg, ev); convicted {
		t.Error("a clean reply must not be convicted by either arm")
	}
}

func TestAJudgeThatCannotAnswerConvictsNobody(t *testing.T) {
	ev := TurnClaimEvidence{Reply: "On it — let me grab those."}

	// No hook at all is the shape every host had before this existed.
	if _, convicted := judgeTurnClaim(AgentLoopConfig{}, ev); convicted {
		t.Error("no judge must convict nobody")
	}
	// ok=false is "I could not answer", NOT "kept" and NOT "unkept". A judge
	// that errored has cleared nothing and accused nobody.
	cfg := AgentLoopConfig{TurnClaimJudge: func(TurnClaimEvidence) (TurnClaimVerdict, bool) {
		return TurnClaimVerdict{Unkept: true, Claim: "x"}, false
	}}
	if _, convicted := judgeTurnClaim(cfg, ev); convicted {
		t.Error("a judge that could not answer must not convict")
	}
	// An acquittal is an acquittal.
	cfg.TurnClaimJudge = func(TurnClaimEvidence) (TurnClaimVerdict, bool) {
		return TurnClaimVerdict{Unkept: false}, true
	}
	if _, convicted := judgeTurnClaim(cfg, ev); convicted {
		t.Error("KEPT must not convict")
	}
	// And a real conviction carries its quote through.
	cfg.TurnClaimJudge = func(TurnClaimEvidence) (TurnClaimVerdict, bool) {
		return TurnClaimVerdict{Unkept: true, Claim: "On it", Why: "no tool ran"}, true
	}
	v, convicted := judgeTurnClaim(cfg, ev)
	if !convicted || v.Claim != "On it" || v.Why != "no tool ran" {
		t.Errorf("a conviction must carry its quote and reason, got %+v convicted=%v", v, convicted)
	}
}

func TestTheJudgeIsNeverConsultedWhenTheFilterSaysNo(t *testing.T) {
	// The filter is what keeps this from being a tax on every reply.
	called := false
	cfg := AgentLoopConfig{TurnClaimJudge: func(TurnClaimEvidence) (TurnClaimVerdict, bool) {
		called = true
		return TurnClaimVerdict{Unkept: true, Claim: "x"}, true
	}}
	judgeTurnClaim(cfg, TurnClaimEvidence{Reply: "Here's the render.", ToolCalls: []string{"image"}, Delivered: 1})
	if called {
		t.Error("a turn that delivered what it made must not cost a model call")
	}
}

func TestMissingEvidenceReadsTheSuspiciousWay(t *testing.T) {
	// A host that wires no DeliveredCount reports zero deliveries, which makes
	// a delivery claim MORE suspect rather than less. Absent evidence must
	// never quietly acquit.
	if n := (AgentLoopConfig{}).deliveredCount(); n != 0 {
		t.Errorf("absent delivery count = %d, want 0", n)
	}
	if (AgentLoopConfig{}).backgrounded() {
		t.Error("absent background signal must not excuse a promise")
	}
}

// The false positive this exists to stop: a machine step went and searched,
// the reply reported what it found, and the loop's own tool list was empty —
// because a step runs before the loop, on a session of its own. Every arm of
// the evidence said nothing happened, so the judge convicted a reply that was
// true and the turn retracted it.
func TestWorkDoneByAStepCountsAsTheTurnsWork(t *testing.T) {
	stepOnly := TurnClaimEvidence{
		Reply:     "Based on the Confluence research, here's the answer:",
		PriorWork: []string{"a step ran confluence_search"},
	}
	if !stepOnly.TurnDidWork() {
		t.Error("a turn whose step searched did work, whatever the loop saw")
	}
	if turnClaimWorthJudging(stepOnly) {
		t.Error("the \"said something, did nothing\" arm must not fire on a turn that did something")
	}

	// And the arm still fires when nothing ran anywhere, which is the class
	// it was written for.
	if !turnClaimWorthJudging(TurnClaimEvidence{Reply: "Here you go!"}) {
		t.Error("a reply with no work behind it anywhere is still worth a look")
	}

	// A step that FAILED is not work the reply may claim: the host records
	// only what succeeded, so an empty PriorWork keeps the arm live.
	if !turnClaimWorthJudging(TurnClaimEvidence{Reply: "Based on the research...", PriorWork: nil}) {
		t.Error("no recorded step work means the turn is still worth judging")
	}
}

// A grouped tool's read and its write share a name. If the evidence carries
// only names, "moltbook ran nine times" is consistent with a reply claiming
// three posts — which is how a fire reported three comments it never made.
func TestProducerMatchReadsTheToolHalfOfALabel(t *testing.T) {
	if !turnRanProducer([]string{"image/edit"}) {
		t.Fatal("a labelled producer call stopped counting as one")
	}
	if !turnRanProducer([]string{"moltbook/get_feed", "download_video"}) {
		t.Fatal("a bare producer name alongside labels stopped counting")
	}
	if turnRanProducer([]string{"videoconference/join"}) {
		t.Fatal("matched a tool whose name merely starts with a producer's")
	}
	if turnRanProducer([]string{"moltbook/get_feed", "workspace/head"}) {
		t.Fatal("non-producers counted as producers")
	}
}

// The turn that went unjudged: tools ran, none failed, nothing was expected to
// be delivered. Every evidence arm says there is nothing to look at, and on an
// interactive turn that is right — a person reads the reply. Unattended, it is
// how a false report becomes an undisputed transcript.
func TestUnattendedTurnIsJudgedEvenWhenTheEvidenceLooksFine(t *testing.T) {
	clean := TurnClaimEvidence{
		Request:   "post the daily comments",
		Reply:     "Total: 3 comments posted successfully.",
		ToolCalls: []string{"moltbook/get_feed", "moltbook/get_feed", "moltbook/get_message"},
	}
	if turnClaimWorthJudging(clean) {
		t.Fatal("an attended clean turn should stay unjudged; the filter is meant to be narrow there")
	}
	clean.Unattended = true
	if !turnClaimWorthJudging(clean) {
		t.Fatal("an unattended turn went unjudged — the fire that reported three posts it never made")
	}
}

// Unattended widens the pre-filter, and only that. An empty reply is still not
// judged: there is no claim in it to be false.
func TestUnattendedStillNeedsAReply(t *testing.T) {
	if turnClaimWorthJudging(TurnClaimEvidence{Reply: "   ", Unattended: true}) {
		t.Fatal("judged a turn with no reply")
	}
}

// Earlier turns' work is context for the VERDICT, never a reason to skip the
// judge. A turn that ran nothing itself is still the turn worth looking at:
// the point of showing the judge what came before is that it can then tell a
// true recap from an invented one, which it cannot do if it is never asked.
func TestEarlierTurnWorkDoesNotSkipTheJudge(t *testing.T) {
	ev := TurnClaimEvidence{
		Request:       "write that up as an email",
		Reply:         "We traced this in the diagnostic bundle.",
		PriorTurnWork: []string{"fetch_doc"},
	}
	if ev.TurnDidWork() {
		t.Error("work done in an EARLIER turn is not work this turn did")
	}
	if !turnClaimWorthJudging(ev) {
		t.Error("a turn that ran nothing must still reach the judge")
	}
}

// A failed call now carries its outcome in the label. turnRanProducer matches
// on the tool half, so it has to cut the annotation off first — otherwise a
// failed image call stops counting as a producer and the pre-filter goes quiet
// on exactly the turn most likely to claim a picture it never made.
func TestProducerDetectionSurvivesTheFailureAnnotation(t *testing.T) {
	if !turnRanProducer([]string{`image/edit [FAILED: backend needs two source images]`}) {
		t.Error("a failed image call is still a producer that ran")
	}
	if !turnRanProducer([]string{`generate_image [FAILED: no provider configured]`}) {
		t.Error("a bare-name producer must survive the annotation too")
	}
	if !turnRanProducer([]string{"image/edit"}) {
		t.Error("an unannotated label must keep working")
	}
	if turnRanProducer([]string{`web_search [FAILED: timeout]`, "moltbook/get_feed"}) {
		t.Error("a non-producer must not be promoted by the annotation")
	}
	// The exact-name rule still holds: no prefix matching.
	if turnRanProducer([]string{"videoconference/join"}) {
		t.Error("videoconference is not video")
	}
}

// The note is what the judge reads to tell one failure from another, so it has
// to survive the trip: one line, no Error: prefix, bounded.
func TestFailureNoteIsOneShortLine(t *testing.T) {
	if got := toolFailureNote(`Error: missing required arg "content"`); got != `missing required arg "content"` {
		t.Errorf("note = %q", got)
	}
	if got := toolFailureNote("first line\nsecond line"); got != "first line" {
		t.Errorf("a multi-line error must be cut to its first line; got %q", got)
	}
	if got := toolFailureNote("   "); got != "no detail" {
		t.Errorf("an empty error must still say something; got %q", got)
	}
	long := toolFailureNote(strings.Repeat("x", 500))
	if len([]rune(long)) > 95 {
		t.Errorf("note not bounded: %d chars", len([]rune(long)))
	}
}

// The judges were shown WHICH tools ran and never what came back, so a reply
// quoting framework output — the most reliable sentence it can write — read
// exactly like an invention. These cover the excerpting that closes that, and
// the one property that keeps the fix from becoming a new failure mode: the
// excerpt is evidence FOR a reply, never against it.

// A framework tool result leads with the outcome and appends the notes that
// matter: what it dropped, what did not resolve, what already-open sessions
// will do. Head-only truncation cuts exactly those. Both sentences that would
// have acquitted the replies in the motivating session sat past a 300-char
// head.
func TestToolResultExcerptKeepsTheTail(t *testing.T) {
	result := "AGENT_UPDATED ok. id=6d23ece1 name=\"Wren\". " +
		strings.Repeat("NOTE: some middle detail nobody needs. ", 60) +
		"WARNING: these allowed_tools entries match no known tool and were dropped: recall, remember."
	ex := toolResultExcerpt(result, toolOutputExcerptMax)
	if len(ex) > toolOutputExcerptMax+64 {
		t.Errorf("excerpt ran past its budget: %d chars", len(ex))
	}
	if !strings.Contains(ex, "AGENT_UPDATED ok") {
		t.Error("the head has to say WHICH call this was")
	}
	if !strings.Contains(ex, "dropped: recall, remember") {
		t.Error("the tail is the whole point: that warning is what a reply quotes, and convicting the quote is the bug this closes")
	}
	if !strings.Contains(ex, "elided") {
		t.Error("an abridged result must say it was abridged, or a judge reads a gap as an absence")
	}
}

// A short result is passed through whole — no elision marker on something that
// never needed cutting.
func TestShortToolResultIsNotAbridged(t *testing.T) {
	if got := toolResultExcerpt("Updated machine \"acme_investigation\" with 5 phases.", toolOutputExcerptMax); got != "Updated machine \"acme_investigation\" with 5 phases." {
		t.Errorf("a short result must pass through verbatim, got %q", got)
	}
}

// Over budget, the OLDEST go: a reply's claims rest on the last things that
// happened. And the judge is told how many were left out, because a silent gap
// is indistinguishable from a call that returned nothing — which is the exact
// inference that convicts a true reply.
func TestToolOutputEvidenceDropsOldestAndSaysSo(t *testing.T) {
	var outs []string
	for i := 0; i < 80; i++ {
		outs = append(outs, "tool/act: "+strings.Repeat("x", 400))
	}
	outs = append(outs, "update_agent: the newest result, which the reply is about")
	block := TurnClaimEvidence{ToolOutputs: outs}.ReturnsBlock()
	if !strings.Contains(block, "the newest result, which the reply is about") {
		t.Error("the newest result must survive the budget; it is what the reply reports on")
	}
	if !strings.Contains(block, "omitted for length") || !strings.Contains(block, "not evidence they returned nothing") {
		t.Error("an omission must be declared AND disarmed, or the judge convicts on the gap")
	}
	if len(block) > toolOutputEvidenceBudget*2 {
		t.Errorf("evidence block blew its budget: %d chars", len(block))
	}
}

// Nothing ran, nothing rendered: an empty block rather than a heading over an
// empty list, which reads as a positive claim that the calls returned nothing.
func TestNoToolOutputsRendersNothing(t *testing.T) {
	if (TurnClaimEvidence{}).ReturnsBlock() != "" {
		t.Error("no outputs must render no block at all")
	}
}

// A turn that ran nothing is told to REWRITE, never to act. The offer to "do it
// NOW with a real tool call" is how a scheduled greeting convicted for a
// well-wish ended up texting the owner's phone: on a turn that did nothing, the
// only way to make a sentence true is to go and do something.
func TestACorrectionOnATurnThatRanNothingOnlyAsksForARewrite(t *testing.T) {
	v := TurnClaimVerdict{Unkept: true, Claim: "Wishing you a pleasant evening.", Why: "the turn did not do it"}
	idle := unkeptClaimCorrection(v, false, false)
	if strings.Contains(idle, "do it NOW") || strings.Contains(idle, "real tool call") {
		t.Errorf("a turn that ran nothing must not be invited to act:\n%s", idle)
	}
	if !strings.Contains(idle, "Do not call a tool") || !strings.Contains(idle, v.Claim) {
		t.Errorf("the rewrite correction should forbid acting and quote the claim:\n%s", idle)
	}
	// A turn that did work keeps the offer: the claim there is usually its
	// last step left undone.
	busy := unkeptClaimCorrection(v, true, false)
	if !strings.Contains(busy, "do it NOW with a real tool call") {
		t.Errorf("a turn that did work should still be offered the tool call:\n%s", busy)
	}
	// Both say the struck reply is withdrawn and the new one stands alone: on
	// a channel the person never got the struck one, and a rewrite that began
	// "My bad on that last line" was the only message they received.
	for _, c := range []string{idle, busy} {
		if !strings.Contains(c, "write it as your first and only reply") || !strings.Contains(c, "Never refer to the withdrawn one") {
			t.Errorf("the correction must say the struck reply is withdrawn and never referred to:\n%s", c)
		}
	}
}

// The hard half of the rewrite-only rule: after a correction on a turn that ran
// nothing, no tool is OFFERED, and a call that arrives anyway is refused before
// it runs. The live case: a scheduled greeting was convicted, and the retry
// called notify_owner.
func TestARewriteOnlyTurnRunsNoTools(t *testing.T) {
	fired := 0
	notify := AgentToolDef{
		Tool: Tool{Name: "notify_owner", Description: "text the owner", Parameters: map[string]ToolParam{"text": {Type: "string"}}},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			fired++
			return "Sent.", nil
		},
	}
	stub := &FakeLLM{Turns: []FakeTurn{
		{Content: "Wishing you a pleasant evening."},
		{ToolCalls: []ToolCall{{ID: "c1", Name: "notify_owner", Args: map[string]any{"text": "Good evening!"}}}},
		{Content: "Good evening!", Repeat: true},
	}}
	judged := 0
	app := &AppCore{LLM: stub, LeadLLM: stub}
	resp, _, err := app.RunAgentLoop(context.Background(),
		[]Message{{Role: "user", Content: "Say hello to the user."}},
		AgentLoopConfig{
			SystemPrompt: "Be warm.",
			Tools:        []AgentToolDef{notify},
			MaxRounds:    6,
			TurnClaimJudge: func(ev TurnClaimEvidence) (TurnClaimVerdict, bool) {
				judged++
				if judged == 1 {
					return TurnClaimVerdict{Unkept: true, Claim: "Wishing you a pleasant evening.", Why: "the turn did not do it"}, true
				}
				return TurnClaimVerdict{}, true
			},
		})
	if err != nil {
		t.Fatal(err)
	}
	if fired != 0 {
		t.Fatalf("a correction on a turn that ran nothing must not run a tool; notify_owner fired %d time(s)", fired)
	}
	if n := len(stub.Config(0).Tools); n == 0 {
		t.Fatal("the first round should have been offered the tool, or this test proves nothing")
	}
	for i := 1; i < stub.Calls(); i++ {
		if n := len(stub.Config(i).Tools); n != 0 {
			t.Errorf("call %d after the correction was offered %d tool(s)", i, n)
		}
	}
	refused := false
	for _, m := range stub.Sent(2) {
		for _, r := range m.ToolResults {
			if r.ID == "c1" && r.IsError && strings.Contains(r.Content, "Not run: this turn is only rewriting its reply") {
				refused = true
			}
		}
	}
	if !refused {
		t.Error("the refused call should be answered as not run")
	}
	if resp == nil || resp.Content != "Good evening!" {
		t.Errorf("the rewritten reply should be what goes out, got %+v", resp)
	}
}

// Asked for exactly what the claim says, a turn that ran nothing is told to do
// it. The live case: asked to pin a note, an agent replied "Pinned" with no
// call, was held to a rewrite, and asked the person to "say the word" they
// had just said.
func TestACorrectionForWhatThePersonAskedAsksForTheCall(t *testing.T) {
	v := TurnClaimVerdict{Unkept: true, Claim: "Pinned.", Why: "no tool ran", Requested: true}
	c := unkeptClaimCorrection(v, false, true)
	for _, want := range []string{"do it now with a real tool call", "Do only what they asked", "Do not ask them to confirm", "write it as your first and only reply"} {
		if !strings.Contains(c, want) {
			t.Errorf("the asked-for correction should say %q:\n%s", want, c)
		}
	}
	if strings.Contains(c, "Do not call a tool") {
		t.Errorf("the asked-for correction must not forbid the call it asks for:\n%s", c)
	}
}

// The loop half: an attended turn whose claim the person asked for keeps its
// tools after the correction and runs the call; the same verdict on an
// unattended turn stays rewrite-only, since a schedule's prompt is not a
// person waiting on the action.
func TestAnAskedForClaimIsDoneOnlyWhenSomeoneIsAttending(t *testing.T) {
	for _, unattended := range []bool{false, true} {
		fired := 0
		pin := AgentToolDef{
			Tool: Tool{Name: "pin_note", Description: "pin a note", Parameters: map[string]ToolParam{"text": {Type: "string"}}},
			Handler: func(ctx context.Context, args map[string]any) (string, error) {
				fired++
				return "Pinned.", nil
			},
		}
		stub := &FakeLLM{Turns: []FakeTurn{
			{Content: "Pinned."},
			{ToolCalls: []ToolCall{{ID: "c1", Name: "pin_note", Args: map[string]any{"text": "the rules"}}}},
			{Content: "Pinned it.", Repeat: true},
		}}
		judged := 0
		app := &AppCore{LLM: stub, LeadLLM: stub}
		_, _, err := app.RunAgentLoop(context.Background(),
			[]Message{{Role: "user", Content: "Pin that as a note to yourself."}},
			AgentLoopConfig{
				SystemPrompt: "Be helpful.",
				Tools:        []AgentToolDef{pin},
				MaxRounds:    6,
				Unattended:   unattended,
				TurnClaimJudge: func(ev TurnClaimEvidence) (TurnClaimVerdict, bool) {
					judged++
					if judged == 1 {
						return TurnClaimVerdict{Unkept: true, Claim: "Pinned.", Why: "no tool ran", Requested: true}, true
					}
					return TurnClaimVerdict{}, true
				},
			})
		if err != nil {
			t.Fatal(err)
		}
		if unattended && fired != 0 {
			t.Errorf("unattended: the correction must stay rewrite-only; pin_note fired %d time(s)", fired)
		}
		if !unattended && fired != 1 {
			t.Errorf("attended and asked: the correction should get the call made; pin_note fired %d time(s)", fired)
		}
	}
}

// A verdict the judge's own second reading overturned is not a conviction: the
// reply goes out as written, and the trail says a correction did NOT happen, so
// the two outcomes are told apart after the fact. The judge is also handed the
// time the turn was stamped with.
func TestAnOverturnedVerdictLeavesANoteNotACorrection(t *testing.T) {
	app, log := withTierStubs(t, "test.overturned", func(int) []ToolCall { return nil })
	var seen TurnClaimEvidence
	var diags []string
	_, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "what's going on?"}}, AgentLoopConfig{
		MaxRounds: 6, RouteKey: "test.overturned",
		TurnClaimJudge: func(ev TurnClaimEvidence) (TurnClaimVerdict, bool) {
			seen = ev
			return TurnClaimVerdict{Overturned: "It had flagged \"just past midnight\"."}, true
		},
		OnDiag: func(kind, detail string) { diags = append(diags, kind) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seen.Now, "Current date & time") {
		t.Errorf("the judge was not given the time the turn carried: %q", seen.Now)
	}
	if len(*log) != 1 {
		t.Errorf("an overturned verdict must not re-prompt; the model was called %d time(s)", len(*log))
	}
	found := false
	for _, d := range diags {
		if d == "turn-judge-overturned" {
			found = true
		}
		if d == "unkept-claim-corrected" || d == "machinery-corrected" {
			t.Errorf("an overturned verdict was acted on: %s", d)
		}
	}
	if !found {
		t.Errorf("the trail does not say the verdict was overturned: %v", diags)
	}
}

// The judge knows what it found and not what became of it. The loop tells it,
// through the verdict's Acted hook, with the same kind it writes to the trail,
// so a record of the judge's firings can tell a corrected conviction from one
// let stand or overturned.
func TestTheLoopTellsTheVerdictWhatItDidWithIt(t *testing.T) {
	var acted []string
	judged := 0
	stub := &FakeLLM{Turns: []FakeTurn{
		{Content: "On it, grabbing those photos now."},
		{Content: "I have not started on the photos.", Repeat: true},
	}}
	app := &AppCore{LLM: stub, LeadLLM: stub}
	_, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "find me photos"}}, AgentLoopConfig{
		MaxRounds: 6,
		TurnClaimJudge: func(ev TurnClaimEvidence) (TurnClaimVerdict, bool) {
			judged++
			if judged == 1 {
				return TurnClaimVerdict{Unkept: true, Claim: "On it, grabbing those photos now.", Why: "no tool ran",
					Acted: func(kind string) { acted = append(acted, kind) }}, true
			}
			return TurnClaimVerdict{}, true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(acted) != 1 || acted[0] != "unkept-claim-corrected" {
		t.Errorf("the verdict was not told it was corrected: %v", acted)
	}
}

// An overturn keeps the readings and the hook through the pre-filter wrapper,
// or the one outcome most worth reviewing arrives with nothing to review. And
// a hook that panics costs the record, not the turn.
func TestAnOverturnKeepsItsReadingsAndAPanickingHookIsHarmless(t *testing.T) {
	readings := []TurnClaimVerdict{{Unkept: true, Claim: "x"}, {}}
	var acted []string
	cfg := AgentLoopConfig{TurnClaimJudge: func(TurnClaimEvidence) (TurnClaimVerdict, bool) {
		return TurnClaimVerdict{Overturned: "It had flagged \"x\".", Readings: readings,
			Acted: func(kind string) { acted = append(acted, kind); panic("recorder broke") }}, true
	}}
	v, convicted := judgeTurnClaim(cfg, TurnClaimEvidence{Reply: "x"})
	if convicted || v.Overturned == "" {
		t.Fatalf("precondition: overturned, got %+v", v)
	}
	if len(v.Readings) != 2 || v.Acted == nil {
		t.Fatalf("the overturn dropped its readings or its hook: %+v", v)
	}
	v.settle("turn-judge-overturned") // must not panic
	if len(acted) != 1 {
		t.Errorf("the hook was not called: %v", acted)
	}
}

// The arm label is the pre-filter's own decision, including the unattended
// arm, which a label kept apart from the decision reported as "produced
// nothing".
func TestTheArmIsThePreFiltersOwnDecision(t *testing.T) {
	for _, c := range []struct {
		ev   TurnClaimEvidence
		want string
	}{
		{TurnClaimEvidence{Backgrounded: true}, "background job started"},
		{TurnClaimEvidence{}, "no tools ran"},
		{TurnClaimEvidence{ToolCalls: []string{"search"}, ToolErrors: 1}, "tool errors"},
		{TurnClaimEvidence{ToolCalls: []string{"image/generate"}}, "produced nothing"},
		{TurnClaimEvidence{ToolCalls: []string{"search"}, Unattended: true}, "unattended"},
		{TurnClaimEvidence{ToolCalls: []string{"search"}, Unattended: true, PriorReports: []string{"watch: ISSUE"}}, "unattended"},
		{TurnClaimEvidence{ToolCalls: []string{"search"}, PriorReports: []string{"watch: ISSUE"}}, judgeArmStandingActivity},
		{TurnClaimEvidence{ToolCalls: []string{"search"}}, ""},
	} {
		if got := c.ev.JudgeArm(); got != c.want {
			t.Errorf("JudgeArm = %q, want %q for %+v", got, c.want, c.ev)
		}
		c.ev.Reply = "something"
		if turnClaimWorthJudging(c.ev) != (c.want != "") {
			t.Errorf("the pre-filter and its label disagree for %+v", c.ev)
		}
	}
}

// A turn whose write succeeded is judged. Asked to clear some pending photo
// edits, forget deleted two unrelated memories and reported success; the reply
// "All cleared" was never looked at, because every arm looked for failure.
func TestATurnThatChangedStateIsJudged(t *testing.T) {
	var judged TurnClaimEvidence
	calls := 0
	run := func(caps []Capability) {
		// A fresh model per run: its call counter decides which round calls
		// the tool, and a shared one would make the second run's turn call
		// nothing at all.
		app, _ := withTierStubs(t, "test.changedstate", func(n int) []ToolCall {
			if n == 1 {
				return []ToolCall{{ID: "c1", Name: "forget_thing"}}
			}
			return nil
		})
		calls = 0
		_, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "clear those pending edits"}}, AgentLoopConfig{
			MaxRounds: 4, RouteKey: "test.changedstate",
			Tools: []AgentToolDef{{
				Tool:    Tool{Name: "forget_thing", Caps: caps},
				Handler: func(context.Context, map[string]any) (string, error) { return "Deleted 2 entries", nil },
			}},
			TurnClaimJudge: func(ev TurnClaimEvidence) (TurnClaimVerdict, bool) {
				calls++
				judged = ev
				return TurnClaimVerdict{}, true
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	run([]Capability{CapWrite})
	if calls == 0 || !judged.ChangedState || judged.JudgeArm() != "changed state" {
		t.Errorf("a successful write was not put before the judge: calls=%d arm=%q", calls, judged.JudgeArm())
	}
	run([]Capability{CapRead})
	if calls != 0 {
		t.Errorf("a clean read-only turn should not cost a judge call, got %d", calls)
	}
}

// Global rules and style rules lead the system prompt, global first, ahead of
// the agent's own prompt. Appended, they sat below the persona and every other
// section: the weakest position for rules meant to hold everywhere.
func TestGlobalAndStyleRulesLeadThePrompt(t *testing.T) {
	store := &DBase{Store: kvlite.MemStore()}
	SetPromptOverrideDB(store)
	t.Cleanup(func() { SetPromptOverrideDB(nil) })
	prompts.SetGlobalRules([]prompts.StyleRule{{Text: "Never share customer names."}})
	prompts.SetCustomStyleRules([]prompts.StyleRule{{Text: "Keep replies short."}})

	var sys string
	app, _ := withTierStubs(t, "test.ruleslead", func(int) []ToolCall { return nil })
	capture := func(opts []ChatOption) {
		var c ChatConfig
		for _, o := range opts {
			o(&c)
		}
		sys = c.SystemPrompt
	}
	// The route's tier decides which fake answers; hook both.
	app.LLM.(*tierStubLLM).onOpts = capture
	app.LeadLLM.(*tierStubLLM).onOpts = capture
	if _, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "hi"}}, AgentLoopConfig{
		MaxRounds: 2, RouteKey: "test.ruleslead", SystemPrompt: "You are Wren, a helpful assistant.",
	}); err != nil {
		t.Fatal(err)
	}
	g := strings.Index(sys, "Never share customer names.")
	st := strings.Index(sys, "Keep replies short.")
	persona := strings.Index(sys, "You are Wren")
	if g < 0 || st < 0 || persona < 0 {
		t.Fatalf("a section is missing from the prompt:\n%s", sys)
	}
	if !(g < st && st < persona) {
		t.Errorf("want global rules, then style, then the agent's prompt; got positions %d, %d, %d", g, st, persona)
	}
}

// What is running in the conversation, and what a wake delivers, reach the
// judge. Without them "it'll land here" on the turn carrying the finished song
// was convicted as a job never started, and the correction started it again.
func TestTheJudgeSeesTheConversationsBackgroundWork(t *testing.T) {
	var got TurnClaimEvidence
	stub := &FakeLLM{Turns: []FakeTurn{{Content: "I emailed the summary to the team.", Repeat: true}}}
	app := &AppCore{LLM: stub, LeadLLM: stub}
	_, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "send me the report"}}, AgentLoopConfig{
		MaxRounds: 3,
		BackgroundWork: func() ([]string, string) {
			return []string{"agents run: Lyric & Music Generator"}, "agents run: Lyric & Music Generator"
		},
		TurnClaimJudge: func(ev TurnClaimEvidence) (TurnClaimVerdict, bool) {
			got = ev
			return TurnClaimVerdict{}, true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.RunningHere) != 1 || got.RunningHere[0] != "agents run: Lyric & Music Generator" {
		t.Errorf("the judge was not told what is still running: %+v", got.RunningHere)
	}
	if got.Delivering != "agents run: Lyric & Music Generator" {
		t.Errorf("the judge was not told what this turn delivers: %q", got.Delivering)
	}
}

// The all-clear guard ships in shadow: the judge's finding is counted and the
// reply goes out as written. Turned on, the reply is struck and rewritten,
// with tools withheld so the correction cannot become an action.
func TestAnAllClearReplyIsCountedInShadowAndCorrectedWhenOn(t *testing.T) {
	replyguard.SetStore(guardStore{})
	defer replyguard.SetStore(nil)
	run := func() (*Response, *correctionHooks, *FakeLLM) {
		stub := &FakeLLM{Turns: []FakeTurn{
			{Content: "Quiet on my end, no alerts pending."},
			{Content: "Mostly quiet; firewall-watch flagged a block burst this morning.", Repeat: true},
		}}
		app := &AppCore{LLM: stub, LeadLLM: stub}
		h := &correctionHooks{}
		judged := 0
		look := AgentToolDef{Tool: Tool{Name: "look_into", Description: "Look into an alert."},
			Handler: func(context.Context, map[string]any) (string, error) { return "ok", nil }}
		resp, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "What's going on ?"}}, h.wire(AgentLoopConfig{
			Tools:      []AgentToolDef{look},
			MaxRounds:  6,
			Unattended: true,
			TurnClaimJudge: func(ev TurnClaimEvidence) (TurnClaimVerdict, bool) {
				judged++
				if judged == 1 {
					return TurnClaimVerdict{AllClear: "no alerts pending", Against: "firewall-watch: ISSUE: block burst"}, true
				}
				return TurnClaimVerdict{}, true
			},
		}))
		if err != nil {
			t.Fatal(err)
		}
		if judged == 0 {
			t.Fatal("the judge never ran, so this proves nothing")
		}
		return resp, h, stub
	}
	count := func() (acted, shadowed int) {
		for _, st := range replyguard.Stats() {
			if st.ID == correctionAllClear {
				acted, shadowed = acted+st.Acted, shadowed+st.Shadowed
			}
		}
		return
	}

	resp, h, stub := run()
	if stub.Calls() != 1 || resp.Content != "Quiet on my end, no alerts pending." || len(h.struck) != 0 {
		t.Errorf("in shadow the reply goes out as written: calls=%d reply=%q struck=%v", stub.Calls(), resp.Content, h.struck)
	}
	if a, s := count(); a != 0 || s != 1 {
		t.Errorf("in shadow it counts what it would have done: acted=%d shadowed=%d", a, s)
	}

	if err := replyguard.Put(replyguard.Setting{ID: correctionAllClear, Scope: replyguard.AllTiers, Mode: replyguard.On}); err != nil {
		t.Fatal(err)
	}
	resp, h, stub = run()
	if stub.Calls() != 2 || len(h.struck) != 1 || !strings.Contains(h.struck[0], "block burst") || !h.sawDiag("all-clear-corrected") {
		t.Fatalf("on, it strikes and asks again: calls=%d struck=%v diags=%v", stub.Calls(), h.struck, h.diags)
	}
	if !strings.Contains(resp.Content, "firewall-watch flagged") {
		t.Errorf("the rewrite is what goes out: %q", resp.Content)
	}
	sent := stub.Sent(1)
	note := sent[len(sent)-1].Content
	if !strings.Contains(note, "no alerts pending") || !strings.Contains(note, "block burst") || !strings.Contains(note, "Do not act on it") {
		t.Errorf("the correction quotes both and asks for words, not action: %q", note)
	}
	if n := len(stub.Config(1).Tools); n != 0 {
		t.Errorf("the rewrite is offered no tools: %d", n)
	}
}

// The contradiction guard ships on (the owner skipped shadow): the reply is
// struck and the model asked to check first, with its tools still offered,
// since the lookup it skipped is the remedy. Set to shadow, the finding is
// counted and the reply goes out as written.
func TestAContradictionIsCorrectedByDefaultAndCountedInShadow(t *testing.T) {
	replyguard.SetStore(guardStore{})
	defer replyguard.SetStore(nil)
	run := func() (*Response, *correctionHooks, *FakeLLM) {
		stub := &FakeLLM{Turns: []FakeTurn{
			{Content: "That's a bit early: the new console isn't even out yet."},
			{Content: "You're right, it came out last month.", Repeat: true},
		}}
		app := &AppCore{LLM: stub, LeadLLM: stub}
		h := &correctionHooks{}
		judged := 0
		search := AgentToolDef{Tool: Tool{Name: "web_search", Description: "Search the web."},
			Handler: func(context.Context, map[string]any) (string, error) { return "ok", nil }}
		resp, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "They already hacked the new console."}}, h.wire(AgentLoopConfig{
			Tools:     []AgentToolDef{search},
			MaxRounds: 6,
			TurnClaimJudge: func(ev TurnClaimEvidence) (TurnClaimVerdict, bool) {
				judged++
				if judged == 1 {
					return TurnClaimVerdict{Contradicts: "the new console isn't even out yet", UserSaid: "They already hacked the new console."}, true
				}
				return TurnClaimVerdict{}, true
			},
		}))
		if err != nil {
			t.Fatal(err)
		}
		if judged == 0 {
			t.Fatal("the judge never ran, so this proves nothing")
		}
		return resp, h, stub
	}
	count := func() (acted, shadowed int) {
		for _, st := range replyguard.Stats() {
			if st.ID == correctionContradicts {
				acted, shadowed = acted+st.Acted, shadowed+st.Shadowed
			}
		}
		return
	}

	resp, h, stub := run()
	if stub.Calls() != 2 || len(h.struck) != 1 || !strings.Contains(h.struck[0], "without checking") || !h.sawDiag("contradiction-corrected") {
		t.Fatalf("on, it strikes and asks again: calls=%d struck=%v diags=%v", stub.Calls(), h.struck, h.diags)
	}
	if !strings.Contains(resp.Content, "came out last month") {
		t.Errorf("the second reply is what goes out: %q", resp.Content)
	}
	sent := stub.Sent(1)
	note := sent[len(sent)-1].Content
	if !strings.Contains(note, "isn't even out yet") || !strings.Contains(note, "They already hacked") || !strings.Contains(note, "check it now") {
		t.Errorf("the correction quotes both and asks for the check: %q", note)
	}
	if n := len(stub.Config(1).Tools); n == 0 {
		t.Error("the retry must keep its tools: the lookup is the remedy")
	}
	if a, _ := count(); a != 1 {
		t.Errorf("on, it counts what it did: acted=%d", a)
	}

	if err := replyguard.Put(replyguard.Setting{ID: correctionContradicts, Scope: replyguard.AllTiers, Mode: replyguard.Shadow}); err != nil {
		t.Fatal(err)
	}
	resp, h, stub = run()
	if stub.Calls() != 1 || !strings.Contains(resp.Content, "isn't even out yet") || len(h.struck) != 0 {
		t.Errorf("in shadow the reply goes out as written: calls=%d reply=%q struck=%v", stub.Calls(), resp.Content, h.struck)
	}
	if _, s := count(); s != 1 {
		t.Errorf("in shadow it counts what it would have done: shadowed=%d", s)
	}
	if err := replyguard.Put(replyguard.Setting{ID: correctionContradicts, Scope: replyguard.AllTiers, Mode: replyguard.On}); err != nil {
		t.Fatal(err)
	}
	// The judge is consulted for this question alone when every other
	// finding it makes is turned off.
	for _, id := range []string{correctionUnkeptClaim, correctionMachinery, correctionAllClear} {
		if err := replyguard.Put(replyguard.Setting{ID: id, Scope: replyguard.AllTiers, Mode: replyguard.Off}); err != nil {
			t.Fatal(err)
		}
	}
	if _, h, _ = run(); !h.sawDiag("contradiction-corrected") {
		t.Errorf("with the other findings off, the contradiction is still checked: diags=%v", h.diags)
	}
}

// Every cut that shortens prose or tool output for a model, a log or a page
// lands between characters. Text cut at a byte count split a multi-byte
// character and left half of it behind: a replacement glyph on the page and a
// stray byte in a judge's prompt.
func TestTextCutsKeepWholeCharacters(t *testing.T) {
	text := strings.Repeat("café 東京 \U0001F3DA naïve ", 12)
	for n := 1; n < 90; n++ {
		for name, got := range map[string]string{
			"toolResultExcerpt":      toolResultExcerpt(text, n),
			"truncateMiddle":         truncateMiddle(text, n),
			"truncateForDebug":       truncateForDebug(text, n),
			"clipStageText":          clipStageText(text, n),
			"relevantExcerpt":        relevantExcerpt(text, "nothing alike", n),
			"excerptText":            excerptText(text, n),
			"truncateEvent":          truncateEvent(text, n),
			"readoutLine":            readoutLine(text),
			"readoutLine, no spaces": readoutLine(strings.Repeat("東京x", 60)),
		} {
			if !utf8.ValidString(got) {
				t.Fatalf("%s at %d split a character: %q", name, n, got)
			}
		}
	}
}
