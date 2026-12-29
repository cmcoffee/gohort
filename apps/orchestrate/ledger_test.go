package orchestrate

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notes"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A scheduled run's ledger is the TASK's, beside its notes: what one run sets
// the next finds, the run's prompt says what lists it holds, and the entries
// end with the task.
func TestATaskKeepsItsLedgerBesideItsNotes(t *testing.T) {
	root := pinRootDB(t)
	tn := newTaskNotes(notes.TaskSurfaceStanding, "dale", "engage")
	tools := tn.tool()
	if len(tools) != 2 || tools[0].Tool.Name != "update_notes" || tools[1].Tool.Name != "ledger" {
		t.Fatalf("a fire's notes tools: %v", ledgerToolNames(tools))
	}
	ledger := tools[1].Handler
	out, err := ledger(t.Context(), map[string]any{"action": "set", "list": "replied", "entries": []any{
		map[string]any{"key": "post:490a7b72", "value": "replied"},
		map[string]any{"key": "post:12", "value": "replied"},
	}})
	if err != nil || out != "Set 2 (2 new) in replied. It holds 2 of 2,000." {
		t.Fatalf("set: %q %v", out, err)
	}
	if out, _ := ledger(t.Context(), map[string]any{"action": "set", "list": "skip", "key": "post:11", "value": "3 tries", "expires": "7d"}); !strings.HasPrefix(out, "Set 1 (1 new) in skip.") {
		t.Errorf("a second list: %q", out)
	}
	if out, _ := ledger(t.Context(), map[string]any{"action": "set", "list": "skip", "key": "post:11", "value": "4 tries"}); !strings.HasPrefix(out, "Set 1 (0 new) in skip.") {
		t.Errorf("setting a key again: %q", out)
	}
	out, err = tn.tool()[1].Handler(t.Context(), map[string]any{"action": "check", "list": "replied", "keys": []any{"post:490a7b72", "post:11"}})
	if err != nil || !strings.HasPrefix(out, "1 of 2 in replied:\npost:490a7b72 = replied (set ") || !strings.HasSuffix(out, "post:11: not in it") {
		t.Errorf("the next run's check: %q %v", out, err)
	}
	if got := tn.block(); !strings.HasSuffix(got, notes.LedgerLine([]notes.LedgerList{{Name: "replied", Count: 2}, {Name: "skip", Count: 1}})) {
		t.Errorf("the run's prompt does not say what it holds: %q", got)
	}
	if out, _ := ledger(t.Context(), map[string]any{"action": "list"}); out != "Lists: replied 2, skip 1. List one by name for its entries." {
		t.Errorf("list with no list: %q", out)
	}
	if out, _ := ledger(t.Context(), map[string]any{"action": "list", "list": "replied", "prefix": "post:"}); !strings.HasPrefix(out, "replied, 1 to 2 of 2, newest first:\npost:") {
		t.Errorf("list: %q", out)
	}
	if out, _ := ledger(t.Context(), map[string]any{"action": "check", "list": "skip", "keys": []any{"post:11"}}); !strings.Contains(out, "4 tries (set ") || strings.Contains(out, "until") {
		t.Errorf("setting again without expires keeps no expiry: %q", out)
	}
	if n := (ledgerScope{db: root, ns: factsNamespace("engage")}).store().Count(); n != 0 {
		t.Errorf("a task's entries reached an agent's: %d", n)
	}
	tn.drop()
	if n := tn.ledger().store().Count(); n != 0 {
		t.Errorf("the entries outlived the task: %d", n)
	}
}

