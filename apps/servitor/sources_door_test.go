package servitor

// An agent reaches one of its owner's systems by having it among its Sources,
// chosen on its own page. Servitor's connect screen writes there too, and the
// connections made before this move there once.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// fakeSources stands in for the agent runtime's hooks: owner/agent -> refs.
func fakeSources(t *testing.T) map[string][]ReferenceSelection {
	t.Helper()
	store := map[string][]ReferenceSelection{}
	prevFor, prevSet := AgentSourcesFor, SetAgentSource
	AgentSourcesFor = func(owner, agentID string) []ReferenceSelection { return store[owner+"/"+agentID] }
	SetAgentSource = func(owner, agentID string, sel ReferenceSelection, on bool) error {
		k := owner + "/" + agentID
		kept := []ReferenceSelection{}
		for _, s := range store[k] {
			if s != sel {
				kept = append(kept, s)
			}
		}
		if on {
			kept = append(kept, sel)
		}
		store[k] = kept
		return nil
	}
	t.Cleanup(func() { AgentSourcesFor, SetAgentSource = prevFor, prevSet })
	return store
}

func sourcesApp(t *testing.T) (*Servitor, Database) {
	t.Helper()
	app := &Servitor{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	prev := servitorRef
	servitorRef = app
	t.Cleanup(func() { servitorRef = prev })
	udb := UserDB(app.DB, "alice")
	udb.Set(applianceTable, "lab-box", Appliance{ID: "lab-box", Name: "Lab Box", Type: "ssh", Owner: "alice"})
	return app, udb
}

func TestASystemReachesAnAgentThroughItsSources(t *testing.T) {
	store := fakeSources(t)
	_, udb := sourcesApp(t)

	// A grant alone no longer connects.
	SaveCommandGrant(udb, "wren", "lab-box", nil)
	if applianceEnabledForAgent(udb, "alice", "wren", "lab-box") {
		t.Error("a grant with no Source reached the agent")
	}
	if tools := applianceToolProvider(nil, "alice", "wren"); len(tools) != 0 {
		t.Errorf("tools offered without a Source: %d", len(tools))
	}
	DeleteCommandGrant(udb, "wren", "lab-box")

	// The Source does, under the owner's own auto-run settings: no grant is
	// written for it.
	store["alice/wren"] = []ReferenceSelection{{Kind: "system", ItemID: "lab-box"}}
	if !applianceEnabledForAgent(udb, "alice", "wren", "lab-box") {
		t.Fatal("a Source did not reach the agent")
	}
	if tools := applianceToolProvider(nil, "alice", "wren"); len(tools) == 0 {
		t.Error("no tools offered for a system in the agent's Sources")
	}
	if g, ok := loadCommandGrant(udb, "wren", "lab-box"); ok {
		t.Errorf("a Source wrote a grant: %+v", g)
	}
	if _, scope := ResolveCommandGrant(udb, "wren", "lab-box"); scope != ScopeUserDefault {
		t.Errorf("a Source should run under the owner's own settings, resolved via %q", scope)
	}
}

// The empty grants connecting used to write are removed once, after the move
// to Sources has read them; a grant with categories is an override and stays.
func TestEmptyGrantsAreRemovedOnceAfterTheMove(t *testing.T) {
	store := fakeSources(t)
	app, udb := sourcesApp(t)
	SaveCommandGrant(udb, "wren", "lab-box", nil)
	SaveCommandGrant(udb, "kite", "lab-box", []string{string(AllRiskCategories[0])})
	prevAuth := AuthDB
	auth := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(auth, "alice", "pw", false)
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prevAuth })

	app.moveGrantsToSources()
	if got := store["alice/wren"]; len(got) != 1 {
		t.Fatalf("the connection was not moved to Sources first: %+v", got)
	}
	if _, ok := loadCommandGrant(udb, "wren", "lab-box"); ok {
		t.Error("the empty grant is still there")
	}
	if g, ok := loadCommandGrant(udb, "kite", "lab-box"); !ok || len(g.Categories) != 1 {
		t.Errorf("a grant with categories was removed: %+v ok=%v", g, ok)
	}
	// Once: an empty grant written later on purpose (without the Sources
	// hook) is not swept on the next start.
	SaveCommandGrant(udb, "wren", "lab-box", nil)
	app.moveGrantsToSources()
	if _, ok := loadCommandGrant(udb, "wren", "lab-box"); !ok {
		t.Error("the cleanup ran again")
	}
}

func TestConnectingFromServitorEditsTheAgentsSources(t *testing.T) {
	store := fakeSources(t)
	app, udb := sourcesApp(t)
	SaveCommandGrant(udb, "wren", "lab-box", nil)
	prevAuth := AuthDB
	auth := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(auth, "alice", "pw", false)
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prevAuth })

	// Connections made before move to Sources, once.
	app.moveGrantsToSources()
	if got := store["alice/wren"]; len(got) != 1 || got[0].ItemID != "lab-box" {
		t.Fatalf("the old connection is not a Source: %+v", got)
	}
	store["alice/wren"] = nil // the owner removes it
	app.moveGrantsToSources()
	if len(store["alice/wren"]) != 0 {
		t.Error("a removed Source was put back on the next start")
	}
}

