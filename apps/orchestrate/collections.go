// Document collections — user-owned named buckets of uploaded files,
// attachable to N agents for shared RAG. Distinct from the per-(user,
// agent) Knowledge corpus exposed in the Memory modal: collections are
// curated containers the user manages explicitly, the per-agent
// corpus is the agent's own accumulated knowledge from synthesis,
// closer findings, and per-agent uploads.
//
// Storage:
//   - Collection records live in the caller's per-user udb under
//     collectionsTable. Per-user scope is enforced by udb-isolation;
//     loadCollection refuses cross-user reads via the Owner check.
//   - Document chunks live in the app-wide EmbeddedChunks table with
//     Source = "collection:<collectionID>". The runner can search them
//     by source-prefix without knowing which user owns the collection.
//   - Each upload gets its own ReportID so per-document delete works
//     the same way the per-agent path does.

package orchestrate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/assist"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/core/promotion"
	"github.com/cmcoffee/gohort/core/sourcehooks"
	"github.com/cmcoffee/gohort/core/textutil"
)

// (Collection data layer moved to core/collections.go — Collection
// struct + scope constants + Load/List/Save/Delete + CollectionSource
// all live there now. HTTP handlers, autofill, and suggest endpoints
// stay below; they're orchestrate-specific use sites.)
//
// Local thin wrappers keep the existing call sites here ergonomic
// (lowercase names that match the old style) without forcing every
// reference inside this file to use the package-qualified form.
// Phantom + admin + other apps already use the exported names from
// core directly.
func collectionSource(id string) string                            { return CollectionSource(id) }
func loadCollection(udb Database, u, id string) (Collection, bool) { return LoadCollection(udb, u, id) }
func listCollections(udb Database, u string) []Collection          { return ListCollections(udb, u) }
func saveCollection(udb Database, c Collection)                    { SaveCollection(udb, c) }
func deleteCollection(udb, appDB Database, u, id string) int {
	return DeleteCollection(udb, appDB, u, id)
}

// duplicateCollectionName returns the refusal for giving one of user's
// collections a name another of THEIR OWN already has (case-insensitive), or
// "" when the name is free. exceptID is the collection being renamed, which
// may keep its own name.
//
// Only their own: a colleague's shared "Legal" or the deployment's does not
// take the name from them, since the list shows whose each one is. Two of
// their own under one name is what cannot be told apart, by them on the page
// or by a model choosing an id to attach, and by-name export refuses it.
func duplicateCollectionName(udb Database, user, name, exceptID string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	for _, c := range listCollections(udb, user) {
		if c.Owner != user || c.ID == exceptID {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(c.Name), name) {
			return fmt.Sprintf("you already have a collection named %q (id %s): use that one, or pick a different name", c.Name, c.ID)
		}
	}
	return ""
}

// collectionAccess says whose a listed collection is, in the words a model or
// a person choosing one needs: "yours", "shared by <owner>", or "everyone".
func collectionAccess(c Collection, user string) string {
	switch {
	case IsDeploymentScope(c) && c.Owner == user:
		return "yours, shared with Everyone"
	case IsDeploymentScope(c):
		return "everyone"
	case c.Owner == "" || c.Owner == user:
		return "yours"
	case c.SharedWithAppUsers && c.OwningApp != "" && !SharedWithUser(c.AllowedUsers, c.Owner, user):
		return "shared by " + c.Owner + " through the app " + c.OwningApp
	default:
		return "shared by " + c.Owner
	}
}

// collectionRole is how user holds c, for the collections page's label:
// "yours", "maintain" (they curate it for its owner) or "shared".
func collectionRole(c Collection, user string) string {
	switch {
	case user != "" && c.Owner == user:
		return "yours"
	case CollectionMaintainer(c, user):
		return "maintain"
	}
	return "shared"
}

// Aliases for the old unexported constant names used inside this
// file (HTTP handler reads, etc.). External callers should use
// the exported core.CollectionsTable / core.GlobalCollectionsTable.
const (
	collectionsTable       = CollectionsTable
	globalCollectionsTable = GlobalCollectionsTable
)

// collectionDB returns the database where a collection's vector chunks
// live: the dedicated shared vector store (VectorDB), for both user-
// and deployment-scoped collections. Partitioning is by the
// collectionSource(c.ID) tag, not by which physical store — so the
// scope argument no longer selects the handle. (Collection metadata
// still lives in T.DB / RootDB; this resolver is the chunk store only.)
// Every chunk-touching site in this file routes through here so the
// read / write store stays consistent.
func (T *OrchestrateApp) collectionDB(c Collection) Database {
	return VectorDB
}

// --- HTTP handlers --------------------------------------------------------

// collectionsList and collectionCreate serve the collections-list endpoint.
//
//	GET  /api/collections        → [{id, name, description, chunks, documents, updated}]
//	POST /api/collections        → create (body: {name, description})
func (T *OrchestrateApp) collectionsList(c *jsonapi.Call) (any, error) {
	user, udb := c.User, c.UDB
	cols := listCollections(udb, user)
	type out struct {
		Collection
		Documents int `json:"documents"`
		Chunks    int `json:"chunks"`
		// Role is how this person holds it, for the list's label:
		// "yours", "maintain" or "shared". Worked out per request, never
		// stored.
		Role string `json:"role"`
	}
	// Single pass over EmbeddedChunks instead of one walk per
	// collection. The old shape (collectionStats called per
	// collection) was O(N * M) for N collections + M chunks —
	// 10 collections × 5000 chunks = 50K reads + decryption
	// per page load. Walk once, bucket by collection ID.
	type stats struct{ docs, chunks int }
	statsByID := make(map[string]*stats, len(cols))
	seenReportPerCollection := make(map[string]map[string]bool, len(cols))
	hasDeploymentCol := false
	for _, c := range cols {
		statsByID[c.ID] = &stats{}
		seenReportPerCollection[c.ID] = map[string]bool{}
		if IsDeploymentScope(c) {
			hasDeploymentCol = true
		}
	}
	// countChunks walks one DB and credits stats for any collection
	// chunk whose ID is in the statsByID map.
	countChunks := func(d Database) {
		// Source format: collection:<id> (exact, no suffixes
		// today — collection chunks don't carry topic dims).
		const prefix = "collection:"
		for _, ch := range ChunksWhere(d, func(x EmbeddedChunk) bool { return strings.HasPrefix(x.Source, prefix) }) {
			id := strings.TrimPrefix(ch.Source, prefix)
			s, ok := statsByID[id]
			if !ok {
				continue // chunk from a collection the user doesn't own
			}
			s.chunks++
			seen := seenReportPerCollection[id]
			if !seen[ch.ReportID] {
				seen[ch.ReportID] = true
				s.docs++
			}
		}
	}
	// All collection chunks — user-scoped and deployment-scoped
	// alike — live in the dedicated shared vector store now,
	// partitioned by Source tag. One walk suffices.
	_ = hasDeploymentCol
	countChunks(VectorDB)
	results := make([]out, 0, len(cols))
	for _, c := range cols {
		s := statsByID[c.ID]
		results = append(results, out{
			Collection: c,
			Documents:  s.docs,
			Chunks:     s.chunks,
			Role:       collectionRole(c, user),
		})
	}
	return map[string]any{"collections": results}, nil
}

// collectionCreate makes a new, empty collection.
func (T *OrchestrateApp) collectionCreate(c *jsonapi.Call, body struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// The guided setup's answers (collection_guided.go), all optional.
	guidedCollection
}) (any, error) {
	user, udb := c.User, c.UDB
	name := strings.TrimSpace(body.Name)
	if name == "" {
		return nil, jsonapi.BadRequest("name required")
	}
	if why := duplicateCollectionName(udb, user, name, ""); why != "" {
		return nil, jsonapi.Status(http.StatusConflict, why)
	}
	col := Collection{
		ID:          UUIDv4(),
		Owner:       user,
		Name:        name,
		Description: strings.TrimSpace(body.Description),
		Created:     time.Now(),
	}
	g := body.guidedCollection
	if g.guidedAnswered() {
		col.Description = g.description(body.Description)
		col.FilterRules = g.filterRules()
		col.DocsPerRun = g.docsPerRun()
	}
	saveCollection(udb, col)
	if every := g.autoCuration(); every != "" {
		if err := setRefresh(user, col.ID, every); err != nil {
			Log("[orchestrate.collections] collection %s: Auto-Curation could not be scheduled: %v", col.ID, err)
		}
	}
	attached := g.attach(udb, user, col.ID)
	// To start with: the search, or the plan, starts now, so the page it
	// opens on is already at it.
	if WebSearchAvailable() {
		switch g.starts() {
		case "suggest":
			T.startFindSources(col)
		case "plan":
			T.startDraftPlan(udb, col)
		}
	}
	Log("[orchestrate.collections] user=%q created collection %q (id=%s, kind=%q, auto-curation=%q, attached to %d agent(s))", user, name, col.ID, g.Kind, g.autoCuration(), attached)
	return col, nil
}

