package orchestrate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// A plan whose every step only replies is refused; a step that does work is
// not, however its brief happens to be worded.
func TestVacuousPlan(t *testing.T) {
	cases := []struct {
		name  string
		steps []PlanStep
		want  bool
	}{
		{"reply-only step", []PlanStep{{Title: "Respond to user", Intent: "respond directly"}}, true},
		{"brief names respond_directly", []PlanStep{{Title: "Wrap up", Intent: "close out", WorkerBrief: "Call respond_directly with the summary."}}, true},
		{"tools only respond_directly", []PlanStep{{Title: "Reply to the user", Tools: []string{"respond_directly"}}}, true},
		// Observed: a one-step probe refused on a phrase in its brief.
		{"tool step with a reply phrase in its brief", []PlanStep{{
			Title:       "Probe the endpoint the app will call",
			Intent:      "Find a working model and request shape.",
			Tools:       []string{"workspace"},
			WorkerBrief: "Try each model and report what works in your final response.",
		}}, false},
		{"no tools, reply phrase only in the brief", []PlanStep{{
			Title:       "Check the release notes",
			Intent:      "Find what changed in v2.",
			WorkerBrief: "Summarize it in your final response.",
		}}, false},
		{"one reply step after real work", []PlanStep{
			{Title: "Search the docs", Tools: []string{"web_search"}},
			{Title: "Reply to the user"},
		}, false},
	}
	for _, c := range cases {
		if got := looksLikeVacuousPlan(c.steps) != ""; got != c.want {
			t.Errorf("%s: vacuous=%v, want %v", c.name, got, c.want)
		}
	}
}

// The report: "sometimes the agent uses ask_user with multiple-choice forms but
// I don't get any dropdown, it just says Choose answer with nothing to select."
//
// type=select renders a <select> whose only entry is the "— choose —"
// placeholder. The control appears, looks answerable, and is not: there is
// nothing to pick and the turn sits parked on the question. A text field is the
// safe degradation, so the type is dropped rather than the step.
func TestSelectStepWithNoOptionsFallsBackToAText(t *testing.T) {
	step, warn := normalizeFormStep(map[string]any{
		"question": "Which environment?",
		"type":     "select",
	})
	if got, ok := step["type"]; ok {
		t.Errorf("step kept type=%v with no options — that renders an empty dropdown", got)
	}
	if warn == "" {
		t.Error("the step changed shape with no breadcrumb; nobody can attribute that afterward")
	}
	if !strings.Contains(warn, "Which environment?") {
		t.Errorf("warning does not name the step: %s", warn)
	}
}

// The same step WITH options is exactly what the dropdown is for.
func TestSelectStepWithOptionsKeepsItsType(t *testing.T) {
	step, warn := normalizeFormStep(map[string]any{
		"question": "Which environment?",
		"type":     "select",
		"options":  []any{"staging", "production"},
	})
	if step["type"] != "select" {
		t.Errorf("type = %v, want select", step["type"])
	}
	if warn != "" {
		t.Errorf("unexpected warning: %s", warn)
	}
	if got := step["options"].([]string); len(got) != 2 || got[0] != "staging" {
		t.Errorf("options = %v", got)
	}
}

// A set of choices under a near-miss key is not a question with no answers.
// Reading only the documented key rendered it as one and stranded the turn.
func TestOptionsAreReadFromTheKeysModelsActuallyWrite(t *testing.T) {
	for _, key := range []string{"options", "choices", "opts", "values", "answers"} {
		step, warn := normalizeFormStep(map[string]any{
			"question": "Pick one",
			"type":     "select",
			key:        []any{"a", "b"},
		})
		if step["type"] != "select" {
			t.Errorf("options under %q were not found — step degraded to %v (%s)", key, step["type"], warn)
		}
	}
}

// stringSliceFromArgs already coerces the option VALUES; this pins that the
// alias lookup does not lose that. Object-shaped options are what smaller
// models emit when pattern-matching a SelectOption shape.
func TestObjectShapedOptionsUnderAnAliasStillCount(t *testing.T) {
	step, _ := normalizeFormStep(map[string]any{
		"question": "Pick one",
		"type":     "select",
		"choices": []any{
			map[string]any{"label": "Staging"},
			map[string]any{"value": "Production"},
		},
	})
	got, _ := step["options"].([]string)
	if len(got) != 2 || got[0] != "Staging" || got[1] != "Production" {
		t.Errorf("options = %v, want the two labels", got)
	}
}

