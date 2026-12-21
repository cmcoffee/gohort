// Scribe data model + HTML rendering.
//
// A Guide is a living document: an ordered list of Sections, each authored as
// markdown but RENDERED to a styled HTML document (table of contents + sections)
// for the viewer and for export. Markdown is the storage format (natural for the
// LLM to produce + cheap to diff/export); HTML is the presentation.
package scribe

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/docs"
	"github.com/cmcoffee/gohort/core/peershare"
	"github.com/cmcoffee/gohort/core/textutil"
)

const guidesTable = "guides"

// Section is one page of a guide. Markdown is the authored body; Order positions
// it in the document.
type Section struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Markdown string `json:"markdown"`
	Order    int    `json:"order"`
}

// Scribe keeps one kind of document: a guide, which is sections under a title.
// KindArticle is what a single-body article was stored under before that (the
// shape TechWriter kept). Nothing writes it now: a stored article becomes a
// guide as it is read (upgradeLegacyArticle), and the next save keeps it so.
// Two kinds meant every feature written twice or refusing one of them, and a
// guide-only action pressed on an article failed in front of the user.
const (
	KindGuide   = ""
	KindArticle = "article"
)

// Guide is the living document: sections under a title. The type keeps its
// name because every stored record and revision carries it.
type Guide struct {
	ID       string    `json:"id"`
	Kind     string    `json:"kind,omitempty"`
	Title    string    `json:"title"`
	Subtitle string    `json:"subtitle,omitempty"`
	Sections []Section `json:"sections"`
	// ImageURL is the document's optional header image: a remote URL or a
	// data URL, either of which renders without further work. Shown under the
	// title in the viewer and in exports.
	ImageURL string `json:"image_url,omitempty"`
	// HeaderLogo and HeaderFrom are pictures of the owner's own that go with a
	// generated header (header_image.go), each the URL its upload returned: a
	// logo placed on it exactly as uploaded, and a picture an editing backend
	// works from.
	HeaderLogo string `json:"header_logo,omitempty"`
	HeaderFrom string `json:"header_from,omitempty"`
	// Collections are knowledge-collection IDs attached to this guide. The Guide
	// Author searches them (search_knowledge tool) to ground sections in the
	// user's own curated knowledge, alongside web research.
	Collections []string `json:"collections,omitempty"`
	// References are cross-app reference-source selections ({kind, item_id})
	// attached to this guide via the Sources picker — servitor Systems, connected
	// document sources (Confluence), etc. The Guide Author pulls them
	// (pull_reference) to build the guide from internal knowledge; list_reference_
	// sources flags which are attached so it knows the user's chosen scope.
	References []ReferenceSelection `json:"references,omitempty"`
	// Owner is the username that created + owns this guide (stamped on create).
	// Shared publishes it to every authenticated user; ShareMode sets what they may
	// do: "view" (default — read + export only) or "edit" (any signed-in user may
	// also edit sections / co-author). Either way, only the owner (or an admin) can
	// change sharing, delete the guide, or manage its knowledge/sources. When Shared
	// is set the guide is ALSO listed in the app-wide sharedGuidesIndex so any
	// request can resolve it in the owner's store. See resolveGuide.
	Owner     string `json:"owner,omitempty"`
	Shared    bool   `json:"shared,omitempty"`
	ShareMode string `json:"share_mode,omitempty"` // "" | "view" | "edit"
	// AllowedUsers are the people and teams ("group:<id>") the owner shares
	// it with by name, and Editors those of them who may also edit. Everyone
	// stays Shared/ShareMode above, so a guide shared before this reads as it
	// did; the share picker shows it as one more choice (ShareEveryone). The
	// owner's rights are the same either way. See guideShareOf.
	AllowedUsers []string `json:"allowed_users,omitempty"`
	Editors      []string `json:"editors,omitempty"`
	// Private locks the Guide Author to NO internet access on this guide: its
	// turns run ForcePrivate (network tools stripped, worker-tier routing) and the
	// web-research tool is withheld, so answers/edits are grounded only in the
	// guide's own attached knowledge — nothing reaches the open web.
	Private bool `json:"private,omitempty"`
	// Published records where this guide has been published OUT to an external
	// system (a Confluence page, a webhook), one entry per destination. It is
	// what makes the second publish an UPDATE of the same page rather than a
	// duplicate, and what the Publish dialog reads to offer that. Written by the
	// publisher tools; see apps/publish.
	Published []docs.PublishRecord `json:"published,omitempty"`
	Created   string               `json:"created"`
	Updated   string               `json:"updated"`

	// KeepPublished updates every place in Published each time the Guide
	// Curator changes the guide (keep_published.go).
	KeepPublished bool `json:"keep_published,omitempty"`
	// CurateOnReport curates a finding reported for this guide shortly after
	// it arrives, rather than when enough have piled up or on the interval:
	// for a guide agents keep up to date with nobody reviewing first
	// (curateSoon).
	CurateOnReport bool `json:"curate_on_report,omitempty"`
	// Brief is the owner's writing brief for this guide: what it is for and
	// how it is written, followed by everything that writes it (brief.go).
	Brief string `json:"brief,omitempty"`
	// DistillFrom is the guides among References set to Distill rather than
	// Consult in the Sources picker: each Curator pass that changes one has
	// the sections it changed distilled into this guide (follow.go). Kept
	// here rather than on the shared ReferenceSelection because distilling is
	// this app's idea, not every Sources picker's.
	DistillFrom []string `json:"distill_from,omitempty"`
	// Parent is the document this one is a page of, or empty for a document
	// at the top of the library: a document with pages is a wiki, and its top
	// document the front page (wiki.go). Same owner, no loops, at most
	// wikiMaxDepth levels; set in Settings > Part of.
	Parent string `json:"parent,omitempty"`

	// privateByWiki is set as the document is read when a document it is a
	// page of is Private: the stricter of the two wins (isPrivate). Not
	// stored, so a wiki made public again frees its pages at once.
	privateByWiki bool
}

