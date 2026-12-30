package servitor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/snugforge/kvlite"
)

// isolatedSetting sets who may mark a system isolated, for one test.
func isolatedSetting(t *testing.T, choice int) {
	t.Helper()
	tdb := &DBase{Store: kvlite.MemStore()}
	tdb.Set(WebTable, isolatedTunable, float64(choice))
	SetTunablesDB(tdb)
	t.Cleanup(func() { SetTunablesDB(nil) })
}

// isolatedUsers makes root an administrator and alice and bob not.
func isolatedUsers(t *testing.T) {
	t.Helper()
	prevAuth, prevRoot := AuthDB, RootDB
	auth := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(auth, "root", "pw", true)
	AuthSetUser(auth, "alice", "pw", false)
	AuthSetUser(auth, "bob", "pw", false)
	AuthDB = func() Database { return auth }
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot })
}

// On a system marked isolated, the owner's own runs and their agents' run
// every kind of command unasked except sending data out, which needs its own
// tick. Anyone else, a system not marked, and a deployment that does not
// allow it all get the usual settings; a grant for one agent on the system
// still decides for that agent.
func TestAnIsolatedSystemRunsItsOwnersCommandsUnasked(t *testing.T) {
	isolatedUsers(t)
	isolatedSetting(t, isolatedEveryone)
	udb := &DBase{Store: kvlite.MemStore()}
	saveAllowedCategories(udb, map[string]bool{string(RiskSysControl): true})
	box := Appliance{ID: "box-1", Type: "ssh", Owner: "alice", Isolated: true}

	set, scope := resolveRunGrant(udb, "", box, "alice")
	if scope != ScopeIsolated {
		t.Fatalf("the owner's run was decided by %q", scope)
	}
	for _, c := range AllRiskCategories {
		if want := c != RiskNetEgress; set[c] != want {
			t.Errorf("%s: unasked=%v, want %v", c, set[c], want)
		}
	}
	saveAllowedCategories(udb, map[string]bool{string(RiskNetEgress): true})
	if set, _ := resolveRunGrant(udb, "", box, "alice"); !set[RiskNetEgress] {
		t.Error("sending data out asked although the owner's own settings allow it")
	}
	saveAllowedCategories(udb, map[string]bool{})
	egress := box
	egress.IsolatedEgress = true
	if set, _ := resolveRunGrant(udb, "", egress, "alice"); !set[RiskNetEgress] {
		t.Error("sending data out asked although it was ticked")
	}

	usual := func(name string, a Appliance, user string) {
		t.Helper()
		if set, scope := resolveRunGrant(udb, "", a, user); scope == ScopeIsolated || set[RiskFileDelete] {
			t.Errorf("%s: decided by %q, file changes unasked=%v", name, scope, set[RiskFileDelete])
		}
	}
	usual("someone it is shared with", box, "bob")
	usual("a run with no user", box, "")
	notMarked := box
	notMarked.Isolated = false
	usual("a system not marked", notMarked, "alice")
	noOwner := box
	noOwner.Owner = ""
	usual("a record with no owner", noOwner, "alice")
	local := box
	local.Type = "command"
	usual("a local command system", local, "alice")

	SaveCommandGrant(udb, "agent-1", "box-1", []string{string(RiskSysControl)})
	if set, scope := resolveRunGrant(udb, "agent-1", box, "alice"); scope != ScopeAgentAppliance || set[RiskFileDelete] {
		t.Errorf("the agent's own grant on this system did not decide: %q, file changes unasked=%v", scope, set[RiskFileDelete])
	}
	if _, scope := resolveRunGrant(udb, "agent-2", box, "alice"); scope != ScopeIsolated {
		t.Errorf("an agent with no grant here was decided by %q", scope)
	}

	isolatedSetting(t, isolatedNobody)
	usual("a deployment that allows nobody", box, "alice")
	isolatedSetting(t, isolatedAdmins)
	usual("a deployment that allows administrators, for a non-administrator", box, "alice")
	rootBox := box
	rootBox.Owner = "root"
	if _, scope := resolveRunGrant(udb, "", rootBox, "root"); scope != ScopeIsolated {
		t.Errorf("an administrator's system was decided by %q", scope)
	}
}

// Through the real gate: the owner's agent runs a delete unasked and is still
// refused sending data out, and the same delete by an agent of someone the
// system is shared with is refused.
func TestTheGateHonoursAnIsolatedSystem(t *testing.T) {
	isolatedUsers(t)
	isolatedSetting(t, isolatedEveryone)
	udb := &DBase{Store: kvlite.MemStore()}
	box := Appliance{ID: "box-1", Type: "ssh", Owner: "alice", Isolated: true}
	run := func(user string, cat RiskCategory) error {
		ctx := WithActingAgent(context.Background(), "agent-1")
		pr := &probeRun{ctx: ctx, id: "s-iso", appliance: box, udb: udb, userID: user, ownerUser: "alice"}
		return pr.gateHits("rm -rf /srv/cache", []risk_hit{{cat: cat, reason: "test"}})
	}
	if err := run("alice", RiskFileDelete); err != nil {
		t.Errorf("the owner's agent was asked on an isolated system: %v", err)
	}
	if err := run("alice", RiskNetEgress); err == nil {
		t.Error("sending data out ran unasked without its tick")
	}
	if err := run("bob", RiskFileDelete); err == nil {
		t.Error("an agent of someone the system is shared with ran unasked")
	}
}

