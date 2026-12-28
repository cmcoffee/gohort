package orchestrate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// "Lead reviews" is its own stop: the turn stays on the worker and the lead
// only reads the result. Choosing anything else clears it, and the editor
// draws the choices as a scale in order of how much the lead does.
func TestLeadReviewIsAStopOnTheScale(t *testing.T) {
	pinRootDB(t)
	a := AgentRecord{ID: "a1", Name: "Helper"}
	applyLeadUse(RootDB, &a, leadUseHybrid)
	if !a.LeadReview || a.LeadModel || a.LeadPlans || leadUseOf(RootDB, a) != leadUseHybrid {
		t.Fatalf("review: %+v reads %s", a, leadUseOf(RootDB, a))
	}
	for _, other := range []string{leadUseLead, leadUsePlan, leadUseOff} {
		b := a
		applyLeadUse(RootDB, &b, other)
		if b.LeadReview {
			t.Errorf("%s kept the review on", other)
		}
	}
	f := leadUseField(true, AgentRecord{ID: "a1"})
	if f.Type != "scale" {
		t.Errorf("the field is a %q", f.Type)
	}
	var order []string
	for _, o := range f.Options {
		order = append(order, o.Value)
		if strings.TrimSpace(o.Help) == "" {
			t.Errorf("stop %s says nothing about itself", o.Value)
		}
	}
	at := func(v string) int { return slices.Index(order, v) }
	if !(at(leadUseOff) == 0 && at(leadUseOff) < at(leadUseHybrid) && at(leadUseHybrid) < at(leadUsePlan) && at(leadUsePlan) < at(leadUseLead) && at(leadUseLead) == len(order)-1) {
		t.Errorf("the scale is out of order: %v", order)
	}
	if c := at(leadUseConsult); c >= 0 && (c < at(leadUseOff) || c > at(leadUseHybrid)) {
		t.Errorf("ask when stuck is out of place: %v", order)
	}
}

// The reviewer exists only for an agent that asked for it and can reach the
// lead, reads the lead's verdict, and a verdict it cannot read lets the reply
// go rather than sending it back.
func TestTheLeadReviewerReadsTheVerdict(t *testing.T) {
	app, udb, user := newTestOrchestrate(t)
	pinRootDB(t)
	turn := func(a AgentRecord) *chatTurn {
		return &chatTurn{app: app, agent: a, user: user, udb: udb, ctx: context.Background()}
	}
	if turn(AgentRecord{ID: "a1"}).leadReviewer(context.Background()) != nil {
		t.Error("an agent that did not ask for a review has one")
	}
	if turn(AgentRecord{ID: "a1", LeadReview: true, LeadModel: true}).leadReviewer(context.Background()) != nil {
		t.Error("an agent already on the lead is reviewed by it as well")
	}
	private := turn(AgentRecord{ID: "a1", LeadReview: true})
	private.privateMode = true
	if private.leadReviewer(context.Background()) != nil {
		t.Error("a Private turn is sent to the lead for review")
	}

	ev := TurnClaimEvidence{Request: "is my 9:40 running?", Reply: "Yes.", ToolCalls: []string{"search"},
		ToolOutputs: []string{"search: the 9:40 is cancelled"}}
	for _, c := range []struct {
		answer     string
		send, ok   bool
		changesHas string
	}{
		{`{"verdict":"SEND_BACK","changes":"1. The search says the 9:40 is cancelled."}`, true, true, "cancelled"},
		{`{"verdict":"APPROVE"}`, false, true, ""},
		{`{"verdict":"SEND_BACK","changes":""}`, false, true, ""},
		{`I think it is fine`, false, false, ""},
		{`{}`, false, false, ""},
		{`{"verdict":"MAYBE"}`, false, false, ""},
	} {
		fake := &FakeLLM{Turns: []FakeTurn{{Content: c.answer, Repeat: true}}}
		app.LLM, app.LeadLLM = fake, fake
		review := turn(AgentRecord{ID: "a1", LeadReview: true}).leadReviewer(context.Background())
		send, changes, ok := review(ev)
		if send != c.send || ok != c.ok || !strings.Contains(changes, c.changesHas) {
			t.Errorf("%q: send=%v ok=%v changes=%q", c.answer, send, ok, changes)
		}
		cfg := fake.Config(0)
		if cfg.RouteKey != leadReviewRouteKey || !strings.Contains(cfg.SystemPrompt, "When in doubt, approve") {
			t.Errorf("the review went out on %q without its brief", cfg.RouteKey)
		}
		if p := fake.Prompt(0); !strings.Contains(p, "9:40 is cancelled") || !strings.Contains(p, "THE REPLY:\nYes.") {
			t.Errorf("the reviewer was not shown the turn:\n%s", p)
		}
	}
}

