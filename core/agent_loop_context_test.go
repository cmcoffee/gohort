package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/gohort/core/prompts"
)

// clearObservedCeilings keeps cases from leaking into one another — the store
// is process-wide by design.
func clearObservedCeilings(t *testing.T) {
	t.Helper()
	reset := func() {
		observedCeilings.Range(func(k, _ any) bool { observedCeilings.Delete(k); return true })
	}
	reset()
	t.Cleanup(reset)
}

// The exact regression, in the numbers the log recorded: a worker advertising
// 262144 refused a prompt estimated at ~130k. Recovery used to take the
// configured number, ask stillTooBig whether the history fit inside it, hear
// "yes", and skip every rung of the ladder below — so the retry re-sent what
// had just been refused.
func TestRecoveryWindowLandsBelowTheRefusedPrompt(t *testing.T) {
	const configured, refused = 262144, 130333

	window := recoveryWindow(configured, fmt.Errorf("llama.cpp api error (500): Context size has been exceeded."), refused)
	if window >= refused {
		t.Fatalf("recovery window %d is not below the refused prompt %d — the ladder will no-op", window, refused)
	}

	// The behavioural consequence, which is the thing that actually matters:
	// a history that size must now read as too big, so summarize and elide run.
	history := historyOfAboutTokens(refused)
	if !stillTooBig(history, "", 0, window) {
		t.Error("history that was just refused does not read as too big in the recovery window")
	}
	// And the other half of the regression, pinned so it can't come back: the
	// SAME history reads as fitting against the configured window. That is
	// precisely why recovering into cfg.ContextSize did nothing at all.
	if stillTooBig(history, "", 0, configured) {
		t.Error("test no longer reproduces the bug: the refused history reads as too big even against the configured window")
	}
}

// A refusal with nothing to do with size must not drive recovery into a window
// too small to hold a turn.
func TestRecoveryWindowIsFloored(t *testing.T) {
	if got := recoveryWindow(262144, nil, 1000); got < observedCeilingFloor {
		t.Errorf("recovery window %d fell below the floor %d", got, observedCeilingFloor)
	}
}

// With nothing configured, the provider's own wording is still the better
// source than the blind fallback.
func TestRecoveryWindowFallsBackWhenNothingIsConfigured(t *testing.T) {
	err := fmt.Errorf("maximum context length is 32768 tokens, however you requested 40000 tokens")
	if got := recoveryWindow(0, err, 0); got != 32768 {
		t.Errorf("window = %d, want the 32768 the refusal named", got)
	}
	if got := recoveryWindow(0, fmt.Errorf("context exceeded"), 0); got != fallbackRecoveryWindow {
		t.Errorf("window = %d, want the %d fallback", got, fallbackRecoveryWindow)
	}
}

// The point of remembering: the NEXT turn has to build smaller, or it spends a
// round rediscovering the same wall.
func TestARefusalShrinksTheWindowTheNextTurnBuildsAgainst(t *testing.T) {
	clearObservedCeilings(t)
	const configured = 262144

	if got := effectiveContextSize(configured); got != configured {
		t.Fatalf("with no refusal seen, effective size = %d, want the configured %d", got, configured)
	}
	noteContextRefusal(configured, 130333)
	got := effectiveContextSize(configured)
	if got >= 130333 {
		t.Errorf("effective size %d is not below the refused %d", got, 130333)
	}
	if got <= 0 {
		t.Errorf("effective size collapsed to %d", got)
	}
}

// Two refusals mean the ceiling is under both.
func TestSmallestRefusalWins(t *testing.T) {
	clearObservedCeilings(t)
	const configured = 262144
	noteContextRefusal(configured, 130000)
	noteContextRefusal(configured, 90000)
	first := effectiveContextSize(configured)
	noteContextRefusal(configured, 200000) // a later, larger refusal teaches nothing new
	if second := effectiveContextSize(configured); second != first {
		t.Errorf("a larger refusal loosened the ceiling: %d → %d", first, second)
	}
}

// The real ceiling moves — on the deployment that prompted this, a 149,267-token
// prompt was accepted and a ~130k one refused later the same day. So the clamp
// has to lift on its own: no restart, no setting.
func TestTheCeilingExpiresSoTheWindowComesBack(t *testing.T) {
	clearObservedCeilings(t)
	const configured = 262144
	noteContextRefusal(configured, 130333)
	if effectiveContextSize(configured) == configured {
		t.Fatal("the refusal was not recorded at all")
	}
	// Age the observation past its TTL.
	v, _ := observedCeilings.Load(configured)
	obs := v.(observedCeiling)
	observedCeilings.Store(configured, observedCeiling{tokens: obs.tokens, at: time.Now().Add(-observedCeilingTTL - time.Minute)})

	if got := effectiveContextSize(configured); got != configured {
		t.Errorf("stale ceiling still clamping: %d, want the full %d back", got, configured)
	}
	if _, still := observedCeilings.Load(configured); still {
		t.Error("expired observation was not dropped, so it keeps being re-checked")
	}
}

// A refusal at or above the configured window teaches nothing, and recording it
// would raise a ceiling a smaller refusal had correctly lowered.
func TestARefusalAboveTheClaimIsNotRecorded(t *testing.T) {
	clearObservedCeilings(t)
	const configured = 262144
	noteContextRefusal(configured, 400000)
	if got := effectiveContextSize(configured); got != configured {
		t.Errorf("effective size = %d, want the configured %d left alone", got, configured)
	}
}

// historyOfAboutTokens builds a history whose estimate is near n tokens, so a
// case can talk in the units the code does.
func historyOfAboutTokens(n int) []Message {
	return []Message{{Role: "user", Content: strings.Repeat("x", n*4)}}
}

// One tool returning a body larger than the window BRICKS a conversation: the
// newest tool result is spared unconditionally by compaction, so every
// following turn assembles a prompt that cannot fit and no message the user
// types can get through again. Reported live as a cortex thread that answered
// nothing, with a request of 2,135,474 tokens against a 262,144 window.
func TestAnOversizedResultDoesNotBrickTheSession(t *testing.T) {
	const window = 262144
	huge := strings.Repeat("x", 8<<20) // ~8 MiB, ~2M tokens
	msgs := []Message{
		{Role: "user", Content: "change the scheduler"},
		{Role: "assistant", ToolResults: []ToolResult{{Content: huge}}},
	}

	compactHistory(msgs, "system", 0, window, true, nil)

	got := msgs[1].ToolResults[0].Content
	if len(got) >= len(huge) {
		t.Fatalf("the oversized result survived compaction (%d bytes) — the session stays unusable", len(got))
	}
	if len(got) > oversizedResultBytes(window)+512 {
		t.Fatalf("truncated to %d bytes, still too large for a round", len(got))
	}
	// It has to SAY it was truncated, and how to get the rest — a silently
	// shortened result is one the model will reason over as if complete.
	if !strings.Contains(got, "truncated") || !strings.Contains(got, "Re-run the tool") {
		t.Errorf("the truncation is silent:\n%s", got[:200])
	}
}

// The single-result case is the one that returns EARLY today: with only one
// tool-result message, force compaction has nothing "old" to elide and bails
// out having done nothing at all.
func TestSingleOversizedResultIsStillCut(t *testing.T) {
	const window = 262144
	msgs := []Message{
		{Role: "assistant", ToolResults: []ToolResult{{Content: strings.Repeat("y", 4<<20)}}},
	}
	compactHistory(msgs, "system", 0, window, true, nil)
	if len(msgs[0].ToolResults[0].Content) >= 4<<20 {
		t.Fatal("a lone oversized result was left untouched, so the session cannot recover")
	}
}

// The tail is kept, not the head: a command's error is at the END of its
// output, and that is overwhelmingly what an oversized result is.
func TestTruncationKeepsTheEndWhereTheErrorIs(t *testing.T) {
	body := strings.Repeat("noise\n", 200000) + "FATAL: the actual error\n"
	msgs := []Message{{Role: "assistant", ToolResults: []ToolResult{{Content: body}}}}
	compactHistory(msgs, "system", 0, 262144, true, nil)
	if !strings.Contains(msgs[0].ToolResults[0].Content, "FATAL: the actual error") {
		t.Fatal("truncation discarded the end of the output, which is where the error lives")
	}
}

// Ordinary results must be left completely alone — a large file read has to
// keep working, and this only exists for bodies that could not be used anyway.
func TestOrdinaryResultsAreUntouched(t *testing.T) {
	body := strings.Repeat("z", 64<<10) // 64 KiB — big, but usable
	msgs := []Message{{Role: "assistant", ToolResults: []ToolResult{{Content: body}}}}
	compactHistory(msgs, "system", 0, 262144, true, nil)
	if msgs[0].ToolResults[0].Content != body {
		t.Fatalf("an ordinary %d-byte result was altered", len(body))
	}
}

// An unknown window (a provider that never reported one) must still bound the
// result, or the one check that could have caught this is skipped exactly when
// nothing else knows the limit either.
func TestUnknownWindowStillBoundsAResult(t *testing.T) {
	if got := oversizedResultBytes(0); got <= 0 || got > 1<<20 {
		t.Fatalf("unknown window yields a cap of %d bytes", got)
	}
	// A big-context model is not held to a small model's limit.
	if oversizedResultBytes(1<<20) <= oversizedResultBytes(262144) {
		t.Error("the cap does not scale with the window")
	}
}

// --- saying where the tokens are ---------------------------------------------

// "The prompt is too large" is not a diagnosis. A live failure at two million
// tokens was investigated twice from the code and misdiagnosed twice, because
// nothing in the failure said WHICH part was big.
func TestTheFailureNamesWhereTheBulkIs(t *testing.T) {
	big := strings.Repeat("s", 400000)
	cfg := AgentLoopConfig{Tools: []AgentToolDef{
		{Tool: Tool{Name: "t", Description: "d"}},
	}}
	hist := []Message{{Role: "user", Content: "hi"}}

	// System-prompt-dominated: the case compaction can do nothing about, and
	// the one a "start a new session" suggestion actively misleads on.
	h := promptSizeHeadline(cfg, big, hist)
	if !strings.Contains(h, "system prompt") {
		t.Errorf("a system-dominated prompt is described as %q", h)
	}

	// Tool-schema-dominated.
	fat := AgentLoopConfig{Tools: []AgentToolDef{
		{Tool: Tool{Name: "t", Description: strings.Repeat("d", 400000)}},
	}}
	if h = promptSizeHeadline(fat, "", hist); !strings.Contains(h, "tool definitions") {
		t.Errorf("a tool-dominated prompt is described as %q", h)
	}

	// History-dominated, INCLUDING tool results — the original floor log
	// counted only Message.Content, so a history made of tool output reported
	// as small and pointed the investigation away from itself.
	heavy := []Message{{Role: "assistant", ToolResults: []ToolResult{{Content: big}}}}
	if h = promptSizeHeadline(cfg, "", heavy); !strings.Contains(h, "history") {
		t.Errorf("a history of tool results is described as %q", h)
	}
}

// The full report has to name the single biggest message, which is what turns
// "history is large" into something findable.
func TestTheReportNamesTheBiggestMessage(t *testing.T) {
	hist := []Message{
		{Role: "user", Content: "small"},
		{Role: "assistant", ToolResults: []ToolResult{{Content: strings.Repeat("x", 100000)}}},
		{Role: "user", Content: "also small"},
	}
	r := promptSizeReport(AgentLoopConfig{}, "sys", hist)
	if !strings.Contains(r, "#1") || !strings.Contains(r, "assistant") {
		t.Errorf("the report does not identify the offending message: %s", r)
	}
	if !strings.Contains(r, "tool results") {
		t.Errorf("the report does not separate tool results from message text: %s", r)
	}
}

// --- the recovery ladder -----------------------------------------------------

// summarizeOldHistory has to CHUNK, because the thing that does not fit cannot
// be handed to a summarizer in one piece either. 1.4M tokens of history is not
// summarizable by a model with a 262k window, so a single fold call would fail
// exactly where recovery is needed most.
func TestSummarizationChunksOversizedHistory(t *testing.T) {
	app, stub := withFoldStub(t)

	// Twelve messages of ~40k tokens each, well past a 262k window.
	var msgs []Message
	for i := 0; i < 12; i++ {
		msgs = append(msgs, Message{Role: "user", Content: strings.Repeat("word ", 32000)})
	}
	msgs = append(msgs, Message{Role: "user", Content: "the actual question"})

	out, ok := app.summarizeOldHistory(t.Context(), msgs, 262144, contextRecoveryKeepWhole, nil)
	if !ok {
		t.Fatal("summarization declined to run on history far past the window")
	}
	if stub.Calls() < 2 {
		t.Errorf("history %dx larger than a fold budget was summarized in %d call(s) — it was not chunked",
			len(msgs), stub.Calls())
	}
	// Every fold input must itself fit, or chunking achieved nothing.
	for _, n := range foldInputTokens(stub) {
		if n > 262144 {
			t.Errorf("a fold call was handed %d tokens, more than the window", n)
		}
	}
	// The newest messages survive verbatim: the round is about those.
	if out[len(out)-1].Content != "the actual question" {
		t.Fatal("the message the turn is about was folded away")
	}
	if len(out) >= len(msgs) {
		t.Errorf("history did not shrink: %d → %d", len(msgs), len(out))
	}
	// And the fold is labelled, so the model does not read it as something the
	// user just said.
	if !strings.Contains(out[0].Content, "summarized") {
		t.Errorf("the summary is not marked as one: %q", out[0].Content[:80])
	}
}

// Summarization is tried BEFORE anything is thrown away, and elision is the
// floor for when it cannot run at all — no LLM, or a failing one.
func TestElisionIsTheFallbackNotTheFirstResort(t *testing.T) {
	// No LLM configured: summarization declines, elision still saves the turn.
	var noLLM AppCore
	msgs := []Message{
		{Role: "user", Content: strings.Repeat("a", 200000)},
		{Role: "user", Content: strings.Repeat("b", 200000)},
		{Role: "user", Content: "recent"},
	}
	if _, ok := noLLM.summarizeOldHistory(t.Context(), msgs, 262144, 1, nil); ok {
		t.Fatal("summarization claimed to run with no model configured")
	}
	if n := elideOldMessageText(msgs, 1000, 1, nil); n == 0 {
		t.Fatal("elision reclaimed nothing, so a turn with no summarizer stays dead")
	}
	if msgs[2].Content != "recent" {
		t.Error("elision touched the newest message")
	}
	if !strings.Contains(msgs[0].Content, "elided") {
		t.Error("an elided message does not say it was elided")
	}
}

// Structure has to survive: only Content is replaced, so tool calls and their
// results stay paired and the transcript keeps its shape.
func TestElisionPreservesToolPairing(t *testing.T) {
	msgs := []Message{
		{Role: "assistant", Content: strings.Repeat("x", 100000),
			ToolResults: []ToolResult{{ID: "call-1", Content: "result body"}}},
		{Role: "user", Content: "now"},
	}
	elideOldMessageText(msgs, 10, 1, nil)
	if len(msgs[0].ToolResults) != 1 || msgs[0].ToolResults[0].ID != "call-1" {
		t.Fatal("elision broke the tool-call pairing")
	}
}

// --- stub -------------------------------------------------------------------

func withFoldStub(t *testing.T) (*AppCore, *FakeLLM) {
	t.Helper()
	stub := &FakeLLM{Turns: []FakeTurn{{Content: "notes about that span", Repeat: true}}}
	return &AppCore{LLM: stub}, stub
}

// foldInputTokens is what each fold call was handed, estimated the way the
// budget does. It used to be computed inside the stub, where the test could
// not see the rule it was being judged by; the fake records the messages, so
// the sum belongs here with the assertion that reads it.
func foldInputTokens(stub *FakeLLM) []int {
	var out []int
	for i := 0; i < stub.Calls(); i++ {
		n := 0
		for _, m := range stub.Sent(i) {
			n += EstimateTokens(m.Content)
		}
		out = append(out, n)
	}
	return out
}

// --- recovering without a configured window ----------------------------------

