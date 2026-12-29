package extensions

// A skill's Read before list, chosen in a dialog rather than typed: the tool
// calls it is read before (SkillRecord.ReadBefore), each a whole tool or one
// of its actions. The checklist offers every tool a skill may name, grouped
// by tool, with "any call" and each action it declares, so nobody has to know
// "image:generate" to choose it. Its own load and save, so the Edit form,
// which posts back what it loaded, can never write the list back stale.

import (
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

// linkedCallsLabel is what the person sees for a skill's ReadBefore list: the
// tool calls it is linked to, which an agent reads it before making. "Read
// before" alone did not say it was about tool calls.
const linkedCallsLabel = "Linked tool calls"

// readBeforeDialog is the Linked tool calls action on a skill's row. owner is "" on
// the person's own skills (opened from the card's Linked tool calls value), and the
// row's owner field ("{owner}") on a skill they maintain (a row button).
// Its label is linkedCallsLabel, which the card's column opens by.
func readBeforeDialog(owner string) ui.RowAction {
	src := "api/skill-read-before?id={id}"
	inval := "api/skills"
	if owner != "" {
		src += "&owner=" + owner
		inval = "api/maintained-skills"
	}
	a := ui.ModalAction(linkedCallsLabel, ui.FormPanel{
		Source:      src,
		PostURL:     src,
		SubmitLabel: "Save",
		Fields: []ui.FormField{
			{Field: "read_before", Type: "checklist", Label: linkedCallsLabel,
				OptionsSource: "api/skill-read-before?options=1",
				Placeholder:   "(no tools to choose from)",
				Help:          "The tool calls this skill guides, a whole tool or one of its actions. An agent reads the skill before it makes one.",
				Detail: "An agent with the skill that makes one of these calls without having read it is stopped once and told to read it first, " +
					"however the request was worded. The call after that goes through, so a skill never keeps an agent from a tool."},
		},
		Invalidate: []string{inval},
	})
	return a
}

// readBeforeLine is the card's line: "image generate, image edit".
func readBeforeLine(entries []string) string {
	var out []string
	for _, e := range entries {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, strings.ReplaceAll(e, ":", " "))
		}
	}
	return strings.Join(out, ", ")
}

// readBeforeSkill finds the skill the dialog is for: the caller's own, or,
// with ?owner=, one they maintain. by is the history's reason for a
// maintainer's change, "" for the owner's own.
func readBeforeSkill(c *jsonapi.Call) (rec SkillRecord, owner, by string, err error) {
	q := c.R.URL.Query()
	id, owner := strings.TrimSpace(q.Get("id")), strings.TrimSpace(q.Get("owner"))
	if id == "" {
		return rec, "", "", jsonapi.BadRequest("missing id")
	}
	if owner == "" || owner == c.User {
		own, ok := findOwnSkill(c.User, id)
		if !ok {
			return rec, "", "", jsonapi.NotFound("skill not found")
		}
		return own.SkillRecord, c.User, "", nil
	}
	s, ok := maintainedSkill(c.User, owner, id)
	if !ok {
		return rec, "", "", jsonapi.Forbidden("you do not maintain this skill: ask its owner to make you a maintainer of it")
	}
	return s, owner, "changed by " + c.User + ", a maintainer", nil
}

// handleReadBefore is the dialog's load: ?options=1 the checklist's choices,
// else ?id= (and ?owner=) the skill's list.
func (T *Extensions) handleReadBefore(c *jsonapi.Call) (any, error) {
	if c.R.URL.Query().Get("options") != "" {
		return readBeforeOptions(c.User), nil
	}
	rec, _, _, err := readBeforeSkill(c)
	if err != nil {
		return nil, err
	}
	return map[string]any{"read_before": nonNilStrings(rec.ReadBefore)}, nil
}

// handleReadBeforeSet is the dialog's Save: that one field, and nothing else.
func (T *Extensions) handleReadBeforeSet(c *jsonapi.Call, body *struct {
	ReadBefore []string `json:"read_before"`
}) (any, error) {
	rec, owner, by, err := readBeforeSkill(c)
	if err != nil {
		return nil, err
	}
	rec.ReadBefore = body.ReadBefore
	if err := rec.TidyReadBefore(); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	if by == "" {
		if _, err := (ownedSkill{SkillRecord: rec, user: owner}).save(RequestIsAdmin(c.R)); err != nil {
			return nil, err
		}
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	if _, err := SaveSkillAs(AuthDB(), owner, rec, by); err != nil {
		return nil, err
	}
	Log("[extensions] user=%q changed what skill %q of %q is read before, as a maintainer", c.User, rec.Name, owner)
	return jsonapi.Empty(http.StatusNoContent), nil
}

func readBeforeOptions(user string) []ui.SelectOption {
	out, seen := []ui.SelectOption{}, map[string]bool{}
	eachSkillTool(user, func(name, desc, _ string, params map[string]ToolParam) {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, toolReadBeforeOptions(name, desc, params)...)
	})
	return out
}

// toolReadBeforeOptions is one tool's choices, under its name: any call, then
// each action its "action" parameter declares.
func toolReadBeforeOptions(name, desc string, params map[string]ToolParam) []ui.SelectOption {
	if r := []rune(desc); len(r) > 160 {
		desc = strings.TrimSpace(string(r[:160])) + "..."
	}
	out := []ui.SelectOption{{Value: name, Label: "Any call", Help: desc, Group: name}}
	for _, a := range params["action"].Enum {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == "" || strings.ContainsAny(a, ": ") {
			continue
		}
		out = append(out, ui.SelectOption{Value: name + ":" + a, Label: a, Group: name})
	}
	return out
}
