package orchestrate

// Until: when something on the Scheduler stops, said the same way for every
// kind. Indefinitely is none of these set; otherwise whichever comes first:
//
//   - on a date (stop_on, the last day it runs, in the owner's zone),
//   - after a number of runs (scheduled runs, a link group's rounds, a
//     recurring task's fires, a monitor's alerts),
//   - when a goal is met (judged after each run; not for link groups, whose
//     members each carry their own).
//
// The date and the count live in the timing (core/timing.Spec: StopAt,
// MaxRuns) where a kind has one, and on the record where it does not. The goal
// was always on the record; the dialog can now set it.

import (
	"fmt"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/timing"
)

// untilBody is the dialog's Until section, sent and served the same for all.
type untilBody struct {
	StopOn      string  `json:"stop_on"`  // "YYYY-MM-DD", the last day it runs; "" = no date
	MaxRuns     int     `json:"max_runs"` // 0 = no count
	Goal        *string `json:"goal"`     // nil leaves the goal as it is
	MaxAttempts int     `json:"max_attempts"`
	// MaxHours is a recurring task's budget in hours of work (below);
	// 0 = none, and omitted keeps what the task has: the dialogs for the other
	// kinds, and a form that never showed it, leave it alone.
	MaxHours *int `json:"max_hours"`
}

// untilOut is the Until section as served: runs so far beside the limits.
type untilOut struct {
	StopOn      string `json:"stop_on"`
	MaxRuns     int    `json:"max_runs"`
	Runs        int    `json:"runs"`
	Goal        string `json:"goal"`
	MaxAttempts int    `json:"max_attempts"`
	HasGoal     bool   `json:"has_goal"` // whether this kind takes a goal at all
	// A recurring task's hours: its budget, what it has worked ("2h 10m"),
	// and whether this kind takes one at all.
	MaxHours int    `json:"max_hours,omitempty"`
	Worked   string `json:"worked,omitempty"`
	HasHours bool   `json:"has_hours,omitempty"`
}

// stopAtFrom turns the last day it runs into the moment it ends: the start of
// the day after, in the owner's zone. Zero for "".
func stopAtFrom(owner, day string) (time.Time, error) {
	day = strings.TrimSpace(day)
	if day == "" {
		return time.Time{}, nil
	}
	d, err := time.ParseInLocation("2006-01-02", day, UserLocation(owner))
	if err != nil {
		return time.Time{}, Error("the end date has to be a date, like 2026-11-30")
	}
	return d.AddDate(0, 0, 1), nil
}

// stopOnOut is the last day it runs, for the dialog.
func stopOnOut(owner string, at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.Add(-time.Second).In(UserLocation(owner)).Format("2006-01-02")
}

// applyStandingUntil writes a scheduled agent's (or link group's) stops. The
// date and count go in its timing, which an older record is first given from
// its old fields; one with an annual date has no timing to carry them.
func applyStandingUntil(sa *StandingAgent, u untilBody, goals bool) error {
	if u.MaxRuns < 0 || u.MaxAttempts < 0 {
		return Error("a count cannot be negative")
	}
	stopAt, err := stopAtFrom(sa.Owner, u.StopOn)
	if err != nil {
		return err
	}
	needsTiming := !stopAt.IsZero() || u.MaxRuns > 0
	if !sa.Timing.Set() && needsTiming {
		spec, ok := sa.EffectiveTiming()
		if !ok {
			return Error("set when it runs in this dialog first: its current time cannot carry an end")
		}
		sa.Timing = spec
		sa.Cron, sa.IntervalSeconds, sa.MaxIntervalSeconds = "", 0, 0
		sa.HasWindow, sa.WindowFromMin, sa.WindowToMin = false, 0, 0
	}
	if sa.Timing.Set() {
		sa.Timing.StopAt, sa.Timing.MaxRuns = stopAt, u.MaxRuns
	}
	if goals && u.Goal != nil {
		sa.Until = strings.TrimSpace(*u.Goal)
		sa.MaxAttempts = u.MaxAttempts
		if sa.Until == "" {
			sa.MaxAttempts = 0
		}
	}
	return nil
}

func standingUntilOut(sa StandingAgent, goals bool) untilOut {
	out := untilOut{Runs: sa.Runs, HasGoal: goals}
	if spec, ok := sa.EffectiveTiming(); ok {
		out.StopOn, out.MaxRuns = stopOnOut(sa.Owner, spec.StopAt), spec.MaxRuns
	}
	if goals {
		out.Goal, out.MaxAttempts = sa.Until, sa.MaxAttempts
	}
	return out
}

