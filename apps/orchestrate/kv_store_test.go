package orchestrate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notes"
	"github.com/cmcoffee/snugforge/kvlite"
)

// pinKVStores pins the stores a task's key-value store reaches, the root store its
// records live in (and any key-value store of its own from before 0.9.1328) and the
// user stores its agent's lives in, and forgets which tasks' own key-value stores this
// process has moved, so each test starts clean.
func pinKVStores(t *testing.T) Database {
	t.Helper()
	root := &DBase{Store: kvlite.MemStore()}
	prevRoot, prevBase := RootDB, orchestrateBaseDB
	RootDB, orchestrateBaseDB = root, root
	t.Cleanup(func() { RootDB, orchestrateBaseDB = prevRoot, prevBase })
	kvStoresAbsorbed.Range(func(k, _ any) bool { kvStoresAbsorbed.Delete(k); return true })
	return root
}

// taskOf is a scheduled run called name, owned by owner and run by agent.
func taskOf(owner, name, agent string) taskNotes {
	return standingTaskNotes(StandingAgent{Owner: owner, Name: name, AgentID: agent})
}

// A scheduled run's key-value store is its AGENT's: what one run sets the next finds,
// and so does every other task of that agent and its chats; the run's prompt
// says what lists it holds; each entry says which task set it; and the
// entries outlive the task, since its agent's other tasks still read them.
func TestATaskRunsWithItsAgentsKVStore(t *testing.T) {
	root := pinKVStores(t)
	tn := taskOf("dale", "engage", "relay")
	tools := tn.tool()
	if len(tools) != 2 || tools[0].Tool.Name != "update_notes" || tools[1].Tool.Name != "kv_store" {
		t.Fatalf("a fire's notes tools: %v", kvToolNames(tools))
	}
	kvStore := tools[1].Handler
	out, err := kvStore(t.Context(), map[string]any{"action": "set", "list": "replied", "entries": []any{
		map[string]any{"key": "post:490a7b72", "value": "replied"},
		map[string]any{"key": "post:12", "value": "replied"},
	}})
	if err != nil || out != "Set 2 (2 new) in replied. It holds 2 of 2,000." {
		t.Fatalf("set: %q %v", out, err)
	}
	if out, _ := kvStore(t.Context(), map[string]any{"action": "set", "list": "skip", "key": "post:11", "value": "3 tries", "expires": "7d"}); !strings.HasPrefix(out, "Set 1 (1 new) in skip.") {
		t.Errorf("a second list: %q", out)
	}
	if out, _ := kvStore(t.Context(), map[string]any{"action": "set", "list": "skip", "key": "post:11", "value": "4 tries"}); !strings.HasPrefix(out, "Set 1 (0 new) in skip.") {
		t.Errorf("setting a key again: %q", out)
	}
	out, err = tn.tool()[1].Handler(t.Context(), map[string]any{"action": "check", "list": "replied", "keys": []any{"post:490a7b72", "post:11"}})
	if err != nil || !strings.HasPrefix(out, "1 of 2 in replied:\npost:490a7b72 = replied (set ") || !strings.HasSuffix(out, "post:11: not in it") {
		t.Errorf("the next run's check: %q %v", out, err)
	}
	if got := tn.block(); !strings.HasSuffix(got, notes.KVLine([]notes.KVList{{Name: "replied", Count: 2}, {Name: "skip", Count: 1}})) {
		t.Errorf("the run's prompt does not say what it holds: %q", got)
	}
	if out, _ := kvStore(t.Context(), map[string]any{"action": "list"}); out != "Lists: replied 2, skip 1. List one by name for its entries." {
		t.Errorf("list with no list: %q", out)
	}
	if out, _ := kvStore(t.Context(), map[string]any{"action": "list", "list": "replied", "prefix": "post:"}); !strings.HasPrefix(out, "replied, 1 to 2 of 2, newest first:\npost:") {
		t.Errorf("list: %q", out)
	}
	if out, _ := kvStore(t.Context(), map[string]any{"action": "check", "list": "skip", "keys": []any{"post:11"}}); !strings.Contains(out, "4 tries (set ") || strings.Contains(out, "until") {
		t.Errorf("setting again without expires keeps no expiry: %q", out)
	}
	agent := kvScope{db: UserDB(root, "dale"), ns: factsNamespace("relay")}.store()
	if e := agent.Check("replied", []string{"post:12"}, time.Now())["post:12"]; e.From != "engage" {
		t.Errorf("the entry is not in the agent's key-value store, saying its task: %+v", e)
	}
	// Another task of the same agent finds it; another agent's does not.
	follow := taskOf("dale", "follow-up", "relay").tool()[1].Handler
	if out, _ := follow(t.Context(), map[string]any{"action": "check", "list": "replied", "keys": []any{"post:12"}}); !strings.HasPrefix(out, "1 of 1 in replied:\npost:12 = replied (set ") || !strings.Contains(out, " by engage)") {
		t.Errorf("the agent's other task: %q", out)
	}
	other := taskOf("dale", "digest", "someone-else").tool()[1].Handler
	if out, _ := other(t.Context(), map[string]any{"action": "check", "list": "replied", "keys": []any{"post:12"}}); !strings.HasPrefix(out, "0 of 1") {
		t.Errorf("another agent's task read this agent's key-value store: %q", out)
	}
	tn.drop()
	if n := agent.Count(); n != 3 {
		t.Errorf("deleting the task took its agent's entries with it: %d left", n)
	}
}

