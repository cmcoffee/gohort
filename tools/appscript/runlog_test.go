package appscript

import (
	"errors"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

func runsDB(t *testing.T) {
	t.Helper()
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })
}

// A live run leaves a record on its app: which script, how it was started,
// how it ended and what it logged, newest first.
func TestALiveRunIsRecordedOnItsApp(t *testing.T) {
	runsDB(t)
	j := Job{Owner: "alice", Slug: "weather", Kind: "data", Name: "forecast", Caller: "alice", Interactive: true}
	heard := 0
	j.OnLog = func(level, msg string) { heard++ }
	trace := Track(&j)
	j.OnLog("info", "fetching 3 cities")
	j.OnLog("warn", "  city 2 timed out  ")
	trace.Done(errors.New("Traceback ... KeyError: 'temp'"))

	if heard != 2 {
		t.Errorf("an OnLog the caller set must still hear every line: heard %d", heard)
	}
	runs := RecentRuns("alice", "weather")
	if len(runs) != 1 {
		t.Fatalf("one run should be recorded, got %d", len(runs))
	}
	r := runs[0]
	if r.Kind != "data" || r.Name != "forecast" || r.Trigger != "page" || r.Other || r.OK || r.Times != 1 || r.At == "" {
		t.Errorf("the record says the wrong thing: %+v", r)
	}
	if !strings.Contains(r.Error, "KeyError") {
		t.Errorf("a failure keeps its error: %q", r.Error)
	}
	if len(r.Log) != 2 || r.Log[0] != "fetching 3 cities" || r.Log[1] != "warn: city 2 timed out" {
		t.Errorf("the log lines are kept, levels marked: %q", r.Log)
	}
	if got := RecentRuns("bob", "weather"); len(got) != 0 {
		t.Errorf("an app's runs are its owner's: %v", got)
	}
	SaveAppSpec(AppSpec{Owner: "alice", Slug: "weather", Name: "Weather"})
	DeleteAppSpec("alice", "weather")
	if got := RecentRuns("alice", "weather"); len(got) != 0 {
		t.Errorf("a deleted app's runs go with it: %v", got)
	}
}

// Another user of a shared app: the owner sees that the run happened and how
// it ended, never what that person's run logged.
func TestAnotherUsersRunKeepsNoLines(t *testing.T) {
	runsDB(t)
	j := Job{Owner: "alice", Slug: "notes", Kind: "action", Name: "save", Caller: "bob", Interactive: true}
	trace := Track(&j)
	j.OnLog("info", "saving bob's private note")
	trace.Done(errors.New("store full"))
	r := RecentRuns("alice", "notes")[0]
	if !r.Other || len(r.Log) != 0 || r.Error != "store full" {
		t.Errorf("another user's run should keep its outcome and no lines: %+v", r)
	}
	// Unattended, nobody asked: a scheduled run.
	j = Job{Owner: "alice", Slug: "notes", Kind: "action", Name: "save", Caller: "alice"}
	Track(&j).Done(nil)
	if r := RecentRuns("alice", "notes")[0]; r.Trigger != "schedule" || r.Other || !r.OK {
		t.Errorf("an unattended owner run reads as scheduled and ok: %+v", r)
	}
}

// One run's lines and error are bounded.
func TestARunsRecordIsBounded(t *testing.T) {
	runsDB(t)
	j := Job{Owner: "alice", Slug: "big", Kind: "data", Name: "loop", Caller: "alice"}
	trace := Track(&j)
	for i := 0; i < runLogLines+5; i++ {
		j.OnLog("info", strings.Repeat("x", runLogWidth+50))
	}
	trace.Done(errors.New(strings.Repeat("a", runErrorTail) + "THE END"))
	r := RecentRuns("alice", "big")[0]
	if len(r.Log) != runLogLines+1 || r.Log[runLogLines] != "(5 more lines not kept)" {
		t.Errorf("lines past the limit are counted, not kept: %d lines, last %q", len(r.Log), r.Log[len(r.Log)-1])
	}
	if n := len([]rune(r.Log[0])); n != runLogWidth+len("...") {
		t.Errorf("a long line is cut to the width: %d", n)
	}
	if !strings.HasSuffix(r.Error, "THE END") || len([]rune(r.Error)) != runErrorTail+len("...") {
		t.Errorf("an error keeps its end, where the exception is: %d chars", len([]rune(r.Error)))
	}
}

