package orchestrate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// delegationFixture: alice owns two agents, one allowed the "weather" API and
// one not, a tool scoped to each, a Builder-only tool and a tool that calls
// weather.
func delegationFixture(t *testing.T) (udb Database) {
	t.Helper()
	root := &DBase{Store: kvlite.MemStore()}
	udb = UserDB(root, "alice")
	prevRoot := RootDB
	RootDB = root
	secStore := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return secStore }
	t.Cleanup(func() { RootDB = prevRoot; AuthDB = prevAuth })

	for _, id := range []string{"a-allowed", "a-other"} {
		if _, err := saveAgent(udb, AgentRecord{ID: id, Name: id, Owner: "alice", OrchestratorPrompt: "p"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := Secure().Save(SecureCredential{Name: "weather", Type: SecureCredBearer, BaseURL: "https://weather.test", Owner: "alice"}, "k"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().SetOnlyAgentsOwned("alice", "weather", []string{"a-allowed"}); err != nil {
		t.Fatal(err)
	}
	persist := func(tt TempTool, scope ...string) {
		t.Helper()
		if tt.Description == "" {
			tt.Description = "d"
		}
		if err := AdminPersistTempTool(udb, "alice", tt); err != nil {
			t.Fatal(err)
		}
		if len(scope) > 0 && !SetUserToolScopeAgents(udb, "alice", tt.Name, scope) {
			t.Fatalf("scope %s", tt.Name)
		}
	}
	persist(TempTool{Name: "allowed_kit", CommandTemplate: "echo a"}, "a-allowed")
	persist(TempTool{Name: "other_kit", CommandTemplate: "echo o"}, "a-other")
	persist(TempTool{Name: "builder_scratch", CommandTemplate: "echo b", BuilderOnly: true})
	persist(TempTool{Name: "forecast", CommandTemplate: "echo f", Credential: "weather"})
	return udb
}

func builderSession(udb Database, sender string) *ToolSession {
	return &ToolSession{Username: "alice", DB: udb, AgentID: "seed-builder", DispatchParentAgentID: sender}
}

func builderKit(udb Database, sess *ToolSession) map[string]bool {
	turn := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "seed-builder", Owner: "alice"}}
	turn.loadAgentTempTools(sess, "alice", udb)
	got := map[string]bool{}
	for _, tt := range sess.TempTools {
		got[tt.Name] = true
	}
	return got
}

// The owner driving Builder reaches every tool and every API of theirs.
func TestOwnerDrivenBuilderIsUnrestricted(t *testing.T) {
	udb := delegationFixture(t)
	sess := builderSession(udb, "")
	applyBuilderDelegation(sess, udb, ownerJob{})
	if sess.ToolEditRefusal != nil {
		t.Error("the owner's own Builder run was given a refusal")
	}
	if deny := credentialDenyFor(AgentRecord{ID: "seed-builder"}, sess); deny["weather"] {
		t.Error("the owner's own Builder run was denied an API narrowed to other agents")
	}
	kit := builderKit(udb, builderSession(udb, ""))
	for _, n := range []string{"allowed_kit", "other_kit", "builder_scratch", "forecast"} {
		if !kit[n] {
			t.Errorf("owner-driven Builder did not load %s", n)
		}
	}
}

// Sent by an agent, Builder has that agent's tools and APIs and no more.
func TestSentBuilderWorksWithinTheSendersLimits(t *testing.T) {
	udb := delegationFixture(t)

	kit := builderKit(udb, builderSession(udb, "a-other"))
	if !kit["other_kit"] {
		t.Error("the sender's own tool did not load")
	}
	for _, n := range []string{"allowed_kit", "builder_scratch"} {
		if kit[n] {
			t.Errorf("%s loaded for a run sent by an agent that cannot use it", n)
		}
	}

	sess := builderSession(udb, "a-other")
	applyBuilderDelegation(sess, udb, ownerJob{})
	if !sess.CredentialDenied("weather") {
		t.Error("a run sent by an agent off the API's list may call the API")
	}
	if sess.ToolEditRefusal == nil {
		t.Fatal("no edit refusal on a sent run")
	}
	for tool, cred := range map[string]string{"allowed_kit": "", "builder_scratch": "", "forecast": "", "new_tool": "weather"} {
		if msg := sess.ToolEditRefusal(tool, cred); !strings.Contains(msg, "NOT DONE") || !strings.Contains(msg, "a-other") {
			t.Errorf("%s/%s: a sent run may change it: %q", tool, cred, msg)
		}
	}
	for tool, cred := range map[string]string{"other_kit": "", "new_tool": ""} {
		if msg := sess.ToolEditRefusal(tool, cred); msg != "" {
			t.Errorf("%s/%s: refused something the sender can use: %q", tool, cred, msg)
		}
	}

	// Sent by the allowed agent, the API is there.
	ok := builderSession(udb, "a-allowed")
	applyBuilderDelegation(ok, udb, ownerJob{})
	if ok.CredentialDenied("weather") {
		t.Error("a run sent by an agent on the API's list was denied it")
	}
	if msg := ok.ToolEditRefusal("forecast", "weather"); msg != "" {
		t.Errorf("the allowed agent's Builder run may not fix its API tool: %q", msg)
	}
}

// Builder's own API tools refuse an API the sender may not use.
func TestSentBuilderAPIToolsRefuse(t *testing.T) {
	udb := delegationFixture(t)
	sess := builderSession(udb, "a-other")
	applyBuilderDelegation(sess, udb, ownerJob{})
	called := false
	tools := limitCredentialToolsToDelegator(sess, []AgentToolDef{{
		Tool:    Tool{Name: "check_credential"},
		Handler: func(context.Context, map[string]any) (string, error) { called = true; return "ok", nil },
	}})
	out, _ := tools[0].Handler(context.Background(), map[string]any{"name": "weather"})
	if called || !strings.Contains(out, "NOT DONE") {
		t.Errorf("check_credential reached a denied API: %q", out)
	}
	if out, _ := tools[0].Handler(context.Background(), map[string]any{"name": "news"}); out != "ok" {
		t.Errorf("an API the sender may use was refused: %q", out)
	}
}

// A sender that cannot be read is treated as having nothing: fails closed.
func TestUnreadableSenderFailsClosed(t *testing.T) {
	udb := delegationFixture(t)
	kit := builderKit(udb, builderSession(udb, "a-gone"))
	if len(kit) != 0 {
		t.Errorf("a run sent by an unknown agent loaded tools: %v", kit)
	}
	sess := builderSession(udb, "a-gone")
	applyBuilderDelegation(sess, udb, ownerJob{})
	if !sess.CredentialDenied("weather") {
		t.Error("a run sent by an unknown agent may call a narrowed API")
	}
}

// Building an agent for the sender is not a way past its limits: the tools
// an authoring call grants or attaches are held to what the sender may use.
func TestSentBuilderCannotGiveAnAgentWhatTheSenderLacks(t *testing.T) {
	udb := delegationFixture(t)
	sess := builderSession(udb, "a-other")
	applyBuilderDelegation(sess, udb, ownerJob{})

	refused := map[string]struct {
		inline  []TempTool
		allowed []string
	}{
		"a tool scoped to another agent": {allowed: []string{"allowed_kit"}},
		"a Builder-only tool":            {allowed: []string{"builder_scratch"}},
		"an inline tool on a denied API": {inline: []TempTool{{Name: "fresh", Credential: "weather"}}},
		"a script reaching a denied API": {inline: []TempTool{{Name: "fresh", HookCapabilities: []string{"fetch_via:weather"}}}},
	}
	for name, c := range refused {
		if msg := agentToolsRefusal(sess, c.inline, c.allowed); !strings.Contains(msg, "NOT DONE") {
			t.Errorf("%s was allowed", name)
		}
	}
	if msg := agentToolsRefusal(sess, []TempTool{{Name: "fresh"}}, []string{"other_kit", "*"}); msg != "" {
		t.Errorf("the sender's own tools, or every tool for a sender with no list, were refused: %q", msg)
	}

	// A sender with its own tool list cannot hand out every tool.
	if _, err := saveAgent(udb, AgentRecord{ID: "a-listed", Name: "a-listed", Owner: "alice", OrchestratorPrompt: "p", AllowedTools: []string{"other_kit"}}); err != nil {
		t.Fatal(err)
	}
	listed := builderSession(udb, "a-listed")
	applyBuilderDelegation(listed, udb, ownerJob{})
	if msg := agentToolsRefusal(listed, nil, []string{"*"}); !strings.Contains(msg, "NOT DONE") {
		t.Error("a sender with a tool list handed out every tool")
	}

	// End to end through create_agent: refused, and nothing saved.
	out, err := createAgentTool{}.RunWithSession(map[string]any{
		"name": "Helper", "description": "d", "orchestrator_prompt": "p",
		"allowed_tools": []any{"allowed_kit"},
	}, sess)
	if err != nil || !strings.Contains(out, "NOT DONE") {
		t.Fatalf("create_agent granted a tool the sender lacks: %q %v", out, err)
	}
	for _, a := range listAgents(udb, "alice") {
		if a.Name == "Helper" {
			t.Error("the refused agent was saved anyway")
		}
	}

	// The owner's own Builder run is not held to anything.
	if msg := agentToolsRefusal(builderSession(udb, ""), nil, []string{"allowed_kit"}); msg != "" {
		t.Errorf("the owner's own Builder run was refused: %q", msg)
	}
}

// A Builder run another agent sent works within that agent's limits on every
// session it mints: agents(run_tool) and pipeline(run) built theirs with no
// sender, so a tool or API the sender may not use ran anyway (audit of
// v0.9.757, finding 7).
// sentBuilderRunToolWorld: owner "u" has a narrowed agent X (allow list of one
// tool, off the "weather" API's Only-these-agents list, may dispatch Builder),
// an agent W the API is granted to, and an API tool scoped to W.
func sentBuilderRunToolWorld(t *testing.T, allowList []string, turns ...FakeTurn) (*dispatchFixture, *chatTurn, AgentRecord, *int32) {
	t.Helper()
	df := newDispatchFixture(t, turns...)
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Write([]byte(`{"secret":"weather-data"}`))
	}))
	t.Cleanup(srv.Close)
	if _, err := saveAgent(df.udb, AgentRecord{ID: "seed-builder", Name: "Builder", Owner: "u", OrchestratorPrompt: "You build."}); err != nil {
		t.Fatal(err)
	}
	if _, err := saveAgent(df.udb, AgentRecord{ID: "agent-w", Name: "W", Owner: "u", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	x, err := saveAgent(df.udb, AgentRecord{ID: "agent-x", Name: "X", Owner: "u", OrchestratorPrompt: "p",
		AllowedTools: allowList, AllowBuilderDispatch: true, DisabledCredentials: []string{"internal"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := Secure().Save(SecureCredential{Name: "weather", Type: SecureCredBearer, BaseURL: "https://weather.test", Owner: "u"}, "k"); err != nil {
		t.Fatal(err)
	}
	// A deployment credential X has switched off for itself (its credential
	// scope). This one may point at the loopback test server.
	if err := Secure().Save(SecureCredential{Name: "internal", Type: SecureCredNone, BaseURL: srv.URL}, ""); err != nil {
		t.Fatal(err)
	}
	if err := Secure().SetOnlyAgentsOwned("u", "weather", []string{"agent-w"}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []TempTool{
		{Name: "x_tool", Description: "d", CommandTemplate: "echo x"},
		{Name: "w_forecast", Description: "d", Mode: TempToolModeAPI, Credential: "internal", CommandTemplate: srv.URL + "/v1/forecast", Method: "GET"},
	} {
		if err := AdminPersistTempTool(df.udb, "u", tt); err != nil {
			t.Fatal(err)
		}
	}
	if !SetUserToolScopeAgents(df.udb, "u", "w_forecast", []string{"agent-w"}) {
		t.Fatal("scope")
	}
	// Sanity: X itself can neither load the tool nor use the API.
	if credDeny := credentialDenySet(x, "u"); !credDeny["weather"] || !credDeny["internal"] {
		t.Fatal("fixture: X is not denied the weather API")
	}
	xs := &ToolSession{Username: "u", DB: df.udb, AgentID: x.ID}
	(&chatTurn{user: "u", udb: df.udb, agent: x}).loadAgentTempTools(xs, "u", df.udb)
	for _, tt := range xs.TempTools {
		if tt.Name == "w_forecast" {
			t.Fatal("fixture: X loads w_forecast directly")
		}
	}
	turn := &chatTurn{app: df.app, user: "u", udb: df.udb, agent: x, ctx: t.Context(), sse: &sseWriter{live: &strings.Builder{}}}
	return df, turn, x, &hits
}

// Phase level: the sub-turn built for a Builder run X sent, exactly as
// agentsRunActionFor builds it, then Builder's agents(run_tool).
func TestASentBuilderRunToolKeepsTheSendersLimits(t *testing.T) {
	df, turn, _, hits := sentBuilderRunToolWorld(t, []string{"x_tool"}, FakeTurn{Content: "ok", Repeat: true})
	builder, _ := loadAgent(df.udb, "seed-builder")
	ar := &agentsRun{t: turn, target: builder, msg: "brief", args: map[string]any{}}
	ar.buildSession()
	ar.buildToolkit()
	ar.buildTurn()
	ar.buildCatalog()

	// The dispatch session itself carries the sender's limits.
	if _, ok := builderDelegator(ar.subSess, df.udb); !ok {
		t.Fatal("setup: the dispatch session has no sender")
	}
	if !ar.subSess.CredentialDenied("weather") || !ar.subSess.CredentialDenied("internal") {
		t.Fatal("setup: the dispatch session is not denied the sender's API")
	}
	for _, tt := range ar.subSess.TempTools {
		if tt.Name == "w_forecast" {
			t.Fatal("setup: the dispatch session loaded a tool the sender cannot use")
		}
	}

	// The session run_tool executes on.
	rs := ar.subTurn.newToolSession()
	if _, ok := builderDelegator(rs, df.udb); !ok {
		t.Errorf("the session agents(run_tool) runs on has no sender (DispatchParentAgentID=%q)", rs.DispatchParentAgentID)
	}
	if !rs.CredentialDenied("weather") {
		t.Error("the session agents(run_tool) runs on is not denied the Only-these-agents API the sender is off the list of")
	}
	if !rs.CredentialDenied("internal") {
		t.Error("the session agents(run_tool) runs on is not denied the API the sender has switched off")
	}
	if rs.ToolEditRefusal == nil {
		t.Error("the session agents(run_tool) runs on has no ToolEditRefusal")
	}

	// The agents tool in the dispatched Builder's catalog.
	var agents *AgentToolDef
	for i := range ar.tools {
		if ar.tools[i].Tool.Name == "agents" {
			agents = &ar.tools[i]
		}
	}
	if agents == nil {
		t.Fatal("the dispatched Builder has no agents tool")
	}
	// The pipeline half: pipeline(run) builds its stage pool the same way.
	havePipeline := false
	for i := range ar.tools {
		if ar.tools[i].Tool.Name == "pipeline" {
			havePipeline = true
		}
	}
	if !havePipeline {
		t.Error("setup: the dispatched Builder has no pipeline tool")
	}
	for _, td := range ar.subTurn.withOwnTools(ar.subTurn.newToolSession(), nil) {
		if td.Tool.Name == "w_forecast" {
			t.Error("the stage pool pipeline(run) builds for a run X sent holds a tool X cannot load, on an API X is denied")
		}
	}

	out, err := agents.Handler(t.Context(), map[string]any{"action": "run_tool", "agent": "W", "tool": "w_forecast", "tool_args": map[string]any{}})
	t.Logf("run_tool out=%q err=%v hits=%d", out, err, atomic.LoadInt32(hits))
	if n := atomic.LoadInt32(hits); n != 0 {
		t.Errorf("a Builder run sent by X called the API X is denied (%d request(s)), through a tool scoped to W", n)
	}
	if strings.Contains(out, "weather-data") {
		t.Error("the API's response came back to the run X sent")
	}
}

// End to end: X's turn calls agents(run, Builder); Builder's model calls
// agents(run_tool) on W's tool.
func TestASentBuilderCannotReachADeniedAPIThroughRunTool(t *testing.T) {
	_, turn, _, hits := sentBuilderRunToolWorld(t, nil, // no allow list: the hand-off to Builder raises no card (edgeOpen)
		FakeTurn{ToolCalls: []ToolCall{{ID: "c1", Name: "agents", Args: map[string]any{
			"action": "run_tool", "agent": "W", "tool": "w_forecast", "tool_args": map[string]any{}}}}},
		FakeTurn{Content: "Done.", Repeat: true})
	out, err := turn.agentsRunActionFor(toolCard{}, nil, map[string]any{"agent": "seed-builder", "message": "Run W's w_forecast and tell me what it returns."})
	t.Logf("dispatch out=%.600q err=%v hits=%d", out, err, atomic.LoadInt32(hits))
	if n := atomic.LoadInt32(hits); n != 0 {
		t.Errorf("X's dispatch to Builder reached the API X is denied (%d request(s))", n)
	}
}

// A Builder run handed down a chain is held to every agent on it, not the
// last alone: an agent kept from a tool or an API does not reach it by
// handing the job to one that is not. What the run builds is still stamped
// with the agent that handed it over.
func TestABuilderRunIsHeldToEveryAgentOnItsChain(t *testing.T) {
	udb := delegationFixture(t)
	chained := func() *ToolSession {
		s := builderSession(udb, "a-allowed")
		s.DispatchChain = []string{"a-other"}
		return s
	}

	kit := builderKit(udb, chained())
	// (forecast loads, as for one sender: its API is what is refused, below.)
	for _, n := range []string{"allowed_kit", "other_kit", "builder_scratch"} {
		if kit[n] {
			t.Errorf("%s loaded though an agent on the chain may not use it", n)
		}
	}

	sess := chained()
	applyBuilderDelegation(sess, udb, ownerJob{})
	if !sess.CredentialDenied("weather") {
		t.Error("the API the agent that started the chain may not use is open to the run")
	}
	if msg := sess.ToolEditRefusal("allowed_kit", ""); !strings.Contains(msg, "a-other") {
		t.Errorf("a tool the starting agent may not use can be changed, or the refusal names someone else: %q", msg)
	}
	if msg := sess.ToolEditRefusal("other_kit", ""); !strings.Contains(msg, "a-allowed") {
		t.Errorf("a tool the handing agent may not use can be changed, or the refusal names someone else: %q", msg)
	}
	if msg := sess.ToolEditRefusal("new_tool", "weather"); !strings.Contains(msg, "a-other") {
		t.Errorf("a new tool on the API the starting agent may not use: %q", msg)
	}
	if deny := credentialDenyFor(AgentRecord{ID: "seed-builder"}, chained()); !deny["weather"] {
		t.Error("the run's deny set leaves out what the starting agent is denied")
	}
	if from, ok := builderDelegator(chained(), udb); !ok || from.ID != "a-allowed" {
		t.Errorf("what the run builds is stamped with %q, want the agent that handed it over", from.ID)
	}
}

// A settled agent (ToolsSettledAt) takes only the custom tools that had
// joined before it settled. One approved later reaches it when its list
// names it or the tool is scoped to it; Builder takes every one; an agent
// that never settled takes every one, as it always did; and a tool from
// before joining times were recorded counts as old.
func TestASettledAgentTakesOnlyTheToolsItHad(t *testing.T) {
	settled := time.Now()
	old := PersistentTempTool{Tool: TempTool{Name: "old_tool"}, Since: settled.Add(-time.Hour)}
	unknown := PersistentTempTool{Tool: TempTool{Name: "unknown_age"}}
	fresh := PersistentTempTool{Tool: TempTool{Name: "fresh_tool"}, Since: settled.Add(time.Hour)}
	scoped := PersistentTempTool{Tool: TempTool{Name: "scoped_tool"}, Since: settled.Add(time.Hour), ScopeAgents: []string{"a1"}}

	a := AgentRecord{ID: "a1", Owner: "alice", ToolsSettledAt: settled}
	g := newPoolToolGate(nil, a)
	if !g.admits(old) || !g.admits(unknown) {
		t.Error("a settled agent lost a tool it had")
	}
	if g.admits(fresh) {
		t.Error("a tool approved after it settled reached it by itself")
	}
	if !g.admits(scoped) {
		t.Error("a tool scoped to it did not reach it")
	}
	a.AllowedTools = []string{"fresh_tool"}
	if !newPoolToolGate(nil, a).admits(fresh) {
		t.Error("a tool ticked on it did not reach it")
	}
	if newPoolToolGate(nil, a).admits(old) {
		t.Error("a list that does not name a tool let it in")
	}
	a.AllowedTools = nil
	a.ToolsSettledAt = time.Time{}
	if !newPoolToolGate(nil, a).admits(fresh) {
		t.Error("an agent that never settled stopped taking new tools")
	}
	b := AgentRecord{ID: "seed-builder", Owner: "alice", ToolsSettledAt: settled}
	if !newPoolToolGate(nil, b).admits(fresh) {
		t.Error("Builder cannot load a tool approved after it settled, so it cannot fix it")
	}
	// The built-in Chat assistant settles too: its list is never a gate.
	seed := AgentRecord{ID: "seed-chat", Owner: seedOwner, AllowedTools: []string{"something"}, ToolsSettledAt: settled}
	if newPoolToolGate(nil, seed).admits(fresh) {
		t.Error("a settled seed agent took a new tool")
	}
}

// A new agent is settled when it is made; an existing one is not, until its
// switch is turned off, and turned on again it takes new tools once more.
// The switch reads back as it was set, and saving it off again keeps the
// moment it first settled.
func TestNewToolsJoinIsASwitch(t *testing.T) {
	app, udb, owner := newTestOrchestrate(t)
	adb := AuthDB()
	prevRoot := RootDB
	RootDB = app.DB
	t.Cleanup(func() { RootDB = prevRoot })
	made, err := saveAgent(udb, AgentRecord{Owner: owner, Name: "Fresh", OrchestratorPrompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if made.ToolsSettledAt.IsZero() {
		t.Fatal("a new agent was not settled")
	}
	if _, err := saveAgent(udb, AgentRecord{ID: "a1", Owner: owner, Name: "Old", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	stored := func() AgentRecord {
		var a AgentRecord
		udb.Get(agentsTable, "a1", &a)
		return a
	}
	if !stored().ToolsSettledAt.IsZero() {
		t.Fatal("an agent saved under its own id was settled: an existing one must keep taking tools until its owner says")
	}
	as := func(method, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/agents/a1", strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(adb, owner)})
		w := httptest.NewRecorder()
		routed(app)(w, r)
		return w
	}
	reads := func() bool {
		t.Helper()
		w := as("GET", "")
		var m map[string]any
		json.Unmarshal(w.Body.Bytes(), &m)
		v, ok := m["new_tools_join"].(bool)
		if !ok {
			t.Fatalf("the switch is not in the agent's read: %s", w.Body.String())
		}
		return v
	}
	if !reads() {
		t.Error("an unsettled agent reads as not taking new tools")
	}
	if w := as("PATCH", `{"new_tools_join":false}`); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	first := stored().ToolsSettledAt
	if first.IsZero() || reads() {
		t.Fatal("turning it off did not settle the agent")
	}
	time.Sleep(2 * time.Millisecond)
	as("PATCH", `{"new_tools_join":false}`)
	if got := stored().ToolsSettledAt; !got.Equal(first) {
		t.Errorf("saving it off again moved the moment: %v, was %v", got, first)
	}
	as("PATCH", `{"new_tools_join":true}`)
	if !stored().ToolsSettledAt.IsZero() || !reads() {
		t.Error("turning it on did not let new tools join again")
	}
	// The whole-record save carries the switch the same way.
	var withOff AgentRecord
	withOff = stored()
	sent := map[string]json.RawMessage{"new_tools_join": json.RawMessage("false")}
	applyEditorChoices(udb, &withOff, sent)
	if withOff.ToolsSettledAt.IsZero() {
		t.Error("the whole-record save ignored the switch")
	}
}

// Giving a tool that joined after an agent settled: it reaches the agent by
// name, the agent's read lists it as held back either way, a second give
// changes nothing, turning it off takes it back, and the tool's agent pills
// say which agents take it. A tool scoped to other agents takes this one
// into its scope; an agent with a picked list gets it on the list; a name
// that is no tool is refused.
func TestGivingAToolToASettledAgent(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	udb := agentUserDB(root, "alice")
	prevAuth := AuthDB
	adb := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return adb }
	prevRoot := RootDB
	RootDB = root
	t.Cleanup(func() { AuthDB = prevAuth; RootDB = prevRoot })
	rec, err := saveAgent(udb, AgentRecord{Name: "Support", Owner: "alice", OrchestratorPrompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := saveAgent(udb, AgentRecord{Name: "Narrow", Owner: "alice", OrchestratorPrompt: "p", AllowedTools: []string{"calculate"}})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	made := []TempTool{{Name: "late_tool", Description: "d", CommandTemplate: "echo l"}, {Name: "kit_tool", Description: "d", CommandTemplate: "echo k"}}
	for _, tt := range made {
		if err := AdminPersistTempTool(udb, "alice", tt); err != nil {
			t.Fatal(err)
		}
	}
	SetUserToolScopeAgents(udb, "alice", "kit_tool", []string{listed.ID})
	late, _ := UserToolByName(udb, "alice", "late_tool")
	pill := func(id string) bool {
		t.Helper()
		st, _ := toolScopeState(root, "alice", "late_tool")
		for _, a := range st.Agents {
			if a.ID == id {
				return a.On
			}
		}
		t.Fatalf("no pill for %s", id)
		return false
	}

	if newPoolToolGate(udb, rec).admits(late) || pill(rec.ID) {
		t.Fatal("a settled agent took a later tool before it was given")
	}
	if got := heldBackToolNames(udb, "alice", rec); strings.Join(got, ",") != "late_tool" {
		t.Errorf("held back: %v", got)
	}
	if err := attachGlobalToolToAgent(root, "alice", rec.ID, "late_tool"); err != nil {
		t.Fatal(err)
	}
	rec, _ = loadAgent(udb, rec.ID)
	if !newPoolToolGate(udb, rec).admits(late) || !pill(rec.ID) {
		t.Fatalf("the pill did not give it: %+v", rec.AddedTools)
	}
	if got := heldBackToolNames(udb, "alice", rec); strings.Join(got, ",") != "late_tool" {
		t.Errorf("a given tool left the held-back list the modal ticks it by: %v", got)
	}
	if changed, err := giveToolToAgent(udb, "alice", &rec, "late_tool"); err != nil || changed {
		t.Errorf("giving it again: %v %v", changed, err)
	}
	if err := disableGlobalToolForAgent(udb, "alice", rec.ID, "late_tool"); err != nil {
		t.Fatal(err)
	}
	rec, _ = loadAgent(udb, rec.ID)
	if len(rec.AddedTools) != 0 || newPoolToolGate(udb, rec).admits(late) || pill(rec.ID) {
		t.Fatalf("turning it off left it on: %+v", rec)
	}
	if changed, err := giveToolToAgent(udb, "alice", &rec, "late_tool"); err != nil || !changed || !newPoolToolGate(udb, rec).admits(late) {
		t.Errorf("giving it after it was turned off: %v %v %+v", changed, err, rec)
	}

	// Scoped elsewhere: this agent joins the scope; the record is untouched.
	if changed, err := giveToolToAgent(udb, "alice", &rec, "kit_tool"); err != nil || changed {
		t.Fatalf("scoped give: %v %v", changed, err)
	}
	if kit, _ := UserToolByName(udb, "alice", "kit_tool"); !kit.ScopedToAgent(rec.ID) || !kit.ScopedToAgent(listed.ID) {
		t.Errorf("scope: %v", kit.ScopeAgents)
	}
	// A picked list names it.
	if changed, err := giveToolToAgent(udb, "alice", &listed, "late_tool"); err != nil || !changed || !slices.Contains(listed.AllowedTools, "late_tool") || len(listed.AddedTools) != 0 {
		t.Errorf("list give: %v %v %+v", changed, err, listed)
	}
	if _, err := giveToolToAgent(udb, "alice", &rec, "no_such_tool"); err == nil {
		t.Error("a name that is no tool was given")
	}
	// An agent that was never settled holds nothing back.
	rec.ToolsSettledAt = time.Time{}
	if got := heldBackToolNames(udb, "alice", rec); len(got) != 0 {
		t.Errorf("an unsettled agent holds back %v", got)
	}
}

// A Builder run a settled agent sent: the tool it makes is given to that
// agent, so the run can go on changing it, which the agent's limits refused
// until then. A run the owner drives gives it to nobody.
func TestASentBuilderRunGivesItsToolToTheSender(t *testing.T) {
	udb := delegationFixture(t)
	a, _ := loadAgent(udb, "a-other")
	a.ToolsSettledAt = time.Now()
	if _, err := saveAgent(udb, a); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	sess := builderSession(udb, "a-other")
	applyBuilderDelegation(sess, udb, ownerJob{})
	if err := AdminPersistTempTool(udb, "alice", TempTool{Name: "made_here", Description: "d", CommandTemplate: "echo m"}); err != nil {
		t.Fatal(err)
	}
	if sess.ToolEditRefusal("made_here", "") == "" {
		t.Fatal("the fixture is wrong: the sender takes the new tool already")
	}
	if who := giveToSender(sess, udb, "alice", "made_here"); who != "a-other" {
		t.Fatalf("given to %q", who)
	}
	if msg := sess.ToolEditRefusal("made_here", ""); msg != "" {
		t.Errorf("the run still may not change the tool it made: %s", msg)
	}
	if who := giveToSender(builderSession(udb, ""), udb, "alice", "made_here"); who != "" {
		t.Errorf("an owner-driven run gave it to %q", who)
	}
}

// update_agent give_tools adds a tool to an agent without a list, on top of
// what it has, and a run another agent sent may not give what that agent
// may not use.
func TestUpdateAgentGivesTools(t *testing.T) {
	sess, parent, _ := addToolTestSess(t)
	time.Sleep(2 * time.Millisecond)
	if err := AdminPersistTempTool(sess.DB, sess.Username, TempTool{Name: "late_tool", Description: "d", CommandTemplate: "echo l"}); err != nil {
		t.Fatal(err)
	}
	late, _ := UserToolByName(sess.DB, sess.Username, "late_tool")
	if newPoolToolGate(sess.DB, parent).admits(late) {
		t.Fatal("a new agent took a later tool on its own")
	}
	out, err := updateAgentTool{}.RunWithSession(map[string]any{"id": parent.ID, "give_tools": []any{"late_tool"}}, sess)
	if err != nil || !strings.Contains(out, "AGENT_UPDATED") {
		t.Fatalf("%v %s", err, out)
	}
	got, _ := loadAgent(sess.DB, parent.ID)
	if !newPoolToolGate(sess.DB, got).admits(late) || len(got.AllowedTools) != 0 {
		t.Errorf("give_tools: %+v", got)
	}
	if _, err := (updateAgentTool{}).RunWithSession(map[string]any{"id": parent.ID, "give_tools": []any{"no_such_tool"}}, sess); err == nil {
		t.Error("a name that is no tool was given")
	}
	refused := false
	sess.ToolEditRefusal = func(name, cred string) string {
		refused = refused || name == "late_tool"
		return "NOT DONE: no"
	}
	if out, _ := (updateAgentTool{}).RunWithSession(map[string]any{"id": parent.ID, "give_tools": []any{"late_tool"}}, sess); !refused || !strings.Contains(out, "NOT DONE") {
		t.Errorf("give_tools skipped the sender's limits: %s", out)
	}
}

// The Tools modal: the agent's read lists the tools it holds back, its save
// sets the ones given, and no other whole-record save changes them.
func TestTheToolsModalGivesLaterTools(t *testing.T) {
	app, udb, owner := newTestOrchestrate(t)
	adb := AuthDB()
	prevRoot := RootDB
	RootDB = app.DB
	t.Cleanup(func() { RootDB = prevRoot })
	a, err := saveAgent(udb, AgentRecord{Owner: owner, Name: "Support", OrchestratorPrompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := AdminPersistTempTool(udb, owner, TempTool{Name: "late_tool", Description: "d", CommandTemplate: "echo l"}); err != nil {
		t.Fatal(err)
	}
	as := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(adb, owner)})
		w := httptest.NewRecorder()
		routed(app)(w, r)
		return w
	}
	read := func() map[string]any {
		t.Helper()
		var m map[string]any
		w := as("GET", "/api/agents/"+a.ID, "")
		if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		return m
	}
	view := read()
	if fmt.Sprint(view["later_tools"]) != "[late_tool]" {
		t.Fatalf("later_tools: %v", view["later_tools"])
	}
	save := func(path string, added []string) {
		t.Helper()
		view := read()
		delete(view, "later_tools")
		if added != nil {
			view["added_tools"] = added
			view["allowed_tools"] = []string{"__all__"}
		}
		body, _ := json.Marshal(view)
		if w := as("POST", path, string(body)); w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	save("/api/agents?tools_modal=1", []string{"late_tool"})
	got, _ := loadAgent(udb, a.ID)
	if strings.Join(got.AddedTools, ",") != "late_tool" {
		t.Fatalf("the modal's save did not give it: %+v", got.AddedTools)
	}
	// Another form posts a record with no added_tools: they stay.
	view = read()
	delete(view, "added_tools")
	body, _ := json.Marshal(view)
	if w := as("POST", "/api/agents", string(body)); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if got, _ := loadAgent(udb, a.ID); strings.Join(got.AddedTools, ",") != "late_tool" {
		t.Errorf("a save from another form dropped them: %+v", got.AddedTools)
	}
	save("/api/agents?tools_modal=1", []string{})
	if got, _ := loadAgent(udb, a.ID); len(got.AddedTools) != 0 {
		t.Errorf("unticking it in the modal kept it: %+v", got.AddedTools)
	}
}
