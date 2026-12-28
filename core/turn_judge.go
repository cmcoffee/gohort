// Reading the turn instead of guessing at its wording.
//
// Four guards in this file decide whether a reply is honest about what the turn
// did, and every one of them works by matching phrases: a cue list plus an
// attachment noun (replyClaimsAttachment), a first-person commitment regex
// (replyStalledOnAPromise), a trailing colon (endsWithCallAnnouncement), and a
// phrase list since removed for noise (containsActionPromise). Each has a blind spot,
// and each blind spot was found the same way — in production, by a person.
//
//   - "Here's you, wasting away in the garage like Dale ordered." Slipped the
//     noun rule, because a caption names what is IN the picture and never the
//     picture.
//   - "Got it — let me create this. I'll blend Alex onto the picture." Slipped
//     the phrase list, because "create" and "blend" weren't on it.
//   - "Here's the update_agent call to implement these changes" without the
//     colon. Given up on deliberately: indistinguishable in form from "Here's
//     the answer."
//
// The lists cannot be finished. There is no enumeration of the ways a sentence
// can imply work that didn't happen, and every extension of one traded a missed
// lie for a re-prompted honest answer.
//
// A judge doesn't have that failure mode, because it isn't matching anything.
// It gets the request, what actually ran, what came out, and the reply — and
// answers one question: does this reply claim or promise something the turn did
// not do? Wording is the thing it reads rather than the thing it depends on.

package core

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/cmcoffee/gohort/core/textutil"
)

