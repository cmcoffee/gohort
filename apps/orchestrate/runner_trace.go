package orchestrate

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/prompts"
	"github.com/cmcoffee/gohort/core/textutil"
)

// (The auto-classifier — activeSkillsForTurn + ActiveSkillsWithScores
// + trigger/embedding/gatekeeper layers — was removed. Skills now
// activate ONLY when the LLM calls activate_skill(name). The
// previous design auto-fired skills via a stateless classifier
// against the latest user message, which mid-conversation drift
// silently changed the agent's behavior with no LLM awareness.
// LLM-driven activation makes the choice visible in the activity
// log alongside every other tool call.)

// toolCallKey is the dedup key for the per-turn cache. JSON-marshal
// in sorted-key order via encoding/json's deterministic map output so
// semantically equal args collide regardless of how the LLM ordered
// the JSON keys. Argument-less calls still get a stable key.
func toolCallKey(name string, args map[string]any) string {
	if len(args) == 0 {
		return name + "()"
	}
	b, err := json.Marshal(args)
	if err != nil {
		// Hash failure shouldn't crash the call — just skip caching
		// by returning a unique-per-attempt key.
		return name + "?" + fmt.Sprintf("%p", &args)
	}
	return name + "|" + string(b)
}

// recordToolCall appends to the per-turn log and the dedup cache.
// Holds toolMu so concurrent tool calls (parallel workers in some
// agent loops) don't race.
func (t *chatTurn) recordToolCall(rec toolCallRecord) {
	t.toolMu.Lock()
	defer t.toolMu.Unlock()
	t.toolCalls = append(t.toolCalls, rec)
	// Only cache successful results from tools on the cacheableTools
	// allowlist — symmetric with lookupToolCache. Skipping the write
	// for non-cacheable tools also keeps the per-turn cache map
	// small (the log itself still records every call).
	if rec.Err == "" && cacheableTools[rec.Name] {
		if t.toolCache == nil {
			t.toolCache = map[string]string{}
		}
		t.toolCache[toolCallKey(rec.Name, rec.Args)] = rec.Result
	}
}

// captureMidTurnBubble records one finalized assistant bubble's text
// so it survives session reload. Called from runPlan / runWorkerStep
// when a round closes with non-empty narration that the user saw live
// via SSE but would otherwise vanish (the saved transcript previously
// kept only the final synthesis / directReply / question). Empty
// strings are dropped — the live UI doesn't materialize a bubble for
// tool-only rounds, and we mirror that here.
func (t *chatTurn) captureMidTurnBubble(text string) {
	t.captureBubble(text, "", "")
}

// captureStruckBubble records a bubble the turn took back but kept on screen,
// struck through, with the reason it was taken back. Saved like any other
// bubble so a reload and the export show what was said and why it did not
// stand.
func (t *chatTurn) captureStruckBubble(text, reason string) {
	t.captureBubble(text, reason, "")
}

// captureCorrectedBubble records a bubble a check found premature and asked
// to follow up, with the reason. Saved like a struck one, so the reload shows
// what the live screen did.
func (t *chatTurn) captureCorrectedBubble(text, reason string) {
	if saved := t.captureBubble(text, "", ""); saved != "" {
		t.bubblesMu.Lock()
		t.midTurnBubbles[len(t.midTurnBubbles)-1].Corrected = reason
		t.bubblesMu.Unlock()
	}
}

// foldBubble folds the finished bubble id behind fold's line on the page and
// saves it so. Shared by the direct turn's review (planRun.foldRound) and the
// planned turn's (reviewPlannedReply).
func (t *chatTurn) foldBubble(id, text string, fold MessageFold) {
	t.sse.Send(map[string]any{"kind": "chunk_folded", "id": id, "line": fold.Line, "detail": fold.Detail})
	t.captureFoldedBubble(text, fold)
}

// captureFoldedBubble records a bubble shown folded behind fold's line, so a
// reload shows it folded as the live screen did.
func (t *chatTurn) captureFoldedBubble(text string, fold MessageFold) {
	if saved := t.captureBubble(text, "", ""); saved != "" {
		t.bubblesMu.Lock()
		t.midTurnBubbles[len(t.midTurnBubbles)-1].Folded = &fold
		t.bubblesMu.Unlock()
	}
}

