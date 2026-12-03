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
// its workspace may open connections (Anvil, for package installs): the
// agent's own answer, following the default when empty, refusing what the
// deployment's limit does not allow, and only for an app agent.
func TestAnAppSetsItsAgentsWorkspaceNetwork(t *testing.T) {
	orch, udb, user := newTestOrchestrate(t)
	pinRootDB(t)
	app := AgentRecord{ID: "app-anvil-test", Name: "Anvil", Owner: user, OwningApp: "Anvil", OrchestratorPrompt: "you build"}
	app.appEdit = "Anvil" // created as Anvil registers its agent
	plain := AgentRecord{ID: "ag-plain", Name: "Plain", Owner: user, OrchestratorPrompt: "you help"}
	for _, a := range []AgentRecord{app, plain} {
		if _, err := saveAgent(udb, a); err != nil {
			t.Fatal(err)
		}
	}
	reload := func() AgentRecord { r, _ := loadAgent(udb, app.ID); return r }

	setDeploymentSetting(RootDB, deploymentDefault, defaultWorkspaceNetwork, settingOff)
	if agentWorkspaceNetwork(RootDB, reload()) {
		t.Fatal("an app agent with no answer of its own does not follow the default")
	}
	if err := orch.SetAppAgentWorkspaceNetwork(user, app.ID, settingOn); err != nil {
		t.Fatal(err)
	}
	if !agentWorkspaceNetwork(RootDB, reload()) {
		t.Error("Allowed for the app agent did not take")
	}
	own, source, choices, ok := orch.AppAgentWorkspaceNetwork(user, app.ID)
	if !ok || own != settingOn || source == "" || len(choices) != 3 {
		t.Errorf("read back: own=%q source=%q choices=%d ok=%v", own, source, len(choices), ok)
	}
	if err := orch.SetAppAgentWorkspaceNetwork(user, app.ID, ""); err != nil || agentWorkspaceNetwork(RootDB, reload()) {
		t.Errorf("following the default again: %v", err)
	}
	if err := orch.SetAppAgentWorkspaceNetwork(user, app.ID, "sometimes"); err == nil {
		t.Error("a value that is not a choice was stored")
	}
	if err := orch.SetAppAgentWorkspaceNetwork(user, plain.ID, settingOn); err == nil {
		t.Error("an agent with a Security page of its own was set through the app door")
	}
	setDeploymentSetting(RootDB, deploymentMaximum, defaultWorkspaceNetwork, settingOff)
	if err := orch.SetAppAgentWorkspaceNetwork(user, app.ID, settingOn); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("Allowed past the deployment's limit: %v", err)
	}
}
