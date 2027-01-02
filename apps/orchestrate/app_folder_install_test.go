package orchestrate

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/cmcoffee/gohort/core/agenthost"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appcheck"
	"github.com/cmcoffee/gohort/core/appdraft"
	"github.com/cmcoffee/snugforge/kvlite"
)

// installTestApp is an app "wx" made by Builder and checked out to a folder,
// and the app host a person's Install runs on.
func installTestApp(t *testing.T, turn *chatTurn) (T *OrchestrateApp, dir string) {
	t.Helper()
	if _, err := turn.appDefCreateOrUpdate(map[string]any{
		"name":         "Wx",
		"sections":     []any{map[string]any{"id": "page", "kind": "html", "html": "<!DOCTYPE html><html><body><h1>Wx</h1></body></html>"}},
		"data_sources": []any{map[string]any{"name": "now", "script": "print('{}')"}},
	}, false); err != nil {
		t.Fatal(err)
	}
	makeLive(t, turn, "wx")
	if _, err := turn.appDefCheckout(map[string]any{"id": "wx"}); err != nil {
		t.Fatal(err)
	}
	ws, _ := turn.turnWorkspace()
	T = &OrchestrateApp{}
	T.DB = &DBase{Store: kvlite.MemStore()}
	return T, filepath.Join(ws, "wx.app")
}

// A person's Install, with no chat, carries what the folder changed, its
// note into the app's history, and nothing else.
func TestAPersonInstallsAnAppFolder(t *testing.T) {
	turn, _ := folderTestTurn(t)
	T, dir := installTestApp(t, turn)
	os.WriteFile(filepath.Join(dir, "data", "now.py"), []byte("print('{\"t\": 2}')"), 0o644)
	out, err := T.InstallAppFolder(context.Background(), "u", dir, "warmer")
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	spec, _ := LoadAppSpec("u", "wx")
	if spec.DataSources[0].Script != "print('{\"t\": 2}')" || spec.ChangeNote != "warmer" || !strings.Contains(out, "Published wx.app") {
		t.Fatalf("installed %+v (note %q): %s", spec.DataSources, spec.ChangeNote, out)
	}
	// The folder now holds the live app, so a second Install is not stale.
	if _, err := T.InstallAppFolder(context.Background(), "u", dir, ""); err != nil {
		t.Fatalf("a second install of a current folder: %v", err)
	}
}

// A folder written before the live app changed would undo that change: its
// Install is refused, and the live app keeps what it has.
func TestAStaleFolderIsNotInstalled(t *testing.T) {
	turn, _ := folderTestTurn(t)
	T, dir := installTestApp(t, turn)
	if _, err := turn.appDefCreateOrUpdate(map[string]any{"id": "wx",
		"data_sources": []any{map[string]any{"name": "now", "script": "print('{\"live\": 1}')"}}}, true); err != nil {
		t.Fatal(err)
	}
	makeLive(t, turn, "wx")
	if _, err := T.InstallAppFolder(context.Background(), "u", dir, ""); err == nil || !strings.Contains(err.Error(), "live app was changed") {
		t.Fatalf("a stale folder: %v", err)
	}
	if spec, _ := LoadAppSpec("u", "wx"); spec.DataSources[0].Script != "print('{\"live\": 1}')" {
		t.Fatalf("the live change was undone: %+v", spec.DataSources)
	}
}

// A shared app changed by an owner who is not an administrator leaves
// sharing until one approves it, whichever way the change came in.
func TestAPersonsInstallTakesASharedAppOutOfSharing(t *testing.T) {
	turn, _ := folderTestTurn(t)
	T, dir := installTestApp(t, turn)
	spec, _ := LoadAppSpec("u", "wx")
	spec.Shared = true
	SaveAppSpecAs(spec, AppSaveNoHistory)
	os.WriteFile(filepath.Join(dir, "data", "now.py"), []byte("print('{\"t\": 3}')"), 0o644)
	if _, err := T.InstallAppFolder(context.Background(), "u", dir, ""); err != nil {
		t.Fatal(err)
	}
	if spec, _ := LoadAppSpec("u", "wx"); spec.Shared {
		t.Error("a changed shared app stayed shared without an administrator's approval")
	}
}

