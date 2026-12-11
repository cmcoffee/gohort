package core

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func failMsg(id, content string) Message {
	return Message{Role: "user", ToolResults: []ToolResult{{ID: id, Content: content, IsError: true}}}
}

const collapseErr = "Error: url is required for mark_notifications_read dispatch"

// TestCollapseKeepsFirstAndRewritesMiddles pins the core damper contract:
// duplicate failure results collapse to the marker, the FIRST occurrence
// keeps its full text, and keepLast additionally preserves the newest copy.
func TestCollapseKeepsFirstAndRewritesMiddles(t *testing.T) {
	shape := normalizeFailureShape(collapseErr)
	if shape == "" {
		t.Fatal("fixture error must produce a shape")
	}
	hist := []Message{failMsg("a", collapseErr), failMsg("b", collapseErr), failMsg("c", collapseErr), failMsg("d", collapseErr)}

	// keepLast=false (live turn: the current round's copy is appended after
	// the sweep) — everything after the first collapses.
	n := collapseRepeatedFailureResults(hist, shape, false)
	if n != 3 {
		t.Fatalf("want 3 collapsed, got %d", n)
	}
	if hist[0].ToolResults[0].Content != collapseErr {
		t.Fatalf("first occurrence must keep full text; got %q", hist[0].ToolResults[0].Content)
	}
	for i := 1; i < 4; i++ {
		if hist[i].ToolResults[0].Content != collapsedFailureMarker(shape) {
			t.Fatalf("occurrence %d should be the marker; got %q", i, hist[i].ToolResults[0].Content)
		}
		if !hist[i].ToolResults[0].IsError {
			t.Fatalf("collapse must not flip IsError")
		}
	}
	// Idempotent: markers no longer match the shape, so a second sweep is a
	// no-op instead of a marker-of-marker cascade.
	if again := collapseRepeatedFailureResults(hist, shape, false); again != 0 {
		t.Fatalf("second sweep should collapse nothing, got %d", again)
	}
}

// TestCollapseIncomingKeepsNewest pins the loop-start variant: incoming
// history keeps the first AND the newest full copy (the newest is the
// current state), collapsing only the middle of the wall.
func TestCollapseIncomingKeepsNewest(t *testing.T) {
	hist := []Message{failMsg("a", collapseErr), failMsg("b", collapseErr), failMsg("c", collapseErr), failMsg("d", collapseErr)}
	if n := collapseIncomingFailureStreaks(hist); n != 2 {
		t.Fatalf("want 2 collapsed (middle two), got %d", n)
	}
	if hist[0].ToolResults[0].Content != collapseErr || hist[3].ToolResults[0].Content != collapseErr {
		t.Fatal("first and newest occurrences must keep full text")
	}
	marker := collapsedFailureMarker(normalizeFailureShape(collapseErr))
	if hist[1].ToolResults[0].Content != marker || hist[2].ToolResults[0].Content != marker {
		t.Fatal("middle occurrences should be markers")
	}
	// Below the threshold nothing collapses — five distinct failures are five
	// facts, not a streak.
	distinct := []Message{failMsg("a", "Error: connection refused to host alpha-system"), failMsg("b", "Error: certificate expired on beta-service endpoint")}
	if n := collapseIncomingFailureStreaks(distinct); n != 0 {
		t.Fatalf("distinct failures must not collapse; got %d", n)
	}
}

// TestCollapseClonesSharedBackingArrays pins the copy-on-write contract:
// RunAgentLoop's history is a shallow copy of the caller's messages, so the
// rewrite must never reach the caller's ToolResults.
func TestCollapseClonesSharedBackingArrays(t *testing.T) {
	caller := []Message{failMsg("a", collapseErr), failMsg("b", collapseErr), failMsg("c", collapseErr)}
	hist := make([]Message, len(caller))
	copy(hist, caller) // shallow — ToolResults backing arrays shared
	if n := collapseRepeatedFailureResults(hist, normalizeFailureShape(collapseErr), false); n != 2 {
		t.Fatalf("want 2 collapsed, got %d", n)
	}
	for i, m := range caller {
		if m.ToolResults[0].Content != collapseErr {
			t.Fatalf("caller's message %d was mutated through the shared backing array: %q", i, m.ToolResults[0].Content)
		}
	}
}

