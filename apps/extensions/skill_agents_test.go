package extensions

import (
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/apps/orchestrate"
	. "github.com/cmcoffee/gohort/core"
)

// A skill's Agents, against the real scope (orchestrate's "skill"
// provider): it offers the person's agents with a sub-agent under its
// parent, gives the skill to the agents ticked and takes it from the ones
// unticked, in the same list an agent's Skills tab edits, and the card names
// who has it. An agent that is not theirs, or a skill that is not, is
// refused.
func TestASkillIsGivenToAgentsFromItsCard(t *testing.T) {
	app, req := authedExtensions(t)
	db := AuthDB()
	agents := UserDB(db.Bucket("orchestrate"), "alice")
	for _, a := range []orchestrate.AgentRecord{
		{ID: "a-writer", Name: "Writer", Owner: "alice", OrchestratorPrompt: "p", AllowedSkills: []string{"other-skill"}},
		{ID: "a-critic", Name: "Critic", Owner: "alice", OrchestratorPrompt: "p", OwnedBy: "a-writer"},
		{ID: "a-other", Name: "Other", Owner: "alice", OrchestratorPrompt: "p"},
	} {
		agents.Set("orchestrate_agents", a.ID, a)
	}
	sk, err := SaveSkill(db, "alice", SkillRecord{Name: "tone", Instructions: "be brief"})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string) (int, string) {
		t.Helper()
		r := req(method, path)
		if body != "" {
			r.Body = io.NopCloser(strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		serve(app)(w, r)
		return w.Code, w.Body.String()
	}
	skills := func(id string) []string {
		var a orchestrate.AgentRecord
		agents.Get("orchestrate_agents", id, &a)
		return a.AllowedSkills
	}
	base := "/api/skill-agents?id=" + sk.ID

	if code, body := call("GET", base+"&options=1", ""); code != 200 || !strings.Contains(body, "Writer ▸ Critic") || !strings.Contains(body, `"Other"`) {
		t.Fatalf("the agents to tick: %d %s", code, body)
	}
	if code, body := call("POST", base, `{"agents":["a-critic","a-other"]}`); code/100 != 2 {
		t.Fatalf("saving two agents: %d %s", code, body)
	}
	if !slices.Contains(skills("a-critic"), sk.ID) || !slices.Contains(skills("a-other"), sk.ID) || slices.Contains(skills("a-writer"), sk.ID) {
		t.Fatalf("given to the ticked agents only: writer %v critic %v other %v", skills("a-writer"), skills("a-critic"), skills("a-other"))
	}
	// In the agents' own order, which is the store's.
	if _, body := call("GET", base, ""); !strings.Contains(body, `"agents":["a-critic","a-other"]`) && !strings.Contains(body, `"agents":["a-other","a-critic"]`) {
		t.Errorf("the dialog reads back who has it: %s", body)
	}
	if _, body := call("GET", "/api/skills", ""); !strings.Contains(body, `"agents":"Critic, Other"`) && !strings.Contains(body, `"agents":"Other, Critic"`) {
		t.Errorf("the card names who has it: %s", body)
	}

	// Untick one, tick another: the agent's other skills are left alone.
	if code, body := call("POST", base, `{"agents":["a-writer","a-other"]}`); code/100 != 2 {
		t.Fatalf("changing who has it: %d %s", code, body)
	}
	if got := skills("a-writer"); !slices.Contains(got, sk.ID) || !slices.Contains(got, "other-skill") {
		t.Errorf("writer keeps its other skill and gains this one: %v", got)
	}
	if slices.Contains(skills("a-critic"), sk.ID) {
		t.Errorf("the unticked agent still has it: %v", skills("a-critic"))
	}

	if code, _ := call("POST", base, `{"agents":["someone-elses"]}`); code != 400 {
		t.Errorf("an agent that is not theirs: %d", code)
	}
	if code, _ := call("GET", "/api/skill-agents?id=nope", ""); code != 404 {
		t.Errorf("a skill that is not theirs: %d", code)
	}
	if code, _ := call("POST", base, `{"agents":[]}`); code/100 != 2 || len(skills("a-writer")) != 1 || slices.Contains(skills("a-other"), sk.ID) {
		t.Errorf("nobody ticked takes it from all: writer %v other %v", skills("a-writer"), skills("a-other"))
	}
	if _, body := call("GET", "/api/skills", ""); strings.Contains(body, `"agents":"`) {
		t.Errorf("a skill no agent has still names agents: %s", body)
	}
}
