package orchestrate

import (
	"context"
	"fmt"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// gateKey is a stored credential for one test, removed after it.
func gateKey(t *testing.T, name, secret string) {
	t.Helper()
	if AuthDB == nil {
		store := &DBase{Store: kvlite.MemStore()}
		AuthDB = func() Database { return store }
		t.Cleanup(func() { AuthDB = nil })
	}
	if err := Secure().Save(SecureCredential{Name: name, Type: SecureCredBearer, BaseURL: "https://gate.test"}, secret); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { Secure().Delete(name) })
}

// A consult never carries a stored key or a secret-shaped line to the lead,
// whether it came in the conversation or the evidence the worker pasted.
func TestALeadCallCarriesNoStoredKeyAndNoSecretLine(t *testing.T) {
	gateKey(t, "gate_payments", "gk_live_9a8b7c6d5e4f3a2b")
	T, _, user := newTestOrchestrate(t)
	fake := &FakeLLM{Turns: []FakeTurn{{Content: "Use the v2 endpoint."}}}
	T.LLM, T.LeadLLM = fake, fake
	turn := &chatTurn{app: T, ctx: context.Background(), user: user, agent: AgentRecord{ID: "a1"},
		session: &ChatSession{Messages: []ChatMessage{{Role: "user", Content: "My key is gk_live_9a8b7c6d5e4f3a2b, why does it fail?"}}}}
	if _, err := turn.consult("Why the 401?", "Request headers:\nAuthorization: Bearer abcdefghijklmnopqrstuvwxyz0123456789\nBody: {}"); err != nil {
		t.Fatal(err)
	}
	sent := ""
	for _, m := range fake.Sent(0) {
		sent += m.Content
	}
	if strings.Contains(sent, "gk_live_9a8b7c6d5e4f3a2b") || strings.Contains(sent, "abcdefghijklmnopqrstuvwxyz0123456789") {
		t.Errorf("a secret reached the lead:\n%s", sent)
	}
	if !strings.Contains(sent, "[credential: gate_payments]") || !strings.Contains(sent, "Why the 401?") {
		t.Errorf("the key must be named in its place and the question kept:\n%s", sent)
	}
}

// What a tool read from the person's own computer reaches the reviewer as kept
// local; that the call ran, and the rest of the turn, still reach it.
func TestTheReviewerIsNotShownWhatTheDesktopRead(t *testing.T) {
	T, _, user := newTestOrchestrate(t)
	fake := &FakeLLM{Turns: []FakeTurn{{Content: `{"verdict":"APPROVE"}`}}}
	T.LLM, T.LeadLLM = fake, fake
	turn := &chatTurn{app: T, ctx: context.Background(), user: user, agent: AgentRecord{ID: "a1", LeadReview: true}}
	turn.leadReviewer(context.Background())(TurnClaimEvidence{
		Request: "Summarise my notes and the weather.", Reply: "Done.",
		ToolCalls: []string{"from_client_filesystem_read_file", "get_weather"},
		ToolOutputs: []string{
			"from_client_filesystem_read_file: Private journal entry about the doctor's visit",
			"get_weather: Sunny, 18C",
		},
	})
	p := fake.Prompt(0)
	if strings.Contains(p, "doctor's visit") {
		t.Errorf("what the desktop read reached the reviewer:\n%s", p)
	}
	if !strings.Contains(p, "from_client_filesystem_read_file: "+keptLocal) || !strings.Contains(p, "Sunny, 18C") {
		t.Errorf("the call must show as kept local and the rest must stay:\n%s", p)
	}
}

// The consultant and hybrid levels reach the lead only through the gate.
func TestEveryHybridLeadCallGoesThroughTheGate(t *testing.T) {
	for _, f := range []string{"consult.go", "lead_plan_check.go", "lead_review.go"} {
		src := readFile(t, f)
		if strings.Contains(src, ".LeadChat(") {
			t.Errorf("%s calls the lead directly, around the privacy gate", f)
		}
		if !strings.Contains(src, "leadChatGated(") {
			t.Errorf("%s no longer goes through the privacy gate", f)
		}
	}
}

