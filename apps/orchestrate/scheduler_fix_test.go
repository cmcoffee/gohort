package orchestrate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/assist"
	"github.com/cmcoffee/gohort/core/timing"
)

// schedFixApp is the app schedFixRoutes made, for a signed-out request.
var schedFixApp *OrchestrateApp

// schedFixRoutes is the test app's routes, as user.
func schedFixRoutes(t *testing.T) func(user, method, path, body string) (int, string) {
	t.Helper()
	app, _, _ := newTestOrchestrate(t)
	schedFixApp = app
	pinRootDB(t)
	PreInitScheduler()
	// asUser always signs in as alice, so anyone else gets a session of
	// their own here: a test of who may reach a schedule has to send them.
	sessions := map[string]string{"alice": token}
	return func(user, method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if _, ok := sessions[user]; !ok {
			AuthDB().Set(AuthTable, "user:"+user, AuthUser{Username: user})
			sessions[user] = AuthCreateSession(AuthDB(), user)
		}
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: sessions[user]})
		w := httptest.NewRecorder()
		routed(app)(w, r)
		return w.Code, strings.TrimSpace(w.Body.String())
	}
}

// A parked recurring task's Fix: the window names why it is in trouble, its
// form holds what the task does, and saving changes those words and nothing
// about when it runs. The task is found by its lasting uid, so a second save
// works though the first rescheduled it under a new task id.
func TestFixingARecurringTaskChangesItsWordsNotItsTiming(t *testing.T) {
	do := schedFixRoutes(t)
	if _, err := ScheduleOrchestrateUpdate(RecurringSpec{SessionID: "s1", AgentID: "gone", Username: "alice",
		Prompt: "gather the news", Name: "gather", Pattern: RecurringFixed, IntervalSeconds: 7200}); err != nil {
		t.Fatal(err)
	}
	// Found by its words: the scheduler is shared, and another test's task
	// may be listed first.
	mine := func() recurringTaskRow {
		for _, x := range listAgentRecurringTasks("alice", "") {
			if x.Payload.Prompt == "gather the news" {
				return x
			}
		}
		t.Fatal("the task is not scheduled")
		return recurringTaskRow{}
	}
	rt := mine()
	UnscheduleTask(rt.TaskID)
	parkRecurringBroken(rt.Payload, "its agent was deleted")
	rt = mine()
	every := func(p orchUpdatePayload) int { return max(p.IntervalSeconds, p.Timing.EverySeconds) }

	code, body := do("alice", "GET", "/api/console/scheduler/fix-panel?kind=recurring&id="+rt.TaskID, "")
	if code != 200 {
		t.Fatalf("panel: %d %s", code, body)
	}
	var panel struct {
		Title, Subtitle string
		Panel           struct {
			URL  string `json:"url"`
			Work struct {
				Source  string `json:"source"`
				PostURL string `json:"post_url"`
			} `json:"work"`
		} `json:"panel"`
	}
	if err := json.Unmarshal([]byte(body), &panel); err != nil {
		t.Fatalf("panel json: %v\n%s", err, body)
	}
	uid := recurringTaskUID(rt.Payload)
	if !strings.Contains(panel.Subtitle, "its agent was deleted") || !strings.Contains(panel.Panel.URL, "id="+uid) || !strings.Contains(panel.Panel.Work.Source, "id="+uid) {
		t.Fatalf("the window should name the trouble and the task by its uid: %s", body)
	}
	if code, got := do("alice", "GET", "/"+panel.Panel.Work.Source, ""); code != 200 || !strings.Contains(got, `"prompt":"gather the news"`) || strings.Contains(got, "timing") {
		t.Fatalf("form: %d %s", code, got)
	}
	for i, words := range []string{"gather the news from two sources", "gather the news from three sources"} {
		if code, got := do("alice", "POST", "/"+panel.Panel.Work.PostURL, `{"name":"gather","prompt":"`+words+`"}`); code >= 300 {
			t.Fatalf("save %d: %d %s", i, code, got)
		}
		// The same interval, though a save writes it the way the editor
		// does (as timing). A save also puts a parked task back on its
		// schedule, as the recurring update always has; the brief says so.
		var got *orchUpdatePayload
		for _, x := range listAgentRecurringTasks("alice", "") {
			if recurringTaskUID(x.Payload) == uid {
				p := x.Payload
				got = &p
			}
		}
		if got == nil || got.Prompt != words || every(*got) != 7200 || got.Broken {
			t.Fatalf("save %d: %+v", i, got)
		}
	}
	if code, _ := do("bob", "GET", "/api/console/scheduler/fix-panel?kind=recurring&id="+uid, ""); code != 404 {
		t.Errorf("another user opened alice's Fix: %d", code)
	}
	if code, _ := do("bob", "POST", "/"+panel.Panel.Work.PostURL, `{"prompt":"x"}`); code != 404 {
		t.Errorf("another user saved alice's task: %d", code)
	}
	if code, _ := do("bob", "POST", "/"+panel.Panel.URL, `{"message":"why"}`); code != 404 {
		t.Errorf("another user reached alice's assistant: %d", code)
	}
	for _, path := range []string{"/" + panel.Panel.URL, "/" + panel.Panel.Work.PostURL} {
		r := httptest.NewRequest("POST", path, strings.NewReader("{}"))
		w := httptest.NewRecorder()
		routed(schedFixApp)(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("signed out, POST %s answered %d, want 401", path, w.Code)
		}
	}
}

