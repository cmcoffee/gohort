package orchestrate

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notices"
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

// The same request asked twice while the first still waits is one request:
// the second gets the first back and nothing new is saved or rung. Anything
// that differs (a different job, a different asker) is its own request.
func TestTheSameRequestAskedTwiceIsQueuedOnce(t *testing.T) {
	root := pinRootDB(t)
	ask := Authorization{Owner: "alice", Agent: "Briefing Bot", FromAgent: "editor", Brief: "summarize the story"}
	first, fresh := queueApproval(ask, notices.Notice{})
	if !fresh || first.ID == "" {
		t.Fatalf("the first ask was not queued: %+v %v", first, fresh)
	}
	again, fresh := queueApproval(ask, notices.Notice{})
	if fresh || again.ID != first.ID {
		t.Errorf("the second identical ask queued again: %+v %v", again, fresh)
	}
	if n := len(ListAuthorizations(root, "alice")); n != 1 {
		t.Errorf("%d requests waiting, want 1", n)
	}
	if list := notices.List(root, "alice"); len(list) != 1 || list[0].Count != 1 {
		t.Errorf("the bell rang for the repeat: %+v", list)
	}
	other := ask
	other.Brief = "summarize another story"
	if _, fresh := queueApproval(other, notices.Notice{}); !fresh {
		t.Error("a different job was taken for the same request")
	}
	other = ask
	other.FromAgent = "someone else"
	if _, fresh := queueApproval(other, notices.Notice{}); !fresh {
		t.Error("a different asker was taken for the same request")
	}
	if alreadyQueued(true) != "" || !strings.Contains(alreadyQueued(false), "Do not ask again") {
		t.Error("the agent is not told a repeat was not queued again")
	}
}

// A queued request rings the owner's bell, as waiting on them, with who asks
// and where it is answered; a kind with its own words rings with those. A
// suggestion blocks nothing and is queued quietly.
func TestEveryQueuedRequestRingsTheBell(t *testing.T) {
	root := pinRootDB(t)
	queueApproval(Authorization{Owner: "alice", Agent: "Briefing Bot", FromAgent: "editor", Brief: "summarize"}, notices.Notice{})
	list := notices.List(root, "alice")
	if len(list) != 1 {
		t.Fatalf("notices %+v", list)
	}
	n := list[0]
	if n.Kind != notices.KindBlocked || n.Link != approvalsLink() || n.Agent != "editor" ||
		!strings.Contains(n.Title, "waiting for your approval") || !strings.Contains(n.Body, "summarize") {
		t.Errorf("the notice: %+v", n)
	}
	queueApproval(Authorization{Owner: "bo", Action: "autonomous_tool", Agent: "nightly", Brief: "call_billing"}, toolQueuedNotice("call_billing"))
	if list := notices.List(root, "bo"); len(list) != 1 || !strings.Contains(list[0].Title, `"call_billing" needs your approval`) || list[0].Link != approvalsLink() {
		t.Errorf("a kind's own words were not used: %+v", list)
	}
	queueApproval(Authorization{Owner: "cy", Action: "scope_tool", Agent: "nightly", Brief: "lookup"}, notices.Notice{})
	if list := notices.List(root, "cy"); len(list) != 0 {
		t.Errorf("a suggestion rang the bell: %+v", list)
	}
	if !strings.HasSuffix(approvalsLink(), "/agent/"+fleetSecurityID+"/access#requests/pending-requests") {
		t.Errorf("the requests link: %s", approvalsLink())
	}
}

// Nothing in this package queues a request any other way, so a new kind
// cannot skip the duplicate check or forget the bell.
func TestRequestsAreQueuedOnlyThroughQueueApproval(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || f == "pending_approvals.go" {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(src), "SaveAuthorization(") {
			t.Errorf("%s saves a request without queueApproval", f)
		}
	}
}

