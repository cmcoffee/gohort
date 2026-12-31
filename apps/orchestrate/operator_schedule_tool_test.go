package orchestrate

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notes"
	"github.com/cmcoffee/gohort/core/timing"
	"github.com/cmcoffee/snugforge/kvlite"
)

// One field, the user's words: the agent never chooses between cron and an
// interval.
func TestParseEverySpec(t *testing.T) {
	cases := []struct {
		in       string
		cron     string
		interval int
	}{
		{"every 15 minutes", "", 900},
		{"every 2 hours", "", 7200},
		{"15 min", "", 900},
		{"90s", "", 90},
		{"hourly", "", 3600},
		{"every minute", "", 60},
		{"daily 08:00", "daily 08:00", 0},
		{"every day at 8am", "daily 08:00", 0},
		{"everyday 17:30", "daily 17:30", 0},
		{"weekdays 17:00", "weekdays 17:00", 0},
		{"every weekday at 5pm", "weekdays 17:00", 0},
		{"weekends 10:00", "weekends 10:00", 0},
		{"FRI 21:30", "FRI 21:30", 0},
		{"fri at 9:30 pm", "FRI 21:30", 0},
		{"MON,WED,FRI 09:00", "MON,WED,FRI 09:00", 0},
		{"08:00", "daily 08:00", 0},
		{"8am", "daily 08:00", 0},
		{"every morning at 8", "daily 08:00", 0},
		{"every evening at 6", "daily 18:00", 0},
		{"every night at 11:30", "daily 23:30", 0},
		{"noon", "daily 12:00", 0},
	}
	for _, c := range cases {
		cron, interval, err := parseEverySpec(c.in)
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		if cron != c.cron || interval != c.interval {
			t.Errorf("%q: got cron %q interval %d, want %q %d", c.in, cron, interval, c.cron, c.interval)
		}
	}
	for _, bad := range []string{"", "whenever", "*/5 * * * *", "daily", "every", "funday 10:00"} {
		if cron, interval, err := parseEverySpec(bad); err == nil {
			t.Errorf("%q was read as cron %q interval %d; it is not a schedule", bad, cron, interval)
		}
	}
}

