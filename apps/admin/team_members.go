package admin

import (
	"fmt"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// A team's Members picker is the second way onto a team: the first is the
// Teams picker on a person's row. Both edit the same thing, the person's own
// list of teams (AuthUser.Groups), so there is no second record to keep in
// step. GET /api/app-groups/{id}/members gives every account as an option and
// the team's members as the selection; POST {members: [usernames]} puts the
// team on the named accounts and takes it off the rest.

// teamMemberOpt is one account offered to the Members picker.
type teamMemberOpt struct {
	Value string `json:"value"`
	Label string `json:"label"`
	Desc  string `json:"desc,omitempty"`
}

// memberTeam is the team named in a members path, /api/app-groups/{id}/members.
func (a *AdminApp) memberTeam(c *jsonapi.Call) (AppGroup, bool) {
	id := strings.TrimSuffix(strings.TrimPrefix(c.R.URL.Path, "/api/app-groups/"), "/members")
	return LoadAppGroup(a.db, id)
}

// handleTeamMembers serves GET /api/app-groups/{id}/members.
func (a *AdminApp) handleTeamMembers(c *jsonapi.Call) (any, error) {
	g, ok := a.memberTeam(c)
	if !ok {
		return nil, jsonapi.NotFound("no such team")
	}
	return a.teamMemberState(c, g), nil
}

// handleTeamMembersSave serves POST /api/app-groups/{id}/members and returns
// the fresh GET shape, so the picker redraws without a second fetch.
func (a *AdminApp) handleTeamMembersSave(c *jsonapi.Call, req struct {
	Members []string `json:"members"`
}) (any, error) {
	g, ok := a.memberTeam(c)
	if !ok {
		return nil, jsonapi.NotFound("no such team")
	}
	want := map[string]bool{}
	for _, n := range req.Members {
		if n = strings.TrimSpace(n); n != "" {
			want[n] = true
		}
	}
	for _, u := range AuthListUsers(a.db) {
		on := hasTeam(u.Groups, g.ID)
		if want[u.Username] == on {
			continue
		}
		groups, says := withoutTeam(u.Groups, g.ID), "took %s off team %s"
		if !on {
			groups, says = append(groups, g.ID), "put %s on team %s"
		}
		AuthSetUserGroups(a.db, u.Username, groups)
		RecordActivity(c.R, activity.Account, c.User, fmt.Sprintf(says, u.Username, g.Name))
	}
	return a.teamMemberState(c, g), nil
}

// teamMemberState is every account, by name, and which of them are on g.
func (a *AdminApp) teamMemberState(c *jsonapi.Call, g AppGroup) map[string]any {
	c.W.Header().Set("Cache-Control", "no-store")
	opts := []teamMemberOpt{}
	selected := []string{}
	for _, u := range AuthListUsers(a.db) {
		o := teamMemberOpt{Value: u.Username, Label: u.Username}
		if u.DisplayName != "" && u.DisplayName != u.Username {
			o.Label = u.DisplayName + " (" + u.Username + ")"
		}
		if u.Pending {
			o.Desc = "Awaiting approval"
		}
		opts = append(opts, o)
		if hasTeam(u.Groups, g.ID) {
			selected = append(selected, u.Username)
		}
	}
	sort.Slice(opts, func(i, j int) bool { return strings.ToLower(opts[i].Label) < strings.ToLower(opts[j].Label) })
	return map[string]any{"records": opts, "selected": selected}
}

func hasTeam(groups []string, id string) bool {
	for _, g := range groups {
		if g == id {
			return true
		}
	}
	return false
}

func withoutTeam(groups []string, id string) []string {
	out := []string{}
	for _, g := range groups {
		if g != id {
			out = append(out, g)
		}
	}
	return out
}
