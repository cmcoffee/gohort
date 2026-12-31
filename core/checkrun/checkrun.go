// Package checkrun runs a project's checks: an ordered list of stages, each
// run only when every one before it passed, each reported on its own, so a
// red build says it was the build and a red test run says which test
// (docs/design/qa-pipeline.md).
//
// It names no app. A caller hands Execute how to run a stage (its sandbox,
// its operator's commands) and where to report a run as it goes, and decides
// what a red run stops: a turn ending, a commit, a push.
//
// A subpackage rather than more of core: it speaks no core type, and core is
// at its export ceiling.
package checkrun

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Kinds of stage.
const (
	// KindCommand runs a command in the caller's sandbox.
	KindCommand = "command"
	// KindAction runs one of the caller's operator-written commands, named
	// by ActionID. A stage never carries a host command of its own.
	KindAction = "action"
)

// Moments a stage gates. They are cumulative: a stage that gates the end of
// a turn also gates a commit and a push, and one that gates a commit also
// gates a push. A stage at AtRequest gates nothing and runs only when asked.
const (
	AtTurn    = "turn"
	AtCommit  = "commit"
	AtPublish = "publish"
	AtRequest = "request"
)

// order places each gating moment; a stage gates moment m when its own
// moment comes at or before it.
var order = map[string]int{AtTurn: 1, AtCommit: 2, AtPublish: 3}

const (
	// MaxStages bounds a project's list.
	MaxStages = 12
	// MaxCommand bounds a command stage's command, as a project's check is.
	MaxCommand = 2000
	// MaxName bounds a stage's name.
	MaxName = 60
	// MaxTimeout bounds a stage's own limit.
	MaxTimeout = 3600
)

// Stage is one step of a project's checks.
type Stage struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Command is a KindCommand stage's command.
	Command string `json:"command,omitempty"`
	// ActionID names a KindAction stage's operator command.
	ActionID string `json:"action_id,omitempty"`
	// When is the first moment the stage gates (AtTurn, AtCommit, AtPublish)
	// or AtRequest. Empty: the kind's default (DefaultWhen).
	When string `json:"when,omitempty"`
	// TimeoutSec is the stage's own limit; 0 leaves it to the caller.
	TimeoutSec int `json:"timeout_sec,omitempty"`
}

// DefaultWhen is the moment a stage of kind gates when it names none: a
// command at the end of a turn, as a project's check does; a host command
// before a commit, since it is slow or acts on the host and should not run
// after every edit.
func DefaultWhen(kind string) string {
	if kind == KindAction {
		return AtCommit
	}
	return AtTurn
}

// Moment is the first moment s gates, or AtRequest.
func (s Stage) Moment() string {
	if s.When == "" {
		return DefaultWhen(s.Kind)
	}
	return s.When
}

// Gates reports whether s runs before moment m goes ahead.
func (s Stage) Gates(m string) bool {
	at, ok := order[s.Moment()]
	want, known := order[m]
	return ok && known && at <= want
}

// Timeout is s's limit, or def when it sets none.
func (s Stage) Timeout(def time.Duration) time.Duration {
	if s.TimeoutSec > 0 {
		return time.Duration(s.TimeoutSec) * time.Second
	}
	return def
}

// Normalize trims a list as it arrives from an editor and refuses the
// shapes that cannot run, so a broken stage is caught when it is saved
// rather than when a commit waits on it. Rows left wholly blank are dropped.
// What a KindAction stage names is the caller's to check.
func Normalize(in []Stage) ([]Stage, error) {
	var out []Stage
	for _, s := range in {
		s.Name = strings.TrimSpace(s.Name)
		s.Kind = strings.TrimSpace(s.Kind)
		s.Command = strings.TrimSpace(s.Command)
		s.ActionID = strings.TrimSpace(s.ActionID)
		s.When = strings.TrimSpace(s.When)
		if s.Name == "" && s.Command == "" && s.ActionID == "" {
			continue
		}
		if s.Kind == "" {
			s.Kind = KindCommand
		}
		switch s.Kind {
		case KindCommand:
			s.ActionID = ""
			if s.Command == "" {
				return nil, fmt.Errorf("the check %q has no command", label(s))
			}
			if len(s.Command) > MaxCommand {
				return nil, fmt.Errorf("the check %q has a command over %d characters", label(s), MaxCommand)
			}
		case KindAction:
			s.Command = ""
			if s.ActionID == "" {
				return nil, fmt.Errorf("the check %q names no command to run", label(s))
			}
		default:
			return nil, fmt.Errorf("the check %q is of an unknown kind (%s)", label(s), s.Kind)
		}
		switch s.When {
		case "", AtTurn, AtCommit, AtPublish, AtRequest:
		default:
			return nil, fmt.Errorf("the check %q runs at an unknown moment (%s)", label(s), s.When)
		}
		if s.Name == "" {
			s.Name = label(s)
		}
		if len(s.Name) > MaxName {
			return nil, fmt.Errorf("the check %q has a name over %d characters", s.Name[:MaxName], MaxName)
		}
		if s.TimeoutSec < 0 || s.TimeoutSec > MaxTimeout {
			return nil, fmt.Errorf("the check %q has a time limit outside 0 to %d seconds", s.Name, MaxTimeout)
		}
		out = append(out, s)
	}
	if len(out) > MaxStages {
		return nil, fmt.Errorf("a project may have at most %d checks", MaxStages)
	}
	return out, nil
}