// registerCollectionRoutes mounts the per-collection routes:
//
//	GET    /api/collections/{id}                          → record + stats
//	PATCH  /api/collections/{id}                          → rename / update description
//	DELETE /api/collections/{id}                          → delete + wipe chunks
//	POST   /api/collections/{id}/upload                   → upload doc
//	GET    /api/collections/{id}/sources                  → list docs (reportID grouping)
//	DELETE /api/collections/{id}/sources/{reportID}       → delete doc
//	GET    /api/collections/{id}/search?q=...&k=N         → semantic search
func (T *OrchestrateApp) registerCollectionRoutes() {
	T.HandleFunc("/api/collections/{id}", jsonapi.Methods{
		"GET":    jsonapi.Get(T.DB, T.collectionGet),
		"PATCH":  jsonapi.Patch(T.DB, T.collectionPatch),
		"DELETE": jsonapi.Delete(T.DB, T.collectionDelete),
	}.Serve)
	T.HandleFunc("/api/collections/{id}/steward", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.collectionSteward),
		"POST": jsonapi.Post(T.DB, T.collectionStewardSave),
	}.Serve)
	// Run now: the collection's plan, run on its behalf (collection_curate.go).
	T.HandleFunc("/api/collections/{id}/curate", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.collectionCurateItems),
		"POST": jsonapi.Post(T.DB, T.collectionCurateStart),
	}.Serve)
	T.HandleFunc("/api/collections/{id}/curate/progress", jsonapi.Get(T.DB, T.collectionCurateProgress))
	T.HandleFunc("/api/collections/{id}/curate/stop", jsonapi.Post(T.DB, T.collectionCurateStop))
	// What was done to it, for the History dialog (collection_history.go).
	T.HandleFunc("/api/collections/{id}/history", jsonapi.Get(T.DB, T.collectionHistory))
	// A name and description drafted from what the owner said it is for
	// (collection_naming.go).
	T.HandleFunc("/api/collection-suggest", assist.Handler(T.collectionSuggestSpec()))
	// A curated collection refreshed on a schedule (collection_refresh.go).
	RegisterScheduleHandler(collectionRefreshKind, T.handleCollectionRefresh)
	RegisterTaskDescriber(collectionRefreshKind, func(raw json.RawMessage) string {
		var p refreshTask
		if json.Unmarshal(raw, &p) != nil {
			return ""
		}
		name := p.Collection
		if c, ok := loadCollection(UserDB(T.DB, p.Owner), p.Owner, p.Collection); ok && c.Name != "" {
			name = c.Name
		}
		return fmt.Sprintf("collection %q refresh every %s (%s)", name, p.Every, p.Owner)
	})
	// Suggested sources: found, ticked, fetched (collection_suggest.go).
	T.HandleFunc("/api/collections/{id}/suggest", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.collectionSuggestItems),
		"POST": jsonapi.Post(T.DB, T.collectionSuggestStart),
	}.Serve)
	T.HandleFunc("/api/collections/{id}/suggest/progress", jsonapi.Get(T.DB, T.collectionSuggestProgress))
	T.HandleFunc("/api/collections/{id}/suggest/stop", jsonapi.Post(T.DB, T.collectionSuggestStop))
	T.HandleFunc("/api/collections/{id}/suggest/fields", jsonapi.Get(T.DB, T.collectionSuggestFields))
	T.HandleFunc("/api/collections/{id}/suggest/add", jsonapi.Post(T.DB, T.collectionSuggestAdd))
	// The plan, and drafting it (collection_plan.go). Running it is /curate.
	T.HandleFunc("/api/collections/{id}/plan", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.collectionPlan),
		"POST": jsonapi.Post(T.DB, T.collectionPlanSave),
	}.Serve)
	T.HandleFunc("/api/collections/{id}/plan/draft", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.collectionPlanDraftItems),
		"POST": jsonapi.Post(T.DB, T.collectionPlanDraftStart),
	}.Serve)
	T.HandleFunc("/api/collections/{id}/plan/draft/progress", jsonapi.Get(T.DB, T.collectionPlanDraftProgress))
	T.HandleFunc("/api/collections/{id}/plan/draft/stop", jsonapi.Post(T.DB, T.collectionPlanDraftStop))
	T.HandleFunc("/api/collections/{id}/suggestions", jsonapi.Get(T.DB, T.collectionSuggestions))
	T.HandleFunc("/api/collections/{id}/suggestions/settings", jsonapi.Post(T.DB, T.collectionSuggestionsSettings))
	T.HandleFunc("/api/collections/{id}/suggestions/dismiss", jsonapi.Post(T.DB, T.collectionSuggestionDismiss))
	T.HandleFunc("/api/collections/{id}/suggestions/fetch", jsonapi.Post(T.DB, T.collectionSuggestionFetch))
	// Pages the collection check held for the owner (collection_held.go).
	T.HandleFunc("/api/collections/{id}/held", jsonapi.Get(T.DB, T.collectionHeld))
	T.HandleFunc("/api/collections/{id}/held/add", jsonapi.Post(T.DB, T.collectionHeldAdd))
	T.HandleFunc("/api/collections/{id}/held/replace", jsonapi.Post(T.DB, T.collectionHeldReplace))
	T.HandleFunc("/api/collections/{id}/held/keep", jsonapi.Post(T.DB, T.collectionHeldKeep))
	T.HandleFunc("/api/collections/{id}/held/settle", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.collectionHeldSettleItems),
		"POST": jsonapi.Post(T.DB, T.collectionHeldSettleStart),
	}.Serve)
	T.HandleFunc("/api/collections/{id}/held/settle/progress", jsonapi.Get(T.DB, T.collectionHeldSettleProgress))
	T.HandleFunc("/api/collections/{id}/held/settle/stop", jsonapi.Post(T.DB, T.collectionHeldSettleStop))
	T.HandleFunc("/api/collections/{id}/paste", jsonapi.Post(T.DB, T.collectionPaste))
	T.HandleFunc("/api/collections/{id}/sources", jsonapi.Get(T.DB, T.collectionSources))
	T.HandleFunc("/api/collections/{id}/sources/{doc}", jsonapi.Delete(T.DB, T.collectionSourceDelete))
	// Older versions, and the agents that may submit (collection_submit.go).
	T.HandleFunc("/api/collections/{id}/sources/{doc}/superseded", jsonapi.Post(T.DB, T.collectionSuperseded))
	T.HandleFunc("/api/collections/{id}/submitters", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.collectionSubmitters),
		"POST": jsonapi.Post(T.DB, T.collectionSubmittersSave),
	}.Serve)
	T.HandleFunc("/api/collections/{id}/search", jsonapi.Get(T.DB, T.collectionSearch))
	T.HandleFunc("/api/collections/{id}/autofill", jsonapi.Post(T.DB, T.collectionAutofill))
	T.HandleFunc("/api/collections/{id}/research", jsonapi.Post(T.DB, T.collectionResearch))
	T.HandleFunc("/api/collections/{id}/audit", jsonapi.Post(T.DB, T.collectionAudit))
	T.HandleFunc("/api/collections/{id}/research/progress", jsonapi.Get(T.DB, T.collectionResearchProgress))
	T.HandleFunc("/api/collections/{id}/research/stop", jsonapi.Post(T.DB, T.collectionResearchStop))
	T.HandleFunc("/api/collections/{id}/audit/progress", jsonapi.Get(T.DB, T.collectionAuditProgress))
	T.HandleFunc("/api/collections/{id}/audit/stop", jsonapi.Post(T.DB, T.collectionAuditStop))
	// ✨ Get assistance with the description: the shared assist window's
	// conversation, behind the collection's gate (collection_assist.go).
	T.HandleFunc("/api/collections/{id}/assist", T.signedIn(func(w http.ResponseWriter, r *http.Request, user string, udb Database) {
		if c, err := T.collectionFor(r, user, udb, "assist"); err != nil {
			jsonapi.Fail(w, r, err)
		} else {
			T.handleCollectionAssist(w, r, c)
		}
	}))
	// An upload and a download: raw, behind the same gate.
	T.HandleFunc("/api/collections/{id}/upload", T.signedIn(func(w http.ResponseWriter, r *http.Request, user string, udb Database) {
		if c, err := T.collectionFor(r, user, udb, "upload"); err != nil {
			jsonapi.Fail(w, r, err)
		} else {
			T.handleCollectionUpload(w, r, user, c)
		}
	}))
	T.HandleFunc("/api/collections/{id}/export", T.signedIn(func(w http.ResponseWriter, r *http.Request, user string, udb Database) {
		if c, err := T.collectionFor(r, user, udb, "export"); err != nil {
			jsonapi.Fail(w, r, err)
		} else {
			T.handleCollectionExport(w, r, user, c)
		}
	}))
}

// collectionAt is the collection the path names, for one action, behind the
// one write gate every collection route shares: a 404 for one the caller
// cannot see, a 403 for an action they may not take on it.
//
// One gate, rather than a check inside each handler. loadCollection admits
// the owner, anybody it was shared with, and every user when it is
// deployment-wide — which is right for reading and was being used for
// everything. Sharing a collection handed the recipient upload, paste,
// sources, autofill and research on it, and renaming or re-scoping it
// besides: nobody granted that, it was the absence of a check. Publishing one
// deployment-wide handed it to everybody.
//
// It matters more than "somebody added a file". An agent takes its
// collections as ground truth, so whoever can write to one decides what every
// agent reading it believes, and they will believe it confidently.
func (T *OrchestrateApp) collectionAt(call *jsonapi.Call, action string) (Collection, error) {
	return T.collectionFor(call.R, call.User, call.UDB, action)
}

// collectionFor is collectionAt for a raw route.
func (T *OrchestrateApp) collectionFor(r *http.Request, user string, udb Database, action string) (Collection, error) {
	c, found := loadCollection(udb, user, r.PathValue("id"))
	if !found {
		return Collection{}, errNotFound
	}
	if why := collectionWriteRefusal(c, user, action, r.Method, RequestIsAdmin(r)); why != "" {
		return Collection{}, jsonapi.Forbidden(why)
	}
	return c, nil
}

// collectionGet is the record with its document and chunk counts.
func (T *OrchestrateApp) collectionGet(call *jsonapi.Call) (any, error) {
	c, cerr := T.collectionAt(call, "")
	if cerr != nil {
		return nil, cerr
	}
	docs, chunks := collectionStats(VectorDB, c.ID)
	// How often its plan runs on its own, for the page header's Auto-Curation
	// line. The owner's alone: the schedule is theirs, and the header speaks
	// to them.
	autoCuration := ""
	if c.Owner == call.User {
		autoCuration = autoCurationOf(c)
	}
	// What this viewer may do, so the page offers only that; the gate
	// (collectionWriteRefusal) still decides every change. The plan's rules
	// are the owner's, like the rest of the plan; the articles list is for
	// whoever may add to it.
	access := collectionLevel(c, call.User, RequestIsAdmin(call.R))
	rules, articles := "", []map[string]string{}
	if access == accessOwner {
		rules = c.FilterRules
	}
	if access != accessRead {
		articles = articleRows(c)
	}
	return map[string]any{
		"access":        access,
		"auto_curation": autoCuration,
		"id":            c.ID,
		"owner":         c.Owner,
		"name":          c.Name,
		"description":   c.Description,
		"created":       c.Created,
		"updated":       c.Updated,
		"documents":     docs,
		"chunks":        chunks,
		"filter_rules":  rules,
		// Each listed article with the address it was fetched from, or none
		// yet, so the page can say which ones are in.
		"articles":        articles,
		"suggestions_off": c.SuggestionsOff,
		// The app it is part of, and whether that app opens it to everyone
		// who can open the app, for the page's line on who has it.
		"owning_app":            c.OwningApp,
		"shared_with_app_users": c.SharedWithAppUsers && c.OwningApp != "",
		// The share picker reads what it will patch back, so the field
		// has to be on the wire or it opens empty and the first save
		// silently clears the share.
		// Everyone first while it is shared with everybody or waiting for
		// an administrator to agree (sharing, phase 3).
		"allowed_users": withEveryone(nonNilUsers(c.AllowedUsers), IsDeploymentScope(c) || collectionEveryonePending(c)),
		"contributors":  nonNilUsers(c.Contributors),
		"maintainers":   nonNilUsers(c.Maintainers),
	}, nil
}

// collectionPatch is what the collection editor and the share picker save:
// every field optional, absent meaning unchanged.
type collectionPatch struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
	FilterRules *string `json:"filter_rules"`
	// The articles a plan run fetches first, the whole list. An entry taken
	// off it forgets where it was fetched from; its document stays.
	Articles       *[]string `json:"articles"`
	SuggestionsOff *bool     `json:"suggestions_off"`
	// Who else may attach and search this. Absent means unchanged,
	// like every other field here, so a rename cannot clear a share
	// it never showed.
	AllowedUsers *[]string `json:"allowed_users"`
	// Who may ADD to it. A subset of the above, and its own
	// decision: reading a corpus tells you what somebody knows,
	// writing to it decides what every agent reading it believes.
	Contributors *[]string `json:"contributors"`
	// Who looks after it (Collection.Maintainers). The owner's to set; a
	// person made one is shared it too, since they curate what they read.
	Maintainers *[]string `json:"maintainers"`
	// "user" or "deployment". Widening is requested, narrowing is
	// applied; both handled before the ordinary field edits below,
	// because either one moves the record to a different pool and
	// the edits would be written to the pool it just left.
	Scope *string `json:"scope"`
}

