package orchestrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/prompts"
)

// runPlan asks the orchestrator (thinking LLM) to decide its next
// move. The orchestrator picks ONE of three tools:
//
//   - respond_directly(text): reply to the user without spinning up
//     a worker or synthesis call. For chitchat, acknowledgements,
//     and questions the orchestrator can answer from its own
//     knowledge with confidence. One LLM round total.
//   - plan_set(steps): commit to a plan; runner executes each step.
//   - ask_user(question): pause and ask the user for clarification
//     before planning. The runner short-circuits, surfaces the
//     question as an assistant message, and waits for the user's
//     next turn before re-entering the planning round.
//
// Return contract: (steps, question, directReply, err). At most one
// of (steps, question, directReply) is non-empty.
//   - directReply non-empty → emit as the reply, end the round.
//   - steps non-empty → proceed with the plan.
//   - question non-empty → relay to user, end the round.
//   - all empty → orchestrator chose no tool. Caller substitutes a
//     one-step "Respond" plan so the flow still produces a reply.

// planRun is one orchestrator turn. runPlan was a single 1,800-line function
// whose closures shared all of this as locals; the locals are fields now so
// each phase of the turn is a method, and the callbacks the agent loop fires
// (stream, step, round start, settle, retract) are methods on the same value.
// One per runPlan call, never reused — the fields are the turn's live state.
type planRun struct {
	t    *chatTurn
	msgs []ChatMessage
	// exactTools holds the turn to the agent's own tools (appAgentExactTools):
	// set while the catalog is built, and read again by the loop config so
	// nothing outside the catalog arrives mid-turn.
	exactTools bool
	// telem is fed by onStepHandler and summarized when runPlan exits:
	// rounds used, tool-call breakdown, dup-args fingerprinting and the exit
	// reason, so budget-tuning and drift-pattern questions have data to
	// look at.
	telem *turnTelemetry
	// stamp marks this turn's tool tests and app verifies in the build
	// ledger with the model that ran them (build_ledger.go).
	stamp *buildStamper

	// Prompt. triggerMsg is the newest user message, hoisted because the
	// phase machine runs ON it before there is a persona to put its findings
	// into, and the trigger hints read it too. sys is the byte-stable system
	// prompt; turnContext is the message-dependent tail that goes on the LAST
	// user message instead (see assemblePrompt for the cache reason). facts is
	// the same slice the prompt was built from — UncheckedClaims judges that
	// slice, not a second read of the store.
	triggerMsg  string
	mach        turnMachine
	sys         string
	turnContext string
	facts       []MemoryFact
	// activity is the standing-activity block (cortexContextBlock), held
	// aside while sys is assembled and put LAST, as the loop starts. It
	// changes with every report that arrives; in the middle it put a new
	// prefix on everything after it (half of a scheduled run's 65k system
	// prompt prefilled again each run, by the prefix watch).
	activity string

	// orchCtx is the orchestrator's child context. A control tool cancels it
	// to stop the agent loop after the current round while t.ctx stays live;
	// the captured state below is dispatched after the loop returns.
	orchCtx    context.Context
	cancelOrch context.CancelFunc
	maxSteps   int

	// Captured by the control-tool handlers (plan_set, ask_user,
	// ask_user_form) and dispatched by finish.
	capturedSteps     []PlanStep
	capturedQuest     string
	capturedOptions   []string
	capturedMulti     bool
	capturedFormSteps []map[string]any
	capturedReply     string
	// withheldLeadIn is prose a tool round streamed and the length guard took
	// back, kept so the turn can put it back if the guard's bet does not pay.
	// withheldID is the bubble it was taken from, where it goes back.
	withheldLeadIn string
	withheldID     string

	// plan_set fixation guard: a Qwen failure mode is re-submitting a
	// rejected (single-step / vacuous) plan_set round after round, ignoring
	// the "use respond_directly" feedback. Count rejections; once we hit
	// planSetDropThreshold, RoundToolFilter drops plan_set from the catalog
	// for the rest of the turn so the model is FORCED off it.
	// forceNoThinkAfterReject makes the round right after a rejection skip
	// thinking — the model was burning 24k-token budgets deliberating itself
	// back into the same plan_set. Single-threaded per turn (handler + round
	// hooks run in the loop goroutine), so no locking needed.
	planSetRejects          int
	forceNoThinkAfterReject bool
	// leadPlansOn: this turn the lead plans and steps work (runner_lead_plans.go);
	// delegable is what was taken off the lead for the steps.
	leadPlansOn bool
	delegable   []AgentToolDef
	// compactRequested: set by the compact_context tool when the LLM wants
	// to proactively shed verbose tool-result bodies it's done with (e.g. a
	// smoke-test report). Consumed by the RoundCompactNow hook, which forces
	// an aggressive history compaction on the next round.
	compactRequested bool

	// The tool session and the catalog the model receives.
	sess     *ToolSession
	allTools []AgentToolDef
	sessID   string

	// Routing, and the keepalive that spans the loop.
	stopKeepalive func()
	tierPin       LLMTier
	routeKey      string
	think         bool

	// Per-round bubbles: each agent-loop round that streams text gets its own
	// assistant bubble, finalized at the round boundary by onStepHandler.
	// Tool-only rounds (no streamed content) don't materialize a bubble.
	// lastFinalizedID/Text track the MOST RECENT finalized bubble so the
	// post-loop captured-text dispatch can avoid emitting a duplicate when
	// the LLM streamed the same text it then passed to ask_user. The match is
	// near-duplicate against the last bubble only, NOT substring-over-all-
	// bubbles — that dropped a short reply whenever it happened to be a
	// substring of a larger earlier block. Dropping a reply is far worse than
	// an occasional double.
	//
	// lastFinalizedText is written by EVERY branch that puts a bubble on
	// screen, including the lead-in finalize; lastFinalizedID only by the
	// ones that finalize an answer, since it also places the stats footer.
	//
	// holdStream: agents with an OUTPUT guardrail (pre_output/periodic) must
	// not paint tokens live — a blocked reply would flash on screen before
	// the verdict exists. Buffer silently and paint the whole bubble at round
	// close, AFTER the guardrail has passed it (paintHeldBubble); a blocked
	// round is retracted having shown nothing. streamFreshBubble tracks
	// whether THIS round's bubble was minted here (so paint must open it) vs
	// adopted from a tool bubble already on screen (paint only appends).
	streamMsgID       string
	streamedBuf       strings.Builder
	lastFinalizedID   string
	lastFinalizedText string
	// lastCorrectedID is the bubble the last correction marked, so a dropped
	// follow-up can take the mark back (correctRound with no reason).
	lastCorrectedID   string
	holdStream        bool
	streamFreshBubble bool
	// nextLabel is the label the loop asked for on the next answer bubble
	// (AgentLoopConfig.LabelNextRound), consumed by the first one finalized.
	nextLabel string
	// produced: what this turn has run a deliverable producer for, tracked
	// live off the step callback. Read by the phantom-delivery guard, which
	// has to answer "was this turn making a picture?" while the loop is still
	// running — long before the transcript the after-the-fact backstop reads.
	produced *deliveryWatch
	// bgSent: background results delivered on this session while the turn
	// runs, by a wake turn of their own (background_deliveries.go). They count
	// as delivered for this turn's checks, and the model is told once.
	bgSent *backgroundDeliveryWatch

	// Round budget (initRoundCaps): maxR is a stretch, the round check-ins
	// grant stretches while the turn is getting somewhere, and
	// absoluteCeiling is the loop's hard MaxRounds behind them; roundCounter
	// paces the notes.
	maxR, absoluteCeiling int
	roundCounter          int
	checkins              *roundCheckins

	// The loop's input and outcome.
	llmMsgs   []Message
	inputGate func() FirstRoundVerdict // the pre_input check, run alongside round 1
	relay     string                   // a machine step's reply_with, sent in place of a model turn
	userSaid  string
	// standing is the conversation's kept system-prompt blocks this turn
	// (keepStanding); nil without a session.
	standing  *standingContext
	orchStart time.Time
	resp      *Response
	loopErr   error

	// cat is the catalog build in progress; see buildCatalog.
	cat catalogState
}

// planSetDropThreshold is how many plan_set rejections in one turn drop the
// tool from the catalog (see planRun.planSetRejects).
const planSetDropThreshold = 2

func (t *chatTurn) newPlanRun(msgs []ChatMessage) *planRun {
	// holdStream: held for an output guardrail, or for the lead's review;
	// either way the reply is shown whole once it has been passed.
	pr := &planRun{
		t:          t,
		msgs:       msgs,
		telem:      newTurnTelemetry(),
		stamp:      newBuildStamper(t.chatSessionID()),
		maxSteps:   resolveMaxPlanSteps(t.agent),
		holdStream: agentHasOutputGuardrail(t.agent) || t.reviewsReplies(),
		produced:   new(deliveryWatch),
		bgSent:     watchBackgroundDeliveries(t.chatSessionID()),
	}
	t.beforeReview = pr.openHeldBubble
	pr.orchCtx, pr.cancelOrch = context.WithCancel(t.ctx)
	return pr
}

// runPlan is the orchestrator round: assemble the prompt and the catalog, run
// the agent loop with the control tools that end it, then dispatch whatever
// the loop captured. Each phase is a method on planRun; this is the order
// they run in and the defers that bracket them.
func (t *chatTurn) runPlan(msgs []ChatMessage) (steps []PlanStep, question, directReply string, err error) {
	pr := t.newPlanRun(msgs)
	// A to-do list left open closes with the turn (work_plan.go).
	defer t.endTodo()
	// Telemetry summary at function exit; see planRun.telem.
	defer func() {
		softCap := resolveMaxWorkerRounds(t.agent)
		hardCap := softCap
		if pr.checkins != nil {
			hardCap = pr.checkins.budget()
		}
		exitReason := classifyOrchestratorExit(
			err,
			pr.telem.rounds, softCap,
			directReply != "",
			question != "",
			len(steps) > 0,
			t.ctx.Err() != nil,
		)
		label := "orchestrate.orch"
		Log("%s", pr.telem.summary(label, softCap, hardCap, exitReason)+" agent="+t.agent.ID)
		addMeasuredRounds(t.chatSessionID(), pr.telem.rounds)
		if line := pr.telem.toolCallSummary(label); line != "" {
			Log("%s", line)
		}
		// Churn is a user-visible outcome, not just a log line — route it
		// to the ⚠ trail so the person who saw the turn go wrong can see
		// WHY without reading server logs.
		if kind, detail, ok := pr.telem.churnDiag(); ok {
			t.turnDiag(kind, detail)
		}
	}()

	timedDo(t.prep, "prompt", pr.assemblePrompt)
	// Closes over t.machine, not pr.mach: change_phase may have moved the
	// turn somewhere else since, and the handoff belongs to the phase that
	// actually ended the turn.
	defer func() { t.completeMachine(t.machine) }()
	defer pr.cancelOrch()

	Debug("[orchestrate.orch] runPlan: building tool session")
	endSess := t.prep.step("tool session")
	pr.sess = t.newToolSession()
	endSess()
	// A live send: the person who typed it is waiting for the reply, which a
	// silence may not drop (fires, dispatches and channel turns stay free to).
	pr.sess.PersonWaiting = t.prep != nil
	// Persist any managed-workspace switch this inline turn performs so
	// the next step/turn's session lands in the same workspace.
	defer t.captureActiveWorkspace(pr.sess)
	if err := pr.buildCatalog(); err != nil {
		return nil, "", "", err
	}
	pr.resolveRouting()
	pr.initRoundCaps()
	pr.prepareMessages()
	pr.runLoop()
	return pr.finish()
}

