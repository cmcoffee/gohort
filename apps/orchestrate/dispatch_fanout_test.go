package orchestrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// Depth is read off the dispatch chain, not a counter. The counter it replaced
// lived on chatTurn and was never copied into the sub-turn, so it reset at
// every hop and the cap was unreachable; it also incremented for the duration
// of a call, so N siblings in flight read as recursion depth N and call N+1
// failed "depth limit exceeded" at a true depth of 1.
func TestDispatchHopsComeFromTheChain(t *testing.T) {
	turn, _ := newRunGateTurn(t, dispatchAll)
	if got := turn.dispatchHops(); got != 0 {
		t.Fatalf("a turn nobody dispatched sits at depth %d, want 0", got)
	}

	turn.dispatchChain = []string{"a", "b"}
	if got := turn.dispatchHops(); got != 2 {
		t.Fatalf("hops = %d for a 2-agent chain, want 2", got)
	}
	if _, _, err := turn.agentsRunGate(map[string]any{"agent": "Comedian", "message": "hi"}); err != nil {
		t.Fatalf("a 2-agent chain is under the cap of %d and must be allowed: %v", maxDispatchDepth, err)
	}

	turn.dispatchChain = []string{"a", "b", "c"}
	_, _, err := turn.agentsRunGate(map[string]any{"agent": "Comedian", "message": "hi"})
	if err == nil {
		t.Fatal("a chain at maxDispatchDepth must refuse a further dispatch")
	}
	if !strings.Contains(err.Error(), "depth limit") {
		t.Fatalf("refusal should cite the depth limit; got: %v", err)
	}
}

