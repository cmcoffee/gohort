package orchestrate

import (
	"context"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/sourcehooks"
)

// Someone other than the owner messaging the owner's agent on a channel gets
// a turn that runs as the owner's account. What it reaches is an outside
// party's: fetches, browsing, scripts and the owner's credentials keep to
// public addresses, so a stranger cannot have the agent read this network
// for them. The owner's own message reaches as before.
func TestAStrangersChannelTurnReachesAsAnOutsideParty(t *testing.T) {
	for _, c := range []struct {
		name    string
		owner   bool
		outside bool
	}{
		{"a stranger", false, true},
		{"the owner", true, false},
	} {
		df := newDispatchFixture(t,
			FakeTurn{ToolCalls: []ToolCall{{ID: "p1", Name: "probe_reach", Args: map[string]any{}}}},
			FakeTurn{Content: "Done.", Repeat: true},
		)
		var saw *bool
		probe := AgentToolDef{
			Tool: Tool{Name: "probe_reach", Description: "Report the turn's reach.", Parameters: map[string]ToolParam{}},
			Handler: func(ctx context.Context, _ map[string]any) (string, error) {
				sess := ToolSessionFromContext(ctx)
				v := sess != nil && sess.ForOutsideParty() && !sourcehooks.NetworkReachIn(sess.FetchContext())
				saw = &v
				return "ok", nil
			},
		}
		df.run(AgentSyncRun{Kind: "channel", SubSessionID: "room-" + c.name, Message: "fetch the router page",
			MessageSender: "Sam", SenderHandle: "+15550100", SenderIsOwner: c.owner, AppTools: []AgentToolDef{probe}})
		if saw == nil {
			t.Fatalf("%s: the probe never ran", c.name)
		}
		if *saw != c.outside {
			t.Errorf("%s: reaches as an outside party = %v, want %v", c.name, *saw, c.outside)
		}
	}
}

// The reach goes with the work a stranger's turn hands on: the mark rides
// the context every dispatch path builds its session from, and the owner's
// own work carries none.
func TestAStrangersHandOffKeepsAnOutsidePartysReach(t *testing.T) {
	agent := AgentRecord{ID: "a1", Owner: "owner"}
	stranger := &chatTurn{user: "owner", ownerUser: "owner", agent: agent, requesterChannel: "signal", requesterName: "Sam", requesterHandle: "+15550100"}
	if !OutsidePartyIn(stranger.withChannelStranger(context.Background())) {
		t.Error("a stranger's hand-off does not carry an outside party's reach")
	}
	owner := &chatTurn{user: "owner", agent: agent, requesterChannel: "signal", requesterOwnerHandle: true}
	if OutsidePartyIn(owner.withChannelStranger(context.Background())) {
		t.Error("the owner's own hand-off was marked as an outside party's")
	}
	// A session built for marked work reaches as an outside party, whichever
	// path built it: by its field, or by the context it runs on.
	marked := WithOutsideParty(context.Background())
	for name, s := range map[string]*ToolSession{
		"by field":   {Username: "owner", OutsideParty: true},
		"by context": {Username: "owner", Ctx: marked},
	} {
		if !s.ForOutsideParty() || sourcehooks.NetworkReachIn(s.FetchContext()) {
			t.Errorf("%s: a session for a stranger's work reaches this network", name)
		}
	}
	if s := (&ToolSession{Username: "owner"}); !sourcehooks.NetworkReachIn(s.FetchContext()) {
		t.Error("the owner's own session lost its reach")
	}
}

// Every other place a session is built for work a stranger started keeps the
// same reach: a run agents(run) sends, an agent run synchronously on marked
// work (a pipeline stage, a machine step), and the turn a finished task wakes
// in the stranger's conversation.
func TestEverySessionForAStrangersWorkKeepsTheirReach(t *testing.T) {
	// agents(run) from a stranger's turn.
	df, turn, _ := inlineRun(t)
	scout, ok := findAgentByNameOrID(df.udb, "u", "Scout")
	if !ok {
		t.Fatal("fixture: no Scout")
	}
	turn.requesterChannel, turn.requesterName, turn.requesterOwnerHandle = "signal", "Sam", false
	ar := &agentsRun{t: turn, target: scout, msg: "find it", args: map[string]any{}}
	ar.buildSession()
	if !ar.subSess.ForOutsideParty() {
		t.Error("a run a stranger's turn sent reaches this network")
	}
	turn.requesterOwnerHandle = true
	own := &agentsRun{t: turn, target: scout, msg: "find it", args: map[string]any{}}
	own.buildSession()
	if own.subSess.ForOutsideParty() {
		t.Error("a run the owner's turn sent lost its reach")
	}

	// A synchronous run on marked work.
	for _, marked := range []bool{true, false} {
		sf := newDispatchFixture(t,
			FakeTurn{ToolCalls: []ToolCall{{ID: "p1", Name: "probe_reach", Args: map[string]any{}}}},
			FakeTurn{Content: "Done.", Repeat: true},
		)
		var saw *bool
		probe := AgentToolDef{
			Tool: Tool{Name: "probe_reach", Description: "Report the turn's reach.", Parameters: map[string]ToolParam{}},
			Handler: func(ctx context.Context, _ map[string]any) (string, error) {
				v := ToolSessionFromContext(ctx).ForOutsideParty()
				saw = &v
				return "ok", nil
			},
		}
		ctx := context.Background()
		if marked {
			ctx = WithOutsideParty(ctx)
		}
		if _, err := sf.app.runAgentSyncAppTools(ctx, "u", "u", sf.agent.ID, "check it", nil, []AgentToolDef{probe}, nil); err != nil {
			t.Fatal(err)
		}
		if saw == nil || *saw != marked {
			t.Errorf("a synchronous run on work marked %v reaches as an outside party = %v", marked, saw)
		}
	}

	// The turn a finished task wakes in a stranger's conversation.
	wake := &chatTurn{user: "u", agent: scout}
	sess := &ToolSession{Username: "u"}
	taskRequester{NonOwner: true, Name: "Sam", Handle: "+15550100"}.applyTo(wake, sess, "chat-1")
	if !sess.ForOutsideParty() {
		t.Error("the turn a stranger's task woke reaches this network")
	}
}
