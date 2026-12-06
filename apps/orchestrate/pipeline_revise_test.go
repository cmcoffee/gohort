package orchestrate

// A change to a pipeline that already exists, as the record window applies
// it: Builder's proposal, filed in the pipeline's conversation, applied
// against the version it was reviewed with.
//
// The machine version with one real difference: a pipeline is VALIDATED at
// every door, so a revision that would not run is refused rather than
// stored.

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

// reviseP applies a change the way the record window does: the proposal
// filed in the pipeline's conversation as Builder's propose_pipeline call
// files it, then Apply against the version on screen.
func reviseP(t *testing.T, app *OrchestrateApp, udb Database, user, id, proposal string) *httptest.ResponseRecorder {
	t.Helper()
	def, _ := LoadPipelineDef(udb, user, id)
	from := definitionFingerprint(def)
	fileProposal(t, udb, recordRef{Kind: "pipeline", ID: id}, "propose_pipeline", proposal)
	return applyP(t, app, user, id, from)
}

// applyP is the window's Apply: the conversation's latest proposal, applied
// against the version it was reviewed with.
func applyP(t *testing.T, app *OrchestrateApp, user, id, from string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"from": from})
	r := httptest.NewRequest("POST", "/api/pipelines/"+id+"/conversation/apply", strings.NewReader(string(body)))
	w := httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	return w
}