// Every call that reads or writes entries names a list; one that does not is
// refused with the lists there are, and a bad name is refused rather than read
// as an empty list. The entries set before lists are the list unsorted.
func TestEveryLedgerCallNamesAList(t *testing.T) {
	pinRootDB(t)
	tn := newTaskNotes(notes.TaskSurfaceStanding, "dale", "lists")
	ledger := tn.tool()[1].Handler
	if _, err := ledger(t.Context(), map[string]any{"action": "set", "key": "a"}); err == nil || !strings.HasPrefix(err.Error(), "a list is required") || strings.Contains(err.Error(), "The lists there are") {
		t.Errorf("a set with no list, none there yet: %v", err)
	}
	ledger(t.Context(), map[string]any{"action": "set", "list": "replied", "key": "a"})
	if _, err := ledger(t.Context(), map[string]any{"action": "check", "keys": []any{"a"}}); err == nil || !strings.HasSuffix(err.Error(), "The lists there are: replied 1") {
		t.Errorf("a check with no list: %v", err)
	}
	if _, err := ledger(t.Context(), map[string]any{"action": "check", "list": "Has Space", "keys": []any{"k"}}); err == nil {
		t.Error("a bad list name was read as an empty list")
	}
	// What a scope held before lists is in its first table.
	notes.LedgerScope{DB: RootDB, NS: tn.ns}.Set("unsorted", []notes.LedgerEntry{{Key: "old"}}, time.Now())
	if !RootDB.Get(notes.LedgerTable(tn.ns), "old", new(notes.LedgerEntry)) {
		t.Fatal("unsorted is not the first table")
	}
	if out, _ := ledger(t.Context(), map[string]any{"action": "check", "list": "unsorted", "keys": []any{"old"}}); !strings.HasPrefix(out, "1 of 1 in unsorted") {
		t.Errorf("unsorted: %q", out)
	}
}

// An expiry on the call applies to every entry without its own; a bad one
// refuses the whole set.
func TestTheLedgerReadsExpiry(t *testing.T) {
	pinRootDB(t)
	tn := newTaskNotes(notes.TaskSurfaceStanding, "dale", "exp")
	ledger := tn.tool()[1].Handler
	if _, err := ledger(t.Context(), map[string]any{"action": "set", "list": "skip", "expires": "24h", "entries": []any{
		map[string]any{"key": "a"},
		map[string]any{"key": "b", "expires": "2099-01-01"},
	}}); err != nil {
		t.Fatal(err)
	}
	got := tn.ledger().store().Check("skip", []string{"a", "b"}, time.Now())
	if d := time.Until(got["a"].Expires); d < 23*time.Hour || d > 25*time.Hour {
		t.Errorf("a: the call's expiry was not applied: %v", got["a"].Expires)
	}
	if got["b"].Expires.Year() != 2099 {
		t.Errorf("b: its own expiry was not kept: %v", got["b"].Expires)
	}
	if _, err := ledger(t.Context(), map[string]any{"action": "set", "list": "skip", "entries": []any{map[string]any{"key": "c"}, map[string]any{"key": "d", "expires": "someday"}}}); err == nil || !strings.HasPrefix(err.Error(), "not saved: d: ") {
		t.Errorf("a bad expiry: %v", err)
	}
	if n := tn.ledger().store().CountList("skip"); n != 2 {
		t.Errorf("a refused set half landed: %d", n)
	}
}

// A refused write says why and keeps nothing; an unknown action names the
// four there are.
func TestTheLedgerSaysWhatItRefused(t *testing.T) {
	pinRootDB(t)
	ledger := newTaskNotes(notes.TaskSurfaceMonitor, "dale", "pr-12").tool()[1].Handler
	if _, err := ledger(t.Context(), map[string]any{"action": "set", "list": "docs", "key": "doc", "value": strings.Repeat("v", notes.LedgerValueCap+1)}); err == nil || !strings.HasPrefix(err.Error(), "not saved: ") {
		t.Errorf("an over-long value: %v", err)
	}
	if _, err := ledger(t.Context(), map[string]any{"action": "add", "list": "docs"}); err == nil || !strings.Contains(err.Error(), "check, set, remove, list") {
		t.Errorf("an unknown action: %v", err)
	}
	if _, err := ledger(t.Context(), map[string]any{"action": "check", "list": "docs"}); err == nil {
		t.Error("a check with no keys answered")
	}
}

