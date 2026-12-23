package orchestrate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/decide"
)

// checkinHarness runs a roundCheckins the way the loop does: StopRound at the
// top of a round, the round's calls through OnStep, and what the person and
// the diagnostics were shown.
type checkinHarness struct {
	rc    *roundCheckins
	shown []string
	diags []string
	asked int // progress-check calls
	round int
	notes []Message // the last thing a check-in said to the model
}

func newCheckinHarness(a AgentRecord, judge func(context.Context, string) (decide.Ruling, error)) *checkinHarness {
	h := &checkinHarness{}
	h.rc = newRoundCheckins(context.Background(), a, "Find out why the nightly build fails", "This turn")
	h.rc.show = func(s string) { h.shown = append(h.shown, s) }
	h.rc.diag = func(kind, detail string) { h.diags = append(h.diags, kind) }
	if judge != nil {
		h.rc.judge = func(ctx context.Context, state string) (decide.Ruling, error) {
			h.asked++
			return judge(ctx, state)
		}
	}
	return h
}

// run plays rounds until the check-ins stop the turn or n rounds have run.
// call makes round r's calls. It returns the round the turn stopped at, or 0.
func (h *checkinHarness) run(n int, call func(r int) ([]ToolCall, []ToolResult)) int {
	for i := 0; i < n; i++ {
		h.round++
		stop := h.rc.stop()
		// OnRoundStart runs after StopRound, every round.
		if n := h.rc.note(); len(n) > 0 {
			h.notes = n
		}
		if stop {
			return h.round
		}
		calls, results := call(h.round)
		errs := 0
		for _, r := range results {
			if r.IsError {
				errs++
			}
		}
		h.rc.record(StepInfo{Round: h.round, Content: fmt.Sprintf("round %d", h.round), ToolCalls: calls, ToolResults: results, ToolErrors: errs})
	}
	return 0
}

func readLog(r int) ([]ToolCall, []ToolResult) {
	return []ToolCall{{Name: "read_log", Args: map[string]any{"line": r}}}, []ToolResult{{Content: fmt.Sprintf("line %d: ok", r)}}
}

func sameCall(int) ([]ToolCall, []ToolResult) {
	return []ToolCall{{Name: "read_log", Args: map[string]any{"line": 1}}}, []ToolResult{{Content: "line 1: ok"}}
}

func failing(r int) ([]ToolCall, []ToolResult) {
	return []ToolCall{{Name: "fetch", Args: map[string]any{"url": fmt.Sprintf("u%d", r)}}}, []ToolResult{{Content: "connection refused", IsError: true}}
}

func onCourse(context.Context, string) (decide.Ruling, error) {
	return decide.Ruling{Answer: progressOnCourse, Reason: "reading new parts of the log"}, nil
}

// A turn whose calls keep finding new things gets another stretch at each
// check-in, says so to the model and the person, and runs to its ceiling.
func TestATurnMakingProgressGetsAnotherStretch(t *testing.T) {
	h := newCheckinHarness(AgentRecord{MaxWorkerRounds: 6, ExplorerHardCap: 15}, onCourse)
	stopped := h.run(40, readLog)
	// 6, then 6 more, then the 3 left to the ceiling of 15: stops at the
	// check after round 15.
	if stopped != 16 {
		t.Fatalf("stopped at round %d, want 16 (ceiling 15)", stopped)
	}
	if h.asked != 2 {
		t.Errorf("the progress check was asked %d times, want 2 (the ceiling check needs no reading)", h.asked)
	}
	if len(h.shown) != 3 || !strings.Contains(h.shown[0], "Checked at round 6: on course (reading new parts of the log), 6 more rounds") ||
		!strings.Contains(h.shown[1], "3 more rounds") || !strings.Contains(h.shown[2], "ceiling of 15") {
		t.Errorf("the person was shown %q", h.shown)
	}
	if !strings.Contains(h.rc.stopped, "ceiling") {
		t.Errorf("stopped for %q", h.rc.stopped)
	}
	if k := h.rc.cutKind(); k != "rounds" {
		t.Errorf("recorded as cut short for %q, want rounds", k)
	}
	note := h.notes
	if len(note) != 1 || !strings.Contains(note[0].Content, "no more rounds") {
		t.Errorf("the model was told %+v", note)
	}
	if !h.rc.stop() {
		t.Error("a stopped turn was granted another round")
	}
}

