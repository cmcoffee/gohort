package monitor

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/apps/orchestrate"
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/snugforge/kvlite"
)

// signedIn is a request from user on a deployment with accounts: "me" and
// "user2", and "root", its administrator.
func signedIn(t *testing.T, target, user string) *http.Request {
	t.Helper()
	prev := AuthDB
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "root", "pw", true)
	AuthSetUser(db, "me", "pw", false)
	AuthSetUser(db, "user2", "pw", false)
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prev })
	r := httptest.NewRequest("GET", target, nil)
	r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(db, user)})
	return r
}

// One table, running first: the viewer's agent runs, then the rest of the
// live feed; then everything finished, newest first, agent runs and apps
// together. A run of the viewer's that is in both feeds is listed once, from
// the run registry, which has its trace and its Cancel.
func TestRunningFirstThenFinishedNewestFirst(t *testing.T) {
	now := time.Now()
	agents := []orchestrate.ActivityRow{
		{Agent: "helper", ID: "run-1", Running: true, Cancellable: true, Activity: "running, round 2", Goto: "/orchestrate/?agent=h"},
		{Agent: "↳ sub", ID: "run-2", Running: true},
		{Agent: "old", ID: "run-0", Activity: "completed 5 minutes ago", Ended: now.Add(-5 * time.Minute), State: "completed"},
	}
	entries := []LiveEntry{
		{ID: "run-1", App: "helper", URL: runLinkPrefix + "run-1", Owner: "me"},
		{ID: "run-9", App: "someone's agent", URL: runLinkPrefix + "run-9", Owner: "user2", Order: 100},
		{ID: "job-1", App: "Research", Path: "/research", Label: "a question", Owner: "user2"},
		{ID: "job-2", App: "Debate", Path: "/debate", Label: "my topic", Owner: "me"},
	}
	ended := []seenWork{
		{entry: LiveEntry{ID: "job-0", App: "Debate", Path: "/debate", Owner: "me"}, since: now.Add(-4 * time.Minute), ended: now.Add(-time.Minute)},
		{entry: LiveEntry{ID: "job-8", App: "Research", Path: "/research", Label: "their question", Owner: "user2"}, since: now.Add(-4 * time.Minute), ended: now.Add(-2 * time.Minute)},
	}

	var T MonitorApp
	rows := T.rows(signedIn(t, "/monitor/api/activity", "me"), agents, entries, ended, now)

	var ids []string
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	// Everyone's work is a row, running or finished.
	want := []string{"run-1", "run-2", "job-2", "job-1", "run-9", "job-0", "job-8", "run-0"}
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
	for _, id := range []string{"job-1", "job-8"} {
		if r := byID[id]; r.Doing != "Research - user2" {
			t.Errorf("someone else's app work shows without its details: %+v", r)
		}
	}
	for _, r := range rows {
		mine := r.ID == "run-1" || r.ID == "run-2" || r.ID == "run-0" || r.ID == "job-2" || r.ID == "job-0"
		if r.You != mine {
			t.Errorf("the You badge on %s: %v", r.ID, r.You)
		}
	}
	if r := byID["job-2"]; r.Doing != "my topic" {
		t.Errorf("the viewer's own app work shows what it is: %+v", r)
	}
	// Finished app work says it ended and carries when it ran, for the Time
	// column: no time inside the status, where it was faded off the end.
	if r := byID["job-0"]; r.Running || r.Status != "ended" || r.Ended.Sub(r.Started) != 3*time.Minute {
		t.Errorf("finished app work says it ended and how long it ran: %+v", r)
	}
	// How each stands, for the focused view's badge: a run's own status, an
	// app's work running or (all it can say) ended.
	for id, state := range map[string]string{"run-0": "completed", "job-2": "running", "job-1": "running", "job-0": "ended"} {
		if byID[id].State != state {
			t.Errorf("%s stands as %q, want %q", id, byID[id].State, state)
		}
	}
}

