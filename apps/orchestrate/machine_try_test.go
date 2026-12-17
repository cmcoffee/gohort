package orchestrate

// The rehearsal panel. What it can show, and — the part that matters —
// what it cannot.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
)

// A rehearsal must not read as evidence for the one thing it cannot
// test. change_phase is decided INSIDE a resident step's turn, and a dry
// run does not run the step it lands in — so a machine whose arms are
// kept apart by exits_to rehearses identically whether the bound is
// working or missing entirely.
func TestTheRehearsalSaysWhatItCannotShow(t *testing.T) {
	plain := MachineDef{Name: "P", Start: "a", Phases: []MachinePhase{
		{Name: "a", Prompt: "x", Next: "b"}, {Name: "b", Prompt: "y", Resident: true}}}
	if c := tryCaveat(plain); strings.Contains(c, "change_phase") {
		t.Errorf("a machine that bounds nothing should not be warned about a bound:\n%s", c)
	}
	bounded := MachineDef{Name: "B", Start: "a", Phases: []MachinePhase{
		{Name: "a", Prompt: "x", Next: "left"},
		{Name: "left", Prompt: "y", Resident: true, ExitsTo: []string{"a"}}}}
	c := tryCaveat(bounded)
	if !strings.Contains(c, "change_phase") || !strings.Contains(c, "exits_to") {
		t.Errorf("staying put would read as a passing result:\n%s", c)
	}
	// And it still says what the rehearsal DOES cover, or the reader
	// concludes the whole thing proves nothing.
	if !strings.Contains(c, "Guards ARE judged") {
		t.Errorf("the caveat should say what is exercised too:\n%s", c)
	}
	if !strings.Contains(c, "no tools") {
		t.Errorf("the constant limits should survive:\n%s", c)
	}
}

// --- the door for a machine that RUNS ----------------------------------

// A conversational machine has nowhere for a run to land, and the refusal
// says which of the two doors this machine has.
func TestRunRefusesAConversationalMachine(t *testing.T) {
	app, udb, user := newTestOrchestrate(t)
	def := SaveMachineDef(udb, MachineDef{Owner: user, Name: "Chatty", Start: "talk",
		Phases: []MachinePhase{{Name: "talk", Prompt: "hi", Resident: true}}})

	r := httptest.NewRequest("POST", "/api/machines/"+def.ID+"/runs/stream", strings.NewReader(`{"input":"go"}`))
	w := httptest.NewRecorder()
	app.handleMachineRuns(w, asUser(r, user), udb, user, def, "stream")

	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Test Run") {
		t.Errorf("the refusal should name the door this machine DOES have: %s", w.Body.String())
	}
}

