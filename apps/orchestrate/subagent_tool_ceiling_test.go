package orchestrate

// Ownership carries approvals DOWN and, since delegated_guardrails, restrictions
// too. The tool surface is the one thing that travels neither way: a sub-agent's
// AllowedTools is unioned with the parent's inheritable catalog and never
// compared to it.

import (
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

func ceilingFixture(t *testing.T) (Database, string) {
	t.Helper()
	db := &DBase{Store: kvlite.MemStore()}
	return UserDB(db, "alice"), "alice"
}

func mkAgent(t *testing.T, udb Database, name, ownedBy string, tools []string) AgentRecord {
	t.Helper()
	return mkAgentRec(t, udb, AgentRecord{
		Name: name, Owner: "alice", Description: "d",
		OrchestratorPrompt: "p", OwnedBy: ownedBy, AllowedTools: tools,
	})
}

func mkAgentRec(t *testing.T, udb Database, a AgentRecord) AgentRecord {
	t.Helper()
	rec, err := saveAgent(udb, a)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestASubAgentInsideItsParentIsNotReported(t *testing.T) {
	udb, user := ceilingFixture(t)
	parent := mkAgent(t, udb, "Parent", "", []string{"web_search", "fetch_url"})
	mkAgent(t, udb, "Child", parent.ID, []string{"fetch_url"})

	if got := SubAgentToolExceptions(udb, user); len(got) != 0 {
		t.Errorf("a child within its parent's surface is not an exception: %+v", got)
	}
}

// The escalation this exists to find.
func TestASubAgentReachingPastItsParentIsReported(t *testing.T) {
	udb, user := ceilingFixture(t)
	parent := mkAgent(t, udb, "Parent", "", []string{"fetch_url"})
	mkAgent(t, udb, "Child", parent.ID, []string{"fetch_url", "web_search", "send_email"})

	got := SubAgentToolExceptions(udb, user)
	if len(got) != 1 {
		t.Fatalf("want one exception, got %+v", got)
	}
	if len(got[0].Tools) != 2 || got[0].Tools[0] != "send_email" || got[0].Tools[1] != "web_search" {
		t.Errorf("should name exactly what the parent cannot reach, sorted: %v", got[0].Tools)
	}
	if got[0].ParentName != "Parent" {
		t.Errorf("should name the parent: %q", got[0].ParentName)
	}
}

// The loudest shape gets its own field rather than a list of the whole pool.
func TestAnUnrestrictedChildUnderACuratedParent(t *testing.T) {
	udb, user := ceilingFixture(t)
	parent := mkAgent(t, udb, "Parent", "", []string{"fetch_url"})
	mkAgent(t, udb, "Child", parent.ID, nil) // no allowlist = the whole pool

	got := SubAgentToolExceptions(udb, user)
	if len(got) != 1 || !got[0].Unrestricted {
		t.Fatalf("an unnarrowed child under a curated parent must be flagged: %+v", got)
	}
	if len(got[0].Tools) != 0 {
		t.Errorf("listing the entire pool would bury the point: %v", got[0].Tools)
	}
}

// An unrestricted PARENT reaches everything, so nothing a child names is beyond
// it — reporting there would be noise on the commonest configuration.
func TestAnUnrestrictedParentYieldsNoExceptions(t *testing.T) {
	udb, user := ceilingFixture(t)
	parent := mkAgent(t, udb, "Parent", "", nil)
	mkAgent(t, udb, "Child", parent.ID, []string{"web_search", "send_email"})

	if got := SubAgentToolExceptions(udb, user); len(got) != 0 {
		t.Errorf("a child cannot exceed a parent that already reaches everything: %+v", got)
	}
}

// Always-on tools are granted to every agent whatever its allowlist says, so
// they never count as reaching past anything.
func TestAlwaysOnToolsAreNotExceptions(t *testing.T) {
	udb, user := ceilingFixture(t)
	parent := mkAgent(t, udb, "Parent", "", []string{"fetch_url"})
	mkAgent(t, udb, "Child", parent.ID, append([]string{"fetch_url", "workspace"}, frameworkUtilityTools...))

	if got := SubAgentToolExceptions(udb, user); len(got) != 0 {
		t.Errorf("always-on tools are not an escalation: %+v", got)
	}
}

// A child explicitly narrowed to nothing is the safest state, not an exception.
func TestAChildWithTheNoToolsSentinelIsNotReported(t *testing.T) {
	udb, user := ceilingFixture(t)
	parent := mkAgent(t, udb, "Parent", "", []string{"fetch_url"})
	mkAgent(t, udb, "Child", parent.ID, []string{noToolsSentinel})

	if got := SubAgentToolExceptions(udb, user); len(got) != 0 {
		t.Errorf("a child with no tools cannot exceed anything: %+v", got)
	}
}

// A dangling OwnedBy never reaches the report: listAgents promotes an orphan
// to top-level and persists it, because a sub-agent is pinned Hidden and an
// orphan would be invisible and unmanageable. Asserted so the report is not
// later grown a branch for a state that cannot arrive.
func TestAnOrphanedSubAgentIsHealedNotReported(t *testing.T) {
	udb, user := ceilingFixture(t)
	mkAgent(t, udb, "Child", "no-such-parent", []string{"fetch_url"})

	if got := SubAgentToolExceptions(udb, user); len(got) != 0 {
		t.Errorf("an orphan is promoted to top-level by the loader, not reported here: %+v", got)
	}
	for _, a := range listAgents(udb, user) {
		if a.Name == "Child" && a.OwnedBy != "" {
			t.Errorf("the loader should have cleared the dangling parent, got %q", a.OwnedBy)
		}
	}
}

// Top-level agents are not sub-agents and are never compared to anything.
func TestTopLevelAgentsAreIgnored(t *testing.T) {
	udb, user := ceilingFixture(t)
	mkAgent(t, udb, "Standalone", "", []string{"web_search", "send_email"})

	if got := SubAgentToolExceptions(udb, user); len(got) != 0 {
		t.Errorf("an agent with no parent has no ceiling: %+v", got)
	}
}

// A flag, not a tool name — and the case the allowlist comparison cannot see.
// Fleet mints delegate / message_contact / notify_me / standing-agent and
// monitor management at dispatch, and enforceSubAgentPosture does not pin it.
func TestAChildHoldingFleetItsParentLacksIsReported(t *testing.T) {
	udb, user := ceilingFixture(t)
	parent := mkAgent(t, udb, "Parent", "", []string{"fetch_url"})
	mkAgentRec(t, udb, AgentRecord{
		Name: "Child", Owner: "alice", Description: "d", OrchestratorPrompt: "p",
		OwnedBy: parent.ID, AllowedTools: []string{"fetch_url"}, Fleet: true,
	})

	got := SubAgentToolExceptions(udb, user)
	if len(got) != 1 {
		t.Fatalf("want one exception, got %+v", got)
	}
	if len(got[0].Tools) != 0 {
		t.Errorf("its tool list sits inside the parent's; only the flag exceeds: %v", got[0].Tools)
	}
	if len(got[0].Capabilities) != 1 || !strings.Contains(got[0].Capabilities[0], "Conductor") {
		t.Errorf("should name the capability: %v", got[0].Capabilities)
	}
}

// A parent that HAS the flag confers nothing to report.
func TestAChildSharingItsParentsFlagsIsNotReported(t *testing.T) {
	udb, user := ceilingFixture(t)
	parent := mkAgentRec(t, udb, AgentRecord{
		Name: "Parent", Owner: "alice", Description: "d", OrchestratorPrompt: "p",
		AllowedTools: []string{"fetch_url"}, Fleet: true, Author: true,
	})
	mkAgentRec(t, udb, AgentRecord{
		Name: "Child", Owner: "alice", Description: "d", OrchestratorPrompt: "p",
		OwnedBy: parent.ID, AllowedTools: []string{"fetch_url"}, Fleet: true, Author: true,
	})

	if got := SubAgentToolExceptions(udb, user); len(got) != 0 {
		t.Errorf("a child matching its parent's capabilities is not an exception: %+v", got)
	}
}

// An unbounded PARENT reaches every tool, and still confers no flag it does not
// hold — a pool is tools, not capabilities.
func TestAnUnrestrictedParentStillDoesNotConferItsFlags(t *testing.T) {
	udb, user := ceilingFixture(t)
	parent := mkAgent(t, udb, "Parent", "", nil) // no allowlist, no Fleet
	mkAgentRec(t, udb, AgentRecord{
		Name: "Child", Owner: "alice", Description: "d", OrchestratorPrompt: "p",
		OwnedBy: parent.ID, AllowedTools: []string{"fetch_url"}, Fleet: true,
	})

	got := SubAgentToolExceptions(udb, user)
	if len(got) != 1 || len(got[0].Capabilities) != 1 {
		t.Fatalf("the flag still exceeds a parent that merely reaches every tool: %+v", got)
	}
}

// The approval that switches on a sub-agent Builder drafted says what the draft
// holds beyond its parent. It used to say "nothing consequential" whatever the
// draft carried, so the owner approved a grant they were never shown.
func TestTheActivationRequestNamesWhatTheDraftHoldsBeyondItsParent(t *testing.T) {
	udb, _ := ceilingFixture(t)
	parent := mkAgentRec(t, udb, AgentRecord{
		Name: "Narrow", Owner: "alice", Description: "d", OrchestratorPrompt: "p",
		AllowedTools:    []string{"browse_page"},
		AttachedSources: ReferenceSelections{{Kind: "servitor", ItemID: "shared-box"}},
	})
	child := AgentRecord{
		ID: "child-1", Name: "Helper", Owner: "alice", OwnedBy: parent.ID,
		AllowedTools:           []string{"browse_page", "send_email"},
		AttachedSources:        ReferenceSelections{{Kind: "servitor", ItemID: "shared-box"}, {Kind: "servitor", ItemID: "appliance-1", Writes: true}},
		AttachedCollections:    []string{"col-1"},
		AttachedPipelines:      []string{"pipe-1"},
		AllowedDispatchTargets: []string{"agent-x"},
	}
	brief := subAgentActivationBrief(udb, child)
	for _, want := range []string{"Helper", "Narrow", "send_email", "servitor:appliance-1 (can write)", "col-1", "pipe-1", "agent-x"} {
		if !strings.Contains(brief, want) {
			t.Errorf("the activation request does not name %q: %s", want, brief)
		}
	}
	for _, not := range []string{"nothing consequential", "browse_page", "shared-box"} {
		if strings.Contains(brief, not) {
			t.Errorf("the activation request says %q, which is not beyond the parent: %s", not, brief)
		}
	}

	inside := AgentRecord{ID: "child-2", Name: "Echo", Owner: "alice", OwnedBy: parent.ID, AllowedTools: []string{"browse_page"}}
	if brief := subAgentActivationBrief(udb, inside); !strings.Contains(brief, "nothing beyond what Narrow holds") {
		t.Errorf("a draft inside its parent should say so: %s", brief)
	}
}

// Through the tool a sent Builder calls: the queued approval carries the
// record's grant, not a fixed sentence.
func TestASentBuildersDraftIsQueuedWithWhatItHolds(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	saved := RootDB
	RootDB = db
	t.Cleanup(func() { RootDB = saved })
	udb := UserDB(db, "alice")
	parent := mkAgentRec(t, udb, AgentRecord{
		Name: "Narrow", Owner: "alice", Description: "d", OrchestratorPrompt: "p",
		AllowedTools: []string{"fetch_url"},
	})
	sess := &ToolSession{Username: "alice", DB: udb, AgentID: "seed-builder", DispatchParentAgentID: parent.ID}
	out, err := createAgentTool{}.RunWithSession(map[string]any{
		"name": "Helper", "description": "helps", "orchestrator_prompt": "help",
		"allowed_tools":    []any{"browse_page"},
		"attached_sources": []any{"servitor:appliance-1"},
	}, sess)
	if err != nil || !strings.Contains(out, "HELD FOR APPROVAL") {
		t.Fatalf("create_agent: %v %s", err, out)
	}
	var brief string
	for _, a := range ListAuthorizations(RootDB, "alice") {
		if a.Action == "activate_sub_agent" {
			brief = a.Brief
		}
	}
	if !strings.Contains(brief, "browse_page") || !strings.Contains(brief, "servitor:appliance-1") || strings.Contains(brief, "nothing consequential") {
		t.Errorf("the queued activation does not say what the draft holds: %q", brief)
	}
}