func (pr *planRun) assemblePrompt() {
	t := pr.t
	// Assembly order matters — LLMs weight more-recent prompt
	// content heavier. We want the agent's persona to be the most
	// authoritative directive, so the universal "How this round
	// works" framework block goes BEFORE the persona, not after.
	// Agents with detailed phased personas (Builder) skip the
	// universal block entirely — their persona governs the rhythm.
	persona := t.gatedPersona(t.agent.OrchestratorPrompt)
	// The newest user message, hoisted above the persona because the phase
	// machine needs it: a decompose phase runs ON this message, before
	// there is a persona to put its findings into. Also feeds the trigger
	// hints further down, which is where it used to be computed.
	pr.triggerMsg = ""
	for i := len(pr.msgs) - 1; i >= 0; i-- {
		if pr.msgs[i].Role == "user" {
			pr.triggerMsg = pr.msgs[i].Content
			break
		}
	}
	// What a job this turn starts answers (ToolSession.Request). A wake's
	// message is the framework's note, not anything the person asked.
	t.request = pr.triggerMsg
	if isTaskWake(t.request) {
		t.request = ""
	}
	// Session-resident phase machine (machine.go, docs/design/agent-machines.md).
	// Walks any transient phases at the head of this turn and returns the
	// phase that owns the reply. Inert — and free — for an agent with no
	// machine, which is every agent unless its author picked one.
	//
	// The phase layer goes AFTER the persona for the same reason the
	// round-shape preamble goes before it: recency weights, and the phase
	// is the most authoritative instruction in the turn. It is also
	// byte-stable across a resident run, so it costs no cache.
	t.machineToolList = machineToolNotes(pr.sess)
	endMach := t.prep.step("machine")
	pr.mach = t.enterMachine(pr.triggerMsg)
	endMach()
	t.emitMachineTrace() // the steps it walked, as chips, before the reply streams
	// The round-shape preamble goes above the persona, once the step is known,
	// so it names only the ways out this turn has (see roundShapePreamble).
	if !isBuilderAgent(t.agent.ID) {
		persona = roundShapePreamble(resolveMaxPlanSteps(t.agent), pr.mach.offers("ask_user"), pr.offersPlanSet()) + persona
	}
	persona += pr.mach.Block()
	// Incognito (clean-room) session: inherit NOTHING — no memory facts and no
	// cortex standing context. A one-off with no baggage. Connected sessions
	// (the default) get both.
	// facts() and operatingNotes() each enforce incognito themselves, so this
	// turn gets the clean room without a second copy of the rule here — and so
	// do the worker and synthesis prompts, which this function cannot reach.
	// The flag is still read below, where the cortex standing context is a
	// separate inheritance this session also severs.
	incognito := t.cleanRoom() // Fresh too: the cortex block is what arrived before
	pr.facts = t.facts()
	notes := t.operatingNotes()
	// The conversation keeps its changing blocks as they were at its start;
	// a change goes on this turn's message (prepareMessages).
	pr.standing = keepStanding(t.session)
	pr.sys = prependAgentContextKept(persona, t.agent, pr.facts, notes, pr.standing)
	// Cortex awareness injection — recent STANDING context (received channel
	// messages, monitor fires) as read-only background so the agent greets you
	// already aware. Concise live-read; empty when nothing's recent. Cross-session
	// FACT continuity rides memory, not this. Two cases:
	//
	//   - Normal (owner/admin): a NON-cortex session seeds from the agent's real
	//     cortex in the caller's own namespace; the cortex's OWN thread skips it
	//     (it already holds these messages).
	//
	//   - Granted user (non-owner): runs in their OWN namespace, whose cortex is
	//     blank — so seeding from t.udb gives them nothing. Inject the OWNER's
	//     real cortex read-only, so they get the agent that "knows the things"
	//     without ever reaching the thread itself (the dashboard exposes no cortex
	//     thread at all). No opt-in: publishing the agent + granting access IS the
	//     consent to share its standing awareness. Skipped for seed agents (no
	//     single owner namespace).
	if !incognito && t.agent.Cortex && t.session != nil {
		// "Granting access IS the consent" held while nobody could say
		// otherwise. It is still the default, and now the owner can say
		// otherwise: readsOwnerCortex is that sentence plus their switch. See
		// memory_scope.go for why the answer differs per layer.
		switch {
		case t.readsOwnerCortex():
			if odb := UserDB(t.app.DB, t.memoryUnderlay()); odb != nil {
				pr.activity = pr.standing.block(standingActivity, cortexContextBlock(odb, t.agent.ID))
				t.cortexReports = cortexContextLines(odb, t.agent.ID)
			}
		case t.session.ID != cortexSessionID(t.agent.ID) && t.ownLayerShared(defaultShareCortex):
			pr.activity = pr.standing.block(standingActivity, cortexContextBlock(t.udb, t.agent.ID))
			t.cortexReports = cortexContextLines(t.udb, t.agent.ID)
		}
	}
	// The tracked plan, as it is stored. Kept like the blocks above, so a
	// change to it, or its last copy falling out of the history window,
	// puts it on the person's message again (conversationPlanBlock).
	if t.agent.WorkPlan && t.session != nil {
		if block := pr.standing.block(standingPlan, conversationPlanBlock(t.session.WorkPlan)); block != "" {
			pr.sys += "\n\n" + block
		}
	}
	// (credentialFirstGuidance is Builder-persona territory now: the
	// credential-draft tools were pulled from the non-Builder catalog — see the
	// tool-count note at the tool_def append below — so the 4K guidance block
	// that taught every agent how to use them left with them. Builder carries
	// the equivalent doctrine in its own persona.)
	// Any skill the LLM activated mid-turn via activate_skill is
	// re-injected here as well — the orchestrator round sees the
	// skill via the tool result in conversation history naturally,
	// but a fresh prompt build (e.g. round-2 re-entry after a
	// catalog change) wouldn't carry that history forward without
	// this anchor.
	// Triggered skills: inject the instructions of any allowed skill whose
	// triggers match this turn (deterministic — framework decides by
	// trigger match, not the LLM). No-op when none match.
	// Per-turn, MESSAGE-DEPENDENT content (triggered-skill instructions +
	// skill/agent trigger hints) is collected into turnContext and appended
	// to the LAST user message below — deliberately NOT spliced into the
	// system prompt. Message-varying text in the sys prefix changes the
	// prefix every turn, which forces a full KV-cache re-prefill on the
	// recurrent/hybrid worker model (the orchestrate turn-latency bug: every
	// turn re-prefilled ~16k instead of reusing the cached prefix). Keeping
	// sys byte-stable lets turns 2+ reuse the prefix; the hints also belong
	// next to the user message (highest salience) per their own design intent.
	t.conditionMsg = pr.triggerMsg
	// A conditional skill the turn matches is checked NOW, so the first
	// round's prompt carries it (or why it does not apply):
	// renderTriggeredSkills below renders every delivered skill and every
	// verdict, these included.
	t.checkConditionalSkills(pr.triggerMsg)
	pr.turnContext = t.renderTriggeredSkills()
	// full instructions for skills already consulted
	pr.turnContext += t.renderSkillTriggerHints(pr.triggerMsg)
	// soft nudge for skills whose triggers matched
	// ("Available skills" block moved into appendAgentCapabilityBlocks below, so
	// the channel/dispatch path renders the same set — do NOT re-append here or
	// it doubles.)
	// "Available agents" block — lists the user's OTHER agents so
	// the host LLM knows what specialists exist and can dispatch to
	// them via agents(action="run", agent=..., message=...). Without
	// this block the LLM has to call agents(action="list") to
	// discover them, which it almost never does speculatively.
	// Not in a step that leaves agents out: "delegate first" with no way to
	// delegate is an instruction to reach for nothing.
	if pr.mach.offers("agents") {
		pr.sys += pr.standing.block(standingAgents, t.renderAvailableAgentsBlock()+t.renderBuilderUnreachableBlock())
	}
	// Per-turn dispatch nudge: when this turn matches an agent's triggers,
	// hint "dispatch to it FIRST" right after the catalog — the salient,
	// turn-specific signal the static block alone doesn't provide. Soft;
	// the model still decides. No-op when no agent's triggers match.
	pr.turnContext += t.renderAgentTriggerHints(pr.triggerMsg)
	// see turnContext note above — appended to user msg, not sys
	// Recall hints: a cheap scored-pointer nudge toward the agent's own
	// knowledge corpus (opt-in per agent), so it pulls relevant material with
	// knowledge_search instead of missing it. Pointers only, next to the message
	// — no chunk bodies injected. No-op when off or nothing scores high enough.
	pr.turnContext += t.renderRecallHints(pr.triggerMsg)
	// Active dispatch threads: remind the host of agents it already
	// delegated to THIS session so a follow-up re-dispatches instead of
	// being answered inline (the host's own history hides the delegation,
	// and a generic follow-up won't re-match the agent's triggers). Near
	// the user message for salience, like the trigger hint. No-op when no
	// dispatch thread is open this session.
	pr.turnContext += t.renderActiveDispatchThreads()
	// Builder-only: list the user's existing persistent custom tools
	// as READ-ONLY awareness. They're hidden from Builder's executable
	// catalog (see newToolSession's isBuilderAgent skip) — this block
	// is how Builder still knows what exists. No-op for every other
	// agent.
	pr.sys += t.renderBuilderExistingToolsBlock()
	pr.sys += t.renderBuilderAppModeBlock()
	// "Known topics" block — lists the snake_case slugs this
	// (user, agent) has already used so the LLM reuses them when
	// calling memory_save / memory_search instead of minting near-
	// duplicates ("ssh_keys" vs "sshkey" vs "ssh-keys"). Replaces
	// the per-turn topic auto-classifier — now the LLM picks.
	pr.sys += pr.standing.block(standingTopics, t.renderKnownTopicsBlock())
	// ("Available knowledge collections" block unmounted alongside
	// dispatch_to_worker — there's no LLM-facing tool that
	// references collections by ID right now, so advertising them
	// would only confuse the LLM. Collections still surface via
	// agent.AttachedCollections → knowledge_search and skill.AttachedCollections → knowledge_search.)
	// Append a "search order" stub when the agent has both a knowledge
	// store AND web tools in its catalog. Without it, many models
	// default to web_search for any question they're unsure about,
	// even when the agent's own corpus has the answer. The stub
	// reorders that default: knowledge first, web only as fallback.
	// Per-agent capability guidance (plan guidance, available-skills, search-order,
	// pre-mortem) — routed through the SHARED assembler so the exact same set
	// reaches the channel/dispatch path too (see appendAgentCapabilityBlocks).
	// Each block self-gates on agent config; kept here (after the other blocks)
	// so it's the single source both surfaces share.
	// Not for an agent held to exactly its own tools: these describe the
	// framework's tools and planning (plan_set, request_build, skills), which
	// its catalog will not carry, and a block naming a tool it lacks is an
	// instruction to reach for nothing.
	//
	// A machine step that narrows its tools gets the blocks a run with nobody
	// to plan or ask with gets: How to decide, clarifying questions, plan_set
	// and working honestly are a chat's guidance, for a step whose author
	// already said what it does and with what.
	if !appAgentExactTools(t.agent.ID) {
		pr.sys = appendAgentCapabilityBlocks(pr.sys, t.agent, t.udb, t.user, turnShape{chat: !pr.mach.narrows(), surface: surfaceWeb, offers: pr.mach.offers})
	}
}

// offersPlanSet reports whether this turn's catalog carries plan_set: not for
// an agent on a tracked work plan (it holds that group instead), one held to
// exact tools that did not list it, or a machine step that leaves it out.
func (pr *planRun) offersPlanSet() bool {
	t := pr.t
	if t.agent.WorkPlan || !pr.mach.offers("plan_set") {
		return false
	}
	if appAgentExactTools(t.agent.ID) {
		return slices.Contains(t.agent.AllowedTools, "plan_set")
	}
	return true
}

func (pr *planRun) planSetToolDef() AgentToolDef {
	t := pr.t
	stepBudget := fmt.Sprintf("up to %d step%s", pr.maxSteps, plural(pr.maxSteps))
	return AgentToolDef{
		Tool: Tool{
			Name:        "plan_set",
			Description: fmt.Sprintf("Commit to a multi-step plan for this turn. Each step is {title, intent, worker_brief}; the framework spins up a fresh focused worker LLM per step. Use ONLY when the turn genuinely needs decomposition (research with multiple branches, layered analysis, complex multi-tool workflows). For single-tool turns CALL THE TOOL DIRECTLY (you have web_search, fetch_url, calculate, etc.) instead of going through plan_set: it's much faster. **MINIMUM 2 STEPS**: a 1-step plan is wasteful (planner + worker + synthesis for what would be one inline call); the handler rejects it. Budget: %s.", stepBudget),
			Parameters: map[string]ToolParam{
				"steps": {
					Type:        "array",
					Description: fmt.Sprintf("Ordered list of steps, %s. Each step is an object with title, intent, and worker_brief. The brief is the worker LLM's system prompt for that step.", stepBudget),
					Items: &ToolParam{
						Type: "object",
						Properties: map[string]ToolParam{
							"title":        {Type: "string", Description: "Short step name (1 line)."},
							"intent":       {Type: "string", Description: "One-sentence statement of what this step is looking for or aims to produce. Shown to the user BEFORE the worker runs."},
							"worker_brief": {Type: "string", Description: "The SYSTEM PROMPT the worker LLM gets for this step. 2-5 sentences. Be specific about what to produce, output format, and what to avoid. The framework auto-injects available tools + agent rules; you don't need to repeat them. **Always end the brief with: \"Lead your final response with ONE concrete sentence summarizing what you accomplished, that line surfaces on the plan card as the step's outcome. Then write the details underneath.\"** Workers that lead with process narration (\"I searched for X...\") leave the user with a misleading status line; leading with the outcome (\"Found 3 candidate Foundation cast updates from Apple TV's October press release.\") makes the plan card honest. NOT visible to the user."},
							"tools": {
								Type:        "array",
								Description: rewriteMemoryToolNames("Explicit tool surface for THIS step's worker: tight list of tool names the worker actually needs to complete the brief. Pick from the tools currently in YOUR catalog (the worker can't access tools you don't see). Be tight: 2-5 names is typical; one tool is common when the step is a focused lookup. The knowledge/memory tools and agents are always appended for the worker: don't list them. The worker has NO plan_set and NO ask_user, so the brief must stand on its own: fold any clarification the step needs into the brief up front. If you're unsure which tools the worker needs, list none and the worker gets the agent's default pool (broader catalog, more LLM cognitive load)."),
								Items:       &ToolParam{Type: "string"},
							},
						},
						Required: []string{"title", "worker_brief"},
					},
				},
			},
			Required: []string{"steps"},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			steps := parsePlanSteps(args["steps"], pr.maxSteps)
			// 1-step minimum on Builder; 2-step minimum elsewhere.
			//
			// The general rationale for ≥2 stands for research /
			// chat: a 1-step plan_set wraps planner+worker+synthesis
			// around what should be one inline call, and the model
			// has the inline tool available anyway. But Builder's
			// orchestrator catalog deliberately EXCLUDES the
			// workhorses (create_agent, add_tool, tool_def — see
			// builderAuthoringTools), so Builder has no "do it
			// inline" path. A genuine single-step authoring task
			// ("create this one tool") is forced through plan_set,
			// and a hard ≥2 here would loop into the rejection-then-
			// improvise bypass that motivated this whole change.
			minSteps := 2
			if isBuilderAgent(t.agent.ID) || pr.leadPlansOn {
				// A planning lead has no inline path either: its one-tool
				// job is a one-step plan.
				minSteps = 1
			}
			if len(steps) < minSteps {
				pr.planSetRejects++
				pr.forceNoThinkAfterReject = true
				return "", fmt.Errorf("plan_set requires at least %d step(s) (got %d). For a single tool call, invoke the tool directly inline: plan_set's planner+worker+synthesis overhead is only worth it for genuinely multi-step work", minSteps, len(steps))
			}
			// Reject vacuous plans — steps whose intent is "just
			// respond" or "summarize and reply" with no actual work.
			// These show up when the LLM wraps a respond_directly in
			// plan_set ceremony instead of calling respond_directly
			// inline. The whole point of plan_set is to gather info
			// across multiple workers; if every step is a synthesis
			// step, the plan adds no value.
			if vacuous := looksLikeVacuousPlan(steps); vacuous != "" {
				pr.planSetRejects++
				pr.forceNoThinkAfterReject = true
				return "", fmt.Errorf("plan_set rejected: %s. For a turn that needs no tool work, just write the answer as your reply text: there is no reply tool. plan_set is for genuinely multi-step research / decomposition", vacuous)
			}
			pr.capturedSteps = steps
			pr.cancelOrch()
			return fmt.Sprintf("Plan committed (%d step%s); the worker pipeline will now execute it.", len(pr.capturedSteps), plural(len(pr.capturedSteps))), nil
		},
	}
}

func (pr *planRun) askUserToolDef() AgentToolDef {
	t := pr.t
	return AgentToolDef{
		Tool: Tool{
			Name:        "ask_user",
			Description: "Pause and ask the user a clarifying question. Use whenever GUESSING is the alternative, not when SEARCHING is: 2+ plausible matches you'd be picking between arbitrarily, a choice between meaningfully different approaches, personal info only they have, or an ambiguity no tool could resolve. Don't ask for what you could look up. **DEFAULT TO `options`** whenever the answer space is bounded (one tap beats typing), and never write the choices into the question TEXT instead; without `options` this renders as plain chat text, no card and no buttons. For multi-step builds, pass `plan` to paint a checklist card above the question.",
			Parameters: map[string]ToolParam{
				"question": {
					Type:        "string",
					Description: "Singular. The question to ask the user, in plain text. Field name is 'question' (NOT 'questions'). If you need to ask multiple things, you can include several questions in this one string, but multi-step clarifications work better via ask_user_form.",
				},
				"options": {
					Type:        "array",
					Description: "**STRONGLY PREFERRED whenever the answer has natural choices.** Array of STRINGS, one label each (options=[\"yes\", \"edit\", \"no\"]), not a count, not a number, not a JSON-encoded string. Renders radios (checkboxes when multi=true) plus an Other row the user can type in, added for you: never write an \"Other\" option yourself. Labels 1-4 words, 8 max. Omit only for genuinely open-ended typed answers.",
					Items:       &ToolParam{Type: "string"},
				},
				"multi": {
					Type:        "boolean",
					Description: "When true (and options is non-empty), the user can select multiple options. When false, single-select (radios). Default false. Ignored when options is empty.",
				},
				"plan": {
					Type:        "array",
					Description: "Optional build-plan steps, rendered as a checklist above the question. Array of OBJECTS with 'title' and optional 'detail': e.g. [{\"title\":\"Create agent shell\",\"detail\":\"create_agent\"},{\"title\":\"Add search tool\",\"detail\":\"add_tool(mode=api)\"}]. Not a count, not a list of numbers, not a string. Later authoring calls flip rows to ✓.",
					Items: &ToolParam{
						Type: "object",
						Properties: map[string]ToolParam{
							"title":  {Type: "string", Description: "Required. One-line step title shown in the checklist."},
							"detail": {Type: "string", Description: "Optional one-line detail under the title (tool name + key args)."},
						},
						Required: []string{"title"},
					},
				},
			},
			Required: []string{"question"},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			// Several questions, each with its own choices, are a form sent to
			// this tool: drawn as the form ask_user_form would draw, where read
			// as one question they reached the person as raw JSON
			// (askFormSteps).
			if steps := askFormSteps(args); len(steps) > 0 {
				pr.capturedFormSteps = steps
				pr.cancelOrch()
				return fmt.Sprintf("Form relayed to the user (%d step%s); the framework will wait for their reply.", len(steps), plural(len(steps))), nil
			}
			// The question under "question" or the "questions" smaller models
			// type for it, and the choices under any near-miss key, or after
			// the question when it came as a list (askQuestionArgs): reading
			// only the documented shapes turned a multiple-choice question
			// into raw JSON with the choices gone.
			quest, options := askQuestionArgs(args)
			multi, _ := args["multi"].(bool)
			// Choices announced and none sent: multi says pick several, and
			// there is nothing to pick. Relayed, the person got "Two things
			// before I let it run unattended." with neither thing, and the
			// turn ended waiting on an answer to nothing. Refused, the agent
			// sends the choices while it still has them.
			if multi && len(options) == 0 {
				t.turnDiag("ask-choices-missing", "The agent asked with multi=true and no options; nothing was shown and it was asked to send the choices.")
				return "", errors.New("nothing was shown: multi is true but options is empty, so the person would get a question with nothing to pick. Send the choices as options=[...], use ask_user_form for several questions, or drop multi for a typed answer")
			}
			pr.capturedQuest, pr.capturedOptions = quest, options
			pr.capturedMulti = multi
			// If plan is provided, set up the build-plan state + emit
			// the orchestrate_plan SSE block before the ask card lands.
			// Lets Builder make ONE tool call at Phase 2 end instead of
			// two (present_build_plan + ask_user) — the failure mode
			// where Builder skipped present_build_plan and then
			// mark_step_done called against nothing.
			// It gets the same execution-budget grant present_build_plan
			// gives (startBuildPlan): this path is the canonical one-call
			// Phase-2 shape, and without the grant the build competes with
			// whatever exploration already spent the round cap.
			if raw, ok := args["plan"]; ok && raw != nil && t.session != nil {
				if titles, details, _ := buildPlanArg(raw); len(titles) > 0 {
					t.startBuildPlan(titles, details, " via ask_user")
				}
			}
			pr.cancelOrch()
			return "Question relayed to the user; the framework will wait for their reply.", nil
		},
	}
}

