// Per-agent knowledge store — a semantic-search layer above the
// one-line memory notes. The orchestrator and worker can deposit
// findings ("I researched X and learned Y") and recall them on
// future turns when a semantically similar question arrives.
//
// Backing store is the shared core/vector_store (embeddings + cosine
// search + substring fallback). Each (user, agent) pair gets its own
// source tag — "orchestrate:<user>:<agent_id>" — so retrieval can
// filter to the active agent without leaking across users or agents.
//
// Lifetimes:
//
//   - knowledge_save tool deposits a chunk explicitly when the worker
//     decides something is worth keeping.
//   - consolidation.go also auto-ingests the synthesis at turn close,
//     so the store grows even when the LLM forgets to call the tool.
//   - runPlan pre-search injects semantically relevant hits into the
//     orchestrator's prompt before it builds the plan.
//
// Embedding failures fall back to substring search (same pattern the
// vector store uses elsewhere), so the store is useful even when the
// embedding model is unavailable.

package orchestrate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/core/ownreports"
	"github.com/cmcoffee/gohort/core/provenance"

	"github.com/cmcoffee/gohort/core/textutil"
)

func init() {
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_knowledge_ingest_timeout", Category: "Ingest & autofill", Label: "Knowledge ingest timeout", Help: "Caps any embedding round-trip during knowledge ingest/search.", Kind: KindSeconds, Default: 45, Min: 5, Max: 300})
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: tuneFindingHardCap, Category: "Memory",
		Label:  "Findings hard cap per agent (0 = off)",
		Help:   "Max self-saved findings, from memory_save and remember, that one agent keeps. On a pooled agent what other people add is counted apart, to the same limit.",
		Detail: "Past the cap the OLDEST findings are deleted. This is the fact store's hard-cap parity for the Reference layer, which otherwise grows without bound, since every save is a new document. Uploaded and attached documents are never touched.",
		Kind:   KindInt, Default: 300, Min: 0, Max: 10000})
}

// tuneFindingHardCap bounds the Reference-Memory layer the way
// TunableFactHardCap bounds the Explicit layer.
const tuneFindingHardCap = "tune_finding_hard_cap"

// knowledgeIngestTimeout caps any embedding round-trip — long stalls
// would hang the consolidation goroutine or the user-facing tool call.
func knowledgeIngestTimeout() time.Duration { return TuneDuration("tune_knowledge_ingest_timeout") }

// knowledgeTopicsTable stores the per-(user, agent) accumulator of
// topics the classifier has seen so future classifications can prefer
// existing slugs over coining new ones. One row per (user, agentID),
// value is AgentTopics. Lives in the app DB so the chunk store and
// the topic accumulator can be inspected together.
const knowledgeTopicsTable = "orchestrate_knowledge_topics"

// AgentTopics is the on-disk record. Sorted on write so callers can
// iterate stably without re-sorting.
type AgentTopics struct {
	Topics []string `json:"topics"`
}

// generalTopic is the fallback slug when classification returns nothing
// usable. Matches Answer's convention so a deployment with both
// surfaces in flight produces compatible namespacing.
const generalTopic = "general"

// knowledgeSource returns the per-(user, agent, topic) namespace tag
// used as the EmbeddedChunk.Source field. Empty topic collapses to
// the per-(user, agent) bucket — used as the wider fallback during
// search when topic-scoped retrieval misses.
func knowledgeSource(user, agentID, topic string) string {
	base := "orchestrate:" + user + ":" + agentID
	topic = strings.TrimSpace(topic)
	if topic == "" {
		return base
	}
	return base + ":" + topic
}

// normalizeTopic produces a snake_case [a-z0-9_.] slug usable as a
// stable namespace component. Empty or garbage inputs collapse to
// generalTopic. Mirrors Answer's classifyTopic post-processing so
// the two surfaces produce compatible namespaces.
func normalizeTopic(t string) string {
	t = strings.ToLower(strings.TrimSpace(t))
	t = strings.NewReplacer(" ", "_", "-", "_", "/", "_").Replace(t)
	cleaned := make([]byte, 0, len(t))
	for i := 0; i < len(t); i++ {
		c := t[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' {
			cleaned = append(cleaned, c)
		}
	}
	t = string(cleaned)
	if t == "" {
		return generalTopic
	}
	return t
}

// listAgentTopics returns the topics this (user, agent) has accumulated
// so far. Caller-callable from the classifier prompt to nudge the LLM
// toward reusing existing slugs instead of inventing near-duplicates.
// tuneKnownTopicsMax caps how many memory topic slugs the "Known topics" block
// lists in the system prompt. 0 = show all.
const tuneKnownTopicsMax = "tune_known_topics_max"

func init() {
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: tuneKnownTopicsMax, Category: "Turns & context",
		Label:  "Known-topics shown",
		Help:   "Max recently-used memory topic slugs listed in the system prompt, for bucket reuse.",
		Detail: "Lower it to save context; 0 shows all. Dropped slugs still work: the agent just reuses or mints them without the hint.",
		Kind:   KindInt, Default: 12, Min: 0, Max: 100})
}

func listAgentTopics(db Database, user, agentID string) []string {
	if db == nil {
		return nil
	}
	key := user + ":" + agentID
	var rec AgentTopics
	if !db.Get(knowledgeTopicsTable, key, &rec) {
		return nil
	}
	return rec.Topics
}

// recordAgentTopic ensures the given topic is in the (user, agent)
// accumulator. Idempotent — does nothing when the topic is already
// present. Skipped silently when storage is unavailable.
func recordAgentTopic(db Database, user, agentID, topic string) {
	if db == nil || topic == "" {
		return
	}
	key := user + ":" + agentID
	var rec AgentTopics
	db.Get(knowledgeTopicsTable, key, &rec)
	// Recency order: drop any existing copy and append, so the slug just used
	// lands at the END. The tail is then the most-recently-used set, which is
	// what renderKnownTopicsBlock's cap keeps when the list outgrows the budget.
	filtered := make([]string, 0, len(rec.Topics)+1)
	for _, t := range rec.Topics {
		if t != topic {
			filtered = append(filtered, t)
		}
	}
	rec.Topics = append(filtered, topic)
	db.Set(knowledgeTopicsTable, key, rec)
}

// knowledgeRoute serves GET (count) and DELETE (wipe) for the
// per-(user, agent) vector knowledge bucket. The DELETE is the
// "nuclear" wipe — removes uploads AND auto-inferred chunks. The UI
// no longer surfaces this button directly; the Knowledge modal calls
// autoInferredRoute instead (which preserves
// uploads). Kept around for admin scripts and any legacy callers.
//
//	GET    /api/agents/{id}/knowledge → {chunks: N}
//	DELETE /api/agents/{id}/knowledge → {removed: N}
func (T *OrchestrateApp) knowledgeRoute(at memAt) http.HandlerFunc {
	// Chunks live in the dedicated VectorDB now (consolidated shared
	// store, scoped by Source tag); metadata still lives in T.DB.
	return jsonapi.Methods{
		"GET": jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
			t := at(c)
			return map[string]int{"chunks": countAgentKnowledgeChunks(VectorDB, t.user, t.agentID)}, nil
		}),
		"DELETE": jsonapi.Delete(T.DB, func(c *jsonapi.Call, _ struct{}) (any, error) {
			t := at(c)
			removed := WipeChunksBySourcePrefix(VectorDB, agentKnowledgePrefix(t.user, t.agentID))
			Log("[orchestrate.knowledge] user=%q wiped %d chunk(s) for agent=%s",
				t.user, removed, t.agentID)
			return map[string]int{"removed": removed}, nil
		}),
	}.Serve
}

// autoInferredRoute deletes only auto-inferred
// chunks — synthesis ingest, closer findings, knowledge_save calls.
// Distinguishes by ReportID prefix:
//
//	orch-know-*    → auto-inferred (target of this wipe)
//	orch-upload-*  → user-uploaded documents (PRESERVED)
//	agent-shared-* → admin-curated shared KB (PRESERVED — different
//	                  source namespace anyway, but defensive)
//
// This is the "reset the noisy chunks but keep my carefully-curated
// uploads" button. Uploads have their own per-doc Remove for targeted
// removal.
//
//	DELETE /api/agents/{id}/knowledge/auto-inferred → {removed: N}
//	GET    same path → {chunks: N} (count of auto-inferred chunks only)
func (T *OrchestrateApp) autoInferredRoute(at memAt) http.HandlerFunc {
	scope := func(t memTarget) func(c EmbeddedChunk) bool {
		prefix := agentKnowledgePrefix(t.user, t.agentID)
		return func(c EmbeddedChunk) bool {
			if !sourceInScope(c.Source, prefix) {
				return false
			}
			// Only auto-inferred reportIDs. Uploads + (defensive) shared
			// reportIDs are skipped.
			return strings.HasPrefix(c.ReportID, "orch-know-")
		}
	}
	return jsonapi.Methods{
		"GET": jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
			return map[string]int{"chunks": len(ChunksWhere(VectorDB, scope(at(c))))}, nil
		}),
		// ?by=<user> removes only what that person added to a pool.
		// ?pool=1 acts on the pool beneath the caller's own copy instead of
		// on their copy: a manager may clear it or remove one person's part;
		// anyone else may remove only their own (by=themselves).
		"DELETE": jsonapi.Delete(T.DB, func(c *jsonapi.Call, _ struct{}) (any, error) {
			t := at(c)
			by := strings.TrimSpace(c.R.URL.Query().Get("by"))
			if c.R.URL.Query().Get("pool") == "1" {
				agent, ok := T.memoryPoolOf(c, at)
				if !ok {
					return nil, jsonapi.BadRequest("this agent has no memory shared by everyone who uses it")
				}
				if by != c.User && !managesPool(agent, c.User) {
					return nil, jsonapi.Forbidden("only the owner or a maintainer can clear what everyone shares; you can remove what you added")
				}
				t = memTarget{user: agent.Owner, agentID: agent.ID}
			}
			in := scope(t)
			hit := func(x EmbeddedChunk) bool { return in(x) && (by == "" || x.By == by) }
			if mc, err := T.memoryOf(c, at); err == nil {
				keepPoolRemoval(T.DB, mc.agent, c.User, wipeWhat(by), ChunksWhere(VectorDB, hit))
			}
			removed := DeleteChunksWhere(VectorDB, hit)
			Log("[orchestrate.knowledge] user=%q wiped %d auto-inferred chunk(s) for agent=%s in %s's copy (by=%q, uploads preserved)",
				c.User, removed, t.agentID, t.user, by)
			return map[string]int{"removed": removed}, nil
		}),
	}.Serve
}

