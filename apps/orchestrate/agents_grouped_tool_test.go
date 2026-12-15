package orchestrate

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appagents"
	"github.com/cmcoffee/snugforge/kvlite"
)

// agents(list/get) read what the turn may dispatch to, not the owner's whole
// store. On a shared agent that store is the owner's, so whoever chatted it
// could list every agent and read any one in full past every dispatch limit.
// Only Builder, on the owner's own run, reads the whole fleet and the records;
// anyone else reads who a target is and what it can call.
func TestAgentsListAndGetFollowTheDispatchFleet(t *testing.T) {
	turn := reachTurn(t, AgentRecord{ID: "a1", Name: "Lead", DispatchMode: dispatchOnly, AllowedDispatchTargets: []string{"a2"}},
		AgentRecord{ID: "a2", Name: "Researcher", OrchestratorPrompt: "researcher prompt"},
		AgentRecord{ID: "a3", Name: "Payroll", OrchestratorPrompt: "the payroll secrets"})
	list, err := turn.agentsListAction()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(list, "Researcher") || strings.Contains(list, "Payroll") {
		t.Errorf("list must hold only what Lead may dispatch to: %s", list)
	}
	if _, err := turn.agentsGetAction(map[string]any{"agent": "Payroll", "full": true}); err == nil {
		t.Error("an agent outside the dispatch fleet must read as not found")
	}
	got, err := turn.agentsGetAction(map[string]any{"agent": "Researcher", "full": true})
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	_ = json.Unmarshal([]byte(got), &rec)
	if strings.Contains(got, "researcher prompt") || rec["name"] != "Researcher" {
		t.Errorf("an agent that is not authoring reads who a target is, not its prompt: %s", got)
	}
}

// The `agents` tool is offered when there is something to reach, and not
// otherwise. A catalog entry reading "delegate work and get the result back",
// on a turn where every dispatch is refused, is an invitation the gate then
// declines — round after round, until the turn dies on the escalation counter.

// reachTurn builds a turn against a store holding the given peers.
func reachTurn(t *testing.T, self AgentRecord, peers ...AgentRecord) *chatTurn {
	t.Helper()
	udb := &DBase{Store: kvlite.MemStore()}
	self.Owner = "someuser"
	if self.ID == "" {
		self.ID = "a1"
	}
	_, _ = saveAgent(udb, self)
	for _, p := range peers {
		p.Owner = "someuser"
		_, _ = saveAgent(udb, p)
	}
	return &chatTurn{app: &OrchestrateApp{}, agent: self, udb: udb, user: "someuser"}
}

func TestRunIsAdvertisedOnlyWhenSomethingIsReachable(t *testing.T) {
	withPeer := reachTurn(t, AgentRecord{ID: "a1", Name: "Lead"}, AgentRecord{ID: "a2", Name: "Researcher"})
	if !withPeer.canDispatchAnything() {
		t.Fatal("a fleet with another agent in it is reachable")
	}
	def := withPeer.agentsGroupedToolDef(true)
	if _, ok := def.Tool.Parameters["agent"]; !ok {
		t.Error("run must be advertised when a peer exists")
	}
	if !strings.Contains(def.Tool.Parameters["action"].Description, "run") {
		t.Errorf("the action enum must offer run: %s", def.Tool.Parameters["action"].Description)
	}

	// Allow none. The gate refuses every dispatch, so the schema must stop
	// describing one — this is the agent that keeps trying and keeps being told
	// no.
	none := reachTurn(t, AgentRecord{ID: "a1", Name: "Lead", DispatchMode: dispatchNone},
		AgentRecord{ID: "a2", Name: "Researcher"})
	if none.canDispatchAnything() {
		t.Fatal("Allow none reaches nothing")
	}
	def = none.agentsGroupedToolDef(true)
	if _, ok := def.Tool.Parameters["agent"]; ok {
		t.Error("run advertised to an agent whose every dispatch the gate refuses")
	}
	if strings.Contains(def.Tool.Parameters["action"].Description, "run") {
		t.Errorf("the action enum still names run: %s", def.Tool.Parameters["action"].Description)
	}
	// Private mode's lever comes off with it: the cap is only there because a
	// `run` can reach a sub-agent's web_search, and there is no run here.
	if toolCarriesNetworkCap(def.Tool) {
		t.Error("a read-only variant should not claim network reach")
	}

}

