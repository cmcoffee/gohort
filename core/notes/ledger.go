// Ledger: exact entries an agent keeps for itself, in named lists, looked up
// by key.
//
// The third memory layer beside notes and memory. Notes are read whole on
// every run and are capped small, so they hold the playbook; memory is
// searched by meaning; ledger entries are neither read whole nor searched:
// "have I replied to post 490a7b72" is a lookup in the list "replied", and the
// answer is the entry or nothing. They never ride the prompt, so they can run
// to thousands.
//
// The case that made it: a scheduled agent kept the posts it had handled in its
// task notes, the list grew past the notes' cap, and 13 of its 20 runs had
// their notes write refused. A list of handled ids is not running state; it is
// a ledger, and a ledger wants a key.
//
// Scoped exactly as notes are, by the same namespace: a task's entries at
// "task:<surface>:<owner>:<id>" in the store beside the task records, deleted
// with the task and kept when it parks; an agent's own at "agent:<id>" in its
// memory store.
//
// Inside a scope every entry is in a named list ("replied", "skip"), each its
// own kvlite table, as a database keeps its records in tables: a list is
// counted, paged and cleared without reading another, and each holds
// LedgerCap entries of its own, so a busy list never pushes out a quiet one.
// There is no unnamed list: naming one is choosing what kind of entry it is.
// The scope's first table, where entries set before lists existed still are,
// is the list "unsorted". An entry may carry an expiry, after which it reads
// as not there and is removed when next met.
//
// It was first called Tracked, and its tables keep that name.
//
// See docs/design/ledger.md.

package notes

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// LedgerTablePrefix names a scope's tables: the prefix and the namespace, and
// for a list other than LedgerUnsorted ledgerListSep and its name. Stored
// names, kept from when the layer was called Tracked: renaming them would
// strand the entries already written.
const LedgerTablePrefix = "core_tracked/"

// LedgerUnsorted is the list held in the scope's first table, where the
// entries set before lists existed are.
const LedgerUnsorted = "unsorted"

// ledgerListSep joins a scope's table and a list's name: a control character,
// so no namespace or list name can contain it and no table can be read as
// another's.
const ledgerListSep = "\x1e"

// LedgerCap is how many entries one list holds. Past it the oldest set (the
// expired first) are dropped, and the write that dropped them says how many:
// nobody has to prune, and nothing goes without a word.
const LedgerCap = 2000

// LedgerListCap is how many lists one scope may have: with LedgerCap each,
// what a scope can hold stays bounded.
const LedgerListCap = 20

// LedgerValueCap, LedgerKeyCap and LedgerListNameCap bound one entry, in
// characters. A value is a few words about the key ("replied 12-28", "skip: 3
// tries"), not a document; a document belongs in memory, where it can be
// searched.
const (
	LedgerValueCap    = 500
	LedgerKeyCap      = 200
	LedgerListNameCap = 40
)

// LedgerByPerson is By for an entry the owner set by hand.
const LedgerByPerson = "you"

// LedgerEntry is one entry.
type LedgerEntry struct {
	Key   string    `json:"key"`
	Value string    `json:"value"`
	Set   time.Time `json:"set"`
	// Expires, when set, is when the entry stops counting: after it the entry
	// reads as not there and is removed when next met. Zero never expires.
	Expires time.Time `json:"expires,omitempty"`
	// By is LedgerByPerson for an entry the owner set; empty for the agent.
	By string `json:"by,omitempty"`
	// Session is the conversation of the run that set it, when it had one.
	Session string `json:"session,omitempty"`
	// From is the scheduled task whose run set it; empty for a chat or the
	// owner. An agent's tasks share its ledger, so this is how an entry
	// says which of them wrote it. It is not part of the key: an entry one
	// task set counts for every other.
	From string `json:"from,omitempty"`
}

// expired reports whether e no longer counts at now.
func (e LedgerEntry) expired(now time.Time) bool {
	return !e.Expires.IsZero() && !now.Before(e.Expires)
}

// LedgerStore is the slice of a database the layer uses; core's Database
// satisfies it.
type LedgerStore interface {
	Store
	Keys(table string) []string
	Drop(table string)
	Tables() []string
}

// LedgerList is one list of a scope and how many entries it holds.
type LedgerList struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// LedgerScope is one scope's entries: the store and namespace they live at.
type LedgerScope struct {
	DB LedgerStore
	NS string
}

// LedgerTable is namespace ns's first table, holding LedgerUnsorted; "" for
// none.
func LedgerTable(ns string) string {
	ns = strings.TrimSpace(ns)
	if ns == "" {
		return ""
	}
	return LedgerTablePrefix + ns
}

func (s LedgerScope) live() bool { return s.DB != nil && LedgerTable(s.NS) != "" }

