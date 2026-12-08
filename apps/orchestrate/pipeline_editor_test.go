package orchestrate

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// The per-stage form's endpoint. What matters: a save MERGES, a rename
// rewrites the references that would otherwise refuse the save, and a
// control that is hidden is not holding a value.

func stageEditFixture(t *testing.T) (*OrchestrateApp, Database, string, PipelineDef) {
	t.Helper()
	app, udb, user := newTestOrchestrate(t)
	def := SavePipelineDef(udb, PipelineDef{Owner: user, Name: "Research",
		Stages: []PipelineStage{
			{Name: "plan", Kind: StageWorker, Prompt: "break it up", Model: "lead",
				Output: []PipelineField{{Name: "queries", Type: FieldList, Desc: "q"}}},
			{Name: "dig", Kind: StageFanout, FanOver: "plan.queries", Prompt: "research {item}",
				Tools: []string{"web_search"}},
			{Name: "answer", Kind: StageWorker, Prompt: "from {stage:dig}"},
		}})
	return app, udb, user, def
}

func postStage(t *testing.T, app *OrchestrateApp, user, id, name, body string) *httptest.ResponseRecorder {
	t.Helper()
	url := "/api/pipelines/" + id + "/stages"
	if name != "" {
		url += "?name=" + name
	}
	r := httptest.NewRequest("POST", url, strings.NewReader(body))
	w := httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	return w
}

func TestAStageSaveMergesRatherThanReplaces(t *testing.T) {
	app, udb, user, def := stageEditFixture(t)

	// The panel sends one field. Everything else must survive.
	w := postStage(t, app, user, def.ID, "dig", `{"prompt":"research {item} thoroughly"}`)
	if w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	stored, _ := LoadPipelineDef(udb, user, def.ID)
	dig := stored.Stages[1]
	if dig.Prompt != "research {item} thoroughly" {
		t.Errorf("the edit did not land: %q", dig.Prompt)
	}
	if dig.FanOver != "plan.queries" || len(dig.Tools) != 1 || dig.Kind != StageFanout {
		t.Errorf("a partial save clobbered what it never showed: %+v", dig)
	}

	// GET returns the flat record the form binds to.
	r := httptest.NewRequest("GET", "/api/pipelines/"+def.ID+"/stages?name=plan", nil)
	rec := httptest.NewRecorder()
	routed(app)(rec, asUser(r, user))
	var got map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got["model"] != "lead" || got["kind"] != "worker" {
		t.Errorf("the record the form loads is wrong: %v", got)
	}

	// A form still addressing a stage that is gone must not resurrect it.
	w = postStage(t, app, user, def.ID, "vanished", `{"prompt":"x"}`)
	if w.Code != 404 {
		t.Errorf("a stale form should 404, got %d", w.Code)
	}
	if len(ListPipelineDefs(udb, user)) != 1 {
		t.Error("and must not create anything")
	}
}

// Renaming through the form has to rewrite the references, or the
// validator refuses the save for a reason the author did not cause —
// and the author cannot fix it, because the reference is in another
// stage's prompt.
func TestRenamingAStageThroughTheFormKeepsThePipelineRunnable(t *testing.T) {
	app, udb, user, def := stageEditFixture(t)

	w := postStage(t, app, user, def.ID, "plan", `{"name":"decompose"}`)
	if w.Code != 200 {
		t.Fatalf("a rename should succeed: %d %s", w.Code, w.Body.String())
	}
	stored, _ := LoadPipelineDef(udb, user, def.ID)
	if stored.Stages[0].Name != "decompose" {
		t.Fatalf("not renamed: %q", stored.Stages[0].Name)
	}
	if stored.Stages[1].FanOver != "decompose.queries" {
		t.Errorf("the reference was not rewritten: %q", stored.Stages[1].FanOver)
	}
	if err := stored.Validate(); err != nil {
		t.Fatalf("the saved pipeline does not run: %v", err)
	}

	// Renaming onto an existing name would point its references
	// somewhere else.
	w = postStage(t, app, user, def.ID, "dig", `{"name":"answer"}`)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "already exists") {
		t.Errorf("a colliding rename should refuse: %d %s", w.Code, w.Body.String())
	}
}

