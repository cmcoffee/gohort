package anvil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
)

// tool_script is offered beside the read tools, in plan mode and on a
// read-only project too since it only reads, and left out for a measure run
// without it. A script searches the project and reads what the search found
// through Anvil's own tools, in one call.
func TestToolScriptReadsThroughAnvilsTools(t *testing.T) {
	c, _ := checkCtx(t, Project{Kind: KindClone})
	for _, mode := range []struct {
		name string
		set  func(*toolCtx)
		want bool
	}{
		{"default", func(*toolCtx) {}, true},
		{"plan mode", func(c *toolCtx) { c.planning = true }, true},
		{"read-only", func(c *toolCtx) { c.readOnly = true }, true},
		{"measure without it", func(c *toolCtx) { c.noScript = true }, false},
	} {
		cc, _ := checkCtx(t, Project{Kind: KindClone})
		mode.set(cc)
		if _, ok := toolNamed(t, cc, "tool_script"); ok != mode.want {
			t.Errorf("%s: tool_script offered = %v", mode.name, ok)
		}
	}

	mustWrite(t, filepath.Join(c.base, "a.go"), "package a\n\nfunc Alpha() {}\n")
	mustWrite(t, filepath.Join(c.base, "b.go"), "package b\n\nfunc Beta() {}\n")
	script, _ := toolNamed(t, c, "tool_script")

	cache, err := os.UserCacheDir()
	if err != nil {
		t.Skip("no cache directory for folders outside /tmp")
	}
	root, err := os.MkdirTemp(cache, "gohort-anvil-script-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	prev := WorkspacesDir()
	SetWorkspacesDir(filepath.Join(root, "ws"))
	t.Cleanup(func() { SetWorkspacesDir(prev) })
	sess := &ToolSession{Ctx: context.Background(), Username: "u"}
	code := `
hits = call_tool("search_code", pattern="^func ")
for path in sorted({h.split(":")[0] for h in hits.splitlines() if ":" in h}):
    body = call_tool("read_file", path=path)
    print(path, [l for l in body.splitlines() if "func " in l])
`
	out, err := script.Handler(sess.ContextWithSession(context.Background()), map[string]any{"code": code})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "sandbox") && !strings.Contains(out, "a.go") {
		t.Skipf("no sandbox here: %.300s", out)
	}
	for _, want := range []string{"a.go", "Alpha", "b.go", "Beta", "(3 tool calls: read_file x2, search_code x1.)"} {
		if !strings.Contains(out, want) {
			t.Errorf("the result does not say %q:\n%s", want, out)
		}
	}
}

// An install piped through tail printed nothing until it ended, so neither its
// progress nor npm's error ever showed, and the agent guessed from folders.
// The run tool says not to hide a long command's output, and where to ask how
// a backgrounded run is going.
func TestTheRunToolSaysNotToHideOutput(t *testing.T) {
	d := (&toolCtx{project: Project{Name: "p"}}).runTool().Tool.Description
	for _, want := range []string{"Do not pipe a long command through tail or head", "background_work"} {
		if !strings.Contains(d, want) {
			t.Errorf("the run tool's description lacks %q", want)
		}
	}
}

// The run tool lets a look around (ls, cat, grep) go unasked: it runs
// sandboxed, writing only inside the project.
func TestTheRunToolLetsReadsGoUnasked(t *testing.T) {
	c := &toolCtx{project: Project{Name: "kiteline"}}
	if conf := c.runConfirmation(); conf == nil || !conf.ReadsRunUnasked || conf.GrantArg != "command" {
		t.Errorf("run's question: %+v", conf)
	}
}

// Anvil's agent has no Security page, so whether its workspace may open
// connections (package installs among them) is set on a project's Settings.
func TestAnvilsSettingsCarryItsNetwork(t *testing.T) {
	sec := networkSection("u")
	form, ok := sec.Body.(ui.FormPanel)
	if !ok || form.Source != "api/network" || len(form.Fields) != 1 || form.Fields[0].Field != "workspace_network" {
		t.Fatalf("the network section: %+v", sec)
	}
	if !strings.Contains(sec.Title, "all your Anvil projects") {
		t.Errorf("the section does not say it covers every project: %q", sec.Title)
	}
}