// table is the table holding list, a name LedgerListName has made.
func (s LedgerScope) table(list string) string {
	base := LedgerTable(s.NS)
	if base == "" || list == LedgerUnsorted {
		return base
	}
	return base + ledgerListSep + list
}

var ledgerListNameRE = regexp.MustCompile(`^[a-z0-9_-]+$`)

// LedgerListName is list as it is kept, or an error saying what is wrong with
// it. Case is folded, so "Replied" and "replied" are one list. Every entry is
// in one: an empty name is refused.
func LedgerListName(list string) (string, error) {
	l := strings.ToLower(strings.TrimSpace(list))
	switch {
	case l == "":
		return "", fmt.Errorf("a list is required: a word or two for the kind of entry (replied, skip)")
	case len([]rune(l)) > LedgerListNameCap:
		return "", fmt.Errorf("list %q is over %d characters: a list's name is a word or two (replied, skip)", firstChars(l, 40), LedgerListNameCap)
	case !ledgerListNameRE.MatchString(l):
		return "", fmt.Errorf("list %q: a list's name is lowercase letters, digits, - and _ (replied, skip_for_now)", firstChars(l, 40))
	}
	return l, nil
}

// LedgerKey is key as it is stored, or an error saying what is wrong with it.
// Exact apart from the spaces around it: ids are case-sensitive.
func LedgerKey(key string) (string, error) {
	k := strings.TrimSpace(key)
	switch {
	case k == "":
		return "", fmt.Errorf("a key is empty")
	case strings.ContainsAny(k, "\r\n"):
		return "", fmt.Errorf("key %q has a line break in it: a key is one line", firstChars(k, 40))
	case len([]rune(k)) > LedgerKeyCap:
		return "", fmt.Errorf("key %q is %d characters, over %d: use the id, not a description", firstChars(k, 40), len([]rune(k)), LedgerKeyCap)
	}
	return k, nil
}

// listOf is the list table t holds for the scope, or false for a table not
// the scope's.
func (s LedgerScope) listOf(t string) (string, bool) {
	base := LedgerTable(s.NS)
	switch {
	case base == "":
		return "", false
	case t == base:
		return LedgerUnsorted, true
	case strings.HasPrefix(t, base+ledgerListSep):
		return strings.TrimPrefix(t, base+ledgerListSep), true
	}
	return "", false
}