// A turn going round the same call, or failing at every new one, stops at
// its first check-in, without spending a progress-check call.
func TestATurnThatIsCirclingOrFailingStopsWithoutAProgressCheck(t *testing.T) {
	for name, call := range map[string]func(int) ([]ToolCall, []ToolResult){"circling": sameCall, "failing": failing} {
		h := newCheckinHarness(AgentRecord{MaxWorkerRounds: 6}, onCourse)
		if stopped := h.run(40, call); stopped != 7 {
			t.Errorf("%s: stopped at round %d, want 7", name, stopped)
		}
		if h.asked != 0 {
			t.Errorf("%s: the progress check was asked %d times", name, h.asked)
		}
		if len(h.diags) != 1 || h.diags[0] != "round-checkin-stuck" {
			t.Errorf("%s: diagnostics %v", name, h.diags)
		}
		if k := h.rc.cutKind(); k != "stuck" {
			t.Errorf("%s: recorded as cut short for %q, want stuck", name, k)
		}
	}
}

// The progress check's drifting and has-enough end the turn with its reason; an
// progress check that cannot answer leaves the mechanical reading to decide. Only
// drifting cuts the work short: has-enough ends a run whose work is done, so
// a scheduled run it ends is not flagged as maybe incomplete (ranOut).
func TestTheProgressCheckEndsADriftingTurn(t *testing.T) {
	cases := map[string]struct {
		answer  string
		err     error
		stopped int
		diag    string
		why     string
		cut     bool
		kind    string
	}{
		"drifting":  {answer: progressDrifting, stopped: 7, diag: "round-checkin-drifting", why: "drifting from what was asked: polishing the report", cut: true, kind: "drifting"},
		"enough":    {answer: progressEnough, stopped: 7, diag: "round-checkin-enough", why: "having enough to answer: polishing the report"},
		"no answer": {err: errors.New("worker down"), stopped: 0, diag: "round-checkin-unjudged"},
	}
	for name, c := range cases {
		h := newCheckinHarness(AgentRecord{MaxWorkerRounds: 6}, func(context.Context, string) (decide.Ruling, error) {
			return decide.Ruling{Answer: c.answer, Reason: "polishing the report"}, c.err
		})
		if stopped := h.run(12, readLog); stopped != c.stopped {
			t.Errorf("%s: stopped at round %d, want %d", name, stopped, c.stopped)
		}
		if len(h.diags) == 0 || h.diags[0] != c.diag {
			t.Errorf("%s: diagnostics %v, want %s first", name, h.diags, c.diag)
		}
		if h.rc.ranOut() != c.cut {
			t.Errorf("%s: counted as cut short: %v, want %v", name, h.rc.ranOut(), c.cut)
		}
		if k := h.rc.cutKind(); k != c.kind {
			t.Errorf("%s: recorded as cut short for %q, want %q", name, k, c.kind)
		}
		if c.why != "" {
			note := h.notes
			if len(note) != 1 || !strings.Contains(note[0].Content, c.why) {
				t.Errorf("%s: the model was told %+v", name, note)
			}
		}
	}
}

// A build plan's rounds are never taken back: no check-in until they are
// used, and the stretch after one counts from where the turn is.
func TestAPlansRoundsComeBeforeTheFirstCheckin(t *testing.T) {
	h := newCheckinHarness(AgentRecord{MaxWorkerRounds: 6}, onCourse)
	h.rc.floor = func() int { return 20 }
	h.run(20, readLog)
	if h.asked != 0 {
		t.Fatalf("checked inside the plan's rounds (%d times)", h.asked)
	}
	h.run(1, readLog) // round 21: the check, and another stretch
	if h.asked != 1 || h.rc.allowed != 26 {
		t.Errorf("after the plan: asked %d, allowed %d (want 1, 26)", h.asked, h.rc.allowed)
	}
	if stopped := h.run(5, readLog); stopped != 0 {
		t.Errorf("checked again at round %d, inside the new stretch", stopped)
	}
}

