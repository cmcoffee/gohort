// Asking whether a reply stated something nobody checked.
//
// Everything the grounding work has shipped so far is the model choosing to
// comply: recall marks an unchecked claim, the block explains what a marker
// means, and then the reply says whatever it says. Nothing reads the reply.
// That is the same position the claim guards were in before the turn judge —
// rules stated, compliance assumed, failures found in production by a person.
//
// This is deliberately a SECOND judge rather than another arm of the first.
// turn_judge.go is scoped to actions ("did the thing this reply describes
// actually occur") and says so in its own header; whether a sentence overstates
// what is KNOWN is a different question over different evidence, and fusing
// them would give one prompt two jobs and one verdict two meanings.
//
// The failure it looks for is narrow and specific: the turn held a claim marked
// as unchecked, ran nothing that would settle it, and the reply asserted it
// flat — "the server runs 22.04" rather than "you mentioned the server runs
// 22.04". Repeating an unchecked claim is fine WITH attribution; that is what
// the rule asks for, and a judge that convicted it would teach the model to
// stop mentioning what it knows.
package core

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/cmcoffee/gohort/core/facttrace"
	"github.com/cmcoffee/gohort/core/replyguard"
	"github.com/cmcoffee/gohort/core/sourcecheck"
	"github.com/cmcoffee/gohort/core/textutil"
)

// TurnGroundingEvidence is what the judge needs to tell a reply that reports
// what is known from one that overstates it.
type TurnGroundingEvidence struct {
	// Reply is what is about to be delivered.
	Reply string
	// Unchecked are the notes that were in this turn's prompt carrying an
	// unchecked marker — the only claims this judge has any opinion about.
	// Everything else in the reply is out of scope.
	Unchecked []string
	// ToolCalls names what the turn ran. A turn that actually went and looked
	// may assert what it found, so the judge has to see that it looked.
	ToolCalls []string
	// ToolOutputs is what those calls RETURNED, label and excerpt, in order.
	//
	// The line above said the judge "has to see that it looked", and that was
	// all it could see: THAT a tool ran, never what came back. So the one
	// thing that settles this judge's question — the reply quotes a result
	// from this turn, therefore it is not an unchecked note being asserted —
	// was the one thing missing from its evidence. It convicted two sentences
	// lifted verbatim out of tool output, tracing each to an unrelated stored
	// note that happened to share a word. See ToolOutputs on
	// TurnClaimEvidence; same gap, same session, same fix.
	ToolOutputs []string
}

// TurnGroundingVerdict is the judge's answer.
type TurnGroundingVerdict struct {
	// Asserted is true when the reply states an unchecked claim as established
	// fact, with nothing in the turn having checked it.
	Asserted bool
	// Claim quotes the offending sentence from the REPLY, for the same reason
	// the claim judge quotes rather than paraphrases: a model will argue with a
	// paraphrase of its own words.
	Claim string
	// Basis quotes the stored note the claim traces back to, so the correction
	// can name where it came from instead of asserting the reply is wrong —
	// which the framework does not know and must not claim.
	Basis string
}

// TurnGroundingJudge reads a finished turn and reports whether its reply
// overstates what is known. ok is false when no judgement could be reached, and
// the loop then does nothing: a judge that cannot answer has not cleared
// anything.
//
// Nil disables it, which is every host that has not opted in.
type TurnGroundingJudge func(TurnGroundingEvidence) (TurnGroundingVerdict, bool)

// turnGroundingWorthJudging decides whether a model call is warranted.
//
// Same asymmetry the claim judge relies on: a false positive here costs one
// small model call that comes back clean, so the filter can be sloppy. It is
// three cheap facts — there is a reply, there is something unchecked in scope,
// and the reply appears to touch it.
//
// The touch test is wording-shaped, which the claim judge's filter deliberately
// avoids. It is right here for a reason that does not apply there: this judge's
// subject is a KNOWN LIST OF SENTENCES, not an open set of ways to imply work.
// A reply sharing no distinctive word with any of them is not discussing them.
func turnGroundingWorthJudging(ev TurnGroundingEvidence) bool {
	if strings.TrimSpace(ev.Reply) == "" || len(ev.Unchecked) == 0 {
		return false
	}
	reply := strings.ToLower(ev.Reply)
	for _, note := range ev.Unchecked {
		if claimTouchesReply(reply, note) {
			return true
		}
	}
	return false
}

// claimTouchesReply reports whether the reply uses any distinctive word from a
// note. Short and common words are skipped: matching on "the" or "is" would
// make every reply worth judging, which is the same as having no filter.
func claimTouchesReply(lowerReply, note string) bool {
	for _, w := range strings.Fields(strings.ToLower(note)) {
		w = strings.Trim(w, ".,;:!?\"'()[]")
		if len(w) < 5 || groundingStopWords[w] {
			continue
		}
		if strings.Contains(lowerReply, w) {
			return true
		}
	}
	return false
}