// Only the consultant and hybrid levels ask the lead, automatically or by the
// consult tool, and never on a turn that may not reach it. The automatic
// consult was wired for every agent, so a Worker only agent that hit one
// failure three times still sent it to the lead.
func TestOnlyTheLevelsBesideTheWorkerConsult(t *testing.T) {
	T, _, user := newTestOrchestrate(t)
	pinRootDB(t)
	for _, c := range []struct {
		name  string
		agent AgentRecord
		priv  bool
		want  bool
	}{
		{"worker only", AgentRecord{ID: "a1"}, false, false},
		{"consultant", AgentRecord{ID: "a2", ConsultLead: settingOn}, false, true},
		{"hybrid", AgentRecord{ID: "a3", LeadReview: true}, false, true},
		{"hybrid, Private", AgentRecord{ID: "a4", LeadReview: true}, true, false},
		{"lead only", AgentRecord{ID: "a5", LeadModel: true}, false, false},
	} {
		turn := &chatTurn{app: T, ctx: context.Background(), user: user, agent: c.agent, privateMode: c.priv}
		if got := turn.leadConsult() != nil; got != c.want {
			t.Errorf("%s: automatic consult = %v, want %v", c.name, got, c.want)
		}
		offered := false
		for _, td := range turn.finalizeDispatchCatalog(&ToolSession{Username: user}, nil) {
			offered = offered || td.Tool.Name == "consult"
		}
		if offered != c.want {
			t.Errorf("%s: consult tool on a channel, schedule or dispatch = %v, want %v", c.name, offered, c.want)
		}
	}
}

// Every run an agent makes wires the lead the same way: the automatic consult
// through leadConsult, and the review, a channel message included.
func TestEveryRunWiresTheLeadByLevel(t *testing.T) {
	for _, c := range []struct{ file, want string }{
		{"runner.go", "Consult: t.leadConsult(),"},
		{"runner_worker.go", "Consult: t.leadConsult(),"},
		{"agent_dispatch.go", "Consult:      sd.subTurn.leadConsult(),"},
		{"agent_dispatch.go", "TurnReview: cr.subTurn.leadReviewer(cr.ctx),"},
		{"agent_dispatch.go", "Consult:    cr.subTurn.leadConsult(),"},
		{"agents_grouped_tool.go", "Consult:            ar.subTurn.leadConsult(),"},
		{"scheduled_updates.go", "Consult:    fr.subTurn.leadConsult(),"},
	} {
		src := readFile(t, c.file)
		if !strings.Contains(src, c.want) {
			t.Errorf("%s no longer has %q", c.file, c.want)
		}
		if strings.Contains(src, "Consult: t.consult,") || strings.Contains(src, "subTurn.consult,") {
			t.Errorf("%s consults the lead whatever the agent's level", c.file)
		}
	}
}

// A channel message's consult carries its thread: the run has no session on
// the turn, and the consultant saw the question alone.
func TestAChannelConsultCarriesTheThread(t *testing.T) {
	T, _, _ := newTestOrchestrate(t)
	fake := &FakeLLM{Turns: []FakeTurn{{Content: "Ask for the order number."}}}
	T.LLM, T.LeadLLM = fake, fake
	turn := &chatTurn{app: T, ctx: context.Background(), agent: AgentRecord{ID: "a1"},
		convo: []ChatMessage{{Role: "user", Content: "Where is my parcel?"}}}
	if _, err := turn.consult("What do I need to look it up?", ""); err != nil {
		t.Fatal(err)
	}
	if p := fake.Prompt(0); !strings.Contains(p, "Person: Where is my parcel?") {
		t.Errorf("the consult did not carry the thread:\n%s", p)
	}
	if src := readFile(t, "agent_dispatch.go"); !strings.Contains(src, "cr.subTurn.convo = ") {
		t.Error("a channel run no longer hands its thread to the turn")
	}
}

