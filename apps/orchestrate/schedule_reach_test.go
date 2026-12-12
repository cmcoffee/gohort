package orchestrate

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// scheduleReachFixture is one owner with three agents: mine, my sub-agent, and
// another top-level agent, each with a scheduled run, and a link group that
// joins mine with the other agent's.
func scheduleReachFixture(t *testing.T) (u string, mine, sub, other AgentRecord, g linkGroup) {
	t.Helper()
	linkTestSetup(t)
	prevBase := orchestrateBaseDB
	orchestrateBaseDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { orchestrateBaseDB = prevBase })
	u = "reach"
	db := agentStore(u)
	var err error
	if mine, err = saveAgent(db, AgentRecord{Name: "Mine", Owner: u, OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	if sub, err = saveAgent(db, AgentRecord{Name: "Helper", Owner: u, OwnedBy: mine.ID, OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	if other, err = saveAgent(db, AgentRecord{Name: "Private", Owner: u, OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	SaveStandingAgent(RootDB, StandingAgent{Owner: u, Name: "my-run", AgentID: mine.ID, Mission: "my mission", IntervalSeconds: 3600})
	SaveStandingAgent(RootDB, StandingAgent{Owner: u, Name: "sub-run", AgentID: sub.ID, Mission: "sub mission", IntervalSeconds: 3600})
	SaveStandingAgent(RootDB, StandingAgent{Owner: u, Name: "their-run", AgentID: other.ID, Mission: "their secret mission", IntervalSeconds: 3600})
	if err := linkSchedules(u, "standing:my-run", "standing:their-run"); err != nil {
		t.Fatalf("link: %v", err)
	}
	return u, mine, sub, other, listLinkGroups(u)[0]
}

// An agent without the Fleet tools sees and changes the scheduled work that
// runs as it and its sub-agents, never another agent's: "all", another
// agent's name, the link group listing, a group's pause, a recurring task
// reached by name or by agent, and relink all stop at its own.
func TestAnAgentReachesOnlyItsOwnSchedules(t *testing.T) {
	u, mine, _, other, g := scheduleReachFixture(t)
	for _, args := range []map[string]any{{"agent": "all"}, {}, {"agent": other.Name}} {
		out := scheduledRunsListing(u, mine.ID, args)
		if strings.Contains(out, "their-run") || strings.Contains(out, "secret") {
			t.Errorf("%v listed another agent's run:\n%s", args, out)
		}
	}
	if out := scheduledRunsListing(u, mine.ID, map[string]any{"agent": "all"}); !strings.Contains(out, "my-run") || !strings.Contains(out, "sub-run") {
		t.Errorf("all should list its own and its sub-agent's runs:\n%s", out)
	}

	listing := linkGroupsListing(u, scheduleReach(u, mine.ID, false))
	if !strings.Contains(listing, "my-run") || strings.Contains(listing, "their-run") || !strings.Contains(listing, "and 1 run by another agent") {
		t.Errorf("the group is listed by its own member alone:\n%s", listing)
	}
	if listing := linkGroupsListing(u, scheduleReach(u, other.ID, false)); strings.Contains(listing, "my-run") {
		t.Errorf("the other agent sees my member:\n%s", listing)
	}
	if _, err := scheduleControl(context.Background(), u, mine.ID, nil, &recordingRecurring{}, "pause", g.ID, nil); err == nil {
		t.Error("an agent paused a group that runs another agent's schedule")
	}
	if cur, _ := getLinkGroup(u, g.ID); cur.Paused {
		t.Fatal("the group was paused")
	}

	if _, err := ScheduleOrchestrateUpdate(RecurringSpec{SessionID: "s-other", AgentID: other.ID, Username: u,
		Prompt: "gather", Name: "gather", Pattern: RecurringFixed, IntervalSeconds: 7200}); err != nil {
		t.Fatal(err)
	}
	if _, err := scheduleControl(context.Background(), u, mine.ID, nil, &recordingRecurring{}, "delete", "gather", nil); err == nil {
		t.Error("an agent reached another agent's recurring task by its name")
	}
	if _, err := scheduleControl(context.Background(), u, mine.ID, nil, &recordingRecurring{}, "pause", "gather", map[string]any{"agent": other.Name}); err == nil {
		t.Error("an agent reached another agent's recurring task through agent=")
	}
	if onlyTask(t, u).Payload.Paused {
		t.Fatal("the other agent's task was paused")
	}

	// relink hands a parked schedule only to the agent itself or its own.
	tool := scheduleToolDef(nil, u, mine.ID, nil, &recordingRecurring{})
	if _, err := tool.Handler(context.Background(), map[string]any{"action": "relink", "name": "their-run", "run_by": other.Name}); err == nil || !strings.Contains(err.Error(), "relink hands") {
		t.Errorf("relink to another agent was not refused: %v", err)
	}

	// Builder manages every agent's, as a Fleet agent does.
	if _, err := scheduleControl(context.Background(), u, "seed-builder", nil, &recordingRecurring{}, "pause", g.ID, nil); err != nil {
		t.Errorf("Builder should reach the group: %v", err)
	}
}

// The recurring tool's agent= stops at the agent's own family too, unless the
// agent is a Fleet agent or Builder.
func TestTheRecurringScopeStopsAtTheAgentsOwn(t *testing.T) {
	u, mine, sub, other, _ := scheduleReachFixture(t)
	turn := &chatTurn{udb: agentStore(u), user: u, agent: mine, session: &ChatSession{ID: "s1", AgentID: mine.ID}}
	if _, _, err := turn.recurringScope(map[string]any{"agent": "all"}); err == nil {
		t.Error("agent=all reached every agent's tasks")
	}
	if _, _, err := turn.recurringScope(map[string]any{"agent": other.Name}); err == nil {
		t.Error("another agent's tasks were reached")
	}
	if id, _, err := turn.recurringScope(map[string]any{"agent": sub.Name}); err != nil || id != sub.ID {
		t.Errorf("its own sub-agent: %q %v", id, err)
	}
	turn.agent.Fleet = true
	if _, _, err := turn.recurringScope(map[string]any{"agent": other.Name}); err != nil {
		t.Errorf("a Fleet agent reaches every agent's: %v", err)
	}
}
