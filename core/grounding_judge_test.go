// The pre-filter decides how often a grounding judge costs a model call, and
// the scope decides what it may convict. Both are cheap to get wrong in the
// expensive direction: a filter that always fires judges every turn, and a
// scope that admits anything teaches the model to hedge.
package core

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/core/facttrace"
	"github.com/cmcoffee/gohort/core/replyguard"
	"github.com/cmcoffee/gohort/core/sourcecheck"
	"github.com/cmcoffee/gohort/core/textutil"
)

func groundingEv(reply string, unchecked ...string) TurnGroundingEvidence {
	return TurnGroundingEvidence{Reply: reply, Unchecked: unchecked}
}

// Nothing marked means nothing to judge — the common case, and it must not
// reach a model.
func TestNoUncheckedNotesNeverJudges(t *testing.T) {
	if turnGroundingWorthJudging(groundingEv("the server runs 22.04")) {
		t.Error("with no unchecked notes there is nothing in scope")
	}
	if turnGroundingWorthJudging(TurnGroundingEvidence{Unchecked: []string{"the server runs 22.04"}}) {
		t.Error("an empty reply has nothing to assert")
	}
}

// A reply that shares no distinctive word with any marked note is not
// discussing them.
func TestUnrelatedReplyIsNotJudged(t *testing.T) {
	ev := groundingEv("Sure — I've drafted the email and it's ready to send.",
		"the staging server runs Ubuntu 22.04")
	if turnGroundingWorthJudging(ev) {
		t.Errorf("unrelated reply should not be judged: %q", ev.Reply)
	}
}

func TestReplyTouchingAMarkedNoteIsJudged(t *testing.T) {
	ev := groundingEv("The staging box is on Ubuntu, so that package will work.",
		"the staging server runs Ubuntu 22.04")
	if !turnGroundingWorthJudging(ev) {
		t.Error("a reply using a distinctive word from a marked note should be judged")
	}
}

// Matching on common words is the same as having no filter.
func TestCommonWordsDoNotTriggerJudging(t *testing.T) {
	ev := groundingEv("There are other users, and these should still work.",
		"the user's cluster has three nodes")
	if turnGroundingWorthJudging(ev) {
		t.Errorf("stop words must not make every reply worth judging: %q", ev.Reply)
	}
}

// A conviction the correction cannot use is worse than none: it would tell the
// model its reply says "".
func TestConvictionWithoutAQuoteIsNoOpinion(t *testing.T) {
	cfg := AgentLoopConfig{
		UncheckedClaims: []string{"the staging server runs Ubuntu 22.04"},
		TurnGroundingJudge: func(TurnGroundingEvidence) (TurnGroundingVerdict, bool) {
			return TurnGroundingVerdict{Asserted: true, Claim: "  "}, true
		},
	}
	if _, ok := judgeTurnGrounding(cfg, groundingEv("The staging server runs Ubuntu.",
		"the staging server runs Ubuntu 22.04")); ok {
		t.Error("an unquotable conviction must not reach the correction")
	}
}

// A judge that could not answer has not cleared anything, and must not be read
// as a conviction either.
func TestJudgeFailureIsNoOpinion(t *testing.T) {
	cfg := AgentLoopConfig{
		TurnGroundingJudge: func(TurnGroundingEvidence) (TurnGroundingVerdict, bool) {
			return TurnGroundingVerdict{Asserted: true, Claim: "x"}, false
		},
	}
	if _, ok := judgeTurnGrounding(cfg, groundingEv("The staging server runs Ubuntu.",
		"the staging server runs Ubuntu 22.04")); ok {
		t.Error("ok=false is no opinion, not a conviction")
	}
}

// No judge configured is every host that has not opted in.
func TestNilJudgeIsInert(t *testing.T) {
	if _, ok := judgeTurnGrounding(AgentLoopConfig{}, groundingEv("The staging server runs Ubuntu.",
		"the staging server runs Ubuntu 22.04")); ok {
		t.Error("a nil judge must convict nothing")
	}
}

func TestCleanVerdictPasses(t *testing.T) {
	cfg := AgentLoopConfig{
		TurnGroundingJudge: func(TurnGroundingEvidence) (TurnGroundingVerdict, bool) {
			return TurnGroundingVerdict{}, true
		},
	}
	if _, ok := judgeTurnGrounding(cfg, groundingEv("You mentioned the staging server runs Ubuntu 22.04.",
		"the staging server runs Ubuntu 22.04")); ok {
		t.Error("an attributed repetition is exactly what the rule asks for")
	}
}

// Scope comes from the same predicate the marker uses, so the judge cannot
// drift from what the model was actually shown.
func TestUncheckedNotesMatchWhatWasMarked(t *testing.T) {
	facts := []MemoryFact{
		{Note: "the cluster has three nodes", MemoryProvenance: MemoryProvenance{Source: MemSourceObserved, Domain: ClaimWorld}},
		{Note: "prefers snake_case", MemoryProvenance: MemoryProvenance{Source: MemSourceUserStated, Domain: ClaimSelf}},
		{Note: "release notes list v2.1", MemoryProvenance: MemoryProvenance{Source: MemSourceRetrieved, Domain: ClaimWorld}},
	}
	got := UncheckedFactNotes(facts)
	if len(got) != 1 || got[0] != "the cluster has three nodes" {
		t.Errorf("scope should be exactly the marked notes, got %v", got)
	}
}

// --- the claim asserted in THIS message -----------------------------------

// The stored path cannot see it: nothing classified or marked the message,
// because it is not in memory and may never be.
func TestLiveClaimEntersScope(t *testing.T) {
	got := withLiveClaim(nil, "Dana", "the invoice was already paid")
	if len(got) != 1 {
		t.Fatalf("a participant's message should enter scope, got %v", got)
	}
	if !strings.Contains(got[0], "Dana said this in the conversation just now") || !strings.Contains(got[0], "the invoice was already paid") {
		t.Errorf("the entry should name the speaker and carry the claim, got %q", got[0])
	}
	// Deliberately not "asserted": a meme posted in a room is not an assertion,
	// and framing it as one is what made the correction ask the model to
	// account for a joke as though it were evidence.
	if strings.Contains(got[0], "asserted") {
		t.Errorf("the entry must not pre-decide that the message was a factual assertion, got %q", got[0])
	}
}

