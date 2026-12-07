package orchestrate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The `machine` grouped tool (machine_def_tool.go) — the surface a
// person or Builder actually authors machines through, plus the phase
// pill's endpoint and the agent-editor picker.

func machineToolFixture(t *testing.T) *chatTurn {
	t.Helper()
	root := &DBase{Store: kvlite.MemStore()}
	udb := UserDB(root, "u")
	app := &OrchestrateApp{}
	app.DB = root
	return &chatTurn{app: app, user: "u", udb: udb, agent: AgentRecord{ID: "builder", Owner: "u"}, changeAsk: approveEveryChange}
}

// toolPhases is the canonical two-phase shape as the LLM would send it:
// untyped maps straight off a JSON tool call.
func toolPhases() []any {
	return []any{
		map[string]any{
			"name": "decompose", "desc": "Split the question up.",
			"prompt": "Break down: {input}", "next": "answer",
			"output": []any{map[string]any{"name": "parts", "type": "list"}},
		},
		map[string]any{
			"name": "answer", "desc": "Reply directly.", "resident": true,
			"prompt": "Answer from {state:decompose.parts}.",
			"guard":  "the user has moved on", "guard_to": "decompose",
		},
	}
}

func TestMachineTool_CreateAttachesAndReports(t *testing.T) {
	turn := machineToolFixture(t)
	target, err := saveAgent(turn.udb, AgentRecord{Name: "Wren", Owner: "u", OrchestratorPrompt: "hi"})
	if err != nil {
		t.Fatalf("seed agent: %v", err)
	}

	out, err := turn.machineCreateOrUpdate(map[string]any{
		"name": "Triage", "phases": toolPhases(),
		"attach_to_agents": []any{"Wren"},
	}, false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !strings.Contains(out, "Created machine") || !strings.Contains(out, "decompose, answer") {
		t.Errorf("the result should name what was built: %s", out)
	}
	if !strings.Contains(out, "Wren") {
		t.Errorf("the result should confirm the attachment: %s", out)
	}
	got, _ := loadAgent(turn.udb, target.ID)
	if got.Machine == "" {
		t.Fatal("the agent should point at the machine")
	}
	def, ok := LoadMachineDef(turn.udb, "u", got.Machine)
	if !ok || def.Name != "Triage" || def.StartPhase() != "decompose" {
		t.Errorf("stored machine wrong: %+v", def)
	}
}

func TestMachineTool_UnattachedCreateSaysSo(t *testing.T) {
	// An unattached machine is inert — it has nowhere to run. Saying
	// nothing here is how someone builds one and then wonders why the
	// agent behaves exactly as before. But which agent runs it is the
	// person's: told only that nothing ran it, Builder made an agent nobody
	// asked for and attached the machine to it.
	turn := machineToolFixture(t)
	out, err := turn.machineCreateOrUpdate(map[string]any{"name": "Triage", "phases": toolPhases()}, false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, want := range []string{"Not attached to an agent yet", "the person's choice", "do not make an agent they did not ask for"} {
		if !strings.Contains(out, want) {
			t.Errorf("the result lacks %q: %s", want, out)
		}
	}
	// An unattended machine runs from its button, a schedule or a dispatch:
	// not being attached is no gap, and saying so sent Builder to attach it.
	steps := []any{
		map[string]any{"name": "locate", "desc": "Look the place up", "prompt": "Find {input}", "next": "report"},
		map[string]any{"name": "report", "desc": "Say what was found", "prompt": "Report it."},
	}
	out, err = turn.machineCreateOrUpdate(map[string]any{"name": "Runner", "phases": steps, "unattended": true}, false)
	if err != nil {
		t.Fatalf("create unattended: %v", err)
	}
	if strings.Contains(out, "attached") {
		t.Errorf("an unattended machine was told about attaching: %s", out)
	}
}

func TestMachineTool_RejectsAnUnrunnableMachineWithTheReason(t *testing.T) {
	turn := machineToolFixture(t)
	phases := toolPhases()
	phases[1].(map[string]any)["resident"] = false
	phases[1].(map[string]any)["next"] = "decompose"

	_, err := turn.machineCreateOrUpdate(map[string]any{"name": "Bad", "phases": phases}, false)
	if err == nil {
		t.Fatal("expected a machine with no resident phase to be refused")
	}
	if !strings.Contains(err.Error(), "resident") {
		t.Errorf("the validator's reason should reach the author, got: %v", err)
	}
	if len(ListMachineDefs(turn.udb, "u")) != 0 {
		t.Error("a refused create must store nothing")
	}
}

func TestMachineTool_ThinkAcceptsBothSpellings(t *testing.T) {
	// The field is a tri-state string, but every neighbouring surface has
	// trained the model to write think: true. Rejecting that costs a
	// round to learn a distinction the author does not care about.
	cases := map[any]string{
		true:   "on",
		false:  "off",
		"on":   "on",
		"off":  "off",
		"true": "on",
		nil:    "",
		"":     "",
	}
	for raw, want := range cases {
		if got := normalizePhaseThink(raw); got != want {
			t.Errorf("think=%#v: got %q, want %q", raw, got, want)
		}
	}
	// Anything else passes through for Validate to reject BY NAME, rather
	// than being silently coerced to a mode the author didn't ask for.
	if got := normalizePhaseThink("sometimes"); got != "sometimes" {
		t.Errorf("unknown values should reach the validator, got %q", got)
	}
}

func TestMachineTool_UpsertsOnUpdateOfSomethingThatIsNotThere(t *testing.T) {
	// After a REFUSED create nothing was stored, and the reflex is to
	// "fix it" with update. Same recovery the pipeline tool makes.
	turn := machineToolFixture(t)
	out, err := turn.machineCreateOrUpdate(map[string]any{"name": "Triage", "phases": toolPhases()}, true)
	if err != nil {
		t.Fatalf("update-as-upsert: %v", err)
	}
	if !strings.Contains(out, "nothing was stored under that name yet") {
		t.Errorf("the result should say what actually happened: %s", out)
	}
	if len(ListMachineDefs(turn.udb, "u")) != 1 {
		t.Error("the machine should have been stored")
	}
	// A partial patch with nothing to patch is still an error.
	if _, err := turn.machineCreateOrUpdate(map[string]any{"name": "Ghost"}, true); err == nil {
		t.Error("expected an error updating a machine that does not exist with no phases to store")
	}
}

func TestMachineTool_ListFlagsInertMachines(t *testing.T) {
	turn := machineToolFixture(t)
	if _, err := turn.machineCreateOrUpdate(map[string]any{"name": "Triage", "phases": toolPhases()}, false); err != nil {
		t.Fatalf("create: %v", err)
	}
	out, err := turn.machineList()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out, "Not attached to any agent (inert)") {
		t.Errorf("list should say which machines nothing runs: %s", out)
	}

	target, err := saveAgent(turn.udb, AgentRecord{Name: "Wren", Owner: "u", OrchestratorPrompt: "hi"})
	if err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	defs := ListMachineDefs(turn.udb, "u")
	target.Machine = defs[0].ID
	_, _ = saveAgent(turn.udb, target)

	out, _ = turn.machineList()
	if !strings.Contains(out, "Used by: Wren") {
		t.Errorf("list should name who runs it: %s", out)
	}
}

func TestMachineTool_DeleteDetachesFirst(t *testing.T) {
	// Otherwise the next session on that agent opens pointing at a
	// machine that no longer exists and quietly runs as a plain agent.
	turn := machineToolFixture(t)
	target, err := saveAgent(turn.udb, AgentRecord{Name: "Wren", Owner: "u", OrchestratorPrompt: "hi"})
	if err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	if _, err := turn.machineCreateOrUpdate(map[string]any{
		"name": "Triage", "phases": toolPhases(), "attach_to_agents": []any{"Wren"},
	}, false); err != nil {
		t.Fatalf("create: %v", err)
	}

	out, err := turn.machineDelete(map[string]any{"name": "Triage"})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !strings.Contains(out, "Detached from Wren") {
		t.Errorf("delete should report the detach: %s", out)
	}
	if got, _ := loadAgent(turn.udb, target.ID); got.Machine != "" {
		t.Errorf("the agent should no longer point at a deleted machine, got %q", got.Machine)
	}
}

// --- the phase pill ---------------------------------------------------

func TestSessionStatus_ReportsThePhaseOnlyForAMachineSession(t *testing.T) {
	app, req, udb := authedApp(t)

	// A plain session reports nothing, which is every session today.
	sess, _ := saveChatSession(udb, ChatSession{ID: "s1", AgentID: "a1"})
	w := httptest.NewRecorder()
	routed(app)(w, req(http.MethodGet, "/api/session-status?agent=a1&session=s1", nil))
	if body := strings.TrimSpace(w.Body.String()); body != "{}" {
		t.Errorf("a session with no machine should report nothing, got %s", body)
	}

	def := SaveMachineDef(udb, MachineDef{
		Name: "Triage", Owner: "alice", Start: "answer",
		Phases: []MachinePhase{{Name: "answer", Desc: "Reply directly.", Resident: true, Prompt: "x"}},
	})
	sess.MachineID = def.ID
	sess.Phase = "answer"
	sess.MachineState = MachineState{"decompose": {Text: "earlier"}}
	_, _ = saveChatSession(udb, sess)

	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodGet, "/api/session-status?agent=a1&session=s1", nil))
	body := w.Body.String()
	if !strings.Contains(body, `"label":"answer"`) {
		t.Errorf("expected the phase as the pill label, got %s", body)
	}
	if !strings.Contains(body, "Reply directly.") || !strings.Contains(body, "pinned") {
		t.Errorf("the hover text should explain the phase and its state, got %s", body)
	}

	// Machine deleted under a live session: say so rather than showing a
	// phase from a workflow that no longer exists.
	DeleteMachineDef(udb, def.ID)
	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodGet, "/api/session-status?agent=a1&session=s1", nil))
	if !strings.Contains(w.Body.String(), "machine gone") {
		t.Errorf("expected the pill to flag the deleted machine, got %s", w.Body.String())
	}
}