// An unknown type has always fallen through to the client's own choice/text
// decision. That is right and must stay — "choice" is not in the enum, and a
// step that names it with options should still render as choices.
func TestUnknownTypeIsLeftForTheRenderer(t *testing.T) {
	step, warn := normalizeFormStep(map[string]any{
		"question": "Pick one",
		"type":     "choice",
		"options":  []any{"a", "b"},
	})
	if _, ok := step["type"]; ok {
		t.Errorf("unknown type was passed through as %v", step["type"])
	}
	if warn != "" {
		t.Errorf("unexpected warning for a type the renderer handles: %s", warn)
	}
	if got, _ := step["options"].([]string); len(got) != 2 {
		t.Errorf("options were lost: %v", got)
	}
}

// ask_user takes the same tolerance: choices under a near-miss key used to make
// a multiple-choice question render as bare prose with the options gone.
func TestAskUserOptionsShareTheAliasTolerance(t *testing.T) {
	for _, key := range []string{"options", "choices", "values"} {
		got := formStepOptions(map[string]any{"question": "Pick", key: []any{"yes", "no"}})
		if len(got) != 2 {
			t.Errorf("options under %q were not read: %v", key, got)
		}
	}
}

// An ask_user question that arrives as a list, the question first and its
// choices after it, is drawn as a question with buttons rather than as raw
// JSON. Observed from a model that sent the whole multiple-choice question as
// one JSON-encoded string under "questions".

func TestAQuestionSentAsAListKeepsItsChoices(t *testing.T) {
	q, opts := askQuestionArgs(map[string]any{
		"questions": `["Which best describes where the pain is?", "upper right side, under your ribs", "lower right side", "it moves around"]`,
	})
	if q != "Which best describes where the pain is?" || len(opts) != 3 || opts[1] != "lower right side" {
		t.Errorf("a JSON-encoded list: question %q, options %v", q, opts)
	}

	q, opts = askQuestionArgs(map[string]any{"question": []any{"Which repo?", "api", "web"}})
	if q != "Which repo?" || len(opts) != 2 {
		t.Errorf("a real list: question %q, options %v", q, opts)
	}

	// Choices given as options win over the list's.
	_, opts = askQuestionArgs(map[string]any{"question": `["Pick one?", "a", "b"]`, "options": []any{"x", "y", "z"}})
	if strings.Join(opts, ",") != "x,y,z" {
		t.Errorf("options should win: %v", opts)
	}

	// Several questions in a list are one question in parts, not a question
	// and its choices.
	q, opts = askQuestionArgs(map[string]any{"questions": []any{"Where does it hurt?", "Since when?"}})
	if q != "Where does it hurt?\nSince when?" || len(opts) != 0 {
		t.Errorf("several questions: question %q, options %v", q, opts)
	}

	// The documented shape, and a bracket that is just text, are unchanged.
	if q, opts = askQuestionArgs(map[string]any{"question": "Which feed?", "options": []any{"news", "sports"}}); q != "Which feed?" || len(opts) != 2 {
		t.Errorf("the documented shape: %q %v", q, opts)
	}
	if q, _ = askQuestionArgs(map[string]any{"question": "[draft] ok to send?"}); q != "[draft] ok to send?" {
		t.Errorf("a bracket in prose was read as a list: %q", q)
	}
}

// TestSanitizePlanText covers the "messed-up plan" symptom: a model handed a
// plan-step field a JSON-ENCODED value (literal \n and a stray trailing ",")
// instead of plain text. The sanitizer decodes it at the parse boundary.
func TestSanitizePlanText(t *testing.T) {
	// The exact leaked value the user reported (literal backslash-n, trailing ",).
	leaked := `What kind of notification bridge do you want to create?\n\n1. A different service?\n2. Modify the existing one?\n\nTell me what to monitor.",`
	got := sanitizePlanText(leaked)
	if strings.Contains(got, `\n`) {
		t.Errorf("literal \\n not decoded: %q", got)
	}
	if strings.HasSuffix(got, `",`) || strings.HasSuffix(got, `"`) {
		t.Errorf("stray trailing quote/comma not stripped: %q", got)
	}
	if !strings.Contains(got, "What kind of notification bridge") || !strings.Contains(got, "\n\n") {
		t.Errorf("expected decoded multi-line text, got %q", got)
	}

	// Clean input must pass through untouched.
	for _, clean := range []string{
		"Find the API docs",
		"Verify the credential works, then wire the tool",
		"", // empty stays empty
	} {
		if got := sanitizePlanText(clean); got != strings.TrimSpace(clean) {
			t.Errorf("clean text altered: %q -> %q", clean, got)
		}
	}

	// A legitimate trailing comma (no quote) must survive — only the exact
	// quote+comma leak signature is stripped.
	if got := sanitizePlanText("do X, then Y,"); got != "do X, then Y," {
		t.Errorf("legit trailing comma stripped: %q", got)
	}
}

