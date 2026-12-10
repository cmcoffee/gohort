// `app_def` — grouped tool for authoring gohort APPS (data-shaped OR fully
// interactive, e.g. a canvas game): real
// in-dashboard surfaces composed from ui primitives (FormPanel, Table,
// DisplayPanel, EmptyState), stored as an AppSpec and served by apps/customapps
// at /apps/<slug>/. This is the tool that lets Builder answer "build me an
// app" with an ACTUAL gohort app instead of a standalone HTML file.
//
//	create / update — author an app (name, sections[]).
//	list            — see the user's apps.
//	get             — read one app's definition.
//	delete          — remove an app.
//
// The LLM describes the app declaratively (sections of kind form/table/display/
// chart/empty/chat/workbench/actions, plus an html raw-HTML escape hatch); this
// tool translates that into a ui.Page, marshals it with
// ConfigJSON, and stores the bytes via core.SaveAppSpec. customapps serves the
// stored page + a generic per-app record store (the form writes records, the
// table lists them) with no per-app Go code. A chat section binds the app's
// agent (agent_id) to a live chat panel served under /apps/<slug>/chat/*.
//
// Specs are stored owner-keyed in the SHARED deployment root (core/appspec.go),
// NOT this app's DB bucket — otherwise a spec written here would be invisible to
// the customapps host, which holds a different bucket.
//
// Builder-only, same as the pipeline tool — authoring apps is Builder's job.

package orchestrate

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appcheck"
	"github.com/cmcoffee/gohort/core/apppage"
	"github.com/cmcoffee/gohort/core/textutil"
)

