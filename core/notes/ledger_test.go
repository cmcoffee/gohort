package notes

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

const taskNS = "task:standing:dale:engage"

func scopeOf(db LedgerStore, ns string) LedgerScope { return LedgerScope{DB: db, NS: ns} }

// An entry is found by its exact key in its own list and by nothing else, and
// each scope sees only its own.
func TestALedgerEntryIsFoundByItsKey(t *testing.T) {
	db := newMemStore()
	s := scopeOf(db, taskNS)
	now := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
	if _, err := s.Set("unsorted", []LedgerEntry{{Key: " post:490a7b72 ", Value: "replied"}, {Key: "post:11", Value: "skip: 3 tries", By: LedgerByPerson}}, now); err != nil {
		t.Fatal(err)
	}
	got := s.Check("unsorted", []string{"post:490a7b72", "POST:490A7B72", "post:99"}, now)
	if len(got) != 1 || got["post:490a7b72"].Value != "replied" || !got["post:490a7b72"].Set.Equal(now) {
		t.Errorf("check: %+v", got)
	}
	if e := s.Check("unsorted", []string{"post:11"}, now)["post:11"]; e.By != LedgerByPerson {
		t.Errorf("who set it was lost: %+v", e)
	}
	if other := scopeOf(db, "task:standing:dale:other").Check("unsorted", []string{"post:490a7b72"}, now); len(other) != 0 {
		t.Errorf("another scope saw this one's entry: %+v", other)
	}
	if n := s.Remove("unsorted", []string{"post:11", "post:none"}, now); n != 1 || s.Count() != 1 {
		t.Errorf("remove: %d, left %d", n, s.Count())
	}
	s.Drop()
	if s.Count() != 0 {
		t.Error("the scope outlived its drop")
	}
}

// A batch with one bad entry writes none of it, and the refusal says which.
func TestABadEntryRefusesTheWholeBatch(t *testing.T) {
	db := newMemStore()
	s := scopeOf(db, taskNS)
	now := time.Now()
	for _, c := range []struct {
		e    LedgerEntry
		want string
	}{
		{LedgerEntry{Key: "  "}, "a key is empty"},
		{LedgerEntry{Key: "a\nb"}, "line break"},
		{LedgerEntry{Key: strings.Repeat("k", LedgerKeyCap+1)}, fmt.Sprintf("over %d", LedgerKeyCap)},
		{LedgerEntry{Key: "big", Value: strings.Repeat("v", LedgerValueCap+1)}, "belongs in memory"},
	} {
		_, err := s.Set("unsorted", []LedgerEntry{{Key: "fine", Value: "ok"}, c.e}, now)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v", c.e.Key, err)
		}
	}
	if s.Count() != 0 {
		t.Error("a refused batch half landed")
	}
	if _, err := scopeOf(db, "").Set("unsorted", []LedgerEntry{{Key: "k"}}, now); err == nil {
		t.Error("written with no scope")
	}
}

// Past the cap a list's oldest go, never one being written, and the write
// says how many; another list is not touched.
func TestAFullListDropsItsOldest(t *testing.T) {
	db := newMemStore()
	s := scopeOf(db, taskNS)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	batch := make([]LedgerEntry, LedgerCap)
	for i := range batch {
		batch[i] = LedgerEntry{Key: fmt.Sprintf("k%04d", i)}
	}
	if _, err := s.Set("skip", []LedgerEntry{{Key: "old-skip"}}, base.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if dropped, err := s.Set("replied", batch[:10], base); err != nil || dropped != 0 {
		t.Fatal(dropped, err)
	}
	if dropped, err := s.Set("replied", batch[10:], base.Add(time.Hour)); err != nil || dropped != 0 {
		t.Fatal(dropped, err)
	}
	// k0000 is rewritten, so it is new again; three new keys push out the
	// three oldest left: k0001, k0002, k0003.
	dropped, err := s.Set("replied", []LedgerEntry{{Key: "k0000"}, {Key: "n1"}, {Key: "n2"}, {Key: "n3"}}, base.Add(2*time.Hour))
	if err != nil || dropped != 3 {
		t.Fatalf("dropped %d, %v", dropped, err)
	}
	if s.Count() != LedgerCap+1 {
		t.Errorf("holds %d", s.Count())
	}
	got := s.Check("replied", []string{"k0000", "k0001", "k0002", "k0003", "k0004", "n3"}, base)
	for _, k := range []string{"k0000", "k0004", "n3"} {
		if _, ok := got[k]; !ok {
			t.Errorf("%s was dropped", k)
		}
	}
	for _, k := range []string{"k0001", "k0002", "k0003"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s, among the oldest, was kept", k)
		}
	}
	if len(s.Check("skip", []string{"old-skip"}, base)) != 1 {
		t.Error("a full list pushed out another list's entry")
	}
}

