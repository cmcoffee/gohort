package core

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/core/provenance"
	"github.com/cmcoffee/snugforge/kvlite"
)

// seedGraphEntity writes a node directly with a controlled Updated stamp so
// LRU ordering is deterministic in tests.
func seedGraphEntity(db Database, ns, id string, updated time.Time) {
	db.Set(GraphEntityTable, graphEntityKey(ns, id), GraphEntity{
		Namespace: ns, ID: id, Kind: "thing", Name: id,
		Created: updated, Updated: updated,
	})
}

// TestGraphEntityCapEvictsLRU: past the cap, the least-recently-updated
// entities go — edges included — and the just-added node (newest) survives.
func TestGraphEntityCapEvictsLRU(t *testing.T) {
	db := memDB(t)
	ns := "agent:x"
	db.Set(WebTable, TunableGraphEntityCap, float64(3))
	SetTunablesDB(db)
	defer SetTunablesDB(nil)

	// Link before seeding: a link touches its endpoints, and this test wants
	// the controlled stamps the seeds write.
	LinkGraphEdge(db, ns, "thing:e0", "knows", "thing:e1", "", false)
	base := time.Now().Add(-10 * time.Hour)
	for i := 0; i < 3; i++ {
		seedGraphEntity(db, ns, fmt.Sprintf("thing:e%d", i), base.Add(time.Duration(i)*time.Hour))
	}

	// 4th node crosses the cap → e0 (oldest) and its edge must go.
	if _, isNew := UpsertGraphEntity(db, ns, "thing", "fresh node", nil, nil); !isNew {
		t.Fatal("expected a new node")
	}
	ents := ListGraphEntities(db, ns)
	if len(ents) != 3 {
		t.Fatalf("expected 3 entities at the cap, got %d", len(ents))
	}
	for _, e := range ents {
		if e.ID == "thing:e0" {
			t.Fatal("LRU eviction should have dropped the oldest node e0")
		}
	}
	if _, edges := GraphCounts(db, ns); edges != 0 {
		t.Fatalf("evicted node's edge should be gone, %d edges remain", edges)
	}
}

// TestGraphEntityCapKeepsMentioned: a node re-mentioned with nothing new to
// merge, or linked again, counts as in use. Before the touch, extraction's bare
// re-mentions left Updated at creation, so the cap evicted the oldest (most
// referenced) node first and took its fresh edges with it.
func TestGraphEntityCapKeepsMentioned(t *testing.T) {
	db := memDB(t)
	ns := "agent:x"
	db.Set(WebTable, TunableGraphEntityCap, float64(3))
	SetTunablesDB(db)
	defer SetTunablesDB(nil)

	base := time.Now().Add(-10 * time.Hour)
	for i := 0; i < 3; i++ {
		seedGraphEntity(db, ns, fmt.Sprintf("thing:e%d", i), base.Add(time.Duration(i)*time.Hour))
	}
	// e0 is re-mentioned bare (the extraction shape); e1 gets a new edge to a
	// target with no stored node, so each touch path is tested on its own.
	if _, isNew := UpsertGraphEntity(db, ns, "thing", "thing:e0", nil, nil); isNew {
		t.Fatal("re-mention should resolve to the existing node")
	}
	LinkGraphEdge(db, ns, "thing:e1", "knows", "thing:outside", "", false)

	// A 4th node crosses the cap: e2 is now the one nobody mentioned.
	UpsertGraphEntity(db, ns, "thing", "fresh node", nil, nil)
	ids := map[string]bool{}
	for _, e := range ListGraphEntities(db, ns) {
		ids[e.ID] = true
	}
	if !ids["thing:e0"] || !ids["thing:e1"] || ids["thing:e2"] {
		t.Fatalf("expected e0+e1 kept and e2 evicted, got %v", ids)
	}
	if got := GraphEdgesFrom(db, ns, "thing:e1"); len(got) != 1 {
		t.Fatalf("the touched nodes' edge should survive, got %d", len(got))
	}
}

