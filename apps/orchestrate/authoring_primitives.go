package orchestrate

// The app, pipeline and machine managers on every path an author runs.
//
// They are built on a turn, so builderAuthoringTools, which has only a
// session, cannot carry them, and the dispatch paths added that alone. A
// Builder another agent sent therefore had no app_def, and told the person
// "app_def isn't actually available in this deployment" while it is on
// Builder's own chat surface.

import (
	"context"
	"strings"
	"sync"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/toolscript"
)

// authoringPrimitiveToolDefs are the managers for what an author makes
// besides agents and tools.
//
// pipeline (create / update / run / list / get / delete): declarative
// multi-stage workflows. Other agents RUN pipelines through their attached
// run_<pipeline> tools, not this management surface.
//
// machine (create / update / list / get / delete): session-resident phase
// machines. Other agents run the one they are pointed at, and leave it with
// change_phase.
//
// app_def (create / update / list / get / delete): data-driven gohort apps
// served at /apps/<slug>/, so "build me an app" gets a real app instead of a
// standalone HTML file.
func (t *chatTurn) authoringPrimitiveToolDefs() []AgentToolDef {
	return []AgentToolDef{t.pipelineGroupedToolDef(), t.machineGroupedToolDef(), t.appDefToolDef()}
}

// authoringPrimitivesFor builds the managers for a dispatched author, on a
// stand-in turn carrying the run's identity and the sending agent's limits.
func (T *OrchestrateApp) authoringPrimitivesFor(ctx context.Context, target AgentRecord, user string, udb Database, sess *ToolSession) []AgentToolDef {
	t := &chatTurn{app: T, agent: target, user: user, udb: udb, ctx: ctx, network: sess.Network, editRefusal: sess.ToolEditRefusal}
	return t.authoringPrimitiveToolDefs()
}

// appDelegationRefusal is what a Builder run another agent sent may not
// save: an app whose scripts use an API or a tool that agent may not use.
// App scripts run with the owner's credentials, so an app is the same side
// door tool_def is closed against. The whole app is checked, not the change:
// rewriting a script that already declares a credential uses it just the
// same. "" on an owner's own run.
func (t *chatTurn) appDelegationRefusal(spec AppSpec) string {
	if t == nil || t.editRefusal == nil {
		return ""
	}
	check := func(caps []string) string {
		for _, c := range caps {
			c = strings.TrimSpace(c)
			if name, ok := strings.CutPrefix(c, "tool:"); ok {
				if msg := t.editRefusal(strings.TrimSpace(name), ""); msg != "" {
					return msg
				}
				continue
			}
			for _, p := range []string{"secret:", "fetch_via:", "connect:"} {
				if cred, ok := strings.CutPrefix(c, p); ok {
					if msg := t.editRefusal("", strings.TrimSpace(cred)); msg != "" {
						return msg
					}
				}
			}
		}
		return ""
	}
	for _, d := range spec.DataSources {
		if msg := check(d.Capabilities); msg != "" {
			return msg
		}
	}
	for _, a := range spec.Actions {
		if msg := check(a.Capabilities); msg != "" {
			return msg
		}
	}
	return ""
}

// builderScriptReads are app_def's actions that only read, and the arguments
// each takes: what a tool_script may call app_def for. Checked against the
// handler's own switch by TestBuildersScriptReadsOnlyReadingActions.
var builderScriptReads = []toolscript.ReadAction{
	{Name: "get", Params: []string{"id", "script", "section_id"}},
	{Name: "list"},
	{Name: "stores"},
	{Name: "revisions", Params: []string{"id"}},
}

// BuilderToolScriptKey is the prompt-registry key for what an author is told
// about tool_script. It rides on the tool (Tool.Prompt), so it is in the
// prompt exactly when the tool is in the catalog, and a turn without
// tool_script (Measure's setting without it) is not told of a tool it lacks.
const BuilderToolScriptKey = "agent.builder.tool_script"

// builderToolScriptShipped says when to reach for tool_script. Offered with
// only its own description, Builder never called it: two Measure runs on the
// app tasks read one file a call, 14 to 23 workspace calls a task, with the
// same read repeated two to four times.
const builderToolScriptShipped = `Reads come in groups when you work on an app: app.json and each file it names, a script and the lib it imports, every file a grep turned up, app_def get and revisions for the same app. Send such a group as ONE tool_script instead of one call per file: the script reads each with call_tool, prints the parts you need, and the whole group comes back in one round. For example, to read an app's backend before changing it:

for f in ["app.json", "page.html", "data/items.py", "actions/save_item.py"]:
    print("== " + f)
    print(call_tool("workspace", action="cat", path="<slug>.app/" + f))

A single read stays a direct call. Every change is a direct call too (workspace write and edit, app_def checkout, run and publish): a script can only read.`

func init() {
	RegisterPromptBlock(PromptBlock{
		Key:      BuilderToolScriptKey,
		Title:    "Builder: reading in one round with tool_script",
		Category: "Builder",
		Gate:     "Turns of an author (Builder) whose catalog offers tool_script.",
		Text:     builderToolScriptShipped,
	})
}

// measureWithoutScript marks a measure's sessions that run without
// tool_script (Measure's "Builder, app tasks, without tool_script").
var measureWithoutScript sync.Map // session id -> true

// withToolScript adds tool_script to an author's catalog: a chain of reads in
// one round (docs/design/code-mode.md), over the workspace and app_def the
// catalog holds, their reading actions only. Built from the catalog as it
// stands, so it reaches nothing a rule, a phase or the owner took out of it.
// The catalog unchanged for an agent that does not author, or when neither
// tool is in it.
func (t *chatTurn) withToolScript(tools []AgentToolDef) []AgentToolDef {
	if !agentCanAuthor(t.agent) {
		return tools
	}
	if _, off := measureWithoutScript.Load(t.chatSessionID()); off {
		return tools
	}
	var reads []AgentToolDef
	for _, td := range tools {
		switch td.Tool.Name {
		case toolscript.Name:
			return tools
		case "workspace":
			ct, ok := LookupChatTool("workspace")
			if g, grouped := ct.(*GroupedTool); ok && grouped {
				if view, ok := toolscript.GroupedReads(td, g); ok {
					reads = append(reads, view)
				}
			}
		case "app_def":
			reads = append(reads, toolscript.Reads(td, builderScriptReads...))
		}
	}
	if len(reads) == 0 {
		return tools
	}
	script, err := toolscript.New(reads...)
	if err != nil {
		Log("[orchestrate] tool_script not offered: %v", err)
		return tools
	}
	script.Tool.Prompt = EffectivePromptText(BuilderToolScriptKey, builderToolScriptShipped)
	return append(tools, script)
}
