package scribe

import (
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// indexWorld is a vector store, a collections home, an auth store listing
// sam and alex, and Scribe's own store, with a short wait before embedding.
func indexWorld(t *testing.T) *Scribe {
	t.Helper()
	prevRoot, prevVec, prevAuth, prevDelay := RootDB, VectorDB, AuthDB, guideIndexDelay
	RootDB = &DBase{Store: kvlite.MemStore()}
	VectorDB = &DBase{Store: kvlite.MemStore()}
	auth := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return auth }
	guideIndexDelay = 20 * time.Millisecond
	t.Cleanup(func() {
		RootDB, VectorDB, AuthDB, guideIndexDelay = prevRoot, prevVec, prevAuth, prevDelay
		InvalidateChunkCache()
	})
	auth.Set(AuthTable, "user:sam", AuthUser{Username: "sam"})
	auth.Set(AuthTable, "user:alex", AuthUser{Username: "alex"})
	return &Scribe{AppCore: AppCore{DB: &DBase{Store: kvlite.MemStore()}}}
}

// guideChunks is the text of what is embedded for a guide, and the sources
// it went in under.
func guideChunks(id string) (text string, sources map[string]bool) {
	sources = map[string]bool{}
	var b strings.Builder
	for _, c := range ChunksWhere(VectorDB, func(c EmbeddedChunk) bool { return c.ReportID == guideReportID(id) }) {
		b.WriteString(c.Text + "\n")
		sources[c.Source] = true
	}
	return b.String(), sources
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting: %s", what)
}

// A saved guide is embedded under a source of its own once it stops being
// saved, as it stood at the last save, and is no knowledge collection: an
// agent reaches it only by having the guide attached. Deleting the guide
// removes it.
func TestASavedGuideIsEmbeddedUnderItsOwnSource(t *testing.T) {
	T := indexWorld(t)
	udb := UserDB(T.DB, "sam")
	g := Guide{ID: "g1", Title: "Runbook", Owner: "sam", Sections: []Section{{ID: "s1", Title: "Failover", Markdown: "Switch the standby on first.", Order: 1}}}
	g = saveGuide(udb, g)
	g.Sections[0].Markdown = "Drain the primary, then switch the standby on."
	g = saveGuide(udb, g)

	waitUntil(t, "the guide to be embedded", func() bool { txt, _ := guideChunks("g1"); return txt != "" })
	txt, sources := guideChunks("g1")
	if !strings.Contains(txt, "Drain the primary") || strings.Contains(txt, "Switch the standby on first.") {
		t.Errorf("embedded as it stood at the last save only:\n%s", txt)
	}
	if len(sources) != 1 || !sources[guideChunkSource("g1")] {
		t.Errorf("embedded under the guide's own source only: %v", sources)
	}
	if cols := ListCollections(UserDB(CollectionsDB(), "sam"), "sam"); len(cols) != 0 {
		t.Errorf("a guide must not become a knowledge collection: %+v", cols)
	}

	deleteGuide(udb, "sam", "g1")
	if txt, _ := guideChunks("g1"); txt != "" {
		t.Errorf("a deleted guide is still embedded:\n%s", txt)
	}
}

// A guide embedded as it stands is not embedded again, and one emptied is
// removed.
func TestAGuideIsEmbeddedOnlyWhenItsTextChanged(t *testing.T) {
	T := indexWorld(t)
	udb := UserDB(T.DB, "sam")
	g := Guide{ID: "gs", Title: "Notes", Sections: []Section{{Title: "A", Markdown: "some text"}}}
	if !indexGuide(udb, g) {
		t.Fatal("setup: the guide was not embedded")
	}
	if indexGuide(udb, g) {
		t.Error("a guide embedded as it stands was embedded again")
	}
	g.Sections = nil
	indexGuide(udb, g)
	if txt, _ := guideChunks("gs"); txt != "" {
		t.Errorf("a guide with no text left is still embedded:\n%s", txt)
	}
}

