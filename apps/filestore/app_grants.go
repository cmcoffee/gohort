// Apps an admin has granted a store.
//
// A store is deployment configuration, so which app may use one is an admin's
// decision, made on the store's page. The grant belongs to the APP (owner and
// slug): it covers whoever uses the app, the way a tool carries what its
// author was allowed, and the store's own list of users does not apply inside
// it. Reading is always part of a grant; writing (add, change and delete
// files), running the store's commands, and pulling files and folders into it are each
// granted on their own.
//
// The app's scripts reach a granted store three ways: its folder mounted in
// their sandbox, read-only or read-write (core/appstores, tools/appscript);
// gohort.store_command, a registered command on one of its folders; and
// gohort.store_pull, a file or folder copied in from the store it pulls from. The last
// two are answered here, and check the grant again.
package filestore

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appstores"
	"github.com/cmcoffee/gohort/core/bgrun"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/pathhold"
	"github.com/cmcoffee/gohort/core/textutil"
)

// AppGrant is one app's access to one store.
type AppGrant struct {
	App      string `json:"app"`      // "<owner>/<slug>"
	Write    bool   `json:"write"`    // add, change and delete files
	Commands bool   `json:"commands"` // run this store's registered commands
	Pull     bool   `json:"pull"`     // pull files and folders into this store
}

func appKey(owner, slug string) string { return owner + "/" + slug }

// rights says what a grant allows, for the admin table.
func (g AppGrant) rights() string {
	r := []string{"read"}
	if g.Write {
		r = append(r, "write")
	}
	if g.Commands {
		r = append(r, "run commands")
	}
	if g.Pull {
		r = append(r, "pull files and folders in")
	}
	return strings.Join(r, ", ")
}

// grantFor is the store's grant to the app, if it has one.
func (s Store) grantFor(owner, slug string) (AppGrant, bool) {
	key := appKey(owner, slug)
	for _, g := range s.AppGrants {
		if g.App == key {
			return g, true
		}
	}
	return AppGrant{}, false
}

// storeHost answers app scripts for the stores they were granted.
type storeHost struct{ app *FileStoreApp }

func init() {
	// A grant is filed under the app's owner and name: an app deleted takes
	// its grants with it, or the next app given that name would have them
	// without an administrator seeing it.
	RegisterAppSpecDeletedHook(func(owner, slug string) {
		if h, ok := appstores.Provider.(storeHost); ok {
			h.app.rekeyGrants(appKey(owner, slug), "")
		}
	})
}

// MoveGrants is appstores.GrantMover: from's grants become to's, replacing
// any to's name already had (a grant left by a deleted app of that name is
// not the moved app's).
func (h storeHost) MoveGrants(from, to appstores.App) {
	h.app.rekeyGrants(appKey(from.Owner, from.Slug), appKey(to.Owner, to.Slug))
}

// rekeyGrants files every store's grant to the app key from under to
// instead, dropping any grant to already had; to "" drops from's.
func (T *FileStoreApp) rekeyGrants(from, to string) {
	if T == nil || T.DB == nil || from == "" || from == to {
		return
	}
	for _, st := range ListStores(T.DB) {
		changed := false
		kept := st.AppGrants[:0:0]
		var moved []AppGrant
		for _, g := range st.AppGrants {
			switch {
			case g.App == from:
				changed = true
				if to != "" {
					g.App = to
					moved = append(moved, g)
				}
			case to != "" && g.App == to:
				changed = true
			default:
				kept = append(kept, g)
			}
		}
		if !changed {
			continue
		}
		st.AppGrants = append(kept, moved...)
		if _, err := SaveStore(T.DB, st); err != nil {
			Log("[filestore] %s: the grant to app %s could not follow it to %q: %v", st.Name, from, to, err)
			continue
		}
		if to == "" {
			Log("[filestore] %s: app %s was deleted, and its grant with it", st.Name, from)
		} else {
			Log("[filestore] %s: app %s moved, and its grant with it, to %s", st.Name, from, to)
		}
	}
}

func (h storeHost) GrantsFor(app appstores.App) []appstores.Grant {
	var out []appstores.Grant
	for _, st := range ListStores(h.app.DB) {
		g, ok := st.grantFor(app.Owner, app.Slug)
		if !ok || st.Valid() != nil {
			continue
		}
		// The caller's own folder, for a store that gives each person one:
		// that is what is mounted, and no one else's is.
		path := st.Path
		if st.PerPerson {
			path = ""
			if strings.TrimSpace(app.Caller) != "" {
				mine, err := st.forPerson(app.Caller)
				if err != nil {
					Log("[filestore] app %s for %s: %v", appKey(app.Owner, app.Slug), app.Caller, err)
					continue
				}
				path = mine.Path
			}
		}
		out = append(out, appstores.Grant{Store: st.Slug, Name: st.Name, Path: path,
			Read: true, Write: g.Write, Commands: g.Commands, Pull: g.Pull, PerPerson: st.PerPerson})
	}
	return out
}

