package orchestrate

import (
	"context"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// schedRow is the Scheduler row with this _id, from the full list.
func schedRow(t *testing.T, app *OrchestrateApp, user, id string) map[string]any {
	t.Helper()
	out, err := app.handleConsoleScheduler(&jsonapi.Call{User: user, UDB: UserDB(app.DB, user), R: httptest.NewRequest("GET", "/api/console/scheduler", nil)})
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := out.([]map[string]any)
	for _, m := range rows {
		if m["_id"] == id {
			return m
		}
	}
	t.Fatalf("no Scheduler row %q in %+v", id, out)
	return nil
}

// reportCardGet opens the report card of the row with this _ref: the card,
// or nil when it was refused.
func reportCardGet(app *OrchestrateApp, user, ref string) map[string]any {
	out, err := app.handleConsoleReportCard(&jsonapi.Call{User: user, R: httptest.NewRequest("GET", "/api/console/scheduler/report_card?id="+url.QueryEscape(ref), nil)})
	if err != nil {
		return nil
	}
	return out.(map[string]any)
}

// The Report card action's URL is served, and the action sits on both
// Scheduler lists addressed by the row's kind-qualified ref.
func TestTheReportCardIsRoutedAndOnBothSchedulers(t *testing.T) {
	if _, pattern := routeMux(&OrchestrateApp{}).Handler(httptest.NewRequest("GET", "/"+schedActReportCard.URL, nil)); pattern == "" {
		t.Errorf("%s is not routed", schedActReportCard.URL)
	}
	if a := schedActReportCard; a.IDField != "_ref" || a.OnlyIf != "_card" || !a.ShowResult || a.Method != "GET" {
		t.Errorf("the action is %+v", a)
	}
	src, err := os.ReadFile("page_chat.go")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(src), "schedActReportCard, schedActRestart,"); n != 2 {
		t.Errorf("the Report card action is on %d Scheduler lists, want 2", n)
	}
}

// cardRun is one finished run for a report card test.
func cardRun(status RunStatus, cut string, errs int) RunRecord {
	return RunRecord{Status: status, CutShort: cut, ToolErrors: errs}
}

// cardRuns is n copies of r.
func cardRunsOf(n int, r RunRecord) []RunRecord {
	out := make([]RunRecord, n)
	for i := range out {
		out[i] = r
	}
	return out
}

// A schedule slides when its last five runs go worse than the ones before:
// two cut short, two more needing attention or failing than its rate, or
// tool errors doubled to three a run. Under five runs it is new, and a
// schedule that was always this way is not sliding.
func TestAReportCardSaysWhenASchedulesRunsSlide(t *testing.T) {
	ok, cut, bad := cardRun(RunOK, "", 0), cardRun(RunOK, "stuck", 0), cardRun(RunAttention, "", 0)
	cases := map[string]struct {
		runs    []RunRecord
		new     bool
		sliding bool
		reason  string
	}{
		"new":               {runs: cardRunsOf(4, cut), new: true},
		"steady":            {runs: cardRunsOf(20, ok)},
		"one cut":           {runs: append([]RunRecord{cut}, cardRunsOf(15, ok)...)},
		"two cut":           {runs: append([]RunRecord{cut, ok, cut}, cardRunsOf(15, ok)...), sliding: true, reason: "2 of the last 5 runs were cut short"},
		"cut in the past":   {runs: append(cardRunsOf(5, ok), cut, cut, cut)},
		"two more bad":      {runs: append([]RunRecord{bad, bad}, cardRunsOf(15, ok)...), sliding: true, reason: "2 of the last 5 runs needed attention or failed, against about 0 in 5 before"},
		"failed counts":     {runs: append([]RunRecord{cardRun(RunFailed, "", 0), bad}, cardRunsOf(15, ok)...), sliding: true, reason: "needed attention or failed"},
		"always bad":        {runs: cardRunsOf(20, bad)},
		"rate per five":     {runs: append(append([]RunRecord{bad, bad, bad, ok, ok}, cardRunsOf(12, ok)...), bad, bad, bad), sliding: true, reason: "3 of the last 5 runs needed attention or failed, against about 1 in 5 before"},
		"one more bad":      {runs: append([]RunRecord{bad, bad}, append(cardRunsOf(10, ok), cardRunsOf(5, bad)...)...)},
		"errors doubled":    {runs: append(cardRunsOf(5, cardRun(RunOK, "", 3)), cardRunsOf(15, cardRun(RunOK, "", 1))...), sliding: true, reason: "tool errors rose to 3.0 a run, from 1.0"},
		"errors not double": {runs: append(cardRunsOf(5, cardRun(RunOK, "", 3)), cardRunsOf(15, cardRun(RunOK, "", 2))...)},
		"errors under 3":    {runs: append(cardRunsOf(5, cardRun(RunOK, "", 2)), cardRunsOf(15, ok)...)},
		"errors first runs": {runs: cardRunsOf(5, cardRun(RunOK, "", 3)), sliding: true, reason: "from 0.0"},
		"only the last 20":  {runs: append(cardRunsOf(20, ok), cut, cut, cut, cut, cut)},
	}
	for name, c := range cases {
		card := reportCardOf(c.runs)
		if card.New != c.new || card.Sliding != c.sliding {
			t.Errorf("%s: new=%v sliding=%v (%v), want new=%v sliding=%v", name, card.New, card.Sliding, card.Reasons, c.new, c.sliding)
			continue
		}
		if c.reason != "" && !strings.Contains(card.slidingLabel(), c.reason) {
			t.Errorf("%s: said %q, want %q", name, card.slidingLabel(), c.reason)
		}
		if !c.sliding && card.slidingLabel() != "" {
			t.Errorf("%s: a schedule that is not sliding says %q", name, card.slidingLabel())
		}
		if len(card.Runs) > cardRuns {
			t.Errorf("%s: the card holds %d runs", name, len(card.Runs))
		}
	}
}

