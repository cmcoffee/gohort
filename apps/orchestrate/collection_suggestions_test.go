package orchestrate

// Suggestions: a reading agent files what it learned, whoever looks after the
// collection decides. What these hold is who may file one, that filing changes
// nothing in the collection, and that the curator, or else the owner, gets it.

import (
	"context"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// suggestionSetup gives alice a collection her agent Reader reads, shared with
// carol as a contributor and bob as a reader, each with an agent attached.
func suggestionSetup(t *testing.T) (*OrchestrateApp, map[string]AgentRecord) {
	t.Helper()
	store := stewardStores(t)
	T := &OrchestrateApp{AppCore: AppCore{DB: CollectionsDB()}}
	saveCollection(store("alice"), Collection{ID: "col-a", Name: "Runbooks", Owner: "alice",
		AllowedUsers: []string{"bob", "carol"}, Contributors: []string{"carol"}})
	agents := map[string]AgentRecord{}
	for _, u := range []string{"alice", "bob", "carol"} {
		a, err := saveAgent(store(u), AgentRecord{Name: "Reader", Owner: u, OrchestratorPrompt: "reads",
			AttachedCollections: []string{"col-a"}})
		if err != nil {
			t.Fatal(err)
		}
		agents[u] = a
	}
	return T, agents
}

func suggestTool(t *testing.T, T *OrchestrateApp, user string, a AgentRecord) (AgentToolDef, bool) {
	t.Helper()
	return (&chatTurn{app: T, user: user, agent: a}).suggestCollectionUpdateTool()
}

// The owner's and a contributor's agents may suggest; a reader's may not, as
// it may not add either.
func TestWhoMaySuggestIsWhoMayAlreadyAdd(t *testing.T) {
	T, agents := suggestionSetup(t)
	for user, want := range map[string]bool{"alice": true, "carol": true, "bob": false} {
		if _, ok := suggestTool(t, T, user, agents[user]); ok != want {
			t.Errorf("%s's agent has the suggestion tool: %v, want %v", user, ok, want)
		}
	}
}

// Filing changes nothing in the collection and lands in the queue, once.
func TestASuggestionIsQueuedNotApplied(t *testing.T) {
	T, agents := suggestionSetup(t)
	td, ok := suggestTool(t, T, "carol", agents["carol"])
	if !ok {
		t.Fatal("carol's agent has no suggestion tool")
	}
	if _, has := td.Tool.Parameters["collection"]; has {
		t.Error("one collection should need no collection parameter")
	}
	if _, err := td.Handler(context.Background(), map[string]any{"suggestion": "The restart steps changed."}); err == nil {
		t.Error("a suggestion with no source was filed")
	}
	args := map[string]any{"suggestion": "The restart steps changed.", "source": "https://docs.example/restart"}
	out, err := td.Handler(context.Background(), args)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "nothing in") || !strings.Contains(out, "alice") {
		t.Errorf("the reply should say nothing changed and who decides: %s", out)
	}
	if out, _ := td.Handler(context.Background(), args); !strings.Contains(out, "already suggested") {
		t.Errorf("a repeat was filed again: %s", out)
	}
	c, _ := loadCollection(UserDB(CollectionsDB(), "alice"), "alice", "col-a")
	list := T.listSuggestions(c)
	if len(list) != 1 || list[0].User != "carol" || list[0].Agent != agents["carol"].ID || list[0].Source != "https://docs.example/restart" {
		t.Fatalf("queue = %+v", list)
	}
	if len(c.IngestedURLs) != 0 {
		t.Error("filing a suggestion changed the collection")
	}
}

