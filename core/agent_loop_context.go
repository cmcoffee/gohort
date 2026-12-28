package core

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cmcoffee/gohort/core/media"
)

// EstimateTokens approximates the token count of a string: a token for every
// digit, half a token for every ASCII punctuation mark, and a token for every
// 4.4 bytes of the rest. For per-billing accuracy, use a real tokenizer.
//
// It was len/4, which reads prose to within a few percent and everything
// else low: measured against Qwen4's tokenizer, which makes every digit a
// token, JSON ran 1.2-1.5x over it, HTML 1.3x, a live gohort log 1.75x, a
// pasted log 2x and a table of numbers 4x. A 30k-character log paste went
// out at 108% of the window. Counting digits and punctuation holds every
// one of those within 0.92-1.24x, prose and code unchanged. A tokenizer that
// groups digits (OpenAI's, Llama 3's) is over-counted on numbers, the safe
// direction: a round trims a little sooner, and the per-model correction
// (tokenRatio) takes up the rest.
func EstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	digits, punct := 0, 0
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c >= '0' && c <= '9':
			digits++
		case c > ' ' && c < 0x7f && !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z'):
			punct++
		}
	}
	rest := len(text) - digits - punct
	return rest*5/22 + digits + punct/2
}

// EstimateMessagesTokens sums the estimated token count across a slice
// of Messages — content AND the tool-result bodies hanging off it.
//
// The bodies are the point. A message's own content is a sentence; a tool
// result on it can be a hundred kilobytes, and a conversation's whole weight
// routinely lives there rather than in anything anybody typed. This counted
// content alone once, and the reading it produced ("history 4,635 tokens over
// 22 messages") was off by a factor of thirty on a thread the loop's own
// compaction measured at 151k — which is the sort of wrong that sends two
// fixes at the wrong layer before anyone doubts the instrument.
//
// Message-role overhead is still ignored: negligible at the scales any caller
// here cares about.
func EstimateMessagesTokens(msgs []Message) int {
	total := 0
	for i := range msgs {
		total += estimateMessageTokens(msgs[i])
	}
	return total
}

// estimateMessageTokens estimates one message: its content plus every tool
// result carried on it. The single definition of "how big is a message",
// shared by history compaction and by EstimateMessagesTokens, so two numbers
// about the same conversation cannot disagree. Unexported — callers outside
// core size whole histories, never one message.
func estimateMessageTokens(m Message) int {
	n := EstimateTokens(m.Content)
	for _, tr := range m.ToolResults {
		n += EstimateTokens(tr.Content)
	}
	return n + toolCallArgBytes(m)/4
}

// toolCallArgBytes is what a message's tool calls send as their arguments.
//
// Every earlier call goes back to the model with its arguments whole (see the
// OpenAI-compatible request builder), and an authoring turn's arguments are
// where its weight is: a page, a file, a script, sent as one argument. None of
// it was counted, so a thread could be ~120k tokens by every estimate here and
// past a 208k window at the provider, and neither compaction nor the recovery
// ladder could shrink what they could not see.
func toolCallArgBytes(m Message) int {
	n := 0
	for _, tc := range m.ToolCalls {
		if len(tc.Args) == 0 {
			continue
		}
		n += len(toolArgsJSON(tc.Args)) // as it is sent
	}
	return n
}

// elideOldToolArgs replaces the long string values in the arguments of older
// tool calls with a marker, oldest first, keeping the newest keepRecent calls
// whole, until the history fits budget. Returns the estimated tokens
// reclaimed. The call stays in the history with its name and its short
// arguments, so the model still knows what it did; the bulk it sent (a whole
// page, a file) is what goes. Copy on write: an arguments map can be shared
// with the stored turn, which must keep what was actually sent.
func elideOldToolArgs(msgs []Message, total, budget, keepRecent int, keep contextKeeper) (reclaimed int) {
	var calls []int
	for i := range msgs {
		if len(msgs[i].ToolCalls) > 0 {
			calls = append(calls, i)
		}
	}
	if len(calls) <= keepRecent {
		return 0
	}
	for _, i := range calls[:len(calls)-keepRecent] {
		if total-reclaimed <= budget {
			break
		}
		before := toolCallArgBytes(msgs[i])
		next := append([]ToolCall(nil), msgs[i].ToolCalls...)
		changed := false
		for j := range next {
			if keptCall(next[j].Name) {
				continue // a note or evidence is the agent's own record of what it found: never trimmed
			}
			if a, ok := elideLongArgs(next[j].Args, keep, next[j].Name).(map[string]any); ok && !sameArgs(a, next[j].Args) {
				next[j].Args = a
				changed = true
			}
		}
		if !changed {
			continue
		}
		msgs[i].ToolCalls = next
		reclaimed += (before - toolCallArgBytes(msgs[i])) / 4
	}
	return reclaimed
}

// noteToolName is the tool an agent writes a finding down with as it works
// (orchestrate's note tool): a sentence or two in place of the result it came
// from. Compaction trims old tool results and old call arguments to fit the
// window; it never trims a note, and a fold carries notes across word for
// word, since they are what stands in for what was trimmed.
const noteToolName = "note"

// evidenceToolName is the tool an agent keeps the exact lines a finding rests
// on with (orchestrate's evidence tool): it points at a file and its line
// numbers, or quotes a tool result, and the lines are checked against where
// they came from. Once the round is in, the lines move into the call itself
// (keepEvidence), so from there on evidence is kept exactly as a note is:
// never trimmed, and carried across a fold word for word.
const evidenceToolName = "evidence"

// keptCall is a call compaction never trims: a note or evidence.
func keptCall(name string) bool { return name == noteToolName || name == evidenceToolName }

// evidenceKeptArg is the argument keepEvidence puts the lines in.
const evidenceKeptArg = "kept"

// noteNudgeChars is the size from which a tool result carries the reminder to
// note what is needed from it, and noteNudgeEvery the fewest rounds between
// two reminders.
const (
	noteNudgeChars = 8000
	noteNudgeEvery = 3
)

// nudgeNotes ends this round's largest result, when it is large enough to be
// trimmed in a few rounds, with a reminder to note what will be needed from
// it. The note tool's description is read when a tool is being chosen, not
// when a 40k result has just come back, and agents given the tool did not
// use it, going back with recall for results compaction had trimmed instead.
// Only for an agent that has the tool, not in a round that already noted
// something, and at most once every noteNudgeEvery rounds so it stays a
// reminder rather than noise. Written into the result once, as it arrives,
// so the prompt prefix stays the same round to round.
func (lr *loopRun) nudgeNotes() {
	if _, ok := lr.handlers[noteToolName]; !ok {
		return
	}
	if lr.lastNoteNudge > 0 && lr.round-lr.lastNoteNudge < noteNudgeEvery {
		return
	}
	for _, w := range lr.rs.work {
		if w.tc.Name == noteToolName {
			return
		}
	}
	best := -1
	for i, r := range lr.rs.results {
		if !r.IsError && len(r.Content) >= noteNudgeChars && (best < 0 || len(r.Content) > len(lr.rs.results[best].Content)) {
			best = i
		}
	}
	if best < 0 {
		return
	}
	keepWith := "write it down with note now: what you found and where"
	if _, ok := lr.handlers[evidenceToolName]; ok {
		keepWith = "keep any line you will quote with evidence (a note is a paraphrase, and a line quoted from memory comes out wrong), and write findings down with note"
	}
	lr.rs.results[best].Content += fmt.Sprintf("\n\n[This result is %dk characters; older tool results are trimmed to fit the context a few rounds from now. If you will need something from it later, %s.]",
		len(lr.rs.results[best].Content)/1000, keepWith)
	lr.lastNoteNudge = lr.round
	Log("[agent_loop] round %d: reminded the agent to keep what it needs from a %dk-character result", lr.round, len(lr.rs.results[best].Content)/1000)
}

// trimNudgeShare is how full of its budget the history is, in percent, when
// the reminder that trimming is about to start is given.
const trimNudgeShare = 80

// nudgeBeforeTrim ends this round's last result, once a turn, with a reminder
// that older results are about to be trimmed, when the history with this
// round's results is near the budget compaction holds it to. nudgeNotes
// speaks only of one large result; an agent working in many small ones (a
// 32k trial, a dozen shell greps under 4k each) never heard it, was trimmed
// five times, and kept nothing, losing two findings it had read. Only for an
// agent that has the note tool, and not in a round that already noted.
func (lr *loopRun) nudgeBeforeTrim() {
	if lr.trimNudged || lr.rs.budget <= 0 || len(lr.rs.results) == 0 {
		return
	}
	if _, ok := lr.handlers[noteToolName]; !ok {
		return
	}
	for _, w := range lr.rs.work {
		if keptCall(w.tc.Name) {
			return
		}
	}
	est := EstimateMessagesTokens(lr.history) + EstimateMessagesTokens([]Message{{Role: "user", ToolResults: lr.rs.results}})
	if est*100 < lr.rs.budget*trimNudgeShare {
		return
	}
	keepWith := "write each finding down with note"
	if _, ok := lr.handlers[evidenceToolName]; ok {
		keepWith = "keep every line you will quote with evidence (a note is a paraphrase, and a line quoted from memory comes out wrong), and write each finding down with note"
	}
	last := &lr.rs.results[len(lr.rs.results)-1]
	last.Content += "\n\n[Older tool results in this conversation are about to be trimmed to fit the context. Anything you will need from them later is lost unless kept: " + keepWith + ", now.]"
	lr.trimNudged = true
	lr.lastNoteNudge = lr.round
	Log("[agent_loop] round %d: told the agent older results are about to be trimmed (history ~%d of a %d-token budget)", lr.round, est, lr.rs.budget)
}

// notesKeptMax is the most notes carried across a fold, the newest ones.
const notesKeptMax = 40

// notesCarriedHeader opens a block of notes carried across a fold. The same
// words open the block orchestrate carries across turns, so a block made by
// either is read back by both (notesIn).
const notesCarriedHeader = "[Your notes from earlier in this conversation, kept word for word:]"

// notesIn is the text of every note made in msgs, oldest first: each note
// call, and each line of a block an earlier fold carried across.
func notesIn(msgs []Message) []string {
	var out []string
	for i := range msgs {
		if at := strings.Index(msgs[i].Content, notesCarriedHeader); at >= 0 {
			out = append(out, carriedEntries(msgs[i].Content[at+len(notesCarriedHeader):])...)
		}
		for _, tc := range msgs[i].ToolCalls {
			if text := keptCallText(tc.Name, tc.Args); text != "" {
				out = append(out, text)
			}
		}
	}
	return out
}

// keptCallText is what a note or evidence call keeps: a note's text, or the
// lines keepEvidence put in an evidence call. "" for any other call, and for
// evidence whose lines never arrived (the call failed).
func keptCallText(name string, args map[string]any) string {
	key := "text"
	switch name {
	case noteToolName:
	case evidenceToolName:
		key = evidenceKeptArg
	default:
		return ""
	}
	text, _ := args[key].(string)
	return strings.TrimSpace(text)
}

// carriedEntries reads the entries of a carried block: each starts "- ",
// and a line indented under it continues it (evidence is several lines).
func carriedEntries(block string) []string {
	var out []string
	for _, line := range strings.Split(block, "\n")[1:] {
		if more, ok := strings.CutPrefix(line, "  "); ok && len(out) > 0 {
			out[len(out)-1] += "\n" + more
			continue
		}
		text, ok := strings.CutPrefix(line, "- ")
		if !ok {
			break
		}
		if text = strings.TrimSpace(text); text != "" {
			out = append(out, text)
		}
	}
	return out
}

// carriedNotes is the block that brings notes across a fold, the newest
// notesKeptMax of them, word for word; "" when there are none.
func carriedNotes(notes []string) string {
	if len(notes) == 0 {
		return ""
	}
	if len(notes) > notesKeptMax {
		notes = notes[len(notes)-notesKeptMax:]
	}
	var b strings.Builder
	b.WriteString(notesCarriedHeader)
	for _, n := range notes {
		b.WriteString("\n- ")
		b.WriteString(strings.ReplaceAll(n, "\n", "\n  "))
	}
	return b.String()
}

// contextKeeper keeps text that compaction is about to take out of the
// window, somewhere the agent can read it back, and returns what the
// placeholder should say about reading it ("read it back with recall
// id=..."); "" when it was not kept. The host app supplies it
// (AgentLoopConfig.KeepDropped), since only the app knows where its agent
// can look. Nil keeps nothing, and the placeholders say what they always
// said.
//
// It must return the same words for the same text: a placeholder is part of
// the prompt, and one that changed between rounds would cost the prompt
// cache every round.
type contextKeeper func(label, text string) string

// pointer is what keep says about reading text back, or "".
func (keep contextKeeper) pointer(label, text string) string {
	if keep == nil || strings.TrimSpace(text) == "" {
		return ""
	}
	return strings.TrimSpace(keep(label, text))
}

// rerunOr is a placeholder's last words: how to read the text back when it
// was kept, else the advice it gave before (re-run the tool, narrower).
func rerunOr(ptr, advice string) string {
	if ptr != "" {
		return "The whole of it: " + ptr + "."
	}
	return advice
}

// fmtSafe makes text safe inside a format string.
func fmtSafe(s string) string { return strings.ReplaceAll(s, "%", "%%") }

// toolNameFor is the name of the call a result answers, from the calls
// before it, for a kept result's label.
func toolNameFor(msgs []Message, i int, id string) string {
	for k := i; k >= 0; k-- {
		for _, tc := range msgs[k].ToolCalls {
			if tc.ID == id {
				return tc.Name
			}
		}
	}
	return "a tool"
}