// A whole chat turn on "Lead reviews": the worker answers from a search, the
// lead sends the reply back with what the search said, the worker answers
// again, and that revision is what the second review reads and lets go.
func TestAReviewedChatTurnEndToEnd(t *testing.T) {
	RegisterReferenceSource(nightlyLogs{})
	T, udb, user := newTestOrchestrate(t)
	pinRootDB(t)
	fake := &FakeLLM{Turns: []FakeTurn{
		{ToolCalls: []ToolCall{{ID: "s1", Name: "search_nightly", Args: map[string]any{"query": "failure"}}}},
		{Content: "Everything ran fine last night."},
		{Content: `{"verdict":"SEND_BACK","changes":"1. The search returned a failure; the reply says everything ran fine."}`},
		{Content: "Last night's build failed."},
		{Content: `{"verdict":"APPROVE"}`, Repeat: true},
	}}
	T.LLM, T.LeadLLM = fake, fake
	a, err := saveAgent(udb, AgentRecord{Owner: user, Name: "Investigator", OrchestratorPrompt: "Explain failures.",
		LeadReview: true, AttachedSources: []ReferenceSelection{{Kind: "nightlylogs", ItemID: "nightly"}}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"message": "What failed last night?"})
	w := httptest.NewRecorder()
	T.handleSend(w, httptest.NewRequest(http.MethodPost, "/api/send?agent_id="+a.ID, strings.NewReader(string(body))), udb, user, a)
	var reviews []int
	for i := 0; i < fake.Calls(); i++ {
		if fake.Config(i).RouteKey == leadReviewRouteKey {
			reviews = append(reviews, i)
		}
	}
	if len(reviews) != 2 {
		t.Fatalf("reviews at calls %v of %d: %s", reviews, fake.Calls(), w.Body.String())
	}
	if p := fake.Prompt(reviews[0]); !strings.Contains(p, "Everything ran fine") || !strings.Contains(p, "disk full") {
		t.Errorf("the first review did not read the draft and the search result:\n%s", p)
	}
	if !strings.Contains(fake.Prompt(reviews[1]), "THE REPLY:\nLast night's build failed.") {
		t.Errorf("the second review did not read the revision:\n%s", fake.Prompt(reviews[1]))
	}
	revised := false
	for _, m := range fake.Sent(reviews[0] + 1) {
		if strings.Contains(m.Content, "sends it back") && strings.Contains(m.Content, "returned a failure") {
			revised = true
		}
	}
	if !revised {
		t.Error("the worker was not given the review's changes")
	}
	// Held unseen while the lead read it: the page never showed the reply it
	// sent back, nor labelled the revision, and it showed the review as a step.
	page := w.Body.String()
	if strings.Contains(page, "Everything ran fine") || strings.Contains(page, reviewedLabelText) {
		t.Errorf("the page saw the reply the lead sent back, or a revision label:\n%s", page)
	}
	if !strings.Contains(page, `"name":"lead_review"`) || !strings.Contains(page, "Last night's build failed.") {
		t.Errorf("the page lacks the review's step or the revised reply:\n%s", page)
	}
}

// reviewedLabelText is the loop's label for a revision a person watched.
const reviewedLabelText = "Revised after review"

// nightlyLogs is a source whose search answers, for a turn that has to read a
// real result.
type nightlyLogs struct{}

