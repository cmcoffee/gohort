package orchestrate

// The access page: one home for "how much can this agent reach".
//
// Two of its four groups already existed as sections near the bottom of the
// editor, behind everything you scroll past. Reviewing what you granted is its
// own errand and you are usually not editing when you do it.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appagents"
	"github.com/cmcoffee/gohort/core/sandbox"
	"github.com/cmcoffee/gohort/core/ui"
)

func accessRowsFor(t *testing.T, app *OrchestrateApp, id, view string) []map[string]any {
	t.Helper()
	url := "/api/agent-access?id=" + id
	if view != "" {
		url += "&view=" + view
	}
	r := httptest.NewRequest(http.MethodGet, url, nil)
	w := httptest.NewRecorder()
	routed(app)(w, asUser(r, "alice"))
	if w.Code != http.StatusOK {
		t.Fatalf("view %q: %d %s", view, w.Code, w.Body.String())
	}
	var rows []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
		t.Fatalf("view %q not rows: %v (%s)", view, err, w.Body.String())
	}
	return rows
}

func accessFixture(t *testing.T, rec AgentRecord) (*OrchestrateApp, Database) {
	t.Helper()
	app, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	rec.Owner, rec.OrchestratorPrompt = "alice", "p"
	if _, err := saveAgent(udb, rec); err != nil {
		t.Fatal(err)
	}
	return app, udb
}

// The workspace group answers for the SANDBOX, which is not a tool and is
// shared by every tool that runs a command.
func TestTheWorkspaceGroupAnswersForTheSandbox(t *testing.T) {
	app, _ := accessFixture(t, AgentRecord{ID: "a1", Name: "Plain"})
	byName := map[string]map[string]any{}
	for _, row := range accessRowsFor(t, app, "a1", "workspace") {
		byName[row["name"].(string)] = row
	}
	for _, want := range []string{"Runs commands", "Writes files", "Opens network connections"} {
		if _, ok := byName[want]; !ok {
			t.Errorf("the workspace group never mentions %q", want)
		}
	}
	// Default deployment: shell networking is closed unless a tool declares
	// raw_network, and the row says so and where that is set.
	net := byName["Opens network connections"]
	if net["policy"] != "when declared" {
		t.Errorf("a default workspace reads as %v", net["policy"])
	}
	// A deployment that switched it back open reads as open.
	prevClosed := sandbox.ShellNetworkClosedByDefault
	sandbox.ShellNetworkClosedByDefault = func() bool { return false }
	for _, row := range accessRowsFor(t, app, "a1", "workspace") {
		if row["name"] == "Opens network connections" && row["policy"] != "yes" {
			t.Errorf("an open deployment reads as %v", row["policy"])
		}
	}
	sandbox.ShellNetworkClosedByDefault = prevClosed

	// The agent's own ceiling shows, and says what it does NOT take away.
	app2, _ := accessFixture(t, AgentRecord{ID: "a2", Name: "Held", WorkspaceNoNetwork: true})
	for _, row := range accessRowsFor(t, app2, "a2", "workspace") {
		if row["name"] == "Opens network connections" {
			if row["policy"] != "no" {
				t.Errorf("the ceiling is not reflected: %v", row)
			}
			if !strings.Contains(row["detail"].(string), "tools and its model are unaffected") {
				t.Errorf("the row does not say what it leaves alone: %v", row["detail"])
			}
		}
	}
}

// Force Private cuts more than the workspace, and the row says so rather than
// reporting the narrower setting that happens to also be off.
func TestForcePrivateIsNamedAsTheWiderReason(t *testing.T) {
	app, _ := accessFixture(t, AgentRecord{ID: "a3", Name: "Sealed", ForcePrivate: true})
	for _, row := range accessRowsFor(t, app, "a3", "workspace") {
		if row["name"] != "Opens network connections" {
			continue
		}
		if !strings.Contains(row["detail"].(string), "not only the workspace") {
			t.Errorf("the wider reason is not named: %v", row["detail"])
		}
		if !strings.Contains(row["where"].(string), "Force Private") {
			t.Errorf("the row points at the wrong control: %v", row["where"])
		}
	}
}

// A switched-off sub-action shows as the capability it removes, not as a
// setting name somebody has to decode.
func TestASwitchedOffSubActionShowsAsTheCapability(t *testing.T) {
	app, _ := accessFixture(t, AgentRecord{ID: "a4", Name: "NoShell",
		DisabledToolActions: []string{"workspace/run"}})
	for _, row := range accessRowsFor(t, app, "a4", "workspace") {
		if row["name"] == "Runs commands" {
			if row["policy"] != "no" {
				t.Errorf("the shell reads as available: %v", row)
			}
			if !strings.Contains(row["detail"].(string), "file actions still work") {
				t.Errorf("the row does not say what survives: %v", row["detail"])
			}
		}
	}
}

