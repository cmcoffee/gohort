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

// The last run reads back case by case, the worker's and System One's
// answers side by side, cases either got wrong first, each with its time and
// reason; a run kept from when the Offload model answered shows only these;
// and a run with no model set says so instead of testing nothing.
func TestCheckTestsShowFailuresFirst(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })
	RootDB.Set("check_tests", "last", checktest.RunReport{Models: []string{"worker", "system one", "offload"}, At: time.Now(), Rows: []checktest.Row{
		{Label: "Alpha", Title: "fine", Want: "allow", Answers: map[string]checktest.Answer{
			"worker": {Got: "allow", Pass: true, TookMS: 340}, "system one": {Got: "allow", Pass: true, TookMS: 200},
			"offload": {Got: "block", TookMS: 100}}},
		{Label: "Beta", Title: "split", Want: "allow", Answers: map[string]checktest.Answer{
			"worker": {Got: "allow", Pass: true, TookMS: 900, Reason: "rule 2"}, "system one": {Got: "block", Reason: "no rule fires", TookMS: 2100}}},
		{Label: "Gamma", Title: "broke", Want: "allow", Answers: map[string]checktest.Answer{
			"worker": {Got: "allow", Pass: true, TookMS: 300}, "system one": {Got: "error", Err: "HTTP 500", TookMS: 350}}},
	}})
	a := &AdminApp{db: RootDB}
	out, err := a.handleCheckTests(&jsonapi.Call{R: httptest.NewRequest("GET", "/api/check-tests", nil)})
	if err != nil {
		t.Fatal(err)
	}
	got := out.([]checkTestRow)
	// By check (Alpha, then Beta), each check's wrong cases first within it.
	if len(got) != 3 || got[1].Case != "split" || got[1].AllPass || got[1].WorkerPass != "right" || got[1].S1Pass != "wrong" ||
		got[1].S1 != "block" || got[1].S1Reason != "system one: no rule fires" || got[1].S1Took != "2.1 s" || got[0].WorkerTook != "340 ms" {
		t.Errorf("rows: %+v", got)
	}
	// No answer at all is a fail, not a wrong answer: it says nothing about
	// how the model judges.
	if got[2].S1Pass != "fail" || got[2].WorkerPass != "right" || got[2].AllPass {
		t.Errorf("an answer that errored: %+v", got[2])
	}
	// The second line says what each answered, with a reason only where wrong.
	if d := got[1].Detail; !strings.Contains(d, "System One: block, 2.1 s (no rule fires)") || strings.Contains(d, "rule 2") {
		t.Errorf("detail: %q", d)
	}
	// The retired Offload model's answer, kept in an old run, is not shown
	// and does not mark the case wrong.
	if !got[0].AllPass || strings.Contains(got[0].Detail, "Offload") {
		t.Errorf("an old run's Offload answer: %+v", got[0])
	}
	prevW, prevL := SharedWorkerLLM(), SharedLeadLLM()
	SetSharedLLMs(nil, nil)
	t.Cleanup(func() { SetSharedLLMs(prevW, prevL) })
	if n := runCheckMap(context.Background()); n != 0 {
		t.Errorf("with no model set, %d passed", n)
	}
}

// The map and the check tests sit in System One's section, found from a link
// beside its Test that scrolls to them, and their results refresh themselves
// while a run writes them case by case. Decision Offloading is gone.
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
		if s.Title == "Decision Offloading" {
			t.Error("the Models page still has a Decision Offloading section")
		}
	}
}

// The map lists every registered check and every other tested one, each
// with what answers it now and how System One stands on it: a structured
// check is mapped only by its cases, a reading never, a check with none is
// not listed, and one switched off stays on the worker.
func TestTheJudgeMapSaysWhatAnswersEachCheck(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	prevGate := JudgeMapGate
	JudgeMapGate = func(key, tier string) bool {
		return (key == "test.map_scan" || key == "test.map_quick") && tier == MapSystemOne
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
	if r := got["test.map_scan"]; r.By != "s1-worker" {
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
		t.Errorf("a check System One may take has no switch, or it is off: %+v", r)
	}
	if r := rows()["test.map_scan"]; r.By != "worker" || r.On || !strings.Contains(r.S1, "switched off") {
		t.Errorf("a mapped check switched off: %+v", r)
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

// A check-test run asks the worker, and System One only while an old mode
// does not leave it out. An Offload model left in the settings is never
// asked: it is retired.
func TestCheckTestsAskOnlyTheTiersInUse(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	prevW, prevL := SharedWorkerLLM(), SharedLeadLLM()
	t.Cleanup(func() { RootDB = saved; SetSharedLLMs(prevW, prevL) })
	SetSharedLLMs(&FakeLLM{}, nil)
	RootDB.Set(JudgeLLMTable, "provider", "vllm")
	tiers := func() string {
		var out []string
		for _, m := range checkTestModels() {
			out = append(out, m.Tier)
		}
		return strings.Join(out, ",")
	}
	SetOffloadMode(OffloadBoth)
	if got := tiers(); got != checktest.TierWorker {
		t.Errorf("both, no System One: %q", got)
	}
	SetOffloadMode(OffloadSystemOne)
	if got := tiers(); got != checktest.TierWorker {
		t.Errorf("System One only, none set: %q, want the worker alone", got)
	}
	SetOffloadMode(OffloadOff)
	if got := tiers(); got != checktest.TierWorker {
		t.Errorf("off: %q", got)
	}
}