// Quiet successes of one script fold into a count, so page loads cannot push
// the run that broke out of view; past the newest runs, failures stay longest.
func TestRunsFoldAndFailuresOutlast(t *testing.T) {
	ok := AppRun{Kind: "data", Name: "list", Trigger: "page", OK: true}
	var runs []AppRun
	for i := 0; i < 50; i++ {
		runs = addRun(runs, ok)
	}
	if len(runs) != 1 || runs[0].Times != 50 {
		t.Fatalf("quiet successes of one script should fold into one entry: %d entries, %+v", len(runs), runs[0])
	}
	if folded := addRun(runs, AppRun{Kind: "data", Name: "list", Trigger: "page", OK: true, Log: []string{"x"}}); len(folded) != 2 {
		t.Errorf("a success that logged something is its own entry")
	}
	if folded := addRun(runs, AppRun{Kind: "data", Name: "other", Trigger: "page", OK: true}); len(folded) != 2 {
		t.Errorf("another script's success is its own entry")
	}

	runs = nil
	for i := 0; i < runsFailKeep+5; i++ {
		runs = addRun(runs, AppRun{Kind: "action", Name: "sync", Error: "boom", Log: []string{"try"}})
	}
	for i := 0; i < runsKeep*2; i++ {
		name := "a"
		if i%2 == 1 {
			name = "b" // alternating, so nothing folds
		}
		runs = addRun(runs, AppRun{Kind: "data", Name: name, OK: true})
	}
	if len(runs) != runsKeep+runsFailKeep {
		t.Fatalf("kept %d runs, want %d newest + %d failures", len(runs), runsKeep, runsFailKeep)
	}
	for _, r := range runs[runsKeep:] {
		if r.OK {
			t.Fatalf("past the newest runs only failures are kept: %+v", r)
		}
	}
}

// A failure from outside a script's run (an error in the page, an ask its
// agent could not answer) is filed on the app, and the same failure again
// folds into it with a count, so a page that throws on every poll does not
// push the runs out; another failure is an entry of its own.
func TestAProblemIsFiledAndItsRepeatsFold(t *testing.T) {
	runsDB(t)
	page := AppRun{Kind: "page", Name: "page", Trigger: "page", Error: "TypeError: x is undefined (line 4)"}
	RecordProblem("alice", "weather", page)
	RecordProblem("alice", "weather", page)
	RecordProblem("alice", "weather", AppRun{Kind: "ask", Name: "ask", Trigger: "page", Other: true, Error: "the app's agent could not answer"})
	runs := RecentRuns("alice", "weather")
	if len(runs) != 2 {
		t.Fatalf("runs: %+v", runs)
	}
	if r := runs[1]; r.Kind != "page" || r.OK || r.Times != 2 || r.At == "" {
		t.Errorf("the page error, twice: %+v", r)
	}
	if r := runs[0]; r.Kind != "ask" || !r.Other || r.Times != 1 {
		t.Errorf("the failed ask: %+v", r)
	}
	// A failure that logged something is its own entry: its lines differ.
	a := AppRun{Kind: "data", Name: "x", OK: false, Error: "boom", Log: []string{"one"}}
	if got := addRun([]AppRun{a}, a); len(got) != 2 {
		t.Errorf("failures with log lines folded: %d", len(got))
	}
}

// A run that ends well after half its limit or more is marked near it, with
// what it took; one that failed, a quick one, and a long run (no limit) are
// not. Marked runs fold only with marked ones, so a slow run is not hidden
// in a count of quick ones, nor a quick one under the mark.
func TestASlowRunIsMarkedNearItsLimit(t *testing.T) {
	runsDB(t)
	file := func(j Job, took time.Duration, err error) {
		tr := Track(&j)
		tr.start = time.Now().Add(-took)
		tr.Done(err)
	}
	src := Job{Owner: "alice", Slug: "lib", Kind: "data", Name: "library", Interactive: true}
	file(src, 71*time.Second, nil)
	runs := RecentRuns("alice", "lib")
	if len(runs) != 1 || !strings.HasPrefix(runs[0].NearLimit, "took 71s of its 90s limit: it is killed at the limit") {
		t.Fatalf("a slow run: %+v", runs)
	}
	file(src, 80*time.Second, nil)
	if runs = RecentRuns("alice", "lib"); len(runs) != 1 || runs[0].Times != 2 || !strings.HasPrefix(runs[0].NearLimit, "took 80s") {
		t.Errorf("two slow runs fold, the latest's time kept: %+v", runs)
	}
	file(src, time.Second, nil)
	if runs = RecentRuns("alice", "lib"); len(runs) != 2 || runs[0].NearLimit != "" || runs[1].NearLimit == "" {
		t.Errorf("a quick run after slow ones: %+v", runs)
	}
	ForgetRuns("alice", "lib")

	file(src, 71*time.Second, errors.New("killed"))
	agent := src
	agent.Caps = []string{"run_agent"}
	file(agent, 100*time.Second, nil)
	long := src
	long.Kind, long.Long = "action", true
	file(long, 10*time.Minute, nil)
	for _, r := range RecentRuns("alice", "lib") {
		if r.NearLimit != "" {
			t.Errorf("marked near its limit: %+v", r)
		}
	}
	file(agent, 160*time.Second, nil)
	if r := RecentRuns("alice", "lib")[0]; !strings.HasPrefix(r.NearLimit, "took 160s of its 300s limit") {
		t.Errorf("a source that may run an agent has the long limit: %+v", r)
	}
}
