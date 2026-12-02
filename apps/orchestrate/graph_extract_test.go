package orchestrate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// fakeChat is a FactChatFunc that returns canned content, standing in for the
// worker LLM so extraction can be tested without a model.
func fakeChat(content string) FactChatFunc {
	return func(ctx context.Context, msgs []Message, opts ...ChatOption) (*Response, error) {
		return &Response{Content: content}, nil
	}
}

// searched is a turn's read: a web search called and answered, which is what
// lets the assistant's half of that turn into a fold's extraction.
func searched(id string) []Message {
	return []Message{
		{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Name: "web_search"}}},
		{Role: "tool", ToolResults: []ToolResult{{ID: id, Content: "results"}}},
	}
}

// fold joins messages and the reads between them into one batch.
func fold(parts ...[]Message) []Message {
	var out []Message
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// TestJudgeGraphTriples: canned JSON parses into triples; malformed or empty
// inputs fail safe to nil so nothing gets written.
func TestJudgeGraphTriples(t *testing.T) {
	got := judgeGraphTriples(fakeChat(`[{"subject":"A","subject_kind":"person","relation":"knows","object":"B","object_kind":"person"}]`), "A knows B")
	if len(got) != 1 || got[0].Subject != "A" || got[0].Relation != "knows" || got[0].Object != "B" {
		t.Fatalf("parse failed: %+v", got)
	}
	if got := judgeGraphTriples(fakeChat("sorry, no JSON here"), "x"); got != nil {
		t.Fatalf("malformed reply must yield nil, got %+v", got)
	}
	if got := judgeGraphTriples(fakeChat("[]"), "   "); got != nil {
		t.Fatalf("empty text must yield nil (no chat)")
	}
}

// TestExtractGraphFromText: valid triples become graph edges stamped user-stated
// (the text has no assistant half, so only the user spoke);
// entities alias-merge by name; empty/self-loop triples are skipped.
func TestExtractGraphFromText(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	ns := "test-ns"
	chat := fakeChat(`[
		{"subject":"Dale","subject_kind":"person","relation":"owns","object":"Hansel","object_kind":"thing"},
		{"subject":"Dale","subject_kind":"person","relation":"lives in","object":"Santa Cruz","object_kind":"place"},
		{"subject":"","relation":"x","object":"y"},
		{"subject":"Loop","relation":"is","object":"Loop"}
	]`)

	n := extractGraphFromText(db, ns, "Dale owns Hansel and lives in Santa Cruz.", chat)
	if n != 2 {
		t.Fatalf("expected 2 edges (empty + self-loop skipped), got %d", n)
	}

	dale, ok := FindGraphEntity(db, ns, "Dale")
	if !ok {
		t.Fatal("Dale entity not created")
	}
	edges := GraphEdgesFrom(db, ns, dale.ID)
	if len(edges) != 2 {
		t.Fatalf("expected 2 edges from Dale (alias-merged to one node), got %d", len(edges))
	}
	for _, e := range edges {
		if e.Source != MemSourceUserStated {
			t.Errorf("extracted edge %q should be Source=user-stated, got %v", e.Rel, e.Source)
		}
	}
}

// TestFoldUserText: the fold extraction input is the USER turns of the batch
// both sides, each labelled, whitespace-only messages skipped, and capped.
func TestFoldExtractTextShape(t *testing.T) {
	folded := fold(
		[]Message{{Role: "user", Content: "Dale owns a dog named Hansel."}}, searched("c1"),
		[]Message{{Role: "assistant", Content: "Noted — Hansel the dog."}},
		[]Message{{Role: "user", Content: "  Dale works at Acme.  "}}, searched("c2"),
		[]Message{{Role: "assistant", Content: "Got it."},
			{Role: "user", Content: "   "}}, // whitespace-only → skipped
	)
	got := foldExtractText(folded)
	want := "USER SAID:\nDale owns a dog named Hansel.\nDale works at Acme.\n\nASSISTANT SAID:\nNoted — Hansel the dog.\nGot it."
	if got != want {
		t.Fatalf("foldExtractText =\n%q\nwant\n%q", got, want)
	}
	if foldExtractText(nil) != "" {
		t.Fatal("empty batch should yield empty string")
	}

	// Cap: a very long user turn is truncated to the max, and leaves no room
	// for the assistant half.
	big := strings.Repeat("x", foldExtractMaxChars+500)
	got = foldExtractText([]Message{{Role: "user", Content: big}})
	if !strings.HasPrefix(got, "USER SAID:\n") {
		t.Fatalf("expected the user label, got %.20q", got)
	}
	// The budget covers the ASSEMBLED string, labels included — it exists so
	// the worker prompt cannot blow up, and a cap measuring only the content
	// is one the labels walk straight past.
	if len(got) > foldExtractMaxChars {
		t.Fatalf("assembled input outgrew its budget: %d > %d", len(got), foldExtractMaxChars)
	}
	if len(got) < foldExtractMaxChars-64 {
		t.Fatalf("the user half should fill the budget, got %d", len(got))
	}
}

// TestMaybeExtractGraphShortCircuits: the synchronous guards (gate off, text too
// short) write nothing and never spawn the background pass.
func TestMaybeExtractGraphShortCircuits(t *testing.T) {
	longText := "Dale owns a dog named Hansel and works at Acme in Santa Cruz."
	triples := `[{"subject":"Dale","relation":"owns","object":"Hansel"}]`

	// Gate off → nothing, even with valid long text.
	off := &DBase{Store: kvlite.MemStore()}
	off.Set(WebTable, TunableGraphExtract, float64(0))
	SetTunablesDB(off)
	db1 := &DBase{Store: kvlite.MemStore()}
	maybeExtractGraph(db1, "ns", longText, fakeChat(triples))
	if ents := ListGraphEntities(db1, "ns"); len(ents) != 0 {
		SetTunablesDB(nil)
		t.Fatalf("gate off must write nothing, got %d entities", len(ents))
	}

	// Gate on but text below the length floor → nothing (no goroutine).
	on := &DBase{Store: kvlite.MemStore()}
	on.Set(WebTable, TunableGraphExtract, float64(1))
	SetTunablesDB(on)
	db2 := &DBase{Store: kvlite.MemStore()}
	maybeExtractGraph(db2, "ns", "hi", fakeChat(triples))
	if ents := ListGraphEntities(db2, "ns"); len(ents) != 0 {
		SetTunablesDB(nil)
		t.Fatalf("too-short text must write nothing, got %d entities", len(ents))
	}
	SetTunablesDB(nil)
}

// TestFoldUserTextRuneSafe: the fold-extraction cap must cut on a rune
// boundary — a byte-index slice could split a UTF-8 sequence and hand the
// worker prompt an invalid trailing byte.
func TestFoldUserTextRuneSafe(t *testing.T) {
	long := "a" + strings.Repeat("€", 4000) // 3-byte rune, misaligned by the leading ascii byte
	out := foldExtractText([]Message{{Role: "user", Content: long}})
	if len(out) > foldExtractMaxChars {
		t.Fatalf("cap not applied: %d bytes", len(out))
	}
	if !utf8.ValidString(out) {
		t.Fatal("cap split a UTF-8 sequence")
	}
}

// Automatic extraction writes into an agent's graph only where inferred memory
// may accumulate, and files entities, not code. Both checks hold whatever the
// extractor returns.

func TestGraphExtractionKeepsToTheMemorySwitches(t *testing.T) {
	for _, c := range []struct {
		name         string
		agent        AgentRecord
		keepsNothing bool
		want         bool
	}{
		{"an ordinary conversation", AgentRecord{}, false, true},
		{"an agent with inferred memory off", AgentRecord{DisableInferred: true}, false, false},
		{"an incognito session or a Clean turn", AgentRecord{}, true, false},
		{"both", AgentRecord{DisableInferred: true}, true, false},
	} {
		if got := graphExtractAllowed(c.agent, c.keepsNothing); got != c.want {
			t.Errorf("%s: allowed = %v, want %v", c.name, got, c.want)
		}
	}
}

// Every place that runs an extraction asks the rule first, so a new caller
// cannot write into a graph the switches say keeps nothing.
func TestEveryExtractionCallerAsksTheRule(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	callers := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(b), "\n")
		for i, l := range lines {
			trimmed := strings.TrimSpace(l)
			if strings.HasPrefix(trimmed, "func ") || strings.HasPrefix(trimmed, "//") {
				continue
			}
			if !strings.Contains(l, "maybeExtractGraph(") && !strings.Contains(l, "extractGraphFromFold(") {
				continue
			}
			callers++
			asked := false
			for j := i - 1; j >= 0 && j >= i-3; j-- {
				if strings.Contains(lines[j], "graphExtractAllowed(") {
					asked = true
				}
			}
			if !asked {
				t.Errorf("%s:%d runs an extraction without asking graphExtractAllowed first", f, i+1)
			}
		}
	}
	if callers < 2 {
		t.Errorf("found %d extraction callers, want the per-turn one and the fold one", callers)
	}
}