func (pr *planRun) askUserFormToolDef() AgentToolDef {
	t := pr.t
	return AgentToolDef{
		Tool: Tool{
			Name:        "ask_user_form",
			Description: "Pause and collect SEVERAL pieces of info from the user in one pass. Two shapes, depending on whether you need CHOICES or typed ENTRY:\n• CHOICES: each step has discrete options (e.g. language + deployment target + timeline): the user clicks through them one at a time. PREFER this over a single ask_user with a numbered list in the question text.\n• ENTRY FIELDS: give a step a type (\"text\", \"number\", \"textarea\", \"select\", \"password\") when the user must TYPE a specific value, an API base URL, a key, a count, an endpoint. Any step with a type turns the whole thing into a single FORM: every field shows at once with one Submit, instead of a step-through. Mix freely: a select field with options plus text/number fields. For ONE question, use ask_user instead.",
			Parameters: map[string]ToolParam{
				"steps": {
					Type:        "array",
					Description: "Ordered list of steps. A CHOICE step is {question, options?, multi?}; an ENTRY-FIELD step is {question, type, placeholder?, options? (for select)}. Keep it short; 2-6 steps is the sweet spot. As soon as ANY step has a type, the client renders all steps at once as a form.",
					Items: &ToolParam{
						Type: "object",
						Properties: map[string]ToolParam{
							"question": {Type: "string", Description: "The question or field LABEL shown for this step."},
							"type": {
								Type:        "string",
								Enum:        []string{"text", "number", "textarea", "select", "password"},
								Description: "Optional. Set this to make the step a typed ENTRY field: \"text\" (one line), \"number\", \"textarea\" (multi-line), \"select\" (dropdown built from options), or \"password\" (masked, for secrets/keys). Omit for a plain choice/open step. Any typed step switches the form to all-fields-at-once with one Submit.",
							},
							"options": {
								Type:        "array",
								Description: "Choices for this step. For a choice step the user sees checkboxes (multi) or radios (single) plus an Other row to type in, added for you (never write an \"Other\" option yourself); for a type=select step these are the dropdown values. Array of strings.",
								Items:       &ToolParam{Type: "string"},
							},
							"placeholder": {Type: "string", Description: "Optional hint text inside an entry field (type=text/number/textarea/password), e.g. \"https://api.example.com\"."},
							"multi":       {Type: "boolean", Description: "Choice steps only: when true (and options is non-empty), multiple options can be picked. Default false."},
						},
						Required: []string{"question"},
					},
				},
			},
			Required: []string{"steps"},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			raw, _ := args["steps"]
			// Smaller models wrap the array in fallback shapes: a
			// JSON-encoded string, or a bare single step object. Coerce
			// both so the form renders instead of arriving stepless.
			if s, ok := raw.(string); ok {
				var arr []any
				if err := json.Unmarshal([]byte(strings.TrimSpace(s)), &arr); err == nil {
					raw = arr
				} else {
					var one map[string]any
					if uerr := json.Unmarshal([]byte(strings.TrimSpace(s)), &one); uerr == nil {
						raw = []any{one}
					} else {
						// Refused, not relayed. This used to fall through to an
						// empty form: the tool said "relayed", the turn ended,
						// and the person was left with a form that asked nothing
						// while the agent waited for their answer.
						t.turnDiag("form-steps-unusable", fmt.Sprintf("The agent's form arrived as text that is not valid JSON (%v); it was asked to send it again.", err))
						return "", fmt.Errorf("nothing was shown: steps arrived as a string that is not valid JSON (%v). Send steps as an ARRAY of objects, not a string: [{\"question\": \"...\", \"options\": [\"...\"]}]", err)
					}
				}
			}
			if m, ok := raw.(map[string]any); ok {
				raw = []any{m}
			}
			var steps []map[string]any
			switch v := raw.(type) {
			case []any:
				for _, x := range v {
					if m, ok := x.(map[string]any); ok {
						step, warn := normalizeFormStep(m)
						if warn != "" {
							t.turnDiag("form-step-degraded", warn)
						}
						steps = append(steps, step)
					} else {
						// Diagnostic breadcrumb — a discarded step used to
						// vanish without trace, making "the form is missing a
						// question" impossible to attribute afterward.
						Debug("[orchestrate.ask_form] discarding non-object step: %.200v", x)
						t.turnDiag("form-step-discarded", fmt.Sprintf("A form step the agent authored was discarded (not an object): %.200v", x))
					}
				}
			case []map[string]any:
				for _, m := range v {
					step, warn := normalizeFormStep(m)
					if warn != "" {
						t.turnDiag("form-step-degraded", warn)
					}
					steps = append(steps, step)
				}
			default:
				Debug("[orchestrate.ask_form] steps arg in unusable shape %T: %.300v", raw, raw)
				t.turnDiag("form-steps-unusable", fmt.Sprintf("The agent's form arrived in an unusable shape (%T) and rendered without questions.", raw))
			}
			// A form with no questions is not a form: refuse it, and the turn
			// carries on so the agent can send one that asks something.
			if len(steps) == 0 {
				return "", fmt.Errorf("nothing was shown: the form had no usable steps. Send steps as an array of objects, each with a question: [{\"question\": \"...\", \"options\": [\"...\"]}]")
			}
			pr.capturedFormSteps = steps
			pr.cancelOrch()
			return fmt.Sprintf("Form relayed to the user (%d step%s); the framework will wait for their reply.", len(steps), plural(len(steps))), nil
		},
	}
}

// catalogState is what buildCatalog's phases hand each other.
type catalogState struct {
	catalogStart time.Time
	workerTools  []AgentToolDef
	workerNames  []string
	err          error
	controlTools []AgentToolDef
	// Three orthogonal layers; each gates its own tool group:
	//
	//   - Knowledge (uploaded files, read-only): knowledge_search —
	//     always available; the layer is harmless when the corpus is
	//     empty.
	//
	//   - Explicit Memory (always-in-prompt facts): store_fact +
	//     forget_fact → gated by explicitOff (DisableExplicit). The
	//     framing of WHAT goes in here is shaped by MemoryMode
	//     (agent = lessons; chatbot = user-personalization + notes).
	//
	//   - Reference Memory (vector-grown derived chunks): memory_save +
	//     memory_search + memory_forget → gated by inferredOff
	//     (DisableInferred OR per-turn Clean toggle).
	// Knowledge tools (knowledge_search + fetch_knowledge_doc) only
	// surface when the agent has something to retrieve — its own
	// AttachedCollections, IngestAttachments, an active skill carrying
	// collections, or deployment-default collections (the open-pool
	// case when AttachedCollections is empty). Without this gate,
	// agents like Builder that have no corpus see the tools in their
	// catalog, reach for them anyway, and hallucinate doc_ids that
	// the handler then has to refuse with "not found" — burns rounds
	// for zero value.
	// Framework conversational tools — the always-on set shared VERBATIM with
	// the channel/dispatch surface via frameworkConversationalTools(): knowledge
	// (introspect always; search/fetch when there's a corpus), find_tools,
	// send_status, stay_silent/keep_going, load_tool, skills, the memory layers
	// (Reference + Explicit + Graph), and cortex deliverables.
	// Single source of truth so the web and channel catalogs can't drift.
	knowTools         []AgentToolDef
	directCustomTools []AgentToolDef
	lazyCustomPrompt  string
	allNames          []string
}

// buildCatalog assembles the tools the orchestrator round can call: the
// worker tools, the control tools, the framework's conversational set, the
// custom and attached tools, then the log line and prompt notices. Each
// phase is a method on the run's catalogState; the first that fails stops.
func (pr *planRun) buildCatalog() error {
	for _, phase := range []struct {
		name string
		run  func() error
	}{
		{"lead plans", pr.decideLeadPlans},
		{"worker tools", pr.catalogWorkerTools},
		{"control tools", pr.catalogControlTools},
		{"knowledge tools", pr.catalogKnowTools},
		{"catalog assembly", pr.catalogAssemble},
		{"catalog log", pr.catalogLog},
	} {
		end := pr.t.prep.step(phase.name)
		err := phase.run()
		end()
		if err != nil {
			return err
		}
	}
	return nil
}

func (pr *planRun) catalogWorkerTools() error {
	t := pr.t
	pr.cat.catalogStart = time.Now()
	Debug("[orchestrate.orch] runPlan: resolving worker tools")
	// forOrchestrator=true — this is Builder's own chat-orchestrator
	// round, NOT a worker step. The Builder branch in resolveWorkerTools
	// returns the LEAN authoring catalog so Builder must decompose via
	// plan_set instead of reaching for create_agent / add_tool / tool_def
	// inline.
	pr.cat.workerTools, pr.cat.workerNames, pr.cat.err = t.resolveWorkerTools(pr.sess, true)
	if pr.cat.err != nil {
		Debug("[orchestrate.orch] runPlan: resolveWorkerTools error: %v", pr.cat.err)
		return fmt.Errorf("resolve tools: %w", pr.cat.err)
	}
	Debug("[orchestrate.orch] runPlan: resolved %d worker tools", len(pr.cat.workerTools))
	// No per-turn classifier-trim. Every allowed tool on the agent
	// is shipped to the LLM verbatim — the model's own attention
	// disambiguates better than a cosine-similarity classifier ever
	// did, and a stateless trim broke follow-ups like "get me another"
	// (turn 1 used get_meme; turn 2's bare text scored a different tool
	// higher and the LLM never saw get_meme). find_tools is still
	// registered as the escape hatch for any future massive-catalog
	// case (a 200-tool MCP plug-in); today's agents fit fine
	// without trimming.
	pr.cat.workerTools, pr.cat.workerNames = filterToolAuthoringWithoutFocus(pr.cat.workerTools, pr.cat.workerNames, t.session)
	t.gateAgentCRUDTools(pr.cat.workerTools)
	t.wrapToolsForActivity(pr.sess, pr.cat.workerTools, t.agent)
	// After wrapping, so a tool load_tool brings back keeps its wrappers.
	pr.cat.workerTools, pr.cat.workerNames = t.deferBuilderOnDemandTools(pr.cat.workerTools, pr.cat.workerNames)
	return nil
}

func (pr *planRun) catalogControlTools() error {
	t := pr.t
	// Wrap control tools too so they emit cmd rows in the activity
	// pane (transparency: user sees "plan_set was called" / "ask_user
	// was called" alongside the rest of the orchestrator's tool use).
	// Control tools have no attachment surface — pass nil sess.
	// respond_directly was removed: it was an OPTIONAL terminator whose
	// effect is identical to the implicit path (stream the reply text and
	// end the round with no tool call, handled below where resp.Content is
	// non-empty). Offering it alongside "just reply as text" invited the
	// model to do BOTH — stream the answer AND call respond_directly with
	// the same text — producing a double reply. Workers never had it
	// (runWorkerStep builds its own catalog), so this is lead-path only.
	pr.cat.controlTools = []AgentToolDef{pr.askUserToolDef(), pr.askUserFormToolDef()}
	// One plan mechanism per agent. plan_set fans this turn out to fresh-context
	// workers and ends the round; a TRACKED plan (AgentRecord.WorkPlan) is a
	// durable checklist the agent works itself across turns. Offering both would
	// leave the model deciding which kind of plan it meant on exactly the turns
	// that are already hard. The framework's plan_set prompt block is gated on
	// the same flag, so the persona cannot promise a tool that is not there.
	if planTools := t.workPlanTools(); len(planTools) > 0 {
		pr.cat.controlTools = append(pr.cat.controlTools, planTools...)
		t.restoreWorkPlanCard()
	} else {
		pr.cat.controlTools = append(pr.cat.controlTools, pr.planSetToolDef())
	}
	t.wrapToolsForActivity(nil, pr.cat.controlTools, t.agent)
	return nil
}

func (pr *planRun) catalogKnowTools() error {
	t := pr.t
	pr.cat.knowTools = append(pr.cat.knowTools, t.frameworkConversationalTools(pr.sess)...)
	// Host-app tools (e.g. a workbench's co-author "add_section") — supplied by
	// the app that dispatched this turn, callable directly by the orchestrator.
	if len(t.appTools) > 0 {
		pr.cat.knowTools = append(pr.cat.knowTools, t.appTools...)
	}
	// compact_context — LLM-driven context management. Lets the model
	// proactively discard the bodies of EARLIER tool results it has
	// consumed and no longer needs (a smoke-test report, a big fetch, a
	// verbose listing), instead of carrying them until the automatic
	// budget compaction kicks in. Framework meta-tool: always available,
	// not classifier-trimmed (it's in knowTools).
	pr.cat.knowTools = append(pr.cat.knowTools, AgentToolDef{
		Tool: Tool{
			Name:        "compact_context",
			Description: "Free up context: discard the bodies of EARLIER tool results you've already read and no longer need, e.g. after judging a long smoke-test report, a big page fetch, or a verbose listing. Their bodies are replaced with a short marker (re-run the tool if you need the data again); the most recent result and the whole conversation stay intact. Call this at a natural breakpoint when you're carrying long tool outputs you're done with, to keep a long session from bloating its context. No arguments.",
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			pr.compactRequested = true
			return "Acknowledged: earlier verbose tool-result bodies you've consumed will be released on your next step. Continue with your next action.", nil
		},
	})
	// show_html — the viewer/previewer pane (preview_tool.go). Framework
	// display tool, always available like compact_context: emits a generic
	// html_artifact block the client renders in a slide-in side pane
	// (authored HTML sandboxed, or a same-origin page preview by url), and
	// upserts the artifact onto the session (UIBlocks) so it survives
	// reload. No Caps — display-only, so it also survives private mode.
	pr.cat.knowTools = append(pr.cat.knowTools, t.showHTMLToolDef())
	// show_link — the navigation counterpart (preview_tool.go): a clickable
	// link card in the transcript for "go here" moments — the app Builder
	// just created, a settings page, an external console. Display-only
	// like show_html, so it's ungated and always available.
	pr.cat.knowTools = append(pr.cat.knowTools, t.showLinkToolDef())
	// todo — the turn's own checklist, on the plan card (work_plan.go), for
	// an agent that keeps no other kind.
	if t.offersTodo() {
		pr.cat.knowTools = append(pr.cat.knowTools, t.todoToolDef())
	}
	// (skills + the memory layers now come from frameworkConversationalTools
	// above; dispatch_to_worker stays unmounted — the LLM wasn't reaching for it
	// reliably and the surface area diluted agent dispatch. Skills still
	// auto-activate inline via the classifier; cross-agent work uses
	// agents(action="run", ...).)
	// Build-plan UI — present_build_plan paints the visible
	// checklist when Builder reaches end of Phase 2; mark_step_done
	// updates it as each Phase 4 tool call completes. Builder-only
	// — these tools only make sense in the structured authoring
	// rhythm Builder follows. Other agents (Chat, Research, etc.)
	// don't need a build-plan card. Reduces their tool surface
	// without touching Builder's authoring flow.
	// The appeal channel, only for agents that actually have a rule worth
	// appealing. Mounting it everywhere would put a tool about guardrails in
	// front of agents that have none, which is both noise and a hint.
	if agentCanAuthor(t.agent) {
		pr.cat.knowTools = append(pr.cat.knowTools,
			t.presentBuildPlanToolDef(),
			t.markStepInProgressToolDef(),
			t.markStepDoneToolDef(),
			t.markStepBlockedToolDef(),
			t.reviseBuildPlanToolDef(),
			t.reportBuildGapsToolDef(),
		)
		// The app, pipeline and machine managers (authoringPrimitiveToolDefs).
		pr.cat.knowTools = append(pr.cat.knowTools, t.authoringPrimitiveToolDefs()...)
		// A session handed to Builder must name what it is fixing before it
		// edits (builder_triage.go); this is how it names it.
		if t.session != nil && t.session.Triage != nil {
			pr.cat.knowTools = append(pr.cat.knowTools, t.chooseTargetToolDef())
		}
	}
	// Mounted only when this turn can reach something to dispatch to, or the
	// agent authors and needs to READ the fleet — see agentsToolWanted. A long
	// description in front of a handler that refuses is prefill cost and a
	// wrong steer.
	if t.agentsToolWanted() {
		pr.cat.knowTools = append(pr.cat.knowTools,
			// agents (list / get / run) — single entry point for agent
			// operations. Replaces the legacy trio (list_agents,
			// get_agent, dispatch_to_agent) for new code. The legacy
			// tools stay registered for backward compat with agent
			// records that explicitly name them in AllowedTools.
			//
			// Builder gets the READ-ONLY variant (list / get only) —
			// its job is authoring/composition, not delegation. With
			// run enabled Builder reaches for Chat ("ask Chat about
			// X") and Chat's authoring-intent routing sends control
			// right back into Builder, an A→B→A cycle the chain guard
			// catches only after the round-trip already happened.
			// Builder's actual delegation surface is plan_set workers,
			// which spawn with their own catalog (web_search /
			// fetch_url for any specialist-knowledge sub-task).
			// Builder gets run too — needed for smoke-testing the just-
			// created agent. The self-dispatch guard (target.ID == t.agent.ID)
			// and dispatchChain cycle detection in agentsRunAction prevent
			// Builder→Builder and Builder→Chat→Builder loops; everything
			// else is fair game.
			t.agentsGroupedToolDef(true),
		)
	}
	// Recurring per-session interval tasks — but NOT for Fleet agents. A Fleet
	// agent schedules recurring work through schedule(when="every") (real cron
	// timing, and it surfaces in the Enabled-agents console where the user can
	// pause/cancel it); the generic per-session "recurring" scheduler bypasses
	// the fleet and stays invisible to the console, so we keep it off them.
	// (The earlier dropToolsByName in resolveWorkerTools was dead — recurring
	// is added HERE, after that assembly, so it was never in that list.)
	//
	// The fleet `schedule` may already be waiting behind load_tool (Builder's
	// is deferred above), and it counts: adding this one beside it put two
	// tools of one name in the deferred index, the second won, and Builder,
	// told to name the agent to run, was refused for naming one 34 times.
	if !t.agent.Fleet && !toolsHaveName(pr.cat.workerTools, "schedule") && !t.deferredHas("schedule") {
		pr.cat.knowTools = append(pr.cat.knowTools, t.recurringToolDef())
	}
	// Session spin-off — web chat only (this assembly path is never used by
	// channel relays / dispatch / scheduled fires, and the handler's sse
	// guard backstops that): the agent can open a fresh titled session with
	// a seeded handoff note and offer the user a link to continue there.
	pr.cat.knowTools = append(pr.cat.knowTools, t.openSessionToolDef())
	// No tool_def here. Tools were self-serve for every agent until v0.7.146;
	// now a tool is built by Builder like everything else, and handed to the
	// agent that needs it (add_tool / its authoring focus). Only Builder holds
	// tool_def, through its authoring catalog.
	// create_pipeline_tool is NOT added to the catalog — add_tool with
	// mode="pipeline" covers the same use case via a unified surface.
	// Having both visible caused pattern-match loops (LLM oscillated
	// between the two). The handler stays in the codebase for
	// backward-compat with any future agent that explicitly opts in
	// via AllowedTools, but the closure-bound default registration is
	// removed.
	t.wrapToolsForActivity(pr.sess, pr.cat.knowTools, t.agent)
	// After wrapping, so a deferred tool keeps its activity wrapper when
	// load_tool brings it back.
	pr.cat.knowTools = t.deferKnownAuthoringTools(pr.cat.knowTools)
	pr.cat.knowTools, _ = t.deferBuilderOnDemandTools(pr.cat.knowTools, nil)
	pr.cat.knowTools = t.deferOnDemandTools(pr.cat.knowTools)
	return nil
}