// The recovery ladder used to be gated on cfg.ContextSize, which is routinely
// ZERO: it comes from an optional ContextSizer a provider may not implement,
// and every size-dependent path documents itself as disabling when it is. That
// meant recovery switched itself off precisely when the provider had just said
// the prompt was too large — the reason three attempts at this bug changed
// nothing on a live deployment.
func TestTheWindowIsReadFromTheProvidersRefusal(t *testing.T) {
	// The exact message from the live failure.
	err := errors.New("llama.cpp api error (400): request (2135903 tokens) exceeds the available context size (262144 tokens), try increasing it")
	if got := contextWindowFromError(err); got != 262144 {
		t.Fatalf("read %d from the refusal, want 262144 (the window, not the prompt)", got)
	}
	// The SMALLER of the two figures is the window; the larger is the prompt
	// that did not fit. Getting that backwards would recover into a window
	// bigger than the real one and achieve nothing.
	err = errors.New("prompt is 500000 tokens, limit is 128000 tokens")
	if got := contextWindowFromError(err); got != 128000 {
		t.Fatalf("read %d, want the smaller figure 128000", got)
	}
	// Nothing recognizable is not a crash and not a wrong guess.
	if got := contextWindowFromError(errors.New("something went wrong")); got != 0 {
		t.Fatalf("invented a window of %d from a message with no numbers", got)
	}
	if got := contextWindowFromError(nil); got != 0 {
		t.Fatalf("invented a window of %d from no error", got)
	}
	// Small incidental numbers are not windows.
	if got := contextWindowFromError(errors.New("error 400 after 12 tokens")); got != 0 {
		t.Fatalf("mistook %d for a context window", got)
	}
}

// With no window from anywhere, recovery must still act — assuming a small one
// rather than declining. Folding more history than strictly necessary costs
// some context; declining costs the turn.
func TestUnknownWindowStillRecovers(t *testing.T) {
	if fallbackRecoveryWindow <= 0 {
		t.Fatal("the fallback window disables recovery")
	}
	// stillTooBig must report TRUE for a large history against the fallback,
	// or the ladder is skipped anyway.
	msgs := []Message{{Role: "user", Content: strings.Repeat("x", 4<<20)}}
	if !stillTooBig(msgs, "", 0, fallbackRecoveryWindow) {
		t.Fatal("a 4 MiB history is not considered too big for the fallback window")
	}
}

// --- not breaking the transcript while saving it -----------------------------

// A message carrying ToolResults renders as role:"tool", and a tool message is
// only valid immediately after the assistant holding the matching tool_calls.
// Folding between the two makes the model's own chat template reject the whole
// request — llama.cpp answers "A tool message must follow an assistant or tool
// message" with a 500, turning context recovery into a worse failure than the
// one it was recovering from.
func TestFoldingNeverOrphansAToolMessage(t *testing.T) {
	app, _ := withFoldStub(t)

	// A conversation whose tool pair straddles the natural fold boundary.
	msgs := []Message{
		{Role: "user", Content: strings.Repeat("old ", 50000)},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: "search"}}},
		{Role: "assistant", ToolResults: []ToolResult{{ID: "c1", Content: "results"}}},
		{Role: "assistant", Content: "here is what I found"},
		{Role: "user", Content: "thanks"},
	}
	// keepWhole chosen so the naive boundary lands ON the tool-result message.
	out, ok := app.summarizeOldHistory(t.Context(), msgs, 262144, 3, nil)
	if !ok {
		t.Fatal("summarization declined")
	}
	assertNoOrphanedToolMessages(t, out)
}

// The boundary rule on its own, across every position it could land.
func TestSafeCutPointNeverSplitsAPair(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: "a"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1"}}},
		{Role: "assistant", ToolResults: []ToolResult{{ID: "c1"}}},
		{Role: "assistant", ToolResults: []ToolResult{{ID: "c2"}}},
		{Role: "user", Content: "b"},
	}
	for idx := 0; idx <= len(msgs); idx++ {
		cut := safeCutPoint(msgs, idx)
		if cut < len(msgs) && len(msgs[cut].ToolResults) > 0 {
			t.Errorf("cut at %d landed on a tool message (index %d)", idx, cut)
		}
		if cut < idx {
			t.Errorf("cut at %d moved backwards to %d, keeping a call whose result was folded", idx, cut)
		}
	}
}

// Elision must leave the transcript's shape alone: it replaces Content only,
// so calls and results stay paired.
func TestElisionNeverOrphansAToolMessage(t *testing.T) {
	msgs := []Message{
		{Role: "assistant", Content: strings.Repeat("x", 50000), ToolCalls: []ToolCall{{ID: "c1"}}},
		{Role: "assistant", ToolResults: []ToolResult{{ID: "c1", Content: "r"}}},
		{Role: "user", Content: "now"},
	}
	elideOldMessageText(msgs, 1, 1, nil)
	assertNoOrphanedToolMessages(t, msgs)
	if len(msgs[0].ToolCalls) != 1 {
		t.Error("elision dropped the assistant's tool calls, orphaning its result")
	}
}

// assertNoOrphanedToolMessages checks the invariant the chat template enforces.
func assertNoOrphanedToolMessages(t *testing.T, msgs []Message) {
	t.Helper()
	for i := range msgs {
		if len(msgs[i].ToolResults) == 0 {
			continue
		}
		if i == 0 {
			t.Fatalf("message %d carries tool results with nothing before it", i)
		}
		prev := msgs[i-1]
		if len(prev.ToolCalls) == 0 && len(prev.ToolResults) == 0 {
			t.Fatalf("message %d carries tool results but follows a %q message with no tool calls — the template rejects this",
				i, prev.Role)
		}
	}
}

// --- keeping the salvage small -----------------------------------------------

// A fold runs on a server that is by definition under pressure — the turn got
// here because something did not fit. Asking for quarter-window bites meant
// the recovery competed for KV cache with the conversation it was rescuing,
// seen on llama.cpp as slots being purged mid-flight to place the request.
func TestFoldRequestsStaySmall(t *testing.T) {
	app, stub := withFoldStub(t)

	var msgs []Message
	for i := 0; i < 30; i++ {
		msgs = append(msgs, Message{Role: "user", Content: strings.Repeat("word ", 20000)})
	}
	msgs = append(msgs, Message{Role: "user", Content: "the question"})

	if _, ok := app.summarizeOldHistory(t.Context(), msgs, 262144, contextRecoveryKeepWhole, nil); !ok {
		t.Fatal("summarization declined")
	}
	for i, n := range foldInputTokens(stub) {
		// A generous ceiling over the chunk budget: one oversized message is
		// folded alone and may exceed it, but nothing should approach the
		// quarter-window bite this replaced.
		if n > foldChunkTokens*3 {
			t.Errorf("fold call %d asked for %d tokens; the budget is %d and a loaded server cannot place requests that size",
				i, n, foldChunkTokens)
		}
	}
}

// A tool result may arrive at 15% of the window, and a message that size is
// folded alone, so the chunk budget held nothing on a thread of large reads:
// on a 262k window each fold call was handed ~39k tokens of one result.
func TestFoldCapsEachToolResult(t *testing.T) {
	app, stub := withFoldStub(t)

	var msgs []Message
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("c%d", i)
		msgs = append(msgs,
			Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "read_file"}}},
			Message{Role: "user", ToolResults: []ToolResult{{ID: id,
				Content: "HEAD-" + id + " " + strings.Repeat("line of output ", 10000) + " TAIL-" + id}}})
	}
	msgs = append(msgs, Message{Role: "user", Content: "the question"})

	if _, ok := app.summarizeOldHistory(t.Context(), msgs, 262144, 1, nil); !ok {
		t.Fatal("summarization declined")
	}
	sent := ""
	for i, n := range foldInputTokens(stub) {
		if n > foldChunkTokens+1000 {
			t.Errorf("fold call %d asked for %d tokens; the budget is %d", i, n, foldChunkTokens)
		}
		for _, m := range stub.Sent(i) {
			sent += m.Content
		}
	}
	// Cut, not dropped: both ends of a result reach the summarizer.
	if !strings.Contains(sent, "HEAD-c0") || !strings.Contains(sent, "TAIL-c0") {
		t.Error("a capped result lost its head or its tail")
	}
	if !strings.Contains(sent, "cut for the summary") {
		t.Error("a capped result does not say it was cut")
	}
}

func TestFoldResultText(t *testing.T) {
	if s := "short output"; foldResultText(s) != s {
		t.Error("a result under the cap was changed")
	}
	// Multi-byte runes straddling both cut points must not be split.
	long := strings.Repeat("é", foldResultBytes)
	got := foldResultText(long)
	if !utf8.ValidString(got) {
		t.Error("the cut split a rune")
	}
	if len(got) > foldResultBytes+100 {
		t.Errorf("capped result is %d bytes; the cap is %d", len(got), foldResultBytes)
	}
}

// An unbounded fold count turns one failed turn into an arbitrarily long queue
// of LLM calls — a poor trade against simply dropping old text, and on a
// loaded server a queue nobody asked for.
func TestFoldCallsAreBounded(t *testing.T) {
	app, stub := withFoldStub(t)

	// Far more history than the cap can fold.
	var msgs []Message
	for i := 0; i < 400; i++ {
		msgs = append(msgs, Message{Role: "user", Content: strings.Repeat("word ", 4000)})
	}
	msgs = append(msgs, Message{Role: "user", Content: "the question"})

	app.summarizeOldHistory(t.Context(), msgs, 262144, contextRecoveryKeepWhole, nil)

	// maxFoldCalls chunk folds, plus at most one fold-of-folds.
	if stub.Calls() > maxFoldCalls+1 {
		t.Fatalf("made %d fold calls; the cap is %d", stub.Calls(), maxFoldCalls)
	}
	if stub.Calls() == 0 {
		t.Fatal("made no fold calls at all")
	}
}

// A result a later call made stale leaves the history: a file read before it
// was edited, the same read made twice. Fresh reads, other files, and results
// too small to matter stay, and the caller's history is never changed.
func TestStaleToolResultsLeaveTheHistory(t *testing.T) {
	big := strings.Repeat("x", 20000)
	touches := map[string]func(map[string]any) (string, bool){
		"ws": func(a map[string]any) (string, bool) {
			p, _ := a["path"].(string)
			if a["action"] == "edit" {
				return "file|" + p, true
			}
			return "file|" + p + "|cat", false
		},
	}
	call := func(id, action, path string) Message {
		return Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "ws", Args: map[string]any{"action": action, "path": path}}}}
	}
	result := func(id, body string) Message {
		return Message{Role: "user", ToolResults: []ToolResult{{ID: id, Content: body}}}
	}
	orig := []Message{
		call("c1", "cat", "page.html"), result("c1", big), // edited later: stale
		call("c2", "cat", "notes.md"), result("c2", big), // read again later: superseded
		call("c3", "cat", "other.py"), result("c3", big), // untouched since: stays
		call("c4", "edit", "page.html"), result("c4", "edited"),
		call("c5", "cat", "notes.md"), result("c5", big), // the newest read: stays
		call("c6", "cat", "page.html"), result("c6", big), // read after the edit: stays
	}
	msgs := append([]Message(nil), orig...)
	if n := dropSupersededResults(msgs, touches); n < 8000 {
		t.Fatalf("reclaimed %d tokens, want two 20k results' worth", n)
	}
	for i, want := range map[int]string{1: "changed after", 3: "made again later"} {
		if !strings.Contains(msgs[i].ToolResults[0].Content, want) {
			t.Errorf("message %d: %.80q, want it dropped (%s)", i, msgs[i].ToolResults[0].Content, want)
		}
	}
	for _, i := range []int{5, 9, 11} {
		if msgs[i].ToolResults[0].Content != big {
			t.Errorf("message %d was dropped but nothing made it stale", i)
		}
	}
	if orig[1].ToolResults[0].Content != big {
		t.Error("the caller's history was changed")
	}

	// Too little to be worth a cold prefill: nothing changes.
	small := []Message{call("a", "cat", "x"), result("a", strings.Repeat("y", 2000)), call("b", "edit", "x"), result("b", "ok")}
	if n := dropSupersededResults(small, touches); n != 0 || small[1].ToolResults[0].Content == "" || strings.HasPrefix(small[1].ToolResults[0].Content, "[earlier") {
		t.Errorf("a %d-token saving acted", n)
	}
}

// The estimate counts four bytes a token, and the provider's count ran a
// quarter higher on code and logs: a prompt put at 165k was over 208k.
// Every reply's real count corrects it, per configured window, rising fast,
// falling slowly, never below 1 (so a count that leaves cached tokens out
// cannot loosen compaction), never above 2; compaction's window shrinks by
// it. A refusal's stated size counts too.
func TestTheEstimateIsCorrectedByWhatTheProviderCounts(t *testing.T) {
	const w = 204801 // a window no other test uses: the ratios are shared
	if tokenRatio(w) != 1 || calibratedWindow(100000, w) != 100000 {
		t.Fatal("nothing measured is no correction")
	}
	noteTokenRatio(w, "m", 165510, 208401)
	r := tokenRatio(w)
	if r < 1.1 || r > 1.26 {
		t.Fatalf("one measurement moves it most of the way up: %.3f", r)
	}
	if got := calibratedWindow(204800, w); got >= 204800*10/11 {
		t.Errorf("the window shrinks by it: %d", got)
	}
	noteTokenRatio(w, "m", 165510, 208401)
	up := tokenRatio(w)
	noteTokenRatio(w, "m", 100000, 100000)
	if down := tokenRatio(w); down >= up || down < up-0.05 {
		t.Errorf("it falls slowly: %.3f -> %.3f", up, down)
	}
	noteTokenRatio(w, "m", 100000, 10) // a count that leaves cache out
	if tokenRatio(w) < 1 {
		t.Error("never below 1")
	}
	const big = 204802
	for i := 0; i < 20; i++ {
		noteTokenRatio(big, "m", 10000, 90000)
	}
	if tokenRatio(big) > 2 {
		t.Error("never above 2")
	}
	const small = 204803
	noteTokenRatio(small, "m", 500, 2000)
	if tokenRatio(small) != 1 {
		t.Error("a small prompt says too little to learn from")
	}
	err := errors.New("vllm api error (400): This model's maximum context length is 208400 tokens. However, you requested 0 output tokens and your prompt contains at least 208401 input tokens, for a total of at least 208401 tokens.")
	if n := promptTokensInRefusal(err); n != 208401 {
		t.Errorf("the refusal's prompt size: %d", n)
	}
}

// One round that read three whole files put the next past the window before
// it ran. Each result is held to a share of the window as it arrives:
// kept whole in the paged store and read on with read_output when the loop
// has it, its end kept with a note when it does not. The same cap holds on
// every round, because a later turn rebuilds its history with each result
// whole, and it holds still: a capped result is not cut again.
func TestAResultIsHeldToItsShareOfTheWindow(t *testing.T) {
	file := strings.Repeat("line of a large file\n", 12000) // ~250 KB
	capBytes := ingestCapBytes(160000)                      // ~96 KB
	if capBytes < 90000 || capBytes > 100000 {
		t.Fatalf("15%% of the window: %d", capBytes)
	}
	if ingestCapBytes(10000) != ingestFloorBytes || ingestCapBytes(0) != 0 {
		t.Error("floored, and off when the window is unknown")
	}

	paged := []ToolResult{{ID: "a", Content: file}, {ID: "b", Content: "small"}}
	if n := capIngestedResults(paged, ingestCaps{result: capBytes}, true, nil); n != 1 {
		t.Fatalf("capped %d", n)
	}
	if !strings.Contains(paged[0].Content, "output_id=") || len(paged[0].Content) > capBytes+capNoteSlack || paged[1].Content != "small" {
		t.Errorf("a large result arrives as a window with an id to read on: %d bytes", len(paged[0].Content))
	}
	plain := []ToolResult{{ID: "a", Content: file}}
	capIngestedResults(plain, ingestCaps{result: capBytes}, false, nil)
	if !strings.Contains(plain[0].Content, "truncated as it arrived") || !strings.HasSuffix(plain[0].Content, "line of a large file\n") {
		t.Errorf("without read_output its end is kept with a note: %.100s", plain[0].Content)
	}

	stored := []Message{{Role: "user", ToolResults: []ToolResult{{ID: "a", Content: file}}}, {Role: "user", ToolResults: paged}}
	if n := capStoredResults(stored, ingestCaps{result: capBytes}, nil); n != 1 {
		t.Fatalf("a whole stored result is cut, a capped one left: cut %d", n)
	}
	once := stored[0].ToolResults[0].Content
	if capStoredResults(stored, ingestCaps{result: capBytes}, nil) != 0 || stored[0].ToolResults[0].Content != once {
		t.Error("cutting is stable: a cut result is not cut again")
	}

	// compactHistory holds it on every round, even under budget.
	msgs := []Message{{Role: "user", Content: "read these"}, {Role: "user", ToolResults: []ToolResult{{ID: "x", Content: file}}}}
	compactHistory(msgs, "", 1000, 160000, false, nil)
	if len(msgs[1].ToolResults[0].Content) > capBytes+capNoteSlack {
		t.Errorf("a round starts with every result within its share: %d bytes", len(msgs[1].ToolResults[0].Content))
	}
}

