// Package gohorthelp answers "how do I" and "where is" about gohort itself.
// The Help page is one place to read: subjects down the side, each with its
// short guides under it, and the guide open beside them, so nobody is sent
// from page to page to learn. The gohort_help tool lets an agent look the
// same things up (core/sitehelp) instead of describing gohort from memory.
package gohorthelp

import (
	"net/http"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/sitehelp"
	"github.com/cmcoffee/gohort/core/ui"
)

func init() {
	RegisterWebApp(&HelpApp{})
	RegisterChatTool(&HelpTool{})
	sitehelp.Register("help", helpEntries)
	sitehelp.Register("safeguards", safeguardEntries)
}

type HelpApp struct{}

func (a *HelpApp) WebPath() string { return "/help" }
func (a *HelpApp) WebName() string { return "Help" }
func (a *HelpApp) WebDesc() string {
	return "Short guides to using gohort, by subject, and where every page is."
}
func (a *HelpApp) WebOrder() int { return 98 }

// pagesID is the Help page's list of every page the reader can open.
const pagesID = "pages"

func (a *HelpApp) RegisterRoutes(mux *http.ServeMux, prefix string) {
	var db Database
	if AuthDB != nil {
		db = AuthDB()
	}
	sub := http.NewServeMux()
	sub.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if _, _, ok := RequireUser(w, r, db); !ok {
			return
		}
		ui.Page{
			Title:     "Help",
			ShowTitle: true,
			BackURL:   "/",
			MaxWidth:  "100%",
			Sections: []ui.Section{{NoChrome: true, Body: ui.WorkbenchPanel{
				ListURL:          "api/list",
				ItemKey:          "id",
				ItemLabel:        "title",
				ParentField:      "parent",
				ListTitle:        "Subjects",
				ListEmpty:        "Nothing here yet.",
				RecordURL:        "api/doc?id={id}",
				ViewerTitleField: "title",
				EmptyIcon:        "📖",
				EmptyTitle:       "Pick a subject",
				EmptyHint:        "Each subject opens to its short guides. Your agents can answer from these too: ask one \"how do I...\".",
				ViewerLabel:      "Guide",
				Reader:           true,
				OpenParam:        openParam,
			}}},
		}.ServeHTTP(w, r)
	})
	// The guides once had pages of their own; a link to one opens it here.
	sub.HandleFunc("/guide/", func(w http.ResponseWriter, r *http.Request) {
		slug := strings.Trim(strings.TrimPrefix(r.URL.Path, "/guide/"), "/")
		http.Redirect(w, r, openLink("ref:"+slug), http.StatusFound)
	})
	sub.HandleFunc("/api/list", jsonapi.Get(db, func(c *jsonapi.Call) ([]listRow, error) {
		return list(AuthIsAdmin(db, c.R)), nil
	}))
	sub.HandleFunc("/api/doc", jsonapi.Get(db, func(c *jsonapi.Call) (helpDoc, error) {
		d, ok := document(c.R.URL.Query().Get("id"), AuthIsAdmin(db, c.R))
		if !ok {
			return helpDoc{}, jsonapi.NotFound("no such guide")
		}
		return d, nil
	}))
	mux.Handle(prefix+"/", http.StripPrefix(prefix, sub))
}

// listRow is one row down the side of the Help page: a subject, or a guide
// under one.
type listRow struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Parent string `json:"parent,omitempty"`
}

// helpDoc is what the Help page shows for a row.
type helpDoc struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Content string `json:"content"`
}

