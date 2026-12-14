package orchestrate

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// Builder's record allowlist genuinely lacks tool_def: the authoring toolset
// is appended AFTER allowlist filtering. introspect reported only the
// allowlist, so Builder asked what it could do, was handed a list without
// tool_def, and repeated it back to the user as its capabilities — three
// sessions ending in "I will report this to my developers."
//
// The fix must DESCRIBE THE RULE rather than assert the tools are present:
// the runtime gate (owner-only) can still withhold them, and an
// introspection surface that over-reports is as bad as one that under-reports.
func TestIntrospectExplainsAllowlistIsNotTheCatalog(t *testing.T) {
	builder := AgentRecord{
		ID:           "seed-builder",
		AllowedTools: []string{"ask_user", "plan_set", "web_search", "workspace"},
	}
	joined := strings.Join(effectiveExtraToolsets(builder), "\n")

	if !strings.Contains(joined, "tool_def") {
		t.Fatalf("tool_def never mentioned:\n%s", joined)
	}
	if !strings.Contains(joined, "always on for Builder") {
		t.Errorf("Builder's authoring should read as identity, not a grant:\n%s", joined)
	}
	// The load-bearing sentence: absence from the allowlist proves nothing.
	if !strings.Contains(joined, "says nothing about whether you can call them") {
		t.Errorf("must state that allowlist absence is not evidence of absence:\n%s", joined)
	}
	// And it must not promise availability it cannot guarantee.
	if !strings.Contains(joined, "withheld") {
		t.Errorf("must disclose the owner-only runtime gate:\n%s", joined)
	}
}

func TestIntrospectReportsBuildersAuthoringOnly(t *testing.T) {
	joined := strings.Join(effectiveExtraToolsets(AgentRecord{ID: "seed-builder"}), "\n")
	if !strings.Contains(joined, "tool_def") || !strings.Contains(joined, "always on for Builder") {
		t.Errorf("Builder should see its authoring toolset as identity:\n%s", joined)
	}
	if flagged := strings.Join(effectiveExtraToolsets(AgentRecord{ID: "x", Author: true}), "\n"); strings.Contains(flagged, "Authoring toolset") {
		t.Errorf("the retired Author flag must not be reported as a toolset:\n%s", flagged)
	}
}

// The disclosure must be accurate in both directions — an agent without
// authoring must never be told it has tool_def.
func TestIntrospectDoesNotInventCapabilities(t *testing.T) {
	joined := strings.Join(effectiveExtraToolsets(AgentRecord{ID: "plain"}), "\n")
	if strings.Contains(joined, "tool_def") {
		t.Errorf("a non-authoring agent was told it has tool_def:\n%s", joined)
	}
	if strings.Contains(joined, "Conductor toolset") {
		t.Errorf("a non-fleet agent was told it has conductor tools:\n%s", joined)
	}
}

func TestIntrospectReportsConductorToolset(t *testing.T) {
	joined := strings.Join(effectiveExtraToolsets(AgentRecord{ID: "x", Fleet: true}), "\n")
	if !strings.Contains(joined, "Conductor toolset") {
		t.Error("a Fleet agent should see its conductor toolset")
	}
}

// An agent sees what it or its sub-agents asked for that waits on the owner,
// read from the queue and worded as the Requests tab words it: a change
// Builder would make for work it sent, a sub-agent's message, a handoff to
// it. Another family's requests are not shown, nothing is offered for
// approval, and a turn run by someone other than the owner sees none.
func TestIntrospectShowsTheFamilysPendingRequests(t *testing.T) {
	_, udb := familyFixture(t)
	if _, err := saveAgent(udb, AgentRecord{ID: "a-other", Name: "Other", Owner: "alice", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	SaveAuthorization(RootDB, Authorization{Owner: "alice", Action: changeApprovalAction, Agent: "builder-id", FromAgent: "a-writer",
		Handle: "tool:opnsense_query", Brief: "change the tool opnsense_query to page through the firewall log"})
	SaveAuthorization(RootDB, Authorization{Owner: "alice", Action: "send_message", Agent: "a-nit", Handle: "+15550100", Text: "the report is ready"})
	SaveAuthorization(RootDB, Authorization{Owner: "alice", Agent: "a-writer", FromAgent: "a-other", Brief: "draft the newsletter"})
	SaveAuthorization(RootDB, Authorization{Owner: "alice", Action: proposeRuleAction, Agent: "a-other", Brief: "never post on weekends"})

	turn := &chatTurn{udb: udb, user: "alice", agent: AgentRecord{ID: "a-writer", Name: "Writer", Owner: "alice"}}
	got := turn.pendingRequestsSection()
	for _, want := range []string{"page through the firewall log", "the report is ready", "hand off: draft the newsletter", "3 waiting", "only the owner approves", "Requests tab"} {
		if !strings.Contains(strings.ToLower(got), strings.ToLower(want)) {
			t.Errorf("the section is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "never post on weekends") {
		t.Errorf("another agent's request was shown:\n%s", got)
	}
	if strings.ContainsAny(got, "\u2014\u2026") {
		t.Error("em-dash or ellipsis character in the section")
	}

	quiet := &chatTurn{udb: udb, user: "alice", agent: AgentRecord{ID: "a-other-solo", Owner: "alice"}}
	if got := quiet.pendingRequestsSection(); !strings.Contains(got, "Nothing you or your sub-agents asked for is waiting") {
		t.Errorf("an agent with nothing queued: %s", got)
	}
	guest := &chatTurn{udb: udb, user: "bob", agent: AgentRecord{ID: "a-writer", Owner: "alice"}}
	if got := guest.pendingRequestsSection(); strings.Contains(got, "firewall") || !strings.Contains(got, "owner's to see") {
		t.Errorf("someone other than the owner saw the queue: %s", got)
	}
}

// A monitor that checks at set times of day has no interval, so introspect
// printed it as "every 0s" after the schedule list had learned to say "daily
// at 09:00": an agent reading its own setup saw a monitor checking constantly.
func TestIntrospectSaysWhenADailyMonitorChecks(t *testing.T) {
	_, udb := familyFixture(t)
	SaveEventMonitor(RootDB, EventMonitor{Name: "morning-prices", Owner: "alice", WakeAgent: "a-writer",
		Kind: EventKindPoll, Check: "Did it drop? YES or NONE.", DailyAt: []int{9 * 60}})
	turn := &chatTurn{udb: udb, user: "alice", agent: AgentRecord{ID: "a-writer", Name: "Writer", Owner: "alice"}}
	got, err := turn.introspectToolDef().Handler(context.Background(), map[string]any{"section": "schedules"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, `monitor "morning-prices"`) || !strings.Contains(got, "daily at 09:00") || strings.Contains(got, "every 0s") {
		t.Errorf("the monitor's cadence is not said:\n%s", got)
	}
}
