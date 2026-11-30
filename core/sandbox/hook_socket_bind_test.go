package sandbox

// Binding the broker's socket into the sandbox.
//
// The broker itself lives in core — what a confined process may ask for is
// credential enforcement, not confinement. What is HERE is the mechanics half:
// given a socket path, does the sandbox make it reachable, exactly once, before
// the separator bwrap reads the command after.

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// brokerSocket makes a real unix socket where core's broker makes one outside
// a workspace (TMPDIR/HookSocketDirName/<token>.sock), with TMPDIR pointed at
// a short folder of the test's own, so nothing lands in the host's temp dir.
func brokerSocket(t *testing.T) string {
	t.Helper()
	tmp, err := os.MkdirTemp("", "hk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tmp) })
	t.Setenv("TMPDIR", tmp)
	dir := filepath.Join(os.TempDir(), HookSocketDirName)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "deadbeef.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("cannot make a unix socket here: %v", err)
	}
	t.Cleanup(func() { l.Close() })
	return sock
}

func TestASocketOutsideTheWorkspaceGetsItsOwnBind(t *testing.T) {
	ws := "/tmp/ws"
	sock := brokerSocket(t)
	argv := bwrapArgvWithEnv(ws, "true", map[string]string{"GOHORT_HOOK_PATH": sock}, false)

	var bound bool
	for i := 0; i+2 < len(argv); i++ {
		if argv[i] == "--bind" && argv[i+1] == sock && argv[i+2] == sock {
			bound = true
		}
	}
	if !bound {
		t.Errorf("a socket outside the workspace needs its own bind, got:\n%v", argv)
	}
	// The bind must land before the "--" separator or bwrap reads it as part
	// of the command to exec.
	sep, at := -1, -1
	for i, a := range argv {
		if a == "--" && sep < 0 {
			sep = i
		}
		if a == "--bind" && i+1 < len(argv) && argv[i+1] == sock {
			at = i
		}
	}
	if at > sep {
		t.Errorf("the bind landed after the separator (%d > %d)", at, sep)
	}
}

func TestASocketInsideTheWorkspaceIsNotBoundTwice(t *testing.T) {
	// The workspace is already bind-mounted whole. Mounting a file inside it
	// again is a second mount over an existing one, which bwrap rejects —
	// taking down every hook-using tool on a deployment whose paths were
	// short enough that nothing was ever broken.
	ws := "/tmp/ws"
	sock := filepath.Join(ws, ".gohort_hook_deadbeef.sock")
	argv := bwrapArgvWithEnv(ws, "true", map[string]string{"GOHORT_HOOK_PATH": sock}, false)
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "--bind" && argv[i+1] == sock {
			t.Errorf("a socket already inside the workspace was bound again:\n%v", argv)
		}
	}
	// It is still handed to the script either way.
	joined := strings.Join(argv, " ")
	if !strings.Contains(joined, "GOHORT_HOOK_PATH") {
		t.Errorf("the path must still reach the sandbox env:\n%v", argv)
	}
}

func TestWithinDirIsNotAPrefixMatch(t *testing.T) {
	if !withinDir("/tmp/ws/a.sock", "/tmp/ws") {
		t.Error("a file in the dir is within it")
	}
	// "/tmp/ws-other" starts with "/tmp/ws" as a string and is a different
	// directory. A prefix test here would skip the bind and leave the socket
	// unreachable inside the sandbox.
	if withinDir("/tmp/ws-other/a.sock", "/tmp/ws") {
		t.Error("a sibling with a shared prefix is not within")
	}
	if withinDir("/other/a.sock", "/tmp/ws") {
		t.Error("an unrelated path is not within")
	}
	// No workspace means nothing contains it, so the bind is added.
	if withinDir("/tmp/a.sock", "") {
		t.Error("an empty dir contains nothing")
	}
}

// GOHORT_HOOK_PATH arrives in the same map as a caller's variables, so the
// sandbox mounts it only when it is a real socket in the broker's folder. A
// value naming any other host path (the data folder, one file of it) was
// mounted read-write. From the audit of v0.9.757 (finding 1).
func TestACallerChosenHookPathIsNotMounted(t *testing.T) {
	ws := t.TempDir()
	sock := brokerSocket(t)
	victim := t.TempDir() // stands in for the data folder: outside the workspace
	notSock := filepath.Join(filepath.Dir(sock), "plain-file")
	if err := os.WriteFile(notSock, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]string{
		"a host folder":                      victim,
		"a file in the socket folder":        notSock,
		"a path that climbs out":             filepath.Join(filepath.Dir(sock), "..", "..", filepath.Base(victim)),
		"a socket path with a doubled slash": strings.Replace(sock, "/"+HookSocketDirName+"/", "/"+HookSocketDirName+"//", 1),
	} {
		env := map[string]string{"GOHORT_HOOK_PATH": p}
		argv := strings.Join(bwrapArgvWithEnv(ws, "true", env, false), " ")
		if strings.Contains(argv, "--bind "+p+" ") {
			t.Errorf("%s was mounted by bwrap: %s", name, p)
		}
		cmd := bwrapSandbox{path: "/nonexistent/bwrap"}.build(context.Background(), sandboxRun{
			Kind: sandboxShellRun, Command: "true", WorkspaceDir: ws, Env: env,
		})
		if strings.Contains(strings.Join(cmd.Args, " "), "--bind "+p+" ") {
			t.Errorf("%s was mounted by the bwrap backend: %s", name, p)
		}
		c := containerSandbox{path: "/usr/bin/podman", kind: "podman", image: "img"}
		if strings.Contains(strings.Join(c.build(context.Background(), sandboxRun{
			Kind: sandboxShellRun, Command: "true", WorkspaceDir: ws, Env: env,
		}).Args, " "), p+":"+p) {
			t.Errorf("%s was mounted by the container backend: %s", name, p)
		}
		spec := seatbeltSandbox{}.build(context.Background(), sandboxRun{Kind: sandboxShellRun, Command: "true", WorkspaceDir: ws, Env: env})
		if strings.Contains(strings.Join(spec.Args, " "), sbLiteral(p)) {
			t.Errorf("%s was opened by the Seatbelt profile: %s", name, p)
		}
	}
	// The broker's own socket still gets its mount.
	if !strings.Contains(strings.Join(bwrapArgvWithEnv(ws, "true", map[string]string{"GOHORT_HOOK_PATH": sock}, false), " "), "--bind "+sock+" "+sock) {
		t.Error("the broker's own socket lost its mount")
	}
}
