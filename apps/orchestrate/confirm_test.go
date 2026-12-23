package orchestrate

import (
	"bytes"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/snugforge/kvlite"
)

// appToolConfirmation is what decides whether a host-app tool stops for the
// user, so it has to be exact about which names it claims.
func TestAppToolConfirmationMatchesOnlyDeclaringTools(t *testing.T) {
	turn := &chatTurn{appTools: []AgentToolDef{
		{Tool: Tool{Name: "run"}, Confirmation: &ToolConfirmation{Prompt: "Run a command in demo?"}},
		{Tool: Tool{Name: "read_file"}},
		{Tool: Tool{Name: "padded"}, Confirmation: &ToolConfirmation{Prompt: "   "}},
	}}
	if got := turn.appToolConfirmation("run"); !got.Asks() || got.Prompt != "Run a command in demo?" {
		t.Fatalf("declaring tool got %+v", got)
	}
	if turn.appToolConfirmation("read_file").Asks() {
		t.Fatal("a tool that did not opt in is gated")
	}
	if turn.appToolConfirmation("nonesuch").Asks() {
		t.Fatal("an unknown name is gated")
	}
	// A whitespace-only prompt is not a question; treating it as one would
	// park the loop behind an empty card.
	if turn.appToolConfirmation("padded").Asks() {
		t.Fatal("a whitespace-only prompt was honored as a question")
	}
}

// A nil turn must answer "no prompt" rather than panicking: confirmFuncFor is
// handed to worker loops too, and a nil receiver there would take down a run.
func TestAppToolConfirmationNilTurn(t *testing.T) {
	var turn *chatTurn
	if turn.appToolConfirmation("run").Asks() {
		t.Fatal("a nil turn reported a gated tool")
	}
}

// The whole point of the escalation is that nobody watching means nobody
// approving. A run with no SSE writer must DENY, not fall through to allow.
func TestEscalationFailsClosedWithoutAViewer(t *testing.T) {
	turn := &chatTurn{user: "u"} // sse is nil — a headless dispatch
	allowed := turn.escalateToolConfirm(toolConfirmRequest{
		tool:    "run",
		prompt:  "Run a command in demo?",
		detail:  "command: rm -rf build",
		because: "the run tool requires approval for each call",
	})
	if allowed {
		t.Fatal("an unattended run was auto-approved")
	}
}

// confirmFuncFor is the policy in one place: a declaring app tool escalates,
// and anything else keeps the pre-existing always-allow behavior. Checked
// through the real hook rather than the helper, because it is the ORDER of
// those two branches that decides which sentence a user reads.
func TestConfirmFuncEscalatesAppToolsAndAllowsTheRest(t *testing.T) {
	turn := &chatTurn{user: "u", appTools: []AgentToolDef{
		{Tool: Tool{Name: "delete_file"}, Confirmation: &ToolConfirmation{Prompt: "Delete a file from demo?"}},
		{Tool: Tool{Name: "read_file"}},
	}}
	confirm := turn.confirmFuncFor(nil)

	// The declaring tool reaches the escalation, which (no viewer) denies.
	// A "true" here would mean the branch was never taken.
	if confirm("delete_file", "path: x.go") {
		t.Fatal("a tool with a ConfirmPrompt was allowed without asking")
	}
	// A non-declaring, non-credential tool is untouched by this change.
	if !confirm("read_file", "path: x.go") {
		t.Fatal("an ordinary tool started prompting")
	}
	if !confirm("some_unrelated_tool", "") {
		t.Fatal("a tool outside the app set started prompting")
	}
}

