package anvil

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/apps/orchestrate"
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/appagents"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/tools/appscript"
	"github.com/cmcoffee/snugforge/kvlite"
)

// appProjectWorld is alice's app wx, an orchestrate host to install it, a
// workspaces folder, and Anvil behind its routes.
func appProjectWorld(t *testing.T) (T *Anvil, serve func(user, method, path, body string) *httptest.ResponseRecorder) {
	t.Helper()
	if !gitAvailable() {
		t.Skip("git is not installed")
	}
	prevRoot, prevAssets := RootDB, AppAssetsDir()
	RootDB = &DBase{Store: kvlite.MemStore()}
	SetAppAssetsDir(t.TempDir())
	prevHost := agenthost.Get()
	o := &orchestrate.OrchestrateApp{}
	o.DB = &DBase{Store: kvlite.MemStore()}
	agenthost.Register(o)
	t.Cleanup(func() { RootDB = prevRoot; SetAppAssetsDir(prevAssets); agenthost.Register(prevHost) })
	SaveAppSpec(AppSpec{Owner: "alice", Slug: "wx", Name: "Weather", RecordKey: "id",
		Sections:    json.RawMessage(`[{"id":"page","kind":"html","html":"<!DOCTYPE html><html><body><h1>Wx</h1></body></html>"}]`),
		Page:        json.RawMessage(`{"title":"Weather","sections":[]}`),
		DataSources: []AppDataSource{{Name: "now", Script: "print('{}')"}}})
	T, raw := bundleRoutes(t)
	return T, func(user, method, path, body string) *httptest.ResponseRecorder {
		ct := ""
		if body != "" {
			ct = "application/json"
		}
		return raw(user, method, path, []byte(body), ct)
	}
}

func openWx(t *testing.T, serve func(user, method, path, body string) *httptest.ResponseRecorder) string {
	t.Helper()
	w := serve("alice", "POST", "/api/apps/open", `{"slug":"wx"}`)
	var out struct{ ID string }
	if json.Unmarshal(w.Body.Bytes(), &out); w.Code != 200 || out.ID == "" {
		t.Fatalf("open: %d %s", w.Code, w.Body.String())
	}
	return out.ID
}

// One of your apps opens as its folder, in git, with the app as installed as
// its first commit and the folder's live marker kept out of it; opening it
// again is the same project, and somebody else's app does not open.
func TestOneOfYourAppsOpensAsItsFiles(t *testing.T) {
	T, serve := appProjectWorld(t)
	id := openWx(t, serve)
	var p Project
	if !UserDB(T.DB, "alice").Get(projectTable, id, &p) || p.Source != sourceApp || p.AppSlug != "wx" || p.Name != "Weather" {
		t.Fatalf("project %+v", p)
	}
	// Its commands run without asking: her own copy of her own app.
	if !p.RunWithoutAsking {
		t.Error("an app opened as a project asks before each command")
	}
	base, _ := p.baseDir()
	for _, f := range []string{"app.json", "page.html", "data/now.py", ".live"} {
		if _, err := os.Stat(filepath.Join(base, f)); err != nil {
			t.Errorf("the checkout has no %s", f)
		}
	}
	// The checkout is the app's own history (app_history.go).
	if log, _ := runGit(base, "log", "--format=%s"); strings.TrimSpace(log) != "Start of Weather's history" {
		t.Errorf("history: %q", log)
	}
	if st, _ := runGit(base, "status", "--porcelain"); strings.TrimSpace(st) != "" {
		t.Errorf("a fresh checkout has changes: %q", st)
	}
	if tracked, _ := runGit(base, "ls-files", "--", ".live"); strings.TrimSpace(tracked) != "" {
		t.Error("the live marker is in the app's history")
	}
	if again := openWx(t, serve); again != id {
		t.Errorf("opened twice as two projects: %s, %s", id, again)
	}
	if w := serve("root", "POST", "/api/apps/open", `{"slug":"wx"}`); w.Code != http.StatusNotFound {
		t.Errorf("someone else's app opened: %d", w.Code)
	}
}

// Install puts the working copy live and commits it, so the history is what
// was installed.
func TestInstallPutsTheWorkingCopyLive(t *testing.T) {
	T, serve := appProjectWorld(t)
	id := openWx(t, serve)
	var p Project
	UserDB(T.DB, "alice").Get(projectTable, id, &p)
	base, _ := p.baseDir()
	os.WriteFile(filepath.Join(base, "data", "now.py"), []byte("print('{\"t\": 1}')"), 0o644)
	if w := installWait(t, serve, "alice", "/api/project/"+id+"/install"); w.Code != 200 {
		t.Fatalf("install: %d %s", w.Code, w.Body.String())
	}
	if live, _ := LoadAppSpec("alice", "wx"); live.DataSources[0].Script != "print('{\"t\": 1}')" {
		t.Errorf("not live: %+v", live.DataSources)
	}
	// The install is a commit in the app's history, with the install's note,
	// and the checkout stands on it.
	if log, _ := runGit(base, "log", "--format=%s"); strings.TrimSpace(log) != "Installed from Anvil\nStart of Weather's history" {
		t.Errorf("history: %q", log)
	}
	if st, _ := runGit(base, "status", "--porcelain"); strings.TrimSpace(st) != "" {
		t.Errorf("the checkout is not on the install's commit: %q", st)
	}
	if w := installWait(t, serve, "root", "/api/project/"+id+"/install"); w.Code == 200 {
		t.Error("somebody else installed alice's working copy")
	}
}

// With Install on every save, a turn ending with changes installs them, for
// an app nobody else uses; a refused install sends the assistant back with
// it; a shared app is left as it is.
func TestInstallOnSaveInstallsAsTheTurnEnds(t *testing.T) {
	T, serve := appProjectWorld(t)
	id := openWx(t, serve)
	var p Project
	UserDB(T.DB, "alice").Get(projectTable, id, &p)
	p.InstallOnSave = true
	base, _ := p.baseDir()
	c := &toolCtx{user: "alice", project: p, base: base}
	c.noteCtx(context.Background())

	os.WriteFile(filepath.Join(base, "data", "now.py"), []byte("print('{\"t\": 2}')"), 0o644)
	if note := c.appFinish(false); note != "" {
		t.Errorf("a turn with no changes: %q", note)
	}
	if live, _ := LoadAppSpec("alice", "wx"); live.DataSources[0].Script != "print('{}')" {
		t.Errorf("a turn with no changes installed: %+v", live.DataSources)
	}
	if note := c.appFinish(true); note != "" {
		t.Fatalf("the turn's install: %q", note)
	}
	if live, _ := LoadAppSpec("alice", "wx"); live.DataSources[0].Script != "print('{\"t\": 2}')" {
		t.Errorf("not installed as the turn ended: %+v", live.DataSources)
	}

	// The live app changed elsewhere: the working copy would undo it.
	live, _ := LoadAppSpec("alice", "wx")
	live.DataSources[0].Script = "print('{\"elsewhere\": 1}')"
	SaveAppSpec(live)
	os.WriteFile(filepath.Join(base, "data", "now.py"), []byte("print('{\"t\": 3}')"), 0o644)
	if note := c.appFinish(true); !strings.Contains(note, "not installed") {
		t.Errorf("a refused install did not send the assistant back: %q", note)
	}

	// Shared: never installed as the turn ends.
	live, _ = LoadAppSpec("alice", "wx")
	live.SharedWith = []string{"bob"}
	SaveAppSpec(live)
	if note := c.appFinish(true); note != "" {
		t.Errorf("a shared app: %q", note)
	}
	if after, _ := LoadAppSpec("alice", "wx"); after.DataSources[0].Script != "print('{\"elsewhere\": 1}')" {
		t.Errorf("a shared app was installed as the turn ended: %+v", after.DataSources)
	}
}