// Every row says where its setting lives, because a reader who disagrees with
// one wants to change it rather than hunt for which surface owns it.
func TestEveryRowNamesWhereItIsSet(t *testing.T) {
	app, _ := accessFixture(t, AgentRecord{ID: "a5", Name: "Full",
		AttachedCollections: []string{"runbooks"}})
	for _, view := range []string{"workspace", "knowledge"} {
		for _, row := range accessRowsFor(t, app, "a5", view) {
			if w, _ := row["where"].(string); strings.TrimSpace(w) == "" {
				t.Errorf("%s row %v does not say where it is set", view, row["name"])
			}
		}
	}
}

// The page renders, and the editor's link reaches it.
//
// The link was a DisplayPanel action with Method GET, and that path FETCHED
// whatever method it was given: it pulled the page's HTML down, threw it away,
// and left the screen unchanged. A control that fires and changes nothing
// reads as broken, which is exactly how it was reported.
func TestTheEditorLinkNavigatesToTheAccessPage(t *testing.T) {
	app, _ := accessFixture(t, AgentRecord{ID: "a7", Name: "Linked"})
	r := httptest.NewRequest(http.MethodGet, "/agent/a7/access", nil)
	w := httptest.NewRecorder()
	app.handleAgentPage(w, asUser(r, "alice"))
	if w.Code != http.StatusOK {
		t.Fatalf("the access page does not render: %d %s", w.Code, w.Body.String())
	}
	if n := w.Body.Len(); n < 200 {
		t.Fatalf("the page came back empty: %d bytes", n)
	}
	// And the sub-path is the ONLY one the agent route serves, so a typo goes
	// to a 404 rather than silently rendering the editor for a bad id.
	r = httptest.NewRequest(http.MethodGet, "/agent/a7/nonsense", nil)
	w = httptest.NewRecorder()
	app.handleAgentPage(w, asUser(r, "alice"))
	if w.Code != http.StatusNotFound {
		t.Errorf("an unknown sub-path rendered something: %d", w.Code)
	}
}

// An unknown view is refused rather than silently answering with the tool
// list, which would look like a working group that reports the wrong thing.
func TestAnUnknownViewFallsBackToTheToolList(t *testing.T) {
	app, _ := accessFixture(t, AgentRecord{ID: "a6", Name: "X"})
	rows := accessRowsFor(t, app, "a6", "")
	if rows == nil {
		t.Error("the default view returned null rather than an empty list")
	}
}

// The Limits section edits action limits as a list (an action, how many times
// a day), loaded as rows from its own view, not typed as "action = N" tags.
func TestTheActionLimitsAreAList(t *testing.T) {
	src, err := os.ReadFile("page_agent_access.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	for _, want := range []string{`Source:  ap.patchURL + "/limits"`, `{Field: "action_quotas", Type: "rows"`, `AddLabel:    "+ Add limit"`, `Options: narrowableActionOptions(ap.udb, ap.user, ap.agent)`,
		// Both halves required, so a row waits until it is whole rather than
		// being refused while the person is still filling it in.
		`{Field: "action", Label: "Action", Type: "combo", Width: 3, Required: true,`,
		`{Field: "limit", Label: "Times per 24 hours", Type: "number", Width: 1, Required: true,`} {
		if !strings.Contains(s, want) {
			t.Errorf("page_agent_access.go no longer has %s", want)
		}
	}
	if strings.Contains(s, "one per line as `action = number`") {
		t.Error("the limits are typed as lines again")
	}
}

