package orchestrate

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// knowledgeHints/memoryHints are the pure converters behind the scored sources:
// threshold cut, label, source-appropriate pull pointer, and dedupe key.
func TestRecallSourceHints(t *testing.T) {
	kn := knowledgeHints([]SearchHit{
		{ReportID: "doc-q3", Title: "Q3 pricing policy", Score: 0.88},
		{Title: "Loose note", Score: 0.80},               // no ReportID → a search of the layer
		{ReportID: "doc-x", Title: "Below", Score: 0.40}, // sub-threshold → stops scan
	}, 0.70, nil)
	if len(kn) != 2 {
		t.Fatalf("knowledgeHints: want 2, got %d", len(kn))
	}
	// The pointers name recall, the verb the agent carries, with the id it
	// fetches: they named fetch_knowledge_doc and memory(action="search")
	// after both had left every catalog.
	if kn[0].source != "knowledge" || kn[0].pull != `recall(id="doc:doc-q3")` || kn[0].id != "doc:doc-q3" {
		t.Fatalf("knowledge hit 0 wrong: %+v", kn[0])
	}
	if kn[1].pull != `recall(query=..., layer="knowledge")` || kn[1].id != "" { // no doc_id → search fallback
		t.Fatalf("no-doc_id hit should fall back to a knowledge search: %+v", kn[1])
	}

	mem := memoryHints([]SearchHit{{ReportID: "m1", Title: "Acme API pagination", Score: 0.79}}, 0.70)
	if len(mem) != 1 || mem[0].source != "memory" || mem[0].pull != `recall(id="mem:m1")` {
		t.Fatalf("memory hint wrong: %+v", mem)
	}
}

// mergeScoredHints ranks across sources by score, dedupes by key, and caps.
func TestMergeScoredHints(t *testing.T) {
	in := []recallHint{
		{source: "knowledge", score: 0.72, key: "doc:a"},
		{source: "memory", score: 0.91, key: "mem:b"},    // highest → first
		{source: "knowledge", score: 0.72, key: "doc:a"}, // dup key → dropped
		{source: "memory", score: 0.80, key: "mem:c"},
	}
	got := mergeScoredHints(in, 4)
	if len(got) != 3 {
		t.Fatalf("want 3 after dedupe, got %d", len(got))
	}
	if got[0].key != "mem:b" || got[1].key != "mem:c" || got[2].key != "doc:a" {
		t.Fatalf("wrong score ordering: %v", []string{got[0].key, got[1].key, got[2].key})
	}
	if len(mergeScoredHints(in, 1)) != 1 {
		t.Fatal("cap not applied")
	}
}

// formatRecallHints renders source tags, scored vs structural (graph) lines,
// and the pull pointers — and stays empty when there's nothing.
func TestFormatRecallHints(t *testing.T) {
	scored := []recallHint{
		{source: "knowledge", label: `"Q3 pricing policy"`, score: 0.88, scored: true, pull: `recall(id="doc:doc-q3")`},
		{source: "memory", label: `"Acme API pagination"`, score: 0.79, scored: true, pull: `recall(id="mem:m1")`},
	}
	graph := []recallHint{
		{source: "graph", label: `"Acme" links to "Project Zeus" (sponsors), 3 total`, pull: `recall_about("Acme")`},
	}
	block := formatRecallHints(nil, scored, graph)
	for _, want := range []string{
		"knowledge - \"Q3 pricing policy\" (0.88) → recall(id=\"doc:doc-q3\")",
		"memory - \"Acme API pagination\" (0.79) → recall(id=\"mem:m1\")",
		`graph - "Acme" links to "Project Zeus" (sponsors), 3 total → recall_about("Acme")`,
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("block missing line %q:\n%s", want, block)
		}
	}
	// The graph line is structural — no "(0.xx)" score attached to it.
	graphLine := block[strings.Index(block, "graph - "):]
	graphLine = graphLine[:strings.IndexByte(graphLine, '\n')]
	if strings.Contains(graphLine, ") (0.") {
		t.Fatalf("graph line should carry no score: %q", graphLine)
	}
	if formatRecallHints(nil, nil, nil) != "" {
		t.Fatal("empty in → empty out")
	}
}

