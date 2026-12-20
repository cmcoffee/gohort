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

// An article reads its header (subject, place in it, whether it is for
// administrators), its title, and its first paragraph as plain words, with
// no markdown left in it.
func TestAnArticleIsFiledUnderItsSubjectWithAPlainSummary(t *testing.T) {
	a := parseArticle("x", "---\ntopic: Your agents\norder: 2\nadmin: yes\n---\n# Do a thing\n\nUse **Memory** in [the editor](memory.md) and `the menu`.\n\n## Steps\n\n1. One.\n")
	if a.topic != "Your agents" || a.order != 2 || !a.admin || a.title != "Do a thing" {
		t.Errorf("the header and title: %+v", a)
	}
	if a.summary != "Use Memory in the editor and the menu." {
		t.Errorf("the summary is plain words: %q", a.summary)
	}
	if strings.HasPrefix(a.body, "#") || !strings.Contains(a.body, "## Steps") {
		t.Errorf("the body is the text under the title: %q", a.body)
	}
}

// Every article has a subject the page knows, a title and a summary, and a
// summary has nothing in it that would show as markdown.
func TestEveryArticleIsComplete(t *testing.T) {
	arts := articles()
	if len(arts) < 10 {
		t.Fatalf("docs/help has %d articles", len(arts))
	}
	known := map[string]bool{}
	for _, tp := range topics {
		known[tp] = true
	}
	for _, a := range arts {
		if !known[a.topic] || a.title == a.slug || a.summary == "" {
			t.Errorf("%s: subject %q, title %q, summary %q", a.slug, a.topic, a.title, a.summary)
		}
		if strings.ContainsAny(a.summary, "`*#[]|") {
			t.Errorf("%s: markdown in the summary: %q", a.slug, a.summary)
		}
		if strings.HasPrefix(a.slug, "admin-") != a.admin {
			t.Errorf("%s: an administrator's article is named admin-, and only those are", a.slug)
		}
	}
}

// A link in a document goes somewhere on the Help page: to another document
// of its own kind by its file name, opened on the page; a file that is not
// one keeps its words and loses the link; a web address and an anchor stay;
// code is left alone; and link words can run over a line break.
func TestALinkInADocumentOpensOnTheHelpPage(t *testing.T) {
	in := "See [memory](memory.md), [the\nagents](agents.md#tools), [the design](design/x.md), [readme](../README.md), [gone](gone.md), [the site](https://example.com/a.md), [below](#steps) and ![pic](memory.md).\n```\n[memory](memory.md)\n```"
	out := openLinks(in, "ref:", map[string]bool{"memory": true, "agents": true})
	for _, want := range []string{
		"[memory](/help/?open=ref:memory)", "[the\nagents](/help/?open=ref:agents)",
		"the design,", "readme,", "gone,", "[the site](https://example.com/a.md)", "[below](#steps)",
		"![pic](memory.md)", "```\n[memory](memory.md)\n```",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("want %q in:\n%s", want, out)
		}
	}
	// memory.md is an article and a guide both: each kind's link means its own.
	art := articleText(article{body: "[x](memory.md)"}, []article{{slug: "memory"}})
	ref := referenceText(reference{body: "[x](memory.md)"}, []reference{{slug: "memory"}})
	if art != "[x](/help/?open=guide:memory)" || ref != "[x](/help/?open=ref:memory)" {
		t.Errorf("an article's link and a guide's: %q, %q", art, ref)
	}
}

// Every link in every article and guide opens something: a page of gohort,
// a document on the Help page, the web or an anchor. None is left pointing
// at a file.
func TestEveryLinkInTheHelpGoesSomewhere(t *testing.T) {
	arts, refs := articles(), references()
	var docs []string
	for _, a := range arts {
		docs = append(docs, articleText(a, arts))
	}
	for _, r := range refs {
		docs = append(docs, referenceText(r, refs))
	}
	for _, d := range docs {
		for _, m := range mdLink.FindAllStringSubmatch(d, -1) {
			target := m[3]
			if strings.HasSuffix(strings.SplitN(target, "#", 2)[0], ".md") && !strings.Contains(target, "://") {
				t.Errorf("a link to a file: %s", m[0])
			}
			if strings.HasPrefix(target, openLink("")) {
				id := strings.TrimPrefix(target, openLink(""))
				if _, ok := document(id, true); !ok {
					t.Errorf("a link to a document that is not there: %s", m[0])
				}
			}
		}
	}
}

