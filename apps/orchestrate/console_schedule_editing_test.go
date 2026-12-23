package orchestrate

import (
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/timing"
)

func strp(s string) *string { return &s }

// The Scheduler used to let you change WHEN a thing ran and, for two of the
// three kinds, nothing about WHAT it did. These pin the editing half that
// closed that: what each kind will accept, what it refuses, and the states a
// careless edit could otherwise leave behind.

// A monitor's record holds four kinds' worth of condition fields and the editor
// only ever draws one kind's. If "not sent" meant "set to empty", opening the
// modal on a poll monitor would silently blank everything else on the record.
func TestAnAbsentFieldIsNotAnEmptyOne(t *testing.T) {
	m := EventMonitor{
		Kind: EventKindPoll, WakeBrief: "say what broke",
		Check: "is the build red?", MatchContains: "YES",
		IntervalSeconds: 300,
	}
	// A body carrying only the interval — every other field absent.
	if err := applyMonitorUpdate(&m, monitorUpdateBody{IntervalMinutes: 10}); err != nil {
		t.Fatalf("a timing-only edit was refused: %v", err)
	}
	if m.IntervalSeconds != 600 {
		t.Errorf("interval is %d, want 600", m.IntervalSeconds)
	}
	if m.WakeBrief != "say what broke" || m.Check != "is the build red?" || m.MatchContains != "YES" {
		t.Errorf("a timing-only edit rewrote the condition: %+v", m)
	}
}

// An interval of zero is not a schedule anybody meant to set, so absent and
// zero can safely mean the same "leave it".
func TestNoIntervalMeansLeaveTheIntervalAlone(t *testing.T) {
	m := EventMonitor{Kind: EventKindPoll, Check: "c", WakeBrief: "b", IntervalSeconds: 900}
	if err := applyMonitorUpdate(&m, monitorUpdateBody{WakeBrief: strp("a new brief")}); err != nil {
		t.Fatalf("a brief-only edit was refused: %v", err)
	}
	if m.IntervalSeconds != 900 {
		t.Errorf("a brief-only edit reset the interval to %d", m.IntervalSeconds)
	}
	if m.WakeBrief != "a new brief" {
		t.Errorf("the brief did not take: %q", m.WakeBrief)
	}
}

// A field belonging to another kind is named rather than stored. Stored, it
// would be dead weight on the record and live weight in the reader's head: a
// poll monitor carrying a url reads like something that fetches it.
func TestAFieldTheKindDoesNotOwnIsRefusedByName(t *testing.T) {
	m := EventMonitor{Kind: EventKindPoll, Check: "c", WakeBrief: "b", IntervalSeconds: 60}
	err := applyMonitorUpdate(&m, monitorUpdateBody{URL: strp("https://example.invalid")})
	if err == nil {
		t.Fatal("a poll monitor accepted a url")
	}
	if !strings.Contains(err.Error(), "url") || !strings.Contains(err.Error(), EventKindPoll) {
		t.Errorf("the refusal does not say what was wrong: %q", err)
	}
	if m.URL != "" {
		t.Errorf("the refused field was stored anyway: %q", m.URL)
	}
}

// The push-triggered monitor is the reason the editor is offered on every kind
// now: it has no interval, but it has both of the other two halves.
func TestAWebhookHasNoIntervalButStillHasABrief(t *testing.T) {
	m := EventMonitor{Kind: EventKindWebhook, WakeBrief: "old"}
	if err := applyMonitorUpdate(&m, monitorUpdateBody{IntervalMinutes: 5}); err == nil {
		t.Error("a webhook accepted an interval")
	} else if !strings.Contains(err.Error(), "push-triggered") {
		t.Errorf("the refusal does not explain itself: %q", err)
	}
	if err := applyMonitorUpdate(&m, monitorUpdateBody{WakeBrief: strp("new")}); err != nil {
		t.Fatalf("a webhook refused a brief edit: %v", err)
	}
	if m.WakeBrief != "new" {
		t.Errorf("brief is %q", m.WakeBrief)
	}
}

// Each kind's own condition fields go through, and the empty ones that MEAN
// something keep meaning it: match_contains falls back to YES at fire time and
// format_script falls back to the built-in diff, so both are clearable.
func TestEachKindEditsItsOwnCondition(t *testing.T) {
	poll := EventMonitor{Kind: EventKindPoll, Check: "old?", MatchContains: "YEP", WakeBrief: "b"}
	if err := applyMonitorUpdate(&poll, monitorUpdateBody{Check: strp("is it raining?"), MatchContains: strp("")}); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if poll.Check != "is it raining?" || poll.MatchContains != "" {
		t.Errorf("poll condition did not take: %+v", poll)
	}

	http := EventMonitor{Kind: EventKindHTTP, URL: "https://old.invalid", CompareOp: ">", Threshold: "10", WakeBrief: "b"}
	if err := applyMonitorUpdate(&http, monitorUpdateBody{
		URL: strp("https://new.invalid"), JSONPath: strp("result.0.price"), CompareOp: strp("<"), Threshold: strp("42"),
	}); err != nil {
		t.Fatalf("http_poll: %v", err)
	}
	if http.URL != "https://new.invalid" || http.CompareOp != "<" || http.Threshold != "42" || http.JSONPath != "result.0.price" {
		t.Errorf("http_poll condition did not take: %+v", http)
	}

	watch := EventMonitor{Kind: EventKindWatch, ToolName: "bridge_cred_x", FormatScript: "print(1)", WakeBrief: "b"}
	if err := applyMonitorUpdate(&watch, monitorUpdateBody{FormatScript: strp("")}); err != nil {
		t.Fatalf("watch: %v", err)
	}
	if watch.FormatScript != "" {
		t.Errorf("clearing the format script left %q, so there is no way back to the built-in diff", watch.FormatScript)
	}
}

