package orchestrate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

func backdateDone(kind, owner, id string, ago time.Duration) {
	RootDB.Set(doneSinceTable, parkedKey(kind, owner, id), time.Now().Add(-ago))
}

// What counts as finished: a goal met, an end reached, a fire allowance spent.
// Paused by a person, gone quiet, or broken is not finished.
func TestWhatCountsAsDone(t *testing.T) {
	for _, c := range []struct {
		sa   StandingAgent
		want bool
	}{
		{StandingAgent{Paused: true, StopCause: StoppedByMet}, true},
		{StandingAgent{Paused: true, StopCause: StoppedByEnd}, true},
		{StandingAgent{Paused: true, StopCause: StoppedByOwner}, false},
		{StandingAgent{Paused: true}, false},
		{StandingAgent{StopCause: StoppedByMet}, false},
		{StandingAgent{Paused: true, StopCause: StoppedByMet, Broken: true}, false},
	} {
		if got := standingDone(c.sa); got != c.want {
			t.Errorf("standingDone(%+v) = %v", c.sa, got)
		}
	}
	for _, c := range []struct {
		m    EventMonitor
		want bool
	}{
		{EventMonitor{Paused: true, StopReason: MonitorStopMet}, true},
		{EventMonitor{Paused: true, StopReason: MonitorStopFinished}, true},
		{EventMonitor{Paused: true, StopReason: MonitorStopOwner}, false},
		{EventMonitor{Paused: true, StopReason: MonitorStopIdle}, false},
		{EventMonitor{StopReason: MonitorStopMet}, false},
		{EventMonitor{Paused: true, StopReason: MonitorStopMet, Broken: true}, false},
	} {
		if got := monitorDone(c.m); got != c.want {
			t.Errorf("monitorDone(%+v) = %v", c.m, got)
		}
	}
}

// A finished schedule is removed 30 days after it finished, unless kept; one
// that finished recently stays and says when it goes; one running again
// forgets when it finished.
func TestFinishedSchedulesAreCleanedUpUnlessKept(t *testing.T) {
	parkedTestSetup(t)
	for _, n := range []string{"old", "kept", "recent", "paused"} {
		SaveEventMonitor(RootDB, EventMonitor{Owner: "u", Name: n, Kind: EventKindWebhook, Paused: true, StopReason: MonitorStopMet})
	}
	paused, _ := GetEventMonitor(RootDB, "u", "paused")
	paused.StopReason = MonitorStopOwner
	SaveEventMonitor(RootDB, paused)
	SaveStandingAgent(RootDB, StandingAgent{Owner: "u", Name: "agent-old", AgentID: "a", Mission: "m", IntervalSeconds: 3600, Paused: true, StopCause: StoppedByEnd})
	for _, n := range []string{"old", "kept", "paused"} {
		backdateDone(schedKindMonitor, "u", n, doneExpiry+time.Hour)
	}
	backdateDone(schedKindStanding, "u", "agent-old", doneExpiry+time.Hour)
	setDoneKept(schedKindMonitor, "u", "kept", true)

	if n := sweepDoneSchedules([]string{"u"}); n != 2 {
		t.Fatalf("swept %d, want 2", n)
	}
	if _, ok := GetEventMonitor(RootDB, "u", "old"); ok {
		t.Error("a monitor finished past the expiry was not removed")
	}
	if _, ok := GetStandingAgent(RootDB, "u", "agent-old"); ok {
		t.Error("a scheduled agent finished past the expiry was not removed")
	}
	for _, n := range []string{"kept", "recent", "paused"} {
		if _, ok := GetEventMonitor(RootDB, "u", n); !ok {
			t.Errorf("%s was removed", n)
		}
	}
	var at time.Time
	if RootDB.Get(doneSinceTable, parkedKey(schedKindMonitor, "u", "paused"), &at) {
		t.Error("a schedule a person paused kept a finished time")
	}
	if note := doneStateNote(schedKindMonitor, "u", "recent"); !strings.Contains(note, "unless kept") {
		t.Errorf("a recent one's note: %q", note)
	}
	if note := doneStateNote(schedKindMonitor, "u", "kept"); note != " (kept)" {
		t.Errorf("a kept one's note: %q", note)
	}
}