// TestGraphTouchThrottled: a node touched within graphTouchInterval is not
// rewritten, so a busy extraction pass doesn't write the same row every turn.
func TestGraphTouchThrottled(t *testing.T) {
	db := memDB(t)
	ns := "agent:x"
	recent := time.Now().Add(-time.Minute).Truncate(time.Second)
	seedGraphEntity(db, ns, "thing:a", recent)
	UpsertGraphEntity(db, ns, "thing", "thing:a", nil, nil)
	LinkGraphEdge(db, ns, "thing:a", "knows", "thing:b", "", false)
	e, _ := GetGraphEntity(db, ns, "thing:a")
	if !e.Updated.Equal(recent) {
		t.Fatalf("touch inside the interval rewrote Updated: %v -> %v", recent, e.Updated)
	}
}

// TestGraphEdgeKeyMatchExact: the key filter matches whole endpoint IDs, so
// "p-1" never picks up "p-11"'s edges in either direction, and a node's delete
// removes exactly its own edges.
func TestGraphEdgeKeyMatchExact(t *testing.T) {
	db := memDB(t)
	ns := "agent:x"
	LinkGraphEdge(db, ns, "person:p-1", "knows", "person:p-2", "", false)
	LinkGraphEdge(db, ns, "person:p-11", "knows", "person:p-2", "", false)
	LinkGraphEdge(db, ns, "person:p-2", "knows", "person:p-11", "", false)
	LinkGraphEdge(db, ns, "person:p-3", "knows", "person:p-1", "", false)
	LinkGraphEdge(db, "agent:y", "person:p-1", "knows", "person:p-9", "", false)

	if got := GraphEdgesFrom(db, ns, "person:p-1"); len(got) != 1 || got[0].To != "person:p-2" {
		t.Fatalf("from p-1: got %+v", got)
	}
	if got := GraphEdgesTo(db, ns, "person:p-1"); len(got) != 1 || got[0].From != "person:p-3" {
		t.Fatalf("to p-1: got %+v", got)
	}
	if got := GraphEdgesTo(db, ns, "person:p-2"); len(got) != 2 {
		t.Fatalf("to p-2: want 2, got %+v", got)
	}

	seedGraphEntity(db, ns, "person:p-1", time.Now())
	if !DeleteGraphEntity(db, ns, "person:p-1") {
		t.Fatal("delete p-1")
	}
	if _, edges := GraphCounts(db, ns); edges != 2 {
		t.Fatalf("deleting p-1 should leave p-11's two edges, got %d", edges)
	}
	if got := GraphEdgesFrom(db, "agent:y", "person:p-1"); len(got) != 1 {
		t.Fatal("another namespace's edges must be untouched")
	}
}

// TestGraphEdgeCapEvictsLRU: past the edge cap, the least-recently-updated
// LIVE edges go; retired tombstones are exempt (retention bounds those).
func TestGraphEdgeCapEvictsLRU(t *testing.T) {
	db := memDB(t)
	ns := "agent:x"
	db.Set(WebTable, TunableGraphEdgeCap, float64(2))
	SetTunablesDB(db)
	defer SetTunablesDB(nil)

	base := time.Now().Add(-10 * time.Hour)
	for i := 0; i < 2; i++ {
		from, to := fmt.Sprintf("a%d", i), fmt.Sprintf("b%d", i)
		db.Set(GraphEdgeTable, graphEdgeKey(ns, from, "knows", to), GraphEdge{
			Namespace: ns, From: from, Rel: "knows", To: to,
			Created: base.Add(time.Duration(i) * time.Hour), Updated: base.Add(time.Duration(i) * time.Hour),
		})
	}
	db.Set(GraphEdgeTable, graphEdgeKey(ns, "old", "was_at", "place"), GraphEdge{
		Namespace: ns, From: "old", Rel: "was_at", To: "place", Created: base, Updated: base,
		MemoryProvenance: MemoryProvenance{Reason: RetireSuperseded, RetiredAt: base},
	})

	// A new live edge crosses the cap → the oldest live edge (a0) goes.
	LinkGraphEdge(db, ns, "c", "knows", "d", "", false)
	live := scanGraphEdges(db, ns, nil, func(e GraphEdge) bool { return !e.Retired() })
	if len(live) != 2 {
		t.Fatalf("expected 2 live edges at the cap, got %d", len(live))
	}
	for _, e := range live {
		if e.From == "a0" {
			t.Fatal("LRU eviction should have dropped the oldest live edge a0")
		}
	}
	var tomb GraphEdge
	if !db.Get(GraphEdgeTable, graphEdgeKey(ns, "old", "was_at", "place"), &tomb) || !tomb.Retired() {
		t.Fatal("retired tombstone must be exempt from the live-edge cap")
	}
}

