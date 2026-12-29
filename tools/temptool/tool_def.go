// tool_def — grouped management tool consolidating list_temp_tools,
// create_temp_tool, create_api_tool, and delete_temp_tool into one
// catalog entry with action="<list|create|delete|help>".
//
// Brief catalog description points the LLM at action="help" for the
// full usage spec. Reduces prompt budget consumed by 4 separate tool
// descriptions every round.

package temptool

import (
	"encoding/json"
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/textutil"
	"github.com/cmcoffee/gohort/core/toolcat"
	"github.com/cmcoffee/gohort/core/toolnote"
)

// jobDesc documents the job spec for an api tool whose API answers with a job
// to wait for (core/apijob).
const jobDesc = "(api, optional) For an API that answers with a JOB instead of the result (song/video/image generation, transcription, exports): the tool waits it out itself. " +
	"{id_path: where the job id is in the submit response, poll_url: where to ask how it is going ({id} = the id; relative to url_template's host is fine), ready_path: the field that says done, ready_values: [values meaning done] (omit: any non-empty value), " +
	"error_path + error_values + error_detail_path: how it says it failed, result_path: the part of the final response to return, " +
	"file_url_path: where the finished FILE's URL is (or file_url_template with {tokens} + file_fields {token: path}), file_name, interval_secs (default 3), max_secs (default 300, up to 3600), expect_secs: how long a job usually takes}. " +
	"Paths are dot-paths (\"data.status\", \"outputs.0.url\", \"{id}.outputs\"). A file is fetched and DELIVERED to the user. A job with expect_secs past a minute or so runs in the background and reports when done. Never write a polling loop in a script for this."

// responseExtractDesc documents the response_extract spec for the tool_def
// schema. Shared across the create/action/update schemas so the shape stays
// consistent. Namespace-agnostic (local names) is the headline — it's what
// makes XML/CalDAV parseable without hand-written ElementTree/xpath.
const responseExtractDesc = "(api mode, optional) Parse an XML response into JSON declaratively: prefer it over a hand-written XML pipe or script. Shape {\"select\":\"<repeating element>\", \"where\":{...}, \"fields\":{\"<out>\":\"<selector>\"}}; matching is by local element name, namespaces ignored. Full grammar, selectors, filters, and a worked example: tool_def(action=\"help\")."