func (t *chatTurn) appDefToolDef() AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name:        "app_def",
			Description: "Author and manage gohort APPS: real in-dashboard surfaces (NOT standalone HTML files) served at /apps/<slug>/. Two ways to build one, and BOTH are in scope. (1) Declarative sections (form/table/display/chart/chat/workbench): the framework renders them and gives you a per-app record store for free, no hand-written HTML/CSS/JS, best for anything data-shaped. (2) An `html` section: a full HTML/CSS/JS canvas where inline <script> RUNS, for anything the typed sections can't express, a GAME, canvas animation, a simulation, a custom visualization, a bespoke widget.\n\nYou CAN build an interactive or graphical app. If the user asks for a game or an animation, write it as an html section with a <canvas> and a requestAnimationFrame loop: do NOT tell them it is out of scope, needs a game engine, or is beyond this tool. It is not.\n\nBuild the COMPLETE version, not the literal one: the create result says what that means.\n\nReach for this whenever the user asks for \"an app\", \"a game\", \"a page where I can...\", \"a tool to track/manage X\", or any persistent surface inside gohort: never a standalone downloadable HTML file. Call action=\"help\" for every section field and the good defaults.",
			Parameters: map[string]ToolParam{
				"dir":            {Type: "string", Description: "(checkout/publish/run) The app's project folder in your workspace, e.g. \"weather.app\"; defaults to \"<id>.app\", else the folder this session last named."},
				"file":           {Type: "string", Description: "(run) The backend file in the folder to run, e.g. \"data/forecast.py\". (unpack) The bundle in your workspace. (pack) Where to write it; defaults to <slug>.gohortapp."},
				"overwrite":      {Type: "boolean", Description: "(checkout) Replace a folder that already holds an app with the live app."},
				"overwrite_live": {Type: "boolean", Description: "(publish) Publish over changes made to the live app outside the folder, once the folder has them too."},
				"topic":          {Type: "string", Description: "(help) One part of the reference, in full: scripts (data_sources and actions), checks, or page (what window.app offers a page). Without it, help is every action and section kind."},
				"action":         {Type: "string", Description: "One of: checkout | publish | run | pack | unpack | create | update | patch_html | replace_function | revisions | revert | test | verify | commit | discard | list | get | stores | request_store | program | delete | add_asset | remove_asset | help. program {name} says whether a program a script would run (tshark, ffmpeg) is installed where scripts reach it, or what to ask an admin for: call it before building on one. stores lists the file stores the app can be built on, their registered commands and the admin's guide to each, and (with id) what the app is granted: call it before writing anything that downloads, extracts or moves files. request_store {id, store, write?, commands?, pull?, why} asks for the access the app needs on a store: an admin approves it (on the spot when the person building is one), and its scripts reach the store from then on. THE PROJECT FOLDER is the way to build and change an app: checkout writes the app (or, for a new name, a starter wired to window.app) into <slug>.app/ in your workspace, as app.json + page.html + data/<name>.py + actions/<name>.py + assets/ + NOTES.md; edit the files with workspace write, or workspace edit for a few lines; run executes one backend file (file=, sample=[...]) without publishing; publish loads the folder into your draft of the app through the same checks as create/update, and verify then saves a screenshot to look at with workspace view_image. pack writes the published app as one file (<slug>.gohortapp: page, scripts, modules, notes, assets) to hand over; unpack writes a bundle somebody sent into a folder to read and change, installing nothing. add_asset turns a file in your workspace (path) into one of the app's assets (asset = its name): an image, font, sound or 3D model, or a script (.js, .mjs), stylesheet (.css), data file (.json) or WebAssembly (.wasm) the page loads, served to the page at the relative path assets/<name>; with prompt instead of path, the deployment's image generator draws it. To change ONE section, use update_section / add_section / remove_section with its id (get lists them) rather than re-sending the whole sections array. Every save keeps the version it replaced: if an edit turns out to have broken or deleted something, use revert (see revisions), never try to reconstruct the app from memory, which is how the damage happens in the first place. To change PART of an html app OR OF A SCRIPT (pass script=<data source or action name>), edit in place instead of re-sending the whole document through update: re-typing a long document is how working code gets silently rewritten around the fix. Rewriting a whole FUNCTION is replace_function (name it, hand over the new one; you never reproduce the old text). Anything smaller (a constant, a one-line bug, a couple of lines), is patch_html (exact find/replace). After authoring an app with script-backed data_sources or actions, run test to EXECUTE each script and see its real output/errors. Then run verify as the FINAL gate: it re-runs the scripts AND loads the app's page in a real headless browser (JavaScript executed, as the user), reporting console errors, failed fetches, and whether sections rendered, do not tell the user the app is ready until verify passes. The verdict is STORED against the revision it checked: get/list show whether the revision serving now has passed, is unverified, or was only verified as an earlier revision, you do not have to remember. Pass note on every edit: the revision's commit message, a line saying what changed and then why. YOUR CHANGES ARE A DRAFT: every edit goes to your draft of the app, which the person sees in a preview (each result gives the link), and the live app does not change until you commit. commit {id, message} makes the finished work live: it saves your draft through the same checks and records it in the app's history as the person's, with you as co-author; a new app appears in the person's My Apps at its first commit. discard {id} drops your draft, only when the person asks: the app goes back to as it is live. For an app that is live, what it owns (its agents, pipelines, machines, tools, collections) changes in your draft too, through its folder: checkout, edit the files under agents/, pipelines/, machines/, tools/ or knowledge/ (or add one), publish, verify, commit; their own tools refuse to change a live app's. An app not live yet takes them from those tools as it is built. Commit once the work is done and verify has passed on your draft (it is refused before), with a message whose first line says what the work changed, under 72 characters, then a blank line and why. Pass sample=[{...}] to either action to exercise the full form→data-source→output chain with example form data even before any records exist."},
				"find": {
					Type:        "string",
					Description: "(patch_html) The EXACT text to replace, copied verbatim from the app's current html (read it with action=\"get\"), whitespace included. It must match EXACTLY ONCE: include the surrounding lines until it is unique. Zero matches or several are both refused rather than guessed at, so a patch can never land somewhere you didn't mean.",
				},
				"replace": {
					Type:        "string",
					Description: "(patch_html/replace_function) What to put there instead. For patch_html: the text replacing `find`, may be empty to delete it. For replace_function: the WHOLE new function, definition line included (`function drawBird(){ ... }`), which replaces the old one wherever it sits. Either way only that region changes: everything else in the document is left byte-for-byte alone, which is the whole point of editing in place instead of re-sending it.",
				},
				"function": {
					Type:        "string",
					Description: "(replace_function) The NAME of the function to replace: just the identifier, e.g. \"drawBird\". The server locates it (declaration through closing brace, in any of the usual forms) and swaps in `replace`, so you never reproduce a single line of the old one. This is the action for rewriting a function: it cannot fail on whitespace, and it does not need the current document in front of you. If the name is defined twice, or is not defined at all, it refuses and tells you what the section does define.",
				},
				"section": {
					Type:        "number",
					Description: "(patch_html/replace_function) Which html section to edit, 1-based among the app's html sections; or pass section_id instead. Omit when the app has only one (the usual case, e.g. a game). Ignored when `script` is set.",
				},
				"section_id": {
					Type:        "string",
					Description: "(update_section/remove_section/patch_html/replace_function/get) The id of the section to edit or remove, e.g. \"html-game\". Every stored section carries one: get lists them. Stable across edits; an author-supplied id on a section is kept. With get, returns that one section in full (a long field is shortened in the full view).",
				},
				"section_def": {
					Type:        "object",
					Description: "(update_section/add_section) The section OBJECT: {kind, title, fields...}, the same shape one entry of `sections` takes. For update_section the id is kept whatever this carries.",
				},
				"after": {
					Type:        "string",
					Description: "(add_section) The id of the section to insert after; omit to append at the end. \"start\" inserts first.",
				},
				"script": {
					Type:        "string",
					Description: "(patch_html/replace_function/get) Edit a SCRIPT instead of an html section: the name of a data source or action (\"data:<name>\" / \"action:<name>\" when one name is used for both). With get, returns that script's full body and its recent live runs with their log() lines: read it before patching. patch_html then does exact find/replace inside the script; replace_function swaps one named Python def (or bash function) for the whole new one. Never re-send the data_sources/actions array to change one line of one script.",
				},
				"message": {
					Type:        "string",
					Description: "(commit) The commit's message, for the work going live: a first line saying what the finished work changed, under 72 characters, then a blank line and why.",
				},
				"note": {
					Type:        "string",
					Description: "(create/update/patch_html/replace_function/revert/publish) The revision's commit message: the first line says what changed, under 72 characters, in the imperative (\"Add a city filter\", \"Fix the empty-array bug\"); then, when it is not obvious, a blank line and why. Stored with the revision and shown in revisions (the first line) and get (all of it), so a later session (or a different agent) can tell a deliberate choice from an accident before undoing it. Always pass one on an edit that changes behavior.",
				},
				"to": {
					Type:        "string",
					Description: "(revert) Which version to go back to: for an app with a history, a version's hash as action=\"revisions\" lists it (the app as that version had it, in your draft); otherwise the # id of a kept revision (e.g. 3 or \"#3\"). Omit to restore the most recent one, which is what you want immediately after an edit went wrong. The id is stable; a timestamp is also accepted but two saves can share one second, so prefer the id. The version being replaced is itself kept, so a revert is undoable.",
				},
				"confirm_rewrite": {
					Type:        "boolean",
					Description: "(update) Confirm that you MEANT to replace an html app's document with a much shorter one. An update whose html is drastically smaller than what is stored, or which drops functions the remaining code still calls, is refused by default, that pattern is a half-finished rewrite, not an edit, and it silently deletes working code that everything else still parses and loads fine around. Set true only when you are deliberately re-authoring the app from scratch and the new document is complete. If you are actually trying to change one part, use replace_function or patch_html instead. The same flag confirms deleting scripts: an update whose data_sources or actions list leaves out one the app already has is refused unless it is set.",
				},
				"sample": {
					Type:        "array",
					Description: "(test/verify) Example form submissions to run the data sources/actions against, standing in for the live record store. KEPT on the app: later tests, verifies and every save's auto-check reuse it while the store is empty, so pass it once. Keys are checked against the record fields the sections declare: a key no section names is flagged. Each item is an object keyed by the FORM's field names: exactly what a record looks like after the user submits the form (e.g. [{\"city\":\"Santa Cruz, CA\"}]). Use this to test end-to-end before the app has any real records: the scripts receive these as the `records` env var, so you see whether 'add a location → forecast' actually produces output. If a data source returns [] against a sample that clearly should match, the script isn't reading the records env var (or has the wrong field name).",
					Items:       &ToolParam{Type: "object"},
				},
				"params": {
					Type:        "object",
					Description: "(test) Optional query-param inputs to simulate alongside sample, handed to each script as env vars (for filter-style data sources that read a param). Most form-driven apps don't need this: inputs come from sample/records, not params.",
				},
				"name":               {Type: "string", Description: "App name (shown in the dashboard). Required for create."},
				"path":               {Type: "string", Description: "(add_asset) The workspace file to add as an asset, e.g. \"art/hero.png\". Images (.png .jpg .gif .webp .svg .ico), fonts (.woff .woff2), sounds (.mp3 .ogg .wav .m4a) and 3D models (.glb, or .gltf with its .bin), at most 8 MiB each and 64 per app."},
				"asset":              {Type: "string", Description: "(add_asset/remove_asset) The asset's name, a flat filename: the page references it as assets/<asset>. add_asset defaults to the file's own name; the same name replaces it."},
				"prompt":             {Type: "string", Description: "(add_asset) Instead of path: have the deployment's image generator draw the asset from this description, e.g. \"flat illustration of rain clouds over hills, soft colors\". The picture is saved straight into the app as asset (named for you if omitted, and its extension set to what came back). Refused when no image generator is configured. Each one costs the owner and counts toward the turn's render ceiling: draw each distinct picture once and reuse it."},
				"slug":               {Type: "string", Description: "(create) URL slug, e.g. 'reading-list' → /apps/reading-list/. Optional: derived from the name when omitted. Lowercase letters, digits, hyphens."},
				"id":                 {Type: "string", Description: "(update/get/delete) The app's slug, identifying which app to act on."},
				"description":        {Type: "string", Description: "(create/update) One-line summary of what the app is for (shown on the My Apps index)."},
				"notes":              {Type: "string", Description: "(create/update) The plan the create result asks for (what a complete version of the app includes beyond the request, and anything left out and why). Beyond the plan, these are the app's standing notes for whoever revises it next, you, in a later session, or another agent: what it is for, the decisions made and WHY (\"record_key is email because entries are per person\"), and what the owner asked for that is not done yet. REWRITE the whole text when it changes (omit it to keep what is stored; send \"\" to clear). Capped at 3000 characters: a summary, not a log; per-edit reasons go in `note`. Read it back with get before changing an app you did not just build."},
				"record_key":         {Type: "string", Description: "(create/update) The primary-key field of each record. Default 'id': the host allocates one on save. Only override if the records have a natural key."},
				"full_width":         {Type: "boolean", Description: "(create/update) Render the page EDGE-TO-EDGE instead of the centered ~900px column. A page made only of html sections is already full width (see narrow), and so is a workbench or a pipeline app. For typed sections, set true for DATA-HEAVY surfaces (a dashboard, a wide table with many columns, a live monitor); leave it off for forms and simple lists, which read better in a narrow column."},
				"narrow":             {Type: "boolean", Description: "(create/update) Keep a page made only of html sections in the centered ~900px column. Such a page is full width by default, since an app with its own layout is designed for the room it has; set narrow for one that reads better as a column (a long article, a single small card). Ignored when full_width is set."},
				"global":             {Type: "array", Items: &ToolParam{Type: "object"}, Description: "(create/update) The app's global tables: rows EVERY user of the app reads (a message board, a leaderboard, a team list), each [{\"table\": \"board\", \"write\": \"page\"}]. A table is written by the app's actions; with write \"page\" the page writes it too through app.database.global, each row only by whoever wrote it, a manager or the owner. A table name is lower case, a letter first, then letters, digits and underscores. Each is a shared collection by its name; send the whole list."},
				"shared_collections": {Type: "array", Items: &ToolParam{Type: "string"}, Description: "(create/update) Names of record collections EVERY user of the app shares: a leaderboard, a lobby, a team list. An app's ordinary records are each user's own, even when the app is shared; these live once. The page reads one with fetch(\"shared/<name>\"); every script gets them all as the env var shared (a JSON object {\"<name>\": [records]}). Only an ACTION script writes them, by printing {\"shared\": {\"<name>\": [records]}} (upsert by each record's id) or {\"shared_delete\": {\"<name>\": [ids]}}: the action runs as the owner, so validate what the player sent there (refuse an impossible score) before returning it. The env var caller is the id of the person who clicked, set by the framework (a page cannot change it), so \"one vote per person\" is a check of caller against the by of the records already in shared. Each shared record is stamped with by (the same id, for who triggered the write) and updated, server-side, whatever the script put in by: a manager editing someone's record becomes its by, so keep the author in a field of your own (author) when it must survive another person's edit. That id is like p_3f9a0c12d4e5b678: the same person always has the same one in this app, so key an entry on it freely and NEVER show it as a name. For their name use caller_name (caller_email, caller_username beside it), which gohort sets as it sets caller. A name not declared here is refused. At most 5000 records per collection, 32 KiB each. To see another player's write without polling on a timer, loop a long poll: fetch(\"changes?shared=\"+v.shared+\"&records=\"+v.records) answers as soon as the shared collections or this user's records change (or after about 25 s) with {shared, records} versions to pass back next time; start with both empty. Passed wholesale on update ([] clears)."},
				"private_db":         {Type: "boolean", Description: "(create/update) Whether this app keeps its records in its OWN encrypted database file (true) or in the common custom-apps store (false). A new app gets its own file by default: leave this out at create. Pass false at create only when asked for the shared store. Deleting an app removes its own file. Flipping this on an EXISTING app starts a fresh empty store and does NOT move records already saved, so do not change it on update unless asked."},
				"agent_id":           {Type: "string", Description: "(create/update) Optional name or id of an agent that powers this app. USE AN EXISTING AGENT when one fits: check agents(action=\"list\") first and offer the user the one that does the job (\"Use your research agent, or make a new one?\"); create one (with owning_app) only when none fits or they ask for a new one. Binding one that is not the app's own gives the app its own copy of it (same name, with its sub-agents and the tools it names) and binds the copy; the original is left as it is, and changes to it no longer reach the app. A chat section talks to it, and the page's own code can ask it one question with fetch(\"ask\", {method: \"POST\", body: JSON.stringify({prompt: \"...\", json: false})}) -> {text}. An ask runs the agent's instructions with NO tools (the page may use its voice, never its tools or credentials), the owner pays, and it is capped per day (see ask_daily_usd). Use it for generated dialogue, a summary of the user's data, a suggestion: not for anything the owner's tools must do. It is the PAGE's call: a data source or action script cannot reach it (a script's fetch is for other sites)."},
				"ask_daily_usd":      {Type: "number", Description: "(create/update) What the page may spend per day asking the app's agent, the whole app together, in dollars. Default 2.00. The owner pays."},
				"ask_user_daily_usd": {Type: "number", Description: "(create/update) The same per user, so one user of a shared app cannot spend everyone's. Default 0.50. Each user may also ask at most 200 times a day."},
				"pipeline_id":        {Type: "string", Description: "(create/update) Optional name or id of a stored pipeline this app RUNS: required by a \"pipeline\" section, which gives the app a submit form, a live stage-by-stage transcript, and a history of past runs. Author the pipeline first with the `pipeline` tool. Binding one that is not the app's own gives the app its own copy of it, its stage agents and machines copied with it. This is how a multi-stage recipe (research, review, debate) becomes an app the user can open, rather than a tool only an agent can call."},
				"memory":             {Type: "boolean", Description: "(create/update) Whether the app's agents remember the people using it: a memory of the app's own, one per person and seen only by them (they can view it, forget it, or turn it off for themselves under the app's ⚙), shared by all its agents. Off for a new app unless set; an app with no agent ignores it."},
				"starting_facts":     {Type: "array", Items: &ToolParam{Type: "string"}, Description: "(create/update) What the app's agents know from the start, one short fact each (\"prices are in euros\"): given to each of them every turn, apart from what they learn, and shown read-only under the app's ⚙. Passed whole (omit to keep; [] to clear)."},
				"expose_pipeline":    {Type: "boolean", Description: "(create/update) With pipeline_id: also offer the pipeline as a tool outside the app (<slug>_run_pipeline, an input in, its final output back), for the owner's agents when ticked and their MCP clients."},
				"data_sources": {
					Type:        "array",
					Description: "(create/update) Script-backed READ endpoints, the app's logic: each {name, script, language?, capabilities?, inputs?, expose?, managers_only?}. The script (python, or language:\"bash\") gets the app's records as the env var records, a JSON string (read it with `from gohort import records` then `recs = records()`, which also reads a large set the framework sent as a file), each query param as its own env var (read every one defensively: the page fetches with none set), and caller, caller_role, caller_username, caller_name and caller_email (who is using the app), set by the host; it PRINTS JSON. Served at data/<name> with the name slugified (balance_step is data/balance-step). External data: `from gohort import fetch_url`, wrapped in try/except. On update, send only the ones you add or change; the rest stay. Read app_def(action=\"help\", topic=\"scripts\") before writing or changing a script in a session: it is the whole reference (capabilities, credentials, the owner's tools, the model, files, progress).",
					Items:       &ToolParam{Type: "object"},
				},
				"actions": {
					Type:        "array",
					Description: "(create/update) Script-backed BUTTONS, the write side: each {name, label?, desc?, script, language?, capabilities?, confirm?, inputs?, expose?, managers_only?, schedule?}, at the TOP LEVEL beside sections. The script gets records, its body fields as env vars, caller, caller_role, caller_username, caller_name and caller_email (who clicked, set by the host, no param can change them), and PRINTS a JSON object {message?, records?, result?, shared?, shared_delete?, files?}: the framework upserts the records it returns (a script never writes the store itself). A page calls it with app.action(name, body); schedule {interval_seconds | cron | setting, max_idle_days?} also runs it unattended. On update, send only the actions you add or change; the rest stay. Read app_def(action=\"help\", topic=\"scripts\") before writing or changing a script in a session: it is the whole reference.",
					Items:       &ToolParam{Type: "object"},
				},
				"libraries": {
					Type:        "object",
					Description: "(create/update) Python modules the app's scripts share, {module name: source}: the price table and helpers several scripts use, written once and imported (`from engine import price`). In a project folder, every lib/<name>.py is one. Passed wholesale replaces the set (omit to keep).",
				},
				"settings": {
					Type:        "array",
					Description: "(create/update) The app's TUNABLES, declare one for anything a person would plausibly change without re-authoring the app: a refresh interval, a threshold, a limit, a unit, which source or repo. Each is {name, label?, type?, default?, help?, scope?, options?, min?, max?}. type is \"string\" (default), \"number\", \"toggle\" or \"choice\" (then list options); default is the value scripts see until someone sets one (always a string, e.g. \"5\"); min/max bound a number. scope is \"owner\" (default: one value for everyone, for things that run against the owner's credentials, which repo, which calendar) or \"user\" (each person of a shared app keeps their own, their city, their units). The framework renders the Settings page from this list (a Settings button on the app's My Apps row; nothing to wire) and hands EVERY setting to EVERY script as an environment variable named after it, alongside records, read it like a param: `os.environ.get('refresh_minutes', '5')` (python) or `\"$refresh_minutes\"` (bash). Do NOT hardcode a constant a person would want to change; declare it here and read it from the environment. Passed wholesale on update (omit to keep the existing list). Only names, not values, travel with the app; a person's set values stay on their deployment.",
					Items:       &ToolParam{Type: "object"},
				},
				"checks": {
					Type:        "array",
					Description: "(create/update) What the app is supposed to do, as tests that live with it: script checks {name, script, records?, database?, inputs?, expect} and page checks {name, records?, database?, steps}. They run on action=test and on EVERY save, and a save that breaks a check that passed is REFUSED, the previous version kept serving. A feature is not done until it has a check, and a bug fix adds the check that would have caught it. At most 20. On update, send only the checks you add or change: each replaces the one of its name, and the rest stay (confirm_rewrite:true with the full list deletes one). app_def(action=\"help\", topic=\"checks\") is the whole format.",
					Items:       &ToolParam{Type: "object"},
				},
				"sections": {
					Type:        "array",
					Description: "(create/update) Ordered sections, each an object with a `kind` plus kind-specific fields; every section may set `title` and `subtitle`, and `managers_only`:true to show it to the app's owner and managers alone (the owner names managers when sharing; an ordinary user's page leaves it out). Kinds: \"form\" (a create form, set `fields`, `submit_label`, and `modal`:true for the signature structured-create look) - \"table\" (the record list, set `columns`, ALWAYS set `empty_text`, and set `editable`/`deletable` on any table paired with a create form) - \"display\" (read-only pairs) - \"chart\" (bar|line|area|pie, set `chart_type` plus inline labels+series OR a `source_script`; this is how an app graphs/plots/trends) - \"chat\" (a conversation panel bound to an agent) - \"workbench\" (the SINGLE section that IS a three-panel list | document | chat app, do not also add form/table/chat) - \"html\" (set `html`, a full HTML/CSS/JS canvas rendered verbatim, inline <script> RUNS; this is how you build a GAME, a canvas animation, a simulation, or any custom visual the other kinds can't express, and the only place a declarative app can reach the runtime's extension registries, custom pipeline block renderers silently do nothing unless the section is listed BEFORE the pipeline section and the blob is a fragment rather than a whole document, so read action=\"help\" first) - \"actions\" (a row of script-backed buttons) - \"empty\" (a centered placeholder). A good app = ONE html section, a designed page calling its backend through window.app; a plain list = a modal form + an editable table over the same records; a game = ONE html section. **Call action=\"help\" for the full spec**: every field of every kind, data_sources, actions, schedules, and the worked examples.",
					Items:       &ToolParam{Type: "object"},
				},
			},
			Required: []string{"action"},
		},
		Touches: appDefTouches,
		Handler: func(ctx context.Context, args map[string]any) (out string, err error) {
			action := strings.ToLower(strings.TrimSpace(stringArg(args, "action")))
			// The folders this call names are in the workspace the session is
			// working in now, a switch made earlier this step included.
			t.adoptSessionWorkspace(ctx)
			if named := t.appDefWorkingApp(action, args); named != "" {
				defer func() {
					if err == nil {
						out = fmt.Sprintf("(No id given, so this is %q, the app this session is working on.)\n", named) + out
					}
				}()
			}
			defer func() {
				if err == nil {
					t.noteWorkingApp(action, args)
				}
			}()
			// A shortened field from get pasted back would overwrite the real
			// content with its placeholder (app_def_tool_reverse.go).
			if msg := appOmittedRefusal(action, args); msg != "" {
				return msg, nil
			}
			// An app this person maintains for its owner, not their own: a
			// maintainer changes its sections and wording, and nothing else
			// (app_maintainers.go). The rest of every action below reads
			// their own apps, so an action not on the list never reaches it.
			if slug := appDefSlug(args); slug != "" && action != "create" {
				if spec, maintained, ok := t.appForTurn(slug); ok && maintained {
					if msg := appMaintainerRefusal(action, args, spec); msg != "" {
						return msg, nil
					}
				}
			}
			switch action {
			case "update", "update_section", "add_section", "remove_section", "patch_html", "patch", "replace_function", "patch_function":
				if err := t.appFolderOwnsEdit(args); err != nil {
					return "", err
				}
			}
			// A change to an app that already exists asks the owner first,
			// once per app per session (change_approval.go). Running,
			// testing and reading never ask.
			switch action {
			case "update", "update_section", "add_section", "remove_section", "patch_html", "patch",
				"replace_function", "patch_function", "revert", "undo", "restore", "delete", "add_asset", "remove_asset", "discard":
				if slug := appDefSlug(args); slug != "" {
					if prev, _, ok := t.appForTurn(slug); ok {
						if msg := t.approveChange("app", slug, appChangeDetail(action, args), appChangeOp(action)); msg != "" {
							return msg, nil
						}
						// An agent this app stops using, by this change or by
						// its delete, is offered for deletion when nothing else
						// uses it (agent_used_by.go).
						if prevAgent := strings.TrimSpace(prev.AgentID); prevAgent != "" {
							defer func() {
								if err == nil {
									out += t.appAgentLeftoverNote(slug, prevAgent)
								}
							}()
						}
					}
				}
			case "create":
				// A new app is this session's own work from here on.
				if slug := slugify(firstNonEmptyStr(stringArg(args, "slug"), stringArg(args, "name"))); slug != "" {
					if _, ok := LoadAppSpec(t.user, slug); !ok {
						t.approveChange("app", slug, "", ChangeNew)
					}
				}
			}
			switch action {
			case "create", "update":
				return t.appDefCreateOrUpdate(args, action == "update")
			case "list":
				return t.appDefList()
			case "stores":
				return t.appDefStores(args)
			case "request_store":
				return t.appDefRequestStore(args)
			case "program":
				return t.appDefProgram(args)
			case "get":
				return t.appDefGet(args)
			case "update_section":
				return t.appDefUpdateSection(args)
			case "add_section":
				return t.appDefAddSection(args)
			case "remove_section":
				return t.appDefRemoveSection(args)
			case "patch_html", "patch":
				return t.appDefPatchHTML(args)
			case "replace_function", "patch_function":
				return t.appDefReplaceFunction(args)
			case "revisions", "history":
				return t.appDefRevisions(args)
			case "commit":
				return t.appDefCommit(args)
			case "discard":
				return t.appDefDiscard(args)
			case "revert", "undo", "restore":
				return t.appDefRevert(args)
			case "test":
				return t.appDefTest(args)
			case "verify":
				return t.appDefVerify(args)
			case "delete":
				return t.appDefDelete(args)
			case "checkout":
				return t.checkoutFolder(args)
			case "publish":
				return t.syncedFolder(args, t.appDefPublish)
			case "run":
				return t.appDefRun(args)
			case "pack":
				return t.appDefPack(args)
			case "unpack":
				return t.appDefUnpack(args)
			case "add_asset":
				return t.appDefAddAsset(args)
			case "remove_asset":
				return t.appDefRemoveAsset(args)
			case "help", "":
				if topic := strings.TrimSpace(stringArg(args, "topic")); topic != "" {
					if text, ok := appDefHelpTopic(topic); ok {
						return text, nil
					}
					return "", fmt.Errorf("no help topic %q: the topics are contract, scripts, checks and page", topic)
				}
				return appDefHelpText + "\n\nIn full, on their own: help topic=contract (what an app gets from gohort: who is using it, its database, models, tools, MCP and APIs), topic=scripts (data_sources and actions), topic=checks, topic=page (window.app).", nil
			default:
				return "", fmt.Errorf("unknown action %q: use checkout | publish | run | pack | unpack | create | update | update_section | add_section | remove_section | patch_html | replace_function | revisions | revert | test | verify | commit | discard | list | get | stores | request_store | program | delete | add_asset | remove_asset | help", action)
			}
		},
		// Every call this round runs in the order asked, in the lane every
		// serial-fire tool shares.
		//
		// Every write here is load, modify, save of the WHOLE spec, so two
		// parallel writes to one app are a lost update. Observed: one round
		// sent an update with actions:[{name:"step"}] and a sibling update
		// with sections + note; the second saved over the first and the action
		// was gone. A lane per app closed that, and left the folder open:
		// publish, run and checkout read or write the app's folder in the
		// workspace, and a lane of app_def's own kept it out of the order the
		// loop gives a round that writes (dispatchTools), so a workspace edit
		// in the same round ran beside the publish. Builder edited a folder
		// and published it in one round, the publish read the folder first,
		// and "Published" went out with the edit missing.
		SerialFirePerBatch: true,
	}
}

