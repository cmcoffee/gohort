package servitor

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/snugforge/kvlite"
)

// What was gathered about systems is kept when the person has no systems
// left at all, as a database reset leaves them: each system is saved
// encrypted whole, and the reset clears it and nothing else, so everything
// gathered read as dangling and the first look at the list deleted it. With
// systems, what belongs to none of them still goes.
func TestGatheredRecordsSurviveASystemListLeftEmpty(t *testing.T) {
	udb := &DBase{Store: kvlite.MemStore()}
	udb.Set(factsTable, "gone:os", "linux")
	udb.Set(notesTable, "gone", "a note")
	cleanDanglingRecords(udb)
	var fact, note string
	if !udb.Get(factsTable, "gone:os", &fact) || !udb.Get(notesTable, "gone", &note) {
		t.Fatal("with no systems at all, what was gathered was deleted")
	}

	saveAppliance(udb, "box", Appliance{ID: "box", Name: "box", Type: "ssh"})
	udb.Set(factsTable, "box:os", "linux")
	cleanDanglingRecords(udb)
	if udb.Get(factsTable, "gone:os", &fact) || udb.Get(notesTable, "gone", &note) {
		t.Error("with a system, what belongs to none was kept")
	}
	if !udb.Get(factsTable, "box:os", &fact) {
		t.Error("a system's own fact was deleted")
	}
}

// Opening one system hands back only whether its sudo and root passwords are
// saved, never the passwords: to the owner's edit form, and to everyone it is
// shared with, who at Read were handed the root password.
func TestOpeningASystemNeverHandsBackItsElevationPasswords(t *testing.T) {
	prevAuth := AuthDB
	auth := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prevAuth })
	for _, u := range []string{"alice", "carol"} {
		AuthSetUser(auth, u, "pw", false)
	}
	app, udb := sourcesApp(t)
	a := Appliance{ID: "web01", Name: "web01", Type: "ssh", Host: "web01.example.invalid", Owner: "alice",
		SudoPassword: "sudo-pw-1234", RootPassword: "root-pw-5678", AllowedUsers: []string{"carol"}, LevelsSet: true}
	udb.Set(applianceTable, a.ID, a)
	app.indexNamedShares("alice", a.ID, a.AllowedUsers)

	for _, who := range []string{"carol", "alice"} {
		w := httptest.NewRecorder()
		routed(app)(w, reqAs(t, http.MethodGet, "/api/appliance/web01", who, ""))
		body := w.Body.String()
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", who, w.Code, body)
		}
		if strings.Contains(body, "sudo-pw-1234") || strings.Contains(body, "root-pw-5678") {
			t.Errorf("%s was handed the system's elevation passwords: %s", who, body)
		}
		var got Appliance
		json.Unmarshal(w.Body.Bytes(), &got)
		if !got.HasSudoPassword || !got.HasRootPassword {
			t.Errorf("%s is not told the passwords are saved: %s", who, body)
		}
	}
}

