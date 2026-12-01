package ownreports

import (
	"context"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// testStores pins RootDB and VectorDB to fresh in-memory stores for the test.
func testStores(t *testing.T) {
	t.Helper()
	savedRoot, savedVec := RootDB, VectorDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	VectorDB = &DBase{Store: kvlite.MemStore()}
	InvalidateChunkCache()
	t.Cleanup(func() {
		RootDB, VectorDB = savedRoot, savedVec
		InvalidateChunkCache()
	})
}

// A research report or debate verdict is kept for search in its owner's own
// collection, made on first use and named for them, and not in the
// deployment's pool every person's agents search; one with no owner, which
// opens for administrators only, is kept nowhere.
func TestAReportIsKeptInItsOwnersOwnCollection(t *testing.T) {
	testStores(t)
	prev := GetEmbeddingConfig()
	defer SetEmbeddingConfig(prev)
	SetEmbeddingConfig(EmbeddingConfig{})
	ctx := context.Background()
	if n := Ingest(ctx, VectorDB, "alice", "r1", "A question", "## Findings\n\nWhat was found.", "research"); n == 0 {
		t.Fatal("nothing was kept of the owner's report")
	}
	mine := ChunksWhere(VectorDB, func(c EmbeddedChunk) bool { return c.ReportID == "r1" })
	for _, c := range mine {
		if c.Source != CollectionSource(CollectionID("alice")) {
			t.Errorf("a piece of the report is kept under %q", c.Source)
		}
	}
	c, ok := LoadCollection(UserDB(CollectionsDB(), "alice"), "alice", CollectionID("alice"))
	if !ok || c.Name != "Your research and debates" || IsDeploymentScope(c) {
		t.Errorf("the owner's collection: %+v (found %v)", c, ok)
	}
	if _, ok := LoadCollection(UserDB(CollectionsDB(), "bob"), "bob", CollectionID("alice")); ok {
		t.Error("someone else reaches the owner's collection")
	}
	Ingest(ctx, VectorDB, "", "r1", "A question", "## Findings\n\nWhat was found.", "research")
	if left := ChunksWhere(VectorDB, func(c EmbeddedChunk) bool { return c.ReportID == "r1" }); len(left) != 0 {
		t.Errorf("a report with no owner is still kept: %d piece(s)", len(left))
	}
}

// Reports already in the deployment's pool move to their owners' own
// collections as they are, vectors and all; one with no owner is taken out;
// what the pool holds of anything else stays.
func TestReportsInThePoolMoveToTheirOwners(t *testing.T) {
	testStores(t)
	pool := CollectionSource(DeploymentKnowledgeCollectionID)
	PutChunks(VectorDB, []EmbeddedChunk{
		{ID: "c1", Source: pool, ReportID: "r-alice", Text: "alice's finding", Vector: []float32{1, 2}},
		{ID: "c2", Source: pool, ReportID: "r-none", Text: "no owner's"},
		{ID: "c3", Source: pool, ReportID: "admin-doc", Text: "shared on purpose"},
	})
	moved, dropped := Move(VectorDB, map[string]string{"r-alice": "alice", "r-none": ""})
	if moved != 1 || dropped != 1 {
		t.Fatalf("moved %d, dropped %d", moved, dropped)
	}
	got := map[string]EmbeddedChunk{}
	for _, c := range ChunksWhere(VectorDB, func(EmbeddedChunk) bool { return true }) {
		got[c.ID] = c
	}
	if c := got["c1"]; c.Source != CollectionSource(CollectionID("alice")) || len(c.Vector) != 2 || c.Text != "alice's finding" {
		t.Errorf("the owner's piece: %+v", c)
	}
	if _, ok := got["c2"]; ok {
		t.Error("a piece of a report with no owner is still kept")
	}
	if got["c3"].Source != pool {
		t.Error("something else the pool holds was moved")
	}
	if _, ok := LoadCollection(UserDB(CollectionsDB(), "alice"), "alice", CollectionID("alice")); !ok {
		t.Error("the owner's collection was not made for what moved into it")
	}
}