func (nightlyLogs) Kind() string  { return "nightlylogs" }
func (nightlyLogs) Label() string { return "Nightly logs" }
func (nightlyLogs) List(user string) []ReferenceItem {
	return []ReferenceItem{{ID: "nightly", Name: "Nightly", Desc: "Nightly build logs."}}
}
func (nightlyLogs) Fetch(ctx context.Context, user, itemID, query string) string { return "" }
func (nightlyLogs) ItemTools(user, itemID string) []AgentToolDef {
	return []AgentToolDef{{
		Tool: Tool{Name: "search_nightly", Description: "Search the nightly logs.", Parameters: map[string]ToolParam{"query": {Type: "string"}}},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			return "02:14 build #812 FAILED: disk full on /var", nil
		},
	}}
}

// plannedReplyRun is a planned turn whose steps searched, about to write its
// reply, on an agent with the review on or off. The model first writes the
// reply below, then answers as lead says.
func plannedReplyRun(t *testing.T, review bool, lead ...FakeTurn) (*sendRun, *FakeLLM, *syncBuf) {
	t.Helper()
	T, udb, user := newTestOrchestrate(t)
	pinRootDB(t)
	fake := &FakeLLM{Turns: append([]FakeTurn{{Content: "Everything ran fine last night."}}, lead...)}
	T.LLM, T.LeadLLM = fake, fake
	buf := &syncBuf{}
	turn := &chatTurn{app: T, ctx: context.Background(), user: user, udb: udb, sse: &sseWriter{live: buf},
		agent: AgentRecord{ID: "a1", Name: "Helper", LeadReview: review}}
	turn.toolCalls = []toolCallRecord{{Name: "search_nightly", Result: "02:14 build #812 FAILED: disk full on /var"}}
	steps := []PlanStep{{ID: 1, Title: "Read the logs", Output: "Build #812 failed: disk full."}}
	sr := &sendRun{turn: turn, sse: turn.sse, ctx: context.Background(), steps: steps,
		req: sendRequest{Message: "What failed last night?"}}
	return sr, fake, buf
}

// A planned turn's reply is reviewed too: the review sat in the agent loop,
// which a planned turn leaves at plan_set, so every planned reply went out
// unread. It is held unseen while the lead reads it ("Consulting the
// lead..."), and sent back it is written again with the changes: the person
// sees only the revision, unlabelled, since they never saw the first, which
// is not kept either.
func TestAPlannedTurnsReplyIsReviewed(t *testing.T) {
	sr, fake, buf := plannedReplyRun(t, true,
		FakeTurn{Content: `{"verdict":"SEND_BACK","changes":"1. The step found build #812 failed; the reply says everything ran fine."}`},
		FakeTurn{Content: "Build #812 failed last night: the disk filled up."})
	if !sr.synthesize() {
		t.Fatal("the reply was not written")
	}
	if fake.Calls() != 3 || fake.Config(1).RouteKey != leadReviewRouteKey {
		t.Fatalf("expected the reply, a review, then a rewrite, got %d calls", fake.Calls())
	}
	if p := fake.Prompt(1); !strings.Contains(p, "Everything ran fine") || !strings.Contains(p, "disk full") || !strings.Contains(p, "Read the logs") {
		t.Errorf("the review must read the reply, what the steps ran, and their findings:\n%s", p)
	}
	told := false
	for _, m := range fake.Sent(2) {
		if strings.Contains(m.Content, "sends it back") && strings.Contains(m.Content, "build #812 failed") {
			told = true
		}
	}
	if !told {
		t.Error("the rewrite was not given the review's changes")
	}
	if sr.reply != "Build #812 failed last night: the disk filled up." || sr.replyLabel != "" {
		t.Errorf("the revision must be the reply, unlabelled: %q (%q)", sr.reply, sr.replyLabel)
	}
	page := buf.String()
	if strings.Contains(page, "Everything ran fine") || strings.Contains(page, reviewedReplyLabel) {
		t.Errorf("the page saw the reply the lead sent back, or a revision label:\n%s", page)
	}
	if !strings.Contains(page, `"name":"lead_review"`) || !strings.Contains(page, `more: The step found build #812 failed`) {
		t.Errorf("the page was not shown the review as a step, and what it asked for:\n%s", page)
	}
	if !strings.Contains(page, "the disk filled up") {
		t.Errorf("the revision never reached the page:\n%s", page)
	}
	if kept := sr.turn.drainMidTurnBubbles(); len(kept) != 0 {
		t.Errorf("a reply nobody saw was kept in the conversation: %+v", kept)
	}
}

