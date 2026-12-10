package customapps

// An app on its owner's dashboard, when they ask for it.
//
// A custom app had no card: it was reached through My Apps and nowhere else.
// The gear on the dashboard's My apps section lists these, and an app switched on there
// gets a card of its own on that person's dashboard only.

import (
	"net/http"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/displayname"
)

// dashboardGroupMyApps puts "My apps" right after the dashboard's own apps,
// ahead of agents.
const dashboardGroupMyApps = 10

// sharerLabel is the person who shared an app, as everyone reads them: their
// name beside their username, or the username alone (core/displayname).
func sharerLabel(owner string) string {
	name := ""
	if AuthDB != nil {
		if db := AuthDB(); db != nil {
			u, _ := AuthGetUser(db, owner)
			name = u.DisplayName
		}
	}
	return displayname.Shown(name, owner)
}

// DashboardPinnable offers the viewer's own apps and the apps shared with
// them, each as a card to their app: the same list the My Apps page shows, so
// the two agree on what an app of theirs is. Their own are under "My apps";
// one shared with them is under "Apps", tagged Shared, beside the apps a team
// shares with them. A disabled app is left out: its card would open onto
// "review, then Enable". Each arrives on the dashboard by itself, marked New.
func (T *CustomApps) DashboardPinnable(r *http.Request) []DashboardCard {
	user := AuthCurrentUser(r)
	if T == nil || user == "" {
		return nil
	}
	var out []DashboardCard
	seen := map[string]bool{}
	add := func(s AppSpec, group, sharedBy string) {
		seen[s.Slug] = true
		// One a team shares with the viewer is on their dashboard already
		// (DashboardCards).
		if s.Disabled || teamShareOpens(user, s) {
			return
		}
		desc := strings.TrimSpace(s.Desc)
		if r := []rune(desc); len(r) > 140 {
			desc = string(r[:140]) + "..."
		}
		// An app someone else made says so first, as everyone reads them:
		// beside their own, it would otherwise pass for one of the viewer's.
		if sharedBy != "" {
			desc = strings.TrimSpace("Shared by " + sharedBy + ". " + desc)
		}
		card := DashboardCard{Name: s.Name, Desc: desc, Path: "/apps/" + s.Slug, Group: group, GroupOrder: dashboardGroupMyApps, Arrives: true}
		if sharedBy != "" {
			card.Group, card.GroupOrder, card.Tag = "Apps", 0, "Shared"
		}
		out = append(out, card)
	}
	// By name, where the person has not placed them: the spec store's keys
	// promise no order.
	own := listSpecs(user)
	sort.SliceStable(own, func(i, j int) bool { return own[i].Name < own[j].Name })
	for _, s := range own {
		add(s, "My apps", "")
	}
	// In slug order: the index is a map, and a card the person never placed
	// keeps the place it is given here.
	owners := ListSharedOwners(T.DB, sharedAppsIndex)
	slugs := make([]string, 0, len(owners))
	for slug := range owners {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	for _, slug := range slugs {
		owner := owners[slug]
		if owner == user || seen[slug] {
			continue
		}
		// The same test the My Apps list and the app's own route apply: a
		// card for an app the viewer cannot open would lead to a 404.
		if !T.sharedAppReachableBy(r, slug) {
			continue
		}
		if s, ok := loadSpec(owner, slug); ok && appReaches(s, user) {
			add(s, "My apps", sharerLabel(owner))
		}
	}
	return out
}
