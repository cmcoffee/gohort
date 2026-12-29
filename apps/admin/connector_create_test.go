package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/service"
	"github.com/cmcoffee/snugforge/kvlite"
)

const createSearchSpec = `{"provider":{"transport":"http","base_url":"%s","auth":{"none":true},"operations":{"find":{"path":"/s?q={query}"}}},"provides":[{"capability":"web.search","steps":[{"call":"find"}],"output":{"results":{"path":"hits","fields":{"title":"t","url":"u"}}}}],"test_budget":50}`

// Create custom connector saves only a name not in use, with a valid spec
// that does the jobs picked, as an ordinary service connector.
func TestCreatingACustomConnector(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })
	a := &AdminApp{db: RootDB}
	sub := http.NewServeMux()
	a.registerConnectorCreateRoutes(sub)
	do := func(method, path, body string) (int, string) {
		w := httptest.NewRecorder()
		sub.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w.Code, w.Body.String()
	}
	spec := strings.ReplaceAll(strings.Replace(createSearchSpec, "%s", "https://find.example.test", 1), `"`, `\"`)
	form := func(name, provides, spec string) string {
		return `{"name":"` + name + `","display_name":"Find","provides":` + provides + `,"spec":"` + spec + `"}`
	}
	for what, c := range map[string]struct{ body, want string }{
		"no jobs":      {form("finder", `[]`, spec), "pick what it will do"},
		"other jobs":   {form("finder", `["embed.text"]`, spec), "as picked"},
		"no spec":      {form("finder", `["web.search"]`, ""), "describe the service"},
		"no name":      {form("", `["web.search"]`, spec), "give it a name"},
		"a bad handle": {form("Find Me", `["web.search"]`, spec), "name must match"},
	} {
		if code, out := do("POST", "/api/connectors/create", c.body); code != 400 || !strings.Contains(out, c.want) {
			t.Errorf("%s: %d %s", what, code, out)
		}
	}
	if _, ok := GetConnector(RootDB, "finder"); ok {
		t.Fatal("a refused create stored something")
	}
	if code, out := do("POST", "/api/connectors/create", form("finder", `["web.search"]`, spec)); code != 200 || !strings.Contains(out, "Created finder. Test it") {
		t.Fatalf("create: %d %s", code, out)
	}
	conn, ok := GetConnector(RootDB, "finder")
	if !ok || conn.Kind != service.Kind || conn.DisplayName != "Find" || !service.Provides(conn, "web.search") {
		t.Errorf("stored: %+v", conn)
	}
	keyed := strings.Replace(spec, `\"auth\":{\"none\":true}`, `\"auth\":{\"secret\":\"api_key\"}`, 1)
	keyed = strings.Replace(keyed, `{\"provider\"`, `{\"config\":[{\"name\":\"api_key\",\"type\":\"secret\",\"send\":\"bearer\"}],\"provider\"`, 1)
	if code, out := do("POST", "/api/connectors/create", form("keyed-finder", `["web.search"]`, keyed)); code != 200 || !strings.Contains(out, "Give its settings under Settings") {
		t.Errorf("a keyed create: %d %s", code, out)
	}
	if code, out := do("POST", "/api/connectors/create", form("finder", `["web.search"]`, spec)); code != 400 || !strings.Contains(out, "already exists") {
		t.Errorf("a second create under the name: %d %s", code, out)
	}
	code, out := do("GET", "/api/connectors/create/panel", "")
	for _, want := range []string{`"type":"checklist"`, `"value":"embed.text"`, `"value":"speech.transcribe"`, `"url":"api/connectors/create/assist"`, `"post_url":"api/connectors/create"`} {
		if code != 200 || !strings.Contains(out, want) {
			t.Errorf("the panel lacks %s: %d", want, code)
		}
	}
}

// The create window's tries count against the default budget, whatever the
// draft's own test_budget says, under a name no connector can have.
func TestACreateDraftCannotRaiseItsOwnBudget(t *testing.T) {
	saved, savedAuth := RootDB, AuthDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	auth := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { RootDB, AuthDB = saved, savedAuth })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"hits":[{"t":"A","u":"https://a.example"}]}`))
	}))
	defer srv.Close()
	draft := strings.Replace(createSearchSpec, "%s", srv.URL, 1)
	var request func(context.Context, map[string]any) (string, error)
	for _, tl := range connectorCreateTools(httptest.NewRequest("POST", "/api/connectors/create/assist", nil)) {
		if tl.Tool.Name == "service_request" {
			request = tl.Handler
		}
	}
	args := map[string]any{"spec": draft, "operation": "find", "values": map[string]any{"query": "x"}}
	for i := 1; i <= 5; i++ {
		if out, _ := request(context.Background(), args); !strings.HasPrefix(out, "HTTP 200") {
			t.Fatalf("try %d: %s", i, out)
		}
	}
	if _, err := request(context.Background(), args); err == nil || !strings.Contains(err.Error(), "used its 5 contract tests") {
		t.Errorf("a sixth try with test_budget 50 in the draft: %v", err)
	}
	if !strings.HasPrefix(draftBudget(httptest.NewRequest("GET", "/", nil)), "draft:") {
		t.Error("the draft budget could share a connector's name")
	}
}

// The create window's assistant is told every job and that nothing saved
// means no key.
func TestTheCreateAssistantKnowsEveryJob(t *testing.T) {
	about, _ := connectorCreateAbout(httptest.NewRequest("POST", "/api/connectors/create/assist", nil))
	for _, n := range service.Names() {
		if !strings.Contains(about, n+":") {
			t.Errorf("not told of %s", n)
		}
	}
	for _, want := range []string{"cannot be called from here", "exactly the jobs picked", "budget of 5 today"} {
		if !strings.Contains(about, want) {
			t.Errorf("not told %q", want)
		}
	}
}