// An app project's assistant can show the person a preview, in the pane the
// main chat opens pages in; no other project has the tool, nor one the caller
// may only read.
func TestOnlyAnAppProjectOffersAPreview(t *testing.T) {
	has := func(c *toolCtx) bool {
		for _, d := range c.codeTools() {
			if d.Tool.Name == "preview" {
				return true
			}
		}
		return false
	}
	if !has(&toolCtx{project: Project{Kind: KindClone, Source: sourceApp, AppSlug: "wx"}}) {
		t.Error("an app project has no preview tool")
	}
	if has(&toolCtx{project: Project{Kind: KindClone}}) || has(&toolCtx{project: Project{Kind: KindClone, Source: sourceApp}, readOnly: true}) {
		t.Error("a preview tool where there is no app to preview, or for a reader")
	}
	var T Anvil
	if p := T.chatPanel(nil, "", "", nil); p.ListPosition != "top" {
		t.Errorf("the sessions are not beside the conversation: %q", p.ListPosition)
	}
}

// An app's NOTES.md is held to the notes cap at the edit, not only at the
// install: an edit or a new file taking it over is refused with the reason,
// and nothing is written; an edit shortening notes already over goes
// through, and other files and other projects are not held to it.
func TestAnAppsNotesAreHeldToTheCapAtTheEdit(t *testing.T) {
	c, _ := checkCtx(t, Project{Kind: KindClone, Source: sourceApp, AppSlug: "wx"})
	limit := AppSpec{}.NotesCap()
	create, _ := toolNamed(t, c, "create_file")
	edit, _ := toolNamed(t, c, "edit_file")
	call := func(td AgentToolDef, args map[string]any) error {
		_, err := td.Handler(context.Background(), args)
		return err
	}
	if err := call(create, map[string]any{"path": "NOTES.md", "content": strings.Repeat("n", limit+1)}); err == nil || !strings.Contains(err.Error(), "not a log") {
		t.Fatalf("over-long new notes: %v", err)
	}
	if _, err := os.Stat(filepath.Join(c.base, "NOTES.md")); !os.IsNotExist(err) {
		t.Fatal("refused notes were written")
	}
	full := strings.Repeat("n", limit-10) + "\nEND"
	if err := call(create, map[string]any{"path": "NOTES.md", "content": full}); err != nil {
		t.Fatal(err)
	}
	if err := call(edit, map[string]any{"path": "NOTES.md", "old_text": "END", "new_text": "END and a long new entry"}); err == nil {
		t.Error("an edit took the notes over the cap")
	}
	if got := readFile(t, filepath.Join(c.base, "NOTES.md")); got != full {
		t.Error("the refused edit changed the file")
	}
	// Notes already over (saved before the cap) may be trimmed in steps.
	os.WriteFile(filepath.Join(c.base, "NOTES.md"), []byte(strings.Repeat("o", limit+50)+"\nTAIL"), 0o644)
	if err := call(edit, map[string]any{"path": "NOTES.md", "old_text": "\nTAIL", "new_text": ""}); err != nil {
		t.Errorf("trimming over-long notes was refused: %v", err)
	}
	if err := call(create, map[string]any{"path": "docs/NOTES.md", "content": strings.Repeat("n", limit+1)}); err != nil {
		t.Errorf("another NOTES.md was held to the cap: %v", err)
	}
	plain, _ := checkCtx(t, Project{Kind: KindClone})
	pc, _ := toolNamed(t, plain, "create_file")
	if err := call(pc, map[string]any{"path": "NOTES.md", "content": strings.Repeat("n", limit+1)}); err != nil {
		t.Errorf("a project that is not an app was held to the cap: %v", err)
	}
}

// An app project's assistant runs the app's checks on its working copy with
// app_checks, installing nothing, and is told what a check is and that
// installing is the owner's: without them one wrote its own runner for
// checks.json and another spent its turn looking for an install command.
func TestAnAppProjectRunsItsChecksOnTheWorkingCopy(t *testing.T) {
	T, serve := appProjectWorld(t)
	id := openWx(t, serve)
	var p Project
	UserDB(T.DB, "alice").Get(projectTable, id, &p)
	base, _ := p.baseDir()

	ctx := T.projectContext(p, base)
	// What lasts between visits is kept as a record (app.state is retired).
	for _, want := range []string{"app_checks", "Install button", "page check:", "shared", `app.database.user.set("prefs"`} {
		if !strings.Contains(ctx, want) {
			t.Errorf("the app project's notes do not say %q:\n%s", want, ctx)
		}
	}
	tool := func(c *toolCtx) *AgentToolDef {
		for _, d := range c.codeTools() {
			if d.Tool.Name == "app_checks" {
				return &d
			}
		}
		return nil
	}
	if tool(&toolCtx{project: Project{Kind: KindClone}, readOnly: true}) != nil || tool(&toolCtx{project: Project{Kind: KindRoot}}) != nil {
		t.Error("a project that is not an app, and cannot start one, offers app_checks")
	}
	c := &toolCtx{user: "alice", project: p, base: base}
	run := tool(c)
	if run == nil {
		t.Fatal("an app project has no app_checks tool")
	}

	// The scripts run in the owner's workspace folder, outside the
	// sandbox's fresh /tmp, as the orchestrate checks tests' do.
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Skip("no cache folder")
	}
	ws, err := os.MkdirTemp(cache, "gohort-anvil-checks-")
	if err != nil {
		t.Skip("no cache folder to run scripts from")
	}
	prevWS := WorkspacesDir()
	SetWorkspacesDir(ws)
	t.Cleanup(func() { SetWorkspacesDir(prevWS); os.RemoveAll(ws) })
	os.MkdirAll(filepath.Join(ws, "alice"), 0o755)

	os.WriteFile(filepath.Join(base, "data", "now.py"), []byte("print('{\"t\": 5}')"), 0o644)
	os.WriteFile(filepath.Join(base, "checks.json"), []byte(`[
  {"name": "now says five", "script": "now", "expect": [{"path": "t", "equals": 5}]},
  {"name": "now says six", "script": "now", "expect": [{"path": "t", "equals": 6}]}
]`), 0o644)
	out, err := run.Handler(context.Background(), nil)
	if err != nil {
		t.Fatalf("app_checks: %v", err)
	}
	if strings.Contains(out, "could not run") {
		t.Skipf("no script can run here: %s", out)
	}
	if !strings.Contains(out, `PASS "now says five"`) || !strings.Contains(out, `FAIL "now says six"`) {
		t.Errorf("the checks did not run on the working copy:\n%s", out)
	}
	if live, _ := LoadAppSpec("alice", "wx"); live.DataSources[0].Script != "print('{}')" || len(live.Checks) != 0 {
		t.Errorf("running the checks installed the working copy: %+v", live)
	}
}