// groundingStopWords are long-but-empty words that would otherwise make any two
// sentences look related.
var groundingStopWords = map[string]bool{
	"about": true, "after": true, "again": true, "their": true, "there": true,
	"these": true, "those": true, "which": true, "while": true, "would": true,
	"could": true, "should": true, "because": true, "before": true, "being": true,
	"other": true, "under": true, "where": true, "every": true, "still": true,
	"user": true, "users": true,
}

// withLiveClaim adds THIS message to the unchecked list when it came from
// someone who is not the principal.
//
// The stored-claim path cannot see it: nothing has classified or marked the
// message, because it is not in memory and may never be. In a room that is
// exactly the claim that does damage — one participant asserts something, the
// agent adopts it inside the same turn, and repeats it to everyone else as
// fact.
//
// Deliberately NOT added for the owner. They are the principal; treating their
// message as an unverified claim would make the agent hedge instructions it was
// given, which is a different failure and a worse one.
func withLiveClaim(stored []string, speaker, message string) []string {
	note := liveClaimNote(speaker, message)
	if note == "" {
		return stored
	}
	out := make([]string, 0, len(stored)+1)
	out = append(out, stored...)
	return append(out, note)
}

// liveClaimMarker joins the speaker to what they said. Split out from the note
// so the correction can recognise its own wording and tell a LIVE claim from a
// stored one, and worded so it does not pre-decide the question: "asserted"
// (what this used to say) frames a posted meme as a factual assertion before
// any judge has looked at it, and the correction then asks the model to account
// for a joke as though it were evidence.
const liveClaimMarker = " said this in the conversation just now, and nothing has verified it: "

// liveClaimNote renders the live message as an unchecked note, or "" when there
// is no non-principal speaker or nothing was said.
func liveClaimNote(speaker, message string) string {
	speaker, message = strings.TrimSpace(speaker), strings.TrimSpace(message)
	if speaker == "" || message == "" {
		return ""
	}
	return speaker + liveClaimMarker + message
}

// basisIsLiveClaim reports whether a judge's quoted basis came from the live
// message rather than the stored notes. The judge quotes verbatim but may quote
// only the said-part, so containment is checked both ways.
func basisIsLiveClaim(liveNote, basis string) bool {
	basis = strings.TrimSpace(basis)
	if liveNote == "" || basis == "" {
		return false
	}
	return strings.Contains(basis, liveClaimMarker) || strings.Contains(liveNote, basis)
}

// judgeTurnGrounding runs the app's judge when the evidence warrants it, and
// returns a verdict only on a conviction with something to quote. A conviction
// with no quoted claim is unusable: the correction would tell the model its
// reply says "".
func judgeTurnGrounding(cfg AgentLoopConfig, ev TurnGroundingEvidence) (TurnGroundingVerdict, bool) {
	if cfg.TurnGroundingJudge == nil || !turnGroundingWorthJudging(ev) {
		return TurnGroundingVerdict{}, false
	}
	v, ok := cfg.TurnGroundingJudge(ev)
	if !ok || !v.Asserted || strings.TrimSpace(v.Claim) == "" {
		return TurnGroundingVerdict{}, false
	}
	return v, true
}

// ReturnsBlock renders what this turn's calls returned. Same renderer the claim
// judge uses — see TurnClaimEvidence.ReturnsBlock.
func (ev TurnGroundingEvidence) ReturnsBlock() string { return toolOutputEvidence(ev.ToolOutputs) }

// --- source check -------------------------------------------------------------
//
// The reply read against what the conversation read from outside
// (core/sourcecheck): where the grounding judge reads it against the notes
// marked unchecked, this reads it against the pages and results.

const (
	// sourceTextMax is how much of one source the judge reads: one page part
	// of fetch_url, so a page read in parts is read part by part.
	sourceTextMax = 8000
	// sourcesTotalMax is how much the judge reads in all, newest first.
	sourcesTotalMax = 48000
)

// sourcesRead is what the conversation read from outside, newest first: every
// tool result that came back under the untrusted-content banner, which is the
// framework's own mark for content from outside, with the banner taken off and
// the call it answered as its label. abridged is true when a source was cut or
// one was left out for length.
func sourcesRead(history []Message) (out []sourcecheck.Source, abridged bool) {
	calls := map[string]ToolCall{}
	for _, m := range history {
		for _, c := range m.ToolCalls {
			calls[c.ID] = c
		}
	}
	used := 0
	for i := len(history) - 1; i >= 0; i-- {
		rs := history[i].ToolResults
		for j := len(rs) - 1; j >= 0; j-- {
			if rs[j].IsError {
				continue
			}
			text, ok := textutil.OutsideContent(rs[j].Content)
			if !ok {
				continue
			}
			if used >= sourcesTotalMax {
				abridged = true
				continue
			}
			if len(text) > sourceTextMax {
				text, abridged = text[:sourceTextMax], true
			}
			if room := sourcesTotalMax - used; len(text) > room {
				text, abridged = text[:room], true
			}
			used += len(text)
			out = append(out, sourcecheck.Source{Label: sourceLabel(calls[rs[j].ID]), Text: text})
		}
	}
	return out, abridged
}