// argCall is an assistant message whose one tool call sent body as an
// argument, and the tool's short reply.
func argCall(id, body string) []Message {
	return []Message{
		{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "app_def", Args: map[string]any{"action": "update", "sections": []any{map[string]any{"html": body}}}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: id, Content: "Updated."}}},
	}
}

// Every earlier call goes back to the model with its arguments whole, and on
// an authoring thread that is where the weight is: a page or a file sent as
// one argument. The estimate counted none of it, so a thread far past the
// provider's window read as fitting, and nothing could shrink it. It is
// counted now, and compaction cuts the bulk of older calls' arguments, the
// newest kept whole and the stored turn untouched.
func TestOldToolCallArgumentsAreCountedAndCut(t *testing.T) {
	page := strings.Repeat("<div>row</div>", 4000) // ~56k bytes, ~14k tokens
	var msgs []Message
	for i := 0; i < 6; i++ {
		msgs = append(msgs, argCall(string(rune('a'+i)), page)...)
	}
	before := EstimateMessagesTokens(msgs)
	if before < 6*14000 || before > 6*15000 {
		t.Fatalf("the arguments are counted, as sent (no \\u003c escapes): estimate %d", before)
	}
	if est := estimatePromptTokens(msgs, ""); est < 6*14000 {
		t.Fatalf("the prompt estimate counts them too: %d", est)
	}
	stored := msgs[0].ToolCalls[0].Args // the map the stored turn holds

	compactHistory(msgs, "", 1000, 120000, false, nil)
	// The newest four calls are kept whole; the older two are cut.
	if after := EstimateMessagesTokens(msgs); after > before-2*13000 {
		t.Fatalf("compaction cut the older arguments: %d -> %d", before, after)
	}
	first, _ := msgs[0].ToolCalls[0].Args["sections"].([]any)
	if html, _ := first[0].(map[string]any)["html"].(string); !strings.Contains(html, "elided to fit context") {
		t.Errorf("an old call's page is replaced by a marker: %.80s", html)
	}
	if msgs[0].ToolCalls[0].Name != "app_def" || msgs[0].ToolCalls[0].Args["action"] != "update" {
		t.Error("the call keeps its name and short arguments")
	}
	last := msgs[len(msgs)-2].ToolCalls[0].Args["sections"].([]any)[0].(map[string]any)["html"].(string)
	if last != page {
		t.Error("the newest call is kept whole")
	}
	if s := stored["sections"].([]any)[0].(map[string]any)["html"].(string); s != page {
		t.Error("the stored turn's arguments were changed")
	}
}

// The recovery's last rung cuts old arguments before what was said.
func TestRecoveryCutsArgumentsBeforeText(t *testing.T) {
	page := strings.Repeat("x", 40000)
	msgs := []Message{{Role: "user", Content: strings.Repeat("words ", 200)}}
	for i := 0; i < 4; i++ {
		msgs = append(msgs, argCall(string(rune('a'+i)), page)...)
	}
	elideOldMessageText(msgs, 25000, 2, nil)
	if !strings.Contains(msgs[1].ToolCalls[0].Args["sections"].([]any)[0].(map[string]any)["html"].(string), "elided") {
		t.Error("an old call's argument is cut")
	}
	if strings.Contains(msgs[0].Content, "elided") {
		t.Error("what was said is kept while cutting arguments is enough")
	}
}

// A call's arguments go to the model as written: an HTML page sent as an
// argument is not turned into \u003c escapes, which made it two to three
// times its size on every later round.
func TestToolArgumentsAreSentWithoutHTMLEscapes(t *testing.T) {
	got := toolArgsJSON(map[string]any{"html": "<div class=\"a\">x & y</div>"})
	if strings.Contains(got, "\\u003c") || !strings.Contains(got, "<div") || !strings.Contains(got, "x & y") {
		t.Errorf("got %s", got)
	}
	if toolArgsJSON(nil) != "null" && toolArgsJSON(nil) != "{}" {
		t.Errorf("no arguments: %q", toolArgsJSON(nil))
	}
}

// The newest messages can be the bulk: a few whole files read the round
// before. Every recovery rung spares them, so a retry re-sent most of what
// was refused (25 of 31 messages folded, still 770 KB). The last rung cuts
// the largest bodies anywhere, tool results first, the newest included,
// keeping each one's end with a note, until it fits; what was said is cut
// only when nothing else is left.
func TestRecoveryShrinksTheNewestWhenTheyAreTheBulk(t *testing.T) {
	file := strings.Repeat("line of a large file\n", 12000) // ~250 KB
	ask := "Please look at these and tell me what is wrong. " + strings.Repeat("context ", 1500)
	msgs := []Message{
		{Role: "user", Content: ask},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "a", Name: "read_file"}, {ID: "b", Name: "read_file"}, {ID: "c", Name: "read_file"}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "a", Content: file}, {ID: "b", Content: file}, {ID: "c", Content: file}}},
	}
	budget := 40000
	if EstimateMessagesTokens(msgs) <= budget {
		t.Fatal("the fixture must start over budget")
	}
	if n := shrinkLargestBodies(msgs, budget, nil); n <= 0 {
		t.Fatal("nothing was cut")
	}
	if got := EstimateMessagesTokens(msgs); got > budget {
		t.Fatalf("still over: %d > %d", got, budget)
	}
	for _, tr := range msgs[2].ToolResults {
		if !strings.Contains(tr.Content, "cut to fit context") || !strings.HasSuffix(tr.Content, "line of a large file\n") {
			t.Errorf("each result keeps its end with a note: %.120s", tr.Content)
		}
	}
	if msgs[0].Content != ask {
		t.Error("what was said is kept while cutting results is enough")
	}

	// Nothing left above the floor: it stops rather than loop.
	small := []Message{{Role: "user", Content: "hi"}}
	if n := shrinkLargestBodies(small, 0, nil); n != 0 {
		t.Errorf("nothing to cut, cut %d", n)
	}
}

// A tool call carrying a placeholder compaction left in history is refused
// before it runs: Builder sent "[sent in this earlier call, elided to fit
// context: 2472 characters]" back as an app's notes, which replaced the notes
// with the line. The model is told what it sent and to send the real text.
func TestACallCarryingACompactionPlaceholderIsRefused(t *testing.T) {
	placeholder := elideLongArgs(strings.Repeat("x", elideLongArgMin+1), nil, "").(string)
	ran := 0
	tool := AgentToolDef{
		Tool:    Tool{Name: "save_notes", Description: "Save notes.", Parameters: map[string]ToolParam{"notes": {Type: "string"}}},
		Handler: func(context.Context, map[string]any) (string, error) { ran++; return "saved", nil },
	}
	fake := &FakeLLM{Turns: []FakeTurn{
		{ToolCalls: []ToolCall{{ID: "1", Name: "save_notes", Args: map[string]any{"notes": "Plan:\n" + placeholder}}}},
		{ToolCalls: []ToolCall{{ID: "2", Name: "save_notes", Args: map[string]any{"notes": "the real notes"}}}},
		{Content: "Saved."},
	}}
	app := &AppCore{LLM: fake}
	_, history, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "save the notes"}}, AgentLoopConfig{MaxRounds: 5, Tools: []AgentToolDef{tool}})
	if err != nil {
		t.Fatal(err)
	}
	if ran != 1 {
		t.Fatalf("the tool ran %d times, want once (the call with the real text)", ran)
	}
	var refused string
	for _, m := range history {
		for _, r := range m.ToolResults {
			if r.ID == "1" {
				refused = r.Content
			}
		}
	}
	if !strings.Contains(refused, "Not run") || !strings.Contains(refused, placeholder) {
		t.Errorf("the refusal does not name the placeholder: %q", refused)
	}
	if elisionMarkerIn(map[string]any{"a": []any{"ok", map[string]any{"b": "[earlier tool result elided to fit context: was 9 bytes; re-run]"}}}) == "" {
		t.Error("a placeholder deep in the arguments was not found")
	}
	if elisionMarkerIn(map[string]any{"a": "an ordinary [bracketed] note"}) != "" {
		t.Error("ordinary text was taken for a placeholder")
	}
}

// A call whose argument is nothing but the placeholder for text the run sent
// before runs with that text: the model built it from its history and meant
// "the same script as before". Seen as two refusals in one round (a
// workspace run and a report), each costing a round to resend what gohort
// already had. A placeholder it cannot answer is still refused.
func TestAPlaceholderForTextTheRunSentRunsWithTheText(t *testing.T) {
	script := "#!/bin/sh\n" + strings.Repeat("echo checking the service log\n", 30)
	report := strings.Repeat("Findings: the service restarted at 08:12. ", 20)
	earlier := strings.Repeat("an earlier turn's long body. ", 20)
	twinA, twinB := strings.Repeat("a", 500), strings.Repeat("b", 500)
	ph := func(s string) string { return elideLongArgs(s, nil, "").(string) }
	kept := func(_, _ string) string { return "read it back with recall id=7" }
	var got []map[string]any
	tool := AgentToolDef{
		Tool:    Tool{Name: "run", Description: "Run.", Parameters: map[string]ToolParam{"script": {Type: "string"}, "body": {Type: "string"}}},
		Handler: func(_ context.Context, a map[string]any) (string, error) { got = append(got, a); return "ok", nil },
	}
	fake := &FakeLLM{Turns: []FakeTurn{
		{ToolCalls: []ToolCall{
			{ID: "1", Name: "run", Args: map[string]any{"script": script, "body": report}},
			{ID: "2", Name: "run", Args: map[string]any{"script": twinA}},
			{ID: "3", Name: "run", Args: map[string]any{"script": twinB}},
		}},
		{ToolCalls: []ToolCall{
			// The whole value is the placeholder, with and without the
			// pointer, at the top and nested: run with the text.
			{ID: "4", Name: "run", Args: map[string]any{"script": ph(script), "body": elideLongArgs(report, kept, "run.body").(string)}},
			{ID: "5", Name: "run", Args: map[string]any{"script": "x", "body": []any{" " + ph(earlier) + "\n"}}},
			// Two texts of that length: which one is not known.
			{ID: "6", Name: "run", Args: map[string]any{"script": ph(twinA)}},
			// The placeholder inside other text: refused as before.
			{ID: "7", Name: "run", Args: map[string]any{"script": "set -e\n" + ph(script)}},
		}},
		{Content: "Done."},
	}}
	var diags []string
	in := []Message{
		{Role: "user", Content: "earlier"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "0", Name: "run", Args: map[string]any{"script": earlier}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "0", Content: "ok"}}},
		{Role: "user", Content: "check the service"},
	}
	app := &AppCore{LLM: fake}
	_, history, err := app.RunAgentLoop(context.Background(), in, AgentLoopConfig{MaxRounds: 5, Tools: []AgentToolDef{tool},
		OnDiag: func(kind, _ string) { diags = append(diags, kind) }})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("the tool ran %d times, want 5 (three originals, two restored)", len(got))
	}
	if got[3]["script"] != script || got[3]["body"] != report {
		t.Errorf("the placeholders were not replaced by the text sent before: %.60q / %.60q", got[3]["script"], got[3]["body"])
	}
	if b, _ := got[4]["body"].([]any); len(b) != 1 || b[0] != earlier {
		t.Errorf("a placeholder for an earlier turn's argument, in a list, was not restored: %.60q", got[4]["body"])
	}
	results := map[string]string{}
	for _, m := range history {
		for _, r := range m.ToolResults {
			results[r.ID] = r.Content
		}
	}
	for _, id := range []string{"6", "7"} {
		if !strings.HasPrefix(results[id], "Not run") {
			t.Errorf("call %s ran or was not refused: %q", id, results[id])
		}
	}
	restored := 0
	for _, d := range diags {
		if d == "placeholder-arg-restored" {
			restored++
		}
	}
	if restored != 2 {
		t.Errorf("%d restore breadcrumbs, want 2: %v", restored, diags)
	}
}

// A reply's count is the whole prompt, cached part included: on Anthropic
// InputTokens is only the uncached remainder, and alone it kept the
// correction at its floor however far the estimate ran under.
func TestTheCorrectionCountsTheCachedPrompt(t *testing.T) {
	const w = 204804 // a window no other test uses: the ratios are shared
	noteResponseRatio(w, 160000, &Response{InputTokens: 12, CacheReadTokens: 190000, CacheWriteTokens: 18000})
	if r := tokenRatio(w); r < 1.1 {
		t.Errorf("a cache-hit reply of 208k against an estimate of 160k left the ratio at %.3f", r)
	}
	const quiet = 204805
	noteResponseRatio(quiet, 160000, &Response{})
	noteResponseRatio(quiet, 160000, nil)
	if tokenRatio(quiet) != 1 {
		t.Error("a reply that counted nothing moved the ratio")
	}
}

// A prompt the provider took although it was past the window compaction
// plans for is one normal-level line, saying what made it up: the system
// prompt, the tools and the history, and how far the estimate ran under. A
// model that accepts far more than its configured window never refuses, so
// without this the only sign was a meter reading 310k of 200k.
func TestAPromptPastTheWindowSaysWhatMadeItUp(t *testing.T) {
	lines := captureLog(t)
	lr := &loopRun{cfg: AgentLoopConfig{ContextSize: 204806}, systemPrompt: strings.Repeat("s", 4400),
		history: []Message{{Role: "user", Content: strings.Repeat("h", 8800)}}, round: 7}
	lr.rs.budget, lr.rs.window = 102000, 204000
	lr.noteOverWindow(&Response{Model: "claude-test", InputTokens: 10, CacheReadTokens: 300000, CacheWriteTokens: 10000})
	got := strings.Join(*lines, "\n")
	for _, want := range []string{"round 7: a 310010-token prompt went past the 204806-token window (claude-test",
		"system ~1000", "history ~2000 (1 msgs)", "history budget was 102000 of a 204000 window"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	before := len(*lines)
	lr.noteOverWindow(&Response{InputTokens: 10, CacheReadTokens: 150000})
	lr.cfg.ContextSize = 0
	lr.noteOverWindow(&Response{InputTokens: 10, CacheReadTokens: 900000})
	if len(*lines) != before {
		t.Errorf("a prompt inside the window, or one with no window set, was logged: %v", (*lines)[before:])
	}
}

// --- keeping what compaction drops -------------------------------------------

type keptText struct{ label, text string }

// recordingKeeper keeps what it is given and answers a pointer naming it,
// the same for the same text. The pointer carries a % on purpose: it is
// spliced into format strings, and must arrive as written.
func recordingKeeper(kept *[]keptText) contextKeeper {
	return func(label, text string) string {
		*kept = append(*kept, keptText{label, text})
		return fmt.Sprintf("read it back with recall id=res:%d%%", len(text))
	}
}

// toolRounds is n rounds of fetch_page, each returning body i.
func toolRounds(n int, body func(i int) string) []Message {
	msgs := []Message{{Role: "user", Content: "read the pages"}}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("c%d", i)
		msgs = append(msgs,
			Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "fetch_page", Args: map[string]any{"url": fmt.Sprintf("https://site.example/%d", i)}}}},
			Message{Role: "user", ToolResults: []ToolResult{{ID: id, Content: body(i)}}})
	}
	return msgs
}

// What compaction takes out of the window is offered to the keeper whole,
// first, and the placeholder says how to read it back instead of to re-run
// the tool. Without a keeper the placeholder is as it was.
func TestElidedResultsAreKeptAndPointedAt(t *testing.T) {
	body := func(i int) string { return fmt.Sprintf("page %d: ", i) + strings.Repeat("words ", 2000) }
	var kept []keptText
	msgs := toolRounds(8, body)
	compactHistory(msgs, "system", 0, 4000, false, recordingKeeper(&kept))

	elided := 0
	for _, m := range msgs {
		for _, r := range m.ToolResults {
			if !strings.HasPrefix(r.Content, "[earlier tool result elided to fit context:") {
				continue
			}
			elided++
			want := fmt.Sprintf("read it back with recall id=res:%d%%]", len(body(0)))
			if !strings.HasSuffix(r.Content, want) || strings.Contains(r.Content, "re-run") {
				t.Errorf("placeholder: %q", r.Content)
			}
			if elisionMarkerIn(r.Content) == "" {
				t.Error("a placeholder with a pointer is no longer recognized as one")
			}
		}
	}
	if elided == 0 || len(kept) < elided {
		t.Fatalf("elided %d, kept %d", elided, len(kept))
	}
	if kept[0].label != "the result of fetch_page" || kept[0].text != body(0) {
		t.Errorf("kept first: %q, %d bytes", kept[0].label, len(kept[0].text))
	}

	plain := toolRounds(8, body)
	compactHistory(plain, "system", 0, 4000, false, nil)
	if r := plain[2].ToolResults[0].Content; !strings.Contains(r, "re-run the tool if you still need it]") {
		t.Errorf("without a keeper: %q", r)
	}
	declined := toolRounds(8, body)
	compactHistory(declined, "system", 0, 4000, false, func(string, string) string { return "" })
	if r := declined[2].ToolResults[0].Content; !strings.Contains(r, "re-run the tool if you still need it]") {
		t.Errorf("a keeper that kept nothing: %q", r)
	}
}