// The card the user sees must carry the tool's own sentence, not a generated
// one — that is the entire reason the field holds prose.
func TestEscalationCardCarriesTheDeclaredPrompt(t *testing.T) {
	buf := &syncBuf{}
	turn := &chatTurn{user: "u", sse: &sseWriter{live: buf}}

	// Answer the escalation as soon as it parks, so the test does not sit on
	// the five-minute timeout. Deny, because what is asserted is the CARD.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			answered := false
			toolConfirms.Range(func(k, v any) bool {
				p := v.(*pendingToolConfirm)
				if p.user == "u" {
					toolConfirms.Delete(k)
					p.ch <- false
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
	}()

	if turn.escalateToolConfirm(toolConfirmRequest{
		tool: "run", prompt: "Run a command in demo?", detail: "command: go build ./...",
		because: "the run tool requires approval for each call",
	}) {
		t.Fatal("a denied call reported as allowed")
	}
	<-done

	out := buf.String()
	if !strings.Contains(out, "Run a command in demo?") {
		t.Fatalf("the card did not carry the tool's declared sentence:\n%s", out)
	}
	if !strings.Contains(out, "go build ./...") {
		t.Fatalf("the card did not show what would run:\n%s", out)
	}
	if !strings.Contains(out, "\"kind\":\"confirm\"") {
		t.Fatalf("no confirm frame was emitted:\n%s", out)
	}
}

// syncBuf is a writer the escalation can stream into from its own goroutine
// while the test reads it from another.
type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A confirmation scoped to one action of a grouped tool stops that action and
// no other: the delete asks, the get runs. Unattended, the delete is denied
// rather than allowed, as every confirmation is.
func TestAConfirmationScopedToOneActionStopsOnlyThatAction(t *testing.T) {
	// tool_def's own delete asks through the change approval, so it is not
	// asked here too (two clicks for one delete); a scoped spec stands in.
	if spec := frameworkToolConfirmations["tool_def"]; spec != nil {
		t.Fatalf("tool_def delete is asked twice: %+v", spec)
	}
	spec := &ToolConfirmation{Prompt: "Delete this tool?", Action: "delete", GrantArg: "name", NeverRemember: true}
	frameworkToolConfirmations["tool_def"] = spec
	t.Cleanup(func() { delete(frameworkToolConfirmations, "tool_def") })
	if !confirmationCoversCall(spec, "action: delete\nname: post_news") {
		t.Fatal("the delete call is covered")
	}
	if confirmationCoversCall(spec, "action: get\nname: post_news") {
		t.Fatal("a get is not the delete's question")
	}
	if !confirmationCoversCall(&ToolConfirmation{Prompt: "Run?"}, "anything: x") {
		t.Fatal("an unscoped confirmation covers every call")
	}
	turn := &chatTurn{user: "u"} // nobody watching
	confirm := turn.confirmFuncFor(&ToolSession{Username: "u"})
	if confirm("tool_def", "action: delete\nname: post_news") {
		t.Fatal("an unattended delete was approved")
	}
	if !confirm("tool_def", "action: get\nname: post_news") {
		t.Fatal("a get must not be held by the delete's question")
	}
}

// A tool call's approval card carries the call's arguments whole, for its
// Code Review, though the detail shown is cut; a question asked in chat is
// not code and carries none.
func TestAToolCardCarriesItsCallForCodeReview(t *testing.T) {
	answer := func(user string) {
		for i := 0; i < 500; i++ {
			done := false
			toolConfirms.Range(func(k, v any) bool {
				if p := v.(*pendingToolConfirm); p.user == user {
					toolConfirms.Delete(k)
					p.resolve("yes0")
					done = true
					return false
				}
				return true
			})
			if done {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	allows := map[string]bool{"yes0": true}
	actions := []map[string]any{{"label": "Allow", "value": "yes0"}}

	buf := &syncBuf{}
	turn := &chatTurn{user: "reviewer", sse: &sseWriter{live: buf}}
	args := `{"command": "` + strings.Repeat("echo step; ", 80) + `rm -rf /tmp/build"}`
	go answer("reviewer")
	turn.parkConfirm(toolConfirmRequest{tool: "run_shell", prompt: "Run it?", detail: args, because: "asks"}, actions, allows)
	out := buf.String()
	if !strings.Contains(out, `"code":`) || !strings.Contains(out, "rm -rf /tmp/build") || !strings.Contains(out, "a call to the run_shell tool") {
		t.Errorf("the card does not carry the whole call for its Code Review:\n%s", out)
	}

	buf = &syncBuf{}
	turn = &chatTurn{user: "asked", sse: &sseWriter{live: buf}}
	go answer("asked")
	turn.askInChat("Go ahead?", "it will take a minute", []string{"Yes"})
	if strings.Contains(buf.String(), `"code":`) {
		t.Errorf("a question card carries code:\n%s", buf.String())
	}
}

// answerNextCardPicking answers the next card asked of user with value and
// the ids left ticked on its checklist, the way the page's POST does.
func answerNextCardPicking(t *testing.T, user, value string, picked []string) chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 500; i++ {
			var id string
			toolConfirms.Range(func(k, v any) bool {
				if p := v.(*pendingToolConfirm); p.user == user {
					id = k.(string)
					return false
				}
				return true
			})
			if id != "" {
				T := &OrchestrateApp{}
				if _, err := T.answerToolConfirm(&jsonapi.Call{User: user}, confirmAnswer{ID: id, Value: value, Picked: picked}); err != nil {
					t.Errorf("answer: %v", err)
				}
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	return done
}

// A card with a checklist shows its items, and a yes runs on what was left
// ticked: held to the ids the card listed, never one it did not, and with
// nothing ticked it is a no.
func TestACardsChecklistNarrowsTheCallAndNeverWidensIt(t *testing.T) {
	items := []confirmItem{
		{ID: "m1", Fields: []string{"Invoice", "billing@example.com"}, Ticked: true},
		{ID: "m2", Fields: []string{"Lunch?", "pat@example.com"}, Ticked: true},
		{ID: "m3", Note: "not found", Ticked: false},
	}
	ask := func(value string, picked []string) ([]string, bool, string) {
		buf := &syncBuf{}
		turn := &chatTurn{user: "picker", sse: &sseWriter{live: buf}}
		var kept []string
		done := answerNextCardPicking(t, "picker", value, picked)
		ok := turn.escalateToolConfirm(toolConfirmRequest{tool: "mail_delete", prompt: "Allow mail_delete?",
			because: "asks", items: items, picked: &kept})
		<-done
		return kept, ok, buf.String()
	}

	kept, ok, frames := ask("allow", []string{"m2", "m9", "m2"})
	if !ok || len(kept) != 1 || kept[0] != "m2" {
		t.Errorf("kept %v (ok %v), want only m2: an id the card did not list (m9) must not run", kept, ok)
	}
	if !strings.Contains(frames, `"items":[{"id":"m1","fields":["Invoice","billing@example.com"],"ticked":true}`) {
		t.Errorf("the card did not carry its checklist: %s", frames)
	}
	if !strings.Contains(frames, `"with_items":true`) || strings.Count(frames, `"with_items":true`) != 1 {
		t.Errorf("Allow once should carry the ticks and Deny should not: %s", frames)
	}
	if !strings.Contains(frames, `"label":"Allowed: 1 of 3","picked":["m2"]`) {
		t.Errorf("the settled card should say what was kept: %s", frames)
	}

	kept, ok, frames = ask("allow", []string{})
	if ok || kept != nil {
		t.Errorf("nothing ticked ran (ok %v, kept %v): it must be a no", ok, kept)
	}
	if !strings.Contains(frames, `"label":"Nothing ticked"`) {
		t.Errorf("a yes with nothing ticked should be stamped as such: %s", frames)
	}

	// An answer from a page that cannot show the checklist is a yes to what
	// the card started with ticked, never to the item marked unticked.
	kept, ok, _ = ask("allow", nil)
	if !ok || strings.Join(kept, ",") != "m1,m2" {
		t.Errorf("an answer without ticks kept %v (ok %v), want m1,m2", kept, ok)
	}

	if kept, ok, _ = ask("deny", []string{"m1"}); ok || kept != nil {
		t.Errorf("Deny ran %v", kept)
	}
}

// A toolbox action set to Ask whose owner chose a read to show what it acts
// on: the card lists the call's items from that read, and on Allow the call
// the loop runs is narrowed to what stayed ticked, its reply starting with
// what was kept out.
func TestAnAskedToolboxCallRunsOnlyOnWhatStayedTicked(t *testing.T) {
	ws, err := os.MkdirTemp("/var/tmp", "gohort-checklist-")
	if err != nil {
		t.Skipf("no writable dir outside /tmp: %v", err)
	}
	defer os.RemoveAll(ws)
	reply := `[{"id":"m1","subject":"Invoice"},{"id":"m2","subject":"Lunch?"},{"id":"m3","subject":"Receipt"}]`
	box := &TempTool{
		Name: "mailbox", Description: "mail", Mode: TempToolModeToolbox, ConfirmInChat: true,
		Actions: []TempToolAction{
			{Name: "delete", Description: "deletes messages", Method: "DELETE", URLTemplate: "https://mail.example.com/m",
				Params:    map[string]ToolParam{"ids": {Type: "array", Items: &ToolParam{Type: "string"}}},
				CheckWith: "get", CheckItems: "ids"},
			{Name: "get", Description: "shows messages", Reads: true, CommandTemplate: "printf '%s' '" + reply + "'",
				Params: map[string]ToolParam{"ids": {Type: "array", Items: &ToolParam{Type: "string"}}}},
		},
	}
	sess := &ToolSession{Username: "picker", ChatSessionID: "s1", DB: &DBase{Store: kvlite.MemStore()}, WorkspaceDir: ws}
	if err := sess.AppendTempTool(box); err != nil {
		t.Fatal(err)
	}
	buf := &syncBuf{}
	turn := &chatTurn{user: "picker", sse: &sseWriter{live: buf}}
	args := map[string]any{"action": "delete", "ids": []any{"m1", "m2", "m3"}}
	turn.noteConfirming("mailbox", args)
	confirm := turn.confirmFuncForAsks(sess, func(string) bool { return false })
	done := answerNextCardPicking(t, "picker", "allow", []string{"m1", "m3"})
	if !confirm("mailbox", "action: delete\nids: [m1 m2 m3]") {
		t.Fatalf("the allow was not taken: %s", buf.String())
	}
	<-done
	if !strings.Contains(buf.String(), `"fields":["Lunch?"]`) {
		t.Errorf("the card did not list the read's rows: %s", buf.String())
	}
	if got := args["ids"].([]any); len(got) != 2 || got[0] != "m1" || got[1] != "m3" {
		t.Errorf("the call runs on %v, want m1 and m3", got)
	}
	out := turn.withChecklistNote("mailbox", args, "deleted")
	if !strings.HasPrefix(out, "Ran on 2 of the 3 items in ids") || !strings.Contains(out, "(m2)") || !strings.HasSuffix(out, "deleted") {
		t.Errorf("reply %q", out)
	}
	if again := turn.withChecklistNote("mailbox", args, "deleted"); again != "deleted" {
		t.Errorf("the note was given twice: %q", again)
	}

	// A read that cannot be drawn: the ordinary card, saying why, and the
	// call untouched.
	box.Actions[1].CommandTemplate = "printf 'not json'"
	buf = &syncBuf{}
	turn = &chatTurn{user: "picker", sse: &sseWriter{live: buf}}
	args = map[string]any{"action": "delete", "ids": []any{"m1", "m2"}}
	turn.noteConfirming("mailbox", args)
	done = answerNextCardPicking(t, "picker", "allow", nil)
	if !turn.confirmFuncForAsks(sess, func(string) bool { return false })("mailbox", "") {
		t.Fatal("the allow was not taken")
	}
	<-done
	if strings.Contains(buf.String(), `"items"`) || !strings.Contains(buf.String(), "No list of what it acts on: get did not reply with JSON") {
		t.Errorf("want the ordinary card with the reason: %s", buf.String())
	}
	if got := args["ids"].([]any); len(got) != 2 {
		t.Errorf("an ordinary card changed the call: %v", got)
	}
}

// An agent this one sent decides its reach calls on its own In chat row: the
// sender's Always allow does not wave it through, and Always allow on its card
// sets its own row, not the sender's.
func TestASentAgentsReachIsDecidedOnItsOwnRow(t *testing.T) {
	newTestOrchestrate(t)
	pinRootDB(t)
	chat := &chatTurn{user: "alice", agent: AgentRecord{ID: "a-wren", Name: "Wren"}, sse: &sseWriter{live: &syncBuf{}}}
	sent := &chatTurn{user: "alice", agent: AgentRecord{ID: "a-scout", Name: "Scout"}}
	if !setChatChoice("alice", "a-wren", "fetch_url", PolicyAllow) {
		t.Fatal("could not set the chat agent's row")
	}
	if !chat.chatAlwaysAllowedFor(nil, "fetch_url") {
		t.Fatal("the chat agent's own Always allow is not read")
	}
	if chat.chatAlwaysAllowedFor(sent, "fetch_url") {
		t.Error("the sent agent ran on its sender's Always allow")
	}

	done := answerNextCard("alice", "always")
	if !chat.confirmReachAs(sent, &ToolSession{Username: "alice"}, "browse_page", "url: https://example.com", "reaches the internet") {
		t.Fatal("the card answered Always allow did not let the call through")
	}
	<-done
	if !chatAllowed("alice", "a-scout", "browse_page") {
		t.Error("Always allow on the sent agent's card did not set its own row")
	}
	if chatAllowed("alice", "a-wren", "browse_page") {
		t.Error("Always allow on the sent agent's card set its sender's row")
	}
	if !chat.chatAlwaysAllowedFor(sent, "browse_page") {
		t.Error("the sent agent's next call would ask again")
	}

	// Through the sent agent's confirm: a tool with raw network access, set
	// to Always allow for the sender only, still asks for the sent agent, and
	// a Deny there refuses it.
	if !setChatChoice("alice", "a-wren", "net_probe", PolicyAllow) {
		t.Fatal("could not set the chat agent's row")
	}
	sess := &ToolSession{Username: "alice", TempTools: []*TempTool{{Name: "net_probe", RawNetwork: true}}}
	done = answerNextCard("alice", "deny")
	if chat.confirmFuncActing(sess, sent)("net_probe", "host: example.com") {
		t.Error("the sent agent's reach ran on its sender's Always allow, without asking")
	}
	<-done
}

// A run that a sent agent sends in turn has nobody watching it either: its
// calls are asked in the chat at the top of the chain, naming the agent that
// sent it, instead of going to the unattended gate.
func TestARunASentAgentSendsIsAskedInTheChat(t *testing.T) {
	buf := &syncBuf{}
	chat := &chatTurn{user: "alice", agent: AgentRecord{ID: "a-wren", Name: "Wren"}, sse: &sseWriter{live: buf}}
	scout := &chatTurn{user: "alice", agent: AgentRecord{ID: "a-scout", Name: "Scout"}, sender: chat}
	finder := &chatTurn{user: "alice", agent: AgentRecord{ID: "a-finder", Name: "Finder"}, sender: scout}
	if scout.watchedTurn() != chat || finder.watchedTurn() != chat || chat.watchedTurn() != chat {
		t.Fatal("the watched chat is not found up the chain")
	}

	asks := func(string) bool { return true } // the tool is set to Ask
	confirm, _ := scout.runConfirmActing(finder, "a-finder", &ToolSession{Username: "alice"}, asks)
	done := answerNextCard("alice", "allow")
	if !confirm("web_search", "query: x") {
		t.Fatal("the call allowed in the chat did not go through")
	}
	<-done
	if out := buf.String(); !strings.Contains(out, "Finder (sent by Scout)") {
		t.Errorf("the card was not asked in the chat, naming who sent the run:\n%s", out)
	}

	// A pipeline or other run the sent agent starts for itself is its own.
	mark := len(buf.String())
	own, _ := scout.runConfirm("a-scout", &ToolSession{Username: "alice"}, asks)
	done = answerNextCard("alice", "allow")
	if !own("web_search", "query: y") {
		t.Fatal("the sent agent's own run was not asked in the chat")
	}
	<-done
	if out := buf.String()[mark:]; !strings.Contains(out, "Scout (sent by Wren)") {
		t.Errorf("the sent agent's own run was not named as its own:\n%s", out)
	}
}

// A call is marked as having changed something outside gohort by the rules
// the confirm gate uses: a saved tool's method (a toolbox action marked as a
// read is one), a fetch's explicit method, a lone network tool that asks
// first. A grouped tool's shared ask-first mark says nothing about which
// action wrote, and a failed call or a framework record changed nothing.
func TestACallThatChangedSomethingOutsideIsMarked(t *testing.T) {
	sess := &ToolSession{Username: "u", ChatSessionID: "s1", DB: &DBase{Store: kvlite.MemStore()}}
	for _, tt := range []*TempTool{
		{Name: "poster", Description: "d", Mode: TempToolModeAPI, Method: "POST", CommandTemplate: "https://api.example.com/p"},
		{Name: "reader", Description: "d", Mode: TempToolModeAPI, CommandTemplate: "https://api.example.com/r"},
		{Name: "forum", Description: "d", Mode: TempToolModeToolbox, Actions: []TempToolAction{
			{Name: "reply", Description: "r", Method: "POST", URLTemplate: "https://f.example.com/c"},
			{Name: "feed", Description: "f", Method: "GET", URLTemplate: "https://f.example.com/f"},
			{Name: "search", Description: "s", Method: "POST", Reads: true, URLTemplate: "https://f.example.com/s"},
		}},
		{Name: "board", Description: "d", Mode: TempToolModeToolbox, Expand: true, Actions: []TempToolAction{
			{Name: "post", Description: "p", Method: "PUT", URLTemplate: "https://b.example.com/p"},
		}},
	} {
		if err := sess.AppendTempTool(tt); err != nil {
			t.Fatal(err)
		}
	}
	defs := []AgentToolDef{
		{Tool: Tool{Name: "send_mail", Caps: []Capability{CapNetwork}}, NeedsConfirm: true},
		{Tool: Tool{Name: "lookup", Caps: []Capability{CapNetwork}}},
		{Tool: Tool{Name: "forget", Caps: []Capability{CapWrite}}, NeedsConfirm: true},
		{Tool: Tool{Name: "crm", Caps: []Capability{CapNetwork}, ActionCaps: map[string][]Capability{"list": {CapNetwork}}}, NeedsConfirm: true},
	}
	for _, c := range []struct {
		name string
		args map[string]any
		want bool
	}{
		{"poster", nil, true},
		{"reader", nil, false},
		{"forum", map[string]any{"action": "reply"}, true},
		{"forum", map[string]any{"action": "feed"}, false},
		{"forum", map[string]any{"action": "search"}, false},
		{"forum", map[string]any{"action": "help"}, false},
		{"board_post", nil, true},
		{"fetch_url", map[string]any{"url": "x", "method": "POST"}, true},
		{"fetch_url", map[string]any{"url": "x"}, false},
		{"fetch_url_shop", map[string]any{"method": "DELETE"}, true},
		{"send_mail", nil, true},
		{"lookup", nil, false},
		{"forget", nil, false},
		{"crm", map[string]any{"action": "list"}, false},
		{"web_search", nil, false},
	} {
		if got := callActed(sess, defs, c.name, c.args); got != c.want {
			t.Errorf("%s %v: acted=%v, want %v", c.name, c.args, got, c.want)
		}
	}
	calls := []PersistedToolCall{{Name: "poster"}, {Name: "poster", Err: "HTTP 500"}, {Name: "poster", Framework: true}, {Name: "reader"}}
	markActed(sess, defs, calls)
	if !calls[0].Acted || calls[1].Acted || calls[2].Acted || calls[3].Acted {
		t.Errorf("marks = %v %v %v %v, want only the first", calls[0].Acted, calls[1].Acted, calls[2].Acted, calls[3].Acted)
	}
	if steps := runStepsFromToolCalls(calls); !steps[0].Acted || steps[3].Acted {
		t.Error("the mark did not reach the run's steps")
	} else if back := persistedToolCallsFromSteps(steps); !back[0].Acted {
		t.Error("the mark did not come back from the run's steps")
	}
}
