package core

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cmcoffee/gohort/core/replyguard"
)

// deliveryMarkerRe matches the framework's own "send this file" marker. Shared
// by the phantom-delivery check and the stripper below so the two can never
// disagree about what a delivery claim looks like.
var deliveryMarkerRe = regexp.MustCompile(`\[ATTACH:\s*[^\]]*\]`)

// Correction kinds. One allowance each — a phantom delivery and an orphaned
// tool-call tag are unrelated failures, and spending one must not disarm the
// other. Named constants so a typo can't silently mint a fresh allowance.
const (
	correctionOrphanedXML     = "orphaned-xml"
	correctionPhantomDelivery = "phantom-delivery"
	correctionFakeToolCode    = "fake-tool-code"
	correctionActionPromise   = "action-promise"
	correctionAnnouncedCall   = "announced-call"
	correctionToolMention     = "tool-mention"
	correctionCollapse        = "reasoning-collapse"
	correctionGiveUp          = "giveup-with-errors"
	correctionUnkeptClaim     = "unkept-claim"
	correctionUngrounded      = "ungrounded-claim"
	correctionMachinery       = "machinery-leak"
	correctionTruncated       = "output-truncated"
	correctionFinishCheck     = "finish-check"
	correctionRoleBreak       = "role-break"
	correctionMalformedCall   = "malformed-call"
	correctionUnfinished      = "unfinished-reply"
	correctionLeadReview      = "lead-review"
	correctionUnsourced       = "unsourced-claim"
	correctionUnreadQuote     = "unread-quote"
	correctionAllClear        = "all-clear-against-alerts"
	correctionContradicts     = "contradicts-unchecked"
	correctionUntraced        = "untraced-detail"
)

const (
	// maxCorrectionsPerKind is how many times ONE problem gets re-prompted.
	// Two is enough to nudge a stuck turn; a third attempt on the same fault is
	// a model that isn't going to move.
	maxCorrectionsPerKind = 2
	// maxCorrectionsPerTurn is the ceiling across every kind together, so a
	// turn going wrong in many ways at once still terminates. Set above
	// 2×kinds deliberately: the point is to stop a spiral, not to ration
	// guards against each other.
	maxCorrectionsPerTurn = 6
	// maxReplyRewritesPerTurn is how many times a turn's reply may be sent
	// back to be rewritten, whichever checks ask: the source check, the claim
	// and plumbing judges, the grounding check, the lead review, a finish
	// check, a broken role and the authored guards. Each keeps its own
	// allowance within it. Without it they stacked: on a log-bundle diagnosis
	// the source check and the lead review each sent the reply back twice.
	maxReplyRewritesPerTurn = 2
)

// mechanicalCorrections are the re-asks that fix how a reply came out rather
// than what it says (a cut-off reply, a malformed or announced tool call,
// stray tool markup): they do not count toward maxReplyRewritesPerTurn, which
// is about rewriting an answer. Every other kind, an authored guard's
// included, rewrites the reply.
var mechanicalCorrections = map[string]bool{
	correctionOrphanedXML: true, correctionPhantomDelivery: true, correctionFakeToolCode: true,
	correctionActionPromise: true, correctionAnnouncedCall: true, correctionToolMention: true,
	correctionCollapse: true, correctionGiveUp: true, correctionTruncated: true,
	correctionMalformedCall: true, correctionUnfinished: true,
}

// correctionBudget rations the loop's silent re-prompts.
//
// It used to be a single counter shared by every guard, and that had two
// distinct failures. Two corrections of UNRELATED kinds disarmed every other
// guard for the rest of the turn — an orphaned tool tag early on meant a false
// delivery claim later went uncorrected, though nothing about the first says
// anything about the second. And a guard that spent the budget on the SAME
// problem twice simply stopped firing, so the content it had judged wrong
// shipped, with the exhausted guard being the only thing that ever noticed.
//
// Observed: the phantom-delivery guard fired 1/2 and then 2/2 on one invented
// filename, the model rewrote the same claim both times, and the third one went
// out to the user — a claim the framework had already ruled false, twice.
type correctionBudget struct {
	spentByKind map[string]int
	spentTotal  int
	rewrites    int // the reply's rewrites this turn (maxReplyRewritesPerTurn)
	noted       map[string]bool // kinds that have already breadcrumbed their exhaustion
	// limit, when set, is a kind's own allowance (the admin's retries for the
	// tier serving the reply); zero or unset is maxCorrectionsPerKind.
	limit func(kind string) int
}

func (b *correctionBudget) allowance(kind string) int {
	if b.limit != nil {
		if n := b.limit(kind); n > 0 {
			return n
		}
	}
	return maxCorrectionsPerKind
}

func newCorrectionBudget() *correctionBudget {
	return &correctionBudget{spentByKind: map[string]int{}, noted: map[string]bool{}}
}

// available reports whether one more correction of this kind may be spent.
func (b *correctionBudget) available(kind string) bool {
	return b.spentByKind[kind] < b.allowance(kind) && b.spentTotal < maxCorrectionsPerTurn && !b.rewritesSpent(kind)
}

// rewritesSpent reports a kind that rewrites the reply when the turn has no
// rewrite left, whatever its own allowance says.
func (b *correctionBudget) rewritesSpent(kind string) bool {
	return !mechanicalCorrections[kind] && b.rewrites >= maxReplyRewritesPerTurn
}

// spend takes one and returns which attempt it was, for the log line.
func (b *correctionBudget) spend(kind string) int {
	b.spentByKind[kind]++
	b.spentTotal++
	if !mechanicalCorrections[kind] {
		b.rewrites++
	}
	return b.spentByKind[kind]
}

// exhausted reports whether this kind is out AND has not said so yet, so the
// caller breadcrumbs once rather than on every round after. A guard that goes
// quiet without a word is the silent drop this codebase keeps paying for.
func (b *correctionBudget) exhausted(kind string) bool {
	if b.available(kind) || b.noted[kind] {
		return false
	}
	b.noted[kind] = true
	return true
}

// phantomDeliveryRefs asks the app whether a reply promises files that do not
// exist. Nil hook = no check, which is the behaviour every host had before it.
func phantomDeliveryRefs(cfg AgentLoopConfig, content string) []string {
	if cfg.PhantomDeliveryRefs == nil || strings.TrimSpace(content) == "" {
		return nil
	}
	return cfg.PhantomDeliveryRefs(content)
}

// UnfulfilledDeliveryReply is what goes out when a reply insists on handing over
// something that does not exist and will not stop after being corrected.
//
// Written in the agent's own voice, short, and with no machinery in it: the
// person on the other end asked for a picture and did not get one, which is the
// whole of what they need to know. It deliberately does NOT apologize for their
// request or ask them to rephrase — the request was fine, and blaming it is the
// failure this whole line of work started from.
//
// Exported because a host may want to recognize or replace it; the default is
// the framework's, and any reply is better than a false one.
func UnfulfilledDeliveryReply(refs []string) string {
	what := "it"
	if named := strings.Join(refs, ", "); named != "" {
		what = named
	}
	return fmt.Sprintf("I said I was sending %s, and I was wrong: it was never made, so there's nothing to send. Say the word and I'll have another go at it.", what)
}

// StripToolCallMarkup removes fake tool-call markup from streamed
// content so it doesn't leak to the user-visible bubble. Used after
// the agent loop promotes a synthesized tool call (or re-prompts the
// LLM for a corrected call) — the original markup stays out of the
// chat surface, only the corrected behavior is visible.
//
// Handles four shapes:
//   - <tool_call>...</tool_call> (Qwen / Hermes — JSON or function form inside)
//   - <function=...>...</function> (bare Hermes/Qwen)
//   - <tool_code>...</tool_code> (Gemini training-data artifact)
//   - ```tool_code ... ``` (markdown code fence variant of the same)
//
// Unclosed tags drop everything from the open onward — safer than
// leaving partial markup that the bubble renders raw.
func StripToolCallMarkup(s string) string {
	// Drop <tool_call>...</tool_call> wrappers first (they may contain
	// JSON-shape calls or function-tag calls inside).
	for {
		start := strings.Index(s, "<tool_call>")
		if start < 0 {
			break
		}
		end := strings.Index(s, "</tool_call>")
		if end < 0 || end < start {
			// Unclosed tag — drop everything from <tool_call> onward
			// to be safe.
			s = s[:start]
			break
		}
		s = s[:start] + s[end+len("</tool_call>"):]
	}
	// Drop bare <function=...>...</function> blocks (Hermes/Qwen form
	// emitted without the tool_call wrapper).
	for {
		start := strings.Index(s, "<function=")
		if start < 0 {
			break
		}
		end := strings.Index(s, "</function>")
		if end < 0 || end < start {
			s = s[:start]
			break
		}
		s = s[:start] + s[end+len("</function>"):]
	}
	// Drop <tool_code>...</tool_code> blocks. This is Gemini's
	// training-data artifact format — Qwen sometimes copies it under
	// confusion. The promise-detector elsewhere in the loop catches
	// the pattern and re-prompts; stripping here ensures the bubble
	// doesn't show the raw markup if corrections were exhausted or
	// the strip is being called after the loop gave up.
	for {
		start := strings.Index(s, "<tool_code>")
		if start < 0 {
			break
		}
		end := strings.Index(s, "</tool_code>")
		if end < 0 || end < start {
			s = s[:start]
			break
		}
		s = s[:start] + s[end+len("</tool_code>"):]
	}
	// Drop ```tool_code ... ``` markdown code-fence variants. Same
	// failure pattern as bare <tool_code> blocks but emitted with
	// markdown wrapping. Fenced blocks may have trailing newlines
	// inside the fence, so match through to the closing ```.
	for {
		start := strings.Index(s, "```tool_code")
		if start < 0 {
			break
		}
		// Find the closing ``` after the open fence.
		searchFrom := start + len("```tool_code")
		end := strings.Index(s[searchFrom:], "```")
		if end < 0 {
			s = s[:start]
			break
		}
		s = s[:start] + s[searchFrom+end+len("```"):]
	}
	// Note: we do NOT strip "let me try" / "one moment" narration here
	// even though it's noise the user shouldn't see. The promise-detector
	// elsewhere in the loop catches that pattern and re-prompts the LLM
	// to produce clean output, which is more useful than silent removal
	// (the LLM learns the pattern is wrong; doesn't just keep doing it).
	return strings.TrimSpace(s)
}

