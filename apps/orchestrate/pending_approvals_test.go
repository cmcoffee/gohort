package orchestrate

import (
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// TestApprovalAlwaysMeans — the third button appears only where "Always allow"
// does something a plain Approve doesn't. resolveApproval returns before the
// always-branch for the rest, so offering it there would promise a standing
// grant the server never makes.
func TestApprovalAlwaysMeans(t *testing.T) {
	for _, action := range []string{"send_message", "", "delegate"} {
		if !approvalAlwaysMeans(action) {
			t.Errorf("action %q: Always allow is meaningful (pre-authorizes recipient/target)", action)
		}
	}
	for _, action := range []string{"autonomous_tool", "activate_sub_agent", buildAgentAction, "scope_tool", "bind_thread", "converse_contact"} {
		if approvalAlwaysMeans(action) {
			t.Errorf("action %q: resolveApproval returns before the always-branch — don't offer the button", action)
		}
	}
}

// TestApprovalBelongsToAgent — an approval shows in the conversation it came
// from: the agent that raised it, or an agent that owns that one (approving an
// autonomous_tool grants at the parent anyway). A build request follows the
// REQUESTER, which is the thread the user was in.
func TestApprovalBelongsToAgent(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	parent := AgentRecord{ID: "p1", Owner: "u", Name: "Parent", OrchestratorPrompt: "x"}
	child := AgentRecord{ID: "c1", Owner: "u", Name: "Child", OrchestratorPrompt: "x", OwnedBy: "p1"}
	grand := AgentRecord{ID: "g1", Owner: "u", Name: "Grandchild", OrchestratorPrompt: "x", OwnedBy: "c1"}
	other := AgentRecord{ID: "o1", Owner: "u", Name: "Unrelated", OrchestratorPrompt: "x"}
	for _, rec := range []AgentRecord{parent, child, grand, other} {
		if _, err := saveAgent(db, rec); err != nil {
			t.Fatalf("saveAgent %s: %v", rec.ID, err)
		}
	}

	cases := []struct {
		name    string
		auth    Authorization
		agentID string
		want    bool
	}{
		{"own request", Authorization{Action: "autonomous_tool", Agent: "p1"}, "p1", true},
		{"sub-agent's request shows on the parent", Authorization{Action: "autonomous_tool", Agent: "c1"}, "p1", true},
		{"walks the whole chain", Authorization{Action: "autonomous_tool", Agent: "g1"}, "p1", true},
		{"not the parent's business downward", Authorization{Action: "autonomous_tool", Agent: "p1"}, "c1", false},
		{"unrelated agent", Authorization{Action: "autonomous_tool", Agent: "o1"}, "p1", false},
		{"build request follows the requester", Authorization{Action: buildAgentAction, Agent: "builder", FromAgent: "p1"}, "p1", true},
		{"build request not shown to the builder", Authorization{Action: buildAgentAction, Agent: "builder", FromAgent: "p1"}, "builder", false},
		{"no agent at all", Authorization{Action: "autonomous_tool"}, "p1", false},
	}
	for _, tc := range cases {
		if got := approvalBelongsToAgent(db, tc.auth, tc.agentID); got != tc.want {
			t.Errorf("%s: belongs=%v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestSuggestionsStayOutOfTheConversation — a scope_tool record is an offer, not
// a request: the tool already works and nothing is waiting on the user. It must
// not render as a pending_approval card in the thread (nor, via _pending, count
// toward the 🔑 badge), or routine curation reads as a permission to grant.
func TestSuggestionsStayOutOfTheConversation(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	savedRoot := RootDB
	RootDB = db
	t.Cleanup(func() { RootDB = savedRoot })
	if _, err := saveAgent(db, AgentRecord{ID: "a1", Owner: "u", Name: "A", OrchestratorPrompt: "x"}); err != nil {
		t.Fatalf("saveAgent: %v", err)
	}
	SaveAuthorization(db, Authorization{Owner: "u", Action: "scope_tool", Agent: "a1", Brief: "get_meme"})
	if blocks := pendingApprovalBlocks(db, "u", "a1"); len(blocks) != 0 {
		t.Errorf("a suggestion must not render as an approval card, got %+v", blocks)
	}
	// A real request on the same agent still surfaces — the filter is by kind,
	// not a blanket mute.
	SaveAuthorization(db, Authorization{Owner: "u", Action: "autonomous_tool", Agent: "a1", Brief: "send_message"})
	blocks := pendingApprovalBlocks(db, "u", "a1")
	if len(blocks) != 1 || blocks[0].Data["action"] != "autonomous_tool" {
		t.Errorf("a genuine request must still render, got %+v", blocks)
	}
}

// The kinds must not overlap: a suggestion offering an "Always allow" button
// would promise a standing grant, and a request quietly demoted to a suggestion
// would drop out of the badge while still blocking work.
func TestSuggestionAndRequestKindsAreDisjoint(t *testing.T) {
	for _, action := range []string{"send_message", "", "delegate", "autonomous_tool", "activate_sub_agent", buildAgentAction, "bind_thread", "converse_contact"} {
		if approvalIsSuggestion(action) {
			t.Errorf("action %q blocks work — it is a request, not a suggestion", action)
		}
	}
	if !approvalIsSuggestion("scope_tool") {
		t.Error("scope_tool refuses nothing and blocks nothing — it is a suggestion")
	}
	if approvalIsSuggestion("scope_tool") && approvalAlwaysMeans("scope_tool") {
		t.Error("a suggestion must never offer the Always-allow button")
	}
}

// TestApprovalDisplayCoversQueuedActions — the card's copy comes from the same
// labeler the Permissions pane uses. autonomous_tool and scope_tool used to
// fall through to the raw agent id + bare tool name, which reads as noise in a
// conversation.
func TestApprovalDisplayCoversQueuedActions(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	if _, err := saveAgent(db, AgentRecord{ID: "a1", Owner: "u", Name: "Daily Entertainment", OrchestratorPrompt: "x"}); err != nil {
		t.Fatalf("saveAgent: %v", err)
	}
	who, detail := approvalDisplay(db, "u", Authorization{Action: "autonomous_tool", Agent: "a1", Brief: "send_message"})
	if who != "Daily Entertainment" {
		t.Errorf("who = %q, want the agent's name", who)
	}
	if detail == "send_message" || detail == "" {
		t.Errorf("detail = %q, want a sentence explaining what approving does", detail)
	}
	who, detail = approvalDisplay(db, "u", Authorization{Action: "scope_tool", Agent: "a1", Brief: "get_meme"})
	if who != "Daily Entertainment" || detail == "get_meme" {
		t.Errorf("scope_tool display = %q / %q", who, detail)
	}
}

// A held handoff names the agent that asked as well as its target. Shown by
// the target alone, a request queued by another agent's unwatched run read as
// the agent the owner was chatting with asking, and Always allow landed on an
// agent the owner never looked at.
func TestAHeldHandoffNamesTheAgentThatAsked(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	for _, a := range []AgentRecord{
		{ID: "a1", Owner: "u", Name: "Poster", OrchestratorPrompt: "x"},
		{ID: "a2", Owner: "u", Name: "Shopper", OrchestratorPrompt: "x"},
	} {
		if _, err := saveAgent(db, a); err != nil {
			t.Fatalf("saveAgent: %v", err)
		}
	}
	who, detail := approvalDisplay(db, "u", Authorization{Agent: "Shopper", FromAgent: "a1", Brief: "price a card"})
	if who != "Poster → Shopper" {
		t.Errorf("who = %q, want the asker and the target", who)
	}
	if detail != "hand off: price a card" {
		t.Errorf("detail = %q", detail)
	}
	if who, _ := approvalDisplay(db, "u", Authorization{Agent: "a2", Brief: "x"}); who != "Shopper" {
		t.Errorf("with no asker on record, who = %q, want the target alone", who)
	}
}

// A pending card carries when it was asked for, so the conversation puts it
// back at that point rather than below the latest reply, where it covered what
// the agent said after asking.
func TestAPendingApprovalSaysWhenItWasAskedFor(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	savedRoot := RootDB
	RootDB = db
	t.Cleanup(func() { RootDB = savedRoot })
	if _, err := saveAgent(db, AgentRecord{ID: "a1", Owner: "u", Name: "A", OrchestratorPrompt: "x"}); err != nil {
		t.Fatalf("saveAgent: %v", err)
	}
	a := SaveAuthorization(db, Authorization{Owner: "u", Action: "autonomous_tool", Agent: "a1", Brief: "send_message"})
	blocks := pendingApprovalBlocks(db, "u", "a1")
	if len(blocks) != 1 || blocks[0].At.IsZero() || !blocks[0].At.Equal(a.Requested) {
		t.Errorf("the card does not say when it was asked for: %+v (requested %v)", blocks, a.Requested)
	}
}