// The per-turn cap is a read-modify-write over a plain map, and with sibling
// dispatches fanned out across a batch several callers reach it at once. Under
// the lock the ceiling is exact; without it the map races AND callers read the
// same pre-increment count and sail past the ceiling together.
func TestDispatchCapHoldsUnderConcurrency(t *testing.T) {
	turn, _ := newRunGateTurn(t, dispatchAll)
	const extra = 8
	attempts := maxTotalTargetDispatch + extra

	var mu sync.Mutex
	allowed := 0
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Distinct messages, so this exercises the THRASH ceiling rather
			// than the identical-call loop cap.
			if block := turn.dispatchCap("tid", "Target", fmt.Sprintf("brief %d", i)); block == "" {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()

	if allowed != maxTotalTargetDispatch {
		t.Fatalf("%d concurrent dispatches got past a ceiling of %d", allowed, maxTotalTargetDispatch)
	}
}

// Shipped default: one lane, so a batch of dispatches is the sequence it has
// always been. Nothing fans out until an operator raises the knob.
func TestAgentsBatchLaneOffByDefault(t *testing.T) {
	turn, target := newRunGateTurn(t, dispatchAll)
	lane := turn.agentsBatchLane(map[string]any{"action": "run", "agent": target.Name, "message": "hi"})
	if lane != "" {
		t.Fatalf("fan-out must be off by default; got lane %q", lane)
	}
}

// With the knob raised, the two spellings of ONE target have to land in the
// same lane. An agent can be dispatched by name or by id, and if those split
// the pair runs concurrently against a shared sub-session id — exactly the
// collision the lane exists to prevent.
func TestAgentsBatchLaneKeysOnResolvedTarget(t *testing.T) {
	turn, target := newRunGateTurn(t, dispatchAll)
	withFanoutLanes(t, turn, 4)

	byName := turn.agentsBatchLane(map[string]any{"action": "run", "agent": target.Name, "message": "hi"})
	byID := turn.agentsBatchLane(map[string]any{"action": "run", "agent": target.ID, "message": "hi"})
	if byName == "" || byName != byID {
		t.Fatalf("name and id of one target must share a lane; got %q vs %q", byName, byID)
	}

	// A target that resolves to nothing falls back to the shared serial lane:
	// wrong-but-serial costs latency, wrong-but-parallel corrupts a session.
	if lane := turn.agentsBatchLane(map[string]any{"action": "run", "agent": "no-such-agent", "message": "hi"}); lane != "" {
		t.Errorf("an unresolvable target must fall back to the serial lane; got %q", lane)
	}
	// Only run is laned apart; the read actions stay in the serial lane.
	if lane := turn.agentsBatchLane(map[string]any{"action": "list"}); lane != "" {
		t.Errorf("action=list must stay in the serial lane; got %q", lane)
	}
}

// The knob is a real ceiling on concurrency, not a lane per target: hashing
// into a fixed number of slots means a 20-target batch fans out to `lanes`
// goroutines, and a collision only ever serializes two targets that could have
// overlapped.
func TestAgentsBatchLaneBoundsLaneCount(t *testing.T) {
	turn, _ := newRunGateTurn(t, dispatchAll)
	const lanes = 3
	withFanoutLanes(t, turn, lanes)

	seen := map[string]bool{}
	for i := 0; i < 40; i++ {
		rec, err := saveAgent(turn.udb, AgentRecord{Name: fmt.Sprintf("Target%d", i), Owner: "u", OrchestratorPrompt: "p"})
		if err != nil {
			t.Fatalf("save target %d: %v", i, err)
		}
		lane := turn.agentsBatchLane(map[string]any{"action": "run", "agent": rec.ID, "message": "hi"})
		if lane == "" {
			t.Fatalf("target %d resolved but got no lane", i)
		}
		seen[lane] = true
	}
	if len(seen) > lanes {
		t.Fatalf("40 targets spread over %d lanes, want at most %d", len(seen), lanes)
	}
}

// withFanoutLanes points the tunables registry at this turn's store and sets
// the lane count for the duration of the test.
func withFanoutLanes(t *testing.T, turn *chatTurn, n int) {
	t.Helper()
	SetTunablesDB(turn.udb)
	turn.udb.Set(WebTable, "tune_dispatch_fanout_lanes", float64(n))
	InvalidateTunables()
	t.Cleanup(func() {
		SetTunablesDB(nil)
		InvalidateTunables()
	})
}

// The fleet catalog and the dispatch gate must agree about a stale allowlist.
// The catalog rescued an "only" list whose every target had been deleted —
// reading it as "all" rather than "nothing reachable" — and the gate resolved
// the mode raw. So the rescued agent was shown the whole fleet under
// "**DELEGATE FIRST**" and had every dispatch it then made refused with "not on
// this agent's dispatch allow list": steered into a call and punished for it,
// round after round.
//
// Dispatched at a TOP-LEVEL peer deliberately. The gate clears an agent's own
// sub-agents before it ever consults the mode, so a test aimed at an owned
// target passes whatever the mode says and proves nothing.
func TestStaleAllowlistHealsForCatalogAndGateAlike(t *testing.T) {
	turn, _ := newRunGateTurn(t, dispatchAll)
	fleetDB, fleetUser := turn.fleetView()
	peer, err := saveAgent(turn.udb, AgentRecord{Name: "Peer", Owner: "u", OrchestratorPrompt: "p"})
	if err != nil {
		t.Fatalf("save peer: %v", err)
	}

	// An allowlist naming only agents that no longer exist.
	turn.agent.DispatchMode = dispatchOnly
	turn.agent.AllowedDispatchTargets = []string{"deleted-agent-1", "deleted-agent-2"}

	// It may hand work to nobody: deleting the agents it was limited to does
	// not widen it to the fleet. Catalog and gate agree, on none.
	if got := turn.dispatchModeAfterSelfHeal(fleetDB, fleetUser); got != dispatchNone {
		t.Fatalf("a wholly-deleted allowlist resolved to %q, want %q", got, dispatchNone)
	}
	if _, _, err := turn.agentsRunGate(map[string]any{"agent": peer.Name, "message": "hi"}); err == nil {
		t.Fatal("a peer the dead list never named was reachable")
	}
	// And the owner is shown why: each dead target is listed as missing.
	missing := agentMissingRefs(turn.agent, turn.udb, "u", nil, nil)
	found := 0
	for _, m := range missing {
		if m.Kind == "agent" {
			found++
		}
	}
	if found != 2 {
		t.Errorf("the dead dispatch targets are not listed as missing: %+v", missing)
	}

	// A list naming a target that DOES exist is not stale and must not heal —
	// otherwise the rescue would quietly widen every allowlist to "all".
	turn.agent.AllowedDispatchTargets = []string{"deleted-agent-1", peer.ID}
	if got := turn.dispatchModeAfterSelfHeal(fleetDB, fleetUser); got != dispatchOnly {
		t.Fatalf("a partly-live allowlist resolved to %q; the rescue must fire only when nothing survives", got)
	}
	stranger, err := saveAgent(turn.udb, AgentRecord{Name: "Stranger", Owner: "u", OrchestratorPrompt: "p"})
	if err != nil {
		t.Fatalf("save stranger: %v", err)
	}
	if _, _, err := turn.agentsRunGate(map[string]any{"agent": stranger.Name, "message": "hi"}); err == nil {
		t.Fatal("a live allowlist must still refuse a target it does not name")
	}
}

// fanFixture is a fan-out of items from Clerk to Scout, built without the
// gate, for the tests of how the items run.
func fanFixture(t *testing.T, items ...string) (*fanOut, *chatTurn) {
	t.Helper()
	df, turn, _ := inlineRun(t, FakeTurn{Content: "Found it.", Repeat: true})
	_ = df
	saved := RootDB
	RootDB = df.udb
	t.Cleanup(func() { RootDB = saved })
	scout, _ := findAgentByNameOrID(df.udb, "u", "Scout")
	fo := &fanOut{t: turn, args: map[string]any{"agent": "Scout"}, target: scout, brief: "Check {item}.", items: items,
		results: make([]fanResult, len(items)), started: time.Now(), id: "f1", atOnce: 2, label: "Fan-out to Scout: Check {item}."}
	return fo, turn
}

// Items run at most atOnce at a time, each with its own message; one that
// fails is kept as failed and the rest still run; each is filed in the run
// ledger as the caller's run named after the fan-out; and the combined answer
// is in item order whatever order they finished in.
func TestAFanOutRunsEachItemAFewAtATime(t *testing.T) {
	fo, turn := fanFixture(t, "alpha", "beta", "gamma", "delta", "epsilon")
	var mu sync.Mutex
	running, most := 0, 0
	var sent []string
	var reports []string
	fo.run(context.Background(), func(line string) {
		mu.Lock()
		reports = append(reports, line)
		mu.Unlock()
	}, func(i int, msg string) (string, error) {
		mu.Lock()
		running++
		most = max(most, running)
		sent = append(sent, msg)
		mu.Unlock()
		time.Sleep(time.Duration(5-i) * 5 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		if i == 2 {
			return "", errors.New("gamma timed out")
		}
		if i == 3 {
			return "  ", nil // ended saying nothing
		}
		return "answer " + fo.items[i], nil
	})
	if most != 2 || len(sent) != 5 {
		t.Fatalf("%d ran at once (want 2), %d sent", most, len(sent))
	}
	for _, it := range fo.items {
		if !slices.Contains(sent, "Check "+it+".") {
			t.Errorf("no item was sent %q: %q", "Check "+it+".", sent)
		}
	}
	if last := reports[len(reports)-1]; !strings.HasPrefix(last, "5 of 5 done - 1 failed - ") || !strings.HasPrefix(reports[0], "0 of 5 done - ") {
		t.Errorf("progress said %q", reports)
	}
	out := fo.answer()
	if !strings.HasPrefix(out, "Fan-out to Scout: 5 items, 3 answered, 1 failed, 1 with no answer.\n") ||
		!strings.Contains(out, "## Item 3: gamma\nFailed: gamma timed out\n") ||
		!strings.Contains(out, "## Item 4: delta\nNo answer: it ended without replying.\n") ||
		strings.Index(out, "answer alpha") > strings.Index(out, "answer beta") || strings.Index(out, "answer beta") > strings.Index(out, "answer epsilon") {
		t.Errorf("the answer reads:\n%s", out)
	}
	runs := ListRuns(RootDB, "u", RunFilter{Task: fo.label}.AboutAgent(turn.agent.ID, ""))
	if len(runs) != 5 {
		t.Fatalf("%d ledger runs for the fan-out, want 5", len(runs))
	}
	failed := 0
	for _, r := range runs {
		if r.Trigger != "fan_out" || r.Agent != turn.agent.Name || !strings.HasPrefix(r.Brief, "Check ") {
			t.Errorf("a run was filed as %+v", r)
		}
		if r.Status == RunFailed {
			failed++
		}
	}
	if failed != 1 {
		t.Errorf("%d failed runs filed, want 1", failed)
	}
}

// Stopped, a fan-out starts no further item; those left are reported as not
// run, and an answer past its share is trimmed with the run that holds it.
func TestAStoppedFanOutSaysWhatItDidNotRun(t *testing.T) {
	fo, _ := fanFixture(t, "alpha", "beta", "gamma", "delta")
	fo.atOnce = 1
	ctx, cancel := context.WithCancel(context.Background())
	long := strings.Repeat("x", fanOutAnswerRoom)
	fo.run(ctx, func(string) {}, func(i int, msg string) (string, error) {
		if i == 1 {
			cancel()
		}
		return long, nil
	})
	out := fo.answer()
	if !strings.HasPrefix(out, "Fan-out to Scout: 4 items, 2 answered, 0 failed, 2 not run (stopped first).\n") ||
		strings.Count(out, "Not run: the fan-out was stopped before it started.") != 2 {
		t.Errorf("the answer reads:\n%.600s", out)
	}
	if n := strings.Count(out, "(Trimmed to fit: the whole answer is run "); n != 2 || len(out) > fanOutAnswerRoom+2000 {
		t.Errorf("%d answers trimmed, %d chars in all", n, len(out))
	}
	if fo.results[0].runID == "" || !strings.Contains(out, fo.results[0].runID) {
		t.Errorf("a trimmed answer does not name its run %q", fo.results[0].runID)
	}
}

// What each item is sent: the brief with {item} filled, the item after a
// brief without one, the item alone with no brief.
func TestAFanOutItemsMessage(t *testing.T) {
	fo := &fanOut{items: []string{"a.example"}}
	for brief, want := range map[string]string{"Check {item} and {item}.": "Check a.example and a.example.", "Check it.": "Check it.\n\nItem: a.example", "": "a.example"} {
		fo.brief = brief
		if got := fo.message(0); got != want {
			t.Errorf("brief %q sent %q, want %q", brief, got, want)
		}
	}
}

// A fan_out the agent cannot run is refused before anything starts: an item
// starting one of its own, a pipeline, no items, more than the most, an agent
// it cannot reach. at_once can lower the setting, never raise it.
func TestAFanOutIsRefusedWhenItCannotRun(t *testing.T) {
	_, turn, _ := inlineRun(t, FakeTurn{Content: "Found it.", Repeat: true})
	most := TuneInt("tune_fan_out_max_items")
	tooMany := make([]any, most+1)
	for i := range tooMany {
		tooMany[i] = "x"
	}
	cases := map[string]struct {
		args map[string]any
		want string
	}{
		"pipeline":  {map[string]any{"pipeline": "p", "items": []any{"a"}}, "agent only"},
		"no items":  {map[string]any{"agent": "Scout"}, "items is required"},
		"too many":  {map[string]any{"agent": "Scout", "items": tooMany}, "Nothing was run"},
		"no agent":  {map[string]any{"agent": "Nobody", "items": []any{"a"}}, "not found"},
		"no target": {map[string]any{"items": []any{"a"}}, "action=fan_out"},
	}
	for name, c := range cases {
		if _, err := turn.newFanOut(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	nested := &chatTurn{app: turn.app, user: "u", udb: turn.udb, agent: turn.agent, ctx: withFanItem(turn.ctx)}
	if _, err := nested.newFanOut(map[string]any{"agent": "Scout", "items": []any{"a"}}); err == nil || !strings.Contains(err.Error(), "cannot start another") {
		t.Errorf("an item started a fan-out: %v", err)
	}
	fo, err := turn.newFanOut(map[string]any{"agent": "Scout", "items": []any{"a"}, "at_once": float64(99), "message": "Check {item}.\nMore."})
	if err != nil || fo.atOnce != TuneInt("tune_fan_out_at_once") || fo.label != "Fan-out to Scout: Check {item}." {
		t.Fatalf("%+v %v", fo, err)
	}
	if fo, _ := turn.newFanOut(map[string]any{"agent": "Scout", "items": []any{"a"}, "at_once": float64(1)}); fo.atOnce != 1 {
		t.Errorf("at_once 1 ran %d at once", fo.atOnce)
	}
}

// End to end through the agents tool: each item is a fresh run of the agent
// in a thread of its own, removed once it has answered; the answers come back
// together and fenced; an item's run cannot fan out again; and a fan-out
// counts once toward the per-turn hand-off cap however many items it has.
func TestAFanOutRunsThroughTheAgentsTool(t *testing.T) {
	df, turn, buf := inlineRun(t, FakeTurn{Content: "Found it.", Repeat: true})
	saved := RootDB
	RootDB = df.udb
	t.Cleanup(func() { RootDB = saved })
	items := []any{}
	for i := 0; i < maxTotalTargetDispatch+1; i++ {
		items = append(items, fmt.Sprintf("site-%d", i))
	}
	h := turn.agentsHandler(true, false)
	out, err := h(turn.ctx, map[string]any{"action": "fan_out", "agent": "Scout", "message": "Is {item} up?", "items": items[:3]})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Fan-out to Scout: 3 items, 3 answered, 0 failed.") || strings.Count(out, "Found it.") != 3 || !strings.Contains(out, agentResultFence("Scout")) {
		t.Errorf("the answer reads:\n%s", out)
	}
	asked := map[string]bool{}
	for i := 0; i < df.llm.Calls(); i++ {
		for j := 0; j < 3; j++ {
			if strings.Contains(df.llm.Prompt(i), fmt.Sprintf("Is site-%d up?", j)) {
				asked[fmt.Sprint(j)] = true
				if strings.Contains(df.llm.Prompt(i), fmt.Sprintf("Is site-%d up?", (j+1)%3)) {
					t.Errorf("one run was shown another item:\n%s", df.llm.Prompt(i))
				}
			}
		}
	}
	if len(asked) != 3 {
		t.Errorf("items asked: %v", asked)
	}
	scout, _ := findAgentByNameOrID(df.udb, "u", "Scout")
	for _, k := range df.udb.Keys(sessionTable(scout.ID)) {
		if strings.Contains(k, "~fan-") {
			t.Errorf("an item's thread was left behind: %s", k)
		}
	}
	// More than fanOutAskAbove items in a watched chat asks once first. Told
	// no, nothing runs; told yes, every item runs, past the per-turn cap of
	// hand-offs to one target, in one call.
	big := map[string]any{"action": "fan_out", "agent": "Scout", "message": "Is {item} up?", "items": items, "await": true}
	before := df.llm.Calls()
	go answerFanAsk("u", false)
	if _, err := h(turn.ctx, big); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("did not allow %d runs", len(items))) || df.llm.Calls() != before {
		t.Errorf("a fan-out told no: %v, %d model calls", err, df.llm.Calls()-before)
	}
	if !strings.Contains(buf.String(), fmt.Sprintf("Let Clerk run Scout %d times, once for each item?", len(items))) {
		t.Errorf("the question was not asked:\n%.2000s", buf.String())
	}
	go answerFanAsk("u", true)
	if out, err := h(turn.ctx, big); err != nil || !strings.Contains(out, fmt.Sprintf("%d answered, 0 failed", len(items))) {
		t.Errorf("a fan-out past the hand-off cap: %v\n%.300s", err, out)
	}
	// Ten or fewer are not asked about.
	few := map[string]any{"action": "fan_out", "agent": "Scout", "message": "Is {item} up?", "items": items[:fanOutAskAbove], "await": true}
	if out, err := h(turn.ctx, few); err != nil || !strings.Contains(out, fmt.Sprintf("%d answered", fanOutAskAbove)) {
		t.Errorf("a fan-out of %d: %v", fanOutAskAbove, err)
	}
}

// answerFanAsk answers the first card parked for user, as soon as it is.
func answerFanAsk(user string, allow bool) {
	for i := 0; i < 2000; i++ {
		answered := false
		toolConfirms.Range(func(k, v any) bool {
			if p := v.(*pendingToolConfirm); p.user == user {
				toolConfirms.Delete(k)
				p.ch <- allow
				answered = true
				return false
			}
			return true
		})
		if answered {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// A target that would wait on the owner is refused whole, before anything
// runs, rather than queued once per item: one the user set to Ask, and one
// this agent needs approval to reach with nobody watching to give it. A
// watched chat is asked for that approval once, for every item.
func TestAFanOutThatWouldWaitOnTheOwnerIsRefused(t *testing.T) {
	df, turn, _ := inlineRun(t, FakeTurn{Content: "Found it.", Repeat: true})
	saved := RootDB
	RootDB = df.udb
	t.Cleanup(func() { RootDB = saved })
	args := map[string]any{"agent": "Scout", "items": []any{"a", "b"}}
	slim := turn.agent
	slim.AllowedTools = []string{"web_search"}
	narrowed := &chatTurn{app: turn.app, user: "u", udb: turn.udb, agent: slim, ctx: turn.ctx}
	fo, err := narrowed.newFanOut(args)
	if err != nil {
		t.Fatal(err)
	}
	if err := fo.check(); err == nil || !strings.Contains(err.Error(), "nobody is here to give it") {
		t.Errorf("unattended and not approved: %v", err)
	}
	if df.llm.Calls() != 0 {
		t.Errorf("%d model calls for fan-outs that were refused", df.llm.Calls())
	}
	watched := &chatTurn{app: turn.app, user: "u", udb: turn.udb, agent: slim, ctx: turn.ctx, sse: turn.sse}
	fo, _ = watched.newFanOut(args)
	go answerFanAsk("u", false)
	if err := fo.check(); err == nil || !strings.Contains(err.Error(), "not run") {
		t.Errorf("a watched chat that said no to the hand-off: %v", err)
	}
	scout, _ := findAgentByNameOrID(df.udb, "u", "Scout")
	SetDelegationPolicy(RootDB, "u", turn.agent.ID, scout.ID, PolicyAsk)
	fo, err = turn.newFanOut(args)
	if err != nil {
		t.Fatal(err)
	}
	if err := fo.check(); err == nil || !strings.Contains(err.Error(), "set \"Scout\" to Ask") {
		t.Errorf("a target set to Ask: %v", err)
	}
}

// Handed off (await false), the items run after the turn, through the
// detached run path, each in its own thread that is removed after; progress
// goes on the job and the answers come back together.
func TestAHandedOffFanOutRunsInTheBackground(t *testing.T) {
	df, turn, _ := inlineRun(t, FakeTurn{Content: "Found it.", Repeat: true})
	saved := RootDB
	RootDB = df.udb
	t.Cleanup(func() { RootDB = saved })
	fo, err := turn.newFanOut(map[string]any{"agent": "Scout", "message": "Is {item} up?", "items": []any{"a.example", "b.example"}})
	if err != nil {
		t.Fatal(err)
	}
	out := fo.runDetached(&ToolSession{Username: "u", DB: df.udb})
	if !strings.Contains(out, "Fan-out to Scout: 2 items, 2 answered, 0 failed.") || strings.Count(out, "Found it.") != 2 {
		t.Errorf("the answer reads:\n%s", out)
	}
	for i := 0; i < df.llm.Calls(); i++ {
		if p := df.llm.Prompt(i); strings.Contains(p, "Is a.example up?") && strings.Contains(p, "Is b.example up?") {
			t.Errorf("one run was shown both items:\n%s", p)
		}
	}
	scout, _ := findAgentByNameOrID(df.udb, "u", "Scout")
	for _, k := range df.udb.Keys(sessionTable(scout.ID)) {
		if strings.Contains(k, "~fan-") {
			t.Errorf("an item's thread was left behind: %s", k)
		}
	}
	pol := turn.agentsDispatchPolicy(true)
	sess := &ToolSession{Username: "u"}
	if !pol.Always(map[string]any{"action": "fan_out", "await": false}, sess) || pol.Always(map[string]any{"action": "fan_out"}, sess) {
		t.Error("a fan-out with await false is not handed off, or one without it is")
	}
	if l := pol.Label(map[string]any{"action": "fan_out", "agent": "Scout", "items": []any{"a", "b"}}); l != "agents fan out: Scout, 2 items" {
		t.Errorf("the job is labelled %q", l)
	}
}