// A scheduled agent's Fix edits its mission and keeps its schedule; a
// monitor's sends only the fields its kind owns, so its update does not
// refuse the save.
func TestFixingAScheduledAgentAndAMonitor(t *testing.T) {
	do := schedFixRoutes(t)
	SaveStandingAgent(RootDB, StandingAgent{Owner: "alice", Name: "poster", AgentID: "a1", Mission: "post daily", IntervalSeconds: 3600})
	if code, got := do("alice", "POST", "/api/console/scheduler/fix-form?kind=standing&id=poster", `{"mission":"post daily, with a link"}`); code >= 300 {
		t.Fatalf("standing save: %d %s", code, got)
	}
	sa, _ := GetStandingAgent(RootDB, "alice", "poster")
	if sa.Mission != "post daily, with a link" || StandingScheduleLabel(sa) != "every hour" {
		t.Fatalf("standing after: %q %q", sa.Mission, StandingScheduleLabel(sa))
	}
	SaveEventMonitor(RootDB, EventMonitor{Owner: "alice", Name: "watch", Kind: EventKindPoll, IntervalSeconds: 600, URL: "https://example.test/x", Check: "is it up?", CheckAgent: "a1"})
	if code, got := do("alice", "GET", "/api/console/scheduler/fix-form?kind=monitor&id=watch", ""); code != 200 || !strings.Contains(got, `"check":"is it up?"`) {
		t.Fatalf("monitor form: %d %s", code, got)
	}
	if code, got := do("alice", "POST", "/api/console/scheduler/fix-form?kind=monitor&id=watch", `{"check":"is it up and quick?","url":"https://elsewhere.test"}`); code >= 300 {
		t.Fatalf("monitor save: %d %s", code, got)
	}
	m, _ := GetEventMonitor(RootDB, "alice", "watch")
	if m.Check != "is it up and quick?" || m.URL != "https://example.test/x" || m.IntervalSeconds != 600 {
		t.Fatalf("monitor after: check %q url %q every %d", m.Check, m.URL, m.IntervalSeconds)
	}
}

// What the assistant is told: what the schedule does, why it is in trouble,
// its last runs with their ids, and the two ways out. Its one tool reads a
// run of THIS schedule and refuses any other.
func TestTheFixAssistantKnowsTheScheduleAndReadsOnlyItsRuns(t *testing.T) {
	schedFixRoutes(t)
	SaveStandingAgent(RootDB, StandingAgent{Owner: "alice", Name: "poster", AgentID: "a1", Mission: "post daily", IntervalSeconds: 3600})
	MarkStandingAgentBroken(RootDB, "alice", "poster", "its target agent was deleted")
	run := RecordRun(RootDB, RunRecord{Owner: "alice", Agent: "poster", Status: RunFailed, Err: "fetch_url: 403 from the site", Raw: "tried twice"}.AboutStanding("poster"))
	other := RecordRun(RootDB, RunRecord{Owner: "alice", Agent: "elsewhere", Status: RunOK, Summary: "not this one"}.AboutStanding("elsewhere"))
	tg, ok := findSchedFix("alice", UserDB(RootDB, "alice"), schedKindStanding, "poster")
	if !ok {
		t.Fatal("not found")
	}
	about := schedFixAbout("alice", tg, "")
	for _, want := range []string{"post daily", "its target agent was deleted", "403 from the site", "run " + run.ID, "Relink on the row", "never propose words that hide a failure", "stays parked after a save"} {
		if !strings.Contains(strings.ToLower(about), strings.ToLower(want)) {
			t.Errorf("the brief is missing %q:\n%s", want, about)
		}
	}
	tool := schedFixTools("alice", tg)[0]
	if out, err := tool.Handler(context.Background(), map[string]any{"run": run.ID}); err != nil || !strings.Contains(out, "403 from the site") {
		t.Errorf("reading its own run: %v %s", err, out)
	}
	if _, err := tool.Handler(context.Background(), map[string]any{"run": other.ID}); err == nil {
		t.Error("the tool read a run of another schedule")
	}
	if _, ok := findSchedFix("bob", UserDB(RootDB, "bob"), schedKindStanding, "poster"); ok {
		t.Error("another user found alice's schedule")
	}
}