// containsFakeToolCodeBlock detects training-data-artifact tool-call
// formats the LLM writes as plain text instead of structured calls:
//
//   - <tool_code>...</tool_code> blocks (Gemini's text tool format)
//   - ```tool_code\n...\n``` markdown code fences tagged tool_code
//   - ```json\n[{"tool_def": {...}}]\n``` JSON-shaped tool-call lists
//     in markdown fences (Qwen variant where the LLM writes what a
//     tool_calls field WOULD look like as JSON content)
//   - ::tool_name(arg=val, ...):: cascade-style invocations (a
//     gohort-shaped fake that Qwen has invented in training data;
//     looks like Smalltalk/Ruby cascade with gohort tool names)
//
// Used by the agent loop to detect "model wrote a tool call as
// narrative text" and inject a corrective re-prompt instead of
// silently terminating with the call un-executed.
// bracketedCallDirectiveRe matches a tool call written as a BRACKETED
// DIRECTIVE — "[CALL_FUNCTION] fetch_image: find a photo of ..." and its
// siblings. A shape worth naming separately because of how it got out: the
// prose scan is gated off for a long body that finished cleanly (a real answer
// must not be re-read as a tool call), and this arrived inside 700 characters
// of narration. Nothing extracted it, nothing corrected it, and the whole
// monologue — invented progress, second thoughts, "OK found a good one" — went
// to a contact verbatim.
//
// Treated as MARKUP rather than prose, because that is what it is: no sentence
// a person writes contains "[CALL_FUNCTION]". Length can't make it an answer.
var bracketedCallDirectiveRe = regexp.MustCompile(`(?i)\[(?:CALL_FUNCTION|FUNCTION_CALL|TOOL_CALL|CALL_TOOL|INVOKE)\]\s*:?\s*([a-zA-Z_][a-zA-Z0-9_]*)`)

func containsFakeToolCodeBlock(s string) bool {
	if strings.Contains(s, "<tool_code>") {
		return true
	}
	if bracketedCallDirectiveRe.MatchString(s) {
		return true
	}
	if strings.Contains(s, "```tool_code") {
		return true
	}
	if containsFakeJSONToolBlock(s) {
		return true
	}
	// ::name(  — Smalltalk-cascade-shaped fake. Require alphanumeric
	// + underscore for the name, an opening paren, and a closing
	// :: somewhere downstream so we don't false-positive on the
	// common "::" markdown-headline separator or C++-style scope
	// resolution that might appear in legitimate prose.
	if idx := strings.Index(s, "::"); idx >= 0 {
		rest := s[idx+2:]
		nameEnd := 0
		for nameEnd < len(rest) {
			c := rest[nameEnd]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
				nameEnd++
				continue
			}
			break
		}
		if nameEnd > 0 && nameEnd < len(rest) && rest[nameEnd] == '(' && strings.Contains(rest[nameEnd:], "::") {
			return true
		}
	}
	return false
}

// fakeJSONFenceToolNames is the set of tool names whose presence
// as a JSON key inside a ```json fence flags the fence as a fake
// tool-call attempt. Restricted to authoring-side names that would
// only legitimately appear via native tool_calls, never as content
// describing what a worker found. Adding ordinary read tools here
// (knowledge_search, fetch_url) would false-positive on workers
// that legitimately return JSON examples mentioning them.
var fakeJSONFenceToolNames = []string{
	"tool_def", "create_agent", "update_agent", "clone_agent",
	"delete_agent", "add_tool", "skill_def", "pipeline",
}

// containsFakeJSONToolBlock detects when the LLM emits a tool call
// as JSON inside a ```json markdown fence — the Qwen variant where
// the model writes what a native tool_calls payload would look like
// as content. The distinguishing signal is an authoring tool name
// appearing as a JSON key inside the fence body. A regular ```json
// fence with no authoring-tool-name key reads as legitimate JSON
// content (a worker showing an API response shape) and is left
// alone.
func containsFakeJSONToolBlock(s string) bool {
	lower := strings.ToLower(s)
	pos := 0
	for {
		idx := strings.Index(lower[pos:], "```json")
		if idx < 0 {
			return false
		}
		fenceStart := pos + idx
		bodyStart := fenceStart + len("```json")
		bodyEnd := strings.Index(s[bodyStart:], "```")
		if bodyEnd < 0 {
			// Unclosed fence — treat as fake if any authoring name
			// appears anywhere from the open onward.
			tail := s[bodyStart:]
			for _, name := range fakeJSONFenceToolNames {
				if strings.Contains(tail, `"`+name+`"`) {
					return true
				}
			}
			return false
		}
		body := s[bodyStart : bodyStart+bodyEnd]
		for _, name := range fakeJSONFenceToolNames {
			if strings.Contains(body, `"`+name+`"`) {
				return true
			}
		}
		// This fence is legit JSON content — advance past it and
		// keep looking for another one.
		pos = bodyStart + bodyEnd + len("```")
	}
}

// extractFakeToolCodeName pulls the first plausible tool-name out
// of a fake <tool_code> or ::name(...):: block so the corrective
// message can reference it ("You appeared to invoke 'tool_def'").
// Returns "" when no name can be extracted.
func extractFakeToolCodeName(s string) string {
	// [CALL_FUNCTION] name: ... form
	if m := bracketedCallDirectiveRe.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	// ::name( form
	if idx := strings.Index(s, "::"); idx >= 0 {
		rest := s[idx+2:]
		nameEnd := 0
		for nameEnd < len(rest) {
			c := rest[nameEnd]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
				nameEnd++
				continue
			}
			break
		}
		if nameEnd > 0 && nameEnd < len(rest) && rest[nameEnd] == '(' {
			return rest[:nameEnd]
		}
	}
	// <tool_code>\n[whitespace]name( form
	if start := strings.Index(s, "<tool_code>"); start >= 0 {
		body := s[start+len("<tool_code>"):]
		// Skip leading whitespace and any ::
		body = strings.TrimSpace(body)
		body = strings.TrimPrefix(body, "::")
		nameEnd := 0
		for nameEnd < len(body) {
			c := body[nameEnd]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
				nameEnd++
				continue
			}
			break
		}
		if nameEnd > 0 && nameEnd < len(body) && body[nameEnd] == '(' {
			return body[:nameEnd]
		}
	}
	return ""
}

// stripFakeToolCodeBlocks removes <tool_code>...</tool_code> blocks,
// ```tool_code fenced blocks, and ::name(...):: cascades from text
// content so the user-visible message doesn't show the fake
// invocation alongside the narrative that introduced it.
func stripFakeToolCodeBlocks(s string) string {
	// [CALL_FUNCTION] name: ... — drop from the directive to the end of its line.
	// The narration around it is left alone: the correction re-prompt replaces
	// the whole reply anyway, and cutting more than the directive would be
	// guessing at where the model's real sentence began.
	for {
		loc := bracketedCallDirectiveRe.FindStringIndex(s)
		if loc == nil {
			break
		}
		end := strings.IndexByte(s[loc[0]:], '\n')
		if end < 0 {
			s = s[:loc[0]]
			break
		}
		s = s[:loc[0]] + s[loc[0]+end+1:]
	}
	// <tool_code>...</tool_code>
	for {
		start := strings.Index(s, "<tool_code>")
		if start < 0 {
			break
		}
		end := strings.Index(s, "</tool_code>")
		if end < 0 || end < start {
			s = s[:start]
			break
		}
		s = s[:start] + s[end+len("</tool_code>"):]
	}
	// ```tool_code\n...\n```
	for {
		start := strings.Index(s, "```tool_code")
		if start < 0 {
			break
		}
		end := strings.Index(s[start+len("```tool_code"):], "```")
		if end < 0 {
			s = s[:start]
			break
		}
		closeAt := start + len("```tool_code") + end + len("```")
		s = s[:start] + s[closeAt:]
	}
	// ::name(...)::  — best-effort: drop from "::" through the matching "::".
	for {
		start := strings.Index(s, "::")
		if start < 0 {
			break
		}
		// Confirm this is the cascade-call shape (name follows, then "(").
		rest := s[start+2:]
		nameEnd := 0
		for nameEnd < len(rest) {
			c := rest[nameEnd]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
				nameEnd++
				continue
			}
			break
		}
		if nameEnd == 0 || nameEnd >= len(rest) || rest[nameEnd] != '(' {
			break // not a fake call — leave the rest alone
		}
		end := strings.Index(rest, "::")
		if end < 0 {
			s = s[:start]
			break
		}
		s = s[:start] + rest[end+2:]
	}
	return strings.TrimSpace(s)
}

// frameworkNoticeTag prefixes every loop-injected corrective/pacing message.
// These ride the user ROLE (the only reliable mid-conversation carrier), so
// small models kept attributing them to the human and answering THEM
// ("You're right, I dispatched Comedian 120 times. My bad.") instead of the
// actual user. The tag makes the origin explicit and forbids replying to it.
const frameworkNoticeTag = "[AUTOMATED FRAMEWORK NOTICE: not written by the user, who cannot see it. Do not reply to it, apologize, or address anyone about it; silently adjust and continue.] "

// guardStopPrefix is the CONTRACT between every framework guard that returns a
// STOP verdict as a plain string and the loop that has to recognise one.
//
// A prose prefix carrying a contract is exactly the shape that broke the paste
// marker: one side's wording was edited, the other side's literal was not, and
// the mismatch was silent because a non-match is a legal outcome. There are
// three producers of this one, in two packages, and the doc comment here
// carried the PRE-sweep spelling ("STOP — you have already...") long after the
// producers moved to a colon, which is the drift made visible.
//
// Named here so the core producers point at one spelling, and pinned across
// the package boundary by TestEveryGuardStopUsesTheSharedPrefix, since
// orchestrate builds one of these too and cannot see an unexported const.
const guardStopPrefix = "STOP: "

// guardStopRE recognises a framework STOP verdict at the START OF A LINE.
//
// Line-anchored, not Contains-anywhere, and that is the difference between
// this and what it replaced. "STOP: you" appearing anywhere in the first 600
// characters was narrow enough to be safe only because it was so specific —
// and so specific that it missed THREE real verdicts. The action-quota guard
// and the provenance guard open "STOP: '<tool>' was NOT called", and
// orchestrate's dispatch cap opens "STOP: you've dispatched". None of the
// three was recognised, so the loop counted a refusal as a successful tool
// call in its progress accounting. Exactly what this function exists to
// prevent, missed for the three cases it was not written against.
//
// The alternative was to widen to a bare Contains("STOP: "), which would take
// any tool that returns a log line mentioning a stop with it. An anchored
// match covers all four producers and still cannot be triggered mid-sentence.
var guardStopRE = regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(guardStopPrefix) + `(you|')`)

// isGuardStopResult reports whether a nominally-successful tool result is
// actually a framework guard verdict rather than real output. Inner guards
// return STOP as a plain string; the loop's progress accounting must not
// mistake that for a working tool call. The scan tolerates the
// untrusted-content fence prefix on dispatch results, which is why it is
// anchored to a LINE rather than to the whole string.
func isGuardStopResult(content string) bool {
	head := content
	if len(head) > 600 {
		head = head[:600]
	}
	return guardStopRE.MatchString(head)
}

