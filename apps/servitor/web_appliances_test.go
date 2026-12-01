package servitor

import (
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