// A change that breaks one of the app's checks is not installed, and the app
// keeps serving what it was.
func TestAnInstallThatBreaksACheckIsRefused(t *testing.T) {
	turn := checksTestApp(t)
	if _, err := turn.appDefCheckout(map[string]any{"id": "hours"}); err != nil {
		t.Fatal(err)
	}
	ws, _ := turn.turnWorkspace()
	dir := filepath.Join(ws, "hours.app")
	os.WriteFile(filepath.Join(dir, "data", "total.py"), []byte(strings.Replace(totalScript, "sum(", "2 * sum(", 1)), 0o644)
	T := &OrchestrateApp{}
	T.DB = &DBase{Store: kvlite.MemStore()}
	if _, err := T.InstallAppFolder(context.Background(), "u", dir, ""); err == nil || !strings.Contains(err.Error(), "breaks a check") {
		t.Fatalf("an install that broke a check: %v", err)
	}
	if storedScript(t, "u") != totalScript {
		t.Fatal("the refused install was saved")
	}
}

// A build for a preview is the app as the folder says, page compiled, and
// saves nothing.
func TestABuildForAPreviewSavesNothing(t *testing.T) {
	turn, _ := folderTestTurn(t)
	T, dir := installTestApp(t, turn)
	os.WriteFile(filepath.Join(dir, "data", "now.py"), []byte("print('{\"t\": 4}')"), 0o644)
	spec, err := T.BuildAppFolder(context.Background(), "u", dir)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Owner != "u" || spec.Slug != "wx" || spec.DataSources[0].Script != "print('{\"t\": 4}')" || len(spec.Page) == 0 {
		t.Fatalf("built %+v page %d bytes", spec.DataSources, len(spec.Page))
	}
	if live, _ := LoadAppSpec("u", "wx"); live.DataSources[0].Script != "print('{}')" {
		t.Fatalf("a build saved the app: %+v", live.DataSources)
	}
	if _, err := T.BuildAppFolder(context.Background(), "", dir); err == nil {
		t.Error("a build for no one")
	}
}

// An app written to a folder is the live app as it is: installing the folder
// unchanged is not stale and changes nothing it serves.
func TestAnAppWrittenToAFolderInstallsBackUnchanged(t *testing.T) {
	turn, _ := folderTestTurn(t)
	T, _ := installTestApp(t, turn)
	dir := filepath.Join(t.TempDir(), "wx")
	if err := WriteAppFolder("u", "wx", dir); err != nil {
		t.Fatal(err)
	}
	before, _ := LoadAppSpec("u", "wx")
	if _, err := T.InstallAppFolder(context.Background(), "u", dir, ""); err != nil {
		t.Fatalf("installing an unchanged folder: %v", err)
	}
	after, _ := LoadAppSpec("u", "wx")
	if appLiveFingerprint(before) != appLiveFingerprint(after) {
		t.Errorf("an unchanged folder changed the app")
	}
	if err := WriteAppFolder("u", "nope", filepath.Join(t.TempDir(), "x")); err == nil {
		t.Error("wrote a folder for an app that does not exist")
	}
}

// Notes longer than the cap, saved before it, do not stop an install that
// leaves them as they are; notes written over the cap still do.
func TestUnchangedLongNotesDoNotStopAnInstall(t *testing.T) {
	turn, _ := folderTestTurn(t)
	T, _ := installTestApp(t, turn)
	spec, _ := LoadAppSpec("u", "wx")
	spec.Notes = "## Decisions\n" + strings.Repeat("A decision and why. ", 200)
	SaveAppSpecAs(spec, AppSaveNoHistory)
	dir := filepath.Join(t.TempDir(), "wx")
	if err := WriteAppFolder("u", "wx", dir); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "data", "now.py"), []byte("print('{\"t\": 5}')"), 0o644)
	if _, err := T.InstallAppFolder(context.Background(), "u", dir, ""); err != nil {
		t.Fatalf("unchanged long notes stopped the install: %v", err)
	}
	if live, _ := LoadAppSpec("u", "wx"); live.DataSources[0].Script != "print('{\"t\": 5}')" || live.Notes != spec.Notes {
		t.Errorf("installed %+v, notes kept %v", live.DataSources, live.Notes == spec.Notes)
	}
	os.WriteFile(filepath.Join(dir, "NOTES.md"), []byte(spec.Notes+" One more decision, and why it was made."), 0o644)
	if _, err := T.InstallAppFolder(context.Background(), "u", dir, ""); err == nil || !strings.Contains(err.Error(), "cap") {
		t.Errorf("notes written over the cap: %v", err)
	}
}