// On the Scheduler a finished schedule is filed under Done, with Keep; Keep
// holds it past the cleanup and offers its undo; a running one cannot be kept.
func TestTheSchedulerFilesFinishedOnesUnderDone(t *testing.T) {
	parkedTestSetup(t)
	SaveEventMonitor(RootDB, EventMonitor{Owner: "u", Name: "merged", Kind: EventKindWebhook, Paused: true, StopReason: MonitorStopMet})
	SaveEventMonitor(RootDB, EventMonitor{Owner: "u", Name: "watching", Kind: EventKindWebhook})
	rowsFor := func() map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, r := range consoleMonitorRows("u", "") {
			out[r.Name] = schedulerRow(r, schedSectionMonitors, schedKindMonitor)
		}
		return out
	}
	rows := rowsFor()
	if rows["merged"]["_section"] != schedSectionDone || rows["merged"]["_keep"] != true {
		t.Fatalf("a finished monitor's row: %+v", rows["merged"])
	}
	if !strings.Contains(rows["merged"]["state"].(string), "unless kept") {
		t.Errorf("the row does not say when it goes: %v", rows["merged"]["state"])
	}
	if rows["watching"]["_section"] != schedSectionMonitors || rows["watching"]["_keep"] == true {
		t.Errorf("a running monitor was filed as done: %+v", rows["watching"])
	}

	T := &OrchestrateApp{}
	keep := func(path, id string) int {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", path+"?id="+id, nil)
		_, err := T.handleConsoleScheduleKeep(&jsonapi.Call{W: w, R: r, User: "u"}, struct{}{})
		if err != nil {
			return http.StatusNotFound
		}
		return http.StatusNoContent
	}
	if code := keep("/api/console/scheduler/keep", "monitor:watching"); code != http.StatusNotFound {
		t.Error("a running monitor was kept")
	}
	if code := keep("/api/console/scheduler/keep", "monitor:merged"); code != http.StatusNoContent || !doneKept(schedKindMonitor, "u", "merged") {
		t.Fatal("Keep did not keep it")
	}
	if rows := rowsFor(); rows["merged"]["_unkeep"] != true || !strings.Contains(rows["merged"]["state"].(string), "(kept)") {
		t.Errorf("a kept row: %+v", rows["merged"])
	}
	keep("/api/console/scheduler/unkeep", "monitor:merged")
	if doneKept(schedKindMonitor, "u", "merged") {
		t.Error("Don't keep did not let it go")
	}
}

