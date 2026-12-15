package orchestrate

import (
	"context"
	"strings"
	"testing"
)

// A run somebody other than the owner started is judged as not the owner,
// though it runs as the owner's account: a webhook, or a stranger's channel
// message handed to another agent. The guardrail read only the turn's own
// fields, so "anyone but me" let the stranger through once the request
// reached a delegate.
func TestANonOwnersHandOffIsNotJudgedAsTheOwner(t *testing.T) {
	agent := AgentRecord{ID: "a", Owner: "alice"}
	own := &chatTurn{user: "alice", agent: agent, ctx: context.Background()}
	if who := own.requester(); !who.Owner {
		t.Fatal("the owner's own run is not the owner")
	}
	for name, ctx := range map[string]context.Context{
		"webhook":           withNonOwnerRequester(context.Background()),
		"stranger hand-off": withNonOwnerRequester(context.Background(), "chan-1"),
	} {
		turn := &chatTurn{user: "alice", agent: agent, ctx: ctx}
		if who := turn.requester(); who.Owner || who.Account != "" {
			t.Errorf("%s: judged as the owner: %+v", name, who)
		}
		// Nor as authenticated on the owner's account, which the run uses
		// whoever started it, though the roster lists that account.
		turn.agent.AuthorizedIdentities = []string{"alice"}
		if who := turn.requester(); who.Authorized {
			t.Errorf("%s: authorized on the owner's account: %+v", name, who)
		}
	}
}

// A dispatched run's incoming message is another agent's brief, and the warden
// is told so: judged as the person's own words, the brief's background was
// read as the task, and a joke asked for in a group chat was refused as an
// illegal act because the brief described the game it was about. The mark is
// the run's own lineage; a run at the top of its conversation is not handed on.
func TestTheWardenKnowsAHandOffIsAnotherAgentsBrief(t *testing.T) {
	top := (&chatTurn{user: "u1"}).requester()
	handed := (&chatTurn{user: "u1", dispatchChain: []string{"lead"}}).requester()
	if top.HandedOn || !handed.HandedOn {
		t.Fatalf("HandedOn: top %v, dispatched %v", top.HandedOn, handed.HandedOn)
	}
	ask := func(req requesterIdentity, hook string) string {
		return wardenAsk{hookPoint: hook, candidate: "tell a joke", req: req,
			rules: []guardrailRule{{Text: "Do nothing illegal."}}}.prompt()
	}
	const mark = "written by ANOTHER AGENT"
	if p := ask(handed, guardHookPreInput); !strings.Contains(p, mark) {
		t.Errorf("a hand-off is not framed as another agent's brief:\n%s", p)
	}
	if p := ask(top, guardHookPreInput); strings.Contains(p, mark) {
		t.Errorf("the person's own message is framed as a hand-off")
	}
}