// Lists are kept apart: the same key in two lists is two entries, a name is
// folded to lowercase, and a bad name is refused.
func TestListsKeepTheirEntriesApart(t *testing.T) {
	db := newMemStore()
	s := scopeOf(db, taskNS)
	now := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
	s.Set("Replied", []LedgerEntry{{Key: "post:1", Value: "replied"}}, now)
	s.Set("skip", []LedgerEntry{{Key: "post:1", Value: "3 tries"}, {Key: "post:2"}}, now)
	s.Set("unsorted", []LedgerEntry{{Key: "legacy"}}, now)
	if e := s.Check("replied", []string{"post:1"}, now)["post:1"]; e.Value != "replied" {
		t.Errorf("replied: %+v", e)
	}
	if e := s.Check("skip", []string{"post:1"}, now)["post:1"]; e.Value != "3 tries" {
		t.Errorf("skip: %+v", e)
	}
	if len(s.Check("unsorted", []string{"post:1"}, now)) != 0 {
		t.Error("unsorted saw a named list's entry")
	}
	lists := s.Lists()
	if fmt.Sprint(lists) != "[{replied 1} {skip 2} {unsorted 1}]" {
		t.Errorf("lists: %v", lists)
	}
	// unsorted is the scope's first table, where entries from before lists are.
	if !db.Get(LedgerTable(taskNS), "legacy", new(LedgerEntry)) {
		t.Error("unsorted is not the first table")
	}
	for _, bad := range []string{"", "  ", "has space", "semi;colon", strings.Repeat("x", LedgerListNameCap+1)} {
		if _, err := s.Set(bad, []LedgerEntry{{Key: "k"}}, now); err == nil {
			t.Errorf("list %q was taken", bad)
		}
	}
	s.DropList("skip")
	if fmt.Sprint(s.Lists()) != "[{replied 1} {unsorted 1}]" {
		t.Errorf("after dropping skip: %v", s.Lists())
	}
}

// A scope keeps at most LedgerListCap lists: a new one past that is refused,
// naming those there, while writing to one already there still works.
func TestANewListPastTheCapIsRefused(t *testing.T) {
	db := newMemStore()
	s := scopeOf(db, taskNS)
	now := time.Now()
	for i := 0; i < LedgerListCap; i++ {
		if _, err := s.Set(fmt.Sprintf("l%02d", i), []LedgerEntry{{Key: "k"}}, now); err != nil {
			t.Fatal(i, err)
		}
	}
	_, err := s.Set("one-more", []LedgerEntry{{Key: "k"}}, now)
	if err == nil || !strings.Contains(err.Error(), "use one of l00, l01") {
		t.Fatalf("a list past the cap: %v", err)
	}
	if _, err := s.Set("l07", []LedgerEntry{{Key: "k2"}}, now); err != nil {
		t.Errorf("a list already there was refused: %v", err)
	}
}

