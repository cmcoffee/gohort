package orchestrate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// A pending request's Details carry all of it. The card cuts a held call's
// arguments at 600 characters to fit, and a decision is made on the whole
// call, so Details shows every argument, the message a send would send, what
// rides along with it, and where it came from. Another person's request is
// not theirs to read.
func TestARequestsDetailsCarryAllOfIt(t *testing.T) {
	app, req, udb := authedApp(t)
	prev := RootDB
	RootDB = app.DB
	t.Cleanup(func() { RootDB = prev })
	if _, err := saveAgent(udb, AgentRecord{ID: "agent-1", Owner: "alice", Name: "Helper", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("every word of this body matters ", 40) + "THE END"
	args, _ := json.Marshal(map[string]any{"to": "ops@example.test", "body": long})
	held := SaveAuthorization(RootDB, Authorization{Owner: "alice", Action: approveCallAction, Agent: "agent-1", Brief: "send_email", Text: string(args)})
	msg := SaveAuthorization(RootDB, Authorization{Owner: "alice", Action: "send_message", Agent: "agent-1", Handle: "+15550100",
		Text: "line one\nline two", Images: []string{"a", "b"}, FromChatID: "chat-1", FromHandle: "+15550100", FromPrivate: true})
	other := SaveAuthorization(RootDB, Authorization{Owner: "bob", Action: "send_message", Agent: "x", Text: "not yours"})

	get := func(id string) (int, map[string]any) {
		w := httptest.NewRecorder()
		routed(app)(w, req(http.MethodGet, "/api/console/approvals/detail?id="+id, nil))
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	code, d := get(held.ID)
	if code != http.StatusOK || !strings.Contains(d["arguments"].(string), "THE END") || d["kind"] != "Run a held call" || d["who"] != "Helper" {
		t.Fatalf("a held call's details should carry every argument whole: %d %+v", code, d)
	}
	if strings.Contains(d["request"].(string), "every word") {
		t.Errorf("the arguments belong in their own block, not cut into the request line: %q", d["request"])
	}
	if d["came_from"] != "a run nobody was watching" {
		t.Errorf("came from: %v", d["came_from"])
	}

	_, d = get(msg.ID)
	if d["message"] != "line one\nline two" || d["attachments"] != "2 pictures" || d["kind"] != "Send a message" {
		t.Errorf("a message's details should carry its text as written and what rides along: %+v", d)
	}
	if d["asked_by"] != "Helper" || !strings.Contains(d["came_from"].(string), "channel") || !strings.Contains(d["private"].(string), "Private") {
		t.Errorf("a message is named by its recipient, so who asked and where it came from are said: %+v", d)
	}

	if code, _ := get(other.ID); code != http.StatusNotFound {
		t.Errorf("another person's request answered %d", code)
	}
}

// The request's row says what kind of request it is and, when the row is
// named for someone else, which agent asked: the lines under the name on its
// card.
func TestARequestRowSaysItsKindAndWhoAsked(t *testing.T) {
	if got := approvalKind(Authorization{Action: changeApprovalAction, Deletes: true}); got != "Delete something" {
		t.Errorf("a deletion: %q", got)
	}
	if got := approvalKind(Authorization{Action: "something_new"}); got != "Request" {
		t.Errorf("an unnamed kind: %q", got)
	}
	for action := range approvalKinds {
		if strings.Contains(approvalKinds[action], "—") || strings.Contains(approvalKinds[action], "\u2026") {
			t.Errorf("%q carries an em dash or an ellipsis", approvalKinds[action])
		}
	}
	if got := approvalAskedBy(nil, Authorization{FromAgent: "Planner"}, "Planner → Writer"); got != "" {
		t.Errorf("a handoff already names its asker: %q", got)
	}
	if got := approvalAskedBy(nil, Authorization{Agent: "Planner"}, "+15550100"); got != "Planner" {
		t.Errorf("a message named by its recipient should say who asked: %q", got)
	}
}
