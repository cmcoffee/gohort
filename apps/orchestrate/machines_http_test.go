package orchestrate

// The machines HTTP surface (machines_http.go) and the one place an
// agent gets pointed at a machine. Both are the whole path a person uses
// to try a machine live before the St3 UI exists, so they are worth a
// round trip through the real handlers rather than the store directly.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// authedApp returns an app whose requests authenticate as one user,
// plus a request builder that carries the session cookie.
func authedApp(t *testing.T) (*OrchestrateApp, func(method, path string, body any) *http.Request, Database) {
	t.Helper()
	root := &DBase{Store: kvlite.MemStore()}
	adb := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prev })
	adb.Set(AuthTable, "user:alice", AuthUser{Username: "alice"})
	token := AuthCreateSession(adb, "alice")

	app := &OrchestrateApp{}
	app.DB = root
	req := func(method, path string, body any) *http.Request {
		var r *http.Request
		if body == nil {
			r = httptest.NewRequest(method, path, nil)
		} else {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			r = httptest.NewRequest(method, path, bytes.NewReader(b))
		}
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: token})
		return r
	}
	return app, req, UserDB(root, "alice")
}

func machineBody() map[string]any {
	return map[string]any{
		"name":  "Triage",
		"start": "decompose",
		"phases": []map[string]any{
			{
				"name": "decompose", "desc": "Split the question up.",
				"prompt": "Break down: {input}", "next": "answer",
				"output": []map[string]any{{"name": "parts", "type": "list"}},
			},
			{
				"name": "answer", "desc": "Reply directly.", "resident": true,
				"prompt": "Answer, working from {state:decompose.parts}.",
			},
		},
	}
}

func TestMachinesHTTP_CreateListReadUpdateDelete(t *testing.T) {
	app, req, udb := authedApp(t)

	// Create.
	w := httptest.NewRecorder()
	routed(app)(w, req(http.MethodPost, "/api/machines", machineBody()))
	if w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created MachineDef
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("create decode: %v", err)
	}
	if created.ID == "" || created.Owner != "alice" || len(created.Phases) != 2 {
		t.Fatalf("create returned %+v", created)
	}

	// List.
	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodGet, "/api/machines", nil))
	var list struct{ Machines []machineRow }
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatalf("list decode: %v", err)
	}
	if len(list.Machines) != 1 || list.Machines[0].Phases != 2 || list.Machines[0].Start != "decompose" {
		t.Fatalf("list returned %+v", list.Machines)
	}

	// Read one.
	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodGet, "/api/machines/"+created.ID, nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "{state:decompose.parts}") {
		t.Fatalf("read one: %d %s", w.Code, w.Body.String())
	}

	// Update keeps identity, takes content.
	upd := machineBody()
	upd["name"] = "Triage v2"
	upd["id"] = "someone-elses-id"
	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodPut, "/api/machines/"+created.ID, upd))
	if w.Code != http.StatusOK {
		t.Fatalf("update: %d %s", w.Code, w.Body.String())
	}
	var updated MachineDef
	_ = json.Unmarshal(w.Body.Bytes(), &updated)
	if updated.ID != created.ID {
		t.Errorf("the client must not be able to reassign the id, got %s", updated.ID)
	}
	if updated.Name != "Triage v2" {
		t.Errorf("update should take the body's content, got %q", updated.Name)
	}

	// Export strips storage metadata.
	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodGet, "/api/machines/"+created.ID+"/export", nil))
	var recipe MachineDef
	_ = json.Unmarshal(w.Body.Bytes(), &recipe)
	if recipe.Owner != "" || !recipe.Created.IsZero() {
		t.Errorf("export should strip owner/timestamps, got %+v", recipe)
	}

	// Delete.
	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodDelete, "/api/machines/"+created.ID, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if _, ok := LoadMachineDef(udb, "alice", created.ID); ok {
		t.Error("machine should be gone")
	}
}

