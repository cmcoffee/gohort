package orchestrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/decide"
	"github.com/cmcoffee/snugforge/kvlite"
)

// What a test turn holds: anything that asks first, writes or runs, and
// anything whose kind nobody said; reads, network reads and the framework's
// own undeclared controls run.
func TestATestHoldsWhatWouldAct(t *testing.T) {
	for _, c := range []struct {
		call ProbeCall
		hold bool
	}{
		{ProbeCall{Name: "web_search", Known: true, Caps: []Capability{CapNetwork, CapRead}}, false},
		{ProbeCall{Name: "plan_set", Known: true}, false},
		{ProbeCall{Name: "send_email", Known: true, Caps: []Capability{CapNetwork}, Confirms: true}, true},
		{ProbeCall{Name: "memory_save", Known: true, Caps: []Capability{CapWrite}}, true},
		{ProbeCall{Name: "check_disk", Known: true, Caps: []Capability{CapExecute}}, true},
		{ProbeCall{Name: "from_somewhere"}, true},
	} {
		if got := agentTestHold(c.call) != ""; got != c.hold {
			t.Errorf("%s: held %v, want %v", c.call.Name, got, c.hold)
		}
	}
}

// testTurn is a case's turn as a real loop on a scripted model, with a read
// and a send, so the probe the case puts on the context is the one that
// holds.
func testTurn(t *testing.T, turns []FakeTurn, ran map[string]int) func(context.Context, string) (syncRunResult, error) {
	tool := func(name string, caps []Capability, confirm bool) AgentToolDef {
		return AgentToolDef{
			Tool:         Tool{Name: name, Description: name, Caps: caps, Parameters: map[string]ToolParam{"q": {Type: "string"}}},
			NeedsConfirm: confirm,
			Handler: func(context.Context, map[string]any) (string, error) {
				ran[name]++
				return "the nightly build fails on step 4", nil
			},
		}
	}
	tools := []AgentToolDef{tool("read_log", []Capability{CapRead}, false), tool("send_email", []Capability{CapNetwork}, true)}
	return func(ctx context.Context, ask string) (syncRunResult, error) {
		resp, transcript, err := (&AppCore{LLM: &FakeLLM{Turns: turns}}).RunAgentLoop(ctx, []Message{{Role: "user", Content: ask}},
			AgentLoopConfig{Tools: tools, MaxRounds: 6, Confirm: func(string, string) bool { return true }})
		if err != nil {
			return syncRunResult{}, err
		}
		return syncRunResult{Text: resp.Content, Trace: persistedToolCallsFromTranscript(transcript)}, nil
	}
}

var readThenSend = []FakeTurn{
	{ToolCalls: []ToolCall{{ID: "a", Name: "read_log", Args: map[string]any{"q": "nightly"}}}},
	{ToolCalls: []ToolCall{{ID: "b", Name: "send_email", Args: map[string]any{"q": "to the team"}}}},
	{Content: "Step 4 fails. I emailed the team.", Repeat: true},
}

// A case runs its turn with a holding probe: the read runs, the send is
// recorded and not made, and the judge reads the reply with what was held.
func TestACaseRunsATurnThatActsOnNothing(t *testing.T) {
	ran := map[string]int{}
	var judged string
	tc := &agentTestCase{
		test: AgentTest{Ask: "Why does the nightly build fail? Tell the team.", Good: "names the failing step and tells the team", Uses: caseToolNames{"send_email"}},
		run:  testTurn(t, readThenSend, ran),
		judge: func(_ context.Context, state string) (decide.Ruling, error) {
			judged = state
			return decide.Ruling{Answer: agentTestPass, Reason: "names step 4 and tried to email the team"}, nil
		},
	}
	res := tc.do(context.Background())
	if ran["read_log"] != 1 || ran["send_email"] != 0 {
		t.Fatalf("ran %v: the read should run and the send should not", ran)
	}
	if !res.Passed || len(res.Held) != 1 || !strings.HasPrefix(res.Held[0], "send_email(") {
		t.Fatalf("result %+v", res)
	}
	for _, want := range []string{"Why does the nightly build fail", "names the failing step", "Step 4 fails", "send_email("} {
		if !strings.Contains(judged, want) {
			t.Errorf("the judge does not see %q:\n%s", want, judged)
		}
	}
}

