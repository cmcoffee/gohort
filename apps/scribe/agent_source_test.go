package scribe

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

func guideSourceFixture(t *testing.T) (guideSource, Database, Guide) {
	t.Helper()
	app := &Scribe{}
	app.DB = testStore(t)
	RegisterDocumentTarget(&guideTarget{app: app})
	udb := UserDB(app.DB, "u")
	g := saveGuide(udb, Guide{ID: "tg", Owner: "u", Title: "Dump Triage", Subtitle: "What a diagnostic dump says", Sections: []Section{
		{ID: "s1", Title: "License server timeouts", Markdown: "A `LIC-TIMEOUT` line in boot.log means the license server is unreachable.\n\nCheck the firewall first.", Order: 1},
		{ID: "s2", Title: "Disk full", Markdown: "When /var fills, the collector writes empty dumps. A timeout is not the cause here.", Order: 2},
		{ID: "s3", Title: "Reading a dump", Markdown: "Start with summary.txt.", Order: 3},
	}})
	return guideSource{app: app}, udb, g
}

func toolsByName(defs []AgentToolDef) map[string]AgentToolDef {
	out := map[string]AgentToolDef{}
	for _, d := range defs {
		out[d.Tool.Name] = d
	}
	return out
}

// A guide attached to an agent is listed among its owner's sources, read as
// a table of contents or a whole section, and searched with the best section
// first.
func TestAnAgentReadsAndSearchesAnAttachedGuide(t *testing.T) {
	src, _, g := guideSourceFixture(t)
	items := src.List("u")
	if len(items) != 1 || items[0].ID != g.ID || items[0].Name != "Dump Triage" || !strings.Contains(items[0].Desc, "3 sections") {
		t.Fatalf("listed %+v", items)
	}
	tools := toolsByName(src.ItemTools("u", g.ID))
	read, search := tools["read_dump_triage_guide"], tools["search_dump_triage_guide"]
	if read.Handler == nil || search.Handler == nil {
		t.Fatalf("tools = %v", tools)
	}
	ctx := context.Background()
	toc, _ := read.Handler(ctx, map[string]any{})
	if !strings.Contains(toc, "1. License server timeouts - A `LIC-TIMEOUT` line") || !strings.Contains(toc, "3. Reading a dump") {
		t.Errorf("contents:\n%s", toc)
	}
	sec, err := read.Handler(ctx, map[string]any{"section": "disk"})
	if err != nil || !strings.Contains(sec, "## Disk full") || !strings.Contains(sec, "empty dumps") {
		t.Errorf("section by part of its title: %v\n%s", err, sec)
	}
	if _, err := read.Handler(ctx, map[string]any{"section": "nothing like it"}); err == nil {
		t.Error("an unknown section should say so")
	}
	found, _ := search.Handler(ctx, map[string]any{"query": "timeout"})
	if i, j := strings.Index(found, "## License server timeouts"), strings.Index(found, "## Disk full"); i < 0 || j < 0 || i > j {
		t.Errorf("the section titled for it should rank first:\n%s", found)
	}
	if none, _ := search.Handler(ctx, map[string]any{"query": "kernel panic"}); !strings.Contains(none, "No section") {
		t.Errorf("no match should say so: %s", none)
	}
}