// BuildToolDef constructs the tool_def grouped tool. NOT globally
// registered — callers (Builder's catalog assembly) construct a
// fresh instance per session so the tool can't be reached except via
// explicit code import. Returns the ready-to-use *GroupedTool.
func BuildToolDef() *GroupedTool {
	gt := NewGroupedTool("tool_def",
		"Manage runtime-defined tools: wrappers around shell commands or registered API credentials. Use to list what's defined, create a new one, delete one you no longer need. Call action=\"help\" for the full usage spec including the workspace-first flow for wrapping scripts.")
	// Its actions are described in this code: a judge may read a call by them.
	gt.SetFrameworkWords(true)
	gt.SetHelpPreamble(helpText)
	// tool_def is serial-fire per batch: when the LLM bundles several
	// tool_def calls in one response (the classic [delete X, create Y]
	// replace, or two edits), they all run — but SEQUENTIALLY in submission
	// order, so the delete lands before the create and two writes can't race
	// the same record. Single-fire used to run only the first and SKIP the
	// rest, which fired the delete and dropped the recreate — leaving the
	// tool gone and costing a round to notice. Serial-fire keeps each
	// mutation ordered and visible while letting a legit multi-step edit
	// complete in one turn.
	gt.SetSerialFirePerBatch(true)
	// Decline the BLANKET fence and apply it per-action instead. Nearly every
	// action returns framework-authoring text (create/update/delete/list/get
	// confirmations) — not external content — and the union Caps() carry
	// CapNetwork only because "test" makes real calls, so fencing the whole tool
	// would wrap all that authoring output in an external-content warning.
	// "test" IS the exception and fences itself: it fires the authored tool at a
	// real endpoint and hands back the response. Any future action that returns
	// fetched content must do the same.
	gt.SetTrustedOutput(true)

	gt.AddAction("list", &GroupedToolAction{
		Description: "List all session-scoped + persistent tools currently available to you. Returns name, mode (shell|api), and a one-line description for each.",
		Params:      map[string]ToolParam{"app": appParam},
		Required:    nil,
		// Listing is read-only metadata. No caps required — gating is
		// done at runtime when a created tool is actually dispatched.
		Caps:         nil,
		NeedsConfirm: false,
		Handler: withApp(func(args map[string]any, sess *ToolSession) (string, error) {
			if sess == nil {
				return "", fmt.Errorf("requires a session")
			}
			return listGrouped(args, sess)
		}),
	})

	gt.AddAction("create", &GroupedToolAction{
		Description: "Define a new runtime tool for THIS session. **THIS IS THE CREATION CALL (JUST CALL IT**), it IS the act of creation and persists automatically with NO approval step; never ask the user's permission first or say an admin must register it. After iterate-and-test (local(write) + local(run) to validate a script), the next step is ALWAYS tool_def(action=\"create\"...), without it you've written a script, not authored a tool. **COMPOSE BEFORE YOU BUILD**: if an existing tool already does part of the work (web_search for search, fetch_url for an HTTPS fetch, find_image / fetch_image / download_video for media), prefer chaining it via mode=\"pipeline\" (pipeline_steps) with a shell-mode tool for local processing, DON'T reimplement what the framework already gives you. CHOOSE MODE: (a) \"api\", a single HTTPS endpoint the framework can't already reach (credential=\"no_auth\" for public APIs, or a registered credential name); (b) \"toolbox\", MULTIPLE related endpoints under one tool name (a whole API surface: GitHub, Stripe, the moltbook social API), one catalog entry with action=\"<sub>\" dispatch sharing one credential. Toolboxes live ONLY here (`add_tool` can't build one); change a SINGLE action with action=\"update\" (actions=[{name...changed fields}]) rather than recreating; (c) \"shell\", local computation/parsing/scripting on data the caller passes in, NOT network fetches; build a script tool in a folder instead of here: action=\"checkout\", then run and publish; (d) \"pipeline\", a deterministic chain of existing tools (e.g. fetch_url → your shell processor), or a saved pipeline turned into a tool with from_pipeline (the tool keeps the copy; do not leave a pipeline beside a tool made from it). For an adaptive multi-step LLM workflow author no tool at all: use the standalone pipeline tool. Do NOT wrap an HTTPS endpoint in a Python+urllib or curl script, that path is plagued by invented method names, homoglyph URL bugs, and JSON errors that don't exist in api/toolbox/pipeline mode. Required: name, description, mode, plus mode-specific fields, api: credential, url_template, method, params (optional body_template, response_pipe); toolbox: credential + actions[{name, description, url_template, params...}]; shell: command_template + params (script_body for non-trivial scripts); pipeline: pipeline_tools + pipeline_steps. Tools are immediately callable and persist across sessions: Builder's land in your user-wide pool (all your agents); every other agent's land on that agent's OWN record. Call action=\"help\" for the full spec + examples.",
		Params: map[string]ToolParam{
			"app":               appParam,
			"name":              {Type: "string", Description: "Tool name (snake_case, must not match an existing tool)."},
			"description":       {Type: "string", Description: "(required) What the tool does and when to reach for it, in ONE or TWO sentences. This line is re-sent on every turn for the life of the tool: no worked examples, no restating the params, no failure modes. Hard cap 500 characters."},
			"mode":              {Type: "string", Description: "\"api\" (one HTTPS endpoint) - \"toolbox\" (several endpoints under one name, action=\"<sub>\" dispatch) - \"shell\" (local script) - \"pipeline\" (chain existing tools). See action=\"help\"."},
			"params":            {Type: "object", Description: "Object of {param: {type, description, default?}}. Types: string|integer|number|boolean|array|object. default is sent when the caller omits the param. Keep each description to one line: what the value is, plus the format only if it isn't obvious (cap 250 chars). On a toolbox, top-level params (and method, content_type, headers, required) are shared by every action unless the action sets its own. Full rules + coercion in action=\"help\"."},
			"command_template":  {Type: "string", Description: "(shell) Shell command with {param} placeholders. Use script_body for anything non-trivial. See action=\"help\" for the sandbox fact sheet."},
			"script_body":       {Type: "string", Description: "(shell or toolbox, optional) Full script source, written to the workspace and run. On a toolbox it is the ONE script its command actions run (each action passes its own arguments in command_template); set it on the toolbox, beside name and mode, never inside an action. Python3 stdlib only: no pip. See action=\"help\"."},
			"script_name":       {Type: "string", Description: "(shell mode, optional) Filename for script_body. Defaults to \"script.py\". Match the script's language (e.g. \"run.sh\"): the extension drives interpreter selection when command_template is omitted."},
			"credential":        {Type: "string", Description: "(api/toolbox, optional) Name of a registered secure credential; auth is injected server-side and never reaches you. Use \"no_auth\" for public APIs. See action=\"help\"."},
			"url_template":      {Type: "string", Description: "(api mode) URL template with {param} placeholders, URL-encoded at dispatch. A path placeholder keeps its slashes as real separators, which is right for /repos/{owner_repo} or a CalDAV path. When the API wants a NESTED PATH as one segment (GitLab's files endpoint is the common case), write {param:encoded} and the whole value is percent-encoded, slashes included. Pass NATURAL values either way: pre-encoding a value yourself yields %25 where you meant %."},
			"method":            {Type: "string", Description: "(api mode) HTTP method. Default GET."},
			"body_template":     {Type: "string", Description: "(api) Request body with {param} placeholders, JSON-encoded and validated by default. See action=\"help\"."},
			"headers":           {Type: "object", Description: "(api, optional) Extra request headers as {name: value}. See action=\"help\"."},
			"content_type":      {Type: "string", Description: "(api, optional) Content-Type for the body. Empty = application/json; any other value switches to raw substitution."},
			"response_pipe":     {Type: "string", Description: "(api, optional) sh -c filter over the response body (jq/awk/sed) to keep noise out of your context. The call's params are in its environment ($name). See action=\"help\" for the jq gotchas."},
			"response_extract":  {Type: "object", Description: responseExtractDesc},
			"job":               {Type: "object", Description: jobDesc},
			"notes":             {Type: "string", Description: "(optional) Notes for whoever edits this tool next, kept with it and never shown to the model choosing tools: what it works around, why a param is optional, what was tried and failed, what its output looks like."},
			"category":          {Type: "string", Description: "Short grouping label for the tool catalog (e.g. \"Calendar\", \"Moltbook\")."},
			"required":          {Type: "array", Items: &ToolParam{Type: "string"}, Description: "Param names that must be supplied. Omit for none. A param can also be marked required: true in its own object. On a toolbox, a top-level list is shared by every action that sets none."},
			"state_path":        {Type: "string", Description: "(shell, optional) Workspace subdirectory this tool may persist state in."},
			"hook_capabilities": {Type: "array", Items: &ToolParam{Type: "string"}, Description: "(shell or toolbox, optional) Extra sandbox capabilities the script needs, e.g. [\"fetch_via:<credential>\"] to call an API through a stored credential. On a toolbox they are its command actions' and go on the toolbox, not inside an action. See action=\"help\" for the list and when each applies."},
			"test_args":         {Type: "object", Description: "(optional) Sample {param: value} to run the saved tool with once, as action=\"test\" would; the result is added to this reply. On a toolbox, include action: the endpoint to run."},
			"cases":             {Type: "array", Items: &ToolParam{Type: "object"}, Description: "(optional) Test cases to run the saved tool with, as action=\"test\" takes them: [{action?: \"<toolbox action>\", args: {param: value}}]. The result is added to this reply."},
			"timeout_sec":       {Type: "integer", Description: "(api/toolbox/shell, optional) Seconds, up to 300. For an api/toolbox tool: one request, for one slower than the default cap. For a shell tool or command action: a hard ceiling on the whole run. Usually leave it unset for those: when an agent calls one, a run still going after a minute moves to the background and reports back when it ends, and is stopped only if it prints nothing for several minutes, so a long command needs no timeout to finish. A script's own fetch_via/fetch_url also takes timeout= for the call itself."},
			"raw_network":       {Type: "boolean", Description: "(shell, advanced) Allow direct outbound network from the script instead of the gohort fetch shims. See action=\"help\" before using."},
			"confirm_in_chat":   {Type: "boolean", Description: "Stop and ask the person watching before every call to this tool. Use for anything that changes something outside gohort and is worth a look before it happens: a post, a delete, a payment. In chat only: on a run with nobody watching the call is refused instead, since there is no one to ask."},
			// Pipeline-mode params. Either pipeline_prompt OR pipeline_steps is required.
			"pipeline_prompt": {Type: "string", Description: "(pipeline, ADAPTIVE) System prompt for a sub-agent that picks its own steps. Either this or pipeline_steps. See action=\"help\"."},
			"pipeline_steps": {Type: "array", Description: "(pipeline mode, DETERMINISTIC variant) Ordered list of step objects {tool, args, name?}, executed in sequence with no inner LLM. Args undergo template substitution: {param_name} → caller arg; $N → output of step N (1-indexed); $N.field.path → JSON field path. Mutually exclusive with pipeline_prompt.",
				Items: &ToolParam{
					Type: "object",
					Properties: map[string]ToolParam{
						"tool": {Type: "string", Description: "Name of the tool this step runs (must appear in pipeline_tools)."},
						"args": {Type: "object", Description: "Arguments passed to the tool; values may use {param} / $N templating."},
						"name": {Type: "string", Description: "Optional label to reference this step's output as $name in a later step."},
					},
					Required: []string{"tool"},
				}},
			"pipeline_tools":      {Type: "array", Items: &ToolParam{Type: "string"}, Description: "(pipeline mode) Names of tools the sub-agent (adaptive) or step executor (deterministic) may call. Must include every tool referenced in pipeline_steps."},
			"pipeline_max_rounds": {Type: "integer", Description: "(pipeline mode, adaptive only) Cap on sub-agent LLM rounds. Default 6. Ignored when pipeline_steps is set."},
			"from_pipeline":       {Type: "string", Description: "(pipeline mode) Name or id of a saved pipeline this tool runs. The tool keeps its OWN copy, and the saved original is removed when nothing else uses it (the result says which). Replaces pipeline_steps, pipeline_prompt and pipeline_tools. With no params the tool takes one \"input\"."},
			"pipeline_def":        {Type: "object", Description: "(pipeline mode) The pipeline itself ({name, stages, ...}), as action=\"get\" shows it on a tool made from_pipeline. Pass the edited object to change what the tool runs."},
			"actions": {Type: "array", Description: "(toolbox) Sub-actions, each either an HTTP endpoint (url_template) or a local command (command_template): one or the other, never both. HTTP: {name, description, url_template, params, required?, method?, body_template?, content_type?, response_pipe?}, sharing the toolbox's credential. Local: {name, description, command_template, params, required?}, a command line with {placeholders}, shell-quoted and sandboxed exactly as a shell-mode tool's is. Use command_template for several verbs of ONE local binary (unpack / verify / list): they are one thing, and loose tools scattered across the catalog lose that. Names unique within the toolbox; called as <toolbox>(action=\"<sub>\", ...). See action=\"help\".",
				Items: &ToolParam{
					Type: "object",
					Properties: map[string]ToolParam{
						"name":             {Type: "string", Description: "Sub-action name, unique within the toolbox."},
						"description":      {Type: "string", Description: "What this sub-action does, in one sentence (cap 250 chars). The toolbox pays for this line once per action, on every turn."},
						"follow_ups":       {Type: "array", Items: &ToolParam{Type: "string"}, Description: "(optional) Actions of this toolbox this action's reply may ask you to call next (a verification step). See action=\"help\"."},
						"url_template":     {Type: "string", Description: "(HTTP action) Endpoint URL with {param} placeholders. Use {param:encoded} when a nested path must arrive as ONE percent-encoded segment (GitLab files, and any API that takes a path as an id). Give this OR command_template."},
						"command_template": {Type: "string", Description: "(local action) Command line with {param} placeholders, shell-quoted at dispatch and run in the sandbox exactly as a shell-mode tool is, e.g. python3 {workspace_dir}/<script_name> save {issue_key} to run the toolbox's script_body. Give this OR url_template; on update, giving it replaces the action's url_template. The HTTP-only fields (method, body_template, content_type, headers) do not apply."},
						"method":           {Type: "string", Description: "HTTP method. Default GET."},
						"params":           {Type: "object", Description: "Object of {param: {type, description}}. One line per description (cap 250 chars)."},
						"required":         {Type: "array", Items: &ToolParam{Type: "string"}, Description: "Param names that must be supplied. Omit for none."},
						"body_template":    {Type: "string", Description: "Request body with {param} placeholders."},
						"headers":          {Type: "object", Description: "Extra request headers as {name: value}."},
						"content_type":     {Type: "string", Description: "Content-Type for the body. Empty = application/json."},
						"response_pipe":    {Type: "string", Description: "sh -c filter over the response body (jq/awk); the call's params are in its environment ($name)."},
						"response_extract": {Type: "object", Description: responseExtractDesc},
						"disabled":         {Type: "boolean", Description: "Quarantine this ONE action without touching the rest of the toolbox."},
						"reads":            {Type: "boolean", Description: "Reads only, despite its method."},
					},
					// Not url_template: an action declares one template or the
					// other, and requiring the HTTP one would make every local
					// action fail schema validation before it was read.
					Required: []string{"name"},
				}},
			"expand":              {Type: "boolean", Description: "(toolbox) Surface each action as its own top-level <toolbox>_<action> tool instead of one collapsed tool. See action=\"help\"."},
			"follow_ups_from_any": {Type: "array", Items: &ToolParam{Type: "string"}, Description: "(toolbox, optional) Actions any reply of this toolbox may ask for next. See action=\"help\"."},
		},
		// description is checked by the handler rather than here, so a toolbox
		// that has descriptions only inside its actions can be told why those
		// do not count (missingDescription).
		Required: []string{"name", "mode"},
		// A tool folder's publish and an update's re-create pass these; the
		// schema does not offer them.
		Accepts: []string{"cache", "workspace_files"},
		// Creating a tool is registry CRUD — it does not execute anything.
		// The created tool, when invoked, carries its own caps (CapExecute
		// for shell mode, CapNetwork for api mode) and is filtered at
		// dispatch time. So this action itself needs no caps to be visible.
		Caps: nil,
		// Additive and reversible: a wrong tool is fixed with update or
		// removed with delete, and authoring is the whole point of the
		// agents that hold this. Gating every creation would put a prompt
		// in front of the most common authoring move in the system.
		NeedsConfirm: false,
		Handler:      withApp(toolDefCreate),
	})

	// The tool folder (tool_folder.go): a script tool as files to edit, run
	// and publish, with its notes beside it.
	folderParams := map[string]ToolParam{
		"name": {Type: "string", Description: "The tool. Its folder is <name>.tool unless dir says otherwise."},
		"dir":  {Type: "string", Description: "(optional) The folder in your workspace, e.g. \"weather_lookup.tool\"."},
	}
	gt.AddAction("checkout", &GroupedToolAction{
		Description: "Write a SCRIPT tool into a project folder in your workspace (<name>.tool/: tool.json, the script, its helper modules, NOTES.md), or start a new one for a name that does not exist. This is the way to build or change a script tool: edit the files with workspace write / edit, try it with run, save it with publish. NOTES.md is the tool's memory for its next editor: read it first, and write what you learned (quirks, why a choice, what failed, the output's shape).",
		Params: map[string]ToolParam{
			"name":      folderParams["name"],
			"dir":       folderParams["dir"],
			"overwrite": {Type: "boolean", Description: "Replace a folder that already holds a tool with the live tool."},
		},
		Handler: toolCheckout,
	})
	gt.AddAction("run", &GroupedToolAction{
		Description: "Run a tool folder's script on sample args WITHOUT saving it, in the same sandbox a call uses. Pass args={...} for one run, or cases=[{args:{...}}]; with neither it runs tool.json's cases. A run that failed: fix the script (workspace edit) and run again. When the output is right, publish the folder.",
		Params: map[string]ToolParam{
			"name":  folderParams["name"],
			"dir":   folderParams["dir"],
			"args":  {Type: "object", Description: "{param: value} for one run."},
			"cases": {Type: "array", Items: &ToolParam{Type: "object"}, Description: "[{args: {param: value}}], one run each."},
		},
		Caps:    []Capability{CapNetwork, CapExecute},
		Handler: toolRun,
	})
	gt.AddAction("publish", &GroupedToolAction{
		Description: "Save a tool folder as the tool: created if new, updated if not, through the same checks as create / update, then tried with tool.json's cases. Refused when the live tool changed outside the folder since it was checked out.",
		Params: map[string]ToolParam{
			"name":           folderParams["name"],
			"dir":            folderParams["dir"],
			"overwrite_live": {Type: "boolean", Description: "Publish over changes made to the live tool outside the folder, once the folder has them too."},
		},
		Handler: toolPublish,
	})

	gt.AddAction("pack", &GroupedToolAction{
		Description: "Write a saved tool as one file in your workspace (<name>.gohorttool: the whole tool, script, helpers and notes) to hand over. Anyone imports it at Extensions, Tools, Import.",
		Params: map[string]ToolParam{
			"name": folderParams["name"],
			"file": {Type: "string", Description: "(optional) Where to write it; defaults to <name>.gohorttool."},
		},
		Handler: toolPack,
	})
	gt.AddAction("unpack", &GroupedToolAction{
		Description: "Write the script tool in a bundle file somebody sent into a project folder, to read and change before anything is installed; then run and publish it like any tool folder.",
		Params: map[string]ToolParam{
			"file":      {Type: "string", Description: "The bundle in your workspace."},
			"name":      {Type: "string", Description: "(optional) Which tool, when the bundle holds several."},
			"dir":       folderParams["dir"],
			"overwrite": {Type: "boolean", Description: "Replace a folder that already holds a tool."},
		},
		Handler: toolUnpack,
	})

	gt.AddAction("get", &GroupedToolAction{
		Description: "Return the FULL definition of a tool by name: script_body, command_template, url_template, params, mode-specific fields, hook_capabilities. Read-only inspection: use this to COPY content from an existing tool (e.g. lift a known-good script_body, adapt a params shape) when authoring a new one, OR to inspect what's there before re-authoring with the same name (which overwrites the active entry). Returns a JSON-shaped block with every field set on the record. Pulls from the active pool first, then pending, then session drafts.",
		Params: map[string]ToolParam{
			"app":  appParam,
			"name": {Type: "string", Description: "Name of the tool to fetch."},
		},
		Required:     []string{"name"},
		Caps:         nil,
		NeedsConfirm: false,
		Handler: withApp(func(args map[string]any, sess *ToolSession) (string, error) {
			if sess == nil {
				return "", fmt.Errorf("requires a session")
			}
			return getGrouped(args, sess)
		}),
	})

	gt.AddAction("update", &GroupedToolAction{
		Description: "THE way to fix a broken tool: ALWAYS reach for update before delete+recreate. Deleting loses the tool's working actions AND its credential wiring, and a from-scratch rebuild routinely fails on a detail you already had right. PARTIALLY edit an existing tool WITHOUT recreating it whole: pass name plus only the fields you're changing. For a TOOLBOX: pass actions=[{name...}] to upsert (an action name that already exists is replaced, a new one is added), the OTHER actions are preserved untouched; pass remove_actions=[\"x\"] to drop actions. For an api/shell tool: pass any of description / params / required / url_template / command_template / method / body_template / response_pipe / script_body to change just those. (A POST action missing a body_template is auto-scaffolded: you don't have to hand-write it.)",
		Params: map[string]ToolParam{
			"app":               appParam,
			"name":              {Type: "string", Description: "The tool to update."},
			"description":       {Type: "string", Description: "(optional) New top-level description: one or two sentences, cap 500 chars. Omit to leave the current one alone."},
			"credential":        {Type: "string", Description: "(api/toolbox, optional) Name of a registered secure credential; auth is injected server-side and never reaches you. Use \"no_auth\" for public APIs. See action=\"help\"."},
			"actions":           {Type: "array", Description: "(toolbox) Action objects to UPSERT by name: same shape as create's actions (including optional `disabled` to quarantine/re-enable one action). Existing actions not listed here are kept as-is."},
			"remove_actions":    {Type: "array", Items: &ToolParam{Type: "string"}, Description: "(toolbox) Names of actions to remove."},
			"expand":            {Type: "boolean", Description: "(toolbox) Surface each action as its own top-level <toolbox>_<action> tool instead of one collapsed tool. See action=\"help\"."},
			"params":            {Type: "object", Description: "Object of {param: {type, description, default?}}. Types: string|integer|number|boolean|array|object. On a toolbox, top-level params (and method, content_type, headers, required) are shared by every action unless the action sets its own. Full rules + coercion in action=\"help\"."},
			"required":          {Type: "array", Items: &ToolParam{Type: "string"}, Description: "Param names that must be supplied. Omit for none. A param can also be marked required: true in its own object. On a toolbox, a top-level list is shared by every action that sets none."},
			"url_template":      {Type: "string", Description: "(api) New URL template."},
			"command_template":  {Type: "string", Description: "(shell) Shell command with {param} placeholders. Use script_body for anything non-trivial. See action=\"help\" for the sandbox fact sheet."},
			"method":            {Type: "string", Description: "(api) New HTTP method."},
			"body_template":     {Type: "string", Description: "(api) Request body with {param} placeholders, JSON-encoded and validated by default. See action=\"help\"."},
			"headers":           {Type: "object", Description: "(api, optional) Extra request headers as {name: value}. See action=\"help\"."},
			"content_type":      {Type: "string", Description: "(api, optional) Content-Type for the body. Empty = application/json; any other value switches to raw substitution."},
			"response_pipe":     {Type: "string", Description: "(api, optional) sh -c filter over the response body (jq/awk/sed) to keep noise out of your context. The call's params are in its environment ($name). See action=\"help\" for the jq gotchas."},
			"response_extract":  {Type: "object", Description: "(api) New response_extract spec (XML→JSON). Same shape as create; see the create schema."},
			"job":               {Type: "object", Description: "(api) New job spec, replacing the old one (same shape as create); null removes it. Omit to keep it."},
			"category":          {Type: "string", Description: "Short grouping label for the tool catalog (e.g. \"Calendar\", \"Moltbook\")."},
			"notes":             {Type: "string", Description: "(optional) REPLACES the tool's notes for its next editor (empty clears them). Omit to keep them."},
			"script_body":       {Type: "string", Description: "(shell or toolbox, optional) Full script source, written to the workspace and run. On a toolbox it is the ONE script its command actions run (each action passes its own arguments in command_template); set it on the toolbox, beside name and mode, never inside an action. Python3 stdlib only: no pip. See action=\"help\"."},
			"pipeline_def":      {Type: "object", Description: "(pipeline, optional) REPLACES the pipeline the tool carries: action=\"get\" shows it; send the edited object back."},
			"from_pipeline":     {Type: "string", Description: "(pipeline, optional) Take a saved pipeline (name or id) as the tool's new copy; the original is removed when nothing else uses it."},
			"hook_capabilities": {Type: "array", Items: &ToolParam{Type: "string"}, Description: "(shell or toolbox, optional) REPLACES the declared sandbox capabilities, e.g. [\"fetch_via:<credential>\"]. Omit to keep the current ones."},
			"test_args":         {Type: "object", Description: "(optional) Sample {param: value} to run the edited tool with once, as action=\"test\" would; the result is added to this reply. On a toolbox, include action: the endpoint to run. An edit is untested until something runs it."},
			"cases":             {Type: "array", Items: &ToolParam{Type: "object"}, Description: "(optional) Test cases to run the edited tool with, as action=\"test\" takes them: [{action?: \"<toolbox action>\", args: {param: value}}]. The result is added to this reply."},
			"timeout_sec":       {Type: "integer", Description: "(api/toolbox/shell, optional) Seconds, up to 300: one request of an api/toolbox tool, or a hard ceiling on the whole run of a shell tool (which otherwise moves to the background when slow and stops only when silent). Omit to keep the current value."},

			"follow_ups_from_any": {Type: "array", Items: &ToolParam{Type: "string"}, Description: "(toolbox) Actions any reply may ask for next."},
		},
		Required: []string{"name"},
		// Read to refuse a mode change or a top-level field a toolbox keeps
		// per action, or passed by a tool folder's publish; the schema does
		// not offer them.
		Accepts: []string{"mode", "script_name", "state_path", "raw_network", "confirm_in_chat", "workspace_files",
			"pipeline_prompt", "pipeline_steps", "pipeline_tools", "pipeline_max_rounds"},
		Caps:         nil,
		NeedsConfirm: false,
		Handler: withApp(func(args map[string]any, sess *ToolSession) (string, error) {
			// A tool whose folder holds it as it is is edited there: an edit
			// made here would be undone by the folder's next publish.
			if err := toolFolderOwnsEdit(sess, strings.TrimSpace(StringArg(args, "name"))); err != nil {
				return "", err
			}
			return toolDefUpdate(args, sess)
		}),
	})

	gt.AddAction("delete", &GroupedToolAction{
		Description: "Remove a tool by name: use ONLY when you truly want it gone. To FIX a tool that isn't working, use action=\"update\", NOT delete+recreate: deleting throws away the working actions and the credential wiring you'd have to rebuild from scratch (a common self-inflicted loop). Removes it from this session AND from your persistent pool if applicable. For an [agent-bundled] tool (one attached to the running agent's record: these reload every turn, so deleting just the session copy leaves it firing), this also unbundles it from the agent record so it does NOT come back next turn.",
		Params: map[string]ToolParam{
			"app":  appParam,
			"name": {Type: "string", Description: "Name of the tool to remove."},
		},
		Required: []string{"name"},
		// Deletion is registry CRUD — no caps required.
		Caps: nil,
		// The one action here that destroys work. Deleting takes the
		// tool's actions, its credential wiring, and its admin-approved
		// status with it, and a rebuild routinely misses a detail the
		// original had right. Observed live: three rejected updates, then
		// a delete that threw away a working admin-approved toolbox.
		// (create was marked confirm and delete was not — exactly
		// backwards.)
		NeedsConfirm: true,
		Handler: withApp(func(args map[string]any, sess *ToolSession) (string, error) {
			if sess == nil {
				return "", fmt.Errorf("requires a session")
			}
			forgetToolTest(sess, strings.TrimSpace(StringArg(args, "name")))
			return deleteGrouped(args, sess)
		}),
	})

	gt.AddAction("test", &GroupedToolAction{
		Description: "VERIFY a tool actually works BEFORE you call it done or hand it to a user. SHELL tools: syntax-checks the script (an unterminated string or bad indent means every call dies before doing any work, this catches it without touching the live service), reports how each required param reaches the script, and, when you pass `cases`, RUNS the tool for real with those args and reports the exit status. A shell tool with no case stays UNVERIFIED: executing it is the only proof. API/TOOLBOX tools: for every endpoint it: (1) renders the URL + body template with your sample args and checks the body is valid JSON, catches a body field that never lands (the #1 cause of a live 400 like \"content must be a string\"); (2) compile-checks the response_pipe, catches a broken jq/awk filter before it fails live; (3) for READ endpoints (GET/HEAD and the read-only WebDAV queries REPORT/PROPFIND/SEARCH) it makes a real call and asserts a 2xx, then runs the response_pipe against the REAL response body, catches shape mismatches a syntax check can't. WRITE endpoints (POST/PUT/PATCH/DELETE) are NOT auto-fired (that would spam the live service): their body is render-validated only, and the report tells you to make one manual call and confirm a 2xx yourself. Pass `cases` with representative inputs per action so read probes and body renders have real values to work with (e.g. a real post_id for get_post). Returns a per-endpoint PASS/FAIL table. Run this, fix every FAIL by action=\"update\", and re-run until green: an unexercised toolbox action is a live grenade.",
		Params: map[string]ToolParam{
			"app":   appParam,
			"name":  {Type: "string", Description: "Name of the shell, api or toolbox tool to verify."},
			"rerun": {Type: "boolean", Description: "Run again even though the tool and cases are unchanged since the last test: only when something outside the tool changed (a credential's key, the service)."},
			"cases": {Type: "array", Description: "Sample inputs to exercise. Array of objects: {action?: \"<sub-action>\" (toolbox only, omit for a single api tool), args: {param: value...}}. Provide one per endpoint you want live-probed or body-validated; give real values (a genuine id, a valid query) so read probes hit 2xx. Endpoints with no case still get offline checks (pipe compile-check, and body render when they need no required args).", Items: &ToolParam{Type: "object"}},
		},
		Required: []string{"name"},
		// create's and update's test_args run through here.
		Accepts: []string{"test_args"},
		// Live read-probes reach the network; response_pipe compile-checks
		// run in the exec sandbox. Same caps an api/toolbox dispatch needs.
		Caps:         []Capability{CapNetwork, CapExecute},
		NeedsConfirm: false,
		Handler: withApp(func(args map[string]any, sess *ToolSession) (string, error) {
			if sess == nil {
				return "", fmt.Errorf("requires a session")
			}
			out, err := testGrouped(args, sess)
			if err != nil || strings.TrimSpace(out) == "" {
				return out, err
			}
			// A test that ran nothing says so in the framework's own words.
			if _, framework := TakeFrameworkResultMark(out); framework {
				return out, nil
			}
			// Fence THIS action, since the tool as a whole opted out
			// (SetTrustedOutput above). Every other action returns authoring
			// text we generated; "test" fires the authored tool at a REAL
			// endpoint and reports the response body back, so its output is
			// third-party content wearing a PASS/FAIL table. Author a tool
			// against a hostile URL, hit test, and without this the response
			// lands in the authoring model's context as trusted text.
			return UntrustedToolResultFence + out, nil
		}),
	})

	return gt
}