// What an old call sent, an old message, and a result cut to its end are
// kept and pointed at too, each labelled by what it was.
func TestEveryCutIsKept(t *testing.T) {
	var kept []keptText
	keep := recordingKeeper(&kept)
	page := strings.Repeat("a page of html ", 100)
	args := elideLongArgs(map[string]any{"path": "notes.md", "content": page}, keep, "write_file").(map[string]any)
	if s, _ := args["content"].(string); !strings.Contains(s, "recall id=res:") || args["path"] != "notes.md" {
		t.Errorf("an elided argument: %v", args)
	}
	if len(kept) != 1 || kept[0].label != "what write_file.content was sent" || kept[0].text != page {
		t.Errorf("kept: %+v", kept)
	}

	kept = nil
	said := strings.Repeat("a long thing the person pasted. ", 100)
	msgs := []Message{{Role: "user", Content: said}, {Role: "assistant", Content: "ok"}, {Role: "user", Content: "next"}}
	elideOldMessageText(msgs, 1, 2, keep)
	if !strings.Contains(msgs[0].Content, "recall id=res:") || len(kept) != 1 || kept[0].label != "an earlier user message" || kept[0].text != said {
		t.Errorf("an elided message: %q, kept %+v", msgs[0].Content, kept)
	}

	kept = nil
	big := strings.Repeat("line of output\n", 3000)
	res := []ToolResult{{ID: "x", Content: big}}
	capIngestedResults(res, ingestCaps{result: 4096}, false, keep)
	if !strings.Contains(res[0].Content, fmt.Sprintf("The whole of it: read it back with recall id=res:%d%%.", len(big))) || len(kept) != 1 {
		t.Errorf("a result cut as it arrived: %q", res[0].Content[:200])
	}
	if strings.Contains(res[0].Content, "%!") {
		t.Error("the pointer broke the note's format")
	}
}

// Each result under its own cap still let one round of eight log reads
// arrive whole together, a 432k-token prompt against a 200k window. A
// round's results share one budget: the small ones stay whole, the largest
// are cut to a common size with an id to read on, and a round cut once is
// not cut again.
func TestARoundsResultsShareOneBudget(t *testing.T) {
	caps := ingestCapsFor(200000)
	if caps.result != 120000 || caps.round != 240000 {
		t.Fatalf("15%% each and 30%% together of a 200k window: %+v", caps)
	}
	if small := ingestCapsFor(10000); small.round != small.result {
		t.Errorf("a round always carries at least one whole result: %+v", small)
	}
	if ingestCapsFor(0) != (ingestCaps{}) {
		t.Error("no cap when the window is unknown")
	}

	log := strings.Repeat("2026-12-03T19:27:33Z worker-7 req=4f1c9a ok\n", 2600) // ~114 KB, under the per-result cap
	round := []ToolResult{{ID: "note", Content: "small"}}
	for i := 0; i < 8; i++ {
		round = append(round, ToolResult{ID: fmt.Sprint(i), Content: log})
	}
	if n := capIngestedResults(round, caps, true, nil); n != 8 {
		t.Fatalf("capped %d of the eight reads", n)
	}
	total := 0
	for _, r := range round {
		total += len(r.Content)
	}
	if total > caps.round+9*capNoteSlack {
		t.Errorf("the round arrived at %d bytes, budget %d", total, caps.round)
	}
	if round[0].Content != "small" {
		t.Error("a small result is kept whole")
	}
	for _, r := range round[1:] {
		if !strings.Contains(r.Content, "output_id=") || len(r.Content) > caps.round/8+capNoteSlack {
			t.Fatalf("each read arrives as an even share with an id to read on: %d bytes", len(r.Content))
		}
	}

	// Rebuilt the next turn with each result whole, the round is held to the
	// same budget, and once held it stays put.
	whole := []ToolResult{{ID: "note", Content: "small"}}
	for i := 0; i < 8; i++ {
		whole = append(whole, ToolResult{ID: fmt.Sprint(i), Content: log})
	}
	msgs := []Message{{Role: "user", ToolResults: whole}}
	if n := capStoredResults(msgs, caps, nil); n != 8 {
		t.Fatalf("cut %d stored results", n)
	}
	held := make([]string, len(whole))
	for i, r := range msgs[0].ToolResults {
		held[i] = r.Content
	}
	if capStoredResults(msgs, caps, nil) != 0 {
		t.Error("a round already held is cut again")
	}
	for i, r := range msgs[0].ToolResults {
		if r.Content != held[i] {
			t.Errorf("result %d shifted on the second pass", i)
		}
	}

	// A round that fits is left alone.
	fits := []ToolResult{{ID: "a", Content: log}, {ID: "b", Content: "small"}}
	if capIngestedResults(fits, caps, true, nil) != 0 || fits[0].Content != log {
		t.Error("a round under its budget was cut")
	}
}

// When recovery folds the conversation into a summary, the messages the
// summary replaces are kept as one transcript, and the summary says so.
func TestASummaryPointsAtWhatItReplaced(t *testing.T) {
	app, _ := withFoldStub(t)
	var kept []keptText
	msgs := []Message{
		{Role: "user", Content: "the order number is 4471-B"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Name: "lookup", Args: map[string]any{"q": "4471-B"}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "1", Content: "shipped Tuesday"}}},
		{Role: "assistant", Content: "it shipped"},
		{Role: "user", Content: "and the refund?"},
	}
	out, ok := app.summarizeOldHistory(t.Context(), msgs, 262144, 1, recordingKeeper(&kept))
	if !ok {
		t.Fatal("nothing was folded")
	}
	if !strings.Contains(out[0].Content, "The messages themselves are kept: read it back with recall id=res:") {
		t.Errorf("summary header: %q", out[0].Content)
	}
	if len(kept) != 1 || kept[0].label != "the conversation before this summary" ||
		!strings.Contains(kept[0].text, "4471-B") || !strings.Contains(kept[0].text, "[assistant called lookup]") || !strings.Contains(kept[0].text, "shipped Tuesday") {
		t.Errorf("kept: %+v", kept)
	}
}

// The loop hands its compaction the host's keeper: a run that overflows
// keeps what it drops and its history points at it.
func TestTheLoopKeepsWhatItDrops(t *testing.T) {
	// Under the cap a result is cut to as it arrives, so it is compaction,
	// not that cap, that takes these out of view.
	bigPage := strings.Repeat("content of a long page ", 800)
	tool := AgentToolDef{
		Tool:    Tool{Name: "fetch_page", Description: "Fetch a page.", Parameters: map[string]ToolParam{"n": {Type: "number"}}},
		Handler: func(context.Context, map[string]any) (string, error) { return bigPage, nil },
	}
	var turns []FakeTurn
	for i := 0; i < 8; i++ {
		turns = append(turns, FakeTurn{ToolCalls: []ToolCall{{ID: fmt.Sprintf("c%d", i), Name: "fetch_page", Args: map[string]any{"n": i}}}})
	}
	turns = append(turns, FakeTurn{Content: "Done."})
	app := &AppCore{LLM: &FakeLLM{Turns: turns}}
	var kept []keptText
	_, history, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "read eight pages"}}, AgentLoopConfig{
		MaxRounds: 12, Tools: []AgentToolDef{tool}, ContextSize: 40000,
		KeepDropped: func(label, text string) string {
			kept = append(kept, keptText{label, text})
			return "read it back with recall id=res:p"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pointed := 0
	for _, m := range history {
		for _, r := range m.ToolResults {
			if strings.HasPrefix(r.Content, "[earlier tool result elided to fit context:") && strings.Contains(r.Content, "recall id=res:p") {
				pointed++
			}
		}
	}
	if len(kept) == 0 || pointed == 0 {
		t.Fatalf("kept %d, pointed %d: the loop did not hand compaction its keeper", len(kept), pointed)
	}
}

// A note is the agent's own record of what a result said: compaction trims
// the result and the long arguments of old calls, never the note, and a fold
// carries every note across word for word, including those an earlier fold
// already carried. A log scan recalled the same trimmed results over and over
// for want of them.
func TestANoteOutlivesTheResultItCameFrom(t *testing.T) {
	note := "node-3 was OOM-killed three times between 02:10 and 02:20; the batch service on node-7 restarted after each. " + strings.Repeat("Detail. ", 40)
	var msgs []Message
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("c%d", i)
		msgs = append(msgs,
			Message{Role: "assistant", ToolCalls: []ToolCall{
				{ID: id, Name: "write_file", Args: map[string]any{"content": strings.Repeat("x", 3000)}},
				{ID: id + "n", Name: noteToolName, Args: map[string]any{"text": fmt.Sprintf("finding %d: %s", i, note)}}}},
			Message{Role: "user", ToolResults: []ToolResult{{ID: id, Content: "ok"}, {ID: id + "n", Content: "Noted."}}})
	}
	elideOldToolArgs(msgs, EstimateMessagesTokens(msgs), 0, 1, nil)
	for i, m := range msgs {
		for _, tc := range m.ToolCalls {
			text, _ := tc.Args["text"].(string)
			if tc.Name == noteToolName && !strings.HasPrefix(text, "finding ") {
				t.Errorf("message %d: a note was trimmed: %q", i, text)
			}
			if tc.Name == "write_file" && i < len(msgs)-2 && strings.HasPrefix(fmt.Sprint(tc.Args["content"]), "xxx") {
				t.Errorf("message %d: an old call's long argument was kept, so the test proves nothing", i)
			}
		}
	}
	shrinkLargestBodies(msgs, 0, nil)
	if got := notesIn(msgs); len(got) != 6 || !strings.Contains(got[5], "OOM-killed") {
		t.Errorf("the last rung of recovery cut the notes: %d left", len(got))
	}

	app, _ := withFoldStub(t)
	earlier := Message{Role: "user", Content: "[Earlier conversation, summarized]\n\n" + carriedNotes([]string{"a note carried from a turn before"})}
	history := append([]Message{earlier}, msgs...)
	history = append(history, Message{Role: "user", Content: "what now?"})
	out, ok := app.summarizeOldHistory(t.Context(), history, 262144, 2, nil)
	if !ok {
		t.Fatal("nothing was folded")
	}
	for _, want := range []string{notesCarriedHeader, "- a note carried from a turn before", "- finding 0: node-3 was OOM-killed", "- finding 4: "} {
		if !strings.Contains(out[0].Content, want) {
			t.Errorf("the fold lost %q:\n%s", want, out[0].Content)
		}
	}
	many := make([]string, 50)
	for i := range many {
		many[i] = fmt.Sprintf("note %d", i)
	}
	block := carriedNotes(many)
	if strings.Contains(block, "- note 9\n") || !strings.Contains(block, "- note 10\n") || !strings.HasSuffix(block, "- note 49") {
		t.Errorf("a fold carries the newest %d notes: %s", notesKeptMax, block)
	}
}

// The turn's evidence carries the conversation's notes, so the judges that
// read it see what the agent found as well as the cut-short excerpts.
func TestTheTurnsEvidenceCarriesTheNotes(t *testing.T) {
	src, err := os.ReadFile("agent_loop.go")
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(string(src), "ev := TurnClaimEvidence{")
	if i < 0 || !strings.Contains(string(src)[i:i+800], "Notes:         notesIn(lr.history),") {
		t.Error("the turn's evidence no longer carries the conversation's notes")
	}
}

// A result large enough to be trimmed in a few rounds ends with a reminder to
// note what is needed from it: agents given the note tool went back with
// recall instead. Only where the agent has the tool, not in a round that
// already noted something, and at most once every noteNudgeEvery rounds.
func TestALargeResultRemindsTheAgentToNote(t *testing.T) {
	big := AgentToolDef{
		Tool: Tool{Name: "read_log", Description: "reads a log", Parameters: map[string]ToolParam{"p": {Type: "string"}}},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			return strings.Repeat("Nov 22 21:41:31 node-3 kernel: line\n", 600), nil
		},
	}
	note := AgentToolDef{
		Tool:    Tool{Name: noteToolName, Description: "note", Parameters: map[string]ToolParam{"text": {Type: "string"}}},
		Handler: func(ctx context.Context, args map[string]any) (string, error) { return "Noted.", nil },
	}
	read := func(id string) FakeTurn {
		return FakeTurn{ToolCalls: []ToolCall{{ID: id, Name: "read_log", Args: map[string]any{"p": id}}}}
	}
	reminded := func(stub *FakeLLM, call int) bool {
		sent := stub.Sent(call)
		for i := len(sent) - 1; i >= 0; i-- {
			for _, r := range sent[i].ToolResults {
				return strings.Contains(r.Content, "write it down with note now")
			}
		}
		return false
	}
	run := func(tools []AgentToolDef, turns ...FakeTurn) *FakeLLM {
		stub := &FakeLLM{Turns: append(turns, FakeTurn{Content: "done", Repeat: true})}
		app := &AppCore{LLM: stub, LeadLLM: stub}
		if _, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "scan the logs"}}, AgentLoopConfig{MaxRounds: 12, Tools: tools}); err != nil {
			t.Fatal(err)
		}
		return stub
	}

	stub := run([]AgentToolDef{big, note}, read("a"), read("b"), read("c"), read("d"))
	got := []bool{reminded(stub, 1), reminded(stub, 2), reminded(stub, 3), reminded(stub, 4)}
	if !got[0] || got[1] || got[2] || !got[3] {
		t.Errorf("reminders after rounds 1-4 = %v, want the first and then not again for %d rounds", got, noteNudgeEvery)
	}
	if stub := run([]AgentToolDef{big}, read("a")); reminded(stub, 1) {
		t.Error("an agent without the note tool was told to use it")
	}
	both := FakeTurn{ToolCalls: []ToolCall{{ID: "a", Name: "read_log", Args: map[string]any{"p": "a"}},
		{ID: "n", Name: noteToolName, Args: map[string]any{"text": "node-3 kernel lines at 21:41"}}}}
	if stub := run([]AgentToolDef{big, note}, both); reminded(stub, 1) {
		t.Error("a round that already noted something was reminded to")
	}
}

// The correction is kept per model under a window, and the window's is the
// largest of them. Kept per window alone, a model whose text runs near four
// bytes a token pulled the number down while a Claude model's prompts ran
// 1.76x the estimate, and compaction planned a 191k prompt that went out at
// 336k.
func TestEachModelKeepsItsOwnCorrection(t *testing.T) {
	const w = 204807 // a window no other test uses: the ratios are shared
	noteTokenRatio(w, "dense", 100000, 176000)
	dense := tokenRatio(w)
	if dense < 1.3 {
		t.Fatalf("one dense measurement: %.3f", dense)
	}
	for i := 0; i < 30; i++ {
		noteTokenRatio(w, "prose", 100000, 100000)
	}
	if got := tokenRatio(w); got != dense {
		t.Errorf("another model's counts moved the window's correction: %.3f -> %.3f", dense, got)
	}
	noteResponseRatio(w, 100000, &Response{Model: "denser", InputTokens: 4, CacheWriteTokens: 199996})
	if tokenRatio(w) <= dense {
		t.Errorf("a model counting higher raises it: %.3f", tokenRatio(w))
	}
	if tokenRatio(w+1) != 1 {
		t.Error("a window's models do not reach another window")
	}
}

