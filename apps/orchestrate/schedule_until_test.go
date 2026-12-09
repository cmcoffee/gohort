package orchestrate

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/timing"
)

// planCall is a fire's round calling one plan tool.
func planCall(name string, args map[string]any) FakeTurn {
	return FakeTurn{ToolCalls: []ToolCall{{ID: "p-" + name, Name: name, Args: args}}}
}

// twoSteps is set_plan's argument for a two-step plan.
var twoSteps = map[string]any{"steps": []any{
	map[string]any{"title": "Find the failing test", "what_to_find": "which test fails and why"},
	map[string]any{"title": "Fix it", "what_to_find": "a change that makes it pass"},
}}

// The first run of a task with a goal is asked for a plan, commits it, works
// its first step, and the plan rides the queued next run; the second run is
// shown it, done step and findings included, and told where to pick up.
func TestALongTaskCarriesItsPlanFromRunToRun(t *testing.T) {
	ff := newFireFixture(t,
		planCall("set_plan", twoSteps),
		planCall("mark_step_in_progress", map[string]any{"step_id": 1}),
		planCall("record_step_findings", map[string]any{"step_id": 1, "findings": "TestParse fails on an empty line."}),
		FakeTurn{Content: "Found the failing test; fixing it next.", Repeat: true})
	ff.p.Until = "the build is green"
	ff.fire(true)

	if got := ff.request(0, "[SCHEDULED UPDATE: fire 1"); !strings.Contains(got, "THE PLAN FOR THIS TASK: none yet") {
		t.Errorf("the first run was not asked to commit a plan:\n%s", got)
	}
	next, ok := ff.successor()
	if !ok || next.Plan == nil {
		t.Fatalf("the plan did not ride the queued next run: %+v", next)
	}
	steps := next.Plan.Snapshot()
	if len(steps) != 2 || steps[0].Status != WorkStepDone || !strings.Contains(steps[0].Findings, "TestParse") || steps[1].Status != WorkStepPending {
		t.Fatalf("the carried plan is not where the run left it: %+v", steps)
	}

	ff.p = next
	calls := ff.llm.Calls()
	ff.fire(true)
	got := ff.request(calls, "[SCHEDULED UPDATE: fire 2")
	for _, want := range []string{"THE PLAN FOR THIS TASK, set by its first run", "1 of 2 steps done", "1. [done] Find the failing test: TestParse fails on an empty line.", "2. [pending] Fix it"} {
		if !strings.Contains(got, want) {
			t.Errorf("the second run's request lacks %q:\n%s", want, got)
		}
	}
}

// A task with no goal is an ordinary cadence: no plan, no plan tools.
func TestATaskWithNoGoalHasNoPlan(t *testing.T) {
	ff := newFireFixture(t, noteCall("checked"), FakeTurn{Content: "Posted.", Repeat: true})
	ff.fire(true)
	if got := ff.request(0, "[SCHEDULED UPDATE: fire 1"); strings.Contains(got, "THE PLAN FOR THIS TASK") {
		t.Errorf("a cadence with no goal was told about a plan:\n%s", got)
	}
	fr := &fireRun{p: ff.p}
	if tools := fr.planTools(); len(tools) != 0 {
		t.Errorf("a task with no goal got %d plan tool(s)", len(tools))
	}
}