// A fleet of one — the state every new install starts in. Nothing is wrong with
// the policy; there is simply nobody else, and the tool has nothing to offer.
//
// Asserted on the SET rather than on canDispatchAnything, because the seed
// registry this package shares is written by other tests in it, and an app
// agent one of them registers is a real peer as far as the fleet is concerned.
func TestAFleetOfOneReachesNobody(t *testing.T) {
	turn := reachTurn(t, AgentRecord{ID: "a1", Name: "Lead"})
	for _, a := range turn.dispatchableFleet() {
		if a.ID == "a1" {
			t.Error("an agent must not count itself as a dispatch target")
		}
	}
	if len(turn.dispatchablePipelines()) != 0 || len(turn.dispatchableMachines()) != 0 {
		t.Error("no pipelines or machines were saved; none should be reachable")
	}
}

// Reach is not the only reason to carry the tool: list and get READ the fleet,
// which is what an authoring agent works on.
func TestAuthoringAgentKeepsTheReadOnlyTool(t *testing.T) {
	author := reachTurn(t, AgentRecord{ID: "seed-builder", Name: "Builder", DispatchMode: dispatchNone})
	if !author.agentsToolWanted() {
		t.Fatal("an authoring agent needs list/get even with nothing to dispatch to")
	}
	if author.canDispatchAnything() {
		t.Error("...but it still cannot dispatch")
	}

	plain := reachTurn(t, AgentRecord{ID: "a1", Name: "Helper", DispatchMode: dispatchNone})
	if plain.agentsToolWanted() {
		t.Error("an agent that can neither dispatch nor author has no use for the tool")
	}
}

// A turn assembled for its SCHEMA alone — the catalog picker, a test — has no
// fleet to read and is not asking what it can reach. It gets the full surface.
func TestSchemaOnlyAssemblyDescribesTheWholeTool(t *testing.T) {
	def := (&chatTurn{}).agentsGroupedToolDef(true)
	if _, ok := def.Tool.Parameters["agent"]; !ok {
		t.Fatal("the schema-only variant must still describe run")
	}
	if !(&chatTurn{}).agentsToolWanted() {
		t.Error("the schema-only variant must still be wanted")
	}
}

// The gate reads reach off the SAME helpers the advertisement surfaces use, so
// an agent whose allowlist names no agent at all — only a pipeline — keeps run.
func TestAPipelineIsReachEnough(t *testing.T) {
	turn := reachTurn(t, AgentRecord{ID: "a1", Name: "Lead",
		DispatchMode: dispatchOnly, AllowedDispatchTargets: []string{"Weekly digest"}})
	SavePipelineDef(turn.udb, PipelineDef{ID: "p1", Name: "Weekly digest", Owner: "someuser"})
	if len(turn.dispatchableFleet()) != 0 {
		t.Fatalf("the allowlist names no agent; fleet = %+v", turn.dispatchableFleet())
	}
	if len(turn.dispatchablePipelines()) == 0 {
		t.Fatal("the allowlist names the pipeline by the name the author knows it by")
	}
	if !turn.canDispatchAnything() {
		t.Error("a runnable pipeline is a dispatch target; run must stay advertised")
	}
	if _, ok := turn.agentsGroupedToolDef(true).Tool.Parameters["pipeline"]; !ok {
		t.Error("run must still describe the pipeline target")
	}
}

// A handed-off run (what every delegation from a channel turn becomes) files
// the request in the target's cortex, as an inline run does. Live, Pebble
// delegated three songs from its group chat and the agent that made them had
// no record of being asked for any.
func TestAHandedOffRunIsRecordedInTheTargetsCortex(t *testing.T) {
	SetWorkspacesDir(t.TempDir())
	t.Cleanup(func() { SetWorkspacesDir("") })
	df := newDispatchFixture(t, FakeTurn{Content: "Done.", Repeat: true})
	scout, err := saveAgent(df.udb, AgentRecord{Name: "Scout", Owner: "u", OrchestratorPrompt: "You make songs."})
	if err != nil {
		t.Fatal(err)
	}
	turn := &chatTurn{app: df.app, user: "u", udb: df.udb, agent: df.agent, ctx: t.Context()}
	d := &ToolSession{Username: "u", ChatSessionID: "chan:room-1", DB: df.udb, Ctx: t.Context()}
	if _, err := turn.agentsDispatchPolicy(true).Detached(map[string]any{"action": "run", "agent": "Scout", "message": "make the song", "await": false}, d); err != nil {
		t.Fatal(err)
	}
	if got := cortexLines(t, df.udb, scout.ID); !strings.Contains(got, df.agent.Name+": make the song") {
		t.Errorf("the request should be in Scout's cortex, from the agent that asked: %q", got)
	}
}

