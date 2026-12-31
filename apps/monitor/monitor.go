// Package monitor is a central live-activity dashboard: one page that shows
// what every agent and app on the deployment is doing right now, and what
// finished recently, refreshed on an interval. It merges the orchestrate run
// registry and the global live feed into one table (activity.go), keeping
// finished app work for a while itself, since the live feed forgets it.
//
// It appears as a "Monitor" tab in the hub nav (WebAppHubTab).
package monitor

import (
	"net/http"
	"net/url"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

func init() {
	RegisterApp(new(MonitorApp))
	// Monitor IS the central live view, so it registers itself as the target the
	// core/ui live-activity pill links to. Declaring it here (not in core/ui)
	// keeps the framework's shared UI free of any app's route.
	ui.DefaultLiveURL = "/monitor"
}

// MonitorApp is the app entry point; AppCore wires the shared framework state.
type MonitorApp struct {
	AppCore
}

// --- core.Agent interface ---
func (T MonitorApp) Name() string         { return "monitor" }
func (T MonitorApp) SystemPrompt() string { return "" }
func (T MonitorApp) Desc() string {
	return "Apps: Central live monitor, what every agent and app is doing right now."
}
func (T *MonitorApp) Init() error { return T.Flags.Parse() }
func (T *MonitorApp) Main() error {
	Log("monitor is a dashboard-only app. Start with:\n  gohort serve :8080")
	return nil
}

// --- core.WebApp ---
func (T *MonitorApp) WebPath() string { return "/monitor" }
func (T *MonitorApp) WebName() string { return "Monitor" }
func (T *MonitorApp) WebDesc() string { return "Live view of everything happening on gohort." }

// WebHidden: Monitor is NOT a discoverable app — no dashboard tile, no hub tab.
// It's the expanded view you reach by clicking the live area (the floating live
// pill or the dashboard's Running now). The route still mounts.
func (T *MonitorApp) WebHidden() bool { return true }

func (T *MonitorApp) Routes() {
	T.watch()
	T.HandleFunc("/api/activity", jsonapi.Get(T.DB, T.handleActivity))
	T.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		T.handlePage(w, r)
	})
}

// monitorTable is the Monitor's one table: running work first, then what
// finished recently. Split out of the page so its row actions can be asserted
// on: the Cancel button's gate is a contract with the activity endpoint, and
// getting it wrong is invisible (a button that appears, posts, reports
// success, and stops nothing).
func monitorTable(source string) ui.Table {
	return ui.Table{
		Source:        source,
		RowKey:        "_id",
		AutoRefreshMS: 3000,
		EmptyText:     "Nothing running, and nothing finished recently.",
		// An app's row opens the app, at that work, when the viewer can reach
		// it (href, gated server-side like the live pill's links). An agent
		// run's row has its Trace instead.
		RowLink: "href",
		Columns: []ui.Col{
			{Field: "name", Label: "Agent or app", Flex: 2},
			// Work the viewer started; the rest is other people's, masked.
			{Field: "you", Type: "badge", Label: "", Badges: []ui.BadgeMapping{{Value: true, Label: "You", Color: "success"}}},
			{Field: "via", Label: "Via", Flex: 1, Mute: true},
			// How long, ticking while it runs, before the status and never
			// inside it: the end of a status is what a narrow cell cuts.
			{Field: "started", End: "ended", Type: "time", Label: "Time", Mute: true},
			{Field: "status", Label: "Status", Flex: 3, Mute: true},
			{Field: "doing", Label: "Doing", Flex: 3, Mute: true},
		},
		// The kill switch for a runaway run, on the only rows that HAVE one:
		// _cancellable marks a turn that is both in flight and running under a
		// context the endpoint can reach. It used to read _running, which is not
		// the same thing — most running rows had no cancel func behind them, so
		// the button appeared, the POST answered success, and the work carried
		// on. It lives here because
		// this is where a person watching work happen already is. It used to
		// live in orchestrate's Manage menu, on a pane that read this same
		// endpoint at this same interval — a second copy of this table, whose
		// one distinction was the button. The copy is gone; the button stayed.
		RowActions: []ui.RowAction{
			monitorTraceAction(),
			{Type: "button", Label: "Cancel", OnlyIf: "_cancellable", Compact: true,
				PostTo:  "/orchestrate/api/console/activity/cancel?id={_id}",
				Confirm: "Cancel this in-flight run? The agent stops mid-turn; anything it already did stays done."},
		},
	}
}

