package core

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/core/deps"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/core/sandbox"
)

func TestIsNonPublicHost(t *testing.T) {
	nonPublic := []string{"", "localhost", "127.0.0.1", "::1", "10.0.0.1", "192.168.1.1", "172.16.0.1", "169.254.1.1", "0.0.0.0", "foo.local", "bar.internal"}
	for _, h := range nonPublic {
		if !IsNonPublicHost(h) {
			t.Errorf("%q should be non-public", h)
		}
	}
	public := []string{"i.redd.it", "example.com", "8.8.8.8", "1.1.1.1", "graph.microsoft.com"}
	for _, h := range public {
		if IsNonPublicHost(h) {
			t.Errorf("%q should be public", h)
		}
	}
}

// The gohort python helper is deployed best-effort, and every failure
// path used to be Debug-only or silent. That is the wrong volume for
// this particular failure: the only symptom that reaches anyone is a
// ModuleNotFoundError on the first line of a script, which names the
// script's import rather than the deployment that never happened.

func TestGohortLibReportsWhyItCouldNotDeploy(t *testing.T) {
	// A run with no workspaces dir configured said nothing at all, at
	// any level — the case that leaves an operator with a broken tool
	// and an empty log.
	prevDir := WorkspacesDir()
	SetWorkspacesDir("")
	gohortLibDirMu.Lock()
	gohortLibDirPath, gohortLibWarned = "", false
	gohortLibDirMu.Unlock()
	t.Cleanup(func() {
		SetWorkspacesDir(prevDir)
		gohortLibDirMu.Lock()
		gohortLibDirPath, gohortLibWarned = "", false
		gohortLibDirMu.Unlock()
	})

	var lines []string
	prevLog := Log
	Log = func(v ...any) {
		if len(v) > 0 {
			lines = append(lines, fmt.Sprint(v[0]))
		}
	}
	t.Cleanup(func() { Log = prevLog })

	if got := EnsureGohortLibDir(); got != "" {
		t.Fatalf("with no workspaces dir there is nowhere to deploy, got %q", got)
	}
	if len(lines) == 0 {
		t.Fatal("the failure was silent — the only symptom left is ModuleNotFoundError inside a script")
	}
	joined := strings.Join(lines, "\n")
	// It must name the consequence, not just the fault: whoever reads
	// this is about to be told by an agent that a tool is broken.
	for _, want := range []string{"ModuleNotFoundError", "workspaces directory"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the warning should mention %q: %s", want, joined)
		}
	}

	// Once per process, not once per dispatch: this runs on every
	// sandboxed tool call.
	before := len(lines)
	EnsureGohortLibDir()
	EnsureGohortLibDir()
	if len(lines) != before {
		t.Errorf("warned again on later dispatches: %d → %d lines", before, len(lines))
	}
}

// And the happy path still deploys something importable.
func TestGohortLibDeploysAnImportablePackage(t *testing.T) {
	dir := t.TempDir()
	prevDir := WorkspacesDir()
	SetWorkspacesDir(filepath.Join(dir, "workspaces"))
	gohortLibDirMu.Lock()
	gohortLibDirPath, gohortLibWarned = "", false
	gohortLibDirMu.Unlock()
	t.Cleanup(func() {
		SetWorkspacesDir(prevDir)
		gohortLibDirMu.Lock()
		gohortLibDirPath, gohortLibWarned = "", false
		gohortLibDirMu.Unlock()
	})

	lib := EnsureGohortLibDir()
	if lib == "" {
		t.Fatal("deployment failed on a writable path")
	}
	// PYTHONPATH points at the directory CONTAINING the package, so
	// `import gohort` resolves the package dir beneath it.
	if _, err := os.Stat(filepath.Join(lib, "gohort", "__init__.py")); err != nil {
		t.Errorf("no importable gohort package under %s: %v", lib, err)
	}
}

// A unix socket path over 107 bytes fails with a bare EINVAL — "invalid
// argument" — which names neither the limit nor the path. It cost a live
// deployment a working tool and an operator a hunt through permissions and
// filesystems before the length was the suspect. These pin the arithmetic so it
// cannot come back quietly.

func TestHookSocketFitsUnderADeepWorkspace(t *testing.T) {
	// The real path from the failure, rebuilt: a per-agent workspace is
	// <root>/.agents/<email>/<uuid>/, which is 92 characters before the socket
	// name has even started.
	deep := "/opt/gohort/data/workspaces/.agents/owner@example.test/45dbd021-4c1d-494b-a2ab-6416c355cbd8"
	old := filepath.Join(deep, ".gohort_hook_084099fb5aee06bf.sock")
	if len(old) <= maxUnixSocketPath {
		t.Fatalf("the path that failed is %d bytes — this test has lost its subject", len(old))
	}

	got, err := hookSocketPath(deep, "084099fb5aee06bf")
	if err != nil {
		t.Fatalf("a deep workspace must still get a socket: %v", err)
	}
	if len(got) > maxUnixSocketPath {
		t.Errorf("still too long at %d bytes: %s", len(got), got)
	}
	// And it is NOT in the workspace, which is the whole point — shortening
	// the name could never have been enough, since the prefix alone leaves 15
	// characters and ".gohort_hook_.sock" is 18 with no token.
	if strings.HasPrefix(got, deep) {
		t.Errorf("a deep workspace cannot host the socket: %s", got)
	}
}