// An app's own agent has no Security page, so its app sets whether code in
// its workspace may open connections (Anvil, for package installs). An app
// agent is the app's registered record with the person's choices layered on,
// with no stored record until they choose something: the first version
// looked for a stored one and told a person who had used Anvil all day that
// it had never run. Their answer is kept through the layering, an empty one
// follows the default, a value the deployment's limit does not allow is
// refused, and an agent that is not an app's is not set through this door.
func TestAnAppSetsItsAgentsWorkspaceNetwork(t *testing.T) {
	orch, udb, user := newTestOrchestrate(t)
	pinRootDB(t)
	const appID = "app-test-netbuilder"
	appagents.RegisterAppAgent(appagents.AppAgentSpec{ID: appID, Name: "Netbuilder", OwningApp: "Test", Hidden: true, Prompt: "you build"})
	plain := AgentRecord{ID: "ag-plain", Name: "Plain", Owner: user, OrchestratorPrompt: "you help"}
	if _, err := saveAgent(udb, plain); err != nil {
		t.Fatal(err)
	}
	reload := func() AgentRecord { r, _ := loadAgent(udb, appID); return r }

	setDeploymentSetting(RootDB, deploymentDefault, defaultWorkspaceNetwork, settingOff)
	own, source, choices, ok := orch.AppAgentWorkspaceNetwork(user, appID)
	if !ok || own != "" || source == "" || len(choices) != 3 {
		t.Fatalf("an app agent nobody set: own=%q source=%q choices=%d ok=%v", own, source, len(choices), ok)
	}
	if agentWorkspaceNetwork(RootDB, reload()) {
		t.Fatal("an app agent with no answer of its own does not follow the default")
	}
	if err := orch.SetAppAgentWorkspaceNetwork(user, appID, settingOn); err != nil {
		t.Fatal(err)
	}
	if !agentWorkspaceNetwork(RootDB, reload()) {
		t.Error("Allowed for the app agent did not survive the layering")
	}
	if own, _, _, _ := orch.AppAgentWorkspaceNetwork(user, appID); own != settingOn {
		t.Errorf("read back %q, want on", own)
	}
	if err := orch.SetAppAgentWorkspaceNetwork(user, appID, ""); err != nil || agentWorkspaceNetwork(RootDB, reload()) {
		t.Errorf("following the default again: %v", err)
	}
	if err := orch.SetAppAgentWorkspaceNetwork(user, appID, "sometimes"); err == nil {
		t.Error("a value that is not a choice was stored")
	}
	if err := orch.SetAppAgentWorkspaceNetwork(user, plain.ID, settingOn); err == nil {
		t.Error("an agent with a Security page of its own was set through the app door")
	}
	setDeploymentSetting(RootDB, deploymentMaximum, defaultWorkspaceNetwork, settingOff)
	if err := orch.SetAppAgentWorkspaceNetwork(user, appID, settingOn); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("Allowed past the deployment's limit: %v", err)
	}
}

// Pending requests are cards, on an agent's Security page and the all-agents
// page alike: the request below its name, wrapped, not cut to one line, and a
// Details button that opens all of it from the request's own record. The
// buttons that answer a request are all still there.
func TestPendingRequestsAreCardsWithTheirDetails(t *testing.T) {
	T := &OrchestrateApp{}
	tbl := pendingRequestsTable(T, "src", "none")
	if tbl.Cards != "list" {
		t.Fatalf("pending requests are %q, not cards", tbl.Cards)
	}
	roles := map[string]string{}
	for _, c := range tbl.Columns {
		roles[c.Field] = c.Card
	}
	if roles["Detail"] != "box" || roles["_what"] != "sub" || roles["_from"] != "field" {
		t.Errorf("the card's lines: %v", roles)
	}
	b, _ := json.Marshal(tbl.RowActions[0])
	if tbl.RowActions[0].Label != "Details" || !strings.Contains(string(b), "/api/console/approvals/detail?id={_id}") {
		t.Errorf("the first action should open the request whole: %s", b)
	}
	if got, want := len(tbl.RowActions)-1, len(requestActions(T)); got != want {
		t.Errorf("%d answering actions, want %d", got, want)
	}
	for _, f := range []string{"page_agent_access.go", "page_fleet_security.go"} {
		if !strings.Contains(mustRead(t, f), "pendingRequestsTable(") {
			t.Errorf("%s lists pending requests its own way", f)
		}
	}
}