// A monitor that fires with nothing to say, or polls without a question, or
// compares with an operator the comparison will refuse hours later into a log
// nobody reads. All three are caught at the edit.
func TestAnEditCannotLeaveAMonitorWithNothingToDo(t *testing.T) {
	cases := []struct {
		name string
		mon  EventMonitor
		body monitorUpdateBody
		says string
	}{
		{"blanking a brief it has", EventMonitor{Kind: EventKindPoll, Check: "c", WakeBrief: "b"},
			monitorUpdateBody{WakeBrief: strp("   ")}, "needs to keep one"},
		{"blank check", EventMonitor{Kind: EventKindPoll, Check: "c", WakeBrief: "b"},
			monitorUpdateBody{Check: strp("")}, "needs a check"},
		{"blank url", EventMonitor{Kind: EventKindHTTP, URL: "u", CompareOp: ">", Threshold: "1", WakeBrief: "b"},
			monitorUpdateBody{URL: strp("")}, "needs a url"},
		{"blank threshold", EventMonitor{Kind: EventKindHTTP, URL: "u", CompareOp: ">", Threshold: "1", WakeBrief: "b"},
			monitorUpdateBody{Threshold: strp("")}, "needs a threshold"},
		{"nonsense operator", EventMonitor{Kind: EventKindHTTP, URL: "u", CompareOp: ">", Threshold: "1", WakeBrief: "b"},
			monitorUpdateBody{CompareOp: strp("=>")}, "compare_op"},
		{"interval below the floor", EventMonitor{Kind: EventKindPoll, Check: "c", WakeBrief: "b"},
			monitorUpdateBody{IntervalSeconds: 2}, "too small"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := c.mon
			err := applyMonitorUpdate(&c.mon, c.body)
			if err == nil {
				t.Fatal("the edit was accepted")
			}
			if !strings.Contains(err.Error(), c.says) {
				t.Errorf("the refusal does not say why: %q", err)
			}
			// EventMonitor carries a map, so compare the fields an edit
			// could have touched rather than the whole struct.
			if c.mon.WakeBrief != before.WakeBrief || c.mon.Check != before.Check ||
				c.mon.MatchContains != before.MatchContains || c.mon.URL != before.URL ||
				c.mon.JSONPath != before.JSONPath || c.mon.Regex != before.Regex ||
				c.mon.CompareOp != before.CompareOp || c.mon.Threshold != before.Threshold ||
				c.mon.FormatScript != before.FormatScript || c.mon.IntervalSeconds != before.IntervalSeconds {
				t.Errorf("a refused edit changed the record anyway:\n got %+v\nwant %+v", c.mon, before)
			}
		})
	}
}

// The stored edge/baseline state describes the condition that was replaced.
// Left alone, an http_poll whose threshold moved past the current value reports
// a RECOVERY from a breach of a threshold that never existed.
func TestChangingWhatItWatchesForDropsTheOldBaseline(t *testing.T) {
	base := EventMonitor{Kind: EventKindHTTP, URL: "https://x.invalid", CompareOp: ">", Threshold: "100", WakeBrief: "b"}
	moved := base
	moved.Threshold = "200"
	if !monitorConditionChanged(base, moved) {
		t.Error("a moved threshold does not count as a changed condition, so the stale breach flag survives it")
	}
	for _, c := range []struct {
		name string
		edit func(*EventMonitor)
	}{
		{"a new brief", func(m *EventMonitor) { m.WakeBrief = "something else" }},
		{"a new interval", func(m *EventMonitor) { m.IntervalSeconds = 3600 }},
		{"a rewritten format script", func(m *EventMonitor) { m.FormatScript = "print('x')" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			after := base
			c.edit(&after)
			if monitorConditionChanged(base, after) {
				t.Error("this counts as a condition change, so it throws away the baseline and silently eats the next change")
			}
		})
	}
}

// The standing agent's half of the same question: the mission is editable from
// the Scheduler now, and cannot be edited into nothing.
func TestAScheduledAgentsMissionIsEditableButNotErasable(t *testing.T) {
	sa := StandingAgent{Name: "nightly", Mission: "review yesterday", Cron: "daily 09:00"}
	if err := applyStandingUpdate(&sa, standingUpdateBody{Cron: "daily 09:00", Mission: strp("  review last week  ")}); err != nil {
		t.Fatalf("a mission edit was refused: %v", err)
	}
	if sa.Mission != "review last week" {
		t.Errorf("mission is %q, want it trimmed and replaced", sa.Mission)
	}

	// Absent preserves, which is what a timing-only caller sends.
	if err := applyStandingUpdate(&sa, standingUpdateBody{IntervalMinutes: 30}); err != nil {
		t.Fatalf("a timing-only edit was refused: %v", err)
	}
	if sa.Mission != "review last week" {
		t.Errorf("a timing-only edit blanked the mission: %q", sa.Mission)
	}
	if sa.Cron != "" || sa.IntervalSeconds != 1800 {
		t.Errorf("switching to an interval left cron=%q interval=%d", sa.Cron, sa.IntervalSeconds)
	}

	// Sent empty is refused, and leaves the record alone.
	before := sa
	if err := applyStandingUpdate(&sa, standingUpdateBody{IntervalMinutes: 30, Mission: strp("\n  ")}); err == nil {
		t.Error("a scheduled agent accepted an empty mission, so it now fires on time with nothing to do")
	} else if !strings.Contains(err.Error(), "needs to keep one") {
		t.Errorf("the refusal does not say why: %q", err)
	}
	if sa.Mission != before.Mission {
		t.Errorf("a refused edit changed the mission anyway: %q", sa.Mission)
	}
}