// An install applies what the app owns as the folder says: an agent's file
// changed in the folder is the agent changed (its people's choices kept), a
// new file is a new agent of the app, a file that does not parse stops the
// install before anything is saved, and an agent whose file is gone is kept
// and said: an item is removed with Builder, never by leaving out its file.
func TestAnInstallAppliesWhatTheAppOwns(t *testing.T) {
	turn, _ := folderTestTurn(t)
	T, dir := installTestApp(t, turn)
	prevHost := agenthost.Get()
	agenthost.Register(T)
	t.Cleanup(func() { agenthost.Register(prevHost) })
	udb := UserDB(T.DB, "u")
	helper, err := saveAgent(udb, AgentRecord{Owner: "u", Name: "Helper", OrchestratorPrompt: "Help.", OwningApp: "wx",
		AutoApproveTools: []string{"web_search"}, appEdit: "Builder"})
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteAppFolder("u", "wx", dir); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "agents", "helper.json")
	raw, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(raw), "Help.") {
		t.Fatalf("the folder does not hold the app's agent: %v %s", err, raw)
	}
	var rec map[string]any
	json.Unmarshal(raw, &rec)
	rec["orchestrator_prompt"] = "Help kindly."
	edited, _ := json.MarshalIndent(rec, "", "  ")
	os.WriteFile(file, edited, 0o644)

	broken := filepath.Join(dir, "agents", "broken.json")
	os.WriteFile(broken, []byte("{"), 0o644)
	if _, err := T.InstallAppFolder(context.Background(), "u", dir, "Kinder"); err == nil || !strings.Contains(err.Error(), "does not read") {
		t.Fatalf("a file that does not parse: %v", err)
	}
	if got, _ := loadAgent(udb, helper.ID); got.OrchestratorPrompt != "Help." {
		t.Error("an install stopped by a bad file still changed the agent")
	}
	os.Remove(broken)

	os.WriteFile(filepath.Join(dir, "agents", "scout.json"), []byte(`{"name": "Scout", "orchestrator_prompt": "Scout ahead."}`), 0o644)
	out, err := T.InstallAppFolder(context.Background(), "u", dir, "Kinder, and a scout")
	if err != nil || !strings.Contains(out, "Also saved: agent Helper, agent Scout") {
		t.Fatalf("install: %v %s", err, out)
	}
	got, _ := loadAgent(udb, helper.ID)
	if got.OrchestratorPrompt != "Help kindly." || len(got.AutoApproveTools) != 1 {
		t.Errorf("the agent after: prompt %q, its people's choices %v", got.OrchestratorPrompt, got.AutoApproveTools)
	}
	scout, ok := findAgentByNameOrID(udb, "u", "Scout")
	if !ok || scout.OwningApp != "wx" {
		t.Errorf("the new file made no agent of the app: %+v", scout)
	}

	os.Remove(file)
	out, err = T.InstallAppFolder(context.Background(), "u", dir, "Drop the helper file")
	if err != nil || !strings.Contains(out, `Not in the folder, and kept: agent "Helper"`) {
		t.Fatalf("an install with the agent's file gone: %v %s", err, out)
	}
	if _, ok := loadAgent(udb, helper.ID); !ok {
		t.Error("an agent was deleted because its file was left out")
	}
}

