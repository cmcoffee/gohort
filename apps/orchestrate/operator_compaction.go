// Ongoing-conversation compaction for the Operator (orchestrator-mode agents).
//
// The Operator is one continuous thread, so its history would grow unbounded.
// compactOperatorHistory gives the RUN a bounded view — a running-summary
// message + the recent verbatim tail — while STORAGE keeps the full history
// (the caller saved it before calling this). When the thread grows past the
// threshold it folds the aging turns into the summary (worker LLM) and evicts
// durable facts into the agent's memory. Built on the shared core engine
// (core/conversation_compaction.go); gated to orchestrator agents at the call
// site in handleSend.

package orchestrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/gohort/core/textutil"
)

const operatorCompactStateTable = "operator_compact_state"

func init() {
	RegisterTunable(TunableSpec{
		Key:      "tune_compaction_fold_trigger_pct",
		App:      "/orchestrate",
		Category: "Turns & context",
		Label:    "Compaction fold trigger (% of context depth)",
		Help:     "How far a thread's unsummarized tail may grow, as a percent of its Context Depth.",
		Detail:   "Past this, the rolling summary folds the tail back down to the depth. 150 folds at 1.5x depth, so the prompt floats between depth and 1.5x depth: at depth 100 the prompt stays between 100 and 150.\n\nHigher folds less often, giving a looser prompt and fewer summary LLM calls. Lower keeps the prompt tighter at the cost of more frequent folds. It was effectively 300, or 3x, before this was configurable.",
		Kind:     KindInt,
		Default:  150,
		Min:      110,
		Max:      300,
	})
	RegisterTunable(TunableSpec{
		Key:      "tune_persistent_tail_tokens",
		App:      "/orchestrate",
		Category: "Turns & context",
		Label:    "Persistent-thread tail budget, cold (tokens)",
		Help:     "How much verbatim conversation a persistent thread carries into a turn that starts cold.",
		Detail: "Older messages in it are left to the rolling summary. A turn is cold when the thread's last reply is older than the prompt cache lasts (five minutes, or an hour with the cache set to Always), so the whole history would be paid for again. A warm turn, one following soon after the last, may carry up to 35% of the model's window instead, because resending it is cheap and the detail is still in use.\n\n" +
			"This is the only bound here measured in TOKENS: Context Depth and the fold trigger count MESSAGES, which works until a message stops being a chat turn. " +
			"On a Cortex or channel thread the messages are standing reports, monitor wakes and daily briefs, so a thread sitting exactly at depth 12 can still arrive having eaten most of the window while every message-shaped setting reads as healthy. " +
			"An absolute number rather than a share of the window, because this is what a turn COSTS: a share of a 200k model is a slow turn and a share of a 1M model is a slower one, while 24000 tokens takes the same time to process on either. " +
			"Lower it if talking to a standing thread is slow while a fresh one is fast, that gap IS this. It is also capped at a third of the model's window, so a small local model is never handed a tail it cannot hold. 0 turns the budget off and leaves only the message count.",
		Kind:    KindInt,
		Default: 24000,
		Min:     0,
		Max:     400000,
	})
	RegisterTunable(TunableSpec{
		Key:      "tune_persistent_tail_refill_pct",
		App:      "/orchestrate",
		Category: "Turns & context",
		Label:    "Fold a full thread down to (% of its tail budget)",
		Help:     "When a long thread outgrows its tail budget, how much of the budget it keeps word for word after folding the rest into its summary.",
		Detail: "A thread past its budget folds its oldest messages into the rolling summary. Folding only what overflowed, one or two messages, left it full again by the next turn, so it folded every turn, and each fold changed the start of the conversation the model is sent: the prompt cache then read nothing of it, and the whole history was paid for again on every turn.\n\n" +
			"Folding further leaves room, so the next several turns fit without folding and the start of the conversation stays the same between folds. The cost is detail: right after a fold the model reads this share of the budget word for word, and the rest from the summary. " +
			"100 folds only what overflowed, as before.",
		Kind:    KindInt,
		Default: 60,
		Min:     20,
		Max:     100,
	})
}

// foldTriggerPct is the unsummarized-tail size (as a percent of the agent's
// context depth) at which the rolling summary folds. Replaces the old hardcoded
// 3x (300%) core default so "context depth N" keeps the prompt near N instead of
// drifting to 3N before the first fold.
func foldTriggerPct() int { return TuneInt("tune_compaction_fold_trigger_pct") }

func compactStateKey(agentID, sessID string) string { return agentID + ":" + sessID }

func loadCompactState(db Database, agentID, sessID string) CompactState {
	var st CompactState
	if db != nil {
		db.Get(operatorCompactStateTable, compactStateKey(agentID, sessID), &st)
	}
	return st
}

func saveCompactState(db Database, agentID, sessID string, st CompactState) {
	if db != nil {
		db.Set(operatorCompactStateTable, compactStateKey(agentID, sessID), st)
	}
}

// deleteCompactState drops a session's rolling summary + fold cursor. Without
// this, clearing the chat history leaves the summary behind — and since the
// summary is prepended to every turn, the thread keeps its old "personality"
// even after a wipe (e.g. a flood of one monitor's wakes that crystallized into
// the summary). Called from deleteChatSession so "clear thread" is complete.
// Harmless no-op for non-orchestrator agents (their sessions have no row here).
func deleteCompactState(db Database, agentID, sessID string) {
	if db != nil {
		db.Unset(operatorCompactStateTable, compactStateKey(agentID, sessID))
	}
}