// A round still past the window after routine compaction is trimmed before it
// goes out. Routine compaction spares message text, and a model that takes far
// more than its configured window never refuses, so recovery never ran and the
// whole prompt was billed. Trimmed without a summary (no extra model call),
// the newest messages whole, the cut text kept, and a breadcrumb saying so.
func TestAPromptPastTheWindowIsTrimmedBeforeItIsSent(t *testing.T) {
	const w = 40007 // a window no other test uses: the ratios are shared
	var msgs []Message
	for i := 0; i < 20; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, Message{Role: role, Content: fmt.Sprintf("message %d: %s", i, strings.Repeat("a long line of talk ", 400))})
	}
	ask := "and so, what now?"
	msgs = append(msgs, Message{Role: "user", Content: ask})
	stub := &FakeLLM{Turns: []FakeTurn{{Content: "Here is what now."}}}
	app := &AppCore{LLM: stub}
	var kept []keptText
	var diags []string
	_, _, err := app.RunAgentLoop(context.Background(), msgs, AgentLoopConfig{
		MaxRounds: 2, ContextSize: w,
		KeepDropped: func(label, text string) string {
			kept = append(kept, keptText{label, text})
			return "read it back with recall id=res:m"
		},
		OnDiag: func(kind, detail string) { diags = append(diags, kind+": "+detail) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if stub.Calls() != 1 {
		t.Fatalf("%d model calls: the trim must not summarize", stub.Calls())
	}
	sent := stub.Sent(0)
	if stillTooBig(sent, "", 0, w) {
		t.Errorf("the sent prompt is still past the window: ~%d tokens", estimatePromptTokens(sent, ""))
	}
	if last := sent[len(sent)-1]; !strings.HasSuffix(last.Content, ask) { // the loop dates the user's turn
		t.Errorf("the newest message was changed: %q", last.Content)
	}
	elided := 0
	for _, m := range sent {
		if strings.HasPrefix(m.Content, "[earlier message elided to fit context:") && strings.Contains(m.Content, "recall id=res:m") {
			elided++
		}
	}
	if elided == 0 || len(kept) == 0 {
		t.Errorf("elided %d, kept %d: older text is cut and kept", elided, len(kept))
	}
	// The trim's own breadcrumb, then the run's record of what it cut.
	if len(diags) != 2 || !strings.HasPrefix(diags[0], "over-window-trimmed: ") || !strings.HasPrefix(diags[1], "context-cuts: ") {
		t.Errorf("breadcrumbs: %v", diags)
	}

	// Inside the window nothing is touched.
	small := &FakeLLM{Turns: []FakeTurn{{Content: "ok"}}}
	diags = nil
	if _, _, err := (&AppCore{LLM: small}).RunAgentLoop(context.Background(), msgs[len(msgs)-3:], AgentLoopConfig{
		MaxRounds: 2, ContextSize: w, OnDiag: func(kind, detail string) { diags = append(diags, kind) },
	}); err != nil {
		t.Fatal(err)
	}
	got := small.Sent(0)[len(small.Sent(0))-3:]
	for i, m := range got[:2] {
		if m.Content != msgs[len(msgs)-3+i].Content {
			t.Errorf("message %d changed inside the window", i)
		}
	}
	if !strings.HasSuffix(got[2].Content, ask) {
		t.Errorf("the newest message changed inside the window: %q", got[2].Content)
	}
	if len(diags) != 0 {
		t.Errorf("breadcrumbs inside the window: %v", diags)
	}
}

// Trimming before sending keeps the results the turn is working from. It
// first cut every tool result but the newest, as recovery does, so results
// read earlier in the same turn went and the agent recalled them again: a
// recall, the trim, two more recalls six seconds later. Old text goes instead.
func TestTrimmingBeforeSendingKeepsTheTurnsResults(t *testing.T) {
	const w = 40009 // a window no other test uses: the ratios are shared
	var hist []Message
	for i := 0; i < 20; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		hist = append(hist, Message{Role: role, Content: fmt.Sprintf("older talk %d: %s", i, strings.Repeat("words said a while ago ", 360))})
	}
	result := strings.Repeat("a line the turn just read\n", 160) // ~4 KB, well under any cap
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("r%d", i)
		hist = append(hist,
			Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "recall", Args: map[string]any{"query": "q"}}}},
			Message{Role: "user", ToolResults: []ToolResult{{ID: id, Content: result}}})
	}
	lr := &loopRun{cfg: AgentLoopConfig{ContextSize: w}, history: hist, round: 3}
	lr.rs.window = w
	if !stillTooBig(lr.history, "", 0, w) {
		t.Fatal("the fixture must start past the window")
	}
	lr.fitBeforeSending()
	if stillTooBig(lr.history, "", 0, w) {
		t.Errorf("still past the window: ~%d", estimatePromptTokens(lr.history, ""))
	}
	for _, m := range lr.history {
		for _, r := range m.ToolResults {
			if r.Content != result {
				t.Errorf("a result this turn read was cut: %.80s", r.Content)
			}
		}
	}
	if !strings.HasPrefix(lr.history[0].Content, "[earlier message elided to fit context:") {
		t.Errorf("the oldest text goes first: %.80s", lr.history[0].Content)
	}
}

// The trim before sending never cuts the turn's own question. gohort appends
// the recalled notes to the user's message, and a cut that kept only the end
// of the largest message sent the notes without the question: "your message
// came through cut off, I only got recall notes".
func TestTrimmingBeforeSendingNeverCutsTheQuestion(t *testing.T) {
	const w = 30011 // a window no other test uses: the ratios are shared
	ask := "Which of these servers should I retire first?\n\n[Recalled notes]\n" + strings.Repeat("a note recalled for this turn. ", 700)
	lr := &loopRun{cfg: AgentLoopConfig{ContextSize: w}, round: 1, history: []Message{
		{Role: "assistant", Content: strings.Repeat("an earlier long answer. ", 3600)},
		{Role: "user", Content: ask},
	}}
	lr.rs.window = w
	if !stillTooBig(lr.history, "", 0, w) {
		t.Fatal("the fixture must start past the window")
	}
	lr.fitBeforeSending()
	if lr.history[1].Content != ask {
		t.Errorf("the turn's question was cut: %.120q", lr.history[1].Content)
	}
	if !strings.Contains(lr.history[0].Content, "cut to fit context") {
		t.Errorf("the other message was not cut: %.80q", lr.history[0].Content)
	}
}

// A message that has to be cut keeps its start and its end: what was asked
// and what came after it.
func TestAMessageCutKeepsItsStartAndEnd(t *testing.T) {
	body := "THE QUESTION: what failed overnight?\n" + strings.Repeat("filler line in the middle\n", 2000) + "THE NOTES END HERE"
	msgs := []Message{{Role: "user", Content: body}}
	if n := shrinkLargestBodies(msgs, 0, nil); n <= 0 {
		t.Fatal("nothing was cut")
	}
	got := msgs[0].Content
	if !strings.HasPrefix(got, "THE QUESTION") || !strings.HasSuffix(got, "THE NOTES END HERE") || !strings.Contains(got, "its start and end") {
		t.Errorf("the cut: %.100q ... %.60q", got, got[len(got)-60:])
	}
	if len(got) >= len(body) {
		t.Error("nothing was taken out")
	}
}

// When the system prompt and the tools fill the window on their own,
// trimming history cannot help: it is left alone, and the turn is told why
// once, not on every round.
func TestTrimmingIsSkippedWhenTheToolsFillTheWindow(t *testing.T) {
	const w = 30013 // a window no other test uses: the ratios are shared
	ask := "What is on my calendar today?\n\n[Recalled notes]\n" + strings.Repeat("a note. ", 600)
	var tools []Tool
	for i := 0; i < 150; i++ {
		tools = append(tools, Tool{Name: fmt.Sprintf("tool_%d", i), Description: strings.Repeat("does a thing. ", 60)})
	}
	var diags []string
	lr := &loopRun{cfg: AgentLoopConfig{ContextSize: w, OnDiag: func(kind, detail string) { diags = append(diags, kind) }},
		round: 1, toolDefs: tools, history: []Message{{Role: "user", Content: ask}}}
	lr.rs.window = w
	if ToolSchemaTokens(tools) < w {
		t.Fatalf("the fixture's tools must fill the window: %d", ToolSchemaTokens(tools))
	}
	lr.fitBeforeSending()
	if lr.history[0].Content != ask {
		t.Error("history was trimmed although nothing could fit")
	}
	if len(diags) != 1 || diags[0] != "over-window-untrimmable" {
		t.Errorf("breadcrumbs on round 1: %v", diags)
	}
	lr.round = 2
	lr.fitBeforeSending()
	if len(diags) != 1 {
		t.Errorf("told again on round 2: %v", diags)
	}
}

// A run that cut things to fit says so once, on the turn: what it cut, and
// whether the model came back for any of it (a read-back the host names, or a
// repeat of a call whose result was cut). A run that cut nothing says nothing.
func TestARunSaysWhatItCutAndWhetherItWasMissed(t *testing.T) {
	bigPage := strings.Repeat("content of a long page ", 800)
	fetch := AgentToolDef{
		Tool:    Tool{Name: "fetch_page", Description: "Fetch a page.", Parameters: map[string]ToolParam{"n": {Type: "number"}}},
		Handler: func(context.Context, map[string]any) (string, error) { return bigPage, nil },
	}
	recall := AgentToolDef{
		Tool:    Tool{Name: "recall", Description: "Read back.", Parameters: map[string]ToolParam{"id": {Type: "string"}}},
		Handler: func(context.Context, map[string]any) (string, error) { return "the kept text", nil },
	}
	var turns []FakeTurn
	for i := 0; i < 8; i++ {
		turns = append(turns, FakeTurn{ToolCalls: []ToolCall{{ID: fmt.Sprintf("c%d", i), Name: "fetch_page", Args: map[string]any{"n": float64(i)}}}})
	}
	turns = append(turns,
		FakeTurn{ToolCalls: []ToolCall{{ID: "again", Name: "fetch_page", Args: map[string]any{"n": float64(0)}}}},
		FakeTurn{ToolCalls: []ToolCall{{ID: "back", Name: "recall", Args: map[string]any{"id": "res:abc"}}}},
		FakeTurn{Content: "Done."})
	var diags []string
	_, _, err := (&AppCore{LLM: &FakeLLM{Turns: turns}}).RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "read eight pages"}}, AgentLoopConfig{
		MaxRounds: 14, Tools: []AgentToolDef{fetch, recall}, ContextSize: 40000,
		KeepDropped:  func(label, text string) string { return "read it back with recall id=res:p" },
		ReadsBackCut: func(name string, args map[string]any) bool { return name == "recall" },
		OnDiag: func(kind, detail string) {
			if kind == "context-cuts" {
				diags = append(diags, detail)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 1 {
		t.Fatalf("context-cuts breadcrumbs: %v", diags)
	}
	for _, want := range []string{"tool results", "came back for cut text 1 time(s)", "re-ran 1 tool(s)"} {
		if !strings.Contains(diags[0], want) {
			t.Errorf("missing %q in %q", want, diags[0])
		}
	}

	diags = nil
	if _, _, err := (&AppCore{LLM: &FakeLLM{Turns: []FakeTurn{{Content: "Hi."}}}}).RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "hello"}}, AgentLoopConfig{
		MaxRounds: 2, ContextSize: 40000,
		OnDiag: func(kind, detail string) {
			if kind == "context-cuts" {
				diags = append(diags, detail)
			}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if len(diags) != 0 {
		t.Errorf("a run that cut nothing reported: %v", diags)
	}
}

// The room a round holds back for the thinking and the reply is 26k or a
// quarter of the window, whichever is less: a fixed 26k left a 32k window no
// room for any history.
func TestTheReplysRoomScalesWithTheWindow(t *testing.T) {
	for _, c := range []struct{ window, tools, want int }{
		{32000, 0, 8000}, {32000, 4000, 12000}, {131072, 0, genHeadroom}, {200000, 500, genHeadroom + 500}, {0, 7, genHeadroom + 7},
	} {
		if got := roundReserve(c.window, c.tools); got != c.want {
			t.Errorf("roundReserve(%d, %d) = %d, want %d", c.window, c.tools, got, c.want)
		}
	}
}

// smallWindowRun is a round on a 32k-style window: a system prompt and tools
// that, with a fixed 26k reply room, left no room for history, and a long
// conversation before the turn's question.
func smallWindowRun(window int, ask string, diags *[]string) *loopRun {
	var tools []Tool
	for i := 0; i < 20; i++ {
		tools = append(tools, Tool{Name: fmt.Sprintf("tool_%d", i), Description: strings.Repeat("does a thing. ", 60)})
	}
	var hist []Message
	for i := 0; i < 8; i++ {
		hist = append(hist, Message{Role: "user", Content: fmt.Sprintf("question %d", i)},
			Message{Role: "assistant", Content: fmt.Sprintf("answer %d: ", i) + strings.Repeat("a long reply. ", 450)})
	}
	hist = append(hist, Message{Role: "user", Content: ask})
	lr := &loopRun{cfg: AgentLoopConfig{ContextSize: window, OnDiag: func(kind, detail string) { *diags = append(*diags, kind) }},
		round: 1, toolDefs: tools, history: hist, systemPrompt: strings.Repeat("You are a helpful agent. ", 1200)}
	lr.rs.window = window
	return lr
}

// On a small window, where the system prompt, the tools and the reply's room
// once left no room and nothing was trimmed, the conversation is trimmed to
// fit before sending and the turn's question goes out whole.
func TestASmallWindowIsTrimmedBeforeSending(t *testing.T) {
	const w = 23011 // a window no other test uses: the ratios are shared
	ask := "QUESTION START: what did we decide? " + strings.Repeat("detail. ", 200) + "QUESTION END"
	var diags []string
	lr := smallWindowRun(w, ask, &diags)
	sys, tools := EstimateTokens(lr.systemPrompt), ToolSchemaTokens(lr.toolDefs)
	if sys+tools+genHeadroom < w || sys+tools >= w {
		t.Fatalf("the fixture: system %d + tools %d must fit, and not with a fixed reply room", sys, tools)
	}
	if !stillTooBig(lr.history, lr.systemPrompt, tools, w) {
		t.Fatal("the fixture must start past the window")
	}
	lr.fitBeforeSending()
	if got := lr.history[len(lr.history)-1].Content; got != ask {
		t.Errorf("the question was cut: %.80q", got)
	}
	if n := estimatePromptTokens(lr.history, lr.systemPrompt) + tools; n > w {
		t.Errorf("sent ~%d tokens into a %d window", n, w)
	}
	if len(diags) != 1 || diags[0] != "over-window-trimmed" {
		t.Errorf("breadcrumbs: %v", diags)
	}
}

// A question too large for the window with the rest of the prompt is cut
// before sending rather than sent past the window: once, keeping its start
// and end, with a note that gives its real size.
func TestAQuestionLargerThanTheWindowIsCutOnceBeforeSending(t *testing.T) {
	const w = 23017
	paste := "QUESTION START: here is a log\n" + strings.Repeat("2026-12-04 host-a service: request handled, status 200\n", 1600) + "QUESTION END: what failed?"
	var diags []string
	lr := smallWindowRun(w, paste, &diags)
	tools := ToolSchemaTokens(lr.toolDefs)
	lr.fitBeforeSending()
	got := lr.history[len(lr.history)-1].Content
	if !strings.HasPrefix(got, "QUESTION START") || !strings.HasSuffix(got, "QUESTION END: what failed?") {
		t.Errorf("start or end lost: %.60q ... %.60q", got, got[len(got)-60:])
	}
	if strings.Count(got, "[message cut to fit context") != 1 || !strings.Contains(got, fmt.Sprintf("it was %d bytes", len(paste))) {
		t.Errorf("want one note with the real size %d: %q", len(paste), regexpNote.FindAllString(got, -1))
	}
	if n := estimatePromptTokens(lr.history, lr.systemPrompt) + tools; n > w-roundReserve(w, 0)/2 {
		t.Errorf("sent ~%d tokens into a %d window, past half the reply's room", n, w)
	}
	if !containsStr(diags, "over-window-question-cut") {
		t.Errorf("breadcrumbs: %v", diags)
	}
}

var regexpNote = regexp.MustCompile(`\[message cut to fit context: it was \d+ bytes`)

// A body a little past the budget keeps most of itself: a cut takes no more
// than the history is over by, not half of it.
func TestACutTakesOnlyWhatIsOver(t *testing.T) {
	body := strings.Repeat("x", 44000) // ~10000 tokens
	msgs := []Message{{Role: "user", Content: body}}
	budget := EstimateTokens(body) - 1000
	shrinkLargestBodiesSparing(msgs, budget, -1, nil)
	got := len(msgs[0].Content)
	if got < 34000 || got > 40000 {
		t.Errorf("a body ~1000 tokens over was cut to %d of %d bytes", got, len(body))
	}
	if n := EstimateMessagesTokens(msgs); n > budget {
		t.Errorf("still over: %d", n)
	}
}

// A tool result cut more than once is cut from what it was, so its one note
// gives its real size, not the size of the cut before.
func TestAToolResultCutTwiceNamesItsRealSize(t *testing.T) {
	result := strings.Repeat("row of the result\n", 4000) // 72000 bytes
	msgs := []Message{
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: "read_log"}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "c1", Content: result}}},
	}
	shrinkLargestBodiesSparing(msgs, 2000, -1, nil)
	got := msgs[1].ToolResults[0].Content
	if strings.Count(got, "[tool result cut to fit context") != 1 || !strings.Contains(got, fmt.Sprintf("it was %d bytes", len(result))) {
		t.Errorf("want one note with the real size %d: %.160q", len(result), got)
	}
	if n := EstimateMessagesTokens(msgs); n > 2000 {
		t.Errorf("still over: %d", n)
	}
}