// Removal refuses while another stage reads it, and says which — the
// message is the fix, because a pipeline's references live in prose.
func TestRemovingAStageThroughTheFormSaysWhatIsInTheWay(t *testing.T) {
	app, udb, user, def := stageEditFixture(t)

	r := httptest.NewRequest("DELETE", "/api/pipelines/"+def.ID+"/stages?name=plan", nil)
	w := httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	if w.Code != 400 || !strings.Contains(w.Body.String(), "dig (fan_over)") {
		t.Errorf("should refuse and name the reader: %d %s", w.Code, w.Body.String())
	}

	r = httptest.NewRequest("DELETE", "/api/pipelines/"+def.ID+"/stages?name=answer", nil)
	w = httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	if w.Code != 200 {
		t.Fatalf("an unread stage should remove: %d %s", w.Code, w.Body.String())
	}
	stored, _ := LoadPipelineDef(udb, user, def.ID)
	if len(stored.Stages) != 2 {
		t.Errorf("it did not go: %d stages", len(stored.Stages))
	}
}

// The rule the machine editor learned three times: a control that is
// hidden must not be holding a value. Here it is worse than a stale
// display — a pipeline's validator REFUSES what it cannot resolve, so a
// hidden fan_over on a stage that is no longer a fanout is a save
// nobody can make succeed.
func TestAStageKeepsControlsForWhatItStillHolds(t *testing.T) {
	_, _, _, def := stageEditFixture(t)
	// A stage that is a worker but still carries a fanout's field.
	odd := PipelineStage{Name: "dig", Kind: StageWorker, FanOver: "plan.queries",
		Tools: []string{"web_search"}}
	shown := map[string]string{}
	for _, f := range stageFormFields(def, odd, editorCatalog{}) {
		if f.Field != "" {
			shown[f.Field] = f.ShowWhen
		}
	}
	if got, ok := shown["fan_over"]; !ok || got != "" {
		t.Errorf("fan_over holds a value and hides behind %q", got)
	}
	if got := shown["tools"]; got != "" {
		t.Errorf("tools holds a value and hides behind %q", got)
	}
	// An EMPTY one still gets out of the way, or every stage shows every
	// control and they all read as the same thing.
	plain := PipelineStage{Name: "x", Kind: StageWorker, Prompt: "p"}
	for _, f := range stageFormFields(def, plain, editorCatalog{}) {
		switch f.Field {
		case "fan_over":
			if f.ShowWhen != "kind:fanout" {
				t.Errorf("an empty fan_over should be gated, got %q", f.ShowWhen)
			}
		case "when", "skip_to":
			if !strings.Contains(f.ShowWhen, "branch") {
				t.Errorf("%s should be gated to a branch, got %q", f.Field, f.ShowWhen)
			}
		}
	}
}