// Fix is in an item's View, offered on every item but a link group, and
// not on the rows: one way in, where the runs are read.
func TestFixIsInTheView(t *testing.T) {
	page := readFile(t, "assets/web_assets.html")
	view := page[strings.Index(page, "window.uiRegisterClientAction('orchestrate_view_task'"):]
	view = view[:strings.Index(view, "window.uiRegisterClientAction('orchestrate_task_notes'")]
	if !strings.Contains(view, "if (kind !== 'link') {") || !strings.Contains(view, "openSchedFix(kind, id, row)") {
		t.Error("the View does not offer Fix")
	}
	if strings.Contains(readFile(t, "page_chat.go"), "orchestrate_fix_task") {
		t.Error("Fix is still a row action too")
	}
}

// An item whose card shows no trouble still opens a Fix, asked what keeps
// going wrong in its runs; a flagged one is asked why it keeps failing.
func TestAnUnflaggedItemIsAskedWhatRepeats(t *testing.T) {
	do := schedFixRoutes(t)
	SaveStandingAgent(RootDB, StandingAgent{Owner: "alice", Name: "quiet", AgentID: "a1", Mission: "post daily", IntervalSeconds: 3600})
	code, body := do("alice", "GET", "/api/console/scheduler/fix-panel?kind=standing&id=quiet", "")
	if code != 200 || !strings.Contains(body, schedFixAskRepeat) || !strings.Contains(body, "read for what keeps going wrong") {
		t.Fatalf("unflagged: %d %s", code, body)
	}
	MarkStandingAgentBroken(RootDB, "alice", "quiet", "its target agent was deleted")
	if code, body := do("alice", "GET", "/api/console/scheduler/fix-panel?kind=standing&id=quiet", ""); code != 200 || !strings.Contains(body, schedFixAsk) || !strings.Contains(body, "its target agent was deleted") {
		t.Fatalf("flagged: %d %s", code, body)
	}
}

// The assistant proposes timing in the schedule tool's words, and the dialog
// gets it back in the shape its halves are drawn from: a weekday mask and
// minutes after midnight it never had to write.
func TestANewTasksTimingIsProposedInWords(t *testing.T) {
	got, problems := scheduleAssistFields("alice", map[string]any{
		"name": "build-watch", "prompt": "check the build", "time": "weekdays 08:00",
	}, scheduleAssistNow{}, scheduleAssistWords)
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	s, ok := got["timing"].(timing.Spec)
	if !ok {
		t.Fatalf("no timing: %+v", got)
	}
	if s.Days != timing.Weekdays || len(s.Times) != 1 || s.Times[0] != 8*60 {
		t.Errorf("weekdays 08:00 read as %+v", s)
	}
	if got["name"] != "build-watch" || got["prompt"] != "check the build" {
		t.Errorf("words not carried: %+v", got)
	}

	got, problems = scheduleAssistFields("alice", map[string]any{
		"time": "every 15 minutes", "active_from": "09:00", "active_to": "17:00",
	}, scheduleAssistNow{}, scheduleAssistWords)
	s, _ = got["timing"].(timing.Spec)
	if len(problems) > 0 || s.How != timing.HowEvery || s.EverySeconds != 900 || !s.HasWindow || s.WindowFrom != 9*60 || s.WindowTo != 17*60 {
		t.Errorf("an interval in a window read as %+v %v", s, problems)
	}

	got, _ = scheduleAssistFields("alice", map[string]any{"random": true, "times_per_day": 3}, scheduleAssistNow{}, scheduleAssistWords)
	if s, _ = got["timing"].(timing.Spec); s.How != timing.HowRandomCount || s.PerDay != 3 {
		t.Errorf("three random runs a day read as %+v", s)
	}
}

