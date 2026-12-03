package customapps

// An app's managers: the people its owner trusts to run it for its users
// (AppSpec.Managers). The app keeps for them what it marks managers_only (an
// action, a data source, a section), and its scripts see what each person is
// to the app as caller_role, so "a manager may remove anyone's suggestion" is
// one check in the script. The host does the refusing: a script never sees a
// username, and a setting could neither hide a section nor stop a call.

import (
	"encoding/json"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

// managersOnlyRefusal is what an ordinary user asking for a managers' part
// of an app is told.
const managersOnlyRefusal = "this part of the app is for its managers"

// appPageFor is the page user sees: the app's own, or, for an ordinary user
// of an app that keeps something for managers, the page without it.
func appPageFor(spec AppSpec, user string) json.RawMessage {
	if len(spec.UserPage) > 0 && spec.Role(user) == "user" {
		return spec.UserPage
	}
	return spec.Page
}

// forUser is spec without what it keeps for managers, when user is an
// ordinary user of it: what the app's chat agent gets while answering them.
func forUser(spec AppSpec, user string) AppSpec {
	if spec.Role(user) != "user" {
		return spec
	}
	out := spec
	out.Actions, out.DataSources = nil, nil
	for _, a := range spec.Actions {
		if !a.ManagersOnly {
			out.Actions = append(out.Actions, a)
		}
	}
	for _, d := range spec.DataSources {
		if !d.ManagersOnly {
			out.DataSources = append(out.DataSources, d)
		}
	}
	return out
}

// setManager names one person a manager of the owner's app, or stops. As
// with a maintainer, naming one shares the app with them; taking one off
// leaves them able to use it.
func (T *CustomApps) setManager(owner, slug, person string, on bool) error {
	spec, ok := loadSpec(owner, slug)
	if !ok {
		return Error("no app " + slug + " for " + owner)
	}
	person = strings.TrimSpace(person)
	if person == "" {
		return Error("say who manages it")
	}
	if !on {
		spec.Managers = withoutPerson(spec.Managers, person)
		SaveAppSpec(spec)
		return nil
	}
	if strings.EqualFold(person, owner) {
		return Error("it is already yours")
	}
	if AuthDB == nil {
		return Error("no user store")
	}
	u, found := AuthGetUser(AuthDB(), person)
	if !found {
		return Error("no user named " + person)
	}
	if !personShareReaches(spec, u.Username) {
		if err := T.setPersonShare(owner, slug, u.Username, true); err != nil {
			return err
		}
		if spec, ok = loadSpec(owner, slug); !ok {
			return Error("no app " + slug + " for " + owner)
		}
	}
	spec.Managers = append(withoutPerson(spec.Managers, u.Username), u.Username)
	sort.Strings(spec.Managers)
	SaveAppSpec(spec)
	return nil
}

// handleShareManager is POST _app/share_manager?slug=&user=&on=true|false,
// for an app the requester owns.
func (T *CustomApps) handleShareManager(c *jsonapi.Call, _ struct{}) (any, error) {
	user, q := c.User, c.R.URL.Query()
	slug, person := strings.TrimSpace(q.Get("slug")), strings.TrimSpace(q.Get("user"))
	if slug == "" || person == "" {
		return nil, jsonapi.BadRequest("send slug and user")
	}
	on := q.Get("on") != "false"
	if err := T.setManager(user, slug, person, on); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	Log("[customapps] %s %s %q as a manager of app %q", user, map[bool]string{true: "named", false: "removed"}[on], person, slug)
	return map[string]any{"ok": true, "on": on}, nil
}

// shareManagersJSON is the Share dialog's managers section for one app: who
// manages it, and everyone else who could.
func shareManagersJSON(spec AppSpec) string {
	out := struct {
		With   []string `json:"with"`
		Others []string `json:"others"`
	}{With: append([]string{}, spec.Managers...), Others: []string{}}
	if AuthDB != nil {
		for _, u := range AuthListUsers(AuthDB()) {
			if strings.EqualFold(u.Username, spec.Owner) || spec.ManagedBy(u.Username) {
				continue
			}
			out.Others = append(out.Others, u.Username)
		}
	}
	sort.Strings(out.With)
	sort.Strings(out.Others)
	b, _ := json.Marshal(out)
	return string(b)
}

// The app's managers on its own Settings page, for its owner alone: the same
// list the Share dialog on My Apps keeps, so an owner running the app sets
// who runs it with them without leaving it. Only the owner: a manager who
// could name managers would decide who runs someone else's app.
//
//	GET  _settings/managers   {users: [{name}], managers: [usernames]}
//	POST _settings/managers   {managers: [usernames]}: the whole list

func (T *CustomApps) managersRoutes() {
	T.HandleFunc("/{slug}/_settings/managers", jsonapi.Methods{
		"GET":  T.appGet(T.appManagers),
		"POST": appPost(T, T.saveAppManagers),
	}.Serve)
}

// managersSection is the Settings page's Managers, for the app's owner; nil
// for anyone else.
func managersSection(user, owner, base string) *ui.Section {
	if user != owner {
		return nil
	}
	return &ui.Section{
		Title:    "Managers",
		Subtitle: "The people who run this app for its users, with you.",
		Detail: "A manager gets what the app keeps for managers: the actions, data sources and sections marked for managers, which ordinary users never see. " +
			"Its page and scripts know them as managers (app.me().role and caller_role), so the app decides what else they may do, such as removing anyone's post. " +
			"Naming someone also shares the app with them. Only you name managers.",
		Body: ui.ChipPicker{
			OptionsSource: base + "/_settings/managers",
			RecordsField:  "users",
			AttachedField: "managers",
			PostTo:        base + "/_settings/managers",
			SaveKey:       "managers",
			NameField:     "name",
			Intro:         "Pick the people who manage this app.",
			EmptyText:     "This deployment has no other users to name.",
		},
	}
}

// appManagers is the Managers picker's options and selection.
func (T *CustomApps) appManagers(a *appCall) (any, error) {
	if !a.mine() {
		return nil, jsonapi.Forbidden("only the app's owner names its managers")
	}
	users := []map[string]any{}
	if AuthDB != nil {
		for _, u := range AuthListUsers(AuthDB()) {
			if !strings.EqualFold(u.Username, a.owner) {
				users = append(users, map[string]any{"name": u.Username})
			}
		}
	}
	managers := append([]string{}, a.spec.Managers...)
	sort.Strings(managers)
	return map[string]any{"users": users, "managers": managers}, nil
}

// appManagersIn is the whole list of managers the picker saves.
type appManagersIn struct {
	Managers []string `json:"managers"`
}

// saveAppManagers makes the app's managers the list given: each added as the
// Share dialog adds one (shared with them too), each left out removed.
func (T *CustomApps) saveAppManagers(a *appCall, in appManagersIn) (any, error) {
	if !a.mine() {
		return nil, jsonapi.Forbidden("only the app's owner names its managers")
	}
	want := map[string]bool{}
	for _, m := range in.Managers {
		if m = strings.TrimSpace(m); m != "" {
			want[strings.ToLower(m)] = true
		}
	}
	for _, m := range a.spec.Managers {
		if !want[strings.ToLower(m)] {
			if err := T.setManager(a.owner, a.spec.Slug, m, false); err != nil {
				return nil, jsonapi.BadRequest(err.Error())
			}
			Log("[customapps] %s removed %q as a manager of app %q", a.User, m, a.spec.Slug)
		}
	}
	for _, m := range in.Managers {
		if m = strings.TrimSpace(m); m == "" || a.spec.ManagedBy(m) {
			continue
		}
		if err := T.setManager(a.owner, a.spec.Slug, m, true); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
		Log("[customapps] %s named %q as a manager of app %q", a.User, m, a.spec.Slug)
	}
	spec, _ := loadSpec(a.owner, a.spec.Slug)
	return map[string]any{"ok": true, "managers": spec.Managers}, nil
}
