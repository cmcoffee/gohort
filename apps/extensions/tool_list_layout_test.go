package extensions

// A tool is a card in a list: its name and badges on top, what it does under
// the name, a box for what needs a look, its sentences (which version
// everybody runs, who it is shared with) on lines of their own, and its facts
// labelled. As one line of columns it carried a dozen badges beside the name
// and six unlabelled fragments under it. A skill is laid out the same way.

import (
	"encoding/json"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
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

// The skills shared with everyone read as the same card as your own: a row
// of columns beside the cards above it read as a different kind of thing.
func TestASharedSkillIsTheSameCard(t *testing.T) {
	app, _ := authedExtensions(t)
	cards, place, _ := cardLayout(t, app.skillsSection(), "api/skills?deployment=1")
	if cards != "list" {
		t.Fatalf("the shared skills list is %q, want cards in a list", cards)
	}
	for f, p := range map[string]string{"name": "top", "description": "sub", "triggers": "field", "conditions": "field", "updated": "field"} {
		if place[f] != p {
			t.Errorf("%s is placed %q, want %q", f, place[f], p)
		}
	}
}

// Every tool card shows the same controls: the switch, View and Security. The
// rest, which a card has some of and not others, wait under one More menu, so
// the cards line up. Drawn beside them, each card wrapped its own wall of two
// to seven buttons.
func TestEveryToolCardShowsTheSameControls(t *testing.T) {
	app, _ := authedExtensions(t)
	b, err := json.Marshal(app.toolsSection("alice"))
	if err != nil {
		t.Fatal(err)
	}
	var tree any
	json.Unmarshal(b, &tree)
	tbl := tableAt(tree, "api/tools")
	if tbl == nil {
		t.Fatal("no tools table")
	}
	// Who can use it opens from the card's Agents value, not a button.
	opened := map[string]bool{}
	for _, c := range tbl["columns"].([]any) {
		if o, _ := c.(map[string]any)["opens"].(string); o != "" {
			opened[o] = true
		}
	}
	if !opened["Agents"] {
		t.Error("a tool card's Agents value does not open who can use it")
	}
	var shown []string
	for _, a := range tbl["row_actions"].([]any) {
		m := a.(map[string]any)
		label, _ := m["label"].(string)
		if m["type"] == "toggle" {
			label = "switch"
		}
		if g, _ := m["group"].(string); g == toolMoreMenu || opened[label] {
			continue
		}
		shown = append(shown, label)
	}
	want := map[string]bool{"View": true, "Security": true, "switch": true}
	if len(shown) != len(want) {
		t.Fatalf("a tool card shows %v, want only the switch, View and Security", shown)
	}
	for _, l := range shown {
		if !want[l] {
			t.Errorf("%q shows on the card, not under %s", l, toolMoreMenu)
		}
	}
}

// A skill card is laid out like a tool card: the switch, Edit and Share, and
// the rest under More.
func TestEverySkillCardShowsTheSameControls(t *testing.T) {
	app, _ := authedExtensions(t)
	b, err := json.Marshal(app.skillsSection())
	if err != nil {
		t.Fatal(err)
	}
	var tree any
	json.Unmarshal(b, &tree)
	tbl := tableAt(tree, "api/skills")
	if tbl == nil {
		t.Fatal("no skills table")
	}
	// A setting the card shows opens from its value (Col.Opens), not from a
	// button: Agents, Linked tool calls and the two grants are the way in.
	opened := map[string]bool{}
	for _, c := range tbl["columns"].([]any) {
		if o, _ := c.(map[string]any)["opens"].(string); o != "" {
			opened[o] = true
		}
	}
	for _, want := range []string{"Agents", linkedCallsLabel, allowedToolsLabel, collectionsLabel} {
		if !opened[want] {
			t.Errorf("the card's %s value does not open its setting", want)
		}
	}
	// The grants are the card's, not the Edit dialog's: a picker under the
	// form read as part of what the skill says.
	for _, a := range tbl["row_actions"].([]any) {
		m := a.(map[string]any)
		if m["label"] != "Edit" {
			continue
		}
		raw, _ := json.Marshal(m)
		if strings.Contains(string(raw), "api/skill-tools") || strings.Contains(string(raw), "api/skill-collections") {
			t.Error("the Edit dialog still carries a grant picker")
		}
	}
	var shown, more []string
	for _, a := range tbl["row_actions"].([]any) {
		m := a.(map[string]any)
		label, _ := m["label"].(string)
		if m["type"] == "toggle" {
			label = "switch"
		}
		if opened[label] {
			if g, _ := m["group"].(string); g != "" || m["type"] != "modal" {
				t.Errorf("%s opens from its value but is a %v under %q", label, m["type"], g)
			}
			continue
		}
		if g, _ := m["group"].(string); g == toolMoreMenu {
			more = append(more, label)
			continue
		}
		shown = append(shown, label)
	}
	if strings.Join(shown, ",") != "Edit,Share,switch" {
		t.Errorf("a skill card shows %v, want the switch, Edit and Share", shown)
	}
	if strings.Join(more, ",") != "Export,Delete" {
		t.Errorf("More holds %v, want only Export and Delete", more)
	}
}

// Who can use a tool is its card's Agents value, in the words of the choice,
// and its own dialog; Security no longer carries it.
func TestAToolsAgentsAreOnItsCard(t *testing.T) {
	for _, c := range []struct {
		tool TempTool
		want string
	}{
		{TempTool{}, "All my agents"},
		{TempTool{BoundOnly: true}, "Apps only"},
		{TempTool{BuilderOnly: true}, "Builder only"},
	} {
		if got := poolAgentLine(c.tool); got != c.want {
			t.Errorf("poolAgentLine(%+v) = %q, want %q", c.tool, got, c.want)
		}
	}
	sec, who := toolSecurityJS(), toolWhoJS()
	if strings.Contains(sec, "who(body);") || strings.Contains(sec, "'Who can use it'") {
		t.Error("Security still draws who can use it")
	}
	if !strings.Contains(who, "mount: function(body){ who(body); }") {
		t.Error("the Agents dialog does not draw who can use it")
	}
	if !strings.Contains(sec, "heading(body, 'How it runs')") || !strings.Contains(sec, "toolbox") {
		t.Error("Security lost a section it keeps")
	}
}