// Days or a window alone change the timing the form holds rather than
// replacing it; with nothing in the form there is no time for them to go
// with, and that is said rather than guessed.
func TestDaysAloneChangeTheTimingTheFormHolds(t *testing.T) {
	cur := scheduleAssistNow{Timing: timing.Spec{How: timing.HowDaily, Times: []int{9 * 60}}}
	got, problems := scheduleAssistFields("alice", map[string]any{"days": "mon,wed,fri"}, cur, scheduleAssistWords)
	s, _ := got["timing"].(timing.Spec)
	want := uint8(1<<time.Monday | 1<<time.Wednesday | 1<<time.Friday)
	if len(problems) > 0 || s.Days != want || s.How != timing.HowDaily || s.Times[0] != 9*60 {
		t.Errorf("days on a daily timing: %+v %v", s, problems)
	}
	if got, problems = scheduleAssistFields("alice", map[string]any{"days": "weekends"}, scheduleAssistNow{}, scheduleAssistWords); len(problems) == 0 || got["timing"] != nil {
		t.Errorf("days with no time went through: %+v", got)
	}
}

// A part that cannot be read is named and left out; the rest is still
// filled, so one bad timing does not cost the directive it came with.
func TestAnUnreadableTimingLeavesTheRestFilled(t *testing.T) {
	got, problems := scheduleAssistFields("alice", map[string]any{
		"prompt": "check the build", "time": "whenever it feels right", "stop_on": "next tuesday",
	}, scheduleAssistNow{}, scheduleAssistWords)
	if got["prompt"] != "check the build" {
		t.Errorf("the directive was lost: %+v", got)
	}
	if got["timing"] != nil || got["until"] != nil || len(problems) != 2 {
		t.Errorf("unreadable parts should be left out and named: %+v %v", got, problems)
	}
}

// The stops land in the Until section's shape, over what the form holds,
// and the timing never carries an end date of its own.
func TestTheStopsLandInTheUntilSection(t *testing.T) {
	cur := scheduleAssistNow{Until: untilOut{StopOn: "2026-12-31"}}
	got, problems := scheduleAssistFields("alice", map[string]any{
		"time": "daily 07:30", "stop_after": 5, "goal": "the PR is merged",
	}, cur, scheduleAssistWords)
	u, _ := got["until"].(map[string]any)
	if len(problems) > 0 || u["stop_on"] != "2026-12-31" || u["max_runs"] != 5 || u["goal"] != "the PR is merged" {
		t.Errorf("until: %+v %v", u, problems)
	}
	if s, _ := got["timing"].(timing.Spec); !s.StopAt.IsZero() || s.MaxRuns != 0 {
		t.Errorf("the timing carried a stop: %+v", s)
	}
}

// The reply: the proposal's fields in the dialog's shape, and the stored
// current values it was shown are never taken back as a proposal.
func TestTheReplyFillsOnlyWhatItMayPropose(t *testing.T) {
	raw := "Drafted it.\n\n```fields\n{\"prompt\":\"check the build\",\"time\":\"hourly\",\"current_timing\":{\"how\":\"daily\"}}\n```"
	rp := scheduleAssistParse("alice", assist.Request{Values: map[string]any{}}, raw, scheduleAssistWords, nil)
	if rp.Fields["prompt"] != "check the build" || rp.Fields["timing"] == nil {
		t.Errorf("fields: %+v", rp.Fields)
	}
	if _, took := rp.Fields["current_timing"]; took {
		t.Error("the stored timing was taken as a proposal")
	}
	if !strings.HasPrefix(rp.Reply, "Drafted it.") {
		t.Errorf("reply: %q", rp.Reply)
	}
}