// elisionMarkers begin every placeholder compaction leaves in history in
// place of text: an earlier call's long argument, an earlier tool result, an
// earlier message. A tool call carrying one sends the placeholder, not the
// text it stands for (elisionMarkerIn).
var elisionMarkers = []string{
	"[sent in this earlier call, elided to fit context:",
	"[earlier tool result elided to fit context:",
	"[earlier message elided to fit context:",
}

// elisionMarkerIn is the compaction placeholder a tool call's arguments carry,
// at any depth, or "". Builder sent one back as an app's notes, which
// replaced the notes with the line, and the app kept it from then on.
func elisionMarkerIn(v any) string {
	switch t := v.(type) {
	case string:
		for _, m := range elisionMarkers {
			if i := strings.Index(t, m); i >= 0 {
				if j := strings.Index(t[i:], "]"); j > 0 {
					return t[i : i+j+1]
				}
				return m
			}
		}
	case map[string]any:
		for _, x := range t {
			if m := elisionMarkerIn(x); m != "" {
				return m
			}
		}
	case []any:
		for _, x := range t {
			if m := elisionMarkerIn(x); m != "" {
				return m
			}
		}
	}
	return ""
}

// sentArgIndex is every long string a run's tool calls sent, by length in
// bytes: what an argument placeholder ("[sent in this earlier call, elided
// to fit context: N characters...]") stood for. A model building a new call
// from its history copies the placeholder where it meant "the same text as
// before", and the index puts that text back (restore). The strings are the
// history's own, so keeping them costs only the index.
type sentArgIndex map[int][]string

// add indexes every string in v long enough for compaction to elide.
func (ix sentArgIndex) add(v any) {
	switch t := v.(type) {
	case string:
		if len(t) <= elideLongArgMin || elisionMarkerIn(t) != "" {
			return
		}
		for _, s := range ix[len(t)] {
			if s == t {
				return
			}
		}
		ix[len(t)] = append(ix[len(t)], t)
	case map[string]any:
		for _, x := range t {
			ix.add(x)
		}
	case []any:
		for _, x := range t {
			ix.add(x)
		}
	}
}

// argPlaceholderRE is a whole value that is nothing but an argument
// placeholder (elideLongArgs), with the length it gives.
var argPlaceholderRE = regexp.MustCompile(`^\[sent in this earlier call, elided to fit context: (\d+) characters(?:; .*)?\]$`)

// original is the text s stood for when s is nothing but an argument
// placeholder and the run sent exactly one text of its length. Two texts of
// the same length leave it unknown, and the call is refused as before.
func (ix sentArgIndex) original(s string) (string, bool) {
	m := argPlaceholderRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return "", false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || len(ix[n]) != 1 {
		return "", false
	}
	return ix[n][0], true
}

// restore replaces, in place and at any depth, every value of v that is
// nothing but an argument placeholder the index can answer, and returns how
// many it replaced. A placeholder inside other text is left for the refusal:
// what the rest of that text meant around it is not known.
func (ix sentArgIndex) restore(v any) (n int) {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if s, ok := x.(string); ok {
				if orig, ok := ix.original(s); ok {
					t[k] = orig
					n++
				}
				continue
			}
			n += ix.restore(x)
		}
	case []any:
		for i, x := range t {
			if s, ok := x.(string); ok {
				if orig, ok := ix.original(s); ok {
					t[i] = orig
					n++
				}
				continue
			}
			n += ix.restore(x)
		}
	}
	return n
}

// elideLongArgMin is the shortest argument value worth replacing.
const elideLongArgMin = 400

// elideLongArgs is v with every string longer than elideLongArgMin replaced
// by a marker, at any depth, as a new value: v itself is not changed. Each
// replaced value is offered to keep, labelled by where it was (label).
func elideLongArgs(v any, keep contextKeeper, label string) any {
	switch t := v.(type) {
	case string:
		if len(t) > elideLongArgMin {
			if ptr := keep.pointer("what "+label+" was sent", t); ptr != "" {
				return fmt.Sprintf("[sent in this earlier call, elided to fit context: %d characters; %s]", len(t), ptr)
			}
			return fmt.Sprintf("[sent in this earlier call, elided to fit context: %d characters]", len(t))
		}
		return t
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = elideLongArgs(x, keep, label+"."+k)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = elideLongArgs(x, keep, label)
		}
		return out
	}
	return v
}

// sameArgs reports whether eliding changed nothing, by size: elision only
// ever shortens.
func sameArgs(a, b map[string]any) bool {
	return len(toolArgsJSON(a)) == len(toolArgsJSON(b))
}

// compactHistory bounds the agent loop's working history so a long
// multi-round session can't grow past the model's context window and
// trigger server-side context-shift (which silently drops the system
// prompt and degrades the model). When the estimated round size crosses
// the budget, it elides the BODIES of OLD tool results
// (Message.ToolResults[].Content) oldest-first — keeping the most recent
// few result messages full plus ALL conversational text — until back
// under budget. Mutates msgs in place: once a body is elided it stays
// elided on later rounds (cumulative). The model keeps the conversational
// structure (it knows the tool ran) but not the stale body, and can
// re-run the tool if it needs the data again. No-op when contextSize<=0
// or already under budget. See project_long_context_management.
//
// budget accounts for what ELSE occupies the window each round — the
// separately-sent system prompt + tool schemas + the thinking/response
// the model still has to generate — so history is trimmed to leave that
// headroom, not to 100% of the window.
// force=true is the LLM-driven / on-demand path (the compact_context
// tool): shed verbose history NOW regardless of budget, keeping only the
// newest result — for when the model knows it's done with a long tool
// output (e.g. a smoke-test report it has finished judging). force also
// works when contextSize is unset.
// It returns the history budget it computed, so a caller that wants to RECORD
// the budget reads the number this function actually used rather than
// recomputing the formula beside it. Two copies of one quantity is how a
// standing thread came to be reported at 4,635 tokens and 151,251 tokens by
// two layers of the same turn. 0 means compaction was off for this call.
func compactHistory(msgs []Message, systemPrompt string, toolTokens, contextSize int, force bool, keep contextKeeper) int {
	if contextSize <= 0 && !force {
		return 0
	}
	// Don't bother eliding small bodies.
	const elideMinBytes = 400
	// Steady-state cap on history relative to the window. Pulled from
	// operator tuning per compaction call so a live admin change tunes
	// without restart. Default 50% — a 200K context targets ~100K of
	// history. Prefill latency, llama.cpp's cache-hit ratio, and
	// Anthropic's prompt cache all degrade sharply when the prefix
	// grows turn-over-turn, so we deliberately don't fill the window.
	// The model can still re-run any tool whose body was elided.
	historyFractionCap := float64(GetAgentLoopTuning().HistoryBudgetPercent) / 100.0
	// Newest tool-result messages always kept full (the model needs recent
	// results to act on this round). On a forced compaction the model has
	// explicitly said it's done with the verbose history, so keep only 1.
	keepRecentToolMsgs := 4
	var budget int
	if force {
		keepRecentToolMsgs = 1
		budget = 0 // elide every elidable old body
	} else {
		budget = contextSize - EstimateTokens(systemPrompt) - roundReserve(contextSize, toolTokens)
		// Steady-state cap layered ON TOP of the window-minus-sysprompt
		// budget — whichever is tighter. Long sessions with a small
		// sysprompt would otherwise let history fill 75-85% of the
		// window; this pulls it down to ~50% so each round stays cheap
		// to prefill and the model has room to think+reply.
		if fractionBudget := int(float64(contextSize) * historyFractionCap); fractionBudget < budget {
			budget = fractionBudget
		}
		if floor := contextSize / 4; budget < floor {
			budget = floor // never starve history below 25% of the window
		}
	}
	// Any tool result past a round's share of the window, wherever it sits:
	// the cap a result gets as it arrives (capIngestedResults), held on every
	// round, because a later turn rebuilds its history from the stored
	// conversation with each result whole. Observed: a turn refused on its
	// FIRST round, before any tool ran, by results read the turn before.
	// Deterministic, so the prompt prefix stays the same round to round.
	if contextSize > 0 {
		capStoredResults(msgs, ingestCapsFor(contextSize), keep)
	}
	total := EstimateMessagesTokens(msgs)
	// Per-round breadcrumb — fires every compaction call so a long
	// session's history trajectory is visible under --debug without
	// waiting for an elision to fire the Log line below.
	Debug("[agent_loop] compaction check: history ~%d tokens, budget %d, window %d (msgs=%d)", total, budget, contextSize, len(msgs))
	if total <= budget {
		return budget
	}
	origTotal := total

	// FIRST, before anything else: cut down any SINGLE result too large to
	// coexist with a round at all.
	//
	// The newest tool-result message is otherwise spared unconditionally,
	// which is right when it is a normal size and catastrophic when it is not.
	// One tool returning eight megabytes bricks the conversation outright:
	// every following turn assembles a prompt that cannot fit, the recovery
	// path declines to touch the one thing making it too big, and no message
	// the user types can ever get through again. A recovery path that refuses
	// to touch the cause is not a recovery path.
	//
	// The cap is deliberately generous — a large file read or a wide search
	// must keep working — so this only fires on a result that could not have
	// been used in a round anyway.
	total -= capOversizedResults(msgs, contextSize, keep)
	if total <= budget {
		// Cutting the outlier was enough; leave the rest of history intact.
		if total < origTotal {
			Log("[agent_loop] compaction: truncated an oversized tool result, est %d→%d tokens (window=%d)", origTotal, total, contextSize)
		}
		return budget
	}

	var trIdx []int
	for i := range msgs {
		if len(msgs[i].ToolResults) > 0 {
			trIdx = append(trIdx, i)
		}
	}
	if len(trIdx) <= keepRecentToolMsgs {
		if total < origTotal {
			Log("[agent_loop] compaction: truncated an oversized tool result, est %d→%d tokens (window=%d)", origTotal, total, contextSize)
		}
		return budget // nothing old enough to safely elide
	}
	// Over budget, it trims further than the budget: down to
	// tune_agent_loop_trim_to_pct of it. Each trim changes an early message,
	// so the prompt cache reads nothing of the conversation after it and the
	// next call writes all of it again. Trimming only to the line left the run
	// over it again a few calls later, and it paid that rewrite every few
	// calls. Observed: a trim from 143,336 to 139,974 tokens against a budget
	// of 143,206, and the next call wrote 186,471 tokens to the cache.
	target := budget * TuneInt("tune_agent_loop_trim_to_pct") / 100
	elided := 0
	for _, i := range trIdx[:len(trIdx)-keepRecentToolMsgs] {
		if total <= target {
			break
		}
		for j := range msgs[i].ToolResults {
			body := msgs[i].ToolResults[j].Content
			if len(body) <= elideMinBytes {
				continue
			}
			how := "re-run the tool if you still need it"
			if ptr := keep.pointer("the result of "+toolNameFor(msgs, i, msgs[i].ToolResults[j].ID), body); ptr != "" {
				how = ptr
			}
			marker := fmt.Sprintf("[earlier tool result elided to fit context: was %d bytes; %s]", len(body), how)
			total -= EstimateTokens(body) - EstimateTokens(marker)
			msgs[i].ToolResults[j].Content = marker
			elided++
		}
	}
	// Then what earlier calls SENT: a page or a file written through a tool
	// rides in its call's arguments, and on an authoring thread that is most
	// of the history.
	argsReclaimed := 0
	if total > target {
		argsReclaimed = elideOldToolArgs(msgs, total, target, keepRecentToolMsgs, keep)
		total -= argsReclaimed
	}
	if elided > 0 || argsReclaimed > 0 {
		mode := "budget"
		if force {
			mode = "compact_context"
		}
		// Log (not Debug): compaction firing is infrequent (only over
		// budget or when the LLM asks) and notable — surface it so long-
		// session context management is visible without --debug.
		Log("[agent_loop] compaction (%s): elided %d old tool-result body(ies) and ~%d tokens of old tool-call arguments, est %d→%d tokens (budget=%d, trimmed toward %d, window=%d)", mode, elided, argsReclaimed, origTotal, total, budget, target, contextSize)
	}
	return budget
}

func init() {
	RegisterTunable(TunableSpec{
		Key:      "tune_agent_loop_trim_to_pct",
		Category: "Turns & context",
		Label:    "Trim a full agent run down to (% of its history budget)",
		Help:     "When a run's history outgrows its budget, how far below the budget it trims old tool results.",
		Detail: "A long agent run whose history passes its budget shortens its oldest tool results. Trimming only to the budget left it over again a few calls later, so it trimmed every few calls, and each trim changed an early message: the prompt cache then read nothing of the conversation after it, and the whole run was written to the cache again.\n\n" +
			"Trimming further leaves room, so the next calls fit without a trim and the conversation stays the same between trims. The cost is detail: more of the older results are cut to a note at once (the newest few are always kept whole, and the agent can run a tool again). " +
			"100 trims only to the budget, as before.",
		Kind:    KindInt,
		Default: 60,
		Min:     20,
		Max:     100,
	})
}

