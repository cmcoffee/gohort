package ui

// The channel editor picks where a channel's messages come from (a source and
// a chat on it) when the host lists sources. It sends the pair only once the
// person changed it: an edit that leaves it alone must not relink the channel,
// which would move a chat off whichever channel answers it now.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTheChannelEditorSendsItsSourceOnlyWhenChanged(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("assets", "runtime", "30_agent_loop_panel.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	for _, want := range []string{
		"fetchJSON(substituteExtras(cfg.channel_sources_url))",
		"'source=' + encodeURIComponent(svc)",
		"if (linkTouched) {\n          payload.source = srcSel.value;",
		"if (cur && (c.id === cur || c.handle === cur))",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("the channel editor's source picker lost %q", want)
		}
	}
	if strings.Count(src, "linkTouched = true") != 3 {
		t.Error("the source, the chat and the typed chat must each mark the link changed, and nothing else may")
	}
}