func TestMachinesHTTP_RejectsAnInvalidMachineWithTheRealReason(t *testing.T) {
	app, req, _ := authedApp(t)
	bad := machineBody()
	// Every phase transient: nowhere for a user turn to land.
	bad["phases"].([]map[string]any)[1]["resident"] = false
	bad["phases"].([]map[string]any)[1]["next"] = "decompose"

	w := httptest.NewRecorder()
	routed(app)(w, req(http.MethodPost, "/api/machines", bad))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d %s", w.Code, w.Body.String())
	}
	// The validator's message is the useful part — it has to reach the
	// author, not be swallowed into a generic "bad request".
	if !strings.Contains(w.Body.String(), "resident") {
		t.Errorf("expected the validator's reason, got %s", w.Body.String())
	}
}

func TestMachinesHTTP_ImportRoundTrip(t *testing.T) {
	app, req, _ := authedApp(t)
	w := httptest.NewRecorder()
	routed(app)(w, req(http.MethodPost, "/api/machines", machineBody()))
	var created MachineDef
	_ = json.Unmarshal(w.Body.Bytes(), &created)

	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodGet, "/api/machines/"+created.ID+"/export", nil))
	var recipe MachineDef
	_ = json.Unmarshal(w.Body.Bytes(), &recipe)

	// Importing the same recipe makes a COPY rather than clobbering the
	// original, because the traveled id is already taken.
	w = httptest.NewRecorder()
	app.handleMachineImport(w, req(http.MethodPost, "/api/machines/import", recipe))
	if w.Code != http.StatusOK {
		t.Fatalf("import: %d %s", w.Code, w.Body.String())
	}
	var imported MachineDef
	_ = json.Unmarshal(w.Body.Bytes(), &imported)
	if imported.ID == created.ID {
		t.Error("re-importing over an existing id should remint, not clobber")
	}
	if imported.Owner != "alice" || len(imported.Phases) != 2 {
		t.Errorf("import landed wrong: %+v", imported)
	}
}

// The machine printed in docs/design/agent-machines.md under "Trying one live",
// verbatim. It is the first thing anyone will paste at this endpoint, and
// a documented example that 400s is worse than no example — so it is
// posted here rather than trusted.
const docExampleMachine = `{
    "name": "Triage",
    "start": "decompose",
    "phases": [
      {"name": "decompose", "desc": "Split the question up.",
       "prompt": "Break the user request below into its parts.\n\n{input}",
       "next": "route",
       "output": [{"name": "parts", "type": "list", "desc": "the distinct questions being asked"}]},

      {"name": "route", "desc": "Pick a lane.",
       "prompt": "Given these parts:\n{state:decompose.parts}\n\nPick the phase that should answer.",
       "next_from": "target", "next": "answer",
       "output": [{"name": "target", "type": "string", "desc": "either answer or deep"}]},

      {"name": "answer", "desc": "Reply directly.", "resident": true,
       "prompt": "Answer plainly, working from what is settled below.",
       "guard": "the user has moved on to a subject the earlier breakdown does not cover",
       "guard_to": "decompose"},

      {"name": "deep", "desc": "Long-form work.", "resident": true,
       "prompt": "Take your time. Show your reasoning and cite what you used.",
       "guard": "the user has moved on to a subject the earlier breakdown does not cover",
       "guard_to": "decompose"}
    ]
  }`

func TestMachinesHTTP_TheDocumentedExampleValidates(t *testing.T) {
	app, req, _ := authedApp(t)
	var body any
	if err := json.Unmarshal([]byte(docExampleMachine), &body); err != nil {
		t.Fatalf("the documented example is not valid JSON: %v", err)
	}
	w := httptest.NewRecorder()
	routed(app)(w, req(http.MethodPost, "/api/machines", body))
	if w.Code != http.StatusOK {
		t.Fatalf("the documented example was rejected: %d %s", w.Code, w.Body.String())
	}
	var saved MachineDef
	_ = json.Unmarshal(w.Body.Bytes(), &saved)
	if len(saved.Phases) != 4 || saved.StartPhase() != "decompose" {
		t.Errorf("saved wrong: %+v", saved)
	}
}

