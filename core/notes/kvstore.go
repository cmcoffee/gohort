// Key-value store: exact entries an agent keeps for itself, in named lists, looked up
// by key.
//
// The third memory layer beside notes and memory. Notes are read whole on
// every run and are capped small, so they hold the playbook; memory is
// searched by meaning; key-value store entries are neither read whole nor searched:
// "have I replied to post 490a7b72" is a lookup in the list "replied", and the
// answer is the entry or nothing. They never ride the prompt, so they can run
// to thousands.
//
// The case that made it: a scheduled agent kept the posts it had handled in its
// task notes, the list grew past the notes' cap, and 13 of its 20 runs had
// their notes write refused. A list of handled ids is not running state; it is
// a key-value store, and a key-value store wants a key.
//
// Scoped exactly as notes are, by the same namespace: a task's entries at
// "task:<surface>:<owner>:<id>" in the store beside the task records, deleted
// with the task and kept when it parks; an agent's own at "agent:<id>" in its
// memory store.
//
// Inside a scope every entry is in a named list ("replied", "skip"), each its
// own kvlite table, as a database keeps its records in tables: a list is
// counted, paged and cleared without reading another, and each holds
// KVCap entries of its own, so a busy list never pushes out a quiet one.
// There is no unnamed list: naming one is choosing what kind of entry it is.
// The scope's first table, where entries set before lists existed still are,
// is the list "unsorted". An entry may carry an expiry, after which it reads
// as not there and is removed when next met.
//
// It was first called Tracked, then the Ledger (0.9.1324), and the Key-Value
// Store since 0.9.1396; its tables keep the first name (core_tracked/).
//
// See docs/design/kv-store.md.

package notes

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// KVTablePrefix names a scope's tables: the prefix and the namespace, and
// for a list other than KVUnsorted kvListSep and its name. Stored
// names, kept from when the layer was called Tracked: renaming them would
// strand the entries already written.
const KVTablePrefix = "core_tracked/"

// KVUnsorted is the list held in the scope's first table, where the
// entries set before lists existed are.
const KVUnsorted = "unsorted"

// kvListSep joins a scope's table and a list's name: a control character,
// so no namespace or list name can contain it and no table can be read as
// another's.
const kvListSep = "\x1e"

// KVCap is how many entries one list holds. Past it the oldest set (the
// expired first) are dropped, and the write that dropped them says how many:
// nobody has to prune, and nothing goes without a word.
const KVCap = 2000

// KVListCap is how many lists one scope may have: with KVCap each,
// what a scope can hold stays bounded.
const KVListCap = 20

// KVValueCap, KVKeyCap and KVListNameCap bound one entry, in
// characters. A value is a few words about the key ("replied 12-28", "skip: 3
// tries"), not a document; a document belongs in memory, where it can be
// searched.
const (
	KVValueCap    = 500
	KVKeyCap      = 200
	KVListNameCap = 40
)

// KVByPerson is By for an entry the owner set by hand.
const KVByPerson = "you"

// KVEntry is one entry.
type KVEntry struct {
	Key   string    `json:"key"`
	Value string    `json:"value"`
	Set   time.Time `json:"set"`
	// Expires, when set, is when the entry stops counting: after it the entry
	// reads as not there and is removed when next met. Zero never expires.
	Expires time.Time `json:"expires,omitempty"`
	// By is KVByPerson for an entry the owner set; empty for the agent.
	By string `json:"by,omitempty"`
	// Session is the conversation of the run that set it, when it had one.
	Session string `json:"session,omitempty"`
	// From is the scheduled task whose run set it; empty for a chat or the
	// owner. An agent's tasks share its key-value store, so this is how an entry
	// says which of them wrote it. It is not part of the key: an entry one
	// task set counts for every other.
	From string `json:"from,omitempty"`
}

// expired reports whether e no longer counts at now.
func (e KVEntry) expired(now time.Time) bool {
	return !e.Expires.IsZero() && !now.Before(e.Expires)
}

// KVStore is the slice of a database the layer uses; core's Database
// satisfies it.
type KVStore interface {
	Store
	Keys(table string) []string
	Drop(table string)
	Tables() []string
}

// KVList is one list of a scope and how many entries it holds.
type KVList struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// KVScope is one scope's entries: the store and namespace they live at.
type KVScope struct {
	DB KVStore
	NS string
}

// KVTable is namespace ns's first table, holding KVUnsorted; "" for
// none.
func KVTable(ns string) string {
	ns = strings.TrimSpace(ns)
	if ns == "" {
		return ""
	}
	return KVTablePrefix + ns
}

func (s KVScope) live() bool { return s.DB != nil && KVTable(s.NS) != "" }

// table is the table holding list, a name KVListName has made.
func (s KVScope) table(list string) string {
	base := KVTable(s.NS)
	if base == "" || list == KVUnsorted {
		return base
	}
	return base + kvListSep + list
}