// Approved, a held planned reply is shown once, whole, in the bubble the
// review's step is in, after the step.
func TestAnApprovedHeldPlannedReplyIsShownOnce(t *testing.T) {
	sr, _, buf := plannedReplyRun(t, true, FakeTurn{Content: `{"verdict":"APPROVE"}`})
	sr.synthesize()
	page := buf.String()
	step, reply := strings.Index(page, `"name":"lead_review"`), strings.Index(page, "Everything ran fine last night.")
	if step < 0 || reply < step || strings.Count(page, "Everything ran fine last night.") != 1 || !strings.Contains(page, `"approved"`) {
		t.Errorf("the reply must follow the review's step, once:\n%s", page)
	}
	if id := sr.turn.getCurrentMsgID(); id == "" || !strings.Contains(page, `"kind":"message_done","id":"`+id+`"`) && !strings.Contains(page, `"id":"`+id+`","kind":"message_done"`) {
		t.Errorf("the reply's bubble %q was not finished:\n%s", id, page)
	}
}

// Approved, the reply stands; and an agent not on Hybrid is not reviewed.
func TestAnApprovedOrUnreviewedPlannedReplyStands(t *testing.T) {
	sr, fake, _ := plannedReplyRun(t, true, FakeTurn{Content: `{"verdict":"APPROVE"}`})
	sr.synthesize()
	if fake.Calls() != 2 || sr.reply != "Everything ran fine last night." || sr.replyLabel != "" {
		t.Errorf("an approved reply must stand: %d calls, %q", fake.Calls(), sr.reply)
	}
	sr, fake, _ = plannedReplyRun(t, false)
	sr.synthesize()
	if fake.Calls() != 1 {
		t.Errorf("an agent not on Hybrid must not be reviewed: %d calls", fake.Calls())
	}
}

// The written reply is the turn's current bubble, so a file the delivery
// backstop sends afterwards lands under it: it was sent with no bubble, and the
// page dropped a planned turn's Word document.
func TestAPlannedReplyIsTheBubbleItsFilesLandIn(t *testing.T) {
	sr, _, buf := plannedReplyRun(t, false)
	sr.synthesize()
	id := sr.turn.getCurrentMsgID()
	if !strings.HasPrefix(id, "synth-") || !strings.Contains(buf.String(), id) {
		t.Errorf("the reply's bubble must be the current one, got %q", id)
	}
}

// The reviewer sees excerpts of what a turn read, cut short and only the
// newest, so on a log-bundle diagnosis a true finding from deep in a log is
// in no excerpt and read as unsupported, and the reply went back twice a
// turn. Its brief says the excerpts are excerpts and sends back only for a
// contradiction, and it is shown the assistant's notes as its own account of
// what it found and where.
func TestTheReviewerKnowsItSeesExcerptsAndReadsTheNotes(t *testing.T) {
	for _, want := range []string{"The returned results are EXCERPTS", "never for what they do not show", "the assistant's own notes",
		"- it states something the returned results contradict;"} {
		if !strings.Contains(leadReviewSysPrompt, want) {
			t.Errorf("the brief lost %q", want)
		}
	}
	if strings.Contains(leadReviewSysPrompt, "or do not support") {
		t.Error("the brief still sends a reply back for what the excerpts do not show")
	}
	ev := TurnClaimEvidence{Request: "why did the batch fail?", Reply: "node-3 was OOM-killed at 02:14.",
		ToolCalls: []string{"read_log"}, ToolOutputs: []string{"read_log: ...first lines...last lines..."},
		Notes: []string{"node-3 OOM-killed at 02:14 (kern.log line 48211)"}}
	p := leadReviewEvidence(ev)
	if !strings.Contains(p, "THE ASSISTANT'S NOTES") || !strings.Contains(p, "- node-3 OOM-killed at 02:14 (kern.log line 48211)") {
		t.Errorf("the reviewer is not shown the notes:\n%s", p)
	}
	if strings.Index(p, "THE ASSISTANT'S NOTES") > strings.Index(p, "THE REPLY:") {
		t.Error("the notes come after the reply, where they read as part of it")
	}
	if p := leadReviewEvidence(TurnClaimEvidence{Request: "q", Reply: "r"}); strings.Contains(p, "NOTES") {
		t.Error("a turn with no notes is shown an empty notes heading")
	}
}

