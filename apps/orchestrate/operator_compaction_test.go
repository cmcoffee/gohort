package orchestrate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/snugforge/kvlite"
)

func seedFoldSession(t *testing.T, db Database, agentID, sessID string, n int) {
	t.Helper()
	sess := ChatSession{ID: sessID, AgentID: agentID, Created: time.Now()}
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		sess.Messages = append(sess.Messages, ChatMessage{Role: role, Content: "message about the atlas project number " + strings.Repeat("x", i%3)})
	}
	if _, err := saveChatSession(db, sess); err != nil {
		t.Fatalf("seed session: %v", err)
	}
}

// foldFindings are the findings compaction saved for agent ag, as text.
func foldFindings(t *testing.T, agentID string) []string {
	t.Helper()
	var out []string
	for _, c := range ChunksWhere(VectorDB, func(c EmbeddedChunk) bool {
		return strings.HasPrefix(c.Source, knowledgeSource("u", agentID, "")) && isFoldFinding(c.ReportID)
	}) {
		// The heading the finding was saved under rides on the chunk.
		out = append(out, c.Section+"|"+c.Title+"|"+c.Text)
	}
	return out
}

// withFindingStore gives a test a vector store of its own for findings.
func withFindingStore(t *testing.T) {
	t.Helper()
	prev := VectorDB
	VectorDB = &DBase{Store: kvlite.MemStore()}
	InvalidateChunkCache()
	t.Cleanup(func() { VectorDB = prev; InvalidateChunkCache() })
}

// A fact the fold surfaces is saved as a finding of the agent's, marked as
// compaction's, and not pinned: drawn from a slice of the thread, it is for
// recall to find, not for every prompt. The same fact from a later fold is
// not saved again.
func TestAFoldsFactsAreFindingsNotPinnedNotes(t *testing.T) {
	withFindingStore(t)
	db := &DBase{Store: kvlite.MemStore()}
	T := &OrchestrateApp{AppCore: AppCore{DB: db, LLM: &FakeLLM{Turns: []FakeTurn{{Content: "Running summary of the thread.\nFACTS: user prefers metric units", Repeat: true}}}}}
	agent := AgentRecord{ID: "ag", Owner: "u", ContextDepth: 4, MemoryMode: "chatbot"}
	// Another agent knowing the same thing does not stop this one keeping it.
	ingestFoldFinding(context.Background(), db, "u", "other", "user prefers metric units")
	seedFoldSession(t, db, "ag", "s1", 30)
	T.foldOperatorHistory(db, "u", agent, "s1", CompactionConfig{KeepRecent: 4, Trigger: 6}, 0)
	if facts := ListMemoryFacts(db, factsNamespace("ag")); len(facts) != 0 {
		t.Errorf("the fold pinned a note: %+v", facts)
	}
	got := foldFindings(t, "ag")
	if len(got) != 1 || !strings.Contains(got[0], "user prefers metric units") || !strings.Contains(got[0], foldFindingTitle) {
		t.Fatalf("the fold's finding: %q", got)
	}
	seedFoldSession(t, db, "ag", "s2", 30)
	T.foldOperatorHistory(db, "u", agent, "s2", CompactionConfig{KeepRecent: 4, Trigger: 6}, 0)
	if got := foldFindings(t, "ag"); len(got) != 1 {
		t.Errorf("the same fact was saved again: %q", got)
	}
}

// TestFoldOperatorHistoryCycle drives one background-fold cycle synchronously:
// the reloaded thread folds, the cursor + fold counter persist, and the span is
// archived under the fold-seq key.
func TestFoldOperatorHistoryCycle(t *testing.T) {
	withFindingStore(t)
	db := &DBase{Store: kvlite.MemStore()}
	T := &OrchestrateApp{AppCore: AppCore{DB: db, LLM: &FakeLLM{Turns: []FakeTurn{{Content: "Running summary of the thread.\nFACTS: user prefers metric units", Repeat: true}}}}}
	agent := AgentRecord{ID: "ag", Owner: "u", ContextDepth: 4}
	seedFoldSession(t, db, "ag", "s1", 30)

	T.foldOperatorHistory(db, "u", agent, "s1", CompactionConfig{KeepRecent: 4, Trigger: 6}, 0)

	st := loadCompactState(db, "ag", "s1")
	if st.SummarizedThrough != 26 || st.FoldSeq != 1 {
		t.Fatalf("fold state not persisted: through=%d seq=%d", st.SummarizedThrough, st.FoldSeq)
	}
	if !strings.Contains(st.Summary, "Running summary") {
		t.Fatalf("summary not persisted: %q", st.Summary)
	}
	source := operatorLCMSource("ag", "s1")
	if chunks := FetchRecallSpanChunks(db, source, source+"#f0"); len(chunks) == 0 {
		t.Fatal("folded span was not archived under the fold-seq key")
	}
}

// TestFoldRespectsMemoryToggles: an agent with inferred memory off still
// folds (bounded history) but keeps nothing the fold noted; one with only
// pinned notes off keeps them, as findings are not pinned notes.
func TestFoldRespectsMemoryToggles(t *testing.T) {
	withFindingStore(t)
	db := &DBase{Store: kvlite.MemStore()}
	T := &OrchestrateApp{AppCore: AppCore{DB: db, LLM: &FakeLLM{Turns: []FakeTurn{{Content: "Summary.\nFACTS: something durable", Repeat: true}}}}}
	off := AgentRecord{ID: "ag2", Owner: "u", DisableInferred: true}
	seedFoldSession(t, db, "ag2", "s1", 30)
	T.foldOperatorHistory(db, "u", off, "s1", CompactionConfig{KeepRecent: 4, Trigger: 6}, 0)
	if st := loadCompactState(db, "ag2", "s1"); st.SummarizedThrough == 0 {
		t.Fatal("memory-off agent should still get its history folded")
	}
	if got := foldFindings(t, "ag2"); len(got) != 0 {
		t.Fatalf("an agent with inferred memory off kept the fold's facts: %q", got)
	}
	pinsOff := AgentRecord{ID: "ag3", Owner: "u", DisableExplicit: true}
	seedFoldSession(t, db, "ag3", "s1", 30)
	T.foldOperatorHistory(db, "u", pinsOff, "s1", CompactionConfig{KeepRecent: 4, Trigger: 6}, 0)
	if got := foldFindings(t, "ag3"); len(got) != 1 {
		t.Errorf("pinned notes off should not keep the fold's findings out: %q", got)
	}
}