// --- the agent-editor picker ------------------------------------------

func TestAgentSave_PickerCanClearTheMachine(t *testing.T) {
	// The other half of the preservation rule: a body that OMITS the
	// field keeps it (covered in machines_http_test.go), and a body that
	// SENDS an empty one clears it. Without the key probe those two are
	// indistinguishable and "None" silently does nothing.
	app, req, udb := authedApp(t)

	w := httptest.NewRecorder()
	routed(app)(w, req(http.MethodPost, "/api/agents", map[string]any{
		"name": "Wren", "orchestrator_prompt": "hi", "machine": "m-123",
	}))
	if w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var agent AgentRecord
	if err := json.Unmarshal(w.Body.Bytes(), &agent); err != nil {
		t.Fatal(err)
	}
	if got, _ := loadAgent(udb, agent.ID); got.Machine != "m-123" {
		t.Fatalf("create should take the posted machine, got %q", got.Machine)
	}

	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodPost, "/api/agents", map[string]any{
		"id": agent.ID, "name": "Wren", "orchestrator_prompt": "hi", "machine": "",
	}))
	if w.Code != http.StatusOK {
		t.Fatalf("clear: %d %s", w.Code, w.Body.String())
	}
	if got, _ := loadAgent(udb, agent.ID); got.Machine != "" {
		t.Errorf("picking None must actually detach, got %q", got.Machine)
	}
}

