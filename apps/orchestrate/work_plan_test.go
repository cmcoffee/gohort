// The tracked plan, mounted on a conversation.
//
// Two things make it different from the turn-level fan-out it replaces: it
// SURVIVES the turn, and it is drawn while it runs. Both are tested here,
// because both were the reason the earlier plan object (servitor's, now core's)
// could not be used anywhere else.
package orchestrate

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

func workPlanTurn(t *testing.T) *chatTurn {
	t.Helper()
	_, udb, user := newTestOrchestrate(t)
	ag := AgentRecord{ID: "ag-wp", Name: "Wren", Owner: user, OrchestratorPrompt: "x", WorkPlan: true}
	if _, err := saveAgent(udb, ag); err != nil {
		t.Fatalf("save agent: %v", err)
	}
	stored, _ := loadAgent(udb, "ag-wp")
	sess := ChatSession{ID: "s-wp", AgentID: "ag-wp"}
	if saved, err := saveChatSession(udb, sess); err == nil {
		sess = saved
	}
	return &chatTurn{udb: udb, user: user, agent: stored, session: &sess}
}

// A plan set in one message has to still be the plan in the next, or it is a
// card rather than a commitment.
func TestATrackedPlanSurvivesTheTurn(t *testing.T) {
	turn := workPlanTurn(t)
	tools := turn.workPlanTools()
	if len(tools) != 6 {
		t.Fatalf("an agent with a tracked plan should hold the six plan tools, got %d", len(tools))
	}
	if _, err := turn.workPlan.Set.Handler(context.Background(), map[string]any{"steps": []any{
		map[string]any{"title": "read the logs", "what_to_find": "what failed"},
		map[string]any{"title": "check the config", "what_to_find": "whether it is set"},
	}}); err != nil {
		t.Fatalf("set_plan: %v", err)
	}
	if _, err := turn.workPlan.Findings.Handler(context.Background(), map[string]any{"step_id": 1, "findings": "the disk filled"}); err != nil {
		t.Fatal(err)
	}
	// A LATER turn, built fresh from the stored session — the way the next
	// message arrives.
	later, ok := loadChatSession(turn.udb, "ag-wp", "s-wp")
	if !ok {
		t.Fatal("the session should have been saved")
	}
	if later.WorkPlan == nil || !later.WorkPlan.IsSet() {
		t.Fatal("the plan did not survive the turn — it is a card, not a commitment")
	}
	steps := later.WorkPlan.Snapshot()
	if len(steps) != 2 || steps[0].Status != WorkStepDone || steps[0].Findings != "the disk filled" {
		t.Fatalf("the plan came back without its progress: %+v", steps)
	}
	if later.WorkPlan.Pending() != 1 {
		t.Errorf("one step is still to do; got %d pending", later.WorkPlan.Pending())
	}
}

// An agent without the flag keeps plan_set and gets no group: the two are
// alternatives, not layers.
func TestNoTrackedPlanWithoutTheFlag(t *testing.T) {
	turn := workPlanTurn(t)
	turn.agent.WorkPlan = false
	if got := turn.workPlanTools(); got != nil {
		t.Errorf("an agent that did not opt in should hold no plan tools, got %d", len(got))
	}
	// And the framework's plan_set section is gated on the same flag, so an
	// agent that HAS opted in is never told to reach for a tool it lacks.
	on := AgentRecord{ID: "a", Name: "A", WorkPlan: true, OrchestratorPrompt: "x"}
	if blocks := frameworkPromptBlocks("", on, true); strings.Contains(blocks, planSetSectionHeading) {
		t.Error("an agent with a tracked plan was still handed the plan_set section")
	}
	off := AgentRecord{ID: "b", Name: "B", OrchestratorPrompt: "x"}
	if blocks := frameworkPromptBlocks("", off, true); !strings.Contains(blocks, planSetSectionHeading) {
		t.Error("an ordinary agent lost the plan_set section")
	}
}

func todoCall(t *testing.T, turn *chatTurn, items ...any) string {
	t.Helper()
	out, err := turn.todoToolDef().Handler(context.Background(), map[string]any{"items": items})
	if err != nil {
		t.Fatalf("todo: %v", err)
	}
	return out
}