// uncorrectLastBubble takes the mark off the last bubble that carries one: the
// follow-up was dropped and that bubble is the turn's answer after all, so it
// is saved, and folded into the final reply, like any other.
func (t *chatTurn) uncorrectLastBubble() {
	t.bubblesMu.Lock()
	defer t.bubblesMu.Unlock()
	for i := len(t.midTurnBubbles) - 1; i >= 0; i-- {
		if t.midTurnBubbles[i].Corrected != "" {
			t.midTurnBubbles[i].Corrected = ""
			return
		}
	}
}

// foldLastCorrectedBubble folds the last bubble marked corrected, keeping the
// mark, so a reload shows it folded as the live screen did.
func (t *chatTurn) foldLastCorrectedBubble(fold MessageFold) {
	t.bubblesMu.Lock()
	defer t.bubblesMu.Unlock()
	for i := len(t.midTurnBubbles) - 1; i >= 0; i-- {
		if t.midTurnBubbles[i].Corrected != "" {
			t.midTurnBubbles[i].Folded = &fold
			return
		}
	}
}

// captureLabelledBubble records a bubble shown under a label. The text and
// label are remembered too, because the bubble is usually the turn's final
// reply and gets deduplicated against it on save; finalReplyLabel hands the
// label on to the message that replaces it.
func (t *chatTurn) captureLabelledBubble(text, label string) {
	if saved := t.captureBubble(text, "", label); saved != "" {
		t.noteLabelled(saved, label)
	}
}

// noteLabelled remembers the last labelled reply for finalReplyLabel.
func (t *chatTurn) noteLabelled(text, label string) {
	if label == "" {
		return
	}
	t.bubblesMu.Lock()
	t.labelledText, t.labelledAs = text, label
	t.bubblesMu.Unlock()
}

// finalReplyLabel is the label the turn's final persisted message carries: the
// labelled bubble's, when that bubble is the one the final reply stands in for
// (the same near-duplicate test appendMidTurnBubbles drops it by). A labelled
// bubble that was kept in its own right keeps its own label and passes none on.
func (t *chatTurn) finalReplyLabel(final string) string {
	t.bubblesMu.Lock()
	text, label := t.labelledText, t.labelledAs
	t.bubblesMu.Unlock()
	if label == "" || strings.TrimSpace(final) == "" || !repeatsWithoutAdding(text, final) {
		return ""
	}
	return label
}

// captureBubble is the shared door behind the capture helpers. Returns the
// text as saved, "" when nothing was.
func (t *chatTurn) captureBubble(text, retracted, label string) string {
	// The single door every narration bubble walks through on its way into the
	// transcript, so the delivery scrub lives here rather than at each caller.
	// Most callers already hand over cleanBubbleText output and the marker
	// strip is a no-op for them; the restored lead-in does not, and a caller
	// added later would not know it had to.
	//
	// ApplyRuleEnforcers on top, because this is a SAVED copy: the house-style
	// rules (em-dash, filler "classic") are deterministic transforms that every
	// other persisting surface already applies — channels, export, the
	// synthesis path, the task runner. The live chat path applied none of them,
	// so the same reply was styled one way through the plan path and another
	// way direct, and the direct copy only looked right because the browser
	// re-stripped em-dashes at render. Display is deliberately NOT enforced
	// here: the client already does it, and a style-only chunk_replace would
	// re-render a bubble mid-turn to no visible effect.
	trimmed := strings.TrimSpace(prompts.ApplyRuleEnforcers(StripMetaTags(text)))
	if trimmed == "" {
		return ""
	}
	// Snapshot the tool calls that have fired SINCE the previous mid-
	// turn bubble was captured. This attributes each tool call to the
	// assistant message that triggered it, instead of dumping all of
	// them onto the final message — which made the export almost
	// useless for tuning because you couldn't tell which call followed
	// which piece of reasoning.
	//
	// Hold both mutexes briefly to take a consistent slice + index
	// advance. toolMu first to match the lock order used elsewhere.
	t.toolMu.Lock()
	calls := t.persistedToolCallsFromUnlocked(t.lastBubbleToolIdx)
	t.lastBubbleToolIdx = len(t.toolCalls)
	t.toolMu.Unlock()
	t.bubblesMu.Lock()
	t.midTurnBubbles = append(t.midTurnBubbles, ChatMessage{
		Role:      "assistant",
		Content:   trimmed,
		Created:   time.Now(),
		ToolCalls: calls,
		Retracted: retracted,
		Label:     label,
	})
	t.bubblesMu.Unlock()
	return trimmed
}