// appDefOnOneApp are the actions that act on one existing app, which a call
// naming none takes to mean the app the session is working on. Not delete:
// a delete names what it deletes.
var appDefOnOneApp = map[string]bool{
	"get": true, "update": true, "update_section": true, "add_section": true, "remove_section": true,
	"patch_html": true, "patch": true, "replace_function": true, "patch_function": true,
	"revisions": true, "history": true, "revert": true, "undo": true, "restore": true,
	"test": true, "verify": true, "add_asset": true, "remove_asset": true, "pack": true, "request_store": true,
	"commit": true, "discard": true,
}

// appDefWorkingApp fills in the app a call means when it names none: for an
// action on one app, the app this session last worked on (ChatSession.App),
// and for a checkout given only a folder ("plant-care.app"), the app that
// folder is named for, when there is one. It returns the slug it filled in
// for the first, so the reply can say which app it acted on.
func (t *chatTurn) appDefWorkingApp(action string, args map[string]any) string {
	if appDefSlug(args) != "" {
		return ""
	}
	if action == "checkout" {
		dir := strings.Trim(strings.TrimSpace(stringArg(args, "dir")), "/")
		if slug := slugify(strings.TrimSuffix(filepath.Base(dir), ".app")); dir != "" && slug != "" {
			if _, _, ok := t.appForTurn(slug); ok {
				args["id"] = slug
			}
		}
		return ""
	}
	if !appDefOnOneApp[action] || t.session == nil || t.session.App == "" {
		return ""
	}
	if _, _, ok := t.appForTurn(t.session.App); !ok {
		return ""
	}
	args["id"] = t.session.App
	return t.session.App
}

