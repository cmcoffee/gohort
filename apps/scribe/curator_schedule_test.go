package scribe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/snugforge/kvlite"
)

// curatorWorld is alice's guides store, with an auth store that lists her,
// and no orchestrate host: a curator run started here fails at once, and the
// sweep notes that it started one (lastCuratorRun).
func curatorWorld(t *testing.T) (*Scribe, Database, Database) {
	t.Helper()
	prevRoot, prevAuth, prevHost := RootDB, AuthDB, agenthost.Get()
	RootDB = &DBase{Store: kvlite.MemStore()}
	auth := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return auth }
	agenthost.Register(nil)
	t.Cleanup(func() {
		RootDB, AuthDB = prevRoot, prevAuth
		agenthost.Register(prevHost)
		lastCuratorRun.Delete("alice")
	})
	auth.Set(AuthTable, "user:alice", AuthUser{Username: "alice"})
	T := &Scribe{AppCore: AppCore{DB: &DBase{Store: kvlite.MemStore()}}}
	return T, UserDB(T.DB, "alice"), auth
}

// heldRun is a finished curator run that held each of ids, finished at.
func heldRun(udb Database, at time.Time, ids ...string) {
	r := CuratorRun{ID: newID(), Started: at.UTC().Format(time.RFC3339), Finished: at.UTC().Format(time.RFC3339), Owner: "alice", Findings: len(ids)}
	for _, id := range ids {
		r.Entries = append(r.Entries, CuratorEntry{Kind: OutcomeHeld, FindingID: id, Note: "no guide fits it"})
	}
	saveCuratorRun(udb, r)
}

func swept(T *Scribe) bool {
	lastCuratorRun.Delete("alice")
	T.sweepCurator(context.Background())
	_, ran := lastCuratorRun.Load("alice")
	return ran
}

// The sweep does not run the curator over findings it only held last time
// with nothing new beside them: it would hold them again, each hour and on
// every restart. A finding filed since, or a day gone by, runs it.
func TestTheSweepLeavesFindingsTheCuratorOnlyHolds(t *testing.T) {
	T, udb, _ := curatorWorld(t)
	for _, id := range []string{"f1", "f2"} {
		f := mkFinding("disk", "the disk fills at night", "observed")
		f.ID = id
		udb.Set(findingsTable, id, f)
	}
	heldRun(udb, time.Now(), "f1", "f2")
	if swept(T) {
		t.Error("the sweep ran the curator over findings it only held, with nothing new")
	}

	f := mkFinding("disk", "a third note on the disk", "observed")
	f.ID = "f3"
	udb.Set(findingsTable, "f3", f)
	if !swept(T) {
		t.Error("a new finding beside the held ones did not run the curator")
	}

	udb.Unset(findingsTable, "f3")
	heldRun(udb, time.Now().Add(-25*time.Hour), "f1", "f2")
	for _, r := range listCuratorRuns(udb) {
		if r.Finished > time.Now().Add(-time.Hour).UTC().Format(time.RFC3339) {
			udb.Unset(curatorRunsTable, r.ID)
		}
	}
	if !swept(T) {
		t.Error("held findings were never offered again after a day")
	}
}