// An expired entry reads as not there and is removed when met; when a list is
// full the expired go before the oldest.
func TestAnExpiredEntryIsGone(t *testing.T) {
	db := newMemStore()
	s := scopeOf(db, taskNS)
	now := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
	s.Set("skip", []LedgerEntry{{Key: "brief", Expires: now.Add(time.Hour)}, {Key: "forever"}}, now)
	later := now.Add(2 * time.Hour)
	if got := s.Check("skip", []string{"brief", "forever"}, now); len(got) != 2 {
		t.Errorf("before it expired: %+v", got)
	}
	if got := s.Check("skip", []string{"brief", "forever"}, later); len(got) != 1 || got["forever"].Key != "forever" {
		t.Errorf("after it expired: %+v", got)
	}
	if n := len(db.Keys(s.table("skip"))); n != 1 {
		t.Errorf("the expired entry was left in the store: %d keys", n)
	}
	s.Set("skip", []LedgerEntry{{Key: "brief2", Expires: now.Add(time.Hour)}}, now)
	if page, total := s.List(LedgerQuery{List: "skip"}, later); total != 1 || page[0].Key != "forever" {
		t.Errorf("list after expiry: %d %+v", total, page)
	}

	// Full: the one expired goes before the one set first.
	full := scopeOf(newMemStore(), taskNS)
	batch := make([]LedgerEntry, LedgerCap)
	for i := range batch {
		batch[i] = LedgerEntry{Key: fmt.Sprintf("k%04d", i)}
	}
	batch[LedgerCap-1].Expires = now.Add(time.Minute)
	full.Set("unsorted", batch, now)
	dropped, _ := full.Set("unsorted", []LedgerEntry{{Key: "new"}}, later)
	if got := full.Check("unsorted", []string{"k0000", "new"}, later); dropped != 1 || len(got) != 2 {
		t.Errorf("dropped %d, kept %+v: the oldest went instead of the expired", dropped, got)
	}
}

// A list is newest first, narrowed by a key prefix or a search of key and
// value, a page at a time, with the total that matched.
func TestALedgerListIsNewestFirst(t *testing.T) {
	db := newMemStore()
	s := scopeOf(db, taskNS)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i, e := range []LedgerEntry{{Key: "post:1", Value: "replied"}, {Key: "user:ann", Value: "muted"}, {Key: "post:2", Value: "skip"}, {Key: "post:3", Value: "replied twice"}} {
		s.Set("unsorted", []LedgerEntry{e}, base.Add(time.Duration(i)*time.Minute))
	}
	page, total := s.List(LedgerQuery{List: "unsorted", Prefix: "post:", Limit: 2}, base)
	if total != 3 || len(page) != 2 || page[0].Key != "post:3" || page[1].Key != "post:2" {
		t.Errorf("first page: %d %+v", total, page)
	}
	if page, _ := s.List(LedgerQuery{List: "unsorted", Prefix: "post:", Offset: 2, Limit: 2}, base); len(page) != 1 || page[0].Key != "post:1" {
		t.Errorf("second page: %+v", page)
	}
	if page, total := s.List(LedgerQuery{List: "unsorted", Search: "REPLIED"}, base); total != 2 || page[0].Key != "post:3" {
		t.Errorf("search: %d %+v", total, page)
	}
	if page, total := s.List(LedgerQuery{List: "unsorted", Search: "ann"}, base); total != 1 || page[0].Value != "muted" {
		t.Errorf("search by key: %d %+v", total, page)
	}
}

// The run's one line says how many, in which lists, and that they are looked
// up; with none it says what they are for.
func TestTheLedgerLineSaysHowManyAndHowToReachThem(t *testing.T) {
	if got := LedgerLine([]LedgerList{{Name: "replied", Count: 1300}, {Name: "unsorted", Count: 12}}); got != "[Ledger: 1,312 entries in 2 lists (replied 1,300; unsorted 12), kept outside this prompt: check the ledger before acting on something you may have handled already.]" {
		t.Errorf("line: %q", got)
	}
	if got := LedgerLine([]LedgerList{{Name: "skip", Count: 3}}); !strings.Contains(got, "3 entries in 1 list (skip 3)") {
		t.Errorf("one list: %q", got)
	}
	if got := LedgerLine(nil); !strings.HasPrefix(got, "[Ledger: nothing yet.") || !strings.Contains(got, "up to 2,000 each") {
		t.Errorf("empty line: %q", got)
	}
}