// Any other run gets the agent's own ledger, in its memory store; a fire and
// a sub-agent inside one get none, so no errand writes another's ledger. An
// entry the owner set says so.
func TestAnAgentsOwnLedgerIsNotOnAFire(t *testing.T) {
	pinRootDB(t)
	udb := &DBase{Store: kvlite.MemStore()}
	turn := &chatTurn{user: "dale", udb: udb, agent: AgentRecord{ID: "relay"}, ctx: context.Background()}
	tools := turn.ledgerToolForTurn()
	if len(tools) != 1 || tools[0].Tool.Name != "ledger" {
		t.Fatalf("an agent's turn: %v", ledgerToolNames(tools))
	}
	byOwner := context.WithValue(t.Context(), ledgerByPersonKey{}, true)
	if _, err := tools[0].Handler(byOwner, map[string]any{"action": "set", "list": "muted", "key": "chat:family", "value": "muted"}); err != nil {
		t.Fatal(err)
	}
	e := turn.agentLedger().store().Check("muted", []string{"chat:family"}, time.Now())["chat:family"]
	if e.Value != "muted" || e.By != notes.LedgerByPerson {
		t.Errorf("the agent's entry: %+v", e)
	}
	turn.ctx = withTaskNotes(context.Background(), newTaskNotes(notes.TaskSurfaceStanding, "dale", "engage"))
	if got := turn.ledgerToolForTurn(); len(got) != 0 {
		t.Errorf("a fire also got the agent's own ledger: %v", ledgerToolNames(got))
	}
}

// The agent's own ledger waits behind load_tool, its name is the framework's,
// and the old name is free again.
func TestTheLedgerIsOnDemandAndReserved(t *testing.T) {
	if !onDemandTools["ledger"] || onDemandTools["track"] {
		t.Error("the agent's ledger is in every catalog inline")
	}
	if !IsReservedToolName("ledger") || IsReservedToolName("track") {
		t.Error("a custom tool can take the name ledger, or still cannot take track")
	}
	if !graphUngroundingTools["ledger"] {
		t.Error("a reply that only checked its own ledger counts as having read something")
	}
}

func ledgerToolNames(tools []AgentToolDef) []string {
	var out []string
	for _, td := range tools {
		out = append(out, td.Tool.Name)
	}
	return out
}

// The index line an agent sees before loading it says what it is on its own.
func TestTheLedgerReadsWholeInTheLoadIndex(t *testing.T) {
	line := deferredIndexLine(ledgerToolDef(ledgerScope{}))
	if line != "- `ledger` Exact entries by key in named lists, like ids handled or to skip.\n" {
		t.Errorf("index line: %q", line)
	}
}