// persistedToolCallsFromUnlocked returns the slice of tool calls from
// index `from` onward, converted to the persisted shape. Caller MUST
// hold toolMu. Used by captureMidTurnBubble to attribute calls to the
// specific assistant message that triggered them, and by
// persistedToolCalls (the existing helper) to return calls since the
// LAST mid-turn snapshot for the FINAL assistant message.
func (t *chatTurn) persistedToolCallsFromUnlocked(from int) []PersistedToolCall {
	if from < 0 {
		from = 0
	}
	if from >= len(t.toolCalls) {
		return nil
	}
	out := make([]PersistedToolCall, 0, len(t.toolCalls)-from)
	for _, rec := range t.toolCalls[from:] {
		out = append(out, PersistedToolCall{
			Name:      rec.Name,
			Args:      rec.Args,
			Result:    rec.Result,
			Err:       rec.Err,
			Cached:    rec.Cached,
			Label:     rec.Label,
			ID:        rec.ID,
			Parent:    rec.Parent,
			Framework: rec.Framework,
			Ms:        rec.Ms,
		})
	}
	return out
}

// drainMidTurnBubbles returns all bubbles captured so far and clears
// the buffer. Called by handleSend right before appending the final
// assistant message so they land in the saved transcript in order.
func (t *chatTurn) drainMidTurnBubbles() []ChatMessage {
	t.bubblesMu.Lock()
	defer t.bubblesMu.Unlock()
	if len(t.midTurnBubbles) == 0 {
		return nil
	}
	out := t.midTurnBubbles
	t.midTurnBubbles = nil
	return out
}

// appendMidTurnBubbles drops captured bubbles whose content is a near-
// duplicate of the final reply (the stream-then-respond_directly /
// stream-then-synthesize-same-bulk-different-conclusion case the live
// SSE path's exact-match dedup couldn't catch). Then appends every
// remaining bubble into the session's transcript in the order it was
// emitted.
//
// "Near-duplicate" here means substantial shared LEADING content AND no
// substantial new tail — the orchestrator draft + synthesis "same analysis,
// revised conclusion" pattern. See repeatsWithoutAdding for the threshold. A
// bubble the final reply merely OPENS with (a lead-in sentence) is kept, so
// what reloads matches what the live path showed.
// Returns any ToolCalls from dropped near-duplicate bubbles so the
// caller can merge them into the final reply's ToolCalls — otherwise
// short turns (one round of tool calls, then a final reply with the
// same text) silently lose every tool record when the mid-turn
// bubble that carried them gets dedup'd against the final reply.
// "What time is it?" → time_in_zone called → assistant emits the
// answer once → final reply equals the bubble → bubble dropped →
// tool call invisible in the saved transcript was the symptom.
func appendMidTurnBubbles(sess *ChatSession, bubbles []ChatMessage, finalReply string) []PersistedToolCall {
	var orphanedCalls []PersistedToolCall
	if len(bubbles) == 0 {
		return nil
	}
	if final := strings.TrimSpace(finalReply); final != "" {
		kept := bubbles[:0]
		for _, b := range bubbles {
			// A struck bubble is never folded into the reply that replaced
			// it. The corrected reply often says much the same thing, and
			// dropping the struck one as a "duplicate" would erase exactly
			// the record of what was taken back. A corrected one neither:
			// the live screen showed it with its reason, and a reload that
			// did not made the turn look as if it had answered once.
			// Unless the final reply is the same text: then nothing
			// followed it, and it is the answer after all. The same text,
			// not the near-duplicate test, which counts a reply with a
			// short new ending ("... Saved.") as a repeat, and that ending
			// is the follow-up.
			// A folded one the same: it is folded precisely because the
			// reply after it resembles it, and dropped, a reload would show
			// the revision's label over nothing it revised.
			corrected := b.Corrected != "" && strings.TrimSpace(b.Content) != final
			folded := b.Folded != nil && strings.TrimSpace(b.Content) != final
			if b.Retracted == "" && !corrected && !folded && b.Block == nil && repeatsWithoutAdding(b.Content, final) {
				if len(b.ToolCalls) > 0 {
					orphanedCalls = append(orphanedCalls, b.ToolCalls...)
				}
				continue
			}
			kept = append(kept, b)
		}
		bubbles = kept
	}
	if len(bubbles) == 0 {
		return orphanedCalls
	}
	sess.Messages = append(sess.Messages, bubbles...)
	return orphanedCalls
}