// isPrivate reports whether the document runs with no internet: its own
// switch, or a wiki it is a page of. Every place that enforces privacy asks
// this, never Private alone.
func (g Guide) isPrivate() bool { return g.Private || g.privateByWiki }

// upgradeLegacyArticle turns a stored article (one body under a title) into a
// guide whose sections are its ## parts. Applied wherever a guide or a
// revision is read, so no reader ever sees the old shape.
func (g *Guide) upgradeLegacyArticle() {
	if g.Kind != KindArticle {
		return
	}
	g.Kind = KindGuide
	md := ""
	if secs := g.sorted(); len(secs) > 0 {
		md = secs[0].Markdown
	}
	g.Sections = sectionsFromMarkdown(md, nil)
}

// guideMarkdown is the guide's body as one markdown document, each section
// under its own ## heading: what the viewer's Edit toggle opens. The inverse of
// sectionsFromMarkdown, so a guide edited as one page saves back as sections.
func guideMarkdown(g Guide) string {
	var parts []string
	for _, s := range g.sorted() {
		parts = append(parts, "## "+strings.TrimSpace(s.Title)+"\n\n"+strings.TrimSpace(s.Markdown))
	}
	return strings.Join(parts, "\n\n")
}

// h2Line matches a level-two markdown heading, the line that starts a section.
var h2Line = regexp.MustCompile(`^##\s+(.+?)\s*#*\s*$`)

// sectionsFromMarkdown splits markdown at its ## headings into sections. Text
// before the first heading becomes a section called "Overview" ("Introduction"
// when the document already has an Overview), so every section has a title the
// tools can name. A ## inside a fenced code block is content, not a heading. A
// section whose title matches one in prev keeps that section's ID, so a page
// edited as a whole still reads to History as the same sections, changed.
func sectionsFromMarkdown(md string, prev []Section) []Section {
	type part struct {
		title string
		body  []string
	}
	var parts []part
	var lead []string
	fence := ""
	for _, line := range strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if fence == "" && (strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~")) {
			fence = t[:3]
		} else if fence != "" && strings.HasPrefix(t, fence) {
			fence = ""
		} else if fence == "" {
			if m := h2Line.FindStringSubmatch(line); m != nil {
				parts = append(parts, part{title: strings.TrimSpace(m[1])})
				continue
			}
		}
		if len(parts) == 0 {
			lead = append(lead, line)
		} else {
			parts[len(parts)-1].body = append(parts[len(parts)-1].body, line)
		}
	}
	if intro := strings.TrimSpace(strings.Join(lead, "\n")); intro != "" {
		name := "Overview"
		for _, p := range parts {
			if strings.EqualFold(p.title, name) {
				name = "Introduction"
				break
			}
		}
		parts = append([]part{{title: name, body: lead}}, parts...)
	}
	used := map[string]bool{}
	out := make([]Section, 0, len(parts))
	for i, p := range parts {
		id := ""
		for _, s := range prev {
			if !used[s.ID] && strings.EqualFold(strings.TrimSpace(s.Title), p.title) {
				id = s.ID
				used[id] = true
				break
			}
		}
		if id == "" {
			id = newID()
		}
		out = append(out, Section{ID: id, Title: p.title,
			Markdown: strings.TrimSpace(strings.Join(p.body, "\n")), Order: i + 1})
	}
	return out
}

// newDocument builds an unsaved guide for owner from a title and a markdown
// body, split into sections at its ## headings. private is for what arrives
// from elsewhere (an imported page, a write-up another app saved): typically
// internal, so it starts with no internet access until the owner opens it up.
func newDocument(owner, title, md string, private bool) Guide {
	return Guide{
		ID:       newID(),
		Title:    firstNonEmpty(strings.TrimSpace(title), "Untitled guide"),
		Owner:    owner,
		Private:  private,
		Sections: sectionsFromMarkdown(md, nil),
	}
}

