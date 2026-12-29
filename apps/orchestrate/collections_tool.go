// collections — Builder-internal grouped tool for the calling user's
// Document Collections: list / get (resolve names → IDs to wire into
// agents), create / update of a collection's METADATA (name +
// description), AND corpus management — docs (list ingested documents),
// add_url (fetch + extract + ingest one URL), add_file (one file from the
// session workspace, such as a PDF a tool downloaded), remove_doc (drop one).
// add_url/remove_doc reuse the autofill/source-delete primitives against
// the global VectorDB, so Builder can pull in an authoritative source or
// prune noise without bouncing the user to the Knowledge surface (which
// remains the better path for filling from the web: the collection's plan).
//
// NOT globally registered; reaches catalogs only via
// builderAuthoringTools when the active agent IS Builder.

package orchestrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appdraft"
)

func collectionsListTool() ChatTool {
	gt := NewGroupedTool("collections",
		"Manage the user's Document Collections so you can wire them into agents (attached_collections=[...]). Actions: list, get, create (mint an empty collection), update (patch name or description, or say which of the user's agents may submit documents to it), docs (list ingested documents), add_url (ingest one URL into the corpus), add_file (ingest a file from your workspace, such as a PDF a tool saved), add_text (ingest text you have (markdown or JSON) as one titled document; same title replaces), remove_doc (drop one document). Use add_url to pull a known authoritative source (a statute's full-text page) into a collection, add_text to save material the user gave you or you drafted WITH the user's say-so, and remove_doc to prune noise; for filling a collection from the web on a topic, its plan on the Knowledge page (Run now) is the better path.")
	// Its actions are described in this code: a judge may read a call by them.
	gt.SetFrameworkWords(true)

	gt.AddAction("list", &GroupedToolAction{
		Description: "List every collection the user can attach: their own, ones colleagues shared with them, and the deployment's. Returns [{id, name, access, description, documents, chunks}] sorted by most-recently-updated; access is \"yours\", \"shared by <owner>\" or \"everyone\". Names are not unique across owners: an entry with name_also_used set shares its name with the listed others, so pick by access and id, and when the user named a collection without saying whose, ask which one. Use this when the user names a collection by display name and you need its ID to pass to attached_collections, or when surveying what corpus material exists for a new agent.",
		Caps:        []Capability{CapRead},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			if sess == nil || sess.DB == nil || sess.Username == "" {
				return "", errors.New("collections: requires authenticated session")
			}
			var cols []Collection
			for _, c := range listCollections(sess.DB, sess.Username) {
				if agentCollectionReadRefusal(sess, c) == "" {
					cols = append(cols, c)
				}
			}
			type entry struct {
				ID     string `json:"id"`
				Name   string `json:"name"`
				Access string `json:"access"`
				// NameAlsoUsed lists the other entries with this name, as
				// "<access> <id>". A model resolving "Legal" to an id reads
				// the first match; without this, the first match was
				// whichever was touched last, a colleague's as easily as the
				// user's own.
				NameAlsoUsed []string `json:"name_also_used,omitempty"`
				Description  string   `json:"description,omitempty"`
				Documents    int      `json:"documents"`
				Chunks       int      `json:"chunks"`
			}
			byName := map[string][]Collection{}
			for _, c := range cols {
				k := strings.ToLower(strings.TrimSpace(c.Name))
				byName[k] = append(byName[k], c)
			}
			// Same one-pass stats walk collectionsList uses —
			// O(M) over chunks regardless of collection count.
			type stats struct{ docs, chunks int }
			statsByID := make(map[string]*stats, len(cols))
			seenReports := make(map[string]map[string]bool, len(cols))
			for _, c := range cols {
				statsByID[c.ID] = &stats{}
				seenReports[c.ID] = map[string]bool{}
			}
			const prefix = "collection:"
			for _, ch := range ChunksWhere(VectorDB, func(x EmbeddedChunk) bool { return strings.HasPrefix(x.Source, prefix) }) {
				id := strings.TrimPrefix(ch.Source, prefix)
				s, ok := statsByID[id]
				if !ok {
					continue
				}
				s.chunks++
				if !seenReports[id][ch.ReportID] {
					seenReports[id][ch.ReportID] = true
					s.docs++
				}
			}
			out := make([]entry, 0, len(cols))
			for _, c := range cols {
				s := statsByID[c.ID]
				var also []string
				for _, o := range byName[strings.ToLower(strings.TrimSpace(c.Name))] {
					if o.ID != c.ID {
						also = append(also, collectionAccess(o, sess.Username)+" "+o.ID)
					}
				}
				out = append(out, entry{
					ID:           c.ID,
					Name:         c.Name,
					Access:       collectionAccess(c, sess.Username),
					NameAlsoUsed: also,
					Description:  c.Description,
					Documents:    s.docs,
					Chunks:       s.chunks,
				})
			}
			b, _ := json.Marshal(out)
			return string(b), nil
		},
	})

	gt.AddAction("get", &GroupedToolAction{
		Description: "Read one collection's full record by ID. Use after list when you need to confirm details (description, doc/chunk counts) before attaching to an agent.",
		Params: map[string]ToolParam{
			"id": {Type: "string", Description: "Collection ID (from collections(action=\"list\"))."},
		},
		Required: []string{"id"},
		Caps:     []Capability{CapRead},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			if sess == nil || sess.DB == nil || sess.Username == "" {
				return "", errors.New("collections: requires authenticated session")
			}
			id := strings.TrimSpace(stringArg(args, "id"))
			if id == "" {
				return "", errors.New("id is required")
			}
			c, ok := loadCollection(sess.DB, sess.Username, id)
			if !ok {
				return "", fmt.Errorf("collection %q not found", id)
			}
			if why := agentCollectionReadRefusal(sess, c); why != "" {
				return "", errors.New(why)
			}
			b, _ := json.Marshal(c)
			return string(b), nil
		},
	})

	gt.AddAction("create", &GroupedToolAction{
		Description: "Mint a new empty collection (name + description); returns its record incl. id. Use when an agent needs a standalone reference corpus not tied to a skill. The user then fills it via the Knowledge surface (upload / Auto-fill). For a skill's OWN corpus, prefer create_collection=true on skill_def instead.",
		Params: map[string]ToolParam{
			"name":                  {Type: "string", Description: "Display name."},
			"description":           {Type: "string", Description: "What the collection holds: write it as \"contains X, for Y\" naming the docs/subjects; it seeds Auto-fill's queries and is how an LLM later picks the collection to attach or search."},
			"owning_app":            {Type: "string", Description: "(Builder, optional) The app (its id) this collection is part of: its blueprint goes in the app's folder and history, and it is deleted with the app. Its documents are data and never travel."},
			"shared_with_app_users": {Type: "boolean", Description: "(Builder, an app's collection) true: the app's users may search it."},
		},
		Required: []string{"name"},
		Caps:     []Capability{CapWrite},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			if sess == nil || sess.DB == nil || sess.Username == "" {
				return "", errors.New("collections: requires authenticated session")
			}
			name := strings.TrimSpace(stringArg(args, "name"))
			if name == "" {
				return "", errors.New("name is required for action=create")
			}
			if why := duplicateCollectionName(sess.DB, sess.Username, name, ""); why != "" {
				return "", errors.New(why)
			}
			c := Collection{
				ID:          UUIDv4(),
				Owner:       sess.Username,
				Name:        name,
				Description: strings.TrimSpace(stringArg(args, "description")),
				Created:     time.Now(),
			}
			if app := slugify(stringArg(args, "owning_app")); app != "" {
				if appEditOf(sess) == "" {
					return "", errors.New("only Builder makes a collection part of an app")
				}
				if _, ok := LoadAppSpec(sess.Username, app); !ok {
					if _, isDraft := appdraft.Load(sess.Username, app, sess.Username); !isDraft {
						return "", fmt.Errorf("there is no app %q of yours", app)
					}
				}
				if err := appPartDraftRefusal(sess.Username, app, appEditOf(sess), "collection"); err != nil {
					return "", err
				}
				c.OwningApp = app
				c.SharedWithAppUsers = boolArg(args, "shared_with_app_users")
			} else if boolArg(args, "shared_with_app_users") {
				return "", errors.New("shared_with_app_users opens an app's collection to the app's users: pass owning_app too")
			}
			SaveCollectionBy(sess.DB, c, appEditOf(sess))
			Log("[orchestrate.collections] user=%q created collection %q (id=%s) via collections tool", sess.Username, name, c.ID)
			b, _ := json.Marshal(c)
			return string(b), nil
		},
	})

	gt.AddAction("update", &GroupedToolAction{
		Description: "Patch an existing collection's name or description by ID, or say which of the user's agents may submit documents to it: only the fields you pass change. Use to refine a collection's description so it reads as a model-facing selection cue (\"contains X, for Y\" naming the docs/subjects). Does NOT touch the collection's documents, that stays on the Knowledge surface.",
		Params: map[string]ToolParam{
			"id":                    {Type: "string", Description: "Collection ID (from collections(action=\"list\"))."},
			"name":                  {Type: "string", Description: "(optional) New display name."},
			"description":           {Type: "string", Description: "(optional) New description: \"contains X, for Y\" naming the docs/subjects it holds."},
			"submitter":             {Type: "string", Description: "(optional) One of the user's own agents, by name or id, that may add documents to this collection (it cannot remove any). Set how with trust."},
			"trust":                 {Type: "string", Description: "(with submitter) \"checked\": every document it adds goes through the collection check first; \"always\": added as sent, for a process the user trusts, such as one fetching the latest guide; \"remove\": it may no longer submit. Default checked."},
			"shared_with_app_users": {Type: "boolean", Description: "(Builder, an app's collection) true: the app's users may search it."},
		},
		Required: []string{"id"},
		Caps:     []Capability{CapWrite},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			if sess == nil || sess.DB == nil || sess.Username == "" {
				return "", errors.New("collections: requires authenticated session")
			}
			id := strings.TrimSpace(stringArg(args, "id"))
			if id == "" {
				return "", errors.New("id is required for action=update")
			}
			c, ok := loadCollection(sess.DB, sess.Username, id)
			if !ok {
				return "", fmt.Errorf("collection %q not found", id)
			}
			if why := agentCollectionRefusal(sess, c); why != "" {
				return "", errors.New(why)
			}
			if why := collectionWriteRefusal(c, sess.Username, "", http.MethodPost, UserIsAdmin(sess.Username)); why != "" {
				return "", errors.New(why)
			}
			// What an app's collection is (its name, what it holds, who adds to
			// it) is the app's blueprint: Builder changes it with the app.
			if c.OwningApp != "" && appEditOf(sess) == "" {
				return "", fmt.Errorf("collection %q is part of the app %q: its name, description and submitters change with Builder, as the app does", c.Name, c.OwningApp)
			}
			var changed []string
			if _, has := args["name"]; has {
				if s := strings.TrimSpace(stringArg(args, "name")); s != "" {
					if why := duplicateCollectionName(sess.DB, c.Owner, s, c.ID); why != "" {
						return "", errors.New(why)
					}
					c.Name = s
					changed = append(changed, "name")
				}
			}
			if _, has := args["description"]; has {
				c.Description = strings.TrimSpace(stringArg(args, "description"))
				changed = append(changed, "description")
			}
			if _, has := args["submitter"]; has {
				who, err := collectionSubmitterFor(sess, stringArg(args, "submitter"))
				if err != nil {
					return "", err
				}
				if who != "" {
					if c.Submitters == nil {
						c.Submitters = map[string]string{}
					}
					if strings.EqualFold(strings.TrimSpace(stringArg(args, "trust")), "remove") {
						delete(c.Submitters, who)
					} else {
						c.Submitters[who] = normalTrust(stringArg(args, "trust"))
					}
					if c.CuratorAgent == who {
						c.CuratorAgent = ""
					}
					changed = append(changed, "submitters")
				}
			}
			if _, has := args["shared_with_app_users"]; has {
				if c.OwningApp == "" {
					return "", errors.New("shared_with_app_users is for an app's collection; to share one of the user's own, its owner uses Share on the Knowledge page")
				}
				c.SharedWithAppUsers = boolArg(args, "shared_with_app_users")
				changed = append(changed, "shared_with_app_users")
			}
			if len(changed) == 0 {
				return "", errors.New("nothing to update: pass name, description, a submitter, or shared_with_app_users")
			}
			if err := appPartDraftRefusal(c.Owner, c.OwningApp, appEditOf(sess), "collection"); err != nil {
				return "", err
			}
			SaveCollectionBy(sess.DB, c, appEditOf(sess))
			Log("[orchestrate.collections] user=%q updated collection %q (id=%s): %s", sess.Username, c.Name, c.ID, strings.Join(changed, ", "))
			b, _ := json.Marshal(c)
			return string(b), nil
		},
	})

	gt.AddAction("docs", &GroupedToolAction{
		Description: "List the documents ingested into a collection: what's actually in its corpus. Returns [{doc_id, name, chunks}]. Use to audit a collection or to find the doc_id of something to drop via remove_doc.",
		Params: map[string]ToolParam{
			"id": {Type: "string", Description: "Collection ID (from collections(action=\"list\"))."},
		},
		Required: []string{"id"},
		Caps:     []Capability{CapRead},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			if sess == nil || sess.DB == nil || sess.Username == "" {
				return "", errors.New("collections: requires authenticated session")
			}
			id := strings.TrimSpace(stringArg(args, "id"))
			if id == "" {
				return "", errors.New("id is required for action=docs")
			}
			if c, ok := loadCollection(sess.DB, sess.Username, id); !ok {
				return "", fmt.Errorf("collection %q not found", id)
			} else if why := agentCollectionReadRefusal(sess, c); why != "" {
				return "", errors.New(why)
			}
			source := collectionSource(id)
			type group struct {
				name   string
				chunks int
			}
			groups := map[string]*group{}
			for _, ch := range ChunksWhere(VectorDB, func(x EmbeddedChunk) bool { return x.Source == source }) {
				g, ok := groups[ch.ReportID]
				if !ok {
					g = &group{}
					groups[ch.ReportID] = g
				}
				g.chunks++
				if ch.Title != "" {
					g.name = ch.Title
				} else if ch.Section != "" && (g.name == "" || len(ch.Section) < len(g.name)) {
					g.name = ch.Section
				}
			}
			type docOut struct {
				DocID  string `json:"doc_id"`
				Name   string `json:"name"`
				Chunks int    `json:"chunks"`
			}
			out := make([]docOut, 0, len(groups))
			for rid, g := range groups {
				out = append(out, docOut{DocID: rid, Name: g.name, Chunks: g.chunks})
			}
			b, _ := json.Marshal(out)
			return string(b), nil
		},
	})

	gt.AddAction("remove_doc", &GroupedToolAction{
		Description: "Remove ONE document from a collection by its doc_id (from collections(action=\"docs\")). Deletes that document's chunks permanently. Use to prune noise from a corpus.",
		Params: map[string]ToolParam{
			"id":     {Type: "string", Description: "Collection ID."},
			"doc_id": {Type: "string", Description: "Document ID to remove (from collections(action=\"docs\"))."},
		},
		Required: []string{"id", "doc_id"},
		Caps:     []Capability{CapWrite},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			if sess == nil || sess.DB == nil || sess.Username == "" {
				return "", errors.New("collections: requires authenticated session")
			}
			id := strings.TrimSpace(stringArg(args, "id"))
			docID := strings.TrimSpace(stringArg(args, "doc_id"))
			if id == "" || docID == "" {
				return "", errors.New("id and doc_id are required for action=remove_doc")
			}
			c, ok := loadCollection(sess.DB, sess.Username, id)
			if !ok {
				return "", fmt.Errorf("collection %q not found", id)
			}
			if why := agentCollectionRefusal(sess, c); why != "" {
				return "", errors.New(why)
			}
			// Removing a document is curation: the owner's (or, for the
			// deployment's own collection, an administrator's).
			if why := collectionWriteRefusal(c, sess.Username, "remove_doc", http.MethodPost, UserIsAdmin(sess.Username)); why != "" {
				return "", errors.New(why)
			}
			source := collectionSource(id)
			title := docID
			for _, ch := range ChunksWhere(VectorDB, func(x EmbeddedChunk) bool { return x.ReportID == docID && x.Source == source }) {
				if t := strings.TrimSpace(ch.Title); t != "" {
					title = t
					break
				}
			}
			removed := DeleteChunksWhere(VectorDB, func(x EmbeddedChunk) bool {
				return x.ReportID == docID && x.Source == source
			})
			if removed == 0 {
				return fmt.Sprintf("No document %q found in that collection (already removed?).", docID), nil
			}
			// What it had replaced is the current version again.
			forgetSuccessorIn(VectorDB, c, docID)
			Log("[orchestrate.collections] user=%q removed doc %q from collection %q (%d chunks)", sess.Username, docID, id, removed)
			noteAgentDocChange(c, sess, fmt.Sprintf("Removed %q.", title))
			return fmt.Sprintf("Removed document %q (%d chunks).", docID, removed), nil
		},
	})

	gt.AddAction("add_text", &GroupedToolAction{
		Description: "Ingest text as ONE titled document in a collection, markdown (or plain prose) as written, or a JSON object/array, which is flattened to sections and path: value lines. Pasting again under the same title REPLACES that document, so a runbook or note can be kept current. A curated write: do it when the user asks or agrees, not on your own initiative.",
		Params: map[string]ToolParam{
			"id":    {Type: "string", Description: "Collection ID."},
			"title": {Type: "string", Description: "Document title: the handle a later add_text with the same title replaces."},
			"text":  {Type: "string", Description: "The document: markdown, plain text, or a JSON object/array."},
		},
		Required: []string{"id", "title", "text"},
		Caps:     []Capability{CapWrite},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			if sess == nil || sess.DB == nil || sess.Username == "" {
				return "", errors.New("collections: requires authenticated session")
			}
			id := strings.TrimSpace(stringArg(args, "id"))
			if id == "" {
				return "", errors.New("id is required for action=add_text")
			}
			c, ok := loadCollection(sess.DB, sess.Username, id)
			if !ok {
				return "", fmt.Errorf("collection %q not found", id)
			}
			if why := agentCollectionRefusal(sess, c); why != "" {
				return "", errors.New(why)
			}
			if why := collectionWriteRefusal(c, sess.Username, "paste", http.MethodPost, UserIsAdmin(sess.Username)); why != "" {
				return "", errors.New(why)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			res, err := pasteIntoCollection(ctx, VectorDB, c, stringArg(args, "title"), stringArg(args, "text"), agentDocBy(c))
			if err != nil {
				return "", err
			}
			saveCollection(sess.DB, c)
			Log("[orchestrate.collections] user=%q add_text %q (%s) into collection %q (%d chunks, replaced=%v)", sess.Username, res.Name, res.Format, c.ID, res.Chunks, res.Replaced)
			noteAgentDocChange(c, sess, docChangeLine(res.Replaced, res.Name))
			if res.Replaced {
				return fmt.Sprintf("Replaced document %q (%s, %d chunks) in the collection; doc_id %s. The version it replaced is kept as its older version.", res.Name, res.Format, res.Chunks, res.ID), nil
			}
			return fmt.Sprintf("Added document %q (%s, %d chunks) in the collection; doc_id %s.", res.Name, res.Format, res.Chunks, res.ID), nil
		},
	})

	gt.AddAction("add_url", &GroupedToolAction{
		Description: "Ingest ONE specific URL into a collection: fetches the page, extracts its text, and adds it to the corpus. Use to pull in a known authoritative source (a statute's full-text page, an official doc). JS-heavy pages extract poorly; prefer direct text / PDF / clean HTML URLs. No-op if the URL is already ingested.",
		Params: map[string]ToolParam{
			"id":  {Type: "string", Description: "Collection ID."},
			"url": {Type: "string", Description: "The URL to fetch and ingest."},
		},
		Required: []string{"id", "url"},
		Caps:     []Capability{CapWrite, CapNetwork},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			return addURLToCollection(args, sess, nil)
		},
	})

	gt.AddAction("add_file", &GroupedToolAction{
		Description: "Ingest ONE file from your workspace into a collection (a PDF, DOCX, HTML, markdown or text file a tool saved there): extracts its text and adds it as one document, a PDF with its page numbers for citation. Adding a file under the same title again REPLACES that document, so a report downloaded on a schedule stays current. Use this, not add_text, for a file you have: the document never passes through your reply.",
		Params: map[string]ToolParam{
			"id":    {Type: "string", Description: "Collection ID."},
			"path":  {Type: "string", Description: "The file's path in your workspace, relative (as the tool that saved it reported it)."},
			"title": {Type: "string", Description: "(optional) Document title, and the handle a later add_file with the same title replaces. Defaults to the file name."},
		},
		Required: []string{"id", "path"},
		Caps:     []Capability{CapWrite},
		Handler: func(args map[string]any, sess *ToolSession) (string, error) {
			if sess == nil || sess.DB == nil || sess.Username == "" {
				return "", errors.New("collections: requires authenticated session")
			}
			id := strings.TrimSpace(stringArg(args, "id"))
			if id == "" {
				return "", errors.New("id is required for action=add_file")
			}
			c, ok := loadCollection(sess.DB, sess.Username, id)
			if !ok {
				return "", fmt.Errorf("collection %q not found", id)
			}
			if why := agentCollectionRefusal(sess, c); why != "" {
				return "", errors.New(why)
			}
			if why := collectionWriteRefusal(c, sess.Username, "upload", http.MethodPost, UserIsAdmin(sess.Username)); why != "" {
				return "", errors.New(why)
			}
			// Workspace-relative only, by the same reader an upload tool uses:
			// no absolute path, no "..", no link out of the workspace.
			src, err := ResolveUploadSource(sess, stringArg(args, "path"))
			if err != nil {
				return "", err
			}
			title := strings.TrimSpace(stringArg(args, "title"))
			if title == "" {
				title = src.Name
			}
			ctx, cancel := context.WithTimeout(context.Background(), knowledgeIngestTimeout())
			defer cancel()
			res, err := addFileToCollection(ctx, VectorDB, c, title, src, nil, agentDocBy(c))
			if err != nil {
				return "", err
			}
			saveCollection(sess.DB, c)
			Log("[orchestrate.collections] user=%q add_file %q as %q into collection %q (%d chars, %d chunks, replaced=%v)", sess.Username, src.Name, res.Name, c.ID, res.Chars, res.Chunks, res.Replaced)
			noteAgentDocChange(c, sess, docChangeLine(res.Replaced, res.Name))
			if res.Replaced {
				return fmt.Sprintf("Replaced document %q (%d chunks) in the collection; doc_id %s. The version it replaced is kept as its older version.", res.Name, res.Chunks, res.ID), nil
			}
			return fmt.Sprintf("Added document %q (%d chunks) in the collection; doc_id %s.", res.Name, res.Chunks, res.ID), nil
		},
	})

	return gt
}

