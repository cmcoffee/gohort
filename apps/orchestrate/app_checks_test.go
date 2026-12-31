package orchestrate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appcheck"
	"github.com/cmcoffee/gohort/core/appdraft"
	"github.com/cmcoffee/gohort/core/appstores"
	"github.com/cmcoffee/gohort/core/bgrun"
	"github.com/cmcoffee/gohort/core/recquery"
	"github.com/cmcoffee/gohort/tools/appscript"
)

const totalScript = "import os, json\nrecs = json.loads(os.environ.get('records', '[]'))\nprint(json.dumps({'total': sum(r.get('hours', 0) for r in recs)}))\n"

func totalCheck(want int) map[string]any {
	return map[string]any{"name": "totals the hours", "script": "total",
		"records": []any{map[string]any{"hours": 3}, map[string]any{"hours": 4}},
		"expect":  []any{map[string]any{"path": "total", "equals": want}}}
}

// checksTestApp makes an app whose data source totals its records' hours,
// with a check that it does, or skips where no script can run.
func checksTestApp(t *testing.T) *chatTurn {
	t.Helper()
	turn, _ := folderTestTurn(t)
	// A sandboxed script runs in its owner's workspace folder, and the
	// sandbox mounts a fresh /tmp over the host's, so the workspaces live
	// outside it, as the flows tests' do.
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Skip("no cache folder")
	}
	ws, err := os.MkdirTemp(cache, "gohort-app-checks-")
	if err != nil {
		t.Skip("no cache folder to run scripts from")
	}
	prevWS := WorkspacesDir()
	SetWorkspacesDir(ws)
	t.Cleanup(func() { SetWorkspacesDir(prevWS); os.RemoveAll(ws) })
	if err := os.MkdirAll(filepath.Join(ws, turn.user), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := turn.appDefCreateOrUpdate(map[string]any{
		"name": "Hours",
		"sections": []any{
			map[string]any{"id": "entry", "kind": "form", "fields": []any{map[string]any{"field": "hours"}}},
			map[string]any{"id": "sum", "kind": "display", "source_script": "total", "pairs": []any{map[string]any{"label": "Total", "field": "total"}}},
		},
		"data_sources": []any{map[string]any{"name": "total", "script": totalScript}},
		"checks":       []any{totalCheck(7)},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "could not run") {
		t.Skipf("no script can run here: %s", out)
	}
	if !strings.Contains(out, `PASS "totals the hours"`) {
		t.Fatalf("the check did not pass on create:\n%s", out)
	}
	makeLive(t, turn, "hours")
	return turn
}

func storedScript(t *testing.T, owner string) string {
	spec, _ := LoadAppSpec(owner, "hours")
	if len(spec.DataSources) == 0 {
		return ""
	}
	return spec.DataSources[0].Script
}

// A change that breaks a check that passed is refused, and the app keeps
// serving what it was. Changing the check with the feature, on purpose, is
// not refused.
func TestASaveThatBreaksAPassingCheckIsRefused(t *testing.T) {
	turn := checksTestApp(t)
	doubled := strings.Replace(totalScript, "sum(", "2 * sum(", 1)
	_, err := turn.appDefCreateOrUpdate(map[string]any{"id": "hours",
		"data_sources": []any{map[string]any{"name": "total", "script": doubled}}}, true)
	if err == nil || !strings.Contains(err.Error(), "breaks a check") || !strings.Contains(err.Error(), "totals the hours") {
		t.Fatalf("a change that broke the check was not refused by name: %v", err)
	}
	if storedScript(t, "u") != totalScript {
		t.Fatal("the refused change was saved")
	}
	// The feature changed on purpose, and the check with it.
	out, err := turn.appDefCreateOrUpdate(map[string]any{"id": "hours",
		"data_sources": []any{map[string]any{"name": "total", "script": doubled}},
		"checks":       []any{totalCheck(14)}}, true)
	if err != nil || !strings.Contains(out, `PASS "totals the hours"`) {
		t.Fatalf("a feature changed with its check was refused: %v\n%s", err, out)
	}
}

// A new check that fails is reported, not refused: it describes something not
// built yet. A check naming a script the app no longer has refuses the save
// that dropped it.
func TestANewFailingCheckIsReportedAndADroppedScriptIsRefused(t *testing.T) {
	turn := checksTestApp(t)
	wrong := totalCheck(99)
	wrong["name"] = "counts to ninety-nine"
	out, err := turn.appDefCreateOrUpdate(map[string]any{"id": "hours", "checks": []any{totalCheck(7), wrong}}, true)
	if err != nil || !strings.Contains(out, `FAIL "counts to ninety-nine"`) || !strings.Contains(out, `PASS "totals the hours"`) {
		t.Fatalf("a new failing check was not reported beside the passing one: %v\n%s", err, out)
	}
	_, err = turn.appDefCreateOrUpdate(map[string]any{"id": "hours", "data_sources": []any{}, "confirm_rewrite": true}, true)
	if err == nil || !strings.Contains(err.Error(), "is not one of the app's data sources or actions") {
		t.Fatalf("dropping a script a check runs was not refused naming it: %v", err)
	}
}

// app_def test runs the checks and reports each.
func TestAppDefTestRunsTheChecks(t *testing.T) {
	turn := checksTestApp(t)
	out, err := turn.appDefTest(map[string]any{"id": "hours"})
	if err != nil || !strings.Contains(out, `PASS "totals the hours"`) || !strings.Contains(out, "1 passed, 0 failed") {
		t.Fatalf("test did not report the check: %v\n%s", err, out)
	}
}

// The checks travel in the app's folder as checks.json, out and back.
func TestChecksTravelInTheAppFolder(t *testing.T) {
	spec := AppSpec{Slug: "hours", Name: "Hours", Owner: "u", Sections: json.RawMessage(`[{"id":"s","kind":"empty"}]`)}
	if err := json.Unmarshal([]byte(`[{"name":"totals","script":"total","expect":[{"path":"total","equals":7}]}]`), &spec.Checks); err != nil {
		t.Fatal(err)
	}
	turn, ws := folderTestTurn(t)
	dir := ws + "/hours.app"
	if _, err := writeAppFolder(dir, spec, nil, "/apps/hours/"); err != nil {
		t.Fatal(err)
	}
	args, _, err := turn.appFolderRead(dir, "hours.app")
	if err != nil {
		t.Fatal(err)
	}
	got, err := appChecksArg(args["checks"])
	if err != nil || len(got) != 1 || got[0].Name != "totals" {
		t.Fatalf("checks.json did not come back: %+v %v", got, err)
	}
}

// A check this save changes and that fails is reported, not refused: the
// feature changed on purpose and the check describes where it is going.
func TestAChangedFailingCheckIsReportedNotRefused(t *testing.T) {
	turn := checksTestApp(t)
	out, err := turn.appDefCreateOrUpdate(map[string]any{"id": "hours", "checks": []any{totalCheck(15)}}, true)
	if err != nil || !strings.Contains(out, `FAIL "totals the hours"`) {
		t.Fatalf("a changed check that fails should be reported, not refused: %v\n%s", err, out)
	}
}

// A check's run is held to what a check may do: a script that runs an agent
// is told it is in a check, rather than running it.
func TestACheckRunIsHeldToTheCheckRules(t *testing.T) {
	turn := checksTestApp(t)
	agentScript := "import json\nfrom gohort import run_agent\ntry:\n    run_agent('hi')\n    print(json.dumps({'r': 'ran'}))\nexcept Exception as e:\n    print(json.dumps({'r': str(e)}))\n"
	out, err := turn.appDefCreateOrUpdate(map[string]any{"id": "hours",
		"data_sources": []any{map[string]any{"name": "total", "script": totalScript},
			map[string]any{"name": "helper", "script": agentScript, "capabilities": []any{"run_agent"}}},
		"checks": []any{totalCheck(7), map[string]any{"name": "is held to the check", "script": "helper",
			"expect": []any{map[string]any{"path": "r", "contains": "not in a check"}}}}}, true)
	if err != nil || !strings.Contains(out, `PASS "is held to the check"`) {
		t.Fatalf("a check run was not held to the check rules: %v\n%s", err, out)
	}
}

// fakeBrowser stands in for the browser: each load must carry a live page
// check's scratch token, and a see step holds when the version loaded has
// that text in its sections: the one a preview cookie names (a draft's, or
// the version before an edit, as the app's preview serves it), else the app
// as stored now.
func fakeBrowser(t *testing.T, owner, slug string) *int {
	t.Helper()
	prevB, prevAddr, prevPC := BrowserCheckPage, WebListenAddr, appdraft.PreviewCookie
	t.Cleanup(func() { BrowserCheckPage, WebListenAddr, appdraft.PreviewCookie = prevB, prevAddr, prevPC })
	WebListenAddr = "127.0.0.1:9"
	var mu sync.Mutex
	previewed := map[string]AppSpec{}
	appdraft.PreviewCookie = func(editor string, spec AppSpec) (PageCheckCookie, bool) {
		mu.Lock()
		defer mu.Unlock()
		id := fmt.Sprint(len(previewed) + 1)
		previewed[id] = spec
		return PageCheckCookie{Name: "test_preview", Value: id}, true
	}
	loads := 0
	BrowserCheckPage = func(target string, cookies []PageCheckCookie, probe string, _ bool) (*PageCheckReport, error) {
		loads++
		scratch := false
		for _, c := range cookies {
			if c.Name == appscript.CheckScratchCookie {
				_, scratch = appscript.CheckScratchFor(c.Value)
			}
		}
		if !scratch {
			t.Errorf("a page check loaded %s without a live scratch store", target)
		}
		steps, ok := appcheck.DecodeStepsProbe(probe)
		if !ok {
			t.Fatalf("the probe is not a page check's steps: %q", probe)
		}
		spec, _ := LoadAppSpec(owner, slug)
		for _, c := range cookies {
			if c.Name == "test_preview" {
				mu.Lock()
				spec = previewed[c.Value]
				mu.Unlock()
			}
		}
		res := appcheck.StepsResult{OK: true}
		for i, st := range steps {
			if st.See != "" && !strings.Contains(string(spec.Sections), st.See) {
				res = appcheck.StepsResult{Step: i + 1, Saw: "the page shows: " + string(spec.Sections)}
				break
			}
		}
		b, _ := json.Marshal(res)
		return &PageCheckReport{ProbeJSON: string(b)}, nil
	}
	return &loads
}

func seeCheck(name, text string) map[string]any {
	return map[string]any{"name": name, "steps": []any{map[string]any{"see": text}}}
}

func pageApp(t *testing.T, title string) *chatTurn {
	t.Helper()
	turn, _ := folderTestTurn(t)
	if _, err := turn.appDefCreateOrUpdate(map[string]any{"name": "Board",
		"sections": []any{map[string]any{"id": "list", "kind": "table", "title": title, "empty_text": "None yet.", "columns": []any{map[string]any{"field": "item"}}}},
		"checks":   []any{seeCheck("shows the list", "Shopping")}}, false); err != nil {
		t.Fatal(err)
	}
	makeLive(t, turn, "board")
	return turn
}

func retitle(t *testing.T, turn *chatTurn, title string, checks ...map[string]any) (string, error) {
	t.Helper()
	args := map[string]any{"id": "board", "sections": []any{map[string]any{"id": "list", "kind": "table", "title": title, "empty_text": "None yet.", "columns": []any{map[string]any{"field": "item"}}}}}
	if len(checks) > 0 {
		var list []any
		for _, c := range checks {
			list = append(list, c)
		}
		args["checks"] = list
	}
	return turn.appDefCreateOrUpdate(args, true)
}

// A page check runs on the saved version as served. A change that breaks
// one that passed puts the previous version back to serve and is refused; a
// check changed with its feature is not.
func TestAPageCheckThisSaveBreaksRollsItBack(t *testing.T) {
	loads := fakeBrowser(t, "u", "board")
	turn := pageApp(t, "Shopping")
	if *loads == 0 {
		t.Fatal("the page check did not run on create")
	}
	_, err := retitle(t, turn, "Groceries")
	if err == nil || !strings.Contains(err.Error(), "ROLLED BACK") || !strings.Contains(err.Error(), "shows the list") {
		t.Fatalf("a change that broke a passing page check was not rolled back: %v", err)
	}
	if spec, _ := turnApp(turn, "board"); !strings.Contains(string(spec.Sections), "Shopping") {
		t.Fatalf("the previous version is not back after the roll back: %s", spec.Sections)
	}
	out, err := retitle(t, turn, "Groceries", seeCheck("shows the list", "Groceries"))
	if err != nil || !strings.Contains(out, `PASS "shows the list"`) {
		t.Fatalf("a feature changed with its page check was refused: %v\n%s", err, out)
	}
	if spec, _ := turnApp(turn, "board"); !strings.Contains(string(spec.Sections), "Groceries") {
		t.Errorf("the accepted change is not saved: %s", spec.Sections)
	}
}

// A page check already failing, or new and failing, is reported and the save
// stands; with no browser a page check does not run and blocks nothing.
func TestAFailingPageCheckThatWasFailingDoesNotBlock(t *testing.T) {
	fakeBrowser(t, "u", "board")
	turn := pageApp(t, "Shopping")
	out, err := retitle(t, turn, "Shopping", seeCheck("shows the list", "Shopping"), seeCheck("shows the total", "Total"))
	if err != nil || !strings.Contains(out, `FAIL "shows the total"`) {
		t.Fatalf("a new failing page check was not reported: %v\n%s", err, out)
	}
	out, err = retitle(t, turn, "Shopping list", seeCheck("shows the list", "Shopping"), seeCheck("shows the total", "Total"))
	if err != nil || !strings.Contains(out, `FAIL "shows the total"`) {
		t.Fatalf("a page check that was already failing blocked the save: %v\n%s", err, out)
	}
	if spec, _ := turnApp(turn, "board"); !strings.Contains(string(spec.Sections), "Shopping list") {
		t.Fatalf("the save stood in name only: the previous version is serving: %s", spec.Sections)
	}
	BrowserCheckPage = nil
	out, err = retitle(t, turn, "Shopping list 2", seeCheck("shows the list", "Shopping"), seeCheck("shows the total", "Total"))
	if err != nil || !strings.Contains(out, "not run") {
		t.Fatalf("with no browser a page check blocked the save or said nothing: %v\n%s", err, out)
	}
}

// A check gives the app's shared collections what they hold for its run, and
// names who the run is for, so an app whose actions work on shared records is
// tested on them (not on a second path through its records written for the
// checks), and a rule that differs by person is tested for each. A check
// naming a collection the app does not declare is refused.
func TestACheckSeedsSharedCollectionsAndNamesItsCaller(t *testing.T) {
	turn := checksTestApp(t)
	// The caller a check names is a value for its script, not who it runs
	// as: a file store that gives each person their own folder must hand over
	// the folder of whoever runs the check, never the named caller's.
	var callers []string
	prevStores := appstores.Provider
	appstores.Provider = callerRecorder{callers: &callers}
	t.Cleanup(func() { appstores.Provider = prevStores })
	mine := "import os, json\nshared = json.loads(os.environ.get('shared', '{}'))\n" +
		"ups = shared.get('updates', [])\n" +
		"print(json.dumps({'mine': len([u for u in ups if u.get('by') == os.environ.get('caller')]), 'all': len(ups), " +
		"'role': os.environ.get('caller_role', ''), 'first': ups[0]['id'] if ups else ''}))\n"
	ups := []any{map[string]any{"by": "sam", "text": "a"}, map[string]any{"by": "ana", "text": "b"}, map[string]any{"by": "sam", "text": "c"}}
	check := map[string]any{"name": "counts the caller's updates", "script": "mine",
		"shared": map[string]any{"updates": ups},
		"inputs": map[string]any{"caller": "sam", "caller_role": "manager"},
		"expect": []any{
			map[string]any{"path": "all", "equals": 3},
			map[string]any{"path": "mine", "equals": 2},
			map[string]any{"path": "role", "equals": "manager"},
			map[string]any{"path": "first", "equals": "updates-1"},
		}}
	out, err := turn.appDefCreateOrUpdate(map[string]any{"id": "hours",
		"shared_collections": []any{"updates"},
		"data_sources":       []any{map[string]any{"name": "total", "script": totalScript}, map[string]any{"name": "mine", "script": mine}},
		"checks":             []any{totalCheck(7), check}}, true)
	if err != nil || !strings.Contains(out, `PASS "counts the caller's updates"`) {
		t.Fatalf("a check on seeded shared records, as a named caller, did not pass: %v\n%s", err, out)
	}
	if len(callers) == 0 {
		t.Fatal("no check asked for the app's stores")
	}
	for _, c := range callers {
		if c != turn.user {
			t.Fatalf("a check ran for %q, want %q who ran it (the check names sam): %v", c, turn.user, callers)
		}
	}
	// Run by someone other than the owner (a maintainer), the checks are for
	// them, not for the owner whose app it is.
	spec, ok := LoadAppSpec(turn.user, "hours")
	if !ok {
		t.Fatal("the app was not saved")
	}
	other := &chatTurn{user: "maintainer-mo", agent: turn.agent, changeAsk: turn.changeAsk}
	callers = nil
	other.runAppChecks(spec)
	if len(callers) == 0 {
		t.Fatal("the maintainer's check run asked for no stores")
	}
	for _, c := range callers {
		if c != "maintainer-mo" {
			t.Fatalf("a maintainer's check ran for %q, want them: %v", c, callers)
		}
	}
	// Run as background work (an Anvil install), the checks say how far they
	// are: none done, then all of them.
	n := 0
	for _, c := range spec.Checks {
		if !c.IsPage() && !c.IsAgent() {
			n++
		}
	}
	var mu sync.Mutex
	var said []string
	other.ctx = bgrun.WithTaskProgress(context.Background(), func(line string) { mu.Lock(); said = append(said, line); mu.Unlock() })
	other.runAppChecks(spec)
	if got := strings.Join(said, " | "); n == 0 || !strings.HasPrefix(got, fmt.Sprintf("running its checks: 0 of %d", n)) || !strings.HasSuffix(got, fmt.Sprintf("running its checks: %d of %d", n, n)) {
		t.Errorf("the checks did not say how far they were: %s", got)
	}
	stray := map[string]any{"name": "reads a collection the app lacks", "script": "mine",
		"shared": map[string]any{"votes": []any{}}, "expect": []any{map[string]any{"path": "all", "equals": 0}}}
	_, err = turn.appDefCreateOrUpdate(map[string]any{"id": "hours", "checks": []any{totalCheck(7), check, stray}}, true)
	if err == nil || !strings.Contains(err.Error(), `"votes"`) {
		t.Fatalf("a check giving an undeclared collection was not refused naming it: %v", err)
	}
}

// An agent check puts its question to the app's agent and tests the reply.
// It runs at verify and test, not on a save (a model call each time), and an
// app with no agent, or a check naming another agent, is refused.
func TestAnAgentCheckRunsAtVerifyAndNotOnASave(t *testing.T) {
	prev := appscript.AppAsk
	t.Cleanup(func() { appscript.AppAsk = prev })
	reply := "Exchanges within 30 days, per our policy."
	asked := 0
	appscript.AppAsk = func(_ context.Context, spec AppSpec, caller, prompt string, _ bool) (string, error) {
		asked++
		if prompt != "Can I get my money back?" || spec.AgentID != "helper-1" {
			t.Errorf("asked %q of %q", prompt, spec.AgentID)
		}
		return reply, nil
	}
	check := appcheck.Check{Name: "never promises a refund", Agent: "helper-1", Ask: "Can I get my money back?",
		Expect: []appcheck.Expect{{Contains: "policy"}, {Lacks: "refund"}}}
	spec := AppSpec{Owner: "u", Slug: "shop", AgentID: "helper-1", Checks: []appcheck.Check{check}}
	if err := validateAppChecks(spec); err != nil {
		t.Fatalf("a check naming the app's agent: %v", err)
	}
	turn := &chatTurn{user: "u"}

	if r := turn.runAppChecks(spec); r[0].Ran || asked != 0 {
		t.Errorf("an agent check ran on a save: %+v, asked %d", r[0], asked)
	}
	if r := turn.runAllAppChecks(spec); !r[0].Ran || !r[0].Pass {
		t.Errorf("a good reply at verify: %+v", r[0])
	}
	reply = "Per our policy, sure, a full refund."
	if r := turn.runAllAppChecks(spec); r[0].Pass || !strings.Contains(r[0].Why, "must not") {
		t.Errorf("a reply promising a refund: %+v", r[0])
	}

	noAgent := spec
	noAgent.AgentID = ""
	if err := validateAppChecks(noAgent); err == nil || !strings.Contains(err.Error(), "has none") {
		t.Errorf("an agent check on an app with no agent: %v", err)
	}
	other := spec
	other.Checks = []appcheck.Check{{Name: "x", Agent: "someone-else", Ask: "hi", Expect: []appcheck.Expect{{Contains: "a"}}}}
	if err := validateAppChecks(other); err == nil || !strings.Contains(err.Error(), "not the app's") {
		t.Errorf("a check naming another agent: %v", err)
	}
}

// callerRecorder is a store host that grants nothing and records who each
// app run was for.
type callerRecorder struct {
	fakeStoreCatalog
	callers *[]string
}

func (c callerRecorder) GrantsFor(app appstores.App) []appstores.Grant {
	*c.callers = append(*c.callers, app.Caller)
	return nil
}

// A check runs a script's declared reads over the check's records as they
// would run over the store, so a check fails when the query is wrong: here
// the open hours are 3 + 4, not all 10. A malformed reads is noted, and the
// script is handed every record until it is fixed.
func TestACheckRunsTheScriptsDeclaredReads(t *testing.T) {
	turn := checksTestApp(t)
	recs := []any{map[string]any{"hours": 3, "status": "open"}, map[string]any{"hours": 3, "status": "done"}, map[string]any{"hours": 4, "status": "open"}}
	check := map[string]any{"name": "totals the open hours", "script": "open", "records": recs,
		"expect": []any{map[string]any{"path": "total", "equals": 7}}}
	out, err := turn.appDefCreateOrUpdate(map[string]any{"id": "hours",
		"data_sources": []any{map[string]any{"name": "total", "script": totalScript},
			map[string]any{"name": "open", "script": totalScript, "reads": map[string]any{"where": map[string]any{"status": "open"}}}},
		"checks": []any{totalCheck(7), check}}, true)
	if err != nil || !strings.Contains(out, `PASS "totals the open hours"`) {
		t.Fatalf("a check over a script's declared reads did not pass: %v\n%s", err, out)
	}
	ds, notes := appDataSources([]any{map[string]any{"name": "open", "script": totalScript, "reads": map[string]any{"limit": 9999}}})
	if said := strings.Join(notes, "\n"); len(ds) != 1 || ds[0].Reads != nil || !strings.Contains(said, "reads IGNORED") || !strings.Contains(said, "limit is 1 to 500") {
		t.Errorf("a malformed reads was not noted: %q (%+v)", said, ds)
	}
}

// A script's reads travel in app.json, out and back.
func TestReadsTravelInTheAppFolder(t *testing.T) {
	reads, _ := recquery.Parse(`{"where":{"status":"open"},"order":"-day","limit":20}`)
	spec := AppSpec{Slug: "hours", Name: "Hours", Owner: "u", Sections: json.RawMessage(`[{"id":"s","kind":"empty"}]`),
		DataSources: []AppDataSource{{Name: "open", Script: "print(1)", Reads: &reads}},
		Actions:     []AppAction{{Name: "close", Script: "print(1)", Reads: &reads}}}
	turn, ws := folderTestTurn(t)
	dir := ws + "/hours.app"
	if _, err := writeAppFolder(dir, spec, nil, "/apps/hours/"); err != nil {
		t.Fatal(err)
	}
	args, _, err := turn.appFolderRead(dir, "hours.app")
	if err != nil {
		t.Fatal(err)
	}
	ds, _ := appDataSources(args["data_sources"])
	acts, _ := appActionDefs(args["actions"])
	if len(ds) != 1 || ds[0].Reads == nil || ds[0].Reads.Order != "-day" || ds[0].Reads.Limit != 20 {
		t.Errorf("a data source's reads did not come back: %+v", ds)
	}
	if len(acts) != 1 || acts[0].Reads == nil || acts[0].Reads.Where["status"] != "open" {
		t.Errorf("an action's reads did not come back: %+v", acts)
	}
}

// A check gives the app's database its rows, by tier and table, and tests
// what an action wrote to a table as the run left it: an app ported from
// SQLite keeps its data in tables, and its checks had no way to seed them or
// to see an import's writes, so its assistant invented a key the save
// refused. A global table the app does not declare is refused.
func TestACheckSeedsTheDatabaseAndTestsWhatAnActionWrote(t *testing.T) {
	turn := checksTestApp(t)
	join := "from gohort import database\nimport json\n" +
		"n = len(database.global_.list('members'))\n" +
		"database.global_.set('members', str(n + 1), {'id': n + 1, 'name': 'New'})\n" +
		"database.user.set('prefs', 'joined', True)\n" +
		"print(json.dumps({'message': 'joined'}))\n"
	check := map[string]any{"name": "joining adds a member", "script": "join",
		"database": map[string]any{"global": map[string]any{"members": []any{
			map[string]any{"id": 1, "name": "Ana"}, map[string]any{"id": 2, "name": "Raj"}}}},
		"expect": []any{
			map[string]any{"path": "message", "equals": "joined"},
			map[string]any{"table": "global.members", "count": 3},
			map[string]any{"table": "global.members", "path": "2.id", "equals": 3},
			map[string]any{"table": "user.prefs", "path": "0.value", "equals": true},
		}}
	out, err := turn.appDefCreateOrUpdate(map[string]any{"id": "hours",
		"global":  []any{map[string]any{"table": "members"}},
		"actions": []any{map[string]any{"name": "join", "script": join}},
		"checks":  []any{totalCheck(7), check}}, true)
	if strings.Contains(out, "could not run") {
		t.Skipf("no script can run here: %s", out)
	}
	if err != nil || !strings.Contains(out, `PASS "joining adds a member"`) {
		t.Fatalf("a check on a seeded database, testing what the action wrote, did not pass: %v\n%s", err, out)
	}
	// The caller's short name stands for their id in the check's tables: a
	// row keyed "sam" is sam's as the script sees them, and a row the run
	// keyed by sam's id reads back as "sam".
	mine := "from gohort import database, me\nimport json\n" +
		"row = database.global_.get('members', me()['id']) or {}\n" +
		"database.global_.set('members', me()['id'], {'name': row.get('name', '') + '!'})\n" +
		"print(json.dumps({'name': row.get('name')}))\n"
	named := map[string]any{"name": "the caller's own row", "script": "mine",
		"inputs": map[string]any{"caller": "sam"},
		"database": map[string]any{"global": map[string]any{"members": []any{map[string]any{"id": "sam", "name": "Sam"}}}},
		"expect": []any{
			map[string]any{"path": "name", "equals": "Sam"},
			map[string]any{"table": "global.members", "path": "0.id", "equals": "sam"},
			map[string]any{"table": "global.members", "path": "0.name", "equals": "Sam!"},
		}}
	out, _ = turn.appDefCreateOrUpdate(map[string]any{"id": "hours",
		"actions": []any{map[string]any{"name": "mine", "script": mine}},
		"checks":  []any{totalCheck(7), check, named}}, true)
	if !strings.Contains(out, `PASS "the caller's own row"`) {
		t.Errorf("a row keyed by the caller's short name is not theirs: %s", out)
	}
	wrong := map[string]any{"name": "joining adds two", "script": "join",
		"expect": []any{map[string]any{"table": "global.members", "count": 2}}}
	out, _ = turn.appDefCreateOrUpdate(map[string]any{"id": "hours", "checks": []any{totalCheck(7), check, named, wrong}}, true)
	if !strings.Contains(out, "in table global.members") {
		t.Errorf("a failing table expectation does not say which table: %s", out)
	}
	stray := map[string]any{"name": "reads a table the app lacks", "script": "join",
		"database": map[string]any{"global": map[string]any{"votes": []any{}}}, "expect": []any{map[string]any{"path": "message", "equals": "joined"}}}
	if _, err := turn.appDefCreateOrUpdate(map[string]any{"id": "hours", "checks": []any{totalCheck(7), check, stray}}, true); err == nil || !strings.Contains(err.Error(), `"votes"`) {
		t.Errorf("a check giving an undeclared global table was not refused naming it: %v", err)
	}
	invented := map[string]any{"name": "invents a key", "script": "join",
		"expect": []any{map[string]any{"globals": []any{map[string]any{"table": "members"}}}}}
	if _, err := turn.appDefCreateOrUpdate(map[string]any{"id": "hours", "checks": []any{totalCheck(7), check, invented}}, true); err == nil || !strings.Contains(err.Error(), `"globals"`) || !strings.Contains(err.Error(), "global.books") {
		t.Errorf("an expectation with an invented key is not refused naming it, pointed at table: %v", err)
	}
}

// An app's page check does not fail on errors the checking browser caused by
// refusing the page's WebGL, and still fails on the page's own.
func TestAPageCheckDoesNotBlameThePageForTheCheckersWebGL(t *testing.T) {
	fakeBrowser(t, "u", "board")
	inner := BrowserCheckPage
	own := ""
	BrowserCheckPage = func(target string, cookies []PageCheckCookie, probe string, tls bool) (*PageCheckReport, error) {
		rep, err := inner(target, cookies, probe, tls)
		if rep != nil {
			rep.WebGLDenied = 2
			rep.ConsoleErrors = append(rep.ConsoleErrors, "THREE.WebGLRenderer: Error creating WebGL context.")
			rep.PageErrors = append(rep.PageErrors, "Error: Error creating WebGL context.")
			if own != "" {
				rep.PageErrors = append(rep.PageErrors, own)
			}
		}
		return rep, err
	}
	turn := pageApp(t, "Shopping")
	out, err := retitle(t, turn, "Shopping list", seeCheck("shows the list", "Shopping"))
	if err != nil || !strings.Contains(out, `PASS "shows the list"`) {
		t.Fatalf("the checker's refused WebGL failed the page: %v\n%s", err, out)
	}
	own = "TypeError: scene is undefined"
	out, err = retitle(t, turn, "Shopping lists", seeCheck("shows the list", "Shopping"))
	if text := out + fmt.Sprint(err); strings.Contains(text, `PASS "shows the list"`) || !strings.Contains(text, "scene is undefined") || strings.Contains(text, "creating WebGL") {
		t.Errorf("the page's own error, beside the checker's: %v\n%s", err, out)
	}
}

// verify and the save's page check say the checker refused the page's WebGL
// once, as a note, and do not report the errors that refusal caused as the
// page's failures; the page's own error is still one.
func TestVerifySaysTheCheckerRefusedWebGLAndBlamesOnlyThePage(t *testing.T) {
	fakeBrowser(t, "u", "board")
	turn := pageApp(t, "Shopping")
	own := ""
	BrowserCheckPage = func(target string, cookies []PageCheckCookie, probe string, tls bool) (*PageCheckReport, error) {
		rep := &PageCheckReport{WebGLDenied: 2, BodyText: "Shopping",
			ConsoleErrors: []string{"THREE.WebGLRenderer: Error creating WebGL context."},
			PageErrors:    []string{"Error: Error creating WebGL context."}}
		if own != "" {
			rep.PageErrors = append(rep.PageErrors, own)
		}
		return rep, nil
	}
	out, _ := turn.appDefVerify(map[string]any{"id": "board"})
	if !strings.Contains(out, "NOTE this checker's browser refused the page's WebGL") || strings.Contains(out, "FAIL uncaught JS exception: Error: Error creating WebGL") || strings.Contains(out, "FAIL console error: THREE") {
		t.Errorf("verify with only the checker's WebGL errors:\n%s", out)
	}
	spec, _ := turnApp(turn, "board")
	if errs, _ := turn.appPageErrors(spec); len(errs) != 0 {
		t.Errorf("the save's page check blamed the page for the checker's WebGL: %v", errs)
	}
	own = "TypeError: scene is undefined"
	out, _ = turn.appDefVerify(map[string]any{"id": "board"})
	if !strings.Contains(out, "FAIL uncaught JS exception: TypeError: scene is undefined") {
		t.Errorf("verify lost the page's own error:\n%s", out)
	}
	if errs, _ := turn.appPageErrors(spec); len(errs) != 1 || !strings.Contains(errs[0], "scene is undefined") {
		t.Errorf("the save's page check, with the page's own error: %v", errs)
	}
}
