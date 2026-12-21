package admin

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/checktest"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The last run reads back case by case, the worker's and the judge's
// answers side by side, cases either got wrong first, each with its time and
// reason; and a run with no model set says so instead of testing nothing.
func TestCheckTestsShowFailuresFirst(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })
	RootDB.Set("check_tests", "last", checktest.RunReport{Models: []string{"worker", "judge"}, At: time.Now(), Rows: []checktest.Row{
		{Label: "Alpha", Title: "fine", Want: "allow", Answers: map[string]checktest.Answer{
			"worker": {Got: "allow", Pass: true, TookMS: 340}, "judge": {Got: "allow", Pass: true, TookMS: 200}}},
		{Label: "Beta", Title: "split", Want: "allow", Answers: map[string]checktest.Answer{
			"worker": {Got: "allow", Pass: true, TookMS: 900, Reason: "rule 2"}, "judge": {Got: "block", Reason: "no rule fires", TookMS: 2100}}},
		{Label: "Gamma", Title: "broke", Want: "allow", Answers: map[string]checktest.Answer{
			"worker": {Got: "allow", Pass: true, TookMS: 300}, "judge": {Got: "error", Err: "HTTP 500", TookMS: 350}}},
	}})
	a := &AdminApp{db: RootDB}
	out, err := a.handleCheckTests(&jsonapi.Call{R: httptest.NewRequest("GET", "/api/check-tests", nil)})
	if err != nil {
		t.Fatal(err)
	}
	got := out.([]checkTestRow)
	// By check (Alpha, then Beta), each check's wrong cases first within it.
	if len(got) != 3 || got[1].Case != "split" || got[1].AllPass || got[1].WorkerPass != "right" || got[1].JudgePass != "wrong" || got[1].S1Pass != "" ||
		got[1].Judge != "block" || got[1].JudgeReason != "offload: no rule fires" || got[1].JudgeTook != "2.1 s" || got[0].WorkerTook != "340 ms" {
		t.Errorf("rows: %+v", got)
	}
	// No answer at all is a fail, not a wrong answer: it says nothing about
	// how the model judges.
	if got[2].JudgePass != "fail" || got[2].WorkerPass != "right" || got[2].AllPass {
		t.Errorf("an answer that errored: %+v", got[2])
	}
	// The second line says what each answered, with a reason only where wrong.
	if d := got[1].Detail; !strings.Contains(d, "Offload model: block, 2.1 s (no rule fires)") || strings.Contains(d, "rule 2") {
		t.Errorf("detail: %q", d)
	}
	SetSharedJudgeLLM(nil, false, "", "")
	prevW, prevL := SharedWorkerLLM(), SharedLeadLLM()
	SetSharedLLMs(nil, nil)
	t.Cleanup(func() { SetSharedLLMs(prevW, prevL) })
	if n := runCheckMap(context.Background()); n != 0 {
		t.Errorf("with no model set, %d passed", n)
	}
}