// The attached guide's search answers from its embedded passages when they
// match the guide as it stands, and counts words in the guide itself while
// they are behind an edit: the passages would answer for text it no longer
// has.
func TestAnAttachedGuideIsSearchedThroughItsPassages(t *testing.T) {
	T := indexWorld(t)
	udb := UserDB(T.DB, "sam")
	g := Guide{ID: "g2", Title: "Home network", Sections: []Section{
		{Title: "Router", Markdown: "The router reboots itself every night at three.", Order: 1},
		{Title: "Printer", Markdown: "The printer sits on the guest network.", Order: 2},
	}}
	indexGuide(udb, g)
	out := searchGuide(udb, g, "router reboots")
	if !strings.Contains(out, "about \"router reboots\", best first") || !strings.Contains(out, "every night at three") {
		t.Errorf("the search did not answer from the guide's passages:\n%s", out)
	}
	if strings.Contains(out, "guest network") {
		t.Errorf("a passage about something else was returned:\n%s", out)
	}

	g.Sections[0].Markdown = "The router now reboots weekly."
	out = searchGuide(udb, g, "router reboots")
	if strings.Contains(out, "best first") || !strings.Contains(out, "weekly") {
		t.Errorf("behind an edit, the search must count words in the guide as it stands:\n%s", out)
	}
	if _, ok := searchGuideChunks(udb, Guide{ID: "never", Title: "x", Sections: []Section{{Title: "a", Markdown: "b"}}}, "b"); ok {
		t.Error("a guide never embedded cannot be answered from passages")
	}
}

// Guides no save scheduled are embedded by the sweep, and the per-owner
// "Scribe documents" collection 0.9.1096 made is removed, its copy of each
// guide filed under the guide's own source.
func TestTheSweepEmbedsGuidesAndRemovesTheOldCollection(t *testing.T) {
	T := indexWorld(t)
	udb := UserDB(T.DB, "alex")
	udb.Set(guidesTable, "old", Guide{ID: "old", Title: "Old guide", Sections: []Section{{Title: "Intro", Markdown: "written long ago"}}})
	old := legacyScribeDocsCollectionID("alex")
	cdb := UserDB(CollectionsDB(), "alex")
	SaveCollection(cdb, Collection{ID: old, Owner: "alex", Name: "Scribe documents", Scope: CollectionScopeUser, Created: time.Now()})
	IngestDocument(t.Context(), VectorDB, CollectionSource(old), guideReportID("old"), "Old guide", "## Intro\n\nwritten long ago")
	udb.Set(guideIndexTable, "old", map[string]string{"hash": "x", "collection": old})

	T.sweepGuideIndex()
	if _, ok := LoadCollection(cdb, "alex", old); ok {
		t.Error("the old Scribe documents collection is still there")
	}
	txt, sources := guideChunks("old")
	if !strings.Contains(txt, "written long ago") || len(sources) != 1 || !sources[guideChunkSource("old")] {
		t.Errorf("the guide is not embedded under its own source alone: %q %v", txt, sources)
	}
}

// The search tool an attached guide gives an agent is the one that answers
// from the passages.
func TestTheAttachedGuidesSearchToolAnswersFromItsPassages(t *testing.T) {
	src, udb, g := guideSourceFixture(t)
	prevVec := VectorDB
	VectorDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { VectorDB = prevVec; InvalidateChunkCache() })
	if !indexGuide(udb, g) {
		t.Fatal("setup: the guide was not embedded")
	}
	search := toolsByName(src.ItemTools("u", g.ID))["search_dump_triage_guide"]
	out, err := search.Handler(t.Context(), map[string]any{"query": "license server"})
	if err != nil || !strings.Contains(out, "best first") || !strings.Contains(out, "LIC-TIMEOUT") {
		t.Errorf("the tool did not answer from the passages: %v\n%s", err, out)
	}
}
