package sitehelp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/snugforge/kvlite"
)

// freshViews gives a test an empty index that collects views, and an auth
// store with two people: "bob", who goes by Robin Quill, and "dee".
func freshViews(t *testing.T) func(user, uri string, p ui.Page) {
	t.Helper()
	fresh(t)
	mu.Lock()
	prevViewed, prevSeen := viewed, seenOn
	viewed, seenOn = map[string]Entry{}, map[string]map[string]map[string]bool{}
	mu.Unlock()
	Register(viewedSource, viewedEntries)
	db := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() {
		AuthDB = prevAuth
		mu.Lock()
		viewed, seenOn = prevViewed, prevSeen
		mu.Unlock()
	})
	AuthSetUser(db, "bob", "pw", false)
	u, _ := AuthGetUser(db, "bob")
	u.DisplayName = "Robin Quill"
	db.Set(AuthTable, "user:bob", u)
	AuthSetUser(db, "dee", "pw", false)
	return func(user, uri string, p ui.Page) {
		r := httptest.NewRequest("GET", uri, nil)
		if user != "" {
			r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(db, user)})
		}
		p.ServeHTTP(httptest.NewRecorder(), r)
	}
}

func viewedPlace(t *testing.T, where string) (Entry, bool) {
	t.Helper()
	for _, e := range Entries() {
		if e.Where() == where {
			return e, true
		}
	}
	return Entry{}, false
}

// A page that asks to be in the index is collected as people view it: each
// section's title, its steps and its fields' help, with a link to the
// section. Its one-line purpose is not kept, and neither is any line naming
// the person viewing it, by username or by the name they go by.
func TestAViewedPageIsCollectedWithoutWhatItSaysAboutTheViewer(t *testing.T) {
	view := freshViews(t)
	page := ui.Page{
		Title: "Account",
		Help:  &ui.PageHelp{Area: "Account"},
		Sections: []ui.Section{
			{
				Title:    "Your Name",
				Subtitle: "Anyone else sees it beside your username, bob.",
				Detail:   "Set the name gohort calls you.\nSigned in as Robin Quill.\nIt shows on shared threads.",
				Body: ui.FormPanel{Fields: []ui.FormField{
					{Field: "name", Label: "Name", Help: "What people see."},
					{Field: "who", Label: "Account", Help: "This is bob's account."},
				}},
			},
			{Title: "Robin Quill's Keys", Detail: "A title naming the viewer is theirs, not the page's."},
		},
	}
	view("bob", "/account/", page)

	e, ok := viewedPlace(t, "Account > Your Name")
	if !ok {
		t.Fatalf("the viewed section is not in the index: %v", Entries())
	}
	if e.Purpose != "" {
		t.Errorf("the one-line purpose is not kept, got %q", e.Purpose)
	}
	if e.Steps != "Set the name gohort calls you.\nIt shows on shared threads." {
		t.Errorf("the steps should keep every line but the one naming the viewer, got %q", e.Steps)
	}
	if got := strings.Join(e.Fields, "\n"); got != "Name: What people see." {
		t.Errorf("the field naming the viewer should be dropped, got %q", got)
	}
	if e.Link != "/account/#your-name" {
		t.Errorf("the link should open the section on the page as asked for, got %q", e.Link)
	}
	if _, ok := viewedPlace(t, "Account > Robin Quill's Keys"); ok {
		t.Error("a section whose title names the viewer was collected")
	}
	for _, e := range Entries() {
		if strings.Contains(strings.ToLower(e.text()), "robin") || strings.Contains(e.text(), "bob") {
			t.Errorf("the viewer reached the index: %q", e.text())
		}
	}
}

