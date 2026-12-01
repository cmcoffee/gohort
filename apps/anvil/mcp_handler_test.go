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
	return h.Ask(context.Background(), apphandlers.Ask{User: user, Request: request, Args: map[string]string{"project": project}, Caller: "test client", Thread: "mcp-k1"}, func(string) {})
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
