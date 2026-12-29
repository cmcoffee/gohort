package orchestrate

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notes"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A scheduled run's track keeps the TASK's entries, beside its notes: what one
// run sets the next finds, the run's prompt carries how many, and the entries
// end with the task.
func TestATaskKeepsItsTrackedEntriesBesideItsNotes(t *testing.T) {
	root := pinRootDB(t)
	tn := newTaskNotes(notes.TaskSurfaceStanding, "dale", "engage")
	tools := tn.tool()
	if len(tools) != 2 || tools[0].Tool.Name != "update_notes" || tools[1].Tool.Name != "track" {
		t.Fatalf("a fire's notes tools: %v", trackToolNames(tools))
	}
	track := tools[1].Handler
	out, err := track(t.Context(), map[string]any{"action": "set", "entries": []any{
		map[string]any{"key": "post:490a7b72", "value": "replied"},
		map[string]any{"key": "post:11", "value": "skip: 3 tries"},
	}})
	if err != nil || !strings.HasPrefix(out, "Tracked 2 (2 new). 2 of 2000 held.") {
		t.Fatalf("set: %q %v", out, err)
	}
	if out, _ := track(t.Context(), map[string]any{"action": "set", "key": "post:11", "value": "skip"}); !strings.HasPrefix(out, "Tracked 1 (0 new).") {
		t.Errorf("setting a key again: %q", out)
	}
	out, err = tn.tool()[1].Handler(t.Context(), map[string]any{"action": "check", "keys": []any{"post:490a7b72", "post:99"}})
	if err != nil || !strings.HasPrefix(out, "1 of 2 tracked:\npost:490a7b72 = replied (set ") || !strings.HasSuffix(out, "post:99: not tracked") {
		t.Errorf("the next run's check: %q %v", out, err)
	}
	if got := tn.block(); !strings.HasSuffix(got, notes.TrackedLine(2)) {
		t.Errorf("the run's prompt does not say how many it holds: %q", got)
	}
	if out, _ := track(t.Context(), map[string]any{"action": "list", "prefix": "post:"}); !strings.HasPrefix(out, "1 to 2 of 2, newest first:\npost:11 = skip") {
		t.Errorf("list: %q", out)
	}
	if n := notes.CountTracked(root, factsNamespace("engage")); n != 0 {
		t.Errorf("a task's entries reached an agent's: %d", n)
	}
	tn.drop()
	if n := notes.CountTracked(root, tn.ns); n != 0 {
		t.Errorf("the entries outlived the task: %d", n)
	}
}

// A refused write says why and keeps nothing; an unknown action names the
// four there are.
func TestTrackSaysWhatItRefused(t *testing.T) {
	pinRootDB(t)
	track := newTaskNotes(notes.TaskSurfaceMonitor, "dale", "pr-12").tool()[1].Handler
	if _, err := track(t.Context(), map[string]any{"action": "set", "key": "doc", "value": strings.Repeat("v", notes.TrackedValueCap+1)}); err == nil || !strings.HasPrefix(err.Error(), "not saved: ") {
		t.Errorf("an over-long value: %v", err)
	}
	if _, err := track(t.Context(), map[string]any{"action": "add"}); err == nil || !strings.Contains(err.Error(), "check, set, remove, list") {
		t.Errorf("an unknown action: %v", err)
	}
	if _, err := track(t.Context(), map[string]any{"action": "check"}); err == nil {
		t.Error("a check with no keys answered")
	}
}

// Any other run gets the agent's own entries, in its memory store; a fire and
// a sub-agent inside one get none, so no errand writes another's ledger. An
// entry the owner set says so.
func TestAnAgentsOwnTrackIsNotOnAFire(t *testing.T) {
	pinRootDB(t)
	udb := &DBase{Store: kvlite.MemStore()}
	turn := &chatTurn{user: "dale", udb: udb, agent: AgentRecord{ID: "relay"}, ctx: context.Background()}
	tools := turn.trackToolForTurn()
	if len(tools) != 1 || tools[0].Tool.Name != "track" {
		t.Fatalf("an agent's turn: %v", trackToolNames(tools))
	}
	byOwner := context.WithValue(t.Context(), trackedByPersonKey{}, true)
	if _, err := tools[0].Handler(byOwner, map[string]any{"action": "set", "key": "chat:family", "value": "muted"}); err != nil {
		t.Fatal(err)
	}
	e := notes.CheckTracked(udb, factsNamespace("relay"), []string{"chat:family"})["chat:family"]
	if e.Value != "muted" || e.By != notes.TrackedByPerson {
		t.Errorf("the agent's entry: %+v", e)
	}
	turn.ctx = withTaskNotes(context.Background(), newTaskNotes(notes.TaskSurfaceStanding, "dale", "engage"))
	if got := turn.trackToolForTurn(); len(got) != 0 {
		t.Errorf("a fire also got the agent's own track: %v", trackToolNames(got))
	}
}