// A task kept a key-value store of its own until 0.9.1328. The first time its key-value store
// is reached, what it held moves into its agent's, stamped with the task,
// and the task's own is emptied; a later reach finds nothing left to move.
func TestATasksOwnKVStoreMovesIntoItsAgentsOnce(t *testing.T) {
	root := pinKVStores(t)
	tn := taskOf("dale", "engagement cycle", "relay")
	then := time.Now().Add(-time.Hour)
	tn.ownKV().Set("engaged", []notes.KVEntry{{Key: "post:1", Value: "replied"}, {Key: "post:2"}}, then)
	tn.ownKV().Set("unsorted", []notes.KVEntry{{Key: "comment:9"}}, then)

	lists := tn.kvStore().store().Lists()
	if fmt.Sprint(lists) != "[{engaged 2} {unsorted 1}]" {
		t.Fatalf("the agent's key-value store after the move: %v", lists)
	}
	e := (kvScope{db: UserDB(root, "dale"), ns: factsNamespace("relay")}).store().Check("engaged", []string{"post:1"}, time.Now())["post:1"]
	if e.From != "engagement cycle" || e.Set.Sub(then).Abs() > time.Second {
		t.Errorf("a moved entry should say its task and keep when it was set: %+v", e)
	}
	if left := tn.ownKV().Lists(); len(left) != 0 {
		t.Errorf("the task's own key-value store was not emptied: %v", left)
	}
	// Written to the old place again (it never is), a later reach in this
	// process does not look again.
	tn.ownKV().Set("late", []notes.KVEntry{{Key: "x"}}, time.Now())
	if got := tn.kvStore().store().CountList("late"); got != 0 {
		t.Errorf("the move ran twice: %d", got)
	}
}

// Every call that reads or writes entries names a list; one that does not is
// refused with the lists there are, and a bad name is refused rather than read
// as an empty list. The entries set before lists are the list unsorted.
func TestEveryKVStoreCallNamesAList(t *testing.T) {
	pinKVStores(t)
	tn := taskOf("dale", "lists", "relay")
	kvStore := tn.tool()[1].Handler
	if _, err := kvStore(t.Context(), map[string]any{"action": "set", "key": "a"}); err == nil || !strings.HasPrefix(err.Error(), "a list is required") || strings.Contains(err.Error(), "The lists there are") {
		t.Errorf("a set with no list, none there yet: %v", err)
	}
	kvStore(t.Context(), map[string]any{"action": "set", "list": "replied", "key": "a"})
	if _, err := kvStore(t.Context(), map[string]any{"action": "check", "keys": []any{"a"}}); err == nil || !strings.HasSuffix(err.Error(), "The lists there are: replied 1") {
		t.Errorf("a check with no list: %v", err)
	}
	if _, err := kvStore(t.Context(), map[string]any{"action": "check", "list": "Has Space", "keys": []any{"k"}}); err == nil {
		t.Error("a bad list name was read as an empty list")
	}
	// What a scope held before lists is in its first table.
	scope := tn.kvStore()
	scope.store().Set("unsorted", []notes.KVEntry{{Key: "old"}}, time.Now())
	if !scope.db.Get(notes.KVTable(scope.ns), "old", new(notes.KVEntry)) {
		t.Fatal("unsorted is not the first table")
	}
	if out, _ := kvStore(t.Context(), map[string]any{"action": "check", "list": "unsorted", "keys": []any{"old"}}); !strings.HasPrefix(out, "1 of 1 in unsorted") {
		t.Errorf("unsorted: %q", out)
	}
}