// TestRelinkPreservesCuratedEdge: a machine re-link (extraction re-observing a
// relationship) must not downgrade a hand-curated edge — the prior Note stays
// when the incoming one is empty, the higher-trust Source wins in both
// directions, and AsOf takes the incoming stamp (re-observation confirms).
func TestRelinkPreservesCuratedEdge(t *testing.T) {
	db := memDB(t)
	ns := "agent:x"
	old := time.Now().Add(-30 * 24 * time.Hour)
	LinkGraphEdgeP(db, ns, "person:robin", "works_at", "org:acme", "confirmed by user", false,
		MemoryProvenance{Source: MemSourceUserStated, AsOf: old})

	// Machine pass re-observes the same triple with no note.
	now := time.Now()
	LinkGraphEdgeP(db, ns, "person:robin", "works_at", "org:acme", "", false,
		MemoryProvenance{Source: MemSourceObserved, AsOf: now})

	edges := GraphEdgesFrom(db, ns, "person:robin")
	if len(edges) != 1 {
		t.Fatalf("expected 1 edge, got %d", len(edges))
	}
	e := edges[0]
	if e.Note != "confirmed by user" {
		t.Fatalf("re-link clobbered the curated note: %q", e.Note)
	}
	if e.Source != MemSourceUserStated {
		t.Fatalf("re-link downgraded the curated source: %d", e.Source)
	}
	if !e.AsOf.Equal(now) {
		t.Fatalf("re-observation should bump AsOf, got %v", e.AsOf)
	}

	// And the upgrade direction: a user confirming an observed edge wins.
	LinkGraphEdgeP(db, ns, "person:sam", "lives_in", "place:denver", "", false,
		MemoryProvenance{Source: MemSourceObserved, AsOf: old})
	LinkGraphEdgeP(db, ns, "person:sam", "lives_in", "place:denver", "user confirmed", false,
		MemoryProvenance{Source: MemSourceUserStated, AsOf: now})
	e = GraphEdgesFrom(db, ns, "person:sam")[0]
	if e.Source != MemSourceUserStated || e.Note != "user confirmed" {
		t.Fatalf("user confirmation should upgrade the edge, got source=%d note=%q", e.Source, e.Note)
	}
}

// TestUpsertGraphEntityMerge: a second mention under a different alias lands
// on the SAME node (alias-based consolidation), folding aliases + attrs in.
func TestUpsertGraphEntityMerge(t *testing.T) {
	db := memDB(t)
	ns := "agent:1"

	e1, new1 := UpsertGraphEntity(db, ns, "person", "Robin", nil, map[string]string{"title": "VP"})
	if !new1 || e1.ID == "" {
		t.Fatalf("first upsert should create: new=%v id=%q", new1, e1.ID)
	}
	// Same person, different surface form + an alias + a new attr.
	e2, new2 := UpsertGraphEntity(db, ns, "person", "Robin", []string{"Robin Vale"}, map[string]string{"email": "robin@acme.com"})
	if new2 {
		t.Fatalf("second upsert should merge, not create new")
	}
	if e2.ID != e1.ID {
		t.Fatalf("merge landed on a different node: %q vs %q", e2.ID, e1.ID)
	}
	if e2.Attrs["title"] != "VP" || e2.Attrs["email"] != "robin@acme.com" {
		t.Fatalf("attrs not merged: %+v", e2.Attrs)
	}
	// Now look up by the alias — must resolve to the same node.
	got, ok := FindGraphEntity(db, ns, "robin vale")
	if !ok || got.ID != e1.ID {
		t.Fatalf("alias lookup failed: ok=%v id=%q", ok, got.ID)
	}
	if ents, _ := GraphCounts(db, ns); ents != 1 {
		t.Fatalf("expected 1 entity after merge, got %d", ents)
	}
}

