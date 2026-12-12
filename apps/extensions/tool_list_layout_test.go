package extensions

// A tool is a card in a list: its name and badges on top, what it does under
// the name, a box for what needs a look, its sentences (which version
// everybody runs, who it is shared with) on lines of their own, and its facts
// labelled. As one line of columns it carried a dozen badges beside the name
// and six unlabelled fragments under it. A skill is laid out the same way.

import (
	"encoding/json"
	"testing"

	"github.com/cmcoffee/gohort/core/ui"
)

// tableAt finds the table reading source in a section's JSON.
func tableAt(v any, source string) map[string]any {
	switch x := v.(type) {
	case map[string]any:
		if _, ok := x["columns"].([]any); ok && x["source"] == source {
			return x
		}
		for _, e := range x {
			if t := tableAt(e, source); t != nil {
				return t
			}
		}
	case []any:
		for _, e := range x {
			if t := tableAt(e, source); t != nil {
				return t
			}
		}
	}
	return nil
}

// cardLayout is a table's card shape, its columns' places by field ("top"
// for none), and its badge fields in order.
func cardLayout(t *testing.T, s ui.Section, source string) (cards string, place map[string]string, badges []string) {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var tree any
	json.Unmarshal(b, &tree)
	tbl := tableAt(tree, source)
	if tbl == nil {
		t.Fatalf("no table reads %s", source)
	}
	cards, _ = tbl["cards"].(string)
	place = map[string]string{}
	for _, c := range tbl["columns"].([]any) {
		m := c.(map[string]any)
		f, _ := m["field"].(string)
		p, _ := m["card"].(string)
		if p == "" {
			p = "top"
		}
		place[f] = p
		if m["type"] == "badge" {
			badges = append(badges, f)
		}
	}
	return cards, place, badges
}

func TestAToolIsACardThatReadsInPlace(t *testing.T) {
	app, _ := authedExtensions(t)
	cards, place, badges := cardLayout(t, app.toolsSection("alice"), "api/tools")
	if cards != "list" {
		t.Fatalf("the tools list is %q, want cards in a list", cards)
	}
	want := map[string]string{
		"name": "top", "trial": "top", "orphan": "top",
		"description": "sub", "shadows": "box", "release": "line", "shared_with": "line",
		"mode": "field", "agent_list": "field",
	}
	for f, p := range want {
		if place[f] != p {
			t.Errorf("%s is placed %q, want %q", f, place[f], p)
		}
	}
	// Problems first, so a card reads its worst state before the rest.
	first := map[string]int{}
	for i, f := range badges {
		first[f] = i
	}
	if !(first["orphan"] < first["trial"] && first["conflict"] < first["requested"] && first["missing"] < first["shared"] && first["trial"] < first["shared"]) {
		t.Errorf("the badges are not problems first: %v", badges)
	}
}

func TestASkillIsACardLikeATool(t *testing.T) {
	app, _ := authedExtensions(t)
	cards, place, _ := cardLayout(t, app.skillsSection(), "api/skills")
	if cards != "list" {
		t.Fatalf("the skills list is %q, want cards in a list", cards)
	}
	for f, p := range map[string]string{"name": "top", "published": "top", "description": "sub", "triggers": "field", "conditions": "field"} {
		if place[f] != p {
			t.Errorf("%s is placed %q, want %q", f, place[f], p)
		}
	}
}