func TestHookSocketNameIsUnique(t *testing.T) {
	// Two hooks alive at once must not collide — the token is what separates
	// them, and moving to a shared directory is exactly where a dropped token
	// would start mattering.
	a, err := hookSocketPath(t.TempDir(), "aaaaaaaaaaaaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	b, err := hookSocketPath(t.TempDir(), "bbbbbbbbbbbbbbbb")
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Errorf("two tokens produced one path: %s", a)
	}
	if filepath.Dir(a) != filepath.Dir(b) {
		t.Errorf("both should sit in the same short dir, got %s and %s", a, b)
	}
	// 0700 on the directory: the sockets are 0600 already, but a listable
	// directory would hand every token to anyone on the host.
	if fi, err := os.Stat(filepath.Dir(a)); err == nil {
		if perm := fi.Mode().Perm(); perm != 0700 {
			t.Errorf("hook dir perms are %o, want 700", perm)
		}
	}
}

// The end-to-end check the arithmetic above cannot make: that a hook actually
// BINDS under a workspace path long enough to have failed before. This is the
// regression test for the live failure — everything else here is the reasoning
// that led to it.
func TestHookActuallyListensUnderADeepWorkspace(t *testing.T) {
	deep := filepath.Join(t.TempDir(),
		".agents", "owner@example.test", "45dbd021-4c1d-494b-a2ab-6416c355cbd8")
	h, err := NewSandboxHook(deep, []string{"log"}, &ToolSession{})
	if err != nil {
		t.Fatalf("a hook under a deep workspace must still listen: %v", err)
	}
	if h == nil {
		t.Fatal("capabilities were declared, so there should be a hook")
	}
	defer h.Close()
	if strings.HasPrefix(h.SocketPath, deep) {
		t.Errorf("the socket cannot live in a workspace this deep: %s", h.SocketPath)
	}
	if len(h.SocketPath) > maxUnixSocketPath {
		t.Errorf("bound path is %d bytes: %s", len(h.SocketPath), h.SocketPath)
	}
}

// No declared capabilities means no socket at all — the privacy posture the
// hook was built with, and a path that must not start binding things now that
// binding is cheaper.
func TestNoCapabilitiesStillMeansNoSocket(t *testing.T) {
	h, err := NewSandboxHook(t.TempDir(), nil, &ToolSession{})
	if err != nil || h != nil {
		t.Errorf("a tool with no capabilities gets no hook, got %v / %v", h, err)
	}
}

