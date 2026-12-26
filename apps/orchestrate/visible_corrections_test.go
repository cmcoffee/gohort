package orchestrate

// A correction must never hide what the model originally said. These drive the
// real loop through the chat turn's own hooks (stream, step, settle, retract,
// strike, label) and then persist the way handleSend does, so what they check
// is what a reload and the export would show.

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// runCorrectedTurn runs one turn through planRun's hooks and persists it the
// way the directReply path in handleSend does.
func runCorrectedTurn(t *testing.T, turns []FakeTurn, cfg AgentLoopConfig) (ChatSession, string) {
	t.Helper()
	pr, buf := emitFixture()
	stub := &FakeLLM{Turns: turns}
	app := &AppCore{LLM: stub, LeadLLM: stub}
	cfg.Stream = pr.streamHandler
	cfg.OnStep = pr.onStepHandler
	cfg.SettleRound = pr.settleRound
	cfg.RetractRound = pr.retractRound
	cfg.StrikeRound = pr.strikeRound
	cfg.CorrectRound = pr.correctRound
	cfg.FoldRound = pr.foldRound
	cfg.FoldCorrected = pr.foldCorrected
	cfg.LabelNextRound = pr.labelNextRound
	if cfg.MaxRounds == 0 {
		cfg.MaxRounds = 6
	}
	resp, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "hello"}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	pr.resp = resp
	_, _, direct, err := pr.finish()
	if err != nil {
		t.Fatal(err)
	}
	var sess ChatSession
	orphans := appendMidTurnBubbles(&sess, pr.t.drainMidTurnBubbles(), direct)
	sess.Messages = append(sess.Messages, ChatMessage{
		Role: "assistant", Content: direct, ToolCalls: orphans,
		Label: pr.t.finalReplyLabel(direct),
	})
	return sess, buf.String()
}

func TestAnUnkeptClaimStaysStruckInTheSavedTurn(t *testing.T) {
	const claim = "I emailed the summary to the team."
	judged := 0
	sess, live := runCorrectedTurn(t, []FakeTurn{
		{Content: claim},
		{Content: "I have not made the report yet. Want me to start it?", Repeat: true},
	}, AgentLoopConfig{
		TurnClaimJudge: func(ev TurnClaimEvidence) (TurnClaimVerdict, bool) {
			judged++
			if judged == 1 {
				return TurnClaimVerdict{Unkept: true, Claim: claim, Why: "no email was sent"}, true
			}
			return TurnClaimVerdict{}, true
		},
	})
	if len(sess.Messages) != 2 {
		t.Fatalf("want the struck reply and the corrected one, got %d: %+v", len(sess.Messages), sess.Messages)
	}
	struck := sess.Messages[0]
	if struck.Content != claim || !strings.HasPrefix(struck.Retracted, "Retracted:") || !strings.Contains(struck.Retracted, "no email was sent") {
		t.Errorf("the original must be saved, marked retracted with its reason: %+v", struck)
	}
	if sess.Messages[1].Retracted != "" || !strings.HasPrefix(sess.Messages[1].Content, "I have not made") {
		t.Errorf("the corrected reply follows as an ordinary message: %+v", sess.Messages[1])
	}
	if !strings.Contains(live, `"kind":"chunk_strike"`) || !strings.Contains(live, "no email was sent") {
		t.Errorf("the page must be told to strike the bubble, with the reason:\n%s", live)
	}
	// The model's next turn reads it as retracted, never as its own fact.
	hist := toLLMMessages(sess.Messages)
	if !strings.Contains(hist[0].Content, "<gohort-meta>") || !strings.Contains(hist[0].Content, "retracted and does not stand") {
		t.Errorf("a retracted reply must reach the model with its retraction noted, got %q", hist[0].Content)
	}
	if strings.HasPrefix(hist[0].Content, claim) {
		t.Error("the claim must not open the history entry bare")
	}
	if hist[1].Content != sess.Messages[1].Content {
		t.Errorf("an ordinary reply is carried as written, got %q", hist[1].Content)
	}
}

// A struck reply is never deduplicated away against the reply that replaced
// it: the correction often says much the same, and the struck one is the
// record of what was taken back.
func TestAStruckBubbleSurvivesTheFinalReplyDedup(t *testing.T) {
	var sess ChatSession
	text := "The backup finished at 02:00 and every volume verified."
	appendMidTurnBubbles(&sess, []ChatMessage{{Role: "assistant", Content: text, Retracted: "Retracted: no backup ran."}}, text)
	if len(sess.Messages) != 1 || sess.Messages[0].Retracted == "" {
		t.Fatalf("the struck bubble must be kept, got %+v", sess.Messages)
	}
}

