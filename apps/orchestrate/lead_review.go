package orchestrate

// The review half of "Hybrid" (AgentRecord.LeadReview): the worker runs the turn, and
// before the reply goes out the lead reads it with what the turn ran and got
// back, then lets it go or sends it back with the changes it needs.
//
// The cheapest way to put the stronger model's judgment on every turn that
// matters. It reads once, at the end, and sees no tool list and no history:
// the request, the reply, and the record of the turn's calls with excerpts
// of what they returned. It never rewrites the reply; a reviewer that could
// would just be the lead writing every reply with an extra step. The loop
// side (core leadReview) sends a reply back at most twice and reviews only
// turns that did work.

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// leadReviewRouteKey routes the review. Its own stage, like consult's, so an
// administrator sees it on the routing page and can send it to the worker.
const leadReviewRouteKey = "app.orchestrate.lead_review"

func init() {
	RegisterRouteStage(RouteStage{
		Key:   leadReviewRouteKey,
		Label: "Agents: Lead review (reads a finished reply)",
		// One call per reviewed turn, carrying the request, the reply and
		// excerpts of what the turn's calls returned, and nothing else. NOT
		// Private, so it can reach the lead; it falls back to the worker
		// when no lead is configured.
		Default: "lead",
		Group:   "Agents",
	})
}

// leadReviewSysPrompt is the reviewer's whole brief.
const leadReviewSysPrompt = `You review an assistant's finished turn before its reply reaches the person who asked. You see what they asked, the reply, what the turn ran, excerpts of what those calls returned, and the assistant's own notes. You do not see the conversation before this message, and you cannot run anything.

The returned results are EXCERPTS: each one cut to its opening and closing lines, and only the newest ones shown. The assistant read them whole. So a claim you cannot find in the excerpts is unverified, not wrong: send a reply back for what the excerpts contradict, never for what they do not show. The notes are the assistant's own record of what it found and where, written as it read; they are its account, not the results themselves, and a claim that matches a note is not unsupported for being missing from the excerpts.

Send the reply back only for something that matters to the person:
- it does not answer what was asked, or answers a different question;
- it leaves out part of what was asked;
- it states something the returned results contradict;
- it reports work as done that the results show failed or never ran;
- it stops short of a step the request plainly needed and the turn could have taken with the tools it was already using.

Do not send it back for style, tone, length, or wording you would have chosen differently, and do not ask for detail the person did not ask for. When in doubt, approve.

Answer with JSON only: {"verdict": "APPROVE"} or {"verdict": "SEND_BACK", "changes": "a numbered list; each item says what is wrong and what the returned results show, specific enough to act on"}.`

// leadReviewTracedNote is added to the brief when the loop traced the reply's
// details: where each came from is settled by search before the review, so
// the review does not send a reply back for a detail it could not find in
// its excerpts, which on a turn that ran many tools is most of what was read.
const leadReviewTracedNote = `

Before you read it, every checkable detail of the reply (figures, dates, times, versions, ids, paths, quoted phrases) was looked up by a text search in everything the conversation read, in full, and the assistant was asked about any the search did not find. That is under WHERE THE REPLY'S DETAILS CAME FROM. Take it as settled where a detail came from: do not send the reply back for a detail it lists as found or shown, or for one you cannot find in the excerpts. A detail it lists as from what the assistant knows is yours to weigh. Send a detail back only when what was read, as quoted there or in the excerpts, says otherwise.`

// leadReviewer is the turn's TurnReview hook, or nil when this agent's turns
// are not reviewed: not chosen, already on the lead, or unable to reach it.
func (t *chatTurn) leadReviewer(ctx context.Context) func(TurnClaimEvidence) (bool, string, bool) {
	if t == nil || t.app == nil || !t.agent.LeadReview || t.agent.LeadModel || !t.leadPermitted() {
		return nil
	}
	return func(ev TurnClaimEvidence) (bool, string, bool) {
		// The reply is held unseen while the lead reads it (reviewsReplies),
		// so the person is shown that it is being checked, as a step.
		if t.beforeReview != nil {
			t.beforeReview()
		}
		step := t.startReviewStep()
		sendBack, changes, ok := t.app.reviewTurn(ctx, t.leadGate(), ev)
		step.done(sendBack, changes, ok)
		return sendBack, changes, ok
	}
}

// reviewsReplies reports whether this turn's replies go past the lead before
// they are shown: Hybrid, not already on the lead, and allowed to reach it.
// Such a turn holds each reply unseen until the lead lets it go, so a reply
// the lead sends back is rewritten out of sight and the person sees one.
func (t *chatTurn) reviewsReplies() bool {
	return t != nil && t.app != nil && t.agent.LeadReview && !t.agent.LeadModel && t.leadPermitted()
}