// The agent's own track waits behind load_tool and its name is the
// framework's.
func TestTrackIsOnDemandAndReserved(t *testing.T) {
	if !onDemandTools["track"] {
		t.Error("the agent's track is in every catalog inline")
	}
	if !IsReservedToolName("track") {
		t.Error("a custom tool can take the name track")
	}
	if !graphUngroundingTools["track"] {
		t.Error("a reply that only checked its own entries counts as having read something")
	}
}

func trackToolNames(tools []AgentToolDef) []string {
	var out []string
	for _, td := range tools {
		out = append(out, td.Tool.Name)
	}
	return out
}

// The index line an agent sees before loading it says what it is on its own.
func TestTrackReadsWholeInTheLoadIndex(t *testing.T) {
	line := deferredIndexLine(trackToolDef(trackedScope{}))
	if line != "- `track` Your ledger: exact entries by key, such as items handled or ids to skip.\n" {
		t.Errorf("index line: %q", line)
	}
}

// The owner reads, adds to, corrects and clears what a task and an agent have
// kept, through one editor; a write by hand says so; nobody else reaches it.
func TestTheOwnerEditsWhatIsTracked(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	prevRoot, prevBase := RootDB, orchestrateBaseDB
	RootDB, orchestrateBaseDB = root, root
	t.Cleanup(func() { RootDB, orchestrateBaseDB = prevRoot, prevBase })
	signedUp(t, "alice", "bob")
	udb := UserDB(root, "alice")
	if _, err := saveAgent(udb, AgentRecord{ID: "agent-a", Owner: "alice", Name: "Ada", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	SaveStandingAgent(root, StandingAgent{Owner: "alice", Name: "nightly", AgentID: "agent-a"})
	h := routed(&OrchestrateApp{AppCore: AppCore{DB: root}})
	do := func(user, method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r = withSession(r, user)
		w := httptest.NewRecorder()
		h(w, r)
		return w.Code, w.Body.String()
	}
	task := "/api/console/tracked%s?kind=standing&id=nightly%s"
	at := func(sub, extra string) string { return fmt.Sprintf(task, sub, extra) }

	if code, out := do("alice", "POST", at("/entry", ""), `{"key":"post:1","value":"replied"}`); code != 200 || !strings.Contains(out, "Tracked 1 (1 new)") {
		t.Fatalf("add: %d %s", code, out)
	}
	if code, out := do("alice", "POST", at("/entry", "&key=post:1"), `{"key":"ignored","value":"skip"}`); code != 200 {
		t.Fatalf("edit: %d %s", code, out)
	}
	code, out := do("alice", "GET", at("", ""), "")
	if code != 200 || !strings.Contains(out, `"key":"post:1","value":"skip"`) || !strings.Contains(out, `"by":"you"`) || strings.Contains(out, "ignored") {
		t.Errorf("list: %d %s", code, out)
	}
	if code, out := do("alice", "GET", at("/panel", ""), ""); code != 200 || !strings.Contains(out, `"title":"Tracked: this task"`) || !strings.Contains(out, "It holds 1 of 2,000") {
		t.Errorf("panel: %d %s", code, out)
	}
	if code, _ := do("bob", "GET", at("", ""), ""); code != 404 {
		t.Errorf("another user read alice's task: %d", code)
	}
	if code, _ := do("bob", "POST", at("/entry", ""), `{"key":"x","value":"y"}`); code != 404 {
		t.Errorf("another user wrote alice's task: %d", code)
	}
	view, _ := schedulerViewFor("alice", schedKindStanding, "nightly")
	if tr, _ := view["tracked"].(map[string]any); tr == nil || tr["count"] != 1 || tr["panel"] != "api/console/tracked/panel?id=nightly&kind=standing" {
		t.Errorf("the View's tracked: %+v", view["tracked"])
	}
	if code, _ := do("alice", "DELETE", at("/entry", "&key=post:1"), ""); code != 200 || notes.CountTracked(root, newTaskNotes(notes.TaskSurfaceStanding, "alice", "nightly").ns) != 0 {
		t.Errorf("delete: %d", code)
	}

	agent := "/api/agents/agent-a/tracked"
	if code, out := do("alice", "POST", agent+"/entry", `{"key":"chat:family","value":"muted"}`); code != 200 {
		t.Fatalf("agent add: %d %s", code, out)
	}
	if n := notes.CountTracked(udb, factsNamespace("agent-a")); n != 1 {
		t.Errorf("the agent's entry is not in its memory store: %d", n)
	}
	if code, out := do("alice", "GET", agent+"/panel", ""); code != 200 || !strings.Contains(out, `"title":"Tracked: Ada"`) || !strings.Contains(out, "api/agents/agent-a/tracked/entry?key={key}") {
		t.Errorf("agent panel: %d %s", code, out)
	}
	if code, _ := do("bob", "GET", agent, ""); code != 404 {
		t.Errorf("another user read alice's agent: %d", code)
	}
	if code, _ := do("alice", "POST", agent+"/clear", ""); code != 200 || notes.CountTracked(udb, factsNamespace("agent-a")) != 0 {
		t.Errorf("clear: %d", code)
	}
}

// A path that carries a query keeps it when a sub-path is added.
func TestTrackedPathKeepsTheQuery(t *testing.T) {
	for _, c := range []struct{ base, sub, q, want string }{
		{"api/console/tracked?kind=standing&id=n", "/entry", "key={key}", "api/console/tracked/entry?kind=standing&id=n&key={key}"},
		{"api/agents/a/tracked", "/entry", "key={key}", "api/agents/a/tracked/entry?key={key}"},
		{"api/agents/a/tracked", "/clear", "", "api/agents/a/tracked/clear"},
		{"api/console/tracked?kind=k", "", "", "api/console/tracked?kind=k"},
	} {
		if got := trackedPath(c.base, c.sub, c.q); got != c.want {
			t.Errorf("%q %q %q: %q", c.base, c.sub, c.q, got)
		}
	}
}

// A task's notes write refused over the limit, with a list of ids as its
// largest section, says that list belongs in track; prose does not, and the
// agent-wide notes (no track beside them) never do.
func TestARefusedTaskNoteSendsItsLedgerToTrack(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	ids := make([]string, 0, 60)
	for i := 0; i < 60; i++ {
		ids = append(ids, fmt.Sprintf("post:%d", 1000+i))
	}
	ledger := "## PLAYBOOK\nReply only to callouts.\n\n## ENGAGED\n" + strings.Join(ids, ", ") + "\n"
	prose := "## PLAYBOOK\n" + strings.Repeat("Reply only to direct callouts and keep each reply short. ", 12) + "\n"
	person := context.WithValue(context.Background(), notesByPersonKey{}, true)
	write := func(c notesCopy, args map[string]any) string {
		_, err := notesWriteHandler(db, "task:standing:alice:n", "", c, 300)(person, args)
		if err == nil {
			t.Fatalf("a write over the limit was taken: %v", args)
		}
		if strings.Contains(err.Error(), "%!") {
			t.Errorf("the refusal carries a format error: %s", err)
		}
		return err.Error()
	}
	if out := write(taskNotesCopy, map[string]any{"text": ledger}); !strings.Contains(out, `"ENGAGED" is a list of items by id: a list like that belongs in track`) {
		t.Errorf("a whole write: %s", out)
	}
	if out := write(taskNotesCopy, map[string]any{"section": "ENGAGED", "text": strings.Join(ids, ", ")}); !strings.Contains(out, "belongs in track") {
		t.Errorf("a section write: %s", out)
	}
	if out := write(taskNotesCopy, map[string]any{"text": prose}); strings.Contains(out, "track") {
		t.Errorf("prose was sent to track: %s", out)
	}
	if out := write(agentNotesCopy, map[string]any{"text": ledger}); strings.Contains(out, "track") {
		t.Errorf("the agent-wide notes were sent to track: %s", out)
	}
}

// An agent's section write that is itself a list of ids, over the task notes'
// limit, is refused without condensing the rest around it, and the refusal
// names it even when it is not the largest section; any other section over
// the limit is still condensed to fit.
func TestALedgerSectionIsNotCondensedAround(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	ns := "task:standing:alice:n"
	playbook := "## PLAYBOOK\n" + strings.Repeat("Reply only to direct callouts, one reply a thread. ", 4) + "\n"
	notes.SaveOperatingNotesWithin(db, ns, playbook, 300)
	condensed := 0
	prev := fitNotes
	t.Cleanup(func() { fitNotes = prev })
	fitNotes = func(_ context.Context, doc, keep string, target int) (string, error) {
		condensed++
		return "", fmt.Errorf("not in this test")
	}
	write := notesWriteHandler(db, ns, "", taskNotesCopy, 300)
	ids := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		ids = append(ids, fmt.Sprintf("post:%d", 1000+i))
	}
	_, err := write(context.Background(), map[string]any{"section": "ENGAGED", "text": strings.Join(ids, ", ")})
	if err == nil || condensed != 0 {
		t.Fatalf("a list of ids over the limit: err %v, condensed %d times", err, condensed)
	}
	if !strings.Contains(err.Error(), `"ENGAGED" is a list of items by id: a list like that belongs in track`) {
		t.Errorf("the refusal does not name the list: %s", err)
	}
	if _, err := write(context.Background(), map[string]any{"section": "CYCLE", "text": strings.Repeat("A quiet night with one callout answered. ", 4)}); err == nil || condensed == 0 {
		t.Errorf("prose over the limit was not condensed around: err %v, condensed %d", err, condensed)
	}
	// The agent-wide notes have no track beside them: a list there is
	// condensed around as before, and its refusal says nothing of track.
	condensed = 0
	_, err = notesWriteHandler(db, ns, "", agentNotesCopy, 300)(context.Background(), map[string]any{"section": "ENGAGED", "text": strings.Join(ids, ", ")})
	if err == nil || condensed == 0 || strings.Contains(err.Error(), "track") || strings.Contains(err.Error(), "%!") {
		t.Errorf("the agent-wide notes: err %v, condensed %d", err, condensed)
	}
}