// A change to the plan is written onto the queued next run when it is made,
// not when the run ends, so a run cut off midway leaves the next one the plan
// as far as it got. Its revisions start over each run.
func TestAPlanChangeIsSavedOnTheQueuedRunAtOnce(t *testing.T) {
	ff := newFireFixture(t)
	ff.p.Until = "the build is green"
	ff.p.Plan = &WorkPlan{}
	ff.p.Plan.SetSteps([]string{"One"}, []string{"first"})
	ff.p.Plan.IncrRevision()
	ff.p.Plan.IncrRevision()
	fr := &fireRun{p: ff.p, reArm: true, udb: ff.udb}
	fr.preArm()
	if fr.armedID == "" {
		t.Fatal("no next run was armed")
	}
	tools := fr.planTools()
	if len(tools) != len(planToolNames) {
		t.Fatalf("a task with a goal got %d plan tool(s), want %d", len(tools), len(planToolNames))
	}
	if fr.plan.RevisionCount() != 0 {
		t.Errorf("a new run inherited %d revisions", fr.plan.RevisionCount())
	}
	for _, td := range tools {
		if td.Tool.Name == "mark_step_in_progress" {
			if _, err := td.Handler(t.Context(), map[string]any{"step_id": 1}); err != nil {
				t.Fatal(err)
			}
		}
	}
	q, ok := ff.successor()
	if !ok || q.Plan == nil || q.Plan.StatusOf(1) != WorkStepInProgress {
		t.Errorf("the change was not on the queued run before the run ended: %+v", q.Plan)
	}
}

// A run that already holds plan tools of the same names (Builder's build
// plan) does not get a second set.
func TestATaskPlanStaysOffARunWithItsOwnPlanTools(t *testing.T) {
	fr := &fireRun{p: orchUpdatePayload{Until: "done"}, tools: []AgentToolDef{{Tool: Tool{Name: "mark_step_in_progress"}}}}
	if tools := fr.planTools(); len(tools) != 0 {
		t.Errorf("got %d plan tool(s) beside a run's own", len(tools))
	}
}

