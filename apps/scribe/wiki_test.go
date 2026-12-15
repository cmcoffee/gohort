package scribe

// Documents with pages (wiki.go): the rules on what a document can be a page
// of, what a page takes from its wiki (privacy, who may open and edit it),
// and how the list, delete, Settings and the viewer show it.

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// wikiFixture is alice's wiki "Handbook" with pages "Tools" and "Setup",
// and "Install" under Setup; "Loose" is a document of hers in no wiki.
func wikiFixture(t *testing.T) (*Scribe, Database) {
	t.Helper()
	T, udb := newScribeForTest(t)
	for _, g := range []Guide{
		{ID: "hb", Title: "Handbook", Owner: "alice", Created: "2026-12-01T00:00:00Z"},
		{ID: "tools", Title: "Tools", Owner: "alice", Parent: "hb", Created: "2026-12-01T00:00:02Z", Subtitle: "what we use"},
		{ID: "setup", Title: "Setup", Owner: "alice", Parent: "hb", Created: "2026-12-01T00:00:01Z"},
		{ID: "install", Title: "Install", Owner: "alice", Parent: "setup", Created: "2026-12-01T00:00:03Z"},
		{ID: "loose", Title: "Loose", Owner: "alice", Created: "2026-12-01T00:00:04Z"},
	} {
		udb.Set(guidesTable, g.ID, g)
	}
	return T, udb
}

func TestWhatADocumentCanBeAPageOf(t *testing.T) {
	_, udb := wikiFixture(t)
	all := listGuides(udb)
	g := func(id string) Guide { d, _ := loadGuideRaw(udb, id); return d }
	for _, c := range []struct {
		doc, parent, want string
	}{
		{"loose", "", ""},
		{"loose", "install", ""},
		{"loose", "loose", "itself"},
		{"hb", "install", "one of this document's own pages"},
		{"setup", "install", "one of this document's own pages"},
		{"loose", "nope", "your own documents"},
	} {
		err := checkParent(udb, all, g(c.doc), c.parent)
		if (err == nil) != (c.want == "") || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s under %q: %v, want %q", c.doc, c.parent, err, c.want)
		}
	}
	// Depth: Install is level 3. A document with a page of its own under
	// Install would make 5 levels.
	udb.Set(guidesTable, "deep", Guide{ID: "deep", Title: "Deep", Owner: "alice"})
	udb.Set(guidesTable, "deeper", Guide{ID: "deeper", Title: "Deeper", Owner: "alice", Parent: "deep"})
	all = listGuides(udb)
	if err := checkParent(udb, all, g("deep"), "install"); err == nil || !strings.Contains(err.Error(), "5 levels") {
		t.Errorf("five levels deep: %v", err)
	}
	if err := checkParent(udb, all, g("deeper"), "install"); err != nil {
		t.Errorf("four levels is allowed: %v", err)
	}
	// Another owner's document, even in this store, is not a wiki to join.
	udb.Set(guidesTable, "bobs", Guide{ID: "bobs", Title: "Bob's", Owner: "bob"})
	if err := checkParent(udb, listGuides(udb), g("loose"), "bobs"); err == nil {
		t.Error("joined another owner's document")
	}
	// A record naming another owner's document as its parent is not a page
	// of it: nothing is taken from it, its privacy included.
	udb.Set(guidesTable, "bobsp", Guide{ID: "bobsp", Title: "Bob's private", Owner: "bob", Private: true})
	udb.Set(guidesTable, "stray", Guide{ID: "stray", Title: "Stray", Owner: "alice", Parent: "bobsp"})
	if a := wikiAncestors(udb, g("stray")); len(a) != 0 {
		t.Errorf("another owner's document counted as a wiki: %v", a)
	}
	if s, _ := loadGuide(udb, "stray"); s.isPrivate() {
		t.Error("privacy came from another owner's document")
	}
	// A loop in the records stops the walk rather than spinning.
	udb.Set(guidesTable, "x", Guide{ID: "x", Owner: "alice", Parent: "y"})
	udb.Set(guidesTable, "y", Guide{ID: "y", Owner: "alice", Parent: "x"})
	if n := len(wikiAncestors(udb, g("x"))); n != 1 {
		t.Errorf("a loop walked %d steps", n)
	}
}