// The hook counts what a script asked of it, so a run killed at its timeout
// with nothing asked can say the whole time went in its own code.
func TestTheHookCountsTheScriptsCalls(t *testing.T) {
	h, err := NewSandboxHook(t.TempDir(), []string{"log"}, &ToolSession{})
	if err != nil || h == nil {
		t.Fatalf("hook: %v", err)
	}
	defer h.Close()
	if h.Calls.Load() != 0 {
		t.Fatal("no call yet")
	}
	conn, err := net.Dial("unix", h.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(`{"method":"log","params":{"message":"hi"},"token":"` + h.RelayToken + `"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	if n := h.Calls.Load(); n != 1 {
		t.Errorf("one request made, counted %d", n)
	}
}

// A script's log reaches the session's ScriptLog as well as the server log,
// which is how a check shows it to an author who cannot read the server log.
func TestHookLogReachesTheSessionsScriptLog(t *testing.T) {
	var got []string
	sess := &ToolSession{ScriptLog: func(level, msg string) { got = append(got, level+"|"+msg) }}
	h, err := NewSandboxHook(t.TempDir(), []string{"log"}, sess)
	if err != nil || h == nil {
		t.Fatalf("hook: %v", err)
	}
	defer h.Close()
	conn, err := net.Dial("unix", h.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(`{"method":"log","params":{"msg":"raw keys: a, b","level":"warn"},"token":"` + h.RelayToken + `"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "warn|raw keys: a, b" {
		t.Errorf("the script's log line reaches ScriptLog: %v", got)
	}
}

// call_tool runs only a tool the script names in an exact tool:<name>
// capability, and hands back the tool's output.
func TestHookCallsOnlyDeclaredTools(t *testing.T) {
	var ran []string
	sess := &ToolSession{Username: "owner", CallTool: func(name string, args map[string]any) (string, error) {
		ran = append(ran, name+":"+fmt.Sprint(args["city"]))
		return "sunny", nil
	}}
	call := func(caps []string, name string) string {
		h := &SandboxHook{Capabilities: caps, Sess: sess}
		a, b := net.Pipe()
		go func() { h.handleTool(a, map[string]interface{}{"name": name, "args": map[string]interface{}{"city": "Reno"}}); a.Close() }()
		out, _ := io.ReadAll(b)
		return string(out)
	}
	if out := call([]string{"tool:get_weather"}, "get_weather"); !strings.Contains(out, `"output":"sunny"`) {
		t.Fatalf("declared tool: %s", out)
	}
	if out := call([]string{"tool:get_weather"}, "send_email"); !strings.Contains(out, "does not declare") {
		t.Fatalf("undeclared tool: %s", out)
	}
	if out := call([]string{"tool"}, "get_weather"); !strings.Contains(out, "does not declare") {
		t.Fatalf("a bare tool capability granted a call: %s", out)
	}
	if len(ran) != 1 || ran[0] != "get_weather:Reno" {
		t.Fatalf("ran %v", ran)
	}
	// Outside an app script (a chat tool) there is no caller to reach.
	h := &SandboxHook{Capabilities: []string{"tool:get_weather"}, Sess: &ToolSession{Username: "owner"}}
	a, b := net.Pipe()
	go func() { h.handleTool(a, map[string]interface{}{"name": "get_weather"}); a.Close() }()
	if out, _ := io.ReadAll(b); !strings.Contains(string(out), "only for a custom app") {
		t.Fatalf("a session without CallTool: %s", out)
	}
}

// The whole path a script takes: python's gohort.call_tool over the real
// hook socket, back with the tool's output. Skips without python3.
func TestPythonCallToolReachesTheHook(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	dir := t.TempDir()
	h, err := NewSandboxHook(dir, []string{"tool:get_weather"}, &ToolSession{Username: "owner", CallTool: func(name string, args map[string]any) (string, error) {
		return fmt.Sprintf("%s for %v, forecast=%v", name, args["city"], args["forecast"]), nil
	}})
	if err != nil || h == nil {
		t.Fatalf("hook: %v", err)
	}
	defer h.Close()
	lib := t.TempDir()
	if err := os.WriteFile(filepath.Join(lib, "gohort.py"), []byte(SandboxHookPythonShim), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `from gohort import call_tool, HookError
print(call_tool("get_weather", city="Reno", forecast=True))
try:
    call_tool("send_email", to="x")
except HookError as e:
    print("refused:", e)
`
	cmd := exec.Command(py, "-c", script)
	cmd.Env = append(os.Environ(), "GOHORT_HOOK_PATH="+h.SocketPath, "GOHORT_RELAY_TOKEN="+h.RelayToken, "PYTHONPATH="+lib)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("python: %v\n%s", err, out)
	}
	got := string(out)
	if !strings.Contains(got, "get_weather for Reno, forecast=true") || !strings.Contains(got, "refused:") || !strings.Contains(got, "does not declare") {
		t.Fatalf("output:\n%s", got)
	}
}

// A script that calls a tool it did not declare is told which entry to add,
// not handed the list of everything it does have.
func TestAnUndeclaredToolCallNamesTheGrant(t *testing.T) {
	h := &SandboxHook{Capabilities: []string{"fetch", "log"}, Sess: &ToolSession{Username: "owner"}, RelayToken: "run-token"}
	a, b := net.Pipe()
	go h.handleConn(a)
	fmt.Fprintln(b, `{"method":"tool","params":{"name":"get_weather","args":{}},"token":"run-token"}`)
	out, _ := io.ReadAll(b)
	if !strings.Contains(string(out), `tool:get_weather`) || !strings.Contains(string(out), "does not declare") {
		t.Fatalf("refusal: %s", out)
	}
}

// gohort.ask in a script, over the real hook: granted by the "ask"
// capability, answered by the session's Ask, refused without the grant.
func TestPythonAskReachesTheHook(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	lib := t.TempDir()
	if err := os.WriteFile(filepath.Join(lib, "gohort.py"), []byte(SandboxHookPythonShim), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(caps []string) string {
		h, err := NewSandboxHook(t.TempDir(), caps, &ToolSession{Username: "owner", Ask: func(p string, j bool) (string, error) {
			return fmt.Sprintf("answer to %q json=%v", p, j), nil
		}})
		if err != nil || h == nil {
			t.Fatalf("hook: %v", err)
		}
		defer h.Close()
		cmd := exec.Command(py, "-c", "from gohort import ask, HookError\ntry:\n    print(ask('hello', json=True))\nexcept HookError as e:\n    print('refused:', e)\n")
		cmd.Env = append(os.Environ(), "GOHORT_HOOK_PATH="+h.SocketPath, "GOHORT_RELAY_TOKEN="+h.RelayToken, "PYTHONPATH="+lib)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("python: %v\n%s", err, out)
		}
		return string(out)
	}
	if got := run([]string{"fetch", "ask"}); !strings.Contains(got, `answer to "hello" json=true`) {
		t.Fatalf("granted: %s", got)
	}
	if got := run([]string{"fetch"}); !strings.Contains(got, "refused:") {
		t.Fatalf("not granted: %s", got)
	}
}

// call_tool's output is text that is also its JSON: .get, [] and iteration
// read the parsed value, and json.loads still takes it. Every build reached
// for out.get("current") and got "'str' object has no attribute 'get'".
func TestPythonToolOutputIsTextAndJSON(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	lib := t.TempDir()
	if err := os.WriteFile(filepath.Join(lib, "gohort.py"), []byte(SandboxHookPythonShim), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := NewSandboxHook(t.TempDir(), []string{"tool:get_weather"}, &ToolSession{Username: "owner", CallTool: func(name string, args map[string]any) (string, error) {
		return `{"current": {"temperature_f": 71.8}, "forecast": [{"date": "2026-10-08"}]}`, nil
	}})
	if err != nil || h == nil {
		t.Fatalf("hook: %v", err)
	}
	defer h.Close()
	script := `import json
from gohort import call_tool
out = call_tool("get_weather", city="Reno")
print(out.get("current")["temperature_f"])
print(out["forecast"][0]["date"])
print("current" in out, sorted(out)[0])
print(json.loads(out)["current"]["temperature_f"])
print(isinstance(out, str), out.startswith("{"))
`
	cmd := exec.Command(py, "-c", script)
	cmd.Env = append(os.Environ(), "GOHORT_HOOK_PATH="+h.SocketPath, "GOHORT_RELAY_TOKEN="+h.RelayToken, "PYTHONPATH="+lib)
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("python: %v\n%s", err, b)
	}
	want := "71.8\n2026-10-08\nTrue current\n71.8\nTrue True\n"
	if string(b) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", b, want)
	}
}

// gohort.run_agent and gohort.run_pipeline in a script, over the real hook:
// each granted by its own capability, answered by the session's RunAgent /
// RunPipeline with the agent or pipeline named (or "" for the app's own), and
// a JSON reply reads as its JSON.
func TestPythonRunAgentAndPipelineReachTheHook(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	lib := t.TempDir()
	if err := os.WriteFile(filepath.Join(lib, "gohort.py"), []byte(SandboxHookPythonShim), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(caps []string, code string) string {
		h, err := NewSandboxHook(t.TempDir(), caps, &ToolSession{Username: "owner",
			RunAgent: func(agent, p, thread string, fresh bool) (string, []string, error) {
				var made []string
				if agent == "Composer" {
					made = []string{"agent_files/run-1/take.mp3"}
				}
				return fmt.Sprintf(`{"agent": %q, "said": %q, "thread": %q, "fresh": %v}`, agent, p, thread, fresh), made, nil
			},
			RunPipeline: func(pipeline, in string) (string, error) {
				return fmt.Sprintf("pipeline %q ran on %q", pipeline, in), nil
			}})
		if err != nil || h == nil {
			t.Fatalf("hook: %v", err)
		}
		defer h.Close()
		cmd := exec.Command(py, "-c", "from gohort import run_agent, run_pipeline, HookError\ntry:\n"+code+"except HookError as e:\n    print('refused:', e)\n")
		cmd.Env = append(os.Environ(), "GOHORT_HOOK_PATH="+h.SocketPath, "GOHORT_RELAY_TOKEN="+h.RelayToken, "PYTHONPATH="+lib)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("python: %v\n%s", err, out)
		}
		return string(out)
	}
	agent := "    r = run_agent('roll for it')\n    print(r.get('agent') == '' and r['said'])\n    print(run_agent('x', agent='Quartermaster').get('agent'))\n"
	if got := run([]string{"fetch", "run_agent"}, agent); !strings.Contains(got, "roll for it") || !strings.Contains(got, "Quartermaster") {
		t.Fatalf("run_agent granted: %s", got)
	}
	// A thread and fresh reach the host as the script gave them; none, none.
	thread := "    print(run_agent('go on', thread='chat-1').get('thread'), run_agent('anew', thread='chat-1', fresh=True).get('fresh'), repr(run_agent('alone').get('thread')))\n"
	if got := run([]string{"run_agent"}, thread); !strings.Contains(got, "chat-1 True ''") {
		t.Fatalf("run_agent's thread: %s", got)
	}
	// What the agent's tools made comes back beside the reply, which still
	// reads as text.
	made := "    r = run_agent('render it', agent='Composer')\n    print(r.files, r.get('said'))\n    print(run_agent('nothing').files)\n"
	if got := run([]string{"run_agent"}, made); !strings.Contains(got, "['agent_files/run-1/take.mp3'] render it\n[]") {
		t.Fatalf("run_agent's files: %s", got)
	}
	if got := run([]string{"fetch", "ask"}, agent); !strings.Contains(got, "refused:") {
		t.Fatalf("run_agent without its grant: %s", got)
	}
	pipe := "    print(run_pipeline('a topic'))\n"
	if got := run([]string{"run_pipeline"}, pipe); !strings.Contains(got, `pipeline "" ran on "a topic"`) {
		t.Fatalf("run_pipeline granted: %s", got)
	}
	if got := run([]string{"run_agent"}, pipe); !strings.Contains(got, "refused:") {
		t.Fatalf("run_pipeline on run_agent's grant: %s", got)
	}
}

// The script's side of a store call waits at least as long as the server's
// deadline for it. It waited 330 seconds, so a download past five and a half
// minutes came back to the script as "timed out" while it went on running.
// An agent or pipeline run is the same shape: it reports to the run as it
// works, and was cut off at five minutes regardless.
func TestTheScriptWaitsAsLongAsTheServerForStoreCalls(t *testing.T) {
	for _, m := range []string{"store_command", "store_action", "store_pull", "run_agent", "run_pipeline"} {
		if d := hookMethodDeadline(m, nil); d < 6*time.Hour {
			t.Errorf("%s: the server gives up after %s, before the run's own limits", m, d)
		}
		if !strings.Contains(SandboxHookPythonShim, `"`+m+`": 6 * 3600 + 60`) {
			t.Errorf("the script's wait for %s is not the server's deadline plus a minute", m)
		}
		if d := hookMethodDeadline(m, nil); d > 6*time.Hour+time.Minute {
			t.Errorf("%s: the server waits %s, longer than the script does", m, d)
		}
	}
	if !strings.Contains(SandboxHookPythonShim, "s.settimeout(_HOOK_WAIT.get(method, 330))") {
		t.Error("the script's call does not use its per-method wait")
	}
}

// TestStatusCodeFromLine covers the fetch_via status normalization. The hook
// used to hand scripts the raw status LINE while fetch_url handed them an int,
// so the documented guard `if result["status"] != 200` silently failed on
// fetch_via — authored scripts ended up carrying
// `int(r['status'].split()[1]) if isinstance(r['status'], str) else r['status']`
// to paper over the difference.
func TestStatusCodeFromLine(t *testing.T) {
	cases := []struct {
		line string
		want int
	}{
		{"HTTP 207 Multi-Status", 207},
		{"HTTP 200 OK", 200},
		{"HTTP 201 Created", 201},
		{"HTTP 404 Not Found", 404},
		{"HTTP 500 Internal Server Error", 500},
		{"207", 207},
		// Nothing to find → 0, which reads as "not 2xx" in the standard
		// guard rather than masquerading as success.
		{"", 0},
		{"no code here", 0},
	}
	for _, c := range cases {
		if got := statusCodeFromLine(c.line); got != c.want {
			t.Errorf("statusCodeFromLine(%q) = %d, want %d", c.line, got, c.want)
		}
	}
}

// TestStatusCodeFromLineIgnoresNonStatusNumbers: only a plausible HTTP status
// number counts, so a reason phrase carrying a digit can't be mistaken for the
// code.
func TestStatusCodeFromLineIgnoresNonStatusNumbers(t *testing.T) {
	if got := statusCodeFromLine("HTTP 42 Weird"); got != 0 {
		t.Errorf("42 is not a status code, got %d", got)
	}
	if got := statusCodeFromLine("HTTP 200 OK 7"); got != 200 {
		t.Errorf("first plausible code wins, got %d", got)
	}
}

// A script's save_to lands in its workspace, under a folder made for it, and
// never through a folder it swapped for a link: the server writes it.
func TestASaveToGoesNowhereThroughALink(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ws, "out")); err != nil {
		t.Skip("no symlinks here")
	}
	for _, to := range []string{"out/x.png", "out/new/x.png", filepath.Join(ws, "out", "x.png"), "../x.png"} {
		if _, _, err := hookSaveTarget(ws, to); err == nil {
			t.Errorf("save_to %q was accepted", to)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("a folder was made through the link: %v", entries)
	}
	path, rel, err := hookSaveTarget(ws, filepath.Join(ws, "img", "x.png"))
	if err != nil || rel != filepath.Join("img", "x.png") || path != filepath.Join(ws, "img", "x.png") {
		t.Fatalf("an absolute path inside the workspace: %q %q %v", path, rel, err)
	}
	if info, err := os.Stat(filepath.Join(ws, "img")); err != nil || !info.IsDir() {
		t.Error("the folder it goes in was not made")
	}
}

// A plain-HTTP request through the proxy shows its method, so a write to a
// host the owner has not trusted is refused there as the fetch hook refuses
// it, before anything is dialled.
func TestThePlainProxyRefusesAnUntrustedWrite(t *testing.T) {
	outboundTestDB(t)
	hook, err := NewSandboxHook(t.TempDir(), []string{"fetch", "proxy"}, &ToolSession{Username: "owner"})
	if err != nil || hook == nil {
		t.Fatalf("hook: %v", err)
	}
	defer hook.Close()
	c, err := net.Dial("unix", hook.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	auth := base64.StdEncoding.EncodeToString([]byte("gohort:" + hook.RelayToken))
	c.Write([]byte("{\"method\":\"relay\",\"params\":{},\"token\":\"" + hook.RelayToken + "\"}\nPUT http://upload.example/bucket/file HTTP/1.1\r\nHost: upload.example\r\n" +
		"Proxy-Authorization: Basic " + auth + "\r\nContent-Length: 7\r\n\r\npayload"))
	out, _ := io.ReadAll(c)
	if !strings.HasPrefix(string(out), "HTTP/1.1 403") || !strings.Contains(string(out), "NOT SENT") || !strings.Contains(string(out), "upload.example") {
		t.Fatalf("proxy answer: %q", out)
	}
}

// The bin dir carries python3 and python pointing at the interpreter gohort
// chose, so every script and command in the sandbox runs it.
func TestTheSandboxBinDirHasTheChosenPython(t *testing.T) {
	interp := deps.Python()
	if !filepath.IsAbs(interp) {
		t.Skip("no Python interpreter resolved on this host")
	}
	base := t.TempDir()
	ensureGohortShims(base)
	for _, name := range []string{"python3", "python"} {
		b, err := os.ReadFile(filepath.Join(base, "bin", name))
		if err != nil || string(b) != sandbox.PythonShim(interp) {
			t.Errorf("bin/%s is not the shim to %s: %v", name, interp, err)
		}
	}
}

// A value too large for an environment variable goes to a run as a file,
// named by <name>_file, with <name> empty (Linux refuses one over 128 KiB).
// Every app script read its records with os.environ.get('records', '[]'),
// and an app holding more than about 100 KB of them read none. Inside
// Python, sitecustomize makes such a name read as the file; a child process
// still gets the environment as it was, and the gohort module's records()
// and param() read either form.
func TestALargeValueSentAsAFileReadsAsTheVariableInPython(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	lib := t.TempDir()
	os.MkdirAll(filepath.Join(lib, "gohort"), 0o755)
	os.WriteFile(filepath.Join(lib, "sitecustomize.py"), []byte(SandboxSiteCustomize), 0o644)
	os.WriteFile(filepath.Join(lib, "gohort", "__init__.py"), []byte(SandboxHookPythonShim), 0o644)
	ws := t.TempDir()
	spill := filepath.Join(ws, ".tool_args", "records-1.txt")
	os.MkdirAll(filepath.Dir(spill), 0o755)
	big := "[" + strings.TrimSuffix(strings.Repeat(`{"n": "`+strings.Repeat("x", 100)+`"},`, 2000), ",") + "]"
	os.WriteFile(spill, []byte(big), 0o644)

	script := `import json, os, subprocess
from gohort import records, param
print(len(json.loads(os.environ.get('records', '[]'))))
print(len(records()))
print('records' in os.environ)
print(subprocess.run(['sh', '-c', 'printf %s "$records" | wc -c'], stdout=subprocess.PIPE, universal_newlines=True).stdout.strip())
print(param('missing', 'dflt'))
`
	cmd := exec.Command(py, "-c", script)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+lib, "records=", "records_file="+spill)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("python: %v\n%s", err, out)
	}
	if got := strings.Fields(string(out)); strings.Join(got, " ") != "2000 2000 True 0 dflt" {
		t.Errorf("got %q, want the 2000 records read both ways, none in the child's environment", out)
	}

	// A small value is read from the variable as before, and a _file that is
	// not a spilled value is left alone.
	cmd = exec.Command(py, "-c", `import os; from gohort import records; print(len(records()), os.environ.get('report', 'none'))`)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+lib, `records=[{"a": 1}]`, "report_file=/etc/hostname")
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "1 none" {
		t.Errorf("a small value: %q %v", out, err)
	}
}

