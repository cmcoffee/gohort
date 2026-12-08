package orchestrate

import (
	"context"
	"strings"
	"testing"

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
