package monitor

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core/ui"
)

// The Cancel button belongs on the rows that HAVE a cancel behind them, not on
// every row that happens to be running. Those were not the same thing: most
// live runs were created with no cancel func, so the button appeared, the POST
// answered success, and the work carried on. The activity endpoint sends
// _cancellable now; this is the half that reads it.
func TestCancelIsOfferedOnlyWhereItWorks(t *testing.T) {
	agents := monitorTable("/monitor/api/activity")

	var found bool
	for _, a := range agents.RowActions {
		if a.Label != "Cancel" {
			continue
		}
		found = true
		if a.OnlyIf != "_cancellable" {
			t.Errorf("Cancel is gated on %q; it must be _cancellable, or it appears on runs nothing can stop", a.OnlyIf)
		}
		if !strings.Contains(a.PostTo, "/activity/cancel") {
			t.Errorf("Cancel posts to %q", a.PostTo)
		}
		if strings.TrimSpace(a.Confirm) == "" {
			t.Error("stopping work mid-turn should confirm first")
		}
	}
	if !found {
		t.Fatal("the Cancel row action is gone from the Monitor page")
	}
}

// Every agent run of the viewer's opens its trace, live: the trace endpoint
// for THAT row, a refresh a person watching can see move, and a spinner on
// what is running. An app's row opens the app instead, so the Trace is gated
// on _run, which only the viewer's own agent runs carry.
func TestEveryRunOpensItsTrace(t *testing.T) {
	agents := monitorTable("/monitor/api/activity")
	var trace *ui.RowAction
	for i, a := range agents.RowActions {
		if a.Label == "Trace" {
			trace = &agents.RowActions[i]
		}
	}
	if trace == nil {
		t.Fatal("the Monitor rows have no Trace")
	}
	if trace.Type != "modal" || trace.OnlyIf != "_run" {
		t.Errorf("Trace is a dialog on every agent run, finished ones too: type %q, only if %q", trace.Type, trace.OnlyIf)
	}
	var tbl struct {
		Type string `json:"type"`
		Cfg  struct {
			Source  string `json:"source"`
			Refresh int    `json:"auto_refresh_ms"`
			Columns []struct {
				Field  string `json:"field"`
				Badges []struct {
					Value any  `json:"value"`
					Spin  bool `json:"spin"`
				} `json:"badges"`
			} `json:"columns"`
		}
	}
	if err := json.Unmarshal(trace.Render, &tbl.Cfg); err != nil {
		t.Fatalf("render: %v\n%s", err, trace.Render)
	}
	if tbl.Cfg.Source != "/orchestrate/api/console/trace?id={_id}" {
		t.Errorf("the trace of this row's run: %q", tbl.Cfg.Source)
	}
	if tbl.Cfg.Refresh <= 0 || tbl.Cfg.Refresh > 3000 {
		t.Errorf("it refreshes while it goes: %dms", tbl.Cfg.Refresh)
	}
	spins := false
	for _, c := range tbl.Cfg.Columns {
		for _, b := range c.Badges {
			if b.Value == "running" && b.Spin {
				spins = true
			}
		}
	}
	if !spins {
		t.Error("a running step has to move: the running badge spins")
	}
}

// A followed run shows its steps under it, with no Trace to press: inside the
// dashboard's dialog the button opened a second dialog over the first. The
// whole Monitor keeps Trace on every row.
func TestAFollowedRunShowsItsSteps(t *testing.T) {
	_, _, all := monitorSections("/monitor/api/activity", "")
	if len(all) != 1 || !hasTrace(all[0].Body.(ui.Table)) {
		t.Fatalf("the whole Monitor: %d sections, Trace on its rows %v", len(all), len(all) == 1 && hasTrace(all[0].Body.(ui.Table)))
	}
	title, _, focused := monitorSections("/monitor/api/activity?run=r1", "r 1")
	if title != "Task" || len(focused) != 2 {
		t.Fatalf("a followed run: title %q, %d sections", title, len(focused))
	}
	task := focused[0].Body.(ui.Table)
	if hasTrace(task) {
		t.Error("the run's row still has Trace, with its steps already under it")
	}
	cancel := false
	for _, a := range task.RowActions {
		cancel = cancel || a.Label == "Cancel"
	}
	if !cancel {
		t.Error("the run's row lost Cancel")
	}
	steps, ok := focused[1].Body.(ui.Table)
	if !ok || steps.Source != "/orchestrate/api/console/trace?id=r+1" || steps.AutoRefreshMS <= 0 {
		t.Errorf("the steps are not this run's live trace: %+v", focused[1].Body)
	}
}

