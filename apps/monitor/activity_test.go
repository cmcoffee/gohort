package monitor

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/apps/orchestrate"
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// One table, running first: the viewer's agent runs, then the rest of the
// live feed; then everything finished, newest first, agent runs and apps
// together. A run of the viewer's that is in both feeds is listed once, from
// the ledger, which has its trace and its Cancel.
func TestRunningFirstThenFinishedNewestFirst(t *testing.T) {
	now := time.Now()
	agents := []orchestrate.ActivityRow{
		{Agent: "helper", ID: "run-1", Running: true, Cancellable: true, Activity: "● running: 12s", Goto: "/orchestrate/?agent=h"},
		{Agent: "↳ sub", ID: "run-2", Running: true},
		{Agent: "old", ID: "run-0", Activity: "completed 5m0s ago", Ended: now.Add(-5 * time.Minute)},
	}
	entries := []LiveEntry{
		{ID: "run-1", App: "helper", URL: runLinkPrefix + "run-1", Owner: "me"},
		{ID: "run-9", App: "someone's agent", URL: runLinkPrefix + "run-9", Owner: "other", Order: 100},
		{ID: "job-1", App: "Research", Path: "/research", Label: "a question", Owner: "other"},
	}
	ended := []seenWork{{entry: LiveEntry{ID: "job-0", App: "Debate", Path: "/debate"}, since: now.Add(-4 * time.Minute), ended: now.Add(-time.Minute)}}

	var T MonitorApp
	rows := T.rows(httptest.NewRequest("GET", "/monitor/api/activity", nil), agents, entries, ended, now)

	var ids []string
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	want := []string{"run-1", "run-2", "job-1", "run-9", "job-0", "run-0"}
	if len(ids) != len(want) {
		t.Fatalf("rows %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("rows %v, want %v", ids, want)
		}
	}
	if rows[0].gotoURL != "/orchestrate/?agent=h" {
		t.Errorf("a run's row lost where Go to leaves for: %+v", rows[0])
	}
	byID := map[string]monitorRow{}
	for _, r := range rows {
		byID[r.ID] = r
	}
	if r := byID["run-1"]; !r.Run || !r.Cancellable {
		t.Errorf("the viewer's run keeps its Trace and Cancel: %+v", r)
	}
	if r := byID["run-9"]; r.Run || r.Cancellable || r.Href != "" || r.Via != "agent" {
		t.Errorf("someone else's run is listed, not opened: %+v", r)
	}
	if r := byID["job-1"]; r.Doing == "a question" {
		t.Errorf("someone else's app work shows without its details: %q", r.Doing)
	}
	if r := byID["job-0"]; r.Running || r.Status != "ended 1m00s ago: took about 3m00s" {
		t.Errorf("finished app work says when it ended: %+v", r)
	}
}

// The live feed forgets an app's work the moment it finishes; the Monitor
// keeps it for a while, but only work with a page to open, not a peer
// borrowing the model or something that was only ever queued, and never an
// agent run, which the ledger keeps with how it ended.
func TestFinishedWorkIsKeptForAWhile(t *testing.T) {
	var l workLog
	t0 := time.Now()
	l.observe([]LiveEntry{
		{ID: "job", App: "Research", Path: "/research"},
		{ID: "peerwork:x", App: "Peers"},
		{ID: "waiting", App: "Research", Path: "/research", Queued: true},
		{ID: "run", URL: runLinkPrefix + "run"},
	}, t0)
	if got := l.since("job", t0.Add(time.Minute)); !got.Equal(t0) {
		t.Errorf("running work is timed from when it was first seen: %v", got)
	}
	l.observe(nil, t0.Add(time.Minute))
	kept := l.finished()
	if len(kept) != 1 || kept[0].entry.ID != "job" || !kept[0].ended.Equal(t0.Add(time.Minute)) {
		t.Fatalf("kept %+v, want only the app's work", kept)
	}
	// The same work running again is not finished.
	l.observe([]LiveEntry{{ID: "job", App: "Research", Path: "/research"}}, t0.Add(2*time.Minute))
	if len(l.finished()) != 0 {
		t.Error("work running again is listed as finished too")
	}
	l.observe(nil, t0.Add(3*time.Minute))
	l.observe(nil, t0.Add(3*time.Minute+keepFor))
	if len(l.finished()) != 0 {
		t.Error("finished work stays past keepFor")
	}
}

// At most keepMost finished entries are kept, the newest.
func TestFinishedWorkIsCapped(t *testing.T) {
	var l workLog
	t0 := time.Now()
	for i := 0; i < keepMost+5; i++ {
		at := t0.Add(time.Duration(i) * time.Second)
		l.observe([]LiveEntry{{ID: "job" + string(rune('a'+i)), Path: "/research"}}, at)
		l.observe(nil, at.Add(time.Millisecond))
	}
	kept := l.finished()
	if len(kept) != keepMost {
		t.Fatalf("kept %d, want %d", len(kept), keepMost)
	}
	if kept[0].entry.ID != "job"+string(rune('a'+keepMost+4)) {
		t.Errorf("newest first: %s", kept[0].entry.ID)
	}
}