func TestAPageIsPrivateWhenItsWikiIs(t *testing.T) {
	_, udb := wikiFixture(t)
	hb, _ := loadGuideRaw(udb, "hb")
	hb.Private = true
	udb.Set(guidesTable, "hb", hb)
	for _, id := range []string{"tools", "install"} {
		if g, _ := loadGuide(udb, id); !g.isPrivate() || g.Private {
			t.Errorf("%s read alone: isPrivate %v, own switch %v", id, g.isPrivate(), g.Private)
		}
	}
	for _, g := range listGuides(udb) {
		if want := g.ID != "loose"; g.isPrivate() != want {
			t.Errorf("%s in the list: isPrivate %v", g.ID, g.isPrivate())
		}
	}
	// Made public again, its pages are free at once: nothing was stored.
	hb.Private = false
	udb.Set(guidesTable, "hb", hb)
	if g, _ := loadGuide(udb, "install"); g.isPrivate() {
		t.Error("a page stayed private after its wiki was made public")
	}
}

func TestAWikisPagesOpenToWhomeverTheWikiDoes(t *testing.T) {
	T, udb := wikiFixture(t)
	hb, _ := loadGuideRaw(udb, "hb")
	hb.applyShare("alice", guideShare{AllowedUsers: []string{"carol", "erin"}, Editors: []string{"erin"}})
	udb.Set(guidesTable, "hb", hb)
	indexGuideShares(T.DB, "alice", "hb", hb.Shared, hb.AllowedUsers)
	// Loose shared with dave alone: he sees it, not the wiki.
	loose, _ := loadGuideRaw(udb, "loose")
	loose.applyShare("alice", guideShare{AllowedUsers: []string{"dave"}})
	udb.Set(guidesTable, "loose", loose)
	indexGuideShares(T.DB, "alice", "loose", false, loose.AllowedUsers)

	for _, c := range []struct {
		user, id   string
		open, edit bool
	}{
		{"carol", "install", true, false},
		{"erin", "install", true, true},
		{"dave", "install", false, false},
		{"frank", "tools", false, false},
	} {
		g, owner, oudb, ok := resolveGuide(T.DB, UserDB(T.DB, c.user), c.user, c.id)
		if ok != c.open {
			t.Errorf("%s opening %s: %v", c.user, c.id, ok)
			continue
		}
		if ok && wikiEditable(oudb, g, owner, c.user) != c.edit {
			t.Errorf("%s editing %s: want %v", c.user, c.id, c.edit)
		}
	}
	w := as(t, T, "erin", httptest.NewRequest("GET", "/guide?id=install", nil))
	var rec struct {
		CanEdit bool   `json:"can_edit"`
		HTML    string `json:"html"`
	}
	json.Unmarshal(w.Body.Bytes(), &rec)
	if !rec.CanEdit || !strings.Contains(rec.HTML, `data-guide-open="hb">Handbook</a>`) {
		t.Errorf("erin's view of a page: %s", w.Body.String())
	}

	// The list nests: alice's own, and carol's shared wiki with its pages.
	parents := func(user string) map[string]string {
		w := as(t, T, user, httptest.NewRequest("GET", "/guides", nil))
		var rows []struct{ ID, Parent string }
		json.Unmarshal(w.Body.Bytes(), &rows)
		out := map[string]string{}
		for _, r := range rows {
			out[r.ID] = r.Parent
		}
		return out
	}
	want := map[string]string{"hb": "", "tools": "hb", "setup": "hb", "install": "setup", "loose": ""}
	if got := parents("alice"); !mapsEqual(got, want) {
		t.Errorf("alice's list: %v", got)
	}
	delete(want, "loose")
	if got := parents("carol"); !mapsEqual(got, want) {
		t.Errorf("carol's list: %v", got)
	}
	if got := parents("dave"); !mapsEqual(got, map[string]string{"loose": ""}) {
		t.Errorf("dave's list: %v", got)
	}
}