// A recurring task that finishes is deleted, so its note is what lists it
// under Completed: kept on Keep, gone on Remove, and swept past the expiry.
func TestAFinishedRecurringTaskIsListedUnderCompleted(t *testing.T) {
	parkedTestSetup(t)
	p := orchUpdatePayload{Username: "u", AgentID: "a1", SessionID: "s1", CreatedAt: "2026-12-01T00:00:00Z",
		Prompt: "Check whether the package shipped\nand say so.", IntervalSeconds: 3600}
	noteRecurringFinished(p, "✓ finished: it shipped on Tuesday")
	other := p
	other.AgentID, other.SessionID = "a2", "s2"
	noteRecurringFinished(other, "ended: reached its 5-fire cap (max_fires)")

	rows := finishedRecurringRows("u", "a1")
	if len(rows) != 1 {
		t.Fatalf("want a1's one finished task, have %d", len(rows))
	}
	r := rows[0]
	if r["_section"] != schedSectionDone || r["_kind"] != schedKindRecurring || r["name"] != "Check whether the package shipped" ||
		!strings.Contains(r["state"].(string), "it shipped on Tuesday") || r["_finished"] != true {
		t.Errorf("the Completed row: %+v", r)
	}
	if n := len(finishedRecurringRows("u", "")); n != 2 {
		t.Errorf("the fleet view lists %d finished tasks, want 2", n)
	}
	if n := len(finishedRecurringRows("someone-else", "")); n != 0 {
		t.Errorf("another person sees %d of u's finished tasks", n)
	}

	T := &OrchestrateApp{}
	call := func(method, path, id string) error {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path+"?id="+id, nil)
		c := &jsonapi.Call{W: w, R: req, User: "u"}
		if strings.HasSuffix(path, "/remove") {
			_, err := T.handleConsoleFinishedRemove(c, struct{}{})
			return err
		}
		_, err := T.handleConsoleScheduleKeep(c, struct{}{})
		return err
	}
	ref := r["_ref"].(string)
	if err := call("POST", "/api/console/scheduler/keep", ref); err != nil || !doneKept(schedKindRecurring, "u", r["_uid"].(string)) {
		t.Fatalf("Keep did not keep a finished task: %v", err)
	}
	// Kept, it outlives the expiry; the other one does not.
	for _, k := range RootDB.Keys(recurringFinishedTable) {
		var f finishedRecurring
		RootDB.Get(recurringFinishedTable, k, &f)
		f.Ended = time.Now().Add(-doneExpiry - time.Hour)
		RootDB.Set(recurringFinishedTable, k, f)
	}
	sweepDoneSchedules([]string{"u"})
	if left := finishedRecurringRows("u", ""); len(left) != 1 || left[0]["_agent"] != "a1" {
		t.Fatalf("after the sweep: %+v", left)
	}
	if err := call("DELETE", "/api/console/scheduler/finished/remove", ref); err != nil {
		t.Fatal(err)
	}
	if left := finishedRecurringRows("u", ""); len(left) != 0 {
		t.Errorf("Remove left %d row(s)", len(left))
	}
	if err := call("DELETE", "/api/console/scheduler/finished/remove", ref); err == nil {
		t.Error("removing a note that is gone was accepted")
	}
}

