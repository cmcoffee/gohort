// Package orchestrate is the Agent Builder. Users define Agents
// (persona + prompts + plan style + tool surface) and chat with them.
// Each agent gets its own chat surface — a split-pane AgentLoopPanel
// showing orchestrator-user conversation on one side and live plan +
// worker activity on the other.
//
// Plan-driven flow per user turn:
//
//  1. Orchestrator (thinking LLM) reads the user message + history,
//     calls plan_set with N step titles.
//  2. Activity pane renders the plan.
//  3. For each step: orchestrator delegates to the worker (no-think
//     LLM); worker output goes to the activity pane; step flips to
//     done.
//  4. Orchestrator composes a synthesis reply for the user.
//
// Plans auto-confirm — no operator pause between steps in Phase 1.
//
// Agents declare an explicit AllowedTools allowlist of worker tool
// names; empty/nil means "use the default pool" (every non-blocked
// chat tool with Read or Network capability). Editor checklist drives
// the allowlist; runner enforces it strictly.
//
// Storage layout (all kvlite-backed):
//
//	orchestrate_agents              — keyed by agent ID
//	orchestrate_sessions:<agent_id> — one bucket per agent, keyed by session ID
//	orchestrate_design_sessions     — Design-with-AI chat history
//	orchestrate_migrations          — per-user one-time migration markers
package orchestrate

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/appagents"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/gohort/core/messaging"
)

func init() {
	app := new(OrchestrateApp)
	RegisterApp(app)
	// Personal preferences hook on /account: the Default agent setting
	// (account_prefs.go). Registered against the same instance so the
	// builder reads T.DB at request time, after startup wires it.
	RegisterAccountSection(AccountSectionEntry{Build: app.accountSection})
	// The temp-tool-approval hook (enableApprovedToolOnSeedChat) is left
	// UNWIRED on purpose. seed-chat now uses AllowedTools=nil (the auto-
	// include sentinel) plus DisabledPersistentTools as the only opt-out,
	// so every newly approved tool appears automatically at runtime and in
	// the Tools modal — there's nothing for an approval hook to persist.
	// The function is kept for its deny-list diagnostic, not registered.
	RegisterRouteStage(RouteStage{
		Key:     "app.orchestrate.orchestrator",
		App:     "/orchestrate",
		Label:   "Agents: Orchestrator (thinking)",
		Default: "worker (thinking)",
		Group:   "Agents",
		Private: true,
	})
	// (No dedicated Builder stage. It carried a "lead" default and duplicated
	// the per-agent "Use Lead model" toggle, which this function's caller then
	// ignored for Builder — two controls, one of them inert. Builder now runs
	// on the worker and escalates through `consult`, or via that toggle on its
	// own agent settings. A stale DB override for the old key is simply never
	// read.)
	RegisterRouteStage(RouteStage{
		Key:   "app.orchestrate.orchestrator.lead",
		App:   "/orchestrate",
		Label: "Agents: Agent reasoning (lead-escalated agents)",
		// Per-agent opt-in: agents with "Use Lead model" enabled route their
		// main reasoning (plan + synthesis) here instead of the worker-locked
		// orchestrator stage. NOT Private, so it can escalate; admin can flip
		// it back to worker as a global ceiling, and it degrades to worker
		// automatically when no lead model is configured. The dispatched
		// plan_set worker phases stay on app.orchestrate.worker regardless.
		//
		// THINKING ON, deliberately. The worker stage this escalates FROM is
		// "worker (thinking)", and while the vocabulary had no lead-with-
		// thinking value, flipping "Use Lead model" silently dropped the
		// explicit thinking flag — so moving an agent to the stronger model
		// stopped asking it to reason, which is backwards. The observed shape
		// was a lead turn that answered in prose and ended at round 2 of 80
		// instead of continuing to call tools.
		Default: "lead (thinking)",
		Group:   "Agents",
	})
	RegisterRouteStage(RouteStage{
		Key:   ConsultRouteKey,
		Label: "Agents: Consultation (one-shot advice)",
		// The inverse of escalating a whole turn: the worker keeps the loop
		// and asks the lead ONE self-contained question — an API's request
		// shape, a wall it has hit three times. The call carries the question
		// and its evidence and nothing else (no tool catalog, no history), so
		// it costs a few thousand tokens rather than the turn's full prompt,
		// and there is no long context for a weaker lead to lose track of.
		// Answering is what leads are reliably good at; acting is where they
		// stall. NOT Private — it must be able to escalate; degrades to worker
		// automatically when no lead is configured.
		Default: "lead",
		Group:   "Agents",
	})
	RegisterRouteStage(RouteStage{
		Key:     "app.orchestrate.worker",
		App:     "/orchestrate",
		Label:   "Agents: Worker (no-think)",
		Default: "worker",
		Group:   "Agents",
		Private: true,
	})
	RegisterRouteStage(RouteStage{
		Key:     "app.orchestrate.consolidator",
		App:     "/orchestrate",
		Label:   "Agents: Memory consolidator (background)",
		Default: "worker",
		Group:   "Agents",
		Private: true,
	})
	RegisterRouteStage(RouteStage{
		Key:     "app.orchestrate.gap_check",
		App:     "/orchestrate",
		Label:   "Agents: Gap detection (post-plan review)",
		Default: "worker (thinking)",
		Group:   "Agents",
		Private: true,
	})
	RegisterRouteStage(RouteStage{
		Key:     "app.orchestrate.suggest",
		App:     "/orchestrate",
		Label:   "Agents: Editor field-suggest",
		Default: "worker",
		Group:   "Agents",
		Private: true,
	})
	RegisterRouteStage(RouteStage{
		Key:     "app.orchestrate.suggest_next",
		App:     "/orchestrate",
		Label:   "Agents: Suggested next message (after each turn)",
		Default: "worker",
		Group:   "Agents",
		Private: true,
	})
	RegisterRouteStage(RouteStage{
		Key:     "app.orchestrate.title",
		App:     "/orchestrate",
		Label:   "Agents: Session title summarizer (background)",
		Default: "worker",
		Group:   "Agents",
		Private: true,
	})
	RegisterRouteStage(RouteStage{
		Key:     "app.orchestrate.mission_summary",
		App:     "/orchestrate",
		Label:   "Agents: Scheduled mission summarizer (background)",
		Default: "worker",
		Group:   "Agents",
		Private: true,
	})
}