// --- the Machines modal wiring ----------------------------------------

func TestMachinesList_ReportsWhoUsesEach(t *testing.T) {
	app, req, udb := authedApp(t)
	def := SaveMachineDef(udb, MachineDef{
		Name: "Triage", Owner: "alice", Start: "answer",
		Phases: []MachinePhase{{Name: "answer", Resident: true, Prompt: "x"}},
	})

	w := httptest.NewRecorder()
	routed(app)(w, req(http.MethodGet, "/api/machines", nil))
	if strings.Contains(w.Body.String(), `"used_by"`) {
		t.Error("nothing points at it yet, so used_by should be absent")
	}

	ag, err := saveAgent(udb, AgentRecord{Name: "Wren", Owner: "alice", OrchestratorPrompt: "hi", Machine: def.ID})
	if err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodGet, "/api/machines", nil))
	body := w.Body.String()
	if !strings.Contains(body, `"used_by":["Wren"]`) {
		t.Errorf("the list should name who runs it: %s", body)
	}
	if !strings.Contains(body, `"phase_names":["answer"]`) {
		t.Errorf("the list should carry the phase names the modal renders: %s", body)
	}

	// Deleting through HTTP detaches, exactly like the tool's delete.
	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodDelete, "/api/machines/"+def.ID, nil))
	if !strings.Contains(w.Body.String(), "Wren") {
		t.Errorf("delete should report what it detached: %s", w.Body.String())
	}
	if got, _ := loadAgent(udb, ag.ID); got.Machine != "" {
		t.Errorf("an agent must never be left pointing at a deleted machine, got %q", got.Machine)
	}
}

func TestMachineGraphEndpoint_StructureAndOverlay(t *testing.T) {
	app, req, udb := authedApp(t)
	def := SaveMachineDef(udb, MachineDef{
		Name: "Triage", Owner: "alice", Start: "decompose",
		Phases: []MachinePhase{
			{Name: "decompose", Desc: "Split it up.", Prompt: "x", Next: "answer",
				Output: []PipelineField{{Name: "parts", Type: FieldList}}},
			{Name: "answer", Desc: "Reply.", Resident: true, Prompt: "y",
				Guard: "moved on", GuardTo: "decompose"},
		},
	})

	w := httptest.NewRecorder()
	routed(app)(w, req(http.MethodGet, "/api/machines/"+def.ID+"/graph", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("graph: %d %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/svg+xml") {
		t.Errorf("expected svg, got %q", ct)
	}
	plain := w.Body.String()
	if !strings.Contains(plain, "decompose") || !strings.Contains(plain, "answer") {
		t.Error("both phases should be drawn")
	}

	// With a live session it carries the overlay.
	sess, _ := saveChatSession(udb, ChatSession{
		ID: "s1", AgentID: "a1", MachineID: def.ID, Phase: "answer",
		MachineLog: []PhaseHop{{From: "decompose", To: "answer"}},
	})
	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodGet,
		"/api/machines/"+def.ID+"/graph?agent=a1&session="+sess.ID, nil))
	live := w.Body.String()
	if live == plain {
		t.Error("a session's graph should be marked with where it has been")
	}
	if !strings.Contains(live, "wf-arrow-hot") {
		t.Error("the edge this conversation took should be highlighted")
	}

	// A session pointing at a DIFFERENT machine must not overlay this
	// one — the ids have to match, not just exist.
	other, _ := saveChatSession(udb, ChatSession{ID: "s2", AgentID: "a1", MachineID: "someone-else", Phase: "answer"})
	w = httptest.NewRecorder()
	routed(app)(w, req(http.MethodGet,
		"/api/machines/"+def.ID+"/graph?agent=a1&session="+other.ID, nil))
	if w.Body.String() != plain {
		t.Error("a session running another machine must not mark this graph")
	}
}

// Every field the tool documents has to survive the trip through it.
// Two did not: "choices" was new, and "agent" had never been decoded at
// all — so a machine authored here could not delegate a step, and an
// existing one lost its delegate the next time the tool updated it.
func TestMachineTool_RoundTripsChoicesAndDelegation(t *testing.T) {
	turn := machineToolFixture(t)
	if _, err := saveAgent(turn.udb, AgentRecord{Name: "Wren", Owner: "u", OrchestratorPrompt: "hi"}); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	if _, err := turn.machineCreateOrUpdate(map[string]any{
		"name": "Deciding",
		"phases": []any{
			map[string]any{"name": "route", "desc": "pick", "prompt": "decide",
				"choices": []any{"answer", "deep"}, "next": "answer", "agent": "Wren"},
			map[string]any{"name": "answer", "desc": "reply", "prompt": "answer", "resident": true},
			map[string]any{"name": "deep", "desc": "dig", "prompt": "dig", "resident": true},
		},
	}, false); err != nil {
		t.Fatalf("create: %v", err)
	}

	var def MachineDef
	for _, m := range ListMachineDefs(turn.udb, "u") {
		if m.Name == "Deciding" {
			def = m
		}
	}
	route, ok := def.Phase("route")
	if !ok {
		t.Fatal("no route phase stored")
	}
	if strings.Join(route.Choices, ",") != "answer,deep" {
		t.Errorf("choices did not survive: %v", route.Choices)
	}
	if route.Agent == "" {
		t.Errorf("the delegate did not survive: %+v", route)
	}
	if route.RoutesBy() != BuiltinNextStep {
		t.Errorf("a phase with choices should route on %s, got %q", BuiltinNextStep, route.RoutesBy())
	}
}

