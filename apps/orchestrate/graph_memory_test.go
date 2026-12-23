package orchestrate

import (
	"context"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// graphTurn is a turn of an agent with graph memory, and a call to one of
// its graph tools.
func graphTurn(t *testing.T) (*chatTurn, func(def AgentToolDef, args map[string]any) string) {
	t.Helper()
	root := &DBase{Store: kvlite.MemStore()}
	udb := UserDB(root, "u")
	agent, err := saveAgent(udb, AgentRecord{Name: "Agent", Owner: "u", OrchestratorPrompt: "p"})
	if err != nil {
		t.Fatalf("save agent: %v", err)
	}
	turn := &chatTurn{user: "u", udb: udb, agent: agent, session: &ChatSession{ID: "s1"}}
	call := func(def AgentToolDef, args map[string]any) string {
		t.Helper()
		out, err := def.Handler(context.Background(), args)
		if err != nil {
			t.Fatalf("%s: %v", def.Tool.Name, err)
		}
		return out
	}
	return turn, call
}

// A relation is stored by its wording, so the same link said two ways is two
// links. Each reply names what is already between the pair, so the agent can
// see the duplicate and remove the one it no longer wants.
func TestALinkSaysWhatIsAlreadyBetweenThePair(t *testing.T) {
	turn, call := graphTurn(t)
	link := turn.linkEntitiesToolDef()
	first := call(link, map[string]any{"subject": "gohort", "relation": "licensed under", "object": "Apache 2.0"})
	if strings.Contains(first, "Already linked") {
		t.Errorf("a first link listed others: %s", first)
	}
	second := call(link, map[string]any{"subject": "gohort", "relation": "is licensed under", "object": "Apache 2.0"})
	if !strings.Contains(second, "Already linked between them: gohort → licensed under → Apache 2.0.") {
		t.Errorf("the second wording was not told about the first: %s", second)
	}
	if strings.Contains(second, "is licensed under → Apache 2.0;") {
		t.Errorf("the link just made was listed as already there: %s", second)
	}
	call(link, map[string]any{"subject": "Apache 2.0", "relation": "covers", "object": "gohort"})
	third := call(link, map[string]any{"subject": "gohort", "relation": "licensed under", "object": "Apache 2.0"})
	for _, want := range []string{"Apache 2.0 → covers → gohort", "gohort → is licensed under → Apache 2.0"} {
		if !strings.Contains(third, want) {
			t.Errorf("the reply lacks %q (links either way round): %s", want, third)
		}
	}
	call(link, map[string]any{"subject": "gohort", "relation": "written in", "object": "Go"})
	if out := call(link, map[string]any{"subject": "gohort", "relation": "licensed under", "object": "Apache 2.0"}); strings.Contains(out, "written in") {
		t.Errorf("a link to another entity was listed as between the pair: %s", out)
	}
}

// A forget that misses names what is between the pair, and the name it
// gives removes it. With nothing between them, it says so instead of "it may
// already be gone".
func TestAForgetThatMissesSaysWhatIsThere(t *testing.T) {
	turn, call := graphTurn(t)
	link, forget := turn.linkEntitiesToolDef(), turn.forgetGraphToolDef()
	call(link, map[string]any{"subject": "gohort", "relation": "has license", "object": "Apache 2.0"})
	miss := call(forget, map[string]any{"subject": "gohort", "relation": "licensed under", "object": "Apache 2.0"})
	if !strings.Contains(miss, "Between them there is: gohort → has license → Apache 2.0.") {
		t.Fatalf("the miss did not name what is there: %s", miss)
	}
	if out := call(forget, map[string]any{"subject": "gohort", "relation": "has license", "object": "Apache 2.0"}); !strings.Contains(out, "Removed relationship") {
		t.Fatalf("the relation as the miss wrote it did not remove the link: %s", out)
	}
	empty := call(forget, map[string]any{"subject": "gohort", "relation": "has license", "object": "Apache 2.0"})
	if !strings.Contains(empty, "nothing else links them") || strings.Contains(empty, "may already be gone") {
		t.Errorf("an empty pair: %s", empty)
	}
}

// A replace says whether it replaced anything. It retires only an earlier
// value under the same wording; when there was none, the subject's other
// links are listed, since the old value may be one of them in other words.
func TestAReplaceSaysWhatItReplaced(t *testing.T) {
	turn, call := graphTurn(t)
	link := turn.linkEntitiesToolDef()
	call(link, map[string]any{"subject": "Robin", "relation": "works at", "object": "Acme"})
	if out := call(link, map[string]any{"subject": "Robin", "relation": "works at", "object": "Globex", "replace": true}); !strings.Contains(out, "Replaced the earlier works at value.") {
		t.Errorf("a replace that retired a value: %s", out)
	}
	if out := call(link, map[string]any{"subject": "Robin", "relation": "works at", "object": "Globex", "replace": true}); !strings.Contains(out, "Nothing was replaced") {
		t.Errorf("saying the same replace again counted an earlier retirement: %s", out)
	}
	call(link, map[string]any{"subject": "Robin", "relation": "is employed by", "object": "Initech"})
	out := call(link, map[string]any{"subject": "Robin", "relation": "employed by", "object": "Hooli", "replace": true})
	if !strings.Contains(out, "Nothing was replaced") || !strings.Contains(out, "Robin → is employed by → Initech") || !strings.Contains(out, "Robin → works at → Globex") {
		t.Errorf("a replace that retired nothing: %s", out)
	}
	if strings.Contains(out, "→ Acme") {
		t.Errorf("a retired link was listed as live: %s", out)
	}
	if out := call(link, map[string]any{"subject": "Sam", "relation": "lives in", "object": "Leeds", "replace": true}); !strings.Contains(out, "Nothing was replaced: Sam had no earlier lives in value.") {
		t.Errorf("a replace on a subject with no other links: %s", out)
	}
}

// A pair with many links lists the first few and says how many more.
func TestPairLinksAreCapped(t *testing.T) {
	turn, call := graphTurn(t)
	link := turn.linkEntitiesToolDef()
	for _, rel := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"} {
		call(link, map[string]any{"subject": "X", "relation": "rel " + rel, "object": "Y"})
	}
	out := call(link, map[string]any{"subject": "X", "relation": "rel k", "object": "Y"})
	if !strings.Contains(out, "and 2 more") || strings.Count(out, "X → rel") != graphPairLinksCap+1 {
		t.Errorf("capped list: %s", out)
	}
}

