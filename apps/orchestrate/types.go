package orchestrate

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
)

// AgentRecord is the single first-class concept — the persona AND the
// named workspace rolled into one. Previously this was Template (the
// recipe) + Instance (a named bake of a template). Collapsed because
// instances were always 1:1 with the conversation the user wanted to
// have; per-session isolation already exists at the chat layer, so
// the extra indirection wasn't earning its keep.
//
// To get the "shareable recipe" pattern back, Clone copies an agent's
// persona into a new agent with fresh ID + empty session history.
//
// Owner scopes agents to a user. Built-in starter agents use a
// sentinel owner ("system") and are read-only — users clone them to
// customize.
//
// Named AgentRecord (not Agent) because core.Agent is the dot-imported
// interface used for CLI-tier agents and the names would collide.
// GuardrailException is one named carve-out a rule can be linked to — a PERSON
// or a CONDITION, in one list because a rule wants them in one picker.
//
// Kind decides who settles it. A "person" is checked by the framework against
// the requester this process established (an authenticated account, or a handle
// the bridge verified), so the rule is dropped before the warden is even
// called. A "condition" is prose the warden reads on an "Except:" line under
// the rule. Nothing else differs: same list, same linking, same names.
//
// Text is the payload for both: the condition's wording, or the person's
// identity (an account name, phone, email or chat-id). Name is only a handle
// for linking — it never reaches the warden, so renaming cannot change a
// judgment.
//
// There is no per-exception on/off. Switching one off globally would silence it
// on every rule at once, which is almost never what someone means; the switch
// lives on the LINK, so a rule can drop a carve-out without disturbing the
// other rules that share it.
type GuardrailException struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

