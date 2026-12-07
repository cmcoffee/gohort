package orchestrate

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

func sizedTool(name string, bytes int) AgentToolDef {
	return AgentToolDef{Tool: Tool{Name: name, Description: strings.Repeat("d", bytes)}}
}

func fitNames(tools []AgentToolDef) []string {
	var out []string
	for _, td := range tools {
		out = append(out, td.Tool.Name)
	}
	return out
}

// Builder's prompt and catalog filled a 64k model before any history. On a
// small window the largest schemas step down behind load_tool until the fixed
// part fits; on a big one nothing moves.
func TestTheCatalogStepsDownToFitTheWindow(t *testing.T) {
	tools := []AgentToolDef{
		sizedTool("app_def", 120000), // ~30k tokens
		sizedTool("create_agent", 52000),
		sizedTool("workspace", 15000),
		sizedTool("load_tool", 3500),
		sizedTool("ask_user", 9000),
	}
	keep := func(n string) bool { return catalogKeepAlways[n] }

	sent, held, over := fitToolsToWindow(tools, 13000, 204800, keep)
	if len(held) != 0 || len(sent) != len(tools) || over != 0 {
		t.Errorf("a 200k window held back %v", fitNames(held))
	}
	if sent, held, _ := fitToolsToWindow(tools, 13000, 0, keep); len(held) != 0 || len(sent) != len(tools) {
		t.Error("an unknown window must hold nothing back")
	}

	sent, held, over = fitToolsToWindow(tools, 13000, 64000, keep)
	if got := strings.Join(fitNames(held), ","); got != "app_def,create_agent" {
		t.Errorf("held %q, want the two largest", got)
	}
	if got := strings.Join(fitNames(sent), ","); got != "workspace,load_tool,ask_user" {
		t.Errorf("sent %q, in catalog order", got)
	}
	if over != 0 {
		t.Errorf("still over by %d", over)
	}

	// A kept tool is never held, even when it is the largest.
	keepApp := func(n string) bool { return keep(n) || n == "app_def" }
	_, held, over = fitToolsToWindow(tools, 13000, 64000, keepApp)
	for _, td := range held {
		if td.Tool.Name == "app_def" || td.Tool.Name == "load_tool" || td.Tool.Name == "ask_user" {
			t.Errorf("held a kept tool: %s", td.Tool.Name)
		}
	}
	if over == 0 {
		t.Error("with app_def kept the catalog cannot fit 64k: the overage must be reported")
	}
}

// What the agent does not use steps down before what it does. Size alone held
// back the largest first, and workspace, Chat's most used tool, is among the
// largest; schedule, the largest, was called 12 times in five days of every
// agent's turns.
func TestUnusedToolsStepDownBeforeUsedOnes(t *testing.T) {
	now := time.Now()
	tools := []AgentToolDef{
		sizedTool("workspace", 50000),
		sizedTool("schedule", 40000),
		sizedTool("bridge", 20000),
		sizedTool("recall", 10000),
		sizedTool("load_tool", 3500),
	}
	used := map[string]time.Time{
		"workspace": now.Add(-time.Hour),
		"recall":    now.Add(-48 * time.Hour),
		"schedule":  now.Add(-40 * 24 * time.Hour), // not in toolUnusedAfter
	}
	keep := func(n string) bool { return catalogKeepAlways[n] }
	f := catalogFit{sysTokens: 7000, window: 60000, keep: keep, lastUsed: used, now: now}

	_, held, _ := f.fit(tools)
	if got := strings.Join(fitNames(held), ","); got != "schedule,bridge" {
		t.Errorf("held %q, want the unused ones, largest first", got)
	}
	if _, held, _ := fitToolsToWindow(tools, 7000, 60000, keep); fitNames(held)[0] != "workspace" {
		t.Errorf("with no record of use the largest goes first, as before: %v", fitNames(held))
	}

	// Once every tool's use has been recorded a week, a small window keeps
	// stepping unused tools down toward 30%, but a tool in use only to reach
	// 40%: held back, it would cost a load_tool every turn.
	f.since = now.Add(-8 * 24 * time.Hour)
	more := append(append([]AgentToolDef(nil), tools...), sizedTool("video", 2000))
	_, held, _ = f.fit(more)
	if got := strings.Join(fitNames(held), ","); got != "schedule,bridge,video" {
		t.Errorf("held %q on a settled small window, want every unused tool and no used one", got)
	}
	// Past 40% with every unused tool gone, a used one does step down.
	f.sysTokens = 20000
	if _, held, _ = f.fit(more); !strings.Contains(strings.Join(fitNames(held), ","), "workspace") {
		t.Errorf("held %v: still over 40%%, the largest used tool goes", fitNames(held))
	}
	f.sysTokens = 7000
	// Not before the record settled: a tool's absence from a record a day old
	// says nothing, and the small unused one stays.
	f.since = now.Add(-24 * time.Hour)
	if _, held, _ = f.fit(more); strings.Contains(strings.Join(fitNames(held), ","), "video") {
		t.Errorf("held %v before the record settled", fitNames(held))
	}
	// Under 40% but over 30% on a settled small window, the unused still go.
	f.since = now.Add(-8 * 24 * time.Hour)
	light := []AgentToolDef{sizedTool("workspace", 50000), sizedTool("video", 2000), sizedTool("load_tool", 3500)}
	if _, held, _ = f.fit(light); strings.Join(fitNames(held), ",") != "video" {
		t.Errorf("held %v between 30%% and 40%%, want the unused one", fitNames(held))
	}
	// And never on a large window: under 40% of 128k, nothing moves.
	f.window, f.sysTokens = 128000, 20000
	if _, held, _ := f.fit(tools); len(held) != 0 {
		t.Errorf("a 128k window held back %v", fitNames(held))
	}
}

