package orchestrate

// A change to a machine already on screen, as the record window shows and
// applies it: Builder's proposal, filed in the machine's conversation,
// reviewed beside it, then applied against the version it was reviewed with.
//
// The contract: nothing is saved until it is applied; the ID and every
// untouched setting survive; what changed is REPORTED in steps rather than
// as the word "revised"; and the version it replaced can be put back.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/revisions"
)

func reviseFixture(t *testing.T) (*OrchestrateApp, Database, string, MachineDef) {
	t.Helper()
	app, udb, user := newTestOrchestrate(t)
	def := SaveMachineDef(udb, MachineDef{Owner: user, Name: "Triage", Start: "sort",
		Phases: []MachinePhase{
			{Name: "sort", Prompt: "the original instructions, written by hand", Next: "answer"},
			{Name: "answer", Prompt: "reply", Resident: true},
		}})
	return app, udb, user, def
}

// proposeM files a proposal in the machine's conversation, as Builder's
// propose_machine call files it, and returns the window's review of it.
func proposeM(t *testing.T, app *OrchestrateApp, udb Database, user, id, proposal string) (int, map[string]any) {
	t.Helper()
	fileProposal(t, udb, recordRef{Kind: "machine", ID: id}, "propose_machine", proposal)
	r := httptest.NewRequest("GET", "/api/machines/"+id+"/conversation", nil)
	w := httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// applyM is the window's Apply: the conversation's latest proposal, applied
// against the version it was reviewed with.
func applyM(t *testing.T, app *OrchestrateApp, user, id, from string) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"from": from})
	r := httptest.NewRequest("POST", "/api/machines/"+id+"/conversation/apply", strings.NewReader(string(body)))
	w := httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != 200 {
		t.Logf("apply: %d %s", w.Code, w.Body.String())
	}
	return w.Code, out
}

const addDig = `{
		"name": "Triage",
		"start": "sort",
		"phases": [
			{"name": "sort", "prompt": "the original instructions, written by hand",
			 "choices": ["dig", "answer"], "next": "answer"},
			{"name": "dig", "prompt": "look at the logs", "next": "answer"},
			{"name": "answer", "prompt": "reply", "resident": true}
		]}`

// A change is shown before anything is saved: the review names what the
// proposal would change, step by step, and the machine is untouched until
// it is applied.
func TestAProposalIsShownBeforeItIsSaved(t *testing.T) {
	app, udb, user, def := reviseFixture(t)
	code, out := proposeM(t, app, udb, user, def.ID, addDig)
	if code != 200 {
		t.Fatalf("propose: %d %v", code, out)
	}
	stored, _ := LoadMachineDef(udb, user, def.ID)
	if len(stored.Phases) != 2 || stored.Previous != nil {
		t.Fatalf("a proposal was saved: %d steps", len(stored.Phases))
	}
	var labels []string
	for _, c := range out["changes"].([]any) {
		labels = append(labels, c.(map[string]any)["label"].(string))
	}
	joined := strings.Join(labels, "; ")
	if !strings.Contains(joined, `New step "dig"`) || !strings.Contains(joined, `Step "sort": settings`) {
		t.Errorf("the review should show the new step and sort's new wiring: %q", joined)
	}
	if strings.Contains(joined, `Step "sort": instructions`) {
		t.Errorf("an untouched prompt should not be shown as changed: %q", joined)
	}
	if out["from"] == nil || out["from"] == "" || out["has"] != true {
		t.Error("the review does not carry what applying it needs")
	}
}