// A list written as a string with a comma after the last item is still read
// as the list. Strict JSON refused it, and the comma split that followed put
// the brackets and quotes on the buttons: ["gohort desktop app UI" / "a
// website" / "something else" / ].
func TestAListWithATrailingCommaIsStillAList(t *testing.T) {
	want := []string{"gohort desktop app UI", "a website", "something else"}
	for _, raw := range []string{
		`["gohort desktop app UI", "a website", "something else", ]`,
		"[\"gohort desktop app UI\",\n\"a website\",\n\"something else\",\n]",
		`['gohort desktop app UI', 'a website', 'something else']`,
	} {
		got := stringSliceFromArgs(map[string]any{"options": raw}, "options")
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%q read as %q", raw, got)
		}
	}
	q, opts := askQuestionArgs(map[string]any{"question": `["Where should it go?", "a website", "something else",]`})
	if q != "Where should it go?" || strings.Join(opts, "|") != "a website|something else" {
		t.Errorf("a question list with a trailing comma read as %q %q", q, opts)
	}
	if got := stringSliceFromArgs(map[string]any{"options": "red, green"}, "options"); strings.Join(got, "|") != "red|green" {
		t.Errorf("a plain comma list changed: %q", got)
	}
}

// wireBytes is a request's messages as a provider is sent them, near enough:
// every field that reaches the wire, in order.
func wireBytes(t *testing.T, msgs []Message) []string {
	t.Helper()
	out := make([]string, len(msgs))
	for i, m := range msgs {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = string(b)
	}
	return out
}

// The second turn's conversation must start byte for byte as the first
// turn's last request did, or a provider's cache reads nothing past the first
// turn's own message and every turn writes the whole conversation again (the
// prefix watch's "differs from the last turn's" lines). Two turns through the
// real send path: the first runs a tool round, so its last request holds the
// stamped message, the call and its result.
func TestTheNextTurnStartsAsTheLastRequestEnded(t *testing.T) {
	T, udb, user := newTestOrchestrate(t)
	pinRootDB(t)
	rec, err := saveAgent(udb, AgentRecord{Name: "Helper", Owner: user, OrchestratorPrompt: "You help."})
	if err != nil {
		t.Fatal(err)
	}
	fake := &FakeLLM{Turns: []FakeTurn{
		{ToolCalls: []ToolCall{{ID: "call-1", Name: "find_tools", Args: map[string]any{"query": "weather"}}}},
		{Content: "Answer one."},
		{Content: "Answer two.", Repeat: true},
	}}
	T.LLM = fake
	agent, _ := loadAgent(udb, rec.ID)
	send := func(msg string) {
		body := strings.NewReader(`{"message":"` + msg + `","session_id":"s-replay"}`)
		T.handleSend(httptest.NewRecorder(), asUser(httptest.NewRequest(http.MethodPost, "/api/send?agent_id="+rec.ID, body), user), udb, user, agent)
	}

	send("First question")
	firstCalls := fake.Calls()
	last := -1
	for i := 0; i < firstCalls; i++ {
		for _, m := range fake.Sent(i) {
			if len(m.ToolResults) > 0 {
				last = i
			}
		}
	}
	if last < 0 {
		t.Fatalf("precondition: the first turn ran no tool round (%d calls)", firstCalls)
	}
	ended := wireBytes(t, fake.Sent(last))
	if fake.Sent(last)[len(ended)-1].Role != "user" {
		t.Fatalf("precondition: the first turn's last request ends on its tool result")
	}

	send("Second question")
	// The second turn's first loop call: the first after the first turn that
	// carries a conversation (the checks and the titler send one message).
	next := -1
	for i := firstCalls; i < fake.Calls() && next < 0; i++ {
		if len(fake.Sent(i)) > 1 {
			next = i
		}
	}
	if next < 0 {
		t.Fatal("the second turn made no model call")
	}
	started := wireBytes(t, fake.Sent(next))
	if len(started) < len(ended)+2 {
		t.Fatalf("the second turn sent %d messages, too few to hold the first turn's last request (%d), its reply and the new message", len(started), len(ended))
	}
	for i := range ended {
		if started[i] != ended[i] {
			t.Fatalf("the second turn's conversation differs from the first turn's last request at message %d of %d:\nwas %s\nnow %s", i+1, len(ended), ended[i], started[i])
		}
	}
	if reply := fake.Sent(next)[len(ended)]; reply.Role != "assistant" || !strings.HasPrefix(reply.Content, "Answer") {
		t.Errorf("after the first turn comes its reply, got %s %q", reply.Role, reply.Content)
	}
	if asked := fake.Sent(next)[len(started)-1]; asked.Role != "user" || !strings.Contains(asked.Content, "Second question") {
		t.Errorf("the new message comes last, got %s %q", asked.Role, asked.Content)
	}
	if first := fake.Sent(next)[0].Content; !strings.HasPrefix(first, "[Current date & time:") || !strings.Contains(first, "First question") {
		t.Errorf("the first turn's message replays as it was sent, stamp and all: %s", started[0])
	}

	// The page is never sent the model's copy.
	sess, _ := loadChatSession(udb, rec.ID, "s-replay")
	kept := 0
	for _, m := range sess.Messages {
		if len(m.Sent) > 0 {
			kept++
		}
		b, _ := json.Marshal(m)
		if strings.Contains(string(b), `"sent"`) {
			t.Errorf("a stored message's JSON carries the turn as sent: %s", b)
		}
	}
	if kept != 2 {
		t.Errorf("each reply keeps its turn as sent: %d of 2 did", kept)
	}
}