// The map and the check tests sit in System One's section, found from a link
// beside its Test that scrolls to them, and their results refresh themselves
// while a run writes them case by case. The Offload model's section, for
// full checks, holds neither.
func TestTheCheckTestsAreFoundAndRefresh(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })
	b, _ := json.Marshal(systemOneSection().Body)
	page := string(b)
	for _, want := range []string{`"test_link":{"label":"Test the checks ↓","href":"#check-tests"}`, `"id":"check-tests"`,
		`"source":"api/check-tests"`, `"auto_refresh_ms":3000`, `"title":"Check Map"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the System One section lacks %s", want)
		}
	}
	for _, s := range (&AdminApp{}).llmSections() {
		if s.Title != "Decision Offloading" {
			continue
		}
		if b, _ := json.Marshal(s.Body); strings.Contains(string(b), `"id":"check-tests"`) || !s.Collapsed {
			t.Errorf("Decision Offloading holds the check tests, or is open by default (collapsed %v)", s.Collapsed)
		}
	}
}

// The map lists every check the Judge model may take and every other tested
// one, each with what answers it now and how each tier stands: a structured
// check is mapped only by its cases, a reading never, a check with none is
// said to have none, and one switched off stays on the worker.
func TestTheJudgeMapSaysWhatAnswersEachCheck(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	prevGate := JudgeMapGate
	JudgeMapGate = func(key, tier string) bool {
		return (key == "test.map_scan" && tier == MapJudge) || (key == "test.map_quick" && tier == MapSystemOne)
	}
	t.Cleanup(func() { RootDB = saved; JudgeMapGate = prevGate })
	RegisterJudgeCall(JudgeCall{Key: "test.map_scan", Label: "A mapped check"})
	RegisterJudgeCall(JudgeCall{Key: "test.map_untested", Label: "A check with no cases"})
	RegisterJudgeCall(JudgeCall{Key: "test.map_quick", Label: "A check System One is asked first"})
	one := func() []checktest.Case { return []checktest.Case{{ID: "a", Want: "x"}} }
	checktest.Register(checktest.Check{Key: "test.map_scan", Label: "A mapped check", Cases: one, Structured: true})
	checktest.Register(checktest.Check{Key: "test.map_quick", Label: "A check System One is asked first", Cases: one, Structured: true})
	RegisterJudgeCall(JudgeCall{Key: "test.map_reading", Label: "A reading"})
	checktest.Register(checktest.Check{Key: "test.map_reading", Label: "A reading", Cases: one})
	a := &AdminApp{db: RootDB}
	rows := func() map[string]judgeMapRow {
		out, err := a.handleJudgeMap(&jsonapi.Call{R: httptest.NewRequest("GET", "/api/judge-llm/map", nil)})
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]judgeMapRow{}
		for _, r := range out.([]judgeMapRow) {
			m[r.Key] = r
		}
		return m
	}
	got := rows()
	if r := got["test.map_scan"]; r.By != "judge" {
		t.Errorf("a mapped check: %+v", r)
	}
	if r := got["test.map_quick"]; r.By != "s1-worker" {
		t.Errorf("a check System One is asked first does not say so: %+v", r)
	}
	if r, listed := got["test.map_untested"]; listed {
		t.Errorf("a check with no cases, which can never be mapped, is listed: %+v", r)
	}
	if r, listed := got["test.map_reading"]; listed {
		t.Errorf("a reading, which is never offloaded, is listed: %+v", r)
	}
	RootDB.Set(JudgeLLMTable, "off", []string{"test.map_scan"})
	if r := got["test.map_scan"]; !r.Switchable || !r.On {
		t.Errorf("a check the Offload model may take has no switch, or it is off: %+v", r)
	}
	if r := rows()["test.map_scan"]; r.By != "worker" || r.On || !strings.Contains(r.Judge, "switched off") {
		t.Errorf("a mapped check switched off: %+v", r)
	}
}

// The Decision Offloading section spells out the way a check goes, from
// what is set: the worker alone, the Offload model before it when one is
// set, and System One first when it answers.
func TestTheDecisionPathSaysWhatIsInUse(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved; SetSharedJudgeLLM(nil, false, "", "") })
	SetSharedJudgeLLM(nil, false, "", "")
	if p := decisionPath(); !strings.HasPrefix(p, "Worker only") {
		t.Errorf("nothing set: %q", p)
	}
	SetSharedJudgeLLM(&FakeLLM{}, false, "vLLM/small", "")
	if p := decisionPath(); !strings.HasPrefix(p, "Offload model (vLLM/small) → Worker") {
		t.Errorf("an Offload model: %q", p)
	}
	if decisionPathFor(LLMTable) != "" {
		t.Error("the worker's form shows the path")
	}
}

// The full-checks switch sets the Offload model's half of the mode and keeps
// System One's as it was; it reads back, and the Decision path follows it,
// naming what is set but switched off.
func TestTheFullChecksSwitchKeepsSystemOnesHalf(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved; SetSharedJudgeLLM(nil, false, "", "") })
	a := &AdminApp{db: RootDB}
	save := func(on bool) {
		t.Helper()
		if _, err := a.handleOffloadModeSave(&jsonapi.Call{R: httptest.NewRequest("POST", "/api/judge-llm/mode", nil)}, struct {
			FullChecks bool `json:"full_checks"`
		}{on}); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		from string
		on   bool
		want string
	}{
		{OffloadBoth, false, OffloadSystemOne},
		{OffloadSystemOne, true, OffloadBoth},
		{OffloadModelOnly, false, OffloadOff},
		{OffloadOff, true, OffloadModelOnly},
	}
	for _, c := range cases {
		SetOffloadMode(c.from)
		save(c.on)
		if OffloadMode() != c.want {
			t.Errorf("from %q, full checks %v: mode %q, want %q", c.from, c.on, OffloadMode(), c.want)
		}
	}
	SetOffloadMode(OffloadSystemOne)
	out, _ := a.handleOffloadMode(&jsonapi.Call{R: httptest.NewRequest("GET", "/api/judge-llm/mode", nil)})
	if out.(map[string]any)["full_checks"] != false {
		t.Errorf("read back %+v", out)
	}
	SetSharedJudgeLLM(&FakeLLM{}, false, "vLLM/small", "")
	if p := decisionPath(); !strings.HasPrefix(p, "Worker only") || !strings.Contains(p, "Set but switched off: the Offload model") {
		t.Errorf("full checks off, with an Offload model set and no System One: %q", p)
	}
	save(true)
	if p := decisionPath(); !strings.HasPrefix(p, "Offload model (vLLM/small) → Worker") {
		t.Errorf("full checks on: %q", p)
	}
}

// The pre-guard is a row on the map like any structured check: its switch
// starts off, the row switch turns it on (clearing why it last turned
// itself off, keeping its counts), and its record shows in the row.
func TestThePreguardIsARowOnTheMap(t *testing.T) {
	saved, prevGate := RootDB, JudgeMapGate
	RootDB = &DBase{Store: kvlite.MemStore()}
	JudgeMapGate = nil
	t.Cleanup(func() { RootDB, JudgeMapGate = saved, prevGate })
	// The pre-guard's own check is registered by orchestrate; a stand-in.
	checktest.Register(checktest.Check{Key: PreguardRoute, Label: "Guardrail pre-guard (warden)", Structured: true,
		Cases: func() []checktest.Case { return []checktest.Case{{ID: "a", Want: "engaged"}} }})
	a := &AdminApp{db: RootDB}
	UpdatePreguard(func(r *PreguardRecord) {
		r.Skipped, r.Verified, r.Missed, r.OffWhy = 12, 3, 1, "a skipped rule was found violated"
	})
	row := func() judgeMapRow {
		out, _ := a.handleJudgeMap(&jsonapi.Call{R: httptest.NewRequest("GET", "/api/judge-llm/map", nil)})
		for _, r := range out.([]judgeMapRow) {
			if r.Key == PreguardRoute {
				return r
			}
		}
		t.Fatal("the pre-guard is not on the map")
		return judgeMapRow{}
	}
	r := row()
	if !r.Switchable || r.On || !strings.Contains(r.S1, "Pre-guard off") || !strings.Contains(r.S1, "Skipped 12") || !strings.Contains(r.S1, "Turned itself off") {
		t.Errorf("off, after a miss: %+v", r)
	}
	_, err := a.handleJudgeCallToggle(&jsonapi.Call{R: httptest.NewRequest("POST", "/api/judge-llm/calls/toggle?key="+PreguardRoute, nil)}, struct {
		On bool `json:"on"`
	}{true})
	rec := LoadPreguard()
	if err != nil || !rec.On || rec.OffWhy != "" || rec.Skipped != 12 {
		t.Errorf("switched on: %v %+v", err, rec)
	}
	if r := row(); !r.On || !strings.Contains(r.S1, "not used yet") {
		t.Errorf("on, not mapped: %+v", r)
	}
}

// A check-test run asks only the tiers the Decision Offloading mode uses,
// and always the worker, which answers whatever is not offloaded. An
// Offload model that is set but not used in this mode is not asked: its
// runs cost time and say nothing about what runs.
func TestCheckTestsAskOnlyTheTiersInUse(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	prevW, prevL := SharedWorkerLLM(), SharedLeadLLM()
	t.Cleanup(func() { RootDB = saved; SetSharedJudgeLLM(nil, false, "", ""); SetSharedLLMs(prevW, prevL) })
	SetSharedLLMs(&FakeLLM{}, nil)
	SetSharedJudgeLLM(&FakeLLM{}, false, "vLLM/small", "")
	tiers := func() string {
		var out []string
		for _, m := range checkTestModels() {
			out = append(out, m.Tier)
		}
		return strings.Join(out, ",")
	}
	SetOffloadMode(OffloadBoth)
	if got := tiers(); got != checktest.TierWorker+","+MapJudge {
		t.Errorf("both, no System One: %q", got)
	}
	SetOffloadMode(OffloadSystemOne)
	if got := tiers(); got != checktest.TierWorker {
		t.Errorf("System One only: %q, want the worker alone (the Offload model is not used)", got)
	}
	SetOffloadMode(OffloadOff)
	if got := tiers(); got != checktest.TierWorker {
		t.Errorf("off: %q", got)
	}
}