// OrchestrateApp is the entry point. Dashboard-only (no CLI Main).
type OrchestrateApp struct {
	AppCore

	// Runs is the in-memory run registry of in-flight + recently-completed
	// agent turns (see runs.go). Lazily initialized on first access
	// via runsRegistry() so handlers don't have to care whether the
	// app was bootstrapped through Init() or a hot-reload path that
	// skipped it.
	runsOnce sync.Once
	runs     *RunRegistry

	// pendingRunners holds, per machine step, a "what does this step's
	// work" kind picked before anything of that kind was (see
	// stepRunner). In memory only: nothing about it is stored.
	pendingRunners sync.Map
}

// runsRegistry returns the lazily-initialized RunRegistry. Goroutine-
// safe; first caller wins, everyone else gets the same instance.
func (T *OrchestrateApp) runsRegistry() *RunRegistry {
	T.runsOnce.Do(func() {
		T.runs = NewRunRegistry()
	})
	return T.runs
}

func (T *OrchestrateApp) Name() string         { return "orchestrate" }
func (T *OrchestrateApp) SystemPrompt() string { return "" }
func (T *OrchestrateApp) Desc() string {
	return "Apps: Agents, define and run plan-driven AI agents."
}

func (T *OrchestrateApp) Init() error { return T.Flags.Parse() }

func (T *OrchestrateApp) Main() error {
	Log("Agents is a dashboard-only app. Start with:\n  gohort serve :8080")
	return nil
}

func (T *OrchestrateApp) WebPath() string { return "/orchestrate" }

// HubTab makes the Agents workbench a member of the shared top-nav hub.
func (T *OrchestrateApp) HubTab() (string, int) { return "Agents", 10 }
func (T *OrchestrateApp) WebName() string       { return "Agents" }
func (T *OrchestrateApp) WebDesc() string {
	return "Build, manage, and dispatch your fleet of AI agents."
}

// WebOrder pins Agents to the top of the dashboard card grid above
// every other app. Lower number = earlier; -1000 leaves room for
// other future "top-of-list" apps without needing to bump this.
func (T *OrchestrateApp) WebOrder() int { return -1000 }

// WebFeatured marks Agents as the primary entry point. Because Agents is a
// hub member it renders inside the "Orchestrator" cluster as an equal-sized
// card (the cluster title carries the grouping), so this flag no longer blows
// it up into a full-width hero — it only WOULD if Agents ever stopped being a
// hub member, in which case it'd hero on its own. Kept to document intent.
func (T *OrchestrateApp) WebFeatured() bool { return true }

// WebRestricted no longer hides this app, and the reasoning it used to carry
// is worth keeping as a record of what changed.
//
// It hid Orchestrate from everybody but administrators, on the posture that
// this is the agent workbench and end users consume the agents an admin
// builds. The rest of the system stopped working that way: a user owns their
// agents alongside their tools, skills, collections and credentials, and the
// sharing model is written in those terms — your tools travel with your agent,
// your key is lent for it, your list decides who holds it. Hiding the app meant
// none of that was reachable by the people it describes.
//
// What was genuinely the deployment's keeps its own gate: the console routes
// in console.go are still adminGated, one at a time, which is the granularity
// this always wanted. A landing-page flag was never the ACL and said so itself.
func (T *OrchestrateApp) WebRestricted(r *http.Request) bool {
	return false
}

// webRestrictedLegacy is the old whole-app rule, kept unused rather than
// deleted so the next person to ask "was this ever admin-only?" finds the
// answer and the reason instead of an absence.
func (T *OrchestrateApp) webRestrictedLegacy(r *http.Request) bool {
	// RequestIsAdmin, not AuthIsAdmin(T.DB, ...). An app's T.DB is
	// global.db.Bucket("orchestrate") — a namespaced substore with no
	// auth table — so the old check found nothing and AuthHasUsers(T.DB)
	// was false for the same reason, short-circuiting the condition
	// before AuthIsAdmin was ever consulted. This gate had never fired.
	//
	// RequestIsAdmin reads AuthDB() and keeps the single-user /
	// auth-disabled case open, which is the property that makes turning
	// it on safe: with no users configured there is no admin to be.
	return !RequestIsAdmin(r)
}

// Routes wires all of orchestrate's surfaces in one place. The chat
// page sits at the root with an agent dropdown that drives the active
// context (servitor's appliance-picker pattern); session URLs carry
// `agent_id` in their query string so switching the picker re-scopes
// the conversation rail.
//
//	/                          — chat page (agent dropdown)
//	/agent/new                 — agent editor (new)
//	/agent/{id}                — agent editor (edit)
//	/api/agents                — list / create
//	/api/agents/{id}           — read / update / delete one
//	/api/agents/{id}/assist    — POST: converse about the whole agent; returns
//	                             a reply plus proposed field changes to accept
//	/api/agents/{id}/clone     — POST: clone into a new agent
//	/api/agents/{id}/export    — GET: download the agent as a portable JSON recipe
//	/api/agents/{id}/facts     — GET/POST: Explicit Memory facts (was /memory)
//	/api/agents/import         — POST: create a new agent from an uploaded recipe
//	/api/agents/suggest        — POST: ✨ per-field AI suggestion for the editor
//	/api/agents/propose        POST: match a typed description to a shape and
//	                           return the agent it would build, before asking
//	                           anything
//	/api/agents/wizard         — POST: guided create (drafts prompt from the brief)
//	/api/machines              — list / create phase machines
//	/api/machines/{id}         — read / replace / delete one (+ /export)
//	/api/machines/import       — POST: create a machine from a recipe
//	/api/machines/new/...      — + New machine: the conversation that makes one
//	/api/sessions              — list (agent_id query param)
//	/api/sessions/{sid}        — load / delete (agent_id query param)
//	/api/send                  — SSE send (agent_id in body)
//	/api/cancel                — abort in-flight round (by ?id=<session>; agent_id optional)
//	/api/confirm               — answer a tool confirm card (POST {id, value})
//	/api/inject                — POST/PATCH/DELETE: mid-flight note queue
func (T *OrchestrateApp) Routes() {
	orchMount = T.WebPrefix() // links.go
	registerAssistantStep()   // getting_started.go
	T.wireRunners()
	T.wireArtifactTypes()
	T.wireSeams()
	T.wireChannelHooks()
	T.wireAgentTools()
	T.wireExternalHooks()
	T.wireWakeAndConsole()
	T.runMigrations()
	T.startBackgroundPasses()
	T.runLateMigrations()
	T.registerHandlers()
}