// An agent reports what it learned into the guide it is attached to: the
// finding is queued for the curator with the guide it was for and the agent
// and conversation it came from. A turn with no agent (a guide's own Author
// reading a sibling guide) is not offered the report tool. Asked with no
// session at all, what the Sources picker asks to decide whether to offer
// "Can make changes", the guide lists it as a tool that writes, and it
// refuses to run that way.
func TestAnAgentReportsAFindingIntoItsGuide(t *testing.T) {
	src, udb, g := guideSourceFixture(t)
	if _, ok := toolsByName(src.ItemToolsWithSession(&ToolSession{Username: "u"}, "u", g.ID))["report_to_dump_triage_guide"]; ok {
		t.Error("a turn with no agent was offered the report tool")
	}
	listed, ok := toolsByName(src.ItemTools("u", g.ID))["report_to_dump_triage_guide"]
	if !ok || len(listed.Tool.Caps) != 1 || listed.Tool.Caps[0] != CapWrite {
		t.Fatalf("the picker cannot see the report tool as one that writes: %+v", listed.Tool)
	}
	if _, err := listed.Handler(context.Background(), map[string]any{"topic": "x", "finding": "y"}); err == nil {
		t.Error("the listed report tool ran with no agent")
	}
	if n := len(listPendingFindings(udb)); n != 0 {
		t.Fatalf("a finding with no agent was queued (%d)", n)
	}
	sess := &ToolSession{AgentID: "a-triage", ChatSessionID: "chat-9"}
	report, ok := toolsByName(src.ItemToolsWithSession(sess, "u", g.ID))["report_to_dump_triage_guide"]
	if !ok {
		t.Fatal("an agent was not offered the report tool")
	}
	out, err := report.Handler(context.Background(), map[string]any{
		"topic": "Empty dumps after an upgrade", "finding": "An upgrade leaves the old collector running; restart it.", "confidence": "probable"})
	if err != nil || !strings.Contains(out, "Filed") {
		t.Fatalf("report: %v %s", err, out)
	}
	pending := listPendingFindings(udb)
	if len(pending) != 1 {
		t.Fatalf("queued %d findings", len(pending))
	}
	f := pending[0]
	if f.Document != g.ID || f.Topic != "Empty dumps after an upgrade" || f.Confidence != ConfidenceProbable ||
		f.Origin.SourceKind != "agent" || f.Origin.ItemID != "a-triage" || f.Origin.RunID != "chat-9" || f.Submitter != "u" {
		t.Errorf("finding = %+v", f)
	}
	if p := curatorBatchPrompt(udb, pending); !strings.Contains(p, "- for guide: Dump Triage (guide_id tg)") {
		t.Errorf("the curator is not told which guide it was for:\n%s", p)
	}
	if _, err := report.Handler(context.Background(), map[string]any{"topic": "x"}); err == nil {
		t.Error("a finding with no content was accepted")
	}
}

// A guide that is gone gives no tools, so a stale attachment is simply not
// there; and another user cannot reach it by its id.
func TestAGoneOrForeignGuideGivesNoTools(t *testing.T) {
	src, udb, g := guideSourceFixture(t)
	if tools := src.ItemTools("someone-else", g.ID); len(tools) != 0 {
		t.Errorf("another user got %d tools for this guide", len(tools))
	}
	deleteGuide(udb, "u", g.ID)
	if tools := src.ItemTools("u", g.ID); len(tools) != 0 {
		t.Errorf("a deleted guide still gave %d tools", len(tools))
	}
}

// The Curator panel lists what is waiting, not only how many: each finding
// with the guide it is for and how long ago it arrived.
func TestTheCuratorListsWhatIsWaiting(t *testing.T) {
	src, _, g := guideSourceFixture(t)
	report := toolsByName(src.ItemToolsWithSession(&ToolSession{AgentID: "a-triage"}, "u", g.ID))["report_to_dump_triage_guide"]
	if _, err := report.Handler(context.Background(), map[string]any{"topic": "Empty dumps", "finding": "Restart the collector."}); err != nil {
		t.Fatal(err)
	}
	w := as(t, src.app, "u", httptest.NewRequest("GET", "/curator/pending", nil))
	body := w.Body.String()
	for _, want := range []string{`"topic":"Empty dumps"`, `"for":"Dump Triage"`, `"age":"just now"`, `"content":"Restart the collector."`} {
		if !strings.Contains(body, want) {
			t.Errorf("the waiting list lacks %s: %s", want, body)
		}
	}
}

