package orchestrate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// A scheduled agent can be moved, from its editor, to another agent to run it
// and another to report to. Moving the runner hands the work to the new agent
// itself and un-parks one whose agent was deleted; moving the reporter sends
// its runs to that agent's Cortex. An agent its owner could not pick is
// refused, and so is a runner for a schedule that runs a pipeline.
func TestAScheduledAgentCanMoveToAnotherAgent(t *testing.T) {
	app, udb := familyFixture(t)
	PreInitScheduler()
	if _, err := saveAgent(udb, AgentRecord{ID: "a-scout", Name: "Scout", Owner: "alice", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	call := func(method, url, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		w := httptest.NewRecorder()
		routed(app)(w, asUser(r, "alice"))
		return w
	}
	type view struct {
		RunsAs    string                `json:"runs_as"`
		ReportsTo string                `json:"reports_to"`
		Opts      []scheduleAgentChoice `json:"agent_options"`
	}
	get := func() view {
		t.Helper()
		w := call("GET", "/api/console/agents/get?id=sweep", "")
		var v view
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatalf("get: %v %s", err, w.Body.String())
		}
		return v
	}
	stored := func() StandingAgent {
		sa, _ := GetStandingAgent(RootDB, "alice", "sweep")
		return sa
	}

	// Set up from Scout's conversation, run by Writer, handed to its Nitpicker.
	SaveStandingAgent(RootDB, StandingAgent{Owner: "alice", Name: "sweep", AgentID: "a-writer",
		ReportAgentID: "a-scout", ReportSessionID: "s-scout", Mission: "Check the feeds.", IntervalSeconds: 3600})
	if w := call("POST", "/api/console/agents/update?id=sweep", `{"for":"a-nit","interval_minutes":60}`); w.Code >= 300 {
		t.Fatalf("hand to a sub-agent: %d %s", w.Code, w.Body.String())
	}
	v := get()
	if v.RunsAs != "a-writer" || v.ReportsTo != "a-scout" {
		t.Errorf("the editor shows runs as %q, reports to %q", v.RunsAs, v.ReportsTo)
	}
	has := map[string]bool{}
	for _, o := range v.Opts {
		has[o.Value] = true
	}
	if !has["a-writer"] || !has["a-scout"] {
		t.Errorf("the agents to move it to: %+v", v.Opts)
	}

	// An edit that leaves both alone moves nothing.
	if w := call("POST", "/api/console/agents/update?id=sweep", `{"runs_as":"a-writer","reports_to":"a-scout","interval_minutes":60}`); w.Code >= 300 {
		t.Fatalf("unchanged: %d %s", w.Code, w.Body.String())
	}
	if sa := stored(); sa.AgentID != "a-writer" || sa.ReportAgentID != "a-scout" || sa.ReportSessionID != "s-scout" || subAgentHandoffOf(sa.Mission) != "Nitpicker" {
		t.Errorf("an edit that changed neither: %+v", sa)
	}

	// Reports to Writer now: its Cortex, not the session it was set up in.
	if w := call("POST", "/api/console/agents/update?id=sweep", `{"reports_to":"a-writer","interval_minutes":60}`); w.Code >= 300 {
		t.Fatalf("move the reporter: %d %s", w.Code, w.Body.String())
	}
	if sa := stored(); sa.ReportAgentID != "a-writer" || sa.ReportSessionID != "" || sa.AgentID != "a-writer" {
		t.Errorf("after moving the reporter: runs as %q, reports to %q in %q", sa.AgentID, sa.ReportAgentID, sa.ReportSessionID)
	}

	// Run by Scout: Writer's sub-agent is not Scout's, so Scout does it.
	// Parked because its agent was deleted, it is un-parked by the move.
	sa := stored()
	sa.Broken, sa.BrokenReason = true, "its agent was deleted"
	SaveStandingAgent(RootDB, sa)
	RootDB.Set(parkedSinceTable, parkedKey(schedKindStanding, "alice", "sweep"), time.Now())
	if w := call("POST", "/api/console/agents/update?id=sweep", `{"runs_as":"a-scout","for":"a-nit","mission":"Check the feeds.","interval_minutes":60}`); w.Code >= 300 {
		t.Fatalf("move the runner: %d %s", w.Code, w.Body.String())
	}
	if sa := stored(); sa.AgentID != "a-scout" || sa.Mission != "Check the feeds." || sa.Broken || sa.ReportAgentID != "a-writer" {
		t.Errorf("after moving the runner: runs as %q with %q, broken %v, reports to %q", sa.AgentID, sa.Mission, sa.Broken, sa.ReportAgentID)
	}
	if RootDB.Get(parkedSinceTable, parkedKey(schedKindStanding, "alice", "sweep"), new(time.Time)) {
		t.Error("moved to a live agent, it is still listed as parked")
	}

	// Nobody it could be moved to: refused, and nothing changes.
	before := stored()
	for _, body := range []string{
		`{"runs_as":"a-nobody","interval_minutes":60}`,
		`{"reports_to":"a-nobody","interval_minutes":60}`,
	} {
		if w := call("POST", "/api/console/agents/update?id=sweep", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want refused", body, w.Code)
		}
	}
	if sa := stored(); sa.AgentID != before.AgentID || sa.ReportAgentID != before.ReportAgentID {
		t.Errorf("a refused move changed it: %+v", sa)
	}

	// A record older than the reporter field reports to its runner, and the
	// editor says so. One reporting to an agent nobody would pick (an app's
	// own) still shows that agent rather than a blank.
	SaveStandingAgent(RootDB, StandingAgent{Owner: "alice", Name: "old", AgentID: "a-writer", Mission: "go", IntervalSeconds: 3600})
	if w := call("GET", "/api/console/agents/get?id=old", ""); !strings.Contains(w.Body.String(), `"reports_to":"a-writer"`) {
		t.Errorf("a record with no reporter: %s", w.Body.String())
	}
	// Written straight to the table: saving refuses an app's agent, which
	// only its app may change.
	udb.Set(agentsTable, "a-app", AgentRecord{ID: "a-app", Name: "App helper", Owner: "alice", OrchestratorPrompt: "p", OwningApp: "someapp"})
	SaveStandingAgent(RootDB, StandingAgent{Owner: "alice", Name: "apps", AgentID: "a-writer", ReportAgentID: "a-app", Mission: "go", IntervalSeconds: 3600})
	w := call("GET", "/api/console/agents/get?id=apps", "")
	if !strings.Contains(w.Body.String(), `{"value":"a-app","label":"App helper"}`) {
		t.Errorf("the agent it reports to is not among the choices: %s", w.Body.String())
	}
	if w := call("POST", "/api/console/agents/update?id=apps", `{"reports_to":"a-app","interval_minutes":60}`); w.Code >= 300 {
		t.Errorf("an edit leaving that reporter as it is: %d %s", w.Code, w.Body.String())
	}

	// A pipeline schedule runs no agent; it can still move its reporter.
	SaveStandingAgent(RootDB, StandingAgent{Owner: "alice", Name: "pipe", PipelineID: "p-1", Mission: "go", IntervalSeconds: 3600})
	if w := call("POST", "/api/console/agents/update?id=pipe", `{"runs_as":"a-scout","interval_minutes":60}`); w.Code != http.StatusBadRequest {
		t.Errorf("a pipeline schedule took a runner: %d", w.Code)
	}
	if w := call("POST", "/api/console/agents/update?id=pipe", `{"reports_to":"a-scout","interval_minutes":60}`); w.Code >= 300 {
		t.Errorf("a pipeline schedule's reporter: %d %s", w.Code, w.Body.String())
	}
	if p, _ := GetStandingAgent(RootDB, "alice", "pipe"); p.ReportAgentID != "a-scout" || p.AgentID != "" {
		t.Errorf("the pipeline schedule after moving its reporter: %+v", p)
	}
}

// The editor names a reporter that was deleted as one, and says where its
// runs report meanwhile.
func TestTheEditorNamesADeletedReporter(t *testing.T) {
	app, _ := familyFixture(t)
	SaveStandingAgent(RootDB, StandingAgent{Owner: "alice", Name: "series", AgentID: "a-writer", ReportAgentID: "a-gone", Mission: "m", IntervalSeconds: 3600})
	r := httptest.NewRequest("GET", "/api/console/agents/get?id=series", nil)
	w := httptest.NewRecorder()
	routed(app)(w, asUser(r, "alice"))
	var v struct {
		Opts []scheduleAgentChoice `json:"agent_options"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("get: %v %s", err, w.Body.String())
	}
	for _, o := range v.Opts {
		if o.Value == "a-gone" && o.Label == "Deleted agent (reports go to the one that runs it)" {
			return
		}
	}
	t.Errorf("the deleted reporter is not named as one: %+v", v.Opts)
}