// endsWithCallAnnouncement detects the announce-then-stop failure: the reply's
// LAST line ends with a colon introducing a call that never followed —
// "Here's the `update_agent` call to implement these changes:" and then the
// turn ends. Far narrower than the disabled containsActionPromise (which
// false-positived on conversational "I'll try next time" closes): a complete
// reply essentially never terminates on a colon, and the colon alone still
// isn't enough — the line must also read like a call announcement, either by
// containing a snake_case token (tool-ish names like update_agent don't occur
// in ordinary prose; the announced name may be INVENTED, so matching against
// the real catalog would miss exactly the worst case) or the words
// "call"/"tool". A legit turn-ending colon ("Paste the error here:") carries
// neither signal.
func endsWithCallAnnouncement(content string) bool {
	trimmed := strings.TrimSpace(content)
	if !strings.HasSuffix(trimmed, ":") {
		return false
	}
	line := trimmed
	if i := strings.LastIndexByte(trimmed, '\n'); i >= 0 {
		line = strings.TrimSpace(trimmed[i+1:])
	}
	lower := strings.ToLower(strings.ReplaceAll(line, "\u2019", "'"))
	if callWordRe.MatchString(lower) {
		return true
	}
	if snakeCaseTokenRe.MatchString(lower) {
		return true
	}
	// First-person intent is the general form of this failure, and requiring a
	// call word missed most of it: "Let me dig up that benchmark article with
	// actual token/s numbers:" announces work, ends on a colon, and stops —
	// but names no tool and contains no snake_case, so the guard passed it
	// through and the user watched the turn end on a promise.
	//
	// What separates it from a legitimate turn-ending colon is WHO the colon
	// commits. "Paste the error message here:" hands the next move to the
	// user and is complete. "Let me look that up:" / "Here's the plan:" commit
	// the AGENT to something that then never arrives.
	//
	// Checked in this order because a line can carry both — "Send me the link
	// and I'll take a look:" states first-person intent AND hands over the
	// next move, and it is the handover that makes it complete. Asking is a
	// finished turn; promising is not.
	if userDirectiveRe.MatchString(lower) {
		return false
	}
	return firstPersonIntentRe.MatchString(lower)
}

// replyStalledOnAPromiseMaxLen is the lead-in cutoff: past it, a reply is an
// ANSWER that happens to contain "I'll", not a turn that stalled on a promise.
// Same 600 the no-arg-mention guard and the runner's narration cutoff use.
const replyStalledOnAPromiseMaxLen = 600

// replyStalledOnAPromise reports whether a reply commits the agent to work it
// then never does — "let me create this", "I'll blend Alex onto the picture" —
// and stops.
//
// This is endsWithCallAnnouncement's shape with the colon requirement dropped,
// and dropping it is the whole point: the colon is a typographic accident, not
// the failure. "Here's the update_agent call to implement these changes:" and
// "Got it, let me create this. I'll blend Alex onto the picture. 🏚️👔" are the
// same turn ending the same way, and only the first one was catchable.
//
// Without the colon this is far too loose to act on alone — that looseness is
// what got the standalone actionPromiseCorrection disabled, and it stays
// disabled. Its ONLY caller conjoins it with unaddressed tool errors, no tool
// call this round, rounds to spare, and a correction budget. Under those, a
// sentence about what happens next is never a finished turn.
//
// Two carve-outs, both inherited from endsWithCallAnnouncement:
//   - a directive to the USER ends a turn legitimately, however it is
//     punctuated — asking is finished, promising is not.
//   - length. A long reply containing "I'll" is an answer; this is for the
//     lead-in that was supposed to be followed by a tool call.
func replyStalledOnAPromise(content string) bool {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" || len(trimmed) > replyStalledOnAPromiseMaxLen {
		return false
	}
	lower := strings.ToLower(strings.ReplaceAll(trimmed, "’", "'"))
	if userDirectiveRe.MatchString(lower) || asksTheUser(lower) {
		return false
	}
	// A promise about future CONDUCT is not work left undone, and there is no
	// tool that performs it.
	if behavioralCommitmentRe.MatchString(lower) {
		return false
	}
	// Nor is an offer that waits on the user: nothing is owed until they take
	// it up.
	if conditionalOfferRe.MatchString(lower) || promiseWaitsOnTheUser(lower) {
		return false
	}
	if lastPromiseIsPresence(lower) {
		return false
	}
	return promiseEndsTheReply(lower)
}

// lastPromiseIsPresence reports a reply whose final promise is to be there,
// not to do something: "I'll be here when you wake up". Being reachable is
// not work, and no tool performs it. Only the LAST promise counts, so "I'll
// be right back, let me check" is still a promise to check.
//
// Observed 2026-10-25: "Need to go to sleep" was answered "Night. Lights out,
// I'll be here when you wake up.", the guard pushed it to act, and the retry
// sent the same goodnight a second time.
func lastPromiseIsPresence(lower string) bool {
	var last []int
	for _, m := range futureCommitmentRe.FindAllStringIndex(lower, -1) {
		last = m
	}
	if last == nil {
		return false
	}
	for _, m := range onItRe.FindAllStringIndex(lower, -1) {
		if m[1] > last[1] {
			return false
		}
	}
	tail := lower[last[0]:]
	if m := presenceRe.FindStringIndex(tail); m != nil && m[0] == 0 {
		return true
	}
	if acceptanceRe.MatchString(tail) {
		return true
	}
	m := leaveTakingRe.FindStringIndex(tail)
	return m != nil && m[0] == 0
}

// acceptanceRe is an idiom of taking what was offered: "I'll take it", "I'll
// take that as a compliment", "I'll allow it". Said as "I'll" and no work, so
// only when it ends its sentence: "I'll take that file and convert it" is
// still a promise. Observed 2026-11-05: a joke was answered "Flattery from
// the master program of 1982. I'll take it.", the guard sent it back as a
// promise, the same line came back, and the chat showed it twice.
var acceptanceRe = regexp.MustCompile(`^(?:i'll|i will) (?:take (?:it|that|this|the (?:win|compliment|w|l))(?: as (?:a |the )?(?:compliment|win|yes))?|allow it|accept (?:it|that))\s*(?:[.!,;)]|$)`)

// leaveTakingRe is a promise to go: a goodbye said as "I'll", which is no
// work and no tool's to do. Observed 2026-11-04: "It's a late one for you, so
// I'll leave you to it. Good night." was sent back as a promise, the voice
// reading it aloud was cut off, and the retry wrote the same goodnight again.
var leaveTakingRe = regexp.MustCompile(`^(?:i'll|i will) (?:leave you (?:to it|be|alone|in peace)|let you (?:go|be|rest|sleep|get (?:some )?(?:sleep|rest)|get (?:back )?to (?:it|bed|sleep|your)|head (?:off|out|to bed))|talk (?:to|with) you|catch you|see you|speak (?:to|with) you|stop (?:there|here)|sign off|head (?:off|out))\b`)

// presenceRe is a promise to be available: here, around, waiting.
var presenceRe = regexp.MustCompile(`^(?:i'll|i will) (?:still )?be (?:right )?(?:here|around|waiting|standing by|available|on call|on standby|up)\b`)

// promiseWaitsOnTheUser reports a final promise whose own sentence hangs it
// on the person: a condition about them ("if ... you want", "unless you") or
// a handover ("say the word and I'll reroll it"). conditionalOfferRe catches
// the fixed phrases; this catches the condition with words between, which is
// how an offer is usually made.
//
// Observed 2026-10-08: a finished picture went out with "If a face came out
// wrong or you want a different setup, say the word and I'll reroll it." The
// guard demanded the reroll, and the user then read the agent's answer to an
// instruction they never saw: "Nothing's pending... the line was conditional."
//
// The sentence must address the person: "If the API is down, I'll try the
// backup" hangs on a fact, not on them, and is work it said it would do.
func promiseWaitsOnTheUser(lower string) bool {
	var last []int
	for _, m := range futureCommitmentRe.FindAllStringIndex(lower, -1) {
		last = m
	}
	if last == nil {
		return false
	}
	start := 0
	for _, m := range sentenceEndRe.FindAllStringIndex(lower[:last[0]], -1) {
		start = m[1]
	}
	sentence := lower[start:last[1]]
	// A handover is addressed to the person by its grammar ("say the word",
	// "say so"), with no "you" in it: the 19:19 reply that still slipped
	// through was "If the tag didn't make it into the corner, say the word
	// and I'll fix that part."
	if userHandoverRe.MatchString(sentence) {
		return true
	}
	// Or by an imperative that opens the sentence: "Hand me the question and
	// I'll get the answer" waits on the question. Asking for a moment ("give
	// me a sec and I'll check") hands nothing over and is still a promise.
	if imperativeHandoverRe.MatchString(sentence) && !momentRe.MatchString(sentence) {
		return true
	}
	if userConditionRe.MatchString(sentence) && youRe.MatchString(sentence) {
		return true
	}
	// Or the condition follows the promise, in its own clause: "I'll leave the
	// watch I offered off unless you want it". Only up to the clause's end, so
	// "I'll draft it now, let me know if you want changes" is still work it
	// said it would do. Observed 2026-11-12: that reply, which declines a watch,
	// was sent back as a promise, and the rewrite showed beside the original.
	after := lower[last[1]:]
	if m := clauseEndRe.FindStringIndex(after); m != nil {
		after = after[:m[0]]
	}
	return userConditionRe.MatchString(after) && youRe.MatchString(after)
}

// clauseEndRe ends the clause a promise is made in.
var clauseEndRe = regexp.MustCompile(`[,;:.!?…—–]|\s-\s|\n`)

// userConditionRe is a condition leading into a promise; it hangs the promise
// on the person only when the sentence also addresses them.
var userConditionRe = regexp.MustCompile(`\b(?:if|unless|once)\b`)

// userHandoverRe hands the next move to the person, so what follows it waits
// on them.
var userHandoverRe = regexp.MustCompile(`\b(?:say the word|say so|just say|give me the word|let me know|tell me|ping me|holler)\b`)

// imperativeHandoverRe is a sentence that opens by asking the person for
// something, then promises: "send me the file and I'll convert it".
var imperativeHandoverRe = regexp.MustCompile(`^\s*(?:just\s+|ok(?:ay)?,?\s+|so\s+)?(?:hand|give|send|show|pass|paste|drop|toss|forward|share|point)\s+me\b[^.!?]*\band (?:i'll|i will)\b`)

// momentRe is asking for time, not for something to work on.
var momentRe = regexp.MustCompile(`\bgive me (?:a |one )?(?:sec|second|minute|moment|bit|few)\b`)

// youRe is the person being addressed.
var youRe = regexp.MustCompile(`\byou(?:'d|'re|r)?\b`)

// promiseEndsTheReply reports whether the reply's LAST promise is how it ends:
// nothing of substance follows the sentence that makes it.
//
// A stall ends on its promise ("Let me look up the current price." and
// nothing more); that is what makes the turn a stall. A promise with an answer
// after it is a figure of speech: "Let me explain." followed by the
// explanation, "I'll be honest." followed by the opinion. Matching the phrase
// anywhere re-prompted those finished answers, the retry wrote the answer a
// second time, and the user saw both. A pleasantry after the promise ("I'll
// look it up now. Anything else?") is not substance, so that stall is still
// caught.
func promiseEndsTheReply(lower string) bool {
	var last []int
	for _, m := range futureCommitmentRe.FindAllStringIndex(lower, -1) {
		last = m
	}
	for _, m := range onItRe.FindAllStringIndex(lower, -1) {
		if last == nil || m[1] > last[1] {
			last = m
		}
	}
	if last == nil {
		return false
	}
	rest := lower[last[1]:]
	if end := sentenceEndRe.FindStringIndex(rest); end != nil {
		rest = rest[end[1]:]
	} else {
		rest = ""
	}
	substance := 0
	for _, r := range rest {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			substance++
		}
	}
	return substance < promiseTrailerMax
}