// The handed-off path gives its request card the run's outcome: a block the
// run filed in its own thread shows under the card (requestOutcome).
func TestAHandedOffRunThatWasRefusedSaysSoInTheCortex(t *testing.T) {
	SetWorkspacesDir(t.TempDir())
	t.Cleanup(func() { SetWorkspacesDir("") })
	df := newDispatchFixture(t, FakeTurn{Content: "I can't help with that.", Repeat: true})
	scout, err := saveAgent(df.udb, AgentRecord{Name: "Scout", Owner: "u", OrchestratorPrompt: "You look things up."})
	if err != nil {
		t.Fatal(err)
	}
	turn := &chatTurn{app: df.app, user: "u", udb: df.udb, agent: df.agent, ctx: t.Context()}
	d := &ToolSession{Username: "u", ChatSessionID: "chan:room-1", DB: df.udb, Ctx: t.Context()}
	// Filed as the run's own block would be: its thread, during the run.
	appendGuardrailBlock(df.udb, scout.ID, GuardrailBlock{At: time.Now().Add(time.Hour), Rule: "Nothing illegal.",
		Reason: "A lookup read as a crime.", Session: turn.dispatchThreadID(scout.ID)})
	if _, err := turn.agentsDispatchPolicy(true).Detached(map[string]any{"action": "run", "agent": "Scout", "message": "look up the number", "await": false}, d); err != nil {
		t.Fatal(err)
	}
	s, _ := loadChatSession(df.udb, scout.ID, cortexSessionID(scout.ID))
	if len(s.Messages) != 1 || !strings.Contains(s.Messages[0].ReportDetail, "A lookup read as a crime.") {
		t.Errorf("the request card does not say it was refused: %+v", s.Messages)
	}
}

// A delegation keeps one thread per conversation and target. A channel run has
// no chat session, and keyed on that alone every channel conversation shared
// "dispatch::<target>", where two requests cancelled each other.
func TestADelegateThreadBelongsToItsConversation(t *testing.T) {
	chat := &chatTurn{session: &ChatSession{ID: "s1"}}
	if got := chat.dispatchThreadID("music"); got != "dispatch:s1:music" {
		t.Errorf("a chat turn's thread = %q", got)
	}
	room := func(id string) *chatTurn { return &chatTurn{dispatchSess: &ToolSession{ChatSessionID: id}} }
	a, b := room("chan:room-a").dispatchThreadID("music"), room("chan:room-b").dispatchThreadID("music")
	if a != "dispatch:chan:room-a:music" || a == b {
		t.Errorf("two channel conversations share a thread: %q and %q", a, b)
	}
}

// A second delegation into a thread waits for the first instead of
// replacing it, and gives up only when its own run ends.
func TestADelegationWaitsForTheOneAheadOfIt(t *testing.T) {
	release, err := holdDispatchThread(context.Background(), "dispatch:wait-test:music")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		r, err := holdDispatchThread(context.Background(), "dispatch:wait-test:music")
		if err == nil {
			r()
		}
		got <- err
	}()
	select {
	case <-got:
		t.Fatal("the second delegation started while the first was still running")
	case <-time.After(50 * time.Millisecond):
	}
	// Another thread is not held up by this one.
	if r, err := holdDispatchThread(context.Background(), "dispatch:wait-test:other"); err != nil {
		t.Fatal(err)
	} else {
		r()
	}
	release()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the second delegation never started after the first finished")
	}
	// A wait whose run is stopped ends with it.
	release, _ = holdDispatchThread(context.Background(), "dispatch:wait-test:music")
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := holdDispatchThread(ctx, "dispatch:wait-test:music"); err == nil {
		t.Error("a stopped run kept waiting for the thread")
	}
}