// Cron beats an interval, matching StandingAgent's own precedence, and the
// loser is CLEARED rather than left behind to disagree with the winner.
func TestOneScheduleWinsAndTheOtherIsCleared(t *testing.T) {
	sa := StandingAgent{Mission: "m", IntervalSeconds: 600}
	if err := applyStandingUpdate(&sa, standingUpdateBody{Cron: "FRI 21:30", IntervalMinutes: 10}); err != nil {
		t.Fatal(err)
	}
	if sa.Cron != "FRI 21:30" || sa.IntervalSeconds != 0 {
		t.Errorf("cron=%q interval=%d: both are set, so the record disagrees with itself", sa.Cron, sa.IntervalSeconds)
	}
	if err := applyStandingUpdate(&sa, standingUpdateBody{}); err == nil {
		t.Error("an edit with no schedule at all was accepted")
	}
}

// The editor is only reachable if the row offers the button. Every monitor now
// has something to edit, including the push-triggered one that has no clock.
func TestEveryMonitorRowOffersTheEditor(t *testing.T) {
	for _, schedulable := range []bool{true, false} {
		row := map[string]any{"_schedulable": schedulable}
		addSchedulerActionFlags(row, schedKindMonitor)
		if row["_edit_monitor"] != true {
			t.Errorf("schedulable=%v: no edit button, so its brief and condition are unreachable from this page", schedulable)
		}
		// Test still belongs only to the kinds that have a check to run.
		if got := row["_test_monitor"] == true; got != schedulable {
			t.Errorf("schedulable=%v: _test_monitor=%v", schedulable, got)
		}
	}
}

// --- what a row says about itself ---------------------------------------

// A streak that is invisible until it parks or backs off leaves a row reading
// "active", a next run well off its cadence, and nothing joining the two.
func TestAFailingScheduleSaysSoWhileItIsStillFailing(t *testing.T) {
	loc := time.UTC
	if got := scheduleFailingLabel(0, 3, time.Time{}, loc); got != "" {
		t.Errorf("a healthy row gained a line: %q", got)
	}
	// A monitor set to pause after 3 failures says what it is counting towards.
	got := scheduleFailingLabel(2, 3, time.Time{}, loc)
	if !strings.Contains(got, "2 time(s)") || !strings.Contains(got, "stops at 3") {
		t.Errorf("a monitor's streak does not say what it is counting towards: %q", got)
	}
	// A standing agent or a recurring task backs off instead, so the label
	// carries where the next attempt went rather than a bound.
	at := time.Date(2026, 9, 18, 21, 30, 0, 0, time.UTC)
	got = scheduleFailingLabel(4, 0, at, loc)
	if strings.Contains(got, "stops at") {
		t.Errorf("a backing-off schedule claims a park bound it does not have: %q", got)
	}
	if !strings.Contains(got, "next try") || !strings.Contains(got, "2026-09-18") {
		t.Errorf("a backed-off row does not say when to expect the next word: %q", got)
	}
}

// A paused, parked or push-triggered monitor has a stale NextCheck on the
// record. Reporting it would be a promise it is not going to keep.
func TestOnlyALiveMonitorClaimsANextCheck(t *testing.T) {
	due := time.Now().Add(time.Hour)
	live := EventMonitor{Kind: EventKindPoll, NextCheck: due}
	if monitorNextRun(live) == "" {
		t.Error("a running monitor reports no next check, so it sorts with the stopped ones")
	}
	for _, c := range []struct {
		name string
		mon  EventMonitor
	}{
		{"paused", EventMonitor{Kind: EventKindPoll, NextCheck: due, Paused: true}},
		{"parked", EventMonitor{Kind: EventKindPoll, NextCheck: due, Broken: true}},
		{"push-triggered", EventMonitor{Kind: EventKindWebhook, NextCheck: due}},
		{"never armed", EventMonitor{Kind: EventKindPoll}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := monitorNextRun(c.mon); got != "" {
				t.Errorf("claims a next check of %q", got)
			}
		})
	}
}

// The page answers "what is this going to do on its own". In store order that
// takes reading every date on it.
func TestEachSectionReadsInTheOrderItWillHappen(t *testing.T) {
	row := func(section, name, next string) map[string]any {
		return map[string]any{"_section": section, "name": name, "next_run": next}
	}
	rows := []map[string]any{
		row(schedSectionStanding, "later", "2026-09-18T21:00:00Z"),
		row(schedSectionStanding, "paused", ""),
		row(schedSectionStanding, "soonest", "2026-09-18T09:00:00Z"),
		row(schedSectionMonitors, "watcher", "2026-09-18T08:00:00Z"),
		row(schedSectionRecurring, "task", "2026-09-18T23:00:00Z"),
	}
	sortSchedulerRows(rows)
	var got []string
	for _, r := range rows {
		got = append(got, r["name"].(string))
	}
	want := []string{"soonest", "later", "paused", "task", "watcher"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("order is %v, want %v", got, want)
	}
}

