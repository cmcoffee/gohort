// A project's checks while they run, and how the last run ended: for a page
// arriving mid-run to rejoin it, a page arriving after to say how it went,
// and Stop.
//
// Every run of a project's checks goes through here (the end of a turn, the
// check tool, a commit, a push, Run checks), one at a time per project: they
// build and test in the same checkout, and two at once would read each
// other's half-written output. A second waits for the first.
//
// Kept in memory, not stored: how a run ended matters to whoever is looking
// at the project now, and a restart ends any run that was going.
package anvil

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/core/checkrun"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

// keptOutcome is how long a finished run's outcome is shown.
const keptOutcome = time.Hour

// liveRun is one project's current or last run.
type liveRun struct {
	run    checkrun.Run
	cancel context.CancelFunc
	done   chan struct{} // closed when the run ends
}

type checksLive struct {
	mu   sync.Mutex
	runs map[string]*liveRun // by project id
}

var liveChecks = &checksLive{runs: map[string]*liveRun{}}

// begin waits for any run of project id to end (or ctx to), then registers a
// new one. The returned context ends on Stop; finish must be called with the
// run's outcome.
func (l *checksLive) begin(ctx context.Context, id string) (context.Context, *liveRun, error) {
	for {
		l.mu.Lock()
		cur := l.runs[id]
		if cur == nil || isClosed(cur.done) {
			ctx, cancel := context.WithCancel(ctx)
			lr := &liveRun{cancel: cancel, done: make(chan struct{}),
				run: checkrun.Run{State: checkrun.Running, Started: time.Now().UTC()}}
			l.runs[id] = lr
			l.mu.Unlock()
			return ctx, lr, nil
		}
		wait := cur.done
		l.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

func isClosed(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// update keeps r as lr's latest state.
func (l *checksLive) update(lr *liveRun, r checkrun.Run) {
	l.mu.Lock()
	lr.run = r
	l.mu.Unlock()
}

// finish keeps r as how lr ended and lets the next run start.
func (l *checksLive) finish(lr *liveRun, r checkrun.Run) {
	l.mu.Lock()
	lr.run = r
	l.mu.Unlock()
	lr.cancel()
	close(lr.done)
}

// stop ends project id's run at the stage running. It reports whether one
// was running.
func (l *checksLive) stop(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cur := l.runs[id]
	if cur == nil || isClosed(cur.done) {
		return false
	}
	cur.cancel()
	return true
}

// state is project id's run as ActionList's progress source reads it:
// {progress} while it runs, {outcome} for a while after, and the run.
func (l *checksLive) state(id string, now time.Time) map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	cur := l.runs[id]
	if cur == nil {
		return map[string]any{}
	}
	r := cur.run
	r.Stages = append([]checkrun.Result(nil), r.Stages...)
	if !isClosed(cur.done) {
		line := "starting"
		if len(r.Stages) > 0 {
			line = r.Progress(now)
		}
		return map[string]any{"progress": "Checks " + line, "run": r}
	}
	if now.Sub(r.Ended) > keptOutcome {
		return map[string]any{}
	}
	return map[string]any{"outcome": "Checks: " + r.Progress(now) + " " + ago(now.Sub(r.Ended)), "run": r}
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	}
	return fmt.Sprintf("%d h ago", int(d.Hours()))
}

// handleChecksState is a project's run as Run checks, Commit and Publish
// read it while they wait, and a page arriving reads it to rejoin.
func (T *Anvil) handleChecksState(c *jsonapi.Call) (any, error) {
	p, err := T.projectOf(c)
	if err != nil {
		return nil, err
	}
	return liveChecks.state(p.ID, time.Now()), nil
}

// handleChecksRun runs every one of a project's checks, for whoever may
// change it. It answers at once: the run outlives the page that asked.
func (T *Anvil) handleChecksRun(c *jsonapi.Call, _ struct{}) (any, error) {
	p, err := T.projectOf(c)
	if err != nil {
		return nil, err
	}
	isAdmin := callerIsAdmin(c.R)
	if !writeAllowed(p, c.User, isAdmin) {
		return nil, jsonapi.Forbidden("you may read this project, not run its checks")
	}
	stages := p.stages()
	if len(stages) == 0 {
		return nil, jsonapi.BadRequest("this project has no checks")
	}
	tc, err := buttonCtx(p, c.User, isAdmin)
	if err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	go tc.runStages(context.WithoutCancel(c.R.Context()), stages, checkrun.AtRequest)
	return map[string]any{"running": true, "message": fmt.Sprintf("Running %d checks.", len(stages))}, nil
}

// handleChecksStop ends a project's run at the stage running, for whoever
// may change the project: a turn's, a commit's or a button's.
func (T *Anvil) handleChecksStop(c *jsonapi.Call, _ struct{}) (any, error) {
	p, err := T.projectOf(c)
	if err != nil {
		return nil, err
	}
	if !writeAllowed(p, c.User, callerIsAdmin(c.R)) {
		return nil, jsonapi.Forbidden("you may read this project, not stop its checks")
	}
	if !liveChecks.stop(p.ID) {
		return map[string]any{"message": "No checks are running."}, nil
	}
	return map[string]any{"message": "Stopping the checks."}, nil
}

// checkNames is each project's checks by name, for the projects whose
// checks the person may run: the Run menu offers Run checks for those.
func checkNames(projects []Project, user string, isAdmin bool) map[string][]string {
	out := map[string][]string{}
	for _, p := range projects {
		if !writeAllowed(p, user, isAdmin) {
			continue
		}
		for _, s := range p.stages() {
			out[p.ID] = append(out[p.ID], s.Name)
		}
	}
	return out
}

// checksProgress is where a Commit or Publish form reads the run it waits
// on, and stops it, when that moment has checks to wait on, and the
// person's way past them.
func checksProgress(f *ui.FormPanel, p Project, moment string) {
	if len(gating(p.stages(), moment)) == 0 {
		return
	}
	f.ProgressSource = "api/project/" + p.ID + "/checks"
	f.CancelTo = "api/project/" + p.ID + "/checks/stop"
	f.Fields = append(f.Fields, ui.FormField{Field: "skip_checks", Type: "toggle", Label: "Skip the checks",
		Help: skipChecksHelp[moment]})
}

// skipChecksHelp is what skipping a moment's checks does, said under the
// switch.
var skipChecksHelp = map[string]string{
	checkrun.AtCommit:  "Commit without running them, for work in progress while one is red. The commit message says they were skipped.",
	checkrun.AtPublish: "Push without running them. A commit made here says they were skipped.",
}