// noteWorkingApp keeps the app a call that went through acted on as the one
// this session is working on.
func (t *chatTurn) noteWorkingApp(action string, args map[string]any) {
	if t.session == nil || action == "delete" {
		return
	}
	slug := appDefSlug(args)
	if action == "publish" {
		if d := strings.TrimSuffix(strings.Trim(strings.TrimSpace(stringArg(args, "dir")), "/"), ".app"); d != "" {
			slug = slugify(filepath.Base(d))
		}
	}
	if slug == "" {
		return
	}
	if _, _, ok := t.appForTurn(slug); ok {
		t.session.App = slug
	}
}

// appDefSlug is the app a call names, resolved the way appDefCreateOrUpdate
// resolves it, so "My Game", "my-game" and id:"my-game" are one app. "" for a
// call naming none (list, help).
func appDefSlug(args map[string]any) string {
	return slugify(firstNonEmptyStr(stringArg(args, "id"), stringArg(args, "slug"), stringArg(args, "name")))
}

// The help topics: what app_def(action="help", topic=...) answers. The
// scripts reference was the data_sources and actions parameters' own text,
// 13 KB a worker carried on every round of a build; a parameter now says the
// essentials and where the rest is. checks and page are the references the
// code keeps (appcheck.Reference, apppage.API), so they cannot drift.
const appDefDataSourcesHelp = "(create/update) Optional script-backed data endpoints: the way to give an app real LOGIC instead of plain stored-record CRUD. Each is {name, script, language?, capabilities?, inputs?, expose?, managers_only?, reads?}. READS: `reads` is the part of the records the script is handed, in the same shape the page queries with: {\"where\": {\"kind\": \"entry\", \"day\": {\">=\": \"2026-11-01\"}}, \"order\": \"-created\", \"limit\": 200} (where: a field equals a value, or one comparison per field: = != < <= > >= in contains; all must hold; order: one field, - for newest or largest first; limit at most 500). An app with many records (a log, an inventory, a ported table) should declare it, so records() holds what the script needs rather than everything; its checks run the same query over their records, so a wrong query fails its check. For a query that depends on the request (this week, this person), `from gohort import query` then `rows = query({\"where\": {...}})` asks while the script runs. expose:true also offers it as a read tool outside the app (read_<slug>_<name>), as an action's expose does. WHEN THE APP HAS A CHAT AGENT, the agent can read every data source as a tool in the app's chat (and see what each action is doing and the person's records), so a status the page shows (a progress bar, a state per item) is a status the agent can report: compute it in a data source rather than only in the page's JavaScript. inputs is {name: what to give it} for the query params it reads, which the agent is asked for. The script (python by default; set language:\"bash\" for shell) COMPUTES the JSON a table/display renders: the app's stored records arrive as an ENVIRONMENT VARIABLE named records holding a JSON string, oldest first by their created stamp (so the newest, e.g. the location just entered, is records[-1]), each request query param arrives as its own env var, and caller is the id of the person viewing (set by the framework, never by a param; theirs in this app), with caller_username, caller_name, caller_email and caller_role saying who they are (from gohort import me gives all of them); the script must PRINT a JSON value to stdout (a JSON array for a table, a JSON object for a display). Read the records like this (python): `from gohort import records` then `recs = records()` (a set over 100 KB arrives as a file named by records_file, with records left empty; records() reads either), do NOT write `json.loads(\"records\")` (that parses the literal word, not the data) or `os.environ['records']` without a default. Bash: `echo \"$records\"`, or `cat \"$records_file\"` when it is set (a large set comes as that file, with records empty). INPUTS COME FROM records, NOT query params: when the app has a FORM that saves entries (a city, a name, an item), the user's typed value was saved as a RECORD, read it from `records`, e.g. `recs = json.loads(os.environ.get('records','[]')); city = recs[-1].get('city')` (match the form field's name). Nothing passes form fields as query-param env vars, so `os.environ.get('city')` is ALWAYS empty and the panel shows nothing: this is the #1 reason a form-driven app looks 'disconnected' (you add a location but no forecast appears). A data source reads the SAVED RECORDS; query params are only for filters you wire yourself. CRITICAL: the section fetches this data source the moment the page LOADS, with NO query params set yet, so read EVERY param defensively (`os.environ.get('city', '')`, never `os.environ['city']`) and return valid JSON even when params are empty, or the app errors on open. To pull external data, call the gohort hook (fetch is granted by default, you need NOT declare capabilities for a public URL): `from gohort import fetch_url` then `r = fetch_url(url)`, the host performs the fetch (the sandbox has no raw network); the result is a dict `{status, headers, body}`. For a host behind one of the OWNER's API credentials, use `from gohort import fetch_via` then `fetch_via(\"<cred>\", url)`: auth is injected server-side, and the owner's credentials are AUTO-GRANTED to app scripts, so you do NOT declare capabilities for them (a plain fetch_url of a credential-covered host also auto-routes through it). Reuse an existing tool's credential + path here rather than hardcoding auth. fetch_url RAISES on a transport failure (bad/blocked host, timeout), so wrap it: `try: r = fetch_url(url)` / `except Exception as e:` and still PRINT valid JSON (e.g. `[]` or `{\"error\": str(e)}`) so the panel renders instead of 500ing. Then check `r['status']` and `json.loads(r['body'])`. URL-ENCODE every value you interpolate into a URL: `from urllib.parse import quote` then `url = f\"...?name={quote(city)}\"`, an unencoded space or comma (e.g. a city like 'Santa Cruz, CA') makes the fetch REFUSE the URL. Network HTTP libs (requests, urllib.request, curl, http.client) are BLOCKED (only fetch_url reaches the network), but urllib.parse (quote/urlencode) is fine and is the right tool for building URLs. A table/display section then sets source_script:\"<name>\" to read from it instead of the record store. Names are slugified (lowercase, underscores and other non-alphanumerics become hyphens): a source named balance_step is served at data/balance-step, and the page must fetch that slugified name. A data source is also how a page gets COMPUTED JSON back on demand (a generator, a game step, a calculation): `fetch('data/<name>?k=v')`, each query param arriving in the script as an env var. Run app_def action=test after authoring to confirm the script prints valid JSON. Use this for apps that fetch/aggregate/transform (a dashboard over an API, a computed report) rather than just collecting form entries. Owner-only today."