// Lists are the scope's lists that hold anything, by name.
func (s LedgerScope) Lists() []LedgerList {
	if !s.live() {
		return nil
	}
	var out []LedgerList
	for _, t := range s.DB.Tables() {
		name, ok := s.listOf(t)
		if !ok {
			continue
		}
		if n := len(s.DB.Keys(t)); n > 0 {
			out = append(out, LedgerList{Name: name, Count: n})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Sweep removes the scope's expired entries, in every list, and says how
// many. An expired entry already reads as not there; until it is met (a
// check, a listing, a full list making room) it is still stored and still
// counted, so the counts a prompt and the editor show ran high. The nightly
// memory pass sweeps every scope.
func (s LedgerScope) Sweep(now time.Time) int {
	if !s.live() {
		return 0
	}
	n := 0
	for _, t := range s.DB.Tables() {
		if _, ok := s.listOf(t); !ok {
			continue
		}
		for _, k := range s.DB.Keys(t) {
			var e LedgerEntry
			if s.DB.Get(t, k, &e) && e.expired(now) {
				s.DB.Unset(t, k)
				n++
			}
		}
	}
	return n
}

// LedgerNamespaces are the namespaces db keeps a ledger at, each once.
func LedgerNamespaces(db LedgerStore) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range db.Tables() {
		if !strings.HasPrefix(t, LedgerTablePrefix) {
			continue
		}
		ns := strings.TrimPrefix(t, LedgerTablePrefix)
		if i := strings.Index(ns, ledgerListSep); i >= 0 {
			ns = ns[:i]
		}
		if ns != "" && !seen[ns] {
			seen[ns] = true
			out = append(out, ns)
		}
	}
	sort.Strings(out)
	return out
}

// SweepLedgers sweeps every ledger db keeps, stopping early when ctx ends,
// and says how many expired entries it removed.
func SweepLedgers(ctx context.Context, db LedgerStore, now time.Time) int {
	n := 0
	for _, ns := range LedgerNamespaces(db) {
		if ctx.Err() != nil {
			break
		}
		n += LedgerScope{DB: db, NS: ns}.Sweep(now)
	}
	return n
}

// CountList is how many entries one list holds.
func (s LedgerScope) CountList(list string) int {
	l, err := LedgerListName(list)
	if err != nil || !s.live() {
		return 0
	}
	return len(s.DB.Keys(s.table(l)))
}

// Count is how many entries the scope holds, across its lists.
func (s LedgerScope) Count() int {
	n := 0
	for _, l := range s.Lists() {
		n += l.Count
	}
	return n
}

// Check returns the entries of list among keys that are set and not expired,
// by key. One found expired is removed.
func (s LedgerScope) Check(list string, keys []string, now time.Time) map[string]LedgerEntry {
	out := map[string]LedgerEntry{}
	l, err := LedgerListName(list)
	if err != nil || !s.live() {
		return out
	}
	table := s.table(l)
	for _, key := range keys {
		k, err := LedgerKey(key)
		if err != nil {
			continue
		}
		var e LedgerEntry
		if !s.DB.Get(table, k, &e) {
			continue
		}
		if e.expired(now) {
			s.DB.Unset(table, k)
			continue
		}
		e.Key = k
		out[k] = e
	}
	return out
}

// Set writes entries to list, each stamped now, and drops the list's oldest
// (the expired first) when it would hold more than LedgerCap. A new list past
// LedgerListCap is refused, and nothing is written when any entry is
// refused, so a batch never half lands. Returns how many were dropped.
func (s LedgerScope) Set(list string, entries []LedgerEntry, now time.Time) (int, error) {
	if !s.live() {
		return 0, fmt.Errorf("nothing to keep entries in")
	}
	l, err := LedgerListName(list)
	if err != nil {
		return 0, err
	}
	if len(entries) == 0 {
		return 0, fmt.Errorf("no entries given")
	}
	if len(entries) > LedgerCap {
		return 0, fmt.Errorf("%d entries at once is over the %d a list holds", len(entries), LedgerCap)
	}
	clean := make([]LedgerEntry, 0, len(entries))
	for _, e := range entries {
		k, err := LedgerKey(e.Key)
		if err != nil {
			return 0, err
		}
		v := strings.TrimSpace(e.Value)
		if n := len([]rune(v)); n > LedgerValueCap {
			return 0, fmt.Errorf("the value for %q is %d characters, over %d: a value says a few words about its key; a document belongs in memory", firstChars(k, 40), n, LedgerValueCap)
		}
		e.Key, e.Value, e.Set = k, v, now
		clean = append(clean, e)
	}
	table := s.table(l)
	held := map[string]bool{}
	for _, k := range s.DB.Keys(table) {
		held[k] = true
	}
	if len(held) == 0 {
		if lists := s.Lists(); len(lists) >= LedgerListCap {
			names := make([]string, 0, len(lists))
			for _, have := range lists {
				names = append(names, have.Name)
			}
			return 0, fmt.Errorf("list %q would be a new list, and %d is the most a scope keeps: use one of %s", l, LedgerListCap, strings.Join(names, ", "))
		}
	}
	for _, e := range clean {
		held[e.Key] = true
	}
	dropped := 0
	if over := len(held) - LedgerCap; over > 0 {
		writing := map[string]bool{}
		for _, e := range clean {
			writing[e.Key] = true
		}
		for _, old := range oldestLedger(s.DB, table, writing, over, now) {
			s.DB.Unset(table, old)
			dropped++
		}
	}
	for _, e := range clean {
		s.DB.Set(table, e.Key, e)
	}
	return dropped, nil
}

// oldestLedger is the n keys of table to drop first, leaving out keep: the
// expired, then the oldest set.
func oldestLedger(db LedgerStore, table string, keep map[string]bool, n int, now time.Time) []string {
	var all []LedgerEntry
	for _, k := range db.Keys(table) {
		if keep[k] {
			continue
		}
		var e LedgerEntry
		if db.Get(table, k, &e) {
			e.Key = k
			all = append(all, e)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if a, b := all[i].expired(now), all[j].expired(now); a != b {
			return a
		}
		if !all[i].Set.Equal(all[j].Set) {
			return all[i].Set.Before(all[j].Set)
		}
		return all[i].Key < all[j].Key
	})
	if n > len(all) {
		n = len(all)
	}
	out := make([]string, n)
	for i := range out {
		out[i] = all[i].Key
	}
	return out
}

// Remove unsets keys of list, returning how many were set.
func (s LedgerScope) Remove(list string, keys []string, now time.Time) int {
	got := s.Check(list, keys, now)
	l, _ := LedgerListName(list)
	for k := range got {
		s.DB.Unset(s.table(l), k)
	}
	return len(got)
}

// LedgerQuery picks a page of one list's entries.
type LedgerQuery struct {
	List string
	// Prefix keeps the keys that start with it.
	Prefix string
	// Search, when given, keeps the entries whose key or value contains it,
	// case ignored.
	Search        string
	Offset, Limit int
}

// List is a page of one list's entries, newest set first, and how many match
// in all. The expired it meets are removed and not counted.
func (s LedgerScope) List(q LedgerQuery, now time.Time) ([]LedgerEntry, int) {
	l, err := LedgerListName(q.List)
	if err != nil || !s.live() {
		return nil, 0
	}
	table := s.table(l)
	search := strings.ToLower(strings.TrimSpace(q.Search))
	var all []LedgerEntry
	for _, k := range s.DB.Keys(table) {
		var e LedgerEntry
		if !s.DB.Get(table, k, &e) {
			continue
		}
		if e.expired(now) {
			s.DB.Unset(table, k)
			continue
		}
		if !strings.HasPrefix(k, q.Prefix) {
			continue
		}
		e.Key = k
		if search != "" && !strings.Contains(strings.ToLower(e.Key), search) && !strings.Contains(strings.ToLower(e.Value), search) {
			continue
		}
		all = append(all, e)
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].Set.Equal(all[j].Set) {
			return all[i].Set.After(all[j].Set)
		}
		return all[i].Key < all[j].Key
	})
	total := len(all)
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	if offset >= total {
		return nil, total
	}
	all = all[offset:]
	if q.Limit > 0 && q.Limit < len(all) {
		all = all[:q.Limit]
	}
	return all, total
}