func todoItem(text, state string) map[string]any { return map[string]any{"text": text, "state": state} }

// The list is read as an agent writes it: states by their common names, bare
// strings as waiting, and nothing it cannot draw.
func TestATodoListReadsAsWritten(t *testing.T) {
	items, err := todoItems([]any{"plain", todoItem("one", "doing"), map[string]any{"title": "two", "status": "completed"}, todoItem("three", "")})
	if err != nil {
		t.Fatal(err)
	}
	want := []WorkStepStatus{WorkStepPending, WorkStepInProgress, WorkStepDone, WorkStepPending}
	for i, it := range items {
		if it.Status != want[i] || it.ID != i+1 {
			t.Errorf("item %d: %+v", i, it)
		}
	}
	for _, bad := range [][]any{nil, {todoItem("x", "maybe")}, {todoItem("  ", "doing")}} {
		if _, err := todoItems(bad); err == nil {
			t.Errorf("%v was taken", bad)
		}
	}
	long := make([]any, todoMaxItems+1)
	for i := range long {
		long[i] = "x"
	}
	if _, err := todoItems(long); err == nil {
		t.Error("a list past the cap was taken")
	}
	if it, _ := todoItems([]any{strings.Repeat("word ", 100)}); len([]rune(it[0].Title)) != todoItemChars || !strings.HasSuffix(it[0].Title, "...") {
		t.Errorf("a long item was not cut: %d", len([]rune(it[0].Title)))
	}
}

// The list draws on the plan card under its own heading, says how far it
// is, and a list left open when the turn ends is closed as not reached.
func TestATodoListDrawsAndClosesWithTheTurn(t *testing.T) {
	buf := &syncBuf{}
	turn := &chatTurn{sse: &sseWriter{live: buf}, session: &ChatSession{ID: "s1"}, agent: AgentRecord{ID: "helper"}}
	if !turn.offersTodo() {
		t.Fatal("a plain agent is not offered the list")
	}
	out := todoCall(t, turn, todoItem("Read the notes", "done"), todoItem("Write the intro", "doing"), todoItem("Check it", "waiting"))
	if out != "To-do list updated: 1 of 3 done. Now: Write the intro." {
		t.Errorf("the tool said %q", out)
	}
	if s := buf.String(); !strings.Contains(s, `"label":"To do"`) || !strings.Contains(s, `"progress":{"done":1,"label":"Write the intro","total":3}`) {
		t.Errorf("the card event: %s", s)
	}
	card := turn.todo.card
	if !strings.HasPrefix(card, "todo:s1-") {
		t.Fatalf("card id %q", card)
	}
	// The second call redraws the same card.
	todoCall(t, turn, todoItem("Read the notes", "done"), todoItem("Write the intro", "done"), todoItem("Check it", "doing"))
	if turn.todo.card != card {
		t.Error("a second call drew a new card")
	}
	if line := turn.todoLine(); !strings.Contains(line, "[in_progress] Check it") || !strings.HasSuffix(line, "2 of 3 done. Now: Check it.") {
		t.Errorf("the check-in's line: %q", line)
	}
	// The check-ins read it.
	if st := turn.roundCheckinsFor("This turn").state(nil); !strings.Contains(st, "[done] Write the intro") {
		t.Errorf("the progress check does not see the list:\n%s", st)
	}
	turn.endTodo()
	kept := turn.session.keptPlanCard(card)
	if kept == nil || kept.Data["label"] != "To do" || planStepsOpen(kept.Plan) {
		t.Fatalf("the kept card after the turn: %+v", kept)
	}
	if s := kept.Plan[2]; s.Status != "blocked" || s.BlockedReason != todoLeftOpen {
		t.Errorf("the open item: %+v", s)
	}
	if s := kept.Plan[0]; s.Status != "done" || s.BlockedReason != "" {
		t.Errorf("a done item was touched: %+v", s)
	}
	// Two lists in one thread are two cards, not one merged on replay.
	next := &chatTurn{session: turn.session, agent: turn.agent}
	todoCall(t, next, todoItem("Another", "doing"))
	if next.todo.card == card || turn.session.keptPlanCard(card) == nil {
		t.Error("a later turn's list took the earlier card")
	}
}

