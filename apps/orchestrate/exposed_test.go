package orchestrate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appagents"
)

// A Hidden app-agent (Servitor Investigator / Guide Author style) must never be
// publicly exposable, even if a stale Exposed flag lingers on a shadow — that
// was the "why is this on my dashboard" leak. But the guard must be scoped so a
// user's own published agent and a deliberately-visible app-agent are untouched.
func TestHiddenAppAgentNotPubliclyExposable(t *testing.T) {
	appagents.RegisterAppAgent(appagents.AppAgentSpec{ID: "test-hidden-appagent-xyz", Name: "TestHidden", Hidden: true})
	if publiclyExposable(AgentRecord{ID: "test-hidden-appagent-xyz", ShowOnDashboard: true}) {
		t.Fatal("Hidden app-agent must not be publicly exposable even when Exposed=true")
	}

	// A non-app-agent (a user's own agent) with Exposed=true still exposes.
	if !publiclyExposable(AgentRecord{ID: "not-an-app-agent", ShowOnDashboard: true}) {
		t.Fatal("a normal Exposed agent should remain exposable")
	}

	// An app-agent an app deliberately registers non-Hidden can still expose.
	appagents.RegisterAppAgent(appagents.AppAgentSpec{ID: "test-visible-appagent-xyz", Name: "TestVisible", Hidden: false})
	if !publiclyExposable(AgentRecord{ID: "test-visible-appagent-xyz", ShowOnDashboard: true}) {
		t.Fatal("a non-Hidden app-agent with Exposed=true should remain exposable")
	}
}

// The dashboard card for one of the viewer's own agents opens the restricted
// chat, as a published agent's card does: /agents/<id>, which resolves for
// the owner alone. A sub-agent is not offered and does not resolve, and an
// agent's id never shadows a published slug.
func TestAnOwnAgentsCardOpensTheRestrictedChat(t *testing.T) {
	T, udb, user := newTestOrchestrate(t)
	pinRootDB(t)
	a, err := saveAgent(udb, AgentRecord{Owner: user, Name: "Scout", OrchestratorPrompt: "Find things."})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := saveAgent(udb, AgentRecord{Owner: user, Name: "Helper", OrchestratorPrompt: "Help.", OwnedBy: a.ID})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: "gohort_session", Value: token})
	var paths []string
	for _, c := range T.DashboardPinnable(req) {
		paths = append(paths, c.Path)
		if strings.HasPrefix(c.Path, "/orchestrate/") {
			t.Errorf("a card opens the full console: %s", c.Path)
		}
	}
	if !strings.Contains(strings.Join(paths, " "), "/agents/"+a.ID) {
		t.Fatalf("the agent's card: %v", paths)
	}
	got, entry, ok := T.LookupExposedAgent(req, a.ID)
	if !ok || got.ID != a.ID || entry.Owner != user || !T.AgentReachableBy(req, entry.Slug, entry.Owner, got.AllowedUsers, got.Everyone) {
		t.Fatalf("the owner's card did not open the agent: ok=%v entry=%+v", ok, entry)
	}
	if _, _, ok := T.LookupExposedAgent(req, sub.ID); ok {
		t.Error("a sub-agent opened on its own")
	}
	nobody := httptest.NewRequest(http.MethodGet, "/", nil)
	if _, _, ok := T.LookupExposedAgent(nobody, a.ID); ok {
		t.Error("someone not signed in opened the agent")
	}
}

// A card someone already switched on keeps its place: the old console path
// in their dashboard preferences becomes the restricted one, and a session
// link that happens to share the prefix is left alone.
func TestOwnAgentCardsMoveToTheRestrictedChat(t *testing.T) {
	newTestOrchestrate(t)
	pinRootDB(t)
	RenameDashboardCardPaths("alice", func(p string) string { return p }) // no prefs yet: nothing to do
	SetDashboardOrderOf("alice", []string{"/notes", "/orchestrate/?agent=a1", "/orchestrate/?agent=a1&session=s"})
	T := &OrchestrateApp{}
	T.migrateOwnAgentCardPaths()
	got := DashboardOrderOf("alice", []string{"/agents/a1", "/notes", "/orchestrate/?agent=a1&session=s"})
	if strings.Join(got, " ") != "/notes /agents/a1 /orchestrate/?agent=a1&session=s" {
		t.Errorf("after the move the order reads %v", got)
	}
}