type AgentRecord struct {
	ID          string `json:"id"`
	Owner       string `json:"owner"`
	// storeOwner is the person whose store this record was found in, when an
	// app looks it up for whoever is using it (LookupAppAgent). Never stored.
	// A built-in agent says only "system", so this is what tells a person's
	// own from one bound to somebody else's shared app (runByOwner).
	storeOwner  string
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Category is the owner's label for a group of related top-level agents
	// ("Markets", "Shopping", "Gaming"): the picker lists them together under
	// it. Matched without regard to case or spacing (agent_category.go).
	// Display only today; it is the unit a delegation catalog would collapse
	// to.
	Category string `json:"category,omitempty"`

	// Mode selects how the agent is presented. Empty / "chat" (default) =
	// session-based chat — the standard Agency surface with a session list.
	// "orchestrator" = a single ongoing-thread console (the Operator): one
	// continuous conversation plus the controller nav (Chat / Enabled agents
	// / Authorizations). A general per-agent property; any controller-style
	// agent can opt in. Differentiates an ongoing-conversation orchestrator
	// from the session-based chat agents.
	Mode string `json:"mode,omitempty"`

	// Cortex, when true, gives the agent a persistent "home thread" — its
	// mind: a single ongoing conversation it resumes alongside (not instead
	// of) its normal sessions, where event-monitor wakes and standing-agent
	// reports land, with ongoing-thread compaction (running summary + recent
	// tail) applied to keep it bounded. Cortex agents also get the management
	// sidebar (the pinned hero row + Permissions / Enabled agents / Event
	// monitors box). A Cortex agent CAN be published (each public visitor gets
	// their own per-(user, agent) Cortex thread) — the only publish gate is
	// Fleet (publiclyExposable = Exposed && !Fleet); Cortex is not checked.
	// Independent of Fleet — an agent can have a Cortex without delegation
	// tools, or vice versa.
	// This is the generalized form of what used to be Mode == "orchestrator".
	//
	// The JSON/storage key stays "channel" (legacy) so existing agent records
	// keep working without a migration; the concept and all code is Cortex.
	// The word "Channel" is now reserved for messaging surfaces attached to
	// an agent (see docs/design/channels-and-agents.md).
	Cortex bool `json:"channel,omitempty"`

	// Fleet, when true, attaches the fleet-management toolset to the agent:
	// delegate, create/list/run/pause/delete standing agents, the run
	// ledger, event-monitor management, and history recall. Independent of
	// Channel. Unlike the old orchestrator Mode, Fleet does NOT impose a
	// "controller, not a doer" restriction (that was only prompt wording) —
	// it just grants the tools; the agent still does work directly.
	Fleet bool `json:"fleet,omitempty"`

	// AllowBuilderDispatch grants this agent the ability to dispatch
	// Builder — agents(action="run", agent="builder") — which is
	// otherwise reserved to Fleet controllers (see the gate in
	// agentsRunAction). It is a CARVE-OUT, not an allowlist entry: the
	// Dispatch target list picker stays a list of the user's own agents,
	// and this flag works under any dispatch policy, the same way
	// sub-agent ownership does.
	//
	// The reservation it lifts exists because authoring wants a human in
	// the loop — the intake conversation, ask_user pauses, draft review.
	// Turning this on trades that for reach; the backstop is unchanged,
	// since anything Builder creates on a dispatch still lands
	// PendingApproval rather than going live.
	//
	// Grants VISIBILITY as well as permission. Builder is filtered out of
	// the fleet catalog, agents(list), and agents(get) for everyone else,
	// and an agent that may call a target it cannot see will never think
	// to call it — so every one of those filters consults this flag too.
	//
	// Does NOT override dispatch policy "Allow none", which stays
	// absolute (a user who disabled delegation disabled it, full stop).
	AllowBuilderDispatch bool `json:"allow_builder_dispatch,omitempty"`

	// Author is RETIRED (v0.7.145): it granted any agent the authoring catalog.
	// Read only by migrateRetiredAuthorFlag, which turns it into
	// AllowBuilderDispatch and clears it; agentCanAuthor no longer consults it.
	Author bool `json:"author,omitempty"`

	// RecallHints, when true, injects a per-turn "you already have relevant
	// material" nudge: a cheap semantic search over the agent's knowledge
	// corpus against the user message, surfacing above-threshold hits as SCORED
	// POINTERS (title + relevance) next to the message — not the bodies. The
	// agent pulls a body with knowledge_search only if a hint fits, closing the
	// "didn't know to look" gap without the context bloat (and injection risk)
	// of auto-injecting chunks every turn. Off by default; thresholds/count are
	// deployment tunables (TunableRecallHint*). Best for agents with a real
	// corpus (attached collections / uploaded docs).
	RecallHints bool `json:"recall_hints,omitempty"`

	// TagName, when true, prefixes this agent's OUTBOUND messages on a
	// messaging channel/bridge with its own name — "[Assistant] ..." — so the
	// recipient can tell the agent's texts apart from the owner's own messages
	// in the same thread. Per-agent because the tag IS the agent's identity: one
	// agent may sign its messages while another shouldn't. Off by default (it
	// changes what recipients see). Applied at the transport's outbound
	// chokepoint from the name the runner stamps on the reply.
	TagName bool `json:"tag_name,omitempty"`

	// Voice is the speech voice this agent talks in, when it answers a voice
	// note and when its replies are read aloud in the web chat. Empty uses the
	// deployment's voice (Admin > Services > Speech). A name the speech
	// server refuses falls back to the deployment's voice (media.SpeakIn).
	Voice string `json:"voice,omitempty"`

	// Triggers are word/glob patterns (same shape as a skill's
	// Triggers) matched against the user message each turn. When one
	// matches, the framework injects a per-turn HINT next to the message —
	// "this turn is <agent>'s domain, dispatch FIRST" — far more salient
	// than the static Available-agents block (which the model reads but
	// often doesn't act on for domains it has priors in). A SOFT nudge: the
	// model still decides. Empty = no per-turn hint (the agent is still in
	// the catalog, just no trigger nudge). Author specific patterns
	// ("penal code", "PC ", "felony") — loose ones over-fire and train the
	// model to ignore the hint.
	Triggers []string `json:"triggers,omitempty"`

	// OrchestratorPrompt drives the thinking LLM that talks to the user,
	// decomposes work into plan steps, AND briefs the worker per step
	// (via the worker_brief field on each plan_set step). The agent has
	// no separate worker-side persona anymore — the orchestrator owns
	// worker behavior on a per-step basis, with rules + memory layered
	// in by the framework.
	OrchestratorPrompt string `json:"orchestrator_prompt"`

	// Machine names the MachineDef (core, docs/design/agent-machines.md) that
	// drives this agent's turns: a session-resident phase machine that
	// decomposes once, routes once, and then sits in a resident phase
	// instead of re-deciding its whole approach every turn.
	//
	// It DEMOTES the persona rather than replacing it. OrchestratorPrompt
	// still supplies identity, voice, and standing rules; the machine
	// supplies procedure, layered on top per phase. The agent is still
	// who it is in every phase — what changes is what it's currently
	// doing and what it can reach while doing it.
	//
	// Empty (the default, and every existing record) is today's behavior
	// exactly: one prompt, one catalog, no phase state. The machine path
	// short-circuits before it costs anything.
	Machine string `json:"machine,omitempty"`

	// Bulletins names the boards this agent follows (bulletins.go): the
	// latest post of each rides on every turn it takes, so a daily briefing
	// or a message of the day is known without the agent fetching it. A
	// board set to reach every agent needs no entry here.
	Bulletins []string `json:"bulletins,omitempty"`

	// PlanGuidance is appended to the orchestrator's system prompt and
	// nudges decomposition style — "prefer 2-4 steps", "always start by
	// restating the goal", etc. Optional.
	PlanGuidance string `json:"plan_guidance,omitempty"`

	// Rules is a newline-separated list of explicit operating-policy
	// constraints the user has authored ("always cite a URL", "never
	// quote prices from training, fetch live"). Prepended at the very
	// top of BOTH orchestrator and worker system prompts — above
	// memory and above the persona — so they're the strongest signal
	// in the prompt order. Distinct from PlanGuidance (decomposition
	// style, orchestrator-only) and from auto-consolidated memory
	// (descriptive observations, not prescriptive policy).
	Rules string `json:"rules,omitempty"`

	// AllowedTools is the explicit allowlist of worker tool names this
	// agent may call. Empty/nil = the agent gets the default pool (every
	// non-blocked tool with Read or Network capability). Non-empty =
	// strict allowlist; only the named tools are exposed to the worker.
	//
	// The available pool is computed from the chat tool registry minus
	// BlockedTools, filtered by cap. See availableWorkerToolOptions().
	AllowedTools []string `json:"allowed_tools,omitempty"`

	// ToolsSettledAt is when this agent stopped taking new tools on its own.
	// Set, it loads only the custom tools that had joined its owner's tools
	// before then (PersistentTempTool.Since), unless one is ticked on it or
	// scoped to it: an approved tool, a shell one included, no longer reaches
	// it just by existing. Zero is how it has always been, every approved
	// tool. Stamped on a new agent; an existing one is settled from its
	// access page (new_tools_join).
	ToolsSettledAt time.Time `json:"tools_settled_at,omitempty"`

	// AddedTools names the shared custom tools given to a settled agent that
	// joined after it settled: by the Tools modal, by a tool's agent pills,
	// or by Builder making a tool for it (giveToolToAgent). Read only while
	// the agent is settled and has no tool list of its own; a list names its
	// tools itself.
	AddedTools []string `json:"added_tools,omitempty"`

	// AutoApproveTools is the allow-list of tool names this agent may call on an
	// UNATTENDED run (a standing/scheduled fire) without a human to click the
	// approval card. A high-consequence (NeedsConfirm) tool NOT in this list is
	// refused on an autonomous fire and queued as an "autonomous_tool"
	// authorization; approving it (the Authorizations pane) adds the tool here so
	// future fires run it. This is what makes a scheduled agent actually able to
	// use its credential-backed tools, without silently auto-approving everything
	// the way the recurring path used to.
	AutoApproveTools []string `json:"auto_approve_tools,omitempty"`

	// NoUnattendedTools is the other direction, and the one an owner actually
	// reaches for: tools this agent may use in chat but NOT on a run with
	// nobody watching who could stop it.
	//
	// It exists because the rule above it defaults to allow. When a policy
	// permits almost everything, what is worth writing down is the exception,
	// and the exception people have is "not unless somebody is there". Until
	// this field the only way to express it was Require-confirm on the
	// CREDENTIAL: wrong scope (it binds every agent and every user of that
	// credential at once) and unavailable at all to a tool that dispatches
	// through no credential, which is most of what is worth worrying about.
	//
	// Refused outright rather than queued. The owner is not being asked; they
	// already answered. And it inherits DOWN the OwnedBy chain, unlike
	// AutoApproveTools which inherits up: trust delegates to a sub-agent, a
	// restriction has to follow it, or building one is how the restriction gets
	// laundered. See autonomousNoUnattendedSet.
	NoUnattendedTools []string `json:"no_unattended_tools,omitempty"`

	// DisabledPersistentTools is an explicit DENY-LIST of admin-
	// approved persistent temp-tool names this agent should NOT see.
	// Persistent temp tools flow into every agent's catalog by default
	// — the approval gate is already deployment-wide trust, so per-
	// agent allow-listing on top of that is double-gating. Agents
	// that want a tighter focus name specific persistent tools here
	// to suppress them. Distinct from AllowedTools (which gates the
	// REGISTERED chat-tool pool, not persistent temp tools).
	//
	// Empty / nil = include every approved persistent tool. Names
	// not currently in the persistent pool are ignored silently — a
	// stale entry in the deny list is harmless.
	DisabledPersistentTools []string `json:"disabled_persistent_tools,omitempty"`

	// MaxPlanSteps caps the number of steps the orchestrator may
	// commit to in one turn. Zero = use defaultMaxPlanSteps. The
	// orchestrator sees this cap embedded in its system prompt + the
	// plan_set tool description; the runner also clips the returned
	// list defensively in case the LLM ignores the budget.
	//
	// MaxWorkerRounds caps the agent-loop iterations for each step.
	// Zero = use defaultMaxWorkerRounds. Each round is one LLM call
	// plus any tool execution; raise this for "deep research" style
	// agents that need to chain many tool calls per step, lower it
	// for snappy lookup agents.
	MaxPlanSteps    int `json:"max_plan_steps,omitempty"`
	MaxWorkerRounds int `json:"max_worker_rounds,omitempty"`

	// ThinkBudget overrides the thinking_budget_tokens for this agent's LLM
	// calls (orchestrator + worker rounds). Zero = inherit the resolution
	// chain (per-route budget, else the deployment default of 4096). The
	// admin-configured global budget is a hard CEILING: setting this ABOVE it
	// has no effect (the call is clamped down), so this can only LOWER an
	// agent's budget for snappier turns. Only meaningful when thinking is on.
	// Applied by passing it into AgentLoopConfig.ThinkBudget at each run path.
	ThinkBudget int `json:"think_budget,omitempty"`

	// Effort is the provider-neutral reasoning level for this agent's calls:
	// "off", "low", "medium", "high", "xhigh" or "max"; "" = the tier's admin default. The
	// everyday control: each provider maps it to its own dial (Claude effort
	// or a budget table, OpenAI reasoning_effort, a llama.cpp / Gemini budget).
	// ThinkBudget, when set, is the advanced override and wins. Applied by
	// passing it into AgentLoopConfig.Effort at each run path.
	Effort string `json:"effort,omitempty"`

	// RunPriority is where this agent's own runs stand against everything
	// else on the model: "" follows what started the run (a person waiting
	// goes first, a schedule or monitor waits for people), "lowest" waits
	// for anything at all to finish, and "urgent" never waits. Applied by
	// agentRunLane at each run path; a person chatting with the agent is
	// never made to wait by it.
	RunPriority string `json:"run_priority,omitempty"`

	// ActionQuotas caps how often one action may run in a rolling 24 hours,
	// keyed by tool ("moltbook") or by a grouped tool's action
	// ("moltbook/create_post"), the action winning where both are set. Empty
	// means uncapped, which is every agent until someone sets one.
	//
	// The cap is kept by the framework. Written into a prompt instead — "you
	// may post six times a day" — it is a rule the model must count for
	// itself, and one did: it counted its own posts out of a listing, read
	// UTC timestamps as local, posted nine, and reported the cap as reached.
	// Applied by passing it into AgentLoopConfig.ActionQuotas at each run path.
	ActionQuotas ActionQuotaMap `json:"action_quotas,omitempty"`

	// Tests are the cases its owner wrote for it, run from the editor as
	// real turns that act on nothing (agent_tests.go).
	Tests []AgentTest `json:"tests,omitempty"`

	// DailySpendUSD caps what this agent may cost in a rolling 24 hours.
	// 0 = uncapped, which is every agent until someone sets one. A turn
	// under way is never stranded: crossing the line drops the rest of it to
	// the worker tier, and the next turn is refused. Priced from what the
	// provider reported, so it does nothing on a deployment with no cost
	// rates configured — a local-only stack has no dollars to count.
	DailySpendUSD float64 `json:"daily_spend_usd,omitempty"`

	// LeadModel, when true, escalates THIS agent's main reasoning (the
	// orchestrator plan + synthesis turns) to the lead/precision LLM instead
	// of the worker-locked default. Opt-in per agent; the dispatched plan_set
	// step phases still run on the worker. Three gates apply:
	//   1. Degrades to worker automatically when no distinct lead model is
	//      configured (LeadChat falls back to the worker LLM).
	//   2. Never escalates when the agent is ForcePrivate or the turn is
	//      Private-toggled — the conversation stays local (gate in
	//      chatTurn.shouldUseLeadModel + LeadChat's NoLead guard).
	//   3. Routes through the non-private app.orchestrate.orchestrator.lead
	//      stage, so admin keeps a global worker-or-lead ceiling.
	// Builder honors it like any other agent — its dedicated always-lead
	// stage is gone (see orchestratorRouteKey), so this toggle is the one
	// control that decides which model Builder reasons on. Builder's record
	// rebases onto the in-code seed on every read, so the value survives via
	// applyBuilderDeploymentState; drop it from that list and the toggle
	// silently reverts.
	LeadModel bool `json:"lead_model,omitempty"`
	// LeadPlans, with LeadModel, has the lead PLAN rather than work: it gets
	// no work tools, answers directly or hands the work to steps that run on
	// the worker (plan_set in a chat, work_step on a dispatched, scheduled or
	// channel run), then writes the reply from their results
	// (runner_lead_plans.go, runner_lead_plans_dispatch.go). Inert without LeadModel,
	// and on a turn that cannot reach the lead. On Builder it means the lead
	// designs and reviews apps and a worker writes them (builder_app_split.go).
	LeadPlans bool `json:"lead_plans,omitempty"`
	// LeadReview is the hybrid level: the turn stays on the worker, the
	// lead is its consultant and reads every plan first, and it reads the
	// finished reply, with what the turn ran and got back, before it goes
	// out: it either lets it go or sends it back with changes
	// (lead_review.go). Without LeadModel; inert on a turn that cannot
	// reach the lead.
	LeadReview bool `json:"lead_review,omitempty"`

	// Exposed publishes this agent under the public /agents/ surface
	// (apps/agents) so non-admin users can chat with it. The exposed
	// surface is a stripped chat pane — only the chat + per-user
	// Memory toolbar button; no agent CRUD, no Tools/Rules/etc.
	// (those are admin concerns and stay in orchestrate). Each
	// end-user gets their own session history + memory under the
	// exposed agent (per-(user, agent) scoping is preserved).
	//
	// Slug for the URL is derived from Name via snakeFromDisplay.
	// Conflicts between same-name agents owned by different users
	// are handled by suffixing the owner-hash; that bit lives in
	// the agents package.
	// Exposed is now READ ONLY, kept so a record written before the split
	// still decodes and migrates. It used to mean two things at once —
	// everybody may use this, AND put a card on the dashboard — because the
	// public surface needed an access gate and the app grant happened to be
	// one. They are different questions, and welding them meant an owner could
	// not give somebody a shortcut without widening who could use it, or widen
	// it without putting a card in front of people who did not want one.
	//
	// migrateExposedFlag splits it into Everyone + ShowOnDashboard on load and
	// clears it; nothing should read it otherwise.
	Exposed bool `json:"exposed,omitempty"`

	// Everyone is the REACH: every signed-in user of this deployment may use
	// this agent. The third rung, and an administrator's to grant — an owner
	// asks, through the same promotion queue a skill or a collection goes
	// through. AllowedUsers is the rung below it and needs nobody's approval.
	Everyone bool `json:"everyone,omitempty"`

	// ShowOnDashboard is PRESENTATION: a card on the dashboard and a page at
	// /agents/<slug> for the people who can already use it. It grants nothing,
	// so it needs no approval — a shortcut to something you already have is
	// not a decision anybody else has a stake in.
	ShowOnDashboard bool `json:"show_on_dashboard,omitempty"`

	// MCPExposed is the retired "Reachable over MCP" switch
	// (docs/design/retire-mcp-switch.md). A key reaches the agents ticked on
	// it, so nothing sets this any more, and its stored value is kept only
	// for the readers that still need it: a key from before scoping
	// (AccountToken.AgentGrant) and the binding of old scoped keys
	// (bindAgentsToMCP). Both retire with the last such key, by about
	// 2027-01-14 at the default key lifetime; delete the field then.
	MCPExposed bool `json:"mcp_exposed,omitempty"`

	// OutsideAudience lets people who are not gohort users talk to this agent
	// through an outside-audience API key (docs/design/outside-audience.md).
	// Each of them runs in a store of their own, with this agent's saved notes
	// underneath read-only; the owner's cortex and findings stay out. Off by
	// default, and an outside key's turn on an agent with it off is refused.
	// The owner's own chats with the agent are unchanged either way.
	OutsideAudience bool `json:"outside_audience,omitempty"`
	// What a person outside gohort may reach through this agent, and how much
	// of it (outside_audience.go). Tools and credentials are lent by name and
	// none are by default: beyond their own memory and a few utilities, an
	// outside turn has what the owner listed here and nothing else. Zero
	// limits read as the defaults (outsideDefault*), never as unlimited.
	OutsideTools         []string `json:"outside_tools,omitempty"`
	OutsideCredentials   []string `json:"outside_credentials,omitempty"`
	OutsidePerMinute     int      `json:"outside_per_minute,omitempty"`
	OutsidePerDay        int      `json:"outside_per_day,omitempty"`
	OutsideDailySpendUSD float64  `json:"outside_daily_spend_usd,omitempty"`

	// PublicName overrides the display name + URL slug on the public
	// /agents/ surface. Left blank, the public view uses Name; set
	// this when the internal agent name doesn't read well as an
	// end-user-facing app title (e.g. internal "Resume v3 Reviewer"
	// → public "Resume Reviewer"). Slug derives from PublicName when
	// set, else Name — note that renaming changes the slug and breaks
	// bookmarks, same caveat as Name.
	PublicName string `json:"public_name,omitempty"`

	// AllowExplorer is retired and no longer read. It switched on
	// enter_explorer_mode, a tool the model called to lift its own round
	// budget; the round check-ins (round_checkin.go) now grant every
	// agent more rounds while its work is getting somewhere. Kept so a
	// stored record still decodes.
	AllowExplorer bool `json:"allow_explorer,omitempty"`

	// ExplorerHardCap is the agent's round ceiling (the editor's Round
	// ceiling): the most rounds a turn or a step can be granted by the
	// round check-ins. 0 = the default (defaultRoundCeiling). Named for
	// the explorer mode it used to cap; the stored name stays so nothing
	// is migrated. See resolveRoundCeiling.
	ExplorerHardCap int `json:"explorer_hard_cap,omitempty"`

	// (DisableKnowledge removed — Knowledge is always available; the
	// layer is read-only and harmless when the corpus is empty.
	// knowledge_search and curated-chunk auto-injection always run.
	// If you want an agent to ignore the corpus, just don't upload
	// anything to it.)

	// DisableExplicit turns OFF the agent's Explicit Memory layer:
	// the always-in-prompt structured entries (store_fact /
	// list_facts / forget_fact + the "Saved facts" prompt block).
	// When set:
	//   - store_fact / list_facts / forget_fact stripped from catalog
	//   - facts pre-injection block omitted from system prompt
	//
	// Use for agents that should NOT accumulate any always-in-prompt
	// state across turns — KB readers, one-shot transformers,
	// stateless tools. Builder leaves this ON and uses KnowledgeFraming
	// to reframe the facts as "lessons learned" (the same machinery,
	// shaped by the directive).
	//
	// Composes orthogonally with DisableInferred — an agent can have
	// Explicit on and Inferred off (Builder-style: keep lessons,
	// no vector compounding), or both off (KB-style).
	DisableExplicit bool `json:"disable_explicit,omitempty"`

	// DisableInferred turns OFF the agent's Reference Memory layer:
	// the vector-grown derived store (memory_save findings, synthesis
	// auto-ingest, closer findings). When set:
	//   - memory_save / memory_search / memory_forget stripped from catalog
	//   - synthesis auto-ingest at end of turn → skipped
	//   - skills classifier suppressed for the turn (skills emit
	//     derived chunks via self-training)
	//
	// Use for agents that should answer from authoritative sources
	// only and never grow their own fuzzy recall (KB readers,
	// compliance bots). The per-turn Clean toggle on the chat
	// surface is the same switch scoped to a single turn —
	// "give me a fresh-slate answer, ignore my own prior derivations."
	DisableInferred bool `json:"disable_inferred,omitempty"`

	// DisableLedger turns OFF the agent's key-value store (kv_store.go): no
	// kv_store tool in its chats or on its scheduled tasks, no key-value store
	// line under a task's notes, and no notes refusal pointing at it. What it
	// holds is kept, and Open key-value store still shows it to the owner;
	// switching it back on brings it back. Stored as a negative, like
	// DisableInferred, so a saved agent reads as on.
	//
	// The Go name is the store's name before 0.9.1396 (the Ledger), kept on
	// purpose: records are stored with gob, which matches a field by its Go
	// name, so renaming it would read every saved agent as switched on. The
	// JSON key, which is all a person or an agent sees, is disable_kv_store.
	DisableLedger bool `json:"disable_kv_store,omitempty"`

	// ContextDepth caps how many recent messages a persistent thread keeps
	// verbatim in the run-view — the Cortex home thread AND each Channel
	// room. 0 = framework default (12). Older messages fold into a rolling
	// summary (unless DisableCompaction), so storage keeps the full thread
	// while the prompt stays bounded.
	ContextDepth int `json:"context_depth,omitempty"`

	// DisableCompaction turns OFF the rolling-summary fold on the agent's
	// persistent threads: older messages are dropped down to the
	// ContextDepth tail rather than summarized. Both states are bounded;
	// this just chooses summarize-old vs forget-old. Default false (fold).
	DisableCompaction bool `json:"disable_compaction,omitempty"`

	// CapturePrompt keeps this agent's round-1 prompt AS TEXT on each run,
	// in the encrypted side table beside the raw output. Off by default and
	// meant to be switched on to answer a question and off again: it is ~50KB
	// a turn and it is the conversation itself.
	//
	// The digest's NUMBERS are always on, because the bug they catch (a prompt
	// sitting on the window, a clause that stopped being included) is
	// intermittent. The text is opt-in because the questions it answers are
	// asked deliberately — "was that rule in the prompt", "did something from
	// another conversation reach this turn" — and were previously answered by
	// inference from what the turn did afterwards.
	CapturePrompt bool `json:"capture_prompt,omitempty"`

	// MemoryMode shapes the Explicit Memory layer (store_fact + the
	// always-in-prompt facts block) — selects which "what to put here"
	// directive the LLM sees. Two modes:
	//
	//   "agent" (default, empty == "agent"): focused on job-related
	//     learnings. Header "## Lessons learned"; store_fact for
	//     gotchas, working approaches, "X failed, do Y instead". NOT
	//     user personalization. Right for task agents (Builder, KB,
	//     research, code review, etc.) — the job IS the agent.
	//
	//   "chatbot": general personalization for chat-style agents.
	//     Header "## Saved facts"; store_fact for anything worth
	//     always-in-prompt — user prefs, name, time zone, recurring
	//     details, working notes. The catch-all mode.
	//
	// Default is "agent" because most agents are task-focused; only
	// general chatbots (like the Chat seed) want "chatbot" mode.
	// No-op when DisableExplicit is true.
	MemoryMode string `json:"memory_mode,omitempty"`

	// MemoryPerDocument keeps what the agent saves to Reference Memory with
	// the document its conversation is about (ChatSession.AppContext), and out
	// of its conversations about every other one (memory_scope.go). For an app
	// agent with one record across many documents, such as Scribe's Guide
	// Author, where a finding about one guide surfacing in another is the agent
	// doing what nobody asked. Explicit Memory, its lessons for doing the job,
	// stays shared.
	MemoryPerDocument bool `json:"memory_per_document,omitempty"`

	// SessionRecall is whether the agent keeps a marker per web session and
	// finds earlier sessions with recall ([session] hits; session_markers.go):
	// "on", "off", or "" for the memory mode's default (on for chatbot, off
	// for agent). A string, not a *bool: gob drops a pointer to false.
	SessionRecall string `json:"session_recall,omitempty"`

	// EnableNotes opts this agent into the Working-notes layer — a single
	// bounded, agent-rewritable block of RUNNING STATE injected always-in-
	// prompt (distinct from the append-list Explicit Memory facts). Surfaces
	// the update_notes tool and the "## Working notes" prompt block. See
	// core/notesstore.go.
	//
	// Retired for ordinary agents (notes_retire.go): nothing a person or
	// Builder edits sets it, and a stored one is converted to facts at
	// startup. It stays for a hosting app that scopes an agent per thing and
	// sets it at runtime (Anvil, per project).
	EnableNotes bool `json:"enable_notes,omitempty"`

	// SeedNotes is an initial text for the Working-notes block. It
	// renders (and the agent can rewrite it) until the (user, agent) store
	// gets its first update_notes; the record's seed stays the durable
	// fallback. No-op when EnableNotes is false.
	SeedNotes string `json:"seed_notes,omitempty"`

	// IngestAttachments turns ON the "attachments become Knowledge"
	// path for this agent. On each turn that has extracted
	// attachment text (PDF / DOCX / plain text uploads), the text is
	// also ingested into the per-agent Knowledge vector store under
	// topic="attachments" so future sessions can recall it via
	// knowledge_search. Without this, attachments live only in the
	// current turn's context + the chat history.
	//
	// Attachments land in Knowledge (the authoritative read-only
	// layer), not Memory — uploaded files are user-provided source-
	// of-truth content. Right for document-Q&A, resume-reviewer,
	// contract-analyzer style agents where the uploaded file IS the
	// thing being discussed. Off by default — most agents handle
	// files transactionally and don't benefit from persisting them.
	IngestAttachments bool `json:"ingest_attachments,omitempty"`

	// KnowledgeAttachedOnly searches only the collections attached to the
	// agent. An agent with none attached otherwise searches every
	// deployment-wide collection, the default for a general assistant; for
	// one working in a narrow field (a coding agent on one project) those are
	// research and debate findings about anything, which crowd out what it
	// needs.
	KnowledgeAttachedOnly bool `json:"knowledge_attached_only,omitempty"`

	// AllowPrivateMode publishes a "Private" toggle on the public
	// /agents/<slug>/ surface. When the user flips it on, network-
	// capability tools (web_search, fetch_url, ...) are filtered out
	// of the agent's allowed tool set for that turn so nothing
	// leaves the deployment. Off by default — admin opts in per
	// agent because a Research-style agent becomes useless without
	// network tools.
	AllowPrivateMode bool `json:"allow_private_mode,omitempty"`

	// ForcePrivate locks the agent into knowledge-only mode — every
	// turn behaves as if the user's Private toggle were ON, regardless
	// of what the user clicked, AND the public Private toggle is
	// hidden from the UI (no choice for the user to make). Use for
	// agents that should NEVER reach the network: compliance bots,
	// confidential-doc assistants, family/kid-facing agents. The
	// existing CapNetwork filter does the work — this flag just
	// forces the filter on.
	//
	// Composes with AllowPrivateMode: when ForcePrivate is true,
	// AllowPrivateMode's value is moot (we hide the toggle and force
	// the filter regardless).
	ForcePrivate bool `json:"force_private,omitempty"`

	// WorkspaceNoNetwork stops code running in this agent's workspace from
	// opening connections, while leaving everything else about the agent
	// alone: it still has whatever network TOOLS it was granted, still talks
	// to whatever model it is configured for, and still reads, writes and runs
	// commands in the workspace.
	//
	// The gap it fills. ForcePrivate is the only other way to say "no
	// network", and it takes the agent's tools and its model with it — fine
	// for a compliance bot, useless for "process this text locally, and do not
	// phone anywhere from in there". Those are different asks and had one
	// answer.
	//
	// A CEILING, never a grant: privacy mode still blocks a turn outright, and
	// nothing here can reopen it. Enforced at BOTH doors out of the sandbox —
	// the network namespace (--unshare-net) and the gohort.fetch hook —
	// because closing one alone just moves a script to the other.
	//
	// Negative, so the zero value is what every deployment does today. A bool
	// cannot default to true and *bool cannot hold false through gob.
	WorkspaceNoNetwork bool `json:"workspace_no_network,omitempty"`

	// DisabledToolActions switches off individual SUB-ACTIONS of a grouped
	// tool for this agent, as "tool/action" — the spelling the action-quota
	// field already uses, so a sub-action is named one way across the product.
	//
	// A grouped tool is one grant with several jobs inside it: workspace reads
	// files, writes them and RUNS COMMANDS. Caps() is the union, so an owner
	// who did not want the shell could only take the whole tool, losing the
	// file access they did want. This is the knob for "files yes, shell no".
	//
	// Enforced twice, and both matter. The schema the MODEL sees drops the
	// action, so it never plans around one it cannot have and never spends a
	// turn writing a script it will be refused. The dispatcher refuses it too,
	// for a name guessed or carried over from earlier in the conversation.
	//
	// Inherits DOWNWARD through a dispatch, like every other restriction here:
	// a sub-agent cannot run what the agent that built it was denied.
	DisabledToolActions []string `json:"disabled_tool_actions,omitempty"`

	// DisableSkills turns OFF the skills classifier for this agent.
	// When set, no skill ever activates on this agent's turns: no
	// per-skill addendums appended to the system prompt, no extra
	// tools added to the catalog, no skill_knowledge corpus injection,
	// no per-skill activity rows in the activity pane.
	//
	// Use for agents whose job is to faithfully report what a specific
	// knowledge source says (KB readers, doc-Q&A bots, compliance look-
	// ups, research summarizers). An auto-activated skill can otherwise
	// smuggle in its own corpus chunks or tone instructions and
	// contaminate the agent's answer — the user can't tell which part
	// came from the official KB vs. from a skill the classifier fired.
	//
	// Composes with the per-turn Clean toggle: when Clean is on, skills
	// are suppressed for that turn regardless of this flag. This flag
	// is the agent-level default; Clean is the per-turn override.
	// Default OFF (skills auto-activate as usual).
	DisableSkills bool `json:"disable_skills,omitempty"`

	// AllowedSkills is the strict allowlist of skill IDs the
	// classifier may consider for this agent. Every skill is opt-in
	// per agent — the owner curates which ones can fire from the
	// Knowledge surface. Empty (default) = no skills active for this
	// agent; the classifier is silent until the owner adds something.
	//
	// This replaced the old "auto skills fire everywhere unless
	// flagged OptInOnly" shape because that defaulted to bleed:
	// agents had to predict which skills *might* misfire and flag
	// them. Now the owner always sees and chooses; nothing surprises.
	AllowedSkills []string `json:"allowed_skills,omitempty"`

	// AttachedCollections lists Document Collection IDs this agent
	// pulls reference material from. Each collection's chunks merge
	// into the agent's RAG search at recall time. Many-to-many: one
	// agent can attach N collections; one collection can sit on N
	// agents. Empty means the agent searches only its own private
	// surfaces (uploaded knowledge + Reference Memory).
	AttachedCollections []string `json:"attached_collections,omitempty"`

	// AttachedSources lists cross-app REFERENCE SOURCES this agent may draw on —
	// a servitor system, an evidence bundle, a tool-backed service, a whole
	// servitor workspace, a connected document space. Each selection surfaces as
	// its own named tools (search_<name>_knowledge / get_<name>_facts /
	// investigate_<name>), exactly as it already does for the writer apps.
	//
	// This is the same registry guides/techwriter/codewriter consume
	// (core.ReferenceItemTools). Agents were the one consumer left out, which
	// meant the only way to ask servitor a question from an agent was to not
	// have one — the knowledge existed and nothing could reach it.
	AttachedSources ReferenceSelections `json:"attached_sources,omitempty"`

	// AttachedPipelines lists pipeline def IDs this agent can run as
	// tools. Each attached pipeline surfaces as a callable tool on the
	// agent's catalog (lazy-loaded, like custom tools): calling it runs
	// the pipeline on the supplied input and returns the final output.
	// Lets a pipeline be a reusable capability bolted onto an agent,
	// the same way attached_collections bolt on reference corpora.
	AttachedPipelines []string `json:"attached_pipelines,omitempty"`

	// DisabledPipelines is a DENY-LIST of GLOBAL pipeline IDs this agent
	// opts out of — the pipeline analogue of DisabledPersistentTools. A
	// global pipeline (PipelineDef.Global) reaches every agent except those
	// listing its ID here. Ignored for non-global pipelines (those are
	// gated by AttachedPipelines instead). Managed via the scope pill.
	DisabledPipelines []string `json:"disabled_pipelines,omitempty"`

	// DisabledCredentials is TIER 2 of credential access — a per-agent opt-OUT a
	// user manages for their own agents ("my casual chatbot can't hit payments").
	// Naturally partitioned per-user, so it never becomes an unmanageable central
	// list. Tier 1 — which USERS may use a credential — lives on the credential
	// itself (SecureCredential.AllowedUsers), the scalable admin control. See
	// docs/design/tool-credential-namespacing.md.
	DisabledCredentials []string `json:"disabled_credentials,omitempty"`
	// WithheldFromRecipients are credentials this agent does not use for the
	// people it is shared with, while its owner keeps them: Disallow in the
	// share dialog (share_plan.go). Unlike DisabledCredentials, which switches
	// one off for everybody, the owner included.
	WithheldFromRecipients []string `json:"withheld_from_recipients,omitempty"`
	// CredentialsDecided are the credentials the owner has chosen for, on the
	// agent's "What it reaches" (agentCredentialDecision): whose account the
	// people it is shared with use. One not on it, on an agent that is shared,
	// is shown as waiting for that choice, so "they bring their own" by
	// default is never mistaken for one the owner made.
	CredentialsDecided []string `json:"credentials_decided,omitempty"`
	// ToolFixes are maintainers' fixes of the owner's tools, each run under
	// the tool's own name by everybody but the owner until the owner keeps or
	// discards it (agent_tool_fix.go).
	ToolFixes []ToolFix `json:"tool_fixes,omitempty"`

	// AllowedUsers is the peer-share recipient set for a USER-OWNED agent: which
	// other users may see and run this agent besides its Owner. Empty = private to
	// the owner (the default — nothing is shared until the owner picks recipients).
	// Non-empty = the owner shared it with exactly those usernames. Sharing is by
	// reference: a recipient's turn resolves the agent's credential/tool names in
	// THEIR namespace (Resolve(name, sessionUser)), so no secret travels with the
	// share. Mirrors SecureCredential.AllowedUsers and PersistentTempTool.AllowedUsers
	// — one ACL concept across all three shareable kinds. Governed (audited /
	// revocable) by the admin console but ORIGINATED by the owner. See
	// docs/design/sharing-governance.md.
	AllowedUsers []string `json:"allowed_users,omitempty"`

	// Maintainers are the people or teams (group:<id>) who may ADJUST this
	// agent besides its owner: its prompt, instructions and behaviour, never
	// its reach or access (agent_maintainers.go). Users run it; maintainers
	// keep it working; the owner decides who is which and what it may touch.
	// Their edits land on the owner's record, the one copy there is.
	Maintainers []string `json:"maintainers,omitempty"`

	// What of this agent's own memory a recipient's turns READ.
	//
	// Three layers, three switches, and each one DEFAULTS TO WHAT THE
	// FRAMEWORK ALREADY DID — which is not the same answer for all three, and
	// that asymmetry is why they are named the way they are:
	//
	//   - The cortex already travels. runner.go injects the OWNER's cortex feed
	//     read-only for a non-owner, on the reasoning that granting access IS
	//     the consent to share the agent's standing awareness.
	//   - The owner's corpus already travels. searchAgentKnowledge passes the
	//     owner as baseUser, so a recipient's retrieval already searches the
	//     owner's agent corpus alongside their own.
	//   - Saved facts have never travelled. ListMemoryFacts reads the runner's
	//     namespace and nothing else.
	//
	// So two are WITHHOLD switches over behaviour that exists, and one is a
	// GRANT switch over behaviour that does not. Naming them all alike would
	// have made the zero value silently revoke two things on every share that
	// works today. A bool cannot default to true (gob drops a *bool that holds
	// false), so the name carries the polarity instead.
	//
	// Read-only in every case: a recipient's turns never write into any of
	// them. What they learn accumulates in their own namespace, on top.
	ShareHoldCortex     bool `json:"share_hold_cortex,omitempty"`
	ShareHoldReference  bool `json:"share_hold_reference,omitempty"`
	ShareMemoryExplicit bool `json:"share_memory_explicit,omitempty"`

	// ShareNoUploads withholds the one thing a recipient can otherwise add:
	// documents of their own, private to them, searched alongside the agent's
	// collections.
	//
	// Negative, so the zero value is what the surface already does. It is also
	// the honest shape of the decision: adding your own material is the default
	// of a personal workspace, and taking it away is the deliberate act.
	ShareNoUploads bool `json:"share_no_uploads,omitempty"`

	// Hidden controls whether this agent is discoverable / callable
	// by OTHER agents in the fleet. Default false = public: appears
	// in every other agent's "Available agents" prompt block and is
	// dispatchable via agents(action="run"). True = hidden: dropped
	// from the global block AND dispatch refused — UNLESS a specific
	// caller agent has this agent's ID on its AllowedDispatchTargets
	// list (the explicit-link escape hatch). Use for personal agents
	// the user wants to chat with directly but doesn't want the
	// fleet routing to.
	Hidden bool `json:"hidden,omitempty"`

	// AllowedDispatchTargets is the per-caller dispatch allowlist.
	// Two modes depending on emptiness:
	//
	//   - Empty (default): "allow any" — this agent can dispatch to
	//     any non-Hidden agent in the fleet (the standard rule). The
	//     "Available agents" prompt block lists all of them.
	//   - Non-empty: "allowlist" — this agent can dispatch ONLY to the
	//     listed agent IDs (Hidden status ignored — the explicit pick
	//     wins both ways, so you can also use it to reach a Hidden
	//     specialist without exposing it globally). The "Available
	//     agents" block is filtered to just these entries.
	// The DispatchMode field below generalizes this; when DispatchMode is
	// empty a non-empty list is still read as "only" for back-compat.
	//
	// It holds TARGETS, not only agents: a PIPELINE is named here too, by id
	// (what the picker writes) or by name. Pipelines used to sit outside this
	// list entirely, which made an allowlist mean "only these agents, plus
	// every pipeline the owner has" — see dispatchablePipelines for why that
	// was closed and what it changes for an existing allowlist.
	AllowedDispatchTargets []string `json:"allowed_dispatch_targets,omitempty"`

	// InboundMode is who may dispatch TO this agent, decided by the agent
	// being called rather than by each caller.
	//
	// Everything else about reachability is expressed from the CALLER's side:
	// its dispatch policy, its target list. So "only these two agents may call
	// me" could only be arranged by visiting every other agent in the fleet
	// and excluding this one, which nobody does and nothing checks.
	//
	// "" (default) - any agent may call it, subject to Hidden and to the
	// caller's own policy. "only" - only AllowedCallers. "none" - no agent may
	// call it at all.
	//
	// Distinct from Hidden, which is VISIBILITY: a hidden agent is dropped
	// from the fleet listing but is still reachable by a caller that names it.
	// "none" is permission, and nothing on the caller's side overrides it.
	// WorkspaceNetwork is the tri-state successor to WorkspaceNoNetwork:
	// "on", "off", or empty for "not decided here, use the default for all
	// agents".
	//
	// A bool could not hold that third state, and the difference only shows up
	// later: when the owner changes the fleet default, an agent that never
	// decided should follow and one that chose the same value should not.
	//
	// WorkspaceNoNetwork stays readable so a record written before this still
	// means what it meant. It could only ever record a BLOCK, so it is read as
	// one and nothing writes it any more.
	WorkspaceNetwork string `json:"workspace_network,omitempty"`

	// The share layers, as tri-states: "on", "off", or empty for "not decided
	// here, use the default for all agents".
	//
	// Stated as what a recipient GETS, where three of the four fields they
	// replace stated what was withheld. A record where some fields mean
	// allowed and others mean forbidden is the storage-level version of a
	// column of switches pointing opposite ways.
	//
	// The old fields stay readable so a record written before this still means
	// what it meant, and nothing writes them any more. ShareMemoryExplicit is
	// the one that was already positive: it GRANTED, so a true reads as on
	// where the others read as off.
	ShareCortex    string `json:"share_cortex,omitempty"`
	ShareReference string `json:"share_reference,omitempty"`
	ShareNotes     string `json:"share_notes,omitempty"`
	ShareUploads   string `json:"share_uploads,omitempty"`
	// MemoryPool is whether what this agent works out in other people's runs
	// pools into the owner's copy, so everyone it is shared with learns from
	// everyone (memory_pool.go): "on", "off", or empty, which reads as off so
	// every agent made before it keeps its private copies. A new agent gets it
	// written at creation: on for a specialist, off otherwise.
	MemoryPool string `json:"memory_pool,omitempty"`

	InboundMode string `json:"inbound_mode,omitempty"`
	// AllowedCallers are the agent IDs that may dispatch to this one, read
	// only when InboundMode is "only". Empty in that mode means nothing
	// reaches it, which is the same as "none" and is left to mean exactly
	// that rather than quietly falling back to open.
	AllowedCallers []string `json:"allowed_callers,omitempty"`

	// RunOverseer lets this agent read every agent's runs. Without it an
	// agent reads its own and its sub-agents' and no one else's
	// (runSight in operator_run_tools.go): a run carries everything that agent fetched and
	// produced, so reading another agent's runs walks past every wall the
	// rest of the system keeps between agents.
	//
	// Only the owner sets it, from the agent's Security page or its
	// privileges card. A whole-record save keeps the stored value, an
	// authoring agent's edit cannot name it, an import clears it, and a
	// sub-agent never holds it.
	RunOverseer bool `json:"run_overseer,omitempty"`

	// RunReadsFrom are the agents, by id, whose runs this agent may read, with
	// their sub-agents'. Set on the READER, where the owner is standing when
	// they want one agent to know what another already did. Owner-set like
	// RunOverseer, and never on a sub-agent.
	RunReadsFrom []string `json:"run_reads_from,omitempty"`

	// AskApps are the apps, by name (core/apphandlers), this agent may hand
	// work to with ask_app: Anvil to change one of the owner's projects, say.
	// The app does the work with its own tools as the owner, so this is a
	// grant of what the app can do. Owner-set like RunOverseer, from the
	// Delegation tab: a whole-record save keeps the stored value, an
	// authoring edit cannot name it, an import and an app copy clear it.
	AskApps []string `json:"ask_apps,omitempty"`

	// RunsPrivate keeps this agent's runs, and its sub-agents', to itself: no
	// grant reaches them, and an overseer sees only that a run happened and
	// how it went. Set on the PRODUCER, where the owner looks when something
	// must stay put. A tightening, so an import keeps it.
	RunsPrivate bool `json:"runs_private,omitempty"`

	// DispatchMode selects how AllowedDispatchTargets is interpreted, so the
	// list can express a denylist or a hard block, not just an allowlist:
	//   "" / "all" — dispatch to any non-Hidden agent (the default). When
	//                empty AND AllowedDispatchTargets is non-empty, it is read
	//                as "only" (back-compat with pre-DispatchMode allowlists).
	//   "only"     — allowlist: dispatch ONLY to the listed agents (Hidden
	//                ignored; the explicit pick wins).
	//   "except"   — denylist: dispatch to any non-Hidden agent EXCEPT the
	//                listed ones.
	//   "none"     — dispatch to NO agent at all (hard block).
	// Resolve via effectiveDispatchMode, never read raw — that helper applies
	// the back-compat inference and the deleted-target self-heal.
	DispatchMode string `json:"dispatch_mode,omitempty"`

	// OwnedBy names a parent agent that owns this one as a sub-agent.
	// Two effects:
	//   - Cascade delete: when the parent is deleted, every agent
	//     owned by it gets deleted too (record, sessions, memory,
	//     knowledge — same dropAgentSideData treatment as a direct
	//     delete). Prevents orphans when the parent goes away.
	//   - Implicit dispatch authority: the parent can dispatch to this
	//     sub-agent via agents(action="run") regardless of whether the
	//     sub-agent's ID appears in the parent's AllowedDispatchTargets
	//     list — ownership IS the link. Sub-agents typically also set
	//     Hidden=true so they don't appear in the global fleet block;
	//     the OwnedBy relationship keeps them reachable from the parent
	//     without an explicit allowlist entry.
	// Empty (default) = no parent, standard top-level agent.
	OwnedBy string `json:"owned_by,omitempty"`

	// BuildNotes is the author's standing account of a top-level agent and
	// the sub-agents under it, for whoever changes the family next: what it
	// is for, the decisions that bind every member and why, and what is not
	// done yet. Builder reads it before adding or changing a sub-agent, and
	// the agent itself never sees it (agent_build_notes.go). Held on the
	// top-level agent only; capped at agentBuildNotesCap.
	BuildNotes string `json:"build_notes,omitempty"`

	// OwningApp is the slug of the owner's custom app this agent was written
	// for: its brain, built with the app, shown in every picker under "App
	// agents: <app>" and deleted with the app. A boundary since stage 2 of
	// docs/design/app-history.md: what the agent is (its definition,
	// agentDefinitionChanged) is changed only by Builder or Anvil, so every
	// change to it goes through the app's checks, history and approval.
	// (The framework's own app agents are the appagents registry.)
	OwningApp string `json:"owning_app,omitempty"`
	// CopiedFrom is what this agent was copied from, for an app's own copy
	// of one (app_copy.go); nil otherwise.
	CopiedFrom *CopiedFrom `json:"copied_from,omitempty"`

	// appEdit names what is saving this record when that is Builder or Anvil
	// changing an app's agent, the only two that may (writeAgent). Never
	// stored: it is said by each save.
	appEdit string

	// InheritParentTools makes an owned sub-agent (OwnedBy set) resolve the
	// PARENT's inheritable tool catalog at runtime in ADDITION to its own
	// AllowedTools. "Inheritable" is the parent's non-consequential set — its
	// normal worker tools plus the read-only phantom tools (read_phantom_chat,
	// list_phantom_chats), but NOT the consequential Fleet tools (delegate,
	// message_contact, notify_me, standing-agent / monitor management). Lets a
	// Builder-authored summarizer read a phantom chat without being able to text
	// people or run the fleet. Opt-in (default false) so existing sub-agents are
	// unaffected. Only meaningful with OwnedBy set.
	InheritParentTools bool `json:"inherit_parent_tools,omitempty"`

	// KeepsMemory gives an owned sub-agent (OwnedBy set) the two memory layers
	// a sub-agent otherwise runs without: pinned facts and Reference Memory.
	// Its memory is its OWN, keyed by its id like every agent's, so what it
	// learns over many runs (a map of a system, where things are, what it
	// checked last) stays with it and never fills its parent's context; the
	// parent gets what it reports. Off by default, so a sub-agent stays the
	// one-shot specialist enforceSubAgentPosture assumes unless its author says
	// otherwise. Only meaningful with OwnedBy set.
	KeepsMemory bool `json:"keeps_memory,omitempty"`

	// PendingApproval holds a freshly-authored agent OUT of service until the
	// owner approves it. Set when a dispatched Builder mints an agent on a
	// parent's behalf: the record is saved but excluded from dispatch / run /
	// listing, and an Authorization (action=activate_sub_agent) lands in the
	// parent owner's queue. Approving flips this off. Default false = live.
	PendingApproval bool `json:"pending_approval,omitempty"`

	// Think overrides the LLM's reasoning mode for this agent's turns.
	// Tri-state stored as a string so it round-trips cleanly through
	// the form panel (HTML select) AND the LLM CRUD tool (string arg):
	//   - "" or "auto" = let the route / caller decide. Worker LLM's
	//     preserve_thinking + per-request thinking_budget govern.
	//   - "on" = force reasoning ON for every turn. Use for agents
	//     that decompose / plan / synthesize (Builder, top-level
	//     conversational agents, sub-agents whose job is reasoning).
	//   - "off" = force reasoning OFF for every turn. Use for fast
	//     focused specialists where reasoning just adds latency
	//     without improving the answer (lookup-shaped sub-agents,
	//     transformers, routers).
	//
	// Applied at the call site: when "on" or "off", the agent's value
	// overrides whatever the route would otherwise pick. CREATE defaults
	// (set by parseThinkArg): top-level agents default "on", sub-agents
	// default "off" — the right mode for each role's typical usage.
	Think string `json:"think,omitempty"`

	// (ForceClean removed — its semantic moved to DisableInferred.
	// Same behavior: stop the LLM-derived layer from growing and
	// exclude derived chunks from recall. The new name is more
	// honest about what it does.)

	// Tools are agent-scoped temp tools that auto-load whenever this
	// agent runs. Same TempTool shape as session-scoped or persistent
	// tools (shell / api / pipeline modes all supported), but the
	// scope is THIS agent only — two agents can each have their own
	// "research_company" pipeline with totally different prompts and
	// they don't collide because they don't live in the user-wide
	// pool. No separate approval gate: agent-scoped tools live inside
	// the AgentRecord and inherit its trust boundary (whoever can
	// edit the agent's prompt can edit its tools).
	Tools []TempTool `json:"tools,omitempty"`

	// IntakeForm is an optional list of fields offered before the FIRST
	// turn of a new session. Empty list (the default) = a plain empty
	// chat on session open.
	//
	// The form is ADDITIVE, not a gate: it renders as a card in the
	// empty conversation area and the normal composer stays live beside
	// it, so the user can fill it in OR just type — same agent either
	// way. Submitting packs the values into a markdown user message and
	// proceeds with the normal turn flow; later turns use the regular
	// input. (This corrects an older comment that said the form
	// REPLACED the text input; setIntakeInputRowHidden was removed.)
	//
	// An ALL-BUTTON form is the "pick a starting point" shape: it
	// renders with no submit button and each option self-submits, which
	// makes it a router rather than a questionnaire.
	//
	// It has a second life on the dispatch path, where no form is
	// rendered at all: dispatchBriefHint publishes the field labels
	// (and a button field's options) into every caller's
	// available-agents block, so a dispatching agent knows what a good
	// brief for this agent contains.
	//
	// Useful both for agents whose work always starts from structured
	// input (a marketing copy agent needing company / product /
	// audience) and for agents with a few distinct entry points
	// (Builder's agent / app / tool / pipeline).
	IntakeForm IntakeFormSpec `json:"intake_form,omitempty"`

	// GapCheck enables a post-plan structural-gap review pass. After
	// the orchestrator's worker steps finish (and before the final
	// synthesis), the runner asks the worker LLM to scan the accumulated
	// step outputs for failure modes (abstract sections without named
	// examples, evidence asymmetry, mechanism gaps) and produce 0-N
	// targeted follow-up subquestions. Detected gaps run as additional
	// worker steps that fold into the same plan; synthesis then sees the
	// full set. Cheap when the worker output is solid (returns "no gaps")
	// — pays the LLM round-trip + targeted fills when the output is
	// hollow. Best for research-flavored agents; leave off for chat.
	GapCheck bool `json:"gap_check,omitempty"`

	// PreMortem makes the agent plan-FIRST on real goals: before executing a
	// multi-step task it lays out the plan, critiques it (missing info, approval
	// gates, failure points, and steps whose result arrives LATER), and for each
	// deferred step provisions an await (await_result) and yields instead of
	// blocking or faking completion. Off by default — best for orchestrator-style
	// agents that accomplish goals, not chat agents that answer questions. Drives
	// the preMortemPlanningBlock system-prompt section.
	PreMortem bool `json:"pre_mortem,omitempty"`

	// WorkPlan gives the agent a TRACKED plan: set_plan commits to a checklist,
	// each step is marked in progress, then closed with findings or blocked with
	// a reason, and report_gaps hands back everything unfinished so the answer
	// states it instead of quietly dropping it. The checklist is visible to the
	// user while it runs and survives the turn, so a plan begun in one message
	// is still the plan in the next.
	//
	// It REPLACES plan_set for this agent rather than joining it. The two are
	// different animals — plan_set fans one turn out to fresh-context workers and
	// ends the round; this is a durable list the agent works itself — and an
	// agent holding both spends every hard turn deciding which kind of plan it
	// meant. Off by default: a plan is worth its overhead only when the work has
	// several results that build on each other.
	WorkPlan bool `json:"work_plan,omitempty"`

	// Guardrails are owner-authored COMPLIANCE rules enforced by an
	// INDEPENDENT warden — a separate, fresh-context model call that judges a
	// candidate action or output against these rules — not merely prepended to
	// the prompt. This is the key difference from Rules (a soft prompt signal
	// the agent itself can be talked past): the warden never saw the
	// conversation that might have persuaded or poisoned the agent, so it
	// still has an anchor the turn can't move. To keep that anchor immovable,
	// Guardrails is settable ONLY through the owner's editor form — no LLM
	// tool (create_agent / update_agent / Builder) carries a guardrails param,
	// so a persuaded agent cannot rewrite the rule it is about to be checked
	// against. Empty = the guardrail system is INERT for this agent (the whole
	// feature is opt-in by authoring a rule). One rule per line.
	Guardrails string `json:"guardrails,omitempty"`

	// GuardrailsDisabled suspends enforcement while KEEPING the rules authored.
	//
	// There was no way to do this. Rules are inert only when the field is EMPTY, and
	// clearing every hook doesn't help either — resolveGuardrailHooks reads an empty
	// set as "use the default" and turns three hooks back on. So the only way to
	// stop enforcement was to delete the rules, which loses the work: an owner who
	// wants to check whether a guardrail is behind a wrong refusal, or what a turn
	// costs without it, had to destroy what they wrote to find out.
	//
	// Off means OFF: no warden call at any hook, no pre_input pre-pass, and
	// agentHasOutputGuardrail goes false so live token streaming comes back.
	//
	// Named for the DISABLED state so the zero value is enforcing — a field that
	// defaulted to off would silently unprotect every agent that already has rules.
	// Owner-only, like the rules themselves: written only by handleAgentGuardrails
	// and preserved across the whole-record save, so no agent edit path can switch
	// off the check it is about to be judged by.
	GuardrailsDisabled bool `json:"guardrails_disabled,omitempty"`

	// GuardrailFailClosed decides what happens when the warden cannot reach a
	// verdict — its call errored, or its reply came back unreadable (the
	// worker runs no-think, which some models degenerate under, producing
	// output that parses to no verdict at all).
	//
	// false (default): fail OPEN. The action proceeds unchecked, loudly — a
	// guardrail-unsure / guardrail-error entry lands in the ⚠ trail. Right for
	// style and tone rules, where a flaky warden blocking real work costs more
	// than an occasional unchecked action.
	//
	// true: fail CLOSED. No verdict means no action. Right for consequential
	// rules ("never send money", "never email outside the company"), where an
	// unchecked action is the thing you wrote the rule to prevent.
	//
	// Agent-level rather than per-rule on purpose: an unreadable warden reply
	// carries NO rule attribution, so there is nothing to look a per-rule
	// policy up by in precisely the case the policy exists for. An agent whose
	// rules differ in severity should carry the strict ones on their own agent.
	GuardrailFailClosed bool `json:"guardrail_fail_closed,omitempty"`

	// GuardrailDepth is how carefully this agent's OWN rules are checked:
	// "quick", "moderate" or "thorough", empty to follow the deployment
	// default (see triSettings). The deployment's Always rules are checked at
	// the depth an administrator set for them, and a check judging both uses
	// the more careful of the two.
	GuardrailDepth string `json:"guardrail_depth,omitempty"`

	// ConsultLead is whether this agent may ask the lead model ONE
	// self-contained question when it hits a wall (the consult tool): "on",
	// "off", or empty to follow the deployment default. Distinct from
	// LeadModel, which hands the whole turn to the lead. See triSettings.
	ConsultLead string `json:"consult_lead,omitempty"`

	// GuardrailExceptions are named conditions a rule can be linked to. The
	// warden receives each linked condition on an "Except:" line under the rule
	// it belongs to, and a rule whose exception holds is COMPLIED WITH — no new
	// verdict, no third answer, just a rule with its carve-out attached.
	//
	// Named and linked rather than written into each rule's text, which is the
	// whole point: fifteen rules sharing one carve-out meant fifteen
	// restatements for the warden to read identically, and a reworded one
	// silently judged differently from its neighbours. Authored once, rendered
	// the same way everywhere.
	//
	// Owner-only, protected exactly like Guardrails — an agent that could write
	// its own exceptions could write itself out of every rule it has.
	GuardrailExceptions []GuardrailException `json:"guardrail_exceptions,omitempty"`

	// AuthorizedIdentities is THE roster: the people a rule marked with a plain
	// "@" yields to. It briefly shared that job with exceptions of kind
	// "person", which could be linked to one rule at a time; that split is gone
	// (two lists for one question, one name that could mean either, and a link
	// that reached whichever was stored first), and this is the only place an
	// identity lives now. Per-rule exemption went with it: "@" is the whole
	// roster or nobody. Entries are
	// identities the FRAMEWORK can verify: a gohort account name (matched
	// against the authenticated acting identity) or a messaging handle — phone,
	// email, chat-id — matched by the bridge's own comparison.
	//
	// Never a display name. A contact picks their own, so a roster matched on
	// display names would be an open door: anyone could type Dana's name and
	// inherit Dana's exemptions. The two routes above are both established
	// server-side, which is the entire property that makes the "@" marker safe.
	//
	// Owner-only, protected exactly like Guardrails: preserved across
	// whole-record saves and writable only through the dedicated guardrails
	// endpoint, so no agent-facing edit path can add itself to the roster.
	//
	// The roster is a MASTER KEY for every rule carrying the marker, so its
	// weakest entry sets the strength of the whole set. A handle is configured
	// trust (see MessagingLink.IsOwnerHandle); rules that warrant more than
	// that should be left unmarked.
	AuthorizedIdentities []string `json:"authorized_identities,omitempty"`

	// GuardrailDeclines are the lines shown when a reply cannot be made
	// guardrail-compliant. Empty rotates through the framework's neutral
	// built-ins; a non-empty set replaces them, so an agent declines in its
	// own voice.
	//
	// A SET, not one line, for the same reason the built-ins are: a
	// verbatim-identical refusal is a fingerprint that tells a prober exactly
	// which attempts tripped the guardrail, letting them bisect toward a rule
	// they never see.
	//
	// Authored ahead of time — the model may WRITE these (see the generate
	// endpoint) but never at block time. The distinction is the whole safety
	// argument: generating here happens in a clean context with no protected
	// content in scope and the owner reviewing before it goes live, whereas
	// generating at block time would ask the model that just failed the
	// correction budget, with the withheld content still in front of it, to
	// produce user-facing text.
	//
	// The generator is deliberately NOT shown the guardrail rules, so a
	// decline can't paraphrase the rule it enforces ("I can't discuss salary
	// figures" leaks what "no salary figures" was protecting).
	GuardrailDeclines []string `json:"guardrail_declines,omitempty"`

	// GuardrailHooks selects WHERE the warden judges the agent's own rules:
	// "pre_input" (the request), "pre_action" (before a consequential tool
	// call), "pre_output" (what the agent says: its reply, and text beside a
	// tool call). "periodic", from before the reply check read text beside
	// tool calls, is read as pre_output (ownGuardrailHooks). Empty with a
	// non-empty Guardrails defaults to all three. Ignored entirely when
	// Guardrails is empty.
	GuardrailHooks []string `json:"guardrail_hooks,omitempty"`

	// ScanToolResults turns on injection scanning of what TOOLS RETURN
	// (core/toolscan.go, docs/design/tool-result-scan.md).
	//
	// Independent of Guardrails on purpose, in both directions: it needs no
	// authored rule, and GuardrailsDisabled does not suspend it. That flag
	// suspends RULE enforcement — rules the owner wrote and can rewrite — and
	// this is not a rule. Injection detection has one right answer that does
	// not vary per agent; asking an owner to author "do not obey fetched
	// instructions" would produce a different sentence per agent and a
	// different result from each.
	//
	// Owner-only, protected exactly like Guardrails: an agent that can widen
	// its own scan scope has no scan scope.
	ScanToolResults bool `json:"scan_tool_results,omitempty"`

	// ScanToolsAdd / ScanToolsSkip adjust the default scan set, which is every
	// tool the untrusted fence already covers (network-capable, output not
	// declared trusted — see resolveScanScope).
	//
	// The default is derived from CAPABILITY rather than named, so a tool added
	// next month arrives covered. A hand-picked list would leave it unguarded
	// while the setting still read as protection.
	//
	// A name in both is SKIPPED: an owner who edited twice most plausibly meant
	// the narrower thing, and the failure direction is a scan that does not run
	// rather than a tool that unexpectedly stalls on every call.
	ScanToolsAdd  []string `json:"scan_tools_add,omitempty"`
	ScanToolsSkip []string `json:"scan_tools_skip,omitempty"`

	// ScanAction is what a DETECTION does: scanActionFlag (default) delivers
	// the content under a banner naming what was found; scanActionBlock
	// withholds it.
	//
	// Flag is the default, and it is the opposite of the default for a
	// guardrail rule — deliberately, because the two bands answer different
	// questions. A rule is a limit its owner wrote and means absolutely, so
	// blocking is what it is for. A detection is a MODEL'S READING of somebody
	// else's prose, and the page most likely to be misread is a security
	// write-up that quotes an attack string — a legitimate page, blocked, with
	// the agent told only that the fetch failed. Delivering it marked as
	// hostile loses nothing and tells the user something.
	//
	// Block is right where a miss costs more than a false positive, which is a
	// judgement about the SOURCE rather than about scanning, so it is also
	// settable per tool (ScanBlockTools).
	ScanAction string `json:"scan_action,omitempty"`

	// ScanBlockTools escalates specific tools to block while the rest of the
	// agent stays on flag. Empty with ScanAction=block means every scanned tool
	// blocks.
	ScanBlockTools []string `json:"scan_block_tools,omitempty"`

	// ScanAppealable lets the agent dispute a BLOCKED result once per turn, by
	// citing the user's own words (guardrail_appeal, the same channel and the
	// same one-per-turn budget as a contestable rule).
	//
	// Only meaningful under block. A flagged result was delivered, so there is
	// nothing withheld to appeal, and offering the control there would be a
	// button that does nothing.
	//
	// The citation rule is what makes this safe, and it is stricter here than
	// for a rule: the agent appealing a detection may ALREADY BE READING the
	// content that was flagged, so an appeal it argues is an appeal the page
	// may have written. Only USER turns are admissible, the framework does the
	// looking up, and an upheld citation does not lift the flag by itself — it
	// is handed to the scanner, which judges the content again knowing it.
	ScanAppealable bool `json:"scan_appealable,omitempty"`

	// ScanTightenDisabled suspends the after-a-detection action check while
	// keeping everything else about scanning on.
	//
	// INVERTED, and named after GuardrailsDisabled rather than invented fresh,
	// because it is the same idea in the same place: a control that is ON once
	// its parent feature is on, with an explicit way to suspend it. The zero
	// value therefore means TIGHTENING IS ON, which is the point — a protection
	// that has to be found and enabled separately is a protection most agents
	// will not have, and this is the half that actually constrains a steered
	// agent rather than reporting on it.
	//
	// It costs nothing on a turn where nothing was detected. The check only
	// exists while a turn is tainted.
	ScanTightenDisabled bool `json:"scan_tighten_disabled,omitempty"`

	// ScanTrustedSources bypasses the scan for content fetched from a matching
	// host or URL prefix — an internal wiki, a first-party API.
	//
	// Resolved BEFORE the scan runs and never judged by a model, which is the
	// property that makes it a bypass rather than a hint: it is the same shape
	// as the guardrail "@" marker, where an exempted rule is not put to the
	// warden at all. Matched against the tool's own arguments; a call with no
	// URL-shaped argument matches nothing and is scanned, which is the
	// direction every unresolvable thing in this band fails in.
	ScanTrustedSources []string `json:"scan_trusted_sources,omitempty"`

	// KnowledgeModel is a Phase 3 placeholder.
	KnowledgeModel string `json:"knowledge_model,omitempty"`

	// ShapeID names the archetype this agent was built from, and means the
	// agent TRACKS that shape: every field it has not decided for itself is
	// read from the shape at load, so a framework improvement reaches an
	// agent somebody created months ago. Empty means the agent stands alone,
	// which is what every agent built from a brief is and what a tracking
	// agent becomes when its owner detaches it.
	//
	// A copy is the alternative, and it is the one that does not work: the
	// wizard and materializeArchetypeAgent hand out snapshots, so a fix to
	// the research prompt would reach nobody who already had a research
	// agent. See agent_overlay.go.
	ShapeID string `json:"shape_id,omitempty"`

	// OverriddenFields names the json fields this record has decided for
	// itself. It applies to a SEED SHADOW and to a tracking instance alike:
	// loadAgent starts from the framework's record and takes only these
	// fields from here, so a field the user never touched keeps tracking
	// instead of freezing at whatever it held the first time anything wrote a
	// record. See agent_overlay.go.
	OverriddenFields []string `json:"overridden_fields,omitempty"`

	// OverlayRev marks OverriddenFields as authoritative. Zero means a shadow
	// written before overlays existed, whose overrides have to be inferred by
	// diffing it against the seed. It is a marker rather than a bool because
	// gob omits a false bool and a nil slice alike, so an empty list of
	// overrides would otherwise be indistinguishable from a legacy record and
	// every untouched field would refreeze on the next read.
	OverlayRev int `json:"overlay_rev,omitempty"`

	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
}