// capOversizedResults truncates any single tool result that could not fit in a
// round even on its own, and returns the estimated tokens reclaimed.
//
// Position-blind on purpose. Every other rule here spares the newest results
// because the model needs them to act; this one applies to all of them,
// because a body this size is not something the model can act on — it is a
// body that stops the round existing. Truncating it to something readable is
// strictly better than a turn that cannot run.
//
// The tail is kept rather than the head: a command's error is at the end of
// its output, and that is overwhelmingly what an oversized result is.
func capOversizedResults(msgs []Message, contextSize int, keep contextKeeper) (reclaimed int) {
	limit := oversizedResultBytes(contextSize)
	for i := range msgs {
		// Message CONTENT as well as tool results. A single message can be
		// just as impossible as a single result — a pasted document, a reply
		// that quoted its whole input — and capping only results left the
		// other half of history untouchable, which is what a live failure at
		// 1.4M tokens of conversation text turned out to be.
		if len(msgs[i].Content) > limit {
			was := EstimateTokens(msgs[i].Content)
			note := "[message truncated: it was %d bytes, larger than a whole round can hold, so only the last %d are kept]"
			if ptr := keep.pointer("an earlier message", msgs[i].Content); ptr != "" {
				note = "[message truncated: it was %d bytes, larger than a whole round can hold, so only the last %d are kept. " + fmtSafe(rerunOr(ptr, "")) + "]"
			}
			msgs[i].Content = truncateTail(msgs[i].Content, limit, note)
			reclaimed += was - EstimateTokens(msgs[i].Content)
		}
		for j := range msgs[i].ToolResults {
			body := msgs[i].ToolResults[j].Content
			if len(body) <= limit {
				continue
			}
			replaced := truncateTail(body, limit,
				"[tool result truncated: it was %d bytes, larger than a whole round can hold, so only the last %d are kept. "+
					fmtSafe(rerunOr(keep.pointer("the result of "+toolNameFor(msgs, i, msgs[i].ToolResults[j].ID), body),
						"Re-run the tool with a narrower query if you need the rest."))+"]")
			reclaimed += EstimateTokens(body) - EstimateTokens(replaced)
			msgs[i].ToolResults[j].Content = replaced
		}
	}
	return reclaimed
}

// oversizedResultBytes is the largest single tool result worth keeping whole,
// in bytes, derived from the window so a big-context model is not held to a
// small model's limit.
//
// A quarter of the window: a result larger than that leaves too little room
// for the system prompt, the tools and the reply for the round to be useful,
// whatever else is trimmed. The floor matters more than the fraction — when
// the window is unknown (contextSize 0, which is what a provider that never
// reported one gives us) an unbounded result would otherwise sail through the
// one check that could have caught it.
func oversizedResultBytes(contextSize int) int {
	const floor = 256 << 10 // 256 KiB ≈ 64k tokens
	if contextSize <= 0 {
		return floor
	}
	// contextSize is tokens; ~4 bytes each.
	quarter := contextSize / 4 * 4
	if quarter < floor {
		return floor
	}
	return quarter
}

// truncateTail keeps the END of an oversized body, prefixed with a note in the
// caller's words saying what was dropped.
//
// The tail rather than the head, everywhere: a command's error is at the end
// of its output, the conclusion is at the end of a reply, and the useful part
// of a long paste is rarely its opening. Trimming forward to the next newline
// avoids starting mid-line, which reads as corruption rather than as a cut.
func truncateTail(body string, limit int, noteFormat string) string {
	if len(body) <= limit {
		return body
	}
	kept := body[len(body)-limit:]
	if k := strings.IndexByte(kept, '\n'); k >= 0 && k < 200 {
		kept = kept[k+1:]
	}
	return fmt.Sprintf(noteFormat, sizeBeforeCuts(body), len(kept)) + "\n" + kept
}

// priorCutRE finds the note an earlier cut left in a body: every cut note
// says "it was N bytes".
var priorCutRE = regexp.MustCompile(`\[(?:message|tool result) (?:cut|truncated)[^\]\n]{0,80}?: it was (\d+) bytes`)

// sizeBeforeCuts is how big body was before any cut: the size an earlier
// cut's note gives, when it carries one, else its own. A body cut again in a
// later round (a turn whose model searched before answering) said "it was
// 42389 bytes" of a 90k paste: the size of the cut before, not of the paste.
func sizeBeforeCuts(body string) int {
	if m := priorCutRE.FindStringSubmatch(body); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > len(body) {
			return n
		}
	}
	return len(body)
}

// cutMiddle keeps the START and the END of an oversized message, about half
// of limit each, with the caller's note between them. A message carries its
// point at the start (what was asked) and, on the user's turn, gohort's
// recalled notes at the end: a tail-only cut kept the notes and lost the
// question, and the model answered "your message came through cut off, I only
// got recall notes". Cuts on rune boundaries.
func cutMiddle(body string, limit int, noteFormat string) string {
	if limit <= 0 || len(body) <= limit {
		return body
	}
	h := limit / 2
	for h > 0 && !utf8.RuneStart(body[h]) {
		h--
	}
	t := len(body) - (limit - h)
	for t < len(body) && !utf8.RuneStart(body[t]) {
		t++
	}
	if t <= h {
		return body
	}
	return body[:h] + "\n" + fmt.Sprintf(noteFormat, sizeBeforeCuts(body), h+len(body)-t) + "\n" + body[t:]
}

// elideOldMessageText drops the TEXT of older messages, newest-first-preserved,
// until history fits. Returns the estimated tokens reclaimed.
//
// This is the floor under everything else, and it exists because the loop had
// no way to trim conversation at all: compaction elided tool-result bodies and
// nothing else, so a long-lived thread whose bulk was ordinary message text
// could grow until every turn failed, permanently, with the recovery path
// reporting success at doing nothing. The upstream session layer bounds a
// thread too — but a last line of defence that cannot act on the commonest
// shape of history is not one.
//
// Structure is preserved: only Content is replaced, so tool calls and their
// results stay paired and the transcript's shape is intact. The newest
// keepWhole messages are never touched, because those are the ones the round
// is actually about.
func elideOldMessageText(msgs []Message, budgetTokens, keepWhole int, keep contextKeeper) (reclaimed int) {
	return elideOldMessageTextSparing(msgs, budgetTokens, keepWhole, -1, keep)
}

// elideOldMessageTextSparing is elideOldMessageText that also never touches
// msgs[spare] (-1 spares nothing): the turn's own question, which several tool
// rounds can push out of the newest keepWhole while it is still what the turn
// is answering.
func elideOldMessageTextSparing(msgs []Message, budgetTokens, keepWhole, spare int, keep contextKeeper) (reclaimed int) {
	if len(msgs) <= keepWhole {
		return 0
	}
	total := EstimateMessagesTokens(msgs)
	// What earlier calls sent goes before what was said: it is the bulk of an
	// authoring thread, and a call keeps its name and short arguments.
	if total > budgetTokens {
		n := elideOldToolArgs(msgs, total, budgetTokens, keepWhole, keep)
		total -= n
		reclaimed += n
	}
	for i := 0; i < len(msgs)-keepWhole && total > budgetTokens; i++ {
		body := msgs[i].Content
		if len(body) <= 400 || i == spare {
			continue
		}
		marker := fmt.Sprintf("[earlier message elided to fit context: was %d bytes]", len(body))
		if ptr := keep.pointer("an earlier "+roleName(msgs[i].Role)+" message", body); ptr != "" {
			marker = fmt.Sprintf("[earlier message elided to fit context: was %d bytes; %s]", len(body), ptr)
		}
		n := EstimateTokens(body) - EstimateTokens(marker)
		total -= n
		reclaimed += n
		msgs[i].Content = marker
	}
	return reclaimed
}

// shrinkBodyFloor is the least a body is cut to by shrinkLargestBodies: enough
// of its end to still say what it was.
const shrinkBodyFloor = 4096

// shrinkLargestBodies cuts the largest bodies anywhere in msgs, newest ones
// included, until the history fits budgetTokens: each cut halves one body
// (to no less than shrinkBodyFloor), keeping its end with a note. Tool
// results go first, since the tool can be run again; then the long values
// in tool-call arguments; a message's own text last. Returns the estimated
// tokens reclaimed. Recovery's last rung: every other one spares the newest
// messages, which is right until they are what does not fit.
func shrinkLargestBodies(msgs []Message, budgetTokens int, keep contextKeeper) (reclaimed int) {
	return shrinkLargestBodiesSparing(msgs, budgetTokens, -1, keep)
}

// shrinkLargestBodiesSparing is shrinkLargestBodies that never cuts the text
// of msgs[spare] (-1 spares nothing).
//
// A body cut more than once is cut again from what it was before the first
// cut, so it carries one note that gives its real size; halving the cut text
// put a note inside a note and the kept one named the size of the last cut
// ("it was 7674 bytes" on a 30k paste). A cut takes half at most and no more
// than the history is over by, so a body a little past the budget keeps most
// of itself.
func shrinkLargestBodiesSparing(msgs []Message, budgetTokens, spare int, keep contextKeeper) (reclaimed int) {
	total := EstimateMessagesTokens(msgs)
	origText := map[int]string{}
	origResult := map[[2]int]string{}
	// keepOf is how many of body's bytes the next cut keeps: the tokens the
	// history is over by, at this body's own bytes a token (a log of digits
	// is near 2, prose near 4.4), and a little more, half of it at most.
	keepOf := func(body string) int {
		n := len(body)
		perToken := 4.0
		if t := EstimateTokens(body); t > 0 {
			perToken = float64(n) / float64(t)
		}
		k := n - int(float64(total-reclaimed-budgetTokens)*perToken) - 512
		if k < n/2 {
			k = n / 2
		}
		return k
	}
	for total-reclaimed > budgetTokens {
		// The largest tool result, else the largest argument-heavy call,
		// else the largest message text, of what is still above the floor.
		bi, bj, best := -1, -1, shrinkBodyFloor
		for i := range msgs {
			for j, tr := range msgs[i].ToolResults {
				if len(tr.Content) > best {
					bi, bj, best = i, j, len(tr.Content)
				}
			}
		}
		if bi >= 0 {
			body := msgs[bi].ToolResults[bj].Content
			src, ok := origResult[[2]int{bi, bj}]
			if !ok {
				src = body
				origResult[[2]int{bi, bj}] = src
			}
			cut := truncateTail(src, keepOf(body),
				"[tool result cut to fit context: it was %d bytes, the last %d are kept. "+
					fmtSafe(rerunOr(keep.pointer("the result of "+toolNameFor(msgs, bi, msgs[bi].ToolResults[bj].ID), src),
						"Re-run the tool with a narrower query if you need the rest."))+"]")
			if len(cut) >= len(body) {
				break // nothing more comes off it
			}
			reclaimed += EstimateTokens(body) - EstimateTokens(cut)
			msgs[bi].ToolResults[bj].Content = cut
			continue
		}
		ai, abest := -1, shrinkBodyFloor
		for i := range msgs {
			if n := toolCallArgBytes(msgs[i]); n > abest {
				ai, abest = i, n
			}
		}
		if ai >= 0 {
			before := abest
			next := append([]ToolCall(nil), msgs[ai].ToolCalls...)
			for j := range next {
				if keptCall(next[j].Name) {
					continue
				}
				if a, ok := elideLongArgs(next[j].Args, keep, next[j].Name).(map[string]any); ok {
					next[j].Args = a
				}
			}
			msgs[ai].ToolCalls = next
			if after := toolCallArgBytes(msgs[ai]); after < before {
				reclaimed += (before - after) / 4
				continue
			}
		}
		ci, cbest := -1, shrinkBodyFloor
		for i := range msgs {
			if i != spare && len(msgs[i].Content) > cbest {
				ci, cbest = i, len(msgs[i].Content)
			}
		}
		if ci < 0 {
			break // nothing left above the floor
		}
		body := msgs[ci].Content
		src, ok := origText[ci]
		if !ok {
			src = body
			origText[ci] = src
		}
		note := "[message cut to fit context: it was %d bytes; its start and end, %d bytes, are kept]"
		if ptr := keep.pointer("an earlier "+roleName(msgs[ci].Role)+" message", src); ptr != "" {
			note = "[message cut to fit context: it was %d bytes; its start and end, %d bytes, are kept. " + fmtSafe(rerunOr(ptr, "")) + "]"
		}
		cut := cutMiddle(src, keepOf(body), note)
		if len(cut) >= len(body) {
			break // nothing more comes off it
		}
		reclaimed += EstimateTokens(body) - EstimateTokens(cut)
		msgs[ci].Content = cut
	}
	return reclaimed
}

