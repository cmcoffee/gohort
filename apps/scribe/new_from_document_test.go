package scribe

// A new document written from another: what the New dialog makes, what it
// refuses, and what the Author is asked to do with it.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

func newScribeForTest(t *testing.T) (*Scribe, Database) {
	t.Helper()
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	T := &Scribe{AppCore: AppCore{DB: &DBase{Store: kvlite.MemStore()}}}
	return T, UserDB(T.DB, "alice")
}

func TestANewDocumentIsWrittenFromAnother(t *testing.T) {
	T, udb := newScribeForTest(t)
	saveGuideRev(udb, Guide{ID: "ref", Title: "Reference guide", Owner: "alice", Private: true,
		Sections: []Section{{ID: "s1", Title: "Install", Markdown: "run it", Order: 1}}}, "Created")
	bobs := UserDB(T.DB, "bob")
	saveGuideRev(bobs, Guide{ID: "bobs", Title: "Bob's", Owner: "bob"}, "Created")
	post := func(body string) (int, string) {
		w := as(t, T, "alice", httptest.NewRequest("POST", "/new", strings.NewReader(body)))
		return w.Code, w.Body.String()
	}
	made := func(body string) (Guide, string) {
		t.Helper()
		code, out := post(body)
		if code >= 300 {
			t.Fatalf("%s: %d %s", body, code, out)
		}
		var m struct{ ID, Title, Draft string }
		json.Unmarshal([]byte(out), &m)
		g, ok := loadGuide(udb, m.ID)
		if !ok {
			t.Fatalf("%s: not stored", body)
		}
		return g, m.Draft
	}

	g, draft := made(`{"source":"ref","brief":"A training guide for new staff."}`)
	if g.Brief != "A training guide for new staff." || len(g.Sections) != 0 {
		t.Errorf("brief %q, %d sections", g.Brief, len(g.Sections))
	}
	if len(g.References) != 1 || g.References[0].Kind != guideSourceKind || g.References[0].ItemID != "ref" || len(g.DistillFrom) != 1 || g.DistillFrom[0] != "ref" {
		t.Errorf("the source is not attached set to Distill: refs %+v distill %v", g.References, g.DistillFrom)
	}
	if !g.Private {
		t.Error("made from a private document, the new one is not private")
	}
	if fs := followersOf(udb, "ref"); len(fs) != 1 || fs[0].ID != g.ID {
		t.Errorf("the new document does not follow its source: %v", fs)
	}
	for _, want := range []string{`"Reference guide"`, "WRITING BRIEF", "add_section", "give it one that fits its brief"} {
		if !strings.Contains(draft, want) {
			t.Errorf("the first draft asked for does not say %q:\n%s", want, draft)
		}
	}
	if strings.Contains(draft, "outline of") {
		t.Errorf("no kind was picked, yet the draft speaks of an outline:\n%s", draft)
	}

	// A kind gives it that kind's outline to fill, and stands in for a brief
	// left empty. Titled, it is not asked to name itself.
	g, draft = made(`{"title":"Onboarding","source":"ref","template":"Training course"}`)
	if len(g.Sections) == 0 || !strings.HasPrefix(g.Brief, "A training course: ") {
		t.Errorf("a kind's outline and brief: %d sections, brief %q", len(g.Sections), g.Brief)
	}
	if !strings.Contains(draft, "outline of a training course") || !strings.Contains(draft, "edit_section") || strings.Contains(draft, "give it one") {
		t.Errorf("the draft for a kind:\n%s", draft)
	}

	// A new document asks for no draft, and keeps a brief given.
	code, out := post(`{"title":"Plain","template":"Training course","brief":"For the team."}`)
	if code >= 300 || strings.Contains(out, "draft") {
		t.Errorf("a new document: %d %s", code, out)
	}
	var plain struct{ ID string }
	json.Unmarshal([]byte(out), &plain)
	if p, _ := loadGuide(udb, plain.ID); p.Brief != "For the team." || len(p.Sections) == 0 || len(p.References) != 0 {
		t.Errorf("a new document from a kind: brief %q, %d sections, refs %v", p.Brief, len(p.Sections), p.References)
	}

	for in, want := range map[string]string{
		`{"source":"nope","brief":"x"}`: "pick the document",
		`{"source":"bobs","brief":"x"}`: "pick the document",
		`{"source":"ref","brief":"  "}`: "or pick its kind",
	} {
		if code, body := post(in); code < 400 || !strings.Contains(body, want) {
			t.Errorf("%s: %d %s, want a refusal saying %q", in, code, body, want)
		}
	}
	// Start from offers a new document first, then the person's own.
	w := as(t, T, "alice", httptest.NewRequest("GET", "/new/sources", nil))
	if !strings.HasPrefix(w.Body.String(), `[{"value":"","label":"New document"},`) ||
		!strings.Contains(w.Body.String(), `{"value":"ref","label":"Reference guide"}`) || strings.Contains(w.Body.String(), "bobs") {
		t.Errorf("Start from offers: %s", w.Body.String())
	}
}

