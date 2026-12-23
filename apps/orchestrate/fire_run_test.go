package orchestrate

// A recurring fire end to end, against the scripted model: the gates, the
// pre-armed successor, the prompt, the loop, the card on the thread, the run
// in the ledger and the idle-clock renewal. Before these, nothing ran a fire
// past its gates, and the fire's wiring was pinned by reading its source.

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// fireFixture is one recurring task on a fresh store, its agent and its
// thread, with the scripted model in place of the app's.
type fireFixture struct {
	t     *testing.T
	udb   Database
	agent AgentRecord
	llm   *FakeLLM
	p     orchUpdatePayload
}

func newFireFixture(t *testing.T, turns ...FakeTurn) *fireFixture {
	t.Helper()
	root := depStores(t, "u")
	saved := RootDB
	RootDB = root
	t.Cleanup(func() { RootDB = saved })
	PreInitScheduler()

	ff := &fireFixture{t: t, udb: UserDB(root, "u"), llm: &FakeLLM{Turns: turns}}
	orchRef.LLM = ff.llm
	a, err := saveAgent(ff.udb, AgentRecord{Name: "Herald", Owner: "u", OrchestratorPrompt: "You post the morning summary."})
	if err != nil {
		t.Fatal(err)
	}
	ff.agent = a
	ff.p = orchUpdatePayload{
		Username: "u", AgentID: a.ID, SessionID: "s-fire-" + UUIDv4(),
		Name: "Morning summary", Prompt: "Post the morning summary.", IntervalSeconds: 3600,
		// Every task is stamped at creation; it is half of the task's identity
		// (recurringTaskUID), which is what its notes are kept under.
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	// The scheduler's store outlives the test (PreInitScheduler is
	// first-writer-wins across the package): leave the queue as found.
	t.Cleanup(func() {
		for _, task := range ff.queued() {
			UnscheduleTask(task.ID)
		}
	})
	return ff
}

// queued is every scheduled occurrence of this fixture's task.
func (ff *fireFixture) queued() []ScheduledTask {
	var out []ScheduledTask
	for _, task := range ListScheduledTasks(OrchestrateScheduledUpdateKind) {
		var p orchUpdatePayload
		if json.Unmarshal(task.Payload, &p) == nil && p.SessionID == ff.p.SessionID {
			out = append(out, task)
		}
	}
	return out
}

// successor is the one armed next occurrence, decoded.
func (ff *fireFixture) successor() (orchUpdatePayload, bool) {
	q := ff.queued()
	if len(q) != 1 {
		return orchUpdatePayload{}, false
	}
	var p orchUpdatePayload
	json.Unmarshal(q[0].Payload, &p)
	return p, true
}

func (ff *fireFixture) fire(reArm bool) {
	ff.t.Helper()
	if err := fireOrchestrateUpdate(ff.t.Context(), ff.p, reArm); err != nil {
		ff.t.Fatalf("the fire did not run: %v", err)
	}
}

// cards are the assistant messages in the agent's cortex, where a recurring
// fire reports (console_surface.go).
func (ff *fireFixture) cards() []ChatMessage {
	s, _ := loadChatSession(ff.udb, ff.agent.ID, cortexSessionID(ff.agent.ID))
	var out []ChatMessage
	for _, m := range s.Messages {
		if m.Role == "assistant" {
			out = append(out, m)
		}
	}
	return out
}

// run is the fire's one row in the ledger, in full: a listing leaves out the
// steps and the raw reply, which are kept beside the row.
func (ff *fireFixture) run() RunRecord {
	ff.t.Helper()
	runs := ListRuns(RootDB, "u", RunFilter{Task: ff.p.Name})
	if len(runs) != 1 {
		ff.t.Fatalf("want one run of %q in the ledger, have %d", ff.p.Name, len(runs))
	}
	full, ok := GetRun(RootDB, "u", runs[0].ID)
	if !ok {
		ff.t.Fatalf("run %s is listed but cannot be read", runs[0].ID)
	}
	return full
}

// request is the request a fire handed the model, found among the calls from
// the from'th on by its framing: the judges call the same model, so a call's
// position says nothing about whose it is.
func (ff *fireFixture) request(from int, framing string) string {
	for i := from; i < ff.llm.Calls(); i++ {
		msgs := ff.llm.Sent(i)
		for j := len(msgs) - 1; j >= 0; j-- {
			if msgs[j].Role == "user" && strings.Contains(msgs[j].Content, framing) {
				return msgs[j].Content
			}
		}
	}
	return ""
}

func noteCall(text string) FakeTurn {
	return FakeTurn{ToolCalls: []ToolCall{{ID: "c1", Name: "update_notes", Args: map[string]any{"text": text}}}}
}

func TestARecurringFireRunsEndToEnd(t *testing.T) {
	const reply = "Posted the morning summary: three items."
	ff := newFireFixture(t, noteCall("Item two is still waiting on the vendor."), FakeTurn{Content: reply, Repeat: true})
	ff.fire(true)

	// The request the model was given is the fire's framing around the task.
	if got := ff.request(0, "[SCHEDULED UPDATE: fire 1"); got == "" || !strings.Contains(got, ff.p.Prompt) {
		t.Errorf("the model was not handed the fire's request:\n%s", got)
	}

	cards := ff.cards()
	if len(cards) != 1 {
		t.Fatalf("want the fire's one report card on the thread, have %d", len(cards))
	}
	c := cards[0]
	if c.Content != reply || c.ReportFrom != ff.p.Name || c.ReportKind != cortexKindScheduled {
		t.Errorf("the card is not the fire's report: %+v", c)
	}
	if !strings.Contains(c.ReportDetail, "fire 1") || len(c.ToolCalls) == 0 || c.ToolCalls[0].Name != "update_notes" {
		t.Errorf("the card does not say which fire it was or what it did: detail=%q calls=%+v", c.ReportDetail, c.ToolCalls)
	}

	run := ff.run()
	if run.Status != RunOK || run.Trigger != "schedule" || run.Brief != ff.p.Prompt || len(run.Steps) == 0 {
		t.Errorf("the ledger row does not record the fire: %+v", run)
	}

	// The successor was armed before the fire ran, and the productive fire
	// renewed its idle clock.
	next, ok := ff.successor()
	if !ok {
		t.Fatalf("want exactly one armed successor, have %d", len(ff.queued()))
	}
	if next.FireCount != 1 || next.LastActive == "" {
		t.Errorf("the successor is not the next fire with a renewed idle clock: fire=%d last_active=%q", next.FireCount, next.LastActive)
	}

	// Reported into the cortex, and not into the session it was made in.
	if s, _ := loadChatSession(ff.udb, ff.agent.ID, ff.p.SessionID); len(s.Messages) != 0 {
		t.Errorf("the fire also wrote into the session it was made in: %d message(s)", len(s.Messages))
	}
}

// What one fire leaves in its notes is in the next fire's request.
func TestAFireReadsWhatTheLastOneLeft(t *testing.T) {
	const note = "Item two is still waiting on the vendor."
	ff := newFireFixture(t, noteCall(note), FakeTurn{Content: "Posted.", Repeat: true})
	ff.fire(true)
	next, ok := ff.successor()
	if !ok {
		t.Fatal("no armed successor to fire")
	}
	ff.p = next
	calls := ff.llm.Calls()
	ff.fire(true)
	if got := ff.request(calls, "[SCHEDULED UPDATE: fire 2"); got == "" || !strings.Contains(got, note) {
		t.Errorf("the second fire was not handed the first one's note:\n%s", got)
	}
}

// Run now fires once and leaves the schedule as it was: nothing armed, and
// the ledger says it was a manual run.
func TestARunNowFiresOnceAndArmsNothing(t *testing.T) {
	ff := newFireFixture(t, noteCall("checked"), FakeTurn{Content: "Posted.", Repeat: true})
	ff.fire(false)
	if q := ff.queued(); len(q) != 0 {
		t.Errorf("a Run now armed %d occurrence(s)", len(q))
	}
	if run := ff.run(); run.Trigger != "manual" || run.Status != RunOK {
		t.Errorf("the ledger row is not a manual run: %+v", run)
	}
	if len(ff.cards()) != 1 {
		t.Error("a Run now still posts its report")
	}
}

// A fire that only narrates what it is about to do posts nothing, says so on
// the thread's trail, and leaves the successor's idle clock alone.
func TestAFireThatOnlyNarratesPostsNothing(t *testing.T) {
	ff := newFireFixture(t, FakeTurn{Content: "Starting the cycle now. Let me check the feed.", Repeat: true})
	ff.fire(true)
	if n := len(ff.cards()); n != 0 {
		t.Errorf("a preamble-only fire posted %d card(s)", n)
	}
	if run := ff.run(); run.Status != RunOK || !strings.Contains(run.Summary, "preamble only") {
		t.Errorf("the ledger row does not say the fire was suppressed: %+v", run)
	}
	if diagsOf(RootDB, "u", ff.agent.ID, ff.p.SessionID, "recurring-fire-suppressed") != 1 {
		t.Error("the suppression left no breadcrumb on the thread")
	}
	if next, ok := ff.successor(); !ok || next.LastActive != "" {
		t.Errorf("an unproductive fire should leave the armed successor's idle clock alone: %+v %v", next, ok)
	}
}

// A fire whose model fails is recorded as failed, posts nothing, and keeps the
// chain: the successor was armed before the loop ran.
func TestAFireWhoseModelFailsIsRecordedAsFailed(t *testing.T) {
	ff := newFireFixture(t, FakeTurn{Err: errors.New("model unavailable"), Repeat: true})
	ff.fire(true)
	if n := len(ff.cards()); n != 0 {
		t.Errorf("a failed fire posted %d card(s)", n)
	}
	if run := ff.run(); run.Status != RunFailed || !strings.Contains(run.Err, "model unavailable") {
		t.Errorf("the ledger row does not record the failure: %+v", run)
	}
	if diagsOf(RootDB, "u", ff.agent.ID, ff.p.SessionID, "recurring-fire-failed") != 1 {
		t.Error("the failure left no breadcrumb on the thread")
	}
	if _, ok := ff.successor(); !ok {
		t.Error("a failed fire lost the chain")
	}
}

// A fire a guardrail stops carries the streak onto the armed next occurrence,
// naming the rule, so the Scheduler can say the task keeps being stopped; the
// first fire that completes clears it.
func TestAGuardrailStopIsCarriedToTheNextFire(t *testing.T) {
	ff := newFireFixture(t)
	ff.p.GuardrailStreak, ff.p.GuardrailRule = 1, "Always verify first."
	fr := &fireRun{p: ff.p, reArm: true, udb: ff.udb}
	fr.preArm()
	if fr.armedID == "" {
		t.Fatal("no next fire was armed")
	}
	fr.noteGuardrailStop("Always verify first.")
	next, ok := ff.successor()
	if !ok || next.GuardrailStreak != 2 || next.GuardrailRule != "Always verify first." {
		t.Fatalf("the next fire carries streak %d, rule %q; want 2 and the rule", next.GuardrailStreak, next.GuardrailRule)
	}

	// The next one completes: the streak is gone.
	fr2 := &fireRun{p: next, reArm: true, udb: ff.udb, armedID: ff.queued()[0].ID, armed: next}
	fr2.renewArmed()
	if again, _ := ff.successor(); again.GuardrailStreak != 0 || again.GuardrailRule != "" {
		t.Errorf("a completed fire left the streak at %d (%q)", again.GuardrailStreak, again.GuardrailRule)
	}
}

// The stopped-fire path records the stop: without the call there, a task the
// same rule cuts short every time never shows as needing attention.
func TestAStoppedFireRecordsItsGuardrailStop(t *testing.T) {
	src := readFile(t, "scheduled_updates.go")
	i := strings.Index(src, `fmt.Sprintf("Stopped by guardrail %s.", named)`)
	if i < 0 {
		t.Fatal("the stopped-fire path is gone; this test's premise needs rechecking")
	}
	if !strings.Contains(src[i:i+300], "fr.noteGuardrailStop(rules[0])") {
		t.Error("a fire a guardrail stopped no longer records the stop")
	}
}

// A recurring task's Scheduler row names the task its runs are filed under,
// which its title (the prompt's first line) is not, so its badge finds them.
func TestARecurringRowNamesItsLedgerTask(t *testing.T) {
	ff := newFireFixture(t)
	fr := &fireRun{p: ff.p, reArm: true, udb: ff.udb}
	fr.preArm()
	rows := consoleRecurringRows("u", ff.agent.ID)
	if len(rows) != 1 || rows[0].TaskName != recurringName(ff.p) {
		t.Fatalf("rows %+v; want one naming task %q", rows, recurringName(ff.p))
	}
}

// A guardrail that blocked one of a fire's actions did not stop the fire: the
// rest ran, and the fire is reported (its session, the Cortex) and recorded
// for attention with the rule named. One that stopped the answer itself is
// still recorded as stopped, and nothing is posted from it.
func TestAPartlyBlockedFireIsStillReported(t *testing.T) {
	ff := newFireFixture(t)
	trace := []PersistedToolCall{{Name: "moltbook", Args: map[string]any{"action": "reply_to_comment"}}}
	partly := &fireRun{p: ff.p, udb: ff.udb, agent: ff.agent, agentLabel: ff.agent.Name, toolTrace: trace,
		resp:    &Response{Content: "Replied to two comments; one reply was held back."},
		subTurn: &chatTurn{guardrailRulesHit: []string{"Never double-post."}, guardrailBlocks: 1}}
	if !partly.reportable() {
		t.Fatal("a fire a guardrail only partly blocked was not reported")
	}
	if len(partly.partlyBlocked) != 1 {
		t.Fatalf("the partly blocked fire does not carry its rule: %v", partly.partlyBlocked)
	}
	status, summary := scheduledOutcome{reply: partly.reply, partly: partly.partlyBlocked}.resolve()
	if status != RunAttention || !strings.HasPrefix(summary, `Partly blocked by guardrail "Never double-post."`) {
		t.Errorf("recorded as %s: %q", status, summary)
	}

	stopped := &fireRun{p: ff.p, udb: ff.udb, agent: ff.agent, agentLabel: ff.agent.Name, toolTrace: trace,
		resp:    &Response{Content: "I can't help with that."},
		subTurn: &chatTurn{guardrailRulesHit: []string{"Never double-post."}, guardrailStopped: true}}
	if stopped.reportable() {
		t.Error("a fire whose reply a guardrail stopped was reported")
	}
	escalated := &fireRun{p: ff.p, udb: ff.udb, agent: ff.agent, agentLabel: ff.agent.Name, toolTrace: trace,
		resp:    &Response{Content: "x"},
		subTurn: &chatTurn{guardrailRulesHit: []string{"Never double-post."}, guardrailBlocks: guardBlockEscalateAt}}
	if escalated.reportable() {
		t.Error("a fire the guardrails ended was reported")
	}
}

// Only a block on the request or the reply stops a turn's answer; a block on
// one action does not.
func TestOnlyAnInputOrOutputBlockStopsTheTurn(t *testing.T) {
	src := readFile(t, "guardrail_enforce.go")
	if !strings.Contains(src, "if hookPoint != guardHookPreAction {\n\t\t\tt.guardrailStopped = true") {
		t.Error("a block outside pre_action no longer marks the turn stopped")
	}
	if !strings.Contains(readFile(t, "guardrail_input.go"), "t.guardrailStopped = true") {
		t.Error("a refused request no longer marks the turn stopped")
	}
}

// A recurring task's fire is shown what its earlier fires changed outside
// gohort (doneListNote), from the run ledger.
func TestARecurringFireIsShownWhatItAlreadyDid(t *testing.T) {
	ff := newFireFixture(t, FakeTurn{Content: "Nothing new.", Repeat: true})
	RecordRun(RootDB, RunRecord{Owner: "u", Agent: ff.agent.Name, Task: recurringName(ff.p), Trigger: "schedule", Status: RunOK,
		Started: time.Now().Add(-time.Hour), Steps: []RunStep{{Name: "forum", Args: `{"action":"reply","parent_id":"c7"}`, Acted: true}}}.AboutAgent(ff.agent.ID))
	ff.fire(true)
	if ff.llm.Calls() == 0 || !strings.Contains(ff.llm.Prompt(0), "forum reply (parent_id=c7)") {
		t.Errorf("the fire was not shown what it already did:\n%s", ff.llm.Prompt(0))
	}
}