// An expiry on the call applies to every entry without its own; a bad one
// refuses the whole set.
func TestTheKVStoreReadsExpiry(t *testing.T) {
	pinKVStores(t)
	tn := taskOf("dale", "exp", "relay")
	kvStore := tn.tool()[1].Handler
	if _, err := kvStore(t.Context(), map[string]any{"action": "set", "list": "skip", "expires": "24h", "entries": []any{
		map[string]any{"key": "a"},
		map[string]any{"key": "b", "expires": "2099-01-01"},
	}}); err != nil {
		t.Fatal(err)
	}
	got := tn.kvStore().store().Check("skip", []string{"a", "b"}, time.Now())
	if d := time.Until(got["a"].Expires); d < 23*time.Hour || d > 25*time.Hour {
		t.Errorf("a: the call's expiry was not applied: %v", got["a"].Expires)
	}
	if got["b"].Expires.Year() != 2099 {
		t.Errorf("b: its own expiry was not kept: %v", got["b"].Expires)
	}
	if _, err := kvStore(t.Context(), map[string]any{"action": "set", "list": "skip", "entries": []any{map[string]any{"key": "c"}, map[string]any{"key": "d", "expires": "someday"}}}); err == nil || !strings.HasPrefix(err.Error(), "not saved: d: ") {
		t.Errorf("a bad expiry: %v", err)
	}
	if n := tn.kvStore().store().CountList("skip"); n != 2 {
		t.Errorf("a refused set half landed: %d", n)
	}
}

// A refused write says why and keeps nothing; an unknown action names the
// four there are.
func TestTheKVStoreSaysWhatItRefused(t *testing.T) {
	pinKVStores(t)
	kvStore := monitorTaskNotes(EventMonitor{Owner: "dale", Name: "pr-12", WakeAgent: "relay"}).tool()[1].Handler
	if _, err := kvStore(t.Context(), map[string]any{"action": "set", "list": "docs", "key": "doc", "value": strings.Repeat("v", notes.KVValueCap+1)}); err == nil || !strings.HasPrefix(err.Error(), "not saved: ") {
		t.Errorf("an over-long value: %v", err)
	}
	if _, err := kvStore(t.Context(), map[string]any{"action": "add", "list": "docs"}); err == nil || !strings.Contains(err.Error(), "check, set, remove, list") {
		t.Errorf("an unknown action: %v", err)
	}
	if _, err := kvStore(t.Context(), map[string]any{"action": "check", "list": "docs"}); err == nil {
		t.Error("a check with no keys answered")
	}
}

// Any other run gets the agent's own key-value store, in its memory store, behind
// load_tool; a fire reaches the same key-value store through its task's tools, so it
// gets no second one, and a sub-agent inside a fire gets none, so no errand
// writes another's key-value store. An entry the owner set says so.
func TestAnAgentsOwnKVStoreIsNotOnAFire(t *testing.T) {
	pinRootDB(t)
	udb := &DBase{Store: kvlite.MemStore()}
	turn := &chatTurn{user: "dale", udb: udb, agent: AgentRecord{ID: "relay"}, ctx: context.Background()}
	tools := turn.kvToolForTurn()
	if len(tools) != 1 || tools[0].Tool.Name != "kv_store" {
		t.Fatalf("an agent's turn: %v", kvToolNames(tools))
	}
	byOwner := context.WithValue(t.Context(), kvByPersonKey{}, true)
	if _, err := tools[0].Handler(byOwner, map[string]any{"action": "set", "list": "muted", "key": "chat:family", "value": "muted"}); err != nil {
		t.Fatal(err)
	}
	e := turn.agentKV().store().Check("muted", []string{"chat:family"}, time.Now())["chat:family"]
	if e.Value != "muted" || e.By != notes.KVByPerson {
		t.Errorf("the agent's entry: %+v", e)
	}
	turn.ctx = withTaskNotes(context.Background(), newTaskNotes(notes.TaskSurfaceStanding, "dale", "engage"))
	if got := turn.kvToolForTurn(); len(got) != 0 {
		t.Errorf("a fire also got the agent's own key-value store: %v", kvToolNames(got))
	}
}

// The agent's own key-value store waits behind load_tool, its name is the framework's,
// and the old name is free again.
func TestTheKVStoreIsOnDemandAndReserved(t *testing.T) {
	if !onDemandTools["kv_store"] || onDemandTools["track"] {
		t.Error("the agent's key-value store is in every catalog inline")
	}
	if !IsReservedToolName("kv_store") || IsReservedToolName("track") {
		t.Error("a custom tool can take the name key-value store, or still cannot take track")
	}
	if !graphUngroundingTools["kv_store"] {
		t.Error("a reply that only checked its own key-value store counts as having read something")
	}
}