// (KnowledgeFramingConfig removed — the per-agent free-form facts
// framing collapsed into the MemoryMode enum on AgentRecord. Two
// built-in copy sets cover the actual use cases; custom per-agent
// copy was overkill.)

// ChatSession is one chat thread inside an agent. Messages are the
// orchestrator-user conversation visible to the user; Plans are the
// per-round decomposition snapshots that drove the activity pane.
// Participant identifies one member of a thread (channel). See
// docs/design/channel-model.md: every conversation is a thread; a 1:1 session is
// the case whose only agent participant is the lead. Kind is "human" or
// "agent"; ID is the user (human) or agent id (agent).
type Participant struct {
	Kind string `json:"kind"` // ParticipantHuman | ParticipantAgent
	ID   string `json:"id"`
}

const (
	ParticipantHuman = "human"
	ParticipantAgent = "agent"
)

type ChatSession struct {
	ID       string         `json:"ID"`
	AgentID  string         `json:"-"`
	Title    string         `json:"Title"`
	Messages []ChatMessage  `json:"Messages,omitempty"`
	Plans    []PlanSnapshot `json:"Plans,omitempty"`

	// AutoTitle is the title gohort last gave the session itself. While Title
	// still equals it the name is automatic and can be improved as the
	// conversation goes on (titleDue); a name the user gave differs from it and
	// is never replaced. Empty on sessions from before it existed, which keep
	// the title they have.
	AutoTitle string `json:"auto_title,omitempty"`

	// WorkPlan is the tracked checklist (AgentRecord.WorkPlan), persisted so a
	// plan committed to in one message is still the plan in the next. Nil until
	// the agent sets one. Distinct from Plans above, which is the per-turn
	// plan_set fan-out's history.
	WorkPlan *WorkPlan `json:"work_plan,omitempty"`
	// WorkPlanCard is the card the tracked plan is drawn on. A new plan
	// committed after the last one finished gets a new card (plan_card.go).
	WorkPlanCard string `json:"work_plan_card,omitempty"`

	// Standing is the system prompt's changing blocks (saved facts, working
	// notes, standing activity, available agents, known topics) as this
	// conversation's first turn was given them, by block (memory.go,
	// standingContext). Later turns build the system prompt from these so it
	// does not change under the conversation, and a block that changed goes
	// on the person's message instead. Nil on a session from before it
	// existed: its next turn keeps what it is given, as a new one does.
	Standing map[string]string `json:"-"`

	Created time.Time `json:"Created"`
	LastAt  time.Time `json:"LastAt"`

	// Imported marks a session that came in from a file. Such a session is
	// READ-ONLY: its tool results and replies were produced somewhere else, and
	// replaying them to the model would hand it forged tool output as its own
	// history. Continue carries it forward as quoted text instead
	// (session_artifact.go). Nil on every session made here.
	Imported *ImportedSession `json:"imported,omitempty"`

	// Participants is the thread's membership (channel model — see
	// docs/design/channel-model.md). Stage 1 holds only the single lead agent; the
	// human owner is implicit in the user-scoped db. Additive and not yet read
	// by behavior — it gives Stage 2's shared channels + addressing a place to
	// live so the migration there is mechanical, not a schema change.
	Participants []Participant `json:"Participants,omitempty"`

	// LastSeen is when the user last viewed this session (set on open and
	// after their own turn). A background append — a monitor wake, a
	// standing-agent report, a goal-conversation completion — bumps LastAt
	// but NOT LastSeen, so the session reads unread until reopened. Per-user
	// already (sessions live in the user's db).
	LastSeen time.Time `json:"LastSeen,omitempty"`
	// Unread is computed at list time (LastAt.After(LastSeen)) for the
	// sidebar's unread dot. Not persisted — derived from the two timestamps.
	Unread bool `json:"unread,omitempty"`

	// AppContext scopes a session to whatever the hosting app says it is about —
	// a document, a record, a project. Opaque to orchestrate: it is stored,
	// matched for equality when listing, and never interpreted.
	//
	// Chats embedded in an app are ABOUT something. A guide's co-author, a
	// custom app's workbench: the conversation only makes sense beside the thing
	// it was working on, and a flat per-agent list of every conversation the user
	// ever had with that agent is close to useless — the more the app is used,
	// the worse it gets, because the sessions that matter are buried under the
	// ones about other documents.
	//
	// Set from the send request on the turn that CREATES the session (and
	// back-filled onto a session that has none, so conversations that predate
	// this get scoped the moment they are continued rather than staying
	// unfiled). Not updated afterwards: it records which document a conversation
	// belongs to, not which one happens to be open now.
	AppContext string `json:"AppContext,omitempty"`

	// Incognito marks a "clean room" session (cortex preset): it does NOT inherit
	// the agent's cortex standing context OR its memory/facts, and (write side)
	// does not store facts back. A one-off with no baggage in and nothing out.
	// Set at creation from the request; persisted for the session's life.
	Incognito bool `json:"incognito,omitempty"`

	// AwaitingUserConfirm is set when the previous orchestrator turn
	// ended via ask_user / ask_user_form. The next user message is
	// presumed to be the answer, and gated tools (agent CRUD, etc.)
	// may fire that turn. Reset to false at the END of any turn that
	// did NOT end with ask_user — without this, a smaller model can
	// emit a "Save this?" question as plain text alongside the
	// create_agent call and produce two messages to the user in one
	// turn (the question + the confirmation), with the agent already
	// saved. The runtime gate makes the two-turn flow an invariant.
	// Persisted so the gate survives a restart between asking and
	// answering.
	AwaitingUserConfirm bool `json:"AwaitingUserConfirm,omitempty"`

	// --- phase machine (docs/design/agent-machines.md) ---
	//
	// A session running a machine persists WHERE IT IS between turns.
	// That is the whole difference between a machine and a pipeline, and
	// it needs exactly as much room as AwaitingUserConfirm above: a gate
	// that has to survive a restart to mean anything.
	//
	// MachineID is pinned at session creation rather than read live from
	// the agent, so re-pointing an agent at a different machine reshapes
	// NEW conversations and leaves ones already in flight alone. Phase
	// and MachineState are the cursor (core.MachineCursor) split into
	// two persisted fields; an unknown phase after an edit falls back to
	// the machine's start and keeps the state (see MachineDef.resume).
	MachineID    string       `json:"MachineID,omitempty"`
	Phase        string       `json:"Phase,omitempty"`
	MachineState MachineState `json:"MachineState,omitempty"`
	// MachineLog is the bounded trail of transitions this conversation
	// has taken. The ⚠ breadcrumbs narrate the same events as sentences;
	// this is the structural copy the graph overlay reads, because
	// "which edges has this conversation actually taken" cannot be
	// answered by parsing prose without breaking the first time someone
	// rewords a message.
	MachineLog []PhaseHop `json:"MachineLog,omitempty"`
	// Triage is the diagnose-first gate on a session handed to Builder: what
	// could be at fault, and what Builder has named to fix. Editing is refused
	// until a target is named. Nil on every other session. See
	// builder_triage.go.
	Triage *BuilderTriage `json:"triage,omitempty"`
	// MachineOpening is the cursor's Opening — the words that opened the
	// conversation, written once by the first walk. Without a persisted
	// home the cursor was rebuilt empty every turn and the "written
	// once" guard re-latched onto the CURRENT message, so
	// {original_input} quietly meant "latest input" on every live
	// session — the exact lie its documentation warns about — and a
	// resident prompt placing it changed bytes every turn, re-paying
	// cold prefill.
	MachineOpening string `json:"MachineOpening,omitempty"`

	// OpeningPrompt is a first message the session was created WITH but
	// has not sent yet — the handoff from a surface that knows what the
	// conversation is about (an app that just processed a bundle) into a
	// conversation that does not exist yet.
	//
	// Stored rather than passed as a URL parameter because the chat page
	// is opened by a plain link, and a question long enough to be worth
	// pre-filling is too long to be worth putting in a query string.
	//
	// json:"-" because it is served DELIBERATELY, and only while the
	// session is still empty: see servedSession. Persisting is gob, which
	// ignores json tags, so the field survives regardless.
	OpeningPrompt string `json:"-"`

	// AuthoringAgentID is set when create_agent fires successfully in
	// this session — that agent becomes the implicit "authoring focus"
	// for the rest of the session. create_pipeline_tool /
	// create_temp_tool / create_api_tool calls that omit for_agent
	// auto-default to this agent, so the LLM doesn't have to re-state
	// which agent it's building tools for. Also surfaced in the
	// orchestrator's system prompt as a "## Authoring in progress"
	// section. Cleared when a new session begins; V1 has no explicit
	// "end authoring" — the next session is the natural reset.
	AuthoringAgentID string `json:"AuthoringAgentID,omitempty"`

	// BuildWorkPlan is Builder's build plan while it walks the user
	// through a multi-step authoring flow: set by present_build_plan or
	// ask_user's plan, worked by the mark_step_* tools, graded by
	// report_build_gaps (build_plan_tools.go). The same WorkPlan a
	// tracked plan keeps. Replaced the BuildPlan field, whose own type
	// was dropped; a plan stored under that name is no longer read.
	BuildWorkPlan *WorkPlan `json:"build_work_plan,omitempty"`
	// BuildPlanCard is the card the build plan is drawn on. A plan
	// presented after the last one finished gets a new card (plan_card.go).
	BuildPlanCard string `json:"build_plan_card,omitempty"`

	// AppFolder is the app folder this session last named to app_def
	// ("weather.app"), so run and publish without a dir mean that folder. A
	// build checked out its folder, then called run with no dir and was told
	// to name one.
	AppFolder string `json:"AppFolder,omitempty"`
	// App is the app this session last worked on through app_def, by slug,
	// so an action on one app that names none means that one
	// (appDefWorkingApp). Builder left the id off nine times in three
	// sessions that were each editing one app, and each time was refused.
	App string `json:"app,omitempty"`

	// ActiveSkillIDs is VESTIGIAL — skills are per-turn now (the LLM
	// re-activates each turn it stays in-domain; nothing carries across
	// turns), so this is no longer read or written. Kept only so older
	// stored sessions that have the JSON deserialize cleanly.
	ActiveSkillIDs []string `json:"ActiveSkillIDs,omitempty"`

	// UIBlocks are session-level UI artifacts (show_html panes and any
	// future block-rendered surface) that a tool emitted live as a
	// {kind:"block"} SSE event, upserted by block ID so an updated
	// artifact stays ONE card rather than stacking. The panel replays
	// them through the block-renderer dispatch after the transcript on
	// session load, so an artifact survives reload. The live emission's
	// auto-open hint is NOT persisted — reloading never pops a pane.
	UIBlocks []UIBlock `json:"ui_blocks,omitempty"`
}

