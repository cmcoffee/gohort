package orchestrate

import (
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