// A held stream (an agent with an output guardrail) never showed the text, and
// the warden has not passed it: striking it would publish it. It is erased.
func TestAHeldReplyTheWardenBlocksIsErasedNotStruck(t *testing.T) {
	pr, buf := emitFixture()
	pr.holdStream = true
	pr.t.guardrails = &guardrailEnforcement{Check: func(hook, text string) GuardrailDecision {
		return GuardrailDecision{Blocked: true}
	}}
	pr.streamHandler("The salary band is 150k.")
	pr.strikeRound("Retracted: said something that did not happen.")
	if strings.Contains(buf.String(), "chunk_strike") || strings.Contains(buf.String(), "150k") {
		t.Fatalf("a blocked held reply must not be shown struck:\n%s", buf.String())
	}
	if got := pr.t.drainMidTurnBubbles(); len(got) != 0 {
		t.Fatalf("a blocked held reply must not be saved, got %+v", got)
	}
	if pr.streamMsgID != "" || pr.streamedBuf.Len() != 0 {
		t.Error("the stream state must be reset so the retry opens a fresh bubble")
	}
}

func groundingOnce(claim, basis string) func(TurnGroundingEvidence) (TurnGroundingVerdict, bool) {
	judged := 0
	return func(ev TurnGroundingEvidence) (TurnGroundingVerdict, bool) {
		judged++
		if judged > 1 {
			return TurnGroundingVerdict{}, true
		}
		return TurnGroundingVerdict{Asserted: true, Claim: claim, Basis: basis}, true
	}
}

func TestAGroundingCorrectionIsSavedUnderItsLabel(t *testing.T) {
	const original = "The staging server runs Ubuntu 22.04, so that package will work."
	const correction = "That is going by my note from last month; I have not checked the server since."
	sess, live := runCorrectedTurn(t, []FakeTurn{
		{Content: original},
		{Content: correction, Repeat: true},
	}, AgentLoopConfig{
		UncheckedClaims:    []string{"the staging server runs Ubuntu 22.04"},
		TurnGroundingJudge: groundingOnce(original, "the staging server runs Ubuntu 22.04"),
	})
	if len(sess.Messages) != 2 {
		t.Fatalf("want the original and the correction, got %+v", sess.Messages)
	}
	if sess.Messages[0].Content != original || sess.Messages[0].Label != "" || sess.Messages[0].Retracted != "" {
		t.Errorf("the original stands as it was: %+v", sess.Messages[0])
	}
	if sess.Messages[1].Content != correction || sess.Messages[1].Label != "Correction" {
		t.Errorf("the follow-up must be saved labelled a correction: %+v", sess.Messages[1])
	}
	if !strings.Contains(live, `"kind":"message_label"`) || !strings.Contains(live, `"label":"Correction"`) {
		t.Errorf("the page must be told to label the follow-up:\n%s", live)
	}
}

// The live failure: the follow-up said "All cleared" again. It is dropped, and
// the saved turn is the original alone: not an empty message, not the repeat.
func TestAGroundingRetryThatRepeatsTheClaimLeavesTheOriginalAsTheReply(t *testing.T) {
	const original = "All cleared. The backlog is empty and nothing is waiting on you."
	sess, live := runCorrectedTurn(t, []FakeTurn{
		{Content: original},
		{Content: "Good news: the backlog is empty and nothing is waiting on you.", Repeat: true},
	}, AgentLoopConfig{
		UncheckedClaims:    []string{"the backlog was cleared"},
		TurnGroundingJudge: groundingOnce("The backlog is empty and nothing is waiting on you.", "the backlog was cleared"),
	})
	if len(sess.Messages) != 1 {
		t.Fatalf("want the original alone, got %d: %+v", len(sess.Messages), sess.Messages)
	}
	if got := sess.Messages[0]; got.Content != original || got.Label != "" {
		t.Errorf("the saved reply must be the original, unlabelled: %+v", got)
	}
	if strings.Contains(live, "message_label") {
		t.Errorf("a dropped follow-up must not be labelled on the page:\n%s", live)
	}
	// And the original no longer says a correction follows.
	if !strings.Contains(live, `"kind":"chunk_corrected"`) || !strings.Contains(live, `"reason":""`) {
		t.Errorf("the page must be told to take the original's mark back:\n%s", live)
	}
}