// handleAgentKnowledgeScaffoldCollection creates an empty Document
// Collection seeded from the agent's own name + description and
// attaches it to the agent. Plain reuse — name becomes "<agent>
// Knowledge", description copies the agent's verbatim. No LLM
// authoring; the user (or Builder, on request) refines later via
// the standard Knowledge surface.
//
//	POST /api/agents/{id}/knowledge/scaffold-collection
//	→ {id, name, description}
func (T *OrchestrateApp) handleAgentKnowledgeScaffoldCollection(c *jsonapi.Call, _ struct{}) (any, error) {
	user, udb, agentID := c.User, c.UDB, c.R.PathValue("id")
	a, ok := loadAgent(udb, agentID)
	if !ok {
		return nil, errNotFound
	}
	if a.Owner != user && a.Owner != seedOwner {
		return nil, jsonapi.Forbidden("forbidden")
	}
	agentName := strings.TrimSpace(a.Name)
	if agentName == "" {
		return nil, jsonapi.BadRequest("agent has no name")
	}
	col := Collection{
		ID:          UUIDv4(),
		Owner:       user,
		Name:        agentName + " Knowledge",
		Description: strings.TrimSpace(a.Description),
		Created:     time.Now(),
	}
	saveCollection(udb, col)

	already := false
	for _, cid := range a.AttachedCollections {
		if cid == col.ID {
			already = true
			break
		}
	}
	if !already {
		a.AttachedCollections = append(a.AttachedCollections, col.ID)
		if _, serr := saveAgent(udb, a); serr != nil {
			Log("[orchestrate.knowledge] scaffold-collection: saved collection but failed to attach to agent=%s: %v", agentID, serr)
		}
	}
	Log("[orchestrate.knowledge] user=%q scaffolded collection %q (id=%s) for agent=%s", user, col.Name, col.ID, agentID)
	return map[string]string{
		"id":          col.ID,
		"name":        col.Name,
		"description": col.Description,
	}, nil
}

// inferredListRoute returns the agent's Reference Memory entries
// (derived chunks — chunkProvenance=="derived"). Used by the Memory
// modal to render the prune-able list. Read-only listing; deletion
// flows through handleAgentInferredDelete per-entry.
//
//	GET /api/agents/{id}/inferred → {items: [{id, topic, content, source_doc}]}
//
// Capped at maxInferredList entries to keep the modal load tractable;
// users with hundreds of derived chunks get the most recent slice
// (sorted by ReportID prefix which is timestamp-ish).
//
// For someone using a pooled agent they do not own, it also returns the pool
// (what everyone who uses it shares) apart from their own copy, each entry
// saying who added it and whether this caller may remove it.
func (T *OrchestrateApp) inferredListRoute(at memAt) http.HandlerFunc {
	return jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
		t := at(c)
		out := map[string]any{"items": inferredRows(agentKnowledgePrefix(t.user, t.agentID), nil)}
		if agent, ok := T.memoryPoolOf(c, at); ok {
			may := func(ch EmbeddedChunk) bool { return poolRemovalRefusal(agent, c.User, ch) == "" }
			out["pool"] = inferredRows(agentKnowledgePrefix(agent.Owner, agent.ID), may)
			out["pool_manage"] = managesPool(agent, c.User)
		}
		return out, nil
	})
}

// inferredRow is one Reference Memory entry as the Memory window lists it.
type inferredRow struct {
	ID        string `json:"id"`
	Topic     string `json:"topic,omitempty"`
	Content   string `json:"content"`
	SourceDoc string `json:"source_doc,omitempty"`
	// By is who added it to a pool, when that is not the copy's own user.
	By string `json:"by,omitempty"`
	// CanDelete is set on a pool entry, false where only the owner or a
	// maintainer may remove it. Absent on an entry in the caller's own copy.
	CanDelete *bool `json:"can_delete,omitempty"`
}

// inferredRows lists the derived chunks under prefix, at most maxInferredList.
// may, when given, decides each entry's CanDelete.
func inferredRows(prefix string, may func(EmbeddedChunk) bool) []inferredRow {
	items := make([]inferredRow, 0, 32)
	for _, ch := range ChunksWhere(VectorDB, func(x EmbeddedChunk) bool {
		return sourceInScope(x.Source, prefix) && chunkProvenance(x.Source, x.ReportID) == "derived"
	}) {
		row := inferredRow{
			ID:        ch.ID,
			Topic:     ch.Section,
			Content:   ch.Text,
			SourceDoc: chunkDocName(ch.Section),
			By:        ch.By,
		}
		if may != nil {
			ok := may(ch)
			row.CanDelete = &ok
		}
		items = append(items, row)
		if len(items) >= maxInferredList {
			break
		}
	}
	return items
}

// memoryPoolOf is the agent whose pool a Memory window call may see beneath
// the caller's own copy: when the agent pools and the caller uses it without
// owning it. ok is false otherwise, and always for a scope's memory, which is
// never the caller's own.
func (T *OrchestrateApp) memoryPoolOf(c *jsonapi.Call, at memAt) (AgentRecord, bool) {
	mc, err := T.memoryOf(c, at)
	if err != nil || mc.user != c.User || !mc.agent.poolsMemory() {
		return AgentRecord{}, false
	}
	owner := strings.TrimSpace(mc.agent.Owner)
	if owner == "" || owner == seedOwner || owner == c.User {
		return AgentRecord{}, false
	}
	return mc.agent, true
}

// inferredDeleteRoute removes one Reference Memory chunk by id.
// Scoped to the (user, agent) namespace + derived provenance — the
// chunk's source prefix and ReportID must both match, defending
// against a misrouted DELETE wiping curated content.
//
//	DELETE /api/agents/{id}/inferred/{chunk_id} → 204
func (T *OrchestrateApp) inferredDeleteRoute(at memAt) http.HandlerFunc {
	return jsonapi.Delete(T.DB, func(c *jsonapi.Call, _ struct{}) (any, error) {
		t := at(c)
		chunkID := t.item
		if chunkID == "" {
			return nil, jsonapi.BadRequest("chunk_id required")
		}
		prefix := agentKnowledgePrefix(t.user, t.agentID)
		match := ChunksWhere(VectorDB, func(x EmbeddedChunk) bool { return x.ID == chunkID })
		if len(match) == 0 {
			return nil, errNotFound
		}
		ch := match[0]
		// Scope checks — defend against deleting curated content via
		// a misrouted chunk id. A pool entry is in the owner's copy, and the
		// pool's rules decide, here and not in the page (memory_pool.go).
		if !sourceInScope(ch.Source, prefix) {
			agent, ok := T.memoryPoolOf(c, at)
			if !ok || !sourceInScope(ch.Source, agentKnowledgePrefix(agent.Owner, agent.ID)) {
				return nil, jsonapi.Forbidden("chunk not owned by this agent")
			}
			if why := poolRemovalRefusal(agent, c.User, ch); why != "" {
				return nil, jsonapi.Forbidden(why)
			}
		}
		if chunkProvenance(ch.Source, ch.ReportID) != "derived" {
			return nil, jsonapi.Forbidden("chunk is not a derived Reference Memory entry")
		}
		if mc, err := T.memoryOf(c, at); err == nil {
			keepPoolRemoval(T.DB, mc.agent, c.User, findingWhat(match[:1]), match[:1])
		}
		DeleteChunksByIDs(VectorDB, []string{ch.ID})
		Log("[orchestrate.memory] user=%q deleted Reference Memory chunk %q for agent=%s", t.user, chunkID, t.agentID)
		return jsonapi.Empty(http.StatusNoContent), nil
	})
}

// maxInferredList caps how many derived chunks the Memory modal
// requests in one shot. Plenty for spot-pruning; users with hundreds
// of chunks should reach for the corpus-wide wipe in the Knowledge
// modal instead.
const maxInferredList = 200

// chunkProvenance classifies a chunk by its source + reportID into
// one of three buckets the user (and the LLM via search results)
// cares about distinguishing:
//
//	"uploaded" — files the user uploaded via the Knowledge button
//	             (orch-upload-*) or autofill-fetched docs in a
//	             collection (autofill-*)
//	"shared"   — admin-curated docs on the agent (agent-shared:* source)
//	             or chunks under any collection source (always authoritative
//	             because they came from a deliberate ingest)
//	"derived"  — anything else: synthesis auto-ingests, closer findings,
//	             LLM knowledge_save calls. The LLM's own reasoning
//	             captured at end-of-turn — useful but lower priority
//	             than authoritative material.
func chunkProvenance(source, reportID string) string {
	switch {
	case strings.HasPrefix(source, "agent-shared:"):
		return "shared"
	case strings.HasPrefix(source, "collection:"):
		return "shared" // collections are admin/user-curated content too
	case strings.HasPrefix(reportID, "orch-upload-"):
		return "uploaded"
	case strings.HasPrefix(reportID, "autofill-"):
		return "uploaded"
	}
	return "derived"
}

// chunkDocName derives the clean document name from a chunk's
// section header. IngestReport stores sections as "## <doc name>"
// (often appended with " (part N/M)" when embedding splits a large
// chunk into pieces). Strip both the markdown prefix and any part
// suffix so the LLM sees a stable "this is doc X" identity across
// all chunks of the same document.
//
// Two chunks of the same document share their derived doc name even
// when their raw sections differ (one might be "K8s API (part 1/3)"
// and another "K8s API (part 2/3)"); both resolve to "K8s API".
func chunkDocName(section string) string {
	s := strings.TrimSpace(section)
	s = strings.TrimPrefix(s, "## ")
	s = strings.TrimPrefix(s, "# ")
	return stripChunkPartSuffix(s)
}

// stripChunkPartSuffix removes "(part N)" or "(part N/M)" suffixes
// appended by the chunker's sub-split fallback in vector_store.go
// (embedWithSplitFallback). When a single chunk exceeds the embedder's
// batch size, it gets recursively halved and each piece stored as a
// separate row with section "<orig> (part i/N)". Sections-listing
// callers group by ReportID and want the base name for display, not
// one of the (part X) variants.
func stripChunkPartSuffix(section string) string {
	s := strings.TrimSpace(section)
	// Walk from the end; strip repeated "(part X/Y)" or "(part X)"
	// tails in case sub-split fired multiple times.
	for {
		idx := strings.LastIndex(s, " (part ")
		if idx < 0 {
			return s
		}
		tail := s[idx+len(" (part "):]
		if !strings.HasSuffix(tail, ")") {
			return s
		}
		inner := tail[:len(tail)-1] // drop trailing ')'
		// Accept "N" or "N/M" with digits only.
		looksValid := true
		seenSlash := false
		for i := 0; i < len(inner); i++ {
			c := inner[i]
			if c >= '0' && c <= '9' {
				continue
			}
			if c == '/' && !seenSlash {
				seenSlash = true
				continue
			}
			looksValid = false
			break
		}
		if !looksValid || inner == "" {
			return s
		}
		s = strings.TrimSpace(s[:idx])
	}
}

// agentKnowledgePrefix returns the source-prefix that matches every
// chunk this (user, agent) pair has ingested. Used by the per-agent
// "wipe knowledge" affordance to scope deletion without touching
// other agents or users.
// sourceInScope reports whether a chunk belongs to the corpus named by prefix.
//
// The prefix is "orchestrate:<user>:<agentID>", and a chunk is either exactly
// that or that plus ":<topic>". Written once because the ten places that
// checked it by hand mostly used a bare strings.HasPrefix, which also matches a
// DIFFERENT corpus whose name merely starts the same way — agent "app-guides"
// would have swept in everything belonging to "app-guides-author".
//
// Nothing leaked: user agent IDs are UUIDs, which cannot be proper prefixes of
// each other, and no two hand-written seed ids stand in that relation today. So
// the boundary held by accident of naming rather than by the check, and one
// hand-written id added next to an existing one would have opened it with
// nothing failing. A predicate can be got right once.
func sourceInScope(source, prefix string) bool {
	return source == prefix || strings.HasPrefix(source, prefix+":")
}

