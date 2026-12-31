// An app project's install while it runs, and how the last one ended.
//
// An install merges what was saved to the app since the checkout took it,
// builds the app, runs its checks (scripts, then its page in a browser),
// saves it and commits: long enough to watch, and long enough that a person
// goes elsewhere meanwhile. It ran on the request, behind a button reading
// "Installing...": a page left mid-install took the install's context with
// it, and one coming back showed nothing of it.
//
// So an install runs in the background, one at a time per project, and says
// where it is (bgrun.ReportTaskProgress, which the install's own steps
// report through). The page polls its state: a page arriving mid-install
// rejoins it, and one arriving after it ended is told how it went.
//
// Kept in memory, not stored, as a check run is (checks_live.go): it matters
// to whoever is looking at the project now, and a restart ends any install
// that was going.
package anvil

import (
	"context"
	"fmt"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/bgrun"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// installRun is one project's current or last install.
type installRun struct {
	started time.Time
	line    string // where it is, as its steps last said
	newApp  bool   // installing the project as a new app
	ended   time.Time
	result  installResult
	done    chan struct{}
}

// installResult is how an install ended: whether the app went in, what the
// install said, and what is wrong with an app that went in broken.
type installResult struct {
	ok      bool
	message string
	broken  string
}

type installsLive struct {
	mu   sync.Mutex
	runs map[string]*installRun // by project id
}

var liveInstalls = &installsLive{runs: map[string]*installRun{}}

// begin registers an install of project id, or reports false while one is
// running.
func (l *installsLive) begin(id string, newApp bool) (*installRun, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if cur := l.runs[id]; cur != nil && !isClosed(cur.done) {
		return nil, false
	}
	r := &installRun{started: time.Now(), newApp: newApp, done: make(chan struct{})}
	l.runs[id] = r
	return r, true
}

// report keeps line as where r is.
func (l *installsLive) report(r *installRun, line string) {
	l.mu.Lock()
	r.line = line
	l.mu.Unlock()
}

// finish keeps how r ended and lets the next install start.
func (l *installsLive) finish(r *installRun, res installResult) {
	l.mu.Lock()
	r.ended, r.result = time.Now(), res
	l.mu.Unlock()
	close(r.done)
}

// state is project id's install as the page's Install button reads it:
// {progress} for the whole run, so a page arriving at any moment of it
// rejoins; {outcome, ok, broken} for a while after.
func (l *installsLive) state(id string, now time.Time) map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.runs[id]
	if r == nil {
		return map[string]any{}
	}
	if !isClosed(r.done) {
		line := r.line
		if line == "" {
			line = "starting"
		}
		return map[string]any{"progress": fmt.Sprintf("Installing: %s - %ds", line, int(now.Sub(r.started).Seconds())),
			"new_app": r.newApp}
	}
	if now.Sub(r.ended) > keptOutcome {
		return map[string]any{}
	}
	out := map[string]any{"outcome": r.result.message, "ok": r.result.ok, "new_app": r.newApp, "ended": r.ended.UTC()}
	if r.result.broken != "" {
		out["broken"] = r.result.broken
	}
	return out
}

// installEnded is how an install that returned msg and err ended.
func installEnded(msg string, err error) installResult {
	if b, ok := savedBroken(err); ok {
		return installResult{ok: true, message: msg, broken: b.Problem}
	}
	if err != nil {
		return installResult{message: "Not installed: " + err.Error()}
	}
	return installResult{ok: true, message: msg}
}

// runInstall runs install in the background as project id's install: on a
// context the request's ending does not end, with its steps reporting where
// it is. It answers at once, or says one is already running.
func (l *installsLive) runInstall(ctx context.Context, id string, newApp bool, install func(ctx context.Context) installResult) (any, error) {
	r, ok := l.begin(id, newApp)
	if !ok {
		return nil, jsonapi.Status(409, "an install of this project is already running")
	}
	ctx = bgrun.WithTaskProgress(context.WithoutCancel(ctx), func(line string) { l.report(r, line) })
	go func() {
		finished := false
		defer func() {
			if v := recover(); v != nil {
				Log("[anvil] install of %s stopped: %v", id, v)
			}
			if !finished {
				l.finish(r, installResult{message: "Not installed: the install stopped on an internal error."})
			}
		}()
		res := install(ctx)
		finished = true
		l.finish(r, res)
	}()
	return map[string]any{"running": true, "message": "Installing."}, nil
}

// handleInstallState is a project's install, for whoever may open the
// project: the Install dialog polls it, and a page arriving reads it to
// rejoin.
func (T *Anvil) handleInstallState(c *jsonapi.Call) (any, error) {
	p, err := T.projectOf(c)
	if err != nil {
		return nil, err
	}
	return liveInstalls.state(p.ID, time.Now()), nil
}