func kvToolNames(tools []AgentToolDef) []string {
	var out []string
	for _, td := range tools {
		out = append(out, td.Tool.Name)
	}
	return out
}

// The index line an agent sees before loading it says what it is on its own.
func TestTheKVStoreReadsWholeInTheLoadIndex(t *testing.T) {
	line := deferredIndexLine(kvToolDef(kvScope{}))
	if line != "- `kv_store` Exact entries by key in named lists, like ids handled or to skip.\n" {
		t.Errorf("index line: %q", line)
	}
}

// The owner reads, adds to, corrects and clears what an agent has kept, from
// its Memory pane or from any of its scheduled tasks, which open the same
// key-value store; a write by hand says so; nobody else reaches it.
func TestTheOwnerEditsTheKVStore(t *testing.T) {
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
	at := func(sub, query string) string { return "/api/agents/agent-a/kv-store" + sub + "?" + query }

	// New list names the list in the form; New entry in the query.
	if code, out := do("alice", "POST", at("/entry", ""), `{"list":"replied","key":"post:1","value":"replied"}`); code != 200 || !strings.Contains(out, "Set 1 (1 new) in replied") {
		t.Fatalf("new list: %d %s", code, out)
	}
	if code, out := do("alice", "POST", at("/entry", "list=replied"), `{"key":"post:2","value":"replied"}`); code != 200 || !strings.Contains(out, "Set 1 (1 new) in replied") {
		t.Fatalf("new entry: %d %s", code, out)
	}
	if code, out := do("alice", "POST", at("/entry", ""), `{"key":"loose","value":"x"}`); code != 400 || !strings.Contains(out, "a list is required") {
		t.Errorf("an entry with no list: %d %s", code, out)
	}
	if code, out := do("alice", "POST", at("/entry", "list=replied"), `{"key":"x","expires":"yesterday"}`); code != 400 || !strings.Contains(out, "expires") {
		t.Errorf("a bad expiry: %d %s", code, out)
	}
	if code, out := do("alice", "POST", at("/entry", "list=replied&key=post:1"), `{"list":"elsewhere","key":"ignored","value":"skip","expires":"2099-01-01 10:00"}`); code != 200 {
		t.Fatalf("edit: %d %s", code, out)
	}
	code, out := do("alice", "GET", at("", "list=replied"), "")
	if code != 200 || !strings.Contains(out, `"key":"post:1","value":"skip"`) || !strings.Contains(out, `"by":"you"`) || !strings.Contains(out, `"until":"2099-01-01 10:00"`) || strings.Contains(out, "ignored") {
		t.Errorf("the list's entries: %d %s", code, out)
	}
	if code, out := do("alice", "GET", at("/entry", "list=replied&key=post:1"), ""); code != 200 || !strings.Contains(out, `"expires":"2099-01-01 10:00"`) {
		t.Errorf("one entry: %d %s", code, out)
	}
	do("alice", "POST", at("/entry", ""), `{"list":"skip","key":"s1"}`)
	if code, out := do("alice", "GET", at("/lists", ""), ""); code != 200 || out != `[{"value":"replied","label":"replied (2 of 2,000)"},{"value":"skip","label":"skip (1 of 2,000)"}]`+"\n" {
		t.Errorf("lists: %d %q", code, out)
	}
	if code, out := do("alice", "GET", at("/panel", ""), ""); code != 200 || !strings.Contains(out, `"title":"Key-Value Store: Ada"`) || !strings.Contains(out, `"type":"select_view"`) || !strings.Contains(out, `"options_source":"api/agents/agent-a/kv-store/lists"`) || !strings.Contains(out, `api/agents/agent-a/kv-store?list={list}`) {
		t.Errorf("panel: %d %s", code, out)
	}
	if code, _ := do("bob", "GET", at("/lists", ""), ""); code != 404 {
		t.Errorf("another user read alice's agent's store: %d", code)
	}
	if code, _ := do("bob", "POST", at("/entry", ""), `{"list":"x","key":"x","value":"y"}`); code != 404 {
		t.Errorf("another user wrote alice's agent's store: %d", code)
	}
	// A task's View leaves the store out: it is the agent's, shared by all
	// its chats and tasks, and shown on a task it read as the task's own.
	if view, _ := schedulerViewFor("alice", schedKindStanding, "nightly"); view["kv_store"] != nil || view["notes"] == nil {
		t.Errorf("the View shows the agent's key-value store as the task's: %+v", view["kv_store"])
	}
	if code, _ := do("alice", "GET", "/api/console/kv-store/lists?kind=standing&id=nightly", ""); code == 200 {
		t.Error("the store is still served by task, which only the View used")
	}
	taskScope := taskOf("alice", "nightly", "agent-a").kvStore().store()
	if e := taskScope.Check("skip", []string{"s1"}, time.Now())["s1"]; e.By != notes.KVByPerson || e.From != "" {
		t.Errorf("an entry added by hand from a task's editor is the owner's, not the task's: %+v", e)
	}
	if code, _ := do("alice", "DELETE", at("/entry", "list=replied&key=post:1"), ""); code != 200 || taskScope.CountList("replied") != 1 {
		t.Errorf("delete: %d", code)
	}
	if code, _ := do("alice", "POST", at("/clear", "list=replied"), ""); code != 200 || taskScope.CountList("replied") != 0 || taskScope.CountList("skip") != 1 {
		t.Errorf("clearing one list: %d, left %v", code, taskScope.Lists())
	}

	agent := "/api/agents/agent-a/kv-store"
	if code, out := do("alice", "POST", agent+"/entry", `{"list":"muted","key":"chat:family","value":"muted"}`); code != 200 {
		t.Fatalf("agent add: %d %s", code, out)
	}
	agentScope := kvScope{db: udb, ns: factsNamespace("agent-a")}.store()
	if fmt.Sprint(agentScope.Lists()) != "[{muted 1} {skip 1}]" {
		t.Errorf("the agent's Memory pane and its task should open one key-value store: %v", agentScope.Lists())
	}
	if code, out := do("alice", "GET", agent+"/panel", ""); code != 200 || !strings.Contains(out, `"title":"Key-Value Store: Ada"`) || !strings.Contains(out, `api/agents/agent-a/kv-store/entry?list={list}\u0026key={key}`) {
		t.Errorf("agent panel: %d %s", code, out)
	}
	if code, _ := do("bob", "GET", agent+"/lists", ""); code != 404 {
		t.Errorf("another user read alice's agent: %d", code)
	}
	do("alice", "POST", agent+"/entry", `{"list":"other","key":"chat:work"}`)
	if code, _ := do("alice", "POST", agent+"/clear", ""); code != 200 || agentScope.Count() != 0 {
		t.Errorf("clear: %d", code)
	}
}