// wireRunners wires what runs agents on their own: scheduled updates, standing
// agents, a deleted account's data, how notices get out, and publishing.
func (T *OrchestrateApp) wireRunners() {
	// Wire the scheduled-update handler before any session runs —
	// the scheduler fires async so orchRef must be set by the time
	// the loop ticks.
	registerOrchestrateScheduledUpdates(T)
	registerLinkGroups()
	registerParkedSweep()
	registerDoneSweep()
	registerThreadSweep()

	// Wire the standing-agent runner: core owns the schedule + run-ledger;
	// this supplies the agent-execution closure (loads the agent and runs it
	// with a deny-by-default confirm so unattended runs never auto-approve
	// high-consequence tools).
	registerStandingRunner(T)
	// A deleted account's agents, pipelines, machines and schedules: moved
	// to someone or deleted, schedules always stopped (userdata.go).
	RegisterUserDataHandler(&orchUserData{app: T})
	// Notifications are core's: the store, the bell and the preference live
	// there so any app can tell an owner something. What lives here is how the
	// telling gets out, which is the half that knows about bridges.
	registerNoticeTransports(T)
	// Publishing an agent reaches every signed-in user, so it follows the same
	// route apps and tools already do: the owner asks, an administrator
	// approves. See agent_promotion.go.
	registerAgentPromotion(T)
	registerRecipePromotions()
	registerShareProviders()
}

// wireArtifactTypes registers the types this app exports and imports.
func (T *OrchestrateApp) wireArtifactTypes() {
	// Register "agent" as a portable artifact type so agents export/import via
	// the unified bundle (Admin > /api/artifacts/*). Holds the app because
	// agents live in per-user stores (UserDB(T.DB, owner)), not RootDB.
	RegisterAgentArtifactType(T)
	RegisterAgentMemoryArtifactType(T)
	RegisterSessionArtifactType(T)

	// Register "pipeline" alongside it — pipeline defs live in the same
	// per-user stores, and the two types close each other's references: an
	// agent's AttachedPipelines closure needs the pipeline type, a pipeline's
	// agent stages need the agent type.
	RegisterPipelineArtifactType(T)
	RegisterMachineArtifactType(T)
}

// wireSeams hands core and the other apps the lookups only this app can
// answer, because only it can read agent records.
func (T *OrchestrateApp) wireSeams() {
	// Agent-name resolution seam for core-side artifact types: the custom-app
	// recipe normalizes its bound AgentID to the agent's NAME on export (an
	// imported agent is reborn under a fresh ID; only the name survives).
	// Core can't reach the per-user agent store, so orchestrate supplies the
	// resolver.
	// Base store for free functions that must resolve a per-user agent from the
	// SAME store the editor writes to (UserDB(T.DB, owner)) — NOT RootDB, which
	// is a different bucket. Used by the outbound name-tag resolver.
	orchestrateBaseDB = T.DB
	// A channel is its top-level agent's, never a sub-agent's
	// (agent_family.go).
	messaging.ChannelAgentFor = channelAgentFor
	ScheduleAgentFor = scheduleAgentFor
	AgentSourcesFor, SetAgentSource = agentSourcesFor, setAgentSource
	appagents.AgentsWithSource = agentsWithSource
	appagents.CreateUserAgent = createUserAgent
	// Events age out of saved notes and idle open items close, once a day.
	startMemoryLifecycleLoop()
	// Credential → declaring-tools resolver for the admin credential UI (it
	// can't reach agent records itself). Orchestrate scans agents + pools.
	CredentialToolsResolver = credentialTools
	// Fire-path dependency guards: a monitor / standing agent whose agent,
	// credential, or tool vanished is marked broken (paused + kept) instead of
	// firing into the void.
	wireDependencyGuards()
	ResolveAgentNameForExport = func(owner, key string) (string, bool) {
		udb := UserDB(T.DB, owner)
		if udb == nil {
			return "", false
		}
		a, ok := findAgentByNameOrID(udb, owner, key)
		if !ok || strings.TrimSpace(a.Name) == "" {
			return "", false
		}
		return a.Name, true
	}
}

// wireChannelHooks registers what the channel transport and other surfaces call
// into this app for.
func (T *OrchestrateApp) wireChannelHooks() {
	// Channel agent runner: lets the transport (phantom) run a Channel's bound
	// agent on inbound messages (Phase 2). core owns the Channel store + seam;
	// this registers the agent-execution half. See docs/design/channels-and-agents.md.
	registerChannelAgentRunner(T)
	registerMCPAgentHost(T)
	registerAgentPublisher(T)
	registerCredentialPublisher(T)
	registerCredentialReader(T)
	registerAgentNamer(T)
	// Channel wake-rule gatekeeper: the transport calls this before dispatching
	// an inbound, so master (admin) + per-channel rules gate the agent run.
	registerChannelGatekeeper(T)
	// Cross-scope tool enumeration (agent-bundled + session drafts) for
	// surfaces outside this app (Extensions > Tools). Only this app can map
	// agents and sessions to a user.
	registerScopedToolLister(T)
}

