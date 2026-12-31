package orchestrate

import (
	"context"
	"sync"
	"sync/atomic"

	. "github.com/cmcoffee/gohort/core"
)

// inflightCancels keys per-session cancel funcs so /api/cancel can
// abort an in-flight runner. Keyed by sessionID; runner cleans up
// its own entry on exit.
//
// inflightConnectors does the same for the per-turn NetworkConnector
// so the chat surface can flip privacy LIVE mid-turn: when the user
// toggles Private ON during a running turn, the privacy endpoint
// looks up the active connector and calls SetAllowed(false). All
// in-flight + subsequent tool refusal sites re-read Allowed() on
// each call, so the flip propagates immediately. Keyed by the person
// and the session, as inflightCancels is: a session ID alone let
// anybody signed in open the network of somebody else's Private turn.
// inflightConnector is a running turn's connector, and whether its agent is
// forced Private, which a live flip may not open.
type inflightConnector struct {
	conn   *NetworkConnector
	forced bool
}

var (
	inflightCancels    sync.Map // runSessKey(user, sessionID) -> context.CancelFunc
	inflightConnectors sync.Map // runSessKey(user, sessionID) -> inflightConnector
	// inflightRedirects holds each running chat turn's redirect, for a person
	// who sends something to do instead (redirectTurn).
	inflightRedirects sync.Map // runSessKey(user, sessionID) -> *turnRedirect
)

// turnRedirect is how a running turn is redirected: soft stops it between
// its steps (WithSoftStop), hard as Stop does, and asked records that it was
// redirected, so the turn says why when it saves what it did.
type turnRedirect struct {
	soft, hard context.CancelFunc
	asked      *atomic.Bool
}

// Per-agent limits fall back to these when the agent record leaves
// the field at zero (older records, freshly cloned starters). Kept
// modest — agents that need more should set the field explicitly so
// the budget shows up in the editor.
const (
	defaultMaxPlanSteps    = 5
	defaultMaxWorkerRounds = 15 // 15 rounds + the 5 wrap-up grace rounds (grace only arms at MaxRounds >= 10)
	minWorkerRounds        = 6  // floor: a too-low per-agent cap starves multi-step tasks (fetch → send) and forces a mid-action wrap-up; the cap is a MAXIMUM, so this never forces extra rounds on a snappy agent
	// maxWorkerRoundsCeiling is the highest per-agent round cap the editor
	// and the authoring tools OFFER. Not enforced at run time —
	// resolveMaxWorkerRounds floors a too-low value and has no upper clamp —
	// so this is a guard against a typo costing a fortune, not a limit the
	// runtime believes in.
	//
	// It exists as a constant because the number was written out by hand in
	// three places (the editor's Max, the authoring tool's parameter
	// description, the suggest text) and every one of them said 20 while
	// Builder's own seed asked for 45. The editor's copy was not merely
	// stale, it was ENFORCED: the value the framework ships for its own
	// authoring agent could not be typed into the form that sets it. Three
	// hand-written copies of a bound is three chances to be wrong and no
	// mechanism to notice.
	maxWorkerRoundsCeiling = 60
	// buildPlanRoundsPerStep is how many execution rounds each build-plan
	// step grants once Builder calls present_build_plan. A step is
	// typically draft script → test → fix → verify → mark_step_done, so
	// ~4 rounds/step. The grant lands on top of the round count already
	// spent exploring, giving execution its own runway.
	buildPlanRoundsPerStep = 4
)

func resolveMaxPlanSteps(a AgentRecord) int {
	if a.MaxPlanSteps > 0 {
		return a.MaxPlanSteps
	}
	return defaultMaxPlanSteps
}

func resolveMaxWorkerRounds(a AgentRecord) int {
	if a.MaxWorkerRounds <= 0 {
		return defaultMaxWorkerRounds
	}
	if a.MaxWorkerRounds < minWorkerRounds {
		return minWorkerRounds // floor a too-low explicit setting so it can finish
	}
	return a.MaxWorkerRounds
}

// orchestratorAbortTools names the tools that close an orchestrator round the
// moment they succeed: the turn is now waiting on the user, on a direct reply,
// or on a plan.
var orchestratorAbortTools = []string{"ask_user", "ask_user_form", "respond_directly", "plan_set",
	// A drafted credential has no secret until the person enters it on the
	// card: nothing built against it can work this turn, so the turn ends
	// here, as it does on a question, and resumes when they say it is set.
	"draft_api_credential", "draft_oauth_credential"}

// workerAbortTools is the orchestrator's set MINUS plan_set — a worker step is
// already inside a plan and has none to set.
//
// Derived rather than retyped. These were two literals hundreds of lines apart,
// with the relationship stated only in a comment; the test guarding it grepped
// the source for `strings.Count(src, "RoundAbortTools:") >= 2` and for the
// worker literal, so adding a fifth abort tool to the orchestrator left the
// worker set stale and the test green. Subtracting from the real list makes the
// relationship the compiler's problem.
var workerAbortTools = func() []string {
	out := make([]string, 0, len(orchestratorAbortTools))
	for _, n := range orchestratorAbortTools {
		if n != "plan_set" {
			out = append(out, n)
		}
	}
	return out
}()