// toolDefCreate is action="create": a new tool, recorded as untested.
func toolDefCreate(args map[string]any, sess *ToolSession) (string, error) {
	if sess == nil {
		return "", fmt.Errorf("requires a session")
	}
	if err := missingDescription(args); err != nil {
		return "", err
	}
	// Enforced HERE rather than inside createGrouped: update
	// round-trips a stored tool back through that function, and a
	// legacy over-long description would then block edits that
	// aren't touching the description at all.
	if err := CheckAuthoredToolText(args); err != nil {
		return "", err
	}
	out, err := createGrouped(args, sess)
	if err == nil {
		// A freshly authored tool is UNVERIFIED until something proves
		// otherwise. Recorded so the build-plan done-gate can't sign off
		// on a tool nobody ever ran.
		RecordToolVerification(sess, strings.TrimSpace(StringArg(args, "name")), false, "authored but never tested: run tool_def(action=\"test\")")
		forgetToolTest(sess, strings.TrimSpace(StringArg(args, "name")))
		out = verifyWithTestArgs(args, sess, out)
		// Filed into a category in the background unless it set one
		// (core/toolcat).
		toolcat.Kick(sess.Username)
	}
	return out, err
}

// toolDefUpdate is action="update": a partial edit, which un-verifies the tool.
func toolDefUpdate(args map[string]any, sess *ToolSession) (string, error) {
	if sess == nil {
		return "", fmt.Errorf("requires a session")
	}
	out, err := updateGrouped(args, sess)
	if err == nil {
		// An edit INVALIDATES any earlier pass: the tool that was tested
		// is not the tool that now exists. This is the exact hole that
		// let a failed verify get "fixed" by an update and then reported
		// as done without anyone re-running it.
		RecordToolVerification(sess, strings.TrimSpace(StringArg(args, "name")), false, "edited since it was last tested: re-run tool_def(action=\"test\")")
		forgetToolTest(sess, strings.TrimSpace(StringArg(args, "name")))
		out = verifyWithTestArgs(args, sess, out)
	}
	return out, err
}