// A page shared on its own names only the documents above it its reader may
// open.
func TestATrailNamesOnlyWhatTheReaderMayOpen(t *testing.T) {
	T, udb := wikiFixture(t)
	inst, _ := loadGuideRaw(udb, "install")
	inst.applyShare("alice", guideShare{AllowedUsers: []string{"dave"}})
	udb.Set(guidesTable, "install", inst)
	indexGuideShares(T.DB, "alice", "install", false, inst.AllowedUsers)
	g, _ := loadGuide(udb, "install")
	if got := wikiTrailHTML(udb, g, "alice", "dave", false); got != "" {
		t.Errorf("dave sees what he may not open: %s", got)
	}
	got := wikiTrailHTML(udb, g, "alice", "alice", true)
	if strings.Index(got, ">Handbook<") > strings.Index(got, ">Setup<") || !strings.Contains(got, `<span class="guide-wiki-here">Install</span>`) {
		t.Errorf("the owner's trail: %s", got)
	}
	// Setup shared with dave too: his trail starts there.
	setup, _ := loadGuideRaw(udb, "setup")
	setup.applyShare("alice", guideShare{AllowedUsers: []string{"dave"}})
	udb.Set(guidesTable, "setup", setup)
	if got := wikiTrailHTML(udb, g, "alice", "dave", false); strings.Contains(got, "Handbook") || !strings.Contains(got, ">Setup<") {
		t.Errorf("dave's trail from Setup: %s", got)
	}
}

func TestTheFrontPageListsItsPages(t *testing.T) {
	T, _ := wikiFixture(t)
	w := as(t, T, "alice", httptest.NewRequest("GET", "/guide?id=hb", nil))
	var rec struct{ HTML string }
	json.Unmarshal(w.Body.Bytes(), &rec)
	block := rec.HTML[strings.Index(rec.HTML, `<section class="guide-wiki-pages">`):]
	if strings.Index(block, ">Setup<") > strings.Index(block, ">Tools<") ||
		!strings.Contains(block, "Setup</a><span class=\"guide-wiki-count\"> (1 page)</span>") ||
		!strings.Contains(block, "Tools</a><span class=\"guide-wiki-sub\"> - what we use</span>") || strings.Contains(block, "Install") {
		t.Errorf("the Pages block, in the order made, with subtitles and counts:\n%s", block)
	}
	w = as(t, T, "alice", httptest.NewRequest("GET", "/guide?id=loose", nil))
	if strings.Contains(w.Body.String(), "guide-wiki") {
		t.Errorf("a document in no wiki shows wiki parts: %s", w.Body.String())
	}
}

func TestDeletingADocumentWithPagesSaysWhereTheyGo(t *testing.T) {
	T, udb := wikiFixture(t)
	del := func(q string) (int, string) {
		w := as(t, T, "alice", httptest.NewRequest("DELETE", "/guide?"+q, nil))
		return w.Code, w.Body.String()
	}
	if code, body := del("id=setup"); code < 400 || !strings.Contains(body, "1 page(s) under it") {
		t.Errorf("deleted with pages and no word on them: %d %s", code, body)
	}
	if _, ok := loadGuideRaw(udb, "setup"); !ok {
		t.Fatal("a refused delete deleted")
	}
	// Lifted: Loose gets a page with a page of its own; deleting Loose
	// moves its page up to the top, the page's own page staying under it.
	udb.Set(guidesTable, "lp", Guide{ID: "lp", Title: "LP", Owner: "alice", Parent: "loose"})
	udb.Set(guidesTable, "lpp", Guide{ID: "lpp", Title: "LPP", Owner: "alice", Parent: "lp"})
	if code, body := del("id=loose&children=lift"); code >= 300 {
		t.Fatalf("lift: %d %s", code, body)
	}
	if g, ok := loadGuideRaw(udb, "lp"); !ok || g.Parent != "" {
		t.Errorf("lifted, LP is under %q (kept %v)", g.Parent, ok)
	}
	if g, ok := loadGuideRaw(udb, "lpp"); !ok || g.Parent != "lp" {
		t.Errorf("lifted, LPP is under %q (kept %v)", g.Parent, ok)
	}
	// Lifting a page of a wiki puts its pages under the wiki.
	if code, body := del("id=setup&children=lift"); code >= 300 {
		t.Fatalf("lift a page: %d %s", code, body)
	}
	if g, _ := loadGuideRaw(udb, "install"); g.Parent != "hb" {
		t.Errorf("lifted, Install is under %q", g.Parent)
	}
	// Deleted with its pages: every level goes.
	udb.Set(guidesTable, "deep", Guide{ID: "deep", Title: "Deep", Owner: "alice", Parent: "install"})
	if code, body := del("id=hb&children=delete"); code >= 300 {
		t.Fatalf("delete with pages: %d %s", code, body)
	}
	for _, id := range []string{"hb", "tools", "install", "deep"} {
		if _, ok := loadGuideRaw(udb, id); ok {
			t.Errorf("%s survived its wiki's delete", id)
		}
	}
	if _, ok := loadGuideRaw(udb, "lp"); !ok {
		t.Error("a document in no wiki went with it")
	}
}