const appDefActionsHelp = "(create/update) Optional script-backed action buttons: the WRITE side of the logic seam (data_sources is the read side). Each is {name, label?, desc?, script, language?, capabilities?, confirm?, inputs?, expose?, managers_only?, schedule?, reads?}. reads and query() work as for data sources. A button labeled `label` runs the script when clicked; the script receives the app's stored records as an env var named records (a JSON string; read it with `from gohort import records` then `recs = records()`, which also reads a large set sent as a file, NOT `json.loads(\"records\")`) plus any params, plus caller (the id of the person who clicked, theirs in this app; the framework sets it and no param can change it; on a scheduled run it is the owner's) and who they are as caller_username, caller_name and caller_email, and PRINTS a JSON OBJECT {message?: string, records?: [...]}. The FRAMEWORK upserts any returned records into the app's store (so they appear in the tables: your script does NOT write the store itself) and shows the message. A page calling an action (app.action(name, body); the body's fields arrive as env vars) gets back {message, saved, records, result}: the records as saved (keys filled in) and whatever the script printed under result. So a step that CHANGES state and shows what happened (a game turn, a generated entry) is ONE action: read the state from records, print the changed record in records and what to show in result. Data sources only read. Use for app verbs like \"Sync now\", \"Generate\", \"Refresh from API\". An action may take as long as its work does (a download, an extraction of a large archive): there is no fixed time limit, and one still running after a few seconds carries on as a job while its button shows a spinner, the latest line the script printed, and Stop. So PRINT A PROGRESS LINE as the work goes (to stderr, or stdout before the final JSON is fine: only the last JSON object is the reply); a script silent for five minutes is stopped as stuck. A page calling it with app.action gets the outcome when it ends, and onProgress(line) meanwhile. Surface the buttons with an `actions` section. Set confirm for destructive ones. WHEN THE APP HAS A CHAT AGENT (agent_id), every action is also one of that agent's tools in the app's chat, run as the person chatting exactly as their click would run it (the button shows it running), so the agent can do what the page's buttons do and nothing more; desc is what it reads to choose one, and an action with confirm asks the person before the agent's call runs. inputs is {name: what to give it} for the values the action reads beyond the records (each arrives as an env var, like a page's app.action body field); the agent is asked for exactly those, and an action without inputs takes nothing from it. expose:true ALSO offers the action as a tool outside the app, so the app can be used with no page open: the owner can tick it on any of their agents (it is never on an agent by default) and call it from their MCP clients. It runs as the owner's click would. One with confirm asks before an agent's call runs, and over MCP asks the person in their client, offered only to a client that can ask them on a key they set to ask. Expose the verbs worth using from elsewhere (add an entry, look something up), not every button. MANAGERS: for \"only admins can approve / reset / remove other people's entries\", set managers_only:true on the action (or a data source): the host refuses it to ordinary users and leaves its button off their page. Every script also gets caller_role, set by the host: \"owner\", \"manager\" or \"user\", for logic that differs by person (a manager may delete anyone's suggestion, a user only their own). Never build your own admin list in a setting: managers are set on the app, and a setting cannot hide a section or refuse a built-in button. An app made only to be used this way (a store an agent or an MCP client adds to and reads) may leave sections out: it gets a one-section page naming its tools. capabilities work the same as data_sources (e.g. [\"fetch\"] for `from gohort import fetch`). TO REUSE ONE OF THE OWNER'S TOOLS (a forecast, a lookup they already have) instead of copying its code, CALL it: add \"tool:<name>\" to capabilities (on top of the default fetch and log) and `from gohort import call_tool; out = call_tool(\"get_weather\", city=city, state=state, forecast=True)`, which returns the tool's output: when it is JSON, use it directly (out.get('current'), out['forecast']) or json.loads(out); otherwise it is text. Data sources call tools the same way. Only the owner's own active tools or ones added from the catalog, the deployment's MCP tools (named <server>_<tool>; survey lists the servers) and the tools of the owner's own MCP servers (theirs when they use the app, and someone else's run only when the owner lends it on the app's Settings, What it reaches), and only ones that never stop to ask before running; the save says so if a declared one will be refused. An MCP tool runs as the person using the app, so a server with a sign-in per person (Atlassian) answers with what that person may see, and asks them to connect first if they have not. TO USE THE MODEL FROM THE BACKEND (a summary, a classification, generated text): add \"ask\" to capabilities and `from gohort import ask; text = ask(\"Summarize: \" + notes)` (json=True for a JSON answer to json.loads). It asks the app's agent (agent_id) with no tools; the owner pays, under the same daily caps as the page's ask. WHEN THE AGENT SHOULD ACT, NOT ONLY ANSWER (a game master rolling dice with calculate, an assistant looking something up): add \"run_agent\" and `from gohort import run_agent; reply = run_agent(prompt)`, the app's agent run WITH its tools (agent=\"<name>\" for another agent made for this app with owning_app), returning its reply (it reads as its JSON when the reply is JSON). What its tools made or attached (a rendered song, a picture) is in reply.files, paths in the script's folder: keep one on a record by naming it in the action's files reply, which moves it there. run_agent(prompt, thread=\"<name>\") continues a conversation: the agent sees that thread's earlier exchanges, and the thread is the caller's own (the person, and the MCP or HTTP key they called from); fresh=True starts it over. Without thread every call stands alone. For an action a client talks to, take the thread name as one of its inputs and pass it on. \"run_pipeline\" and run_pipeline(input) run the app's pipeline to the end and return its final output; it happens inside the script's run (an action waits for as long as the agent or pipeline keeps working, a data source at most 5 minutes), so a long pipeline a page should show progress for belongs in a pipeline section instead. Both run as the person using the app, a tool that stops to ask first is refused, and both draw on ask's daily caps. TO KEEP THE APP'S OWN COLLECTION CURRENT (the latest release notes fetched each night): add \"knowledge_add\" and `from gohort import knowledge_add; knowledge_add(\"Release notes\", title, text)`, a document added to one of the app's own collections (made with collections create owning_app) by its name; a later add of the same title replaces it. It reaches no other collection.\n\nSELF-UPDATING (dashboard / tracker): add `schedule` to an action to ALSO run it unattended on a timer, with no one clicking and no page open, this is how an app keeps itself fresh. `schedule` is {interval_seconds?, cron?, setting?, max_idle_days?}: set EITHER interval_seconds (fixed cadence; floored to 30s for background) OR cron (e.g. \"MON 09:00\", \"* 08:00\" style NextCronOccurrence spec). Each fire runs the SAME script the button runs, in the owner's sandbox, and upserts what it returns, so the shape you choose decides behavior: a TRACKER returns a record with a NEW/absent key each fire (a fresh row appended over time, e.g. hourly {ts, value}: pair it with a chart/table to see history); a DASHBOARD returns a record with a FIXED key each fire (the latest snapshot replaced in place). To let the owner change WHEN it runs on the Settings page (a morning refresh moved from 6:00 to 7:00) instead of asking you, add setting: \"<name>\" naming an owner setting whose value is a time of day (\"06:00\", daily), a schedule like \"MON,FRI 09:00\", a number of minutes (\"30\"), or a number with its unit (\"45s\", \"2h\"); declare that setting (scope owner, a default such as \"06:00\", help saying it is when the app refreshes). Its value replaces cron and interval_seconds, and a value that does not read as a time is refused on the Settings page. Set max_idle_days to auto-pause the schedule after N days with no page view (it re-arms on the next visit) so a tracker nobody watches stops burning the sandbox. Only the app's OWNER copy self-updates; other users of a shared app still get fresh data when they open it. An imported app runs no scheduled script until its owner enables it. Use a schedule for 'refresh the metrics every hour', 'log the price daily', 'keep the leaderboard current': an action WITHOUT a schedule stays a manual button."

// appDefChecksHelp is what the checks parameter said beyond the format.
const appDefChecksHelp = "(create/update) What the app is supposed to do, as tests that live with it: run by action=test and on EVERY save, and a save that breaks a check that passed is REFUSED, the previous version kept serving. A feature is not done until it has a check, and a bug fix adds the check that would have caught it. Two kinds. A PAGE check drives the app's page in a real browser as a person uses it: {name, records?, steps}, each step one of {fill: \"<field label>\", with: \"<text>\"}, {click: \"<button or link text>\"}, {choose: \"<select label>\", option: \"<text>\"}, {see: \"<text>\", in?: \"<section title>\"}, {not_see: \"<text>\", in?}, {rows: <n>, in: \"<table or list title>\"}, named by what a person SEES (never a selector or id), and it reaches into an html section's frame too; a button that asks to confirm (a table's Delete) opens a dialog, and while one is open the steps act inside it: confirm with {click: \"OK\"}; any page error or failed request fails it. A SCRIPT check: {name, script, records?, inputs?, expect}. name says what it checks, as a person would (\"totals the week\"); script names a data source or action; records are the app records the run sees (scratch, never anyone's data); inputs are its query params or body fields; expect is a list of {path?, equals | contains | count | exists}, path a dot path into the printed JSON (\"rows.0.total\"), empty for the whole value. A check run reads and writes nothing outward: no POST/PUT through fetch or a credential, no call_tool, run_agent, run_pipeline, store command or notification, so a check of a part that does those tests what the script prints, not the write. Both run on scratch records (a page check's records seed them), so a check never reads or changes anyone's data; a page check may not use the app's chat or pipeline. At most 20. On update, send only the checks you add or change: each replaces the one of its name and the rest stay; confirm_rewrite:true with the full list deletes one."

// appDefHelpTopic is one help topic, and false for one there is not.
func appDefHelpTopic(topic string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(topic)) {
	case "scripts", "script", "data_sources", "actions":
		return "data_sources:\n" + appDefDataSourcesHelp + "\n\nactions:\n" + appDefActionsHelp, true
	case "checks", "check":
		return appcheck.Reference + "\n\nHow they run:\n" + appDefChecksHelp, true
	case "contract", "gohort", "what an app gets":
		return apppage.Contract, true
	case "page", "window.app", "app":
		return "A page's backend is window.app, which offers exactly these calls (nothing else exists):\n\n" + apppage.API + "\n\n" + apppage.Work, true
	}
	return "", false
}

