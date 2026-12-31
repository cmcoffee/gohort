package checkrun

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A stage gates the moment it names and every one after it; one that runs
// only when asked gates none; a stage that names no moment takes its kind's.
func TestAStageGatesItsMomentAndEveryOneAfterIt(t *testing.T) {
	cases := []struct {
		s                     Stage
		turn, commit, publish bool
	}{
		{Stage{Kind: KindCommand, When: AtTurn}, true, true, true},
		{Stage{Kind: KindCommand, When: AtCommit}, false, true, true},
		{Stage{Kind: KindCommand, When: AtPublish}, false, false, true},
		{Stage{Kind: KindCommand, When: AtRequest}, false, false, false},
		{Stage{Kind: KindCommand}, true, true, true},
		{Stage{Kind: KindAction}, false, true, true},
	}
	for _, c := range cases {
		if c.s.Gates(AtTurn) != c.turn || c.s.Gates(AtCommit) != c.commit || c.s.Gates(AtPublish) != c.publish {
			t.Errorf("%+v gates turn=%v commit=%v publish=%v", c.s, c.s.Gates(AtTurn), c.s.Gates(AtCommit), c.s.Gates(AtPublish))
		}
		if c.s.Gates(AtRequest) || c.s.Gates("") {
			t.Errorf("%+v gates a moment that is not one", c.s)
		}
	}
}

func three() []Stage {
	return []Stage{{Name: "Build"}, {Name: "Tests"}, {Name: "Lint"}}
}

// Each stage runs only when every one before it passed: a red one leaves
// the rest unrun, and the run is red, naming it.
func TestARedStageLeavesTheRestUnrun(t *testing.T) {
	var ran []string
	run := Execute(context.Background(), three(), AtCommit, func(_ context.Context, s Stage) Outcome {
		ran = append(ran, s.Name)
		return Outcome{OK: s.Name != "Tests", Output: s.Name + " said so"}
	}, nil)
	if strings.Join(ran, ",") != "Build,Tests" {
		t.Errorf("ran %v", ran)
	}
	want := []string{Passed, Failed, Skipped}
	for i, s := range run.Stages {
		if s.State != want[i] {
			t.Errorf("stage %d is %s, want %s", i, s.State, want[i])
		}
	}
	f, ok := run.Failed()
	if run.State != Failed || !ok || f.Name != "Tests" || f.Output != "Tests said so" {
		t.Errorf("run %s, failed %+v %v", run.State, f, ok)
	}
	if run.Moment != AtCommit || run.Ended.IsZero() {
		t.Errorf("run %+v", run)
	}
}

// Every stage passing is a passing run.
func TestARunPassesWhenEveryStagePasses(t *testing.T) {
	run := Execute(context.Background(), three(), AtTurn, func(context.Context, Stage) Outcome { return Outcome{OK: true} }, nil)
	if run.State != Passed || run.Done() != 3 {
		t.Errorf("run %s, %d done", run.State, run.Done())
	}
	if _, ok := run.Failed(); ok {
		t.Error("a passing run names a failed stage")
	}
}

// Stop ends the run at the stage running, which is marked stopped, not
// failed; nothing after it starts.
func TestAStoppedRunEndsAtTheStageRunning(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var ran []string
	run := Execute(ctx, three(), AtCommit, func(ctx context.Context, s Stage) Outcome {
		ran = append(ran, s.Name)
		if s.Name == "Tests" {
			cancel()
			return Outcome{Output: "killed"}
		}
		return Outcome{OK: true}
	}, nil)
	if strings.Join(ran, ",") != "Build,Tests" {
		t.Errorf("ran %v", ran)
	}
	if run.State != Stopped || run.Stages[1].State != Stopped || run.Stages[2].State != Skipped {
		t.Errorf("run %s, stages %+v", run.State, run.Stages)
	}
	// Stopped before it began: the first stage never starts.
	run = Execute(ctx, three(), AtCommit, func(context.Context, Stage) Outcome {
		t.Error("a stage started on a stopped run")
		return Outcome{OK: true}
	}, nil)
	if run.State != Stopped || run.Stages[0].State != Stopped {
		t.Errorf("run %s, stages %+v", run.State, run.Stages)
	}
}

// A run is reported as each stage starts, with how the ones before it went,
// and once as it ends: a caller drawing it sees every change and no
// repeats.
func TestARunIsReportedAsEachStageStartsAndAsItEnds(t *testing.T) {
	var seen []Run
	Execute(context.Background(), three(), AtTurn, func(context.Context, Stage) Outcome { return Outcome{OK: true} },
		func(r Run) { seen = append(seen, r) })
	if len(seen) != 4 {
		t.Fatalf("%d reports, want 4", len(seen))
	}
	if seen[0].Stages[0].State != Running || seen[0].Stages[1].State != Pending || seen[0].Stages[0].Started.IsZero() {
		t.Errorf("first report %+v", seen[0].Stages)
	}
	if seen[1].Stages[0].State != Passed || seen[1].Stages[1].State != Running {
		t.Errorf("second report %+v", seen[1].Stages)
	}
	if last := seen[3]; last.State != Passed || last.Ended.IsZero() {
		t.Errorf("last report %+v", last)
	}
	// A report is a copy: what one caller keeps does not change under it.
	if seen[0].Stages[0].State != Running {
		t.Error("a later report changed an earlier one")
	}
}