// TestLinkGraphEdgeReplace: replace=true is delete-on-update for a single-
// valued relation; replace=false lets siblings coexist (multi-valued).
func TestLinkGraphEdgeReplace(t *testing.T) {
	db := memDB(t)
	ns := "agent:1"
	robin, _ := UpsertGraphEntity(db, ns, "person", "Robin", nil, nil)
	acme, _ := UpsertGraphEntity(db, ns, "org", "Acme", nil, nil)
	globex, _ := UpsertGraphEntity(db, ns, "org", "Globex", nil, nil)

	LinkGraphEdge(db, ns, robin.ID, "works at", acme.ID, "", false)
	// Single-valued correction — Acme should be gone.
	LinkGraphEdge(db, ns, robin.ID, "works at", globex.ID, "", true)
	out := GraphEdgesFrom(db, ns, robin.ID)
	if len(out) != 1 || out[0].To != globex.ID {
		t.Fatalf("replace should leave only Globex, got %+v", out)
	}

	// Multi-valued — two "knows" coexist.
	morgan, _ := UpsertGraphEntity(db, ns, "person", "Morgan", nil, nil)
	casey, _ := UpsertGraphEntity(db, ns, "person", "Casey", nil, nil)
	LinkGraphEdge(db, ns, robin.ID, "knows", morgan.ID, "", false)
	LinkGraphEdge(db, ns, robin.ID, "knows", casey.ID, "", false)
	knows := 0
	for _, e := range GraphEdgesFrom(db, ns, robin.ID) {
		if e.Rel == "knows" {
			knows++
		}
	}
	if knows != 2 {
		t.Fatalf("multi-valued knows should coexist, got %d", knows)
	}

	// Inbound lookup from Globex's side resolves back to Robin.
	in := GraphEdgesTo(db, ns, globex.ID)
	if len(in) != 1 || in[0].From != robin.ID {
		t.Fatalf("inbound edge lookup failed: %+v", in)
	}
}

// TestGraphEdgeSupersessionTombstone: a corrected single-valued relation keeps a
// validity-window tombstone (the past relationship) instead of hard-dropping,
// while the live view and counts show only the current value, and re-linking an
// old target revives it.
func TestGraphEdgeSupersessionTombstone(t *testing.T) {
	db := memDB(t)
	ns := "agent:1"
	robin, _ := UpsertGraphEntity(db, ns, "person", "Robin", nil, nil)
	acme, _ := UpsertGraphEntity(db, ns, "org", "Acme", nil, nil)
	globex, _ := UpsertGraphEntity(db, ns, "org", "Globex", nil, nil)

	LinkGraphEdge(db, ns, robin.ID, "works at", acme.ID, "", true)
	LinkGraphEdge(db, ns, robin.ID, "works at", globex.ID, "", true)

	live := GraphEdgesFrom(db, ns, robin.ID)
	if len(live) != 1 || live[0].To != globex.ID {
		t.Fatalf("live edges should be only Globex, got %+v", live)
	}
	past := RetiredGraphEdgesFrom(db, ns, robin.ID)
	if len(past) != 1 || past[0].To != acme.ID {
		t.Fatalf("expected one retired edge to Acme, got %+v", past)
	}
	if past[0].Reason != RetireSuperseded || past[0].Successor != globex.ID {
		t.Fatalf("retired edge should be RetireSuperseded with successor Globex, got %+v", past[0])
	}
	if _, edges := GraphCounts(db, ns); edges != 1 {
		t.Fatalf("GraphCounts should count only live edges, got %d", edges)
	}

	// Re-linking the old target revives it live; Globex becomes the retired one.
	LinkGraphEdge(db, ns, robin.ID, "works at", acme.ID, "", true)
	if live2 := GraphEdgesFrom(db, ns, robin.ID); len(live2) != 1 || live2[0].To != acme.ID {
		t.Fatalf("re-link should make Acme live again, got %+v", live2)
	}
	if p := RetiredGraphEdgesFrom(db, ns, robin.ID); len(p) != 1 || p[0].To != globex.ID {
		t.Fatalf("after re-linking Acme, Globex should be the retired one, got %+v", p)
	}
}

// TestGraphNamespaceIsolation: entities/edges in one agent's namespace are
// invisible to another's.
func TestGraphNamespaceIsolation(t *testing.T) {
	db := memDB(t)
	UpsertGraphEntity(db, "agent:1", "person", "Robin", nil, nil)
	if _, ok := FindGraphEntity(db, "agent:2", "Robin"); ok {
		t.Fatalf("entity leaked across namespaces")
	}
	if ents, _ := GraphCounts(db, "agent:2"); ents != 0 {
		t.Fatalf("namespace 2 should be empty, got %d", ents)
	}
}

