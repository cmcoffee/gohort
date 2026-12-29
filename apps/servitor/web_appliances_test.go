package servitor

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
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
