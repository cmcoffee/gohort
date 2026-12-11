package monitor

// The Monitor's one table: everything running, then what finished recently.
//
// Two feeds meet here. Agent runs come from orchestrate's runs ledger, which
// knows a run's sub-agents, whether it can be stopped, its trace, and how it
// ended. Everything else (apps, pipelines, queued work, peers borrowing this
// machine) comes from the live feed, which knows only what is running NOW: an
// app's entry is gone the moment it finishes. So the Monitor watches the
// feed and keeps a finished app entry for a while itself, to list it among
// the recent ones with when it ended.
//
// An agent run is in both feeds. Its live entry points at its own row here
// (/monitor?run=), so that entry is left out for a run the ledger already
// lists. Someone else's run is not in this viewer's ledger, so it stays, as
// the live feed shows it: masked, with no trace and no Stop.

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/apps/orchestrate"
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

const (
	// keepFor is how long finished app work stays listed (the runs ledger's
	// default for agent runs, so the two kinds leave together), and keepMost
	// how many such entries at most.
	keepFor  = 30 * time.Minute
	keepMost = 20
	// watchEvery is how often the Monitor reads the live feed for work that
	// finished while no one was looking at the page.
	watchEvery = 5 * time.Second
	// runLinkPrefix is how an agent run's live entry points here.
	runLinkPrefix = "/monitor?run="
	// taskLinkPrefix is how other work's live entry points here, for a view
	// of that work alone: an app's job, whose own link is the whole app.
	taskLinkPrefix = "/monitor?task="
)

// monitorRow is one row of the table. _id is the run or live entry's id;
// _run marks the viewer's own agent run, which has a trace; href is where an
// app's row opens.
type monitorRow struct {
	Name        string `json:"name"`
	Via         string `json:"via"`
	Status      string `json:"status"`
	Doing       string `json:"doing,omitempty"`
	ID          string `json:"_id"`
	Href        string `json:"href,omitempty"`
	Run         bool   `json:"_run,omitempty"`
	Running     bool   `json:"_running,omitempty"`
	Cancellable bool   `json:"_cancellable,omitempty"`
	ended       time.Time
	// gotoURL is where the dashboard's Go to leaves for from finished work:
	// the agent doing a run, the home of an app.
	gotoURL string
	// taskURL is the view of this work alone (taskLinkPrefix), for finished
	// work whose entry pointed at one: what the dashboard opens for it.
	taskURL string
}

// seenWork is one live entry the Monitor has seen: since it first saw it,
// and when it was gone (zero while it runs).
type seenWork struct {
	entry LiveEntry
	since time.Time
	ended time.Time
}

// workLog is the live feed as the Monitor has watched it: what is running,
// with when it was first seen, and the app work that finished recently.
type workLog struct {
	mu    sync.Mutex
	live  map[string]*seenWork
	ended []*seenWork // newest first
}

// work is the live feed as this process has watched it: one Monitor per
// process, and the app's value-receiver methods copy the app.
var (
	work      workLog
	watchOnce sync.Once
)

// isRunEntry reports whether a live entry is an agent run's, which points at
// its own row on this page.
func isRunEntry(e LiveEntry) bool { return strings.HasPrefix(e.URL, runLinkPrefix) }

// worthKeeping reports whether finished work is listed among the recent: it
// was running, not waiting in a queue, when last seen, and it has a page to
// open, where its result is. Work with nowhere to go (a peer borrowing the
// model, a turn with no page) says nothing once it has ended. An agent run is
// never kept here: the runs ledger keeps it, with how it ended.
func worthKeeping(e LiveEntry) bool {
	return !e.Queued && !isRunEntry(e) && (e.URL != "" || e.Path != "")
}

// observe takes the live feed as it is at now: new work is noted, and work
// that is gone is kept as finished when it is worth keeping.
func (l *workLog) observe(entries []LiveEntry, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.live == nil {
		l.live = map[string]*seenWork{}
	}
	present := map[string]bool{}
	for _, e := range entries {
		present[e.ID] = true
		if w, ok := l.live[e.ID]; ok {
			w.entry = e
			continue
		}
		l.live[e.ID] = &seenWork{entry: e, since: now}
		l.dropEnded(e.ID) // the same work running again is not finished
	}
	for id, w := range l.live {
		if present[id] {
			continue
		}
		delete(l.live, id)
		if worthKeeping(w.entry) {
			w.ended = now
			l.ended = append([]*seenWork{w}, l.ended...)
		}
	}
	kept := l.ended[:0]
	for _, w := range l.ended {
		if now.Sub(w.ended) < keepFor && len(kept) < keepMost {
			kept = append(kept, w)
		}
	}
	l.ended = kept
}