// Every schedule's card on a list comes from the request's one read of the
// ledger, and each takes only its own finished runs, the last 20.
func TestEachSchedulesCardTakesItsOwnFinishedRuns(t *testing.T) {
	root := depStores(t, "alice")
	saved := RootDB
	RootDB = root
	t.Cleanup(func() { RootDB = saved })
	start := time.Now().Add(-time.Hour)
	for i := 0; i < 2; i++ {
		RecordRun(root, RunRecord{Owner: "alice", Agent: "Watch", Status: RunOK, CutShort: "stuck", Started: start.Add(time.Duration(i) * time.Minute)}.AboutStanding("Watch"))
	}
	for i := 0; i < 5; i++ {
		RecordRun(root, RunRecord{Owner: "alice", Agent: "Other", Status: RunOK, CutShort: "stuck", Started: start}.AboutStanding("Other"))
	}
	for i := 0; i < 3; i++ {
		RecordRun(root, RunRecord{Owner: "alice", Agent: "Watch", Status: RunOK, Started: start.Add(-time.Duration(i+1) * time.Minute)}.AboutStanding("Watch"))
	}
	RecordRun(root, RunRecord{Owner: "alice", Agent: "Watch", Status: RunRunning, CutShort: "stuck", Started: time.Now()}.AboutStanding("Watch"))
	ix := newStandingRunIndex("alice")
	watch := ix.card(RunFilter{}.AboutStanding("Watch"))
	if len(watch.Runs) != 5 || !watch.Sliding {
		t.Errorf("Watch's card holds %d runs, sliding %v, want its 5 finished ones and sliding", len(watch.Runs), watch.Sliding)
	}
	for i := 0; i < cardRuns+3; i++ {
		RecordRun(root, RunRecord{Owner: "alice", Agent: "Busy", Status: RunOK, Started: start}.AboutStanding("Busy"))
	}
	if late := ix.card(RunFilter{}.AboutStanding("Busy")); len(late.Runs) != 0 {
		t.Errorf("the second card read the ledger again: %d runs", len(late.Runs))
	}
	if busy := newStandingRunIndex("alice").card(RunFilter{}.AboutStanding("Busy")); len(busy.Runs) != cardRuns {
		t.Errorf("a busy schedule's card holds %d runs, want %d", len(busy.Runs), cardRuns)
	}

	// The row: a live schedule gets the action, a sliding one says so on
	// its warning line after what was there, a finished one or a monitor
	// gets neither, and the attention badge is left alone.
	row := map[string]any{"_kind": schedKindStanding, "_warn_why": "failed 3 times in a row"}
	addReportCard(row, ix, RunFilter{}.AboutStanding("Watch"))
	if row["_card"] != true || row["_warn"] != true || row["_warn_why"] != "failed 3 times in a row; sliding: 2 of the last 5 runs were cut short" || row["_attention"] != nil {
		t.Errorf("a sliding row reads %+v", row)
	}
	row = map[string]any{"_kind": schedKindRecurring}
	addReportCard(row, ix, RunFilter{}.AboutStanding("Other"))
	if row["_card"] != true || row["_warn_why"] != "sliding: 5 of the last 5 runs were cut short" {
		t.Errorf("a sliding row with no other warning reads %+v", row)
	}
	row = map[string]any{"_kind": schedKindStanding}
	addReportCard(row, ix, RunFilter{}.AboutStanding("Busy"))
	if row["_card"] != true || row["_warn"] != nil || row["_warn_why"] != nil {
		t.Errorf("a steady row reads %+v", row)
	}
	for _, row := range []map[string]any{{"_kind": schedKindStanding, "_done": true}, {"_kind": schedKindMonitor}} {
		addReportCard(row, ix, RunFilter{}.AboutStanding("Watch"))
		if row["_card"] != nil || row["_warn"] != nil {
			t.Errorf("%+v was given a card", row)
		}
	}
}