// list is the side of the Help page for this reader: the subjects, each with
// its guides, then where every page is. The administrators' subject and the
// reference guides are listed for administrators only.
func list(admin bool) []listRow {
	var out []listRow
	seen := map[string]bool{}
	for _, a := range articles() {
		if a.admin && !admin {
			continue
		}
		if !seen[a.topic] {
			seen[a.topic] = true
			out = append(out, listRow{ID: topicID(a.topic), Title: a.topic})
		}
		out = append(out, listRow{ID: "guide:" + a.slug, Title: a.title, Parent: topicID(a.topic)})
	}
	out = append(out, listRow{ID: pagesID, Title: "Where every page is"})
	if admin {
		out = append(out, listRow{ID: topicID(referenceTopic), Title: referenceTopic + " (administrators)"})
		for _, r := range references() {
			out = append(out, listRow{ID: "ref:" + r.slug, Title: r.title, Parent: topicID(referenceTopic)})
		}
	}
	return out
}

// document is one row's text, for this reader: a subject lists its guides,
// a guide is its own text, and the pages row lists every page they can open.
func document(id string, admin bool) (helpDoc, bool) {
	arts, refs := articles(), references()
	switch {
	case id == pagesID:
		return helpDoc{ID: id, Title: "Where every page is", Content: pagesDoc(admin)}, true
	case id == topicID(referenceTopic):
		if !admin {
			return helpDoc{}, false
		}
		var b strings.Builder
		b.WriteString("The full guides, written for whoever runs gohort: how it works underneath, every setting, and how to extend it.\n\n")
		for _, r := range refs {
			b.WriteString("- [" + r.title + "](" + openLink("ref:"+r.slug) + ")\n")
		}
		return helpDoc{ID: id, Title: referenceTopic, Content: b.String()}, true
	case strings.HasPrefix(id, "topic:"):
		var title string
		var b strings.Builder
		for _, a := range arts {
			if topicID(a.topic) != id || (a.admin && !admin) {
				continue
			}
			title = a.topic
			b.WriteString("**[" + a.title + "](" + openLink("guide:"+a.slug) + ")**  \n" + a.summary + "\n\n")
		}
		return helpDoc{ID: id, Title: title, Content: b.String()}, title != ""
	case strings.HasPrefix(id, "guide:"):
		for _, a := range arts {
			if "guide:"+a.slug == id && (admin || !a.admin) {
				return helpDoc{ID: id, Title: a.title, Content: articleText(a, arts)}, true
			}
		}
	case strings.HasPrefix(id, "ref:") && admin:
		for _, r := range refs {
			if "ref:"+r.slug == id {
				return helpDoc{ID: id, Title: r.title, Content: referenceText(r, refs)}, true
			}
		}
	}
	return helpDoc{}, false
}

// pagesDoc lists every page this reader can open, by where it is, with
// what each is for: the pages the index knows, not the guides (those are
// down the side already).
func pagesDoc(admin bool) string {
	byArea := map[string][]sitehelp.Entry{}
	var areas []string
	for _, e := range sitehelp.Entries() {
		if e.Link == "" || (e.AdminOnly && !admin) || e.Area == "Help" || e.Area == referenceTopic {
			continue
		}
		area := e.Area
		if e.Group != "" && e.Group != e.Area {
			area += " › " + e.Group
		}
		if _, ok := byArea[area]; !ok {
			areas = append(areas, area)
		}
		byArea[area] = append(byArea[area], e)
	}
	sort.SliceStable(areas, func(i, j int) bool {
		ai, aj := strings.HasPrefix(areas[i], "Administrator"), strings.HasPrefix(areas[j], "Administrator")
		if ai != aj {
			return !ai
		}
		return areas[i] < areas[j]
	})
	var b strings.Builder
	b.WriteString("Every page you can open, by where it is. Pages built for each person, like Account and an agent's settings, are listed once someone has opened them since the server last started.\n")
	for _, area := range areas {
		b.WriteString("\n## " + area + "\n\n")
		for _, e := range byArea[area] {
			line := "- [" + e.Title + "](" + e.Link + ")"
			if p := strings.TrimSpace(e.Purpose); p != "" {
				line += ": " + p
			}
			b.WriteString(line + "\n")
		}
	}
	return b.String()
}