// Stores lists the stores owner may reach for an app's author, with what
// each holds, its commands and slug's grant on it (appstores.Catalog).
func (h storeHost) Stores(owner, slug string) []appstores.StoreInfo {
	var out []appstores.StoreInfo
	for _, st := range StoresForUser(h.app.DB, owner) {
		if st.Valid() != nil {
			continue
		}
		info := appstores.StoreInfo{Store: st.Slug, Name: st.Name, About: strings.TrimSpace(st.Description),
			Temporary: st.Ephemeral, PerPerson: st.PerPerson, FolderCount: len(h.app.listScope(owner, st.Slug))}
		if src, ok := st.pullSource(h.app.DB); ok {
			info.PullsFrom, info.PullPart = src.Slug, st.PullSubpath
			if info.PullPart == "" {
				info.PullPart = "prepared"
			}
		}
		for _, c := range StoreCommandsFor(h.app.DB, st.Slug) {
			ci := appstores.CommandInfo{Name: c.Name, Label: c.Label, TwoPhase: c.TwoPhase,
				InputLabel: c.InputLabel, Note: strings.TrimSpace(c.Help), Guide: strings.TrimSpace(c.Guide)}
			if c.Mapped() && !c.Approved {
				ci.Mapped = true
			}
			if c.Approved {
				for _, act := range c.runnableActions() {
					ci.Actions = append(ci.Actions, actionInfo(act))
				}
			}
			info.Commands = append(info.Commands, ci)
		}
		if slug != "" {
			if g, ok := st.grantFor(owner, slug); ok {
				info.Granted = &appstores.Grant{Store: st.Slug, Name: st.Name, Read: true, Write: g.Write, Commands: g.Commands, Pull: g.Pull, PerPerson: st.PerPerson}
			}
		}
		out = append(out, info)
	}
	return out
}

// grantedStore loads store, as the caller reaches it, and the app's grant on
// it, or says why not.
func (h storeHost) grantedStore(app appstores.App, store string) (Store, AppGrant, error) {
	st, ok := LoadStore(h.app.DB, strings.TrimSpace(store))
	if !ok {
		return Store{}, AppGrant{}, fmt.Errorf("there is no file store %q", store)
	}
	g, ok := st.grantFor(app.Owner, app.Slug)
	if !ok {
		return Store{}, AppGrant{}, fmt.Errorf("this app has no grant on %s; an admin grants one on the store's page (Admin, Files)", st.Name)
	}
	st, err := st.forPerson(app.Caller)
	if err != nil {
		return Store{}, AppGrant{}, err
	}
	return st, g, nil
}

// Space is how full a granted store is, by the same figures a write into it
// is refused on (roomFor): any grant may ask, since reading is part of every
// grant.
func (h storeHost) Space(app appstores.App, store string) (appstores.Space, error) {
	st, _, err := h.grantedStore(app, store)
	if err != nil {
		return appstores.Space{}, err
	}
	return appstores.Space{Used: st.usage(), Cap: st.capBytes(), Left: st.spaceLeft()}, nil
}

func (h storeHost) RunCommand(ctx context.Context, app appstores.App, store, folder, command, input string) (string, error) {
	owner, slug := app.Owner, app.Slug
	st, g, err := h.grantedStore(app, store)
	if err != nil {
		return "", err
	}
	if !g.Commands {
		return "", fmt.Errorf("this app may not run %s's commands; an admin can allow it on the store's page", st.Name)
	}
	act, ok := LoadStoreCommand(h.app.DB, st.Slug, command)
	if !ok {
		var names []string
		for _, c := range StoreCommandsFor(h.app.DB, st.Slug) {
			names = append(names, c.Name)
		}
		return "", fmt.Errorf("%s has no command %q (registered: %s)", st.Name, command, strings.Join(names, ", "))
	}
	dir, err := SubRoot(st.Path, folder)
	if err != nil {
		return "", err
	}
	input = strings.TrimSpace(input)
	if strings.HasPrefix(input, "-") {
		return "", Error("the response starts with '-', which the command would read as an option rather than a value")
	}
	if err := st.roomFor(0); err != nil {
		return "", err
	}
	defer pathhold.Hold(dir)()
	defer st.wrote()
	stop := keepAlive(ctx, fmt.Sprintf("running %s on %s", act.Name, folderLabel(folder)), dir)
	args := []string{dir}
	if input != "" {
		args = append(args, input) // never logged: it may be the secret half of an exchange
	}
	out, err := runRegisteredCommand(ctx, dir, act, args...)
	stop()
	if err != nil {
		Log("[filestore.command] app %s: %s on %s/%s failed: %v", appKey(owner, slug), act.Name, st.Name, folderLabel(folder), err)
		return "", Error(chFirstNonEmpty(out, err.Error()))
	}
	Log("[filestore.command] app %s ran %s on %s/%s", appKey(owner, slug), act.Name, st.Name, folderLabel(folder))
	return out, nil
}