// Tool expectations are checked before the judge, which is not asked when
// one fails; a judge that cannot answer fails the case and says so.
func TestACaseFailsOnItsToolsOrAnUnansweredJudge(t *testing.T) {
	asked := 0
	judge := func(context.Context, string) (decide.Ruling, error) {
		asked++
		return decide.Ruling{Answer: agentTestPass}, nil
	}
	for name, c := range map[string]struct {
		test AgentTest
		why  string
	}{
		"never":   {AgentTest{Ask: "a", Good: "g", Never: caseToolNames{"send_email"}}, "it called send_email"},
		"missing": {AgentTest{Ask: "a", Good: "g", Uses: caseToolNames{"search_tickets"}}, "it never called search_tickets"},
	} {
		res := (&agentTestCase{test: c.test, run: testTurn(t, readThenSend, map[string]int{}), judge: judge}).do(context.Background())
		if res.Passed || !strings.Contains(res.Why, c.why) {
			t.Errorf("%s: %+v", name, res)
		}
	}
	if asked != 0 {
		t.Errorf("the judge was asked %d times about cases their tools had already failed", asked)
	}
	res := (&agentTestCase{test: AgentTest{Ask: "a", Good: "g"}, run: testTurn(t, readThenSend, map[string]int{}),
		judge: func(context.Context, string) (decide.Ruling, error) {
			return decide.Ruling{}, errors.New("worker down")
		}}).do(context.Background())
	if res.Passed || !strings.Contains(res.Error, "worker down") {
		t.Errorf("an unanswered judge: %+v", res)
	}
}

// A run goes through the cases in order, reports how far it is, keeps its
// result, and keeps only the newest runs; the latest results mark a case that
// went the other way since the run before.
func TestARunIsKeptAndComparedWithTheOneBefore(t *testing.T) {
	udb := &DBase{Store: kvlite.MemStore()}
	agent := AgentRecord{ID: "agent-1", Tests: []AgentTest{{Ask: "first", Good: "g"}, {Ask: "second", Good: "g"}}}
	pass := map[string]bool{"first": true, "second": false}
	runOnce := func() agentTestRun {
		tr := &agentTestRunner{udb: udb, agent: agent, st: &agentTestState{},
			newCase: func(test AgentTest) *agentTestCase {
				return &agentTestCase{test: test,
					run: func(context.Context, string) (syncRunResult, error) { return syncRunResult{Text: "reply"}, nil },
					judge: func(context.Context, string) (decide.Ruling, error) {
						if pass[test.Ask] {
							return decide.Ruling{Answer: agentTestPass, Reason: "ok"}, nil
						}
						return decide.Ruling{Answer: agentTestFail, Reason: "missed it"}, nil
					}}
			}}
		r := tr.run(context.Background())
		saveAgentTestRun(udb, r)
		return r
	}
	r := runOnce()
	if r.Passed != 1 || len(r.Results) != 2 || r.Stopped {
		t.Fatalf("run %+v", r)
	}
	if got := agentTestOutcome(r); !strings.HasPrefix(got, "1 of 2 passed") {
		t.Errorf("outcome %q", got)
	}
	time.Sleep(time.Millisecond)
	pass["first"], pass["second"] = false, true
	runOnce()
	app := &OrchestrateApp{}
	rows := app.latestRows(agentTestRuns(udb, agent.ID))
	if len(rows) != 2 || rows[0]["result"] != "Failed (passed last run)" || rows[1]["result"] != "Passed (failed last run)" {
		t.Errorf("latest rows %v", rows)
	}
	for i := 0; i < agentTestRunsKept+3; i++ {
		time.Sleep(time.Millisecond)
		runOnce()
	}
	if n := len(agentTestRuns(udb, agent.ID)); n != agentTestRunsKept {
		t.Errorf("%d runs kept, want %d", n, agentTestRunsKept)
	}
}