// The validator's own sentence is the reply, because it says what is
// wrong far better than "bad request" and the form shows it inline.
func TestARefusedStageEditSaysWhy(t *testing.T) {
	app, _, user, def := stageEditFixture(t)
	w := postStage(t, app, user, def.ID, "dig", `{"fan_over":"nowhere.at_all"}`)
	if w.Code != 400 {
		t.Fatalf("expected a refusal, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "nowhere") {
		t.Errorf("the reason should name the reference: %s", w.Body.String())
	}
}

// Each control shows for the kinds the interpreter actually reads it on. A
// panel reads the prompt, the tier and the reasoning; a machine stage hands
// its prompt to the run as input; a synthesize body stage runs as a worker.
// A panel's voices get no stage tools (runStage resolves them only for
// worker, synthesize, tool and fanout), so reach stays off it.
func TestStageControlsShowForTheKindsThatReadThem(t *testing.T) {
	_, _, _, def := stageEditFixture(t)
	rules := map[string]string{}
	for _, f := range stageFormFields(def, PipelineStage{Name: "x", Kind: StageWorker}, editorCatalog{}) {
		if f.Field != "" && f.Type != "header" {
			rules[f.Field] = f.ShowWhen
		}
	}
	kinds := func(rule string) map[string]bool {
		out := map[string]bool{}
		clause := strings.Split(rule, ";")[0]
		for _, k := range strings.Split(strings.TrimPrefix(clause, "kind:"), "|") {
			out[k] = true
		}
		return out
	}
	for field, want := range map[string][]string{
		"prompt": {"worker", "synthesize", "agent", "fanout", "panel", "machine", "gather"},
		"model":  {"worker", "synthesize", "fanout", "panel"},
		"think":  {"worker", "synthesize", "fanout", "panel"},
		"reach":  {"worker", "synthesize", "fanout"},
		"tools":  {"worker", "synthesize", "fanout"},
		"args":   {"tool"},
	} {
		got := kinds(rules[field])
		for _, k := range want {
			if !got[k] {
				t.Errorf("%s is hidden on a %s stage, which reads it (rule %q)", field, k, rules[field])
			}
		}
		if len(got) != len(want) {
			t.Errorf("%s shows for kinds that never read it: %q", field, rules[field])
		}
	}
}

// A tool stage's arguments are edited on the form, and a save through the
// rows control lands in the stage's Args map the interpreter reads.
func TestAToolStagesArgumentsRoundTrip(t *testing.T) {
	app, udb, user, def := stageEditFixture(t)
	w := postStage(t, app, user, def.ID, "", `{"name":"fetch","kind":"tool","tool":"fetch_url",`+
		`"args":[{"name":"url","value":"{stage:answer}"},{"name":"","value":"stray"}]}`)
	if w.Code != 200 {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	stored, _ := LoadPipelineDef(udb, user, def.ID)
	got := stored.Stages[len(stored.Stages)-1]
	if len(got.Args) != 1 || got.Args["url"] != "{stage:answer}" {
		t.Fatalf("args did not land: %v", got.Args)
	}
	rec := stageRecord(got)
	rows, _ := rec["args"].([]map[string]any)
	if len(rows) != 1 || rows[0]["name"] != "url" {
		t.Errorf("the form does not load the args back: %v", rec["args"])
	}
	if rec["machine"] != "" {
		t.Errorf("the record should carry machine for the form to bind: %v", rec["machine"])
	}
}

// The add form hides the prompt for kinds that never read one but still
// posts it, so a tool stage typed as a worker first is not refused over a
// box its author can no longer see.
func TestAddingAToolStageDropsTheHiddenPrompt(t *testing.T) {
	app, udb, user, def := stageEditFixture(t)
	w := postStage(t, app, user, def.ID, "", `{"name":"calc","kind":"tool","tool":"calc","prompt":"left over"}`)
	if w.Code != 200 {
		t.Fatalf("add refused over a hidden prompt: %d %s", w.Code, w.Body.String())
	}
	stored, _ := LoadPipelineDef(udb, user, def.ID)
	if p := stored.Stages[len(stored.Stages)-1].Prompt; p != "" {
		t.Errorf("the hidden prompt was stored: %q", p)
	}
}

// The declared-output editor.
//
// Declaring output is how a pipeline stops being a chain of prose — it
// is what makes fan_over-a-field, a loop's until and a branch's when
// possible — so leaving it to the tool meant the one thing that makes a
// stage useful to the NEXT stage was the one thing the page could not
// change.

func TestAStagesDeclaredFieldsAreEditable(t *testing.T) {
	app, udb, user, def := stageEditFixture(t)

	// Add a field to a stage that had one, and change the existing one.
	body := `{"output":[
		{"kind":"asked","name":"queries","type":"list","desc":"what to search for","required":true},
		{"kind":"asked","name":"rationale","type":"string","desc":"why these"}
	]}`
	if w := postStage(t, app, user, def.ID, "plan", body); w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	stored, _ := LoadPipelineDef(udb, user, def.ID)
	plan := stored.Stages[0]
	if len(plan.Output) != 2 {
		t.Fatalf("expected two fields, got %+v", plan.Output)
	}
	if plan.Output[0].Type != FieldList || !plan.Output[0].Required ||
		plan.Output[0].Desc != "what to search for" {
		t.Errorf("the edited field is wrong: %+v", plan.Output[0])
	}
	// And the pipeline still runs: dig fans over plan.queries, so the
	// field it reads had better still be a list of that name.
	if err := stored.Validate(); err != nil {
		t.Fatalf("editing output broke the pipeline: %v", err)
	}

	// A FILLED field is left out of what the model is asked for, holds
	// text whatever the row said, and carries no instruction.
	filled := `{"output":[
		{"kind":"asked","name":"queries","type":"list","desc":"what to search for"},
		{"kind":"filled","name":"asked_about","from":"{input}","type":"number","desc":"ignored","required":true}
	]}`
	if w := postStage(t, app, user, def.ID, "plan", filled); w.Code != 200 {
		t.Fatalf("save filled: %d %s", w.Code, w.Body.String())
	}
	stored, _ = LoadPipelineDef(udb, user, def.ID)
	got := stored.Stages[0].Output[1]
	if got.From != "{input}" {
		t.Errorf("the fill source did not land: %+v", got)
	}
	if got.Type != FieldString {
		t.Errorf("everything a variable carries is text, got %q", got.Type)
	}
	if len(stored.Stages[0].ModelOutput()) != 1 {
		t.Error("a filled field must not be asked of the model")
	}

	// The form LOADS what is stored, with the kind question answered
	// from what each field is rather than left blank.
	r := httptest.NewRequest("GET", "/api/pipelines/"+def.ID+"/stages?name=plan", nil)
	w := httptest.NewRecorder()
	routed(app)(w, asUser(r, user))
	var rec map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &rec)
	rows, _ := rec["output"].([]any)
	if len(rows) != 2 {
		t.Fatalf("the form should load both fields: %v", rec["output"])
	}
	first, _ := rows[0].(map[string]any)
	second, _ := rows[1].(map[string]any)
	if first["kind"] != "asked" || second["kind"] != "filled" {
		t.Errorf("the kind should be answered from the field: %v / %v", first, second)
	}
}

// What the control does NOT edit must survive it. A form that silently
// deletes what it cannot show is the worst of the three possible
// behaviours — worse than refusing, and worse than showing it read-only.
func TestEditingOutputPreservesWhatTheControlCannotShow(t *testing.T) {
	app, udb, user := newTestOrchestrate(t)
	def := SavePipelineDef(udb, PipelineDef{Owner: user, Name: "Routed",
		Stages: []PipelineStage{
			{Name: "triage", Kind: StageWorker, Prompt: "sort it", Output: []PipelineField{
				// An enum (a list inside a row) and a nested shape (a
				// shape inside a shape) — neither has a column.
				{Name: "lane", Type: FieldString, Desc: "which lane", Enum: []string{"logs", "docs"}},
				{Name: "detail", Type: FieldObject, Desc: "the pieces", Fields: []PipelineField{
					{Name: "where", Type: FieldString, Desc: "where to look"},
				}},
			}},
			{Name: "answer", Kind: StageWorker, Prompt: "from {stage:triage.lane}"},
		}})

	// Edit only the description of the first field.
	body := `{"output":[
		{"kind":"asked","name":"lane","type":"string","desc":"which lane, in one word"},
		{"kind":"asked","name":"detail","type":"object","desc":"the pieces"}
	]}`
	if w := postStage(t, app, user, def.ID, "triage", body); w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	stored, _ := LoadPipelineDef(udb, user, def.ID)
	lane, detail := stored.Stages[0].Output[0], stored.Stages[0].Output[1]
	if lane.Desc != "which lane, in one word" {
		t.Errorf("the edit did not land: %q", lane.Desc)
	}
	if len(lane.Enum) != 2 {
		t.Errorf("the enum was dropped by a control that cannot show it: %v", lane.Enum)
	}
	if len(detail.Fields) != 1 || detail.Fields[0].Name != "where" {
		t.Errorf("the nested shape was dropped: %+v", detail.Fields)
	}

	// And the page says who owns those, rather than leaving them as an
	// unexplained absence.
	r := httptest.NewRequest("GET", "/orchestrate/pipeline?id="+def.ID, nil)
	w := httptest.NewRecorder()
	app.handlePipelinePage(w, asUser(r, user))
	page := w.Body.String()
	if !strings.Contains(page, "lane may only be logs | docs") {
		t.Error("an enum should still be visible somewhere")
	}
	if !strings.Contains(page, "owns the shapes that nest") {
		t.Error("the page should say why those are not editable here")
	}
}

// A filled field can only draw on values that exist EARLIER in the run,
// because stages run strictly in order and Validate refuses a forward
// reference — offering one would be offering a save that cannot succeed.
func TestFillOptionsOnlyOfferWhatHasAlreadyRun(t *testing.T) {
	def := PipelineDef{Name: "p", Stages: []PipelineStage{
		{Name: "plan", Kind: StageWorker, Prompt: "p", Output: []PipelineField{
			{Name: "queries", Type: FieldList, Desc: "what to search for"},
		}},
		{Name: "dig", Kind: StageWorker, Prompt: "look"},
		{Name: "answer", Kind: StageWorker, Prompt: "done", Output: []PipelineField{
			{Name: "verdict", Type: FieldString, Desc: "the answer"},
		}},
	}}
	var labels []string
	for _, o := range stageFillOptions(def, "dig") {
		labels = append(labels, o.Value)
	}
	joined := strings.Join(labels, " ")
	for _, want := range []string{"{input}", "{prev}", "{stage:plan}", "{stage:plan.queries}"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %s from %v", want, labels)
		}
	}
	// Itself and everything after it are absent.
	for _, unwanted := range []string{"{stage:dig}", "{stage:answer}", "{stage:answer.verdict}"} {
		if strings.Contains(joined, unwanted) {
			t.Errorf("%s is not available to dig: %v", unwanted, labels)
		}
	}
	// The first stage can still be filled from the run's own input.
	if first := stageFillOptions(def, "plan"); len(first) != 3 {
		t.Errorf("the first stage should offer input and prev only: %+v", first)
	}
}