// A system shared by name or with a team reaches that person; nobody else.
func TestASystemCanBeSharedWithPeopleAndTeams(t *testing.T) {
	prevAuth := AuthDB
	auth := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prevAuth })
	SaveAppGroup(auth, AppGroup{ID: "g-ops", Name: "Ops", Shareable: true})
	t.Cleanup(func() { DeleteAppGroup(auth, "g-ops") })
	auth.Set(AuthTable, "user:alice", AuthUser{Username: "alice", Groups: []string{"g-ops"}})
	auth.Set(AuthTable, "user:bob", AuthUser{Username: "bob"})
	auth.Set(AuthTable, "user:carol", AuthUser{Username: "carol", Groups: []string{"g-ops"}})
	auth.Set(AuthTable, "user:dana", AuthUser{Username: "dana"})

	app, udb := sourcesApp(t)
	a := Appliance{ID: "lab-box", Name: "Lab Box", Type: "ssh", Owner: "alice", AllowedUsers: cleanSystemRecipients([]string{" bob ", "alice", "group:g-ops", "bob"}, "alice")}
	if strings.Join(a.AllowedUsers, ",") != "bob,group:g-ops" {
		t.Fatalf("recipients = %v", a.AllowedUsers)
	}
	udb.Set(applianceTable, a.ID, a)
	app.indexNamedShares("alice", a.ID, a.AllowedUsers)

	for user, want := range map[string]bool{"bob": true, "carol": true, "dana": false} {
		if _, ok := app.systemsSharedWith(user)["lab-box"]; ok != want {
			t.Errorf("%s reaches it = %v, want %v", user, ok, want)
		}
		if _, owner, _, ok := app.resolveAppliance(user, UserDB(app.DB, user), "lab-box"); ok != want || (ok && owner != "alice") {
			t.Errorf("%s resolves it = %v (owner %q), want %v", user, ok, owner, want)
		}
	}
	found := false
	for _, it := range (servitorSource{app: app}).List("carol") {
		if it.ID == "lab-box" {
			found = true
		}
	}
	if !found {
		t.Error("a teammate cannot pick it as a Source")
	}
	// Taken back: gone.
	app.indexNamedShares("alice", a.ID, nil)
	if _, ok := app.systemsSharedWith("bob")["lab-box"]; ok {
		t.Error("an unshared system still reaches bob")
	}
}

// One way to ask each system: one in the agent's Sources is asked through its
// own investigate_<system>, so ask_system is offered only for a member reached
// through a workspace. And a system marked tools-only gives no open-question
// route as a Source either.
func TestEachSystemHasOneWayToAsk(t *testing.T) {
	store := fakeSources(t)
	app, udb := sourcesApp(t)
	udb.Set(applianceTable, "estate", Appliance{ID: "estate", Name: "Estate", Type: "workspace", Owner: "alice", Members: []string{"db-box"}})
	udb.Set(applianceTable, "db-box", Appliance{ID: "db-box", Name: "DB Box", Type: "ssh", Owner: "alice"})
	udb.Set(applianceTable, "logs", Appliance{ID: "logs", Name: "Logs", Type: "command", Owner: "alice", ToolsOnly: true})

	names := func() map[string]bool {
		out := map[string]bool{}
		for _, d := range applianceToolProvider(nil, "alice", "wren") {
			out[d.Tool.Name] = true
		}
		return out
	}
	store["alice/wren"] = []ReferenceSelection{{Kind: "system", ItemID: "lab-box"}}
	if got := names(); got["ask_system"] || !got["request_capability"] {
		t.Errorf("a system in Sources should be asked through its own tool, not ask_system: %v", got)
	}
	store["alice/wren"] = append(store["alice/wren"], ReferenceSelection{Kind: "system", ItemID: "estate"})
	if got := names(); !got["ask_system"] {
		t.Errorf("a workspace member has no other way to be asked, so ask_system should be offered: %v", got)
	}

	tools := func(id string) map[string]bool {
		out := map[string]bool{}
		for _, d := range (servitorSource{app: app}).ItemToolsWithSession(nil, "alice", id) {
			out[d.Tool.Name] = true
		}
		return out
	}
	if got := tools("lab-box"); !got["investigate_lab_box"] {
		t.Errorf("a system Source should carry its investigate tool: %v", got)
	}
	if got := tools("logs"); got["investigate_logs"] || !got["get_logs_facts"] {
		t.Errorf("a tools-only Source should keep its recorded knowledge and no investigate tool: %v", got)
	}
	// "Check servitor" has to mean something to the agent, and the tools are
	// all it sees of the app.
	for _, d := range (servitorSource{app: app}).ItemToolsWithSession(nil, "alice", "lab-box") {
		if !strings.Contains(d.Tool.Description, "Servitor system") {
			t.Errorf("%s does not say it is a Servitor system: %s", d.Tool.Name, d.Tool.Description)
		}
		// And "check" means a health pass on every system, said where the
		// agent would run it.
		if d.Tool.Name == "investigate_lab_box" && !strings.Contains(d.Tool.Description, "health pass over EVERY Servitor system") {
			t.Errorf("the investigate tool does not say what checking Servitor means: %s", d.Tool.Description)
		}
		if d.Tool.Name == "investigate_lab_box" && !strings.Contains(d.Tool.Description, lookupHandBackNote) {
			t.Errorf("the investigate tool does not say what a To look up list is for: %s", d.Tool.Description)
		}
	}
}