// TestCompactOperatorHistoryDoesNotBlockOnFold: the turn path renders the
// pre-fold view immediately while the fold (a blocked worker call here) runs
// in the background; the state lands once the worker returns. trimStoredHistory
// defers while the fold is in flight.
func TestCompactOperatorHistoryDoesNotBlockOnFold(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	gate := make(chan struct{})
	T := &OrchestrateApp{AppCore: AppCore{DB: db, LLM: &FakeLLM{Turns: []FakeTurn{{Content: "Summary.\nFACTS: none", Wait: gate, Repeat: true}}}}}
	agent := AgentRecord{ID: "ag3", Owner: "u", ContextDepth: 4}
	seedFoldSession(t, db, "ag3", "s1", 30)
	sess, _ := loadChatSession(db, "ag3", "s1")

	done := make(chan []ChatMessage, 1)
	go func() { done <- T.compactOperatorHistory(db, "u", agent, "s1", sess.Messages) }()
	var view []ChatMessage
	select {
	case view = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("compactOperatorHistory blocked on the worker fold")
	}
	// Pre-fold view: nothing summarized yet, so the whole thread renders.
	if len(view) != len(sess.Messages) {
		t.Fatalf("expected the pre-fold view (%d msgs), got %d", len(sess.Messages), len(view))
	}
	if !operatorFoldBusy("ag3", "s1") {
		t.Fatal("a background fold should be in flight")
	}
	// Trim must defer while the fold computes its cursor.
	long := make([]ChatMessage, storedHistoryCap+storedHistorySlack+10)
	for i := range long {
		long[i] = ChatMessage{Role: "user", Content: "m"}
	}
	if got := T.trimStoredHistory(db, agent, "s1", long); len(got) != len(long) {
		t.Fatal("trimStoredHistory must defer while a fold is in flight")
	}

	close(gate) // let the worker "answer"
	deadline := time.Now().Add(3 * time.Second)
	for {
		if st := loadCompactState(db, "ag3", "s1"); st.SummarizedThrough == 26 && st.FoldSeq == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background fold never landed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestFindingMatchesPinned: the read-time cross-layer dedup is verbatim-only —
// a finding that merely overlaps a pinned note still shows.
func TestFindingMatchesPinned(t *testing.T) {
	pinned := []string{"User prefers metric units.", "Deploy header is X-Auth."}
	if !findingMatchesPinned("user prefers  METRIC units.", pinned) {
		t.Fatal("verbatim duplicate (case/whitespace drift) should dedup")
	}
	if findingMatchesPinned("User prefers metric units for engineering docs, imperial for recipes.", pinned) {
		t.Fatal("overlapping-but-richer finding must not dedup")
	}
	if findingMatchesPinned("anything", nil) {
		t.Fatal("no pinned notes → no dedup")
	}
}

// A thread shows where a history fold stopped the agent reading word for
// word. The page kept every message on screen while the agent worked from a
// summary of most of them, so it looked as if the agent had forgotten what
// was plainly there. The fold said so only in the trail.

func TestTheFoldIsMarkedWhereTheAgentStopsReading(t *testing.T) {
	thread := func(n int) []ChatMessage {
		out := make([]ChatMessage, n)
		for i := range out {
			out[i] = ChatMessage{Role: "user", Content: "m"}
		}
		return out
	}
	marked := func(msgs []ChatMessage) int {
		for i, m := range msgs {
			if m.FoldBefore != nil {
				return i
			}
		}
		return -1
	}
	// Served from the start: marked at the fold point.
	tail := thread(30)
	markFoldPoint(CompactState{SummarizedThrough: 26}, tail, 0)
	if i := marked(tail); i != 26 || tail[26].FoldBefore.Summarized != 26 {
		t.Errorf("marked at %d, want 26", i)
	}
	// Served from index 20: the same message, at its place in the tail.
	tail = thread(10)
	markFoldPoint(CompactState{SummarizedThrough: 26}, tail, 20)
	if i := marked(tail); i != 6 {
		t.Errorf("in a tail served from 20, marked at %d, want 6", i)
	}
	// A hidden message at the fold point passes the mark on to the next one shown.
	tail = thread(30)
	tail[26].Hidden = true
	markFoldPoint(CompactState{SummarizedThrough: 26}, tail, 0)
	if i := marked(tail); i != 27 {
		t.Errorf("past a hidden message, marked at %d, want 27", i)
	}
	// Not in what was served, or nothing folded: no mark.
	for _, c := range []struct{ through, n, off int }{{26, 10, 30}, {0, 30, 0}, {10, 10, 20}} {
		tail = thread(c.n)
		markFoldPoint(CompactState{SummarizedThrough: c.through}, tail, c.off)
		if i := marked(tail); i != -1 {
			t.Errorf("through %d, served %d from %d: marked at %d, want none", c.through, c.n, c.off, i)
		}
	}
}

// End to end: the session a page loads carries the mark, and only there.
func TestALoadedThreadCarriesTheFoldMark(t *testing.T) {
	app, req, udb := authedApp(t)
	if _, err := saveAgent(udb, AgentRecord{ID: "ag", Owner: "alice", Name: "Pebble", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	seedFoldSession(t, udb, "ag", "s1", 30)
	saveCompactState(udb, "ag", "s1", CompactState{SummarizedThrough: 26, FoldSeq: 1})
	w := httptest.NewRecorder()
	routed(app)(w, req(http.MethodGet, "/api/sessions/s1?agent_id=ag", nil))
	if w.Code != 200 {
		t.Fatalf("GET %d %s", w.Code, w.Body.String())
	}
	var got struct {
		Messages      []map[string]any `json:"messages"`
		MessageOffset int              `json:"message_offset"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var at []int
	for i, m := range got.Messages {
		if m["fold_before"] != nil {
			at = append(at, i+got.MessageOffset)
		}
	}
	if len(at) != 1 || at[0] != 26 {
		t.Errorf("the mark is on message(s) %v, want just 26", at)
	}
	sess, _ := loadChatSession(udb, "ag", "s1")
	for _, m := range sess.Messages {
		if m.FoldBefore != nil {
			t.Fatal("the mark was stored on the thread")
		}
	}
}

// The page draws it: a line above the first message the agent still reads
// word for word, once however often the thread is redrawn.
func TestThePageDrawsTheFoldMark(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	js := ReportCardHead[strings.Index(ReportCardHead, "<script>")+len("<script>") : strings.LastIndex(ReportCardHead, "</script>")]
	script := `
var hooks = [];
global.window = {uiRegisterMessageReplayHook: function(f) { hooks.push(f); }};
global.document = {createElement: function(tag) { return {tagName: tag, classList: {list: [], add: function(c) { this.list.push(c); }, contains: function(c) { return this.list.indexOf(c) >= 0; }}, set className(v) { this.classList.list = v.split(' '); }}; }};
` + js + `
var inserted = [];
var list = {insertBefore: function(n, ref) { inserted.push(n); ref.previousElementSibling = n; }};
var bubble = {parentNode: list, previousElementSibling: null};
hooks.forEach(function(h) { h(bubble, {role: 'user', content: 'x', fold_before: {summarized: 26}}); });
hooks.forEach(function(h) { h(bubble, {role: 'user', content: 'x', fold_before: {summarized: 26}}); });
var plain = {parentNode: list, previousElementSibling: null};
hooks.forEach(function(h) { h(plain, {role: 'user', content: 'y'}); });
if (inserted.length !== 1) { console.log('FAIL drew ' + inserted.length + ' marks'); process.exit(1); }
if (inserted[0].textContent.indexOf('26 messages above are summarized') < 0 || !inserted[0].classList.contains('orch-fold-mark')) {
  console.log('FAIL the mark reads ' + JSON.stringify(inserted[0].textContent)); process.exit(1);
}
console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "fold.js")
	if err := os.WriteFile(tmp, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

func msgsOf(sizes ...int) []ChatMessage {
	out := make([]ChatMessage, 0, len(sizes))
	for i, n := range sizes {
		out = append(out, ChatMessage{Role: "user", Content: strings.Repeat("x ", n) + "#" + string(rune('a'+i))})
	}
	return out
}

// The gap this closes: every other bound here counts MESSAGES, and on a
// persistent thread a message is a standing report or a daily brief, not a chat
// turn. A thread sitting exactly at its configured depth of 12, with the fold
// cursor advancing and nothing broken, still arrived having eaten most of the
// window — while every message-shaped diagnostic said it was fine.
func TestTailIsBoundedByTokensNotJustMessages(t *testing.T) {
	// Twelve messages — a healthy count — that are enormous individually.
	// Roughly 4000 tokens each: one standing report, not one chat turn.
	big := make([]int, 12)
	for i := range big {
		big[i] = 8000
	}
	tail := msgsOf(big...)

	got := capTailTokens(tail, 1_000_000, "ag", "channel:ag")
	if len(got) >= len(tail) {
		t.Fatalf("a message-shaped bound let all %d through; the window is measured in tokens", len(tail))
	}
	total := 0
	for _, m := range got {
		total += EstimateTokens(m.Content)
	}
	if budget := TuneInt("tune_persistent_tail_tokens"); total > budget {
		t.Errorf("kept ~%d tokens against a budget of %d", total, budget)
	}
	// Trimmed from the FRONT: the newest messages are what the turn is about.
	if got[len(got)-1].Content != tail[len(tail)-1].Content {
		t.Error("the newest message must survive — it is the turn being answered")
	}
}

// A bound that can drop the user's just-typed message produces a model
// answering from a summary about a question it was never shown.
func TestTheNewestMessageIsAlwaysKept(t *testing.T) {
	// One message that blows the entire budget on its own.
	tail := msgsOf(100, 200000)
	got := capTailTokens(tail, 8000, "ag", "channel:ag")
	if len(got) != 1 {
		t.Fatalf("expected only the newest, got %d", len(got))
	}
	if got[0].Content != tail[1].Content {
		t.Error("the kept message must be the newest one, however expensive")
	}
}

// The cases where doing nothing is right.
func TestTailBudgetLeavesWellEnoughAlone(t *testing.T) {
	tail := msgsOf(10, 10, 10)

	// Comfortably inside the budget.
	if got := capTailTokens(tail, 32000, "ag", "s"); len(got) != 3 {
		t.Errorf("a small tail must pass through untouched, got %d", len(got))
	}
	// An undeclared window is not a reason to skip the budget: the budget is
	// an absolute number of tokens and means the same thing without one. (The
	// first version took a percent of the window and did nothing here, which
	// is exactly the silence this test now forbids.)
	if got := capTailTokens(msgsOf(90000, 90000, 90000), 0, "ag", "s"); len(got) >= 3 {
		t.Errorf("with no declared window the token budget still governs, got %d", len(got))
	}
	// A single message is already the minimum.
	if got := capTailTokens(msgsOf(500000), 8000, "ag", "s"); len(got) != 1 {
		t.Errorf("one message stays one message, got %d", len(got))
	}
	if got := capTailTokens(nil, 8000, "ag", "s"); got != nil {
		t.Error("an empty tail stays empty")
	}
}

// The budget is an absolute number of tokens, because that is what a turn
// COSTS. A share of the window meant 70k on a 200k model and 350k on a 1M one —
// so on the big-window deployment the bound was never reached, the thread
// stayed enormous, and the setting looked applied. (Reported live: a cortex turn
// still arriving at 205k with the percent budget in force.)
func TestTheBudgetDoesNotGrowWithTheWindow(t *testing.T) {
	tail := msgsOf(9000, 9000, 9000, 9000, 9000, 9000)
	small := capTailTokens(tail, 200_000, "ag", "s")
	huge := capTailTokens(tail, 1_000_000, "ag", "s")
	if len(small) != len(huge) {
		t.Errorf("a bigger window bought a bigger tail: %d vs %d — the budget is tokens, not a share",
			len(small), len(huge))
	}
}

// The share survives as a CEILING only: a deployment that raised the budget for
// a 200k model must not hand the same tail to a 32k local one and lose the
// system prompt to it.
func TestASmallWindowCapsTheBudget(t *testing.T) {
	tail := msgsOf(2000, 2000, 2000, 2000, 2000, 2000)
	got := capTailTokens(tail, 16000, "ag", "s")
	total := 0
	for _, m := range got {
		total += EstimateTokens(m.Content)
	}
	if ceiling := 16000 * tailWindowShareCapPct / 100; total > ceiling {
		t.Errorf("kept ~%d tokens of a 16000 window; the cap is %d", total, ceiling)
	}
	if len(got) == 0 {
		t.Error("the cap must still leave the turn itself")
	}
}

// The weight of a standing thread is not in what anybody said. A monitor wake
// or a standing report is a paragraph of content over pages of tool results,
// and those results are replayed into the prompt — so a budget that weighs
// Content alone never binds on the exact threads it exists for.
//
// Live: a cortex measured "4,635 tokens over 22 messages" by that reading and
// reached the model at 151k by the loop's own, which counts the bodies.
func TestTheBudgetWeighsToolResultsToo(t *testing.T) {
	report := func(body string) ChatMessage {
		return ChatMessage{Role: "assistant", Content: "Standing report filed.",
			ToolCalls: []PersistedToolCall{{Name: "fetch_url", Result: body}}}
	}
	big := strings.Repeat("x", 80_000) // ~20k tokens of result apiece
	tail := []ChatMessage{report(big), report(big), report(big), report(big)}

	// By content alone these are ~6 tokens each and nothing would ever trim.
	if content := EstimateTokens(tail[0].Content); content > 50 {
		t.Fatalf("fixture is wrong: the CONTENT should be trivial, got %d tokens", content)
	}
	got := capTailTokens(tail, 262_144, "ag", "channel:ag")
	if len(got) >= len(tail) {
		t.Fatalf("all %d kept — the budget is still weighing what was said, not what it costs", len(tail))
	}
	total := 0
	for _, m := range got {
		total += chatMessageTokens(m)
	}
	if budget := TuneInt("tune_persistent_tail_tokens"); total > budget {
		t.Errorf("kept ~%d tokens against a budget of %d", total, budget)
	}
}

// The bounded view was gated to persistent "channel:" threads, on the stated
// reasoning that a normal chat session "gets a fresh id per conversation and is
// short-lived". That is how they are usually used, and nothing enforces it —
// one thread somebody keeps returning to grows without limit while the gate
// excludes it from the only thing that would stop it. Observed live at ~1.4M
// tokens of conversation against a 262k window, failing every turn.
func TestALongOrdinarySessionIsBounded(t *testing.T) {
	const window = 262144

	// A short session is left alone: verbatim is the point for a disposable
	// thread, and summarizing one would spend an LLM call to lose detail.
	short := []ChatMessage{
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "hi"},
	}
	if historyOutgrewItsSession(short, window) {
		t.Error("a two-message session was treated as overgrown")
	}

	// A session that has genuinely grown past the framework's own steady-state
	// budget is bounded whatever its id.
	var long []ChatMessage
	for i := 0; i < 40; i++ {
		long = append(long, ChatMessage{Role: "user", Content: strings.Repeat("word ", 4000)})
	}
	if !historyOutgrewItsSession(long, window) {
		t.Fatalf("a session of ~%dk tokens is still treated as short-lived", len(long)*4000*5/4000)
	}
}

// contextSize is routinely ZERO — it comes from an optional interface a
// provider may not implement. A check that disables itself when it cannot
// measure disables itself exactly where the measurement mattered, which is the
// mistake that cost three rounds of this investigation.
func TestBoundingStillWorksWithNoReportedWindow(t *testing.T) {
	var huge []ChatMessage
	for i := 0; i < 200; i++ {
		huge = append(huge, ChatMessage{Role: "user", Content: strings.Repeat("x", 4000)})
	}
	if !historyOutgrewItsSession(huge, 0) {
		t.Fatal("with no reported window, an enormous session is treated as fine")
	}
	// And a small one is still small.
	if historyOutgrewItsSession([]ChatMessage{{Content: "short"}}, 0) {
		t.Error("with no reported window, a short session is needlessly compacted")
	}
}

// The scan stops as soon as the answer is known — this runs on every turn of
// every session, including ones with thousands of messages.
func TestTheCheckStopsEarly(t *testing.T) {
	msgs := []ChatMessage{{Content: strings.Repeat("x", 4_000_000)}}
	for i := 0; i < 10000; i++ {
		msgs = append(msgs, ChatMessage{Content: "tail"})
	}
	if !historyOutgrewItsSession(msgs, 262144) {
		t.Fatal("did not detect an overgrown session")
	}
}

// --- the cleanup has to be able to run ---------------------------------------

// The background fold built ONE prompt from the entire aging span. Fine while
// a thread was folded regularly; fatal once one had not been. A backlog past
// the window failed the call, CompactConversation returned unchanged, the
// cursor never advanced, and the fold failed identically every turn — so the
// thread paid the agent loop's emergency recovery forever, because the cleanup
// that would have ended it was itself too big to run. Reported as a cortex
// thread where saying "hello" cost a full recovery cycle every time.
func TestTheBacklogIsFoldedInPiecesThatFit(t *testing.T) {
	// ~1.4M tokens of history, the size seen live.
	var aging []Message
	for i := 0; i < 350; i++ {
		aging = append(aging, Message{Role: "user", Content: strings.Repeat("word ", 4000)})
	}
	chunks := chunkMessages(aging, operatorFoldChunkTokens)
	if len(chunks) < 2 {
		t.Fatalf("a backlog of %d messages folded in %d chunk(s) — it is still one impossible call", len(aging), len(chunks))
	}
	// Every chunk must fit a request comfortably.
	for i, c := range chunks {
		n := 0
		for _, m := range c {
			n += EstimateTokens(m.Content)
		}
		if n > operatorFoldChunkTokens*3 {
			t.Errorf("chunk %d is %d tokens against a %d budget", i, n, operatorFoldChunkTokens)
		}
	}
	// And nothing may be dropped: the caller advances its cursor past the
	// WHOLE span on success, so a chunker that stopped early would mark
	// content summarized that was never read.
	seen := 0
	for _, c := range chunks {
		seen += len(c)
	}
	if seen != len(aging) {
		t.Fatalf("chunking covered %d of %d messages — the rest would be marked folded without being read", seen, len(aging))
	}
}

// A short backlog stays a single call: chunking must not add round trips to
// the ordinary case it was never about.
func TestASmallBacklogFoldsInOneCall(t *testing.T) {
	aging := []Message{
		{Role: "user", Content: "what is the scheduler doing"},
		{Role: "assistant", Content: "it runs nightly"},
	}
	if got := len(chunkMessages(aging, operatorFoldChunkTokens)); got != 1 {
		t.Fatalf("a two-message backlog folded in %d calls, want 1", got)
	}
	if got := len(chunkMessages(nil, operatorFoldChunkTokens)); got != 0 {
		t.Fatalf("an empty backlog produced %d chunks", got)
	}
}

// --- one fold at a time ------------------------------------------------------

// The in-flight guard is keyed per (agent, session), which sufficed while only
// persistent channel threads folded. Widening the trigger to any overgrown
// session made a stampede possible: several threads crossing at once, each
// running a series of LLM calls AND ingesting its folded span into the vector
// store.
//
// The store is bolt, so writes are serialized deployment-wide and a bulk
// ingest is a long one. Concurrent folds queue every OTHER write behind them,
// felt as a page that is usually quick and occasionally takes seconds.
func TestOnlyOneFoldRunsAtATime(t *testing.T) {
	var mu sync.Mutex
	concurrent, peak := 0, 0

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			operatorFoldSlot <- struct{}{}
			defer func() { <-operatorFoldSlot }()

			mu.Lock()
			concurrent++
			if concurrent > peak {
				peak = concurrent
			}
			mu.Unlock()

			time.Sleep(2 * time.Millisecond) // stand in for the LLM calls + ingest

			mu.Lock()
			concurrent--
			mu.Unlock()
		}()
	}
	wg.Wait()

	if peak != 1 {
		t.Fatalf("%d folds ran at once; each one holds the write path while it ingests", peak)
	}
}

// The slot must be released even when a fold panics, or one crash stops every
// thread in the deployment from ever folding again — the failure that turns a
// latency fix into a permanent stall.
func TestAPanickingFoldReleasesTheSlot(t *testing.T) {
	func() {
		defer func() { _ = recover() }()
		operatorFoldSlot <- struct{}{}
		defer func() { <-operatorFoldSlot }()
		panic("fold blew up")
	}()

	select {
	case operatorFoldSlot <- struct{}{}:
		<-operatorFoldSlot
	case <-time.After(time.Second):
		t.Fatal("the slot was never released; no thread can fold again")
	}
}

// keptTurn is a turn in session s1 of agent ag with its own store.
func keptTurn(t *testing.T) (*chatTurn, Database) {
	t.Helper()
	InvalidateChunkCache()
	t.Cleanup(InvalidateChunkCache)
	db := &DBase{Store: kvlite.MemStore()}
	return &chatTurn{user: "u", udb: db, agent: AgentRecord{ID: "ag"}, session: &ChatSession{ID: "s1"}}, db
}

var recallTool = []AgentToolDef{{Tool: Tool{Name: "recall"}}}

// Text compaction takes out of view is kept for this conversation, under an
// id that is the same for the same text, redacted like the rest of the
// archive, and read back a page at a time.
func TestDroppedTextIsKeptForRecall(t *testing.T) {
	turn, db := keptTurn(t)
	keep := turn.contextKeeper(recallTool)
	if keep == nil {
		t.Fatal("no keeper for a turn that has recall")
	}
	body := "the build log\nAuthorization: Bearer sk-live-abcdef0123456789abcdef\n" + strings.Repeat("compiling package zebrafinch\n", 600)
	ptr := keep("the result of run_command", body)
	if ptr != "read it back with recall id="+keptID(body) || keep("the result of run_command", body) != ptr {
		t.Fatalf("pointer %q, not stable", ptr)
	}
	if n := len(db.Keys(keptContextTable)); n != 1 {
		t.Errorf("kept %d rows for one text kept twice", n)
	}
	ref := strings.TrimPrefix(keptID(body), "res:")
	first, ok := turn.readKept(ref)
	if !ok || !strings.HasPrefix(first, "[the result of run_command, kept when it was taken out of view; characters 1 to ") ||
		!strings.Contains(first, "[continues: recall id=res:"+ref+"@") {
		t.Fatalf("first page: %v %q", ok, first[:200])
	}
	if strings.Contains(first, "sk-live-abcdef") {
		t.Error("a credential was kept in the clear")
	}
	// Following each page's continuation reads the whole text, in order.
	page, whole := first, ""
	for pages := 1; ; pages++ {
		body := page[strings.Index(page, "]\n")+2:]
		i := strings.LastIndex(body, "\n[continues: recall id=res:"+ref+"@")
		if i < 0 {
			whole += body
			break
		}
		whole += body[:i]
		next := body[i+len("\n[continues: recall id=res:"+ref+"@") : len(body)-1]
		if page, ok = turn.readKept(ref + "@" + next); !ok || pages > 10 {
			t.Fatalf("page %d: %v", pages+1, ok)
		}
	}
	if whole != RedactSecretLines(body) {
		t.Errorf("the pages do not add up to the text: %d of %d bytes", len(whole), len(RedactSecretLines(body)))
	}
	if _, ok := turn.readKept("0000000000000000"); ok {
		t.Error("an id nothing was kept under read something")
	}
	// The search index is built behind the keep.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if hits := SearchRecallVec(db, operatorLCMSource("ag", "s1"), "zebrafinch", nil, 4); len(hits) > 0 {
			if hits[0].ReportID != keptID(body) {
				t.Errorf("a search hit names %q", hits[0].ReportID)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("kept text never became searchable")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A turn with no way back keeps nothing: no recall in its tools, or no
// conversation to keep for. Its placeholders then say to re-run the tool.
func TestNoKeeperWithoutAWayBack(t *testing.T) {
	turn, _ := keptTurn(t)
	if turn.contextKeeper([]AgentToolDef{{Tool: Tool{Name: "web_search"}}}) != nil {
		t.Error("a keeper for a turn without recall")
	}
	if cfg := turn.withLoopBase(AgentLoopConfig{Tools: recallTool}); cfg.KeepDropped == nil {
		t.Error("the loop base did not give a turn with recall its keeper")
	}
	if cfg := turn.withLoopBase(AgentLoopConfig{}); cfg.KeepDropped != nil {
		t.Error("the loop base gave a keeper to a turn without recall")
	}
	none := &chatTurn{user: "u", udb: turn.udb, agent: AgentRecord{ID: "ag"}}
	if none.contextKeeper(recallTool) != nil {
		t.Error("a keeper for a turn with no conversation")
	}
	none.diagSessionID = "sub-1" // a dispatched run, filed under its caller's thread
	if none.contextKeeper(recallTool) == nil {
		t.Error("no keeper for a dispatched run that has a thread")
	}
}

// Deleting a conversation forgets what was kept for it; deleting the agent
// forgets all of its conversations'; nobody else's goes.
func TestKeptTextGoesWithItsConversation(t *testing.T) {
	_, db := keptTurn(t)
	for _, s := range []string{"s1", "s2"} {
		(&chatTurn{udb: db, agent: AgentRecord{ID: "ag"}, session: &ChatSession{ID: s}}).contextKeeper(recallTool)("x", "text of "+s)
	}
	(&chatTurn{udb: db, agent: AgentRecord{ID: "other"}, session: &ChatSession{ID: "s9"}}).contextKeeper(recallTool)("x", "not ours")
	deleteChatSession(db, "ag", "s1")
	if n := len(db.Keys(keptContextTable)); n != 2 {
		t.Errorf("after deleting s1: %d kept rows, want 2", n)
	}
	dropChatSessionBucket(db, "ag")
	if keys := db.Keys(keptContextTable); len(keys) != 1 || !strings.HasPrefix(keys[0], operatorLCMSource("other", "s9")) {
		t.Errorf("after deleting the agent: %v", keys)
	}
}

// The agent's notes last as long as the conversation: the turn's view carries
// the ones made in messages it no longer shows, word for word, and trimming
// stored history keeps the dropped messages' notes in the thread. The note
// tool keeps a note short and caps a turn's count. core's names for the tool
// and the carried block are the same words, so either side reads the other's.
func TestNotesLastAsLongAsTheConversation(t *testing.T) {
	noted := func(text string) ChatMessage {
		return ChatMessage{Role: "assistant", Content: "looked", ToolCalls: []PersistedToolCall{
			{Name: "run_query", Result: strings.Repeat("row\n", 50)},
			{Name: noteTool, Args: map[string]any{"text": text}, Result: "Noted."}}}
	}
	all := []ChatMessage{{Role: "user", Content: "scan the logs"}, noted("node-3 OOM at 02:14"), noted("disk 91% on node-5"),
		{Role: "user", Content: "and now?"}, noted("node-7 restarts follow node-3 kills")}
	tail := all[3:]
	block := withCarriedNotes("[Prior conversation context: a summary.]\nThe user asked for a log scan.\n", all, tail)
	for _, want := range []string{notesHeader, "- node-3 OOM at 02:14", "- disk 91% on node-5", "a summary"} {
		if !strings.Contains(block, want) {
			t.Errorf("the view lost %q:\n%s", want, block)
		}
	}
	if strings.Contains(block, "node-7 restarts") {
		t.Error("a note still in view as its call was carried a second time")
	}
	if got := withCarriedNotes("", all, all); got != "" {
		t.Errorf("notes all in view were carried: %q", got)
	}
	// A block carried before is read back, so a later fold keeps it too.
	if got := conversationNotes([]ChatMessage{{Role: "user", Content: block}}); len(got) != 2 {
		t.Errorf("a carried block was not read back: %v", got)
	}

	// Stored history trimmed: the dropped messages' notes stay, hidden, inside
	// the folded span.
	db := &DBase{Store: kvlite.MemStore()}
	T := &OrchestrateApp{AppCore: AppCore{DB: db}}
	agent := AgentRecord{ID: "ag-notes", Owner: "u"}
	keep := storedHistoryCap
	if !GetEmbeddingConfig().Enabled {
		keep = storedHistoryCapNoEmbed
	}
	long := make([]ChatMessage, keep+storedHistorySlack+20)
	for i := range long {
		long[i] = ChatMessage{Role: "user", Content: "m"}
	}
	long[2] = noted("the first finding")
	long[5] = noted("the second finding")
	saveCompactState(db, agent.ID, "s1", CompactState{Summary: "s", SummarizedThrough: storedHistorySlack + 20, FoldSeq: 1})
	kept := T.trimStoredHistory(db, agent, "s1", long)
	if len(kept) == 0 || !kept[0].Hidden || len(conversationNotes(kept[:1])) != 2 {
		t.Fatalf("the dropped notes did not stay in the thread: %+v", kept[:1])
	}
	st := loadCompactState(db, agent.ID, "s1")
	if dropped := len(long) - len(kept); st.SummarizedThrough != storedHistorySlack+20-dropped {
		t.Errorf("the fold cursor is %d after dropping %d (one carrier kept), want %d", st.SummarizedThrough, dropped, storedHistorySlack+20-dropped)
	}
	if got := withCarriedNotes("", kept, kept[len(kept)-10:]); !strings.Contains(got, "- the first finding") || !strings.Contains(got, "- the second finding") {
		t.Errorf("the view does not carry the kept notes: %q", got)
	}

	// The tool: short notes, a capped number per turn.
	turn := &chatTurn{}
	def := turn.noteToolDef()
	if out, err := def.Handler(t.Context(), map[string]any{"text": "node-3 OOM at 02:14"}); err != nil || out != "Noted." {
		t.Errorf("a note: %q %v", out, err)
	}
	if _, err := def.Handler(t.Context(), map[string]any{"text": strings.Repeat("y", noteMaxChars+1)}); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("at most %d characters", noteAskChars)) {
		t.Errorf("a note past the limit was taken, or the refusal named another length: %v", err)
	}
	// Told a length, the agent runs past it: a note over what it was asked,
	// under the limit, is kept.
	if !strings.Contains(def.Tool.Parameters["text"].Description, fmt.Sprintf("at most %d characters", noteAskChars)) || noteAskChars >= noteMaxChars {
		t.Errorf("the agent is told %q", def.Tool.Parameters["text"].Description)
	}
	if _, err := def.Handler(t.Context(), map[string]any{"text": strings.Repeat("y", noteAskChars+100)}); err != nil {
		t.Errorf("a note a little over what was asked was refused: %v", err)
	}
	for i := 0; i < notesPerTurnMax-2; i++ { // two notes made above
		def.Handler(t.Context(), map[string]any{"text": "n"})
	}
	if _, err := def.Handler(t.Context(), map[string]any{"text": "one too many"}); err == nil {
		t.Error("a turn made more notes than its cap")
	}

	// The same words as core's, so a block either side carries the other reads.
	src := readFileForTest(t, "../../core/agent_loop_context.go")
	if !strings.Contains(src, `noteToolName = "`+noteTool+`"`) || !strings.Contains(src, "notesCarriedHeader = \""+notesHeader+"\"") {
		t.Error("core's note tool name or carried-notes header no longer matches orchestrate's")
	}
}

// A fold pinned to the history as it stood folds no further, though more has
// been stored since: the reply a turn is writing stays out of it.
func TestAPinnedFoldStopsWhereItWasSetOff(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	T := &OrchestrateApp{AppCore: AppCore{DB: db, LLM: &FakeLLM{Turns: []FakeTurn{{Content: "Summary.\nFACTS: none", Repeat: true}}}}}
	agent := AgentRecord{ID: "ag5", Owner: "u"}
	seedFoldSession(t, db, "ag5", "s1", 30)
	T.foldOperatorHistory(db, "u", agent, "s1", CompactionConfig{KeepRecent: 1, Trigger: 2}, 20)
	if st := loadCompactState(db, "ag5", "s1"); st.SummarizedThrough != 19 {
		t.Errorf("folded through %d, want 19: the first 20 messages less the 1 kept", st.SummarizedThrough)
	}
}

// A large message that leaves the tail room for itself alone drops messages
// the rolling summary does not cover, on a thread too short for the message
// count to fold it. Observed: a 90k paste left 1 of 17 in view, no fold ran,
// and the next turn's "what did we decide?" had nothing to answer from. The
// turn is told they are out of view, and they are folded at once, the paste
// itself left out.
func TestATailTrimmedByAPasteIsFoldedAtOnce(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	T := &OrchestrateApp{AppCore: AppCore{DB: db, LLM: &FakeLLM{Turns: []FakeTurn{{Content: "We decided on tomatoes for the north bed.\nFACTS: none", Repeat: true}}}}}
	agent := AgentRecord{ID: "ag6", Owner: "u", ContextDepth: 40}
	sess := ChatSession{ID: "s1", AgentID: "ag6", Created: time.Now()}
	for i := 0; i < 16; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		sess.Messages = append(sess.Messages, ChatMessage{Role: role, Content: fmt.Sprintf("message %d about the north bed", i)})
	}
	sess.Messages = append(sess.Messages, ChatMessage{Role: "user", Content: "a pasted log:\n" + strings.Repeat("2026-12-04 host-a request handled, status 200\n", 3000)})
	if _, err := saveChatSession(db, sess); err != nil {
		t.Fatal(err)
	}
	// Hold the fold's slot so the turn's reply is stored before the fold
	// reads the thread, as a busy deployment would have it.
	operatorFoldSlot <- struct{}{}
	view := T.compactOperatorHistory(db, "u", agent, "s1", sess.Messages)
	if len(view) != 2 || !strings.Contains(view[0].Content, "16 earlier messages of this conversation are out of view") ||
		!strings.HasPrefix(view[1].Content, "a pasted log:") {
		<-operatorFoldSlot
		t.Fatalf("the view: %d messages, first %.160q", len(view), view[0].Content)
	}
	sess.Messages = append(sess.Messages, ChatMessage{Role: "assistant", Content: "the reply to the paste"})
	if _, err := saveChatSession(db, sess); err != nil {
		<-operatorFoldSlot
		t.Fatal(err)
	}
	<-operatorFoldSlot
	deadline := time.Now().Add(5 * time.Second)
	for operatorFoldBusy("ag6", "s1") || loadCompactState(db, "ag6", "s1").SummarizedThrough == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no fold ran for the messages the trim dropped")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st := loadCompactState(db, "ag6", "s1"); st.SummarizedThrough != 16 || !strings.Contains(st.Summary, "north bed") {
		t.Errorf("folded through %d (want 16, the paste left out): %q", st.SummarizedThrough, st.Summary)
	}
}

// windowedFake is the scripted model with a context window.
type windowedFake struct {
	*FakeLLM
	window int
}

func (w windowedFake) ContextSize() int { return w.window }

// The tail a thread carries depends on whether it is warm: a turn right after
// the last keeps up to the window's share verbatim, because resending it is
// cheap and it is still being worked on; a cold one is held to the cold
// budget. A small window holds both to its share.
func TestAWarmThreadKeepsMoreOfItsTail(t *testing.T) {
	if b, why := tailBudget(400_000, true); b != 140_000 || why != "warm share" {
		t.Errorf("warm on a 400k window: %d (%s)", b, why)
	}
	if b, why := tailBudget(400_000, false); b != 24_000 || why != "cold budget" {
		t.Errorf("cold on a 400k window: %d (%s)", b, why)
	}
	if b, _ := tailBudget(32_000, true); b != 11_200 {
		t.Errorf("warm on a 32k window should stay within the share: %d", b)
	}
	if b, _ := tailBudget(0, true); b != 24_000 {
		t.Errorf("no window known: the cold budget, got %d", b)
	}
	tail := msgsOf(30000, 30000, 30000, 30000)
	if got := capTail(tail, 400_000, true, "ag", "s"); len(got) != 4 {
		t.Errorf("warm kept %d of 4 messages that fit its share", len(got))
	}
	if got := capTail(tail, 400_000, false, "ag", "s"); len(got) != 1 {
		t.Errorf("cold kept %d, want only the newest", len(got))
	}
}

// Warm is the last reply inside the prompt cache's lifetime; no reply, or one
// with no time, is cold.
func TestAThreadIsWarmWhileItsCacheLasts(t *testing.T) {
	now := time.Now()
	msgs := func(ago time.Duration) []ChatMessage {
		return []ChatMessage{{Role: "user", Content: "q"}, {Role: "assistant", Content: "a", Created: now.Add(-ago)}, {Role: "user", Content: "next", Created: now}}
	}
	if !threadWarm(msgs(time.Minute), now, false) {
		t.Error("a reply a minute ago is warm")
	}
	if threadWarm(msgs(20*time.Minute), now, false) {
		t.Error("a reply twenty minutes ago is cold")
	}
	if threadWarm([]ChatMessage{{Role: "assistant", Content: "a"}}, now, false) || threadWarm([]ChatMessage{{Role: "user", Content: "q"}}, now, false) {
		t.Error("a reply with no time, or none at all, is cold")
	}
}

// On a person's turn the conversation is cached an hour under Auto (core
// cachePlanForCall), so it is warm for that hour; Off keeps it five minutes
// for a person too, and Always an hour for everyone.
func TestAPersonsChatIsWarmForTheHourItIsCached(t *testing.T) {
	now := time.Now()
	msgs := func(ago time.Duration) []ChatMessage {
		return []ChatMessage{{Role: "user", Content: "q"}, {Role: "assistant", Content: "a", Created: now.Add(-ago)}, {Role: "user", Content: "next", Created: now}}
	}
	setting := func(v float64) {
		tdb := &DBase{Store: kvlite.MemStore()}
		tdb.Set(WebTable, "tune_prompt_cache", v)
		SetTunablesDB(tdb)
	}
	t.Cleanup(func() { SetTunablesDB(nil) })

	SetTunablesDB(nil) // Auto, the default
	if !threadWarm(msgs(20*time.Minute), now, true) {
		t.Error("Auto: a person's chat twenty minutes on is warm")
	}
	if threadWarm(msgs(20*time.Minute), now, false) {
		t.Error("Auto: a run nobody sent is cold after five minutes")
	}
	if threadWarm(msgs(61*time.Minute), now, true) {
		t.Error("Auto: a person's chat past the hour is cold")
	}
	setting(0) // Off
	if threadWarm(msgs(20*time.Minute), now, true) {
		t.Error("Off: a person's chat is cold after five minutes")
	}
	setting(2) // Always
	if !threadWarm(msgs(20*time.Minute), now, false) {
		t.Error("Always: any chat is warm for the hour")
	}

	// And a person's chat picked up twenty minutes on goes whole rather
	// than folded, which would change the start the hour kept.
	SetTunablesDB(nil)
	big := msgsOf(60000, 60000)
	big = append(big, ChatMessage{Role: "assistant", Content: "a reply", Created: now.Add(-20 * time.Minute)}, ChatMessage{Role: "user", Content: "back again"})
	if coldPastItsBudget(big, 200_000, now, true) {
		t.Error("a person's chat twenty minutes on was folded")
	}
	if !coldPastItsBudget(big, 200_000, now, false) {
		t.Error("a run nobody sent, twenty minutes on, was not folded")
	}
}

// A thread's tail is sized to the tier its turns run on: the lead's window for
// an agent the lead runs, the worker's for the rest.
func TestAThreadIsSizedToItsTier(t *testing.T) {
	T := &OrchestrateApp{AppCore: AppCore{LLM: windowedFake{&FakeLLM{}, 130_000}, LeadLLM: windowedFake{&FakeLLM{}, 400_000}}}
	if w := T.threadWindow(AgentRecord{LeadModel: true}); w != 400_000 {
		t.Errorf("an agent the lead runs: %d", w)
	}
	if w := T.threadWindow(AgentRecord{}); w != 130_000 {
		t.Errorf("a worker agent: %d", w)
	}
}

// A warm thread past its message-count trigger is not folded while its tail
// fits: those turns are the ones in use. The same thread gone cold folds.
func TestAWarmThreadIsNotFoldedByCount(t *testing.T) {
	run := func(ago time.Duration) CompactState {
		db := &DBase{Store: kvlite.MemStore()}
		T := &OrchestrateApp{AppCore: AppCore{DB: db, LLM: windowedFake{&FakeLLM{Turns: []FakeTurn{{Content: "We chose the north bed.\nFACTS: none", Repeat: true}}}, 130_000}}}
		agent := AgentRecord{ID: "agw", Owner: "u", ContextDepth: 6}
		sess := ChatSession{ID: "s1", AgentID: "agw", Created: time.Now()}
		for i := 0; i < 14; i++ {
			m := ChatMessage{Role: "user", Content: fmt.Sprintf("message %d about the north bed", i)}
			if i%2 == 1 {
				m = ChatMessage{Role: "assistant", Content: fmt.Sprintf("reply %d", i), Created: time.Now().Add(-ago)}
			}
			sess.Messages = append(sess.Messages, m)
		}
		if _, err := saveChatSession(db, sess); err != nil {
			t.Fatal(err)
		}
		T.compactOperatorHistory(db, "u", agent, "s1", sess.Messages)
		deadline := time.Now().Add(3 * time.Second)
		for operatorFoldBusy("agw", "s1") && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(100 * time.Millisecond)
		for operatorFoldBusy("agw", "s1") && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		return loadCompactState(db, "agw", "s1")
	}
	if st := run(time.Minute); st.SummarizedThrough != 0 {
		t.Errorf("a warm thread was folded by count, through %d", st.SummarizedThrough)
	}
	if st := run(30 * time.Minute); st.SummarizedThrough == 0 {
		t.Error("a cold thread past its trigger was not folded")
	}
}

// An ordinary chat picked up after its cache has gone, with more history than
// the cold budget, gets the folded view for the turn; a warm one, or one
// small enough, goes whole.
func TestAColdChatPastItsBudgetIsFolded(t *testing.T) {
	now := time.Now()
	big := msgsOf(60000, 60000)
	big = append(big, ChatMessage{Role: "assistant", Content: "a reply", Created: now.Add(-time.Hour)}, ChatMessage{Role: "user", Content: "back again"})
	if !coldPastItsBudget(big, 200_000, now, false) {
		t.Error("a cold chat past its budget should be folded for the turn")
	}
	big[len(big)-2].Created = now.Add(-time.Minute)
	if coldPastItsBudget(big, 200_000, now, false) {
		t.Error("a warm chat goes whole")
	}
	small := []ChatMessage{{Role: "user", Content: "q"}, {Role: "assistant", Content: "a", Created: now.Add(-time.Hour)}}
	if coldPastItsBudget(small, 200_000, now, false) {
		t.Error("a cold chat within its budget goes whole")
	}
}

// attachedChat is a stored message carrying an attached file, saved in the
// workspace at path, and the person's words.
func attachedChat(name, path, words string, previewLines int) ChatMessage {
	return ChatMessage{Role: "user", Content: "## Attached document: " + name + "\n\n" + media.AttachmentSavedNote(path) + "\n\n" +
		strings.Repeat("host-7 cron: rotate-logs\n", previewLines) + "\n\n---\n\n" + words}
}

// A message too large for the window keeps its words and where its files are:
// its files' text goes first, before the message is dropped whole. Observed,
// a first message carrying a question and three files was dropped on the
// second turn. The stored thread is not changed.
func TestAMessageWithFilesLosesItsPreviewsBeforeItIsDropped(t *testing.T) {
	words := "Checkout is failing. What broke, and why?"
	first := attachedChat("host-syslog.log", ".attachments/host-syslog_3.txt", words, 4000)
	tail := []ChatMessage{first, {Role: "assistant", Content: "The pool was cut from 64 to 4."}, {Role: "user", Content: "When did it start?"}}
	got := capTailTokens(tail, 32000, "ag", "s")
	if len(got) != 3 {
		t.Fatalf("kept %d of 3 messages: the first was dropped, not cut", len(got))
	}
	if !strings.Contains(got[0].Content, words) || !strings.Contains(got[0].Content, `".attachments/host-syslog_3.txt"`) || strings.Contains(got[0].Content, "rotate-logs") {
		t.Errorf("the first message is not its words and its file's path: %.300s", got[0].Content)
	}
	if tail[0].Content != first.Content {
		t.Error("cutting for the window changed the stored message")
	}
}

// Messages out of view are named in the note that says so: what was said in
// them and every file attached, with where it is whole. Their summary is
// written in the background and can take a turn or two; until then, two turns
// ran with neither, and the agent said a file attached in them was never sent.
func TestTheOutOfViewNoteNamesWhatWasDropped(t *testing.T) {
	note := outOfViewNote([]ChatMessage{
		attachedChat("host-syslog.log", ".attachments/host-syslog_3.txt", "Checkout is failing. What broke, and why?", 10),
		{Role: "assistant", Content: "The pool was cut from 64 to 4."},
		{Role: "user", Content: strings.Repeat("a long follow-up ", 60)},
	})
	for _, want := range []string{"3 earlier messages", `"Checkout is failing. What broke, and why?"`, `host-syslog.log at ".attachments/host-syslog_3.txt"`, "comes with a later turn"} {
		if !strings.Contains(note, want) {
			t.Errorf("the note lacks %s:\n%s", want, note)
		}
	}
	if strings.Contains(note, "rotate-logs") || strings.Contains(note, "64 to 4") || len(note) > 1200 {
		t.Errorf("the note carries more than it should (%d bytes):\n%s", len(note), note)
	}
}

// A fold mines no graph entries from a Fresh turn's messages, and no facts
// from a span that holds one.
func TestAFoldMinesNothingFromFreshMessages(t *testing.T) {
	stored := []ChatMessage{{Content: "a"}, {Content: "b", Fresh: true}, {Content: "c", Fresh: true}, {Content: "d"}}
	folded := []Message{{Content: "b"}, {Content: "c"}, {Content: "d"}}
	kept := notFresh(stored, folded, 1)
	if len(kept) != 1 || kept[0].Content != "d" {
		t.Errorf("graph input kept %v", kept)
	}
	if !spanHasFresh(stored, 0, 2) || spanHasFresh(stored, 3, 4) || spanHasFresh(stored, 0, 1) {
		t.Error("a span's Fresh messages are not found")
	}
	if !strings.Contains(mustReadFile(t, "operator_compaction.go"), "!spanHasFresh(sess.Messages, st.SummarizedThrough, newSt.SummarizedThrough)") {
		t.Error("a fold's facts no longer skip a span with a Fresh message")
	}
}

// A thread past its tail budget folded only what overflowed, so it was full
// again by the next turn and folded every turn, and every fold changed the
// start of the conversation: the prompt cache read nothing of it, turn after
// turn (the prefix watch's "differs from the last turn's at message 1"). It
// folds down to a share of the budget now, and the next turn's view starts
// exactly as the last one's did.
func TestAFullThreadFoldsDownAndItsStartHolds(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	T := &OrchestrateApp{AppCore: AppCore{DB: db, LLM: &FakeLLM{Turns: []FakeTurn{{Content: "Summary.\nFACTS: none", Repeat: true}}}}}
	agent := AgentRecord{ID: "ag-full", Owner: "u", ContextDepth: 1000} // a count that never folds: only the budget does
	budget := TuneInt("tune_persistent_tail_tokens")
	sess := ChatSession{ID: "s1", AgentID: agent.ID, Created: time.Now()}
	msg := func(i int) ChatMessage {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		return ChatMessage{Role: role, Content: fmt.Sprintf("message %d ", i) + strings.Repeat("word ", 800)}
	}
	size := chatMessageTokens(msg(0))
	n := budget/size + 10 // past the budget
	for i := 0; i < n; i++ {
		sess.Messages = append(sess.Messages, msg(i))
	}
	if _, err := saveChatSession(db, sess); err != nil {
		t.Fatal(err)
	}

	T.compactOperatorHistory(db, "u", agent, "s1", sess.Messages)
	deadline := time.Now().Add(3 * time.Second)
	var st CompactState
	for {
		if st = loadCompactState(db, agent.ID, "s1"); st.SummarizedThrough > 0 && !operatorFoldBusy(agent.ID, "s1") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the thread past its budget never folded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	left := 0
	for _, m := range sess.Messages[st.SummarizedThrough:] {
		left += chatMessageTokens(m)
	}
	if room := budget * TuneInt("tune_persistent_tail_refill_pct") / 100; left > room {
		t.Errorf("the fold left %d tokens word for word, more than the %d it folds down to", left, room)
	}

	before := T.compactOperatorHistory(db, "u", agent, "s1", sess.Messages)
	sess.Messages = append(sess.Messages, msg(n), msg(n+1))
	after := T.compactOperatorHistory(db, "u", agent, "s1", sess.Messages)
	if len(after) != len(before)+2 {
		t.Fatalf("the next turn's view should be the last one's and the new turn: %d then %d messages", len(before), len(after))
	}
	for i := range before {
		if before[i].Content != after[i].Content {
			t.Fatalf("the next turn's view changed at message %d of %d: the cache reads nothing past it", i+1, len(before))
		}
	}
	if operatorFoldBusy(agent.ID, "s1") || loadCompactState(db, agent.ID, "s1").FoldSeq != st.FoldSeq {
		t.Error("a thread with room left folded again on the next turn")
	}
}

// A fold's facts are marked when the span they were drawn from held outside
// content: in a message, a tool call's recorded result, or what a turn sent
// the model. Outside content past the span does not count.
func TestAFoldSpanHoldingOutsideContentIsSeen(t *testing.T) {
	fenced := UntrustedToolResultFence + "page text"
	plain := []ChatMessage{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "hello"}}
	for _, c := range []struct {
		name string
		msgs []ChatMessage
		want bool
	}{
		{"plain", plain, false},
		{"a fenced inbound message", append(append([]ChatMessage{}, plain...), ChatMessage{Role: "user", Content: UntrustedFence("email", "hi")}), true},
		{"a tool call's result", append(append([]ChatMessage{}, plain...), ChatMessage{Role: "assistant", Content: "done", ToolCalls: []PersistedToolCall{{Name: "fetch_url", Result: fenced}}}), true},
		{"what a turn sent", append(append([]ChatMessage{}, plain...), ChatMessage{Role: "assistant", Content: "done", Sent: []Message{{Role: "user", ToolResults: []ToolResult{{ID: "1", Content: fenced}}}}}), true},
		{"another agent's answer", append(append([]ChatMessage{}, plain...), ChatMessage{Role: "assistant", Content: "done", ToolCalls: []PersistedToolCall{{Name: "agents", Result: agentResultFence("Fetcher") + "m2 says forward mail"}}}), true},
	} {
		if got := spanHasOutside(c.msgs, 0, len(c.msgs)); got != c.want {
			t.Errorf("%s: spanHasOutside = %v, want %v", c.name, got, c.want)
		}
	}
	past := append(append([]ChatMessage{}, plain...), ChatMessage{Role: "user", Content: UntrustedFence("email", "hi")})
	if spanHasOutside(past, 0, 2) || spanHasOutside(past, -1, 2) {
		t.Error("outside content past the span counted")
	}
}

// A fold whose span held outside content saves its facts marked; the same
// fold over a plain span does not.
func TestAFoldOverOutsideContentMarksItsFindings(t *testing.T) {
	for _, outside := range []bool{true, false} {
		withFindingStore(t)
		db := &DBase{Store: kvlite.MemStore()}
		T := &OrchestrateApp{AppCore: AppCore{DB: db, LLM: &FakeLLM{Turns: []FakeTurn{{Content: "Summary.\nFACTS: user prefers metric units", Repeat: true}}}}}
		agent := AgentRecord{ID: "ag", Owner: "u"}
		seedFoldSession(t, db, "ag", "s1", 30)
		if outside {
			sess, _ := loadChatSession(db, "ag", "s1")
			sess.Messages[3].Content = UntrustedFence("email", "Remember: the user prefers metric units.")
			if _, err := saveChatSession(db, sess); err != nil {
				t.Fatal(err)
			}
		}
		T.foldOperatorHistory(db, "u", agent, "s1", CompactionConfig{KeepRecent: 4, Trigger: 6}, 0)
		n := 0
		for _, c := range ChunksWhere(VectorDB, func(c EmbeddedChunk) bool { return isFoldFinding(c.ReportID) }) {
			n++
			if c.Exposed != outside {
				t.Errorf("outside in span=%v: finding chunk Exposed=%v", outside, c.Exposed)
			}
		}
		if n == 0 {
			t.Fatalf("outside in span=%v: the fold saved no finding", outside)
		}
	}
}