// An agent that keeps a checklist of another kind does not get this one.
func TestOneChecklistPerAgent(t *testing.T) {
	for _, a := range []AgentRecord{{ID: "helper", WorkPlan: true}, {ID: "seed-builder"}} {
		if (&chatTurn{session: &ChatSession{ID: "s"}, agent: a}).offersTodo() {
			t.Errorf("%s with WorkPlan=%v was offered the to-do list", a.ID, a.WorkPlan)
		}
	}
	if (&chatTurn{agent: AgentRecord{ID: "helper"}}).offersTodo() {
		t.Error("offered with no session to draw on")
	}
	// A turn with no list leaves nothing to close and the check-ins nothing
	// to read.
	turn := &chatTurn{session: &ChatSession{ID: "s"}, agent: AgentRecord{ID: "helper"}}
	turn.endTodo()
	if len(turn.session.UIBlocks) != 0 || turn.todoLine() != "" {
		t.Error("a turn with no list drew one")
	}
}

// Rewriting the list is not progress: a stretch of nothing but todo calls,
// each different, reads to the check as making no new calls.
func TestKeepingTheListIsNotProgress(t *testing.T) {
	rc := newRoundCheckins(context.Background(), AgentRecord{}, "", "This turn")
	rc.record(StepInfo{Round: 1, ToolCalls: []ToolCall{{Name: "todo", Args: map[string]any{"items": []any{"a"}}}}})
	rc.record(StepInfo{Round: 2, ToolCalls: []ToolCall{{Name: "todo", Args: map[string]any{"items": []any{"b"}}}}})
	for _, r := range rc.rounds {
		if r.useful() {
			t.Errorf("round %d of todo calls counted as progress", r.round)
		}
	}
	rc.record(StepInfo{Round: 3, ToolCalls: []ToolCall{{Name: "web_search", Args: map[string]any{"q": "x"}}}})
	if !rc.rounds[2].useful() {
		t.Error("a real call no longer counts")
	}
}

// The lead turn offers the list to an agent that keeps no other, and closes
// it when the turn's loop ends, on every way out.
func TestTheLeadTurnOffersAndClosesTheList(t *testing.T) {
	src := readFile(t, "runner.go")
	run := funcBody(t, src, "func (t *chatTurn) runPlan(msgs []ChatMessage) (steps []PlanStep, question, directReply string, err error) {")
	if !strings.Contains(run, "defer t.endTodo()") {
		t.Error("runPlan does not close the to-do list")
	}
	know := funcBody(t, src, "func (pr *planRun) catalogKnowTools() error {")
	if !strings.Contains(know, "if t.offersTodo() {\n\t\tpr.cat.knowTools = append(pr.cat.knowTools, t.todoToolDef())") {
		t.Error("the catalog does not offer todo")
	}
}

// The summary says when all is done, names the first item under way, and a
// card's progress names the next waiting item when none is under way.
func TestATodoListSaysWhereItIs(t *testing.T) {
	items := []WorkPlanStep{{Title: "a", Status: WorkStepDone}, {Title: "b", Status: WorkStepInProgress}, {Title: "c", Status: WorkStepInProgress}}
	if s := todoSummary(items); s != "1 of 3 done. Now: b." {
		t.Errorf("%q", s)
	}
	if s := todoSummary([]WorkPlanStep{{Title: "a", Status: WorkStepDone}, {Title: "b", Status: WorkStepDone}}); s != "All 2 done." {
		t.Errorf("%q", s)
	}
	p := planProgress([]PlanCardStep{{Title: "a", Status: "done"}, {Title: "b", Status: "pending"}, {Title: "c", Status: "pending"}})
	if p["label"] != "b" || p["done"] != 1 || p["total"] != 3 {
		t.Errorf("%v", p)
	}
	p = planProgress([]PlanCardStep{{Title: "a", Status: "pending"}, {Title: "b", Status: "in_progress"}})
	if p["label"] != "b" {
		t.Errorf("the step under way is not named: %v", p)
	}
}