// compactOperatorHistory returns the bounded run-view of the conversation: a
// leading running-summary message (when one exists) + the recent tail. Folds +
// stores facts when the thread has grown past the trigger. Run-only — storage
// keeps the full history.
func (T *OrchestrateApp) compactOperatorHistory(udb Database, owner string, agent AgentRecord, sessID string, msgs []ChatMessage) []ChatMessage {
	if T.LLM == nil || len(msgs) == 0 {
		return msgs
	}
	// Per-agent context depth = the verbatim recent-message tail (0 = the
	// framework default of 12). Applies to any persistent thread the agent
	// runs — its Cortex home thread and each Channel room alike.
	keepRecent := agent.ContextDepth
	// Compaction off: no rolling summary. Keep the recent tail verbatim and
	// forget older messages (still bounded — storage keeps the full thread;
	// this just chooses forget-old over summarize-old).
	if agent.DisableCompaction {
		k := keepRecent
		if k <= 0 {
			k = 12
		}
		if len(msgs) > k {
			tail := msgs[len(msgs)-k:]
			if carried := withCarriedNotes("", msgs, tail); carried != "" {
				return append([]ChatMessage{{Role: "user", Content: carried}}, tail...)
			}
			return tail
		}
		return msgs
	}
	cm := make([]Message, len(msgs))
	for i, m := range msgs {
		cm[i] = Message{Role: m.Role, Content: m.Content}
	}
	st := loadCompactState(udb, agent.ID, sessID)
	// Self-heal corrupted state: SummarizedThrough counts leading messages
	// already folded into the summary, so it must never exceed the stored
	// history length. If it does, the stored thread was truncated BELOW the
	// cursor out from under us (the symptom of an earlier bug that wrote the
	// bounded run-view back to storage). Left as-is, clampThrough would pin
	// the cursor to len(msgs) and the verbatim tail — including the user's
	// just-typed message — would render empty, so the model answers from the
	// stale summary alone. Reset the cursor to 0 (KEEP the summary as recall)
	// so every retained message re-enters the verbatim tail. Mild, one-time
	// overlap between the summary and the shown tail is far cheaper than
	// silently dropping the live turn.
	if st.SummarizedThrough > len(cm) {
		Log("[operator.compact] cursor %d > history %d for %s:%s, resetting fold cursor (corrupted state recovery)",
			st.SummarizedThrough, len(cm), agent.ID, sessID)
		st.SummarizedThrough = 0
		saveCompactState(udb, agent.ID, sessID, st)
	}
	// Trigger = fold when the unsummarized tail reaches foldTriggerPct% of the
	// verbatim depth. Set explicitly so core's withDefaults doesn't fall back to
	// its 3x default (which let a depth-100 thread grow to ~300 before folding —
	// the "why is the prompt 186 when depth is 100" surprise). Compute off the
	// EFFECTIVE depth (12 when ContextDepth is unset) so it scales with either.
	effectiveKeep := keepRecent
	if effectiveKeep <= 0 {
		effectiveKeep = 12
	}
	cfg := CompactionConfig{
		KeepRecent: keepRecent, // 0 → withDefaults applies 12
		Trigger:    effectiveKeep * foldTriggerPct() / 100,
	}
	// Fold OFF the hot path: when the unsummarized tail has outgrown the
	// trigger, the fold pipeline (worker summarize + span archive + fact
	// stores) runs in the BACKGROUND and this turn renders off the pre-fold
	// view — previously it all ran synchronously before the turn's first
	// token, so the fold turn ate seconds of latency. The prompt floats one
	// fold-cycle higher until the fold lands (the next turn picks up the new
	// summary); single-flight per thread, so a busy session schedules at most
	// one.
	through := st.SummarizedThrough
	if through < 0 {
		through = 0
	}
	if through > len(msgs) {
		through = len(msgs)
	}
	tail := collapseMonitorWakes(msgs[through:], 3)
	whole := len(tail)
	// Sized to the window of the tier the turn runs on, and to whether the
	// thread is warm: a turn right after the last keeps more of it verbatim,
	// one starting cold is folded down to the cold budget (capTail).
	warm := threadWarm(msgs, time.Now(), false)
	uncut := tail
	tail = capTail(tail, T.threadWindow(agent), warm, agent.ID, sessID)
	// A tail cut to its token budget drops messages the rolling summary does
	// not cover yet: they are past the fold cursor, and the fold waits for a
	// MESSAGE count a few large messages never reach. Observed: a 90k paste
	// left 1 of 17 messages in view, no fold ran at 17 or 19, and the next
	// turn's "what did we decide?" had nothing to answer from. Fold what was
	// dropped now, pinned to the history as it stands, so the paste itself
	// and the reply being written stay out of it; the next turn has the
	// summary.
	//
	// It folds further than the cut, down to a share of the budget
	// (foldDownTo): folding only what overflowed left the thread full again
	// by the next turn, so it folded every turn, and every fold changed the
	// start of the conversation the model is sent, which the prompt cache
	// then read nothing of. Folded down, the next turns fit without a cut and
	// the start holds until the thread fills again.
	dropped := whole - len(tail)
	switch {
	case dropped > 0:
		budget, _ := tailBudget(T.threadWindow(agent), warm)
		keep := foldDownTo(tail, budget)
		T.maybeFoldOperatorHistory(udb, owner, agent, sessID, CompactionConfig{KeepRecent: keep, Trigger: keep}, len(cm))
	case len(cm)-through > cfg.Trigger && !(warm && len(cm)-through <= warmFoldLimit*effectiveKeep):
		// A warm thread whose tail still fits its budget is not folded by
		// count: the turns in it are the ones being worked on, and folding
		// them now trades their detail for nothing. Past warmFoldLimit times
		// the depth, or once it is cold, it folds as before.
		T.maybeFoldOperatorHistory(udb, owner, agent, sessID, cfg, 0)
	}

	block, _ := CompactedView(cm, st, cfg)
	if dropped > 0 {
		block += outOfViewNote(uncut[:dropped])
	}
	block = withCarriedNotes(block, msgs, tail)
	out := make([]ChatMessage, 0, len(tail)+1)
	if strings.TrimSpace(block) != "" {
		out = append(out, ChatMessage{Role: "user", Content: block})
	}
	out = append(out, tail...)
	return out
}

// warmFoldLimit is how many times its depth a warm thread's unfolded tail may
// reach before it folds by count anyway, so the rolling summary and the facts
// it keeps still come round on a long busy session.
const warmFoldLimit = 4

// conversationCacheLifetime is how long a conversation's cached prompt lasts
// after its last call, as the deployment's prompt cache setting asks for it
// (core's tune_prompt_cache: Always, 2, keeps it an hour; Auto, 1, keeps it an
// hour on a person's turn and five minutes otherwise; Off five minutes).
// person is a turn its person sent (AgentLoopConfig.PersonTurn). Inside it,
// sending a long history again costs a tenth of its price; past it, the next
// call pays for all of it. A local server's prefix cache holds for about as
// long on a busy GPU.
func conversationCacheLifetime(person bool) time.Duration {
	switch TuneInt("tune_prompt_cache") {
	case 2:
		return time.Hour
	case 1:
		if person {
			return time.Hour
		}
	}
	return 5 * time.Minute
}

// threadWarm reports whether a thread's last reply is recent enough that its
// prompt is still cached (conversationCacheLifetime): the newest assistant
// message, the turn's own message aside. A message with no time is cold.
func threadWarm(msgs []ChatMessage, now time.Time, person bool) bool {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "assistant" {
			continue
		}
		at := msgs[i].Created
		return !at.IsZero() && now.Sub(at) <= conversationCacheLifetime(person)
	}
	return false
}

// coldPastItsBudget reports whether a conversation starts this turn cold
// (threadWarm) with more history than the cold budget allows (tailBudget), so
// sending it whole would pay for all of it again. A person's turn is warm for
// as long as its conversation is cached: an hour under Auto, so a reply after
// a pause is not folded down, which would change the start of the
// conversation the hour kept.
func coldPastItsBudget(msgs []ChatMessage, contextSize int, now time.Time, person bool) bool {
	if threadWarm(msgs, now, person) {
		return false
	}
	budget, _ := tailBudget(contextSize, false)
	if budget <= 0 {
		return false
	}
	total := 0
	for i := range msgs {
		if total += chatMessageTokens(msgs[i]); total > budget {
			return true
		}
	}
	return false
}

// threadWindow is the window of the tier an agent's turns run on: the lead's
// for an agent the lead runs (Lead only, Lead orchestrates) where the lead may
// be used, the worker's otherwise, either one when the other reports none.
func (T *OrchestrateApp) threadWindow(agent AgentRecord) int {
	if agent.LeadModel && !T.LeadDenied() {
		if w := T.LeadContextSize(); w > 0 {
			return w
		}
	}
	if w := T.WorkerContextSize(); w > 0 {
		return w
	}
	return T.LeadContextSize()
}

// tailWindowShareCapPct is the most of the model's window the verbatim tail may
// take however the budget is set. Not a knob: it exists so a deployment that
// raised the budget for a 200k model does not silently hand the same tail to a
// 32k local one and lose the system prompt.
const tailWindowShareCapPct = 35

