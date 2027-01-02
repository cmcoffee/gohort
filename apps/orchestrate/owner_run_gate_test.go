package orchestrate

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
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

// runByOwner knows a built-in agent is somebody else's only when the record
// says whose store it came from (storeOwner), and only LookupAppAgent says so.
// So every way an agent reaches another app's turn is pinned here: a new Host
// method that hands one out, a new caller of AppAgentOf, or an app building an
// agenthost.Agent by hand (no record, so no owner: anyone's own) fails until
// it is checked. Without this the gate reopens with nothing to show for it.
func TestEveryAgentHandedToAnAppSaysWhoseStoreItCameFrom(t *testing.T) {
	// Host methods that return an agent.
	host := reflect.TypeOf((*agenthost.Host)(nil)).Elem()
	agentType := reflect.TypeOf(agenthost.Agent{})
	for i := 0; i < host.NumMethod(); i++ {
		m := host.Method(i)
		for j := 0; j < m.Type.NumOut(); j++ {
			if m.Type.Out(j) == agentType && m.Name != "LookupAppAgent" {
				t.Errorf("agenthost.Host.%s hands out an agent: stamp storeOwner as LookupAppAgent does, then list it here", m.Name)
			}
		}
	}
	// LookupAppAgent stamps it, and the trip through an app keeps it.
	app, _, _ := newTestOrchestrate(t)
	pinRootDB(t)
	ag, ok := app.LookupAppAgent("alice", "seed-builder")
	if !ok {
		t.Fatal("alice's store does not find Builder")
	}
	if got := appRecord(ag).storeOwner; got != "alice" {
		t.Errorf("an agent an app looked up says it came from %q, want alice's store", got)
	}
	if got := appRecord(AppAgentOf(appRecord(ag))).storeOwner; got != "alice" {
		t.Errorf("the round trip through an app lost the store: %q", got)
	}

	// Who else makes an agenthost.Agent.
	allowed := map[string]string{
		"exposed.go":           "LookupAppAgent, which stamps the store",
		"scheduled_updates.go": "a schedule's own agent, always in its author's store",
		"agents/agents.go":     "a published agent, never a built-in one (agentSurfaceEligible), so its Owner says whose it is",
	}
	for _, root := range []string{"..", "../../private/", "../../tools", "../../core"} {
		if _, err := os.Stat(root); err != nil {
			continue
		}
		filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			src, p := string(b), filepath.ToSlash(path)
			key := strings.TrimPrefix(strings.TrimPrefix(p, "../orchestrate/"), "../")
			if strings.Contains(src, "AppAgentOf(") && !strings.Contains(src, "func AppAgentOf(") && allowed[key] == "" {
				t.Errorf("%s makes an agent for an app with AppAgentOf: from whose store, and does runByOwner still tell? Add it here once it does", p)
			}
			if strings.Contains(src, "agenthost.Agent{") && !strings.HasPrefix(p, "../orchestrate/") {
				t.Errorf("%s builds an agenthost.Agent by hand: with no record it has no owner, and counts as whoever runs it. Look it up (LookupAppAgent) instead", p)
			}
			return nil
		})
	}
}

// Work someone else started runs as the owner's account (a contact on a
// channel, a webhook, a person using a shared app), so the account says
// nothing about who asked. The non-owner mark does, and it is no owner run:
// no owner-only tool or section on a path that reads runByOwner alone.
func TestWorkSomeoneElseStartedIsNoOwnerRun(t *testing.T) {
	a := AgentRecord{ID: "x", Owner: "alice@example.com"}
	if !(&chatTurn{agent: a, user: "alice@example.com", ctx: context.Background()}).runByOwner() {
		t.Fatal("the owner's own turn is not an owner run: the test proves nothing")
	}
	marked := &chatTurn{agent: a, user: "alice@example.com", ctx: withNonOwnerRequester(context.Background(), "chat-1")}
	if marked.runByOwner() || marked.ownerOnTurn() {
		t.Error("work someone else started, running as the owner, counts as the owner's")
	}
	// Builder as the owner's, on work someone else started: the catalog
	// grants no authoring.
	builder := AgentRecord{ID: "seed-builder", Owner: seedOwner}
	if (&chatTurn{agent: builder, user: "alice@example.com", ctx: withNonOwnerRequester(context.Background())}).runByOwner() {
		t.Error("Builder on work someone else started counts as an owner run, which grants its authoring catalog")
	}
}