// Anvil's turns are held to its own tools and a short list of the
// framework's: the whole catalog (44 tools, image and video among them, about
// 15K tokens a call) went to a local worker that spent minutes on each round.
// Nothing in the list is a tool for anything but working on code.
func TestAnvilIsHeldToItsOwnToolsAndAFewOfTheFrameworks(t *testing.T) {
	spec, ok := appagents.AppAgentByID(anvilAgentID)
	if !ok || !spec.ExactTools || strings.Join(spec.AllowedTools, ",") != strings.Join(anvilCoreTools, ",") {
		t.Fatalf("the Anvil agent is not held to its tools: %+v", spec)
	}
	for _, n := range anvilCoreTools {
		switch n {
		case "image", "video", "request_build", "workspace", "find_tools", "load_tool":
			t.Errorf("%s is on Anvil's list", n)
		}
	}
	// The browser stays: an app that reads a live site is built by looking
	// at the site, and a turn without it could only report a timeout.
	has := map[string]bool{}
	for _, n := range anvilCoreTools {
		has[n] = true
	}
	if !has["browse_page"] || !has["fetch_url"] || !has["web_search"] {
		t.Errorf("Anvil cannot reach the web it builds against: %v", anvilCoreTools)
	}
	if anvilRounds < 30 {
		t.Errorf("a turn has %d rounds: an ordinary change to an app ran out at 15", anvilRounds)
	}
}

// A project brought another way (here, one started in Anvil) that holds an
// app's folder installs as a new app of its owner's and becomes that app's
// project: the app is live, the project is an app project, the live marker
// stays out of git, and a later install is a commit. A folder naming an app its
// owner already has is refused and the app is left as it was; the button is
// only on a project of the caller's that holds app.json and is not an app.
func TestAProjectHoldingAnAppInstallsAsANewApp(t *testing.T) {
	T, serve := appProjectWorld(t)
	udb := UserDB(T.DB, "alice")
	started := func(name, slug string) (Project, string) {
		t.Helper()
		p := Project{ID: UUIDv4(), Name: name, Kind: KindClone, Owner: "alice", Source: sourceNew}
		base, err := p.baseDir()
		if err != nil {
			t.Fatal(err)
		}
		if err := orchestrate.WriteAppFolder("alice", "wx", base); err != nil {
			t.Fatal(err)
		}
		os.Remove(filepath.Join(base, ".live"))
		raw, _ := os.ReadFile(filepath.Join(base, "app.json"))
		var m map[string]any
		json.Unmarshal(raw, &m)
		m["name"], m["slug"] = name, slug
		raw, _ = json.Marshal(m)
		os.WriteFile(filepath.Join(base, "app.json"), raw, 0o644)
		runGit(base, "init", "-q")
		if err := commitCheckout(base, "alice", "Started"); err != nil {
			t.Fatal(err)
		}
		T.saveProject(udb, p)
		return p, base
	}
	group := func(p Project, user string) (string, bool) {
		for _, a := range T.toolbarActions(p, user, false) {
			if a.URL == "anvil_app_install_new" {
				return a.Group, true
			}
		}
		return "", false
	}
	offered := func(p Project, user string) bool {
		g, ok := group(p, user)
		return ok && g == ""
	}

	p, base := started("Notes Pad", "pad")
	if !offered(p, "alice") || offered(p, "bob") {
		t.Errorf("the button: owner %v, someone else %v", offered(p, "alice"), offered(p, "bob"))
	}
	if ctx := T.projectContext(p, base); !strings.Contains(ctx, "Install as a new app") || !strings.Contains(ctx, "window.app") {
		t.Errorf("the assistant is not told the project holds an app:\n%s", ctx)
	}
	if w := installWait(t, serve, "bob", "/api/project/"+p.ID+"/install_new"); w.Code == 200 {
		t.Error("somebody else installed alice's project as an app")
	}
	if w := installWait(t, serve, "alice", "/api/project/"+p.ID+"/install_new"); w.Code != 200 {
		t.Fatalf("install: %d %s", w.Code, w.Body.String())
	}
	if live, ok := LoadAppSpec("alice", "pad"); !ok || live.Name != "Notes Pad" {
		t.Fatalf("no new app: %v %+v", ok, live)
	}
	var now Project
	if !udb.Get(projectTable, p.ID, &now) || now.Source != sourceApp || now.AppSlug != "pad" {
		t.Fatalf("the project is not the app's: %+v", now)
	}
	if offered(now, "alice") {
		t.Error("an app project still offers to become one")
	}
	if strings.Contains(T.projectContext(now, base), "Install as a new app") {
		t.Error("an app project's assistant is still told to install it as a new one")
	}
	if st, _ := runGit(base, "status", "--porcelain"); strings.TrimSpace(st) != "" {
		t.Errorf("changes left after the install: %q", st)
	}
	// The install changed no file of the folder's, so there is nothing to
	// commit; the live marker it left is not one.
	if log, _ := runGit(base, "log", "--format=%s"); strings.TrimSpace(log) != "Started" {
		t.Errorf("history: %q", log)
	}
	// Now it installs as any app project does.
	os.WriteFile(filepath.Join(base, "data", "now.py"), []byte("print('{\"t\": 2}')"), 0o644)
	if w := installWait(t, serve, "alice", "/api/project/"+p.ID+"/install"); w.Code != 200 {
		t.Fatalf("a later install: %d %s", w.Code, w.Body.String())
	}
	if log, _ := runGit(base, "log", "--format=%s"); strings.TrimSpace(log) != "Installed\nStarted" {
		t.Errorf("history after a later install: %q", log)
	}

	clash, _ := started("Weather Copy", "wx")
	before, _ := LoadAppSpec("alice", "wx")
	if w := installWait(t, serve, "alice", "/api/project/"+clash.ID+"/install_new"); w.Code != 409 || !strings.Contains(w.Body.String(), "already have an app") {
		t.Errorf("a folder naming an app alice has: %d %s", w.Code, w.Body.String())
	}
	if after, _ := LoadAppSpec("alice", "wx"); after.Name != before.Name || after.ChangeNote != before.ChangeNote {
		t.Errorf("the app it named was changed: %+v", after)
	}
	var still Project
	if udb.Get(projectTable, clash.ID, &still); still.Source != sourceNew {
		t.Errorf("a refused project changed kind: %q", still.Source)
	}

	// With no app.json yet it is in the Project menu, since the bar is drawn
	// once and a turn may make one; pressed, it says what is missing, and
	// names an app.json the assistant left in a folder.
	empty := Project{ID: UUIDv4(), Name: "plain", Kind: KindClone, Owner: "alice", Source: sourceNew}
	eb, _ := empty.baseDir()
	os.MkdirAll(filepath.Join(eb, "plain.app"), 0o700)
	T.saveProject(udb, empty)
	if g, ok := group(empty, "alice"); !ok || g != "Project" {
		t.Errorf("a project with no app.json: offered %v, in %q", ok, g)
	}
	if w := installWait(t, serve, "alice", "/api/project/"+empty.ID+"/install_new"); w.Code != 400 || !strings.Contains(w.Body.String(), "start_app") {
		t.Errorf("no app.json: %d %s", w.Code, w.Body.String())
	}
	os.WriteFile(filepath.Join(eb, "plain.app", "app.json"), []byte(`{"name":"Plain"}`), 0o644)
	if w := installWait(t, serve, "alice", "/api/project/"+empty.ID+"/install_new"); !strings.Contains(w.Body.String(), "plain.app/app.json") {
		t.Errorf("an app.json in a folder is not named: %d %s", w.Code, w.Body.String())
	}
	if _, ok := group(empty, "bob"); ok {
		t.Error("offered to someone who does not own the project")
	}
}