// Auto-promote injects the BODY of very-high-confidence curated hits and excludes
// them from the pointer list; below-promote hits stay pointers.
func TestAutoPromote(t *testing.T) {
	// Score-descending, as the vector search returns them.
	hits := []SearchHit{
		{ReportID: "doc-hi", Title: "Exact match", Score: 0.95, Text: "the full body text to inject"},
		{ReportID: "doc-mid", Title: "Good match", Score: 0.78, Text: "not promoted"},
	}
	excl := map[string]bool{}
	promoted := topPromotable(hits, 0.92, 2, excl)
	if len(promoted) != 1 || promoted[0].ReportID != "doc-hi" {
		t.Fatalf("promote: want [doc-hi], got %+v", promoted)
	}
	if !excl["doc:doc-hi"] {
		t.Fatalf("promoted doc not recorded in exclude set: %v", excl)
	}

	// A high-scoring hit with no body is NOT promotable (nothing to inject).
	if got := topPromotable([]SearchHit{{ReportID: "x", Score: 0.99, Text: ""}}, 0.92, 2, map[string]bool{}); len(got) != 0 {
		t.Fatalf("empty-body hit should not promote: %+v", got)
	}

	// The promoted doc is excluded from pointers; the mid hit remains a pointer.
	ptrs := knowledgeHints(hits, 0.70, excl)
	if len(ptrs) != 1 || ptrs[0].key != "doc:doc-mid" {
		t.Fatalf("want only doc-mid as pointer, got %+v", ptrs)
	}

	// The rendered block carries the body under the promoted header, and the mid
	// hit as a pointer.
	block := formatRecallHints(promoted, ptrs, nil)
	if !strings.Contains(block, "the full body text to inject") {
		t.Fatalf("promoted body missing:\n%s", block)
	}
	if !strings.Contains(block, "Exact match") || !strings.Contains(block, "(0.95)") {
		t.Fatalf("promoted header missing:\n%s", block)
	}
	if !strings.Contains(block, "recall(id=\"doc:doc-mid\")") {
		t.Fatalf("mid pointer missing:\n%s", block)
	}
}

// corpusNames is the knowledge pair a turn would be given, by name.
func corpusNames(turn *chatTurn) string {
	var names []string
	for _, td := range turn.corpusToolDefs() {
		names = append(names, td.Tool.Name)
	}
	return strings.Join(names, " ")
}

// The live failure this signal exists for. agentHasRetrievableContent INFERS a
// corpus from collection attachments; renderRecallHints SEARCHES one. They
// disagreed, and the losing reading was the damaging one: the hint block
// printed document titles and named fetch_knowledge_doc(doc_id=...) as the way to
// read them, while the catalog carried neither tool. The agent reported,
// accurately, that the tool was not in its tool set, and kept reporting it.
//
// A search that came back with documents is proof. It outranks the inference.
func TestASearchThatFoundDocumentsMintsTheKnowledgeTools(t *testing.T) {
	turn, _ := machineTurnFixture(t, residentMachine())
	turn.agent.AttachedCollections = nil
	turn.agent.IngestAttachments = false
	// The memory layers go off too: recall spans them as well as the corpus,
	// so an agent that can still recall its own findings is not the "nothing
	// retrievable" case this test is about.
	turn.agent.DisableInferred = true
	turn.agent.DisableExplicit = true
	if got := corpusNames(turn); got != "" {
		t.Fatalf("fixture should start with nothing retrievable, got %q", got)
	}

	turn.hintedKnowledge = 3 // the recall search found three curated documents
	got := corpusNames(turn)
	// recall fronts knowledge search now; the property is unchanged — a turn
	// whose search found documents must carry the tool that reads them.
	for _, want := range []string{"recall"} {
		if !strings.Contains(got, want) {
			t.Errorf("a turn whose search found documents must carry %q; got %q", want, got)
		}
	}
}

// One-way, and it has to be: recall hints are per-agent opt-in and skip short
// queries, so zero hits means "found nothing OR never looked". It can prove a
// corpus is reachable and must never be read as proof that one is not.
func TestTheHintSignalNeverWithholdsTheKnowledgeTools(t *testing.T) {
	turn, _ := machineTurnFixture(t, residentMachine())
	turn.agent.AttachedCollections = []string{"c-acme"}
	turn.hintedKnowledge = 0 // hints off, or a query too short to run one

	if got := corpusNames(turn); !strings.Contains(got, "recall") {
		t.Errorf("a configured corpus stands on its own without a hint; got %q", got)
	}
}