// The dashboard's Waiting on you readout gets what waits on the viewer, newest
// first, each leading to where it is answered, and not the suggestions.
func TestTheDashboardSeesWhatWaitsOnTheViewer(t *testing.T) {
	root := pinRootDB(t)
	auth := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prevAuth })
	AuthSetUser(auth, "alice", "pw", false)
	token := AuthCreateSession(auth, "alice")
	now := time.Now()
	SaveAuthorization(root, Authorization{Owner: "alice", Agent: "Briefing Bot", Brief: "older", Requested: now.Add(-time.Hour)})
	SaveAuthorization(root, Authorization{Owner: "alice", Agent: "Briefing Bot", Brief: "newer", Requested: now.Add(-time.Minute)})
	SaveAuthorization(root, Authorization{Owner: "alice", Action: "scope_tool", Agent: "x", Brief: "lookup", Requested: now})
	SaveAuthorization(root, Authorization{Owner: "bob", Agent: "Briefing Bot", Brief: "bob's", Requested: now})

	T := &OrchestrateApp{AppCore: AppCore{DB: root}}
	r := httptest.NewRequest("GET", "/api/dashboard/waiting", nil)
	r.AddCookie(&http.Cookie{Name: "gohort_session", Value: token})
	link, rows := T.WaitingApprovals(r)
	if link != approvalsLink() {
		t.Errorf("link %q", link)
	}
	if len(rows) != 2 || !strings.Contains(rows[0].Label, "newer") || !strings.Contains(rows[1].Label, "older") {
		t.Fatalf("rows, newest first and no suggestion or other person's: %+v", rows)
	}
	if rows[0].Href != approvalsLink() || !strings.HasPrefix(rows[0].Status, "asked ") || !strings.HasPrefix(rows[0].ID, "approval-") {
		t.Errorf("a row: %+v", rows[0])
	}
	if _, none := T.WaitingApprovals(httptest.NewRequest("GET", "/", nil)); len(none) != 0 {
		t.Errorf("someone signed out sees requests: %+v", none)
	}
}

// A request's bell notice is short, whatever the request carries, and it goes
// when the request is answered: kept while another request it folded with
// still waits, gone with the last.
func TestARequestsNoticeIsShortAndGoesWhenAnswered(t *testing.T) {
	root := pinRootDB(t)
	brief := strings.Repeat("Check the current listed price at every retailer, ", 40)
	first, _ := queueApproval(Authorization{Owner: "alice", Agent: "Price Bot", FromAgent: "shopper", Brief: brief}, notices.Notice{})
	second, _ := queueApproval(Authorization{Owner: "alice", Agent: "Price Bot", FromAgent: "shopper", Brief: "and the shipping"}, notices.Notice{})
	list := notices.List(root, "alice")
	if len(list) != 1 || first.Notice == "" || first.Notice != list[0].ID || second.Notice != list[0].ID {
		t.Fatalf("the requests do not name their notice: %q %q %+v", first.Notice, second.Notice, list)
	}
	for _, a := range ListAuthorizations(root, "alice") {
		if a.Notice != list[0].ID {
			t.Errorf("a stored request lost its notice: %+v", a)
		}
	}
	if n := approvalNoticeGist(brief); len(n) > 210 || !strings.HasSuffix(n, "...") || strings.HasSuffix(n, " ...") {
		t.Errorf("a long request's gist: %q", n)
	}
	if n := approvalNoticeGist("hand off:\n  look it up"); n != "hand off: look it up" {
		t.Errorf("a short request's gist: %q", n)
	}
	DeleteAuthorization(root, "alice", first.ID)
	if len(notices.List(root, "alice")) != 1 {
		t.Error("the notice went while a request it stands for still waits")
	}
	DeleteAuthorization(root, "alice", second.ID)
	if list := notices.List(root, "alice"); len(list) != 0 {
		t.Errorf("the notice stayed after every request was answered: %+v", list)
	}
}
