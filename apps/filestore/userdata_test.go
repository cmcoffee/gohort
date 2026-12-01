package filestore

import (
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A deleted account comes off every store's members and full-access lists;
// the others on them stay.
func TestADeletedAccountComesOffTheStoresItWasOn(t *testing.T) {
	app := &FileStoreApp{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	if _, err := SaveStore(app.DB, Store{Name: "Support bundles", Path: t.TempDir(),
		Members: []string{"ana", "bo"}, FullAccess: []string{"ana", "bo"}}); err != nil {
		t.Fatal(err)
	}
	if err := (&fileStoreUserData{app: app}).Purge("bo"); err != nil {
		t.Fatal(err)
	}
	stores := ListStores(app.DB)
	if len(stores) != 1 {
		t.Fatalf("stores: %+v", stores)
	}
	if s := stores[0]; len(s.Members) != 1 || s.Members[0] != "ana" || len(s.FullAccess) != 1 || s.FullAccess[0] != "ana" {
		t.Errorf("the store's lists: %v %v, want ana alone", s.Members, s.FullAccess)
	}
}