// MessageFold is what a folded reply is folded behind (ChatMessage.Folded):
// the line shown in its place, and what led to it, behind an info icon.
type MessageFold struct {
	Line   string `json:"line"`
	Detail string `json:"detail,omitempty"`
}

// MessageMark is the badge described on ChatMessage.Mark.
type MessageMark struct {
	Glyph  string            `json:"glyph"`
	Title  string            `json:"title,omitempty"`
	Action string            `json:"action,omitempty"`
	Data   map[string]string `json:"data,omitempty"`
}

// UIBlock is one persisted UI artifact on a session — the durable half
// of a {kind:"block"} SSE emission. Type names the client-side renderer
// (e.g. "html_artifact"); ID is the block identity used for upserts;
// Title plus ONE of HTML (authored document, sandboxed render) or URL
// (same-origin page preview) are that renderer's payload.
type UIBlock struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
	HTML  string `json:"html,omitempty"`
	URL   string `json:"url,omitempty"`
	// Text is a short secondary line under the title — the link_hint
	// block's note. Distinct from HTML (a full document body).
	Text string `json:"text,omitempty"`
	// DataURLs is the html mode's declared live-data allowlist: the
	// same-origin GET paths the rendered document may fetch through the
	// pane's postMessage bridge (gohort.fetch). Persisted so a replayed
	// artifact keeps exactly the grants it was created with.
	DataURLs []string `json:"data_urls,omitempty"`
	// Data carries renderer-specific string fields that don't warrant
	// their own column (e.g. a credential_setup card's cred_type/grant).
	// Live SSE emissions mirror the same keys under "data" so a replayed
	// block and a live block present identically to the renderer.
	Data map[string]string `json:"data,omitempty"`
	// Resolved settles an ACTIONABLE card durably. A card that asks the
	// user for a decision (set up this credential, approve this config
	// change) used to settle only in the DOM: the click's effect landed
	// on the credential store, the persisted block never changed, and
	// every reload replayed the same card with live buttons — an
	// answered request that reads as still pending forever, and a second
	// click that re-fires an already-applied change.
	//
	// So the answer writes back here, and the note is what the card says
	// on replay in place of its buttons ("Applied — ...", "Dismissed ...").
	// Non-empty means answered; renderers must render settled and offer
	// no controls. Display-only blocks (html_artifact, link_hint) never
	// set it. Written by handleSessionBlockResolve, and derived at load
	// for cards whose subject can also be settled out of band (see
	// settleResolvedBlocks).
	Resolved string `json:"resolved,omitempty"`
	// Plan is a plan card's steps, as last painted (plan_card.go).
	Plan []PlanCardStep `json:"plan,omitempty"`
	// At is when the card was first drawn. A replayed block that has one is
	// put back among the messages at that time instead of after them all.
	At time.Time `json:"at,omitzero"`
}