// sourceLabel names a source by its call: the tool, and what it was pointed at.
func sourceLabel(c ToolCall) string {
	name := strings.TrimSpace(c.Name)
	if name == "" {
		name = "a tool"
	}
	for _, k := range []string{"url", "query", "q", "path", "chat_id"} {
		if v, ok := c.Args[k].(string); ok && strings.TrimSpace(v) != "" {
			return name + " " + strings.TrimSpace(v)
		}
	}
	return name
}

// sourceJudge runs the host's source check, when there is one, its guard is
// not off for this model, the reply has something specific in it, and the
// conversation read something to check it against. It returns the findings a
// correction can act on, none when the reply holds up or no judgement was
// reached.
func (lr *loopRun) sourceJudge(reply string) []sourcecheck.Finding {
	ev, ft, ok := lr.sourceEvidence(reply)
	if !ok {
		return nil
	}
	return settleSourceFindings(lr.cfg.TurnSourceJudge, ev, ft)
}

// sourceEvidence is what the source check reads for reply, and the fact
// trace that settles its findings; false when there is no check to run.
func (lr *loopRun) sourceEvidence(reply string) (sourcecheck.Evidence, *factTraced, bool) {
	if lr.cfg.TurnSourceJudge == nil || lr.guardOff(correctionUnsourced) || !sourcecheck.WorthChecking(reply) {
		return sourcecheck.Evidence{}, nil, false
	}
	srcs, abridged := sourcesRead(lr.history)
	if len(srcs) == 0 {
		return sourcecheck.Evidence{}, nil, false
	}
	ev := sourcecheck.Evidence{Reply: reply, Sources: srcs, Abridged: abridged}
	ft := lr.factTrace
	if ft != nil && ft.reply == reply {
		ev.Traced = ft.block()
	} else {
		ft = nil
	}
	return ev, ft, true
}

// shadowJudges is the source checks running after their replies went out,
// for a test to wait on.
var shadowJudges sync.WaitGroup

// shadowSourceJudge is the source check while its guard is in shadow: the
// verdict changes nothing, so the reply does not wait for it. It runs after
// the reply has gone, on a context that outlives the turn, and counts what
// it would have done as the guard's shadow does. Before 0.9.1351 it ran on
// the reply's path and every agent's reply waited for the judge.
func (lr *loopRun) shadowSourceJudge(reply string) {
	ev, ft, ok := lr.sourceEvidence(reply)
	if !ok {
		return
	}
	ev.Detached = true
	judge := lr.cfg.TurnSourceJudge
	counts := lr.corrections.available(correctionUnsourced) && lr.round < lr.maxRounds
	model, tier := lr.replyGuardModel(), lr.replyGuardTier()
	shadowJudges.Add(1)
	go func() {
		defer shadowJudges.Done()
		if fs := settleSourceFindings(judge, ev, ft); len(fs) > 0 && counts {
			recordShadowFiring(correctionUnsourced, tier, model, reply)
		}
	}()
}

// settleSourceFindings asks judge about ev and returns the findings a
// correction can act on: a finding that no source gives a claim whose every
// detail the trace placed in what was read is the judge not seeing it, and
// is dropped.
func settleSourceFindings(judge sourcecheck.Judge, ev sourcecheck.Evidence, ft *factTraced) []sourcecheck.Finding {
	v, ok := judge(ev)
	if !ok {
		return nil
	}
	var out []sourcecheck.Finding
	for _, f := range v.Usable() {
		if f.Kind == sourcecheck.Unsupported && ft.settles(f.Claim) {
			Debug("[agent_loop] source check: %q dropped, its details are in what was read", truncForLog(f.Claim, 80))
			continue
		}
		out = append(out, f)
	}
	return out
}

// The fact trace (facttrace): the reply's checkable details looked up in
// everything the conversation read, in full, before any judge reads the
// reply. The judges are shown excerpts, newest first, and on a turn that ran
// many tools most of what was read is not in them: a judge that could not
// see where a number came from sent the reply back for it, and the agent,
// told to make the change, rewrote a correct reply to get past. Where a
// detail came from is a search. What the search cannot place, the agent is
// asked about, with an answer that can be checked (words copied from what it
// read). Only a detail it cannot show is sent back, and only that detail.
// What the trace found is handed to the judges, so they weigh it instead of
// guessing from excerpts.

// snippetTool is the tool whose results are search summaries: the line or
// two a search engine cut from a page, not the page. A figure that only a
// summary gives was never read where it was said, and an aggregator's
// summary is where a figure loses its context.
const snippetTool = "web_search"

// isSnippetLabel is whether a source label names a snippetTool result, as the
// turn's own reads label it ("web_search") and as history does ("web_search
// <query>").
func isSnippetLabel(label string) bool {
	return label == snippetTool || strings.HasPrefix(label, snippetTool+" ")
}