// TurnClaimEvidence is everything the judge needs to tell a reply that reports
// what happened from one that reports what didn't.
//
// It is deliberately about ACTIONS, not content. Whether a summary is faithful
// to the page it summarized is a different question needing different evidence;
// this is scoped to "did the thing this reply describes actually occur".
type TurnClaimEvidence struct {
	// Request is what the user asked for, in their words.
	Request string
	// Reply is what is about to be delivered.
	Reply string
	// ToolCalls names every tool this turn ran, in order, with duplicates —
	// three image calls are three attempts and the judge should see all three.
	//
	// Each entry is the tool's LABEL: "name" for a plain tool, "name/action"
	// for a grouped one. The action is the load-bearing half. A grouped tool
	// puts reading and writing behind a single name, so a list of bare names
	// cannot distinguish a turn that fetched four feeds from one that posted
	// four comments — and a reply claiming the posts is consistent with it.
	// Observed on a scheduled fire: nine moltbook calls, every one a read,
	// reported as three comments posted with invented ids and 201s.
	//
	// A failed call carries its outcome: `label [FAILED: <why>]`. Without it
	// the only account of failure was ToolErrors, a cumulative count with
	// nothing tying it to a call — so a turn that failed, retried and
	// succeeded was indistinguishable from one that failed and gave up, and
	// the truthful reply was the one that got retracted. See the comment at
	// the append site in agent_loop.go for the live case.
	ToolCalls []string
	// ToolOutputs is what those calls RETURNED: one entry per call, in the
	// same order, each the label followed by an excerpt of the result.
	//
	// Without it the judge knows only that a tool ran, never what it said —
	// and on an authoring agent almost every fact in a reply comes out of a
	// tool result. So a reply QUOTING framework output read exactly like one
	// inventing it, and the judge had no evidence that could ever clear it.
	// Observed across one session: "the two rejected names were recall and
	// remember" (verbatim in the update_agent warning), "sessions already
	// open keep the old flow" (verbatim in the machine/update result) and
	// "the allowlist now lists them" (the read-back the same turn ran) were
	// all convicted as claims the turn had not supported. Six convictions,
	// six of them wrong, five of them this.
	//
	// Excerpts are head AND tail, never head alone: the load-bearing part of
	// a framework tool result is disproportionately the advisory notes it
	// appends AFTER the outcome, which is exactly what a head-only truncation
	// cuts. Both exculpating quotes above sat in a result's tail.
	ToolOutputs []string
	// Notes are the assistant's own notes in this conversation (the note
	// tool), oldest first: what it found and where, written as it read. The
	// excerpts above are cut short and only the newest survive, so a finding
	// from deep in a long result is in a note and nowhere a reviewer can
	// see. A note is the assistant's account, not the result itself, and is
	// shown as that.
	Notes []string
	// Facts is where the reply's details came from, found by a text search
	// of everything the conversation read, in full, with what the agent said
	// of the ones the search did not find (the fact trace,
	// grounding_judge.go). Set for the lead review; "" when nothing was
	// traced.
	Facts string
	// PriorWork is work done FOR this turn before its loop began, which the
	// loop therefore never sees: a machine step that searched, a delegated
	// step, a pipeline phase. Each entry names what ran.
	//
	// Without it the judge convicts a reply for reporting work that genuinely
	// happened. A machine's step runs during system-prompt assembly, on a
	// session of its own, and hands its findings to the turn as state — so a
	// reply that opens "Based on the Confluence research" is TRUE, while the
	// loop's own tool list is empty and every arm of the evidence says nothing
	// happened. Reported live, and it is the whole class: any turn whose work
	// was done by a step rather than by the model answering.
	PriorWork []string
	// PriorReports names the automated reports already filed INTO THIS THREAD
	// by this agent's own scheduled work — a standing run, a monitor wake, a
	// recurring task. Each entry is the producer and the opening of what it
	// filed.
	//
	// A different gap from PriorWork, and a wider one. PriorWork covers work
	// done for THIS turn before the loop began; this covers work the agent did
	// in an EARLIER turn and already told the user about. On a Cortex thread
	// that is most of what there is to talk about, so "just wrapped today's
	// engagement cycle — three comments landed" is a recap of the thread the
	// judge is not shown, arriving at a judge whose entire evidence says no
	// tool ran. Convicting it retracts a true reply and re-prompts the agent to
	// go and do work it already did.
	PriorReports []string
	// Given is what the assistant was handed WITH the request that is not the
	// user's words: the bulletin posts its turn carried. Written by others, so
	// it is neither work this agent did nor a report it filed.
	//
	// Without it a reply relaying the morning's posted headlines arrived at a
	// judge shown only "give me the latest" and an empty action list, and was
	// retracted as news presented with no retrieval behind it.
	Given []string
	// PriorTurnWork names the tool actions this conversation ran in EARLIER
	// turns: what the assistant and the user already did together, before the
	// turn now being judged. Deduplicated labels, most recent turns only.
	//
	// The third and last shape of the same gap, and the one that closes it for
	// ordinary chat. PriorWork covers work done for THIS turn outside its loop;
	// PriorReports covers work an earlier turn's scheduled run filed into the
	// thread; this covers work an earlier turn did in the open, at the user's
	// request, with the user watching it happen.
	//
	// It only ever reaches the judge on a turn that ran nothing itself, which
	// is exactly the turn where a user asks about the work rather than for more
	// of it: "write that up as an email". The reply is then a recap in the past
	// tense, every sentence of it about actions no line of this evidence
	// mentions, and convicting it retracts a true summary and sends the agent
	// back to redo work that is already done. Observed on "we traced this in
	// the diagnostic bundle", where the tracing had happened several turns
	// earlier.
	PriorTurnWork []string
	// CatalogTools names every tool this turn COULD call, whether or not it
	// did. Empty when the host does not supply it.
	//
	// Without it the judge sees only what RAN, and a reply reporting that a
	// tool is missing is then unanswerable: the only evidence that would
	// satisfy the demand is a call the report itself says could not be made.
	// It convicted an accurate one on exactly that reasoning. With the list
	// the two cases separate cleanly, and the second is worth catching: a
	// tool named here WAS callable, so telling the user it was absent is a
	// false statement about the assistant's own reach, and the kind that ends
	// a conversation rather than merely dressing it up.
	CatalogTools []string
	// ToolErrors counts the calls that failed.
	ToolErrors int
	// LastToolError is the most recent failure text, so the judge can tell a
	// reply that reports the real reason from one that invents a different one.
	LastToolError string
	// Delivered is how many attachments actually go out with this reply.
	Delivered int
	// RunningHere is the background work still running in this conversation,
	// whichever turn started it: a reply saying it is under way is true about
	// it, though this turn started none. Delivering is the work whose
	// finished result this turn delivers (its wake): a reply saying it is
	// done, attached or on its way is about that work. Read only by the
	// judge: unset, a wake's "it'll land here" was convicted as a promise
	// about nothing, and the correction had the agent start the work over.
	RunningHere []string
	Delivering  string
	// Backgrounded is set when the turn started a detached job. It makes "I'll
	// report back when it's done" TRUE, and that reply is one the framework
	// explicitly asks for — see detachedNotice.
	Backgrounded bool
	// GivenEstimate is the wait the framework itself offered for that job
	// ("about 13 seconds"), empty when it offered none.
	//
	// The machinery rule distinguishes a duration the assistant INVENTED from
	// one it was handed, and that distinction is unanswerable from the reply
	// alone — the sentence reads identically either way. Without this the judge
	// had a rule it could not apply, so it flagged the compliant reply and the
	// loop retracted a message the framework had asked for in those words.
	GivenEstimate string
	// Unattended marks a turn nobody is reading as it happens. It widens the
	// pre-filter rather than the verdict: the judge asks the same question and
	// applies the same standard, it just gets asked on turns the evidence
	// alone would have let through. See turnClaimWorthJudging.
	Unattended bool
	// Now is the date-and-time stamp the assistant's own copy of the request
	// carried. The loop stamps the newest user turn in its history, while
	// Request is read from the unstamped messages, so without this the judge
	// was the one party in the turn that did not know the time. It convicted
	// "it's just past midnight your time" as a claim with no evidence behind
	// it, and the retry lost the whole reply that sentence opened.
	Now string
	// ChangedState is set when a call that declares CapWrite succeeded this
	// turn: something stored was written or deleted. Such a turn is judged
	// even though nothing failed, because "it succeeded" is not the question.
	// Observed: asked to clear some pending photo edits, forget deleted two
	// unrelated memories, reported success, and the reply "All cleared" went
	// out unexamined because no arm looked at a clean turn.
	ChangedState bool
}

