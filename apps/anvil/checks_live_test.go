package anvil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/checkrun"
	"github.com/cmcoffee/gohort/core/ui"
)

// withChecks saves stages onto a user's project.
func withChecks(t *testing.T, T *Anvil, user string, p Project, stages ...checkrun.Stage) Project {
	t.Helper()
	p.Checks = stages
	T.saveProject(UserDB(T.DB, user), p)
	return p
}

// The Commit button commits only once the checks a commit waits on pass,
// and a red one says which and why, with nothing committed.
func TestTheCommitButtonWaitsOnItsChecks(t *testing.T) {
	T, serve := bundleRoutes(t)
	p, base := startNew(t, T, serve, "alice", "Fresh")
	withChecks(t, T, "alice", p, checkrun.Stage{Name: "Tests", Kind: checkrun.KindCommand, Command: "echo no-ok-file; test -f ok.txt", When: checkrun.AtCommit})
	head, _ := runGit(base, "rev-parse", "HEAD")
	mustWrite(t, filepath.Join(base, "main.go"), "package main\n")
	api := "/api/project/" + p.ID + "/commit"

	w := postJSON(serve, "alice", api, `{"message":"Add main"}`)
	if w.Code != 409 || !strings.Contains(w.Body.String(), `Not committed: the check "Tests" failed`) || !strings.Contains(w.Body.String(), "no-ok-file") {
		t.Fatalf("a red check: %d %s", w.Code, w.Body.String())
	}
	if now, _ := runGit(base, "rev-parse", "HEAD"); now != head {
		t.Error("a commit was made past a red check")
	}
	mustWrite(t, filepath.Join(base, "ok.txt"), "ok\n")
	if w := postJSON(serve, "alice", api, `{"message":"Add main"}`); w.Code != 200 {
		t.Fatalf("a green check: %d %s", w.Code, w.Body.String())
	}
	// A page arriving afterwards reads how the run went.
	var st map[string]any
	json.Unmarshal(serve("alice", "GET", "/api/project/"+p.ID+"/checks", nil, "").Body.Bytes(), &st)
	if out, _ := st["outcome"].(string); !strings.HasPrefix(out, "Checks: All 1 passed") {
		t.Errorf("the kept outcome: %v", st)
	}
}

// A push waits on its own checks and on a commit's, before the commit it
// may make and before anything is sent.
func TestAPushWaitsOnItsChecksAndACommits(t *testing.T) {
	T, serve := bundleRoutes(t)
	p, base := startNew(t, T, serve, "root", "Fresh")
	withChecks(t, T, "root", p, checkrun.Stage{Name: "Mutants", Kind: checkrun.KindCommand, Command: "false", When: checkrun.AtCommit})
	remote := bareRepo(t)
	head, _ := runGit(base, "rev-parse", "HEAD")
	mustWrite(t, filepath.Join(base, "a.go"), "package a\n")
	w := postJSON(serve, "root", "/api/project/"+p.ID+"/publish", `{"push_url":"`+remote+`","message":"Add a"}`)
	if w.Code != 409 || !strings.Contains(w.Body.String(), `Not pushed: the check "Mutants" failed`) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if got := remoteLog(t, remote, "main"); got != nil {
		t.Errorf("sent past a red check: %q", got)
	}
	if now, _ := runGit(base, "rev-parse", "HEAD"); now != head {
		t.Error("committed past a red check")
	}
}

// The assistant's commit waits on the same checks; one that runs a command
// the assistant may not run makes the commit the person's.
func TestTheAssistantCommitsOnlyPastItsChecks(t *testing.T) {
	T, _ := appProjectWorld(t)
	udb := UserDB(T.DB, "root")
	p := Project{ID: UUIDv4(), Name: "tool", Kind: KindClone, Owner: "root", Source: sourceNew,
		Actions: []ProjectAction{{ID: "qa", Label: "QA", Command: "touch deployed"}}}
	base, _ := p.baseDir()
	os.MkdirAll(base, 0o700)
	runGit(base, "init", "-q")
	mustWrite(t, filepath.Join(base, "a.txt"), "one\n")
	commitCheckout(base, "root", "Start")
	head, _ := runGit(base, "rev-parse", "HEAD")

	commitWith := func(stages ...checkrun.Stage) error {
		p.Checks = stages
		c := &toolCtx{user: "root", isAdmin: true, udb: udb, project: p, base: base, sessionID: "s1"}
		mustWrite(t, filepath.Join(base, "a.txt"), "two\n")
		_, err := turnTool(c, "commit").Handler(context.Background(), map[string]any{"message": "Two"})
		return err
	}
	err := commitWith(checkrun.Stage{Name: "Tests", Kind: checkrun.KindCommand, Command: "exit 1", When: checkrun.AtCommit})
	if err == nil || !strings.Contains(err.Error(), `the check "Tests" failed, so nothing was committed`) {
		t.Errorf("a red check: %v", err)
	}
	err = commitWith(checkrun.Stage{Name: "QA", Kind: checkrun.KindAction, ActionID: "qa", When: checkrun.AtCommit})
	if err == nil || !strings.Contains(err.Error(), "only the person runs") || exists(base, "deployed") {
		t.Errorf("a host command the assistant may not run: %v", err)
	}
	if now, _ := runGit(base, "rev-parse", "HEAD"); now != head {
		t.Fatal("the assistant committed past its checks")
	}
	// A check that only a push waits on does not hold a commit.
	if err := commitWith(checkrun.Stage{Name: "Deploy", Kind: checkrun.KindCommand, Command: "exit 1", When: checkrun.AtPublish}); err != nil {
		t.Errorf("a push's check held a commit: %v", err)
	}
}