// A path that carries a query keeps it when a sub-path is added.
func TestKVStorePathKeepsTheQuery(t *testing.T) {
	for _, c := range []struct{ base, sub, q, want string }{
		{"api/console/kv-store?kind=standing&id=n", "/entry", "key={key}", "api/console/kv-store/entry?kind=standing&id=n&key={key}"},
		{"api/agents/a/kv-store", "/entry", "key={key}", "api/agents/a/kv-store/entry?key={key}"},
		{"api/agents/a/kv-store", "/clear", "", "api/agents/a/kv-store/clear"},
		{"api/console/kv-store?kind=k", "", "", "api/console/kv-store?kind=k"},
	} {
		if got := kvPath(c.base, c.sub, c.q); got != c.want {
			t.Errorf("%q %q %q: %q", c.base, c.sub, c.q, got)
		}
	}
}

// A task's notes write refused over the limit, with a list of ids as its
// largest section, says that list belongs in the key-value store; prose does not, and the
// agent-wide notes (no track beside them) never do.
func TestARefusedTaskNoteSendsItsListToTheKVStore(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	ids := make([]string, 0, 60)
	for i := 0; i < 60; i++ {
		ids = append(ids, fmt.Sprintf("post:%d", 1000+i))
	}
	kvStore := "## PLAYBOOK\nReply only to callouts.\n\n## ENGAGED\n" + strings.Join(ids, ", ") + "\n"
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
	if out := write(taskNotesCopy, map[string]any{"text": kvStore}); !strings.Contains(out, `"ENGAGED" is a list of items by id: a list like that belongs in the key-value store`) {
		t.Errorf("a whole write: %s", out)
	}
	if out := write(taskNotesCopy, map[string]any{"section": "ENGAGED", "text": strings.Join(ids, ", ")}); !strings.Contains(out, "belongs in the key-value store") {
		t.Errorf("a section write: %s", out)
	}
	if out := write(taskNotesCopy, map[string]any{"text": prose}); strings.Contains(out, "kv_store") {
		t.Errorf("prose was sent to the key-value store: %s", out)
	}
	if out := write(agentNotesCopy, map[string]any{"text": kvStore}); strings.Contains(out, "kv_store") {
		t.Errorf("the agent-wide notes were sent to the key-value store: %s", out)
	}
}

