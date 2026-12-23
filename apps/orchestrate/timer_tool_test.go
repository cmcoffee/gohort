package orchestrate

import (
	"context"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

func TestParseTimerAt(t *testing.T) {
	loc := time.FixedZone("PDT", -7*3600)
	now := time.Date(2026, 10, 10, 13, 6, 0, 0, loc)
	want := func(h, m, dayOffset int) time.Time {
		return time.Date(2026, 10, 10+dayOffset, h, m, 0, 0, loc)
	}
	cases := []struct {
		in   string
		want time.Time
	}{
		{"13:10", want(13, 10, 0)},
		{"1:10pm", want(13, 10, 0)},
		{"1:10 PM", want(13, 10, 0)},
		{"3 pm", want(15, 0, 0)},
		{"12:30am", want(0, 30, 1)}, // past today, so tomorrow
		{"9:00", want(9, 0, 1)},     // past today, so tomorrow
		{"12pm", want(12, 0, 1)},    // past today, so tomorrow
		{"in 20 minutes", now.Add(20 * time.Minute)},
		{"in 1h30m", now.Add(90 * time.Minute)},
		{"in 90s", now.Add(90 * time.Second)},
		{"in 2 hours 15 min", now.Add(135 * time.Minute)},
		{"2026-10-10T13:10:00-07:00", want(13, 10, 0)},
		{"2026-10-11 08:00", want(8, 0, 1)},
	}
	for _, c := range cases {
		got, err := parseTimerAt(c.in, now)
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		if !got.Equal(c.want) {
			t.Errorf("%q: got %s, want %s", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"", "soon", "25:00", "13", "in", "in a bit", "2026-10-10T13:00:00-07:00", "0pm", "13pm"} {
		if got, err := parseTimerAt(bad, now); err == nil {
			t.Errorf("%q was read as %s; it is not a usable time", bad, got)
		}
	}
}

// The whole tool is a time and a note: it creates a one-shot timer monitor in
// the owner's zone, armed, with nothing to fetch and nothing to compare.
func TestSetTimerCreatesAnArmedOneShotTimer(t *testing.T) {
	db := pinRootDB(t)
	PreInitScheduler()
	tool := scheduleTool(t, &ToolSession{Username: "dale", ChatSessionID: "sess-1"}, "agent-1")
	for _, p := range []string{"kind", "interval_seconds", "cron", "wake_brief", "mission", "note", "at"} {
		if _, ok := tool.Tool.Parameters[p]; ok {
			t.Errorf("schedule takes %q: a retired tool's own vocabulary leaked into the one surface", p)
		}
	}
	out, err := tool.Handler(context.Background(), map[string]any{"when": "at", "time": "in 4 minutes", "then": "tell the user it's 1:10pm"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "4 minutes from now") || !strings.Contains(out, "removes itself") {
		t.Errorf("the confirmation does not say when or that it is one-shot: %q", out)
	}
	ms := ListEventMonitors(db, "dale")
	if len(ms) != 1 {
		t.Fatalf("expected 1 monitor, got %d", len(ms))
	}
	m := ms[0]
	if m.Kind != EventKindTimer || !m.OneShot || m.FireAt.IsZero() || m.WakeBrief != "tell the user it's 1:10pm" {
		t.Errorf("timer record wrong: %+v", m)
	}
	if m.WakeAgent != "agent-1" || m.WakeSession != "sess-1" {
		t.Errorf("the timer wakes %q in %q, not the agent and session that set it", m.WakeAgent, m.WakeSession)
	}
	if m.SchedulerID == "" || !m.NextCheck.Equal(m.FireAt) {
		t.Errorf("timer not armed at its moment: scheduler %q next %s fire %s", m.SchedulerID, m.NextCheck, m.FireAt)
	}
	if d := time.Until(m.FireAt); d < 3*time.Minute || d > 5*time.Minute {
		t.Errorf("fires in %s, want about 4 minutes", d)
	}
	if _, err := tool.Handler(context.Background(), map[string]any{"when": "at", "time": "in 4 minutes", "then": "again"}); err == nil {
		t.Error("a second timer with the same generated name was accepted")
	}
	if _, err := tool.Handler(context.Background(), map[string]any{"when": "at", "time": "whenever", "then": "x"}); err == nil {
		t.Error("an unreadable time was accepted")
	}
	// The retired names still resolve for an allowlist written before the fold.
	for _, old := range scheduleFoldedToolNames() {
		if canonicalToolName(old) != "schedule" {
			t.Errorf("%s does not alias to schedule: an agent whose allowlist names it loses scheduling", old)
		}
	}
}

// scheduleTool finds the one scheduling tool in the operator set.
func scheduleTool(t *testing.T, sess *ToolSession, agentID string) AgentToolDef {
	t.Helper()
	for _, td := range operatorManagementTools(sess, agentID) {
		if td.Tool.Name == "schedule" {
			return td
		}
	}
	t.Fatal("schedule is gone")
	return AgentToolDef{}
}

// schedule refuses the monitor that was built for this: a numeric comparison
// against a datetime string, which cannot compare and would have been parked
// as failing before the time came.
func TestCreateEventMonitorRefusesAnUncomparableThreshold(t *testing.T) {
	pinRootDB(t)
	PreInitScheduler()
	tool := scheduleTool(t, &ToolSession{Username: "dale"}, "agent-1")
	_, err := tool.Handler(context.Background(), map[string]any{
		"when": "value_crosses", "name": "notify-110pm", "url": "https://example.com/time",
		"json_path": "datetime", "compare_op": ">=", "threshold": "2026-10-10 13:10:00", "stop_after": 1,
	})
	if err == nil {
		t.Fatal("a datetime threshold under >= was accepted; every check of it fails")
	}
	if !strings.Contains(err.Error(), "timer") {
		t.Errorf("the refusal does not point at set_timer: %v", err)
	}
	if ms := ListEventMonitors(RootDB, "dale"); len(ms) != 0 {
		t.Errorf("the refused monitor was saved anyway: %d", len(ms))
	}
}

// A time given in another zone is read in that zone and comes back in the
// owner's: 9am EST asked for late in the evening on the west coast is 6am
// Pacific the next morning, not noon. The confirmation names both clocks.
func TestATimeInAnotherZoneIsReadInIt(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Skip("no zone data")
	}
	now := time.Date(2026, 12, 22, 23, 21, 0, 0, la)
	sixAM := time.Date(2026, 12, 23, 6, 0, 0, 0, la)
	for _, in := range []string{"9am EST", "9:00 am ET", "9:00 America/New_York", "9am edt"} {
		got, err := parseTimerAt(in, now)
		if err != nil || !got.Equal(sixAM) || got.Location() != la {
			t.Errorf("%q: %s (%v), want %s in the owner's zone", in, got, err, sixAM)
		}
	}
	if got, _ := parseTimerAt("7am CST", now); !got.Equal(time.Date(2026, 12, 23, 5, 0, 0, 0, la)) {
		t.Errorf("7am CST: %s", got)
	}
	if got, _ := parseTimerAt("14:00 UTC", now); !got.Equal(time.Date(2026, 12, 23, 6, 0, 0, 0, la)) {
		t.Errorf("14:00 UTC: %s", got)
	}
	// One already past in its own zone is that zone's tomorrow: 11pm here is
	// 2am in New York, so 1am EST is tomorrow night's.
	if got, _ := parseTimerAt("1am EST", now); !got.Equal(time.Date(2026, 12, 23, 22, 0, 0, 0, la)) {
		t.Errorf("1am EST: %s", got)
	}
	for _, s := range []string{"3 pm", "in 20 minutes", "9am Nowhere/Land", "9am XYZ"} {
		if _, loc := timerZone(s); loc != nil {
			t.Errorf("%q read as naming zone %s", s, loc)
		}
	}
	if w := timerWhen(sixAM, "9am EST"); w != "Wed Dec 23 6:00 AM PST (9:00 AM EST)" {
		t.Errorf("the confirmation reads %q", w)
	}
	if w := timerWhen(sixAM, "6am PST"); w != "Wed Dec 23 6:00 AM PST" {
		t.Errorf("a time in the owner's own zone repeats it: %q", w)
	}
}

// A timer set in another zone says back both times, so a misread zone shows
// in the confirmation rather than when it goes off.
func TestATimerSetInAnotherZoneSaysItsTimeThere(t *testing.T) {
	if _, err := time.LoadLocation("Asia/Tokyo"); err != nil {
		t.Skip("no zone data")
	}
	pinRootDB(t)
	PreInitScheduler()
	tool := scheduleTool(t, &ToolSession{Username: "dale", ChatSessionID: "sess-1"}, "agent-1")
	out, err := tool.Handler(context.Background(), map[string]any{"when": "at", "time": "2pm Asia/Tokyo", "then": "call the office"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "(2:00 PM JST)") {
		t.Errorf("the confirmation does not say the time in the zone it was given in: %q", out)
	}
}

// edit moves a timer to a new time, re-armed there, and leaves what it does
// alone; given a text change too, it makes both. A scheduled run, a monitor
// that checks, and a name that is not there are each refused with what to do
// instead, and an edit with nothing in it still says what an edit takes.
func TestEditMovesATimer(t *testing.T) {
	db := pinRootDB(t)
	PreInitScheduler()
	tool := scheduleTool(t, &ToolSession{Username: "dale", ChatSessionID: "sess-1"}, "agent-1")
	if _, err := tool.Handler(context.Background(), map[string]any{"when": "at", "time": "in 4 hours", "name": "song", "then": "send the song"}); err != nil {
		t.Fatal(err)
	}
	out, err := tool.Handler(context.Background(), map[string]any{"action": "edit", "name": "song", "time": "in 2 hours"})
	if err != nil || !strings.Contains(out, "now goes off") || !strings.Contains(out, "unchanged") {
		t.Fatalf("moving the timer: %v %q", err, out)
	}
	m, _ := GetEventMonitor(db, "dale", "song")
	if d := time.Until(m.FireAt); d < 110*time.Minute || d > 130*time.Minute {
		t.Errorf("fires in %s, want about 2 hours", d)
	}
	if !m.NextCheck.Equal(m.FireAt) || m.WakeBrief != "send the song" {
		t.Errorf("not re-armed at its new time, or its text changed: next %s fire %s brief %q", m.NextCheck, m.FireAt, m.WakeBrief)
	}
	if out, err := tool.Handler(context.Background(), map[string]any{"action": "edit", "name": "song", "time": "in 3 hours", "append": "with a short note"}); err != nil || !strings.Contains(out, "now goes off") {
		t.Fatalf("moving it and changing its text: %v %q", err, out)
	}
	if m, _ := GetEventMonitor(db, "dale", "song"); !strings.HasSuffix(m.WakeBrief, "with a short note") || time.Until(m.FireAt) < 170*time.Minute {
		t.Errorf("both changes were not made: %+v", m)
	}
	if _, err := tool.Handler(context.Background(), map[string]any{"action": "edit", "name": "nothing-here", "time": "in 1 hour"}); err == nil || !strings.Contains(err.Error(), "no timer named") {
		t.Errorf("a name that is not there: %v", err)
	}
	SaveEventMonitor(db, EventMonitor{Name: "checker", Owner: "dale", Kind: EventKindPoll, Check: "is it up?", WakeAgent: "agent-1", IntervalSeconds: 3600})
	if _, err := tool.Handler(context.Background(), map[string]any{"action": "edit", "name": "checker", "time": "in 1 hour"}); err == nil || !strings.Contains(err.Error(), "not a timer") {
		t.Errorf("a monitor that checks: %v", err)
	}
	SaveStandingAgent(db, StandingAgent{Name: "daily", Owner: "dale", AgentID: "agent-1", Mission: "x", Cron: "daily 08:00"})
	if _, err := tool.Handler(context.Background(), map[string]any{"action": "edit", "name": "daily", "time": "9am"}); err == nil || !strings.Contains(err.Error(), "is a scheduled run") {
		t.Errorf("a scheduled run: %v", err)
	}
	if _, err := tool.Handler(context.Background(), map[string]any{"action": "edit", "name": "song"}); err == nil || !strings.Contains(err.Error(), "or time (when a timer goes off)") {
		t.Errorf("an empty edit: %v", err)
	}
	// A bad text change refuses the whole edit: the timer is not moved first.
	before, _ := GetEventMonitor(db, "dale", "song")
	if _, err := tool.Handler(context.Background(), map[string]any{"action": "edit", "name": "song", "time": "in 1 hour", "then": "x", "append": "y"}); err == nil {
		t.Error("an edit with two kinds of text change was accepted")
	}
	if after, _ := GetEventMonitor(db, "dale", "song"); !after.FireAt.Equal(before.FireAt) {
		t.Errorf("a refused edit still moved the timer: %s -> %s", before.FireAt, after.FireAt)
	}
	// Another agent's timer is that agent's to move, unless this one reaches it.
	SaveEventMonitor(db, EventMonitor{Name: "theirs", Owner: "dale", Kind: EventKindTimer, WakeAgent: "agent-9", FireAt: time.Now().Add(time.Hour)})
	if _, err := scheduleRetime("dale", "agent-1", false, "theirs", "in 2 hours"); err == nil || !strings.Contains(err.Error(), "wakes another agent") {
		t.Errorf("moved another agent's timer: %v", err)
	}
	// Its approval card says what moves.
	var asked []string
	ask := &ToolSession{Username: "dale", ApproveChange: func(kind, name, what string, _ ChangeOp) string {
		asked = append(asked, what)
		return "NOT DONE"
	}}
	scheduleChangeApproval(ask, "dale", "agent-1", "edit", "theirs", map[string]any{"time": "6am"})
	if len(asked) != 1 || asked[0] != "Go off at 6am instead." {
		t.Errorf("the approval card reads %q", asked)
	}
	if d := editDescription(map[string]any{"time": "6am"}); d != "Go off at 6am instead." {
		t.Errorf("the approval card reads %q", d)
	}
	if d := editDescription(map[string]any{"time": "6am", "append": "and a note"}); d != "Go off at 6am instead. Add to what it does: and a note" {
		t.Errorf("the approval card reads %q", d)
	}
}
