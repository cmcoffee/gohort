package anvil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core/checkrun"
)

func exists(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

// After the agent's edits the checks that gate the end of a turn run in
// order after the check, and a red one sends the reply back naming it. A
// check that waits for a commit does not run.
func TestTheChecksAfterTheCheckRunInOrderAsATurnEnds(t *testing.T) {
	c, cards := checkCtx(t, Project{CheckCommand: "touch ran-check", Checks: []checkrun.Stage{
		{Name: "Lint", Kind: checkrun.KindCommand, Command: "echo lint-says-no; exit 1"},
		{Name: "Tests", Kind: checkrun.KindCommand, Command: "touch ran-tests"},
		{Name: "Mutants", Kind: checkrun.KindCommand, Command: "touch ran-mutants", When: checkrun.AtCommit},
	}})
	c.markEdited()
	note := c.finishCheck("done")
	if !strings.Contains(note, `"Lint"`) || !strings.Contains(note, "lint-says-no") || !strings.Contains(note, "2 of 3") {
		t.Errorf("the note: %q", note)
	}
	if !exists(c.base, "ran-check") || exists(c.base, "ran-tests") || exists(c.base, "ran-mutants") {
		t.Error("ran the wrong checks: the check first, nothing after the red one, nothing that waits for a commit")
	}
	last := (*cards)[len(*cards)-1]
	var stages []checkrun.Result
	if err := json.Unmarshal([]byte(last.Data["stages"]), &stages); err != nil || len(stages) != 3 {
		t.Fatalf("the card's stages: %q %v", last.Data["stages"], err)
	}
	if last.Title != "3 checks" || last.Data["state"] != checkrun.Failed || stages[2].State != checkrun.Skipped || !strings.Contains(last.Data["output"], "lint-says-no") {
		t.Errorf("the card: %+v", last)
	}
	if !c.edited() {
		t.Error("a red run cleared the tree's changed mark")
	}
}

// The check tool runs what the end of a turn waits on and what runs only
// when asked; with all it also runs what waits for a commit or a push.
func TestTheCheckToolRunsTheLaterChecksOnlyWithAll(t *testing.T) {
	c, _ := checkCtx(t, Project{CheckCommand: "true", Checks: []checkrun.Stage{
		{Name: "Slow", Kind: checkrun.KindCommand, Command: "touch ran-slow", When: checkrun.AtRequest},
		{Name: "Mutants", Kind: checkrun.KindCommand, Command: "touch ran-mutants", When: checkrun.AtCommit},
	}})
	tool, ok := toolNamed(t, c, "check")
	if !ok {
		t.Fatal("no check tool")
	}
	if _, ok := tool.Tool.Parameters["all"]; !ok || !strings.Contains(tool.Tool.Description, "Mutants") {
		t.Errorf("the tool does not offer the later checks: %q", tool.Tool.Description)
	}
	out, err := tool.Handler(context.Background(), map[string]any{})
	if err != nil || !strings.Contains(out, "All 2 checks passed") || !exists(c.base, "ran-slow") || exists(c.base, "ran-mutants") {
		t.Fatalf("without all: %q %v", out, err)
	}
	out, err = tool.Handler(context.Background(), map[string]any{"all": true})
	if err != nil || !strings.Contains(out, "All 3 checks passed") || !exists(c.base, "ran-mutants") {
		t.Fatalf("with all: %q %v", out, err)
	}
}

// A project with only its check reads as it always has: the tool takes no
// arguments and says what the check said.
func TestAProjectWithOneCheckReadsAsItAlwaysHas(t *testing.T) {
	c, cards := checkCtx(t, Project{CheckCommand: "echo building; exit 3"})
	tool, _ := toolNamed(t, c, "check")
	if len(tool.Tool.Parameters) != 0 || !strings.Contains(tool.Tool.Description, "(echo building; exit 3)") {
		t.Errorf("the tool: %+v", tool.Tool)
	}
	out, _ := tool.Handler(context.Background(), map[string]any{})
	if !strings.HasPrefix(out, "The check failed (echo building; exit 3) after") || !strings.Contains(out, "building") {
		t.Errorf("%q", out)
	}
	if last := (*cards)[len(*cards)-1]; last.Title != "echo building; exit 3" || last.Data["stages"] != "" {
		t.Errorf("the card: %+v", last)
	}
	if checksPromptLine(c.project) != "" {
		t.Error("a project with one check gained a line in its prompt")
	}
}

// actionProject is an administrator's directory project with a command on
// the host that touches a file.
func actionProject(t *testing.T, expose bool, when string) *toolCtx {
	c, _ := checkCtx(t, Project{Kind: KindRoot, CheckCommand: "true",
		Actions: []ProjectAction{{ID: "deploy", Label: "Deploy", Command: "touch deployed", ExposeToAgent: expose}},
		Checks:  []checkrun.Stage{{Name: "Deploy to QA", Kind: checkrun.KindAction, ActionID: "deploy", When: when}},
	})
	c.isAdmin = true
	return c
}

// A command on the host the operator lets the assistant run runs as a check
// on its behalf; one it does not is left to the person, and said so.
func TestAHostCommandRunsForTheAssistantOnlyWhenItMayRunIt(t *testing.T) {
	c := actionProject(t, true, checkrun.AtRequest)
	tool, _ := toolNamed(t, c, "check")
	if out, _ := tool.Handler(context.Background(), map[string]any{}); !exists(c.base, "deployed") || !strings.Contains(out, "All 2 checks passed") {
		t.Errorf("an exposed command did not run as a check: %q", out)
	}

	c = actionProject(t, false, checkrun.AtRequest)
	tool, _ = toolNamed(t, c, "check")
	out, _ := tool.Handler(context.Background(), map[string]any{})
	if exists(c.base, "deployed") || !strings.Contains(out, "Deploy to QA: not run for you") {
		t.Errorf("a command the assistant may not run ran for it: %q", out)
	}

	// Nor for a person who may not run the project's commands, exposed or not.
	c = actionProject(t, true, checkrun.AtRequest)
	c.isAdmin = false
	tool, _ = toolNamed(t, c, "check")
	if out, _ := tool.Handler(context.Background(), map[string]any{}); exists(c.base, "deployed") || !strings.Contains(out, "not run for you") {
		t.Errorf("a command ran for someone who may not run it: %q", out)
	}
	if o := c.doActionStage(context.Background(), c.project.Checks[0]); o.OK || !strings.Contains(o.Output, "administrator") {
		t.Errorf("run directly: %+v", o)
	}
}

// A stage that names a command the project no longer has, or a detached
// one, fails with why rather than running something else.
func TestAHostCommandStageFailsWithWhyWhenItCannotRun(t *testing.T) {
	c := actionProject(t, true, checkrun.AtRequest)
	if o := c.doActionStage(context.Background(), checkrun.Stage{Kind: checkrun.KindAction, ActionID: "gone"}); o.OK || !strings.Contains(o.Output, "no longer has") {
		t.Errorf("%+v", o)
	}
	c.project.Actions[0].Detached = true
	if o := c.doActionStage(context.Background(), c.project.Checks[0]); o.OK || !strings.Contains(o.Output, "detached") || exists(c.base, "deployed") {
		t.Errorf("%+v", o)
	}
}

// What a saved stage may name: a host command only for someone who may run
// them, one the project has and that finishes, and at the end of a turn one
// the assistant may run.
func TestSavedChecksAreHeldToWhoMayRunThem(t *testing.T) {
	acts := []ProjectAction{
		{ID: "test", Label: "Test", Command: "make test", ExposeToAgent: true},
		{ID: "qa", Label: "QA", Command: "make qa"},
		{ID: "up", Label: "Restart", Command: "make up", Detached: true},
	}
	stage := func(id, when string) []checkrun.Stage {
		return []checkrun.Stage{{Name: "S", Kind: checkrun.KindAction, ActionID: id, When: when}}
	}
	if _, err := validateChecks(stage("qa", checkrun.AtCommit), acts, false); err == nil || !strings.Contains(err.Error(), "administrator") {
		t.Errorf("someone who may not run commands added one: %v", err)
	}
	for why, in := range map[string][]checkrun.Stage{
		"missing":           stage("gone", checkrun.AtCommit),
		"detached":          stage("up", checkrun.AtCommit),
		"unexposed at turn": stage("qa", checkrun.AtTurn),
	} {
		if _, err := validateChecks(in, acts, true); err == nil {
			t.Errorf("%s: accepted", why)
		}
	}
	for _, in := range [][]checkrun.Stage{stage("qa", checkrun.AtCommit), stage("qa", ""), stage("test", checkrun.AtTurn),
		{{Name: "Vet", Command: "go vet ./..."}}} {
		if _, err := validateChecks(in, acts, true); err != nil {
			t.Errorf("%+v: %v", in, err)
		}
	}
	// A sandbox command is anyone's who may save the project.
	if _, err := validateChecks([]checkrun.Stage{{Name: "Vet", Command: "go vet ./..."}}, nil, false); err != nil {
		t.Error(err)
	}
}

// The editor offers a project's commands only to someone who may run them,
// and only those that finish.
func TestTheEditorOffersHostCommandsOnlyToWhoMayRunThem(t *testing.T) {
	acts := []ProjectAction{{ID: "qa", Label: "QA"}, {ID: "up", Label: "Restart", Detached: true}}
	cols := func(may bool) map[string]bool {
		m := map[string]bool{}
		for _, c := range checksField(acts, may).Columns {
			m[c.Field] = true
			if c.Field == "kind" {
				for _, o := range c.Options {
					m["kind:"+o.Value] = true
				}
			}
		}
		return m
	}
	if got := cols(false); got["kind:"+checkrun.KindAction] || got["action_id"] || !got["command"] || !got["when"] {
		t.Errorf("for someone who may not run commands: %v", got)
	}
	if got := cols(true); !got["kind:"+checkrun.KindAction] || !got["action_id"] {
		t.Errorf("for someone who may: %v", got)
	}
	for _, c := range checksField(acts, true).Columns {
		if c.Field == "action_id" && (len(c.Options) != 1 || c.Options[0].Value != "qa") {
			t.Errorf("offered %+v", c.Options)
		}
	}
}

// The stages after the check are saved with the project, refused when one
// cannot run.
func TestTheChecksAreSavedWithTheProject(t *testing.T) {
	do, get := anvilRoutes(t)
	dir := t.TempDir()
	if code := do("root", "POST", "/api/projects", `{"id":"root1","name":"Tree","kind":"root","root":"`+dir+`","checks":[{"name":"Tests"}]}`); code != 400 {
		t.Errorf("a check with no command answered %d", code)
	}
	if code := do("root", "POST", "/api/projects", `{"id":"root1","name":"Tree","kind":"root","root":"`+dir+`",`+
		`"actions":[{"id":"qa","label":"QA","command":"make qa"}],`+
		`"checks":[{"name":" Vet ","command":"go vet ./..."},{"name":"QA","kind":"action","action_id":"qa","when":"publish"}]}`); code >= 300 {
		t.Fatalf("saving the checks answered %d", code)
	}
	body := get("root", "/api/project/root1")
	if !strings.Contains(body, `{"name":"Vet","kind":"command","command":"go vet ./..."}`) || !strings.Contains(body, `"action_id":"qa","when":"publish"`) {
		t.Errorf("the saved project: %s", body)
	}
}

// The prompt names each check after the check, what it runs and when.
func TestThePromptNamesTheChecksAfterTheCheck(t *testing.T) {
	p := Project{CheckCommand: "go build ./...",
		Actions: []ProjectAction{{ID: "qa", Label: "QA"}},
		Checks: []checkrun.Stage{
			{Name: "Vet", Kind: checkrun.KindCommand, Command: "go vet ./..."},
			{Name: "Deploy", Kind: checkrun.KindAction, ActionID: "qa"},
		}}
	line := checksPromptLine(p)
	for _, want := range []string{"After the check", "Vet (`go vet ./...`, end of your turn)", "Deploy (QA, a command on the host, before a commit)"} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q in %q", want, line)
		}
	}
	p.CheckCommand = ""
	if !strings.HasPrefix(checksPromptLine(p), "This project's checks are:") {
		t.Errorf("%q", checksPromptLine(p))
	}
}