// What the progress check reads: the request fenced as data, and each call marked
// as a repeat or a failure, with what it returned.
func TestTheProgressCheckReadsTheRequestAndTheCalls(t *testing.T) {
	var state string
	h := newCheckinHarness(AgentRecord{MaxWorkerRounds: 6}, func(_ context.Context, s string) (decide.Ruling, error) {
		state = s
		return decide.Ruling{Answer: progressOnCourse}, nil
	})
	h.run(7, func(r int) ([]ToolCall, []ToolResult) {
		switch r {
		case 2:
			return sameCall(r)
		case 3:
			return failing(r)
		}
		return readLog(r)
	})
	for _, want := range []string{"Find out why the nightly build fails", "agent wrote: round 1",
		`read_log({"line":4})`, "returned: line 4: ok", "[repeat of an earlier call]", "[failed]"} {
		if !strings.Contains(state, want) {
			t.Errorf("the progress check does not see %q:\n%s", want, state)
		}
	}
}

func TestTheRoundCeiling(t *testing.T) {
	for _, c := range []struct {
		a    AgentRecord
		want int
	}{
		{AgentRecord{}, defaultRoundCeiling},
		{AgentRecord{ExplorerHardCap: 80}, 80},
		{AgentRecord{ExplorerHardCap: 9000}, maxRoundCeiling},
		{AgentRecord{MaxWorkerRounds: 45, ExplorerHardCap: 20}, 45},
	} {
		if got := resolveRoundCeiling(c.a); got != c.want {
			t.Errorf("%+v: ceiling %d, want %d", c.a, got, c.want)
		}
	}
}

// A run nobody watches gets its check-ins wired onto a loop that has hooks of
// its own: theirs still run, and the loop runs past one stretch while its
// calls keep finding new things, to its ceiling.
func TestAnUnwatchedRunIsCheckedNotCut(t *testing.T) {
	read := AgentToolDef{
		Tool: Tool{Name: "read_log", Description: "read", Caps: []Capability{CapRead}, Parameters: map[string]ToolParam{"line": {Type: "integer"}}},
		Handler: func(_ context.Context, args map[string]any) (string, error) {
			return fmt.Sprintf("line %v: ok", args["line"]), nil
		},
	}
	var turns []FakeTurn
	for i := 0; i < 30; i++ {
		turns = append(turns, FakeTurn{ToolCalls: []ToolCall{{ID: fmt.Sprint(i), Name: "read_log", Args: map[string]any{"line": i}}}})
	}
	turns = append(turns, FakeTurn{Content: "done", Repeat: true})
	rc := newRoundCheckins(context.Background(), AgentRecord{MaxWorkerRounds: 6, ExplorerHardCap: 18}, "read the log", "This run")
	rc.judge = onCourse
	ownStep, ownStart, ownStop := 0, 0, 0
	cfg := AgentLoopConfig{
		Tools:        []AgentToolDef{read},
		MaxRounds:    6,
		OnStep:       func(StepInfo) { ownStep++ },
		OnRoundStart: func() []Message { ownStart++; return nil },
		StopRound:    func() bool { ownStop++; return false },
	}
	rc.wire(&cfg)
	if cfg.MaxRounds != 18 || cfg.RoundStretch != 6 {
		t.Fatalf("wired MaxRounds %d stretch %d, want 18 and 6", cfg.MaxRounds, cfg.RoundStretch)
	}
	llm := &FakeLLM{Turns: turns}
	if _, _, err := (&AppCore{LLM: llm}).RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "read the log"}}, cfg); err != nil {
		t.Fatal(err)
	}
	if ownStep < 7 || ownStart < 7 || ownStop < 7 {
		t.Errorf("the loop's own hooks stopped running: step %d start %d stop %d", ownStep, ownStart, ownStop)
	}
	if rc.used <= 6 {
		t.Errorf("the run stopped at its first stretch (%d rounds)", rc.used)
	}
	if !rc.ranOut() || !strings.Contains(rc.stopped, "ceiling of 18") {
		t.Errorf("stopped %q, want the ceiling", rc.stopped)
	}
}