func TestCodeShapedNamesAreNotEntities(t *testing.T) {
	for _, code := range []string{"operator_tools.go", "main.go", "tune_graph_cap", "/api/send", "RunAgentLoop()", "x=1", "`ls -la`", `C:\temp`} {
		if !graphNameLooksLikeCode(code) {
			t.Errorf("%q should not be filed as an entity", code)
		}
	}
	for _, name := range []string{"Santa Cruz", "Hansel", "ARC Raiders", "Robin Vale", "Dr. Smith", "U.S.", "St.Louis", "Moltbook"} {
		if graphNameLooksLikeCode(name) {
			t.Errorf("%q is a name, and was taken for code", name)
		}
	}
}

func TestExtractionFilesEntitiesNotCode(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	ns := "test-ns"
	chat := fakeChat(`[
		{"subject":"Robin","subject_kind":"person","relation":"owns","object":"Hansel","object_kind":"thing"},
		{"subject":"Robin","subject_kind":"person","relation":"edited","object":"operator_tools.go","object_kind":"thing"},
		{"subject":"tune_graph_cap","subject_kind":"thing","relation":"limits","object":"Robin","object_kind":"person"}
	]`)
	if n := extractGraphFromText(db, ns, "Robin owns Hansel and edited operator_tools.go.", chat); n != 1 {
		t.Fatalf("want only the pet filed, %d edge(s) written", n)
	}
	if _, ok := FindGraphEntity(db, ns, "operator_tools.go"); ok {
		t.Error("a file name was filed as an entity")
	}
	if _, ok := FindGraphEntity(db, ns, "Hansel"); !ok {
		t.Error("a named pet was not filed")
	}
}

