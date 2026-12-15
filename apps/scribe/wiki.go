package scribe

// Documents with pages: a wiki on a subject (docs/design/scribe-wiki.md).
//
// A document is a page of another when its Parent names it. A document with
// pages is a wiki and its top document the front page. Nothing else is
// stored: what a page takes from its wiki (privacy, who may open it) is
// worked out as it is read, so a change on the front page reaches every page
// at once and nothing goes stale.
//
// The rules, all checked by checkParent: a page and its wiki have one owner
// (they live in the same store), a document can't be a page of itself or of
// one of its own pages, and a wiki is at most wikiMaxDepth levels deep.

import (
	"fmt"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
)

// wikiMaxDepth is how many levels a wiki may have, the front page counted.
const wikiMaxDepth = 4

// wikiAncestors is what g is a page of, nearest first, read from udb (the
// owner's store, where a whole wiki lives). It stops at a parent that is
// missing, has another owner, or has been seen already, so a damaged record
// can't make it loop.
func wikiAncestors(udb Database, g Guide) []Guide {
	var out []Guide
	seen := map[string]bool{g.ID: true}
	cur := g
	for len(out) < wikiMaxDepth && cur.Parent != "" && !seen[cur.Parent] {
		p, ok := loadGuideRaw(udb, cur.Parent)
		if !ok || !sameOwner(p, g) {
			break
		}
		seen[p.ID] = true
		out = append(out, p)
		cur = p
	}
	return out
}

// sameOwner reports whether two documents may be in one wiki. A document
// from before owners were stamped has none and goes with its store.
func sameOwner(a, b Guide) bool {
	return a.Owner == "" || b.Owner == "" || a.Owner == b.Owner
}

// markWikiPrivacy sets privateByWiki on each document of a whole store's
// list from the list itself, without reading anything again.
func markWikiPrivacy(all []Guide) {
	byID := make(map[string]Guide, len(all))
	for _, g := range all {
		byID[g.ID] = g
	}
	for i := range all {
		seen := map[string]bool{all[i].ID: true}
		cur := all[i]
		for n := 0; n < wikiMaxDepth && cur.Parent != "" && !seen[cur.Parent]; n++ {
			p, ok := byID[cur.Parent]
			if !ok || !sameOwner(p, all[i]) {
				break
			}
			if p.Private {
				all[i].privateByWiki = true
				break
			}
			seen[p.ID] = true
			cur = p
		}
	}
}

// wikiPages is the documents in all whose Parent is id, oldest first: the
// order they were made in, which is the order a generated outline makes
// them.
func wikiPages(all []Guide, id string) []Guide {
	var out []Guide
	for _, g := range all {
		if g.Parent == id && g.ID != id {
			out = append(out, g)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Created != out[j].Created {
			return out[i].Created < out[j].Created
		}
		return out[i].Title < out[j].Title
	})
	return out
}

// wikiDescendants is every page under id, at any level.
func wikiDescendants(all []Guide, id string) []Guide {
	var out []Guide
	seen := map[string]bool{id: true}
	queue := []string{id}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, p := range wikiPages(all, cur) {
			if seen[p.ID] {
				continue
			}
			seen[p.ID] = true
			out = append(out, p)
			queue = append(queue, p.ID)
		}
	}
	return out
}

// wikiHeight is how many levels the pages under id reach, counting id's own:
// 1 for a document with no pages.
func wikiHeight(all []Guide, id string) int {
	return wikiHeightFrom(all, id, map[string]bool{})
}

func wikiHeightFrom(all []Guide, id string, seen map[string]bool) int {
	if seen[id] {
		return 0
	}
	seen[id] = true
	h := 1
	for _, p := range wikiPages(all, id) {
		if d := 1 + wikiHeightFrom(all, p.ID, seen); d > h {
			h = d
		}
	}
	return h
}

// checkParent says why g can't be a page of parentID, or nil when it can.
// Empty parentID (the top of the library) always can. all is the owner's
// whole store.
func checkParent(udb Database, all []Guide, g Guide, parentID string) error {
	parentID = strings.TrimSpace(parentID)
	if parentID == "" {
		return nil
	}
	if parentID == g.ID {
		return fmt.Errorf("a document can't be a page of itself")
	}
	p, ok := loadGuideRaw(udb, parentID)
	if !ok || !sameOwner(p, g) {
		return fmt.Errorf("pick one of your own documents for it to be part of")
	}
	for _, d := range wikiDescendants(all, g.ID) {
		if d.ID == parentID {
			return fmt.Errorf("%q is one of this document's own pages, so this can't be a page of it", firstNonEmpty(p.Title, "Untitled guide"))
		}
	}
	if levels := 1 + len(wikiAncestors(udb, p)) + wikiHeight(all, g.ID); levels > wikiMaxDepth {
		return fmt.Errorf("that would make the wiki %d levels deep; it can be at most %d", levels, wikiMaxDepth)
	}
	return nil
}