func TestAgentSave_WholeRecordFormDoesNotClearTheMachine(t *testing.T) {
	// The footgun this guards: there is no machine control on the agent
	// edit form until St3, so a normal save posts the whole record
	// WITHOUT it. Without preservation, attaching a machine and then
	// editing anything else in the UI silently detaches it. Same rule
	// the guardrail and lock fields already follow.
	app, req, udb := authedApp(t)

	w := httptest.NewRecorder()
	routed(app)(w, req(http.MethodPost, "/api/agents", map[string]any{
		"name": "Wren", "orchestrator_prompt": "be helpful",
	}))
	if w.Code != http.StatusOK {
		t.Fatalf("create agent: %d %s", w.Code, w.Body.String())
	}
	var agent AgentRecord
	_ = json.Unmarshal(w.Body.Bytes(), &agent)

	// Attach via the partial-update path, which is how you do it today.
	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodPost, "/api/agents/"+agent.ID, map[string]any{"machine": "m-123"}))
	if w.Code != http.StatusOK {
		t.Fatalf("attach: %d %s", w.Code, w.Body.String())
	}
	if got, _ := loadAgent(udb, agent.ID); got.Machine != "m-123" {
		t.Fatalf("attach did not stick, got %q", got.Machine)
	}

	// Now a whole-record save from the edit form, carrying no machine.
	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodPost, "/api/agents", map[string]any{
		"id": agent.ID, "name": "Wren", "orchestrator_prompt": "be helpful and brief",
	}))
	if w.Code != http.StatusOK {
		t.Fatalf("form save: %d %s", w.Code, w.Body.String())
	}
	got, _ := loadAgent(udb, agent.ID)
	if got.Machine != "m-123" {
		t.Errorf("a form with no machine control must not clear it, got %q", got.Machine)
	}
	if got.OrchestratorPrompt != "be helpful and brief" {
		t.Errorf("the save should still take the fields the form DOES show, got %q", got.OrchestratorPrompt)
	}
}

// The JSON editor in the Machines modal PUTs the recipe and shows
// whatever comes back. That makes the PUT path's error text a user
// interface, not a log line.
func TestMachinesHTTP_EditKeepsIdentityAndExplainsRejections(t *testing.T) {
	app, req, udb := authedApp(t)
	w := httptest.NewRecorder()
	routed(app)(w, req(http.MethodPost, "/api/machines", machineBody()))
	var created MachineDef
	_ = json.Unmarshal(w.Body.Bytes(), &created)

	// An agent pointing at it must stay pointed at it across an edit —
	// the whole reason update exists rather than create-a-new-one.
	ag, err := saveAgent(udb, AgentRecord{Name: "Wren", Owner: "alice", OrchestratorPrompt: "hi", Machine: created.ID})
	if err != nil {
		t.Fatalf("seed agent: %v", err)
	}

	// What the editor actually sends: the recipe, no storage metadata.
	edited := map[string]any{
		"name": "Triage", "description": "now with a guard", "start": "decompose",
		"phases": []map[string]any{
			{"name": "decompose", "prompt": "Break down: {input}", "next": "answer",
				"output": []map[string]any{{"name": "parts", "type": "list"}}},
			{"name": "answer", "resident": true, "prompt": "Answer.",
				"guard": "they changed the subject", "guard_to": "decompose"},
		},
	}
	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodPut, "/api/machines/"+created.ID, edited))
	if w.Code != http.StatusOK {
		t.Fatalf("edit: %d %s", w.Code, w.Body.String())
	}
	back, ok := LoadMachineDef(udb, "alice", created.ID)
	if !ok || back.Description != "now with a guard" {
		t.Fatalf("the edit did not land: %+v", back)
	}
	if got, _ := loadAgent(udb, ag.ID); got.Machine != created.ID {
		t.Errorf("an edit must not detach the agents running it, got %q", got.Machine)
	}

	// A rejected edit has to say what is wrong — several things at once,
	// because the editor shows the response verbatim and a person fixing
	// one problem per save is a person who stops using the editor.
	broken := map[string]any{
		"name": "Triage", "start": "ghost",
		"phases": []map[string]any{
			{"name": "decompose", "prompt": "x", "next": "nowhere"},
			{"name": "answer", "resident": true, "prompt": "y", "model": "turbo"},
		},
	}
	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodPut, "/api/machines/"+created.ID, broken))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
	msg := w.Body.String()
	for _, want := range []string{"3 problems", "start names unknown step", "next names unknown step", "model must be"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the rejection should name %q; got: %s", want, msg)
		}
	}
	// And it must not have half-written the broken version.
	if again, _ := LoadMachineDef(udb, "alice", created.ID); again.Start != "decompose" {
		t.Errorf("a rejected edit must leave the stored machine alone, got start=%q", again.Start)
	}
}