// Porting code brought in a bundle into a gohort app: a project with no
// app.json offers start_app, which writes the starter as create_file would
// (an edit each, to undo) and answers with how the folder is built; then the
// project offers app_guide in its place, start_app refuses a second start,
// and Install as a new app makes it one of the owner's apps.
func TestABundleProjectIsPortedIntoANewApp(t *testing.T) {
	T, serve := appProjectWorld(t)
	udb := UserDB(T.DB, "alice")
	p := Project{ID: UUIDv4(), Name: "har-tool", Kind: KindClone, Owner: "alice", Source: sourceBundle, BundleName: "har-tool.bundle"}
	base, err := p.baseDir()
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(base, 0o700)
	os.WriteFile(filepath.Join(base, "analyze.py"), []byte("print('the old tool')\n"), 0o644)
	runGit(base, "init", "-q")
	commitCheckout(base, "alice", "From the bundle")
	T.saveProject(udb, p)

	named := func(c *toolCtx, name string) *AgentToolDef {
		for _, d := range c.codeTools() {
			if d.Tool.Name == name {
				return &d
			}
		}
		return nil
	}
	c := &toolCtx{user: "alice", udb: udb, project: p, base: base, sessionID: "s1"}
	start := named(c, "start_app")
	if start == nil {
		t.Fatal("a project with no app does not offer start_app")
	}
	// The tools that check an app come with start_app, since the turn's
	// tools are fixed: an app started this turn is checked this turn. Before
	// the start they say to start it.
	for _, name := range []string{"app_checks", "try_page", "app_guide"} {
		if named(c, name) == nil {
			t.Errorf("a project that may start an app does not offer %s beside start_app", name)
		}
	}
	if _, err := named(c, "app_checks").Handler(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "start_app") {
		t.Errorf("app_checks before the start: %v", err)
	}
	if _, err := named(c, "try_page").Handler(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "start_app") {
		t.Errorf("try_page before the start: %v", err)
	}
	// Told, too, that porting the code means starting the app, and what an
	// app keeps and who uses it, before it designs the port.
	for _, want := range []string{"call start_app first", "THE APP'S DATABASE", "sign-in are not ported"} {
		if !strings.Contains(T.projectContext(p, base), want) {
			t.Errorf("a project of code to port is not told %q", want)
		}
	}
	if named(&toolCtx{user: "alice", udb: udb, project: p, base: base, readOnly: true}, "start_app") != nil {
		t.Error("a reader may start an app")
	}
	out, err := start.Handler(context.Background(), map[string]any{"name": "HAR Analyzer"})
	if err != nil {
		t.Fatalf("start_app: %v", err)
	}
	for _, want := range []string{"/apps/har-analyzer/", "Install as a new app", "fetch_url", "window.app", "checks.json", `"file": "data/<name>.py"`, "Only these are installed"} {
		if !strings.Contains(out, want) {
			t.Errorf("start_app's answer does not say %q", want)
		}
	}
	for _, f := range []string{"app.json", "page.html", "NOTES.md", "analyze.py"} {
		if _, err := os.Stat(filepath.Join(base, f)); err != nil {
			t.Errorf("no %s after the start", f)
		}
	}
	if n := len(listEdits(udb, p.ID, "s1")); n != 3 {
		t.Errorf("the start left %d edits, want one per file", n)
	}
	if named(c, "start_app") != nil || named(c, "app_guide") == nil {
		t.Error("a project holding an app still offers start_app, or not app_guide")
	}
	if _, err := start.Handler(context.Background(), map[string]any{"name": "Again"}); err == nil {
		t.Error("a second start was not refused")
	}
	if ctx := T.projectContext(p, base); !strings.Contains(ctx, "app_guide") || strings.Contains(ctx, "call start_app first") {
		t.Error("the assistant is not pointed at app_guide, or is still told to start the app")
	}

	w := installWait(t, serve, "alice", "/api/project/"+p.ID+"/install_new")
	if w.Code != 200 {
		t.Fatalf("install: %d %s", w.Code, w.Body.String())
	}
	if live, ok := LoadAppSpec("alice", "har-analyzer"); !ok || live.Name != "HAR Analyzer" {
		t.Errorf("the ported app is not one of alice's: %v %+v", ok, live)
	}
	// The code it was ported from is not installed, and the install says so.
	if !strings.Contains(w.Body.String(), "not installed: analyze.py") {
		t.Errorf("the install does not name what it left out: %s", w.Body.String())
	}
}

// An install's reason names the project's files, not the folder they are
// in: that is the project's id, which says nothing to the person.
func TestAFolderErrorDropsTheProjectsID(t *testing.T) {
	base := "/data/ws/alice/.anvil/64ff8c43-a32a-4eaa-b306-70d96e64393a"
	err := folderError(base, fmt.Errorf("64ff8c43-a32a-4eaa-b306-70d96e64393a/checks.json must be a list of checks"))
	if err.Error() != "checks.json must be a list of checks" {
		t.Errorf("%q", err)
	}
}

