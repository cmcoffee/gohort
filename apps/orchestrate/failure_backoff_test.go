package orchestrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The curve is relative to the schedule's own cadence, because five minutes is
// a long wait for a five-minute task and no wait at all for a daily one.
func TestBackoffDelayDoublesAndStops(t *testing.T) {
	base := 10 * time.Minute
	cases := []struct {
		streak int
		want   time.Duration
	}{
		{0, 0},
		{1, 20 * time.Minute},
		{2, 40 * time.Minute},
		{3, 80 * time.Minute},
		{4, 160 * time.Minute},
		{5, 160 * time.Minute}, // capped: past here the multiplier means "stop", which is the owner's call
		{99, 160 * time.Minute},
	}
	for _, c := range cases {
		if got := backoffDelay(base, c.streak, 0); got != c.want {
			t.Errorf("streak %d: delay %s, want %s", c.streak, got, c.want)
		}
	}
	if got := backoffDelay(base, 4, 30*time.Minute); got != 30*time.Minute {
		t.Errorf("the ceiling did not clamp the curve: %s", got)
	}
	if got := backoffDelay(0, 3, 0); got != 0 {
		t.Errorf("no cadence to multiply should be no backoff, got %s", got)
	}
}

func TestBackoffBaseReadsWhicheverScheduleThereIs(t *testing.T) {
	if got := recurringBackoffBase(orchUpdatePayload{IntervalSeconds: 600}); got != 10*time.Minute {
		t.Errorf("fixed interval: %s", got)
	}
	if got := recurringBackoffBase(orchUpdatePayload{MinGapSeconds: 1800}); got != 30*time.Minute {
		t.Errorf("random pattern should fall back to its minimum gap: %s", got)
	}
	if got := recurringBackoffBase(orchUpdatePayload{}); got != orchUpdateMinInterval() {
		t.Errorf("a payload with no cadence should fall back to the deployment minimum: %s", got)
	}

	now := time.Now()
	if got := standingBackoffBase(StandingAgent{IntervalSeconds: 900}, now); got != 15*time.Minute {
		t.Errorf("standing interval: %s", got)
	}
	// A cron's cadence is the gap to its next occurrence, so a daily job backs
	// off in days and a frequent one in minutes.
	daily := standingBackoffBase(StandingAgent{Cron: "daily 08:00"}, now)
	if daily <= 0 || daily > 24*time.Hour {
		t.Errorf("daily cron base %s is not within a day", daily)
	}
}

// The successor is already armed when a fire fails, so the backoff moves it,
// and the streak has to be persisted by this call: the failure paths return
// early by design, so the tail of the fire never runs.
func TestRecurringFailureMovesTheArmedFireAndCounts(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	PreInitScheduler()
	t.Cleanup(func() { RootDB = saved })

	p := orchUpdatePayload{Username: "u", SessionID: "s1", Prompt: "post the digest", IntervalSeconds: 600, ConsecutiveFailures: 1}
	armedID, err := ScheduleTask(OrchestrateScheduledUpdateKind, p, time.Now().Add(10*time.Minute))
	if err != nil {
		t.Fatalf("arming: %v", err)
	}
	// The scheduler store outlives this test (PreInitScheduler is
	// first-writer-wins across the package), so leave the queue as we found it.
	t.Cleanup(func() { UnscheduleTask(armedID) })

	armed := p
	note := noteRecurringFailure(p, &armed, armedID, true)
	if note == "" {
		t.Fatal("a moved fire with nothing said about it is a schedule that quietly drifted")
	}
	if !strings.Contains(note, "2 time(s)") {
		t.Errorf("the note does not say this is a streak: %q", note)
	}
	if armed.ConsecutiveFailures != 2 {
		t.Fatalf("streak = %d, want 2", armed.ConsecutiveFailures)
	}
	if armed.NextAttemptWhy == "" || armed.NextAttemptAt == "" {
		t.Error("the backoff must write the same two fields an explicit ask writes, so one place explains a next run")
	}

	var moved time.Time
	for _, task := range ListScheduledTasks(OrchestrateScheduledUpdateKind) {
		if task.ID == armedID {
			moved, _ = time.Parse(time.RFC3339, task.RunAt)
		}
	}
	if moved.IsZero() {
		t.Fatal("the armed successor is gone from the queue")
	}
	// Second failure on a ten-minute task: four times the cadence.
	if d := time.Until(moved); d < 39*time.Minute || d > 41*time.Minute {
		t.Errorf("next fire is %s out, wanted about 40 minutes", d)
	}
	// And the streak survived, which is the half the next failure reads.
	for _, task := range ListScheduledTasks(OrchestrateScheduledUpdateKind) {
		if task.ID == armedID && !strings.Contains(string(task.Payload), "consecutive_failures") {
			t.Errorf("the streak was not persisted onto the armed payload: %s", task.Payload)
		}
	}
}