// collectionPatch applies a partial edit; widening the scope files a request.
func (T *OrchestrateApp) collectionPatch(call *jsonapi.Call, body collectionPatch) (any, error) {
	c, cerr := T.collectionAt(call, "")
	if cerr != nil {
		return nil, cerr
	}
	r, user, udb := call.R, call.User, call.UDB
	// A maintainer reaches this PATCH to curate, and only that: what it takes
	// in and how. The name and everything about who reaches it are the
	// owner's, so naming any of them is refused rather than dropped.
	if CollectionMaintainer(c, user) {
		if body.Name != nil || body.Scope != nil || body.AllowedUsers != nil || body.Contributors != nil || body.Maintainers != nil {
			return nil, jsonapi.Forbidden("\"" + c.Name + "\" belongs to " + c.Owner + ": you maintain what is in it, but its name and who it reaches are theirs")
		}
	}
	// Everyone rides in the share list (sharing, phase 3): it is the
	// deployment scope below, asked for or taken back from the picker.
	// Taking it out brings the collection back to its owner first, so the
	// names posted with it land on the record they are for.
	var everyone, settle bool
	if body.AllowedUsers != nil && c.Owner != "" && c.Owner == user && body.Scope == nil {
		var names []string
		names, everyone = splitEveryone(*body.AllowedUsers)
		body.AllowedUsers, settle = &names, true
		if !everyone && IsDeploymentScope(c) {
			if err := NarrowCollectionToOwner(user, c.ID); err != nil {
				return nil, jsonapi.BadRequest(err.Error())
			}
			back, ok := loadCollection(udb, user, c.ID)
			if !ok {
				return nil, errNotFound
			}
			c = back
		}
	}
	if body.Name != nil {
		if name := strings.TrimSpace(*body.Name); name != "" {
			// A rename onto another of the owner's names makes the
			// same pair a second create would.
			if why := duplicateCollectionName(udb, c.Owner, name, c.ID); why != "" {
				return nil, jsonapi.Status(http.StatusConflict, why)
			}
			c.Name = name
		}
	}
	if body.Description != nil {
		c.Description = strings.TrimSpace(*body.Description)
	}
	if body.FilterRules != nil {
		c.FilterRules = strings.TrimSpace(*body.FilterRules)
	}
	if body.Articles != nil {
		list, err := normalizeArticles(*body.Articles)
		if err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
		c.Articles = list
		fetched := map[string]string{}
		for _, a := range list {
			if from := c.ArticlesFetched[a]; from != "" {
				fetched[a] = from
			}
		}
		c.ArticlesFetched = fetched
	}
	if body.SuggestionsOff != nil {
		c.SuggestionsOff = *body.SuggestionsOff
	}
	if body.Scope != nil {
		// Widening reaches every user's agents, so it is an
		// administrator's decision and the owner asks: the same route
		// tools, apps and agents take. Narrowing is the owner's and
		// applies at once, because nobody needs permission to stop
		// sharing. See core/collection_promotion.go.
		if c.Owner != "" && c.Owner != user {
			return nil, jsonapi.Forbidden("only the owner can change who this is shared with")
		}
		switch strings.ToLower(strings.TrimSpace(*body.Scope)) {
		case CollectionScopeDeployment:
			if IsDeploymentScope(c) {
				break // already there; nothing to ask for
			}
			if RequestIsAdmin(r) {
				if err := PromoteCollectionToDeployment(user, c.ID); err != nil {
					return nil, jsonapi.BadRequest(err.Error())
				}
			} else if err := CreatePromotionRequest(AuthDB(), user, CollectionPromotionKind, c.ID, ""); err != nil {
				return nil, jsonapi.BadRequest(err.Error())
			}
			return map[string]any{"ok": true, "requested": !RequestIsAdmin(r)}, nil
		case CollectionScopeUser, "":
			if IsDeploymentScope(c) {
				if err := NarrowCollectionToOwner(user, c.ID); err != nil {
					return nil, jsonapi.BadRequest(err.Error())
				}
				return map[string]any{"ok": true}, nil
			}
		default:
			return nil, jsonapi.BadRequest("scope must be user or deployment")
		}
	}
	if body.AllowedUsers != nil {
		// Only the OWNER shares. A recipient resolves this collection
		// through LoadCollection, so without this check a share would
		// carry the right to re-share somebody else's documents.
		if c.Owner != "" && c.Owner != user {
			return nil, jsonapi.Forbidden("only the owner can change who this is shared with")
		}
		c.AllowedUsers = *body.AllowedUsers
		// Somebody taken off the share cannot stay a contributor to it.
		// A list that outlived the access it narrowed would be waiting
		// to hand write back the day they were re-shared.
		c.Contributors = keepOnly(c.Contributors, c.AllowedUsers)
		c.Maintainers = keepOnly(c.Maintainers, c.AllowedUsers)
	}
	if body.Contributors != nil {
		if c.Owner != "" && c.Owner != user {
			return nil, jsonapi.Forbidden("only the owner decides who may add to this")
		}
		// Contributors are a subset of the people it is shared with:
		// somebody who cannot see what is already in a corpus would be
		// writing into it blind.
		names, _ := splitEveryone(*body.Contributors)
		c.Contributors = keepOnly(names, c.AllowedUsers)
	}
	if body.Maintainers != nil {
		if c.Owner != "" && c.Owner != user {
			return nil, jsonapi.Forbidden("only the owner decides who looks after this")
		}
		// Somebody made a maintainer reads it too: curating what you cannot
		// see is not curating. Added to the share rather than refused.
		// Everyone reads; it never maintains, and must not ride from
		// here into the share list as a name.
		names, _ := splitEveryone(*body.Maintainers)
		c.Maintainers = normalizeShareList(names, c.Owner)
		for _, m := range c.Maintainers {
			if !slices.Contains(c.AllowedUsers, m) {
				c.AllowedUsers = append(c.AllowedUsers, m)
			}
		}
	}
	// The owner's record, wherever the edit came from: a maintainer's own
	// store holds no copy of it.
	saveCollection(T.collectionHome(udb, c), c)
	if settle {
		if err := T.settleCollectionEveryone(r, user, c, everyone); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	}
	return c, nil
}

// collectionEveryonePending is whether a request to share c with Everyone
// waits for an administrator.
func collectionEveryonePending(c Collection) bool {
	return !IsDeploymentScope(c) && AuthDB != nil && PendingPromotion(AuthDB(), c.Owner, CollectionPromotionKind, c.ID)
}

// settleCollectionEveryone applies one save's Everyone: filed for an
// administrator, or applied at once when one saves; taken out, a waiting
// request is withdrawn (the narrowing itself happened before the save).
func (T *OrchestrateApp) settleCollectionEveryone(r *http.Request, user string, c Collection, want bool) error {
	if AuthDB == nil {
		return nil
	}
	a := promotion.EveryoneAsk{Kind: CollectionPromotionKind, Owner: user, ID: c.ID, Admin: RequestIsAdmin(r),
		Note: "Collection " + strconv.Quote(c.Name) + ": everyone can attach and search it"}
	if want {
		a.Want = promotion.EveryoneOn
	}
	if IsDeploymentScope(c) {
		a.Has = promotion.EveryoneOn
	}
	level, err := promotion.AskEveryone(AuthDB(), a)
	if err != nil {
		return err
	}
	if level != "" && !IsDeploymentScope(c) {
		return PromoteCollectionToDeployment(user, c.ID)
	}
	return nil
}

// collectionDelete removes the collection and its chunks.
func (T *OrchestrateApp) collectionDelete(call *jsonapi.Call, _ struct{}) (any, error) {
	c, cerr := T.collectionAt(call, "")
	if cerr != nil {
		return nil, cerr
	}
	user, udb := call.User, call.UDB
	T.dropAllSuggestions(c)
	// The chunks are in the vector store, not the app's own database: given
	// T.DB, a deleted collection's text stayed searchable by its id.
	removed := deleteCollection(udb, VectorDB, user, c.ID)
	Log("[orchestrate.collections] user=%q deleted collection %q (id=%s, %d chunks removed)", user, c.Name, c.ID, removed)
	return map[string]int{"removed": removed}, nil
}

// handleCollectionExport downloads the collection as a 1-item
// gohort.bundle/v1: the same wire format the admin artifact surface uses, so
// the file imports anywhere bundles do. Addressed by ID so the export is
// unambiguous under renamed or duplicate display names. Chunk text travels,
// vectors don't (the importer re-embeds).
func (T *OrchestrateApp) handleCollectionExport(w http.ResponseWriter, r *http.Request, user string, c Collection) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	bundle, err := ExportArtifactBundle(RootDB, []ArtifactSel{{Type: "collection", Name: c.ID, Owner: user}})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	filename := strings.ReplaceAll(strings.TrimSpace(c.Name), `"`, "") + ".gohort.json"
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(bundle)
}

// collectionResearchBody is a seed-research run: one topic or several.
type collectionResearchBody struct {
	Topic  string   `json:"topic"`
	Topics []string `json:"topics"`
}

// collectionResearch runs the seed-research agent on one or more topics
// (web search + source fetch + cited synthesis) and ingests each synthesized,
// cited report into the collection as a document. Distinct from autofill
// (which ingests RAW source pages): this stores distilled, cited findings, the
// higher-quality material for a knowledge base. Each topic is an agent loop of
// tens of seconds to minutes, so it runs on the collection's run list
// (curations), past the page: the page watches /research/progress, rejoins a
// run going when it opens, and stops one with /research/stop.
func (T *OrchestrateApp) collectionResearch(call *jsonapi.Call, body *collectionResearchBody) (any, error) {
	if body == nil {
		body = &collectionResearchBody{}
	}
	c, cerr := T.collectionAt(call, "research")
	if cerr != nil {
		return nil, cerr
	}
	user := call.User
	topics := normalizeQueries(append(body.Topics, body.Topic))
	if len(topics) == 0 {
		return nil, jsonapi.BadRequest("a topic is required")
	}
	// Cap per request so one click can't fan out into an unbounded run.
	if len(topics) > 5 {
		topics = topics[:5]
	}
	chunkDB := T.collectionDB(c)
	before, _ := collectionStats(VectorDB, c.ID)
	count := func() int { n, _ := collectionStats(VectorDB, c.ID); return n }
	_, started := curations.start(researchKey(c.ID), c, "Researching", before, count, func(ctx context.Context, note func(string)) (string, error) {
		return T.researchTopics(ctx, c, user, chunkDB, topics, note)
	})
	if !started {
		return map[string]any{"running": true, "message": "Already researching for this collection"}, nil
	}
	return map[string]any{"running": true}, nil
}