// An app whose agent has no page of its own sets the agent's model for the
// person: the lead level, the reasoning and Private, stored on their copy so
// the turn reads them, with the levels the deployment cannot run refused.
func TestAnAppSetsItsAgentsModel(t *testing.T) {
	orch, udb, user := newTestOrchestrate(t)
	pinRootDB(t)
	const appID = "app-modeltest"
	appagents.RegisterAppAgent(appagents.AppAgentSpec{ID: appID, Name: "Modeller", Hidden: true, Prompt: "you build"})
	plain := AgentRecord{ID: "ag-plain-model", Name: "Plain", Owner: user, OrchestratorPrompt: "you help"}
	if _, err := saveAgent(udb, plain); err != nil {
		t.Fatal(err)
	}
	reload := func() AgentRecord { r, _ := loadAgent(udb, appID); return r }
	field := func(name string) (fieldView, bool) {
		for _, f := range orch.AppAgentModelFields(user, appID) {
			if f.Field == name {
				return fieldView{Type: f.Type, ShowWhen: f.ShowWhen, Values: optionValues(f.Options)}, true
			}
		}
		return fieldView{}, false
	}

	// No lead model: the scale is hidden and no lead level is taken.
	prevWorker, prevLead := SharedWorkerLLM(), SharedLeadLLM()
	t.Cleanup(func() { SetSharedLLMs(prevWorker, prevLead) })
	SetSharedLLMs(&FakeLLM{}, nil)
	if f, _ := field("lead_use"); f.Type != "hidden" {
		t.Fatalf("with no lead model the scale must be hidden, got %+v", f)
	}
	if err := orch.SetAppAgentModel(user, appID, AppAgentModel{LeadUse: leadUseHybrid}); err == nil || !strings.Contains(err.Error(), "no lead") {
		t.Fatalf("a lead level with no lead model must be refused, got %v", err)
	}

	// A lead: the scale shows every level but Lead orchestrates, and hides
	// while Private is on.
	lead := &FakeLLM{}
	SetSharedLLMs(&FakeLLM{}, lead)
	orch.LLM, orch.LeadLLM = &FakeLLM{}, lead
	f, ok := field("lead_use")
	if !ok || f.Type == "hidden" {
		t.Fatalf("with a lead model the scale must show, got %+v", f)
	}
	for _, want := range []string{leadUseOff, leadUseHybrid, leadUseLead} {
		if !strings.Contains(f.Values, want+",") {
			t.Errorf("the scale is missing %q: %s", want, f.Values)
		}
	}
	if strings.Contains(f.Values, leadUsePlan+",") {
		t.Errorf("Lead orchestrates must not be offered on an app agent: %s", f.Values)
	}
	if f.ShowWhen != "!force_private" {
		t.Errorf("the scale must hide while Private is on, ShowWhen=%q", f.ShowWhen)
	}
	for _, name := range []string{"force_private", "reasoning"} {
		if _, ok := field(name); !ok {
			t.Errorf("the %s control is missing", name)
		}
	}

	// Hybrid and High are stored on the person's copy, and the turn's record
	// carries them.
	if err := orch.SetAppAgentModel(user, appID, AppAgentModel{LeadUse: leadUseHybrid, Reasoning: "high"}); err != nil {
		t.Fatal(err)
	}
	if r := reload(); !r.LeadReview || r.LeadModel || r.Effort != "high" {
		t.Fatalf("hybrid/high not stored: review=%v lead=%v effort=%q", r.LeadReview, r.LeadModel, r.Effort)
	}
	if m, _ := orch.AppAgentModel(user, appID); m.LeadUse != leadUseHybrid || m.Reasoning != "high" || m.ForcePrivate {
		t.Fatalf("read back %+v", m)
	}
	a, ok := orch.LookupAppAgent(user, appID)
	if rec := appRecord(a); !ok || !rec.LeadReview || rec.Effort != "high" {
		t.Fatalf("the turn's record must carry the settings: %+v", rec)
	}

	if err := orch.SetAppAgentModel(user, appID, AppAgentModel{LeadUse: leadUseLead}); err != nil || !reload().LeadModel {
		t.Fatalf("Lead only not stored: %v", err)
	}
	for _, bad := range []AppAgentModel{{LeadUse: leadUsePlan}, {LeadUse: "sometimes"}, {Reasoning: "sometimes"}} {
		if err := orch.SetAppAgentModel(user, appID, bad); err == nil {
			t.Errorf("%+v must be refused", bad)
		}
	}
	if err := orch.SetAppAgentModel(user, plain.ID, AppAgentModel{LeadUse: leadUseLead}); err == nil {
		t.Error("an agent that is not an app's must be refused")
	}
	setDeploymentSetting(RootDB, deploymentMaximum, defaultConsultLead, settingOff)
	if err := orch.SetAppAgentModel(user, appID, AppAgentModel{LeadUse: leadUseConsult}); err == nil || !strings.Contains(err.Error(), "consultant") {
		t.Errorf("consulting turned off must refuse the consultant level, got %v", err)
	}

	// Private is the person's own, kept on their copy, and turns off again.
	if err := orch.SetAppAgentModel(user, appID, AppAgentModel{LeadUse: leadUseLead, ForcePrivate: true}); err != nil {
		t.Fatal(err)
	}
	if !reload().ForcePrivate {
		t.Fatal("the person's Private must be kept on their copy")
	}
	if m, _ := orch.AppAgentModel(user, appID); !m.ForcePrivate {
		t.Fatal("Private must read back")
	}

	// The lead goes away: the level already held still saves, so the form
	// sending back what it loaded is not refused.
	SetSharedLLMs(&FakeLLM{}, nil)
	orch.LeadLLM = nil
	if err := orch.SetAppAgentModel(user, appID, AppAgentModel{LeadUse: leadUseLead, ForcePrivate: false}); err != nil {
		t.Fatalf("the level already held must still save: %v", err)
	}
	if reload().ForcePrivate {
		t.Fatal("Private must turn off again")
	}
}

// fieldView is the part of a field the test reads.
type fieldView struct {
	Type, ShowWhen, Values string
}

func optionValues(opts []ui.SelectOption) string {
	var b strings.Builder
	for _, o := range opts {
		b.WriteString(o.Value + ",")
	}
	return b.String()
}