// Run now arms nothing, so its changes to the plan go onto the run the task
// has queued.
func TestARunNowSavesThePlanOnTheQueuedRun(t *testing.T) {
	ff := newFireFixture(t, planCall("set_plan", twoSteps), FakeTurn{Content: "Set the plan.", Repeat: true})
	ff.p.Until = "the build is green"
	ff.p.UID = "task-" + UUIDv4()
	if _, err := ScheduleTask(OrchestrateScheduledUpdateKind, ff.p, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	ff.fire(false)
	q, ok := ff.successor()
	if !ok || q.Plan == nil || len(q.Plan.Snapshot()) != 2 {
		t.Errorf("Run now's plan is not on the queued run: %+v", q.Plan)
	}
}

// Back to back: the next run is held while this one runs and set the gap
// after it ends, so runs never overlap.
func TestBackToBackHoldsTheNextRunUntilThisOneEnds(t *testing.T) {
	ff := newFireFixture(t, noteCall("checked"), FakeTurn{Content: "Done a step.", Repeat: true})
	ff.p.AfterEnd, ff.p.IntervalSeconds = true, 60

	fr := &fireRun{p: ff.p, reArm: true, udb: ff.udb}
	fr.preArm()
	if at := ff.runAt(); time.Until(at) < afterEndHold-time.Minute {
		t.Errorf("while a run is under way its next is at %s, not held", at)
	}
	UnscheduleTask(fr.armedID)

	ff.fire(true)
	if at := ff.runAt(); time.Until(at) > 2*time.Minute || time.Until(at) < 0 {
		t.Errorf("after the run its next is at %s, want about a minute from its end", at)
	}
}

// runAt is when the fixture's one queued run is due.
func (ff *fireFixture) runAt() time.Time {
	ff.t.Helper()
	q := ff.queued()
	if len(q) != 1 {
		ff.t.Fatalf("want one queued run, have %d", len(q))
	}
	at, _ := time.Parse(time.RFC3339, q[0].RunAt)
	return at
}

// Only a gap can be counted from a run's end: an every-N task, not one at
// times of day or at random, and not one whose group decides its time.
func TestOnlyAnEveryTaskRunsBackToBack(t *testing.T) {
	cases := []struct {
		p    orchUpdatePayload
		want bool
	}{
		{orchUpdatePayload{AfterEnd: true, Timing: timing.Spec{How: timing.HowEvery, EverySeconds: 60}}, true},
		{orchUpdatePayload{AfterEnd: true, IntervalSeconds: 60}, true},
		{orchUpdatePayload{AfterEnd: true, Timing: timing.Spec{How: timing.HowDaily, Times: []int{480}}}, false},
		{orchUpdatePayload{AfterEnd: true, Pattern: RecurringRandom, MinGapSeconds: 60}, false},
		{orchUpdatePayload{AfterEnd: true, IntervalSeconds: 60, LinkGroup: "g"}, false},
		{orchUpdatePayload{IntervalSeconds: 60}, false},
	}
	for i, c := range cases {
		if got := c.p.afterEnd(); got != c.want {
			t.Errorf("case %d: afterEnd %v, want %v", i, got, c.want)
		}
	}
}

// A task that has worked its hours does not run again. With a goal it has not
// met it is parked, plan and all; with none it ends.
func TestATaskStopsWhenItHasWorkedItsHours(t *testing.T) {
	ff := newFireFixture(t, FakeTurn{Content: "Worked.", Repeat: true})
	ff.p.Until, ff.p.MaxHours, ff.p.WorkedSeconds = "the build is green", 1, 3600
	ff.p.Plan = &WorkPlan{}
	ff.p.Plan.SetSteps([]string{"One"}, []string{"first"})
	ff.fire(true)
	if ff.llm.Calls() != 0 {
		t.Errorf("a task past its hours ran: %d model call(s)", ff.llm.Calls())
	}
	parked, ok := ff.successor()
	if !ok || !parked.Broken || parked.BrokenCause != ParkedByObjective || parked.Plan == nil || !strings.Contains(parked.BrokenReason, "budget of 1 hour") {
		t.Errorf("a goal past its hours is not parked with its plan: %+v", parked)
	}
	if run := ff.run(); run.Status != RunAttention || !strings.Contains(run.Summary, "raise its hours in Edit") {
		t.Errorf("the ledger does not say why it stopped: %+v", run)
	}

	ff2 := newFireFixture(t, FakeTurn{Content: "Worked.", Repeat: true})
	ff2.p.MaxHours, ff2.p.WorkedSeconds = 2, 7300
	ff2.fire(true)
	if q := ff2.queued(); len(q) != 0 || ff2.llm.Calls() != 0 {
		t.Errorf("a cadence past its hours ran or stayed queued: %d queued, %d call(s)", len(q), ff2.llm.Calls())
	}
	if run := ff2.run(); run.Status != RunOK || !strings.Contains(run.Summary, "Ended") {
		t.Errorf("the ledger does not say it ended: %+v", run)
	}
}

// What a long task has done and how it is set travel through a re-arm from a
// spec (an edit), and an Until that does not send the hours keeps them.
func TestAnEditKeepsALongTasksWorkAndSettings(t *testing.T) {
	ff := newFireFixture(t)
	plan := &WorkPlan{}
	plan.SetSteps([]string{"One"}, []string{"first"})
	spec := RecurringSpec{SessionID: ff.p.SessionID, AgentID: ff.agent.ID, Username: "u", Prompt: "work", IntervalSeconds: 60,
		Until: "done", AfterEnd: true, MaxHours: 4, Plan: plan, WorkedSeconds: 900}
	if err := applyRecurringUntil(&spec, "u", untilBody{Goal: &spec.Until}); err != nil {
		t.Fatal(err)
	}
	if spec.MaxHours != 4 {
		t.Errorf("an Until without hours cleared them: %d", spec.MaxHours)
	}
	if _, err := ScheduleOrchestrateUpdate(spec); err != nil {
		t.Fatal(err)
	}
	q, ok := ff.successor()
	if !ok || !q.AfterEnd || q.MaxHours != 4 || q.WorkedSeconds != 900 || q.Plan == nil || !q.Plan.IsSet() {
		t.Errorf("the re-armed task lost its work or settings: %+v", q)
	}
	zero := 0
	if err := applyRecurringUntil(&spec, "u", untilBody{MaxHours: &zero}); err != nil || spec.MaxHours != 0 {
		t.Errorf("an Until sending no hours (0) did not clear them: %d %v", spec.MaxHours, err)
	}
}

// The Scheduler row says how far a long task has got.
func TestTheSchedulerRowSaysHowFarALongTaskHasGot(t *testing.T) {
	plan := &WorkPlan{}
	plan.SetSteps([]string{"One", "Two", "Three"}, []string{"a", "b", "c"})
	plan.SetStatus(1, WorkStepDone)
	cases := []struct {
		p    orchUpdatePayload
		want string
	}{
		{orchUpdatePayload{Until: "x", Plan: plan, MaxHours: 8, WorkedSeconds: 7800}, "step 1 of 3 done - worked 2h 10m of 8h"},
		{orchUpdatePayload{Until: "x", Plan: plan, WorkedSeconds: 2700}, "step 1 of 3 done - worked 45m"},
		{orchUpdatePayload{Until: "x", FireCount: 2}, "no plan yet"},
		{orchUpdatePayload{MaxHours: 3, WorkedSeconds: 30}, "worked under a minute of 3h"},
		{orchUpdatePayload{IntervalSeconds: 60}, ""},
	}
	for _, c := range cases {
		if got := recurringProgressLabel(c.p); got != c.want {
			t.Errorf("progress %q, want %q", got, c.want)
		}
	}
}

// A restart that cuts off a back-to-back run moves its held next run up to a
// minute from now, rather than leaving it at the hold or re-firing the run
// that was cut off.
func TestARestartMovesABackToBackTasksHeldRunUp(t *testing.T) {
	df := newDispatchFixture(t)
	PreInitScheduler()
	p := orchUpdatePayload{Username: "u", AgentID: df.agent.ID, SessionID: "s-held-" + UUIDv4(), Name: "Long work", Prompt: "work",
		IntervalSeconds: 60, AfterEnd: true}
	heldID, err := ScheduleTask(OrchestrateScheduledUpdateKind, p, time.Now().Add(afterEndHold))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		UnscheduleTask(heldID)
		for _, task := range ListScheduledTasks(OrchestrateScheduledRefireKind) {
			if strings.Contains(string(task.Payload), p.SessionID) {
				UnscheduleTask(task.ID)
			}
		}
	})
	df.app.DB.Set(inflightTable, "cut-held", inflightFire{ID: "cut-held", Boot: "an-earlier-process", Payload: p, ArmedID: heldID, Started: time.Now().Add(-10 * time.Minute)})

	df.app.recoverInterrupted()

	if at := nextOccurrence(heldID); time.Until(at) > 2*time.Minute {
		t.Errorf("the held run is still at %s", at)
	}
	for _, task := range ListScheduledTasks(OrchestrateScheduledRefireKind) {
		if strings.Contains(string(task.Payload), p.SessionID) {
			t.Error("the cut-off run was re-fired as well as its next run moved up")
		}
	}
}