// A question that fits once the rest of the conversation's text is gone goes
// out whole: the earlier messages, the newest included, give way first.
func TestAQuestionThatFitsAloneIsKeptWhole(t *testing.T) {
	const w = 23021
	var diags []string
	lr := smallWindowRun(w, "", &diags)
	tools := ToolSchemaTokens(lr.toolDefs)
	// A paste that fits beside the system prompt, the tools and half the
	// reply's room, with room for the notes the other messages leave.
	paste := logPaste(w - roundReserve(w, 0)/2 - EstimateTokens(lr.systemPrompt) - tools - 600)
	lr.history[len(lr.history)-1].Content = paste
	if EstimateTokens(lr.systemPrompt)+tools+EstimateTokens(paste) > w-roundReserve(w, 0)/2 {
		t.Fatal("the fixture: the question must fit beside the system prompt, the tools and half the reply's room")
	}
	lr.fitBeforeSending()
	if got := lr.history[len(lr.history)-1].Content; got != paste {
		t.Errorf("the question was cut: %.80q", got)
	}
	if n := estimatePromptTokens(lr.history, lr.systemPrompt) + tools; n > w {
		t.Errorf("sent ~%d tokens into a %d window", n, w)
	}
}

// A question that fits the window but leaves the reply less than half its
// room is cut, once, to leave that room: a prompt 1.5k tokens from the wall
// gives a thinking model nothing to reply with.
func TestAQuestionThatLeavesTheReplyTooLittleRoomIsCut(t *testing.T) {
	const w = 23027
	var diags []string
	lr := smallWindowRun(w, "", &diags)
	tools := ToolSchemaTokens(lr.toolDefs)
	// A paste that fits the window but leaves the reply under half its room.
	paste := logPaste((w+w-roundReserve(w, 0)/2)/2 - EstimateTokens(lr.systemPrompt) - tools)
	lr.history[len(lr.history)-1].Content = paste
	whole := EstimateTokens(lr.systemPrompt) + tools + EstimateTokens(paste)
	if wall := w - roundReserve(w, 0)/2; whole <= wall || whole > w {
		t.Fatalf("the fixture: system, tools and question (%d) must fit the window %d but not leave half the reply's room (%d)", whole, w, wall)
	}
	lr.fitBeforeSending()
	got := lr.history[len(lr.history)-1].Content
	if got == paste || !strings.HasPrefix(got, "QUESTION START") || !strings.HasSuffix(got, "QUESTION END: what failed?") {
		t.Errorf("want the question cut, start and end kept: %.60q ... %.40q", got, got[len(got)-40:])
	}
	n := estimatePromptTokens(lr.history, lr.systemPrompt) + tools
	if n > w-roundReserve(w, 0)/2 {
		t.Errorf("sent ~%d tokens, past half the reply's room in a %d window", n, w)
	}
	// It loses only what it must: cut to the half-room line, not to the
	// whole reply's room.
	if n <= w-roundReserve(w, 0) {
		t.Errorf("sent ~%d tokens: the question was cut past the half-room line (%d)", n, w-roundReserve(w, 0)/2)
	}
}

// A body cut in one round and again in the next keeps the size it had before
// any cut in its note: the next round works from the cut text, and its note
// said "it was 42389 bytes" of a 90k paste.
func TestABodyCutAgainNextRoundKeepsItsFirstSize(t *testing.T) {
	paste := "THE QUESTION START\n" + strings.Repeat("2026-12-04 host-a service: request handled, status 200\n", 1600) + "THE QUESTION END"
	msgs := []Message{{Role: "user", Content: paste}}
	shrinkLargestBodiesSparing(msgs, 10000, -1, nil) // round 1
	shrinkLargestBodiesSparing(msgs, 3000, -1, nil)  // round 2, from the cut text
	got := msgs[0].Content
	if !strings.Contains(got, fmt.Sprintf("it was %d bytes", len(paste))) || strings.Count(got, "[message cut to fit context") != 1 {
		t.Errorf("want one note giving %d bytes: %q", len(paste), regexpNote.FindAllString(got, -1))
	}
	if !strings.HasPrefix(got, "THE QUESTION START") || !strings.HasSuffix(got, "THE QUESTION END") {
		t.Error("the start or end was lost")
	}

	result := strings.Repeat("row of the result\n", 4000)
	trs := []Message{
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: "read_log"}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "c1", Content: result}}},
	}
	shrinkLargestBodiesSparing(trs, 8000, -1, nil)
	shrinkLargestBodiesSparing(trs, 2000, -1, nil)
	if got := trs[1].ToolResults[0].Content; !strings.Contains(got, fmt.Sprintf("it was %d bytes", len(result))) {
		t.Errorf("the tool result's note lost its first size: %.120q", got)
	}
}

// The estimate holds within a quarter of a real tokenizer across content,
// numbers and punctuation included. The counts are Qwen4's (vLLM /tokenize,
// 2026-12-04), which makes every digit a token: len/4 read the log at half
// its size and the numbers at a quarter.
func TestTheEstimateHoldsAcrossContent(t *testing.T) {
	var csv, js strings.Builder
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&csv, "%d,%d.%02d,%d,2026-11-%02d,%d\n", i, i*37%1000, i%100, i*7919%100000, i%28+1, i*13)
	}
	js.WriteString("[")
	for i := 0; i < 40; i++ {
		if i > 0 {
			js.WriteString(", ")
		}
		price := strconv.FormatFloat(float64(i)*1.25, 'f', -1, 64)
		if !strings.Contains(price, ".") {
			price += ".0" // as the measured sample (Python's json) wrote it
		}
		fmt.Fprintf(&js, `{"id": %d, "name": "item %d", "tags": ["a", "b"], "price": %s, "ok": true}`, i, i, price)
	}
	js.WriteString("]")
	for _, c := range []struct {
		name, text string
		qwen4      int
	}{
		{"prose", strings.Repeat("The fold summarizes the older part of a conversation so it can stay in view as a short account, while the newest messages are kept as they were written. ", 20), 621},
		{"log", strings.Repeat("2026-12-04T10:00:00Z host-a service[123]: request handled in 12ms, status 200, path /api/items?page=7 bytes=5120\n", 20), 1120},
		{"numbers", csv.String(), 1822},
		{"json", js.String(), 1553},
		{"code", strings.Repeat("func (c *client) Do(ctx context.Context, req *Request) (*Response, error) {\n\tif err := c.check(req); err != nil {\n\t\treturn nil, fmt.Errorf(\"do: %w\", err)\n\t}\n\treturn c.send(ctx, req)\n}\n", 15), 930},
	} {
		got := EstimateTokens(c.text)
		if r := float64(c.qwen4) / float64(got); r < 0.8 || r > 1.25 {
			t.Errorf("%s: estimate %d against %d real (%.2fx); len/4 gave %d", c.name, got, c.qwen4, r, len(c.text)/4)
		}
	}
}

// logPaste is a pasted log of about tokens estimated tokens, its question
// at both ends.
func logPaste(tokens int) string {
	const line = "2026-12-04 host-a service: request handled, status 200\n"
	head, tail := "QUESTION START: here is a log\n", "QUESTION END: what failed?"
	n := (tokens - EstimateTokens(head+tail)) * 100 / EstimateTokens(strings.Repeat(line, 100))
	if n < 1 {
		n = 1
	}
	return head + strings.Repeat(line, n) + tail
}

// A log a little past the budget loses only what it is over by: the cut is
// sized at the log's own bytes a token (near 2.6, a token a digit), not the
// 4 of prose, which took half again as much as it needed.
func TestALogCutTakesOnlyWhatIsOver(t *testing.T) {
	body := logPaste(10000)
	msgs := []Message{{Role: "user", Content: body}}
	budget := EstimateTokens(body) - 1000
	shrinkLargestBodiesSparing(msgs, budget, -1, nil)
	perToken := float64(len(body)) / float64(EstimateTokens(body))
	want := len(body) - int(1000*perToken) - 512
	if got := len(msgs[0].Content); got < want-600 {
		t.Errorf("a log ~1000 tokens over kept %d of %d bytes, want about %d", got, len(body), want)
	}
	if n := EstimateMessagesTokens(msgs); n > budget {
		t.Errorf("still over: %d of %d", n, budget)
	}
}

// With files attached, a turn's question stays whole through a long turn. Two
// things lost it: a round's pacing note, taken for the question, left the
// question unspared, and once the window was tight the whole message, files'
// previews and question together, was elided. The previews go first now
// (each file is whole in the workspace), and the question is spared past the
// loop's own notes.
func TestTheQuestionWithFilesAttachedSurvivesALongTurn(t *testing.T) {
	const w = 30029 // a window no other test uses: the ratios are shared
	words := "Checkout has been failing since this afternoon. What broke, and why?"
	ask := attachedMessage(words)
	ask = strings.Replace(ask, strings.Repeat("host-7 cron: rotate-logs\n", 400), strings.Repeat("host-7 cron: rotate-logs\n", 3000), 1)
	pacing := "[Round 10/18: 8 rounds left before this turn ends. Pace accordingly.]"
	hist := []Message{{Role: "user", Content: ask}}
	result := strings.Repeat("a line the turn read\n", 300)
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("r%d", i)
		hist = append(hist,
			Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "workspace", Args: map[string]any{"action": "grep"}}}},
			Message{Role: "user", ToolResults: []ToolResult{{ID: id, Content: result}}})
	}
	hist = append(hist, Message{Role: "user", Content: pacing})
	lr := &loopRun{cfg: AgentLoopConfig{ContextSize: w}, history: hist, round: 10, loopNotes: map[string]bool{pacing: true}}
	lr.rs.window = w
	if !stillTooBig(lr.history, "", 0, w) {
		t.Fatal("the fixture must start past the window")
	}
	lr.fitBeforeSending()
	q := lr.history[0].Content
	for _, want := range []string{words, `".attachments/api_1.txt"`, `".attachments/host_3.txt"`} {
		if !strings.Contains(q, want) {
			t.Errorf("the question lost %s: %.200s", want, q)
		}
	}
	if strings.Contains(q, "rotate-logs") {
		t.Error("the files' previews were kept while the window was tight")
	}
	if lr.history[len(lr.history)-1].Content != pacing {
		t.Error("the round's note changed")
	}
}

// Late in a turn, the person's question is spared past the round's notes: a
// pacing note taken for the question left the question to be elided by the
// trim before sending, while it was still what the turn answered.
func TestTheQuestionIsSparedPastTheRoundsNotes(t *testing.T) {
	const w = 30047 // a window no other test uses: the ratios are shared
	ask := "Go through these records and tell me which accounts look wrong: " + strings.Repeat("account detail the person pasted. ", 300)
	pacing := "[Round 10/18: 8 rounds left before this turn ends.]"
	hist := []Message{{Role: "user", Content: ask}}
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("r%d", i)
		hist = append(hist,
			Message{Role: "assistant", Content: strings.Repeat("what this round found. ", 200), ToolCalls: []ToolCall{{ID: id, Name: "lookup"}}},
			Message{Role: "user", ToolResults: []ToolResult{{ID: id, Content: strings.Repeat("a record\n", 900)}}})
	}
	hist = append(hist, Message{Role: "user", Content: pacing})
	lr := &loopRun{cfg: AgentLoopConfig{ContextSize: w}, history: hist, round: 10, loopNotes: map[string]bool{pacing: true}}
	lr.rs.window = w
	if !stillTooBig(lr.history, "", 0, w) {
		t.Fatal("the fixture must start past the window")
	}
	lr.fitBeforeSending()
	if lr.history[0].Content != ask {
		t.Errorf("the turn's question was cut: %.120s", lr.history[0].Content)
	}
}

// attachedMessage is a person's message as gohort stores it: one block per
// attached file, then their own words. Each file's whole text is in the
// workspace at the path its block names.
func attachedMessage(words string) string {
	inline := "## Attached document: host.log\n\n" + media.AttachmentSavedNote(".attachments/host_3.txt") + "\n\n" +
		strings.Repeat("host-7 cron: rotate-logs\n", 400) + "\n\n---\n\n"
	spilled := "## Attached document: api.log\n\n[Document text is 1323936 characters: too large to inline. Full extracted text saved to workspace as \".attachments/api_1.txt\".]\n" +
		"\n--- first 4000 characters ---\n" + strings.Repeat("gateway 200\n", 300) + "\n\n--- last 2000 characters ---\n" + strings.Repeat("gateway 504\n", 150) +
		"\n--- query the rest with these workspace actions ---\n  workspace(action=\"grep\", path=\".attachments/api_1.txt\", pattern=\"...\")\n\n---\n\n"
	return spilled + inline + words
}

// The question a turn answers is found past the notes the loop adds to the
// history, so a round's pacing note does not take its place.
func TestTheTurnsQuestionIsNotARoundNote(t *testing.T) {
	pacing := "[Round 10/18: 8 rounds left before this turn ends.]"
	msgs := []Message{
		{Role: "user", Content: "What broke?"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Name: "workspace"}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "1", Content: "lines"}}},
		{Role: "user", Content: frameworkNoticeTag + "Halfway checkpoint."},
		{Role: "user", Content: pacing},
	}
	if got := turnAskSkipping(msgs, map[string]bool{pacing: true}); got != 0 {
		t.Errorf("the turn's question is message %d, want 0", got)
	}
	msgs = append(msgs, Message{Role: "user", Content: "Also check the host log."})
	if got := turnAskSkipping(msgs, map[string]bool{pacing: true}); got != 5 {
		t.Errorf("the person's own note sent mid-turn is the question, got %d", got)
	}
}

// A note a round starts with is the loop's own, and is never the turn's
// question.
func TestARoundsNoteIsTheLoopsOwn(t *testing.T) {
	lr := &loopRun{history: []Message{{Role: "user", Content: "What broke?"}}}
	lr.addRoundNotes([]Message{{Role: "user", Content: "[Round 10/18: 8 rounds left.]"}})
	if len(lr.history) != 2 || lr.turnAsk() != 0 {
		t.Errorf("history %d messages, the question at %d", len(lr.history), lr.turnAsk())
	}
	lr.addRoundNotes(nil)
	if len(lr.history) != 2 {
		t.Error("no notes added something")
	}
}

// What the loop adds to a system prompt can be counted before the loop runs:
// an app fitting its catalog to the window left it out and read Chat's fixed
// part 12 KB under what was sent.
func TestTheLoopsClausesCanBeCountedAhead(t *testing.T) {
	web := []AgentToolDef{{Tool: Tool{Name: "web_search"}}}
	got := AgentLoopConfig{SystemPrompt: "the app's own prompt"}.PromptClauses(web)
	for _, want := range []string{prompts.GroundingClause(), prompts.ActionsClause(), prompts.VolatileFactsClause(true)} {
		if want == "" || !strings.Contains(got, want) {
			t.Errorf("the clauses for a tool-using run lack %.60q", want)
		}
	}
	lr := &loopRun{cfg: AgentLoopConfig{SystemPrompt: ""}, tools: web}
	lr.setupPrompt()
	if lr.systemPrompt != got {
		t.Error("the count differs from what the loop adds")
	}
}

// Once a round is in, evidence lines move from the result into the call,
// where compaction leaves them alone and a fold carries them, as it does a
// note's text. A failed call keeps nothing.
func TestEvidenceMovesIntoItsCall(t *testing.T) {
	lines := "[evidence] app.log line 42 (why: the OOM kill)\n42: ERROR OOM killer invoked for pid 4411"
	lr := &loopRun{history: []Message{
		{Role: "user", Content: "scan the logs"},
		{Role: "assistant", ToolCalls: []ToolCall{
			{ID: "1", Name: evidenceToolName, Args: map[string]any{"path": "app.log", "lines": "42", "why": "the OOM kill"}},
			{ID: "2", Name: evidenceToolName, Args: map[string]any{"quote": "nope", "why": "w"}},
			{ID: "3", Name: "workspace", Args: map[string]any{"action": "grep"}},
		}},
		{Role: "user", ToolResults: []ToolResult{
			{ID: "1", Content: lines},
			{ID: "2", Content: "that passage is not in any tool result", IsError: true},
			{ID: "3", Content: "42:ERROR OOM killer invoked for pid 4411"},
		}},
	}}
	lr.keepEvidence()
	calls, results := lr.history[1].ToolCalls, lr.history[2].ToolResults
	if calls[0].Args[evidenceKeptArg] != lines || results[0].Content != evidenceKeptReply {
		t.Errorf("the lines did not move into the call: %v / %q", calls[0].Args, results[0].Content)
	}
	if _, ok := calls[1].Args[evidenceKeptArg]; ok || results[1].Content == evidenceKeptReply {
		t.Error("a failed evidence call kept something")
	}
	if results[2].Content != "42:ERROR OOM killer invoked for pid 4411" {
		t.Error("another tool's result was touched")
	}
	// Carried across a fold with its lines, and read back the same.
	notes := notesIn(lr.history)
	if len(notes) != 1 || notes[0] != lines {
		t.Fatalf("notesIn = %q", notes)
	}
	if back := notesIn([]Message{{Role: "user", Content: carriedNotes(notes)}}); len(back) != 1 || back[0] != lines {
		t.Errorf("a carried block did not read back as it went in: %q", back)
	}
	// And compaction does not elide it, however long.
	lr.history[1].ToolCalls[0].Args[evidenceKeptArg] = lines + strings.Repeat("\n43: ERROR more of the trace", 300)
	lr.history[1].ToolCalls[2].Args["pattern"] = strings.Repeat("x", 9000)
	before := lr.history[1].ToolCalls[0].Args[evidenceKeptArg]
	if elideOldToolArgs(lr.history, 1<<20, 1, 0, nil) == 0 {
		t.Fatal("nothing was elided, so the check below shows nothing")
	}
	if lr.history[1].ToolCalls[0].Args[evidenceKeptArg] != before {
		t.Error("compaction trimmed evidence")
	}
}

