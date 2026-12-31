package orchestrate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appagents"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The Runs pane lists the owner's ledger as cards and Details opens the full
// record — steps, output, prompt — that only the Operator agent could read
// before. Another owner's run must be neither listed nor openable by id.
func TestConsoleRunsPaneAndDetail(t *testing.T) {
	T, _, user := newTestOrchestrate(t)
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })

	started := time.Date(2026, 9, 12, 3, 0, 0, 0, time.UTC)
	rec := RecordRun(RootDB, RunRecord{
		Owner: user, Agent: "Nightly digest", Trigger: "schedule", Task: "digest",
		Brief: "Gather what changed overnight", Status: RunOK,
		Summary: "3 changes found.", Raw: "3 changes found.\n\n- a\n- b\n- c",
		Steps:   []RunStep{{Name: "step gather", Result: "found 3"}, {Name: "machine_phase_changed", Result: "gather → report"}},
		Started: started, Ended: started.Add(42 * time.Second),
	}.AboutStanding("digest"))
	RecordRun(RootDB, RunRecord{Owner: "mallory", Agent: "Theirs", Status: RunFailed, Started: started, Ended: started})

	get := func(path string, h func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
		r := asUser(httptest.NewRequest(http.MethodGet, path, nil), user)
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}

	w := get("/api/console/runs", routed(T))
	if w.Code != http.StatusOK {
		t.Fatalf("runs: %d %s", w.Code, w.Body.String())
	}
	var rows []consoleRunRow
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want only the owner's run", rows)
	}
	row := rows[0]
	// Agent first, schedule second: this feed spans every agent, so the row
	// answers "whose" before "what fired it". The Details modal still shows
	// the two combined, because there the record is already the subject.
	if row.ID != rec.ID || row.Status != "ok" || row.Agent != "Nightly digest" || row.Task != "digest" || row.Summary != "3 changes found." {
		t.Fatalf("row = %+v", row)
	}
	if row.When == "" || row.Brief == "" {
		t.Fatalf("row missing when/brief: %+v", row)
	}
	// The list never carries the bulk: the raw output and the trace stay
	// behind Details, as the ledger's own encrypted side table intends.
	if b := w.Body.String(); strings.Contains(b, "found 3") || strings.Contains(b, "- a") {
		t.Fatalf("list leaked GetRun-only fields: %s", b)
	}

	w = get("/api/console/run-detail?id="+rec.ID, routed(T))
	var d consoleRunDetail
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d.Run != "digest → Nightly digest" || d.Duration != "42s" || len(d.Steps) != 2 {
		t.Fatalf("detail = %+v", d)
	}
	if d.Steps[0].Step != "step gather" || d.Steps[0].Result != "found 3" {
		t.Fatalf("steps = %+v", d.Steps)
	}
	if d.Output == "" || d.Output == d.Summary {
		t.Fatalf("output should carry the raw text beyond the summary: %q", d.Output)
	}

	// Mallory's run: the ledger is owner-keyed, so the id resolves nowhere.
	var theirs RunRecord
	for _, r := range ListRuns(RootDB, "mallory", RunFilter{}) {
		theirs = r
	}
	w = get("/api/console/run-detail?id="+theirs.ID, routed(T))
	if body := w.Body.String(); body != "{}\n" && body != "{}" {
		t.Fatalf("foreign run detail = %q, want empty object", body)
	}
}

// The live pill takes a run's owner to the conversation it runs in — for a
// root run that has one. A nested dispatch names a sub-session the chat page
// cannot open, and a run with no session has nothing to open.
func TestRunOwnerDestination(t *testing.T) {
	root := RunSnapshot{ID: "r1", AgentID: "agent 1", SessionID: "sess/1", Depth: 0}
	if got, want := runOwnerDestination("/orchestrate", root), "/orchestrate/?agent=agent+1&session=sess%2F1"; got != want {
		t.Errorf("root run: got %q, want %q", got, want)
	}
	if got := runOwnerDestination("/orchestrate/", root); got != "/orchestrate/?agent=agent+1&session=sess%2F1" {
		t.Errorf("a trailing slash on the prefix must not double up, got %q", got)
	}
	nested := root
	nested.Depth = 1
	if got := runOwnerDestination("/orchestrate", nested); got != "" {
		t.Errorf("a nested dispatch has no thread of its own to open, got %q", got)
	}
	// A hidden app agent's run (the Guide Curator's) has no thread the chat
	// page can open: it shows only agents its picker offers.
	appagents.RegisterAppAgent(appagents.AppAgentSpec{ID: "app-test-curator", Name: "Curator", OwningApp: "Test", Hidden: true, Prompt: "x"})
	hidden := root
	hidden.AgentID = "app-test-curator"
	if got := runOwnerDestination("/orchestrate", hidden); got != "" {
		t.Errorf("a hidden app agent's run links to a page that cannot open it: %q", got)
	}
	detached := root
	detached.SessionID = ""
	if got := runOwnerDestination("/orchestrate", detached); got != "" {
		t.Errorf("a run without a session has nothing to open, got %q", got)
	}
}