// applyRecurringUntil writes a recurring task's stops onto the spec it is
// re-armed with: its date in the timing, its count as its fire cap, its goal.
func applyRecurringUntil(spec *RecurringSpec, owner string, u untilBody) error {
	if u.MaxRuns < 0 || u.MaxAttempts < 0 || (u.MaxHours != nil && *u.MaxHours < 0) {
		return Error("a count cannot be negative")
	}
	stopAt, err := stopAtFrom(owner, u.StopOn)
	if err != nil {
		return err
	}
	if !stopAt.IsZero() && !spec.Timing.Set() {
		return Error("set when it runs in this dialog first: its current time cannot carry an end")
	}
	spec.Timing.StopAt = stopAt
	spec.MaxFires = u.MaxRuns
	if u.MaxHours != nil {
		spec.MaxHours = *u.MaxHours
	}
	if u.Goal != nil {
		spec.Until = strings.TrimSpace(*u.Goal)
		spec.MaxAttempts = u.MaxAttempts
		if spec.Until == "" {
			spec.MaxAttempts = 0
		}
	}
	return nil
}

func recurringUntilOut(p orchUpdatePayload) untilOut {
	out := untilOut{StopOn: stopOnOut(p.Username, p.Timing.StopAt), MaxRuns: p.MaxFires, Runs: p.FireCount,
		Goal: p.Until, MaxAttempts: p.MaxAttempts, HasGoal: true, MaxHours: p.MaxHours, HasHours: true}
	if p.WorkedSeconds > 0 {
		out.Worked = workedWords(p.WorkedSeconds)
	}
	return out
}

// applyMonitorUntil writes a monitor's stops: a date, a number of alerts
// (its fire cap), and a goal. A monitor's goal has no attempt count: it stops
// when the thing is true.
func applyMonitorUntil(m *EventMonitor, u untilBody) error {
	if u.MaxRuns < 0 {
		return Error("a count cannot be negative")
	}
	stopAt, err := stopAtFrom(m.Owner, u.StopOn)
	if err != nil {
		return err
	}
	m.StopAt = stopAt
	m.MaxFires = u.MaxRuns
	if u.Goal != nil {
		m.Until = strings.TrimSpace(*u.Goal)
	}
	return nil
}

func monitorUntilOut(m EventMonitor) untilOut {
	return untilOut{StopOn: stopOnOut(m.Owner, m.StopAt), MaxRuns: m.MaxFires, Runs: m.FiresUsed(), Goal: m.Until, HasGoal: true}
}

// A long-running task: a recurring task with a goal, worked over many runs.
//
// The pieces were already there: a goal judged after every run, the attempts
// carried from one run to the next, task notes, pacing, a restart that does
// not lose the chain. Four things were missing for work that takes hours.
//
//   - A plan that outlives a run. The step checklist lived and died inside one
//     turn, so run twelve had only free-text notes to say which steps were
//     done. A task with a goal now carries its plan (orchUpdatePayload.Plan):
//     the first run commits it, every later run is shown it and picks up at
//     the first step not done, and every change to it is written onto the
//     queued next run at once, so a restart mid-run loses nothing.
//   - Back to back. An every-N task is armed for its next run before the
//     current one starts, so a run longer than the gap overlapped the next.
//     AfterEnd holds the next run until this one ends and then puts it the
//     gap after the end: "every minute" is one run after another.
//   - A budget in hours. Counts and dates bound how often it runs, not how
//     long it works. MaxHours stops it after that many hours of running.
//   - Progress on its row: the plan's steps done and the hours worked.

// afterEndHold is how far ahead a back-to-back task's next run is armed while
// the current one runs. The run moves it to its end plus the gap when it
// finishes (armAfterEnd), and a restart that cuts the run off moves it to a
// minute after start (recoverInterrupted), so the hold is only ever reached
// by a run longer than this.
const afterEndHold = 6 * time.Hour

// hasGoal reports a task with an objective: the tasks that carry a plan.
func (p orchUpdatePayload) hasGoal() bool { return strings.TrimSpace(p.Until) != "" }

// afterEnd reports a task whose gap counts from the end of a run. Only an
// every-N task: a time of day or a random time is not a gap to count.
func (p orchUpdatePayload) afterEnd() bool {
	if !p.AfterEnd || p.LinkGroup != "" {
		return false
	}
	if p.Timing.Set() {
		return p.Timing.How == timing.HowEvery
	}
	return (p.Pattern == "" || p.Pattern == RecurringFixed) && p.IntervalSeconds > 0
}