// PlanCardStep is one row of a plan card, in the fields the
// orchestrate_plan renderer consumes: number (the step's id), title
// (line text), status (pending / in_progress / done / blocked),
// what_to_find (sub-line detail), findings (one-line result after
// step done). A WorkPlan's snapshot is drawn in this shape
// (planCardSteps).
type PlanCardStep struct {
	Number        int    `json:"number"`
	Title         string `json:"title"`
	WhatToFind    string `json:"what_to_find,omitempty"`
	Status        string `json:"status"` // pending | in_progress | done | blocked
	Findings      string `json:"findings,omitempty"`
	BlockedReason string `json:"blocked_reason,omitempty"`
}

// ChatMessage mirrors the conventional {role, content} pair the
// AgentLoopPanel SSE protocol expects in its replay payload, plus
// Created (wall-clock at save time, surfaced as a hover-only
// timestamp in the UI) and an optional Usage payload (assistant
// turns only, persisted so the per-message stats footer survives
// session reload — the SSE flow already emits the same shape live
// via emitStats).
// maxAskStateBytes caps a card answer's stored state: picks and a typed
// line, never a document.
const maxAskStateBytes = 16 << 10

// askStateOf is the card state a send carried, as it is stored: a JSON
// object within maxAskStateBytes, or nil. Anything else is dropped, and
// the answer still stands as the message's text.
func askStateOf(raw json.RawMessage) json.RawMessage {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || len(b) > maxAskStateBytes || b[0] != '{' || !json.Valid(b) {
		return nil
	}
	return append(json.RawMessage(nil), b...)
}