// Reading only the user's half was reading the wrong half: in an assistant that
// investigates, the user asks and the ANSWER carries the entities. The graph
// stayed empty while the conversation was full of what it exists to hold.

func TestFoldExtractReadsBothSides(t *testing.T) {
	got := foldExtractText(fold(
		[]Message{{Role: "user", Content: "why did the node-7 host fail to start?"}}, searched("c1"),
		[]Message{{Role: "assistant", Content: "node-7 runs the batch service with ten workers."}},
	))
	if !strings.Contains(got, "node-7 host fail") {
		t.Errorf("the user's half must survive: %q", got)
	}
	if !strings.Contains(got, "runs the batch service") {
		t.Errorf("the assistant's half is where the entities are: %q", got)
	}
}

// Who said it decides whether it is a fact, so the judge has to be able to tell.
func TestFoldExtractLabelsTheSpeakers(t *testing.T) {
	got := foldExtractText(fold(
		[]Message{{Role: "user", Content: "what runs there?"}}, searched("c1"),
		[]Message{{Role: "assistant", Content: "the batch service, ten workers."}},
	))
	if !strings.Contains(got, "USER SAID:") || !strings.Contains(got, "ASSISTANT SAID:") {
		t.Errorf("both sides must be attributed: %q", got)
	}
	if strings.Index(got, "USER SAID:") > strings.Index(got, "ASSISTANT SAID:") {
		t.Errorf("the user's half goes first: %q", got)
	}
}

