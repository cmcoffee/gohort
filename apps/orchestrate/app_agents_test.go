package orchestrate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/apphandlers"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/snugforge/kvlite"
)

// An agent written for one of the owner's apps lives inside the app: no
// picker offers it, no agent outside the app reaches it or is told of it,
// it is no surface of its own, and what it ran reads as the app's.
func TestAnAppsOwnAgentLivesInsideTheApp(t *testing.T) {
	pinRootDB(t)
	SaveAppSpec(AppSpec{Owner: "u", Slug: "weather", Name: "Weather", RecordKey: "id"})
	rec := agentRecordFromArgs(map[string]any{"name": "Forecaster", "owning_app": "Weather"})
	if rec.OwningApp != "weather" {
		t.Fatalf("owning_app = %q, want the slug", rec.OwningApp)
	}
	rec.ID, rec.Owner = "a1", "u"
	if isAppAgent(rec.ID) {
		t.Fatal("an app's own agent crossed the framework app-agent boundary")
	}
	plain := AgentRecord{ID: "a2", Name: "Helper", Owner: "u"}
	sibling := AgentRecord{ID: "a3", Name: "Sky", Owner: "u", OwningApp: "weather"}
	other := AgentRecord{ID: "a4", Name: "Tides", Owner: "u", OwningApp: "almanac"}
	picked := pickerAgents([]AgentRecord{rec, plain, sibling})
	if len(picked) != 1 || picked[0].ID != "a2" {
		t.Fatalf("the picker offers %v, want only the person's own agent", picked)
	}
	if dispatchReachable(plain, rec) || dispatchReachable(other, rec) {
		t.Error("an agent outside the app reaches the app's agent")
	}
	if !dispatchReachable(sibling, rec) {
		t.Error("an agent of the same app cannot reach its sibling")
	}
	if agentSurfaceEligible(rec) || reachableThrough(rec, "u", func(string) bool { return true }) {
		t.Error("an app's agent is a surface of its own, or reached by a key")
	}
	if !agentSurfaceEligible(plain) {
		t.Error("an ordinary agent lost its surface")
	}
}

