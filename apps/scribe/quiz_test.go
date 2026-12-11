package scribe

// Check-yourself questions: a ```quiz block in a section is a check the reader
// answers in the viewer and the exported HTML, plain text where it is
// published or written by System Hooks, and the block as written in the
// markdown download. A check that cannot be used says why.

import (
	"context"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/apps/orchestrate"
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/appagents"
	"github.com/cmcoffee/gohort/core/docs"
	"github.com/cmcoffee/snugforge/kvlite"
)

const portCheck = "```quiz\nWhich port does the admin console listen on?\n- [ ] 8080\n- [x] 8443\n- [ ] 9000\n> 8443 is the TLS port; 8080 only redirects to it.\n```"

func TestAQuizBlockIsReadAsACheck(t *testing.T) {
	blocks := quizBlocks("Intro.\n\n" + portCheck + "\n\nAfter.")
	if len(blocks) != 1 {
		t.Fatalf("found %d checks, want 1", len(blocks))
	}
	q := blocks[0].Check
	if q.Problem != "" || q.Question != "Which port does the admin console listen on?" || len(q.Options) != 3 ||
		q.Right != 1 || q.Options[1] != "8443" || q.Why != "8443 is the TLS port; 8080 only redirects to it." {
		t.Errorf("read as %+v", q)
	}
	for body, want := range map[string]string{
		"- [x] a\n- [ ] b":                   "no question",
		"Q?\n- [x] only one":                 "at least two options",
		"Q?\n- [ ] a\n- [ ] b":               "no option is marked",
		"Q?\n- [x] a\n- [X] b\n- [ ] c":      "2 options are marked",
		"Q?\n* [ ] a\n+ [x] b\nmore of why.": "",
	} {
		q := parseQuiz(body)
		if want == "" && q.Problem != "" || want != "" && !strings.Contains(q.Problem, want) {
			t.Errorf("%q: problem %q, want %q", body, q.Problem, want)
		}
	}
	if q := parseQuiz("Q?\n* [ ] a\n+ [x] b\nmore of why."); q.Why != "more of why." {
		t.Errorf("text after the options is the explanation: %q", q.Why)
	}
	// A quiz shown as an example inside another code block is that block's
	// text; one left open at the end of a section still counts.
	nested := "````markdown\n" + portCheck + "\n````\n\n~~~quiz\nQ?\n- [ ] a\n- [x] b"
	blocks = quizBlocks(nested)
	if len(blocks) != 1 || blocks[0].Check.Problem != "" || blocks[0].Check.Options[1] != "b" {
		t.Errorf("nested and open blocks: %+v", blocks)
	}
}

func TestACheckRendersAsChoicesInTheGuide(t *testing.T) {
	md := "Read this **first**.\n\n" + portCheck + "\n\n### Next\n\nMore."
	html := sectionBodyHTML(md, "2", false)
	for _, want := range []string{
		"<strong>first</strong>", `<div class="guide-quiz"`, `name="quiz-2-0"`,
		`<li class="guide-quiz-opt right"><label><input type="radio" name="quiz-2-0"> <span class="guide-quiz-letter">B.</span> <span class="guide-quiz-text">8443</span>`,
		`<p class="guide-quiz-why"><strong>Answer: B.</strong> 8443 is the TLS port; 8080 only redirects to it.</p>`,
		">Next</h3>",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %q in:\n%s", want, html)
		}
	}
	if strings.Contains(html, "gohortquizcheck") || strings.Contains(html, "[x]") {
		t.Errorf("the placeholder or the answer key leaked:\n%s", html)
	}
	if strings.Count(html, `class="guide-quiz-opt right"`) != 1 {
		t.Error("not exactly one right answer marked")
	}
	two := sectionBodyHTML(portCheck+"\n\n"+portCheck, "1", false)
	if !strings.Contains(two, `name="quiz-1-0"`) || !strings.Contains(two, `name="quiz-1-1"`) {
		t.Error("two checks in a section share their choices")
	}

	broken := "```quiz\nQ?\n- [ ] a\n- [ ] b\n```"
	if got := sectionBodyHTML(broken, "1", true); !strings.Contains(got, "This check cannot be used yet: no option is marked") || !strings.Contains(got, "guide-quiz-bad") {
		t.Errorf("the editor does not say what is wrong with a broken check:\n%s", got)
	}
	if got := sectionBodyHTML(broken, "1", false); strings.Contains(got, "cannot be used") || !strings.Contains(got, "<pre") {
		t.Errorf("outside the editor a broken check is the code block it is:\n%s", got)
	}
	if got, want := sectionBodyHTML("No checks here.", "1", false), MarkdownToHTML("No checks here."); got != want {
		t.Errorf("a section without checks renders differently:\n%s\n%s", got, want)
	}
}