func agentKnowledgePrefix(user, agentID string) string {
	return "orchestrate:" + user + ":" + agentID
}

// isPDFUpload reports whether the upload should be treated as a PDF
// for paged-ingest purposes. Checks mime first (authoritative when
// the browser sets it), falls back to filename extension. Used by
// the upload handlers to pick IngestPagedReport vs IngestReport so
// PDF chunks carry "page N" locators for citation.
func isPDFUpload(mime, name string) bool {
	if strings.Contains(strings.ToLower(mime), "pdf") {
		return true
	}
	return strings.HasSuffix(strings.ToLower(name), ".pdf")
}

// handleAgentKnowledgeUpload accepts a single document upload and
// ingests it into the agent's knowledge corpus under topic="attachments".
// Mirrors the document-extraction path the chat-send flow runs, but
// driven by an explicit "manage knowledge" affordance instead of the
// in-conversation paperclip. Body shape matches the chat-send document
// payload so the client can reuse its existing file-read code:
//
//	POST /api/agents/{id}/knowledge/upload
//	{name, mime_type, data: base64}
//	→ {id: reportID, chunks: N, name}
func (T *OrchestrateApp) handleAgentKnowledgeUpload(w http.ResponseWriter, r *http.Request, user, agentID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	netgate.RaiseBodyLimit(r, documentUploadBodyBytes)
	if T.DB == nil {
		http.Error(w, "DB not initialized", http.StatusInternalServerError)
		return
	}
	_, udb, ok := RequireUser(w, r, T.DB)
	if !ok {
		return
	}
	agent, found := T.memoryAgent(r, udb, user, agentID)
	if !found {
		http.NotFound(w, r)
		return
	}
	// The owner's one switch over what a recipient may ADD. Their uploads are
	// private to them and searched only for their turns, which is why this is
	// off by default; an owner turns it on where the agent has to answer from
	// an approved corpus and nothing beside it.
	//
	// Checked on the OWNER's flag and skipped for the owner themselves, who is
	// not a recipient of their own agent and never needed permission for their
	// own documents.
	if !settingIsOn(RootDB, agent, defaultShareUploads) &&
		agent.Owner != "" && agent.Owner != user {
		http.Error(w, "The owner of this agent has not allowed documents of your own here.", http.StatusForbidden)
		return
	}
	var body struct {
		Name     string `json:"name"`
		MimeType string `json:"mime_type"`
		Data     string `json:"data"` // base64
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
	const minUploadChars = 200 // matches the chat-paperclip threshold (runner.go minIngestChars)
	if len(text) < minUploadChars {
		http.Error(w, fmt.Sprintf("extracted text too short (%d chars): minimum is %d", len(text), minUploadChars), http.StatusBadRequest)
		return
	}
	// Use a stable reportID per upload — so the list / delete endpoints
	// can address one document at a time. The framework's IngestReport
	// replaces all chunks under the same reportID on re-ingest, so this
	// ID is also the "edit/replace" handle.
	reportID := fmt.Sprintf("orch-upload-%s-%s-%d", agentID, user, time.Now().UnixNano())
	doc := "## " + name + "\n\n" + text
	// PDFs go through the paged ingest so each chunk carries a
	// "page N" locator for citation. pdftotext emits form-feed (\f)
	// between pages, and IngestPagedReport splits on that. Other
	// formats (DOCX, Markdown, plain text) have no useful per-page
	// locator, so they go through the flat IngestReport path.
	if isPDFUpload(body.MimeType, name) {
		IngestPagedReport(r.Context(), VectorDB, knowledgeSource(user, agentID, "attachments"), reportID, doc)
	} else {
		IngestDocument(r.Context(), VectorDB, knowledgeSource(user, agentID, "attachments"), reportID, name, doc)
	}
	// recordAgentTopic writes per-agent METADATA (topic list); stays on T.DB.
	recordAgentTopic(T.DB, user, agentID, "attachments")
	chunks := countReportChunks(VectorDB, reportID)
	Log("[orchestrate.knowledge] user=%q agent=%s uploaded %q (%d chars → %d chunks) reportID=%s",
		user, agentID, name, len(text), chunks, reportID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":     reportID,
		"name":   name,
		"chunks": chunks,
	})
}

// knowledgeSourcesRoute lists each USER-UPLOADED document
// (grouped by reportID) under this agent's corpus. Returns one entry
// per reportID with the source name, chunk count, and most-recent
// date.
//
// Only returns uploads (orch-upload-* reportIDs). Derived chunks
// (synthesis auto-ingests, closer findings, knowledge_save calls) are
// EXCLUDED so the "Your documents" modal section shows only what the
// user deliberately put in — the agent's own ramblings live separately
// under the "Auto-inferred knowledge" section.
//
//	GET /api/agents/{id}/knowledge/sources
//	→ {sources: [{id, name, chunks, latest}]}
func (T *OrchestrateApp) knowledgeSourcesRoute(at memAt) http.HandlerFunc {
	return jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
		t := at(c)
		prefix := agentKnowledgePrefix(t.user, t.agentID)
		type group struct {
			id     string
			name   string
			chunks int
			latest string
		}
		groups := map[string]*group{}
		// Uploads only — derived chunks appear in the modal's separate
		// "Auto-inferred knowledge" section, not under "Your documents."
		for _, ch := range ChunksWhere(VectorDB, func(x EmbeddedChunk) bool {
			return sourceInScope(x.Source, prefix) && strings.HasPrefix(x.ReportID, "orch-upload-")
		}) {
			g, ok := groups[ch.ReportID]
			if !ok {
				g = &group{id: ch.ReportID, name: ch.Section}
				groups[ch.ReportID] = g
			}
			g.chunks++
			if ch.Date > g.latest {
				g.latest = ch.Date
			}
			// Prefer the document Title (topic/question stamped at ingest);
			// fall back to the SHORTEST section for legacy chunks with no
			// Title (the first chunk's section is the document title
			// "## <name>"; later chunks may be subsection titles within it).
			if ch.Title != "" {
				g.name = ch.Title
			} else if ch.Section != "" && (g.name == "" || len(ch.Section) < len(g.name)) {
				g.name = ch.Section
			}
		}
		type sourceOut struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Chunks int    `json:"chunks"`
			Latest string `json:"latest,omitempty"`
		}
		out := make([]sourceOut, 0, len(groups))
		for _, g := range groups {
			out = append(out, sourceOut{ID: g.id, Name: g.name, Chunks: g.chunks, Latest: g.latest})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Latest > out[j].Latest })
		return map[string]any{"sources": out}, nil
	})
}

// knowledgeSourceDeleteRoute removes every chunk for one
// reportID, scoped to the (user, agent) namespace so a caller can't
// nuke a reportID from a different agent.
//
//	DELETE /api/agents/{id}/knowledge/sources/{reportID}
//	→ {removed: N}
func (T *OrchestrateApp) knowledgeSourceDeleteRoute(at memAt) http.HandlerFunc {
	return jsonapi.Delete(T.DB, func(c *jsonapi.Call, _ struct{}) (any, error) {
		t := at(c)
		reportID := t.item
		if reportID == "" {
			return nil, jsonapi.BadRequest("reportID required")
		}
		prefix := agentKnowledgePrefix(t.user, t.agentID)
		// Scoped to this agent's corpus — another agent's chunk under the same
		// report ID is refused, never a cross-scope delete.
		removed := DeleteChunksWhere(VectorDB, func(x EmbeddedChunk) bool {
			return x.ReportID == reportID && sourceInScope(x.Source, prefix)
		})
		Log("[orchestrate.knowledge] user=%q agent=%s removed %d chunk(s) for source=%s",
			t.user, t.agentID, removed, reportID)
		return map[string]int{"removed": removed}, nil
	})
}

// countReportChunks is a small helper for the upload endpoint to
// report how many chunks the just-ingested document produced.
func countReportChunks(db Database, reportID string) int {
	if db == nil || reportID == "" {
		return 0
	}
	return len(ChunksWhere(db, func(c EmbeddedChunk) bool { return c.ReportID == reportID }))
}

// countAgentKnowledgeChunks returns how many EmbeddedChunks belong to
// the (user, agent) namespace. Cheap-ish single-pass scan used by the
// Memory modal to render the current chunk count next to the wipe
// button. Pulls from the framework's app-wide knowledge bucket so
// counts match what the runner's auto-inject sees.
func countAgentKnowledgeChunks(appDB Database, user, agentID string) int {
	if appDB == nil || user == "" || agentID == "" {
		return 0
	}
	prefix := agentKnowledgePrefix(user, agentID)
	return len(ChunksWhere(appDB, func(c EmbeddedChunk) bool { return sourceInScope(c.Source, prefix) }))
}

// ingestAgentKnowledge persists a free-form note under the agent's
// namespace. IngestReport handles chunking + embedding; we just stamp
// a unique reportID so re-ingests don't replace earlier entries.
// Title is prepended as an "## " heading so SplitReportIntoChunks
// labels the section correctly when the body has no headings of its
// own. Empty topic falls back to the agent-wide bucket — but callers
// should normally pass a normalized topic so retrieval can be sharp.
func ingestAgentKnowledge(ctx context.Context, db Database, user, agentID, topic, title, body string) string {
	return ingestAgentFinding(ctx, db, user, agentID, topic, title, body, "")
}

// ingestAgentFinding is ingestAgentKnowledge for a finding someone other than
// user added to user's copy (a pooled agent's, memory_pool.go): by is who.
// Marked before the cap runs, which counts what others add apart from user's
// own; marked after, a new contribution would count as user's own for that
// one pass and could evict the oldest of them.
func ingestAgentFinding(ctx context.Context, db Database, user, agentID, topic, title, body, by string) string {
	// Each ingest gets a fresh reportID so prior entries persist:
	// IngestReport replaces all chunks under the same reportID.
	return ingestAgentFindingAs(ctx, db, user, agentID, topic, title, body, by,
		fmt.Sprintf("orch-know-%s-%s-%d", agentID, user, time.Now().UnixNano()))
}

// foldFindingTitle heads a finding a compaction drew from a long
// conversation.
const foldFindingTitle = "Noted from an earlier conversation"

// ingestFoldFinding saves one fact a compaction drew from a folded span of a
// conversation, as a finding of the agent's: recall finds it, and it is not in
// every prompt the way a pinned note is. Its id is marked (isFoldFinding) so
// the finding cap counts these apart, and a long-running thread's facts never
// push out what the agent saved itself.
func ingestFoldFinding(ctx context.Context, db Database, user, agentID, body string) string {
	return ingestAgentFindingAs(ctx, db, user, agentID, "", foldFindingTitle, body, "",
		fmt.Sprintf("orch-know-%s-%s-fold%d", agentID, user, time.Now().UnixNano()))
}

// isFoldFinding reports whether a finding's id is one ingestFoldFinding gave:
// "-fold" and digits at its end. A plain finding ends in "-" and digits, so a
// name with "fold" in it does not read as one.
func isFoldFinding(reportID string) bool {
	i := strings.LastIndex(reportID, "-fold")
	if i < 0 {
		return false
	}
	n := reportID[i+len("-fold"):]
	return n != "" && strings.Trim(n, "0123456789") == ""
}