// persistIncompleteTurnTrace saves a fallback assistant record when a turn ends
// WITHOUT a final reply — a plan/synthesis error or timeout — but tools already
// fired this turn. Without it the handler returns having saved only the user
// message, so the thread reloads blank even though real side effects happened:
// the "schedule created in Cortex but wiped from history" report is exactly this
// — recurring(schedule) ran, then synthesis timed out on runaway reasoning and
// the confirmation was never persisted. No-op when nothing actually ran.
func persistIncompleteTurnTrace(sess *ChatSession, udb Database, turn *chatTurn, reason string) {
	bubbles := turn.drainMidTurnBubbles()
	orphanCalls := appendMidTurnBubbles(sess, bubbles, "")
	finalCalls := append(orphanCalls, turn.persistedToolCalls()...)
	// Bail only when the turn produced NOTHING — no mid-turn answers AND no
	// tool calls. Previously this returned whenever there were no tool calls,
	// which silently dropped the mid-turn answers the user saw live: the
	// bubbles were appended to sess.Messages above but the early return skipped
	// the save, so the reloaded thread / Copy-session export lost them. A turn
	// that only narrated (answered) before failing must still persist those
	// answers.
	if len(bubbles) == 0 && len(finalCalls) == 0 {
		return
	}
	// The synthetic "didn't finish" trailer is only meaningful when tool calls
	// ran OUTSIDE a captured bubble (their record would otherwise have no
	// owning message). A turn that produced only narration answers keeps the
	// bubbles alone — no trailer noise.
	// A delivery is a tool call, so anything the turn sent before it stopped
	// rides this message too.
	if len(finalCalls) > 0 {
		sess.Messages = append(sess.Messages, turn.withDelivered(ChatMessage{
			Role: "assistant",
			Content: prompts.ApplyRuleEnforcers(
				"_(This reply didn't finish, " + reason + ", but the tool actions this turn did run and are recorded above.)_"),
			Created:   time.Now(),
			Usage:     turn.drainLastUsage(),
			ToolCalls: finalCalls,
		}))
	}
	_, _ = saveChatSession(udb, *sess)
}

// persistQuietTurn saves a turn the model closed with stay_silent: no reply,
// the turn's tool runs, and the silence itself labelled with why, which is how
// the card reads the same on a reload as it did live. It had been saved as
// "This reply didn't finish, the turn finished without producing a reply",
// which says the opposite of what happened.
func persistQuietTurn(sess *ChatSession, udb Database, turn *chatTurn) {
	orphanCalls := appendMidTurnBubbles(sess, turn.drainMidTurnBubbles(), "")
	calls := turn.withMachineTrace(append(orphanCalls, turn.persistedToolCalls()...))
	for i := range calls {
		if calls[i].Name == "stay_silent" {
			calls[i].Label = quietLabel(turn.silenceReason)
		}
	}
	label := quietLabel(turn.silenceReason)
	// The page draws the silence live as its own labelled message, which is
	// what the saved one is on a reload (Label is display-only: the model's
	// history never sees it). It used to label the turn's current bubble, but
	// the round that called stay_silent had already settled and cleared it, so
	// nothing was sent and the label appeared only after a reload.
	if turn.sse != nil {
		id := fmt.Sprintf("orch-quiet-%d", time.Now().UnixNano())
		turn.sse.Send(map[string]any{"kind": "message", "role": "assistant", "id": id, "text": ""})
		turn.sse.Send(map[string]any{"kind": "message_label", "id": id, "label": label})
	}
	sess.Messages = append(sess.Messages, turn.withDelivered(ChatMessage{
		Role:      "assistant",
		Created:   time.Now(),
		Usage:     turn.drainLastUsage(),
		Label:     label,
		ToolCalls: calls,
	}))
	_, _ = saveChatSession(udb, *sess)
}