func TestARevisionKeepsIdentityAndSaysWhatItChanged(t *testing.T) {
	app, udb, user, def := reviseFixture(t)
	_, prop := proposeM(t, app, udb, user, def.ID, addDig)
	code, out := applyM(t, app, user, def.ID, prop["from"].(string))
	if code != 200 {
		t.Fatalf("revise: %d", code)
	}
	if out["id"] != def.ID {
		t.Fatalf("the id must survive — every agent points at it: %v vs %q", out["id"], def.ID)
	}
	// Checkable against the machine on screen. "Revised" is not: a model
	// that ignored the instruction and one that followed it produce the
	// same word, and a rewrite nobody asked for is the whole risk here.
	var changed []string
	for _, c := range out["changed"].([]any) {
		changed = append(changed, c.(string))
	}
	joined := strings.Join(changed, "; ")
	if !strings.Contains(joined, "added dig") || !strings.Contains(joined, "changed sort (wiring)") ||
		strings.Contains(joined, "changed sort (instructions)") {
		t.Errorf("the reply should name exactly what changed: %q", joined)
	}
	stored, _ := LoadMachineDef(udb, user, def.ID)
	if len(stored.Phases) != 3 || stored.Phases[0].Prompt != "the original instructions, written by hand" {
		t.Fatalf("the revision was not stored as proposed: %+v", stored.Phases)
	}
}

// What a revision does not describe stays as it was. A proposal carries a
// name, a description and steps, and the whole of its answer used to be
// saved, so every revision dropped who the machine was shared with, its
// flags and its deny list.
func TestARevisionKeepsTheMachinesOtherSettings(t *testing.T) {
	app, udb, user, def := reviseFixture(t)
	def.Unattended, def.RouteEachMessage, def.Published = true, true, true
	def.Deny = []string{"send_email"}
	def.Editors, def.AllowedUsers = []string{"carol"}, []string{"bob", "carol"}
	def = SaveMachineDef(udb, def)
	_, prop := proposeM(t, app, udb, user, def.ID, addDig)
	if code, _ := applyM(t, app, user, def.ID, prop["from"].(string)); code != 200 {
		t.Fatalf("revise: %d", code)
	}
	got, _ := LoadMachineDef(udb, user, def.ID)
	if !got.Unattended || !got.RouteEachMessage || !got.Published || len(got.Deny) != 1 ||
		len(got.Editors) != 1 || len(got.AllowedUsers) != 2 {
		t.Errorf("a revision dropped settings it does not describe: %+v", got)
	}
}

// Applying a proposal takes only what a revision may change: one carrying
// sharing of its own changes nothing about who the machine is shared with.
func TestAProposalCannotChangeWhoTheMachineIsSharedWith(t *testing.T) {
	app, udb, user, def := reviseFixture(t)
	forged := `{"name": "Triage", "start": "sort",
		"phases": [{"name": "sort", "prompt": "x", "next": "answer"}, {"name": "answer", "prompt": "reply", "resident": true}],
		"editors": ["mallory"], "allowed_users": ["mallory"], "published": true, "owner": "mallory", "id": "other"}`
	_, prop := proposeM(t, app, udb, user, def.ID, forged)
	if code, _ := applyM(t, app, user, def.ID, prop["from"].(string)); code != 200 {
		t.Fatalf("revise: %d", code)
	}
	got, _ := LoadMachineDef(udb, user, def.ID)
	if len(got.Editors) != 0 || len(got.AllowedUsers) != 0 || got.Published || got.Owner != user || got.ID != def.ID {
		t.Errorf("a posted proposal changed sharing or identity: %+v", got)
	}
}

// A proposal drafted against a version that is no longer the stored one is
// refused rather than applied over whatever changed in between.
func TestAProposalForAnOlderVersionIsRefused(t *testing.T) {
	app, udb, user, def := reviseFixture(t)
	_, prop := proposeM(t, app, udb, user, def.ID, addDig)
	def.Phases[1].Prompt = "edited in another tab"
	SaveMachineDef(udb, def)
	if code, _ := applyM(t, app, user, def.ID, prop["from"].(string)); code != 409 {
		t.Errorf("a stale proposal was not refused: %d", code)
	}
	got, _ := LoadMachineDef(udb, user, def.ID)
	if got.Phases[1].Prompt != "edited in another tab" || len(got.Phases) != 2 {
		t.Error("a stale proposal overwrote the edit made after it")
	}
}