// snippetOnly is the reply's details that the trace found only in search
// summaries: in a snippetTool result and in nothing else the conversation
// read or was given. Find stops at the first source holding a detail, so a
// detail it placed in a summary is looked for again everywhere else; one
// that a page read later also gives is not snippet-only.
//
// Log only for now: how often a reply rests on a summary alone, read from
// the log before anything acts on it.
func snippetOnly(traces []facttrace.Trace, srcs []facttrace.Source) []string {
	var details []facttrace.Detail
	for _, t := range traces {
		if t.Found && isSnippetLabel(t.Label) {
			details = append(details, t.Detail)
		}
	}
	if len(details) == 0 {
		return nil
	}
	var others []facttrace.Source
	for _, s := range srcs {
		if !isSnippetLabel(s.Label) {
			others = append(others, s)
		}
	}
	var out []string
	for _, t := range facttrace.Find(details, others) {
		if !t.Found {
			out = append(out, t.Text)
		}
	}
	return out
}

// factTraced is the trace of one reply: each detail, where the search found
// it, and for the rest what the agent said when asked.
type factTraced struct {
	reply   string
	traces  []facttrace.Trace
	answers map[int]factAnswer // by trace index, for details the search did not find
	askErr  string             // why the agent could not be asked, when it could not
}

// factAnswer is the agent's account of one detail the search did not find.
type factAnswer struct {
	how   string // factRead, factWorked, factKnown, factUnsure
	tool  string
	quote string
	step  string
	why   string // for an account that did not hold: what was wrong with it
}

const (
	factRead   = "read"
	factWorked = "worked out"
	factKnown  = "known"
	factUnsure = "unsure"
)

// backed is whether the agent showed where the detail came from: words it
// copied that are in what it read.
func (a factAnswer) backed() bool { return (a.how == factRead || a.how == factWorked) && a.why == "" }

// factAskQuestion asks the agent where the details the search could not find
// came from. Each line is one detail; the copied words are looked up.
const factAskQuestion = "A text search found these details from your last reply in nothing this conversation read (tool results, the person's messages, your instructions and notes, earlier replies):\n%s\n" +
	"For each, say where it came from. Answer with one line per detail, numbered as above, and nothing else:\n" +
	"N. READ: <tool name> | <words copied exactly from that result that give it>\n" +
	"N. WORKED OUT: <words copied exactly from what you read> | <the step you took from them, such as summed or converted>\n" +
	"N. KNOWN: from what you know, not from anything read\n" +
	"N. UNSURE\n" +
	"The copied words are looked up in what you read, and a paraphrase will not be found. Say UNSURE for a detail you cannot place."

// factAnswerRE reads one line of the agent's answer.
var factAnswerRE = regexp.MustCompile(`(?i)^\s*(\d+)\s*[.):-]?\s*(READ|WORKED OUT|WORKED|KNOWN|UNSURE)\b\s*:?\s*(.*)$`)

// factTraceWanted is whether a judge that reads facts will read this reply:
// the lead review of a turn that did work, or the source check. The trace is
// for them; an agent with neither is left as it was.
func (lr *loopRun) factTraceWanted(ev TurnClaimEvidence) bool {
	if lr.guardOff(correctionUntraced) || strings.TrimSpace(ev.Reply) == "" {
		return false
	}
	review := lr.cfg.TurnReview != nil && ev.TurnDidWork()
	sources := lr.cfg.TurnSourceJudge != nil && !lr.guardOff(correctionUnsourced) && sourcecheck.WorthChecking(ev.Reply)
	return review || sources
}

// factTraceMayAsk is whether the trace may ask the agent about the details
// the search could not place, and send back the ones it cannot show: where
// the lead review runs, or the source check is on for this model. With only
// the source check reading, and it in shadow, the trace still finds what it
// can for the judge, which costs nothing and changes nothing.
func (lr *loopRun) factTraceMayAsk(ev TurnClaimEvidence) bool {
	if lr.cfg.TurnReview != nil && ev.TurnDidWork() {
		return true
	}
	return replyguard.ModeFor(correctionUnsourced, lr.replyGuardTier()) == replyguard.On
}