// An attempt that said when to come back knows something the curve does not.
// The streak still counts, so failures that each ask for a minute do not escape
// the bound entirely.
func TestAnExplicitAskBeatsTheCurve(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	PreInitScheduler()
	t.Cleanup(func() { RootDB = saved })

	p := orchUpdatePayload{Username: "u", SessionID: "s1", IntervalSeconds: 600}
	askedFor := time.Now().Add(90 * time.Minute).Truncate(time.Second)
	armedID, err := ScheduleTask(OrchestrateScheduledUpdateKind, p, askedFor)
	if err != nil {
		t.Fatalf("arming: %v", err)
	}
	t.Cleanup(func() { UnscheduleTask(armedID) })
	armed := p
	armed.NextAttemptAt = askedFor.UTC().Format(time.RFC3339)
	armed.NextAttemptWhy = "the build finishes at 14:00"

	if note := noteRecurringFailure(p, &armed, armedID, true); note != "" {
		t.Errorf("the curve overrode an explicit ask: %q", note)
	}
	if armed.ConsecutiveFailures != 1 {
		t.Errorf("the failure was not counted: %d", armed.ConsecutiveFailures)
	}
	if armed.NextAttemptWhy != "the build finishes at 14:00" {
		t.Error("the attempt's own reason was overwritten by the curve's")
	}
	for _, task := range ListScheduledTasks(OrchestrateScheduledUpdateKind) {
		if task.ID != armedID {
			continue
		}
		at, _ := time.Parse(time.RFC3339, task.RunAt)
		if !at.Equal(askedFor.UTC()) {
			t.Errorf("the armed fire moved off the time the attempt asked for: %s", at)
		}
	}
}

// A manual Run now has no successor to move, and must not invent one.
func TestRecurringFailureOutsideTheChainDoesNothing(t *testing.T) {
	p := orchUpdatePayload{Username: "u", IntervalSeconds: 600}
	armed := p
	if note := noteRecurringFailure(p, &armed, "", false); note != "" {
		t.Errorf("a manual run reported a backoff: %q", note)
	}
	if armed.ConsecutiveFailures != 0 {
		t.Error("a manual run counted toward the streak of the scheduled chain")
	}
}

// The standing half writes the time where the deferred re-arm will find it,
// through the same two fields pacing uses.
func TestStandingFailureBacksOffTheNextRun(t *testing.T) {
	sa := StandingAgent{Owner: "u", Name: "digest", IntervalSeconds: 3600}

	note := noteStandingFailure(&sa)
	if note == "" || !strings.Contains(note, "1 time(s)") {
		t.Fatalf("note does not name the streak: %q", note)
	}
	if sa.ConsecutiveFailures != 1 {
		t.Fatalf("streak = %d, want 1", sa.ConsecutiveFailures)
	}
	if d := time.Until(sa.NextAttemptAt); d < 119*time.Minute || d > 121*time.Minute {
		t.Errorf("next run %s out, wanted about twice the hourly cadence", d)
	}
	if !strings.Contains(sa.NextAttemptWhy, "consecutive failure") {
		t.Errorf("the record does not say why its next run moved: %q", sa.NextAttemptWhy)
	}

	// A second failure doubles again, and the row still explains itself.
	sa.NextAttemptAt = time.Time{}
	noteStandingFailure(&sa)
	if d := time.Until(sa.NextAttemptAt); d < 239*time.Minute || d > 241*time.Minute {
		t.Errorf("second failure is %s out, wanted about four hours", d)
	}
}