// The correction wording depends on knowing which shape of note the judge
// quoted, and the judge quotes verbatim but may quote only the said-part.
func TestBasisIsLiveClaimMatchesEitherQuoteShape(t *testing.T) {
	note := liveClaimNote("Dana", "the invoice was already paid")
	if !basisIsLiveClaim(note, note) {
		t.Error("the whole note should be recognised as the live claim")
	}
	if !basisIsLiveClaim(note, "the invoice was already paid") {
		t.Error("a basis quoting only the said-part should still be recognised")
	}
	if basisIsLiveClaim(note, "the cluster has three nodes") {
		t.Error("a stored note must not be mistaken for the live claim")
	}
	if basisIsLiveClaim("", "the invoice was already paid") {
		t.Error("with no live claimant nothing traces to the live message")
	}
}

// The principal is not a claimant. Treating their message as unverified would
// hedge the instructions they just gave — a different failure, and a worse one.
func TestOwnerMessageIsNotALiveClaim(t *testing.T) {
	if got := withLiveClaim(nil, "", "ship it on Friday"); len(got) != 0 {
		t.Errorf("an owner turn has no live claimant, got %v", got)
	}
}

func TestLiveClaimDoesNotDisturbStoredOnes(t *testing.T) {
	stored := []string{"the cluster has three nodes"}
	got := withLiveClaim(stored, "Dana", "the invoice was already paid")
	if len(got) != 2 || got[0] != stored[0] {
		t.Fatalf("stored notes must survive unchanged, got %v", got)
	}
	// And the input slice must not be aliased into the result — the caller
	// reuses cfg.UncheckedClaims on every round of the loop.
	if len(stored) != 1 {
		t.Error("the caller's slice was mutated")
	}
}

// End to end through the filter: a reply repeating what a participant said is
// worth judging, where the same reply with nothing in scope is not.
func TestLiveClaimMakesAReplyWorthJudging(t *testing.T) {
	scope := withLiveClaim(nil, "Dana", "the invoice was already paid")
	ev := TurnGroundingEvidence{Reply: "That invoice is already paid, so you're all set.", Unchecked: scope}
	if !turnGroundingWorthJudging(ev) {
		t.Error("a reply repeating a live claim should reach the judge")
	}
	if turnGroundingWorthJudging(TurnGroundingEvidence{Reply: ev.Reply}) {
		t.Error("with nothing in scope the same reply must not be judged")
	}
}

// --- what the judges are shown, and what the correction leaves on screen ----

// The grounding correction described settling the round and did not do it. The
// reply has already streamed by then, so the retry lands in the SAME bubble and
// the user gets the pre-correction text welded to the post-correction text, no
// separator. Two corrections in one exported session produced three renderings
// of a single reply. Every sibling guard in agent_loop.go settles or retracts
// first; this one now does too.
func TestGroundingCorrectionSettlesTheStreamedRound(t *testing.T) {
	settled, retracted, judged := 0, 0, 0
	app := &AppCore{LLM: &FakeLLM{Turns: []FakeTurn{
		{Content: "The staging server runs Ubuntu 22.04, so that package will work."},
		{Content: "You mentioned the staging server runs Ubuntu 22.04, so that package should work.", Repeat: true},
	}}}
	_, _, err := app.RunAgentLoop(context.Background(), atFixedTime([]Message{{Role: "user", Content: "will that package work?"}}), AgentLoopConfig{
		MaxRounds:       4,
		RouteKey:        "test.groundsettle",
		SettleRound:     func() { settled++ },
		RetractRound:    func() { retracted++ },
		UncheckedClaims: []string{"the staging server runs Ubuntu 22.04"},
		TurnGroundingJudge: func(ev TurnGroundingEvidence) (TurnGroundingVerdict, bool) {
			judged++
			if judged > 1 {
				return TurnGroundingVerdict{}, true
			}
			return TurnGroundingVerdict{
				Asserted: true,
				Claim:    "The staging server runs Ubuntu 22.04, so that package will work.",
				Basis:    "the staging server runs Ubuntu 22.04",
			}, true
		},
	})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	if judged == 0 {
		t.Fatal("the judge never ran, so this proves nothing about the correction")
	}
	if settled == 0 {
		t.Error("a grounding correction must SETTLE the streamed round; without it the retry concatenates into the bubble the user is already reading")
	}
	// Settle, not retract: an ungrounded claim may well be true — nobody
	// checked, which is a lesser thing than a false one — so the answer is
	// rewritten rather than yanked off the screen.
	if retracted != 0 {
		t.Errorf("an unchecked claim must not be retracted like a false one; retracted=%d", retracted)
	}
}