// TestGraphEntityMentionedIn: the cross-layer join predicate matches on name and
// alias, case-insensitively, and skips terms under the min length to avoid
// over-matching.
func TestGraphEntityMentionedIn(t *testing.T) {
	db := memDB(t)
	ns := "agent:1"
	robin, _ := UpsertGraphEntity(db, ns, "person", "Robin Vale", []string{"RV", "the boss"}, nil)

	cases := []struct {
		text string
		want bool
	}{
		{"met with robin vale about the deploy", true}, // canonical name, lowercased
		{"ROBIN VALE approved it", true},               // haystack upper, term lower
		{"escalate to the boss first", true},           // multi-word alias
		{"rv rv rv", false},                            // "RV" is under the 3-char floor → skipped
		{"nothing relevant here", false},
		{"", false},
	}
	for _, c := range cases {
		if got := GraphEntityMentionedIn(robin, c.text); got != c.want {
			t.Errorf("GraphEntityMentionedIn(%q) = %v, want %v", c.text, got, c.want)
		}
	}
}

// TestGraphEntitiesMentionedIn: the dual scan returns which entities a blob names,
// respects the limit, and stays inside the namespace.
func TestGraphEntitiesMentionedIn(t *testing.T) {
	db := memDB(t)
	ns := "agent:1"
	UpsertGraphEntity(db, ns, "person", "Robin", nil, nil)
	UpsertGraphEntity(db, ns, "org", "Acme", nil, nil)
	UpsertGraphEntity(db, ns, "org", "Globex", nil, nil)
	// A different namespace must not leak into the scan.
	UpsertGraphEntity(db, "agent:2", "person", "Robin", nil, nil)

	text := "Robin works at Acme, not Globex."
	got := GraphEntitiesMentionedIn(db, ns, text, 0)
	if len(got) != 3 {
		t.Fatalf("expected all 3 named entities, got %d: %+v", len(got), got)
	}
	// Limit caps the result.
	if capped := GraphEntitiesMentionedIn(db, ns, text, 2); len(capped) != 2 {
		t.Fatalf("limit=2 should cap at 2, got %d", len(capped))
	}
	// Text naming nothing returns empty.
	if none := GraphEntitiesMentionedIn(db, ns, "unrelated text", 0); len(none) != 0 {
		t.Fatalf("expected no matches, got %d", len(none))
	}
}

// TestGraphRelSlug: relation verbs are slugged so the pipe-delimited key
// stays unambiguous and re-stating the same triple updates rather than dups.
func TestGraphRelSlug(t *testing.T) {
	db := memDB(t)
	ns := "agent:1"
	a, _ := UpsertGraphEntity(db, ns, "person", "A", nil, nil)
	b, _ := UpsertGraphEntity(db, ns, "person", "B", nil, nil)
	LinkGraphEdge(db, ns, a.ID, "Reports To", b.ID, "", false)
	LinkGraphEdge(db, ns, a.ID, "reports  to", b.ID, "", false) // same after slug
	out := GraphEdgesFrom(db, ns, a.ID)
	if len(out) != 1 {
		t.Fatalf("expected 1 edge after slug-collapsed restatement, got %d: %+v", len(out), out)
	}
	if out[0].Rel != "reports_to" {
		t.Fatalf("rel not slugged: %q", out[0].Rel)
	}
}

// A graph cap saved at its old default follows the new one: the settings page
// once saved every field, so a machine pinned at 500 read "500 of 500" after
// the default went to 2000.
func TestAGraphCapPinnedAtItsOldDefaultFollowsTheNewOne(t *testing.T) {
	db := memDB(t)
	db.Set(WebTable, TunableGraphEntityCap, float64(500))
	db.Set(WebTable, TunableGraphEdgeCap, float64(2000))
	SetTunablesDB(db)
	defer SetTunablesDB(nil)
	if e, l := GraphCaps(); e != 2000 || l != 8000 {
		t.Errorf("caps pinned at their old defaults read %d / %d, want 2000 / 8000", e, l)
	}
	db.Set(WebTable, TunableGraphEntityCap, float64(750))
	InvalidateTunables()
	if e, _ := GraphCaps(); e != 750 {
		t.Errorf("a value somebody chose was overridden: %d", e)
	}
}