func TestAWikiGetsAPlainCheck(t *testing.T) {
	got := plainQuizMarkdown("Intro.\n\n" + portCheck + "\n\nAfter.")
	want := "Intro.\n\n**Check yourself:** Which port does the admin console listen on?\n\n- A. 8080\n- B. 8443\n- C. 9000\n\n**Answer: B.** 8443 is the TLS port; 8080 only redirects to it.\n\n\nAfter."
	if got != want {
		t.Errorf("plain check:\n%q\nwant\n%q", got, want)
	}
	broken := "```quiz\nQ?\n- [ ] a\n```"
	if got := plainQuizMarkdown(broken); got != broken {
		t.Errorf("a broken check was rewritten: %q", got)
	}

	g := Guide{ID: "g1", Title: "Course", Sections: []Section{{ID: "s", Title: "Module 1", Order: 1, Markdown: portCheck}}}
	doc := publishDoc(g, nil)
	if !strings.Contains(doc.Markdown, "**Answer: B.**") || strings.Contains(doc.Markdown, "```quiz") {
		t.Errorf("a wiki gets the block, not the plain check:\n%s", doc.Markdown)
	}
	if strings.Contains(doc.HTML, `type="radio"`) || !strings.Contains(doc.HTML, "Answer: B.") {
		t.Error("a wiki gets choices its styles cannot answer")
	}
	if g.Sections[0].Markdown != portCheck {
		t.Error("publishing changed the guide itself")
	}
	// The download keeps the block, and the HTML file answers it on its own.
	if md := renderGuideMarkdown(g); !strings.Contains(md, portCheck) {
		t.Errorf("the markdown download lost the block:\n%s", md)
	}
	html := renderGuideStandaloneHTML(g, "", "")
	if !strings.Contains(html, `type="radio"`) || !strings.Contains(html, ".guide-quiz:has(input:checked) .guide-quiz-why { display: block; }") {
		t.Error("the exported HTML cannot be answered on its own")
	}
	if !strings.Contains(html, "@media print") {
		t.Error("a printed copy hides the answers it cannot reveal")
	}
}

// The course is Scribe's own: the shared list also feeds CodeWriter, which
// does not render checks. Its own checks are usable as they stand.
func TestTheTrainingCourseTemplate(t *testing.T) {
	for _, tpl := range docs.MarkdownDocTemplates {
		if tpl.Name == "Training course" {
			t.Fatal("the course is in the shared templates")
		}
	}
	body := templateBody("training course")
	if body == "" {
		t.Fatal("Scribe does not offer the course")
	}
	blocks := quizBlocks(body)
	if len(blocks) != 3 {
		t.Errorf("the course has %d checks, want 3", len(blocks))
	}
	for _, b := range blocks {
		if b.Check.Problem != "" {
			t.Errorf("a template check cannot be used: %s\n%s", b.Check.Problem, b.Raw)
		}
	}
	found := false
	for _, o := range templateOptions() {
		found = found || o.Value == "Training course"
	}
	if !found {
		t.Error("the course is not in the New form's list")
	}
	if !strings.Contains(templateOptions()[1].Label, MarkdownDocTemplates[0].Name) {
		t.Error("the shared templates no longer come first")
	}
}

