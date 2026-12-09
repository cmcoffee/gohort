package filesystem

import (
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/gohort-desktop/core"
)

// Switched off, no file tool is in the list the bridge announces, and none can
// be called; switched on, all eight are back.
func TestFileToolsLeaveTheListWhenSwitchedOff(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	files := func() int {
		n := 0
		for _, tl := range core.RegisteredTools() {
			if core.IsFileTool(tl.Name()) {
				n++
			}
		}
		return n
	}
	if n := files(); n != 8 {
		t.Fatalf("%d file tools with files on, want 8", n)
	}
	bc := core.ReadBridgeConfig()
	bc.FilesOff = true
	if err := core.WriteBridgeConfig(bc); err != nil {
		t.Fatal(err)
	}
	if n := files(); n != 0 {
		t.Errorf("%d file tools announced with files off", n)
	}
	if _, ok := core.FindTool("filesystem_read_local_file"); ok {
		t.Error("a file tool can still be called with files off")
	}
	if _, err := core.InvokeTool(t.Context(), "filesystem_list_directory", map[string]any{"path": dir}); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Errorf("a call with files off: %v", err)
	}
	bc.FilesOff = false
	if err := core.WriteBridgeConfig(bc); err != nil {
		t.Fatal(err)
	}
	if n := files(); n != 8 {
		t.Errorf("%d file tools after switching back on", n)
	}
}