// The read cache answers what the store holds: a write through the store is
// seen on the next read, a copy handed out cannot change it, two stores never
// share a view, and a store that is not an interned handle reads uncached.
func TestTheGraphCacheAnswersWhatTheStoreHolds(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	alice, bob := root.Sub("user:alice"), root.Sub("user:bob")
	ns := "agent:x"
	robin, _ := UpsertGraphEntity(alice, ns, "person", "Robin Vale", []string{"Robin"}, map[string]string{"title": "lead"})
	if got := ListGraphEntities(alice, ns); len(got) != 1 {
		t.Fatalf("first read: %+v", got)
	}
	acme, _ := UpsertGraphEntity(alice, ns, "org", "Acme Tools", nil, nil)
	LinkGraphEdge(alice, ns, robin.ID, "works_at", acme.ID, "", false)
	if got := ListGraphEntities(alice, ns); len(got) != 2 {
		t.Errorf("an entity written after a read was not seen: %+v", got)
	}
	if got := GraphEdgesFrom(alice, ns, robin.ID); len(got) != 1 || got[0].To != acme.ID {
		t.Errorf("an edge written after a read was not seen: %+v", got)
	}
	if got := GraphEdgesTo(alice, ns, acme.ID); len(got) != 1 || got[0].From != robin.ID {
		t.Errorf("inbound: %+v", got)
	}

	// A caller changing what it was handed does not change the cache.
	got, _ := FindGraphEntity(alice, ns, "Robin")
	got.Attrs["title"] = "changed"
	got.Aliases[0] = "changed"
	listed := ListGraphEntities(alice, ns)
	for i := range listed {
		if listed[i].Attrs != nil {
			listed[i].Attrs["title"] = "changed"
		}
		if len(listed[i].Aliases) > 0 {
			listed[i].Aliases[0] = "changed"
		}
	}
	if again, _ := GetGraphEntity(alice, ns, robin.ID); again.Attrs["title"] != "lead" || again.Aliases[0] != "Robin" {
		t.Errorf("a handed-out copy changed the cache: %+v", again)
	}

	// Two people's stores, the same namespace: separate views.
	if got := ListGraphEntities(bob, ns); len(got) != 0 {
		t.Errorf("bob's store read alice's graph: %+v", got)
	}

	// The cache is really read: a row put in behind its back is not seen
	// until a write goes through the store or the view ages out.
	alice.Set(GraphEntityTable, graphEntityKey(ns, "person:sam"), GraphEntity{Namespace: ns, ID: "person:sam", Kind: "person", Name: "Sam"})
	if _, ok := FindGraphEntity(alice, ns, "Sam"); ok {
		t.Error("a read went to the store, not the cache")
	}
	graphViewMu.Lock()
	graphViews[graphViewKey{db: alice.(*DBase), ns: ns}].at = time.Now().Add(-graphViewMaxAge)
	graphViewMu.Unlock()
	if _, ok := FindGraphEntity(alice, ns, "Sam"); !ok {
		t.Error("an aged-out view was not read again")
	}
	if !DeleteGraphEntity(alice, ns, acme.ID) {
		t.Fatal("delete")
	}
	if _, ok := GetGraphEntity(alice, ns, acme.ID); ok || len(GraphEdgesFrom(alice, ns, robin.ID)) != 0 {
		t.Error("a deleted entity and its edge were still read")
	}

	// Not an interned handle: read uncached, and the same answers.
	type plainDB struct{ Database }
	plain := plainDB{alice}
	if graphViewOf(plain, ns) != nil {
		t.Error("a non-handle store was cached")
	}
	if got := ListGraphEntities(plain, ns); len(got) != 2 {
		t.Errorf("uncached read: %+v", got)
	}
}

// Inbound edges from several entities under one relation come back in one
// order, cached or not, so the same graph puts the same bytes in a prompt.
func TestGraphEdgesComeBackInOneOrder(t *testing.T) {
	db := (&DBase{Store: kvlite.MemStore()}).Sub("user:u")
	ns := "agent:x"
	for _, from := range []string{"person:c", "person:a", "person:b"} {
		LinkGraphEdge(db, ns, from, "knows", "person:z", "", false)
	}
	want := "person:a person:b person:c"
	read := func(edges []GraphEdge) string {
		var ids []string
		for _, e := range edges {
			ids = append(ids, e.From)
		}
		return strings.Join(ids, " ")
	}
	if got := read(GraphEdgesTo(db, ns, "person:z")); got != want {
		t.Errorf("cached: %s", got)
	}
	if got := read(scanGraphEdges(db, ns, graphEdgeKeyTo("person:z"), func(GraphEdge) bool { return true })); got != want {
		t.Errorf("uncached: %s", got)
	}
}