// TestRetireResolvedFailureResults pins the success half: once the tool
// works, ALL its prior failure results (first included) become resolved
// markers naming the tool.
func TestRetireResolvedFailureResults(t *testing.T) {
	hist := []Message{failMsg("a", collapseErr), failMsg("b", collapseErr)}
	shapes := map[string]bool{normalizeFailureShape(collapseErr): true}
	if n := retireResolvedFailureResults(hist, shapes, "mark_notifications_read"); n != 2 {
		t.Fatalf("want 2 retired, got %d", n)
	}
	for i := range hist {
		got := hist[i].ToolResults[0].Content
		if !strings.Contains(got, "SUCCEEDED") || !strings.Contains(got, "mark_notifications_read") {
			t.Fatalf("occurrence %d should be a resolved marker naming the tool; got %q", i, got)
		}
	}
	// A failure shape from a DIFFERENT tool stays untouched.
	other := []Message{failMsg("x", "Error: connection refused to host alpha-system")}
	if n := retireResolvedFailureResults(other, shapes, "mark_notifications_read"); n != 0 {
		t.Fatalf("unrelated failure must not be retired; got %d", n)
	}
}

// A note trimmed at its end to get under a length limit keeps its first 200
// characters, which is all formatArgs shows. The repeat guards keyed on that
// alone, so shorter and shorter attempts counted as identical failures. The
// key now carries a hash of the whole arguments.
func TestACallChangedPastItsFirst200CharactersIsADifferentCall(t *testing.T) {
	head := strings.Repeat("in flight: the export, then the report. ", 10)
	a := map[string]any{"text": head + strings.Repeat("x", 900)}
	b := map[string]any{"text": head + strings.Repeat("x", 850)}
	if formatArgs(a) != formatArgs(b) {
		t.Fatal("fixture: the two calls must read the same to formatArgs")
	}
	if callSig("update_notes", a) == callSig("update_notes", b) {
		t.Error("calls differing past 200 characters must not share a key")
	}
	same := map[string]any{"text": head + strings.Repeat("x", 900)}
	if callSig("update_notes", a) != callSig("update_notes", same) {
		t.Error("the same call must keep the same key, or the guard never fires")
	}
	two := map[string]any{"a": "1", "b": "2"}
	owt := map[string]any{"b": "2", "a": "1"}
	if callSig("t", two) != callSig("t", owt) {
		t.Error("the key must not depend on argument order")
	}

	// What a person sees of a carried failure is unchanged, for new keys and
	// for keys stored before the hash.
	if got := readableFailureSig(callSig("get_post", map[string]any{"id": "7"}), 2); got != "get_post(id: 7) ×2" {
		t.Errorf("readable = %q", got)
	}
	if got := readableFailureSig("get_post\x00id: 7", 2); got != "get_post(id: 7) ×2" {
		t.Errorf("readable, old key = %q", got)
	}
}

// The loop itself: a model converging on a fix by trimming the end of a long
// argument is allowed to get there, and a model repeating the very same call
// is still stopped.
func TestTheLoopLetsAShrinkingRetryThroughAndStillStopsARepeat(t *testing.T) {
	const limit = 1500
	head := strings.Repeat("working on the quarterly export. ", 10)
	run := func(lengths []int) (ran int, stopped bool) {
		// One count across both tiers: each stub numbers its own replies,
		// and the loop can move from one to the other mid-turn.
		asked := 0
		app, _ := withTierStubs(t, "test.shrink", func(int) []ToolCall {
			asked++
			n := asked
			if n > len(lengths) {
				return nil
			}
			text := head + strings.Repeat("y", lengths[n-1]-len(head))
			return []ToolCall{{ID: fmt.Sprintf("c%d", n), Name: "save_note", Args: map[string]any{"text": text}}}
		})
		_, history, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "note it"}}, AgentLoopConfig{
			MaxRounds: len(lengths) + 2, RouteKey: "test.shrink",
			Tools: []AgentToolDef{{
				Tool: Tool{Name: "save_note", Description: "save a note", Parameters: map[string]ToolParam{"text": {Type: "string", Description: "the note"}}},
				Handler: func(_ context.Context, args map[string]any) (string, error) {
					ran++
					if n := len(args["text"].(string)); n > limit {
						return "", fmt.Errorf("notes are %d characters, over the %d limit", n, limit)
					}
					return "saved", nil
				},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range history {
			for _, r := range m.ToolResults {
				if strings.HasPrefix(r.Content, guardStopPrefix) {
					stopped = true
				}
			}
		}
		return ran, stopped
	}

	// The logged case: 1,575, 1,532, 1,514 were refused and the fourth try
	// was blocked as a repeat. Every attempt now reaches the tool.
	if ran, stopped := run([]int{1575, 1532, 1514, 1502, 1480}); ran != 5 || stopped {
		t.Errorf("shrinking retries: ran %d of 5, stopped=%v; each attempt is a different call", ran, stopped)
	}
	// Four identical calls: the fourth is the one the guard refuses.
	if ran, stopped := run([]int{1600, 1600, 1600, 1600}); ran != repeatFailLimit || !stopped {
		t.Errorf("identical retries: ran %d, stopped=%v; want %d runs and a stop", ran, stopped, repeatFailLimit)
	}
}