// quietLabel is what a turn that stayed quiet is shown as.
func quietLabel(reason string) string {
	if reason = strings.TrimSpace(reason); reason != "" {
		return "Stayed quiet: " + reason
	}
	return "Stayed quiet (no reason given)"
}

// isNearDuplicate returns true when two strings share substantial
// LEADING content even if they diverge at the end. Used to dedup mid-
// turn bubbles against the final reply when the orchestrator emitted
// a draft that the synthesis pass then re-rendered with a changed
// conclusion. Exact-match dedup misses this; full substring / LCS
// dedup is too aggressive (drops legit shorter messages that happen
// to overlap). The longest-common-prefix ratio (vs the shorter string)
// is the narrowest catch: a 1500-char shared analysis with a 200-char
// diverging conclusion (LCP / short ≈ 0.88) drops; a short opener
// like "Looking into your question, ..." shared between a brief
// narration bubble and a long final reply (LCP / short ≈ 0.2) doesn't.
//
// Threshold 0.6: tuned conservative — error toward keeping bubbles
// over dropping them, matching the deliberate posture of the live SSE
// dedup. Two identical strings register as 1.0 (still drop).
func isNearDuplicate(a, b string) bool {
	na := normalizeForDedup(a)
	nb := normalizeForDedup(b)
	if na == "" || nb == "" {
		return false
	}
	if na == nb {
		return true
	}
	minLen := len(na)
	if len(nb) < minLen {
		minLen = len(nb)
	}
	lcp := commonPrefixLen(na, nb)
	if lcp == 0 {
		return false
	}
	return float64(lcp)/float64(minLen) >= 0.6
}