func (pr *planRun) catalogAssemble() error {
	t := pr.t
	// Persistent temp tools also flow into the static set so the
	// rewriter can collapse them when they're members of an admin-
	// curated group. Otherwise vapi-style user-defined tools sit at
	// the top of the catalog despite being grouped, and the LLM
	// picks them at random instead of going through the toolbox's
	// expand_tool_group path. Snapshot the names so DynamicTools
	// below knows to skip them (and only surface NEW temp tools
	// created mid-turn).
	Debug("[orchestrate.orch] runPlan: building temp tool defs")
	// Custom (temp) tools — the unbounded, per-user, often-verbose category.
	// Resolved via the shared setupCustomTools so the web and channel/dispatch
	// surfaces present them identically (zero-arg → direct, has-args → load_tool
	// + prompt section). The staticTempToolNames snapshot it populates is what
	// the DynamicTools feed below uses to surface only NEW mid-turn temp tools.
	// Tier-1 tool elevation matches against the latest user message on the
	// interactive surface (dispatch/scheduled surfaces stamp IntentText on
	// their sessions instead).
	if t.intentText == "" {
		for i := len(pr.msgs) - 1; i >= 0; i-- {
			if pr.msgs[i].Role == "user" && strings.TrimSpace(pr.msgs[i].Content) != "" {
				t.intentText = pr.msgs[i].Content
				break
			}
		}
	}
	// An agent held to exactly its own tools (appAgentExactTools) loads no
	// custom tools and is shown no index of tools it will not be offered.
	pr.exactTools = appAgentExactTools(t.agent.ID)
	if !pr.exactTools {
		endCustom := t.prep.step("custom tools")
		pr.cat.directCustomTools, pr.cat.lazyCustomPrompt = t.setupCustomTools(pr.sess)
		endCustom()
		pr.sys += pr.cat.lazyCustomPrompt
		// The authoring index, when the catalog was deferred. Set during
		// resolveWorkerTools, which ran before this point.
		pr.sys += t.authoringLazyPrompt
		pr.sys += t.builderOnDemandIndexText()
	}
	pr.allTools = append(pr.cat.controlTools, pr.cat.knowTools...)
	pr.allTools = append(pr.allTools, pr.cat.workerTools...)
	pr.allTools = append(pr.allTools, pr.cat.directCustomTools...)
	// Attached pipelines — one callable tool per pipeline bolted onto
	// this agent (AgentRecord.AttachedPipelines). Curated + tiny schema,
	// so direct (not lazy load_tool). Wrap for activity so a pipeline run
	// shows its tool_call / result in the convo + activity pane.
	endPipes := t.prep.step("pipelines")
	attachedPipes := t.buildAttachedPipelineToolDefs()
	endPipes()
	if len(attachedPipes) > 0 {
		t.wrapToolsForActivity(pr.sess, attachedPipes, t.agent)
		pr.allTools = append(pr.allTools, attachedPipes...)
		t.noteAttachedTools(attachedPipes)
		Log("[orchestrate.tools] surfaced %d attached pipeline tool(s) for agent=%s", len(attachedPipes), t.agent.ID)
	}
	// Attached reference sources (servitor systems, workspaces, connected doc
	// spaces). Same treatment as pipelines: curated, few, surfaced directly.
	endSrc := t.prep.step("sources")
	attachedSrc := t.buildAttachedSourceToolDefs(pr.sess)
	endSrc()
	if len(attachedSrc) > 0 {
		t.wrapToolsForActivity(pr.sess, attachedSrc, t.agent)
		pr.allTools = append(pr.allTools, attachedSrc...)
		t.noteAttachedTools(attachedSrc)
		Log("[orchestrate.tools] surfaced %d attached source tool(s) for agent=%s", len(attachedSrc), t.agent.ID)
	}
	// Private-mode backstop for dynamically built AgentToolDefs (the
	// `agents` grouped tool, temp tools, source-hooked tools, etc.).
	// resolveWorkerTools only filters tools that exist in the global
	// ChatTool registry; per-turn AgentToolDefs are constructed here
	// and never registered, so they slip past that filter even when
	// they declare CapNetwork in Tool.Caps. Without this pass, a
	// Private turn could still dispatch into a sub-agent (via `agents`)
	// whose own tools call the network — leaking the turn. Drop any
	// AgentToolDef whose declared Caps include CapNetwork.
	if t.privateMode {
		filtered := pr.allTools[:0]
		dropped := []string{}
		for _, td := range pr.allTools {
			hasNet := false
			for _, c := range td.Tool.Caps {
				if c == CapNetwork {
					hasNet = true
					break
				}
			}
			if hasNet {
				dropped = append(dropped, td.Tool.Name)
				continue
			}
			filtered = append(filtered, td)
		}
		pr.allTools = filtered
		if len(dropped) > 0 {
			Log("[orchestrate.orch] private mode dropped %d network-capable dynamic tool(s): %v", len(dropped), dropped)
		}
	}
	// And the tools this agent's own rules make unusable. Here rather than
	// upstream for the same reason the Private backstop is here: the per-turn
	// defs above never pass through the registry, and they are the ones most
	// likely to collide with a rule. See guardrail_tool_scope.go.
	pr.allTools = t.applyGuardrailToolWithholding(pr.allTools)
	if pr.exactTools {
		var dropped []string
		pr.allTools, dropped = exactToolsOnly(pr.allTools, t.appTools, t.agent.AllowedTools)
		Debug("[orchestrate.orch] agent=%s is held to its own tools: kept %d, dropped %v", t.agent.ID, len(pr.allTools), dropped)
	}
	// Says "assembled", not "rewriting": the runtime group rewriter this line
	// used to announce was retired, and the sentence outlived it. A stale verb
	// on a line that also prints the catalog SIZE reads as a size-triggered
	// rewrite, which is a mechanism that no longer exists — and it is the first
	// thing anyone greps when tools go missing between turns.
	pr.splitForLeadPlans()
	pr.splitForBuilderApps()
	Debug("[orchestrate.orch] runPlan: assembled catalog of %d tools", len(pr.allTools))
	// Building the catalog is the other phase big enough to be felt: a hundred
	// tools resolved, temp tools loaded from the store, schemas built.
	t.prep.mark("tools", time.Since(pr.cat.catalogStart))
	return nil
}

func (pr *planRun) catalogLog() error {
	t := pr.t
	// (Runtime tool-group rewriting retired. The per-turn
	// classifier-trim that preceded this block is also gone — every
	// allowed tool ships to the LLM verbatim; the model's attention
	// disambiguates better than a cosine-similarity classifier did.
	// find_tools stays registered as the explicit-search fallback for
	// any future massive-catalog case. ToolGroup records still exist
	// as admin-side organizational metadata — they just don't gate
	// the runtime catalog anymore.)

	// Full-surface log every turn — the ASSEMBLED catalog. If a follow-up
	// turn lacks a tool the first turn had, this line will show the
	// regression. Includes both control and worker tools so a bug that drops
	// one but not the other is visible immediately.
	//
	// One filter still runs downstream of this: a machine phase narrows the
	// catalog to the tools that phase allows (see mach.narrowCatalog). On
	// those turns this line reports the wider pre-phase set, and the
	// tools_to_llm_effective line printed there is the authoritative one.
	pr.cat.allNames = make([]string, 0, len(pr.allTools))
	for _, td := range pr.allTools {
		pr.cat.allNames = append(pr.cat.allNames, td.Tool.Name)
	}
	pr.sessID = ""
	if t.session != nil {
		pr.sessID = t.session.ID
	}
	Log("[orchestrate.orch] session=%s msgs=%d tools_to_llm[%d]=%v (worker_subset=%v private=%v)",
		pr.sessID, len(pr.msgs), len(pr.allTools), pr.cat.allNames, pr.cat.workerNames, t.privateMode)
	// The three blocks that DESCRIBE the catalog are appended by
	// appendCatalogPromptBlocks, at the end of prepareMessages. They used to
	// land here, and both halves of that were wrong: they were built before
	// the machine-phase narrowing that decides the final catalog, and the
	// tool roster was built from the WORKER SUBSET while the request carried
	// the whole thing. See appendCatalogPromptBlocks.
	return nil
}

// appendCatalogPromptBlocks adds the prompt blocks that describe the catalog,
// once the catalog has stopped changing.
//
// The roster block asserts "every tool named here is live and callable this
// turn". A prompt that says that about the wrong list does not merely omit a
// tool, it OVERRIDES the schemas in the same request: the model reads the
// sentence, not the payload.
//
// Observed live, and it cost days. The roster was built from
// pr.cat.workerTools, nine tools, while thirty-five schemas shipped. A support
// agent read the nine, reported accurately and repeatedly that knowledge_search
// was not in its callable set, and refused to call it. When a guardrail forced
// the call it SUCCEEDED and returned real documentation, whereupon the agent
// told the user that result was not genuine and should not be trusted, which is
// the correct inference from a false premise and worse than the silence it
// replaced. The line immediately below the bug already used pr.allTools, which
// is what made it read as a slip rather than a decision.
//
// Called after the phase narrowing in prepareMessages rather than during
// catalog assembly, because a machine phase can still remove tools after the
// catalog is built. Listing a tool the phase just took away teaches the model
// to call it and be refused; the same false-roster failure pointed the other
// way.
func (pr *planRun) appendCatalogPromptBlocks() {
	// The desktop app's tools are there only while it is connected, so they
	// are named on the turn rather than in the roster: in the system prompt
	// they made it differ between the desktop and the browser, and every
	// tool definition after it was prefilled again on each switch.
	pr.sys += catalogPromptBlocks(pr.allTools)
	_, client := splitClientTools(pr.allTools)
	if note := clientToolsNote(client); note != "" {
		for i := len(pr.llmMsgs) - 1; i >= 0; i-- {
			if pr.llmMsgs[i].Role == "user" {
				pr.llmMsgs[i].Content = strings.TrimSpace(pr.llmMsgs[i].Content + "\n\n" + note)
				break
			}
		}
	}
}

// catalogPromptBlocks is what the system prompt says about a catalog: the
// roster and how to use tools, the no-web-access notice, and the per-tool
// fragments (AgentToolDef.Prompt), kept adjacent to the roster so the model
// reads per-tool usage notes alongside the tool list. Built from the tools
// alone, so the window fit can count it before it is written.
func catalogPromptBlocks(tools []AgentToolDef) string {
	var b strings.Builder
	if stable, _ := splitClientTools(tools); len(stable) > 0 {
		b.WriteString("\n\n" + buildToolUseDirective(stable))
	}
	b.WriteString(noWebAccessNotice(tools))
	if frag := RenderToolPromptFragments(tools); frag != "" {
		b.WriteString("\n\n" + frag)
	}
	return b.String()
}

func (pr *planRun) resolveRouting() {
	t := pr.t
	pr.stopKeepalive = startKeepalive(t.sse)
	// Tier and reasoning come off ONE resolution (turnRouting), so a machine
	// phase that pins a tier also picks up that tier's thinking preference.
	pr.tierPin, pr.routeKey = t.turnRouting()
	pr.think = true
	if p := RouteThink(pr.routeKey); p != nil {
		pr.think = *p
	}
	// Per-agent override wins over the route default — the author may
	// have decided this agent always reasons (planners, synthesizers)
	// or never reasons (fast specialists). Empty Think means "auto":
	// keep the route default we just picked up.
	switch t.agent.thinkMode() {
	case "on":
		pr.think = true
	case "off":
		pr.think = false
	}
	// A machine phase is the most specific setting in that chain, so it
	// goes last: a cheap classify phase can turn reasoning off inside an
	// agent that otherwise always reasons.
	pr.think = pr.mach.Think(pr.think)
	if pr.mach.on {
		// Only while a machine is running, because that is when somebody asks
		// "why did my lead step run on the worker" and needs one line rather
		// than an inference across three settings. An ordinary turn's log is
		// not made longer for a question nobody is asking of it.
		Log("[orchestrate.routing] agent=%s step=%q model=%q think=%q → route=%s pin=%v reasoning=%v",
			t.agent.ID, pr.mach.Name(), pr.mach.phase.Model, pr.mach.phase.Think, pr.routeKey, pr.tierPin, pr.think)
	}
}

// discardRoundFn is the loop's DiscardRound for a run that holds its replies
// for the lead's review, nil otherwise.
func (pr *planRun) discardRoundFn() func() {
	if !pr.holdStream || !pr.t.reviewsReplies() {
		return nil
	}
	return pr.discardHeldRound
}

// discardHeldRound drops a held reply the lead sent back. Nothing of it was
// shown; when its bubble was opened for the review's step, the turn carries
// on in it, so the further work and the reply follow the step.
func (pr *planRun) discardHeldRound() {
	pr.streamedBuf.Reset()
	if pr.streamFreshBubble {
		pr.t.setCurrentMsgID("")
	}
	pr.streamMsgID = ""
}

// openHeldBubble puts a held reply's bubble on the page, empty, so a step
// shown while the reply is held (the lead's review) lands in it and the
// reply, once passed, fills it.
func (pr *planRun) openHeldBubble() {
	if !pr.holdStream || pr.streamMsgID == "" || !pr.streamFreshBubble {
		return
	}
	pr.t.sse.Send(map[string]any{"kind": "message", "role": "assistant", "id": pr.streamMsgID, "text": ""})
	pr.streamFreshBubble = false
}

func (pr *planRun) paintHeldBubble(id, text string) {
	t := pr.t
	if !pr.holdStream || id == "" || text == "" {
		return
	}
	if pr.streamFreshBubble {
		t.sse.Send(map[string]any{"kind": "message", "role": "assistant", "id": id, "text": ""})
	}
	t.sse.Send(map[string]any{"kind": "chunk", "id": id, "text": text})
}