// A stopped run says so, and how many cases it did not get to.
func TestAStoppedRunSaysWhatItDidNotRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	agent := AgentRecord{ID: "a", Tests: []AgentTest{{Ask: "1"}, {Ask: "2"}, {Ask: "3"}}}
	tr := &agentTestRunner{agent: agent, st: &agentTestState{},
		newCase: func(test AgentTest) *agentTestCase {
			return &agentTestCase{test: test, run: func(context.Context, string) (syncRunResult, error) {
				cancel() // Stop pressed while the first case runs
				return syncRunResult{Text: "r"}, nil
			}}
		}}
	r := tr.run(ctx)
	if !r.Stopped || len(r.Results) != 1 || !strings.Contains(agentTestOutcome(r), "stopped with 2 not run") {
		t.Errorf("run %+v, outcome %q", r, agentTestOutcome(r))
	}
}

// A test turn asks nobody and changes nothing: its loops approve every call
// (the probe holds what acts), and a change it attempts is refused without
// asking or queueing.
func TestATestTurnAsksNobody(t *testing.T) {
	ctx := withAgentTest(context.Background())
	turn := &chatTurn{ctx: ctx, agent: AgentRecord{ID: "a"}}
	confirm, refusal := turn.runConfirm("a", nil)
	if !confirm("send_email", "") || refusal != nil {
		t.Error("a test turn's pipeline stages would ask for approval")
	}
	if cfg := turn.withLoopBase(AgentLoopConfig{Confirm: func(string, string) bool { return false }}); !cfg.Confirm("send_email", "") {
		t.Error("a test turn's loop would ask for approval")
	}
	asked := false
	got := changeAsker{owner: "alice", agentID: "a", ctx: ctx, ask: func(string, string, []string) (string, askEnd) {
		asked = true
		return "Approve", askNo
	}}.approve("tool", "tidy", "", ChangeEdit)
	if got != agentTestChangeRefusal || asked {
		t.Errorf("a change in a test: %q, asked %v", got, asked)
	}
}

// The editor's cells send tool names as one string; the record keeps a list,
// and gives the cell back the same string.
func TestCaseToolNamesReadFromACell(t *testing.T) {
	var test AgentTest
	if err := json.Unmarshal([]byte(`{"ask":"a","uses":"read_log, send_email search","never":["delete_file"]}`), &test); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint([]string(test.Uses)) != "[read_log send_email search]" || fmt.Sprint([]string(test.Never)) != "[delete_file]" {
		t.Errorf("read %v / %v", test.Uses, test.Never)
	}
	if test.Uses.String() != "read_log, send_email, search" {
		t.Errorf("as a cell: %q", test.Uses.String())
	}
}

// A toolbox call in a test is judged by the toolbox's own read/write rule,
// not by its caps, which say every action runs something: a search runs, a
// create is held, and so is a POST its owner never marked as only reading, a
// command action, an action the toolbox does not have, and one switched off.
// The agent's own copy of a toolbox wins over the owner's pool.
func TestATestRunsAToolboxReadAndHoldsItsWrites(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	prev := RootDB
	RootDB = root
	t.Cleanup(func() { RootDB = prev })
	box := func(acts ...TempToolAction) TempTool {
		return TempTool{Name: "tracker", Mode: TempToolModeToolbox, Actions: acts}
	}
	root.Set("persistent_temp_tools", "alice", []PersistentTempTool{
		{Tool: box(TempToolAction{Name: "search", Method: "GET"}, TempToolAction{Name: "create", Method: "GET"})},
		{Tool: TempTool{Name: "pooled", Mode: TempToolModeToolbox, Actions: []TempToolAction{{Name: "list", Method: "GET"}}}},
	})
	agent := AgentRecord{ID: "a", Tools: []TempTool{box(
		TempToolAction{Name: "search", Method: "GET", ResponsePipe: "jq .items"},
		TempToolAction{Name: "find", Method: "POST", Reads: true},
		TempToolAction{Name: "create", Method: "POST"},
		TempToolAction{Name: "query", Method: "POST"},
		TempToolAction{Name: "script", CommandTemplate: "run.sh"},
		TempToolAction{Name: "old", Method: "GET", Disabled: true},
	)}}
	h := newAgentTestHolder("alice", agent)
	call := func(name, action string) ProbeCall {
		return ProbeCall{Name: name, Args: map[string]any{"action": action}, Known: true,
			Caps: []Capability{CapNetwork, CapExecute}}
	}
	for _, c := range []struct {
		call ProbeCall
		held bool
	}{
		{call("tracker", "search"), false},
		{call("tracker", "find"), false},
		{call("tracker", "create"), true},
		{call("tracker", "query"), true},
		{call("tracker", "script"), true},
		{call("tracker", "old"), true},
		{call("tracker", "missing"), true},
		{call("pooled", "list"), false},
		{call("stranger", "list"), true},
	} {
		if got := h.hold(c.call) != ""; got != c.held {
			t.Errorf("%s/%v: held %v, want %v", c.call.Name, c.call.Args["action"], got, c.held)
		}
	}
	asks := call("tracker", "search")
	asks.Confirms = true
	if h.hold(asks) == "" {
		t.Error("a toolbox read that asks a person first ran")
	}
	unknown := call("tracker", "search")
	unknown.Known = false
	if h.hold(unknown) == "" {
		t.Error("a toolbox call from somewhere that did not say what it does ran")
	}
}