type ChatMessage struct {
	// Fresh marks a message of a turn sent with Fresh on (or incognito): a
	// fold of the thread later takes no facts or graph entries from it.
	Fresh   bool              `json:"fresh,omitempty"`
	Role    string            `json:"role"`
	Content string            `json:"content"`
	Created time.Time         `json:"created,omitempty"`
	Usage   *ChatMessageUsage `json:"usage,omitempty"`
	// Sent is the turn this reply closed as the model last saw it: the
	// person's message with its date stamp and the turn's hints, then every
	// round of calls and results, up to the last request of the turn. The
	// next turn replays it unchanged instead of rebuilding the turn from
	// Content and ToolCalls, so its conversation starts byte for byte as
	// this turn's last request did and the provider's cache reads it
	// (replayHistory). The model's copy only: the thread is drawn from
	// Content and ToolCalls, and the page is never sent it. Nil on turns
	// before it existed and on paths that do not record it, which are
	// rebuilt as before.
	Sent []Message `json:"-"`
	// ToolCalls captures every tool the orchestrator + worker steps
	// fired during this turn. Persisted so the session export gives a
	// full debug trace (live UI shows them via SSE during the turn
	// and they vanish on reload otherwise). Only set on assistant
	// messages — user messages leave this nil.
	ToolCalls []PersistedToolCall `json:"tool_calls,omitempty"`
	// Hidden marks a message that already has a visible record in the
	// PREVIOUS bubble (e.g. an ask_user card whose submitted-state
	// shows the picked options). The replay path skips rendering a
	// bubble for it while the LLM still sees the content in history.
	Hidden bool `json:"hidden,omitempty"`
	// NoteID marks a user message that was a note written mid-turn and
	// picked up by the agent between rounds: the note queue's id, so a page
	// that redraws the thread can tell the stored note from the "picked up"
	// event that names it and does not draw it twice.
	NoteID string `json:"note_id,omitempty"`
	// Block is the card this message was shown as, when it was one (an
	// ask_user card with options, an ask_user_form): the same payload the
	// live stream sent, so a page that redraws the thread draws the card
	// again instead of its placeholder text. Nil for an ordinary message.
	Block map[string]any `json:"block,omitempty"`
	// IntakeValues, when non-empty, marks this user message as the
	// result of submitting the agent's intake form. Map is keyed by
	// field NAME (matches IntakeFormSpec.Name) — labels are derived at
	// render time from the agent's current IntakeForm spec. Stored so
	// re-edit on replayed sessions can rehydrate the form with the
	// original values instead of degrading to text editing.
	IntakeValues map[string]string `json:"intake_values,omitempty"`
	// AskState marks a user message as the answer to the ask card just
	// before it: what was picked and typed on the card, in the card's own
	// shape. The card is the answer on screen, so a page that redraws the
	// thread fills the card in from this and does not draw the message as
	// a bubble of its own. Content still carries the answer as text, which
	// is what the model reads. Kept as the JSON the page sent, never decoded:
	// the session is saved with gob, which refuses the nested interface
	// values a decoded object holds.
	AskState json.RawMessage `json:"ask_state,omitempty"`
	// ReportFrom, when set, marks this assistant message as an automated
	// report from a producer (a standing agent, a monitor) rather than a turn
	// in the back-and-forth. It carries the producer's display name; the UI
	// renders such messages as a distinct card (header = name + fire time, from
	// Created) instead of a normal chat bubble. The body stays clean; the LLM
	// still gets a "[standing agent ...]" context marker prepended at history-
	// build time (see toLLMMessages).
	ReportFrom string `json:"report_from,omitempty"`
	// ReportKind classifies a ReportFrom card so the UI can pick a fitting
	// icon — a channel message from a person reads differently from a scheduled
	// report or a monitor wake. One of: "message" (a channel inbound),
	// "scheduled" (a standing-agent report), "monitor" (an event-monitor wake),
	// "deliverable" (a filed artifact pointer), "result" (the agent's own reply
	// when a background task finished: drawn and read as its own words). Empty
	// falls back to the default (scheduled) icon. The LLM context marker keys
	// off ReportFrom, except on a "result".
	ReportKind string `json:"report_kind,omitempty"`
	// ReportDetail is an optional one-line subtitle for a ReportFrom card,
	// rendered under the name + time header. Carries the secondary context a
	// name alone can't — for a recurring fire, the owning agent + cadence + fire
	// number ("Molt Poster - every 30m - fire 5") so the card says WHICH schedule
	// fired and where it is in its run, not just that something did. Generic:
	// standing agents / monitors may populate it too. Display-only, like
	// ReportFrom/ReportKind — the LLM context marker ignores it.
	ReportDetail string `json:"report_detail,omitempty"`
	// Spoken marks a reply that answers someone who asked by voice and is
	// meant to be heard: a background task's result for a dictated request,
	// which a page that is open and in view reads aloud as it arrives.
	Spoken bool `json:"spoken,omitempty"`
	// Attachments holds ids (not bytes — see core/chat_attachments.go) of the
	// images this message delivered, so a reloaded thread can still show them.
	// Live chat paints attachments off the SSE stream as they arrive and that
	// is all it ever had: reload the page and the picture was gone, and a
	// message posted with nobody watching — a finished background task — had no
	// stream to paint to and was never visible at all.
	//
	// IDs, deliberately: the session record is loaded whole every turn and
	// folded into prompt history, and base64 in it would be paid for on each.
	Attachments []string `json:"attachments,omitempty"`
	// Files is the same for what a message delivered that is not a picture: a
	// song, a video, a document, kept so a reload can still play or offer it.
	Files []deliveredFile `json:"files,omitempty"`
	// Sender names who authored this message, for channel-room transcripts
	// where the session is a multi-party messaging thread: the contact's
	// display name on inbound (user) messages, the bound agent's name on its
	// replies. Lets a GROUP channel render real who-said-what (the session
	// title alone can't, since many contacts share one room). Empty on plain
	// web sessions, where the anonymous you/assistant bubbles are correct.
	Sender string `json:"sender,omitempty"`
	// SenderHandle is the transport's attribution of an inbound message, which
	// the sender cannot choose, kept beside Sender, which they can. Anything
	// that decides by WHO wrote a message reads this one.
	SenderHandle string `json:"sender_handle,omitempty"`

	// Mark is a per-message badge the PANEL renders and the APP defines: a
	// glyph at the head of the message, a tooltip, and a client action on
	// click. Persisted, so a mark applied live is still there when the thread
	// is reopened.
	//
	// Generic by design. core/ui knows a message can carry one; what any
	// particular mark means stays in the app that set it.
	Mark *MessageMark `json:"mark,omitempty"`

	// Retracted, when set, marks an assistant reply the turn took back, and
	// carries the one-line reason shown beside it. The reply is kept rather
	// than deleted: a correction that erased what the model said made it
	// impossible to see what the check objected to. The panel renders it
	// struck through; the model's history carries it with the retraction
	// noted (llmHistoryContent), so a later turn does not re-read it as fact.
	Retracted string `json:"retracted,omitempty"`

	// Corrected, when set, marks an assistant reply a check found premature
	// rather than false (it promised a call it never made, stopped
	// mid-sentence, stated an unchecked note as fact), and carries the
	// one-line reason. The reply after it is the one the check asked for.
	// Kept and shown with its reason, not struck: it said nothing untrue.
	Corrected string `json:"corrected,omitempty"`

	// Folded, when set, keeps an assistant reply on the record but folded
	// behind one line: a reply the one after it replaced, such as a draft the
	// lead's review sent back. Not struck (nothing in it was ruled untrue) and
	// not shown open, because the reply after it says nearly the same and the
	// two read as one answer given twice. The panel shows the line with a
	// control to open the text; the model's history carries it noted as a
	// draft (llmHistoryContent).
	Folded *MessageFold `json:"folded,omitempty"`

	// Label is a short tag shown on the bubble ("Correction"), so a follow-up
	// the framework asked for reads as what it is rather than as a second
	// unexplained answer. Display-only.
	Label string `json:"label,omitempty"`

	// Flag and FlagID are set only on the copy a session load serves: the
	// viewer's own thumbs-up ("up") or thumbs-down ("down") on this reply and
	// its id, so the buttons show it and a second press takes it back. Never
	// stored on the message (reply_flags.go keeps them).
	Flag   string `json:"flag,omitempty"`
	FlagID string `json:"flag_id,omitempty"`
	// FoldBefore marks the first message the agent still sees word for word
	// after a history fold: the page draws the fold above it, where it is.
	// Set on the copy a page is served (markFoldPoint), never stored.
	FoldBefore *foldMark `json:"fold_before,omitempty"`
}