// One run at a time per project: a second waits for the first. Stop ends
// the one going; a page reads progress while it runs and the outcome for
// a while after.
func TestAProjectRunsOneRunAtATimeAndStopEndsIt(t *testing.T) {
	l := &checksLive{runs: map[string]*liveRun{}}
	ctx, first, err := l.begin(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	l.update(first, checkrun.Run{State: checkrun.Running, Started: time.Now(), Stages: []checkrun.Result{
		{Name: "Build", State: checkrun.Running, Started: time.Now()}}})
	if st := l.state("p", time.Now()); !strings.HasPrefix(st["progress"].(string), "Checks 1 of 1: Build") {
		t.Errorf("while running: %v", st)
	}
	second := make(chan struct{})
	go func() {
		_, lr, err := l.begin(context.Background(), "p")
		if err == nil {
			l.finish(lr, checkrun.Run{State: checkrun.Passed, Ended: time.Now()})
		}
		close(second)
	}()
	select {
	case <-second:
		t.Fatal("a second run started while the first was going")
	case <-time.After(50 * time.Millisecond):
	}
	if !l.stop("p") || ctx.Err() == nil {
		t.Fatal("Stop did not end the run")
	}
	l.finish(first, checkrun.Run{State: checkrun.Stopped, Ended: time.Now()})
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("the second run never started")
	}
	if l.stop("p") {
		t.Error("Stop found a run after every one ended")
	}
	if st := l.state("p", time.Now()); st["progress"] != nil || !strings.HasPrefix(st["outcome"].(string), "Checks: All 0 passed") {
		t.Errorf("after: %v", st)
	}
	if st := l.state("p", time.Now().Add(keptOutcome+time.Minute)); len(st) != 0 {
		t.Errorf("an old outcome is still shown: %v", st)
	}
	// A run that waits gives up with its caller.
	_, held, _ := l.begin(context.Background(), "q")
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := l.begin(gone, "q"); err == nil {
		t.Error("a caller that gave up still started a run")
	}
	l.finish(held, checkrun.Run{})
}