// verifyWithTestArgs runs a tool just saved with the author's test_args or
// cases, the same run tool_def(action="test") makes, and folds the result into
// the save's reply. test_args was documented for create and never read by
// create or update, so it was dropped without a word: an update carrying
// test_args came back with no verification in it, and the author reported the
// tool fixed. It had never run. cases went the same way after that, and a
// toolbox's test_args was refused even when it named its action. Without
// either the reply says the tool is untested.
func verifyWithTestArgs(args map[string]any, sess *ToolSession, out string) string {
	name := strings.TrimSpace(StringArg(args, "name"))
	rawCases, hasCases := args["cases"]
	hasCases = hasCases && rawCases != nil
	raw, present := args["test_args"]
	if !hasCases && !present {
		return out + "\n\nNOT VERIFIED: nothing has run this version of " + name + ". Run tool_def(action=\"test\", name=\"" + name + "\", cases=[{action?, args:{...}}]) before saying it works (action names the endpoint of a toolbox)."
	}
	testArgs := map[string]any{"name": name}
	label := "cases"
	if hasCases {
		testArgs["cases"] = rawCases
	} else {
		label = "test_args"
		sample, ok := raw.(map[string]any)
		if text, isText := raw.(string); isText {
			ok = json.Unmarshal([]byte(text), &sample) == nil
		}
		if !ok {
			return out + "\n\ntest_args was not an object of {param: value}, so nothing ran and the tool is NOT verified. Run tool_def(action=\"test\", name=\"" + name + "\", cases=[{args:{...}}])."
		}
		if tt, found := loadExistingToolRecord(sess, name); found && tt.Mode == TempToolModeToolbox {
			if act, _ := sample["action"].(string); strings.TrimSpace(act) == "" {
				return out + "\n\ntest_args names no action, so a toolbox cannot be run with it and nothing ran: the tool is NOT verified. Pass test_args={action:\"<action>\", <param>: ...}, or run tool_def(action=\"test\", name=\"" + name + "\", cases=[{action:\"<action>\", args:{...}}])."
			}
		}
		testArgs["test_args"] = sample
	}
	res, err := testGrouped(testArgs, sess)
	if err != nil {
		return out + "\n\nVerification with " + label + " could not run (" + err.Error() + "): the tool is NOT verified."
	}
	return out + foldVerification(label, res)
}