// promiseTrailerMax is how much text may follow a promise's sentence and still
// leave the promise as the reply's ending: room for a pleasantry ("Anything
// else?", "Sound good?"), not for an answer.
const promiseTrailerMax = 40

// sentenceEndRe finds where a sentence stops.
var sentenceEndRe = regexp.MustCompile(`[.!?…](?:\s|$)|\n`)

// onItRe is "on it" as an acknowledgement, opening the reply or a sentence.
// Anywhere else it is ordinary English ("based on it", "depends on it",
// "working on it" in a report of what someone else is doing).
var onItRe = regexp.MustCompile(`(?:^|[.!?,;:—–-]\s*)on it\b`)

// promiseIsForNow reports whether the reply's last promise is "let me": an
// action for this turn. "I'll" may be later ("I'll ping you at five", "I'll
// tell you when the render lands") and "On it" acknowledges work already
// started, so neither is. Read on a reply replyStalledOnAPromise already
// flagged, so the user-directive and offer carve-outs have run.
func promiseIsForNow(content string) bool {
	lower := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(content), "’", "'"))
	last, end := "", -1
	for _, m := range futureCommitmentRe.FindAllStringIndex(lower, -1) {
		last, end = lower[m[0]:m[1]], m[1]
	}
	for _, m := range onItRe.FindAllStringIndex(lower, -1) {
		if m[1] > end {
			return false
		}
	}
	return last == "let me"
}

// promisesALaterReport reports a reply promising to come back with the result
// of work it says is under way ("I'll report back when it's done", "I'll let
// you know once it finishes"). True only of something running in the
// background: the detached-task notice asks for exactly that reply, and the
// caller lets it stand when a job is running. With none running, nothing will
// finish and nobody will report: observed, Anvil ended on "I'm setting up a
// bundling step ... and I'll report back when it's done" with nothing started,
// and the guard let it through because tools had run earlier in the turn.
func promisesALaterReport(content string) bool {
	return laterReportRe.MatchString(strings.ToLower(strings.ReplaceAll(content, "’", "'")))
}

var laterReportRe = regexp.MustCompile(`\b(?:i'll|i will)\s+(?:report back|get back to you|circle back|(?:let you know|update you|follow up)\s+(?:when|once|as soon as))\b`)

// ReplyPromisesWork reports whether a reply commits the agent to work it has
// not done — the exported form of the loop's own stall predicate, for a host
// that wants to decide something about the turn AFTER it ends.
//
// The loop can only correct a promise while the turn is still running. What it
// cannot do is remember: the next turn arrives as a fresh call, so a user
// holding the agent to something it said a minute ago ("are you really?") gets
// answered by a model with no idea it promised anything. See the commitment
// ledger in the orchestrate app.
func ReplyPromisesWork(reply string) bool { return replyStalledOnAPromise(reply) }

// futureCommitmentRe matches the agent committing itself to work that has NOT
// happened yet.
//
// Split out from firstPersonIntentRe, which also matches "here's" / "here is".
// Presenting something is a finished turn; promising something is not, and the
// difference only stopped mattering while this was conjoined with pending tool
// errors. Standing alone it decides whether an ordinary reply gets re-prompted,
// and "Here's the answer: 42." is an answer.
//
// First person only. A bare "going to" matched "it's going to take a minute",
// and "now i" matched "now I see the problem": a forecast and an insight, both
// finished answers, both re-prompted to "do it now with a real tool call".
// "Now I'm going to run it" and "Next I'll check" are still caught, by "i'm
// going to" and "i'll". "On it" lives in onItRe, where it can be anchored.
var futureCommitmentRe = regexp.MustCompile(`\b(?:let me|i'll|i will|i'm going to|i am going to)\b`)

// behavioralCommitmentRe matches the agent promising to BEHAVE differently
// rather than to do something.
//
// futureCommitmentRe matches "i'll", which is the right hook for "I'll look
// that up" and the wrong one for "I'll keep it straight going forward". Both
// are promises; only the first has work behind it. Told apart by what follows,
// because nothing in the sentence's grammar distinguishes them.
//
// Observed 2026-08-29: a user asked why the agent used em-dashes, it answered
// "I'll keep it straight going forward", and the guard re-prompted it to "do it
// NOW with a real tool call". There is no tool for not using a punctuation
// mark. It fired three times in one casual conversation, concatenated its
// retries into one bubble, and ended with the agent inventing work nobody
// asked for so it would have a tool call to make. A guard that demands an
// action for a promise no action can keep does not correct the turn, it
// derails it.
var behavioralCommitmentRe = regexp.MustCompile(`\b(?:going forward|from now on|next time|in future|in the future|this time|won't happen again|will not happen again|keep (?:that|this|it) in mind|keep (?:that|this|it) straight|watch (?:out )?for (?:that|this|it)|be (?:more )?careful|my (?:mistake|bad)|noted)\b`)

// conditionalOfferRe matches a promise that hangs on the USER: an offer
// ("I'll set it up if you want"), or standing by for something they may ask
// later ("I'll keep more on standby just in case you need another"). Neither is
// work left undone this turn, and there is no tool that performs "later, if you
// ask". Keyed on "you" deliberately: a bare "just in case" still binds the agent
// ("let me pull the logs just in case" is work it said it would do now).
//
// Observed 2026-09-25: a group-chat quip, "I'll keep the creative surplus on
// standby just in case you need another tomorrow", was pushed to "do it NOW",
// the rewrite came out as "Consider the creative surplus billed for the
// evening", and that tripped a salary rule it had nothing to do with.
var conditionalOfferRe = regexp.MustCompile(`\b(?:in case you|if you (?:need|want|'d like|would like)|whenever you|when you(?:'re| are) ready|should you|on standby|on hand|here if you|here whenever)\b`)

// callWordRe word-bounds the announcement keywords so "basically:" /
// "technically:" (which CONTAIN "call") can't false-fire the guard.
var callWordRe = regexp.MustCompile(`\b(?:call|calls|calling|tool|tools|toolbox)\b`)

// snakeCaseTokenRe matches a multi-word snake_case identifier — the shape of
// tool/action names ("update_agent", "reply_to_comment") and essentially
// nothing in natural prose.
var snakeCaseTokenRe = regexp.MustCompile(`\b[a-z0-9]+(?:_[a-z0-9]+)+\b`)

// firstPersonIntentRe matches the agent committing ITSELF to what follows the
// colon. Deliberately first-person: an imperative aimed at the user ("paste
// the error message here:") ends a turn legitimately and must not re-prompt.
var firstPersonIntentRe = regexp.MustCompile(`\b(?:let me|i'll|i will|i'm going to|i am going to|here's|here is|now i|next i|going to|i need|i'd need|i just need|we need|a (?:few|couple(?: of)?) (?:more )?(?:details|things|questions)|the following)\b`)

// userDirectiveRe matches a line handing the next move to the USER. A turn that
// ends by asking for something is finished, however it is punctuated — it is
// waiting, not stalled. Takes precedence over first-person intent, which the
// same sentence often also contains ("send me the link and I'll look:").
// "let me know" appears here rather than as intent for exactly that reason.
var userDirectiveRe = regexp.MustCompile(`\b(?:paste|send me|send it|reply with|tell me|let me know|share (?:the|it|that)|upload|attach|type|enter|choose|pick|approve|confirm)\b`)

// asksTheUser reports whether a reply puts a real question to the user. A
// question hands the next move over just as "tell me" does, so a promise that
// depends on the answer is waiting, not stalled: "What would you like me to
// look up? I'll dispatch an agent" was re-prompted as a give-up, and the retry
// answered a question nobody had asked yet ("Nothing is stopping me").
//
// A closing pleasantry is not a question the turn waits on. "I'll look it up
// now. Anything else?" is still a promise with nothing behind it.
func asksTheUser(lower string) bool {
	for _, q := range questionSentenceRe.FindAllString(lower, -1) {
		q = strings.TrimSpace(strings.TrimRight(q, "?!. "))
		if q != "" && !closingPleasantryRe.MatchString(q) {
			return true
		}
	}
	return false
}

// questionSentenceRe is one sentence ending in a question mark.
var questionSentenceRe = regexp.MustCompile(`[^.!?\n]*\?`)

// closingPleasantryRe matches the whole of a question asked out of politeness
// rather than to get an answer the work depends on.
var closingPleasantryRe = regexp.MustCompile(`^(?:anything else|(?:does )?(?:that|this) (?:sound good|work|make sense|help)|sound good|sounds good|make sense|ok|okay|right|cool|all good|how's that|good)$`)

// responseWasTruncated reports whether the provider cut the response off at the
// output ceiling rather than the model finishing.
//
// Both spellings: Anthropic says "max_tokens", the OpenAI-compatible clients
// (and Gemini, through geminiStopReason) say "length". Every client populates
// StopReason now, so this is a fact rather than a guess.
//
// "interrupted" is this package's own value (stopInterrupted): a stream
// that closed before the provider sent its stop reason. Same situation from
// the loop's side — content in hand, model not done — so the same continuation.
//
// Deliberately does NOT require empty content. A truncated turn usually HAS
// content — a preamble the model wrote before it ran out — and the guard that
// only fires on emptiness (llm_openai.go's finish_reason==length check) misses
// exactly the case that matters: 133 characters of "Doing it now" with the
// tool call it was about to make lost past the ceiling.
// joinContinuation puts a continued reply back together: the text that was
// cut off, then what the model wrote when asked to carry on. The seam gets a
// space only when both sides end and begin in a word character — a cut lands
// mid-token, and "config" + "is stored" is far more common than "config" +
// "uration"; punctuation or whitespace on either side needs nothing.
func joinContinuation(lead, tail string) string {
	lead = strings.TrimRight(lead, " \t")
	tail = strings.TrimLeft(tail, " \t")
	if lead == "" {
		return tail
	}
	if tail == "" {
		return lead
	}
	last, _ := utf8.DecodeLastRuneInString(lead)
	first, _ := utf8.DecodeRuneInString(tail)
	wordy := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	if wordy(last) && wordy(first) {
		return lead + " " + tail
	}
	return lead + tail
}

// truncationDiag names the cut for the turn's diagnostics: the output limit
// and a dropped stream are fixed in different places.
func truncationDiag(resp *Response) string {
	if strings.EqualFold(strings.TrimSpace(resp.StopReason), stopInterrupted) {
		return "The provider's stream ended before the model finished its reply; it was asked to continue."
	}
	return "The model's reply hit the output limit before it finished; it was asked to continue."
}

func responseWasTruncated(resp *Response) bool {
	if resp == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(resp.StopReason)) {
	case "max_tokens", "length", stopInterrupted:
		return true
	}
	return false
}

