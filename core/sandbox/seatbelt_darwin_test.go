package sandbox

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The one Seatbelt test that runs the real thing (macOS only: the CI macos
// job). A run allowed the network loads its profile under sandbox-exec and
// tries three unix sockets: its own hook socket (reached), another run's in
// the same folder (refused by the profile), and an ordinary socket elsewhere
// (reached: the deny is the hook folder, not every socket, or a networked run
// could not use the resolver). Proves macOS accepts the rule as written,
// which the text tests cannot.
func TestANetworkedMacRunReachesItsOwnHookSocketAndNoOther(t *testing.T) {
	if _, err := os.Stat(seatbeltBinary); err != nil {
		t.Skip("no sandbox-exec")
	}
	if _, err := os.Stat("/usr/bin/nc"); err != nil {
		t.Skip("no nc")
	}
	dir := filepath.Join(os.TempDir(), HookSocketDirName)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Short paths: a unix socket path is cut at 104 bytes on macOS.
	elsewhere, err := os.MkdirTemp("", "sbt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(elsewhere) })
	listen := func(path string) chan struct{} {
		os.Remove(path)
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close(); os.Remove(path) })
		hit := make(chan struct{}, 1)
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				select {
				case hit <- struct{}{}:
				default:
				}
				c.Close()
			}
		}()
		return hit
	}
	stamp := strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "")
	own := filepath.Join(dir, "t-own-"+stamp+".sock")
	other := filepath.Join(dir, "t-other-"+stamp+".sock")
	plain := filepath.Join(elsewhere, "p.sock")
	ownHit, otherHit, plainHit := listen(own), listen(other), listen(plain)

	profile := seatbeltProfile(seatbeltSpec{Workspace: elsewhere, AllowNetwork: true, HookSocket: own})
	try := func(sock string, hit chan struct{}) (bool, string) {
		cmd := exec.Command(seatbeltBinary, "-p", profile, "/usr/bin/nc", "-U", "-w", "2", sock)
		cmd.Stdin = strings.NewReader("x\n")
		out, _ := cmd.CombinedOutput()
		select {
		case <-hit:
			return true, string(out)
		case <-time.After(3 * time.Second):
			return false, string(out)
		}
	}
	if ok, out := try(own, ownHit); !ok {
		t.Fatalf("the run cannot reach its own hook socket (if the profile did not load, sandbox-exec says why): %s\nprofile:\n%s", out, profile)
	}
	if ok, out := try(plain, plainHit); !ok {
		t.Errorf("an ordinary unix socket outside the hook folder is refused: %s", out)
	}
	if ok, _ := try(other, otherHit); ok {
		t.Error("the run reached another run's hook socket")
	}
}
