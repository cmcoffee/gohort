package orchestrate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/apptools"
	"github.com/cmcoffee/snugforge/kvlite"
)

// An app's export carries what it owns inside the app, and an import makes
// it the importer's app's own: its agent bound by name to the importer's copy
// of it, its tools in the importer's app's space, its collections' blueprints
// as the importer's app's collections. Nothing it owns rides beside it as a
// dependency, and the app lands switched off.
func TestAnAppsExportCarriesWhatItOwns(t *testing.T) {
	turn, udb := copyTestTurn(t)
	copyTestApp(t, turn, nil)
	clerk, err := saveAgent(udb, AgentRecord{Owner: "u", Name: "Clerk", OrchestratorPrompt: "Help at the desk.", AllowedTools: []string{"web_search"}, OwningApp: "desk", appEdit: "Builder"})
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := LoadAppSpec("u", "desk")
	spec.AgentID = clerk.ID
	SaveAppSpec(spec)
	apptools.SaveBy("u", "desk", TempTool{Name: "lookup", Description: "Look it up.", CommandTemplate: "echo hi"}, "Builder")
	SaveCollectionBy(udb, Collection{ID: "c-1", Owner: "u", Name: "Manual", Description: "The manual.", OwningApp: "desk"}, "Builder")

	bundle, err := ExportArtifactBundleAsUser(RootDB, "u", []ArtifactSel{{Type: "custom_app", Name: "desk", Owner: "u"}}, UserExportOptions{IncludeDeps: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range bundle.Artifacts {
		if a.Type == "agent" {
			t.Errorf("the app's own agent rode beside it as a dependency: %+v", a)
		}
	}
	data, _ := json.Marshal(bundle)
	if !strings.Contains(string(data), `"owned"`) {
		t.Fatalf("the export carries nothing the app owns: %s", data)
	}

	res, err := ImportArtifactBundleAsUser(RootDB, data, "v")
	if err != nil || res.Imported == 0 {
		t.Fatalf("import: %v %+v", err, res)
	}
	got, ok := LoadAppSpec("v", "desk")
	if !ok || !got.Disabled {
		t.Fatalf("the imported app: %v %+v", ok, got)
	}
	vdb := UserDB(orchestrateBaseDB, "v")
	a, ok := loadAgent(vdb, got.AgentID)
	if !ok || a.Owner != "v" || a.OwningApp != "desk" || a.Name != "Clerk" || a.OrchestratorPrompt != "Help at the desk." {
		t.Errorf("the imported app's agent: %v %+v", ok, a)
	}
	if _, ok := apptools.ByName("v", "desk", "lookup"); !ok {
		t.Error("the imported app has no tool of its own")
	}
	var manual Collection
	for _, c := range ListCollections(vdb, "v") {
		if c.Name == "Manual" {
			manual = c
		}
	}
	if manual.OwningApp != "desk" || manual.Description != "The manual." {
		t.Errorf("the imported app's collection: %+v", manual)
	}
}

// An import is its importer's own change, and its history says so at once:
// nothing waits as an agent's unfinished work, and the note the app's last
// change carried where it was exported is never what a commit here says.
func TestAnImportedAppsHistoryIsItsImportersAtOnce(t *testing.T) {
	if appGit() == "" {
		t.Skip("git is not installed")
	}
	turn, udb := copyTestTurn(t)
	copyTestApp(t, turn, nil)
	clerk, err := saveAgent(udb, AgentRecord{Owner: "u", Name: "Clerk", OrchestratorPrompt: "Help at the desk.", OwningApp: "desk", appEdit: "Builder"})
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := LoadAppSpec("u", "desk")
	spec.AgentID, spec.ChangeNote = clerk.ID, "Exporter's own last change"
	SaveAppSpec(spec)
	bundle, err := ExportArtifactBundleAsUser(RootDB, "u", []ArtifactSel{{Type: "custom_app", Name: "desk", Owner: "u"}}, UserExportOptions{IncludeDeps: true})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(bundle)
	if res, err := ImportArtifactBundleAsUser(RootDB, data, "v"); err != nil || res.Imported == 0 {
		t.Fatalf("import: %v %+v", err, res)
	}
	dir, _ := appRepoDir("v", "desk")
	if p := loadAppPending(dir); p.By != "" {
		t.Errorf("the import left saves waiting as unfinished work: %+v", p)
	}
	if st, _ := appRepoGit(dir, "status", "--porcelain"); strings.TrimSpace(st) != "" {
		t.Errorf("the import left changes out of the history: %q", st)
	}
	log, _ := appRepoGit(dir, "log", "--format=%an|%s|%b")
	if strings.Contains(log, "Exporter's own last change") {
		t.Errorf("a commit here carries the exporter's note:\n%s", log)
	}
	if !strings.Contains(log, "v|Point the app at its own agent and pipeline, as imported") {
		t.Errorf("the import's re-pointing is not the importer's commit:\n%s", log)
	}

	// The importer's next change of their own carries no stale note either.
	got, _ := LoadAppSpec("v", "desk")
	got.Disabled = false
	SaveAppSpec(got)
	if log, _ := appRepoGit(dir, "log", "-1", "--format=%s"); strings.Contains(log, "Exporter") {
		t.Errorf("the importer's own save is recorded under the exporter's note: %q", log)
	}

	// An app with nothing of its own to point at: no save of the import's
	// replaces the note, so it must not have travelled in the first place.
	copyTestApp(t, turn, map[string]any{"name": "Plain"})
	plain, _ := LoadAppSpec("u", "plain")
	plain.ChangeNote = "Exporter's own last change"
	SaveAppSpec(plain)
	bundle, _ = ExportArtifactBundleAsUser(RootDB, "u", []ArtifactSel{{Type: "custom_app", Name: "plain", Owner: "u"}}, UserExportOptions{IncludeDeps: true})
	data, _ = json.Marshal(bundle)
	if res, err := ImportArtifactBundleAsUser(RootDB, data, "v"); err != nil || res.Imported == 0 {
		t.Fatalf("import: %v %+v", err, res)
	}
	got, _ = LoadAppSpec("v", "plain")
	got.Desc = "Mine now."
	SaveAppSpec(got)
	pdir, _ := appRepoDir("v", "plain")
	if log, _ := appRepoGit(pdir, "log", "--format=%s"); strings.Contains(log, "Exporter") {
		t.Errorf("the importer's own save is recorded under the exporter's note:\n%s", log)
	}
}

// An administrator taking over a shared app (customapps takeOver) makes
// these calls in this order: what the app owns read from its owner, its
// history moved, the app saved as the new owner's bound to its own agent by
// name, the old app deleted, what it owns imported for the new owner, and
// the former owner's copies deleted. The app arrives whole and on its own:
// its agent is the new owner's, still shared, and its history goes back past
// the move; nothing of it is left with the former owner.
func TestATakenOverAppArrivesWholeWithItsHistory(t *testing.T) {
	turn, udb := copyTestTurn(t)
	copyTestApp(t, turn, nil)
	auth := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prevAuth })
	auth.Set(AuthTable, "user:v", AuthUser{Username: "v", Admin: true})
	clerk, err := saveAgent(udb, AgentRecord{Owner: "u", Name: "Clerk", OrchestratorPrompt: "Help at the desk.", OwningApp: "desk", appEdit: "Builder"})
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := LoadAppSpec("u", "desk")
	spec.AgentID, spec.Shared = clerk.ID, true
	SaveAppSpec(spec)
	hasGit := appGit() != ""

	files, agentName, pipelineName := exportAppOwned("u", "desk")
	if agentName != "Clerk" || pipelineName != "" || len(files) == 0 {
		t.Fatalf("export: %q %q %d files", agentName, pipelineName, len(files))
	}
	if err := moveAppRepo("u", "desk", "v", "desk"); err != nil {
		t.Fatal(err)
	}
	moved := spec
	moved.Owner, moved.AgentID = "v", agentName
	SaveAppSpec(moved)
	DeleteAppSpec("u", "desk")
	if err := importAppOwned("v", "desk", files, true); err != nil {
		t.Fatal(err)
	}
	if gone, kept := deleteAppOwned("u", "desk"); len(gone) != 1 || len(kept) != 0 {
		t.Errorf("the former owner's copies: gone %v kept %v", gone, kept)
	}

	got, ok := LoadAppSpec("v", "desk")
	if !ok || !got.Shared {
		t.Fatalf("the app as it arrived: %v %+v", ok, got)
	}
	a, ok := loadAgent(UserDB(orchestrateBaseDB, "v"), got.AgentID)
	if !ok || a.Owner != "v" || a.OwningApp != "desk" || a.OrchestratorPrompt != "Help at the desk." {
		t.Errorf("the app is not bound to an agent of its new owner's: %v %+v", ok, a)
	}
	for _, left := range listAgents(udb, "u") {
		if left.OwningApp == "desk" {
			t.Errorf("the former owner kept the app's agent: %+v", left)
		}
	}
	if !hasGit {
		return
	}
	if dir, _ := appRepoDir("u", "desk"); func() bool { _, err := os.Stat(dir); return err == nil }() {
		t.Error("the history stayed with the former owner too")
	}
	dir, _ := appRepoDir("v", "desk")
	log, _ := appRepoGit(dir, "log", "--format=%an")
	if !strings.Contains(log, "u\n") || !strings.Contains(log, "v\n") {
		t.Errorf("the history does not go back past the move:\n%s", log)
	}
	// A history is never moved over one already there: u's new app of the
	// same name keeps its own, and v's is left as it was.
	copyTestApp(t, turn, nil)
	if err := moveAppRepo("u", "desk", "v", "desk"); err == nil {
		t.Error("a history was moved over one already there")
	}
	if after, _ := appRepoGit(dir, "log", "--format=%an"); after != log {
		t.Errorf("the history already there was changed:\n%s", after)
	}
	if src, _ := appRepoDir("u", "desk"); func() bool { _, err := os.Stat(src); return err != nil }() {
		t.Error("the history refused the move was lost")
	}
}

