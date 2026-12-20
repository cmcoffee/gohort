package core

// The watch exists to turn "the cache is being invalidated somehow" into
// a name, a byte offset, and a cost. Its value is entirely in what the
// line SAYS, so that is what these test.

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func captureLog(t *testing.T) *[]string {
	t.Helper()
	var lines []string
	prev := Log
	Log = func(v ...any) {
		if len(v) > 0 {
			if f, ok := v[0].(string); ok {
				lines = append(lines, fmt.Sprintf(f, v[1:]...))
				return
			}
		}
	}
	t.Cleanup(func() { Log = prev })
	return &lines
}

func TestWatchIsSilentWhenThePrefixHolds(t *testing.T) {
	lines := captureLog(t)
	ctx := WithPromptTurn(context.Background(), "", "turn-stable")
	tools := []Tool{{Name: "a"}, {Name: "b"}}
	for i := 0; i < 5; i++ {
		WatchPromptPrefix(ctx, "SYSTEM PROMPT", tools)
	}
	if len(*lines) != 0 {
		t.Errorf("a stable prefix should say nothing — that is the healthy case:\n%v", *lines)
	}
}

func TestWatchNamesAToolCatalogChange(t *testing.T) {
	lines := captureLog(t)
	ctx := WithPromptTurn(context.Background(), "", "turn-tools")
	WatchPromptPrefix(ctx, "SYS", []Tool{{Name: "search"}, {Name: "read"}})
	WatchPromptPrefix(ctx, "SYS", []Tool{{Name: "search"}, {Name: "read"}, {Name: "load_tool_x"}})

	if len(*lines) != 1 {
		t.Fatalf("expected exactly one line: %v", *lines)
	}
	got := (*lines)[0]
	// The name of the arrival is the whole point — it is what somebody
	// greps for to find the code that added it.
	if !strings.Contains(got, "+load_tool_x") {
		t.Errorf("the line must name what arrived: %s", got)
	}
	// And it must say why a tool change is the expensive one.
	if !strings.Contains(got, "entire conversation are re-written") {
		t.Errorf("the line should say what it costs: %s", got)
	}
}

func TestWatchLocatesASystemPromptChange(t *testing.T) {
	lines := captureLog(t)
	ctx := WithPromptTurn(context.Background(), "", "turn-system")
	base := "You are helpful.\nPHASE: triage\n" + strings.Repeat("x", 2000)
	moved := "You are helpful.\nPHASE: verify\n" + strings.Repeat("x", 2000)
	WatchPromptPrefix(ctx, base, nil)
	WatchPromptPrefix(ctx, moved, nil)

	if len(*lines) != 1 {
		t.Fatalf("expected one line: %v", *lines)
	}
	got := (*lines)[0]
	// The byte offset is the payload: it says how much of the prefix
	// survived, and the snippet says which block moved.
	if !strings.Contains(got, "byte 24") {
		t.Errorf("should locate the divergence precisely: %s", got)
	}
	if !strings.Contains(got, "triage") || !strings.Contains(got, "verify") {
		t.Errorf("should show what it was and what it became: %s", got)
	}
	if !strings.Contains(got, "re-written this call") {
		t.Errorf("should state the consequence: %s", got)
	}
}

// Two turns running at once must not read as one turn changing.
func TestWatchKeepsTurnsApart(t *testing.T) {
	lines := captureLog(t)
	a := WithPromptTurn(context.Background(), "", "turn-a")
	b := WithPromptTurn(context.Background(), "", "turn-b")
	WatchPromptPrefix(a, "SYSTEM A", []Tool{{Name: "x"}})
	WatchPromptPrefix(b, "SYSTEM B", []Tool{{Name: "y"}})
	WatchPromptPrefix(a, "SYSTEM A", []Tool{{Name: "x"}})
	WatchPromptPrefix(b, "SYSTEM B", []Tool{{Name: "y"}})
	if len(*lines) != 0 {
		t.Errorf("interleaved turns were compared against each other:\n%v", *lines)
	}
}

// An unlabelled caller pays nothing and hears nothing.
func TestWatchIsOffWithoutALabel(t *testing.T) {
	lines := captureLog(t)
	WatchPromptPrefix(context.Background(), "A", []Tool{{Name: "x"}})
	WatchPromptPrefix(context.Background(), "B", []Tool{{Name: "y"}})
	if len(*lines) != 0 {
		t.Errorf("the watch fired for a caller that never opted in:\n%v", *lines)
	}
}