// A new account has no agents of its own, and the dashboard gear does not
// offer it the framework's retired seeds as if it had: not Chat (retired) and
// not Research (an engine apps run by id). Neither opens from a card either,
// so a pin made before this, or a typed /agents/<id>, reaches nothing.
func TestTheDashboardOffersNoRetiredSeedsAsYourOwn(t *testing.T) {
	T, _, user := newTestOrchestrate(t)
	pinRootDB(t)
	token := AuthCreateSession(T.DB, user)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: "gohort_session", Value: token})
	for _, id := range []string{"seed-chat", "seed-research"} {
		if _, ok := seedAgentByID(id); !ok {
			t.Fatalf("%s is not a seed here, so this proves nothing", id)
		}
		for _, c := range T.DashboardPinnable(req) {
			if c.Path == "/agents/"+id {
				t.Errorf("the gear offers %s (%s) as the viewer's own agent", c.Name, id)
			}
		}
		if _, _, ok := T.LookupExposedAgent(req, id); ok {
			t.Errorf("a card for %s opens a chat with it", id)
		}
	}
}

// One dashboard load walks every user's agents once: its cards and its pins
// both read the pool, and the walks took most of the load's time. The pool is
// kept for that request only, never handed to the next, and not at all for a
// request whose context never ends.
func TestOneRequestWalksTheAgentPoolOnce(t *testing.T) {
	T := slugClashFixture(t)
	publish := func(id, name string) {
		UserDB(T.DB, "alice").Set(agentsTable, id, AgentRecord{ID: id, Name: name, Owner: "alice", OrchestratorPrompt: "help", Everyone: true, ShowOnDashboard: true})
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	first := T.exposedAgentsFor(r)
	publish("dddd4444-0000-4000-8000-000000000005", "Late Arrival")
	if again := T.exposedAgentsFor(r); len(again) != len(first) {
		t.Errorf("the same request walked the pool again: %d rows, then %d", len(first), len(again))
	}

	// A request that never ends is not kept: the next one would get its pool.
	bg := httptest.NewRequest(http.MethodGet, "/", nil)
	if got := T.exposedAgentsFor(bg); len(got) != len(first)+1 {
		t.Errorf("an unending request was handed a kept pool: %d rows, want %d", len(got), len(first)+1)
	}
	publish("eeee5555-0000-4000-8000-000000000006", "Later Still")
	if got := T.exposedAgentsFor(httptest.NewRequest(http.MethodGet, "/", nil)); len(got) != len(first)+2 {
		t.Errorf("one unending request's pool reached the next: %d rows, want %d", len(got), len(first)+2)
	}

	// Once the request ends its pool goes, and a later one reads the store.
	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, kept := exposedMemo.Load(ctx); !kept {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a finished request's pool was kept")
		}
		time.Sleep(5 * time.Millisecond)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	if got := T.exposedAgentsFor(httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx2)); len(got) != len(first)+2 {
		t.Errorf("a new request was handed an old pool: %d rows, want %d", len(got), len(first)+2)
	}
}

// The dashboard's two calls are the ones that read the pool per request.
func TestTheDashboardsCallsShareTheRequestsPool(t *testing.T) {
	T := slugClashFixture(t)
	for name, call := range map[string]func(*http.Request) []DashboardCard{
		"cards": T.DashboardCards, "pins": T.DashboardPinnable,
	} {
		ctx, cancel := context.WithCancel(context.Background())
		r := slugViewer(t, "alice").WithContext(ctx)
		call(r)
		if _, kept := exposedMemo.Load(ctx); !kept {
			t.Errorf("the dashboard's %s walked the pool without keeping it for the request's other call", name)
		}
		cancel()
	}
}

// An agent its owner shared with someone already has a card on the owner's
// dashboard (the owner reaches every agent of theirs in the pool), so the
// gear does not offer it again as a card of their own: that showed the same
// agent twice, one card per path. An agent shared with nobody is still offered.
func TestASharedAgentIsOnItsOwnersDashboardOnce(t *testing.T) {
	T, udb, user := newTestOrchestrate(t)
	pinRootDB(t)
	shared, err := saveAgent(udb, AgentRecord{Owner: user, Name: "Lent", OrchestratorPrompt: "Help.", AllowedUsers: []string{"bob"}})
	if err != nil {
		t.Fatal(err)
	}
	kept, err := saveAgent(udb, AgentRecord{Owner: user, Name: "Kept", OrchestratorPrompt: "Help."})
	if err != nil {
		t.Fatal(err)
	}
	token := AuthCreateSession(T.DB, user)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: "gohort_session", Value: token})
	cards := 0
	for _, c := range T.DashboardCards(req) {
		if c.Path == "/agents/"+ExposedSlug(shared) {
			cards++
		}
	}
	if cards != 1 {
		t.Fatalf("the shared agent has %d cards on its owner's dashboard, want 1, so this proves nothing", cards)
	}
	offered := map[string]bool{}
	for _, c := range T.DashboardPinnable(req) {
		offered[c.Path] = true
	}
	if offered["/agents/"+shared.ID] {
		t.Error("the gear offers the shared agent again beside its card")
	}
	if !offered["/agents/"+kept.ID] {
		t.Error("an agent shared with nobody is no longer offered")
	}
}