func (pr *planRun) streamHandler(chunk string) {
	t := pr.t
	if chunk == "" {
		return
	}
	// If a tool fired this round before any text streamed, it
	// already lazy-materialized a bubble via ensureBubbleForTool.
	// Adopt that bubble for the streamed text rather than
	// creating a second one.
	if pr.streamMsgID == "" {
		if existing := t.getCurrentMsgID(); existing != "" {
			pr.streamMsgID = existing
			pr.streamFreshBubble = false // already on screen (tool made it)
		} else {
			pr.streamMsgID = fmt.Sprintf("orch-%d", time.Now().UnixNano())
			pr.streamFreshBubble = true
			if !pr.holdStream {
				t.sse.Send(map[string]any{
					"kind": "message",
					"role": "assistant",
					"id":   pr.streamMsgID,
					"text": "",
				})
			}
			t.setCurrentMsgID(pr.streamMsgID)
		}
	}
	pr.streamedBuf.WriteString(chunk)
	if !pr.holdStream {
		t.sse.Send(map[string]any{
			"kind": "chunk",
			"id":   pr.streamMsgID,
			"text": chunk,
		})
	}
}

// Telemetry record fires at the top of the onStep callback; the
// telem var is declared at function entry and summarized in the
// deferred block above.

func (pr *planRun) onStepHandler(info StepInfo) {
	t := pr.t
	pr.checkins.record(info)
	pr.telem.record(info)
	pr.stamp.step(info)
	pr.produced.note(info.ToolCalls)
	// Tool-only round with no text and no lazy-bubble: nothing
	// to finalize, nothing visible. (Tool calls in that round
	// already created their own bubble via ensureBubbleForTool;
	// streamMsgID picks that up via getCurrentMsgID below.)
	id := pr.streamMsgID
	if id == "" {
		id = t.getCurrentMsgID()
	}
	if id == "" {
		return
	}
	// Models on llama.cpp sometimes emit <tool_call><function=...>
	// XML as TEXT instead of native tool_calls — the agent loop
	// catches it and dispatches via ParseTextToolCall, but the
	// markup already streamed to the user's bubble. Strip on
	// round close so what they're left looking at is clean
	// narration, not raw XML.
	raw := pr.streamedBuf.String()
	cleaned := cleanBubbleText(raw)
	if cleaned != strings.TrimSpace(raw) {
		t.sse.Send(map[string]any{
			"kind": "chunk_replace",
			"id":   id,
			"text": cleaned,
		})
	}
	// Transient narration vs the answer. A round that ALSO calls
	// tools (info.Done == false) is not the answer round — the model
	// will continue and reply in a later, tool-free round. Any text
	// it streamed here was live "working" narration, so we clear it
	// from the bubble and do NOT finalize/persist it as an answer
	// card. This is the deterministic half of the double-emit fix:
	// without it, a model that writes a full answer in a tool round
	// AND again in the final round produces two answer cards (we
	// faithfully render both). Keep the bubble open so this round's
	// tool pills stay and the next round folds in. Remember the text
	// in case the model front-loaded its answer into a tool round
	// and the final round comes back empty.
	if !info.Done {
		// A round that calls tools is not the answer round, but the text
		// the model streamed here is its lead-in — "Let me grab that
		// video." — written in its own voice (roundShapePreamble asks for
		// exactly one such sentence before a tool call). FINALIZE it as
		// its own message bubble, exactly like a normal streamed reply,
		// then close it so the next round opens a fresh bubble. No clear,
		// no separate status card — it reads as the assistant chatting as
		// it works, with no flicker. captureMidTurnBubble persists it
		// (with the tool calls it triggered) so a reload replays the same
		// transcript.
		//
		// Guard: prose longer than leadInMaxLen is a full ANSWER mis-
		// emitted before a tool, not a lead-in — finalizing it here AND
		// again in the final round would double the answer (the original
		// double-emit bug). Clear those instead; the loop's history still
		// holds the text so the model's final reply carries the answer.
		if cleaned == "" {
			pr.streamedBuf.Reset()
			return
		}
		// Builder presents a PLAN (intentionally long) before it acts —
		// exempt it from the length clear so the user actually sees what it
		// intends to do. The clear exists for ORDINARY agents that mis-emit a
		// full answer before a tool (and then repeat it at the end); Builder's
		// pre-tool prose is the plan, not a doubled answer.
		// A round whose only tools SHOW the user something is the one case
		// where long prose beside a call is correct rather than early: the
		// tool is the delivery and the prose is the explanation that goes
		// with it. Clearing it leaves a link with nothing said about it.
		// So is one whose only tools are side notes to what it says (saving
		// something the user told it): the prose is the reply, and the loop
		// ends the turn on it (finishAfterSideNotes) instead of asking for a
		// round that could only restate it or say "Noted.".
		if len(cleaned) > leadInMaxLen && !isBuilderAgent(t.agent.ID) && !presentationOnlyRound(info.ToolCalls) && !pr.sideNoteReply(info.ToolCalls) && earlyAnswerActs(info.Tier, info.Model, cleaned) {
			pr.withholdLeadIn(id, cleaned)
			return
		}
		pr.paintHeldBubble(id, cleaned) // held stream: paint the (now-cleared) lead-in
		t.sse.Send(map[string]any{"kind": "message_done", "id": id})
		// This bubble is now on screen, so the post-loop dispatch has to know
		// about it. It did not, and that is the word-for-word double the user
		// sees live and never after a reload: a model that wrote its whole
		// answer in a tool round, a final round that came back empty (which
		// leaves lastFinalizedText alone), and a captured reply carrying the
		// same text into emitCapturedAsBubble with nothing to compare against.
		// The saved transcript weighed the bubble against the final reply and
		// kept one; only the screen showed two.
		//
		// Text only, not lastFinalizedID: that one places the turn's stats
		// footer, which belongs on the answer, not on the sentence before it.
		pr.lastFinalizedText = cleaned
		t.captureMidTurnBubble(cleaned)
		pr.streamMsgID = ""
		t.setCurrentMsgID("")
		pr.streamedBuf.Reset()
		return
	}
	// Final (tool-free) round — this round's text is the answer.
	// (Any text the model emitted in earlier tool rounds was already
	// settled as its own card above, so there's nothing to restore.)
	// Tool-only final round with no text: nothing to finalize — keep
	// the bubble open (subsequent tool pills fold in).
	if cleaned == "" {
		pr.streamedBuf.Reset()
		return
	}
	pr.paintHeldBubble(id, cleaned) // held stream: paint the answer now that pre_output has passed it
	t.sse.Send(map[string]any{"kind": "message_done", "id": id})
	pr.lastFinalizedID = id
	pr.lastFinalizedText = cleaned
	// Persist the answer so a reloaded session replays the same
	// bubble the user saw live. handleSend drains the buffer right
	// before appending the final assistant message.
	pr.captureAnswer(id, cleaned)
	pr.streamMsgID = ""
	pr.streamedBuf.Reset()
	t.setCurrentMsgID("")
}

// settleRound finalizes whatever the CURRENT round already streamed into
// its own bubble, then opens the way for a fresh one — the agent loop calls
// it (via AgentLoopConfig.SettleRound) right before a correction guard
// re-prompts and continues. Without it, the rejected round's text is left
// in an open bubble and the retry round concatenates into it (the
// "...What API?Fair point..." double). Deliberately mirrors the onStep
// final-round finalize but OMITS the !info.Done length-clear: a correction
// retry is not guaranteed to repeat the earlier text, so clearing it could
// lose real content — finalize instead (lossless), and setting
// lastFinalizedText lets emitCapturedAsBubble suppress any echo the retry
// emits. No-op when nothing visible streamed (e.g. reasoning-collapse):
// the empty open bubble is left for the retry to adopt.

func (pr *planRun) settleRound() {
	t := pr.t
	id := pr.streamMsgID
	if id == "" {
		id = t.getCurrentMsgID()
	}
	if id == "" {
		pr.streamedBuf.Reset()
		return
	}
	raw := pr.streamedBuf.String()
	cleaned := cleanBubbleText(raw)
	if cleaned == "" {
		pr.streamedBuf.Reset()
		return
	}
	if cleaned != strings.TrimSpace(raw) {
		t.sse.Send(map[string]any{"kind": "chunk_replace", "id": id, "text": cleaned})
	}
	pr.paintHeldBubble(id, cleaned) // held stream: this settled round passed (non-guardrail correction) — show it
	t.sse.Send(map[string]any{"kind": "message_done", "id": id})
	pr.lastFinalizedID = id
	pr.lastFinalizedText = cleaned
	pr.captureAnswer(id, cleaned)
	pr.streamMsgID = ""
	pr.streamedBuf.Reset()
	t.setCurrentMsgID("")
}

// retractRound DISCARDS the current round's streamed bubble instead of
// settling it — the agent loop calls it (via AgentLoopConfig.RetractRound)
// when a guardrail BLOCKS a round. Unlike settleRound it must NOT persist or
// deliver the text: it's the very content the rule protects. So it rewrites
// the open bubble to empty in the client (chunk_replace, same primitive the
// over-long lead-in clear uses) and drops the buffer WITHOUT
// captureMidTurnBubble — nothing reaches t.midTurnBubbles or sess.Messages.
// The retry opens a fresh bubble. (Tokens streamed live before the round
// closed already reached the client; chunk_replace clears them — a brief
// flicker is the residual cost of streaming ahead of the output check.)

func (pr *planRun) retractRound() {
	t := pr.t
	id := pr.streamMsgID
	if id == "" {
		id = t.getCurrentMsgID()
	}
	if id != "" {
		t.sse.Send(map[string]any{"kind": "chunk_replace", "id": id, "text": ""})
	}
	pr.streamMsgID = ""
	pr.streamedBuf.Reset()
	t.setCurrentMsgID("")
}

// strikeRound takes the current round's reply back WITHOUT hiding it (via
// AgentLoopConfig.StrikeRound): the bubble is finalized, the page is told to
// strike it through with the reason beside it, and it is saved marked
// retracted, so a reload and the export show what was said and why it did not
// stand. The loop calls it only for the turn judge's corrections; guardrail
// blocks still come through retractRound, because there the text is what the
// rule keeps in.
//
// Falls back to retractRound when there is nothing to strike, and when the
// agent holds its stream for an output guardrail and the warden will not pass
// the text: a held reply has not been judged yet, and striking it through
// would show a person exactly what the guardrail exists to keep from them.
// The stream state is reset either way, so the retry opens a fresh bubble.
func (pr *planRun) strikeRound(reason string) {
	t := pr.t
	id := pr.streamMsgID
	if id == "" {
		id = t.getCurrentMsgID()
	}
	raw := pr.streamedBuf.String()
	cleaned := cleanBubbleText(raw)
	if id == "" || cleaned == "" || !pr.mayShowStruck(cleaned) {
		pr.retractRound()
		return
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		reason = "Retracted."
	}
	if cleaned != strings.TrimSpace(raw) {
		t.sse.Send(map[string]any{"kind": "chunk_replace", "id": id, "text": cleaned})
	}
	pr.paintHeldBubble(id, cleaned)
	t.sse.Send(map[string]any{"kind": "message_done", "id": id})
	t.sse.Send(map[string]any{"kind": "chunk_strike", "id": id, "reason": reason})
	// lastFinalizedText is left alone on purpose: it is what a later reply is
	// deduplicated against, and a corrected reply that resembles the struck
	// one must still be shown.
	t.captureStruckBubble(cleaned, reason)
	pr.streamMsgID = ""
	pr.streamedBuf.Reset()
	t.setCurrentMsgID("")
}

// correctRound settles the round's reply like settleRound and marks it
// corrected, with the reason beside it, live and in the transcript
// (AgentLoopConfig.CorrectRound). Nothing streamed, nothing to mark. An
// empty reason takes the last mark back, on the page and in the transcript.
func (pr *planRun) correctRound(reason string) {
	t := pr.t
	if strings.TrimSpace(reason) == "" {
		if id := pr.lastCorrectedID; id != "" {
			pr.lastCorrectedID = ""
			t.sse.Send(map[string]any{"kind": "chunk_corrected", "id": id, "reason": ""})
			t.uncorrectLastBubble()
		}
		return
	}
	id := pr.streamMsgID
	if id == "" {
		id = t.getCurrentMsgID()
	}
	cleaned := cleanBubbleText(pr.streamedBuf.String())
	if id == "" || cleaned == "" {
		pr.settleRound()
		return
	}
	if cleaned != strings.TrimSpace(pr.streamedBuf.String()) {
		t.sse.Send(map[string]any{"kind": "chunk_replace", "id": id, "text": cleaned})
	}
	pr.paintHeldBubble(id, cleaned)
	t.sse.Send(map[string]any{"kind": "message_done", "id": id})
	t.sse.Send(map[string]any{"kind": "chunk_corrected", "id": id, "reason": reason})
	pr.lastFinalizedID = id
	pr.lastFinalizedText = cleaned
	t.captureCorrectedBubble(cleaned, reason)
	pr.lastCorrectedID = id
	pr.streamMsgID = ""
	pr.streamedBuf.Reset()
	t.setCurrentMsgID("")
}

// foldRound settles the round's reply like settleRound and shows it folded
// behind line, with detail behind an info icon, live and in the transcript
// (AgentLoopConfig.FoldRound). Nothing streamed, nothing to fold.
func (pr *planRun) foldRound(line, detail string) {
	t := pr.t
	id := pr.streamMsgID
	if id == "" {
		id = t.getCurrentMsgID()
	}
	raw := pr.streamedBuf.String()
	cleaned := cleanBubbleText(raw)
	if id == "" || cleaned == "" {
		pr.settleRound()
		return
	}
	if cleaned != strings.TrimSpace(raw) {
		t.sse.Send(map[string]any{"kind": "chunk_replace", "id": id, "text": cleaned})
	}
	pr.paintHeldBubble(id, cleaned)
	t.sse.Send(map[string]any{"kind": "message_done", "id": id})
	t.foldBubble(id, cleaned, MessageFold{Line: line, Detail: detail})
	// lastFinalizedText is left alone, as for a struck reply: it is what a
	// later reply is deduplicated against, and the revision that replaces
	// this one resembles it by design. It must still be shown.
	pr.streamMsgID = ""
	pr.streamedBuf.Reset()
	t.setCurrentMsgID("")
}

// foldCorrected folds the last reply correctRound marked behind line, live
// and in the transcript, keeping its mark (AgentLoopConfig.FoldCorrected): the
// reply after it did the work and then said it again. Nothing marked, nothing
// to fold.
func (pr *planRun) foldCorrected(line string) {
	id := pr.lastCorrectedID
	if id == "" || strings.TrimSpace(line) == "" {
		return
	}
	fold := MessageFold{Line: line}
	pr.t.sse.Send(map[string]any{"kind": "chunk_folded", "id": id, "line": fold.Line, "detail": fold.Detail})
	pr.t.foldLastCorrectedBubble(fold)
}

// mayShowStruck reports whether a reply about to be struck may be shown at
// all. Only a held stream needs asking: an agent without an output guardrail
// already streamed the text live.
func (pr *planRun) mayShowStruck(text string) bool {
	if !pr.holdStream {
		return true
	}
	enforce := pr.t.guardrailEnforcer()
	if enforce.Check == nil {
		return true
	}
	return !enforce.Check(GuardHookPreOutput, text).Blocked
}

// labelNextRound records the label the loop asked for on the next answer
// bubble (AgentLoopConfig.LabelNextRound). "" cancels a pending one.
func (pr *planRun) labelNextRound(label string) {
	pr.nextLabel = strings.TrimSpace(label)
}

// captureAnswer saves a finalized answer bubble, carrying the pending label
// when the loop asked for one: the page is told to show it and the saved
// message keeps it, so a reload shows the same thing.
func (pr *planRun) captureAnswer(id, text string) {
	label := pr.nextLabel
	if label == "" || strings.TrimSpace(text) == "" {
		pr.t.captureMidTurnBubble(text)
		return
	}
	pr.nextLabel = ""
	pr.t.sse.Send(map[string]any{"kind": "message_label", "id": id, "label": label})
	pr.t.captureLabelledBubble(text, label)
}

// presentationOnlyRound reports whether every tool this round called exists to
// SHOW the user something.
//
// Prose beside one of those is not an answer written too early, which is what
// the length guard is looking for. It is the explanation that belongs with the
// thing being shown, and the tool call IS the delivery, so there is no later
// round that would repeat it and no double to prevent.
func presentationOnlyRound(calls []ToolCall) bool {
	if len(calls) == 0 {
		return false
	}
	for _, c := range calls {
		switch c.Name {
		case "show_link", "show_html":
		default:
			return false
		}
	}
	return true
}