// DropList deletes one list.
func (s LedgerScope) DropList(list string) {
	if l, err := LedgerListName(list); err == nil && s.live() {
		s.DB.Drop(s.table(l))
	}
}

// Absorb moves every live entry of from into s, list by list, keeping when
// each was set, and says how many it moved. An entry s already holds under the
// same key, set later, stays as it is. stamp fills From on an entry that has
// none and was not the owner's. A list that would pass s's list cap stays in
// from and is named in the error; every other list is emptied from from, so
// calling it again finishes the rest. A list over its entry cap keeps its
// newest.
func (s LedgerScope) Absorb(from LedgerScope, stamp string, now time.Time) (int, error) {
	if !s.live() || !from.live() {
		return 0, nil
	}
	moved := 0
	var left []string
	for _, l := range from.Lists() {
		src, dst := from.table(l.Name), s.table(l.Name)
		if len(s.DB.Keys(dst)) == 0 && len(s.Lists()) >= LedgerListCap {
			left = append(left, l.Name)
			continue
		}
		for _, k := range from.DB.Keys(src) {
			var e LedgerEntry
			if !from.DB.Get(src, k, &e) || e.expired(now) {
				continue
			}
			var have LedgerEntry
			if s.DB.Get(dst, k, &have) && have.Set.After(e.Set) {
				continue
			}
			if e.From == "" && e.By != LedgerByPerson {
				e.From = stamp
			}
			e.Key = k
			s.DB.Set(dst, k, e)
			moved++
		}
		if over := len(s.DB.Keys(dst)) - LedgerCap; over > 0 {
			for _, old := range oldestLedger(s.DB, dst, nil, over, now) {
				s.DB.Unset(dst, old)
			}
		}
		from.DB.Drop(src)
	}
	if len(left) > 0 {
		return moved, fmt.Errorf("lists %s were left where they were: %d lists is the most a scope keeps", strings.Join(left, ", "), LedgerListCap)
	}
	return moved, nil
}

// Drop deletes every list of the scope, where its task is deleted.
func (s LedgerScope) Drop() {
	for _, l := range s.Lists() {
		s.DB.Drop(s.table(l.Name))
	}
}

// LedgerLine is the one line a scheduled run carries about its entries: how
// many, in which lists, and that they are looked up rather than read. The
// entries themselves never ride the prompt; the list names do, so a run
// reuses a list rather than starting a near-duplicate.
func LedgerLine(lists []LedgerList) string {
	if len(lists) == 0 {
		return "[Ledger: nothing yet. ledger keeps exact entries outside this prompt, in named lists of up to " + Thousands(LedgerCap) + " each: set one for each item handled (list replied, a post replied to; list skip, an id to skip), and check before acting on one.]"
	}
	total := 0
	parts := make([]string, 0, len(lists))
	for _, l := range lists {
		total += l.Count
		parts = append(parts, l.Name+" "+Thousands(l.Count))
	}
	noun := "lists"
	if len(lists) == 1 {
		noun = "list"
	}
	return fmt.Sprintf("[Ledger: %s entries in %d %s (%s), kept outside this prompt: check the ledger before acting on something you may have handled already.]",
		Thousands(total), len(lists), noun, strings.Join(parts, "; "))
}

// Thousands writes n with a comma between each three digits: 2,000.
func Thousands(n int) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// firstChars is s cut to n characters, marked "..." when it was cut.
func firstChars(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