// summarizeOldHistory folds the oldest part of a conversation into a summary,
// in chunks small enough that each fold call itself fits.
//
// This is the smart half of context recovery, and it is what should be tried
// before anything is thrown away. Eliding text is cheap and lossy: a thread
// that has been running for weeks loses what was decided in it, and the model
// carries on without knowing what it forgot. Summarizing costs LLM calls and
// keeps the substance, which is the trade worth making at the point where the
// alternative is a conversation that can no longer take a message at all.
//
// CHUNKED, because the thing that does not fit cannot be handed to a
// summarizer in one piece either — 1.4M tokens of history is not summarizable
// by a model with a 262k window. Each chunk is folded on its own and the folds
// are then folded together, so the work scales with the history rather than
// with the window.
//
// Returns the rewritten history and whether anything changed. Failure is not
// an error: a summarizer that is unavailable or refuses leaves history
// untouched and the caller falls through to elision, which still beats a turn
// that cannot run.
func (T *AppCore) summarizeOldHistory(ctx context.Context, msgs []Message, contextSize, keepWhole int, keep contextKeeper) ([]Message, bool) {
	if T == nil || T.LLM == nil || len(msgs) <= keepWhole {
		return msgs, false
	}
	foldEnd := safeCutPoint(msgs, len(msgs)-keepWhole)
	if foldEnd <= 0 {
		return msgs, false
	}
	// How much of the window one fold call may spend on input.
	//
	// Deliberately SMALL, and much smaller than the window allows. A fold is
	// remedial work on a server that is by definition under pressure — the
	// turn got here because something did not fit — and a large request is
	// exactly what such a server cannot place. Observed on llama.cpp as
	// "failed to find a memory slot for batch of size 2048" and slots being
	// purged mid-flight: asking for quarter-window folds meant the recovery
	// competed for KV cache with the very conversation it was rescuing.
	//
	// Summarizing does not need a big bite. Notes from twelve thousand tokens
	// are as good as notes from sixty-five, and the smaller request places
	// itself in a crowded cache where the larger one waits or evicts.
	chunkTokens := foldChunkTokens
	if q := contextSize / 4; q > 0 && q < chunkTokens {
		chunkTokens = q
	}

	var chunkSummaries []string
	var cur []Message
	curTokens := 0
	// Bounded. An unbounded fold count turns one failed turn into an
	// arbitrarily long sequence of LLM calls, which is a poor trade against
	// simply dropping old text — and on a loaded server it is a queue of
	// requests nobody asked for. Past the cap the caller falls through to
	// elision, which is lossy but immediate.
	budgetExhausted := false
	flush := func() {
		if len(cur) == 0 || budgetExhausted {
			cur, curTokens = nil, 0
			return
		}
		if len(chunkSummaries) >= maxFoldCalls {
			budgetExhausted = true
			cur, curTokens = nil, 0
			return
		}
		if s := T.foldChunk(ctx, cur); s != "" {
			chunkSummaries = append(chunkSummaries, s)
		}
		cur, curTokens = nil, 0
	}
	for i := 0; i < foldEnd; i++ {
		n := EstimateTokens(msgs[i].Content)
		for _, tr := range msgs[i].ToolResults {
			n += EstimateTokens(foldResultText(tr.Content)) // sized as foldChunk sends it
		}
		// A single message larger than a chunk is folded alone; capOversized
		// has already cut anything genuinely impossible, so this is a large
		// message rather than an absurd one.
		if curTokens+n > chunkTokens && len(cur) > 0 {
			flush()
		}
		cur = append(cur, msgs[i])
		curTokens += n
	}
	flush()

	if len(chunkSummaries) == 0 {
		return msgs, false
	}
	summary := strings.Join(chunkSummaries, "\n\n")
	// Fold the folds when there were several, so the result is one account of
	// the conversation rather than a pile of partial ones.
	if len(chunkSummaries) > 1 {
		if s := T.foldChunk(ctx, []Message{{Role: "user", Content: summary}}); s != "" {
			summary = s
		}
	}

	if budgetExhausted {
		Log("[agent_loop] context recovery: stopped after %d fold calls, the remainder falls to elision", maxFoldCalls)
	}
	header := "[Earlier conversation, summarized to fit the context window. " +
		"This replaces the messages themselves; treat it as an account of what was said and decided, not as something the user just wrote.]"
	if ptr := keep.pointer("the conversation before this summary", transcriptText(msgs[:foldEnd])); ptr != "" {
		header = "[Earlier conversation, summarized to fit the context window. " +
			"This replaces the messages in view; treat it as an account of what was said and decided, not as something the user just wrote. " +
			"The messages themselves are kept: " + ptr + ".]"
	}
	content := header + "\n\n" + summary
	// The agent's notes from the folded span come across word for word: a
	// summary restates them, and they are what the agent wrote so it would
	// not have to go back to what was folded.
	if carried := carriedNotes(notesIn(msgs[:foldEnd])); carried != "" {
		content += "\n\n" + carried
	}
	out := make([]Message, 0, keepWhole+1)
	out = append(out, Message{Role: "user", Content: content})
	out = append(out, msgs[foldEnd:]...)
	Log("[agent_loop] context recovery: folded %d earlier message(s) into a %d-byte summary across %d chunk(s)",
		foldEnd, len(summary), len(chunkSummaries))
	return out, true
}

// foldChunk summarizes one span. Returns "" on any failure, because every
// caller has a worse-but-working fallback and none of them should abort a
// turn because a salvage step did not work.
func (T *AppCore) foldChunk(ctx context.Context, span []Message) string {
	var b strings.Builder
	for _, m := range span {
		role := m.Role
		if role == "" {
			role = "message"
		}
		if c := strings.TrimSpace(m.Content); c != "" {
			fmt.Fprintf(&b, "%s: %s\n", role, c)
		}
		for _, tr := range m.ToolResults {
			if c := foldResultText(strings.TrimSpace(tr.Content)); c != "" {
				fmt.Fprintf(&b, "tool result: %s\n", c)
			}
		}
	}
	if strings.TrimSpace(b.String()) == "" {
		return ""
	}
	// Bounded so a salvage attempt cannot itself hang a turn that is already
	// in trouble.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	resp, err := T.WorkerChat(ctx, []Message{{
		Role: "user",
		Content: "Summarize this part of a conversation so it can replace the messages themselves.\n\n" +
			"Keep: what was asked, what was decided, what was done, any values, names, paths or numbers that later turns would need, and anything still outstanding. " +
			"Drop: pleasantries, restatements, and the exact wording. Write it as compact notes, not prose. No preamble.\n\n" +
			"---\n" + b.String(),
	}}, WithMaxRetries(1))
	if err != nil || resp == nil {
		Debug("[agent_loop] context recovery: a fold call failed (%v), falling back to elision for this span", err)
		return ""
	}
	return strings.TrimSpace(resp.Content)
}

// foldChunkTokens is the input budget for one summarization call, and
// maxFoldCalls bounds how many of them a single recovery may make. Both exist
// to keep a salvage attempt small on a server that is already struggling —
// see summarizeOldHistory.
const (
	foldChunkTokens = 12000
	maxFoldCalls    = 12
)

// foldResultBytes is the most of one tool result a fold call is handed, about
// a quarter of a chunk. A result may arrive at 15% of the window (ingestShare),
// some 30k tokens on a 200k model, and a message that size is folded alone, so
// without this one fold call ran at two and a half times the size the chunk
// budget exists to hold it to. It also keeps one large output from dominating
// the notes a chunk is boiled down to.
const foldResultBytes = foldChunkTokens

// foldResultText is a tool result as a fold call reads it: whole when it fits
// foldResultBytes, otherwise its head and its tail around a note of what was
// cut. Both ends, because the head says what the output is (the file, the
// listing, the response's opening) and the tail is where a command's error or
// final count lands. Cuts on rune boundaries.
func foldResultText(s string) string {
	if len(s) <= foldResultBytes {
		return s
	}
	h := foldResultBytes / 2
	for h > 0 && !utf8.RuneStart(s[h]) {
		h--
	}
	t := len(s) - foldResultBytes/2
	for t < len(s) && !utf8.RuneStart(s[t]) {
		t++
	}
	return s[:h] + fmt.Sprintf("\n[... %d bytes of this result cut for the summary ...]\n", t-h) + s[t:]
}

// contextRecoveryKeepWhole is how many of the newest messages stay verbatim
// through any recovery. The round is about those; folding them would salvage
// the turn by destroying the thing it was asked to do.
const contextRecoveryKeepWhole = 6

// stillTooBig estimates whether a round would still overflow. Deliberately an
// estimate: the exact figure belongs to the provider's tokenizer, and the only
// decision resting on this is whether to try one more salvage step.
func stillTooBig(msgs []Message, systemPrompt string, toolTokens, contextSize int) bool {
	if contextSize <= 0 {
		return false
	}
	return estimatePromptTokens(msgs, systemPrompt) > contextSize-roundReserve(contextSize, toolTokens)
}

// turnAsk is the index of the turn's own question: the newest user message
// that is a message and not tool results. -1 when there is none.
func turnAsk(msgs []Message) int {
	return turnAskSkipping(msgs, nil)
}

// turnAskSkipping is turnAsk past the notes the loop added itself (notes, and
// any framework notice): a round's pacing note is a user message too, and
// taken for the question it left the person's own message unspared, so round
// 10 of a turn elided the question it was still answering.
func turnAskSkipping(msgs []Message, notes map[string]bool) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role != "user" || len(m.ToolResults) > 0 || strings.TrimSpace(m.Content) == "" {
			continue
		}
		if notes[m.Content] || strings.HasPrefix(m.Content, frameworkNoticeTag) {
			continue
		}
		return i
	}
	return -1
}

// addRoundNotes puts the notes a round starts with (OnRoundStart) on the
// history and remembers them as the loop's own, not the person's.
func (lr *loopRun) addRoundNotes(notes []Message) {
	if len(notes) == 0 {
		return
	}
	if lr.loopNotes == nil {
		lr.loopNotes = map[string]bool{}
	}
	for _, m := range notes {
		lr.loopNotes[m.Content] = true
	}
	lr.history = append(lr.history, notes...)
}

// PromptClauses is what a loop run with this config and these tools adds to
// cfg.SystemPrompt: its standing clauses (grounding, actions, numbers, and the
// rest of setupPrompt). An app fitting its catalog to the window counts it
// before the loop starts: left out, Chat's fixed part read 12 KB under what was
// sent. The round budget line (a few dozen tokens, set by the round cap) is not
// in it.
func (cfg AgentLoopConfig) PromptClauses(tools []AgentToolDef) string {
	cfg.SystemPrompt = ""
	lr := &loopRun{cfg: cfg, tools: tools}
	lr.setupPrompt()
	return lr.systemPrompt
}

// turnAsk is the turn's question in this run's history, past the notes the
// loop added to it.
func (lr *loopRun) turnAsk() int {
	return turnAskSkipping(lr.history, lr.loopNotes)
}

// shrinkToWindow brings the round's history inside window (estimate units),
// each step only while the round still does not fit. Recovering from a
// refusal, it first cuts every old tool-result body but the newest and then
// summarizes the older conversation; both, and always, then older message text
// and then the largest bodies anywhere. Order matters: cheap-and-lossless,
// then costly-and-faithful, then cheap-and-lossy. Every cut leaves a pointer
// through the run's keeper.
//
// The first two are recovery's alone. Cutting every result but the newest
// mid-turn took the results this turn had just read, and the agent went back
// for them: a recall, the trim, and two more recalls six seconds later. Before
// sending, routine compaction has already cut the old results, so what is left
// to trim is older text, and the results the turn is working from stay.
func (lr *loopRun) shrinkToWindow(window int, recovering bool) {
	keep := lr.keeper()
	toolTokens := ToolSchemaTokens(lr.toolDefs)
	if recovering {
		compactHistory(lr.history, lr.systemPrompt, toolTokens, window, true, keep)
	}
	// Compaction only cuts bodies. If the bulk is ordinary conversation it is
	// still there, so SUMMARIZE the older span before throwing any of it away.
	if recovering && stillTooBig(lr.history, lr.systemPrompt, toolTokens, window) {
		if folded, ok := lr.T.summarizeOldHistory(lr.ctx, lr.history, window, contextRecoveryKeepWhole, keep); ok {
			lr.history = folded
		}
	}
	// A summarizer that is unavailable, failing or not asked for must not
	// leave the turn dead when dropping old text would let it run.
	// Before sending, the turn's own question is never cut: the round exists
	// to answer it. Recovery may cut it, keeping its start and end, because
	// a refused turn that cannot shrink is dead.
	spare := -1
	if !recovering {
		spare = lr.turnAsk()
	}
	// An attached file's text is whole in the workspace, so its preview in a
	// message goes before anything that cannot be read back, the turn's own
	// question included: that message keeps the person's words and the path.
	if stillTooBig(lr.history, lr.systemPrompt, toolTokens, window) {
		budget := window - EstimateTokens(lr.systemPrompt) - roundReserve(window, toolTokens)
		if n := shrinkAttachmentPreviewsIn(lr.history, budget); n > 0 {
			Log("[agent_loop] round %d: cut ~%d tokens of attachment previews, each file whole in the workspace, to fit the window", lr.round, n)
		}
	}
	if stillTooBig(lr.history, lr.systemPrompt, toolTokens, window) {
		budget := window - EstimateTokens(lr.systemPrompt) - roundReserve(window, toolTokens)
		if n := elideOldMessageTextSparing(lr.history, budget, contextRecoveryKeepWhole, spare, keep); n > 0 {
			Log("[agent_loop] round %d: elided ~%d tokens of older message text to fit the window", lr.round, n)
		}
	}
	// Every step above spares the newest messages, and when THEY are the bulk
	// (a few whole files read the round before) the round re-sent most of what
	// did not fit. Observed: 25 of 31 messages folded into a 3.7 KB summary
	// and the retry still went out at 770 KB.
	if stillTooBig(lr.history, lr.systemPrompt, toolTokens, window) {
		budget := window - EstimateTokens(lr.systemPrompt) - roundReserve(window, toolTokens)
		if n := shrinkLargestBodiesSparing(lr.history, budget, spare, keep); n > 0 {
			Log("[agent_loop] round %d: the newest messages were the bulk, cut ~%d tokens from their largest bodies", lr.round, n)
		}
	}
}