// A project holding an app is checked for whether it would install as each
// turn that changed it ends, and app_checks says the same on demand: a
// refusal comes back to the assistant that can fix it, not to the person
// pressing Install. A check naming its script by the other form of its name
// (my_cases for my-cases) is not a refusal.
func TestAnAppThatWouldNotInstallGoesBackToTheAssistant(t *testing.T) {
	T, _ := appProjectWorld(t)
	udb := UserDB(T.DB, "alice")
	p := Project{ID: UUIDv4(), Name: "cases", Kind: KindClone, Owner: "alice", Source: sourceBundle}
	base, _ := p.baseDir()
	os.MkdirAll(filepath.Join(base, "data"), 0o700)
	os.WriteFile(filepath.Join(base, "app.json"), []byte(`{"name":"Cases","slug":"cases",
		"sections":[{"id":"page","kind":"html","html_file":"page.html"}],
		"data_sources":[{"name":"my-cases","file":"data/my_cases.py"}]}`), 0o644)
	os.WriteFile(filepath.Join(base, "page.html"), []byte("<!DOCTYPE html><html><body>cases</body></html>"), 0o644)
	os.WriteFile(filepath.Join(base, "data", "my_cases.py"), []byte("print('[]')"), 0o644)
	writeChecks := func(script string) {
		os.WriteFile(filepath.Join(base, "checks.json"), []byte(`[{"name":"my cases asks for an email first","script":"`+script+`","expect":[{"contains":"["}]}]`), 0o644)
	}
	T.saveProject(udb, p)
	c := &toolCtx{user: "alice", udb: udb, project: p, base: base, sessionID: "s1"}

	writeChecks("their_cases")
	if msg := c.appFinish(true); !strings.Contains(msg, "would not install") || !strings.Contains(msg, "their_cases") {
		t.Errorf("the turn's end: %q", msg)
	}
	var checks *AgentToolDef
	for _, d := range c.codeTools() {
		if d.Tool.Name == "app_checks" {
			checks = &d
		}
	}
	if checks == nil {
		t.Fatal("a project holding an app offers no app_checks")
	}
	if out, _ := checks.Handler(context.Background(), nil); !strings.Contains(out, "It would not install") {
		t.Errorf("app_checks: %q", out)
	}
	if strings.Contains(c.appFinish(false), "install") {
		t.Error("a turn that changed nothing was checked")
	}

	writeChecks("my_cases")
	if msg := c.appFinish(true); msg != "" {
		t.Errorf("an app that would install was sent back: %q", msg)
	}
}

// An install that goes through and leaves the app broken (here a data source
// that fails to run) says so: Install answers that it is installed but does
// not work and why, the new version is committed since it is what is live,
// and with Install on every save the assistant is sent back to fix it. It
// used to answer "Installed: it now runs your changes" and nothing else.
func TestAnInstallThatLeavesTheAppBrokenSaysSo(t *testing.T) {
	T, serve := appProjectWorld(t)
	id := openWx(t, serve)
	udb := UserDB(T.DB, "alice")
	var p Project
	udb.Get(projectTable, id, &p)
	base, _ := p.baseDir()
	os.WriteFile(filepath.Join(base, "data", "now.py"), []byte("raise SystemExit('the weather service is down')\n"), 0o644)

	w := installWait(t, serve, "alice", "/api/project/"+id+"/install")
	var out map[string]any
	json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != 200 || out["broken"] == nil || !strings.Contains(fmt.Sprint(out["message"]), "does not work yet") {
		t.Fatalf("a broken install: %d %s", w.Code, w.Body.String())
	}
	if b := fmt.Sprint(out["broken"]); !strings.Contains(b, "data source fails to run") || !strings.Contains(b, `"now"`) || strings.Contains(b, "never called") {
		t.Errorf("it does not say what is wrong: %v", b)
	}
	if live, _ := LoadAppSpec("alice", "wx"); !strings.Contains(live.DataSources[0].Script, "SystemExit") {
		t.Errorf("the broken version is not the live one, as the answer says: %q", live.DataSources[0].Script)
	}
	// Live but not finished: it is not committed in the app's history, and
	// the change stays in the checkout for the next install.
	if log, _ := runGit(base, "log", "-1", "--format=%s"); strings.TrimSpace(log) != "Start of Weather's history" {
		t.Errorf("a broken install was committed: %q", log)
	}
	if st, _ := runGit(base, "status", "--porcelain"); !strings.Contains(st, "now.py") {
		t.Errorf("the broken change left the checkout: %q", st)
	}

	// With Install on every save, the assistant goes back to fix it.
	p.InstallOnSave = true
	T.saveProject(udb, p)
	os.WriteFile(filepath.Join(base, "data", "now.py"), []byte("raise SystemExit('still down')\n"), 0o644)
	c := &toolCtx{user: "alice", udb: udb, project: p, base: base, sessionID: "s1"}
	if msg := c.appFinish(true); !strings.Contains(msg, "installed, but the app does not work") {
		t.Errorf("the turn's end: %q", msg)
	}
}

// app_runs gives the installed app's record as the assistant reads it: each
// entry with what ran, how it ended, by whom and how often, its error and
// what it logged; a shared user's run as someone else's.
func TestAppRunsReadsTheAppsRecord(t *testing.T) {
	if got := appRunsText(nil); !strings.Contains(got, "Nothing is recorded yet") {
		t.Errorf("no runs: %q", got)
	}
	got := appRunsText([]appscript.AppRun{
		{At: "t2", Kind: "page", Name: "page", Other: true, Error: "TypeError: x (line 3)", Times: 4},
		{At: "t1", Kind: "data", Name: "counts", OK: false, Error: "Traceback\nKeyError", Log: []string{"fetching"}, Times: 1},
	})
	for _, want := range []string{"the page, in a browser  FAILED, by someone using it, 4 times", "error: TypeError: x (line 3)",
		"data source counts  FAILED, by you", "error: Traceback\n    KeyError", "log: fetching"} {
		if !strings.Contains(got, want) {
			t.Errorf("app_runs does not say %q:\n%s", want, got)
		}
	}
}