// A monitor's 08:00 check is earlier than a standing agent's 09:00 run, and
// must still be drawn under its own heading: the cards layout starts a section
// every time _section changes, so a global sort by time would redraw the
// headings on nearly every row.
func TestSortingNeverScattersTheSections(t *testing.T) {
	rows := []map[string]any{
		{"_section": schedSectionStanding, "name": "a", "next_run": "2026-09-18T09:00:00Z"},
		{"_section": schedSectionMonitors, "name": "b", "next_run": "2026-09-18T08:00:00Z"},
		{"_section": schedSectionStanding, "name": "c", "next_run": "2026-09-18T10:00:00Z"},
	}
	sortSchedulerRows(rows)
	seen := map[string]int{}
	last := ""
	for _, r := range rows {
		s := r["_section"].(string)
		if s != last {
			seen[s]++
			last = s
		}
	}
	for section, runs := range seen {
		if runs != 1 {
			t.Errorf("%s is drawn %d times, so its heading repeats down the page", section, runs)
		}
	}
}

// Sorting a list somebody is aiming at must not shuffle it between refreshes.
func TestTwoRowsDueAtTheSameMomentKeepAFixedOrder(t *testing.T) {
	at := "2026-09-18T09:00:00Z"
	first := []map[string]any{
		{"_section": schedSectionStanding, "name": "zulu", "next_run": at},
		{"_section": schedSectionStanding, "name": "alpha", "next_run": at},
	}
	second := []map[string]any{
		{"_section": schedSectionStanding, "name": "alpha", "next_run": at},
		{"_section": schedSectionStanding, "name": "zulu", "next_run": at},
	}
	sortSchedulerRows(first)
	sortSchedulerRows(second)
	if first[0]["name"] != "alpha" || second[0]["name"] != "alpha" {
		t.Errorf("the same two rows came back in two different orders: %v then %v", first, second)
	}
}

// A stamp that will not parse must read as "no next attempt", not as the epoch
// — which would sort a healthy task to the very top of its section.
func TestAnUnreadableStampIsNoStampAtAll(t *testing.T) {
	if got := parseSchedTime("not a time"); !got.IsZero() {
		t.Errorf("parsed junk as %v", got)
	}
	if got := parseSchedTime(""); !got.IsZero() {
		t.Errorf("parsed empty as %v", got)
	}
	want := time.Date(2026, 9, 18, 21, 30, 0, 0, time.UTC)
	if got := parseSchedTime("2026-09-18T21:30:00Z"); !got.Equal(want) {
		t.Errorf("parsed %v, want %v", got, want)
	}
}

// The refusal is about BLANKING a field, not about having one. A schedule that
// legitimately carries neither is common, and demanding one at the edit made
// those records uneditable: their timing could not be changed without first
// inventing text for something that does not read it.
func TestASchedulePlainlyWithoutOneCanStillBeEdited(t *testing.T) {
	// A pipeline or machine schedule: create_standing_agent defaults the
	// mission only when neither is set, and the runner falls back to the def's
	// own name.
	sa := StandingAgent{Name: "nightly", PipelineID: "p1", Cron: "daily 09:00"}
	if err := applyStandingUpdate(&sa, standingUpdateBody{IntervalMinutes: 30, Mission: strp("")}); err != nil {
		t.Errorf("a machine/pipeline schedule with no mission could not be retimed: %v", err)
	}
	if sa.IntervalSeconds != 1800 {
		t.Errorf("the retime did not take: interval=%d", sa.IntervalSeconds)
	}

	// A monitor created without a brief: create_event_monitor requires only a
	// name and a kind, and a notify=text monitor never wakes an agent at all.
	m := EventMonitor{Kind: EventKindWatch, ToolName: "bridge_cred_x", Notify: EventNotifyText}
	if err := applyMonitorUpdate(&m, monitorUpdateBody{WakeBrief: strp(""), FormatScript: strp("print(1)")}); err != nil {
		t.Errorf("a briefless monitor could not have its format script fixed: %v", err)
	}
	if m.FormatScript != "print(1)" {
		t.Errorf("the edit did not take: %q", m.FormatScript)
	}
}

// Re-arming computes the next check as now plus the WHOLE interval, so an edit
// that changed no timing must not do it: a one-word fix to a six-hourly watch
// would push its next look six hours out.
func TestAnEditThatChangedNoTimingKeepsItsPlaceInTheQueue(t *testing.T) {
	soon := time.Now().Add(4 * time.Hour)
	armed := EventMonitor{Kind: EventKindWatch, IntervalSeconds: 6 * 3600, SchedulerID: "task-1", NextCheck: soon}
	after := armed
	after.FormatScript = "print(1)"
	if monitorNeedsRearm(armed, after) {
		t.Error("a format-script edit re-arms, so the next check jumps a full interval out")
	}
	retimed := armed
	retimed.IntervalSeconds = 3600
	if !monitorNeedsRearm(armed, retimed) {
		t.Error("an interval change did not re-arm, so the new cadence never takes effect")
	}
	// A record that lost its task re-arms whatever changed: a save is the
	// chance to repair one, and it had no clock worth preserving.
	stranded := armed
	stranded.SchedulerID = ""
	if !monitorNeedsRearm(armed, stranded) {
		t.Error("a monitor with no scheduler task was left unarmed")
	}
	stale := armed
	stale.NextCheck = time.Now().Add(-time.Hour)
	if !monitorNeedsRearm(armed, stale) {
		t.Error("a monitor whose next check is in the past was left unarmed")
	}

	sa := StandingAgent{Cron: "daily 09:00", SchedulerID: "task-2", NextRun: soon, Mission: "m"}
	rebriefed := sa
	rebriefed.Mission = "something else"
	if standingNeedsRearm(sa, rebriefed) {
		t.Error("a mission edit re-arms an unchanged schedule")
	}
	moved := sa
	moved.Cron = "daily 07:00"
	if !standingNeedsRearm(sa, moved) {
		t.Error("a cron change did not re-arm")
	}
}