// CheckAppFolder runs page checks too, on the working copy: each loads it
// through a preview made for that one load (never the person's own preview),
// on the check's scratch records, and the preview ends with the load.
func TestCheckAppFolderRunsPageChecksOnTheWorkingCopy(t *testing.T) {
	turn, _ := folderTestTurn(t)
	T, dir := installTestApp(t, turn)
	if err := WriteAppFolder("u", "wx", dir); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "page.html"), []byte("<!DOCTYPE html><html><body><h1>Wx two</h1></body></html>"), 0o644)
	os.WriteFile(filepath.Join(dir, "checks.json"), []byte(`[{"name":"shows the new title","steps":[{"see":"Wx two"}]},{"name":"shows a total","steps":[{"see":"Total"}]}]`), 0o644)

	prevB, prevAddr, prevCP, prevPC := BrowserCheckPage, WebListenAddr, appdraft.CheckPreview, appdraft.PreviewCookie
	t.Cleanup(func() {
		BrowserCheckPage, WebListenAddr, appdraft.CheckPreview, appdraft.PreviewCookie = prevB, prevAddr, prevCP, prevPC
	})
	WebListenAddr = "127.0.0.1:9"
	var mu sync.Mutex
	live := map[string]AppSpec{}
	started, ended := 0, 0
	appdraft.CheckPreview = func(editor string, spec AppSpec, copyRecords bool, assets ...string) (PageCheckCookie, func(), error) {
		mu.Lock()
		defer mu.Unlock()
		if editor != "u" || copyRecords {
			t.Errorf("a page check's preview: editor %q, copied records %v", editor, copyRecords)
		}
		started++
		tok := fmt.Sprint(started)
		live[tok] = spec
		return PageCheckCookie{Name: "test_preview", Value: tok}, func() {
			mu.Lock()
			defer mu.Unlock()
			delete(live, tok)
			ended++
		}, nil
	}
	appdraft.PreviewCookie = func(string, AppSpec) (PageCheckCookie, bool) {
		t.Error("a check of a working copy went through the person's preview")
		return PageCheckCookie{}, false
	}
	BrowserCheckPage = func(target string, cookies []PageCheckCookie, probe string, _ bool) (*PageCheckReport, error) {
		var spec AppSpec
		found := false
		for _, c := range cookies {
			if c.Name == "test_preview" {
				mu.Lock()
				spec, found = live[c.Value]
				mu.Unlock()
			}
		}
		if !found {
			t.Fatalf("a page check loaded %s without its own live preview", target)
		}
		steps, _ := appcheck.DecodeStepsProbe(probe)
		res := appcheck.StepsResult{OK: true}
		for i, st := range steps {
			if !strings.Contains(string(spec.Sections), st.See) {
				res = appcheck.StepsResult{Step: i + 1, Saw: "not there"}
			}
		}
		b, _ := json.Marshal(res)
		return &PageCheckReport{ProbeJSON: string(b)}, nil
	}

	out, err := T.CheckAppFolder(context.Background(), "u", dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `PASS "shows the new title"`) || !strings.Contains(out, `FAIL "shows a total"`) {
		t.Errorf("the page checks on the working copy:\n%s", out)
	}
	if started != 2 || ended != 2 {
		t.Errorf("previews started %d, ended %d", started, ended)
	}
}

// A measured Builder turn works in the task's folder, in app mode: what it
// publishes is new to its session, so nothing waits for an approval. When it
// ends, the folder holds the app as published, and the app, its history and
// the conversation are gone. A slug that is not a measure's, or an app that
// already exists, is never run on, so a person's app cannot be deleted.
func TestBuilderIsMeasuredOnAnAppFolderAndLeavesNothingBehind(t *testing.T) {
	df := newDispatchFixture(t,
		FakeTurn{ToolCalls: []ToolCall{{ID: "1", Name: "app_def", Args: map[string]any{"action": "publish", "dir": "anvil-eval-wx.app"}}}},
		FakeTurn{Content: "Published it.", Repeat: true})
	folderTestTurn(t)
	dir := filepath.Join(WorkspacesDir(), "u", "measure-task", "anvil-eval-wx.app")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "app.json"), []byte(`{"name": "Wx", "slug": "anvil-eval-wx", "sections": [{"id": "page", "kind": "html", "html_file": "page.html"}]}`), 0o644)
	os.WriteFile(filepath.Join(dir, "page.html"), []byte("<!DOCTYPE html><html><body><h1>Wx</h1></body></html>"), 0o644)

	run, err := df.app.RunBuilderOnAppFolder(t.Context(), BuilderAppTask{User: "u", Folder: dir, Slug: "anvil-eval-wx", Request: "Make the heading say Weather."})
	if err != nil {
		t.Fatalf("%v (reply %q)", err, run.Reply)
	}
	if !run.Published || run.Rounds < 2 || run.Steps != 1 || !strings.Contains(run.Reply, "Published") {
		t.Fatalf("%+v", run)
	}
	prompt := df.llm.Config(0).SystemPrompt + "\n" + df.llm.Prompt(0)
	for _, want := range []string{"Building an app", "anvil-eval-wx.app/", "Make the heading say Weather."} {
		if !strings.Contains(prompt, want) {
			t.Errorf("Builder was not told %q", want)
		}
	}
	if _, ok := LoadAppSpec("u", "anvil-eval-wx"); ok {
		t.Error("the app Builder published was left behind")
	}
	if b, err := os.ReadFile(filepath.Join(dir, "app.json")); err != nil || !strings.Contains(string(b), "anvil-eval-wx") {
		t.Errorf("the folder lost the app: %v %s", err, b)
	}
	if left, _ := filepath.Glob(filepath.Join(familyWorkspace(UserDB(df.app.DB, "u"), "u", "seed-builder"), "anvil-eval-*")); len(left) != 0 {
		t.Errorf("Builder's copy was left in its workspace: %v", left)
	}
	if n := len(listChatSessions(UserDB(df.app.DB, "u"), "seed-builder")); n != 0 {
		t.Errorf("%d measured conversation(s) left in Builder", n)
	}

	for _, bad := range []BuilderAppTask{
		{User: "u", Folder: filepath.Join(filepath.Dir(dir), "wx.app"), Slug: "wx", Request: "x"},
		{User: "u", Folder: dir, Slug: "anvil-eval-Wx", Request: "x"},
		{User: "u", Folder: dir, Slug: "anvil-eval-other", Request: "x"},
	} {
		if _, err := df.app.RunBuilderOnAppFolder(t.Context(), bad); err == nil {
			t.Errorf("ran on slug %q", bad.Slug)
		}
	}
	SaveAppSpec(AppSpec{Owner: "u", Slug: "anvil-eval-mine", Name: "Mine"})
	if _, err := df.app.RunBuilderOnAppFolder(t.Context(), BuilderAppTask{User: "u", Folder: filepath.Join(filepath.Dir(dir), "anvil-eval-mine.app"), Slug: "anvil-eval-mine", Request: "x"}); err == nil {
		t.Error("ran on an app that already existed")
	}
	if _, ok := LoadAppSpec("u", "anvil-eval-mine"); !ok {
		t.Error("an app that existed before the run was deleted")
	}
}