// Auto-fill's helper is told the kinds and the person's documents, reads only
// their own, and is refused to nobody signed in.
func TestAutoFillReadsThePersonsOwnDocuments(t *testing.T) {
	T, udb := newScribeForTest(t)
	saveGuideRev(udb, Guide{ID: "ref", Title: "Reference guide", Owner: "alice", Brief: "For operators.",
		Sections: []Section{{ID: "s2", Title: "Second", Markdown: strings.Repeat("y", 2000), Order: 2},
			{ID: "s1", Title: "First", Markdown: "run it", Order: 1}}}, "Created")
	saveGuideRev(UserDB(T.DB, "bob"), Guide{ID: "bobs", Title: "Bob's", Owner: "bob"}, "Created")

	spec := T.newAssistSpec("alice")
	if tools := spec.Tools(nil); len(tools) != 1 || tools[0].Tool.Name != "read_document" {
		t.Errorf("the helper's tools: %v", tools)
	}
	about, _ := spec.About(nil)
	for _, want := range []string{"- Training course: ", "- ref: Reference guide", "read_document"} {
		if !strings.Contains(about, want) {
			t.Errorf("the helper is not told %q:\n%s", want, about)
		}
	}
	tool := readDocumentTool(udb)
	read := func(doc string) string {
		out, _ := tool.Handler(context.Background(), map[string]any{"document": doc})
		return out
	}
	got := read("ref")
	if !strings.Contains(got, "Brief: For operators.") || strings.Index(got, "## First") > strings.Index(got, "## Second") ||
		strings.Contains(got, strings.Repeat("y", newAssistSnippet+1)) {
		t.Errorf("a read, in order and cut:\n%s", got)
	}
	if !strings.Contains(read("reference GUIDE"), "## First") {
		t.Error("a document is not found by its title")
	}
	if !strings.HasPrefix(read("bobs"), "No document") {
		t.Error("the helper read another person's document")
	}
	w := httptest.NewRecorder()
	T.handleNewAssist(w, httptest.NewRequest("POST", "/new/assist", strings.NewReader(`{"message":"x"}`)))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("nobody signed in: %d %s", w.Code, w.Body.String())
	}
}