// foldFindingSaved reports whether the agent's findings for user already hold
// text, word for word (case and spacing aside): a compaction drawing the same
// fact from fold after fold saves it once.
func foldFindingSaved(user, agentID, text string) bool {
	want := normalizeFindingText(text)
	if VectorDB == nil || want == "" {
		return false
	}
	prefix := knowledgeSource(user, agentID, "")
	for _, c := range ChunksWhere(VectorDB, func(c EmbeddedChunk) bool {
		return (c.Source == prefix || strings.HasPrefix(c.Source, prefix+":")) && strings.HasPrefix(c.ReportID, "orch-know-")
	}) {
		if strings.Contains(normalizeFindingText(c.Text), want) {
			return true
		}
	}
	return false
}

// ingestAgentFindingAs is ingestAgentFinding under the given reportID.
func ingestAgentFindingAs(ctx context.Context, db Database, user, agentID, topic, title, body, by, reportID string) string {
	if db == nil || user == "" || agentID == "" {
		return ""
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	title = strings.TrimSpace(title)
	if title == "" {
		title = "Note"
	}
	doc := "## " + title + "\n\n" + body
	// Chunks land in the dedicated shared vector store; recordAgentTopic
	// writes per-agent metadata which stays on the app's own DB.
	IngestReport(ctx, VectorDB, knowledgeSource(user, agentID, topic), reportID, doc)
	if topic != "" {
		recordAgentTopic(db, user, agentID, topic)
	}
	markFindingBy(reportID, by)
	// Every save grows the corpus by one document (fresh reportID by design),
	// so the bound is enforced at the single write choke point.
	enforceFindingCap(user, agentID)
	return reportID
}

// enforceFindingCap bounds an agent's self-saved findings at
// tuneFindingHardCap, deleting the OLDEST findings (by ingestion date) first —
// the Reference-layer parity of the fact store's enforceFactHardCap. Scope is
// deliberately narrow: the agent's own corpus (any topic bucket), reportID
// prefix "orch-know-" (a saved finding), EXCLUDING the :attachments bucket —
// chat-pasted documents ride the same ingest path and reportID shape, but
// they're user-provided reference material, not model-saved findings, and a
// cap must never silently discard something the user handed over. Eviction is
// a hard delete (the vector layer has no retirement by design — a dropped
// finding reads as a clean miss, never resurfaces), logged. No-op at cap 0.
//
// On a pooled agent the owner's copy also holds what other people added
// (EmbeddedChunk.By). Those are counted apart, each group to the same limit,
// so a busy pool evicts its own oldest contributions and never the owner's
// findings, and the owner's saving never evicts what others added. What
// compaction noted from long conversations (isFoldFinding) is a group of its
// own too, so a thread that runs for months does not push out what the agent
// chose to save.
func enforceFindingCap(user, agentID string) {
	limit := TuneInt(tuneFindingHardCap)
	if limit <= 0 || VectorDB == nil {
		return
	}
	agentPrefix := knowledgeSource(user, agentID, "")
	attachments := knowledgeSource(user, agentID, "attachments")
	type finding struct {
		reportID string
		date     time.Time
		group    string // own, added by others (a pooled agent's), or from compaction
	}
	seen := map[string]int{} // reportID → index into findings
	var findings []finding
	for _, c := range ChunksWhere(VectorDB, func(c EmbeddedChunk) bool {
		if c.Source != agentPrefix && !strings.HasPrefix(c.Source, agentPrefix+":") {
			return false
		}
		return c.Source != attachments && strings.HasPrefix(c.ReportID, "orch-know-")
	}) {
		ts, err := time.Parse(time.RFC3339, c.Date)
		if err != nil {
			ts = time.Now() // undated legacy chunk: treat as fresh, never the first evicted
		}
		if i, ok := seen[c.ReportID]; ok {
			if ts.Before(findings[i].date) {
				findings[i].date = ts
			}
			continue
		}
		seen[c.ReportID] = len(findings)
		group := "own"
		switch {
		case isFoldFinding(c.ReportID):
			group = "from compaction"
		case c.By != "":
			group = "added by others"
		}
		findings = append(findings, finding{c.ReportID, ts, group})
	}
	byGroup := map[string][]finding{}
	for _, f := range findings {
		byGroup[f.group] = append(byGroup[f.group], f)
	}
	for _, group := range []struct {
		what  string
		found []finding
	}{{"own", byGroup["own"]}, {"added by others", byGroup["added by others"]}, {"from compaction", byGroup["from compaction"]}} {
		if len(group.found) <= limit {
			continue
		}
		sort.Slice(group.found, func(i, j int) bool { return group.found[i].date.Before(group.found[j].date) })
		for i := 0; i < len(group.found)-limit; i++ {
			DeleteReportChunks(VectorDB, group.found[i].reportID)
		}
		Log("[orchestrate.knowledge] finding cap evicted %d oldest finding(s) (%s) for %s/%s (limit %d)",
			len(group.found)-limit, group.what, user, agentID, limit)
	}
}

// searchAgentKnowledge returns up to k semantically relevant chunks
// stored under any source the calling agent is allowed to see:
//   - the agent's own per-(user, agent) corpus (topic-scoped + agent-wide)
//   - each collection directly attached to the agent ("collection:<id>")
//   - each collection attached to an ACTIVE skill ("collection:<id>")
//   - deployment-scope collections (when the agent has no explicit attachments)
//
// Unlike the old cascade-by-source path that early-returned on the
// first source with hits, this does a UNION search: one vector pass
// across the entire chunk table, filtered to the allowed-source set,
// ranked by relevance. The most relevant chunk might live in a
// skill-attached PDF even when the agent's own corpus has marginally-
// relevant chunks — we want the vector model picking, not source
// priority.
//
// activeSkills passes the SkillRecords selected by the classifier
// this turn; their AttachedCollections feed the allow predicate.
// Pass nil/empty when no skills are active (Builder, classifier off).
// Skill SelfTraining corpus is intentionally NOT a thing — that path
// compounded drift and was removed. Admin-curated collections only.
// ChunkScope filters chunks by provenance during a vector search.
// Lets knowledge_search (curated-only) and memory_search (derived-
// only) share one ranking pass — the predicate runs before scoring
// so each tool gets a focused result set without re-querying the
// vector index.
type ChunkScope int

const (
	// ChunkScopeAll returns both curated (user/admin-provided uploads,
	// shared KB, collections, skill self-training) AND derived (LLM-
	// produced via memory_save, synthesis auto-ingest). Used by the
	// turn-start auto-injection when the agent has both layers on.
	ChunkScopeAll ChunkScope = iota
	// ChunkScopeCuratedOnly drops derived chunks. The semantic that
	// powers knowledge_search (Knowledge layer is uploaded files only)
	// and the per-agent DisableInferred path — "only return the user's
	// authoritative content, none of the LLM's own derivations."
	ChunkScopeCuratedOnly
	// ChunkScopeDerivedOnly drops curated chunks. Powers memory_search
	// — "what has the agent learned that I haven't told it?"
	ChunkScopeDerivedOnly
)

// searchAgentKnowledgeVec is searchAgentKnowledge with an optional caller-
// supplied query embedding (qVec), so a multi-layer caller (unified recall)
// embeds the query once instead of once per layer. nil/empty qVec keeps the
// embed-here behavior.
// baseUser is the agent's OWNER when somebody else is running it. It resolves
// the agent's attached COLLECTIONS in the owner's namespace, which is what makes
// a dependency travel with the agent, and it is not a memory decision: a
// collection is knowledge somebody attached on purpose.
//
// baseCorpus is the memory decision, separated from it. It says whether this
// run also searches the owner's own accumulated corpus for this agent — what
// the agent worked out for itself while talking to them. The two rode one
// argument until a switch over the second silently withheld the first.
func searchAgentKnowledgeVec(ctx context.Context, db Database, user, baseUser string, baseCorpus bool, agentID, topic, query string, qVec []float32, k int, activeSkills []SkillRecord, agentAttachedCollections []string, defaults bool, scope ChunkScope) []SearchHit {
	// db is kept in the signature for caller compatibility and acts as
	// the system-readiness gate. The chunk search itself runs against
	// VectorDB now (the dedicated shared store, partitioned by Source
	// tag) — the agent's own corpus AND any deployment-scoped collection
	// chunks all live there, so the prior two-pass-merge against RootDB
	// is no longer needed (pass 1 covers everything the allow predicate
	// matches).
	_ = db
	if VectorDB == nil || strings.TrimSpace(query) == "" || k <= 0 {
		return nil
	}
	// The agent's per-(user, agent) corpus uses a PREFIX (sources
	// like orchestrate:<user>:<agent>, plus topic suffixes like
	// orchestrate:<user>:<agent>:attachments, ...:kubernetes, etc.).
	// An exact-match map can't capture that — we'd miss every
	// uploaded document (those live under :attachments) unless the
	// turn's classified topic happens to equal "attachments". Use a
	// PREDICATE: prefix match for agent corpus, exact match for the
	// rest (shared KB, skill corpora, collection corpora). Optionally
	// scope the results by provenance (curated vs derived) for the
	// Knowledge / Memory split.
	agentPrefix := knowledgeSource(user, agentID, "")
	// Topic scoping: when the caller names a SPECIFIC topic (not the general /
	// agent-wide fallback), narrow the agent's OWN corpus to that topic's bucket
	// for precision — but ALWAYS keep uploaded documents (the :attachments bucket)
	// in scope, since uploads are cross-topic reference material the user added on
	// purpose (see the ingest path at knowledgeSource(..., "attachments")). A
	// general or empty topic keeps the original agent-wide prefix span. The
	// template/base layer and attached collections below are left wide — they are
	// not partitioned by this turn's topic.
	topicScoped := topic != "" && topic != generalTopic
	agentTopicSource, attachmentsSource := "", ""
	if topicScoped {
		agentTopicSource = knowledgeSource(user, agentID, topic)
		attachmentsSource = knowledgeSource(user, agentID, "attachments")
	}
	matchesAgentCorpus := func(src string) bool {
		if topicScoped {
			return src == agentTopicSource || strings.HasPrefix(src, agentTopicSource+":") ||
				src == attachmentsSource || strings.HasPrefix(src, attachmentsSource+":") ||
				src == agentPrefix
		}
		return src == agentPrefix || strings.HasPrefix(src, agentPrefix+":")
	}
	// Template/base layer (enabler #1 of agent-as-template): a SCOPED instance
	// (runtimeUser != the agent's owner) also searches the template owner's corpus,
	// so a per-appliance instance inherits the template's base knowledge on top of
	// its own. Empty when the run isn't scoped (baseUser unset or == user).
	basePrefix := ""
	if baseCorpus && baseUser != "" && baseUser != user {
		basePrefix = knowledgeSource(baseUser, agentID, "")
	}
	// Per-agent shared KB was deprecated in favor of attached
	// collections — admins curate corpus by minting a Collection and
	// attaching it to the agent (which makes the corpus reusable
	// across agents instead of stranded on one). Any chunks still
	// living under agentSharedSource() from before the move are no
	// longer reachable from RAG; the admin can re-ingest them as a
	// collection if they still matter.
	exact := make(map[string]bool, len(agentAttachedCollections)+4)
	// Agent-attached collections, resolved as the agent's OWNER, through the
	// one builder every other path uses.
	//
	// This reverses an earlier rule, deliberately, so it is worth saying what
	// changed and why. Those collections were once in scope by id with no check
	// at all, which meant attaching a private one to an agent and sharing that
	// agent served the owner's corpus to anybody who could run it — silently,
	// because the collection was never shared, the agent was. The fix then was
	// to resolve them as the RUNNER, matching how a shared agent's credentials
	// and tools resolve.
	//
	// That made a shared agent arrive hollow. Its author's documents were the
	// point of it, and the recipient got an agent whose instructions described
	// a corpus it could no longer read. The answer is not to choose between a
	// silent leak and a hollow agent: a dependency TRAVELS with the agent and
	// is SCOPED to it.
	//
	// The scope is what keeps that safe. Nothing here puts the collection in
	// the runner's own namespace: they cannot attach it to an agent of theirs,
	// search it directly, or see it in their collection list. It is readable
	// through this agent's retrieval and nowhere else. Their own corpus under
	// this agent stays theirs — capability travels, history does not.
	exact, withheld := agentCorpusSourceSet(user, baseUser, agentAttachedCollections, activeSkills, defaults)
	if len(withheld) > 0 {
		// Logged here, and SAID once per turn where the run starts
		// (trackMissingDependencies): the model is told the corpus is gone,
		// the session gets its breadcrumb, and the owner is told when
		// somebody else's run found it. Reporting from a search as well would
		// be a second voice for the same gap, repeated per search.
		Log("[orchestrate.knowledge] agent=%s run by %q: %d attached collection(s) withheld, not readable by the owner any more: %v",
			agentID, user, len(withheld), withheld)
	}
	allow := func(c EmbeddedChunk) bool {
		// Source allow-list (prefix for agent corpus, exact for the rest).
		inAllowed := false
		if matchesAgentCorpus(c.Source) {
			inAllowed = true
		} else if basePrefix != "" && (c.Source == basePrefix || strings.HasPrefix(c.Source, basePrefix+":")) {
			inAllowed = true // template/base layer for a scoped instance
		} else if exact[c.Source] {
			inAllowed = true
		}
		if !inAllowed {
			return false
		}
		// Provenance gate: "derived" = LLM-generated (memory_save,
		// synthesis auto-ingest, closer findings); anything else is
		// curated (uploads, shared KB, collections, skill self-
		// training). ChunkScopeAll skips the gate entirely.
		switch scope {
		case ChunkScopeCuratedOnly:
			if chunkProvenance(c.Source, c.ReportID) == "derived" {
				return false
			}
		case ChunkScopeDerivedOnly:
			if chunkProvenance(c.Source, c.ReportID) != "derived" {
				return false
			}
		}
		return true
	}

	cfg := GetEmbeddingConfig()
	vec := qVec
	if len(vec) == 0 && cfg.Enabled {
		if v, err := Embed(ctx, query); err == nil && len(v) > 0 {
			vec = v
		}
	}
	// Filter BEFORE ranking. At scale (many users / collections /
	// skill corpora), an unfiltered top-N gets dominated by chunks
	// the calling agent isn't allowed to see, and post-filtering
	// returns empty even when the agent has perfectly relevant
	// chunks in its corpus.
	//
	// Single pass over VectorDB — agent corpus AND deployment-scoped
	// collection chunks both live there now, so the allow predicate
	// (agentPrefix OR exact[c.Source]) covers everything in one ranked
	// search. The prior RootDB second-pass + merge dance is gone.
	// Hybrid recall: vector (semantic) + keyword (lexical), merged — so an exact
	// term the embedding semantically near-misses still surfaces. Hybrid also
	// covers the no-embedding case (keyword only), replacing the old fallback.
	hits := HybridSearchByPredicate(VectorDB, allow, query, vec, k)
	// Operator-set recall floor (admin tunable; default 0 = off): drop hits
	// below the cosine threshold so a high min-score deployment trades recall
	// for precision. No-op at 0, preserving the prior "return top-k" behavior.
	if ms := RecallMinScore(); ms > 0 {
		kept := hits[:0]
		for _, h := range hits {
			if float64(h.Score) >= ms {
				kept = append(kept, h)
			}
		}
		hits = kept
	}
	return hits
}

// mergeHitsByScore combines two hit slices, dedups by chunk ID,
// sorts by Score descending, and caps at k. Used to merge per-app
// + RootDB query results when deployment collections are in scope.
// mergeHitsByScore delegates to the lifted core primitive; kept as a
// package-local alias so existing call sites read unchanged.
func mergeHitsByScore(a, b []SearchHit, k int) []SearchHit {
	return MergeHitsByScore(a, b, k)
}

func filterHitsBySource(hits []SearchHit, source string, k int) []SearchHit {
	out := make([]SearchHit, 0, k)
	for _, h := range hits {
		if h.Source != source {
			continue
		}
		out = append(out, h)
		if len(out) >= k {
			break
		}
	}
	return out
}

// knowledgeSearchExcerptMaxChars caps how much chunk body
// knowledge_search returns per hit. The hit list is a preview pane:
// LLM scans the excerpts + source attributions, picks which document
// to read fully via fetch_knowledge_doc, and only then sees the
// surrounding body. Mirrors web_search → fetch_url ergonomics; cuts
// per-turn tool-result tokens by ~10x on multi-hit searches.
const knowledgeSearchExcerptMaxChars = 300

// knowledgeSearchExcerpt trims a chunk body to a preview suitable for
// the knowledge_search result list. Truncates at a word boundary +
// ellipsis when over the cap; returns the body unchanged when already
// short enough.
func knowledgeSearchExcerpt(text string) string {
	text = strings.TrimSpace(text)
	if len(text) <= knowledgeSearchExcerptMaxChars {
		return text
	}
	cut := textutil.HeadBytes(text, knowledgeSearchExcerptMaxChars)
	if idx := strings.LastIndex(cut, " "); idx > knowledgeSearchExcerptMaxChars/2 {
		cut = cut[:idx]
	}
	return strings.TrimRight(cut, " \t\n") + "..."
}

// aboveRelevanceFloor drops hits under core.RelevanceFloor — the one floor
// every retrieval surface applies (see its comment for why the tools need
// one at all). Callers that report how many were dropped compare lengths.
func aboveRelevanceFloor(hits []SearchHit) []SearchHit {
	kept := hits[:0:0]
	for _, h := range hits {
		if h.Score >= RelevanceFloor {
			kept = append(kept, h)
		}
	}
	return kept
}

// memorySaveDedupThreshold is the cosine floor above which a memory_save is
// treated as a near-duplicate of an existing derived finding and skipped. Every
// save mints a fresh reportID (chunks never overwrite), so without this gate a
// re-saved finding proliferates near-identical chunks that then crowd each other
// in memory_search. Mirrors the fact layer's semantic dedup (factDedupSimThreshold
// = 0.90); set conservatively so only clear duplicates are dropped, not merely
// related material worth keeping separately.
const memorySaveDedupThreshold = 0.90

// --- Tools the LLM can call directly --------------------------------------

// memoryHelpText returns the same spec the description carries.
// Kept as a separate function so the help action returns plain
// markdown without re-quoting the description body.
func memoryHelpText() string {
	return `memory, usage:

  action="save": persist a finding to Reference Memory.
                    Required: content. Optional: topic, subject.
  action="search": semantic search over saved findings.
                    Required: query. Optional: topic, k.
  action="forget": delete chunks. Pass id (surgical, one entry)
                    OR query (+ optional topic, k for bulk).
  action="help": show this spec.

Findings live under snake_case topic slugs; reuse from the
"Known topics" block when applicable, or omit topic to span all
(search/forget) / land in "general" (save).
`
}

// memorySave is the save-action implementation. Extracted so the
// grouped memoryToolDef can route through it cleanly.
// memorySave saves a finding. ctx is the remember call's: it says whether the
// conversation in view held outside content, which the finding records.
func (t *chatTurn) memorySave(callCtx context.Context, args map[string]any) (string, error) {
	topic := normalizeTopic(stringArg(args, "topic"))
	// A finding saved in a conversation about one document stays with it
	// (MemoryPerDocument): under that document's topic, which seesFinding
	// keeps out of every other document's turns.
	if doc := t.memoryDocument(); doc != "" {
		topic = docTopic(doc) + "." + topic
	}
	content := strings.TrimSpace(stringArg(args, "content"))
	if content == "" {
		return "", errors.New("content is required")
	}
	subject := strings.TrimSpace(stringArg(args, "subject"))
	if subject == "" {
		subject = strings.TrimSpace(stringArg(args, "title"))
	}
	if subject == "" {
		subject = topic
	}
	ctx, cancel := context.WithTimeout(context.Background(), knowledgeIngestTimeout())
	defer cancel()
	// Whose copy it goes into: the runner's own, or on a pooled agent the
	// owner's, recorded as coming from the runner (memory_pool.go).
	into, by, poolNote := t.findingTarget()
	// Save-time dedup: skip when a near-identical finding is already in this
	// agent's derived memory, so re-saving the same material doesn't proliferate
	// chunks that later crowd each other in memory_search. Mirrors the fact
	// layer's semantic dedup. Best-effort — any embed/search failure falls
	// through to a normal save rather than dropping the content. Scoped to the
	// agent's OWN derived chunks (orch-know-*), across all topics, so a
	// duplicate saved under a different topic slug is still caught.
	var conflictNote string
	semanticDedupRan := false
	if VectorDB != nil {
		if cfg := GetEmbeddingConfig(); cfg.Enabled {
			if vec, err := Embed(ctx, content); err == nil && len(vec) > 0 {
				semanticDedupRan = true
				agentPrefix := knowledgeSource(into, t.agent.ID, "")
				allow := func(c EmbeddedChunk) bool {
					if c.Source != agentPrefix && !strings.HasPrefix(c.Source, agentPrefix+":") {
						return false
					}
					// Another document's finding is not a duplicate of this one's.
					if !t.seesFinding(c.Source) {
						return false
					}
					return strings.HasPrefix(c.ReportID, "orch-know-") // derived (memory_save) only
				}
				// One search serves two checks: top-1 for dedup, and the
				// related-but-not-duplicate band for the conflict rail.
				hits := SearchChunksByPredicate(VectorDB, allow, vec, conflictScanK)
				if len(hits) > 0 && float64(hits[0].Score) >= memorySaveDedupThreshold {
					return fmt.Sprintf("Already saved (deduped): a near-identical finding is already in Memory (%.0f%% match). Skipping to avoid duplicate chunks: retrieve the existing one via %s.",
						hits[0].Score*100, memRecallPhrase()), nil
				}
				// Conflict rail (opt-in): surface an existing finding this one
				// contradicts. Never blocks the save — the flag rides the result.
				conflictNote = t.detectFindingConflict(content, hits)
			}
		}
	}
	// Text-tier dedup backstop: with embeddings off (or the embed erroring),
	// the semantic pass above never ran and saves previously proceeded with
	// ZERO dedup, silently — the exact failure it catches is the model
	// re-saving the same finding verbatim across a session. Whitespace/case-
	// insensitive equality only; rephrasings need the semantic tier.
	if VectorDB != nil && !semanticDedupRan && t.findingExactDuplicateIn(into, content) {
		return fmt.Sprintf("Already saved (deduped): this exact finding is already in Memory. Skipping: retrieve it via %s.", memRecallPhrase()), nil
	}
	reportID := ingestAgentFinding(ctx, t.app.DB, into, t.agent.ID, topic, subject, t.attributedToSpeaker(content), by)
	// A finding about something that happened on a date is dated, so it can
	// age out of recall hints instead of being offered as news for good.
	if kind, at := provenance.ClassifyMemKind(content, time.Now()); kind == provenance.MemKindEvent && reportID != "" && VectorDB != nil {
		tagFindingChunks(reportID, chunkKindEvent, at, MemoryProvenance{})
	}
	// Written with outside content in view: it may restate what that content
	// told the agent (docs/design/memory-from-outside-content.md).
	exposed := t.writeExposed(callCtx)
	if exposed && reportID != "" {
		markFindingExposed(reportID)
	}
	Log("[memory] agent=%s saved a finding (exposed=%v)", t.agent.ID, exposed)
	return fmt.Sprintf("Saved %d chars under topic %q in Memory. Future similar questions can retrieve this via %s.%s%s",
		len(content), topic, memRecallPhrase(), conflictNote, poolNote), nil
}

// findingExactDuplicate reports whether one of the agent's own saved findings
// already carries content verbatim (whitespace/case-insensitive chunk-text
// equality). The dedup tier for saves the semantic pass can't cover. Scoped
// exactly like the semantic dedup: own corpus, orch-know- reports only. Long
// findings that split into multiple chunks won't match whole — acceptable for
// a backstop tier.
func (t *chatTurn) findingExactDuplicate(content string) bool {
	return t.findingExactDuplicateIn(t.memName(), content)
}

// findingExactDuplicateIn is findingExactDuplicate over into's copy of the
// agent's findings: the runner's own, or on a pooled agent the owner's.
func (t *chatTurn) findingExactDuplicateIn(into, content string) bool {
	if VectorDB == nil {
		return false
	}
	want := normalizeFindingText(content)
	if want == "" {
		return false
	}
	agentPrefix := knowledgeSource(into, t.agent.ID, "")
	for _, c := range ChunksWhere(VectorDB, func(c EmbeddedChunk) bool {
		if c.Source != agentPrefix && !strings.HasPrefix(c.Source, agentPrefix+":") {
			return false
		}
		if !t.seesFinding(c.Source) {
			return false // another document's, not a duplicate of this one's
		}
		return strings.HasPrefix(c.ReportID, "orch-know-")
	}) {
		if normalizeFindingText(c.Text) == want {
			return true
		}
	}
	return false
}

// normalizeFindingText lowercases and collapses all whitespace so cosmetic
// differences don't defeat the exact-text dedup tier.
func normalizeFindingText(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

// knowledgeToolDefScoped builds a knowledge-search tool parameterized by which
// skills' AttachedCollections widen the search scope. The main turn passes
// t.skillsActive (empty now that skills aren't in-context); a use_expert
// worker passes []SkillRecord{expert} so the expert can search its OWN
// attached corpus.
func (t *chatTurn) knowledgeToolDefScoped(scopeSkills []SkillRecord) AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name:        "knowledge_search",
			Description: "Search this agent's knowledge corpus (uploaded docs, attached collections, skill self-training). Returns hits with excerpts, source_doc, section, and a doc_id: pass the doc_id to `fetch_knowledge_doc` when an excerpt isn't enough. Below-floor matches are filtered; a 'no strong matches' result means the corpus has nothing confident, not license to speculate. Topic-scoped by default; pass explicit `topic` to query a different bucket. Distinct from `memory(search)` (your own prior derived findings) and `search_facts` (Explicit Memory notes already in your prompt).",
			Parameters: map[string]ToolParam{
				"query": {
					Type:        "string",
					Description: "Natural-language search query. The user's current question often works well, possibly trimmed to the gist.",
				},
				"topic": {
					Type:        "string",
					Description: "Optional snake_case topic slug to scope the search. Omit to search across all topics (broadest). Pass an existing slug from the \"Known topics\" block in your system prompt to narrow to a single subject area when you know which one applies.",
				},
				"k": {
					Type:        "number",
					Description: "Max number of hits to return (default 5, cap 20). Leave default unless you specifically want a wider net.",
				},
			},
			Required: []string{"query"},
			Caps:     []Capability{CapRead},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			query := strings.TrimSpace(stringArg(args, "query"))
			if query == "" {
				return "", errors.New("query is required")
			}
			k := KnowledgeTopK()
			if v, ok := args["k"].(float64); ok && v > 0 {
				k = int(v)
				if maxK := KnowledgeMaxK(); k > maxK {
					k = maxK
				}
			}
			// Topic scoping: the LLM picks the slug via the topic= arg
			// (referencing the "Known topics" block in its prompt).
			// Empty or garbage collapses to generalTopic — agent-wide
			// retrieval without a per-subject filter.
			topic := normalizeTopic(stringArg(args, "topic"))
			ctx, cancel := context.WithTimeout(context.Background(), knowledgeIngestTimeout())
			defer cancel()
			hits := t.searchOwnKnowledge(ctx, topic, query, t.embedQuery(ctx, query), k, scopeSkills, ChunkScopeCuratedOnly)
			rawHits := len(hits)
			hits = aboveRelevanceFloor(hits)
			dropped := rawHits - len(hits)
			if len(hits) == 0 {
				if dropped > 0 {
					return fmt.Sprintf("No strong matches. Vector search returned %d chunk(s) but ALL scored below the relevance floor (%.2f): they would have pulled tangentially-related content (different topic, surface-word matches only) into your context. Do NOT speculate from absent results. Either rephrase the query, widen by passing topic=\"\", or proceed without prior context and acknowledge that the Knowledge layer didn't have a confident answer.", dropped, RelevanceFloor), nil
				}
				return "No matching curated content. The Knowledge layer (uploads, shared KB, collections) has nothing on that: try " + memRecallPhrase() + " for the agent's own derived findings, or proceed without prior context.", nil
			}
			// The shared hit shape (core.HitFormat), the same one every app's
			// collection search renders. Excerpted, because this list is a
			// preview pane: the follow-up fetch_knowledge_doc reads the body,
			// which is why doc_id and section are printed — the fetch reads
			// a long document from the TOP unless told where to go. Score is
			// dropped (the LLM trusts the ranking the way it trusts
			// web_search's ordering); provenance only surfaces when
			// "derived" (uploaded/shared is the expected default).
			return HitFormat{
				Excerpt: knowledgeSearchExcerptMaxChars,
				DocIDs:  true,
				Tag: func(h SearchHit) string {
					if chunkProvenance(h.Source, h.ReportID) == "derived" {
						return "derived"
					}
					return ""
				},
			}.Render(hits), nil
		},
	}
}

