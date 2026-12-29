package customapps

// Apps shared with teams.
//
// An owner shares an app with a team they are on, once an administrator has
// let that team's members share (group_share.go). The team is the
// permission: its members open the app without a grant to My Apps, so a team
// of people who only use what they are given never sees the building side,
// and the app is on their dashboard without pinning.
//
// An administrator can lend such an app the deployment's own credentials
// (Lent keys), for everyone who uses it. A lend is pinned to the version it
// was lent on (appadmin.State.LentOn): when the owner changes what can use
// the keys (its scripts, AppSpec.KeysPrint), they stop reaching it, the
// change is reviewed, and the app asks the administrators again
// (lend_review.go). A team share has no approval of its own, so without the
// pin an owner could write a new script and run it on the deployment's key
// the next minute.
//
// A share holds only while its owner is on the team. An app moved to
// someone else (an account deleted, a takeover) takes its new owner onto the
// teams it is shared with, so the people using it do not lose it.
//
// An administrator can also take a shared app over (takeOver): the app
// becomes theirs, whole and on its own: its records, files, settings,
// history, and the agents, pipelines, machines, tools and collections it
// owns. It then runs on their credentials and what is lent to it, never on
// its former owner's again.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/appadmin"
	"github.com/cmcoffee/gohort/core/applocal"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/gohort/core/promotion"
	"github.com/cmcoffee/gohort/core/ui"
)

// lendRequestKind is the approval queue's kind for an app whose lent keys a
// change paused: approving lends them to the version it asked for.
const lendRequestKind = "app_lend"

func init() { promotion.RegisterApprover(lendRequestKind, approveLendAgain) }

// teamShareOpens reports whether user, not its owner, reaches spec through a
// team it is shared with: what opens it past My Apps and puts it on their
// dashboard.
func teamShareOpens(user string, spec AppSpec) bool {
	user = strings.TrimSpace(user)
	return user != "" && !strings.EqualFold(user, spec.Owner) && groupShareReaches(spec, user)
}

// sharedWithTeam reports whether a team carries spec now: it is shared with
// one, the team lets members share, and the owner is on it. What lent keys
// are for.
func sharedWithTeam(spec AppSpec) bool {
	for _, id := range spec.SharedGroups {
		if _, ok := shareableGroup(spec.Owner, id); ok {
			return true
		}
	}
	return false
}

// keepTeamShares puts to on each team spec is shared with and carries now,
// before the app becomes theirs, so the share holds for the people using it.
// Names the teams it put them on.
func keepTeamShares(spec AppSpec, to string) []string {
	if AuthDB == nil || to == "" {
		return nil
	}
	auth := AuthDB()
	u, ok := AuthGetUser(auth, to)
	if !ok {
		return nil
	}
	groups := append([]string(nil), u.Groups...)
	var joined []string
	for _, id := range spec.SharedGroups {
		g, ok := shareableGroup(spec.Owner, id)
		if !ok || inGroup(to, id) {
			continue
		}
		groups = append(groups, id)
		joined = append(joined, g.Name)
	}
	if len(joined) == 0 {
		return nil
	}
	AuthSetUserGroups(auth, to, groups)
	Log("[customapps] %q put on %v so the app %q stays shared with them as it moves to %q", to, joined, spec.Slug, to)
	return joined
}