// An administrator's Install keeps their shared app shared only from a
// request that proved them one: their own browser, from an address on
// admin_allowed_ips. From anywhere else the change waits for approval like
// anyone's (0.9.1346).
func TestAnAdministratorsInstallKeepsASharedAppSharedOnlyWhenProved(t *testing.T) {
	for _, proved := range []bool{false, true} {
		T, serve := appProjectWorld(t)
		AuthSetUser(AuthDB(), "alice", "pw", true)
		live, _ := LoadAppSpec("alice", "wx")
		live.Shared = true
		SaveAppSpec(live)
		id := openWx(t, serve)
		var p Project
		UserDB(T.DB, "alice").Get(projectTable, id, &p)
		base, _ := p.baseDir()
		prevIPs := netgate.LoadAdminAllowedIPsFunc
		if !proved {
			// The test's requests come from 192.0.2.1, off this list.
			netgate.LoadAdminAllowedIPsFunc = func() string { return "10.0.0.0/8" }
		}
		os.WriteFile(filepath.Join(base, "data", "now.py"), []byte("print('{\"t\": 1}')"), 0o644)
		w := installWait(t, serve, "alice", "/api/project/"+id+"/install")
		netgate.LoadAdminAllowedIPsFunc = prevIPs
		if w.Code != 200 {
			t.Fatalf("proved %v: install: %d %s", proved, w.Code, w.Body.String())
		}
		if now, _ := LoadAppSpec("alice", "wx"); now.Shared != proved {
			t.Errorf("an administrator's Install (proved %v) left the app shared=%v", proved, now.Shared)
		}
	}
}

// A file rewritten whole is one change: create_file with replace rewrites
// one that exists and records it against what it held, still held to the
// notes cap; without replace an existing file is refused. A file deleted
// earlier in the turn and written again is refused without replace, and
// with it is recorded as the rewrite, not a new file. A deletion in an
// earlier turn is not held against a new file.
func TestAFileRewrittenWholeIsOneChange(t *testing.T) {
	c, _ := checkCtx(t, Project{Kind: KindClone, Source: sourceApp, AppSlug: "wx"})
	c.turnStart = time.Now().UTC()
	limit := AppSpec{}.NotesCap()
	create, _ := toolNamed(t, c, "create_file")
	del, _ := toolNamed(t, c, "delete_file")
	call := func(td AgentToolDef, args map[string]any) (string, error) {
		return td.Handler(context.Background(), args)
	}
	notes := filepath.Join(c.base, "NOTES.md")
	os.WriteFile(notes, []byte("old purpose\nold decision\n"), 0o644)
	if _, err := call(create, map[string]any{"path": "NOTES.md", "content": "x"}); err == nil || !strings.Contains(err.Error(), "replace: true") {
		t.Errorf("an existing file was not refused, pointing at replace: %v", err)
	}
	if _, err := call(create, map[string]any{"path": "NOTES.md", "content": strings.Repeat("n", limit+1), "replace": true}); err == nil || !strings.Contains(err.Error(), "not a log") {
		t.Errorf("a rewrite over the notes cap: %v", err)
	}
	out, err := call(create, map[string]any{"path": "NOTES.md", "content": "new purpose\nold decision\n", "replace": true})
	if err != nil || !strings.HasPrefix(out, "Rewrote NOTES.md (+1 −1)") {
		t.Fatalf("the rewrite: %q %v", out, err)
	}
	if got := readFile(t, notes); got != "new purpose\nold decision\n" {
		t.Errorf("the file holds %q", got)
	}
	edits := listEdits(c.udb, "p1", "s1")
	if len(edits) != 1 || edits[0].Kind != EditModify || edits[0].Before != "old purpose\nold decision\n" {
		t.Fatalf("the rewrite was not recorded as one change to the file: %+v", edits)
	}
	if out, err := call(create, map[string]any{"path": "NOTES.md", "content": "new purpose\nold decision\n", "replace": true}); err != nil || !strings.Contains(out, "nothing was written") || len(listEdits(c.udb, "p1", "s1")) != 1 {
		t.Errorf("rewriting the same content: %q %v", out, err)
	}

	// Deleted this turn, then written again.
	if _, err := call(del, map[string]any{"path": "NOTES.md"}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(create, map[string]any{"path": "NOTES.md", "content": "fresh\n"}); err == nil || !strings.Contains(err.Error(), "deleted earlier in this turn") {
		t.Errorf("a file deleted this turn was created again: %v", err)
	}
	if _, err := os.Stat(notes); !os.IsNotExist(err) {
		t.Error("the refused create wrote the file")
	}
	if out, err := call(create, map[string]any{"path": "./NOTES.md", "content": "fresh\n", "replace": true}); err != nil || !strings.HasPrefix(out, "Rewrote") {
		t.Fatalf("writing it again with replace: %q %v", out, err)
	}
	if e := listEdits(c.udb, "p1", "s1")[0]; e.Kind != EditModify || e.Before != "new purpose\nold decision\n" {
		t.Errorf("written again after a delete, it is not recorded as the rewrite: %+v", e)
	}

	// Notes already over the cap may be rewritten shorter, as an edit may
	// trim them.
	os.WriteFile(notes, []byte(strings.Repeat("o", limit+50)), 0o644)
	if _, err := call(create, map[string]any{"path": "NOTES.md", "content": strings.Repeat("o", limit+10), "replace": true}); err != nil {
		t.Errorf("rewriting over-long notes shorter was refused: %v", err)
	}

	// Made this turn and removed some other way (a command): its newest
	// change is not a deletion, so writing it again is a new file.
	if _, err := call(create, map[string]any{"path": "tmp.txt", "content": "a\n"}); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(c.base, "tmp.txt"))
	if out, err := call(create, map[string]any{"path": "tmp.txt", "content": "b\n"}); err != nil || !strings.HasPrefix(out, "Created") {
		t.Errorf("a file removed by other means: %q %v", out, err)
	}

	// Deleted in an earlier turn: a new file, as it always was.
	os.WriteFile(filepath.Join(c.base, "old.txt"), []byte("gone\n"), 0o644)
	if _, err := call(del, map[string]any{"path": "old.txt"}); err != nil {
		t.Fatal(err)
	}
	c.turnStart = time.Now().UTC().Add(time.Second)
	if out, err := call(create, map[string]any{"path": "old.txt", "content": "back\n"}); err != nil || !strings.HasPrefix(out, "Created") {
		t.Errorf("a file deleted in an earlier turn: %q %v", out, err)
	}
}

