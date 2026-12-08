package mcpserver

import (
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
)

// The status page names the default agent as a person knows it, with the id
// a client passes beside it; with no name to go by, the id alone.
func TestTheDefaultAgentIsNamed(t *testing.T) {
	t.Cleanup(func() { RegisterAgentNamer(nil) })
	RegisterAgentNamer(func(string) []ui.SelectOption {
		return []ui.SelectOption{{Value: "other", Label: "Other"}, {Value: defaultAgent, Label: "Chat"}}
	})
	if got := defaultAgentLabel("user1"); got != "Chat ("+defaultAgent+")" {
		t.Errorf("named: %q", got)
	}
	RegisterAgentNamer(nil)
	if got := defaultAgentLabel("user1"); got != defaultAgent {
		t.Errorf("with no names: %q", got)
	}
}