// What an app's agent ran and cost reads in Fleet as the app's, by its name.
func TestAnAppsAgentRunsReadAsTheApps(t *testing.T) {
	pinRootDB(t)
	SaveAppSpec(AppSpec{Owner: "u", Slug: "weather", Name: "Weather", RecordKey: "id"})
	db := &DBase{Store: kvlite.MemStore()}
	udb := UserDB(db, "u")
	if _, err := saveAgent(udb, AgentRecord{ID: "a1", Name: "Forecaster", Owner: "u", OwningApp: "weather", OrchestratorPrompt: "p", appEdit: "Builder"}); err != nil {
		t.Fatal(err)
	}
	if _, err := saveAgent(udb, AgentRecord{ID: "a2", Name: "Helper", Owner: "u", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	names := agentNames(udb, "u")
	if names["a1"] != "Weather (app)" || names["a2"] != "Helper" {
		t.Fatalf("names = %v", names)
	}
}

// Deleting an app deletes what it owns (docs/design/app-history.md, decision
// 9): its agent and pipeline go with it; an agent not the app's stays; and
// an agent of the app something outside it still uses is kept, and said.
func TestDeletingAnAppDeletesWhatItOwns(t *testing.T) {
	pinRootDB(t)
	prevHost := agenthost.Get()
	o := &OrchestrateApp{}
	o.DB = &DBase{Store: kvlite.MemStore()}
	agenthost.Register(o)
	t.Cleanup(func() { agenthost.Register(prevHost) })
	db := UserDB(o.DB, "u")
	turn := &chatTurn{user: "u", udb: db, session: &ChatSession{ID: "s1"}}
	SaveAppSpec(AppSpec{Owner: "u", Slug: "weather", Name: "Weather", RecordKey: "id"})
	SaveAppSpec(AppSpec{Owner: "u", Slug: "almanac", Name: "Almanac", RecordKey: "id", AgentID: "a3"})
	for _, a := range []AgentRecord{
		{ID: "a1", Name: "Forecaster", Owner: "u", OwningApp: "weather", OrchestratorPrompt: "Forecast.", appEdit: "Builder"},
		{ID: "a2", Name: "Helper", Owner: "u", OrchestratorPrompt: "Help."},
		{ID: "a3", Name: "Sky", Owner: "u", OwningApp: "weather", OrchestratorPrompt: "Look up.", appEdit: "Builder"},
	} {
		if _, err := saveAgent(db, a); err != nil {
			t.Fatal(err)
		}
	}
	SavePipelineDefBy(db, PipelineDef{Name: "Daily brief", Owner: "u", OwningApp: "weather"}, "create", "Builder")
	if got := AppOwnedCount("u", "weather"); got != "2 agents and 1 pipeline" {
		t.Errorf("the delete confirmation's count: %q", got)
	}
	out, err := turn.appDefDelete(map[string]any{"id": "weather"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `agent "Forecaster"`) || !strings.Contains(out, `pipeline "Daily brief"`) || !strings.Contains(out, `agent "Sky" (app "Almanac" uses it)`) || strings.Contains(out, "Helper") {
		t.Fatalf("delete said: %s", out)
	}
	if _, ok := loadAgent(db, "a1"); ok {
		t.Error("the app's agent stayed after the app was deleted")
	}
	for _, id := range []string{"a2", "a3"} {
		if _, ok := loadAgent(db, id); !ok {
			t.Errorf("agent %s was deleted with an app it was not only the app's", id)
		}
	}
	if len(ListPipelineDefs(db, "u")) != 0 {
		t.Error("the app's pipeline stayed after the app was deleted")
	}
}

// An app's own pipeline and machine are run from inside the app alone: an
// agent of the app may, an agent outside it may not, and neither is in the
// person's lists or offered as a machine's child step outside the app.
func TestAnAppsPipelinesAndMachinesLiveInsideTheApp(t *testing.T) {
	inApp := AgentRecord{ID: "a1", Owner: "u", OwningApp: "weather"}
	outside := AgentRecord{ID: "a2", Owner: "u"}
	pipe := PipelineDef{ID: "p1", Name: "Brief", Owner: "u", OwningApp: "weather"}
	mach := MachineDef{ID: "m1", Name: "Rounds", Owner: "u", OwningApp: "weather", Unattended: true}
	mine := PipelineDef{ID: "p2", Name: "Mine", Owner: "u"}
	for _, c := range []struct {
		who  AgentRecord
		want bool
	}{{inApp, true}, {outside, false}} {
		turn := &chatTurn{agent: c.who}
		if got := turn.pipelineDispatchAllowed(dispatchAll, pipe); got != c.want {
			t.Errorf("%s runs the app's pipeline: %v, want %v", c.who.ID, got, c.want)
		}
		if got := turn.machineDispatchAllowed(dispatchAll, mach); got != c.want {
			t.Errorf("%s runs the app's machine: %v, want %v", c.who.ID, got, c.want)
		}
		if !turn.pipelineDispatchAllowed(dispatchAll, mine) {
			t.Errorf("%s cannot run a pipeline no app owns", c.who.ID)
		}
	}
	if !inAppOf(outside, "", "u") || inAppOf(AgentRecord{Owner: "v", OwningApp: "weather"}, "weather", "u") {
		t.Error("inAppOf: an unowned item, or another person's copy of the app")
	}
	db := &DBase{Store: kvlite.MemStore()}
	udb := UserDB(db, "u")
	if _, err := SaveMachineDefBy(udb, mach, "create", "Builder"); err != nil {
		t.Fatal(err)
	}
	offered := func(self MachineDef) bool {
		for _, o := range childMachineOptions(udb, "u", self) {
			if o.Value == "Rounds" {
				return true
			}
		}
		return false
	}
	if offered(MachineDef{ID: "m9", Owner: "u"}) {
		t.Error("the app's machine is offered as a child step of the person's own")
	}
	if !offered(MachineDef{ID: "m8", Owner: "u", OwningApp: "weather"}) {
		t.Error("the app's machine is not offered to another machine of the app")
	}
	if adminMarked("Brief", "u", "") != "Brief" || !strings.Contains(adminMarked("Brief", "u", "weather"), "part of weather") {
		t.Error("the administrator's mark")
	}
}

// The agent host says which app an agent is part of, by its id or its name,
// and "" for the person's own agent or one not found.
func TestTheHostSaysWhichAppAnAgentIsPartOf(t *testing.T) {
	pinRootDB(t)
	SaveAppSpec(AppSpec{Owner: "u", Slug: "weather", Name: "Weather", RecordKey: "id"})
	T := &OrchestrateApp{AppCore: AppCore{DB: &DBase{Store: kvlite.MemStore()}}}
	udb := UserDB(T.DB, "u")
	if _, err := saveAgent(udb, AgentRecord{ID: "a1", Name: "Forecaster", Owner: "u", OwningApp: "weather", OrchestratorPrompt: "p", appEdit: "Builder"}); err != nil {
		t.Fatal(err)
	}
	if _, err := saveAgent(udb, AgentRecord{ID: "a2", Name: "Helper", Owner: "u", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"a1": "weather", "Forecaster": "weather", "a2": "", "nobody": ""} {
		if got := T.AgentOwningApp("u", id); got != want {
			t.Errorf("%q is part of %q, want %q", id, got, want)
		}
	}
}

// A run of an app's agent, pipeline or machine is listed with the running
// work under its app's name, as Fleet's records show it; anyone else's under
// its own.
func TestAnAppsRunsAreListedUnderTheApp(t *testing.T) {
	turn, _ := copyTestTurn(t)
	copyTestApp(t, turn, nil)
	if got := runAgentLabel(AgentRecord{Owner: "u", Name: "Clerk", OwningApp: "desk"}); got != "Desk (app)" {
		t.Errorf("an app's agent's run is listed as %q", got)
	}
	if got := runAgentLabel(AgentRecord{Owner: "u", Name: "Clerk"}); got != "Clerk" {
		t.Errorf("a person's agent's run is listed as %q", got)
	}
	if got := pipelineRunLabel(turn, PipelineDef{Owner: "u", Name: "Brief", OwningApp: "desk"}); got != "Desk (app)" {
		t.Errorf("an app's pipeline's run is listed as %q", got)
	}
	if got := machineRunLabel(turn, MachineDef{Owner: "u", Name: "Loop", OwningApp: "desk"}); got != "Desk (app)" {
		t.Errorf("an app's machine's run is listed as %q", got)
	}
}

// askAppFake is an app's handler as the ask_app tests see it: what it was
// asked, and a project it refuses before running.
type askAppFake struct {
	asked []apphandlers.Ask
	open  bool
}

func registerAskAppFake(t *testing.T) *askAppFake {
	t.Helper()
	f := &askAppFake{open: true}
	if !apphandlers.Register(apphandlers.Handler{
		Name:        "test-forge-app",
		Title:       "Test app",
		Description: "Changes one of your projects.",
		Params:      []apphandlers.Param{{Name: "project", Description: "The project.", Required: true}},
		Reachable:   func(string) bool { return f.open },
		Preflight: func(a apphandlers.Ask) error {
			if p := a.Args["project"]; p != "" && p != "site" {
				return fmt.Errorf("no project %q you can open; yours: site", a.Args["project"])
			}
			return nil
		},
		Ask: func(_ context.Context, a apphandlers.Ask, status func(string)) (string, error) {
			status("editing")
			f.asked = append(f.asked, a)
			return "Changed index.html.", nil
		},
	}) {
		t.Fatal("the test handler did not register")
	}
	return f
}

// An agent reached Anvil from nowhere inside gohort, so asked to change code
// it said there was no coding agent. ask_app hands the work to the app's own
// handler, as the MCP server does, for an agent the owner ticked the app for,
// on the owner's own turns only.
func TestAnAgentHandsWorkToAnAppItWasGiven(t *testing.T) {
	f := registerAskAppFake(t)
	wren := AgentRecord{ID: "a1", Name: "Wren", AskApps: []string{"test-forge-app"}}
	turn := &chatTurn{user: "alice", agent: wren}
	def, ok := turn.askAppToolDef()
	if !ok {
		t.Fatal("ask_app is not offered to an agent given an app")
	}
	if !strings.Contains(def.Tool.Description, "test-forge-app: Changes one of your projects.") || def.Tool.Parameters["project"].Type == "" {
		t.Errorf("the tool does not describe the app and its params:\n%s", def.Tool.Description)
	}
	call := func(args map[string]any) (string, error) { return def.Handler(context.Background(), args) }

	out, err := call(map[string]any{"app": "test-forge-app", "project": "site", "request": "Fix the title."})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Changed index.html.") {
		t.Errorf("the app's reply is not handed back: %q", out)
	}
	if len(f.asked) != 1 {
		t.Fatalf("the app was asked %d times", len(f.asked))
	}
	a := f.asked[0]
	if a.User != "alice" || a.Request != "Fix the title." || a.Args["project"] != "site" || a.Thread != "agent-a1" || !strings.Contains(a.Caller, "Wren") {
		t.Errorf("the app was asked %+v", a)
	}

	for name, args := range map[string]map[string]any{
		"no project":              {"app": "test-forge-app", "request": "x"},
		"a project not there":     {"app": "test-forge-app", "project": "nope", "request": "x"},
		"no request":              {"app": "test-forge-app", "project": "site"},
		"an app it was not given": {"app": "other", "project": "site", "request": "x"},
	} {
		if _, err := call(args); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if len(f.asked) != 1 {
		t.Errorf("a refused ask reached the app: asked %d times", len(f.asked))
	}

	refused := map[string]*chatTurn{
		"an agent given another app":         {user: "alice", agent: AgentRecord{ID: "a3", Name: "Third", AskApps: []string{"some-other-app"}}},
		"an agent given no app":              {user: "alice", agent: AgentRecord{ID: "a2", Name: "Other"}},
		"someone messaging it on a channel":  {user: "alice", agent: wren, requesterChannel: "imessage"},
		"someone it was shared with":         {user: "bob", ownerUser: "alice", agent: wren},
		"a run remembering for someone else": {user: "alice", memUser: "bob", agent: wren},
	}
	for name, tt := range refused {
		if _, ok := tt.askAppToolDef(); ok {
			t.Errorf("ask_app is offered to %s", name)
		}
		if _, _, err := tt.askAppGate(map[string]any{"app": "test-forge-app", "project": "site", "request": "x"}); err == nil {
			t.Errorf("ask_app ran for %s", name)
		}
	}
	// The owner's own message on a channel is the owner's turn.
	owner := &chatTurn{user: "alice", agent: wren, requesterChannel: "imessage", requesterOwnerHandle: true}
	if _, ok := owner.askAppToolDef(); !ok {
		t.Error("ask_app is not offered on the owner's own channel message")
	}
	// An app the person may not use is not offered, ticked or not.
	f.open = false
	if _, ok := turn.askAppToolDef(); ok {
		t.Error("ask_app offers an app the person may not use")
	}
}

// Which apps an agent may hand work to is the owner's grant: the Delegation
// tab's PATCH sets it (names no app registered here are dropped), a
// whole-record save neither grants nor takes it, and an import clears it.
func TestTheAppsAnAgentMayAskAreSetOnlyOnPurpose(t *testing.T) {
	registerAskAppFake(t)
	f := newSightFixture(t)
	patch := func(a AgentRecord, body map[string]any) error {
		r := httptest.NewRequest("PATCH", "/api/agents/"+a.ID, nil)
		_, err := f.app.patchAgent(&jsonapi.Call{R: r, User: "alice", UDB: f.udb}, body, a.ID)
		return err
	}
	if err := patch(f.conductor, map[string]any{"ask_apps": []any{"test-forge-app", "no-such-app"}}); err != nil {
		t.Fatal(err)
	}
	if a, _ := loadAgent(f.udb, f.conductor.ID); !slices.Equal(a.AskApps, []string{"test-forge-app"}) {
		t.Fatalf("ask_apps is %v", a.AskApps)
	}
	cur, _ := loadAgent(f.udb, f.conductor.ID)
	cur.AskApps = nil
	raw, _ := json.Marshal(cur)
	r := httptest.NewRequest("POST", "/api/agents", nil)
	if _, err := f.app.agentSave(&jsonapi.Call{R: r, User: "alice", UDB: f.udb}, raw); err != nil {
		t.Fatal(err)
	}
	if a, _ := loadAgent(f.udb, f.conductor.ID); len(a.AskApps) != 1 {
		t.Error("a whole-record save took the app away")
	}
	poster, _ := loadAgent(f.udb, f.poster.ID)
	poster.AskApps = []string{"test-forge-app"}
	raw, _ = json.Marshal(poster)
	if _, err := f.app.agentSave(&jsonapi.Call{R: r, User: "alice", UDB: f.udb}, raw); err != nil {
		t.Fatal(err)
	}
	if a, _ := loadAgent(f.udb, f.poster.ID); len(a.AskApps) != 0 {
		t.Error("a whole-record save gave an agent an app")
	}
	raw, _ = json.Marshal(AgentRecord{Name: "Brand new", OrchestratorPrompt: "p", AskApps: []string{"test-forge-app"}})
	created, err := f.app.agentSave(&jsonapi.Call{R: r, User: "alice", UDB: f.udb}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := created.(AgentRecord); !ok {
		t.Fatalf("a create returned %T", created)
	} else if stored, _ := loadAgent(f.udb, a.ID); len(stored.AskApps) != 0 {
		t.Error("a new agent was created able to ask an app")
	}
	imported := AgentRecord{Name: "From elsewhere", AskApps: []string{"test-forge-app"}}
	makeImportedAgentInert(&imported)
	if len(imported.AskApps) != 0 {
		t.Error("an import arrives able to ask an app")
	}
}

// fakeCodeWriter stands in for the CodeWriter app's hooks: snippets by person
// and id.
type fakeCodeWriter struct {
	saved map[string]map[string][3]string // person -> id -> name, lang, code
	n     int
}

func (f *fakeCodeWriter) save(user, id, name, lang, code string) (string, string, error) {
	if id == "" {
		f.n++
		id = fmt.Sprintf("s%d", f.n)
		if f.saved[user] == nil {
			f.saved[user] = map[string][3]string{}
		}
		f.saved[user][id] = [3]string{name, lang, code}
		return id, name, nil
	}
	rec, ok := f.saved[user][id]
	if !ok {
		return "", "", fmt.Errorf("no snippet %q", id)
	}
	if name != "" {
		rec[0] = name
	}
	if lang != "" {
		rec[1] = lang
	}
	rec[2] = code
	f.saved[user][id] = rec
	return id, rec[0], nil
}

func installFakeCodeWriter(t *testing.T) *fakeCodeWriter {
	t.Helper()
	f := &fakeCodeWriter{saved: map[string]map[string][3]string{}}
	old := SaveSnippetFunc
	t.Cleanup(func() { SaveSnippetFunc = old })
	SaveSnippetFunc = f.save
	return f
}

// An agent saves a script into the library of the person on the turn, gets the
// link that opens it, and saves a fix as the same snippet's new version.
func TestSaveToCodeWriterKeepsTheScriptForThePersonOnTheTurn(t *testing.T) {
	f := installFakeCodeWriter(t)
	wren := AgentRecord{ID: "a1", Name: "Wren"}
	// A teammate chatting with a shared agent: it goes into their library.
	turn := &chatTurn{user: "bob", ownerUser: "alice", agent: wren}
	def, ok := turn.saveToCodeWriterToolDef()
	if !ok {
		t.Fatal("save_to_codewriter is not offered on a shared agent's turn")
	}
	if def.Tool.Name != saveToCodeWriterTool {
		t.Fatalf("tool is named %q", def.Tool.Name)
	}
	out, err := def.Handler(context.Background(), map[string]any{"name": "disk report", "lang": "bash", "code": "df -h\n"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.saved["bob"]["s1"]; !ok || len(f.saved["alice"]) != 0 {
		t.Fatalf("saved into the wrong library: %v", f.saved)
	}
	if !strings.Contains(out, "/codewriter/?snippet=s1") {
		t.Errorf("no link to open it: %s", out)
	}

	out, err = def.Handler(context.Background(), map[string]any{"id": "s1", "code": "df -h /\n"})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.saved["bob"]["s1"]; got != [3]string{"disk report", "bash", "df -h /\n"} || len(f.saved["bob"]) != 1 {
		t.Errorf("the fix is not the same snippet's new version: %v", f.saved["bob"])
	}
	if !strings.Contains(out, `"disk report"`) || !strings.Contains(out, "/codewriter/?snippet=s1") {
		t.Errorf("update reply: %s", out)
	}

	if _, err := def.Handler(context.Background(), map[string]any{"code": "x"}); err == nil {
		t.Error("a new snippet with no name was saved")
	}
	if _, err := def.Handler(context.Background(), map[string]any{"name": "n", "code": "  "}); err == nil {
		t.Error("an empty script was saved")
	}
	if _, err := def.Handler(context.Background(), map[string]any{"id": "nope", "code": "x"}); err == nil {
		t.Error("an update of a snippet the person does not have succeeded")
	}
}

// Not offered where nobody here would find what it saved.
func TestSaveToCodeWriterIsWithheldWhereNobodyHasALibrary(t *testing.T) {
	installFakeCodeWriter(t)
	wren := AgentRecord{ID: "a1", Name: "Wren"}
	refused := map[string]*chatTurn{
		"someone outside gohort":             {user: agenthost.OutsideScope("v1", "pat"), agent: wren},
		"someone messaging it on a channel":  {user: "alice", agent: wren, requesterChannel: "imessage"},
		"a run remembering for someone else": {user: "alice", memUser: "bob", agent: wren},
		"work a non-owner started":           {user: "alice", agent: wren, ctx: withNonOwnerRequester(context.Background())},
	}
	for name, tt := range refused {
		if _, ok := tt.saveToCodeWriterToolDef(); ok {
			t.Errorf("save_to_codewriter is offered to %s", name)
		}
	}
	owner := &chatTurn{user: "alice", agent: wren, requesterChannel: "imessage", requesterOwnerHandle: true}
	if _, ok := owner.saveToCodeWriterToolDef(); !ok {
		t.Error("not offered on the owner's own channel message")
	}
	SaveSnippetFunc = nil
	if _, ok := owner.saveToCodeWriterToolDef(); ok {
		t.Error("offered with no CodeWriter app to save into")
	}
}

// Offered only to someone who may open CodeWriter, and to nobody, an
// administrator included, while it is switched off on this instance.
func TestSaveToCodeWriterFollowsWhoOpensCodeWriter(t *testing.T) {
	installFakeCodeWriter(t)
	adb := &DBase{Store: kvlite.MemStore()}
	adb.Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	adb.Set(AuthTable, "user:carol", AuthUser{Username: "carol", Apps: []string{"/orchestrate"}})
	adb.Set(AuthTable, "user:dave", AuthUser{Username: "dave", Apps: []string{"/orchestrate", codeWriterPath}})
	prev := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prev })
	wren := AgentRecord{ID: "a1", Name: "Wren"}
	offered := func(user string) bool {
		_, ok := (&chatTurn{user: user, agent: wren}).saveToCodeWriterToolDef()
		return ok
	}
	if !offered("root") || !offered("dave") {
		t.Error("not offered to someone who opens CodeWriter")
	}
	if offered("carol") {
		t.Error("offered to someone not given CodeWriter")
	}
	if err := SetAppEnabled(adb, codeWriterPath, false); err != nil {
		t.Fatal(err)
	}
	if offered("root") || offered("dave") {
		t.Error("offered while CodeWriter is switched off")
	}
}

// An app is asked as an admin only when the owner's own send proved them
// one, from an address on admin_allowed_ips, as the admin pages require. A
// schedule, wake or dispatch has no such send behind it, and an admin's
// browser off the list is not proof: both ask as the owner without admin
// rights (0.9.1342).
func TestAnAppIsAskedAsAnAdminOnlyWhenTheSendProvedIt(t *testing.T) {
	registerAskAppFake(t)
	auth := &DBase{Store: kvlite.MemStore()}
	prevAuth, prevList := AuthDB, netgate.LoadAdminAllowedIPsFunc
	AuthDB = func() Database { return auth }
	netgate.LoadAdminAllowedIPsFunc = func() string { return "10.0.0.0/8" }
	t.Cleanup(func() { AuthDB, netgate.LoadAdminAllowedIPsFunc = prevAuth, prevList })
	AuthSetUser(auth, "alice", "pw", true)
	AuthSetUser(auth, "bob", "pw", false)
	proved := func(user, signedIn, addr string) bool {
		r := httptest.NewRequest("POST", "/api/send", nil)
		r.RemoteAddr = addr + ":5000"
		if signedIn != "" {
			r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(auth, signedIn)})
		}
		return (&sendRun{r: r, user: user}).adminProved()
	}
	for _, c := range []struct {
		name, user, signedIn, addr string
		want                       bool
	}{
		{"an admin's own send from a listed address", "alice", "alice", "10.1.2.3", true},
		{"an admin's own send from an address off the list", "alice", "alice", "192.168.1.5", false},
		{"a send with nobody signed in (a schedule, a wake)", "alice", "", "10.1.2.3", false},
		{"someone else's send on the admin's turn", "alice", "bob", "10.1.2.3", false},
		{"a non-admin's own send", "bob", "bob", "10.1.2.3", false},
	} {
		if got := proved(c.user, c.signedIn, c.addr); got != c.want {
			t.Errorf("%s: proved %v", c.name, got)
		}
	}

	// The send gives the turn what it proved, and the turn gives the app
	// that and nothing else: alice is an admin, but a turn her send did not
	// prove asks without admin rights.
	wren := AgentRecord{ID: "a1", Name: "Wren", AskApps: []string{"test-forge-app"}}
	args := map[string]any{"app": "test-forge-app", "project": "site", "request": "x"}
	for _, addr := range []string{"10.1.2.3", "192.168.1.5"} {
		r := httptest.NewRequest("POST", "/api/send", nil)
		r.RemoteAddr = addr + ":5000"
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(auth, "alice")})
		sr := &sendRun{T: &OrchestrateApp{}, r: r, user: "alice", agent: wren, udb: &DBase{Store: kvlite.MemStore()}, ctx: context.Background()}
		sr.buildTurn()
		want := addr == "10.1.2.3"
		if sr.turn == nil || !sr.turn.attended || sr.turn.adminProved != want {
			t.Fatalf("a send from %s: the built turn is not attended, or proved=%v", addr, sr.turn != nil && sr.turn.adminProved)
		}
		if _, ask, err := sr.turn.askAppGate(args); err != nil || ask.Admin != want {
			t.Errorf("a send from %s: the app is asked with admin %v (%v)", addr, ask.Admin, err)
		}
	}
	unattended := &chatTurn{user: "alice", agent: wren}
	if _, ask, err := unattended.askAppGate(args); err != nil || ask.Admin {
		t.Errorf("a turn nobody sent asks the app with admin %v (%v)", ask.Admin, err)
	}
}