// Attaching lives where you are standing when the question comes up.
func TestMachineAgentsAttachAndDetachFromTheEditor(t *testing.T) {
	app, udb, user := newTestOrchestrate(t)
	def := SaveMachineDef(udb, MachineDef{Owner: user, Name: "M", Start: "s",
		Phases: []MachinePhase{{Name: "s", Prompt: "p", Resident: true}}})
	wren, _ := saveAgent(udb, AgentRecord{Name: "Wren", Owner: user, OrchestratorPrompt: "hi"})
	crow, _ := saveAgent(udb, AgentRecord{Name: "Crow", Owner: user, OrchestratorPrompt: "hi"})

	r := httptest.NewRequest("POST", "/api/machines/"+def.ID+"/agents", strings.NewReader(`{"agents": ["`+wren.ID+`"]}`))
	w := httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	if w.Code != 200 {
		t.Fatalf("attach failed: %d %s", w.Code, w.Body.String())
	}
	got, _ := loadAgent(udb, wren.ID)
	if got.Machine != def.ID {
		t.Errorf("Wren should now run the machine, got %q", got.Machine)
	}
	if other, _ := loadAgent(udb, crow.ID); other.Machine != "" {
		t.Errorf("Crow was never in the set and must be untouched: %q", other.Machine)
	}

	// The whole-set POST detaches what is no longer checked.
	r = httptest.NewRequest("POST", "/api/machines/"+def.ID+"/agents", strings.NewReader(`{"agents": []}`))
	routed(app)(httptest.NewRecorder(), asUser(r, user))
	if got, _ = loadAgent(udb, wren.ID); got.Machine != "" {
		t.Errorf("unchecking should detach, got %q", got.Machine)
	}
}

// The small conveniences: a copy to experiment on, an order you can
// change, and a price derived from the definition.
func TestDuplicateAndMoveAndCost(t *testing.T) {
	app, udb, user := newTestOrchestrate(t)
	def := SaveMachineDef(udb, MachineDef{Owner: user, Name: "Inv", Start: "a",
		Phases: []MachinePhase{
			{Name: "a", Prompt: "p", Next: "c"},
			{Name: "b", Prompt: "p", Resident: true, Guard: "moved on"},
			{Name: "c", Prompt: "p", Resident: true},
		}})

	// Duplicate: a new id, a name that cannot be confused with the
	// original, same steps.
	r := httptest.NewRequest("POST", "/api/machines/"+def.ID+"/duplicate", nil)
	w := httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	if w.Code != 200 {
		t.Fatalf("duplicate failed: %d %s", w.Code, w.Body.String())
	}
	var dup struct{ ID, Name string }
	_ = json.Unmarshal(w.Body.Bytes(), &dup)
	if dup.ID == def.ID || dup.ID == "" {
		t.Fatalf("the copy needs its own id: %+v", dup)
	}
	if dup.Name != "Inv (copy)" {
		t.Errorf("the copy should say it is one, got %q", dup.Name)
	}
	// A second copy cannot collide with the first.
	r = httptest.NewRequest("POST", "/api/machines/"+def.ID+"/duplicate", nil)
	w = httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	var dup2 struct{ Name string }
	_ = json.Unmarshal(w.Body.Bytes(), &dup2)
	if dup2.Name != "Inv (copy 2)" {
		t.Errorf("copies should number themselves, got %q", dup2.Name)
	}

	// Move: b up swaps a and b; moving the first up is refused.
	r = httptest.NewRequest("POST", "/api/machines/"+def.ID+"/move",
		strings.NewReader(`{"name": "b", "dir": "up"}`))
	w = httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	if w.Code != 200 {
		t.Fatalf("move failed: %d %s", w.Code, w.Body.String())
	}
	moved, _ := LoadMachineDef(udb, user, def.ID)
	if got := strings.Join(moved.PhaseNames(), ","); got != "b,a,c" {
		t.Errorf("expected b,a,c after the move, got %s", got)
	}
	r = httptest.NewRequest("POST", "/api/machines/"+def.ID+"/move",
		strings.NewReader(`{"name": "b", "dir": "up"}`))
	w = httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	if w.Code != 400 {
		t.Errorf("moving the first step up should be refused, got %d", w.Code)
	}

	// Cost: derived per piece — the transient step, and the guard.
	text := costText(moved)
	for _, want := range []string{"a each cost one model call", "arriving in b", "guard"} {
		if !strings.Contains(text, want) {
			t.Errorf("the cost line should mention %q: %s", want, text)
		}
	}
}