const appDefHelpText = `app_def actions:
- create {name, slug?, description?, notes?, record_key?, sections:[...]}, author an app, served at /apps/<slug>/. Write notes (purpose, decisions and why, open items) for the next author. Data-shaped or fully interactive (a game, an animation): both are in scope; see the html section kind.
- update_section {id(slug), section_id, section_def:{...}, note?}, replace ONE section by id, everything else untouched. add_section {id(slug), section_def:{...}, after?, note?}, insert one. remove_section {id(slug), section_id, note?}: drop one. All three go through the same guards as update (a dropped functional section, a stranded record field, a shrunken html document are refused the same way), so prefer them to update whenever the change is one section: re-sending the whole array is how sections get silently lost.
- update {id(slug), ..., sections:[...]}, revise an app in place. REPLACES the page with what you send, so an html app means re-sending the whole document AND a sections array means the WHOLE set: a section you leave out is a section you delete. data_sources, actions and checks do NOT: send only the ones you add or change, each replacing the one of its name, and the rest stay as they are (the reply names what it kept); to delete one, send the full list with confirm_rewrite:true. Dropping a FIELD that stored records still carry is REFUSED by name (keep it as a table column, migrate, or confirm_rewrite:true if the values are disposable). Dropping the one that runs the app (pipeline / chat / workbench) is REFUSED for that reason: the page still renders and verify still passes without it, so the loss is invisible everywhere else. Call action="get" first; it returns the sections in the shape update accepts, with any field over 4000 characters shortened to a placeholder: get with section_id=<id> returns that section in full, and an edit carrying a placeholder is refused. An update that shrinks an html app sharply, or that drops functions the rest of the code still calls, is REFUSED (pass confirm_rewrite:true if you really are re-authoring from scratch), that shape is a half-finished rewrite, and it deletes working code while still parsing and loading clean.
- replace_function {id(slug), function, replace, section?|section_id?|script?, note?}: swap ONE named function in an html section, or (script=<name>) one Python def / bash function in a data source or action. Name it, hand over the whole new function, and the server finds the old one: you never reproduce a line of it, so this cannot fail on whitespace and does not need the current document in front of you. THE action for "rewrite drawBird" / "fix the collision function" / "make the car look different".
- patch_html {id(slug), find, replace, section?|section_id?|script?, note?}, change PART of an html section, or of a data source / action when script=<name> is passed, by exact find/replace. For edits smaller than a function (a constant, a one-line bug): find must match EXACTLY ONCE (zero or several are refused, never guessed), and everything outside the match is left untouched. Both in-place edits are parsed, checked for calls to code they would delete, and loaded in a real browser BEFORE they are kept: an edit that breaks any of those is rolled back and the previous revision keeps serving.
- revisions {id(slug)}: the last few versions of the app, newest first, each shown as its SIZE and FUNCTION COUNT next to the one serving now. A version much larger than the current one is an edit that removed code.
- revert {id(slug), to?}: restore a kept revision (stamp, or its position in the listing; omit for the most recent). The version it replaces is kept too, so a revert is undoable. Reach for this the moment an edit turns out to have deleted something, instead of reconstructing the app from memory: reconstructing from memory is what deletes things.
- list, your apps: [{slug, name, desc, verified: pass|fail|stale|never}], and the apps you maintain for someone else, marked maintained_for: <owner>.
- checks, on create or update: what the app is supposed to do, as tests that live with it (see the checks parameter). action=test runs them; every save runs them, and a save that breaks one that passed is refused. Add one with each feature.
- An app you MAINTAIN for its owner: get it, and change its sections and wording with update_section, add_section, remove_section, or update with name, description, notes or sections. Its scripts, page code (html and card sections), sharing and settings are its owner's: anything else is refused, naming them. Your change lands in the owner's app, and its history names you.
- program {name}: whether a program a script would run is installed where scripts reach it (said to an admin only), or the steps to hand an admin.
- request_store {id(slug), store, write?, commands?, pull?, why}: ask for what the app needs on a store (read always; write to add/change/delete files, commands to run its registered commands, pull to copy files in from the store it pulls from). An admin decides: on a card in this chat when the person is one, otherwise in the admin's approvals. Ask once per store, for exactly what the scripts use, and say why.
- stores {id?}: the file stores on this deployment you can build on: what each holds, the commands registered on it (with the admin's guide to each), where it pulls from, and with id what that app is granted. Call it before writing anything that downloads, extracts or moves files, and use store_action (a command's mapped actions) / store_command / store_pull rather than your own code.
- get  {id(slug), script?}: one app's full section definition, its standing notes, its revision + change note, its verify status, its record fields (derived from the sections) next to the live record count and any stored fields the sections no longer name, its retained sample, each script's size and function names (script=<name> returns that one script's body), and how its scripts went when they last ran for real (recent_runs: when, how started, ok or the error; script=<name> adds what each run sent to log()). Read it before revising an app you did not just build, and read recent_runs first when someone says an app is broken.
- test {id(slug), sample?:[{...}], params?:{...}}, RUN every data_source + action script and report each one's output/errors (catches broken scripts before the user opens the app). Run this after authoring any app with scripts. Pass sample=[{field:value...}] (example form submissions, keyed by the form's field names) to exercise the full form→record→data-source→output chain even before any real records exist, e.g. test that adding {"city":"Santa Cruz, CA"} actually yields a forecast.
- verify {id(slug), sample?:[{...}]}, the FINAL gate before telling the user the app is ready: runs every script (like test) AND loads /apps/<slug>/ in a real headless browser as the user, reporting JS console errors, uncaught exceptions, failed requests, whether the sections actually rendered, and, per data source, whether the page really fetched its live endpoint (catches a working script no section is wired to). A page that shows the app's records is loaded a second time with records in it (sample, else the one kept from an earlier test, else your checks' records), since a page can load clean empty and break on its first record; with none of those and nothing saved, verify fails and asks for sample=[...] shaped as the page saves records, of every kind it keeps. An app is NOT done until verify passes.
- delete {id(slug)}.

Section kinds: form (create form; set modal=true + submit_label for the structured-create look) | table (record list; always set empty_text; editable adds a per-row Edit dialog prefilled from the record, deletable + auto_refresh_ms keep it live) | display (read-only pairs) | chart (bar/line/area/pie from inline data or a source_script that prints {labels, series}) | empty (centered placeholder) | chat (live chat bound to the app's agent, requires agent_id) | pipeline (submit a run, watch its stages stream, browse past runs, requires pipeline_id) | workbench (three-column list|viewer|chat, the whole app; requires agent_id) | html (a full HTML/CSS/JS canvas, set the html field; inline <script> RUNS, so this covers anything the typed kinds can't express: games, canvas animation, simulations, custom visualizations, bespoke widgets. For markup a data source BUILDS, such as forecast cards with an icon per day, set source_script instead: the script prints {"html": "<markup>"} and the section renders it, again after every form save; html is then optional and its markup is the first paint. The html field itself is rendered verbatim, so "{html_forecast}" in it is shown as that text).

A GOOD APP is a web page and its backend: ONE html section holding a complete, designed page, which calls its Python data sources and actions through window.app (app.data, app.action, app.records, app.onChange). For a document the person writes with an agent beside it (lyrics, an essay, a letter, a spec), a workbench section with editable: true is the ready-made option (see the workbench help); a designed page is fine when the app's flow is more than that document, and then the document is a <textarea> made co-authored with doc = app.coauthor(textarea, {chip: <the element over the page's ask box>}): highlighting a passage shows it over the ask box, doc.ask(request) sends the document and the passage to the app's agent, and its change opens in the document's place as a diff to Apply or Reject (Apply fires the textarea's input event, so save there). Never write selection tracking, diffs or apply code of your own, and never a contenteditable editor. Typed sections are the shortcut for an app that is only a list or an admin form: a form (modal=true) + a table (editable, deletable) over the same records, wired to the record store for you. For an assistant app, set agent_id and add a chat section so the LLM lives inside the app. For a 'list | document viewer | chat' three-panel app, use ONE workbench section (it IS the whole app).

For LOGIC (fetch/aggregate/transform instead of plain CRUD): add data_sources:[{name, script, capabilities?}], a python script that reads the app's records with 'from gohort import records; recs = records()' (it reads the records env var, a JSON STRING, or the file a large set is sent as; never json.loads("records")) + query params, and PRINTS JSON; reach external data with 'from gohort import fetch_url; r = fetch_url(url)' (granted by default; r is {status,headers,body}; it RAISES on transport failure so wrap it in try/except and still print JSON). Then a table/display sets source_script:"<name>" to render the script's output. Served at /apps/<slug>/data/<name>, where <name> is SLUGIFIED (underscores become hyphens: balance_step is data/balance-step), so the page must fetch the slugified name. A page that needs computed JSON back on demand (a generator, a game step, a calculation) calls a data source with query params, fetch('data/<name>?k=v'), and each param arrives in the script as an env var. Run app_def action=test to execute the scripts and see their output/errors before telling the user it's ready. Owner-only.

For ACTION BUTTONS (the write side): add actions:[{name, label, script, capabilities?, confirm?, inputs?, schedule?}] at the TOP LEVEL of the call, beside sections (NOT inside a section), a script that gets the records + params and PRINTS {message?, records?}; the framework upserts the returned records (so they reach the tables) and shows the message. Add a section of kind "actions" to render the buttons; that section takes no fields of its own. Served at /apps/<slug>/action/<name> (POST), which answers {message, saved, records, result}: the records as saved, and whatever the script printed under result (any JSON). A step that changes state and shows what happened (a game turn, a generated entry) is ONE action: print the changed record in records and what to show in result; the page draws from the reply. An action that MAKES a file for a record (a rendered song, a chart, a PDF) writes it in its working folder, or has the app's agent make it (reply = run_agent(...); reply.files are the paths of what its tools made), and prints files:[{record: "<id>", file: "<path>", title: "<which one>"}]: the file is kept on that record (audio, video, pictures, PDF; 64 MiB each), the page lists and plays them with app.files.list(id), and they go when the record does. Data sources only read.

SHARED CODE: libraries:{"engine": "<python source>"} gives every script of the app a module it imports ("from engine import price"), so a table or helper two scripts need is written once. In a project folder, each lib/<name>.py is one. A library cannot take the name of a module scripts use (json, os, gohort, ...).

An action on an app with a pipeline_id ALSO receives the last FINISHED run, so a button can move a run into the record store: pipeline_output (the final stage's text) and pipeline_run (JSON: id, title, date, output, and blocks, one per stage, so the rounds survive, not just the verdict). Both are empty strings when nothing has finished, so read them with a default: run = json.loads(os.environ.get('pipeline_run') or '{}'). This is how "save this debate to history" is written: there is no other route from a run to the records, and inventing an env var name yields a script that prints valid JSON and does nothing forever.

For SELF-UPDATING apps (dashboard/tracker): add schedule:{interval_seconds?|cron?|setting?, max_idle_days?} to an action to run it unattended on a timer (no click, no open page). interval_seconds is floored to 30s; cron uses NextCronOccurrence ("MON 09:00"); setting names an owner setting holding the time ("06:00"), so the owner moves it on the Settings page. Each fire runs the same script and upserts what it returns: return a new-key record to APPEND a row (tracker/history), a fixed-key record to REPLACE the snapshot (dashboard). max_idle_days auto-pauses after N unviewed days (re-arms on next visit). Owner copy only; imported apps don't fire until enabled. To TELL the person when a run finds something (new cases, a finished download, a threshold crossed), call notify from the action's script: from gohort import notify, then notify("3 new cases", "CASE-1, CASE-2, CASE-3"). It lands in gohort's notifications (and by email or phone if they chose that), for the owner on a scheduled run and for whoever pressed the button otherwise; the same title again folds into one notice. Notify on a CHANGE worth hearing, not on every run, and never from a data source.

For SETTINGS (the knobs): add settings:[{name, label?, type?, default?, scope?, options?, min?, max?, help?}] at the TOP LEVEL for anything a person would change without re-authoring, an interval, a threshold, a unit, which source. The framework renders the Settings page (a Settings button on the app's My Apps row) and every script gets every setting as an env var named after it, e.g. minutes = int(os.environ.get('refresh_minutes', '5')). Declare a knob instead of hardcoding a constant; scope:"user" for a value each person of a shared app keeps for themselves.

=== SECTION KINDS (full spec) ===
(create/update) Ordered sections, each an object with a 'kind' plus kind-specific fields. Every section may set 'title' and 'subtitle'.

kind="form": a create form. Fields: 'fields' (array of {field, label, type, placeholder, rows, help}; type is text|textarea|number|select|toggle|tags|password, default text; select needs 'options':[{value,label}]), 'submit_label' (button text, default "Add"), 'modal' (boolean, when true the form opens from a "New" button in a dialog; the signature structured-create pattern). The form saves a record to the app's store.

kind="table": a list of the app's records. Fields: 'columns' (array of {field, label, flex, mute, link}; set 'link' to the name of another field holding a URL to render THIS cell as a clickable link, e.g. a story row {title, url} uses column {field:"title", link:"url"}. NEVER put raw <a>...</a> HTML in a cell value; cells are escaped and it shows as literal markup, use the link field instead), 'empty_text' (shown when there are no records, ALWAYS set this), 'editable' (boolean, adds an Edit button per row that opens the record in a PREFILLED dialog; the user fixes a typo or updates a value and saves in place. Fields default to the create form's fields (same types/labels/selects), or pass 'edit_fields' (same shape as form fields) to edit a different subset. Set this on any record-store table paired with a create form: records the user typed are records the user will want to fix. NOT for source_script tables: computed rows aren't stored records), 'deletable' (boolean, adds a Delete button per row), 'auto_refresh_ms' (poll interval; 2000 keeps the list live as records are added), 'source_script' (name of a data_sources entry, when set, the table's rows come from that SCRIPT instead of the record store; the script must print a JSON array).

kind="display": a read-only labeled-value panel. Fields: 'pairs' (array of {label, field}), 'source_script' (name of a data_sources entry whose script prints a JSON object; defaults to the record store when omitted).

kind="chart": a bar / line / area / pie chart. Set 'chart_type' (bar|line|area|pie; default bar). Data is EITHER inline, 'labels':[...] + 'series':[{name, points:[numbers]}] (one point per label; for pie use 'series':[{name, value}]), OR computed: set 'source_script' to a data_sources entry whose script PRINTS a JSON object {"labels":[...], "series":[...]} (optionally chart_type/title/options), i.e. a chart OF the app's records. Options (flat on the section): 'stacked' (bars), 'height', 'auto_refresh_ms' (poll interval for a source_script chart, this is how a live monitor stays live; polling pauses while the tab is hidden and resumes on return, so an unattended dashboard does not run your script forever). The section title is the heading; the chart draws no duplicate title. Use this to VISUALIZE what a table lists: e.g. a form logging {day, amount} + a data source that buckets them, rendered as a bar chart.

kind="actions": a row of script-backed action buttons (one per entry in the app's top-level 'actions'). Clicking a button runs its script and the framework persists what it returns + refreshes the tables. No fields needed; declare the scripts in 'actions' (see the actions parameter). Use for app verbs (Sync, Generate, Refresh).

kind="empty": a centered empty-state placeholder (for a 'nothing selected' panel). Fields: 'icon' (an emoji), 'title', 'hint'.

GRAPHICS AND SOUND IN AN html SECTION: when the user asks for pictures (weather icons, sprites, a logo), MAKE them or FIND them yourself; never ship a path to a file you have not added, and never ask the user to supply the art. Make: inline <svg> drawn in the markup (a sun is a circle and lines, a cloud three overlapping circles, rain a few slanted strokes), emoji, CSS shapes, or a PNG a script writes. Find: fetch_url(url, save_to="rain.svg") downloads a file into your workspace (an openly licensed icon set, a public-domain image), then add_asset publishes it. Generate: when the deployment has an image generator, add_asset with prompt (no path) has it draw the picture straight into the app; use it for illustrations, backgrounds, characters, a hero image, or whenever the user asks for artwork, and prefer inline SVG for small icons, which stay crisp and cost nothing. If it answers that no generator is configured, make or find the picture instead. Asset names are FLAT: assets/rain.svg, never assets/weather-icons/rain.svg and never /assets/... with a leading slash. An app has its own assets, images, fonts, sounds and models, and the scripts, stylesheets, JSON and WebAssembly its page loads, served to its page at the RELATIVE path assets/<name> (<script src="assets/app.js"> and <link rel="stylesheet" href="assets/app.css"> are put into the page as it is served, so a large library or a built bundle need not be pasted into the html): <img src="assets/hero.png">, <audio src="assets/jump.ogg">, new Image() / new Audio("assets/hit.wav") in JS, fetch("assets/level.json"), or a library's loader (it uses one of those underneath). Add one with action=add_asset from a file in your workspace (a script's output, a downloaded file). MAKING ONE: scripts run python3 3.6 with the standard library only, so no PIL, no numpy, and no := (3.8). Write a PNG with zlib + struct (the signature, an IHDR, one IDAT of zlib-compressed rows each starting with a 0 filter byte, an IEND, each chunk with its crc32) and a WAV with the wave module; an asset whose bytes are not the type its name says is refused. Run python by writing the script with workspace action=write, then action=run command="python3 <file>": a command is a shell line, not python. The OWNER's page can also replace or remove an asset itself, fetch("assets/<name>", {method: "PUT", body: file}) or {method: "DELETE"}; anyone else is refused, and GET assets answers {assets, can_write}, so show an owner-only upload control only when can_write is true. There is no file type for settings: an upload is a file input on the page and that PUT. generate_image shows the user a picture and keeps no file, so it is not a source of assets. With no asset, draw in code: canvas 2D primitives (fillRect / arc / paths / gradients), inline <svg>, CSS shapes and animation, emoji or text glyphs as sprites, or a data: URI embedded in the markup. Do not stall a build waiting on art: draw a placeholder and add the asset once there is a file.

3D IN AN html SECTION: WebGL runs, with pointer lock and fullscreen. Load three.js from a CDN with an import map, <script type="importmap">{"imports":{"three":"https://cdn.jsdelivr.net/npm/three@0.170.0/build/three.module.js","three/addons/":"https://cdn.jsdelivr.net/npm/three@0.170.0/examples/jsm/"}}</script>, then <script type="module">import * as THREE from "three"; import {GLTFLoader} from "three/addons/loaders/GLTFLoader.js";</script>. Pin the version: an unpinned URL changes under the app. A script or module from a CDN loads; a fetch to another site does not (the frame fetches only the app's own relative paths), so textures and models come from the app's assets: new THREE.TextureLoader().load("assets/brick.png"), new GLTFLoader().load("assets/ship.glb", g => scene.add(g.scene)). With no model file, build the scene from three's geometries (BoxGeometry, SphereGeometry, PlaneGeometry, groups of them); that is the default, not a fallback. Size the renderer to the frame (renderer.setSize(innerWidth, innerHeight), and again on resize) and set the section's height, e.g. "80vh".

kind="html": a full HTML/CSS/JS canvas. Fields: 'html' (the markup, rendered VERBATIM and unescaped; inline <script> RUNS) and optional 'height' (any CSS length, e.g. "640px" / "80vh": only used when the blob is a whole document; default min(80vh, 860px), except that a whole document which is the page's ONLY section, with no height, fills the window below the header on any screen and follows a phone's on-screen keyboard). A page of html sections is FULL WIDTH (set narrow for a column), so the same page runs on a phone and on a wide desktop window: DESIGN IT TO ADAPT, not for one size. Lay it out with flex or grid and relative units, never a fixed pixel width for the page or a panel; reflow at narrow widths with a media query (around 700px: side panels stack under the main area, a toolbar wraps, a row of buttons becomes a column or a menu); keep text readable without zooming (at least 15px) and touch targets at least 36px; handle input with pointer events (pointerdown/move/up) so mouse and touch both work, and do not rely on hover alone to reveal something. A framed document measures its OWN box, so 100vw, 100vh and media queries describe the frame, which is what you want. WRITE A COMPLETE DOCUMENT for anything with its own layout (a game, a canvas animation, a simulation): doctype, <head>, <style>, <body>. A whole document is given its OWN FRAME, so its CSS reset and body rules style only itself and its 100vh measures its own box; a bare fragment is spliced into the page and its styles apply page-wide. A framed document reaches the app only by RELATIVE paths ('data/<name>'), which the page fetches for it; an absolute path (/apps/...) is refused there with \"not allowed\". Anything that runs in a browser page runs here: <canvas> with a requestAnimationFrame loop, keyboard/pointer handlers, physics, collision, audio, SVG, WebGL. So YES: a game, an animation, a simulation, or a custom visualization is buildable, and this is how you build one. Do not tell the user an interactive or graphical app is out of scope; the typed sections are not the limit of what an app can be. This is the DEFAULT for an app a person uses, data apps included: a page designed for its job, reaching its backend through window.app (app.data, app.action, app.records.list/save/remove, app.shared, app.ask, app.onChange for live updates; app.confirm/app.alert/app.prompt for a question or a notice to the person, each a Promise showing gohort's own dialog, never the browser's alert/confirm/prompt), so the record store, refresh, live updates and dialogs come with it and nothing is hand-rolled. Typed sections remain the shortcut for a page that is only a list or an admin form. TO LOAD A DATA SOURCE FROM AN html SECTION'S SCRIPT: app.data('<name>', {param: value}) resolves to its JSON (or a PLAIN RELATIVE fetch, 'fetch('data/<name>').then(r => r.json())'), where <name> is the SLUGIFIED data_sources name (lowercase, hyphens). Never the absolute /apps/<slug>/data/<name>: inside the frame only relative paths are allowed. There is NO client-side 'gohort' object on app pages (the 'from gohort import fetch_url' helper is PYTHON-side, inside the data-source script, not the browser): calling 'gohort.fetch(...)' in html throws "gohort is not defined". If a plain table renders your data, prefer a typed table with source_script over hand-rolling fetch in html. The blob is trusted (owner-authored, owner-served), so it is not sanitized: do not interpolate untrusted data into it. CUSTOMIZING A pipeline SECTION'S CARDS: an html section's inline script is the only way a declarative app reaches the runtime's extension registries. Two rules, and BOTH fail silently rather than erroring. (1) FRAGMENT, always: a whole document is rendered in a frame, and a frame has its OWN window, so anything registered there is invisible to the page. Watch for a stray <body> tag (or a doctype, or <html>) anywhere near the top, which is enough on its own to make the blob count as a whole document and turn a working registration inert. (2) ORDER, for BLOCK RENDERERS specifically: list the html section BEFORE the pipeline section. A pipeline panel COPIES the renderer registry when it mounts, and sections mount in the order you list them, so an html section placed after it registers into a map nothing reads again and every card renders in the default style. Markdown extensions (window.uiRegisterMarkdownExtension) are read at RENDER time instead, so those work from anywhere on the page. Client actions (window.uiRegisterClientAction) are reached by a pipeline section's toolbar button with method "client", and the runtime looks THOSE up at CLICK time, so an html section registering one can sit anywhere on the page: the ordering rule above is block renderers only. WHAT TO REGISTER FOR: a pipeline block's type is the STAGE KIND that produced it (worker, panel, tool, agent, machine, loop, branch, fanout, synthesize), not a name you choose, and its title is the STAGE NAME. So register ONE renderer for the kind and branch on d.title inside it when different stages need different cards.

kind="chat": a live chat panel bound to the app's agent (REQUIRES agent_id on the app). Sessions + streaming reply are wired automatically to the bound agent; the user talks to it right inside the app. Fields: 'list_title', 'empty_text', 'placeholder'. This is how you build a one-app assistant surface (e.g. sessions list + a viewer + a chat that drafts content) instead of sending the user off to a separate /chat URL.

kind="pipeline", the RUN surface: a submit form on top, the run's stages streaming in below it as they finish, and every past run in a sidebar. REQUIRES pipeline_id on the app. Fields: 'fields' (the submit form, array of {name, label, type, placeholder, default, required, rows, options}; DEFAULTS to one required textarea named "topic", which is what the run surface reads as the pipeline's input), 'submit_label' (default "Start"), 'empty_text'. The stage transcript renders as markdown and past runs are batch-deletable. 'toolbar' (array of buttons shown above the transcript once a run is open, each {label, method, url?, title?, variant?, confirm?}), method is one of: "copy" (copy the link to this run; url defaults to "?session={id}", which is the whole Copy Link button), "open" (a new tab), "post" (run one of this app's OWN action scripts, url is "action/<name>?id={id}", and the script gets id plus pipeline_output and pipeline_run for the last finished run), or "client" (url is the NAME of a handler an html section registered with window.uiRegisterClientAction, this is how Export/Print buttons work). The panel also has stream, modal, related and load; all four are REFUSED here and the error says why, because none of them can work against the endpoints a custom app has. 'suggest_script' (name of one of this app's data_sources) puts a Suggest button on the form: the script prints a JSON ARRAY for a popover of choices, or an object with a topic/text/suggestion key to fill the field directly. 'suggest_label' (default "Suggest") and 'suggest_target' (which field it fills; defaults to the first) go with it. When the suggestion needs the MODEL (topics from today's news, questions worth asking), give the PIPELINE a "suggest" recipe instead (pipeline tool, SUGGEST): the section shows its button with no suggest_script, runs it as the calling user, and a typed hint reaches it as {input}. 'meta' (array of {field, label?, style?, variants?, truncate?}) puts extra values under each sidebar row's title, so a run history can be SCANNED for its answer instead of opened one run at a time, style is "text" (a line), "badge" (a small neutral pill) or "pill" (colored per value via variants:{"for":"#3fb950", "against":"#f85149"}). The VALUES come from the pipeline, not from here: the pipeline must promote them with session_meta:["<stage>.<field>"], naming fields a stage declares in its "output" contract. A meta field the pipeline does not promote renders blank, and you are told so at authoring time. A run OUTLIVES the tab that started it: the panel gets a Cancel button while one is going, reopening the page reattaches to a run still in progress, and a run in flight is listed on the dashboard's activity ribbon where it can also be watched or stopped. Nothing to wire: the section sets all of it. Nothing to wire: the endpoints are relative to the app, the transcript persists per completed stage (so closing the tab loses the live view, never the result), and each user of a shared app gets their own run history over the owner's recipe.

EVERY field is a PARAMETER: it arrives in the pipeline's prompts as {field_name}. So a debate form asking for proposition / side_a / side_b lets the stages say "Argue {side_a} on: {proposition}". The RUN'S INPUT (what {input} resolves to and what titles the run in the sidebar), is the field named "input" or "topic", or else the first one. Non-strings come through as text ({rounds} is "3", a toggle is "true"). The interpreter's own tokens are reserved: a field named input, prev, item or iteration is not substituted, because it would redefine the template language. A loop's count is NOT templatable: how many passes is authored in the pipeline, not asked on the form.

=== BUILDING A MULTI-STAGE APP (research, debate, review) ===
This is the composition to reach for when the user asks for "deep research", "a debate", "a panel", "have several agents argue/critique/review X": a job that is several LLM turns with structure between them, not one conversation. Build it in this order, and do not stop at the pipeline: a pipeline with no app is a tool only an agent can call, which is not what the user asked for.

1. AGENTS (create_agent): one per distinct VOICE the run needs, each with a persona that states its stance and what it must not do. A debate wants two opposed advocates plus a judge; a research app often wants none at all (worker stages are cheaper and have no persona to leak).
2. PIPELINE (the pipeline tool), the recipe, as data:
   • deep research: a worker stage that DECOMPOSES the question into sub-questions (declare an Output field holding the list), a fanout stage over that field that searches + reads each one, then a synthesize stage that writes the answer with citations. Add a loop around the fanout when the user wants it to chase gaps.
   • debate: a loop whose Body is one agent stage per debater (each prompt references the other's prior output via {stage:NAME}, which carries the previous ROUND's text on later passes, that is the rebuttal), Count = rounds, Collect "all" so the whole transcript survives, then a final judge stage.
   • ANY stage that must reach the web has to DECLARE its tools (e.g. tools:["web_search","fetch_url"]). A stage that declares none is a pure LLM transform with no access to anything, which is exactly right for synthesis and exactly wrong for research. This is the single most common way a research pipeline comes back fluent and sourceless.
3. APP (this tool): create the app with pipeline_id set to that pipeline and ONE pipeline section. That is the whole app; do not add a form/table alongside it (the panel already has its own submit form and history).
4. VERIFY: run the pipeline ONCE (one narrow question; each run costs real searches and minutes) and read what came back. A run that returns confident prose with no sources means step 3's tools were not declared.

NEVER hand-roll the run surface in an html section. The pipeline section already streams the stages, persists each one as it completes, and lists past runs; a hand-written version has to reimplement SSE parsing, and the obvious shortcut for its history (localStorage), is per-browser and silently loses everything the moment the user opens the app anywhere else, which is precisely the "come back tomorrow and re-read it" promise the app was built for. If a pipeline section looks wrong, fix the section or say what it does; do not replace it with markup. The same rule holds generally: an app's data belongs in its record store or the run store, never in localStorage.

kind="workbench", the THREE-COLUMN document workbench: an item list (left), a rendered document VIEWER of the selected item (center), and a chat bound to the app's agent (right). REQUIRES agent_id. This is the right shape for 'a list of docs/guides/notes, a formatted reader in the middle, and an AI assistant that helps write them': clicking a list item shows it; the chat drafts content; each chat reply has an 'Add to document' button that appends it into the open item, and the viewer re-renders. ONE workbench section IS the whole app (don't add other sections). Fields: 'item_label' (record field for the list label, default title), 'body_field' (the markdown field shown + appended-to in the viewer, default content), 'item_noun' (e.g. 'guide': used in the New button + 'Add to <noun>' label), 'new_fields' (form fields for creating an item; defaults to a single title field), 'list_title', 'empty_title', 'empty_hint', 'empty_icon'.

The document body is MARKDOWN, rendered as a formatted HTML-like document: '## Section' and '### Sub-section' headings, lists, code blocks, etc. The DATA LAYER IS THE APP. The workbench AUTOMATICALLY gives the bound agent an 'add_section(section_title, markdown)' tool that writes a section straight into the OPEN document's record (the store the viewer renders), so 'add a section about hooks' appears in the guide with no button. You do NOT build that tool; it's provided. So a workbench agent should be told to call add_section to commit content, and must NOT be given its OWN storage tools (no file/python/JSON, no custom save): those write to its workspace, never reaching the viewer. (A manual 'Add to document' button on each reply is also available as a fallback.)

A WORKBENCH THE PERSON WRITES WITH THE AGENT ('editable': true): for a document the person drafts and refines themselves, with the agent as co-author (lyrics, an essay, a spec, a letter), not one the agent builds up section by section. The open item is an EDITOR from the start (a new item opens as an empty page), saved with its Save button. What the person highlights in it with the mouse, the way they would to copy it, is what the chat is about: the chat shows the passage over its box with the section's 'selection_actions' beside it, each [{label, prompt}] (e.g. {label: 'Tighten', prompt: 'Tighten this passage without losing its meaning.'}) that sends its prompt about the passage at once. Every message carries the document as it is on screen, unsaved edits included. The agent changes it ONLY by proposing: it gets a 'propose_edit(find, replace, summary)' tool (provided, you do NOT build it), and the person reviews a diff of just that passage and applies it or not. add_section and the 'Add to' button are NOT given to an editable workbench, so its agent's prompt should say to answer with propose_edit, never to write the document itself. Use editable when the person is the writer; leave it off when the agent builds the document.

FILES A RECORD KEEPS ('files_field', e.g. 'takes', with 'files_label', e.g. 'Takes'): for a workbench whose agent MAKES something from the document that the person wants to keep with it, such as each rendered take of a song or the pictures for an article. Each item then lists the files kept on it under the document, where audio and video play in place and pictures show, with Download and Remove. The agent gets a 'keep_file(file, title)' tool (provided, you do NOT build it) that keeps a file from its working folder on the open item, so its prompt should say to call keep_file with a title naming each one ('slower take, darker mix') after making it. Kept files are audio, video, pictures or PDFs. 'document_actions' [{label, prompt}] puts buttons above the document that write their prompt into the chat for the person to send, for what they ask about the whole document again and again (e.g. {label: 'Render', prompt: 'Render this song and keep the take.'}).

A good app = ONE html section (a designed page calling its backend through window.app). A plain list or admin form = a form (modal=true, submit_label) + a table (empty_text, deletable) over the same records. For an assistant app, add agent_id + a chat section. For a 'sessions | viewer | chat' three-panel app, use ONE workbench section.
`

