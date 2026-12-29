// Tracked: exact entries an agent keeps for itself, looked up by key.
//
// The third memory layer beside notes and memory. Notes are read whole on
// every run and are capped small, so they hold the playbook; memory is
// searched by meaning; tracked entries are neither read whole nor searched:
// "have I replied to post 490a7b72" is a lookup, and the answer is the entry
// or nothing. They never ride the prompt, so they can run to thousands.
//
// The case that made it: a scheduled agent kept the posts it had handled in its
// task notes, the list grew past the notes' cap, and 13 of its 20 runs had
// their notes write refused. A list of handled ids is not running state; it is
// a ledger, and a ledger wants a key.
//
// Scoped exactly as notes are, by the same namespace: a task's entries at
// "task:<surface>:<owner>:<id>" in the store beside the task records, deleted
// with the task and kept when it parks; an agent's own at "agent:<id>" in its
// memory store. One table per scope, so listing or dropping a scope never
// reads another's.
//
// See docs/design/tracked.md.

package notes

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// TrackedTablePrefix names a scope's table: the prefix and the namespace.
const TrackedTablePrefix = "core_tracked/"

// TrackedCap is how many entries one scope holds. Past it the oldest set are
// dropped, and the write that dropped them says how many: nobody has to prune,
// and nothing goes without a word.
const TrackedCap = 2000

// TrackedValueCap and TrackedKeyCap bound one entry, in characters. A value is
// a few words about the key ("replied 12-28", "skip: 3 tries"), not a
// document; a document belongs in memory, where it can be searched.
const (
	TrackedValueCap = 500
	TrackedKeyCap   = 200
)

// TrackedByPerson is By for an entry the owner set by hand.
const TrackedByPerson = "you"

// TrackedEntry is one entry.
type TrackedEntry struct {
	Key   string    `json:"key"`
	Value string    `json:"value"`
	Set   time.Time `json:"set"`
	// By is TrackedByPerson for an entry the owner set; empty for the agent.
	By string `json:"by,omitempty"`
	// Session is the conversation of the run that set it, when it had one.
	Session string `json:"session,omitempty"`
}

// TrackedStore is the slice of a database the layer uses; core's Database
// satisfies it.
type TrackedStore interface {
	Store
	Keys(table string) []string
	Drop(table string)
}

// TrackedTable is the table holding namespace ns's entries, "" for none.
func TrackedTable(ns string) string {
	ns = strings.TrimSpace(ns)
	if ns == "" {
		return ""
	}
	return TrackedTablePrefix + ns
}

// TrackedKey is key as it is stored, or an error saying what is wrong with it.
// Exact apart from the spaces around it: ids are case-sensitive.
func TrackedKey(key string) (string, error) {
	k := strings.TrimSpace(key)
	switch {
	case k == "":
		return "", fmt.Errorf("a key is empty")
	case strings.ContainsAny(k, "\r\n"):
		return "", fmt.Errorf("key %q has a line break in it: a key is one line", firstChars(k, 40))
	case len([]rune(k)) > TrackedKeyCap:
		return "", fmt.Errorf("key %q is %d characters, over %d: use the id, not a description", firstChars(k, 40), len([]rune(k)), TrackedKeyCap)
	}
	return k, nil
}

// CheckTracked returns the entries among keys that are set, by key.
func CheckTracked(db TrackedStore, ns string, keys []string) map[string]TrackedEntry {
	out := map[string]TrackedEntry{}
	table := TrackedTable(ns)
	if db == nil || table == "" {
		return out
	}
	for _, key := range keys {
		k, err := TrackedKey(key)
		if err != nil {
			continue
		}
		var e TrackedEntry
		if db.Get(table, k, &e) {
			out[k] = e
		}
	}
	return out
}