// The tool is the other authoring door, and a field it silently drops
// is a machine the model cannot write — which happened once already
// ("agent" was documented and never decoded, so a machine authored here
// could not delegate). This makes that class impossible: every field of
// a phase must round-trip through the decoder, and be mentioned in the
// spec the model reads.
func TestTheToolDecodesAndDocumentsEveryPhaseField(t *testing.T) {
	// Every field set to something non-zero, so a dropped one shows up
	// as a zero value rather than as a guess about which mattered.
	one := map[string]any{
		"name": "step_one", "desc": "what it does", "prompt": "do it",
		"reach": "read", "tools": []any{"read_file"}, "deny": []any{"web_search"},
		"model": "lead", "think": "on",
		"output": []any{map[string]any{
			"name": "found", "type": "string", "desc": "what turned up",
			"required": true, "from": "{now}", "enum": []any{"answer"},
		}},
		"resident": true, "required": true, "reply_with": "{state:answer}", "next": "answer", "next_from": "found",
		"choices": []any{"answer"}, "guard": "they moved on", "guard_to": "answer",
		"keep": []any{"answer"}, "agent": "Log analyst", "exits_to": []any{"answer"},
		"pipeline": "Fact check", "machine": "Gap filler",
		"tool": "http_get", "args": map[string]any{"url": "{state:plan.url}"},
		"accumulates": []any{map[string]any{"name": "answers", "from": "parts", "mode": "append"}},
	}
	phases, err := parseMachinePhases([]any{one})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(phases) != 1 {
		t.Fatalf("expected one phase, got %d", len(phases))
	}

	v := reflect.ValueOf(phases[0])
	typ := v.Type()
	for i := 0; i < typ.NumField(); i++ {
		tag := strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		if v.Field(i).IsZero() {
			t.Errorf("phase field %q was documented and set, but the decoder dropped it", tag)
		}
		// And the model has to be told it exists, or it can never write
		// one: a field the spec omits is a field nothing will use.
		if !strings.Contains(machineHelpText, tag) {
			t.Errorf("phase field %q is decoded but the spec never mentions it", tag)
		}
	}

	// The nested field shape too — a declared output is the one place a
	// phase carries a sub-record.
	f := phases[0].Output[0]
	if f.Name == "" || f.Type == "" || f.Desc == "" || !f.Required || f.From == "" || len(f.Enum) == 0 {
		t.Errorf("a declared field lost part of itself in the decoder: %+v", f)
	}
}