// fitBeforeSending trims a round that routine compaction left past the window
// before it goes out, rather than after the provider refuses it.
//
// Routine compaction cuts old tool results and old call arguments, and spares
// the newest results, all message text, the system prompt and the tools; a
// history whose weight is in those stays over. A model that refuses at its
// window then sends the turn through recovery, but one that takes far more
// than the window it is configured with (Claude takes 1M against gohort's
// 200k) never refuses, and the whole prompt went out and was billed: 336k
// tokens on a turn that said "thanks".
//
// No summary here. Recovery summarizes because the turn is otherwise dead;
// this runs on every round of a long thread past its window, and up to
// twelve fold calls a round is a minute of waiting and their cost each time.
// The cuts are deterministic, so a thread trimmed the same way round after
// round keeps its cached prefix.
func (lr *loopRun) fitBeforeSending() {
	window := lr.rs.window
	toolTokens := ToolSchemaTokens(lr.toolDefs)
	if !stillTooBig(lr.history, lr.systemPrompt, toolTokens, window) {
		return
	}
	// Measured as stillTooBig measures: the system prompt and history against
	// what the window leaves after the tools and the reply.
	limit := window - roundReserve(window, toolTokens)
	// The system prompt and the tools fill the window on their own: no
	// history fits, and nothing cut from it makes the prompt fit. Say so once
	// a turn and leave history alone.
	//
	// Only then. This used to give up when the reply's room did not fit
	// either, and that room was a fixed 26k: on a 32k window the system
	// prompt and tools always left none, so nothing was ever trimmed and a
	// 30k paste went out at 138% of the window. Trimming as far as it goes
	// still sends the smallest prompt the turn can have, and the most room
	// for the reply.
	if EstimateTokens(lr.systemPrompt)+toolTokens >= window {
		if lr.round <= 1 {
			Log("[agent_loop] the system prompt (~%d tokens) and tools (~%d) fill the %d-token window (estimate units) before any history: not trimming history, which cannot make it fit",
				EstimateTokens(lr.systemPrompt), toolTokens, window)
			lr.emitDiag("over-window-untrimmable", fmt.Sprintf("The system prompt and the tool definitions fill the model's %d-token window on their own, so trimming the conversation cannot make the prompt fit. Give this agent fewer tools or use a model with a larger window.", lr.cfg.ContextSize))
		}
		return
	}
	before := estimatePromptTokens(lr.history, lr.systemPrompt)
	lr.shrinkToWindow(window, false)
	// The turn's question is spared above, because the round exists to
	// answer it. When the prompt still leaves less than half the reply's room,
	// the other messages' text goes first, the newest included (each leaves a
	// pointer recall can read back): a 30k paste was cut while 6k of earlier
	// answers stayed. Only then is the question cut, once, keeping its start
	// and end. Sparing it past that sends a prompt the provider refuses, bills
	// past the window and reads past 100% on the meter, or leaves a thinking
	// model ~1.5k tokens, which its thinking spends before any reply.
	// Both cut to that line, not to the whole reply's room: the question
	// loses only what it must.
	wall := window - (roundReserve(window, 0) / 2)
	budget := wall - EstimateTokens(lr.systemPrompt) - toolTokens
	if estimatePromptTokens(lr.history, lr.systemPrompt)+toolTokens > wall {
		elideOldMessageTextSparing(lr.history, budget, 0, lr.turnAsk(), lr.keeper())
	}
	if estimatePromptTokens(lr.history, lr.systemPrompt)+toolTokens > wall {
		if n := shrinkLargestBodiesSparing(lr.history, budget, -1, lr.keeper()); n > 0 {
			Log("[agent_loop] round %d: the turn's own message leaves the reply too little of the window; cut ~%d tokens from its middle before sending", lr.round, n)
			lr.emitDiag("over-window-question-cut", fmt.Sprintf("The message this turn answers is too large for the model's %d-token window with the rest of the prompt, so its middle was cut before sending; its start and end were kept.", lr.cfg.ContextSize))
		}
	}
	after := estimatePromptTokens(lr.history, lr.systemPrompt)
	Log("[agent_loop] round %d: the system prompt and history were ~%d tokens after compaction, past the ~%d a %d-token window leaves after the tools and the reply (estimate units); trimmed to ~%d before sending",
		lr.round, before, limit, window, after)
	lr.emitDiag("over-window-trimmed", fmt.Sprintf("The prompt was past the model's %d-token window after the usual compaction, so older message text and the largest bodies were cut before it was sent (about %d to %d tokens, estimated).",
		lr.cfg.ContextSize, before, after))
}

// genHeadroom is what a round needs beyond its prompt: the thinking and the
// reply. The reserve was one constant, 34k, "for tool schemas + thinking +
// reply", sized on a turn carrying ~7.5k tokens of schemas. Builder carries
// ~55k, so its history budget was ~47k tokens too generous, and on a 128k
// model the round overflowed. The schemas are measured now; this is the rest
// of the old constant, so a turn with a typical catalog budgets as before.
const genHeadroom = 26000

// roundReserve is what a round holds back from history on top of the system
// prompt in a window of contextSize: this turn's tool schemas, as measured,
// plus room for the thinking and the reply, genHeadroom or a quarter of the
// window, whichever is less. A fixed 26k on a 32k window left no room for
// any history at all, so a small window was never trimmed and every
// recovery cut to the floor, the turn's own question with it.
func roundReserve(contextSize, toolTokens int) int {
	gen := genHeadroom
	if q := contextSize / 4; contextSize > 0 && q < gen {
		gen = q
	}
	return gen + toolTokens
}

// ToolSchemaTokens estimates what a catalog's schemas cost in every call: each
// tool as serialized, at the ~4 bytes a token EstimateTokens uses.
func ToolSchemaTokens(tools []Tool) int {
	n := 0
	for _, t := range tools {
		if b, err := json.Marshal(t); err == nil {
			n += len(b)
		}
	}
	return n / 4
}

// estimatePromptTokens is what the next call will cost: the system prompt plus
// every message body and tool result. Shared with the refusal bookkeeping below
// so "how big was the prompt we sent" and "is the prompt still too big" can
// never answer with different arithmetic.
//
// Tool SCHEMAS are not counted, so this reads low by however many the catalog
// carries (~7.5k tokens on the turn that prompted this work). That is the safe
// direction for both callers: an under-count makes stillTooBig keep cutting and
// makes a recorded ceiling stricter.
func estimatePromptTokens(msgs []Message, systemPrompt string) int {
	total := EstimateTokens(systemPrompt)
	for i := range msgs {
		total += EstimateTokens(msgs[i].Content)
		for _, tr := range msgs[i].ToolResults {
			total += EstimateTokens(tr.Content)
		}
		total += toolCallArgBytes(msgs[i]) / 4
	}
	return total
}

// recoveryWindow is the window to recover INTO after a provider has refused a
// prompt as too large: the smallest credible number available, because this is
// the one place where guessing high is useless and guessing low merely costs
// some history.
//
// refused is the estimated size of the prompt that was just rejected, and it is
// the only hard evidence in this branch — whatever the real ceiling is, it is
// below that. Recovering into anything larger is what let the whole ladder
// no-op: stillTooBig would report that the history already fits, so nothing
// after the first rung ever ran and the retry re-sent what had just been
// refused.
//
// Floored, so a refusal that has nothing to do with size can't drive recovery
// into a window too small to hold a turn at all.
func recoveryWindow(configured int, refusal error, refused int) int {
	window := configured
	if window <= 0 {
		window = contextWindowFromError(refusal)
	}
	if window <= 0 {
		window = fallbackRecoveryWindow
	}
	if refused > 0 {
		if capped := refused * 3 / 4; capped < window {
			window = capped
		}
	}
	if window < observedCeilingFloor {
		window = observedCeilingFloor
	}
	return window
}

// --- observed context ceilings ---------------------------------------------
//
// The configured window is a CLAIM. A refusal is a MEASUREMENT. Until these,
// the claim won every time, including in the branch that exists BECAUSE the
// claim was just proved wrong.
//
// What that looked like: a worker advertising a 262144-token window refused a
// prompt estimated at ~130k. Recovery read cfg.ContextSize, announced it was
// "recovering into a 262144-token window", and asked stillTooBig whether ~117k
// still didn't fit. It fit fine. So the ladder's summarize and elide rungs
// never ran, the retry sent an all-but-identical prompt, the same refusal came
// back, and the turn died — holding a window half of which it was never going
// to get. Every following turn then rebuilt a prompt against the same 262144
// and walked into the same wall.
//
// Note the shape of the evidence: on that deployment a 149,267-token prompt was
// ACCEPTED and a ~130k one refused later the same day, and refusals also hit
// ~5k-token summarizer sub-calls that could not have exhausted anything by
// themselves. So the real ceiling is not a property of our prompt at all — it
// moves with what else the worker is serving. That is what makes measuring it
// the right approach and a static number the wrong one, whatever the underlying
// cause turns out to be.

// observedCeilingTTL is how long a refusal is believed. Long enough to carry a
// conversation through the condition that caused it; short enough that a busy
// minute doesn't surrender half the window for the rest of the day.
const observedCeilingTTL = 30 * time.Minute

// observedCeilingFloor stops the feedback loop from collapsing the window to
// nothing if refusals arrive for some reason that has nothing to do with size.
// Below this an agent cannot carry a system prompt and a round of tool results,
// so clamping further would trade a failing turn for a useless one.
const observedCeilingFloor = 24000

// observedCeilings maps a configured window to the ceiling actually observed
// under it. Keyed by the configured number rather than by model because that is
// the figure loopContextSize already collapses both tiers into — the
// observation attaches to the same number the budget is derived from.
var observedCeilings sync.Map

// int (configured) → observedCeiling

type observedCeiling struct {
	tokens int       // largest prompt we are now willing to build
	at     time.Time // when the refusal was seen; the entry expires from here
}

// noteContextRefusal records that a prompt of refusedTokens was rejected as too
// large under the given configured window.
//
// Keeps three quarters of the refused size. The refusal proves the ceiling is
// BELOW that number but says nothing about how far below, and the margin also
// has to cover what estimatePromptTokens does not count (tool schemas) — so the
// recorded figure is deliberately stricter than the evidence strictly requires.
//
// The smallest refusal within the TTL wins: two refusals mean the ceiling is
// under both.
func noteContextRefusal(configured, refusedTokens int) {
	if configured <= 0 || refusedTokens <= 0 {
		return
	}
	ceiling := refusedTokens * 3 / 4
	if ceiling < observedCeilingFloor {
		ceiling = observedCeilingFloor
	}
	if ceiling >= configured {
		return // nothing learned: the refusal was already at or above the claim
	}
	if prev, ok := observedCeilings.Load(configured); ok {
		if p := prev.(observedCeiling); time.Since(p.at) < observedCeilingTTL && p.tokens <= ceiling {
			observedCeilings.Store(configured, observedCeiling{tokens: p.tokens, at: time.Now()})
			return
		}
	}
	Log("[agent_loop] context ceiling: a %d-token prompt was refused under a configured %d-token window, building to %d for the next %s",
		refusedTokens, configured, ceiling, observedCeilingTTL)
	observedCeilings.Store(configured, observedCeiling{tokens: ceiling, at: time.Now()})
}

// effectiveContextSize is the window to actually build against: the configured
// one, or the smaller ceiling a recent refusal measured.
//
// Expired observations are dropped rather than merely ignored, so a worker that
// stops refusing gets its full window back on its own — no restart, no setting.
// --- measured token ratio ---------------------------------------------------
//
// Every estimate here counts four bytes a token. Code, JSON and logs run
// nearer three with the tokenizers in use, so a prompt this file put at 165k
// tokens was over 208k at the provider, and compaction had been holding the
// conversation to a budget that was a quarter too generous all along. The
// provider counts the real number on every reply; comparing it with the
// estimate for the same prompt gives the correction, and compaction works
// from a window shrunk by it.
//
// Kept per model under each configured window, and the window's correction is
// the largest of them. Kept per window alone, every model sharing a size fed
// one number: one whose text runs near four bytes a token held it near 1 while
// a Claude model's prompts ran 1.76x the estimate, and compaction planned a
// 191k prompt that went out at 336k. A loop can run on either tier in one
// turn, so it plans for the model that counts highest, as loopContextSize
// plans for the smaller window.

type ratioKey struct {
	window int
	model  string // "" for a count that named no model (a refusal's)
}

var tokenRatios sync.Map // ratioKey -> float64: real tokens per estimated token

// Bounds on the ratio. Never below 1: a provider that leaves cached tokens
// out of its count would otherwise read as the estimate running HIGH, and
// loosen compaction past where it has always been.
const (
	tokenRatioMin = 1.0
	tokenRatioMax = 2.0
)

// noteTokenRatio folds one measurement in: the provider counted actual for a
// prompt estimated at estimated. It rises quickly and falls slowly, since the
// cost of guessing low is a refused turn and the cost of guessing high is
// some history compacted early. Small prompts say little and are skipped.
func noteTokenRatio(configured int, model string, estimated, actual int) {
	if configured <= 0 || estimated < 4000 || actual <= 0 {
		return
	}
	r := float64(actual) / float64(estimated)
	if r < tokenRatioMin {
		r = tokenRatioMin
	}
	if r > tokenRatioMax {
		r = tokenRatioMax
	}
	key := ratioKey{configured, model}
	prev := tokenRatioMin
	if v, ok := tokenRatios.Load(key); ok {
		prev = v.(float64)
	}
	next := prev + (r-prev)*0.1
	if r > prev {
		next = prev + (r-prev)*0.5
	}
	tokenRatios.Store(key, next)
}

