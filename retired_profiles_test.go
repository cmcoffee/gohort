package main

import (
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The profiles a deployment kept are told to its administrators once, with
// what each did, and then removed; nothing is converted into Feature Access
// by itself. A deployment with none says nothing.
func TestRetiredProfilesAreToldToTheAdministrators(t *testing.T) {
	prevRoot, prevAuth := RootDB, AuthDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return RootDB }
	t.Cleanup(func() { RootDB, AuthDB = prevRoot, prevAuth })
	AuthSetUser(RootDB, "root", "pw", true)
	AuthSetUser(RootDB, "erin", "pw", false)

	RetireUserProfiles(RootDB)
	if n := len(notices.List(RootDB, "root")); n != 0 {
		t.Fatalf("no profiles, yet %d notice(s)", n)
	}

	RootDB.Set(retiredProfilesTable, "a", retiredProfile{Name: "Front Desk", Users: []string{"erin"},
		Removes: []string{"api_keys"}, Tools: []string{"contacts_search"}})
	RootDB.Set(retiredProfilesTable, "b", retiredProfile{Name: "Everyone", StartPath: "/notes"})
	RetireUserProfiles(RootDB)
	got := notices.List(RootDB, "root")
	if len(got) != 1 {
		t.Fatalf("the administrator got %d notices, want 1", len(got))
	}
	for _, want := range []string{"Front Desk (for erin): took away API keys; lent only these desktop tools: contacts_search.",
		"Everyone (for everyone without another profile): started at /notes."} {
		if !strings.Contains(got[0].Body, want) {
			t.Errorf("the notice does not say %q:\n%s", want, got[0].Body)
		}
	}
	if len(notices.List(RootDB, "erin")) != 0 {
		t.Error("someone not an administrator was told")
	}
	if n := RootDB.CountKeys(retiredProfilesTable); n != 0 {
		t.Errorf("%d profile(s) left after telling", n)
	}
	if !PersonalFeature.APIKeys.AllowedFor("erin") {
		t.Error("a profile's restriction was carried over by itself")
	}
}