// An edit rebuilds a recurring task's payload from a RecurringSpec, so anything
// left out of that spec is DELETED by a retime. The objective is the dangerous
// one: the task silently becomes an unbounded cadence that will never stop at
// the thing it was created to reach, and the judge's verdicts go with it. The
// Scheduler now prints that objective on the very row whose Edit button lands
// there, which is what makes a silent loss worth a test.
func TestRetimingATaskDoesNotDeleteItsGoal(t *testing.T) {
	src := readFile(t, "console_recurring.go")
	// The spec is built apart from the handler, so a finished task's
	// restart is built the same way (recurringEditSpec).
	i := strings.Index(src, "func recurringEditSpec(")
	if i < 0 {
		t.Fatal("the edit's spec builder has been renamed")
	}
	body := src[i:]
	if j := strings.Index(body, "\nfunc "); j > 0 {
		body = body[:j]
	}
	// Whitespace-collapsed: gofmt re-aligns a struct literal's columns whenever
	// a comment splits it, so matching on the exact spacing pins the formatter
	// rather than the behaviour.
	flat := strings.Join(strings.Fields(body), " ")
	for _, field := range []string{"Until", "MaxAttempts", "Attempts", "AttemptsBase", "FireCount", "CreatedAt"} {
		if !strings.Contains(flat, field+": found."+field+",") {
			t.Errorf("an edit drops %s, so a retime destroys it", field)
		}
	}

	// And the spec has somewhere to put them, or the handler could not carry
	// them even if it tried.
	spec := readFile(t, "recurring_pattern.go")
	specFlat := strings.Join(strings.Fields(spec), " ")
	for _, field := range []string{"Until string", "MaxAttempts int", "Attempts []ObjectiveAttempt", "AttemptsBase int", "FireCount int", "CreatedAt string"} {
		if !strings.Contains(specFlat, field) {
			t.Errorf("RecurringSpec has no %s, so an edit cannot preserve it", field)
		}
	}
	// ScheduleOrchestrateUpdate has to read them back onto the payload.
	built := readFile(t, "scheduled_updates.go")
	flatBuilt := strings.Join(strings.Fields(built), " ")
	for _, field := range []string{"Attempts", "AttemptsBase"} {
		if !strings.Contains(flatBuilt, field+": spec."+field+",") {
			t.Errorf("the payload is built without %s, so the spec carries it nowhere", field)
		}
	}
}

// An unnamed task's label is DERIVED from its directive's first line. Handing
// that derived value to the editor's Name box posts it back as an explicit
// name, so rewriting the directive would leave the card titled with the old
// first line forever.
func TestAnUnnamedTaskDoesNotGetNamedByBeingOpened(t *testing.T) {
	src := readFile(t, "console_recurring.go")
	// The fields are built apart from the handler, so a finished task's
	// editor is handed the same ones (recurringEditView).
	i := strings.Index(src, "func recurringEditView(")
	if i < 0 {
		t.Fatal("the editor's field builder has been renamed")
	}
	body := src[i:]
	if j := strings.Index(body, "\nfunc "); j > 0 {
		body = body[:j]
	}
	if strings.Contains(strings.Join(strings.Fields(body), " "), `"name": recurringName(p)`) {
		t.Error("the editor is handed the DERIVED name, which it posts straight back as a stored one")
	}
	if !strings.Contains(strings.Join(strings.Fields(body), " "), `"name": strings.TrimSpace(p.Name)`) {
		t.Error("the editor is not handed the stored name")
	}
}

// --- filtering -----------------------------------------------------------

// A chip tests ONE field, so a question that is two facts joined is answered
// here rather than by teaching core/ui what a schedule is. Both of these are
// composed, because neither maps onto a field that already exists.
func TestTheTwoStateQuestionsAreAnsweredServerSide(t *testing.T) {
	cases := []struct {
		name          string
		row           map[string]any
		wantAttention bool
		wantAtRest    bool
	}{
		{"healthy and running", map[string]any{}, false, false},
		// Again and again, not once: one failed fire is usually a blip, and
		// one guardrail stop is usually the guardrail doing its job.
		{"a live failing streak", map[string]any{"failing": "failed 2 time(s) in a row", "_fail_streak": float64(2)}, true, false},
		{"one failure", map[string]any{"failing": "failed 1 time(s) in a row", "_fail_streak": float64(1)}, false, false},
		{"stopped by a guardrail again and again", map[string]any{"guarded": "stopped by guardrail \"x\" 3 time(s) in a row", "_guard_streak": float64(3)}, true, false},
		{"stopped by a guardrail once", map[string]any{"_guard_streak": float64(1)}, false, false},
		{"parked", map[string]any{"_broken": true}, true, true},
		// A parked row needs attention whether or not its checks were failing:
		// relink-needed arrives with no streak at all.
		{"parked with no streak", map[string]any{"_broken": true, "failing": ""}, true, true},
		// And a row at rest is not automatically a row with a problem: one that
		// spent its fires, or met its goal, is simply done.
		{"paused by its owner", map[string]any{"_paused": true}, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			addSchedulerFilterFlags(c.row)
			if c.row["_attention"] != c.wantAttention {
				t.Errorf("_attention=%v want %v", c.row["_attention"], c.wantAttention)
			}
			if c.row["_at_rest"] != c.wantAtRest {
				t.Errorf("_at_rest=%v want %v", c.row["_at_rest"], c.wantAtRest)
			}
		})
	}
}