func (l *workLog) dropEnded(id string) {
	for i, w := range l.ended {
		if w.entry.ID == id {
			l.ended = append(l.ended[:i], l.ended[i+1:]...)
			return
		}
	}
}

// since is when the Monitor first saw running work, or now when it has not.
func (l *workLog) since(id string, now time.Time) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w, ok := l.live[id]; ok {
		return w.since
	}
	return now
}

// finished is a copy of the finished work kept, newest first.
func (l *workLog) finished() []seenWork {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]seenWork, len(l.ended))
	for i, w := range l.ended {
		out[i] = *w
	}
	return out
}

// watch reads the live feed every watchEvery, so work that finishes while no
// one has the page open is still listed when someone opens it.
func (T *MonitorApp) watch() {
	watchOnce.Do(func() {
		go func() {
			for range time.Tick(watchEvery) {
				work.observe(AllLiveSessions(), time.Now())
			}
		}()
	})
}

// agentActivity is the viewer's agent runs from orchestrate's ledger, or none
// when orchestrate is not running here.
func agentActivity(user, run string) []orchestrate.ActivityRow {
	o, ok := FindAgentAs[*orchestrate.OrchestrateApp]("orchestrate")
	if !ok || o == nil || !AppEnabledHere(o.WebPath()) {
		return nil
	}
	return o.Activity(user, run)
}

// handleActivity serves the table: GET /monitor/api/activity[?run=<id>]
// [?task=<id>].
func (T *MonitorApp) handleActivity(c *jsonapi.Call) ([]monitorRow, error) {
	if task := strings.TrimSpace(c.R.URL.Query().Get("task")); task != "" {
		// One piece of work from the live feed, running or kept finished.
		now := time.Now()
		entries := AllLiveSessions()
		work.observe(entries, now)
		var live []LiveEntry
		for _, e := range entries {
			if e.ID == task {
				live = append(live, e)
			}
		}
		var ended []seenWork
		for _, w := range work.finished() {
			if w.entry.ID == task {
				ended = append(ended, w)
			}
		}
		rows, _ := T.rows(c.R, nil, live, ended, now)
		return rows, nil
	}
	run := strings.TrimSpace(c.R.URL.Query().Get("run"))
	agents := agentActivity(c.User, run)
	if run != "" {
		// One run and what it started: the ledger is the whole answer.
		rows, _ := T.rows(c.R, agents, nil, nil, time.Now())
		return rows, nil
	}
	now := time.Now()
	entries := AllLiveSessions()
	work.observe(entries, now)
	rows, others := T.rows(c.R, agents, entries, work.finished(), now)
	return withOthers(rows, others), nil
}

// othersRowID is the row that counts other people's work.
const othersRowID = "others"

// withOthers puts the tally of other people's work after the running rows,
// above what finished: one row, counts only (core.SplitLive). Nothing in it
// opens, traces or stops.
func withOthers(rows []monitorRow, others LiveTally) []monitorRow {
	if others.Empty() {
		return rows
	}
	at := 0
	for at < len(rows) && rows[at].ended.IsZero() {
		at++
	}
	row := monitorRow{Name: "Other jobs", Via: "other people", Status: others.String(), Doing: others.Note(),
		ID: othersRowID, Running: others.Running()}
	out := append([]monitorRow{}, rows[:at]...)
	out = append(out, row)
	return append(out, rows[at:]...)
}

// RecentlyFinished is the work that finished most recently, newest first, at
// most n, as this viewer may see it: their own agent runs from the ledger
// (each leading to its row here) and the app work this page keeps, masked as
// the live feed masks it. The dashboard's Running now keeps the last few in
// view below what runs; core asks for them by this method.
func (T *MonitorApp) RecentlyFinished(r *http.Request, n int) []LiveEntry {
	rows, _ := T.rows(r, agentActivity(AuthCurrentUser(r), ""), nil, work.finished(), time.Now())
	return lastFinished(rows, n)
}

// lastFinished is the first n finished rows, as live entries: the viewer's
// agent run leads to its own row here.
func lastFinished(rows []monitorRow, n int) []LiveEntry {
	var out []LiveEntry
	for _, row := range rows {
		if row.ended.IsZero() || len(out) >= n {
			continue
		}
		e := LiveEntry{ID: row.ID, App: strings.TrimSpace(row.Name), Label: row.Doing, Status: row.Status, Href: row.Href, Goto: row.gotoURL}
		// Work with a view of its own opens there, where the viewer may
		// reach it; Go to still leaves for its app.
		if row.taskURL != "" && e.Href != "" {
			e.Href = row.taskURL
		}
		if e.Label == "" {
			e.Label = row.Name
		}
		if row.Run && e.Href == "" {
			e.Href = runLinkPrefix + row.ID
		}
		out = append(out, e)
	}
	return out
}