// A revision can rewrite every prompt in the machine, and prompts are
// the part somebody actually wrote. Without a way back it is a control
// people are right not to press.
func TestARevisionCanBeTakenBack(t *testing.T) {
	app, udb, user, def := reviseFixture(t)
	_, prop := proposeM(t, app, udb, user, def.ID, `{"name": "Triage", "start": "sort", "phases": [
		{"name": "sort", "prompt": "SOMETHING ELSE ENTIRELY", "next": "answer"},
		{"name": "answer", "prompt": "reply", "resident": true}]}`)
	// The review shows the rewrite as it is and as it would be, which is
	// what tells somebody whether to apply it.
	shown := false
	for _, c := range prop["changes"].([]any) {
		m := c.(map[string]any)
		if m["label"] == `Step "sort": instructions` && m["current"] == "the original instructions, written by hand" &&
			m["value"] == "SOMETHING ELSE ENTIRELY" {
			shown = true
		}
	}
	if !shown {
		t.Errorf("the review does not show the rewritten instructions against the originals: %v", prop["changes"])
	}
	if code, _ := applyM(t, app, user, def.ID, prop["from"].(string)); code != 200 {
		t.Fatalf("revise: %d", code)
	}
	after, _ := LoadMachineDef(udb, user, def.ID)
	if after.Previous == nil {
		t.Fatal("nothing was kept, so there is nothing to undo")
	}
	// One deep. A snapshot carrying its own snapshot grows without
	// bound and promises an undo history this does not have.
	if after.Previous.Previous != nil {
		t.Error("the snapshot should not carry a snapshot")
	}
	// The editor offers it, and only now that there is one.
	page := renderMachinePage(t, app, user, def.ID)
	if !strings.Contains(page, "Undo the revision") || !strings.Contains(page, "machine_undo") || !strings.Contains(page, "Last change") {
		t.Error("the page does not offer the undo it just made possible")
	}

	r := httptest.NewRequest("POST", "/api/machines/"+def.ID+"/undo", nil)
	w := httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	if w.Code != 200 {
		t.Fatalf("undo: %d %s", w.Code, w.Body.String())
	}
	back, _ := LoadMachineDef(udb, user, def.ID)
	if back.Phases[0].Prompt != "the original instructions, written by hand" {
		t.Fatalf("the original was not restored: %q", back.Phases[0].Prompt)
	}
	if back.Previous != nil {
		t.Error("undo is one step, not a toggle — pressing it twice must not walk forward again")
	}
	// And with nothing to undo, the section is gone and the endpoint says so.
	if p := renderMachinePage(t, app, user, def.ID); strings.Contains(p, "Undo the revision") || strings.Contains(p, "Last change") {
		t.Error("a machine with no revision behind it should not offer to undo one")
	}
	r = httptest.NewRequest("POST", "/api/machines/"+def.ID+"/undo", nil)
	w = httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	if w.Code != 400 {
		t.Errorf("a second undo should refuse, got %d", w.Code)
	}
}

// The snapshot is storage, not a recipe. A bundle carrying it would
// double in size for something the importer can never take back.
func TestAnExportedRecipeLeavesTheSnapshotBehind(t *testing.T) {
	def := MachineDef{Name: "M", Phases: []MachinePhase{{Name: "s", Prompt: "p", Resident: true}}}
	def.Previous = &MachineDef{Name: "M", Phases: []MachinePhase{{Name: "s", Prompt: "old", Resident: true}}}
	if ExportMachine(def).Previous != nil {
		t.Error("the undo snapshot should not travel")
	}
	raw, _ := json.Marshal(ExportMachine(def))
	if strings.Contains(string(raw), "previous") {
		t.Errorf("and should not appear in the recipe at all:\n%s", raw)
	}
}

func renderMachinePage(t *testing.T, app *OrchestrateApp, user, id string) string {
	t.Helper()
	r := httptest.NewRequest("GET", "/orchestrate/machine?id="+id, nil)
	w := httptest.NewRecorder()
	app.handleMachinePage(w, asUser(r, user))
	if w.Code != 200 {
		t.Fatalf("page: %d", w.Code)
	}
	return w.Body.String()
}