var slugRE = regexp.MustCompile(`[^a-z0-9]+`)

// slugify derives a URL slug from a name: lowercase, non-alphanumerics → single
// hyphen, trimmed. "Reading List!" → "reading-list".
func slugify(name string) string {
	s := slugRE.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-")
	return strings.Trim(s, "-")
}

// appDefTouches is what an app_def call reads or writes, so an app read before
// it was changed, or the long help read twice, can leave the history
// (AgentToolDef.Touches). Apps are keyed "app|<slug>": a get adds what it read,
// a change writes the app. A folder publish writes the app the folder holds.
func appDefTouches(args map[string]any) (string, bool) {
	action := strings.ToLower(strings.TrimSpace(stringArg(args, "action")))
	slug := slugify(firstNonEmptyStr(stringArg(args, "id"), stringArg(args, "slug"), stringArg(args, "name")))
	switch action {
	case "help", "":
		return "app_def|help", false
	case "get":
		if slug == "" {
			return "", false
		}
		return "app|" + slug + "|get:" + strings.TrimSpace(stringArg(args, "script")), false
	case "publish":
		if d := strings.TrimSuffix(strings.Trim(strings.TrimSpace(stringArg(args, "dir")), "/"), ".app"); d != "" {
			slug = slugify(d)
		}
	case "create", "update", "update_section", "add_section", "remove_section", "patch_html", "patch",
		"replace_function", "patch_function", "revert", "undo", "restore", "delete", "add_asset", "remove_asset":
	default:
		return "", false
	}
	if slug == "" {
		return "", false
	}
	return "app|" + slug, true
}

