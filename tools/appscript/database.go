package appscript

// An app's database (docs/design/app-database.md): the same three tiers gohort
// keeps its own data in, behind one shape the page (app.database) and a
// script (gohort.database) share.
//
//   - user: the person's own rows, in their store (or the app's own file),
//     a kvlite table per table name: custom_records:<slug>#<table>. The
//     unnamed table is app.records, where every record an older app keeps
//     already lives.
//   - global: rows every user of the app reads, in the owner's store, a table
//     per name: custom_shared:<slug>:<table>, the same table a shared
//     collection of that name is. Declared by the app; written by its
//     actions, and by its page only where the app opened the table to it, and
//     then each row only by whoever wrote it, a manager or the owner.
//   - settings: the app's declared settings (customapps/settings.go).
//
// The calls are gohort's own: get, set, unset and keys by table and key, with
// list and count over a table in the query shape records already take.

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/recquery"
)

// The two tiers of rows.
const (
	TierUser   = "user"
	TierGlobal = "global"
)

// A global table is bounded, as a shared collection is: anyone who may write
// it must not be able to fill the owner's store.
const (
	MaxGlobalRows     = 5000
	MaxGlobalRowBytes = 32 << 10
)

// tableNameRe is a table's name: lower case, a letter first, letters, digits
// and underscores, as a SQLite table a port brings is usually named.
var tableNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

// ValidTableName reports whether name may name a table.
func ValidTableName(name string) bool { return tableNameRe.MatchString(name) }

// UserTable is where one of a person's tables lives; the unnamed one is
// app.records (RecordsTable).
func UserTable(slug, table string) string {
	if table == "" {
		return RecordsTable(slug)
	}
	return RecordsTable(slug) + "#" + table
}

// scalarMark marks a row that holds a value that is not an object: set("prefs",
// "theme", "dark") stores {"id": "theme", "value": "dark"} and get answers
// "dark".
const scalarMark = "_scalar"

var (
	globalLocks sync.Map // owner\x00slug -> *sync.Mutex
	userLocks   sync.Map
)

// GlobalLock serializes writes to one app's global tables, from the page, a
// script or an action's reply alike, so two writers each see a whole table.
func GlobalLock(owner, slug string) *sync.Mutex {
	m, _ := globalLocks.LoadOrStore(owner+"\x00"+slug, &sync.Mutex{})
	return m.(*sync.Mutex)
}