func TestSettingsMovesADocumentIntoAWiki(t *testing.T) {
	T, udb := wikiFixture(t)
	get := func(id string) map[string]any {
		w := as(t, T, "alice", httptest.NewRequest("GET", "/settings?id="+id, nil))
		var m map[string]any
		json.Unmarshal(w.Body.Bytes(), &m)
		return m
	}
	s := get("setup")
	var offered []string
	for _, o := range s["part_of_options"].([]any) {
		offered = append(offered, o.(map[string]any)["label"].(string))
	}
	if strings.Join(offered, "|") != "Handbook|Handbook > Tools|Loose" || s["parent"] != "hb" {
		t.Errorf("Setup may be part of: %v (parent %v)", offered, s["parent"])
	}
	post := func(id, body string) (int, string) {
		w := as(t, T, "alice", httptest.NewRequest("POST", "/settings?id="+id, strings.NewReader(body)))
		return w.Code, w.Body.String()
	}
	if code, body := post("setup", `{"title":"Setup","parent":"install"}`); code < 400 || !strings.Contains(body, "own pages") {
		t.Errorf("a loop was let through: %d %s", code, body)
	}
	if code, body := post("loose", `{"title":"Loose","parent":"tools"}`); code >= 300 {
		t.Fatalf("move into the wiki: %d %s", code, body)
	}
	if g, _ := loadGuideRaw(udb, "loose"); g.Parent != "tools" {
		t.Errorf("Loose is under %q", g.Parent)
	}
	// A dialog that sends no parent leaves it; an empty one moves it out.
	post("loose", `{"title":"Loose"}`)
	if g, _ := loadGuideRaw(udb, "loose"); g.Parent != "tools" {
		t.Error("a save without Part of moved it")
	}
	post("loose", `{"title":"Loose","parent":""}`)
	if g, _ := loadGuideRaw(udb, "loose"); g.Parent != "" {
		t.Error("Part of emptied did not move it to the top")
	}
	// Private by its wiki shows locked, and a save keeps its own switch.
	hb, _ := loadGuideRaw(udb, "hb")
	hb.Private = true
	udb.Set(guidesTable, "hb", hb)
	if s := get("tools"); s["private_by_wiki"] != true || s["private"] != false {
		t.Errorf("Tools' privacy as Settings shows it: %v / %v", s["private_by_wiki"], s["private"])
	}
}

// Every place that enforces privacy asks isPrivate, so a page of a private
// wiki is held to it. Reading the switch itself is for the places that show
// or change it.
func TestPrivacyIsEnforcedThroughIsPrivate(t *testing.T) {
	// data.go: isPrivate itself, the walk up a wiki, a restore keeping the
	// current switch. web.go: Settings showing and saving it.
	allowed := map[string]int{"data.go": 4, "wiki.go": 1, "web.go": 3}
	re := regexp.MustCompile(`\.Private\b`)
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		if n := len(re.FindAll(b, -1)); n != allowed[f] {
			t.Errorf("%s reads .Private %d times, %d expected: enforce privacy with isPrivate(), which counts a private wiki", f, n, allowed[f])
		}
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}