// teamApps are the apps shared with user through a team, by name. A
// switched-off app is left out: its card would open onto a refusal.
func (T *CustomApps) teamApps(user string) []AppSpec {
	var out []AppSpec
	for slug, owner := range ListSharedOwners(T.DB, sharedAppsIndex) {
		spec, ok := loadSpec(owner, slug)
		if ok && !spec.Disabled && teamShareOpens(user, spec) {
			out = append(out, spec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

// WebOpensFor opens an app's own paths to a person a team share reaches
// (teamShareOpens), past the coarse My Apps grant (core webAppOpensFor). The
// app's routes still resolve it for them as ever.
func (T *CustomApps) WebOpensFor(r *http.Request) bool {
	rest, ok := strings.CutPrefix(r.URL.Path, T.WebPath()+"/")
	if !ok {
		return false
	}
	slug, _, _ := strings.Cut(rest, "/")
	if slug == "" {
		return false
	}
	owner, ok := LookupSharedOwner(T.DB, sharedAppsIndex, slug)
	if !ok {
		return false
	}
	spec, ok := loadSpec(owner, slug)
	return ok && !spec.Disabled && teamShareOpens(AuthCurrentUser(r), spec)
}

// WebCardHidden leaves My Apps off the dashboard of someone with nothing to
// do here but open apps shared with them: they own none, maintain none, and
// cannot reach Builder to make one. Those apps still arrive on their dashboard
// as cards of their own, and /apps stays open to them.
func (T *CustomApps) WebCardHidden(r *http.Request) bool {
	user := AuthCurrentUser(r)
	if T == nil || user == "" || RequestIsAdmin(r) {
		return false
	}
	if orch := agenthost.Get(); orch != nil && UserHasAppAccess(r, orch.WebPath()) {
		return false
	}
	if len(listSpecs(user)) > 0 {
		return false
	}
	for slug, owner := range ListSharedOwners(T.DB, sharedAppsIndex) {
		if spec, ok := loadSpec(owner, slug); ok && spec.MaintainedBy(user) {
			return false
		}
	}
	return true
}

// DashboardCards puts each app shared with the viewer through a team on
// their dashboard, rather than waiting for them to pin it.
func (T *CustomApps) DashboardCards(r *http.Request) []DashboardCard {
	user := AuthCurrentUser(r)
	if T == nil || user == "" {
		return nil
	}
	var out []DashboardCard
	for _, s := range T.teamApps(user) {
		desc := strings.TrimSpace(s.Desc)
		if rs := []rune(desc); len(rs) > 140 {
			desc = string(rs[:140]) + "..."
		}
		out = append(out, DashboardCard{Name: s.Name, Desc: desc, Path: T.WebPath() + "/" + s.Slug, Group: "Apps", Tag: "Shared"})
	}
	return out
}

// TeamDashboardCards is the apps a team carries (sharedWithTeam, for that
// team): the cards they put on its members' dashboards, for the team's order
// list (core's dashboard).
func (T *CustomApps) TeamDashboardCards(team string) []DashboardCard {
	var out []DashboardCard
	if T == nil || team == "" {
		return out
	}
	for slug, owner := range ListSharedOwners(T.DB, sharedAppsIndex) {
		spec, ok := loadSpec(owner, slug)
		if !ok || spec.Disabled || !slices.Contains(spec.SharedGroups, team) {
			continue
		}
		if _, ok := shareableGroup(spec.Owner, team); !ok {
			continue
		}
		out = append(out, DashboardCard{Name: spec.Name, Desc: spec.Desc, Path: T.WebPath() + "/" + spec.Slug, Group: "Apps"})
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

// lendFor is how a run of spec, owner's app, reaches the deployment's
// credentials an administrator lends it (appadmin.State.Lends). Asked per
// call, so it answers only while a team carries the app, spec is the
// version live now, and that version is the one the keys were
// lent on. A draft in preview reaches no lend, and neither does a changed
// version, which asks the administrators again (askToLendAgain).
func lendFor(owner string, spec AppSpec) func(name string) string {
	if len(appadmin.Load(RootDB, owner, spec.Slug).Lends) == 0 {
		return nil
	}
	return func(name string) string {
		live, ok := loadSpec(owner, spec.Slug)
		if !ok || live.Disabled || !live.ServesSameAs(spec) || !sharedWithTeam(live) {
			return ""
		}
		st := appadmin.Load(RootDB, owner, spec.Slug)
		if st.Lends[name] == "" {
			return ""
		}
		if !lentOnThis(st, live) {
			askToLendAgain(owner, live, st, live.KeysPrint())
			return ""
		}
		return st.Lends[name]
	}
}

// approveLendAgain is the lent-keys request's approver: the keys reach the
// version the request asked for. If the app changed again since, that version
// is not the live one, and its next run asks again.
func approveLendAgain(owner, slug string) error {
	st := appadmin.Load(RootDB, owner, slug)
	if len(st.Lends) == 0 {
		return Error("nothing is lent to the app now")
	}
	if st.AskedFor == "" {
		return Error("the app has not asked for its keys again")
	}
	// What could use the keys in the version approved, kept to compare the
	// next change with; not known when the app changed again since.
	st.LentCode = nil
	if live, ok := loadSpec(owner, slug); ok && live.KeysPrint() == st.AskedFor {
		st.LentCode = keysPart(live)
	}
	st.LentOn, st.AskedFor = st.AskedFor, ""
	st.Updated = time.Now().UTC().Format(time.RFC3339)
	appadmin.Save(RootDB, owner, slug, st)
	applocal.HistoryNote(owner, slug, "", "Lent keys\n\nAn administrator lent the deployment's keys to the app as it is now.")
	return nil
}

// registerTakeOverControl is the administrator taking a shared app over.
func registerTakeOverControl(base string) {
	appadmin.Register(appadmin.Control{
		Key: "customapps.takeover", Label: "Take it over", Group: "Access", Order: 7,
		Render: func(app appadmin.App) ui.Component {
			spec, ok := loadSpec(app.Owner, app.Slug)
			if !ok || !appSharedAnyWay(spec) {
				return nil
			}
			q := fmt.Sprintf("?owner=%s&slug=%s", url.QueryEscape(app.Owner), url.QueryEscape(app.Slug))
			return ui.Toolbar{Actions: []ui.ToolbarAction{{
				Label: "Take it over", Method: "post", Variant: "danger", URL: base + "/takeover" + q, RedirectURL: "apps",
				Title: "The app becomes yours, whole: you change everything in it, scripts included, in your own Builder",
				Confirm: "Take this app over from " + app.Owner + "? It becomes yours, at the same address and shared as it is now: its records, files, settings, history, and the agents, pipelines, machines, tools and collections it owns. " +
					"Its scripts then run as you, on your credentials and the keys lent to it, never on " + app.Owner + "'s again: check What it reaches on its Settings for any it used of theirs. " +
					app.Owner + " is told, and no longer has it.",
			}}}
		},
	})
}

// adminTakeOver is the Take it over control's write.
func (T *CustomApps) adminTakeOver(user string, spec AppSpec, owner string) (any, error) {
	stayed, err := T.takeOver(user, spec)
	if err != nil {
		return nil, err
	}
	msg := "It is yours now: change it in your own Builder, and check What it reaches on its Settings."
	if len(stayed) > 0 {
		msg += " Stayed with " + owner + ": " + strings.Join(stayed, "; ") + "."
	}
	return map[string]any{"ok": true, "message": msg}, nil
}

// deleteOwnedOf and moveHistory are core's DeleteAppOwned and applocal's
// HistoryMove, as vars so a test stands in for the host that keeps agents
// and history without unwiring it for the tests after.
var (
	deleteOwnedOf = DeleteAppOwned
	moveHistory   = applocal.HistoryMove
)

// takeOver makes owner's shared app slug admin's, whole and on its own (see
// the top of this file). Refused for an app nobody else can reach (it is its
// owner's alone), for its own owner, and where admin already has an app at
// the slug: a move would give the app another address. Says what stayed with
// the former owner: an item of the app's something else of theirs uses.
//
// Reached only through adminOnly (AuthIsAdmin: an administrator's own
// request, from an address on admin_allowed_ips), so the move is a proved
// administrator's: the app arrives as shared as it was.
func (T *CustomApps) takeOver(admin string, spec AppSpec) (stayed []string, err error) {
	from, slug := spec.Owner, spec.Slug
	switch {
	case !appSharedAnyWay(spec):
		return nil, jsonapi.BadRequest("only a shared app is taken over: one nobody else reaches is its owner's alone")
	case admin == "" || strings.EqualFold(admin, from):
		return nil, jsonapi.BadRequest("it is already yours")
	}
	if _, mine := loadSpec(admin, slug); mine {
		return nil, jsonapi.Status(http.StatusConflict, "you have an app of your own at "+slug+": rename or delete it first, so the app keeps its address")
	}
	// What the app owns, read before the move, as an export reads it: the
	// files of each item, and the names of the agent and pipeline it binds.
	var owned map[string][]byte
	var agentName, pipelineName string
	if AppOwnedExport != nil {
		owned, agentName, pipelineName = AppOwnedExport(from, slug)
	}
	joined := keepTeamShares(spec, admin)
	if err := T.moveApp(spec, admin); err != nil {
		return nil, jsonapi.Status(http.StatusConflict, err.Error())
	}
	moved, ok := loadSpec(admin, slug)
	if !ok {
		return nil, jsonapi.Status(http.StatusConflict, "the app did not arrive")
	}
	// Bound to what it owns by name, as an import binds, until the import
	// below makes them the new owner's.
	if agentName != "" {
		moved.AgentID = agentName
	}
	if pipelineName != "" {
		moved.PipelineID = pipelineName
	}
	SaveAppSpecProved(moved, AppSaveNoHistory, admin, "", true)
	// Its kept revisions bind as it now does: one still naming the former
	// owner's agent would, reverted to, bind an agent this account lacks.
	carryRevisions(admin, slug, func(r *AppSpec) {
		if agentName != "" && r.AgentID == spec.AgentID {
			r.AgentID = agentName
		}
		if pipelineName != "" && r.PipelineID == spec.PipelineID {
			r.PipelineID = pipelineName
		}
	})
	if len(owned) > 0 {
		if AppOwnedImport == nil {
			stayed = append(stayed, "everything it owns: agents are not available here")
		} else if err := AppOwnedImport(admin, slug, owned, true); err != nil {
			stayed = append(stayed, "everything it owns ("+err.Error()+")")
		} else {
			// The former owner's copies go, but for one something else of
			// theirs uses: theirs then, the app's own copy being the new one.
			_, kept := deleteOwnedOf(from, slug)
			stayed = append(stayed, kept...)
		}
	}
	name := moved.Name
	if strings.TrimSpace(name) == "" {
		name = slug
	}
	applocal.HistoryNote(admin, slug, admin, "Taken over\n\n"+admin+" took the app over from "+from+": it is "+admin+"'s now, and runs on their credentials.")
	notices.Record(RootDB, notices.Notice{
		Owner: from, Kind: notices.KindReport,
		Title: fmt.Sprintf("%s took over your app %q", admin, name),
		Body:  "An administrator took it over: it is theirs now, with its records, settings and what it owns, and it no longer runs on your credentials. Ask them if you want to keep changing its wording: they can make you one of its maintainers.",
	})
	if len(joined) > 0 {
		stayed = append(stayed, "you are on "+strings.Join(joined, ", ")+" now, so it stays shared with that team")
	}
	if len(stayed) > 0 {
		notices.Record(RootDB, notices.Notice{
			Owner: admin, Kind: notices.KindReport,
			Title: fmt.Sprintf("The app %q is yours, but not all it owned came with it", name),
			Body:  "Stayed with " + from + ": " + strings.Join(stayed, "; ") + ". Open the app in Builder to see what it is missing.",
		})
	}
	Log("[customapps] admin %q took over app %q from %q (stayed: %v)", admin, slug, from, stayed)
	return stayed, nil
}

// lendableDeploymentKey reports whether name is a deployment credential an
// administrator can lend an app: one key for everybody, not one each person
// keys or signs in to for themselves.
func lendableDeploymentKey(name string) bool {
	c, ok := Secure().Load(name)
	return ok && c.Owner == "" && !c.Disabled && !c.IsPerUser() && !c.IsAuthCode()
}

// deploymentKeyNames are the deployment credentials the Lent keys control
// lists for spec: those its scripts name (fetch_via:<name>) that can
// be lent, and any lent already, so a lend stays visible to undo after its
// script stops naming it. In name order.
func deploymentKeyNames(spec AppSpec, lends map[string]string) []string {
	seen := map[string]bool{}
	for name := range lends {
		seen[name] = true
	}
	declare := func(caps []string) {
		for _, c := range caps {
			if n, ok := strings.CutPrefix(strings.TrimSpace(c), "fetch_via:"); ok && lendableDeploymentKey(n) {
				seen[n] = true
			}
		}
	}
	for _, ds := range spec.DataSources {
		declare(ds.Capabilities)
	}
	for _, a := range spec.Actions {
		declare(a.Capabilities)
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// lendAutoField is the Lent keys control's switch for keeping the keys after
// a low-risk change (appadmin.State.AutoRelend). A credential's name has no
// hyphen, so it cannot collide with one.
const lendAutoField = "keep-after-low-risk"

// registerLentKeysControl is an administrator lending the deployment's
// credentials to an app shared with a team: one choice per
// credential its scripts name. Whoever the app runs for reaches it after
// their own account and before the owner's lend.
func registerLentKeysControl(base string) {
	appadmin.Register(appadmin.Control{
		Key: "customapps.lent_keys", Label: "Lent keys", Group: "Access", Order: 8,
		Help: "The deployment's credentials this app's scripts name, lent to everyone who uses it, for the version you lend them on.",
		Render: func(app appadmin.App) ui.Component {
			spec, ok := loadSpec(app.Owner, app.Slug)
			if !ok {
				return nil
			}
			st := appadmin.Load(RootDB, app.Owner, app.Slug)
			// Offered on an app a team carries; shown while anything is
			// lent, so a lend can be undone after it stops being.
			if !sharedWithTeam(spec) && len(st.Lends) == 0 {
				return nil
			}
			names := deploymentKeyNames(spec, st.Lends)
			if len(names) == 0 {
				return nil
			}
			opts := []ui.SelectOption{
				{Value: "", Label: "Not lent", Help: "People reach it only if they may use it themselves."},
				{Value: "read", Label: "For reads", Help: "Everyone using the app reads with the deployment's key. A write needs their own access."},
				{Value: "write", Label: "Reads and writes", Help: "What people write through the app goes out on the deployment's account."},
			}
			fields := make([]ui.FormField, 0, len(names)+1)
			if len(st.Lends) > 0 && !lentOnThis(st, spec) {
				fields = append(fields, ui.FormField{Field: "paused", Type: "static",
					Help: "Paused: its scripts changed since these were lent, so they do not reach it now. Saving lends them to the app as it is now."})
			}
			if rv := st.Review; rv != nil {
				fields = append(fields, ui.FormField{Field: "review", Type: "static",
					Help: "Last change review (" + rv.At + "): " + rv.Text(lendScope)})
			}
			if !sharedWithTeam(spec) {
				fields = append(fields, ui.FormField{Field: "unshared", Type: "static",
					Help: "Not reaching it: no team carries the app now."})
			}
			for _, n := range names {
				fields = append(fields, ui.FormField{Field: n, Label: n, Type: "select", Options: opts})
			}
			fields = append(fields, ui.FormField{Field: lendAutoField, Label: "Keep the keys after a low-risk change", Type: "toggle",
				Help: "When the app's scripts change, a change review runs. On, a change it finds low-risk keeps the keys, and you and the owner are told; anything else waits for an administrator. Off, every change waits."})
			q := fmt.Sprintf("?owner=%s&slug=%s", url.QueryEscape(app.Owner), url.QueryEscape(app.Slug))
			return ui.FormPanel{Source: base + "/keys" + q, PostURL: base + "/keys" + q, SubmitLabel: "Save", Fields: fields}
		},
	})
}

// adminLentKeys reads (raw nil) or saves the Lent keys control. A save lends
// to the version live now.
func adminLentKeys(user string, spec AppSpec, owner, slug string, raw json.RawMessage) (any, error) {
	st := appadmin.Load(RootDB, owner, slug)
	names := deploymentKeyNames(spec, st.Lends)
	if raw == nil {
		out := map[string]any{lendAutoField: st.AutoRelend}
		for _, n := range names {
			out[n] = st.Lends[n]
		}
		return out, nil
	}
	if !sharedWithTeam(spec) {
		return nil, jsonapi.BadRequest("only an app shared with a team is lent the deployment's credentials")
	}
	var in map[string]any
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, jsonapi.BadRequest("bad request")
	}
	lends := map[string]string{}
	var said []string
	for _, n := range names {
		v := strings.TrimSpace(fmt.Sprint(in[n]))
		if in[n] == nil {
			v = st.Lends[n]
		}
		switch v {
		case "":
			continue
		case "read", "write":
			if !lendableDeploymentKey(n) {
				return nil, jsonapi.BadRequest(n + " is kept or signed in to by each person, so there is no one key to lend")
			}
			lends[n] = v
			said = append(said, n+" ("+map[string]string{"read": "reads", "write": "reads and writes"}[v]+")")
		default:
			return nil, jsonapi.BadRequest("invalid choice for " + n)
		}
	}
	st.Lends, st.LentOn, st.LentCode, st.AskedFor = lends, spec.KeysPrint(), keysPart(spec), ""
	if len(lends) == 0 {
		st.Lends, st.LentOn, st.LentCode = nil, "", nil
	}
	if v, ok := in[lendAutoField].(bool); ok {
		st.AutoRelend = v
	}
	st.UpdatedBy = user
	st.Updated = time.Now().UTC().Format(time.RFC3339)
	appadmin.Save(RootDB, owner, slug, st)
	body := user + " lends the app none of the deployment's credentials."
	if len(said) > 0 {
		body = user + " lends the app the deployment's " + strings.Join(said, ", ") + "."
	}
	applocal.HistoryNote(owner, slug, user, "Lent keys\n\n"+body)
	Log("[customapps] admin %q set the lent keys on %q/%q: %v", user, owner, slug, lends)
	return map[string]any{"ok": true, "message": "Saved."}, nil
}
