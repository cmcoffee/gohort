package customapps

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/tools/appscript"
)

// The page's app.database through the app's own routes: a person's rows,
// a global table the page writes and one only actions write, someone else's
// post, and the app's settings, a secret only as set and never its value.
func TestThePageReachesTheAppsDatabase(t *testing.T) {
	T := sharingTestApp(t)
	spec := AppSpec{Slug: "board", Name: "Board", Owner: "alice", RecordKey: "id",
		SharedCollections: []string{"posts", "scores"}, GlobalPageWrite: []string{"posts"},
		Settings: []AppSetting{
			{Name: "greeting", Default: "hello"},
			{Name: "theme", Scope: "user", Type: "choice", Options: []string{"dark", "light"}, Default: "light"},
			{Name: "api_token", Type: "secret"},
		}}
	call := func(user, method, path, body string) (int, map[string]any) {
		w := appAs(t, T, spec, user, httptest.NewRequest(method, "/apps/board/"+path, strings.NewReader(body)))
		var out map[string]any
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	if code, out := call("alice", http.MethodPost, "db/user/prefs", `{"key":"layout","value":"wide"}`); code != 200 || out["key"] != "layout" {
		t.Fatalf("set a person's row: %d %v", code, out)
	}
	if _, out := call("alice", http.MethodGet, "db/user/prefs?key=layout", ""); out["value"] != "wide" {
		t.Errorf("get it back: %v", out)
	}
	if _, out := call("bob", http.MethodGet, "db/user/prefs?key=layout", ""); out["found"] != false {
		t.Errorf("another person read alice's row: %v", out)
	}

	code, out := call("bob", http.MethodPost, "db/global/posts", `{"value":{"text":"first!"}}`)
	if code != 200 {
		t.Fatalf("bob posts to the board: %d %v", code, out)
	}
	post := out["key"].(string)
	if _, out := call("alice", http.MethodGet, "db/global/posts", ""); len(out["rows"].([]any)) != 1 {
		t.Errorf("everyone reads the board: %v", out)
	}
	if code, _ := call("carol", http.MethodPost, "db/global/posts", `{"key":"`+post+`","value":{"text":"edited"}}`); code != http.StatusForbidden {
		t.Errorf("carol changed bob's post: %d", code)
	}
	if code, _ := call("alice", http.MethodDelete, "db/global/posts?key="+post, ""); code != 200 {
		t.Errorf("the owner removes any post: %d", code)
	}
	if code, _ := call("bob", http.MethodPost, "db/global/scores", `{"value":{"score":99}}`); code != http.StatusForbidden {
		t.Errorf("the page wrote a table only actions write: %d", code)
	}
	if code, _ := call("bob", http.MethodGet, "db/global/lobby", ""); code != http.StatusBadRequest {
		t.Errorf("an undeclared global table: %d", code)
	}

	// Settings: the owner's secret, set on the Settings page, is only "set"
	// to a page; a person sets their own, not the owner's.
	if code, _ := call("alice", http.MethodPost, "_settings/values", `{"api_token":"s3cr3t","greeting":"hi"}`); code != 200 {
		t.Fatalf("the owner's settings: %d", code)
	}
	_, settings := call("bob", http.MethodGet, "db/settings", "")
	if settings["greeting"] != "hi" || settings["theme"] != "light" || strings.Contains(mustJSON(settings), "s3cr3t") {
		t.Errorf("the settings a page reads: %v", settings)
	}
	if set, _ := settings["api_token"].(map[string]any); set["set"] != true {
		t.Errorf("a secret reads as set: %v", settings["api_token"])
	}
	if code, _ := call("bob", http.MethodPost, "db/settings", `{"name":"theme","value":"dark"}`); code != 200 {
		t.Errorf("bob sets his own theme: %d", code)
	}
	if _, s := call("bob", http.MethodGet, "db/settings", ""); s["theme"] != "dark" {
		t.Errorf("bob's own theme: %v", s["theme"])
	}
	if code, _ := call("bob", http.MethodPost, "db/settings", `{"name":"greeting","value":"yo"}`); code != http.StatusForbidden {
		t.Errorf("bob set the owner's setting: %d", code)
	}
	if _, vals := call("alice", http.MethodGet, "_settings/values", ""); vals["api_token"] != "" {
		t.Errorf("the Settings page was sent the secret: %v", vals["api_token"])
	}
	args := map[string]any{}
	T.applySettings(args, spec, "bob")
	if args["api_token"] != "s3cr3t" {
		t.Errorf("a script does not get the secret's value: %v", args["api_token"])
	}
	args = map[string]any{}
	T.applySettings(args, spec, "bob", withTestLoad(httptest.NewRequest(http.MethodGet, "/", nil)))
	if args["api_token"] != secretStandIn {
		t.Errorf("a test load's script got the owner's secret: %v", args["api_token"])
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// A data source and an action run with the app as it is being run, not as it
// was last installed: a preview of an app never installed, or of a working
// copy that declares a new global table, found no table declared, and every
// database.global_ call in its scripts was refused (found by Anvil porting a
// SQLite app in a new project: the page failed every try_page load).
func TestScriptsRunWithTheAppBeingRun(t *testing.T) {
	T := sharingTestApp(t)
	saved := runAppScript
	var jobs []appscript.Job
	runAppScript = func(j appscript.Job) (string, error) {
		jobs = append(jobs, j)
		return `{"ok": true}`, nil
	}
	t.Cleanup(func() { runAppScript = saved })
	spec := AppSpec{Slug: "neverinstalled", Owner: "bob", SharedCollections: []string{"books"},
		DataSources: []AppDataSource{{Name: "board", Script: "x"}}, Actions: []AppAction{{Name: "add", Script: "y"}}}
	w := httptest.NewRecorder()
	T.handleData(w, httptest.NewRequest(http.MethodGet, "/apps/neverinstalled/data/board", nil), "bob", "bob", T.recordBase(spec, "bob"), spec, "board")
	runActionAndPersist("bob", T.recordBase(spec, "bob"), T.recordBase(spec, "bob"), spec, spec.Actions[0], map[string]any{}, "bob", scriptRun{})
	if len(jobs) != 2 {
		t.Fatalf("ran %d scripts", len(jobs))
	}
	for _, j := range jobs {
		if j.Spec == nil || len(j.Spec.SharedCollections) != 1 || j.Spec.SharedCollections[0] != "books" {
			t.Errorf("the %s ran without the app being run: %+v", j.Kind, j.Spec)
		}
	}
}
