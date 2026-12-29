package anvil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/apps/orchestrate"
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/apphandlers"
	"github.com/cmcoffee/snugforge/kvlite"
)

// anvilAskWorld is Anvil with one tree, "Tree", that the administrator root
// may change and bob may only open, run on an orchestrate host whose model
// is fake.
func anvilAskWorld(t *testing.T, fake *FakeLLM) (dir string) {
	t.Helper()
	auth := &DBase{Store: kvlite.MemStore()}
	prevAuth, prevRoot, prevHost, prevAnvil := AuthDB, RootDB, agenthost.Get(), hostAnvil
	AuthDB = func() Database { return auth }
	RootDB = auth
	AuthSetUser(auth, "root", "pw", true)
	AuthSetUser(auth, "bob", "pw", false)
	o := &orchestrate.OrchestrateApp{}
	o.DB = &DBase{Store: kvlite.MemStore()}
	o.LLM = fake
	agenthost.Register(o)
	T := &Anvil{}
	T.DB = &DBase{Store: kvlite.MemStore()}
	hostAnvil = T
	t.Cleanup(func() { AuthDB, RootDB, hostAnvil = prevAuth, prevRoot, prevAnvil; agenthost.Register(prevHost) })
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	T.saveProject(nil, Project{ID: "root1", Name: "Tree", Kind: KindRoot, Root: dir, AllowedUsers: []string{"bob"}})
	return dir
}

func anvilAsk(user, project, request string) (string, error) {
	h, ok := apphandlers.Lookup("anvil")
	if !ok {
		return "", nil
	}
	// Asked as the MCP server asks for a key used from a listed address.
	return h.Ask(context.Background(), apphandlers.Ask{User: user, Request: request, Args: map[string]string{"project": project}, Caller: "test client", Thread: "mcp-k1", Admin: UserIsAdmin(user)}, func(string) {})
}

// A root tree and its host commands are an admin's, and an ask is one only
// when the request behind it proved it (apphandlers.Ask.Admin): an admin's
// name alone, on a key used off admin_allowed_ips or a run nobody sent,
// opens neither (0.9.1342).
func TestAnvilGivesAnAdminsTreeOnlyToAProvedAdmin(t *testing.T) {
	anvilAskWorld(t, &FakeLLM{Turns: []FakeTurn{{Content: "Looked.", Repeat: true}}})
	h, ok := apphandlers.Lookup("anvil")
	if !ok {
		t.Fatal("anvil is not registered")
	}
	unproved := apphandlers.Ask{User: "root", Request: "look", Args: map[string]string{"project": "Tree"}, Caller: "test client", Thread: "mcp-k1"}
	if err := h.Preflight(unproved); err == nil {
		t.Error("the preflight finds the root tree for an unproved admin")
	}
	if _, err := h.Ask(context.Background(), unproved, func(string) {}); err == nil {
		t.Error("an unproved admin's ask opened the root tree")
	}
	proved := unproved
	proved.Admin = true
	if err := h.Preflight(proved); err != nil {
		t.Errorf("a proved admin: %v", err)
	}
	if _, err := h.Ask(context.Background(), proved, func(string) {}); err != nil {
		t.Errorf("a proved admin's ask: %v", err)
	}
}

// Asked from an MCP client, Anvil works on the named project with its own
// tools, as its page's chat does, and its reply ends with the files it
// changed.
func TestAnvilTakesARequestForAProject(t *testing.T) {
	fake := &FakeLLM{Turns: []FakeTurn{
		{ToolCalls: []ToolCall{{ID: "1", Name: "create_file", Args: map[string]any{"path": "NOTES.md", "content": "first line\nsecond line\n"}}}},
		{Content: "Added NOTES.md."},
	}}
	dir := anvilAskWorld(t, fake)
	reply, err := anvilAsk("root", "tree", "add a NOTES.md")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "NOTES.md"))
	if string(got) != "first line\nsecond line\n" {
		t.Errorf("the file the agent wrote: %q", got)
	}
	if !strings.HasPrefix(reply, "Added NOTES.md.") || !strings.Contains(reply, "[Files changed:\n- NOTES.md (created, +2 -0)]") {
		t.Errorf("reply: %q", reply)
	}
	// It ran as the project's agent, on the client's own thread there.
	if fake.Calls() == 0 {
		t.Fatal("no model call")
	}
}

// The project is one the person may open, by id or by a name only one has;
// one they may open but not change gets nothing written.
func TestAnvilFindsTheProjectItIsAskedAbout(t *testing.T) {
	dir := anvilAskWorld(t, &FakeLLM{Turns: []FakeTurn{
		{ToolCalls: []ToolCall{{ID: "1", Name: "create_file", Args: map[string]any{"path": "X.md", "content": "x"}}}},
		{Content: "Tried.", Repeat: true},
	}})
	for _, c := range []struct{ user, project, want string }{
		{"root", "", "project is required"},
		{"root", "nope", `no project "nope" you can open; yours: Tree`},
		{"carol", "Tree", "no Anvil projects"},
	} {
		if _, err := anvilAsk(c.user, c.project, "x"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s asking about %q: %v", c.user, c.project, err)
		}
	}
	reply, err := anvilAsk("bob", "root1", "add X.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "X.md")); statErr == nil {
		t.Error("someone who may only open the project changed it")
	}
	if !strings.Contains(reply, "but not change it, so nothing was changed") {
		t.Errorf("reply: %q", reply)
	}
}