// The live feed forgets an app's work the moment it finishes; the Monitor
// keeps it for a while, but only work with a page to open, not a peer
// borrowing the model or something that was only ever queued, and never an
// agent run, which the run registry keeps with how it ended.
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
		{ID: "run-0", Name: "helper", Run: true, Status: "completed 1m0s ago", Ended: now.Add(-time.Minute), gotoURL: "/orchestrate/?agent=h"},
	}
	if got := lastFinished(rows, 5); len(got) != 1 || got[0].ID != "run-0" || got[0].Href != runLinkPrefix+"run-0" || got[0].Label != "helper" || got[0].Goto != "/orchestrate/?agent=h" {
		t.Errorf("only the finished run, opening its own row, its agent to go to: %+v", got)
	}
	// Finished app work goes to the app's home, where the viewer may reach it.
	w := seenWork{since: now.Add(-time.Hour), ended: now.Add(-time.Minute)}
	if r := endedRow(LiveEntry{ID: "j", App: "Blogger", Path: "/blogger", Href: "/blogger/live?id=j"}, w); r.gotoURL != "/blogger/" {
		t.Errorf("an app's finished work: %+v", r)
	}
	if r := endedRow(LiveEntry{ID: "j", App: "Blogger", Path: "/blogger"}, w); r.gotoURL != "" {
		t.Errorf("an app the viewer cannot reach: %+v", r)
	}
	// An app's job with a view of its own: the dashboard opens that, and Go
	// to leaves for the app (its Goto, kept for its owner).
	job := seenWork{entry: LiveEntry{ID: "app-1", URL: taskLinkPrefix + "app-1"}, since: now.Add(-time.Hour), ended: now.Add(-time.Minute)}
	r := endedRow(LiveEntry{ID: "app-1", App: "Case prep", Path: "/apps", Href: "/apps/prep/", Goto: "/apps/prep/"}, job)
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
	if rows := ask("app-9"); len(rows) != 1 || rows[0].ID != "app-9" || rows[0].Ended.IsZero() {
		t.Errorf("the task followed: %+v", rows)
	}
	if rows := ask("nothing-here"); len(rows) != 0 {
		t.Errorf("work that is not kept: %+v", rows)
	}
}

// Someone else's work is listed with whose it is and how it is going, but
// not what it is working on: not what they asked, not a command's output.
// Nothing on it opens, traces or stops.
func TestOtherPeoplesWorkIsListedMasked(t *testing.T) {
	now := time.Now()
	entries := []LiveEntry{
		{ID: "mine", App: "Research", Path: "/research", Label: "my question", Owner: "me"},
		{ID: "run-9", App: "Paperwork helper", URL: runLinkPrefix + "run-9", Label: "draft the filing", Status: "round 3 - web_search", Detail: "latest line: case 4471", Owner: "user2", CancelURL: "/stop"},
		{ID: "q-1", App: "Research", Label: "their queued question", Owner: "user2", Queued: true},
	}
	var T MonitorApp
	rows := T.rows(signedIn(t, "/monitor/api/activity", "me"), nil, entries, nil, now)
	byID := map[string]monitorRow{}
	for _, r := range rows {
		byID[r.ID] = r
		for _, leak := range []string{"draft the filing", "case 4471", "their queued"} {
			if strings.Contains(r.Name+" "+r.Status+" "+r.Doing, leak) {
				t.Errorf("someone else's work showed %q: %+v", leak, r)
			}
		}
	}
	if r := byID["run-9"]; r.Name != "Paperwork helper" || !strings.Contains(r.Status, "round 3 - web_search") || r.Doing != "Paperwork helper - user2" || r.Cancellable || r.Run || r.Href != "" || r.You {
		t.Errorf("someone else's run: %+v", r)
	}
	if r := byID["q-1"]; r.Doing != "Research - user2" || r.Running {
		t.Errorf("someone else's queued work: %+v", r)
	}
	if r := byID["mine"]; r.Doing != "my question" || !r.You {
		t.Errorf("the viewer's own work: %+v", r)
	}
}

// A running app's row counts from when the work says it started, not from
// when the Monitor first saw it: a page opened on work already minutes in
// said it had just begun. Work that does not say counts from first seen.
func TestARunningRowCountsFromTheWorksOwnStart(t *testing.T) {
	now := time.Now()
	began := now.Add(-7 * time.Minute)
	var l workLog
	l.observe([]LiveEntry{{ID: "says", App: "Scribe", Started: began}, {ID: "quiet", App: "Notes"}}, now)
	if got := l.since("says", now); !got.Equal(began) {
		t.Errorf("work that says when it started: since %v, want %v", got, began)
	}
	if got := l.since("quiet", now); !got.Equal(now) {
		t.Errorf("work that does not say counts from first seen: %v", got)
	}
	row := liveRow(LiveEntry{ID: "says", App: "Scribe", Status: "writing section 2"}, "", began)
	if !row.Started.Equal(began) || row.Status != "running, writing section 2" {
		t.Errorf("the row carries the start and a status with no time: %+v", row)
	}
	if q := liveRow(LiveEntry{ID: "q", App: "Scribe", Queued: true}, "", began); !q.Started.IsZero() {
		t.Errorf("queued work has not started: %+v", q)
	}
}