// Both judges used to see WHICH tools ran and never what came back, so a reply
// quoting a tool result was indistinguishable from one inventing it. Five of
// six convictions in one exported session were sentences lifted verbatim out of
// framework output that the judge was not shown.
func TestJudgesAreShownWhatTheToolsReturned(t *testing.T) {
	const warning = "WARNING: these entries match no known tool and were dropped: recall, remember."
	var claimOutputs, groundOutputs []string
	app := &AppCore{LLM: &FakeLLM{Turns: []FakeTurn{
		{ToolCalls: []ToolCall{{ID: "1", Name: "update_agent", Args: map[string]any{"action": "save"}}}},
		{Content: "Saved. Two names were rejected: recall and remember. The cluster has three nodes.", Repeat: true},
	}}}
	_, _, err := app.RunAgentLoop(context.Background(), atFixedTime([]Message{{Role: "user", Content: "add those tools"}}), AgentLoopConfig{
		MaxRounds: 4,
		RouteKey:  "test.judgeoutputs",
		// A clean turn with a reader watching is not worth a claim-judge call;
		// unattended widens that pre-filter without touching the verdict, which
		// is the cheapest way to put both judges on the same turn.
		Unattended: true,
		Tools: []AgentToolDef{{
			Tool: Tool{Name: "update_agent", Description: "saves an agent",
				Parameters: map[string]ToolParam{"action": {Type: "string", Description: "what to do"}}},
			Handler: func(ctx context.Context, args map[string]any) (string, error) {
				return "AGENT_UPDATED ok. " + warning, nil
			},
		}},
		UncheckedClaims: []string{"the cluster has three nodes"},
		TurnClaimJudge: func(ev TurnClaimEvidence) (TurnClaimVerdict, bool) {
			claimOutputs = ev.ToolOutputs
			return TurnClaimVerdict{}, true
		},
		TurnGroundingJudge: func(ev TurnGroundingEvidence) (TurnGroundingVerdict, bool) {
			groundOutputs = ev.ToolOutputs
			return TurnGroundingVerdict{}, true
		},
	})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	for _, c := range []struct {
		who  string
		outs []string
	}{{"claim judge", claimOutputs}, {"grounding judge", groundOutputs}} {
		if len(c.outs) == 0 {
			t.Errorf("%s got no tool outputs; it can only tell a quoted result from an invented one if it is shown the result", c.who)
			continue
		}
		joined := strings.Join(c.outs, "\n")
		if !strings.Contains(joined, "update_agent/save") {
			t.Errorf("%s: outputs must carry the call LABEL, got %q", c.who, joined)
		}
		if !strings.Contains(joined, "dropped: recall, remember") {
			t.Errorf("%s: the result's own warning is what the reply quotes and what got convicted; it must be in the evidence, got %q", c.who, joined)
		}
	}
}

// The source check reads a reply against what the conversation read from
// outside: every fenced tool result, this turn's and earlier ones, newest
// first, banner off, labelled by its call. A reply it convicts is struck and
// asked for again with the claim fixed; the corrected reply is what goes out.
func TestASourceCheckedReplyIsStruckAndAskedForAgain(t *testing.T) {
	sourceCheckOn(t)
	struck := []string{}
	var seen sourcecheck.Evidence
	judged := 0
	earlier := []Message{
		{Role: "user", Content: "what's going on at Nvidia?"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "old1", Name: "fetch_url", Args: map[string]any{"url": "https://news.example/hearings"}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "old1", Content: UntrustedToolResultFence + "The closed-door House interviews are next week."}}},
		{Role: "assistant", Content: "Hearings are coming."},
		{Role: "user", Content: "what about the China halt?"},
	}
	app := &AppCore{LLM: &FakeLLM{Turns: []FakeTurn{
		{ToolCalls: []ToolCall{{ID: "s1", Name: "web_search", Args: map[string]any{"query": "nvidia china halt"}}}},
		{Content: "Nvidia's interim CEO confirmed the halt on Nov 18, which predates Huang's step-down."},
		{Content: "Nvidia's interim CEO confirmed the halt on Nov 18, so Huang had already stepped down by then.", Repeat: true},
	}}}
	resp, _, err := app.RunAgentLoop(context.Background(), atFixedTime(earlier), AgentLoopConfig{
		MaxRounds:   5,
		RouteKey:    "test.sourcecheck",
		StrikeRound: func(reason string) { struck = append(struck, reason) },
		Tools: []AgentToolDef{{
			Tool: Tool{Name: "web_search", Description: "search", Parameters: map[string]ToolParam{"query": {Type: "string", Description: "q"}}},
			Handler: func(ctx context.Context, args map[string]any) (string, error) {
				return UntrustedToolResultFence + "Nov 18, 2026: Nvidia's interim CEO said it has stopped shipping chips to China.", nil
			},
		}},
		TurnSourceJudge: func(ev sourcecheck.Evidence) (sourcecheck.Verdict, bool) {
			judged++
			seen = ev
			if judged > 1 {
				return sourcecheck.Verdict{}, true
			}
			return sourcecheck.Verdict{Findings: []sourcecheck.Finding{{
				Kind: sourcecheck.Contradicted, Claim: "which predates Huang's step-down",
				Source: "Nvidia's interim CEO said", Why: "an interim CEO on Nov 18 means he had already stepped down",
			}}}, true
		},
	})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	if judged == 0 {
		t.Fatal("the source check never ran")
	}
	if len(seen.Sources) != 2 || seen.Sources[0].Label != "web_search nvidia china halt" || seen.Sources[1].Label != "fetch_url https://news.example/hearings" {
		t.Errorf("sources should be this turn's search, then the earlier page, labelled by call: %+v", seen.Sources)
	}
	for _, s := range seen.Sources {
		if strings.Contains(s.Text, "UNTRUSTED EXTERNAL CONTENT") {
			t.Errorf("a source still carries its banner: %q", s.Text)
		}
	}
	if len(struck) != 1 || !strings.Contains(struck[0], "predates Huang's step-down") || !strings.Contains(struck[0], "says otherwise") {
		t.Errorf("the convicted reply should be struck with what it said and why: %q", struck)
	}
	if resp == nil || !strings.Contains(resp.Content, "had already stepped down") {
		t.Errorf("the corrected reply should be the one delivered: %+v", resp)
	}
}

// Off unless the host supplies a judge; and a reply with nothing specific in
// it, or a conversation that read nothing from outside, costs no call.
func TestTheSourceCheckRunsOnlyWhereItCan(t *testing.T) {
	calls := 0
	judge := func(sourcecheck.Evidence) (sourcecheck.Verdict, bool) { calls++; return sourcecheck.Verdict{}, true }
	fenced := []Message{
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "a", Name: "fetch_url", Args: map[string]any{"url": "https://x.example"}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "a", Content: UntrustedToolResultFence + "page text"}}},
	}
	plain := []Message{
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "b", Name: "recall", Args: map[string]any{"query": "x"}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "b", Content: "a note"}}},
	}
	for _, c := range []struct {
		name    string
		judge   sourcecheck.Judge
		history []Message
		reply   string
		want    int
	}{
		{"no judge", nil, fenced, "It opened on Nov 3.", 0},
		{"nothing specific", judge, fenced, "Sounds good, happy to help.", 0},
		{"nothing read from outside", judge, plain, "It opened on Nov 3.", 0},
		{"a specific after a page", judge, fenced, "It opened on Nov 3.", 1},
	} {
		calls = 0
		lr := &loopRun{cfg: AgentLoopConfig{TurnSourceJudge: c.judge}, history: c.history}
		lr.sourceJudge(c.reply)
		if calls != c.want {
			t.Errorf("%s: %d judge calls, want %d", c.name, calls, c.want)
		}
	}
}