// The owner reads, adds to, corrects and clears what a task and an agent have
// kept, through one editor; a write by hand says so; nobody else reaches it.
func TestTheOwnerEditsTheLedger(t *testing.T) {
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
	task := "/api/console/ledger%s?kind=standing&id=nightly%s"
	at := func(sub, extra string) string { return fmt.Sprintf(task, sub, extra) }

	// New list names the list in the form; New entry in the query.
	if code, out := do("alice", "POST", at("/entry", ""), `{"list":"replied","key":"post:1","value":"replied"}`); code != 200 || !strings.Contains(out, "Set 1 (1 new) in replied") {
		t.Fatalf("new list: %d %s", code, out)
	}
	if code, out := do("alice", "POST", at("/entry", "&list=replied"), `{"key":"post:2","value":"replied"}`); code != 200 || !strings.Contains(out, "Set 1 (1 new) in replied") {
		t.Fatalf("new entry: %d %s", code, out)
	}
	if code, out := do("alice", "POST", at("/entry", ""), `{"key":"loose","value":"x"}`); code != 400 || !strings.Contains(out, "a list is required") {
		t.Errorf("an entry with no list: %d %s", code, out)
	}
	if code, out := do("alice", "POST", at("/entry", "&list=replied"), `{"key":"x","expires":"yesterday"}`); code != 400 || !strings.Contains(out, "expires") {
		t.Errorf("a bad expiry: %d %s", code, out)
	}
	if code, out := do("alice", "POST", at("/entry", "&list=replied&key=post:1"), `{"list":"elsewhere","key":"ignored","value":"skip","expires":"2099-01-01 10:00"}`); code != 200 {
		t.Fatalf("edit: %d %s", code, out)
	}
	code, out := do("alice", "GET", at("", "&list=replied"), "")
	if code != 200 || !strings.Contains(out, `"key":"post:1","value":"skip"`) || !strings.Contains(out, `"by":"you"`) || !strings.Contains(out, `"until":"2099-01-01 10:00"`) || strings.Contains(out, "ignored") {
		t.Errorf("the list's entries: %d %s", code, out)
	}
	if code, out := do("alice", "GET", at("/entry", "&list=replied&key=post:1"), ""); code != 200 || !strings.Contains(out, `"expires":"2099-01-01 10:00"`) {
		t.Errorf("one entry: %d %s", code, out)
	}
	do("alice", "POST", at("/entry", ""), `{"list":"skip","key":"s1"}`)
	if code, out := do("alice", "GET", at("/lists", ""), ""); code != 200 || out != `[{"value":"replied","label":"replied (2 of 2,000)"},{"value":"skip","label":"skip (1 of 2,000)"}]`+"\n" {
		t.Errorf("lists: %d %q", code, out)
	}
	if code, out := do("alice", "GET", at("/panel", ""), ""); code != 200 || !strings.Contains(out, `"title":"Ledger: this task"`) || !strings.Contains(out, `"type":"select_view"`) || !strings.Contains(out, `"options_source":"api/console/ledger/lists?id=nightly\u0026kind=standing"`) || !strings.Contains(out, `api/console/ledger?id=nightly\u0026kind=standing\u0026list={list}`) {
		t.Errorf("panel: %d %s", code, out)
	}
	if code, _ := do("bob", "GET", at("/lists", ""), ""); code != 404 {
		t.Errorf("another user read alice's task: %d", code)
	}
	if code, _ := do("bob", "POST", at("/entry", ""), `{"list":"x","key":"x","value":"y"}`); code != 404 {
		t.Errorf("another user wrote alice's task: %d", code)
	}
	view, _ := schedulerViewFor("alice", schedKindStanding, "nightly")
	if lg, _ := view["ledger"].(map[string]any); lg == nil || lg["summary"] != "3 entries its runs have kept in the ledger, looked up by key: replied 2, skip 1." || lg["panel"] != "api/console/ledger/panel?id=nightly&kind=standing" {
		t.Errorf("the View's ledger: %+v", view["ledger"])
	}
	taskScope := newTaskNotes(notes.TaskSurfaceStanding, "alice", "nightly").ledger().store()
	if code, _ := do("alice", "DELETE", at("/entry", "&list=replied&key=post:1"), ""); code != 200 || taskScope.CountList("replied") != 1 {
		t.Errorf("delete: %d", code)
	}
	if code, _ := do("alice", "POST", at("/clear", "&list=replied"), ""); code != 200 || taskScope.CountList("replied") != 0 || taskScope.CountList("skip") != 1 {
		t.Errorf("clearing one list: %d, left %v", code, taskScope.Lists())
	}

	agent := "/api/agents/agent-a/ledger"
	if code, out := do("alice", "POST", agent+"/entry", `{"list":"muted","key":"chat:family","value":"muted"}`); code != 200 {
		t.Fatalf("agent add: %d %s", code, out)
	}
	agentScope := ledgerScope{db: udb, ns: factsNamespace("agent-a")}.store()
	if n := agentScope.Count(); n != 1 {
		t.Errorf("the agent's entry is not in its memory store: %d", n)
	}
	if code, out := do("alice", "GET", agent+"/panel", ""); code != 200 || !strings.Contains(out, `"title":"Ledger: Ada"`) || !strings.Contains(out, `api/agents/agent-a/ledger/entry?list={list}\u0026key={key}`) {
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
func TestLedgerPathKeepsTheQuery(t *testing.T) {
	for _, c := range []struct{ base, sub, q, want string }{
		{"api/console/ledger?kind=standing&id=n", "/entry", "key={key}", "api/console/ledger/entry?kind=standing&id=n&key={key}"},
		{"api/agents/a/ledger", "/entry", "key={key}", "api/agents/a/ledger/entry?key={key}"},
		{"api/agents/a/ledger", "/clear", "", "api/agents/a/ledger/clear"},
		{"api/console/ledger?kind=k", "", "", "api/console/ledger?kind=k"},
	} {
		if got := ledgerPath(c.base, c.sub, c.q); got != c.want {
			t.Errorf("%q %q %q: %q", c.base, c.sub, c.q, got)
		}
	}
}

// A task's notes write refused over the limit, with a list of ids as its
// largest section, says that list belongs in the ledger; prose does not, and the
// agent-wide notes (no track beside them) never do.
func TestARefusedTaskNoteSendsItsListToTheLedger(t *testing.T) {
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
	if out := write(taskNotesCopy, map[string]any{"text": ledger}); !strings.Contains(out, `"ENGAGED" is a list of items by id: a list like that belongs in the ledger`) {
		t.Errorf("a whole write: %s", out)
	}
	if out := write(taskNotesCopy, map[string]any{"section": "ENGAGED", "text": strings.Join(ids, ", ")}); !strings.Contains(out, "belongs in the ledger") {
		t.Errorf("a section write: %s", out)
	}
	if out := write(taskNotesCopy, map[string]any{"text": prose}); strings.Contains(out, "ledger") {
		t.Errorf("prose was sent to the ledger: %s", out)
	}
	if out := write(agentNotesCopy, map[string]any{"text": ledger}); strings.Contains(out, "ledger") {
		t.Errorf("the agent-wide notes were sent to the ledger: %s", out)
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
	if !strings.Contains(err.Error(), `"ENGAGED" is a list of items by id: a list like that belongs in the ledger`) {
		t.Errorf("the refusal does not name the list: %s", err)
	}
	if _, err := write(context.Background(), map[string]any{"section": "CYCLE", "text": strings.Repeat("A quiet night with one callout answered. ", 4)}); err == nil || condensed == 0 {
		t.Errorf("prose over the limit was not condensed around: err %v, condensed %d", err, condensed)
	}
	// The agent-wide notes have no ledger beside them: a list there is
	// condensed around as before, and its refusal says nothing of it.
	condensed = 0
	_, err = notesWriteHandler(db, ns, "", agentNotesCopy, 300)(context.Background(), map[string]any{"section": "ENGAGED", "text": strings.Join(ids, ", ")})
	if err == nil || condensed == 0 || strings.Contains(err.Error(), "ledger") || strings.Contains(err.Error(), "%!") {
		t.Errorf("the agent-wide notes: err %v, condensed %d", err, condensed)
	}
}

// introspect says what this run's ledger reaches, counts and list names
// only: the agent's own on an ordinary run, the task's on a fire.
func TestIntrospectSaysWhatIsInTheLedger(t *testing.T) {
	pinRootDB(t)
	udb := &DBase{Store: kvlite.MemStore()}
	turn := &chatTurn{user: "dale", udb: udb, agent: AgentRecord{ID: "relay"}, ctx: context.Background()}
	if got := turn.introspectLedger(); got != "- Ledger (your own exact entries by key, in lists, via ledger): nothing yet\n" {
		t.Errorf("an empty ledger: %q", got)
	}
	turn.agentLedger().store().Set("muted", []notes.LedgerEntry{{Key: "chat:family", Value: "secret words"}}, time.Now())
	turn.agentLedger().store().Set("unsorted", []notes.LedgerEntry{{Key: "a"}, {Key: "b"}}, time.Now())
	if got := turn.introspectLedger(); got != "- Ledger (your own exact entries by key, in lists, via ledger): 3 in 2 lists: muted 1, unsorted 2\n" {
		t.Errorf("the agent's own: %q", got)
	}
	tn := newTaskNotes(notes.TaskSurfaceStanding, "dale", "engage")
	tn.ledger().store().Set("replied", []notes.LedgerEntry{{Key: "post:1"}}, time.Now())
	turn.ctx = withTaskNotes(context.Background(), tn)
	got := turn.introspectLedger()
	if got != "- Ledger for this scheduled task (exact entries by key, in lists, via ledger, deleted with the task): 1 in 1 list: replied 1\n" || strings.Contains(got, "secret") {
		t.Errorf("on a fire: %q", got)
	}
}

// A date said to remember and to the ledger ends at the same moment: the end
// of that day in the person's zone. The two once had a reader each, and the
// ledger ended a date at its start, in the server's zone. What the editor
// shows is in that zone too, so saving it unchanged keeps the same moment.
func TestALedgerExpiryEndsWhereARememberedOneDoes(t *testing.T) {
	now := time.Now()
	day := now.AddDate(0, 0, 10).Format("2006-01-02")
	note, err := noteExpiry(day, "u", now)
	if err != nil {
		t.Fatal(err)
	}
	// A zone no server here runs in, so showing in the server's would not
	// read back the same.
	zone := time.FixedZone("UTC+5:45", 5*3600+45*60)
	s := ledgerScope{loc: UserLocation("u")}
	entry, err := s.expiry(day, now)
	if err != nil || !entry.Equal(note) {
		t.Errorf("%s: the ledger ends at %v (%v), remember at %v", day, entry, err, note)
	}
	away := ledgerScope{loc: zone}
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
