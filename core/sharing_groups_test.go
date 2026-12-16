package core

// Sharing an agent, skill or collection with a group: the group rides in the
// recipient list as "group:<id>", reaches its members while its administrator
// lets members share with it and the owner is still in it, and membership is
// read at the check.

import (
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core/peershare"
	"github.com/cmcoffee/snugforge/kvlite"
)

// groupShareFixture is alice and bob in the "Ops" group (members may share),
// carol in no group, and dana in "Bundle" (members may not share). It returns
// the auth store and the Ops group id.
func groupShareFixture(t *testing.T) (Database, string) {
	t.Helper()
	adb := &DBase{Store: kvlite.MemStore()}
	prevAuth, prevRoot, prevVec := AuthDB, RootDB, VectorDB
	AuthDB = func() Database { return adb }
	RootDB, VectorDB = &DBase{Store: kvlite.MemStore()}, &DBase{Store: kvlite.MemStore()}
	ops, _ := SaveAppGroup(adb, AppGroup{ID: "g-ops", Name: "Ops", Shareable: true})
	SaveAppGroup(adb, AppGroup{ID: "g-bundle", Name: "Bundle"})
	t.Cleanup(func() {
		DeleteAppGroup(adb, "g-ops")
		DeleteAppGroup(adb, "g-bundle")
		AuthDB, RootDB, VectorDB = prevAuth, prevRoot, prevVec
	})
	adb.Set(AuthTable, "user:alice", AuthUser{Username: "alice", Groups: []string{"g-ops"}})
	adb.Set(AuthTable, "user:bob", AuthUser{Username: "bob", Groups: []string{"g-ops"}})
	adb.Set(AuthTable, "user:carol", AuthUser{Username: "carol"})
	adb.Set(AuthTable, "user:dana", AuthUser{Username: "dana", Groups: []string{"g-bundle"}})
	return adb, ops.ID
}

func TestAGroupEntryReachesItsMembers(t *testing.T) {
	adb, ops := groupShareFixture(t)
	list := []string{"group:" + ops}
	if !SharedWithUser(list, "alice", "bob") {
		t.Error("a member of the group alice shared with does not have it")
	}
	if SharedWithUser(list, "alice", "carol") {
		t.Error("somebody outside the group has it")
	}
	if !SharedWithUser([]string{"carol"}, "alice", "carol") {
		t.Error("a name on the list stopped working")
	}
	// A group alice is not in reaches nobody through her.
	if SharedWithUser([]string{"group:g-bundle"}, "alice", "dana") {
		t.Error("a group the owner is not in (and that does not share) carried her share")
	}
	if got := ShareRecipientKeys("bob"); len(got) != 2 || got[0] != "bob" || got[1] != "group:"+ops {
		t.Errorf("bob's keys = %v", got)
	}
	// Every team dana is on is a key: whether an entry for it still reaches
	// is the owner's to say, and every lookup checks the record it finds.
	if got := ShareRecipientKeys("dana"); strings.Join(got, ",") != "dana,group:g-bundle" {
		t.Errorf("dana's keys = %v", got)
	}
	if got := ShareMembers(append(list, "carol"), "alice"); strings.Join(got, ",") != "bob,carol" {
		t.Errorf("members = %v, want bob and carol (the owner left out)", got)
	}
	if got := ShareRecipientsText([]string{"carol", "group:" + ops, "group:gone"}); got != "carol, the Ops team, a removed team" {
		t.Errorf("text = %q", got)
	}

	// The owner leaving takes the share with her; so does the administrator
	// turning sharing off for the group.
	adb.Set(AuthTable, "user:alice", AuthUser{Username: "alice"})
	if SharedWithUser(list, "alice", "bob") {
		t.Error("the share outlived its owner leaving the group")
	}
	adb.Set(AuthTable, "user:alice", AuthUser{Username: "alice", Groups: []string{"g-ops"}})
	SaveAppGroup(adb, AppGroup{ID: ops, Name: "Ops"})
	if SharedWithUser(list, "alice", "bob") {
		t.Error("the share outlived the group's sharing being turned off")
	}
}

