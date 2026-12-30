package orchestrate

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appcheck"
	"github.com/cmcoffee/snugforge/kvlite"
)

func folderTestTurn(t *testing.T) (*chatTurn, string) {
	t.Helper()
	prevRoot, prevAssets, prevWS := RootDB, AppAssetsDir(), WorkspacesDir()
	RootDB = &DBase{Store: kvlite.MemStore()}
	SetAppAssetsDir(t.TempDir())
	// Outside /tmp: the sandbox gives a script a fresh /tmp of its own, so a
	// workspace under it is not there for the script, and every data source
	// failed to run. An install that leaves a script failing says so now, so
	// the scripts have to be able to run here.
	ws := t.TempDir()
	if cache, err := os.UserCacheDir(); err == nil {
		if d, err := os.MkdirTemp(cache, "gohort-folder-test-"); err == nil {
			ws = d
			t.Cleanup(func() { os.RemoveAll(d) })
		}
	}
	SetWorkspacesDir(ws)
	os.MkdirAll(filepath.Join(ws, "u"), 0o755)
	t.Cleanup(func() { RootDB = prevRoot; SetAppAssetsDir(prevAssets); SetWorkspacesDir(prevWS) })
	turn := &chatTurn{user: "u", agent: AgentRecord{ID: "builder"}, changeAsk: approveEveryChange}
	ws, _ = turn.turnWorkspace()
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	return turn, ws
}

