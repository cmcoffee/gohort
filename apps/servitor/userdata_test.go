package servitor

import (
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A deleted account comes off every system shared with it, so a new account
// later given the name reaches none of them; the others it was shared with
// keep theirs, and a system the deleted account shared with everyone is no
// longer listed for anyone.
func TestADeletedAccountComesOffTheSystemsSharedWithIt(t *testing.T) {
	prevAuth := AuthDB
	auth := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prevAuth })
	for _, u := range []string{"alice", "bob", "carol"} {
		AuthSetUser(auth, u, "pw", false)
	}
	app, alice := sourcesApp(t)
	a := Appliance{ID: "lab-box", Name: "Lab Box", Type: "ssh", Owner: "alice",
		AllowedUsers: []string{"bob", "carol"}, FullAccess: []string{"bob", "carol"}, LevelsSet: true}
	saveAppliance(alice, a.ID, a)
	app.indexNamedShares("alice", a.ID, a.AllowedUsers)
	bobs := UserDB(app.DB, "bob")
	saveAppliance(bobs, "bob-box", Appliance{ID: "bob-box", Name: "Bob Box", Type: "ssh", Owner: "bob", AllowedUsers: []string{"carol"}})
	app.indexNamedShares("bob", "bob-box", []string{"carol"})
	app.setApplianceShared("bob-box", "bob", true)

	if err := (&servitorUserData{app: app}).Purge("bob"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := app.resolveAppliance("bob", UserDB(app.DB, "bob-new"), "lab-box"); ok {
		t.Error("the deleted account's name still reaches a system shared with it")
	}
	var got Appliance
	alice.Get(applianceTable, "lab-box", &got)
	if len(got.AllowedUsers) != 1 || got.AllowedUsers[0] != "carol" || len(got.FullAccess) != 1 || got.FullAccess[0] != "carol" {
		t.Errorf("the system's lists: %v %v, want carol alone", got.AllowedUsers, got.FullAccess)
	}
	if _, _, _, ok := app.resolveAppliance("carol", UserDB(app.DB, "carol"), "lab-box"); !ok {
		t.Error("someone else it was shared with lost it")
	}
	if _, listed := app.listSharedAppliances()["bob-box"]; listed {
		t.Error("a system the deleted account shared with everyone is still listed")
	}
	if _, _, _, ok := app.resolveAppliance("carol", UserDB(app.DB, "carol"), "bob-box"); ok {
		t.Error("a system the deleted account shared by name is still found through the index")
	}
}