// monitorTraceAction opens a run's trace: what it has done so far, step by
// step, its sub-agents' steps among them, refreshing while it goes. The row
// says what a run is doing now; this is how it got there, which is what tells
// a run that is working from one that is stuck. Every one of the viewer's
// agent runs has it (_run), a finished one too: its trace is kept for a while
// after it ends. An app's row opens the app instead.
func monitorTraceAction() ui.RowAction {
	a := ui.ModalAction("Trace", traceTable("/orchestrate/api/console/trace?id={_id}"))
	a.Width = "820px"
	a.OnlyIf = "_run"
	return a
}

// traceTable is a run's trace, from source: the Trace dialog's, and the
// Steps a followed task shows without one.
func traceTable(source string) ui.Table {
	return ui.Table{
		Source:        source,
		RowKey:        "_id",
		AutoRefreshMS: 2000,
		EmptyText:     "Nothing to show: this run's trace has been cleared, as a finished run's is a while after it ends. Its run record keeps the full list: Agents, Fleet menu, Runs.",
		// Steps down a line, newest on top, each dot the colour of its state;
		// a step's arguments and output cut short until it is clicked open.
		Cards: "timeline",
		Columns: []ui.Col{
			{Field: "step", Label: "Step", Flex: 3},
			{Field: "state", Label: "State", Type: "badge", Badges: []ui.BadgeMapping{
				{Value: "running", Label: "running", Color: "accent", Spin: true},
				{Value: "done", Label: "done", Color: "success"},
				{Value: "completed", Label: "completed", Color: "success"},
				{Value: "failed", Label: "failed", Color: "danger"},
				{Value: "canceled", Label: "canceled", Color: "warning"},
				{Value: "said", Label: "said", Color: "mute"},
				{Value: "note", Label: "progress", Color: "mute"},
			}},
			// How long a call ran, ticking while it runs, and when it ended.
			{Field: "started", End: "ended", Type: "time", Label: "Time", Mute: true},
			{Field: "detail", Label: "Detail", Line: 2, Mute: true, Card: "line"},
			{Field: "result", Label: "Result", Line: 2, Card: "box"},
		},
	}
}

func (T *MonitorApp) handlePage(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := RequireUser(w, r, T.DB); !ok {
		return
	}
	// ?run=<id> arrives from the live pill: somebody clicked a background task
	// to see what it is doing. The page narrows to that run and the sub-agents
	// it started, rather than sending them to a table of the whole deployment
	// and leaving them to find the row again.
	focus := strings.TrimSpace(r.URL.Query().Get("run"))
	// Absolute: a relative source resolves against the page's own URL, which
	// is /monitor without the slash when it is reached from the pill.
	source := "/monitor/api/activity"
	if focus != "" {
		source += "?run=" + url.QueryEscape(focus)
	}
	title, backURL, sections := monitorSections(source, focus)
	// ?task=<id>: one piece of app work (an app's job), whose own link is
	// the whole app.
	if task := strings.TrimSpace(r.URL.Query().Get("task")); task != "" && focus == "" {
		title, backURL, sections = taskSections("/monitor/api/activity?task=" + url.QueryEscape(task))
	}
	page := ui.Page{
		Title:     title,
		ShowTitle: true,
		BackURL:   backURL,
		MaxWidth:  "1100px",
		Nav:       HubNav("/monitor"),
		Sections:  sections,
	}
	page.ServeHTTP(w, r)
}