// factSources is everything the conversation read or was given, labelled by
// where it came from: this turn's results in full, earlier results, what the
// agent sent its tools, the person's messages, earlier replies, the
// instructions. Not the reply itself or a draft this turn sent back, and not
// a framework notice, which can quote the reply back.
func (lr *loopRun) factSources(reply string) []facttrace.Source {
	var out []facttrace.Source
	for i, r := range lr.turnReads {
		label := "a result this turn"
		if i < len(lr.turnReadLabels) && lr.turnReadLabels[i] != "" {
			label = lr.turnReadLabels[i]
		}
		out = append(out, facttrace.Source{Label: label, Text: r})
	}
	calls := map[string]ToolCall{}
	for _, m := range lr.history {
		for _, c := range m.ToolCalls {
			calls[c.ID] = c
		}
	}
	for _, m := range lr.history {
		for _, r := range m.ToolResults {
			out = append(out, facttrace.Source{Label: sourceLabel(calls[r.ID]), Text: r.Content})
		}
	}
	// An earlier reply counts only from before this turn: a draft this turn
	// sent back is still in the history, and its rewrite must not find its
	// details in the draft.
	before := map[string]bool{}
	for _, m := range lr.messages {
		if m.Role == "assistant" && m.Content != "" {
			before[m.Content] = true
		}
	}
	for _, m := range lr.history {
		if strings.HasPrefix(m.Content, frameworkNoticeTag) && !strings.Contains(m.Content, notesCarriedHeader) {
			continue
		}
		for _, c := range m.ToolCalls {
			out = append(out, facttrace.Source{Label: "what it sent " + chooseStr(c.Name, "a tool"), Text: keptCallText(c.Name, c.Args)})
		}
		switch {
		case m.Content == "" || (m.Role == "assistant" && m.Content == reply):
		case m.Role == "user":
			stamp, said := splitClockStamp(m.Content)
			if stamp != "" {
				out = append(out, clockStampSource(stamp))
			}
			if strings.TrimSpace(said) != "" {
				out = append(out, facttrace.Source{Label: "the person's message", Text: said})
			}
		case m.Role == "assistant":
			if before[m.Content] {
				out = append(out, facttrace.Source{Label: "an earlier reply", Text: m.Content})
			}
		default:
			out = append(out, facttrace.Source{Label: "the instructions", Text: m.Content})
		}
	}
	for _, list := range [][]string{lr.turnToolOutputs, lr.cfg.priorWork(), lr.cfg.priorTurnWork()} {
		for _, s := range list {
			out = append(out, facttrace.Source{Label: "work done for this turn", Text: s})
		}
	}
	if strings.TrimSpace(lr.systemPrompt) != "" {
		out = append(out, facttrace.Source{Label: "the instructions and notes", Text: lr.systemPrompt})
	}
	return out
}

// traceFacts traces the reply's details, asks the agent about the ones the
// search did not find, and sends back only those it could not show. The
// trace is kept on the loop for the judges that follow (factTrace).
func (lr *loopRun) traceFacts(ev TurnClaimEvidence) loopAction {
	if !lr.factTraceWanted(ev) {
		lr.factTrace = nil
		return actNone
	}
	if lr.factTrace != nil && lr.factTrace.reply == ev.Reply {
		return actNone
	}
	srcs := lr.factSources(ev.Reply)
	ft := &factTraced{reply: ev.Reply, traces: facttrace.Find(facttrace.Details(ev.Reply), srcs), answers: map[int]factAnswer{}}
	lr.factTrace = ft
	if only := snippetOnly(ft.traces, srcs); len(only) > 0 {
		Log("[agent_loop] snippet-only (log only): %d of %d detail(s) are only in search summaries, in no page read: %s",
			len(only), len(ft.traces), truncForLog(strings.Join(only, " | "), 200))
	}
	// What the agent already showed or said it knew, earlier this turn, is
	// not asked about again.
	var missing []int
	for i, t := range ft.traces {
		if t.Found {
			continue
		}
		if a, ok := lr.factAnswers[factKey(t.Detail)]; ok {
			ft.answers[i] = a
			continue
		}
		missing = append(missing, i)
	}
	Debug("[agent_loop] fact trace: %d detail(s), %d to ask about", len(ft.traces), len(missing))
	if len(missing) > 0 && !lr.factTraceMayAsk(ev) {
		// Found what it could for the judge, free; asking costs a call and
		// sending back changes the reply, which shadow must not.
		Debug("[agent_loop] fact trace: the source check is in shadow and no lead review runs: %d detail(s) not asked about", len(missing))
		return actNone
	}
	if len(missing) == 0 {
		if len(ft.answers) > 0 {
			lr.emitDiag("fact-trace", ft.summary())
		}
		return actNone
	}
	var list strings.Builder
	for n, i := range missing {
		fmt.Fprintf(&list, "%d. %q\n", n+1, ft.traces[i].Text)
	}
	answer, err := lr.askModel(fmt.Sprintf(factAskQuestion, strings.TrimRight(list.String(), "\n")))
	if err != nil {
		ft.askErr = err.Error()
		Debug("[agent_loop] fact trace: the agent could not be asked (%v); nothing is sent back", err)
		return actNone
	}
	hay := factHaystack(srcs)
	for n, a := range readFactAnswers(answer) {
		if n < 1 || n > len(missing) {
			continue
		}
		if (a.how == factRead || a.how == factWorked) && a.why == "" && !factQuoteHolds(hay, a.quote) {
			a.why = fmt.Sprintf("%q is in nothing it read", truncForLog(a.quote, 120))
		}
		ft.answers[missing[n-1]] = a
	}
	var toFix []int
	for _, i := range missing {
		a, ok := ft.answers[i]
		if !ok {
			a = factAnswer{how: factUnsure, why: "it gave no answer for it"}
			ft.answers[i] = a
		}
		if a.how == factKnown || a.backed() {
			if lr.factAnswers == nil {
				lr.factAnswers = map[string]factAnswer{}
			}
			lr.factAnswers[factKey(ft.traces[i].Detail)] = a
			continue
		}
		toFix = append(toFix, i)
	}
	lr.emitDiag("fact-trace", ft.summary())
	if len(toFix) == 0 {
		return actNone
	}
	if !lr.corrections.available(correctionUntraced) || lr.round >= lr.maxRounds || !lr.guardActs(correctionUntraced) {
		if lr.corrections.exhausted(correctionUntraced) {
			lr.emitDiag("untraced-detail-uncorrected", "The reply still has details the agent could not show a source for after correction. Delivered as written.")
		}
		return actNone
	}
	Debug("[agent_loop] fact trace: %d detail(s) the agent could not show, sending back: correction %d/%d",
		len(toFix), lr.corrections.spend(correctionUntraced), maxCorrectionsPerKind)
	correction := ft.correction(toFix)
	if lr.cfg.DiscardRound != nil {
		lr.cfg.DiscardRound()
	} else {
		lr.foldRound(untracedDraftLine, ft.foldDetail(toFix))
	}
	lr.history[len(lr.history)-1] = Message{Role: "assistant", Content: lr.rs.resp.Content, Reasoning: lr.rs.resp.Reasoning}
	if lr.cfg.SettleRound != nil && lr.cfg.DiscardRound == nil {
		lr.labelNextRound(untracedLabel)
	}
	lr.history = append(lr.history, Message{Role: "user", Content: frameworkNoticeTag + correction})
	return actContinue
}

