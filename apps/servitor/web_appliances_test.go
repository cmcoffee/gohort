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