// fetchKnowledgeDocDefaultMax caps the output of fetch_knowledge_doc
// when the LLM doesn't specify max_chars. ~10k chars ≈ 2.5k tokens —
// enough to read a typical article body without blowing the round's
// context budget. The hard ceiling is fetchKnowledgeDocCap.
const fetchKnowledgeDocDefaultMax = 10000

// fetchKnowledgeDocCap is the absolute maximum chars one
// fetch_knowledge_doc call can return. Caller-supplied max_chars
// gets clamped to this; for genuinely massive docs the LLM has to
// use knowledge_search to find the right section rather than
// re-reading the whole thing.
const fetchKnowledgeDocCap = 30000

// fetchKnowledgeDocToolDef builds the drill-down tool that
// reconstructs a document body from its chunks. The LLM passes a
// doc_id obtained from a knowledge_search hit; the handler walks the
// vector store for every chunk with that ReportID, gates on the same
// allow predicate as searchAgentKnowledge (so an agent can only
// fetch docs from its own corpus + attached collections), and returns
// the chunks joined in section order. Truncates at max_chars with a
// pointer back to knowledge_search for finer-grained retrieval.
func (t *chatTurn) fetchKnowledgeDocToolDef() AgentToolDef {
	return t.fetchKnowledgeDocScoped(t.skillsActive)
}

