package orchestrate

// The Delegation tab answers "what can this agent hand work to" in one table:
// each agent its policy reaches, what a handoff does now and why, and the
// owner's ruling, which is set there. A ruling list beside a computed reach
// list had the owner reading two lists for one answer, and an empty ruling
// list read as a lost approval when nothing had ever needed ruling on.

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

func TestTheDelegationTableRulesAndSaysWhatHappensNow(t *testing.T) {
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
	rule := func(policy string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/agent-access/handoff?agent=a-pebble&target=a-scout", strings.NewReader(`{"_policy":"`+policy+`"}`))
		if policy == "clear" {
			r = httptest.NewRequest(http.MethodPost, "/api/agent-access/handoff?agent=a-pebble&target=a-scout&policy=clear", nil)
		}
		w := httptest.NewRecorder()
		routed(app)(w, asUser(r, "alice"))
		if w.Code != want {
			t.Fatalf("ruling %s answered %d %s", policy, w.Code, w.Body.String())
		}
	}
	pebble, _ := loadAgent(udb, "a-pebble")
	scoutRec, _ := loadAgent(udb, "a-scout")
	turn := &chatTurn{udb: udb, agent: pebble, user: "alice"}

	if r := row("Scout"); r == nil || r["now"] != "Asks you the first time: its tool list is narrowed" || r["_policy"] != nil || r["_ruled"] != nil {
		t.Fatalf("with no ruling, a narrowed agent's handoff asks: %+v", r)
	}
	if r := row("Helper"); r == nil || r["now"] != "Runs: its own sub-agent" || r["_fixed"] != true {
		t.Errorf("its own sub-agent always runs and takes no ruling: %+v", r)
	}

	rule("allow", http.StatusNoContent)
	if r := row("Scout"); r["_policy"] != "allow" || r["now"] != "Runs: you allowed it" || r["_ruled"] != true {
		t.Errorf("allowed ahead of time, the row should say so: %+v", r)
	}
	if !turn.dispatchEdgeApproved(scoutRec) {
		t.Error("allowing on the table did not let the handoff run")
	}

	rule("ask", http.StatusNoContent)
	if r := row("Scout"); r["_policy"] != "ask" || r["now"] != "Asks you every time: your ruling" {
		t.Errorf("Ask first: %+v", r)
	}

	rule("block", http.StatusNoContent)
	if r := row("Scout"); r == nil || r["_policy"] != "block" || r["now"] != "Never: your ruling" {
		t.Errorf("a blocked agent stays on the table, so the block can be taken back: %+v", r)
	}

	rule("clear", http.StatusNoContent)
	if r := row("Scout"); r["_policy"] != nil || r["_ruled"] != nil || turn.dispatchEdgeApproved(scoutRec) {
		t.Errorf("cleared, it asks the first time again: %+v", r)
	}

	// A yes saved as a tool grant, before the ruling was the one record,
	// shows as Always allow, and a ruling set over it takes it away.
	saveToolGrant(udb, ToolGrant{Scope: dispatchGrantScope("a-pebble"), Tool: "agents", Prefix: "a-scout"})
	if r := row("Scout"); r["_policy"] != "allow" || r["_ruled"] != true || r["now"] != "Runs: you allowed it" {
		t.Errorf("an older grant reads as allow: %+v", r)
	}
	rule("ask", http.StatusNoContent)
	if _, ok := findToolGrant(udb, dispatchGrantScope("a-pebble"), "agents", "a-scout"); ok {
		t.Error("the older grant survived a ruling, and would go on answering underneath it")
	}

	// A ruling on its own sub-agent would do nothing, so it is refused.
	r := httptest.NewRequest(http.MethodPost, "/api/agent-access/handoff?agent=a-pebble&target=a-child", strings.NewReader(`{"_policy":"block"}`))
	w := httptest.NewRecorder()
	routed(app)(w, asUser(r, "alice"))
	if w.Code != http.StatusBadRequest {
		t.Errorf("a ruling on its own sub-agent: %d", w.Code)
	}

	// An agent never narrowed does not ask, and the table says why.
	app2, udb2 := accessFixture(t, AgentRecord{ID: "a-open", Name: "Open"})
	if _, err := saveAgent(udb2, AgentRecord{ID: "a-scout", Name: "Scout", Owner: "alice", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	if r := reachRow(accessRowsFor(t, app2, "a-open", "handoffs"), "Scout"); r == nil || r["now"] != "Runs: its tool list is not narrowed, so it does not ask" {
		t.Errorf("an agent with no narrowed list: %+v", r)
	}
}

// The page draws the one table, with the ruling control and Clear.
func TestTheAccessPageOffersOneHandoffTable(t *testing.T) {
	app, _ := accessFixture(t, AgentRecord{ID: "a-pebble", Name: "Pebble", AllowedTools: []string{"workspace"}})
	r := httptest.NewRequest(http.MethodGet, "/agent/a-pebble/access", nil)
	w := httptest.NewRecorder()
	app.handleAgentPage(w, asUser(r, "alice"))
	body := w.Body.String()
	for _, want := range []string{"Agents it can hand work to", "view=handoffs", "/api/agent-access/handoff?agent=a-pebble", "policy=clear", "Your ruling"} {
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