// Run checks runs every check and answers at once; it, and Stop, are for
// whoever may change the project.
func TestRunChecksRunsEveryCheckForWhoeverMayChangeTheProject(t *testing.T) {
	T, serve := bundleRoutes(t)
	p, base := startNew(t, T, serve, "alice", "Fresh")
	withChecks(t, T, "alice", p,
		checkrun.Stage{Name: "Mutants", Kind: checkrun.KindCommand, Command: "touch ran-mutants", When: checkrun.AtPublish})
	api := "/api/project/" + p.ID + "/checks"
	if w := postJSON(serve, "bob", api+"/run", `{}`); w.Code < 400 {
		t.Errorf("someone else ran them: %d", w.Code)
	}
	if w := postJSON(serve, "alice", api+"/run", `{}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"running":true`) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(60 * time.Second)
	for !strings.Contains(serve("alice", "GET", api, nil, "").Body.String(), `"outcome"`) {
		if time.Now().After(deadline) {
			t.Fatal("the run never ended")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !exists(base, "ran-mutants") {
		t.Error("a check only a push waits on was not run")
	}
	if w := postJSON(serve, "alice", api+"/stop", `{}`); w.Code != 200 || !strings.Contains(w.Body.String(), "No checks are running") {
		t.Errorf("stop with nothing running: %d %s", w.Code, w.Body.String())
	}

	// Someone who may read a directory project, not change it, sees how its
	// checks went and may neither run nor stop them.
	dir := t.TempDir()
	T.saveProject(nil, Project{ID: "tree1", Name: "Tree", Kind: KindRoot, Root: dir, CheckCommand: "touch ran", AllowedUsers: Lines{"bob"}})
	if w := serve("bob", "GET", "/api/project/tree1/checks", nil, ""); w.Code != 200 {
		t.Errorf("a reader cannot see the checks: %d", w.Code)
	}
	for _, path := range []string{"/run", "/stop"} {
		if w := postJSON(serve, "bob", "/api/project/tree1/checks"+path, `{}`); w.Code != 403 {
			t.Errorf("a reader's %s answered %d", path, w.Code)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if exists(dir, "ran") {
		t.Error("a reader ran the checks")
	}
}

// Commit and Publish follow the run they wait on, and offer Stop, only when
// that moment has checks.
func TestTheGitFormsFollowTheChecksTheyWaitOn(t *testing.T) {
	p := Project{ID: "p1"}
	if f := commitForm(p); f.ProgressSource != "" || f.CancelTo != "" {
		t.Errorf("a project with no checks: %+v", f)
	}
	p.Checks = []checkrun.Stage{{Name: "Deploy", Kind: checkrun.KindCommand, Command: "x", When: checkrun.AtPublish}}
	if f := commitForm(p); f.ProgressSource != "" {
		t.Error("a commit follows a check only a push waits on")
	}
	if f := publishForm(p); f.ProgressSource != "api/project/p1/checks" || f.CancelTo != "api/project/p1/checks/stop" {
		t.Errorf("publish: %q %q", f.ProgressSource, f.CancelTo)
	}
	p.Checks, p.CheckCommand = nil, "go test ./..."
	if f := commitForm(p); f.ProgressSource == "" {
		t.Error("a commit does not follow the turn's check, which it waits on")
	}
}

// The Run menu offers Run checks only on a project whose checks the person
// may run.
func TestRunChecksIsOfferedToWhoeverMayChangeTheProject(t *testing.T) {
	mine := Project{ID: "a", Kind: KindClone, Owner: "alice", CheckCommand: "make", Checks: []checkrun.Stage{{Name: "Vet", Command: "go vet"}}}
	plain := Project{ID: "b", Kind: KindClone, Owner: "alice"}
	tree := Project{ID: "c", Kind: KindRoot, CheckCommand: "make", AllowedUsers: []string{"alice"}}
	got := checkNames([]Project{mine, plain, tree}, "alice", false)
	if strings.Join(got["a"], ",") != "Check,Vet" || got["b"] != nil || got["c"] != nil {
		t.Errorf("%v", got)
	}
}

// A red check holds up the assistant, never the person. The Commit and
// Publish dialogs have Skip the checks when the moment has any; with it the
// commit or push goes ahead without running them, and a commit made says so
// in its message. The assistant's commit has no such way past.
func TestThePersonMaySkipTheChecksAndTheAssistantMayNot(t *testing.T) {
	T, serve := bundleRoutes(t)
	p, base := startNew(t, T, serve, "root", "Fresh")
	hasSkip := func(f ui.FormPanel) bool {
		for _, fld := range f.Fields {
			if fld.Field == "skip_checks" {
				return true
			}
		}
		return false
	}
	if hasSkip(commitForm(p)) || hasSkip(publishForm(p)) {
		t.Error("a project with no checks offers to skip them")
	}
	p = withChecks(t, T, "root", p, checkrun.Stage{Name: "Tests", Kind: checkrun.KindCommand, Command: "echo ran >> ran.txt; false", When: checkrun.AtCommit})
	if !hasSkip(commitForm(p)) || !hasSkip(publishForm(p)) {
		t.Error("the dialogs offer no way past a check")
	}

	mustWrite(t, filepath.Join(base, "main.go"), "package main\n")
	w := postJSON(serve, "root", "/api/project/"+p.ID+"/commit", `{"message":"Work in progress","skip_checks":true}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "The checks were skipped.") {
		t.Fatalf("a commit past a red check: %d %s", w.Code, w.Body.String())
	}
	if exists(base, "ran.txt") {
		t.Error("the skipped checks ran")
	}
	if body, _ := runGit(base, "log", "-1", "--format=%B"); strings.TrimSpace(body) != "Work in progress\n\nChecks skipped." {
		t.Errorf("the commit does not say the checks were skipped: %q", body)
	}

	remote := bareRepo(t)
	mustWrite(t, filepath.Join(base, "b.go"), "package main\n")
	w = postJSON(serve, "root", "/api/project/"+p.ID+"/publish", `{"push_url":"`+remote+`","message":"Add b","skip_checks":true}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "The checks were skipped.") {
		t.Fatalf("a push past a red check: %d %s", w.Code, w.Body.String())
	}
	if got := remoteLog(t, remote, "main"); len(got) == 0 {
		t.Error("nothing was sent")
	}
	if body, _ := runGit(base, "log", "-1", "--format=%B"); !strings.HasSuffix(strings.TrimSpace(body), "Checks skipped.") {
		t.Errorf("the push's commit does not say the checks were skipped: %q", body)
	}

	// Without it, the check still holds.
	mustWrite(t, filepath.Join(base, "c.go"), "package main\n")
	if w := postJSON(serve, "root", "/api/project/"+p.ID+"/commit", `{"message":"Add c"}`); w.Code != 409 {
		t.Errorf("a commit past a red check without skipping: %d", w.Code)
	}
	// The assistant's commit cannot skip, whatever it sends.
	head, _ := runGit(base, "rev-parse", "HEAD")
	c := &toolCtx{user: "root", isAdmin: true, udb: UserDB(T.DB, "root"), project: p, base: base, sessionID: "s1"}
	if _, err := turnTool(c, "commit").Handler(context.Background(), map[string]any{"message": "Add c", "skip_checks": true}); err == nil {
		t.Error("the assistant committed past a red check")
	}
	if now, _ := runGit(base, "rev-parse", "HEAD"); now != head {
		t.Error("the assistant's commit landed")
	}
}
