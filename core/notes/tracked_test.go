package notes

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const taskNS = "task:standing:dale:engage"

// An entry is found by its exact key and by nothing else, and each scope sees
// only its own.
func TestATrackedEntryIsFoundByItsKey(t *testing.T) {
	db := newMemStore()
	now := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
	if _, err := SetTracked(db, taskNS, []TrackedEntry{{Key: " post:490a7b72 ", Value: "replied"}, {Key: "post:11", Value: "skip: 3 tries", By: TrackedByPerson}}, now); err != nil {
		t.Fatal(err)
	}
	got := CheckTracked(db, taskNS, []string{"post:490a7b72", "POST:490A7B72", "post:99"})
	if len(got) != 1 || got["post:490a7b72"].Value != "replied" || !got["post:490a7b72"].Set.Equal(now) {
		t.Errorf("check: %+v", got)
	}
	if e := CheckTracked(db, taskNS, []string{"post:11"})["post:11"]; e.By != TrackedByPerson {
		t.Errorf("who set it was lost: %+v", e)
	}
	if other := CheckTracked(db, "task:standing:dale:other", []string{"post:490a7b72"}); len(other) != 0 {
		t.Errorf("another scope saw this one's entry: %+v", other)
	}
	if n := RemoveTracked(db, taskNS, []string{"post:11", "post:none"}); n != 1 || CountTracked(db, taskNS) != 1 {
		t.Errorf("remove: %d, left %d", n, CountTracked(db, taskNS))
	}
	DropTracked(db, taskNS)
	if CountTracked(db, taskNS) != 0 {
		t.Error("the scope outlived its drop")
	}
}

// A batch with one bad entry writes none of it, and the refusal says which.
func TestABadEntryRefusesTheWholeBatch(t *testing.T) {
	db := newMemStore()
	now := time.Now()
	for _, c := range []struct {
		e    TrackedEntry
		want string
	}{
		{TrackedEntry{Key: "  "}, "a key is empty"},
		{TrackedEntry{Key: "a\nb"}, "line break"},
		{TrackedEntry{Key: strings.Repeat("k", TrackedKeyCap+1)}, fmt.Sprintf("over %d", TrackedKeyCap)},
		{TrackedEntry{Key: "big", Value: strings.Repeat("v", TrackedValueCap+1)}, "belongs in memory"},
	} {
		_, err := SetTracked(db, taskNS, []TrackedEntry{{Key: "fine", Value: "ok"}, c.e}, now)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v", c.e.Key, err)
		}
	}
	if CountTracked(db, taskNS) != 0 {
		t.Error("a refused batch half landed")
	}
	if _, err := SetTracked(db, "", []TrackedEntry{{Key: "k"}}, now); err == nil {
		t.Error("written with no scope")
	}
}

// Past the cap the oldest go, never one being written, and the write says how
// many.
func TestAFullScopeDropsItsOldest(t *testing.T) {
	db := newMemStore()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	batch := make([]TrackedEntry, TrackedCap)
	for i := range batch {
		batch[i] = TrackedEntry{Key: fmt.Sprintf("k%04d", i)}
	}
	if dropped, err := SetTracked(db, taskNS, batch[:10], base); err != nil || dropped != 0 {
		t.Fatal(dropped, err)
	}
	if dropped, err := SetTracked(db, taskNS, batch[10:], base.Add(time.Hour)); err != nil || dropped != 0 {
		t.Fatal(dropped, err)
	}
	// k0000 is rewritten, so it is new again; three new keys push out the
	// three oldest left: k0001, k0002, k0003.
	dropped, err := SetTracked(db, taskNS, []TrackedEntry{{Key: "k0000"}, {Key: "n1"}, {Key: "n2"}, {Key: "n3"}}, base.Add(2*time.Hour))
	if err != nil || dropped != 3 {
		t.Fatalf("dropped %d, %v", dropped, err)
	}
	if CountTracked(db, taskNS) != TrackedCap {
		t.Errorf("holds %d", CountTracked(db, taskNS))
	}
	got := CheckTracked(db, taskNS, []string{"k0000", "k0001", "k0002", "k0003", "k0004", "n3"})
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
}

// The list is newest first, narrowed by a key prefix or a search of key and
// value, a page at a time, with the total that matched.
func TestTrackedListsNewestFirst(t *testing.T) {
	db := newMemStore()
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i, e := range []TrackedEntry{{Key: "post:1", Value: "replied"}, {Key: "user:ann", Value: "muted"}, {Key: "post:2", Value: "skip"}, {Key: "post:3", Value: "replied twice"}} {
		SetTracked(db, taskNS, []TrackedEntry{e}, base.Add(time.Duration(i)*time.Minute))
	}
	page, total := ListTracked(db, taskNS, "post:", "", 0, 2)
	if total != 3 || len(page) != 2 || page[0].Key != "post:3" || page[1].Key != "post:2" {
		t.Errorf("first page: %d %+v", total, page)
	}
	if page, _ := ListTracked(db, taskNS, "post:", "", 2, 2); len(page) != 1 || page[0].Key != "post:1" {
		t.Errorf("second page: %+v", page)
	}
	if page, total := ListTracked(db, taskNS, "", "REPLIED", 0, 0); total != 2 || page[0].Key != "post:3" {
		t.Errorf("search: %d %+v", total, page)
	}
	if page, total := ListTracked(db, taskNS, "", "ann", 0, 0); total != 1 || page[0].Value != "muted" {
		t.Errorf("search by key: %d %+v", total, page)
	}
}

// The run's one line says how many, against the cap, and that they are
// looked up; with none it says what they are for.
func TestTheTrackedLineSaysHowManyAndHowToReachThem(t *testing.T) {
	if got := TrackedLine(1312); got != "[Tracked: 1,312 of 2,000 entries, kept outside this prompt: check with track before acting on something you may have handled already.]" {
		t.Errorf("line: %q", got)
	}
	if got := TrackedLine(0); !strings.HasPrefix(got, "[Tracked: nothing yet.") || !strings.Contains(got, "as many as 2,000") {
		t.Errorf("empty line: %q", got)
	}
}
