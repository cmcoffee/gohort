package orchestrate

import (
	"context"
	"slices"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
)

// ownerRunFor is the gate in resolveWorkerTools (runByOwner) on a bare turn.
// It used to be a copy of the rule, which let the rule drift from its test.
func ownerRunFor(agent AgentRecord, user string) bool {
	return (&chatTurn{agent: agent, user: user}).runByOwner()
}

// THE BUG: loadAgent stamps an unshadowed seed with Owner = seedOwner
// ("system") so callers can tell in-code defaults from DB records. The
// authoring gate tested only ""/username, so every user's own Builder failed
// it and silently lost the entire authoring catalog — tool_def, create_agent,
// survey, all of it — while still being described as the authoring agent.
//
// Builder was telling the truth when it said it could not author.
func TestVirginSeedIsOwnerRun(t *testing.T) {
	builder := AgentRecord{ID: "seed-builder", Owner: seedOwner}
	if !ownerRunFor(builder, "dale@example.com") {
		t.Fatal("a virgin Builder seed must count as an owner run — this is the regression that cost the authoring catalog")
	}
	if !agentCanAuthor(builder) {
		t.Fatal("Builder must be able to author")
	}
	// Both conditions together are what actually gates the grant.
	if !(agentCanAuthor(builder) && ownerRunFor(builder, "dale@example.com")) {
		t.Error("Builder still fails the combined authoring gate")
	}
}

func TestOwnerRunAcceptsTheRealOwner(t *testing.T) {
	a := AgentRecord{ID: "x", Author: true, Owner: "dale@example.com"}
	if !ownerRunFor(a, "dale@example.com") {
		t.Error("an agent's own owner must pass")
	}
}

func TestOwnerRunAcceptsUnsetOwner(t *testing.T) {
	if !ownerRunFor(AgentRecord{ID: "x", Author: true}, "anyone@example.com") {
		t.Error("an unset owner must still pass")
	}
}

// The security property the gate exists for must survive the fix: an agent
// owned by a REAL user must not hand authoring to a different real user.
func TestOwnerRunStillBlocksAnotherUser(t *testing.T) {
	a := AgentRecord{ID: "x", Author: true, Owner: "alice@example.com"}
	if ownerRunFor(a, "bob@example.com") {
		t.Fatal("authoring leaked to a non-owner — the gate's whole purpose")
	}
}

// A shadowed seed carries a real owner, and that still gates normally.
func TestShadowedSeedGatesOnItsOwner(t *testing.T) {
	shadowed := AgentRecord{ID: "seed-builder", Owner: "alice@example.com"}
	if !ownerRunFor(shadowed, "alice@example.com") {
		t.Error("the shadow's owner should pass")
	}
	if ownerRunFor(shadowed, "bob@example.com") {
		t.Error("a shadowed seed must not grant authoring to another user")
	}
}

// A built-in agent bound to somebody else's shared app is not the viewer's
// own. It says "system" wherever it is found, and the gate counted that as
// whoever ran it: a person alice's app was shared with got Builder's whole
// authoring and operator catalog (create_agent, tool_def, a credential's
// secret, schedule). alice, in her own app, keeps all of it. And no built-in
// agent is an outside visitor's.
func TestABuiltInAgentInAnotherPersonsAppIsNotTheViewersOwn(t *testing.T) {
	app, _, _ := newTestOrchestrate(t)
	pinRootDB(t)
	catalog := func(user string) []string {
		ag, ok := app.LookupAppAgent("alice", "seed-builder")
		if !ok {
			t.Fatal("alice's app does not find Builder")
		}
		turn := &chatTurn{app: app, agent: appRecord(ag), user: user, udb: UserDB(app.DB, user), ctx: context.Background(), askVia: approveEveryChange}
		_, names, err := turn.resolveWorkerTools(turn.newToolSession(), true)
		if err != nil {
			t.Fatal(err)
		}
		if got := turn.ownerOnTurn(); got != (user == "alice") {
			t.Errorf("%s: owner on the turn = %v", user, got)
		}
		return names
	}
	owners := []string{"create_agent", "tool_def", "store_credential_secret", "schedule", "delegate"}
	mine := catalog("alice")
	for _, n := range owners {
		if !slices.Contains(mine, n) {
			t.Errorf("alice lost %s in her own app: %v", n, mine)
		}
	}
	theirs := catalog("bob")
	for _, n := range owners {
		if slices.Contains(theirs, n) {
			t.Errorf("bob, using alice's app, was given %s", n)
		}
	}
	outside := agenthost.OutsideScope("v1", "visitor")
	if ownerRunFor(AgentRecord{ID: "seed-builder", Owner: seedOwner}, outside) {
		t.Error("a built-in agent counted as an outside visitor's own")
	}
}