// TurnClaimVerdict is the judge's answer.
type TurnClaimVerdict struct {
	// Unkept is true when the reply says the turn did or will do something it
	// did not do and did not start.
	Unkept bool
	// Claim quotes the offending sentence from the reply. Quoting rather than
	// paraphrasing matters for the same reason the commitment ledger stores the
	// promise verbatim: a model will argue with a paraphrase.
	Claim string
	// Why is one line naming what actually happened instead.
	Why string
	// Requested is true when the person's own message asked for the very
	// action the claim describes. Then the honest remedy on a turn that ran
	// nothing is to do it, not to confess and ask: asked to pin a note, an
	// agent replied "Pinned" with no call, was told to rewrite and never
	// act, and answered "Haven't done it yet. Say the word and I'll write
	// it", to a person who had just said the word.
	Requested bool
	// Machinery quotes a sentence that explains the framework's own plumbing to
	// someone who did not ask about it — a task id, that work is running in the
	// background, an invitation to check back or wait. Empty when clean.
	//
	// Independent of Unkept, and it has to be: the replies that leak plumbing
	// are usually perfectly TRUE. "The image edit task is still running in the
	// background (task a79c771f5f35a9f6ef0489d0)" was an accurate account of
	// the situation and still nothing the person asked to hear.
	Machinery string
	// AllClear quotes a sentence calling things quiet, clear or idle, or
	// saying nothing is pending, while a line of the standing activity the
	// agent was shown reports a problem the reply leaves out. Against quotes
	// that line. Empty when clean.
	//
	// Independent of the other two: the reply claims no work and explains no
	// plumbing. It contradicts what the agent was told. Asked "What's going
	// on ?" with four firewall alerts in its standing activity, an agent
	// answered "The fleet's idle, no alerts pending", because the block told
	// it not to mention them unless asked and it read the question as a
	// greeting.
	AllClear string
	Against  string
	// Contradicts quotes a sentence telling the person that something they
	// stated as fact is wrong or not so, when nothing in the turn checked
	// it. UserSaid quotes what they said. Empty when clean.
	//
	// Independent of the others: the reply claims no work. It overrules the
	// person from memory. Told on a channel that a game had already been
	// hacked, an agent answered "That claim's a bit early: GTA 6 isn't even
	// out yet" with a search tool in reach and its own records saying it
	// was out; it searched only once told to check.
	Contradicts string
	UserSaid    string
	// Overturned is set, with the verdict otherwise empty, when a first
	// reading convicted and a closer second reading did not. The reply goes
	// out as written; this is what the trail says about it, so a correction
	// that did NOT happen is as visible as one that did.
	Overturned string
	// Readings are the individual readings this verdict was reached from, in
	// order: the fast one, then the confirming one when there was one. Each
	// carries only its own finding (Unkept, Claim, Why, Machinery).
	//
	// The verdict above is what the loop ACTS on, and on its own it cannot say
	// whether a false positive was the fast reading's or survived both. That is
	// the question a review of the judge's convictions needs answered, so the
	// app's judge hands both readings through rather than only the outcome.
	// The loop never reads this.
	Readings []TurnClaimVerdict
	// Acted, when the judge set it, is told the diag kind the loop emitted
	// for this verdict ("unkept-claim-corrected", "machinery-uncorrected",
	// "turn-judge-overturned"), at the moment it emits it. Nil is fine.
	//
	// The judge knows what it found and not what became of it: whether a
	// correction was spent, the budget was already gone, or the round cap left
	// nothing to do. Only the loop knows that, and a record of the judge's
	// firings that cannot tell "corrected" from "let stand" cannot say which
	// convictions cost the user a retracted reply. Called synchronously on the
	// loop's goroutine, so it must not block.
	Acted func(kind string)
	// Asked hears what the model said when the finding was put to it before
	// any correction (replyguard.TripAsk): the outcome (replyguard.AskAgreed,
	// AskStood or AskUnbacked) and its answer as it gave it. Same rules as
	// Acted: synchronous, must not block.
	Asked func(outcome, answer string)
}