// Every chip has to name a field the rows actually carry, or it filters to
// nothing and looks like a page with no schedules on it.
func TestEveryChipNamesAFieldTheRowsCarry(t *testing.T) {
	// One row of each kind, through the same conversion the endpoint uses.
	rows := []map[string]any{
		schedulerRow(consoleAgentRow{Name: "a", ID: "a", Objective: "ship it"}, schedSectionStanding, schedKindStanding),
		schedulerRow(consoleRecurringRow{Name: "t", ID: "t", Failing: "failed 1 time(s) in a row"}, schedSectionRecurring, schedKindRecurring),
		schedulerRow(consoleMonitorRow{Name: "m", ID: "m", Paused: true}, schedSectionMonitors, schedKindMonitor),
	}
	for _, f := range schedulerFilters() {
		if len(f.Options) == 0 {
			t.Fatalf("filter %q has no options", f.Label)
		}
		// The first option is the default, and the default must hide nothing.
		if first := f.Options[0]; first.Field != "" {
			t.Errorf("filter %q opens on %q, which hides rows before anybody chose to", f.Label, first.Label)
		}
		for _, opt := range f.Options[1:] {
			if opt.Field == "" {
				t.Errorf("filter %q option %q tests nothing, so it is a second All chip", f.Label, opt.Label)
				continue
			}
			matched := false
			for _, row := range rows {
				if _, ok := row[opt.Field]; ok {
					matched = true
					break
				}
			}
			if !matched {
				t.Errorf("chip %q reads %q, which no scheduler row carries: it can only ever show nothing", opt.Label, opt.Field)
			}
		}
	}
	// The kind chips must spell the kinds EXACTLY, or they match no row. By
	// kind, not section: a paused agent is in Stopped and is still an agent.
	kinds := map[string]bool{schedKindStanding: true, schedKindRecurring: true, schedKindMonitor: true}
	for _, opt := range schedulerFilters()[0].Options[1:] {
		if opt.Field != "_kind" || !kinds[opt.Equals] {
			t.Errorf("kind chip %q filters on %s=%q, which is not a kind a row has", opt.Label, opt.Field, opt.Equals)
		}
		delete(kinds, opt.Equals)
	}
	for kind := range kinds {
		t.Errorf("kind %q has no chip, so there is no way to ask for just those", kind)
	}
	// And the two sections of what will not run have a chip each.
	states := map[string]bool{schedSectionStopped: true, schedSectionDone: true}
	for _, opt := range schedulerFilters()[1].Options[1:] {
		if opt.Field == "_section" {
			delete(states, opt.Equals)
		}
	}
	for section := range states {
		t.Errorf("section %q has no chip, so there is no way to ask for just those", section)
	}
}

// A schedule that will not run again is never listed among the ones that
// will: paused or parked goes to Stopped, finished to Completed, whatever its
// kind, and the kind still names it for the chips.
func TestStoppedAndCompletedHaveTheirOwnSections(t *testing.T) {
	cases := []struct {
		name string
		row  map[string]any
		want string
	}{
		{"running agent", schedulerRow(consoleAgentRow{Name: "a", ID: "a"}, schedSectionStanding, schedKindStanding), schedSectionStanding},
		{"paused agent", schedulerRow(consoleAgentRow{Name: "a", ID: "a", Paused: true}, schedSectionStanding, schedKindStanding), schedSectionStopped},
		{"parked task", schedulerRow(consoleRecurringRow{Name: "t", ID: "t", Broken: true}, schedSectionRecurring, schedKindRecurring), schedSectionStopped},
		{"paused monitor", schedulerRow(consoleMonitorRow{Name: "m", ID: "m", Paused: true}, schedSectionMonitors, schedKindMonitor), schedSectionStopped},
		{"finished monitor", schedulerRow(consoleMonitorRow{Name: "m", ID: "m", Paused: true, Done: true}, schedSectionMonitors, schedKindMonitor), schedSectionDone},
	}
	for _, c := range cases {
		if got := c.row["_section"]; got != c.want {
			t.Errorf("%s is under %q, want %q", c.name, got, c.want)
		}
	}
	if k := cases[1].row["_kind"]; k != schedKindStanding {
		t.Errorf("a stopped agent lost its kind: %v", k)
	}
}

// Both ways in to the page get them. A filter on one entry and not the other is
// the shape the merged view was built to end.
func TestBothSchedulerEntriesFilter(t *testing.T) {
	page := readFile(t, "page_chat.go")
	if n := strings.Count(page, "Filters:           schedulerFilters(),"); n != 2 {
		t.Errorf("schedulerFilters() is wired to %d of the two Scheduler entries", n)
	}
	if n := strings.Count(page, "SearchPlaceholder: schedulerSearchHint,"); n != 2 {
		t.Errorf("the search box is wired to %d of the two Scheduler entries", n)
	}
}