// Adding an agent from a system's Access dialog adds the Source and nothing
// else: no grant, so the agent runs under the owner's own settings.
func TestAddingAnAgentFromServitorWritesNoGrant(t *testing.T) {
	store := fakeSources(t)
	twoUserAuth(t)
	app := &Servitor{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	udb := UserDB(app.DB, "dale")

	w := httptest.NewRecorder()
	routed(app)(w, reqAs(t, http.MethodPost, "/servitor/api/command-grants", "dale",
		`{"agent_id":"agent:wren","appliance_id":"lab-box"}`))
	if w.Code != http.StatusNoContent {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	if got := store["dale/wren"]; len(got) != 1 || got[0].ItemID != "lab-box" {
		t.Fatalf("not added to the agent's Sources: %+v", got)
	}
	if g, ok := loadCommandGrant(udb, "wren", "lab-box"); ok {
		t.Errorf("adding wrote a grant: %+v", g)
	}
	if got := grantAllowsText(CommandGrant{AgentID: "wren", ApplianceID: "lab-box", ownSettings: true}); got != "same as your own auto-run settings" {
		t.Errorf("row reads %q", got)
	}
}

// A consumer that reads sources only (a writer app) gets what is gathered
// about a live system and no way to send it a question, worded so nothing
// points it at a tool it does not have; a repository is still asked, being
// read from its ingested copy. An agent's Source is unchanged.
func TestAReadOnlyConsumerSendsNothingLive(t *testing.T) {
	app, udb := sourcesApp(t)
	udb.Set(applianceTable, "src", Appliance{ID: "src", Name: "Src", Type: "repo", Owner: "alice"})
	udb.Set(applianceTable, "estate", Appliance{ID: "estate", Name: "Estate", Type: "workspace", Owner: "alice", Members: []string{"lab-box"}})
	readOnly := &ToolSession{Username: "alice", ReadOnlySources: true}
	tools := func(sess *ToolSession, id string) []AgentToolDef {
		return (servitorSource{app: app}).ItemToolsWithSession(sess, "alice", id)
	}
	has := func(defs []AgentToolDef, prefix string) bool {
		for _, d := range defs {
			if strings.HasPrefix(d.Tool.Name, prefix) {
				return true
			}
		}
		return false
	}
	for _, id := range []string{"lab-box", "estate"} {
		got := tools(readOnly, id)
		if has(got, "investigate_") || !has(got, "search_") || !has(got, "get_") {
			t.Errorf("%s, read only: %d tools, investigate offered %v", id, len(got), has(got, "investigate_"))
		}
		for _, d := range got {
			if strings.Contains(d.Tool.Description, "investigate_") {
				t.Errorf("%s points at an investigate tool it does not have: %s", d.Tool.Name, d.Tool.Description)
			}
			if d.Tool.Name == "search_"+RefToolSlug(map[string]string{"lab-box": "Lab Box", "estate": "Estate"}[id])+"_knowledge" {
				out, _ := d.Handler(context.Background(), map[string]any{"query": "nothing recorded"})
				if strings.Contains(out, "investigate_") {
					t.Errorf("an empty search points at an investigate tool: %s", out)
				}
			}
		}
	}
	if !has(tools(readOnly, "src"), "investigate_") {
		t.Error("a repository, read from its ingested copy, cannot be asked by a read-only consumer")
	}
	if !has(tools(nil, "lab-box"), "investigate_") || !has(tools(&ToolSession{Username: "alice"}, "lab-box"), "investigate_") {
		t.Error("an agent's Source lost its investigate tool")
	}
}

// A source tool's work is rooted on the turn's context when the session has
// one, and on the call's when it does not, never on a context nothing stops.
func TestASourceToolStopsWithItsCall(t *testing.T) {
	call, cancel := context.WithCancel(context.Background())
	cancel()
	if callCtx(&ToolSession{Username: "alice"}, call).Err() == nil || callCtx(nil, call).Err() == nil {
		t.Error("a session with no context of its own ignored the call's Stop")
	}
	turn := context.WithValue(context.Background(), struct{}{}, 1)
	if callCtx(&ToolSession{Ctx: turn}, call) != turn {
		t.Error("the turn's context was not used")
	}
}