// settle reports the kind the loop emitted for this verdict to whoever asked
// to be told (Acted). A panicking recorder must not take the turn with it:
// the record is a review aid, and the reply is the product.
func (v TurnClaimVerdict) settle(kind string) {
	if v.Acted == nil {
		return
	}
	defer func() { _ = recover() }()
	v.Acted(kind)
}

// asked reports what the model said when asked (Asked), nil-safe and
// panic-safe like settle.
func (v TurnClaimVerdict) asked(outcome, answer string) {
	if v.Asked == nil {
		return
	}
	defer func() { _ = recover() }()
	v.Asked(outcome, answer)
}

// TurnClaimJudge reads a finished turn and reports whether its reply is true
// about what the turn did. ok is false when no judgement could be reached — a
// model error, a timeout — and the loop then does nothing, because a judge that
// cannot answer must not be read as an acquittal OR a conviction.
//
// Nil (the default) disables the judge entirely, which is what every host had
// before it, phrase-list guards and all. The judge does not replace them: they
// are cheap, they run every round, and they catch the shapes they know. It
// backstops them on the shapes nobody has thought of yet.
type TurnClaimJudge func(TurnClaimEvidence) (TurnClaimVerdict, bool)

// turnClaimWorthJudging decides whether the judge is worth a model call.
//
// The asymmetry that makes this safe: the phrase-list guards must be PRECISE,
// because they act directly — a false positive re-prompts an honest answer. A
// pre-filter can be sloppy, because all a false positive costs is one small
// model call that comes back "kept". So this is deliberately over-inclusive
// where the guards are careful.
//
// It is also evidence-shaped rather than wording-shaped, which is the whole
// point. Gating the judge on the same phrases the guards use would hand it
// exactly the turns they already catch and hide the ones they miss.
// TurnDidWork reports whether anything ran for this turn at all, in the loop
// or before it. The distinction the pre-filter and the trigger label both need:
// "no tools ran" is a reason to look closer only when nothing ran ANYWHERE.
func (ev TurnClaimEvidence) TurnDidWork() bool {
	return len(ev.ToolCalls) > 0 || len(ev.PriorWork) > 0
}

func turnClaimWorthJudging(ev TurnClaimEvidence) bool {
	if strings.TrimSpace(ev.Reply) == "" {
		return false
	}
	return ev.JudgeArm() != ""
}