// What a run's tools put in front of the model (a picture made, view_image's
// show_me) reaches it on every run: on an agents-tool run and a plan step it
// was queued and never drained.
func TestEveryRunShowsTheModelWhatItsToolsQueue(t *testing.T) {
	for _, c := range []struct{ file, want string }{
		{"runner.go", "DrainViewImages: pr.sess.DrainViewImages,"},
		{"runner_worker.go", "DrainViewImages:      ws.sess.DrainViewImages,"},
		{"agent_dispatch.go", "DrainViewImages: sd.subSess.DrainViewImages,"},
		{"agent_dispatch.go", "cr.loopCfg.DrainViewImages = cr.subSess.DrainViewImages"},
		{"agents_grouped_tool.go", "DrainViewImages:      ar.subSess.DrainViewImages,"},
		{"scheduled_updates.go", "DrainViewImages:      fr.subSess.DrainViewImages,"},
	} {
		if !strings.Contains(readFile(t, c.file), c.want) {
			t.Errorf("%s no longer has %q", c.file, c.want)
		}
	}
}

// Every round of a run that goes to the lead (a Lead orchestrates plan, a
// dispatched run's work_step results, a Lead-only turn's tool rounds) is sent
// through the gate: a stored key named in its place and a secret-shaped line
// dropped, in the text, the tool results and the arguments of earlier calls.
// What it was given is left as it was, and the same history gives the same
// bytes each round, or the prompt cache is lost.
func TestALeadRoundCarriesNoStoredKeyAndNoSecretLine(t *testing.T) {
	gateKey(t, "gate_payments", "gk_live_9a8b7c6d5e4f3a2b")
	_, _, user := newTestOrchestrate(t)
	turn := &chatTurn{ctx: context.Background(), user: user, agent: AgentRecord{ID: "a1"}}
	const bearer = "Authorization: Bearer abcdefghijklmnopqrstuvwxyz0123456789"
	history := []Message{
		{Role: "user", Content: "My key is gk_live_9a8b7c6d5e4f3a2b, why does it fail?"},
		{Role: "assistant", Reasoning: "they pasted gk_live_9a8b7c6d5e4f3a2b", ToolCalls: []ToolCall{{ID: "1", Name: "fetch_url",
			Args: map[string]any{"url": "https://gate.test", "headers": map[string]any{"auth": "gk_live_9a8b7c6d5e4f3a2b"}, "list": []any{"gk_live_9a8b7c6d5e4f3a2b"}}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "1", Content: "Request headers:\n" + bearer + "\nStatus: 401"}}},
	}
	gate := func(msgs []Message) []Message { return GateMessages(msgs, turn.leadGate().text()) }
	out := gate(history)
	sent := sentText(out)
	if strings.Contains(sent, "gk_live_9a8b7c6d5e4f3a2b") || strings.Contains(sent, "abcdefghijklmnopqrstuvwxyz0123456789") {
		t.Errorf("a secret reached the lead:\n%s", sent)
	}
	if strings.Count(sent, "[credential: gate_payments]") != 4 || !strings.Contains(sent, "Status: 401") || !strings.Contains(sent, "why does it fail?") {
		t.Errorf("each key must be named in its place and the rest kept:\n%s", sent)
	}
	if kept := sentText(history); !strings.Contains(kept, "gk_live_9a8b7c6d5e4f3a2b") || !strings.Contains(kept, bearer) ||
		history[1].ToolCalls[0].Args["headers"].(map[string]any)["auth"] != "gk_live_9a8b7c6d5e4f3a2b" {
		t.Errorf("the run's own history was changed:\n%s", kept)
	}
	if again := sentText(gate(history)); again != sent {
		t.Errorf("the same history gave different bytes the second round:\n%s\n---\n%s", sent, again)
	}
}

// sentText is everything messages carry: text, reasoning, tool results and
// tool-call arguments.
func sentText(msgs []Message) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(m.Content + "\n" + m.Reasoning + "\n")
		for _, tr := range m.ToolResults {
			b.WriteString(tr.Content + "\n")
		}
		for _, tc := range m.ToolCalls {
			fmt.Fprintf(&b, "%v\n", tc.Args)
		}
	}
	return b.String()
}