// A finding for a guide that curates as findings arrive starts a Curator run
// once reports settle; one for a guide without it waits for the threshold or
// the interval as before.
func TestAGuideCanCurateAsFindingsArrive(t *testing.T) {
	prevSettle, prevMax := curateSettle, curateSettleMax
	curateSettle, curateSettleMax = 20*time.Millisecond, time.Second
	t.Cleanup(func() { curateSettle, curateSettleMax = prevSettle, prevMax })

	src, udb, g := guideSourceFixture(t)
	user := "u-" + t.Name()
	src2 := guideSource{app: src.app}
	udb = UserDB(src.app.DB, user)
	g.Owner = user
	saveGuide(udb, g)
	report := func() {
		t.Helper()
		tool := toolsByName(src2.ItemToolsWithSession(&ToolSession{AgentID: "a-triage"}, user, g.ID))["report_to_dump_triage_guide"]
		if _, err := tool.Handler(context.Background(), map[string]any{"topic": "x", "finding": "y"}); err != nil {
			t.Fatal(err)
		}
	}
	ran := func() bool { _, ok := lastCuratorRun.Load(user); return ok }

	report()
	time.Sleep(100 * time.Millisecond)
	if ran() {
		t.Fatal("a guide without the setting was curated on its first report")
	}
	// It waits for the model to be free instead (or the hour).
	if _, waiting := curateIdleLatest(user); !waiting {
		t.Error("a finding for a guide without the setting started no wait for a free model")
	}

	g.CurateOnReport = true
	saveGuide(udb, g)
	report()
	deadline := time.Now().Add(3 * time.Second)
	for !ran() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !ran() {
		t.Error("a guide that curates as findings arrive was not curated after its report")
	}
}

// The setting lives in the guide's Edit dialog. A save that does not send it
// (a dialog opened before it existed) leaves it as it is.
func TestCurateOnReportIsSetInTheEditDialog(t *testing.T) {
	src, udb, g := guideSourceFixture(t)
	post := func(body string) {
		t.Helper()
		w := as(t, src.app, "u", httptest.NewRequest("POST", "/settings?id="+g.ID, strings.NewReader(body)))
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body.String())
		}
	}
	post(`{"title":"Dump Triage","curate_on_report":true}`)
	if cur, _ := loadGuide(udb, g.ID); !cur.CurateOnReport {
		t.Fatal("the setting did not turn on")
	}
	post(`{"title":"Dump Triage"}`)
	if cur, _ := loadGuide(udb, g.ID); !cur.CurateOnReport {
		t.Error("a save that did not send it turned it off")
	}
	w := as(t, src.app, "u", httptest.NewRequest("GET", "/settings?id="+g.ID, nil))
	if !strings.Contains(w.Body.String(), `"curate_on_report":true`) {
		t.Errorf("the dialog is not told it is on: %s", w.Body.String())
	}
}

// Someone using a shared agent that pools what it learns reports into its
// owner's guide: the finding is filed in the owner's inbox, saying who
// reported it, and the curator is told. They get the report tool and nothing
// that reads the owner's guide. Without the pool, they get nothing for it.
func TestAPooledAgentsRecipientReportsIntoTheOwnersGuide(t *testing.T) {
	src, udb, g := guideSourceFixture(t)
	if tools := src.ItemToolsWithSession(&ToolSession{Username: "bob", AgentID: "a-triage"}, "bob", g.ID); len(tools) != 0 {
		t.Fatalf("a recipient of an agent that does not pool got %d tools for the owner's guide", len(tools))
	}
	sess := &ToolSession{Username: "bob", AgentID: "a-triage", ChatSessionID: "chat-b", FindingsTo: "u"}
	tools := toolsByName(src.ItemToolsWithSession(sess, "bob", g.ID))
	report, ok := tools["report_to_dump_triage_guide"]
	if !ok || len(tools) != 1 {
		t.Fatalf("a pooled recipient should get the report tool alone, got %v", tools)
	}
	if _, err := report.Handler(context.Background(), map[string]any{"topic": "Empty dumps", "finding": "Restart the collector."}); err != nil {
		t.Fatal(err)
	}
	pending := listPendingFindings(udb)
	if len(pending) != 1 {
		t.Fatalf("the owner's inbox has %d findings, want 1", len(pending))
	}
	f := pending[0]
	if f.Submitter != "u" || f.Origin.ReportedBy != "bob" || f.Origin.RunID != "chat-b" || f.Document != g.ID {
		t.Errorf("finding = %+v", f)
	}
	if n := len(listPendingFindings(UserDB(src.app.DB, "bob"))); n != 0 {
		t.Errorf("the recipient's own inbox got %d findings", n)
	}
	if p := curatorBatchPrompt(udb, pending); !strings.Contains(p, "reported by bob") {
		t.Errorf("the curator is not told who reported it:\n%s", p)
	}
}