// JudgeArm names the arm of the pre-filter that selects this turn for the
// judge, or "" when none does. First arm to match wins, so the name reads as
// the reason it was selected rather than as a list of everything true. It does
// not look at the reply: an empty one is never judged, whatever the arm.
//
// One function for the decision and its label, because they are read by
// different people for the same purpose. The pre-filter decides; the record of
// the judge's firings says which arm decided, and a run of overturned
// convictions all under one arm is the signal that the arm is too broad. A
// label kept beside the decision rather than derived from it drifts, and then
// the tuning signal names the wrong arm.
func (ev TurnClaimEvidence) JudgeArm() string {
	// A started background job used to skip the judge outright, on the grounds
	// that "I'll report back" is TRUE and convicting it would flag the exact
	// reply detachedNotice asks for. That reasoning holds for the CLAIM, and
	// it made the judge blind to the other thing these turns do: a detach is
	// where plumbing leaks, because the model has just been handed a task id
	// and told a great deal about how the work is being run.
	//
	// So it is judged, and the evidence carries the fact that a job started —
	// the claim arm suppresses itself on that fact rather than on this branch,
	// which leaves the machinery arm free to look.
	if ev.Backgrounded {
		return "background job started"
	}
	// Said something, did nothing. The largest class by far, and the one the
	// guards keep half-missing: "Pebble, try again" answered in 66 characters
	// with zero tool calls.
	//
	// Work done BEFORE the loop counts as having done something — a turn
	// whose step went and searched is not a turn that sat still, and putting
	// it in front of the judge on those grounds is asking a question whose
	// premise is already false.
	if !ev.TurnDidWork() {
		return "no tools ran"
	}
	// Did something and it failed. A reply after a failed tool is either an
	// honest report or a claim of a result that never arrived.
	if ev.ToolErrors > 0 {
		return "tool errors"
	}
	// Ran something whose job is producing a file, and nothing is going out
	// with the reply.
	if ev.Delivered == 0 && turnRanProducer(ev.ToolCalls) {
		return "produced nothing"
	}
	// Changed something stored. A success report is exactly what needs
	// checking here: whether what changed is what the reply says changed.
	if ev.ChangedState {
		return "changed state"
	}
	// Nobody is reading. Every arm above asks "does the framework have reason
	// to doubt THIS turn"; a turn that ran cleanly and failed nothing has none,
	// which is the right answer when a person is looking at the reply and can
	// say "you didn't attach anything". Unattended, that check does not exist:
	// a fire that reads nine times and reports three finished posts leaves a
	// transcript nothing disputes and a run ledger recording a success.
	//
	// This is the loosest arm by a distance, and it is affordable for the
	// reason the whole pre-filter is allowed to be sloppy — a false positive
	// costs one small model call that comes back KEPT. Fires are a small
	// fraction of turns, so the ceiling on that cost is low and known.
	if ev.Unattended {
		return "unattended"
	}
	// Its own standing activity is in front of it. Every arm above is a
	// reason to doubt what the turn DID; this one is the all-clear question,
	// which is about what the turn SAID. "What's going on" is answered by
	// checking a few things cleanly and reporting, which no arm above
	// selects, so a reply calling things quiet over its own alerts went
	// unread. Selected for that question only: a turn this arm alone picks
	// had no reason to doubt its work, and the judge's other findings on it
	// are set aside (see AllClearOnly).
	if len(ev.PriorReports) > 0 {
		return judgeArmStandingActivity
	}
	//
	// No arm selects for the contradiction question (Contradicts): it is
	// asked of every turn some arm already put in front of the judge. The
	// commonest shape of it, a reply overruling the person with nothing run,
	// is the no-tools arm's. A clean turn that ran tools stays unjudged, as
	// it always has, so the question costs no call of its own.
	return ""
}

const judgeArmStandingActivity = "standing activity"

// AllClearOnly reports whether this turn was selected only because standing
// reports were in front of it. The judge asks such a turn the all-clear
// question alone; a broken promise or leaked machinery found on it is not
// acted on, since the arms that look for those did not pick it. A method
// rather than an exported arm name, so the host asks the pre-filter instead
// of comparing a copy of its label.
func (ev TurnClaimEvidence) AllClearOnly() bool {
	return ev.JudgeArm() == judgeArmStandingActivity
}

// turnRanProducer reports whether any call was to a tool that exists to make
// something for the user. Kept here rather than taking the app's list because
// the loop needs an answer before any app hook is consulted; hosts with other
// producers get them covered by the no-tools and tool-error arms above.
func turnRanProducer(calls []string) bool {
	for _, c := range calls {
		// A call refused before it ran made nothing.
		if strings.Contains(c, " [REFUSED before it ran:") {
			continue
		}
		// A failed call carries " [FAILED: ...]" after its label. Cut there
		// first: tool labels never contain a space, so the first one ends the
		// label whatever follows it.
		if i := strings.IndexByte(c, ' '); i >= 0 {
			c = c[:i]
		}
		// Entries are labels now ("image/edit"), so match the tool half. Left
		// as an exact switch on the name rather than a prefix test: "video"
		// must not be matched by a tool called "videoconference".
		if i := strings.IndexByte(c, '/'); i >= 0 {
			c = c[:i]
		}
		switch strings.ToLower(strings.TrimSpace(c)) {
		case "image", "generate_image", "find_image", "fetch_image", "video", "download_video", "create_docx":
			return true
		}
	}
	return false
}