// An agent's section write that is itself a list of ids, over the task notes'
// limit, is refused without condensing the rest around it, and the refusal
// names it even when it is not the largest section; any other section over
// the limit is still condensed to fit.
func TestAKVStoreSectionIsNotCondensedAround(t *testing.T) {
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
	if !strings.Contains(err.Error(), `"ENGAGED" is a list of items by id: a list like that belongs in the key-value store`) {
		t.Errorf("the refusal does not name the list: %s", err)
	}
	if _, err := write(context.Background(), map[string]any{"section": "CYCLE", "text": strings.Repeat("A quiet night with one callout answered. ", 4)}); err == nil || condensed == 0 {
		t.Errorf("prose over the limit was not condensed around: err %v, condensed %d", err, condensed)
	}
	// The agent-wide notes have no key-value store beside them: a list there is
	// condensed around as before, and its refusal says nothing of it.
	condensed = 0
	_, err = notesWriteHandler(db, ns, "", agentNotesCopy, 300)(context.Background(), map[string]any{"section": "ENGAGED", "text": strings.Join(ids, ", ")})
	if err == nil || condensed == 0 || strings.Contains(err.Error(), "kv_store") || strings.Contains(err.Error(), "%!") {
		t.Errorf("the agent-wide notes: err %v, condensed %d", err, condensed)
	}
}

// introspect says what this run's key-value store reaches, counts and list names
// only: the agent's own, on an ordinary run and on a fire, where what its
// task kept on its own has moved in.
func TestIntrospectSaysWhatIsInTheKVStore(t *testing.T) {
	root := pinKVStores(t)
	udb := UserDB(root, "dale")
	turn := &chatTurn{user: "dale", udb: udb, agent: AgentRecord{ID: "relay"}, ctx: context.Background()}
	if got := turn.introspectKV(); got != "- Key-value store (your own exact entries by key, in lists, via kv_store; shared by your chats and scheduled tasks): nothing yet\n" {
		t.Errorf("an empty key-value store: %q", got)
	}
	turn.agentKV().store().Set("muted", []notes.KVEntry{{Key: "chat:family", Value: "secret words"}}, time.Now())
	turn.agentKV().store().Set("unsorted", []notes.KVEntry{{Key: "a"}, {Key: "b"}}, time.Now())
	if got := turn.introspectKV(); got != "- Key-value store (your own exact entries by key, in lists, via kv_store; shared by your chats and scheduled tasks): 3 in 2 lists: muted 1, unsorted 2\n" {
		t.Errorf("the agent's own: %q", got)
	}
	tn := taskOf("dale", "engage", "relay")
	tn.ownKV().Set("replied", []notes.KVEntry{{Key: "post:1"}}, time.Now())
	turn.ctx = withTaskNotes(context.Background(), tn)
	got := turn.introspectKV()
	if got != "- Key-value store (your own exact entries by key, in lists, via kv_store; shared by your chats and scheduled tasks): 4 in 3 lists: muted 1, replied 1, unsorted 2\n" || strings.Contains(got, "secret") {
		t.Errorf("on a fire: %q", got)
	}
}

// A date said to remember and to the key-value store ends at the same moment: the end
// of that day in the person's zone. The two once had a reader each, and the
// key-value store ended a date at its start, in the server's zone. What the editor
// shows is in that zone too, so saving it unchanged keeps the same moment.
func TestAKVStoreExpiryEndsWhereARememberedOneDoes(t *testing.T) {
	now := time.Now()
	day := now.AddDate(0, 0, 10).Format("2006-01-02")
	note, err := noteExpiry(day, "u", now)
	if err != nil {
		t.Fatal(err)
	}
	// A zone no server here runs in, so showing in the server's would not
	// read back the same.
	zone := time.FixedZone("UTC+5:45", 5*3600+45*60)
	s := kvScope{loc: UserLocation("u")}
	entry, err := s.expiry(day, now)
	if err != nil || !entry.Equal(note) {
		t.Errorf("%s: the key-value store ends at %v (%v), remember at %v", day, entry, err, note)
	}
	away := kvScope{loc: zone}
	at, _ := away.expiry("2w", now)
	back, err := away.expiry(away.shown(at), now)
	if err != nil || !back.Equal(at.Truncate(time.Minute)) {
		t.Errorf("shown %q read back as %v (%v), want %v", away.shown(at), back, err, at.Truncate(time.Minute))
	}
	if _, err := s.expiry("soon", now); err == nil || !strings.Contains(err.Error(), notes.ExpiryHelp) {
		t.Errorf("an unread expiry should say what is read: %v", err)
	}
	if _, err := noteExpiry("1999-01-01", "u", now); err == nil || !strings.Contains(err.Error(), "already past") {
		t.Errorf("remember should still refuse a past date: %v", err)
	}
}