// The gate the conversational catalog has always applied, unchanged: no corpus
// by either route, no tool. A knowledge tool over an empty corpus invites
// doc_ids the handler must then refuse.
func TestNoCorpusByEitherRouteStillWithholdsTheKnowledgeTools(t *testing.T) {
	turn, _ := machineTurnFixture(t, residentMachine())
	turn.agent.DisableInferred = true
	turn.agent.DisableExplicit = true
	turn.agent.AttachedCollections = nil
	turn.agent.IngestAttachments = false
	turn.hintedKnowledge = 0

	if got := corpusNames(turn); got != "" {
		t.Errorf("nothing retrievable must stay tool-less; got %q", got)
	}
}

// corpusToolDefs is the ONE place the knowledge pair is minted, and this test
// is what keeps it that way.
//
// Three callers need the corpus: the conversational catalog, a machine step,
// and a worker step. Every one of them that hand-rolled it drifted. The step
// path never had the tools at all. The worker path had them and appended them
// UNCONDITIONALLY, skipping the "nothing retrievable" gate the other two
// applied, so a worker on an agent with an empty corpus got a search tool over
// nothing and was invited to compose the doc_ids its handler then refused. It
// also resolved the legacy-vs-unified split in two branches of its own, a
// second copy of a decision that has one home.
//
// A fourth caller will drift the same way. Route it through corpusToolDefs.
func TestOnlyCorpusToolDefsMintsTheKnowledgePair(t *testing.T) {
	allowed := map[string]bool{
		"knowledge.go":      true, // the constructors themselves
		"runner_routing.go": true, // corpusToolDefs: the one gate
		"unified_memory.go": true, // reuses the def's HANDLER for a drill-down; exposes no tool
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || allowed[name] {
			continue
		}
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		// searchKnowledgeToolDef is gone with the legacy surface; the fetch
		// def survives because recall(id="doc:...") uses its handler, so it is
		// still worth guarding against a second caller building it directly.
		for _, ctor := range []string{"fetchKnowledgeDocToolDef()"} {
			if strings.Contains(string(body), ctor) {
				t.Errorf("%s builds the knowledge pair directly (%s). Call corpusToolDefs instead, "+
					"or the empty-corpus gate and the memory-mode split drift again.", name, ctor)
			}
		}
	}
}

// An id a hint names is one the turn was given, so recall fetches it instead
// of refusing it as invented: the hint block rides on the user turn, which the
// saved conversation recall checks against does not hold. Its pull counts as
// acting on the hint, for a finding as for a document.
func TestAHintedIDIsOneRecallWillFetch(t *testing.T) {
	turn := &chatTurn{agent: AgentRecord{ID: "a1"}}
	mem := memoryHints([]SearchHit{{ReportID: "m1", Title: "Acme API pagination", Score: 0.79}}, 0.70)
	turn.recordRecallHints(nil, mem, nil)
	if !turn.recallIDWasIssued("mem:m1") {
		t.Error("a hinted finding's id should count as given to the turn")
	}
	if turn.recallIDWasIssued("mem:m2") {
		t.Error("an id no hint named must still read as invented")
	}
	turn.hintedDocIDsMu.Lock()
	hinted := turn.hintedDocIDs["m1"]
	turn.hintedDocIDsMu.Unlock()
	if !hinted {
		t.Error("a pull of the hinted finding should count as acting on the hint")
	}
}

// The memory verbs reach the catalog once. corpusToolDefs returns them for an
// agent with any memory layer, and the same condition appended them again.
func TestTheMemoryToolsAreInTheCatalogOnce(t *testing.T) {
	turn, _ := machineTurnFixture(t, residentMachine())
	if !turn.hasAnyMemoryLayer() {
		t.Fatal("fixture should have a memory layer")
	}
	counts := map[string]int{}
	for _, td := range turn.frameworkConversationalTools(&ToolSession{}) {
		counts[td.Tool.Name]++
	}
	for _, name := range []string{"remember", "recall", "forget"} {
		if counts[name] != 1 {
			t.Errorf("%s is in the catalog %d times", name, counts[name])
		}
	}
}