// A finished task's note keeps the task, so its Completed row can be edited
// and put back on its schedule: counted from zero, under the same uid, and
// gone from Completed. A note kept before that, a background job's result
// and another person's task cannot be restarted, and an end date already past
// is refused with the note left in place.
func TestAFinishedTaskCanBeEditedAndRestarted(t *testing.T) {
	app, _ := familyFixture(t)
	PreInitScheduler()
	call := func(method, url, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		w := httptest.NewRecorder()
		routed(app)(w, asUser(r, "alice"))
		return w
	}
	p := orchUpdatePayload{UID: "t-build", Username: "alice", AgentID: "a-writer", SessionID: cortexSessionID("a-writer"),
		Prompt: "Check the build", IntervalSeconds: 3600, FireCount: 5, MaxFires: 5, WorkedSeconds: 600,
		Attempts: []ObjectiveAttempt{{Reason: "not yet"}}, LinkGroup: "g-morning", CreatedAt: "2026-12-01T00:00:00Z"}
	noteRecurringFinished(p, "ended: reached its 5-fire cap (max_fires)")
	wake := p
	wake.UID, wake.Prompt = "t-wake", "The job finished. "+taskWakeMarker
	noteRecurringFinished(wake, "✓ finished: delivered")
	RootDB.Set(recurringFinishedTable, parkedKey(schedKindRecurring, "alice", "t-old"),
		finishedRecurring{Owner: "alice", AgentID: "a-writer", UID: "t-old", Label: "old", Ended: time.Now()})

	restart := map[string]bool{}
	for _, r := range finishedRecurringRows("alice", "") {
		restart[r["_uid"].(string)] = r["_restart"] == true
	}
	if !restart["t-build"] || restart["t-wake"] || restart["t-old"] {
		t.Errorf("which can be restarted: %v", restart)
	}

	w := call("GET", "/api/console/recurring/finished/get?id=t-build", "")
	var v struct {
		Prompt string `json:"prompt"`
		Why    string `json:"why"`
		Linked bool   `json:"linked"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.Prompt != "Check the build" || !strings.Contains(v.Why, "5-fire cap") || v.Linked {
		t.Fatalf("the restart dialog got %d %+v %v", w.Code, v, err)
	}
	for _, id := range []string{"t-wake", "t-old"} {
		if w := call("GET", "/api/console/recurring/finished/get?id="+id, ""); w.Code != http.StatusNotFound {
			t.Errorf("opened %s: %d", id, w.Code)
		}
		if w := call("POST", "/api/console/recurring/finished/restart?id="+id, `{"timing":{"how":"every","every_seconds":3600}}`); w.Code != http.StatusNotFound {
			t.Errorf("restarted %s: %d", id, w.Code)
		}
	}
	// The route signs in as alice (asUser), so another person is asked of
	// the lookup both handlers go through. Their note key is their own, and
	// a task copied under it that names someone else is refused too.
	if _, ok := finishedTaskFor("bob", "t-build"); ok {
		t.Error("bob found alice's finished task")
	}
	stray := p
	stray.UID = "t-stray"
	RootDB.Set(recurringFinishedTable, parkedKey(schedKindRecurring, "bob", "t-stray"),
		finishedRecurring{Owner: "bob", UID: "t-stray", Payload: &stray, Ended: time.Now()})
	if _, ok := finishedTaskFor("bob", "t-stray"); ok {
		t.Error("bob can restart a task that runs as alice")
	}

	// Its last day already past: refused, and it stays under Completed.
	past := time.Now().AddDate(0, 0, -2).In(UserLocation("alice")).Format("2006-01-02")
	if w := call("POST", "/api/console/recurring/finished/restart?id=t-build",
		`{"prompt":"Check the build","timing":{"how":"every","every_seconds":3600},"until":{"stop_on":"`+past+`","max_runs":10}}`); w.Code != http.StatusBadRequest {
		t.Errorf("a restart ending in the past: %d %s", w.Code, w.Body.String())
	}
	if _, ok := finishedTaskFor("alice", "t-build"); !ok {
		t.Fatal("a refused restart took the note away")
	}

	if w := call("POST", "/api/console/recurring/finished/restart?id=recurring:t-build",
		`{"prompt":"Check the build twice","timing":{"how":"every","every_seconds":3600},"until":{"max_runs":10}}`); w.Code >= 300 {
		t.Fatalf("restart: %d %s", w.Code, w.Body.String())
	}
	var back *orchUpdatePayload
	for _, rt := range listAgentRecurringTasks("alice", "") {
		if recurringTaskUID(rt.Payload) == "t-build" {
			p := rt.Payload
			back = &p
		}
	}
	if back == nil {
		t.Fatal("the restarted task is not on the schedule")
	}
	if back.Prompt != "Check the build twice" || back.FireCount != 0 || back.MaxFires != 10 || back.WorkedSeconds != 0 ||
		len(back.Attempts) != 0 || back.LinkGroup != "" || back.CreatedAt != p.CreatedAt {
		t.Errorf("the restarted task: %+v", *back)
	}
	if _, ok := finishedTaskFor("alice", "t-build"); ok {
		t.Error("the restarted task is still under Completed")
	}
	if w := call("POST", "/api/console/recurring/finished/restart?id=t-build", `{"timing":{"how":"every","every_seconds":3600}}`); w.Code != http.StatusNotFound {
		t.Errorf("restarted twice: %d", w.Code)
	}
}

// A finished task whose note predates the copy is rebuilt from the run ledger:
// the brief its last run at or before the end carried, under its name and its
// agent. Its timing is gone, so the dialog says so and shows what it was. One
// with no run left to rebuild from stays Keep and Remove.
func TestAFinishedTaskWithNoCopyIsRebuiltFromItsRuns(t *testing.T) {
	app, _ := familyFixture(t)
	PreInitScheduler()
	call := func(method, url, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		w := httptest.NewRecorder()
		routed(app)(w, asUser(r, "alice"))
		return w
	}
	ended := time.Now().Add(-time.Hour)
	note := func(uid, task string) {
		RootDB.Set(recurringFinishedTable, parkedKey(schedKindRecurring, "alice", uid), finishedRecurring{
			Owner: "alice", AgentID: "a-writer", UID: uid, Label: "Run an engagement cycle.", Task: task,
			Cadence: "at random, every 30-60 minutes between 08:30 and 19:30", Why: "ended by its run: wrong call", Ended: ended})
	}
	note("t-legacy", "Random engagement")
	note("t-gone", "Nothing ran it")
	run := func(agent, task, brief string, at time.Time) {
		RecordRun(RootDB, RunRecord{Owner: "alice", Agent: "Writer", Task: task, Trigger: "schedule", Brief: brief,
			Status: RunOK, Started: at, Ended: at}.AboutAgent(agent))
	}
	const brief = "Run an engagement cycle.\nReply to two posts."
	run("a-writer", "Random engagement", "an older version", ended.Add(-3*time.Hour))
	run("a-writer", "Random engagement", brief, ended.Add(-30*time.Second))
	run("a-writer", "Random engagement", "a later task of the same name", ended.Add(time.Hour))
	run("a-critic", "Random engagement", "another agent's", ended.Add(-10*time.Second))
	run("a-writer", "Another task", "another task's", ended.Add(-5*time.Second))
	run("a-writer", "Random engagement", "A job finished. "+taskWakeMarker, ended.Add(-2*time.Second))

	restart := map[string]bool{}
	for _, r := range finishedRecurringRows("alice", "") {
		restart[r["_uid"].(string)] = r["_restart"] == true
	}
	if !restart["t-legacy"] || restart["t-gone"] {
		t.Errorf("which can be restarted: %v", restart)
	}

	w := call("GET", "/api/console/recurring/finished/get?id=t-legacy", "")
	var v struct {
		Name       string `json:"name"`
		Prompt     string `json:"prompt"`
		TimingLost bool   `json:"timing_lost"`
		Cadence    string `json:"cadence"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.Prompt != brief || v.Name != "Random engagement" || !v.TimingLost ||
		!strings.Contains(v.Cadence, "30-60 minutes") {
		t.Fatalf("the restart dialog got %d %+v %v", w.Code, v, err)
	}
	if w := call("GET", "/api/console/recurring/finished/get?id=t-gone", ""); w.Code != http.StatusNotFound {
		t.Errorf("a task with nothing to rebuild from opened: %d", w.Code)
	}

	if w := call("POST", "/api/console/recurring/finished/restart?id=t-legacy",
		`{"prompt":"`+strings.ReplaceAll(brief, "\n", `\n`)+`","name":"Random engagement","timing":{"how":"every","every_seconds":3600}}`); w.Code >= 300 {
		t.Fatalf("restart: %d %s", w.Code, w.Body.String())
	}
	var back *orchUpdatePayload
	for _, rt := range listAgentRecurringTasks("alice", "") {
		if recurringTaskUID(rt.Payload) == "t-legacy" {
			p := rt.Payload
			back = &p
		}
	}
	if back == nil || back.Prompt != brief || back.Name != "Random engagement" || back.AgentID != "a-writer" || back.SessionID != cortexSessionID("a-writer") {
		t.Fatalf("the restarted task: %+v", back)
	}

	// A task with no name of its own is labelled by its brief's first line,
	// and rebuilt without one.
	if p := rebuiltTask("alice", finishedRecurring{UID: "u", AgentID: "a-writer", Task: "Run an engagement cycle."}, brief); p.Name != "" {
		t.Errorf("a derived label came back as a name: %q", p.Name)
	}
}
