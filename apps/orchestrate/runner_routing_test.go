package orchestrate

import (
	"testing"

	_ "github.com/cmcoffee/gohort/apps/gohorthelp"
	. "github.com/cmcoffee/gohort/core"
)

// Every agent can look gohort itself up (gohort_help) rather than describe
// its pages from memory, and the lookup only reads.
func TestEveryAgentCanLookUpGohortItself(t *testing.T) {
	turn, _ := machineTurnFixture(t, residentMachine())
	for _, td := range turn.frameworkConversationalTools(&ToolSession{}) {
		if td.Tool.Name != "gohort_help" {
			continue
		}
		if len(td.Tool.Caps) != 1 || td.Tool.Caps[0] != CapRead {
			t.Errorf("gohort_help should only read, declares %v", td.Tool.Caps)
		}
		return
	}
	t.Fatal("gohort_help is not among an agent's framework tools")
}