// sideNoteTools are the tools whose call only files away something from the
// conversation: a note, a cortex entry, a link in the graph. A reply written
// beside them is not an answer written early, because nothing they return
// changes it.
//
// Not propose_rule, though it files something too: in chat it asks the owner
// and comes back added or declined, and the reply has to say which. Not
// forget either: it can find nothing to forget, and the prose written before
// it would already have said it was gone.
var sideNoteTools = map[string]bool{"remember": true, "note_to_cortex": true, "link_entities": true}

// sideNoteRound reports whether every tool this round called is a side note.
func sideNoteRound(calls []ToolCall) bool {
	if len(calls) == 0 {
		return false
	}
	for _, c := range calls {
		if !sideNoteTools[c.Name] {
			return false
		}
	}
	return true
}

// sideNoteReply reports whether a round's prose is to be shown as the reply
// because its tools are only side notes. Not for an agent whose output a
// guardrail judges (holdStream): its reply is held until the output check
// clears it, and that check runs on the final round, so it keeps one.
func (pr *planRun) sideNoteReply(calls []ToolCall) bool {
	return !pr.holdStream && sideNoteRound(calls)
}

// finishAfterSideNotes is the loop's FinishAfterTools: the turn ends on the
// prose of a side-note round when that prose is long enough to be the reply
// (a lead-in, "let me note that", is not one) and every note went in cleanly.
// A failed call, or a note that may contradict one saved before, is something
// the user should hear about, so the model gets its round to say so.
func (pr *planRun) finishAfterSideNotes(content string, calls []ToolCall, results []ToolResult) bool {
	if len(content) <= leadInMaxLen || isBuilderAgent(pr.t.agent.ID) || !pr.sideNoteReply(calls) {
		return false
	}
	for i, r := range results {
		if r.IsError || (calls[i].Name == "remember" && strings.Contains(r.Content, findingConflictMarker)) {
			return false
		}
	}
	return true
}

// restoreWithheldLeadIn puts back the prose the length guard took, on the turns
// where the bet it made did not pay.
//
// The guard clears a long tool-round reply on the reasoning that the model will
// say the same thing in its final round, since the loop's history still carries
// the text. Usually true. When it is not, everything the user was going to be
// told is gone and nothing anywhere says so. Observed on a turn that created a
// Jira issue, linked it, wrote 1109 characters about what it had done alongside
// show_link, and then finished with a 30-character "done": the work happened,
// the account of it did not survive, and the only trace was a Debug line about
// an unrelated dedup.
//
// Restores only when what the user ended up seeing is less than half of what
// was taken. A model that genuinely restated its answer clears that bar without
// trying, so the double-emit the guard exists to prevent stays prevented.
//
// The restored text lands after the short reply rather than in its original
// place, which reads slightly out of order. That is the price of only knowing
// the bet failed once the turn is over, and it beats the alternative.
// withholdLeadIn takes back prose a tool round streamed that is long enough to
// be an answer written early (the length guard in onStepHandler), and CLOSES
// its bubble.
//
// Closed, not left open. Open, every later round streamed into it: the bubble
// sat blank above whatever the turn showed next (an approval card, the next
// tool's pills), and the final reply then filled it, ABOVE those, while a
// restored lead-in went in under everything. The live order was the reverse of
// the saved one. Closed, the bubble keeps only this round's tool pills (and
// hides when it has none), the rounds after open below it, and a restore puts
// the text back in it, where it was written.
func (pr *planRun) withholdLeadIn(id, cleaned string) {
	t := pr.t
	t.sse.Send(map[string]any{"kind": "chunk_replace", "id": id, "text": ""})
	t.sse.Send(map[string]any{"kind": "message_done", "id": id})
	// Held, not dropped. The guard is betting the final round will say this
	// again; restoreWithheldLeadIn collects if it does not.
	pr.withheldLeadIn, pr.withheldID = cleaned, id
	t.turnDiag("lead-in-withheld", fmt.Sprintf(
		"%d characters the assistant wrote alongside a tool call were held back: prose that long before a tool is usually an answer written early and repeated at the end, which would show twice. It is restored where it was written if the final answer comes back much shorter.",
		len(cleaned)))
	pr.streamMsgID = ""
	t.setCurrentMsgID("")
	pr.streamedBuf.Reset()
}

func (pr *planRun) restoreWithheldLeadIn(question, shown string) {
	held := strings.TrimSpace(pr.withheldLeadIn)
	id := pr.withheldID
	pr.withheldLeadIn, pr.withheldID = "", ""
	// A turn that ends by ASKING is not one whose answer went missing, and
	// dropping a paragraph in after the question would talk over it.
	if held == "" || strings.TrimSpace(question) != "" {
		return
	}
	visible := strings.TrimSpace(shown)
	if visible == "" {
		visible = strings.TrimSpace(pr.lastFinalizedText)
	}
	if len(visible)*2 >= len(held) {
		return // the final reply carried it, exactly as the guard assumed
	}
	Log("[orchestrate.orch] restoring %d withheld character(s): the final reply came back at %d", len(held), len(visible))
	pr.t.turnDiag("lead-in-restored", fmt.Sprintf(
		"%d characters written alongside a tool call were held back, and the final reply came back at %d, so the held text was restored where it was written rather than lost.",
		len(held), len(visible)))
	// Back into the bubble it was taken from, above what the turn showed
	// after it: the order it was written in, and the order the saved
	// transcript replays (captureMidTurnBubble files it ahead of the reply).
	// A new bubble here landed under the final reply, so the screen and a
	// reload disagreed. No stats on it: the footer belongs on the answer.
	if id != "" {
		pr.t.sse.Send(map[string]any{"kind": "chunk_replace", "id": id, "text": StripMetaTags(held)})
		pr.t.sse.Send(map[string]any{"kind": "message_done", "id": id})
	} else {
		pr.emitBubble(held)
	}
	pr.t.captureMidTurnBubble(held)
}

// guardAskText judges a question the agent is about to put to the user, and
// reports whether it may be asked.
//
// The loop's own pre_output check never sees this text: ask_user carries it in
// the tool's ARGUMENTS, so what reaches core is a tool call, and the exit funnel
// judges Response.Content — which is empty on that path. The text is read here,
// by the app, and delivered here, so this is where it has to be judged.
//
// No revision pass. The loop has already finished by the time a captured ask is
// unpacked, so there is no round to revise in, and the choice is the same one
// the round-cap door faces: ask it or decline. It declines.
func (pr *planRun) guardAskText(q string) (string, bool) {
	enforce := pr.t.guardrailEnforcer()
	if enforce.Check == nil || strings.TrimSpace(q) == "" {
		return q, true
	}
	if dec := enforce.Check(GuardHookPreOutput, q); !dec.Blocked {
		return q, true
	}
	Log("[orchestrate.guardrail] agent=%s blocked a question the agent was about to ask: declining instead of asking", pr.t.agent.ID)
	pr.t.turnDiag("guardrail-ask-blocked",
		"The agent was about to ask the user a question that violated an enforced guardrail. It declined instead, and the turn is NOT waiting on an answer.")
	// The same fresh-context writer the loop uses for a blocked reply, so a
	// declined ask reads like every other decline rather than like a new voice.
	if enforce.Reject != nil {
		if reply := strings.TrimSpace(enforce.Reject(GuardrailHalt{Reason: "pre_output", Request: lastUserText(pr.msgs)})); reply != "" {
			return reply, false
		}
	}
	return "I can't help with that one.", false
}

// lastUserText is the most recent thing the person actually said, for the
// rejection writer to answer.
func lastUserText(msgs []ChatMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return msgs[i].Content
		}
	}
	return ""
}

// emitCapturedAsBubble produces a new bubble for captured
// control-tool text (respond_directly's text, ask_user's
// question). Dedup keys on lastFinalizedText (the LAST shown
// bubble): skip ONLY when this exact text was just shown
// (stream-then-respond_directly with identical content). Two earlier
// guards both dropped real replies and were removed: lastRoundHadContent
// suppressed a 7k reply because the round streamed an 82-char preamble;
// the shownText substring match dropped a 338-char reply because it was
// a substring of a larger earlier block. Exact-match-last-bubble is the
// narrowest dedup that still catches the true duplicate case.
// emitBubble is the raw send, with NO dedup. Split out because an ASK must
// never be suppressed: see the ask_user path below.

// cleanBubbleText is the live chat turn's text boundary: what a bubble shows,
// what the near-duplicate check compares, and what gets persisted as the
// assistant's words all come through here.
//
// Two strips, in order. StripToolCallMarkup removes tool-call XML a model typed
// as prose. StripMetaTags then removes the framework's own reserved markers.
// The second one used to be missing on this path entirely: channels, export,
// the worker and the task runner all scrubbed, but the LIVE reply was scrubbed
// only by the browser at render time, so the STORED transcript kept the markers
// and every surface reading it back (copy, a bridge, a later export of the raw
// row) got them verbatim.
func cleanBubbleText(s string) string {
	return strings.TrimSpace(StripMetaTags(StripToolCallMarkup(s)))
}

func (pr *planRun) emitBubble(text string) string {
	t := pr.t
	// Scrubbed here rather than at each caller: a decline, a captured question
	// and a captured reply all arrive by this door and none of them passes
	// through cleanBubbleText on the way.
	text = StripMetaTags(text)
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	id := fmt.Sprintf("orch-%d", time.Now().UnixNano())
	t.sse.Send(map[string]any{
		"kind": "message",
		"role": "assistant",
		"id":   id,
		"text": text,
	})
	t.sse.Send(map[string]any{"kind": "message_done", "id": id})
	t.emitStats(id, pr.resp, pr.orchStart)
	return id
}

func (pr *planRun) emitCapturedAsBubble(text string) {
	// Scrubbed BEFORE the near-duplicate test below, not just inside
	// emitBubble: lastFinalizedText is already scrubbed, and comparing a
	// scrubbed bubble against an unscrubbed capture would decide the same two
	// texts differently on screen and in the reloaded transcript.
	text = StripMetaTags(text)
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return
	}
	// Suppress when the captured reply repeats the LAST shown bubble
	// without adding to it — the stream-then-respond_directly /
	// stream-draft-then-revised-conclusion case. This catches the "same
	// analysis, different ending" pattern that exact-match missed, and the
	// new-tail half of the test is what keeps a long reply that merely
	// OPENS with a shown lead-in from being swallowed. It is the same
	// predicate appendMidTurnBubbles uses, so the bubbles on screen and the
	// bubbles in the reloaded transcript are decided the same way.
	if last := strings.TrimSpace(pr.lastFinalizedText); last != "" && repeatsWithoutAdding(trimmed, last) {
		Debug("[orchestrate.orch] captured reply (%d ch) is a near-duplicate of last shown bubble (%d ch): suppressing", len(trimmed), len(last))
		return
	}
	Debug("[orchestrate.orch] emitting captured reply as bubble (%d ch, last bubble %d ch)", len(trimmed), len(strings.TrimSpace(pr.lastFinalizedText)))
	id := pr.emitBubble(text)
	// A reply that never streamed (respond_directly, a non-streamed rescue)
	// is not captured as a bubble; the handler saves it as the final
	// message, so the label is noted for that message to pick up.
	if label := pr.nextLabel; label != "" && id != "" {
		pr.nextLabel = ""
		pr.t.sse.Send(map[string]any{"kind": "message_label", "id": id, "label": label})
		pr.t.noteLabelled(trimmed, label)
	}
}

func (pr *planRun) initRoundCaps() {
	t := pr.t
	// maxR is a stretch, not the end of the turn: the round check-ins
	// (round_checkin.go) grant another while the turn is getting somewhere,
	// up to the agent's ceiling, and never below what a presented build plan
	// granted (planBudgetCap).
	pr.maxR = resolveMaxWorkerRounds(t.agent)
	pr.checkins = t.roundCheckinsFor("This turn")
	pr.checkins.floor = func() int { return t.planBudgetCap }
	// absoluteCeiling is the loop's hard MaxRounds, high enough that the
	// check-ins always decide first: the ceiling, plus the most a build plan
	// can grant on top of it.
	pr.absoluteCeiling = pr.checkins.ceiling + buildPlanRoundsPerStep*resolveMaxPlanSteps(t.agent)
	pr.roundCounter = 0
}

func (pr *planRun) onRoundStartHandler() []Message {
	t := pr.t
	t.thinkNewCall()
	pr.roundCounter++
	t.currentRound = pr.roundCounter
	// What a check-in decided (another stretch, or wrap up and why) goes
	// first, and alone: it is the newest thing the model should read.
	if note := pr.checkins.note(); len(note) > 0 {
		return note
	}
	// One pacing note near the end of each stretch, and none otherwise. On
	// rounds with room to spare a note is noise and a CACHE POISON:
	// OnRoundStart appends it right after the user message, but it's
	// ephemeral, so next turn the persisted reply occupies that slot, the
	// prompt prefix diverges there, and the (recurrent/hybrid) worker
	// re-prefills the ENTIRE prompt (the orchestrate turn-2 latency bug).
	// Near a check-in an occasional cache miss is irrelevant.
	const paceAt = 3 // rounds left in the stretch when the note goes out
	if pr.checkins == nil || pr.checkins.stopped != "" || pr.checkins.left() != paceAt {
		return nil
	}
	return []Message{{
		Role: "user",
		Content: fmt.Sprintf(
			"[Round %d: %d rounds left in this stretch. At its end the work is checked, and you get more rounds if you are still making progress on what was asked. If the answer needs many more searches, use plan_set instead of iterating inline.]",
			pr.roundCounter, paceAt,
		),
	}}
}