// ShareModeEdit is the ShareMode value that lets any authenticated user edit a
// shared guide (vs the default view-only share).
const ShareModeEdit = "edit"

// sharedForEdit reports whether this guide is shared with everyone for EDIT —
// any authenticated user may change its content, not just view it.
func (g Guide) sharedForEdit() bool { return g.Shared && g.ShareMode == ShareModeEdit }

// sharedWith reports whether the guide reaches user as someone it is shared
// with: everyone, or by name or team. owner is the resolved owner.
func (g Guide) sharedWith(owner, user string) bool {
	return g.Shared || SharedWithUser(g.AllowedUsers, owner, user)
}

// editableBy reports whether user may change the guide's content as someone
// it is shared with: it is shared with everyone for edit, or with them (by
// name or team) as an editor. The owner's rights are CanManageShared's.
func (g Guide) editableBy(owner, user string) bool {
	return g.sharedForEdit() || (SharedWithUser(g.AllowedUsers, owner, user) && SharedWithUser(g.Editors, owner, user))
}

// sharedGuidesIndex lives in the app-wide store (T.DB, NOT a per-user UserDB) and
// maps a shared guide ID -> its owner username. Presence IS the shared flag.
const sharedGuidesIndex = "shared_guides"

// namedSharedGuides indexes guides shared with named people or teams:
// recipient -> (owner, guide id). Derived from Guide.AllowedUsers and checked
// against it on every read.
const namedSharedGuides = "named_shared_guides"

// indexGuideShares makes both indexes follow the guide's sharing: the
// everyone index its Shared flag, the named one its AllowedUsers. A deleted
// guide passes shared false and no users.
func indexGuideShares(appDB Database, owner, id string, shared bool, users []string) {
	SetSharedOwner(appDB, sharedGuidesIndex, id, owner, shared)
	peershare.SetRecipients(appDB, namedSharedGuides, owner, id, users)
}

// guidesSharedWith is every guide someone else shares with user, id to
// owner: with everyone, or with them by name or through a team.
func guidesSharedWith(appDB Database, user string) map[string]string {
	out := map[string]string{}
	for id, owner := range ListSharedOwners(appDB, sharedGuidesIndex) {
		if owner != user {
			out[id] = owner
		}
	}
	for _, ref := range SharedRefsFor(appDB, namedSharedGuides, user) {
		if ref.Owner != user {
			out[ref.ID] = ref.Owner
		}
	}
	return out
}

// resolveGuide finds a guide for a request: the requester's OWN store first, else
// via the shared index (the owner's store). Returns the guide, its owner, the
// OWNER'S UserDB (use for every content op — sections, revisions, the research
// collection — so a shared guide lives in ONE place regardless of who opened it),
// and whether it was found. For a guide the user owns, owner == reqUser and
// ownerUDB == reqUDB, so non-shared flows are unchanged. appDB is the app store
// (T.DB); reqUDB is the requesting user's UserDB.
func resolveGuide(appDB, reqUDB Database, reqUser, id string) (Guide, string, Database, bool) {
	if g, ok := loadGuide(reqUDB, id); ok {
		owner := g.Owner
		if owner == "" {
			owner = reqUser // legacy guide without an owner stamp: the holder owns it
		}
		return g, owner, reqUDB, true
	}
	if owner, ok := LookupSharedOwner(appDB, sharedGuidesIndex, id); ok {
		if oudb := UserDB(appDB, owner); oudb != nil {
			if g, ok := loadGuide(oudb, id); ok {
				return g, owner, oudb, true
			}
		}
	}
	// Shared with them by name or team: the index finds the owner, and the
	// guide's own list decides, so a share taken back is gone on this read.
	for _, ref := range SharedRefsFor(appDB, namedSharedGuides, reqUser) {
		if ref.ID != id {
			continue
		}
		if oudb := UserDB(appDB, ref.Owner); oudb != nil {
			if g, ok := loadGuide(oudb, id); ok && SharedWithUser(g.AllowedUsers, ref.Owner, reqUser) {
				return g, ref.Owner, oudb, true
			}
		}
	}
	// A page of a wiki shared with them: they may open what its wiki lets
	// them (wikiAccess). Pages are not in the share indexes, so this looks in
	// the store of each owner sharing something with them.
	for owner := range distinctOwners(guidesSharedWith(appDB, reqUser)) {
		oudb := UserDB(appDB, owner)
		if g, ok := loadGuide(oudb, id); ok && g.Parent != "" {
			if read, _ := wikiAccess(oudb, g, owner, reqUser); read {
				return g, owner, oudb, true
			}
		}
	}
	return Guide{}, "", nil, false
}