// A machine with outstanding problems says so where somebody can act on
// it, rather than failing three layers down with the same information.
func TestRunReportsTheChecklistRatherThanFailing(t *testing.T) {
	app, udb, user := newTestOrchestrate(t)
	// Unattended, but nothing finishes it: every step hands on.
	def := SaveMachineDef(udb, MachineDef{Owner: user, Name: "Spin", Start: "a", Unattended: true,
		Phases: []MachinePhase{
			{Name: "a", Prompt: "x", Next: "b"},
			{Name: "b", Prompt: "y", Next: "a"},
		}})

	r := httptest.NewRequest("POST", "/api/machines/"+def.ID+"/runs/stream", strings.NewReader(`{"input":"go"}`))
	w := httptest.NewRecorder()
	app.handleMachineRuns(w, asUser(r, user), udb, user, def, "stream")

	if w.Code != http.StatusBadRequest {
		t.Fatalf("want a refusal naming the problem, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "will not run yet") {
		t.Errorf("the refusal should carry the first problem: %s", w.Body.String())
	}
}

// Past runs are listed even for a machine that could not start a new one:
// the history is the record of what it did, not a control.
func TestRunSessionsListIsServedForAnyMachine(t *testing.T) {
	app, udb, user := newTestOrchestrate(t)
	def := SaveMachineDef(udb, MachineDef{Owner: user, Name: "Chatty", Start: "talk",
		Phases: []MachinePhase{{Name: "talk", Prompt: "hi", Resident: true}}})

	r := httptest.NewRequest("GET", "/api/machines/"+def.ID+"/runs/sessions", nil)
	w := httptest.NewRecorder()
	app.handleMachineRuns(w, asUser(r, user), udb, user, def, "sessions")
	if w.Code != 200 {
		t.Fatalf("want an empty list, got %d: %s", w.Code, w.Body.String())
	}
	if strings.TrimSpace(w.Body.String()) != "[]" {
		t.Errorf("a machine with no runs should list none, got %s", w.Body.String())
	}
}

// The door exists only where it can work — and "no door" has to mean no
// ENTRY, not an empty section. The rail names an untitled section by its
// position, so an empty one is a "Section 8" menu item that opens
// nothing. This asserts the page, not the helper, because the helper's
// empty return was exactly the assumption that was wrong.
func TestRunSectionOnlyForMachinesThatRun(t *testing.T) {
	runs := MachineDef{Name: "Nightly", Unattended: true,
		Phases: []MachinePhase{{Name: "write", Prompt: "w"}}}
	if unattendedRunSection(runs).Title != "Run It" {
		t.Error("a machine that runs should offer the door")
	}
	converses := MachineDef{Name: "Chatty",
		Phases: []MachinePhase{{Name: "talk", Prompt: "hi", Resident: true}}}
	kept := withoutEmptySections([]ui.Section{
		{Title: "Test Run", Body: ui.Card{}},
		unattendedRunSection(converses),
		{Title: "What a Turn Costs", Subtitle: "cheap"},
	})
	for _, s := range kept {
		if strings.TrimSpace(s.Title) == "" {
			t.Errorf("an untitled section survives as a menu entry that opens nothing: %+v", kept)
		}
	}
	if len(kept) != 2 {
		t.Errorf("the empty door should be dropped, got %d section(s)", len(kept))
	}
}

// A machine marked to run but not able to yet says so where somebody is
// looking, rather than offering a button that refuses on press. The
// refusal used to arrive as a toast over an inert panel, which reads as
// "the button is broken".
func TestAMachineThatCannotRunYetExplainsItselfInTheSection(t *testing.T) {
	// Unattended, but its steps still wait for a person: the exact state
	// somebody lands in by flipping the toggle on a conversation.
	converted := MachineDef{Name: "Triage", Start: "look", Unattended: true,
		Phases: []MachinePhase{
			{Name: "look", Prompt: "look", Next: "answer"},
			{Name: "answer", Prompt: "answer", Resident: true},
		}}
	sec := unattendedRunSection(converted)
	if sec.Title != "Run It" {
		t.Fatalf("the section should still be there to explain itself, got %+v", sec)
	}
	card, ok := sec.Body.(ui.Card)
	if !ok {
		t.Fatalf("a blocked run should show the reasons, not the panel: %T", sec.Body)
	}
	if !strings.Contains(card.HTML, "no step may wait") {
		t.Errorf("the blockage should name what is wrong:\n%s", card.HTML)
	}
	if !strings.Contains(sec.Subtitle, "finishes it") {
		t.Errorf("and the subtitle should say what a run needs: %q", sec.Subtitle)
	}

	// The same machine, converted properly, gets the panel.
	converted.Phases[1].Resident = false
	if sec := unattendedRunSection(converted); sec.Body == nil {
		t.Error("a machine that can run should get the run panel")
	} else if _, blocked := sec.Body.(ui.Card); blocked {
		t.Error("a machine that can run should not be showing a blockage")
	}
}

// A section with a title and no body is legitimate (the cost section is
// one), so the filter must not take those with it.
func TestOnlyWhollyEmptySectionsAreDropped(t *testing.T) {
	kept := withoutEmptySections([]ui.Section{
		{Title: "What a Turn Costs", Subtitle: "two model calls"},
		{Subtitle: "untitled but says something"},
		{},
	})
	if len(kept) != 2 {
		t.Errorf("only the wholly empty one should go, got %d: %+v", len(kept), kept)
	}
}

// A run narrates itself: one block per step, the framework's own
// decisions as status. Without that the panel is a spinner that returns
// everything at once, which is the thing streaming exists to fix.
func TestAStreamedRunEmitsABlockPerStep(t *testing.T) {
	app, udb, user := newTestOrchestrate(t)
	def := SaveMachineDef(udb, MachineDef{Owner: user, Name: "Nightly", Start: "gather", Unattended: true,
		Phases: []MachinePhase{
			{Name: "gather", Desc: "Collect what changed.", Prompt: "gather", Next: "write"},
			{Name: "write", Desc: "Write it up.", Prompt: "write"},
		}})

	var kinds, titles []string
	sink := func(ev PipelineEvent) {
		kinds = append(kinds, ev.Kind)
		if ev.Kind == "block" {
			titles = append(titles, ev.Title)
		}
	}
	// No LLM in a test binary, so the run fails at its first step. What is
	// asserted is the NARRATION: the step opened a block and closed it,
	// which is what the panel renders.
	_, _ = app.runMachineStreaming(context.Background(), def, user, "go", sink)

	if len(titles) == 0 || !strings.Contains(titles[0], "gather") {
		t.Fatalf("the first step should open a block named for itself: %v", titles)
	}
	if !strings.Contains(titles[0], "Collect what changed") {
		t.Errorf("the block title should carry the step's own description: %q", titles[0])
	}
	var opened, closed int
	for _, k := range kinds {
		switch k {
		case "block":
			opened++
		case "block_done":
			closed++
		}
	}
	if opened == 0 || opened != closed {
		t.Errorf("every block opened must be closed: %d opened, %d closed (%v)", opened, closed, kinds)
	}
}

// A rehearsal is multi-turn: the cursor rides back to the browser and
// returns with the next message, so the second turn RESUMES the parked
// step — which is the only way a guard can ever be watched firing.
func TestTryPanelHoldsAConversationAndTheGuardFires(t *testing.T) {
	app, udb, user := newTestOrchestrate(t)
	// The stub answers every call with a guard-shaped verdict that says
	// "this is a new problem, go back to triage". The transient step
	// declares no output, so the same reply is just text there.
	app.LLM = &FakeLLM{Turns: []FakeTurn{{Content: `{"stay": false, "why": "different problem", "to": "triage"}`, Repeat: true}}}
	def := SaveMachineDef(udb, MachineDef{
		Owner: user, Name: "Guarded", Start: "triage",
		Phases: []MachinePhase{
			{Name: "triage", Desc: "route", Prompt: "Route it.", Next: "answer"},
			{Name: "answer", Desc: "reply", Prompt: "Answer.", Resident: true,
				Guard: "the person has moved to a different problem", GuardTo: "triage"},
		},
	})

	post := func(body string) map[string]any {
		r := httptest.NewRequest("POST", "/api/machines/"+def.ID+"/try", strings.NewReader(body))
		w := httptest.NewRecorder()
		routed(app)(w, asUser(r, user))
		if w.Code != 200 {
			t.Fatalf("try failed: %d %s", w.Code, w.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("bad reply: %v", err)
		}
		return out
	}

	one := post(`{"message": "why is the export failing?"}`)
	if one["landed"] != "answer" {
		t.Fatalf("turn 1 should land in answer: %v", one)
	}
	curJSON, _ := json.Marshal(one["cursor"])
	if len(curJSON) == 0 || string(curJSON) == "null" {
		t.Fatal("the cursor must ride back to the client")
	}

	// Turn 2 resumes the parked step; the guard judges it and trips.
	two := post(`{"message": "unrelated: the printer is on fire", "cursor": ` + string(curJSON) + `}`)
	hops, _ := json.Marshal(two["path"])
	if !strings.Contains(string(hops), `"from":"answer"`) || !strings.Contains(string(hops), `"to":"triage"`) {
		t.Errorf("turn 2 should show the guard moving answer → triage: %s", hops)
	}
	notes, _ := json.Marshal(two["notes"])
	if !strings.Contains(string(notes), "machine_guard_tripped") {
		t.Errorf("the guard's decision should be narrated: %s", notes)
	}
	// Only THIS turn's hops are reported — turn 1 already reported its own.
	if strings.Contains(string(hops), `"from":""`) {
		t.Errorf("turn 2 must not replay turn 1's entry hop: %s", hops)
	}
}