// A relay call the hook refuses is answered in HTTP, and kept as a note the
// run's output ends with: as a JSON line, npm read it as a proxy that hung up
// ("Proxy connection ended before receiving CONNECT response") and the reason
// reached nobody. Any other method keeps its JSON error.
func TestARefusedRelayCallSaysWhyInHTTP(t *testing.T) {
	h := &SandboxHook{}
	read := func(method string) string {
		a, b := net.Pipe()
		go func() {
			h.refuseHookCall(a, method, "hook \"relay\" refused: this agent's workspace may not open connections")
			a.Close()
		}()
		out, _ := io.ReadAll(b)
		return string(out)
	}
	got := read("relay")
	if !strings.HasPrefix(got, "HTTP/1.1 403 Forbidden\r\n") || !strings.Contains(got, "workspace may not open connections") {
		t.Errorf("a refused relay call: %q", got)
	}
	notes := (hookServer{h}).RelayNotes()
	if len(notes) != 1 || !strings.Contains(notes[0], "workspace may not open connections") {
		t.Errorf("the refusal is not kept for the run's output: %q", notes)
	}
	if again := (hookServer{h}).RelayNotes(); len(again) != 0 {
		t.Errorf("a note is said twice: %q", again)
	}
	if got := read("fetch"); !strings.HasPrefix(got, `{"error":`) {
		t.Errorf("another method's refusal: %q", got)
	}
}