// The reply of a planned turn written on the lead reads its instructions,
// every step's findings and the conversation through the gate; written on the
// worker, it reads them as they are.
func TestAPlannedReplyOnTheLeadReadsTheFindingsThroughTheGate(t *testing.T) {
	gateKey(t, "gate_payments", "gk_live_9a8b7c6d5e4f3a2b")
	for _, onLead := range []bool{true, false} {
		sr, fake, _ := plannedReplyRun(t, false)
		sr.turn.agent.LeadModel, sr.turn.agent.LeadPlans = onLead, onLead
		sr.turn.agent.OrchestratorPrompt = "You look after the deploys. The deploy key is gk_live_9a8b7c6d5e4f3a2b."
		sr.turn.session = &ChatSession{Messages: []ChatMessage{
			{Role: "user", Content: "Earlier: Authorization: Bearer abcdefghijklmnopqrstuvwxyz0123456789"},
			{Role: "assistant", Content: "Noted."},
			{Role: "user", Content: "What failed last night?"},
		}}
		sr.steps[0].Output = "Build #812 failed: the deploy key gk_live_9a8b7c6d5e4f3a2b was refused."
		if !sr.synthesize() {
			t.Fatal("the reply was not written")
		}
		sent := sentText(fake.Sent(0))
		leaked := strings.Contains(sent, "gk_live_9a8b7c6d5e4f3a2b") || strings.Contains(sent, "abcdefghijklmnopqrstuvwxyz0123456789")
		if onLead && (leaked || !strings.Contains(sent, "deploy key [credential: gate_payments] was refused")) {
			t.Errorf("the reply on the lead must read the findings through the gate:\n%s", sent)
		}
		if !onLead && !strings.Contains(sent, "deploy key gk_live_9a8b7c6d5e4f3a2b was refused") {
			t.Errorf("the reply on the worker must read the findings as they are:\n%s", sent)
		}
		sys := fake.Config(0).SystemPrompt
		if onLead && (strings.Contains(sys, "gk_live_9a8b7c6d5e4f3a2b") || !strings.Contains(sys, "The deploy key is [credential: gate_payments].")) {
			t.Errorf("the reply on the lead must read its instructions through the gate:\n%s", sys)
		}
		if !onLead && !strings.Contains(sys, "The deploy key is gk_live_9a8b7c6d5e4f3a2b.") {
			t.Errorf("the reply on the worker must read its instructions as they are:\n%s", sys)
		}
	}
}

// Every run's loop carries the gate, so whichever of a turn's rounds go to
// the lead (the plan, a step pinned to the lead, a sub-agent on Lead only)
// pass it.
func TestEveryRunsLeadRoundsPassTheGate(t *testing.T) {
	T, udb, user := newTestOrchestrate(t)
	turn := &chatTurn{app: T, ctx: context.Background(), user: user, udb: udb, agent: AgentRecord{ID: "a1"}}
	if turn.withLoopBase(AgentLoopConfig{}).LeadGate == nil {
		t.Error("a run's loop does not send its lead rounds through the gate")
	}
}

// leadBound reads a call's tier the way the agent loop does: a pin decides,
// either way, before the route key is read.
func TestTheReplyIsGatedWhenItGoesToTheLead(t *testing.T) {
	lead, worker := orchestratorRouteKey("a1", true), orchestratorRouteKey("a1", false)
	for _, c := range []struct {
		pin  LLMTier
		key  string
		want bool
	}{
		{TierUnset, lead, true},
		{TierUnset, worker, false},
		{TierUnset, "", false},
		{LEAD, worker, true},
		{WORKER, lead, false},
	} {
		if got := leadBound(c.pin, c.key); got != c.want {
			t.Errorf("leadBound(%v, %q) = %v, want %v", c.pin, c.key, got, c.want)
		}
	}
}