// rows merges the viewer's agent runs with the live feed and the finished
// app work kept: running first (the viewer's agent runs in their tree, then
// the rest of the feed in its own order), then everything finished, newest
// first. Other people's work is not among them: running, it is counted in
// others; finished, it is not kept for this viewer at all.
func (T *MonitorApp) rows(r *http.Request, agents []orchestrate.ActivityRow, entries []LiveEntry, ended []seenWork, now time.Time) ([]monitorRow, LiveTally) {
	running, done := []monitorRow{}, []monitorRow{}
	listed := map[string]bool{}
	for _, a := range agents {
		listed[a.ID] = true
		row := monitorRow{Name: a.Agent, Via: a.Surface, Status: a.Activity, Doing: a.Brief, ID: a.ID,
			Run: true, Running: a.Running, Cancellable: a.Cancellable, ended: a.Ended, gotoURL: a.Goto}
		if a.Running {
			running = append(running, row)
		} else {
			done = append(done, row)
		}
	}
	var feed []LiveEntry
	for _, e := range entries {
		if isRunEntry(e) && listed[e.ID] {
			continue // the viewer's own run: its ledger row above says more
		}
		feed = append(feed, e)
	}
	// Other people's work is counted, never listed. Split here, before the
	// view below, so each row of the view is the entry at its index.
	feed, others := SplitLive(r, feed)
	sort.SliceStable(feed, func(i, j int) bool {
		if feed[i].Order != feed[j].Order {
			return feed[i].Order < feed[j].Order
		}
		return feed[i].App < feed[j].App
	})
	for i, e := range ViewLive(r, feed) {
		running = append(running, liveRow(e, feed[i].URL, work.since(e.ID, now), now))
	}
	var gone []LiveEntry
	byID := map[string]seenWork{}
	for _, w := range ended {
		gone = append(gone, w.entry)
		byID[w.entry.ID] = w
	}
	// Finished work of other people's is not kept for this viewer at all.
	gone, _ = SplitLive(r, gone)
	for i, e := range ViewLive(r, gone) {
		done = append(done, endedRow(e, byID[gone[i].ID], now))
	}
	sort.SliceStable(done, func(i, j int) bool { return done[i].ended.After(done[j].ended) })
	return append(running, done...), others
}

// liveRow is running work from the live feed, as the viewer may see it (e);
// rawURL is the entry's own link, before the viewer's view of it.
func liveRow(e LiveEntry, rawURL string, since, now time.Time) monitorRow {
	row := monitorRow{Name: e.App, Via: "app", Doing: e.Label, ID: e.ID, Href: e.Href, Running: !e.Queued}
	if row.Name == "" {
		row.Name = "Task"
	}
	if strings.HasPrefix(rawURL, runLinkPrefix) {
		// Someone else's agent run: listed, not opened; its trace is theirs.
		row.Via, row.Href = "agent", ""
	}
	if e.Background {
		row.Via += " - background"
	}
	if e.Queued {
		row.Status = joinStatus("queued", e.Status)
	} else {
		row.Status = joinStatus("● running: "+elapsed(now.Sub(since)), e.Status)
	}
	return row
}

// endedRow is finished app work. An app's entry says only that it is gone,
// not how it went, so the row says "ended" and its page says the rest.
func endedRow(e LiveEntry, w seenWork, now time.Time) monitorRow {
	row := monitorRow{Name: e.App, Via: "app", Doing: e.Label, ID: e.ID, Href: e.Href, ended: w.ended,
		Status: "ended " + elapsed(now.Sub(w.ended)) + " ago: took about " + elapsed(w.ended.Sub(w.since))}
	// Where the work's owner goes to what did it (the entry's Goto, kept
	// for them alone), else the app's home, where the viewer may reach it
	// (the view left them a link).
	switch {
	case e.Goto != "":
		row.gotoURL = e.Goto
	case e.Path != "" && e.Href != "":
		row.gotoURL = strings.TrimSuffix(e.Path, "/") + "/"
	}
	if strings.HasPrefix(w.entry.URL, taskLinkPrefix) {
		row.taskURL = w.entry.URL
	}
	return row
}

func joinStatus(head, status string) string {
	if status = strings.TrimSpace(status); status == "" {
		return head
	}
	return head + ", " + status
}

// elapsed is a duration the way the agent rows say it: 42s, 3m10s, 1h04m.
func elapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}