// Revise shows what the Curator holds for the open document, and the dialog
// it opens narrows to that document: what is waiting for it and the runs'
// entries that changed it.
func TestTheFindingsForOneDocumentAreItsOwn(t *testing.T) {
	T, udb := newScribeForTest(t)
	saveGuideRev(udb, Guide{ID: "a", Title: "A", Owner: "alice"}, "Created")
	saveGuideRev(udb, Guide{ID: "b", Title: "B", Owner: "alice"}, "Created")
	udb.Set(findingsTable, "f1", DocFinding{ID: "f1", Topic: "for a", Document: "a"})
	udb.Set(findingsTable, "f2", DocFinding{ID: "f2", Topic: "for b", Document: "b"})
	udb.Set(findingsTable, "f3", DocFinding{ID: "f3", Topic: "for a too", Document: "a"})
	saveCuratorRun(udb, CuratorRun{ID: "r1", Started: "2026-12-01T10:00:00Z", Findings: 2, Entries: []CuratorEntry{
		{Kind: OutcomePlaced, FindingID: "x", GuideID: "a", Topic: "placed in a"},
		{Kind: OutcomePlaced, FindingID: "y", GuideID: "b", Topic: "placed in b"}}})
	saveCuratorRun(udb, CuratorRun{ID: "r2", Started: "2026-12-02T10:00:00Z", Findings: 1, Entries: []CuratorEntry{
		{Kind: OutcomePlaced, FindingID: "z", GuideID: "b", Topic: "only b"}}})
	get := func(path string) string {
		w := as(t, T, "alice", httptest.NewRequest("GET", path, nil))
		if w.Code >= 300 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	var rec map[string]any
	json.Unmarshal([]byte(get("/guide?id=a")), &rec)
	if rec["findings_waiting"] != float64(2) {
		t.Errorf("the open document's count: %v", rec["findings_waiting"])
	}
	var runs struct {
		Runs []struct {
			ID      string
			Entries []struct{ Topic string }
		}
		Pending int
		Auto    string
	}
	json.Unmarshal([]byte(get("/curator/runs?guide=a")), &runs)
	// What is waiting comes with when it is filed without the button.
	if !strings.Contains(runs.Auto, "Filed on its own") {
		t.Errorf("no word on when the waiting findings are filed: %q", runs.Auto)
	}
	if runs.Pending != 2 || len(runs.Runs) != 1 || runs.Runs[0].ID != "r1" || len(runs.Runs[0].Entries) != 1 || runs.Runs[0].Entries[0].Topic != "placed in a" {
		t.Errorf("one document's runs: %+v", runs)
	}
	json.Unmarshal([]byte(get("/curator/runs")), &runs)
	if runs.Pending != 3 || len(runs.Runs) != 2 {
		t.Errorf("the library's runs: %+v", runs)
	}
	if p := get("/curator/pending?guide=a"); !strings.Contains(p, "for a too") || strings.Contains(p, "for b") {
		t.Errorf("one document's waiting findings: %s", p)
	}
	if p := get("/curator/pending"); !strings.Contains(p, "for b") {
		t.Errorf("the library's waiting findings: %s", p)
	}
}

// Check it, the from-sources passes and the Curator sit where they belong:
// every check and rewrite of the open document under Revise, the Curator with
// the library, and no second menu.
func TestReviseHoldsTheChecksAndTheCuratorIsTheLibrarys(t *testing.T) {
	page := read(t, "page.go")
	list := between(t, page, "ListActions: []ui.WorkbenchAction{", "\n\t\t},")
	viewer := between(t, page, "ViewerActions: []ui.WorkbenchAction{", "\n\t\t},")
	if strings.Contains(viewer, `{Label: "Review"`) || strings.Contains(viewer, `"Audit"`) {
		t.Error("the Review menu or Audit is back in the document toolbar")
	}
	revise := between(t, viewer, `{Label: "✨ Revise", Kind: "menu", Children: []ui.WorkbenchAction{`, "\n\t\t\t}},")
	order := []string{`{Label: "Check it", Kind: "report", URL: "audit?id={id}"`, `"Reorganize"`, `"Update from sources"`, `"Edit to the brief"`,
		`{Label: "Findings waiting", Kind: "client", URL: "guides_findings", OnlyIf: "findings_waiting", CountField: "findings_waiting"}`}
	for _, want := range order {
		if !strings.Contains(revise, want) {
			t.Errorf("Revise is missing %s", want)
		}
	}
	if strings.Index(revise, order[0]) > strings.Index(revise, order[1]) {
		t.Error("Check it should lead Revise: it says what the passes after it fix")
	}
	if !strings.Contains(list, `{Label: "Curator", Kind: "client", URL: "guides_curator", Scope: "library"}`) {
		t.Error("the Curator covers every document, so it belongs with the library controls")
	}
	// One dialog script, two uses: the library's sees everything, the
	// document's asks for its own.
	if strings.Contains(guideCuratorAction, "__FOR__") || strings.Contains(guideCuratorAction, "ctx.recordId") ||
		!strings.Contains(guideFindingsAction, "var gid = (ctx && ctx.recordId) || ''") || !strings.Contains(guideCuratorJS, "'curator/pending' + q") {
		t.Error("the Curator dialog does not narrow to the open document from Revise, or narrows from the library")
	}
	if !strings.Contains(read(t, "distill.go"), "Revise > Findings waiting") {
		t.Error("a finished distill points somewhere that no longer exists")
	}
}

// Apply on a check and Update from sources change a guide one way.
func TestTheTwoFromSourcesPassesShareTheirRules(t *testing.T) {
	if !strings.Contains(updateSourcesEvery, sourceEditRules) || !strings.Contains(updateSourcesEvery, sourceEditDone) {
		t.Error("Update from sources does not use the shared rules")
	}
	web := read(t, "web.go")
	apply := between(t, web, `Compose: "A check of this guide produced the findings below.`, "ComposeBody:")
	if !strings.Contains(apply, "sourceEditRules") || !strings.Contains(apply, "sourceEditDone") || !strings.Contains(apply, "move_section") {
		t.Error("a check's Apply does not use the shared rules")
	}
}