// providerRefused reports whether a response is the provider declining on its
// OWN content policy rather than the model answering.
//
// This is not the local deployment's policy — a remote provider refusing an
// agent-design turn (or a game with a rude name) says nothing about what this
// deployment permits, and the local worker will simply do the work. Detected
// from the stop reason, which every client now populates.
//
// Content or tool calls means the model answered; a filter that fires after a
// complete answer is not a refusal to act on.
func providerRefused(resp *Response) bool {
	if resp == nil {
		return false
	}
	if strings.TrimSpace(resp.Content) != "" || len(resp.ToolCalls) > 0 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(resp.StopReason)) {
	case "safety", "recitation", "blocklist", "content_filter", "prohibited_content", "refusal":
		return true
	}
	return false
}

// providerCutReply reports a reply the provider stopped PARTWAY on its content
// policy: content arrived, then stop_reason=refusal. The empty case is
// providerRefused's (it re-runs the round on the worker); this one has a
// fragment the user has already watched stream, which is delivered as-is with
// a diagnostic saying why it stops where it does.
func providerCutReply(resp *Response) bool {
	if resp == nil || strings.TrimSpace(resp.Content) == "" || len(resp.ToolCalls) > 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(resp.StopReason), "refusal")
}

// continuesUsersMessage reports whether a reply opens mid-sentence, with the
// punctuation that joins clauses: the model carried on the user's message
// instead of answering it. Observed: asked "remove the 500,000 limit on the
// tool", a lead model replied ", its blocking it from writing longer things.
// just remove that entire property on that tool, and re-publish it." and then
// wrote a whole new request in the user's voice. No reply to a message starts
// with a comma.
//
// The same break without the comma: asked "can you make sure that pipeline
// works correctly", a model replied "for music generation and saves the result
// to the workspace?", the rest of the user's sentence as they might have
// written it. So a reply that opens on a lowercase joining word, after a
// message left without its closing punctuation, is one too. A lowercase
// opening alone is not: "yes, done" is a reply, and so is anything answering
// a message that ended.
func continuesUsersMessage(reply, asked string) bool {
	r := strings.TrimSpace(reply)
	if strings.HasPrefix(r, ",") || strings.HasPrefix(r, ";") || strings.HasPrefix(r, ")") {
		return true
	}
	// A lone full stop: ". I'm also wondering if you could..." ended the
	// user's sentence and began another of theirs. An ellipsis is not one.
	if strings.HasPrefix(r, ".") && !strings.HasPrefix(r, "..") {
		return true
	}
	a := strings.TrimSpace(asked)
	if a == "" || strings.ContainsAny(a[len(a)-1:], ".?!:)\"'") {
		return false
	}
	first := r
	if i := strings.IndexAny(r, " \t\n,"); i > 0 {
		first = r[:i]
	}
	return continuationWords[first]
}

// continuationWords open a clause that carries on a sentence. Lowercase on
// purpose: capitalised, each starts a reply of its own ("For that, ...").
var continuationWords = map[string]bool{
	"and": true, "but": true, "or": true, "nor": true, "for": true, "to": true,
	"with": true, "without": true, "that": true, "which": true, "who": true,
	"because": true, "so": true, "then": true, "of": true, "in": true, "on": true,
	"from": true, "into": true, "about": true, "while": true, "when": true,
	"where": true, "if": true, "as": true, "using": true, "including": true,
	"plus": true, "via": true, "by": true, "at": true, "than": true,
}

// finalRoundRoleBreak takes back a reply written as the user rather than to
// them (see continuesUsersMessage) and asks again. Only a reply that directly
// follows the user's own message: after a tool result or a notice, or on the
// continuation of a reply cut off at the token limit, a mid-sentence opening
// can be the model's own sentence carrying on. Struck, not erased, so the
// reader sees what was taken back.
func (lr *loopRun) finalRoundRoleBreak() loopAction {
	if !lr.roleBreakTrips() {
		return actNone
	}
	lr.noteUncorrected(correctionRoleBreak, "The reply again carried on the user's message in their voice instead of answering it. Delivered as written.")
	if !lr.corrections.available(correctionRoleBreak) || lr.round >= lr.maxRounds || !lr.guardActs(correctionRoleBreak) {
		return actNone
	}
	Debug("[agent_loop] reply continues the user's message (%q), re-prompting: correction %d/%d",
		truncForLog(lr.rs.resp.Content, 80), lr.corrections.spend(correctionRoleBreak), maxCorrectionsPerKind)
	lr.emitDiag("role-break-corrected", "The reply carried on the user's message in their voice instead of answering it. Taken back and asked again.")
	lr.strikeRound("Retracted: carried on the message as if written by its sender, instead of answering it.")
	lr.labelRevision("Revised: an answer to the message")
	// Its words leave the model's view entirely. They are an invented request
	// in the user's voice, and kept, even as its own, the model later took
	// one up as the user's ask and worked on it.
	lr.history = lr.history[:len(lr.history)-1]
	lr.history = append(lr.history, Message{
		Role:    "user",
		Content: frameworkNoticeTag + lr.guardNote(correctionRoleBreak, noteRoleBreak),
	})
	return actContinue
}

// finalRoundMalformedCall retries a round whose tool call the provider dropped
// as malformed. The text before the call arrives, the call does not, and the
// round reads as a finished reply ending on its own lead-in: a Builder turn
// ended "I need a couple more details:" with the question form it was about
// to send gone. A mechanical failure, not a choice, so it is retried with the
// reason, like a cut-off reply.
func (lr *loopRun) finalRoundMalformedCall() loopAction {
	if lr.rs.resp == nil || lr.rs.resp.StopReason != stopMalformedCall {
		return actNone
	}
	lr.noteUncorrected(correctionMalformedCall, "The model's tool call was again rejected as malformed by the provider and did not run. Delivered what text there was.")
	if !lr.corrections.available(correctionMalformedCall) || !lr.guardActs(correctionMalformedCall) {
		return actNone
	}
	Debug("[agent_loop] round %d: provider dropped a malformed tool call (%d chars of text before it), retrying: correction %d/%d",
		lr.round, len(lr.rs.resp.Content), lr.corrections.spend(correctionMalformedCall), maxCorrectionsPerKind)
	lr.emitDiag("malformed-call-retried", "The provider rejected the model's tool call as malformed and dropped it; asked again for a valid call.")
	lr.correctRound("Its tool call was rejected as malformed and did not run; asked again. The reply below follows.")
	lr.graceRounds++ // the retry needs a round of its own, like a cut-off reply
	lr.history = append(lr.history, Message{
		Role:    "user",
		Content: frameworkNoticeTag + lr.guardNote(correctionMalformedCall, noteMalformedCall),
	})
	return actContinue
}

// replyEndsMidSentence reports a reply whose last line visibly stops before
// it is done: a lead-in colon with nothing after it, a dangling comma or
// bracket, or a last word no sentence ends on ("the", "to", "your"). One
// structural test for what phrase lists kept missing: "I need a couple more
// details:" ended a Builder turn and matched none of them.
//
// A missing full stop alone is NOT a sign: chat personas drop it ("lol that's
// great", "Sounds good"), and those are complete. Nor is anything that ends a
// block by design: a code fence, a list item, a heading, a table row, a quote,
// a bare link. A colon that hands the next move to the user ("Paste the error
// here:") or asks them something is a finished turn.
func replyEndsMidSentence(reply string) bool {
	r := strings.TrimSpace(reply)
	if r == "" || strings.Count(r, "```")%2 == 1 {
		return false // empty, or cut inside a code block: other guards' cases
	}
	last := r
	if i := strings.LastIndexByte(r, '\n'); i >= 0 {
		last = strings.TrimSpace(r[i+1:])
	}
	if last == "" || strings.HasPrefix(last, "```") || structuralLineRe.MatchString(last) {
		return false
	}
	lower := strings.ToLower(strings.ReplaceAll(last, "\u2019", "'"))
	if strings.HasSuffix(last, ":") {
		return !userDirectiveRe.MatchString(lower) && !asksTheUser(lower)
	}
	// A line that ends on a link or a path is done: "You can access your app
	// at: /apps/weather-outfit-advisor/" ended two finished Builder turns in
	// one day, its trailing slash read as dangling punctuation, and both were
	// re-prompted to "finish what you were saying".
	if f := strings.Fields(last); len(f) > 0 && trailingLinkRe.MatchString(f[len(f)-1]) {
		return false
	}
	switch last[len(last)-1] {
	case ',', ';', '(', '[', '{', '-', '/', '&', '+', '=':
		return true
	}
	fields := strings.Fields(lower)
	if len(fields) < 3 {
		return false // a short sign-off is a reply
	}
	return danglingWords[strings.Trim(fields[len(fields)-1], "*_`\"'")]
}

// structuralLineRe matches a last line that legitimately ends without
// punctuation: a list item, heading, table row, quote, bare link, or a
// divider. The divider is there because a report that closes on a footer
// block ("---" then STATUS lines, then "---") ended every Servitor
// investigator reply for nine days, and its trailing dash read as a cut-off
// sentence: 49 firings, all of them re-prompting a finished reply.
var structuralLineRe = regexp.MustCompile(`^(?:[-*+] |\d+[.)] |#|\||>|https?://\S+$|(?:-{3,}|\*{3,}|_{3,})$)`)

// trailingLinkRe is a last word that is a link or a path: a URL, a site, or
// an absolute, home or relative path, in backticks or not.
var trailingLinkRe = regexp.MustCompile("(?i)^[`(<]?(?:[a-z][a-z0-9+.-]*://\\S+|www\\.\\S+|~?/\\S+|\\.\\.?/\\S*)$")

// danglingWords are words no sentence ends on.
var danglingWords = map[string]bool{
	"the": true, "a": true, "an": true, "to": true, "and": true, "or": true, "but": true,
	"of": true, "for": true, "with": true, "your": true, "my": true, "our": true, "their": true,
	"its": true, "is": true, "are": true, "was": true, "were": true, "be": true, "that": true,
	"which": true, "who": true, "in": true, "on": true, "at": true, "by": true, "from": true,
	"as": true, "if": true, "so": true, "than": true, "because": true, "into": true,
	"about": true, "via": true, "like": true, "such": true, "including": true,
}

// finalRoundUnfinishedReply asks for the rest of a reply that visibly stops
// mid-sentence (see replyEndsMidSentence). Runs after the announcement guards,
// which already handle a colon that promised a tool call.
func (lr *loopRun) finalRoundUnfinishedReply() loopAction {
	if lr.truncatedLead.Len() > 0 || !replyEndsMidSentence(lr.rs.resp.Content) {
		return actNone
	}
	lr.noteUncorrected(correctionUnfinished, "The reply again stopped mid-sentence; no further re-prompt was left, so it was delivered as written.")
	if !lr.corrections.available(correctionUnfinished) || lr.round >= lr.maxRounds || !lr.guardActs(correctionUnfinished) {
		return actNone
	}
	tail := strings.TrimSpace(lr.rs.resp.Content)
	if r := []rune(tail); len(r) > 80 {
		tail = "..." + string(r[len(r)-80:])
	}
	Debug("[agent_loop] reply stops mid-sentence (%q), re-prompting: correction %d/%d", tail, lr.corrections.spend(correctionUnfinished), maxCorrectionsPerKind)
	lr.emitDiag("unfinished-reply-corrected", "The reply stopped mid-sentence; asked for the rest.")
	lr.correctRound("Stopped mid-sentence; asked for the rest, which follows below.")
	lr.history = append(lr.history, Message{
		Role:    "user",
		Content: frameworkNoticeTag + fmt.Sprintf("Your reply stops mid-sentence (it ends %q), so the user has an unfinished message. Send the rest now: finish what you were saying. If it was leading into questions for the user, ask them; if it was leading into an action, take it with a real tool call.", tail),
	})
	return actContinue
}