// A new conversation is compared with its family's last call, and the line
// says which way it went: the same prefix, or what moved first.
func TestWatchComparesANewConversationWithTheLast(t *testing.T) {
	tools := []Tool{{Name: "search", Description: "Search the web."}, {Name: "read", Description: "Read a page."}}
	first := func(family, conv string, system string, tools []Tool) string {
		lines := captureLog(t)
		WatchPromptPrefix(WithPromptTurn(context.Background(), family, conv), system, tools)
		return strings.Join(*lines, "\n")
	}
	first("agent=w", "w-1", "SYSTEM", tools)

	if got := first("agent=w", "w-2", "SYSTEM", tools); !strings.Contains(got, "same system prompt and tools") {
		t.Errorf("an unchanged prefix must say so, pointing at the server's cache: %q", got)
	}
	more := append(append([]Tool{}, tools...), Tool{Name: "from_client_files"})
	if got := first("agent=w", "w-3", "SYSTEM", more); !strings.Contains(got, "TOOLS CHANGED (2 → 3 +from_client_files)") {
		t.Errorf("an added tool must be named: %q", got)
	}
	reworded := []Tool{{Name: "search", Description: "Search the web. Now at 07:01."}, {Name: "read", Description: "Read a page."}, {Name: "from_client_files"}}
	if got := first("agent=w", "w-4", "SYSTEM", reworded); !strings.Contains(got, "TOOL SCHEMAS CHANGED search") || strings.Contains(got, "read") {
		t.Errorf("a reworded tool, and only it, must be named: %q", got)
	}
	if got := first("agent=w", "w-5", "SYSTEM, now longer", reworded); !strings.Contains(got, "SYSTEM PROMPT CHANGED at byte 6 of 18") {
		t.Errorf("a changed system prompt must be located: %q", got)
	}
	swapped := []Tool{reworded[1], reworded[0], reworded[2]}
	if got := first("agent=w", "w-6", "SYSTEM, now longer", swapped); !strings.Contains(got, "TOOLS REORDERED") {
		t.Errorf("a reordered catalog must say so: %q", got)
	}
	// Another family, and an unlabelled one, are not compared with this one.
	if got := first("agent=other", "o-1", "ELSEWHERE", nil); got != "" {
		t.Errorf("a family's first conversation has nothing to compare with: %q", got)
	}
	if got := first("", "x-1", "ELSEWHERE", nil); got != "" {
		t.Errorf("a turn with no family is compared within itself only: %q", got)
	}
}

// A new conversation is compared with the last conversation's FIRST call: a
// tool loaded partway through one belongs to it alone, and comparing with its
// last call reported "TOOLS CHANGED (82 → 81)" for a catalog that had not.
func TestWatchComparesConversationsByTheirFirstCalls(t *testing.T) {
	lines := captureLog(t)
	a := WithPromptTurn(context.Background(), "agent=k", "k-1")
	WatchPromptPrefix(a, "SYS", []Tool{{Name: "x"}})
	WatchPromptPrefix(a, "SYS", []Tool{{Name: "x"}, {Name: "recall_about"}}) // loaded mid-conversation
	*lines = nil
	WatchPromptPrefix(WithPromptTurn(context.Background(), "agent=k", "k-2"), "SYS", []Tool{{Name: "x"}})
	if got := strings.Join(*lines, "\n"); !strings.Contains(got, "same system prompt") {
		t.Errorf("a tool loaded during the last conversation must not read as a change: %q", got)
	}
}