// A page that shows one record is filed under what it is and links to the
// list it is opened from, never to the record. What it says is kept only
// once two records' pages have said it word for word, so a line about one
// agent (which apps granted it what) never is. A page that does not ask, and
// a view by nobody signed in, add nothing.
func TestARecordsPageIsFiledUnderWhatItIs(t *testing.T) {
	view := freshViews(t)
	pins := ui.FormField{Field: "pins", Label: "Pinned notes", Help: "Notes it always reads."}
	graph := ui.FormField{Field: "graph", Label: "Graph", Help: "Who relates to what."}
	editor := func(detail string, fields ...ui.FormField) ui.Page {
		return ui.Page{
			Title:    "Wren",
			Help:     &ui.PageHelp{Area: "Agents", Group: "An agent's settings", Link: "/orchestrate/"},
			Sections: []ui.Section{{Title: "Memory", Detail: detail, Body: ui.FormPanel{Fields: fields}}},
		}
	}
	view("dee", "/orchestrate/agent/a1", editor("What the agent keeps.\nGranted by the Calendar app: read events.", pins))
	if _, ok := viewedPlace(t, "Agents > An agent's settings > Memory"); ok {
		t.Fatal("one record's page is not yet the page's own words")
	}
	view("bob", "/orchestrate/agent/a2", editor("What the agent keeps.", pins, graph))
	e, ok := viewedPlace(t, "Agents > An agent's settings > Memory")
	if !ok {
		t.Fatalf("two records' pages say it, so it is in the index: %v", Entries())
	}
	if e.Link != "/orchestrate/" {
		t.Errorf("a record's page links to its list, got %q", e.Link)
	}
	if e.Steps != "What the agent keeps." || strings.Join(e.Fields, "\n") != "Pinned notes: Notes it always reads." {
		t.Errorf("only what both records' pages said should be kept, got %q and %q", e.Steps, e.Fields)
	}
	view("dee", "/orchestrate/agent/a3", editor("What the agent keeps.", pins, graph))
	e, _ = viewedPlace(t, "Agents > An agent's settings > Memory")
	if strings.Join(e.Fields, "\n") != "Pinned notes: Notes it always reads.\nGraph: Who relates to what." {
		t.Errorf("a field a second record's page shows joins once, got %q", e.Fields)
	}
	for _, e := range Entries() {
		if strings.Contains(e.text(), "Calendar") {
			t.Errorf("one agent's grant reached the index: %q", e.text())
		}
	}

	view("dee", "/elsewhere/", ui.Page{Title: "Plain", Sections: []ui.Section{{Title: "Not Asked", Detail: "x"}}})
	view("", "/account/", ui.Page{Title: "Account", Help: &ui.PageHelp{Area: "Account"}, Sections: []ui.Section{{Title: "Anonymous", Detail: "x"}}})
	for _, e := range Entries() {
		if e.Title == "Not Asked" || e.Title == "Anonymous" {
			t.Errorf("%q should not be collected", e.Title)
		}
	}
}

// A tabbed page's section opens on its own tab, and is filed under it.
func TestATabbedPagesSectionOpensOnItsTab(t *testing.T) {
	view := freshViews(t)
	view("dee", "/extensions/", ui.Page{
		Title: "Extensions", Tabbed: true, Help: &ui.PageHelp{Area: "Extensions"},
		Sections: []ui.Section{{Title: "Skills", Group: "Build", Detail: "Instructions an agent applies."}},
	})
	e, ok := viewedPlace(t, "Extensions > Build > Skills")
	if !ok || e.Link != "/extensions/"+ui.SectionOnTab("Build", "Skills") {
		t.Errorf("want Extensions > Build > Skills opening on its tab, got %+v (%v)", e, ok)
	}
}

// A page viewed for the first time builds the views again, not every other
// source (Administrator's sections are slow to build), and only text not
// embedded before is embedded.
func TestANewlyViewedPageBuildsOnlyWhatChanged(t *testing.T) {
	view := freshViews(t)
	builds := 0
	Register("admin", func() []Entry { builds++; return []Entry{{Area: "Administrator", Title: "Users", Purpose: "People."}} })
	var embeddedTexts []string
	setEmbedder(func(_ context.Context, s string) ([]float32, error) {
		mu.Lock()
		embeddedTexts = append(embeddedTexts, s)
		mu.Unlock()
		return []float32{1}, nil
	}, nil)
	settled := func() {
		t.Helper()
		Entries()
		for i := 0; i < 200; i++ {
			mu.Lock()
			done := vectors != nil
			mu.Unlock()
			if done {
				return
			}
			ctxSleep()
		}
		t.Fatal("the index was never embedded")
	}
	settled()
	view("dee", "/account/", ui.Page{Title: "Account", Help: &ui.PageHelp{Area: "Account"}, Sections: []ui.Section{{Title: "Keys", Detail: "Your API keys."}}})
	settled()
	if builds != 1 {
		t.Errorf("the administrator's sections were built %d times; a view should not build them again", builds)
	}
	mu.Lock()
	got := append([]string(nil), embeddedTexts...)
	mu.Unlock()
	if len(got) != 2 || !strings.Contains(got[1], "Keys") {
		t.Errorf("want Users embedded once and then only Keys, got %q", got)
	}
}