// A scheduled agent's run records how it went, and the run that tips its
// schedule into sliding leaves one notice where it reports; the next run,
// still sliding, leaves none. Its row says it is sliding and its card lists
// the runs.
func TestASchedulesSlideIsNoticedOnce(t *testing.T) {
	root := depStores(t, "alice")
	turns := []FakeTurn{}
	for i := 0; i < 6; i++ {
		turns = append(turns, noteCall(fmt.Sprintf("step %d", i)))
	}
	turns = append(turns, FakeTurn{Content: "Got partway.", Repeat: true})
	app := &OrchestrateApp{AppCore: AppCore{DB: root, LLM: &FakeLLM{Turns: turns}}}
	orchRef = app
	registerStandingRunner(app)
	t.Cleanup(func() { RegisterStandingRunner(nil); RegisterStandingReporter(nil) })
	udb := UserDB(root, "alice")
	saveAgent(udb, AgentRecord{ID: "a-rel", Owner: "alice", Name: "Releases", OrchestratorPrompt: "Watch.", MaxWorkerRounds: 6, ExplorerHardCap: 6})
	SaveStandingAgent(RootDB, StandingAgent{Owner: "alice", Name: "Release watch", AgentID: "a-rel", Mission: "Check whether the release is out.", IntervalSeconds: 3600})
	start := time.Now().Add(-24 * time.Hour)
	for i := 0; i < 15; i++ {
		RecordRun(RootDB, RunRecord{Owner: "alice", Agent: "Release watch", Status: RunOK, Started: start.Add(time.Duration(i) * time.Minute)}.AboutStanding("Release watch"))
	}
	for i, cut := range []string{"", "", "", "stuck"} {
		RecordRun(RootDB, RunRecord{Owner: "alice", Agent: "Release watch", Status: RunOK, CutShort: cut, Started: start.Add(time.Hour + time.Duration(i)*time.Minute)}.AboutStanding("Release watch"))
	}
	slides := func() (n int) {
		var diags []SessionDiag
		udb.Get(sessionDiagTable, "a-rel:"+cortexSessionID("a-rel"), &diags)
		for _, d := range diags {
			if d.Kind == "schedule-sliding" {
				n++
			}
		}
		return n
	}
	if _, err := RunStandingAgentNow(context.Background(), RootDB, "alice", "Release watch"); err != nil {
		t.Fatal(err)
	}
	runs := ListRuns(RootDB, "alice", RunFilter{Limit: 1}.AboutStanding("Release watch"))
	if len(runs) != 1 || runs[0].CutShort != "rounds" || runs[0].Rounds < 6 || runs[0].RoundLimit != 6 {
		t.Fatalf("the run was recorded as %+v, want cut short for rounds, 6 or more of 6", runs)
	}
	if n := slides(); n != 1 {
		t.Fatalf("%d sliding notices after the run that tipped it, want 1", n)
	}
	if _, err := RunStandingAgentNow(context.Background(), RootDB, "alice", "Release watch"); err != nil {
		t.Fatal(err)
	}
	if runs := ListRuns(RootDB, "alice", RunFilter{Limit: 1}.AboutStanding("Release watch")); len(runs) != 1 || runs[0].CutShort != "" || runs[0].RoundLimit != 6 {
		t.Fatalf("the second run was recorded as %+v, want not cut short, of 6", runs)
	}
	if n := slides(); n != 1 {
		t.Errorf("%d sliding notices after a run that was still sliding, want 1", n)
	}

	row := schedRow(t, app, "alice", "Release watch")
	if !strings.Contains(fmt.Sprint(row["_warn_why"]), "sliding: 2 of the last 5 runs were cut short") || row["_card"] != true {
		t.Errorf("the row is %+v", row)
	}
	card := reportCardGet(app, "alice", fmt.Sprint(row["_ref"]))
	lines, _ := card["runs"].([]string)
	if card["schedule"] != "Release watch" || !strings.HasPrefix(fmt.Sprint(card["verdict"]), "sliding: ") || len(lines) != cardRuns ||
		!strings.Contains(fmt.Sprint(lines[1]), " - attention - 6 of 6 rounds") || !strings.Contains(fmt.Sprint(lines[1]), " of 6 rounds - 0 failed call(s) - cut short (rounds)") ||
		!strings.Contains(fmt.Sprint(lines[2]), "(recorded before rounds were kept)") {
		t.Errorf("the card reads %+v", card)
	}
	if card := reportCardGet(app, "bob", fmt.Sprint(row["_ref"])); card != nil {
		t.Errorf("another person opened this schedule's card: %+v", card)
	}
}