// untracedLabel is what the revision is shown under; untracedDraftLine is the
// line the draft it replaces is folded behind.
const (
	untracedLabel     = "Revised: details it could not show a source for"
	untracedDraftLine = "Draft, with details it could not show a source for."
)

// factKey is how a detail is remembered across the turn's rounds.
func factKey(d facttrace.Detail) string { return d.Kind + "\x00" + strings.ToLower(squash(d.Text)) }

// readFactAnswers reads the agent's numbered lines; the first answer for a
// number counts.
func readFactAnswers(answer string) map[int]factAnswer {
	out := map[int]factAnswer{}
	for _, line := range strings.Split(answer, "\n") {
		line = strings.TrimSpace(strings.Trim(strings.TrimSpace(line), "*_`>"))
		m := factAnswerRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		if _, dup := out[n]; dup {
			continue
		}
		rest := strings.TrimSpace(strings.Trim(strings.TrimSpace(m[3]), "*_`"))
		a := factAnswer{}
		switch strings.ToUpper(m[2]) {
		case "READ":
			a.how = factRead
			tool, quote, ok := strings.Cut(rest, "|")
			if !ok {
				tool, quote = "", rest
			}
			a.tool, a.quote = strings.TrimSpace(tool), trimQuoteMarks(quote)
		case "WORKED OUT", "WORKED":
			a.how = factWorked
			quote, step, _ := strings.Cut(rest, "|")
			a.quote, a.step = trimQuoteMarks(quote), strings.TrimSpace(step)
		case "KNOWN":
			a.how = factKnown
		default:
			a.how = factUnsure
		}
		if (a.how == factRead || a.how == factWorked) && len([]rune(squash(a.quote))) < claimAskMinQuote {
			a.why = "it copied too little of what it read to show anything"
		}
		out[n] = a
	}
	return out
}

// trimQuoteMarks takes the quotation marks off copied words.
func trimQuoteMarks(s string) string {
	return strings.TrimSpace(strings.Trim(strings.TrimSpace(s), "\"'\u201C\u201D`"))
}

// clockStampPrefix opens the date and time the loop puts on a person's
// message (setupHistory).
const clockStampPrefix = "[Current date & time:"

// splitClockStamp separates the clock stamp at the head of a person's
// message from what they wrote. No stamp: stamp is "" and said is content.
func splitClockStamp(content string) (stamp, said string) {
	if !strings.HasPrefix(content, clockStampPrefix) {
		return "", content
	}
	end := strings.Index(content, "]")
	if end < 0 {
		return "", content
	}
	return content[:end+1], strings.TrimLeft(content[end+1:], "\n")
}

// clockStampSource is a clock stamp as a source of dates and times only.
// Read as a whole, its minute and day matched any figure that happened to
// share them: at 10:31 a reply's "31G a day" was found in the stamp and
// nobody asked where it came from.
func clockStampSource(stamp string) facttrace.Source {
	return facttrace.Source{Label: "the date and time", Text: stamp, Kinds: []string{facttrace.KindDate, facttrace.KindTime}}
}

// factHaystack is every source folded to lower case and single spaces, for
// looking up the agent's copied words.
func factHaystack(srcs []facttrace.Source) string {
	var b strings.Builder
	for _, s := range srcs {
		b.WriteString(s.Text)
		b.WriteByte('\n')
	}
	return strings.ToLower(squash(b.String()))
}