// Once a conversation has evidence, a reply's quotes are held to what the
// agent kept or read; one found nowhere is flagged to the person, once.
func TestAQuoteFoundNowhereIsFlagged(t *testing.T) {
	var flags []string
	lr := &loopRun{cfg: AgentLoopConfig{OnDiag: func(kind, detail string) { flags = append(flags, kind+": "+detail) }}}
	lr.history = []Message{
		{Role: "user", Content: "why did it restart?"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Name: "workspace"}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "1", Content: "88412:FATAL remaining connection slots are reserved"}}},
	}
	reply := "It ran out of connections:\n```\nFATAL remaining connection slots are reserved\n```\nthen:\n> OOM killer invoked for pid 9999"
	lr.flagUnsupportedQuotes(reply)
	if len(flags) != 0 {
		t.Fatalf("a conversation with no evidence was held to it: %v", flags)
	}
	lr.history = append(lr.history,
		Message{Role: "assistant", ToolCalls: []ToolCall{{ID: "2", Name: evidenceToolName, Args: map[string]any{evidenceKeptArg: "[evidence] db.log line 88412 (why: w)\n88412: FATAL remaining connection slots are reserved"}}}})
	lr.flagUnsupportedQuotes(reply)
	if len(flags) != 1 || !strings.Contains(flags[0], "evidence_unsupported") || !strings.Contains(flags[0], `"OOM killer invoked for pid 9999"`) || strings.Contains(flags[0], "connection slots") {
		t.Fatalf("flags = %v", flags)
	}
	lr.flagUnsupportedQuotes(reply)
	if len(flags) != 1 {
		t.Error("flagged twice in one turn")
	}
	// Rewrapped, it still matches.
	if q := (&loopRun{history: lr.history}).unsupportedQuotes("```\nFATAL remaining connection\n```\n> FATAL remaining   connection slots are reserved"); len(q) != 0 {
		t.Errorf("a quote that matches but for whitespace was flagged: %q", q)
	}
}

// A quoted line is found with the location an agent writes in front of it
// ("syslog:12037") and across a cut marked "...": in the trial, 37 real
// lines were flagged for their prefix. A reworded line is still flagged.
func TestAQuoteWithItsLocationOrACutIsFound(t *testing.T) {
	line := "Dec  6 02:13:00 db-01 CRON[28817]: (postgres) CMD (/opt/backup/run-dump.sh --full --target /var/lib/postgresql/dumps)"
	lr := &loopRun{history: []Message{
		{Role: "user", Content: "what happened?"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Name: "workspace"}, {ID: "2", Name: evidenceToolName, Args: map[string]any{evidenceKeptArg: "[evidence] syslog line 12037 (why: w)\n12037: " + line}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "1", Content: "12037:" + line + "\n14515:Dec  6 02:40:00 db-01 diskmon[1022]: <warning> /var/lib/postgresql (/dev/nvme1n1p1) 100% used, 0.0 GiB free"}}},
	}}
	reply := "```\nsyslog:12037  " + line + "\n" +
		"syslog:14515  Dec  6 02:40:00 db-01 diskmon[1022]: <warning> /var/lib/postgresql ... 100% used, 0.0 GiB free\n" +
		"syslog:14515  02:40:00 db-01 diskmon <warning> 100% used, 0.0 GiB free\n```"
	bad := lr.unsupportedQuotes(reply)
	if len(bad) != 1 || !strings.Contains(bad[0], "02:40:00 db-01 diskmon <warning>") {
		t.Errorf("want only the reworded line flagged, got %q", bad)
	}
}

// Many small results that together fill the history get one reminder, before
// trimming starts. In a 32k trial a dozen shell greps under 4k each never
// tripped the large-result reminder; the history was trimmed five times and
// the agent kept nothing, losing two findings it had read.
func TestManySmallResultsRemindOnceBeforeTrimming(t *testing.T) {
	small := AgentToolDef{
		Tool: Tool{Name: "grep_log", Description: "greps a log", Parameters: map[string]ToolParam{"p": {Type: "string"}}},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			return strings.Repeat("Dec  6 02:41:07 db-01 postgres: PANIC no space\n", 40), nil
		},
	}
	note := AgentToolDef{
		Tool:    Tool{Name: noteToolName, Description: "note", Parameters: map[string]ToolParam{"text": {Type: "string"}}},
		Handler: func(ctx context.Context, args map[string]any) (string, error) { return "Noted.", nil },
	}
	const said = "are about to be trimmed"
	run := func(window int, tools []AgentToolDef) (*FakeLLM, int) {
		var turns []FakeTurn
		for i := 0; i < 12; i++ {
			id := fmt.Sprintf("g%d", i)
			turns = append(turns, FakeTurn{ToolCalls: []ToolCall{{ID: id, Name: "grep_log", Args: map[string]any{"p": id}}}})
		}
		stub := &FakeLLM{Turns: append(turns, FakeTurn{Content: "done", Repeat: true})}
		app := &AppCore{LLM: stub, LeadLLM: stub}
		if _, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "find the outage"}}, AgentLoopConfig{MaxRounds: 14, Tools: tools, ContextSize: window}); err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, m := range stub.Sent(stub.Calls() - 1) {
			for _, r := range m.ToolResults {
				n += strings.Count(r.Content, said)
			}
		}
		return stub, n
	}
	// Trimmed only to the budget, so the result the reminder rides on is
	// still whole at the end. Trimmed deeper (the default), it is cut to a
	// note by then, and the fake's recorded calls share the run's messages,
	// so no call would still show it.
	withCacheSetting(t, map[string]float64{"tune_agent_loop_trim_to_pct": 100})
	if _, n := run(12000, []AgentToolDef{small, note}); n != 1 {
		t.Errorf("the reminder before trimming was given %d times, want once", n)
	}
	if _, n := run(0, []AgentToolDef{small, note}); n != 0 {
		t.Errorf("with no window to fill the reminder was given %d times", n)
	}
	if _, n := run(12000, []AgentToolDef{small}); n != 0 {
		t.Error("an agent without the note tool was told to use it")
	}
}

// A turn that cut results to fit is held to what it read, evidence or not: an
// agent whose reads were trimmed quotes from memory. In a 32k trial it quoted
// a Postgres PANIC with a made-up PID and file name. The full output of the
// cut result still counts as read.
func TestATrimmedTurnsQuotesAreChecked(t *testing.T) {
	var flags []string
	read := "35274:2026-12-06 02:41:07.412 UTC [4711] PANIC:  could not write to file \"pg_wal/xlogtemp.4711\": No space left on device"
	lr := &loopRun{cfg: AgentLoopConfig{OnDiag: func(kind, detail string) { flags = append(flags, detail) }}}
	lr.history = []Message{
		{Role: "user", Content: "what failed?"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Name: "workspace"}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "1", Content: "[earlier tool result elided to fit the context]"}}},
	}
	lr.turnToolOutputs = []string{read}
	reply := "```\n2026-12-06 02:41:07.412 UTC [4711] PANIC:  could not write to file \"pg_wal/xlogtemp.4711\": No space left on device\n" +
		"2026-12-06 02:41:07.315 UTC LOG:  could not open file \"pg_wal/xlogtemp.2601\": No space left on device\n```"
	lr.flagUnsupportedQuotes(reply)
	if len(flags) != 1 || !strings.Contains(flags[0], "xlogtemp.2601") || strings.Contains(flags[0], "[4711]") {
		t.Fatalf("flags = %v", flags)
	}
	untrimmed := &loopRun{history: []Message{{Role: "user", Content: "what failed?"}}, turnToolOutputs: []string{read}}
	if q := untrimmed.unsupportedQuotes(reply); len(q) != 0 {
		t.Errorf("a turn that cut nothing and kept no evidence was checked: %q", q)
	}
}

// A location written as code says where lines are and quotes nothing: in the
// 32k trial six of fourteen flags were "logs/syslog:13106, 13580" and the like.
func TestALocationInCodeIsNotAQuote(t *testing.T) {
	reply := "```\nlogs/syslog:13106, 13580, 14030\nlogs/db-01-postgresql.log:35274-35278\n:35279-35290\nFATAL: made up for this test\n```"
	got := replyQuotes(reply)
	if len(got) != 1 || got[0] != "FATAL: made up for this test" {
		t.Errorf("quotes = %q, want only the quoted line", got)
	}
}

// With evidence at hand the reminder sends lines to be quoted to evidence: in
// the 32k trial an agent told "note, or evidence" wrote four notes and then
// quoted five diskmon lines from memory with the numbers wrong.
func TestTheTrimReminderSendsQuotesToEvidence(t *testing.T) {
	lr := &loopRun{handlers: map[string]ToolHandlerFunc{noteToolName: nil, evidenceToolName: nil}}
	lr.rs.budget = 100
	lr.history = []Message{{Role: "user", Content: strings.Repeat("diskmon 75% used ", 200)}}
	lr.rs.results = []ToolResult{{ID: "1", Content: "ok"}}
	lr.nudgeBeforeTrim()
	if got := lr.rs.results[0].Content; !strings.Contains(got, "keep every line you will quote with evidence") {
		t.Errorf("the reminder does not send quotes to evidence:\n%s", got)
	}
}

// A reply quoting a line the agent never read goes back once to be re-read;
// the corrected reply goes out without the flag. In the 32k trials the person
// was only told afterwards that 3 to 6 quoted lines might be made up.
func TestAQuoteNeverReadIsSentBackOnce(t *testing.T) {
	real := "2026-12-06 02:41:07.412 UTC [4711] PANIC:  could not write to file \"pg_wal/xlogtemp.4711\": No space left on device"
	made := "2026-12-06 02:41:07.315 UTC [2601] LOG:  could not open file \"pg_wal/xlogtemp.2601\": No space left on device"
	grep := AgentToolDef{
		Tool: Tool{Name: "grep_log", Description: "greps a log", Parameters: map[string]ToolParam{"p": {Type: "string"}}},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			return strings.Repeat("35274:"+real+"\n", 30), nil
		},
	}
	run := func(replies ...string) (*Response, *FakeLLM, []string) {
		var turns []FakeTurn
		for i := 0; i < 10; i++ {
			id := fmt.Sprintf("g%d", i)
			turns = append(turns, FakeTurn{ToolCalls: []ToolCall{{ID: id, Name: "grep_log", Args: map[string]any{"p": id}}}})
		}
		for i, r := range replies {
			turns = append(turns, FakeTurn{Content: r, Repeat: i == len(replies)-1})
		}
		stub := &FakeLLM{Turns: turns}
		var diags []string
		app := &AppCore{LLM: stub, LeadLLM: stub}
		resp, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "what failed first?"}}, AgentLoopConfig{
			MaxRounds: 16, Tools: []AgentToolDef{grep}, ContextSize: 12000,
			OnDiag: func(kind, detail string) { diags = append(diags, kind) },
		})
		if err != nil {
			t.Fatal(err)
		}
		return resp, stub, diags
	}
	resp, stub, diags := run("It crashed:\n```\n"+made+"\n```", "It crashed:\n```\n"+real+"\n```")
	if resp == nil || !strings.Contains(resp.Content, "[4711]") {
		t.Fatalf("the corrected reply did not go out: %+v", resp)
	}
	told := false
	for _, m := range stub.Sent(stub.Calls() - 1) {
		told = told || (strings.Contains(m.Content, "xlogtemp.2601") && strings.Contains(m.Content, "quote it exactly as it is"))
	}
	if !told {
		t.Error("the model was not sent the line to re-read")
	}
	if strings.Contains(strings.Join(diags, ","), "evidence_unsupported") || !strings.Contains(strings.Join(diags, ","), "unread-quote-corrected") {
		t.Errorf("diags = %v, want the send-back and no flag", diags)
	}
	// Too late in the turn to read anything again: not sent back, flagged.
	{
		var turns []FakeTurn
		for i := 0; i < 10; i++ {
			id := fmt.Sprintf("g%d", i)
			turns = append(turns, FakeTurn{ToolCalls: []ToolCall{{ID: id, Name: "grep_log", Args: map[string]any{"p": id}}}})
		}
		stub := &FakeLLM{Turns: append(turns, FakeTurn{Content: "It crashed:\n```\n" + made + "\n```", Repeat: true})}
		var late []string
		app := &AppCore{LLM: stub, LeadLLM: stub}
		if _, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "what failed first?"}}, AgentLoopConfig{
			MaxRounds: 12, Tools: []AgentToolDef{grep}, ContextSize: 12000,
			OnDiag: func(kind, detail string) { late = append(late, kind) },
		}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(late, ","); strings.Contains(got, "unread-quote-corrected") || !strings.Contains(got, "evidence_unsupported") {
			t.Errorf("a reply on the second-to-last round: diags = %v, want the flag and no send-back", late)
		}
	}
	// Made up again after the send-back: no second one; the person is told.
	_, stub, diags = run("It crashed:\n```\n" + made + "\n```")
	if n := strings.Count(strings.Join(diags, ","), "unread-quote-corrected"); n != 1 || !strings.Contains(strings.Join(diags, ","), "evidence_unsupported") {
		t.Errorf("diags = %v, want one send-back and then the flag", diags)
	}
}

// A phrase in quote marks or inline code is not held to what was read: it is
// as often a label, a name or the person's own words. Sent back for "Follow
// the folder" and `returned_roots`, replies cost rounds and nothing made up
// was found.
func TestProseQuotesAndInlineCodeAreNotHeld(t *testing.T) {
	reply := "Press \"Follow the folder\" and set `returned_roots` to `filter_util/rule_stats`, as \"the figure from the dump script\" says."
	if got := replyQuotes(reply); len(got) != 0 {
		t.Errorf("quotes = %q, want none", got)
	}
}

// A line the agent read this turn counts as read though the context cut it
// later: the check held each read to its first 600 characters, and a turn
// that cut its results to fit, which is when the check runs, was told it
// quoted lines it had read accurately ("Target: 300.0 W / Limit: 325.0 W").
func TestALineReadThisTurnCountsAfterTheContextCutIt(t *testing.T) {
	filler := strings.Repeat("2026-12-06 02:40:00.000 UTC [100] LOG:  checkpoint complete, nothing to see here\n", 40)
	grep := AgentToolDef{
		Tool: Tool{Name: "grep_log", Description: "greps a log", Parameters: map[string]ToolParam{"p": {Type: "string"}}},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			p, _ := args["p"].(string)
			return filler + "2026-12-06 02:41:07.412 UTC [4711] PANIC:  volume " + p + " could not write, No space left on device\n" + filler, nil
		},
	}
	var turns []FakeTurn
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("g%d", i)
		turns = append(turns, FakeTurn{ToolCalls: []ToolCall{{ID: id, Name: "grep_log", Args: map[string]any{"p": id}}}})
	}
	reply := "It crashed first on g0:\n```\n2026-12-06 02:41:07.412 UTC [4711] PANIC:  volume g0 could not write, No space left on device\n```"
	stub := &FakeLLM{Turns: append(turns, FakeTurn{Content: reply, Repeat: true})}
	var diags []string
	app := &AppCore{LLM: stub, LeadLLM: stub}
	if _, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "what failed first?"}}, AgentLoopConfig{
		MaxRounds: 16, Tools: []AgentToolDef{grep}, ContextSize: 12000,
		OnDiag: func(kind, detail string) { diags = append(diags, kind) },
	}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(diags, ","); strings.Contains(got, "unread-quote-corrected") || strings.Contains(got, "evidence_unsupported") {
		t.Errorf("a line read this turn was held to be unread: diags = %v", diags)
	}
}