// fileResult is what add_file reports back.
// pageCheck is the collection check as add_url runs it (collection_vet.go):
// given the page it fetched, a line to add to the result, whether the page
// goes in, and the document it replaces when it is a newer version. nil is no
// check: Builder's adds at the user's word, and an always-allowed submitter's.
type pageCheck func(ctx context.Context, c Collection, cand vetCandidate) (note string, add bool, replaces string)

// addURLToCollection is add_url: fetch one page and ingest it, after check
// when there is one.
func addURLToCollection(args map[string]any, sess *ToolSession, check pageCheck) (string, error) {
	msg, _, _, err := addURLToCollectionDoc(args, sess, check)
	return msg, err
}

// addURLToCollectionDoc is addURLToCollection, also saying the document it
// added ("" when none) and the one the check found it replaces.
func addURLToCollectionDoc(args map[string]any, sess *ToolSession, check pageCheck) (msg, doc, replaces string, err error) {
	if sess == nil || sess.DB == nil || sess.Username == "" {
		return "", "", "", errors.New("collections: requires authenticated session")
	}
	id := strings.TrimSpace(stringArg(args, "id"))
	url := strings.TrimSpace(stringArg(args, "url"))
	if id == "" || url == "" {
		return "", "", "", errors.New("id and url are required for action=add_url")
	}
	c, ok := loadCollection(sess.DB, sess.Username, id)
	if !ok {
		return "", "", "", fmt.Errorf("collection %q not found", id)
	}
	if why := agentCollectionRefusal(sess, c); why != "" {
		return "", "", "", errors.New(why)
	}
	if why := collectionWriteRefusal(c, sess.Username, "autofill", http.MethodPost, UserIsAdmin(sess.Username)); why != "" {
		return "", "", "", errors.New(why)
	}
	norm := normalizeIngestURL(url)
	for _, u := range c.IngestedURLs {
		if normalizeIngestURL(u) == norm {
			return fmt.Sprintf("Already ingested: %s (nothing to do).", url), "", "", nil
		}
	}
	// Browser fetch can run 5–20s; give the headless fallback
	// room beyond the static-fetch budget.
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	name, text, _, _, gerr := ingestFetch(ctx, url)
	if gerr != nil {
		return "", "", "", gerr
	}
	checked := ""
	if check != nil {
		vctx, vcancel := context.WithTimeout(context.Background(), vetTimeout)
		note, add, rep := check(vctx, c, vetCandidate{URL: url, Title: name, Text: text})
		vcancel()
		if !add {
			return note, "", "", nil
		}
		checked = strings.TrimRight(" "+note, " ")
		replaces = rep
	}
	reportID := fmt.Sprintf("manual-%s-%d", c.ID, time.Now().UnixNano())
	IngestDocument(ctx, VectorDB, collectionSource(c.ID), reportID, name, "## "+name+"\n\n"+text)
	chunks := countReportChunks(VectorDB, reportID)
	c.IngestedURLs = append(c.IngestedURLs, url)
	saveCollection(sess.DB, c)
	Log("[orchestrate.collections] user=%q ingested %q into collection %q (%d chunks)", sess.Username, url, c.ID, chunks)
	noteAgentDocChange(c, sess, fmt.Sprintf("Added %q from %s.", name, url))
	return fmt.Sprintf("Ingested %q (%d chunks) into the collection; doc_id %s.", name, chunks, reportID) + checked, reportID, replaces, nil
}