// What the thread keeps changes under a turn (trimmed, folded, a message
// stored between): its record then does not open with the person's message
// and the turn is rebuilt as before, never replayed in the wrong place.
func TestATurnWhoseRecordDoesNotLineUpIsRebuilt(t *testing.T) {
	sent := []Message{
		{Role: "user", Content: "[Current date & time: x]\n\nWhat is up?"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: "lookup", Args: map[string]any{"q": "up"}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "c1", Content: "sky"}}},
	}
	reply := ChatMessage{Role: "assistant", Content: "The sky.", Sent: sent,
		ToolCalls: []PersistedToolCall{{Name: "lookup", Args: map[string]any{"q": "up"}, Result: "sky"}}}

	got := toLLMMessages([]ChatMessage{{Role: "user", Content: "What is up?"}, reply})
	if len(got) != 4 || got[0].Content != sent[0].Content || got[1].ToolCalls[0].ID != "c1" || got[3].Content != "The sky." {
		t.Fatalf("a turn that lines up replays as sent, then its reply: %+v", got)
	}

	// The person's message was trimmed away: the reply stands alone.
	got = toLLMMessages([]ChatMessage{reply})
	if len(got) == 0 || got[0].Role != "assistant" || strings.Contains(got[0].Content, "Current date") {
		t.Errorf("a reply without its message rebuilds, never replays: %+v", got)
	}
	// Another message in the place of the person's.
	got = toLLMMessages([]ChatMessage{{Role: "user", Content: "Something else"}, reply})
	if got[0].Content != "Something else" || got[1].ToolCalls[0].ID == "c1" {
		t.Errorf("a record about another message rebuilds: %+v", got)
	}
	// A person's message stored between the turn and its reply.
	got = toLLMMessages([]ChatMessage{{Role: "user", Content: "What is up?"}, {Role: "user", Content: "hello?"}, reply})
	for _, m := range got {
		if strings.Contains(m.Content, "Current date") {
			t.Errorf("a turn split by another message rebuilds: %+v", got)
		}
	}
	// A note picked up mid-turn is inside the turn, and inside its record.
	got = toLLMMessages([]ChatMessage{{Role: "user", Content: "What is up?"}, {Role: "user", Content: "also down", NoteID: "n1"}, reply})
	if len(got) != 4 || got[0].Content != sent[0].Content {
		t.Errorf("a mid-turn note does not split the turn: %+v", got)
	}
}