// What the agent was given in its system prompt (memory, notes, a skill) was
// read: quoting it is not quoting from memory.
func TestAQuoteFromTheSystemPromptIsFound(t *testing.T) {
	lr := &loopRun{systemPrompt: "Notes: the release script lives at deploy/release-all.sh and runs nightly."}
	lr.history = []Message{
		{Role: "user", Content: "where is it?"},
		{Role: "user", ToolResults: []ToolResult{{ID: "1", Content: "[earlier tool result elided to fit the context]"}}},
	}
	if q := lr.unsupportedQuotes("> the release script lives at deploy/release-all.sh\n> and runs every night at two"); len(q) != 1 || q[0] != "and runs every night at two" {
		t.Errorf("unsupported = %q, want only the line the prompt does not hold", q)
	}
}

// What the agent writes is not a quote: a block labelled as code (a command
// to run, a script) is left out, and a placeholder or a mask is taken as a
// cut. A block with no label, or labelled as output, is still held: that is
// where made-up log lines turned up.
func TestTheAgentsOwnWritingIsNotAQuote(t *testing.T) {
	reply := "Run this:\n```bash\npfctl -sr | grep -A1 2100\n```\n" +
		"The log said:\n```\n2026-12-06 02:41:07 kernel: eth0 link is down\n```\n```log\n2026-12-06 02:41:09 kernel: eth0 link is up\n```"
	got := replyQuotes(reply)
	want := []string{"2026-12-06 02:41:07 kernel: eth0 link is down", "2026-12-06 02:41:09 kernel: eth0 link is up"}
	if !slices.Equal(got, want) {
		t.Errorf("quotes = %q, want %q", got, want)
	}
	seen := squash("GET /mcp/app/notes/ and GET /rest/folders/42/children from 85.217.140.17, token: abc123")
	for _, q := range []string{"/mcp/app/<slug>/", "/rest/folders/{id}/children", "85.217.140.x", "token: ********"} {
		if !quoteFound(seen, q) {
			t.Errorf("%q: a placeholder or a mask was held to what was read", q)
		}
	}
	if quoteFound(seen, "GET /mcp/app/<slug>/ answered 404 Not Found") {
		t.Error("the rest of a quote around a placeholder was not checked")
	}
}

// What is kept for the check stops at turnReadsMax.
func TestTheReadsKeptForTheCheckAreCapped(t *testing.T) {
	lr := &loopRun{}
	lr.keepRead("a", strings.Repeat("a", turnReadsMax-10))
	lr.keepRead("b", strings.Repeat("b", 11))
	lr.keepRead("t", "tail")
	if len(lr.turnReads) != 2 || lr.turnReads[1] != "tail" || lr.turnReadBytes != turnReadsMax-6 {
		t.Errorf("kept %d reads, %d bytes", len(lr.turnReads), lr.turnReadBytes)
	}
}

// A run over its history budget trims well below it, to
// tune_agent_loop_trim_to_pct of it, so the next calls fit without another
// trim: each trim changes an early message and the prompt cache writes the
// whole run again. Observed: a trim from 143,336 to 139,974 tokens against a
// budget of 143,206, and the next call wrote 186,471 tokens to the cache.
// 100 trims only to the budget, as before.
func TestAFullRunTrimsWellBelowItsBudget(t *testing.T) {
	build := func() []Message {
		msgs := []Message{{Role: "user", Content: "find the outage"}}
		for i := 0; i < 16; i++ {
			id := fmt.Sprintf("r%d", i)
			msgs = append(msgs,
				Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "grep_log"}}},
				Message{Role: "user", ToolResults: []ToolResult{{ID: id, Content: strings.Repeat(fmt.Sprintf("line %d of a long result\n", i), 180)}}})
		}
		return msgs
	}
	trim := func(pct float64) (before, after, budget int) {
		withCacheSetting(t, map[string]float64{"tune_agent_loop_trim_to_pct": pct})
		msgs := build()
		before = EstimateMessagesTokens(msgs)
		budget = compactHistory(msgs, "system", 0, 24000, false, nil)
		return before, EstimateMessagesTokens(msgs), budget
	}
	before, after, budget := trim(60)
	if before <= budget {
		t.Fatalf("the history (%d) is not over its budget (%d); the test needs it over", before, budget)
	}
	if after > budget*60/100 {
		t.Errorf("trimmed to %d tokens, want at most 60%% of the %d budget (%d)", after, budget, budget*60/100)
	}
	_, after100, budget100 := trim(100)
	if after100 > budget100 || after100 <= budget100*60/100 {
		t.Errorf("at 100 it trimmed to %d tokens, want just under the %d budget, as before", after100, budget100)
	}

	// The default is 60.
	withCacheSetting(t, nil)
	if n := TuneInt("tune_agent_loop_trim_to_pct"); n != 60 {
		t.Errorf("tune_agent_loop_trim_to_pct defaults to %d, want 60", n)
	}

	// The same for what earlier calls SENT (a page written through a tool),
	// which is trimmed once the results are as short as they go, even when
	// cutting the results alone brought the run back under its budget.
	withCacheSetting(t, map[string]float64{"tune_agent_loop_trim_to_pct": 60})
	msgs := []Message{{Role: "user", Content: "write the pages"}}
	for i := 0; i < 16; i++ {
		id := fmt.Sprintf("w%d", i)
		result := "saved"
		if i < 2 {
			result = strings.Repeat("a long listing of what was saved\n", 480)
		}
		msgs = append(msgs,
			Message{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "write_page", Args: map[string]any{"body": strings.Repeat(fmt.Sprintf("paragraph %d of a long page\n", i), 90)}}}},
			Message{Role: "user", ToolResults: []ToolResult{{ID: id, Content: result}}})
	}
	before = EstimateMessagesTokens(msgs)
	budget = compactHistory(msgs, "system", 0, 24000, false, nil)
	if before <= budget {
		t.Fatalf("the sent pages (%d) are not over the budget (%d); the test needs them over", before, budget)
	}
	if after := EstimateMessagesTokens(msgs); after > budget*60/100 {
		t.Errorf("old pages trimmed to %d tokens, want at most 60%% of the %d budget (%d)", after, budget, budget*60/100)
	}
}

// checkedTurn is a turn the quote check holds to what it read: one that cut
// a result to fit.
func checkedTurn(system string, reads ...string) *loopRun {
	lr := &loopRun{systemPrompt: system, turnToolOutputs: reads}
	lr.history = []Message{
		{Role: "user", Content: "help me with this"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Name: "workspace"}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "1", Content: "[earlier tool result elided to fit the context]"}}},
	}
	return lr
}

// A message the agent drafts (an email to a customer) is in nothing it read,
// every line of it, and was sent back for re-reading as though it were made
// up: drafts with frontier models as worker and lead were revised each time.
// One whose lines were read is a message it is quoting, and is still held.
func TestADraftedMessageIsTheAgentsOwnWriting(t *testing.T) {
	lr := checkedTurn("", "Hi team,\nThe March invoice was charged twice to our card ending 4417.\nPlease refund the duplicate.")
	draft := "Subject: Your replacement unit has shipped\n\nHi Dana,\n\nThanks for your patience while we sorted this out.\nYour replacement left our warehouse today and should arrive this week.\n\nBest regards,\nSupport"
	for name, reply := range map[string]string{
		"fence":      "Here is a draft:\n```\n" + draft + "\n```",
		"text fence": "Here is a draft:\n```text\n" + draft + "\n```",
		"blockquote": "Here is a draft:\n\n> " + strings.ReplaceAll(draft, "\n", "\n> "),
		"markdown":   "```markdown\nHello Dana,\n\nYour **replacement** has shipped and should arrive this week.\n```",
	} {
		if q := lr.unsupportedQuotes(reply); len(q) != 0 {
			t.Errorf("%s: a drafted message was held to what was read: %q", name, q)
		}
	}
	quoted := "> Hi team,\n> The March invoice was charged twice to our card ending 4417.\n> Please refund the duplicate charge right away."
	if q := lr.unsupportedQuotes(quoted); len(q) != 1 || q[0] != "Please refund the duplicate charge right away" {
		t.Errorf("a quoted message with a line changed: unsupported = %q, want only that line", q)
	}
	if q := lr.unsupportedQuotes("```\nFATAL: a made-up log line for this test\n```"); len(q) != 1 {
		t.Errorf("a made-up line that is no message was let through: %q", q)
	}
	// Each run of quoted lines is a block of its own: a drafted message, then
	// prose, then a made-up line, is not one block that opens with a greeting.
	two := "A draft:\n\n> Hi Dana,\n> Your replacement has shipped and arrives this week.\n\nAnd the log said:\n\n> FATAL: a made-up log line for this test"
	if q := lr.unsupportedQuotes(two); len(q) != 1 || q[0] != "FATAL: a made-up log line for this test" {
		t.Errorf("a quote after a draft was taken as part of it: unsupported = %q", q)
	}
	// A greeting is a short line of its own; a long line that opens with one
	// is a line of output, held as any other.
	long := "```\nHello from the build server: step 3 of 9 failed with exit code 137 after the cache restore timed out twice in a row\n```"
	if q := lr.unsupportedQuotes(long); len(q) != 1 {
		t.Errorf("a long line opening with a greeting was taken for a message: %q", q)
	}
}

// A quoted line is compared as the web view shows it: the bold, links and
// code marks the agent dressed it in are formatting, not words it changed.
// What was read is rendered too when the quote is not in it as written, for
// a line quoted from markdown (the system prompt, a skill, a README).
func TestAQuotedLineIsComparedAsTheWebViewShowsIt(t *testing.T) {
	lr := checkedTurn("**Note:** keep the `max_tokens` cap at 4096 on every model",
		"Error: connection refused by upstream\nsee the setup guide before you start\nRetries exhausted after five attempts\nworker *a* stalled at step_two")
	reply := "> **Error:** connection refused by upstream\n\n> see the [setup guide](https://example.test/guide) before you start\n\n" +
		"> - *Retries exhausted* after five attempts\n\n> Note: keep the max_tokens cap at 4096 on every model\n\n```\nworker *a* stalled at step_two\n```"
	if q := lr.unsupportedQuotes(reply); len(q) != 0 {
		t.Errorf("a formatted quote of a line that was read was held: %q", q)
	}
	if q := lr.unsupportedQuotes("> **Error:** connection refused by the proxy"); len(q) != 1 || q[0] != "Error: connection refused by the proxy" {
		t.Errorf("a reworded line: unsupported = %q, want it, as shown", q)
	}
	for in, want := range map[string]string{
		"set max_tokens and use_cache now":           "set max_tokens and use_cache now",
		"keep `*.go` and `a_b_` as **they are**":     "keep *.go and a_b_ as they are",
		"see <https://example.test/a> and _this one_": "see https://example.test/a and this one",
		"## 1. Step one":                              "1. Step one",
		"keep `**raw**` as it is written":            "keep **raw** as it is written",
		"save it as report_final_ for now":            "save it as report_final_ for now",
	} {
		if got := quotePlain(in); got != want {
			t.Errorf("quotePlain(%q) = %q, want %q", in, got, want)
		}
	}
}

// Fences are found as the web view finds them: from one ``` to the next
// wherever it stands, so a command written on one line does not pair with
// the opening of the next block, and any label but an output one is code.
func TestFencesAreFoundAsTheWebViewFindsThem(t *testing.T) {
	reply := "Run ```docker compose up -d --build``` and then look:\n```\n2026-12-06 02:41:07 kernel: eth0 link is down\n```\n" +
		"```c#\nConsole.WriteLine(\"the agent wrote this line\");\n```\n```mermaid\ngraph TD; Agent-->Wrote this diagram\n```"
	if got, want := replyQuotes(reply), []string{"2026-12-06 02:41:07 kernel: eth0 link is down"}; !slices.Equal(got, want) {
		t.Errorf("quotes = %q, want %q", got, want)
	}
}

// The check reads a reply as the web view's renderer (mdToHTML in the
// runtime's prelude) does: the same fenced blocks, the same text for a line
// once rendered, and the same labels for output. Run against the renderer
// itself, so a change to either shows here.
func TestTheQuoteCheckReadsTheReplyAsTheWebViewDoes(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	src, err := os.ReadFile("ui/assets/runtime/00_prelude.js")
	if err != nil {
		t.Fatal(err)
	}
	prelude := string(src)
	start := strings.Index(prelude, "\n  function mdToHTML(")
	end := strings.Index(prelude[start+1:], "\n  }\n")
	if start < 0 || end < 0 {
		t.Fatal("mdToHTML is not in the prelude")
	}
	fn := prelude[start+1 : start+1+end+4]

	replies := []string{
		"Run ```docker compose up -d --build``` and then:\n```\n2026-12-06 kernel: eth0 link is down\n```",
		"```bash\nls -la /var/log\n```\ntext\n```log\nline one of the log\nline two\n```",
		"- item ```npm install``` x\n```c#\nvar a = 1;\n```",
		"```  \nno label, trailing spaces\n```\n```text\n*not* emphasis in here\n```",
	}
	lines := []string{
		"**Error:** connection refused by upstream",
		"see the [setup guide](https://example.test/guide) before you start",
		"keep `*.go` and `a_b_` as **they are**, with max_tokens and use_cache",
		"see <https://example.test/a> and _this one_ (and *that one*)",
		"- a bullet with **bold** in it",
		"# A heading line",
		"keep `**raw**` as it is written",
		"save it as report_final_ for now",
	}
	// Quoted lines: each run is one quote on the page and one block to the
	// check, its lines read the same.
	quoted := "> **Error:** connection refused by upstream\n> see the [setup guide](https://example.test/guide) now\n\nprose between them\n\n> > a second quote, inside one"
	in, _ := json.Marshal(map[string][]string{"replies": replies, "lines": lines, "quoted": {quoted}})
	script := fn + "\nvar window = {};\nvar input = " + string(in) + ";\n" +
		"console.log(JSON.stringify({replies: input.replies.map(mdToHTML), lines: input.lines.map(mdToHTML), quoted: input.quoted.map(mdToHTML)}));\n"
	path := filepath.Join(t.TempDir(), "md.js")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, path).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got struct{ Replies, Lines, Quoted []string }
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("node printed %q: %v", out, err)
	}
	preRE := regexp.MustCompile(`(?s)<pre><code>(.*?)</code></pre>`)
	blockTagRE := regexp.MustCompile(`</?(?:p|li|ul|ol|h\d|br|pre|div)\b[^>]*>`)
	tagRE := regexp.MustCompile(`<[^>]+>`)
	for i, reply := range replies {
		var web, ours []string
		for _, m := range preRE.FindAllStringSubmatch(got.Replies[i], -1) {
			web = append(web, html.UnescapeString(m[1]))
		}
		for _, f := range replyFences(reply) {
			ours = append(ours, f.body)
		}
		if !slices.Equal(web, ours) {
			t.Errorf("reply %d: the web view's blocks are %q, the check's are %q", i, web, ours)
		}
	}
	for i, line := range lines {
		web := squash(html.UnescapeString(tagRE.ReplaceAllString(blockTagRE.ReplaceAllString(got.Lines[i], " "), "")))
		if ours := squash(quotePlain(line)); web != ours {
			t.Errorf("%q: the web view shows %q, the check reads %q", line, web, ours)
		}
	}
	var web []string
	for _, bq := range regexp.MustCompile(`(?s)<blockquote>(.*?)</blockquote>`).FindAllStringSubmatch(got.Quoted[0], -1) {
		web = append(web, squash(html.UnescapeString(tagRE.ReplaceAllString(blockTagRE.ReplaceAllString(bq[1], " | "), ""))))
	}
	var ours []string
	for _, b := range replyQuoteBlocks(quoted) {
		ours = append(ours, strings.Join(b.lines, " | "))
	}
	for i := range web {
		web[i] = strings.Trim(strings.ReplaceAll(squash(strings.ReplaceAll(web[i], "| |", "|")), "| |", "|"), " |")
	}
	if !slices.Equal(web, ours) || len(ours) != 2 {
		t.Errorf("the web view quotes %q, the check reads %q", web, ours)
	}
	m := regexp.MustCompile(`/\^\(([a-z|]+)\)\$/i\.test\(lang\)`).FindStringSubmatch(prelude)
	if m == nil {
		t.Fatal("the web view's list of blocks that are not code is not in the prelude")
	}
	web = strings.Split(m[1], "|")
	ours = []string{"md", "markdown"}
	for l := range outputFenceLangs {
		ours = append(ours, l)
	}
	slices.Sort(web)
	slices.Sort(ours)
	if !slices.Equal(web, ours) {
		t.Errorf("the web view's blocks that are not code are %q; the check's output labels and prose are %q", web, ours)
	}
}