// Tool messages are raw capture — log lines and dumps, where a triple is as
// likely to come from example output as from a fact about this deployment.
func TestFoldExtractSkipsToolOutput(t *testing.T) {
	got := foldExtractText([]Message{
		{Role: "user", Content: "check the config"},
		{Role: "tool", Content: "SERVER_NAME=example.internal OWNER=acme-corp"},
	})
	if strings.Contains(got, "acme-corp") {
		t.Errorf("tool output must not reach the extractor: %q", got)
	}
}

// One assistant turn can outrun every user message in a fold combined, so
// appending in message order would let a single answer push the conversation
// out of the window. The verbose half is the one that gets cut.
func TestTheAssistantHalfIsWhatGetsTruncated(t *testing.T) {
	user := "which node?"
	got := foldExtractText(fold(
		[]Message{{Role: "user", Content: user}}, searched("c1"),
		[]Message{{Role: "assistant", Content: strings.Repeat("x", foldExtractMaxChars*2)}},
	))
	if !strings.Contains(got, user) {
		t.Error("the user's half must survive a long reply")
	}
	if len(got) > foldExtractMaxChars+len("USER SAID:\n\nASSISTANT SAID:\n")+len(user)+2 {
		t.Errorf("the input outgrew its budget: %d bytes", len(got))
	}
}

// The live-turn path labels the same way, so the judge reads one shape whether
// a relationship is caught on the turn or later when it folds.
func TestTurnExtractTextMatchesTheFoldShape(t *testing.T) {
	got := turnExtractText("why did it fail?", &Response{Content: "node-7 runs the batch service."}, true)
	if !strings.Contains(got, "USER SAID:") || !strings.Contains(got, "ASSISTANT SAID:") {
		t.Errorf("the live turn must be attributed like a fold: %q", got)
	}
	// No reply: degrades to exactly what this path passed before.
	if got := turnExtractText("just the question", nil, true); got != "just the question" {
		t.Errorf("a turn with no reply should pass the user text alone, got %q", got)
	}
	if got := turnExtractText("q", &Response{Content: "   "}, true); got != "q" {
		t.Errorf("an empty reply should not add a label, got %q", got)
	}
}