// A hand-off's thread names the agent that handed it over: the Threads view
// lists who it is with, on the awaited path and the background one alike.
func TestAHandOffThreadNamesTheCallingAgent(t *testing.T) {
	SetWorkspacesDir(t.TempDir())
	t.Cleanup(func() { SetWorkspacesDir("") })
	df := newDispatchFixture(t, FakeTurn{Content: "Done.", Repeat: true})
	scout, err := saveAgent(df.udb, AgentRecord{Name: "Scout", Owner: "u", OrchestratorPrompt: "You make songs."})
	if err != nil {
		t.Fatal(err)
	}
	for _, room := range []string{"chan:room-1", "chan:room-2"} {
		turn := &chatTurn{app: df.app, user: "u", udb: df.udb, agent: df.agent, ctx: t.Context()}
		d := &ToolSession{Username: "u", ChatSessionID: room, DB: df.udb, Ctx: t.Context()}
		turn.dispatchSess = d
		ask := map[string]any{"action": "run", "agent": "Scout", "message": "make the song"}
		if room == "chan:room-1" {
			ask["await"] = false
			_, err = turn.agentsDispatchPolicy(true).Detached(ask, d)
		} else {
			_, err = turn.agentsRunAction(ask)
		}
		if err != nil {
			t.Fatalf("%s: %v", room, err)
		}
	}
	rows := listThreads(df.udb, scout.ID)
	if len(rows) != 2 {
		t.Fatalf("want a thread per conversation, got %+v", rows)
	}
	for _, r := range rows {
		if r.Tag != threadGroupHandOff || r.With != df.agent.Name {
			t.Errorf("thread %s is with %q (%s), want %q", r.ID, r.With, r.Tag, df.agent.Name)
		}
	}
}

// A hand-off's thread is the agent's session for that conversation. Kept past
// the 24 messages it used to be cut at, so an early request is still in it;
// read back with who sent each brief; and the reply stored with the tools
// behind it, so a later request can point at what an earlier one did.
func TestAHandOffThreadIsKeptLikeASession(t *testing.T) {
	SetWorkspacesDir(t.TempDir())
	t.Cleanup(func() { SetWorkspacesDir("") })
	df := newDispatchFixture(t,
		FakeTurn{ToolCalls: []ToolCall{{ID: "c1", Name: "not_a_real_tool", Args: map[string]any{}}}},
		FakeTurn{Content: "Done.", Repeat: true})
	// Compaction off keeps the run view to its plain recent tail, so nothing
	// folds in the background while the test reads the thread.
	scout, err := saveAgent(df.udb, AgentRecord{Name: "Scout", Owner: "u", OrchestratorPrompt: "You make songs.", DisableCompaction: true})
	if err != nil {
		t.Fatal(err)
	}
	newTurn := func() *chatTurn {
		turn := &chatTurn{app: df.app, user: "u", udb: df.udb, agent: df.agent, ctx: t.Context()}
		turn.dispatchSess = &ToolSession{Username: "u", ChatSessionID: "chan:room-1", DB: df.udb, Ctx: t.Context()}
		return turn
	}
	const asks = 14
	for i := 0; i < asks; i++ {
		// Each ask a turn of its own, as a conversation's follow-ups are.
		turn := newTurn()
		before := df.llm.Calls()
		if _, err := turn.agentsRunAction(map[string]any{"action": "run", "agent": "Scout", "message": fmt.Sprintf("song number %d", i)}); err != nil {
			t.Fatalf("ask %d: %v", i, err)
		}
		if i == 1 {
			// The second ask's first model call carries the first ask, from
			// the agent that sent it.
			if got := df.llm.Prompt(before); !strings.Contains(got, df.agent.Name+": song number 0") {
				t.Errorf("the earlier request is not in the thread as the agent reads it:\n%s", got)
			}
		}
	}
	thread, ok := loadChatSession(df.udb, scout.ID, newTurn().dispatchThreadID(scout.ID))
	if !ok {
		t.Fatal("no thread was kept")
	}
	if len(thread.Messages) != 2*asks || !strings.Contains(thread.Messages[0].Content, "song number 0") {
		t.Fatalf("kept %d messages starting %q; want all %d from the first request", len(thread.Messages), thread.Messages[0].Content, 2*asks)
	}
	first := thread.Messages[1]
	if first.Role != "assistant" || len(first.ToolCalls) == 0 || first.ToolCalls[0].Name != "not_a_real_tool" {
		t.Errorf("the first reply was kept without the tool behind it: %+v", first.ToolCalls)
	}
}