// A recurring task or standing agent whose run failed because the model did
// not answer is not backed off: its streak and its next time stay as they
// were, and its row says it runs again at its time. Any other failure still
// counts.
func TestAScheduleWaitsForTheModelInsteadOfBackingOff(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	PreInitScheduler()
	t.Cleanup(func() { RootDB = saved })
	down := fmt.Errorf(`Post "http://llm.invalid:8080/v1/chat/completions": dial tcp 192.0.2.1:8080: connect: connection refused`)

	p := orchUpdatePayload{Username: "u", SessionID: "s1", Prompt: "post the digest", IntervalSeconds: 600, ConsecutiveFailures: 1}
	armedID, err := ScheduleTask(OrchestrateScheduledUpdateKind, p, time.Now().Add(10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { UnscheduleTask(armedID) })
	armed := p
	if note := recurringFailureNote(down, p, &armed, armedID, true); !strings.Contains(note, "model did not answer") {
		t.Errorf("the row does not say it waits for the model: %q", note)
	}
	if armed.ConsecutiveFailures != 1 || armed.NextAttemptAt != "" {
		t.Errorf("the model being down backed the task off: streak %d, next %q", armed.ConsecutiveFailures, armed.NextAttemptAt)
	}
	// And through the fire itself: its run row says it waits for the model.
	fr := &fireRun{p: p, reArm: true, armedID: armedID, armed: p, udb: UserDB(RootDB, "u"), runErr: down, agentLabel: "Digest"}
	fr.reportable()
	if fr.armed.ConsecutiveFailures != 1 || fr.armed.NextAttemptAt != "" {
		t.Errorf("a fire that met the model down backed off: streak %d, next %q", fr.armed.ConsecutiveFailures, fr.armed.NextAttemptAt)
	}
	if runs := ListRuns(RootDB, "u", RunFilter{}); len(runs) == 0 || !strings.Contains(runs[0].Summary, "model did not answer") {
		t.Errorf("the fire's row does not say it waits for the model: %+v", runs)
	}
	if note := recurringFailureNote(errors.New("the agent is gone"), p, &armed, armedID, true); armed.ConsecutiveFailures != 2 || note == "" {
		t.Errorf("another failure did not count: streak %d, note %q", armed.ConsecutiveFailures, note)
	}

	sa := StandingAgent{Owner: "u", Name: "digest", IntervalSeconds: 3600}
	SaveStandingAgent(RootDB, sa)
	if note := standingFailureNote(down, sa); !strings.Contains(note, "model did not answer") {
		t.Errorf("the standing row does not say it waits for the model: %q", note)
	}
	if cur, _ := GetStandingAgent(RootDB, "u", "digest"); cur.ConsecutiveFailures != 0 || !cur.NextAttemptAt.IsZero() {
		t.Errorf("the model being down backed the standing agent off: %+v", cur)
	}
	standingFailureNote(errors.New("the agent is gone"), sa)
	if cur, _ := GetStandingAgent(RootDB, "u", "digest"); cur.ConsecutiveFailures != 1 {
		t.Errorf("another failure did not count: streak %d", cur.ConsecutiveFailures)
	}
}

const lastRunHead = "[How the last run of this schedule went"

// A run that completed with no failed calls leaves the next one nothing.
func TestACleanRunLeavesTheNextOneNoNote(t *testing.T) {
	r := RunRecord{Status: RunOK, Ended: time.Now(), Steps: []RunStep{{Name: "fetch_report", Result: "ok"}}}
	if got := lastRunLine(r, time.UTC); got != "" {
		t.Errorf("a clean run produced a note: %q", got)
	}
}

// A run that recovered still hands on the calls it got wrong: the next run
// makes the same call the same way otherwise.
func TestARecoveredRunStillHandsOnItsFailedCalls(t *testing.T) {
	r := RunRecord{Status: RunOK, Ended: time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC), Steps: []RunStep{
		{Name: "fetch_report", Err: "missing required field \"range\""},
		{Name: "post_summary", Result: "posted"},
		{Name: "fetch_report", Err: "missing required field \"range\" again"},
	}}
	got := lastRunLine(r, time.UTC)
	for _, want := range []string{lastRunHead, "2026-12-20 07:00", "fetch_report (2 times): missing required field \"range\"", "this task's notes"} {
		if !strings.Contains(got, want) {
			t.Errorf("the note is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "post_summary") || strings.Contains(got, "again") || strings.Contains(got, "flagged") || strings.Contains(got, "it failed") {
		t.Errorf("the note says more than the failed calls of a run that completed:\n%s", got)
	}
}

// How a run ended comes from its status: a failure gives its error, a flagged
// run the reason its summary leads with.
func TestTheNoteSaysHowTheLastRunEnded(t *testing.T) {
	failed := lastRunLine(RunRecord{Status: RunFailed, Err: "model unavailable\n  retry later", Summary: "Recurring fire errored"}, time.UTC)
	if !strings.Contains(failed, "it failed: model unavailable retry later.") {
		t.Errorf("a failed run's note does not give its error on one line:\n%s", failed)
	}
	flagged := lastRunLine(RunRecord{Status: RunAttention, Summary: "stopped early after 40 rounds, it used its rounds: cycle may be incomplete. " + strings.Repeat("digest ", 80)}, time.UTC)
	if !strings.Contains(flagged, "it was flagged for attention: stopped early after 40 rounds") {
		t.Errorf("a flagged run's note does not lead with its reason:\n%s", flagged)
	}
	if len(flagged) > 700 {
		t.Errorf("a long summary was not cut: %d bytes", len(flagged))
	}
}

// A run that failed many ways names a few and counts the rest.
func TestTheNoteCapsTheFailedCalls(t *testing.T) {
	var steps []RunStep
	for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
		steps = append(steps, RunStep{Name: "tool_" + n, Err: "broke"})
	}
	got := failedCallsLine(steps)
	if !strings.Contains(got, "tool_d: broke") || strings.Contains(got, "tool_e") || !strings.HasSuffix(got, "and 2 more") {
		t.Errorf("the failed calls were not capped at %d: %q", lastRunFailedToolsShown, got)
	}
}

// The note is read from the latest finished run of THIS schedule: another
// schedule's failure is not its business, and a clean run ends it.
func TestTheNoteReadsTheLatestRunOfThisSchedule(t *testing.T) {
	root := depStores(t, "u")
	saved := RootDB
	RootDB = root
	t.Cleanup(func() { RootDB = saved })
	at := time.Now().Add(-time.Hour)
	record := func(name string, status RunStatus, err string, offset time.Duration) {
		RecordRun(RootDB, RunRecord{Owner: "u", Agent: name, Status: status, Err: err, Started: at.Add(offset), Ended: at.Add(offset + time.Minute)}.AboutStanding(name))
	}
	this := RunFilter{}.AboutStanding("nightly")
	if got := lastRunNote("u", this); got != "" {
		t.Errorf("a schedule with no runs got a note: %q", got)
	}
	record("nightly", RunFailed, "the feed was down", 0)
	record("other", RunFailed, "not this one", 2*time.Minute)
	record("nightly", RunRunning, "", 3*time.Minute)
	got := lastRunNote("u", this)
	if !strings.Contains(got, "the feed was down") || strings.Contains(got, "not this one") {
		t.Errorf("the note is not this schedule's last finished run: %q", got)
	}
	record("nightly", RunOK, "", 4*time.Minute)
	if got := lastRunNote("u", this); got != "" {
		t.Errorf("a clean run did not end the note: %q", got)
	}
}

// End to end on a recurring task: a fire that failed is in the next fire's
// request, and a fire that worked ends it.
func TestAFireIsToldHowTheLastOneEnded(t *testing.T) {
	ff := newFireFixture(t, FakeTurn{Err: errors.New("model unavailable"), Repeat: true})
	ff.fire(true)
	next, ok := ff.successor()
	if !ok {
		t.Fatal("no armed successor to fire")
	}
	ff.llm = &FakeLLM{Turns: []FakeTurn{noteCall("checked"), {Content: "Posted.", Repeat: true}}}
	orchRef.LLM = ff.llm
	ff.p = next
	ff.fire(true)
	got := ff.request(0, "[SCHEDULED UPDATE: fire")
	if !strings.Contains(got, lastRunHead) || !strings.Contains(got, "model unavailable") {
		t.Fatalf("the fire after a failed one was not told how it ended:\n%s", got)
	}

	// The occurrence fired by hand is still queued beside the one it armed.
	armed := false
	for _, task := range ff.queued() {
		var p orchUpdatePayload
		if json.Unmarshal(task.Payload, &p) == nil && p.FireCount == next.FireCount+1 {
			ff.p, armed = p, true
		}
	}
	if !armed {
		t.Fatal("no armed successor after the second fire")
	}
	calls := ff.llm.Calls()
	ff.fire(true)
	if got := ff.request(calls, "[SCHEDULED UPDATE: fire"); got == "" || strings.Contains(got, lastRunHead) {
		t.Errorf("the fire after a clean one still carries the note:\n%s", got)
	}
}

// End to end on a standing schedule: its run's prompt carries the note, and
// a delegation, which has no runs of its own, does not.
func TestAStandingRunIsToldHowTheLastOneEnded(t *testing.T) {
	ff := newFireFixture(t, FakeTurn{Content: "Done.", Repeat: true})
	sa := StandingAgent{Name: "nightly", Owner: "u", AgentID: ff.agent.ID, Mission: "Check the feed."}
	RecordRun(RootDB, RunRecord{Owner: "u", Agent: sa.Name, Status: RunFailed, Err: "the feed was down", Started: time.Now().Add(-time.Hour), Ended: time.Now().Add(-time.Hour)}.AboutStanding(sa.Name))

	orchRef.runStanding(t.Context(), sa)
	if got := ff.request(0, sa.Mission); !strings.Contains(got, lastRunHead) || !strings.Contains(got, "the feed was down") {
		t.Fatalf("the standing run was not told how its last run ended:\n%s", got)
	}

	calls := ff.llm.Calls()
	delegated := sa
	delegated.DispatchedBy = []string{"other-agent"}
	orchRef.runStanding(t.Context(), delegated)
	if got := ff.request(calls, sa.Mission); got == "" || strings.Contains(got, lastRunHead) {
		t.Errorf("a delegation was handed the schedule's last run:\n%s", got)
	}
}

// A repeating job's next run is shown what its earlier runs changed outside
// gohort, newest first, from the run ledger: only marked calls, this
// schedule's own runs, the last week, and a count of what did not fit.
func TestTheNextRunIsShownWhatEarlierRunsDid(t *testing.T) {
	pinRootDB(t)
	now := time.Now()
	rec := func(name string, ago time.Duration, steps ...RunStep) {
		RecordRun(RootDB, RunRecord{Owner: "alice", Agent: name, Trigger: "schedule", Status: RunOK,
			Started: now.Add(-ago), Ended: now.Add(-ago), Steps: steps}.AboutStanding(name))
	}
	f := RunFilter{}.AboutStanding("Series")
	if got := doneListNote("alice", f, now); got != "" {
		t.Errorf("no runs, yet: %q", got)
	}
	rec("Series", 30*time.Hour, RunStep{Name: "forum", Args: `{"action":"reply","parent_id":"c1","content":"First   reply\nhere"}`, Acted: true})
	rec("Series", 2*time.Hour,
		RunStep{Name: "forum", Args: `{"action":"feed","submolt_name":"general"}`},
		RunStep{Name: "forum", Args: `{"action":"reply","parent_id":"c2","post_id":12345678,"content":"Second reply"}`, Acted: true},
		RunStep{Name: "forum", Args: `{"action":"delete_comment","comment_id":"c9"}`, Acted: true},
		RunStep{Name: "forum", Args: `{"action":"reply","parent_id":"c3"}`, Acted: true, Err: ""})
	rec("Series", 9*24*time.Hour, RunStep{Name: "forum", Args: `{"action":"reply","parent_id":"old"}`, Acted: true})
	rec("Other", time.Hour, RunStep{Name: "forum", Args: `{"action":"reply","parent_id":"elsewhere"}`, Acted: true})
	RecordRun(RootDB, RunRecord{Owner: "alice", Agent: "Series", Trigger: "schedule", Status: RunRunning, Started: now.Add(-time.Minute),
		Steps: []RunStep{{Name: "forum", Args: `{"action":"reply","parent_id":"unfinished"}`, Acted: true}}}.AboutStanding("Series"))

	got := doneListNote("alice", f, now)
	if !strings.HasPrefix(got, "[Already done by earlier runs of this task, newest first. Do not repeat these unless the task says to.]") {
		t.Fatalf("no header: %q", got)
	}
	order := []string{"forum reply (parent_id=c3)", "forum delete_comment (comment_id=c9)",
		`forum reply (parent_id=c2, post_id=12345678): "Second reply"`, `forum reply (parent_id=c1): "First reply here"`}
	last := -1
	for _, want := range order {
		i := strings.Index(got, want)
		if i < 0 || i < last {
			t.Errorf("missing or out of order %q in:\n%s", want, got)
		}
		last = i
	}
	for _, not := range []string{"feed", "old", "elsewhere", "unfinished"} {
		if strings.Contains(got, not) {
			t.Errorf("listed %q:\n%s", not, got)
		}
	}

	var many []RunStep
	for i := 0; i < 40; i++ {
		many = append(many, RunStep{Name: "forum", Args: fmt.Sprintf(`{"action":"reply","parent_id":"m%d"}`, i), Acted: true})
	}
	rec("Busy", time.Hour, many...)
	got = doneListNote("alice", RunFilter{}.AboutStanding("Busy"), now)
	if strings.Count(got, "\n- ") != 30 || !strings.HasSuffix(got, "(and 10 earlier)") {
		t.Errorf("a long list was not capped at 30 with a count:\n%s", got)
	}
}