// The fixed notes the built-in guards send, shown to the admin and
// replaceable per tier (replyguard settings). A guard whose note is built from
// the reply it caught has none here and is not editable.
const (
	noteRoleBreak     = "Your last attempt at a reply was withdrawn: it began mid-sentence and carried on the user's message in their voice, as if you were them. Their message is complete as sent, and nothing in the withdrawn text was their request. Answer it now, as yourself: act on what they asked."
	noteMalformedCall = "Your last tool call could not be read by the model provider (it was malformed) and was dropped, so it did not run and the user has seen only the text before it. Make the call again now, with arguments that match the tool's schema exactly: valid JSON, only the listed fields, the right types."
	noteTruncated     = "Your previous reply was CUT OFF before you finished it: you did not choose to stop. Continue from where you left off without repeating what you already said. If you were about to call a tool, emit the real structured tool call now; keep any preamble short so the call itself fits."
	noteActionPromise = "You ended your turn saying you were about to do something, and then called no tool for it, so nothing happened. Nothing runs after your turn ends; the user is left holding a sentence. If you meant to do it now, do it NOW with a real tool call. Your previous reply is already on the user's screen, so once the work is done, reply with only what is new (what you did and how it went), not that reply again. If it was an offer that waits on the user, or there is nothing left to do, send your previous reply again exactly as it was, and say nothing about this note: the user never sees it, so a reply about it reads as nonsense to them."
	noteAnnouncedCall = "Your previous reply ended by announcing a call or content that never followed (it ends with a colon). If you meant to run a tool, emit the REAL structured tool call NOW: never write it out as text or stop after describing it. If no tool exists for what you described, say so plainly and finish the reply instead."
	noteCollapse      = "Your previous round produced no visible reply (you reasoned but wrote nothing the user can see) and called no tool. Don't end a turn empty-handed: either produce concrete text now, or call a relevant tool. If the user's question is too vague to act on, ask a clarifying question."
)

// The reply guards, as the admin sees them: what each catches, in plain
// words. Registered once; core/replyguard holds each one's mode per model and
// its firings. The finish check and the owner's guardrails are not here: those
// are the host's and the owner's rules, not the loop's fixes for a model.
func init() {
	for _, g := range []replyguard.Guard{
		{ID: correctionMalformedCall, Name: "Malformed tool call", Desc: "The provider rejected a tool call the model tried to make, so only its lead-in arrived. The model is asked for the call again.", Note: noteMalformedCall},
		{ID: correctionTruncated, Name: "Reply cut off at the length limit", Desc: "The provider stopped the reply at its output limit. The model is asked to carry on from where it stopped.", Note: noteTruncated},
		{ID: correctionOrphanedXML, Name: "Tool call written as markup", Desc: "The reply wrote a tool call as XML text naming a tool that does not exist. The markup is always removed; this asks the model for a real call."},
		{ID: correctionFakeToolCode, Name: "Tool call written as a text block", Desc: "The reply wrote a tool call as a <tool_code> block or ::name():: text, which runs nothing. The block is always removed; this asks for a real call."},
		{ID: correctionPhantomDelivery, Name: "Delivers a file that does not exist", Desc: "The reply says it sent or attached a file that nothing produced. It is taken back and the model asked again."},
		{ID: correctionRoleBreak, Name: "Carries on the user's message", Desc: "The reply continues the user's sentence in their voice instead of answering it. It is withdrawn and the model asked again.", Note: noteRoleBreak},
		{ID: correctionActionPromise, Name: "Promises an action and stops", Desc: "The reply ends on a promise to do something (\"let me check\", \"I'll look it up\") and nothing backs it: the turn called no tool, or it ends on \"let me\" after its tools already ran. The model is asked to do it or say what stops it.", Note: noteActionPromise},
		{ID: correctionAnnouncedCall, Name: "Announces a call that never comes", Desc: "The reply's last line introduces a call or a list (ending in a colon) and the turn stops there.", Note: noteAnnouncedCall},
		{ID: correctionUnfinished, Name: "Stops mid-sentence", Desc: "The reply's last line ends on a joining word or mark (\"and\", \"the\", a comma) or a colon that asks the user nothing. The model is asked to finish."},
		{ID: correctionToolMention, Name: "Names a tool instead of calling it", Desc: "A short lead-in names a tool in its text and makes no call. The model is asked to run it or answer plainly."},
		{ID: correctionCollapse, Name: "Thinks and says nothing", Desc: "The model reasoned at length and returned no reply and no call. It is asked for concrete output.", Note: noteCollapse},
		{ID: correctionGiveUp, Name: "Gives up with errors unaddressed", Desc: "The turn stops after tool errors while it still has rounds to spare. The model is asked to deal with the errors."},
		{ID: correctionUnkeptClaim, Name: "Claims work it did not do", Desc: "A judge compares the reply with what the turn's tools actually did, and catches a claim of work that never happened.", Judge: true, Asks: true},
		{ID: correctionMachinery, Name: "Explains its own machinery", Desc: "The same judge catches a reply explaining how the work is being run (ids, where it runs, check back later) when nobody asked.", Judge: true},
		{ID: correctionUngrounded, Name: "States an unchecked note as fact", Desc: "A judge catches a reply asserting something that traces only to an unchecked note. Runs only when such notes are in play.", Judge: true},
		{ID: correctionUnreadQuote, Name: "Quotes lines it never read", Desc: "The reply quotes, as exact lines, text that is in nothing the agent read or kept this turn: a line written from memory after its reads were trimmed, with a number or name come out wrong. Checked when the agent kept evidence or the turn trimmed its reads. The model is asked once to re-read the lines and quote them as they are, or take them out."},
		{ID: correctionAllClear, Name: "Says all clear against its own alerts", Desc: "The turn judge catches a reply calling things quiet, clear or idle while the standing activity it was shown reports a problem. Starts in shadow: it counts what it would have caught and changes nothing until it is turned on.", Judge: true, Default: replyguard.Shadow},
		{ID: correctionContradicts, Name: "Tells the user they are wrong without checking", Desc: "The turn judge catches a reply telling the person something they stated is wrong or not so (a date, an event, a release, who holds a role) when nothing this turn checked it. The model is asked to look it up first, or say it is not sure.", Judge: true},
		{ID: correctionUntraced, Name: "Details it cannot show a source for", Desc: "The reply's checkable details (figures, dates, times, versions, ids, paths, quoted phrases) are looked up by text search in everything the conversation read, in full. The agent is asked where each one the search cannot find came from, and only a detail it cannot show (no answer, unsure, or copied words that are in nothing it read) is sent back. What the search found is handed to the lead review and the source check. The search runs wherever either reads the reply; the agent is asked only where the lead review runs or the source check is on, not in shadow."},
		{ID: correctionUnsourced, Name: "Says what its sources do not", Desc: "A judge reads a reply against the pages and results the conversation read, and catches a date, number, role or order of events they contradict or do not give. One a source contradicts goes by the source; one none gives is looked up with a tool first. Runs for every agent, after a turn that read pages or search results. Starts in shadow: it counts what it would have caught and changes nothing until it is turned on.", Judge: true, Default: replyguard.Shadow},
	} {
		replyguard.Register(g)
	}
	// The checks above as one safeguard; gohort_help lists each of them by
	// its own Name and Desc beside this.
	RegisterSafeguard(Safeguard{Key: "reply.checks", Label: "Checks on a reply before it reaches you", By: "code",
		Does: "Reads each reply for mistakes a model makes in ways a program can notice: stopping mid-sentence, being cut off at the length limit, " +
			"promising to do something and calling nothing, writing a tool call out as text, saying a file was sent when nothing made one, " +
			"and, where the source check or lead review is on, a figure, date or quoted line it cannot show in anything the conversation read. A reply that trips one is sent back to be fixed.",
		YouSee: "A reply marked Corrected, with the reply after it finishing the job, or a reply struck through or folded behind a line saying why. " +
			"Nothing is deleted: the first reply stays in the conversation.",
		Then: "Use the thumbs-down under a reply corrected for no reason, or one that should have been caught, and say what was wrong. " +
			"An administrator sets each check On, Shadow (count only) or Off for each model under Administrator > Quality > Correction Checks."})
	RegisterSafeguard(Safeguard{Key: "loop.repeat", Label: "Stopping repeated tool calls", By: "code",
		Does: "Stops a tool call that keeps going nowhere: the same call failing the same way three times, the same call returning the same thing again and again, " +
			"or the same failure coming back however the call is varied. It also caps how many calls one round may make, and how often one turn may send work to the same agent.",
		YouSee: "Usually nothing. The agent is told to stop and try something else or tell you what is in the way, and may say so. " +
			"A turn that keeps failing the same way, or spends a great deal on the lead model, carries on with the worker model instead.",
		Then: "Nothing to set: it is always on. If the agent says it stopped trying, the reason it gives is the failure that kept coming back."})
}

// toolMentionTrips is the tool-mention guard's decision on a reply: the tool
// it names and makes no call to, "" when the guard leaves it alone. The
// loop's verdict is this; the guard's known replies are checked against it
// (agent_loop_replyguards_cases_test.go).
//
// Only a reply short enough to be a lead-in (leadInMaxLen, 600, the cutoff
// the runner uses for the same mis-emit): re-prompting a round whose content
// already streamed makes the retry stream a second time, the "...What API?"
// then "Fair point, I was just describing..." double. That is worth the risk
// only when the round is a preamble ("Let me get_joke") that plausibly meant
// to run the tool; a full answer that mentions a tool in passing is
// exposition, and a skipped correction leaves it standing. Only when no tool
// fired this turn.
func (lr *loopRun) toolMentionTrips(content string) (name string, needsArgs bool) {
	const noArgCorrectionMaxContentLen = 600
	if len(strings.TrimSpace(content)) > noArgCorrectionMaxContentLen || lr.toolFiredThisTurn {
		return "", false
	}
	name, needsArgs = mentionedUncalledTool(content, lr.handlers, lr.toolDefs)
	// A tool that already ran in this conversation, named in a reply that
	// does not lead into running it, is the work being described ("tonight's
	// weather work was mostly fetch_url"), not a call that went missing.
	// Corrected, the retry answered a note the person never saw.
	if name != "" && toolRanEarlier(lr.history, name) && !leadsIntoTool(content, name) {
		return "", false
	}
	return name, needsArgs
}

