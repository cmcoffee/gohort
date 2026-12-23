package orchestrate

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// The line a run leaves on the agent that ran it says, by name, which agent's
// Cortex holds the full report, with brackets in the name kept from closing
// the pointer's own early.
func TestThePointerNamesTheAgentTheReportWentTo(t *testing.T) {
	_, udb := familyFixture(t)
	if _, err := saveAgent(udb, AgentRecord{ID: "a-ops", Name: "Ops [east]", Owner: "alice", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	if got := reportGoesTo(udb, "a-writer"); got != "full report in the cortex of Writer" {
		t.Errorf("named: %q", got)
	}
	if got := reportGoesTo(udb, "a-ops"); got != "full report in the cortex of Ops (east)" {
		t.Errorf("with brackets: %q", got)
	}
	if got := reportGoesTo(udb, "a-gone"); got != "full report in the cortex of the agent it reports to" {
		t.Errorf("an agent that is gone: %q", got)
	}
}

// A run reported to another agent leaves its full report in that agent's
// Cortex and, in the Cortex of the agent that ran it, a line naming where.
func TestARunReportedElsewhereSaysWhere(t *testing.T) {
	app, udb := familyFixture(t)
	if _, err := saveAgent(udb, AgentRecord{ID: "a-scout", Name: "Scout", Owner: "alice", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	sa := StandingAgent{Owner: "alice", Name: "Series", AgentID: "a-writer", ReportAgentID: "a-scout", Mission: "m", IntervalSeconds: 3600}
	app.reportStanding(context.Background(), sa, RunRecord{Raw: "Cycle done.\nThree posts landed."})
	thread := func(agent string) string {
		s, _ := loadChatSession(udb, agent, cortexSessionID(agent))
		var b strings.Builder
		for _, m := range s.Messages {
			b.WriteString(m.Content + "\n")
		}
		return b.String()
	}
	if got := thread("a-writer"); !strings.Contains(got, "Cycle done. [full report in the cortex of Scout]") || strings.Contains(got, "Three posts landed") {
		t.Errorf("the runner's Cortex: %q", got)
	}
	if got := thread("a-scout"); !strings.Contains(got, "Three posts landed") {
		t.Errorf("the reporter's Cortex: %q", got)
	}
}
