package orchestrate

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/snugforge/kvlite"
)

// curateCall is a request on one collection's curate endpoints, as user.
func curateCall(df *dispatchFixture, method, user, id string) *jsonapi.Call {
	r := httptest.NewRequest(method, "/api/collections/"+id+"/curate", nil)
	r.SetPathValue("id", id)
	return &jsonapi.Call{W: httptest.NewRecorder(), R: r, User: user, UDB: UserDB(df.app.DB, user)}
}

// curateFixture resets the running curations, so each test starts with none,
// and has a running one recount its documents often.
func curateFixture(t *testing.T) *dispatchFixture {
	t.Helper()
	df := newDispatchFixture(t, FakeTurn{Content: "done", Repeat: true})
	prevEvery := curateCountEvery
	curateCountEvery = 5 * time.Millisecond
	curations.mu.Lock()
	prevRuns := curations.runs
	curations.runs = map[string]*curateRun{}
	curations.mu.Unlock()
	t.Cleanup(func() {
		// Every run ends before the stores it reads are put back.
		curations.mu.Lock()
		running := curations.runs
		curations.runs = prevRuns
		curations.mu.Unlock()
		for _, run := range running {
			run.cancel()
			<-run.done
		}
		curateCountEvery = prevEvery
	})
	return df
}

// curateStatus is what the progress endpoint answers now.
func curateStatus(t *testing.T, df *dispatchFixture, id string) map[string]any {
	t.Helper()
	out, err := df.app.collectionCurateProgress(curateCall(df, http.MethodGet, "u", id))
	if err != nil {
		t.Fatal(err)
	}
	return out.(map[string]any)
}

