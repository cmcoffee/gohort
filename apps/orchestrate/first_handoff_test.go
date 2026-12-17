package orchestrate

// The Delegation tab lists the agents the owner has ruled on, each with what
// a handoff to it does now and why, and an add form for a new one. Always
// allow on a card or a request adds a row; Clear takes it away. Every agent it
// could reach, listed beside a handful of decisions, buried the decisions.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func reachRow(rows []map[string]any, name string) map[string]any {
	for _, r := range rows {
		if r["name"] == name {
			return r
		}
	}
	return nil
}

func TestTheDelegationTableListsRulingsAndSaysWhatHappensNow(t *testing.T) {
	app, udb := accessFixture(t, AgentRecord{ID: "a-pebble", Name: "Pebble", AllowedTools: []string{"workspace"}})
	for _, a := range []AgentRecord{
		{ID: "a-scout", Name: "Scout", Owner: "alice", OrchestratorPrompt: "p"},
		{ID: "a-child", Name: "Helper", Owner: "alice", OrchestratorPrompt: "p", OwnedBy: "a-pebble"},
	} {
		if _, err := saveAgent(udb, a); err != nil {
			t.Fatal(err)
		}
	}
	row := func(name string) map[string]any {
		t.Helper()
		return reachRow(accessRowsFor(t, app, "a-pebble", "handoffs"), name)
	}
	post := func(url, body string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		routed(app)(w, asUser(httptest.NewRequest(http.MethodPost, url, strings.NewReader(body)), "alice"))
		if w.Code != want {
			t.Fatalf("POST %s %s answered %d %s", url, body, w.Code, w.Body.String())
		}
	}
	const scoutURL = "/api/agent-access/handoff?agent=a-pebble&target=a-scout"
	pebble, _ := loadAgent(udb, "a-pebble")
	scoutRec, _ := loadAgent(udb, "a-scout")
	turn := &chatTurn{udb: udb, agent: pebble, user: "alice"}

	if row("Scout") != nil || row("Helper") != nil {
		t.Fatal("an agent nobody ruled on is not listed")
	}

	// Added from the form: target and ruling in the body.
	post("/api/agent-access/handoff?agent=a-pebble", `{"subject":"a-scout","value":"allow"}`, http.StatusNoContent)
	if r := row("Scout"); r == nil || r["_policy"] != "allow" || r["now"] != "Runs: you allowed it" {
		t.Fatalf("added ahead of time, the row should say so: %+v", r)
	}
	if !turn.dispatchEdgeApproved(scoutRec) {
		t.Error("allowing ahead of time did not let the handoff run")
	}

	post(scoutURL, `{"_policy":"ask"}`, http.StatusNoContent)
	if r := row("Scout"); r["_policy"] != "ask" || r["now"] != "Asks you every time: your ruling" {
		t.Errorf("Ask first: %+v", r)
	}
	post(scoutURL, `{"_policy":"block"}`, http.StatusNoContent)
	if r := row("Scout"); r == nil || r["_policy"] != "block" || r["now"] != "Never: your ruling" {
		t.Errorf("a blocked agent stays listed, so the block can be taken back: %+v", r)
	}
	post(scoutURL+"&policy=clear", "", http.StatusNoContent)
	if row("Scout") != nil || turn.dispatchEdgeApproved(scoutRec) {
		t.Error("cleared, it leaves the list and asks the first time again")
	}

	// A yes saved as a tool grant, before the ruling was the one record,
	// is listed as Always allow, and a ruling set over it takes it away.
	saveToolGrant(udb, ToolGrant{Scope: dispatchGrantScope("a-pebble"), Tool: "agents", Prefix: "a-scout"})
	if r := row("Scout"); r == nil || r["_policy"] != "allow" || r["now"] != "Runs: you allowed it" {
		t.Errorf("an older grant reads as allow: %+v", r)
	}
	post(scoutURL, `{"_policy":"ask"}`, http.StatusNoContent)
	if _, ok := findToolGrant(udb, dispatchGrantScope("a-pebble"), "agents", "a-scout"); ok {
		t.Error("the older grant survived a ruling, and would go on answering underneath it")
	}

	// A ruling on its own sub-agent would do nothing, so it is refused.
	post("/api/agent-access/handoff?agent=a-pebble", `{"subject":"a-child","value":"block"}`, http.StatusBadRequest)

	// An agent never narrowed runs an unlisted handoff without asking; a
	// ruling still applies to it.
	app2, udb2 := accessFixture(t, AgentRecord{ID: "a-open", Name: "Open"})
	if _, err := saveAgent(udb2, AgentRecord{ID: "a-scout", Name: "Scout", Owner: "alice", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	routed(app2)(w, asUser(httptest.NewRequest(http.MethodPost, "/api/agent-access/handoff?agent=a-open", strings.NewReader(`{"subject":"a-scout","value":"allow"}`)), "alice"))
	if r := reachRow(accessRowsFor(t, app2, "a-open", "handoffs"), "Scout"); r == nil || r["now"] != "Runs: your ruling" {
		t.Errorf("an agent with no narrowed list: %+v", r)
	}
}

// The page draws the add form and the table, and says what happens to an
// agent not listed.
func TestTheAccessPageOffersOneHandoffTable(t *testing.T) {
	app, _ := accessFixture(t, AgentRecord{ID: "a-pebble", Name: "Pebble", AllowedTools: []string{"workspace"}})
	r := httptest.NewRequest(http.MethodGet, "/agent/a-pebble/access", nil)
	w := httptest.NewRecorder()
	app.handleAgentPage(w, asUser(r, "alice"))
	body := w.Body.String()
	for _, want := range []string{"Add an agent", "Ask, allow or never, per agent", "view=handoffs", "/api/agent-access/handoff?agent=a-pebble", "policy=clear", "not listed below asks you the first time"} {
		if !strings.Contains(body, want) {
			t.Errorf("the access page is missing %q", want)
		}
	}
	for _, gone := range []string{"What it can call", "No standing decisions about what it may call", "What happens when it calls one", "view=reach"} {
		if strings.Contains(body, gone) {
			t.Errorf("the access page still has %q", gone)
		}
	}
}