func hasTrace(tb ui.Table) bool {
	for _, a := range tb.RowActions {
		if a.Label == "Trace" {
			return true
		}
	}
	return false
}

// Followed from one piece of app work, the page shows that work alone: no
// trace, no Stop, and its row is not a link (in the dashboard's dialog it
// would load the whole app; the dialog's Go to leaves for it).
func TestATaskViewShowsOneJob(t *testing.T) {
	title, back, secs := taskSections("/monitor/api/activity?task=app-1")
	if title != "Task" || back != "/monitor" || len(secs) != 1 {
		t.Fatalf("task view: %q %q %d", title, back, len(secs))
	}
	tbl, ok := secs[0].Body.(ui.Table)
	if !ok || tbl.Source != "/monitor/api/activity?task=app-1" || len(tbl.RowActions) != 0 || tbl.RowLink != "" {
		t.Errorf("task table: %+v", secs[0].Body)
	}
}

// A followed run and a followed task read as a card tinted by how the work
// stands, with its steps down a timeline, not as a one-row table over a
// five-column one. The whole Monitor stays a table: it is a list to scan.
func TestAFollowedJobIsACardOverATimeline(t *testing.T) {
	_, _, all := monitorSections("/monitor/api/activity", "")
	if all[0].Body.(ui.Table).Cards != "" {
		t.Error("the whole Monitor became cards")
	}
	_, _, focused := monitorSections("/monitor/api/activity?run=r1", "r1")
	_, _, task := taskSections("/monitor/api/activity?task=app-1")
	for name, sec := range map[string]ui.Section{"run": focused[0], "task": task[0]} {
		tbl := sec.Body.(ui.Table)
		if tbl.Cards != "list" {
			t.Errorf("%s: laid out as %q, not a card", name, tbl.Cards)
		}
		if sec.Subtitle != "" || sec.Detail == "" {
			t.Errorf("%s: subtitle %q, detail %q: the words belong behind the info icon", name, sec.Subtitle, sec.Detail)
		}
		states := map[string]string{}
		for _, c := range tbl.Columns {
			if c.Field == "you" && (len(c.Badges) != 1 || c.Badges[0].Color != "mute") {
				t.Errorf("%s: the You badge colours the card: %+v", name, c.Badges)
			}
			if c.Field == "state" {
				for _, b := range c.Badges {
					states[b.Value.(string)] = b.Color
				}
			}
		}
		for state, color := range map[string]string{"running": "accent", "completed": "success", "failed": "danger", "canceled": "warning", "ended": "mute"} {
			if states[state] != color {
				t.Errorf("%s: %s is coloured %q, want %q", name, state, states[state], color)
			}
		}
	}
	steps := focused[1].Body.(ui.Table)
	if steps.Cards != "timeline" || focused[1].Subtitle != "" {
		t.Errorf("the steps: cards %q, subtitle %q", steps.Cards, focused[1].Subtitle)
	}
	roles := map[string]string{}
	for _, c := range steps.Columns {
		roles[c.Field] = c.Card
	}
	if roles["detail"] != "line" || roles["result"] != "box" || roles["step"] != "" || roles["time"] != "" {
		t.Errorf("a step's parts: %v", roles)
	}
}

// How long each piece of work has run is a column of its own, before the
// status and never inside it: a time at the end of a status line was the part
// a narrow cell faded off. The trace's steps say theirs the same way.
func TestTheTimeIsAColumnBeforeTheStatus(t *testing.T) {
	for name, table := range map[string]ui.Table{"monitor": monitorTable("/monitor/api/activity"), "trace": traceTable("/trace"),
		"focused": focusCard(monitorTable("/monitor/api/activity"))} {
		timeAt, statusAt := -1, -1
		for i, c := range table.Columns {
			if c.Type == "time" {
				timeAt = i
				if c.Field != "started" || c.End != "ended" {
					t.Errorf("%s: the time column reads started and ended, got %q and %q", name, c.Field, c.End)
				}
			}
			if c.Field == "status" || c.Field == "state" {
				statusAt = i
			}
		}
		if timeAt < 0 {
			t.Errorf("%s has no time column", name)
		}
		if name == "monitor" && (statusAt < 0 || timeAt > statusAt) {
			t.Errorf("%s: the time comes before the status (time %d, status %d)", name, timeAt, statusAt)
		}
	}
}