// The picker offers alice's shareable groups after the people, and only when
// the kind asked for them.
// Someone on a team that shares with anyone shares into a team they are not
// on, even one that keeps its own members to individuals: maintainers sharing
// into a restricted team. It stops when they leave that team, or it stops
// sharing with anyone. An administrator shares with any team; nobody else
// reaches past their own teams.
func TestATeamThatSharesWithAnyoneReachesOtherTeams(t *testing.T) {
	adb, _ := groupShareFixture(t)
	SaveAppGroup(adb, AppGroup{ID: "g-keep", Name: "Keepers", Shareable: true, ShareAnyone: true})
	t.Cleanup(func() { DeleteAppGroup(adb, "g-keep") })
	adb.Set(AuthTable, "user:erin", AuthUser{Username: "erin", Groups: []string{"g-keep"}})
	adb.Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	into := []string{"group:g-bundle"}
	if !SharedWithUser(into, "erin", "dana") {
		t.Error("a keeper's share did not reach the restricted team")
	}
	if !SharedWithUser(into, "root", "dana") {
		t.Error("an administrator's share did not reach a team they are not on")
	}
	if SharedWithUser(into, "alice", "dana") || SharedWithUser([]string{"group:g-keep"}, "alice", "erin") {
		t.Error("someone sharing among team members reached a team they are not on")
	}
	if got := ShareMembers(into, "erin"); strings.Join(got, ",") != "dana" {
		t.Errorf("members = %v", got)
	}
	picker := string(ShareCandidatesJSON("erin", true, false))
	for _, want := range []string{`"value":"group:g-bundle"`, `"value":"group:g-ops"`, `"value":"group:g-keep"`} {
		if !strings.Contains(picker, want) {
			t.Errorf("the keeper's picker is missing %s: %s", want, picker)
		}
	}
	if !strings.Contains(picker, `"label":"Team: Bundle","desc":"1 member"`) || !strings.Contains(picker, `"label":"Team: Keepers","desc":"0 other members"`) {
		t.Errorf("a team counts its members, and the owner's own its other members: %s", picker)
	}
	// Show members: who a team reaches, named, for anyone who may share with
	// it, the keeper included though she is not on it; never the owner.
	if !strings.Contains(picker, `"label":"Team: Bundle","desc":"1 member","named":true,"members":["dana"]`) ||
		strings.Contains(picker, `"label":"Team: Keepers","desc":"0 other members","named":true,"members"`) {
		t.Errorf("a team does not name who it reaches: %s", picker)
	}

	if got := ShareMembers(into, "alice"); len(got) != 0 {
		t.Errorf("a team alice may not share with counted its members for her: %v", got)
	}
	admin := string(ShareCandidatesJSON("root", true, false))
	if !strings.Contains(admin, `"value":"group:g-bundle"`) || !strings.Contains(admin, `"value":"group:g-ops"`) {
		t.Errorf("an administrator's picker leaves out a team: %s", admin)
	}
	// A removed team is nobody's: dana still carrying its id reaches nothing
	// through it, from a keeper or an administrator, and it is no key.
	adb.Set(AuthTable, "user:dana", AuthUser{Username: "dana", Groups: []string{"g-bundle", "g-gone"}})
	gone := []string{"group:g-gone"}
	if SharedWithUser(gone, "erin", "dana") || SharedWithUser(gone, "root", "dana") {
		t.Error("a share to a removed team reached somebody")
	}
	if got := ShareRecipientKeys("dana"); strings.Join(got, ",") != "dana,group:g-bundle" {
		t.Errorf("a removed team is a key: %v", got)
	}

	adb.Set(AuthTable, "user:erin", AuthUser{Username: "erin"})
	if SharedWithUser(into, "erin", "dana") {
		t.Error("the share outlived its owner leaving the team that shares with anyone")
	}
	adb.Set(AuthTable, "user:erin", AuthUser{Username: "erin", Groups: []string{"g-keep"}})
	SaveAppGroup(adb, AppGroup{ID: "g-keep", Name: "Keepers", Shareable: true})
	if SharedWithUser(into, "erin", "dana") {
		t.Error("the share outlived the team going back to among team members")
	}
}