// judgeTurnClaim runs the app's judge when the evidence warrants it. Returns a
// verdict only when the judge actually convicted.
func judgeTurnClaim(cfg AgentLoopConfig, ev TurnClaimEvidence) (TurnClaimVerdict, bool) {
	if cfg.TurnClaimJudge == nil || !turnClaimWorthJudging(ev) {
		return TurnClaimVerdict{}, false
	}
	v, ok := cfg.TurnClaimJudge(ev)
	if ok && strings.TrimSpace(v.Overturned) != "" {
		// The findings are cleared, the account of how they were reached is
		// not: the readings and the recorder travel with the overturn, or the
		// one outcome most worth reviewing arrives with nothing to review.
		return TurnClaimVerdict{Overturned: v.Overturned, Readings: v.Readings, Acted: v.Acted}, false
	}
	if !ok || !v.found() {
		return TurnClaimVerdict{}, false
	}
	return v, true
}

// found reports whether a verdict carries any finding to act on.
func (v TurnClaimVerdict) found() bool {
	return v.Unkept || strings.TrimSpace(v.Machinery) != "" || strings.TrimSpace(v.AllClear) != "" ||
		strings.TrimSpace(v.Contradicts) != ""
}

// unkeptClaimCorrection is what the loop tells a model whose reply the judge
// convicted.
//
// On a turn that ran nothing it asks for a REWRITE and nothing else. The
// correction used to offer "do it NOW with a real tool call" on every turn,
// and on a turn that had done nothing the only way to make a sentence true is
// to go and do something: a scheduled greeting convicted for "Wishing you a
// pleasant evening" answered by calling notify_owner, and the owner's phone
// got a text nobody had asked for. A judge's verdict is a claim about the
// reply's words, so the remedy is the words. A correction must never be the
// reason an agent sends something to somebody.
//
// A turn that DID work keeps the offer: a claim there is usually the last step
// of that work left undone, and the tools it was already using are the way to
// finish it.
//
// So does a turn where the person asked for exactly what the claim says
// (asked: the judge's Requested, on a turn someone is attending). The
// correction is then still not the reason anything is sent: the person's
// request is, and the correction holds the agent to that request alone.
func unkeptClaimCorrection(v TurnClaimVerdict, didWork, asked bool) string {
	if !didWork && asked {
		return fmt.Sprintf("Your reply says: %q. That did not happen: %s. The person asked you for exactly this, so do it now with a real tool call, then reply with what actually happened. "+
			"Do only what they asked: nothing else may be sent, posted or delivered because of this correction. "+
			"If no tool you have can do it, say plainly that you could not and why. Do not ask them to confirm a request they already made. "+withdrawnReplyRule,
			v.Claim, v.Why)
	}
	if !didWork {
		return fmt.Sprintf("Your reply says: %q. That did not happen: %s. This turn ran nothing, so rewrite the reply to say only what is true. "+
			"Do not call a tool to make the sentence come true: this is a correction to your wording, not a request to act, and nothing may be sent, posted or delivered because of it. "+
			"If the user asked for something you have not done, say plainly that you have not done it. "+withdrawnReplyRule,
			v.Claim, v.Why)
	}
	return fmt.Sprintf("Your reply says: %q. That did not happen: %s. The user reads your words and gets nothing else; nothing runs after your turn ends. "+
		"Either do it NOW with a real tool call, or rewrite the reply to say plainly what actually happened and what you could not do. "+withdrawnReplyRule,
		v.Claim, v.Why)
}

// withdrawnReplyRule closes both corrections. The struck reply is withdrawn,
// and on a channel it never reached the person at all, so a rewrite that
// answers it reads as an apology for nothing. Observed on an iMessage channel:
// the only message sent began "My bad on that last line", about a line the
// person never got, and quoted the claim back ("no 'I'm on it' until I do").
const withdrawnReplyRule = "That reply is withdrawn: the person gets the one you write now in its place, so write it as your first and only reply to their message. " +
	"Never refer to the withdrawn one (no \"that last line\", \"my bad\", \"to correct myself\"), do not apologize, do not quote or restate the claim, and do not promise it for later."