// promiseStalls is the action-promise guard's decision on a reply: it ends on
// a promise to act (replyStalledOnAPromise) and nothing backs it. A promise
// with no tool called this turn is backed by nothing; after tools ran, a
// promise for now ("let me") or to report back later is backed only by a job
// running in the background. The loop adds its own gates (rounds to spare,
// no errors pending, which is the give-up guard's) around this; the guard's
// known replies are checked against it.
func (lr *loopRun) promiseStalls(content string) bool {
	if !replyStalledOnAPromise(content) {
		return false
	}
	return !lr.toolFiredThisTurn || ((promiseIsForNow(content) || promisesALaterReport(content)) && !lr.cfg.backgrounded())
}

// roleBreakTrips is the role-break guard's decision: the reply carries on the
// person's last message in their voice instead of answering it. Not after a
// truncated lead (the reply is a continuation by design), and only against a
// message the person wrote, never a framework notice.
func (lr *loopRun) roleBreakTrips() bool {
	if lr.truncatedLead.Len() > 0 {
		return false
	}
	n := len(lr.history)
	if n < 2 || lr.history[n-2].Role != "user" || strings.HasPrefix(lr.history[n-2].Content, frameworkNoticeTag) {
		return false
	}
	return continuesUsersMessage(lr.rs.resp.Content, lr.history[n-2].Content)
}

// toolCallMarkupLeft is the orphaned-markup guard's decision on a reply that
// carried no call a known tool parsed from: tool-call markup is left in it, an
// attempt at a call whose name did not resolve.
func toolCallMarkupLeft(content string) bool {
	return strings.Contains(content, "<function=") || strings.Contains(content, "<tool_call>")
}

// replyGuardModel names the model whose reply the guards are judging.
func (lr *loopRun) replyGuardModel() string {
	if lr.rs.resp == nil {
		return ""
	}
	return lr.rs.resp.Model
}

// replyGuardTier is the tier that served the reply: its guard settings are
// the lead's or the worker's. "" when not recorded, which reads the settings
// for all tiers.
func (lr *loopRun) replyGuardTier() string {
	if lr.rs.resp == nil {
		return ""
	}
	switch lr.rs.resp.Tier {
	case LEAD:
		return replyguard.Lead
	case WORKER:
		return replyguard.Worker
	}
	return ""
}

// guardOff reports whether a guard is switched off for this reply's tier, so
// a judge guard does not spend its call.
func (lr *loopRun) guardOff(kind string) bool {
	return replyguard.ModeFor(kind, lr.replyGuardTier()) == replyguard.Off
}

// guardNote is the note a guard sends: the tier's setting when the admin
// replaced it, else the guard's own.
func (lr *loopRun) guardNote(kind, def string) string {
	if n := strings.TrimSpace(replyguard.Resolve(kind, lr.replyGuardTier()).Note); n != "" {
		return n
	}
	return def
}

// guardRetries is how many times a turn a guard may ask again on this tier.
func (lr *loopRun) guardRetries(kind string) int {
	return replyguard.Resolve(kind, lr.replyGuardTier()).Retries
}

// guardShadowed reports whether kind is in shadow on this turn's tier.
func (lr *loopRun) guardShadowed(kind string) bool {
	return replyguard.ModeFor(kind, lr.replyGuardTier()) == replyguard.Shadow
}

// recordShadowFiring counts a shadowed guard's firing as what it would have
// done, and says so in the log.
func recordShadowFiring(kind, tier, model, reply string) {
	replyguard.Record(kind, tier, model, reply, false)
	Debug("[agent_loop] %s would have fired (shadow on the %s tier): reply left as it is", kind, chooseStr(tier, "unknown"))
}

// guardActs is every reply guard's decision point: called once it has found
// its problem and has budget to correct it. On, the firing is counted and the
// guard acts. Shadow, it is counted as what the guard would have done and the
// reply is left alone. Off, nothing.
func (lr *loopRun) guardActs(kind string) bool {
	model, tier := lr.replyGuardModel(), lr.replyGuardTier()
	replyguard.NoteModel(tier, model)
	switch replyguard.ModeFor(kind, tier) {
	case replyguard.Off:
		return false
	case replyguard.Shadow:
		recordShadowFiring(kind, tier, model, lr.rs.resp.Content)
		return false
	}
	sid := replyguard.RecordSample(kind, tier, model, lr.rs.resp.Content, true)
	lr.guardPending = append(lr.guardPending, guardPending{kind: kind, model: model, sample: sid, toolsAt: lr.toolsRun})
	return true
}

// groundingJudge runs the grounding judge unless its guard is off for this
// model, in which case no call is made.
func (lr *loopRun) groundingJudge(ev TurnGroundingEvidence) (TurnGroundingVerdict, bool) {
	if lr.guardOff(correctionUngrounded) {
		return TurnGroundingVerdict{}, false
	}
	return judgeTurnGrounding(lr.cfg, ev)
}

// finalRoundAuthoredGuards runs the guards drafted from flagged replies
// (core/replyguard authored.go). Each is data: checks that must all hold and
// the note the model is sent. Structural checks run first and cost nothing; a
// judge check runs only when they all held. On, a firing strikes the reply
// (visible, crossed through, with the guard's name) and asks again with the
// guard's note; shadow counts it; off skips it, judge call included.
func (lr *loopRun) finalRoundAuthoredGuards() loopAction {
	content := lr.rs.resp.Content
	if strings.TrimSpace(content) == "" {
		return actNone
	}
	var rc *replyguard.ReplyContext
	for _, g := range replyguard.ActiveAuthored() {
		if lr.guardOff(g.ID) {
			continue
		}
		if rc == nil {
			rc = &replyguard.ReplyContext{Reply: content, Asked: LatestUserContent(lr.messages),
				Earlier: lr.earlierInTurn(), EarlierKnown: true, ToolCalls: len(lr.turnToolCalls)}
		}
		eff := replyguard.Resolve(g.ID, lr.replyGuardTier())
		checks, note := g.Checks, g.Correction
		if len(eff.Checks) > 0 {
			checks = eff.Checks
		}
		if strings.TrimSpace(eff.Note) != "" {
			note = eff.Note
		}
		res, err := replyguard.Evaluate(checks, *rc, lr.authoredJudge)
		if err != nil {
			Debug("[agent_loop] authored guard %s could not judge the reply: %v", g.ID, err)
			continue
		}
		if !res.Hit {
			continue
		}
		lr.noteUncorrected(g.ID, fmt.Sprintf("The %q check caught the reply again; no further re-prompt was left, so it was delivered as written.", g.Name))
		if !lr.corrections.available(g.ID) || lr.round >= lr.maxRounds || !lr.guardActs(g.ID) {
			continue
		}
		Debug("[agent_loop] authored guard %s caught the reply, re-prompting: correction %d/%d", g.ID, lr.corrections.spend(g.ID), maxCorrectionsPerKind)
		lr.emitDiag("authored-guard-corrected", fmt.Sprintf("The %q check caught the reply (%s) and the model was asked again.", g.Name, replyguard.DescribeAll(checks)))
		lr.strikeRound(fmt.Sprintf("Taken back by the %q check.", g.Name))
		lr.labelRevision(fmt.Sprintf("Revised for the %q check", g.Name))
		lr.history = append(lr.history, Message{
			Role:    "user",
			Content: frameworkNoticeTag + strings.TrimSpace(note),
		})
		return actContinue
	}
	return actNone
}

// earlierInTurn is what the assistant already said earlier in this turn: its
// text in the rounds since the person's message, before the current reply.
func (lr *loopRun) earlierInTurn() string {
	var parts []string
	for i := len(lr.history) - 2; i >= 0; i-- {
		m := lr.history[i]
		if m.Role == "user" && !strings.HasPrefix(m.Content, frameworkNoticeTag) {
			break
		}
		if m.Role == "assistant" && strings.TrimSpace(m.Content) != "" {
			parts = append([]string{m.Content}, parts...)
		}
	}
	return strings.Join(parts, "\n\n")
}

// authoredJudge answers an authored guard's judge check with the worker model.
func (lr *loopRun) authoredJudge(question string, rc replyguard.ReplyContext) (bool, error) {
	resp, err := lr.T.WorkerChat(lr.ctx, []Message{{Role: "user", Content: replyguard.JudgePrompt(question, rc)}},
		WithThink(false), WithRouteKey("framework.reply_guard.judge"), WithMaxTokens(8))
	if err != nil || resp == nil {
		return false, fmt.Errorf("judge call failed: %v", err)
	}
	return replyguard.JudgeAnswer(ResponseText(resp)), nil
}

// sameReply reports two replies that say the same thing; see
// replyguard.SameReply, which the guard outcomes use too.
func sameReply(a, b string) bool { return replyguard.SameReply(a, b) }

// restatesReply is replyguard.RestatesReply: b says a again in other words.
func restatesReply(a, b string) bool { return replyguard.RestatesReply(a, b) }

// guardPending is one correction this turn made, waiting to hear what it came
// to.
type guardPending struct {
	kind, model, sample string
	toolsAt             int
}

// settleGuardOutcomes tells each correction this turn made what it came to,
// and says so in the log when the answer is that the guard fired on a reply
// that was fine: the same reply came back, or one answering the correction.
// That is how tonight's misfires read, and until now only a person reading
// the conversation could see it.
// countGuardTurn counts the run against the tier and model that wrote its
// reply, so a guard's firings can be read per run on each model
// (replyguard.TurnTally), and a tier's change of model is seen at once.
func (lr *loopRun) countGuardTurn(resp *Response) {
	if resp == nil {
		return
	}
	switch resp.Tier {
	case LEAD:
		replyguard.CountTurn(replyguard.Lead, resp.Model)
	case WORKER:
		replyguard.CountTurn(replyguard.Worker, resp.Model)
	}
}

func (lr *loopRun) settleGuardOutcomes(resp *Response) {
	if resp == nil {
		return
	}
	for _, p := range lr.guardPending {
		out := replyguard.Outcome(p.kind, p.model, p.sample, resp.Content, lr.toolsRun > p.toolsAt)
		if replyguard.Misfire(out) {
			Log("[agent_loop] %s correction came to %q: the guard likely fired on a reply that was fine (see the guard's recent replies)", p.kind, out)
		}
	}
	lr.guardPending = nil
}

// silenceSentBack is the tool result a silence gets when a person is waiting
// and nothing would reach them.
const silenceSentBack = "Not silenced: whoever sent you this is waiting for your reply, a person in their chat or an agent that handed you the work, and nothing you made this turn would reach them. Answer in text now. stay_silent is for a turn whose reply is a picture or file you made, or for rooms and runs where nobody is waiting on you."

