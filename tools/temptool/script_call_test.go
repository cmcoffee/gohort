package temptool

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appreach"
	"github.com/cmcoffee/gohort/core/mcppersonal"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A script may call the owner's own active tool, and not one that would stop
// to ask (a page load has nobody to answer), nor one the owner does not have.
func TestAScriptCallsOnlyToolsThatNeedNoOne(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })
	if err := AdminPersistTempTool(RootDB, "owner", TempTool{Name: "get_weather", Description: "d", CommandTemplate: "echo sunny", HookCapabilities: []string{"fetch"}}); err != nil {
		t.Fatal(err)
	}
	if err := AdminPersistTempTool(RootDB, "owner", TempTool{Name: "send_page", Description: "d", CommandTemplate: "echo x", ConfirmInChat: true}); err != nil {
		t.Fatal(err)
	}
	if err := AdminPersistTempTool(RootDB, "someone", TempTool{Name: "their_tool", Description: "d", CommandTemplate: "echo y"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ScriptCallableTool(RootDB, "owner", "get_weather"); err != nil {
		t.Fatalf("the owner's quiet tool: %v", err)
	}
	if _, err := ScriptCallableTool(RootDB, "owner", "send_page"); err == nil || !strings.Contains(err.Error(), "nobody to ask") {
		t.Fatalf("an ask-first tool: %v", err)
	}
	if _, err := ScriptCallableTool(RootDB, "owner", "their_tool"); err == nil || !strings.Contains(err.Error(), "no tool named") {
		t.Fatalf("another user's tool: %v", err)
	}
	if _, err := CallToolForScript(&ToolSession{}, "get_weather", nil); err == nil {
		t.Fatal("a session with no user ran a tool")
	}
}

// fakeMCPTool stands in for a registered MCP proxy: it carries its server's
// category and runs per user, recording whose session called it.
type fakeMCPTool struct {
	name, server string
	confirm      bool
	ranAs        *string
}

func (f fakeMCPTool) Name() string                 { return f.name }
func (f fakeMCPTool) Desc() string                 { return "MCP tool." }
func (f fakeMCPTool) Params() map[string]ToolParam { return nil }
func (f fakeMCPTool) Run(map[string]any) (string, error) {
	return "", fmt.Errorf("run without a session")
}
func (f fakeMCPTool) Category() string   { return MCPToolCategory(f.server) }
func (f fakeMCPTool) NeedsConfirm() bool { return f.confirm }
func (f fakeMCPTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	*f.ranAs = sess.Username
	return "issue " + fmt.Sprint(args["key"]), nil
}

// A script may call an MCP tool from an enabled server that offers its tools,
// as the app's owner: what it reads goes to the owner's script, so it is the
// owner's sign-in that answers, never the person using the app. Not one that
// would stop to ask, nor one from a server that is off.
func TestAScriptCallsAnMCPToolAsTheOwner(t *testing.T) {
	saved, savedAuth := RootDB, AuthDB
	db := &DBase{Store: kvlite.MemStore()}
	RootDB = db
	AuthDB = func() Database { return db }
	t.Cleanup(func() { RootDB, AuthDB = saved, savedAuth })
	if err := MCP().Save(MCPServerConfig{Name: "scripttest-atl", URL: "http://127.0.0.1:1/mcp", Enabled: true, ExposeTools: true}, ""); err != nil {
		t.Fatal(err)
	}
	MCP().Save(MCPServerConfig{Name: "scripttest-off", URL: "http://127.0.0.1:1/mcp", ExposeTools: true}, "")
	t.Cleanup(func() { MCP().Delete("scripttest-atl"); MCP().Delete("scripttest-off") })
	var ranAs string
	RegisterChatTool(fakeMCPTool{name: "scripttest-atl_get_issue", server: "scripttest-atl", ranAs: &ranAs})
	RegisterChatTool(fakeMCPTool{name: "scripttest-atl_delete_issue", server: "scripttest-atl", confirm: true, ranAs: &ranAs})
	RegisterChatTool(fakeMCPTool{name: "scripttest-off_get_page", server: "scripttest-off", ranAs: &ranAs})

	if _, err := ScriptCallableTool(db, "owner", "scripttest-atl_get_issue"); err != nil {
		t.Fatalf("an MCP read tool: %v", err)
	}
	out, err := CallToolForScript(&ToolSession{Username: "owner", DB: db}, "scripttest-atl_get_issue", map[string]any{"key": "SUP-1"})
	if err != nil || out != "issue SUP-1" || ranAs != "owner" {
		t.Errorf("ran as %q: %q %v", ranAs, out, err)
	}
	if _, err := ScriptCallableTool(db, "owner", "scripttest-atl_delete_issue"); err == nil || !strings.Contains(err.Error(), "nobody to ask") {
		t.Errorf("an MCP tool that asks first: %v", err)
	}
	if _, err := ScriptCallableTool(db, "owner", "scripttest-off_get_page"); err == nil {
		t.Error("a tool from a server that is off was callable")
	}
}

// A server that signs in per person is the owner's sign-in, so an app keeps
// it by its choice: every run reaches it for reads, a run for someone else
// does not when it is disallowed (or chosen anything an MCP sign-in is not
// offered), and no run does once it is kept out of the app. A server on the
// deployment's own connection is not the owner's to lend, and is left alone.
func TestAnAppKeepsItsOwnersMCPSignInByItsChoice(t *testing.T) {
	saved, savedAuth := RootDB, AuthDB
	db := &DBase{Store: kvlite.MemStore()}
	RootDB = db
	AuthDB = func() Database { return db }
	t.Cleanup(func() { RootDB, AuthDB = saved, savedAuth })
	MCP().Save(MCPServerConfig{Name: "reachtest-own", URL: "http://127.0.0.1:1/mcp", AuthMode: MCPAuthOAuth, Enabled: true, ExposeTools: true}, "")
	MCP().Save(MCPServerConfig{Name: "reachtest-dep", URL: "http://127.0.0.1:1/mcp", Enabled: true, ExposeTools: true}, "")
	t.Cleanup(func() { MCP().Delete("reachtest-own"); MCP().Delete("reachtest-dep") })
	var ranAs string
	RegisterChatTool(fakeMCPTool{name: "reachtest-own_get_issue", server: "reachtest-own", ranAs: &ranAs})
	RegisterChatTool(fakeMCPTool{name: "reachtest-dep_get_page", server: "reachtest-dep", ranAs: &ranAs})

	if s, ok := ScriptMCPSignIn("reachtest-own_get_issue"); !ok || s != "reachtest-own" {
		t.Errorf("a per-person server's tool: %q %v", s, ok)
	}
	if _, ok := ScriptMCPSignIn("reachtest-dep_get_page"); ok {
		t.Error("a tool on the deployment's connection read as the owner's sign-in")
	}
	key := MCPReachKey("reachtest-own")
	var used []string
	run := func(person, lend string, off bool, tool string) error {
		ranAs = ""
		sess := &ToolSession{Username: "owner", DB: db, CredentialPerson: person,
			CredentialUsed: func(n string) { used = append(used, n) }}
		if lend != "" {
			sess.CredentialLend = func(n string) string {
				if n == key {
					return lend
				}
				return ""
			}
		}
		if off {
			sess.DeniedCredentials = map[string]bool{key: true}
		}
		_, err := CallToolForScript(sess, tool, map[string]any{"key": "SUP-1"})
		return err
	}
	own := "reachtest-own_get_issue"
	if err := run("", "", false, own); err != nil || ranAs != "owner" {
		t.Errorf("the owner's run: %q %v", ranAs, err)
	}
	if len(used) != 1 || used[0] != key {
		t.Errorf("the use was not recorded under the sign-in's key: %v", used)
	}
	if err := run("carol", "", false, own); err != nil || ranAs != "owner" {
		t.Errorf("a run for someone else, lent for reads by default: %q %v", ranAs, err)
	}
	for _, lend := range []string{"withhold", "own", "write"} {
		if err := run("carol", lend, false, own); err == nil || ranAs != "" || !strings.Contains(err.Error(), "someone else uses this app") {
			t.Errorf("a run for someone else with %s: ran %q, %v", lend, ranAs, err)
		}
	}
	if err := run("owner", "withhold", false, own); err != nil {
		t.Errorf("the owner named as the person is the owner's run: %v", err)
	}
	if err := run("", "", true, own); err == nil || ranAs != "" || !strings.Contains(err.Error(), "turned it off") {
		t.Errorf("a sign-in kept out of the app: ran %q, %v", ranAs, err)
	}
	used = nil
	if err := run("carol", "withhold", true, "reachtest-dep_get_page"); err != nil || ranAs != "owner" || len(used) != 0 {
		t.Errorf("the deployment's server: ran %q, used %v, %v", ranAs, used, err)
	}
}

// One of the owner's own MCP servers (one they added for themselves) is
// reached from their app's scripts as their agents reach it: when the owner
// uses the app, always; when someone else does, only once the owner lends it
// for reads, the opposite default of a sign-in to the deployment's server;
// never when the app keeps it out; and never a tool that would stop to ask.
func TestAnAppReachesItsOwnersOwnMCPServerByTheirLend(t *testing.T) {
	saved, savedAuth := RootDB, AuthDB
	db := &DBase{Store: kvlite.MemStore()}
	RootDB = db
	AuthDB = func() Database { return db }
	t.Cleanup(func() { RootDB, AuthDB = saved, savedAuth })
	AuthSetUser(db, "owner", "pw", true)
	srv := httptest.NewServer(http.HandlerFunc(ownMCPHandler))
	t.Cleanup(srv.Close)
	if err := mcppersonal.Save(mcppersonal.Server{Owner: "owner", Name: "tracker", URL: srv.URL}.WithProvedSave(true), "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := mcppersonal.Check(context.Background(), "owner", "tracker"); err != nil {
		t.Fatal(err)
	}
	var search, create string
	for _, d := range mcppersonal.Tools(&ToolSession{Username: "owner"}, "owner", nil) {
		switch {
		case strings.HasSuffix(d.Tool.Name, "search_issues"):
			search = d.Tool.Name
		case strings.HasSuffix(d.Tool.Name, "create_issue"):
			create = d.Tool.Name
		}
	}
	if search == "" || create == "" {
		t.Fatal("the owner's server offers no tools")
	}
	if s, ok := ScriptPersonalMCPServer("owner", search); !ok || s != "tracker" {
		t.Errorf("the server of the owner's own tool: %q %v", s, ok)
	}
	if _, err := ScriptCallableTool(db, "owner", search); err != nil {
		t.Errorf("a script may not call the owner's own read: %v", err)
	}
	if _, err := ScriptCallableTool(db, "owner", create); err == nil || !strings.Contains(err.Error(), "asks before it runs") {
		t.Errorf("a tool that asks first was callable from a script: %v", err)
	}

	key := PersonalMCPReachKey("tracker")
	var used []string
	run := func(person, lend string, off bool) (string, error) {
		sess := &ToolSession{Username: "owner", DB: db, Ctx: context.Background(), CredentialPerson: person,
			CredentialUsed: func(n string) { used = append(used, n) },
			CredentialLend: func(n string) string {
				if n == key && lend != "" {
					return lend
				}
				return appreach.DefaultChoice(n)
			}}
		if off {
			sess.DeniedCredentials = map[string]bool{key: true}
		}
		return CallToolForScript(sess, search, map[string]any{"q": "printer"})
	}
	if out, err := run("", "", false); err != nil || !strings.Contains(out, "called search_issues q=printer") {
		t.Errorf("the owner using their own app: %q %v", out, err)
	}
	if _, err := run("dana", "", false); err == nil || !strings.Contains(err.Error(), "answers for its owner alone") {
		t.Errorf("someone else, nothing lent: %v", err)
	}
	if out, err := run("dana", "read", false); err != nil || !strings.Contains(out, "called search_issues") {
		t.Errorf("someone else, lent for reads: %q %v", out, err)
	}
	if _, err := run("", "read", true); err == nil || !strings.Contains(err.Error(), "kept from tracker") {
		t.Errorf("an app that keeps it out, run by the owner: %v", err)
	}
	if len(used) == 0 || used[0] != key {
		t.Errorf("a reach of the owner's server was not heard: %v", used)
	}
}

// ownMCPHandler is an MCP server with a read and a write, saying what it was
// called with.
func ownMCPHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     any            `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if strings.HasPrefix(req.Method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result any
	switch req.Method {
	case "initialize":
		result = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "fake"}}
	case "tools/list":
		result = map[string]any{"tools": []map[string]any{
			{"name": "search_issues", "description": "Find issues.", "inputSchema": map[string]any{"type": "object",
				"properties": map[string]any{"q": map[string]any{"type": "string"}}}},
			{"name": "create_issue", "description": "File an issue.", "inputSchema": map[string]any{"type": "object"}},
		}}
	case "tools/call":
		args, _ := req.Params["arguments"].(map[string]any)
		q, _ := args["q"].(string)
		result = map[string]any{"content": []map[string]any{{"type": "text", "text": "called " + req.Params["name"].(string) + " q=" + q}}}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}
