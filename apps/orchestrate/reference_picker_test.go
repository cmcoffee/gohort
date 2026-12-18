package orchestrate

// The Sources picker. Its job is to make an attachment visible and
// editable without going through Builder, so the tests here are about
// the two ways that fails quietly: a button wired to nothing, and a save
// that round-trips into a different shape than the one the agent reads.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appagents"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/snugforge/kvlite"
)

// newTestOrchestrate stands up an app with a real logged-in user, since
// every route here goes through RequireUser.
func newTestOrchestrate(t *testing.T) (*OrchestrateApp, Database, string) {
	t.Helper()
	root := &DBase{Store: kvlite.MemStore()}
	adb := &DBase{Store: kvlite.MemStore()}
	// alice builds: what she imports lands where she keeps it.
	adb.Set(AuthTable, "user:alice", AuthUser{Username: "alice", Apps: []string{"/orchestrate", "/apps", "/extensions", "/knowledge"}})
	prev := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prev })
	token = AuthCreateSession(adb, "alice")
	// The running app sets orchestrateBaseDB = T.DB at web-init (orchestrate.go),
	// and the free functions that resolve a per-user record read it. A test that
	// left it nil exercised a different store than production does — which is how
	// pipelineExists came to be written against RootDB, a DIFFERENT bucket from
	// the one pipelines are saved in, and pass its test anyway.
	prevBase := orchestrateBaseDB
	orchestrateBaseDB = root
	t.Cleanup(func() { orchestrateBaseDB = prevBase })
	return &OrchestrateApp{AppCore: AppCore{DB: root}}, UserDB(root, "alice"), "alice"
}

// token is the session cookie newTestOrchestrate minted, carried to
// asUser so requests arrive authenticated.
var token string

func asUser(r *http.Request, user string) *http.Request {
	r.AddCookie(&http.Cookie{Name: "gohort_session", Value: token})
	return r
}

// fakeRefSource stands in for a producer app (a file store, servitor).
// It implements ReferenceToolProvider because the tools are the point:
// an attachment that mints no named tools is an attachment nobody can
// ask the agent to use.
type fakeRefSource struct{ kind, label string }

func (f fakeRefSource) Kind() string  { return f.kind }
func (f fakeRefSource) Label() string { return f.label }
func (f fakeRefSource) List(user string) []ReferenceItem {
	return []ReferenceItem{{ID: "prod", Name: "Prod logs", Desc: "Nightly capture."}}
}
func (f fakeRefSource) Fetch(ctx context.Context, user, itemID, query string) string { return "" }
func (f fakeRefSource) ItemTools(user, itemID string) []AgentToolDef {
	return []AgentToolDef{
		{Tool: Tool{Name: "search_prod_logs"}},
		{Tool: Tool{Name: "read_prod_file"}},
	}
}

func TestSourcesModal_ToolbarEntryAndHandlerAgree(t *testing.T) {
	page, err := os.ReadFile("page_chat.go")
	if err != nil {
		t.Fatalf("read page: %v", err)
	}
	assets, err := os.ReadFile("assets/web_assets.html")
	if err != nil {
		t.Fatalf("read assets: %v", err)
	}
	const action = "orchestrate_sources_modal"
	if !strings.Contains(string(page), `URL: "`+action+`"`) {
		t.Errorf("no toolbar entry points at %s — the modal is unreachable", action)
	}
	if !strings.Contains(string(assets), `uiRegisterClientAction('`+action+`'`) {
		t.Errorf("%s is named by the toolbar but never registered — the button would do nothing", action)
	}
	// It must post to its own endpoint, not the agent record: a picker
	// showing one field that POSTs a whole record clobbers what it never
	// loaded.
	if !strings.Contains(string(assets), "post_to: 'api/reference-sources?'") {
		t.Error("the picker should save through /api/reference-sources")
	}
}

