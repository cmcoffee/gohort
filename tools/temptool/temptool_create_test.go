package temptool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// A connection to a credential's server is declared per credential, like
// fetch_via; a bare "connect" grants nothing and is refused at authoring.
func TestAToolDeclaresAConnectionByName(t *testing.T) {
	caps, err := parseHookCapabilities(map[string]any{"hook_capabilities": []any{"connect:mail", "secret:mail"}}, "reader")
	if err != nil || strings.Join(caps, ",") != "connect:mail,secret:mail" {
		t.Errorf("connect:mail: %v %v", caps, err)
	}
	if _, err := parseHookCapabilities(map[string]any{"hook_capabilities": []any{"connect"}}, "reader"); err == nil || !strings.Contains(err.Error(), "too broad") {
		t.Errorf("a bare connect: %v", err)
	}
	if !hooksFetch([]string{"connect:mail"}) {
		t.Error("a connection does not count as bringing outside content back")
	}
}

// An exported tool takes its script from the workspace only as a file there:
// a script that is a link would carry whatever it named (a key, a config)
// out in the export.
func TestAnExportTakesNoScriptThroughALink(t *testing.T) {
	prevWS := WorkspacesDir()
	SetWorkspacesDir(t.TempDir())
	t.Cleanup(func() { SetWorkspacesDir(prevWS) })
	ws, err := EnsureWorkspaceDir("alice")
	if err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(t.TempDir(), "credentials")
	os.WriteFile(secret, []byte("aws_secret_access_key=x"), 0o600)
	if err := os.Symlink(secret, filepath.Join(ws, "run.py")); err != nil {
		t.Skip("no symlinks here")
	}
	tool := &TempTool{Name: "lookup", CommandTemplate: "python3 {workspace_dir}/run.py"}
	captureExportScript(tool, "alice")
	if tool.ScriptBody != "" {
		t.Errorf("a linked script was captured: %q", tool.ScriptBody)
	}

	os.Remove(filepath.Join(ws, "run.py"))
	os.WriteFile(filepath.Join(ws, "run.py"), []byte("print(1)\n"), 0o644)
	captureExportScript(tool, "alice")
	if tool.ScriptBody != "print(1)\n" {
		t.Errorf("a real script was not captured: %q", tool.ScriptBody)
	}
}
