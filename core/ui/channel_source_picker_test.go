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

// A channel is edited on the rail of the agent it belongs to, and the save URL
// carries that agent. The editor once offered an Agent dropdown to re-point it
// at another agent, which the owner found out of place: there is no such field.
func TestTheChannelEditorOffersNoAgentPicker(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("assets", "runtime", "30_agent_loop_panel.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	i := strings.Index(src, "function channelForm(ch) {")
	if i < 0 {
		t.Fatal("channelForm not found")
	}
	form := src[i:]
	if j := strings.Index(form, "\n    function "); j > 0 {
		form = form[:j]
	}
	for _, bad := range []string{"railFieldLabel('Agent'", "payload.agent_id", "channel_agents_url"} {
		if strings.Contains(form, bad) {
			t.Errorf("the channel editor offers a different agent again: %q", bad)
		}
	}
}