// wireAgentTools lets the tool authoring paths reach the tools bundled onto a
// user's agents.
func (T *OrchestrateApp) wireAgentTools() {
	// Authored tools commit onto the requesting agent's record. Wired here
	// because only this app owns agent records.
	AttachToolToAgent = func(db Database, owner, agentID string, t TempTool) error {
		Debug("[orchestrate.tools] attach %q -> agent %s: begin", t.Name, agentID)
		err := bundleAgentToolByID(agentUserDB(db, owner), owner, agentID, t)
		Debug("[orchestrate.tools] attach %q -> agent %s: done (err=%v)", t.Name, agentID, err)
		return err
	}
	// Delete half of the in-place edit pair: drops a tool from the owning
	// agent's record so tool_def delete works on tools bundled to another of
	// the user's agents, not just session/pool copies.
	DetachToolFromAgent = func(db Database, owner, agentID, toolName string) error {
		return unbundleAgentToolByID(agentUserDB(db, owner), owner, agentID, toolName)
	}
	ToolHolders = func(db Database, owner, name string) []string {
		udb := agentUserDB(db, owner)
		p, stored := UserToolByName(udb, owner, name)
		var out []string
		for _, a := range listAgents(udb, owner) {
			has := stored && len(p.ScopeAgents) > 0 && p.ScopedToAgent(a.ID)
			for _, n := range a.AllowedTools {
				has = has || canonicalToolName(n) == name
			}
			if has {
				out = append(out, chFirst(strings.TrimSpace(a.Name), a.ID))
			}
		}
		return out
	}
	// FindUserAgentTool lets Builder's update path resolve a tool that lives on
	// ANOTHER of the user's agents (its own resolver only sees the user-wide pool
	// + its own tools). Flattened namespace: every user tool is ONE row in the
	// unified store; a row with a non-empty ScopeAgents is "agent-bundled".
	// Shared rows (pool semantics) are NOT agent-bundled — the caller's own
	// resolver already sees those, so they report not-found here.
	FindUserAgentTool = func(db Database, owner, name string) (TempTool, string, bool) {
		name = strings.TrimSpace(name)
		if name == "" {
			return TempTool{}, "", false
		}
		p, ok := UserToolByName(agentUserDB(db, owner), owner, name)
		if !ok || len(p.ScopeAgents) == 0 {
			return TempTool{}, "", false
		}
		return p.Tool, p.ScopeAgents[0], true
	}
	// ListUserAgentTools enumerates every tool scoped to any of the user's
	// agents — the collision guard checks proposed names against these so the
	// tool namespace is unique across the whole user, not just per session.
	ListUserAgentTools = func(db Database, owner string) []TempTool {
		udb := agentUserDB(db, owner)
		var out []TempTool
		for _, p := range LoadPersistentTempTools(udb, owner) {
			if len(p.ScopeAgents) > 0 {
				out = append(out, p.Tool)
			}
		}
		return out
	}
	// Confirming a trial tool is the user vouching for it: the tool does not
	// move or change, only the "nobody has looked at this" mark clears. The
	// tool is ONE row in the user's unified store, so the name resolves it
	// directly — agentID no longer picks a per-agent copy.
	ConfirmAgentTool = func(db Database, owner, agentID, toolName string) error {
		udb := agentUserDB(db, owner)
		p, ok := UserToolByName(udb, owner, toolName)
		if !ok {
			return fmt.Errorf("no tool named %q", toolName)
		}
		if !p.Tool.Trial {
			return nil // already confirmed; nothing to do
		}
		t := p.Tool
		t.Trial = false
		t.TrialSince = time.Time{}
		return AdminReconfigureTempTool(udb, owner, t)
	}
}

// wireExternalHooks registers the hooks outside surfaces reach agents through: a
// blocked channel message's transcript, agents as a reference source, a
// reply with no way out, and MCP.
func (T *OrchestrateApp) wireExternalHooks() {
	// Recorded-only mirror: when the gatekeeper BLOCKS an inbound (no wake), the
	// transport calls this to append the message into the bound agent's own
	// transcript, so it shows in the agent's chat and is in-context on the next
	// wake — the agent reads along even while it stays silent.
	registerChannelSilentRecorder(T)
	// Agents as a REFERENCE SOURCE, so any app with a Sources picker can
	// consult one as a knowledge base while drafting — listed beside servitor
	// systems and doc spaces, with no consumer-side code and no import of this
	// package. Unlike a corpus source, its Fetch ASKS: the answer is to the
	// question that was actually asked. See agent_reference_source.go.
	RegisterReferenceSource(agentReferenceSource{app: T})
	// Reply overflow: when a bidirectional channel is bound to a service with no
	// output path, the transport routes the agent's undeliverable reply here — into
	// the agent's cortex feed — instead of stranding it in an outbox nothing drains.
	RegisterChannelOverflow(T.overflowChannelReply)
	// The retired "Reachable over MCP" switch, read for a key from before
	// scoping only (AccountToken.AgentGrant): the value stored on the agent,
	// which nothing sets any more. Reads the owner's own store; seeds resolve
	// to their per-user shadow, and an agent shared with the owner resolves
	// as dispatch resolves it.
	RegisterMCPAgentGate(func(owner, agentID string) bool {
		// Agents live in the orchestrate app's per-user store (UserDB(T.DB, owner)),
		// NOT RootDB — read the SAME store the editor saves to, or every lookup
		// falls back to the in-code seed (MCPExposed=false).
		a, ok := findAgentByNameOrID(UserDB(T.DB, owner), owner, agentID)
		return ok && a.MCPExposed
	})
	// Canonical external resolution for the MCP server: name-or-id → agent ID,
	// only when reachable. mcpserver needs the ID (not the caller's raw string)
	// so its per-app KEY gate can identify app agents.
	T.registerExternalAgentHooks()
	if prevList := ListExternalReachableAgentsFn; prevList != nil {
		ListExternalReachableAgentsFn = func(_ Database, owner string, granted func(string) bool) []ExternalAgentInfo {
			return prevList(T.DB, owner, granted)
		}
	}
	if prevTargets := ListExternalTargetsFn; prevTargets != nil {
		ListExternalTargetsFn = func(_ Database, user string) []ExternalTarget {
			return prevTargets(T.DB, user)
		}
	}
}