// RunAction runs one of command's mapped actions for the app: the line an
// admin approved (the command's Agents switch), with the app's values in its
// placeholders, exactly as an agent's tool for it runs. A folder value is
// proved inside this store; the app's grant, not the owner's own access, is
// what lets it reach the store.
func (h storeHost) RunAction(ctx context.Context, app appstores.App, store, command, action string, values map[string]any) (string, error) {
	owner, slug := app.Owner, app.Slug
	st, g, err := h.grantedStore(app, store)
	if err != nil {
		return "", err
	}
	if !g.Commands {
		return "", fmt.Errorf("this app may not run %s's commands; an admin can allow it on the store's page", st.Name)
	}
	cmd, ok := LoadStoreCommand(h.app.DB, st.Slug, command)
	if !ok {
		var names []string
		for _, c := range StoreCommandsFor(h.app.DB, st.Slug) {
			names = append(names, c.Name)
		}
		return "", fmt.Errorf("%s has no command %q (registered: %s)", st.Name, command, strings.Join(names, ", "))
	}
	if !cmd.Mapped() {
		return "", fmt.Errorf("%s's command %q has no mapped actions: call it with store_command, or an admin maps it with Builder on the store's page", st.Name, cmd.Name)
	}
	if !cmd.Approved {
		return "", fmt.Errorf("%s's command %q is mapped but not approved yet: an admin turns on Agents on its row, and that switch is the approval", st.Name, cmd.Name)
	}
	var names []string
	for _, act := range cmd.runnableActions() {
		if act.Name != strings.TrimSpace(action) {
			names = append(names, act.Name)
			continue
		}
		resolve := func(ref, v string) (string, error) {
			if _, pinned := SplitPathScopeRef(ref); pinned != st.Slug {
				return "", fmt.Errorf("this value is a folder in another store (%s)", ref)
			}
			return st.resolveValue(v)
		}
		stop := keepAlive(ctx, fmt.Sprintf("running %s %s on %s", cmd.Name, act.Name, st.Name), "")
		defer stop()
		return runSpecified(ctx, "app "+appKey(owner, slug), st, cmd, act, values, resolve)
	}
	return "", fmt.Errorf("%s's command %q has no action %q (its actions: %s)", st.Name, cmd.Name, action, strings.Join(names, ", "))
}

// actionInfo describes a mapped action for an app's author.
func actionInfo(act TempToolAction) appstores.ActionInfo {
	ai := appstores.ActionInfo{Name: act.Name, Description: strings.TrimSpace(act.Description),
		Line: strings.Join(strings.Fields(argsAfterBinary(act.CommandTemplate)), " ")}
	var names []string
	for n := range act.Params {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		p := act.Params[n]
		ai.Values = append(ai.Values, appstores.ValueInfo{Name: n, Type: p.Type, Description: strings.TrimSpace(p.Description),
			Required: slices.Contains(act.Required, n), Folder: strings.TrimSpace(p.PathScope) != ""})
	}
	return ai
}

func (h storeHost) Pull(ctx context.Context, app appstores.App, store, item string, replace bool) (string, error) {
	owner, slug := app.Owner, app.Slug
	dest, g, err := h.grantedStore(app, store)
	if err != nil {
		return "", err
	}
	if !g.Pull {
		return "", fmt.Errorf("this app may not pull into %s; an admin can allow it on the store's page", dest.Name)
	}
	job, err := h.app.pullJobFor(dest, item, "app "+appKey(owner, slug), replace)
	if err != nil {
		return "", err
	}
	return waitForPull(ctx, job)
}

func folderLabel(folder string) string {
	if strings.TrimSpace(folder) == "" {
		return "(the store's top level)"
	}
	return folder
}

// keepAlive shows what the call is doing beside the run, every ten seconds,
// until stop, and watches dir (when given) for what it writes. The line is a
// status, not activity: a registered command that prints nothing is alive
// while its files grow there, and stuck when they stop (bgrun's no-output
// limit), rather than kept going by this ticking.
func keepAlive(ctx context.Context, line, dir string) (stop func()) {
	act := bgrun.RunActivityFrom(ctx)
	if act == nil {
		return func() {}
	}
	act.WatchGrowth(dir)
	done := make(chan struct{})
	start := time.Now()
	act.Note(line)
	go func() {
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				act.Note(fmt.Sprintf("%s (%s)", line, textutil.Elapsed(time.Since(start))))
			}
		}
	}()
	var once bool
	return func() {
		if !once {
			once = true
			close(done)
		}
	}
}

