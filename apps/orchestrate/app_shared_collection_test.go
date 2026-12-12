package orchestrate

import (
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appreach"
	"github.com/cmcoffee/snugforge/kvlite"
)

// An app opens a collection of its own to everyone who can open the app
// (shared_with_app_users): they list it, load it and attach it to their own
// agents to search it, while adding to it stays with the app's own parts.
// Closed, the default, it stays the app's alone; someone who cannot open the
// app never reaches it; and two owners whose apps are open to each other do
// not send the listing round for ever.
func TestAnAppOpensItsCollectionToItsUsers(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	prevRoot, prevVec, prevBase, prevHook := RootDB, VectorDB, orchestrateBaseDB, appreach.OpenableBy
	RootDB, VectorDB = root, &DBase{Store: kvlite.MemStore()}
	orchestrateBaseDB = root.Bucket(CollectionsBucket)
	t.Cleanup(func() {
		RootDB, VectorDB, orchestrateBaseDB, appreach.OpenableBy = prevRoot, prevVec, prevBase, prevHook
	})
	// alice's app "desk" is open to bob, and bob's app "shop" to alice;
	// carol opens neither.
	appreach.OpenableBy = func(user string) map[string]string {
		switch user {
		case "bob":
			return map[string]string{"desk": "alice"}
		case "alice":
			return map[string]string{"shop": "bob"}
		}
		return nil
	}
	alice, bob := UserDB(orchestrateBaseDB, "alice"), UserDB(orchestrateBaseDB, "bob")
	SaveCollection(alice, Collection{ID: "app-c", Owner: "alice", Name: "Manual", OwningApp: "desk"})
	SaveCollection(bob, Collection{ID: "shop-c", Owner: "bob", Name: "Catalog", OwningApp: "shop", SharedWithAppUsers: true})
	listed := func(udb Database, user, id string) bool {
		for _, c := range ListCollections(udb, user) {
			if c.ID == id {
				return true
			}
		}
		return false
	}

	if listed(bob, "bob", "app-c") {
		t.Fatal("bob lists the app's collection before the app opens it")
	}
	if _, ok := LoadCollection(bob, "bob", "app-c"); ok {
		t.Fatal("bob loads the app's collection before the app opens it")
	}

	c, _ := LoadCollection(alice, "alice", "app-c")
	c.SharedWithAppUsers = true
	SaveCollection(alice, c)

	if !listed(bob, "bob", "app-c") {
		t.Error("bob, who can open the app, does not list its open collection")
	}
	if _, ok := LoadCollection(bob, "bob", "app-c"); !ok {
		t.Error("bob, who can open the app, cannot load its open collection")
	}
	carol := UserDB(orchestrateBaseDB, "carol")
	if listed(carol, "carol", "app-c") {
		t.Error("carol, who cannot open the app, lists its collection")
	}
	if _, ok := LoadCollection(carol, "carol", "app-c"); ok {
		t.Error("carol, who cannot open the app, loads its collection")
	}
	if !listed(alice, "alice", "shop-c") {
		t.Error("alice does not list bob's app's open collection")
	}
	if got := collectionAccess(c, "bob"); got != "shared by alice through the app desk" {
		t.Errorf("bob's access line = %q", got)
	}

	helper, _ := saveAgent(bob, AgentRecord{Owner: "bob", Name: "Helper", OrchestratorPrompt: "Help."})
	if got := agentReadsCollections(helper, []string{"app-c"}); len(got) != 1 {
		t.Errorf("bob's agent does not read the app's open collection: %v", got)
	}
	tool := collectionsListTool().(*GroupedTool)
	sess := &ToolSession{Username: "bob", DB: bob, AgentID: helper.ID}
	if out, _ := tool.RunWithSession(map[string]any{"action": "list"}, sess); !strings.Contains(out, "app-c") {
		t.Errorf("bob's agent does not list the app's open collection: %s", out)
	}
	add := map[string]any{"action": "add_text", "id": "app-c", "title": "Start",
		"text": "The widget turns on with the red switch; hold it two seconds until the light shows green."}
	if _, err := tool.RunWithSession(add, sess); err == nil {
		t.Error("bob's agent added to the app's open collection")
	}

	// Its blueprint carries the switch, and an install applies it.
	f := collectionFileOf(alice, "alice", c)
	if !f.SharedWithAppUsers {
		t.Error("the app's folder file leaves out that the collection is open")
	}
	f.Name = "Manual Two"
	id, err := applyCollectionFile(alice, "alice", "desk", "Builder", "", f)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := LoadCollection(alice, "alice", id); !got.SharedWithAppUsers || got.OwningApp != "desk" {
		t.Errorf("an install did not open the collection: %+v", got)
	}

	// Opening is for an app's collection: one of the person's own is shared
	// from its Share list.
	SaveCollection(bob, Collection{ID: "loose", Owner: "bob", Name: "Loose"})
	open := map[string]any{"action": "update", "id": "loose", "shared_with_app_users": true}
	if _, err := tool.RunWithSession(open, sess); err == nil || !strings.Contains(err.Error(), "app's collection") {
		t.Errorf("a collection of no app was opened to an app's users: %v", err)
	}
	create := map[string]any{"action": "create", "name": "Loose Two", "shared_with_app_users": true}
	if _, err := tool.RunWithSession(create, sess); err == nil || !strings.Contains(err.Error(), "owning_app") {
		t.Errorf("a new collection of no app was opened to an app's users: %v", err)
	}
}