type fileResult struct {
	ID       string
	Name     string
	Chars    int
	Chunks   int
	Replaced bool
	// Refused is why the check kept it out, when it did: nothing was added.
	Refused string
}

// addFileMinChars is the least extracted text worth a document, the same floor
// a document uploaded on the page has.
const addFileMinChars = 200

// addFileToCollection extracts src and ingests it as one document of c titled
// title. The id comes from the title, so adding under the same title again
// replaces the document rather than piling up copies of a report fetched every
// day. A PDF goes in paged, as an upload to an agent does: pdftotext marks
// pages with form feeds, and each chunk keeps the "page N" a citation names.
// A file with no extension is still read as a PDF when its bytes say it is
// one, since a tool saves what a server sent under whatever name it was given.
// check, when given, is put the file's text before anything is stored: a
// checked submitter's file goes through the collection check like a page.
func addFileToCollection(ctx context.Context, db Database, c Collection, title string, src UploadSource, check func(text string) (note string, add bool), by ...string) (fileResult, error) {
	mime := ""
	if http.DetectContentType(src.Data) == "application/pdf" {
		mime = "application/pdf"
	}
	text, err := ExtractDocument(ctx, DocumentAttachment{Name: src.Name, MimeType: mime, Data: src.Data})
	if err != nil {
		return fileResult{}, fmt.Errorf("could not read %q: %w", src.Name, err)
	}
	text = strings.TrimSpace(text)
	if len(text) < addFileMinChars {
		return fileResult{}, fmt.Errorf("%q has only %d characters of text (the least is %d): a scanned PDF or an image has no text to index", src.Name, len(text), addFileMinChars)
	}
	if check != nil {
		if note, add := check(text); !add {
			return fileResult{Name: title, Refused: note}, nil
		}
	}
	reportID := docReportPrefix("file", by) + c.ID + "-" + slugForReportID(title)
	replaced := keepPriorVersion(db, c, reportID)
	doc := "## " + title + "\n\n" + text
	if isPDFUpload(mime, src.Name) {
		IngestPagedReport(ctx, db, collectionSource(c.ID), reportID, doc)
	} else {
		IngestDocument(ctx, db, collectionSource(c.ID), reportID, title, doc)
	}
	return fileResult{ID: reportID, Name: title, Chars: len(text), Chunks: countReportChunks(db, reportID), Replaced: replaced}, nil
}

// collectionSubmitterFor resolves the agent named to submit to a collection,
// to the id the grant matches on (submittableCollectionsFor). It must be one
// of the user's own agents: a submitter writes to their corpus on their runs,
// and an agent shared with them is somebody else's. A name more than one
// agent answers to is refused rather than guessed at; "" names nobody.
func collectionSubmitterFor(sess *ToolSession, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	a, ok, err := resolveAgentRef(sess.DB, sess.Username, name)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("no agent of yours is called %q: name the submitter by its id or exact name (agents action=list)", name)
	}
	if a.Owner != "" && a.Owner != seedOwner && a.Owner != sess.Username {
		return "", fmt.Errorf("%q is %s's agent, shared with you: a collection's submitter must be one of your own agents", chFirst(a.Name, a.ID), a.Owner)
	}
	return a.ID, nil
}