// The handle the picker stores has to be the same handle the tool
// documents. Two spellings for one concept is how an attachment made in
// the UI reads as absent to the agent.
func TestReferenceRefRoundTrips(t *testing.T) {
	sel := ReferenceSelection{Kind: "files", ItemID: "prod"}
	back, ok := ParseReferenceRef(sel.Ref())
	if !ok || back != sel {
		t.Fatalf("%q did not round-trip: %+v ok=%v", sel.Ref(), back, ok)
	}
	// Guides' older double-colon form still parses, and an item id
	// containing a colon survives the single-colon form.
	if got, ok := ParseReferenceRef("system::abc"); !ok || got.Kind != "system" || got.ItemID != "abc" {
		t.Errorf("double-colon form broke: %+v ok=%v", got, ok)
	}
	if got, ok := ParseReferenceRef("mcp:server:tool"); !ok || got.Kind != "mcp" || got.ItemID != "server:tool" {
		t.Errorf("split should take the FIRST colon: %+v ok=%v", got, ok)
	}
	for _, bad := range []string{"", "files", ":prod", "files:", "  "} {
		if _, ok := ParseReferenceRef(bad); ok {
			t.Errorf("%q should not parse", bad)
		}
	}
}

// The record has always stored objects while the agent tool has always
// documented strings. Nothing posted the field over HTTP until this
// picker, so the mismatch was invisible; a recipe or a Builder-authored
// body using the documented form must not 400 the whole save.
func TestAttachedSourcesAcceptsEitherShape(t *testing.T) {
	var rec struct {
		AttachedSources ReferenceSelections `json:"attached_sources"`
	}
	if err := json.Unmarshal([]byte(`{"attached_sources":["files:prod","system::abc"]}`), &rec); err != nil {
		t.Fatalf("string form rejected: %v", err)
	}
	if len(rec.AttachedSources) != 2 || rec.AttachedSources[0].ItemID != "prod" {
		t.Fatalf("string form decoded wrong: %+v", rec.AttachedSources)
	}
	rec.AttachedSources = nil
	if err := json.Unmarshal([]byte(`{"attached_sources":[{"kind":"files","item_id":"prod"}]}`), &rec); err != nil {
		t.Fatalf("object form rejected: %v", err)
	}
	if len(rec.AttachedSources) != 1 || rec.AttachedSources[0].Kind != "files" {
		t.Fatalf("object form decoded wrong: %+v", rec.AttachedSources)
	}
	// One malformed entry drops itself rather than the whole save, and
	// duplicates collapse — a picker can submit the same handle twice if
	// two option rows resolve to one item.
	rec.AttachedSources = nil
	if err := json.Unmarshal([]byte(`{"attached_sources":["files:prod","garbage","files:prod"]}`), &rec); err != nil {
		t.Fatalf("mixed list rejected: %v", err)
	}
	if len(rec.AttachedSources) != 1 {
		t.Fatalf("expected one surviving selection, got %+v", rec.AttachedSources)
	}
}

// The option rows must name the tools each attachment mints. This is the
// answer to "I attached it and the agent has no idea what I'm talking
// about": the tool is called search_prod_logs and nothing else in the UI
// ever says so.
func TestSourceRowNamesTheToolsItAdds(t *testing.T) {
	RegisterReferenceSource(fakeRefSource{kind: "testfiles", label: "Test files"})
	desc := refPickerDesc(ReferenceItem{ID: "prod", Desc: "Nightly capture."}, ReferenceItemTools("u", "testfiles", "prod"))
	if !strings.Contains(desc, "search_prod_logs") || !strings.Contains(desc, "read_prod_file") {
		t.Errorf("row does not name the minted tools: %q", desc)
	}
	if !strings.Contains(desc, "Nightly capture.") {
		t.Errorf("row dropped the item's own description: %q", desc)
	}
}

