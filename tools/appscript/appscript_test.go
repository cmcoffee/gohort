package appscript

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// A shared app's script runs as its owner, with the arguments of whoever
// reached it (the page's query string and body, its MCP and HTTP API), so the
// variable names a shell or interpreter reads code from are not theirs to set.
// They were: BASH_ENV, PYTHONWARNINGS, BROWSER and PYTHONHOME all reached the
// interpreter (audit of v0.9.757, finding 4). Run through a real sandbox.
func TestARequesterCannotSetTheScriptsInterpreterVariables(t *testing.T) {
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Skip("no cache directory")
	}
	root, err := os.MkdirTemp(cache, "gohort-appscript-env-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	prevWS := WorkspacesDir()
	SetWorkspacesDir(filepath.Join(root, "ws"))
	t.Cleanup(func() { SetWorkspacesDir(prevWS) })

	args := map[string]any{
		"BROWSER": "INJ_BROWSER", "BASH_ENV": "INJ_BASHENV", "PYTHONWARNINGS": "INJ_WARN",
		"PYTHONHOME": "INJ_HOME", "GOHORT_HOOK_PATH": "INJ_HOOK", "city": "Paris",
	}
	script := `printf '{"message":"B=%s E=%s W=%s H=%s K=%s city=%s"}' ` +
		`"$BROWSER" "$BASH_ENV" "$PYTHONWARNINGS" "$PYTHONHOME" "$GOHORT_HOOK_PATH" "$city"`
	out, err := Job{
		Owner: "alice", Slug: "x", Kind: "data", Name: "env",
		Language: "bash", Script: script, Caps: []string{},
		Args: args, Caller: "bob",
	}.Run()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "city=") {
		t.Skipf("the script did not run here (no sandbox or bash?): %s", out)
	}
	for _, marker := range []string{"INJ_BROWSER", "INJ_BASHENV", "INJ_WARN", "INJ_HOME", "INJ_HOOK"} {
		if strings.Contains(out, marker) {
			t.Errorf("a requester-named variable reached the interpreter: %s in %s", marker, out)
		}
	}
	if !strings.Contains(out, "city=Paris") {
		t.Errorf("an ordinary parameter was lost: %s", out)
	}
}

// Ctx stops a run with the ordinary short limit, not only a long one: Stop on
// a search that runs a data source many times ends the try going, which may
// be one that hangs until its limit. Run through a real sandbox.
func TestCtxStopsAShortRun(t *testing.T) {
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Skip("no cache directory")
	}
	root, err := os.MkdirTemp(cache, "gohort-appscript-ctx-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	prevWS := WorkspacesDir()
	SetWorkspacesDir(filepath.Join(root, "ws"))
	t.Cleanup(func() { SetWorkspacesDir(prevWS) })

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	start := time.Now()
	out, _ := Job{Owner: "alice", Slug: "x", Kind: "data", Name: "hang", Language: "bash", Script: "echo started; sleep 30; echo '[]'", Caps: []string{}, Ctx: ctx}.Run()
	if !strings.Contains(out, "started") {
		t.Skipf("the script did not run here (no sandbox or bash?): %s", out)
	}
	if took := time.Since(start); took > 10*time.Second || strings.Contains(out, "[]") {
		t.Errorf("a stopped run went on: %s, %q", took, out)
	}
}