// The tool reports what the editor's "worth a look" panel reports.
//
// The author on this path is a MODEL, and the most common finding —
// hand-rolling the JSON the declared fields already produce — is a
// mistake only a model makes. The help text warns about it at the top
// of a long spec and nothing checked afterwards, so the one surface
// that could catch it as it happened said nothing.
func TestTheMachineToolReportsItsOwnAdvice(t *testing.T) {
	turn := machineToolFixture(t)
	tool := turn.machineGroupedToolDef()

	out, err := tool.Handler(context.Background(), map[string]any{
		"action": "create",
		"name":   "Triage",
		"phases": []any{
			map[string]any{"name": "decompose", "prompt": "Break it down. Respond only with valid JSON.",
				"next":   "answer",
				"output": []any{map[string]any{"name": "parts", "type": "string", "desc": "the pieces"}}},
			map[string]any{"name": "answer", "prompt": "reply", "resident": true},
		},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !strings.Contains(out, "Worth a look") {
		t.Errorf("the tool said nothing about a finding the page would show:\n%s", out)
	}
	if !strings.Contains(out, "asks for JSON") {
		t.Errorf("the finding itself should travel:\n%s", out)
	}
	// It is advice, not a refusal — the machine is stored.
	if !strings.Contains(out, "Created machine") {
		t.Errorf("advice must not read as a failure:\n%s", out)
	}
	if len(ListMachineDefs(turn.udb, turn.user)) != 1 {
		t.Error("the machine should have been saved")
	}

	// A clean machine gets no note — a tool that appends an empty
	// section every time teaches the reader to skip the section.
	clean, err := tool.Handler(context.Background(), map[string]any{
		"action": "create", "name": "Simple",
		"phases": []any{map[string]any{"name": "answer", "prompt": "reply plainly", "resident": true}},
	})
	if err != nil {
		t.Fatalf("create clean: %v", err)
	}
	if strings.Contains(clean, "Worth a look") {
		t.Errorf("nothing to say, so say nothing:\n%s", clean)
	}
}

// The tool could not settle a dangling reference at all. The page has
// had the button since v0.6.203; through the tool the only way to clear
// a reference to a step that is gone was rewriting the whole machine
// with update — a large edit to fix something nobody chose.
func TestTheMachineToolCanRepairWhatItCanRepair(t *testing.T) {
	turn := machineToolFixture(t)
	tool := turn.machineGroupedToolDef()

	// Stored directly: create would refuse this, which is the point —
	// a machine gets into this state by import, an older save, or a
	// partial edit, never by a tool call.
	broken := SaveMachineDef(turn.udb, MachineDef{Owner: "u", Name: "Broken", Start: "triage",
		Phases: []MachinePhase{
			{Name: "triage", Prompt: "decide", Next: "testing"},
			// A judgement call, which must survive the repair.
			{Name: "answer", Prompt: "reply", Resident: true, Tools: []string{"read_file"}, Agent: "someone"},
		}})

	// get names the problem AND says what can be done about it.
	got, err := tool.Handler(context.Background(), map[string]any{"action": "get", "name": "Broken"})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !strings.Contains(got, "Still missing") || !strings.Contains(got, "testing") {
		t.Errorf("get should report what is outstanding:\n%s", got)
	}
	if !strings.Contains(got, `action="repair"`) {
		t.Errorf("and should say the mechanical half can be settled:\n%s", got)
	}

	out, err := tool.Handler(context.Background(), map[string]any{"action": "repair", "name": "Broken"})
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	if !strings.Contains(out, "testing") {
		t.Errorf("the repair should name what it changed:\n%s", out)
	}
	stored, ok := LoadMachineDef(turn.udb, "u", broken.ID)
	if !ok {
		t.Fatal("the repaired machine is gone")
	}
	if strings.TrimSpace(stored.Phases[0].Next) != "" {
		t.Errorf("the reference survived: %q", stored.Phases[0].Next)
	}
	// The judgement call is untouched and still reported — a repair that
	// quietly resolved it would be picking for the author.
	if len(stored.Phases[1].Tools) == 0 || stored.Phases[1].Agent == "" {
		t.Error("repair deleted work that needed a decision")
	}
	if !strings.Contains(out, "Worth a look") && !strings.Contains(out, "Still outstanding") {
		t.Errorf("what it left alone should still be visible:\n%s", out)
	}

	// Nothing mechanical to do says so rather than reporting success.
	SaveMachineDef(turn.udb, MachineDef{Owner: "u", Name: "Fine", Start: "s",
		Phases: []MachinePhase{{Name: "s", Prompt: "reply", Resident: true}}})
	quiet, err := tool.Handler(context.Background(), map[string]any{"action": "repair", "name": "Fine"})
	if err != nil {
		t.Fatalf("repair clean: %v", err)
	}
	if !strings.Contains(quiet, "Nothing to repair") {
		t.Errorf("a no-op should say it did nothing:\n%s", quiet)
	}

	// And list counts outstanding work, so "fix my machine" has a
	// starting point.
	lst, err := tool.Handler(context.Background(), map[string]any{"action": "list"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(lst, "to fix") {
		t.Errorf("list should say which machines have work left:\n%s", lst)
	}
}

// The strict key list is MachinePhase's own JSON names, exactly: a field added
// to the struct and missed here would be refused as unknown.
func TestPhaseKeysMatchThePhaseStruct(t *testing.T) {
	typ := reflect.TypeOf(MachinePhase{})
	tags := map[string]bool{}
	for i := 0; i < typ.NumField(); i++ {
		tag := strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]
		if tag != "" && tag != "-" {
			tags[tag] = true
		}
	}
	for k := range tags {
		if !machinePhaseKeys[k] {
			t.Errorf("phase field %q would be refused as unknown", k)
		}
	}
	for k := range machinePhaseKeys {
		if !tags[k] {
			t.Errorf("%q is accepted but no phase field carries it", k)
		}
	}
}

// A field no step reads used to vanish on save. A branch condition in
// particular: the step saved without it and nothing said so.
func TestAnUnknownPhaseFieldIsRefused(t *testing.T) {
	_, err := parseMachinePhases([]any{map[string]any{"name": "decide", "prompt": "p", "when": "state:router.is_humor", "else_next": "direct"}})
	if err == nil || !strings.Contains(err.Error(), "choices") || !strings.Contains(err.Error(), "decide") {
		t.Fatalf("a condition field should be refused, pointing at choices: %v", err)
	}
	_, err = parseMachinePhases([]any{map[string]any{"name": "s", "prompt": "p", "resident": true, "colour": "blue"}})
	if err == nil || !strings.Contains(err.Error(), "colour") || !strings.Contains(err.Error(), "guard_to") {
		t.Fatalf("an unknown field should be refused with the real field list: %v", err)
	}
}

func TestUpdatePhaseRefusesWhatItDoesNotWrite(t *testing.T) {
	turn := machineToolFixture(t)
	if _, err := turn.machineCreateOrUpdate(map[string]any{"name": "Triage", "phases": toolPhases()}, false); err != nil {
		t.Fatal(err)
	}
	_, err := turn.machineUpdatePhase(map[string]any{"name": "Triage", "phase": "decompose", "prompt": "new", "when": "x", "output": nil})
	if err == nil || !strings.Contains(err.Error(), "output, when") || !strings.Contains(err.Error(), "nothing was saved") {
		t.Fatalf("unhandled fields should refuse the call by name: %v", err)
	}
	def, _ := turn.findMachine(map[string]any{"name": "Triage"})
	if ph, _ := def.Phase("decompose"); ph.Prompt == "new" {
		t.Error("a refused call must not have written the fields it did handle")
	}
}

func TestUpdatePhaseSetsChoicesAndResidentAndNullClears(t *testing.T) {
	turn := machineToolFixture(t)
	phases := []any{
		map[string]any{"name": "route", "prompt": "Route {input}", "next": "a"},
		map[string]any{"name": "a", "prompt": "A", "resident": true},
		map[string]any{"name": "b", "prompt": "B", "next": "a"},
	}
	if _, err := turn.machineCreateOrUpdate(map[string]any{"name": "Fork", "phases": phases}, false); err != nil {
		t.Fatal(err)
	}
	// Branch: choices replace the fixed next, which null clears.
	if _, err := turn.machineUpdatePhase(map[string]any{"name": "Fork", "phase": "route", "choices": []any{"a", "b"}, "next": nil}); err != nil {
		t.Fatalf("setting choices and clearing next: %v", err)
	}
	def, _ := turn.findMachine(map[string]any{"name": "Fork"})
	route, _ := def.Phase("route")
	if route.Next != "" || len(route.Choices) != 2 {
		t.Errorf("route should branch with no fixed next, got next=%q choices=%v", route.Next, route.Choices)
	}
	// A step becomes one the conversation waits in.
	if _, err := turn.machineUpdatePhase(map[string]any{"name": "Fork", "phase": "b", "resident": true, "next": nil}); err != nil {
		t.Fatalf("making b resident: %v", err)
	}
	def, _ = turn.findMachine(map[string]any{"name": "Fork"})
	if b, _ := def.Phase("b"); !b.Resident || b.Next != "" {
		t.Errorf("b should wait with no next, got %+v", b)
	}
}

// validate {phases} with no machine named checks the list itself, as the help
// promises; it used to report that the call carried no phases.
func TestValidateChecksABarePhaseList(t *testing.T) {
	turn := machineToolFixture(t)
	out, err := turn.machineValidate(map[string]any{"phases": toolPhases()})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "carries no phases") || !strings.Contains(out, "WOULD SAVE") || !strings.Contains(out, "decompose, answer") {
		t.Errorf("a bare phase list should be checked on its own:\n%s", out)
	}
	if _, found := turn.findMachine(map[string]any{"name": "(this phase list)"}); found {
		t.Error("validate must write nothing")
	}
	// An update naming nothing says so, rather than blaming the phases.
	if _, err := turn.machineCreateOrUpdate(map[string]any{"phases": toolPhases()}, true); err == nil || strings.Contains(err.Error(), "carries no phases") {
		t.Errorf("a nameless update should ask for the name: %v", err)
	}
}

// Route every message is a machine-level switch the tool sets and an update
// that does not mention it leaves alone.
func TestTheToolSetsRouteEachMessage(t *testing.T) {
	turn := machineToolFixture(t)
	if _, err := turn.machineCreateOrUpdate(map[string]any{"name": "Router", "phases": toolPhases(), "route_each_message": true}, false); err != nil {
		t.Fatal(err)
	}
	def, _ := turn.findMachine(map[string]any{"name": "Router"})
	if !def.RouteEachMessage {
		t.Fatal("create should set route_each_message")
	}
	if _, err := turn.machineCreateOrUpdate(map[string]any{"name": "Router", "description": "routes"}, true); err != nil {
		t.Fatal(err)
	}
	if def, _ = turn.findMachine(map[string]any{"name": "Router"}); !def.RouteEachMessage {
		t.Error("an update that does not mention it must leave it on")
	}
	if _, err := turn.machineCreateOrUpdate(map[string]any{"name": "Router", "route_each_message": false}, true); err != nil {
		t.Fatal(err)
	}
	if def, _ = turn.findMachine(map[string]any{"name": "Router"}); def.RouteEachMessage {
		t.Error("an update can turn it off")
	}
}

// Editing a machine an agent already runs says who runs it, not that nothing
// does: an author read "NOT attached" after every edit and told the owner to
// attach a machine their agent was already running.
func TestMachineTool_AnEditNamesTheAgentsAlreadyRunningIt(t *testing.T) {
	turn := machineToolFixture(t)
	if _, err := saveAgent(turn.udb, AgentRecord{Name: "Wren", Owner: "u", OrchestratorPrompt: "hi"}); err != nil {
		t.Fatal(err)
	}
	if _, err := turn.machineCreateOrUpdate(map[string]any{"name": "Triage", "phases": toolPhases(), "attach_to_agents": []any{"Wren"}}, false); err != nil {
		t.Fatal(err)
	}
	out, err := turn.machineCreateOrUpdate(map[string]any{"name": "Triage", "phases": toolPhases()}, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "NOT attached") || !strings.Contains(out, "Already run by Wren") {
		t.Errorf("an edit to a machine in use should name who runs it: %s", out)
	}
}

// A rename that puts the old name in id and the new one in name renames the
// machine, instead of reporting that nothing is stored under either.
func TestMachineTool_AnIDThatIsANameStillFindsTheMachine(t *testing.T) {
	turn := machineToolFixture(t)
	if _, err := turn.machineCreateOrUpdate(map[string]any{"name": "HumorRouter", "phases": toolPhases()}, false); err != nil {
		t.Fatal(err)
	}
	out, err := turn.machineCreateOrUpdate(map[string]any{"id": "HumorRouter", "name": "PebbleRouter"}, true)
	if err != nil || !strings.Contains(out, `Updated machine "PebbleRouter"`) {
		t.Fatalf("the rename should find the machine by its name: %v %s", err, out)
	}
	if n := len(ListMachineDefs(turn.udb, "u")); n != 1 {
		t.Errorf("a rename keeps one machine, got %d", n)
	}
}

// Creating a machine under a name already in use is refused, naming the one
// that exists: a twin left the agent on the old machine while the author
// believed it had replaced it.
func TestMachineTool_CreateRefusesATakenName(t *testing.T) {
	turn := machineToolFixture(t)
	if _, err := turn.machineCreateOrUpdate(map[string]any{"name": "Triage", "phases": toolPhases()}, false); err != nil {
		t.Fatal(err)
	}
	_, err := turn.machineCreateOrUpdate(map[string]any{"name": "triage", "phases": toolPhases()}, false)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a second machine under the same name should be refused: %v", err)
	}
	if n := len(ListMachineDefs(turn.udb, "u")); n != 1 {
		t.Errorf("still one machine, got %d", n)
	}
}

// Unattended is a machine-level switch the tool sets, so a machine Builder
// authors can run on its own: the editor page had the only switch, and asked
// for an unattended machine Builder built a pipeline or an agent instead.
// A resident step in one is refused, with the reason.
func TestTheToolSetsUnattended(t *testing.T) {
	turn := machineToolFixture(t)
	steps := []any{
		map[string]any{"name": "locate", "desc": "Look the place up", "prompt": "Find {input}", "next": "report",
			"output": []any{map[string]any{"name": "lat", "type": "number"}}},
		map[string]any{"name": "report", "desc": "Say what was found", "prompt": "Report {state:locate.lat}."},
	}
	if _, err := turn.machineCreateOrUpdate(map[string]any{"name": "Runner", "phases": steps, "unattended": true}, false); err != nil {
		t.Fatal(err)
	}
	if def, _ := turn.findMachine(map[string]any{"name": "Runner"}); !def.Unattended {
		t.Fatal("create should set unattended")
	}
	if _, err := turn.machineCreateOrUpdate(map[string]any{"name": "Runner", "description": "runs"}, true); err != nil {
		t.Fatal(err)
	}
	if def, _ := turn.findMachine(map[string]any{"name": "Runner"}); !def.Unattended {
		t.Error("an update that does not mention it must leave it on")
	}
	_, err := turn.machineCreateOrUpdate(map[string]any{"name": "Talker", "phases": toolPhases(), "unattended": true}, false)
	if err == nil || !strings.Contains(err.Error(), "unattended") {
		t.Fatalf("a resident step in an unattended machine should be refused with the reason: %v", err)
	}
}

// Phases sent as a JSON string are still the phases. A deferred machine tool
// called directly reaches the parser without the agent loop's decode, and
// refusing the string there cost one build fourteen identical failures.
func TestMachinePhasesAcceptAJSONString(t *testing.T) {
	phases, err := parseMachinePhases(`[{"name": "probe", "desc": "test", "prompt": "Reply briefly.", "resident": true}]`)
	if err != nil || len(phases) != 1 || phases[0].Name != "probe" || !phases[0].Resident {
		t.Fatalf("phases from a JSON string: %+v, %v", phases, err)
	}
	if _, err := parseMachinePhases(`[{"name": "probe"`); err == nil || !strings.Contains(err.Error(), "not a JSON array") {
		t.Errorf("a broken string should say what was wrong with it: %v", err)
	}
	if _, err := parseMachinePhases(42); err == nil || !strings.Contains(err.Error(), "float64") && !strings.Contains(err.Error(), "int") {
		t.Errorf("a wrong type should say what arrived: %v", err)
	}
}

// machine(action="run"): the way Builder tries an unattended machine it has
// just built. Before it existed every route it reached for failed: an unknown
// action, a one-off schedule whose result never came back, a dispatch list
// fixed at the start of the turn, and a wrapping pipeline with no machine
// runner.

// machineRunTurn is a turn whose owner can actually run a machine: a catalog
// to resolve (machineCatalogWorld) and a scripted model behind the steps.
func machineRunTurn(t *testing.T, llm *FakeLLM) *chatTurn {
	t.Helper()
	app, udb := machineCatalogWorld(t)
	app.LLM = llm
	return &chatTurn{app: app, user: "owner", udb: udb, ctx: context.Background(),
		agent: AgentRecord{ID: "builder", Name: "Builder", Owner: "owner"}}
}

// oneStepRun is the smallest unattended machine: one model step that reaches
// nothing and hands off nowhere, so its reply is the run's result.
func oneStepRun(name string) MachineDef {
	return MachineDef{Owner: "owner", Name: name, Start: "answer", Unattended: true, Phases: []MachinePhase{
		{Name: "answer", Prompt: "Summarise {input}.", Reach: ReachNone},
	}}
}

func TestTheMachineToolRunsAnUnattendedMachine(t *testing.T) {
	llm := &FakeLLM{Turns: []FakeTurn{{Content: "a summary of the example", Repeat: true}}}
	turn := machineRunTurn(t, llm)
	SaveMachineDef(turn.udb, oneStepRun("Summary"))
	tool := turn.machineGroupedToolDef()

	for _, action := range []string{"run", "try"} {
		out, err := tool.Handler(context.Background(), map[string]any{"action": action, "name": "Summary", "input": "the example"})
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		if !strings.Contains(out, "a summary of the example") {
			t.Fatalf("%s returned %q; the run's result is the finishing step's reply", action, out)
		}
	}
	// The input reached the step: a try on something other than the
	// person's example proves nothing about their example.
	var sent strings.Builder
	for _, m := range llm.LastSent() {
		sent.WriteString(m.Content)
	}
	if !strings.Contains(sent.String(), "the example") {
		t.Errorf("the input never reached the step:\n%s", sent.String())
	}
	// It is a live run while it goes, so the Monitor can Stop it, and it is
	// recorded as finished once it has.
	runs := turn.app.runsRegistry().Activity("owner")
	if len(runs) != 2 || runs[0].Kind != "machine" || runs[0].Status != RunStatusCompleted {
		t.Fatalf("each try should be a live machine run, recorded as completed: %+v", runs)
	}

	// And the tool says it can: a model learns an action from the spec.
	if !strings.Contains(machineHelpText, `machine(action="run", name, input)`) {
		t.Error("the help never tells Builder to try what it built")
	}
	if !hasCap(tool.Tool.Caps, CapNetwork) {
		t.Error("run reaches whatever the steps reach; the tool must carry CapNetwork for private mode")
	}
}

func TestRunningAConversationalMachineSaysHowToMakeItRun(t *testing.T) {
	turn := machineRunTurn(t, &FakeLLM{})
	SaveMachineDef(turn.udb, MachineDef{Owner: "owner", Name: "Chat", Start: "answer", Phases: []MachinePhase{
		{Name: "answer", Prompt: "reply", Resident: true},
	}})
	_, err := turn.machineGroupedToolDef().Handler(context.Background(), map[string]any{"action": "run", "name": "Chat", "input": "hi"})
	if err == nil {
		t.Fatal("a machine that converses was run")
	}
	for _, want := range []string{`"answer"`, "unattended: true", "attach_to_agents"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal is missing %q:\n%v", want, err)
		}
	}
}