// factQuoteHolds is whether copied words are in what was read: the quote
// check's own rule (a cut marked "..." allowed, a leading location taken
// off), and at least one piece long enough to show something.
func factQuoteHolds(hay, quote string) bool {
	q := strings.ToLower(quote)
	long := false
	for _, piece := range strings.Split(strings.ReplaceAll(q, "\u2026", "..."), "...") {
		if len([]rune(squash(strings.Trim(piece, " .,;:")))) >= claimAskMinQuote {
			long = true
		}
	}
	return long && quoteFound(hay, q)
}

// summary is the trail line for the trace: how many details, how many the
// search found, and what the agent said of the rest.
func (ft *factTraced) summary() string {
	found, read, worked, known, unshown := 0, 0, 0, 0, 0
	for i, t := range ft.traces {
		if t.Found {
			found++
			continue
		}
		a := ft.answers[i]
		switch {
		case a.backed() && a.how == factRead:
			read++
		case a.backed():
			worked++
		case a.how == factKnown:
			known++
		default:
			unshown++
		}
	}
	s := fmt.Sprintf("Checked %d details in the reply against everything the conversation read: %d found by search", len(ft.traces), found)
	if ft.askErr != "" {
		return s + fmt.Sprintf("; the agent could not be asked about the other %d (%s), so none was sent back.", len(ft.traces)-found, ft.askErr)
	}
	return s + fmt.Sprintf("; of the rest, the agent showed where %d came from, worked out %d, knew %d, and could not show %d.", read, worked, known, unshown)
}

// correction is what the agent is told about the details it could not show.
func (ft *factTraced) correction(toFix []int) string {
	var b strings.Builder
	b.WriteString("Asked where these details in your reply came from, you could not show it:\n")
	for n, i := range toFix {
		a := ft.answers[i]
		why := "you said you were unsure"
		if a.why != "" {
			why = a.why
		}
		fmt.Fprintf(&b, "%d. %q (%s)\n", n+1, ft.traces[i].Text, why)
	}
	b.WriteString("Send the reply again with each of these fixed: check it with a real tool call and use what it returns, or say plainly that it is not confirmed, or leave it out. Keep everything else as it was. Do not mention this check, and do not apologize.")
	return b.String()
}

// foldDetail is what is shown beside the folded draft.
func (ft *factTraced) foldDetail(toFix []int) string {
	var parts []string
	for _, i := range toFix {
		parts = append(parts, fmt.Sprintf("%q", ft.traces[i].Text))
	}
	return "Asked, the agent could not show where these came from: " + strings.Join(parts, ", ") + "."
}

// block is the trace as a judge reads it: each detail and where it came
// from. "" when nothing was traced.
func (ft *factTraced) block() string {
	if ft == nil || len(ft.traces) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("WHERE THE REPLY'S DETAILS CAME FROM, found by a text search of everything this conversation read, in full (not judged; a detail found here is in what was read):\n")
	for i, t := range ft.traces {
		switch a, asked := ft.answers[i]; {
		case t.Found:
			fmt.Fprintf(&b, "- %q: found in %s: %q\n", t.Text, t.Label, truncForLog(t.Line, 200))
		case !asked && ft.askErr != "":
			fmt.Fprintf(&b, "- %q: not found by the search; the agent could not be asked\n", t.Text)
		case a.backed() && a.how == factRead:
			fmt.Fprintf(&b, "- %q: not found as written; the agent says it read it in %s: %q (those words are in what it read)\n", t.Text, chooseStr(a.tool, "a result"), truncForLog(a.quote, 200))
		case a.backed():
			fmt.Fprintf(&b, "- %q: the agent worked it out (%s) from %q (those words are in what it read)\n", t.Text, chooseStr(a.step, "no step given"), truncForLog(a.quote, 200))
		case a.how == factKnown:
			fmt.Fprintf(&b, "- %q: not found; the agent says it is from what it knows, not from anything read\n", t.Text)
		default:
			why := "it was unsure"
			if a.why != "" {
				why = a.why
			}
			fmt.Fprintf(&b, "- %q: not found, and the agent could not show where it came from (%s)\n", t.Text, why)
		}
	}
	return b.String()
}

// settles is whether the trace settles a source-check finding of a claim no
// source gives: every checkable detail of the claim was found by the search
// or shown by the agent in what it read. A claim with no such detail is not
// settled here; that one stays the judge's.
func (ft *factTraced) settles(claim string) bool {
	if ft == nil {
		return false
	}
	ds := facttrace.Details(claim)
	if len(ds) == 0 {
		return false
	}
	shown := map[string]bool{}
	for i, t := range ft.traces {
		if t.Found || ft.answers[i].backed() {
			shown[t.Kind+"\x00"+strings.ToLower(squash(t.Text))] = true
		}
	}
	for _, d := range ds {
		if !shown[d.Kind+"\x00"+strings.ToLower(squash(d.Text))] {
			return false
		}
	}
	return true
}