// The Available agents block offers what agents(list) lists and the gate lets
// through, one set: another app's agent is not in it (reached only from its
// app), nor one held for approval, and an agent both the person's own and
// shared with them is in it once.
func TestTheAgentsBlockOffersWhatTheListHolds(t *testing.T) {
	turn := reachTurn(t, AgentRecord{ID: "a1", Name: "Lead"},
		AgentRecord{ID: "a2", Name: "Researcher", Description: "looks things up", OrchestratorPrompt: "p"},
		AgentRecord{ID: "a3", Name: "Deal Hunter", Description: "finds deals", OrchestratorPrompt: "p", OwningApp: "hottest-deals", appEdit: "Builder"},
		AgentRecord{ID: "a4", Name: "Drafted", Description: "not yet", OrchestratorPrompt: "p", PendingApproval: true})
	block := turn.renderAvailableAgentsBlock()
	list, err := turn.agentsListAction()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{block, list} {
		if !strings.Contains(s, "Researcher") || strings.Contains(s, "Deal Hunter") || strings.Contains(s, "Drafted") {
			t.Errorf("an app's agent or one held for approval offered:\n%s", s)
		}
	}
	same := reachTurn(t, AgentRecord{ID: "b1", Name: "Desk", OrchestratorPrompt: "p", OwningApp: "hottest-deals", appEdit: "Builder"},
		AgentRecord{ID: "b2", Name: "Deal Hunter", Description: "finds deals", OrchestratorPrompt: "p", OwningApp: "hottest-deals", appEdit: "Builder"})
	if !strings.Contains(same.renderAvailableAgentsBlock(), "Deal Hunter") {
		t.Error("an app's agent is offered to the other agents of its app")
	}

	twice := reachTurn(t, AgentRecord{ID: "c1", Name: "Lead"}, AgentRecord{ID: "c2", Name: "Pebble", Description: "texts", OrchestratorPrompt: "p"})
	fleet := twice.dispatchableFrom(twice.udb, "someuser", append(listAgents(twice.udb, "someuser"), AgentRecord{ID: "c2", Name: "Pebble", Description: "texts", Owner: "someuser"}))
	n := 0
	for _, a := range fleet {
		if a.ID == "c2" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("an agent listed both as one's own and as shared appears %d times", n)
	}
}

const hiddenAppAgentID = "test-hidden-appagent-fleet"

func init() {
	appagents.RegisterAppAgent(appagents.AppAgentSpec{ID: hiddenAppAgentID, Name: "Inner Workings", Prompt: "p", Hidden: true})
}

// Nor is a hidden app agent offered, even to an agent that names it in an
// allow-list (where a pick otherwise wins over Hidden), nor an app's agent
// while its app is switched off, even to the other agents of its app.
func TestTheAgentsBlockLeavesOutWhatNoRunReaches(t *testing.T) {
	picked := reachTurn(t, AgentRecord{ID: "d1", Name: "Lead", DispatchMode: dispatchOnly, AllowedDispatchTargets: []string{hiddenAppAgentID, "d2"}},
		AgentRecord{ID: "d2", Name: "Researcher", Description: "looks things up", OrchestratorPrompt: "p"})
	fleet := picked.dispatchableFrom(picked.udb, "someuser", append(listAgents(picked.udb, "someuser"),
		AgentRecord{ID: hiddenAppAgentID, Name: "Inner Workings", Owner: "someuser"}))
	for _, a := range fleet {
		if a.ID == hiddenAppAgentID {
			t.Error("a hidden app agent is offered to an agent that picked it")
		}
	}

	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	SaveAppSpec(AppSpec{Slug: "hottest-deals", Name: "Hottest Deals", Owner: "someuser", Disabled: true})
	off := reachTurn(t, AgentRecord{ID: "e1", Name: "Desk", OrchestratorPrompt: "p", OwningApp: "hottest-deals", appEdit: "Builder"},
		AgentRecord{ID: "e2", Name: "Deal Hunter", Description: "finds deals", OrchestratorPrompt: "p", OwningApp: "hottest-deals", appEdit: "Builder"})
	if strings.Contains(off.renderAvailableAgentsBlock(), "Deal Hunter") {
		t.Error("an app's agent is offered while its app is switched off")
	}
}