// The checklist never shows hidden or app agents, so its whole-set save
// must never touch them — without this, a hidden agent legitimately
// running the machine is silently unplugged by every save.
func TestAgentsSaveLeavesHiddenAgentsAlone(t *testing.T) {
	app, udb, user := newTestOrchestrate(t)
	def := SaveMachineDef(udb, MachineDef{Owner: user, Name: "M", Start: "s",
		Phases: []MachinePhase{{Name: "s", Prompt: "p", Resident: true}}})
	ghost, _ := saveAgent(udb, AgentRecord{Name: "Ghost", Owner: user,
		OrchestratorPrompt: "hi", Hidden: true, Machine: def.ID})
	wren, _ := saveAgent(udb, AgentRecord{Name: "Wren", Owner: user, OrchestratorPrompt: "hi"})

	r := httptest.NewRequest("POST", "/api/machines/"+def.ID+"/agents", strings.NewReader(`{"agents": ["`+wren.ID+`"]}`))
	routed(app)(httptest.NewRecorder(), asUser(r, user))

	if got, _ := loadAgent(udb, ghost.ID); got.Machine != def.ID {
		t.Errorf("a hidden agent the checklist never showed must keep its machine, got %q", got.Machine)
	}
	if got, _ := loadAgent(udb, wren.ID); got.Machine != def.ID {
		t.Errorf("the checked agent should still attach, got %q", got.Machine)
	}
}

// Reordering must not move where a conversation BEGINS. An unset start
// resolves to the first step, and the editor shows that resolved value
// — so a machine that never chose one looks settled while actually
// being positional. Moving a step would then change the entry point
// with nobody touching the control that claims to say so.
func TestReorderingDoesNotMoveTheEntryPoint(t *testing.T) {
	app, udb, user := newTestOrchestrate(t)
	// No start: the shape an imported or drafted machine can arrive in
	// (the field is optional in the tool's spec).
	def := SaveMachineDef(udb, MachineDef{Owner: user, Name: "M", Phases: []MachinePhase{
		{Name: "triage", Prompt: "decide", Next: "answer"},
		{Name: "answer", Prompt: "reply", Resident: true},
	}})
	if def.Start != "" {
		t.Fatal("fixture should have no explicit start")
	}
	if def.StartPhase() != "triage" {
		t.Fatalf("an unset start resolves to the first step, got %q", def.StartPhase())
	}

	r := httptest.NewRequest("POST", "/api/machines/"+def.ID+"/move",
		strings.NewReader(`{"name": "answer", "dir": "up"}`))
	w := httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	if w.Code != 200 {
		t.Fatalf("move failed: %d %s", w.Code, w.Body.String())
	}

	moved, _ := LoadMachineDef(udb, user, def.ID)
	if got := strings.Join(moved.PhaseNames(), ","); got != "answer,triage" {
		t.Fatalf("the move should have happened: %s", got)
	}
	if moved.Start != "triage" {
		t.Errorf("the entry point should have been pinned before the move, got %q", moved.Start)
	}
	if moved.StartPhase() != "triage" {
		t.Errorf("a conversation should still begin where it did, got %q", moved.StartPhase())
	}
}
