// Package gohorthelp answers "how do I" and "where is" about gohort itself, from
// gohort's own pages and guides (core/sitehelp): the Help page lists every
// place a person can open, and the gohort_help tool lets an agent look one up
// instead of describing gohort from memory.
package gohorthelp

import (
	"io/fs"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/sitehelp"
	"github.com/cmcoffee/gohort/core/textutil"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/gohort/docs"
)

func init() {
	RegisterWebApp(&HelpApp{})
	RegisterChatTool(&HelpTool{})
	sitehelp.Register("guides", guideEntries)
}

type HelpApp struct{}

func (a *HelpApp) WebPath() string { return "/help" }
func (a *HelpApp) WebName() string { return "Help" }
func (a *HelpApp) WebDesc() string {
	return "Where things are in gohort and what each page is for, with the guides."
}
func (a *HelpApp) WebOrder() int { return 98 }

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
			MaxWidth:  "900px",
			Sections: []ui.Section{{
				Title:    "Find your way around",
				Subtitle: "Every page you can open and every guide, with what each is for. Type what you want to do to narrow the list, then open a row to go there.",
				Detail:   "The list is built from the pages themselves: each one's title, its one-line purpose and the help behind its info icon. Your agents look things up the same way, with the gohort_help tool, so ask one \"where do I...\" or \"how do I...\" and it answers from here rather than from memory.\n\nAn administrator's settings are listed only for administrators. Pages built for each person, like Account, Extensions and an agent's settings, are listed once someone has opened them since the server last started.",
				Body: ui.Table{
					Source:            "api/places",
					RowKey:            "id",
					RowLink:           "link",
					Search:            true,
					SearchFocus:       true,
					SearchPlaceholder: "What do you want to do?",
					GroupBy:           "area",
					GroupFold:         true,
					EmptyText:         "Nothing is listed yet.",
					Columns: []ui.Col{
						{Field: "title", Label: "Place"},
						{Field: "purpose", Label: "What it is for", Mute: true, Line: 2},
					},
				},
			}},
		}.ServeHTTP(w, r)
	})
	sub.HandleFunc("/guide/", func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := RequireUser(w, r, db); !ok {
			return
		}
		g, ok := guideBySlug(strings.TrimPrefix(r.URL.Path, "/guide/"))
		if !ok {
			http.NotFound(w, r)
			return
		}
		var secs []ui.Section
		for _, p := range g.parts {
			secs = append(secs, ui.Section{Title: p.heading, Body: ui.Card{HTML: textutil.MarkdownToHTML(p.text)}})
		}
		ui.Page{
			Title:      g.title,
			ShowTitle:  true,
			BackURL:    prefix + "/",
			MaxWidth:   "900px",
			SectionNav: true,
			Sections:   secs,
		}.ServeHTTP(w, r)
	})
	sub.HandleFunc("/api/places", jsonapi.Get(db, func(c *jsonapi.Call) ([]place, error) {
		return places(AuthIsAdmin(db, c.R)), nil
	}))
	mux.Handle(prefix+"/", http.StripPrefix(prefix, sub))
}

// place is one row of the Help page.
type place struct {
	ID      string `json:"id"`
	Area    string `json:"area"`
	Title   string `json:"title"`
	Purpose string `json:"purpose"`
	Link    string `json:"link"`
}

// places are the rows the Help page lists: every place this person can open
// that has a page to open, grouped by where it is.
func places(admin bool) []place {
	var out []place
	for i, e := range sitehelp.Entries() {
		if e.Link == "" || (e.AdminOnly && !admin) {
			continue
		}
		area := e.Area
		if e.Group != "" && e.Group != e.Area {
			area += ": " + e.Group
		}
		purpose := e.Purpose
		if purpose == "" {
			purpose = firstLine(e.Steps)
		}
		out = append(out, place{ID: strconv.Itoa(i), Area: area, Title: e.Title, Purpose: purpose, Link: e.Link})
	}
	return out
}

// firstLine is the first sentence-sized line of a guide's text, for a row
// with no one-line purpose of its own.
func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(l), "#*->"))
		if l != "" {
			if len(l) > 160 {
				l = strings.TrimSpace(l[:160]) + "..."
			}
			return l
		}
	}
	return ""
}

// guide is one of docs/*.md, cut at its "## " headings.
type guide struct {
	slug, title string
	parts       []guidePart
}

type guidePart struct {
	heading, text string
}

func guideSlug(file string) string {
	return strings.ToLower(strings.TrimSuffix(path.Base(file), ".md"))
}

func guides() []guide {
	files, _ := fs.Glob(docs.Guides, "*.md")
	sort.Strings(files)
	var out []guide
	for _, f := range files {
		b, err := docs.Guides.ReadFile(f)
		if err != nil {
			continue
		}
		out = append(out, parseGuide(guideSlug(f), string(b)))
	}
	return out
}

func guideBySlug(slug string) (guide, bool) {
	for _, g := range guides() {
		if g.slug == slug {
			return g, true
		}
	}
	return guide{}, false
}

// parseGuide takes the guide's "# " line as its title and cuts the rest at
// each "## ": the text before the first one is the guide's opening, under no
// heading.
func parseGuide(slug, md string) guide {
	g := guide{slug: slug, title: slug}
	cur := guidePart{}
	var body []string
	flush := func() {
		cur.text = strings.TrimSpace(strings.Join(body, "\n"))
		if cur.heading != "" || cur.text != "" {
			g.parts = append(g.parts, cur)
		}
		body = nil
	}
	fence := false
	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fence = !fence
		}
		switch {
		case !fence && strings.HasPrefix(line, "# ") && g.title == slug:
			g.title = strings.TrimSpace(line[2:])
		case !fence && strings.HasPrefix(line, "## "):
			flush()
			cur = guidePart{heading: strings.TrimSpace(line[3:])}
		default:
			body = append(body, line)
		}
	}
	flush()
	return g
}

// guideEntries are the guides' parts, for the index: anyone may read them.
func guideEntries() []sitehelp.Entry {
	var out []sitehelp.Entry
	for _, g := range guides() {
		for _, p := range g.parts {
			title, link := p.heading, "/help/guide/"+g.slug
			if title == "" {
				title = g.title
			} else {
				link += "#" + ui.SectionSlug(title)
			}
			out = append(out, sitehelp.Entry{Area: "Guides", Group: g.title, Title: title, Steps: p.text, Link: link})
		}
	}
	return out
}