// The person discards a finding that is waiting, one the curator keeps
// holding: it leaves the queue, and the digest records the discard as
// theirs. One not waiting is refused, and so is a discard while the curator
// is working through the queue.
func TestThePersonDiscardsAWaitingFinding(t *testing.T) {
	T, udb, auth := curatorWorld(t)
	f := mkFinding("disk", "the disk fills at night", "observed")
	f.ID = "f1"
	udb.Set(findingsTable, "f1", f)
	h := routed(T)
	post := func(body string) int {
		r := httptest.NewRequest(http.MethodPost, "/curator/discard", strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(auth, "alice")})
		w := httptest.NewRecorder()
		h(w, r)
		return w.Code
	}

	mu := curatorLock("alice")
	mu.Lock()
	if code := post(`{"finding_id":"f1"}`); code != http.StatusConflict {
		t.Errorf("a discard while the curator runs: %d", code)
	}
	mu.Unlock()

	if code := post(`{"finding_id":"f1"}`); code != http.StatusOK {
		t.Fatalf("discard: %d", code)
	}
	if len(udb.Keys(findingsTable)) != 0 {
		t.Error("the discarded finding is still waiting")
	}
	runs := listCuratorRuns(udb)
	if len(runs) != 1 || len(runs[0].Entries) != 1 || runs[0].Entries[0].Kind != OutcomeDiscarded || !strings.Contains(runs[0].Entries[0].Note, "discarded by alice") {
		t.Errorf("the digest does not record the discard as alice's: %+v", runs)
	}
	if code := post(`{"finding_id":"f1"}`); code != http.StatusNotFound {
		t.Errorf("discarding one no longer waiting: %d", code)
	}
}

// The Curator window says when what is waiting is filed without the button:
// by the next sweep (one later when the last run was under an interval ago),
// with the threshold when it is still ahead; held findings, and filing
// switched off, are said as what they are.
func TestTheCuratorSaysWhenItFilesOnItsOwn(t *testing.T) {
	_, udb, _ := curatorWorld(t)
	prevSweep, _ := nextCuratorSweep.Load().(time.Time)
	t.Cleanup(func() { nextCuratorSweep.Store(prevSweep) })
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.Local)
	if got := curatorWhen(udb, "alice", 0, now); got != "" {
		t.Errorf("nothing waiting: %q", got)
	}
	for _, id := range []string{"f1", "f2"} {
		f := mkFinding("disk", "the disk fills at night", "observed")
		f.ID = id
		udb.Set(findingsTable, id, f)
	}
	nextCuratorSweep.Store(now.Add(20 * time.Minute))
	got := curatorWhen(udb, "alice", 2, now)
	if !strings.Contains(got, "by about 01:20") || !strings.Contains(got, "as soon as 5 are waiting") || !strings.Contains(got, "Curate now") {
		t.Errorf("two waiting, the sweep in 20 minutes: %q", got)
	}
	// Run for alice 30 minutes ago: the sweep in 20 minutes passes her over,
	// so it is the one after.
	lastCuratorRun.Store("alice", now.Add(-30*time.Minute))
	if got := curatorWhen(udb, "alice", 2, now); !strings.Contains(got, "by about 02:20") {
		t.Errorf("run under an interval before the next sweep: %q", got)
	}
	lastCuratorRun.Delete("alice")
	heldRun(udb, now.Add(-time.Hour), "f1", "f2")
	if got := curatorWhen(udb, "alice", 2, now); !strings.Contains(got, "held these") {
		t.Errorf("all held last time: %q", got)
	}
}

// Documents saved in the same second (an imported wiki's pages are) come back
// in one order every time: by title, then id. They came back in the store's
// order, which differed from one load to the next.
func TestTheListOrderHoldsForDocumentsSavedTogether(t *testing.T) {
	_, udb, _ := curatorWorld(t)
	for _, g := range []Guide{{ID: "x", Title: "Charlie"}, {ID: "z", Title: "Alpha"}, {ID: "y", Title: "Bravo"}, {ID: "n", Title: "Newest"}} {
		g.Owner, g.Updated = "alice", "2026-12-21T10:00:00Z"
		if g.ID == "n" {
			g.Updated = "2026-12-21T11:00:00Z"
		}
		udb.Set(guidesTable, g.ID, g)
	}
	var got []string
	for _, g := range listGuides(udb) {
		got = append(got, g.Title)
	}
	if strings.Join(got, ",") != "Newest,Alpha,Bravo,Charlie" {
		t.Errorf("order: %v", got)
	}
}