func TestRunningAHalfBuiltMachineListsEverythingOutstanding(t *testing.T) {
	llm := &FakeLLM{}
	turn := machineRunTurn(t, llm)
	def := oneStepRun("Broken")
	def.Phases[0].Next = "ghost"
	def.Start = "nowhere"
	SaveMachineDef(turn.udb, def)
	_, err := turn.machineGroupedToolDef().Handler(context.Background(), map[string]any{"action": "run", "name": "Broken", "input": "x"})
	if err == nil || !strings.Contains(err.Error(), "ghost") || !strings.Contains(err.Error(), "nowhere") {
		t.Fatalf("every finding should be named, not just the first: %v", err)
	}
	if llm.Calls() != 0 {
		t.Error("a machine that cannot run spent a model call")
	}
}

// A run that stops reports where, and keeps what it had produced: the
// finishing step skipping is the live case (a lookup's raw result came back
// as a finished run's answer).
func TestARunEndingOnASkippedStepIsAFailureWithItsPartial(t *testing.T) {
	llm := &FakeLLM{Turns: []FakeTurn{{Content: `{"isbn": ""}`, Repeat: true}}}
	turn := machineRunTurn(t, llm)
	SaveMachineDef(turn.udb, MachineDef{Owner: "owner", Name: "Two", Start: "find", Unattended: true, Phases: []MachinePhase{
		{Name: "find", Prompt: "Find the ISBN in {input}.", Reach: ReachNone, Next: "send",
			Output: []PipelineField{{Name: "isbn", Type: FieldString}}},
		// A tool step whose argument comes out empty skips.
		{Name: "send", Tool: "geo", Args: map[string]string{"q": "{state:find.isbn}"}},
	}})
	_, err := turn.machineGroupedToolDef().Handler(context.Background(), map[string]any{"action": "run", "name": "Two", "input": "x"})
	if err == nil {
		t.Fatal("a run whose last step did not apply reported success")
	}
	if !strings.Contains(err.Error(), "the last step, send, did not apply") || !strings.Contains(err.Error(), "isbn") {
		t.Fatalf("the failure should name the step and carry the partial:\n%v", err)
	}
}