// One turn runs several agent loops (the agent's own, a machine step, an
// agent it hands work to), each with its own prefix and its own cache. The
// watch compares a call with the same loop's last one: compared by turn, a
// step starting on its own tools read as the agent's catalog losing them, and
// back again when the agent's loop resumed. Seen live as hundreds of changes
// that cost nothing. A change inside one loop is still named, and a new
// conversation is compared with its family's last once, not per loop.
func TestWatchComparesALoopWithItselfOnly(t *testing.T) {
	lines := captureLog(t)
	turn := WithPromptTurn(context.Background(), "agent=z", "z-turn")
	agent, step := withPromptLoop(turn), withPromptLoop(turn)
	big := []Tool{{Name: "a"}, {Name: "b"}, {Name: "c"}}
	small := []Tool{{Name: "step_only"}}
	WatchPromptPrefix(agent, "AGENT", big)
	WatchPromptPrefix(step, "STEP", small)
	WatchPromptPrefix(agent, "AGENT", big)
	WatchPromptPrefix(step, "STEP", small)
	if len(*lines) != 0 {
		t.Fatalf("two loops of one turn were compared with each other:\n%v", *lines)
	}
	WatchPromptPrefix(agent, "AGENT", []Tool{big[1], big[0], big[2]})
	if got := strings.Join(*lines, "\n"); !strings.Contains(got, "TOOL ORDER CHANGED (3 tools, same set)") || !strings.Contains(got, "loop") {
		t.Errorf("a reorder inside a loop must be named, with its loop: %q", got)
	}
	*lines = nil
	WatchPromptPrefix(step, "STEP", append(small, Tool{Name: "made_mid_turn"}))
	if got := strings.Join(*lines, "\n"); !strings.Contains(got, "TOOL CATALOG CHANGED (1 → 2 +made_mid_turn)") {
		t.Errorf("a change inside a loop must be named: %q", got)
	}
	// The next conversation is compared with the family's last at its first
	// call, and its second loop is not compared again.
	*lines = nil
	next := WithPromptTurn(context.Background(), "agent=z", "z-turn-2")
	WatchPromptPrefix(withPromptLoop(next), "AGENT", big)
	WatchPromptPrefix(withPromptLoop(next), "STEP", small)
	if n := strings.Count(strings.Join(*lines, "\n"), "a new conversation"); n != 1 {
		t.Errorf("a new conversation was compared with its family's last %d times:\n%v", n, *lines)
	}
}