// A turn that names something carries what the graph records about it, not a
// pointer to it: asked how a person's companies were doing, an agent answered
// that one was private, from training, while its graph, one link from the
// person, recorded its stock listing. The facts run both ways from the entity,
// since "Acme belongs to Robin" is stored on Acme's side, and reach one step
// further, to the things it links to.
func TestANamedEntityBringsItsRecordedFacts(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	ns := factsNamespace("a1")
	robin, _ := UpsertGraphEntity(db, ns, "person", "Robin", nil, nil)
	acme, _ := UpsertGraphEntity(db, ns, "org", "Acme", nil, map[string]string{"status": "public"})
	exchange, _ := UpsertGraphEntity(db, ns, "org", "the Exchange", nil, nil)
	ticker, _ := UpsertGraphEntity(db, ns, "thing", "ACMX", nil, nil)
	LinkGraphEdge(db, ns, acme.ID, "belongs_to", robin.ID, "", false)
	LinkGraphEdge(db, ns, acme.ID, "listed_on", exchange.ID, "", false)
	LinkGraphEdge(db, ns, acme.ID, "traded_under_ticker", ticker.ID, "", false)
	UpsertGraphEntity(db, ns, "thing", "Elsewhere", nil, nil) // named nowhere, linked to nothing

	turn := &chatTurn{agent: AgentRecord{ID: "a1"}, udb: db}
	hints := turn.graphBridgeHints("how are Robin's companies doing", recallGraphMax)
	if len(hints) != 1 || hints[0].label != "Robin (person)" {
		t.Fatalf("hints: %+v", hints)
	}
	facts := strings.Join(hints[0].facts, "\n")
	for _, want := range []string{"Acme belongs to Robin", "Acme listed on the Exchange", "Acme traded under ticker ACMX", "Acme status: public"} {
		if !strings.Contains(facts, want) {
			t.Errorf("missing %q in:\n%s", want, facts)
		}
	}
	block := formatRecallHints(nil, nil, hints)
	if !strings.Contains(block, "[known facts:") || !strings.Contains(block, "outranks what you remember from training") ||
		!strings.Contains(block, "  - Acme listed on the Exchange") {
		t.Errorf("the facts are not carried in the block:\n%s", block)
	}
	if strings.Contains(block, "[recall hints:") {
		t.Errorf("a graph hint with facts also went out as a pointer:\n%s", block)
	}

	// Bounded: an entity linked to many things carries its cap, not the graph.
	for i := 0; i < 30; i++ {
		n, _ := UpsertGraphEntity(db, ns, "thing", fmt.Sprintf("Widget %d", i), nil, nil)
		LinkGraphEdge(db, ns, robin.ID, "owns", n.ID, "", false)
	}
	if got := graphFactLines(db, ns, robin, recallGraphFacts, recallGraphNeighbors); len(got) > recallGraphFacts {
		t.Errorf("%d facts, over the cap of %d", len(got), recallGraphFacts)
	}
	// Something named with nothing recorded about it carries nothing.
	if h := turn.graphBridgeHints("anything Elsewhere?", recallGraphMax); len(h) != 0 {
		t.Errorf("an entity with nothing recorded was carried: %+v", h)
	}
}

// A knowledge hint says when its document was saved, as a pointer and as a
// body carried in whole, so a passage written before something changed reads
// as old rather than as what is true now.
func TestAKnowledgeHintIsDated(t *testing.T) {
	saved := time.Now().AddDate(-1, -2, 0)
	hit := SearchHit{ReportID: "d1", Title: "Launch market notes", Text: "Acme is privately held.", Score: 0.9, Date: saved.Format(time.RFC3339)}
	want := "(saved " + saved.Format("2006-01-02") + ")"
	ptrs := knowledgeHints([]SearchHit{hit}, 0.5, nil)
	if len(ptrs) != 1 || !strings.Contains(ptrs[0].label, want) {
		t.Errorf("pointer label: %+v", ptrs)
	}
	if block := formatRecallHints([]SearchHit{hit}, nil, nil); !strings.Contains(block, want) {
		t.Errorf("a promoted body is not dated:\n%s", block)
	}
	undated := hit
	undated.Date = ""
	if ptrs := knowledgeHints([]SearchHit{undated}, 0.5, nil); len(ptrs) != 1 || strings.Contains(ptrs[0].label, "saved") {
		t.Errorf("an undated hit gained a date: %+v", ptrs)
	}
}

