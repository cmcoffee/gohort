package orchestrate

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notes"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A scheduled run's track keeps the TASK's entries, beside its notes: what one
// run sets the next finds, the run's prompt carries how many, and the entries
// end with the task.
func TestATaskKeepsItsTrackedEntriesBesideItsNotes(t *testing.T) {
	root := pinRootDB(t)
	tn := newTaskNotes(notes.TaskSurfaceStanding, "dale", "engage")
	tools := tn.tool()
	if len(tools) != 2 || tools[0].Tool.Name != "update_notes" || tools[1].Tool.Name != "track" {
		t.Fatalf("a fire's notes tools: %v", trackToolNames(tools))
	}
	track := tools[1].Handler
	out, err := track(t.Context(), map[string]any{"action": "set", "entries": []any{
		map[string]any{"key": "post:490a7b72", "value": "replied"},
		map[string]any{"key": "post:11", "value": "skip: 3 tries"},
	}})
	if err != nil || !strings.HasPrefix(out, "Tracked 2 (2 new). 2 of 2000 held.") {
		t.Fatalf("set: %q %v", out, err)
	}
	if out, _ := track(t.Context(), map[string]any{"action": "set", "key": "post:11", "value": "skip"}); !strings.HasPrefix(out, "Tracked 1 (0 new).") {
		t.Errorf("setting a key again: %q", out)
	}
	out, err = tn.tool()[1].Handler(t.Context(), map[string]any{"action": "check", "keys": []any{"post:490a7b72", "post:99"}})
	if err != nil || !strings.HasPrefix(out, "1 of 2 tracked:\npost:490a7b72 = replied (set ") || !strings.HasSuffix(out, "post:99: not tracked") {
		t.Errorf("the next run's check: %q %v", out, err)
	}
	if got := tn.block(); !strings.HasSuffix(got, notes.TrackedLine(2)) {
		t.Errorf("the run's prompt does not say how many it holds: %q", got)
	}
	if out, _ := track(t.Context(), map[string]any{"action": "list", "prefix": "post:"}); !strings.HasPrefix(out, "1 to 2 of 2, newest first:\npost:11 = skip") {
		t.Errorf("list: %q", out)
	}
	if n := notes.CountTracked(root, factsNamespace("engage")); n != 0 {
		t.Errorf("a task's entries reached an agent's: %d", n)
	}
	tn.drop()
	if n := notes.CountTracked(root, tn.ns); n != 0 {
		t.Errorf("the entries outlived the task: %d", n)
	}
}

// A refused write says why and keeps nothing; an unknown action names the
// four there are.
func TestTrackSaysWhatItRefused(t *testing.T) {
	pinRootDB(t)
	track := newTaskNotes(notes.TaskSurfaceMonitor, "dale", "pr-12").tool()[1].Handler
	if _, err := track(t.Context(), map[string]any{"action": "set", "key": "doc", "value": strings.Repeat("v", notes.TrackedValueCap+1)}); err == nil || !strings.HasPrefix(err.Error(), "not saved: ") {
		t.Errorf("an over-long value: %v", err)
	}
	if _, err := track(t.Context(), map[string]any{"action": "add"}); err == nil || !strings.Contains(err.Error(), "check, set, remove, list") {
		t.Errorf("an unknown action: %v", err)
	}
	if _, err := track(t.Context(), map[string]any{"action": "check"}); err == nil {
		t.Error("a check with no keys answered")
	}
}

// Any other run gets the agent's own entries, in its memory store; a fire and
// a sub-agent inside one get none, so no errand writes another's ledger. An
// entry the owner set says so.
func TestAnAgentsOwnTrackIsNotOnAFire(t *testing.T) {
	pinRootDB(t)
	udb := &DBase{Store: kvlite.MemStore()}
	turn := &chatTurn{user: "dale", udb: udb, agent: AgentRecord{ID: "relay"}, ctx: context.Background()}
	tools := turn.trackToolForTurn()
	if len(tools) != 1 || tools[0].Tool.Name != "track" {
		t.Fatalf("an agent's turn: %v", trackToolNames(tools))
	}
	byOwner := context.WithValue(t.Context(), trackedByPersonKey{}, true)
	if _, err := tools[0].Handler(byOwner, map[string]any{"action": "set", "key": "chat:family", "value": "muted"}); err != nil {
		t.Fatal(err)
	}
	e := notes.CheckTracked(udb, factsNamespace("relay"), []string{"chat:family"})["chat:family"]
	if e.Value != "muted" || e.By != notes.TrackedByPerson {
		t.Errorf("the agent's entry: %+v", e)
	}
	turn.ctx = withTaskNotes(context.Background(), newTaskNotes(notes.TaskSurfaceStanding, "dale", "engage"))
	if got := turn.trackToolForTurn(); len(got) != 0 {
		t.Errorf("a fire also got the agent's own track: %v", trackToolNames(got))
	}
}

// The agent's own track waits behind load_tool and its name is the
// framework's.
func TestTrackIsOnDemandAndReserved(t *testing.T) {
	if !onDemandTools["track"] {
		t.Error("the agent's track is in every catalog inline")
	}
	if !IsReservedToolName("track") {
		t.Error("a custom tool can take the name track")
	}
	if !graphUngroundingTools["track"] {
		t.Error("a reply that only checked its own entries counts as having read something")
	}
}

func trackToolNames(tools []AgentToolDef) []string {
	var out []string
	for _, td := range tools {
		out = append(out, td.Tool.Name)
	}
	return out
}

// The index line an agent sees before loading it says what it is on its own.
func TestTrackReadsWholeInTheLoadIndex(t *testing.T) {
	line := deferredIndexLine(trackToolDef(trackedScope{}))
	if line != "- `track` Your ledger: exact entries by key, such as items handled or ids to skip.\n" {
		t.Errorf("index line: %q", line)
	}
}
