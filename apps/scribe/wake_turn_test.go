package scribe

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/apps/orchestrate"
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/snugforge/kvlite"
)

// wakeScribe is a Scribe over a fresh store with one guide, g1, and the real
// host registered.
func wakeScribe(t *testing.T) *Scribe {
	t.Helper()
	root := &DBase{Store: kvlite.MemStore()}
	prev := agenthost.Get()
	agenthost.Register(&orchestrate.OrchestrateApp{AppCore: AppCore{DB: root}})
	t.Cleanup(func() { agenthost.Register(prev) })
	saveGuideRev(UserDB(root, "u"), Guide{ID: "g1", Owner: "u", Title: "Bread", Brief: "Short steps for home bakers.",
		Sections: []Section{{ID: "a", Title: "Dough", Order: 1, Markdown: "Mix it."}}}, "new")
	return &Scribe{AppCore: AppCore{DB: root}}
}

func toolNames(tools []AgentToolDef) map[string]bool {
	out := map[string]bool{}
	for _, td := range tools {
		out[td.Tool.Name] = true
	}
	return out
}

// The wake after a background job (a picture drawn on the turn before) is
// the Guide Author's turn in its guide as much as a send is: the guide tools
// it places the picture with, and the guide's brief. It woke with neither
// and told the person its guide tools were not loaded.
func TestAWakeTurnGivesTheGuideAuthorItsGuide(t *testing.T) {
	T := wakeScribe(t)
	T.registerWakeTurn()
	t.Cleanup(func() { agenthost.RegisterAppTurn(owningApp, nil) })
	build := agenthost.AppTurnFor(owningApp)
	if build == nil {
		t.Fatal("Scribe registered no turn for its agents")
	}
	a := agenthost.Agent{ID: guideAgentID, AllowedTools: []string{"web_search"}}
	tools := build(context.Background(), agenthost.AppTurn{User: "u", AppContext: "g1", Agent: &a, Publisher: &agenthost.Publisher{}})
	names := toolNames(tools)
	for _, want := range []string{"add_section", "edit_section", "add_image"} {
		if !names[want] {
			t.Errorf("the wake has no %s: %v", want, names)
		}
	}
	if !strings.Contains(a.OrchestratorPrompt, "Short steps for home bakers.") {
		t.Errorf("the wake's agent does not carry the guide's brief: %q", a.OrchestratorPrompt)
	}
}

// Only the Guide Author's turn is built here: another agent of Scribe's, or a
// guide that is gone, gets no guide tools.
func TestAWakeTurnIsOnlyForTheGuideAuthorsOwnGuide(t *testing.T) {
	T := wakeScribe(t)
	other := agenthost.Agent{ID: "app-scribe-curator", AllowedTools: []string{"web_search"}}
	if tools := T.wakeTurn(context.Background(), agenthost.AppTurn{User: "u", AppContext: "g1", Agent: &other}); len(tools) != 0 || other.OrchestratorPrompt != "" {
		t.Errorf("another agent of Scribe's was given the guide's turn: %v %q", toolNames(tools), other.OrchestratorPrompt)
	}
	gone := agenthost.Agent{ID: guideAgentID, AllowedTools: []string{"web_search"}}
	if tools := T.wakeTurn(context.Background(), agenthost.AppTurn{User: "u", AppContext: "no-such-guide", Agent: &gone}); len(tools) != 0 {
		t.Errorf("a guide that is gone still gave the wake its tools: %v", toolNames(tools))
	}
}

// Scribe registers its turn when its routes come up, which is when the host
// can first be asked for one.
func TestScribeRegistersItsWakeTurnAtStartup(t *testing.T) {
	src, err := os.ReadFile("scribe.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	i := strings.Index(s, "func (T *Scribe) Routes() {")
	if i < 0 {
		t.Fatal("no Routes in scribe.go")
	}
	body := s[i:]
	if j := strings.Index(body, "\n}\n"); j > 0 {
		body = body[:j]
	}
	if !strings.Contains(body, "T.registerWakeTurn()") {
		t.Error("Scribe's Routes does not register its wake turn")
	}
}

// A wake has no person's send behind it, so it is never an administrator's,
// even an admin's: by the name alone an admin's Guide Author woke with edit
// tools on a guide only shared with them (0.9.1344).
func TestAWakeTurnIsNeverAnAdministrators(t *testing.T) {
	T := wakeScribe(t)
	auth := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prevAuth })
	AuthSetUser(auth, "root", "pw", true)
	SetSharedOwner(T.DB, sharedGuidesIndex, "g1", "u", true)
	a := agenthost.Agent{ID: guideAgentID, AllowedTools: []string{"web_search"}}
	tools := T.wakeTurn(context.Background(), agenthost.AppTurn{User: "root", AppContext: "g1", Agent: &a, Publisher: &agenthost.Publisher{}})
	names := toolNames(tools)
	if len(names) == 0 {
		t.Fatal("an admin's wake on a guide shared with everyone got no guide tools at all, so the check below proves nothing")
	}
	for _, edit := range []string{"add_section", "edit_section"} {
		if names[edit] {
			t.Errorf("an admin's wake on a guide only shared with them can %s: %v", edit, names)
		}
	}
}