var kvListNameRE = regexp.MustCompile(`^[a-z0-9_-]+$`)

// KVListName is list as it is kept, or an error saying what is wrong with
// it. Case is folded, so "Replied" and "replied" are one list. Every entry is
// in one: an empty name is refused.
func KVListName(list string) (string, error) {
	l := strings.ToLower(strings.TrimSpace(list))
	switch {
	case l == "":
		return "", fmt.Errorf("a list is required: a word or two for the kind of entry (replied, skip)")
	case len([]rune(l)) > KVListNameCap:
		return "", fmt.Errorf("list %q is over %d characters: a list's name is a word or two (replied, skip)", firstChars(l, 40), KVListNameCap)
	case !kvListNameRE.MatchString(l):
		return "", fmt.Errorf("list %q: a list's name is lowercase letters, digits, - and _ (replied, skip_for_now)", firstChars(l, 40))
	}
	return l, nil
}

// KVKey is key as it is stored, or an error saying what is wrong with it.
// Exact apart from the spaces around it: ids are case-sensitive.
func KVKey(key string) (string, error) {
	k := strings.TrimSpace(key)
	switch {
	case k == "":
		return "", fmt.Errorf("a key is empty")
	case strings.ContainsAny(k, "\r\n"):
		return "", fmt.Errorf("key %q has a line break in it: a key is one line", firstChars(k, 40))
	case len([]rune(k)) > KVKeyCap:
		return "", fmt.Errorf("key %q is %d characters, over %d: use the id, not a description", firstChars(k, 40), len([]rune(k)), KVKeyCap)
	}
	return k, nil
}

// listOf is the list table t holds for the scope, or false for a table not
// the scope's.
func (s KVScope) listOf(t string) (string, bool) {
	base := KVTable(s.NS)
	switch {
	case base == "":
		return "", false
	case t == base:
		return KVUnsorted, true
	case strings.HasPrefix(t, base+kvListSep):
		return strings.TrimPrefix(t, base+kvListSep), true
	}
	return "", false
}

