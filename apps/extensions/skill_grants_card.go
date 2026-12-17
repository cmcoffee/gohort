package extensions

// A skill's two grants, the tools it may call and the collections it may
// search, each opened from its value on the skill's card, as Agents and Linked
// tool calls are. They were pickers at the foot of the Edit dialog, below the
// form, where they read as part of what the skill says rather than what it is
// connected to. Each chip saves as it is flipped and refreshes the card.

import (
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
)

const (
	allowedToolsLabel = "Allowed tools"
	collectionsLabel  = "Attached collections"
)

// grantDialog is one grant's dialog: a line on what it means, and its picker.
func grantDialog(label, intro string, picker ui.ChipPicker) ui.RowAction {
	picker.RecordSource = "api/skills?id={id}"
	picker.PostTo = "api/skills?id={id}"
	picker.Method = "PATCH"
	picker.Intro = intro
	picker.Invalidate = []string{"api/skills"}
	return ui.ModalAction(label, picker)
}

// allowedToolsDialog is the Allowed tools value's dialog.
func allowedToolsDialog() ui.RowAction {
	return grantDialog(allowedToolsLabel,
		"Tools the assistant may call while this skill is in use. None chosen means it uses whatever the agent already has.",
		ui.ChipPicker{
			OptionsSource: "api/skill-tools",
			Field:         "allowed_tools",
			NameField:     "name",
			LabelField:    "name",
			DescField:     "description",
			Noun:          "tool",
		})
}

// collectionsDialog is the Attached collections value's dialog.
func collectionsDialog() ui.RowAction {
	return grantDialog(collectionsLabel,
		"Document collections this skill can search. They stay out of scope on turns the skill is not in use.",
		ui.ChipPicker{
			OptionsSource: "api/skill-collections",
			Field:         "attached_collections",
			NameField:     "id",
			LabelField:    "name",
			DescField:     "description",
			Noun:          "collection",
			EmptyText:     "You have no collections yet.",
		})
}

// userCollectionNames is the person's collections by id, for the card line.
func userCollectionNames(user string) map[string]string {
	out := map[string]string{}
	for _, col := range ListCollections(UserDB(CollectionsDB(), user), user) {
		out[col.ID] = col.Name
	}
	return out
}

// collectionNames is the card's line for a skill's collections: each by its
// name, or "a collection you cannot open" for one that is not the person's
// (a shared skill's reference, which resolves only for who can read it).
func collectionNames(names map[string]string, ids []string) string {
	var out []string
	unknown := 0
	for _, id := range ids {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		if n, ok := names[id]; ok && n != "" {
			out = append(out, n)
		} else {
			unknown++
		}
	}
	if unknown > 0 {
		out = append(out, fmt.Sprintf("%d you cannot open", unknown))
	}
	return strings.Join(out, ", ")
}
