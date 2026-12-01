package scribe

import (
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A deleted account comes off every document shared with it, as a reader and
// as an editor, so a new account later given the name reaches none of them;
// the others it was shared with keep theirs, and the document's date stays.
func TestADeletedAccountComesOffTheDocumentsSharedWithIt(t *testing.T) {
	prevAuth := AuthDB
	auth := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prevAuth })
	for _, u := range []string{"alice", "bob", "carol"} {
		AuthSetUser(auth, u, "pw", false)
	}
	app := &Scribe{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	alice := UserDB(app.DB, "alice")
	g := saveGuide(alice, Guide{ID: "g1", Title: "Runbook", Owner: "alice", AllowedUsers: []string{"bob", "carol"}, Editors: []string{"bob", "carol"}})
	indexGuideShares(app.DB, "alice", g.ID, false, g.AllowedUsers)

	if err := (&scribeUserData{app: app}).Purge("bob"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := resolveGuide(app.DB, UserDB(app.DB, "bob"), "bob", "g1"); ok {
		t.Error("the deleted account's name still reaches a document shared with it")
	}
	var got Guide
	alice.Get(guidesTable, "g1", &got)
	if len(got.AllowedUsers) != 1 || got.AllowedUsers[0] != "carol" || len(got.Editors) != 1 || got.Editors[0] != "carol" {
		t.Errorf("the document's lists: %v %v, want carol alone", got.AllowedUsers, got.Editors)
	}
	if got.Updated != g.Updated {
		t.Errorf("taking a name off the share changed the document's date: %q to %q", g.Updated, got.Updated)
	}
	if _, _, _, ok := resolveGuide(app.DB, UserDB(app.DB, "carol"), "carol", "g1"); !ok {
		t.Error("someone else it was shared with lost it")
	}
}