// A message from a record's page or window reaches Builder light: the record's
// own tools in full and the rest of its catalog behind load_tool, ~25k tokens
// of schemas for weather, flights and music not prefilled for a question about
// one machine. Loaded when the work needs one; kept once used in the
// conversation. The same Builder from Agents is full.
func TestARecordConversationStartsLight(t *testing.T) {
	T, udb, user := newTestOrchestrate(t)
	pinRootDB(t)
	toolNames := func(f *FakeLLM, i int) map[string]bool {
		got := map[string]bool{}
		for _, tl := range f.Config(i).Tools {
			got[tl.Name] = true
		}
		return got
	}
	send := func(f *FakeLLM, msg string) {
		T.LLM = f
		r := asUser(httptest.NewRequest("POST", "/api/machines/new/conversation/send?n=k1",
			strings.NewReader(`{"message":"`+msg+`","session_id":"s-rec"}`)), user)
		T.recordSend(httptest.NewRecorder(), r, user, udb, recordRef{Kind: "machine", New: "k1"},
			machineRecordAbout(MachineDef{}, true), proposeMachineToolDef(MachineDef{}, true))
	}

	// Asked for workspace by load_tool, then answered.
	light := &FakeLLM{Turns: []FakeTurn{
		{ToolCalls: []ToolCall{{ID: "1", Name: "load_tool", Args: map[string]any{"names": []any{"workspace"}}}}},
		{Content: "Loaded.", Repeat: true},
	}}
	send(light, "what does this do?")
	first := toolNames(light, 0)
	for _, want := range []string{"propose_machine", "machine", "agents", "load_tool", "ask_user"} {
		if !first[want] {
			t.Errorf("a record conversation lacks %s: %v", want, first)
		}
	}
	// pipeline, ~9 KB, is the other kind's tool: not this conversation's.
	for _, held := range []string{"workspace", "tool_def", "create_agent", "app_def", "pipeline"} {
		if first[held] {
			t.Errorf("a record conversation sent %s in full", held)
		}
	}
	sys := light.Config(0).SystemPrompt
	if !strings.Contains(sys, "## More tools (load before use)") || !strings.Contains(sys, "- `workspace` ") {
		t.Error("the held-back tools are not listed for load_tool")
	}
	if !toolNames(light, 1)["workspace"] {
		t.Error("a held-back tool did not load")
	}

	// Used in this conversation: still there on the next message.
	recordToolSuccess(udb, builderID, "s-rec", "workspace")
	again := &FakeLLM{Turns: []FakeTurn{{Content: "ok", Repeat: true}}}
	send(again, "and now?")
	if got := toolNames(again, 0); !got["workspace"] || got["tool_def"] {
		t.Errorf("a tool used in the conversation stepped down, or one never used came back: %v", got)
	}

	// From Agents: everything.
	full := &FakeLLM{Turns: []FakeTurn{{Content: "ok", Repeat: true}}}
	T.LLM = full
	builder, _ := loadAgent(udb, builderID)
	T.handleSend(httptest.NewRecorder(), asUser(httptest.NewRequest("POST", "/api/send?agent_id="+builderID,
		strings.NewReader(`{"message":"hi","session_id":"s-agents"}`)), user), udb, user, builder)
	got := toolNames(full, 0)
	if !got["workspace"] || !got["tool_def"] || strings.Contains(full.Config(0).SystemPrompt, "## More tools (load before use)") {
		t.Errorf("Builder in Agents was held back: %v", got)
	}
}

// The host's proposal tool is sent because it is the host's, not because the
// turn's context happens to name it (which today it does, so the send above
// cannot tell the two apart).
func TestARecordConversationKeepsTheHostsTool(t *testing.T) {
	turn := &chatTurn{recordKind: "machine", appTools: []AgentToolDef{{Tool: Tool{Name: "propose_machine"}}}}
	keep := turn.recordLightKeep(func(string) bool { return false })
	if !keep("propose_machine") || !keep("machine") || keep("pipeline") || keep("workspace") {
		t.Error("the light set is the host's tool and the record's own tool, nothing else unless used")
	}
}