// The Help page is one place to read: the subjects down the side with
// their guides under them, the guide opening beside them. An
// administrator's subject and the reference are listed for an
// administrator only, and opened for them only.
func TestTheHelpPageListsWhatThisPersonCanRead(t *testing.T) {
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
	rows := func(user string) []listRow {
		w := get(user, "/help/api/list")
		var out []listRow
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: %v: %s", user, err, w.Body.String())
		}
		return out
	}
	doc := func(user, id string) (helpDoc, int) {
		w := get(user, "/help/api/doc?id="+id)
		var d helpDoc
		json.Unmarshal(w.Body.Bytes(), &d)
		return d, w.Code
	}
	has := func(rs []listRow, id string) bool {
		for _, r := range rs {
			if r.ID == id {
				return true
			}
		}
		return false
	}
	root, bob := rows("root"), rows("bob")
	if !has(bob, "guide:memory") || !has(bob, topicID("Your agents")) || !has(bob, pagesID) {
		t.Error("the subjects, their guides and the pages are listed for everyone")
	}
	for _, r := range bob {
		if r.ID == "guide:memory" && r.Parent != topicID("Your agents") {
			t.Errorf("a guide is under its subject: %+v", r)
		}
	}
	for _, id := range []string{"guide:admin-model", topicID("For administrators"), "ref:memory", topicID(referenceTopic)} {
		if !has(root, id) || has(bob, id) {
			t.Errorf("%s is listed for an administrator only: root %v, bob %v", id, has(root, id), has(bob, id))
		}
		if _, code := doc("bob", id); code != 404 {
			t.Errorf("%s is opened for an administrator only: %d for bob", id, code)
		}
		if _, code := doc("root", id); code != 200 {
			t.Errorf("%s opens for an administrator: %d", id, code)
		}
	}
	if d, code := doc("bob", "guide:memory"); code != 200 || d.Title != "What your agent remembers" || strings.Contains(d.Content, "](knowledge.md)") || !strings.Contains(d.Content, openLink("guide:knowledge")) {
		t.Errorf("a guide opens with its links pointing here: %d %+v", code, d)
	}
	if d, _ := doc("bob", topicID("Your agents")); !strings.Contains(d.Content, openLink("guide:memory")) {
		t.Errorf("a subject lists its guides: %+v", d)
	}
	if d, _ := doc("bob", pagesID); strings.Contains(d.Content, "Spending by Person") {
		t.Error("an administrator's page is not in someone else's list of pages")
	}
	if d, _ := doc("root", pagesID); !strings.Contains(d.Content, "[Spending by Person]("+adminPlace.Link+")") {
		t.Errorf("an administrator's list of pages has theirs: %s", d.Content)
	}
	if _, code := doc("bob", "guide:nothing-here"); code != 404 {
		t.Errorf("a guide that does not exist is a 404, got %d", code)
	}
	if w := get("bob", "/help/guide/memory"); w.Code != http.StatusFound || w.Header().Get("Location") != openLink("ref:memory") {
		t.Errorf("an old guide link opens it on the Help page: %d %s", w.Code, w.Header().Get("Location"))
	}
	if w := get("bob", "/help/"); w.Code != 200 || !strings.Contains(w.Body.String(), `"reader":true`) || !strings.Contains(w.Body.String(), `"open_param":"open"`) {
		t.Errorf("the Help page: %d", w.Code)
	}
}

// Someone who is not an administrator is not told of the reference guides:
// they are for whoever runs gohort. An administrator's article is still
// named to them, as their administrator's to set.
func TestTheReferenceIsLeftOutForOthers(t *testing.T) {
	ref := sitehelp.Hit{Entry: sitehelp.Entry{Area: referenceTopic, Group: "Agents", Title: "Tools", AdminOnly: true}}
	art := sitehelp.Hit{Entry: sitehelp.Entry{Area: "Help", Group: "For administrators", Title: "Choose models", AdminOnly: true}}
	if got := forAsker([]sitehelp.Hit{ref, art}, false, 5); len(got) != 1 || got[0].Title != "Choose models" {
		t.Errorf("someone else: %+v", got)
	}
	if got := forAsker([]sitehelp.Hit{ref, art, ref}, true, 2); len(got) != 2 {
		t.Errorf("an administrator, up to n: %+v", got)
	}
}

// A guide's wrapped lines are joined into their paragraph, and what has
// lines of its own keeps them: a list, a table, code, a heading, a line
// ending in two spaces.
func TestAWrappedParagraphIsOneLine(t *testing.T) {
	in := "One sentence\nthat runs on.\n\n- an item\n  that runs on\n- another\n\n| a | b |\n| - | - |\n\n```\ncode\nlines\n```\n## Heading\nText.\nBreak here  \nkept."
	want := "One sentence that runs on.\n\n- an item that runs on\n- another\n\n| a | b |\n| - | - |\n\n```\ncode\nlines\n```\n## Heading\nText. Break here  \nkept."
	if got := unwrap(in); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if got := referenceText(reference{body: "a\nb"}, nil); got != "a b" {
		t.Errorf("a guide is sent unwrapped: %q", got)
	}
}