// What a shared app owns, changed by an import that is not a proved
// administrator's, takes the app out of sharing: by the owner's name alone,
// any admin's change kept it shared (0.9.1346). A proved one keeps it
// shared (TestATakenOverAppArrivesWholeWithItsHistory).
func TestAnUnprovedImportOfWhatASharedAppOwnsUnsharesIt(t *testing.T) {
	turn, udb := copyTestTurn(t)
	copyTestApp(t, turn, nil)
	auth := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prevAuth })
	auth.Set(AuthTable, "user:v", AuthUser{Username: "v", Admin: true})
	clerk, err := saveAgent(udb, AgentRecord{Owner: "u", Name: "Clerk", OrchestratorPrompt: "Help at the desk.", OwningApp: "desk", appEdit: "Builder"})
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := LoadAppSpec("u", "desk")
	spec.AgentID, spec.Shared = clerk.ID, true
	SaveAppSpec(spec)
	files, agentName, _ := exportAppOwned("u", "desk")
	moved := spec
	moved.Owner, moved.AgentID = "v", agentName
	SaveAppSpec(moved)
	if err := importAppOwned("v", "desk", files, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := LoadAppSpec("v", "desk"); got.Shared {
		t.Error("an unproved change to what a shared app owns kept it shared")
	}
}