// The plan round-trips through the stored payload.
func TestAPlanSurvivesBeingStored(t *testing.T) {
	plan := &WorkPlan{}
	plan.SetSteps([]string{"One"}, []string{"first"})
	plan.RecordFindings(1, "found it")
	b, err := json.Marshal(orchUpdatePayload{Plan: plan.Copy(), AfterEnd: true, MaxHours: 2, WorkedSeconds: 5})
	if err != nil {
		t.Fatal(err)
	}
	var back orchUpdatePayload
	if err := json.Unmarshal(b, &back); err != nil || back.Plan == nil || back.Plan.Snapshot()[0].Findings != "found it" || !back.AfterEnd || back.MaxHours != 2 || back.WorkedSeconds != 5 {
		t.Errorf("stored and read back: %+v %v", back, err)
	}
}

// A run's time is added to what the task has worked, on the queued next run.
func TestARunsTimeIsAddedToTheTasksWork(t *testing.T) {
	ff := newFireFixture(t)
	ff.p.MaxHours, ff.p.WorkedSeconds = 2, 600
	fr := &fireRun{p: ff.p, reArm: true, udb: ff.udb}
	fr.preArm()
	fr.started = time.Now().Add(-90 * time.Second)
	fr.countWork()
	if q, ok := ff.successor(); !ok || q.WorkedSeconds < 690 || q.WorkedSeconds > 700 {
		t.Errorf("worked %d seconds after a 90-second run on 600, want 690", q.WorkedSeconds)
	}
}