// A graph fact says where it came from, so one saved with nothing behind it
// does not read like one the user stated, and two values for one relationship
// sit on one line rather than reading as two facts. A card's power draw saved
// from an answer given from memory sat beside nothing that marked it, and was
// repeated as what the graph knew.
func TestAGraphFactSaysWhereItCameFrom(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	ns := factsNamespace("a1")
	when := time.Date(2026, 11, 30, 9, 0, 0, 0, time.Local)
	card, _ := UpsertGraphEntity(db, ns, "thing", "Card X", nil, nil)
	low, _ := UpsertGraphEntity(db, ns, "thing", "350W", nil, nil)
	high, _ := UpsertGraphEntity(db, ns, "thing", "575W", nil, nil)
	maker, _ := UpsertGraphEntity(db, ns, "org", "Maker", nil, nil)
	robin, _ := UpsertGraphEntity(db, ns, "person", "Robin", nil, nil)
	LinkGraphEdgeP(db, ns, card.ID, "has_power_draw_of", low.ID, "", false, MemoryProvenance{Source: MemSourceObserved, AsOf: when})
	LinkGraphEdgeP(db, ns, card.ID, "has_power_draw_of", high.ID, "", false, MemoryProvenance{Source: MemSourceUserStated, AsOf: when})
	LinkGraphEdgeP(db, ns, card.ID, "made_by", maker.ID, "", false, MemoryProvenance{Source: MemSourceRetrieved, AsOf: when})
	LinkGraphEdge(db, ns, robin.ID, "owns", card.ID, "", false)

	facts := strings.Join(graphFactLines(db, ns, card, recallGraphFacts, recallGraphNeighbors), "\n")
	for _, want := range []string{
		"Card X has power draw of, 2 values: ",
		"350W (picked up in conversation, 2026-11-30, unconfirmed)",
		"575W (the user said, 2026-11-30)",
		"Card X made by Maker (read in a source, 2026-11-30)",
		"Robin owns Card X (no source recorded)",
	} {
		if !strings.Contains(facts, want) {
			t.Errorf("missing %q in:\n%s", want, facts)
		}
	}
	if strings.Count(facts, "has power draw of") != 1 {
		t.Errorf("two values for one relationship are two lines:\n%s", facts)
	}
	block := formatRecallHints(nil, nil, []recallHint{{source: "graph", label: "Card X (thing)", facts: strings.Split(facts, "\n")}})
	for _, want := range []string{"treat it as a lead and check it before you state it as fact", "say so or ask which is current"} {
		if !strings.Contains(block, want) {
			t.Errorf("the block does not say how to weigh a fact (%q):\n%s", want, block)
		}
	}
	// recall_about says the same.
	if got := renderGraphRecall(db, ns, card, 1); !strings.Contains(got, "350W (picked up in conversation, 2026-11-30, unconfirmed)") {
		t.Errorf("recall_about does not say where a fact came from:\n%s", got)
	}
}

// The whole hint phase carries the graph's part, which runs beside the
// searches: a message naming an entity the graph knows comes back with its
// facts in the block, with no corpus at all to search.
func TestTheHintBlockCarriesTheGraphPart(t *testing.T) {
	saved := VectorDB
	VectorDB = &DBase{Store: kvlite.MemStore()}
	InvalidateChunkCache()
	t.Cleanup(func() { VectorDB = saved; InvalidateChunkCache() })
	db := (&DBase{Store: kvlite.MemStore()}).Sub("user:u")
	ns := factsNamespace("a1")
	robin, _ := UpsertGraphEntity(db, ns, "person", "Robin", nil, nil)
	acme, _ := UpsertGraphEntity(db, ns, "org", "Acme", nil, nil)
	LinkGraphEdge(db, ns, acme.ID, "belongs_to", robin.ID, "", false)
	turn := &chatTurn{app: &OrchestrateApp{AppCore: AppCore{DB: db}}, agent: AgentRecord{ID: "a1", RecallHints: true}, udb: db, user: "u", ctx: context.Background()}
	block := turn.renderRecallHints("how are Robin's companies doing these days")
	if !strings.Contains(block, "Acme belongs to Robin") {
		t.Errorf("the block lost the graph's part:\n%s", block)
	}
}