// The dashboard's Running now keeps the last few finished below what runs,
// and asks this page for them: newest first, at most as many as asked, each
// with where it opens.
func TestTheDashboardGetsTheLastFinished(t *testing.T) {
	now := time.Now()
	work.mu.Lock()
	saved := work.ended
	work.ended = nil
	for i := 0; i < 4; i++ {
		work.ended = append(work.ended, &seenWork{entry: LiveEntry{ID: "job-" + string(rune('a'+i)), App: "Research", Path: "/research", Label: "q"},
			since: now.Add(-time.Hour), ended: now.Add(-time.Duration(i+1) * time.Minute)})
	}
	work.mu.Unlock()
	t.Cleanup(func() { work.mu.Lock(); work.ended = saved; work.mu.Unlock() })

	var T MonitorApp
	got := T.RecentlyFinished(httptest.NewRequest("GET", "/api/dashboard/running", nil), 3)
	if len(got) != 3 || got[0].ID != "job-a" || got[2].ID != "job-c" {
		t.Fatalf("the last three, newest first: %+v", got)
	}
	if got[0].Status == "" || got[0].App != "Research" {
		t.Errorf("a finished row says what it was and when it ended: %+v", got[0])
	}
	rows := []monitorRow{
		{ID: "run-1", Name: "helper", Run: true, Running: true},
		{ID: "run-0", Name: "helper", Run: true, Status: "completed 1m0s ago", ended: now.Add(-time.Minute), gotoURL: "/orchestrate/?agent=h"},
	}
	if got := lastFinished(rows, 5); len(got) != 1 || got[0].ID != "run-0" || got[0].Href != runLinkPrefix+"run-0" || got[0].Label != "helper" || got[0].Goto != "/orchestrate/?agent=h" {
		t.Errorf("only the finished run, opening its own row, its agent to go to: %+v", got)
	}
	// Finished app work goes to the app's home, where the viewer may reach it.
	w := seenWork{since: now.Add(-time.Hour), ended: now.Add(-time.Minute)}
	if r := endedRow(LiveEntry{ID: "j", App: "Blogger", Path: "/blogger", Href: "/blogger/live?id=j"}, w, now); r.gotoURL != "/blogger/" {
		t.Errorf("an app's finished work: %+v", r)
	}
	if r := endedRow(LiveEntry{ID: "j", App: "Blogger", Path: "/blogger"}, w, now); r.gotoURL != "" {
		t.Errorf("an app the viewer cannot reach: %+v", r)
	}
	// An app's job with a view of its own: the dashboard opens that, and Go
	// to leaves for the app (its Goto, kept for its owner).
	job := seenWork{entry: LiveEntry{ID: "app-1", URL: taskLinkPrefix + "app-1"}, since: now.Add(-time.Hour), ended: now.Add(-time.Minute)}
	r := endedRow(LiveEntry{ID: "app-1", App: "Case prep", Path: "/apps", Href: "/apps/prep/", Goto: "/apps/prep/"}, job, now)
	if r.gotoURL != "/apps/prep/" || r.taskURL != taskLinkPrefix+"app-1" {
		t.Errorf("an app's finished job: %+v", r)
	}
	if got := lastFinished([]monitorRow{r}, 5); len(got) != 1 || got[0].Href != taskLinkPrefix+"app-1" || got[0].Goto != "/apps/prep/" {
		t.Errorf("the dashboard's row for it: %+v", got)
	}
	r.Href = "" // a viewer who may not reach the app
	if got := lastFinished([]monitorRow{r}, 5); got[0].Href != "" {
		t.Errorf("a view opened for a viewer the app is closed to: %+v", got)
	}
}

// ?task= narrows the table to that one piece of work: finished and kept, it
// is the one row; anything else is not listed.
func TestTheTaskViewListsThatWorkAlone(t *testing.T) {
	now := time.Now()
	work.mu.Lock()
	saved := work.ended
	work.ended = []*seenWork{
		{entry: LiveEntry{ID: "app-9", App: "Case prep", Label: "Extract", URL: taskLinkPrefix + "app-9"}, since: now.Add(-time.Hour), ended: now.Add(-time.Minute)},
		{entry: LiveEntry{ID: "job-x", App: "Research", Path: "/research", Label: "q"}, since: now.Add(-time.Hour), ended: now.Add(-2 * time.Minute)},
	}
	work.mu.Unlock()
	t.Cleanup(func() { work.mu.Lock(); work.ended = saved; work.mu.Unlock() })

	var T MonitorApp
	ask := func(task string) []monitorRow {
		rows, err := T.handleActivity(&jsonapi.Call{R: httptest.NewRequest("GET", "/monitor/api/activity?task="+task, nil), User: "alice"})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if rows := ask("app-9"); len(rows) != 1 || rows[0].ID != "app-9" || rows[0].ended.IsZero() {
		t.Errorf("the task followed: %+v", rows)
	}
	if rows := ask("nothing-here"); len(rows) != 0 {
		t.Errorf("work that is not kept: %+v", rows)
	}
}
