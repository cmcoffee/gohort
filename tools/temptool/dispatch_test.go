package temptool

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// Which entry point a network call comes from decides whether the workspace's
// reach ceiling applies to it.

// A granted tool may reach the network through the broker even when the
// agent's workspace may not dial out. A draft the agent wrote this turn may
// not, or tool_def is the way around the ceiling.
func TestOnlyAToolInThePoolEarnsTheReachLift(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	sess := &ToolSession{DB: db, Username: "alice"}
	if err := AdminPersistTempTool(db, "alice", TempTool{
		Name: "granted_fetcher", CommandTemplate: "echo hi"}); err != nil {
		t.Fatal(err)
	}
	if !toolIsGranted(sess, &TempTool{Name: "granted_fetcher"}) {
		t.Error("a tool in the owner's pool was not recognized as granted")
	}
	if toolIsGranted(sess, &TempTool{Name: "just_minted"}) {
		t.Error("a draft the agent authored this turn earned the lift, so tool_def routes around the ceiling")
	}
	// Unresolvable reads as NOT granted. A privilege handed out when the
	// answer could not be determined is a hole, not a privilege.
	if toolIsGranted(nil, &TempTool{Name: "granted_fetcher"}) {
		t.Error("no session read as granted")
	}
	if toolIsGranted(sess, &TempTool{Name: "  "}) {
		t.Error("a blank name read as granted")
	}
}

// The three shapes a shell tool dispatches in (dispatchTempToolUncached): a
// recipe deployed into a fresh folder per run, with its state carried from
// one run to the next; a plain command given a throwaway folder; and a tool
// whose script is missing from the folder it names. Each folder made for a
// run is gone when the run ends.