// --- the admin side -------------------------------------------------------

// handleAppGrants is the store panel's "Apps that may use this store".
//
//	GET    /filestore/api/app-grants?slug=<store>           the grants
//	POST   /filestore/api/app-grants?slug=<store>           add or change one {app, write, commands, pull}
//	DELETE /filestore/api/app-grants?slug=<store>&app=<k>   remove one
func (T *FileStoreApp) handleAppGrants(c *jsonapi.Call) (any, error) {
	st, err := T.adminStore(c)
	if err != nil {
		return nil, err
	}
	rows := []map[string]any{}
	for _, g := range st.AppGrants {
		rows = append(rows, map[string]any{"app": g.App, "label": appLabel(g.App), "rights": g.rights(), "reach": appAudience(g.App)})
	}
	return rows, nil
}

// handleAppGrantSave gives an app rights on the store, replacing any it had.
func (T *FileStoreApp) handleAppGrantSave(c *jsonapi.Call, g AppGrant) (any, error) {
	st, err := T.adminStore(c)
	if err != nil {
		return nil, err
	}
	if strings.Count(g.App, "/") != 1 {
		return nil, jsonapi.BadRequest("pick an app")
	}
	kept := st.AppGrants[:0:0]
	for _, old := range st.AppGrants {
		if old.App != g.App {
			kept = append(kept, old)
		}
	}
	st.AppGrants = append(kept, g)
	if _, err := SaveStore(T.DB, st); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	Log("[filestore] %s granted app %s on %s: %s", c.User, g.App, st.Name, g.rights())
	return map[string]any{"ok": true}, nil
}

// handleAppGrantDelete takes an app's rights on the store away.
func (T *FileStoreApp) handleAppGrantDelete(c *jsonapi.Call, _ struct{}) (any, error) {
	st, err := T.adminStore(c)
	if err != nil {
		return nil, err
	}
	app := c.R.URL.Query().Get("app")
	kept := st.AppGrants[:0:0]
	for _, g := range st.AppGrants {
		if g.App != app {
			kept = append(kept, g)
		}
	}
	st.AppGrants = kept
	if _, err := SaveStore(T.DB, st); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	Log("[filestore] %s removed app %s's grant on %s", c.User, app, st.Name)
	return map[string]any{"ok": true}, nil
}

// appLabel names an app for a person: its name and its owner.
func appLabel(key string) string {
	owner, slug, _ := strings.Cut(key, "/")
	if spec, ok := LoadAppSpec(owner, slug); ok && strings.TrimSpace(spec.Name) != "" {
		return spec.Name + " (" + owner + ")"
	}
	return key + " (no longer exists)"
}

// appAudience is who reaches a store through the app key: its owner, and
// whoever it is shared with (Everyone, teams, people, maintainers), since a
// grant covers whoever uses the app.
func appAudience(key string) string {
	owner, slug, _ := strings.Cut(key, "/")
	spec, ok := LoadAppSpec(owner, slug)
	if !ok {
		return "nobody: the app no longer exists"
	}
	var who []string
	if spec.Shared {
		who = append(who, "Everyone")
	}
	for _, id := range spec.SharedGroups {
		name := id
		if AuthDB != nil {
			if g, ok := LoadAppGroup(AuthDB(), id); ok {
				name = g.Name
			}
		}
		who = append(who, "team "+name)
	}
	seen := map[string]bool{owner: true}
	for _, list := range [][]string{spec.SharedWith, spec.Maintainers, spec.Managers} {
		for _, u := range list {
			if u = strings.TrimSpace(u); u != "" && !seen[u] {
				seen[u] = true
				who = append(who, u)
			}
		}
	}
	if len(who) == 0 {
		return owner + " only"
	}
	return owner + ", and " + strings.Join(who, ", ")
}

// handleAppOptions lists every app, for the grant picker.
func (T *FileStoreApp) handleAppOptions(c *jsonapi.Call) (any, error) {
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	out := []map[string]any{}
	if AuthDB != nil {
		for _, u := range AuthListUsers(AuthDB()) {
			for _, spec := range ListAppSpecs(u.Username) {
				name := spec.Name
				if strings.TrimSpace(name) == "" {
					name = spec.Slug
				}
				out = append(out, map[string]any{"value": appKey(u.Username, spec.Slug), "label": name + " (" + u.Username + ")"})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["label"].(string) < out[j]["label"].(string) })
	return out, nil
}