// The owner's switch takes the tool away, and the queue has a cap.
func TestTheOwnerCanTurnSuggestionsOffAndTheQueueIsBounded(t *testing.T) {
	T, agents := suggestionSetup(t)
	udb := UserDB(CollectionsDB(), "alice")
	c, _ := loadCollection(udb, "alice", "col-a")
	for i := 0; i < maxPendingSuggestions; i++ {
		if _, err := T.addSuggestion(c, collectionSuggestion{Text: "s" + strings.Repeat("!", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := T.addSuggestion(c, collectionSuggestion{Text: "one more"}); err == nil {
		t.Error("the queue took one past its cap")
	}
	c.SuggestionsOff = true
	saveCollection(udb, c)
	if _, ok := suggestTool(t, T, "alice", agents["alice"]); ok {
		t.Error("suggestions are off and the agent still has the tool")
	}
}

// The agent in charge of a collection changes it directly, so it gets no
// suggestion tool for it, and its own tool carries the queue.
func TestTheCuratorWorksTheQueue(t *testing.T) {
	T, agents := suggestionSetup(t)
	udb := UserDB(CollectionsDB(), "alice")
	c, _ := loadCollection(udb, "alice", "col-a")
	c.CuratorAgent = agents["alice"].ID
	saveCollection(udb, c)
	if _, ok := suggestTool(t, T, "alice", agents["alice"]); ok {
		t.Error("the curator was handed a suggestion tool for the collection it writes")
	}
	td, ok := suggestTool(t, T, "carol", agents["carol"])
	if !ok {
		t.Fatal("carol's agent lost its tool when a curator was named")
	}
	if !strings.Contains(td.Tool.Description, "its owner, alice") {
		t.Errorf("the tool should say suggestions go to the owner: %s", td.Tool.Description)
	}
	if _, err := td.Handler(context.Background(), map[string]any{"suggestion": "Add the v2 runbook.", "source": "the user said so"}); err != nil {
		t.Fatal(err)
	}
	if n := len(T.listSuggestions(c)); n != 1 {
		t.Errorf("the suggestion should wait for the owner: %d waiting", n)
	}
	// The submitter's tool has no queue: suggestions are the owner's.
	gt := T.submitTool([]Collection{c}, agents["alice"].ID).(*GroupedTool)
	if got := strings.Join(gt.ActionNames(), ","); got != "add_file,add_text,add_url,docs" {
		t.Errorf("the submitter's tool: %s", got)
	}
}

// Deleting a collection takes its queue with it.
func TestDeletingACollectionDropsItsQueue(t *testing.T) {
	T, _ := suggestionSetup(t)
	c, _ := loadCollection(UserDB(CollectionsDB(), "alice"), "alice", "col-a")
	if _, err := T.addSuggestion(c, collectionSuggestion{Text: "x"}); err != nil {
		t.Fatal(err)
	}
	T.dropAllSuggestions(c)
	if n := len(T.listSuggestions(c)); n != 0 {
		t.Errorf("%d suggestions outlived the drop", n)
	}
}

// A held page left unanswered goes after the days the setting gives (7 by
// default), counted from a ruling when one came since; 0 keeps them. Held
// pages and suggestions are capped apart, so pages a run held leave room for
// people's suggestions.
func TestHeldPagesExpireAndAreCappedApart(t *testing.T) {
	T, _ := suggestionSetup(t)
	withActivityLog(t)
	c, _ := loadCollection(UserDB(CollectionsDB(), "alice"), "alice", "col-a")
	db := T.suggestionsDB(c)
	now := time.Now()
	put := func(s collectionSuggestion) {
		s.Collection = c.ID
		db.Set(collectionSuggestionsTable, c.ID+"/"+s.ID, s)
	}
	put(collectionSuggestion{ID: "old", Kind: heldKind, Text: "held long ago", Title: "Old page", Created: now.Add(-8 * 24 * time.Hour)})
	put(collectionSuggestion{ID: "ruled", Kind: heldKind, Text: "ruled on lately", Created: now.Add(-8 * 24 * time.Hour), RulingAt: now.Add(-24 * time.Hour)})
	put(collectionSuggestion{ID: "new", Kind: heldKind, Text: "held today", Created: now.Add(-time.Hour)})
	put(collectionSuggestion{ID: "sugg", Text: "an old suggestion", Created: now.Add(-30 * 24 * time.Hour)})
	ids := func() string {
		var out []string
		for _, r := range T.suggestionRows(c) {
			out = append(out, r.ID)
		}
		return strings.Join(out, ",")
	}
	if got := ids(); got != "sugg,ruled,new" {
		t.Fatalf("after a week: %s", got)
	}
	if _, ok := T.findSuggestion(c, "old"); ok {
		t.Error("the expired page is still stored")
	}
	// The collection's History says so.
	if got := historyLines(c.ID); len(got) != 1 || got[0] != `Collection upkeep: 1 held page expired after 7 days unanswered: "Old page".` {
		t.Errorf("History: %q", got)
	}

	tdb := &DBase{Store: kvlite.MemStore()}
	tdb.Set(WebTable, tuneHeldPageDays, float64(0))
	SetTunablesDB(tdb)
	t.Cleanup(func() { SetTunablesDB(nil) })
	put(collectionSuggestion{ID: "older", Kind: heldKind, Text: "held a year ago", Created: now.Add(-365 * 24 * time.Hour)})
	if got := ids(); !strings.Contains(got, "older") {
		t.Errorf("0 should keep them: %s", got)
	}

	for i := 0; i < maxPendingSuggestions; i++ {
		put(collectionSuggestion{ID: "h" + strings.Repeat("x", i+1), Kind: heldKind, Text: "page " + strings.Repeat("!", i), Created: now})
	}
	if _, err := T.addSuggestion(c, collectionSuggestion{Kind: heldKind, Text: "one page more"}); err == nil {
		t.Error("held pages went past their cap")
	}
	if _, err := T.addSuggestion(c, collectionSuggestion{Text: "a person's suggestion"}); err != nil {
		t.Errorf("held pages left no room for a suggestion: %v", err)
	}
}

// An administrator's reading agent suggests to the deployment's shared
// collection on any run, a schedule's or a wake's too: a suggestion changes
// nothing until a person accepts it (0.9.1345; 0.9.1344 asked for a proved
// turn). Another user's agent is not offered it.
func TestAnAdminsAgentSuggestsToTheDeploymentsCollectionOnAnyRun(t *testing.T) {
	store := stewardStores(t)
	auth := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prevAuth })
	AuthSetUser(auth, "root", "pw", true)
	T := &OrchestrateApp{AppCore: AppCore{DB: CollectionsDB()}}
	RootDB.Set(GlobalCollectionsTable, "dk", Collection{ID: "dk", Name: "Shared", Scope: CollectionScopeDeployment})
	a, err := saveAgent(store("root"), AgentRecord{Name: "Reader", Owner: "root", OrchestratorPrompt: "reads",
		AttachedCollections: []string{"dk"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, proved := range []bool{false, true} {
		if _, ok := (&chatTurn{app: T, user: "root", agent: a, adminProved: proved}).suggestCollectionUpdateTool(); !ok {
			t.Errorf("an admin's turn (proved %v) was not offered the tool", proved)
		}
	}
	AuthSetUser(auth, "bob", "pw", false)
	b, err := saveAgent(store("bob"), AgentRecord{Name: "Reader", Owner: "bob", OrchestratorPrompt: "reads",
		AttachedCollections: []string{"dk"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := (&chatTurn{app: T, user: "bob", agent: b, adminProved: true}).suggestCollectionUpdateTool(); ok {
		t.Error("a non-admin's agent was offered suggestions to the deployment's collection")
	}
}