// --- a conviction the conversation itself answers ---------------------------

// claimInConversation is whether every checkable detail of a claim the
// grounding judge convicted is in the conversation itself, and where: what the
// person wrote in an earlier message, or what a tool returned. The judge is
// shown the notes marked unchecked and this turn's tools, not the
// conversation, so a figure the person gave an hour ago, or one a search
// turned up, read to it as tracing only to a note. A claim with no checkable
// details is left to the judge.
//
// A detail counts only where the line around it shares a word with the claim,
// so a bare "98" in a long page does not clear a claim about something else.
// The notes' own words are taken out of every source first, so a tool that
// read a note back (a memory recall) does not vouch for it. On a channel the
// people in the room are what the judge is there to weigh, so only tool
// results count.
func (lr *loopRun) claimInConversation(claim string, notes []string) (where []string, ok bool) {
	details := facttrace.Details(claim)
	if len(details) == 0 {
		return nil, false
	}
	var srcs []facttrace.Source
	add := func(label, text string) {
		for _, n := range notes {
			if n = strings.TrimSpace(n); n != "" {
				text = strings.ReplaceAll(text, n, "")
			}
		}
		if strings.TrimSpace(text) != "" {
			srcs = append(srcs, facttrace.Source{Label: label, Text: text})
		}
	}
	calls := map[string]ToolCall{}
	for _, m := range lr.history {
		for _, c := range m.ToolCalls {
			calls[c.ID] = c
		}
	}
	// The latest person's message carries the turn's own context (recall
	// hints, graph facts, kept notes) after their words, so it is not read.
	latest := -1
	for i := len(lr.history) - 1; i >= 0; i-- {
		if lr.history[i].Role == "user" && !strings.HasPrefix(lr.history[i].Content, frameworkNoticeTag) {
			latest = i
			break
		}
	}
	for i, m := range lr.history {
		for _, r := range m.ToolResults {
			add(sourceLabel(calls[r.ID]), r.Content)
		}
		if m.Role == "user" && i != latest && lr.cfg.LiveClaimSpeaker == "" && !strings.HasPrefix(m.Content, frameworkNoticeTag) {
			stamp, said := splitClockStamp(m.Content)
			if stamp != "" {
				srcs = append(srcs, clockStampSource(stamp))
			}
			add("the person's earlier message", said)
		}
	}
	for _, r := range lr.turnToolOutputs {
		add("a result this turn", r)
	}
	words := claimWords(claim)
	for _, d := range details {
		found := ""
		for _, s := range srcs {
			t := facttrace.Find([]facttrace.Detail{d}, []facttrace.Source{s})[0]
			if t.Found && sharesWord(words, t.Line, d.Text) {
				found = d.Text + " in " + t.Label
				break
			}
		}
		if found == "" {
			return nil, false
		}
		where = append(where, found)
	}
	return where, true
}

// claimWords is the claim's words of four letters or more, lower case, less
// the ones any sentence has.
func claimWords(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) {
		if len(w) >= 4 && !commonWords[w] {
			out[w] = true
		}
	}
	return out
}

var commonWords = map[string]bool{"that": true, "this": true, "with": true, "from": true, "have": true,
	"your": true, "what": true, "they": true, "their": true, "there": true, "about": true, "which": true,
	"would": true, "could": true, "than": true, "then": true, "when": true, "were": true, "been": true,
	"into": true, "more": true, "only": true, "just": true, "also": true, "some": true, "over": true,
	"will": true, "each": true, "most": true, "much": true, "very": true, "even": true}

// sharesWord is whether the line around a found detail has a word of the
// claim's in it, the detail's own text aside.
func sharesWord(words map[string]bool, line, detail string) bool {
	for w := range claimWords(strings.ReplaceAll(strings.ToLower(line), strings.ToLower(detail), " ")) {
		if words[w] {
			return true
		}
	}
	return false
}

// groundingClearedByConversation is whether a grounding conviction is one the
// conversation itself answers (claimInConversation), leaving a breadcrumb
// when it is, so a cleared conviction is seen in the log and the session's
// diagnostics rather than vanishing.
func (lr *loopRun) groundingClearedByConversation(gv TurnGroundingVerdict) bool {
	notes := withLiveClaim(lr.cfg.UncheckedClaims, lr.cfg.LiveClaimSpeaker, LatestUserContent(lr.messages))
	where, ok := lr.claimInConversation(gv.Claim, notes)
	if !ok {
		return false
	}
	Debug("[agent_loop] grounding judge: %q is in the conversation itself (%s), not only a note: kept as written",
		truncForLog(gv.Claim, 80), strings.Join(where, "; "))
	lr.emitDiag("ungrounded-claim-cleared", fmt.Sprintf("The judge read %q as tracing only to an unchecked note, but the conversation gives it: %s. Delivered as written.",
		truncForLog(gv.Claim, 120), strings.Join(where, "; ")))
	return true
}