// The Curator's entries: a finding with no source says nothing of where it
// came from, and why there is no Undo goes under the entry (never beside it,
// where it squeezed the title on a phone), and not at all for a held one.
func TestTheCuratorEntriesReadCleanly(t *testing.T) {
	for _, want := range []string{
		"o = String(o || '').replace(/^unattributed(, )?/, '');",
		"if (fromLine(e.origin)) meta.push(fromLine(e.origin));",
		"if (fromLine(f.origin)) meta.push(fromLine(f.origin));",
		"} else if (e.undo_block && e.kind !== 'held') {",
		"b.appendChild(el('div', {class:'gc-meta'}, ['No undo: ' + e.undo_block]));",
	} {
		if !strings.Contains(guideCuratorJS, want) {
			t.Errorf("the Curator lacks %s", want)
		}
	}
	if strings.Contains(guideCuratorJS, "row.appendChild(el('span', {class:'gc-blocked'}, [e.undo_block]))") {
		t.Error("the no-undo reason is beside the entry again")
	}
}

// shortIdleWait shortens the wait for a free model and makes the model's
// state the test's to set.
func shortIdleWait(t *testing.T, max time.Duration) *atomic.Bool {
	t.Helper()
	free := &atomic.Bool{}
	prevTick, prevFree, prevCap := curateIdleTick, curateModelFree, curateIdleCap
	curateIdleTick = 10 * time.Millisecond
	curateModelFree = func(time.Duration) bool { return free.Load() }
	curateIdleCap = func() time.Duration { return max }
	t.Cleanup(func() { curateIdleTick, curateModelFree, curateIdleCap = prevTick, prevFree, prevCap })
	return free
}

func soonTrue(cond func() bool) bool {
	deadline := time.Now().Add(3 * time.Second)
	for !cond() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

// A new finding is filed the next time the worker model is free, not at the
// hourly sweep: it waits while the model is busy, one wait per person (a
// second finding joins it), and the Curator window says so.
func TestAFindingIsFiledWhenTheModelIsFree(t *testing.T) {
	T, udb, _ := curatorWorld(t)
	free := shortIdleWait(t, time.Hour)
	udb.Set(findingsTable, "f1", mkFinding("disk", "the disk fills at night", "observed"))
	ran := func() bool { _, ok := lastCuratorRun.Load("alice"); return ok }

	T.curateWhenFree("alice")
	first, ok := curateIdleLatest("alice")
	if !ok {
		t.Fatal("a finding started no wait")
	}
	time.Sleep(5 * time.Millisecond)
	T.curateWhenFree("alice")
	if again, _ := curateIdleLatest("alice"); !again.Equal(first) {
		t.Error("a second finding started its own wait instead of joining the first")
	}
	time.Sleep(80 * time.Millisecond)
	if ran() {
		t.Fatal("curated while the model was busy")
	}
	if got := curatorWhen(udb, "alice", 1, time.Now()); !strings.Contains(got, "the next time the model is free, by ") {
		t.Errorf("the window says %q", got)
	}
	free.Store(true)
	if !soonTrue(ran) {
		t.Fatal("not curated once the model was free")
	}
	if _, waiting := curateIdleLatest("alice"); waiting {
		t.Error("the wait is still listed after it ran")
	}
}

// A model that is never free does not keep a finding waiting past the cap.
func TestAFindingWaitsNoLongerThanTheCap(t *testing.T) {
	T, udb, _ := curatorWorld(t)
	shortIdleWait(t, 60*time.Millisecond)
	udb.Set(findingsTable, "f1", mkFinding("disk", "the disk fills at night", "observed"))
	T.curateWhenFree("alice")
	if !soonTrue(func() bool { _, ok := lastCuratorRun.Load("alice"); return ok }) {
		t.Fatal("a busy model kept the finding waiting past the cap")
	}
}

// Switched off (0), a new finding starts no wait.
func TestTheFreeModelWaitCanBeSwitchedOff(t *testing.T) {
	T, _, _ := curatorWorld(t)
	shortIdleWait(t, 0)
	T.curateWhenFree("alice")
	if _, waiting := curateIdleLatest("alice"); waiting {
		t.Error("a wait started with the setting at 0")
	}
}
