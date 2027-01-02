# Gohort: Reference

The full feature surface, built-in apps, the app framework for contributors, CLI flags, and project layout.
For the overview and quick start, see the [README](../README.md).

## Features

### Authoring surface
- **Chat-is-authoring**: Builder is the front door. Tell it "make me an agent for X" or "set up a workflow that does Y" and it creates/updates/clones/deletes the right thing. Runtime-enforced exclusivity keeps authoring out of other agents. Authoring, scheduling and run history are owner-only on a turn (`runByOwner`): a built-in agent counts as the person's own only in their own store, never when it answers for somebody else's shared app, and never for an outside visitor. Nor on work someone else started (the non-owner mark: a contact on a channel, a webhook, a person using a shared app), which often runs as the owner's account; introspect's schedules and pending requests follow the same rule (`ownerOnTurn`). The store an app found it in rides on the record (`storeOwner`, set only by `LookupAppAgent`), and a guard test fails on any new way to hand an app an agent. A new session opens on **starting points** (Agent / App / Tool / Pipeline / Fix something) with the normal composer live beside them. Builder is dispatchable from channel/fleet agents, and from any agent granted **Can dispatch Builder** (Security & Access); the same starting points are published to callers as a brief checklist.
- **Five primitives** to compose: **agents** (persona + tool surface), **skills** (conditional prompt addendums with optional vector corpus that self-trains via post-turn closer), **collections** (RAG-attachable document buckets, deployment-wide or per-user), **pipelines** (declarative multi-stage workflows: attach to any agent as a callable tool *or* mount as a page that submits a run, streams its stages, and keeps its history), and **machines** (a set of steps a conversation moves through and stays in).
- **Pipelines**, a saved, ordered stage list with six stage kinds: **worker** (a plain LLM step), **agent** (a dispatch to one of your agents), **fanout** (breadth, runs in parallel across an earlier stage's list and collects the results), **loop** (depth, repeats a body of stages, each pass seeing the last via `{prev}`, bounded by `count` and optionally cut short by an `until` field), **branch** (control flow, reads a declared bool and either ends the pipeline or skips forward), and **tool** (calls one of your tools directly with arguments you write, no model, no tokens; the escape hatch for arithmetic, dedup, normalization, one specific API call). Outputs thread forward via `{input}`/`{prev}`/`{stage:NAME}`/`{stage:NAME.field}`/`{item}`/`{iteration}` templating.
- **Structured stage outputs**: any stage can declare its result shape (`output: [{name, type, desc, required}]`, types `string|number|bool|list|object`). The interpreter appends a field contract to the prompt, asks for JSON, validates it, and exposes each field downstream as `{stage:NAME.field}`, so a later stage can read *one piece* of an earlier result rather than its whole text. A `loop`'s `until` and a `branch`'s `when` both read a declared bool, and `fan_over` can point at a single list field. A stage that misses its declared shape gets one repair retry, then fails at the source rather than leaking an unresolved placeholder three stages downstream.
- **Per-stage model tier**: `model: "worker"` (default) or `"lead"`, the declarative equivalent of the route-stage keys compiled apps register. Put the precision tier on decomposition, synthesis, and judge stages; leave transforms and per-item fetches local. Rejected (not silently ignored) on the kinds it can't apply to.
- Author pipelines from chat via Builder, attach to an agent with `attached_pipelines` (it surfaces as a callable `run_<pipeline>` tool), run it, export/import the recipe as portable JSON, and view/delete from the admin panel. A pipeline can also BE an app: core serves the run surface (`core/pipeline_runs.go`, store a run, stream it over SSE in the shape `PipelinePanel` speaks, list past ones), and an `app_def` `pipeline` section mounts it at `/custom/<slug>/`. The submit form's fields become `{field_name}` in every stage's prompt, so a run takes parameters rather than one question. Only *agent* stages need the agent runtime: core takes that as a dispatch hook and stays ignorant of agents entirely. The recipe is plain data with no identity baked in. Every reference (a `{stage:...}`, a `fan_over`, an `until`, a `skip_to`) is checked when the pipeline is **saved**, so a typo is an authoring error rather than a mid-run failure.
- **Skill conditions**, a skill can apply by case: an if / else if / else list, where the If is the primary condition (when it holds, the skill applies as written), an Else if carries its own condition and instructions, and an Else covers the rest; with no Else, a skill none of whose conditions hold does not apply. A condition is looked up (a yes-or-no question answered by one check with the skill's tools, a one-phase machine, for all of a skill's questions) or decided from the message (it mentions given words or attachments). Settled before the model's first round when the skill's triggers match, or when the agent consults the skill; the agent gets only the case that applies, with what the check found. Built on the skill form in Extensions › Skills or admin (+ Add condition), or by Builder (`conditions`). See `docs/design/skill-conditions.md`.
- **Paste into a collection**, a collection takes text you already have, not just files and web pulls: markdown or plain prose as written, or a JSON object/array, which is flattened to one section per top-level key (or per record of an array) with nested fields as `path: value` lines, so it chunks and retrieves instead of embedding as brace noise. Pasting again under the same title replaces the document. Builder does the same with `collections(action="add_text")`.
- **Hidden + allowlist controls**: agents can be hidden from the fleet's `agents(action="run")` dispatch, or restricted to a specific allowlist of callers. Per-(user, agent) memory + knowledge stores keep tenants isolated.
- **Runtime-defined tools**: Builder authors shell-mode and api-mode tools mid-conversation and they persist immediately to the user's own pool; every other agent's land scoped to that agent's own record. The pending-approval queue gates tools arriving by artifact *import*. Unconfirmed tools carry a **trial** badge and a reaper clock, so tools nobody kept are removed. Multi-stage work is authored as a declarative **pipeline** (above), not a tool.
- **Sandbox-isolated shell tools with a narrow callback**: shell-mode scripts run in a network-isolated `bwrap` sandbox with one capability-gated callback channel back into gohort. The Python shim exposes `gohort.fetch_url` / `gohort.browse_page` / `gohort.log` (default-on for any tool with a `script_body`) and `gohort.fetch_via("<credential>", url)` / `gohort.secret("<credential>")` (explicit declaration required, gated by per-credential allow-list). urllib / requests / curl / wget / socket-dialing are refused at authoring time: the gohort hook is the only network path, and every script-side call uses the same HTTP client, headers, auto-routing, and audit log as the LLM-callable equivalents.
- **Tool groups + classifier-trim**: admin-curated bundles collapse related tools into one expandable catalog entry; the runtime vector-classifier surfaces only the top-K most relevant tools per turn when the catalog gets large.

### LLM infrastructure
- **Multi-provider**: Anthropic, Amazon Bedrock, OpenAI, Google Gemini, Ollama, llama.cpp.
- **Hybrid (worker + lead) with route stages**: `RegisterRouteStage` declares the per-stage default; admins can flip any stage between worker / lead / worker (thinking) from the web UI. `Private:true` stages hard-lock to worker tier regardless of admin setting. A Private turn drops every tool that reaches the network, by action where a tool has them: a grouped tool with local actions stays with its network actions withheld (`privateDrops`, `privateWithheldActions`), so workspace keeps attach, read and write and loses `run` and `view_image`.
- **Granular no-think control**: per-signal toggles for `enable_thinking` kwarg, `thinking_budget_tokens` cap, and `/no_think` placement so operators can tune for whichever combination their model honors.
- **Local-model fair-queueing**: configurable global parallelism caps for Ollama and llama.cpp with round-robin dispatch across caller sessions.
- **Agent loop with framework guardrails**, round-budget awareness (the LLM is told its budget upfront), midpoint and wrap-up nudges, failure-streak pivot when N consecutive rounds all error, action-promise correction for "let me try" Qwen-style stalls, tool-round discipline (no full answer until the final, tool-free step, prevents double replies), and a **repeated-failure loop-guard** that stops any tool re-called with identical args once it errors 3×.
- **Paged, searchable tool output**: a reply capped so one call cannot fill the context hands the agent a way to the rest. `fetch_knowledge_doc` takes an `offset` and a `grep`; anything else that overflows keeps its capture and serves later windows by `output_id`, with `grep` + `context` over the same capture, so reading on, or finding one line in a long log, takes no second command and no workspace file. A grep hit carries the character offset of its line, so following it is one more call. One framework tool, `read_output`, speaks that id for every producer, so a truncated sub-agent report, delegated run or API body is reachable the same way. See `core/paged_output.go`.
- **Releasing a spent result**: compaction decides what leaves the conversation on size and age alone, and cannot know which large result is still being worked from. `release_output` names a capture the agent is finished with: every copy of it in the conversation becomes a one-line note holding the handle, and the capture itself is untouched, so `read_output` on the same id brings any part of it back. Only spilled results are releasable, since a result whose text exists nowhere else would be lost. The agent loop acts on the call by name, the way it acts on `stay_silent`, so it works in every loop the framework runs. Both tools ride along on every agent turn and survive a machine phase's narrowing, since reading a result that already arrived reaches nothing.
- **Per-session diagnostics trail**: every guard that suppresses, discards, retries, or rewrites something on the user's behalf leaves a bounded breadcrumb behind the chat's ⚠ affordance, so "what went wrong" is answerable from the UI. A **tool-churn detector** adds a card when a turn spends its calls without moving (the same tool with identical arguments three times, or one tool dominating a turn alongside errors), and a **Copy** button exports the trail as plain text to hand to whoever is debugging the framework: timestamps, kinds, and framework-authored sentences only.
- **Source hooks**: admin-managed external sources (PubMed, OpenAlex, EDGAR, or any custom API/RAG endpoint, from templates or hand-rolled). Each can be exposed as a per-hook agent tool (`pubmed_search`, ...) that surfaces live in every agent's catalog, and/or auto-queried by topic by apps that gather sources. Auth stored encrypted; paywall hooks transparently add headers to `fetch_url`.
- **API credentials (credential-first, secret never reaches the LLM)**: register an authenticated external API once; the secret is stored encrypted and injected server-side at call time. Types: bearer, custom header, query param, HTTP basic, and OAuth2 (`client_credentials` / `jwt_bearer` / `refresh_token` / `password` grants, with access tokens minted and refreshed automatically). The allow-list is a **Base URL + an add/remove list of Allowed Endpoints** (or a legacy single glob); any request outside it is refused before the secret is attached. A per-credential **skip-TLS-verify** toggle handles self-signed / IP-addressed LAN appliances (firewalls, NAS, switches), where no certificate can validate. Authoring agents (Builder, Chat) scaffold the credential config via `draft_api_credential` / `draft_oauth_credential`: it lands disabled, the admin pastes the secret in the admin UI and enables it; the LLM never sees the key. A universal framework rule forbids any agent from soliciting a key/secret in chat.
- **Remote MCP servers (server-side client)**: admin-registered Model Context Protocol servers reachable over Streamable HTTP. Each server's tools surface as native `<server>.<tool>` agent tools and, optionally, as a reference source in the writer/research source picker. Auth modes: static bearer, SecureAPI OAuth2 (client_credentials / jwt_bearer), and per-user OAuth 2.1 (authorization_code + PKCE + dynamic client registration) for hosted SaaS like Atlassian Cloud. Tokens are stored encrypted; OAuth connections are per-user so results respect each user's own permissions. Callbacks are built on the External URL, else on the request's Host when it is a plain host; with no External URL, an administrator's server is first registered by an administrator, since that registration fixes where every later consent goes.
- **MCP server (inbound)**, the inverse direction: gohort can expose its own agents to an external MCP client (e.g. Claude Desktop) over a JSON-RPC endpoint, authenticated by a bridge key. An external client calls `tools/list` / `tools/call` to dispatch a task to a gohort agent and read back recent results.
- **Connectors (LLM-authored integration types)**: an authoring agent declares a whole new "bridge type" at runtime with no code change, drafted via the `connector` tool and reviewed by an admin in **Admin › Connectors**. One `core.Connector` record + a per-kind handler registry (`RegisterConnectorKind`); create leaves it unapproved and inert, approval materializes the real capability. Four kinds ship: `remote_mcp` (register a remote MCP server, wrapping the server-side MCP client above), `rest_poll` (poll one authenticated URL every N minutes and wake an agent when it changes; goes live on create since it reuses an already-approved credential), `desktop_mcp` (host a local MCP server on the user's own machine via their desktop bridge), and `desktop_command` (run a fixed local command as one tool). Desktop kinds are pushed to the user's daemon over the WebSocket and sit behind three gates: admin approval, a daemon user-consent prompt on install, and the normal per-invocation approval.
- **Vision + multimodal**: image and video attachments go to vision-capable models.

### Web platform
- **Declarative UI framework** (`core/ui`): `FormPanel`, `Table`, `AgentLoopPanel`, `PipelinePanel`, `DisplayPanel`, `ChipPicker`, `Stack`, `RecordView`, `JSONView`, plus per-field affordances like `Presets` (static one-click fills), `ChipsSource` (dynamic chips), `SuggestURL` (per-field AI fill), `TestURL` (connectivity check button), and `Templates` (a "start from template" picker that prefills a create-form from named presets).
- **Channel agents (the Cortex)**: a fleet-capable agent gets a persistent **Cortex** home thread pinned above its ordinary sessions, where its event-monitor wakes and standing-agent reports land as distinct titled cards (producer + fire time) rather than chat bubbles. A pinned **Permissions** page is the agent's permission center: a three-state policy control per delegation target / contact (Always allow - Needs approval - **Blocked**, the last enforced server-side as auto-deny) plus the live approval queue, all on one page. Fleet-management views collapse into a topbar **Manage** menu; the rail stays a clean list of threads.
- **Reserved internal marker**: anything an agent wraps in `<gohort-meta>...</gohort-meta>` is scrubbed from user-facing output (both the saved/exported copy and the client render).
- **Web-based admin**: most operator config (LLM provider/model/key, embeddings, STT, image gen, web search, SMTP, cost rates, routing, worker thinking) lives in the admin web UI with inline test buttons. `--setup` is first-boot bootstrap (TLS, listen addr, admin user).
- **Data-driven tunables**: framework knobs (timeouts, caps, budgets, thresholds across the core) self-register via `RegisterTunable` and read through `TuneInt` / `TuneFloat` / `TuneDuration`; the admin **Tuning** tab generates an editable row per knob, grouped by area, each with revert-to-default.
- **Cost telemetry**, a dedicated **Costs** tab: per-day spend chart with per-tier breakdown (worker in/out, lead in/out, search calls, image calls), inline per-tier rates, and a **cost-by-source** table. Apps plug in record scanners via `RegisterCostRecordScanner` so the chart stays generic; API credentials carry an optional **per-call cost**, and connectors a declared one, that accrues per-source via `RecordExternalCost`, so external API spend shows up next to model spend.
- **Auth + access**: cookie sessions, signup with admin approval, forgot/reset password, per-user app access, **app groups** (bundle apps under one name and assign the group to grant a whole set at once), auto-lockout (the activity log lists a lockout once, when it begins, not each refused attempt; its counters are held to 4096, and when full a typed name is counted only against its address, a new address replaces the oldest counter that has not locked, and no lockout is dropped), Microsoft sign-in (Entra) with its starts bounded (30 a minute from one address; 1000 waiting at once, the oldest let go when full) and a provider error listed only from the browser that started the sign-in, optional shared API key for machine-to-machine. Per-address limits count an IPv6 caller by its /64 and, at four times the limit, by its /56; a full limiter lets its oldest entry go rather than refuse newcomers. The throttles that refuse before a key or token is checked (peer keys, webhooks, operator events) count the address itself, since servers on a cloud host can share a /64.
- **Cross-user sharing**, owners publish resources to other authenticated users without copying them: **Scribe documents** (view or edit, with source-grounded read-only Q&A for readers), **Servitor Systems** (operated in the owner's scoped context), and **persistent tools** (an admin marks a tool shared → it loads for every user's agents). Shared records resolve to the owner's store through one generic `core/sharing` seam, so each user keeps their own sessions + memory, and the owner's linked knowledge is reachable only through the agent.
- **Per-user data isolation**: namespaced sub-stores; admin can reassign or purge an account's data via registered `UserDataHandler`s before deletion.
- **TLS + notifications**: self-signed cert generation or explicit paths; email for signups/approvals/task completion.

### Resilience + ops
- **Tool-result spill + targeted query actions**: any tool result over ~100 KB spills to `<workspace>/.tool_spill/` with a stub showing first/last samples + path; the LLM follows up with `workspace(action="head"/"tail"/"grep"/"read_lines"/"stat")` for the slice it actually needs. Same shape for large PDF/DOCX attachments (`.attachments/`).
- **Workspace files through `core/safefile`**: the server opens, writes and removes a file in a workspace a step at a time from the workspace folder, so a link an agent made there (its shell can) never leads the server out of it. Builder hand-offs, tool script cleanup, saved screenshots, images and videos all go this way, and an imported tool's script file name must be a plain name. The guard `TestWorkspacePathsAreUsedThroughSafefile` checks every function that names a workspace, by any of the ways the code has to. An app folder is read the same way, from the folder itself: its agents, tools, collection seeds and assets at publish, in a draft and in an update, and the copies a measure and a tool's state make; `TestAppFoldersAreReadThroughTheirRoot` checks every app folder function.
- **Reach by who set it up**: a call reaches what the person behind it may. A credential made for one call (a connection's key, or a keyless call scoped to a service's host) carries who made the connection (`madeBy`, `SecureCredential.reachOwner`), so one made by somebody who is not an administrator does not reach the machine gohort runs on; a service's keyless file calls dial the same way (`transport.dialer`). A remote MCP server is dialled through a checked client (`MCPServerConfig.httpClient`): never a cloud metadata address, and a draft's test not this machine unless an administrator drafted it. An OAuth token URL is held to the same places as the credential's address, at save (`credentialHosts`, drafts included) and at the dial (`tokenHTTPClient`, by the owner's reach). Guards: `TestEveryMCPConnectionNamesACheckedClient`.
- **Detached agent runs**: turns survive client disconnect. The HTTP request's context drives only the SSE delivery leg; the agent loop runs against an independent context and tees every frame into a per-run ring buffer. A reconnecting client picks up where it left off via `/api/runs/<id>/stream`. Active runs show a pulsing indicator on their session in the rail, and sessions with live background work (event-monitor watchers or in-flight dispatched agents) lift into an "Active" group at the top of the rail with a count badge.
- **Pipeline framework**, `RunPipelineAsync` / `RestorePipeline` for long-running tasks: session registration, persistent queue (survives restarts), per-app concurrency cap, completion notifications without duplicates.
- **Mid-flight interjections**: queue notes via `/api/inject` while a turn is running; drained at per-step boundaries and folded into the next worker brief.
- **Encrypted credentials**: secrets (API keys, credential secrets, OAuth tokens) are AES-256-GCM encrypted in the kvlite database, whose padlock is kept in `gohort.ini` by default, or tied to the machine with `[database] lock = machine` (see "The database padlock" below); each credential carries a Base URL + add/remove allowed-endpoints allow-list, audit log, rate limits, and an optional per-credential TLS-skip for self-signed / IP-addressed LAN appliances.
- **Maintenance functions**: apps register one-shot repair operations (re-embed, migrate, dedupe); admin UI surfaces them as Run-button rows.

## Configure (web admin)

Sign in to the web dashboard and visit **/admin**. Almost every operational setting lives here:

- LLM routing (per-stage worker / lead / worker-thinking)
- Worker LLM thinking defaults
- Embeddings, STT, image generation, web search, SMTP: each with a **Test connectivity** button
- Costs tab: spend chart, per-tier rates, cost-by-source breakdown
- Tuning tab: framework knobs (timeouts, caps, budgets) with revert-to-default
- Vector index stats
- Oversight: sites agents may send to, package sources, and sites whose certificate a page fetch does not check (public sites are checked; private addresses are not; a switch turns checks off everywhere)
- Maintenance one-shots, scheduled tasks
- User management, default apps, signup policy, lockout

`--setup` is the thin wizard for things the web can't change about itself (TLS, listen address, first admin account, a minimal LLM provider so chat works on first launch).

## Architecture

### App Registration

Apps register themselves in `init()`. The framework discovers CLI and web capabilities from the type:

```go
package myapp

import . "github.com/cmcoffee/gohort/core"

func init() { RegisterApp(new(MyApp)) }

type MyApp struct {
    AppCore
}

func (T MyApp) Name() string         { return "myapp" }
func (T MyApp) Desc() string         { return "Does a thing." }
func (T MyApp) SystemPrompt() string { return "" }
func (T *MyApp) Init() error         { return T.Flags.Parse() }
func (T *MyApp) Main() error         { return nil }
```

Add `WebPath()`, `WebName()`, `WebDesc()`, and `Routes()` to get a web dashboard, discovered from the type.

Then add a blank import so the package is compiled in and its `init()` runs:

```go
// agents.go  (or private.go for the private tree)
import _ "github.com/cmcoffee/gohort/apps/myapp"
```

### Optional Interfaces

Apps gain capabilities by implementing optional interfaces:

| Interface | Methods | Purpose |
|-----------|---------|---------|
| `SimpleWebApp` | `WebPath`, `WebName`, `WebDesc`, `Routes` | Web dashboard with the framework-managed sub-mux (recommended). Register handlers via `T.HandleFunc`. |
| `WebApp` | `WebPath`, `WebName`, `WebDesc`, `RegisterRoutes(mux, prefix)` | Legacy shape: escape hatch for apps that need direct mux control. |
| `WebAppOrder` | `WebOrder() int` | Dashboard sort position |
| `WebAppRestricted` | `WebRestricted(r) bool` | Hide app from unauthorized requests |
| `WebAppAccess` | `WebAccessKey`, `WebAccessCheck` | Expose access flags to other apps |
| `CLIApp` | `CLI()` | Opt-in marker: exposes the app on the CLI menu. Default is web-only. |

### Pipeline Framework

For apps that run long tasks, `AppCore` provides pipeline lifecycle management:

```go
id := T.RunPipelineAsync(PipelineConfig{
    App:        "myapp",
    Label:      question,
    NotifyUser: notify_user,
    LinkPath:   "/myapp/?id=",
    OnRegister: func(id string, cancel context.CancelFunc) { sessions.Register(id, question, cancel) },
    OnEvent:    func(id, status string, done bool) { sessions.UpdateStatus(id, status) },
    OnCleanup:  func(id string) { sessions.ScheduleCleanup(id) },
}, func(ctx context.Context, pc *PipelineCtx) error {
    // business logic
    pc.SetRecordID(result_id)
    return nil
})
```

This handles: session registration, persistent queue (survives restarts), queue slot acquisition, notification on completion (user + admin, no duplicates), and cleanup. Use `RestorePipeline` in your `RegisterQueueHandler` to re-run tasks after server restart.

### Self-Registering Config

Apps contribute their own `--setup` sections:

```go
func init() {
    RegisterSetupSection(SetupSection{
        Name:  "My App Settings",
        Order: 100,
        Build: func(db Database) *Options {
            // build interactive menu
        },
        Save: func(db Database) {
            // persist values
        },
    })
}
```

### Hybrid LLM

Two tiers with transparent fallback:

| Role | Used For |
|------|----------|
| **Worker** | Bulk token work, summaries, answers, quality gates |
| **Precision** | High-stakes decisions, final analysis |

Route stages self-register via `RegisterRouteStage`. Each stage can be independently assigned to worker or precision tier via `--setup` (or the admin web UI) without code changes.

For models without native tool support, turn off **Native tool calling** on the model in **Admin → Models**. The agent loop falls back to prompt-based tool calling.

## Built-in Apps

| App | Purpose |
|-----|---------|
| `admin` | Administrator panel: user management, app permissions, **app groups** (bundle apps and assign a group to grant many at once), secure-API credentials, remote MCP servers (incl. per-user OAuth connect), **connectors** (LLM-drafted integration types: remote/desktop MCP servers, poll-and-wake feeds, local commands; approve/unapprove/delete), pending-tool approval + **share-to-all-users** toggle on approved persistent tools, skills curation, tool groups, pipeline view/delete (across all users), **all service config** (LLM, embeddings, STT, image gen, search, SMTP, network, cost rates), maintenance one-shots, scheduled tasks |
| `orchestrate` | Agency: central agent fleet runner. Chat with seed agents (Chat, Builder, Research, Code Reviewer, ...) or user-authored ones; per-(user, agent) memory across four layers (always-in-prompt facts, vector-grown reference memory, semantic knowledge, and a **graph layer** of entities + relationships via `link_entities` / `recall_about`), plus a per-agent **key-value store** of exact entries in named lists that its chats and scheduled tasks share (`kv_store` tool; docs/design/kv-store.md); plan-driven multi-step authoring; sub-agent dispatch with per-caller allowlists; attachable pipelines surfaced as callable tools; SSE streaming + interjections. App agents (Scribe's Guide Author, Servitor's investigator) are their app's: not listed here, not deletable, and set up in the app through its chat's **Agent settings** (budgets, reasoning, **Reset to default**), which `AppChat` serves along with orchestrate's chat endpoints |
| `agents` | Dashboard per-agent surface: agents an admin publishes from Agency ("Publish App to Dashboard") get individual `/agents/<slug>/` URLs. Streamlined chat-first; permission-gated (a granted user gets a chat surface scoped to that one agent, with their own per-(user, agent) sessions + data). Not management: config lives in admin-only Agency |
| `knowledge` | Document Collections: shared / per-user RAG buckets agents attach to. Upload PDFs/DOCX/text; autofill from web with optional LLM judge; FilterRules-driven scope ([guide](knowledge.md)) |
| `bridges` | Messaging transport, connect a messaging service (iMessage, Telegram, ...) to a channel agent: inbound routes to the bound agent, its replies route back out. Wake-rule gatekeeper (a deployment-wide master ruleset set in admin, merged with per-channel rules, evaluated by a cheap worker-LLM call before an inbound wakes the agent, with a turn-taking bypass for follow-ups), per-conversation curation, auto-reply policy, outbound de-markdown at the single send chokepoint, and per-service key management. Pure transport: the agent is an `orchestrate` channel agent; the macOS iMessage relay runs in `gohort-desktop`. |
| `servitor` | SSH-based system investigator with plan-driven flow (set_plan / execute / revise / gap-detect / skip-and-revisit), persistent technique recording, mapping runs saved as sessions, exportable knowledge brief (`.md`, secrets redacted), private-only routing, xterm terminal pane. Also does **git-repository Q&A** (ask questions about a checked-out repo). **Systems are shareable**: an owner publishes an appliance/repo to all users, who operate it in the owner's scoped context while keeping their own chat sessions. Findings can be **pushed into a Guide**: conversationally (the `push_to_guide` agent tool) or via a per-reply **↗ Guide** button that lists only guides which already have this appliance/repo as a source; the Guide Author then incorporates it coherently. All through the generic `core` document-target registry (the write-side mirror of reference sources), so servitor never imports guides |
| `codewriter` | Script/query co-author with saved snippets, reusable values, and saved context blocks |
| `anvil` | Coding assistant on a project: a new repository, one of your apps as its files, a repository brought as a git bundle (where an administrator allows it), or, for administrators, a repository checked out for the user or a directory on the host edited in place. It reads before it edits, runs the project's check before it finishes, and every edit can be reverted. It commits as the user and never pushes; **Publish** pushes elsewhere, and the changes download as a patch or the repository as a bundle. An app project previews the user's working copy, installs through the app's checks, and shows the app's history with a way back to any version. An app the user maintains opens too, as its owner's, without what the app owns and without the owner's history: an install takes only what a maintainer may change and refuses, naming it, a change to its scripts, page code, assets, settings or what it owns. Design: `docs/design/anvil-development.md` |
| `scribe` | The writing app: living multi-section **guides**, co-authored with an AI Guide Author. A guide renders as a formatted document with an optional generated header image (a table of contents once it has three sections), edited a section at a time (edit/move/delete), as one markdown page (Edit all; each `##` heading is a section), or by the co-author. Shared: revision history, PDF / HTML / Markdown export, publish-out, knowledge collections + cross-app Sources, freshness audit, the Curator, and per-user house-style rules. A guide can teach: a ```` ```quiz ```` block is a check-yourself question (choices in the guide and its HTML export, a plain question and answer on a wiki or in a PDF), there is a Training course template, and the co-author and Curator keep a section's checks in step when they change it. The old `/guides` and `/techwriter` paths redirect here |
| `hello` | Minimal scaffold app: canonical reference for authoring a new app with the declarative `core/ui` framework |
| `mcpserver` | MCP server (inbound): exposes gohort agents to an external MCP client (e.g. Claude Desktop) over a bridge-key-authenticated JSON-RPC endpoint: `tools/list` advertises agent dispatch + recent-results, `tools/call` runs a gohort agent and returns its reply |
| `customapps` | Generic host for data-driven apps: a page composed from `core/ui` primitives is stored as JSON (`AppSpec`) and served via `RenderPageJSON`, backed by a per-app record store with generic CRUD. Builder authors these with `app_def`: declarative sections (form, table, display, chart, actions, chat, workbench, **pipeline**, or a raw HTML canvas), sandboxed data-source / action scripts, scheduled self-updating actions, and per-user sharing with signed-in people and teams (every opener is someone the deployment knows; the anonymous link was removed). A `pipeline` section proxies to core's run surface, so an app can submit a run, stream its stages, and keep its history |
| `extensions` | A user's outward reach: their own API credentials, connected accounts (per-user OAuth/MCP), authored tools, **skills** (incl. their if / else if / else conditions), and the global-tool catalog they opt into. The user-namespace counterpart to admin's global management; everything here is scoped to the calling user. Mounted at `/extensions` |
| `publish` | Where finished documents go: the deployment's destinations (Confluence, webhook, agent destinations, set up by an administrator in the Publishing app's settings) and each person's own **publishing targets** (Extensions > Publishing targets: one of their API or MCP integrations, or an agent, with an instruction). Any document surface publishes through `core/docs`; a document's table of contents and links to its own sections are rebuilt for each destination, and a running publish reports its steps. See `docs/design/publishing.md` |
| `filestore` | Folders on this server an agent can search, as a named store with retention ([guide](file-stores.md)) |
| `monitor` | Live view of what is happening across the deployment: runs, agents, schedules, in one hub tab. Everyone's running work is listed, with a You badge on your own; what someone else's is working on (what they asked, a command's output) is masked. The live pill and the dashboard's Running now show it the same way (`core.LiveFor`), and open a row the same way too: over the page, in the panel, with a Go to button on to what is doing the work (`/api/live` carries it as `goto`) |
| `account` | Identity + preferences: password, timezone, and the inbound personal-access tokens an external MCP client uses to reach THIS user's agents. `extensions` is the outbound side |
| `openai_api` | OpenAI-compatible chat endpoint: lets an external client drive a model or a gohort agent over the API shape it already speaks |

## Companion clients

| Client | Purpose |
|--------|---------|
| `gohort-desktop` | Native desktop host (Wails), shipped as **two apps**: **Gohort.app**, the viewer window (reverse-proxies the gohort web UI; no special permissions), and **Gohort-Bridge.app**, an always-on menu-bar daemon that owns the host's OS permissions and exposes local capabilities (filesystem read/write, screenshot, contacts) plus, on macOS, the iMessage relay that feeds the **Bridges** transport app, all dispatched from the gohort server over a per-user WebSocket. One unified API key authenticates both the tool bridge and `/bridges/api/*`. Per-invocation approval (auto-approve toggle), read/write folder consent, MCP host, and a **declared-command host**. The daemon's tool surface is expandable at runtime: the server can push a capability install (a `desktop_mcp` or `desktop_command` connector, once admin-approved and user-consented) and it lands as a new local tool, persisted, without reshipping the app. See `gohort-desktop/README.md`. |

## CLI Flags

Top-level flags (work before or after a subcommand, kitebroker-style):

| Flag | Description |
|------|-------------|
| `--setup` | Run configuration wizard |
| `--config <path>` | Override the INI lookup (default: `<binary-dir>/gohort.ini`) |
| `--debug` / `--trace` / `--snoop` / `--serial` | Diagnostic modifiers |
| `--version` | Show version |

### The database padlock

The database's encrypted values (API keys, credential secrets, OAuth tokens)
are under a padlock chosen by `[database] lock` in `gohort.ini`:

- `lock = portable` (default): random bytes kept in `gohort.ini` under
  `[do_not_modify] db_locker`, saved and read back from the file before use.
  The data directory opens anywhere alongside that ini: move and back them up
  together.
- `lock = machine` (opt-in): the operating system's install ID
  (`/etc/machine-id` on Linux and WSL2, `IOPlatformUUID` on macOS,
  `MachineGuid` on Windows), hashed for gohort and never stored. The
  database opens only on this machine. To move it: set `portable`, start once
  on the old machine, move the data directory with its ini, set it back.
  With no usable machine ID, gohort says so and stays portable.

Switching re-wraps the database key in place on the next start (the values
are encrypted under a random key the padlock only wraps, so nothing is
re-encrypted and no copy is made).
A database no padlock on this machine opens is copied aside first, to
`<file>.before-reset-<date>-<time>`, then has everything stored encrypted in
it cleared, with a notice. That is the secrets (API keys, credential secrets,
OAuth tokens) and also whole records saved encrypted: Servitor systems, Anvil
projects, peers and run details. Everything else is kept. The copy opens again
with the padlock that was lost: to get it all back, put that padlock back (the
`gohort.ini` line, or the original machine) and the copy in the file's place.

The `serve` subcommand starts the web dashboard and has its own flags:

| Flag | Description |
|------|-------------|
| `gohort serve [addr]` | Start the dashboard on the given address (default `:8080`) |
| `--max_concurrent <n>` | Max simultaneous tasks (default: 1) |
| `--tls` | Enable TLS with auto-generated self-signed certificate |
| `--tls_cert <path>` | Path to TLS certificate file (PEM) |
| `--tls_key <path>` | Path to TLS private key file (PEM) |

### Amazon Bedrock with SSO

A Bedrock tier signed in through AWS SSO gets its credentials from the AWS
CLI (`aws configure export-credentials`), which renews them for as long as
the SSO session lasts. When the session ends, only a person can sign in
again. Set `GOHORT_AWS_AUTH_REFRESH` in gohort's environment to the command
that does it, and gohort runs it when a call finds the sign-in expired, then
carries on:

```sh
export GOHORT_AWS_AUTH_REFRESH="aws sso login --profile work"
```

The call waits for the sign-in, for up to five minutes. One sign-in runs at a
time, and one that fails or is left unfinished is not started again for five
minutes. What the command prints goes to the log, so on a machine with no
browser `aws sso login --no-browser --profile work` leaves the address and
code to open elsewhere there. Profiles in the `[sso-session]` format renew
quietly until the session ends, so the sign-in is needed far less often.

## Adding Private Apps

Create a `private/` directory (gitignored) and a `private.go` file:

```go
package main

import (
    _ "github.com/cmcoffee/gohort/private/myapp"
)
```

Private apps use the same registration pattern. The framework discovers them at startup alongside the built-in apps.

## Project Structure

```
gohort/
├── gohort.go            # Entry point, CLI flags, global state
├── agents.go            # App registration (blank imports)
├── tools.go             # Tool registration (blank imports)
├── config.go            # Configuration wizard
├── menu.go              # CLI menu system
├── core/                # Framework core
│   ├── common.go            # Shared helpers: flags, error table, trace switch, counters
│   ├── agent_loop.go        # Agent loop with native + prompt-based tools
│   ├── registry.go          # Registration: apps, tools, setup sections, route stages
│   ├── webapp.go            # Web framework, dashboard, live sessions, task queue
│   ├── auth.go              # Authentication, sessions, signup, lockout, password reset
│   ├── notify.go            # Email notifications (user, admin, service name)
│   ├── tlsconf/             # TLS support with self-signed cert generation
│   ├── pipeline.go          # Pipeline lifecycle (RunPipelineAsync, RestorePipeline)
│   ├── pqueue.go            # Persistent queue for server-restart survival
│   ├── llm.go               # LLM abstraction and provider config
│   ├── llm_anthropic.go     # Anthropic provider
│   ├── llm_openai.go        # OpenAI + Ollama providers
│   ├── llm_gemini.go        # Gemini provider
│   ├── llm_bedrock.go       # Amazon Bedrock provider
│   ├── netgate/             # IP-based access control
│   ├── search.go            # Search cache and source classification
│   ├── media/               # Markdown to PDF rendering, PDF / DOCX text extraction, image metadata
│   ├── sse/                 # Server-Sent Events helpers
│   ├── ollama/              # Fair-queueing scheduler for local Ollama calls
│   ├── userdata.go          # Per-user data namespacing + admin reassign/purge registry
│   ├── skills.go            # Skill records + classifier (triggers + embedding similarity) + activation injection
│   ├── factstore.go         # Flat per-namespace memory primitive (text + semantic dedup at save, plus supersession: a changed fact replaces the stale one)
│   ├── graphstore.go        # Graph memory primitive — entities + typed relationships per namespace (link_entities / recall_about), with a query-time graph→vector bridge
│   ├── tunables.go          # Data-driven tunables registry (RegisterTunable + TuneInt/TuneFloat/TuneDuration) backing the admin Tuning tab
│   ├── costledger/          # Per-source external-cost ledger (RecordExternalCost) for source-hook / API-credential per-call costs
│   ├── vector_store.go      # Embedded-chunk index, source-prefixed search, ingestion helpers
│   ├── embeddings.go        # Embedding provider config + API
│   ├── toolgroups/          # Admin-curated tool bundles (collapse related tools to one catalog entry)
│   ├── secure_api.go        # Encrypted credential store (bearer/header/query/basic/oauth2), Base URL + endpoints allow-list, agent-draftable drafts, per-credential TLS-skip, auto-generated fetch_url_<credential> tools
│   ├── connector.go         # Connector: LLM-authored "bridge type" (RegisterConnectorKind registry + draft→approve lifecycle); kinds in connector_{mcp,restpoll,desktop,command}.go
│   ├── editor/              # Shared editor primitives (clipboard, resize, import, diff widget)
│   ├── ui/                  # Declarative UI framework — FormPanel, AgentLoopPanel, PipelinePanel, ChipPicker, etc.
│   └── webui/               # Shared web UI theme + embedded Orbitron wordmark font
├── apps/                # Built-in apps
│   ├── admin/               # Administrator panel — users, settings, credentials, pending tools, skills, tool groups, all service config
│   ├── agents/              # Dashboard per-agent surface — one URL per published agent
│   ├── bridges/             # Messaging transport — services (iMessage/Telegram/...) → channel agents (Mac relay lives in gohort-desktop)
│   ├── codewriter/          # Script/query co-author with snippets, values, saved contexts
│   ├── customapps/          # Generic host for data-driven apps (AppSpec = stored ui page + record store), authored by app_def
│   ├── hello/               # Minimal scaffold app — canonical core/ui reference
│   ├── knowledge/           # Document Collections — RAG buckets agents attach to (upload, autofill, filter rules)
│   ├── mcpserver/           # MCP server (inbound) — expose gohort agents to an external MCP client (e.g. Claude Desktop)
│   ├── orchestrate/         # Agency — agent fleet runner, plan-driven authoring, memory + knowledge per (user, agent), skill activation, sub-agent dispatch
│   ├── scribe/              # Writing app: living guides with an AI co-author
│   └── servitor/            # SSH-based system investigator with plan-driven flow + xterm terminal pane
└── tools/               # Chat tools (built-in, registered via init)
    ├── attach/              # attach_file: send workspace files to user
    ├── browser/             # browse_page, screenshot_page (headless browser)
    ├── calculate/           # calculate: arithmetic
    ├── datemath/            # date_math: diff/add operations
    ├── email/               # send_email
    ├── export/              # export: structured data to PDF / Word / Excel / PowerPoint
    ├── files/               # local: sandboxed read/write/run + file metadata
    ├── findtools/           # find_tools: classifier-based catalog lookup
    ├── imagefetch/          # fetch_image, find_image, generate_image
    ├── keepgoing/           # keep_going: agent-loop continuation
    ├── localexec/           # run_local: sandboxed shell exec
    ├── orchestrator/        # delegate: hand off multi-step work
    ├── parsexml/            # parse_xml
    ├── readoutput/          # read_output: paged, searchable view of a capped result
    ├── silent/              # stay_silent: suppress reply this turn
    ├── status/              # send_status: progress notes mid-turn
    ├── systemhook/          # convert_file: run a System Hooks job on a workspace file
    ├── temptool/            # tool_def: runtime-defined shell + api tools
    ├── timezone/            # get_local_time, time_in_zone
    ├── transcribe/          # transcribe_audio: STT via configured Whisper endpoint
    ├── video/, videodl/, videofind/   # video attach + yt-dlp wrappers
    ├── websearch/           # web_search, fetch_url + article extraction
    └── workspace/           # workspace state primitives — create/use/ls/cat/write/run + head/tail/grep/read_lines/stat query actions for spilled / large files
gohort-desktop/         # Native macOS host (Wails) — separate module, see its README
```
