package scribe

// Guides searched by meaning.
//
// An agent reaches a guide by having it attached in its Sources picker, which
// gives it read_<guide>_guide and search_<guide>_guide (agent_source.go).
// The search counted words, so a question put in other words than the guide
// uses found nothing. Every guide is now embedded, and the search ranks its
// passages by meaning as well as by words (searchGuideChunks), falling back to
// counting words while the embedding is behind the text or the embedder is
// down.
//
// The chunks are the guide's alone: stored under a source of its own
// (guideChunkSource), searched only through that guide's tool, and not a
// knowledge collection, so attaching the guide is the only way an agent
// reaches them. 0.9.1096 put every guide into one "Scribe documents"
// collection per owner, which gave whatever it was attached to all of them;
// the sweep removes it.
//
// Embedded a little after the guide is saved (the co-author saves several
// times in one pass, and each embedding costs embedder calls), and removed
// when the guide is deleted. A sweep a little after start embeds guides no
// save scheduled; one already embedded as it stands is skipped, so a restart
// costs a read of each guide and no embedding.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// guideIndexTable holds, per guide in its owner's store, what was last
// embedded for it.
const guideIndexTable = "guide_search_index"

// guideIndexDelay is how long a guide must go unsaved before it is embedded.
var guideIndexDelay = 30 * time.Second

// guideIndexed is what guideIndexTable records for one guide: the hash of the
// text embedded and the source it went in under. A record from 0.9.1096 has
// no source, so the guide is embedded again under its own.
type guideIndexed struct {
	Hash   string `json:"hash"`
	Source string `json:"source"`
}

// guideChunkSource is the guide's own source in the vector store.
func guideChunkSource(guideID string) string { return "scribe-guide:" + guideID }

// guideReportID is the guide's handle in the vector store, which every
// source shares, so it carries the app's prefix.
func guideReportID(guideID string) string { return "scribe-guide-" + guideID }

// legacyScribeDocsCollectionID is the per-owner collection 0.9.1096 made.
func legacyScribeDocsCollectionID(owner string) string {
	sum := sha256.Sum256([]byte(owner))
	return "scribe-docs-" + hex.EncodeToString(sum[:6])
}

// guideSearchText is the guide as it is embedded: its subtitle, then each
// section with text under its title, in order.
func guideSearchText(g Guide) string {
	secs := append([]Section(nil), g.Sections...)
	sort.SliceStable(secs, func(i, j int) bool { return secs[i].Order < secs[j].Order })
	var b strings.Builder
	if sub := strings.TrimSpace(g.Subtitle); sub != "" {
		b.WriteString(sub + "\n\n")
	}
	for _, s := range secs {
		body := strings.TrimSpace(s.Markdown)
		if body == "" {
			continue
		}
		fmt.Fprintf(&b, "## %s\n\n%s\n\n", firstNonEmpty(strings.TrimSpace(s.Title), "Untitled section"), body)
	}
	return strings.TrimSpace(b.String())
}

// guideIndexState is what g would be recorded as once embedded, and its text.
func guideIndexState(g Guide) (guideIndexed, string, string) {
	text := guideSearchText(g)
	title := firstNonEmpty(strings.TrimSpace(g.Title), "Untitled guide")
	sum := sha256.Sum256([]byte(title + "\n" + text))
	return guideIndexed{Hash: hex.EncodeToString(sum[:]), Source: guideChunkSource(g.ID)}, title, text
}

// guideIndexRun keeps two embeddings of one guide from interleaving: each
// replaces the guide's chunks, and two at once could leave both sets.
var guideIndexRun sync.Mutex

// indexGuide embeds g, unless what is there is already this text. A guide
// with no text has its chunks removed. Reports whether it embedded anything.
func indexGuide(udb Database, g Guide) bool {
	if VectorDB == nil || udb == nil || g.ID == "" {
		return false
	}
	guideIndexRun.Lock()
	defer guideIndexRun.Unlock()
	now, title, text := guideIndexState(g)
	var was guideIndexed
	udb.Get(guideIndexTable, g.ID, &was)
	if text == "" {
		if was.Hash != "" {
			DeleteReportChunks(VectorDB, guideReportID(g.ID))
			udb.Unset(guideIndexTable, g.ID)
		}
		return false
	}
	if was == now {
		return false
	}
	// Ingesting under the guide's report id replaces what was there, under
	// whichever source: 0.9.1096's collection copy goes with it.
	if IngestDocument(AppContext(), VectorDB, now.Source, guideReportID(g.ID), title, text) > 0 {
		udb.Set(guideIndexTable, g.ID, now)
		return true
	}
	return false
}

