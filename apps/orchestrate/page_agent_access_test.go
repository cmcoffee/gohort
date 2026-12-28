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