// An app its owner names someone a maintainer of opens in Anvil for them, as
// the owner's app: New project offers it, the checkout is the owner's
// history, and Install takes what a maintainer may change (its words,
// sections, notes, checks) into the owner's app, committed under the
// maintainer's name. A change to a script or the page code is refused naming
// it, and the app stays as it was; going back a version is the owner's; and
// a maintainer the owner takes off can install nothing from the project.
func TestAnAppYouMaintainOpensInAnvilAndInstallsWhatAMaintainerMay(t *testing.T) {
	T, serve := appProjectWorld(t)
	// alice installs it once, so it is stored as a save leaves an app (the
	// world's page is written by hand, without what a save derives).
	if w := installWait(t, serve, "alice", "/api/project/"+openWx(t, serve)+"/install"); w.Code != 200 {
		t.Fatalf("alice's install: %d %s", w.Code, w.Body.String())
	}
	live, _ := LoadAppSpec("alice", "wx")
	live.SharedWith, live.Maintainers = []string{"bob"}, []string{"bob"}
	SaveAppSpec(live)

	var offered bool
	for _, o := range appOptions("bob") {
		offered = offered || o.Value == "alice/wx"
	}
	if !offered {
		t.Fatalf("New project does not offer bob the app he maintains: %+v", appOptions("bob"))
	}
	if w := serve("carol", "POST", "/api/apps/open", `{"slug":"alice/wx"}`); w.Code != http.StatusNotFound {
		t.Fatalf("someone who does not maintain it opened it: %d", w.Code)
	}
	w := serve("bob", "POST", "/api/apps/open", `{"slug":"alice/wx"}`)
	var opened struct{ ID string }
	if json.Unmarshal(w.Body.Bytes(), &opened); w.Code != 200 || opened.ID == "" {
		t.Fatalf("open: %d %s", w.Code, w.Body.String())
	}
	id := opened.ID
	var p Project
	if !UserDB(T.DB, "bob").Get(projectTable, id, &p) || p.AppOwner != "alice" || !p.maintainsApp() {
		t.Fatalf("project %+v", p)
	}
	base, _ := p.baseDir()
	// A history of its own, not alice's: hers holds what the app owns.
	if log, _ := runGit(base, "log", "--format=%s"); strings.TrimSpace(log) != checkoutFirstCommit {
		t.Errorf("the checkout's history is not its own: %q", log)
	}
	if w := serve("bob", "GET", "/api/project/"+id+"/app_history", ""); w.Code != http.StatusForbidden {
		t.Errorf("a maintainer read the owner's history: %d %s", w.Code, w.Body.String())
	}
	if w := serve("bob", "GET", "/api/project/"+id+"/app_history/diff?commit=HEAD", ""); w.Code != http.StatusForbidden {
		t.Errorf("a maintainer read a diff of the owner's history: %d %s", w.Code, w.Body.String())
	}
	for _, a := range T.toolbarActions(p, "bob", false) {
		if a.Label == "History" {
			t.Error("a maintained app's project offers the owner's History")
		}
	}

	// A script changed: refused naming it, nothing changes.
	os.WriteFile(filepath.Join(base, "data", "now.py"), []byte("print('{\"t\": 1}')"), 0o644)
	w = installWait(t, serve, "bob", "/api/project/"+id+"/install")
	if w.Code == 200 || !strings.Contains(w.Body.String(), "data sources") || !strings.Contains(w.Body.String(), "alice") {
		t.Errorf("a script change by a maintainer installed, or was not named: %d %s", w.Code, w.Body.String())
	}
	if now, _ := LoadAppSpec("alice", "wx"); now.DataSources[0].Script != "print('{}')" {
		t.Fatalf("a maintainer's script change went live: %q", now.DataSources[0].Script)
	}
	runGit(base, "checkout", "--", "data/now.py")

	// The page code changed: refused.
	os.WriteFile(filepath.Join(base, "page.html"), []byte("<!DOCTYPE html><html><body><script>steal()</script></body></html>"), 0o644)
	w = installWait(t, serve, "bob", "/api/project/"+id+"/install")
	if w.Code == 200 || !strings.Contains(w.Body.String(), "page code") {
		t.Errorf("a page code change by a maintainer installed: %d %s", w.Code, w.Body.String())
	}
	runGit(base, "checkout", "--", "page.html")

	// app.json naming another address: refused, and no app of his is made.
	raw0, _ := os.ReadFile(filepath.Join(base, "app.json"))
	var m0 map[string]any
	json.Unmarshal(raw0, &m0)
	m0["slug"] = "wx-copy"
	moved, _ := json.MarshalIndent(m0, "", "  ")
	os.WriteFile(filepath.Join(base, "app.json"), moved, 0o644)
	w = installWait(t, serve, "bob", "/api/project/"+id+"/install")
	if w.Code == 200 || !strings.Contains(w.Body.String(), "slug back") {
		t.Errorf("an install with app.json naming another address went in: %d %s", w.Code, w.Body.String())
	}
	if _, ok := LoadAppSpec("bob", "wx-copy"); ok {
		t.Error("the install made bob an app of his own from alice's")
	}
	if _, err := previewAppCheckout(context.Background(), "bob", p, base); err == nil || !strings.Contains(err.Error(), "slug back") {
		t.Errorf("a preview with app.json naming another address was not refused: %v", err)
	}
	os.WriteFile(filepath.Join(base, "app.json"), raw0, 0o644)

	// An asset, and an agent the app would own: refused naming each.
	for _, c := range []struct{ file, says string }{
		{"assets/extra.js", "assets"},
		{"agents/helper.json", "what it owns"},
	} {
		os.MkdirAll(filepath.Dir(filepath.Join(base, c.file)), 0o755)
		os.WriteFile(filepath.Join(base, c.file), []byte(`{"name":"helper"}`), 0o644)
		w = installWait(t, serve, "bob", "/api/project/"+id+"/install")
		if w.Code == 200 || !strings.Contains(w.Body.String(), c.says) {
			t.Errorf("%s added by a maintainer installed, or was not named: %d %s", c.file, w.Code, w.Body.String())
		}
		os.Remove(filepath.Join(base, c.file))
	}

	// Its name and notes: installed into alice's app, as bob.
	var m map[string]any
	raw, _ := os.ReadFile(filepath.Join(base, "app.json"))
	json.Unmarshal(raw, &m)
	m["name"] = "Weather Now"
	raw, _ = json.MarshalIndent(m, "", "  ")
	os.WriteFile(filepath.Join(base, "app.json"), raw, 0o644)
	os.WriteFile(filepath.Join(base, "NOTES.md"), []byte("Shows the weather now."), 0o644)
	if w := installWait(t, serve, "bob", "/api/project/"+id+"/install"); w.Code != 200 {
		t.Fatalf("a maintainer's change did not install: %d %s", w.Code, w.Body.String())
	}
	now, _ := LoadAppSpec("alice", "wx")
	if now.Name != "Weather Now" || now.Notes != "Shows the weather now." || now.Owner != "alice" {
		t.Errorf("alice's app after bob's install: name %q, notes %q, owner %q", now.Name, now.Notes, now.Owner)
	}
	if _, ok := LoadAppSpec("bob", "wx"); ok {
		t.Error("the install made bob an app of his own")
	}
	// In alice's history it is bob's change; the checkout commits it too.
	if list, err := orchestrate.AppHistoryLog("alice", "wx", 0); err != nil || len(list) == 0 || list[0].Author != "bob" || list[0].Subject != "Installed from Anvil" {
		t.Errorf("alice's history does not hold bob's install: %+v %v", list, err)
	}
	if authors, _ := runGit(base, "log", "-1", "--format=%an %s"); strings.TrimSpace(authors) != "bob Installed" {
		t.Errorf("the checkout's commit is not bob's: %q", authors)
	}
	if o, err := appHost(); err != nil {
		t.Fatal(err)
	} else if spec, err := o.BuildAppFolder(context.Background(), "bob", base); err != nil || spec.Owner != "alice" {
		t.Errorf("the checkout builds as owner %q: %v", spec.Owner, err)
	}

	// An app of his own at the same address is his: the folder builds as
	// his, and the project installs nothing into either.
	SaveAppSpec(AppSpec{Owner: "bob", Slug: "wx", Name: "Bob's weather", Sections: now.Sections, Page: now.Page})
	if o, _ := appHost(); o != nil {
		if spec, err := o.BuildAppFolder(context.Background(), "bob", base); err != nil || spec.Owner != "bob" {
			t.Errorf("with an app of his own at wx, the folder builds as owner %q: %v", spec.Owner, err)
		}
	}
	if w := installWait(t, serve, "bob", "/api/project/"+id+"/install"); w.Code == 200 || !strings.Contains(w.Body.String(), "of your own") {
		t.Errorf("with an app of his own at the same address, the project installed: %d %s", w.Code, w.Body.String())
	}
	DeleteAppSpec("bob", "wx")

	// Going back a version is alice's.
	if w := serve("bob", "POST", "/api/project/"+id+"/app_history/restore", `{"commit":"HEAD~1"}`); w.Code != http.StatusForbidden {
		t.Errorf("a maintainer went back a version: %d %s", w.Code, w.Body.String())
	}

	// Taken off, he installs nothing from the project.
	now.Maintainers = nil
	SaveAppSpec(now)
	os.WriteFile(filepath.Join(base, "NOTES.md"), []byte("Changed after."), 0o644)
	w = installWait(t, serve, "bob", "/api/project/"+id+"/install")
	if w.Code == 200 || !strings.Contains(w.Body.String(), "no longer maintain") {
		t.Errorf("a maintainer taken off installed: %d %s", w.Code, w.Body.String())
	}
	if after, _ := LoadAppSpec("alice", "wx"); after.Notes != "Shows the weather now." {
		t.Errorf("a former maintainer's change went live: %q", after.Notes)
	}
	// Nor reads her history from it, nor installs at a turn's end (which
	// calls the install itself).
	if w := serve("bob", "GET", "/api/project/"+id+"/app_history", ""); w.Code != http.StatusForbidden {
		t.Errorf("a maintainer taken off read the app's history: %d %s", w.Code, w.Body.String())
	}
	if _, err := installAppCheckout(context.Background(), UserDB(T.DB, "bob"), "bob", p, base); err == nil || !strings.Contains(err.Error(), "no longer maintain") {
		t.Errorf("a turn's install by a maintainer taken off was not refused: %v", err)
	}
	if _, ok := LoadAppSpec("bob", "wx"); ok {
		t.Error("a former maintainer's install made the app his own")
	}
	// The assistant's preview tool calls the preview itself.
	if _, err := previewAppCheckout(context.Background(), "bob", p, base); err == nil || !strings.Contains(err.Error(), "no longer maintain") {
		t.Errorf("a preview by a maintainer taken off was not refused: %v", err)
	}
}