// What the assistant is told: the two kinds and how to choose, an unwatched
// run, what to name, quiet when nothing is new, timing out of the directive,
// the words each field takes, and the agent's own tools, cut to a line each.
func TestTheAssistantIsToldTheRunIsUnwatched(t *testing.T) {
	long := "Reads a page. " + strings.Repeat("More detail that is not needed here. ", 20)
	about := scheduleAssistAbout("alice", AgentRecord{ID: "a1", Name: "builder-bot"},
		[]AgentToolDef{{Tool: Tool{Name: "fetch_url", Description: long}}}, nil, nil, time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC))
	for _, want := range []string{"builder-bot", "nobody watching", "- agent:", "- machine:", "cannot ask anyone", "report nothing", "never in the directive", "\"weekdays 17:00\"", "- fetch_url: Reads a page.\n", "check_timing", "2026-12-05", "every task here is the agent kind"} {
		if !strings.Contains(about, want) {
			t.Errorf("the brief is missing %q", want)
		}
	}
	if strings.Contains(about, "More detail") {
		t.Error("a tool's description was not cut to its first sentence")
	}
	if strings.ContainsAny(about, "—…") {
		t.Error("em-dash or ellipsis character in the brief")
	}
	tool := scheduleAssistCheckTool("alice")
	if out, err := tool.Handler(context.Background(), map[string]any{"time": "weekdays 08:00"}); err != nil || !strings.Contains(out, "08:00") {
		t.Errorf("check_timing: %v %s", err, out)
	}
	if _, err := tool.Handler(context.Background(), map[string]any{"time": "now and then"}); err == nil {
		t.Error("check_timing read nonsense")
	}
}

// The assistant answers only for an agent of the person asking: another
// user's agent is not found, and signed out is refused first.
func TestTheNewTaskAssistantIsTheOwnersOnly(t *testing.T) {
	do := schedFixRoutes(t)
	rec, err := saveAgent(UserDB(schedFixApp.DB, "alice"), AgentRecord{Name: "builder-bot", Owner: "alice", OrchestratorPrompt: "watch the build"})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/console/schedule/assist?agent_id=" + rec.ID
	if code, body := do("bob", "POST", path, `{"message":"help"}`); code != http.StatusNotFound {
		t.Errorf("another user reached alice's agent: %d %s", code, body)
	}
	r := httptest.NewRequest("POST", path, strings.NewReader("{}"))
	w := httptest.NewRecorder()
	routed(schedFixApp)(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("signed out answered %d, want 401", w.Code)
	}
}

// One New task dialog makes both kinds: it asks its assist on one route
// through the shared helper, which shows the button only when a worker can
// help, sends what the form holds with the stored timing read only, and
// switches the kind and draws itself again from what comes back. Each kind
// saves through its own create route; the old two dialogs are gone.
func TestTheNewTaskDialogMakesBothKinds(t *testing.T) {
	page := readFile(t, "assets/web_assets.html")
	cut := func(from, to string) string {
		at := strings.Index(page, from)
		if at < 0 {
			t.Fatalf("%q moved", from)
		}
		rest := page[at:]
		end := strings.Index(rest, to)
		if end < 0 {
			t.Fatalf("%q has no end at %q", from, to)
		}
		return rest[:end]
	}
	helper := cut("function schedAssist(m, o)", "function schedQuietly(")
	dialog := cut("function newTaskModal(", "function schedAssist(")
	for where, wants := range map[string][]string{
		helper: {"uiFormAssistAvailable(o.url)", "values.current_timing = now.timing", "o.fields.concat(SCHED_ASSIST_TIMING_FIELDS)", "o.fill(got, o.now())"},
		dialog: {"'This agent works on something'", "'A machine runs'", "if (machines.length)", "schedAssist(m, {", "'api/console/schedule/assist?agent_id='",
			"setKind(fields.kind)", "put(machineSel, fields.machine_id)", "drawWhen(fields.timing", "'api/console/recurring/create'", "'api/console/machine-schedule/create'"},
	} {
		for _, want := range wants {
			if !strings.Contains(where, want) {
				t.Errorf("missing %q", want)
			}
		}
	}
	for _, gone := range []string{"'orchestrate_new_recurring'", "'orchestrate_new_machine_run'"} {
		if strings.Contains(page, gone) {
			t.Errorf("%s is still registered beside New task", gone)
		}
	}
}

