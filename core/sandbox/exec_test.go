package sandbox

import (
	"os"
	"os/exec"
	"strings"
	"testing"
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
