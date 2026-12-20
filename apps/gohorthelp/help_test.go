package gohorthelp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/sitehelp"
	"github.com/cmcoffee/snugforge/kvlite"
)

// withUsers gives a test an auth store with an administrator, "root", and
// someone who is not one, "bob", and puts the real one back after.
func withUsers(t *testing.T) Database {
	t.Helper()
	db := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prevAuth })
	AuthSetUser(db, "root", "pw", true)
	AuthSetUser(db, "bob", "pw", false)
	return db
}

var adminPlace = sitehelp.Hit{Entry: sitehelp.Entry{
	Area: "Administrator", Group: "Overview", Title: "Spending by Person",
	Purpose: "Caps on what each person spends.", Steps: "Set a monthly cap per person.",
	Fields: []string{"Monthly cap: In dollars."}, Link: "/admin/overview#overview/spending-by-person", AdminOnly: true,
}}

// An administrator asking gets the place in full. Anyone else gets its name
// and that their administrator sets it: the steps and the link are for the
// one who can open it.
func TestAnAdministratorsPlaceIsNamedButNotExplainedToOthers(t *testing.T) {
	full := answer([]sitehelp.Hit{adminPlace}, true)
	for _, want := range []string{"Administrator > Overview > Spending by Person", "For: Caps on what each person spends.", "How: Set a monthly cap per person.", "Monthly cap: In dollars.", "/admin/overview#overview/spending-by-person"} {
		if !strings.Contains(full, want) {
			t.Errorf("an administrator should get %q, got:\n%s", want, full)
		}
	}
	named := answer([]sitehelp.Hit{adminPlace}, false)
	if !strings.Contains(named, "Administrator > Overview > Spending by Person") || !strings.Contains(named, "your administrator sets this") {
		t.Errorf("anyone else should get the name and who sets it, got:\n%s", named)
	}
	for _, leak := range []string{"monthly cap", "/admin/", "Caps on"} {
		if strings.Contains(named, leak) {
			t.Errorf("anyone else got %q of an administrator's place:\n%s", leak, named)
		}
	}
	if got := answer(nil, true); !strings.Contains(got, "Nothing in gohort's pages or guides covers this") {
		t.Errorf("no place should say so, got %q", got)
	}
}

// Who counts as an administrator is the person on the other end of the turn:
// the account holder, not a contact on their channel, someone their agent is
// shared with or someone using their app.
func TestOnlyTheAdministratorThemselfIsAnsweredAsOne(t *testing.T) {
	withUsers(t)
	for _, c := range []struct {
		name string
		sess *ToolSession
		want bool
	}{
		{"administrator", &ToolSession{Username: "root"}, true},
		{"administrator on their own channel", &ToolSession{Username: "root", SpeakerHandle: "h", SpeakerIsOwner: true}, true},
		{"not an administrator", &ToolSession{Username: "bob"}, false},
		{"a contact on the administrator's channel", &ToolSession{Username: "root", SpeakerHandle: "h"}, false},
		{"someone the agent is shared with", &ToolSession{Username: "root", StorePerson: "bob"}, false},
		{"someone using the administrator's app", &ToolSession{Username: "root", CredentialPerson: "bob"}, false},
		{"no session", nil, false},
	} {
		if got := askerIsAdmin(c.sess); got != c.want {
			t.Errorf("%s: askerIsAdmin = %v, want %v", c.name, got, c.want)
		}
	}
}

// A guide is cut at its "## " headings, each part a place with a link to its
// own heading on the guide's page; a heading inside a code block is text.
func TestAGuideIsCutAtItsHeadings(t *testing.T) {
	g := parseGuide("memory", "# Memory\n\nOpening words.\n\n## The layers\nThree of them.\n```\n## not a heading\n```\n## Setting it up\nSteps.\n")
	if g.title != "Memory" || len(g.parts) != 3 {
		t.Fatalf("want the title and three parts, got %q and %+v", g.title, g.parts)
	}
	if g.parts[0].heading != "" || g.parts[0].text != "Opening words." {
		t.Errorf("the opening should come first, under no heading: %+v", g.parts[0])
	}
	if g.parts[1].heading != "The layers" || !strings.Contains(g.parts[1].text, "## not a heading") {
		t.Errorf("a heading in a code block is the part's text: %+v", g.parts[1])
	}
	var found bool
	for _, e := range guideEntries() {
		if e.Group == "Memory" && e.Title == "The layers" {
			found = true
			if e.Link != "/help/guide/memory#the-layers" || e.AdminOnly {
				t.Errorf("a guide's part opens at its heading, for anyone: %+v", e)
			}
		}
	}
	if !found {
		t.Error("docs/memory.md's \"The layers\" is not in the index")
	}
}

// The Help page lists what this person can open: an administrator's places
// only for an administrator, and every guide for everyone, each guide
// readable on its own page.
func TestTheHelpPageListsWhatThisPersonCanOpen(t *testing.T) {
	db := withUsers(t)
	sitehelp.Register("admin-test", func() []sitehelp.Entry { return []sitehelp.Entry{adminPlace.Entry} })
	t.Cleanup(func() { sitehelp.Register("admin-test", func() []sitehelp.Entry { return nil }) })
	mux := http.NewServeMux()
	(&HelpApp{}).RegisterRoutes(mux, "/help")
	get := func(user, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(db, user)})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	rows := func(user string) []place {
		w := get(user, "/help/api/places")
		var out []place
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: %v: %s", user, err, w.Body.String())
		}
		return out
	}
	has := func(ps []place, title string) bool {
		for _, p := range ps {
			if p.Title == title {
				return true
			}
		}
		return false
	}
	root, bob := rows("root"), rows("bob")
	if !has(root, "Spending by Person") || has(bob, "Spending by Person") {
		t.Errorf("an administrator's place is listed for the administrator only: root %v, bob %v", has(root, "Spending by Person"), has(bob, "Spending by Person"))
	}
	if !has(bob, "The layers") || !has(root, "The layers") {
		t.Error("the guides are listed for everyone")
	}
	for _, p := range root {
		if p.Link == "" || p.Area == "" {
			t.Errorf("every row opens somewhere, under its area: %+v", p)
		}
	}
	if w := get("bob", "/help/guide/memory"); w.Code != 200 || !strings.Contains(w.Body.String(), "The layers") {
		t.Errorf("a guide's page: %d", w.Code)
	}
	if w := get("bob", "/help/guide/nothing-here"); w.Code != 404 {
		t.Errorf("a guide that does not exist is a 404, got %d", w.Code)
	}
	if w := get("bob", "/help/"); w.Code != 200 || !strings.Contains(w.Body.String(), "api/places") {
		t.Errorf("the Help page: %d", w.Code)
	}
}