// when="every" with nothing but the words becomes a standing agent run by
// the asking agent: no agent id, no cron/interval choice, no name.
func TestScheduleEveryMakesAStandingAgentRunByTheAsker(t *testing.T) {
	db := pinRootDB(t)
	PreInitScheduler()
	tool := scheduleTool(t, &ToolSession{Username: "dale"}, "agent-1")
	out, err := tool.Handler(context.Background(), map[string]any{
		"when": "every", "time": "every 15 minutes", "then": "fetch the price and tell me",
	})
	if err != nil {
		t.Fatal(err)
	}
	list := ListStandingAgents(db, "dale")
	if len(list) != 1 {
		t.Fatalf("expected 1 standing agent, got %d: %s", len(list), out)
	}
	sa := list[0]
	if sa.AgentID != "agent-1" || StandingScheduleLabel(sa) != "every 15 minutes" || sa.Mission != "fetch the price and tell me" {
		t.Errorf("standing agent wrong: %+v", sa)
	}
	if sa.Name == "" {
		t.Error("no name was made up")
	}
	out, err = tool.Handler(context.Background(), map[string]any{
		"when": "every", "time": "daily 08:00", "then": "summarize the overnight alerts", "name": "morning-alerts", "agent": "agent-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := GetStandingAgent(db, "dale", "morning-alerts")
	if !ok || StandingScheduleLabel(got) != "every day at 08:00" || got.AgentID != "agent-2" {
		t.Errorf("named clock schedule wrong: %+v (%s)", got, out)
	}
	// A clock schedule stops after a number of runs: stop_after rides its
	// timing, as the Scheduler's Until section does.
	if _, err := tool.Handler(context.Background(), map[string]any{
		"when": "every", "time": "hourly", "then": "x", "name": "twice", "stop_after": 2,
	}); err != nil {
		t.Fatal(err)
	}
	if sa, ok := GetStandingAgent(db, "dale", "twice"); !ok || sa.Timing.MaxRuns != 2 {
		t.Errorf("stop_after did not set a run count: %+v", sa)
	}
	// Days, set times and a last day, in the tool's own words.
	if _, err := tool.Handler(context.Background(), map[string]any{
		"when": "every", "time": "09:00,13:00", "days": "mon,wed,fri", "stop_on": "2026-12-31", "then": "x", "name": "sets",
	}); err != nil {
		t.Fatal(err)
	}
	if sa, ok := GetStandingAgent(db, "dale", "sets"); !ok || StandingScheduleLabel(sa) != "Mon, Wed, Fri at 09:00, 13:00, until Dec 31" {
		t.Errorf("set times on days with an end: %q", StandingScheduleLabel(sa))
	}
}

// Each monitor when reaches the kind it stands for, with the agent's words
// as the brief, and the old kind names still work as aliases.
func TestScheduleMonitorWhens(t *testing.T) {
	db := pinRootDB(t)
	PreInitScheduler()
	tool := scheduleTool(t, &ToolSession{Username: "dale"}, "agent-1")
	calls := []struct {
		args map[string]any
		kind string
	}{
		{map[string]any{"when": "value_crosses", "name": "nvda", "url": "https://example.com/q", "json_path": "price", "compare_op": "<", "threshold": "150", "then": "tell me NVDA dropped", "check_every": "5 minutes"}, EventKindHTTP},
		{map[string]any{"when": "output_changes", "name": "roster", "tool_name": "read_chat", "tool_args": map[string]any{"chat_id": "c1"}, "then": "say who joined", "stop_after": 2}, EventKindWatch},
		{map[string]any{"when": "posted", "name": "hook", "then": "relay it"}, EventKindWebhook},
		{map[string]any{"when": "agent_says", "name": "fuzzy", "check": "is the site down? answer YES or NONE", "then": "tell me the site is down", "check_every": "15 minutes"}, EventKindPoll},
		{map[string]any{"when": "webhook", "name": "hook-alias", "then": "relay it"}, EventKindWebhook},
	}
	for _, c := range calls {
		if _, err := tool.Handler(context.Background(), c.args); err != nil {
			t.Errorf("%v: %v", c.args["when"], err)
			continue
		}
		m, ok := GetEventMonitor(db, "dale", c.args["name"].(string))
		if !ok || m.Kind != c.kind || m.WakeBrief != c.args["then"].(string) {
			t.Errorf("%v: got %+v", c.args["when"], m)
		}
		switch c.kind {
		case EventKindHTTP:
			if m.IntervalSeconds != 300 {
				t.Errorf("check_every \"5 minutes\" became %d", m.IntervalSeconds)
			}
		case EventKindWatch:
			if m.MaxFires != 2 {
				t.Errorf("stop_after 2 became %d", m.MaxFires)
			}
		case EventKindPoll:
			if m.CheckAgent != "agent-1" {
				t.Errorf("the checker defaulted to %q, not the asking agent", m.CheckAgent)
			}
		}
	}
	// Missing pieces are named in the ask's own vocabulary.
	for _, c := range []map[string]any{
		{"when": "value_crosses", "then": "x"},
		{"when": "output_changes", "then": "x"},
		{"when": "agent_says", "then": "x"},
		{"when": "at", "then": "x"},
		{"then": "x", "time": "1pm"},
	} {
		if _, err := tool.Handler(context.Background(), c); err == nil {
			t.Errorf("%v was accepted with its essential field missing", c)
		}
	}
}

// pause / resume / run_now / delete take a name and find it wherever it is:
// a clock schedule or a monitor.
func TestScheduleControlFindsEitherKindByName(t *testing.T) {
	db := pinRootDB(t)
	PreInitScheduler()
	tool := scheduleTool(t, &ToolSession{Username: "dale"}, "agent-1")
	call := func(args map[string]any) (string, error) { return tool.Handler(context.Background(), args) }
	if _, err := call(map[string]any{"when": "every", "time": "hourly", "then": "x", "name": "clock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(map[string]any{"when": "posted", "then": "x", "name": "hook"}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(map[string]any{"when": "at", "time": "in 2 hours", "then": "x", "name": "later"}); err != nil {
		t.Fatal(err)
	}

	out, err := call(map[string]any{"action": "list"})
	if err != nil || !strings.Contains(out, "clock") || !strings.Contains(out, "hook") || !strings.Contains(out, "later") {
		t.Errorf("list does not show all three: %q %v", out, err)
	}

	if _, err := call(map[string]any{"action": "pause", "name": "hook"}); err != nil {
		t.Fatal(err)
	}
	if m, _ := GetEventMonitor(db, "dale", "hook"); !m.Paused || m.StopReason != MonitorStopOwner {
		t.Errorf("monitor not paused by the owner: %+v", m)
	}
	if _, err := call(map[string]any{"action": "resume", "name": "hook"}); err != nil {
		t.Fatal(err)
	}
	if m, _ := GetEventMonitor(db, "dale", "hook"); m.Paused {
		t.Error("monitor still paused after resume")
	}
	if _, err := call(map[string]any{"action": "pause", "name": "clock"}); err != nil {
		t.Fatal(err)
	}
	if sa, _ := GetStandingAgent(db, "dale", "clock"); !sa.Paused {
		t.Error("standing agent not paused")
	}
	if _, err := call(map[string]any{"action": "delete", "name": "later"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := GetEventMonitor(db, "dale", "later"); ok {
		t.Error("timer not deleted")
	}
	if _, err := call(map[string]any{"action": "delete", "name": "nothing-here"}); err == nil || !strings.Contains(err.Error(), "list") {
		t.Errorf("a missing name was not refused with a pointer to list: %v", err)
	}
	if _, err := call(map[string]any{"action": "pause"}); err == nil {
		t.Error("pause with no name was accepted")
	}
	// A monitor woken by ANOTHER agent is not this agent's to control.
	SaveEventMonitor(db, EventMonitor{Name: "theirs", Owner: "dale", Kind: EventKindWebhook, WakeAgent: "agent-9"})
	if _, err := call(map[string]any{"action": "delete", "name": "theirs"}); err == nil {
		t.Error("another agent's monitor was deleted")
	}
}

// The model sees one scheduling tool and none of the eight it replaced.
func TestOperatorSetShowsOneSchedulingTool(t *testing.T) {
	seen := map[string]bool{}
	for _, td := range operatorManagementTools(&ToolSession{Username: "dale"}, "agent-1") {
		seen[td.Tool.Name] = true
	}
	if !seen["schedule"] {
		t.Fatal("schedule is not in the operator set")
	}
	for _, old := range scheduleFoldedToolNames() {
		if seen[old] {
			t.Errorf("%s is still shown beside schedule: the pick it removed is back", old)
		}
	}
	for _, keep := range []string{"delegate", "list_runs", "inspect_run", "await_result", "message_contact"} {
		if !seen[keep] {
			t.Errorf("%s went missing in the fold", keep)
		}
	}
}

// A one-off names the agent it wakes the way an every names who runs it:
// agent="QA Radar", when="at". Without this the one-off woke its author, and
// a Builder asked for one run of the agent it had just built set a timer on
// itself instead.
func TestAOneOffNamesTheAgentItWakes(t *testing.T) {
	db := pinRootDB(t)
	PreInitScheduler()
	udb := UserDB(db, "dale")
	radar, err := saveAgent(udb, AgentRecord{Name: "QA Radar", Owner: "dale", OrchestratorPrompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	tool := scheduleTool(t, &ToolSession{Username: "dale", DB: udb}, "agent-1")
	if _, err := tool.Handler(context.Background(), map[string]any{
		"when": "at", "name": "radar-once", "time": "in 4 minutes", "then": "write and post the digest", "agent": "QA Radar",
	}); err != nil {
		t.Fatal(err)
	}
	m, ok := GetEventMonitor(db, "dale", "radar-once")
	if !ok || m.Kind != EventKindTimer {
		t.Fatalf("the one-off was not set as a timer: %+v", m)
	}
	if m.WakeAgent != radar.ID {
		t.Fatalf("the one-off should wake QA Radar (%s), wakes %q", radar.ID, m.WakeAgent)
	}
}

// Once a year, the way people say it, becomes a yearly timing; the forms that
// were already understood still read as before.
func TestTheScheduleToolReadsAYearlyDate(t *testing.T) {
	for in, want := range map[string]string{
		"DEC-25 09:00":                 "DEC-25 09:00",
		"every year on Dec 25 at 9am":  "DEC-25 09:00",
		"yearly on December 25th 9:00": "DEC-25 09:00",
		"annually on sept 1 at 8:30pm": "SEP-1 20:30",
		"Mar 3 at 7am":                 "MAR-3 07:00",
	} {
		cron, interval, err := parseEverySpec(in)
		if err != nil || interval != 0 || !strings.EqualFold(cron, want) {
			t.Errorf("%q: %q %d %v, want %q", in, cron, interval, err, want)
			continue
		}
		spec, ok, err := everyTiming("u", map[string]any{}, cron, 0, nil)
		if !ok || err != nil || spec.How != "yearly" {
			t.Errorf("%q: timing %+v %v %v, want yearly", in, spec, ok, err)
		}
	}
	if _, _, err := parseEverySpec("every year on Feb 30 at 9am"); err == nil {
		t.Error("a date no year has was accepted")
	}
	for in, want := range map[string][2]any{
		"every 15 minutes": {"", 900},
		"weekdays 17:00":   {"weekdays 17:00", 0},
		"FRI 21:30":        {"FRI 21:30", 0},
		"daily 08:00":      {"daily 08:00", 0},
	} {
		cron, interval, err := parseEverySpec(in)
		if err != nil || cron != want[0] || interval != want[1] {
			t.Errorf("%q now reads as %q %d %v", in, cron, interval, err)
		}
	}
}

// An agent asked to change "its" scheduled task: a scheduled run in a link
// group that runs as it, set up for it. It listed its schedules and was told
// "Nothing is scheduled" four times while introspect named the run, could not
// read what the run does, and could only change it by re-issuing create,
// which needs a time the link group's member does not have of its own. It
// gave up. Now list shows the runs that run as the agent, with what each
// does, and edit changes only that.

func TestAnAgentSeesAndEditsTheScheduledRunsThatRunAsIt(t *testing.T) {
	linkTestSetup(t)
	SaveStandingAgent(RootDB, StandingAgent{Name: "follow-up engagement", Owner: "u", AgentID: "a1",
		Mission: "Reply to new mentions and comments.", LinkGroup: "g1", Cron: "daily 09:00"})
	SaveStandingAgent(RootDB, StandingAgent{Name: "someone else's run", Owner: "u", AgentID: "b2",
		Mission: "Not a1's to change."})
	SaveEventMonitor(RootDB, EventMonitor{Name: "price-watch", Owner: "u", WakeAgent: "a1",
		Kind: EventKindHTTP, WakeBrief: "tell the user the price"})

	// A plain agent: no fleet tools, its own recurring path only.
	tool := scheduleToolDef(nil, "u", "a1", nil, &recordingRecurring{})
	call := func(args map[string]any) (string, error) { return tool.Handler(context.Background(), args) }

	out, err := call(map[string]any{"action": "list"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"follow-up engagement", "link group", "Reply to new mentions and comments."} {
		if !strings.Contains(out, want) {
			t.Errorf("list does not show %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "someone else's run") {
		t.Errorf("list shows a run that runs as another agent:\n%s", out)
	}

	if _, err := call(map[string]any{"action": "edit", "name": "follow-up engagement"}); err == nil {
		t.Error("an edit with no then was accepted")
	}
	mission := "Reply to new mentions and comments. List every reply with its full Moltbook link."
	if _, err := call(map[string]any{"action": "edit", "name": "follow-up engagement", "then": mission}); err != nil {
		t.Fatal(err)
	}
	sa, _ := GetStandingAgent(RootDB, "u", "follow-up engagement")
	if sa.Mission != mission {
		t.Errorf("the mission is %q", sa.Mission)
	}
	if sa.LinkGroup != "g1" || sa.Cron != "daily 09:00" {
		t.Errorf("the edit moved its timing: link group %q, cron %q", sa.LinkGroup, sa.Cron)
	}

	if _, err := call(map[string]any{"action": "edit", "name": "someone else's run", "then": "x"}); err == nil {
		t.Error("an agent changed a run that runs as another agent")
	}
	if cur, _ := GetStandingAgent(RootDB, "u", "someone else's run"); cur.Mission != "Not a1's to change." {
		t.Error("the other agent's run was changed")
	}

	if _, err := call(map[string]any{"action": "edit", "name": "price-watch", "then": "tell the user the price and the day's change"}); err != nil {
		t.Fatal(err)
	}
	if m, _ := GetEventMonitor(RootDB, "u", "price-watch"); m.WakeBrief != "tell the user the price and the day's change" {
		t.Errorf("the monitor's brief is %q", m.WakeBrief)
	}
}

// A long mission is shortened in the list, so an agent asked to add one rule
// to it either retyped it from the part it could see, losing the rest, or
// stopped to ask the person to paste it. get reads it in full, and edit
// changes part of it (append, find/replace) without the rest being resent.
func TestAnAgentReadsALongMissionAndChangesPartOfIt(t *testing.T) {
	linkTestSetup(t)
	long := "Run a Moltbook engagement cycle.\n\n" + strings.Repeat("Step: browse the feed and engage thoughtfully. ", 30) + "\n\nFINAL STEP: report what you posted."
	SaveStandingAgent(RootDB, StandingAgent{Name: "Random Moltbook engagement", Owner: "u", AgentID: "a1", Mission: long, LinkGroup: "g1"})
	SaveStandingAgent(RootDB, StandingAgent{Name: "theirs", Owner: "u", AgentID: "b2", Mission: "not yours"})
	tool := scheduleToolDef(nil, "u", "a1", nil, &recordingRecurring{})
	call := func(args map[string]any) (string, error) { return tool.Handler(context.Background(), args) }

	list, _ := call(map[string]any{"action": "list"})
	if strings.Contains(list, "FINAL STEP") || !strings.Contains(list, `schedule(action="get", name="Random Moltbook engagement")`) {
		t.Errorf("the list should shorten the mission and say how to read it all:\n%s", list)
	}
	full, err := call(map[string]any{"action": "get", "name": "Random Moltbook engagement"})
	if err != nil || !strings.Contains(full, "FINAL STEP: report what you posted.") || !strings.Contains(full, "link group") {
		t.Fatalf("get: %v\n%s", err, full)
	}
	if _, err := call(map[string]any{"action": "get", "name": "theirs"}); err == nil {
		t.Error("get read a run that runs as another agent")
	}

	rule := `Style: avoid the "X is just Y wearing a Z hat" construction; say what the thing is plainly.`
	if _, err := call(map[string]any{"action": "edit", "name": "Random Moltbook engagement", "append": rule}); err != nil {
		t.Fatal(err)
	}
	sa, _ := GetStandingAgent(RootDB, "u", "Random Moltbook engagement")
	if !strings.HasPrefix(sa.Mission, long) || !strings.HasSuffix(sa.Mission, rule) {
		t.Errorf("append did not keep the mission and add the rule:\n%s", sa.Mission)
	}

	if _, err := call(map[string]any{"action": "edit", "name": "Random Moltbook engagement", "find": "FINAL STEP: report what you posted.", "replace": "FINAL STEP: report what you posted, with links."}); err != nil {
		t.Fatal(err)
	}
	sa, _ = GetStandingAgent(RootDB, "u", "Random Moltbook engagement")
	if !strings.Contains(sa.Mission, "with links.") || !strings.Contains(sa.Mission, rule) || sa.LinkGroup != "g1" {
		t.Errorf("find/replace changed more or less than the passage:\n%s", sa.Mission)
	}
	for name, args := range map[string]map[string]any{
		"a passage that is not there":   {"find": "no such step", "replace": "x"},
		"a passage that is there twice": {"find": "Step: browse the feed", "replace": "x"},
		"two kinds of change at once":   {"append": "x", "then": "y"},
		"no change at all":              {},
	} {
		args["action"], args["name"] = "edit", "Random Moltbook engagement"
		if _, err := call(args); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if sa2, _ := GetStandingAgent(RootDB, "u", "Random Moltbook engagement"); sa2.Mission != sa.Mission {
		t.Error("a refused edit changed the mission")
	}
}

// Once a month, the way people say it, reads as a monthly timing. An agent
// asked for "near the end of the month" tried "monthly last day 9:00",
// "27th 09:00" and "monthly 28th 09:00", was refused each time, and told the
// user the scheduler could not do it at all.
func TestTheScheduleToolReadsAMonthlyDay(t *testing.T) {
	for in, want := range map[string]string{
		"monthly 28th 09:00":                       "MONTHLY-28 09:00",
		"27th 09:00":                               "MONTHLY-27 09:00",
		"monthly last day 9:00":                    "MONTHLY-LAST 09:00",
		"monthly on the 28th at 9am":               "MONTHLY-28 09:00",
		"every month on the 1st at 8:30pm":         "MONTHLY-1 20:30",
		"each month on the last day at 9am":        "MONTHLY-LAST 09:00",
		"the last day of the month at 9am":         "MONTHLY-LAST 09:00",
		"28th of every month at 9am":               "MONTHLY-28 09:00",
		"the 2nd to last day of each month at 9am": "MONTHLY-LAST2 09:00",
		"monthly on the 3rd-to-last day at 18:00":  "MONTHLY-LAST3 18:00",
		"monthly 15 09:00":                         "MONTHLY-15 09:00",
		"MONTHLY-LAST 09:00":                       "MONTHLY-LAST 09:00",
	} {
		cron, interval, err := parseEverySpec(in)
		if err != nil || interval != 0 || cron != want {
			t.Errorf("%q: %q %d %v, want %q", in, cron, interval, err, want)
			continue
		}
		spec, ok, err := everyTiming("u", map[string]any{}, cron, 0, nil)
		if !ok || err != nil || spec.How != timing.HowMonthly {
			t.Errorf("%q: timing %+v %v %v, want monthly", in, spec, ok, err)
		}
	}
	for _, bad := range []string{"monthly 32nd 09:00", "monthly on the 0th at 9am", "monthly on the 9th to last day at 9am"} {
		if cron, _, err := parseEverySpec(bad); err == nil {
			t.Errorf("%q was accepted as %q", bad, cron)
		}
	}
	// A number alone is not a day of the month, and the forms already read
	// still read as before.
	for in, want := range map[string]string{
		"daily 08:00":                 "daily 08:00",
		"FRI 21:30":                   "FRI 21:30",
		"every year on Dec 25 at 9am": "DEC-25 09:00",
	} {
		if cron, _, err := parseEverySpec(in); err != nil || cron != want {
			t.Errorf("%q now reads as %q %v", in, cron, err)
		}
	}
	if cron, _, err := parseEverySpec("28 09:00"); err == nil && cron != "" && cron[:7] == "MONTHLY" {
		t.Errorf("a bare number read as monthly: %q", cron)
	}
}

// Through the whole tool: a fleet schedule fires on its day and says so, and
// an agent's own recurring task carries the monthly timing (the pattern
// fields are only its time of day).
func TestAMonthlyScheduleIsMade(t *testing.T) {
	db := pinRootDB(t)
	PreInitScheduler()
	tool := scheduleTool(t, &ToolSession{Username: "dale"}, "agent-1")
	if _, err := tool.Handler(context.Background(), map[string]any{
		"when": "every", "time": "monthly on the last day at 9am", "then": "post next month's big PC releases", "name": "release-roundup",
	}); err != nil {
		t.Fatal(err)
	}
	sa, ok := GetStandingAgent(db, "dale", "release-roundup")
	if !ok || StandingScheduleLabel(sa) != "every month on the last day at 09:00" {
		t.Fatalf("monthly schedule wrong: %+v (%q)", sa, StandingScheduleLabel(sa))
	}
	from := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	eff, _ := sa.EffectiveTiming()
	if next, err := eff.Next(from, nil); err != nil || !next.Equal(time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("next run %v %v, want Nov 30 09:00", next, err)
	}
	// Its stored cron reads the same way where only the cron is looked at.
	if sa.Cron != "" {
		if next, err := NextCronOccurrence(sa.Cron, from); err != nil || !next.Equal(time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)) {
			t.Errorf("cron %q next %v %v", sa.Cron, next, err)
		}
	}

	rec := &recordingRecurring{}
	own := scheduleToolDef(nil, "dale", "a1", nil, rec)
	if _, err := own.Handler(context.Background(), map[string]any{
		"when": "every", "time": "monthly 28th 09:00", "then": "post the roundup", "name": "roundup",
	}); err != nil {
		t.Fatal(err)
	}
	if len(rec.scheduled) != 1 {
		t.Fatalf("the recurring path was not used: %v", rec.scheduled)
	}
	got := rec.scheduled[0]
	spec, ok, err := timingArg(got)
	if !ok || err != nil || spec.How != timing.HowMonthly || spec.Day != 28 || spec.Times[0] != 540 {
		t.Errorf("the recurring task lost its monthly timing: %v (%+v %v)", got, spec, err)
	}
	if got["pattern"] != RecurringDaily || got["daily_at"] != "09:00" {
		t.Errorf("pattern fields: %v", got)
	}
}

// scheduleToolBytes is what the schedule tool costs in the prompt: its
// description and parameters as sent, in its fullest form (fleet operations
// and recurring tasks both).
func scheduleToolBytes() int {
	ops := map[string]ToolHandlerFunc{"create_standing_agent": func(context.Context, map[string]any) (string, error) { return "", nil }}
	td := scheduleToolDef(nil, "u", "a1", ops, &recordingRecurring{})
	p, _ := json.Marshal(td.Tool.Parameters)
	return len(td.Tool.Description) + len(p)
}

// The schedule tool rides on every turn of every agent that has it, and was
// the second largest tool in the catalog at about 10.5 KB; this holds it to its
// budget, so a new rule is written short or an old one tightened to make room.
//
// 9100 -> 9320 (0.9.1331): what a task's notes are for, their limit, and the
// ledger and remember beside them, on "then", about 210 bytes, so whoever
// writes a task's instructions does not ask its runs to keep logs, rules or
// id lists in notes. A run once kept all four, and most of its notes writes
// were refused for length.
func TestTheScheduleToolStaysWithinItsBudget(t *testing.T) {
	const budget = 9320
	if n := scheduleToolBytes(); n > budget {
		t.Errorf("the schedule tool is %d bytes, over its %d budget", n, budget)
	} else {
		t.Logf("schedule tool: %d bytes", n)
	}
}

// fleetOps stands in for a Fleet agent's fleet tools and records what is
// handed to create_standing_agent.
func fleetOps(standing *[]map[string]any) map[string]ToolHandlerFunc {
	return map[string]ToolHandlerFunc{
		"create_standing_agent": func(_ context.Context, args map[string]any) (string, error) {
			*standing = append(*standing, args)
			return "created", nil
		},
		"list_standing_agents": func(context.Context, map[string]any) (string, error) { return "", nil },
	}
}

// A Fleet agent's when="every" makes a scheduled agent as before, but a long
// task (back_to_back, work_hours) is a recurring task of its own, the kind
// that carries a plan from run to run. It runs as the agent, never another.
func TestAFleetAgentsLongTaskIsATaskOfItsOwn(t *testing.T) {
	var standing []map[string]any
	rec := &recordingRecurring{}
	tool := scheduleToolDef(nil, "u", "a1", fleetOps(&standing), fleetLongTasks{rec})
	for _, p := range []string{"back_to_back", "work_hours"} {
		if _, ok := tool.Tool.Parameters[p]; !ok {
			t.Errorf("a Fleet agent is not offered %q", p)
		}
	}
	if _, ok := tool.Tool.Parameters["min_gap_minutes"]; ok {
		t.Error("a Fleet agent's tool gained the recurring task's random-gap fields")
	}
	if !strings.Contains(tool.Tool.Description, "Hours of work toward a goal") || strings.Contains(tool.Tool.Description, "as a recurring task of your own") {
		t.Errorf("the description does not say how a Fleet agent's every runs:\n%s", tool.Tool.Description)
	}
	call := func(args map[string]any) (string, error) { return tool.Handler(context.Background(), args) }

	if _, err := call(map[string]any{"action": "create", "when": "every", "time": "every 15 minutes", "then": "check the build", "name": "build watch"}); err != nil {
		t.Fatal(err)
	}
	if len(standing) != 1 || len(rec.scheduled) != 0 {
		t.Fatalf("a plain every did not make a scheduled agent: %d standing, %d recurring", len(standing), len(rec.scheduled))
	}

	if _, err := call(map[string]any{"action": "create", "when": "every", "time": "every 1 minute", "then": "fix the failing tests", "name": "green build",
		"until": "every test passes", "back_to_back": true, "work_hours": 3}); err != nil {
		t.Fatal(err)
	}
	if len(rec.scheduled) != 1 || len(standing) != 1 {
		t.Fatalf("a long task did not become a task of its own: %d standing, %d recurring", len(standing), len(rec.scheduled))
	}
	got := rec.scheduled[0]
	if got["back_to_back"] != true || got["work_hours"] != 3 || got["until"] != "every test passes" {
		t.Errorf("the long task's settings did not reach it: %v", got)
	}

	if _, err := call(map[string]any{"action": "create", "when": "every", "time": "every 1 minute", "then": "fix it", "name": "other",
		"agent": "Helper", "work_hours": 2}); err == nil || !strings.Contains(err.Error(), "runs as you") {
		t.Errorf("a long task handed to another agent was not refused: %v", err)
	}
	if len(standing) != 1 || len(rec.scheduled) != 1 {
		t.Errorf("a refused long task was made anyway: %d standing, %d recurring", len(standing), len(rec.scheduled))
	}

	// A weekday pattern a task of its own cannot keep is said so, not handed
	// to a scheduled agent that would drop the long-task options.
	if _, err := call(map[string]any{"action": "create", "when": "every", "time": "weekdays 17:00", "then": "fix it", "name": "weekdays", "work_hours": 2}); err == nil || len(standing) != 1 {
		t.Errorf("a weekday long task went to a scheduled agent: %v, %d standing", err, len(standing))
	}

	// Naming another agent on delete is the fleet's own business, as before:
	// it does not reach into recurring tasks.
	_, _ = call(map[string]any{"action": "delete", "name": "nightly", "agent": "Helper"})
	if len(rec.cancelled) != 0 {
		t.Errorf("a delete naming another agent went to recurring tasks: %v", rec.cancelled)
	}
}

// Where a Fleet agent's recurring tasks are not to hand (a dispatched or
// woken run), the long-task options are not offered, and one asked for anyway
// is refused rather than dropped onto a scheduled agent.
func TestALongTaskIsNotOfferedWhereItCannotBeKept(t *testing.T) {
	var standing []map[string]any
	tool := scheduleToolDef(nil, "u", "a1", fleetOps(&standing), nil)
	for _, p := range []string{"back_to_back", "work_hours"} {
		if _, ok := tool.Tool.Parameters[p]; ok {
			t.Errorf("%q is offered with no recurring tasks to keep it", p)
		}
	}
	if strings.Contains(tool.Tool.Description, "Hours of work toward a goal") {
		t.Error("the description offers a long task it cannot make")
	}
	_, err := tool.Handler(context.Background(), map[string]any{"action": "create", "when": "every", "time": "every 1 minute", "then": "fix it", "name": "x", "back_to_back": true})
	if err == nil || len(standing) != 0 {
		t.Errorf("a long task asked for anyway was not refused: %v, %d standing", err, len(standing))
	}

	// An author with a fleet (the Builder) keeps its recurring tasks whole,
	// and is offered the long-task options too.
	builder := scheduleToolDef(nil, "u", "a1", fleetOps(&standing), &recordingRecurring{})
	for _, p := range []string{"back_to_back", "work_hours", "min_gap_minutes"} {
		if _, ok := builder.Tool.Parameters[p]; !ok {
			t.Errorf("the Builder is not offered %q", p)
		}
	}
}

// A fleet agent's schedule list carries every other agent's own recurring
// tasks, each with its own last run. Without them the Operator saw a clock
// schedule reading "never run" while the ledger held five runs of an agent's
// task by the same name, and nothing on the list said there were two.
func TestTheFleetListCarriesEachAgentsOwnTasks(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	PreInitScheduler()
	t.Cleanup(func() { RootDB = saved })

	prevBase := orchestrateBaseDB
	orchestrateBaseDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { orchestrateBaseDB = prevBase })

	// Its own owner, and its tasks taken out after: the scheduler outlives
	// the test's database, and another test's owner would see them.
	const owner = "fleet-list-owner"
	op, err := saveAgent(agentStore(owner), AgentRecord{Name: "Operator", Owner: owner, OrchestratorPrompt: "p", Fleet: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []orchUpdatePayload{
		{Username: owner, AgentID: "poster", SessionID: "s1", Name: "follow-up", Prompt: "reply to callouts"},
		{Username: owner, AgentID: op.ID, SessionID: "s2", Name: "own-task", Prompt: "mine"},
	} {
		id, err := ScheduleTask(OrchestrateScheduledUpdateKind, p, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { UnscheduleTask(id) })
	}
	SaveStandingAgent(RootDB, StandingAgent{Owner: owner, Name: "follow-up", AgentID: "poster"})
	// Its run, and an unrelated agent's task of the same name that ran later.
	RecordRun(RootDB, RunRecord{Owner: owner, Agent: "poster", Task: "follow-up", Status: RunAttention,
		Started: time.Now().Add(-2 * time.Hour)}.AboutAgent("poster"))
	RecordRun(RootDB, RunRecord{Owner: owner, Agent: "other", Task: "follow-up", Status: RunOK,
		Started: time.Now().Add(-time.Hour)}.AboutAgent("other"))

	out := agentsRecurringListing(owner, op.ID)
	if !strings.Contains(out, "- follow-up (active): run by \"poster\"") {
		t.Fatalf("the other agent's task is not listed:\n%s", out)
	}
	if !strings.Contains(out, "last=attention") {
		t.Errorf("the task's last run is not its own (want attention, not the other agent's ok):\n%s", out)
	}
	if !strings.Contains(out, "has the same name \"follow-up\"") {
		t.Errorf("a same-named clock schedule is not pointed out:\n%s", out)
	}
	if strings.Contains(out, "own-task") {
		t.Errorf("the caller's own task is listed again here, beside its own heading:\n%s", out)
	}

	// An overseer's list carries the section. The conductor tools alone do
	// not: each task is what another agent was told to do and how its runs
	// went, and that is its to read (runSight in operator_run_tools.go).
	fleet := map[string]ToolHandlerFunc{"list_standing_agents": func(context.Context, map[string]any) (string, error) {
		return "No standing agents are set up yet.", nil
	}}
	got, err := scheduleList(t.Context(), owner, op.ID, fleet, nil, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "EACH AGENT'S OWN RECURRING TASKS") || strings.Contains(got, "reply to callouts") {
		t.Errorf("a conductor that is not an overseer reads other agents' tasks:\n%s", got)
	}
	op.RunOverseer = true
	if _, err := saveAgent(agentStore(owner), op); err != nil {
		t.Fatal(err)
	}
	got, err = scheduleList(t.Context(), owner, op.ID, fleet, nil, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "EACH AGENT'S OWN RECURRING TASKS") || !strings.Contains(got, "follow-up (active)") {
		t.Errorf("the overseer's schedule list leaves out the agents' own tasks:\n%s", got)
	}
	got, _ = scheduleList(t.Context(), owner, op.ID, map[string]ToolHandlerFunc{}, nil, map[string]any{})
	if strings.Contains(got, "EACH AGENT'S OWN RECURRING TASKS") {
		t.Errorf("a list without the fleet tools shows every agent's tasks:\n%s", got)
	}
}

// A poll monitor's question is half of what it does. get used to show only
// what it hands over and edit only changed that, so an agent that copied a
// passage of the question into find/replace was refused, and deleted and
// recreated the monitor to change it.
func TestAnAgentReadsAndChangesAMonitorsQuestion(t *testing.T) {
	linkTestSetup(t)
	SaveEventMonitor(RootDB, EventMonitor{Name: "release-watch", Owner: "u", WakeAgent: "a1", Kind: EventKindPoll,
		CheckAgent: "a1", IntervalSeconds: 21600, WakeBrief: "Tell the user it dropped.",
		Check:       "Is the small model out? BASELINE: only the large one exists. Answer YES or NONE.",
		LastMatched: true, StuckMatches: 4})
	SaveEventMonitor(RootDB, EventMonitor{Name: "page-watch", Owner: "u", WakeAgent: "a1", Kind: EventKindWatch,
		ToolName: "fetch_url", IntervalSeconds: 600, WakeBrief: "Say what changed."})
	SaveStandingAgent(RootDB, StandingAgent{Name: "digest", Owner: "u", AgentID: "a1", Mission: "Post the digest."})
	tool := scheduleToolDef(nil, "u", "a1", nil, &recordingRecurring{})
	call := func(args map[string]any) (string, error) { return tool.Handler(context.Background(), args) }

	got, err := call(map[string]any{"action": "get", "name": "release-watch"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Tell the user it dropped.", "BASELINE: only the large one exists.", `part="check"`, `"YES"`, "every 21600s"} {
		if !strings.Contains(got, want) {
			t.Errorf("get does not show %q:\n%s", want, got)
		}
	}

	// The passage is in the question, not in what it hands over.
	if _, err := call(map[string]any{"action": "edit", "name": "release-watch", "find": "only the large one exists.", "replace": "x"}); err == nil {
		t.Error("a find from the question matched what it hands over")
	}
	out, err := call(map[string]any{"action": "edit", "name": "release-watch", "part": "check",
		"find": "only the large one exists.", "replace": "the large one and its FP8 copy exist."})
	if err != nil {
		t.Fatal(err)
	}
	m, _ := GetEventMonitor(RootDB, "u", "release-watch")
	if !strings.Contains(m.Check, "the large one and its FP8 copy exist.") || m.WakeBrief != "Tell the user it dropped." {
		t.Errorf("the edit changed the wrong text: check %q, brief %q", m.Check, m.WakeBrief)
	}
	if m.LastMatched || m.StuckMatches != 0 {
		t.Errorf("a changed question is still held by the old one's match: matched %v, stuck %d", m.LastMatched, m.StuckMatches)
	}
	if !strings.Contains(out, "next answer that matches fires") {
		t.Errorf("the result does not say the monitor was re-armed:\n%s", out)
	}

	// The whole question comes in as check, as on create.
	if _, err := call(map[string]any{"action": "edit", "name": "release-watch", "check": "Is it out yet? YES or NONE."}); err != nil {
		t.Fatal(err)
	}
	if m, _ = GetEventMonitor(RootDB, "u", "release-watch"); m.Check != "Is it out yet? YES or NONE." || m.WakeBrief != "Tell the user it dropped." {
		t.Errorf("check on edit: check %q, brief %q", m.Check, m.WakeBrief)
	}

	for name, args := range map[string]map[string]any{
		"then with part=check":          {"part": "check", "then": "x", "check": "y"},
		"an unknown part":               {"part": "brief", "then": "x"},
		"check and then together":       {"part": "then", "check": "x", "then": "y"},
		"a question emptied by replace": {"part": "check", "find": "Is it out yet? YES or NONE.", "replace": ""},
	} {
		args["action"], args["name"] = "edit", "release-watch"
		if _, err := call(args); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := call(map[string]any{"action": "edit", "name": "page-watch", "part": "check", "append": "x"}); err == nil {
		t.Error("a watch with no question took a check edit")
	}
	if _, err := call(map[string]any{"action": "edit", "name": "digest", "check": "x"}); err == nil {
		t.Error("a scheduled run took a check edit")
	}
	if sa, _ := GetStandingAgent(RootDB, "u", "digest"); sa.Mission != "Post the digest." {
		t.Errorf("the run's mission changed: %q", sa.Mission)
	}
}

// A watch's format script decides whether a change is handed over at all.
// get showed only what it hands over and edit could change only that, so an
// agent asked why a release watch stayed silent could not see the script
// that dropped the change, made up a cause, and "fixed" the handed-over text,
// which changes nothing about what fires.
func TestAnAgentReadsAndChangesAWatchsScript(t *testing.T) {
	linkTestSetup(t)
	w := EventMonitor{Name: "rel-watch", Owner: "u", WakeAgent: "a1", Kind: EventKindWatch,
		ToolName: "fetch_url", ToolArgs: map[string]any{"url": "https://example.test/releases.atom"}, IntervalSeconds: 3600,
		WakeBrief: "Tell the user the version.", FormatScript: "import json,sys\nprint('SKIP')"}
	if err := json.Unmarshal([]byte(`{"recent_checks":[{"at":"2026-12-16T08:40:00Z","outcome":"skipped","detail":"changed, but the format script skipped it"}]}`), &w); err != nil {
		t.Fatal(err)
	}
	SaveEventMonitor(RootDB, w)
	SaveEventMonitor(RootDB, EventMonitor{Name: "bare-watch", Owner: "u", WakeAgent: "a1", Kind: EventKindWatch,
		ToolName: "fetch_url", IntervalSeconds: 600, WakeBrief: "Say what changed."})
	SaveEventMonitor(RootDB, EventMonitor{Name: "ask-watch", Owner: "u", WakeAgent: "a1", Kind: EventKindPoll,
		CheckAgent: "a1", IntervalSeconds: 600, WakeBrief: "b", Check: "Out yet? YES or NONE."})
	SaveStandingAgent(RootDB, StandingAgent{Name: "digest", Owner: "u", AgentID: "a1", Mission: "Post the digest."})
	tool := scheduleToolDef(nil, "u", "a1", nil, &recordingRecurring{})
	call := func(args map[string]any) (string, error) { return tool.Handler(context.Background(), args) }

	got, err := call(map[string]any{"action": "get", "name": "rel-watch"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Tell the user the version.", "fetch_url", "https://example.test/releases.atom",
		"print('SKIP')", `part="format_script"`, "recent checks", "skipped: changed, but the format script skipped it"} {
		if !strings.Contains(got, want) {
			t.Errorf("get does not show %q:\n%s", want, got)
		}
	}
	if got, _ := call(map[string]any{"action": "get", "name": "bare-watch"}); !strings.Contains(got, "no format script") || !strings.Contains(got, "No checks recorded yet") {
		t.Errorf("a watch with no script and no checks should say both:\n%s", got)
	}

	// One passage, through find + replace on the script.
	out, err := call(map[string]any{"action": "edit", "name": "rel-watch", "part": "format_script", "find": "print('SKIP')", "replace": "print(sys.stdin.read())"})
	if err != nil {
		t.Fatal(err)
	}
	m, _ := GetEventMonitor(RootDB, "u", "rel-watch")
	if !strings.Contains(m.FormatScript, "print(sys.stdin.read())") || m.WakeBrief != "Tell the user the version." {
		t.Errorf("the edit changed the wrong text: script %q, brief %q", m.FormatScript, m.WakeBrief)
	}
	if !strings.Contains(out, "already seen is not seen again") {
		t.Errorf("the result does not say a dropped change stays dropped:\n%s", out)
	}
	// The whole script, without part: format_script names it.
	if _, err := call(map[string]any{"action": "edit", "name": "rel-watch", "format_script": "print('new')"}); err != nil {
		t.Fatal(err)
	}
	if m, _ = GetEventMonitor(RootDB, "u", "rel-watch"); m.FormatScript != "print('new')" {
		t.Errorf("format_script on edit: %q", m.FormatScript)
	}
	// Emptied by replace: the built-in diff again.
	if out, err = call(map[string]any{"action": "edit", "name": "rel-watch", "part": "format_script", "find": "print('new')", "replace": ""}); err != nil || !strings.Contains(out, "built-in diff") {
		t.Errorf("removing the script: %v\n%s", err, out)
	}

	for name, args := range map[string]map[string]any{
		"then with part=format_script": {"part": "format_script", "then": "x", "format_script": "y"},
		"check and script together":    {"check": "x", "format_script": "y"},
		"script and then together":     {"part": "then", "format_script": "x", "then": "y"},
		"find on a watch with none":    {"part": "format_script", "find": "a", "replace": "b"},
	} {
		args["action"], args["name"] = "edit", "rel-watch"
		if _, err := call(args); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := call(map[string]any{"action": "edit", "name": "ask-watch", "format_script": "print(1)"}); err == nil {
		t.Error("a monitor that asks an agent took a format script")
	}
	if _, err := call(map[string]any{"action": "edit", "name": "digest", "format_script": "print(1)"}); err == nil {
		t.Error("a scheduled run took a format script")
	}
}

// A watch's script is tried on a sample change before anyone relies on it:
// the same run a check makes, reported as what it would hand over, that it
// skips, or how it failed. Nothing is saved and nothing fires.
func TestAWatchsScriptIsTriedOnASampleChange(t *testing.T) {
	linkTestSetup(t)
	// Hands over a new stable vX.Y.Z and skips anything else.
	script := `import json, re, sys
d = json.load(sys.stdin)
new = [v for v in re.findall(r"v\d+\.\d+\.\d+(?:rc\d+)?", d["current"]) if v not in d["prior"] and "rc" not in v]
print("New stable: " + new[0] if new else "SKIP")`
	SaveEventMonitor(RootDB, EventMonitor{Name: "rel-watch", Owner: "u", WakeAgent: "a1", Kind: EventKindWatch,
		ToolName: "fetch_url", IntervalSeconds: 3600, WakeBrief: "Tell the user.", FormatScript: script})
	SaveEventMonitor(RootDB, EventMonitor{Name: "ask-watch", Owner: "u", WakeAgent: "a1", Kind: EventKindPoll,
		CheckAgent: "a1", IntervalSeconds: 600, WakeBrief: "b", Check: "Out? YES or NONE."})
	tool := scheduleToolDef(nil, "u", "a1", map[string]ToolHandlerFunc{"x": nil}, &recordingRecurring{})
	call := func(args map[string]any) (string, error) {
		args["action"] = "try"
		return tool.Handler(context.Background(), args)
	}

	before := "v0.34.0 2026-11-18"
	out, err := call(map[string]any{"name": "rel-watch", "prior": before, "current": "v0.35.0 2026-12-08\n" + before})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "New stable: v0.35.0") {
		t.Errorf("a stable release should be handed over:\n%s", out)
	}
	if out, _ = call(map[string]any{"name": "rel-watch", "prior": before, "current": "v0.36.0rc0\n" + before}); !strings.Contains(out, "SKIPS") {
		t.Errorf("a release candidate should be skipped:\n%s", out)
	}
	// A draft, with no watch behind it, and the stored script left as it was.
	if out, _ = call(map[string]any{"format_script": "print('', end='')", "prior": "a", "current": "b"}); !strings.Contains(out, "printed nothing") {
		t.Errorf("a script that prints nothing should say the built-in diff goes out:\n%s", out)
	}
	if out, _ = call(map[string]any{"format_script": "import sys\nsys.exit(3)", "prior": "a", "current": "b"}); !strings.Contains(out, "FAILED") {
		t.Errorf("a failing script should say so:\n%s", out)
	}
	if m, _ := GetEventMonitor(RootDB, "u", "rel-watch"); m.FormatScript != script {
		t.Error("a try changed the stored script")
	}

	for name, args := range map[string]map[string]any{
		"no current":          {"name": "rel-watch", "prior": "a"},
		"no change":           {"name": "rel-watch", "prior": "a", "current": "a"},
		"no script, no name":  {"prior": "a", "current": "b"},
		"a monitor that asks": {"name": "ask-watch", "prior": "a", "current": "b"},
		"a monitor not there": {"name": "nope", "prior": "a", "current": "b"},
	} {
		if _, err := call(args); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	noOp := scheduleToolDef(nil, "u", "a1", nil, &recordingRecurring{})
	if _, err := noOp.Handler(context.Background(), map[string]any{"action": "try", "name": "rel-watch", "prior": "a", "current": "b"}); err == nil {
		t.Error("an agent without monitors could try a script")
	}
}

// A schedule's notes and key-value store are read and changed from a chat. Only the
// schedule's own runs could write its notes, so an agent asked to drop a
// list of ids from them answered that it had to delete the schedule and make
// it again, which loses its notes and its key-value store with it. get shows both;
// edit with part="notes" changes the notes, held to their cap.
func TestAnAgentReadsAndTidiesAScheduledRunsNotes(t *testing.T) {
	linkTestSetup(t)
	prevBase := orchestrateBaseDB
	orchestrateBaseDB = RootDB
	t.Cleanup(func() { orchestrateBaseDB = prevBase })
	sa := StandingAgent{Name: "engagement cycle", Owner: "u", AgentID: "a1", Mission: "Reply to callouts."}
	SaveStandingAgent(RootDB, sa)
	SaveStandingAgent(RootDB, StandingAgent{Name: "theirs", Owner: "u", AgentID: "b2", Mission: "not yours"})
	SaveEventMonitor(RootDB, EventMonitor{Name: "price-watch", Owner: "u", WakeAgent: "a1", Kind: EventKindHTTP, WakeBrief: "tell the user the price"})
	tn := standingTaskNotes(sa)
	written := "ENGAGED: post:1 post:2 post:3\n\nPLAYBOOK: check before replying."
	if _, err := tn.tool()[0].Handler(context.Background(), map[string]any{"text": written}); err != nil {
		t.Fatal(err)
	}
	tn.kvStore().store().Set("engaged", []notes.KVEntry{{Key: "post:1"}, {Key: "post:2"}}, time.Now())
	tool := scheduleToolDef(nil, "u", "a1", nil, &recordingRecurring{})
	call := func(args map[string]any) (string, error) { return tool.Handler(context.Background(), args) }

	got, err := call(map[string]any{"action": "get", "name": "engagement cycle"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Reply to callouts.", "ENGAGED: post:1 post:2 post:3", `part="notes"`, "Its key-value store:", "engaged 2"} {
		if !strings.Contains(got, want) {
			t.Errorf("get does not show %q:\n%s", want, got)
		}
	}
	if m, _ := call(map[string]any{"action": "get", "name": "price-watch"}); !strings.Contains(m, "Its notes: none yet") {
		t.Errorf("a monitor's get should say it has no notes yet:\n%s", m)
	}

	if _, err := call(map[string]any{"action": "edit", "name": "engagement cycle", "part": "notes", "find": "ENGAGED: post:1 post:2 post:3\n\n", "replace": ""}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(map[string]any{"action": "edit", "name": "engagement cycle", "part": "notes", "append": "Replied ids: kv_store list engaged."}); err != nil {
		t.Fatal(err)
	}
	want := "PLAYBOOK: check before replying.\n\nReplied ids: kv_store list engaged."
	if now := strings.TrimSpace(tn.load().Text); now != want {
		t.Errorf("notes after the edits:\n%q\nwant\n%q", now, want)
	}
	if cur, _ := GetStandingAgent(RootDB, "u", "engagement cycle"); cur.Mission != "Reply to callouts." {
		t.Errorf("a notes edit changed what it does: %q", cur.Mission)
	}

	if _, err := call(map[string]any{"action": "edit", "name": "engagement cycle", "part": "notes", "then": strings.Repeat("x", tn.cap()+1)}); err == nil || !strings.Contains(err.Error(), "over") {
		t.Errorf("notes past their cap should be refused as the notes tool refuses them: %v", err)
	}
	if now := strings.TrimSpace(tn.load().Text); now != want {
		t.Errorf("a refused write changed the notes: %q", now)
	}
	if _, err := call(map[string]any{"action": "edit", "name": "theirs", "part": "notes", "append": "x"}); err == nil {
		t.Error("an agent changed the notes of a run that runs as another agent")
	}
	if _, err := call(map[string]any{"action": "edit", "name": "engagement cycle", "part": "notes", "check": "x"}); err == nil {
		t.Error("part=notes with a monitor's check was taken")
	}
}
