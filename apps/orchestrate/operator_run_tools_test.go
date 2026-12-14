package orchestrate

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// sightFixture is one owner's fleet: an agent with a sub-agent, another agent
// doing something private, and a conductor. Each has a run in the ledger, and
// the private one has a standing job of its own.
type sightFixture struct {
	app                                *OrchestrateApp
	udb                                Database
	poster, helper, private, conductor AgentRecord
	runs                               map[string]string // agent name -> its run's id
}

func newSightFixture(t *testing.T) sightFixture {
	t.Helper()
	app, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	f := sightFixture{app: app, udb: udb, runs: map[string]string{}}
	save := func(rec AgentRecord) AgentRecord {
		rec.Owner, rec.OrchestratorPrompt = "alice", "p"
		saved, err := saveAgent(udb, rec)
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	f.poster = save(AgentRecord{Name: "Poster"})
	f.helper = save(AgentRecord{Name: "Helper", OwnedBy: f.poster.ID})
	f.private = save(AgentRecord{Name: "Ledger Keeper"})
	f.conductor = save(AgentRecord{Name: "Conductor", Fleet: true})
	for _, a := range []AgentRecord{f.poster, f.helper, f.private, f.conductor} {
		rec := RecordRun(RootDB, RunRecord{Owner: "alice", Agent: a.Name, Trigger: "schedule", Status: RunOK,
			Summary: a.Name + " summary", Raw: a.Name + " raw output", Started: time.Now().Add(-time.Hour)}.AboutAgent(a.ID))
		f.runs[a.Name] = rec.ID
	}
	SaveStandingAgent(RootDB, StandingAgent{Owner: "alice", Name: "nightly-books", AgentID: f.private.ID,
		Mission: "reconcile the private accounts", IntervalSeconds: 3600})
	rec := RecordRun(RootDB, RunRecord{Owner: "alice", Agent: "nightly-books", Trigger: "schedule", Status: RunOK,
		Summary: "books summary", Raw: "books raw output", Started: time.Now()}.AboutStanding("nightly-books"))
	f.runs["nightly-books"] = rec.ID
	return f
}

func (f sightFixture) list(t *testing.T, caller AgentRecord) string {
	t.Helper()
	out, err := listRunsToolDef("alice", caller.ID).Handler(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (f sightFixture) inspect(caller AgentRecord, id string) (string, error) {
	return inspectRunToolDef(nil, "alice", caller.ID).Handler(context.Background(), map[string]any{"id": id})
}

func (f sightFixture) makeOverseer(t *testing.T, a *AgentRecord) {
	t.Helper()
	a.RunOverseer = true
	saved, err := saveAgent(f.udb, *a)
	if err != nil {
		t.Fatal(err)
	}
	*a = saved
}

// An agent reads its own runs and its sub-agents', and nobody else's: not
// in the list, and not by id either.
func TestAnAgentReadsOnlyItsOwnRunsAndItsSubAgents(t *testing.T) {
	f := newSightFixture(t)
	out := f.list(t, f.poster)
	for _, want := range []string{"Poster summary", "Helper summary"} {
		if !strings.Contains(out, want) {
			t.Errorf("its list leaves out %q:\n%s", want, out)
		}
	}
	for _, not := range []string{"Ledger Keeper", "books summary", "Conductor summary"} {
		if strings.Contains(out, not) {
			t.Errorf("its list shows another agent's run (%q):\n%s", not, out)
		}
	}
	if got, err := f.inspect(f.poster, f.runs["Helper"]); err != nil || !strings.Contains(got, "Helper raw output") {
		t.Errorf("it cannot read its sub-agent's run: %v %q", err, got)
	}
	for _, other := range []string{"Ledger Keeper", "nightly-books"} {
		if got, err := f.inspect(f.poster, f.runs[other]); err == nil || strings.Contains(got, "raw output") {
			t.Errorf("it read %s's run by id: %q", other, got)
		}
	}
	// A sub-agent reads its own, not its parent's.
	if out := f.list(t, f.helper); strings.Contains(out, "Poster summary") || !strings.Contains(out, "Helper summary") {
		t.Errorf("a sub-agent's list is not its own:\n%s", out)
	}
	// Asked for a name it cannot see, it is told why it may be missing, so
	// "no runs" is not read as "it never ran".
	out, _ = listRunsToolDef("alice", f.poster.ID).Handler(context.Background(), map[string]any{"name": "nightly-books"})
	if !strings.Contains(out, "overseer") || strings.Contains(out, "books summary") {
		t.Errorf("a name out of sight does not say why:\n%s", out)
	}
}

// The conductor tools do not read the fleet's runs; being made an overseer
// does. Whatever an overseer reads arrives fenced as data.
func TestOnlyAnOverseerReadsEveryAgentsRuns(t *testing.T) {
	f := newSightFixture(t)
	if out := f.list(t, f.conductor); strings.Contains(out, "Ledger Keeper") || strings.Contains(out, "Poster summary") {
		t.Errorf("a conductor that is not an overseer reads other agents' runs:\n%s", out)
	}
	if _, err := f.inspect(f.conductor, f.runs["Ledger Keeper"]); err == nil {
		t.Error("a conductor that is not an overseer read a run by id")
	}
	f.makeOverseer(t, &f.conductor)
	out := f.list(t, f.conductor)
	for _, want := range []string{"Poster summary", "Helper summary", "Ledger Keeper summary", "books summary"} {
		if !strings.Contains(out, want) {
			t.Errorf("the overseer's list leaves out %q:\n%s", want, out)
		}
	}
	if !strings.HasPrefix(out, UntrustedToolResultFence) {
		t.Errorf("the list is not fenced as data:\n%s", out)
	}
	got, err := f.inspect(f.conductor, f.runs["Ledger Keeper"])
	if err != nil || !strings.Contains(got, "Ledger Keeper raw output") {
		t.Fatalf("the overseer cannot read another agent's run: %v %q", err, got)
	}
	if !strings.HasPrefix(got, UntrustedToolResultFence) {
		t.Errorf("a run's output is not fenced as data:\n%s", got)
	}
	// A sub-agent is never an overseer, whatever its record says.
	f.makeOverseer(t, &f.helper)
	if out := f.list(t, f.helper); strings.Contains(out, "Ledger Keeper") {
		t.Errorf("a sub-agent marked overseer reads the fleet:\n%s", out)
	}
}

// A conductor still sees a schedule it may manage, by name, timing and state,
// but what another agent's schedule does and how it went are that agent's.
func TestAConductorSeesAnotherAgentsScheduleButNotWhatItDoes(t *testing.T) {
	f := newSightFixture(t)
	sess := &ToolSession{Username: "alice"}
	listing := func() string {
		out, err := listStandingAgentsToolDef(sess, "alice", f.conductor.ID).Handler(context.Background(), map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	out := listing()
	if !strings.Contains(out, "nightly-books") {
		t.Errorf("the schedule itself is not listed:\n%s", out)
	}
	if strings.Contains(out, "private accounts") || strings.Contains(out, "last=ok") {
		t.Errorf("a conductor that is not an overseer reads what another agent's schedule does:\n%s", out)
	}
	if _, err := scheduleGet("alice", f.conductor.ID, true, "nightly-books"); err == nil {
		t.Error("schedule get handed over another agent's instructions")
	}
	if got, err := scheduleGet("alice", f.private.ID, false, "nightly-books"); err != nil || !strings.Contains(got, "private accounts") {
		t.Errorf("the agent cannot read its own schedule: %v %q", err, got)
	}
	f.makeOverseer(t, &f.conductor)
	if out := listing(); !strings.Contains(out, "private accounts") {
		t.Errorf("the overseer does not read what the schedule does:\n%s", out)
	}
}

// Only the owner makes an agent an overseer, and only on purpose: the
// Security page's PATCH sets it, a whole-record save cannot, a sub-agent
// cannot hold it, and an import arrives without it.
func TestOverseerIsSetOnlyOnPurpose(t *testing.T) {
	f := newSightFixture(t)
	patch := func(a AgentRecord, body map[string]any) error {
		r := httptest.NewRequest("PATCH", "/api/agents/"+a.ID, nil)
		_, err := f.app.patchAgent(&jsonapi.Call{R: r, User: "alice", UDB: f.udb}, body, a.ID)
		return err
	}
	if err := patch(f.helper, map[string]any{"run_overseer": true}); err == nil {
		t.Error("a sub-agent was made an overseer")
	}
	if err := patch(f.conductor, map[string]any{"run_overseer": true}); err != nil {
		t.Fatalf("the owner cannot make an agent an overseer: %v", err)
	}
	if a, _ := loadAgent(f.udb, f.conductor.ID); !a.RunOverseer {
		t.Fatal("overseer did not stick")
	}
	// The editor's whole-record save, carrying the opposite, keeps it.
	cur, _ := loadAgent(f.udb, f.conductor.ID)
	cur.RunOverseer = false
	raw, _ := json.Marshal(cur)
	r := httptest.NewRequest("POST", "/api/agents", nil)
	if _, err := f.app.agentSave(&jsonapi.Call{R: r, User: "alice", UDB: f.udb}, raw); err != nil {
		t.Fatal(err)
	}
	if a, _ := loadAgent(f.udb, f.conductor.ID); !a.RunOverseer {
		t.Error("a whole-record save took overseer away")
	}
	// Nor does one grant it, to a new agent or an existing one.
	poster, _ := loadAgent(f.udb, f.poster.ID)
	poster.RunOverseer = true
	raw, _ = json.Marshal(poster)
	if _, err := f.app.agentSave(&jsonapi.Call{R: r, User: "alice", UDB: f.udb}, raw); err != nil {
		t.Fatal(err)
	}
	if a, _ := loadAgent(f.udb, f.poster.ID); a.RunOverseer {
		t.Error("a whole-record save made an agent an overseer")
	}
	raw, _ = json.Marshal(AgentRecord{Name: "Brand new", OrchestratorPrompt: "p", RunOverseer: true})
	created, err := f.app.agentSave(&jsonapi.Call{R: r, User: "alice", UDB: f.udb}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := created.(AgentRecord); !ok {
		t.Fatalf("a create returned %T", created)
	} else if stored, _ := loadAgent(f.udb, a.ID); stored.RunOverseer {
		t.Error("a new agent was created as an overseer")
	}
	imported := AgentRecord{Name: "From elsewhere", RunOverseer: true}
	makeImportedAgentInert(&imported)
	if imported.RunOverseer {
		t.Error("an import arrives as an overseer")
	}
}