// partOfOptions is what Settings > Part of offers g: the owner's documents
// it could be a page of, each with where it sits ("Wiki > Section").
func partOfOptions(udb Database, all []Guide, g Guide) []map[string]string {
	out := []map[string]string{}
	for _, p := range all {
		if p.ID == g.ID || checkParent(udb, all, g, p.ID) != nil {
			continue
		}
		out = append(out, map[string]string{"value": p.ID, "label": wikiTrailLabel(udb, p)})
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i]["label"]) < strings.ToLower(out[j]["label"]) })
	return out
}

// wikiTrailLabel is a document's title after the titles of what it is a
// page of: "Wiki > Section > Page".
func wikiTrailLabel(udb Database, g Guide) string {
	parts := []string{firstNonEmpty(g.Title, "Untitled guide")}
	for _, a := range wikiAncestors(udb, g) {
		parts = append([]string{firstNonEmpty(a.Title, "Untitled guide")}, parts...)
	}
	return strings.Join(parts, " > ")
}

// wikiAccess is what a person other than the owner may do with g through
// sharing: open it when it or a wiki it is a page of is shared with them,
// and edit it when one of those is shared with them to edit. A page shared
// further than its wiki keeps its own share.
func wikiAccess(udb Database, g Guide, owner, user string) (read, edit bool) {
	for _, d := range append([]Guide{g}, wikiAncestors(udb, g)...) {
		if d.sharedWith(owner, user) {
			read = true
		}
		if d.editableBy(owner, user) {
			read, edit = true, true
		}
	}
	return read, edit
}

// wikiEditable reports whether user may change g's content through sharing
// (wikiAccess): what the owner and administrators may do is CanManageShared's.
func wikiEditable(udb Database, g Guide, owner, user string) bool {
	_, edit := wikiAccess(udb, g, owner, user)
	return edit
}

// wikiTrailHTML is the line over a page: what it is a page of, each a link
// that opens it, then its own title. Only the documents the reader may open
// are named. What a reader may open only widens going down a wiki (a page
// opens to whoever its wiki does), so the ones they may not are all at the
// top, and the trail starts below them.
func wikiTrailHTML(udb Database, g Guide, owner, user string, manager bool) string {
	anc := wikiAncestors(udb, g)
	if len(anc) == 0 {
		return ""
	}
	var links []string
	for i := len(anc) - 1; i >= 0; i-- {
		a := anc[i]
		if !manager {
			if read, _ := wikiAccess(udb, a, owner, user); !read {
				continue
			}
		}
		links = append(links, `<a href="#" class="guide-wiki-link" data-guide-open="`+HTMLEscape(a.ID)+`">`+HTMLEscape(firstNonEmpty(a.Title, "Untitled guide"))+`</a>`)
	}
	if len(links) == 0 {
		return ""
	}
	links = append(links, `<span class="guide-wiki-here">`+HTMLEscape(firstNonEmpty(g.Title, "Untitled guide"))+`</span>`)
	return `<nav class="guide-wiki-trail" aria-label="Part of">` + strings.Join(links, `<span class="guide-wiki-sep"> &gt; </span>`) + `</nav>`
}

// wikiPagesHTML is the Pages block after a document with pages: each page
// as a link that opens it, with its subtitle. Drawn as it is read, never
// stored, so it can't go stale. Whoever may open a document may open its
// pages (wikiAccess), so all of them are listed.
func wikiPagesHTML(all []Guide, id string) string {
	pages := wikiPages(all, id)
	if len(pages) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(`<section class="guide-wiki-pages"><h2>Pages</h2><ul>`)
	for _, p := range pages {
		b.WriteString(`<li><a href="#" class="guide-wiki-link" data-guide-open="` + HTMLEscape(p.ID) + `">` + HTMLEscape(firstNonEmpty(p.Title, "Untitled guide")) + `</a>`)
		if sub := strings.TrimSpace(p.Subtitle); sub != "" {
			b.WriteString(`<span class="guide-wiki-sub"> - ` + HTMLEscape(sub) + `</span>`)
		}
		if n := len(wikiPages(all, p.ID)); n > 0 {
			b.WriteString(`<span class="guide-wiki-count"> (` + countOf(n, "page") + `)</span>`)
		}
		b.WriteString(`</li>`)
	}
	b.WriteString(`</ul></section>`)
	return b.String()
}