// A new entity that may be an existing one under another name is pointed
// out, with how to fold it in; doing that leaves one entity both names find.
func TestANewEntityThatLooksLikeAnOldOneIsPointedOut(t *testing.T) {
	turn, call := graphTurn(t)
	link, forget := turn.linkEntitiesToolDef(), turn.forgetGraphToolDef()
	call(link, map[string]any{"subject": "gohort", "relation": "licensed under", "object": "Apache 2.0"})
	out := call(link, map[string]any{"subject": "gohort", "relation": "licensed under", "object": "Apache License 2.0"})
	if !strings.Contains(out, `"Apache License 2.0" is new, and your graph already has "Apache 2.0" (thing).`) ||
		!strings.Contains(out, `forget_graph (name="Apache License 2.0")`) || !strings.Contains(out, "in object_aliases") {
		t.Fatalf("the lookalike was not pointed out: %s", out)
	}
	if strings.Contains(out, `already has "gohort"`) {
		t.Errorf("an existing subject was checked as new: %s", out)
	}
	if again := call(link, map[string]any{"subject": "gohort", "relation": "licensed under", "object": "Apache License 2.0"}); strings.Contains(again, "is new") {
		t.Errorf("an entity already there was called new: %s", again)
	}

	// Doing what it says: one entity, found by either name.
	call(forget, map[string]any{"name": "Apache License 2.0"})
	call(link, map[string]any{"subject": "gohort", "relation": "licensed under", "object": "Apache 2.0", "object_aliases": []any{"Apache License 2.0"}})
	a, _ := FindGraphEntity(turn.memStore(), turn.factsNS(), "Apache License 2.0")
	b, _ := FindGraphEntity(turn.memStore(), turn.factsNS(), "Apache 2.0")
	if a.ID == "" || a.ID != b.ID {
		t.Fatalf("both names should find one entity: %q %q", a.ID, b.ID)
	}
	if out := call(link, map[string]any{"subject": "Robin Vale", "subject_aliases": []any{"Robin"}, "relation": "uses", "object": "Apache License 2.0"}); strings.Contains(out, "Apache") && strings.Contains(out, "is new") {
		t.Errorf("a name found by its alias was taken as new: %s", out)
	}

	// "Robin" is an alias of "Robin Vale", so it is found, not new.
	if out := call(link, map[string]any{"subject": "Robin", "relation": "knows", "object": "Sam"}); strings.Contains(out, `"Robin" is new`) {
		t.Errorf("a name found by its alias was taken as new: %s", out)
	}
	// A match through an existing entity's alias, not its name.
	if out := call(link, map[string]any{"subject": "Apache License", "relation": "covers", "object": "Sam"}); !strings.Contains(out, `already has "Apache 2.0" (thing)`) {
		t.Errorf("a lookalike of an alias: %s", out)
	}
	// The same words written differently.
	call(link, map[string]any{"subject": "Initech, Inc", "relation": "employs", "object": "Sam"})
	if out := call(link, map[string]any{"subject": "Initech Inc", "relation": "employs", "object": "Sam"}); !strings.Contains(out, `already has "Initech, Inc"`) {
		t.Errorf("the same words, punctuated differently: %s", out)
	}
	// The subject side, and capped.
	for _, n := range []string{"Acme Labs", "Acme Bank", "Acme Foods", "Acme Air"} {
		call(link, map[string]any{"subject": n, "relation": "part of", "object": "Group"})
	}
	out = call(link, map[string]any{"subject": "Acme", "relation": "owns", "object": "Group"})
	if !strings.Contains(out, "in subject_aliases") || !strings.Contains(out, "and 1 more") {
		t.Errorf("the subject's lookalikes, capped: %s", out)
	}
	call(link, map[string]any{"subject": "Go Module", "relation": "part of", "object": "Toolchain"})
	if out := call(link, map[string]any{"subject": "Go", "relation": "used by", "object": "Toolchain"}); strings.Contains(out, "is new, and") {
		t.Errorf("a two-letter name matched: %s", out)
	}
	if out := call(link, map[string]any{"subject": "Sam", "relation": "visits", "object": "Samarkand"}); strings.Contains(out, "is new, and") {
		t.Errorf("a name inside a longer word matched: %s", out)
	}
}