func userLock(user, slug string) *sync.Mutex {
	m, _ := userLocks.LoadOrStore(user+"\x00"+slug, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// GlobalDeclared reports whether spec declares the global table name, and
// whether its page may write it.
func GlobalDeclared(spec AppSpec, name string) (declared, page bool) {
	for _, n := range spec.SharedCollections {
		if n == name {
			declared = true
		}
	}
	for _, n := range spec.GlobalPageWrite {
		if n == name {
			page = true
		}
	}
	return declared, declared && page
}

// OnChange, when set, is told of a write: the person whose table changed, or
// "" for a global one. The app host refreshes the pages that watch it.
var OnChange func(owner, slug, user string)

// AppDB is one person's reach into an app's database.
type AppDB struct {
	Spec AppSpec
	// User is the person's store, where their rows live; Global the owner's,
	// where the global tables do. A check's run has both on its scratch.
	User, Global Database
	// UID is who is acting (a username), Alias their id in this app, Role
	// what they are to it (owner, manager or user).
	UID, Alias, Role string
	// Page marks a call from the page: a global table takes its writes only
	// where the app opened it to the page.
	Page bool
	// ReadOnly marks a data source: it reads, and an action writes.
	ReadOnly bool
}

// where is the store and kvlite table a tier's table lives in.
func (d AppDB) where(tier, table string) (Database, string, error) {
	if !ValidTableName(table) {
		return nil, "", fmt.Errorf("%q is not a table name: lower case, a letter first, then letters, digits and underscores", table)
	}
	switch tier {
	case TierUser:
		if d.User == nil {
			return nil, "", fmt.Errorf("this person's store is not available")
		}
		return d.User, UserTable(d.Spec.Slug, table), nil
	case TierGlobal:
		if declared, _ := GlobalDeclared(d.Spec, table); !declared {
			return nil, "", fmt.Errorf("global table %q is not declared by the app (app.json global: [{\"table\": %q}])", table, table)
		}
		if d.Global == nil {
			return nil, "", fmt.Errorf("the app's store is not available")
		}
		return d.Global, SharedTable(d.Spec.Slug, table), nil
	}
	return nil, "", fmt.Errorf("%q is not a tier: user or global", tier)
}

// mayWrite says why this caller may not write a tier's table, "" when it may.
func (d AppDB) mayWrite(tier, table string) string {
	if d.ReadOnly {
		return "a data source reads the database; write from an action"
	}
	if tier == TierGlobal && d.Page {
		if _, page := GlobalDeclared(d.Spec, table); !page {
			return fmt.Sprintf("global table %q is written by the app's actions; the page may write it only where app.json opens it (\"write\": \"page\")", table)
		}
	}
	return ""
}

// mayChangeRow reports whether the caller may change or remove a global row:
// a script may (the app's own code decides); from the page, the person who
// wrote it, a manager or the owner.
func (d AppDB) mayChangeRow(row map[string]any) bool {
	if !d.Page || row == nil {
		return true
	}
	if d.Role == "owner" || d.Role == "manager" {
		return true
	}
	by, _ := row["by"].(string)
	return by == "" || by == d.Alias
}

// Get is one row's value: the object as stored, or the value a scalar row
// holds. ok is false when there is no such row.
func (d AppDB) Get(tier, table, key string) (any, bool, error) {
	db, tbl, err := d.where(tier, table)
	if err != nil {
		return nil, false, err
	}
	var row map[string]any
	if !db.Get(tbl, strings.TrimSpace(key), &row) {
		return nil, false, nil
	}
	return rowValue(row), true, nil
}

// rowValue is what get answers for row: the value of a scalar row, else the
// row.
func rowValue(row map[string]any) any {
	if s, _ := row[scalarMark].(bool); s {
		return row["value"]
	}
	return row
}

// Set stores value under key (a new key when key is ""), and answers the row
// as stored: an object keeps its fields, with id set to the key unless it
// already names it (an integer id 7 under key "7" stays 7, so an id ported
// from SQLite comes back as the number it was); any other value is held as
// {"id", "value"}. A row keeps its first created stamp; a
// global row is stamped with who wrote it and when.
func (d AppDB) Set(tier, table, key string, value any) (map[string]any, error) {
	db, tbl, err := d.where(tier, table)
	if err != nil {
		return nil, err
	}
	if why := d.mayWrite(tier, table); why != "" {
		return nil, NotAllowed{why}
	}
	key = strings.TrimSpace(key)
	if key == "" {
		key = NewRowID()
	}
	row, ok := value.(map[string]any)
	if ok {
		copied := make(map[string]any, len(row)+3)
		for k, v := range row {
			copied[k] = v
		}
		row = copied
	} else {
		row = map[string]any{"value": value, scalarMark: true}
	}
	if RowKey(row["id"]) != key {
		row["id"] = key
	}
	now := time.Now().UTC().Format(time.RFC3339)
	lock := userLock(d.UID, d.Spec.Slug)
	if tier == TierGlobal {
		lock = GlobalLock(d.Spec.Owner, d.Spec.Slug)
	}
	lock.Lock()
	defer lock.Unlock()
	var prior map[string]any
	had := db.Get(tbl, key, &prior)
	if had && prior["created"] != nil {
		row["created"] = prior["created"]
	} else if _, set := row["created"]; !set {
		row["created"] = now
	}
	row["updated"] = now
	if tier == TierGlobal {
		if had && !d.mayChangeRow(prior) {
			return nil, NotAllowed{fmt.Sprintf("that row of %q is someone else's: only whoever wrote it, a manager or the owner changes it", table)}
		}
		if b, _ := json.Marshal(row); len(b) > MaxGlobalRowBytes {
			return nil, fmt.Errorf("a row of %q is %d KiB: a global row is at most %d KiB", table, len(b)>>10, MaxGlobalRowBytes>>10)
		}
		if !had && len(db.Keys(tbl)) >= MaxGlobalRows {
			return nil, fmt.Errorf("global table %q holds %d rows: at most %d", table, MaxGlobalRows, MaxGlobalRows)
		}
		row["by"] = d.Alias
	}
	db.Set(tbl, key, row)
	d.changed(tier)
	out := make(map[string]any, len(row))
	for k, v := range row {
		if k != scalarMark {
			out[k] = v
		}
	}
	return out, nil
}

// Unset removes the row under key, which is no error when there is none.
func (d AppDB) Unset(tier, table, key string) error {
	db, tbl, err := d.where(tier, table)
	if err != nil {
		return err
	}
	if why := d.mayWrite(tier, table); why != "" {
		return NotAllowed{why}
	}
	key = strings.TrimSpace(key)
	if tier == TierGlobal {
		lock := GlobalLock(d.Spec.Owner, d.Spec.Slug)
		lock.Lock()
		defer lock.Unlock()
		var prior map[string]any
		if db.Get(tbl, key, &prior) && !d.mayChangeRow(prior) {
			return NotAllowed{fmt.Sprintf("that row of %q is someone else's: only whoever wrote it, a manager or the owner removes it", table)}
		}
	}
	db.Unset(tbl, key)
	d.changed(tier)
	return nil
}

// Keys is every key in a table, sorted.
func (d AppDB) Keys(tier, table string) ([]string, error) {
	db, tbl, err := d.where(tier, table)
	if err != nil {
		return nil, err
	}
	keys := db.Keys(tbl)
	sort.Strings(keys)
	return keys, nil
}

// Rows is every row in a table, oldest first by created, then by key, as
// records are listed: a list or a count reads them.
func (d AppDB) Rows(tier, table string) ([]map[string]any, error) {
	db, tbl, err := d.where(tier, table)
	if err != nil {
		return nil, err
	}
	var rows []map[string]any
	for _, k := range db.Keys(tbl) {
		var row map[string]any
		if db.Get(tbl, k, &row) && row != nil {
			delete(row, scalarMark)
			rows = append(rows, row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		ci, _ := rows[i]["created"].(string)
		cj, _ := rows[j]["created"].(string)
		if ci != cj {
			return ci < cj
		}
		return RowKey(rows[i]["id"]) < RowKey(rows[j]["id"])
	})
	return rows, nil
}

// RowKey is the key a row's id names: the id itself, or an integer id
// written as its digits. "" for an id that names no key.
func RowKey(id any) string {
	switch v := id.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case float64:
		if v == math.Trunc(v) && math.Abs(v) < 1e15 {
			return strconv.FormatInt(int64(v), 10)
		}
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	}
	return ""
}

// List is a table's rows as query asks for them (where, order, limit, after),
// and the key to pass as after for the next page.
func (d AppDB) List(tier, table, query string) ([]map[string]any, string, error) {
	rows, err := d.Rows(tier, table)
	if err != nil {
		return nil, "", err
	}
	q, err := recquery.Parse(query)
	if err != nil {
		return nil, "", err
	}
	return recquery.Run(rows, "id", q)
}

// Count is how many rows of a table meet where (a query's where, as JSON).
func (d AppDB) Count(tier, table, where string) (int, error) {
	rows, err := d.Rows(tier, table)
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(where) == "" {
		return len(rows), nil
	}
	q, err := recquery.Parse(`{"where": ` + where + `}`)
	if err != nil {
		return 0, err
	}
	q.Limit = recquery.MaxLimit
	n := 0
	for {
		page, next, err := recquery.Run(rows, "id", q)
		if err != nil {
			return 0, err
		}
		n += len(page)
		if next == "" {
			return n, nil
		}
		q.After = next
	}
}

// changed tells the host of a write to a tier.
func (d AppDB) changed(tier string) {
	if OnChange == nil {
		return
	}
	who := d.UID
	if tier == TierGlobal {
		who = ""
	}
	OnChange(d.Spec.Owner, d.Spec.Slug, who)
}

// NotAllowed is a write the caller may not make, told apart from a mistake in
// the call: the page answers it as forbidden.
type NotAllowed struct{ msg string }

func (e NotAllowed) Error() string { return e.msg }

// NewRowID is a fresh key for a row set with none.
func NewRowID() string { return strings.ReplaceAll(UUIDv4(), "-", "")[:16] }

// appDatabase is a run's gohort.database: the run's person's rows in their
// store (Records, the owner's DB on the owner's own run), the global tables
// in the owner's, as the person the run is for. A data source reads; an
// action writes as it goes.
func (j Job) appDatabase(kind string) func(op string, params map[string]any) (any, error) {
	return func(op string, p map[string]any) (any, error) {
		spec := AppSpec{Owner: j.Owner, Slug: j.Slug}
		if j.Spec != nil {
			spec = *j.Spec
		} else if loaded, ok := LoadAppSpec(j.Owner, j.Slug); ok {
			spec = loaded
		}
		if spec.Owner == "" {
			spec.Owner = j.Owner
		}
		user := j.Records
		if user == nil {
			user = j.DB
		}
		caller := strings.TrimSpace(j.Caller)
		if caller == "" {
			caller = j.Owner
		}
		d := AppDB{Spec: spec, User: user, Global: j.DB, UID: caller, Alias: CallerAlias(spec, caller),
			Role: spec.Role(caller), ReadOnly: kind != "action"}
		str := func(k string) string { v, _ := p[k].(string); return strings.TrimSpace(v) }
		tier, table, key := str("tier"), str("table"), str("key")
		asJSON := func(k string) string {
			if p[k] == nil {
				return ""
			}
			b, _ := json.Marshal(p[k])
			return string(b)
		}
		switch op {
		case "get":
			v, _, err := d.Get(tier, table, key)
			return v, err
		case "set":
			return d.Set(tier, table, key, p["value"])
		case "unset":
			return nil, d.Unset(tier, table, key)
		case "keys":
			return d.Keys(tier, table)
		case "list":
			rows, _, err := d.List(tier, table, asJSON("query"))
			return rows, err
		case "count":
			where := asJSON("where")
			if where == "{}" {
				where = ""
			}
			return d.Count(tier, table, where)
		}
		return nil, fmt.Errorf("no database call %q: get, set, unset, keys, list or count", op)
	}
}
