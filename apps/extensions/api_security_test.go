package extensions

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// The Security panel sets who may use an API and how; Edit no longer carries
// those fields, and saving Edit leaves them as they were.
func TestAPISecurityPanel(t *testing.T) {
	app, req := authedExtensions(t)
	post := func(path, body string) int {
		r := req("POST", path)
		r.Body = readCloser(body)
		w := httptest.NewRecorder()
		serve(app)(w, r)
		if w.Code >= 300 {
			t.Logf("%s: %d %s", path, w.Code, w.Body.String())
		}
		return w.Code
	}
	if code := post("/api/credentials", `{"name":"weather","type":"bearer","base_url":"https://w.test","secret":"k"}`); code >= 300 {
		t.Fatalf("create: %d", code)
	}
	if code := post("/api/credentials?action=security&name=weather",
		`{"reach":"agents","only_agents":["a1","seed-builder"],"ask":"writes","lending":"read"}`); code >= 300 {
		t.Fatalf("security: %d", code)
	}
	w := httptest.NewRecorder()
	serve(app)(w, req("GET", "/api/credentials?name=weather&view=security"))
	var got apiSecurity
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Reach != "agents" || len(got.OnlyAgents) != 2 || got.Ask != "writes" || got.Lending != LendRead {
		t.Fatalf("security read back: %+v", got)
	}

	// Edit, without the security fields, keeps them.
	if code := post("/api/credentials", `{"name":"weather","type":"bearer","base_url":"https://w.test","description":"forecasts"}`); code >= 300 {
		t.Fatalf("edit: %d", code)
	}
	c, _ := Secure().LoadUser("alice", "weather")
	if c.Description != "forecasts" || !c.ConfirmWrites || c.Lending != LendRead || len(c.OnlyAgents) != 2 {
		t.Fatalf("an Edit save reset the security: %+v", c)
	}

	// Tools only clears the agent list; agents with none picked is refused.
	if code := post("/api/credentials?action=security&name=weather", `{"reach":"tools","ask":"never"}`); code >= 300 {
		t.Fatalf("tools: %d", code)
	}
	c, _ = Secure().LoadUser("alice", "weather")
	if !c.Secured || len(c.OnlyAgents) != 0 || c.ConfirmWrites {
		t.Fatalf("tools only: %+v", c)
	}
	if code := post("/api/credentials?action=security&name=weather", `{"reach":"agents","only_agents":[]}`); code != 400 {
		t.Fatalf("agents with none picked was not refused: %d", code)
	}
}

// With the administrator's ask before writes on, a key's Security says so
// beside Ask me first, and a key set to Never keeps Never for when it is
// turned off: the note is shown, never saved.
func TestAPISecuritySaysTheDeploymentAsksBeforeWrites(t *testing.T) {
	app, req := authedExtensions(t)
	r := req("POST", "/api/credentials")
	r.Body = readCloser(`{"name":"weather","type":"bearer","base_url":"https://w.test","secret":"k"}`)
	w := httptest.NewRecorder()
	serve(app)(w, r)
	if w.Code >= 300 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	view := func() apiSecurity {
		t.Helper()
		w := httptest.NewRecorder()
		serve(app)(w, req("GET", "/api/credentials?name=weather&view=security"))
		var got apiSecurity
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if view().DeploymentAsks {
		t.Fatal("off, the panel says the administrator asks before writes")
	}
	AuthDB().Set(WebTable, "ask_before_api_writes", "on")
	got := view()
	if !got.DeploymentAsks || got.Ask != "never" {
		t.Fatalf("on, the panel should say so and keep the key's own Never: %+v", got)
	}
	shown := false
	for _, f := range apiSecurityFields() {
		if f.ShowWhen == "deployment_asks" && f.Type == "header" {
			shown = true
		}
	}
	if !shown {
		t.Error("nothing on the panel is shown when the administrator asks before writes")
	}
}