// recall_about lists a superseded link as past, with its end date; a link the
// fade retired did not end, so it is not listed at all.
func TestAFadedLinkIsNotShownAsAPastRelationship(t *testing.T) {
	udb := &DBase{Store: kvlite.MemStore()}
	ns := "agent:a"
	bob, _ := UpsertGraphEntity(udb, ns, "person", "Bob", nil, nil)
	acme, _ := UpsertGraphEntity(udb, ns, "org", "Acme", nil, nil)
	globex, _ := UpsertGraphEntity(udb, ns, "org", "Globex", nil, nil)
	initech, _ := UpsertGraphEntity(udb, ns, "org", "Initech", nil, nil)
	LinkGraphEdge(udb, ns, bob.ID, "works_at", acme.ID, "", false)
	LinkGraphEdge(udb, ns, bob.ID, "works_at", globex.ID, "", true) // Acme becomes past
	LinkGraphEdgeP(udb, ns, bob.ID, "invested_in", initech.ID, "", false, MemoryProvenance{Source: MemSourceObserved})
	FadeGraph(udb, ns, time.Now().Add(time.Hour), true)

	out := renderGraphRecall(udb, ns, bob, 1)
	if !strings.Contains(out, "(past) works at → Acme") {
		t.Errorf("the superseded link is not listed as past:\n%s", out)
	}
	if strings.Contains(strings.ToLower(out), "initech") {
		t.Errorf("a faded link is listed:\n%s", out)
	}
}