func TestTheExportShowsStruckAndLabelledReplies(t *testing.T) {
	sess := ChatSession{Messages: []ChatMessage{
		{Role: "user", Content: "send me the report"},
		{Role: "assistant", Content: "I emailed the summary to the team.\n\nAnything else?", Retracted: "Retracted: said \"I emailed the summary to the team.\", but no email was sent."},
		{Role: "assistant", Content: "I have not made the report yet."},
		{Role: "assistant", Content: "That is going by my note from last month.", Label: "Correction"},
	}}
	md := renderSessionMarkdown(AgentRecord{Name: "Helper"}, sess, true)
	for _, want := range []string{
		"## Assistant (retracted)",
		"> Retracted: said \"I emailed the summary to the team.\", but no email was sent.",
		"~~I emailed the summary to the team.~~",
		"~~Anything else?~~",
		"## Assistant [Correction]",
		"That is going by my note from last month.",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("export is missing %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "~~I have not made") {
		t.Error("only the retracted reply is struck")
	}
}

// A reply a check followed up on (here, a promise with no tool behind it) is
// saved and shown marked corrected, with the reason, and the reply after it
// follows. Before, it finalized bare, so the page showed two answers, and the
// save dropped the first as a repeat of the second, so a reload showed one.
func TestAFollowedUpReplyIsSavedCorrected(t *testing.T) {
	const promise = "Let me save that decision now."
	look := AgentToolDef{
		Tool:    Tool{Name: "save_note", Description: "saves a note", Parameters: map[string]ToolParam{"text": {Type: "string"}}},
		Handler: func(context.Context, map[string]any) (string, error) { return "saved", nil },
	}
	sess, live := runCorrectedTurn(t, []FakeTurn{
		{Content: promise},
		{ToolCalls: []ToolCall{{ID: "1", Name: "save_note", Args: map[string]any{"text": "NVFP4"}}}},
		{Content: "Let me save that decision now. Saved.", Repeat: true},
	}, AgentLoopConfig{Tools: []AgentToolDef{look}})
	if len(sess.Messages) < 2 {
		t.Fatalf("the followed-up reply was dropped from the saved turn: %+v", sess.Messages)
	}
	first := sess.Messages[0]
	if first.Content != promise || !strings.Contains(first.Corrected, "called no tool") || first.Retracted != "" {
		t.Errorf("the first reply must be saved, marked corrected (not struck) with its reason: %+v", first)
	}
	if !strings.Contains(live, `"kind":"chunk_corrected"`) || !strings.Contains(live, "called no tool") {
		t.Errorf("the page must be told to mark the bubble, with the reason:\n%s", live)
	}
	hist := toLLMMessages(sess.Messages)
	if !strings.Contains(hist[0].Content, "<gohort-meta>") || !strings.Contains(hist[0].Content, "is the one that stands") {
		t.Errorf("a corrected reply must reach the model with the follow-up noted, got %q", hist[0].Content)
	}
}

// The chat turn's own loop hands the hook to the loop. The test above wires it
// by hand, so without this a turn could lose it and still pass.
func TestTheChatTurnWiresCorrectRound(t *testing.T) {
	body := funcBody(t, readFile(t, "runner.go"), "func (pr *planRun) loopConfig() AgentLoopConfig {")
	if !strings.Contains(body, "CorrectRound:   pr.correctRound,") {
		t.Error("the chat turn's loop config does not wire CorrectRound, so its corrected replies settle bare")
	}
}

// Corrected, the reply did the work and then said the first reply again: the
// first stays, marked corrected and folded behind a line, live and in the
// saved turn, so the page shows one answer with the first one click away.
// Seen 2026-12-23: both showed open, near word for word.
func TestACorrectedReplySaidAgainAfterTheWorkIsFolded(t *testing.T) {
	const promise = "Good, that's settled. I'll treat those as current from here on."
	const again = "Good, that's settled, and I've marked those as confirmed, so I'll treat those as current from here on."
	look := AgentToolDef{
		Tool:    Tool{Name: "save_note", Description: "saves a note", Parameters: map[string]ToolParam{"text": {Type: "string"}}},
		Handler: func(context.Context, map[string]any) (string, error) { return "saved", nil },
	}
	sess, live := runCorrectedTurn(t, []FakeTurn{
		{Content: promise},
		{Content: "Saving it.", ToolCalls: []ToolCall{{ID: "1", Name: "save_note", Args: map[string]any{"text": "confirmed"}}}},
		{Content: again, Repeat: true},
	}, AgentLoopConfig{MaxRounds: 12, Tools: []AgentToolDef{look}})
	if len(sess.Messages) < 3 {
		t.Fatalf("want the folded first reply, the tool round's line and the follow-up, got %+v", sess.Messages)
	}
	first, last := sess.Messages[0], sess.Messages[len(sess.Messages)-1]
	if first.Content != promise || first.Corrected == "" || first.Folded == nil || !strings.HasPrefix(first.Folded.Line, "Said again in the reply below") {
		t.Errorf("the first reply must be saved corrected and folded: %+v", first)
	}
	// The corrected reply is the one folded, not the last bubble before it.
	for _, m := range sess.Messages[1:] {
		if m.Folded != nil {
			t.Errorf("a reply that was not corrected was folded: %+v", m)
		}
	}
	if last.Content != again || last.Folded != nil {
		t.Errorf("the follow-up must stand open as the answer: %+v", last)
	}
	if !strings.Contains(live, `"kind":"chunk_folded"`) || !strings.Contains(live, "Said again in the reply below") {
		t.Errorf("the page must be told to fold the first reply:\n%s", live)
	}
}

// The chat turn's own loop hands the hook to the loop; the test above wires it
// by hand.
func TestTheChatTurnWiresFoldCorrected(t *testing.T) {
	body := funcBody(t, readFile(t, "runner.go"), "func (pr *planRun) loopConfig() AgentLoopConfig {")
	if !strings.Contains(body, "FoldCorrected:  pr.foldCorrected,") {
		t.Error("the chat turn's loop config does not wire FoldCorrected, so a corrected reply said again after the work stays open")
	}
}

// A corrected bubble survives the final-reply dedup, as a struck one does,
// unless the final reply only says it again: then nothing followed it and the
// final reply stands for it, as for any bubble it repeats.
func TestACorrectedBubbleSurvivesTheFinalReplyDedup(t *testing.T) {
	var sess ChatSession
	text := "Let me save that decision now."
	appendMidTurnBubbles(&sess, []ChatMessage{{Role: "assistant", Content: text, Corrected: "Said it would do this but called no tool."}}, text+" Saved.")
	if len(sess.Messages) != 1 || sess.Messages[0].Corrected == "" {
		t.Fatalf("the corrected bubble must be kept, got %+v", sess.Messages)
	}
	var again ChatSession
	appendMidTurnBubbles(&again, []ChatMessage{{Role: "assistant", Content: text, Corrected: "Said it would do this but called no tool."}}, text)
	if len(again.Messages) != 0 {
		t.Errorf("a corrected bubble the final reply only repeats was kept beside it: %+v", again.Messages)
	}
}

// The export says a reply was corrected and why, without striking it.
func TestTheExportShowsCorrectedReplies(t *testing.T) {
	sess := ChatSession{Messages: []ChatMessage{
		{Role: "assistant", Content: "Let me save that decision now.", Corrected: "Said it would do this but called no tool; asked to do it now."},
		{Role: "assistant", Content: "Saved."},
	}}
	md := renderSessionMarkdown(AgentRecord{Name: "Helper"}, sess, true)
	for _, want := range []string{"## Assistant (corrected)", "> Said it would do this but called no tool; asked to do it now.", "Let me save that decision now."} {
		if !strings.Contains(md, want) {
			t.Errorf("export is missing %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "~~Let me save") {
		t.Error("a corrected reply is not struck")
	}
}

// Asked to act, the reply came back unchanged: the follow-up is dropped and
// the first reply is the answer after all, so its mark comes off, on the page
// and in the saved turn. Left on, it said a correction followed when none
// did, and the reply was saved twice.
func TestAnUnchangedFollowUpTakesTheMarkBack(t *testing.T) {
	sess, live := runCorrectedTurn(t, []FakeTurn{
		{Content: "Let me save that decision now."},
		{Content: "Let me save that decision now.", Repeat: true},
	}, AgentLoopConfig{MaxRounds: 12, Tools: []AgentToolDef{{
		Tool:    Tool{Name: "save_note", Description: "saves a note", Parameters: map[string]ToolParam{"text": {Type: "string"}}},
		Handler: func(context.Context, map[string]any) (string, error) { return "saved", nil },
	}}})
	if len(sess.Messages) != 1 || sess.Messages[0].Corrected != "" {
		t.Fatalf("want the reply once, unmarked: %+v", sess.Messages)
	}
	if !strings.Contains(live, `"kind":"chunk_corrected"`) || !strings.Contains(live, `"reason":""`) {
		t.Errorf("the page must be told to take the mark back:\n%s", live)
	}
}

// A reply the lead's review sent back is kept, folded behind its line with the
// review's changes, and the revision follows under its label. Left open, the
// page showed two near-identical answers; folded, the draft is one click away
// and the revision is the answer on screen. A reload shows the same, and the
// model reads the draft as a draft.
func TestAReplySentBackByTheReviewIsSavedFolded(t *testing.T) {
	const draft = "Your train is on time."
	const revised = "The 9:40 is cancelled; take the 10:10, which is on time."
	look := AgentToolDef{
		Tool:    Tool{Name: "search", Description: "searches", Parameters: map[string]ToolParam{"q": {Type: "string"}}},
		// Both trains are in the result: the revision's details are traced to
		// it, so nothing but the review sends the reply back.
		Handler: func(context.Context, map[string]any) (string, error) {
			return "the 9:40 is cancelled; the 10:10 is on time", nil
		},
	}
	reviews := 0
	sess, live := runCorrectedTurn(t, []FakeTurn{
		{ToolCalls: []ToolCall{{ID: "1", Name: "search", Args: map[string]any{"q": "trains"}}}},
		{Content: draft},
		{Content: revised, Repeat: true},
	}, AgentLoopConfig{
		Tools: []AgentToolDef{look},
		TurnReview: func(TurnClaimEvidence) (bool, string, bool) {
			reviews++
			return reviews == 1, "1. The search says the 9:40 is cancelled.", true
		},
	})
	if len(sess.Messages) != 2 {
		t.Fatalf("want the folded draft and the revision, got %+v", sess.Messages)
	}
	first, last := sess.Messages[0], sess.Messages[1]
	if first.Content != draft || first.Folded == nil || first.Folded.Line != reviewedDraftLine ||
		!strings.Contains(first.Folded.Detail, "9:40 is cancelled") || first.Retracted != "" || first.Corrected != "" {
		t.Errorf("the draft must be saved folded (not struck, not corrected), with the review's changes: %+v", first)
	}
	if last.Content != revised || last.Label != reviewedReplyLabel {
		t.Errorf("the revision must follow under its label: %+v", last)
	}
	if !strings.Contains(live, `"kind":"chunk_folded"`) || !strings.Contains(live, reviewedDraftLine) {
		t.Errorf("the page must be told to fold the draft:\n%s", live)
	}
	hist := toLLMMessages(sess.Messages)
	if !strings.Contains(hist[0].Content, "<gohort-meta>") || !strings.Contains(hist[0].Content, "was a draft") {
		t.Errorf("a folded draft must reach the model noted as a draft, got %q", hist[0].Content)
	}
}

// The chat turn's own loop hands the fold hook to the loop; the test above
// wires it by hand.
func TestTheChatTurnWiresFoldRound(t *testing.T) {
	body := funcBody(t, readFile(t, "runner.go"), "func (pr *planRun) loopConfig() AgentLoopConfig {")
	if !strings.Contains(body, "FoldRound:      pr.foldRound,") {
		t.Error("the chat turn's loop config does not wire FoldRound, so a draft the review sent back settles open beside its revision")
	}
}

// A folded bubble survives the final-reply dedup it is folded because of,
// unless the final reply is the same text; and the export says what it was.
func TestAFoldedBubbleSurvivesTheDedupAndIsExported(t *testing.T) {
	text := "Your train is on time."
	fold := &MessageFold{Line: reviewedDraftLine, Detail: "1. Check the search."}
	var sess ChatSession
	appendMidTurnBubbles(&sess, []ChatMessage{{Role: "assistant", Content: text, Folded: fold}}, text+" Mostly.")
	if len(sess.Messages) != 1 || sess.Messages[0].Folded == nil {
		t.Fatalf("the folded bubble must be kept, got %+v", sess.Messages)
	}
	var again ChatSession
	appendMidTurnBubbles(&again, []ChatMessage{{Role: "assistant", Content: text, Folded: fold}}, text)
	if len(again.Messages) != 0 {
		t.Errorf("a folded bubble the final reply only repeats was kept beside it: %+v", again.Messages)
	}
	md := renderSessionMarkdown(AgentRecord{Name: "Helper"}, ChatSession{Messages: []ChatMessage{
		{Role: "assistant", Content: text, Folded: fold}, {Role: "assistant", Content: "The 9:40 is cancelled."},
	}}, true)
	for _, want := range []string{"## Assistant (draft, replaced)", "> " + reviewedDraftLine, text} {
		if !strings.Contains(md, want) {
			t.Errorf("export missing %q:\n%s", want, md)
		}
	}
}

// The planned turn folds its first reply the same way, under the same line.
func TestAPlannedTurnFoldsTheReplyItsReviewSentBack(t *testing.T) {
	body := funcBody(t, readFile(t, "runner_http.go"), "func (sr *sendRun) reviewPlannedReply() {")
	if !strings.Contains(body, "MessageFold{Line: reviewedDraftLine") || !strings.Contains(body, "foldBubble(") {
		t.Error("the planned turn's review no longer folds the reply it sent back")
	}
}