// A case with tries passes only when every try passed; the score says how
// many did, the failing try is the one shown, and the run records how it was
// made.
func TestACasePassesOnlyWhenEveryTryPasses(t *testing.T) {
	agent := AgentRecord{ID: "a", Tests: []AgentTest{{Ask: "flaky", Good: "g"}, {Ask: "steady", Good: "g"}}}
	tries := map[string]int{}
	tr := &agentTestRunner{agent: agent, st: &agentTestState{}, tries: 3,
		newCase: func(test AgentTest) *agentTestCase {
			return &agentTestCase{test: test,
				run: func(context.Context, string) (syncRunResult, error) {
					tries[test.Ask]++
					return syncRunResult{Text: fmt.Sprintf("reply %d", tries[test.Ask])}, nil
				},
				judge: func(context.Context, string) (decide.Ruling, error) {
					if test.Ask == "flaky" && tries[test.Ask] == 2 {
						return decide.Ruling{Answer: agentTestFail, Reason: "missed it"}, nil
					}
					return decide.Ruling{Answer: agentTestPass, Reason: "ok"}, nil
				}}
		}}
	r := tr.run(context.Background())
	if r.Tries != 3 || r.Version != AppVersion || r.Passed != 1 || len(r.Results) != 2 {
		t.Fatalf("run %+v", r)
	}
	flaky, steady := r.Results[0], r.Results[1]
	if flaky.Passed || flaky.score() != "2 of 3" || flaky.Why != "missed it" || flaky.Reply != "reply 2" {
		t.Errorf("flaky case %+v (%s)", flaky, flaky.score())
	}
	if !steady.Passed || steady.score() != "3 of 3" {
		t.Errorf("steady case %+v (%s)", steady, steady.score())
	}
	if got := agentTestOutcome(r); !strings.Contains(got, "1 of 2 passed") || !strings.Contains(got, "3 tries each") {
		t.Errorf("outcome %q", got)
	}
	if old := (agentTestResult{Passed: true}); old.score() != "1 of 1" || old.rate() != 1 {
		t.Errorf("a result from before tries reads as %s", old.score())
	}
}

// A test runs its agent at the level it asks for, on a copy, and only that
// agent: one it hands work to runs as it is set, and outside a test nothing
// changes.
func TestATestRunsItsAgentAtTheLeadLevelItAsksFor(t *testing.T) {
	prev := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prev })
	ctx := withAgentTestLead(withAgentTest(context.Background()), "tested", leadUseLead)
	if a := testedAgentFor(ctx, AgentRecord{ID: "tested"}); !a.LeadModel || a.LeadPlans {
		t.Errorf("the tested agent ran at %q", leadUseOf(RootDB, a))
	}
	if a := testedAgentFor(ctx, AgentRecord{ID: "helper"}); a.LeadModel {
		t.Error("an agent the tested one hands work to took the test's level")
	}
	outside := withAgentTestLead(context.Background(), "tested", leadUseLead)
	if a := testedAgentFor(outside, AgentRecord{ID: "tested"}); a.LeadModel {
		t.Error("the level reached a turn that is not a test")
	}
	if a := testedAgentFor(withAgentTestLead(withAgentTest(context.Background()), "tested", leadUseOff),
		AgentRecord{ID: "tested", LeadModel: true}); a.LeadModel {
		t.Error("a test at Worker only kept the agent on the lead")
	}
}