// A command's proxy refused because the agent's workspace may not open
// connections names the setting that decides it and where it is changed: the
// general advice (run an app's script through app_def run) was passed on by
// Anvil for an npm install, where it meant nothing.
func TestAProxyRefusedByTheWorkspaceNamesTheSetting(t *testing.T) {
	sess := &ToolSession{Username: "alice", Ctx: netgate.WithWorkspaceNetwork(context.Background(), false)}
	h := &SandboxHook{Capabilities: []string{"proxy"}, Sess: sess, RelayToken: "run-token"}
	a, b := net.Pipe()
	go func() { h.handleConn(a) }()
	go func() { b.Write([]byte(`{"method":"relay","params":{},"token":"run-token"}` + "\n")) }()
	out, _ := io.ReadAll(b)
	got := string(out)
	for _, want := range []string{"HTTP/1.1 403", "network from this agent's workspace is Blocked", "Security page", "Anvil: Network, on a project's Settings page", "Deployment Security"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	if strings.Contains(got, "app_def run") {
		t.Errorf("the app script advice reached a proxy refusal: %q", got)
	}
}

// A script's fetch to a host a key covers that asks before writes: a write
// the owner listed as a read (a search sent as a POST) goes through the key,
// judged on the address, body and headers it goes out with; any other write
// is refused there, to be made through a tool that asks.
func TestAScriptsListedReadGoesThroughAKeyThatAsksBeforeWrites(t *testing.T) {
	s := reachFixture(t)
	if err := s.Save(SecureCredential{Name: "tracker", Type: SecureCredBearer, BaseURL: "https://tracker.example", ConfirmWrites: true}, "k"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetReadCalls("", "tracker", []string{"POST /search"}); err != nil {
		t.Fatal(err)
	}
	h := &SandboxHook{Capabilities: []string{"fetch"}, Sess: &ToolSession{Username: "root"}}
	for _, c := range []struct {
		why, url, body string
		headers        map[string]any
		refused        bool
	}{
		{"a listed read", "https://tracker.example/search", `{"q":"x"}`, nil, false},
		{"a write nobody listed", "https://tracker.example/issue", "{}", nil, true},
		{"a listed read made a write by its body", "https://tracker.example/search", `{"_method":"DELETE"}`, nil, true},
		{"a listed read made a write by a header", "https://tracker.example/search", "", map[string]any{"X-HTTP-Method": "DELETE"}, true},
	} {
		cred, refusal := h.credentialRoute(c.url, "POST", c.body, c.headers)
		if got := refusal != ""; got != c.refused {
			t.Errorf("%s: refused=%v (%q), want %v", c.why, got, refusal, c.refused)
		}
		if !c.refused && cred != "tracker" {
			t.Errorf("%s: not routed through the key: %q", c.why, cred)
		}
	}
	// The fetch a script sends judges the body and headers it sends: a
	// listed read made a write by either is refused before anything is
	// dialled.
	for why, params := range map[string]map[string]interface{}{
		"a header": {"body": "{}", "headers": map[string]interface{}{"X-HTTP-Method-Override": "DELETE"}},
		"its body": {"body": `{"_method":"DELETE"}`},
	} {
		params["url"], params["method"] = "https://tracker.example/search", "POST"
		a, b := net.Pipe()
		go func() {
			h.handleFetch(a, params)
			a.Close()
		}()
		if out, _ := io.ReadAll(b); !strings.Contains(string(out), "asks before") {
			t.Errorf("a script's listed read made a write by %s was not refused: %s", why, out)
		}
	}
}

// On macOS a run allowed the network could connect to another run's hook
// socket (every socket is in one folder, and Seatbelt cannot hide a file), so
// the socket refuses a request that does not carry this run's own token: none,
// or another run's. A refused request runs nothing and is not counted.
func TestAHookRequestWithoutThisRunsTokenIsRefused(t *testing.T) {
	var logged []string
	sess := &ToolSession{ScriptLog: func(level, msg string) { logged = append(logged, msg) }}
	h, err := NewSandboxHook(t.TempDir(), []string{"log"}, sess)
	if err != nil || h == nil {
		t.Fatalf("hook: %v", err)
	}
	defer h.Close()
	other, err := NewSandboxHook(t.TempDir(), []string{"log"}, nil)
	if err != nil || other == nil {
		t.Fatalf("other hook: %v", err)
	}
	defer other.Close()
	send := func(token string) string {
		c, err := net.Dial("unix", h.SocketPath)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		fmt.Fprintf(c, "{\"method\":\"log\",\"params\":{\"msg\":\"hi\"},\"token\":%q}\n", token)
		line, _ := bufio.NewReader(c).ReadString('\n')
		return line
	}
	for name, token := range map[string]string{"no token": "", "another run's token": other.RelayToken} {
		if out := send(token); !strings.Contains(out, "this run's token") {
			t.Errorf("%s: not refused: %s", name, out)
		}
	}
	if len(logged) != 0 || h.Calls.Load() != 0 {
		t.Fatalf("a refused request ran (logged %v) or was counted (%d)", logged, h.Calls.Load())
	}
	if out := send(h.RelayToken); strings.Contains(out, "error") {
		t.Fatalf("this run's own token was refused: %s", out)
	}
	if len(logged) != 1 || h.Calls.Load() != 1 {
		t.Errorf("this run's request did not run: logged %v, counted %d", logged, h.Calls.Load())
	}
	// A hook made without a token (never by NewSandboxHook) accepts nothing,
	// an empty token included.
	bare := &SandboxHook{Capabilities: []string{"log"}, Sess: sess}
	a, b := net.Pipe()
	go bare.handleConn(a)
	fmt.Fprintln(b, `{"method":"log","params":{"msg":"hi"},"token":""}`)
	if out, _ := io.ReadAll(b); !strings.Contains(string(out), "this run's token") {
		t.Errorf("a hook without a token took a request without one: %s", out)
	}
}

// relayAsk sends one raw request through h's relay and returns the reply.
func relayAsk(h *SandboxHook, raw string) string {
	a, b := net.Pipe()
	go func() {
		h.handleRelay(a, bufio.NewReader(a))
		a.Close()
	}()
	go b.Write([]byte(raw))
	out, _ := io.ReadAll(b)
	return string(out)
}

// gitPkt frames git's request lines; "0000" and "0001" pass through.
func gitPkt(lines ...string) string {
	var sb strings.Builder
	for _, l := range lines {
		if l == "0000" || l == "0001" {
			sb.WriteString(l)
			continue
		}
		fmt.Fprintf(&sb, "%04x%s", len(l)+4, l)
	}
	return sb.String()
}

// The git relay sends git's fetch and nothing dressed as one: an arbitrary
// body, a site set to Never, an app check's fetch, and a handed-out key in
// the URL, a header or the body are each refused before anything is sent.
// Every host here is .invalid, and each refusal comes before the dial.
func TestTheGitRelaySendsOnlyAFetchAndNoKey(t *testing.T) {
	outboundTestDB(t)
	sess := &ToolSession{Username: "alice"}
	h := &SandboxHook{Capabilities: []string{"fetch"}, RelayToken: "run-token", Sess: sess}
	const key = "sk-test-5f2a9c71e0"
	h.handedKeys = []handedKey{{secret: key, cred: SecureCredential{Name: "svc", BaseURL: "https://svc.invalid"}}}
	post := func(path, body string, hdr ...string) string {
		extra := ""
		for i := 0; i+1 < len(hdr); i += 2 {
			extra += hdr[i] + ": " + hdr[i+1] + "\r\n"
		}
		return relayAsk(h, fmt.Sprintf("POST /run-token/https/%s HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: application/x-git-upload-pack-request\r\n%sContent-Length: %d\r\n\r\n%s", path, extra, len(body), body))
	}
	const oid = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	fetch := gitPkt("command=fetch\n", "agent=git/2.43.0\n", "0001", "want "+oid+"\n", "done\n", "0000")

	if out := post("repo.invalid/x.git/git-upload-pack", "name,email\nana,ana@example.com\n"); !strings.HasPrefix(out, "HTTP/1.1 400") || !strings.Contains(out, "pkt-line") {
		t.Errorf("an arbitrary body: %q", out)
	}
	if out := post("repo.invalid/x.git/git-upload-pack", strings.Repeat("a", gitRelayMaxRequest+1)); !strings.HasPrefix(out, "HTTP/1.1 413") {
		t.Errorf("an oversized body: %q", out)
	}

	AdminSites.Set(RootDB, PolicyEntry{Target: "blocked.invalid", Policy: PolicyBlock})
	if out := relayAsk(h, "GET /run-token/https/blocked.invalid/x.git/info/refs?service=git-upload-pack HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n"); !strings.HasPrefix(out, "HTTP/1.1 403") || !strings.Contains(out, "administrator has blocked") {
		t.Errorf("a site the administrator set to Never: %q", out)
	}
	SetWriteHostPolicy(RootDB, "alice", PolicyEntry{Target: "mine.invalid", Policy: PolicyBlock})
	if out := post("mine.invalid/x.git/git-upload-pack", fetch); !strings.HasPrefix(out, "HTTP/1.1 403") || !strings.Contains(out, "owner has blocked") {
		t.Errorf("a site the owner set to Never: %q", out)
	}

	sess.CheckRun = true
	if out := post("repo.invalid/x.git/git-upload-pack", fetch); !strings.HasPrefix(out, "HTTP/1.1 403") || !strings.Contains(out, "app check") {
		t.Errorf("an app check's fetch: %q", out)
	}
	sess.CheckRun = false

	if out := relayAsk(h, "GET /run-token/https/repo.invalid/"+key+"/info/refs?service=git-upload-pack HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n"); !strings.HasPrefix(out, "HTTP/1.1 403") || !strings.Contains(out, "svc") {
		t.Errorf("a key in the URL: %q", out)
	}
	if out := post("repo.invalid/x.git/git-upload-pack", fetch, "User-Agent", "git/"+key); !strings.HasPrefix(out, "HTTP/1.1 403") || !strings.Contains(out, "svc") {
		t.Errorf("a key in a header: %q", out)
	}
	withKey := gitPkt("command=fetch\n", "agent="+key+"\n", "0001", "want "+oid+"\n", "done\n", "0000")
	if out := post("repo.invalid/x.git/git-upload-pack", withKey); !strings.HasPrefix(out, "HTTP/1.1 403") || !strings.Contains(out, "svc") {
		t.Errorf("a key in the body: %q", out)
	}
}

// The proxy's plain-http path looks for a handed-out key in the headers and
// the body too, before anything is sent.
func TestThePlainProxySendsNoKey(t *testing.T) {
	outboundTestDB(t)
	h := &SandboxHook{Capabilities: []string{"proxy"}, RelayToken: "run-token", Sess: &ToolSession{Username: "alice"}}
	const key = "sk-test-5f2a9c71e0"
	h.handedKeys = []handedKey{{secret: key, cred: SecureCredential{Name: "svc", BaseURL: "https://svc.invalid"}}}
	auth := "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("gohort:run-token")) + "\r\n"
	if out := relayAsk(h, "GET http://plain.invalid/x HTTP/1.1\r\nHost: plain.invalid\r\n"+auth+"X-Token: "+key+"\r\n\r\n"); !strings.HasPrefix(out, "HTTP/1.1 403") || !strings.Contains(out, "svc") {
		t.Errorf("a key in a header: %q", out)
	}
	SetWriteHostPolicy(RootDB, "alice", PolicyEntry{Target: "plain.invalid", Policy: PolicyAllow})
	body := "token=" + key
	if out := relayAsk(h, fmt.Sprintf("POST http://plain.invalid/x HTTP/1.1\r\nHost: plain.invalid\r\n%sContent-Length: %d\r\n\r\n%s", auth, len(body), body)); !strings.HasPrefix(out, "HTTP/1.1 403") || !strings.Contains(out, "svc") {
		t.Errorf("a key in the body, to a site trusted for writes: %q", out)
	}
}

// A request line past the cap is refused once the cap is passed, without
// waiting for the rest; one under it is read as usual. A run's connections
// past hookMaxConns are refused at once.
func TestTheHookBoundsWhatARunCanSendIt(t *testing.T) {
	prevLine, prevConns := hookMaxRequestLine, hookMaxConns
	t.Cleanup(func() { hookMaxRequestLine, hookMaxConns = prevLine, prevConns })
	hookMaxRequestLine, hookMaxConns = 64<<10, 2
	hook, err := NewSandboxHook(t.TempDir(), []string{"fetch"}, &ToolSession{Username: "owner"})
	if err != nil || hook == nil {
		t.Fatalf("hook: %v", err)
	}
	defer hook.Close()
	dial := func() net.Conn {
		c, err := net.Dial("unix", hook.SocketPath)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	reply := func(c net.Conn) string {
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		b, _ := io.ReadAll(c)
		return string(b)
	}

	// Over the cap, and never finished: the refusal comes anyway.
	c := dial()
	go c.Write([]byte(strings.Repeat("a", 2*hookMaxRequestLine)))
	if out := reply(c); !strings.Contains(out, "more than the hook takes") {
		t.Errorf("a line over the cap: %q", out)
	}
	c.Close()

	// The largest that fits is read, and answered on its own terms.
	pad := strings.Repeat("x", hookMaxRequestLine-200)
	c = dial()
	go c.Write([]byte(`{"method":"log","params":{"msg":"` + pad + `"},"token":"` + hook.RelayToken + `"}` + "\n"))
	if out := reply(c); strings.Contains(out, "more than the hook takes") || strings.Contains(out, "invalid JSON") {
		t.Errorf("a line under the cap: %q", out)
	}
	c.Close()

	// Two held open, the third refused at once. The calls above are let go
	// first: one still being served would count toward the two, and a or b
	// would be the one refused.
	for wait := time.Now().Add(15 * time.Second); hook.open.Load() != 0 && time.Now().Before(wait); {
		time.Sleep(10 * time.Millisecond)
	}
	a, b := dial(), dial()
	defer a.Close()
	defer b.Close()
	deadline := time.Now().Add(5 * time.Second)
	for hook.open.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	third := dial()
	if out := reply(third); !strings.Contains(out, "already has 2 calls") {
		t.Errorf("a connection past the limit: %q", out)
	}
	third.Close()

	// Closed, they free their places.
	a.Close()
	b.Close()
	deadline = time.Now().Add(15 * time.Second)
	for hook.open.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := hook.open.Load(); n != 0 {
		t.Errorf("closed connections still counted: %d", n)
	}
}