// capTailTokens bounds the verbatim tail by TOKENS, which is the unit the
// context window is actually measured in.
//
// Everything else here counts MESSAGES: ContextDepth is a message count, and the
// fold trigger is a percent of it. That works while a message is a chat turn.
// On a persistent thread it is not — the Cortex home thread and channel rooms
// are where standing-agent reports, monitor wakes and daily briefs land, and one
// of those is worth a hundred ordinary turns. So a thread sitting exactly at its
// configured depth of 12, with the fold cursor advancing correctly and nothing
// broken anywhere, still arrived at the model having eaten most of the window —
// while every message-shaped diagnostic said it was fine.
//
// AN ABSOLUTE BUDGET, not a share of the window. The first version of this took
// a percent, which reads as the safe way to write it and is the wrong unit for
// what anyone is actually trying to fix. What a turn costs in TIME tracks the
// tokens processed, not the fraction of some window they occupy: 35% of a 200k
// model is 70k tokens, of a 1M model 350k, and on a big-window deployment the
// budget was never reached at all — the thread stayed enormous and the setting
// looked applied. A number of tokens means the same thing everywhere.
//
// The share survives only as a CEILING (tailWindowShareCapPct), for the small
// window the absolute number would not fit.
//
// Trimming is from the FRONT: the newest messages are the ones the turn is
// about, and the older ones are what the rolling summary exists to carry. The
// last message is always kept whatever it costs — it is the user's just-typed
// turn, and a bound that can drop it produces a model answering from a summary
// about a question it was never shown.
//
// Run-only, like everything else this function returns. The fold cursor indexes
// the FULL stored history and is not moved by this, so a message trimmed here is
// still folded and archived normally later and stays reachable through
// recall_history.
//
// AND IT MEASURES THE WHOLE MESSAGE. The first two versions of this weighed
// Content alone, which on a standing thread is the smallest part of a message:
// what a monitor wake or a standing report COSTS is the tool results hanging
// off it. A live cortex read as "4,635 tokens over 22 messages" and went to the
// model at 151k, so the budget never bound and the setting looked applied for a
// second time. See chatMessageTokens.
func capTailTokens(tail []ChatMessage, contextSize int, agentID, sessID string) []ChatMessage {
	return capTail(tail, contextSize, false, agentID, sessID)
}

// foldDownTo is how many of a cut tail's newest messages a fold keeps word
// for word: those that fit in tune_persistent_tail_refill_pct of the budget,
// and at least the newest, which is the turn. Never more than the tail.
func foldDownTo(tail []ChatMessage, budget int) int {
	room := budget * TuneInt("tune_persistent_tail_refill_pct") / 100
	kept, total := 0, 0
	for i := len(tail) - 1; i >= 0; i-- {
		n := chatMessageTokens(tail[i])
		if kept > 0 && total+n > room {
			break
		}
		total += n
		kept++
	}
	return kept
}

// tailBudget is how much verbatim tail a turn carries: the configured cold
// budget, or on a warm thread up to the window's share, which is more on any
// window large enough to hold it; never past the share, so a small window
// keeps room for the system prompt. why names which bound it is. 0 is off.
func tailBudget(contextSize int, warm bool) (budget int, why string) {
	budget = TuneInt("tune_persistent_tail_tokens")
	if budget <= 0 {
		return 0, "off"
	}
	why = "cold budget"
	share := contextSize * tailWindowShareCapPct / 100
	switch {
	case contextSize <= 0:
	case warm && share > budget:
		budget, why = share, "warm share"
	case share < budget:
		// The window is too small for the configured budget. Better a shorter
		// tail than a turn whose system prompt gets dropped to fit it.
		budget, why = share, "window cap"
	}
	return budget, why
}

// capTail is capTailTokens for a warm or a cold thread (tailBudget).
func capTail(tail []ChatMessage, contextSize int, warm bool, agentID, sessID string) []ChatMessage {
	budget, why := tailBudget(contextSize, warm)
	if budget <= 0 || len(tail) <= 1 {
		return tail // operator turned the budget off, or there is nothing to trim to
	}
	tail = withoutAttachmentPreviews(tail, budget)
	kept, total := 0, 0
	for i := len(tail) - 1; i >= 0; i-- {
		n := chatMessageTokens(tail[i])
		// The newest message is kept unconditionally: it is the turn.
		if kept > 0 && total+n > budget {
			break
		}
		total += n
		kept++
	}
	if kept >= len(tail) {
		return tail
	}
	Log("[operator.compact] %s:%s tail trimmed to %d of %d messages (~%d tokens, %s %d), a persistent thread's messages are reports, not turns",
		agentID, sessID, kept, len(tail), total, why, budget)
	return tail[len(tail)-kept:]
}

// withoutAttachmentPreviews is tail with the attached files' text cut from
// its older messages, oldest first, while it is past budget: each file is
// whole in the workspace, so this loses nothing, and it goes before a whole
// message is dropped. The message keeps the person's words and where each
// file is. Observed: a first message carrying a question and three files'
// previews was dropped whole on the second turn. The newest message is the
// turn and is left as it is; the stored thread is never changed (a copy).
func withoutAttachmentPreviews(tail []ChatMessage, budget int) []ChatMessage {
	total := 0
	for i := range tail {
		total += chatMessageTokens(tail[i])
	}
	if total <= budget {
		return tail
	}
	out := append([]ChatMessage(nil), tail...)
	for i := 0; i < len(out)-1 && total > budget; i++ {
		if out[i].Role != "user" {
			continue
		}
		cut, ok := media.ShrinkAttachmentPreviews(out[i].Content)
		if !ok {
			continue
		}
		total -= EstimateTokens(out[i].Content) - EstimateTokens(cut)
		out[i].Content = cut
	}
	return out
}

