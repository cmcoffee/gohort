package sandbox

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// A run with the proxy grant gets HTTP(S)_PROXY through its relay, the token
// as the password, loopback kept off it, and the relay started first; only on
// a backend whose relay is the run's own, and only with a relay to use.
func TestProxyEnvPointsHTTPClientsAtTheRelay(t *testing.T) {
	relay := func() map[string]string {
		return map[string]string{"GOHORT_HOOK_PATH": "/h.sock", RelayPort: "41234", "GOHORT_RELAY_TOKEN": "tok"}
	}
	for _, sb := range []sandboxBackend{bwrapSandbox{}, seatbeltSandbox{}} {
		env := relay()
		cmd := proxyEnv(sb, env, "pip install x")
		if env["HTTPS_PROXY"] != "http://gohort:tok@127.0.0.1:41234" || env["http_proxy"] != env["HTTPS_PROXY"] || !strings.Contains(env["NO_PROXY"], "127.0.0.1") {
			t.Errorf("%s: env %v", sb.name(), env)
		}
		if !strings.HasSuffix(cmd, "; pip install x") || !strings.Contains(cmd, "_gohort_relay") {
			t.Errorf("%s: the relay starts before the command: %q", sb.name(), cmd)
		}
	}
	env := relay()
	if cmd := proxyEnv(noSandbox{}, env, "pip install x"); cmd != "pip install x" || env["HTTPS_PROXY"] != "" {
		t.Errorf("an unconfined run has the host's network, and no relay of its own: %q %v", cmd, env)
	}
	env = relay()
	delete(env, "GOHORT_RELAY_TOKEN")
	if cmd := proxyEnv(bwrapSandbox{}, env, "x"); cmd != "x" || env["HTTPS_PROXY"] != "" {
		t.Errorf("no token, no proxy: %q %v", cmd, env)
	}
}

// A relay that does not start says why, and the command still runs: thrown
// away, its error left npm pointed at a proxy that was not there, retrying in
// silence.
func TestARelayThatDoesNotStartSaysWhy(t *testing.T) {
	dir := t.TempDir()
	failing := dir + "/relay_fails"
	if err := os.WriteFile(failing, []byte("#!/bin/sh\necho 'cannot listen on 127.0.0.1:41234: Operation not permitted' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, _ := exec.Command("/bin/sh", "-c", relayStart(failing)+"echo ran").CombinedOutput()
	got := string(out)
	if !strings.Contains(got, "network relay did not start") || !strings.Contains(got, "Operation not permitted") || !strings.Contains(got, "ran") {
		t.Errorf("a failed relay: %q", got)
	}
	working := dir + "/relay_works"
	if err := os.WriteFile(working, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, _ := exec.Command("/bin/sh", "-c", relayStart(working)+"echo ran").CombinedOutput(); string(out) != "ran\n" {
		t.Errorf("a relay that started printed something: %q", out)
	}
	// The relay itself names its reason.
	if _, err := exec.LookPath("python3"); err == nil {
		out, _ := exec.Command("python3", "-I", "-c", RelayShim).CombinedOutput()
		if !strings.Contains(string(out), "no relay port or hook") {
			t.Errorf("the relay without a port: %q", out)
		}
	}
}

type notingHook struct{ notes []string }

func (notingHook) Path() string           { return "" }
func (notingHook) Env() map[string]string { return nil }
func (notingHook) Close()                 {}
func (h notingHook) RelayNotes() []string { return h.notes }

// What the relay refused ends the run's output: npm prints only that the
// proxy failed, never why.
func TestARunsOutputEndsWithWhatItsRelayRefused(t *testing.T) {
	res := withRelayNotes(SandboxedShellResult{Output: "npm error code FETCH_ERROR"}, notingHook{notes: []string{"NOT CONNECTED: mirror.example is not a package source"}})
	if res.Output != "npm error code FETCH_ERROR\ngohort: NOT CONNECTED: mirror.example is not a package source\n" {
		t.Errorf("output: %q", res.Output)
	}
	if res := withRelayNotes(SandboxedShellResult{Output: "ok\n"}, notingHook{}); res.Output != "ok\n" {
		t.Errorf("a run with nothing refused: %q", res.Output)
	}
}

// Every bwrap command line drops all capabilities and asks for its own user
// namespace, before the command: run as root, bwrap otherwise keeps every
// capability, and a sandboxed command could remount its read-only binds.
func TestEveryBwrapRunHoldsNoPrivilege(t *testing.T) {
	for name, argv := range map[string][]string{
		"shell":  bwrapArgv("/tmp/ws", "true", true),
		"pipe":   bwrapPipeArgv("true"),
		"script": bwrapScriptArgv("python3", "pass"),
	} {
		end := slices.Index(argv, "--")
		if end < 0 {
			t.Fatalf("%s: no -- before the command: %v", name, argv)
		}
		flags := argv[:end]
		if !slices.Contains(flags, "--unshare-user-try") {
			t.Errorf("%s: no user namespace asked for: %v", name, flags)
		}
		if i := slices.Index(flags, "--cap-drop"); i < 0 || i+1 >= len(flags) || flags[i+1] != "ALL" {
			t.Errorf("%s: capabilities not dropped: %v", name, flags)
		}
	}
}

// And a real sandboxed command holds none, and cannot gain one: nothing
// effective, permitted or ambient, and no-new-privileges set, so a setuid or
// file-capability program it runs gets nothing either. (Its bounding set is
// not checked: bwrap leaves it full inside the user namespace it makes, and
// with nothing held and no way to gain, it grants nothing.)
func TestASandboxedCommandHasNoCapabilities(t *testing.T) {
	if !activeSandbox().confines() {
		t.Skip("no confining backend on this host")
	}
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("not a bubblewrap host")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res := RunSandboxedShell(ctx, "grep -E '^(Cap(Eff|Prm|Amb)|NoNewPrivs):' /proc/self/status", limitTestWorkspace(t))
	for _, want := range []string{"CapEff:\t0000000000000000", "CapPrm:\t0000000000000000", "CapAmb:\t0000000000000000", "NoNewPrivs:\t1"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("want %q in a sandboxed command's status:\n%s", want, res.Output)
		}
	}
}
