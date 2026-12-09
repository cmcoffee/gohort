package wsbridge

import (
	"strings"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/gohort-desktop/core"
)

// filesSwitch points the shared config at a temp folder and sets the switch.
func filesSwitch(t *testing.T) func(on bool) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	return func(on bool) {
		t.Helper()
		bc := core.ReadBridgeConfig()
		bc.FilesOff = !on
		if err := core.WriteBridgeConfig(bc); err != nil {
			t.Fatal(err)
		}
	}
}

// Switched off, a file call is refused before anybody is asked, under either
// spelling of its name; any other tool, and a file call with files on, goes
// on to the approval as before.
func TestAFileCallIsRefusedWhileFilesAreOff(t *testing.T) {
	set := filesSwitch(t)
	if msg := filesRefusal("filesystem_read_local_file"); msg != "" {
		t.Fatalf("files are on by default, but: %s", msg)
	}
	set(false)
	for _, name := range []string{"filesystem_read_local_file", "filesystem.list_directory", "filesystem_write_file"} {
		if msg := filesRefusal(name); !strings.Contains(msg, "switched off") {
			t.Errorf("%s: %q", name, msg)
		}
	}
	if msg := filesRefusal("screenshot"); msg != "" {
		t.Errorf("another tool was refused: %s", msg)
	}
	set(true)
	if msg := filesRefusal("filesystem_read_local_file"); msg != "" {
		t.Errorf("switched back on, still refused: %s", msg)
	}
}

// The bridge announces its tools again when the switch changes, once per
// change, and stops when the bridge does.
func TestTheBridgeAnnouncesAgainWhenFilesAreSwitched(t *testing.T) {
	set := filesSwitch(t)
	c := &wsClient{stop: make(chan struct{})}
	announced := make(chan struct{}, 8)
	done := make(chan struct{})
	start := core.FilesAllowed()
	go func() {
		c.watchFilesSwitch(start, 5*time.Millisecond, func() { announced <- struct{}{} })
		close(done)
	}()
	wait := func(what string) {
		t.Helper()
		select {
		case <-announced:
		case <-time.After(2 * time.Second):
			t.Fatalf("no announce after %s", what)
		}
	}
	set(false)
	wait("switching files off")
	set(true)
	wait("switching files on")
	time.Sleep(30 * time.Millisecond)
	if n := len(announced); n != 0 {
		t.Errorf("%d announce(s) with nothing changed", n)
	}
	close(c.stop)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the watcher did not stop with the bridge")
	}
}