// The co-author writes checks in the format, and a check it saved that cannot
// be used comes back to it to fix.
func TestTheCoAuthorHearsOfABrokenCheck(t *testing.T) {
	if spec, ok := appagents.AppAgentByID(guideAgentID); !ok || !strings.Contains(spec.Prompt, quizFormatRule) {
		t.Error("the Guide Author is not taught the check format")
	}
	if strings.ContainsAny(quizFormatRule, "—…") {
		t.Error("an em-dash or ellipsis in the prompt")
	}
	root := &DBase{Store: kvlite.MemStore()}
	udb := UserDB(root, "u")
	T := &Scribe{AppCore: AppCore{DB: root}}
	orch := &orchestrate.OrchestrateApp{AppCore: AppCore{DB: root}}
	saveGuideRev(udb, Guide{ID: "g1", Owner: "u", Title: "Course", Sections: []Section{{ID: "a", Title: "Intro", Order: 1, Markdown: "Hi."}}}, "new")
	tools := map[string]AgentToolDef{}
	for _, td := range T.coauthorTools(coauthorScope{Ctx: context.Background(), UDB: udb, Orch: orch, User: "u", CanEdit: true, Guide: "g1"}) {
		tools[td.Tool.Name] = td
	}
	out, err := tools["add_section"].Handler(context.Background(), map[string]any{"section_title": "Module 1",
		"markdown": "Lesson.\n\n```quiz\nQ?\n- [x] a\n- [x] b\n```"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "quiz block 1: 2 options are marked") || !strings.Contains(out, "Fix them with edit_section.") {
		t.Errorf("the co-author was not told: %s", out)
	}
	out, err = tools["edit_section"].Handler(context.Background(), map[string]any{"section_title": "Module 1",
		"markdown": "Lesson.\n\n" + portCheck})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "cannot be used") {
		t.Errorf("a usable check was reported: %s", out)
	}
}

// promptHost records what a background run of the Author is told.
type promptHost struct {
	agenthost.Host
	runs []agenthost.Run
}

func (h *promptHost) RunAgentSyncContinuingRich(ctx context.Context, run agenthost.Run) (agenthost.Result, error) {
	h.runs = append(h.runs, run)
	return agenthost.Result{Text: "done"}, nil
}

// The Curator places a finding through the Author, which reworks the section
// around it: in a guide that teaches, it is told to keep the section's checks
// and to change one the new text no longer answers. A guide without checks
// is told nothing about them.
func TestTheCuratorKeepsAGuidesChecks(t *testing.T) {
	if strings.ContainsAny(checksKeepText, "—…") {
		t.Error("an em-dash or ellipsis in the prompt")
	}
	app := &Scribe{}
	app.DB = testStore(t)
	udb := UserDB(app.DB, "u")
	saveGuide(udb, Guide{ID: "course", Owner: "u", Title: "Console course", Sections: []Section{{ID: "a", Title: "Module 1", Order: 1, Markdown: "Lesson.\n\n" + portCheck}}})
	saveGuide(udb, Guide{ID: "notes", Owner: "u", Title: "Notes", Sections: []Section{{ID: "a", Title: "Ports", Order: 1, Markdown: "8443."}}})
	host := &promptHost{}
	if _, err := app.runSupersede(context.Background(), udb, host, "u", "course", "Module 1", "The console moved to 9443.", false); err != nil {
		t.Fatal(err)
	}
	if _, err := app.runIncorporate(context.Background(), udb, host, "u", "course", "", "A new flag.", false); err != nil {
		t.Fatal(err)
	}
	if _, err := app.runIncorporate(context.Background(), udb, host, "u", "notes", "", "A new flag.", false); err != nil {
		t.Fatal(err)
	}
	if len(host.runs) != 3 {
		t.Fatalf("%d runs", len(host.runs))
	}
	for i, name := range []string{"a replacement in the course", "a merge into the course"} {
		if !strings.Contains(host.runs[i].Message, checksKeepText) {
			t.Errorf("%s is not told to keep its checks:\n%s", name, host.runs[i].Message)
		}
	}
	if strings.Contains(host.runs[2].Message, "check-yourself") {
		t.Errorf("a guide without checks is told about them:\n%s", host.runs[2].Message)
	}
}