func TestAPipelineRevisionKeepsIdentityAndSaysWhatItChanged(t *testing.T) {
	app, udb, user, def := stageEditFixture(t)
	// A well-behaved revision: one stage added, everything else back
	// exactly as it went in — including plan's model, which is the sort
	// of setting a careless rewrite drops silently.
	proposal := `{"name":"Research","stages":[
		{"name":"plan","kind":"worker","prompt":"break it up","model":"lead",
		 "output":[{"name":"queries","type":"list","desc":"q"}]},
		{"name":"dig","kind":"fanout","fan_over":"plan.queries","prompt":"research {item}",
		 "tools":["web_search"]},
		{"name":"check","kind":"worker","prompt":"verify {stage:dig}"},
		{"name":"answer","kind":"worker","prompt":"from {stage:dig}"}]}`

	w := reviseP(t, app, udb, user, def.ID, proposal)
	if w.Code != 200 {
		t.Fatalf("revise: %d %s", w.Code, w.Body.String())
	}
	var out struct {
		ID      string   `json:"id"`
		Changed []string `json:"changed"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if out.ID != def.ID {
		t.Fatalf("the id must survive — agents attach by it: %q vs %q", out.ID, def.ID)
	}
	joined := strings.Join(out.Changed, "; ")
	if !strings.Contains(joined, "added check") {
		t.Errorf("the reply should name what changed: %q", joined)
	}
	if strings.Contains(joined, "changed plan") {
		t.Errorf("an untouched stage should not be reported as changed: %q", joined)
	}

	stored, _ := LoadPipelineDef(udb, user, def.ID)
	if len(stored.Stages) != 4 {
		t.Fatalf("the revision was not stored: %d stages", len(stored.Stages))
	}
	if stored.Stages[0].Prompt != "break it up" {
		t.Error("a prompt the change did not touch was rewritten")
	}
}

// A revision can rewrite every prompt in the pipeline, and prompts are
// the part somebody actually wrote.
func TestAPipelineRevisionCanBeTakenBack(t *testing.T) {
	app, udb, user, def := stageEditFixture(t)
	proposal := `{"name":"Research","stages":[
		{"name":"plan","kind":"worker","prompt":"SOMETHING ELSE ENTIRELY",
		 "output":[{"name":"queries","type":"list","desc":"q"}]},
		{"name":"dig","kind":"fanout","fan_over":"plan.queries","prompt":"research {item}"},
		{"name":"answer","kind":"worker","prompt":"from {stage:dig}"}]}`

	if w := reviseP(t, app, udb, user, def.ID, proposal); w.Code != 200 {
		t.Fatalf("revise: %d %s", w.Code, w.Body.String())
	}
	after, _ := LoadPipelineDef(udb, user, def.ID)
	if after.Previous == nil {
		t.Fatal("nothing was kept, so there is nothing to undo")
	}
	if after.Previous.Previous != nil {
		t.Error("the snapshot should not carry a snapshot")
	}
	// The page offers it, and only now that there is one.
	r := httptest.NewRequest("GET", "/orchestrate/pipeline?id="+def.ID, nil)
	w := httptest.NewRecorder()
	app.handlePipelinePage(w, asUser(r, user))
	if !strings.Contains(w.Body.String(), "Undo the revision") {
		t.Error("the page does not offer the undo it just made possible")
	}

	r = httptest.NewRequest("POST", "/api/pipelines/"+def.ID+"/undo", nil)
	w = httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	if w.Code != 200 {
		t.Fatalf("undo: %d %s", w.Code, w.Body.String())
	}
	back, _ := LoadPipelineDef(udb, user, def.ID)
	if back.Stages[0].Prompt != "break it up" {
		t.Fatalf("the original was not restored: %q", back.Stages[0].Prompt)
	}
	if back.Previous != nil {
		t.Error("undo is one step, not a toggle")
	}
	// With nothing to undo, the button is gone and the endpoint refuses.
	r = httptest.NewRequest("GET", "/orchestrate/pipeline?id="+def.ID, nil)
	w = httptest.NewRecorder()
	app.handlePipelinePage(w, asUser(r, user))
	if strings.Contains(w.Body.String(), "Undo the revision") {
		t.Error("a pipeline with no revision behind it should not offer to undo one")
	}
	r = httptest.NewRequest("POST", "/api/pipelines/"+def.ID+"/undo", nil)
	w = httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	if w.Code != 400 {
		t.Errorf("a second undo should refuse, got %d", w.Code)
	}
}

// The snapshot is storage, not a recipe.
func TestAnExportedPipelineLeavesTheSnapshotBehind(t *testing.T) {
	d := PipelineDef{Name: "p", Stages: []PipelineStage{{Name: "s", Kind: StageWorker, Prompt: "p"}}}
	d.Previous = &PipelineDef{Name: "p", Stages: []PipelineStage{{Name: "s", Kind: StageWorker, Prompt: "old"}}}
	if ExportPipeline(d).Previous != nil {
		t.Error("the undo snapshot should not travel")
	}
	raw, _ := json.Marshal(ExportPipeline(d))
	if strings.Contains(string(raw), "previous") {
		t.Errorf("and should not appear in the recipe:\n%s", raw)
	}
}

// The reason the report exists, from life: the first version of the test
// above omitted plan's "model": "lead" from the stub reply, and the
// report caught it. A revision that quietly drops a setting nobody
// mentioned is exactly the failure this door risks, and "revised" as a
// reply would have hidden it.
func TestARevisionThatDropsASettingIsReported(t *testing.T) {
	app, udb, user, def := stageEditFixture(t)
	proposal := `{"name":"Research","stages":[
		{"name":"plan","kind":"worker","prompt":"break it up",
		 "output":[{"name":"queries","type":"list","desc":"q"}]},
		{"name":"dig","kind":"fanout","fan_over":"plan.queries","prompt":"research {item}",
		 "tools":["web_search"]},
		{"name":"answer","kind":"worker","prompt":"from {stage:dig}"}]}`

	w := reviseP(t, app, udb, user, def.ID, proposal)
	if w.Code != 200 {
		t.Fatalf("revise: %d %s", w.Code, w.Body.String())
	}
	var out struct {
		Changed []string `json:"changed"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	joined := strings.Join(out.Changed, "; ")
	if !strings.Contains(joined, "plan (wiring)") {
		t.Errorf("dropping plan's pinned model should be reported: %q", joined)
	}
	// Prose is untouched, so it is NOT reported as an instructions
	// change — the two are distinguished because they mean different
	// things to somebody deciding whether to undo.
	if strings.Contains(joined, "plan (instructions)") {
		t.Errorf("the prompt did not change: %q", joined)
	}
}

// What a revision does not describe stays as it was: a proposal carries a
// name, a description and stages, and the whole of its answer used to be
// saved, dropping sharing, flags and follow-ups on every revision.
func TestAPipelineRevisionKeepsItsOtherSettings(t *testing.T) {
	app, udb, user, def := stageEditFixture(t)
	def.Published, def.Editors, def.AllowedUsers = true, []string{"carol"}, []string{"bob"}
	def.SessionMeta = []string{"plan.queries"}
	def = SavePipelineDef(udb, def)
	proposal := `{"name":"Research","stages":[
		{"name":"plan","kind":"worker","prompt":"break it up","model":"lead",
		 "output":[{"name":"queries","type":"list","desc":"q"}]},
		{"name":"dig","kind":"fanout","fan_over":"plan.queries","prompt":"research {item}","tools":["web_search"]},
		{"name":"answer","kind":"worker","prompt":"from {stage:dig}, briefly"}]}`
	if w := reviseP(t, app, udb, user, def.ID, proposal); w.Code != 200 {
		t.Fatalf("revise: %d %s", w.Code, w.Body.String())
	}
	got, _ := LoadPipelineDef(udb, user, def.ID)
	if !got.Published || len(got.Editors) != 1 || len(got.AllowedUsers) != 1 || len(got.SessionMeta) != 1 {
		t.Errorf("a revision dropped settings it does not describe: %+v", got)
	}
	if got.Stages[2].Prompt != "from {stage:dig}, briefly" {
		t.Error("the change itself was not applied")
	}
}

// A proposal comes back from the page, so it is validated at apply as at
// every door, and one drafted against an older version is refused.
func TestAPipelineProposalIsCheckedWhenApplied(t *testing.T) {
	app, udb, user, def := stageEditFixture(t)
	from := definitionFingerprint(def)
	broken := `{"name":"Research","stages":[{"name":"plan","kind":"worker","prompt":"read {stage:nowhere.at_all}"}]}`
	if w := reviseP(t, app, udb, user, def.ID, broken); w.Code != 400 || !strings.Contains(w.Body.String(), "would not run") {
		t.Errorf("a proposal that would not run was not refused: %d %s", w.Code, w.Body.String())
	}
	def.Stages[0].Prompt = "edited in another tab"
	SavePipelineDef(udb, def)
	fileProposal(t, udb, recordRef{Kind: "pipeline", ID: def.ID}, "propose_pipeline",
		`{"name":"Research","stages":[{"name":"plan","kind":"worker","prompt":"x"}]}`)
	if w := applyP(t, app, user, def.ID, from); w.Code != 409 {
		t.Errorf("a stale proposal was not refused: %d %s", w.Code, w.Body.String())
	}
	got, _ := LoadPipelineDef(udb, user, def.ID)
	if got.Stages[0].Prompt != "edited in another tab" {
		t.Error("a refused proposal changed the pipeline")
	}
}

// A pipeline's reach changes only through sharing and the publish request:
// not by a save writing the undo snapshot, by undo, or by restoring a kept
// version (TestReachIsNeverBroughtBackByUndoOrRestore, for machines).
func TestAPipelinesReachIsNeverBroughtBack(t *testing.T) {
	app, udb, user, def := stageEditFixture(t)
	def.AllowedUsers = []string{"bob"}
	def = SavePipelineDef(udb, def)
	body := def
	body.Previous = &PipelineDef{Name: def.Name, Stages: def.Stages, Published: true, AllowedUsers: []string{"eve"}, Editors: []string{"eve"}}
	raw, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	routed(app)(w, asUser(httptest.NewRequest("PUT", "/api/pipelines/"+def.ID, bytes.NewReader(raw)), user))
	if w.Code >= 300 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	if got, _ := LoadPipelineDef(udb, user, def.ID); got.Previous != nil {
		t.Fatalf("a save wrote the undo snapshot: %+v", got.Previous)
	}
	cur, _ := LoadPipelineDef(udb, user, def.ID)
	cur.Previous = body.Previous
	SavePipelineDef(udb, cur)
	w = httptest.NewRecorder()
	routed(app)(w, asUser(httptest.NewRequest("POST", "/api/pipelines/"+def.ID+"/undo", nil), user))
	if w.Code >= 300 {
		t.Fatalf("undo: %d %s", w.Code, w.Body.String())
	}
	got, _ := LoadPipelineDef(udb, user, def.ID)
	if got.Published || len(got.AllowedUsers) != 1 || got.AllowedUsers[0] != "bob" || len(got.Editors) != 0 {
		t.Errorf("undo brought back reach: published %v, shared with %v, editors %v", got.Published, got.AllowedUsers, got.Editors)
	}
	got.AllowedUsers = []string{"bob", "eve"}
	got = SavePipelineDef(udb, got)
	got.AllowedUsers = []string{"bob"}
	got.Description = "changed after the share was narrowed"
	SavePipelineDefAs(udb, got, "edited")
	revs := revisions.List(udb, revisions.KindPipeline, def.ID)
	if _, err := RollbackPipelineDef(udb, def.ID, fmt.Sprint(revs[0].Seq)); err != nil {
		t.Fatal(err)
	}
	if back, _ := LoadPipelineDef(udb, user, def.ID); len(back.AllowedUsers) != 1 || back.AllowedUsers[0] != "bob" {
		t.Errorf("restoring a version re-shared it: %v", back.AllowedUsers)
	}
}