// A save keeps a system's host key pin unless the system moved to another
// address; its owner sees the pin and a refused key, and trusts the refused
// one by name. Someone it is shared with does neither.
func TestASaveKeepsTheHostKeyAndTheOwnerTrustsANewOne(t *testing.T) {
	aliceAndBob(t)
	app := &Servitor{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	prev := hostKeyStore
	hostKeyStore = app.DB
	t.Cleanup(func() { hostKeyStore = prev })
	send := func(user, method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		raw := ""
		if body != nil {
			b, _ := json.Marshal(body)
			raw = string(b)
		}
		w := httptest.NewRecorder()
		routed(app)(w, reqAs(t, method, path, user, raw))
		return w
	}
	UserDB(app.DB, "alice").Set(applianceTable, "box", Appliance{ID: "box", Name: "box", Type: "ssh", Host: "box.example.com", Port: 22, Owner: "alice"})
	addr := sshAddr("box.example.com", 22)
	hostKeyStore.Set(hostKeyTable, hostPinKey("alice", "box", addr), "SHA256:old")
	if w := send("alice", http.MethodPost, "/api/appliances", map[string]any{"id": "box", "name": "box renamed", "type": "ssh", "host": "box.example.com", "port": 22, "allowed_users": []string{"bob"}, "full_access": []string{"bob"}}); w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	if pinned, _ := hostKeyState("alice", "box", addr); pinned != "SHA256:old" {
		t.Fatalf("an edit cleared the host key pin: %q", pinned)
	}
	hostKeyStore.Set(hostKeyOfferedTable, hostPinKey("alice", "box", addr), "SHA256:new")
	if body := send("alice", http.MethodGet, "/api/appliance-host-key?id=box", nil).Body.String(); !strings.Contains(body, `"pinned":"SHA256:old"`) || !strings.Contains(body, `"offered":"SHA256:new"`) {
		t.Errorf("the owner's view of the host key: %s", body)
	}
	if !strings.Contains(send("bob", http.MethodGet, "/api/appliance/box", nil).Body.String(), `"id":"box"`) {
		t.Fatal("the system is not shared with bob, so his refusal below proves nothing")
	}
	if w := send("bob", http.MethodGet, "/api/appliance-host-key?id=box", nil); w.Code != http.StatusForbidden {
		t.Errorf("someone it is shared with saw the host key: %d %s", w.Code, w.Body.String())
	}
	if w := send("bob", http.MethodPost, "/api/appliance-host-key", map[string]string{"id": "box", "fingerprint": "SHA256:new"}); w.Code != http.StatusForbidden {
		t.Errorf("someone it is shared with trusted a host key: %d %s", w.Code, w.Body.String())
	}
	if w := send("alice", http.MethodPost, "/api/appliance-host-key", map[string]string{"id": "box", "fingerprint": "SHA256:other"}); w.Code != http.StatusBadRequest {
		t.Errorf("a key the host did not present: %d %s", w.Code, w.Body.String())
	}
	if w := send("alice", http.MethodPost, "/api/appliance-host-key", map[string]string{"id": "box", "fingerprint": "SHA256:new"}); w.Code != http.StatusOK {
		t.Fatalf("trusting the new key: %d %s", w.Code, w.Body.String())
	}
	if pinned, offered := hostKeyState("alice", "box", addr); pinned != "SHA256:new" || offered != "" {
		t.Errorf("after trusting: pinned %q offered %q", pinned, offered)
	}
	// A pin made by address alone, before pins were per system, at the
	// address it moves to: the move starts it afresh there.
	hostKeyStore.Set(hostKeyTable, sshAddr("box2.example.com", 22), "SHA256:somebody-elses")
	if w := send("alice", http.MethodPost, "/api/appliances", map[string]any{"id": "box", "name": "box", "type": "ssh", "host": "box2.example.com", "port": 22}); w.Code != http.StatusOK {
		t.Fatalf("move: %d %s", w.Code, w.Body.String())
	}
	if pinned, _ := hostKeyState("alice", "box", sshAddr("box2.example.com", 22)); pinned != "" {
		t.Errorf("a system moved to another address kept a pin there: %q", pinned)
	}
}

// The server's own SSH key is the operator's identity. A system signs in
// with it only when an administrator saved it signed in from an address on
// admin_allowed_ips: by the owner's name alone, an admin's session from
// anywhere saved a system at 127.0.0.1 as root, with no key, and got the
// operator's shell (0.9.1343).
func TestOnlyAProvedAdminsSaveLendsTheServersKey(t *testing.T) {
	auth := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(auth, "root", "pw", true)
	AuthSetUser(auth, "bob", "pw", false)
	prevAuth, prevList := AuthDB, netgate.LoadAdminAllowedIPsFunc
	AuthDB = func() Database { return auth }
	netgate.LoadAdminAllowedIPsFunc = func() string { return "10.0.0.0/8" }
	t.Cleanup(func() { AuthDB, netgate.LoadAdminAllowedIPsFunc = prevAuth, prevList })
	app := &Servitor{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	prevPins := hostKeyStore
	hostKeyStore = app.DB
	t.Cleanup(func() { hostKeyStore = prevPins })
	save := func(user, addr string, body map[string]any) Appliance {
		t.Helper()
		b, _ := json.Marshal(body)
		r := reqAs(t, http.MethodPost, "/api/appliances", user, string(b))
		r.RemoteAddr = addr + ":5000"
		w := httptest.NewRecorder()
		routed(app)(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("save by %s from %s: %d %s", user, addr, w.Code, w.Body.String())
		}
		var out Appliance
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.ID == "" {
			t.Fatalf("save reply: %s", w.Body.String())
		}
		var stored Appliance
		if !UserDB(app.DB, user).Get(applianceTable, out.ID, &stored) {
			t.Fatalf("%s's system %s was not stored", user, out.ID)
		}
		return stored
	}
	local := map[string]any{"name": "host", "type": "ssh", "host": "127.0.0.1", "port": 22, "user": "root", "ServerKey": true, "server_key": true}

	if a := save("root", "192.168.1.5", local); a.ServerKey || mayUseServerKey(a) {
		t.Error("an admin signed in from an address off the list lent the system the server's key")
	}
	if a := save("bob", "10.1.2.3", local); a.ServerKey || mayUseServerKey(a) {
		t.Error("a non-admin's system was lent the server's key")
	}
	proved := save("root", "10.1.2.3", local)
	if !proved.ServerKey || !mayUseServerKey(proved) {
		t.Fatal("an admin signed in from a listed address could not lend their system the server's key")
	}
	// Kept by a save off the list that leaves where it points alone...
	renamed := save("root", "192.168.1.5", map[string]any{"id": proved.ID, "name": "renamed", "type": "ssh", "host": "127.0.0.1", "port": 22, "user": "root"})
	if !renamed.ServerKey {
		t.Error("renaming the system from off the list took the server's key away")
	}
	// ...and dropped by one that points it somewhere else.
	for _, moved := range []map[string]any{
		{"host": "10.9.9.9", "port": 22, "user": "root"},
		{"host": "127.0.0.1", "port": 2222, "user": "root"},
		{"host": "127.0.0.1", "port": 22, "user": "deploy"},
	} {
		body := map[string]any{"id": proved.ID, "name": "renamed", "type": "ssh"}
		for k, v := range moved {
			body[k] = v
		}
		if a := save("root", "192.168.1.5", body); a.ServerKey {
			t.Errorf("moved from off the list to %v, the system kept the server's key", moved)
		}
		save("root", "10.1.2.3", map[string]any{"id": proved.ID, "name": "renamed", "type": "ssh", "host": "127.0.0.1", "port": 22, "user": "root"})
	}
	// The connection reads the grant: an admin's system saved off the list
	// has no way in but its own key or password, and says how to fix it,
	// before anything is dialled.
	unproved := save("root", "192.168.1.5", local)
	if d := dialerFor(unproved); !d.input.no_home_key {
		t.Error("the connection of a system saved off the list may fall back to the server's key")
	} else if err := d.connect(); err == nil || !strings.Contains(err.Error(), "save the system again from such an address") {
		t.Errorf("connecting with nothing to sign in with: %v", err)
	}
	if dialerFor(proved).input.no_home_key {
		t.Error("the connection of a system a proved admin saved may not use the server's key")
	}
	// A proved admin's save of someone else's system lends it nothing.
	if serverKeyOnSave(Appliance{Type: "ssh", Host: "127.0.0.1"}, Appliance{}, false, "bob", true) {
		t.Error("a proved admin's save lent a non-admin's system the server's key")
	}
	// An owner no longer an admin loses it, whatever was saved.
	AuthSetUser(auth, "root", "", false)
	if mayUseServerKey(proved) || !dialerFor(proved).input.no_home_key {
		t.Error("an owner who is no longer an admin still signs in with the server's key")
	}
}