// focusCard lays the focused view's work out as cards rather than table
// lines: one thing (and its sub-agents) is a summary to read, not a list to
// scan. The card takes the colour of its state; the name and badges on top,
// how it came to run under the name, how it stands in the edged box, then
// what it is working on.
func focusCard(table ui.Table) ui.Table {
	table.Cards = "list"
	table.Columns = []ui.Col{
		{Field: "name", Label: "Agent or app"},
		// Grey here: a card takes the colour of its badges, and this one
		// says whose the work is, not how it stands.
		{Field: "you", Type: "badge", Label: "", Badges: []ui.BadgeMapping{{Value: true, Label: "You", Color: "mute"}}},
		{Field: "state", Type: "badge", Label: "", Badges: []ui.BadgeMapping{
			{Value: "running", Label: "running", Color: "accent", Spin: true},
			{Value: "queued", Label: "queued", Color: "mute"},
			{Value: "completed", Label: "completed", Color: "success"},
			{Value: "failed", Label: "failed", Color: "danger"},
			{Value: "canceled", Label: "canceled", Color: "warning"},
			{Value: "ended", Label: "ended", Color: "mute"},
		}},
		// How long, on the top line beside how it stands, ticking while it
		// runs: the card a dialog opens on is where someone following the
		// work looks for it.
		{Field: "started", End: "ended", Type: "time", Label: "Time", Mute: true},
		{Field: "via", Label: "Via", Card: "sub"},
		{Field: "status", Label: "Status", Card: "box"},
		{Field: "doing", Label: "Doing", Card: "line"},
	}
	return table
}

// taskSections is the page focused on one piece of app work: its row alone,
// with no trace (an app's work has none here) and no Stop (its app and the
// live pill have that).
func taskSections(source string) (title, backURL string, sections []ui.Section) {
	table := focusCard(monitorTable(source))
	// Not a link: opened in the dashboard's dialog, the row would load the
	// whole app inside it. The dialog's Go to leaves for the app.
	table.RowActions, table.RowLink = nil, ""
	table.EmptyText = "That task is no longer listed: finished app work is kept for about half an hour."
	return "Task", "/monitor", []ui.Section{{
		Title:  "This Task",
		Detail: "The app work you followed: what it is doing and how long it has run. It refreshes every 3 seconds. When it ends this says so, and how long it took; the app's own page has how it went.",
		Body:   table,
	}}
}

// monitorSections is the page: the whole table, or, focused on one run, that
// run and its steps.
func monitorSections(source, focus string) (title, backURL string, sections []ui.Section) {
	table := monitorTable(source)
	title, backURL = "Monitor", "/"
	sections = []ui.Section{{
		Title:    "Running & Recent",
		Subtitle: "What is running now, then what finished recently, newest first. Work you started says You. Open an agent's Trace to see each step it took; click an app's row to open it. " + strings.TrimPrefix(LiveDetailsNote, "* "),
		Detail: "Running comes first: agent turns (chat, scheduled, standing, channel, dispatch, and the OpenAI endpoint) with their sub-agents nested (↳) under the turn that called them, then apps, pipelines and queued work. Cancel appears on the runs that can be stopped. " +
			"A finished agent run says how it ended (completed, failed, canceled). An app only reports that it ended, so its row says \"ended\" and the app's own page has the result. " +
			"Other people's work shows whose it is and how it is going, but not what it is working on, and without Trace or Cancel. Finished work drops off after about half an hour (for agent runs, Run buffer retention under Tuning).",
		Body: table,
	}}
	if focus != "" {
		// A focused view drops the global feed. Someone who followed a link to
		// one task is asking about that task; a table of everything happening
		// on the deployment is the thing they just navigated away from.
		//
		// Its steps show under it, with no Trace to press: they are what
		// someone following a run came to see.
		title, backURL = "Task", "/monitor"
		table = focusCard(table)
		table.EmptyText = "That task has finished: it is no longer running, and finished runs are kept only briefly."
		var actions []ui.RowAction
		for _, a := range table.RowActions {
			if a.Label != "Trace" {
				actions = append(actions, a)
			}
		}
		table.RowActions = actions
		// No subtitles: what the sections are is plain from what is in
		// them, and the dialog this opens in has little room. The info
		// icon keeps the rest.
		sections = []ui.Section{{
			Title:  "This Task",
			Detail: "The run you followed, and any sub-agents it started. It refreshes every 3 seconds, and disappears shortly after it finishes.",
			Body:   table,
		}, {
			Title:  "Steps",
			Detail: "Each step it has taken, newest first, its sub-agents' among them; click a step to read all of it. It refreshes every 2 seconds while the run goes. A finished run's steps are kept for a while, then cleared; its run record keeps the full list (Agents, Fleet menu, Runs).",
			Body:   traceTable("/orchestrate/api/console/trace?id=" + url.QueryEscape(focus)),
		}}
	}
	return title, backURL, sections
}