// waitCurate polls the progress endpoint until ok says it is what was
// expected, or fails with the last answer.
func waitCurate(t *testing.T, df *dispatchFixture, id string, ok func(map[string]any) bool) map[string]any {
	t.Helper()
	var last map[string]any
	for i := 0; i < 400; i++ {
		if last = curateStatus(t, df, id); ok(last) {
			return last
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("curate status never got there: %v", last)
	return nil
}

// blockingSearch has the plan's searches wait for release, so a test can see
// a run while it goes.
func blockingSearch(t *testing.T) chan struct{} {
	t.Helper()
	release := make(chan struct{})
	prevSearch, prevReady := collectionWebSearch, planSearchReady
	collectionWebSearch = func(string) string { <-release; return "" }
	planSearchReady = func() bool { return true }
	t.Cleanup(func() { collectionWebSearch, planSearchReady = prevSearch, prevReady })
	return release
}

// Run now carries out the plan on a run of its own: the page sees it alive
// while it goes, a second press joins it rather than starting another, and
// once it ends the page reads how it went. With no plan it is refused saying
// what to do.
func TestRunNowRunsThePlanWithProgressAndOutcome(t *testing.T) {
	df := curateFixture(t)
	release := blockingSearch(t)
	saveCollection(df.udb, Collection{ID: "col-n", Name: "N", Owner: "u"})
	if _, err := df.app.collectionCurateStart(curateCall(df, http.MethodPost, "u", "col-n"), struct{}{}); err == nil || !strings.Contains(err.Error(), "Draft a plan") {
		t.Fatalf("a collection with no plan: %v", err)
	}

	saveCollection(df.udb, Collection{ID: "col-a", Name: "Runbooks", Owner: "u", SearchTerms: []string{"deploy runbook"}})
	items, err := df.app.collectionCurateItems(curateCall(df, http.MethodGet, "u", "col-a"))
	if err != nil || items.([]map[string]any)[0]["item"] != "Run now" || !strings.Contains(items.([]map[string]any)[0]["history"].(string), "1 search term") {
		t.Fatalf("the Run now row: %v %v", items, err)
	}
	out, err := df.app.collectionCurateStart(curateCall(df, http.MethodPost, "u", "col-a"), struct{}{})
	if err != nil || out.(map[string]any)["running"] != true {
		t.Fatalf("start: %v %v", out, err)
	}
	waitCurate(t, df, "col-a", func(s map[string]any) bool {
		p, _ := s["progress"].(string)
		return strings.Contains(p, "Running the plan")
	})
	again, _ := df.app.collectionCurateStart(curateCall(df, http.MethodPost, "u", "col-a"), struct{}{})
	if !strings.Contains(again.(map[string]any)["message"].(string), "Already running") {
		t.Errorf("a second press should join the run: %v", again)
	}
	close(release)
	end := waitCurate(t, df, "col-a", func(s map[string]any) bool { return s["outcome"] != nil })
	if o := end["outcome"].(string); !strings.HasPrefix(o, "Done in") || !strings.Contains(o, "0 documents added") {
		t.Errorf("outcome %q", o)
	}
}

// Stop ends the run and says so.
func TestRunNowStops(t *testing.T) {
	df := curateFixture(t)
	release := blockingSearch(t)
	saveCollection(df.udb, Collection{ID: "col-s", Name: "S", Owner: "u", SearchTerms: []string{"one", "two"}})
	if _, err := df.app.collectionCurateStart(curateCall(df, http.MethodPost, "u", "col-s"), struct{}{}); err != nil {
		t.Fatal(err)
	}
	waitCurate(t, df, "col-s", func(s map[string]any) bool { return s["progress"] != nil })
	if _, err := df.app.collectionCurateStop(curateCall(df, http.MethodPost, "u", "col-s"), struct{}{}); err != nil {
		t.Fatal(err)
	}
	close(release)
	end := waitCurate(t, df, "col-s", func(s map[string]any) bool { return s["outcome"] != nil })
	if o := end["outcome"].(string); !strings.HasPrefix(o, "Stopped") {
		t.Errorf("outcome %q", o)
	}
}

// Only the collection's owner runs its plan: somebody it is shared with is
// refused before anything starts, and their copy of the record leaves out its
// schedule.
func TestRunNowIsTheOwners(t *testing.T) {
	df := curateFixture(t)
	release := blockingSearch(t)
	close(release)
	df.app.DB.Set(AuthTable, "user:bob", AuthUser{Username: "bob"})
	// Saved where a share resolves from too: the collections bucket, which in
	// a running server is the app's own store and in this fixture is not.
	shared := Collection{ID: "col-c", Name: "C", Owner: "u", AllowedUsers: []string{"bob"}, SearchTerms: []string{"x"}}
	saveCollection(df.udb, shared)
	saveCollection(UserDB(CollectionsDB(), "u"), shared)
	if _, ok := loadCollection(UserDB(df.app.DB, "bob"), "bob", "col-c"); !ok {
		t.Fatal("setup: the collection is not shared with bob")
	}
	if _, err := df.app.collectionCurateStart(curateCall(df, http.MethodPost, "bob", "col-c"), struct{}{}); err == nil {
		t.Error("someone the collection is shared with started its plan")
	}
	if _, err := df.app.collectionCurateItems(curateCall(df, http.MethodGet, "bob", "col-c")); err == nil {
		t.Error("someone the collection is shared with was offered Run now")
	}
	if rec, err := df.app.collectionGet(curateCall(df, http.MethodGet, "u", "col-c")); err != nil || rec.(map[string]any)["auto_curation"] != "never" {
		t.Errorf("the owner's record does not say its schedule: %v %v", rec, err)
	}
	if rec, err := df.app.collectionGet(curateCall(df, http.MethodGet, "bob", "col-c")); err != nil || rec.(map[string]any)["auto_curation"] != "" {
		t.Errorf("a reader's record carries the owner's schedule: %v %v", rec, err)
	}
	if _, ok := curations.get("col-c"); ok {
		t.Error("a run started for a non-owner")
	}
}

// Times on the page read as words: a limit in minutes, an elapsed run in
// seconds, then minutes and seconds.
func TestCurateTimesReadAsWords(t *testing.T) {
	for d, want := range map[time.Duration]string{
		10 * time.Minute: "10 minutes",
		time.Minute:      "1 minute",
		90 * time.Second: "1m 30s",
	} {
		if got := curateLimit(d); got != want {
			t.Errorf("curateLimit(%s) = %q, want %q", d, got, want)
		}
	}
	if got := curateElapsed(41 * time.Second); got != "41s" {
		t.Errorf("curateElapsed(41s) = %q", got)
	}
}


// activityRow is the row of user's running work whose surface is kind and
// whose name has name in it, and whether there is one.
func activityRow(app *OrchestrateApp, user, kind, name string) (ActivityRow, bool) {
	for _, r := range app.Activity(user, "") {
		if strings.HasPrefix(r.Surface, kind) && strings.Contains(r.Agent, name) {
			return r, true
		}
	}
	return ActivityRow{}, false
}

// A curation is listed with the rest of the running work while it goes
// (the Monitor, the live pill), under the collection's name, or its app's
// for an app's collection; Stop there ends it as Stop on its page does, and
// the page says it was stopped.
func TestACurationIsListedWithTheRunningWork(t *testing.T) {
	df := curateFixture(t)
	prevHost := agenthost.Get()
	agenthost.Register(df.app)
	t.Cleanup(func() { agenthost.Register(prevHost) })
	release := blockingSearch(t)
	saveCollection(df.udb, Collection{ID: "col-r", Name: "Runbooks", Owner: "u", SearchTerms: []string{"one", "two"}})
	if _, err := df.app.collectionCurateStart(curateCall(df, http.MethodPost, "u", "col-r"), struct{}{}); err != nil {
		t.Fatal(err)
	}
	waitCurate(t, df, "col-r", func(s map[string]any) bool { return s["progress"] != nil })
	row, ok := activityRow(df.app, "u", "curation", "Knowledge: Runbooks")
	if !ok || !row.Running || !row.Cancellable || row.Brief == "" || row.State != RunStatusRunning {
		t.Fatalf("the running curation is not listed with the running work: %v %+v (rows %+v)", ok, row, df.app.Activity("u", ""))
	}
	// With how far it has got, as its page says it.
	said := ""
	for i := 0; i < 200 && said == ""; i++ {
		for _, s := range df.app.runsRegistry().Activity("u") {
			if s.ID == row.ID {
				said = s.Detail
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if said == "" {
		t.Error("the listed curation does not say how far it has got")
	}
	if !df.app.runsRegistry().Get(row.ID).Cancel() {
		t.Fatal("the listed curation could not be stopped")
	}
	close(release)
	end := waitCurate(t, df, "col-r", func(s map[string]any) bool { return s["outcome"] != nil })
	if o := end["outcome"].(string); !strings.HasPrefix(o, "Stopped") {
		t.Errorf("a curation stopped from the running list: %q", o)
	}
	for i := 0; i < 200; i++ {
		if row, _ = activityRow(df.app, "u", "curation", "Runbooks"); !row.Running {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if row.Running || !strings.HasPrefix(row.Activity, RunStatusCanceled) {
		t.Errorf("the ended curation's row: %+v", row)
	}

	SaveAppSpec(AppSpec{Owner: "u", Slug: "desk", Name: "Desk", Sections: []byte(`[{"id":"page","kind":"html","html":"<p>x</p>"}]`)})
	if got := curationRunName(Collection{Owner: "u", Name: "Manual", OwningApp: "desk"}); got != "Desk (app)" {
		t.Errorf("an app's collection's curation is listed as %q", got)
	}
}

// withActivityLog gives a test an activity log of its own.
func withActivityLog(t *testing.T) {
	t.Helper()
	adb := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prev })
}

// historyLines is a collection's History as "who: what", newest first.
func historyLines(id string) []string {
	var out []string
	for _, e := range activity.ListSubject(AuthDB(), collectionSubject(id), 0) {
		out = append(out, historyWho(e, "")+": "+e.Detail)
	}
	return out
}

// waitHistory waits for id's History, as its owner reads it, to hold n rows.
func waitHistory(t *testing.T, df *dispatchFixture, id string, n int) []map[string]any {
	t.Helper()
	var rows []map[string]any
	for i := 0; i < 400; i++ {
		out, err := df.app.collectionHistory(curateCall(df, http.MethodGet, "u", id))
		if err != nil {
			t.Fatal(err)
		}
		if rows = out.([]map[string]any); len(rows) >= n {
			return rows
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("History never reached %d rows: %v", n, rows)
	return nil
}

// A plan run leaves a line in the collection's History with how it ended:
// Run now as the person who pressed it, a scheduled refresh as itself. Only
// whoever may run the plan reads it.
func TestARunLeavesALineInTheCollectionsHistory(t *testing.T) {
	df := curateFixture(t)
	close(blockingSearch(t))
	withActivityLog(t)
	// Shared with bob, as a reader: he reaches it, but may not run its plan.
	col := Collection{ID: "col-h", Name: "H", Owner: "u", SearchTerms: []string{"x"}, AllowedUsers: []string{"bob"}}
	saveCollection(df.udb, col)
	saveCollection(UserDB(CollectionsDB(), "u"), col)
	if _, err := df.app.collectionCurateStart(curateCall(df, http.MethodPost, "u", "col-h"), struct{}{}); err != nil {
		t.Fatal(err)
	}
	rows := waitHistory(t, df, "col-h", 1)
	if rows[0]["who"] != "You" || !strings.HasPrefix(rows[0]["what"].(string), "Ran the plan: Done in") {
		t.Errorf("Run now's line: %v", rows[0])
	}
	if at, err := time.Parse(time.RFC3339, rows[0]["at"].(string)); err != nil || time.Since(at) > time.Minute {
		t.Errorf("when: %v %v", rows[0]["at"], err)
	}

	c, _ := loadCollection(df.udb, "u", "col-h")
	if _, started, err := df.app.startCuration(c, "u", "Refreshing", "Scheduled refresh"); err != nil || !started {
		t.Fatalf("refresh: %v %v", started, err)
	}
	rows = waitHistory(t, df, "col-h", 2)
	if rows[0]["who"] != "Scheduled refresh" || !strings.HasPrefix(rows[0]["what"].(string), "Refreshed: Done in") {
		t.Errorf("the refresh's line: %v", rows[0])
	}

	df.app.DB.Set(AuthTable, "user:bob", AuthUser{Username: "bob"})
	if _, ok := loadCollection(UserDB(df.app.DB, "bob"), "bob", "col-h"); !ok {
		t.Fatal("setup: the collection is not shared with bob")
	}
	if _, err := df.app.collectionHistory(curateCall(df, http.MethodGet, "bob", "col-h")); err == nil {
		t.Error("someone who cannot run the plan read its History")
	}
}

// An agent's adds, replaces and removes each leave a line under its name.
func TestAnAgentsChangesAreInTheCollectionsHistory(t *testing.T) {
	store := stewardStores(t)
	withActivityLog(t)
	udb := store("alice")
	saveCollection(udb, Collection{ID: "col-a", Name: "Runbooks", Owner: "alice"})
	wren, err := saveAgent(udb, AgentRecord{Name: "Wren", Owner: "alice", OrchestratorPrompt: "keeps runbooks"})
	if err != nil {
		t.Fatal(err)
	}
	gt := collectionsListTool().(*GroupedTool)
	add, _ := gt.Action("add_text")
	remove, _ := gt.Action("remove_doc")
	sess := &ToolSession{Username: "alice", DB: udb, AgentID: wren.ID}
	text := strings.Repeat("Restart the service, then check the queue drains. ", 8)
	if _, err := add.Handler(map[string]any{"id": "col-a", "title": "Deploy", "text": text}, sess); err != nil {
		t.Fatal(err)
	}
	if _, err := add.Handler(map[string]any{"id": "col-a", "title": "Deploy", "text": text + " Then tell the team."}, sess); err != nil {
		t.Fatal(err)
	}
	var docID string
	for _, ch := range ChunksWhere(VectorDB, func(x EmbeddedChunk) bool { return x.Source == collectionSource("col-a") }) {
		if ch.Reason != RetireSuperseded {
			docID = ch.ReportID
		}
	}
	if _, err := remove.Handler(map[string]any{"id": "col-a", "doc_id": docID}, &ToolSession{Username: "alice", DB: udb}); err != nil {
		t.Fatal(err)
	}
	// A file from the agent's workspace.
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "rota.md"), []byte("# Rota\n\n"+text), 0o600); err != nil {
		t.Fatal(err)
	}
	addFile, _ := gt.Action("add_file")
	if _, err := addFile.Handler(map[string]any{"id": "col-a", "path": "rota.md", "title": "Rota"}, &ToolSession{Username: "alice", DB: udb, AgentID: wren.ID, WorkspaceDir: ws}); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(historyLines("col-a"), "\n")
	want := strings.Join([]string{
		`Agent Wren: Added "Rota".`,
		`An agent: Removed "Deploy".`,
		`Agent Wren: Replaced "Deploy"; the version it replaced is kept as its older version.`,
		`Agent Wren: Added "Deploy".`,
	}, "\n")
	if got != want {
		t.Errorf("History:\n%s\nwant:\n%s", got, want)
	}
}

// The words History uses.
func TestHistorysWords(t *testing.T) {
	if got := heldExpiredLine([]string{"A", "", "C", "D", "E"}, 7); got != `5 held pages expired after 7 days unanswered: "A", "C" and 2 more.` {
		t.Errorf("many: %q", got)
	}
	if got := heldExpiredLine([]string{"Only"}, 3); got != `1 held page expired after 3 days unanswered: "Only".` {
		t.Errorf("one: %q", got)
	}
	if got := heldExpiredLine([]string{""}, 7); got != "1 held page expired after 7 days unanswered." {
		t.Errorf("untitled: %q", got)
	}
	for _, c := range []struct {
		e    activity.Event
		want string
	}{
		{activity.Event{User: "alice", Auto: "Scheduled refresh"}, "Scheduled refresh"},
		{activity.Event{User: "alice"}, "You"},
		{activity.Event{User: "bob"}, "bob"},
		{activity.Event{}, "gohort"},
	} {
		if got := historyWho(c.e, "alice"); got != c.want {
			t.Errorf("historyWho(%+v) = %q, want %q", c.e, got, c.want)
		}
	}
}

// A keeper's adds through the collection's own tool are in History too.
func TestAKeepersAddsAreInTheCollectionsHistory(t *testing.T) {
	store := stewardStores(t)
	withActivityLog(t)
	udb := store("user1")
	col := Collection{ID: "col-k", Name: "Notes", Owner: "user1", Submitters: map[string]string{"agent-7": trustAlways}}
	saveCollection(udb, col)
	gt := (&OrchestrateApp{}).submitTool([]Collection{col}, "agent-7").(*GroupedTool)
	add, ok := gt.Action("add_text")
	if !ok {
		t.Fatal("the keeper cannot add text")
	}
	text := strings.Repeat("The on-call rota changes every Monday at nine. ", 8)
	if _, err := add.Handler(map[string]any{"id": "col-k", "title": "Rota", "text": text}, &ToolSession{Username: "user1", DB: udb}); err != nil {
		t.Fatal(err)
	}
	if got := historyLines("col-k"); len(got) != 1 || got[0] != `An agent: Added "Rota".` {
		t.Errorf("History: %q", got)
	}
}