// The assistant is told the machines that can be scheduled, each with how its
// first step uses the subject, and can name only one of those: an id it made
// up, or a machine that converses, is dropped and said. A proposal that names
// no kind is read as the kind its fields fill.
func TestTheAssistantKnowsTheMachines(t *testing.T) {
	digest := MachineDef{ID: "m1", Name: "digest", Description: "Summarises a mailbox. Long detail here.", Unattended: true,
		Phases: []MachinePhase{{Name: "read", Prompt: "Open the mailbox named in {input} and list what arrived since yesterday."}}}
	plain := MachineDef{ID: "m2", Name: "tidy", Unattended: true, Phases: []MachinePhase{{Name: "go", Prompt: "Tidy the workspace."}}}
	machines := []runnableMachine{{Def: digest, Label: "digest"}, {Def: plain, Label: "tidy (shared by bob)"}}
	about := scheduleAssistAbout("alice", AgentRecord{ID: "a1", Name: "builder-bot"}, nil, nil, machines, time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC))
	for _, want := range []string{"nobody watching", "- digest (machine_id m1): Summarises a mailbox.", "Open the mailbox named in {input}", "tidy (shared by bob)", "does not name its input", "\"weekdays 17:00\"", "check_timing"} {
		if !strings.Contains(about, want) {
			t.Errorf("the brief is missing %q", want)
		}
	}
	if strings.ContainsAny(about, "—…") {
		t.Error("em-dash or ellipsis character in the brief")
	}
	if !strings.Contains(scheduleAssistAbout("alice", AgentRecord{ID: "a1"}, nil, nil, nil, time.Now()), "no machine that can be scheduled") {
		t.Error("with no machine, the brief should say there is nothing to pick")
	}

	raw := "Set.\n\n```fields\n{\"name\":\"inbox-digest\",\"machine_id\":\"m9\",\"subject\":\"the support inbox\",\"time\":\"weekdays 07:00\"}\n```"
	rp := scheduleAssistParse("alice", assist.Request{Values: map[string]any{}}, raw, scheduleAssistWords, func(f map[string]any) []string {
		return vetProposedTask(f, machines)
	})
	if _, kept := rp.Fields["machine_id"]; kept || rp.Fields["subject"] != "the support inbox" || rp.Fields["timing"] == nil || rp.Fields["kind"] != "machine" {
		t.Errorf("an unknown machine should be dropped and the rest kept: %+v", rp.Fields)
	}
	if !strings.Contains(rp.Reply, `"m9" is not one that can be scheduled`) {
		t.Errorf("the reply should say the machine was dropped: %q", rp.Reply)
	}
	f := map[string]any{"machine_id": " m1 "}
	if probs := vetProposedMachine(f, machines); len(probs) > 0 || f["machine_id"] != "m1" {
		t.Errorf("a listed machine was refused: %v %+v", probs, f)
	}
	for in, want := range map[string]string{`{"prompt":"check the build"}`: "agent", `{"kind":"Machine","machine_id":"m1"}`: "machine"} {
		var f map[string]any
		_ = json.Unmarshal([]byte(in), &f)
		if vetProposedTask(f, machines); f["kind"] != want {
			t.Errorf("%s read as kind %v, want %s", in, f["kind"], want)
		}
	}
	if f := map[string]any{"kind": "cron"}; len(vetProposedTask(f, machines)) == 0 || f["kind"] != nil {
		t.Error("an unknown kind should be dropped and said")
	}
}

// The machines the assistant is offered are the picker's: run-marked only,
// never an app's own.
func TestRunnableMachinesAreThePickers(t *testing.T) {
	schedFixRoutes(t)
	udb := UserDB(schedFixApp.DB, "alice")
	for _, d := range []MachineDef{
		{Name: "runs", Unattended: true, Phases: []MachinePhase{{Name: "a", Prompt: "x"}}},
		{Name: "talks", Phases: []MachinePhase{{Name: "a", Prompt: "x"}}},
		{Name: "apps-own", Unattended: true, OwningApp: "someapp", Phases: []MachinePhase{{Name: "a", Prompt: "x"}}},
	} {
		d.Owner = "alice"
		SaveMachineDef(udb, d)
	}
	var names []string
	for _, m := range runnableMachinesFor(udb, "alice") {
		names = append(names, m.Def.Name)
	}
	if strings.Join(names, ",") != "runs" {
		t.Errorf("runnable machines: %v", names)
	}
}