// Lists are the scope's lists that hold anything, by name.
func (s KVScope) Lists() []KVList {
	if !s.live() {
		return nil
	}
	var out []KVList
	for _, t := range s.DB.Tables() {
		name, ok := s.listOf(t)
		if !ok {
			continue
		}
		if n := len(s.DB.Keys(t)); n > 0 {
			out = append(out, KVList{Name: name, Count: n})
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
func (s KVScope) Sweep(now time.Time) int {
	if !s.live() {
		return 0
	}
	n := 0
	for _, t := range s.DB.Tables() {
		if _, ok := s.listOf(t); !ok {
			continue
		}
		for _, k := range s.DB.Keys(t) {
			var e KVEntry
			if s.DB.Get(t, k, &e) && e.expired(now) {
				s.DB.Unset(t, k)
				n++
			}
		}
	}
	return n
}

// KVNamespaces are the namespaces db keeps a key-value store at, each once.
func KVNamespaces(db KVStore) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range db.Tables() {
		if !strings.HasPrefix(t, KVTablePrefix) {
			continue
		}
		ns := strings.TrimPrefix(t, KVTablePrefix)
		if i := strings.Index(ns, kvListSep); i >= 0 {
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

// SweepKVStores sweeps every key-value store db keeps, stopping early when ctx ends,
// and says how many expired entries it removed.
func SweepKVStores(ctx context.Context, db KVStore, now time.Time) int {
	n := 0
	for _, ns := range KVNamespaces(db) {
		if ctx.Err() != nil {
			break
		}
		n += KVScope{DB: db, NS: ns}.Sweep(now)
	}
	return n
}

// CountList is how many entries one list holds.
func (s KVScope) CountList(list string) int {
	l, err := KVListName(list)
	if err != nil || !s.live() {
		return 0
	}
	return len(s.DB.Keys(s.table(l)))
}

// Count is how many entries the scope holds, across its lists.
func (s KVScope) Count() int {
	n := 0
	for _, l := range s.Lists() {
		n += l.Count
	}
	return n
}

// Check returns the entries of list among keys that are set and not expired,
// by key. One found expired is removed.
func (s KVScope) Check(list string, keys []string, now time.Time) map[string]KVEntry {
	out := map[string]KVEntry{}
	l, err := KVListName(list)
	if err != nil || !s.live() {
		return out
	}
	table := s.table(l)
	for _, key := range keys {
		k, err := KVKey(key)
		if err != nil {
			continue
		}
		var e KVEntry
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
// (the expired first) when it would hold more than KVCap. A new list past
// KVListCap is refused, and nothing is written when any entry is
// refused, so a batch never half lands. Returns how many were dropped.
func (s KVScope) Set(list string, entries []KVEntry, now time.Time) (int, error) {
	if !s.live() {
		return 0, fmt.Errorf("nothing to keep entries in")
	}
	l, err := KVListName(list)
	if err != nil {
		return 0, err
	}
	if len(entries) == 0 {
		return 0, fmt.Errorf("no entries given")
	}
	if len(entries) > KVCap {
		return 0, fmt.Errorf("%d entries at once is over the %d a list holds", len(entries), KVCap)
	}
	clean := make([]KVEntry, 0, len(entries))
	for _, e := range entries {
		k, err := KVKey(e.Key)
		if err != nil {
			return 0, err
		}
		v := strings.TrimSpace(e.Value)
		if n := len([]rune(v)); n > KVValueCap {
			return 0, fmt.Errorf("the value for %q is %d characters, over %d: a value says a few words about its key; a document belongs in memory", firstChars(k, 40), n, KVValueCap)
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
		if lists := s.Lists(); len(lists) >= KVListCap {
			names := make([]string, 0, len(lists))
			for _, have := range lists {
				names = append(names, have.Name)
			}
			return 0, fmt.Errorf("list %q would be a new list, and %d is the most a scope keeps: use one of %s", l, KVListCap, strings.Join(names, ", "))
		}
	}
	for _, e := range clean {
		held[e.Key] = true
	}
	dropped := 0
	if over := len(held) - KVCap; over > 0 {
		writing := map[string]bool{}
		for _, e := range clean {
			writing[e.Key] = true
		}
		for _, old := range oldestKV(s.DB, table, writing, over, now) {
			s.DB.Unset(table, old)
			dropped++
		}
	}
	for _, e := range clean {
		s.DB.Set(table, e.Key, e)
	}
	return dropped, nil
}

// oldestKV is the n keys of table to drop first, leaving out keep: the
// expired, then the oldest set.
func oldestKV(db KVStore, table string, keep map[string]bool, n int, now time.Time) []string {
	var all []KVEntry
	for _, k := range db.Keys(table) {
		if keep[k] {
			continue
		}
		var e KVEntry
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
func (s KVScope) Remove(list string, keys []string, now time.Time) int {
	got := s.Check(list, keys, now)
	l, _ := KVListName(list)
	for k := range got {
		s.DB.Unset(s.table(l), k)
	}
	return len(got)
}

// KVQuery picks a page of one list's entries.
type KVQuery struct {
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
func (s KVScope) List(q KVQuery, now time.Time) ([]KVEntry, int) {
	l, err := KVListName(q.List)
	if err != nil || !s.live() {
		return nil, 0
	}
	table := s.table(l)
	search := strings.ToLower(strings.TrimSpace(q.Search))
	var all []KVEntry
	for _, k := range s.DB.Keys(table) {
		var e KVEntry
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
func (s KVScope) DropList(list string) {
	if l, err := KVListName(list); err == nil && s.live() {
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
func (s KVScope) Absorb(from KVScope, stamp string, now time.Time) (int, error) {
	if !s.live() || !from.live() {
		return 0, nil
	}
	moved := 0
	var left []string
	for _, l := range from.Lists() {
		src, dst := from.table(l.Name), s.table(l.Name)
		if len(s.DB.Keys(dst)) == 0 && len(s.Lists()) >= KVListCap {
			left = append(left, l.Name)
			continue
		}
		for _, k := range from.DB.Keys(src) {
			var e KVEntry
			if !from.DB.Get(src, k, &e) || e.expired(now) {
				continue
			}
			var have KVEntry
			if s.DB.Get(dst, k, &have) && have.Set.After(e.Set) {
				continue
			}
			if e.From == "" && e.By != KVByPerson {
				e.From = stamp
			}
			e.Key = k
			s.DB.Set(dst, k, e)
			moved++
		}
		if over := len(s.DB.Keys(dst)) - KVCap; over > 0 {
			for _, old := range oldestKV(s.DB, dst, nil, over, now) {
				s.DB.Unset(dst, old)
			}
		}
		from.DB.Drop(src)
	}
	if len(left) > 0 {
		return moved, fmt.Errorf("lists %s were left where they were: %d lists is the most a scope keeps", strings.Join(left, ", "), KVListCap)
	}
	return moved, nil
}

// Drop deletes every list of the scope, where its task is deleted.
func (s KVScope) Drop() {
	for _, l := range s.Lists() {
		s.DB.Drop(s.table(l.Name))
	}
}

// KVLine is the one line a scheduled run carries about its entries: how
// many, in which lists, and that they are looked up rather than read. The
// entries themselves never ride the prompt; the list names do, so a run
// reuses a list rather than starting a near-duplicate.
func KVLine(lists []KVList) string {
	if len(lists) == 0 {
		return "[Key-value store: nothing yet. kv_store keeps exact entries outside this prompt, in named lists of up to " + Thousands(KVCap) + " each: set one for each item handled (list replied, a post replied to; list skip, an id to skip), and check before acting on one.]"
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
	return fmt.Sprintf("[Key-value store: %s entries in %d %s (%s), kept outside this prompt: check the key-value store before acting on something you may have handled already.]",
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