func TestThePickerOffersTheOwnersShareableGroups(t *testing.T) {
	groupShareFixture(t)
	with := string(ShareCandidatesJSON("alice", true, false))
	if !strings.Contains(with, `"value":"group:g-ops"`) || !strings.Contains(with, "Team: Ops") || !strings.Contains(with, `"desc":"1 other member"`) {
		t.Errorf("alice's shareable group is missing: %s", with)
	}
	if strings.Contains(with, "g-bundle") || strings.Contains(with, `"value":"alice"`) {
		t.Errorf("offered a group she may not share with, or herself: %s", with)
	}
	if without := string(ShareCandidatesJSON("alice", false, false)); strings.Contains(without, "group:") || !strings.Contains(without, `"value":"bob"`) {
		t.Errorf("a picker that did not ask for groups: %s", without)
	}
	// Everyone only where the kind offers it, and first.
	if strings.Contains(with, `"value":"*"`) {
		t.Errorf("Everyone offered by a kind that did not ask for it: %s", with)
	}
	if all := string(ShareCandidatesJSON("alice", true, true)); !strings.HasPrefix(all, `[{"value":"*","label":"Everyone"`) {
		t.Errorf("Everyone should lead the picker: %s", all)
	}
	// In a list, Everyone names nobody: the kind that offers it maps it to its
	// own setting, and one that does not cannot be widened by it.
	if SharedWithUser([]string{ShareEveryone}, "alice", "bob") {
		t.Error("a bare Everyone entry reached somebody")
	}
}

func TestASkillSharedWithAGroupReachesItsMembers(t *testing.T) {
	_, ops := groupShareFixture(t)
	if _, err := SaveSkill(RootDB, "alice", SkillRecord{ID: "s1", Name: "Triage", Instructions: "Assess.",
		AllowedUsers: []string{"group:" + ops}}); err != nil {
		t.Fatal(err)
	}
	if got := sharedSkillsFor(RootDB, "bob"); len(got) != 1 || got[0].SharedFrom != "alice" {
		t.Fatalf("bob, in Ops, does not have it: %+v", got)
	}
	if got := sharedSkillsFor(RootDB, "carol"); len(got) != 0 {
		t.Errorf("carol, outside Ops, has it: %+v", got)
	}
}

func TestACollectionSharedWithAGroupReachesItsMembers(t *testing.T) {
	_, ops := groupShareFixture(t)
	owner := UserDB(CollectionsDB(), "alice")
	if owner == nil {
		t.Skip("no per-user store in this configuration")
	}
	SaveCollection(owner, Collection{ID: "col-1", Owner: "alice", Name: "Runbooks",
		AllowedUsers: []string{"group:" + ops}, Contributors: []string{"group:" + ops}})
	if got := sharedCollectionsFor("bob"); len(got) != 1 {
		t.Fatalf("bob, in Ops, does not have it: %+v", got)
	}
	if _, ok := LoadCollection(UserDB(CollectionsDB(), "bob"), "bob", "col-1"); !ok {
		t.Error("bob cannot resolve it by id")
	}
	if got := sharedCollectionsFor("carol"); len(got) != 0 {
		t.Errorf("carol, outside Ops, has it: %+v", got)
	}
	c, _ := LoadCollection(owner, "alice", "col-1")
	if !CollectionContributor(c, "bob") || CollectionContributor(c, "carol") {
		t.Error("a contributing group should let its members add, and nobody else")
	}
}

func TestAToolSharedWithAGroupReachesItsMembers(t *testing.T) {
	_, ops := groupShareFixture(t)
	if err := AdminPersistTempTool(RootDB, "alice", TempTool{Name: "ssh_run"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := SetPersistentTempToolSharedWith(RootDB, "alice", "ssh_run", []string{"group:" + ops}); err != nil {
		t.Fatalf("share: %v", err)
	}
	if got := PeerSharedToolsFor(RootDB, "bob"); len(got) != 1 || got[0].Owner != "alice" {
		t.Fatalf("bob, in Ops, is not offered it: %+v", got)
	}
	if got := PeerSharedToolsFor(RootDB, "carol"); len(got) != 0 {
		t.Errorf("carol, outside Ops, is offered it: %+v", got)
	}
	if !toolStillOffered("alice", "ssh_run", "bob") || toolStillOffered("alice", "ssh_run", "carol") {
		t.Error("a tool bob took through the group should stay his, and carol never had it")
	}
}

// Sharing with a team you are on does not hand your own thing back to you as
// one shared with you: it showed twice on the owner's dashboard.
func TestSharingWithYourOwnTeamDoesNotShareItWithYou(t *testing.T) {
	_, ops := groupShareFixture(t)
	peershare.SetRecipients(RootDB, "shared_test_index", "alice", "a1", []string{"group:" + ops})
	if got := SharedRefsFor(RootDB, "shared_test_index", "alice"); len(got) != 0 {
		t.Errorf("alice's own agent is listed as shared with her: %+v", got)
	}
	if got := SharedRefsFor(RootDB, "shared_test_index", "bob"); len(got) != 1 || got[0].Owner != "alice" {
		t.Errorf("bob, on the team, is not shared it: %+v", got)
	}
}