// outOfViewNote says that dropped, the oldest messages of the tail, are out
// of view this turn, and what of them the turn should not lose before their
// summary arrives (written in the background, it can take a turn or two):
// what was said to the agent in them, cut short, and every file attached in
// them with where it is whole. Observed: two turns ran with neither the
// dropped message nor its summary, and the agent said a file attached in it
// had never been sent.
func outOfViewNote(dropped []ChatMessage) string {
	var said []string
	var files []string
	seen := map[string]bool{}
	for _, m := range dropped {
		if m.Role != "user" {
			continue
		}
		words := m.Content
		if _, refs, w, ok := media.ParseAttachments(m.Content); ok {
			words = w
			for _, r := range refs {
				if !seen[r.Path] {
					seen[r.Path] = true
					files = append(files, fmt.Sprintf("%s at %q", r.Name, r.Path))
				}
			}
		}
		if w := strings.TrimSpace(words); w != "" {
			said = append(said, strconv.Quote(clipRunes(w, outOfViewQuote)))
		}
	}
	if len(said) > outOfViewSaid {
		said = said[len(said)-outOfViewSaid:]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n\n[%d earlier messages of this conversation are out of view this turn: they did not fit the window beside the newest. A summary of them is being written and comes with a later turn.", len(dropped))
	if len(said) > 0 {
		b.WriteString(" Said to you in them, cut short: " + strings.Join(said, "; ") + ".")
	}
	if len(files) > 0 {
		b.WriteString(" Files attached in them, each whole in the workspace, to read there: " + strings.Join(files, "; ") + ".")
	}
	b.WriteString("]\n")
	return b.String()
}

// outOfViewQuote and outOfViewSaid bound outOfViewNote: how much of each
// message it quotes, and how many of the newest it quotes.
const (
	outOfViewQuote = 300
	outOfViewSaid  = 4
)

// clipRunes is s cut to at most n bytes on a rune boundary, marked "..." when
// cut.
func clipRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

// chatMessageTokens estimates one stored message the way the model will see it:
// what was said, plus every tool result persisted on it.
//
// The results are the weight. A standing report's own text is a paragraph; the
// tool calls behind it carry the pages, and they are replayed into the prompt.
// Counting only Content is how a thread measures small and arrives enormous.
func chatMessageTokens(m ChatMessage) int {
	n := EstimateTokens(m.Content)
	for _, tc := range m.ToolCalls {
		n += EstimateTokens(tc.Result) + EstimateTokens(tc.Err)
		for _, v := range tc.Args {
			if s, ok := v.(string); ok {
				n += EstimateTokens(s)
			}
		}
	}
	return n
}

// operatorFoldInFlight single-flights the background fold per (agent, session).
// trimStoredHistory also consults it: a fold computes its cursor against the
// thread it reloaded, so a concurrent trim rebasing indices under it would
// leave the saved cursor too high — and messages the cursor claims are folded
// (but aren't) eventually get trimmed away UN-archived. Trim defers instead
// (it batches anyway; next turn retries).
var (
	operatorFoldMu       sync.Mutex
	operatorFoldInFlight = map[string]bool{}
)

func operatorFoldKey(agentID, sessID string) string { return agentID + ":" + sessID }

func operatorFoldBusy(agentID, sessID string) bool {
	operatorFoldMu.Lock()
	defer operatorFoldMu.Unlock()
	return operatorFoldInFlight[operatorFoldKey(agentID, sessID)]
}

// maybeFoldOperatorHistory launches the background fold for one thread,
// single-flight. Mirrors maybeSweepFacts / maybeExtractGraph: best-effort,
// never blocks the caller, panics contained.
// operatorFoldSlot admits one background fold at a time, deployment-wide.
// Buffered-1 rather than a mutex so the wait is visible as what it is: a
// queue for a shared resource, not a critical section.
var operatorFoldSlot = make(chan struct{}, 1)

// maybeFoldOperatorHistory runs a fold for the thread in the background.
// upTo, when above 0, pins the fold to the first upTo stored messages: a fold
// of what a trimmed tail dropped must not reach messages stored after it was
// set off (the turn's own reply), which KeepRecent alone would count from.
func (T *OrchestrateApp) maybeFoldOperatorHistory(udb Database, owner string, agent AgentRecord, sessID string, cfg CompactionConfig, upTo int) {
	key := operatorFoldKey(agent.ID, sessID)
	operatorFoldMu.Lock()
	if operatorFoldInFlight[key] {
		operatorFoldMu.Unlock()
		return
	}
	operatorFoldInFlight[key] = true
	operatorFoldMu.Unlock()
	go func() {
		defer func() {
			operatorFoldMu.Lock()
			delete(operatorFoldInFlight, key)
			operatorFoldMu.Unlock()
			if r := recover(); r != nil {
				Log("[operator.compact] background fold panic for %s: %v", key, r)
			}
		}()
		// ONE fold at a time across the deployment.
		//
		// The in-flight guard above is keyed per (agent, session), which was
		// sufficient while only persistent channel threads folded — there are
		// few of them and they rarely cross the trigger together. Widening the
		// trigger to any overgrown session made a stampede possible: several
		// threads crossing at once, each running a series of LLM calls AND
		// ingesting its folded span into the vector store.
		//
		// The store is bolt, so writes are serialized deployment-wide and a
		// bulk ingest is a long one. Concurrent folds therefore do not just
		// compete with each other; they queue every OTHER write behind them,
		// which is felt as a page that is usually quick and occasionally takes
		// seconds. A fold is background maintenance with no deadline, so
		// waiting its turn costs nothing anyone can perceive, while running
		// several at once costs everyone.
		operatorFoldSlot <- struct{}{}
		defer func() { <-operatorFoldSlot }()

		T.foldOperatorHistory(udb, owner, agent, sessID, cfg, upTo)
	}()
}

// foldOperatorHistory runs one fold cycle for a thread: reload the stored
// messages FRESH (the turn that scheduled this is still appending — appended
// tail messages sit beyond the fold window and are harmless; leading indices
// can't move because trim defers while this runs), summarize the aging span,
// archive it, persist the new cursor, and store the surfaced facts.
func (T *OrchestrateApp) foldOperatorHistory(udb Database, owner string, agent AgentRecord, sessID string, cfg CompactionConfig, upTo int) {
	sess, ok := loadChatSession(udb, agent.ID, sessID)
	if !ok || len(sess.Messages) == 0 {
		return
	}
	if upTo > 0 && upTo < len(sess.Messages) {
		sess.Messages = sess.Messages[:upTo]
	}
	cm := make([]Message, len(sess.Messages))
	for i, m := range sess.Messages {
		cm[i] = Message{Role: m.Role, Content: m.Content}
	}
	st := loadCompactState(udb, agent.ID, sessID)
	if st.SummarizedThrough > len(cm) {
		st.SummarizedThrough = 0 // same corrupted-state recovery as the view path
	}
	// Archive each folded span into a searchable history index so aged
	// content stays recoverable via recall_history / expand_history,
	// instead of surviving only as the lossy running summary. A failed
	// archive aborts the fold (error return) so the cursor never advances
	// past content that isn't actually in the index — trimStoredHistory
	// would otherwise hard-drop it later on the strength of that cursor.
	// Spans are keyed by the fold counter, not firstIndex: indices rebase
	// when the stored thread is trimmed, and a recurring index would
	// overwrite an older span on re-ingest.
	cfg.OnFold = func(folded []Message, firstIndex int) error {
		if err := T.archiveOperatorSpan(udb, agent.ID, sessID, st.FoldSeq, folded, firstIndex); err != nil {
			return err
		}
		// Batch entity extraction: the fold is the completeness backstop for graph
		// population — every turn's stated relationships get extracted here when they
		// age out, catching anything the per-turn pass skipped under its cooldown.
		// Async + gated; idempotent with the per-turn writes. Not for an agent whose
		// inferred memory is off or a session that keeps nothing (graphExtractAllowed).
		if graphExtractAllowed(agent, sess.Incognito) {
			if kept := notFresh(sess.Messages, folded, firstIndex); len(kept) > 0 {
				extractGraphFromFold(udb, factsNamespace(agent.ID), kept, T.WorkerChat)
			}
		}
		return nil
	}
	fold := func(ctx context.Context, aging []Message, prior string) (string, []string, error) {
		return T.operatorFold(ctx, aging, prior)
	}
	// Shown while it runs, on the live ribbon and the Monitor, with a Stop: a
	// fold makes model calls of its own, and with no row they were activity
	// nothing on the page could account for. Stopped, it fails like any fold
	// that did not finish: the cursor holds and the next one picks it up.
	//
	// Not under the conversation's session: a run registered there replaces
	// the run already in it, so a fold a turn set off cancelled that turn, and
	// a channel answered "Sorry: I ran into a problem". The session slot is
	// the turn's; the fold is beside it.
	ctx, run := T.runsRegistry().CreateCancellable(context.Background(), owner, agent.ID, "")
	run.Describe("compaction", runAgentLabel(agent), "Compacting the thread")
	run.SetDetail(fmt.Sprintf("summarizing %d messages", len(cm)-st.SummarizedThrough))
	newSt, facts, changed, err := CompactConversation(ctx, cm, st, cfg, fold)
	run.Complete(runOutcomeStatus(err, true))
	if err != nil {
		Log("[operator.compact] fold failed for %s:%s (cursor held, will retry): %v", agent.ID, sessID, err)
		return
	}
	if !changed {
		return
	}
	saveCompactState(udb, agent.ID, sessID, newSt)
	// The one moment the thread's shape changes under the owner: say so in the
	// trail they can open, with the numbers. Until this, a fold was a server
	// log line, and "why doesn't it remember what I said an hour ago" had no
	// answer anywhere a person looks.
	appendSessionDiag(udb, agent.ID, sessID, "history-folded", foldDiagDetail(st, newSt, len(cm)))
	// The fold's facts are saved as findings, not pinned notes. Drawn from a
	// slice of the thread without the reasons behind them, as pinned notes
	// they sat in every later prompt reading as things the agent had settled,
	// and some made no sense out of their conversation. As findings recall
	// finds them when they bear on a question, and they stay out of every
	// turn. They are the model's inference, so inferred memory off keeps them
	// out. The fold's facts are drawn from the whole span, so one Fresh
	// message in it keeps them all out: there is no telling which came from
	// it.
	if !agent.DisableInferred && !spanHasFresh(sess.Messages, st.SummarizedThrough, newSt.SummarizedThrough) {
		// Drawn from a span that held outside content, a fact may restate it
		// (docs/design/memory-from-outside-content.md).
		exposed := spanHasOutside(sess.Messages, st.SummarizedThrough, newSt.SummarizedThrough)
		for _, f := range facts {
			if f = strings.TrimSpace(f); f != "" && !foldFindingSaved(owner, agent.ID, f) {
				// The compaction's work, paid for as it was; the run has
				// ended by now, so not stopped with it.
				id := ingestFoldFinding(context.WithoutCancel(ctx), T.DB, owner, agent.ID, f)
				if exposed && id != "" {
					markFindingExposed(id)
				}
				Log("[memory] agent=%s saved a finding from a fold (exposed=%v)", agent.ID, exposed)
			}
		}
	}
}

// markFoldPoint puts the fold marker on the first visible message the agent
// still sees word for word, in the slice a page is served (tail is the stored
// thread from index off). A fold changed what the agent reads and said so only
// in the trail, so a thread looked whole while the agent worked from a summary
// of most of it. Nothing is marked when the fold point is not in what was
// served: drawn at the top instead, it would claim the messages between there
// and the fold were summarized too.
func markFoldPoint(st CompactState, tail []ChatMessage, off int) {
	through := st.SummarizedThrough
	if through <= off || through >= off+len(tail) {
		return
	}
	for i := through - off; i < len(tail); i++ {
		if !tail[i].Hidden {
			tail[i].FoldBefore = &foldMark{Summarized: through}
			return
		}
	}
}

// Stored-thread caps. compactOperatorHistory bounds the RUN view; these bound
// what's PERSISTED, so a long-lived Cortex / channel thread doesn't grow without
// limit (it's loaded whole every turn and re-read by the cortex poll). Older
// folded content stays recoverable via the recall index it was archived to.
const (
	storedHistoryCap        = 150 // verbatim messages kept in the stored thread
	storedHistoryCapNoEmbed = 500 // bigger when embeddings are off — recall is then substring-only, so retain more verbatim
	storedHistorySlack      = 32  // only trim once over cap+slack, so it batches instead of dropping one per turn
)

// trimStoredHistory bounds the STORED thread (distinct from compactOperatorHistory's
// run-view). With compaction ON it drops only leading messages already folded into
// the summary AND archived to recall (capped at the fold cursor), decrementing the
// cursor in lockstep so it keeps indexing the now-shorter array — the consistency
// the run-view depends on (and the exact desync the earlier bug was). With
// compaction OFF (forget-old) there's no summary/archive, so it keeps the last
// `keep` verbatim and the rest is genuinely forgotten — consistent with that
// agent's choice. No-op below the cap. Returns the slice to persist.
func (T *OrchestrateApp) trimStoredHistory(udb Database, agent AgentRecord, sessID string, msgs []ChatMessage) []ChatMessage {
	keep := storedHistoryCap
	if !GetEmbeddingConfig().Enabled {
		keep = storedHistoryCapNoEmbed
	}
	if len(msgs) <= keep+storedHistorySlack {
		return msgs
	}
	if agent.DisableCompaction {
		Log("[operator.compact] %s:%s storage capped to %d (compaction off; older forgotten)", agent.ID, sessID, keep)
		appendSessionDiag(udb, agent.ID, sessID, "history-forgotten",
			fmt.Sprintf("this thread reached %d stored messages with compaction OFF, so the oldest %d were dropped for good: no summary, no archive. Turn compaction on for this agent to keep older turns as a rolling summary instead.", len(msgs), len(msgs)-keep))
		return msgs[len(msgs)-keep:]
	}
	if operatorFoldBusy(agent.ID, sessID) {
		// A background fold is computing its cursor against the thread as it
		// reloaded it — rebasing indices under it would desync the cursor and
		// eventually trim UN-archived messages. Trim batches anyway; defer to
		// a later turn.
		return msgs
	}
	st := loadCompactState(udb, agent.ID, sessID)
	if st.SummarizedThrough <= 0 {
		return msgs // nothing folded yet → nothing safe to drop
	}
	drop := len(msgs) - keep
	if drop > st.SummarizedThrough {
		drop = st.SummarizedThrough // never drop a message that isn't in the summary + archive
	}
	if drop <= 0 {
		return msgs
	}
	// The notes made in what is dropped stay in the thread, as one hidden
	// message at its front, inside the folded span: the view carries them
	// from there (withCarriedNotes). Dropping them with the messages would end
	// them before the conversation does.
	kept := msgs[drop:]
	if notes := conversationNotes(msgs[:drop]); len(notes) > 0 {
		kept = append([]ChatMessage{notesCarrier(notes)}, kept...)
		drop--
	}
	st.SummarizedThrough -= drop
	saveCompactState(udb, agent.ID, sessID, st)
	Log("[operator.compact] %s:%s storage trimmed %d folded leading msgs (kept %d + summary; older in recall)", agent.ID, sessID, drop, len(msgs)-drop)
	appendSessionDiag(udb, agent.ID, sessID, "history-trimmed",
		fmt.Sprintf("%d of the oldest stored messages were removed from this thread; all of them were already folded into the rolling summary and archived, so they remain reachable through recall (%d messages kept verbatim).", drop, len(msgs)-drop))
	return kept
}

// The agent's notes (noteToolDef) across turns. noteTool and notesHeader are
// core's noteToolName and notesCarriedHeader (core/agent_loop_context.go),
// which a test holds them to: a block carried by either is read back by both.
const (
	noteTool        = "note"
	notesHeader     = "[Your notes from earlier in this conversation, kept word for word:]"
	noteMaxChars    = 1000
	notesPerTurnMax = 40
	notesCarriedMax = 40
)

// noteAskChars is the length the agent is told. Told 600 it wrote about 685,
// so the limit it hears sits under the one that refuses (noteMaxChars), and a
// note that runs over what it was asked is still kept.
const noteAskChars = 800

// conversationNotes is the text of every note in msgs, oldest first: each note call
// the model made, and each line of a block carried across earlier.
func conversationNotes(msgs []ChatMessage) []string {
	var out []string
	for _, m := range msgs {
		if at := strings.Index(m.Content, notesHeader); at >= 0 {
			for _, line := range strings.Split(m.Content[at+len(notesHeader):], "\n")[1:] {
				// A line indented under an entry continues it: evidence is
				// several lines.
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
		}
		for _, tc := range m.ToolCalls {
			if tc.Framework || tc.Err != "" {
				continue
			}
			switch tc.Name {
			case noteTool:
				if text, ok := tc.Args["text"].(string); ok && strings.TrimSpace(text) != "" {
					out = append(out, strings.TrimSpace(text))
				}
			case evidenceTool:
				// The lines are the call's result as the tool returned them.
				if text := strings.TrimSpace(tc.Result); strings.HasPrefix(text, evidenceEntryPrefix) {
					out = append(out, text)
				}
			}
		}
	}
	return out
}

// withCarriedNotes is block with the notes made in the messages the run view
// no longer shows, the newest notesCarriedMax of them, word for word. tail is
// the part of all the view keeps, its end: the notes in it are in view as the
// calls they were.
func withCarriedNotes(block string, all, tail []ChatMessage) string {
	notes := conversationNotes(all)
	notes = notes[:len(notes)-min(len(notes), len(conversationNotes(tail)))]
	if len(notes) == 0 {
		return block
	}
	if len(notes) > notesCarriedMax {
		notes = notes[len(notes)-notesCarriedMax:]
	}
	var b strings.Builder
	b.WriteString(notesHeader)
	for _, n := range notes {
		b.WriteString("\n- ")
		b.WriteString(strings.ReplaceAll(n, "\n", "\n  "))
	}
	if strings.TrimSpace(block) == "" {
		return b.String()
	}
	return strings.TrimRight(block, "\n") + "\n\n" + b.String() + "\n"
}

// notesCarrier holds notes from stored messages being dropped, as a note call
// each on one hidden message, so they stay in the thread for the view to carry.
func notesCarrier(notes []string) ChatMessage {
	if len(notes) > notesCarriedMax {
		notes = notes[len(notes)-notesCarriedMax:]
	}
	calls := make([]PersistedToolCall, 0, len(notes))
	for _, n := range notes {
		calls = append(calls, PersistedToolCall{Name: noteTool, Args: map[string]any{"text": n}, Result: "Noted."})
	}
	return ChatMessage{Role: "assistant", Hidden: true, ToolCalls: calls}
}

// appendToThread appends cards a scheduled thing (or a background job coming
// back) produced to agentID's thread and bounds its storage the way a turn's
// save does (trimStoredHistory). Fires append without taking a turn there, and the cortex
// takes no web turns, so a cortex fed by recurring tasks and standing reports
// folded its old messages into the summary and archive and still kept every
// one of them in storage, loaded whole on every fire.
func (T *OrchestrateApp) appendToThread(udb Database, agentID, sid string, fallback ChatSession, msgs ...ChatMessage) error {
	agent, ok := loadAgent(udb, agentID)
	var bound func([]ChatMessage) []ChatMessage
	if ok {
		bound = func(m []ChatMessage) []ChatMessage { return T.trimStoredHistory(udb, agent, sid, m) }
	}
	return appendStoredBounded(udb, agentID, sid, fallback, bound, msgs...)
}

// monitorWakePrefix marks a turn injected by an event-monitor wake (see the
// waker in operator_wake.go). A frequently-firing monitor would otherwise
// flood the verbatim tail with near-identical wake turns, which trains the
// worker model to mimic the wake pattern — reflexive list_runs + a canned
// greeting — instead of engaging the user on their next real message. That is
// exactly the "channel crystallized" failure. We collapse long runs.
//
// The wake is WRITTEN with this constant too (monitorWakeMessage), so the two
// cannot drift apart again: a wording sweep once changed the writer to
// "[EVENT, monitor" and this to "[EVENT: monitor", and nothing collapsed from
// then on. The older spellings stay readable, for wakes already stored.
const monitorWakePrefix = "[EVENT, monitor"

var monitorWakeLegacyPrefixes = []string{"[EVENT: monitor", "[EVENT \u2014 monitor"}

// isMonitorWakeText reports whether a user turn's text is a monitor wake.
func isMonitorWakeText(s string) bool {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, monitorWakePrefix) {
		return true
	}
	for _, p := range monitorWakeLegacyPrefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// collapseMonitorWakes replaces a maximal CONTIGUOUS run of monitor-wake turns
// (each a wake user-message plus its assistant reply) with a single marker,
// keeping only the most recent keepRecent wakes verbatim. Non-wake turns and
// short runs pass through untouched; order is preserved. Only contiguous runs
// collapse, so a wake the user actually replied to between is never folded.
func collapseMonitorWakes(msgs []ChatMessage, keepRecent int) []ChatMessage {
	if keepRecent < 0 {
		keepRecent = 0
	}
	isWakeUser := func(m ChatMessage) bool {
		return m.Role == "user" && isMonitorWakeText(m.Content)
	}
	out := make([]ChatMessage, 0, len(msgs))
	i := 0
	for i < len(msgs) {
		if !isWakeUser(msgs[i]) {
			out = append(out, msgs[i])
			i++
			continue
		}
		// Gather a maximal contiguous run of wake units (wake user + its reply).
		var units [][]ChatMessage
		for i < len(msgs) && isWakeUser(msgs[i]) {
			end := i + 1
			if end < len(msgs) && msgs[end].Role == "assistant" {
				end++
			}
			units = append(units, msgs[i:end])
			i = end
		}
		if len(units) <= keepRecent {
			for _, u := range units {
				out = append(out, u...)
			}
			continue
		}
		omitted := len(units) - keepRecent
		out = append(out, ChatMessage{Role: "user",
			Content: fmt.Sprintf("[%d earlier monitor wakes omitted: already handled, nothing pending]", omitted)})
		for _, u := range units[len(units)-keepRecent:] {
			out = append(out, u...)
		}
	}
	return out
}

// operatorFold is the worker-LLM summarizer: extend the running summary with
// the aging span and surface a few durable facts.
// operatorFold extends a thread's running summary with its aging exchanges.
//
// CHUNKED, and that is the whole point of this function's shape. It used to
// build one prompt holding the entire aging span and make a single call — fine
// while a thread was folded regularly, and fatal once one had not been: a
// backlog larger than the window failed the call, CompactConversation returned
// unchanged, the cursor never advanced, and the fold failed identically on
// every subsequent turn. The thread then paid the agent loop's emergency
// recovery FOREVER, because the cleanup that would have ended it was itself
// too big to run. Observed as a cortex thread where saying "hello" cost a full
// recovery cycle every time.
//
// Folding incrementally also produces a better summary than a map-reduce
// would: each chunk extends the accumulated summary rather than being
// summarized in isolation, so the result is one narrative instead of a
// stitched pile of partial ones.
func (T *OrchestrateApp) operatorFold(ctx context.Context, aging []Message, prior string) (string, []string, error) {
	summary := prior
	var facts []string
	chunks := chunkMessages(aging, operatorFoldChunkTokens)
	if len(chunks) > 1 {
		Log("[operator.compact] folding a backlog of %d message(s) in %d pass(es)", len(aging), len(chunks))
	}
	for _, chunk := range chunks {
		s, f, err := T.operatorFoldOnce(ctx, chunk, summary)
		if err != nil {
			// Keep what has been folded so far rather than losing the whole
			// pass: a partial extension is real progress, and the caller's
			// cursor only advances when a summary comes back.
			if strings.TrimSpace(summary) != strings.TrimSpace(prior) {
				Log("[operator.compact] fold stopped early (%v): keeping the %d chunk(s) already folded", err, len(facts))
				return summary, facts, nil
			}
			return "", nil, err
		}
		if strings.TrimSpace(s) != "" {
			summary = s
		}
		facts = append(facts, f...)
	}
	return summary, facts, nil
}

// chunkMessages splits a span into groups no larger than budget tokens each.
// A message larger than the budget forms its own chunk — the agent loop's own
// cap has already cut anything genuinely impossible.
//
// UNCAPPED in count, deliberately. Stopping early would be safe only if the
// caller advanced its cursor by exactly what was folded, and it does not:
// CompactConversation advances SummarizedThrough to the end of the whole span
// on any success. A capped fold would therefore mark content summarized that
// was never read — the span stays recoverable through the archive, but the
// summary silently omits it, which is worse than the slow pass this avoids.
//
// The cost lands in the right place: this runs in a background goroutine,
// once, and leaves the thread bounded afterwards. A long first pass that ends
// the problem beats a short one that returns every turn.
func chunkMessages(msgs []Message, budgetTokens int) [][]Message {
	var out [][]Message
	var cur []Message
	curTokens := 0
	for i := range msgs {
		n := EstimateTokens(msgs[i].Content)
		if curTokens+n > budgetTokens && len(cur) > 0 {
			out = append(out, cur)
			cur, curTokens = nil, 0
		}
		cur = append(cur, msgs[i])
		curTokens += n
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// operatorFoldChunkTokens is the input budget for one fold request. Small
// requests place themselves on a busy inference server where large ones wait
// or evict.
const operatorFoldChunkTokens = 12000

// operatorFoldOnce extends the summary with ONE span.
func (T *OrchestrateApp) operatorFoldOnce(ctx context.Context, aging []Message, prior string) (string, []string, error) {
	var sb strings.Builder
	if p := strings.TrimSpace(prior); p != "" {
		sb.WriteString("EXISTING SUMMARY:\n")
		sb.WriteString(p)
		sb.WriteString("\n\n---\n\n")
	}
	sb.WriteString("NEW EXCHANGES TO FOLD IN (oldest first):\n\n")
	for _, m := range aging {
		t := strings.TrimSpace(m.Content)
		if t == "" {
			continue
		}
		role := m.Role
		if role == "" {
			role = "user"
		}
		fmt.Fprintf(&sb, "[%s] %s\n", role, t)
	}

	sys := "You maintain a running summary of an ongoing operator conversation. EXTEND the existing summary with the new exchanges (do not restart). Preserve: decisions, standing jobs created or changed, facts about the user's systems, and open threads. Drop chitchat and exact wording. Keep the summary under ~500 tokens.\n\nGROUNDING (critical): summarize ONLY what is explicitly present in the exchanges above. Never add a specific (a name, place, topic, title, number, or date) that does not appear verbatim in them, and never infer one from surrounding context. If an exchange only notes that media was attached (for example a '[N image(s) attached]' line, or one that says 'Depicts: ...'), carry across ONLY what that line literally says and do NOT guess or name the image's subject yourself. A shorter summary that omits an uncertain detail is correct; an invented detail that later reads back as established fact is the failure to avoid. This matters because the summary you write is injected into every later turn as trusted context, so a guess here becomes a hallucination the agent repeats.\n\nThen add a final line beginning with 'FACTS:' listing 0-5 short durable facts worth remembering verbatim, separated by semicolons (or 'FACTS: none'). The same grounding rule applies to FACTS: never record a detail you cannot point to verbatim in the exchanges."
	// Named, so a fold is not an unnamed call in the request log, or on the
	// peer whose model it borrows.
	resp, err := T.LLM.Chat(ctx, []Message{{Role: "user", Content: sb.String()}}, WithSystemPrompt(sys), WithMaxTokens(700), WithCaller("history.fold"))
	if err != nil || resp == nil {
		return "", nil, err
	}
	summary, facts := splitSummaryAndFacts(resp.Content)
	return summary, facts, nil
}

// operatorLCMSource is the vector-store source tag for one operator thread's
// archived history spans — stable per (agent, session) so recall can filter to
// exactly this thread's continuity archive.
func operatorLCMSource(agentID, sessID string) string {
	return "lcm:" + agentID + ":" + sessID
}

// archiveOperatorSpan ingests a folded conversation span into the searchable
// history index (the LCM-style "continuity archive"), so content that has left
// both the verbatim window and the running summary stays recoverable via
// recall_history / expand_history. Stored in the SAME per-user db as the session
// and its facts. Messages that look like they carry a credential are redacted
// before indexing (defense-in-depth — the thread is the owner's, but tool output
// can contain secrets, mirroring the MaskDebugOutput posture).
//
// foldSeq keys the span (reportID "<source>#f<seq>"): monotonic per thread, so
// no two spans ever share an id. firstIndex is DISPLAY-only (the title's
// message range) — it rebases when trimStoredHistory drops leading rows, and
// keying by it made a later fold at a recurring index silently overwrite an
// older archived span (IngestReportTitled replaces on same reportID). A
// non-nil return means the span is NOT in the index; the caller must not
// advance the fold cursor past it.
func (T *OrchestrateApp) archiveOperatorSpan(udb Database, agentID, sessID string, foldSeq int, folded []Message, firstIndex int) error {
	if udb == nil || len(folded) == 0 {
		return nil
	}
	var b strings.Builder
	for _, m := range folded {
		text := strings.TrimSpace(m.Content)
		if text == "" {
			continue
		}
		role := m.Role
		if role == "" {
			role = "user"
		}
		fmt.Fprintf(&b, "[%s] %s\n\n", role, text)
	}
	body := strings.TrimSpace(b.String())
	if body == "" {
		return nil
	}
	source := operatorLCMSource(agentID, sessID)
	reportID := fmt.Sprintf("%s#f%d", source, foldSeq)
	title := fmt.Sprintf("operator history: messages %d–%d", firstIndex, firstIndex+len(folded)-1)
	// Shared core primitive: redacts secret-shaped lines, then ingests.
	if err := IngestRecallSpan(context.Background(), udb, source, reportID, title, body, "lcm"); err != nil {
		Log("[operator.lcm] archive FAILED for span %s: %v", reportID, err)
		return err
	}
	Log("[operator.lcm] archived span %s (%d msgs)", reportID, len(folded))
	return nil
}

// splitSummaryAndFacts pulls the trailing "FACTS: a; b; c" line off the model
// output, returning the summary body + parsed facts.
func splitSummaryAndFacts(out string) (string, []string) {
	out = strings.TrimSpace(out)
	idx := strings.LastIndex(out, "FACTS:")
	if idx < 0 {
		return out, nil
	}
	summary := strings.TrimSpace(out[:idx])
	factLine := strings.TrimSpace(out[idx+len("FACTS:"):])
	if factLine == "" || strings.EqualFold(factLine, "none") {
		return summary, nil
	}
	var facts []string
	for _, f := range strings.Split(factLine, ";") {
		if f = strings.TrimSpace(f); f != "" && !strings.EqualFold(f, "none") {
			facts = append(facts, f)
		}
	}
	return summary, facts
}

// historyOutgrewItsSession reports whether an ordinary session has grown past
// the point where treating it as disposable is still honest.
//
// The bounded view is gated to persistent threads because an ad-hoc session is
// meant to be short: it gets a fresh id per conversation and is thrown away.
// That is a description of how they are USUALLY used, and nothing enforces it.
// One long-running thread is enough to blow the window permanently, and the
// failure is at the far end — a provider refusal in the middle of a turn,
// where the cheapest correct action (bounding the thread) is no longer
// available.
//
// The threshold is half the window, which is where compaction's own steady-
// state budget sits, so a session crossing it is one the framework would
// already be trimming had it been a channel thread.
//
// contextSize is routinely ZERO — it comes from an optional interface a
// provider may not implement. A fixed fallback rather than "unknown means fine"
// for the reason that cost three rounds of a live investigation: a check that
// disables itself when it cannot measure disables itself exactly where the
// measurement was going to matter.
func historyOutgrewItsSession(msgs []ChatMessage, contextSize int) bool {
	const fallbackThresholdTokens = 100000
	threshold := fallbackThresholdTokens
	if contextSize > 0 {
		threshold = contextSize / 2
	}
	total := 0
	for i := range msgs {
		total += EstimateTokens(msgs[i].Content)
		if total > threshold {
			return true
		}
	}
	return false
}

// foldDiagDetail is the history-folded breadcrumb: what moved into the summary,
// which fold this was, and how big the summary now is. Numbers the owner can
// check against the context view.
func foldDiagDetail(before, after CompactState, total int) string {
	folded := after.SummarizedThrough - before.SummarizedThrough
	if folded < 0 {
		folded = after.SummarizedThrough
	}
	return fmt.Sprintf("fold #%d: %d older message(s) were folded into the rolling summary (now %d chars) and archived for recall; %d of %d stored messages are covered by the summary and the rest stay verbatim. Open the context view (the status pill) to read the summary.",
		after.FoldSeq, folded, len([]rune(after.Summary)), after.SummarizedThrough, total)
}

// --- what compaction takes out of view ------------------------------------
//
// The agent loop's compaction takes text out of the window as a turn grows:
// an old tool result, what an old call sent, an old message, the span a
// summary replaces. Kept here, it is the agent's to read back: the placeholder
// left in its place names an id, recall(id=res:...) reads it a page at a
// time, and recall's [history] search finds it without the id. It lives with
// the session's other archived history (operatorLCMSource) and goes when the
// session does.
//
// The text is written at once, so the id works the moment the placeholder
// does; the search index is built in the background, since it calls the
// embedder and compaction runs between rounds. The id is a hash of the text,
// so the same text gets the same placeholder every round, which the prompt
// cache depends on, and a second keep of it is a lookup.

const keptContextTable = "kept_context"

// keptPageBytes is how much of a kept text one recall returns.
const keptPageBytes = 8000

// keptText is one kept text.
type keptText struct {
	Source string
	Label  string
	Text   string
	Kept   time.Time
}

// keptIndexing bounds the background indexing of kept text, so a compaction
// that keeps many bodies at once does not send them all to the embedder at
// once.
var keptIndexing = make(chan struct{}, 2)

// threadSessionID is the session this turn's history belongs to: its own, or
// for a turn with none (a fire, a dispatched agent) the one it was run for.
func (t *chatTurn) threadSessionID() string {
	if t.session != nil {
		return t.session.ID
	}
	return t.diagSessionID
}

// contextKeeper is what the turn's compaction keeps dropped text with
// (AgentLoopConfig.KeepDropped): nil unless the loop's tools include recall
// with its history layer, since a pointer the agent cannot follow is worse
// than the advice to re-run the tool.
func (t *chatTurn) contextKeeper(tools []AgentToolDef) func(label, text string) string {
	if t == nil || t.agent.ID == "" || t.recallCorpusOnly() {
		return nil
	}
	hasRecall := false
	for _, d := range tools {
		hasRecall = hasRecall || d.Tool.Name == "recall"
	}
	sessID := t.threadSessionID()
	db := t.memStore()
	if !hasRecall || sessID == "" || db == nil {
		return nil
	}
	source := operatorLCMSource(t.agent.ID, sessID)
	return func(label, text string) string {
		id := keptID(text)
		key := source + "|" + id
		var have keptText
		if !db.Get(keptContextTable, key, &have) {
			kept := keptText{Source: source, Label: label, Text: RedactSecretLines(text), Kept: time.Now().UTC()}
			db.Set(keptContextTable, key, kept)
			go func() {
				keptIndexing <- struct{}{}
				defer func() { <-keptIndexing }()
				if err := IngestRecallSpan(context.Background(), db, source, id, kept.Label, kept.Text, "kept"); err != nil {
					Debug("[orchestrate.kept] %s not indexed for search: %v", id, err)
				}
			}()
		}
		return "read it back with recall id=" + id
	}
}

// keptID is the id kept text is read back by: a hash of it.
func keptID(text string) string {
	sum := sha256.Sum256([]byte(text))
	return "res:" + hex.EncodeToString(sum[:8])
}

// readKept is a page of the text kept under ref (the id after "res:", with
// "@<offset>" to read on) for this turn's session, else its agent's home
// thread; ok false when neither holds it.
func (t *chatTurn) readKept(ref string) (string, bool) {
	offset := 0
	if i := strings.IndexByte(ref, '@'); i >= 0 {
		offset, _ = strconv.Atoi(ref[i+1:])
		ref = ref[:i]
	}
	db := t.memStore()
	if db == nil {
		return "", false
	}
	var kept keptText
	found := false
	for _, sess := range []string{t.threadSessionID(), cortexSessionID(t.agent.ID)} {
		if sess != "" && db.Get(keptContextTable, operatorLCMSource(t.agent.ID, sess)+"|res:"+ref, &kept) {
			found = true
			break
		}
	}
	if !found {
		return "", false
	}
	page, end := WindowText(kept.Text, offset, keptPageBytes)
	head := fmt.Sprintf("[%s, kept when it was taken out of view", kept.Label)
	if end < len(kept.Text) || offset > 0 {
		head += fmt.Sprintf("; characters %d to %d of %d", offset+1, end, len(kept.Text))
	}
	out := head + "]\n" + page
	if end < len(kept.Text) {
		out += fmt.Sprintf("\n[continues: recall id=res:%s@%d]", ref, end)
	}
	return out, true
}

// dropKeptContext forgets the text kept for every session whose archive
// source begins with prefix: one session's, or with an empty session, every
// session of an agent.
func dropKeptContext(db Database, prefix string) int {
	n := 0
	for _, k := range db.Keys(keptContextTable) {
		if strings.HasPrefix(k, prefix) {
			db.Unset(keptContextTable, k)
			n++
		}
	}
	return n
}

// notFresh is the folded messages less those of a Fresh turn (ChatMessage.Fresh).
// folded starts at stored[firstIndex].
func notFresh(stored []ChatMessage, folded []Message, firstIndex int) []Message {
	var out []Message
	for i, m := range folded {
		if j := firstIndex + i; j >= 0 && j < len(stored) && stored[j].Fresh {
			continue
		}
		out = append(out, m)
	}
	return out
}

// spanHasFresh reports whether stored[from:to] holds a message of a Fresh turn.
// spanHasOutside reports whether stored[from:to] held content from outside
// the system: in a message, a tool call's recorded result, or what a turn
// sent the model (textutil.OutsideContent).
func spanHasOutside(stored []ChatMessage, from, to int) bool {
	if from < 0 {
		from = 0
	}
	if to > len(stored) {
		to = len(stored)
	}
	for i := from; i < to; i++ {
		m := stored[i]
		if _, ok := textutil.OutsideContent(m.Content); ok {
			return true
		}
		for _, tc := range m.ToolCalls {
			if _, ok := textutil.OutsideContent(tc.Result); ok {
				return true
			}
		}
		for _, sm := range m.Sent {
			if _, ok := textutil.OutsideContent(sm.Content); ok {
				return true
			}
			for _, tr := range sm.ToolResults {
				if _, ok := textutil.OutsideContent(tr.Content); ok {
					return true
				}
			}
		}
	}
	return false
}

func spanHasFresh(stored []ChatMessage, from, to int) bool {
	if from < 0 {
		from = 0
	}
	if to > len(stored) {
		to = len(stored)
	}
	for i := from; i < to; i++ {
		if stored[i].Fresh {
			return true
		}
	}
	return false
}