// The review reads on the page as what it is doing and what came of it:
// "Consulting the lead..." while it runs, then that it approved, what it
// asked for, or that it could not be reached.
func TestTheReviewStepReadsAsConsultingTheLead(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	src := mustRead(t, "assets/web_assets.html")
	start := strings.Index(src, "    if (window.uiRegisterStepSummary) {")
	end := strings.Index(src, "    function getAgentLabel() {")
	if start < 0 || end < start {
		t.Fatal("the step wording is gone")
	}
	harness := "var window = {UIStepSummaries: {}};\n" +
		"window.uiRegisterStepSummary = function(n, fn) { window.UIStepSummaries[n] = fn; };\n" +
		src[start:end] + `
var fn = window.UIStepSummaries.lead_review;
var want = [[null, 'Consulting the lead...'], ['approved', 'Consulted the lead'],
  ['more: check the 3.2 release notes too', 'The lead asked for more: check the 3.2 release notes too'],
  ['unreachable', 'The lead could not be reached; sent as written']];
for (var i = 0; i < want.length; i++) {
  var got = fn({}, want[i][0]);
  if (got !== want[i][1]) { console.log('FAIL ' + want[i][0] + ': ' + got); process.exit(1); }
}
console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "review.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("%v\n%s", err, out)
	}
	if first := firstChange("1. The step found build #812 failed; the reply says it ran fine.\n2. Name the disk."); first != "The step found build #812 failed; the reply says it ran fine." {
		t.Errorf("firstChange: %q", first)
	}
}

// A traced turn: the review is told where each detail came from, ahead of the
// reply, and its brief says not to send a reply back for a detail the trace
// placed or one missing from its excerpts. An untraced turn (a planned turn's
// review) reads as before.
func TestTheReviewIsHandedTheFactTrace(t *testing.T) {
	app, udb, user := newTestOrchestrate(t)
	pinRootDB(t)
	trace := "WHERE THE REPLY'S DETAILS CAME FROM, found by a text search of everything this conversation read, in full (not judged; a detail found here is in what was read):\n- \"02:14\": found in read_log: \"node-3 oom-killed at 02:14\"\n"
	ev := TurnClaimEvidence{Request: "why did the batch fail?", Reply: "node-3 was OOM-killed at 02:14.",
		ToolCalls: []string{"read_log"}, ToolOutputs: []string{"read_log: ...first lines...last lines..."}, Facts: trace}
	p := leadReviewEvidence(ev)
	if !strings.Contains(p, `- "02:14": found in read_log`) {
		t.Fatalf("the review was not shown the trace:\n%s", p)
	}
	if strings.Index(p, "WHERE THE REPLY'S DETAILS CAME FROM") > strings.Index(p, "THE REPLY:") {
		t.Error("the trace comes after the reply, where it reads as part of it")
	}
	if strings.Contains(leadReviewEvidence(TurnClaimEvidence{Request: "q", Reply: "r"}), "DETAILS CAME FROM") {
		t.Error("an untraced turn is shown an empty trace")
	}
	for _, facts := range []string{trace, ""} {
		fake := &FakeLLM{Turns: []FakeTurn{{Content: `{"verdict":"APPROVE"}`, Repeat: true}}}
		app.LLM, app.LeadLLM = fake, fake
		turn := &chatTurn{app: app, agent: AgentRecord{ID: "a1", LeadReview: true}, user: user, udb: udb, ctx: context.Background()}
		ev.Facts = facts
		if _, _, ok := turn.leadReviewer(context.Background())(ev); !ok {
			t.Fatal("no review")
		}
		brief := fake.Config(0).SystemPrompt
		if has := strings.Contains(brief, "Take it as settled where a detail came from"); has != (facts != "") {
			t.Errorf("facts %v: the brief carries the trace note = %v", facts != "", has)
		}
	}
	if strings.ContainsAny(leadReviewTracedNote, "\u2014\u2026") {
		t.Error("an em-dash or ellipsis character in the brief")
	}
}