// hoursSpent reports a task that has worked its budget of hours.
func (p orchUpdatePayload) hoursSpent() bool {
	return p.MaxHours > 0 && p.WorkedSeconds >= p.MaxHours*3600
}

// workedWords is time worked in short words: "2h 10m", "45m".
func workedWords(secs int) string {
	if secs < 60 {
		return "under a minute"
	}
	h, m := secs/3600, (secs%3600)/60
	switch {
	case h == 0:
		return fmt.Sprintf("%dm", m)
	case m == 0:
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh %dm", h, m)
}

// planDone counts a plan's finished steps and its steps in all.
func planDone(plan *WorkPlan) (done, total int) {
	if plan == nil {
		return 0, 0
	}
	for _, s := range plan.Snapshot() {
		total++
		if s.Status == WorkStepDone {
			done++
		}
	}
	return done, total
}

// recurringProgressLabel is a task's progress for its Scheduler row: its plan's
// steps done, and the hours worked against its budget. Empty for a task with
// neither.
func recurringProgressLabel(p orchUpdatePayload) string {
	var parts []string
	if done, total := planDone(p.Plan); total > 0 {
		parts = append(parts, fmt.Sprintf("step %d of %d done", done, total))
	} else if p.hasGoal() && p.FireCount > 0 {
		parts = append(parts, "no plan yet")
	}
	switch {
	case p.MaxHours > 0:
		parts = append(parts, fmt.Sprintf("worked %s of %dh", workedWords(p.WorkedSeconds), p.MaxHours))
	case p.WorkedSeconds > 0 && p.hasGoal():
		parts = append(parts, "worked "+workedWords(p.WorkedSeconds))
	}
	return strings.Join(parts, " - ")
}

// planStepLineMax bounds what one step's line carries of its findings or
// what it is for.
const planStepLineMax = 300

// taskPlanBlock is what a run of a task with a goal is told about the plan:
// that it has none yet and commits one, or the plan as earlier runs left it.
// Empty for a task with no goal.
func taskPlanBlock(p orchUpdatePayload) string {
	if !p.hasGoal() {
		return ""
	}
	if p.Plan == nil || !p.Plan.IsSet() {
		return "[THE PLAN FOR THIS TASK: none yet. This run starts the work toward the goal: commit the steps it takes with set_plan, then work them in order. Later runs are shown this plan and pick up where this one stops, so record what each step found as you finish it.]"
	}
	steps := p.Plan.Snapshot()
	done, _ := planDone(p.Plan)
	var b strings.Builder
	fmt.Fprintf(&b, "[THE PLAN FOR THIS TASK, set by its first run and carried from run to run: %d of %d steps done.\n", done, len(steps))
	b.WriteString(planStepLines(steps))
	b.WriteString("Pick up at the first step not done: mark_step_in_progress, do its work, then record_step_findings or mark_step_blocked. A step an earlier run left in progress was cut short: do it again. Use revise_plan when what is left no longer fits.]")
	return b.String()
}

// planStepLines is a plan's steps as a run is shown them, one line each: what
// a done step found, why a blocked one stopped, what an open one is for. The
// same lines for a task's plan and a conversation's.
func planStepLines(steps []WorkPlanStep) string {
	var b strings.Builder
	for _, s := range steps {
		line := s.WhatToFind
		switch s.Status {
		case WorkStepDone:
			line = s.Findings
		case WorkStepBlocked:
			line = "blocked: " + s.BlockedReason
		}
		fmt.Fprintf(&b, "%d. [%s] %s: %s\n", s.ID, s.Status, s.Title, truncateObs(strings.TrimSpace(line), planStepLineMax))
	}
	return b.String()
}

// planToolNames are the plan group's tools, which a run already holding a
// tool of the same name (Builder's build plan) does not get twice.
var planToolNames = []string{"set_plan", "mark_step_in_progress", "record_step_findings", "mark_step_blocked", "revise_plan", "report_gaps"}

// planTools mounts the task's plan on this run, for a task with a goal: the
// plan earlier runs left, or an empty one for the first run to set. Every
// change to it is written onto the task at once (saveOccurrence).
//
// A run with no goal mounts the conversation's tracked plan instead, for an
// agent that keeps one (conversationPlanTools).
func (fr *fireRun) planTools() []AgentToolDef {
	held := map[string]bool{}
	for _, t := range fr.tools {
		held[t.Tool.Name] = true
	}
	for _, n := range planToolNames {
		if held[n] {
			return nil
		}
	}
	if !fr.p.hasGoal() {
		return fr.conversationPlanTools()
	}
	fr.plan = fr.p.Plan
	if fr.plan == nil {
		fr.plan = &WorkPlan{}
	}
	fr.plan.NewRun()
	fr.armed.Plan = fr.plan
	set := WorkPlanTools(WorkPlanToolSpec{
		Plan:   fr.plan,
		PlanID: "taskplan:" + recurringTaskUID(fr.p),
		OnChange: func(WorkPlanChange) {
			fr.saveOccurrence(func(q *orchUpdatePayload) { q.Plan = fr.plan.Copy() })
		},
	})
	return set.All()
}

// countWork adds this run's time to the hours the task has worked.
func (fr *fireRun) countWork() {
	if fr.started.IsZero() {
		return
	}
	secs := int(time.Since(fr.started).Seconds())
	fr.saveOccurrence(func(q *orchUpdatePayload) { q.WorkedSeconds += secs })
}

// saveOccurrence changes the task's queued next run, where what one run hands
// the next is kept: the occurrence this fire armed, or for a run that armed
// none (Run now, a re-fire after a restart) the one the task has queued.
func (fr *fireRun) saveOccurrence(change func(*orchUpdatePayload)) {
	fr.occMu.Lock()
	defer fr.occMu.Unlock()
	if fr.reArm {
		if fr.armedID == "" {
			return
		}
		change(&fr.armed)
		q := fr.armed
		if q.Plan != nil {
			q.Plan = q.Plan.Copy()
		}
		UpdateScheduledTaskPayload(fr.armedID, q)
		return
	}
	id, q, ok := queuedOccurrence(fr.p.Username, recurringTaskUID(fr.p))
	if !ok {
		return
	}
	change(&q)
	UpdateScheduledTaskPayload(id, q)
}

// queuedOccurrence is a task's queued run, by its own id.
func queuedOccurrence(user, uid string) (string, orchUpdatePayload, bool) {
	for _, rt := range listAgentRecurringTasks(user, "") {
		if recurringTaskUID(rt.Payload) == uid {
			return rt.TaskID, rt.Payload, true
		}
	}
	return "", orchUpdatePayload{}, false
}

// armAfterEnd puts a back-to-back task's next run the gap after this one
// ended, the hold it was armed with having kept it from starting while this
// one ran. A next run the attempt paced itself, or one stood down, is left
// where it is.
func (fr *fireRun) armAfterEnd() {
	if !fr.reArm || fr.armedID == "" || !fr.p.afterEnd() || fr.pacedLine != "" {
		return
	}
	q := fr.armed
	next, err := computeNextFire(&q, time.Now().In(UserLocation(fr.p.Username)))
	if err != nil {
		Log("[orchestrate/scheduled] task %q: next run after this one could not be computed (%v): it runs at its hold", recurringName(fr.p), err)
		return
	}
	RescheduleTaskAt(fr.armedID, next)
}

// stopForHours ends a task that has worked its budget of hours, before it
// runs again. One with a goal it has not met is parked with its plan and
// notes, so raising its hours in Edit takes it on from there; one with no
// goal simply ends.
func (fr *fireRun) stopForHours() bool {
	p := fr.p
	if !fr.reArm || !p.hoursSpent() {
		return false
	}
	worked := fmt.Sprintf("it has worked %s, its budget of %d hour(s)", workedWords(p.WorkedSeconds), p.MaxHours)
	Log("[orchestrate/scheduled] task %q stopping: %s", recurringName(p), worked)
	if p.hasGoal() {
		recordScheduledDrop(p, RunAttention, fmt.Sprintf(
			"Stopped: %s, and its goal is not met. It is parked with its plan and notes: raise its hours in Edit to go on.", worked))
		parkRecurring(p, ParkedByObjective, worked+" without meeting its goal")
		return true
	}
	recordScheduledDrop(p, RunOK, fmt.Sprintf("Ended: %s. It will not run again.", worked))
	dropRecurringTaskNotes(p)
	return true
}

// moveHeldRun is the restart half of afterEnd: a back-to-back task cut off
// mid-run had its next run held until the run ended, which it now never
// will, so the next run is moved to soon. That run carries the plan as far
// as the cut-off one got, which a re-fire of the cut-off one would not.
func moveHeldRun(m inflightFire, now time.Time) bool {
	if !m.Payload.afterEnd() || m.ArmedID == "" {
		return false
	}
	return RescheduleTaskAt(m.ArmedID, now.Add(refireAfter))
}