// SetTracked writes entries, each stamped now, and drops the oldest when the
// scope would hold more than TrackedCap. Nothing is written when any entry is
// refused, so a batch never half lands. Returns how many were dropped.
func SetTracked(db TrackedStore, ns string, entries []TrackedEntry, now time.Time) (int, error) {
	table := TrackedTable(ns)
	if db == nil || table == "" {
		return 0, fmt.Errorf("nothing to keep entries in")
	}
	if len(entries) == 0 {
		return 0, fmt.Errorf("no entries given")
	}
	if len(entries) > TrackedCap {
		return 0, fmt.Errorf("%d entries at once is over the %d a scope holds", len(entries), TrackedCap)
	}
	clean := make([]TrackedEntry, 0, len(entries))
	for _, e := range entries {
		k, err := TrackedKey(e.Key)
		if err != nil {
			return 0, err
		}
		v := strings.TrimSpace(e.Value)
		if n := len([]rune(v)); n > TrackedValueCap {
			return 0, fmt.Errorf("the value for %q is %d characters, over %d: a value says a few words about its key; a document belongs in memory", firstChars(k, 40), n, TrackedValueCap)
		}
		e.Key, e.Value, e.Set = k, v, now
		clean = append(clean, e)
	}
	held := map[string]bool{}
	for _, k := range db.Keys(table) {
		held[k] = true
	}
	adding := 0
	for _, e := range clean {
		if !held[e.Key] {
			held[e.Key] = true
			adding++
		}
	}
	dropped := 0
	if over := len(held) - TrackedCap; over > 0 {
		writing := map[string]bool{}
		for _, e := range clean {
			writing[e.Key] = true
		}
		for _, old := range oldestTracked(db, table, writing, over) {
			db.Unset(table, old)
			dropped++
		}
	}
	for _, e := range clean {
		db.Set(table, e.Key, e)
	}
	return dropped, nil
}

// oldestTracked is the n oldest keys in table, by when each was set, leaving
// out keep.
func oldestTracked(db TrackedStore, table string, keep map[string]bool, n int) []string {
	var all []TrackedEntry
	for _, k := range db.Keys(table) {
		if keep[k] {
			continue
		}
		var e TrackedEntry
		if db.Get(table, k, &e) {
			e.Key = k
			all = append(all, e)
		}
	}
	sort.Slice(all, func(i, j int) bool {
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

// RemoveTracked unsets keys, returning how many were set.
func RemoveTracked(db TrackedStore, ns string, keys []string) int {
	got := CheckTracked(db, ns, keys)
	table := TrackedTable(ns)
	for k := range got {
		db.Unset(table, k)
	}
	return len(got)
}

// ListTracked is a page of the scope's entries, newest set first, those whose
// key starts with prefix, and how many match in all. A search, when given,
// keeps the entries whose key or value contains it, case ignored.
func ListTracked(db TrackedStore, ns, prefix, search string, offset, limit int) ([]TrackedEntry, int) {
	table := TrackedTable(ns)
	if db == nil || table == "" {
		return nil, 0
	}
	search = strings.ToLower(strings.TrimSpace(search))
	var all []TrackedEntry
	for _, k := range db.Keys(table) {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		var e TrackedEntry
		if !db.Get(table, k, &e) {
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
	if offset < 0 {
		offset = 0
	}
	if offset >= total {
		return nil, total
	}
	all = all[offset:]
	if limit > 0 && limit < len(all) {
		all = all[:limit]
	}
	return all, total
}

// CountTracked is how many entries the scope holds.
func CountTracked(db TrackedStore, ns string) int {
	table := TrackedTable(ns)
	if db == nil || table == "" {
		return 0
	}
	return len(db.Keys(table))
}

// DropTracked deletes the scope's entries, where its task is deleted.
func DropTracked(db TrackedStore, ns string) {
	if table := TrackedTable(ns); db != nil && table != "" {
		db.Drop(table)
	}
}

// TrackedLine is the one line a scheduled run carries about its entries: how
// many, and that they are looked up rather than read. The entries themselves
// never ride the prompt.
func TrackedLine(n int) string {
	if n <= 0 {
		return "[Tracked: nothing yet. track keeps exact entries outside this prompt, as many as " + groupThousands(TrackedCap) + ": set one for each item handled (a post replied to, an id to skip), and check before acting on one.]"
	}
	return fmt.Sprintf("[Tracked: %s of %s entries, kept outside this prompt: check with track before acting on something you may have handled already.]", groupThousands(n), groupThousands(TrackedCap))
}

// groupThousands writes n with a comma between each three digits.
func groupThousands(n int) string {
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
