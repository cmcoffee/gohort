package filestore

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appagents"
	"github.com/cmcoffee/snugforge/kvlite"
)

// fakeAgentSources stands in for the agent runtime's Sources hooks: one
// owner's agents and the Sources each has, with every change it was asked for.
type fakeAgentSources struct {
	names   map[string]string
	sources map[string][]ReferenceSelection
	changes []string
}

func (f *fakeAgentSources) install(t *testing.T) {
	prevList, prevSet := appagents.AgentsWithSource, SetAgentSource
	t.Cleanup(func() { appagents.AgentsWithSource, SetAgentSource = prevList, prevSet })
	appagents.AgentsWithSource = func(owner, kind, item string) []appagents.WithSource {
		var out []appagents.WithSource
		for id, list := range f.sources {
			for _, s := range list {
				if s.Kind == kind && s.ItemID == item {
					out = append(out, appagents.WithSource{ID: id, Name: f.names[id], Writes: s.Writes})
				}
			}
		}
		return out
	}
	SetAgentSource = func(owner, agent string, sel ReferenceSelection, on bool) error {
		kept := f.sources[agent][:0:0]
		has := false
		for _, s := range f.sources[agent] {
			if s.Kind == sel.Kind && s.ItemID == sel.ItemID {
				has = true
				if !on {
					continue
				}
			}
			kept = append(kept, s)
		}
		if on && !has {
			kept = append(kept, sel)
		}
		f.sources[agent] = kept
		f.changes = append(f.changes, map[bool]string{true: "add ", false: "remove "}[on]+agent)
		return nil
	}
}

// An admin gives a store to one of their agents from the store's row: it
// lands on the agent's Sources, a change of "run its commands" is put back
// with the new switch, and Remove takes it off. Running commands needs the
// admin's Full Access, and a store the admin is not on is refused outright,
// since the agent works as them.
func TestAStoreIsGivenToAnAgentFromItsRow(t *testing.T) {
	adb := &DBase{Store: kvlite.MemStore()}
	adb.Set(AuthTable, "user:alice", AuthUser{Username: "alice"})
	adb.Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	prevAuth := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prevAuth })

	app := &FileStoreApp{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	for _, st := range []Store{
		{Name: "Bundles", Path: t.TempDir(), Members: []string{"root"}, FullAccess: []string{"root"}},
		{Name: "Shelf", Path: t.TempDir(), Members: []string{"root"}},
		{Name: "Archive", Path: t.TempDir(), Members: []string{"alice"}},
	} {
		if _, err := SaveStore(app.DB, st); err != nil {
			t.Fatal(err)
		}
	}
	f := &fakeAgentSources{names: map[string]string{"a1": "Wren"}, sources: map[string][]ReferenceSelection{}}
	f.install(t)
	mux := routed(app)
	do := func(user, method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(adb, user)})
		w := httptest.NewRecorder()
		mux(w, r)
		return w.Code, strings.TrimSpace(w.Body.String())
	}

	if code, _ := do("alice", "POST", "/api/agents?slug=bundles", `{"agent_id":"a1"}`); code == http.StatusOK {
		t.Error("a non-admin gave a store from the admin page")
	}
	if code, body := do("root", "POST", "/api/agents?slug=bundles", `{"agent_id":"a1","writes":true}`); code != http.StatusOK {
		t.Fatalf("give: %d %s", code, body)
	}
	if got := f.sources["a1"]; len(got) != 1 || got[0] != (ReferenceSelection{Kind: "files", ItemID: "bundles", Writes: true}) {
		t.Fatalf("the agent's Sources = %+v", got)
	}
	if _, body := do("root", "GET", "/api/agents?slug=bundles", ""); !strings.Contains(body, `"name":"Wren"`) || !strings.Contains(body, "run the commands with Agents on") {
		t.Errorf("the panel lists %s", body)
	}

	// The same switch again changes nothing; a new one is taken off and put back.
	f.changes = nil
	do("root", "POST", "/api/agents?slug=bundles", `{"agent_id":"a1","writes":true}`)
	if len(f.changes) != 0 {
		t.Errorf("giving it again as it was changed the agent: %v", f.changes)
	}
	do("root", "POST", "/api/agents?slug=bundles", `{"agent_id":"a1","writes":false}`)
	if got := f.sources["a1"]; len(got) != 1 || got[0].Writes {
		t.Errorf("switching run-its-commands off left %+v", got)
	}

	// Read-Only: given to read, refused to run commands.
	if code, body := do("root", "POST", "/api/agents?slug=shelf", `{"agent_id":"a1","writes":true}`); code == http.StatusOK || !strings.Contains(body, "Full Access") {
		t.Errorf("commands given on a Read-Only store: %d %s", code, body)
	}
	if code, body := do("root", "POST", "/api/agents?slug=shelf", `{"agent_id":"a1"}`); code != http.StatusOK {
		t.Errorf("read given on a Read-Only store: %d %s", code, body)
	}
	// Not on it at all: refused, and the agent is untouched.
	if code, body := do("root", "POST", "/api/agents?slug=archive", `{"agent_id":"a1"}`); code == http.StatusOK || !strings.Contains(body, "Who may reach it") {
		t.Errorf("a store the admin is not on was given: %d %s", code, body)
	}
	if code, _ := do("root", "POST", "/api/agents?slug=bundles", `{"agent_id":" "}`); code == http.StatusOK {
		t.Error("given to no agent")
	}

	if code, body := do("root", "DELETE", "/api/agents?slug=bundles&agent=a1", ""); code != http.StatusOK {
		t.Fatalf("remove: %d %s", code, body)
	}
	if got := f.sources["a1"]; len(got) != 1 || got[0].ItemID != "shelf" {
		t.Errorf("after removing bundles the agent has %+v", got)
	}
}
