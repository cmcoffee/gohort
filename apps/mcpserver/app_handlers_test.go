package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/apphandlers"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/snugforge/kvlite"
)

// asked records what the stand-in app was asked.
var asked struct {
	got  apphandlers.Ask
	slow chan struct{}
}

func init() {
	apphandlers.Register(apphandlers.Handler{
		Name: "test-forge", Title: "Test Forge", Description: "Builds things in a project.",
		Params:    []apphandlers.Param{{Name: "project", Description: "Which project.", Required: true}},
		Reachable: func(user string) bool { return user != "nobody" },
		Ask: func(ctx context.Context, a apphandlers.Ask, status func(string)) (string, error) {
			asked.got = a
			if a.Request == "take your time" && asked.slow != nil {
				status("thinking it over")
				<-asked.slow
			}
			return "done in " + a.Args["project"] + " for " + a.User, nil
		},
	})
}

func appRPC(t *testing.T, app *MCPServer, key, body string) map[string]any {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/mcp/test-forge/", strings.NewReader(body))
	if key != "" {
		r.Header.Set("X-API-Key", key)
	}
	w := httptest.NewRecorder()
	app.handleAppHandler(w, r)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	return out
}

func resultText(out map[string]any) (string, bool) {
	res, _ := out["result"].(map[string]any)
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		return "", false
	}
	c, _ := content[0].(map[string]any)
	text, _ := c["text"].(string)
	isErr, _ := res["isError"].(bool)
	return text, isErr
}

// An app that takes requests is its own MCP server: it says what it is, lists
// ask with its own parameters and agent_result, and runs its handler for a
// key that names it, as the key's owner. A key that does not name it, a key
// from before scoping, and an owner the app is closed to are refused before
// the handler runs.
func TestAnAppTakesRequestsOverMCP(t *testing.T) {
	prevAuth, prevRoot := AuthDB, RootDB
	db := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return db }
	RootDB = db
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot })
	app := &MCPServer{}
	app.DB = db.Bucket("mcpserver")
	named := MintAccountTokenScoped("alice", "my client", &TokenScope{Features: KeyKindDoors(KeyKindMCP), Targets: []string{apphandlers.Target("test-forge")}})
	unnamed := MintAccountTokenScoped("alice", "other", &TokenScope{Features: KeyKindDoors(KeyKindMCP)})
	legacy := MintAccountToken("alice", "old")
	closed := MintAccountTokenScoped("nobody", "x", &TokenScope{Features: KeyKindDoors(KeyKindMCP), Targets: []string{apphandlers.Target("test-forge")}})

	init := appRPC(t, app, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	res, _ := init["result"].(map[string]any)
	if info, _ := res["serverInfo"].(map[string]any); info["name"] != "Test Forge" || res["instructions"] != "Builds things in a project." {
		t.Errorf("initialize: %v", res)
	}
	list := appRPC(t, app, "", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	b, _ := json.Marshal(list)
	if !strings.Contains(string(b), `"name":"ask"`) || !strings.Contains(string(b), `"name":"agent_result"`) || !strings.Contains(string(b), `"required":["request","project"]`) {
		t.Errorf("tools: %s", b)
	}

	call := func(key, args string) (string, bool) {
		return resultText(appRPC(t, app, key, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ask","arguments":`+args+`}}`))
	}
	asked.got = apphandlers.Ask{}
	for name, key := range map[string]string{"a key that does not name it": unnamed.Token, "a key from before scoping": legacy.Token, "an owner it is closed to": closed.Token, "no key": ""} {
		if text, isErr := call(key, `{"request":"build it","project":"p1"}`); !isErr || asked.got.Request != "" {
			t.Errorf("%s: %q, handler ran: %v", name, text, asked.got.Request != "")
		}
	}
	if text, isErr := call(named.Token, `{"request":"build it"}`); !isErr || !strings.Contains(text, "project is required") {
		t.Errorf("no project: %q", text)
	}
	text, isErr := call(named.Token, `{"request":"build it","project":"p1"}`)
	if isErr || text != "done in p1 for alice" || asked.got.Caller != "my client" {
		t.Errorf("ask: %q %v %+v", text, isErr, asked.got)
	}

	// A long request is a job the client checks back on.
	prevWait := askWait
	askWait = 50 * time.Millisecond
	t.Cleanup(func() { askWait = prevWait })
	asked.slow = make(chan struct{})
	text, _ = call(named.Token, `{"request":"take your time","project":"p2"}`)
	i := strings.Index(text, `job "`)
	if !strings.HasPrefix(text, "Still working") || i < 0 {
		t.Fatalf("a slow ask: %q", text)
	}
	job := text[i+5 : i+5+strings.Index(text[i+5:], `"`)]
	close(asked.slow)
	got, _ := resultText(appRPC(t, app, named.Token, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"agent_result","arguments":{"job":"`+job+`"}}}`))
	if got != "done in p2 for alice" {
		t.Errorf("the job's reply: %q", got)
	}
	if r, _ := resultText(appRPC(t, app, unnamed.Token, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"agent_result","arguments":{"job":"`+job+`"}}}`)); strings.Contains(r, "done in") {
		t.Error("another key read the job")
	}
}

// An admin's key asks an app as an admin only from an address on
// admin_allowed_ips, as the admin pages would let the admin in. Used from
// anywhere else it asks as the owner without admin rights: the name alone
// let it run host commands through Anvil (0.9.1342).
func TestAnAppIsAskedAsAnAdminOnlyFromAListedAddress(t *testing.T) {
	prevAuth, prevRoot, prevList := AuthDB, RootDB, netgate.LoadAdminAllowedIPsFunc
	db := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return db }
	RootDB = db
	netgate.LoadAdminAllowedIPsFunc = func() string { return "10.0.0.0/8" }
	t.Cleanup(func() { AuthDB, RootDB, netgate.LoadAdminAllowedIPsFunc = prevAuth, prevRoot, prevList })
	AuthSetUser(db, "root", "pw", true)
	AuthSetUser(db, "bob", "pw", false)
	app := &MCPServer{}
	app.DB = db.Bucket("mcpserver")
	key := func(user string) string {
		return MintAccountTokenScoped(user, "k", &TokenScope{Features: KeyKindDoors(KeyKindMCP), Targets: []string{apphandlers.Target("test-forge")}}).Token
	}
	rootKey, bobKey := key("root"), key("bob")
	ask := func(key, addr string) apphandlers.Ask {
		t.Helper()
		asked.got = apphandlers.Ask{}
		r := httptest.NewRequest(http.MethodPost, "/mcp/test-forge/", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ask","arguments":{"request":"build it","project":"p1"}}}`))
		r.Header.Set("X-API-Key", key)
		r.RemoteAddr = addr + ":5000"
		w := httptest.NewRecorder()
		app.handleAppHandler(w, r)
		if asked.got.Request == "" {
			t.Fatalf("the ask did not run: %s", w.Body.String())
		}
		return asked.got
	}
	if !ask(rootKey, "10.1.2.3").Admin {
		t.Error("an admin's key from a listed address is not asked as an admin")
	}
	if ask(rootKey, "192.168.1.5").Admin {
		t.Error("an admin's key from an address off the list is asked as an admin")
	}
	if ask(bobKey, "10.1.2.3").Admin {
		t.Error("a non-admin's key is asked as an admin")
	}
}