// The run in one line: which stage of how many, and for how long, while it
// runs; how it ended once it has.
func TestARunsProgressSaysHowFarAlong(t *testing.T) {
	now := time.Now()
	r := Run{State: Running, Stages: []Result{
		{Name: "Build", State: Passed},
		{Name: "Tests", State: Running, Started: now.Add(-41 * time.Second)},
		{Name: "Lint", State: Pending},
	}}
	if got := r.Progress(now); got != "2 of 3: Tests - 41s" {
		t.Errorf("%q", got)
	}
	r.State, r.Stages[1].State, r.Stages[2].State = Failed, Failed, Skipped
	if got := r.Progress(now); got != "Tests failed (2 of 3)" {
		t.Errorf("%q", got)
	}
	r.State = Passed
	if got := r.Progress(now); got != "All 3 passed" {
		t.Errorf("%q", got)
	}
}

// A list is trimmed as it is saved, blank rows dropped and a nameless stage
// named for its command; a stage that cannot run is refused when it is
// saved, not when a commit waits on it.
func TestAStageThatCannotRunIsRefusedWhenSaved(t *testing.T) {
	got, err := Normalize([]Stage{
		{Name: "  ", Command: "  "},
		{Command: "  go vet ./...  ", ActionID: "stray"},
		{Name: "Deploy", Kind: KindAction, ActionID: " qa ", Command: "stray", When: AtPublish},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "go vet ./..." || got[0].Kind != KindCommand || got[0].ActionID != "" ||
		got[1].ActionID != "qa" || got[1].Command != "" {
		t.Errorf("%+v", got)
	}
	bad := map[string][]Stage{
		"no command":     {{Name: "Tests"}},
		"no action":      {{Name: "Deploy", Kind: KindAction}},
		"unknown kind":   {{Name: "X", Kind: "shell", Command: "x"}},
		"unknown moment": {{Name: "X", Command: "x", When: "nightly"}},
		"long command":   {{Name: "X", Command: strings.Repeat("x", MaxCommand+1)}},
		"long name":      {{Name: strings.Repeat("n", MaxName+1), Command: "x"}},
		"timeout":        {{Name: "X", Command: "x", TimeoutSec: MaxTimeout + 1}},
		"negative":       {{Name: "X", Command: "x", TimeoutSec: -1}},
	}
	for why, in := range bad {
		if _, err := Normalize(in); err == nil {
			t.Errorf("%s: accepted", why)
		}
	}
	var many []Stage
	for i := 0; i <= MaxStages; i++ {
		many = append(many, Stage{Command: "x"})
	}
	if _, err := Normalize(many); err == nil {
		t.Error("a list over the limit was accepted")
	}
}

// A review that could not say is not reviewed where nothing waits on the
// run, and the stages after it still run; before a commit or a push it is
// red, so neither goes ahead on a check nobody made.
func TestAStageThatCannotSayIsRedOnlyWhereSomethingWaits(t *testing.T) {
	unsure := func(_ context.Context, s Stage) Outcome {
		if s.Name == "Tests" {
			return Outcome{OK: true, Output: "could not review: model down", Unsure: true}
		}
		return Outcome{OK: true}
	}
	for _, m := range []string{AtTurn, AtRequest} {
		run := Execute(context.Background(), three(), m, unsure, nil)
		if run.State != Unreviewed || run.Stages[1].State != Unreviewed || run.Stages[2].State != Passed {
			t.Errorf("%s: %+v", m, run)
		}
		if _, red := run.Failed(); red {
			t.Errorf("%s: a stage that could not say must not be red", m)
		}
		if got := run.Progress(time.Now()); got != "Tests not reviewed (3 of 3)" {
			t.Errorf("%s: progress %q", m, got)
		}
	}
	for _, m := range []string{AtCommit, AtPublish} {
		run := Execute(context.Background(), three(), m, unsure, nil)
		if run.State != Failed || run.Stages[1].State != Failed || run.Stages[2].State != Skipped {
			t.Errorf("%s: %+v", m, run)
		}
	}
}

// A review stage keeps its rules and model, waits for a commit unless told
// otherwise, and is refused without rules or on a model it cannot run on.
func TestAReviewStageIsSavedWithItsRules(t *testing.T) {
	got, err := Normalize([]Stage{
		{Kind: KindReview, Rules: "  no secrets in code  ", Model: " lead ", Command: "stray", ActionID: "stray"},
		{Name: "Style", Kind: KindReview, Rules: "short functions", Model: ModelWorker},
		{Name: "Tests", Command: "go test ./...", Rules: "stray", Model: ModelLead},
		{Kind: KindReview, Rules: "only rules"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got[3].Rules != "only rules" || got[0].Name != "Review" || got[0].Rules != "no secrets in code" || got[0].Model != ModelLead ||
		got[0].Command != "" || got[0].ActionID != "" || got[1].Model != "" || got[2].Rules != "" || got[2].Model != "" {
		t.Errorf("%+v", got)
	}
	if got[0].Moment() != AtCommit || got[2].Moment() != AtTurn {
		t.Errorf("a review waits for a commit, a command for the end of a turn: %s %s", got[0].Moment(), got[2].Moment())
	}
	bad := map[string][]Stage{
		"no rules":      {{Name: "R", Kind: KindReview}},
		"long rules":    {{Name: "R", Kind: KindReview, Rules: strings.Repeat("r", MaxRules+1)}},
		"unknown model": {{Name: "R", Kind: KindReview, Rules: "r", Model: "judge"}},
	}
	for why, in := range bad {
		if _, err := Normalize(in); err == nil {
			t.Errorf("%s: accepted", why)
		}
	}
}
