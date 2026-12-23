package orchestrate

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
)

// appWakeFixture is a background job's wake in a conversation an app filed
// under what it is about, for an agent that is part of that app, with the
// app's turn builder registered.
type appWakeFixture struct {
	*fireFixture
	got    []agenthost.AppTurn
	placed []string
}

const testWakeApp = "Wake Test App"

func newAppWakeFixture(t *testing.T, appContext string, turns ...FakeTurn) *appWakeFixture {
	t.Helper()
	ff := newFireFixture(t, turns...)
	a, err := saveAgent(ff.udb, AgentRecord{Name: "Guide Writer", Owner: "u", OwningApp: testWakeApp, appEdit: "Builder",
		OrchestratorPrompt: "You write guides.", AllowedTools: []string{"web_search"}})
	if err != nil {
		t.Fatal(err)
	}
	ff.agent = a
	ff.p.AgentID = a.ID
	ff.p.Prompt = taskWakeMarker + " The work you started earlier is done: a picture."
	if _, err := saveChatSession(ff.udb, ChatSession{ID: ff.p.SessionID, AgentID: a.ID, AppContext: appContext}); err != nil {
		t.Fatal(err)
	}
	aw := &appWakeFixture{fireFixture: ff}
	agenthost.RegisterAppTurn(testWakeApp, func(ctx context.Context, turn agenthost.AppTurn) []AgentToolDef {
		aw.got = append(aw.got, turn)
		turn.Agent.OrchestratorPrompt += "\n\nGUIDE BRIEF: the open guide is " + turn.AppContext + "."
		return []AgentToolDef{{
			Tool: Tool{Name: "place_picture", Description: "Place a picture in the open guide."},
			Handler: func(ctx context.Context, args map[string]any) (string, error) {
				aw.placed = append(aw.placed, turn.AppContext)
				return "Placed.", nil
			},
		}}
	})
	t.Cleanup(func() { agenthost.RegisterAppTurn(testWakeApp, nil) })
	return aw
}

// sentAnywhere reports whether any request the model was handed carries
// text, in its system prompt or its messages.
func (aw *appWakeFixture) sentAnywhere(text string) bool {
	for i := 0; i < aw.llm.Calls(); i++ {
		if strings.Contains(aw.llm.Config(i).SystemPrompt, text) || strings.Contains(aw.llm.Prompt(i), text) {
			return true
		}
	}
	return false
}

// The wake that brings a background job's result back runs with what the
// agent's app gives it on a send: the Guide Author woke with a finished
// picture and no tool to place it with, because the wake had only the agent's
// stored tools, and told the person its guide tools were not loaded.
func TestAWakeGetsItsAppsToolsForWhatTheConversationIsAbout(t *testing.T) {
	aw := newAppWakeFixture(t, "guide-42",
		FakeTurn{ToolCalls: []ToolCall{{ID: "c1", Name: "place_picture", Args: map[string]any{}}}},
		FakeTurn{Content: "Placed the picture in the guide.", Repeat: true})
	aw.fire(false)

	if len(aw.got) != 1 {
		t.Fatalf("the app was asked for %d turns, want 1", len(aw.got))
	}
	if g := aw.got[0]; g.User != "u" || g.AppContext != "guide-42" || g.Agent == nil || g.Agent.ID != aw.agent.ID || g.Publisher == nil {
		t.Errorf("the app was not told whose turn it is and what it is about: %+v", g)
	}
	if len(aw.placed) != 1 || aw.placed[0] != "guide-42" {
		t.Errorf("the app's tool did not run on the wake: %v", aw.placed)
	}
	if !aw.sentAnywhere("GUIDE BRIEF: the open guide is guide-42.") {
		t.Error("the app's change to the agent did not reach the wake's prompt")
	}
}

// A conversation no app filed under anything is the agent's own: the app is
// not asked, and the wake runs as it always has.
func TestAWakeWithNothingFiledDoesNotAskTheApp(t *testing.T) {
	aw := newAppWakeFixture(t, "", FakeTurn{Content: "Done.", Repeat: true})
	aw.fire(false)
	if len(aw.got) != 0 {
		t.Errorf("the app was asked for a turn in a conversation it filed nothing under: %+v", aw.got)
	}
}

// A turn the app makes private is off the network from there, as its send is:
// the gate set before the app was asked was the agent's own.
func TestAnAppTurnMadePrivateTakesTheWakeOffTheNetwork(t *testing.T) {
	fr := &fireRun{
		ctx:   context.Background(),
		p:     orchUpdatePayload{Username: "u", SessionID: "s"},
		agent: AgentRecord{ID: "a", OwningApp: testWakeApp},
		sess:  ChatSession{AppContext: "guide-7"},
	}
	agenthost.RegisterAppTurn(testWakeApp, func(ctx context.Context, turn agenthost.AppTurn) []AgentToolDef {
		turn.Agent.ForcePrivate = true
		return nil
	})
	t.Cleanup(func() { agenthost.RegisterAppTurn(testWakeApp, nil) })
	fr.connectNetwork()
	if !NetworkAllowedFromContext(fr.ctx) {
		t.Fatal("precondition: the agent's own gate should be open")
	}
	fr.appTurn()
	defer fr.endAppTurn()
	if !fr.agent.ForcePrivate || NetworkAllowedFromContext(fr.ctx) {
		t.Error("the wake stayed on the network after its app made the turn private")
	}
}