// A proposed monitor is checked as its create will check it: a field that
// would be refused at Create is dropped and said, how often in words becomes
// the form's interval, and days or hours become its periods.
func TestAProposedMonitorIsCheckedBeforeTheFormIsFilled(t *testing.T) {
	fields := map[string]any{"watch": "HTTP_POLL", "compare_op": "<", "threshold": "cheap", "check_every": "5 minutes",
		"tool_args": "[1,2]", "notify": "email", "daily_at": "25:99",
		"timing": timing.Spec{How: timing.HowEvery, EverySeconds: 60, Days: 62, HasWindow: true, WindowFrom: 540, WindowTo: 1020}}
	problems := strings.Join(vetProposedMonitor(fields), "; ")
	if fields["watch"] != EventKindHTTP {
		t.Errorf("watch: %v", fields["watch"])
	}
	if fields["interval_seconds"] != 300 {
		t.Errorf("check_every was not turned into the interval: %v", fields["interval_seconds"])
	}
	for _, k := range []string{"threshold", "tool_args", "notify", "daily_at", "check_every", "timing"} {
		if _, kept := fields[k]; kept {
			t.Errorf("%s was kept: %v", k, fields[k])
		}
	}
	for _, said := range []string{"the threshold", "the tool's arguments", "how the owner is told", "the times of day"} {
		if !strings.Contains(problems, said) {
			t.Errorf("not said: %s (%s)", said, problems)
		}
	}
	if p, ok := fields["periods"].(monitorPeriods); !ok || p.Days != 62 || !p.HasWindow || p.WindowFrom != 540 || p.WindowTo != 1020 {
		t.Errorf("periods: %#v", fields["periods"])
	}
	// A kind left out is read from what it fills.
	f := map[string]any{"url": "https://example.com"}
	vetProposedTask(f, nil)
	if f["kind"] != taskKindMonitor {
		t.Errorf("a proposal with a url read as %v", f["kind"])
	}
}

// test_monitor runs nothing that could change something: a credential is
// never posted through, an agent-judged check is only described, and a
// webhook has nothing to run.
func TestTestMonitorOnlyReads(t *testing.T) {
	ctx := context.Background()
	if _, err := scheduleAssistTestMonitor(ctx, "u", "a", false, map[string]any{"watch": "watch", "tool_name": "call_shop", "tool_args": `{"method":"POST","url":"https://example.com/order"}`}); err == nil || !strings.Contains(err.Error(), "POST is not tested") {
		t.Errorf("a POST through a credential was not refused: %v", err)
	}
	out, err := scheduleAssistTestMonitor(ctx, "u", "a", false, map[string]any{"watch": "poll", "check": "is it done?"})
	if err != nil || !strings.Contains(out, `"is it done?"`) || !strings.Contains(out, `"YES"`) {
		t.Errorf("poll: %q %v", out, err)
	}
	if out, err := scheduleAssistTestMonitor(ctx, "u", "a", false, map[string]any{"watch": "webhook"}); err != nil || !strings.Contains(out, "nothing to test") {
		t.Errorf("webhook: %q %v", out, err)
	}
	if _, err := scheduleAssistTestMonitor(ctx, "u", "a", false, map[string]any{"watch": "http_poll"}); err == nil {
		t.Error("an http_poll test with no url ran")
	}
	if _, err := scheduleAssistTestMonitor(ctx, "u", "a", false, map[string]any{"watch": "watch", "tool_name": "x", "tool_args": "nope"}); err == nil {
		t.Error("arguments that are not JSON were taken")
	}
}

// The schedule assistant's test_monitor probes with the reach a monitor
// saved from the same request would get: the tool is built with the
// request's proof, and an unproved administrator's probe stays on public
// addresses (0.9.1350).
func TestTheAssistantsProbeTakesTheRequestsProof(t *testing.T) {
	root := depStores(t, "boss")
	root.Set(AuthTable, "user:boss", AuthUser{Username: "boss", Admin: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }))
	defer srv.Close()
	args := map[string]any{"watch": "http_poll", "url": srv.URL, "compare_op": "==", "threshold": "ok"}
	if _, err := scheduleAssistTestMonitorTool("boss", "a", false).Handler(context.Background(), args); err == nil {
		t.Error("an unproved administrator's probe reached a loopback address")
	}
	if out, err := scheduleAssistTestMonitorTool("boss", "a", true).Handler(context.Background(), args); err != nil || !strings.Contains(out, "ok") {
		t.Errorf("a proved administrator's probe: %q %v", out, err)
	}
	if !strings.Contains(readFile(t, "scheduler_fix.go"), "scheduleAssistTestMonitorTool(user, agentID, RequestIsAdmin(r))") {
		t.Error("the assistant no longer builds its probe with the request's proof")
	}
}
