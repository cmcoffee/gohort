package customapps

// The page's reach into the app's database (app.database, docs/design/
// app-database.md): rows by tier and table, and the app's settings. The rules
// are appscript.AppDB's, which a script's gohort.database meets too, so the
// two cannot drift.
//
//	GET    db/<tier>/<table>?key=K      one row's value
//	GET    db/<tier>/<table>?keys=1     its keys
//	GET    db/<tier>/<table>?count=W    how many meet where W
//	GET    db/<tier>/<table>?q=Q        rows as query Q asks
//	POST   db/<tier>/<table>            {key?, value}: set
//	DELETE db/<tier>/<table>?key=K      unset
//	GET    db/settings                  the settings, a secret only as set
//	POST   db/settings                  {name, value}: one of the person's own

import (
	"errors"
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/tools/appscript"
)

func init() {
	// A write through the database refreshes the pages watching it, as a
	// record or shared write does (changes.go).
	appscript.OnChange = func(owner, slug, user string) {
		if user == "" {
			noteChange(sharedChangeKey(owner, slug))
			return
		}
		noteChange(recordsChangeKey(owner, slug, user))
	}
}

func (T *CustomApps) databaseRoutes() {
	T.HandleFunc("/{slug}/db/settings", jsonapi.Methods{
		"GET":  T.appGet(T.dbSettings),
		"POST": appPost(T, T.dbSetSetting),
	}.Serve)
	T.HandleFunc("/{slug}/db/{tier}/{table}", jsonapi.Methods{
		"GET":    T.appGet(T.dbRead),
		"POST":   appPost(T, T.dbSet),
		"DELETE": appDelete(T, T.dbUnset),
	}.Serve)
}

// pageDB is the caller's reach into the app's database from its page: their
// own store (the check's or preview's scratch on one), the owner's for the
// global tables, and who they are to the app.
func (T *CustomApps) pageDB(a *appCall) appscript.AppDB {
	p := personForRequest(a.R, a.spec, a.User)
	spec := a.spec
	if spec.Owner == "" {
		spec.Owner = a.owner
	}
	return appscript.AppDB{Spec: spec, User: a.appdb, Global: T.scriptBase(a.R, a.spec, a.owner),
		UID: a.User, Alias: p.ID, Role: p.Role, Page: true}
}

// dbFail is err as the page is answered: a write the caller may not make is
// forbidden, any other a bad request.
func dbFail(err error) error {
	var na appscript.NotAllowed
	if errors.As(err, &na) {
		return jsonapi.Forbidden(err.Error())
	}
	return jsonapi.BadRequest(err.Error())
}

// dbRead is a GET on a table: one row, its keys, a count, or a list.
func (T *CustomApps) dbRead(a *appCall) (any, error) {
	tier, table := a.R.PathValue("tier"), a.R.PathValue("table")
	d := T.pageDB(a)
	q := a.R.URL.Query()
	switch {
	case q.Has("key"):
		v, ok, err := d.Get(tier, table, q.Get("key"))
		if err != nil {
			return nil, dbFail(err)
		}
		return map[string]any{"found": ok, "value": v}, nil
	case q.Get("keys") != "":
		keys, err := d.Keys(tier, table)
		if err != nil {
			return nil, dbFail(err)
		}
		return map[string]any{"keys": keys}, nil
	case q.Has("count"):
		n, err := d.Count(tier, table, q.Get("count"))
		if err != nil {
			return nil, dbFail(err)
		}
		return map[string]any{"count": n}, nil
	}
	rows, next, err := d.List(tier, table, q.Get("q"))
	if err != nil {
		return nil, dbFail(err)
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	return map[string]any{"rows": rows, "next": next}, nil
}

// dbSetIn is a set: the key ("" for a new one) and the value.
type dbSetIn struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
}

func (T *CustomApps) dbSet(a *appCall, in dbSetIn) (any, error) {
	row, err := T.pageDB(a).Set(a.R.PathValue("tier"), a.R.PathValue("table"), in.Key, in.Value)
	if err != nil {
		return nil, dbFail(err)
	}
	return map[string]any{"key": appscript.RowKey(row["id"]), "row": row}, nil
}

func (T *CustomApps) dbUnset(a *appCall, _ struct{}) (any, error) {
	key := strings.TrimSpace(a.R.URL.Query().Get("key"))
	if key == "" {
		return nil, jsonapi.BadRequest("key required")
	}
	if err := T.pageDB(a).Unset(a.R.PathValue("tier"), a.R.PathValue("table"), key); err != nil {
		return nil, dbFail(err)
	}
	return map[string]bool{"ok": true}, nil
}

// dbSettings is the app's settings as its page reads them: every declared
// one, the owner's value or the person's own as its scope says, typed as the
// Settings page types it. A secret is only {"set": true|false}: its value
// goes to scripts, never to a page.
func (T *CustomApps) dbSettings(a *appCall) (any, error) {
	vals := T.settingsFor(a.spec, a.User)
	out := map[string]any{}
	for _, s := range a.spec.Settings {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			continue
		}
		if isSecretSetting(s) {
			out[name] = map[string]bool{"set": vals[name] != ""}
			continue
		}
		out[name] = typedSetting(s, vals[name])
	}
	return out, nil
}

// dbSetSettingIn is one setting the page sets.
type dbSetSettingIn struct {
	Name  string `json:"name"`
	Value any    `json:"value"`
}

// dbSetSetting sets one of the person's own settings (scope "user") from the
// page. The owner's settings are set on the app's Settings page, by the
// owner alone.
func (T *CustomApps) dbSetSetting(a *appCall, in dbSetSettingIn) (any, error) {
	name := strings.TrimSpace(in.Name)
	var decl *AppSetting
	for i := range a.spec.Settings {
		if a.spec.Settings[i].Name == name {
			decl = &a.spec.Settings[i]
		}
	}
	if decl == nil {
		return nil, jsonapi.BadRequest(fmt.Sprintf("the app declares no setting %q", name))
	}
	if !decl.PerUser() {
		return nil, jsonapi.Forbidden(fmt.Sprintf("%q is the owner's setting, set on the app's Settings page; the page sets only a person's own (scope user)", name))
	}
	db := T.settingsBase(a.spec, a.User)
	if isSecretSetting(*decl) {
		saveSecret(db, a.spec.Slug, name, strings.TrimSpace(fmt.Sprint(in.Value)))
		return map[string]bool{"ok": true}, nil
	}
	val, err := coerceSetting(*decl, in.Value)
	if err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	stored := loadSettingValues(db, a.spec.Slug)
	stored[name] = val
	db.Set(settingsTable, a.spec.Slug, stored)
	return map[string]bool{"ok": true}, nil
}