// A change to what a shared app owns takes it out of sharing whoever owns
// it: the hook cannot tell a proved administrator from their schedule, so
// it never waves one through (a proved change shares it again itself). By
// the owner's name alone, an admin's app stayed shared (0.9.1346).
func TestAChangeToWhatASharedAppOwnsUnsharesItEvenForAnAdmin(t *testing.T) {
	copyTestTurn(t)
	auth := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prevAuth })
	auth.Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	SaveAppSpec(AppSpec{Slug: "desk", Owner: "root", Name: "Desk", Shared: true})
	appOwnedChanged("root", "desk", "agent", "Clerk", "Builder")
	if got, _ := LoadAppSpec("root", "desk"); got.Shared {
		t.Error("a change to what an admin's shared app owns kept it shared")
	}
}

// A turn run for the person's own request takes the request's proof of an
// administrator for one thing only: keeping a shared app shared through
// their change. It is not an administrator's turn for anything else.
func TestAPersonsTurnTakesTheirRequestsProofOnlyForTheirApp(t *testing.T) {
	auth := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prevAuth })
	AuthSetUser(auth, "root", "pw", true)
	T := &OrchestrateApp{AppCore: AppCore{DB: &DBase{Store: kvlite.MemStore()}}}
	r := httptest.NewRequest(http.MethodPost, "/x", nil)
	r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(auth, "root")})
	turn := T.personTurn(ContextWithProvedAdmin(context.Background(), r, "root"), "root")
	if !turn.provedAppChange() {
		t.Error("an administrator's own request did not prove their change to their app")
	}
	if turn.provedAdmin() {
		t.Error("a person's turn became an administrator's for everything")
	}
	if T.personTurn(context.Background(), "root").provedAppChange() {
		t.Error("a turn with no request behind it proved an administrator")
	}
}
