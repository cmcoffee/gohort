package ui

// A ToggleGroup reads its record again when its source is invalidated, so a
// button beside it that changed the same record (one that switches it all
// off) leaves the switch showing where it is now, not where it was.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAToggleGroupReloadsWhenItsSourceChanges(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("assets", "runtime", "10_basics.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	start := strings.Index(src, "components.toggle_group = function(cfg) {")
	if start < 0 {
		t.Fatal("no toggle_group component")
	}
	body := src[start:]
	if end := strings.Index(body, "\n  };\n"); end > 0 {
		body = body[:end]
	}
	if !strings.Contains(body, "window.addEventListener('ui-data-changed'") ||
		!strings.Contains(body, "sources.indexOf(cfg.source) >= 0 && document.body.contains(wrap)) load();") {
		t.Error("a ToggleGroup no longer reloads when its source is invalidated")
	}
}