// Saving: only the owner turns it on or off, only where the deployment
// allows it for them, only on an SSH system, and sending data out only on
// top of it. One already on is kept when the deployment stops allowing it.
func TestOnlyTheOwnerMarksASystemIsolated(t *testing.T) {
	isolatedUsers(t)
	isolatedSetting(t, isolatedAdmins)
	app := &Servitor{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	alice := UserDB(app.DB, "alice")
	root := UserDB(app.DB, "root")
	alice.Set(applianceTable, "a1", Appliance{ID: "a1", Name: "lab", Type: "ssh", Host: "lab.example.test", User: "root", Owner: "alice", AllowedUsers: []string{"root"}})
	app.indexNamedShares("alice", "a1", []string{"root"})
	root.Set(applianceTable, "r1", Appliance{ID: "r1", Name: "bench", Type: "ssh", Host: "bench.example.test", User: "root", Owner: "root"})
	post := func(user, body string) (int, string) {
		w := httptest.NewRecorder()
		routed(app)(w, reqAs(t, http.MethodPost, "/api/appliances", user, body))
		return w.Code, w.Body.String()
	}
	stored := func(udb Database, id string) Appliance {
		var a Appliance
		udb.Get(applianceTable, id, &a)
		return a
	}

	if code, body := post("alice", `{"id":"a1","type":"ssh","name":"lab","host":"lab.example.test","isolated":true}`); code != http.StatusBadRequest || !strings.Contains(body, "administrator decides") {
		t.Errorf("a non-administrator marked a system where only administrators may: %d %s", code, body)
	}
	if code, body := post("root", `{"id":"r1","type":"ssh","name":"bench","host":"bench.example.test","isolated":true,"isolated_egress":true,"isolated_available":true}`); code != http.StatusOK {
		t.Fatalf("an administrator could not mark their own system: %d %s", code, body)
	}
	if a := stored(root, "r1"); !a.Isolated || !a.IsolatedEgress || a.IsolatedAvailable {
		t.Errorf("stored %+v", a)
	}
	if code, _ := post("root", `{"id":"r1","type":"ssh","name":"bench","host":"bench.example.test","isolated_egress":true}`); code != http.StatusOK {
		t.Fatal("turning it off failed")
	}
	if a := stored(root, "r1"); a.Isolated || a.IsolatedEgress {
		t.Errorf("sending data out stayed ticked without isolated: %+v", a)
	}

	isolatedSetting(t, isolatedEveryone)
	if code, body := post("alice", `{"id":"a1","type":"ssh","name":"lab","host":"lab.example.test","isolated":true}`); code != http.StatusOK {
		t.Fatalf("the owner could not mark their system: %d %s", code, body)
	}
	if code, body := post("root", `{"id":"a1","type":"ssh","name":"lab2","host":"lab.example.test"}`); code != http.StatusOK {
		t.Fatalf("an administrator's edit of a shared system failed: %d %s", code, body)
	}
	if a := stored(alice, "a1"); !a.Isolated || a.Name != "lab2" {
		t.Errorf("an administrator's edit changed the owner's switch: %+v", a)
	}
	if code, _ := post("root", `{"id":"a1","type":"ssh","name":"lab","host":"lab.example.test","isolated":true,"isolated_egress":true}`); code != http.StatusOK || stored(alice, "a1").IsolatedEgress {
		t.Error("an administrator ticked sending data out on someone else's system")
	}

	isolatedSetting(t, isolatedNobody)
	if code, body := post("alice", `{"id":"a1","type":"ssh","name":"lab","host":"lab.example.test","isolated":true}`); code != http.StatusOK {
		t.Errorf("an edit of a system already marked was refused once the deployment stopped allowing it: %d %s", code, body)
	}
	w := httptest.NewRecorder()
	routed(app)(w, reqAs(t, http.MethodGet, "/api/appliance/a1", "alice", ""))
	var got Appliance
	json.Unmarshal(w.Body.Bytes(), &got)
	if !got.Isolated || got.IsolatedAvailable {
		t.Errorf("the form was not told the switch no longer has effect: %+v", got)
	}
}

// Under Administrators only, an administrator turns isolated on only from a
// save that proved them one: from an address off admin_allowed_ips their
// name alone is refused like anybody's. Under Everyone no proof is asked
// (0.9.1350).
func TestAnAdministratorMarksIsolatedOnlyFromAProvedSave(t *testing.T) {
	isolatedUsers(t)
	isolatedSetting(t, isolatedAdmins)
	app := &Servitor{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	UserDB(app.DB, "root").Set(applianceTable, "r1", Appliance{ID: "r1", Name: "bench", Type: "ssh", Host: "bench.example.test", User: "root", Owner: "root"})
	post := func(body string) (int, string) {
		w := httptest.NewRecorder()
		routed(app)(w, reqAs(t, http.MethodPost, "/api/appliances", "root", body))
		return w.Code, w.Body.String()
	}
	prev := netgate.LoadAdminAllowedIPsFunc
	t.Cleanup(func() { netgate.LoadAdminAllowedIPsFunc = prev })
	// The test's requests come from 192.0.2.1.
	netgate.LoadAdminAllowedIPsFunc = func() string { return "10.0.0.0/8" }
	mark := `{"id":"r1","type":"ssh","name":"bench","host":"bench.example.test","isolated":true}`
	if code, body := post(mark); code != http.StatusBadRequest {
		t.Errorf("an unproved administrator marked their system isolated: %d %s", code, body)
	}
	netgate.LoadAdminAllowedIPsFunc = func() string { return "192.0.2.0/24" }
	if code, body := post(mark); code != http.StatusOK {
		t.Errorf("a proved administrator could not mark their system isolated: %d %s", code, body)
	}
	if isolatedMayBeMarked("alice", true) || !isolatedMayBeMarked("root", true) || isolatedMayBeMarked("root", false) {
		t.Error("under Administrators only, the mark takes a proved administrator")
	}
	isolatedSetting(t, isolatedEveryone)
	if !isolatedMayBeMarked("alice", false) {
		t.Error("under Everyone, anybody marks their own system without proof")
	}
}