// A write is counted against its namespace: another agent's graph keeps its
// view, while a write to the same namespace through another handle onto the
// same rows still makes it read again.
func TestAGraphWriteReloadsOnlyItsOwnNamespace(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	db := root.Sub("user:u")
	UpsertGraphEntity(db, "agent:x", "person", "Robin", nil, nil)
	UpsertGraphEntity(db, "agent:y", "person", "Sam", nil, nil)
	x := graphViewOf(db, "agent:x")
	UpsertGraphEntity(db, "agent:y", "person", "Dana", nil, nil)
	if graphViewOf(db, "agent:x") != x {
		t.Error("a write to agent:y reloaded agent:x's view")
	}
	// Another handle onto the same rows: a fresh wrapper, not the interned Sub.
	other := &DBase{Store: root.Store.Sub("user:u")}
	UpsertGraphEntity(other, "agent:x", "person", "Lee", nil, nil)
	if _, ok := FindGraphEntity(db, "agent:x", "Lee"); !ok {
		t.Error("a write through another handle onto the same rows was not seen")
	}
}

// seedFade writes a small graph straight to the store, dated: links and
// entities untouched for a year beside ones from last week, a hand-made link,
// a detail, and a superseded link kept as history.
func seedFade(t *testing.T, db Database, ns string) (old, recent time.Time) {
	t.Helper()
	now := time.Now()
	old, recent = now.AddDate(-1, 0, 0), now.AddDate(0, 0, -7)
	ent := func(id, name string, at time.Time, attrs map[string]string) {
		db.Set(GraphEntityTable, graphEntityKey(ns, id), GraphEntity{Namespace: ns, ID: id, Kind: "person", Name: name,
			Attrs: attrs, Created: at, Updated: at})
	}
	edge := func(from, rel, to string, at time.Time, p MemoryProvenance) {
		e := GraphEdge{Namespace: ns, From: from, Rel: rel, To: to, Created: at, Updated: at}
		e.MemoryProvenance = p
		db.Set(GraphEdgeTable, graphEdgeKey(ns, from, rel, to), e)
	}
	for _, id := range []string{"bob", "acme", "carol", "frank", "dave", "hank", "ivy"} {
		ent(id, strings.ToUpper(id[:1])+id[1:], old, nil)
	}
	ent("gina", "Gina", recent, nil)
	ent("tea", "Tea", old, nil)
	ent("erin", "Erin", recent, nil)
	ent("joe", "Joe", old, map[string]string{"role": "landlord"})
	observed := MemoryProvenance{Source: MemSourceObserved}
	edge("bob", "works_at", "acme", old, observed)           // extracted, a year untouched: fades
	edge("carol", "knows", "frank", old, MemoryProvenance{}) // hand-made: never fades
	edge("gina", "likes", "tea", recent, observed)           // mentioned last week
	hist := observed
	hist.Reason, hist.RetiredAt = RetireSuperseded, recent
	edge("hank", "lived_in", "ivy", old, hist) // history recall still names
	spent := observed
	spent.Reason, spent.RetiredAt = provenance.RetireSwept, now.AddDate(-2, 0, 0)
	edge("gone", "was", "away", old, spent) // retired past retention
	return old, recent
}