// fetchKnowledgeDocScoped is fetchKnowledgeDocToolDef parameterized by
// which skills' AttachedCollections are in the allow-scope. The main
// fetch passes t.skillsActive (empty); a skill_knowledge_fetch_doc call
// passes []SkillRecord{skill} so a doc_id surfaced by that skill's
// collection actually resolves here (the predicate must agree with the
// search scope).
func (t *chatTurn) fetchKnowledgeDocScoped(scopeSkills []SkillRecord) AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name:        "fetch_knowledge_doc",
			Description: "Read the body of a document by doc_id (from a knowledge_search hit). Returns the doc text with section headers, capped at max_chars (default 10000, ceiling 30000). A truncated reply ends with the offset to pass back: call again with that offset to read the next window, as many times as it takes. Pass section to jump straight to one part of a long document instead of paging from the top. Pass grep to find lines in the document: each hit comes with its line number and @offset, and offset then reads around it, use this instead of paging through a long document looking for one thing. Gated to your accessible corpus.",
			Parameters: map[string]ToolParam{
				"doc_id": {
					Type:        "string",
					Description: "doc_id from a knowledge_search hit.",
				},
				"section": {
					Type:        "string",
					Description: "Optional. Return only sections whose heading contains this text, case-insensitive (e.g. \"POST /rest/clients\"). Omit to read from the top; the reply then lists the available section headings.",
				},
				"max_chars": {
					Type:        "number",
					Description: "Optional. Max characters returned (default 10000, ceiling 30000).",
				},
				"offset": {
					Type:        "number",
					Description: "Optional. Character offset to start reading from: the value a previous truncated reply told you to pass, or the @offset on a grep hit. 0 (default) reads from the top. Counted within the section when section is also given.",
				},
				"grep": {
					Type:        "string",
					Description: "Optional. Return only the lines of the document matching this pattern (case-insensitive; a regular expression when it compiles as one, else a substring), each as \"L<line> @<offset>: text\". Combine with section to search one part. Then read around a hit with offset=<that @offset>.",
				},
				"context": {
					Type:        "number",
					Description: "Optional, with grep: lines of context before and after each match (default 0).",
				},
			},
			Required: []string{"doc_id"},
			Caps:     []Capability{CapRead},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			docID := strings.TrimSpace(stringArg(args, "doc_id"))
			if docID == "" {
				return "", errors.New("doc_id is required")
			}
			t.noteRecallHintPull(docID) // recall telemetry: pull acted on a hinted doc?
			wantSection := strings.TrimSpace(stringArg(args, "section"))
			offset := 0
			if v, ok := args["offset"].(float64); ok && v > 0 {
				offset = int(v)
			}
			maxChars := fetchKnowledgeDocDefaultMax
			if v, ok := args["max_chars"].(float64); ok && v > 0 {
				maxChars = int(v)
				if maxChars > fetchKnowledgeDocCap {
					maxChars = fetchKnowledgeDocCap
				}
			}
			// Build the same allow predicate as searchAgentKnowledge so
			// fetch can never reach across into another agent's or
			// another user's corpus. Agent-attached collections are
			// always in scope; active skill collections AND deployment-
			// scope collections also feed in so a doc_id returned from
			// knowledge_search via either path actually resolves here.
			// The same set the search built, from the same function, so a
			// doc_id knowledge_search returned resolves here and one it
			// withheld does not.
			agentPrefix := t.agentCorpusPrefix()
			ownerPrefix := t.ownerCorpusPrefix(ChunkScopeAll)
			exact := t.agentCorpusSources(scopeSkills)
			allowSource := func(src string) bool {
				// Another document's finding stays with it (MemoryPerDocument),
				// fetched by id or not.
				if !t.seesFinding(src) {
					return false
				}
				if src == agentPrefix || strings.HasPrefix(src, agentPrefix+":") {
					return true
				}
				if ownerPrefix != "" && (src == ownerPrefix || strings.HasPrefix(src, ownerPrefix+":")) {
					return true
				}
				return exact[src]
			}
			if VectorDB == nil {
				return "", errors.New("vector store unavailable")
			}
			chunks := ChunksWhere(VectorDB, func(c EmbeddedChunk) bool {
				return c.ReportID == docID && allowSource(c.Source)
			})
			if len(chunks) == 0 {
				return fmt.Sprintf("No document found with doc_id=%q in your accessible knowledge corpus. The doc_id either doesn't exist, has been deleted, or belongs to a corpus you can't access. If you got the doc_id from a recent %s call and the document was deleted between turns, re-run the search.", docID, memKnowledgePhrase()), nil
			}
			// Document order (Ord stamp, natural-sort fallback for legacy
			// rows) — the same ordering AssembleChunkDoc uses, so a fetch
			// here and a FetchCollectionDoc elsewhere read the same way.
			SortChunksForAssembly(chunks)
			// Name the document by its stamped Title, as knowledge_search
			// does. The fallback reads the FIRST section's heading, which
			// is the upload's "## <name>" line now that chunks are in
			// order — under the old alphabetical sort it was whichever
			// heading sorted first, so a fetch opened with "# Background".
			docName := strings.TrimSpace(chunks[0].Title)
			if docName == "" {
				docName = chunkDocName(chunks[0].Section)
			}
			if docName == "" {
				docName = "(unnamed document)"
			}
			// Computed before any filtering so a miss can say what DOES exist.
			headings := sectionHeadings(chunks, docName)
			if wantSection != "" {
				kept := chunksInSection(chunks, wantSection)
				if len(kept) == 0 {
					return fmt.Sprintf("No section of %q matches %q.\n\nAvailable sections (%d):\n%s",
						docName, wantSection, len(headings), headingList(headings)), nil
				}
				chunks = kept
			}
			var b strings.Builder
			fmt.Fprintf(&b, "# %s\n\n", docName)
			lastSection := ""
			for _, c := range chunks {
				section := strings.TrimSpace(strings.TrimPrefix(c.Section, "## "))
				// Skip the section header on chunks whose Section
				// equals the doc title (e.g. single-section docs where
				// chunkDocName(Section) and Section are the same string).
				if section != lastSection && section != "" && section != docName {
					fmt.Fprintf(&b, "## %s\n\n", section)
					lastSection = section
				}
				if c.Kind != "" {
					fmt.Fprintf(&b, "*[%s]* ", c.Kind)
				}
				b.WriteString(strings.TrimSpace(c.Text))
				b.WriteString("\n\n")
			}
			out := strings.TrimSpace(b.String())
			// grep searches the assembled text (the whole document, or the
			// section subset) and returns hits with the @offset that a
			// follow-up read lands on. Same shape as run_command's grep.
			if grep := strings.TrimSpace(stringArg(args, "grep")); grep != "" {
				context := 0
				if v, ok := args["context"].(float64); ok && v > 0 {
					context = int(v)
				}
				ref := fmt.Sprintf("doc_id=%q", docID)
				if wantSection != "" {
					ref += fmt.Sprintf(", section=%q", wantSection)
				}
				return OutputPage{Text: out, Ref: ref, Offset: offset, Max: maxChars, Tool: "fetch_knowledge_doc", Grep: grep, Context: context}.Read()
			}
			total := len(out)
			if offset >= total && total > 0 {
				return fmt.Sprintf("offset %d is past the end of %q (%d chars). The document has been read in full; start again with offset=0 if you need it.", offset, docName, total), nil
			}
			window, end := WindowText(out, offset, maxChars)
			if end >= total {
				return window, nil
			}
			// Truncated. The offset is the one parameter that always reaches
			// the rest, so it is always named; the section list is offered as
			// the faster route when reading from the top of a structured
			// document, since the part wanted is usually one heading away.
			note := fmt.Sprintf("\n\n[...truncated; this document is %d chars and you have read %d to %d. Call again with offset=%d to continue.",
				total, offset, end, end)
			if offset == 0 && wantSection == "" && len(headings) > 1 {
				note += fmt.Sprintf(" Or jump straight to a part with section=\"...\", the %d sections are:\n%s",
					len(headings), headingList(headings))
			}
			return window + note + "]", nil
		},
	}
}