// The nightly sweep removes what has expired, in every list of every scope a
// store keeps, and nothing else: a live entry, an entry with no end, and a
// scope whose name starts like another's stay as they were.
func TestASweepRemovesOnlyTheExpired(t *testing.T) {
	db := newMemStore()
	now := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
	a, ab := scopeOf(db, "agent:a"), scopeOf(db, "agent:ab")
	a.Set("skip", []LedgerEntry{{Key: "gone", Expires: now.Add(time.Hour)}, {Key: "soon", Expires: now.Add(48 * time.Hour)}}, now)
	a.Set(LedgerUnsorted, []LedgerEntry{{Key: "old", Expires: now.Add(time.Minute)}, {Key: "kept"}}, now)
	ab.Set("replied", []LedgerEntry{{Key: "also-gone", Expires: now.Add(time.Hour)}, {Key: "forever"}}, now)
	if got := fmt.Sprint(LedgerNamespaces(db)); got != "[agent:a agent:ab]" {
		t.Errorf("namespaces = %s", got)
	}
	later := now.Add(2 * time.Hour)
	if n := a.Sweep(later); n != 2 {
		t.Errorf("one scope's sweep removed %d, want 2", n)
	}
	if fmt.Sprint(ab.Lists()) != "[{replied 2}]" {
		t.Errorf("a scope named like another was swept with it: %v", ab.Lists())
	}
	if fmt.Sprint(a.Lists()) != "[{skip 1} {unsorted 1}]" {
		t.Errorf("after the sweep the counts should be what is live: %v", a.Lists())
	}
	if n := SweepLedgers(context.Background(), db, later); n != 1 {
		t.Errorf("the store's sweep removed %d, want the one left", n)
	}
	if fmt.Sprint(ab.Lists()) != "[{replied 1}]" {
		t.Errorf("after sweeping the store: %v", ab.Lists())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := scopeOf(db, "agent:b")
	b.Set("skip", []LedgerEntry{{Key: "x", Expires: now.Add(time.Hour)}}, now)
	if n := SweepLedgers(ctx, db, later); n != 0 {
		t.Errorf("a stopped sweep removed %d", n)
	}
}

// A task's ledger moves into its agent's: every live entry, list by list,
// keeping when it was set and stamped with the task it came from; a key the
// agent set later stays the agent's; the expired are left behind; the task's
// lists are emptied. A list the agent has no room for stays put and is named.
func TestATasksLedgerMovesIntoItsAgents(t *testing.T) {
	db := newMemStore()
	now := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
	early, late := now.Add(-3*time.Hour), now.Add(-time.Hour)
	task, agent := scopeOf(db, taskNS), scopeOf(db, "agent:a")
	task.Set("engaged", []LedgerEntry{{Key: "post:1", Value: "task"}, {Key: "post:2"}, {Key: "gone", Expires: early.Add(time.Minute)}}, early)
	task.Set(LedgerUnsorted, []LedgerEntry{{Key: "old", By: LedgerByPerson}}, early)
	agent.Set("engaged", []LedgerEntry{{Key: "post:1", Value: "agent, later"}}, late)

	n, err := agent.Absorb(task, "engagement cycle", now)
	if err != nil || n != 2 {
		t.Fatalf("moved %d (%v), want 2: post:2 and old, and not post:1 (the agent's is newer) or gone (expired)", n, err)
	}
	got := agent.Check("engaged", []string{"post:1", "post:2"}, now)
	if got["post:1"].Value != "agent, later" || got["post:1"].From != "" {
		t.Errorf("the agent's newer entry was overwritten: %+v", got["post:1"])
	}
	if e := got["post:2"]; !e.Set.Equal(early) || e.From != "engagement cycle" {
		t.Errorf("a moved entry should keep when it was set and say its task: %+v", e)
	}
	if e := agent.Check(LedgerUnsorted, []string{"old"}, now)["old"]; e.By != LedgerByPerson || e.From != "" {
		t.Errorf("an entry the owner set is not stamped as the task's: %+v", e)
	}
	if left := task.Lists(); len(left) != 0 {
		t.Errorf("the task's lists should be empty once moved: %v", left)
	}

	// No room for a new list: it stays where it was, and says so.
	full, room := scopeOf(newMemStore(), "agent:full"), scopeOf(db, "task:standing:u:other")
	for i := 0; i < LedgerListCap; i++ {
		full.Set(fmt.Sprintf("l%02d", i), []LedgerEntry{{Key: "k"}}, now)
	}
	room.Set("skip", []LedgerEntry{{Key: "x"}}, now)
	if _, err := full.Absorb(room, "other", now); err == nil || !strings.Contains(err.Error(), "skip") {
		t.Errorf("a list with no room should be named: %v", err)
	}
	if room.CountList("skip") != 1 {
		t.Error("a list with no room was emptied anyway")
	}
}