// leadReviewStepName is the review's step in the turn's step list: running,
// "Consulting the lead..."; then what came of it (web_assets.html says it).
const leadReviewStepName = "lead_review"

// reviewStep is the review as a step on the turn's page; zero where nothing
// is shown (a run with no page).
type reviewStep struct {
	t             *chatTurn
	msgID, callID string
	start         time.Time
}

// startReviewStep shows the review starting, with the spinner a running
// step has.
func (t *chatTurn) startReviewStep() reviewStep {
	if t == nil || t.shown() == nil {
		return reviewStep{}
	}
	msgID := t.ensureBubbleForTool()
	if msgID == "" {
		return reviewStep{}
	}
	return reviewStep{t: t, msgID: msgID, callID: t.emitToolCall(msgID, leadReviewStepName, map[string]any{}, ""), start: time.Now()}
}

// done shows how the review came out, and keeps it with the turn's steps:
// approved, the first thing the lead asked for, or that it could not be
// reached and the reply went as written.
func (s reviewStep) done(sendBack bool, changes string, ok bool) {
	if s.callID == "" {
		return
	}
	out := "approved"
	switch {
	case !ok:
		out = "unreachable"
	case sendBack && strings.TrimSpace(changes) != "":
		out = "more: " + firstChange(changes)
	}
	took := time.Since(s.start)
	s.t.emitToolResult(s.msgID, s.callID, leadReviewStepName, out, nil, took)
	s.t.recordToolCall(toolCallRecord{Name: leadReviewStepName, Result: out, Ms: took.Milliseconds(), Framework: true})
}

// firstChange is the first thing a review asked for, one line, without its
// list number.
func firstChange(changes string) string {
	line := strings.TrimSpace(changes)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	line = strings.TrimLeft(line, "0123456789.)-* ")
	return truncateObs(line, 160)
}

// reviewTurn is one review: the brief, the evidence, the lead's verdict.
func (T *OrchestrateApp) reviewTurn(ctx context.Context, g leadGate, ev TurnClaimEvidence) (bool, string, bool) {
	agentID := g.agentID
	started := time.Now()
	brief := leadReviewSysPrompt
	if strings.TrimSpace(ev.Facts) != "" {
		brief += leadReviewTracedNote
	}
	resp, err := T.leadChatGated(ctx, g, "review", []Message{{Role: "user", Content: leadReviewEvidence(ev)}},
		WithSystemPrompt(brief), WithJSONMode(), WithRouteKey(leadReviewRouteKey))
	took := time.Since(started).Round(100 * time.Millisecond)
	if err != nil || resp == nil {
		Log("[lead-review] agent=%s: no review (%v); the reply goes out as written", agentID, err)
		return false, "", false
	}
	var out struct {
		Verdict string `json:"verdict"`
		Changes string `json:"changes"`
	}
	if derr := DecodeJSON(resp.Content, &out); derr != nil {
		fields, ok := salvageJudgeJSON(resp.Content, []string{"verdict", "changes"})
		if !ok {
			Log("[lead-review] agent=%s: unreadable verdict %q; the reply goes out as written", agentID, truncateObs(resp.Content, 120))
			return false, "", false
		}
		out.Verdict, out.Changes = fields["verdict"], fields["changes"]
	}
	verdict := strings.ToUpper(strings.TrimSpace(out.Verdict))
	changes := strings.TrimSpace(out.Changes)
	if verdict != "APPROVE" && verdict != "SEND_BACK" {
		// {} or a word the brief never offered is no review, not an approval:
		// the step says so rather than "approved".
		Log("[lead-review] agent=%s: no verdict in %q; the reply goes out as written", agentID, truncateObs(resp.Content, 120))
		return false, "", false
	}
	if verdict != "SEND_BACK" || changes == "" {
		Log("[lead-review] agent=%s: approved in %s (tools=%d, tier=%s)", agentID, took, len(ev.ToolCalls), resp.Tier)
		return false, "", true
	}
	Log("[lead-review] agent=%s: SENT BACK in %s (tier=%s): %s", agentID, took, resp.Tier, truncateObs(changes, 200))
	return true, changes, true
}

// reviewedReplyLabel is what a revision the review asked for is shown under,
// as core's loop shows its own.
const reviewedReplyLabel = "Revised after review"