// The judge decides what is a fact, so it has to be told the labels mean
// different things — otherwise a hypothesis the assistant was still testing
// becomes an edge.
func TestTheJudgeIsToldNotToPromoteSpeculation(t *testing.T) {
	body, err := os.ReadFile("graph_extract.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(body)
	for _, want := range []string{"USER SAID", "ASSISTANT SAID", "ASSERTS", "hedged"} {
		if !strings.Contains(src, want) {
			t.Errorf("the extraction rules must mention %q: they decide whether a guess becomes an edge", want)
		}
	}
}

// An answer from training is not a fact. A turn that ran no tool once gave a
// graphics card's power draw from memory, the extractor filed it, and later
// turns repeated it as what the graph knew. The assistant's half goes in only
// once its turn read something past the agent's own memory and got an answer.
func TestAnAnswerFromMemoryIsNotFiled(t *testing.T) {
	user := []Message{{Role: "user", Content: "how much power does the card draw?"}}
	reply := []Message{{Role: "assistant", Content: "The card draws 350W."}}
	cases := []struct {
		name  string
		batch []Message
		kept  bool
	}{
		{"no tool ran", fold(user, reply), false},
		{"only its own memory", fold(user, []Message{
			{Role: "assistant", ToolCalls: []ToolCall{{ID: "m1", Name: "recall"}}},
			{Role: "tool", ToolResults: []ToolResult{{ID: "m1", Content: "noted earlier"}}}}, reply), false},
		{"the search failed", fold(user, []Message{
			{Role: "assistant", ToolCalls: []ToolCall{{ID: "s1", Name: "web_search"}}},
			{Role: "tool", ToolResults: []ToolResult{{ID: "s1", Content: "timeout", IsError: true}}}}, reply), false},
		{"said before the search answered", fold(user, []Message{
			{Role: "assistant", Content: "The card draws 350W.", ToolCalls: []ToolCall{{ID: "s1", Name: "web_search"}}},
			{Role: "tool", ToolResults: []ToolResult{{ID: "s1", Content: "results"}}}}), false},
		{"a search answered", fold(user, searched("s1"), reply), true},
		// A read belongs to its turn: the next question starts over.
		{"a read in an earlier turn", fold(user, searched("s1"),
			[]Message{{Role: "user", Content: "and the other card?"}}, reply), false},
	}
	for _, c := range cases {
		got := foldExtractText(c.batch)
		if strings.Contains(got, "ASSISTANT SAID:") != c.kept {
			t.Errorf("%s: assistant half kept=%v, want %v: %q", c.name, !c.kept, c.kept, got)
		}
	}
	// The earlier turn's reply is kept; the later one, which read nothing, is not.
	got := foldExtractText(fold(user, searched("s1"), []Message{{Role: "assistant", Content: "It draws 575W."}},
		[]Message{{Role: "user", Content: "and the other card?"}, {Role: "assistant", Content: "That one draws 350W."}}))
	if !strings.Contains(got, "575W") || strings.Contains(got, "350W") {
		t.Errorf("a read carried past its turn: %q", got)
	}

	// The live turn: its reply goes in only when the turn read something.
	if got := turnExtractText("how much power?", &Response{Content: "The card draws 350W."}, false); got != "how much power?" {
		t.Errorf("a reply from memory reached the extractor: %q", got)
	}
	turn := &chatTurn{}
	if turn.readPastMemory() {
		t.Error("a turn with no calls read something")
	}
	turn.toolCalls = []toolCallRecord{{Name: "recall"}, {Name: "web_search", Err: "timeout"}, {Name: "approve", Framework: true}}
	if turn.readPastMemory() {
		t.Error("memory, a failed call or a framework record counted as a read")
	}
	turn.toolCalls = append(turn.toolCalls, toolCallRecord{Name: "fetch_url"})
	if !turn.readPastMemory() {
		t.Error("a page that answered did not count as a read")
	}
}

// Each extracted edge records who said it: the user's statements as theirs,
// the assistant's as read in a source (it is only there when its turn read
// something), and one the extractor did not attribute as observed, which the
// recall hint shows as unconfirmed.
func TestAnExtractedEdgeRecordsWhoSaidIt(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	ns := "test-ns"
	chat := fakeChat(`[
		{"subject":"Dale","subject_kind":"person","relation":"owns","object":"Hansel","object_kind":"thing","said_by":"user"},
		{"subject":"Acme","subject_kind":"org","relation":"based in","object":"Berlin","object_kind":"place","said_by":"assistant"},
		{"subject":"Robin","subject_kind":"person","relation":"works at","object":"Acme","object_kind":"org"}
	]`)
	text := labelledExtractInput("Dale owns Hansel.", "Acme is based in Berlin, and Robin works at Acme.")
	if n := extractGraphFromText(db, ns, text, chat); n != 3 {
		t.Fatalf("wrote %d edges, want 3", n)
	}
	want := map[string]MemSource{"Dale": MemSourceUserStated, "Acme": MemSourceRetrieved, "Robin": MemSourceObserved}
	for name, src := range want {
		e, _ := FindGraphEntity(db, ns, name)
		edges := GraphEdgesFrom(db, ns, e.ID)
		if len(edges) != 1 || edges[0].Source != src {
			t.Errorf("%s's edge: %+v, want source %v", name, edges, src)
		}
	}
	// No assistant half: whatever the extractor says, only the user spoke.
	db2 := &DBase{Store: kvlite.MemStore()}
	extractGraphFromText(db2, ns, "Acme is based in Berlin.", fakeChat(`[{"subject":"Acme","relation":"based in","object":"Berlin","said_by":"assistant"}]`))
	e, _ := FindGraphEntity(db2, ns, "Acme")
	if edges := GraphEdgesFrom(db2, ns, e.ID); len(edges) != 1 || edges[0].Source != MemSourceUserStated {
		t.Errorf("with only the user speaking: %+v", edges)
	}
	// The judge is asked who said each one.
	src := mustRead(t, "graph_extract.go")
	if !strings.Contains(src, `"said_by"}`) || !strings.Contains(src, `said_by is who stated it`) {
		t.Error("the judge is not asked who said each relationship")
	}
}
