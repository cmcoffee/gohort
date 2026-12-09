package orchestrate

// Builder dispatch grant: the per-agent opt-in that lifts the Fleet-only
// reservation, and the visibility half without which the grant is inert.

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

func TestCanDispatchBuilder(t *testing.T) {
	cases := []struct {
		name string
		rec  AgentRecord
		want bool
	}{
		{"plain agent", AgentRecord{}, false},
		{"fleet controller (historic rule)", AgentRecord{Fleet: true}, true},
		{"granted", AgentRecord{AllowBuilderDispatch: true}, true},
		{"both", AgentRecord{Fleet: true, AllowBuilderDispatch: true}, true},
		// The grant is independent of the authoring capability: Author has
		// the agent build things itself, this has it ask Builder to.
		{"author flag alone does not grant it", AgentRecord{Author: true}, false},
		// Builder is not one of the user's agents: the explicit grant holds
		// under Allow none, and only the explicit grant.
		{"granted, Allow none", AgentRecord{AllowBuilderDispatch: true, DispatchMode: dispatchNone}, true},
		{"fleet, Allow none", AgentRecord{Fleet: true, DispatchMode: dispatchNone}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			turn := &chatTurn{agent: c.rec, askVia: approveEveryChange}
			if got := turn.canDispatchBuilder(); got != c.want {
				t.Errorf("canDispatchBuilder() = %v, want %v", got, c.want)
			}
			// Nobody watching: never, whatever the agent may do.
			turn.askVia = nil
			if turn.canDispatchBuilder() {
				t.Error("canDispatchBuilder() = true with nobody watching")
			}
		})
	}
	if (*chatTurn)(nil).canDispatchBuilder() {
		t.Error("nil turn must not grant Builder dispatch")
	}
}

// An agent that cannot reach Builder knows it, and why, before anyone asks and
// when it asks: told only "not found", one passed a person's "send it to
// Builder" to an unrelated agent. One that can, and Builder, hear nothing.
func TestAnAgentKnowsWhenItCannotReachBuilder(t *testing.T) {
	udb := &DBase{Store: kvlite.MemStore()}
	turn := func(rec AgentRecord, watched bool) *chatTurn {
		rec.ID, rec.Name, rec.Owner = "a1", "Poster", "someuser"
		tt := &chatTurn{agent: rec, udb: udb, user: "someuser"}
		if watched {
			tt.askVia = approveEveryChange
		}
		return tt
	}
	off := turn(AgentRecord{}, true)
	block := off.renderBuilderUnreachableBlock()
	if !strings.Contains(block, "## Builder") || !strings.Contains(block, `"Can dispatch Builder" is off`) || !strings.Contains(block, "do not pass it to another agent") {
		t.Errorf("an agent without the grant is not told: %q", block)
	}
	for _, key := range []string{"Builder", "seed-builder"} {
		if _, err := off.agentsGetAction(map[string]any{"agent": key}); err == nil || !strings.Contains(err.Error(), `"Can dispatch Builder" is off`) {
			t.Errorf("get on %s: %v", key, err)
		}
	}
	if _, _, err := off.agentsRunGate(map[string]any{"agent": "builder", "message": "fix the tool"}); err == nil || !strings.Contains(err.Error(), `"Can dispatch Builder" is off`) {
		t.Errorf("run on Builder: %v", err)
	}
	// Granted but unwatched: the reason is the run, not the switch.
	unwatched := turn(AgentRecord{AllowBuilderDispatch: true}, false)
	if why := unwatched.builderUnreachable(); !strings.Contains(why, "nobody is watching") {
		t.Errorf("unwatched: %q", why)
	}
	if got := turn(AgentRecord{AllowBuilderDispatch: true}, true).renderBuilderUnreachableBlock(); got != "" {
		t.Errorf("an agent that can reach Builder was told it cannot: %q", got)
	}
	b := turn(AgentRecord{}, true)
	b.agent.ID = "seed-builder"
	if got := b.builderUnreachable(); got != "" {
		t.Errorf("Builder was told it cannot reach itself: %q", got)
	}
}

// The note reaches the prompt both ways an agent runs: its own turn, and a
// dispatch to it (an owned sub-agent, which has no fleet block, gets none).
func TestTheBuilderNoteReachesThePrompt(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	udb := UserDB(root, "u")
	parent, err := saveAgent(udb, AgentRecord{Name: "Parent", Owner: "u", OrchestratorPrompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := saveAgent(udb, AgentRecord{Name: "Sub", Owner: "u", OwnedBy: parent.ID, OrchestratorPrompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	top := &chatTurn{user: "u", udb: udb, agent: parent, ctx: context.Background()}
	if !strings.Contains(top.dispatchContextBlocks(), "## Builder") {
		t.Error("a dispatch to an agent that cannot reach Builder does not say so")
	}
	leaf := &chatTurn{user: "u", udb: udb, agent: sub, ctx: context.Background()}
	if strings.Contains(leaf.dispatchContextBlocks(), "## Builder") {
		t.Error("an owned sub-agent, which dispatches nothing, was told about Builder")
	}
	pr := &planRun{t: &chatTurn{user: "u", udb: udb, agent: parent, ctx: context.Background(), askVia: approveEveryChange},
		msgs: []ChatMessage{{Role: "user", Content: "fix the posting tool"}}}
	pr.assemblePrompt()
	if !strings.Contains(pr.sys, `"Can dispatch Builder" is off`) {
		t.Error("the agent's own turn does not say Builder is out of reach")
	}
}