// memorySearch is the search-action implementation. Same ranking
// pass + topic scoping as knowledge_search but filters to derived
// chunks only. Returns a numbered text block with mem_ids so the
// LLM can pass them to memory(action="forget", id=...) for
// surgical cleanup.
func (t *chatTurn) memorySearch(args map[string]any) (string, error) {
	query := strings.TrimSpace(stringArg(args, "query"))
	if query == "" {
		return "", errors.New("query is required")
	}
	k := ReferenceRecallK()
	if v, ok := args["k"].(float64); ok && v > 0 {
		k = int(v)
		if maxK := KnowledgeMaxK(); k > maxK {
			k = maxK
		}
	}
	topic := normalizeTopic(stringArg(args, "topic"))
	ctx, cancel := context.WithTimeout(context.Background(), knowledgeIngestTimeout())
	defer cancel()
	hits := t.searchOwnKnowledge(ctx, topic, query, t.embedQuery(ctx, query), k, t.skillsActive, ChunkScopeDerivedOnly)
	rawHits := len(hits)
	filtered := aboveRelevanceFloor(hits)
	// THE recency pass for findings — the same one unified recall's [finding]
	// layer applies, and the only one anywhere (core vector search ranks on
	// relevance alone; see the design note in core/vector_store.go). Findings
	// are self-saved reference material, so a fresher one outranks an
	// equally-relevant stale one; strength rides tune_recency_weight.
	hits = rerankFindingsByRecency(filtered, time.Now())
	dropped := rawHits - len(hits)
	if len(hits) == 0 {
		if dropped > 0 {
			return fmt.Sprintf("No strong matches. Vector search returned %d derived chunk(s) but ALL scored below the relevance floor (%.2f): they would have been tangentially related. Do NOT speculate from absent results. Rephrase the query, widen by passing topic=\"\", or proceed without prior context.", dropped, RelevanceFloor), nil
		}
		return "No matching derived recollections. The Memory layer is empty for this query: try knowledge_search for curated content, or proceed without prior context and call memory(action=\"save\") after you investigate.", nil
	}
	var b strings.Builder
	for i, h := range hits {
		if i > 0 {
			b.WriteString("\n\n")
		}
		topic := strings.TrimSpace(strings.TrimPrefix(h.Section, "## "))
		if topic == "" {
			topic = "(no topic)"
		}
		fmt.Fprintf(&b, "%d. %s", i+1, topic)
		if h.Date != "" {
			if dt, err := time.Parse(time.RFC3339, h.Date); err == nil {
				fmt.Fprintf(&b, " (%s)", dt.Format("2006-01-02"))
			}
		}
		b.WriteString("\n")
		fmt.Fprintf(&b, "   mem_id: %s\n   ", h.ID)
		// Excerpt (not the full chunk) — mirrors knowledge_search so recall doesn't
		// dump whole documents into the context window every time it fires.
		b.WriteString(strings.ReplaceAll(knowledgeSearchExcerpt(h.Text), "\n", "\n   "))
	}
	out := b.String()
	// Reference → graph bridge: fold in the structured relationships for any known
	// entity these passages name, mirroring the graph → Reference bridge recall_about
	// runs in the other direction — so one recall returns unstructured + structured
	// together. Scan the full hit text (not just the rendered excerpt) for coverage.
	var scan strings.Builder
	for _, h := range hits {
		scan.WriteString(h.Text)
		scan.WriteByte('\n')
	}
	if g := t.passageRelatedGraph(scan.String()); g != "" {
		out += "\n\n" + g
	}
	return out, nil
}