// appChangeDetail says what an app_def call would change, for the owner's
// approval card.
// appChangeOp is what an app_def action does to the app: delete deletes it,
// everything else changes it.
func appChangeOp(action string) ChangeOp {
	return changeOpFor(action == "delete")
}

func appChangeDetail(action string, args map[string]any) string {
	var parts []string
	for _, k := range []string{"function", "section_id", "script", "find", "to", "note"} {
		if v := strings.TrimSpace(stringArg(args, k)); v != "" {
			v = textutil.Clip(v, 80)
			parts = append(parts, k+": "+v)
		}
	}
	verb := map[string]string{
		"update": "Revise the app", "update_section": "Replace a section", "add_section": "Add a section",
		"remove_section": "Remove a section", "patch_html": "Edit part of it", "patch": "Edit part of it",
		"replace_function": "Replace a function", "patch_function": "Replace a function",
		"revert": "Restore an earlier version", "undo": "Restore an earlier version", "restore": "Restore an earlier version",
		"delete": "Delete the app", "add_asset": "Add or replace a file", "remove_asset": "Remove a file",
	}[action]
	if verb == "" {
		verb = action
	}
	if len(parts) == 0 {
		return verb + "."
	}
	return verb + " (" + strings.Join(parts, "; ") + ")."
}

// appAgentLeftoverNote is what an app_def result adds when the app stopped
// using an agent (rebound, or the app deleted) that nothing else uses now:
// a prompt to ask the owner whether to delete it. Never deletes anything.
// "" when the app still uses it, the agent is gone, or something else uses it.
func (t *chatTurn) appAgentLeftoverNote(slug, prevAgent string) string {
	spec, appLives := LoadAppSpec(t.user, slug)
	if appLives && strings.TrimSpace(spec.AgentID) == prevAgent {
		return ""
	}
	a, ok := findAgentByNameOrID(t.udb, t.user, prevAgent)
	if !ok || isSeedID(a.ID) {
		return ""
	}
	if !appLives && strings.EqualFold(strings.TrimSpace(a.OwningApp), slug) {
		return "" // the app's own agent went with it (deleteAppOwned)
	}
	if len(agentUsedBy(t.udb, t.user, a)) > 0 {
		return ""
	}
	name := chFirst(a.Name, a.ID)
	if strings.EqualFold(strings.TrimSpace(a.OwningApp), slug) {
		return fmt.Sprintf("\n\nNOTE: the agent %q was made for this app, and no app, pipeline or machine uses it now. Ask the user whether to delete it (delete_agent, id %s). Do not delete it without asking.", name, a.ID)
	}
	return fmt.Sprintf("\n\nNOTE: the agent %q was this app's agent, and no app, pipeline or machine uses it now. Ask the user whether they still want it (they may use it on its own); delete it (delete_agent, id %s) only if they say so.", name, a.ID)
}
