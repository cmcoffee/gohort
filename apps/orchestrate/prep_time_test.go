package orchestrate

import (
	"strings"
	"testing"
	"time"
)

// The clock reports once. The loop calls a model many times per turn and only
// the first one has a person waiting on it.
func TestPrepClockReportsOnce(t *testing.T) {
	p := startPrepClock()
	p.mark("recall", 4229*time.Millisecond)
	p.done()
	if !p.logged {
		t.Fatal("first done() did not report")
	}
	before := len(p.marks)
	p.done()
	if len(p.marks) != before {
		t.Fatal("a second done() changed the record")
	}
}

// A nil clock is the normal case off the live send path — a fire, a dispatch, a
// test. Every method has to tolerate it or each caller grows a branch.
func TestNilPrepClockIsSafe(t *testing.T) {
	var p *prepClock
	p.mark("recall", time.Second)
	p.done()
}

// The remainder is the point: what nobody measured shows up as the gap between
// the total and the parts, which is where the next slow phase will be.
func TestUnmeasuredTimeIsReportedNotHidden(t *testing.T) {
	p := &prepClock{received: time.Now().Add(-3 * time.Second)}
	p.mark("recall", 100*time.Millisecond)
	var line string
	p.render(func(s string) { line = s })
	if !strings.Contains(line, "recall 100ms") {
		t.Fatalf("named phase missing: %s", line)
	}
	if !strings.Contains(line, "other 2.9s") {
		t.Fatalf("unmeasured time not surfaced: %s", line)
	}
}

// Phases can run concurrently and outrun the wall clock. That must not print a
// negative remainder.
func TestConcurrentPhasesDoNotGoNegative(t *testing.T) {
	p := &prepClock{received: time.Now().Add(-100 * time.Millisecond)}
	p.mark("a", time.Second)
	p.mark("b", time.Second)
	var line string
	p.render(func(s string) { line = s })
	if strings.Contains(line, "-") {
		t.Fatalf("negative remainder: %s", line)
	}
	if !strings.Contains(line, "other 0s") {
		t.Fatalf("remainder should floor at zero: %s", line)
	}
}

// A step that takes long enough to be felt is named on the prep line, after
// the phases and apart from them: steps nest, so counting them in the phases'
// sum would take the same wait off "other" twice. A quick step is not named.
func TestASlowStepIsNamedApartFromThePhases(t *testing.T) {
	old := prepStepSlow
	prepStepSlow = 20 * time.Millisecond
	t.Cleanup(func() { prepStepSlow = old })

	p := &prepClock{received: time.Now().Add(-3 * time.Second)}
	p.mark("tools", time.Second)
	end := p.step("source kind/item")
	time.Sleep(30 * time.Millisecond)
	end()
	p.step("quick")()

	var line string
	p.render(func(s string) { line = s })
	// 3s since received, plus the step's own sleep, less the 1s phase: about
	// 2.03s. Had the step been counted it would be about 2s less 30ms.
	if !strings.Contains(line, "other 2.0") || strings.Contains(line, "other 1.9") {
		t.Errorf("a slow step changed the phases' arithmetic: %s", line)
	}
	if !strings.Contains(line, "; slow steps: source kind/item ") {
		t.Errorf("the slow step is not named: %s", line)
	}
	if strings.Contains(line, "quick") {
		t.Errorf("a quick step was named: %s", line)
	}
}

// A run with no person waiting has no clock, and its steps are still timed for
// the log: a nil clock's step must neither panic nor record anywhere.
func TestANilClocksStepIsSafe(t *testing.T) {
	old := prepStepSlow
	prepStepSlow = 0
	t.Cleanup(func() { prepStepSlow = old })
	var p *prepClock
	p.step("source kind/item")()
	if !timedOK(p, "read request", func() bool { return true }) {
		t.Error("timedOK lost its phase's answer")
	}
	ran := false
	timedDo(p, "network", func() { ran = true })
	if !ran {
		t.Error("timedDo did not run its phase")
	}
}

// No slow step, no clause: the line reads as it did before steps existed.
func TestNoSlowStepsLeavesTheLineAsItWas(t *testing.T) {
	p := &prepClock{received: time.Now()}
	var line string
	p.render(func(s string) { line = s })
	if strings.Contains(line, "slow steps") {
		t.Errorf("an empty slow-steps clause: %s", line)
	}
}