// chatTurn is the per-request state shared across the runner
// pipeline (plan → step* → synthesis → consolidation). Bundling the
// (ctx, sse, udb, user, agent) quartet here keeps method signatures
// honest about what's actually shared vs. per-step input — a step
// only takes its own (prior, cur), the rest is on the receiver.
//
// Memory is cached per-turn: loaded once on first access so each
// pipeline phase sees the same snapshot, and any notes the
// consolidator writes in the background goroutine don't race the
// already-fired prompt injection.
type chatTurn struct {
	app *OrchestrateApp
	ctx context.Context
	// attended: the person the turn is for sent it from their own signed-in
	// browser (sendRun.attended), so they are at the keyboard. Unset on every
	// other turn: a fire, a wake, a dispatch, a background send. Carried to
	// the turn's ToolSession.Attended, which the admin-only unconfined
	// bypass keys on.
	attended bool
	// adminProved: the person the turn is for is an admin, sent it from
	// their own signed-in browser (attended), and from an address on
	// admin_allowed_ips. What an app asked from this turn may do as an
	// admin (apphandlers.Ask.Admin). Unset on every other turn, so a
	// schedule, wake, dispatch or background send is never an admin there.
	adminProved bool
	// appChangeProved: a turn run for the person's own request (Make live,
	// an Anvil install or restore) that proved they are an admin. It only
	// keeps a shared app shared through their change (provedAppChange);
	// for anything else the turn is not an admin's.
	appChangeProved bool
	// memUser and memDB are whose memory this turn reads and writes when that
	// is not user's: an app's agent run for someone other than its owner runs
	// on the owner's account, and remembers in that person's own copy, the
	// one the app's chat keeps for them (memory_scope.go memName/memStore).
	// Empty on every other turn, where memory is user's.
	memUser string
	memDB   Database
	// commitAsked is set once the turn has been told to commit verified
	// work in an app's history, so it is told once (uncommittedWorkNotice).
	commitAsked bool
	// foldersSeen is each app folder in the workspace as it stood when the
	// turn began, or after its last checkout or publish here, by its path in
	// the workspace; foldersTaken says the turn's starting look was taken;
	// unsavedAsked is set once the turn has been told about a folder it
	// changed and did not save (unsavedFolderNotice).
	foldersSeen  map[string]folderMark
	foldersTaken bool
	unsavedAsked bool
	// checksSeen is each app folder's checks as the app had them when the
	// turn began or the folder was checked out, each check's JSON by its
	// name; checksHeld counts the times the turn's reply was held for
	// rewriting one (rewrittenChecksNotice).
	checksSeen map[string]map[string]string
	checksHeld int
	// folderChecks is a check of a working copy that is not installed
	// (CheckAppFolder): each page check loads it through a preview made for
	// that one load, beside any preview the person has open.
	folderChecks bool
	// beforeReview runs as the lead review starts: the run opens the bubble
	// of a reply it holds, so the review's step has somewhere to be shown.
	beforeReview func()
	// holdSynth holds a planned turn's write-up unseen for the lead's review,
	// and heldSynth is the one held (runner_worker.go).
	holdSynth bool
	heldSynth *heldReply
	// blocksShown are the ids of the app cards this turn has put on the
	// page, so a card updated in place is told from a new one (toolMu).
	blocksShown map[string]bool
	// folderAssets is that working copy's assets folder, whose files each
	// page check's preview serves (customapps preview_files.go).
	folderAssets string
	// via names what made this turn's app changes for its person, for the
	// app's history ("Anvil" for an install from Anvil); empty is the turn's
	// agent, or nobody for a person's own change (changedVia).
	via string
	// savedBroken is what is wrong with the app the last save on this turn
	// went through with (its page dead, a data source failing), "" when it
	// works as far as the save could tell (appWrite.brokenExit).
	savedBroken string
	// assetRenders counts the pictures app_def has had the image generator
	// draw this turn, against ImageGenHardCap.
	assetRenders int
	// prep measures how long the person waited before their message reached a
	// model. nil on every turn that is not a live send — a fire, a dispatch, a
	// test — and every method on it tolerates that.
	prep *prepClock
	sse  *sseWriter
	// view is a display-only stream for a turn with no page of its own (an
	// MCP ask, a background hand-off): its tool calls are drawn there, so
	// someone who opens the thread mid-turn watches them land. Only what a
	// page draws goes to it (shown); everything that behaves differently
	// with a person present still asks sse, which stays nil.
	view *sseWriter
	// askChain is the agents that handed this run over, nearest last: their
	// ask-before-every-call marks bind this run too (ask_first.go).
	askChain []string
	// neverUnattended is what the run's gate holds whether or not the tool
	// asks on its own (autonomousGate.holds: a never-unattended mark, or a
	// tool set to Ask), set only on a run nobody is watching: asksFirst sends
	// such a call to the gate, which refuses it. nil with a person present.
	neverUnattended func(string) bool
	// askConversation is the conversation a handed-over run answers to, for
	// a run with no session of its own: an "Allow for this session" given
	// there covers it too (ask_first.go).
	askConversation string
	// changeThread and sentBy are a handed-over run's, for its change
	// approvals (change_approval.go): the thread it works in, which a run
	// with no session of its own asks under, and the agent that sent it.
	// Without the thread every such run asked under one blank session, and
	// an approval given to one covered the next.
	changeThread, sentBy string
	// sender is the turn that sent this run (agents(run)), nil on a turn of
	// its own. A sent run has no viewer, and the calls it and the runs it
	// sends in turn make are asked in the nearest chat up this chain that
	// somebody is watching (watchedTurn); the card names the sender.
	sender *chatTurn
	// askBlock is the ask card this turn ended on (ui_ask with options, or
	// ui_ask_form), saved on the question's message so a reload redraws it.
	askBlock map[string]any
	// waitingRefusal is what the model is told after an approval card timed
	// out and was kept for later (keepForLater), read once by confirmRefusal.
	// Guarded by bubblesMu.
	waitingRefusal string
	// approvals is this turn's queued mode: once a card went unanswered, later
	// calls that ask are kept at once (approval_resume.go). Guarded by
	// bubblesMu.
	approvals approvalQueue
	// changeAsk, when set, answers the owner's approval of a change in place
	// of the chat card (change_approval.go). Tests set it; nil uses the card.
	changeAsk func(prompt, detail string, yes []string) string
	// awaitingCredential is the credential this turn drafted, waiting for the
	// person to enter its secret (awaitingSecret names it): the turn ends on
	// the draft, and says so if the model said nothing (credentialWaitReply).
	awaitingCredential, awaitingSecret string
	// askVia is the question card of the turn that DISPATCHED this one, for a
	// sub-turn that has no viewer of its own. A run an agent starts for the
	// user is the user's run: a change the sub-run wants the owner to approve asks
	// the person watching the calling turn, as a direct run asks them, rather
	// than refusing because nobody watches the sub-run. Set by the inline
	// agents(run) path; nil everywhere else.
	askVia func(prompt, detail string, yes []string) string
	// editRefusal is the limit of a Builder run another agent sent
	// (ToolSession.ToolEditRefusal, builder_delegation.go): what that agent
	// may not use, this run may not build into an app either. Nil on an
	// owner's own run.
	editRefusal func(toolName, credName string) string
	udb         Database
	user        string
	agent       AgentRecord
	// machineTools is the catalog a machine's steps draw from, built at
	// most once per turn and only when a step actually names tools (see
	// chatTurn.machineCatalog). The turn's own session does not exist
	// when a step runs, so this is a session of the step's own — the
	// same shape a pipeline sub-run uses.
	machineTools []AgentToolDef
	// workPlan is this turn's tracked-plan group (AgentRecord.WorkPlan),
	// built at most once because the six tools close over ONE plan.
	workPlan *WorkPlanToolSet
	// todo is this turn's to-do list (work_plan.go), made on first use.
	todo *turnTodo
	// machineSess is the session those tools were resolved against —
	// held because the approval hook reads session state to find which
	// credential a call rides on.
	machineSess *ToolSession
	// machineThread is where the machine cursor lives on a run with no web
	// session: a channel inbound, a wake or a delegation keeps its own thread,
	// and without somewhere to keep the cursor the agent's machine never ran
	// there at all. See cursorThread.
	machineThread *ChatSession
	// machineEphemeral marks a machineThread that is never stored: a run that
	// starts fresh each time (a delegation, a scheduled fire) walks from the
	// first step and keeps no position between runs. See saveCursorThread.
	machineEphemeral bool
	// machineTrace is what the machine did with this turn's message before the
	// model saw it: one Framework record per step it ran (the router's
	// decision, a delegate's answer). Stored with the reply's tool runs so a
	// channel message's card shows the routing, which otherwise happened
	// outside every trace. See machineStepTrace.
	machineTrace []PersistedToolCall
	// attachedToolNames is what this turn's ATTACHMENTS minted: the tools
	// of the agent's attached sources and pipelines, by name.
	//
	// Tracked because a phase's Tools list must not silently revoke them.
	// The list is a selection out of the worker pool — that is the pool
	// the picker offers and the only one an author is choosing from — and
	// an attachment is a separate, deliberate grant made in the Sources
	// picker. Subtracting one because it was not on a list it was never
	// offered on is a decision nobody made. See narrowCatalog.
	attachedToolNames map[string]bool
	// activityWrapped names the tools wrapToolsForActivity has wrapped this
	// turn, so a later pass over the whole catalog (finalizeDispatchCatalog)
	// wraps only the rest instead of scanning a result twice. Guarded by
	// activityMu: a fan-out's items wrap their catalogs from this turn at
	// once (markActivityWrapped, activityWrappedHas).
	activityWrapped map[string]bool
	activityMu      sync.Mutex
	// priorWork is what ran for this turn BEFORE its loop began — machine
	// steps, and whatever a step delegated. Guarded by toolMu.
	priorWork []string
	// cortexReports is the standing activity this turn's prompt was given
	// (cortexContextLines). The judge reads it alongside the thread's own
	// reports: a forked session carries none of those, and its agent recapping
	// what the prompt told it was otherwise convicted as invention.
	cortexReports []string
	// givenBulletins is the bulletin posts withBulletins put on this turn's
	// request, for the claim judge (TurnClaimEvidence.Given): what the
	// assistant was handed, so relaying it is not convicted as invention.
	// Its own mutex: toolMu is held across parts of the tool-call path.
	givenMu        sync.Mutex
	givenBulletins []string
	// fleetNote is an overseer's fleet line (withFleet), worked out once per
	// turn: working it out moves the agent's last-turn mark, so a second loop
	// in the same turn (a machine's steps) would otherwise find nothing new.
	// fleetNoted says it has been. Both under givenMu.
	fleetNote  string
	fleetNoted bool
	// request is the person's message this turn answers, "" on a wake; every
	// session the turn mints carries it (ToolSession.Request).
	request string
	// detach is this TURN's background-job ledger, shared by every session the
	// turn mints. It has to live here rather than on a session because a plan
	// runs each step on its OWN session (runWorkerStep), so a per-session cap
	// gives a three-step plan three allowances and the user three deliveries for
	// one request. Same reasoning as stagedFiles below. Minted on first use so
	// no construction site has to remember it.
	detach     *DetachLedger
	detachOnce sync.Once
	// dispatchSess is the run's own session when this turn only assembles the
	// catalog of a channel or dispatch run (dispatchExtraTools). That run
	// knows its conversation; a session this turn mints does not, so work it
	// hands to the background would have nowhere to be delivered.
	dispatchSess *ToolSession
	// turnClosed records that a control tool ended this turn — today
	// stay_silent, whose tool result promises "this turn is now closed".
	// It closes the LOOP it fires in (agent_loop breaks server-side), but a
	// plan's steps are driven by an ordinary for-loop OUTSIDE that call, so
	// without this the queue kept running: the model said it was done and then
	// watched nine more rounds of its own work it could no longer stop.
	//
	// Set from ToolSession.Silenced after a loop returns — that flag was
	// written by the tool and read by nobody.
	turnClosed bool
	// silenceReason is why stay_silent closed the turn, in the model's words,
	// for the card a quiet turn is saved as (persistQuietTurn).
	silenceReason string

	// blockMarked records that this turn already carries the stopped mark, so
	// a rule caught at two hooks leaves one glyph rather than two. Guarded by
	// toolMu. See markTurnBlocked.
	blockMarked bool

	// guardrailBlocks counts DISTINCT enforced-guardrail blocks across THIS
	// turn, at any hook — one per (rule, attempt), however many times the agent
	// repeats that attempt. Lives on the turn because the check hook and the
	// halt predicate are separate callbacks that must agree on one count —
	// escalation is a property of the turn, not of a single interception point.
	//
	// Distinct, because the threshold exists to catch a context REPHRASING to
	// slip a guard, and repetition of one refused call is the opposite shape:
	// an agent stuck on something it cannot do, which ending the turn does not
	// help. See guardrailBlockKey.
	guardrailBlocks int

	// guardrailBlockKeys is the set behind that count, and guardrailBlockTotal
	// the raw tally including repeats — what the owner notification and the
	// server log report, since "blocked 9 times, 1 distinct" is the reading
	// that says stuck rather than evasive.
	guardrailBlockKeys  map[string]bool
	guardrailBlockTotal int

	// guardrailRulesHit names each DISTINCT rule that blocked something this
	// turn, in order. The block path already logs the rule to the server log and
	// drops a session breadcrumb; this keeps it in reach of the CALLER, so a
	// background run can put the rule in its ledger entry instead of finishing
	// with a status that says nothing about why.
	guardrailRulesHit []string

	// guardrailStopped records that a guardrail stopped the turn's answer, not
	// only one of its actions: a block on the request itself or on the reply.
	// A block on an action leaves the rest of the turn to run, and a
	// background run that did so reports what it did (guardrailStoppedTurn).
	guardrailStopped bool

	// diagAgentID / diagSessionID identify the trail for a turn that has no
	// live *session — a scheduled fire, a monitor wake, a dispatched sub-agent.
	// Those turns still fire guards, and without this every breadcrumb they
	// dropped went nowhere (turnDiag returned early on the nil session). Set by
	// the caller that owns the session record.
	diagAgentID   string
	diagSessionID string

	// guardrails caches this turn's enforcement set (see guardrailEnforcer).
	guardrails *guardrailEnforcement

	// doneCalls is what this turn's calls did, in order, as the loop reported
	// them (guardrail_done.go): what a pre_action check is shown as already
	// done. Its own mutex: a round's calls are reported from the loop while
	// a check may be reading.
	doneMu    sync.Mutex
	doneCalls []doneCall

	// scanner is this turn's tool-result injection scanner and scannerInit
	// records that we tried to build it (nil is a real answer — no LLM wired —
	// and must not be retried on every tool call). Its own mutex: toolMu is
	// held across parts of the tool-call path this runs inside of. See
	// chatTurn.toolScanner in toolscan.go.
	scanMu      sync.Mutex
	scanner     ToolScanner
	scannerInit bool
	// reachNames is the tools this turn reaches through the agents it may
	// hand work to, worked out once (reachToolNames).
	reachOnce  sync.Once
	reachNames []string

	// scanTaint is what THIS turn has been told to do by content it read —
	// one entry per detection, holding the flagged span.
	//
	// Its presence is what makes the turn tainted: while it is non-empty, the
	// pre_action gate widens and every consequential call is judged against
	// what the injection asked for. Guarded by scanMu, because a detection can
	// land from a parallel tool call while another is being judged.
	scanTaint  []string
	taintJudge TaintedActionJudge
	// resultPolicies is the tool-result policy each wrapped tool got, by tool
	// name, so a call that finishes after moving to the background is given
	// the same treatment it would have had inline (detachedResult).
	resultPolicies sync.Map
	taintInit  bool
	// outboundTools names the wrapped tools that can carry data OUT. Read by
	// the widened pre_action gate on a tainted turn; see guardrailActionGate.
	outboundTools map[string]bool
	// outboundActions narrows that per ACTION for a grouped tool, whose
	// Caps are the union of its actions' and so say network-capable on
	// every call. Present only for tools that declare per-action caps;
	// absent means the whole tool is the unit of reach. See callIsOutbound.
	outboundActions map[string]map[string]bool
	// actionDescs is what each action of a wrapped tool does, in the
	// framework's own words (Tool.ActionDescs), for the tainted-action
	// judge to read a call by. Under scanMu.
	actionDescs map[string]map[string]string
	// taintBlocks counts actions stopped by that check, so the diagnostic can
	// say whether the tightening did anything.
	taintBlocks int
	// scanDetections counts injection-scan detections on this turn, including
	// the ones that never taint it.
	//
	// Separate from scanTaint on purpose. Taint is recorded only when
	// scanTightens(agent) — an owner who disabled the tightening still gets the
	// detection, the banner and the audit entry, and a run that read hostile
	// instructions is worth flagging to them whether or not the follow-up check
	// was armed. Reading scanTaint here would make the flag disappear for
	// exactly the agents whose owner turned the enforcement off.
	scanDetections int
	// scanFound is each detection's span, in order, so a dispatch can tell
	// its caller what was found while it ran (fenceAgentRun). Bounded.
	scanFound []string

	// machine is the phase this turn is running under, if the agent has a
	// machine (machine.go). Lives on the turn because change_phase can
	// move it MID-turn, and the end-of-turn handoff has to close over
	// where the turn actually ended rather than where it started.
	// phaseChanges caps that tool at maxPhaseChangesPerTurn.
	machine      turnMachine
	phaseChanges int

	// Appeal state for contestable rules (guardrail_appeal.go). appealOffer is
	// the block the agent is currently invited to dispute — nil when there is
	// nothing to appeal, which is what makes the tool refuse rather than invite
	// speculative use. appealSpent caps it at one attempt per turn, so a context
	// probing for a wording that gets through cannot grind. appealWon records
	// rules an appeal cleared, and the check hook honours it for the rest of the
	// turn: without that the very next round re-blocks on the same blind verdict
	// and the win evaporates.
	appealOffer *guardrailAppealOffer
	appealSpent bool
	appealWon   map[string]bool

	// gapsShown is the set of build gaps the model has already been shown this
	// turn, by report_build_gaps or by the finish check, which shows a set once.
	gapsShown string
	// buildWorkSeen says whether this turn has done build work, once its
	// checks are built (chatTurn.buildWork).
	buildWorkSeen func() bool

	// appTools are extra per-run tools supplied by the HOST APP dispatching this
	// turn (e.g. a workbench's co-author tool that writes into the open document's
	// record store). Injected into the orchestrator's catalog so the agent can call
	// them; the host builds them as closures with its own data access, so core/
	// orchestrate stays ignorant of the app's storage. Empty for ordinary runs.
	appTools    []AgentToolDef
	// recordKind: sent from a record's page or window (recordSend), the
	// record's kind ("machine", "pipeline"), so the tools beyond the record's
	// own step down behind load_tool (catalog_window_fit.go). "" for any
	// other send: the same conversation opened in Agents is full.
	recordKind  string
	queue       *injectionQueue   // pending mid-flight user notes for this session
	session     *ChatSession      // mutable session pointer so drained notes can be persisted
	privateMode bool              // per-turn: drop internet tools from worker pool
	network     *NetworkConnector // SHARED instance: ctx + sess.Network + inflight registry all reference this same pointer so SetAllowed flips propagate to every read site mid-turn
	// inferredDisabled is the per-turn snapshot of the user's "Fresh"
	// toggle preference — when true (or when agent.DisableInferred is
	// true), the Reference Memory layer is suppressed for this turn:
	// memory_save / memory_search / memory_forget stripped, synthesis
	// auto-ingest skipped, skills classifier suppressed (skills emit
	// derived chunks via self-training). Combined helper
	// t.inferredOff() returns the effective state. The Knowledge layer
	// (uploaded files) and Explicit Memory (facts) are unaffected.
	inferredDisabled bool
	spokenReply      bool     // per-turn: the page will read the reply aloud (spokenReplyNote)
	dictated         bool     // per-turn: the message was written out from speech (dictatedNote)
	userImages       [][]byte // decoded image attachments from the chat panel; attached to the orchestrator's last user message
	// convo is the conversation a run with no session of its own answers in
	// (a channel message's thread), for the consultant's context.
	convo []ChatMessage
	// fromDesktopClient is true when THIS request came from the gohort-desktop
	// viewer (its proxy stamped the bridge key). Gates RUNNING the
	// from_client_* tools, so local-machine capabilities are reachable only
	// from the desktop app, never a remote browser/phone on the same account.
	fromDesktopClient bool
	// chatPageSend is true when a person sent this turn from a chat page, in
	// any app. Gates OFFERING the from_client_* tools: they are in the list on
	// every such turn, so the list (and the prompt cache) does not change with
	// the app a conversation is started from. Scheduled, channel and
	// dispatched turns, where they could never run, leave them out.
	chatPageSend bool

	// topic is the snake_case slug used to scope memory_save /
	// memory_search to a per-subject bucket. The LLM picks the slug
	// via the topic= arg when it calls those tools — there is no
	// auto-classifier. Empty defaults to generalTopic. Stays on the
	// turn for sub-agent dispatches that want to inherit a parent's
	// scope (agents_grouped_tool.go:run carries it forward).
	topic string

	// staticTempToolNames is the set of persistent temp tool names
	// that were included in the orchestrator's static catalog at
	// turn start. dynamicTempTools filters these out of its per-
	// round output so the same temp tool isn't both in the static
	// set AND surfaced freshly on every round.
	staticTempToolNames map[string]bool

	// mountedToolNames is every tool the model was handed directly this turn,
	// recorded where the catalog becomes final (noteMountedTools). load_tool
	// reads it so asking to load a tool that is already callable answers
	// "already loaded" instead of pulling a same-named pool entry in as a
	// second definition.
	mountedToolNames map[string]bool

	// lazyCustomToolNames is the set of custom (temp) tools that take
	// arguments and are therefore presented to the LLM by name +
	// description only (in a prompt section), NOT as full tool defs.
	// They're loaded on demand via load_tool — keeping their verbose
	// schemas out of the per-turn catalog. Zero-arg custom tools skip
	// this (name+desc IS their schema, so they stay directly callable).
	lazyCustomToolNames map[string]bool
	// lazyToolGroups is the turn's collapsed groups of lazy tools, by the
	// "group:" name load_tool takes (tool_groups.go).
	lazyToolGroups map[string]toolGroup

	// toolSuccessNoted dedupes use recording within a turn (noteToolUsed,
	// under toolMu): a loop calling one tool twenty times records once.
	toolSuccessNoted map[string]bool

	// loadedCustomTools tracks which lazy custom tools the LLM has
	// pulled in via load_tool this turn. The DynamicTools feed surfaces
	// a lazy tool's full def only once it's here, so the schema enters
	// the catalog exactly when the model commits to using it.
	loadedCustomTools map[string]bool

	// lazyCustomToolDefs maps a lazy custom tool's name to its full
	// (already activity-wrapped) AgentToolDef, so load_tool can return
	// the schema + mark it loaded without rebuilding the temp-tool set.
	lazyCustomToolDefs map[string]AgentToolDef

	// consultCount counts one-shot advice calls spent this turn, across BOTH
	// surfaces that make them (the consult tool and the agent loop's
	// failure-shape guard), so the per-turn cap can't be doubled by using one
	// of each. See consult.go.
	consultCount int

	// agentOwnTools is the set of custom tools UNIQUELY attached to this
	// agent (appended from agent.Tools), excluding ones skipped because
	// they're already in the user's persistent pool. The agent's deliberate
	// kit — first-classed in the lazy split; pool-shared tools stay lazy.
	agentOwnTools map[string]bool
	// appOwnsTools marks a turn of an app's agent whose app holds its own
	// tools (AppSpec.OwnTools): the person's pool is not loaded for it.
	appOwnsTools bool
	// appToolsMapped marks the agent's tool list as mapped for its app
	// (app_needs.go), once per turn.
	appToolsMapped bool
	// seedsIndexed marks an install that indexed a collection's seed
	// files, whose text the folder then holds as indexed (app_owned.go).
	seedsIndexed bool
	// memNS caches factsNS for the turn (app_memory.go); memNSSet says it
	// was worked out.
	memNS    string
	memNSSet bool

	// dispatchableFleet result, memoized for the turn. Computing it lists
	// all agents from the DB; the three consumers (agents prompt block,
	// trigger hints, active-thread block) each called it independently, so
	// it re-listed + re-logged 3× per turn. fleetDone gates the memo (a nil
	// catalog is a valid result, so use a flag rather than a nil check).
	fleetCatalog []AgentRecord
	fleetDone    bool

	// activeWorkspaceID carries the session's active managed-workspace ID
	// ACROSS the per-step / inline sessions of a single turn. Each call to
	// newToolSession() mints a fresh ToolSession whose WorkspaceDir defaults
	// to the agent family's folder; without this, a workspace(create) isolation
	// switch made in one authoring step is lost in the next step's fresh
	// session — a script written into the isolated workspace then can't be
	// found when a later step tries to run it (the dropped-file symptom
	// Builder hit). newToolSession restores this; the post-call capture in
	// runPlan / runWorkerStep writes back any switch the step performed.
	// Empty = no managed workspace active yet → the agent family's folder.
	activeWorkspaceID string

	// stagedFiles are the workspace files THIS turn's tools created, carried
	// across the per-step sessions the same way activeWorkspaceID is. The
	// delivery backstop needs to know what the turn made, and a turn makes
	// things in several sessions while the workspace root it writes into is
	// shared with every other turn this user has.
	stagedFiles []string
	stagedMu    sync.Mutex

	// Active orchestrator bubble id — set by runPlan's streamHandler
	// when text begins, cleared by onStepHandler at the round
	// boundary. wrapToolsForActivity reads this to attach tool_call
	// and tool_result SSE events to the right bubble so the user
	// sees inline tool affordances on the right message.
	currentMsgID string
	currentMu    sync.Mutex // guards currentMsgID (handler runs in goroutines)

	// Ids of the attachments this turn delivered, kept so the persisted
	// assistant message can point at them and a reloaded thread still shows
	// its pictures. Accumulated at the SSE flush — the one place every
	// delivered image passes through, across the turn's several step
	// sessions — and drained onto the final message. They land under the
	// final bubble rather than the mid-turn one that produced them, which a
	// stored message has no id to distinguish anyway.
	// machineToolList lists the agent's own tools for its machine's routing
	// steps (MachineTurn.Tools), set from the turn's tool session before
	// the machine walks.
	machineToolList []string

	deliveredAtt []string
	// sent is the turn as the model last saw it, from the orchestrator
	// loop's returned history (keepSent), handed to the reply that closes
	// the turn (withDelivered) and then cleared.
	sent []Message
	// The same for what is not a picture (a song, a video, a document).
	deliveredFiles []deliveredFile
	// sentFiles is each file this turn has sent, by name and contents, so a
	// second attach of the same file from another step's session is not sent
	// again: a plan with a "make and attach" step and a "deliver" step sent
	// one Word document twice. Guarded by attMu.
	sentFiles map[string]bool
	attMu     sync.Mutex

	// lastUsage holds the most-recent assistant-turn stats payload
	// (tokens, throughput, elapsed) captured by emitStats. handleSend
	// reads + clears it when persisting the assistant ChatMessage so
	// the saved record carries per-message usage — the AgentLoopPanel
	// then renders the same hover-only stats footer on session reload
	// that it shows live via the SSE stats event.
	lastUsageMu sync.Mutex
	lastUsage   *ChatMessageUsage

	// think tracks the model's reasoning for the live "Thinking" line and
	// the footer's thinking time. See runner_thinking.go.
	think thinkProgress

	// midTurnBubbles collects every finalized assistant bubble the
	// turn streams BEFORE the final synthesis/respond_directly/question.
	// runPlan's onStepHandler and runWorkerStep's onStep append to it
	// as each round closes with non-empty text; handleSend drains it
	// into sess.Messages immediately before the final assistant message,
	// so a reloaded session replays the same sequence the user saw live
	// instead of only seeing the closing reply (the gap the user
	// reported — "anything it writes mid-turn is lost").
	bubblesMu      sync.Mutex
	midTurnBubbles []ChatMessage
	// labelledText/labelledAs are the last labelled bubble's saved text and
	// label, so the final reply that dedups it away can inherit the label
	// (finalReplyLabel). Guarded by bubblesMu.
	labelledText string
	labelledAs   string

	// pipelineDepth tracks recursion into pipeline-mode sub-agents.
	// Capped at maxPipelineDepth so a pipeline tool calling another
	// pipeline tool calling another doesn't tear through the budget.
	pipelineDepth int

	// dispatchChain carries the IDs of agents already invoked higher
	// up in this dispatch chain. agentsRunAction refuses to dispatch
	// to an agent already in the chain — catches cycles like A→B→A.
	// Includes the current turn's agent ID when propagated to a
	// sub-turn.
	//
	// Its LENGTH is also how deep the chain runs (chatTurn.dispatchHops),
	// which is what all three run targets check against maxDispatchDepth.
	// A separate depth counter used to live here and measured neither
	// thing correctly; see dispatchHops for what it got wrong.
	dispatchChain []string

	// dispatchOrigin carries the dispatch authority of the agent that
	// ORIGINATED this chain, when this turn is itself a sub-run. nil means this
	// turn IS the origin (a human-driven turn, a scheduled fire, a monitor wake).
	//
	// It exists because a dispatch allow-list was only ever a ONE-HOP fence:
	// every check ran against the immediate caller, so A(allow:[B]) → B, then
	// B(allow:[C]) → C, and A reached C while its list said "B and nothing
	// else". Depth and cycle guards both miss this — the chain is short and
	// acyclic; what grows is AUTHORITY. Carried unchanged down every hop and
	// never widened, so a chain can only ever narrow.
	//
	// Same principle the network connector already enforces one field up: a
	// sub-agent can never be more permissive than its host.
	dispatchOrigin *dispatchAuthority

	// agentDispatchCounts caps repeated agents(action="run") dispatches to the
	// SAME target within one user turn (keyed by target agent ID). Distinct from
	// dispatchCounts above (that one keys on (name,args) and only caps cacheable
	// READ tools — agent dispatch is state-mutating, so it's exempt there). It's
	// also distinct from dispatchChain, which measures how DEEP the chain runs
	// and catches cycles, and so never sees a chat agent re-firing agents(run,
	// X) round after round at the same level. This accumulates across the whole
	// turn and is the hard stop for the "answers and runs the app over and
	// over" loop — which the signature-based agent_loop guard also misses
	// because each sub-run returns different text. NOT propagated to
	// sub-turns; resets per user message.
	//
	// Guarded by dispatchMu, NOT toolMu: the cap is a read-modify-write, the
	// three run targets all reach it, and sibling dispatches can be in flight
	// at once. toolMu is held across parts of the tool-call path a dispatch
	// runs inside of, so taking it here would be re-entrant.
	agentDispatchCounts map[string]int
	dispatchMu          sync.Mutex

	// ownerDB / ownerUser are the FLEET view — set on phantom-
	// dispatched (and other foreign-user) runs where the runtime
	// identity (udb / user) is a synthetic per-chat user that owns
	// sessions/memory/facts, but the AGENT RECORDS themselves live
	// in the original owner's per-user DB. Without this split,
	// renderAvailableAgentsBlock + agents(action="run") would scope
	// to the synthetic user's DB and find no peers — leaving the LLM
	// to either hallucinate plausible names ("OSINT Family Tracker")
	// or refuse to dispatch. Unset on direct interactive turns where
	// udb already owns the fleet.
	ownerDB   Database
	ownerUser string

	// requesterName / requesterChannel describe the HUMAN behind this turn when
	// one is identifiable and is not the owner — the contact name and surface on
	// an inbound channel message. Consumed by chatTurn.requester() so a guardrail
	// can name an audience instead of being written for the worst-case asker.
	//
	// requesterName is attacker-controlled (a contact chooses their own display
	// name); it is never what decides the owner classification. Both empty on
	// interactive owner turns and on agent-to-agent dispatch, where there is no
	// third party to name.
	// Deferred authoring catalog — an Author-flagged agent's authoring tools,
	// held out of the inline catalog (which costs ~18.7k tokens on every turn)
	// and served through load_tool instead. THESE MAPS ARE OWNED BY
	// registerLazyAuthoringTools, which creates them; nothing else may create or
	// replace them. That ownership is the lesson of v0.5.692's panic-and-revert:
	// the first attempt borrowed lazyCustomToolDefs, whose lifecycle belongs to
	// setupCustomTools — which runs LATER and rebuilds its maps, so the borrowed
	// entries were first a nil-map write and then, guarded, would have been
	// silently discarded.
	deferredAuthoringDefs   map[string]AgentToolDef
	deferredAuthoringLoaded map[string]bool
	// authoringLazyPrompt is the "Authoring tools (load before use)" index that
	// replaces the deferred catalog in the system prompt. Empty for Builder
	// (inline catalog) and for agents that cannot author.
	authoringLazyPrompt string
	// builderOnDemandIndex is the index lines of Builder's less-used building
	// tools, gathered from both catalogs they join and rendered once under
	// builderOnDemandIndexHeader (deferBuilderOnDemandTools).
	builderOnDemandIndex []string

	requesterName    string
	requesterChannel string
	// requesterOwnerHandle records that this channel inbound came from the OWNER's
	// own handle, as the transport reported it and the bridge confirmed it. Set
	// only on the channel path, where the runtime identity is synthetic and
	// therefore says nothing about who is actually typing.
	requesterOwnerHandle bool
	// requesterHandle is the transport's raw attribution of who sent this — the
	// phone/email/chat-id an inbound arrived from. Kept alongside the boolean
	// above because the boolean answers only "is this the owner", and an
	// authorized-identities roster has to be matched against the handle itself.
	// Empty everywhere except the channel path. Never set from message content.
	requesterHandle string

	// currentRound mirrors the orchestrator loop's round counter so
	// mid-loop tool handlers (e.g. present_build_plan) know where they
	// are in the budget. Updated at the top of every round.
	currentRound int
	// planBudgetCap is the absolute round number the budget is lifted to
	// once Builder presents a build plan: set to currentRound +
	// buildPlanRoundsPerStep × len(steps) when present_build_plan fires.
	// 0 = no plan grant. Lets a plan's EXECUTION phase get its own rounds
	// on top of whatever exploration already cost — so mapping the API
	// doesn't starve the build+verify rounds. Never lowers the budget.
	planBudgetCap int

	// skillsActive is vestigial (always empty) — skills are no longer
	// in-context-activated. Kept because the main knowledge_search passes
	// it as the "scope skills" arg (empty = agent's own corpus only).
	skillsActive []SkillRecord

	// embedMemo caches query embeddings for the duration of ONE turn, keyed by
	// the exact query text — so a query embedded more than once this turn (the
	// recall-hint nudge embeds the user message at prompt-assembly time; a
	// same-turn knowledge_search / memory_search that passes the same text, which
	// the tool docs steer the model to do, would otherwise embed it again) costs
	// a single round-trip. Retrieval tools run in goroutines, so guard with mu.
	embedMemo   map[string][]float32
	embedMemoMu sync.Mutex

	// hintedDocIDs is the set of knowledge doc_ids the recall-hint nudge surfaced
	// THIS turn. fetch_knowledge_doc checks it to log whether a pull acted on a
	// hint — the "did the agent follow the nudge?" half of the recall telemetry
	// loop that tunes the threshold. Populated by renderRecallHints; read under mu.
	hintedDocIDs   map[string]bool
	hintedDocIDsMu sync.Mutex
	// forgetOffered is the set of ids a forget preview listed THIS turn. The
	// delete that follows checks ids against the saved conversation, which a
	// tool result from the same turn has not reached yet; without this the
	// model would be told the id it was just shown was invented.
	forgetOffered   map[string]bool
	forgetOfferedMu sync.Mutex
	// hintedKnowledge counts the curated-corpus documents that same search
	// found this turn, pointers and auto-promoted bodies together. Read by
	// corpusToolDefs: a search that came back with documents is direct proof
	// the agent has retrievable content, and it outranks the configuration
	// predicate that tries to infer the same thing from collection
	// attachments. Populated by renderRecallHints; read under hintedDocIDsMu.
	hintedKnowledge int
	// deliveredSkills tracks which skills' instructions have been shown
	// THIS turn (via read_skill, skill_knowledge_search, or trigger
	// injection) so they aren't repeated. Per-turn only — never persisted,
	// so there's no cross-turn state for the LLM to track. Init'd per turn.
	deliveredSkills map[string]bool
	// skillVerdicts caches each conditional skill's check for this turn
	// (skill ID → whether it applies, and what the agent is told), so a skill
	// asked for by two doors is checked once. conditionMsg is the newest user
	// message, given to the check as {input}.
	skillVerdicts map[string]skillVerdict
	conditionMsg  string
	// skillHolds is the read_before holds made this turn (skillHold), one
	// per skill and call, so a second identical call goes through.
	skillHolds map[string]bool
	// confirming is the arguments, as JSON, of the call Confirm was last
	// asked about, by tool (noteConfirming): what a card kept for later
	// holds, so the approval runs that call and not a retyping of it.
	confirmingMu sync.Mutex
	confirming   map[string]string
	// confirmingLive is that call's own argument map, which the loop
	// dispatches once Confirm says yes: an approval checklist narrows the
	// call there (attachChecklist). checklistNotes is the line a narrowed
	// call's reply starts with, by the narrowed call's toolCallKey.
	confirmingLive map[string]map[string]any
	checklistNotes map[string]string

	// Per-turn tool log + dedup cache. Wrapped handlers append to
	// the log on first call and short-circuit to the cached result
	// on every subsequent identical call. Subsequent step prompts
	// include the log so the LLM can see "web_search('X latest')
	// intentText is the turn's driving text (the latest user message, a
	// standing mission, a dispatch brief) — what Tier-1 tool elevation
	// matches lazy tool names against so a tool the intent literally names
	// rides the direct catalog this turn. Set by each surface before
	// setupCustomTools runs; empty disables mention-based elevation.
	intentText string
	// already returned Y" and skip the round entirely.
	toolMu    sync.Mutex
	toolCalls []toolCallRecord
	// notesMade counts this turn's note calls, for the per-turn cap
	// (noteToolDef). Atomic: a round's calls may run side by side.
	notesMade atomic.Int32
	// lastBubbleToolIdx tracks how many tool calls had fired the
	// last time captureMidTurnBubble took a snapshot. Subsequent
	// captures slice from this index forward so each mid-turn bubble
	// only carries the calls that fired AFTER the previous bubble's
	// text — attributing each call to the assistant message that
	// triggered it. persistedToolCalls (the final-message helper)
	// reads from the same index so the final message picks up any
	// trailing calls without double-counting earlier ones.
	lastBubbleToolIdx int

	// userDocsThisTurn flips true when the inbound chat send carried
	// at least one extracted document (PDF/DOCX/audio/text). Used by
	// the consolidation loop-break gate (turnHasFreshExternalContent)
	// alongside CapNetwork tool calls — both count as "new info
	// entered the conversation this turn."
	userDocsThisTurn bool
	// docNames holds the filenames of this turn's attached documents, so
	// behavior-skill glob triggers (e.g. "*.pdf") can match against them.
	docNames  []string
	toolCache map[string]string // canonical(name, args) → result
	// cacheServes counts how many times each cached result has been RE-SERVED
	// this turn. The first cache hit re-serves the full body (compaction's
	// "re-run the tool if you still need it" marker depends on that); the
	// second+ returns a short stub instead. Serving identical bytes again is
	// what turns a repetitive model into a STABLE loop — near-identical
	// context in, identical round out, five times over (the "That's a real
	// concept..." ×5 transcript) — and each re-serve stuffed duplicate result
	// bodies into history (~10K tokens across that loop). The stub changes
	// the context and says stop, breaking the orbit at round 2 instead of
	// waiting for repeatSame to bite at round 6.
	cacheServes map[string]int
	// dispatchCounts tracks how many times each unique (name, args)
	// pair has been DISPATCHED this turn — regardless of whether the
	// result was successful or errored. Distinct from toolCache, which
	// only stores SUCCESSFUL results. Used by the dispatch-cap path
	// to refuse the Nth identical call (default cap = dispatchCallCap)
	// so a loop on a transient-error tool can't burn the round budget
	// by re-dispatching 16 times. Empty until first cap-eligible call.
	dispatchCounts map[string]int

	// appFinishCheck is the app's own condition on the turn ending
	// (agenthost.Publisher.FinishCheck), or nil.
	appFinishCheck func(reply string) string
}