// A task's notes refuse to start or grow a section named for a list its
// agent's key-value store keeps, however short: the ENGAGED section a run wrote in
// notes right after setting the same reply in the key-value store list engaged. One
// already there may stay, shrink or go, a section named for no list is
// written as before, and the owner writing in the notes panel is not held
// to it.
// Observed: 2026-12-29 00:51, a run set its reply in engaged, then wrote a
// 359-character ENGAGED section to its notes, too short for the id-list check.
func TestTaskNotesRefuseACopyOfAKVStoreList(t *testing.T) {
	pinKVStores(t)
	tn := taskOf("dale", "engage", "relay")
	tn.kvStore().store().Set("engaged", []notes.KVEntry{{Key: "post:1"}}, time.Now())
	write := tn.tool()[0].Handler
	saved := func() string { return ResolveOperatingNotes(RootDB, tn.ns, "").Text }

	_, err := write(t.Context(), map[string]any{"section": "ENGAGED", "text": "post:2 replied"})
	if err == nil || !strings.Contains(err.Error(), `the "ENGAGED" section is a copy of the key-value store list engaged (1 entry)`) || !strings.Contains(err.Error(), `list="engaged"`) || saved() != "" {
		t.Fatalf("a section for a key-value store list: %v, saved %q", err, saved())
	}
	if _, err := write(t.Context(), map[string]any{"text": "## PLAYBOOK\nreply once\n## Engaged\npost:2"}); err == nil || saved() != "" {
		t.Errorf("the same in a whole-block write: %v", err)
	}
	if _, err := write(t.Context(), map[string]any{"section": "PLAYBOOK", "text": "reply once"}); err != nil {
		t.Errorf("a section named for no list: %v", err)
	}
	// One kept from before the key-value store.
	SaveOperatingNotes(RootDB, tn.ns, "## PLAYBOOK\nreply once\n## ENGAGED\npost:1, post:2")
	if _, err := write(t.Context(), map[string]any{"text": "## PLAYBOOK\nreply once, check first\n## ENGAGED\npost:1, post:2"}); err != nil {
		t.Errorf("a whole-block write keeping it as it was: %v", err)
	}
	if _, err := write(t.Context(), map[string]any{"section": "ENGAGED", "text": "post:1, post:2, post:3"}); err == nil {
		t.Error("growing it was saved")
	}
	byOwner := context.WithValue(t.Context(), notesByPersonKey{}, true)
	if _, err := write(byOwner, map[string]any{"section": "ENGAGED", "text": "post:1, post:2, post:3"}); err != nil {
		t.Errorf("the owner's own write: %v", err)
	}
	if _, err := write(t.Context(), map[string]any{"section": "ENGAGED", "text": ""}); err != nil || strings.Contains(saved(), "ENGAGED") {
		t.Errorf("removing it: %v, left %q", err, saved())
	}
}

// With the agent's Key-value store switched off, nothing of the agent's sees a key-value store:
// its chats and its scheduled tasks get no key-value store tool, a task's prompt no
// key-value store line, introspect says it is off, and the notes point nowhere at it,
// so a section named for one of its lists is written as any other. What the
// key-value store holds is kept, and switching it back on brings it all back.
func TestTheKVStoreSwitchedOffIsHiddenNotDeleted(t *testing.T) {
	root := pinKVStores(t)
	udb := UserDB(root, "dale")
	rec, err := saveAgent(udb, AgentRecord{ID: "relay", Owner: "dale", Name: "Relay", OrchestratorPrompt: "p", DisableLedger: true})
	if err != nil {
		t.Fatal(err)
	}
	tn := taskOf("dale", "engage", "relay")
	tn.kvStore().store().Set("engaged", []notes.KVEntry{{Key: "post:1"}}, time.Now())

	if got := kvToolNames(tn.tool()); fmt.Sprint(got) != "[update_notes]" {
		t.Errorf("a task's tools with the key-value store off: %v", got)
	}
	if strings.Contains(tn.block(), "kv_store") {
		t.Errorf("a task's prompt still names the key-value store: %q", tn.block())
	}
	if _, err := tn.tool()[0].Handler(t.Context(), map[string]any{"section": "ENGAGED", "text": "post:2"}); err != nil {
		t.Errorf("with no key-value store, a section named for its list was refused: %v", err)
	}
	turn := &chatTurn{user: "dale", udb: udb, agent: rec, ctx: context.Background()}
	if got := turn.kvToolForTurn(); len(got) != 0 {
		t.Errorf("a chat with the key-value store off: %v", kvToolNames(got))
	}
	if got := turn.introspectKV(); got != "- Key-value store: off for this agent\n" {
		t.Errorf("introspect: %q", got)
	}
	if n := tn.kvStore().store().Count(); n != 1 {
		t.Errorf("switching it off lost its entries: %d", n)
	}

	rec.DisableLedger = false
	if _, err := saveAgent(udb, rec); err != nil {
		t.Fatal(err)
	}
	turn.agent = rec
	if got := kvToolNames(tn.tool()); fmt.Sprint(got) != "[update_notes kv_store]" || len(turn.kvToolForTurn()) != 1 || !strings.Contains(tn.block(), "engaged 1") {
		t.Errorf("switched back on: task %v, chat %d, block %q", got, len(turn.kvToolForTurn()), tn.block())
	}
}