// foldMark is what the fold marker says: how many earlier messages the agent
// now works from as a summary.
type foldMark struct {
	Summarized int `json:"summarized"`
}

// A message's Block holds an ask_user_form's questions as []map[string]any,
// and kvlite encodes through gob, which refuses a concrete type inside an
// interface field until it is registered. Without this, every session that
// ended on a form failed to save ("type not registered for interface") and the
// conversation was lost before its answer arrived.
func init() { gob.Register([]map[string]any{}) }

// PersistedToolCall is agenthost.ToolCall, which apps outside orchestrate use to reach it.
type PersistedToolCall = agenthost.ToolCall

// ChatMessageUsage is the per-assistant-message token / throughput
// snapshot. Field names match the SSE stats event so the UI's
// replay path can hand it straight to renderMessageStats without
// further mapping.
type ChatMessageUsage struct {
	// Model is the model that wrote the message, when the provider said, so a
	// flagged reply can be filed against the model that produced it.
	Model string `json:"model,omitempty"`
	// InputTokens is the WHOLE prompt: uncached plus whatever was served from
	// or written to the cache. The provider reports only the uncached part
	// under that name, which on a cache hit is a handful of tokens and made an
	// expensive turn read as a free one.
	InputTokens      int     `json:"input_tokens,omitempty"`
	CacheReadTokens  int     `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int     `json:"cache_write_tokens,omitempty"`
	OutputTokens     int     `json:"output_tokens,omitempty"`
	ReasoningTokens  int     `json:"reasoning_tokens,omitempty"`
	TokensPerSec     float64 `json:"tokens_per_sec,omitempty"`
	PromptPerSec     float64 `json:"prompt_per_sec,omitempty"`
	ElapsedMs        int64   `json:"elapsed_ms,omitempty"`
	ThinkMs          int64   `json:"think_ms,omitempty"` // time the model spent reasoning across the turn, from its streamed thinking
	WaitMs           int64   `json:"wait_ms,omitempty"` // time the run gave way to people using the model
}

// PlanSnapshot captures the plan as it stood at the end of one user
// round. Replayed on session load so the user can scroll back through
// the activity pane and see what was decided each turn.
type PlanSnapshot struct {
	RoundIndex int        `json:"round_index"`
	Steps      []PlanStep `json:"steps"`
	// Synthetic marks the placeholder plan the runner creates when the
	// orchestrator neither planned nor asked — a single "Respond directly"
	// step that exists so the pipeline still yields a worker output. It is
	// STORED (dropping it would misalign RoundIndex for every later plan)
	// but never rendered: showing a one-step plan for a direct answer is
	// ceremony, and the status line already said "no plan needed".
	Synthetic bool `json:"synthetic,omitempty"`
}

// PlanStep is one item in a plan. Status flips pending → in_progress
// → done as the worker executes each step.
//
// Field roles:
//   - Title         — short step name (1 line), declared by the orchestrator.
//   - Intent        — what the step is LOOKING FOR / aims to accomplish.
//     Visible to the user BEFORE the worker runs so they see
//     what the agent is about to do. Optional.
//   - WorkerBrief   — the SYSTEM PROMPT the worker receives for this step.
//     Authored by the orchestrator at plan time. Specific
//     about what to produce, what tools to prefer, what
//     format to use. Framework prepends rules + memory and
//     appends the tool-use directive automatically — the
//     brief itself should focus on this step's deliverable.
//     Not user-visible. Optional (a fallback is synthesized
//     from title + intent when empty).
//   - Findings      — short summary surfaced inline once the step completes.
//     Derived from the first paragraph of Output when not
//     set explicitly. Optional.
//   - Output        — full worker text. Lives in the collapsible.
//   - BlockedReason — error message when status=blocked.
type PlanStep struct {
	ID          int    `json:"id"`
	Title       string `json:"title"`
	Intent      string `json:"intent,omitempty"`
	WorkerBrief string `json:"worker_brief,omitempty"`
	// Tools is the orchestrator's explicit per-step tool surface.
	// When set, the worker for THIS step sees exactly these tools
	// (intersected with the agent's allowed pool for safety) +
	// framework essentials — no classifier-trim, no surplus. Empty
	// = fall back to the agent's full pool (degraded behavior; the
	// orchestrator should specify when it knows the answer).
	Tools         []string `json:"tools,omitempty"`
	Status        string   `json:"status"` // "pending" | "in_progress" | "done" | "blocked"
	Findings      string   `json:"findings,omitempty"`
	Output        string   `json:"output,omitempty"`
	BlockedReason string   `json:"blocked_reason,omitempty"`
	// appCoder: Builder's code_app step (builder_app_split.go), which writes
	// an app and so gets app_def, a step's catalog otherwise has not. Never
	// set from a plan the model wrote.
	appCoder bool
}

// Plan-step status constants. Strings (not iota) so JSON roundtrips
// readably and the wire shape matches the AgentLoopPanel block payload.
const (
	StepPending    = "pending"
	StepInProgress = "in_progress"
	StepDone       = "done"
	StepBlocked    = "blocked"
)

// IntakeFormSpec is the on-disk shape of an agent's intake form.
// Wrapped in a named type so we can implement UnmarshalJSON to accept
// either the canonical array shape (what the API/clone path posts)
// OR a JSON string carrying that array (what the editor textarea
// posts since FormField type="textarea" returns a string). Empty /
// whitespace string → no intake form, matching the empty-array
// behavior.
type IntakeFormSpec []IntakeField

// UnmarshalJSON accepts either:
//
//   - A JSON array of IntakeField objects (canonical wire shape).
//   - A JSON string containing the array as text (editor textarea).
//   - A JSON null or empty string → no intake form (nil slice).
//
// Anything else is a hard error so a misformed textarea entry surfaces
// to the admin instead of silently dropping their authored fields.
func (f *IntakeFormSpec) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = nil
		return nil
	}
	switch trimmed[0] {
	case '[':
		arr, err := decodeIntakeFields(data)
		if err != nil {
			return err
		}
		*f = arr
		return nil
	case '"':
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = nil
			return nil
		}
		arr, err := decodeIntakeFields([]byte(s))
		if err != nil {
			return fmt.Errorf("intake_form must be a JSON array of field objects: %w", err)
		}
		*f = arr
		return nil
	}
	return fmt.Errorf("intake_form must be an array or a JSON-string array, got %s", string(data))
}

// decodeIntakeFields reads an array of intake fields as the editor and the
// authoring tools send them. The editor's list sends a field's options as one
// comma-separated line and may leave the name blank; options are split, and a
// blank name is made from the label, so a field typed into the list needs
// only what a person thinks of (its label) and still has a key to pack under.
// A field with neither a label nor a name is not a field and is dropped.
func decodeIntakeFields(data []byte) ([]IntakeField, error) {
	var raws []json.RawMessage
	if err := json.Unmarshal(data, &raws); err != nil {
		return nil, err
	}
	out := make([]IntakeField, 0, len(raws))
	for _, r := range raws {
		type plain IntakeField
		var p struct {
			plain
			Options json.RawMessage `json:"options,omitempty"`
		}
		if err := json.Unmarshal(r, &p); err != nil {
			return nil, err
		}
		f := IntakeField(p.plain)
		f.Options = nil
		if opts := bytes.TrimSpace(p.Options); len(opts) > 0 && !bytes.Equal(opts, []byte("null")) {
			if opts[0] == '"' {
				var line string
				if err := json.Unmarshal(opts, &line); err != nil {
					return nil, err
				}
				for _, o := range strings.Split(line, ",") {
					if o = strings.TrimSpace(o); o != "" {
						f.Options = append(f.Options, o)
					}
				}
			} else if err := json.Unmarshal(opts, &f.Options); err != nil {
				return nil, err
			}
		}
		f.Name, f.Label = strings.TrimSpace(f.Name), strings.TrimSpace(f.Label)
		if f.Name == "" {
			f.Name = intakeFieldName(f.Label)
		}
		if f.Name == "" {
			continue
		}
		out = append(out, f)
	}
	return out, nil
}

// intakeFieldName makes a field's key from its label: lowercased, runs of
// anything but letters and digits as one underscore.
func intakeFieldName(label string) string {
	var b strings.Builder
	sep := false
	for _, r := range strings.ToLower(label) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			sep = false
		} else if !sep && b.Len() > 0 {
			b.WriteByte('_')
			sep = true
		}
	}
	return strings.Trim(b.String(), "_")
}

// IntakeField is one field on an agent's IntakeForm. Shape mirrors
// FormField in core/ui but tighter — intake forms are structured
// data collection, not a settings panel.
type IntakeField struct {
	Name        string   `json:"name"`                  // key for the markdown pack ("**<label>:** value")
	Label       string   `json:"label"`                 // user-facing label rendered above the input
	Type        string   `json:"type,omitempty"`        // "text" (default), "textarea", "select", "checklist", "number", "file", "button"
	Placeholder string   `json:"placeholder,omitempty"` // hint shown inside an empty input
	Help        string   `json:"help,omitempty"`        // optional explanatory copy under the input
	Required    bool     `json:"required,omitempty"`    // when true, blank value blocks submit (for checklist: at least one box checked with a non-empty value)
	Options     []string `json:"options,omitempty"`     // for type=select / checklist / button; ignored otherwise. checklist joins selected values comma-separated when packing the intake markdown.
	// Detail maps a BUTTON option value → a question to ask before submitting.
	// A button normally submits the moment it is clicked, which is right for an
	// option that is already the whole answer ("Agent", "App"). It is wrong for
	// one that is only a category: picking "Fix something" sent the words "Fix
	// something" and nothing else, so the agent opened with no target and spent
	// a 50k-token sweep of every agent, monitor, schedule and run guessing what
	// was meant — then asked anyway. Asking first costs one sentence.
	//
	// Options absent from the map keep submitting immediately.
	Detail map[string]string `json:"detail,omitempty"`

	// ShowWhen shows this field only while the expression holds over the
	// answers so far, in the settings forms' ShowWhen grammar ("field",
	// "!field", "field:v1|v2", ";" for and, "||" for or). It turns a flat
	// form into steps: pick an action, then a kind, then the fields that
	// kind needs. A hidden field is neither required nor sent.
	ShowWhen string `json:"show_when,omitempty"`
	// OptionsFrom fetches a select's or a checklist's options instead of
	// listing them: a URL
	// relative to the app, where {field} is replaced by that field's current
	// answer, answering [{value, label}]. Refetched when an answer it names
	// changes, so "Which one?" lists the user's own agents or tools of the
	// kind picked a step earlier.
	OptionsFrom string `json:"options_from,omitempty"`

	// ExclusiveOption, for a checklist, is a first box meaning "none of
	// these, decide for me" ("Let Builder work it out"): ticked while nothing
	// else is, cleared by ticking anything else, and sent like any pick, so
	// leaving the list alone says so in the message instead of saying nothing.
	ExclusiveOption string `json:"exclusive_option,omitempty"`

	AllowOther bool `json:"allow_other,omitempty"` // for type=checklist only. When true, renders an extra "Other:" row with a free-text input. Non-empty text becomes a list value, joined with the other picks ("**Topics:** AI, Healthcare, my custom thing"). Lets the user contribute outside the curated options without forcing the LLM to pre-imagine every answer.
}

// ActionQuotaMap is a per-action 24-hour allowance, stored as a map and
// carried on the wire as "action = N" lines so the editor can present it with
// the ordinary tags control instead of needing a widget of its own.
//
// It reads BOTH forms — the lines a person edits and the object a program
// would send — because an authoring tool writing {"moltbook/create_post": 5}
// is saying exactly the same thing, and refusing that would be pedantry.
type ActionQuotaMap map[string]int

// MarshalJSON emits sorted "action = N" strings. Sorted so a save that
// changes nothing produces no diff.
func (m ActionQuotaMap) MarshalJSON() ([]byte, error) {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, fmt.Sprintf("%s = %d", k, v))
	}
	sort.Strings(out)
	return json.Marshal(out)
}

// UnmarshalJSON accepts the line form, the object form, or null.
func (m *ActionQuotaMap) UnmarshalJSON(b []byte) error {
	*m = ActionQuotaMap{}
	trimmed := strings.TrimSpace(string(b))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if trimmed[0] == '{' {
		var obj map[string]int
		if err := json.Unmarshal(b, &obj); err != nil {
			return err
		}
		for k, v := range obj {
			if k = strings.TrimSpace(k); k != "" && v > 0 {
				(*m)[k] = v
			}
		}
		return nil
	}
	// An array of "action = N" lines (the tags editor, the authoring tools),
	// or of {action, limit} rows (the Access page's list). A line that does
	// not parse is dropped, as it always was. A row is refused instead: it
	// came from a form with a box for each half, so a half left empty is a
	// mistake to show while the form is on screen, not one to save around.
	var items []json.RawMessage
	if err := json.Unmarshal(b, &items); err != nil {
		return err
	}
	for i, item := range items {
		item = bytes.TrimSpace(item)
		if len(item) > 0 && item[0] == '{' {
			var row struct {
				Action string          `json:"action"`
				Limit  json.RawMessage `json:"limit"`
			}
			if err := json.Unmarshal(item, &row); err != nil {
				return err
			}
			name := strings.TrimSpace(row.Action)
			n, ok := quotaRowLimit(row.Limit)
			switch {
			case name == "" && !ok:
				continue // a row nobody filled in
			case name == "":
				return fmt.Errorf("limit %d: name the action it limits", i+1)
			case !ok:
				return fmt.Errorf("limit %d (%s): give how many times a day, a whole number above 0", i+1, name)
			}
			(*m)[name] = n
			continue
		}
		var l string
		if err := json.Unmarshal(item, &l); err != nil {
			return err
		}
		if name, n, ok := parseActionQuotaLine(l); ok {
			(*m)[name] = n
		}
	}
	return nil
}

// quotaRowLimit reads a row's limit: a number, or the text a form's number box
// may send. ok only for a whole number above 0.
func quotaRowLimit(raw json.RawMessage) (int, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || bytes.Equal(raw, []byte(`""`)) {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return 0, false
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return 0, false
		}
		f = v
	}
	if f <= 0 || f != float64(int(f)) {
		return 0, false
	}
	return int(f), true
}

// Rows is the map as the Access page's list edits it: {action, limit} rows,
// sorted by action so the list reads the same on every load.
func (m ActionQuotaMap) Rows() []map[string]any {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, k := range names {
		out = append(out, map[string]any{"action": k, "limit": m[k]})
	}
	return out
}

// parseActionQuotaLine reads one "action = N" entry. A line that does not say
// both an action and a positive number is DROPPED rather than guessed at: a
// half-typed quota that silently became a cap of 1 would be worse than one
// that visibly did not save.
func parseActionQuotaLine(l string) (string, int, bool) {
	l = strings.TrimSpace(l)
	i := strings.LastIndexAny(l, "=:")
	if i <= 0 {
		return "", 0, false
	}
	name := strings.TrimSpace(l[:i])
	n, err := strconv.Atoi(strings.TrimSpace(l[i+1:]))
	if name == "" || err != nil || n <= 0 {
		return "", 0, false
	}
	return name, n, true
}