// A stage's instructions are a Markdown document, except a Gather stage's,
// which is a list of searches, one per line.
func TestAStagesInstructionsAreMarkdownExceptASearchList(t *testing.T) {
	def := PipelineDef{Name: "p"}
	typeOf := func(kind PipelineStageKind) string {
		for _, f := range stageFormFields(def, PipelineStage{Name: "x", Kind: kind}, editorCatalog{}) {
			if f.Field == "prompt" {
				return f.Type
			}
		}
		return ""
	}
	if got := typeOf(StageWorker); got != "sections" {
		t.Errorf("a worker stage's instructions are a %q field", got)
	}
	if got := typeOf(StageGather); got != "textarea" {
		t.Errorf("a gather stage's searches are a %q field", got)
	}
}

// Count is a loop's passes, a panel's rounds and a gather's pages. A panel's
// three rounds are not three passes: the loop's field stays a loop's.
func TestAPanelsRoundsAreNotShownAsALoopsPasses(t *testing.T) {
	def := PipelineDef{Name: "P"}
	for _, c := range []struct {
		s    PipelineStage
		want string
	}{
		{PipelineStage{Name: "v", Kind: StagePanel, Count: 3}, "kind:loop"},
		{PipelineStage{Name: "g", Kind: StageGather, Count: 6}, "kind:loop"},
		{PipelineStage{Name: "l", Kind: StageLoop, Count: 4}, ""},
	} {
		for _, f := range stageFormFields(def, c.s, editorCatalog{}) {
			if f.Label == "At most this many passes" && f.ShowWhen != c.want {
				t.Errorf("%s stage: passes shown under %q, want %q", c.s.Kind, f.ShowWhen, c.want)
			}
		}
	}
}