// foldVerification is a test's result as a save's reply carries it. The run
// reaches a real endpoint or script, so what it reports back is fenced, as
// the test action fences it. tool_def's own output is not fenced by the
// turn, so the fence is closed here, its content defused so it cannot close
// the fence first, and the verdict follows outside it.
func foldVerification(label, res string) string {
	if body, framework := TakeFrameworkResultMark(res); framework {
		return "\n\nVerification with " + label + ": " + body
	}
	body, verdict := toolnote.Split(res)
	fenced := "\n\nVerification with " + label + ":\n" + UntrustedToolResultFence +
		textutil.DefuseMarkers(body) + "\n" + textutil.UntrustedEnd("verification result")
	if strings.TrimSpace(verdict) != "" {
		fenced += "\n\n" + verdict
	}
	return fenced
}

// missingDescription refuses a create with no top-level description. The
// grouped tool's own required check said only "requires param(s)
// \"description\"", and a builder that had written a description inside every
// action read that as satisfied and sent the same call again. A toolbox is
// told which description is missing.
func missingDescription(args map[string]any) error {
	if strings.TrimSpace(StringArg(args, "description")) != "" {
		return nil
	}
	msg := `action "create" requires param(s) "description"`
	if strings.TrimSpace(StringArg(args, "mode")) == TempToolModeToolbox || hasActions(args["actions"]) {
		msg += `: a toolbox needs its own top-level description, beside name and mode. The ones inside actions describe each action`
	}
	return fmt.Errorf("%s (re-send the COMPLETE call with it)", msg)
}

func modeLabel(mode string) string {
	switch mode {
	case TempToolModeAPI:
		return "api"
	case TempToolModeToolbox:
		return "toolbox"
	case TempToolModePipeline:
		return "pipeline"
	default:
		return "shell"
	}
}