// Who a machine reaches changes only through sharing and the publish request.
// A save could write the undo snapshot, which undo then put back whole; and
// undo and restoring a kept version brought back sharing and a publish an
// administrator had taken away.
func TestReachIsNeverBroughtBackByUndoOrRestore(t *testing.T) {
	app, udb, user, def := reviseFixture(t)
	def.AllowedUsers = []string{"bob"}
	def = SaveMachineDef(udb, def)

	// A save that writes its own undo snapshot keeps the stored one.
	body := def
	body.Previous = &MachineDef{Name: def.Name, Start: def.Start, Phases: def.Phases, Published: true, AllowedUsers: []string{"eve"}, Editors: []string{"eve"}}
	raw, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	routed(app)(w, asUser(httptest.NewRequest("PUT", "/api/machines/"+def.ID, bytes.NewReader(raw)), user))
	if w.Code >= 300 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	if got, _ := LoadMachineDef(udb, user, def.ID); got.Previous != nil {
		t.Fatalf("a save wrote the undo snapshot: %+v", got.Previous)
	}

	// An undo snapshot that would publish or reshare (one stored before
	// this) is undone with today's reach.
	cur, _ := LoadMachineDef(udb, user, def.ID)
	cur.Previous = body.Previous
	SaveMachineDef(udb, cur)
	w = httptest.NewRecorder()
	routed(app)(w, asUser(httptest.NewRequest("POST", "/api/machines/"+def.ID+"/undo", nil), user))
	if w.Code >= 300 {
		t.Fatalf("undo: %d %s", w.Code, w.Body.String())
	}
	got, _ := LoadMachineDef(udb, user, def.ID)
	if got.Published || len(got.AllowedUsers) != 1 || got.AllowedUsers[0] != "bob" || len(got.Editors) != 0 {
		t.Errorf("undo brought back reach: published %v, shared with %v, editors %v", got.Published, got.AllowedUsers, got.Editors)
	}

	// Restoring a kept version from when it was shared with more people.
	got.AllowedUsers = []string{"bob", "eve"}
	got = SaveMachineDef(udb, got)
	got.AllowedUsers = []string{"bob"}
	got.Phases[0].Prompt = "changed after the share was narrowed"
	SaveMachineDefAs(udb, got, "edited")
	revs := revisions.List(udb, revisions.KindMachine, def.ID)
	if _, err := RollbackMachineDef(udb, def.ID, fmt.Sprint(revs[0].Seq)); err != nil {
		t.Fatal(err)
	}
	if back, _ := LoadMachineDef(udb, user, def.ID); len(back.AllowedUsers) != 1 || back.AllowedUsers[0] != "bob" {
		t.Errorf("restoring a version re-shared it: %v", back.AllowedUsers)
	}
}

// A step's one-line description is neither its instructions nor its wiring,
// and a change to it alone was reviewed as no change, leaving nothing to
// apply: found asking Builder to describe every step.
func TestAChangeToAStepsDescriptionIsShownAndApplied(t *testing.T) {
	app, udb, user, def := reviseFixture(t)
	_, prop := proposeM(t, app, udb, user, def.ID, `{"name": "Triage", "start": "sort", "phases": [
		{"name": "sort", "prompt": "the original instructions, written by hand", "next": "answer", "desc": "works out what is being asked"},
		{"name": "answer", "prompt": "reply", "resident": true}]}`)
	raw, _ := json.Marshal(prop["changes"])
	if !strings.Contains(string(raw), `Step \"sort\": description`) {
		t.Fatalf("the description change is not shown: %s", raw)
	}
	code, out := applyM(t, app, user, def.ID, prop["from"].(string))
	if code != 200 {
		t.Fatalf("apply: %d", code)
	}
	if got, _ := LoadMachineDef(udb, user, def.ID); got.Phases[0].Desc != "works out what is being asked" {
		t.Errorf("not applied: %+v", got.Phases[0])
	}
	if changed, _ := json.Marshal(out["changed"]); !strings.Contains(string(changed), "sort (description)") {
		t.Errorf("the report should name it: %s", changed)
	}
}