// dispatchRoot is a workspaces folder outside /tmp: the sandbox gives the
// command a fresh /tmp, so a run folder under it could not be entered.
func dispatchRoot(t *testing.T) string {
	t.Helper()
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Skip("no cache directory for a workspaces folder outside /tmp")
	}
	root, err := os.MkdirTemp(cache, "gohort-dispatch-test-")
	if err != nil {
		t.Skip("cannot make a workspaces folder outside /tmp: ", err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	SetWorkspacesDir(root)
	t.Cleanup(func() { SetWorkspacesDir("") })
	return root
}

// leftOver is what a run left in the folder runs are minted under.
func leftOver(t *testing.T, root string) []string {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Join(root, "_dispatch"))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestARecipeToolCarriesItsStateFromRunToRun(t *testing.T) {
	root := dispatchRoot(t)
	sess := &ToolSession{Username: "alice"}
	counter := &TempTool{Name: "counter", Mode: TempToolModeShell, StatePath: "state",
		Recipe:          []RecipeFile{{Path: "count.sh", Content: "n=$(cat state/n 2>/dev/null || echo 0)\nn=$((n+1))\necho $n > state/n\necho run $n\n", Mode: 0o700}},
		CommandTemplate: "cd {workspace_dir} && sh count.sh"}
	for want := 1; want <= 2; want++ {
		out, err := dispatchTempToolUncached(sess, counter, map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(out) != "run "+string(rune('0'+want)) {
			t.Errorf("run %d printed %q", want, out)
		}
		if left := leftOver(t, root); len(left) != 0 {
			t.Errorf("run %d left its folder behind: %v", want, left)
		}
	}
}

func TestAPlainCommandRunsInAFolderThatGoes(t *testing.T) {
	root := dispatchRoot(t)
	out, err := dispatchTempToolUncached(&ToolSession{Username: "alice"},
		&TempTool{Name: "hello", Mode: TempToolModeShell, CommandTemplate: "echo hello"}, map[string]any{})
	if err != nil || strings.TrimSpace(out) != "hello" {
		t.Fatalf("%q %v", out, err)
	}
	if left := leftOver(t, root); len(left) != 0 {
		t.Errorf("the throwaway folder was left behind: %v", left)
	}
	// One that names the working folder has nowhere to run without one.
	if _, err := dispatchTempToolUncached(&ToolSession{Username: "alice"},
		&TempTool{Name: "needs_ws", Mode: TempToolModeShell, CommandTemplate: "ls {workspace_dir}"}, map[string]any{}); err == nil || !strings.Contains(err.Error(), "has no sandbox") {
		t.Errorf("a tool naming {workspace_dir} with no working folder should be refused: %v", err)
	}
}

func TestAToolWhoseScriptIsGoneIsRefused(t *testing.T) {
	root := dispatchRoot(t)
	ws := filepath.Join(root, "ws")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := dispatchTempToolUncached(&ToolSession{Username: "alice", WorkspaceDir: ws},
		&TempTool{Name: "gone", Mode: TempToolModeShell, CommandTemplate: "python3 {workspace_dir}/gone.py"}, map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "aren't on disk") {
		t.Errorf("a script that is not on disk should be refused with the fix: %v", err)
	}
}

// The run's cleanups behave as the defers they replace: last added runs
// first, and one that panics does not stop the rest.
func TestTheExitListRunsLikeDefers(t *testing.T) {
	var ran []int
	func() {
		defer func() { _ = recover() }()
		var l exitList
		defer l.run()
		l.add(func() { ran = append(ran, 1) })
		l.add(func() { panic("boom") })
		l.add(func() { ran = append(ran, 3) })
	}()
	if len(ran) != 2 || ran[0] != 3 || ran[1] != 1 {
		t.Errorf("cleanups ran %v, want [3 1]", ran)
	}
}

// A run that cannot be put together stops before it runs, with the reason:
// a parameter the command names and the call left out, and a parameter
// naming a file that is not in the working folder.
func TestARunThatCannotBeAssembledStopsWithTheReason(t *testing.T) {
	root := dispatchRoot(t)
	ws := filepath.Join(root, "ws")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	sess := &ToolSession{Username: "alice", WorkspaceDir: ws}
	greet := &TempTool{Name: "greet", Mode: TempToolModeShell, CommandTemplate: "echo {name}",
		Params: map[string]ToolParam{"name": {Type: "string"}}}
	if out, err := dispatchTempToolUncached(sess, greet, map[string]any{}); err == nil || !strings.Contains(err.Error(), `missing arg "name"`) {
		t.Errorf("a parameter the command names and the call left out should stop it: %q %v", out, err)
	}
	if out, err := dispatchTempToolUncached(sess, greet, map[string]any{"name": map[string]any{"file": "absent.txt"}}); err == nil || !strings.Contains(err.Error(), `names file "absent.txt"`) {
		t.Errorf("a file that is not there should stop it: %q %v", out, err)
	}
}

// End-to-end: a TOOLBOX action carrying work_dir must actually START in the
// resolved folder. splitWorkDir is unit-tested next door; this asks the
// question the unit test cannot, which is whether the value survives the
// toolbox → synthetic-shell-tool → sandbox path and reaches the process.

// workDirTestWorkspace makes a workspace OUTSIDE /tmp.
//
// bwrapArgv mounts `--tmpfs /tmp` after binding the workspace, so a workspace
// under /tmp is covered by it and bwrap dies with "Can't chdir" — which in a
// cwd test looks exactly like the cwd being wrong. Same reason
// limitTestWorkspace exists in core/sandbox; production workspaces live under
// WorkspacesDir, not /tmp.
func workDirTestWorkspace(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/var/tmp", "gohort-workdir-")
	if err != nil {
		t.Skipf("no writable dir outside /tmp: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestToolboxActionStartsInItsWorkDir(t *testing.T) {
	// A folder the command should start in, distinct from the workspace.
	bundle := t.TempDir()
	if err := os.MkdirAll(filepath.Join(bundle, "node-a"), 0o755); err != nil {
		t.Fatal(err)
	}
	ws := workDirTestWorkspace(t)

	var person string
	RegisterPathScope("wdtest", PathScope{
		Resolve: func(user, p, root, value string) (string, error) {
			person = p
			if value == "." || value == "" {
				return filepath.EvalSymlinks(bundle)
			}
			return filepath.EvalSymlinks(filepath.Join(bundle, value))
		},
	})

	// A run for someone other than its user (an owner's agent working for
	// someone using the owner's app): the scope is told who, so a root that
	// keeps a folder per person resolves theirs.
	sess := &ToolSession{
		Username: "alice", StorePerson: "bob", ChatSessionID: "s1",
		DB:           &DBase{Store: kvlite.MemStore()},
		WorkspaceDir: ws,
	}
	tool := &TempTool{
		Name: "wdbox", Description: "box", Mode: TempToolModeToolbox,
		Actions: []TempToolAction{{
			Name:            "where",
			Description:     "prints its working directory",
			CommandTemplate: "pwd",
			WorkDir:         "folder",
			Params: map[string]ToolParam{
				"folder": {Type: "string", PathScope: "wdtest:any"},
			},
			Required: []string{"folder"},
		}},
	}
	if err := sess.AppendTempTool(tool); err != nil {
		t.Fatalf("inject: %v", err)
	}

	out, err := dispatchTempToolUncached(sess, tool, map[string]any{
		"action": "where", "folder": "node-a",
	})
	if err != nil {
		t.Fatalf("dispatch: %v (out=%q)", err, out)
	}
	want, _ := filepath.EvalSymlinks(filepath.Join(bundle, "node-a"))
	got := strings.TrimSpace(out)
	if got != want {
		t.Errorf("the command started in the wrong directory\n got %q\nwant %q\n(workspace was %q)", got, want, ws)
	}
	if person != "bob" {
		t.Errorf("the path scope was told the run is for %q, want bob", person)
	}
}

// The control: no work_dir, and the command still starts in the workspace.
func TestToolboxActionWithoutWorkDirStartsInTheWorkspace(t *testing.T) {
	ws := workDirTestWorkspace(t)
	sess := &ToolSession{
		Username: "alice", ChatSessionID: "s1",
		DB:           &DBase{Store: kvlite.MemStore()},
		WorkspaceDir: ws,
	}
	tool := &TempTool{
		Name: "wdbox2", Description: "box", Mode: TempToolModeToolbox,
		Actions: []TempToolAction{{
			Name: "where", Description: "prints cwd", CommandTemplate: "pwd",
		}},
	}
	if err := sess.AppendTempTool(tool); err != nil {
		t.Fatalf("inject: %v", err)
	}
	out, err := dispatchTempToolUncached(sess, tool, map[string]any{"action": "where"})
	if err != nil {
		t.Fatalf("dispatch: %v (out=%q)", err, out)
	}
	want, _ := filepath.EvalSymlinks(ws)
	if got := strings.TrimSpace(out); got != want {
		t.Errorf("want the workspace %q, got %q", want, got)
	}
}

// A script swapped for a link is not written through when the tool is
// redeployed: the server, which is not sandboxed, would have written the
// script into whatever the link names. The link is replaced with the script.
// The same for a bundled helper file.
func TestRedeployDoesNotWriteThroughALink(t *testing.T) {
	ws := t.TempDir()
	target := filepath.Join(t.TempDir(), "server.conf")
	os.WriteFile(target, []byte("keep me"), 0600)
	for _, name := range []string{"tool.py", "helper.py"} {
		if err := os.Symlink(target, filepath.Join(ws, name)); err != nil {
			t.Skip("no symlinks here")
		}
	}
	sd := &shellDispatch{sess: &ToolSession{}, workspaceDir: ws, tt: &TempTool{
		Name: "t", ScriptBody: "print('hi')\n", CanonicalScriptName: "tool.py",
		WorkspaceFiles: []RecipeFile{{Path: "helper.py", Content: "X = 1\n"}},
	}}
	if !sd.deployScripts() {
		t.Fatalf("deploy: %v", sd.retErr)
	}
	if b, _ := os.ReadFile(target); string(b) != "keep me" {
		t.Fatalf("the redeploy wrote through a link: %q", b)
	}
	for name, want := range map[string]string{"tool.py": "print('hi')\n", "helper.py": "X = 1\n"} {
		info, _ := os.Lstat(filepath.Join(ws, name))
		b, _ := os.ReadFile(filepath.Join(ws, name))
		if info == nil || !info.Mode().IsRegular() || string(b) != want {
			t.Errorf("%s is not the deployed file: %q", name, b)
		}
	}
}

// A command naming an earlier script file of its tool runs the current
// script. A template written with the hashed name kept running the version
// it named while every edit after it was deployed beside it and never ran.
func TestACommandNamingAnOldScriptRunsTheCurrentOne(t *testing.T) {
	ws := t.TempDir()
	sd := &shellDispatch{sess: &ToolSession{}, workspaceDir: ws, tt: &TempTool{
		Name: "log_tool", ScriptBody: "print('new')\n", ScriptName: "dump.py", CanonicalScriptName: "log_tool_3d36ea47.py",
	}, cmd: "python3 '" + ws + "'/log_tool_c36fb287.py && cat other_log_tool_c36fb287.py"}
	if !sd.deployScripts() {
		t.Fatalf("deploy: %v", sd.retErr)
	}
	if want := "python3 '" + ws + "'/log_tool_3d36ea47.py && cat other_log_tool_c36fb287.py"; sd.cmd != want {
		t.Errorf("the command:\n got %s\nwant %s", sd.cmd, want)
	}
	for cmd, want := range map[string]string{
		"python3 {ws}/dump.py":         "python3 {ws}/dump.py",
		"sh log_tool_0123abcd.sh -x":   "sh log_tool_3d36ea47.py -x",
		"python3 log_tool_3d36ea47.py": "python3 log_tool_3d36ea47.py",
	} {
		if got := currentScriptRef(cmd, "log_tool_3d36ea47.py"); got != want {
			t.Errorf("currentScriptRef(%q) = %q, want %q", cmd, got, want)
		}
	}
	if got := currentScriptRef("python3 x_0123abcd.py", ""); got != "python3 x_0123abcd.py" {
		t.Errorf("a tool with no current script file changed its command: %q", got)
	}
}

// A tool's argument names become its script's variables, and the model chose
// them, so the ones reserved for the framework or read by a shell or an
// interpreter are left out. An undeclared GOHORT_HOOK_PATH mounted a host
// path read-write (audit of v0.9.757, finding 1). GOHORT_STORES, which an app
// script passes as an argument, still goes through.
func TestAToolCallCannotSetReservedVariables(t *testing.T) {
	env := buildEnvArgs(map[string]any{
		"query": "weather", "path": "notes.txt", "GOHORT_HOOK_PATH": "/opt/gohort/data",
		"BASH_ENV": "/ws/x.sh", "PYTHONWARNINGS": "all", "http_proxy": "http://x",
		"GOHORT_STORES": `{"docs":{"path":"/s"}}`,
	})
	for _, n := range []string{"GOHORT_HOOK_PATH", "BASH_ENV", "PYTHONWARNINGS", "http_proxy"} {
		if _, ok := env[n]; ok {
			t.Errorf("%s reached the script's environment", n)
		}
	}
	for _, n := range []string{"query", "path", "GOHORT_STORES"} {
		if _, ok := env[n]; !ok {
			t.Errorf("%s was dropped and should not be", n)
		}
	}
}

// A secured deployment key an administrator lends a deployment app is
// reached by a tool bound to it, in a run of the app for someone who may not
// use the key otherwise, on reads when lent for reads; with no lend it is
// refused as before, and a tool not bound to the key is refused either way.
// The binding check has to look at the key the run would actually use: the
// lend, not the owner's own reach.
func TestASecuredDeploymentKeyIsLentToTheAppsBoundTool(t *testing.T) {
	// Nobody here is an administrator: an administrator's own tool binds
	// itself to a key on first use.
	adb := &DBase{Store: kvlite.MemStore()}
	for _, u := range []string{"alice", "bob"} {
		adb.Set(AuthTable, "user:"+u, AuthUser{Username: u})
	}
	prev := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prev })
	var seen []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	if err := Secure().Save(SecureCredential{Name: "news", Type: SecureCredBearer, BaseURL: srv.URL,
		AllowedURLPattern: srv.URL + "/**", AllowedUsers: []string{"root"}, Secured: true}, "deploy-key"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().ApproveToolBinding("news", "news_read"); err != nil {
		t.Fatal(err)
	}
	tool := func(name, method string) *TempTool {
		return &TempTool{Name: name, Mode: TempToolModeAPI, Credential: "news", CommandTemplate: srv.URL + "/page", Method: method}
	}
	run := func(person, lend string) *ToolSession {
		s := &ToolSession{Username: "alice", CredentialPerson: person, ChatSessionID: "s1", DB: &DBase{Store: kvlite.MemStore()}}
		if lend != "" {
			s.DeploymentLend = func(name string) string {
				if name == "news" {
					return lend
				}
				return ""
			}
		}
		return s
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(seen) }

	if _, err := dispatchTempToolUncached(run("bob", ""), tool("news_read", "GET"), map[string]any{}); err == nil || count() != 0 {
		t.Fatalf("no lend: %v, %d sent", err, count())
	}
	for _, person := range []string{"bob", ""} {
		out, err := dispatchTempToolUncached(run(person, "read"), tool("news_read", "GET"), map[string]any{})
		if err != nil || !strings.Contains(out, "ok") {
			t.Fatalf("a run for %q of the app's bound tool on the lent key: %v %q", person, err, out)
		}
	}
	mu.Lock()
	last := seen[len(seen)-1]
	mu.Unlock()
	if last != "GET Bearer deploy-key" {
		t.Errorf("sent %q", last)
	}
	n := count()
	if _, err := dispatchTempToolUncached(run("bob", "read"), tool("news_read", "POST"), map[string]any{}); err == nil || count() != n {
		t.Errorf("a write on a key lent for reads: %v", err)
	}
	if _, err := dispatchTempToolUncached(run("bob", "read"), tool("news_other", "GET"), map[string]any{}); err == nil || !strings.Contains(err.Error(), "not bound") || count() != n {
		t.Errorf("a tool not bound to the secured key: %v", err)
	}
}

// An api tool with no credential reaches this network for gohort's own
// people (a marked context, ToolSession.FetchContext), the machine gohort
// runs on only for an administrator, never a cloud metadata address, and
// keeps to public addresses on a turn for a person outside gohort
// (unmarked). The test server is on this machine, so it stands in for this
// network for the administrator. The refusals come before anything is sent.
func TestAnUncredentialedCallReachesThisNetwork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"ok":true}`)) }))
	defer srv.Close()
	adb := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(adb, "boss", "pw", true)
	AuthSetUser(adb, "alice", "pw", false)
	prev := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prev })
	admin := (&ToolSession{Username: "boss"}).FetchContext()
	if out, err := dispatchPublicAPICall(admin, srv.URL+"/x", "GET", "", "", nil, 5); err != nil || !strings.Contains(out, "ok") {
		t.Errorf("a call on this network: %q %v", out, err)
	}
	here := (&ToolSession{Username: "alice"}).FetchContext()
	if _, err := dispatchPublicAPICall(here, srv.URL+"/x", "GET", "", "", nil, 5); err == nil || !strings.Contains(err.Error(), "machine gohort runs on") {
		t.Errorf("a person's call reached this machine: %v", err)
	}
	if _, err := dispatchPublicAPICall(here, "http://169.254.169.254/latest/", "GET", "", "", nil, 5); err == nil || !strings.Contains(err.Error(), "metadata") {
		t.Errorf("a call to the metadata address: %v", err)
	}
	outside := (&ToolSession{Username: "outside:key1:pat"}).FetchContext()
	if _, err := dispatchPublicAPICall(outside, srv.URL+"/x", "GET", "", "", nil, 5); err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Errorf("an outsider's call on this network: %v", err)
	}
}