// wireWakeAndConsole wires the event monitors that wake an agent, and the channel
// console.
func (T *OrchestrateApp) wireWakeAndConsole() {
	// Wire the event-monitor engine: webhook + poll triggers that WAKE a
	// channel agent (inject into its home thread + run a turn) when something
	// happens. core owns the store + poll schedule; this supplies the waker
	// (run the monitor's WakeAgent on its channel) and the poller (run a
	// checker agent).
	registerOperatorWake(T)

	// Channel console: agents with Channel on (Chat is the primary one) get a
	// channel sidebar — a home-thread row + the fleet/monitor/authorization
	// management box — reusing the agent runtime for chat + the shared core
	// spine for the data panels.
	T.registerConsoleRoutes()
}

// runMigrations runs the one-shot migrations of stored agents and tools. Each
// runs once per deployment through the migration runner, which leaves a
// marker (Admin > Maintenance > Migrations) and logs only a run that changed
// something. They stay until 1.0, so an install that has not seen them yet
// upgrades in one start; then they are deleted together.
//
// Builder needs none: loadAgent rebuilds it from code and the owner's saved
// settings on every read (applyBuilderDeploymentState).
func (T *OrchestrateApp) runMigrations() {
	once := NewMigrationRunner("orchestrate", "")

	// Chat shadows whose AllowedTools were frozen by the old
	// enableApprovedToolOnSeedChat expansion path go back to the default
	// pool, so toolbox-mode tools and other approvals stop being blocked.
	once.Once("seed_chat_frozen_tools:v1", T.migrateSeedChatFrozenAllowedTools)
	// Seed shadows from before overlays are stamped with what they decided.
	once.Once("seed_shadow_overlays:v1", T.migrateSeedShadowOverlays)

	// The retired Operator seed folded into Chat; any per-user shadow of it
	// (record, old operator-thread, side data) goes, so it stops appearing in
	// the agent menu.
	once.Once("drop_legacy_operator:v1", T.dropLegacyOperator)

	// Legacy Mode=="orchestrator" agents become the split Cortex + Fleet
	// flags, so a legacy cortex agent's Fleet flag can be turned off (and the
	// agent published).
	T.migrateLegacyOrchestratorMode()

	// The Author flag is retired. Each agent that held it may hand building
	// to Builder instead (migrateRetiredAuthorFlag).
	T.migrateRetiredAuthorFlag()
	T.migrateOwnAgentCardPaths()
}

// startBackgroundPasses starts the passes that run off the boot path.
func (T *OrchestrateApp) startBackgroundPasses() {
	// Agent-wide working notes were retired for task and link-group notes;
	// each agent's text is kept as a fact (notes_retire.go). Off the boot
	// path: storing a fact can reach the embedder.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				Log("[orchestrate/notes] retire pass panicked: %v", r)
			}
		}()
		T.retireAgentNotes()
	}()

	// Every tool gets a category on its own; the owner's label always wins
	// (tool_autofile.go). Off the boot path: filing asks the worker.
	T.startToolFiling()
}

// runLateMigrations runs the migrations that follow the background passes.
func (T *OrchestrateApp) runLateMigrations() {
	// Channels bound to a sub-agent before that was refused move to its
	// parent, and so do schedules and board posting rights made for one
	// (agent_family.go). Once each, as runMigrations' are; since then a
	// binding lands on the parent as it is saved, and moving an agent under a
	// parent folds all three.
	once := NewMigrationRunner("orchestrate", "")
	once.Once("sub_agent_channels:v1", moveSubAgentChannels)
	once.Once("sub_agent_schedules:v1", moveSubAgentSchedules)
	once.Once("sub_agent_posters:v1", moveSubAgentPosters)

	// One-shot deploy-time grandfather for the global-tool OPT-IN model. Shared
	// tools used to auto-load for everyone; now they load only after a user
	// adopts them. This seeds every EXISTING user's adoption list with the
	// current shared-tool names so nothing they relied on silently disappears.
	// Guarded by a deployment marker; users created afterward start empty.
	T.migrateGlobalToolAdoption()

	// One-shot fact-store migration. Walks core_facts rows and
	// converts the old keyed shape ({Namespace, Key, Value, ...})
	// to the new flat shape ({Namespace, ID, Note, Created}),
	// deduping similar entries on the way. Idempotent — flat
	// rows are skipped. Runs per-user (each user's fact store
	// lives in their per-user sub-DB).
	if authDB := AuthDB(); authDB != nil {
		for _, u := range AuthListUsers(authDB) {
			if udb := UserDB(T.DB, u.Username); udb != nil {
				MigrateLegacyFactStore(udb)
			}
		}
	}
}