// collectionResearchRun is one run of the seed-research agent for a research
// or an audit run: a test stands in for the agent here.
var collectionResearchRun = func(T *OrchestrateApp, ctx context.Context, user, prompt string) (string, error) {
	return T.RunAgentSync(ctx, user, user, "seed-research", prompt)
}

func researchKey(id string) string { return "research:" + id }
func auditKey(id string) string    { return "audit:" + id }

// researchTopics is a research run's work: each topic researched and its
// write-up added, in order, until the run is stopped. Stop is read as each
// run comes back: one asked for while a write-up is stored starts the next
// run on an ended context, which comes back at once. What it says back is
// only what the document count cannot: the topics that came back empty.
func (T *OrchestrateApp) researchTopics(ctx context.Context, c Collection, user string, chunkDB Database, topics []string, note func(string)) (string, error) {
	ingested := 0
	var failures []string
	for i, topic := range topics {
		note(fmt.Sprintf("%d of %d: %s", i+1, len(topics), textutil.Clip(topic, 80)))
		report, err := collectionResearchRun(T, ctx, user, topic)
		if ctx.Err() != nil {
			break
		}
		if err != nil || strings.TrimSpace(report) == "" {
			Log("[orchestrate.collections] research %q for collection %q failed: %v", topic, c.Name, err)
			failures = append(failures, topic)
			continue
		}
		reportID := fmt.Sprintf("research-%s-%d", c.ID, time.Now().UnixNano())
		// Stored whole even when Stop comes meanwhile: half a document is
		// worse than one more. Stop takes effect at the next topic.
		IngestReportTitled(context.WithoutCancel(ctx), chunkDB, collectionSource(c.ID), reportID, topic, report, "research")
		ingested++
	}
	if ingested == 0 && len(failures) > 0 && ctx.Err() == nil {
		return "", fmt.Errorf("research produced nothing to add: try a more specific topic")
	}
	if len(failures) > 0 {
		return "Nothing came back for: " + strings.Join(failures, ", ") + ".", nil
	}
	return "", nil
}

func (T *OrchestrateApp) collectionResearchProgress(call *jsonapi.Call) (any, error) {
	c, err := T.collectionAt(call, "research")
	if err != nil {
		return nil, err
	}
	if run, ok := curations.get(researchKey(c.ID)); ok {
		return run.status(), nil
	}
	return map[string]any{}, nil
}

func (T *OrchestrateApp) collectionResearchStop(call *jsonapi.Call, _ struct{}) (any, error) {
	c, err := T.collectionAt(call, "research")
	if err != nil {
		return nil, err
	}
	if run, ok := curations.get(researchKey(c.ID)); ok {
		run.stop()
	}
	return map[string]any{"ok": true}, nil
}

// collectionAuditCap bounds how many documents one audit click checks. Each
// audited doc is a full seed-research run (tens of seconds + tokens), so we cap
// and audit the OLDEST documents first — the ones most likely to be stale.
const collectionAuditCap = 6

// auditReports is each collection's latest audit report, written as each
// document is checked, so a stopped audit keeps what it found. Read with the
// run's outcome (collectionAuditProgress), and gone when the run is.
var auditReports sync.Map // collection id -> string

// collectionAudit checks a collection for staleness: it walks the
// collection's documents (oldest first), dispatches the seed-research agent over
// each one's topic to find what has changed since it was ingested, and builds a
// per-document markdown report with cited findings — the read-side counterpart to
// "Research & add". Bounded by collectionAuditCap per click so one button press
// can't fan out into an unbounded (and expensive) run. Runs on the
// collection's run list past the page, as research does: /audit/progress
// carries the report once it ends. Symmetric with the guide Audit, but
// per-document because a collection is a bag of documents, not one narrative.
func (T *OrchestrateApp) collectionAudit(call *jsonapi.Call, _ struct{}) (any, error) {
	c, cerr := T.collectionAt(call, "audit")
	if cerr != nil {
		return nil, cerr
	}
	user := call.User
	// Enumerate documents (group chunks by reportID), capturing the topic Title
	// and the most-recent ingest date per doc.
	docs := map[string]*auditDoc{}
	source := collectionSource(c.ID)
	for _, ch := range ChunksWhere(T.collectionDB(c), func(x EmbeddedChunk) bool { return x.Source == source }) {
		d, ok := docs[ch.ReportID]
		if !ok {
			d = &auditDoc{reportID: ch.ReportID}
			docs[ch.ReportID] = d
		}
		if ch.Title != "" {
			d.title = ch.Title
		} else if sect := stripChunkPartSuffix(ch.Section); sect != "" && (d.title == "" || len(sect) < len(d.title)) {
			d.title = sect
		}
		if ch.Date > d.latest {
			d.latest = ch.Date
		}
	}
	total := len(docs)
	if total == 0 {
		return map[string]any{"running": false, "message": "This collection has no documents yet: nothing to audit."}, nil
	}
	ordered := make([]*auditDoc, 0, total)
	for _, d := range docs {
		ordered = append(ordered, d)
	}
	// Oldest first — the stalest candidates get audited within the cap.
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].latest < ordered[j].latest })
	checked := ordered
	if len(checked) > collectionAuditCap {
		checked = checked[:collectionAuditCap]
	}
	_, started := curations.start(auditKey(c.ID), c, "Auditing", 0, nil, func(ctx context.Context, note func(string)) (string, error) {
		return T.auditDocs(ctx, c, user, checked, total, note)
	})
	if !started {
		return map[string]any{"running": true, "message": "Already auditing this collection"}, nil
	}
	return map[string]any{"running": true}, nil
}

// auditDoc is one document an audit checks.
type auditDoc struct {
	reportID string
	title    string
	latest   string
}

// auditDocs is an audit run's work: each document checked in turn, the
// report kept up to date in auditReports as it goes, until the run is
// stopped. Stop is read as each check comes back: one asked for between
// checks starts the next on an ended context, which comes back at once.
func (T *OrchestrateApp) auditDocs(ctx context.Context, c Collection, user string, checked []*auditDoc, total int, note func(string)) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "# Collection audit: %s\n\n", c.Name)
	if total > len(checked) {
		fmt.Fprintf(&b, "_Checked the %d oldest of %d documents (most likely to be stale). The %d newer document(s) were not checked this run._\n\n", len(checked), total, total-len(checked))
	} else {
		fmt.Fprintf(&b, "_Checked all %d document(s) for currency as of today._\n\n", total)
	}
	auditReports.Store(c.ID, b.String())
	done, failed := 0, 0
	for i, d := range checked {
		title := firstNonEmptyStr(d.title, "Untitled document")
		note(fmt.Sprintf("%d of %d: %s", i+1, len(checked), textutil.Clip(title, 80)))
		sample := FetchCollectionDoc(CollectionsDB(), user, []string{c.ID}, d.reportID, 2000)
		dateClause := ""
		if d.latest != "" {
			dateClause = " on " + d.latest
		}
		prompt := "A document was added to a knowledge collection" + dateClause + ". Check whether its content is still accurate and current AS OF TODAY. Research the current state of what it covers, then report CONCISELY:\n" +
			"- Is it still correct?\n" +
			"- What (if anything) has CHANGED since it was written: renamed/deprecated/superseded items, changed defaults, newer versions? Cite a source for any change.\n" +
			"- Keep as-is, update, or replace?\n" +
			"If it is still fully current, say so in one line.\n\n" +
			"DOCUMENT TITLE: " + title + "\n\nDOCUMENT CONTENT:\n" + sample
		verdict, err := collectionResearchRun(T, ctx, user, prompt)
		if ctx.Err() != nil {
			fmt.Fprintf(&b, "_Stopped: the %d document(s) from this point were not checked._\n", len(checked)-i)
			break
		}
		fmt.Fprintf(&b, "## %s\n\n", title)
		if d.latest != "" {
			fmt.Fprintf(&b, "_ingested %s_\n\n", d.latest)
		}
		if err != nil || strings.TrimSpace(verdict) == "" {
			Log("[orchestrate.collections] audit of %q in %q failed: %v", title, c.Name, err)
			b.WriteString("_Audit failed for this document: try again._\n\n")
			failed++
		} else {
			b.WriteString(strings.TrimSpace(verdict) + "\n\n")
			done++
		}
		auditReports.Store(c.ID, b.String())
	}
	auditReports.Store(c.ID, b.String())
	out := fmt.Sprintf("Checked %d of %d document(s).", done, len(checked))
	if failed > 0 {
		out += fmt.Sprintf(" %d could not be checked.", failed)
	}
	return out, nil
}

// collectionAuditProgress is the audit run's status, with its report once it
// has ended.
func (T *OrchestrateApp) collectionAuditProgress(call *jsonapi.Call) (any, error) {
	c, err := T.collectionAt(call, "audit")
	if err != nil {
		return nil, err
	}
	run, ok := curations.get(auditKey(c.ID))
	if !ok {
		return map[string]any{}, nil
	}
	st := run.status()
	if _, ended := st["outcome"]; ended {
		if rep, _ := auditReports.Load(c.ID); rep != nil && rep.(string) != "" {
			st["report"] = rep.(string)
		}
	}
	return st, nil
}

func (T *OrchestrateApp) collectionAuditStop(call *jsonapi.Call, _ struct{}) (any, error) {
	c, err := T.collectionAt(call, "audit")
	if err != nil {
		return nil, err
	}
	if run, ok := curations.get(auditKey(c.ID)); ok {
		run.stop()
	}
	return map[string]any{"ok": true}, nil
}

// documentUploadBodyBytes is how large a document upload's request may be. The
// file arrives base64 in JSON, a third larger than itself, so the server-wide
// body cap would refuse a document of about 46 MB; these routes had no cap at
// all before it, and a long PDF is a normal thing to hand a corpus.
const documentUploadBodyBytes = 256 << 20