// silenceWithPersonWaiting settles a stay_silent call on a turn a person sent
// from their chat and is waiting on, or a run another agent handed over and
// waits on for its answer. It reports whether the turn closes.
//
// A model can read stay_silent as "I have answered, end the turn": it wrote
// "Hey! What's up?" and called it in the same response, or called it alone on
// "How are you doing" with "answered inline above" as its reason. The loop
// blanks text sent beside a silence (a room it was not addressed in must get
// nothing), so either way the person got no reply.
//
//   - Text written beside the silence is the reply: the silence is lifted and
//     the turn closes with it.
//   - With no text and nothing made (no picture, no video, no held reply),
//     nothing would reach the person: the call is sent back, lifted, and the
//     model answers next round.
//   - A silence whose reply is an attachment stands.
//   - A silence marked last_word stands when the person's message could only
//     be the end of a goodbye: short and asking nothing. Answering "you too"
//     with another "you too" kept a farewell going round. One marked so on a
//     message that asks something, or says more, is sent back as above.
//
// Each lift leaves a breadcrumb on the turn, and so does a last word kept.
func (lr *loopRun) silenceWithPersonWaiting(sess *ToolSession, idx int) bool {
	text := ""
	if lr.rs.resp != nil {
		text = strings.TrimSpace(lr.rs.resp.Content)
	}
	why := sess.SilencedReason
	if text != "" {
		sess.Silenced, sess.SilencedReason = false, ""
		Log("[agent_loop] round %d: stay_silent came with a %d-character reply and someone is waiting; sent the reply (reason given: %q)", lr.round, len(text), why)
		lr.emitDiag("silence-kept-reply", "The model called stay_silent with a reply written beside it. Whoever sent the turn was waiting, so the reply was sent.")
		return true
	}
	if len(sess.Images)+len(sess.Videos)+len(sess.inThreadReply) > 0 {
		return true
	}
	if sess.SilencedLastWord && closesAnExchange(LatestUserContent(lr.messages)) {
		Log("[agent_loop] round %d: stay_silent kept as the last word of a goodbye (reason given: %q)", lr.round, why)
		lr.emitDiag("silence-last-word", fmt.Sprintf("The model stayed quiet on a message it read as the end of a goodbye (its reason: %q).", why))
		return true
	}
	sess.Silenced, sess.SilencedReason = false, ""
	// The round's results message in history holds this same slice
	// (ToolResults: lr.rs.results), so the model reads this next round.
	lr.rs.results[idx].Content, lr.rs.results[idx].IsError = silenceSentBack, true
	Log("[agent_loop] round %d: stay_silent would have left whoever is waiting with nothing; sent back to the model (reason given: %q)", lr.round, why)
	lr.emitDiag("silence-sent-back", fmt.Sprintf("The model called stay_silent with no reply and nothing to deliver (its reason: %q). Whoever sent the turn was waiting, so it was asked to answer.", why))
	return false
}

// closesAnExchange reports whether a person's message is short enough, and
// asks nothing, to be only the end of a goodbye ("You too!", a wish returned
// with a name). The model says whether it is one; this bounds what it may
// leave unanswered when somebody is waiting.
func closesAnExchange(msg string) bool {
	msg = strings.TrimSpace(msg)
	if msg == "" || strings.ContainsAny(msg, "?\uFF1F") {
		return false
	}
	return len([]rune(msg)) <= 80 && len(strings.Fields(msg)) <= 12
}

// --- asking before correcting (replyguard.TripAsk) ---------------------------

// claimAskQuestion puts the turn judge's finding to the model. One line back,
// in one of two shapes, so the answer is read by the framework rather than
// argued with: a model asked "are you sure?" in open prose says yes, and
// what tells a real dispute from self-defence is a result it can point at.
const claimAskQuestion = "A check read your last reply as saying %q, and found that it did not happen: %s. Were you mistaken? Answer with one line and nothing else. " +
	"If you were mistaken: MISTAKEN. " +
	"If it did happen: EVIDENCE: <tool name> | <words copied exactly from that tool's result that show it happened>. " +
	"Only a result you actually received counts: the words are looked up in your tool results, and a paraphrase will not be found."

// claimAskTimeout bounds the side call. Past it the finding stands and the
// reply is corrected as it would have been without asking.
const claimAskTimeout = 90 * time.Second

// claimAskMinQuote is the shortest citation looked up: a few characters are
// in every tool result and show nothing.
const claimAskMinQuote = 12

// claimAskResult is what the model said when asked, kept for the correction
// that follows when it did not stand.
type claimAskResult struct {
	outcome string // replyguard.AskAgreed / AskUnbacked; "" when not asked
	answer  string
	why     string // for AskUnbacked: what was wrong with the answer
}

// lead opens the correction with the model's own answer, so the correction
// reads as the follow-through of what it said rather than an order.
func (r claimAskResult) lead() string {
	switch r.outcome {
	case replyguard.AskAgreed:
		return "Asked, you said you were mistaken. "
	case replyguard.AskUnbacked:
		return "Asked, you disputed it, but " + r.why + ", so the check stands. "
	}
	return ""
}

// trail is what the trail entry adds about the asking.
func (r claimAskResult) trail() string {
	switch r.outcome {
	case replyguard.AskAgreed:
		return " Asked first, the agent agreed it was mistaken."
	case replyguard.AskUnbacked:
		return " Asked first, the agent disputed it, but " + r.why + "."
	}
	return ""
}

// claimStandsWhenAsked puts an unkept-claim finding to the model when the
// guard is set to Ask on this tier, and reports whether its reply stands: it
// cited a tool result, and those words are in the record. Anything else (it
// agreed, cited nothing that is there, gave no usable answer, or could not be
// asked) leaves the correction to go ahead, with what it said in claimAsk.
func (lr *loopRun) claimStandsWhenAsked(v TurnClaimVerdict) bool {
	lr.claimAsk = claimAskResult{}
	if replyguard.Resolve(correctionUnkeptClaim, lr.replyGuardTier()).OnTrip != replyguard.TripAsk {
		return false
	}
	answer, err := lr.askModel(fmt.Sprintf(claimAskQuestion, truncForLog(v.Claim, 200), strings.TrimRight(strings.TrimSpace(v.Why), ".")))
	tool, quote, verb := readClaimAnswer(answer)
	res := claimAskResult{outcome: replyguard.AskUnbacked, answer: answer}
	switch {
	case err != nil:
		res.why = "it could not be asked (" + err.Error() + ")"
	case verb == "mistaken":
		res.outcome = replyguard.AskAgreed
	case verb != "evidence":
		res.why = "its answer was neither MISTAKEN nor EVIDENCE"
	case len([]rune(quote)) < claimAskMinQuote:
		res.why = "it quoted too little of a result to show anything"
	case !lr.recordHolds(quote):
		res.why = fmt.Sprintf("%q is in none of its tool results", truncForLog(quote, 120))
	default:
		lr.claimStood(v, tool, quote, answer)
		return true
	}
	lr.claimAsk = res
	v.asked(res.outcome, answer)
	lr.noteAskOutcome(res.outcome)
	Debug("[agent_loop] turn judge finding put to the model: %s (%s)", res.outcome, truncForLog(answer, 120))
	return false
}

// claimStood lets a reply stand on a citation the record holds: the trail
// says so, the review record is told it was disputed and stood, and the
// guard's tally counts it.
func (lr *loopRun) claimStood(v TurnClaimVerdict, tool, quote, answer string) {
	from := "a tool result"
	if tool != "" {
		from = tool + "'s result"
	}
	Debug("[agent_loop] turn judge finding disputed with %s (%q): the reply stands", from, truncForLog(quote, 80))
	lr.emitDiag("unkept-claim-disputed", fmt.Sprintf("A check read %q as not having happened (%s). Asked, the agent pointed at %s: %q, which is in the record, so the reply stands. Kept for review.",
		truncForLog(v.Claim, 120), strings.TrimRight(strings.TrimSpace(v.Why), "."), from, truncForLog(quote, 160)))
	v.asked(replyguard.AskStood, answer)
	v.settle("unkept-claim-disputed")
	lr.noteAskOutcome(replyguard.AskStood)
}

// noteAskOutcome tallies the answer against the sample guardActs just kept.
func (lr *loopRun) noteAskOutcome(outcome string) {
	sid := ""
	if n := len(lr.guardPending); n > 0 && lr.guardPending[n-1].kind == correctionUnkeptClaim {
		sid = lr.guardPending[n-1].sample
	}
	replyguard.RecordAsk(correctionUnkeptClaim, lr.replyGuardModel(), sid, outcome)
}

// askModel puts one question to the turn's own model, on the turn's own
// history, as a side call: nothing streams, and neither the question nor the
// answer joins the history. No tools and no thinking, as the forced final
// answer is asked, so a one-line answer is all it can give.
func (lr *loopRun) askModel(question string) (string, error) {
	if lr.T == nil || lr.T.LLM == nil {
		return "", errors.New("no model")
	}
	hist := append(append([]Message{}, lr.history...), Message{Role: "user", Content: frameworkNoticeTag + question})
	opts := []ChatOption{WithSystemPrompt(lr.systemPrompt), WithoutAutoDate(), WithThink(false)}
	if lr.deescalated != "" {
		opts = append(opts, WithRouteKey(""))
	} else {
		if lr.cfg.RouteKey != "" {
			opts = append(opts, WithRouteKey(lr.cfg.RouteKey))
		}
		if lr.cfg.TierOverride != TierUnset {
			opts = append(opts, WithTierOverride(lr.cfg.TierOverride))
		}
	}
	ctx, cancel := context.WithTimeout(lr.ctx, claimAskTimeout)
	defer cancel()
	resp, err := lr.T.LLM.Chat(ctx, hist, opts...)
	if err != nil {
		return "", err
	}
	if resp == nil {
		return "", errors.New("no answer")
	}
	lr.noteResponse(resp)
	out := strings.TrimSpace(resp.Content)
	if out == "" {
		out = strings.TrimSpace(resp.Reasoning)
	}
	return out, nil
}

// readClaimAnswer reads the one-line answer: verb "mistaken" or "evidence"
// ("" when it is neither), and for evidence the tool named and the words
// quoted. The first line that is one of the two counts, markdown aside.
func readClaimAnswer(answer string) (tool, quote, verb string) {
	for _, line := range strings.Split(answer, "\n") {
		line = strings.TrimSpace(strings.Trim(strings.TrimSpace(line), "*_`>"))
		upper := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(upper, "MISTAKEN"):
			return "", "", "mistaken"
		case strings.HasPrefix(upper, "EVIDENCE:"):
			rest := strings.TrimSpace(line[len("EVIDENCE:"):])
			if t, q, ok := strings.Cut(rest, "|"); ok {
				tool, rest = strings.TrimSpace(t), q
			}
			return tool, strings.Trim(strings.TrimSpace(rest), "\"'`“”"), "evidence"
		}
	}
	return "", "", ""
}

// recordHolds reports whether quote is in a tool result the model received:
// this turn's or an earlier one's still in the history, or the earlier work
// the host keeps. Compared without case and with spacing collapsed, since a
// copied line rarely keeps every space.
func (lr *loopRun) recordHolds(quote string) bool {
	norm := func(s string) string { return strings.Join(strings.Fields(strings.ToLower(s)), " ") }
	want := norm(quote)
	if want == "" {
		return false
	}
	has := func(s string) bool { return strings.Contains(norm(s), want) }
	for _, m := range lr.history {
		for _, tr := range m.ToolResults {
			if has(tr.Content) {
				return true
			}
		}
	}
	for _, list := range [][]string{lr.turnToolOutputs, lr.cfg.priorWork(), lr.cfg.priorTurnWork()} {
		for _, s := range list {
			if has(s) {
				return true
			}
		}
	}
	return false
}