// The stored copy is the turn as sent minus what the thread cannot or need
// not keep, and the request built from it cannot edit the stored copy.
func TestTheTurnAsSentIsKeptAndReplayedAsACopy(t *testing.T) {
	hist := []Message{
		{Role: "user", Content: "earlier"},
		{Role: "assistant", Content: "ok"},
		{Role: "user", Content: "[Current date & time: x]\n\nlook\n\nhint", Images: [][]byte{{1}}},
		{Role: "assistant", Reasoning: "thinking", ToolCalls: []ToolCall{{ID: "c1", Name: "lookup", Args: map[string]any{"n": 3}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "c1", Content: "found"}}},
		{Role: "assistant", Content: "Here it is."},
	}
	if sentTurn(hist, 2, "something else") != nil {
		t.Error("a history whose message at that place does not hold what was asked is not kept")
	}
	sent := sentTurn(hist, 2, "look")
	if len(sent) != 3 {
		t.Fatalf("kept from the person's message through the last request, without the answer: %d messages", len(sent))
	}
	if sent[0].Images != nil || sent[1].Reasoning != "" {
		t.Error("picture bytes and reasoning are not kept")
	}
	if _, isFloat := sent[1].ToolCalls[0].Args["n"].(float64); !isFloat {
		t.Error("arguments are kept as plain JSON values")
	}
	if hist[2].Images == nil || hist[3].Reasoning == "" {
		t.Error("keeping the turn must not edit the loop's history")
	}

	stored := []ChatMessage{{Role: "user", Content: "look"}, {Role: "assistant", Content: "Here it is.", Sent: sent}}
	req := toLLMMessages(stored)
	req[2].ToolResults[0].Content = "elided"
	req[1].ToolCalls[0].Args["n"] = 0
	if stored[1].Sent[2].ToolResults[0].Content != "found" || stored[1].Sent[1].ToolCalls[0].Args["n"] != float64(3) {
		t.Error("a request's edits reached the stored turn")
	}
}

// The same on a channel thread, which builds its history on its own path
// and used to replay only each message's words: the evening's six "differs
// from the last turn's" lines were all on one. The run-only additions (where
// the message came from, the stamp) and the tool round replay as sent.
func TestAChannelThreadsNextTurnStartsAsTheLastRequestEnded(t *testing.T) {
	df := newDispatchFixture(t,
		FakeTurn{ToolCalls: []ToolCall{{ID: "call-1", Name: "lookup_order", Args: map[string]any{"id": "7"}}}},
		FakeTurn{Content: "It shipped Tuesday."},
		FakeTurn{Content: "You're welcome.", Repeat: true},
	)
	turn := func(msg string) {
		df.run(AgentSyncRun{SubSessionID: "chan-replay", Message: msg, Kind: "channel", MessageSender: "Sam", SurfaceContext: "(arrived by text message)"})
	}
	turn("Where is order 7?")
	firstCalls := df.llm.Calls()
	last := -1
	for i := 0; i < firstCalls; i++ {
		for _, m := range df.llm.Sent(i) {
			if len(m.ToolResults) > 0 {
				last = i
			}
		}
	}
	if last < 0 {
		t.Fatalf("precondition: the first turn ran no tool round (%d calls)", firstCalls)
	}
	ended := wireBytes(t, df.llm.Sent(last))

	turn("Thanks")
	next := -1
	for i := firstCalls; i < df.llm.Calls() && next < 0; i++ {
		if len(df.llm.Sent(i)) > 1 {
			next = i
		}
	}
	if next < 0 {
		t.Fatal("the second turn made no model call")
	}
	started := wireBytes(t, df.llm.Sent(next))
	if len(started) < len(ended)+2 {
		t.Fatalf("the second turn sent %d messages, too few to hold the first turn's last request (%d), its reply and the new message", len(started), len(ended))
	}
	for i := range ended {
		if started[i] != ended[i] {
			t.Fatalf("the second turn's conversation differs from the first turn's last request at message %d of %d:\nwas %s\nnow %s", i+1, len(ended), ended[i], started[i])
		}
	}
	if !strings.Contains(started[0], "arrived by text message") {
		t.Errorf("the first message replays with what the run added to it: %s", started[0])
	}
}

// A turn is what the loop added from its live message on: found where the
// caller put it, found again by its words when the loop folded the history
// ahead of it, and nothing when it is gone, never the history before it.
func TestATurnIsWhatTheLoopAddedFromItsMessage(t *testing.T) {
	hist := []Message{
		{Role: "user", Content: "earlier"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "old", Name: "lookup"}}},
		{Role: "assistant", Content: "earlier reply"},
		{Role: "user", Content: "[stamp]\n\nnow"},
		{Role: "assistant", Content: "answer"},
	}
	if got := thisTurn(hist, 3, "now"); len(got) != 2 || got[1].Content != "answer" {
		t.Errorf("at its place: %+v", got)
	}
	folded := append([]Message{{Role: "user", Content: "summary"}}, hist[3:]...)
	if got := thisTurn(folded, 3, "now"); len(got) != 2 || got[0].Content != "[stamp]\n\nnow" {
		t.Errorf("after a fold: %+v", got)
	}
	if got := thisTurn(hist[:3], 3, "now"); got != nil {
		t.Errorf("a turn that is not there: %+v", got)
	}
}