func (pr *planRun) prepareMessages() {
	t := pr.t
	// Attach any image attachments to the most recent user message
	// so vision-capable LLMs see them. Images are ephemeral — only
	// passed for this turn; not persisted in session history (the
	// raw bytes would balloon the DB).
	pr.llmMsgs = toLLMMessages(markOwnerLookalikes(t.user, pr.msgs))
	if len(t.userImages) > 0 {
		for i := len(pr.llmMsgs) - 1; i >= 0; i-- {
			if pr.llmMsgs[i].Role == "user" {
				pr.llmMsgs[i].Images = t.userImages
				// Seeing a picture is not the same as being able to name one.
				// Without this the model has the pixels and no id, so a request
				// to edit or combine them resolves to whatever handle it DOES
				// have — usually an image it made earlier.
				pr.llmMsgs[i].Content += uploadedImageHandles(len(t.userImages))
				break
			}
		}
	}
	// Append per-turn, message-dependent content (skill/agent trigger hints +
	// triggered-skill instructions, collected into turnContext during sys
	// assembly) onto the LAST user message — AFTER the stable system prompt +
	// tools + history. This keeps the cacheable prefix byte-identical across
	// turns so the worker model reuses it instead of re-prefilling ~16k every
	// turn. The new user message is new each turn anyway, so carrying the
	// hints there costs nothing in cache terms.
	//
	// A kept block that changed since the conversation started goes first:
	// the system prompt still carries the block as it was (keepStanding).
	if notes := pr.standing.notes(pr.llmMsgs); notes != "" {
		pr.turnContext = notes + "\n\n" + pr.turnContext
	}
	if tc := strings.TrimSpace(pr.turnContext); tc != "" {
		for i := len(pr.llmMsgs) - 1; i >= 0; i-- {
			if pr.llmMsgs[i].Role == "user" {
				if strings.TrimSpace(pr.llmMsgs[i].Content) == "" {
					pr.llmMsgs[i].Content = tc
				} else {
					pr.llmMsgs[i].Content += "\n\n" + tc
				}
				break
			}
		}
	}
	// (Auto-inject removed — knowledge retrieval is now exclusively
	// pull-driven via knowledge_search. The LLM decides when to query,
	// scopes the search itself, and reads excerpts before deciding
	// whether to fetch more. Eliminates contamination from
	// tangentially-related chunks getting silently injected, and saves
	// an Embed call per turn for every agent with a corpus.)

	// Dedupe by catalog name, keeping the FIRST occurrence. The framework
	// control tools (find_tools / send_status / stay_silent / keep_going) are
	// force-added by frameworkConversationalTools AND already present in an
	// open-pool agent's base catalog, so they'd otherwise arrive twice and the
	// loop would dedupe them noisily every turn. Both copies are session-wired
	// (the base catalog is built via GetAgentToolsWithSession), so keeping the
	// first is harmless — this just moves the dedupe upstream of the log spam.
	pr.allTools = dedupeToolDefsByName(pr.allTools)
	// Narrow the catalog to what the current machine phase may reach. A
	// phase that names no tools (and every agent with no machine) gets
	// the catalog back unchanged, so this can sit on the main path.
	//
	// Loudly, because this is the one place the agent's reach changes
	// BETWEEN turns of one session — the phase advances and tools the model
	// used two turns ago stop resolving. Silently, that reads to the model
	// as a name it got wrong, and it burns the turn retrying spellings.
	narrowed, phaseDropped, phaseUnmatched, phaseFellBack := pr.mach.narrowCatalog(pr.allTools, t.attachedToolNames)
	if len(phaseDropped) > 0 {
		Log("[orchestrate.orch] machine phase %q narrowed the catalog %d → %d tool(s); dropped: %v",
			pr.mach.Name(), len(pr.allTools), len(narrowed), phaseDropped)
	}
	if len(phaseUnmatched) > 0 {
		// The phase asked for something the catalog doesn't carry under that
		// name. Nothing else reports it: the filter is a name match, so a miss
		// looks exactly like a phase that meant to allow fewer tools.
		Log("[orchestrate.orch] machine phase %q names %d tool(s) not in this agent's catalog: %v",
			pr.mach.Name(), len(phaseUnmatched), phaseUnmatched)
	}
	if phaseFellBack {
		// Every name missed. The literal reading of that is "no tools", which
		// is both unlikely to be meant and unsurvivable — it takes the control
		// plane with it, so the model can neither answer nor leave the phase.
		Log("[orchestrate.orch] machine phase %q matched NOTHING in this agent's catalog: running the full %d-tool catalog rather than none",
			pr.mach.Name(), len(narrowed))
		t.turnDiag("machine_phase_tools_unmatched", fmt.Sprintf(
			"phase %q allows %v, and NONE of those names exist in this agent's catalog, so the phase ran with the full catalog instead of an empty one. Fix the phase's tool names: they must match the catalog exactly, and a remote MCP tool is exposed as \"<server>_<tool>\" in lowercase (getConfluencePage on the server is atlassian_getconfluencepage here).",
			pr.mach.Name(), pr.mach.phase.Tools))
	} else if len(phaseUnmatched) > 0 {
		t.turnDiag("machine_phase_tool_missing", fmt.Sprintf(
			"phase %q allows %v, but %v are not in this agent's catalog under those names, so the phase ran without them. Tool names in a phase must match the catalog exactly: a remote MCP tool is exposed as \"<server>_<tool>\", not its raw remote name.",
			pr.mach.Name(), pr.mach.phase.Tools, phaseUnmatched))
	}
	pr.allTools = clientToolsLast(t.withToolScript(narrowed))
	// Last change to the catalog: a model too small for all of it gets the
	// largest schemas behind load_tool. Before the mounted note and the
	// roster, so neither names a tool that was not sent.
	pr.fitCatalogToWindow()
	t.noteMountedTools(pr.allTools)
	// The catalog the model ACTUALLY receives. The full-surface line above
	// runs before this narrowing, so on a machine turn it reports the wider
	// pre-phase set — which is what sent a reader chasing catalog size when
	// the phase filter was what moved.
	if len(phaseDropped) > 0 || len(phaseUnmatched) > 0 {
		effective := make([]string, 0, len(pr.allTools))
		for _, td := range pr.allTools {
			effective = append(effective, td.Tool.Name)
		}
		Log("[orchestrate.orch] session=%s phase=%s tools_to_llm_effective[%d]=%v",
			pr.sessID, pr.mach.Name(), len(pr.allTools), effective)
	}
	// The catalog is final here, so the blocks that describe it can be
	// written. Still the tail of the system prompt, exactly where they were.
	pr.appendCatalogPromptBlocks()
	// pre_input guardrail: judge the incoming request at the door so a
	// topical/disclosure rule ("never mention salary") is caught before the
	// model's answer reaches anyone. It runs alongside round 1, which the loop
	// holds until it answers (inputGuardrailGate), so the person waits on one
	// model call rather than two.
	pr.inputGate = t.inputGuardrailGate(pr.llmMsgs)
	// A step that relays an earlier step's answer sends it as rendered, with no
	// model call (machineRelay); a refusal from the check above takes
	// precedence, which the loop sees to.
	pr.relay = t.machineRelay()
	// What the USER actually said, captured before the loop writes on it. The
	// loop appends turn-scoped context (the image manifest) and prepends the
	// date stamp to this same trailing message in place, and the graph extractor
	// below runs after that — so reading it afterwards would file the
	// framework's own scaffolding as things the user stated.
	pr.userSaid = LatestUserContent(pr.llmMsgs)
	if pr.checkins != nil {
		pr.checkins.asked = pr.userSaid
	}
}

func (pr *planRun) runLoop() {
	t := pr.t
	pr.orchStart = time.Now()
	// Everything above this line happened while the person waited and nothing
	// was accounting for it: [agent_loop] turn time starts on the next line.
	t.prep.done()
	// The changing block goes last, so the cached prefix runs up to it.
	pr.sys += pr.activity
	pr.activity = ""
	Debug("[orchestrate.orch] entering RunAgentLoop (msgs=%d tools=%d sys_chars=%d)", len(pr.llmMsgs), len(pr.allTools), len(pr.sys))
	// What the prompt is MADE OF, every turn. Without this, "the turn is slow
	// and the prompt is 205k" is a number with nowhere to go: the system
	// prompt, the tool catalog and the conversation are all plausible and only
	// one of them is ever the answer. Cost is one marshal of the catalog per
	// turn, against a request that is about to process every one of these
	// tokens anyway.
	logPromptComposition("plan", pr.sessID, pr.sys, pr.allTools, pr.llmMsgs)
	// The session rides the loop's context, so a tool an app handed the loop
	// (ToolSessionFromContext) can reach what the user attached to the message.
	at := len(pr.llmMsgs) - 1
	asked := ""
	if at >= 0 {
		asked = pr.llmMsgs[at].Content
	}
	var hist []Message
	pr.resp, hist, pr.loopErr = t.app.RunAgentLoop(pr.sess.ContextWithSession(pr.orchCtx), pr.llmMsgs, pr.loopConfig())
	// The turn as the model saw it, for the reply to keep: the next turn
	// replays it so its conversation starts as this one's last request did.
	t.sent = sentTurn(hist, at, asked)
	pr.stopKeepalive()
	// Consume the silence flag. stay_silent writes ToolSession.Silenced and,
	// until now, nothing read it: the only thing that worked was agent_loop's
	// hardcoded break, which ends the LOOP. Recording it on the turn is what
	// lets the plan driver honor "this turn is now closed" — the promise the
	// tool's own result makes to the model.
	if pr.sess != nil && pr.sess.Silenced {
		t.turnClosed = true
		t.silenceReason = pr.sess.SilencedReason
	}
	// Off-hot-path graph population: after a clean turn, best-effort extract the
	// entity relationships THIS TURN stated into the graph — both halves of it.
	// Single-flight + cooldown + own goroutine (never blocks the turn,
	// self-throttles on the shared GPU); gated off by default.
	//
	// The reply is included for the reason foldExtractText spells out: in an
	// assistant that investigates, the user asks and the ANSWER carries the
	// entities. Passing only what the user said fed the extractor the half of
	// the conversation least likely to contain a relationship.
	if pr.loopErr == nil {
		// Close the books on what this turn said it would do. A turn that called
		// a tool retires whatever was outstanding; one that ended on a fresh
		// promise and did nothing records it for the next turn to answer for.
		if pr.resp != nil {
			recordTurnCommitment(t.udb, t.chatSessionID(), pr.resp.Content, t.calledAnyTool())
		}
		if graphExtractAllowed(t.agent, t.inferredDisabled) && t.factsNS() != "" && t.appMemoryWriteRefusal() == "" {
			maybeExtractGraph(t.udb, t.factsNS(),
				turnExtractText(pr.userSaid, pr.resp, t.readPastMemory()), t.app.WorkerChat)
		}
	}
	{
		respLen := 0
		if pr.resp != nil {
			respLen = len(strings.TrimSpace(pr.resp.Content))
		}
		errStr := ""
		if pr.loopErr != nil {
			errStr = pr.loopErr.Error()
		}
		Debug("[orchestrate.orch] RunAgentLoop returned (elapsed=%s, resp.content=%dch, ctx.err=%v, orchCtx.err=%v, loopErr=%q, capturedSteps=%d, capturedReply=%dch, capturedQuest=%dch, capturedForm=%d)",
			time.Since(pr.orchStart),
			respLen,
			t.ctx.Err(), pr.orchCtx.Err(), errStr,
			len(pr.capturedSteps),
			len(pr.capturedReply),
			len(pr.capturedQuest),
			len(pr.capturedFormSteps),
		)
	}
}

func (pr *planRun) finish() (steps []PlanStep, question, directReply string, err error) {
	// The turn's last gate. Whatever a return path below hands back becomes the
	// persisted assistant message, and there are seven of them (a decline, a
	// bare question, a carded question, captured steps, a captured reply, the
	// implicit respond_directly text, and the empty fallthrough). Named returns
	// mean one defer covers them all, so a new return path added later cannot
	// forget to scrub.
	// Markers first, then the house-style enforcers, matching what every other
	// persisting surface does to its saved copy. The dedupe that runs later
	// (appendMidTurnBubbles weighs the drained bubbles against directReply)
	// stays apples-to-apples because captureMidTurnBubble applies the same two.
	defer func() {
		question = prompts.ApplyRuleEnforcers(StripMetaTags(question))
		directReply = prompts.ApplyRuleEnforcers(StripMetaTags(directReply))
	}()
	// Deferred so it sees what the turn actually ended up showing, including
	// the bubbles the branches below emit.
	defer func() { pr.restoreWithheldLeadIn(question, directReply) }()
	t := pr.t
	// Catch a final round whose OnStep didn't fire (rare — happens
	// when the loop terminates between content stream and the OnStep
	// dispatch). Finalize and treat it as the last finalized bubble.
	finalID := pr.streamMsgID
	if finalID == "" {
		finalID = t.getCurrentMsgID()
	}
	if finalID != "" {
		t.sse.Send(map[string]any{"kind": "message_done", "id": finalID})
		streamed := pr.streamedBuf.Len() > 0
		if streamed {
			pr.lastFinalizedText = cleanBubbleText(pr.streamedBuf.String())
		}
		pr.lastFinalizedID = finalID
		// Persist the final round's narration too — same gap as the
		// per-round capture in onStepHandler, only on the rare path
		// where the loop terminates after streaming but before OnStep.
		// Only text streamed THIS round may take a pending label; with
		// none, lastFinalizedText is an earlier bubble's.
		if streamed {
			pr.captureAnswer(finalID, pr.lastFinalizedText)
		} else {
			t.captureMidTurnBubble(pr.lastFinalizedText)
		}
		pr.streamMsgID = ""
		t.setCurrentMsgID("")
	}
	// Stats land on the last bubble we finalized. RunAgentLoop returns
	// only the last round's resp; the turn's output and thinking totals
	// come from OnResponse (thinkResponse).
	if pr.lastFinalizedID != "" {
		t.emitStats(pr.lastFinalizedID, pr.resp, pr.orchStart)
	}
	// Loop end conditions:
	//   1. A control tool fired → orchCtx is canceled (but t.ctx
	//      is still live). Captured state below drives dispatch.
	//   2. Loop hit MaxRounds → resp may carry content; treat as
	//      implicit respond_directly.
	//   3. Loop ended naturally (no tool call this round) → resp.Content
	//      is the implicit reply.
	//   4. Real error (network, LLM, etc.) → return it.
	if pr.loopErr != nil && t.ctx.Err() == nil && pr.orchCtx.Err() == nil {
		return nil, "", "", pr.loopErr
	}
	if len(pr.capturedFormSteps) > 0 {
		// Multi-step form — render as a single block with all the
		// steps; client walks the user through them one at a time
		// and submits a compiled answer at the end. Return a brief
		// placeholder as the captured question so the caller's
		// session-persistence logic has something to record.
		block := map[string]any{
			"kind":  "block",
			"type":  "ui_ask_form",
			"id":    fmt.Sprintf("askform-%d", time.Now().UnixNano()),
			"steps": pr.capturedFormSteps,
		}
		t.sse.Send(block)
		t.askBlock = block // saved with the question, so a reload draws the form
		if t.session != nil {
			t.session.AwaitingUserConfirm = true
		}
		return nil, fmt.Sprintf("(form with %d question%s)", len(pr.capturedFormSteps), plural(len(pr.capturedFormSteps))), "", nil
	}
	if pr.capturedQuest != "" {
		// A QUESTION is output too, and until now it was the one kind that
		// left unjudged. ask_user's text rides in the tool's arguments, so the
		// loop's exit funnel cannot see it — core is handed a tool call, not a
		// reply — and both branches below deliver it straight to the user.
		//
		// A rule is as easily broken by asking as by answering: "never mention
		// salary" is violated by "should I tell them Dana earns 90k?" exactly
		// as it is by saying so.
		if decline, ok := pr.guardAskText(pr.capturedQuest); !ok {
			// A blocked ask does NOT park the turn. AwaitingUserConfirm would
			// leave the session waiting on an answer to a question nobody was
			// shown, and the next turn's gated tools would unlock on the
			// strength of a confirmation that never happened.
			pr.emitBubble(decline)
			return nil, "", decline, nil
		}
		// A bare question — no options — renders as PROSE, not a card. The card
		// used to render always ("consistent affordance"), but with no buttons
		// its only control is a textarea floating directly above the composer,
		// which is already a textarea: two identical answer boxes for one
		// question, and the card one gates the turn. The card earns its place
		// exactly when it has choices to click. AwaitingUserConfirm is still
		// set: it is still an ask, and the next turn's gated tools (agent CRUD
		// after a Builder confirmation) depend on the flag, not the rendering.
		if len(pr.capturedOptions) == 0 {
			// emitBubble, NOT emitCapturedAsBubble. The near-duplicate guard is
			// right for a REPLY (a repeat is noise) and catastrophic for an ASK:
			// the model routinely streams a lead-in ("Several things are
			// ambiguous:") and then captures a question that BEGINS with those
			// same words, which scores as a duplicate on longest-common-prefix
			// and drops the entire ask. AwaitingUserConfirm is still set below,
			// so the turn ended parked on a question the user was never shown —
			// a lead-in, a colon, and nothing. Live, in Guides. A repeated
			// sentence is a cosmetic cost; a swallowed question is a dead turn.
			pr.emitBubble(pr.capturedQuest)
			if t.session != nil {
				t.session.AwaitingUserConfirm = true
			}
			return nil, pr.capturedQuest, "", nil
		}
		// With options, the card is the whole point: click-to-choose.
		block := map[string]any{
			"kind":     "block",
			"type":     "ui_ask",
			"id":       fmt.Sprintf("ask-%d", time.Now().UnixNano()),
			"question": pr.capturedQuest,
			"options":  pr.capturedOptions,
			"multi":    pr.capturedMulti,
		}
		t.sse.Send(block)
		t.askBlock = block // saved with the question, so a reload draws the card
		// Mark this session as awaiting user confirmation. Gated tools
		// (agent CRUD) will fire on the NEXT user turn after this
		// pause — without this flag, those tools refuse to run.
		if t.session != nil {
			t.session.AwaitingUserConfirm = true
		}
		return nil, pr.capturedQuest, "", nil
	}
	if len(pr.capturedSteps) > 0 {
		// Plan_set's pre-amble narration already streamed; the plan
		// card will render below. The plan goes past the lead first on the
		// consultant and hybrid levels (lead_plan_check.go).
		return pr.checkPlanWithLead(pr.capturedSteps), "", "", nil
	}
	if pr.capturedReply != "" {
		pr.emitCapturedAsBubble(pr.capturedReply)
		return nil, "", pr.capturedReply, nil
	}
	if pr.resp != nil && strings.TrimSpace(pr.resp.Content) != "" {
		// Implicit respond_directly path — the LLM streamed text in
		// its final round but didn't call any control tool. The
		// per-round finalizer already finalized that bubble; we
		// just need a clean copy for the persisted history.
		clean := cleanBubbleText(pr.resp.Content)
		// Emit unconditionally and let emitCapturedAsBubble's near-duplicate
		// check decide whether to actually show it. The old guard ("nothing was
		// finalized this turn") was too coarse: the forced-final-answer rescue
		// calls T.LLM.Chat NON-streaming (core/agent_loop.go), so its content was
		// never streamed — but if ANY mid-turn narration bubble rendered first,
		// lastFinalizedText was non-empty and the guard dropped a brand-new final
		// synthesis from the LIVE path while still persisting it (visible in
		// history, blank on screen). emitCapturedAsBubble already suppresses only
		// a TRUE near-duplicate of the last streamed bubble, so the normal
		// streamed-then-rescued repeat is still deduped, and a genuinely different
		// final answer now renders as its own bubble.
		pr.emitCapturedAsBubble(clean)
		return nil, "", clean, nil
	}
	// No content anywhere. If the loop ran out of its round budget (rather
	// than ending naturally or being deliberately silenced via stay_silent,
	// which returns from inside the loop without HitRoundCap), don't leave
	// the user staring at a blank turn — say so explicitly so they can narrow
	// the ask or retry instead of assuming the agent is broken. This is the
	// "ran out of turns, got nothing back" failure (common for retrieval-heavy
	// agents that exhaust rounds mid-investigation).
	// Ended on a credential draft with nothing said: the person has the next
	// step, and the reply says what it is.
	if msg := t.credentialWaitReply(); msg != "" {
		pr.emitCapturedAsBubble(msg)
		return nil, "", msg, nil
	}
	if pr.resp != nil && pr.resp.HitRoundCap {
		t.turnDiag("round-cap", "This turn ran out of worker rounds before finishing: raise the round limit or narrow the ask.")
		msg := "I ran out of working rounds for this turn before I could finish, and didn't have a partial answer to show. Try narrowing the question, or ask me to continue and I'll pick up from here."
		// Same as the resp.Content path above: gate on the near-duplicate check,
		// not a coarse "already rendered something" boolean, so this shows even
		// after a mid-turn narration bubble.
		pr.emitCapturedAsBubble(msg)
		return nil, "", msg, nil
	}
	// Nothing captured and nothing said. Reaching here with a loop error means
	// the error was DROPPED by the guard above, which only reports when neither
	// context is still good — and an LLM that cannot be reached is precisely the
	// case that hangs until the turn's deadline and then fails. So the one
	// failure a user is most likely to hit was the one that returned no content
	// and no error: the thread kept their message, grew no reply, and the
	// composer re-enabled. Indistinguishable from being ignored.
	//
	// A deliberate cancel is not a failure and stays quiet — the caller already
	// reports that in its own words.
	if pr.loopErr != nil && !errors.Is(t.ctx.Err(), context.Canceled) {
		t.turnDiag("llm-unreachable", "The model could not be reached for this turn: "+pr.loopErr.Error())
		return nil, "", "", pr.loopErr
	}
	// A turn the model closed with stay_silent produced nothing on purpose,
	// and the caller saves it as that (persistQuietTurn). This branch used to
	// say stay_silent "never lands here"; it does, and a deliberate silence was
	// reported as a turn that failed to produce a reply.
	if t.turnClosed {
		return nil, "", "", nil
	}
	// No error, no content, no cancel, no silence: a turn that produced nothing
	// for a reason nobody recorded. Say so rather than rendering a blank: the
	// round-cap branch above already sets that precedent, and a silent turn
	// reads as the assistant ignoring the request.
	if t.ctx.Err() == nil {
		t.turnDiag("empty-turn", "This turn produced no reply and reported no error.")
		return nil, "", "", fmt.Errorf("the turn finished without producing a reply")
	}
	return nil, "", "", nil
}