// A background task in the live surfaces. A detached call is ONE tool call
// waiting on a backend, so it never reports a round or a tool: what shows it
// is moving is how long it has run, which the entry carries as when it
// started and the page ticks. The status says what it is doing and never a
// time, which faded off the end of the sentence and went stale between
// fetches.
func TestAProgresslessRunStillShowsItIsMoving(t *testing.T) {
	app := &OrchestrateApp{}
	before := time.Now()
	task := app.runsRegistry().Create("u", "a1", "", nil).Describe("task", "Renderer", "draw the map")
	var entry LiveEntry
	for _, e := range app.liveRuns() {
		if e.ID == task.ID {
			entry = e
		}
	}
	if entry.ID == "" {
		t.Fatal("the task is not in the live feed")
	}
	if entry.Started.Before(before.Add(-time.Second)) || entry.Started.After(time.Now()) {
		t.Errorf("the entry carries when the task started, for the page to tick: %v", entry.Started)
	}
	if entry.Status != "task" {
		t.Errorf("the status says what it is doing and no time: %q", entry.Status)
	}
	for _, r := range app.Activity("u", "") {
		if r.ID != task.ID {
			continue
		}
		if !r.Started.Equal(entry.Started) || !r.Ended.IsZero() {
			t.Errorf("the activity row carries the same start and no end while it runs: %v, %v", r.Started, r.Ended)
		}
		if strings.ContainsAny(r.Activity, "0123456789") {
			t.Errorf("a running row's status carries no time: %q", r.Activity)
		}
	}
}

// From a view of a run, Go to leaves for the agent doing it: the conversation
// a chat run came from, else the agent's own page. Not a sub-agent's run, nor
// a hidden app agent's.
func TestGoToFromARunIsItsAgent(t *testing.T) {
	chat := RunSnapshot{ID: "r1", AgentID: "agent 1", SessionID: "sess/1"}
	if got := agentDestination("/orchestrate", chat); got != "/orchestrate/?agent=agent+1&session=sess%2F1" {
		t.Errorf("a chat run: %q", got)
	}
	scheduled := RunSnapshot{ID: "r2", AgentID: "agent 1"}
	if got := agentDestination("/orchestrate/", scheduled); got != "/orchestrate/?agent=agent+1" {
		t.Errorf("a run with no conversation: %q", got)
	}
	sub := scheduled
	sub.Depth = 1
	if got := agentDestination("/orchestrate", sub); got != "" {
		t.Errorf("a sub-agent's run: %q", got)
	}
	appagents.RegisterAppAgent(appagents.AppAgentSpec{ID: "app-test-goto", Name: "Hidden", OwningApp: "Test", Hidden: true, Prompt: "x"})
	hidden := scheduled
	hidden.AgentID = "app-test-goto"
	if got := agentDestination("/orchestrate", hidden); got != "" {
		t.Errorf("a hidden app agent's run: %q", got)
	}
}

// The live feed and the Monitor's run registry row both carry where Go to leaves for
// from a run: the conversation of a chat run, the agent's page otherwise.
func TestARunsLiveEntryAndRowCarryItsAgent(t *testing.T) {
	app := &OrchestrateApp{}
	chat := app.runsRegistry().Create("u", "a1", "s1", nil).Describe("chat", "Helper", "hello")
	sched := app.runsRegistry().Create("u", "a2", "", nil).Describe("scheduled", "Writer", "the morning post")
	want := map[string]string{
		chat.ID:  agentDestination(app.WebPrefix(), RunSnapshot{AgentID: "a1", SessionID: "s1"}),
		sched.ID: agentDestination(app.WebPrefix(), RunSnapshot{AgentID: "a2"}),
	}
	if want[chat.ID] == "" || want[sched.ID] == "" || want[chat.ID] == want[sched.ID] {
		t.Fatalf("destinations %v", want)
	}
	got := map[string]string{}
	for _, e := range app.liveRuns() {
		got[e.ID] = e.Goto
	}
	rows := map[string]string{}
	for _, r := range app.Activity("u", "") {
		rows[r.ID] = r.Goto
	}
	for id, to := range want {
		if got[id] != to {
			t.Errorf("live entry %s: Goto %q, want %q", id, got[id], to)
		}
		if rows[id] != to {
			t.Errorf("activity row %s: Goto %q, want %q", id, rows[id], to)
		}
	}
}

