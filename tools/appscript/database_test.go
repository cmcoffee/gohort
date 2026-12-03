package appscript

import (
	"errors"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// An app's database by tier and table, as gohort keeps its own: get, set,
// unset and keys by table and key, list and count with a query. A person's
// rows are theirs; a global table is read by everyone and written by the
// app's actions, and by its page only where the app opened it, each row then
// only by whoever wrote it, a manager or the owner. A data source reads.
func TestAnAppsDatabaseByTierAndTable(t *testing.T) {
	owner := &DBase{Store: kvlite.MemStore()}
	sam := &DBase{Store: kvlite.MemStore()}
	spec := AppSpec{Owner: "olive", Slug: "board", SharedCollections: []string{"board", "scores"}, GlobalPageWrite: []string{"board"}}
	as := func(uid, role string, page bool) AppDB {
		return AppDB{Spec: spec, User: sam, Global: owner, UID: uid, Alias: "p_" + uid, Role: role, Page: page}
	}
	d := as("sam", "user", true)

	if row, err := d.Set(TierUser, "prefs", "theme", "dark"); err != nil || row["value"] != "dark" || row[scalarMark] != nil {
		t.Fatalf("a scalar row as set answers it, without the store's marker: %v %v", row, err)
	}
	if v, ok, _ := d.Get(TierUser, "prefs", "theme"); !ok || v != "dark" {
		t.Errorf("a scalar reads back as itself: %v %v", v, ok)
	}
	row, err := d.Set(TierUser, "calls", "", map[string]any{"customer": "Acme", "minutes": 12.0})
	if err != nil || row["id"] == "" || row["created"] == nil {
		t.Fatalf("a new row gets a key and a created stamp: %v %v", row, err)
	}
	d.Set(TierUser, "calls", "c2", map[string]any{"customer": "Globex", "minutes": 30.0})
	rows, _, err := d.List(TierUser, "calls", `{"where": {"minutes": {">": 20}}}`)
	if err != nil || len(rows) != 1 || rows[0]["customer"] != "Globex" {
		t.Errorf("a query over a table: %v %v", rows, err)
	}
	if n, _ := d.Count(TierUser, "calls", ""); n != 2 {
		t.Errorf("count: %d", n)
	}
	if keys, _ := d.Keys(TierUser, "calls"); len(keys) != 2 {
		t.Errorf("keys: %v", keys)
	}
	if !sam.Get(UserTable("board", "calls"), "c2", new(map[string]any)) || sam.Get(RecordsTable("board"), "c2", new(map[string]any)) {
		t.Error("a table is not its own kvlite table beside the app's records")
	}
	d.Unset(TierUser, "calls", "c2")
	if _, ok, _ := d.Get(TierUser, "calls", "c2"); ok {
		t.Error("unset left the row")
	}
	if _, err := d.Set(TierUser, "Calls-2", "x", 1); err == nil {
		t.Error("a name that is not a table name was taken")
	}

	// Global: declared, the page's writes where the app opened the table.
	posted, err := d.Set(TierGlobal, "board", "", map[string]any{"text": "hello"})
	if err != nil || posted["by"] != "p_sam" {
		t.Fatalf("a post to a page-written global table: %v %v", posted, err)
	}
	var na NotAllowed
	if _, err := d.Set(TierGlobal, "scores", "", map[string]any{"score": 99}); !errors.As(err, &na) {
		t.Errorf("the page wrote a table only actions write: %v", err)
	}
	if _, err := d.Set(TierGlobal, "lobby", "", map[string]any{}); err == nil || !strings.Contains(err.Error(), "not declared") {
		t.Errorf("an undeclared global table: %v", err)
	}
	id := posted["id"].(string)
	if _, err := as("ann", "user", true).Set(TierGlobal, "board", id, map[string]any{"text": "mine now"}); !errors.As(err, &na) {
		t.Errorf("someone else changed sam's post: %v", err)
	}
	if err := as("ann", "user", true).Unset(TierGlobal, "board", id); !errors.As(err, &na) {
		t.Errorf("someone else removed sam's post: %v", err)
	}
	if _, err := as("mia", "manager", true).Set(TierGlobal, "board", id, map[string]any{"text": "pinned"}); err != nil {
		t.Errorf("a manager may change any post: %v", err)
	}
	if _, err := as("olive", "owner", false).Set(TierGlobal, "scores", "", map[string]any{"score": 7}); err != nil {
		t.Errorf("an action writes a table only actions write: %v", err)
	}
	if _, err := d.Set(TierGlobal, "board", "", map[string]any{"text": strings.Repeat("x", MaxGlobalRowBytes)}); err == nil {
		t.Error("a global row over the bound was kept")
	}

	ro := as("sam", "user", false)
	ro.ReadOnly = true
	if _, err := ro.Set(TierUser, "prefs", "theme", "light"); !errors.As(err, &na) {
		t.Errorf("a data source wrote: %v", err)
	}
	if v, _, _ := ro.Get(TierUser, "prefs", "theme"); v != "dark" {
		t.Errorf("a data source reads: %v", v)
	}
}

// A script reaches the same database through gohort.database: the run's
// person's rows, the owner's global tables, and a data source only reads.
func TestAScriptReachesTheAppsDatabase(t *testing.T) {
	owner := &DBase{Store: kvlite.MemStore()}
	sam := &DBase{Store: kvlite.MemStore()}
	spec := AppSpec{Owner: "olive", Slug: "board", SharedCollections: []string{"board"}}
	j := Job{Owner: "olive", Slug: "board", Spec: &spec, DB: owner, Records: sam, Caller: "sam"}
	act, data := j.appDatabase("action"), j.appDatabase("data")
	if _, err := act("set", map[string]any{"tier": "user", "table": "prefs", "key": "theme", "value": "dark"}); err != nil {
		t.Fatal(err)
	}
	if v, err := data("get", map[string]any{"tier": "user", "table": "prefs", "key": "theme"}); err != nil || v != "dark" {
		t.Errorf("a data source reads what an action wrote: %v %v", v, err)
	}
	if _, err := data("set", map[string]any{"tier": "user", "table": "prefs", "key": "theme", "value": "light"}); err == nil {
		t.Error("a data source wrote")
	}
	if _, err := act("set", map[string]any{"tier": "global", "table": "board", "key": "", "value": map[string]any{"text": "hi"}}); err != nil {
		t.Errorf("an action posts to a global table: %v", err)
	}
	if n, err := data("count", map[string]any{"tier": "global", "table": "board", "where": map[string]any{}}); err != nil || n != 1 {
		t.Errorf("a data source counts the global table: %v %v", n, err)
	}
	if !sam.Get(UserTable("board", "prefs"), "theme", new(map[string]any)) || owner.Get(UserTable("board", "prefs"), "theme", new(map[string]any)) {
		t.Error("the person's row went to the owner's store")
	}
	if _, err := act("drop", map[string]any{"tier": "user", "table": "prefs"}); err == nil {
		t.Error("an unknown call was taken")
	}
}

// A row's own id is kept when it names the row's key: a table ported from
// SQLite kept integer ids, and with every id rewritten as the key's string,
// the app's max(ids) + 1 failed on a str. An id that names some other key is
// still the key.
func TestARowKeepsAnIdThatNamesItsKey(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	d := AppDB{Spec: AppSpec{Owner: "olive", Slug: "club"}, User: db, Global: db, UID: "olive", Alias: "p_olive", Role: "owner"}
	if row, _ := d.Set(TierUser, "members", "7", map[string]any{"id": 7.0, "name": "Member"}); row["id"] != 7.0 {
		t.Errorf("an integer id under its own key came back as %#v", row["id"])
	}
	if v, _, _ := d.Get(TierUser, "members", "7"); v.(map[string]any)["id"] != 7.0 {
		t.Errorf("read back, the id is %#v", v.(map[string]any)["id"])
	}
	if row, _ := d.Set(TierUser, "members", "8", map[string]any{"id": 9.0}); row["id"] != "8" {
		t.Errorf("an id naming another key was kept: %#v", row["id"])
	}
	d.Set(TierUser, "members", "10", map[string]any{"id": 10.0, "created": "2026-01-01T00:00:00Z"})
	d.Set(TierUser, "members", "9", map[string]any{"id": 9.0, "created": "2026-01-01T00:00:00Z"})
	rows, _, _ := d.List(TierUser, "members", `{"where": {"created": "2026-01-01T00:00:00Z"}}`)
	if len(rows) != 2 || RowKey(rows[0]["id"]) != "10" {
		t.Errorf("rows of one created stamp are not in key order: %v", rows)
	}
}