// RunAgentLoop is a loop of its own: its calls are not compared with a call
// the turn made outside it.
func TestAnAgentLoopIsWatchedOnItsOwn(t *testing.T) {
	lines := captureLog(t)
	ctx := WithPromptTurn(context.Background(), "", "turn-own-loop")
	WatchPromptPrefix(ctx, "OUTSIDE THE LOOP", []Tool{{Name: "outer"}})
	app := &AppCore{LLM: &FakeLLM{Turns: []FakeTurn{{Content: "done", Repeat: true}}}}
	probe := AgentToolDef{Tool: Tool{Name: "probe", Description: "p"}, Handler: func(context.Context, map[string]any) (string, error) { return "ok", nil }}
	if _, _, err := app.RunAgentLoop(ctx, []Message{{Role: "user", Content: "go"}},
		AgentLoopConfig{SystemPrompt: "IN THE LOOP", Tools: []AgentToolDef{probe}, MaxRounds: 2, Stream: func(string) {}}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(*lines, "\n"); strings.Contains(got, "CHANGED") {
		t.Errorf("the loop's call was compared with the turn's call outside it:\n%s", got)
	}
	// And it was watched, under a loop of this turn.
	prefixWatchMu.Lock()
	watched := false
	for k := range prefixWatch {
		watched = watched || strings.HasPrefix(k, "turn-own-loop loop ")
	}
	prefixWatchMu.Unlock()
	if !watched {
		t.Error("the loop's call was not watched")
	}
}

// Outside a loop, a call is compared with the same caller's last call in the
// turn: one-off calls (a guardrail check, a judge) each have a prompt of
// their own, and compared by turn they read as one prompt rewritten on every
// call. The non-streaming calls are watched as the streamed ones are, for a
// channel or scheduled turn that does not stream.
func TestOneOffCallsAreWatchedByCaller(t *testing.T) {
	lines := captureLog(t)
	ctx := WithPromptTurn(context.Background(), "", "turn-one-offs")
	app := &AppCore{LLM: &FakeLLM{Turns: []FakeTurn{{Content: "ok", Repeat: true}}}}
	msgs := []Message{{Role: "user", Content: "judge this"}}
	app.WorkerChat(ctx, msgs, WithRouteKey("app.test.warden"), WithSystemPrompt("WARDEN RULES"))
	app.WorkerChat(ctx, msgs, WithRouteKey("app.test.judge"), WithSystemPrompt("JUDGE RUBRIC"))
	app.WorkerChat(ctx, msgs, WithRouteKey("app.test.warden"), WithSystemPrompt("WARDEN RULES"))
	if len(*lines) != 0 {
		t.Fatalf("two callers' one-off calls were compared with each other:\n%v", *lines)
	}
	app.WorkerChat(ctx, msgs, WithRouteKey("app.test.warden"), WithSystemPrompt("WARDEN RULES, reworded"))
	if got := strings.Join(*lines, "\n"); !strings.Contains(got, "route app.test.warden call 3: SYSTEM PROMPT CHANGED") {
		t.Errorf("a caller's own prompt changing within a turn must be named:\n%s", got)
	}
	// The lead's non-streaming path is watched too.
	*lines = nil
	lead := WithPromptTurn(context.Background(), "", "turn-lead")
	app.LeadChat(lead, msgs, WithSystemPrompt("LEAD BRIEF"))
	app.LeadChat(lead, msgs, WithSystemPrompt("LEAD BRIEF, reworded"))
	if got := strings.Join(*lines, "\n"); !strings.Contains(got, "turn-lead call 2: SYSTEM PROMPT CHANGED") {
		t.Errorf("a lead call is not watched:\n%s", got)
	}
}

// Inside a loop, a call is compared with the same caller's: a tool the loop
// runs can make a call of its own on the loop's context, with no tools and no
// system prompt, and it is not the loop's catalog and prompt going and coming
// back.
func TestALoopsSideCallIsNotTheLoopChanging(t *testing.T) {
	lines := captureLog(t)
	turn := WithPromptTurn(context.Background(), "", "turn-side-call")
	loop := withPromptLoop(turn)
	app := &AppCore{LLM: &FakeLLM{Turns: []FakeTurn{{Content: "ok", Repeat: true}}}}
	msgs := []Message{{Role: "user", Content: "go"}}
	tools := []Tool{{Name: "fetch_url"}, {Name: "web_search"}}
	app.WorkerChat(loop, msgs, WithRouteKey("app.test.worker"), WithSystemPrompt("AGENT"), WithTools(tools))
	app.WorkerChat(loop, msgs) // the notes tool's own call: unnamed, bare
	app.WorkerChat(loop, msgs, WithRouteKey("app.test.worker"), WithSystemPrompt("AGENT"), WithTools(tools))
	app.WorkerChat(loop, msgs, WithRouteKey("app.test.lead"), WithSystemPrompt("AGENT, for the lead"), WithTools(tools))
	app.WorkerChat(loop, msgs, WithRouteKey("app.test.worker"), WithSystemPrompt("AGENT"), WithTools(tools))
	if len(*lines) != 0 {
		t.Fatalf("a side call or the lead in a loop was compared with the loop's worker calls:\n%v", *lines)
	}
	app.WorkerChat(loop, msgs, WithRouteKey("app.test.worker"), WithSystemPrompt("AGENT, reworded"), WithTools(tools))
	if got := strings.Join(*lines, "\n"); !strings.Contains(got, "loop ") || !strings.Contains(got, "route app.test.worker call 4: SYSTEM PROMPT CHANGED") {
		t.Errorf("the loop's own prompt changing must still be named, with its loop and caller:\n%s", got)
	}
}

// A turn's first call is compared with what the same caller's last call in
// the previous turn sent: a turn that sends the last one's conversation and
// adds to it is quiet, and one that sends an earlier message differently is
// named at that message, since nothing past it can be read from the cache.
func TestATurnIsComparedWithTheLastTurnsConversation(t *testing.T) {
	lines := captureLog(t)
	session := WithPromptTurn(context.Background(), "agent=c", "agent=c session=s1")
	app := &AppCore{LLM: &FakeLLM{Turns: []FakeTurn{{Content: "ok", Repeat: true}}}}
	opts := []ChatOption{WithRouteKey("app.test.worker"), WithSystemPrompt("AGENT"), WithTools([]Tool{{Name: "search"}})}
	stamped := Message{Role: "user", Content: "[Current date & time: Sat]\n\nfind the ticket"}
	plain := Message{Role: "user", Content: "find the ticket"}
	call := Message{Role: "assistant", ToolCalls: []ToolCall{{ID: "toolu_1", Name: "search"}}}
	result := Message{Role: "user", ToolResults: []ToolResult{{ID: "toolu_1", Content: "TICKET-1"}}}
	reply := Message{Role: "assistant", Content: "Found TICKET-1."}
	next := Message{Role: "user", Content: "and the next"}

	turn1 := withPromptLoop(session)
	app.WorkerChat(turn1, []Message{stamped}, opts...)
	app.WorkerChat(turn1, []Message{stamped, call, result}, opts...)
	// Calls within one turn are not compared this way.
	if len(*lines) != 0 {
		t.Fatalf("one turn's own calls were reported:\n%v", *lines)
	}

	// The next turn sends all of that and adds to it: quiet.
	app.WorkerChat(withPromptLoop(session), []Message{stamped, call, result, reply, next}, opts...)
	if len(*lines) != 0 {
		t.Fatalf("a turn that adds to the last one's conversation was reported:\n%v", *lines)
	}

	// The second turn of a session as orchestrate sends it today: the first
	// message went out stamped and comes back plain. Named at message 1.
	app.WorkerChat(withPromptLoop(session), []Message{plain, call, result, reply, next}, opts...)
	got := strings.Join(*lines, "\n")
	if !strings.Contains(got, "differs from the last turn's at message 1 of 5 (user)") || !strings.Contains(got, "Current date") {
		t.Errorf("a turn that sent its first message differently must be named at it, with what was there:\n%s", got)
	}

	// And a later message the same way, with how much followed it.
	*lines = nil
	app.WorkerChat(withPromptLoop(session), []Message{plain, call, result, reply, stamped, call, result}, opts...)
	app.WorkerChat(withPromptLoop(session), []Message{plain, call, result, reply, plain, call, result, reply, next}, opts...)
	got = strings.Join(*lines, "\n")
	if !strings.Contains(got, "at message 5 of 7 (user)") || !strings.Contains(got, "bytes after it are written again") {
		t.Errorf("a later message sent differently must be named at it:\n%s", got)
	}

	// An agent sent on its own task in the same session, on its own tools,
	// opens another conversation: not a turn of this one.
	*lines = nil
	app.WorkerChat(withPromptLoop(session), []Message{{Role: "user", Content: "brief for the scout"}},
		WithRouteKey("app.test.worker"), WithSystemPrompt("SCOUT"), WithTools([]Tool{{Name: "fetch"}}))
	if len(*lines) != 0 {
		t.Errorf("another conversation in the session was compared as a turn:\n%v", *lines)
	}
}

// The system prompt is compared turn to turn as well: a saved fact or a
// working note written between turns used to change it, and with it the
// whole conversation after it.
func TestATurnsSystemPromptIsComparedWithTheLastTurns(t *testing.T) {
	lines := captureLog(t)
	session := WithPromptTurn(context.Background(), "agent=d", "agent=d session=s1")
	app := &AppCore{LLM: &FakeLLM{Turns: []FakeTurn{{Content: "ok", Repeat: true}}}}
	ask := Message{Role: "user", Content: "hello"}
	with := func(sys string) []ChatOption {
		return []ChatOption{WithRouteKey("app.test.worker"), WithSystemPrompt(sys), WithTools([]Tool{{Name: "search"}})}
	}
	app.WorkerChat(withPromptLoop(session), []Message{ask}, with("RULES\n## Working notes\n- one")...)
	app.WorkerChat(withPromptLoop(session), []Message{ask, {Role: "assistant", Content: "hi"}, ask}, with("RULES\n## Working notes\n- one")...)
	if len(*lines) != 0 {
		t.Fatalf("a turn with the same system prompt was reported:\n%v", *lines)
	}
	app.WorkerChat(withPromptLoop(session), []Message{ask, {Role: "assistant", Content: "hi"}, ask}, with("RULES\n## Working notes\n- two")...)
	got := strings.Join(*lines, "\n")
	if !strings.Contains(got, "system prompt differs from the last turn's at byte") || !strings.Contains(got, `Was "one", now "two"`) {
		t.Errorf("a turn whose system prompt changed must be named at the byte, with what was there:\n%s", got)
	}
}