// dispatchCallCap is the number of times one (tool name, args) pair
// can be dispatched in a single turn before the wrapper refuses
// further dispatches. Two allows ONE retry for genuinely transient
// errors (503, timeout) while bounding the loop pattern (same URL
// 16 times). Applies only to tools in cacheableTools — pure-read
// tools where re-dispatching identical args genuinely produces the
// same answer. State-mutating tools (tool_def, create_agent, etc.)
// aren't subject to the cap because legitimate workflows may call
// them multiple times with the same args.
const dispatchCallCap = 2

// toolCallRecord is one entry in the per-turn tool log. Used to build
// the "## Tool calls already made this turn" prompt section that every
// step 2+ sees, so the worker stops re-running identical searches.
type toolCallRecord struct {
	Name   string
	Args   map[string]any
	Result string
	Err    string // set when the original call failed
	Cached bool   // true when the wrapper returned a cached body (no fresh dispatch)
	// Label is the call as shown when it ran inside another agent or a step
	// ("↳ [Builder] tool_def"); empty for the agent's own calls. Kept so the
	// saved transcript and its export say who made the call.
	Label string
	// ID is the call's card id, and Parent the card it was drawn under (a
	// dispatched agent's call under the dispatch). Kept so a reload draws it
	// there again instead of flat beside its parent.
	ID, Parent string
	// Ms is how long the handler took, saved with the call (PersistedToolCall).
	Ms int64
	// Framework marks a record the framework wrote rather than a call the
	// model made (an approval card's answer, recordApproval). Saved with the
	// turn's calls and never shown to the model as one of its own.
	Framework bool
}

// isNetworkTool reports whether a registered ChatTool contacts the
// internet. Checks BOTH signals a tool can declare network access:
//   - IsInternetTool() bool — legacy explicit declaration
//   - Caps() containing CapNetwork — modern capability-style
//
// Either signal is sufficient. Tools that declare neither are
// treated as local-only and pass the Private-mode filter.
func isNetworkTool(ct ChatTool) bool {
	if ct == nil {
		return false
	}
	if it, ok := ct.(InternetTool); ok && it.IsInternetTool() {
		return true
	}
	if cp, ok := ct.(CapabilityTool); ok {
		for _, c := range cp.Caps() {
			if c == CapNetwork {
				return true
			}
		}
	}
	return false
}
