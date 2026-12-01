package apphandlers

import (
	"context"
	"testing"
)

func ask(context.Context, Ask, func(string)) (string, error) { return "ok", nil }

// A handler needs a usable address that is not the MCP server's own, and
// something to run; a key reaches it by its target.
func TestRegisteringAHandler(t *testing.T) {
	t.Cleanup(func() { mu.Lock(); handlers = map[string]Handler{}; mu.Unlock() })
	for _, bad := range []Handler{
		{Name: "", Ask: ask}, {Name: "Anvil", Ask: ask}, {Name: "a/b", Ask: ask},
		{Name: "app", Ask: ask}, {Name: "status", Ask: ask}, {Name: "fine"},
	} {
		if Register(bad) {
			t.Errorf("registered %+v", bad.Name)
		}
	}
	if !Register(Handler{Name: "anvil", Title: "Anvil", Ask: ask}) ||
		!Register(Handler{Name: "casefile", Ask: ask, Reachable: func(u string) bool { return u == "alice" }}) {
		t.Fatal("a good handler was refused")
	}
	if all := All(); len(all) != 2 || all[0].Name != "anvil" || all[1].Name != "casefile" {
		t.Errorf("all: %+v", all)
	}
	if got := For("bob"); len(got) != 1 || got[0].Name != "anvil" {
		t.Errorf("for bob: %+v", got)
	}
	if h, ok := Lookup("anvil"); !ok || h.Title != "Anvil" {
		t.Error("lookup")
	}
	if Target("anvil") != "appask:anvil" || NameOfTarget("appask:anvil") != "anvil" || NameOfTarget("agent:anvil") != "" {
		t.Error("targets")
	}
}