// A scheduled agent moves between a fixed interval, random gaps and a clock
// time in the editor, and each move leaves only the shape it was moved to.
func TestStandingUpdateSwitchesToRandomAndBack(t *testing.T) {
	sa := StandingAgent{Name: "poster", Mission: "post", IntervalSeconds: 45 * 60}
	if err := applyStandingUpdate(&sa, standingUpdateBody{IntervalMinutes: 30, MaxIntervalMinutes: 60}); err != nil {
		t.Fatal(err)
	}
	if sa.IntervalSeconds != 1800 || sa.MaxIntervalSeconds != 3600 {
		t.Fatalf("random not applied: %+v", sa)
	}
	if !standingNeedsRearm(StandingAgent{IntervalSeconds: 1800}, sa) {
		t.Error("a change to the random bound did not re-arm the schedule")
	}
	if err := applyStandingUpdate(&sa, standingUpdateBody{IntervalMinutes: 30, MaxIntervalMinutes: 30}); err == nil {
		t.Error("a longest gap equal to the shortest was accepted")
	}
	if err := applyStandingUpdate(&sa, standingUpdateBody{IntervalMinutes: 45}); err != nil || sa.MaxIntervalSeconds != 0 {
		t.Fatalf("back to fixed kept the random bound: %+v %v", sa, err)
	}
	sa.MaxIntervalSeconds = 3600
	if err := applyStandingUpdate(&sa, standingUpdateBody{Cron: "daily 09:00"}); err != nil || sa.MaxIntervalSeconds != 0 || sa.IntervalSeconds != 0 {
		t.Fatalf("a clock time kept the interval: %+v %v", sa, err)
	}
}

// The schedule tool's random cadence for a scheduled agent: gaps from
// min_gap_minutes to max_gap_minutes, and no times-a-day shape.
func TestStandingRandomGapsFromScheduleArgs(t *testing.T) {
	lo, hi, err := standingRandomGaps(map[string]any{"min_gap_minutes": float64(30), "max_gap_minutes": float64(60)}, 0)
	if err != nil || lo != 1800 || hi != 3600 {
		t.Fatalf("got %d-%d, %v", lo, hi, err)
	}
	if lo, _, err := standingRandomGaps(map[string]any{"max_gap_minutes": float64(60)}, 1200); err != nil || lo != 1200 {
		t.Fatalf("time's interval not used as the shortest gap: %d %v", lo, err)
	}
	if _, _, err := standingRandomGaps(map[string]any{"min_gap_minutes": float64(30)}, 0); err == nil {
		t.Error("random with no longest gap was accepted")
	}
	if _, _, err := standingRandomGaps(map[string]any{"times_per_day": float64(4), "min_gap_minutes": float64(30), "max_gap_minutes": float64(60)}, 0); err == nil {
		t.Error("times_per_day was accepted for a scheduled agent")
	}
}

// The editor's "only between" pair: both or neither, an end after the start,
// and a clock-time schedule drops it.
func TestStandingUpdateWindow(t *testing.T) {
	sa := StandingAgent{Name: "poster", Mission: "post", IntervalSeconds: 3600}
	if err := applyStandingUpdate(&sa, standingUpdateBody{IntervalMinutes: 30, MaxIntervalMinutes: 60, ActiveFrom: "09:00", ActiveTo: "17:00"}); err != nil {
		t.Fatal(err)
	}
	if !sa.HasWindow || sa.WindowFromMin != 540 || sa.WindowToMin != 1020 {
		t.Fatalf("window not applied: %+v", sa)
	}
	if err := applyStandingUpdate(&sa, standingUpdateBody{IntervalMinutes: 30, ActiveFrom: "09:00"}); err == nil {
		t.Error("half a window was accepted")
	}
	if err := applyStandingUpdate(&sa, standingUpdateBody{IntervalMinutes: 30, ActiveFrom: "17:00", ActiveTo: "09:00"}); err == nil {
		t.Error("a window ending before it starts was accepted")
	}
	if err := applyStandingUpdate(&sa, standingUpdateBody{Cron: "daily 09:00"}); err != nil || sa.HasWindow {
		t.Fatalf("a clock time kept the window: %+v %v", sa, err)
	}
}

// The shared timing replaces the old fields outright when the dialog sends it,
// and is refused when it cannot fire.
func TestStandingUpdateTakesSharedTiming(t *testing.T) {
	sa := StandingAgent{Name: "poster", Mission: "post", Cron: "daily 09:00"}
	spec := timing.Spec{Days: timing.Weekdays, How: timing.HowRandomCount, PerDay: 3, HasWindow: true, WindowFrom: 540, WindowTo: 1020}
	if err := applyStandingUpdate(&sa, standingUpdateBody{Timing: &spec}); err != nil {
		t.Fatal(err)
	}
	if !sa.Timing.Set() || sa.Cron != "" || sa.IntervalSeconds != 0 {
		t.Fatalf("the old fields survived beside the new: %+v", sa)
	}
	if got := StandingScheduleLabel(sa); got != "3 times a day at random between 09:00 and 17:00, weekdays" {
		t.Errorf("label %q", got)
	}
	bad := timing.Spec{How: timing.HowTimes}
	if err := applyStandingUpdate(&sa, standingUpdateBody{Timing: &bad}); err == nil {
		t.Error("a timing that cannot fire was accepted")
	}
	// An old-form edit after it is the whole answer again.
	if err := applyStandingUpdate(&sa, standingUpdateBody{Cron: "weekdays 08:00"}); err != nil || sa.Timing.Set() {
		t.Fatalf("an old-form edit left the shared timing in place: %+v %v", sa, err)
	}
}

