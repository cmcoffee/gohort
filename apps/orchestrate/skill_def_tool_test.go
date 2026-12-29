package orchestrate

import (
	"slices"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/promotion"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The "skill" scope: the owner's agents, each on when it names the skill.
// An app agent's skills are the app's, so it is not offered and cannot be
// given one; there is no every-agent scope; and a skill that is not the
// owner's has no scope at all.
func TestASkillsScopeIsTheOwnersAgents(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	udb := agentUserDB(root, "alice")
	sk, err := SaveSkill(root, "alice", SkillRecord{Name: "tone", Instructions: "be brief"})
	if err != nil {
		t.Fatal(err)
	}
	// The app agent already names the skill: even so it is the app's, not
	// offered (a framework agent that names a skill is, to take it back).
	for _, a := range []AgentRecord{
		{ID: "a-mine", Name: "Mine", Owner: "alice", OrchestratorPrompt: "p"},
		{ID: phase0AppID, Name: "Phase0App", Owner: "alice", OrchestratorPrompt: "p", AllowedSkills: []string{sk.ID}},
	} {
		if _, err := saveAgent(udb, a); err != nil {
			t.Fatal(err)
		}
	}
	st, ok := skillScopeState(root, "alice", sk.ID)
	if !ok || len(st.Agents) != 1 || st.Agents[0].ID != "a-mine" || st.Agents[0].On {
		t.Fatalf("offered: %+v %v", st.Agents, ok)
	}
	if err := setSkillScope(root, "alice", sk.ID, phase0AppID, true); err == nil {
		t.Error("an app agent was given a skill")
	}
	if err := setSkillScope(root, "alice", sk.ID, "global", true); err == nil {
		t.Error("a skill was given to every agent")
	}
	if err := setSkillScope(root, "alice", sk.ID, "a-mine", true); err != nil {
		t.Fatal(err)
	}
	if st, _ := skillScopeState(root, "alice", sk.ID); !st.Agents[0].On {
		t.Error("the agent given it does not read as having it")
	}
	for _, a := range listAgents(udb, "alice") {
		if a.ID == "a-mine" && !slices.Contains(a.AllowedSkills, sk.ID) {
			t.Errorf("not in the agent's own list: %v", a.AllowedSkills)
		}
	}
	if _, ok := skillScopeState(root, "bob", sk.ID); ok {
		t.Error("someone else's skill has a scope")
	}
}

// Builder's edit to a skill an administrator published goes out at once
// only on a run their own send proved; their schedule's or wake's waits for
// approval like anyone's (0.9.1345).
func TestBuildersEditToAnAdminsPublishedSkillGoesOutOnlyWhenProved(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prevAuth, prevRoot := AuthDB, RootDB
	AuthDB = func() Database { return db }
	RootDB = db
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot })
	db.Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	if _, err := SaveSkill(db, "root", SkillRecord{Name: "pdf", Description: "d", Instructions: "extract"}); err != nil {
		t.Fatal(err)
	}
	if err := promotion.CreatePromotionRequest(db, "root", SkillPromotionKind, "pdf", ""); err != nil {
		t.Fatal(err)
	}
	if err := promotion.Approve(db, promotion.RequestKey(SkillPromotionKind, "root", "pdf"), "root"); err != nil {
		t.Fatalf("publish: %v", err)
	}
	for _, c := range []struct {
		proved bool
		text   string
		want   string
	}{{false, "summarize", "extract"}, {true, "outline", "outline"}} {
		if _, err := skillDefUpdate(map[string]any{"name": "pdf", "instructions": c.text}, &ToolSession{Username: "root", DB: db, AdminProved: c.proved}); err != nil {
			t.Fatalf("proved %v: %v", c.proved, err)
		}
		if got := DeploymentSkills(db); len(got) != 1 || got[0].Instructions != c.want {
			t.Errorf("proved %v: everybody's copy is %+v", c.proved, got)
		}
	}
}