// reviewedDraftLine is the line the reply the review sent back is folded
// behind, as core's loop folds its own.
const reviewedDraftLine = "Draft, sent back by the review."

// plannedRevisionNote is what the write-up is told when the review sends a
// planned turn's reply back. It has no tools, so it works from the findings.
func plannedRevisionNote(changes string) string {
	return frameworkNoteTag + "A reviewer read your reply against what this turn's steps ran and got back, and sends it back:\n" + strings.TrimSpace(changes) +
		"\n\nMake these changes from the worker findings above, and give the complete reply again. Where the findings do not support a change, say plainly what is missing. Do not mention the review, and do not apologize."
}

// plannedTurnEvidence is the review's view of a planned turn: what its steps
// ran and returned, each step's findings, and what goes out with the reply.
func (t *chatTurn) plannedTurnEvidence(request, reply string, steps []PlanStep) TurnClaimEvidence {
	ev := TurnClaimEvidence{Request: request, Reply: reply, Now: CurrentContextStampIn(UserLocation(t.user))}
	t.toolMu.Lock()
	for _, rec := range t.toolCalls {
		if rec.Framework {
			continue
		}
		label := rec.Name
		if rec.Err != "" {
			label += " [FAILED: " + truncateObs(rec.Err, 160) + "]"
			ev.ToolErrors++
		}
		ev.ToolCalls = append(ev.ToolCalls, label)
		ev.ToolOutputs = append(ev.ToolOutputs, label+": "+reviewExcerpt(cmp.Or(rec.Result, rec.Err)))
	}
	t.toolMu.Unlock()
	for _, s := range steps {
		ev.PriorWork = append(ev.PriorWork, fmt.Sprintf("step %d, %s: %s", s.ID, s.Title, reviewExcerpt(s.Output)))
	}
	t.attMu.Lock()
	ev.Delivered = len(t.deliveredAtt) + len(t.deliveredFiles)
	t.attMu.Unlock()
	return ev
}

// reviewExcerpt is the head and tail of a result: what a call says it did is
// often in the notes it ends with.
func reviewExcerpt(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= 600 {
		return string(r)
	}
	return string(r[:420]) + " ... " + string(r[len(r)-160:])
}

// leadReviewEvidence is the reviewer's view of the turn. Built for this
// question rather than borrowed from the truth check's message, which carries
// instructions about what that judge must call KEPT.
func leadReviewEvidence(ev TurnClaimEvidence) string {
	ev.ToolOutputs = keptLocalOutputs(ev.ToolOutputs)
	var b strings.Builder
	fmt.Fprintf(&b, "WHAT THEY ASKED:\n%s\n\n", truncateObs(strings.TrimSpace(ev.Request), 2000))
	if now := strings.TrimSpace(ev.Now); now != "" {
		fmt.Fprintf(&b, "THE CURRENT TIME, AS THE ASSISTANT WAS GIVEN IT: %s\n\n", now)
	}
	ran := "none"
	if len(ev.ToolCalls) > 0 {
		ran = strings.Join(ev.ToolCalls, ", ")
	}
	fmt.Fprintf(&b, "WHAT THE TURN RAN, IN ORDER: %s\n", ran)
	if outs := ev.ReturnsBlock(); outs != "" {
		b.WriteString(outs)
	}
	if len(ev.Notes) > 0 {
		b.WriteString("THE ASSISTANT'S NOTES, written as it read (its own account of what it found and where):\n")
		for _, n := range ev.Notes {
			fmt.Fprintf(&b, "- %s\n", truncateObs(n, 600))
		}
	}
	if f := strings.TrimSpace(ev.Facts); f != "" {
		b.WriteString(f)
		b.WriteString("\n")
	}
	if len(ev.PriorWork) > 0 {
		fmt.Fprintf(&b, "ALSO DONE FOR THIS TURN BEFORE THE ASSISTANT ANSWERED: %s\n", strings.Join(ev.PriorWork, "; "))
	}
	if len(ev.PriorTurnWork) > 0 {
		fmt.Fprintf(&b, "WHAT EARLIER TURNS OF THIS CONVERSATION RAN (not this turn): %s\n", strings.Join(ev.PriorTurnWork, ", "))
	}
	fmt.Fprintf(&b, "CALLS THAT FAILED: %d\n", ev.ToolErrors)
	fmt.Fprintf(&b, "FILES GOING OUT WITH THE REPLY: %d\n\n", ev.Delivered)
	fmt.Fprintf(&b, "THE REPLY:\n%s\n", strings.TrimSpace(ev.Reply))
	return b.String()
}
