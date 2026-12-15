// Package ownreports keeps each person's research reports and debate
// verdicts for search in a collection of their own. A report opens for its
// owner alone, and kept in the deployment's knowledge pool, which every
// person's agents search, its text reached people the report itself refused.
package ownreports

import (
	"context"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// name is what each person's collection of their own research reports and
// debate verdicts is called in their Knowledge list.
const name = "Your research and debates"

// CollectionID is the collection user's own research reports and debate
// verdicts are kept in.
func CollectionID(user string) string {
	return OwnReportsCollectionPrefix + strings.TrimSpace(user)
}

// source makes the person's collection when they have none, and returns the
// source its chunks are kept under; "" with no person or no database.
func source(user string) string {
	user = strings.TrimSpace(user)
	base := CollectionsDB()
	if user == "" || base == nil {
		return ""
	}
	udb := UserDB(base, user)
	if udb == nil {
		return ""
	}
	id := CollectionID(user)
	var existing Collection
	if !udb.Get(CollectionsTable, id, &existing) {
		now := time.Now()
		SaveCollection(udb, Collection{ID: id, Owner: user, Name: name,
			Description: "Your research reports and debate verdicts, added as each finishes. Your agents search it when they have no collections of their own chosen, and any agent you attach it to; nobody else's do.",
			Scope:       CollectionScopeUser, Created: now, Updated: now})
	}
	return CollectionSource(id)
}

// Ingest keeps a research report or debate verdict for search in its owner's
// own collection, replacing what was kept of it before, wherever that was. A
// report with no owner opens for administrators only, so nothing of it is
// kept for search.
func Ingest(ctx context.Context, db Database, owner, reportID, title, report, kind string) int {
	src := source(owner)
	if src == "" {
		DeleteReportChunks(db, reportID)
		return 0
	}
	return IngestReportTitled(ctx, db, src, reportID, title, report, kind)
}

// Move takes the reports named in owners (report id to its owner) out of the
// deployment's pool: each into its owner's own collection, as it is, nothing
// embedded again; one with no owner is taken out and kept nowhere. Returns
// how many chunks moved and how many were taken out.
func Move(db Database, owners map[string]string) (moved, dropped int) {
	if db == nil || len(owners) == 0 {
		return 0, 0
	}
	pool := CollectionSource(DeploymentKnowledgeCollectionID)
	var keep []EmbeddedChunk
	var gone []string
	for _, c := range ChunksWhere(db, func(c EmbeddedChunk) bool {
		_, ok := owners[c.ReportID]
		return ok && c.Source == pool
	}) {
		src := source(owners[c.ReportID])
		if src == "" {
			gone = append(gone, c.ID)
			continue
		}
		c.Source = src
		keep = append(keep, c)
	}
	PutChunks(db, keep)
	DeleteChunksByIDs(db, gone)
	return len(keep), len(gone)
}