// An app goes out as a folder and comes back from it: the page, each script,
// the settings and the notes survive the round trip, and a change made to one
// file in the folder is what the published app carries.
func TestAnAppRoundTripsThroughItsFolder(t *testing.T) {
	turn, ws := folderTestTurn(t)
	page := "<!DOCTYPE html><html><body><h1>Wx</h1><script>app.data('now').then(function(d){});</script></body></html>"
	_, err := turn.appDefCreateOrUpdate(map[string]any{
		"name":         "Wx",
		"notes":        "Plan: a forecast page.",
		"sections":     []any{map[string]any{"id": "page", "kind": "html", "html": page}},
		"data_sources": []any{map[string]any{"name": "now", "script": "print('{}')", "capabilities": []any{"fetch"}}},
		"actions":      []any{map[string]any{"name": "save", "script": "print('{}')", "label": "Save"}},
		"settings":     []any{map[string]any{"name": "units", "type": "choice", "default": "F", "options": []any{"F", "C"}}},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	out, err := turn.appDefCheckout(map[string]any{"id": "wx"})
	if err != nil || !strings.Contains(out, "wx.app") {
		t.Fatalf("checkout: %q %v", out, err)
	}
	for _, f := range []string{"app.json", "page.html", "data/now.py", "actions/save.py", "NOTES.md"} {
		if _, err := os.Stat(filepath.Join(ws, "wx.app", f)); err != nil {
			t.Fatalf("checkout did not write %s", f)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "wx.app", "page.html")); string(b) != page {
		t.Fatalf("page.html = %q", b)
	}
	// Change one file, as workspace edit would, and publish.
	os.WriteFile(filepath.Join(ws, "wx.app", "data", "now.py"), []byte("print('{\"t\": 1}')"), 0o644)
	if _, err := turn.appDefPublish(map[string]any{"dir": "wx.app"}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	spec, _ := turnApp(turn, "wx")
	if len(spec.DataSources) != 1 || spec.DataSources[0].Script != "print('{\"t\": 1}')" || len(spec.DataSources[0].Capabilities) != 1 {
		t.Fatalf("data sources after publish: %+v", spec.DataSources)
	}
	if len(spec.Actions) != 1 || spec.Actions[0].Label != "Save" || len(spec.Settings) != 1 || spec.Settings[0].Default != "F" {
		t.Fatalf("actions %+v settings %+v", spec.Actions, spec.Settings)
	}
	var secs []map[string]any
	if json.Unmarshal(spec.Sections, &secs) != nil || len(secs) != 1 || secs[0]["html"] != page || secs[0]["html_file"] != nil {
		t.Fatalf("sections after publish: %s", spec.Sections)
	}
	if spec.Notes != "Plan: a forecast page." {
		t.Fatalf("notes = %q", spec.Notes)
	}
	if _, err := turn.appDefCheckout(map[string]any{"id": "wx"}); err == nil {
		t.Fatal("checkout over an existing folder without overwrite")
	}
}

// A new app starts as a folder whose page is already wired to window.app, and
// publishing it creates the app.
func TestANewAppStartsAsAFolder(t *testing.T) {
	turn, ws := folderTestTurn(t)
	if _, err := turn.appDefCheckout(map[string]any{"name": "Run Log"}); err != nil {
		t.Fatal(err)
	}
	page, err := os.ReadFile(filepath.Join(ws, "run-log.app", "page.html"))
	if err != nil || !strings.Contains(string(page), "app.onChange") || !strings.Contains(string(page), "<title>Run Log</title>") {
		t.Fatalf("starter page: %v\n%s", err, page)
	}
	if _, err := turn.appDefPublish(map[string]any{"dir": "run-log.app"}); err != nil {
		t.Fatalf("publish a new folder: %v", err)
	}
	if _, ok := turnApp(turn, "run-log"); !ok {
		t.Fatal("publishing a new folder did not create the app")
	}
	if _, err := turn.appDefRun(map[string]any{"dir": "run-log.app", "file": "data/missing.py"}); err == nil || !strings.Contains(err.Error(), "not listed") {
		t.Fatalf("running an unlisted file: %v", err)
	}
	if p := turn.saveAppScreenshot("run-log", []byte("\xff\xd8\xff")); p != "run-log.app/preview.jpg" {
		t.Fatalf("screenshot saved at %q", p)
	}
}

// run executes one backend file from the folder against a sample, with the
// script checks, and publishes nothing. Skips where the sandbox cannot run.
func TestRunExecutesOneFolderFile(t *testing.T) {
	turn, ws := folderTestTurn(t)
	if _, err := turn.appDefCheckout(map[string]any{"name": "Wx"}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(ws, "wx.app")
	os.MkdirAll(filepath.Join(dir, "data"), 0o755)
	os.WriteFile(filepath.Join(dir, "data", "now.py"), []byte("import os, json\nrecs = json.loads(os.environ.get('records','[]'))\nprint(json.dumps({'city': recs[-1]['city'] if recs else 'none', 'temp': 71}))\n"), 0o644)
	manifest := `{"name":"Wx","slug":"wx","sections":[{"id":"page","kind":"html","html_file":"page.html"}],"data_sources":[{"name":"now","file":"data/now.py"}]}`
	os.WriteFile(filepath.Join(dir, "app.json"), []byte(manifest), 0o644)
	if root, err := EnsureWorkspaceDir("u"); err == nil {
		os.MkdirAll(root, 0o755)
	}
	out, err := turn.appDefRun(map[string]any{"dir": "wx.app", "file": "data/now.py", "sample": []any{map[string]any{"city": "Reno"}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "could not run") || strings.Contains(out, "workspace:") || strings.Contains(out, "bwrap:") {
		t.Skipf("sandbox unavailable: %s", out)
	}
	if !strings.Contains(out, `"city":"Reno"`) || !strings.Contains(out, "It ran clean") || !strings.Contains(out, "not published") {
		t.Fatalf("run said:\n%s", out)
	}
	if _, ok := turnApp(turn, "wx"); ok {
		t.Fatal("run published the app")
	}
}

// What a script logs shows in the check, and log works for a script that
// declared only ["fetch"]: the hints tell the author to log what an API
// returned, and that advice used to raise there, or vanish into the server log.
func TestRunShowsWhatTheScriptLogged(t *testing.T) {
	turn, ws := folderTestTurn(t)
	if _, err := turn.appDefCheckout(map[string]any{"name": "Wx"}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(ws, "wx.app")
	os.MkdirAll(filepath.Join(dir, "data"), 0o755)
	os.WriteFile(filepath.Join(dir, "data", "now.py"), []byte("import json\nfrom gohort import log\nlog('raw keys: temp_f, city')\nprint(json.dumps({'temp': 71}))\n"), 0o644)
	manifest := `{"name":"Wx","slug":"wx","sections":[{"id":"page","kind":"html","html_file":"page.html"}],"data_sources":[{"name":"now","file":"data/now.py","capabilities":["fetch"]}]}`
	os.WriteFile(filepath.Join(dir, "app.json"), []byte(manifest), 0o644)
	if root, err := EnsureWorkspaceDir("u"); err == nil {
		os.MkdirAll(root, 0o755)
	}
	out, err := turn.appDefRun(map[string]any{"dir": "wx.app", "file": "data/now.py"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "could not run") || strings.Contains(out, "workspace:") || strings.Contains(out, "bwrap:") {
		t.Skipf("sandbox unavailable: %s", out)
	}
	if !strings.Contains(out, "logged (1): raw keys: temp_f, city") || !strings.Contains(out, "It ran clean") {
		t.Fatalf("run said:\n%s", out)
	}
}

// Code the scripts share travels as lib/: out on checkout, back on publish,
// and a module deleted from the folder is gone from the app.
func TestLibrariesTravelWithTheFolder(t *testing.T) {
	turn, ws := folderTestTurn(t)
	page := "<!DOCTYPE html><html><body><script>app.data('now').then(function(d){});</script></body></html>"
	if _, err := turn.appDefCreateOrUpdate(map[string]any{"name": "Wx", "libraries": map[string]any{"json": "x"},
		"sections": []any{map[string]any{"id": "page", "kind": "html", "html": page}}}, false); err == nil || !strings.Contains(err.Error(), "replace the module") {
		t.Fatalf("a library named json was taken: %v", err)
	}
	if _, err := turn.appDefCreateOrUpdate(map[string]any{"name": "Wx", "libraries": map[string]any{"engine.py": "def price(n):\n    return n\n"},
		"sections":     []any{map[string]any{"id": "page", "kind": "html", "html": page}},
		"data_sources": []any{map[string]any{"name": "now", "script": "from engine import price\nprint('{}')"}}}, false); err != nil {
		t.Fatal(err)
	}
	if spec, _ := turnApp(turn, "wx"); spec.Libraries["engine"] == "" {
		t.Fatalf("libraries = %+v", spec.Libraries)
	}
	if out, _ := turn.appDefGet(map[string]any{"id": "wx"}); !strings.Contains(out, `"libraries":{"engine":{`) || !strings.Contains(out, `"price"`) {
		t.Errorf("get does not show the library: %s", out)
	}
	if _, err := turn.appDefCheckout(map[string]any{"id": "wx"}); err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(ws, "wx.app", "lib")
	if b, _ := os.ReadFile(filepath.Join(lib, "engine.py")); string(b) != "def price(n):\n    return n\n" {
		t.Fatalf("lib/engine.py = %q", b)
	}
	os.WriteFile(filepath.Join(lib, "rules.py"), []byte("MAX = 3\n"), 0o644)
	if _, err := turn.appDefPublish(map[string]any{"dir": "wx.app"}); err != nil {
		t.Fatal(err)
	}
	if spec, _ := turnApp(turn, "wx"); spec.Libraries["rules"] != "MAX = 3\n" || spec.Libraries["engine"] == "" {
		t.Fatalf("after adding lib/rules.py: %+v", spec.Libraries)
	}
	os.Remove(filepath.Join(lib, "rules.py"))
	if _, err := turn.appDefPublish(map[string]any{"dir": "wx.app"}); err != nil {
		t.Fatal(err)
	}
	if spec, _ := turnApp(turn, "wx"); len(spec.Libraries) != 1 {
		t.Fatalf("after deleting lib/rules.py: %+v", spec.Libraries)
	}
}

// A folder and its live app stay one: a live edit of an app the folder holds
// as it is goes to the folder, and a publish over a live change it does not
// have is refused until it says it has it.
func TestTheFolderAndTheLiveAppStayOne(t *testing.T) {
	turn, ws := folderTestTurn(t)
	page := "<!DOCTYPE html><html><body><h1>Wx</h1><script>app.data('now').then(function(d){});</script></body></html>"
	if _, err := turn.appDefCreateOrUpdate(map[string]any{"name": "Wx",
		"sections":     []any{map[string]any{"id": "page", "kind": "html", "html": page}},
		"data_sources": []any{map[string]any{"name": "now", "script": "print('{}')"}}}, false); err != nil {
		t.Fatal(err)
	}
	if err := turn.appFolderOwnsEdit(map[string]any{"id": "wx"}); err != nil {
		t.Fatalf("a live edit with no folder was refused: %v", err)
	}
	if _, err := turn.appDefCheckout(map[string]any{"id": "wx"}); err != nil {
		t.Fatal(err)
	}
	if err := turn.appFolderOwnsEdit(map[string]any{"id": "wx"}); err == nil || !strings.Contains(err.Error(), "wx.app/") {
		t.Fatalf("a live edit of an app its folder holds went through: %v", err)
	}
	// A verify leaves the folder current.
	spec, _ := turnApp(turn, "wx")
	before := appLiveFingerprint(spec)
	spec.Verify = &AppVerifyState{At: "now", Pass: true}
	spec.Sample = []map[string]any{{"x": 1}}
	if appLiveFingerprint(spec) != before {
		t.Error("a verify reads as an edit")
	}
	// A change made live anyway (another session, the app's own self-update).
	if _, err := turn.appDefCreateOrUpdate(map[string]any{"id": "wx", "notes": "live notes", "note": "fixed the title live"}, true); err != nil {
		t.Fatal(err)
	}
	if err := turn.appFolderOwnsEdit(map[string]any{"id": "wx"}); err != nil {
		t.Fatalf("a folder behind the live app still claims its edits: %v", err)
	}
	os.WriteFile(filepath.Join(ws, "wx.app", "NOTES.md"), []byte("folder notes"), 0o644)
	_, err := turn.appDefPublish(map[string]any{"dir": "wx.app"})
	if err == nil || !strings.Contains(err.Error(), "NOT PUBLISHED") || !strings.Contains(err.Error(), "fixed the title live") {
		t.Fatalf("a publish over a live change went through: %v", err)
	}
	if spec, _ := turnApp(turn, "wx"); spec.Notes != "live notes" {
		t.Fatalf("the refused publish changed the app: %q", spec.Notes)
	}
	if _, err := turn.appDefPublish(map[string]any{"dir": "wx.app", "overwrite_live": true}); err != nil {
		t.Fatal(err)
	}
	if spec, _ := turnApp(turn, "wx"); spec.Notes != "folder notes" {
		t.Fatalf("notes = %q", spec.Notes)
	}
	if err := turn.appFolderOwnsEdit(map[string]any{"id": "wx"}); err == nil {
		t.Fatal("after a publish the folder holds the app again, and a live edit went through")
	}
	// A folder with no record of the live app, over an app of its name.
	os.Remove(filepath.Join(ws, "wx.app", appFolderBaseFile))
	if _, err := turn.appDefPublish(map[string]any{"dir": "wx.app"}); err == nil || !strings.Contains(err.Error(), "no record") {
		t.Fatalf("a folder with no record published over the live app: %v", err)
	}
}

// A data source listed without its file read as "app.json names , which is
// not in the folder", which named nothing, and a build guessed at the key
// three times. A file at the conventional path is the one meant; with none
// there, the error names the entry and the shape to write.
func TestAScriptEntryWithoutAFile(t *testing.T) {
	turn, ws := folderTestTurn(t)
	if _, err := turn.appDefCheckout(map[string]any{"name": "Wx"}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(ws, "wx.app")
	manifest := `{"name":"Wx","slug":"wx","sections":[{"id":"page","kind":"html","html_file":"page.html"}],"data_sources":[{"name":"now"}]}`
	os.WriteFile(filepath.Join(dir, "app.json"), []byte(manifest), 0o644)
	_, _, err := turn.appFolderRead(dir, "wx.app")
	if err == nil || !strings.Contains(err.Error(), `"now"`) || !strings.Contains(err.Error(), `data/now.py`) {
		t.Fatalf("the error should name the entry and its file: %v", err)
	}
	os.MkdirAll(filepath.Join(dir, "data"), 0o755)
	os.WriteFile(filepath.Join(dir, "data", "now.py"), []byte("print('{}')\n"), 0o644)
	args, _, err := turn.appFolderRead(dir, "wx.app")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(args["data_sources"])
	if !strings.Contains(string(raw), `print('{}')`) {
		t.Errorf("data/now.py was not read for the entry: %s", raw)
	}
}

// Checking out an app that was never published, when its folder is already
// here, hands the folder back rather than refusing: there is no live app for
// it to conflict with.
func TestCheckoutReusesAnUnpublishedFolder(t *testing.T) {
	turn, _ := folderTestTurn(t)
	if _, err := turn.appDefCheckout(map[string]any{"name": "Wx"}); err != nil {
		t.Fatal(err)
	}
	out, err := turn.appDefCheckout(map[string]any{"name": "Wx"})
	if err != nil || !strings.Contains(out, "never published") {
		t.Fatalf("a second checkout of an unpublished app should hand the folder back: %q %v", out, err)
	}
}

// With no browser behind the save, the page check returns nothing, and every
// caller used to read that as "came up clean": a publish told the author its
// page "rendered with no JS errors" when no browser had loaded it. Only a
// check that ran can say so.
func TestASaveWithNoBrowserDoesNotClaimACleanLoad(t *testing.T) {
	prev := BrowserCheckPage
	BrowserCheckPage = nil
	t.Cleanup(func() { BrowserCheckPage = prev })
	if _, checked := appPageRuntimeErrors("u", "wx"); checked {
		t.Fatal("no browser, yet the check says it ran")
	}
	turn, _ := folderTestTurn(t)
	if _, err := turn.appDefCheckout(map[string]any{"name": "Wx"}); err != nil {
		t.Fatal(err)
	}
	out, err := turn.appDefPublish(map[string]any{"dir": "wx.app"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "no JS errors") || strings.Contains(out, "came up clean") {
		t.Errorf("a save no browser loaded claimed a clean load:\n%s", out)
	}
	if !strings.Contains(out, `action=\"verify\"`) && !strings.Contains(out, `action="verify"`) {
		t.Errorf("the result should send the author to verify:\n%s", out)
	}
}

// Notes passed to publish while NOTES.md is still the starter are the ones
// meant: they reach the app and the folder, not the starter line.
func TestPublishNotesOverAStarterFile(t *testing.T) {
	turn, ws := folderTestTurn(t)
	if _, err := turn.appDefCheckout(map[string]any{"name": "Wx"}); err != nil {
		t.Fatal(err)
	}
	out, err := turn.appDefPublish(map[string]any{"dir": "wx.app", "notes": "Shows the weather for one city."})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "still the starter") {
		t.Errorf("the passed notes were dropped:\n%s", out)
	}
	if spec, _ := turnApp(turn, "wx"); spec.Notes != "Shows the weather for one city." {
		t.Errorf("app notes = %q", spec.Notes)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "wx.app", "NOTES.md")); !strings.Contains(string(b), "one city") {
		t.Errorf("NOTES.md = %q", b)
	}
}

// A folder named once in a session is the one a later run or publish with
// no dir means: a build checked out its folder, called run without one, and
// was told to name it.
func TestRunWithoutADirUsesTheSessionsFolder(t *testing.T) {
	turn, _ := folderTestTurn(t)
	turn.session = &ChatSession{ID: "s1"}
	if _, err := turn.appDefCheckout(map[string]any{"name": "Wx"}); err != nil {
		t.Fatal(err)
	}
	_, rel, err := turn.appFolderDir(map[string]any{})
	if err != nil || rel != "wx.app" {
		t.Fatalf("no dir should mean the session's folder: %q %v", rel, err)
	}
	if _, rel, _ := turn.appFolderDir(map[string]any{"dir": "other.app"}); rel != "other.app" || turn.session.AppFolder != "other.app" {
		t.Errorf("a named folder becomes the session's: %q %q", rel, turn.session.AppFolder)
	}
	turn.session = &ChatSession{ID: "s2"}
	if _, _, err := turn.appFolderDir(map[string]any{}); err == nil {
		t.Error("a session that named no folder should still be asked for one")
	}
}

// What an app exposes beyond its page is said in app_def and survives the
// folder: an action, a data source and the pipeline, each kept through a
// checkout and a publish, and un-exposed when the folder stops saying so.
func TestWhatAnAppExposesSurvivesItsFolder(t *testing.T) {
	turn, ws := folderTestTurn(t)
	_, err := turn.appDefCreateOrUpdate(map[string]any{
		"name":            "Books",
		"sections":        []any{map[string]any{"id": "list", "kind": "table", "empty_text": "None yet.", "columns": []any{map[string]any{"field": "title", "label": "Title"}}}},
		"data_sources":    []any{map[string]any{"name": "unread", "script": "print('[]')", "expose": true}, map[string]any{"name": "stats", "script": "print('{}')"}},
		"actions":         []any{map[string]any{"name": "add", "script": "print('{}')", "expose": true}, map[string]any{"name": "wipe", "script": "print('{}')"}},
		"pipeline_id":     "p1",
		"expose_pipeline": true,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	check := func(when string, want bool) {
		t.Helper()
		spec, _ := turnApp(turn, "books")
		if spec.DataSources[0].Expose != want || spec.DataSources[1].Expose || spec.Actions[0].Expose != want || spec.Actions[1].Expose || spec.ExposePipeline != want {
			t.Fatalf("%s: data %+v actions %+v pipeline %v", when, spec.DataSources, spec.Actions, spec.ExposePipeline)
		}
	}
	check("created", true)
	if _, err := turn.appDefCheckout(map[string]any{"id": "books"}); err != nil {
		t.Fatal(err)
	}
	if _, err := turn.appDefPublish(map[string]any{"dir": "books.app"}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	check("through the folder", true)
	manifest := filepath.Join(ws, "books.app", "app.json")
	b, _ := os.ReadFile(manifest)
	off := strings.NewReplacer(`"expose": true`, `"expose": false`, `"expose_pipeline": true`, `"expose_pipeline": false`).Replace(string(b))
	if off == string(b) {
		t.Fatalf("app.json does not say what is exposed:\n%s", b)
	}
	os.WriteFile(manifest, []byte(off), 0o644)
	if _, err := turn.appDefPublish(map[string]any{"dir": "books.app"}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	check("taken off in the folder", false)
}

// An app used only through its tools needs no page: made with no sections and
// an exposed action, it gets one section naming what it offers. With nothing
// exposed, a page is still required.
func TestAnAppUsedThroughItsToolsNeedsNoPage(t *testing.T) {
	turn, _ := folderTestTurn(t)
	_, err := turn.appDefCreateOrUpdate(map[string]any{
		"name":    "Log",
		"actions": []any{map[string]any{"name": "add", "label": "Add entry", "script": "print('{}')", "expose": true}},
	}, false)
	if err != nil {
		t.Fatalf("a tools-only app was refused: %v", err)
	}
	spec, _ := turnApp(turn, "log")
	var secs []map[string]any
	if json.Unmarshal(spec.Sections, &secs) != nil || len(secs) != 1 || secs[0]["kind"] != "empty" || !strings.Contains(mapStr(secs[0], "hint"), "Add entry") {
		t.Fatalf("its page: %s", spec.Sections)
	}
	if len(spec.Page) == 0 {
		t.Fatal("no page was built")
	}
	if _, err := turn.appDefCreateOrUpdate(map[string]any{
		"name":    "Bare",
		"actions": []any{map[string]any{"name": "add", "script": "print('{}')"}},
	}, false); err == nil || !strings.Contains(err.Error(), "sections") {
		t.Errorf("an app with nothing exposed and no page: %v", err)
	}
}

// What an app keeps for managers is left out of the page its users get,
// built at save: a managers-only section. A managers-only action's flag
// survives the folder. An app whose every section is for
// managers gives its users one saying so.
func TestAnAppsUsersGetAPageWithoutTheManagersParts(t *testing.T) {
	turn, _ := folderTestTurn(t)
	_, err := turn.appDefCreateOrUpdate(map[string]any{
		"name": "Poll",
		"sections": []any{
			map[string]any{"id": "votes", "kind": "table", "title": "Votes", "empty_text": "None.", "columns": []any{map[string]any{"field": "place", "label": "Place"}}},
			map[string]any{"id": "admin", "kind": "display", "title": "Managing the poll", "managers_only": true, "pairs": []any{map[string]any{"label": "Day", "value": "today"}}},
			map[string]any{"id": "buttons", "kind": "actions", "title": "Do"},
		},
		"actions": []any{
			map[string]any{"name": "vote", "label": "Vote now", "script": "print('{}')"},
			map[string]any{"name": "reset", "label": "Reset the day", "script": "print('{}')", "managers_only": true},
		},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := turnApp(turn, "poll")
	page, users := string(spec.Page), string(spec.UserPage)
	// The buttons come from the app's actions list at run time, which the
	// host narrows per person (customapps); the page holds the sections.
	if !strings.Contains(page, "Managing the poll") {
		t.Fatalf("the full page lost the managers' parts: %s", page)
	}
	if users == "" || strings.Contains(users, "Managing the poll") || !strings.Contains(users, "Votes") {
		t.Fatalf("the users' page: %s", users)
	}
	if !spec.Actions[1].ManagersOnly || spec.Actions[0].ManagersOnly {
		t.Errorf("actions: %+v", spec.Actions)
	}
	if _, err := turn.appDefCheckout(map[string]any{"id": "poll"}); err != nil {
		t.Fatal(err)
	}
	if _, err := turn.appDefPublish(map[string]any{"dir": "poll.app"}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if spec, _ = turnApp(turn, "poll"); !spec.Actions[1].ManagersOnly || strings.Contains(string(spec.UserPage), "Managing the poll") {
		t.Errorf("through the folder: actions %+v", spec.Actions)
	}

	_, err = turn.appDefCreateOrUpdate(map[string]any{
		"name":     "Desk",
		"sections": []any{map[string]any{"id": "admin", "kind": "display", "title": "Desk", "managers_only": true, "pairs": []any{map[string]any{"label": "a", "value": "b"}}}},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	desk, _ := turnApp(turn, "desk")
	if !strings.Contains(string(desk.UserPage), "For its managers") {
		t.Errorf("an all-managers app's users' page: %s", desk.UserPage)
	}
}

// A workspace the session switched to this step (workspace create, then
// files written there) is where app_def checks out and publishes from, at
// once: the turn learned of the switch only when the step ended, so Builder
// checked out an app into the agent's own folder, wrote its files in the new
// workspace, and published the untouched starter four times.
func TestAppDefWorksInTheWorkspaceTheSessionSwitchedTo(t *testing.T) {
	turn, own := folderTestTurn(t)
	prevAuth := AuthDB
	adb := Database(&DBase{Store: kvlite.MemStore()})
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prevAuth })
	w, dir, err := CreateManagedWorkspace("", "u", "s1", true)
	if err != nil {
		t.Fatal(err)
	}
	sess := &ToolSession{Username: "u", WorkspaceDir: dir, WorkspaceID: w.ID}
	ctx := sess.ContextWithSession(context.Background())
	def := turn.appDefToolDef()
	if _, err := def.Handler(ctx, map[string]any{"action": "checkout", "name": "Deals"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "deals.app", "app.json")); err != nil {
		t.Fatalf("the checkout did not land in the workspace the session switched to: %v", err)
	}
	if _, err := os.Stat(filepath.Join(own, "deals.app")); err == nil {
		t.Error("the checkout landed in the agent's own folder")
	}
	page := "<!DOCTYPE html><html><body><h1>Hottest deals</h1></body></html>"
	if err := os.WriteFile(filepath.Join(dir, "deals.app", "page.html"), []byte(page), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := def.Handler(ctx, map[string]any{"action": "publish", "dir": "deals.app"}); err != nil {
		t.Fatal(err)
	}
	spec, ok := turnApp(turn, "deals")
	if !ok || !strings.Contains(string(spec.Sections), "Hottest deals") {
		t.Errorf("the publish did not carry the page written in the workspace: %s", spec.Sections)
	}
}

// checks.json is a list of checks; an object holding the list under
// "checks" is read as that list (an assistant porting an app wrote one, and
// the install refused it with "cannot unmarshal object"), and anything else
// says what the file must be.
func TestChecksJSONIsReadAsAListOrAWrappedList(t *testing.T) {
	for _, in := range []string{`[{"name":"a"}]`, `{"checks":[{"name":"a"}]}`} {
		list, err := appFolderChecks([]byte(in))
		if err != nil || len(list) != 1 {
			t.Errorf("%s: %v %v", in, list, err)
		}
	}
	if _, err := appFolderChecks([]byte(`{"name":"a"}`)); err == nil || !strings.Contains(err.Error(), "must be a list of checks") {
		t.Errorf("one check as an object: %v", err)
	}
	if _, err := appFolderChecks([]byte(`[{`)); err == nil || !strings.Contains(err.Error(), "not valid JSON") {
		t.Errorf("broken JSON: %v", err)
	}
}

// A revision note is written as a commit message; the revisions list shows
// its first line and says the rest is in get.
func TestTheRevisionsListShowsANotesSubject(t *testing.T) {
	if got := revisionSubject("Add a city filter\n\nThe list was too long to scan."); got != "Add a city filter (more in get)" {
		t.Errorf("%q", got)
	}
	if got := revisionSubject("  Fix the empty-array bug  "); got != "Fix the empty-array bug" {
		t.Errorf("%q", got)
	}
}

// A check finds its script by name or by its slug when it runs, so it is
// validated the same way: my_cases names the data source my-cases. Checked
// on the exact names alone, a ported app's check that would have run was
// refused at install.
func TestACheckNamesItsScriptTheWayARunFindsIt(t *testing.T) {
	spec := AppSpec{DataSources: []AppDataSource{{Name: "my-cases", Script: "print('[]')"}},
		Checks: []appcheck.Check{{Name: "lists my cases", Script: "my_cases", Expect: []appcheck.Expect{{Contains: "["}}}}}
	if err := validateAppChecks(spec); err != nil {
		t.Errorf("a check naming the script by its other form was refused: %v", err)
	}
	spec.Checks[0].Script = "their_cases"
	if err := validateAppChecks(spec); err == nil || !strings.Contains(err.Error(), "their_cases") {
		t.Errorf("a check naming no script of the app: %v", err)
	}
}

// A turn that changed an app folder's files and never saved the app is held
// once before it finishes: Builder wrote a data source with workspace, never
// published, and said "The change is complete." Its own checkout and publish
// are not changes, a folder nobody touched this turn is not either, and a
// turn that is not Builder's is not held.
func TestAnUnsavedAppFolderHoldsTheReply(t *testing.T) {
	turn, _ := folderTestTurn(t)
	turn.agent.ID = "seed-builder" // Builder works in a workspace of its own
	ws, _ := turn.turnWorkspace()
	os.MkdirAll(filepath.Join(ws, "old.app"), 0o755)
	os.WriteFile(filepath.Join(ws, "old.app", "app.json"), []byte(`{"name":"Old","slug":"old"}`), 0o644)
	turn.markAppFolders()

	if _, err := turn.syncedFolder(map[string]any{"name": "Wx"}, turn.appDefCheckout); err != nil {
		t.Fatal(err)
	}
	if n := turn.unsavedFolderNotice(); n != "" {
		t.Fatalf("a checkout is not an unsaved change: %s", n)
	}
	time.Sleep(20 * time.Millisecond)
	os.MkdirAll(filepath.Join(ws, "wx.app", "data"), 0o755)
	os.WriteFile(filepath.Join(ws, "wx.app", "data", "now.py"), []byte("print('{}')\n"), 0o644)
	n := turn.unsavedFolderNotice()
	if !strings.Contains(n, "data/now.py") || !strings.Contains(n, `action=\"publish\"`) && !strings.Contains(n, `action="publish"`) || strings.Contains(n, "old.app") {
		t.Fatalf("a changed, unsaved folder should hold the reply, naming the file and the publish: %q", n)
	}
	if again := turn.unsavedFolderNotice(); again != "" {
		t.Errorf("said once a turn: %q", again)
	}

	turn.unsavedAsked = false
	if _, err := turn.syncedFolder(map[string]any{"dir": "wx.app"}, turn.appDefPublish); err != nil {
		t.Fatal(err)
	}
	if n := turn.unsavedFolderNotice(); n != "" {
		t.Errorf("a published folder is saved: %s", n)
	}
	// The screenshot a verify saves in the folder is not an unsaved change.
	time.Sleep(20 * time.Millisecond)
	if rel := turn.saveAppScreenshot("wx", []byte("jpeg")); rel != "wx.app/"+appScreenshotFile {
		t.Fatalf("the screenshot should be saved in the folder: %q", rel)
	}
	if n := turn.unsavedFolderNotice(); n != "" {
		t.Errorf("a verify's screenshot is not a change to the app: %s", n)
	}

	time.Sleep(20 * time.Millisecond)
	os.WriteFile(filepath.Join(ws, "wx.app", "data", "now.py"), []byte("print('{\"t\": 1}')\n"), 0o644)
	turn.agent.ID = "someone-else"
	if n := turn.unsavedFolderNotice(); n != "" {
		t.Errorf("a turn that does not author is not held: %s", n)
	}
}

// A turn that changes or removes a check the app already had is held, naming
// it and quoting it as it was, and held once more when it is still not back
// (a different check under its name); adding checks is not. Measure's "add a field" was failed 10 of
// 22 times by an agent that made the field required and rewrote the app's
// check of adding a plant by name alone to send it.
func TestARewrittenCheckHoldsTheReply(t *testing.T) {
	turn, _ := folderTestTurn(t)
	turn.agent.ID = "seed-builder"
	ws, _ := turn.turnWorkspace()
	dir := filepath.Join(ws, "plants.app")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "app.json"), []byte(`{"name":"Plants","slug":"plants"}`), 0o644)
	byName := `{"name": "adding a plant saves it", "script": "add_plant", "inputs": {"name": "Fern"}, "expect": [{"path": "records.0.name", "equals": "Fern"}]}`
	checks := func(list ...string) {
		os.WriteFile(filepath.Join(dir, "checks.json"), []byte("["+strings.Join(list, ",\n")+"]"), 0o644)
	}
	checks(byName)
	turn.markAppFolders()

	if n := turn.rewrittenChecksNotice(); n != "" {
		t.Fatalf("checks as they were: %s", n)
	}
	// The same check written out again, its keys in another order, is the same check.
	checks(`{"expect": [{"equals": "Fern", "path": "records.0.name"}], "inputs": {"name": "Fern"}, "script": "add_plant", "name": "adding a plant saves it"}`,
		`{"name": "adding a plant saves how often to water it", "script": "add_plant", "inputs": {"name": "Fern", "water_days": "3"}, "expect": [{"path": "records.0.water_days", "equals": 3}]}`)
	if n := turn.rewrittenChecksNotice(); n != "" {
		t.Fatalf("a check added beside the app's own is free: %s", n)
	}

	checks(`{"name": "adding a plant saves it", "script": "add_plant", "inputs": {"name": "Fern", "water_days": "3"}, "expect": [{"path": "records.0.name", "equals": "Fern"}]}`)
	n := turn.rewrittenChecksNotice()
	if !strings.Contains(n, `"adding a plant saves it" changed`) || !strings.Contains(n, "plants.app/checks.json") || !strings.Contains(n, "optional") {
		t.Fatalf("a rewritten check should hold the reply, naming it: %q", n)
	}
	if !strings.Contains(n, "As the app had them") || !strings.Contains(n, `"inputs":{"name":"Fern"}`) {
		t.Errorf("the notice should quote the check as the app had it: %q", n)
	}

	// Put back in name only, as a different check: held again, and said so.
	checks(`{"name": "adding a plant saves it", "steps": [{"fill": "Name", "with": "Fern"}, {"click": "Add"}, {"see": "Fern"}]}`)
	again := turn.rewrittenChecksNotice()
	if !strings.Contains(again, "held back again") || !strings.Contains(again, "not a new check under its name") || !strings.Contains(again, `"script":"add_plant"`) {
		t.Errorf("a check still not back should hold the reply a second time, quoting it: %q", again)
	}
	if third := turn.rewrittenChecksNotice(); third != "" {
		t.Errorf("held at most twice a turn: %q", third)
	}

	turn.checksHeld = 0
	checks(byName)
	if n := turn.rewrittenChecksNotice(); n != "" {
		t.Errorf("a check put back as it was: %s", n)
	}
	checks()
	if n := turn.rewrittenChecksNotice(); !strings.Contains(n, `"adding a plant saves it" removed`) {
		t.Errorf("a removed check should hold the reply: %q", n)
	}
	turn.checksHeld = 0
	os.Remove(filepath.Join(dir, "checks.json"))
	if n := turn.rewrittenChecksNotice(); n != "" {
		t.Errorf("no checks.json keeps the app's own checks: %s", n)
	}

	// A folder checked out this turn has the app's checks as it wrote them;
	// checks written into it after are the turn's own.
	if _, err := turn.checkoutFolder(map[string]any{"name": "Wx"}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(ws, "wx.app", "checks.json"), []byte("["+byName+"]"), 0o644)
	checks(byName)
	if n := turn.rewrittenChecksNotice(); n != "" {
		t.Errorf("checks a turn wrote into a folder it checked out are its own: %s", n)
	}

	checks()
	turn.agent.ID = "someone-else"
	if n := turn.rewrittenChecksNotice(); n != "" {
		t.Errorf("a turn that does not author is not held: %s", n)
	}
}

// An app's global tables are declared in app.json as global: [{table,
// write?}], each a shared collection, the page writing it too where write is
// "page"; a name that is not a table name is refused. Written back, an older
// app's name with a hyphen stays under shared_collections, so a checkout
// round-trips it.
func TestGlobalTablesAreDeclaredInAppJSON(t *testing.T) {
	tables, page, err := globalTablesArg([]any{map[string]any{"table": "board", "write": "page"}, map[string]any{"table": "scores"}, "lobby"})
	if err != nil || strings.Join(tables, ",") != "board,scores,lobby" || strings.Join(page, ",") != "board" {
		t.Fatalf("global: %v %v %v", tables, page, err)
	}
	for _, bad := range []any{[]any{map[string]any{"table": "Board-1"}}, []any{map[string]any{"table": "board", "write": "everyone"}}} {
		if _, _, err := globalTablesArg(bad); err == nil {
			t.Errorf("%v was taken", bad)
		}
	}
	legacy, global := folderGlobal(AppSpec{SharedCollections: []string{"board", "team-list", "scores"}, GlobalPageWrite: []string{"board"}})
	if strings.Join(legacy, ",") != "team-list" || len(global) != 2 || global[0] != (appGlobalTable{Table: "board", Write: "page"}) || global[1] != (appGlobalTable{Table: "scores"}) {
		t.Errorf("written back: legacy %v, global %v", legacy, global)
	}
}

// A publish reads the folder's lib/ and assets/ only from inside it: a file
// there that is a link would put whatever it named (a key, another person's
// data) into the published app's code or its served files.
func TestAPublishTakesNoLinkOutOfTheFolder(t *testing.T) {
	turn, ws := folderTestTurn(t)
	page := "<!DOCTYPE html><html><body><p>x</p></body></html>"
	if _, err := turn.appDefCreateOrUpdate(map[string]any{"name": "Wx",
		"sections": []any{map[string]any{"id": "page", "kind": "html", "html": page}}}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := turn.appDefCheckout(map[string]any{"id": "wx"}); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(t.TempDir(), "credentials.json")
	os.WriteFile(secret, []byte(`{"key": "PRIVATE"}`), 0o600)
	folder := filepath.Join(ws, "wx.app")
	os.MkdirAll(filepath.Join(folder, "assets"), 0o755)
	if err := os.Symlink(secret, filepath.Join(folder, "assets", "key.json")); err != nil {
		t.Skip("no symlinks here")
	}
	if _, err := turn.appDefPublish(map[string]any{"dir": "wx.app"}); err != nil {
		t.Fatalf("a publish with a linked asset: %v", err)
	}
	if b, _, err := ReadAppAsset(turn.user, "wx", "key.json"); err == nil {
		t.Errorf("a linked asset was served: %q", b)
	}

	os.MkdirAll(filepath.Join(folder, "lib"), 0o755)
	os.Symlink(secret, filepath.Join(folder, "lib", "keys.py"))
	turn.appDefPublish(map[string]any{"dir": "wx.app"})
	if spec, _ := turnApp(turn, "wx"); strings.Contains(spec.Libraries["keys"], "PRIVATE") {
		t.Error("a linked library was published")
	}
}

// A checkout writes the folder through its root: a link a run planted at
// app.json is replaced, and what it pointed at is left as it was.
func TestACheckoutNeverWritesThroughALink(t *testing.T) {
	turn, ws := folderTestTurn(t)
	page := "<!DOCTYPE html><html><body><p>x</p></body></html>"
	if _, err := turn.appDefCreateOrUpdate(map[string]any{"name": "Wx",
		"sections": []any{map[string]any{"id": "page", "kind": "html", "html": page}}}, false); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "bashrc")
	os.WriteFile(target, []byte("# mine\n"), 0o600)
	folder := filepath.Join(ws, "wx.app")
	os.MkdirAll(folder, 0o755)
	if err := os.Symlink(target, filepath.Join(folder, "app.json")); err != nil {
		t.Skip("no symlinks here")
	}
	turn.appDefCheckout(map[string]any{"id": "wx", "overwrite": true})
	if b, _ := os.ReadFile(target); string(b) != "# mine\n" {
		t.Errorf("the checkout wrote through the link: %q", b)
	}
}