// distinctOwners is the owners among a shared-with map's values.
func distinctOwners(shared map[string]string) map[string]bool {
	out := map[string]bool{}
	for _, owner := range shared {
		out[owner] = true
	}
	return out
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// sorted returns the guide's sections in display order.
func (g Guide) sorted() []Section {
	s := append([]Section(nil), g.Sections...)
	sort.SliceStable(s, func(i, j int) bool { return s[i].Order < s[j].Order })
	return s
}

// nextOrder returns an Order value that appends after the last section.
func (g Guide) nextOrder() int {
	max := 0
	for _, s := range g.Sections {
		if s.Order > max {
			max = s.Order
		}
	}
	return max + 1
}

// --- storage (per-user) ------------------------------------------------------

func loadGuide(udb Database, id string) (Guide, bool) {
	g, ok := loadGuideRaw(udb, id)
	if ok && g.Parent != "" {
		for _, a := range wikiAncestors(udb, g) {
			if a.Private {
				g.privateByWiki = true
			}
		}
	}
	return g, ok
}

// loadGuideRaw is the document as stored, without what it takes from a
// wiki it is a page of: for walking the wiki itself.
func loadGuideRaw(udb Database, id string) (Guide, bool) {
	var g Guide
	if udb == nil || strings.TrimSpace(id) == "" {
		return g, false
	}
	ok := udb.Get(guidesTable, id, &g)
	g.upgradeLegacyArticle()
	return g, ok
}

func saveGuide(udb Database, g Guide) Guide {
	if g.Created == "" {
		g.Created = now()
	}
	g.Updated = now()
	udb.Set(guidesTable, g.ID, g)
	// Searchable by its owner's agents (guide_search_index.go).
	scheduleGuideIndex(udb, g)
	return g
}

func listGuides(udb Database) []Guide {
	var out []Guide
	for _, k := range udb.Keys(guidesTable) {
		if g, ok := loadGuideRaw(udb, k); ok {
			out = append(out, g)
		}
	}
	markWikiPrivacy(out)
	// Saved in the same second (an imported wiki's pages are), the order
	// was the store's, and differed from one load to the next.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Updated != out[j].Updated {
			return out[i].Updated > out[j].Updated
		}
		if out[i].Title != out[j].Title {
			return out[i].Title < out[j].Title
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// deleteGuide removes a guide from udb, its owner's store. owner is the guide's
// OWNER, not whoever asked for the delete: the research collection lives in
// the owner's collection store (ensureGuideCollection), and DeleteCollection
// refuses anybody else's.
func deleteGuide(udb Database, owner, id string) {
	udb.Unset(guidesTable, id)
	udb.Unset(revisionsTable, id)
	deleteGuideImages(udb, id)
	deleteBaselines(udb, id)
	// Vacuum the guide's auto-research collection (metadata + its chunks in
	// VectorDB) so deleting a guide doesn't leave an orphaned collection behind.
	DeleteCollection(UserDB(CollectionsDB(), owner), VectorDB, owner, guideCollectionID(id))
	unindexGuide(udb, id)
}

// --- per-guide research collection -------------------------------------------

// guideCollectionID is the deterministic knowledge-collection ID for a guide's
// auto-collected research. One collection per guide, derived from the guide ID.
func guideCollectionID(guideID string) string { return "guide-" + guideID }

// ensureGuideCollection returns the guide's own research collection, creating it
// (user-scoped, in the shared collections home) on first use and AUTO-ATTACHING
// it to the guide so the search_knowledge tool + Knowledge picker include it.
// Returns the collection ID and the (possibly updated) guide. Collections live
// in CollectionsDB(), so this never reaches into orchestrate.
func ensureGuideCollection(udb Database, user string, g Guide) (string, Guide) {
	collID := guideCollectionID(g.ID)
	cdb := UserDB(CollectionsDB(), user)
	if _, ok := LoadCollection(cdb, user, collID); !ok {
		SaveCollection(cdb, Collection{
			ID:          collID,
			Owner:       user,
			Name:        "Guide research: " + firstNonEmpty(g.Title, "Untitled guide"),
			Description: "Cited research the Guide Author gathered while writing this guide. Searched via the guide's search_knowledge tool; grows as you ask it to research topics.",
			Scope:       CollectionScopeUser,
			Created:     time.Now(),
		})
	}
	// Auto-attach so search_knowledge consults it and the picker shows it ticked.
	attached := false
	for _, id := range g.Collections {
		if id == collID {
			attached = true
			break
		}
	}
	if !attached {
		g.Collections = append(g.Collections, collID)
		g = saveGuide(udb, g)
	}
	return collID, g
}

// --- revisions ---------------------------------------------------------------

const revisionsTable = "guide_revisions"

// TunableGuideRevisionCap bounds the undo history kept per guide. Operator-set
// because the right value is a property of the deployment, not of the code: how
// destructive the co-author tools are allowed to feel depends on how far back
// the author can reach, and the storage that buys is a function of how large
// these particular guides are.
const TunableGuideRevisionCap = "tune_guide_revision_cap"

func init() {
	RegisterTunable(TunableSpec{
		Key: TunableGuideRevisionCap, Category: "Scribe", App: "/scribe",
		Label: "Guide revision history",
		Help: "How many past versions of a guide are kept. Every destructive co-author pass: a " +
			"reorganize, an audit's edits, a restore: saves one first, so this is how far back an " +
			"author can reach for a section that got wiped. Each entry is a FULL copy of the guide, " +
			"so the cost scales with document size, not edit count: raise it for a deployment of " +
			"short guides, and watch it for one with large ones. Lowering it is not free and is not " +
			"deferred: the next save on each guide trims that guide to the new number and the " +
			"dropped versions are gone, so lower it deliberately rather than to tidy up.",
		Kind: KindInt, Default: 50, Min: 5, Max: 500})
}

// maxRevisions is the effective cap, read per save so an admin change applies to
// the next write rather than waiting for a restart.
func maxRevisions() int { return TuneInt(TunableGuideRevisionCap) }

// GuideRevision is a point-in-time snapshot of a guide + a note describing the
// change that produced it.
type GuideRevision struct {
	ID    string `json:"id"`
	At    string `json:"at"`
	Note  string `json:"note"`
	Guide Guide  `json:"guide"`
}

// guideRevisions is the stored revision list for one guide (newest last).
type guideRevisions struct {
	Revisions []GuideRevision `json:"revisions"`
}

// saveGuideRev saves the guide AND records a revision snapshot of the resulting
// state with a note. The revision timeline is the undo history for the destructive
// co-author tools. Capped at the operator's revision-history setting (oldest dropped).
// sanitizeGuideArtifacts strips stray LLM output that leaked into a section body
// during drafting/co-authoring but is NOT part of the guide: reasoning
// delimiters (<think>...</think>), framework markers (<gohort-meta>, [ATTACH:...]),
// and tool-call markup (<tool_call>, <function=...>, <tool_code>). Returns the
// cleaned markdown and whether anything changed. Composes the core strippers so
// the definition of "artifact" stays in one place across the app.
func sanitizeGuideArtifacts(md string) (string, bool) {
	cleaned, _ := StripThinkTags(md)
	cleaned = StripMetaTags(cleaned)
	cleaned = StripToolCallTags(cleaned)
	cleaned = StripEmDashes(cleaned)
	cleaned = strings.TrimSpace(cleaned)
	return cleaned, cleaned != strings.TrimSpace(md)
}

// modelText is section text a model wrote, as it is stored: with the stray
// markup sanitizeGuideArtifacts removes. Every path where a model writes a
// guide's text goes through it. A person's own edits do not, so a guide about
// tool-call formats keeps its examples. A model that put its next tool call
// inside the text it was writing, or copied one out of its material, would
// otherwise have it saved and shown until an Audit cleaned it.
func modelText(md string) string {
	cleaned, _ := sanitizeGuideArtifacts(md)
	return cleaned
}

func saveGuideRev(udb Database, g Guide, note string) Guide {
	saved := saveGuide(udb, g)
	appendRevision(udb, saved, note)
	return saved
}

// appendRevision records g as it stands as a revision, without saving the
// guide itself, and returns the revision's id.
func appendRevision(udb Database, g Guide, note string) string {
	var rl guideRevisions
	udb.Get(revisionsTable, g.ID, &rl)
	id := newID()
	rl.Revisions = append(rl.Revisions, GuideRevision{
		ID:    id,
		At:    now(),
		Note:  strings.TrimSpace(note),
		Guide: g,
	})
	if keep := maxRevisions(); len(rl.Revisions) > keep {
		rl.Revisions = rl.Revisions[len(rl.Revisions)-keep:]
	}
	udb.Set(revisionsTable, g.ID, rl)
	return id
}

func listRevisions(udb Database, guideID string) []GuideRevision {
	var rl guideRevisions
	udb.Get(revisionsTable, guideID, &rl)
	for i := range rl.Revisions {
		rl.Revisions[i].Guide.upgradeLegacyArticle()
	}
	return rl.Revisions
}

func loadRevision(udb Database, guideID, revID string) (GuideRevision, bool) {
	for _, r := range listRevisions(udb, guideID) {
		if r.ID == revID {
			return r, true
		}
	}
	return GuideRevision{}, false
}

// --- HTML rendering ----------------------------------------------------------

// renderGuideHTML builds the full document: a table of contents followed by each
// section rendered from markdown. Trusted output (server-built from
// MarkdownToHTML) — the viewer drops it in via innerHTML. Styling lives in
// guideDocCSS (injected via the page's ExtraHeadHTML) so it reads like a
// formatted document / PDF.
// renderGuideHTML renders the guide as an HTML document. When controls is true
// (the live viewer), each section carries inline edit / move / delete buttons and
// data-*-id attributes the guides JS wires up; exports pass false.
func renderGuideHTML(g Guide, controls bool) string {
	secs := g.sorted()
	var b strings.Builder
	b.WriteString(`<article class="guide-doc" data-guide-id="` + HTMLEscape(g.ID) + `">`)
	b.WriteString(`<header class="guide-doc-head"><h1>` + HTMLEscape(g.Title) + `</h1>`)
	if strings.TrimSpace(g.Subtitle) != "" {
		b.WriteString(`<p class="guide-doc-sub">` + HTMLEscape(g.Subtitle) + `</p>`)
	}
	b.WriteString(`</header>`)
	b.WriteString(headerImageHTML(g.ImageURL))

	if len(secs) == 0 {
		b.WriteString(`<p class="guide-doc-empty">This guide has no sections yet. Ask the assistant on the right to draft one, for example, "Add an introduction section."`)
		if controls {
			b.WriteString(` Or <button type="button" class="guide-add-link" data-guide-act="add">add one yourself</button>, or <button type="button" class="guide-add-link" data-guide-act="discuss-new">talk one through with the assistant</button>.`)
		}
		b.WriteString(`</p></article>`)
		return b.String()
	}

	// Table of contents, once there is enough to navigate. A short guide reads
	// as one flow: no contents block and no section numbers.
	withTOC := hasContents(secs)
	// Each section's body as it is shown: its ### headings numbered 1.1,
	// 1.2 under a numbered guide, and listed under it in the contents.
	bodies := make([]string, len(secs))
	subs := make([][]subHeading, len(secs))
	for i, s := range secs {
		bodies[i] = s.Markdown
		if withTOC {
			bodies[i], subs[i] = numberSubheadings(s.Markdown, i+1)
		}
	}
	if withTOC {
		b.WriteString(`<nav class="guide-toc"><div class="guide-toc-title">Contents</div><ol>`)
		for i, s := range secs {
			anchor := fmt.Sprintf("sec-%d", i+1)
			b.WriteString(`<li><a href="#` + anchor + `">` + HTMLEscape(sectionHeading(s, i)) + `</a>`)
			if len(subs[i]) > 0 {
				// The anchors the renderer gives those headings, so a link
				// lands on its own subsection.
				slugs := textutil.HeadingSlugs(bodies[i])
				b.WriteString(`<ol class="guide-toc-sub">`)
				for _, h := range subs[i] {
					href := ""
					for _, sl := range slugs {
						// By its number: the slug's text is the heading
						// with its inline markup taken out.
						if strings.HasPrefix(sl.Text, h.Num+" ") {
							href = sl.Slug
							break
						}
					}
					b.WriteString(`<li><a href="#` + HTMLEscape(href) + `">` + HTMLEscape(h.Num+" "+h.Text) + `</a></li>`)
				}
				b.WriteString(`</ol>`)
			}
			b.WriteString(`</li>`)
		}
		b.WriteString(`</ol></nav>`)
	}

	// Sections.
	for i, s := range secs {
		anchor := fmt.Sprintf("sec-%d", i+1)
		b.WriteString(`<section class="guide-section" id="` + anchor + `" data-section-id="` + HTMLEscape(s.ID) + `">`)
		if controls {
			b.WriteString(`<div class="guide-sec-ctrls">` +
				`<button type="button" class="guide-sec-btn" data-guide-act="edit" title="Edit">Edit</button>` +
				// A picture into this section, from a file: the same upload a
				// picture dropped on the section makes (images.go, place=1).
				`<button type="button" class="guide-sec-btn" data-guide-act="picture" title="Add a picture to this section">Picture</button>` +
				`<button type="button" class="guide-sec-btn" data-guide-act="up" title="Move up">&uarr;</button>` +
				`<button type="button" class="guide-sec-btn" data-guide-act="down" title="Move down">&darr;</button>` +
				`<button type="button" class="guide-sec-btn guide-sec-del" data-guide-act="delete" title="Delete">&times;</button>` +
				// Last, so it sits flush right while the others are hidden and
				// does not move when they appear.
				`<button type="button" class="guide-sec-btn guide-sec-discuss" data-guide-act="discuss" title="Talk this section through with the assistant before it is rewritten">✨ Discuss</button>` +
				`</div>`)
		}
		num := ""
		if withTOC {
			num = `<span class="guide-section-num">` + fmt.Sprint(i+1) + `.</span> `
		}
		b.WriteString(`<h2>` + num + HTMLEscape(sectionHeading(s, i)) + `</h2>`)
		b.WriteString(`<div class="guide-section-body">` + sectionBodyHTML(bodies[i], fmt.Sprint(i+1), controls) + `</div>`)
		b.WriteString(`</section>`)
	}
	if controls {
		b.WriteString(`<div class="guide-add-row"><button type="button" class="guide-add-btn" data-guide-act="add">+ Add section</button> ` +
			`<button type="button" class="guide-add-btn" data-guide-act="discuss-new" title="Talk a new section through with the assistant before it is written">✨ Discuss a new section</button></div>`)
	}
	b.WriteString(`</article>`)
	return b.String()
}

// tocMinSections is where a guide starts to need a contents block and numbered
// sections. Below it the document is short enough to read as one flow.
const tocMinSections = 3

func hasContents(secs []Section) bool { return len(secs) >= tocMinSections }

// headerImageHTML returns the <img> for a document's header image, or "" when
// none is set. Shared by the viewer and the exporters so the published page and
// the preview always agree.
func headerImageHTML(url string) string {
	url = strings.TrimSpace(url)
	if url == "" {
		return ""
	}
	return `<img class="guide-doc-image" src="` + HTMLEscape(url) + `" alt="">`
}

func sectionHeading(s Section, i int) string {
	if t := strings.TrimSpace(s.Title); t != "" {
		return t
	}
	return fmt.Sprintf("Section %d", i+1)
}

// renderGuideMarkdown assembles the whole guide as one markdown document — for
// export (PDF/markdown). Includes a numbered Table of Contents so the PDF and the
// markdown carry the same structure the HTML viewer shows.
func renderGuideMarkdown(g Guide) string {
	var b strings.Builder
	b.WriteString("# " + g.Title + "\n\n")
	if strings.TrimSpace(g.Subtitle) != "" {
		b.WriteString("_" + g.Subtitle + "_\n\n")
	}
	if img := strings.TrimSpace(g.ImageURL); img != "" {
		b.WriteString("![" + firstNonEmpty(g.Title, "header image") + "](" + img + ")\n\n")
	}
	secs := g.sorted()
	withTOC := hasContents(secs)
	bodies := make([]string, len(secs))
	subs := make([][]subHeading, len(secs))
	for i, s := range secs {
		bodies[i] = s.Markdown
		if withTOC {
			bodies[i], subs[i] = numberSubheadings(s.Markdown, i+1)
		}
	}
	if withTOC {
		b.WriteString("## Contents\n\n")
		for i, s := range secs {
			b.WriteString(fmt.Sprintf("%d. %s\n", i+1, sectionHeading(s, i)))
			for _, h := range subs[i] {
				b.WriteString("   - " + h.Num + " " + h.Text + "\n")
			}
		}
		b.WriteString("\n")
	}
	for i, s := range secs {
		if withTOC {
			b.WriteString(fmt.Sprintf("## %d. %s\n\n", i+1, sectionHeading(s, i)))
		} else {
			b.WriteString("## " + sectionHeading(s, i) + "\n\n")
		}
		b.WriteString(strings.TrimSpace(bodies[i]) + "\n\n")
	}
	return b.String()
}

// subHeading is one ### heading inside a section, numbered in it.
type subHeading struct{ Num, Text string }

// numberSubheadings numbers a section's ### headings sec.1, sec.2 and lists
// them, for the contents of a numbered guide: "### Setup" in section 2
// becomes "### 2.1 Setup". Only ### is a subsection; deeper headings stay as
// they are, and a heading inside a code fence is not one. A heading already
// numbered for this section (written out by an earlier export, say) is not
// numbered twice.
func numberSubheadings(md string, sec int) (string, []subHeading) {
	lines := strings.Split(md, "\n")
	var subs []subHeading
	inFence := false
	n := 0
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence || !strings.HasPrefix(t, "### ") {
			continue
		}
		text := strings.TrimSpace(strings.TrimPrefix(t, "### "))
		if text == "" {
			continue
		}
		n++
		num := fmt.Sprintf("%d.%d", sec, n)
		if rest, ok := strings.CutPrefix(text, num+" "); ok {
			text = strings.TrimSpace(rest)
		}
		lines[i] = "### " + num + " " + text
		subs = append(subs, subHeading{Num: num, Text: text})
	}
	return strings.Join(lines, "\n"), subs
}

// renderGuideMarkdownPlain is the assembled guide WITHOUT the Contents block —
// for feeding the audit (the agent doesn't need a ToC, and numbered "## N." would
// just be noise it might echo).
func renderGuideMarkdownPlain(g Guide) string {
	var b strings.Builder
	b.WriteString("# " + g.Title + "\n\n")
	if strings.TrimSpace(g.Subtitle) != "" {
		b.WriteString("_" + g.Subtitle + "_\n\n")
	}
	for i, s := range g.sorted() {
		b.WriteString("## " + sectionHeading(s, i) + "\n\n")
		b.WriteString(strings.TrimSpace(s.Markdown) + "\n\n")
	}
	return b.String()
}

// --- revision preview --------------------------------------------------------

// sectionKey identifies a section across revisions. The ID is authoritative — an
// edited section keeps it — with the normalized title as the fallback for
// sections that predate stable IDs or were re-created by hand under the same
// heading.
func sectionKey(s Section) (string, string) {
	return strings.TrimSpace(s.ID), strings.ToLower(strings.Join(strings.Fields(s.Title), " "))
}

// missingFromCurrent returns the sections of rev that no longer exist in cur, in
// rev's own order. This is the question History is actually opened to answer:
// something was here and now it isn't.
func missingFromCurrent(rev, cur Guide) []Section {
	haveID := map[string]bool{}
	haveTitle := map[string]bool{}
	for _, s := range cur.Sections {
		id, title := sectionKey(s)
		if id != "" {
			haveID[id] = true
		}
		if title != "" {
			haveTitle[title] = true
		}
	}
	var gone []Section
	for _, s := range rev.sorted() {
		id, title := sectionKey(s)
		if (id != "" && haveID[id]) || (title != "" && haveTitle[title]) {
			continue
		}
		gone = append(gone, s)
	}
	return gone
}

// renderRevisionHTML renders a snapshot read-only, with the sections that are
// gone from the current guide called out at the top and marked in place. Read-
// only is the point: the reader wants the paragraph back, not the document
// rolled back, so this hands them the text to copy and leaves the guide alone.
func renderRevisionHTML(rev, cur Guide, at string) string {
	gone := missingFromCurrent(rev, cur)
	goneIDs := map[string]bool{}
	for _, s := range gone {
		goneIDs[s.ID] = true
	}

	var b strings.Builder
	b.WriteString(`<div class="guide-rev">`)
	b.WriteString(`<div class="guide-rev-banner">`)
	if len(gone) == 0 {
		b.WriteString(`<div class="guide-rev-head">Nothing here is missing from the current guide.</div>` +
			`<div class="guide-rev-sub">Every section in this version still exists. Wording may differ: compare the ones you care about below.</div>`)
	} else {
		b.WriteString(`<div class="guide-rev-head">` + fmt.Sprint(len(gone)) + ` section` + plural(len(gone)) + ` in this version ` + wasWere(len(gone)) + ` not in the current guide:</div><ul class="guide-rev-list">`)
		for i, s := range gone {
			b.WriteString(`<li><a href="#rev-gone-` + fmt.Sprint(i+1) + `">` + HTMLEscape(sectionHeading(s, i)) + `</a></li>`)
		}
		b.WriteString(`</ul><div class="guide-rev-sub">Copy what you need: this is a read-only look at ` + HTMLEscape(at) + `, and nothing here changes the guide.</div>`)
	}
	b.WriteString(`</div>`)

	secs := rev.sorted()
	if len(secs) == 0 {
		b.WriteString(`<p class="guide-doc-empty">This version had no sections.</p></div>`)
		return b.String()
	}

	b.WriteString(`<article class="guide-doc">`)
	goneSeen := 0
	for i, s := range secs {
		cls := "guide-section"
		anchor := ""
		if goneIDs[s.ID] {
			goneSeen++
			cls += " guide-section-gone"
			anchor = ` id="rev-gone-` + fmt.Sprint(goneSeen) + `"`
		}
		b.WriteString(`<section class="` + cls + `"` + anchor + `>`)
		if goneIDs[s.ID] {
			b.WriteString(`<div class="guide-rev-tag">Not in the current guide</div>`)
		}
		b.WriteString(`<h2>` + HTMLEscape(sectionHeading(s, i)) + `</h2>`)
		b.WriteString(`<div class="guide-section-body">` + sectionBodyHTML(s.Markdown, fmt.Sprintf("rev-%d", i+1), false) + `</div>`)
		b.WriteString(`</section>`)
	}
	b.WriteString(`</article></div>`)
	return b.String()
}

// wasWere keeps the banner reading like a sentence for one section as well as
// several.
func wasWere(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

// keepGuideOwnership carries onto a restored version of a guide what is not
// the version's to bring back: who owns it and who it is shared with, always;
// and, when a co-editor rather than the owner (or an administrator) restores,
// the settings only the owner may change. A co-editor restoring a version from
// before the owner marked the guide Private, or changed its sources, its
// knowledge or its brief, would otherwise have undone the owner's choice.
func keepGuideOwnership(g *Guide, cur Guide, manager bool) {
	g.Owner, g.Shared, g.ShareMode = cur.Owner, cur.Shared, cur.ShareMode
	g.AllowedUsers, g.Editors = cur.AllowedUsers, cur.Editors
	if manager {
		return
	}
	g.Title, g.Subtitle, g.Private = cur.Title, cur.Subtitle, cur.Private
	g.CurateOnReport, g.Brief = cur.CurateOnReport, cur.Brief
	g.Collections, g.References = cur.Collections, cur.References
}