// A scheduled run is told what its notes are for before it writes: its
// prompt says how full they are and where lessons and items by id go, and
// update_notes says the same, for the places this agent has. Neither says
// notes are all that lasts.
// Observed: 2026-12-29 01:14, with its notes cleared, a run's first write was
// 1,970 characters of lessons, rules and a log, and took four tries to save.
func TestATaskRunIsToldWhatItsNotesAreFor(t *testing.T) {
	root := pinKVStores(t)
	if _, err := saveAgent(UserDB(root, "dale"), AgentRecord{ID: "relay", Owner: "dale", Name: "Relay", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	tn := taskOf("dale", "engage", "relay")
	SaveOperatingNotes(RootDB, tn.ns, "## OPEN\npost 12")
	block, desc := tn.block(), tn.tool()[0].Tool.Description
	for _, want := range []string{"(15 of 1,500 characters)", "with remember", "go in the key-value store"} {
		if !strings.Contains(block, want) {
			t.Errorf("the run's prompt has no %q: %q", want, block)
		}
	}
	for _, want := range []string{"a lesson every run should know (remember)", "by id (kv_store)", "a record of what this run did"} {
		if !strings.Contains(desc, want) {
			t.Errorf("update_notes has no %q", want)
		}
	}
	if strings.Contains(desc, "worked out again from scratch") || strings.Contains(block, "only thing that survives") {
		t.Error("a run is still told its notes are all that lasts")
	}
	rec, _ := loadAgent(UserDB(root, "dale"), "relay")
	rec.DisableExplicit, rec.DisableLedger = true, true
	saveAgent(UserDB(root, "dale"), rec)
	if d := tn.tool()[0].Tool.Description; strings.Contains(d, "(remember)") || strings.Contains(d, "(key-value store)") || strings.Contains(tn.block(), "remember") {
		t.Errorf("an agent with neither is sent to them: %q", d)
	}
}

// The switch is disable_kv_store to everyone who reads it, while its Go name
// stays DisableLedger, which is what gob matches a saved agent's field by.
func TestTheKVStoreSwitchIsNamedForTheStore(t *testing.T) {
	b, _ := json.Marshal(AgentRecord{DisableLedger: true})
	if !strings.Contains(string(b), `"disable_kv_store":true`) || strings.Contains(string(b), "disable_ledger") {
		t.Errorf("the switch's JSON: %s", b)
	}
}

// create_agent and update_agent take the switch as disable_kv_store, its
// only name: disable_ledger, the name before 0.9.1396, is not read.
func TestTheAgentToolsTakeTheKVStoreSwitch(t *testing.T) {
	if !agentRecordFromArgs(map[string]any{"disable_kv_store": true}).DisableLedger {
		t.Error("create_agent did not switch the store off")
	}
	if agentRecordFromArgs(map[string]any{"disable_ledger": true}).DisableLedger {
		t.Error("create_agent read the old name")
	}
	rec := AgentRecord{}
	mergeAgentArgs(&rec, map[string]any{"disable_kv_store": true})
	if !rec.DisableLedger {
		t.Error("update_agent did not switch the store off")
	}
	mergeAgentArgs(&rec, map[string]any{"disable_ledger": false})
	if !rec.DisableLedger {
		t.Error("update_agent read the old name")
	}
	mergeAgentArgs(&rec, map[string]any{"disable_kv_store": false})
	if rec.DisableLedger {
		t.Error("update_agent did not switch the store back on")
	}
}