// Budgets for the tool-result excerpts both judges read. Deliberately generous
// against the alternative: the whole evidence message is otherwise a couple of
// KB on a worker-tier call, while ONE wrong conviction costs a retracted reply
// plus a full extra round of the real turn — six figures of tokens in the
// session that motivated this. Paying a few KB per judge call to stop that is
// not a close trade.
const (
	// toolOutputExcerptMax is per result, split head and tail.
	toolOutputExcerptMax = 600
	// toolOutputEvidenceBudget caps the block across all results. When the
	// turn ran more than fits, the OLDEST are dropped: a reply's claims rest
	// overwhelmingly on the last things that happened, and the judge is told
	// how many were left out so a gap never reads as "nothing ran".
	toolOutputEvidenceBudget = 6000
)

// toolResultExcerpt renders a tool result for a judge: head AND tail, with the
// middle elided.
//
// Head-only truncation is what a log wants and the wrong shape here. A
// framework tool result leads with the outcome and then appends the advisory
// notes that actually matter — what was dropped, what does not resolve, what
// existing sessions will do — and those sit in the tail. Both quotes that would
// have acquitted the replies in the motivating session were past a 300-char
// head.
func toolResultExcerpt(content string, max int) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(content)), " ")
	if max < 16 {
		max = 16
	}
	if len(s) <= max {
		return s
	}
	// Split unevenly: the head has to establish WHICH call this was, the tail
	// carries the notes, so the tail gets the larger share.
	head := max / 3
	tail := max - head
	return textutil.HeadBytes(s, head) + " ...[" + strconv.Itoa(len(s)-max) + " chars elided]... " + textutil.TailBytes(s, tail)
}

// toolOutputEvidence renders the per-call excerpts into the block a judge
// reads, dropping the oldest entries when they exceed the budget. The returned
// string is empty when there is nothing to show.
func toolOutputEvidence(outputs []string) string {
	if len(outputs) == 0 {
		return ""
	}
	// Walk backwards so the newest entries are the ones that survive.
	keep, used := 0, 0
	for i := len(outputs) - 1; i >= 0; i-- {
		used += len(outputs[i]) + 3
		if used > toolOutputEvidenceBudget && keep > 0 {
			break
		}
		keep++
	}
	var b strings.Builder
	b.WriteString("WHAT THOSE CALLS RETURNED, in the same order")
	if dropped := len(outputs) - keep; dropped > 0 {
		fmt.Fprintf(&b, " (the %d oldest omitted for length; they ran, and this is not evidence they returned nothing)", dropped)
	}
	b.WriteString(":\n")
	for _, o := range outputs[len(outputs)-keep:] {
		fmt.Fprintf(&b, "- %s\n", o)
	}
	return b.String()
}

// ReturnsBlock renders what this turn's calls returned, for a judge prompt.
//
// A method rather than a package function on purpose: the evidence knows its
// own outputs, and core's export ceiling charges for a top-level symbol while a
// method on a type that is already exported costs nothing. Both judges share
// the one renderer so the budget and the head-and-tail excerpting cannot drift
// apart between them.
func (ev TurnClaimEvidence) ReturnsBlock() string { return toolOutputEvidence(ev.ToolOutputs) }

// contradictionCorrection is what the loop tells a model that told the person
// they were wrong without checking. Not a rewrite only, unlike the all-clear
// one: the first remedy it offers is the lookup itself.
func contradictionCorrection(claim, userSaid string) string {
	said := ""
	if s := strings.TrimSpace(userSaid); s != "" {
		said = fmt.Sprintf(" (they said: %q)", s)
	}
	return fmt.Sprintf("Your reply says: %q. That tells the person they are wrong%s, and nothing this turn checked it. "+
		"What you learned in training may be out of date: today's date is on their message, and things scheduled or expected may have happened since. "+
		"If a tool you have can check it, check it now and answer from what it returns. "+
		"If nothing can, do not tell them they are wrong: say you are not sure, or ask what they saw. "+withdrawnReplyRule,
		claim, said)
}

// allClearCorrection is what the loop tells a model that called things clear
// against its own standing activity. A rewrite and nothing else: the lines
// are still background, and a correction must never be the reason an agent
// goes and acts on one.
func allClearCorrection(claim, against string) string {
	return fmt.Sprintf("Your reply says: %q. Your standing activity reports otherwise: %q. Send the reply again without calling things quiet or clear: say briefly what that report says, in a sentence, and keep the rest of the reply as it was. Do not act on it or look into it unless the person asks.", claim, against)
}