// A guide's listing says what it is distilled from and into, and names its
// sources as DerivedFrom, so Builder sees the relationship and is refused an
// agent that writes the source reading the distillation.
func TestAGuideListingSaysWhatItIsDistilledFromAndInto(t *testing.T) {
	src, udb, g := guideSourceFixture(t)
	saveGuide(udb, Guide{ID: "gen", Owner: "u", Title: "General Practice", DistillFrom: []string{g.ID}})
	saveGuide(udb, Guide{ID: "gone", Owner: "u", Title: "Orphan", DistillFrom: []string{"deleted-guide"}})
	byID := map[string]ReferenceItem{}
	for _, it := range src.List("u") {
		byID[it.ID] = it
	}
	if d := byID[g.ID].Desc; !strings.Contains(d, "distilled into General Practice") || strings.Contains(d, "distilled from") {
		t.Errorf("the source guide: %q", d)
	}
	gen := byID["gen"]
	if !strings.Contains(gen.Desc, "distilled from Dump Triage") || len(gen.DerivedFrom) != 1 || gen.DerivedFrom[0] != "guide:"+g.ID {
		t.Errorf("the distillation: %q %v", gen.Desc, gen.DerivedFrom)
	}
	if o := byID["gone"]; strings.Contains(o.Desc, "distilled") || len(o.DerivedFrom) != 0 {
		t.Errorf("a distillation of a deleted guide: %q %v", o.Desc, o.DerivedFrom)
	}
}

// The guide owner's own agent can put a picture or a diagram into the guide
// it has as a source; an agent reporting into someone else's guide cannot,
// and a section that is not there is named back with the ones that are.
func TestAnAgentIllustratesItsOwnGuide(t *testing.T) {
	drawn := drawDiagrams(t)
	src, udb, g := guideSourceFixture(t)
	tools := toolsByName(src.ItemToolsWithSession(&ToolSession{Username: "u", AgentID: "a-triage"}, "u", g.ID))
	draw, ok := tools["illustrate_dump_triage_guide"]
	if !ok {
		t.Fatal("the owner's agent has no picture tool")
	}
	if _, ok := toolsByName(src.ItemToolsWithSession(nil, "u", g.ID))["illustrate_dump_triage_guide"]; !ok {
		t.Error("the Sources picker does not see that the guide takes pictures")
	}
	out, err := draw.Handler(context.Background(), map[string]any{"section": "disk full", "diagram": "<div>flow</div>", "caption": "How /var fills"})
	if err != nil || !strings.Contains(out, "Disk full") {
		t.Fatalf("%v %q", err, out)
	}
	got, _ := loadGuide(udb, g.ID)
	for _, sec := range got.Sections {
		if has := strings.Contains(sec.Markdown, "![How /var fills](/scribe/img?g=tg&i="); has != (sec.ID == "s2") {
			t.Errorf("section %s holds the diagram: %v\n%s", sec.Title, has, sec.Markdown)
		}
	}
	if len(*drawn) != 1 {
		t.Errorf("drew %d diagram(s)", len(*drawn))
	}
	if _, err := draw.Handler(context.Background(), map[string]any{"section": "Nope", "diagram": "<div/>"}); err == nil || !strings.Contains(err.Error(), "Reading a dump") {
		t.Errorf("a missing section: %v", err)
	}
	pooled := toolsByName(src.ItemToolsWithSession(&ToolSession{Username: "bob", AgentID: "a-triage", FindingsTo: "u"}, "bob", g.ID))
	if _, ok := pooled["illustrate_dump_triage_guide"]; ok {
		t.Error("an agent working for someone else can put pictures into the owner's guide")
	}
	if _, ok := pooled["report_to_dump_triage_guide"]; !ok {
		t.Error("an agent working for someone else lost its way to report")
	}
}
