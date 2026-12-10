package main

import (
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notices"
)

// User profiles are retired. What they took away is now Feature Access (API
// keys, Connected accounts, Your data, Desktop tools: core.PersonalFeature),
// which lists who MAY rather than who may not, so nothing is carried over by
// itself: a guess at converting "everyone but these" into a list of who may
// would be wrong for whoever signs up next. The administrators are told, once,
// what each profile did, and set the entries that should still apply.

// retiredProfilesTable is where the profiles were kept.
const retiredProfilesTable = "desktop_profiles"

// retiredProfile is what is still worth saying about a stored profile.
type retiredProfile struct {
	Name      string   `json:"name"`
	StartPath string   `json:"start_path,omitempty"`
	Apps      []string `json:"apps,omitempty"`
	Tools     []string `json:"tools,omitempty"`
	Users     []string `json:"users,omitempty"`
	Teams     []string `json:"teams,omitempty"`
	Removes   []string `json:"removes,omitempty"`
}

// RetireUserProfiles tells every administrator what the profiles kept in db
// did, then removes them. Nothing kept, nothing said. A profile that cannot
// be read, or no administrator to tell, leaves them all for the next start.
func RetireUserProfiles(db Database) {
	if db == nil || RootDB == nil || AuthDB == nil {
		return
	}
	keys, err := db.TryKeys(retiredProfilesTable)
	if err != nil || len(keys) == 0 {
		return
	}
	var said []string
	for _, k := range keys {
		var p retiredProfile
		if ok, err := db.TryGet(retiredProfilesTable, k, &p); err != nil || !ok {
			Log("[profiles] a user profile could not be read (%v): telling the administrators at the next start", err)
			return
		}
		said = append(said, p.describe(teamNamesByID()))
	}
	sort.Strings(said)
	body := "User profiles are gone. What they took away is now set per feature in Admin > People > Feature Access " +
		"(API keys, Connected accounts, Your data, Desktop tools), open to everyone until you narrow it. " +
		"Nothing was carried over, so set the entries that should still apply. Desktop tools are now lent all or none.\n\n" +
		"What your profiles did:\n" + strings.Join(said, "\n")
	told := false
	for _, u := range AuthListUsers(AuthDB()) {
		if !u.Admin {
			continue
		}
		notices.Record(RootDB, notices.Notice{
			Owner: u.Username, Kind: notices.KindReport, Title: "User profiles were removed: check Feature Access",
			Body: body, Link: "/admin/people#people/feature-access",
		})
		told = true
	}
	if !told {
		return
	}
	db.Drop(retiredProfilesTable)
	Log("[profiles] %d user profile(s) retired; the administrators were told what they did", len(said))
}

// describe is one line on what p did: who it was for, and what it took away
// or narrowed.
func (p retiredProfile) describe(teams map[string]string) string {
	var who []string
	if len(p.Users) > 0 {
		who = append(who, strings.Join(p.Users, ", "))
	}
	for _, id := range p.Teams {
		name := teams[id]
		if name == "" {
			name = "(a removed team)"
		}
		who = append(who, "team "+name)
	}
	if len(who) == 0 {
		who = []string{"everyone without another profile"}
	}
	var did []string
	labels := map[string]string{}
	for _, f := range ShareableFeatures() {
		labels[f.Key] = f.Label
	}
	var took []string
	for _, r := range p.Removes {
		label := labels[strings.TrimPrefix(r, "feature:")]
		if label == "" {
			label = r
		}
		took = append(took, label)
	}
	if len(took) > 0 {
		did = append(did, "took away "+strings.Join(took, ", "))
	}
	if len(p.Tools) > 0 {
		did = append(did, "lent only these desktop tools: "+strings.Join(p.Tools, ", "))
	}
	if p.StartPath != "" && p.StartPath != "/" {
		did = append(did, "started at "+p.StartPath)
	}
	if len(p.Apps) > 0 {
		did = append(did, "showed only "+strings.Join(p.Apps, ", "))
	}
	if len(did) == 0 {
		did = []string{"named the desktop window"}
	}
	return "- " + p.Name + " (for " + strings.Join(who, "; ") + "): " + strings.Join(did, "; ") + "."
}

// teamNamesByID is the deployment's teams' names, by id.
func teamNamesByID() map[string]string {
	out := map[string]string{}
	for _, g := range LoadAppGroups(AuthDB()) {
		out[g.ID] = g.Name
	}
	return out
}