// registerHandlers registers the app's HTTP routes.
func (T *OrchestrateApp) registerHandlers() {
	// These routes are USER-scoped, not administrator-only.
	//
	// Every one of them used to be wrapped in an admin gate, on the posture
	// that administrators build agents and end users consume them. The rest of
	// the system moved past that: a user owns their agents, their tools, their
	// skills, their collections and their credentials, and this session's
	// sharing model is written in those terms throughout — your tools travel
	// with your agent, your key is lent for it, your list decides who has it.
	// The gate meant none of that was reachable by the people it describes. A
	// user could build a tool in Extensions and a collection in Knowledge, and
	// then not the agent that would use either.
	//
	// Nothing is loosened by taking it off, because the gate was never what
	// kept people apart. Every handler behind these routes resolves the SESSION
	// user and reads that user's own store: RequireUser for the identity,
	// UserDB/loadAgent for what exists, and an owner check on each write path
	// (patchAgent's "not your agent", agentEditRefusal, collectionWriteRefusal).
	// Checked one at a time before this was removed, and pinned by
	// TestUserScopedRoutesResolveASessionUser so a route added later cannot
	// land here without that property.
	//
	// adminGated remains for anything that is genuinely the deployment's
	// rather than one person's; nothing in this list qualified.
	T.HandleFunc("/", T.handleRoot)
	T.HandleFunc("/agent/", T.handleAgentPage)

	T.registerAgentRoutes()
	// Candidate user list for the agent-page "Share with users" ACLPicker (peer
	// sharing). Any authenticated user may share their own agent.
	T.HandleFunc("/api/user-candidates", jsonapi.Get(T.DB, T.handleUserCandidates))
	// Agent-centric tier-2 credential scoping — which of the user's granted
	// credentials this agent may use (writes AgentRecord.DisabledCredentials).
	T.HandleFunc("/api/agent-access", jsonapi.Get(T.DB, T.handleAgentAccess))
	// One tool's standing decisions, written from the access page through the
	// same setters the Permissions page uses. See agent_access_tools.go.
	T.HandleFunc("/api/agent-access/tool", jsonapi.Methods{"PATCH": jsonapi.Patch(T.DB, T.handleAgentAccessTool), "POST": jsonapi.Post(T.DB, T.handleAgentAccessTool)}.Serve)
	T.HandleFunc("/api/agent-access/handoff", jsonapi.Post(T.DB, T.handleAgentAccessHandoff))
	// People outside gohort (outside_people.go): each owner's on their
	// agent's Access page, every owner's for an administrator (/all). The
	// per-person routes check owner-or-admin on the person itself.
	T.HandleFunc("/api/outside-people", jsonapi.Get(T.DB, T.handleOutsidePeople))
	T.HandleFunc("/api/outside-people/all", jsonapi.Get(T.DB, T.handleAllOutsidePeople, T.adminOpt()))
	T.HandleFunc("/api/outside-people/notes", jsonapi.Get(T.DB, T.handleOutsidePersonNotes))
	T.HandleFunc("/api/outside-people/conversations", jsonapi.Get(T.DB, T.handleOutsidePersonConversations))
	T.HandleFunc("/api/outside-people/conversation", jsonapi.Get(T.DB, T.handleOutsidePersonConversation))
	T.HandleFunc("/api/outside-people/clear", jsonapi.Post(T.DB, T.handleOutsidePersonClear))
	T.HandleFunc("/api/outside-people/delete", jsonapi.Post(T.DB, T.handleOutsidePersonDelete))
	T.HandleFunc("/api/agent-credentials", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.agentCredentialsGet),
		"POST": jsonapi.Post(T.DB, T.agentCredentialsSave),
	}.Serve)
	// Per-tool scope pills (Tools modal): Global + per-agent toggles.
	T.HandleFunc("/api/tool-scope", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.toolScopeGet),
		"POST": jsonapi.Post(T.DB, T.toolScopeSet),
	}.Serve)
	// Per-tool ask-before-every-call flag, the other property of the tool
	// record the Tools modal edits. See tool_confirm_http.go.
	T.HandleFunc("/api/tool-confirm", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.toolConfirmGet),
		"POST": jsonapi.Post(T.DB, T.toolConfirmSet),
	}.Serve)
	// Grouped agent-picker options (Built-in / Conversation Agents / Specialized
	// Agents / per-app) so the client rebuilds the dropdown with the SAME
	// separators the initial paint used — a group-less /api/agents rebuild
	// collapsed them to Built-in/Custom after every Builder action.
	T.HandleFunc("/api/agent-options", jsonapi.Get(T.DB, T.handleAgentPickerOptions))
	T.HandleFunc("/api/capabilities", jsonapi.Get(T.DB, T.handleAgentCapabilities))
	T.HandleFunc("/api/channels", jsonapi.Methods{
		"GET":    jsonapi.Get(T.DB, T.channelsList),
		"DELETE": jsonapi.Delete(T.DB, T.channelDelete),
		"POST":   jsonapi.Post(T.DB, T.channelSave),
	}.Serve)
	T.HandleFunc("/api/channel-sources", jsonapi.Get(T.DB, T.channelSources))
	T.HandleFunc("/api/channel-chats", jsonapi.Get(T.DB, T.channelChats))
	T.HandleFunc("/api/channel-chat-preview", jsonapi.Get(T.DB, T.channelChatPreview))
	T.HandleFunc("/api/agents/import", T.handleAgentImport)
	T.HandleFunc("/api/agents/suggest", T.handleAgentSuggest)
	// Guided create: drafts the prompt from the wizard brief, saves,
	// and echoes the new record for the redirect into the editor.
	T.HandleFunc("/api/agents/wizard", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.handleAgentWizardStart),
		"POST": jsonapi.Post(T.DB, T.handleAgentWizard),
	}.Serve)
	T.HandleFunc("/api/agents/propose", jsonapi.Post(T.DB, T.handleAgentPropose))
	// Per-user Default agent preference (surfaced on /account via the
	// account-section registry — account_prefs.go).
	T.HandleFunc("/api/ask-owner", T.askOwnerByID())
	T.HandleFunc("/api/default-agent", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.defaultAgentGet),
		"POST": jsonapi.Post(T.DB, T.defaultAgentSave),
	}.Serve)
	// Per-session diagnostics trail (session_diag.go) — the ⚠ affordance.
	T.HandleFunc("/api/session-diag", jsonapi.Get(T.DB, T.handleSessionDiag))
	// The suggested next message (session_suggest.go).
	T.HandleFunc("/api/session-suggest", jsonapi.Get(T.DB, T.handleSessionSuggest))
	// Collections are NOT admin-only, and were. A collection belongs to the
	// user who made it, apps/knowledge is the surface ordinary people manage
	// theirs from, and every one of these handlers already resolves by the
	// session user: RequireUser for the identity, LoadCollection for what they
	// may see, collectionWriteRefusal for what they may change. The admin gate
	// on top of that protected nothing and broke the whole Knowledge app for
	// anybody who is not an administrator — every call it makes comes here,
	// so a user opening it got "Agents is admin-only" and an empty page.
	//
	// The gate exists for the WORKBENCH beside these: agent CRUD, prompts,
	// tool allowlists, memory pruning. Those keep it.
	T.HandleFunc("/api/collections", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.collectionsList),
		"POST": jsonapi.Post(T.DB, T.collectionCreate),
	}.Serve)
	T.registerCollectionRoutes()
	// Runs interrupted by a restart resume (pipeline_runs.go); registered
	// with the routes so they exist before the queue is restored.
	T.registerRunRestores()
	// The pipeline as a page (pipeline_page.go): what it is made of,
	// read in the order it runs.
	T.HandleFunc("/pipeline", T.handlePipelinePage)
	T.HandleFunc("/api/pipelines", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.pipelinesList),
		"POST": jsonapi.Post(T.DB, T.pipelineCreate),
	}.Serve)
	// More-specific path wins over /api/pipelines/ in Go's ServeMux, so
	// import gets its own handler without colliding with the per-id
	// routes (get/put/delete/export/run) in handlePipelineOne.
	T.HandleFunc("/api/pipelines/import", T.handlePipelineImport)
	T.registerPipelineRoutes()
	// Phase machines (machines_http.go, docs/design/agent-machines.md). Same
	// route shape as pipelines, minus /run — a machine only runs inside a
	// session, so there is nothing to invoke from here.
	// The machine editor as a page (machine_page.go). Registered before
	// the /api routes for readability only — the mux matches on longest
	// prefix, not on order.
	T.HandleFunc("/machine", T.handleMachinePage)
	T.HandleFunc("/api/bulletins", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.bulletinsList),
		"POST": jsonapi.Post(T.DB, T.bulletinCreate, jsonapi.MaxBody(1<<16)),
	}.Serve)
	T.registerBulletinRoutes()
	T.HandleFunc("/api/machines", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.machinesList),
		"POST": jsonapi.Post(T.DB, T.machineCreate),
	}.Serve)
	// Feeds the chat toolbar's status pill with the session's current phase.
	T.HandleFunc("/api/session-status", jsonapi.Get(T.DB, T.handleSessionStatus))
	// The pill's drawer: the cursor laid out for a reader, and the two owner
	// levers (move the phase, clear the blackboard). machine_session_state.go.
	T.HandleFunc("/api/session-state", jsonapi.Get(T.DB, T.handleSessionState))
	T.HandleFunc("/api/session-phases", jsonapi.Get(T.DB, T.handleSessionPhases))
	T.HandleFunc("/api/session-phase", jsonapi.Post(T.DB, T.handleSessionPhase))
	T.HandleFunc("/api/session-state-clear", jsonapi.Post(T.DB, T.handleSessionStateClear))
	// The context view for a thread that has folded (session_context.go).
	T.HandleFunc("/api/session-context", jsonapi.Get(T.DB, T.handleSessionContext))
	T.HandleFunc("/api/machines/import", T.handleMachineImport)
	T.registerMachineRoutes()
	// The Sources picker (reference_picker.go) — cross-app reference
	// sources attached to one agent. Its own endpoint rather than the
	// agent record's field because the record stores objects and a chip
	// picker submits scalars.
	T.HandleFunc("/api/reference-sources", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.referenceSourcesGet),
		"POST": jsonapi.Post(T.DB, T.referenceSourcesSave),
	}.Serve)
	T.HandleFunc("/api/skills/list", jsonapi.Get(T.DB, T.handleSkillsList))
	T.HandleFunc("/api/sessions", jsonapi.Get(T.DB, T.handleSessionList))
	T.HandleFunc("/api/threads", jsonapi.Get(T.DB, T.handleThreadList))
	// More specific than /api/sessions/, so it wins the mux's longest-prefix
	// match and never reaches handleSessionOne as a session id.
	T.HandleFunc("/api/sessions/start", jsonapi.Post(T.DB, T.handleSessionStart))
	T.registerSessionRoutes()
	// Live options for an intake form's select (IntakeField.OptionsFrom).
	T.HandleFunc("/api/intake/options", jsonapi.Get(T.DB, T.handleIntakeOptions))
	T.HandleFunc("/api/send", T.handleSendRouter)
	T.HandleFunc("/api/cancel", jsonapi.Post(T.DB, T.cancelOwnTurn))
	T.HandleFunc("/api/confirm", jsonapi.Post(T.DB, T.answerToolConfirm))
	T.HandleFunc("/api/approvals/answer", jsonapi.Post(T.DB, T.handleApprovalAnswer))
	T.HandleFunc("/api/approvals/answer-all", jsonapi.Post(T.DB, T.handleApprovalAnswerAll))
	T.HandleFunc("/api/approvals/review", jsonapi.Get(T.DB, T.handleKeptCardReview))
	T.HandleFunc("/api/inject", T.injectRoute())
	T.HandleFunc("/api/redirect", jsonapi.Post(T.DB, T.redirectTurn))
	// Delivered attachments, so a reloaded thread still shows its pictures —
	// and so a message posted with nobody watching can show one at all.
	T.HandleFunc("/api/attachment", T.handleAttachment)
	// A tool call the framework judges too slow to hold a turn open runs as a
	// detached task instead. core decides; this supplies the run + delivery.
	T.installTaskRunner()
	// A person's answer to a message sent from a conversation goes back to it
	// (reply_relay.go), whatever their own thread does with it.
	messaging.RegisterInboundWatcher(T.relayReply)
	// Operator event webhook — PUBLIC (the unguessable per-monitor token is the
	// credential), so it bypasses cookie auth. External watchers POST here to
	// wake the Operator. Registered ungated + as a public path.
	T.HandleFunc("/api/operator/event/", T.handleOperatorEvent)
	RegisterPublicPath(T.WebPath() + "/api/operator/event/")
	// A watcher may also reach it through a peer relay (a peer_relay
	// connector), for an instance that can only dial out. It qualifies the way
	// the Bridges doors do: a third party pushes to it, and the per-monitor
	// token checks that third party here.
	RegisterRelayablePath(T.WebPath() + "/api/operator/event/")
	// Dictation on the chat page: the transcriber is told the name of the
	// agent picked there, from the user's own store.
	chatPrefix := T.WebPath() + "/"
	media.RegisterDictationNames(func(p media.DictationPage) []string {
		if !strings.HasPrefix(p.Path, chatPrefix) {
			return nil
		}
		return []string{ownAgentName(p.User, p.Fields["agent_id"])}
	})
	// Run-registry endpoints (see runs.go / runs_http.go) — let a
	// reconnecting client discover and resume the in-flight stream
	// for a session after disconnect.
	T.HandleFunc("/api/runs/active", T.runsActiveRoute())
	T.HandleFunc("/api/runs/", T.handleRunsDispatch)
	T.HandleFunc("/api/settings/private", T.privateModeGetRoute())
	T.HandleFunc("/api/settings/private/set", T.privateModeSetRoute())
	T.HandleFunc("/api/settings/memory", T.memoryModeGetRoute())
	T.HandleFunc("/api/settings/memory/set", T.memoryModeSetRoute())
}