// searchGuideChunks ranks g's embedded passages for query, by meaning and by
// words. ok is false when they cannot answer for the guide as it stands: not
// embedded, or embedded before its latest edit. The caller then counts words
// in the guide itself.
func searchGuideChunks(udb Database, g Guide, query string) (out string, ok bool) {
	if VectorDB == nil || udb == nil || strings.TrimSpace(query) == "" {
		return "", false
	}
	var was guideIndexed
	now, _, _ := guideIndexState(g)
	if !udb.Get(guideIndexTable, g.ID, &was) || was != now {
		return "", false
	}
	var vec []float32
	if GetEmbeddingConfig().Enabled {
		if v, err := Embed(AppContext(), query); err == nil {
			vec = v
		}
	}
	src := now.Source
	var hits []SearchHit
	for _, h := range HybridSearchByPredicate(VectorDB, func(c EmbeddedChunk) bool { return c.Source == src }, query, vec, 5) {
		if h.Score >= RelevanceFloor {
			hits = append(hits, h)
		}
	}
	name := firstNonEmpty(g.Title, "the guide")
	if len(hits) == 0 {
		return fmt.Sprintf("Nothing in %q is about %q.", name, query), true
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d passage%s of %q about %q, best first:\n", len(hits), plural(len(hits)), name, query)
	for _, h := range hits {
		b.WriteString("\n## " + firstNonEmpty(strings.TrimSpace(h.Section), "(untitled)") + "\n\n")
		b.WriteString(strings.TrimSpace(h.Text))
		b.WriteString("\n")
	}
	return b.String(), true
}

// searchGuide is the search an attached guide answers with: by meaning when
// its embedding is current, else by words.
func searchGuide(udb Database, g Guide, query string) string {
	if out, ok := searchGuideChunks(udb, g, query); ok {
		return out
	}
	return guideSearch(g, query)
}

var (
	guideIndexMu      sync.Mutex
	guideIndexPending = map[string]*time.Timer{}
)

// scheduleGuideIndex embeds g once it has gone guideIndexDelay unsaved. A
// save within that time replaces the one waiting.
func scheduleGuideIndex(udb Database, g Guide) {
	if VectorDB == nil || udb == nil || g.ID == "" {
		return
	}
	guideIndexMu.Lock()
	defer guideIndexMu.Unlock()
	if t, ok := guideIndexPending[g.ID]; ok {
		t.Stop()
	}
	var t *time.Timer
	t = time.AfterFunc(guideIndexDelay, func() {
		guideIndexMu.Lock()
		if guideIndexPending[g.ID] == t {
			delete(guideIndexPending, g.ID)
		}
		guideIndexMu.Unlock()
		indexGuide(udb, g)
	})
	guideIndexPending[g.ID] = t
}

// unindexGuide drops a deleted guide: the embedding waiting for it, its
// chunks and its record.
func unindexGuide(udb Database, id string) {
	guideIndexMu.Lock()
	if t, ok := guideIndexPending[id]; ok {
		t.Stop()
		delete(guideIndexPending, id)
	}
	guideIndexMu.Unlock()
	guideIndexRun.Lock()
	defer guideIndexRun.Unlock()
	DeleteReportChunks(VectorDB, guideReportID(id))
	if udb != nil {
		udb.Unset(guideIndexTable, id)
	}
}

// sweepGuideIndex embeds every user's guides that are not embedded as they
// stand, and removes the "Scribe documents" collection 0.9.1096 made.
func (T *Scribe) sweepGuideIndex() {
	if VectorDB == nil || T.DB == nil {
		return
	}
	embedded, guides, removed := 0, 0, 0
	for _, u := range AuthListUsers(AuthDB()) {
		user := u.Username
		if user == "" {
			continue
		}
		if cdb := UserDB(CollectionsDB(), user); cdb != nil {
			if _, ok := LoadCollection(cdb, user, legacyScribeDocsCollectionID(user)); ok {
				DeleteCollection(cdb, VectorDB, user, legacyScribeDocsCollectionID(user))
				removed++
			}
		}
		udb := UserDB(T.DB, user)
		if udb == nil {
			continue
		}
		for _, g := range listGuides(udb) {
			guides++
			if indexGuide(udb, g) {
				embedded++
			}
		}
	}
	if removed > 0 {
		Log("[scribe] search index: removed %d \"Scribe documents\" collection(s); a guide is searched through its own attachment now", removed)
	}
	if embedded > 0 {
		Log("[scribe] search index: embedded %d of %d guide(s)", embedded, guides)
	}
}

// startGuideIndexSweep runs the sweep once, after the start settles.
func (T *Scribe) startGuideIndexSweep() {
	go func() {
		time.Sleep(45 * time.Second)
		T.sweepGuideIndex()
	}()
}
