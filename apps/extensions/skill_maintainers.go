package extensions

// Skills other people made the caller a maintainer of (SkillRecord.
// Maintainers). A maintainer changes the skill's behaviour, its description,
// triggers, instructions and conditions, on the OWNER's record, so there is
// one copy and it stays the owner's; the version it replaces is kept with a
// note naming the maintainer. The name (agents name a skill by it), the tools
// and collections it carries, its share, publishing, muting and deleting stay
// the owner's, and none of them is on this form or accepted from it.

import (
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

// maintainedSkill finds the skill owner shared with user as a maintainer.
func maintainedSkill(user, owner, id string) (SkillRecord, bool) {
	for _, s := range LoadSkills(AuthDB(), owner) {
		if s.ID == id && SkillMaintainedBy(s, owner, user) {
			return s, true
		}
	}
	return SkillRecord{}, false
}

// handleMaintainedSkills lists the skills the caller maintains, or with
// ?owner=&id= loads one for its form.
func (T *Extensions) handleMaintainedSkills(c *jsonapi.Call) (any, error) {
	q := c.R.URL.Query()
	if id := strings.TrimSpace(q.Get("id")); id != "" {
		s, ok := maintainedSkill(c.User, strings.TrimSpace(q.Get("owner")), id)
		if !ok {
			return nil, jsonapi.NotFound("skill not found")
		}
		return map[string]any{
			"description":  s.Description,
			"triggers":     append([]string{}, s.Triggers...),
			"read_before":  nonNilStrings(s.ReadBefore),
			"instructions": s.Instructions,
			"conditions":   s.ConditionRows(),
		}, nil
	}
	type row struct {
		ID          string `json:"id"`
		Owner       string `json:"owner"`
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		Triggers    string `json:"triggers,omitempty"`
		Disabled    bool   `json:"disabled"`
	}
	rows := []row{}
	for _, s := range MaintainedSkills(AuthDB(), c.User) {
		rows = append(rows, row{ID: s.ID, Owner: s.SharedFrom, Name: s.Name, Description: s.Description,
			Triggers: triggerCount(s.Triggers), Disabled: s.Disabled})
	}
	return rows, nil
}

// handleMaintainedSkillSave writes a maintainer's change to the owner's skill:
// its behaviour fields and nothing else, whatever else the body carries.
func (T *Extensions) handleMaintainedSkillSave(c *jsonapi.Call, body skillSave) (any, error) {
	q := c.R.URL.Query()
	owner, id := strings.TrimSpace(q.Get("owner")), strings.TrimSpace(q.Get("id"))
	s, ok := maintainedSkill(c.User, owner, id)
	if !ok {
		return nil, jsonapi.Forbidden("you do not maintain this skill: ask its owner to make you a maintainer of it")
	}
	conditions, err := body.conditions()
	if err != nil {
		return nil, err
	}
	s.Description = strings.TrimSpace(body.Description)
	s.Instructions = body.Instructions
	s.Triggers = []string(body.Triggers)
	if body.Conditions != nil {
		s.Conditions = conditions
	}
	if body.ReadBefore != nil {
		s.ReadBefore = []string(*body.ReadBefore)
		if err := s.TidyReadBefore(); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	}
	if _, err := SaveSkillAs(AuthDB(), owner, s, "changed by "+c.User+", a maintainer"); err != nil {
		return nil, err
	}
	Log("[extensions] user=%q changed skill %q of %q as a maintainer", c.User, s.Name, owner)
	return map[string]string{"message": "Saved, on " + owner + "'s skill. Its history names you."}, nil
}

// maintainedSkillFormFields are the skill form's fields a maintainer may
// change: every one but the name.
func maintainedSkillFormFields() []ui.FormField {
	var out []ui.FormField
	for _, f := range userSkillFormFields() {
		if f.Field != "name" {
			out = append(out, f)
		}
	}
	return out
}

// maintainedSkillsSubsection lists the skills the caller maintains, each with
// its form.
func maintainedSkillsSubsection() ui.Subsection {
	return ui.Subsection{
		Title:    "Skills you maintain",
		Subtitle: "Other people's skills you may change for them.",
		Detail: "Their owner made you a maintainer: you change the description, triggers, instructions and conditions, on their skill, and their history of it names you, so they can see what changed and go back.\n\n" +
			"Its name, the tools and collections it carries, who it is shared with, publishing, disabling and deleting it stay with its owner.",
		Body: ui.Table{
			Source: "api/maintained-skills",
			RowKey: "id",
			Columns: []ui.Col{
				{Field: "name", Flex: 2},
				{Field: "owner", Label: "Owner", Mute: true},
				{Field: "description", Mute: true, Flex: 3, Line: 2},
				{Field: "triggers", Label: "Triggers", Mute: true, Flex: 1, Line: 2},
				{Field: "disabled", Label: "Status", Type: "dot", Badges: []ui.BadgeMapping{
					{Value: true, Label: "Disabled", Color: "danger"},
					{Value: false, Label: "Active", Color: "success"},
				}},
			},
			RowActions: []ui.RowAction{
				wideDialog("Edit", ui.FormPanel{
					Assist:      true,
					Source:      "api/maintained-skills?owner={owner}&id={id}",
					PostURL:     "api/maintained-skills?owner={owner}&id={id}",
					SubmitLabel: "Save skill",
					Fields:      maintainedSkillFormFields(),
					Invalidate:  []string{"api/maintained-skills"},
				}),
			},
			EmptyText: "Nobody has made you a maintainer of a skill.",
		},
	}
}