// handleCollectionUpload extracts + ingests a document under the
// collection's source prefix. Mirrors handleAgentKnowledgeUpload but
// writes to collection:<id> instead of orchestrate:<user>:<agent>:attachments.
func (T *OrchestrateApp) handleCollectionUpload(w http.ResponseWriter, r *http.Request, user string, c Collection) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	netgate.RaiseBodyLimit(r, documentUploadBodyBytes)
	var body struct {
		Name     string `json:"name"`
		MimeType string `json:"mime_type"`
		Data     string `json:"data"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		http.Error(w, "name required", http.StatusBadRequest)
		return
	}
	raw, err := base64.StdEncoding.DecodeString(body.Data)
	if err != nil {
		http.Error(w, "data: not valid base64", http.StatusBadRequest)
		return
	}
	text, err := ExtractDocument(r.Context(), DocumentAttachment{
		Name:     name,
		MimeType: body.MimeType,
		Data:     raw,
	})
	if err != nil {
		http.Error(w, "extract failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	text = strings.TrimSpace(text)
	const minUploadChars = 200
	if len(text) < minUploadChars {
		http.Error(w, fmt.Sprintf("extracted text too short (%d chars): minimum is %d", len(text), minUploadChars), http.StatusBadRequest)
		return
	}
	reportID := fmt.Sprintf("collection-%s-%d", c.ID, time.Now().UnixNano())
	doc := "## " + name + "\n\n" + text
	chunkDB := T.collectionDB(c)
	IngestDocument(r.Context(), chunkDB, collectionSource(c.ID), reportID, name, doc)
	// Bump the collection's updated timestamp so the list reorders.
	if udb, ok := requireUDB(w, r, T.DB); ok {
		fresh, found := loadCollection(udb, user, c.ID)
		if found {
			saveCollection(udb, fresh)
		}
	}
	chunks := countReportChunks(chunkDB, reportID)
	Log("[orchestrate.collections] user=%q uploaded %q to %q (%d chars → %d chunks, reportID=%s)",
		user, name, c.Name, len(text), chunks, reportID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":     reportID,
		"name":   name,
		"chunks": chunks,
	})
}

// collectionPaste adds pasted text to the collection as one document.
//
//	POST /api/collections/{id}/paste  {title, text}
//	→ {id, name, chunks, format, replaced}
//
// The paste box is how a user puts their OWN material in — a runbook, a
// meeting note, a config dump — without saving a file first. See
// pasteIntoCollection for the format rule and the replace-by-title rule.
func (T *OrchestrateApp) collectionPaste(call *jsonapi.Call, body struct {
	Title string `json:"title"`
	Text  string `json:"text"`
}) (any, error) {
	c, cerr := T.collectionAt(call, "paste")
	if cerr != nil {
		return nil, cerr
	}
	r, user := call.R, call.User
	res, err := pasteIntoCollection(r.Context(), T.collectionDB(c), c, body.Title, body.Text)
	if err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	if udb := call.UDB; udb != nil {
		if fresh, found := loadCollection(udb, user, c.ID); found {
			saveCollection(udb, fresh) // bump Updated so the list reorders
		}
	}
	Log("[orchestrate.collections] user=%q pasted %q (%s) into %q (%d chars → %d chunks, replaced=%v)",
		user, res.Name, res.Format, c.Name, len(body.Text), res.Chunks, res.Replaced)
	return res, nil
}

// pasteResult is what a paste reports back, to the page and to the Builder
// tool alike.
type pasteResult struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Chunks   int    `json:"chunks"`
	Format   string `json:"format"`   // "json" or "markdown"
	Replaced bool   `json:"replaced"` // an earlier paste under this title was replaced
}

// pasteMinChars is the shortest paste worth indexing — a title alone, or a
// one-liner, is not a document.
const pasteMinChars = 20

// pasteIntoCollection ingests pasted text as one document of c.
//
// Format is detected, not declared: text that parses as a JSON object or
// array is flattened to sections and "path: value" lines (see
// media/json_flatten.go), anything else is taken as markdown, which is also
// what plain prose is. The title is the document's handle — its reportID is
// derived from it — so pasting again under the same title replaces the
// document instead of adding a second copy. That is what makes a collection
// a place to keep a note that changes, rather than a pile of its versions;
// the one it replaced is kept as its older version (keepPriorVersion).
//
// by names who added it when that is not a person by hand: "agent" for an
// agent adding to an app's collection, whose document is the app's data and
// not one of its seed files (app_owned.go). Omitted, a person's paste.
func pasteIntoCollection(ctx context.Context, chunkDB Database, c Collection, title, text string, by ...string) (pasteResult, error) {
	title = strings.TrimSpace(title)
	text = strings.TrimSpace(text)
	if title == "" {
		return pasteResult{}, fmt.Errorf("title is required: it names the document and is how a later paste replaces it")
	}
	if len(text) < pasteMinChars {
		return pasteResult{}, fmt.Errorf("text too short (%d chars): minimum is %d", len(text), pasteMinChars)
	}
	format := "markdown"
	if media.LooksLikeJSON([]byte(text)) {
		md, err := ExtractDocument(ctx, DocumentAttachment{Name: title + ".json", MimeType: "application/json", Data: []byte(text)})
		if err != nil {
			return pasteResult{}, fmt.Errorf("could not process the JSON: %w", err)
		}
		text = md
		format = "json"
	}
	reportID := docReportPrefix("paste", by) + c.ID + "-" + slugForReportID(title)
	replaced := keepPriorVersion(chunkDB, c, reportID)
	chunks := IngestDocument(ctx, chunkDB, collectionSource(c.ID), reportID, title, "## "+title+"\n\n"+text)
	return pasteResult{ID: reportID, Name: title, Chunks: chunks, Format: format, Replaced: replaced}, nil
}

// slugForReportID makes a title safe and stable as a report id component:
// lowercased, runs of anything but letters and digits collapsed to one
// hyphen, capped, never empty.
func slugForReportID(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(title) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 60 {
			break
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "untitled"
	}
	return s
}

// collectionSources lists documents in the collection, grouped
// by reportID. Same shape as handleAgentKnowledgeSources.
func (T *OrchestrateApp) collectionSources(call *jsonapi.Call) (any, error) {
	c, cerr := T.collectionAt(call, "sources")
	if cerr != nil {
		return nil, cerr
	}
	source := collectionSource(c.ID)
	type group struct {
		id     string
		name   string
		chunks int
		latest string
		by     string // the document that replaced it, for an older version
	}
	groups := map[string]*group{}
	for _, ch := range ChunksWhere(T.collectionDB(c), func(x EmbeddedChunk) bool { return x.Source == source }) {
		g, ok := groups[ch.ReportID]
		if !ok {
			g = &group{id: ch.ReportID, name: ch.Section}
			groups[ch.ReportID] = g
		}
		g.chunks++
		if ch.Date > g.latest {
			g.latest = ch.Date
		}
		if ch.Reason == RetireSuperseded && ch.Successor != "" {
			g.by = ch.Successor
		}
		// Prefer the document Title (the topic/question stamped at ingest)
		// — it says what the doc is ABOUT. Title is uniform across a
		// report's chunks, so this is stable. Fall back to the shortest
		// section heading only for legacy chunks with no Title.
		if ch.Title != "" {
			g.name = ch.Title
		} else if sect := stripChunkPartSuffix(ch.Section); sect != "" && (g.name == "" || len(sect) < len(g.name)) {
			g.name = sect
		}
	}
	type sourceOut struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Chunks int    `json:"chunks"`
		Latest string `json:"latest,omitempty"`
		// An older version: the document that replaced it, and its name.
		SupersededBy     string `json:"superseded_by,omitempty"`
		SupersededByName string `json:"superseded_by_name,omitempty"`
	}
	out := make([]sourceOut, 0, len(groups))
	for _, g := range groups {
		row := sourceOut{ID: g.id, Name: g.name, Chunks: g.chunks, Latest: g.latest}
		if by, ok := groups[g.by]; ok {
			row.SupersededBy, row.SupersededByName = by.id, by.name
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Latest > out[j].Latest })
	return map[string]any{"sources": out}, nil
}

// collectionSourceDelete removes a single document's chunks: the owner's or a
// maintainer's to do, under the same name as an agent's remove_doc.
func (T *OrchestrateApp) collectionSourceDelete(call *jsonapi.Call, _ struct{}) (any, error) {
	c, cerr := T.collectionAt(call, "remove_doc")
	if cerr != nil {
		return nil, cerr
	}
	reportID := call.R.PathValue("doc")
	if reportID == "" {
		return nil, jsonapi.BadRequest("reportID required")
	}
	source := collectionSource(c.ID)
	removed := DeleteChunksWhere(T.collectionDB(c), func(x EmbeddedChunk) bool {
		return x.ReportID == reportID && x.Source == source
	})
	// What it had replaced is the current version again.
	T.forgetSuccessor(c, reportID)
	return map[string]int{"removed": removed}, nil
}

// collectionSearch is the Knowledge page's test search over one
// collection: THE retrieval primitive (SearchCollections — hybrid vector +
// keyword, per-document diversification, the relevance floor), so what a
// user sees while verifying a collection is what an agent searching it
// gets. It used to be vector-only with a substring fallback and no floor,
// which showed the user a different result set from the one their agents
// were working with. Hits carry the title, page locator and provenance
// kind so the page can label them the way a tool reply does.
func (T *OrchestrateApp) collectionSearch(call *jsonapi.Call) (any, error) {
	c, cerr := T.collectionAt(call, "search")
	if cerr != nil {
		return nil, cerr
	}
	r, user := call.R, call.User
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		return nil, jsonapi.BadRequest("q required")
	}
	k := 6
	if kStr := r.URL.Query().Get("k"); kStr != "" {
		if n, err := strconvAtoi(kStr); err == nil && n > 0 && n <= 20 {
			k = n
		}
	}
	hits := SearchCollections(r.Context(), CollectionsDB(), user, []string{c.ID}, q, k)
	type hitOut struct {
		Title   string  `json:"title,omitempty"`
		Section string  `json:"section"`
		DocID   string  `json:"doc_id,omitempty"`
		Locator string  `json:"locator,omitempty"`
		Kind    string  `json:"kind,omitempty"`
		Text    string  `json:"text"`
		Score   float64 `json:"score,omitempty"`
		// An older version: what replaced it (its rank is lowered).
		SupersededBy string `json:"superseded_by,omitempty"`
	}
	out := make([]hitOut, 0, len(hits))
	for _, h := range hits {
		text := h.Text
		text = textutil.Clip(text, 600)
		out = append(out, hitOut{Title: h.Title, Section: h.Section, DocID: h.ReportID, Locator: h.Locator, Kind: h.Kind, Text: text, Score: float64(h.Score), SupersededBy: h.SupersededBy})
	}
	return map[string]any{"hits": out}, nil
}

// --- helpers --------------------------------------------------------------

// collectionStats returns (documents, chunks) for a collection.
func collectionStats(db Database, id string) (docs, chunks int) {
	if db == nil || id == "" {
		return 0, 0
	}
	source := collectionSource(id)
	seenReports := map[string]bool{}
	for _, ch := range ChunksWhere(db, func(x EmbeddedChunk) bool { return x.Source == source }) {
		chunks++
		if !seenReports[ch.ReportID] {
			seenReports[ch.ReportID] = true
			docs++
		}
	}
	return docs, chunks
}

// handleSkillsList exposes the calling user's skills as a thin list
// (id + name + description) so the Documents drill-in picker can
// render checkboxes without fetching the full classifier-relevant
// fields (embedding, instructions). Lives on the orchestrate side
// because skills are stored in the per-user udb and Documents is a
// thin shell over this app's APIs.
func (T *OrchestrateApp) handleSkillsList(c *jsonapi.Call) (any, error) {
	user, udb := c.User, c.UDB
	type out struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		Disabled    bool   `json:"disabled,omitempty"`
	}
	// Every skill the runtime would resolve for this user's agents: their own,
	// what colleagues shared with them, what the deployment publishes. The
	// picker used to offer their own only, so an attached shared skill had
	// no option behind it and rendered as a bare id; now a selected skill with
	// no option is exactly one that no longer reaches them.
	var list []out
	for _, sk := range AvailableSkills(udb, user) {
		desc := sk.Description
		switch who := strings.TrimSpace(sk.SharedFrom); {
		case who != "":
			desc = strings.TrimSpace("Shared by " + who + " - " + desc)
		case sk.Owner != "" && sk.Owner != user:
			desc = strings.TrimSpace("Shared with Everyone by " + sk.Owner + " - " + desc)
		}
		list = append(list, out{
			ID:          sk.ID,
			Name:        sk.Name,
			Description: strings.TrimSuffix(desc, " -"),
			Disabled:    sk.Disabled,
		})
	}
	return map[string]any{"skills": list}, nil
}

// requireUDB is a small helper that re-runs RequireUser to get udb
// after the route has already extracted user. Used by handlers that
// receive a Collection (loaded via udb) and need to re-touch udb for
// related updates. Returns (nil, false) when the session is gone.
func requireUDB(w http.ResponseWriter, r *http.Request, db Database) (Database, bool) {
	_, udb, ok := RequireUser(w, r, db)
	return udb, ok
}

// strconvAtoi is a tiny strconv.Atoi-equivalent to avoid the import.
func strconvAtoi(s string) (int, error) {
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("not a number")
		}
		n = n*10 + int(c-'0')
	}
	return n, nil
}

// --- Autofill ---------------------------------------------------------------

func init() {
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_autofill_max_docs", Category: "Ingest & autofill", Label: "Autofill max docs", Help: "Max documents a single autofill run ingests.", Kind: KindInt, Default: 50, Min: 5, Max: 250})
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_autofill_max_queries", Category: "Ingest & autofill", Label: "Autofill max queries", Help: "Hard ceiling on autofill search queries per run.", Kind: KindInt, Default: 20, Min: 4, Max: 100})
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_autofill_fetch_limit", Category: "Ingest & autofill", Label: "Autofill per-file fetch limit (bytes)", Help: "Max bytes fetched per autofill candidate file.", Kind: KindInt, Default: 52428800, Min: 1048576, Max: 268435456})
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_autofill_timeout", Category: "Ingest & autofill", Label: "Autofill total timeout", Help: "Overall wall-clock cap for one autofill run.", Kind: KindMinutes, Default: 10, Min: 1, Max: 60})
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_autofill_per_fetch", Category: "Ingest & autofill", Label: "Autofill per-fetch timeout", Help: "Per-candidate fetch timeout during autofill.", Kind: KindSeconds, Default: 30, Min: 5, Max: 300})
}

func autofillMaxDocs() int            { return TuneInt("tune_autofill_max_docs") }
func autofillMaxQueries() int         { return TuneInt("tune_autofill_max_queries") }
func autofillFetchLimit() int         { return TuneInt("tune_autofill_fetch_limit") }
func autofillTimeout() time.Duration  { return TuneDuration("tune_autofill_timeout") }
func autofillPerFetch() time.Duration { return TuneDuration("tune_autofill_per_fetch") }

// queriesForMaxDocs picks how many search queries to run for a
// requested ingest count. Roughly one query per ~4 desired docs
// (web_search returns ~8 URLs per query; ~50% survive dedup +
// source-quality filtering), floored at 4 and ceilinged by
// autofillMaxQueries. Without scaling, a 50-doc request would
// stall at ~15 candidates from the fixed 5 queries.
func queriesForMaxDocs(maxDocs int) int {
	n := maxDocs / 4
	if n < 4 {
		n = 4
	}
	if maxQ := autofillMaxQueries(); n > maxQ {
		n = maxQ
	}
	return n
}

// collectionAutofillBody: Fetch these only, the listed articles.
type collectionAutofillBody struct {
	MaxDocs      int  `json:"max_docs"`
	ArticlesOnly bool `json:"articles_only"`
}

// collectionAutofill is Fetch these only: the listed articles not in yet,
// with none of the plan's searches. Auto-fill's own searching is now the
// collection's plan (collection_plan.go), run from Curation.
//
//	POST /api/collections/{id}/autofill
//	body: {articles_only: true, max_docs: int}
//	→ {added, failed, results}
func (T *OrchestrateApp) collectionAutofill(call *jsonapi.Call, body *collectionAutofillBody) (any, error) {
	// Who may, first: a stranger is told nothing about the collection.
	c, cerr := T.collectionAt(call, "autofill")
	if cerr != nil {
		return nil, cerr
	}
	if body == nil || !body.ArticlesOnly {
		return nil, jsonapi.BadRequest("Auto-fill is now the collection's plan: Run now under Curation")
	}
	if maxDocs := autofillMaxDocs(); body.MaxDocs <= 0 || body.MaxDocs > maxDocs {
		body.MaxDocs = maxDocs
	}
	pending := pendingArticles(c)
	if len(pending) == 0 {
		return nil, jsonapi.BadRequest("every listed article is already in this collection: add one to the list first")
	}
	for _, a := range pending {
		if !isArticleLink(a) && !WebSearchAvailable() {
			return nil, jsonapi.BadRequest("web search is not configured for this deployment, and a described article is searched for")
		}
	}
	ctx, cancel := context.WithTimeout(call.R.Context(), autofillTimeout())
	defer cancel()
	added, results := T.fetchArticles(ctx, call.UDB, &c, body.MaxDocs)
	failed := 0
	for _, it := range results {
		if it.Status != "added" && it.Status != "already" {
			failed++
		}
	}
	Log("[orchestrate.autofill] collection=%s articles only: added=%d failed=%d", c.ID, added, failed)
	return map[string]any{"added": added, "failed": failed, "results": results}, nil
}

// autofillPass is the search part of a plan run (collection_plan.go): the
// plan's search terms, fetched and checked into the collection, with say
// reporting how far it has got.
type autofillPass struct {
	ctx      context.Context
	udb      Database
	c        *Collection
	maxDocs  int
	added    int
	failed   int
	held     int      // did not pass the check: held for the owner
	proposed []string // documents a page added replaced: marked as older versions
	skipped  int
	results  []autofillItem
	progress func(string)
}

func (p *autofillPass) say(line string) {
	if p.progress != nil {
		p.progress(line)
	}
}

// search runs the searches, keeps the candidates worth fetching, and fetches
// them into the collection until maxDocs are in. It stops early when its
// context ends.
func (p *autofillPass) search(T *OrchestrateApp, queries []string) {
	// Step 2: search + collect candidate URLs.
	// Dedup key is the *normalized* URL (see normalizeIngestURL) so
	// minor variants — trailing slash, http vs https, utm_*/fbclid
	// tracking params, fragments — all collapse to the same entry.
	// Verbatim string compare alone was producing duplicate ingests
	// when the same page came back through different referrers.
	alreadyIngested := map[string]bool{}
	for _, u := range p.c.IngestedURLs {
		alreadyIngested[normalizeIngestURL(u)] = true
	}
	var candidates []searchCandidate
	seen := map[string]bool{}
	for qi, q := range queries {
		if p.ctx.Err() != nil {
			break
		}
		p.say(fmt.Sprintf("%d of %d searches", qi+1, len(queries)))
		raw := collectionWebSearch(q)
		if raw == "" {
			continue
		}
		for _, cand := range parseWebSearchResults(raw) {
			u := cand.URL
			nu := normalizeIngestURL(u)
			if alreadyIngested[nu] || seen[nu] {
				continue
			}
			if !looksLikeUsefulSourceURL(u) {
				continue
			}
			// Apply the research/debate source-quality filter — drops
			// vendor blogs, advocacy outlets, press-release wires,
			// navigation pages, and the rest of the curated blocklist
			// in core/filters.go. Keeps collection corpora aligned
			// with what the Research agent considers citation-worthy.
			if IsWeakSource(u) {
				continue
			}
			seen[nu] = true
			candidates = append(candidates, cand)
		}
	}
	// Prefer PDF/docx URLs first — they extract cleanly.
	sort.SliceStable(candidates, func(i, j int) bool {
		return urlExtractScore(candidates[i].URL) > urlExtractScore(candidates[j].URL)
	})
	if len(candidates) > p.maxDocs*2 {
		candidates = candidates[:p.maxDocs*2] // overscan for failures
	}

	// Step 3: fetch + extract + ingest.
	p.skipped = len(alreadyIngested)
	for ci, cand := range candidates {
		if p.added >= p.maxDocs || p.ctx.Err() != nil {
			break
		}
		p.say(fmt.Sprintf("reading %d of %d pages found", ci+1, len(candidates)))
		// Static fetch + extract, with a headless-browser fallback for
		// JS-only / soft-blocked pages.
		name, text, raw, mime, gerr := ingestFetch(p.ctx, cand.URL)
		// Prefer the search-result title — it's human-curated and
		// way more readable than nameFromURL's basename fallback.
		if t := strings.TrimSpace(cand.Title); t != "" {
			name = t
		}
		if gerr != nil {
			p.failed++
			p.results = append(p.results, autofillItem{URL: cand.URL, Status: "unusable", Name: name, Err: gerr.Error()})
			continue
		}
		// Reject extracted blobs above a reasonable doc-text cap.
		// Cap is on EXTRACTED text (post-parse) — HTML pages get
		// stripped of markup first, so what we measure here is the
		// actual readable content, not raw bytes.
		if len(text) > maxAutofillDocChars {
			p.failed++
			p.results = append(p.results, autofillItem{URL: cand.URL, Status: "too_large", Name: name, Err: fmt.Sprintf("%d chars > %d cap (likely junk page or aggregator)", len(text), maxAutofillDocChars)})
			Log("[orchestrate.autofill] dropping %q: %d chars > %d cap", cand.URL, len(text), maxAutofillDocChars)
			continue
		}
		// The collection check (collection_vet.go): on a curated collection
		// always, nobody watching the adds; on a hand-curated one when its
		// owner ticked the box. A page that contradicts what the collection
		// holds is held for the owner, and one that could not be checked is
		// not added.
		var checked vetResult
		{
			p.say(fmt.Sprintf("checking %d of %d pages found", ci+1, len(candidates)))
			vctx, vcancel := context.WithTimeout(p.ctx, vetTimeout)
			checked = T.checkPage(vctx, *p.c, vetCandidate{URL: cand.URL, Title: name, Text: text}, func(line string) {
				p.say(fmt.Sprintf("confirming %d of %d pages found - %s", ci+1, len(candidates), line))
			})
			vcancel()
			Log("[orchestrate.autofill] check %q: answer=%q against=%q other=%q err=%v", cand.URL, checked.Answer, checked.AgainstTitle, checked.OtherURL, checked.Err)
			if !checked.addsIt() {
				item := autofillItem{URL: cand.URL, Status: "dropped", Name: name, Err: checked.note()}
				if heldFor(checked) != "" {
					if err := T.holdPage(*p.c, vetCandidate{URL: cand.URL, Title: name, Text: text}, checked); err == nil {
						item.Status = "held"
						p.held++
						p.results = append(p.results, item)
						continue
					} else {
						item.Err += "; could not be held: " + err.Error()
					}
				}
				p.failed++
				p.results = append(p.results, item)
				continue
			}
		}
		chunks, doc := T.ingestAutofillDoc(p.ctx, *p.c, name, text, raw, mime)
		item := autofillItem{URL: cand.URL, Status: "added", Name: name, Chunks: chunks}
		if checked.Answer == vetSupersedes || checked.OtherURL != "" {
			item.Err = checked.note()
		}
		if checked.Answer == vetSupersedes && T.markSuperseded(*p.c, checked.AgainstDoc, doc) {
			p.proposed = append(p.proposed, checked.AgainstTitle)
		}
		p.results = append(p.results, item)
		p.added++
		T.recordIngest(p.udb, p.c, cand.URL, "")
	}

}

// generateAutofillQueries asks the worker LLM for 3-5 diverse search
// queries based on the collection's name + description. Returns empty
// when the LLM is unreachable, the description is too thin, or the
// model produces garbage.
// collectionSearchTermsKey is the model route a collection's search terms
// are written on (a plan's draft, autofill): named, so routing and the logs
// can tell it from other work.
const collectionSearchTermsKey = "app.orchestrate.collection.search_terms"

func generateAutofillQueries(ctx context.Context, app *OrchestrateApp, c Collection, want int) []string {
	desc := strings.TrimSpace(c.Description)
	name := strings.TrimSpace(c.Name)
	if desc == "" && name == "" {
		return nil
	}
	if want < 3 {
		want = 3
	}
	year := time.Now().Year()
	sys := fmt.Sprintf(`You generate web-search queries to seed a document collection with reference material.

The current year is %d. Many topics have annual/yearly editions (rulebooks,
regulations, tax forms, style guides, standards). When the collection name
or description suggests a versioned/annual publication, EXPLICITLY include
"%d" (or "%d edition", "latest") in queries: otherwise search engines tend
to surface older PDFs that have accumulated more inbound links.

Output: %d queries, one per line, no numbering or bullets, no quotes. Each query should be:
- terse (2-7 words)
- diverse (different angles on the topic, not synonyms of each other)
- biased toward the PRIMARY / AUTHORITATIVE source, NOT secondary commentary. For laws & statutes, target the official code TEXT ("California Penal Code 459.5 full text", "site:leginfo.legislature.ca.gov penal code theft"), not law-firm blogs that paraphrase it. Same shape for regulations (the agency's own text), technical standards (the standards body), official forms, and product docs ("kubernetes official documentation", not "kubernetes basics"). The skill that uses this corpus will CITE from it, so a paraphrase is worse than the source itself.
- biased toward fetchable PDF/HTML docs (e.g. "rfc 9110 pdf", "kubectl cheat sheet pdf")
- year-tagged when the topic is an annual/versioned publication

If the user provided filter rules below, treat them as hard constraints
their "keep" notes should bias query phrasing, their "skip" notes should
make you avoid query shapes that would surface that content.

Skip news articles, opinions, tutorials, and explainer/commentary sites that merely SUMMARIZE the source (a law-firm article ABOUT a statute is not the statute). Aim for the canonical primary reference itself.`, year, year, year, want)
	rulesBlock := strings.TrimSpace(c.FilterRules)
	if rulesBlock == "" {
		rulesBlock = "(none)"
	}
	prompt := "Collection name: " + name + "\nCollection description: " + desc + "\nFilter rules:\n" + rulesBlock + "\n\nQueries:"
	// Sub-timeout scales with the number of queries requested — the
	// worker has to think through diversity + year-tagging + filter
	// rules for each one. The old 30s cap killed generation early
	// for any wanted > ~6. Use the parent ctx's deadline as the
	// hard ceiling (autofillTimeout, currently 10m) and fall back
	// to a generous per-query budget otherwise.
	perQuery := 8 * time.Second
	budget := 30*time.Second + time.Duration(want)*perQuery
	if budget > autofillTimeout()/2 {
		budget = autofillTimeout() / 2
	}
	cctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	maxTok := 60 + want*40
	resp, err := app.WorkerChat(cctx,
		[]Message{{Role: "user", Content: prompt}},
		WithSystemPrompt(sys), WithMaxTokens(maxTok), WithRouteKey(collectionSearchTermsKey),
	)
	if err != nil || resp == nil {
		Debug("[autofill] query generation failed: %v", err)
		return nil
	}
	return normalizeQueries(strings.Split(resp.Content, "\n"))
}

func normalizeQueries(raw []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, q := range raw {
		q = strings.TrimSpace(q)
		// Strip common LLM list-markers
		q = strings.TrimLeft(q, "-*0123456789.) ")
		q = strings.Trim(q, "\"'")
		if q == "" || len(q) < 3 {
			continue
		}
		k := strings.ToLower(q)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, q)
	}
	return out
}

// looksLikeUsefulSourceURL filters out junk before we spend an HTTP
// fetch on it. The websearch package has a fuller isLowValueURL but
// it's not exported — re-implement the must-haves inline.
func looksLikeUsefulSourceURL(u string) bool {
	lower := strings.ToLower(u)
	// Block aggregator / SERP / search-result-page URLs.
	for _, bad := range []string{
		"google.com/search", "duckduckgo.com/", "bing.com/search",
		"reddit.com/r/", "twitter.com/", "x.com/", "facebook.com/",
		"linkedin.com/", "youtube.com/watch",
		"/login", "/signup", "/subscribe", "/contact",
	} {
		if strings.Contains(lower, bad) {
			return false
		}
	}
	return true
}

// normalizeIngestURL collapses minor URL variants so the same page
// fetched via different referrer chains dedups cleanly. NOT a full
// canonicalizer — just the cheap, safe normalizations:
//   - lowercase scheme + host
//   - strip fragment (#...)
//   - strip trailing slash from path (but keep "/" itself)
//   - drop common tracking query params (utm_*, fbclid, gclid, mc_*,
//     _ga, ref, ref_src) that don't change the resource served
//
// Used as the dedup key in c.IngestedURLs; the original URL is what
// we actually fetch + store as the document source.
func normalizeIngestURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return raw
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	if len(u.Path) > 1 {
		u.Path = strings.TrimRight(u.Path, "/")
	}
	if u.RawQuery != "" {
		q := u.Query()
		for k := range q {
			lk := strings.ToLower(k)
			if strings.HasPrefix(lk, "utm_") ||
				strings.HasPrefix(lk, "mc_") ||
				lk == "fbclid" || lk == "gclid" || lk == "yclid" ||
				lk == "_ga" || lk == "_gl" ||
				lk == "ref" || lk == "ref_src" || lk == "ref_url" {
				q.Del(k)
			}
		}
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// urlExtractScore biases candidate ordering toward URLs that are more
// likely to extract cleanly. PDFs > docx > known-doc-domains > others.
func urlExtractScore(u string) int {
	lower := strings.ToLower(u)
	score := 0
	if strings.HasSuffix(lower, ".pdf") || strings.Contains(lower, ".pdf?") {
		score += 100
	}
	if strings.HasSuffix(lower, ".docx") || strings.HasSuffix(lower, ".doc") {
		score += 80
	}
	for _, doc := range []string{
		"/docs/", "/documentation/", "/reference/", "/manual/",
		"/api-docs/", "/api/docs/", "/guides/", "/spec/",
	} {
		if strings.Contains(lower, doc) {
			score += 30
			break
		}
	}
	for _, dom := range []string{
		"datatracker.ietf.org", "rfc-editor.org",
		"kubernetes.io", "docs.aws.amazon.com",
		"learn.microsoft.com", "developer.mozilla.org",
		"docs.python.org", "go.dev/doc",
	} {
		if strings.Contains(lower, dom) {
			score += 20
			break
		}
	}
	// Authority TLDs — government and academic sources tend to be
	// primary / peer-reviewed. Boost so a .gov or .edu URL outranks
	// a generic .com when both look like documentation.
	if strings.Contains(lower, ".gov/") || strings.HasSuffix(lower, ".gov") {
		score += 25
	}
	if strings.Contains(lower, ".edu/") || strings.HasSuffix(lower, ".edu") {
		score += 20
	}
	if strings.Contains(lower, ".mil/") || strings.HasSuffix(lower, ".mil") {
		score += 15
	}
	// "Official" subdomain conventions for vendor product docs.
	if strings.HasPrefix(lower, "https://docs.") || strings.HasPrefix(lower, "http://docs.") {
		score += 15
	}
	if strings.HasPrefix(lower, "https://developer.") || strings.HasPrefix(lower, "http://developer.") {
		score += 10
	}
	if strings.HasPrefix(lower, "https://help.") || strings.HasPrefix(lower, "http://help.") {
		score += 8
	}
	// Standards / specification organizations.
	for _, std := range []string{
		"w3.org", "iso.org", "ieee.org", "nist.gov",
		"iana.org", "icann.org", "unicode.org",
		"khronos.org", "ecma-international.org",
	} {
		if strings.Contains(lower, std) {
			score += 15
			break
		}
	}
	// Year-in-URL recency: when a URL embeds a year, prefer the
	// current year over older ones. Versioned/annual publications
	// (rulebooks, regulations, tax forms) usually include the year
	// in the filename or path — without this, older years often
	// outrank the current edition simply because they've had more
	// time to accumulate inbound links.
	currentYear := time.Now().Year()
	for offset := 0; offset <= 6; offset++ {
		year := currentYear - offset
		token := strconv.Itoa(year)
		if !strings.Contains(lower, token) {
			continue
		}
		// Linear decay: current year +40, last year +30, then -10/year.
		bonus := 40 - offset*10
		if bonus < 0 {
			bonus = 0
		}
		score += bonus
		break
	}
	return score
}

// nameFromURL derives a filename for the document name we present to
// the LLM at extraction time. Last path segment when usable, falls
// back to the hostname.
func nameFromURL(u, mime string) string {
	parsed, err := url.Parse(u)
	if err != nil {
		return "document"
	}
	base := strings.TrimSuffix(parsed.Path, "/")
	if idx := strings.LastIndexByte(base, '/'); idx >= 0 {
		base = base[idx+1:]
	}
	if base == "" {
		base = parsed.Hostname()
	}
	// If the URL extension doesn't match the actual mime, swap in a
	// sensible one so ExtractDocument routes correctly.
	if mime != "" && !strings.Contains(base, ".") {
		switch {
		case strings.Contains(mime, "pdf"):
			base += ".pdf"
		case strings.Contains(mime, "wordprocessingml"):
			base += ".docx"
		case strings.Contains(mime, "text/"):
			base += ".txt"
		case strings.Contains(mime, "html"):
			base += ".html"
		}
	}
	if base == "" {
		base = "document"
	}
	return base
}

// fetchAutofillURL pulls one candidate URL, returning bytes + mime.
// Applies the same SSRF guard the rest of the network tools use:
// refuse private / loopback / linklocal hosts.
func fetchAutofillURL(ctx context.Context, u string) ([]byte, string, error) {
	parsed, err := url.Parse(u)
	if err != nil {
		return nil, "", fmt.Errorf("bad url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, "", fmt.Errorf("unsupported scheme %q", parsed.Scheme)
	}
	if parsed.Hostname() == "" {
		return nil, "", fmt.Errorf("missing host")
	}
	// A collection is its owner's, a person here: this network as well as the
	// internet, never a cloud metadata address, and not the machine gohort
	// runs on, which an ingest has no administrator behind it to reach
	// (checked where the connection is made).
	if err := RefuseHostFor(u, false); err != nil {
		return nil, "", err
	}
	fctx, cancel := context.WithTimeout(ctx, autofillPerFetch())
	defer cancel()
	req, err := http.NewRequestWithContext(fctx, "GET", u, nil)
	if err != nil {
		return nil, "", err
	}
	// Polite UA so servers don't 403 us as a default "Go-http-client".
	req.Header.Set("User-Agent", "gohort-autofill/1.0 (+https://github.com/cmcoffee/gohort)")
	// Bounded client (shared with fetch_url) — ties connect + time-to-
	// first-byte to the configured Network Timeouts so a dead URL fails
	// fast instead of stalling autofill for the full autofillPerFetch
	// window. The 30s fctx above stays the overall body cap.
	// Checked at dial time too: the host check above reads the URL, not
	// where its name resolves or where it redirects.
	resp, err := sourcehooks.FetchHTTPClient(sourcehooks.WithNetworkReach(fctx)).Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	fetchLimit := int64(autofillFetchLimit())
	limited := io.LimitReader(resp.Body, fetchLimit+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, "", err
	}
	if int64(len(raw)) > fetchLimit {
		return nil, "", fmt.Errorf("file exceeds %d-byte cap", fetchLimit)
	}
	return raw, resp.Header.Get("Content-Type"), nil
}

// ingestMinChars is the floor below which a static fetch is treated as
// "didn't really get the page" — JS-only skeletons, soft blocks, and
// interstitials all extract to near-nothing. Below this we retry through
// the headless browser.
const ingestMinChars = 200

// ingestBrowserMaxChars bounds how much rendered text the browser
// fallback returns. Generous (full statute / spec pages run long); the
// caller's own doc-size cap still applies downstream.
func ingestBrowserMaxChars() int { return TuneInt("tune_ingest_browser_max_chars") }

func init() {
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_ingest_browser_max_chars", Category: "Ingest & autofill", Label: "Ingest browser max chars", Help: "Caps rendered text the headless-browser ingest fallback returns.", Kind: KindInt, Default: 1048576, Min: 65536, Max: 16777216})
}

// fetchAndExtractForIngest pulls a URL and returns a display name plus
// extracted text ready for ingestion. It tries the cheap static HTTP
// path first; when that extracts too little (JS-only page / soft block /
// empty body) it falls back to the headless browser (BrowserFetchFunc),
// which runs JS and ships normal browser headers — the same recovery
// path fetch_url uses. Returns an error only when BOTH paths fail to
// produce usable text.
//
// raw/mime carry the original static-fetch bytes for callers that want to
// post-process the HTML (e.g. kind-tagged region extraction); they are
// nil/"" when the browser fallback supplied the text (rendered text, not
// source HTML).
func fetchAndExtractForIngest(ctx context.Context, u string) (name, text string, raw []byte, mime string, err error) {
	raw, mime, ferr := fetchAutofillURL(ctx, u)
	if ferr == nil {
		name = nameFromURL(u, mime)
		if t, eerr := ExtractDocument(ctx, DocumentAttachment{Name: name, MimeType: mime, Data: raw}); eerr == nil {
			text = strings.TrimSpace(t)
		}
	}
	if len(text) >= ingestMinChars {
		return name, text, raw, mime, nil
	}
	// A URL the static path refused (scheme / metadata host) is not a
	// failed fetch to retry through the browser: it stays refused.
	if err := RefuseHostFor(u, false); err != nil {
		return "", "", nil, "", err
	}
	// Static path got a JS-only skeleton / soft block / nothing. Retry
	// through the headless browser; keep whichever extraction is richer.
	if BrowserFetchFunc != nil {
		if rendered, berr := BrowseFor(sourcehooks.WithNetworkReach(ctx), u, ingestBrowserMaxChars()); berr == nil {
			if rendered = strings.TrimSpace(rendered); len(rendered) > len(text) {
				if name == "" {
					name = nameFromURL(u, "text/html")
				}
				// Rendered text, not source HTML — drop raw/mime so
				// callers don't try to kind-extract plain text.
				return name, rendered, nil, "", nil
			}
		} else {
			Debug("[orchestrate.collections] browser fallback failed for %s: %v", u, berr)
		}
	}
	if len(text) >= ingestMinChars {
		return name, text, raw, mime, nil
	}
	if ferr != nil {
		return "", "", nil, "", fmt.Errorf("fetch failed for %s: %w", u, ferr)
	}
	return "", "", nil, "", fmt.Errorf("extracted only %d chars from %s: JS-only or blocked even via headless browser; try a direct text/PDF URL", len(text), u)
}

// nonNilUsers keeps an empty ACL as [] rather than null, because a picker that
// reads null renders nothing and a picker that reads [] renders "nobody yet",
// and those look identical until somebody wonders whether it loaded.
func nonNilUsers(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// collectionReadActions are the routes that only LOOK. Everything else is
// treated as a write, deliberately: a new action added next year is somebody
// else's corpus until whoever adds it says otherwise, which is the safer way
// round for a list that will grow.
var collectionReadActions = map[string]bool{
	"search": true,
	"export": true,
}

// collectionReadOnGet are the routes that are a read when fetched and a write
// otherwise: the record itself (GET reads it, PATCH/DELETE change it) and the
// document list (GET lists it, sources/<id> removes one). "sources" was in the
// corpus list only, so a plain reader's GET of the list was refused and the
// page they were handed showed a shared collection as empty.
var collectionReadOnGet = map[string]bool{
	"":        true,
	"sources": true,
}

// collectionIsRead reports whether this request only looks.
func collectionIsRead(action, method string) bool {
	return collectionReadActions[action] || (collectionReadOnGet[action] && method == http.MethodGet)
}

// collectionCorpusActions are the ones a CONTRIBUTOR may take: they put
// documents in. Deliberately not "steward", which reorganises what is already
// there — rewriting somebody else's corpus is a different trust from adding to
// it, and the curator can move or drop what its owner put in.
var collectionCorpusActions = map[string]bool{
	"upload":   true,
	"paste":    true,
	"sources":  true,
	"autofill": true,
	"research": true,
	// Filing a suggestion for whoever looks after it: an agent of somebody
	// who may add to the collection, offering what it learned instead.
	"suggest": true,
}

// collectionMaintainerActions are what a maintainer may take beyond a
// contributor's: looking after what is in it. Not "steward", which appoints
// an agent to run it, a decision about the collection that stays the owner's.
var collectionMaintainerActions = map[string]bool{
	"suggestions": true,
	"audit":       true,
	// Help writing the description, which a maintainer may change.
	"assist": true,
	// Taking a document out: what is in it is the maintainer's to look
	// after. The page's Remove and an agent's remove_doc are the same act.
	"remove_doc": true,
	// Marking a document as an older version of another, or clearing it.
	"supersede": true,
}

// What a viewer may do with a collection, as the page needs it: the owner
// everything; a maintainer what is in it (the description, the articles
// list, the audit, the suggestions); a contributor add documents; a reader
// read it. The deployment's own collection is an administrator's to change.
const (
	accessOwner    = "owner"
	accessMaintain = "maintain"
	accessAdd      = "add"
	accessRead     = "read"
)

// collectionLevel is the level user holds on c. It follows
// collectionWriteRefusal, which stays what decides each change.
func collectionLevel(c Collection, user string, admin bool) string {
	switch {
	case c.Owner == "" && IsDeploymentScope(c):
		if admin {
			return accessOwner
		}
		return accessRead
	case c.Owner == "" || c.Owner == user:
		return accessOwner
	case CollectionMaintainer(c, user):
		return accessMaintain
	case CollectionContributor(c, user):
		return accessAdd
	}
	return accessRead
}

// collectionWriteRefusal says why this user may not perform this action on
// this collection, or "" when they may.
//
// The owner may do anything. Everybody else may read. The one exception to the
// exception is the empty action, which is the record itself: GET reads it, and
// anything else is renaming, re-scoping or re-sharing somebody else's
// collection.
//
// A DEPLOYMENT collection with no owner (deployment-knowledge, which every
// agent without curated collections searches by default) is readable by
// everybody and changed by an administrator only. It used to read as "no
// owner, so anybody", which let any user delete it or plant text every agent
// in the deployment would then treat as ground truth. An ownerless record in
// a user's own store (one written before ownership existed) stays open, as it
// always was.
func collectionWriteRefusal(c Collection, user, action, method string, admin bool) string {
	if c.Owner == "" && IsDeploymentScope(c) {
		if admin || collectionIsRead(action, method) {
			return ""
		}
		return "\"" + c.Name + "\" is the deployment's shared knowledge: everybody can read it, and only an administrator can change it."
	}
	if c.Owner == "" || c.Owner == user {
		return ""
	}
	if collectionIsRead(action, method) {
		return ""
	}
	// A contributor may ADD to the corpus. Not rename it, not re-scope it, not
	// change who it reaches: those are decisions about the collection, and
	// somebody trusted to put a document in has not thereby been handed the
	// thing itself.
	if collectionCorpusActions[action] && CollectionContributor(c, user) {
		return ""
	}
	// A maintainer may do that and curate besides: the suggestions, the
	// audit, and a PATCH of the record, which collectionPatch holds to the
	// fields a maintainer may change. Never DELETE.
	if CollectionMaintainer(c, user) &&
		(collectionCorpusActions[action] || collectionMaintainerActions[action] || (action == "" && method == http.MethodPatch)) {
		return ""
	}
	if CollectionContributor(c, user) {
		return "\"" + c.Name + "\" belongs to " + c.Owner +
			". You can add to it, but renaming it, re-scoping it and changing who it reaches are theirs."
	}
	return "\"" + c.Name + "\" belongs to " + c.Owner +
		" and was shared with you to read. Ask them to make you a contributor, or take a copy of your own."
}

// keepOnly narrows a list to the members of another. Used so a contributor
// list can never name somebody the collection is not shared with.
func keepOnly(list, allowed []string) []string {
	if len(list) == 0 {
		return nil
	}
	in := map[string]bool{}
	for _, u := range allowed {
		in[u] = true
	}
	out := []string{}
	for _, u := range list {
		if in[u] {
			out = append(out, u)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