// A recurring task's fire records how it went, its row says when it slides,
// and its card is opened by its task id.
func TestARecurringTasksRunsGoOnItsReportCard(t *testing.T) {
	ff := newFireFixture(t, FakeTurn{Content: "Nothing new.", Repeat: true})
	start := time.Now().Add(-time.Hour)
	for i := 0; i < 4; i++ {
		cut := ""
		if i < 2 {
			cut = "drifting"
		}
		RecordRun(RootDB, RunRecord{Owner: "u", Agent: ff.agent.Name, Task: recurringName(ff.p), Status: RunOK, CutShort: cut,
			Started: start.Add(-time.Duration(i) * time.Minute)}.AboutAgent(ff.agent.ID))
	}
	ff.fire(true)
	runs := ListRuns(RootDB, "u", recurringRunFilter(ff.p))
	if len(runs) != 5 || runs[0].Rounds < 1 || runs[0].RoundLimit < 1 || runs[0].CutShort != "" {
		t.Fatalf("the fire was recorded as %+v", runs)
	}
	var diags []SessionDiag
	ff.udb.Get(sessionDiagTable, ff.agent.ID+":"+ff.p.SessionID, &diags)
	slid := 0
	for _, d := range diags {
		if d.Kind == "schedule-sliding" && strings.Contains(d.Detail, "Morning summary") {
			slid++
		}
	}
	if slid != 1 {
		t.Errorf("%d sliding notices in the task's session, want 1: %+v", slid, diags)
	}
	rows := consoleRecurringRows("u", ff.agent.ID)
	if len(rows) != 1 {
		t.Fatalf("recurring rows %+v", rows)
	}
	row := schedRow(t, orchRef, "u", rows[0].ID)
	if !strings.Contains(fmt.Sprint(row["_warn_why"]), "were cut short") || row["_card"] != true {
		t.Fatalf("the row is %+v", row)
	}
	card := reportCardGet(orchRef, "u", fmt.Sprint(row["_ref"]))
	if lines, _ := card["runs"].([]string); card["schedule"] != "Post the morning summary." || len(lines) != 5 {
		t.Errorf("the card reads %+v", card)
	}
	if card := reportCardGet(orchRef, "u", "recurring:nope"); card != nil {
		t.Errorf("a card opened for a task that does not exist: %+v", card)
	}
	if card := reportCardGet(orchRef, "u", "monitor:"+rows[0].ID); card != nil {
		t.Errorf("a card opened for another kind: %+v", card)
	}
}