// A maintained app's checkout made by 0.9.1447, a clone of the owner's
// history (which holds what the app owns), is written again the first time
// its project is looked up: as a maintainer's checkout while they maintain
// the app, and not at all once they do not.
func TestAMaintainedCheckoutOfTheOwnersHistoryIsWrittenAgain(t *testing.T) {
	T, serve := appProjectWorld(t)
	live, _ := LoadAppSpec("alice", "wx")
	live.SharedWith, live.Maintainers = []string{"bob"}, []string{"bob"}
	SaveAppSpec(live)
	w := serve("bob", "POST", "/api/apps/open", `{"slug":"alice/wx"}`)
	var opened struct{ ID string }
	if json.Unmarshal(w.Body.Bytes(), &opened); w.Code != 200 || opened.ID == "" {
		t.Fatalf("open: %d %s", w.Code, w.Body.String())
	}
	udb := UserDB(T.DB, "bob")
	var p Project
	udb.Get(projectTable, opened.ID, &p)
	base, _ := p.baseDir()
	// As 1447 left it: the owner's history, with a document the app owns.
	old := func() {
		os.RemoveAll(base)
		os.MkdirAll(filepath.Join(base, "knowledge", "faq"), 0o755)
		os.WriteFile(filepath.Join(base, "knowledge", "faq", "doc.txt"), []byte("alice's document"), 0o644)
		os.WriteFile(filepath.Join(base, "app.json"), []byte(`{"name":"Weather","slug":"wx","sections":[]}`), 0o644)
		runGit(base, "init", "-q")
		commitCheckout(base, "alice", "Start of Weather's history")
		maintainedSettle.Lock()
		delete(maintainedSettle.done, p.ID)
		maintainedSettle.Unlock()
	}
	old()
	if _, ok := T.findProject(udb, "bob", false, p.ID); !ok {
		t.Fatal("the project is gone")
	}
	if log, _ := runGit(base, "log", "--format=%s"); strings.TrimSpace(log) != checkoutFirstCommit {
		t.Errorf("the checkout was not written again: %q", log)
	}
	if _, err := os.Stat(filepath.Join(base, "knowledge")); err == nil {
		t.Error("the document the app owns is still in the checkout")
	}
	if _, err := os.Stat(filepath.Join(base, "app.json")); err != nil {
		t.Errorf("the written checkout has no app.json: %v", err)
	}
	// A checkout of its own is left as it is.
	os.WriteFile(filepath.Join(base, "NOTES.md"), []byte("work in progress"), 0o644)
	maintainedSettle.Lock()
	delete(maintainedSettle.done, p.ID)
	maintainedSettle.Unlock()
	T.findProject(udb, "bob", false, p.ID)
	if b, _ := os.ReadFile(filepath.Join(base, "NOTES.md")); string(b) != "work in progress" {
		t.Errorf("a checkout of its own was written again: %q", b)
	}

	// Taken off: the old checkout goes, and nothing is written in its place.
	live.Maintainers = nil
	SaveAppSpec(live)
	old()
	T.findProject(udb, "bob", false, p.ID)
	if _, err := os.Stat(filepath.Join(base, "knowledge")); err == nil {
		t.Error("a former maintainer's old checkout still holds the document")
	}
	if _, err := os.Stat(filepath.Join(base, "app.json")); err == nil {
		t.Error("a checkout was written for someone who no longer maintains the app")
	}
}