// noteResponseRatio folds in what a reply says its prompt took: the whole
// prompt, cached part included. Anthropic's InputTokens is only the uncached
// remainder, a handful of tokens on a cache hit, so read alone it held the
// ratio at its floor and compaction never learned how far its estimate ran
// under (a 200k window met by 221k prompts).
func noteResponseRatio(configured, estimated int, resp *Response) {
	if resp == nil {
		return
	}
	if actual := resp.InputTokens + resp.CacheReadTokens + resp.CacheWriteTokens; actual > 0 {
		noteTokenRatio(configured, resp.Model, estimated, actual)
	}
}

// noteOverWindow logs, at the normal level, a reply whose whole prompt came
// back larger than the window compaction plans for, with what made it up as
// the loop estimates it. Compaction trims old tool results and old call
// arguments; it cannot trim the system prompt, the tool definitions, the
// newest results or message text, and a provider that accepts the prompt
// anyway (a model taking far more than its configured window) never forces
// the recovery that would. This line says which of those it was: 310k
// prompts against a 200k window on a model that took them all.
func (lr *loopRun) noteOverWindow(resp *Response) {
	window := lr.cfg.ContextSize
	if resp == nil || window <= 0 {
		return
	}
	actual := resp.InputTokens + resp.CacheReadTokens + resp.CacheWriteTokens
	if actual <= window {
		return
	}
	system := EstimateTokens(lr.systemPrompt)
	tools := ToolSchemaTokens(lr.toolDefs)
	history := estimatePromptTokens(lr.history, "")
	ran := 0.0
	if est := system + tools + history; est > 0 {
		ran = float64(actual) / float64(est)
	}
	Log("[agent_loop] round %d: a %d-token prompt went past the %d-token window (%s, tier=%v): system ~%d, tools ~%d (%d), history ~%d (%d msgs) estimated, so the estimate ran %.2fx under; this round's history budget was %d of a %d window in estimate units, correction now %.2fx",
		lr.round, actual, window, resp.Model, resp.Tier, system, tools, len(lr.toolDefs), history, len(lr.history), ran,
		lr.rs.budget, lr.rs.window, tokenRatio(window))
}

// tokenRatio is the measured correction for a configured window: the largest
// any model under it has measured, 1 when none has.
func tokenRatio(configured int) float64 {
	r := tokenRatioMin
	tokenRatios.Range(func(k, v any) bool {
		if k.(ratioKey).window == configured && v.(float64) > r {
			r = v.(float64)
		}
		return true
	})
	return r
}

// calibratedWindow is window in the estimate's own units: the real window
// shrunk by what the estimate is measured to miss.
func calibratedWindow(window, configured int) int {
	if window <= 0 {
		return window
	}
	return int(float64(window) / tokenRatio(configured))
}

// promptTokensInRefusal is the prompt size a refusal states ("your prompt
// contains at least 208401 input tokens"), 0 when it states none.
func promptTokensInRefusal(err error) int {
	if err == nil {
		return 0
	}
	m := refusalPromptPattern.FindStringSubmatch(err.Error())
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

var refusalPromptPattern = regexp.MustCompile(`(?i)prompt (?:contains|is|has)(?: at least)? (\d+)(?: input)? tokens`)

// ingestShare is the most of the window one tool result may take as it
// arrives: compaction runs at the start of a round, and a single round that
// read three whole files could put the next one past the window before it
// ever ran.
const ingestShare = 0.15

// capNoteSlack is room past a cap for the note a capped result carries.
const capNoteSlack = 2048

// ingestFloorBytes keeps the cap from starving a small window.
const ingestFloorBytes = 32 << 10

// roundShare is the most of the window one round's results may take between
// them. The per-result cap alone let a round of eight log reads, each just
// under it, arrive whole together: 432k-token prompts against a 200k window
// on a model that accepted them, every round of the turn.
const roundShare = 0.30

// shareFloorBytes is the least a result is cut to when a round's results are
// shared out, so a round of many still shows the start of each.
const shareFloorBytes = 4 << 10

// ingestCaps is what a round's tool results may take as they join the
// history: each one, and all of them together.
type ingestCaps struct {
	result, round int
}

// ingestCapsFor is the caps for a window (in estimate units, calibrated);
// zero, meaning no cap, when the window is unknown.
func ingestCapsFor(window int) ingestCaps {
	if window <= 0 {
		return ingestCaps{}
	}
	c := ingestCaps{result: ingestCapBytes(window), round: int(float64(window)*roundShare) * 4}
	if c.round < c.result {
		c.round = c.result
	}
	return c
}

// ingestCapBytes is the largest tool result a round takes in whole for a
// window (in estimate units, calibrated); 0 when the window is unknown.
func ingestCapBytes(window int) int {
	if window <= 0 {
		return 0
	}
	n := int(float64(window)*ingestShare) * 4
	if n < ingestFloorBytes {
		n = ingestFloorBytes
	}
	return n
}

// shares is how much of each result a round keeps: each whole up to the
// per-result cap, and when together they come to more than the round can
// carry, the largest cut to one common size so the small ones stay whole.
// It depends only on the sizes, so a round cut once is shared out the same
// way the next time.
func (c ingestCaps) shares(sizes []int) []int {
	out := make([]int, len(sizes))
	total := 0
	for i, n := range sizes {
		if c.result > 0 && n > c.result {
			n = c.result
		}
		out[i] = n
		total += n
	}
	if c.round <= 0 || total <= c.round {
		return out
	}
	order := make([]int, len(out))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return out[order[a]] < out[order[b]] })
	left := c.round
	for k, i := range order {
		rest := len(order) - k
		if out[i]*rest <= left {
			left -= out[i]
			continue
		}
		level := left / rest
		if level < shareFloorBytes {
			level = shareFloorBytes
		}
		for _, j := range order[k:] {
			if out[j] > level {
				out[j] = level
			}
		}
		break
	}
	return out
}

// sizesOf is the byte length of each result.
func sizesOf(results []ToolResult) []int {
	sizes := make([]int, len(results))
	for i := range results {
		sizes[i] = len(results[i].Content)
	}
	return sizes
}

// capStoredResults holds every round's tool results in msgs to their shares
// of caps, keeping each cut one's end with a note: for results already in
// the history, whose full text the paged store may no longer hold. Returns
// how many were cut.
func capStoredResults(msgs []Message, caps ingestCaps, keep contextKeeper) int {
	if caps.result <= 0 {
		return 0
	}
	n := 0
	for i := range msgs {
		shares := caps.shares(sizesOf(msgs[i].ToolResults))
		for j := range msgs[i].ToolResults {
			body := msgs[i].ToolResults[j].Content
			// Room for the note a capped result already carries, so one
			// that was cut (on arrival or a round ago) is not cut again
			// every round, shifting the prompt each time.
			if len(body) <= shares[j]+capNoteSlack {
				continue
			}
			msgs[i].ToolResults[j].Content = truncateTail(body, shares[j],
				"[tool result truncated to fit context: it was %d bytes, the last %d are kept. "+
					fmtSafe(rerunOr(keep.pointer("the result of "+toolNameFor(msgs, i, msgs[i].ToolResults[j].ID), body),
						"Re-run the tool with a narrower query if you need the rest."))+"]")
			n++
		}
	}
	return n
}

// capIngestedResults keeps a round's results within their shares of caps as
// they join the history: a larger one is kept whole in the paged-output store
// and arrives as its first window with a note naming the id to read on
// with, when the loop holds read_output; without it, its end is kept with a
// note saying how much there was. Returns how many were capped.
func capIngestedResults(results []ToolResult, caps ingestCaps, canPage bool, keep contextKeeper) int {
	if caps.result <= 0 {
		return 0
	}
	shares := caps.shares(sizesOf(results))
	n := 0
	for i := range results {
		body := results[i].Content
		if len(body) <= shares[i] {
			continue
		}
		if canPage {
			results[i].Content = SpillOutput(body, shares[i], "read_output")
		} else {
			results[i].Content = truncateTail(body, shares[i],
				"[tool result truncated as it arrived: it was %d bytes, more than one round can carry, so the last %d are kept. "+
					fmtSafe(rerunOr(keep.pointer("a tool result", body), "Re-run the tool with a narrower query for the rest."))+"]")
		}
		n++
	}
	return n
}

func effectiveContextSize(configured int) int {
	if configured <= 0 {
		return configured
	}
	v, ok := observedCeilings.Load(configured)
	if !ok {
		return configured
	}
	obs := v.(observedCeiling)
	if time.Since(obs.at) >= observedCeilingTTL {
		observedCeilings.Delete(configured)
		return configured
	}
	if obs.tokens < configured {
		return obs.tokens
	}
	return configured
}

// fallbackRecoveryWindow is what recovery assumes when nothing reports a
// window: neither the configuration nor the provider's refusal. Deliberately
// small. Recovering into a window smaller than the real one costs some history
// that need not have been folded; recovering into one larger than the real one
// achieves nothing and the turn stays dead.
const fallbackRecoveryWindow = 32000

// contextWindowFromError reads the window out of a provider's own refusal.
//
// The number is almost always right there in the message — llama.cpp says
// "exceeds the available context size (262144 tokens)", and the others phrase
// it differently around the same two figures. Reading it is what lets recovery
// work on a deployment where the optional ContextSizer is not implemented,
// which is the common case rather than an exotic one.
//
// Returns 0 when nothing recognizable is present; the caller then falls back.
func contextWindowFromError(err error) int {
	if err == nil {
		return 0
	}
	msg := err.Error()
	// The window is the SMALLER of the two numbers a refusal names: the other
	// is the prompt that did not fit. Collect every plausible token count and
	// take the smallest above a floor, which avoids depending on any one
	// provider's wording.
	var best int
	for _, m := range contextNumberPattern.FindAllStringSubmatch(msg, -1) {
		n, convErr := strconv.Atoi(m[1])
		if convErr != nil || n < 1000 {
			continue
		}
		if best == 0 || n < best {
			best = n
		}
	}
	return best
}

// contextNumberPattern finds token counts in a provider's error text.
var contextNumberPattern = regexp.MustCompile(`(\d{4,})\s*tokens?`)

// safeCutPoint moves a proposed history cut forward until it does not orphan a
// tool message from the assistant that called it.
//
// A message carrying ToolResults is rendered by every provider as one or more
// role:"tool" messages, and a tool message is only valid immediately after the
// assistant message holding the matching tool_calls. Cut between them and the
// model's own chat template rejects the request outright — llama.cpp answers
// "A tool message must follow an assistant or tool message", a 500 rather than
// a graceful degrade, which turns a context-recovery attempt into a harder
// failure than the one it was recovering from.
//
// Moving FORWARD rather than back: the pair is folded together, so the summary
// covers the call and its result as one event. Moving back would keep an
// assistant message whose results were summarized away, leaving the model
// looking at a call with no answer.
func safeCutPoint(msgs []Message, idx int) int {
	if idx <= 0 {
		return 0
	}
	if idx > len(msgs) {
		idx = len(msgs)
	}
	// Advance past any run of tool-result messages, and past the assistant
	// that owns them if the cut landed between the two.
	for idx < len(msgs) && len(msgs[idx].ToolResults) > 0 {
		idx++
	}
	return idx
}

// supersededMinTokens is the least dropSupersededResults will act on. Dropping
// a result changes history from that point, which costs the cached prefix
// behind it one cold prefill; a few hundred tokens saved is not worth that.
const supersededMinTokens = 4000

// dropSupersededResults replaces tool results that a later call in the same
// history made stale: a read of something written afterwards, or a read made
// again with the identical key. Builder reads a 36k page, edits it four
// times, reads it again, and every copy stayed in every later round: a
// session's history was 94% old tool results. Only results change, never a
// call's arguments, which a model reads as its own pattern and copies.
//
// Acts only when the total is at least supersededMinTokens, and copies a
// message's results before changing them, so the caller's history is never
// touched. Returns the tokens reclaimed.
func dropSupersededResults(msgs []Message, touches map[string]func(map[string]any) (string, bool)) int {
	if len(touches) == 0 {
		return 0
	}
	type ref struct {
		mi, ri int
		key    string
		write  bool
	}
	var refs []ref
	calls := map[string]ToolCall{}
	for mi := range msgs {
		// A result answers a call in the assistant turn before it. IDs can
		// repeat across turns ("call_0"), so the latest call with an id wins.
		for _, tc := range msgs[mi].ToolCalls {
			calls[tc.ID] = tc
		}
		for ri, tr := range msgs[mi].ToolResults {
			tc, ok := calls[tr.ID]
			if !ok {
				continue
			}
			fn := touches[tc.Name]
			if fn == nil {
				continue
			}
			if key, w := fn(tc.Args); key != "" {
				refs = append(refs, ref{mi, ri, key, w})
			}
		}
	}
	stale := map[[2]int]string{}
	total := 0
	for i, r := range refs {
		tr := msgs[r.mi].ToolResults[r.ri]
		if r.write || tr.IsError || len(tr.Content) < 400 {
			continue
		}
		for _, later := range refs[i+1:] {
			if later.write && (r.key == later.key || strings.HasPrefix(r.key, later.key+"|")) {
				stale[[2]int{r.mi, r.ri}] = "it was changed after this read, so this copy no longer holds; read it again if you need it"
			} else if !later.write && later.key == r.key {
				stale[[2]int{r.mi, r.ri}] = "the same read was made again later; the newer copy is the one to use"
			} else {
				continue
			}
			total += EstimateTokens(tr.Content)
			break
		}
	}
	if total < supersededMinTokens {
		return 0
	}
	cloned := map[int]bool{}
	for at, why := range stale {
		mi, ri := at[0], at[1]
		if !cloned[mi] {
			msgs[mi].ToolResults = append([]ToolResult(nil), msgs[mi].ToolResults...)
			cloned[mi] = true
		}
		msgs[mi].ToolResults[ri].Content = fmt.Sprintf("[earlier result dropped, %d bytes: %s]", len(msgs[mi].ToolResults[ri].Content), why)
	}
	return total
}