// loopConfig is the AgentLoopConfig for the orchestrator round: the prompt
// and catalog, the callbacks the loop fires (methods on planRun), and the
// budget governors. Read alongside runLoop, which is the call.
func (pr *planRun) loopConfig() AgentLoopConfig {
	t := pr.t
	return t.withLoopBase(AgentLoopConfig{
		// A web turn its person sent: they are likely to answer, maybe after
		// a pause, so the conversation is cached an hour (core cachePlanForCall).
		PersonTurn: t.attended,
		// A machine step's reply_with: the reply IS the text, and no model runs.
		// Empty on every other turn.
		PreEmptedReply: pr.relay,
		// The pre_input check. A terminal-rule block ends the turn on its
		// decline; a steer reruns round 1 with the directive in place.
		FirstRoundGate: pr.inputGate,
		SystemPrompt:   pr.sys,
		Tools:          pr.allTools,
		// A machine phase may pin the tier for turns spent in it.
		// TierUnset (no machine, or a phase that names no model) follows
		// the route stage exactly as before. Resolved with the route key
		// above so the two cannot disagree — see turnRouting.
		TierOverride:         pr.tierPin,
		DynamicTools:         pr.dynamicTools(),
		ToolFallbackResolver: pr.toolFallback(),
		Stream:               pr.streamHandler,
		ReasoningStream:      t.thinkChunk,
		OnResponse:           t.thinkResponse,
		OnStep:               pr.onStepHandler,
		OnWait:               pr.t.waitNotice(""),
		OnPromptDigest:       pr.stamp.digest,
		OnRoundStart:         pr.onRoundStartHandler,
		// Route the loop's silent correction guards into this session's ⚠
		// diagnostics trail, so a re-prompt the framework issued on the user's
		// behalf (e.g. named-a-tool-but-didn't-call-it) leaves a breadcrumb
		// instead of vanishing into Debug logs.
		OnDiag: t.turnDiag,
		// One-shot advice for the failure-shape guard: three hits on one wall
		// means the arguments aren't what's wrong, so ask a model that can
		// ANSWER instead of nudging the one that's stuck. See consult.go.
		// Only on the levels that work with the lead (leadConsult).
		Consult: t.leadConsult(),
		// Settle the rejected round's streamed bubble before a correction
		// re-prompts, so the retry opens a fresh bubble instead of
		// concatenating into an orphaned one (the double-emit fix).
		SettleRound:  pr.settleRound,
		RetractRound: pr.retractRound,
		// The turn judge's corrections keep the reply they take back on
		// screen, struck through with the reason; a grounding correction's
		// follow-up is shown under a "Correction" label. Both saved, so a
		// reload shows what happened.
		StrikeRound:    pr.strikeRound,
		CorrectRound:   pr.correctRound,
		FoldRound:      pr.foldRound,
		FoldCorrected:  pr.foldCorrected,
		LabelNextRound: pr.labelNextRound,
		// Feed view_video's sampled frames to the model on the next round so it
		// actually sees the clip instead of describing it blind.
		DrainViewImages: pr.sess.DrainViewImages,
		BeforeToolRound: func() { SnapshotImageRefs(pr.sess) },
		// Hand over the recent-image ids when the user is talking about a
		// picture. The space can't live in the tool schema (it changes on every
		// image operation and would re-pay cold prefill), but the newest user
		// turn is the volatile tail that never caches anyway — same place the
		// date stamp goes, and free for the same reason.
		TurnNotes: func(user string) string {
			dates := t.datesTurnNote(UserLocation(t.user))
			framework := turnNotes(pr.sess, t.udb, t.chatSessionID(), user, dates, t.speakerRoleNote())
			notes := t.withFleet(t.withBulletins(framework))
			// The one-time ask about an idle open item is for the person in
			// this conversation, so it rides the main turn only, never a
			// worker or a dispatched agent.
			ask := t.openItemTurnNote(user)
			// What the note is made of: a long one costs the prompt cache, and
			// the loop's warning says only how long.
			Debug("[orchestrate.turn-notes] agent=%s: bulletins %d, framework %d (dates %d), open-item ask %d chars",
				t.agent.ID, len(notes)-len(framework), len(framework), len(dates), len(ask))
			if ask != "" {
				if notes != "" {
					notes += "\n\n"
				}
				notes += ask
			}
			if t.dictated {
				if notes != "" {
					notes += "\n\n"
				}
				notes += dictatedNote
			}
			if t.spokenReply {
				if notes != "" {
					notes += "\n\n"
				}
				notes += spokenReplyNote
			}
			return notes
		},
		// Last look before the reply goes out: is it true about what this turn
		// actually did? Backstops the phrase-list guards on the shapes they don't
		// know. See turn_judge.go.
		TurnClaimJudge: t.claimJudge(t.ctx),
		// The lead's review of a turn that did work, when this agent asks for one
		// (lead_review.go).
		TurnReview: t.leadReviewer(t.ctx),
		// A held reply the review sends back was never seen: dropped, not
		// folded, and the revision is the reply (reviewsReplies).
		DiscardRound: pr.discardRoundFn(),
		// What ran for this turn BEFORE the loop did — the machine steps. The
		// loop cannot see them (they run during system-prompt assembly, on a
		// session of their own), so without this the judge reads a turn whose
		// step did the searching as a turn that did nothing and convicts the
		// reply for reporting it.
		PriorWork: t.priorWorkForJudge,
		// And what this agent's own scheduled runs already filed into the
		// thread — the work a recap is about, which this turn did not do.
		PriorReports: t.priorReportsForJudge,
		// And what EARLIER turns of this conversation ran, so a reply asked to
		// write up the work so far is read as the recap it is rather than as a
		// claim about a turn that called nothing.
		PriorTurnWork: t.priorTurnWorkForJudge,
		// And whether the reply KNOWS what it asserts. Scope is the notes the
		// memory block marked unchecked, so a turn holding none never reaches a
		// model call. See grounding_judge.go.
		TurnGroundingJudge: t.app.turnGroundingJudge(t.ctx),
		TurnSourceJudge:    t.app.turnSourceJudge(t.ctx),
		//
		// The SAME slice the prompt was built from, not a second read of the
		// store. Re-reading here once scoped the judge to every marked note the
		// agent had while an incognito prompt contained none — so the judge ran
		// on a turn it is documented never to run on, and could convict the
		// reply for failing to attribute a note the model was never shown. One
		// slice, rendered and judged, makes the scope true by construction
		// rather than by two reads agreeing about a condition either could
		// forget. (facts() now enforces incognito itself, so a second read would
		// agree today — the point stands for whatever the next condition is.)
		UncheckedClaims:    t.uncheckedClaims(pr.facts),
		DeliveredCount:     func() int { return len(pr.sess.Images) + len(pr.sess.Videos) + len(pr.sess.Files) + pr.bgSent.files() },
		Backgrounded:       func() bool { return pr.sess.Detach.Any() },
		BackgroundWork:     backgroundWorkOf(pr.sess, func() string { return "" }),
		BackgroundEstimate: func() string { return pr.sess.Detach.EstimateText() },
		// Catch a reply that presents a picture the turn never produced, while
		// the loop can still do something about it. The dispatch path has had
		// this since the phantom-delivery work; interactive chat never did, so
		// the only protection here was recoverClaimedDelivery — a backstop that
		// ships a staged file and has nothing to say when there is no file. A
		// generation that failed left the caption standing on its own.
		PhantomDeliveryRefs: func(reply string) []string {
			if pr.bgSent.files() > 0 {
				return nil // another turn sent what this one started
			}
			return phantomDeliveryRefs(pr.sess, reply, pr.produced.producedKind())
		},
		// An authoring turn may not finish on a reply over tools it never
		// verified: the build check runs first. See buildGapsFinishCheck.
		FinishCheck: t.finishCheck(),
		FinishUnmet: t.buildGapsUnmet(),
		// Drain mid-flight user injections EACH ROUND so the orchestrator
		// incorporates them during inline work — not just at plan-step
		// boundaries / synthesis. Without this, a note injected while the
		// orchestrator iterated inline sat in the queue until end-of-turn,
		// so the agent "kept doing what it was doing" and only acknowledged
		// the note at synthesis. Separate hook from OnRoundStart (which is
		// the always-returns-content budget pacer); InjectionDrain MUST
		// return empty when nothing's queued or the pre-finalize re-drain
		// would loop. drainNotes() empties the shared queue, so the
		// plan-step/synthesis drains coexist (first drain wins).
		InjectionDrain: drainWithDeliveries(func() []Message {
			// What this round already streamed is settled into its own
			// bubble before a note the person wrote is taken in. The last
			// check before the turn finishes drains here with the answer
			// still open, and the reply to the note was written into that
			// answer, above the note. A no-op when nothing streamed.
			//
			// That check runs before the output guardrail judges the answer.
			// Streamed live, it is on screen already and settling only closes
			// it; held for the guardrail, it has not been judged, so it is
			// dropped instead of painted, and the reply after the note is
			// judged as any final reply is.
			if t.personNotePending() {
				if pr.holdStream && pr.streamedBuf.Len() > 0 {
					pr.retractRound()
				} else {
					pr.settleRound()
				}
			}
			notes := t.drainNotes()
			if len(notes) == 0 {
				return nil
			}
			block := notesContextBlock(notes)
			if block == "" {
				return nil
			}
			return []Message{{Role: "user", Content: block}}
		}, pr.bgSent),
		// plan_set fixation guard. Once the model has had plan_set
		// rejected planSetDropThreshold times this turn, drop it from the
		// catalog so it physically can't keep re-submitting the same
		// vacuous plan (a real Qwen loop — see planSetRejects above).
		RoundToolFilter: func(name string) bool {
			// A phase's deny holds for tools that arrive AFTER the catalog was
			// narrowed — a temp tool authored mid-turn, a credential minting its
			// own, a lazily hydrated custom tool. Those never pass through
			// narrowCatalog, so without this the one control written to keep a
			// step off a tool could be walked around by creating it again under
			// the same name.
			if t.machine.Denies(name) {
				return false
			}
			return !(name == "plan_set" && pr.planSetRejects >= planSetDropThreshold)
		},
		// The round right after a plan_set rejection skips thinking — the
		// model was burning huge thinking budgets deliberating itself back
		// into plan_set. Consume the flag so it applies to exactly one round.
		RoundChatOptions: func() []ChatOption {
			if pr.forceNoThinkAfterReject {
				pr.forceNoThinkAfterReject = false
				return []ChatOption{WithThink(false)}
			}
			return nil
		},
		// ContextSize is deliberately UNSET: RunAgentLoop now fills it from
		// the running tiers for every loop in the tree, and its answer is
		// better than the one that was here. This asked for the LEAD window,
		// which a turn running on the worker tier can exceed — the loop can
		// escalate mid-turn, so the budget has to be safe for whichever tier
		// it lands on, and only the smaller window is.
		// LLM-driven compaction: when the model calls compact_context (it
		// just consumed a long output it's done with), force an aggressive
		// shed on the next round.
		RoundCompactNow: func() bool {
			if pr.compactRequested {
				pr.compactRequested = false
				return true
			}
			return false
		},
		// MaxRounds is only the safety ceiling. The round check-ins
		// (StopRound) grant the turn a stretch of maxR at a time while it is
		// getting somewhere, and never less than a presented build plan
		// granted. Most chat turns need 1-3 rounds and never reach a check.
		MaxRounds:        pr.absoluteCeiling,
		RoundStretch:     pr.maxR,
		FinishAfterTools: pr.finishAfterSideNotes,
		StopRound:        pr.checkins.stop,
		// Escalation policy hook (confirm.go): calls through a
		// credential flagged "Require confirm" park on an in-chat
		// approval card; every other NeedsConfirm tool (delete_agent
		// etc.) auto-approves as before so nothing hangs on stdin.
		Confirm:        t.confirmFuncFor(pr.sess),
		ConfirmRefusal: t.confirmRefusal,
		// Control tools end the round immediately. If the LLM bundles
		// ask_user with create_agent in the same response, only ask_user
		// fires and the turn pauses for the user's actual answer.
		RoundAbortTools: orchestratorAbortTools,
		// (No SingleFireGroups for image/video producers anymore.
		// Under the old auto-attach architecture, multiple find_image
		// calls in one batch produced multiple unintended attachments
		// — the group was the structural fix. With the new write-
		// to-workspace + explicit workspace(attach) flow, multi-fire
		// of producers is intentional: the user CAN ask for "three
		// ducks" and the LLM produces three workspace files + three
		// attach calls. The architecture itself enforces deliberate
		// per-file delivery now.)
		ChatOptions: []ChatOption{
			WithRouteKey(pr.routeKey),
			WithThink(pr.think),
		},
	})
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// dynamicTools is the loop's feed of temp tools made mid-turn: none for an
// agent held to exactly its own tools.
func (pr *planRun) dynamicTools() func() []AgentToolDef {
	if pr.exactTools || pr.leadPlansOn {
		return nil
	}
	return pr.t.dynamicNewTempTools(pr.sess)
}

// toolFallback resolves a tool the model names that is not in the catalog
// (a lazy custom tool): none for an agent held to exactly its own tools, or a
// dropped tool could still be reached by naming it.
func (pr *planRun) toolFallback() func(string) (AgentToolDef, bool) {
	if pr.exactTools || pr.leadPlansOn {
		return nil
	}
	return pr.t.lazyToolDef
}