// label names a stage that has no name of its own: the start of its command.
func label(s Stage) string {
	if s.Name != "" {
		return s.Name
	}
	name := s.Command
	if name == "" {
		name = s.ActionID
	}
	if len(name) > 40 {
		name = name[:40]
	}
	return name
}

// States of a stage and of a run.
const (
	Pending = "pending"
	Running = "running"
	Passed  = "passed"
	Failed  = "failed"
	Stopped = "stopped"
	// Skipped is a stage after a red one: it did not run.
	Skipped = "skipped"
)

// Result is one stage of a run.
type Result struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	State  string `json:"state"`
	Output string `json:"output,omitempty"`
	// Started is set once the stage begins, Took once it ends (seconds).
	Started time.Time `json:"started,omitempty"`
	Took    float64   `json:"took,omitempty"`
}

// Run is one pass over a project's checks.
type Run struct {
	Moment  string    `json:"moment"`
	State   string    `json:"state"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended,omitempty"`
	Stages  []Result  `json:"stages"`
}

// Failed is the stage that ended the run red, if one did.
func (r Run) Failed() (Result, bool) {
	for _, s := range r.Stages {
		if s.State == Failed || s.State == Stopped {
			return s, true
		}
	}
	return Result{}, false
}

// Done is how many stages have finished, passed or not.
func (r Run) Done() int {
	n := 0
	for _, s := range r.Stages {
		if s.State == Passed || s.State == Failed || s.State == Stopped {
			n++
		}
	}
	return n
}

// Progress is the run in one line: "2 of 4: Tests - 41s" while it runs,
// how it ended once it has.
func (r Run) Progress(now time.Time) string {
	total := len(r.Stages)
	switch r.State {
	case Passed:
		return fmt.Sprintf("All %d passed", total)
	case Failed, Stopped:
		if s, ok := r.Failed(); ok {
			return fmt.Sprintf("%s %s (%d of %d)", s.Name, s.State, r.Done(), total)
		}
	}
	for i, s := range r.Stages {
		if s.State == Running {
			return fmt.Sprintf("%d of %d: %s - %ds", i+1, total, s.Name, int(now.Sub(s.Started).Seconds()))
		}
	}
	return fmt.Sprintf("%d of %d", r.Done(), total)
}

// Do runs one stage and says whether it passed, with its output.
type Do func(ctx context.Context, s Stage) (ok bool, output string)

// Execute runs stages in order for moment. A stage starts only when every
// one before it passed; a red one leaves the rest Skipped. A context that
// ends (Stop, or the caller giving up) ends the run at the stage running,
// which is marked Stopped. report, when set, is handed a copy of the run as
// each stage starts (with how the ones before it went) and once as the run
// ends, so a caller can draw it live; it must not keep the slice it is
// handed past the call.
func Execute(ctx context.Context, stages []Stage, moment string, do Do, report func(Run)) Run {
	run := Run{Moment: moment, State: Running, Started: time.Now().UTC()}
	for _, s := range stages {
		run.Stages = append(run.Stages, Result{Name: s.Name, Kind: s.Kind, State: Pending})
	}
	send := func() {
		if report != nil {
			c := run
			c.Stages = append([]Result(nil), run.Stages...)
			report(c)
		}
	}
	red := false
	for i, s := range stages {
		if red {
			run.Stages[i].State = Skipped
			continue
		}
		if ctx.Err() != nil {
			run.Stages[i].State = Stopped
			red = true
			continue
		}
		start := time.Now()
		run.Stages[i].State = Running
		run.Stages[i].Started = start.UTC()
		send()
		ok, out := do(ctx, s)
		run.Stages[i].Output = out
		run.Stages[i].Took = time.Since(start).Round(100 * time.Millisecond).Seconds()
		switch {
		case ctx.Err() != nil:
			run.Stages[i].State = Stopped
			red = true
		case ok:
			run.Stages[i].State = Passed
		default:
			run.Stages[i].State = Failed
			red = true
		}
	}
	run.Ended = time.Now().UTC()
	run.State = Passed
	if f, ok := run.Failed(); ok {
		run.State = f.State
	}
	send()
	return run
}