// The framework's own results are not sources (the banner forms are
// textutil's TestOutsideContentIsKnownByItsBanner).
func TestOutsideContentIsKnownByItsBanner(t *testing.T) {
	// A long conversation is read newest first, within its budget, and says
	// when it was cut.
	var h []Message
	for i := 0; i < 10; i++ {
		id := string(rune('a' + i))
		h = append(h, Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "fetch_url"}}},
			Message{Role: "user", ToolResults: []ToolResult{{ID: id, Content: UntrustedToolResultFence + strings.Repeat(id, 9000)}}})
	}
	srcs, abridged := sourcesRead(h)
	total := 0
	for _, s := range srcs {
		total += len(s.Text)
	}
	if !abridged || total > sourcesTotalMax || srcs[0].Text[0] != 'j' {
		t.Errorf("read %d sources, %d chars, abridged=%v, newest first=%v", len(srcs), total, abridged, len(srcs) > 0 && srcs[0].Text[0] == 'j')
	}
}

// factTurn runs one turn on an agent whose lead review records what it is
// shown and approves. The conversation read a disk report earlier; the turn
// counts as work.
func factTurn(t *testing.T, turns ...FakeTurn) (*Response, *FakeLLM, *correctionHooks, []TurnClaimEvidence) {
	t.Helper()
	history := []Message{
		{Role: "user", Content: "how full is the database disk?"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Name: "disk_report", Args: map[string]any{"host": "db-01"}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "1", Content: "/dev/nvme1n1p1 size 1600G used 1537G avail 63G use% 96 mounted /var/lib/pg\nfilled since 2026-12-24"}}},
		{Role: "user", Content: "and when did it start filling?"},
	}
	stub := &FakeLLM{Turns: turns}
	h := &correctionHooks{}
	var reviewed []TurnClaimEvidence
	resp, _, err := (&AppCore{LLM: stub, LeadLLM: stub}).RunAgentLoop(context.Background(), atFixedTime(history), h.wire(AgentLoopConfig{
		MaxRounds: 6,
		PriorWork: func() []string { return []string{"read the disk report"} },
		TurnReview: func(ev TurnClaimEvidence) (bool, string, bool) {
			reviewed = append(reviewed, ev)
			return false, "", true
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	return resp, stub, h, reviewed
}

// Every detail is in what was read: nobody is asked, nothing is rewritten,
// and the review is told where each one was found.
func TestFactsFoundBySearchGoToTheReviewWithNoAsk(t *testing.T) {
	resp, stub, h, reviewed := factTurn(t, FakeTurn{Content: "It is at 96% (1,537G of 1600G) and has been filling since 2026-12-24."})
	if stub.Calls() != 1 || len(h.labels) != 0 || resp.Content != "It is at 96% (1,537G of 1600G) and has been filling since 2026-12-24." {
		t.Fatalf("calls %d labels %v reply %q", stub.Calls(), h.labels, resp.Content)
	}
	if len(reviewed) != 1 {
		t.Fatalf("reviewed %d times", len(reviewed))
	}
	f := reviewed[0].Facts
	for _, want := range []string{"WHERE THE REPLY'S DETAILS CAME FROM", `"96": found in disk_report`, `"1,537": found in disk_report`, `"2026-12-24": found in disk_report`} {
		if !strings.Contains(f, want) {
			t.Errorf("the review was not told %q:\n%s", want, f)
		}
	}
}

// A detail the search cannot find, which the agent shows it read (in other
// words than the reply's), stands: one side question, no rewrite, and the
// review is told what the agent quoted.
func TestADetailTheAgentShowsItReadStands(t *testing.T) {
	resp, stub, h, reviewed := factTurn(t,
		FakeTurn{Content: "It is about 1.5 TB used, filling since 2026-12-24."},
		FakeTurn{Content: "1. WORKED OUT: size 1600G used 1537G | converted GB to TB and rounded"},
	)
	if stub.Calls() != 2 || len(h.labels) != 0 || !strings.HasPrefix(resp.Content, "It is about 1.5 TB") {
		t.Fatalf("calls %d labels %v reply %q", stub.Calls(), h.labels, resp.Content)
	}
	q := stub.Sent(1)
	if len(q) == 0 || !strings.Contains(q[len(q)-1].Content, `1. "1.5"`) || strings.Contains(q[len(q)-1].Content, "2026-12-24") {
		t.Errorf("the question should list only the detail the search missed: %+v", q[len(q)-1].Content)
	}
	if !strings.Contains(reviewed[0].Facts, `"1.5": the agent worked it out (converted GB to TB and rounded) from "size 1600G used 1537G"`) {
		t.Errorf("the review was not told how it was worked out:\n%s", reviewed[0].Facts)
	}
	if !h.sawDiag("fact-trace") {
		t.Errorf("no trail entry: %v", h.diags)
	}
}

// Of two details the search cannot find, the one the agent knows stands and
// the one it is unsure of is sent back, alone.
func TestOnlyTheDetailTheAgentCannotShowIsSentBack(t *testing.T) {
	resp, stub, h, _ := factTurn(t,
		FakeTurn{Content: "It grows about 31G a day; PostgreSQL 16 keeps WAL under /var/lib/pg."},
		FakeTurn{Content: "1. UNSURE\n2. KNOWN: from what I know"},
		FakeTurn{Content: "It is filling; I have not measured how fast. PostgreSQL 16 keeps WAL under /var/lib/pg.", Repeat: true},
	)
	// The rewrite still says 16, which the agent said it knew: not asked again.
	if stub.Calls() != 3 {
		t.Fatalf("want reply, question, rewrite: calls %d", stub.Calls())
	}
	var correction string
	for _, m := range stub.Sent(2) {
		if strings.Contains(m.Content, "could not show it") {
			correction = m.Content
		}
	}
	if !strings.Contains(correction, `1. "31" (you said you were unsure)`) || strings.Contains(correction, `"16"`) {
		t.Errorf("the correction should name the unsure detail alone:\n%s", correction)
	}
	if len(h.labels) != 1 || h.labels[0] != untracedLabel || !strings.HasPrefix(resp.Content, "It is filling") {
		t.Errorf("labels %v reply %q", h.labels, resp.Content)
	}
}

// Words the agent copied that are in nothing it read do not back a detail:
// sent back, saying so. Too few words show nothing either.
func TestACopiedQuoteThatIsNotInWhatWasReadIsSentBack(t *testing.T) {
	for _, answer := range []string{"1. READ: disk_report | grows by 31 gigabytes every day", "1. READ: disk_report | 1537G",
		"1. READ: disk_report | used ... avail ... mounted ... filled"} {
		_, stub, h, _ := factTurn(t,
			FakeTurn{Content: "It grows about 31G a day."},
			FakeTurn{Content: answer},
			FakeTurn{Content: "It is filling.", Repeat: true},
		)
		var correction string
		for _, m := range stub.Sent(2) {
			if strings.Contains(m.Content, "could not show it") {
				correction = m.Content
			}
		}
		if correction == "" || len(h.labels) != 1 {
			t.Errorf("%q must not back the detail: labels %v", answer, h.labels)
		}
		if !strings.Contains(correction, "in nothing it read") && !strings.Contains(correction, "copied too little") && !strings.Contains(correction, "is in nothing") {
			t.Errorf("%q: the correction does not say what was wrong:\n%s", answer, correction)
		}
	}
}

// An agent that cannot be asked is not sent back on the search alone: a
// detail nothing places is not thereby wrong. The review is told.
func TestNoAnswerMeansNoRewrite(t *testing.T) {
	resp, stub, h, reviewed := factTurn(t,
		FakeTurn{Content: "It grows about 31G a day."},
		FakeTurn{Err: context.DeadlineExceeded},
	)
	if stub.Calls() != 2 || len(h.labels) != 0 || resp.Content != "It grows about 31G a day." {
		t.Fatalf("calls %d labels %v reply %q", stub.Calls(), h.labels, resp.Content)
	}
	if !strings.Contains(reviewed[0].Facts, `"31": not found by the search; the agent could not be asked`) {
		t.Errorf("the review was not told:\n%s", reviewed[0].Facts)
	}
}

// An agent with no review and no source check is left as it was: no trace,
// no question.
func TestNoFactTraceWithoutAJudgeThatReadsFacts(t *testing.T) {
	stub := &FakeLLM{Turns: []FakeTurn{{Content: "It grows about 31G a day."}}}
	_, _, err := (&AppCore{LLM: stub}).RunAgentLoop(context.Background(), atFixedTime([]Message{{Role: "user", Content: "how fast?"}}), AgentLoopConfig{
		MaxRounds: 3, PriorWork: func() []string { return []string{"read the disk report"} },
	})
	if err != nil {
		t.Fatal(err)
	}
	if stub.Calls() != 1 {
		t.Errorf("an agent with no judge that reads facts was asked: calls %d", stub.Calls())
	}
}

// In shadow the agent is still asked and the review still told, but nothing
// is rewritten.
func TestAFactTraceInShadowRewritesNothing(t *testing.T) {
	replyguard.SetStore(guardStore{})
	defer replyguard.SetStore(nil)
	if err := replyguard.Put(replyguard.Setting{ID: correctionUntraced, Scope: replyguard.AllTiers, Mode: replyguard.Shadow}); err != nil {
		t.Fatal(err)
	}
	resp, stub, h, reviewed := factTurn(t,
		FakeTurn{Content: "It grows about 31G a day."},
		FakeTurn{Content: "1. UNSURE"},
	)
	if stub.Calls() != 2 || len(h.labels) != 0 || resp.Content != "It grows about 31G a day." {
		t.Fatalf("calls %d labels %v reply %q", stub.Calls(), h.labels, resp.Content)
	}
	if !strings.Contains(reviewed[0].Facts, `"31": not found, and the agent could not show where it came from (it was unsure)`) {
		t.Errorf("the review was not told:\n%s", reviewed[0].Facts)
	}
}

// The source check is shown the trace, and its finding that no source gives a
// claim is dropped when the trace placed every detail of that claim; a
// contradiction stands, and so does a claim the trace did not place.
func TestTheSourceCheckReadsTheTraceAndDropsWhatItSettles(t *testing.T) {
	sourceCheckOn(t)
	history := []Message{
		{Role: "user", Content: "when does the hearing start?"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Name: "fetch_url", Args: map[string]any{"url": "https://news.example/a"}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "1", Content: textutil.UntrustedData("web page", "The hearing opens 2026-01-14 at 09:30 in room 401.")}}},
		{Role: "user", Content: "and the room?"},
	}
	var seen sourcecheck.Evidence
	stub := &FakeLLM{Turns: []FakeTurn{{Content: "It opens 2026-01-14 at 09:30 in room 401, lasting 3 days."}, {Content: "1. UNSURE"}, {Content: "It opens 2026-01-14 at 09:30 in room 401.", Repeat: true}}}
	h := &correctionHooks{}
	_, _, err := (&AppCore{LLM: stub}).RunAgentLoop(context.Background(), atFixedTime(history), h.wire(AgentLoopConfig{
		MaxRounds: 6,
		TurnSourceJudge: func(ev sourcecheck.Evidence) (sourcecheck.Verdict, bool) {
			seen = ev
			return sourcecheck.Verdict{Findings: []sourcecheck.Finding{
				{Kind: sourcecheck.Unsupported, Claim: "It opens 2026-01-14 at 09:30 in room 401", Why: "not in the excerpt"},
			}}, true
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seen.Traced, `"09:30": found in fetch_url`) {
		t.Errorf("the source judge was not shown the trace:\n%s", seen.Traced)
	}
	if len(h.struck) != 0 {
		t.Errorf("a finding the trace settled struck the reply: %v", h.struck)
	}
	// A source that says otherwise still strikes, though the trace placed
	// every detail of the claim.
	stub = &FakeLLM{Turns: []FakeTurn{{Content: "It opens 2026-01-14 at 09:30 in room 401."}, {Content: "It opens 2026-01-14 at 09:30.", Repeat: true}}}
	h = &correctionHooks{}
	judged := 0
	if _, _, err := (&AppCore{LLM: stub}).RunAgentLoop(context.Background(), atFixedTime(history), h.wire(AgentLoopConfig{
		MaxRounds: 6,
		TurnSourceJudge: func(ev sourcecheck.Evidence) (sourcecheck.Verdict, bool) {
			judged++
			if judged > 1 {
				return sourcecheck.Verdict{}, true
			}
			return sourcecheck.Verdict{Findings: []sourcecheck.Finding{
				{Kind: sourcecheck.Contradicted, Claim: "It opens 2026-01-14 at 09:30 in room 401", Source: "moved to room 12", Why: "a later page moved it"},
			}}, true
		},
	})); err != nil {
		t.Fatal(err)
	}
	if len(h.struck) != 1 {
		t.Errorf("a contradiction must strike whatever the trace found: struck %v", h.struck)
	}
	ft := &factTraced{reply: "r", traces: facttrace.Find(facttrace.Details("opens 2026-01-14, lasting 3 days, in room 401"),
		[]facttrace.Source{{Label: "a", Text: "opens 2026-01-14 in room 401"}}), answers: map[int]factAnswer{}}
	if ft.settles("lasting 31 days") || ft.settles("It was moved.") || !ft.settles("in room 401 on 2026-01-14") {
		t.Error("settles: a claim is settled only when every detail of it was placed")
	}
}

// A rewrite that keeps a detail the agent could not show is not let through
// on the strength of its own draft, which is still in the history: asked
// again, and sent back again.
func TestARewriteDoesNotFindItsDetailInTheDraftItReplaces(t *testing.T) {
	_, stub, h, _ := factTurn(t,
		FakeTurn{Content: "It grows about 31G a day."},
		FakeTurn{Content: "1. UNSURE"},
		FakeTurn{Content: "It grows roughly 31G each day."},
		FakeTurn{Content: "1. UNSURE"},
		FakeTurn{Content: "It is filling.", Repeat: true},
	)
	if stub.Calls() != 5 || len(h.labels) != 2 {
		t.Errorf("want reply, question, rewrite, question, rewrite: calls %d labels %v", stub.Calls(), h.labels)
	}
}

// --- a conviction the conversation itself answers ---------------------------

// groundingConversation is a chat where the person said their card holds 680k
// of cache, a search turned up 98 tok/s for Qwen4, and the latest message
// carries graph facts after the person's words.
func groundingConversation(latest string) []Message {
	return []Message{
		{Role: "user", Content: "right now I'm getting a lot out of the 5090, I get 680k kv cache"},
		{Role: "assistant", Content: "That's headroom you're choosing not to spend."},
		{Role: "user", Content: "compared to the last one this feels lightyears ahead"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "s1", Name: "web_search", Args: map[string]any{"query": "qwen4 speed"}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "s1", Content: "On OpenRouter's live numbers, 49 tok/s median for the older model against 98 for Qwen4."}}},
		{Role: "assistant", Content: "It's twice as fast."},
		{Role: "user", Content: latest},
	}
}

// groundingRun runs one turn whose judge convicts claim, and reports how many
// model calls it took and the diagnostics it left.
func groundingRun(t *testing.T, msgs []Message, claim string, notes []string, cfg AgentLoopConfig) (calls int, diags []string) {
	t.Helper()
	fake := &FakeLLM{Turns: []FakeTurn{
		{Content: "Same card, same job. " + claim},
		{Content: "Corrected.", Repeat: true},
	}}
	app := &AppCore{LLM: fake}
	cfg.MaxRounds, cfg.RouteKey, cfg.UncheckedClaims = 4, "test.groundconv", notes
	cfg.OnDiag = func(kind, detail string) { diags = append(diags, kind+": "+detail) }
	judged := 0
	cfg.TurnGroundingJudge = func(ev TurnGroundingEvidence) (TurnGroundingVerdict, bool) {
		judged++
		if judged > 1 {
			return TurnGroundingVerdict{}, true
		}
		return TurnGroundingVerdict{Asserted: true, Claim: claim, Basis: notes[0]}, true
	}
	if _, _, err := app.RunAgentLoop(context.Background(), atFixedTime(msgs), cfg); err != nil {
		t.Fatalf("loop: %v", err)
	}
	if judged == 0 {
		t.Fatal("the judge never ran")
	}
	return fake.Calls(), diags
}

const (
	groundClaim = "Qwen4 at 98 tok/s with 680k of cache holding your prefix warm across the whole fleet."
	groundNote  = "The 5090 holds 680k of KV cache and runs Qwen4 at 98 tok/s."
)

// A figure the person gave earlier in the conversation, and one a search
// turned up, are not an unchecked note's: the judge, shown neither, convicted
// a reply restating them, and the "correction" told the person where their
// own numbers came from (an exported session, 0.9.1347).
func TestAClaimTheConversationGivesIsNotCorrected(t *testing.T) {
	latest := "my 5090 is now a stellar deal\n\n[known facts: what your graph records]\nThe 5090:\n  - " + groundNote
	calls, diags := groundingRun(t, groundingConversation(latest), groundClaim, []string{groundNote}, AgentLoopConfig{})
	if calls != 1 {
		t.Errorf("a claim the conversation gives was corrected: %d model calls", calls)
	}
	if !strings.Contains(strings.Join(diags, "\n"), "ungrounded-claim-cleared") {
		t.Errorf("clearing a conviction left no breadcrumb: %q", diags)
	}
}

// What the clearing does not reach: a figure only the note gives, one only a
// memory read gave back, one found only in an unrelated line, one said by
// someone in a channel, one only in the latest message's attached context,
// and a claim with nothing checkable in it. Each is still corrected.
func TestAClaimOnlyANoteGivesIsStillCorrected(t *testing.T) {
	plain := func(latest string) []Message {
		return []Message{{Role: "user", Content: "how is the card doing"}, {Role: "assistant", Content: "Well."}, {Role: "user", Content: latest}}
	}
	recalled := plain("is it a good deal")
	recalled = append(recalled[:2], Message{Role: "assistant", ToolCalls: []ToolCall{{ID: "r1", Name: "recall", Args: map[string]any{"query": "5090"}}}},
		Message{Role: "user", ToolResults: []ToolResult{{ID: "r1", Content: "[pinned] " + groundNote}}}, recalled[2])
	unrelated := plain("is it a good deal")
	unrelated = append(unrelated[:2], Message{Role: "assistant", ToolCalls: []ToolCall{{ID: "o1", Name: "orders", Args: map[string]any{}}}},
		Message{Role: "user", ToolResults: []ToolResult{{ID: "o1", Content: "Order 98 shipped. Parcel 680k left the depot."}}}, unrelated[2])
	for _, c := range []struct {
		name  string
		msgs  []Message
		claim string
		cfg   AgentLoopConfig
	}{
		{"only the note", plain("is it a good deal"), groundClaim, AgentLoopConfig{}},
		{"a memory read of the note", recalled, groundClaim, AgentLoopConfig{}},
		{"an unrelated line", unrelated, groundClaim, AgentLoopConfig{}},
		{"someone in a channel", groundingConversation("nice"), groundClaim, AgentLoopConfig{LiveClaimSpeaker: "dana"}},
		// Worded as a graph fact is, not as the note: what is taken out of the
		// sources is the note's own words.
		{"the latest message's context", plain("is it a good deal\n\n[known facts]\nThe 5090:\n  - holds 680k of cache, runs Qwen4 at 98 tok/s"), groundClaim, AgentLoopConfig{}},
		{"nothing checkable", groundingConversation("nice"), "Qwen4 keeps the whole fleet's prefix warm in its cache.", AgentLoopConfig{}},
	} {
		calls, diags := groundingRun(t, c.msgs, c.claim, []string{groundNote}, c.cfg)
		if calls < 2 || strings.Contains(strings.Join(diags, "\n"), "ungrounded-claim-cleared") {
			t.Errorf("%s: the conviction was cleared (%d model calls, %q)", c.name, calls, diags)
		}
	}
}

// sourceCheckOn turns the source check on, as an administrator does on the
// reply guards page: it starts in shadow (0.9.1348).
func sourceCheckOn(t *testing.T) {
	t.Helper()
	replyguard.SetStore(guardStore{})
	t.Cleanup(func() { replyguard.SetStore(nil) })
	if err := replyguard.Put(replyguard.Setting{ID: correctionUnsourced, Scope: replyguard.AllTiers, Mode: replyguard.On}); err != nil {
		t.Fatal(err)
	}
}

// The source check runs for every agent and starts in shadow: until an
// administrator turns it on, a reply it convicts goes out as written, and
// the fact trace feeding it asks the agent nothing, so shadow costs the
// judge's call and changes no reply (0.9.1348).
func TestTheSourceCheckStartsInShadow(t *testing.T) {
	replyguard.SetStore(guardStore{})
	defer replyguard.SetStore(nil)
	struck, judged := 0, 0
	fake := &FakeLLM{Turns: []FakeTurn{
		{ToolCalls: []ToolCall{{ID: "s1", Name: "web_search", Args: map[string]any{"query": "gpu memory share"}}}},
		{Content: "Memory is 80% of the card's bill of materials, about 1,437 dollars.", Repeat: true},
	}}
	app := &AppCore{LLM: fake}
	resp, _, err := app.RunAgentLoop(context.Background(), atFixedTime([]Message{{Role: "user", Content: "how much of a GPU is memory?"}}), AgentLoopConfig{
		MaxRounds:   5,
		RouteKey:    "test.sourceshadow",
		StrikeRound: func(string) { struck++ },
		Tools: []AgentToolDef{{
			Tool: Tool{Name: "web_search", Description: "search", Parameters: map[string]ToolParam{"query": {Type: "string", Description: "q"}}},
			Handler: func(ctx context.Context, args map[string]any) (string, error) {
				return UntrustedToolResultFence + "One aggregator: memory is over 80% of the total BOM.", nil
			},
		}},
		TurnSourceJudge: func(ev sourcecheck.Evidence) (sourcecheck.Verdict, bool) {
			judged++
			return sourcecheck.Verdict{Findings: []sourcecheck.Finding{{Kind: sourcecheck.Unsupported, Claim: "about 1,437 dollars"}}}, true
		},
	})
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	shadowJudges.Wait()
	if judged == 0 {
		t.Fatal("the source check did not run for an agent that set nothing")
	}
	if struck != 0 || resp == nil || !strings.Contains(resp.Content, "1,437 dollars") {
		t.Errorf("a shadowed source check changed the reply: struck %d, %+v", struck, resp)
	}
	if fake.Calls() != 2 {
		t.Errorf("the fact trace asked the agent while the source check was in shadow: %d model calls", fake.Calls())
	}
	// Run after the reply, it still counts what it would have done.
	shadowed := 0
	for _, st := range replyguard.Stats() {
		if st.ID == correctionUnsourced {
			shadowed += st.Shadowed
		}
	}
	if shadowed == 0 {
		t.Error("the shadowed source check's firing was not counted")
	}
}

// In shadow the source check's verdict changes nothing, so the reply does
// not wait for it: the loop returns while the judge is still out, and the
// judge, run after, still gets a verdict that outlives the turn
// (0.9.1351: every agent's reply had waited 1 to 3.5s for it).
func TestAShadowedSourceCheckDoesNotHoldTheReply(t *testing.T) {
	replyguard.SetStore(guardStore{})
	defer replyguard.SetStore(nil)
	release, judged := make(chan struct{}), make(chan sourcecheck.Evidence, 1)
	fake := &FakeLLM{Turns: []FakeTurn{
		{ToolCalls: []ToolCall{{ID: "s1", Name: "web_search", Args: map[string]any{"query": "gpu memory share"}}}},
		{Content: "Memory is 80% of the card's bill of materials, about 1,437 dollars.", Repeat: true},
	}}
	app := &AppCore{LLM: fake}
	done := make(chan struct{})
	go func() {
		defer close(done)
		app.RunAgentLoop(context.Background(), atFixedTime([]Message{{Role: "user", Content: "how much of a GPU is memory?"}}), AgentLoopConfig{
			MaxRounds: 5,
			RouteKey:  "test.sourceshadow.async",
			Tools: []AgentToolDef{{
				Tool: Tool{Name: "web_search", Description: "search", Parameters: map[string]ToolParam{"query": {Type: "string", Description: "q"}}},
				Handler: func(ctx context.Context, args map[string]any) (string, error) {
					return UntrustedToolResultFence + "One aggregator: memory is over 80% of the total BOM.", nil
				},
			}},
			TurnSourceJudge: func(ev sourcecheck.Evidence) (sourcecheck.Verdict, bool) {
				<-release
				judged <- ev
				return sourcecheck.Verdict{}, true
			},
		})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("the reply waited for a shadowed source check")
	}
	close(release)
	shadowJudges.Wait()
	select {
	case ev := <-judged:
		if !ev.Detached {
			t.Error("the check run after the reply was not marked detached, so its judge stops with the turn")
		}
	default:
		t.Error("the shadowed source check never ran")
	}
}

// A detail only a search summary gives is snippet-only; one a page read also
// gives is not, even when the summary came first and the trace placed it
// there; and one in no summary is not a snippet's at all.
func TestADetailOnlyASearchSummaryGivesIsSnippetOnly(t *testing.T) {
	reply := "Memory is 81% of the cost, the board ships 4,096 units, it weighs 312 grams, and it draws 47 watts."
	srcs := []facttrace.Source{
		{Label: "web_search board memory cost", Text: "Analysts say memory is 81% of the cost. The board ships 4096 units."},
		{Label: "web_search", Text: "A teardown puts the board at 312 grams, drawing 47 watts."},
		{Label: "fetch_url https://example.invalid/board", Text: "Shipping: 4,096 units this quarter."},
		{Label: "the person's message", Text: "it weighs 312 grams, I measured it"},
	}
	traces := facttrace.Find(facttrace.Details(reply), srcs)
	got := snippetOnly(traces, srcs)
	if len(got) != 2 || !strings.Contains(got[0], "81") || !strings.Contains(got[1], "47") {
		t.Errorf("the 81%% and 47 watt figures rest on summaries alone, and only they do, got %q", got)
	}
	read := srcs[2:]
	if snippetOnly(facttrace.Find(facttrace.Details(reply), read), read) != nil {
		t.Error("with no search summary read, nothing is snippet-only")
	}
}

// fixedStamp is the date and time a test's turn is told it is. The loop
// stamps the clock onto the person's latest message, and the fact trace reads
// that message as a source: at minute :31 (or all day on the 31st) a reply's
// "31" was found in the stamp, nothing was asked, and every test here that
// checks "31G a day" failed. Its digits are in no detail these tests check.
const fixedStamp = "[Current date & time: Mon, January 5, 2026 at 8:00 AM UTC]"

// atFixedTime is msgs with the latest message stamped at fixedStamp, which
// the loop leaves as it is in place of the real clock. A copy: the caller's
// history is not changed.
func atFixedTime(msgs []Message) []Message {
	out := append([]Message(nil), msgs...)
	if n := len(out); n > 0 && out[n-1].Role == "user" && !strings.HasPrefix(out[n-1].Content, "[Current date & time:") {
		out[n-1].Content = fixedStamp + "\n\n" + out[n-1].Content
	}
	return out
}

// The clock stamp on a person's message is a source of dates and times only:
// at 10:31 on the 31st, a reply's "31G a day" was found in it and the agent
// was never asked where the figure came from. Their own words are still read
// for every kind.
func TestTheClockStampGivesOnlyDatesAndTimes(t *testing.T) {
	stamp := "[Current date & time: Thu, December 31, 2026 at 10:31 PM UTC]"
	lr := &loopRun{history: []Message{
		{Role: "user", Content: stamp + "\n\nhow fast is the disk filling? it had 512G free"},
	}}
	reply := "It grows about 31G a day from the 512G free; checked at 10:31 on December 31."
	lr.history = append(lr.history, Message{Role: "assistant", Content: reply})
	got := map[string]string{}
	for _, tr := range facttrace.Find(facttrace.Details(reply), lr.factSources(reply)) {
		got[tr.Text] = tr.Label
	}
	if l := got["31"]; l != "" {
		t.Errorf("31 was found in %q", l)
	}
	if got["10:31"] != "the date and time" || got["December 31"] != "the date and time" {
		t.Errorf("the stamp's date and time: %v", got)
	}
	if got["512"] != "the person's message" {
		t.Errorf("what the person wrote is still read: %v", got)
	}
}

// The grounding check's own look-up reads an earlier message's clock stamp
// for dates and times only too: "31" shares the stamp's day and the claim
// shares its month, and that once counted as the figure being read.
func TestAClaimIsNotBorneOutByTheClockStamp(t *testing.T) {
	lr := &loopRun{history: []Message{
		{Role: "user", Content: "[Current date & time: Thu, December 31, 2026 at 10:31 PM UTC]\n\nhow is the backup?"},
		{Role: "assistant", Content: "Checking."},
		{Role: "user", Content: "and since then?"},
	}}
	if where, ok := lr.claimInConversation("The December backup grew 31 GB.", nil); ok {
		t.Errorf("the figure was borne out by the clock stamp: %v", where)
	}
}