// An asset an install would not save is refused by name before anything is
// saved: an install went on without it, and Anvil's install never said so, so
// a ported app's page fetched its shipped SQLite file and got a 404. A
// sub-folder of assets/ is passed over, as an install passes over it.
func TestAnAssetAnInstallWouldDropIsRefusedByName(t *testing.T) {
	turn, _ := folderTestTurn(t)
	T, dir := installTestApp(t, turn)
	os.MkdirAll(filepath.Join(dir, "assets", "chunks"), 0o755)
	os.WriteFile(filepath.Join(dir, "assets", "seed.json"), []byte(`{"books": []}`), 0o644)
	if err := T.AppFolderInstallable(context.Background(), "u", dir); err != nil {
		t.Fatalf("a folder of allowed assets: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "assets", "club.db"), []byte("SQLite format 3\x00"), 0o644)
	err := T.AppFolderInstallable(context.Background(), "u", dir)
	if err == nil || !strings.Contains(err.Error(), "assets/club.db would not be installed") || !strings.Contains(err.Error(), ".json") {
		t.Errorf("an asset the install would drop: %v", err)
	}
}

// A measure copies an app folder into Builder's workspace, where a script
// runs: a folder there that is a link out, planted before the copy reached
// it, is not written through.
func TestAnAppFolderCopyWritesThroughNoLink(t *testing.T) {
	from, to, outside := t.TempDir(), filepath.Join(t.TempDir(), "x.app"), t.TempDir()
	if err := os.MkdirAll(filepath.Join(from, "agents", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Only the folder inside: a file beside it would be refused first, and
	// the folder is what a plain MkdirAll would make outside.
	if err := os.WriteFile(filepath.Join(from, "agents", "sub", "a.json"), []byte(`{"name":"a"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "app.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(to, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(to, "agents")); err != nil {
		t.Fatal(err)
	}
	if err := copyAppFolder(from, to); err == nil {
		t.Errorf("a copy through a planted link did not fail")
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Fatalf("the copy wrote through the link, out of the folder: %v", left)
	}

	// Without the link it copies as always.
	clean := filepath.Join(t.TempDir(), "y.app")
	if err := copyAppFolder(from, clean); err != nil {
		t.Fatalf("copy: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(clean, "agents", "sub", "a.json")); err != nil || string(b) != `{"name":"a"}` {
		t.Errorf("the copy holds %q, %v", b, err)
	}
}