// adminGated wraps an http.HandlerFunc so non-admin requests get a
// 403 before the handler ever runs. Single-user / auth-disabled
// deployments bypass the gate (no admin concept). Matches the
// WebRestricted policy above so the landing page and direct URL
// access can't disagree.
func (T *OrchestrateApp) adminGated(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !RequestIsAdmin(r) {
			// What is left behind this gate is a view ACROSS owners — the
			// bridges table lists every user's. A user's own agents, runs,
			// monitors and approvals are not here any more; each of those
			// handlers resolves the session user and reads that user's own
			// store, which is what decides who sees what.
			//
			// Says what this particular thing is, and where the reader's
			// own agents are. The old wording — "Agents is admin-only" —
			// was both wrong now and useless then: it told somebody what
			// they were not, in an app they had just been sent to.
			http.Error(w, "That is an administrator's view across every user's agents. Your own are on the Agents page.", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

// adminGatedWrite is adminGated for STATE-CHANGING console actions: it adds a
// method guard that rejects safe methods (GET/HEAD/OPTIONS). Console action
// endpoints are query-param driven, so without this a cross-site top-level GET
// could trigger them — SameSite=Lax still sends the session cookie on such GETs,
// and the core AuthMiddleware Origin check only covers non-safe methods. The UI
// already calls these with POST/DELETE (see page_chat.go action buttons), so the
// guard is invisible to legitimate use; cross-site POST/DELETE is separately
// blocked by the Origin check. Use for every console route that mutates.
func (T *OrchestrateApp) adminGatedWrite(h http.HandlerFunc) http.HandlerFunc {
	return T.adminGated(func(w http.ResponseWriter, r *http.Request) {
		if !IsStateChangingMethod(r.Method) {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h(w, r)
	})
}

// adminOnlyOpt is the check requireAdmin made before these routes were
// jsonapi handlers: a signed-in user (401 without one), and an administrator
// (403 "admin only"), before the body is read.
func (T *OrchestrateApp) adminOnlyOpt() jsonapi.Option {
	return jsonapi.Authorize(func(w http.ResponseWriter, r *http.Request) bool {
		if _, _, ok := RequireUser(w, r, T.DB); !ok {
			return false
		}
		if !RequestIsAdmin(r) {
			http.Error(w, "admin only", http.StatusForbidden)
			return false
		}
		return true
	})
}

// adminOpt is adminGated as a jsonapi gate: the same refusal, before the
// handler runs.
func (T *OrchestrateApp) adminOpt() jsonapi.Option {
	return jsonapi.Authorize(func(w http.ResponseWriter, r *http.Request) bool {
		if !RequestIsAdmin(r) {
			http.Error(w, "That is an administrator's view across every user's agents. Your own are on the Agents page.", http.StatusForbidden)
			return false
		}
		return true
	})
}

// handleRoot routes the bare prefix (e.g. "/orchestrate/") to the
// chat page and 404s anything else under "/" that fell through to
// the catch-all.
func (T *OrchestrateApp) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	T.handleChatPage(w, r)
}

// registerExternalAgentHooks binds the cross-app agent hooks to THIS app's
// store. Extracted so it can be exercised directly: the failure it fixes is
// invisible from inside orchestrate — every one of these reads correctly when
// the caller happens to be orchestrate itself, and returns an empty world when
// it is anyone else.
func (T *OrchestrateApp) registerExternalAgentHooks() {
	// These three are called by OTHER apps — the MCP server, the account page —
	// each of which passes ITS OWN store, because that is the store it has.
	// Agents live in orchestrate's per-user store, so every one of them was
	// reading an empty bucket: pass 1 of listAgents found nothing, only in-code
	// seeds and app agents survived, and a user's own agent was invisible and
	// unreachable no matter what its key listed. The
	// comment on the agent gate above says exactly this; these three predate it
	// and never got the treatment.
	//
	// Rebound here, where T.DB is the right store, and the passed db is ignored
	// rather than removed from the signature: callers hold it legitimately for
	// their own data, and nothing about the call site tells them it is wrong
	// for this one.
	ResolveExternalAgentFn = func(_ Database, owner, key string, granted func(canonical string) bool) (string, bool) {
		return ResolveExternalAgentGranted(T.DB, owner, key, granted)
	}
	if prevList := ListExternalReachableAgentsFn; prevList != nil {
		ListExternalReachableAgentsFn = func(_ Database, owner string, granted func(string) bool) []ExternalAgentInfo {
			return prevList(T.DB, owner, granted)
		}
	}
	if prevTargets := ListExternalTargetsFn; prevTargets != nil {
		ListExternalTargetsFn = func(_ Database, user string) []ExternalTarget {
			return prevTargets(T.DB, user)
		}
	}
	// And the agent host itself: other apps run agents and look them up
	// through agenthost rather than by importing this package, which they
	// reach here, with T.DB open (agent_host.go).
	agenthost.Register(T)
}

// stateChangingOnly is adminGatedWrite's method guard WITHOUT the admin check.
//
// Console action endpoints are query-param driven, so a cross-site top-level
// GET could otherwise trigger one: SameSite=Lax still sends the session cookie
// on such a GET, and core's Origin check only covers non-safe methods. That
// reasoning has nothing to do with being an administrator, and it survived the
// gate coming off the user-scoped actions — taking both away together would
// have dropped a CSRF guard while meaning to drop an ACL.
func (T *OrchestrateApp) stateChangingOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !IsStateChangingMethod(r.Method) {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h(w, r)
	}
}