// A recurring task's old pattern reads into the shared form for the dialog,
// and a task saved with the shared form fires by it, held to the floor.
func TestRecurringTakesSharedTiming(t *testing.T) {
	daily := recurringTimingOut(orchUpdatePayload{Pattern: RecurringDaily, AtMinutes: []int{480, 1080}})
	if daily.How != timing.HowTimes || len(daily.Times) != 2 {
		t.Errorf("daily at two times: %+v", daily)
	}
	rnd := recurringTimingOut(orchUpdatePayload{Pattern: RecurringRandom, TimesPerDay: 4, HasWindow: true, WindowFromMin: 480, WindowToMin: 960})
	if rnd.How != timing.HowRandomCount || rnd.PerDay != 4 || !rnd.HasWindow {
		t.Errorf("random count with a window: %+v", rnd)
	}
	gap := recurringTimingOut(orchUpdatePayload{Pattern: RecurringRandom, MinGapSeconds: 1800, MaxGapSeconds: 3600})
	if gap.How != timing.HowRandomGap || gap.MaxGapSeconds != 3600 {
		t.Errorf("random gaps: %+v", gap)
	}

	p := orchUpdatePayload{Timing: timing.Spec{How: timing.HowDaily, Times: []int{9 * 60}}}
	now := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)
	next, err := computeNextFire(&p, now)
	if err != nil || !next.Equal(time.Date(2026, 10, 13, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("a task with shared timing fired at %s (%v)", next, err)
	}
	if recurringTimingFloor(timing.Spec{How: timing.HowEvery, EverySeconds: 1}, time.Minute) == nil {
		t.Error("an interval under the deployment floor was accepted")
	}
}

// A monitor's checks stay every N, kept to set periods when asked; sent with
// nothing set, it is continuous again.
func TestMonitorPeriods(t *testing.T) {
	m := EventMonitor{Name: "build", Kind: EventKindPoll, Owner: "u", IntervalSeconds: 30, Check: "is the build red?"}
	if err := applyMonitorUpdate(&m, monitorUpdateBody{Periods: &monitorPeriods{Days: timing.Weekdays, HasWindow: true, WindowFrom: 540, WindowTo: 1020}}); err != nil {
		t.Fatal(err)
	}
	if m.OnlyDays != timing.Weekdays || !m.OnlyWindow || m.OnlyTo != 1020 {
		t.Fatalf("periods not applied: %+v", m)
	}
	if got := monitorCadence(m); got != "every 30s between 09:00 and 17:00, weekdays" {
		t.Errorf("cadence label %q", got)
	}
	if err := applyMonitorUpdate(&m, monitorUpdateBody{Periods: &monitorPeriods{HasWindow: true, WindowFrom: 600, WindowTo: 500}}); err == nil {
		t.Error("a backwards window was accepted")
	}
	if err := applyMonitorUpdate(&m, monitorUpdateBody{Periods: &monitorPeriods{}}); err != nil || m.OnlyDays != 0 || m.OnlyWindow {
		t.Fatalf("continuous did not clear the periods: %+v %v", m, err)
	}
}

// An annual date stored the old way reaches the edit dialog as once a year,
// so saving it keeps the date instead of turning it into a daily time.
func TestAnAnnualDateReachesTheDialogAsYearly(t *testing.T) {
	spec := standingTimingOut(StandingAgent{Name: "greeting", Cron: "DEC-25 09:00"})
	if spec == nil || spec.How != "yearly" || spec.Month != 12 || spec.Day != 25 || spec.Times[0] != 540 {
		t.Fatalf("dialog timing = %+v", spec)
	}
	if got := StandingScheduleLabel(StandingAgent{Name: "greeting", Cron: "DEC-25 09:00"}); got != "every year on Dec 25 at 09:00" {
		t.Errorf("label = %q", got)
	}
}

// A row that needs attention carries the marker and says why once: its own
// reason cells move into the warning line instead of repeating beside it.
func TestARowThatNeedsAttentionSaysWhyOnce(t *testing.T) {
	m := map[string]any{"_broken": true, "state": "⚠ needs relink: its agent is gone",
		"failing": "failed 3 time(s) in a row", "_fail_streak": float64(3),
		"guarded": "stopped by guardrail \"verify first\" 2 time(s) in a row", "_guard_streak": float64(2)}
	addSchedulerFilterFlags(m)
	if m["_warn"] != true {
		t.Fatal("a row needing attention is not marked")
	}
	why, _ := m["_warn_why"].(string)
	for _, want := range []string{"needs relink: its agent is gone", "failed 3 time(s) in a row", "verify first"} {
		if !strings.Contains(why, want) {
			t.Errorf("the reason %q leaves out %q", why, want)
		}
	}
	if strings.Contains(why, "⚠") {
		t.Errorf("the reason carries the old glyph: %q", why)
	}
	for _, k := range []string{"state", "failing", "guarded"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s is said twice, in its own cell and in the warning", k)
		}
	}
	quiet := map[string]any{"failing": "failed 1 time(s) in a row", "_fail_streak": float64(1)}
	addSchedulerFilterFlags(quiet)
	if quiet["_warn"] != nil || quiet["failing"] == nil {
		t.Error("a row that does not need attention was marked, or lost its own line")
	}
}