// The daily fade retires an extracted link nobody mentioned since the cutoff,
// then any entity it leaves with nothing; a hand-made link, a recent mention,
// a detail and the ends of a kept past relationship all stay. Log-only
// writes nothing.
func TestTheGraphFadeRetiresOnlyWhatNobodyMentioned(t *testing.T) {
	db := memDB(t)
	ns := "agent:x"
	seedFade(t, db, ns)
	before := time.Now().AddDate(0, 0, -180)

	shadow := FadeGraph(db, ns, before, false)
	wantEdges := []string{graphEdgeKey(ns, "bob", "works_at", "acme")}
	wantEnts := []string{graphEntityKey(ns, "acme"), graphEntityKey(ns, "bob"), graphEntityKey(ns, "dave")}
	if !reflect.DeepEqual(shadow.Edges, wantEdges) || !reflect.DeepEqual(shadow.Entities, wantEnts) || shadow.Pruned != 0 {
		t.Fatalf("log-only fade = %+v\nwant edges %v entities %v", shadow, wantEdges, wantEnts)
	}
	if _, ok := GetGraphEntity(db, ns, "bob"); !ok || len(GraphEdgesFrom(db, ns, "bob")) != 1 {
		t.Fatal("log-only fade changed the graph")
	}
	var spent GraphEdge
	if !db.Get(GraphEdgeTable, graphEdgeKey(ns, "gone", "was", "away"), &spent) {
		t.Fatal("log-only fade pruned a retired record")
	}

	applied := FadeGraph(db, ns, before, true)
	if !reflect.DeepEqual(applied.Edges, wantEdges) || !reflect.DeepEqual(applied.Entities, wantEnts) || applied.Pruned != 1 {
		t.Fatalf("applied fade = %+v", applied)
	}
	if db.Get(GraphEdgeTable, graphEdgeKey(ns, "gone", "was", "away"), &spent) {
		t.Error("a retired record past retention was kept")
	}
	for _, id := range []string{"bob", "acme", "dave"} {
		if _, ok := GetGraphEntity(db, ns, id); ok {
			t.Errorf("%s is still live after fading", id)
		}
	}
	if _, ok := FindGraphEntity(db, ns, "Bob"); ok || len(GraphEdgesFrom(db, ns, "bob")) != 0 {
		t.Error("a faded entity or link still answers a lookup")
	}
	for _, id := range []string{"carol", "frank", "gina", "tea", "erin", "joe", "hank", "ivy"} {
		if _, ok := GetGraphEntity(db, ns, id); !ok {
			t.Errorf("%s faded and should not have", id)
		}
	}
	if ents, edges := GraphCounts(db, ns); ents != 8 || edges != 2 {
		t.Errorf("counts after fade = %d entities, %d links; want 8, 2", ents, edges)
	}
	// A store that is not an interned handle reads uncached: the same answers.
	type plainDB struct{ Database }
	plain := plainDB{db}
	if ents, edges := GraphCounts(plain, ns); ents != 8 || edges != 2 {
		t.Errorf("uncached counts after fade = %d entities, %d links; want 8, 2", ents, edges)
	}
	if _, ok := GetGraphEntity(plain, ns, "bob"); ok || len(ListGraphEntities(plain, ns)) != 8 {
		t.Error("an uncached read still sees a faded entity")
	}
	// Faded links are not past relationships.
	for _, e := range RetiredGraphEdgesFrom(db, ns, "bob") {
		if e.Reason != provenance.RetireSwept {
			t.Errorf("faded link retired as %v", e.Reason)
		}
	}
}

// Restore puts back exactly what a fade took, with its clock started over so
// the next pass leaves it; a mention brings a faded entity back on its own.
func TestAFadedGraphComesBack(t *testing.T) {
	db := memDB(t)
	ns := "agent:x"
	seedFade(t, db, ns)
	before := time.Now().AddDate(0, 0, -180)
	f := FadeGraph(db, ns, before, true)
	if n := f.Restore(db, "agent:other"); n != 0 {
		t.Errorf("restore under another namespace put back %d", n)
	}
	if n := f.Restore(db, ns); n != 4 {
		t.Fatalf("restored %d, want 4", n)
	}
	if _, ok := GetGraphEntity(db, ns, "bob"); !ok || len(GraphEdgesFrom(db, ns, "bob")) != 1 {
		t.Fatal("restore did not bring bob and his link back")
	}
	if again := FadeGraph(db, ns, before, true); len(again.Edges)+len(again.Entities) != 0 {
		t.Errorf("the next pass took back what was restored: %+v", again)
	}

	// A mention brings a faded entity back under its own ID, not as a
	// second "Kim" beside the retired one.
	kim, _ := UpsertGraphEntity(db, ns, "person", "Kim", nil, nil)
	FadeGraph(db, ns, time.Now().Add(time.Hour), true) // everything unlinked is "old" now
	if _, ok := GetGraphEntity(db, ns, kim.ID); ok {
		t.Fatal("Kim should have faded")
	}
	back, _ := UpsertGraphEntity(db, ns, "person", "Kim", nil, nil)
	if back.ID != kim.ID {
		t.Errorf("a mention made %q beside the faded %q", back.ID, kim.ID)
	}
	if got, ok := FindGraphEntity(db, ns, "Kim"); !ok || got.ID != kim.ID {
		t.Error("a mention did not bring the faded entity back")
	}
}