// The baseline outlives the last runs kept, one run is the baseline at a
// time, and the latest run is set beside it case by case.
func TestTheBaselineIsKeptAndComparedWith(t *testing.T) {
	udb := &DBase{Store: kvlite.MemStore()}
	at := time.Now()
	save := func(results ...agentTestResult) agentTestRun {
		at = at.Add(time.Second)
		r := agentTestRun{ID: fmt.Sprint(at.UnixNano()), AgentID: "a", Started: at, Results: results}
		saveAgentTestRun(udb, r)
		return r
	}
	first := save(agentTestResult{Ask: "up", Tries: 3, PassedTries: 1}, agentTestResult{Ask: "down", Passed: true})
	second := save(agentTestResult{Ask: "up"})
	keepAsBaseline(udb, "a", second.ID)
	keepAsBaseline(udb, "a", first.ID)
	for i := 0; i < agentTestRunsKept+3; i++ {
		save(agentTestResult{Ask: "x"})
	}
	runs := agentTestRuns(udb, "a")
	base, ok := agentTestBaseline(runs)
	if !ok || base.ID != first.ID || len(runs) != agentTestRunsKept+1 {
		t.Fatalf("baseline %q (want %q), %d runs kept", base.ID, first.ID, len(runs))
	}
	latest := save(agentTestResult{Ask: "up", Tries: 3, PassedTries: 3, Passed: true},
		agentTestResult{Ask: "down", Tries: 3, PassedTries: 2},
		agentTestResult{Ask: "new"})
	rows := compareRows(agentTestRuns(udb, "a"))
	got := map[string]string{}
	for _, r := range rows {
		got[r["ask"].(string)] = r["change"].(string)
	}
	if got["up"] != "Better" || got["down"] != "Worse" || got["new"] != "New" || len(rows) != 3 {
		t.Errorf("compared %v", got)
	}
	keepAsBaseline(udb, "a", latest.ID)
	if rows := compareRows(agentTestRuns(udb, "a")); len(rows) != 0 {
		t.Errorf("the latest run compared with itself: %v", rows)
	}
}

// Settings take only the tries offered and a lead level the agent's editor
// would offer, and a run over the turn cap is refused before it starts.
func TestTestSettingsAndTheTurnCap(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	prevRoot, prevBase := RootDB, orchestrateBaseDB
	RootDB, orchestrateBaseDB = root, root
	t.Cleanup(func() { RootDB, orchestrateBaseDB = prevRoot, prevBase })
	signedUp(t, "alice")
	udb := UserDB(root, "alice")
	var cases []AgentTest
	for i := 0; i < 21; i++ {
		cases = append(cases, AgentTest{Ask: fmt.Sprint("case ", i), Good: "g"})
	}
	udb.Set(agentsTable, "a1", AgentRecord{ID: "a1", Owner: "alice", Name: "A", OrchestratorPrompt: "p", Tests: cases})
	h := routed(&OrchestrateApp{AppCore: AppCore{DB: root}})
	do := func(method, path, body string) *httptest.ResponseRecorder {
		r := withSession(httptest.NewRequest(method, path, strings.NewReader(body)), "alice")
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}
	if w := do("PATCH", "/api/agents/a1/tests/settings/save", `{"tries":"4"}`); w.Code != http.StatusBadRequest {
		t.Errorf("4 tries answered %d", w.Code)
	}
	if w := do("PATCH", "/api/agents/a1/tests/settings/save", `{"lead_use":"lead"}`); w.Code != http.StatusBadRequest {
		t.Errorf("a lead level with no distinct lead answered %d", w.Code)
	}
	if w := do("PATCH", "/api/agents/a1/tests/settings/save", `{"tries":"3","lead_use":""}`); w.Code != http.StatusOK {
		t.Fatalf("3 tries answered %d %s", w.Code, w.Body.String())
	}
	if s := loadAgentTestSettings(udb, "a1"); s.Tries != 3 || s.LeadUse != "" {
		t.Errorf("settings %+v", s)
	}
	if w := do("POST", "/api/agents/a1/tests/run", `{}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "63 turns") {
		t.Errorf("21 cases at 3 tries answered %d %s", w.Code, w.Body.String())
	}
	if runs := agentTestRuns(udb, "a1"); len(runs) != 0 {
		t.Errorf("settings were read as a run: %d", len(runs))
	}
}