// memoryForget is the forget-action implementation. Two modes: surgical
// (id=...), which deletes, and query=..., which only lists candidates with
// their ids so the delete that follows is by id. The admin per-agent wipe in
// the Memory modal is the path for bulk reset.
func (t *chatTurn) memoryForget(args map[string]any) (string, error) {
	if err := t.strangerMayNotForget(); err != nil {
		return "", err
	}
	explicitID := strings.TrimSpace(stringArg(args, "id"))
	query := strings.TrimSpace(stringArg(args, "query"))
	if explicitID == "" && query == "" {
		return "", errors.New("either id or query is required")
	}

	// ID-mode: targeted delete of one chunk. Same allow predicate
	// as searchAgentKnowledge so an LLM can't pass a mem_id it
	// found in another context and reach across into someone
	// else's memory store.
	if explicitID != "" {
		if VectorDB == nil {
			return "", errors.New("vector store unavailable")
		}
		var c EmbeddedChunk
		if !VectorDB.Get(EmbeddedChunks, explicitID, &c) {
			return fmt.Sprintf("No chunk with mem_id=%q in your accessible memory: it may have already been deleted, or the id belongs to a corpus you can't access.", explicitID), nil
		}
		// The runner's own prefix, deliberately, with no owner layer beside
		// it. A shared agent's memory is read underneath theirs and never
		// written by them, and a delete is a write: admitting the owner's
		// chunk here would let a recipient prune the agent's memory for the
		// owner and for everybody else it is shared with. It reads as "not in
		// your accessible memory", which is the truth about what they may
		// change even though they can see it.
		agentPrefix := t.agentCorpusPrefix()
		exact := t.agentCorpusSources(t.skillsActive)
		inScope := c.Source == agentPrefix || strings.HasPrefix(c.Source, agentPrefix+":") || exact[c.Source]
		// A pooled agent's findings are in the owner's copy, and the pool's
		// rules say which of them this runner may remove (memory_pool.go).
		if !inScope && t.inPool(c) {
			if why := poolRemovalRefusal(t.agent, t.memName(), c); why != "" {
				return why, nil
			}
			inScope = true
		}
		if !inScope {
			return fmt.Sprintf("No chunk with mem_id=%q in your accessible memory: it may have already been deleted, or the id belongs to a corpus you can't access.", explicitID), nil
		}
		// Only derived chunks are LLM-deletable. Curated content
		// (uploads, shared KB) is admin-managed.
		if chunkProvenance(c.Source, c.ReportID) != "derived" {
			return fmt.Sprintf("mem_id=%q points at curated content (uploaded doc / shared KB / collection), not a memory entry. memory(action=\"forget\") only deletes derived chunks. Curated content is admin-managed.", explicitID), nil
		}
		topic := strings.TrimSpace(strings.TrimPrefix(c.Section, "## "))
		// Chunks live in VectorDB (a separate, possibly relocated store), NOT
		// t.app.DB — deleting against the main DB is a silent no-op that leaves
		// the chunk searchable. Delete where the chunk actually lives.
		t.keepPoolRemoval([]EmbeddedChunk{c})
		DeleteChunksByIDs(VectorDB, []string{explicitID})
		Log("[orchestrate.memory.forget] user=%q agent=%q deleted by id=%s topic=%q",
			t.memName(), t.agent.ID, explicitID, topic)
		return fmt.Sprintf("Deleted 1 memory entry: mem_id=%s, topic=%q.", explicitID, topic), nil
	}

	// Query mode LISTS; it never deletes. It used to delete every finding above
	// the search relevance floor, and that floor is set for finding things,
	// where a loose match is fine: asked to "clear those pending edits", it
	// deleted a note about a GPU setup (0.45) and one about a trip (0.40),
	// while the edits themselves sat in a pinned note it never searched. A
	// similarity score is a guess, and a delete is not undoable.
	//
	// So it searches both places a memory can be, shows the candidates with
	// their ids, and the model deletes the ones that are actually meant, by id.
	k := 5
	if v, ok := args["k"].(float64); ok && v > 0 {
		k = int(v)
		if k > maxForgetK {
			k = maxForgetK
		}
	}
	topic := normalizeTopic(stringArg(args, "topic"))
	ctx, cancel := context.WithTimeout(context.Background(), knowledgeIngestTimeout())
	defer cancel()
	qVec := t.embedQuery(ctx, query)

	var b strings.Builder
	var offered []string
	fmt.Fprintf(&b, "Nothing has been deleted. Closest matches to %q:\n", query)

	facts := SearchMemoryFactsVec(t.memStore(), t.factsNS(), query, qVec)
	if len(facts) == 0 {
		// The fact search falls back to matching the whole query as one
		// phrase, which "pending photo edits Shazz" never is. A preview deletes
		// nothing, so a looser word match is safe here and is what finds the
		// note a person is actually describing.
		facts = factsSharingWords(ListMemoryFacts(t.memStore(), t.factsNS()), query)
	}
	if len(facts) > k {
		facts = facts[:k]
	}
	if len(facts) > 0 {
		b.WriteString("\nPinned notes:\n")
		for _, f := range facts {
			id := "fact:" + f.ID
			offered = append(offered, id)
			fmt.Fprintf(&b, "- %s  %s\n", id, knowledgeSearchExcerpt(f.Note))
		}
	}

	hits := t.searchOwnKnowledge(ctx, topic, query, qVec, k, t.skillsActive, ChunkScopeDerivedOnly)
	hits = aboveRelevanceFloor(hits)
	seen := map[string]bool{}
	var findings []string
	for _, h := range hits {
		ref := h.ReportID
		if ref == "" {
			ref = h.ID
		}
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		id := "mem:" + ref
		offered = append(offered, id)
		topicLabel := strings.TrimSpace(strings.TrimPrefix(h.Section, "## "))
		findings = append(findings, fmt.Sprintf("- %s  %s (match %.2f): %s", id, topicLabel, h.Score, knowledgeSearchExcerpt(h.Text)))
	}
	if len(findings) > 0 {
		b.WriteString("\nSaved findings:\n")
		b.WriteString(strings.Join(findings, "\n"))
		b.WriteString("\n")
	}
	if len(offered) == 0 {
		return "Nothing has been deleted, and nothing in your pinned notes or saved findings is close to that. Tell the user nothing matched rather than deleting something else.", nil
	}
	t.forgetOfferedMu.Lock()
	if t.forgetOffered == nil {
		t.forgetOffered = map[string]bool{}
	}
	for _, id := range offered {
		t.forgetOffered[id] = true
	}
	t.forgetOfferedMu.Unlock()
	b.WriteString("\nDelete only the ones that are exactly what the user asked to remove, one forget(id=...) call each. A match score measures how similar the wording is, not whether it is the same thing. If none of these is it, delete nothing and tell the user so.")
	Log("[orchestrate.memory.forget] user=%q agent=%q previewed %d candidate(s) for %q, nothing deleted",
		t.memName(), t.agent.ID, len(offered), truncateObs(query, 80))
	return b.String(), nil
}

// factsSharingWords ranks pinned notes by how many of the query's words (three
// letters or more) they contain, most first, keeping those that share at least
// two (or the only one, for a one-word query). For listing candidates only.
func factsSharingWords(all []MemoryFact, query string) []MemoryFact {
	var words []string
	for _, w := range strings.Fields(strings.ToLower(query)) {
		w = strings.Trim(w, ".,;:!?\"'()")
		if len(w) >= 3 {
			words = append(words, w)
		}
	}
	need := 2
	if len(words) < 2 {
		need = len(words)
	}
	if need == 0 {
		return nil
	}
	type scored struct {
		f MemoryFact
		n int
	}
	var ranked []scored
	for _, f := range all {
		note := strings.ToLower(f.Note)
		n := 0
		for _, w := range words {
			if strings.Contains(note, w) {
				n++
			}
		}
		if n >= need {
			ranked = append(ranked, scored{f, n})
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].n > ranked[j].n })
	out := make([]MemoryFact, len(ranked))
	for i, r := range ranked {
		out[i] = r.f
	}
	return out
}

// maxForgetK caps how many candidates one forget preview lists per kind.
// Deletion is by id only, so this bounds the size of the list, not the
// damage a loose query can do.
const maxForgetK = 10

// headingListMax bounds the section index in a fetch reply. A spec with
// hundreds of operations would otherwise spend the whole budget listing them,
// which is the problem the list exists to solve.
const headingListMax = 120

// headingList renders section headings one per line for a fetch reply.
func headingList(headings []string) string {
	var b strings.Builder
	for i, h := range headings {
		if i >= headingListMax {
			fmt.Fprintf(&b, "  ...and %d more.", len(headings)-headingListMax)
			break
		}
		fmt.Fprintf(&b, "  %s\n", h)
	}
	return strings.TrimRight(b.String(), "\n")
}

// sectionHeadings lists a document's distinct section headings in assembly
// order, with "(part N)" suffixes and the document's own title removed.
//
// The list is what makes a truncated fetch actionable: told only that a
// document is 417,000 characters, a reader has no way to ask for the part they
// need, and reading from the top will never reach it.
func sectionHeadings(chunks []EmbeddedChunk, docName string) []string {
	var out []string
	seen := map[string]bool{}
	for _, c := range chunks {
		h := stripChunkPartSuffix(strings.TrimSpace(strings.TrimPrefix(c.Section, "## ")))
		if h == "" || h == docName || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	return out
}

// chunksInSection keeps the chunks whose heading contains want, case-insensitively.
//
// A substring match rather than an exact one because the caller is quoting a
// heading it read in a search hit or a section list, and those carry summaries
// after the path ("## POST /rest/clients — Create a client"). Requiring the
// whole heading would fail on the one thing a reader is most likely to type.
func chunksInSection(chunks []EmbeddedChunk, want string) []EmbeddedChunk {
	want = strings.ToLower(strings.TrimSpace(want))
	if want == "" {
		return chunks
	}
	var out []EmbeddedChunk
	for _, c := range chunks {
		if strings.Contains(strings.ToLower(c.Section), want) {
			out = append(out, c)
		}
	}
	return out
}

// agentCorpusSources is the ONE place a collection enters an agent's readable
// set, for search and for every fetch beside it.
//
// There were three copies of this, and they had drifted into three different
// policies. The search path resolved collections as somebody (first the runner,
// now the agent's owner) and reported what it withheld; fetch_knowledge_doc
// and the mem_id lookup each admitted by id with no check at all. So a
// collection the search path deliberately left out could still be read by
// asking for a document from it directly — the narrower rule was not narrower,
// it was just first.
//
// A predicate that can disagree with the search it was written to mirror is
// worse than no predicate: it is the one somebody reads and believes.
func (t *chatTurn) agentCorpusSources(scopeSkills []SkillRecord) map[string]bool {
	exact, _ := agentCorpusSourceSet(t.memName(), t.ownerUser, agentReadsCollections(t.agent, t.agent.AttachedCollections), scopeSkills, !t.agent.KnowledgeAttachedOnly)
	return exact
}

// agentCorpusSourceSet builds it, and reports the ids it could not admit.
//
// A free function rather than a method because the search path is one too, and
// two gates that agree today are two gates that disagree the next time either
// is touched — which is precisely how the three copies this replaced came to
// hold three different policies.
//
// defaults is whether an agent with no collections of its own searches the
// deployment's (false for one that searches only what is attached to it).
func agentCorpusSourceSet(user, baseUser string, attached []string, scopeSkills []SkillRecord, defaults bool) (map[string]bool, []string) {
	// The agent's OWNER, when it has one distinct from whoever is running it.
	// A dependency travels with the agent and is scoped to it; see the long
	// note at the search path for why that reverses an earlier rule.
	corpusUser := user
	if baseUser != "" {
		corpusUser = baseUser
	}
	cdb := UserDB(CollectionsDB(), corpusUser)
	exact := make(map[string]bool, len(attached)+4)
	var withheld []string
	admit := func(ids []string) {
		for _, cid := range ids {
			if cid = strings.TrimSpace(cid); cid == "" {
				continue
			}
			// Checked, and now checking something worth checking: that the
			// OWNER can still read what their own agent names. A reference to
			// a deleted or un-shared collection is a broken agent, and one
			// that answers confidently from the rest of its corpus is the
			// failure this reports.
			if _, ok := LoadCollection(cdb, corpusUser, cid); !ok {
				withheld = append(withheld, cid)
				continue
			}
			exact[collectionSource(cid)] = true
		}
	}
	admit(attached)
	for _, sk := range scopeSkills {
		admit(sk.AttachedCollections)
	}
	// Deployment-scoped collections auto-attach when the agent curated none —
	// "empty means give me the defaults"; an explicit list means the author
	// picked on purpose and the defaults stay out.
	if defaults && len(attached) == 0 {
		for _, c := range ListCollections(nil, "") {
			if IsDeploymentScope(c) {
				exact[collectionSource(c.ID)] = true
			}
		}
		// With them, the research and debates of the person the turn is
		// for (user), not the agent's owner: theirs open for them alone,
		// and a shared agent would otherwise hand its owner's to whoever
		// ran it.
		if strings.TrimSpace(user) != "" {
			exact[collectionSource(ownreports.CollectionID(user))] = true
		}
	}
	return exact, withheld
}

// agentCorpusPrefix is the agent's own chunk namespace for this turn. The
// RUNNER's, always: capability travels with a shared agent, history does not.
func (t *chatTurn) agentCorpusPrefix() string {
	return knowledgeSource(t.memName(), t.agent.ID, "")
}

// ownerCorpusPrefix is the OWNER's copy of this agent's corpus, when this turn
// may read it, and empty otherwise.
//
// Used by the search, by fetch-by-doc_id and by delete-by-mem_id, because a
// hit the search returns has to resolve in the tool that reads it: those two
// built their predicate from the runner's prefix alone, so a doc surfaced out
// of the owner's layer came back "belongs to a corpus you can't access".
func (t *chatTurn) ownerCorpusPrefix(scope ChunkScope) string {
	if !t.readsOwnerCorpus(scope) {
		return ""
	}
	owner := t.memoryUnderlay()
	if owner == "" {
		return ""
	}
	return knowledgeSource(owner, t.agent.ID, "")
}