// A pipeline run from the pipeline tool reaches its machine stages. It had no
// runner, so the stage failed "started without a machine runner" while the
// same pipeline ran from its own page.
func TestThePipelineToolRunsAMachineStage(t *testing.T) {
	llm := &FakeLLM{Turns: []FakeTurn{{Content: "machine result", Repeat: true}}}
	turn := machineRunTurn(t, llm)
	SaveMachineDef(turn.udb, oneStepRun("Inner"))
	SavePipelineDef(turn.udb, PipelineDef{Owner: "owner", Name: "Outer", Stages: []PipelineStage{
		{Name: "run_it", Kind: StageMachine, Machine: "Inner", Prompt: "{input}"},
	}})
	out, err := turn.pipelineGroupedToolDef().Handler(context.Background(), map[string]any{"action": "run", "name": "Outer", "input": "go"})
	if err != nil {
		t.Fatalf("pipeline run: %v", err)
	}
	if !strings.Contains(out, "machine result") {
		t.Fatalf("result %q; the machine stage should have run", out)
	}
}

func TestOutputTypeSynonymsAreTheTypesTheyMean(t *testing.T) {
	fields, err := parsePipelineFields(1, []any{
		map[string]any{"name": "items", "type": "array"},
		map[string]any{"name": "n", "type": "Integer"},
		map[string]any{"name": "x", "type": "float"},
		map[string]any{"name": "ok", "type": "boolean"},
		map[string]any{"name": "m", "type": "dict"},
		map[string]any{"name": "o", "type": "map"},
		map[string]any{"name": "s", "type": "string"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []PipelineFieldType{FieldList, FieldNumber, FieldNumber, FieldBool, FieldObject, FieldObject, FieldString}
	for i, f := range fields {
		if f.Type != want[i] {
			t.Errorf("%s: type %q, want %q", f.Name, f.Type, want[i])
		}
	}
	// Machine steps declare output through the same decoder.
	phases, err := parseMachinePhases([]any{map[string]any{"name": "a", "prompt": "p",
		"output": []any{map[string]any{"name": "parts", "type": "array"}}}})
	if err != nil || phases[0].Output[0].Type != FieldList {
		t.Fatalf("a machine step's array did not become a list: %v %+v", err, phases)
	}
}

func TestAStepWithAKindIsToldWhatSetsOne(t *testing.T) {
	_, err := parseMachinePhases([]any{map[string]any{"name": "a", "kind": "tool", "prompt": "p"}})
	if err == nil || !strings.Contains(err.Error(), "A machine step has no kind") || !strings.Contains(err.Error(), "tool (with args)") {
		t.Fatalf("kind on a step: %v", err)
	}
}

// update_phase handed a machine-level field says where it goes, and saves
// nothing: a reply that said "Updated" about part of a call read as all of it.
func TestUpdatePhaseNamesMachineLevelFields(t *testing.T) {
	turn := machineToolFixture(t)
	tool := turn.machineGroupedToolDef()
	if _, err := tool.Handler(context.Background(), map[string]any{"action": "create", "name": "M", "phases": toolPhases()}); err != nil {
		t.Fatal(err)
	}
	_, err := tool.Handler(context.Background(), map[string]any{"action": "update_phase", "name": "M", "phase": "answer",
		"prompt": "new prompt", "unattended": true, "machine_deny": []any{"x"}})
	if err == nil {
		t.Fatal("machine-level fields were accepted by update_phase")
	}
	for _, want := range []string{"machine_deny, unattended", "whole machine", `action="update"`, "Drop machine_deny, unattended"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message is missing %q:\n%v", want, err)
		}
	}
	def, _ := turn.findMachine(map[string]any{"name": "M"})
	if def.Phases[1].Prompt == "new prompt" {
		t.Error("the step's prompt was written by a refused call")
	}
}