// commonPrefixLen is the shared leading run of two already-normalized
// strings, in bytes.
func commonPrefixLen(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

// repeatsWithoutAdding reports whether `text` says what `shown` already said
// and not much else. It is isNearDuplicate plus the question that predicate
// cannot answer on its own: WHICH of the two is the fuller account.
//
// The prefix ratio is measured against the SHORTER string, so a one-sentence
// lead-in that a long answer happens to open with scores a perfect 1.0 —
// "Let me pull the numbers." against "Let me pull the numbers. Revenue rose
// in every region...". Treating that as a duplicate suppresses whichever side
// the caller was about to keep, and on the live path that is the answer: the
// user is left looking at a sentence of preamble with the reply only in the
// saved transcript. Requiring the new tail to be no longer than the repeated
// prefix keeps the case the dedup exists for — the same analysis coming back
// with a rewritten ending — and lets a reply that genuinely says more through.
func repeatsWithoutAdding(text, shown string) bool {
	if !isNearDuplicate(text, shown) {
		return false
	}
	nt := normalizeForDedup(text)
	lcp := commonPrefixLen(nt, normalizeForDedup(shown))
	return len(nt)-lcp <= lcp
}

// normalizeForDedup lowercases, trims, and collapses runs of whitespace
// so cosmetic differences (extra newlines, casing, trailing space)
// don't defeat the dedup. Returns "" for empty / whitespace-only
// inputs so callers can use the empty check to bail.
func normalizeForDedup(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// Punctuation goes too. A retry that only swaps a dash for a comma is the
	// same reply, and the agent loop already judged it so (SameReply), then
	// retracted its stream on the promise the host would match it to the
	// bubble on screen. The prefix test stopped at the dash and showed the
	// goodnight twice.
	s = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return ' '
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

// persistedToolCalls converts the per-turn tool-call log into the
// shape persisted alongside the assistant message. Called at session
// save time so the export trace has every tool fired during the turn,
// not just the ones the live UI rendered. Returns nil for turns
// where no tools ran (the JSON tag is omitempty so the field
// vanishes in those cases).
func (t *chatTurn) persistedToolCalls() []PersistedToolCall {
	t.toolMu.Lock()
	defer t.toolMu.Unlock()
	// Slice from the LAST mid-turn snapshot index so the final
	// assistant message only carries calls that fired AFTER the most
	// recent mid-turn bubble. captureMidTurnBubble took the earlier
	// calls and attributed them to their owning bubbles. Without this
	// the final message would double-list calls already counted on
	// mid-turn bubbles.
	return t.persistedToolCallsFromUnlocked(t.lastBubbleToolIdx)
}

// calledAnyTool reports whether any tool ran this turn. persistedToolCalls
// does not say: it leaves out the calls a mid-turn bubble already carried,
// so a turn whose reply streamed as that bubble read as having called
// nothing, and its promise was recorded as unkept beside the send that kept
// it.
func (t *chatTurn) calledAnyTool() bool {
	t.toolMu.Lock()
	defer t.toolMu.Unlock()
	return len(t.toolCalls) > 0
}

// nestedToolCalls are the calls this turn recorded beneath another call (a
// dispatched agent's, under the agents(run) that started it), for a path that
// takes the turn's own calls from the model transcript, where these never
// appear.
func (t *chatTurn) nestedToolCalls() []PersistedToolCall {
	if t == nil {
		return nil
	}
	t.toolMu.Lock()
	defer t.toolMu.Unlock()
	var out []PersistedToolCall
	for _, c := range t.persistedToolCallsFromUnlocked(0) {
		if c.Parent != "" {
			out = append(out, c)
		}
	}
	return out
}

// cacheableTools is the opt-in allowlist of tools whose results are
// safe to cache for the rest of a turn. The default is DON'T cache —
// blanket caching silently returns stale data for anything mutating,
// hides intentional retries (probe an endpoint, fix, retry), and
// confuses agents like Builder that iterate against the same args.
//
// Members must be:
//   - read-only (no side effects)
//   - idempotent (same args → same result within a turn's timescale)
//   - expensive enough that the cache hit is worth it
//
// Network-fetched content (web_search, fetch_url, browse_page) hits
// all three: external API call, deterministic for a given query in
// the moment, can be slow. Knowledge search is read-only against an
// embedding index. Add to this map deliberately — when in doubt,
// leave it out.
var cacheableTools = map[string]bool{
	"web_search":          true,
	"fetch_url":           true,
	"browse_page":         true,
	"knowledge_search":    true,
	"fetch_knowledge_doc": true,
}

// lookupToolCache returns a cached result for (name, args) if present.
// Errors are not cached — a previously-failing call gets a second shot.
// Tools not in cacheableTools bypass the lookup so probing/iterating
// flows always run fresh.
func (t *chatTurn) lookupToolCache(name string, args map[string]any) (string, bool) {
	if !cacheableTools[name] {
		return "", false
	}
	t.toolMu.Lock()
	defer t.toolMu.Unlock()
	if t.toolCache == nil {
		return "", false
	}
	v, ok := t.toolCache[toolCallKey(name, args)]
	return v, ok
}

// toolLogPromptSection formats the per-turn log for injection into a
// subsequent step's user prompt. Empty when nothing has run yet.
//
// Each entry is clipped so the prompt doesn't explode — the LLM
// sees a snippet ("X costs $20..."); if it wants the full result it
// can re-call deliberately (the cache will short-circuit).
func (t *chatTurn) toolLogPromptSection() string {
	t.toolMu.Lock()
	defer t.toolMu.Unlock()
	if len(t.toolCalls) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Tool calls already made this turn\n")
	b.WriteString("These calls ran in earlier steps. DO NOT repeat them: the cache short-circuits anyway, but a re-call wastes a round. Use what was already found:\n\n")
	for _, rec := range t.toolCalls {
		if rec.Framework {
			continue // the framework's record, not a call the model made
		}
		b.WriteString("- ")
		b.WriteString(formatToolCall(rec.Name, rec.Args))
		b.WriteString("\n  ")
		if rec.Err != "" {
			b.WriteString("ERROR: ")
			b.WriteString(rec.Err)
		} else {
			b.WriteString("→ ")
			b.WriteString(snippetOneLine(rec.Result, 500))
		}
		b.WriteString("\n")
	}
	b.WriteString("\n")
	return b.String()
}

// snippetOneLine collapses to a single line + length-clip for the
// tool-log prompt section. Keeps the worker's context manageable.
func snippetOneLine(s string, max int) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > max {
		cut := max
		if sp := strings.LastIndexByte(s[:max], ' '); sp > max/2 {
			cut = sp
		}
		s = textutil.Clip(s, cut)
	}
	return s
}