// roleName names a message's role for a kept message's label.
func roleName(role string) string {
	if role == "" {
		return "user"
	}
	return role
}

// transcriptText is msgs as one text: each message's role and words, each
// tool result after it. What a kept conversation span reads back as.
func transcriptText(msgs []Message) string {
	var b strings.Builder
	for _, m := range msgs {
		if c := strings.TrimSpace(m.Content); c != "" {
			fmt.Fprintf(&b, "[%s] %s\n\n", roleName(m.Role), c)
		}
		for _, tc := range m.ToolCalls {
			fmt.Fprintf(&b, "[%s called %s] %s\n\n", roleName(m.Role), tc.Name, toolArgsJSON(tc.Args))
		}
		for _, tr := range m.ToolResults {
			if c := strings.TrimSpace(tr.Content); c != "" {
				fmt.Fprintf(&b, "[tool result] %s\n\n", c)
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// --- what a run cut, and whether it was missed -------------------------------
//
// Cuts made to fit the window were visible only as log lines, and whether the
// model needed what was cut was visible not at all: the one case that showed
// was a model saying its question had been cut. Every cut goes through the
// run's keeper (it offers the text to be kept before it goes), so counting
// there sees all of them; and a call that reads cut text back, or re-runs a
// tool whose result was cut, is the direct sign that something cut was
// needed. One record a run, on the turn and in the log, when anything was cut.

// cutTally is what one run cut, by kind, and how often the model came back
// for something cut.
type cutTally struct {
	results, args, messages, folds int
	bytes                          int
	readBacks, reruns              int
}

// count files one cut, sorted by the label its cutter gave the keeper.
func (c *cutTally) count(label, text string) {
	switch {
	case strings.HasPrefix(label, "the result of"), strings.HasPrefix(label, "a tool result"):
		c.results++
	case strings.HasPrefix(label, "what "):
		c.args++
	case strings.HasPrefix(label, "the conversation before"):
		c.folds++
	default:
		c.messages++
	}
	c.bytes += len(text)
}

// keeper is the run's keeper (AgentLoopConfig.KeepDropped) with every cut
// counted on the way through. It keeps what the host's keeper keeps and
// answers what it answers; with no host keeper it keeps nothing, as before.
func (lr *loopRun) keeper() contextKeeper {
	inner := contextKeeper(lr.cfg.KeepDropped)
	return func(label, text string) string {
		lr.cuts.count(label, text)
		if inner == nil {
			return ""
		}
		return inner(label, text)
	}
}

// noteReadBack counts a call that reads back cut text (the host's
// ReadsBackCut), or that repeats a call whose result was cut.
func (lr *loopRun) noteReadBack(tc ToolCall) {
	if lr.cfg.ReadsBackCut != nil && lr.cfg.ReadsBackCut(tc.Name, tc.Args) {
		lr.cuts.readBacks++
		return
	}
	if rerunsACutResult(lr.history, tc) {
		lr.cuts.reruns++
	}
}

// rerunsACutResult reports whether an earlier call in msgs has tc's name and
// arguments and a result that was cut.
func rerunsACutResult(msgs []Message, tc ToolCall) bool {
	want := tc.Name + "\x00" + toolArgsJSON(tc.Args)
	same := map[string]bool{}
	for _, m := range msgs {
		for _, c := range m.ToolCalls {
			if c.ID != tc.ID && c.Name+"\x00"+toolArgsJSON(c.Args) == want {
				same[c.ID] = true
			}
		}
	}
	if len(same) == 0 {
		return false
	}
	for _, m := range msgs {
		for _, r := range m.ToolResults {
			if same[r.ID] && (strings.HasPrefix(r.Content, "[earlier tool result elided") || strings.HasPrefix(r.Content, "[tool result ")) {
				return true
			}
		}
	}
	return false
}

// reportCuts puts the run's record of its cuts on the turn and in the log,
// once, when anything was cut or came back.
func (lr *loopRun) reportCuts() {
	c := lr.cuts
	if c.results+c.args+c.messages+c.folds == 0 && c.readBacks+c.reruns == 0 {
		return
	}
	lr.cuts = cutTally{}
	var parts []string
	for _, p := range []struct {
		n    int
		what string
	}{{c.results, "tool result"}, {c.args, "call argument"}, {c.messages, "message"}, {c.folds, "span summarized"}} {
		if p.n == 1 {
			parts = append(parts, "1 "+p.what)
		} else if p.n > 1 {
			parts = append(parts, fmt.Sprintf("%d %ss", p.n, strings.Replace(p.what, "span summarized", "span", 1)))
		}
	}
	cut := "nothing"
	if len(parts) > 0 {
		cut = strings.Join(parts, ", ") + fmt.Sprintf(" (%s)", HumanSize(int64(c.bytes)))
	}
	Log("[agent_loop] context cuts this run: %s; read back %d, re-ran %d tool(s) whose result was cut", cut, c.readBacks, c.reruns)
	detail := "Cut to fit the context window this turn: " + cut + "."
	if c.readBacks+c.reruns > 0 {
		detail += fmt.Sprintf(" The model came back for cut text %d time(s) and re-ran %d tool(s) whose result was cut: it needed some of what was cut.", c.readBacks, c.reruns)
	} else {
		detail += " The model did not come back for any of it."
	}
	lr.emitDiag("context-cuts", detail)
}

// shrinkAttachmentPreviewsIn cuts attachment previews from the person's
// messages in msgs, oldest first, until the history fits budgetTokens. It
// loses nothing (every cut file is whole in the workspace), so it goes before
// any cut that does. Returns the estimated tokens reclaimed.
func shrinkAttachmentPreviewsIn(msgs []Message, budgetTokens int) (reclaimed int) {
	total := EstimateMessagesTokens(msgs)
	for i := 0; i < len(msgs) && total > budgetTokens; i++ {
		if msgs[i].Role != "user" {
			continue
		}
		cut, ok := media.ShrinkAttachmentPreviews(msgs[i].Content)
		if !ok {
			continue
		}
		n := EstimateTokens(msgs[i].Content) - EstimateTokens(cut)
		msgs[i].Content = cut
		total -= n
		reclaimed += n
	}
	return reclaimed
}

// --- evidence ------------------------------------------------------------------
//
// Evidence: the exact lines a finding rests on, kept word for word. An agent
// keeps what matters with note, in its own words. Evidence is the other half:
// the lines themselves, pointed at in a file or quoted from a tool result,
// checked against where they came from by the tool (the host app's evidence
// tool), and from then on carried as a note is. A note says what the agent
// concluded; evidence is what a conclusion rests on, and a reply that quotes
// something can be held to it (docs/design/log-triage.md, part 3).

// evidenceKeptReply is what the model sees in place of an evidence result
// once its lines are in the call: they are there, so the result would only
// say them twice.
const evidenceKeptReply = "Kept as evidence, word for word, in this call's arguments: it stays in view for the rest of the conversation."

// keepEvidence moves this round's evidence lines from each result into its
// call, where compaction leaves them alone and a fold carries them, as it
// does a note's text. Called once the round's results are in the history.
// A call whose result is an error kept nothing, and stays as it was.
func (lr *loopRun) keepEvidence() {
	ri := len(lr.history) - 1
	if ri < 1 || len(lr.history[ri].ToolResults) == 0 {
		return
	}
	ai := -1
	for i := ri - 1; i >= 0; i-- {
		if len(lr.history[i].ToolCalls) > 0 {
			ai = i
			break
		}
	}
	if ai < 0 {
		return
	}
	results := lr.history[ri].ToolResults
	var calls []ToolCall
	var kept []ToolResult
	for j, tc := range lr.history[ai].ToolCalls {
		if tc.Name != evidenceToolName {
			continue
		}
		for k, r := range results {
			if r.ID != tc.ID || r.IsError || strings.TrimSpace(r.Content) == "" {
				continue
			}
			if calls == nil {
				calls = append([]ToolCall(nil), lr.history[ai].ToolCalls...)
				kept = append([]ToolResult(nil), results...)
			}
			args := make(map[string]any, len(tc.Args)+1)
			for key, v := range tc.Args {
				args[key] = v
			}
			args[evidenceKeptArg] = strings.TrimSpace(r.Content)
			calls[j].Args = args
			kept[k].Content = evidenceKeptReply
		}
	}
	if calls != nil {
		lr.history[ai].ToolCalls = calls
		lr.history[ri].ToolResults = kept
	}
}

// Quoted lines in a reply: a line of a fenced block and a blockquote line,
// which is how an agent sets out lines it read. A phrase in quote marks or
// in inline code is not held to what was read: it is as often a label, a
// name, a tool's wording or the person's own words, and sending replies back
// for those ("Follow the folder", `returned_roots`) cost rounds and found
// nothing made up. Short lines are words, not quotes, and are left alone.
//
// The reply is read as the web view shows it (mdToHTML in the runtime's
// prelude): a fence runs from one ``` to the next wherever it stands, its
// label is the single word on its opening line, and a quoted line is
// compared as rendered, without the bold, links or code marks the agent
// dressed it in. TestTheQuoteCheckReadsTheReplyAsTheWebViewDoes keeps the two
// in step.
var (
	replyQuoteLineRE = regexp.MustCompile(`^>`)
	replyFenceRE     = regexp.MustCompile("(?s)```(.*?)```")
	replyFenceLangRE = regexp.MustCompile(`^([A-Za-z0-9_+.#-]*)[ \t]*\n`)
)

// outputFenceLangs are the labels of a fenced block that sets out what a
// tool or a program printed, the web view's own list of blocks that are not
// code, less "md" and "markdown", which are the agent's prose. A block with
// one of these labels, or with none, is held to what was read: that is where
// made-up log lines turned up. Any other label is code the agent wrote (a
// command to run, a script, a config to paste) or a draft in markdown.
var outputFenceLangs = map[string]bool{"text": true, "txt": true, "plain": true, "plaintext": true,
	"output": true, "log": true, "logs": true, "console": true}

// replyFence is one fenced block as the web view finds it.
type replyFence struct {
	lang, body string
	oneLine    bool // written on one line ("```npm install```"): a command, not lines read
}

func replyFences(reply string) []replyFence {
	var out []replyFence
	for _, m := range replyFenceRE.FindAllStringSubmatch(reply, -1) {
		f := replyFence{body: m[1], oneLine: !strings.Contains(m[1], "\n")}
		if l := replyFenceLangRE.FindStringSubmatch(m[1]); l != nil {
			f.lang, f.body = l[1], m[1][len(l[0]):]
		}
		out = append(out, f)
	}
	return out
}

// quoteBlock is one block of the reply that sets out lines: a fence, or a run
// of blockquote lines. first is its first line, as shown; lines are the ones
// long enough to hold to what was read.
type quoteBlock struct {
	first string
	lines []string
}

// The first line of a message the agent drafted: a subject line, or a
// greeting ("Hi Dana,", "Dear team,"), which is a short line of its own. A
// long line that opens with one ("Hello from the build server: step 3
// failed") is a line of output.
var (
	messageSubjectRE  = regexp.MustCompile(`(?i)^(?:subject|re|fwd?)\s*:`)
	messageGreetingRE = regexp.MustCompile(`(?i)^(?:hi|hello|hey|dear|greetings|good (?:morning|afternoon|evening))\b`)
)

// messageGreetingMax is the longest line taken for a greeting.
const messageGreetingMax = 60

// message is whether the block opens as a message: a draft the agent wrote,
// such as an email to a customer, and not lines it read.
func (b quoteBlock) message() bool {
	return messageSubjectRE.MatchString(b.first) || (len(b.first) <= messageGreetingMax && messageGreetingRE.MatchString(b.first))
}

func replyQuoteBlocks(reply string) []quoteBlock {
	var out []quoteBlock
	keep := func(b *quoteBlock, s string) {
		s = strings.Trim(strings.TrimSpace(s), ".,;:")
		s = strings.TrimSuffix(s, "...")
		if len(s) >= 12 && !quoteIsLocationRE.MatchString(s) {
			b.lines = append(b.lines, s)
		}
	}
	for _, f := range replyFences(reply) {
		if f.oneLine || (f.lang != "" && !outputFenceLangs[strings.ToLower(f.lang)]) {
			continue
		}
		var b quoteBlock
		for _, line := range strings.Split(f.body, "\n") {
			if b.first == "" {
				b.first = strings.TrimSpace(line)
			}
			if len(strings.TrimSpace(line)) >= 15 {
				keep(&b, line)
			}
		}
		out = append(out, b)
	}
	var run *quoteBlock
	for _, line := range strings.Split(replyFenceRE.ReplaceAllString(reply, "\n"), "\n") {
		if !replyQuoteLineRE.MatchString(line) {
			run = nil
			continue
		}
		if run == nil {
			out = append(out, quoteBlock{})
			run = &out[len(out)-1]
		}
		text := quotePlain(strings.TrimLeft(line, "> \t"))
		if run.first == "" {
			run.first = strings.TrimSpace(text)
		}
		if len(text) >= 15 {
			keep(run, text)
		}
	}
	return out
}

// replyQuotes is every line the reply quotes, in its blocks' order.
func replyQuotes(reply string) []string {
	var out []string
	for _, b := range replyQuoteBlocks(reply) {
		out = append(out, b.lines...)
	}
	return out
}

// The web view's rules inside a line, which a quoted line is read through:
// code spans first and left as they are, then bold, emphasis and links.
var (
	mdCodeSpanRE = regexp.MustCompile("`([^`\n]+)`")
	mdStrongRE   = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	mdEmRE       = regexp.MustCompile(`(^|[^*])\*([^*\n]+)\*`)
	mdUnderEmRE  = regexp.MustCompile(`(^|[\s(\["'])_([^_\s](?:[^_\n]*[^_\s])?)_($|[\s.,;:!?)\]"'])`)
	mdLinkRE     = regexp.MustCompile(`\[([^\]]+)\]\((?:https?:|[?#/])[^)\s]*\)`)
	mdAutoLinkRE = regexp.MustCompile(`<(https?://[^\s<>]+)>`)
	mdLeadMarkRE = regexp.MustCompile(`(?m)^[ \t]*(?:#{1,6}[ \t]+|[-*+][ \t]+|\d+[.)][ \t]+)`)
)

// quotePlain is text as the web view shows it, its markdown taken as
// formatting: "> **Error:** see [the guide](https://x)" reads "Error: see the
// guide". What is in a code span stays as written, as it does on the page,
// and so does an underscore inside a name (max_tokens).
func quotePlain(s string) string {
	var b strings.Builder
	last := 0
	for _, m := range mdCodeSpanRE.FindAllStringSubmatchIndex(s, -1) {
		b.WriteString(quotePlainProse(s[last:m[0]]))
		b.WriteString(s[m[2]:m[3]])
		last = m[1]
	}
	b.WriteString(quotePlainProse(s[last:]))
	return b.String()
}

func quotePlainProse(s string) string {
	s = mdLeadMarkRE.ReplaceAllString(s, "")
	s = mdStrongRE.ReplaceAllString(s, "$1")
	s = mdEmRE.ReplaceAllString(s, "$1$2")
	s = mdUnderEmRE.ReplaceAllString(s, "$1$2$3")
	s = mdLinkRE.ReplaceAllString(s, "$1")
	return mdAutoLinkRE.ReplaceAllString(s, "$1")
}

// quotePlaceholderRE is a placeholder or a mask in a quote, which the agent
// wrote and nothing it read holds: "/mcp/app/<slug>/", a template's "{id}",
// an address masked "85.217.140.x", "token: ****". One that is not in what
// was read is taken as a cut, so the rest of the quote is still checked; one
// that is ("<warning>" in a syslog line) is the line's own text.
var quotePlaceholderRE = regexp.MustCompile(`<[A-Za-z_][\w -]*>|\{[A-Za-z_]\w*\}|\b\d{1,3}(?:\.\d{1,3}){1,2}\.[xX*]\b|\*{3,}|\bX{3,}\b`)

// quoteIsLocationRE is a span that only says where something is, written as
// code: "logs/syslog:13106, 13580", "app.log:88-92", ":35279". It points at
// lines rather than quoting them, and is not held to what was read.
var quoteIsLocationRE = regexp.MustCompile(`^[\w./-]*:\d+(?:\s*[-,]\s*\d+)*(?:\s+onward)?$`)

// squash collapses whitespace, so a quote that rewrapped a line still matches.
func squash(s string) string { return strings.Join(strings.Fields(s), " ") }

// hasEvidence is whether the conversation has kept any evidence: the check
// below holds a reply to it only then, so an agent that never used evidence
// is not flagged for quoting.
func hasEvidence(msgs []Message) bool {
	for _, m := range msgs {
		if strings.Contains(m.Content, notesCarriedHeader) && strings.Contains(m.Content, "- "+evidenceEntryPrefix) {
			return true
		}
		for _, tc := range m.ToolCalls {
			if tc.Name == evidenceToolName && keptCallText(tc.Name, tc.Args) != "" {
				return true
			}
		}
	}
	return false
}

// cutThisTurn is whether this turn cut a tool result, a message or a span to
// fit the context.
func (lr *loopRun) cutThisTurn() bool {
	if lr.cuts.results+lr.cuts.messages+lr.cuts.folds > 0 {
		return true
	}
	for _, m := range lr.history {
		for _, r := range m.ToolResults {
			if strings.HasPrefix(r.Content, "[earlier tool result elided") || strings.HasPrefix(r.Content, "[tool result ") {
				return true
			}
		}
	}
	return false
}

// evidenceEntryPrefix opens every evidence entry the host's tool writes, so
// a carried block says which of its entries are evidence.
const evidenceEntryPrefix = "[evidence] "

// unsupportedQuotes is the reply's quotes that appear nowhere the agent read:
// not in its evidence, not in a tool result still in the history, not in
// what this turn's tools returned, not in a message. Checked when the
// conversation has kept evidence, or when this turn cut tool results or
// messages to fit: an agent whose reads were trimmed quotes from memory, and
// in a 32k trial it quoted Postgres lines that were never in the log, a PID
// and a file name made up, with no evidence kept to trip the check.
func (lr *loopRun) unsupportedQuotes(reply string) []string {
	if !hasEvidence(lr.history) && !lr.cutThisTurn() {
		return nil
	}
	blocks := replyQuoteBlocks(reply)
	if len(blocks) == 0 {
		return nil
	}
	var hay strings.Builder
	for _, m := range lr.history {
		// The reply itself, and a framework notice: a send-back lists the
		// unread quotes, and must not make them read.
		if (m.Role == "assistant" && m.Content == reply) || (strings.HasPrefix(m.Content, frameworkNoticeTag) && !strings.Contains(m.Content, notesCarriedHeader)) {
			continue
		}
		hay.WriteString(m.Content)
		hay.WriteByte('\n')
		for _, tc := range m.ToolCalls {
			hay.WriteString(keptCallText(tc.Name, tc.Args))
			hay.WriteByte('\n')
		}
		for _, r := range m.ToolResults {
			hay.WriteString(r.Content)
			hay.WriteByte('\n')
		}
	}
	for _, o := range lr.turnToolOutputs {
		hay.WriteString(o)
		hay.WriteByte('\n')
	}
	// What this turn's tools returned in full, though the context has since
	// cut it, and the system prompt (memory, notes, skills): both were read.
	for _, o := range lr.turnReads {
		hay.WriteString(o)
		hay.WriteByte('\n')
	}
	hay.WriteString(lr.systemPrompt)
	seen := squash(hay.String())
	// What was read, rendered as well, made only when a quote is not in it as
	// written: a line quoted from the system prompt, a skill or a README the
	// agent opened is markdown there, and the quote, read as shown, is not.
	plainSeen := ""
	found := func(q string) bool {
		if quoteFound(seen, q) {
			return true
		}
		if plainSeen == "" {
			plainSeen = squash(quotePlain(hay.String()))
		}
		return quoteFound(plainSeen, q)
	}
	var out []string
	for _, b := range blocks {
		var missing []string
		for _, q := range b.lines {
			if !found(q) {
				missing = append(missing, q)
			}
		}
		// A message the agent drafted (an email to a customer) is in nothing
		// it read, every line of it, and is its own writing: its details are
		// the fact trace's to check. One with lines that were read quotes a
		// message it read, and the rest of it is held.
		if b.message() && len(missing) == len(b.lines) {
			continue
		}
		out = append(out, missing...)
	}
	return out
}

// turnReadsMax is the most of this turn's tool output kept for the quote
// check. Past it a turn's later reads are left out, and a quote from them is
// checked against the rest as before.
const turnReadsMax = 4 << 20

// keepRead keeps a tool's whole result, with the call it came from, for the
// quote check and the fact trace, within
// turnReadsMax, and never for the model. turnToolOutputs keeps 600
// characters of each, and a turn that cut its results to fit, which is when
// the check runs, was told it quoted lines it had read from the cut part.
func (lr *loopRun) keepRead(label, result string) {
	if result == "" || lr.turnReadBytes+len(result) > turnReadsMax {
		return
	}
	lr.turnReads = append(lr.turnReads, result)
	lr.turnReadLabels = append(lr.turnReadLabels, label)
	lr.turnReadBytes += len(result)
}

// quoteLocationRE is a location an agent writes in front of a line it quotes
// from a file: "syslog:12037", "app.log:88", "L88:", "88:". It is the agent's
// note of where the line is, not part of the line.
var quoteLocationRE = regexp.MustCompile(`^(?:[\w./-]+:\d+:?|L?\d+:)\s+`)

// quoteFound is whether a quoted passage is in what the agent read: with a
// leading location taken off, and with a cut marked "..." allowed, so long
// as every piece of 12 characters or more is there. A quote whose pieces are
// all shorter than that says too little to check, and is not held to it.
func quoteFound(seen, q string) bool {
	q = quoteLocationRE.ReplaceAllString(strings.TrimSpace(q), "")
	q = strings.ReplaceAll(q, "\u2026", "...")
	q = quotePlaceholderRE.ReplaceAllStringFunc(q, func(m string) string {
		if strings.Contains(seen, m) {
			return m
		}
		return "..."
	})
	for _, piece := range strings.Split(q, "...") {
		piece = squash(strings.Trim(piece, " .,;:"))
		if len(piece) >= 12 && !strings.Contains(seen, piece) {
			return false
		}
	}
	return true
}

// flagUnsupportedQuotes tells the person, once a turn, when the reply quotes
// something that is in none of what the agent kept or read: a quote it may
// have reworded or made up. A flag, not a correction: the reply stands, and
// the person sees which passages to check.
func (lr *loopRun) flagUnsupportedQuotes(reply string) {
	if lr.quotesFlagged || lr.cfg.OnDiag == nil {
		return
	}
	bad := lr.unsupportedQuotes(reply)
	if len(bad) == 0 {
		return
	}
	lr.quotesFlagged = true
	shown := bad
	if len(shown) > 3 {
		shown = shown[:3]
	}
	for i, q := range shown {
		shown[i] = "\"" + clipQuote(q, 120) + "\""
	}
	more := ""
	if len(bad) > 3 {
		more = fmt.Sprintf(" and %d more", len(bad)-3)
	}
	Log("[agent_loop] evidence: %d quote(s) in the reply are not in anything the agent kept or read", len(bad))
	lr.cfg.OnDiag("evidence_unsupported", fmt.Sprintf("This reply quotes %d passage(s) that are not in the evidence the agent kept or in anything it read: %s%s. Check them before relying on them; they may be reworded or made up.",
		len(bad), strings.Join(shown, ", "), more))
}

// unreadQuotesShown is the most quotes a send-back lists.
const unreadQuotesShown = 8

// sendBackUnreadQuotes sends the reply back, once a turn, when it quotes lines
// that are in nothing the agent read or kept. The flag alone came after the
// reply: in the 32k trials the person was told 3 to 6 quoted lines might be
// made up (a PID, a file name, a disk figure), when the agent could have read
// them again by their line numbers. Struck, not folded: a made-up line must
// not stand as the answer.
//
// Only with two rounds left, one to read the lines again and one to answer: a
// reply sent back on the second-to-last round was rewritten in the last with
// no tool to read with, and quoted three new lines from memory.
func (lr *loopRun) sendBackUnreadQuotes() loopAction {
	if lr.quotesFlagged || lr.round >= lr.maxRounds-1 || lr.corrections.spentByKind[correctionUnreadQuote] > 0 || !lr.corrections.available(correctionUnreadQuote) {
		return actNone
	}
	bad := lr.unsupportedQuotes(lr.rs.resp.Content)
	if len(bad) == 0 || !lr.guardActs(correctionUnreadQuote) {
		return actNone
	}
	Debug("[agent_loop] unread quotes: %d quoted line(s) are in nothing the agent read (first %q); re-prompting: correction %d/1",
		len(bad), truncForLog(bad[0], 80), lr.corrections.spend(correctionUnreadQuote))
	reason := fmt.Sprintf("It quoted %d line(s) that are in nothing the agent read this turn, such as \"%s\".", len(bad), clipQuote(bad[0], 120))
	lr.emitDiag("unread-quote-corrected", reason+" Sent back to re-read them.")
	lr.strikeRound(reason)
	lr.labelRevision("Revised: quoted lines checked against what was read")
	lr.history[len(lr.history)-1] = Message{Role: "assistant", Content: lr.rs.resp.Content, Reasoning: lr.rs.resp.Reasoning}
	lr.history = append(lr.history, Message{Role: "user", Content: frameworkNoticeTag + unreadQuotesCorrection(bad)})
	return actContinue
}

// unreadQuotesCorrection is what the model is told when its reply quotes lines
// it never read.
func unreadQuotesCorrection(bad []string) string {
	var b strings.Builder
	b.WriteString("Your reply quotes these as exact lines, but they are in nothing you read this turn. Older results were trimmed, so they were likely written from memory, and a number, an id or a name in them may be wrong:\n")
	for i, q := range bad {
		if i == unreadQuotesShown {
			fmt.Fprintf(&b, "(and %d more)\n", len(bad)-unreadQuotesShown)
			break
		}
		fmt.Fprintf(&b, "- %s\n", clipQuote(q, 200))
	}
	b.WriteString("\nRead each one again with your tools (the file and line number, or a search for a distinctive part of it) and quote it exactly as it is, or take it out. Only these lines are in question: keep the rest of the reply, and the other lines it quotes, as they were. Then give the complete reply again. Do not mention this note or an earlier draft, and do not apologize.")
	return b.String()
}

func clipQuote(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