// A custom app's own agent lives only in its app: a run of it goes to the
// app, from the live feed (where its owner rejoins it, and Go to) and from
// the Monitor's run registry row. The conversation and the agent's page opened Agents
// on an agent its picker does not offer.
func TestAnAppAgentsRunGoesToItsApp(t *testing.T) {
	T, udb, user := newTestOrchestrate(t)
	brain, err := saveAgent(udb, AgentRecord{Name: "Library Brain", Owner: user, OrchestratorPrompt: "p", OwningApp: "case-lib", appEdit: "Builder"})
	if err != nil {
		t.Fatal(err)
	}
	mine, _ := saveAgent(udb, AgentRecord{Name: "Helper", Owner: user, OrchestratorPrompt: "p"})
	appRun := T.runsRegistry().Create(user, brain.ID, "s1", nil).Describe("chat", "Library Brain", "list the cases")
	ownRun := T.runsRegistry().Create(user, mine.ID, "s2", nil).Describe("chat", "Helper", "hello")
	live := map[string]LiveEntry{}
	for _, e := range T.liveRuns() {
		live[e.ID] = e
	}
	if e := live[appRun.ID]; e.Goto != "/apps/case-lib/" || e.OwnerURL != "/apps/case-lib/" {
		t.Errorf("an app agent's run in the live feed: Goto %q, OwnerURL %q", e.Goto, e.OwnerURL)
	}
	if e := live[ownRun.ID]; !strings.Contains(e.Goto, "agent="+mine.ID) {
		t.Errorf("the person's own agent still goes to its conversation: %q", e.Goto)
	}
	for _, r := range T.Activity(user, "") {
		if r.ID == appRun.ID && r.Goto != "/apps/case-lib/" {
			t.Errorf("an app agent's run in the ledger: %q", r.Goto)
		}
	}
}

// An app that runs its agent on a page of its own says where its runs live,
// and both the owner's link and Go to land there: the agents page has no such
// agent to open, and sent the owner of an app's run to the wrong app.
func TestAnAppsRunGoesToTheAppsPage(t *testing.T) {
	appagents.RegisterAppAgent(appagents.AppAgentSpec{ID: "app-test-pages", Name: "Pages", OwningApp: "Test", Hidden: true, Prompt: "x",
		RunPage: func(agentID, sessionID string) string { return "/test/?item=" + agentID + "&session=" + sessionID }})
	T := &OrchestrateApp{}
	run := RunSnapshot{ID: "r1", AgentID: "app-test-pages:p1", SessionID: "s1"}
	owner, goTo := T.runPlaces(run, map[string]string{})
	if owner != "/test/?item=app-test-pages:p1&session=s1" || goTo != owner {
		t.Errorf("an app's run: owner %q, go to %q", owner, goTo)
	}
	// A sub-agent it dispatched is listed under it, with no page of its own.
	run.Depth = 1
	if owner, goTo := T.runPlaces(run, map[string]string{}); strings.HasPrefix(owner, "/test/") || strings.HasPrefix(goTo, "/test/") {
		t.Errorf("a nested run went to the app's page: %q %q", owner, goTo)
	}
	// An agent whose app says nothing goes where it always has.
	if got := appagents.RunPageFor("app-test-curator-none", "s1"); got != "" {
		t.Errorf("an unknown agent has a page: %q", got)
	}
	appagents.RegisterAppAgent(appagents.AppAgentSpec{ID: "app-test-nopage", Name: "No page", OwningApp: "Test", Prompt: "x"})
	if got := appagents.RunPageFor("app-test-nopage:p1", "s1"); got != "" {
		t.Errorf("an app agent with no page has one: %q", got)
	}
}
