package orchestrate

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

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

// Where a standing run reports: the agent it reports to and the session it
// was set up in; the agent that runs it for a record older than the reporter
// field, and for one whose reporter was deleted.
func TestAStandingRunReportsToItsRunnerWhenItsReporterIsGone(t *testing.T) {
	_, udb := familyFixture(t)
	if _, err := saveAgent(udb, AgentRecord{ID: "a-scout", Name: "Scout", Owner: "alice", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		reporter, session string
		agent, wantSess   string
		gone              bool
	}{
		"reports to another": {"a-scout", "s-1", "a-scout", "s-1", false},
		"by name":            {"Scout", "s-1", "a-scout", "s-1", false},
		"older record":       {"", "", "a-writer", "", false},
		"reporter deleted":   {"a-gone", "s-1", "a-writer", "", true},
	} {
		agent, sess, gone := standingReportTo(udb, StandingAgent{Owner: "alice", AgentID: "a-writer", ReportAgentID: c.reporter, ReportSessionID: c.session})
		if agent != c.agent || sess != c.wantSess || gone != c.gone {
			t.Errorf("%s: got (%q, %q, %v), want (%q, %q, %v)", name, agent, sess, gone, c.agent, c.wantSess, c.gone)
		}
	}
	if agent, _, _ := standingReportTo(udb, StandingAgent{Owner: "alice", ReportAgentID: "a-gone", PipelineID: "p1"}); agent != "" {
		t.Errorf("a pipeline schedule whose agent is gone reports to %q", agent)
	}
}

// A run whose reporter was deleted leaves its full report in the Cortex of
// the agent that ran it, with no pointer to a thread nobody can open; the
// editor names the deleted reporter as one.
func TestARunWhoseReporterWasDeletedReportsWhereItRan(t *testing.T) {
	app, udb := familyFixture(t)
	sa := StandingAgent{Owner: "alice", Name: "Series", AgentID: "a-writer", ReportAgentID: "a-gone", ReportSessionID: "s-old", Mission: "m", IntervalSeconds: 3600}
	app.reportStanding(context.Background(), sa, RunRecord{Raw: "Cycle done.\nThree posts landed."})
	s, _ := loadChatSession(udb, "a-writer", cortexSessionID("a-writer"))
	var got strings.Builder
	for _, m := range s.Messages {
		got.WriteString(m.Content + "\n")
	}
	if !strings.Contains(got.String(), "Three posts landed") || strings.Contains(got.String(), "[full report") {
		t.Errorf("the runner's Cortex: %q", got.String())
	}
	if gone, _ := loadChatSession(udb, "a-gone", "s-old"); len(gone.Messages) > 0 {
		t.Error("the report was still written to the deleted agent's thread")
	}

	labels := map[string]string{}
	for _, o := range standingAgentOptions(udb, "alice", sa) {
		labels[o.Value] = o.Label
	}
	if labels["a-gone"] != "Deleted agent (reports go to the one that runs it)" {
		t.Errorf("the deleted reporter reads %q", labels["a-gone"])
	}
	if labels["a-writer"] != "Writer" {
		t.Errorf("the runner reads %q", labels["a-writer"])
	}
	// A pipeline schedule whose agent was deleted has nobody to report to,
	// and writes nothing rather than a thread under no agent.
	app.reportStanding(context.Background(), StandingAgent{Owner: "alice", Name: "Flow", ReportAgentID: "a-gone", PipelineID: "p1", Mission: "m", IntervalSeconds: 3600},
		RunRecord{Raw: "Flow ran."})
	var stray ChatSession
	if udb.Get(sessionTable(""), cortexSessionID(""), &stray) && len(stray.Messages) > 0 {
		t.Errorf("a report with nobody to go to was written: %+v", stray.Messages)
	}
	if l := scheduleAgentChoicesWith(udb, "alice", "a-lost")[len(scheduleAgentChoicesWith(udb, "alice", "a-lost"))-1]; l.Value != "a-lost" || l.Label != "Deleted agent" {
		t.Errorf("an agent that is gone reads %+v", l)
	}
}

// A run that ran out of rounds says so in the issues of the agent it reports
// to, and of the agent that ran it when that reporter was deleted.
func TestARoundCapNoticeSkipsADeletedReporter(t *testing.T) {
	root := depStores(t, "alice")
	turns := []FakeTurn{}
	for i := 0; i < 6; i++ {
		turns = append(turns, noteCall(fmt.Sprintf("step %d", i)))
	}
	turns = append(turns, FakeTurn{Content: "Got partway.", Repeat: true})
	app := &OrchestrateApp{AppCore: AppCore{DB: root, LLM: &FakeLLM{Turns: turns}}}
	orchRef = app
	registerStandingRunner(app)
	t.Cleanup(func() { RegisterStandingRunner(nil); RegisterStandingReporter(nil) })
	udb := UserDB(root, "alice")
	saveAgent(udb, AgentRecord{ID: "a-rel", Owner: "alice", Name: "Releases", OrchestratorPrompt: "Watch.", MaxWorkerRounds: 6, ExplorerHardCap: 6})
	SaveStandingAgent(RootDB, StandingAgent{Owner: "alice", Name: "Release watch", AgentID: "a-rel", ReportAgentID: "a-gone", ReportSessionID: "s-old",
		Mission: "Check whether the release is out.", IntervalSeconds: 3600})
	if _, err := RunStandingAgentNow(context.Background(), RootDB, "alice", "Release watch"); err != nil {
		t.Fatal(err)
	}
	var diags []SessionDiag
	udb.Get(sessionDiagTable, "a-rel:"+cortexSessionID("a-rel"), &diags)
	said := false
	for _, d := range diags {
		said = said || d.Kind == "round-cap"
	}
	if !said {
		t.Errorf("no round-cap notice in the runner's Cortex: %+v", diags)
	}
}

// A scheduled agent's run is shown what its earlier runs changed outside
// gohort; a recurring task's fire is too, and both runs mark what they
// change as their trace is built. The marks and the recurring fire's prompt
// are read from source: those paths need a live run with a tool that writes.
func TestAScheduledRunIsShownWhatItAlreadyDid(t *testing.T) {
	root := depStores(t, "alice")
	llm := &FakeLLM{Turns: []FakeTurn{{Content: "Nothing new.", Repeat: true}}}
	app := &OrchestrateApp{AppCore: AppCore{DB: root, LLM: llm}}
	orchRef = app
	registerStandingRunner(app)
	t.Cleanup(func() { RegisterStandingRunner(nil); RegisterStandingReporter(nil) })
	saveAgent(UserDB(root, "alice"), AgentRecord{ID: "a-eng", Owner: "alice", Name: "Engager", OrchestratorPrompt: "Engage."})
	SaveStandingAgent(RootDB, StandingAgent{Owner: "alice", Name: "Engagement", AgentID: "a-eng", Mission: "Reply to new comments.", IntervalSeconds: 3600})
	RecordRun(RootDB, RunRecord{Owner: "alice", Agent: "Engagement", Trigger: "schedule", Status: RunOK, Started: time.Now().Add(-time.Hour),
		Steps: []RunStep{{Name: "forum", Args: `{"action":"reply","parent_id":"c7"}`, Acted: true}}}.AboutStanding("Engagement"))
	if _, err := RunStandingAgentNow(context.Background(), RootDB, "alice", "Engagement"); err != nil {
		t.Fatal(err)
	}
	if llm.Calls() == 0 || !strings.Contains(llm.Prompt(0), "forum reply (parent_id=c7)") {
		t.Errorf("the run was not shown what it already did:\n%s", llm.Prompt(0))
	}
	for file, want := range map[string][]string{
		"agent_dispatch.go":    {"sd.toolTrace = persistedToolCallsFromTranscript(sd.syncTranscript)\n\tmarkActed(sd.subSess, sd.tools, sd.toolTrace)"},
		"scheduled_updates.go": {"markActed(fr.subSess, fr.tools, fr.toolTrace)\n\tfr.steps = runStepsFromToolCalls(fr.toolTrace)", "doneListNote(p.Username, RunFilter{Task: recurringName(p)}.AboutAgent(fr.agent.ID, \"\"), time.Now())"},
	} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range want {
			if !strings.Contains(string(src), w) {
				t.Errorf("%s no longer has %q", file, w)
			}
		}
	}
}