func TestReferenceSourcesEndpointReadsAndWrites(t *testing.T) {
	RegisterReferenceSource(fakeRefSource{kind: "testfiles", label: "Test files"})
	app, udb, user := newTestOrchestrate(t)
	rec := AgentRecord{ID: "a1", Name: "Investigator", OrchestratorPrompt: "You investigate."}
	saveAgent(udb, rec)

	get := httptest.NewRequest("GET", "/api/reference-sources?agent=a1", nil)
	w := httptest.NewRecorder()
	routed(app)(w, asUser(get, user))
	if w.Code != 200 {
		t.Fatalf("GET: %d %s", w.Code, w.Body.String())
	}
	var out struct {
		Items []struct {
			ID, Name, Desc, Group string
		} `json:"items"`
		Attached []string `json:"attached"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var found bool
	for _, it := range out.Items {
		if it.ID == "testfiles:prod" {
			found = true
			if it.Group != "Test files" {
				t.Errorf("row should carry its group header, got %q", it.Group)
			}
			if !strings.Contains(it.Desc, "search_prod_logs") {
				t.Errorf("row should name its tools, got %q", it.Desc)
			}
		}
	}
	if !found {
		t.Fatalf("source missing from the picker: %+v", out.Items)
	}
	if len(out.Attached) != 0 {
		t.Errorf("nothing is attached yet, got %v", out.Attached)
	}

	post := httptest.NewRequest("POST", "/api/reference-sources?agent=a1",
		strings.NewReader(`{"references":["testfiles:prod","junk"]}`))
	w = httptest.NewRecorder()
	routed(app)(w, asUser(post, user))
	if w.Code != 200 {
		t.Fatalf("POST: %d %s", w.Code, w.Body.String())
	}
	saved, ok := loadAgent(udb, "a1")
	if !ok {
		t.Fatal("agent vanished")
	}
	if len(saved.AttachedSources) != 1 || saved.AttachedSources[0].Kind != "testfiles" || saved.AttachedSources[0].ItemID != "prod" {
		t.Fatalf("attachment did not land as a selection: %+v", saved.AttachedSources)
	}

	// And it reads back as attached — a picker that saves but reopens
	// empty is worse than one that refuses, because it looks like the
	// attachment did not take and invites a second one.
	w = httptest.NewRecorder()
	routed(app)(w, asUser(httptest.NewRequest("GET", "/api/reference-sources?agent=a1", nil), user))
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if len(out.Attached) != 1 || out.Attached[0] != "testfiles:prod" {
		t.Fatalf("attached set did not survive the round trip: %v", out.Attached)
	}
}

func TestReferenceSourcesRefusesWithoutAnAgent(t *testing.T) {
	app, _, user := newTestOrchestrate(t)
	w := httptest.NewRecorder()
	routed(app)(w, asUser(httptest.NewRequest("GET", "/api/reference-sources", nil), user))
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 without an agent, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	routed(app)(w, asUser(httptest.NewRequest("GET", "/api/reference-sources?agent=nope", nil), user))
	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404 for an unknown agent, got %d", w.Code)
	}
}

// The scope plane: the same question the picker answers, asked from the
// source's side. It exists because checking four agents one at a time is
// how you come to believe an attachment took when it did not.
func TestSourceScopeLinksAndUnlinks(t *testing.T) {
	RegisterReferenceSource(fakeRefSource{kind: "testfiles", label: "Test files"})
	root := &DBase{Store: kvlite.MemStore()}
	prevRoot := RootDB
	RootDB = root
	t.Cleanup(func() { RootDB = prevRoot })
	udb := agentUserDB(root, "alice")
	saveAgent(udb, AgentRecord{ID: "a1", Name: "Investigator", OrchestratorPrompt: "x"})
	saveAgent(udb, AgentRecord{ID: "a2", Name: "Chatter", OrchestratorPrompt: "x"})

	prov, ok := ScopeProviderFor("source")
	if !ok {
		t.Fatal("no source scope provider — the pill has no backend")
	}
	st, ok := prov.State(root, "alice", "testfiles:prod")
	if !ok {
		t.Fatal("state not found for a reachable source")
	}
	if st.Global {
		t.Error("a source must never report a global scope")
	}
	if len(st.Agents) != 2 {
		t.Fatalf("expected both agents as targets, got %+v", st.Agents)
	}
	for _, a := range st.Agents {
		if a.On {
			t.Errorf("%s should start unlinked", a.Name)
		}
	}

	if err := prov.Set(root, "alice", "testfiles:prod", "a1", true); err != nil {
		t.Fatalf("link: %v", err)
	}
	got, _ := loadAgent(udb, "a1")
	if len(got.AttachedSources) != 1 || got.AttachedSources[0].ItemID != "prod" {
		t.Fatalf("link did not land: %+v", got.AttachedSources)
	}
	// Linking twice must not duplicate — the pill can be double-clicked,
	// and a duplicate attachment mints the same tool name twice.
	if err := prov.Set(root, "alice", "testfiles:prod", "a1", true); err != nil {
		t.Fatalf("re-link: %v", err)
	}
	got, _ = loadAgent(udb, "a1")
	if len(got.AttachedSources) != 1 {
		t.Fatalf("re-link duplicated: %+v", got.AttachedSources)
	}

	if err := prov.Set(root, "alice", "testfiles:prod", "a1", false); err != nil {
		t.Fatalf("unlink: %v", err)
	}
	got, _ = loadAgent(udb, "a1")
	if len(got.AttachedSources) != 0 {
		t.Fatalf("unlink did not take: %+v", got.AttachedSources)
	}
}

// No global scope. "Every agent I own can read this folder" is a grant
// nobody should be able to make by accident, and a silently-ignored
// toggle is worse than a refusal because the pill would show it as on.
func TestSourceScopeRefusesGlobal(t *testing.T) {
	RegisterReferenceSource(fakeRefSource{kind: "testfiles", label: "Test files"})
	root := &DBase{Store: kvlite.MemStore()}
	prov, _ := ScopeProviderFor("source")
	if err := prov.Set(root, "alice", "testfiles:prod", "global", true); err == nil {
		t.Fatal("global should be refused for sources")
	}
}

// An admin can un-assign a store after it was attached. This surface
// must not become the way to keep managing one you can no longer reach.
func TestSourceScopeRefusesAnUnreachableSource(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	prov, _ := ScopeProviderFor("source")
	if _, ok := prov.State(root, "alice", "nosuchkind:item"); ok {
		t.Error("state should report not-found for a source the user cannot reach")
	}
	if err := prov.Set(root, "alice", "nosuchkind:item", "a1", true); err == nil {
		t.Error("linking an unreachable source should be refused")
	}
}

// A Configure entry that opens onto nothing reads as a broken feature.
func TestSourcesEntryHidesWhenThereIsNothingToAttach(t *testing.T) {
	actions := []ui.ToolbarAction{
		{Group: "Configure", Label: "Tools", Method: "client", URL: "orchestrate_tools_modal"},
		{Group: "Configure", Label: "Sources", Method: "client", URL: "orchestrate_sources_modal"},
		{Group: "Configure", Label: "Rules", Method: "client", URL: "orchestrate_rules_modal"},
	}
	kept := pruneToolbar(map[string]bool{"orchestrate_sources_modal": true}, actions)
	if len(kept) != 2 {
		t.Fatalf("expected the Sources entry dropped, got %d entries", len(kept))
	}
	// Order of what remains must not change: the Configure menu should
	// not reshuffle depending on what you happen to have configured.
	if kept[0].Label != "Tools" || kept[1].Label != "Rules" {
		t.Errorf("pruning reordered the menu: %+v", kept)
	}
	if got := pruneToolbar(nil, actions); len(got) != 3 {
		t.Errorf("with nothing hidden every entry stays, got %d", len(got))
	}
}

// writableRefSource is a source with a reading tool and one that makes
// changes, like a guide an agent reads and reports into.
type writableRefSource struct{}

func (writableRefSource) Kind() string  { return "testguide" }
func (writableRefSource) Label() string { return "Test guides" }
func (writableRefSource) List(user string) []ReferenceItem {
	return []ReferenceItem{{ID: "triage", Name: "Triage"}}
}
func (writableRefSource) Fetch(ctx context.Context, user, itemID, query string) string { return "" }
func (writableRefSource) ItemTools(user, itemID string) []AgentToolDef {
	return []AgentToolDef{
		{Tool: Tool{Name: "read_triage_guide", Caps: []Capability{CapRead}}},
		{Tool: Tool{Name: "report_to_triage_guide", Caps: []Capability{CapWrite}}},
	}
}

func sourceToolNames(user string, a AgentRecord) string {
	var names []string
	for _, td := range attachedSourceToolDefs(nil, user, a, nil) {
		names = append(names, td.Tool.Name)
	}
	return strings.Join(names, ",")
}

// An attached source is read-only until its "Can make changes" is switched
// on: the agent gets its reading tools only. The picker offers the switch on
// a source that has a tool that writes and on no other, says which tool it
// adds, and stores the switch with the attachment.
func TestAnAttachedSourceIsReadOnlyUntilSwitched(t *testing.T) {
	RegisterReferenceSource(writableRefSource{})
	RegisterReferenceSource(fakeRefSource{kind: "testfiles", label: "Test files"})
	app, udb, user := newTestOrchestrate(t)
	saveAgent(udb, AgentRecord{ID: "a1", Name: "Diagnostics", OrchestratorPrompt: "You diagnose."})

	get := func() (map[string]map[string]any, []string) {
		w := httptest.NewRecorder()
		routed(app)(w, asUser(httptest.NewRequest("GET", "/api/reference-sources?agent=a1", nil), user))
		var out struct {
			Items  []map[string]any `json:"items"`
			Writes []string         `json:"writes"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v %s", err, w.Body.String())
		}
		rows := map[string]map[string]any{}
		for _, it := range out.Items {
			rows[it["id"].(string)] = it
		}
		return rows, out.Writes
	}
	rows, _ := get()
	if rows["testguide:triage"]["can_write"] != true || rows["testfiles:prod"]["can_write"] != false {
		t.Errorf("the switch should be offered on the source that writes only: %v / %v", rows["testguide:triage"], rows["testfiles:prod"])
	}
	if d := rows["testguide:triage"]["desc"].(string); d != "Adds: read_triage_guide; with Can make changes, also report_to_triage_guide" {
		t.Errorf("row = %q", d)
	}

	post := func(body string) {
		w := httptest.NewRecorder()
		routed(app)(w, asUser(httptest.NewRequest("POST", "/api/reference-sources?agent=a1", strings.NewReader(body)), user))
		if w.Code != 200 {
			t.Fatalf("POST %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	post(`{"references":["testguide:triage"]}`)
	a, _ := loadAgent(udb, "a1")
	if got := sourceToolNames(user, a); got != "read_triage_guide" {
		t.Errorf("attached read-only, the agent got %s", got)
	}

	post(`{"references":["testguide:triage"],"writes":["testguide:triage"]}`)
	a, _ = loadAgent(udb, "a1")
	if got := sourceToolNames(user, a); got != "read_triage_guide,report_to_triage_guide" {
		t.Errorf("with Can make changes, the agent got %s", got)
	}
	if _, writes := get(); strings.Join(writes, ",") != "testguide:triage" {
		t.Errorf("the picker does not read the switch back: %v", writes)
	}
}

// Builder names sources as strings, which cannot carry the switch: a source
// it keeps attached keeps the person's setting, and one it adds starts
// read-only. An imported agent's sources all arrive read-only.
func TestTheSwitchSurvivesBuilderAndNotImport(t *testing.T) {
	old := []ReferenceSelection{{Kind: "testguide", ItemID: "triage", Writes: true}, {Kind: "testfiles", ItemID: "prod"}}
	got := keepSourceWrites([]ReferenceSelection{{Kind: "testguide", ItemID: "triage"}, {Kind: "testguide", ItemID: "other"}}, old)
	if !got[0].Writes || got[1].Writes {
		t.Errorf("after Builder's edit: %+v", got)
	}

	a := AgentRecord{AttachedSources: ReferenceSelections{{Kind: "testguide", ItemID: "triage", Writes: true}}}
	makeImportedAgentInert(&a)
	if a.AttachedSources[0].Writes {
		t.Error("an imported agent kept Can make changes on a source")
	}

	var rec AgentRecord
	if err := json.Unmarshal([]byte(`{"attached_sources":[{"kind":"testguide","item_id":"triage"},{"kind":"testguide","item_id":"triage","writes":true}]}`), &rec); err != nil {
		t.Fatal(err)
	}
	if len(rec.AttachedSources) != 1 || !rec.AttachedSources[0].Writes {
		t.Errorf("a duplicate that grants it should keep it: %+v", rec.AttachedSources)
	}
}

// Builder is told a source it attaches is read-only, and that switching
// Can make changes is the person's: its listing names the tools that need
// it apart, and its attached_sources description says so. Without that it
// reports an agent that "can now update the guide" when it cannot.
func TestBuilderKnowsASourceItAttachesIsReadOnly(t *testing.T) {
	RegisterReferenceSource(writableRefSource{})
	out := renderReferenceSources("u")
	if !strings.Contains(out, "testguide:triage, Triage (Adds: read_triage_guide; with Can make changes, also report_to_triage_guide)") {
		t.Errorf("the listing does not name the write tool apart:\n%s", out)
	}
	src, err := os.ReadFile("agent_crud_tools.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"A source attached here is READ-ONLY", "which you cannot do", "tell the person to switch it"} {
		if !strings.Contains(string(src), want) {
			t.Errorf("attached_sources does not tell Builder %q", want)
		}
	}
}

// An agent's own sub-agents are offered in its Sources, though they are hidden
// from the fleet: attached, the parent reads what its sub-agent recorded
// before running it. Another agent's sub-agent is private to its parent and
// is not offered.
func TestAnAgentsOwnSubAgentsAreOfferedAsSources(t *testing.T) {
	app, udb, user := newTestOrchestrate(t)
	saveAgent(udb, AgentRecord{ID: "parent", Name: "Coder", OrchestratorPrompt: "p"})
	saveAgent(udb, AgentRecord{ID: "other", Name: "Other", OrchestratorPrompt: "p"})
	saveAgent(udb, AgentRecord{ID: "lib", Name: "GitLab Librarian", OrchestratorPrompt: "p", OwnedBy: "parent", Hidden: true})
	offered := func(agent string) map[string]string {
		w := httptest.NewRecorder()
		routed(app)(w, asUser(httptest.NewRequest("GET", "/api/reference-sources?agent="+agent, nil), user))
		var out struct {
			Items []struct{ ID, Group string } `json:"items"`
		}
		json.Unmarshal(w.Body.Bytes(), &out)
		got := map[string]string{}
		for _, it := range out.Items {
			got[it.ID] = it.Group
		}
		return got
	}
	if g, ok := offered("parent")["agent:lib"]; !ok || g != "Agents" {
		t.Errorf("the parent is not offered its own sub-agent: %v", offered("parent"))
	}
	if _, ok := offered("other")["agent:lib"]; ok {
		t.Error("another agent was offered a sub-agent that is private to its parent")
	}
}

// turnWriteRefSource is a source whose tool that makes changes is built only
// inside a turn, the way a file store's mapped commands are: its session-less
// ItemTools has only the reading tool.
type turnWriteRefSource struct{}

func (turnWriteRefSource) Kind() string  { return "testcmdstore" }
func (turnWriteRefSource) Label() string { return "Test command stores" }
func (turnWriteRefSource) List(user string) []ReferenceItem {
	return []ReferenceItem{{ID: "logs", Name: "Logs"}}
}
func (turnWriteRefSource) Fetch(ctx context.Context, user, itemID, query string) string { return "" }
func (turnWriteRefSource) ItemTools(user, itemID string) []AgentToolDef {
	return []AgentToolDef{{Tool: Tool{Name: "search_logs", Caps: []Capability{CapRead}}}}
}
func (turnWriteRefSource) ItemTurnWriteTools(user, itemID string) []Tool {
	return []Tool{{Name: "weka_logs_snapshot", Caps: []Capability{CapExecute, CapWrite}}}
}

// A source whose tools that make changes exist only inside a turn still gets
// the "Can make changes" switch, and the picker names what it adds: without
// that a file store's mapped commands could reach no agent, the switch they
// need never being offered. Described, never handed out: the session-less
// catalog path does not get the handler-less definition. And an attachment
// whose switch keeps tools out leaves a turn note naming them.
func TestATurnOnlyWriteToolGetsTheSwitch(t *testing.T) {
	RegisterReferenceSource(turnWriteRefSource{})
	RegisterReferenceSource(writableRefSource{})
	app, udb, user := newTestOrchestrate(t)
	saveAgent(udb, AgentRecord{ID: "a1", Name: "Diagnostics", OrchestratorPrompt: "You diagnose."})
	w := httptest.NewRecorder()
	routed(app)(w, asUser(httptest.NewRequest("GET", "/api/reference-sources?agent=a1", nil), user))
	var out struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v %s", err, w.Body.String())
	}
	var row map[string]any
	for _, it := range out.Items {
		if it["id"] == "testcmdstore:logs" {
			row = it
		}
	}
	if row == nil || row["can_write"] != true {
		t.Fatalf("the switch was not offered for a source whose writes are built in a turn: %v", row)
	}
	if d, _ := row["desc"].(string); d != "Adds: search_logs; with Can make changes, also weka_logs_snapshot" {
		t.Errorf("desc = %q", d)
	}

	a := AgentRecord{ID: "a1", AttachedSources: []ReferenceSelection{{Kind: "testcmdstore", ItemID: "logs", Writes: true}}}
	for _, td := range attachedSourceToolDefs(nil, user, a, nil) {
		if td.Tool.Name == "weka_logs_snapshot" {
			t.Error("a described-only tool reached a catalog")
		}
	}

	var withheld []string
	notes := &sourceToolNotes{withheld: func(kind, item string, names []string) { withheld = append(withheld, names...) }}
	a = AgentRecord{ID: "a1", AttachedSources: []ReferenceSelection{{Kind: "testguide", ItemID: "triage"}}}
	attachedSourceToolDefs(nil, user, a, notes)
	if len(withheld) != 1 || withheld[0] != "report_to_triage_guide" {
		t.Errorf("a switch that is off should name what it kept out: %v", withheld)
	}
	withheld = nil
	a.AttachedSources[0].Writes = true
	attachedSourceToolDefs(nil, user, a, notes)
	if len(withheld) != 0 {
		t.Errorf("nothing is withheld with the switch on: %v", withheld)
	}
	if diagLevel("source_writes_off") != diagLevelNote {
		t.Error("the person's own switch is a note, not a block")
	}
}

// Another app lists which of an owner's agents have one of its things among
// their Sources, by name, with each one's "may make changes" switch.
func TestAnotherAppListsTheAgentsWithASource(t *testing.T) {
	_, udb, _ := newTestOrchestrate(t)
	store := ReferenceSelection{Kind: "files", ItemID: "logs"}
	for _, a := range []AgentRecord{
		{ID: "a1", Owner: "alice", Name: "Wren", OrchestratorPrompt: "p", AttachedSources: []ReferenceSelection{store}},
		{ID: "a2", Owner: "alice", Name: "ash", OrchestratorPrompt: "p", AttachedSources: []ReferenceSelection{{Kind: "files", ItemID: "logs", Writes: true}}},
		{ID: "a3", Owner: "alice", Name: "Other", OrchestratorPrompt: "p", AttachedSources: []ReferenceSelection{{Kind: "files", ItemID: "archive"}}},
	} {
		if _, err := saveAgent(udb, a); err != nil {
			t.Fatal(err)
		}
	}
	got := agentsWithSource("alice", "files", "logs")
	want := []appagents.WithSource{{ID: "a2", Name: "ash", Writes: true}, {ID: "a1", Name: "Wren"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("agents = %+v, want %+v", got, want)
	}
	if got := agentsWithSource("mallory", "files", "logs"); len(got) != 0 {
		t.Errorf("somebody else sees alice's agents: %+v", got)
	}
}

// distillRefSource lists a guide, one distilled from it, one distilled from
// that, and an unrelated one.
type distillRefSource struct{}

func (distillRefSource) Kind() string  { return "testdistill" }
func (distillRefSource) Label() string { return "Test distills" }
func (distillRefSource) List(user string) []ReferenceItem {
	return []ReferenceItem{
		{ID: "runbook", Name: "Runbook"},
		{ID: "general", Name: "General Notes", DerivedFrom: []string{"testdistill:runbook"}},
		{ID: "primer", Name: "Primer", DerivedFrom: []string{"testdistill:general"}},
		{ID: "other", Name: "Other"},
	}
}
func (distillRefSource) Fetch(ctx context.Context, user, itemID, query string) string { return "" }

// An agent that makes changes to a guide is not given, by Builder, a guide
// distilled from it, directly or down a chain: it would read its own work
// back and could report it in again. Reading both, or writing the
// distillation and reading its source, is allowed.
func TestBuilderDoesNotGiveAnAgentADistillationOfWhatItWrites(t *testing.T) {
	RegisterReferenceSource(distillRefSource{})
	sel := func(item string, writes bool) ReferenceSelection {
		return ReferenceSelection{Kind: "testdistill", ItemID: item, Writes: writes}
	}
	for _, c := range []struct {
		name  string
		sels  []ReferenceSelection
		names []string // what a refusal names, or nil for none
	}{
		{"writes the guide, reads its distillation", []ReferenceSelection{sel("runbook", true), sel("general", false)}, []string{`"General Notes"`, `"Runbook"`}},
		{"writes the guide, reads one two steps down", []ReferenceSelection{sel("runbook", true), sel("primer", false)}, []string{`"Primer"`, `"Runbook"`}},
		{"writes the guide and its distillation", []ReferenceSelection{sel("runbook", true), sel("general", true)}, []string{`"General Notes"`}},
		{"reads both", []ReferenceSelection{sel("runbook", false), sel("general", false)}, nil},
		{"writes the distillation, reads its source", []ReferenceSelection{sel("general", true), sel("runbook", false)}, nil},
		{"writes the guide, reads an unrelated one", []ReferenceSelection{sel("runbook", true), sel("other", false)}, nil},
	} {
		why := derivedSourceRefusal("u", c.sels)
		if c.names == nil {
			if why != "" {
				t.Errorf("%s: refused: %s", c.name, why)
			}
			continue
		}
		for _, n := range c.names {
			if !strings.Contains(why, n) {
				t.Errorf("%s: the refusal does not name %s: %q", c.name, n, why)
			}
		}
	}

	// Through update_agent: the person switched Can make changes on for the
	// runbook; Builder adding the distillation is refused and saves nothing.
	RegisterReferenceSource(distillRefSource{})
	sess, parent, _ := addToolTestSess(t)
	parent.AttachedSources = ReferenceSelections{sel("runbook", true)}
	if _, err := saveAgent(sess.DB, parent); err != nil {
		t.Fatal(err)
	}
	sess.Username = "alice"
	_, err := updateAgentTool{}.RunWithSession(map[string]any{"id": parent.ID, "attached_sources": []any{"testdistill:runbook", "testdistill:general"}}, sess)
	if err == nil || !strings.Contains(err.Error(), "distilled from") {
		t.Fatalf("update_agent attached a distillation of what the agent writes: %v", err)
	}
	if a, _ := loadAgent(sess.DB, parent.ID); len(a.AttachedSources) != 1 {
		t.Errorf("the refused update was saved: %+v", a.AttachedSources)
	}
	if _, err := (updateAgentTool{}).RunWithSession(map[string]any{"id": parent.ID, "attached_sources": []any{"testdistill:runbook", "testdistill:other"}}, sess); err != nil {
		t.Errorf("an unrelated source was refused: %v", err)
	}
}
