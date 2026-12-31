// dispatch_to_agent — the LLM-facing tool that lets one orchestrate
// agent call another by name and get its synthesis back as the tool
// result. Turns the agent fleet into a service mesh: a generalist
// agent can fan out to specialists ("Research", "Resume Reviewer",
// "Code Reviewer") instead of trying to do every job itself, and
// pipeline tools can chain multiple sub-agents inside a single
// composed flow.
//
// Mechanics: the call resolves the target agent in the same user's
// store, builds a worker-tier sub-loop with the TARGET agent's
// orchestrator_prompt + memory + facts + allowed tools, runs to
// completion, and returns the final text. The calling agent sees
// the result as a normal tool output and continues its own turn.
//
// Recursion guard: chatTurn.dispatchHops is capped by maxDispatchDepth
// so A→B→A or transitively-cyclic chains can't run away. Distinct from
// pipelineDepth (pipeline-mode temp tools) — the two surfaces share a
// sub-loop runner but track their own counters because their failure
// modes differ.

package orchestrate

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"html"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appstores"
	"github.com/cmcoffee/gohort/core/injection"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/core/outbound"
	"github.com/cmcoffee/gohort/core/textutil"
)

// maxDispatchDepth caps recursive agent dispatch. 3 levels covers
// realistic mesh patterns (router → specialist → helper) without
// letting a misconfigured fleet thrash.
const maxDispatchDepth = 3

// dispatchHops is how far down a dispatch chain this turn already sits: 0 for
// a turn a human (or a schedule, or a monitor wake) started, 1 for the agent
// it dispatched to, and so on. Compared against maxDispatchDepth by all three
// run targets.
//
// Read off dispatchChain rather than a counter of its own. A counter measured
// the wrong thing twice over. It lived on chatTurn and was never copied into
// the sub-turn, so it RESET at every hop — the cap it was checked against was
// unreachable, and the comments on dispatchChain below already say so. And
// because it incremented for the duration of a call rather than for the depth
// of a chain, N sibling dispatches in flight at once read as recursion depth
// N: with the batch fanned out, call N+1 would fail "depth limit exceeded" at
// a true depth of 1. dispatchChain has neither problem — it is built once per
// sub-turn, carried unchanged, and never mutated by a call in flight.
func (t *chatTurn) dispatchHops() int {
	if t == nil {
		return 0
	}
	return len(t.dispatchChain)
}

// maxSameTargetDispatch caps how many times ONE user turn may dispatch the
// IDENTICAL call — same target agent AND same message — before it's treated as
// a loop: the model "answers and runs the app" over and over with no new input.
// It is keyed on target+message, NOT target alone: dispatching one agent with
// several DIFFERENT messages in a turn (e.g. the Builder verifying an agent by
// exercising each of its tools — profile, then post, then feed) is real
// progress, not a loop, and must not trip this. Enforced in agentsRunAction.
const maxSameTargetDispatch = 3

// maxTotalTargetDispatch is the anti-thrash ceiling on the TOTAL number of
// dispatches to one target in a single turn, across varying messages. It sits
// well above maxSameTargetDispatch because exercising several of a sub-agent's
// tools in one turn is legitimate; only an outsized volume signals a runaway.
const maxTotalTargetDispatch = 12

// maxBuilderTargetDispatch is the anti-thrash ceiling when the DISPATCHER is the
// Builder. Verifying an authored agent means driving each of its tools/actions
// (often with a retry or two), so Builder needs generous headroom — a full
// toolbox sweep can easily be 8-20 distinct dispatches — before the ceiling
// bites. The identical-call loop cap above still applies unchanged.
const maxBuilderTargetDispatch = 40

// dispatchCap is the turn-level entry to dispatchCapDecision: it holds
// dispatchMu across the whole decision and mints the map on first use, so the
// three run targets share one counter set safely.
//
// The lock is not optional. Every branch of the decision is a
// read-modify-write on a plain map, and with sibling dispatches fanned out
// across a batch the increments race: concurrent writes to the map itself, and
// a cap check where N callers can all read the same pre-increment value and
// sail past the ceiling together. Taken here rather than inside
// dispatchCapDecision so the counter map stays a plain argument and the
// decision stays testable without a turn.
func (t *chatTurn) dispatchCap(capKey, targetName, msg string) string {
	t.dispatchMu.Lock()
	defer t.dispatchMu.Unlock()
	if t.agentDispatchCounts == nil {
		t.agentDispatchCounts = map[string]int{}
	}
	return dispatchCapDecision(t.agentDispatchCounts, capKey, targetName, msg, isBuilderAgent(t.agent.ID))
}

// dispatchCapDecision applies the two per-turn dispatch caps against the
// running per-turn counts and returns a non-empty block message when one is
// hit (empty string = allowed). It mutates counts (incrementing the loop and
// total counters) and is pure over its inputs otherwise, so the cap contract
// can be unit-tested without a live sub-agent dispatch:
//   - LOOP: the IDENTICAL call (same target AND same message) past
//     maxSameTargetDispatch. Keyed on target+message so distinct messages to
//     one target — legitimate verification — never collide.
//   - THRASH: the TOTAL dispatches to one target past the ceiling
//     (maxBuilderTargetDispatch when the dispatcher is Builder, else
//     maxTotalTargetDispatch), regardless of message.
//
// Callers on a turn go through chatTurn.dispatchCap, which holds the lock the
// mutation needs.

func dispatchCapDecision(counts map[string]int, targetID, targetName, msg string, isBuilder bool) string {
	loopKey := "call\x00" + targetID + "\x00" + msg
	counts[loopKey]++
	if counts[loopKey] > maxSameTargetDispatch {
		return fmt.Sprintf("STOP: you have already dispatched %q with the SAME message %d times this turn; re-running the identical call won't produce a new result. Use what it already returned, or dispatch a DIFFERENT message (e.g. exercise another tool/action). If you're done verifying, reply to the user directly with what you found.", targetName, maxSameTargetDispatch)
	}
	totalCeiling := maxTotalTargetDispatch
	if isBuilder {
		totalCeiling = maxBuilderTargetDispatch
	}
	totalKey := "total\x00" + targetID
	counts[totalKey]++
	if counts[totalKey] > totalCeiling {
		return fmt.Sprintf("STOP: you've dispatched %q %d times this turn across varying messages, past the per-turn ceiling. Summarize what you've verified so far and continue any remaining checks on the user's NEXT message.", targetName, totalCeiling)
	}
	return ""
}

// AgentsForUser returns the agent records visible to the given user
// (their own customizations + un-shadowed seeds). Exposed for other
// apps (e.g. Phantom's dispatch_agent picker) that need to enumerate
// an admin's agent fleet to build a UI or validate an allowlist.
func (T *OrchestrateApp) AgentsForUser(user string) []AgentRecord {
	if T == nil || T.DB == nil || user == "" {
		return nil
	}
	return listAgents(UserDB(T.DB, user), user)
}

// SaveAgentForUser writes an AgentRecord into the user's orchestrate
// store and returns the assigned ID. Used by external authoring
// surfaces (Builder) that compose the record from a form instead of
// inline via create_agent.
//
// The Owner field is forced to the passed user — callers can't
// implant records under another user's name. ID is reset before save
// so the storage layer mints a fresh one.
func (T *OrchestrateApp) SaveAgentForUser(user string, rec AgentRecord) (string, error) {
	if T == nil || T.DB == nil {
		return "", errors.New("orchestrate runtime not initialized")
	}
	if user == "" {
		return "", errors.New("user is required")
	}
	udb := UserDB(T.DB, user)
	if udb == nil {
		return "", fmt.Errorf("no per-user db for %q", user)
	}
	rec.ID = ""
	rec.Owner = user
	saved, err := saveAgent(udb, rec)
	if err != nil {
		return "", err
	}
	return saved.ID, nil
}

// UpdateAgentForUser saves changes to an EXISTING agent (rec.ID required) under
// the user's store, in place — no new ID is minted. The update half used by
// re-sync flows like phantom re-migrate, which refresh a bound agent's prompt /
// rules / tools from the current persona rather than creating a duplicate.
func (T *OrchestrateApp) UpdateAgentForUser(user string, rec AgentRecord) error {
	if T == nil || T.DB == nil {
		return errors.New("orchestrate runtime not initialized")
	}
	if user == "" || rec.ID == "" {
		return errors.New("user and agent id are required")
	}
	udb := UserDB(T.DB, user)
	if udb == nil {
		return fmt.Errorf("no per-user db for %q", user)
	}
	rec.Owner = user
	_, err := saveAgent(udb, rec)
	return err
}

// KnowledgeDoc is one prior knowledge chunk to seed an agent's knowledge with.
type KnowledgeDoc struct {
	Title   string
	Section string
	Text    string
	Kind    string
}

// ImportAgentKnowledge ingests prior knowledge chunks into an agent's knowledge
// store under the owner (the per-(user,agent) "imported" namespace), re-embedding
// via the configured model. Used by migration to carry a phantom chat's per-chat
// vector knowledge onto its channel agent. Guarded so a re-sync doesn't
// duplicate. Returns how many landed.
func (T *OrchestrateApp) ImportAgentKnowledge(owner, agentID string, docs []KnowledgeDoc) int {
	if T == nil || owner == "" || agentID == "" || len(docs) == 0 || VectorDB == nil {
		return 0
	}
	src := knowledgeSource(owner, agentID, "imported")
	if CountChunksBySource(VectorDB, src) > 0 {
		return 0 // already imported; re-sync-safe
	}
	ctx := context.Background()
	n := 0
	for i, d := range docs {
		body := strings.TrimSpace(d.Text)
		if body == "" {
			continue
		}
		title := strings.TrimSpace(d.Title)
		if title == "" {
			title = strings.TrimSpace(d.Section)
		}
		reportID := fmt.Sprintf("orch-import-%s-%d", agentID, i)
		IngestReportTitled(ctx, VectorDB, src, reportID, title, body, strings.TrimSpace(d.Kind))
		n++
	}
	return n
}

// ChannelHistoryMessage is one prior message used to seed a channel thread.
type ChannelHistoryMessage struct {
	Role    string
	Content string
	Sender  string // who said it — the contact on inbound, the agent on replies
	Created time.Time
}

// ImportChannelHistory seeds a channel's thread session with prior messages,
// but ONLY when the session is currently empty — so a re-run (re-sync) doesn't
// duplicate them. Used by migration to carry a chat's recent history onto its
// channel thread so the agent and the transcript have the back-story. Returns
// how many were written.
func (T *OrchestrateApp) ImportChannelHistory(owner, agentID, sessionID string, msgs []ChannelHistoryMessage) int {
	if T == nil || T.DB == nil || owner == "" || agentID == "" || sessionID == "" || len(msgs) == 0 {
		return 0
	}
	udb := UserDB(T.DB, owner)
	if udb == nil {
		return 0
	}
	sess, _ := loadChatSession(udb, agentID, sessionID)
	if len(sess.Messages) > 0 {
		return 0 // already has a thread; don't duplicate on re-sync
	}
	if sess.ID == "" {
		sess.ID = sessionID
		sess.AgentID = agentID
		sess.Created = time.Now()
	}
	for _, m := range msgs {
		sess.Messages = append(sess.Messages, ChatMessage{
			Role: m.Role, Content: m.Content, Sender: m.Sender, Created: m.Created,
		})
	}
	if _, err := saveChatSession(udb, sess); err != nil {
		Log("[orchestrate] ImportChannelHistory: save failed for %s: %v", sessionID, err)
		return 0
	}
	return len(msgs)
}

// ImportAgentNotes stores notes into an agent's Explicit Memory — the
// always-in-prompt "Saved notes" / facts block — under the owner's store. Used
// by migration to carry a phantom chat's remembered facts onto its channel
// agent. Returns how many NEW notes landed (the fact store dedups, so
// re-importing an existing note is a no-op). The agent should be in chatbot
// MemoryMode for these to read as personalization notes rather than lessons.
func (T *OrchestrateApp) ImportAgentNotes(owner, agentID string, notes []string) int {
	if T == nil || T.DB == nil || owner == "" || agentID == "" {
		return 0
	}
	udb := UserDB(T.DB, owner)
	if udb == nil {
		return 0
	}
	ns := factsNamespace(agentID)
	added := 0
	for _, note := range notes {
		note = strings.TrimSpace(note)
		if note == "" {
			continue
		}
		// Bulk-loaded from another app's store → imported: recorded on the
		// envelope so these rows are distinguishable from in-session writes
		// (and stay out of the grounding corpus). No worker chat by design —
		// imports are mechanical, not a supersession event.
		res := StoreMemoryFactP(udb, ns, note, FactWritePolicy{Source: MemSourceImported, By: "import"})
		if res.Reason == FactStored {
			added++
		}
	}
	return added
}

// RunAgentSync runs the named agent against a single user message
// and returns the synthesized reply. Exposed for OTHER apps (e.g.
// Phantom) that want to delegate work into an orchestrate agent and
// block on the result.
//
// Two identities are passed for a reason:
//
//   - agentOwner is the gohort user whose agent store contains the
//     TARGET RECORD (the persona, allowed_tools, etc. an admin built
//     in Agency). Typically the deployment owner.
//   - runtimeUser is the identity the SUB-AGENT RUNS AS. Its memory,
//     facts, knowledge, session temp tools, and workspace land under
//     this name. Use a synthetic per-context value (e.g.
//     "phantom:<chat_id>") so each caller's dispatch state stays
//     isolated from the agent owner's interactive use of the same
//     agent. Pass agentOwner here too if you intentionally want
//     shared state.
//
// agentKey can be an agent ID or a case-insensitive name match
// against agentOwner's store. Sub-session is torn down on return so
// transient state (authoring focus, session temp tools) doesn't
// leak.

// dispatchRouting is the lead-or-worker decision for a run another agent asked
// for, made the way a direct chat makes it (shouldUseLeadModel): the target's
// own "Use Lead model" choice, which privacy overrules. It used to be
// hardcoded to the worker, so an agent set to reason on the lead did so when
// the user asked it directly and never when another agent did.
//
// ctx must be the dispatch context after applyForcePrivateToDispatch, whose
// connector says whether this run is Private. An agent that does not want the
// lead keeps the worker route it always had.
func dispatchRouting(ctx context.Context, subTurn *chatTurn) (LLMTier, string) {
	if subTurn == nil {
		return TierUnset, "app.orchestrate.worker"
	}
	subTurn.privateMode = !NetworkAllowedFromContext(ctx)
	// A machine step that names a model is the most specific routing setting,
	// resolved the way the web turn resolves it (turnRouting), privacy included.
	if subTurn.machine.Tier() != TierUnset {
		if pin, key := subTurn.turnRouting(); pin == LEAD {
			return LEAD, key
		}
		return WORKER, "app.orchestrate.worker"
	}
	if subTurn.shouldUseLeadModel() {
		Log("[orchestrate.routing] dispatched agent=%s → lead (its Use Lead model)", subTurn.agent.ID)
		return LEAD, orchestratorRouteKey(subTurn.agent.ID, true)
	}
	// Said out loud only when the agent wanted the lead: otherwise the worker
	// is simply its setting, and every dispatch would log it.
	if subTurn.agent.LeadModel {
		Log("[orchestrate.routing] dispatched agent=%s wants the lead but privacy holds it on the worker (private=%v force=%v)",
			subTurn.agent.ID, subTurn.privateMode, agentForcesPrivate(subTurn.agent))
	}
	return TierUnset, "app.orchestrate.worker"
}

// applyForcePrivateToDispatch enforces target.ForcePrivate on a
// dispatched run — RunAgentSync / RunAgentSyncContinuing / phantom's
// dispatch_agent / agents(action="run") all funnel through this so a
// privacy-locked agent stays locked regardless of how it was invoked.
//
// Without this, the direct-chat path read ForcePrivate and built a
// blocked NetworkConnector + filtered CapNetwork tools (runner.go's
// privateMode branch), but the dispatch paths built their sub-session
// with sess.Network = nil and shipped every tool through — so a
// phantom-dispatched compliance-locked agent reached the internet
// freely. Three things happen here when ForcePrivate is on:
//
//  1. ctx gets a blocked NetworkConnector attached so any callee
//     that gates on NetworkAllowedFromContext (sandbox shell hook,
//     direct HTTP helpers) sees the block.
//  2. subSess.Network points at the same connector so tools that
//     gate on ToolSession.NetworkAllowed() (web_search, fetch_url,
//     browse_page) refuse the call up front.
//  3. CapNetwork-tagged AgentToolDefs are removed from the catalog
//     so the LLM never sees web_search / fetch_url / browse_page /
//     etc. in the first place — the cleanest signal that this turn
//     runs offline.
//
// No-op when ForcePrivate is false. Returns ctx + the (possibly
// filtered) tool slice so the caller can replace its local references.
func applyForcePrivateToDispatch(ctx context.Context, subSess *ToolSession, tools []AgentToolDef, target AgentRecord) (context.Context, []AgentToolDef) {
	// The workspace ceiling first, and outside the early return below, because
	// it applies whether or not this dispatch is private.
	//
	// ANDed with what arrived, so it only ever narrows: a child of an agent
	// whose workspace may not dial cannot dial either, which is the direction
	// every restriction in this codebase inherits. Building a sub-agent is
	// otherwise how you launder one.
	// ANDed with what the caller's turn already carries: a dispatch narrows,
	// never widens, so a target allowed its own workspace network still gets
	// none inside a turn that had none.
	ctx = netgate.WithWorkspaceNetwork(ctx, netgate.WorkspaceNetworkAllowed(ctx) &&
		agentWorkspaceNetwork(RootDB, target))
	// Enforce private when the TARGET is permanently private (ForcePrivate) OR
	// the PARENT turn is already running private — the parent's connector rides
	// on ctx, so a blocked incoming ctx means a Private parent delegated /
	// dispatched here and the privacy must NOT be lost in the sub-run.
	if !agentForcesPrivate(target) && NetworkAllowedFromContext(ctx) {
		return ctx, tools
	}
	// Which of the two it was, for the log: an investigation read "ForcePrivate
	// active on <target>" and went looking at a target that was not private.
	why := "the requesting turn is Private"
	if agentForcesPrivate(target) {
		why = "the target is always Private"
	}
	connector := NewNetworkConnector(true)
	ctx = WithNetworkConnector(ctx, connector)
	if subSess != nil {
		subSess.Network = connector
	}
	filtered := tools[:0]
	dropped := []string{}
	for _, td := range tools {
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
	if len(dropped) > 0 {
		Log("[orchestrate.dispatch] private dispatch to %s (%s), dropped %d network-capable tool(s): %v",
			target.ID, why, len(dropped), dropped)
	}
	return ctx, filtered
}

// buildDispatchTurnExtras assembles the per-turn closure tools and the
// "Available agents" prompt block that the target agent needs to behave
// the same way it would on its own chat surface — knowledge_search,
// memory_*, agents grouped tool (so it can dispatch to sub-agents),
// activate_skill — plus the fleet-awareness block so the LLM knows
// there's a fleet to delegate to.
//
// Without this, an agent dispatched via phantom / external callers ran
// with only its bare allowed_tools and no peer awareness — the fleet
// it could reach from the Agency chat UI was invisible. Both
// RunAgentSync and RunAgentSyncContinuing call this so the experience
// matches across surfaces.
func (T *OrchestrateApp) buildDispatchTurnExtras(ctx context.Context, target AgentRecord, runtimeUser string, runtimeDB Database, subSess *ToolSession) (extraTools []AgentToolDef, availableBlock string, customToolPrompt string, subTurn *chatTurn) {
	return T.buildDispatchTurnExtrasWithOwner(ctx, target, runtimeUser, runtimeDB, subSess, "", nil)
}

// buildDispatchTurnExtrasWithOwner is the underlying builder. When
// ownerUser / ownerDB are non-empty, the dispatched subTurn's fleet
// view (renderAvailableAgentsBlock + agents(action="run") dispatch
// resolution) reads from the OWNER's per-user DB instead of the
// runtime user's. Phantom passes ownerUser=<agentOwner>, ownerDB=
// UserDB(T.DB, agentOwner) so dispatched agents see and can reach
// their authored sub-agent fleet — without this, phantom-dispatched
// OSINT couldn't find "OSINT Family Tracker" etc. because the fleet
// read hit phantom:<chatID>'s empty DB. Sessions / memory / facts
// remain on the runtime user's DB regardless.
func (T *OrchestrateApp) buildDispatchTurnExtrasWithOwner(ctx context.Context, target AgentRecord, runtimeUser string, runtimeDB Database, subSess *ToolSession, ownerUser string, ownerDB Database) (extraTools []AgentToolDef, availableBlock string, customToolPrompt string, subTurn *chatTurn) {
	// Phantom-dispatched runs accumulate Reference Memory and
	// Explicit facts under the synthetic per-chat user
	// (phantom:<chatID>) — a namespace the agent's owner can't see
	// from Agency (memory queries scope to the LOGGED-IN user). That
	// hidden state then feeds memory_search on the NEXT dispatch
	// from the same chat, so a wrong derived chunk compounds across
	// calls (same self-contamination loop we patched in phantom's
	// auto-inject layer). Force both layers off for phantom runs —
	// Knowledge (read-only uploads) stays available, Session
	// continuity within one phantom chat stays available, but neither
	// the memory_save / memory_search path nor the store_fact /
	// list_facts path is offered to the LLM. Stops new contamination
	// at the source; the phantom-memory surface (handlers below) lets
	// the operator wipe whatever has already accumulated.
	if strings.HasPrefix(runtimeUser, "phantom:") {
		target.DisableInferred = true
		target.DisableExplicit = true
	}
	subTurn = &chatTurn{
		app:       T,
		agent:     target,
		user:      runtimeUser,
		udb:       runtimeDB,
		ctx:       ctx,
		topic:     generalTopic,
		ownerUser: ownerUser,
		ownerDB:   ownerDB,
		// Its change approvals are asked under its session's thread, as
		// the session's own tools ask them (change_approval.go).
		changeThread: subSess.ChatSessionID,
		sentBy:       subSess.DispatchParentAgentID,
		// Started by a Fresh turn, or asked Fresh from MCP (freshFor).
		inferredDisabled: freshFor(ctx, runtimeUser, target.ID),
	}
	subTurn.ctx = withFresh(ctx, subTurn.inferredDisabled)
	// An app's run for someone other than its owner remembers in their copy.
	subTurn.rememberFor(ctx)
	// Intent-aware catalog assembly (Tier-1 tool elevation): the caller
	// stamps the turn's driving text on the session it built.
	subTurn.intentText = subSess.IntentText
	// Shared sub-agent dispatch catalog — framework conversational tools, the
	// agents grouped tool, attached pipelines, and the agent's custom tools
	// (hydrated from the OWNER's pool: the runtime user may be a synthetic channel
	// identity whose pool is empty). dispatchExtraTools is the SINGLE source of
	// truth shared with the inline agents(action="run") path, so the two sub-agent
	// surfaces can't drift. The caller wires the fallback resolver + dynamic feed
	// (below) and appends customToolPrompt to the system prompt.
	poolUser, poolDB := ownerUser, ownerDB
	if poolDB == nil || poolUser == "" {
		poolUser, poolDB = runtimeUser, runtimeDB
	}
	var extra []AgentToolDef
	extra, customToolPrompt = subTurn.dispatchExtraTools(subSess, poolUser, poolDB)
	extraTools = append(extraTools, extra...)
	availableBlock = subTurn.dispatchContextBlocks()
	// Taint handed over by the turn above (dispatch_lineage.go).
	subTurn.adoptHandOffTaint()
	return extraTools, availableBlock, customToolPrompt, subTurn
}

// dispatchContextBlocks renders the prompt blocks a dispatched agent needs to
// behave the way it does on its own chat surface. THE single place they are
// assembled, so a block added for one dispatch surface reaches the other —
// dispatchExtraTools is that place for the tool catalog and dispatchSystemPrompt
// for the prompt around them; this is the missing third.
//
// It was missing, and the two dispatch paths had drifted apart because of it:
// RunAgentSync built these three inline while the in-session agents(action=
// "run") path built none of them. Same target reached two ways got two
// different prompts — one handed the fleet catalog, the other left to discover
// peers by calling agents(action="list"), which a model almost never does
// speculatively.
func (t *chatTurn) dispatchContextBlocks() string {
	// Sub-agents skip the Available agents block — no point telling a leaf
	// about fleet peers it can't dispatch to. Saves tokens AND removes the
	// "DELEGATE FIRST" nudge that would otherwise contradict the missing tool.
	var block string
	if t.agent.OwnedBy == "" {
		block = t.renderAvailableAgentsBlock() + t.renderBuilderUnreachableBlock()
	}
	// NO "Available skills" here. It reaches a dispatched agent through
	// appendAgentCapabilityBlocks, which dispatchSystemPrompt calls after
	// splicing in this block — the shared capability assembler owns it for every
	// surface, which is exactly what the web turn's runPlan was changed to rely
	// on ("do NOT re-append here or it doubles", runner.go). Appending it here
	// too shipped the whole skills catalog TWICE in every dispatch, channel and
	// scheduled prompt. The chatTurn wrapper that made that easy is gone; the
	// only renderer left is availableSkillsBlock, and only the assembler calls it.
	//
	// "Known topics" — surfaces the (user, agent) topic accumulator so
	// memory_save / memory_search reuse existing snake_case slugs instead of
	// minting near-duplicates. Cheap to add; matches what the direct path does.
	block += t.renderKnownTopicsBlock()
	return block
}

// via, when supplied, is the live dispatch chain — the agent that dispatched
// this run and whoever dispatched that one — so the target can reach the
// channels its dispatcher reaches. Omit it for a run with no dispatching parent
// (a schedule, a monitor wake): the target then keeps its own scope.
//
// Who approves its tool calls depends on who is watching, which ctx says: a
// run a person started approves them as before, and a run under an unattended
// one (a pipeline stage of a 3am fire, a poll check) is held to its owner's
// gate (holdUnattended).
func (T *OrchestrateApp) RunAgentSync(ctx context.Context, agentOwner, runtimeUser, agentKey, message string, via ...string) (string, error) {
	res, err := T.runAgentSyncConfirm(ctx, agentOwner, runtimeUser, agentKey, message, nil, via...)
	return res.Text, err
}

// syncRunResult is what one turn-free run reports back to whoever asked for it.
//
// A struct rather than a return tuple, which this had grown to four of and was
// about to grow a fifth. Every caller that records a run to the ledger needs a
// DIFFERENT subset of these, and a positional list makes each new fact a change
// to every call site whether or not it cares — which is how the scan counts
// ended up reaching the recurring path and not this one.
type syncRunResult struct {
	// Text is the agent's reply, trimmed.
	Text string
	// HitRoundCap says the run stopped because it exhausted its worker rounds,
	// so a caller can flag itself incomplete rather than reporting a truncated
	// result as ok.
	HitRoundCap bool
	// CutShort says its round check-ins ended it early: the ceiling, or a
	// check that found it stuck or drifting (round_checkin.go). A run cut
	// short does not get to end its schedule (finishHeld).
	CutShort bool
	// Rounds is how many rounds it used of RoundLimit, and CutKind why it
	// was cut short, for the run's record (RunRecord.Rounds).
	Rounds     int
	RoundLimit int
	CutKind    string
	// Trace is the run's tool trace. A caller that records the run to the
	// ledger needs it: without it the record says what the agent said and
	// nothing about what it did, which is the difference between a log and a
	// receipt. Computed here regardless (the commitment ledger reads it), so
	// handing it back costs nothing.
	Trace []PersistedToolCall
	// Detections counts injection-scan hits during the run, and TaintBlocks
	// the follow-up actions the tainted-action check stopped. A turn-free run
	// has nobody watching it, so its ledger row is the only place these reach
	// an owner unprompted.
	Detections  int
	TaintBlocks int
	// Usage is what the run spent. It bills to a tracker of its own, which
	// shadows the caller's, so a caller held to a budget (an app's daily cap
	// on its agent) learns the cost here or not at all.
	Usage UsageDiff
}

// runAgentSyncConfirm runs one agent turn with no conversation around it and
// reports what happened; see syncRunResult for what comes back.
func (T *OrchestrateApp) runAgentSyncConfirm(ctx context.Context, agentOwner, runtimeUser, agentKey, message string, confirm func(string, string) bool, via ...string) (syncRunResult, error) {
	return T.runAgentSyncAppTools(ctx, agentOwner, runtimeUser, agentKey, message, confirm, nil, nil, via...)
}

// runAgentSyncAppTools is the same run with tools the CALLER supplies for this
// run only. Same idea and same name as AgentSyncRun.AppTools, which the
// continuing path already had; this path takes its arguments positionally, so
// it gets a parameter instead of a field.
//
// It exists for work that has a lever nothing else does: a standing fire that
// carries an objective may move its own next run (docs/design/objective-pacing.md),
// and that tool belongs to the fire, not to the agent — the same agent
// dispatched from a conversation has no next run to move. Passing it in beats
// the alternatives of a flag on the agent record (wrong owner) or a context
// value (invisible at the call site).
//
// liveRun is the caller's own entry in the run registry when the caller already
// registered this turn (a standing fire does, under its schedule's name), and
// nil otherwise. Given one, this run reports its progress there instead of
// registering a second: the fire and the dispatch it makes are one piece of
// work, and two rows for it put every standing fire on the live pill and the
// Monitor twice, the dispatch row as a root because nothing tied it to the
// fire. The caller keeps ownership, so it is the caller that completes it.
// The run's state is syncDispatch and each phase is a method on it. A phase
// that ends the run early returns false, and what that return handed back is
// parked by exit for this method to return. The defers stay here, registered
// in the order they always were.
func (T *OrchestrateApp) runAgentSyncAppTools(ctx context.Context, agentOwner, runtimeUser, agentKey, message string, confirm func(string, string) bool, appTools []AgentToolDef, liveRun *Run, via ...string) (syncRunResult, error) {
	sd := &syncDispatch{T: T, ctx: ctx, agentOwner: agentOwner, runtimeUser: runtimeUser, agentKey: agentKey, message: message,
		confirm: confirm, appTools: appTools, liveRun: liveRun, via: via}
	if !sd.admit() {
		return sd.ret, sd.retErr
	}
	sd.buildSession()
	defer clearAuthoringInProgress(sd.runtimeDB, sd.subSessID)
	defer DeleteSessionTempTools(sd.runtimeDB, sd.subSessID)
	sd.startLiveRun()
	if sd.ownRun {
		defer sd.liveRun.Complete(RunStatusFailed)
	}
	sd.tagRun()
	defer sd.reportUsage()
	defer bankScopedSpend(sd.ctx, spendOwner(sd.target, sd.agentOwner), sd.target) // the same tracker, banked per agent (agent_spend.go)
	sd.buildToolkit()
	sd.buildTurn()
	sd.holdUnattended()
	sd.buildPrompt()
	sd.enterMachine()
	sd.prepareInput()
	sd.configureLoop()
	sd.runLoop()
	// What it attached goes back to whoever is collecting it (withMediaReturn):
	// a delegation's result had nowhere to carry a picture or a song.
	sd.subSess.HandOverUnflushed(mediaReturnFrom(sd.ctx))
	returnMadeFiles(sd.subSess, mediaReturnFrom(sd.ctx))
	if !sd.report() {
		return sd.ret, sd.retErr
	}
	return syncRunResult{
		Text:        strings.TrimSpace(sd.resp.Content),
		HitRoundCap: sd.resp.HitRoundCap,
		CutShort:    sd.checkins.ranOut(),
		Rounds:      sd.telem.rounds,
		RoundLimit:  sd.checkins.budget(),
		CutKind:     cutKindOf(sd.resp.HitRoundCap, sd.checkins),
		Trace:       sd.toolTrace,
		Detections:  sd.subTurn.scanDetectionCount(),
		TaintBlocks: sd.subTurn.taintBlockCount(),
		Usage:       sd.spent(),
	}, nil
}

// cutKindOf is why a run was cut short, in a run record's terms: "rounds"
// when its loop ran out of rounds, else what its check-ins say.
func cutKindOf(hitRoundCap bool, rc *roundCheckins) string {
	if hitRoundCap {
		return "rounds"
	}
	return rc.cutKind()
}

// syncDispatch is one turn-free run, from the request's checks to the report
// its caller records. Each field is a local or parameter of the method it was
// cut from; the method is now the order of the phases and the defers between
// them.
type syncDispatch struct {
	T                 *OrchestrateApp
	ctx               context.Context
	agentOwner        string
	runtimeUser       string
	agentKey          string
	message           string
	confirm           func(string, string) bool
	refusal           func(string) string // why confirm said no, for the model (ConfirmRefusal)
	appTools          []AgentToolDef
	liveRun           *Run
	via               []string
	ownerDB           Database
	target            AgentRecord
	ok                bool
	err               error
	runtimeDB         Database
	chain             []string
	origin            *dispatchAuthority
	lerr              error
	subSessID         string
	subSess           *ToolSession
	ownRun            bool
	reportUsage       func()
	tools             []AgentToolDef
	mayAuthor         bool
	authoringWithheld string
	isPhantomDispatch bool
	extraTools        []AgentToolDef
	availableBlock    string
	customToolPrompt  string
	subTurn           *chatTurn
	// Facts read from the RUNTIME user's DB, so dispatches from
	// different phantom chats see isolated state for the same agent
	// record. First call against a fresh runtimeUser starts clean —
	// no leakage from the owner's interactive Explicit Memory.
	// Skipped for phantom runs (no facts in prompt at all).
	// The turn's own read (chatTurn.facts), as a web turn's: it honours the
	// agent's Explicit Memory switch and a stranger's sharing gates, which a
	// raw list did not, so an agent with saved notes turned off still had
	// them in every dispatched prompt.
	subFacts         []MemoryFact
	sysPrompt        string
	deliveredMessage string
	think            bool
	telem            *turnTelemetry
	dispatchMsgs     []Message
	gDecline         string
	dispatchPin      LLMTier
	dispatchRoute    string
	dispatchFallback func(name string) (AgentToolDef, bool)
	dispatchDynamic  func() []AgentToolDef
	buildCheck       *dispatchBuildCheck
	syncCfg          AgentLoopConfig
	checkins         *roundCheckins // the round check-ins of the loop run last (round_checkin.go)
	resp             *Response
	syncTranscript   []Message
	runErr           error
	toolTrace        []PersistedToolCall
	// ret and retErr are what an early return hands back, parked by exit.
	ret    syncRunResult
	retErr error
}

// priorReports is the standing activity the judge reads this run was shown:
// none on a run that remembers for someone else, whose prompt left the
// owner's feed out (dispatchSystemPromptMem).
func (sd *syncDispatch) priorReports() []string {
	if sd.subTurn != nil && sd.subTurn.memUser != "" {
		return nil
	}
	return dispatchPriorReports(sd.target, sd.subSessID, sd.runtimeDB)
}

// exit records what an early return hands back and tells the driver to take
// it.
func (sd *syncDispatch) exit(res syncRunResult, err error) bool {
	sd.ret, sd.retErr = res, err
	return false
}

func (sd *syncDispatch) admit() bool {
	T := sd.T
	agentKey := sd.agentKey
	message := sd.message
	via := sd.via
	if T == nil || T.LLM == nil {
		return sd.exit(syncRunResult{}, errors.New("orchestrate runtime not initialized"))
	}
	if sd.agentOwner == "" {
		return sd.exit(syncRunResult{}, errors.New("agentOwner is required"))
	}
	if sd.runtimeUser == "" {
		sd.runtimeUser = sd.agentOwner
	}
	if strings.TrimSpace(message) == "" {
		return sd.exit(syncRunResult{}, errors.New("message is required"))
	}
	sd.ownerDB = UserDB(T.DB, sd.agentOwner)
	if sd.ownerDB == nil {
		return sd.exit(syncRunResult{}, fmt.Errorf("no per-user db for agentOwner %q", sd.agentOwner))
	}
	// Schedules, monitors and pipeline stages name their agent, often by
	// name. Two agents answering to it is refused with their ids rather than
	// run on whichever sorted first.
	sd.target, sd.ok, sd.err = resolveAgentRef(sd.ownerDB, sd.agentOwner, agentKey)
	if sd.err != nil {
		return sd.exit(syncRunResult{}, sd.err)
	}
	if !sd.ok {
		return sd.exit(syncRunResult{}, fmt.Errorf("agent %q not found in agentOwner %q store", agentKey, sd.agentOwner))
	}
	// A step of a draft's preview asks an app's own agent as the draft has
	// it (app_draft.go).
	sd.target = draftAgentFor(sd.ctx, sd.target)
	// A test may run its agent at another lead level (agent_tests.go).
	sd.target = testedAgentFor(sd.ctx, sd.target)
	// Standing fire / monitor wake / external dispatch to a retiring archetype
	// seed → materialize the owner's own copy and run that.
	sd.target = materializeIfRetiringSeed(sd.ownerDB, sd.agentOwner, agentKey, sd.target)
	if err := outsideRunRefusal(sd.runtimeUser, sd.agentOwner, sd.target); err != nil {
		return sd.exit(syncRunResult{}, err)
	}
	if err := agentRunStopped(sd.target); err != nil {
		return sd.exit(syncRunResult{}, err)
	}
	if err := awaitingApproval(sd.target); err != nil {
		return sd.exit(syncRunResult{}, err)
	}
	sd.runtimeDB = sd.ownerDB
	if sd.runtimeUser != sd.agentOwner {
		sd.runtimeDB = UserDB(T.DB, sd.runtimeUser)
		if sd.runtimeDB == nil {
			return sd.exit(syncRunResult{}, fmt.Errorf("no per-user db for runtimeUser %q", sd.runtimeUser))
		}
		// Layered rules (enabler #2): a scoped INSTANCE adds its own rules over the
		// template's base. Modifying the local target copy means the standard prompt
		// assembler (prependAgentContext) renders base+overlay with no changes.
		sd.target.Rules = mergeScopeRules(sd.target.Rules, listScopeRules(sd.runtimeDB, sd.target.ID))
	}
	// Who handed this over, checked against the limits an agents(run) chain
	// is held to, and the run stamped with it so a hand-off from inside it
	// carries on counting (dispatch_lineage.go). Every agent above binds it
	// with its guardrails, as the inline path's accumulate.
	sd.chain, sd.origin, sd.lerr = handOffLineage(sd.ctx, sd.ownerDB, sd.target, via...)
	if sd.lerr != nil {
		return sd.exit(syncRunResult{}, sd.lerr)
	}
	sd.target = inheritChainGuardrails(sd.ownerDB, sd.chain, sd.target)
	sd.ctx = withDispatchLineage(sd.ctx, append(append([]string(nil), sd.chain...), sd.target.ID), sd.origin)
	return true
}

func (sd *syncDispatch) buildSession() {
	T := sd.T
	message := sd.message
	via := sd.via
	sd.subSessID = "external-dispatch:" + sd.runtimeUser + ":" + sd.target.ID + appMemorySessSuffix(sd.ctx, sd.runtimeUser)
	sd.subSess = &ToolSession{
		LLM:           T.LLM,
		LeadLLM:       T.LeadLLM,
		Username:      sd.runtimeUser,
		DB:            sd.runtimeDB,
		ChatSessionID: sd.subSessID,
		AgentID:       sd.target.ID,
		IntentText:    message, // Tier-1 tool elevation matches against the brief
		// Credential scope travels with the agent — a dispatched run can
		// fetch_url too, so enforce the same deny-set here.
		DeniedCredentials: credentialDenySet(sd.target, sd.runtimeUser),
	}
	sd.subSess.DirectCredentialRefusal = directCredentialRefusal(sd.target, sd.subSess)
	sd.subSess.ToolFailureAdvice = toolFailureAdvice(sd.target, false, func() bool { return nonOwnerRequester(sd.ctx) })
	// The delegator's workspace when it is of this agent's family (a sub-agent
	// producing something its parent will read), otherwise its own family's.
	sd.subSess.WorkspaceDir = delegatedWorkspace(sd.ctx, sd.ownerDB, sd.runtimeUser, sd.target)
	// What the agent that delegated this handed over (agent_media.go), once
	// the folder a handed file is copied into is known.
	sd.ctx = takeHandedMedia(sd.ctx, sd.subSess)
	// A Builder run dispatched ON SOMEONE'S BEHALF — the async twin of a live
	// Fleet dispatch — must stamp its creations OwnedBy the requester, or an
	// approved build_agent request would produce a loose top-level agent instead
	// of a sub-agent of the agent that asked. The requester rides the dispatch
	// chain (via); its origin is the parent. Non-Builder delegations are
	// unaffected (this only sets the field for Builder).
	if isBuilderAgent(sd.target.ID) && len(via) > 0 {
		if p := strings.TrimSpace(via[len(via)-1]); p != "" {
			sd.subSess.DispatchParentAgentID = p
			sd.subSess.DispatchChain = append([]string(nil), via...)
		}
	}
	// And it works within that agent's limits (builder_delegation.go).
	applyBuilderDelegation(sd.subSess, sd.ownerDB, ownerJob{brief: message})
	// Nobody to ask here: a change to what already exists queues
	// (change_approval.go).
	sd.subSess.ApproveChange = changeApprover(sd.subSess, sd.runtimeUser, sd.target.ID, sd.target.Name, nil)
	// A new job in a thread that outlasts it (change_approval.go).
	resetChangeApprovals(sd.runtimeUser, sd.subSessID)
}

func (sd *syncDispatch) startLiveRun() {
	T := sd.T
	message := sd.message
	// Register this dispatch in the run registry so a delegated sub-agent shows
	// in the live ribbon / "Active now" like any other run, nested under the run
	// that spawned it (parentRunFromCtx). Created HERE — before the sub-agent's
	// tools are built below — and the ctx re-tagged with THIS run's ID, so a
	// dispatch the sub-agent makes in turn captures this ID and nests one level
	// deeper. defer marks Failed; the success path marks Completed first
	// (idempotent — first call wins).
	//
	// Cancellable, and registered under NO session id. Both halves matter.
	// The ctx it hands back is what the run uses, so Stop and Cancel reach this
	// dispatch. And subSessID is synthetic — "external-dispatch:<user>:<agent>",
	// identical for every concurrent dispatch to the same agent — while the
	// registry cancels the previous run on a session when a new one claims it.
	// That rule is right for a conversation, where a fresh send replaces the
	// turn before it, and wrong here: with a real cancel behind it, a pipeline
	// fanning six branches at one agent would have each branch kill the last.
	// Nothing looks a dispatch up by that id (BySession serves the chat panel's
	// reconnect), so it is not registered under one.
	sd.ownRun = sd.liveRun == nil
	if sd.ownRun {
		sd.ctx, sd.liveRun = T.runsRegistry().CreateCancellable(sd.ctx, sd.runtimeUser, sd.target.ID, "")
		sd.liveRun.Describe("dispatch", runAgentLabel(sd.target), truncateObs(message, 100)).
			Parent(parentRunFromCtx(sd.ctx))
	}
}

func (sd *syncDispatch) tagRun() {
	sd.ctx = withRun(sd.ctx, sd.liveRun)
	// A delegated run bills to ITSELF. Its spend used to ride the
	// delegator's context tracker, so a turn that dispatched three
	// sub-agents printed one line carrying all four runs' tokens, with no
	// way to see which of them was the expensive one. Scoping it out gives
	// it its own line — nested dispatch chains included, since each level
	// shadows the tracker above it.
	sd.ctx, sd.reportUsage = WithSubUsage(sd.ctx, "dispatch "+sd.target.Name+" "+sd.liveRun.ID)
}

func (sd *syncDispatch) buildToolkit() {
	T := sd.T
	via := sd.via
	// Hand the turn's context to the session. Two things depend on it and both
	// were silently off: a tool can only DETACH when it can find the run that
	// owns it, which it reads off this context (the log said "image stayed
	// inline: no owning agent to deliver as" on every image call this path
	// made, so a fifteen-minute render held the turn open instead of running in
	// the background), and cancellation only reaches a tool that is watching
	// the turn's context rather than a background one.
	// Who the run is for, for a file store that gives each person their own
	// folder: the person an app's run named (appRunAs), else this run's own
	// user, so the owner's agent working for someone else reaches theirs.
	sd.ctx = appstores.WithPerson(sd.ctx, sd.runtimeUser)
	sd.subSess.Ctx = outbound.WithActor(sd.ctx, outbound.Actor{Agent: sd.target.ID, AgentName: sd.target.Name, Owner: sd.target.Owner, User: sd.runtimeUser})
	sd.subSess.StorePerson = appstores.PersonFrom(sd.ctx)
	toolNames := dispatchToolNames(sd.target.AllowedTools)
	sd.tools, sd.err = GetAgentToolsWithSession(sd.subSess, toolNames...)
	if sd.err != nil {
		sd.tools = nil
		for _, n := range toolNames {
			if td, terr := GetAgentToolsWithSession(sd.subSess, n); terr == nil && len(td) > 0 {
				sd.tools = append(sd.tools, td[0])
			}
		}
	}
	// Any authoring-capable target (the Builder seed OR an Author-flagged agent)
	// gets its unregistered authoring tools appended here on the sync-dispatch
	// path, so a dispatched/woken author behaves the same as on its own surface,
	// and like its own surface, only for its owner (authoring_requester.go).
	sd.mayAuthor, sd.authoringWithheld = dispatchAuthoring(sd.ctx, sd.target, sd.agentOwner, sd.runtimeUser)
	if sd.mayAuthor {
		sd.tools = append(sd.tools, builderAuthoringTools(sd.subSess, nil)...)
		sd.tools = mergeToolsDedup(sd.tools, T.authoringPrimitivesFor(sd.ctx, sd.target, sd.runtimeUser, sd.runtimeDB, sd.subSess))
	}
	// Fleet targets get their exclusive fleet-management + delegation +
	// event-monitor catalog here too, so a dispatched/woken fleet agent
	// behaves the same as on its own chat surface. Mirrors the runner.go
	// catalog hook. Drop the generic interval scheduler (it schedules
	// through the fleet instead). Authors also get these so a delegated
	// build can wire its tool into a schedule/monitor (schedule).
	if sd.target.Fleet || sd.mayAuthor {
		sd.tools = append(sd.tools, operatorManagementTools(sd.subSess, sd.target.ID)...)
	} else {
		// Its own runs and its sub-agents', as on its own chat (runSight in operator_run_tools.go).
		sd.tools = mergeToolsDedup(sd.tools, runLedgerTools(sd.subSess, sd.target.ID))
	}
	// Channel-scoped chat tools — any agent that has channels gets list_chats /
	// read_chat over ITS channels (independent of Fleet). Mirrors runner.go.
	// via carries the dispatch chain on a DELEGATED run, so a delegate can also
	// address the channels its delegator reaches (empty for a schedule / wake,
	// which have no dispatching parent).
	if chTools := channelChatTools(sd.subSess, sd.agentOwner, sd.target.ID, inheritedChannelChain(sd.target, via)...); len(chTools) > 0 {
		sd.tools = append(sd.tools, chTools...)
	}
	// App-contributed tools, for bindings the runtime does not own — see
	// core/agent_tool_providers.go. Empty for an agent no app has bound
	// anything to, which is most of them.
	sd.tools = append(sd.tools, AgentProvidedTools(sd.subSess, sd.agentOwner, sd.target.ID)...)
	// Its Sources, which a chat turn gets in runPlan and this path never did.
	sd.tools = withSourceTools(sd.tools, sd.subSess, sd.agentOwner, sd.target)
	// Parent-tool inheritance on the sync-dispatch path (standing-agent fires,
	// delegations, event-monitor wakes). An owned sub-agent that opted in pulls
	// its parent's non-consequential catalog (read_phantom_chat etc.) at runtime
	// — without this a Builder-authored summarizer scheduled to run on a clock
	// would lack the very tool it was built to use. Parent record lives in the
	// owner's store; guarded to top-level parents; deduped.
	if sd.target.InheritParentTools && sd.target.OwnedBy != "" {
		if parent, ok := loadAgent(sd.ownerDB, sd.target.OwnedBy); ok && parent.OwnedBy == "" {
			pseudo := &chatTurn{app: T, agent: sd.target, user: sd.runtimeUser, udb: sd.runtimeDB, ctx: sd.ctx, network: sd.subSess.Network}
			sd.tools = mergeToolsDedup(sd.tools, pseudo.inheritableParentTools(parent, sd.subSess))
		}
	}
	// Phantom dispatches: pin the local target's posture flags AND
	// skip the facts-load so prependAgentContext can't inject any
	// pre-existing phantom-side facts into the prompt. See the
	// matching block in RunAgentSyncContinuing for the full rationale.
	sd.isPhantomDispatch = strings.HasPrefix(sd.runtimeUser, "phantom:")
	if sd.isPhantomDispatch {
		sd.target.DisableInferred = true
		sd.target.DisableExplicit = true
	}
}

func (sd *syncDispatch) buildTurn() {
	T := sd.T
	appTools := sd.appTools
	via := sd.via
	// Per-turn closure tools (knowledge_search, memory_*, agents,
	// activate_skill) + Available agents block. Without these, the
	// dispatched agent couldn't reach its own knowledge / memory /
	// peer fleet — the exact gap that hid sub-agents from phantom-
	// dispatched runs even though they were reachable from the
	// Agency chat UI.
	sd.extraTools, sd.availableBlock, sd.customToolPrompt, sd.subTurn = T.buildDispatchTurnExtrasWithOwner(sd.ctx, sd.target, sd.runtimeUser, sd.runtimeDB, sd.subSess, sd.agentOwner, sd.ownerDB)
	// The agents that handed this run over: their ask marks bind it too
	// (ask_first.go).
	sd.subTurn.askChain = append([]string{}, via...)
	// And its own hand-offs are counted and bounded from here.
	sd.subTurn.dispatchChain, sd.subTurn.dispatchOrigin = sd.chain, sd.origin
	// Same reason as the continuing-dispatch path below: no *session on a
	// dispatched turn means no trail, and a guard that leaves no breadcrumb is
	// a guard nobody can account for after the fact.
	sd.subTurn.beginDispatchDiag(sd.target.ID, sd.subSessID)
	sd.subTurn.noteAuthoringWithheld(sd.authoringWithheld)
	sd.tools = append(sd.tools, sd.extraTools...)
	// delegate runs without asking only where agents(run) would.
	sd.tools = sd.subTurn.gateDelegate(sd.tools)
	// Caller-injected per-run tools, the positional twin of AgentSyncRun.AppTools
	// on the continuing path. After the whole catalog so the caller's name wins a
	// collision with the agent's own, and mirrored onto subTurn so custom-tool
	// resolution (lazyToolFallback) sees them. Still passes through the privacy
	// filter below, like everything else.
	if len(appTools) > 0 {
		sd.tools = append(sd.tools, appTools...)
		sd.subTurn.appTools = append(sd.subTurn.appTools, appTools...)
	}
	// ForcePrivate enforcement — drop network tools + attach blocked
	// connector. Done AFTER tools are fully assembled (allowlist +
	// dispatch extras) so the filter sees everything that would have
	// reached the LLM and removes the network-capable subset in one
	// pass. No-op when ForcePrivate is false.
	sd.ctx = privateAsSet(sd.ctx, sd.runtimeUser, sd.target.ID)
	sd.ctx, sd.tools = applyForcePrivateToDispatch(sd.ctx, sd.subSess, sd.tools, sd.target)
}

// holdUnattended settles who approves this run's tool calls. A caller that
// passed a confirm keeps it. One that passed none gets the owner's gate when
// the run is unattended, and approval of every call when a person started it,
// which is what RunAgentSync always did. Either way an unattended run's
// never-unattended marks reach the gate through the turn's ask-first check.
func (sd *syncDispatch) holdUnattended() {
	if isUnattended(sd.ctx) {
		gate := sd.T.newAutonomousGate(sd.agentOwner, sd.target.ID, sd.subSess)
		sd.subTurn.neverUnattended = gate.holds
		if sd.confirm == nil {
			sd.confirm, sd.refusal = gate.confirm, gate.refusal
			gate.watch(sd.subTurn)
		}
	}
	// A caller's own gate (a standing run) sees this turn's calls too.
	if g := unattendedGateFrom(sd.ctx); g != nil {
		g.watch(sd.subTurn)
	}
	if sd.refusal == nil {
		sd.refusal = confirmRefusalFrom(sd.ctx)
	}
	if sd.confirm == nil {
		sd.confirm = func(string, string) bool { return true }
	}
}

func (sd *syncDispatch) buildPrompt() {
	message := sd.message
	if !sd.isPhantomDispatch {
		sd.subFacts = sd.subTurn.facts()
	}
	sd.sysPrompt = dispatchSystemPromptMem(sd.ctx, sd.target, sd.subFacts, sd.availableBlock, sd.customToolPrompt, sd.subSessID, sd.runtimeDB, sd.subTurn.memStore(), sd.runtimeUser, surfaceUnattended, nil)
	sd.sysPrompt += sd.T.sentJobAppMode(sd.ctx, sd.target, message)
	// Only Builder reads the delegated marker (to skip its intake/confirm
	// workflow); other agents ignore it. ask_user / approvals are already
	// framework-gated off the dispatch path, so we don't add the marker for
	// agents that don't act on it.
	sd.deliveredMessage = message
	if isBuilderAgent(sd.target.ID) {
		sd.deliveredMessage = markAsDelegated(message)
	}
}

func (sd *syncDispatch) enterMachine() {
	message := sd.message
	// The target's machine. Handed over by an agent, it resumes where that
	// agent's last delegation to it left off, as an agents(run) thread does: a
	// thread per delegator and target that holds only the machine's place.
	// Started fresh every time, a machine of several steps never got past its
	// first across delegations. A run nobody handed over (a scheduled fire)
	// has no one to keep a place for, and starts at the first step.
	machThread, ephemeral := &ChatSession{ID: sd.subSessID, AgentID: sd.target.ID}, true
	if len(sd.chain) > 0 {
		id := "dispatch:delegated:" + sd.chain[len(sd.chain)-1] + ":" + sd.target.ID
		if prior, ok := loadChatSession(sd.runtimeDB, sd.target.ID, id); ok {
			machThread = &prior
		} else {
			machThread = &ChatSession{ID: id, AgentID: sd.target.ID, Created: time.Now()}
		}
		ephemeral = false
	}
	// Whoever asked is waiting for the answer (a pipeline stage, a machine, a
	// check): a silence keeps the text written beside it, and one that would
	// answer nothing is sent back (loopRun.silenceWithPersonWaiting).
	sd.subSess.PersonWaiting = true
	// The passes a web turn's catalog gets over all of it (dispatch_catalog.go).
	sd.tools = sd.subTurn.finalizeDispatchCatalog(sd.subSess, sd.tools)
	sd.sysPrompt += sd.subTurn.dispatchCatalogPrompt()
	sd.subTurn.machineToolList = machineToolNotes(sd.subSess)
	sd.subTurn.noteAgentAttachments(sd.subSess)
	sd.subTurn.enterDispatchMachine(machThread, ephemeral, message, &sd.sysPrompt, &sd.tools, "delegation")
	sd.think = chainThink(sd.ctx, sd.subTurn.machine.Think(resolveDispatchThink(sd.target)))
}

func (sd *syncDispatch) prepareInput() {
	message := sd.message
	confirm := sd.confirm
	// Telemetry — each RunAgentSync invocation gets its own per-turn
	// accumulator so pipeline agent stages, external dispatches, and
	// any other sync sub-agent run leaves a grep-able forensic record
	// in the log. Without this, pipeline-internal tool calls are a
	// black box from the parent's perspective.
	sd.telem = newTurnTelemetry()
	sd.dispatchMsgs, sd.gDecline = sd.subTurn.applyInputGuardrail([]Message{{Role: "user", Content: sd.deliveredMessage}})
	if sd.gDecline == "" {
		sd.gDecline = sd.subTurn.machineRelay() // a relaying step's reply, sent without a model
	}
	// The skills and hints a web turn puts beside the message, after the
	// input guardrail read the message alone (dispatch_catalog.go).
	if n := len(sd.dispatchMsgs); n > 0 && sd.dispatchMsgs[n-1].Role == "user" {
		sd.dispatchMsgs[n-1].Content = withTurnContext(sd.dispatchMsgs[n-1].Content, sd.subTurn.dispatchTurnContext(message))
	}
	sd.subTurn.noteMountedTools(sd.tools)
	sd.dispatchPin, sd.dispatchRoute = dispatchRouting(sd.ctx, sd.subTurn)
	// An agent that plans on the lead hands its work to work_step here
	// (runner_lead_plans_dispatch.go), and the lead loses the routes back to
	// the work tools it gave up.
	sd.dispatchFallback, sd.dispatchDynamic = sd.subTurn.lazyToolDef, sd.subTurn.dynamicNewTempTools(sd.subSess)
	if sd.subTurn.applyDispatchLeadPlans(sd.subSess, sd.dispatchPin, message, &sd.sysPrompt, &sd.tools, confirm) {
		sd.dispatchFallback, sd.dispatchDynamic = nil, nil
	}
	// The graph trio waits behind load_tool, where a loaded tool can be
	// called: not on a lead that handed its work tools to work_step.
	if sd.dispatchFallback != nil {
		var index string
		sd.tools, index = sd.subTurn.deferGraphToolsIn(sd.tools)
		sd.sysPrompt += index
	}
	sd.buildCheck = newDispatchBuildCheck(sd.target, sd.subSess)
}

func (sd *syncDispatch) configureLoop() {
	T := sd.T
	confirm := sd.confirm
	// Started from a chat turn's tool call (delegate, a pipeline's agent
	// stage): its round, the tool it just ran and its thinking show on that
	// call's card (dispatch_progress.go). nil from anywhere else.
	prog := dispatchProgressFrom(sd.ctx, sd.target.Name)
	progRoundStart, progReasoning := prog.hooks()
	sd.syncCfg = sd.subTurn.withLoopBase(AgentLoopConfig{
		OnRoundStart:    progRoundStart,
		ReasoningStream: progReasoning,
		TierOverride:    sd.dispatchPin,
		// A terminal-rule pre_input block refused this request outright, or a
		// machine step relays an earlier step's answer: the loop delivers this
		// text and never calls a model. Empty on every other turn.
		PreEmptedReply:  sd.gDecline,
		RoundToolFilter: sd.subTurn.machineToolFilter(),
		SystemPrompt:    sd.sysPrompt,
		Tools:           sd.tools,
		MaxRounds:       resolveMaxWorkerRounds(sd.target),
		// Standing fires and Fleet dispatches both land here, and neither
		// carries tool results into the next run's history — so without this
		// each one re-learns yesterday's dead endpoint from scratch. One
		// attempt per run is what the memory buys back (see loadFailureMemory).
		FailureMemoryKey: failureMemoryKey(sd.target.ID, ""),
		OnStep: func(info StepInfo) {
			sd.telem.record(info)
			sd.liveRun.SetProgress(info.Round, info.ToolCalls)
			prog.step(info)
			noteRunWork(sd.ctx, sd.target.Name, info)
		},
		TurnNotes: func(user string) string {
			return sd.subTurn.withFleet(sd.subTurn.withBulletins(turnNotes(sd.subSess, sd.runtimeDB, sd.subSessID, user, sd.subTurn.datesTurnNote(UserLocation(sd.runtimeUser)))))
		},
		TurnClaimJudge: sd.subTurn.claimJudge(sd.ctx),
		// What the machine's steps did before the loop ran, as on the web turn.
		PriorWork: sd.subTurn.priorWorkForJudge,
		// The lead's review of a turn that did work, when this agent asks for one
		// (lead_review.go).
		TurnReview:   sd.subTurn.leadReviewer(sd.ctx),
		Consult:      sd.subTurn.leadConsult(),
		PriorReports: sd.priorReports,
		FinishCheck:  sd.buildCheck.finishCheck(),
		FinishUnmet:  sd.buildCheck.finishUnmet(),
		// And whether the reply KNOWS what it asserts. This site had the claim
		// judge and not this one — an inconsistency rather than a decision, and
		// the kind that is invisible because the path still works: a reply here
		// was checked for describing work it had not done, and not for stating
		// an unchecked claim as fact.
		//
		// No LiveClaimSpeaker: this path has no third party writing to it, so
		// there is no live claim and nothing to be cautious about.
		TurnGroundingJudge: T.turnGroundingJudge(sd.ctx),
		TurnSourceJudge:    T.turnSourceJudge(sd.ctx),
		UncheckedClaims:    UncheckedFactNotes(sd.subFacts),
		DeliveredCount:     func() int { return len(sd.subSess.Images) + len(sd.subSess.Videos) + len(sd.subSess.Files) },
		Backgrounded:       func() bool { return sd.subSess.Detach.Any() },
		BackgroundWork:     backgroundWorkOf(sd.subSess, func() string { return "" }),
		BackgroundEstimate: func() string { return sd.subSess.Detach.EstimateText() },
		Confirm:            confirm,
		ConfirmRefusal:     sd.refusal,
		// Custom-tool resolution, same as the web runPlan: lazyToolFallback
		// resolves a direct call to a has-args custom tool; dynamicNewTempTools
		// surfaces tools the LLM loaded via load_tool this turn.
		ToolFallbackResolver: sd.dispatchFallback,
		DynamicTools:         sd.dispatchDynamic,
		// Feed view_video's sampled frames to the model on the next round so a
		// channel agent (phantom) actually sees a reel it was asked to watch.
		DrainViewImages: sd.subSess.DrainViewImages,
		BeforeToolRound: func() { SnapshotImageRefs(sd.subSess) },
		// Nothing here surfaces a non-final round's prose: only resp.Content is
		// returned, no stream is wired, no round is settled into a transcript, and
		// the telemetry above keeps len(info.Content) rather than the text. So the
		// periodic guardrail check has nothing to protect and its per-round model
		// call is pure latency — pre_output judges the reply that is handed back.
		InterimContentHidden: true,
		ChatOptions: []ChatOption{
			WithRouteKey(sd.dispatchRoute),
			WithThink(sd.think),
		},
	})
}

// checkedCfg is the loop's config with round check-ins of its own, fresh for
// each loop the run makes: nobody watches a run like this one, and before the
// check-ins it stopped at the agent's round number however well it was going.
func (sd *syncDispatch) checkedCfg() AgentLoopConfig {
	cfg := sd.syncCfg
	sd.checkins = sd.subTurn.roundCheckinsFor("This run")
	sd.checkins.asked = sd.message
	sd.checkins.wire(&cfg)
	return cfg
}

func (sd *syncDispatch) runLoop() {
	T := sd.T
	message := sd.message
	// The session rides the loop's context, as on a web turn: a tool that
	// queues something for the owner reads where it was asked from off it
	// (stampRequestOrigin), and without it a queued request lost its way back.
	sd.resp, sd.syncTranscript, sd.runErr = T.RunAgentLoop(sd.subSess.ContextWithSession(sd.ctx), sd.dispatchMsgs, sd.checkedCfg())
	// The agent's gap check, as one more pass when it finds gaps (GapCheck).
	// Not on a reply that was a refusal or a machine step's relay.
	if sd.runErr == nil && sd.resp != nil && sd.gDecline == "" {
		if follow := sd.subTurn.dispatchGapFollowUp(message, sd.resp.Content); follow != "" {
			again := append(append([]Message(nil), sd.dispatchMsgs...), Message{Role: "assistant", Content: sd.resp.Content}, Message{Role: "user", Content: follow})
			if r2, t2, err2 := T.RunAgentLoop(sd.subSess.ContextWithSession(sd.ctx), again, sd.checkedCfg()); err2 == nil && r2 != nil && strings.TrimSpace(r2.Content) != "" {
				sd.resp, sd.syncTranscript = r2, append(sd.syncTranscript, t2...)
			}
		}
	}
	Log("[orchestrate.RunAgentSync] owner=%s runtime=%s target=%s msg_chars=%d err=%v",
		sd.agentOwner, sd.runtimeUser, sd.target.ID, len(message), sd.runErr)
	sd.buildCheck.annotate(sd.resp)
	// The waiting step hands off now it has had its turn, as on every surface;
	// kept on the delegator's thread, so the next delegation starts there.
	if sd.runErr == nil && sd.resp != nil {
		sd.subTurn.completeMachine(sd.subTurn.machine)
	}
	// The turn's tool trace, read once: the commitment ledger asks whether the
	// turn did anything, and the caller recording the run wants the trace itself.
	sd.toolTrace = persistedToolCallsFromTranscript(sd.syncTranscript)
	markActed(sd.subSess, sd.tools, sd.toolTrace)
	// Close the books on what this turn said it would do. See commitment_ledger.go.
	// Not for a test turn: what it said it would do was never going to be done.
	if sd.runErr == nil && sd.resp != nil && !inAgentTest(sd.ctx) {
		recordTurnCommitment(sd.runtimeDB, sd.subSessID, sd.resp.Content, len(sd.toolTrace) > 0)
	}
}

func (sd *syncDispatch) report() bool {
	// Per-sub-agent telemetry summary — same shape as the orchestrator
	// and worker step summaries so the same greps work uniformly.
	softCap := resolveMaxWorkerRounds(sd.target)
	outLen := 0
	if sd.resp != nil {
		outLen = len(sd.resp.Content)
	}
	exitReason := classifyWorkerExit(sd.runErr, sd.telem.rounds, softCap, outLen)
	label := fmt.Sprintf("orchestrate.sub-agent agent=%s", sd.target.Name)
	Log("%s", sd.telem.summary(label, softCap, sd.checkins.budget(), exitReason))
	if line := sd.telem.toolCallSummary(label); line != "" {
		Log("%s", line)
	}
	// Status reflects the real outcome: a superseded/cancelled turn is CANCELED,
	// not FAILED (the deferred RunStatusFailed only stands if we returned before
	// reaching here — a genuine setup failure).
	if sd.ownRun {
		sd.liveRun.Complete(runOutcomeStatus(sd.runErr, sd.resp != nil))
	}
	if sd.runErr != nil {
		return sd.exit(syncRunResult{Trace: sd.toolTrace, Usage: sd.spent()}, sd.runErr)
	}
	if sd.resp == nil {
		return sd.exit(syncRunResult{Trace: sd.toolTrace, Usage: sd.spent()}, errors.New("agent returned no response"))
	}
	return true
}

func (sd *syncDispatch) spent() UsageDiff {
	if t := RequestUsage(sd.ctx); t != nil {
		return t.Diff(UsageSnapshot{})
	}
	return UsageDiff{}
}

// AgentSyncRun is agenthost.Run, which apps outside orchestrate use to reach it.
type AgentSyncRun = agenthost.Run

// AgentLoopOverrides is agenthost.LoopOverrides, which apps outside orchestrate use to reach it.
type AgentLoopOverrides = agenthost.LoopOverrides

// AgentSyncResult is agenthost.Result, which apps outside orchestrate use to reach it.
type AgentSyncResult = agenthost.Result

// answersPerson reports whether a dispatch run answers a person's own
// message: one arriving on a channel or asked over MCP. A wake landing in a
// channel thread (InputReportFrom, a finished job's report) answers nobody,
// and neither does a hand-off from another agent.
func answersPerson(run AgentSyncRun) bool {
	if run.Kind != "channel" && run.Kind != kindMCP {
		return false
	}
	return strings.TrimSpace(run.InputReportFrom) == "" && !isTaskWake(run.Message)
}

// buildInboundMediaManifest individuates the media that arrived on THIS turn,
// giving the model a stable, referenceable handle per item (media#1, media#2, ...)
// with sender attribution instead of an anonymous count. It is the media analogue
// of the source-provenance rule in the grounding block: a stable id per item lets
// the model bind "the image Alice sent" to a specific object rather than guess
// across indistinguishable items in a busy group thread, and the ids are the
// handles the delivery tools resolve against, so the model never has to recall a
// filename from memory. RUN-ONLY (the caller appends it to the live message, never
// the persisted transcript): it describes bytes that ride only on this turn.
// Returns "" when the turn carried no media. Written without em-dashes so it does
// not model that tic to the worker (house style).
func buildInboundMediaManifest(sender string, imageCount int, captions []string) string {
	if imageCount <= 0 {
		return ""
	}
	who := strings.TrimSpace(sender)
	var b strings.Builder
	b.WriteString("\n[media on this turn. Each item below is shown to you directly as multimodal content you can see now; no tool is needed to FETCH, download, or find it. Refer to a specific item by its id.]")
	for i := 1; i <= imageCount; i++ {
		fmt.Fprintf(&b, "\n  media#%d: image", i)
		if who != "" {
			b.WriteString(" from " + who)
		}
		// What it shows, beside its id: matched by position against a separate
		// list, two photos from the same person were one guess apart.
		if i <= len(captions) {
			if c := strings.TrimSpace(captions[i-1]); c != "" {
				b.WriteString(": " + c)
			}
		}
	}
	b.WriteString("\n  To CHANGE one of these pictures, edit it with the image tool: image(action=\"edit\", picture=\"media#1\", prompt=\"...\"), adding references=[...] for a face or a thing to bring in. That is how \"put the cat in this photo\" or \"make it night\" is done; \"blend these two\" into a new picture is generate with them in references. Do NOT generate a new picture from a text prompt when you were asked to change one you were sent: generating invents a different scene, and what came back was supposed to be THEIR photo.")
	b.WriteString("\n  Everyone in THIS conversation already received these, so do NOT send one back UNCHANGED; re-attaching a photo that was just posted only echoes it to the same group. An EDITED version is a new picture and is fine to send here. Reference a media#N to forward it to a DIFFERENT recipient, by passing attachments:[\"media#N\"] to a messaging tool. Refer to an item by its id in your text; do NOT retype or invent a filename for it, the id is its only handle.")
	return b.String()
}

// inboundCaptionPrompt asks the vision LLM for a single plain-fact depiction of
// an inbound image. Kept deliberately terse and anti-embellishment: the model
// tends to editorialize ("a funny meme about...") which is exactly the
// confabulation we are trying to prevent from entering the durable record.
const inboundCaptionPrompt = "Describe what is actually shown in this image in one plain factual sentence: the main subject and scene, plus any legible on-image text. Do not guess intent or humor, do not call it a meme unless it obviously is one, and add no commentary."

// captionInboundImages produces a brief factual depiction of each inbound image
// so the PERSISTED transcript keeps a durable, grounded record of what arrived.
// The pixels ride only on the live turn (run.Images) and the individuated
// manifest is run-only; both vanish next turn. Without a persisted depiction a
// later reference to the image ("is this the worst of the Internet today?")
// reaches a model with an empty slot where the content should be, and it
// confabulates the subject/sender/type. Captioning once on arrival and
// persisting the result is the durable half of the media manifest, the same way
// SurfaceContext is the run-only half.
//
// Generated ONCE, on the arrival turn, and persisted by the caller — never
// recomputed on replay (that would vary the stored history and break prompt-
// cache determinism). Fails soft: an errored or empty item leaves that slot
// blank and the record degrades to the bare count for it. Written without
// em-dashes (house style; don't model the tic to the worker).
func captionInboundImages(ctx context.Context, llm LLM, images [][]byte) []string {
	if llm == nil || len(images) == 0 {
		return nil
	}
	out := make([]string, len(images))
	for i, img := range images {
		if len(img) == 0 {
			continue
		}
		key := sha256.Sum256(img)
		if c, ok := inboundCaptions.get(key); ok {
			out[i] = c
			continue
		}
		resp, err := llm.Chat(ctx,
			[]Message{{Role: "user", Content: inboundCaptionPrompt, Images: [][]byte{img}}},
			WithCaller("orchestrate/inbound_caption"),
			WithMaxRetries(0),
			WithThink(false),
		)
		if err != nil || resp == nil {
			continue
		}
		out[i] = strings.TrimSpace(resp.Content)
		inboundCaptions.put(key, out[i])
	}
	return out
}

// inboundCaptions remembers recent arrival captions by the image's bytes. A
// message landing mid-turn cancels the turn and runs it again with both folded
// in, and the rerun would otherwise describe every picture the cancelled one
// already had. Short-lived and small: it only has to outlast a rerun.
var inboundCaptions = &captionCache{ttl: 10 * time.Minute, max: 64}

type captionCache struct {
	mu   sync.Mutex
	ttl  time.Duration
	max  int
	seen map[[32]byte]cachedCaption
}

type cachedCaption struct {
	text string
	at   time.Time
}

func (c *captionCache) get(key [32]byte) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.seen[key]
	if !ok || time.Since(e.at) > c.ttl {
		return "", false
	}
	return e.text, true
}

// put keeps a caption, dropping expired ones first and then the oldest while
// it is full. An empty caption is not kept, so a failed call is tried again.
func (c *captionCache) put(key [32]byte, text string) {
	if text == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = map[[32]byte]cachedCaption{}
	}
	for k, e := range c.seen {
		if time.Since(e.at) > c.ttl {
			delete(c.seen, k)
		}
	}
	for len(c.seen) >= c.max {
		var oldest [32]byte
		var at time.Time
		for k, e := range c.seen {
			if at.IsZero() || e.at.Before(at) {
				oldest, at = k, e.at
			}
		}
		delete(c.seen, oldest)
	}
	c.seen[key] = cachedCaption{text: text, at: time.Now()}
}

// buildInboundImageRecord is the PERSISTED, past-tense record of images that
// arrived on a turn. Unlike buildInboundMediaManifest (run-only, present-tense,
// describing live pixels) this is written to the transcript and replayed on
// every later turn, so it must NOT claim the images are still visible. It
// records how many arrived, who sent them, and — the durable grounding fix — a
// one-line depiction per image so a later reference has a real anchor instead of
// an empty slot the model fills by guessing. captions may be short/empty (the
// caption call failed or an item was blank); a missing entry degrades to a bare
// note for that item, and if NONE captioned it falls back to the prior bare
// count form. Deliberately does NOT use the run-scoped media#N ids: those are
// re-minted per turn and would dangle here on replay. Em-dash-free (house
// style). Returns "" for an empty turn.
func buildInboundImageRecord(sender string, count int, captions []string) string {
	if count <= 0 {
		return ""
	}
	who := strings.TrimSpace(sender)
	captionAt := func(i int) string {
		if i < len(captions) {
			return strings.TrimSpace(captions[i])
		}
		return ""
	}
	hasCaption := false
	for i := 0; i < count; i++ {
		if captionAt(i) != "" {
			hasCaption = true
			break
		}
	}
	if !hasCaption {
		if who != "" {
			return fmt.Sprintf("\n[%d image(s) attached from %s]", count, who)
		}
		return fmt.Sprintf("\n[%d image(s) attached]", count)
	}
	var b strings.Builder
	if count == 1 {
		b.WriteString("\n[1 image attached")
		if who != "" {
			b.WriteString(" from " + who)
		}
		if c := captionAt(0); c != "" {
			b.WriteString(". Depicts: " + c)
		}
		b.WriteString("]")
		return b.String()
	}
	b.WriteString(fmt.Sprintf("\n[%d images attached", count))
	if who != "" {
		b.WriteString(" from " + who)
	}
	b.WriteString(".")
	for i := 0; i < count; i++ {
		if c := captionAt(i); c != "" {
			fmt.Fprintf(&b, " image %d depicts: %s;", i+1, c)
		} else {
			fmt.Fprintf(&b, " image %d: (no description);", i+1)
		}
	}
	b.WriteString("]")
	return b.String()
}

// RunAgentSyncContinuing is the text-only wrapper kept for existing callers
// (goal conversations, dispatch_agent, event-monitor wakes).
func init() {
	RegisterTunable(TunableSpec{
		Key:      "tune_event_card_chars",
		App:      "/orchestrate",
		Category: "Turns & context",
		Label:    "Event card kept in the thread (characters)",
		Help:     "How much of an event's text stays in the thread after the agent has reacted to it.",
		Detail: "An event is a monitor fire or a scheduled wake. " +
			"The agent still receives the WHOLE thing when it fires; this bounds only the record left behind. " +
			"A watch monitor's payload is evidence for one turn and the agent's reply is the record: the raw diff is worth little the moment it has been read, and on a Cortex thread it is worth it forever, because every fire is replayed into every later prompt. " +
			"Raise it if you find yourself opening a card and wanting the part that was cut; 0 stores the event whole.",
		Kind:    KindInt,
		Default: 700,
		Min:     0,
		Max:     20000,
	})
}

// storedRunInput is the record a run leaves of what it was asked.
//
// Ordinarily the user turn, verbatim. When the caller says the input was an
// EVENT (InputReportFrom), it is stored as a report card instead — the same
// shape a standing report, a monitor's direct-mode trace and a channel
// observation already use, which is what makes it render as a card and reach
// the model with a fenced origin marker rather than as the owner's own words.
//
// And an event card is CAPPED, where a person's message never is. The two are
// not the same kind of thing: a watch monitor hands over a diff and a payload
// that the agent reads once and answers, and the answer — stored in full right
// beneath it — is what anybody needs later. The payload's value decays the
// moment it has been read; its cost does not, because a persistent thread
// replays every card into every prompt after it. One monitor firing hourly is
// what a settings page cannot show you and a context window notices.
func storedRunInput(run AgentSyncRun, text string, now time.Time) ChatMessage {
	if from := strings.TrimSpace(run.InputReportFrom); from != "" {
		card := text
		if c := strings.TrimSpace(run.InputCardText); c != "" {
			card = c
		}
		return ChatMessage{
			Role: "assistant", Content: cappedEventText(card), Created: now,
			ReportFrom: from, ReportKind: strings.TrimSpace(run.InputReportKind),
		}
	}
	return ChatMessage{Role: "user", Content: text, Created: now, Sender: run.MessageSender, SenderHandle: strings.TrimSpace(run.SenderHandle)}
}

// cappedEventText trims an event to what is worth keeping, and SAYS it trimmed.
//
// The note matters as much as the cap. A card that just stops reads as a
// truncated payload the agent might still be able to use, and a model will
// reason about the fragment; a card that says the rest was delivered when it
// fired tells the reader — person or model — that nothing here is missing by
// accident and the agent's own reply is where the findings are.
func cappedEventText(text string) string {
	cap := TuneInt("tune_event_card_chars")
	if cap <= 0 || len([]rune(text)) <= cap {
		return text
	}
	return strings.TrimSpace(string([]rune(text)[:cap])) +
		"\n\n...(the rest of this event went to the agent when it fired; see its reply below)"
}

// RunAgentSyncContinuing is RunAgentSync's continuation variant —
// loads prior messages from the named sub-session before running so
// the target picks up where it left off, and persists the new
// (user, assistant) exchange back so subsequent calls see it too.
//
// Used by callers that promote a previously-dispatched agent into
// a side-conversation (phantom's processMessage promotion path,
// orchestrate's handleSend promotion path). The subSessionID picks
// the storage slot; pass the same ID across promotion turns to get
// continuity, or a fresh ID for an isolated thread.
//
// Optional injectionQueueID — when non-empty, the agent loop drains
// the named injection queue between rounds (mid-flight user notes
// arriving while this dispatch is in flight). Pass "" to disable.
//
// freshSession=true wipes the prior session at the deterministic ID
// before loading — the new dispatch runs without any inherited
// history. Used by callers (phantom's dispatch_agent fresh_session
// flag) that have semantic evidence the user is on a new thread and
// don't want compounding context-contamination from accumulated old
// turns. The wipe is irreversible — older turns are gone, not just
// hidden from the LLM. Default false preserves the continuity model.
func (T *OrchestrateApp) RunAgentSyncContinuing(ctx context.Context, agentOwner, runtimeUser, agentKey, subSessionID, injectionQueueID, message string, freshSession bool) (string, error) {
	res, err := T.RunAgentSyncContinuingRich(ctx, AgentSyncRun{
		AgentOwner: agentOwner, RuntimeUser: runtimeUser, AgentKey: agentKey,
		SubSessionID: subSessionID, InjectionQueueID: injectionQueueID,
		Message: message, FreshSession: freshSession,
	})
	return res.Text, err
}

// RunAgentSyncContinuingRich runs one turn of an agent on a thread it keeps:
// the path a channel message, a monitor wake, a machine step and agents(run)
// take. The run's state is continuingRun and each phase is a method on it. A
// phase that ends the run early returns false, and what that return handed
// back is parked by exit for this method to return. The defers stay here,
// registered in the order they always were.
func (T *OrchestrateApp) RunAgentSyncContinuingRich(ctx context.Context, run AgentSyncRun) (AgentSyncResult, error) {
	// Nobody is watching a continuing run (see its gate below), so what it
	// starts in turn is held the same way.
	cr := &continuingRun{T: T, ctx: withUnattended(ctx), run: run}
	defer func() {
		if cr.outsideDone != nil {
			cr.outsideDone()
		}
	}()
	if !cr.admit() {
		return cr.ret, cr.retErr
	}
	cr.buildSession()
	defer clearAuthoringInProgress(cr.runtimeDB, cr.subSessionID)
	// No DeleteSessionTempTools here, unlike the one-shot dispatch whose
	// sub-session is thrown away: this thread is kept, and the tools drafted
	// in it belong to it until it is deleted (deleteChatSession clears them).
	// Deleting them at the end of every turn wiped a tool the person was
	// building whenever a channel message or a monitor wake ran there.
	cr.startLiveRun()
	defer cr.liveRun.Complete(RunStatusFailed)
	cr.tagRun()
	defer cr.reportUsage()
	defer bankScopedSpend(cr.ctx, spendOwner(cr.target, cr.agentOwner), cr.target)
	cr.buildToolkit()
	cr.buildTurn()
	cr.openThread()
	cr.buildPrompt()
	cr.loadThread()
	cr.buildMessages()
	cr.configureLoop()
	cr.wireJudges()
	cr.prepareInput()
	if !cr.runLoop() {
		return cr.ret, cr.retErr
	}
	cr.shapeReply()
	cr.saveExchange()
	if cr.run.AutoTitle && titleDue(cr.priorSession) {
		retitleSession(T.LLM, cr.threadStore(), cr.target.ID, cr.subSessionID)
	}
	cr.collectMedia()
	res := AgentSyncResult{Text: cr.cleanReply, Parts: cr.replyParts, Images: cr.imgs, Videos: cr.vids, Made: madeFiles(cr.subSess), HitRoundCap: cr.resp.HitRoundCap, PhantomDelivery: cr.phantomDelivery, ToolCalls: cr.turnToolCalls, Silenced: cr.subSess != nil && cr.subSess.Silenced}
	if t := RequestUsage(cr.ctx); t != nil {
		res.Usage = t.Diff(UsageSnapshot{})
	}
	if cr.ask != nil && cr.ask.direct && cr.ask.asked() {
		res.Question, res.Options = cr.ask.question, cr.ask.options
	}
	return res, nil
}

// continuingRun is one turn of an agent on a thread it keeps, from the
// request's checks to the media its reply carries. Each field is a local of
// the method it was cut from; the method is now the order of the phases and
// the defers between them.
type continuingRun struct {
	// outsideDone gives back a person outside's one turn at a time
	// (outsideOneAtATime) when the run ends, however it ends.
	outsideDone       func()
	T                 *OrchestrateApp
	ctx               context.Context
	run               AgentSyncRun
	agentOwner        string
	runtimeUser       string
	agentKey          string
	subSessionID      string
	injectionQueueID  string
	message           string
	freshSession      bool
	ownerDB           Database
	target            AgentRecord
	ok                bool
	err               error
	runtimeDB         Database
	chain             []string
	origin            *dispatchAuthority
	lerr              error
	subSess           *ToolSession
	liveKind          string
	liveRun           *Run
	reportUsage       func()
	tools             []AgentToolDef
	mayAuthor         bool
	authoringWithheld string
	isPhantomDispatch bool
	extraTools        []AgentToolDef
	availableBlock    string
	customToolPrompt  string
	subTurn           *chatTurn
	// The turn's own read (chatTurn.facts), as a web turn's: it honours the
	// agent's Explicit Memory switch and a stranger's sharing gates, which a
	// raw list did not, so an agent with saved notes turned off still had
	// them in every dispatched prompt.
	subFacts         []MemoryFact
	sysPrompt        string
	priorSession     ChatSession
	deliveredMessage string
	// An agent handing Builder a brief keeps this thread, so Builder may ask and
	// the answer comes back here (builder_delegated_ask.go). Anything else that
	// runs Builder headless (a machine step, an app) has nobody to relay to.
	ask         *delegatedQuestion
	llmMessages []Message
	bgSent      *backgroundDeliveryWatch
	// Optional injection-queue drain hook for mid-flight user notes.
	// Cheap no-op when the queue isn't registered.
	onRoundStart    func() []Message
	loopCfg         AgentLoopConfig
	buildCheck      *dispatchBuildCheck
	gDecline        string
	isMessage       bool
	resp            *Response
	transcript      []Message
	// sent is the turn as the model last saw it, kept on the stored reply
	// (ChatMessage.Sent) so the next turn replays it.
	sent            []Message
	// standing is the thread's kept system-prompt blocks this turn
	// (keepStanding); nil under an app's own prompt.
	standing        *standingContext
	runErr          error
	cleanReply      string
	replyParts      []string // cleanReply as separate messages, when send_message sent several (AgentSyncResult.Parts)
	turnToolCalls   []PersistedToolCall
	modelCalls      int
	imgs            []string
	vids            []string
	phantomDelivery bool
	// ret and retErr are what an early return hands back, parked by exit.
	ret    AgentSyncResult
	retErr error
}

// threadStore is where the run's thread is kept: the store of the person it
// remembers for (memory_scope.go memStore), the run's own otherwise. An app's
// conversation for someone other than its owner is theirs, as their memory is.
func (cr *continuingRun) threadStore() Database {
	if cr.subTurn != nil {
		if db := cr.subTurn.memStore(); db != nil {
			return db
		}
	}
	return cr.runtimeDB
}

// exit records what an early return hands back and tells the driver to take
// it.
func (cr *continuingRun) exit(res AgentSyncResult, err error) bool {
	cr.ret, cr.retErr = res, err
	return false
}

func (cr *continuingRun) admit() bool {
	run := cr.run
	T := cr.T
	cr.agentOwner = run.AgentOwner
	cr.runtimeUser = run.RuntimeUser
	cr.agentKey = run.AgentKey
	cr.subSessionID = run.SubSessionID
	cr.injectionQueueID = run.InjectionQueueID
	cr.message = run.Message
	cr.freshSession = run.FreshSession
	// A channel message from anyone but the owner marks this run and every run
	// it starts, so a delegation cannot launder the sender away
	// (authoring_requester.go).
	// So does a person outside gohort, whatever the transport says.
	if !channelSenderIsOwner(cr.agentOwner, run) || agenthost.IsOutsideScope(run.RuntimeUser) {
		cr.ctx = withNonOwnerRequester(cr.ctx, run.ReplyAuthorizedKey)
	}
	if T == nil || T.LLM == nil {
		return cr.exit(AgentSyncResult{}, errors.New("orchestrate runtime not initialized"))
	}
	if cr.agentOwner == "" {
		return cr.exit(AgentSyncResult{}, errors.New("agentOwner is required"))
	}
	if cr.runtimeUser == "" {
		cr.runtimeUser = cr.agentOwner
	}
	if strings.TrimSpace(cr.message) == "" && len(run.Images) == 0 {
		return cr.exit(AgentSyncResult{}, errors.New("message is required"))
	}
	cr.ownerDB = UserDB(T.DB, cr.agentOwner)
	if cr.ownerDB == nil {
		return cr.exit(AgentSyncResult{}, fmt.Errorf("no per-user db for agentOwner %q", cr.agentOwner))
	}
	// Schedules, monitors and pipeline stages name their agent, often by
	// name. Two agents answering to it is refused with their ids rather than
	// run on whichever sorted first.
	if run.Agent != nil {
		// An app's agent as the app set it up for this turn (Run.Agent).
		cr.target, cr.ok, cr.err = appRecord(*run.Agent), true, nil
		cr.agentKey = cr.target.ID
	} else {
		cr.target, cr.ok, cr.err = resolveAgentRef(cr.ownerDB, cr.agentOwner, cr.agentKey)
	}
	if cr.err != nil {
		return cr.exit(AgentSyncResult{}, cr.err)
	}
	if !cr.ok {
		return cr.exit(AgentSyncResult{}, fmt.Errorf("agent %q not found in agentOwner %q store", cr.agentKey, cr.agentOwner))
	}
	cr.target = materializeIfRetiringSeed(cr.ownerDB, cr.agentOwner, cr.agentKey, cr.target)
	if err := agentRunStopped(cr.target); err != nil {
		return cr.exit(AgentSyncResult{}, err)
	}
	if err := awaitingApproval(cr.target); err != nil {
		return cr.exit(AgentSyncResult{}, err)
	}
	// A transport's person outside (a Teams DM, a group) runs in their own
	// store when the agent serves people outside and they are not the owner.
	// Otherwise the run is the owner's, as it always was.
	if outsiderNotServed(run, cr.target) {
		Log("[outside] someone who is not %s wrote to %s through a transport, and it does not serve people outside: answered with the fixed reply", cr.agentOwner, cr.target.ID)
		return cr.exit(AgentSyncResult{Text: outsiderNotServedReply}, nil)
	}
	cr.runtimeUser = outsideRunAs(cr.runtimeUser, run, cr.target)
	if err := outsideRunRefusal(cr.runtimeUser, cr.agentOwner, cr.target); err != nil {
		return cr.exit(AgentSyncResult{}, err)
	}
	// A person outside past a limit gets a fixed reply, and no turn runs to
	// spend what the limit was saving (outside_audience.go).
	if agenthost.IsOutsideScope(cr.runtimeUser) {
		now := time.Now()
		// One turn at a time each: a second message while the first is still
		// being answered gets a fixed reply, and is not counted.
		done, free := outsideOneAtATime(cr.runtimeUser, cr.target.ID)
		if !free {
			Log("[outside] %s on %s: a turn is already running, answered with the busy reply", cr.runtimeUser, cr.target.ID)
			return cr.exit(AgentSyncResult{Text: outsideBusyReply}, nil)
		}
		cr.outsideDone = done
		if ok, why := outsideAdmit(UserDB(T.DB, cr.runtimeUser), cr.runtimeUser, cr.target, now); !ok {
			Log("[outside] %s on %s: over a limit (%s), answered with the fixed reply", cr.runtimeUser, cr.target.ID, why)
			noteOutsideLimit(cr.agentOwner, cr.target, cr.runtimeUser, why, now)
			return cr.exit(AgentSyncResult{Text: outsideLimitReply}, nil)
		}
		// So the owner can find them again (outside_people.go).
		notePersonTurn(T.DB, cr.agentOwner, cr.target.ID, cr.runtimeUser, now)
	}
	cr.runtimeDB = cr.ownerDB
	if cr.runtimeUser != cr.agentOwner {
		cr.runtimeDB = UserDB(T.DB, cr.runtimeUser)
		if cr.runtimeDB == nil {
			return cr.exit(AgentSyncResult{}, fmt.Errorf("no per-user db for runtimeUser %q", cr.runtimeUser))
		}
		// Layered rules (enabler #2): instance overlay over the template's base —
		// see the matching block in runAgentSyncConfirm.
		cr.target.Rules = mergeScopeRules(cr.target.Rules, listScopeRules(cr.runtimeDB, cr.target.ID))
	}
	// A delegated run carries its delegator's rules as well as its own. Read
	// from the OWNER's store, where both records live, and applied to the local
	// copy only — see delegated_guardrails.go.
	// The lane this run's calls go out on: a person on the other end goes
	// first, and the agent's own mark applies otherwise (run_lane.go).
	cr.ctx = agentRunLane(cr.ctx, cr.target, run.Interactive)
	// The chain above it, from the context and the delegator this run names,
	// held to agents(run)'s limits, every agent on it binding it with its
	// guardrails, and the run stamped so its own hand-offs keep counting
	// (dispatch_lineage.go). A channel message or a monitor wake has no
	// delegator and starts a chain of its own.
	cr.chain, cr.origin, cr.lerr = handOffLineage(cr.ctx, cr.ownerDB, cr.target, strings.TrimSpace(run.DelegatorAgentID))
	if cr.lerr != nil {
		return cr.exit(AgentSyncResult{}, cr.lerr)
	}
	cr.target = inheritChainGuardrails(cr.ownerDB, cr.chain, cr.target)
	cr.ctx = withDispatchLineage(cr.ctx, append(append([]string(nil), cr.chain...), cr.target.ID), cr.origin)
	return true
}

func (cr *continuingRun) buildSession() {
	run := cr.run
	T := cr.T
	if cr.subSessionID == "" {
		cr.subSessionID = "external-dispatch:" + cr.runtimeUser + ":" + cr.target.ID + appMemorySessSuffix(cr.ctx, cr.runtimeUser)
	}
	cr.subSess = &ToolSession{
		LLM:                T.LLM,
		LeadLLM:            T.LeadLLM,
		Username:           cr.runtimeUser,
		DB:                 cr.runtimeDB,
		ChatSessionID:      cr.subSessionID,
		DeliverySessionID:  strings.TrimSpace(run.DeliverySessionID),
		AgentID:            cr.target.ID,
		IntentText:         cr.message,             // Tier-1 tool elevation matches against the brief
		ReplyAuthorizedKey: run.ReplyAuthorizedKey, // in-thread reply skips the send approval gate
		ChannelChatID:      run.ChannelChatID,      // so a background task can still reach this conversation
		ChannelHandle:      run.ChannelHandle,
		SpokenReply:        run.SpokenReply, // and be answered the way it was asked
		DeniedCredentials:  credentialDenySet(cr.target, cr.runtimeUser),
	}
	// A person outside reaches only the credentials lent for them.
	if agenthost.IsOutsideScope(cr.runtimeUser) {
		cr.subSess.DeniedCredentials = outsideCredentialDeny(cr.subSess.DeniedCredentials, cr.agentOwner, cr.target)
	}
	// Builder sent work by another agent stamps what it builds as that
	// agent's, and works within that agent's limits (builder_delegation.go).
	if id := strings.TrimSpace(run.DelegatorAgentID); id != "" && isBuilderAgent(cr.target.ID) {
		cr.subSess.DispatchParentAgentID = id
		cr.subSess.DispatchChain = append([]string(nil), cr.chain...)
		applyBuilderDelegation(cr.subSess, cr.ownerDB, ownerJob{brief: cr.message})
	}
	// Nobody to ask here: a change to what already exists queues
	// (change_approval.go).
	cr.subSess.ApproveChange = changeApprover(cr.subSess, cr.runtimeUser, cr.target.ID, cr.target.Name, nil)
	// A new job in a thread that outlasts it (change_approval.go).
	resetChangeApprovals(cr.runtimeUser, cr.subSessionID)
	cr.subSess.DirectCredentialRefusal = directCredentialRefusal(cr.target, cr.subSess)
	cr.subSess.ToolFailureAdvice = toolFailureAdvice(cr.target, false, func() bool { return nonOwnerRequester(cr.ctx) })
	// The delegator's workspace when it is of this agent's family (a sub-agent
	// producing something its parent will read), otherwise its own family's.
	cr.subSess.WorkspaceDir = delegatedWorkspace(cr.ctx, cr.ownerDB, cr.runtimeUser, cr.target)
	// Mid-turn status (channel path): the agent's send_status / progress
	// pings land here so the transport can deliver them before the final
	// reply. nil for the legacy text-only callers — graceful no-op.
	if run.StatusCallback != nil {
		cr.subSess.StatusCallback = run.StatusCallback
	}
}

func (cr *continuingRun) startLiveRun() {
	run := cr.run
	T := cr.T
	// Register this channel/dispatch turn in the run registry, nested under the
	// run that spawned it (parentRunFromCtx). Created BEFORE the sub-agent's
	// tools build below, with ctx re-tagged to THIS run's ID, so a dispatch the
	// sub-agent makes nests one level deeper. Kind defaults to "dispatch"; the
	// channel caller passes "channel". defer marks Failed; success marks
	// Completed first (idempotent — first call wins).
	cr.liveKind = run.Kind
	if cr.liveKind == "" {
		cr.liveKind = "dispatch"
	}
	// Cancellable: the ctx it hands back is what the turn runs under. The
	// session id stays, unlike the sync path above — here it is a real thread
	// (a channel room, a monitor wake into a cortex thread), where "a new run
	// replaces the one before it" is the correct rule and already applied to
	// the chat turns that share it.
	cr.ctx, cr.liveRun = T.runsRegistry().CreateCancellable(cr.ctx, cr.runtimeUser, cr.target.ID, cr.subSessionID)
	cr.liveRun.Describe(cr.liveKind, runAgentLabel(cr.target), truncateObs(cr.message, 100)).
		Parent(parentRunFromCtx(cr.ctx))
}

func (cr *continuingRun) tagRun() {
	cr.ctx = withRun(cr.ctx, cr.liveRun)
	// Same as the sync path: this run's spend is its own, not the
	// delegator's. Labelled with the run KIND so a channel turn and a
	// delegation are told apart in the log.
	cr.ctx, cr.reportUsage = WithSubUsage(cr.ctx, cr.liveKind+" "+cr.target.Name+" "+cr.liveRun.ID)
}

func (cr *continuingRun) buildToolkit() {
	run := cr.run
	T := cr.T
	// Hand the turn's context to the session. Two things depend on it and both
	// were silently off: a tool can only DETACH when it can find the run that
	// owns it, which it reads off this context (the log said "image stayed
	// inline: no owning agent to deliver as" on every image call this path
	// made, so a fifteen-minute render held the turn open instead of running in
	// the background), and cancellation only reaches a tool that is watching
	// the turn's context rather than a background one.
	// Who the run is for, for a file store that gives each person their own
	// folder: the person an app's run named (appRunAs), else this run's own
	// user, so the owner's agent working for someone else reaches theirs.
	cr.ctx = appstores.WithPerson(cr.ctx, cr.runtimeUser)
	cr.subSess.Ctx = outbound.WithActor(cr.ctx, outbound.Actor{Agent: cr.target.ID, AgentName: cr.target.Name, Owner: cr.target.Owner, User: cr.runtimeUser})
	cr.subSess.StorePerson = appstores.PersonFrom(cr.ctx)
	toolNames := dispatchToolNames(cr.target.AllowedTools)
	cr.tools, cr.err = GetAgentToolsWithSession(cr.subSess, toolNames...)
	if cr.err != nil {
		cr.tools = nil
		for _, n := range toolNames {
			if td, terr := GetAgentToolsWithSession(cr.subSess, n); terr == nil && len(td) > 0 {
				cr.tools = append(cr.tools, td[0])
			}
		}
	}
	// Only for the owner, whoever the transport says wrote this: a channel
	// inbound runs as the owner's account (authoring_requester.go).
	cr.mayAuthor, cr.authoringWithheld = dispatchAuthoring(cr.ctx, cr.target, cr.agentOwner, cr.runtimeUser)
	if cr.mayAuthor {
		cr.tools = append(cr.tools, builderAuthoringTools(cr.subSess, nil)...)
		cr.tools = mergeToolsDedup(cr.tools, T.authoringPrimitivesFor(cr.ctx, cr.target, cr.runtimeUser, cr.runtimeDB, cr.subSess))
	}
	// Fleet targets get their fleet-management + delegation + event-monitor
	// catalog here too — this is the WAKE path (event monitors run the
	// channel agent on its channel thread through RunAgentSyncContinuing),
	// so without it a woken fleet agent would have no delegate / monitor
	// tools. Authors also get these so a delegated build can schedule/monitor.
	if cr.target.Fleet || cr.mayAuthor {
		cr.tools = append(cr.tools, operatorManagementTools(cr.subSess, cr.target.ID)...)
	} else {
		// Its own runs and its sub-agents', as on its own chat (runSight in operator_run_tools.go).
		cr.tools = mergeToolsDedup(cr.tools, runLedgerTools(cr.subSess, cr.target.ID))
	}
	// Channel-scoped chat tools — any agent that has channels gets list_chats /
	// read_chat over ITS channels (independent of Fleet). Mirrors runner.go.
	// run.DispatchedBy widens this to the delegator's channels on a delegated
	// run; it's empty for a wake / channel inbound.
	if chTools := channelChatTools(cr.subSess, cr.agentOwner, cr.target.ID, inheritedChannelChain(cr.target, run.DispatchedBy)...); len(chTools) > 0 {
		cr.tools = append(cr.tools, chTools...)
	}
	cr.tools = append(cr.tools, AgentProvidedTools(cr.subSess, cr.agentOwner, cr.target.ID)...)
	// Its Sources, which a chat turn gets in runPlan and this path never did.
	cr.tools = withSourceTools(cr.tools, cr.subSess, cr.agentOwner, cr.target)
	// Parent-tool inheritance on the sync-dispatch path (standing-agent fires,
	// delegations, event-monitor wakes). An owned sub-agent that opted in pulls
	// its parent's non-consequential catalog (read_phantom_chat etc.) at runtime
	// — without this a Builder-authored summarizer scheduled to run on a clock
	// would lack the very tool it was built to use. Parent record lives in the
	// owner's store; guarded to top-level parents; deduped.
	if cr.target.InheritParentTools && cr.target.OwnedBy != "" {
		if parent, ok := loadAgent(cr.ownerDB, cr.target.OwnedBy); ok && parent.OwnedBy == "" {
			pseudo := &chatTurn{app: T, agent: cr.target, user: cr.runtimeUser, udb: cr.runtimeDB, ctx: cr.ctx, network: cr.subSess.Network}
			cr.tools = mergeToolsDedup(cr.tools, pseudo.inheritableParentTools(parent, cr.subSess))
		}
	}
	// Phantom dispatches: force the sub-agent posture (no memory layer,
	// no facts layer) on the LOCAL target so prependAgentContext below
	// doesn't accidentally inject pre-existing phantom-side facts into
	// the prompt. The earlier in-function flip inside
	// buildDispatchTurnExtras only affected its local copy; this one
	// shapes the outer flow. ListMemoryFacts also gets skipped — even
	// if facts exist under phantom:<chatID>'s namespace from before
	// these guards landed, they do NOT inject into the dispatched
	// LLM's prompt. Knowledge (read-only uploads) and session
	// continuity remain controllable by the LLM via fresh_session.
	cr.isPhantomDispatch = strings.HasPrefix(cr.runtimeUser, "phantom:")
	if cr.isPhantomDispatch {
		cr.target.DisableInferred = true
		cr.target.DisableExplicit = true
	}
}

func (cr *continuingRun) buildTurn() {
	run := cr.run
	T := cr.T
	// A channel or Cortex turn is the top of its conversation: what the agents
	// it dispatches leave on their trails is copied into this one's
	// (withDiagRoot). A hand-off inside a conversation keeps the stamp it
	// inherited.
	cr.ctx = withDiagRoot(cr.ctx, cr.target.ID, cr.subSessionID)
	// Per-turn closure tools + Available agents block (mirrors
	// RunAgentSync — see buildDispatchTurnExtras for rationale).
	cr.extraTools, cr.availableBlock, cr.customToolPrompt, cr.subTurn = T.buildDispatchTurnExtrasWithOwner(cr.ctx, cr.target, cr.runtimeUser, cr.runtimeDB, cr.subSess, cr.agentOwner, cr.ownerDB)
	cr.subTurn.dispatchChain, cr.subTurn.dispatchOrigin = cr.chain, cr.origin
	// No page is waiting on this run, but its thread can be opened while it
	// works: its tool calls go to the run's own stream, which a page opening
	// the thread joins (tryResumeRun). Display only: sse stays nil.
	cr.subTurn.view = &sseWriter{run: cr.liveRun}
	// A channel inbound is the one path with a third party on the other end: the
	// run identity is a synthetic per-chat user while the agent record lives in
	// the owner's store, and MessageSender is the contact's own display name.
	// Both go to the guardrail warden (chatTurn.requester) so a rule can name an
	// audience rather than being written for the worst-case asker. Kind is set by
	// the framework and is trusted; MessageSender is the contact's to choose and
	// is not, which is why requester() derives the owner flag from neither.
	cr.subTurn.requesterName = run.MessageSender
	if run.Kind == "channel" {
		cr.subTurn.requesterChannel = run.Kind
	}
	// The person's message this turn answers, when it answers one: a message
	// on a channel or an ask over MCP, not a wake landing in that thread nor a
	// hand-off from another agent. The web turn sets it (newToolSession); this
	// path builds its own session and never did, so on a channel every pass of
	// an image chain read as a wake continuing the last one. The chain's count
	// never started over, and a group chat's new requests were refused as
	// "this chain of passes has stopped" for half an hour after the third.
	if answersPerson(run) {
		cr.subTurn.request = run.Message
		cr.subSess.Request = run.Message
	}
	// Name the trail this turn writes its breadcrumbs to. A dispatched run has
	// no *session — the record belongs to the caller — so without this every
	// turnDiag on this path hit the "no trail to write to" return and vanished.
	//
	// That is the whole of a channel/cortex turn's diagnostics: the guardrail
	// that blocked a reply computed WHICH rule fired, wrote it to the trail, and
	// the trail was discarded, leaving the owner a decline on their phone and no
	// way to find out what stopped it. Same reasoning as the scheduled-fire path
	// (scheduled_updates.go), which was given a trail for exactly this reason;
	// this is the other half of it.
	cr.subTurn.beginDispatchDiag(cr.target.ID, cr.subSessionID)
	cr.subTurn.noteAuthoringWithheld(cr.authoringWithheld)
	// A channel run executes as the owner's account whoever sent the message,
	// so the account says nothing about who is asking. The bridge's verdict on
	// the TRANSPORT sender does (run.SenderIsOwner, made where the service is
	// known) — never MessageSender, which is the sender's to choose and would
	// let anyone claim to be the owner by renaming themselves.
	if h := strings.TrimSpace(run.SenderHandle); h != "" || run.Kind == "channel" {
		// Kept raw as well as classified: the boolean answers "is this the
		// owner", and an authorized-identities roster has to be matched against
		// the handle itself. Same source, same trust level, still never content.
		cr.subTurn.requesterHandle = h
		if run.Kind == "channel" {
			cr.subTurn.requesterOwnerHandle = run.SenderIsOwner
			cr.subTurn.seedSteering(run.SteeringPassages, run.MessageSender)
		} else if link, ok := ActiveMessagingLink(); ok && link.IsOwnerHandle(cr.agentOwner, h) {
			cr.subTurn.requesterOwnerHandle = true
		}
		// The same three facts on the SESSION, for tools rather than guardrails.
		// The kept-image library needs them to anchor "a picture of Milo" to the
		// person who actually sent it, and it must anchor on the handle for the
		// reason spelled out right above: a display name is the sender's to
		// choose, so keying a face library on one lets anybody take over
		// anybody's entry by renaming themselves.
		cr.subSess.SpeakerName = run.MessageSender
		cr.subSess.SpeakerHandle = h
		cr.subSess.SpeakerIsOwner = cr.subTurn.requesterOwnerHandle
	}
	// Work a stranger on a channel started is still theirs when it is handed
	// on: this turn answers them under the same share switches, and anything
	// it hands on carries the mark again (memory_scope.go).
	if cr.subTurn.adoptChannelStranger(cr.ctx) {
		cr.subSess.SpeakerName, cr.subSess.SpeakerHandle, cr.subSess.SpeakerIsOwner = cr.subTurn.requesterName, cr.subTurn.requesterHandle, false
	}
	cr.ctx = cr.subTurn.withChannelStranger(cr.ctx)
	cr.subTurn.ctx = cr.subTurn.withChannelStranger(cr.subTurn.ctx)
	// Its session was built before the mark: a stranger's turn, or one
	// handed a stranger's work, reaches as an outside party does.
	cr.subSess.OutsideParty = cr.subSess.OutsideParty || OutsidePartyIn(cr.ctx)
	cr.tools = append(cr.tools, cr.extraTools...)
	// delegate runs without asking only where agents(run) would.
	cr.tools = cr.subTurn.gateDelegate(cr.tools)
	// Caller-injected per-instance tools (e.g. an app's appliance-bound closures
	// passed via AgentSyncRun.AppTools / RunScopedAgent). Mirror onto subTurn so
	// custom-tool resolution (lazyToolFallback) sees them too.
	if len(run.AppTools) > 0 {
		cr.tools = append(cr.tools, run.AppTools...)
		cr.subTurn.appTools = append(cr.subTurn.appTools, run.AppTools...)
	}
	// ForcePrivate enforcement — see applyForcePrivateToDispatch.
	// No-op when target.ForcePrivate is false.
	cr.ctx = privateAsSet(cr.ctx, cr.runtimeUser, cr.target.ID) // an MCP ask, Private as they set it
	cr.ctx, cr.tools = applyForcePrivateToDispatch(cr.ctx, cr.subSess, cr.tools, cr.target)
	// Last, so nothing added above escapes it: a person outside gets what the
	// owner lent and their own memory, and no list of the owner's other agents
	// or custom tools to reach for (outside_audience.go).
	if agenthost.IsOutsideScope(cr.runtimeUser) {
		cr.tools = outsideKit(cr.tools, cr.target, cr.subTurn.asksFirst)
		cr.availableBlock, cr.customToolPrompt = "", ""
	}
}

// fromNonOwner reports whether this run answers someone other than the owner:
// a channel message the bridge did not take for the owner's, or a message from
// a handle that is not the owner's. Keyed on the classification, not on there
// being a handle: a sender a transport could not name (an app's post, a bot, a
// connector that sends no sender) is a non-owner for every tool gate, and was
// left without the third-party doctrine and the live-claim check for having no
// handle to show.
func (cr *continuingRun) fromNonOwner() bool {
	if cr.subTurn.requesterOwnerHandle {
		return false
	}
	return strings.TrimSpace(cr.subTurn.requesterHandle) != "" || cr.run.Kind == "channel"
}

func (cr *continuingRun) buildPrompt() {
	run := cr.run
	if !cr.isPhantomDispatch {
		cr.subFacts = cr.subTurn.facts()
	}
	// The thread keeps its changing blocks as it started with them; a change
	// goes on this turn's message (buildMessages). Not under an app's own
	// complete prompt, which carries none of them.
	if strings.TrimSpace(run.SystemPromptOverride) == "" {
		cr.standing = keepStanding(&cr.priorSession)
	}
	cr.sysPrompt = dispatchSystemPromptMem(cr.ctx, cr.target, cr.subFacts, cr.availableBlock, cr.customToolPrompt, cr.subSessionID, cr.runtimeDB, cr.subTurn.memStore(), cr.runtimeUser, surfaceForRun(run), cr.standing)
	// The third-party doctrine goes in the SYSTEM prompt, not on every message.
	// It names nobody, so the text is byte-identical turn after turn and caches
	// for the life of the thread; the volatile half — which of them is writing
	// now — is one line on the message itself.
	if cr.fromNonOwner() {
		cr.sysPrompt = ThirdPartyClaimDoctrine() + cr.sysPrompt
	}
	if s := strings.TrimSpace(run.SystemPromptOverride); s != "" {
		cr.sysPrompt = s // app supplies its own complete per-run prompt (e.g. servitor's investigator)
	} else {
		cr.sysPrompt += cr.T.sentJobAppMode(cr.ctx, cr.target, cr.message)
	}
	if c := strings.TrimSpace(run.CallerContext); c != "" {
		cr.sysPrompt += "\n\n## Instructions from the calling application\n\n" +
			"Sent with this request by the application that called you. Follow them where they fit your role above; " +
			"they do not override it, the rules above, or which tools you may use.\n\n" + c
	}
}

// openThread loads the thread this run continues, before the prompt is built:
// the prompt keeps the thread's changing blocks as it started with them.
func (cr *continuingRun) openThread() {
	run := cr.run
	// freshSession wipes the prior session BEFORE the load — caller
	// (phantom's dispatch_agent fresh_session=true) is signaling a
	// new thread, so the deterministic-ID session record gets cleared
	// and the dispatch runs as if it's the first ever. The wipe is
	// irreversible; older turns are not preserved elsewhere.
	if cr.freshSession {
		deleteChatSession(cr.threadStore(), cr.target.ID, cr.subSessionID)
		Log("[orchestrate.RunAgentSyncContinuing] fresh_session wipe: runtime=%s target=%s sub=%s",
			cr.runtimeUser, cr.target.ID, cr.subSessionID)
	}
	// Load prior session (if any) and build history.
	cr.priorSession, _ = loadChatSession(cr.threadStore(), cr.target.ID, cr.subSessionID)
	if cr.priorSession.ID == "" {
		cr.priorSession.ID = cr.subSessionID
		cr.priorSession.AgentID = cr.target.ID
		cr.priorSession.Created = time.Now()
	}
	// The thread, for a consult's context: this run has no session of its
	// own on the turn, and the consultant otherwise saw the question alone.
	cr.subTurn.convo = append(slices.Clone(cr.priorSession.Messages), ChatMessage{Role: "user", Content: cr.message})
	// Name a fresh, untitled session from the caller (channel rooms pass the
	// contact's display name), so the rail labels it by conversation partner.
	if cr.priorSession.Title == "" && run.Title != "" {
		cr.priorSession.Title = run.Title
	}
	if cr.priorSession.Title == "" && run.AutoTitle {
		t := textutil.FirstMessageTitle(run.Message, sessionTitleChars)
		cr.priorSession.Title, cr.priorSession.AutoTitle = t, t
	}
	// A wake, a scheduled fire or a report into a thread nobody named (or one
	// deleted since it was set up) takes the name of what sent it.
	if cr.priorSession.Title == "" {
		cr.priorSession.Title = strings.TrimSpace(run.InputReportFrom)
	}
}

// loadThread finishes the run's catalog and walks the agent's machine, on the
// thread openThread loaded.
func (cr *continuingRun) loadThread() {
	run := cr.run
	// The agent's machine runs here as it does in web chat (machine.go). It used
	// to run ONLY there: a channel message, a wake or a delegation to an agent
	// with a machine went straight to the agent, so a router that decided which
	// agent answers never saw anything that arrived by bridge. The cursor lives
	// on this thread, so each conversation walks its own steps. Not under an
	// app's own complete prompt, which owns the whole turn.
	//
	// Only for a MESSAGE, from a person or an agent. A wake whose input is a
	// report card (a monitor firing) is the framework telling the agent
	// something happened, which is not what a machine is there to route.
	// An agent that handed this over waits for its answer, so a silence there
	// keeps the text beside it: a fanned-out Builder wrote its one-line answer
	// and called stay_silent with it, and the item came back empty. A channel
	// message or a wake may still end in silence.
	cr.subSess.PersonWaiting = strings.TrimSpace(run.DelegatorAgentID) != ""
	// The passes a web turn's catalog gets over all of it (dispatch_catalog.go).
	cr.tools = cr.subTurn.finalizeDispatchCatalog(cr.subSess, cr.tools)
	cr.sysPrompt += cr.subTurn.dispatchCatalogPrompt()
	cr.subTurn.machineToolList = machineToolNotes(cr.subSess)
	cr.subTurn.noteAgentAttachments(cr.subSess)
	if strings.TrimSpace(run.SystemPromptOverride) == "" && strings.TrimSpace(run.InputReportFrom) == "" {
		cr.subTurn.enterDispatchMachine(&cr.priorSession, false, cr.message, &cr.sysPrompt, &cr.tools, chFirst(run.Kind, "continuing"))
	}
}

// withoutUnansweredAsk is a thread as an arrival (a monitor wake, an event
// card) reads it: without a person's message at the end that nothing has
// answered yet. That message belongs to the turn answering it, which may be
// running right now: a wake that loaded the thread just after the person
// asked read their question as the last thing said and answered it in its
// own card, while their turn answered it too. Only the model's view: the
// thread keeps every message.
func withoutUnansweredAsk(msgs []ChatMessage) []ChatMessage {
	end := len(msgs)
	for end > 0 && msgs[end-1].Role == "user" && strings.TrimSpace(msgs[end-1].ReportFrom) == "" && !msgs[end-1].Hidden {
		end--
	}
	return msgs[:end]
}

func (cr *continuingRun) buildMessages() {
	run := cr.run
	T := cr.T
	// The delegated-invocation marker only signals a CONVERSATIONAL agent
	// (Builder) to skip its intake/confirm workflow and run headless from the
	// brief — it's the only agent whose prompt reads it. The web ask_user is not
	// in the dispatch catalog and approvals auto-approve; the one question a
	// dispatched Builder may ask is the relay below.
	// Skip it for everyone else, and always on an interactive surface (a channel
	// has a human who answers follow-ups in the next message).
	cr.deliveredMessage = cr.message
	if run.AskUser {
		cr.ask = &delegatedQuestion{direct: true}
	} else if !run.Interactive && isBuilderAgent(cr.target.ID) {
		if strings.TrimSpace(run.DelegatorAgentID) != "" {
			cr.deliveredMessage = markAsDelegatedMayAsk(cr.message)
			cr.ask = &delegatedQuestion{}
		} else {
			cr.deliveredMessage = markAsDelegated(cr.message)
		}
	}
	// Inbound images (channel path): the decoded bytes ride on the user message
	// below as multimodal content the model sees THIS turn. Two representations,
	// deliberately different (mirrors the SurfaceContext split just below):
	//   - PERSISTED (deliveredMessage): a compact, PAST-TENSE record so a replayed
	//     transcript states plainly that images WERE sent on that turn, WITHOUT the
	//     present-tense "already provided inline, you can see them, don't fetch"
	//     language. That language is a lie on replay: the bytes are attached only
	//     to the live turn (run.Images below) and are never re-sent, so persisting
	//     the present-tense banner made the model describe images it could no
	//     longer see and confabulate media across turns.
	//   - RUN-ONLY (llmMessage, further below): the individuated manifest with a
	//     stable id + sender per item, appended alongside SurfaceContext so it is
	//     NOT persisted.
	var captions []string
	if n := len(run.Images); n > 0 {
		// Caption each inbound image ONCE, here on the arrival turn (worker is
		// vision-capable), and persist the depiction into deliveredMessage so a
		// later reference to the image has a durable anchor instead of an empty
		// slot the model confabulates into (the Pebble "meme from Henry about the
		// Alamo" failure). Fails soft — a blank caption degrades to the bare count.
		captions = captionInboundImages(cr.ctx, cr.subSess.LLM, run.Images)
		cr.deliveredMessage += buildInboundImageRecord(run.MessageSender, n, captions)
		captioned := 0
		for _, c := range captions {
			if strings.TrimSpace(c) != "" {
				captioned++
			}
		}
		// Log arrival + caption yield. Absence of this line for a turn that was
		// supposed to carry a photo is itself the signal that the bytes never
		// arrived (e.g. an unfetched link), which is a separate delivery issue.
		Log("[orchestrate.inbound_media] runtime=%s target=%s sub=%s images=%d captioned=%d",
			cr.runtimeUser, cr.target.ID, cr.subSessionID, n, captioned)
		// Register each inbound image in the session's addressable media registry
		// (media#1, media#2, ...) so the model can post a SPECIFIC one back by id.
		// Order matches the manifest enumeration appended to llmMessage below.
		// Each carries its caption into the image space, where it outlives
		// this turn.
		for i, img := range run.Images {
			var depicts string
			if i < len(captions) {
				depicts = captions[i]
			}
			cr.subSess.RegisterInboundMediaDescribed("image", img, run.MessageSender, depicts)
		}
	}
	// What the agent that handed this off gave it, after what the message
	// brought (agent_media.go).
	cr.ctx = takeHandedMedia(cr.ctx, cr.subSess)
	// Bound the run-view with the same rolling-summary compaction the Cortex
	// thread uses, so a long-running channel / dispatch session doesn't load
	// its entire history into the prompt (and eventually blow the window).
	// Storage is bounded separately at the save site below (trimStoredHistory,
	// summary + generous tail; older content stays recoverable via recall).
	// No-op until the thread grows past the fold trigger, so short dispatches
	// are unaffected; fact extraction honors the agent's memory setting (see
	// compactOperatorHistory).
	bounded := T.compactOperatorHistory(cr.threadStore(), cr.subTurn.memName(), cr.target, cr.subSessionID, cr.priorSession.Messages)
	if strings.TrimSpace(run.InputReportFrom) != "" {
		bounded = withoutUnansweredAsk(bounded)
	}
	// The live message is marked with the history, so a name it shares with
	// an owner line reads the same now as when it replays next turn.
	live := ChatMessage{Role: "user", Sender: run.MessageSender, SenderHandle: run.SenderHandle}
	if run.Kind == "channel" && run.SenderIsOwner {
		live.SenderHandle = ""
	}
	marked := markOwnerLookalikes(cr.agentOwner, append(bounded[:len(bounded):len(bounded)], live))
	bounded, liveSender := marked[:len(marked)-1], marked[len(marked)-1].Sender
	// A turn kept as it was sent replays from that (replayHistory); any
	// other message is its words, attributed.
	cr.llmMessages = replayHistory(bounded, func(_ int, m ChatMessage) []Message {
		return []Message{{Role: m.Role, Content: llmHistoryContent(m)}}
	})
	// Provenance for the LLM ONLY — appended to the run-time copy of the user
	// message so the agent knows which channel/transport this arrived on, but
	// NOT persisted (the stored message below stays clean, so a long thread
	// doesn't replay the banner on every turn).
	llmMessage := cr.deliveredMessage
	if sc := strings.TrimSpace(run.SurfaceContext); sc != "" {
		llmMessage += "\n" + sc
	}
	// A kept block that changed since the thread started: the system prompt
	// still carries it as it was (keepStanding).
	if notes := cr.standing.notes(cr.llmMessages); notes != "" {
		llmMessage += "\n\n" + notes
	}
	// Individuated media manifest — RUN-ONLY, same non-persisted treatment as
	// SurfaceContext. Replaces the anonymous "N image(s)" count with a stable
	// handle per inbound item (media#1, media#2, ...) plus sender attribution, so
	// the model can bind "the image Alice sent" to a specific object instead of
	// guessing across indistinguishable items in a busy group thread. These are
	// the ids the delivery tools resolve against (post-by-id), so the model never
	// recalls a filename from memory. Not persisted: it describes bytes that are
	// present only on this turn (see the deliveredMessage split above).
	if m := buildInboundMediaManifest(run.MessageSender, len(run.Images), captions); m != "" {
		llmMessage += m
	}
	// Attribute the live turn to its sender too (same rendering as history, so
	// the prompt prefix stays cache-stable when this message replays next turn).
	// Without this the LLM sees every group-room turn as an anonymous "user" and
	// can't tell participants apart — the names are stored + shown in Cortex, but
	// the model itself never saw them.
	cr.llmMessages = append(cr.llmMessages, Message{Role: "user", Content: attributeSender("user", liveSender, llmMessage), Images: run.Images})
}

func (cr *continuingRun) configureLoop() {
	run := cr.run
	T := cr.T
	// Background results delivered on this session from here on, so the turn
	// knows about files another turn sent while it was running.
	// Keyed as a task keys its result (ToolSession.DeliverySession), so the
	// two cannot disagree about which conversation this is.
	cr.bgSent = watchBackgroundDeliveries(chFirst(cr.subSess.DeliverySession(), cr.subSessionID))
	if cr.injectionQueueID != "" {
		cr.onRoundStart = func() []Message {
			q := LookupInjectionQueue(cr.injectionQueueID)
			if q == nil {
				return nil
			}
			drained := q.Drain()
			if len(drained) == 0 {
				return nil
			}
			out := make([]Message, 0, len(drained))
			for _, n := range drained {
				out = append(out, dispatchNoteMessage(n))
			}
			return out
		}
	}

	think := resolveDispatchThink(cr.target)
	if run.Think != nil {
		think = *run.Think
	}
	think = cr.subTurn.machine.Think(think) // the step is the most specific setting
	think = chainThink(cr.ctx, think)       // ...unless a caller is waiting on the line
	cr.subTurn.noteMountedTools(cr.tools)
	dispatchPin, dispatchRoute := dispatchRouting(cr.ctx, cr.subTurn)
	gate := T.newAutonomousGate(cr.agentOwner, cr.target.ID, cr.subSess)
	cr.subTurn.neverUnattended = gate.holds
	gate.watch(cr.subTurn)
	cr.loopCfg = cr.subTurn.withLoopBase(AgentLoopConfig{
		TierOverride: dispatchPin,
		SystemPrompt: cr.sysPrompt,
		Tools:        cr.tools,
		MaxRounds:    resolveMaxWorkerRounds(cr.target),
		// A channel turn and a monitor wake run here, unattended and
		// repeatedly, against the same thread. Keyed to the thread so what
		// keeps failing in one conversation is not held against another.
		FailureMemoryKey: failureMemoryKey(cr.target.ID, run.SubSessionID),
		// A channel inbound, a monitor wake, an MCP call: nobody is watching
		// this run, so a call the credential, the owner's mark or "confirm
		// writes" asks about is queued for the owner rather than let through.
		// This used to approve everything, which left every one of those
		// settings without effect on exactly the runs a stranger can start.
		Confirm:        gate.confirm,
		ConfirmRefusal: gate.refusal,
		// Custom-tool resolution, same as the web runPlan (see RunAgentSync).
		ToolFallbackResolver: cr.subTurn.lazyToolDef,
		DynamicTools:         cr.subTurn.dynamicNewTempTools(cr.subSess),
		// The lead beside the worker on a channel message too, on the
		// consultant and hybrid levels (lead_review.go, consult.go).
		TurnReview: cr.subTurn.leadReviewer(cr.ctx),
		Consult:    cr.subTurn.leadConsult(),
		// InjectionDrain (not OnRoundStart): the queue-drain closure
		// returns nil when empty, so the loop's pre-finalize re-call
		// terminates. A mid-flight note pushed while this dispatch runs
		// gets picked up at the next round AND right before finalizing.
		// Background work this turn started that another turn delivered
		// meanwhile is reported the same way (background_deliveries.go).
		InjectionDrain: drainWithDeliveries(cr.onRoundStart, cr.bgSent),
		ChatOptions: []ChatOption{
			WithRouteKey(dispatchRoute),
			WithThink(think),
		},
	})
	// The run's own effort level, when it carries one, outranks the agent's.
	cr.loopCfg.Effort = chFirst(run.Effort, cr.target.Effort)
	// Caller loop overrides (enabler #3) — a template instance with a sophisticated
	// loop (servitor's investigator: step pacing, stuck detection, plan-aware
	// wrap-up) supplies these so the scoped run matches its bespoke RunAgentLoop.
	if lc := run.Loop; lc != nil {
		if lc.MaxRounds > 0 {
			cr.loopCfg.MaxRounds = lc.MaxRounds
		}
		if lc.SerialTools {
			cr.loopCfg.SerialTools = true
		}
		if lc.TierOverride != TierUnset {
			cr.loopCfg.TierOverride = lc.TierOverride
		}
		cr.loopCfg.ChatOptions = append(cr.loopCfg.ChatOptions, lc.ChatOptions...) // appended → last wins
		if lc.OnRoundReset != nil {
			cr.loopCfg.OnRoundReset = lc.OnRoundReset
		}
		if lc.OnRoundStart != nil {
			cr.loopCfg.OnRoundStart = lc.OnRoundStart
		}
		if lc.PendingWorkFn != nil {
			cr.loopCfg.PendingWorkFn = lc.PendingWorkFn
		}
	}
	// Caller-supplied token stream (a voice/HTTP caller waiting on first word).
	if run.Stream != nil {
		cr.loopCfg.Stream = run.Stream
	}
	// Feed view_video's sampled frames to the model on the next round.
	cr.loopCfg.DrainViewImages = cr.subSess.DrainViewImages
	cr.loopCfg.BeforeToolRound = func() { SnapshotImageRefs(cr.subSess) }
	// A person outside: no tool found mid-turn that the kit left out, and
	// their own spend allowance beside the agent's.
	if agenthost.IsOutsideScope(cr.runtimeUser) {
		cr.loopCfg.ToolFallbackResolver, cr.loopCfg.DynamicTools = nil, nil
		cr.loopCfg.SharedBudgets = append(cr.loopCfg.SharedBudgets, outsideBudget(cr.runtimeUser, cr.target), outsideAllBudget(cr.target))
		// Nothing that would need the owner's go-ahead runs, and nothing is
		// queued for it: the arguments are a stranger's, and an approval card
		// for the owner would carry them in what looks like the owner's own
		// agent asking.
		cr.loopCfg.Confirm, cr.loopCfg.ConfirmRefusal = outsideConfirm, outsideConfirmRefusal
	}
	// An app's script continuing a conversation with its agent: nobody is
	// there to approve a tool that stops to ask, so it is refused, as on an
	// app's one-off run (AppAgentRun), and never queued for the owner.
	if agenthost.AppThreadFrom(cr.ctx).Name != "" {
		cr.loopCfg.Confirm = func(string, string) bool { return false }
		cr.loopCfg.ConfirmRefusal = func(name string) string {
			return fmt.Sprintf("not run: %s asks before it runs, and nobody is there to answer in an app's run. Do the work without it, or say it needs doing from the app's page.", name)
		}
	}
}

func (cr *continuingRun) wireJudges() {
	T := cr.T
	// What this turn has run a deliverable producer for, tracked live so the
	// phantom check below can tell an unattached caption from ordinary prose.
	produced := new(deliveryWatch)
	cr.loopCfg.OnStep = func(info StepInfo) {
		produced.note(info.ToolCalls)
		cr.liveRun.SetProgress(info.Round, info.ToolCalls)
	}
	// Recent-image ids when the message is about a picture. This is the path a
	// channel reply takes, and the one where "blend these two photos" arrives
	// with no filenames anywhere in it. See imageSpaceNote.
	cr.loopCfg.TurnNotes = func(user string) string {
		return cr.subTurn.withFleet(cr.subTurn.withBulletins(turnNotes(cr.subSess, cr.runtimeDB, cr.subSessionID, user, cr.subTurn.datesTurnNote(UserLocation(cr.runtimeUser)))))
	}
	// Last look before the reply reaches the channel. See turn_judge.go.
	cr.loopCfg.TurnClaimJudge = cr.subTurn.claimJudge(cr.ctx)
	cr.loopCfg.BackgroundWork = backgroundWorkOf(cr.subSess, func() string { return cr.message })
	// What the machine's steps did before the loop ran, as on the web turn.
	cr.loopCfg.PriorWork = cr.subTurn.priorWorkForJudge
	cr.loopCfg.PriorReports = func() []string {
		if cr.subTurn.memUser != "" {
			return priorReportsFrom(cr.priorSession.Messages) // the owner's feed was not shown
		}
		return append(priorReportsFrom(cr.priorSession.Messages), dispatchPriorReports(cr.target, cr.subSessionID, cr.runtimeDB)...)
	}
	// And whether it KNOWS what it asserts. On this path the live claim matters
	// more than the stored ones: a contact says something in a room and the
	// agent can adopt it and repeat it to everyone inside the same turn.
	//
	// The speaker is taken from the OWNER classification, not the display name:
	// a non-owner's message is in scope whatever they call themselves, and the
	// owner's never is — treating the principal's own message as an unverified
	// claim would hedge the instructions they just gave.
	cr.loopCfg.TurnGroundingJudge = T.turnGroundingJudge(cr.ctx)
	cr.loopCfg.TurnSourceJudge = T.turnSourceJudge(cr.ctx)
	cr.loopCfg.UncheckedClaims = UncheckedFactNotes(cr.subFacts)
	if cr.fromNonOwner() {
		cr.loopCfg.LiveClaimSpeaker = chFirst(strings.TrimSpace(cr.subTurn.requesterName), "the sender")
		// Someone the owner listed by account or handle skips the HOLD and
		// nothing else. Trust and verification are different things: a partner
		// saying the invoice is paid is exactly as unverified as a stranger
		// saying it, so their world-claims stay marked. What being listed buys
		// is not being interrupted — and interruption with no safety gain is
		// what gets a gate switched off.
		//
		// Matched the same way guardrails match, so there is ONE roster. A
		// second list would drift from the first, and the two would disagree
		// about who is trusted with nothing to say which is right.
		if _, via := cr.subTurn.resolveAuthorization(); via != "" {
			cr.loopCfg.LiveClaimTrusted = true
		}
	}
	// What reaches the conversation with this reply, plus what a background
	// result this turn started delivered while it ran: a file the chat already
	// has is not a phantom because a different turn sent it.
	cr.loopCfg.DeliveredCount = func() int {
		return len(cr.subSess.Images) + len(cr.subSess.Videos) + len(cr.subSess.Files) + cr.bgSent.files()
	}
	cr.loopCfg.Backgrounded = func() bool { return cr.subSess.Detach.Any() }
	cr.loopCfg.BackgroundEstimate = func() string { return cr.subSess.Detach.EstimateText() }
	// Catch a reply that promises a file it never made, while the loop can still
	// do something about it. Without this the claim reaches the channel, strips
	// to an empty reply, and the contact is asked to rephrase.
	cr.loopCfg.PhantomDeliveryRefs = func(reply string) []string {
		if cr.bgSent.files() > 0 {
			return nil
		}
		return phantomDeliveryRefs(cr.subSess, reply, produced.producedKind())
	}
	cr.buildCheck = newDispatchBuildCheck(cr.target, cr.subSess)
	cr.loopCfg.FinishCheck = withAppFinishCheck(cr.buildCheck.finishCheck(), cr.run.FinishCheck)
	cr.loopCfg.FinishUnmet = cr.buildCheck.finishUnmet()
	// Nothing on this path shows or keeps a non-final round's prose: only the
	// final reply is persisted (one assistant ChatMessage, below), OnStep forwards
	// the round number and tool calls but never content, and no SettleRound folds
	// rounds into a transcript. So the periodic guardrail check has nothing to
	// protect here and its per-round model call is pure latency — pre_output
	// judges the reply, which is the only text that leaves.
	//
	// UNLESS the caller wired a token stream: then interim deltas reach a person
	// as they generate, the words ARE delivered, and the check has to run. Checked
	// against loopCfg (not run.Stream) so it reads the value actually in effect.
	cr.loopCfg.InterimContentHidden = cr.loopCfg.Stream == nil
}

func (cr *continuingRun) prepareInput() {
	run := cr.run
	cr.llmMessages, cr.gDecline = cr.subTurn.applyInputGuardrail(cr.llmMessages)
	// A terminal-rule pre_input block refused this request outright; the loop
	// delivers the decline without calling a model.
	cr.loopCfg.PreEmptedReply = cr.gDecline
	// A machine step that relays an earlier step's answer sends it as rendered,
	// with no model call (machineRelay).
	if cr.gDecline == "" {
		cr.loopCfg.PreEmptedReply = cr.subTurn.machineRelay()
	}
	// The skills and hints a web turn puts beside a message, after the input
	// guardrail read the message alone (dispatch_catalog.go). A wake's report
	// card and an app's own prompt are not messages to match skills against.
	cr.isMessage = strings.TrimSpace(run.InputReportFrom) == "" && strings.TrimSpace(run.SystemPromptOverride) == ""
	if n := len(cr.llmMessages); cr.isMessage && cr.loopCfg.PreEmptedReply == "" && n > 0 && cr.llmMessages[n-1].Role == "user" {
		cr.llmMessages[n-1].Content = withTurnContext(cr.llmMessages[n-1].Content, cr.subTurn.dispatchTurnContext(cr.message))
	}
	if cr.ask != nil {
		cr.loopCfg.Tools = append(cr.loopCfg.Tools, delegatedAskUserTool(cr.ask))
		cr.loopCfg.RoundAbortTools = append(cr.loopCfg.RoundAbortTools, "ask_user")
	}
	// A step's deny holds for tools that arrive after the catalog was narrowed,
	// as on the web turn.
	if f := cr.subTurn.machineToolFilter(); f != nil {
		cr.loopCfg.RoundToolFilter = f
	}
	// Last, once the caller's tier and the ask tool are in: an agent that
	// plans on the lead hands its work to work_step (runner_lead_plans_dispatch.go).
	if cr.subTurn.applyDispatchLeadPlans(cr.subSess, cr.loopCfg.TierOverride, cr.message, &cr.loopCfg.SystemPrompt, &cr.loopCfg.Tools, cr.loopCfg.Confirm) {
		cr.loopCfg.ToolFallbackResolver, cr.loopCfg.DynamicTools = nil, nil
	}
	// The graph trio waits behind load_tool, where a loaded tool can be
	// called: not for a person outside, nor on a lead that handed its work
	// tools to work_step (both clear the resolver above).
	if cr.loopCfg.ToolFallbackResolver != nil {
		var index string
		cr.loopCfg.Tools, index = cr.subTurn.deferGraphToolsIn(cr.loopCfg.Tools)
		cr.loopCfg.SystemPrompt += index
	}
}

func (cr *continuingRun) runLoop() bool {
	T := cr.T
	// The session rides the loop's context, as on a web turn: a tool that
	// queues something for the owner reads where it was asked from off it
	// (stampRequestOrigin), and without it a queued request lost its way back.
	at := len(cr.llmMessages) - 1
	asked := ""
	if at >= 0 {
		asked = cr.llmMessages[at].Content
	}
	var whole []Message
	cr.resp, whole, cr.runErr = T.RunAgentLoop(cr.subSess.ContextWithSession(cr.ctx), cr.llmMessages, cr.loopCfg)
	// The turn as the model saw it, for the stored reply to keep. Not when
	// what came in is stored as a report card rather than as the person's
	// message: there is no message for it to replay in place of.
	if strings.TrimSpace(cr.run.InputReportFrom) == "" {
		cr.sent = sentTurn(whole, at, asked)
	}
	cr.transcript = cr.turnOf(whole, at, asked)
	// The agent's gap check, as one more pass when it finds gaps (GapCheck).
	if cr.isMessage && cr.runErr == nil && cr.resp != nil && cr.loopCfg.PreEmptedReply == "" {
		if follow := cr.subTurn.dispatchGapFollowUp(cr.message, cr.resp.Content); follow != "" {
			again := append(append([]Message(nil), cr.llmMessages...), Message{Role: "assistant", Content: cr.resp.Content}, Message{Role: "user", Content: follow})
			if r2, t2, err2 := T.RunAgentLoop(cr.ctx, again, cr.loopCfg); err2 == nil && r2 != nil && strings.TrimSpace(r2.Content) != "" {
				cr.resp, cr.transcript = r2, append(cr.transcript, cr.turnOf(t2, len(again)-1, follow)...)
				// The reply is the second pass's, answering a request the
				// thread does not keep: rebuild this turn as before.
				cr.sent = nil
			}
		}
	}
	cr.buildCheck.annotate(cr.resp)
	// The waiting step hands off now that it has had its turn (its next), as the
	// web turn does on the way out; change_phase may have moved it mid-turn.
	cr.subTurn.completeMachine(cr.subTurn.machine)
	Log("[orchestrate.RunAgentSyncContinuing] owner=%s runtime=%s target=%s sub=%s prior_msgs=%d msg_chars=%d err=%v",
		cr.agentOwner, cr.runtimeUser, cr.target.ID, cr.subSessionID, len(cr.priorSession.Messages), len(cr.message), cr.runErr)
	// A superseded/cancelled turn is CANCELED, not FAILED.
	cr.liveRun.Complete(runOutcomeStatus(cr.runErr, cr.resp != nil))
	if cr.runErr != nil {
		return cr.exit(AgentSyncResult{}, cr.runErr)
	}
	if cr.resp == nil {
		return cr.exit(AgentSyncResult{}, errors.New("agent returned no response"))
	}
	return true
}

// turnOf is thisTurn for this run: what the run keeps as its transcript is
// what this turn added, never the history replayed before it. It says so when
// the turn could not be found: its trace is then empty, not the history's.
func (cr *continuingRun) turnOf(whole []Message, at int, asked string) []Message {
	turn := thisTurn(whole, at, asked)
	if turn == nil && len(whole) > 0 {
		Log("[orchestrate.dispatch] %s: the turn's own messages could not be found in what the loop returned; its tool trace is left empty rather than credited with the history's", cr.run.AgentKey)
	}
	return turn
}

// savedToolCalls is what the stored reply shows as its tool chips: the turn's
// own calls, and beneath an agents(run) call what its agent ran. Only here:
// the checks on what this turn did (a deliverable it made, the diagnostics,
// the channel's observation) read the turn's own calls, as they did.
func (cr *continuingRun) savedToolCalls() []PersistedToolCall {
	nested := cr.subTurn.nestedToolCalls()
	if len(nested) == 0 {
		return cr.turnToolCalls
	}
	return append(append([]PersistedToolCall(nil), cr.turnToolCalls...), nested...)
}

func (cr *continuingRun) shapeReply() {
	cr.cleanReply = strings.TrimSpace(cr.resp.Content)
	// A Builder that asked ends on its question: stored as its turn in this
	// thread, and relayed to the agent that sent the brief as the result.
	if cr.ask.asked() {
		cr.cleanReply = cr.ask.forThread()
		if note := cr.buildCheck.questionNote(); note != "" {
			cr.cleanReply += "\n\n" + note
		}
	}
	// What send_message addressed to this conversation is the reply (see
	// HoldInThreadReply): the turn's own closing words would have gone out as a
	// second message after it. They are kept on the trail rather than sent, so
	// a closing line that said something new is not lost from sight.
	if parts := cr.subSess.TakeInThreadReply(); len(parts) > 0 {
		held := strings.Join(parts, "\n\n")
		if own := cr.cleanReply; own != "" && own != held {
			appendSessionDiag(cr.runtimeDB, cr.target.ID, cr.subSessionID, "in-thread-reply",
				"This turn replied with send_message, so its closing text was not sent as a second message: "+truncateObs(own, 300))
		}
		cr.cleanReply = held
		if len(parts) > 1 {
			cr.replyParts = parts
		}
	}
	// Round-cap fallback: the loop ran out of its budget without producing any
	// text (and even the loop's forced-final-answer rescue came up empty). Don't
	// hand the caller (channel reply, MCP client, inline dispatch) an empty
	// string — that reads as the agent silently doing nothing. Surface an
	// explicit out-of-rounds note so there's always a reply. Mirrors the web
	// runner's HitRoundCap fallback.
	if cr.cleanReply == "" && cr.resp.HitRoundCap {
		cr.cleanReply = "I ran out of working rounds before I could finish this and didn't have a partial answer to show. Try narrowing the request, or ask me to continue."
	}
	// Empty on a CLEAN finish is the other shape, and the one that used to
	// vanish: the loop ended without error, without exhausting its rounds, and
	// with nothing to say. Downstream that becomes a channel's "I wasn't able to
	// put together a response", which reads as a comprehension failure and sends
	// the user off rephrasing a request that was understood perfectly well —
	// while the actual cause (a round that called tools and never spoke) leaves
	// no trace anywhere. Say what ran.
	// Every tool this turn ran, paired call-to-result. Computed once here and
	// used three ways below: the empty-reply diagnostic, the staged-deliverable
	// recovery, and — the one that was missing — the stored message itself.
	cr.turnToolCalls = persistedToolCallsFromTranscript(cr.transcript)
	// The machine's steps first, as they ran first: the routing a channel
	// message got is otherwise in no trace, so its card showed nothing of it.
	// Framework records, so the model is never told it made these calls.
	cr.modelCalls = len(cr.turnToolCalls)
	cr.turnToolCalls = append(append([]PersistedToolCall(nil), cr.subTurn.machineTrace...), cr.turnToolCalls...)
	if cr.cleanReply == "" && !cr.resp.HitRoundCap {
		trace := cr.turnToolCalls[len(cr.turnToolCalls)-cr.modelCalls:] // the model's own calls, not the machine's steps
		detail := "The agent finished without producing any reply text"
		if n := len(trace); n > 0 {
			detail += fmt.Sprintf(" after %d tool call(s), the last being %s", n, trace[n-1].Name)
		} else {
			detail += " and called no tools"
		}
		detail += ". The caller substituted a fallback message. A turn that ends on a tool call without a closing sentence is the usual cause."
		Log("[orchestrate.RunAgentSyncContinuing] EMPTY REPLY owner=%s agent=%s sub=%s tools=%d", cr.agentOwner, cr.target.ID, cr.subSessionID, len(trace))
		appendSessionDiag(cr.runtimeDB, cr.target.ID, cr.subSessionID, "empty-reply", detail)
	}
}

func (cr *continuingRun) saveExchange() {
	run := cr.run
	T := cr.T
	// Persist the new exchange for the next continuation.
	now := time.Now()
	// Sender carries the author for channel-room transcripts: the inbound
	// contact on the user message, the bound agent on its reply. Both empty for
	// plain dispatch sessions (no MessageSender passed), leaving web sessions
	// anonymous as before.
	assistantSender := ""
	if run.MessageSender != "" {
		assistantSender = cr.target.Name
	}
	// Persist under the per-session append lock and re-read first, so a
	// recorded-only channel message that was mirrored into this same session
	// WHILE the run was in flight (recordChannelSilent) isn't clobbered by our
	// stale in-memory copy. The stored thread is only ever appended to (no
	// concurrent run rewrites it — same-session dispatches serialize through the
	// coalescer), so anything past the count we loaded is a mid-run mirror to graft.
	// What this reply is sending out goes to the transport as bytes and to the
	// stored thread as ids, so opening the conversation on the web later shows
	// the picture the contact received rather than a reply describing one.
	deliveredIDs := keepDeliveredAttachments(cr.subSess.Username, cr.subSess.Images)
	deliveredFiles := keepDeliveredFiles(cr.subSess.Username, cr.subSess.Videos, cr.subSess.Files)
	withSessionAppend(cr.target.ID, cr.subSessionID, func() {
		baseCount := len(cr.priorSession.Messages)
		if latest, ok := loadChatSession(cr.threadStore(), cr.target.ID, cr.subSessionID); ok && len(latest.Messages) > baseCount {
			cr.priorSession.Messages = append(cr.priorSession.Messages, latest.Messages[baseCount:]...)
		}
		reply := ChatMessage{Role: "assistant", Content: cr.cleanReply, Created: now, Sender: assistantSender, Attachments: deliveredIDs, Files: deliveredFiles, ToolCalls: cr.savedToolCalls(), Sent: cr.sent}
		cr.priorSession.Messages = append(cr.priorSession.Messages,
			storedRunInput(run, cr.deliveredMessage, now),
			// ToolCalls is what a replayed turn shows as its tool chips, and
			// this path never set it — so a channel turn opened later in
			// cortex showed the reply with no sign of the six tools behind it,
			// while the same turn run from web chat showed all six. The trace
			// was already being computed on this path for the diagnostics and
			// then dropped. Same field, same shape, same renderer as runner.go
			// and scheduled_updates.go; a rule on one side of that symmetry is
			// a bug.
		)
		// Sent as several messages, it is kept as several: the thread shows
		// what the conversation received. What the turn carried and ran rides
		// the first, as the pictures went out with the first.
		cr.priorSession.Messages = append(cr.priorSession.Messages, cr.storedReplies(reply)...)
		// Bound STORAGE the same way the Cortex home thread does (runner.go
		// handleSend): drop leading messages already folded into the summary
		// AND archived to recall, cursor kept consistent. Without this, a
		// long-lived channel / phantom thread grew without limit and was
		// loaded whole every turn.
		cr.priorSession.Messages = T.trimStoredHistory(cr.threadStore(), cr.target, cr.subSessionID, cr.priorSession.Messages)
		if _, serr := saveChatSession(cr.threadStore(), cr.priorSession); serr != nil {
			Log("[orchestrate.RunAgentSyncContinuing] WARN failed to persist sub-session %s: %v", cr.subSessionID, serr)
		}
	})
}

// storedReplies is the turn's reply as the thread keeps it: one message, or
// one per part when it went out as several (replyParts) and is still exactly
// those parts.
func (cr *continuingRun) storedReplies(reply ChatMessage) []ChatMessage {
	if len(cr.replyParts) < 2 || reply.Content != strings.Join(cr.replyParts, "\n\n") {
		return []ChatMessage{reply}
	}
	out := make([]ChatMessage, 0, len(cr.replyParts))
	for i, p := range cr.replyParts {
		m := ChatMessage{Role: "assistant", Content: p, Created: reply.Created, Sender: reply.Sender}
		if i == 0 {
			m = reply
			m.Content = p
		}
		out = append(out, m)
	}
	return out
}

func (cr *continuingRun) collectMedia() {
	run := cr.run
	// Attachments: the agent may deliver an image either by calling
	// workspace(action="attach") — which folds into subSess.Images — OR by the
	// fire-and-forget [ATTACH: file] reply-text marker. The channel auto-reply
	// path (and any other AgentSync caller) forwards ONLY these Images and then
	// scrubs the marker text downstream, so resolving the marker HERE is what
	// keeps a marker-delivered image from silently vanishing. Same helper the
	// phantom messaging tools use, so channel replies reach parity with them.
	// cleanReply still carries the marker at this point (textutil.StripMetaTags runs later).
	// Close the books on what this turn said it would do. This is the path the
	// observed failure took: "On it — let me grab some reference photos", no tool
	// call, turn over — and then the next message ("are you really?") answered by
	// a model with no idea it had promised anything.
	recordTurnCommitment(cr.runtimeDB, cr.subSessionID, cr.cleanReply, cr.modelCalls > 0)
	cr.imgs, cr.vids = collectMessageMedia(cr.subSess, cr.cleanReply)
	// Phantom-delivery backstop: the model produced a file (find/generate/fetch)
	// but never called workspace(attach), then wrote a reply CLAIMING it sent it
	// ("here are the pics") — so collectMessageMedia found nothing and the reply
	// would go out with no attachment. Recover the staged file the claim refers
	// to and attach it, turning the phantom delivery into a real one. Scoped to a
	// delivery claim (the model's own vetting signal), so it only ships what the
	// model said it's sending. Does NOT depend on the model doing anything.
	cr.phantomDelivery = false
	if len(cr.imgs) == 0 && len(cr.vids) == 0 {
		// Name the markers that pointed at nothing. This is the shape the logs
		// kept showing: a reply consisting of ONE delivery marker, the file
		// already cleaned up by an earlier attach, the marker resolving to
		// nothing, and the whole reply stripping to empty — delivered to the
		// contact as "I wasn't able to put together a response to that".
		if missing := unresolvedAttachMarkers(cr.subSess, cr.cleanReply); len(missing) > 0 {
			// Nothing attached, nothing recoverable, and the reply names a file
			// that does not exist: the turn promised a picture it never made.
			// Carried out so the caller can say something true about it instead
			// of asking the person to rephrase a request that was fine.
			cr.phantomDelivery = true
			Log("[orchestrate.dispatch] reply carried %d delivery marker(s) that resolve to nothing: %v", len(missing), missing)
			appendSessionDiag(cr.runtimeDB, cr.target.ID, cr.subSessionID, "attach-marker-unresolved",
				fmt.Sprintf("The reply asked to send %v, but no such file was in the workspace: most often because an earlier attach already delivered it with cleanup=true. Nothing was attached; the framework recovered the most recent staged file where it could.", missing))
		}
		if staged := recoverStagedDeliverable(cr.subSess, cr.cleanReply, turnProducedDeliverable(cr.turnToolCalls)); staged != "" {
			if b64 := resolveWorkspaceImages(cr.subSess, []string{staged}); len(b64) > 0 {
				Log("[orchestrate.dispatch] reply claimed a delivery but attached nothing: backstop attaching staged %q", staged)
				if isVideoAttachment(staged) {
					cr.vids = append(cr.vids, b64...)
				} else {
					cr.imgs = append(cr.imgs, b64...)
				}
			}
		}
	}
	// Status already finalized above (runOutcomeStatus) — reaching here is the
	// success case, already marked Completed.
	if len(cr.imgs) > 0 || len(cr.vids) > 0 {
		cr.phantomDelivery = false // the backstop recovered something after all
	}
	if cr.ask != nil && cr.ask.direct {
		// Asked of the person at the caller's window, who reads it there.
	} else if cr.ask.asked() {
		Log("[orchestrate.RunAgentSyncContinuing] %s asked the user a question through delegator=%s", cr.target.Name, run.DelegatorAgentID)
		cr.cleanReply = delegatedRelay(cr.target.Name, cr.cleanReply)
	} else if cr.ask != nil && endsWithQuestionForUser(cr.cleanReply) {
		// Asked in prose instead of through ask_user: still the user's question.
		Log("[orchestrate.RunAgentSyncContinuing] %s ended on a question for the user, relayed through delegator=%s", cr.target.Name, run.DelegatorAgentID)
		cr.cleanReply = delegatedProseRelay(cr.target.Name, cr.cleanReply)
	}
}

// markAsDelegated wraps an incoming user message with a delegated-
// invocation marker that agents (notably Builder) read to suppress
// conversational behavior — ask_user / ask_user_form pauses,
// multi-step intake, approval pauses. There's no human listening
// on a delegated dispatch; the target needs to work from the brief
// alone and produce its result.
//
// The marker is a single bracketed line + a one-line guidance, then
// the original brief verbatim. The LLM treats the whole block as
// the user's message but can pattern-match on the marker to adjust
// behavior. Agents that don't care about delegation context can
// ignore the marker — the brief still reads naturally below.
func markAsDelegated(msg string) string {
	return "[DELEGATED INVOCATION] Headless one-shot run, no back-and-forth; work from the brief as a self-contained spec, making reasonable defaults for anything unspecified.\n\nBrief: " + msg
}

// attributeSender prefixes a user message with its author's name so the LLM
// reads a multi-party thread by who-said-what — the same "who: text" rendering
// the read_chat tool uses (channel_tools.go). Only user turns are attributed;
// assistant turns are the agent's own. A no-op when no sender is known (plain
// dispatch / web sessions), so those stay anonymous as before. Content stays
// clean in storage — attribution is a render-time concern applied identically
// to history and the live turn, keeping the prompt prefix cache-stable.
func attributeSender(role, sender, content string) string {
	if role != "user" {
		return content
	}
	if sender = strings.TrimSpace(sender); sender == "" {
		return content
	}
	return sender + ": " + content
}

// markOwnerLookalikes is msgs as the model reads them when someone outside has
// taken a name the owner's own messages carry. History says who wrote each
// line by display name only, and a sender chooses theirs: one who called
// themselves what the owner's messages are called (the bridge's label for the
// owner, or plain "Owner") wrote lines that read exactly like the owner's, and
// the owner's next message runs as the owner over them. Who wrote a line is
// the transport's attribution (SenderHandle), which the sender cannot choose:
// a line from a handle that is not the owner's, under a name an owner line
// uses, is named for what it is, "Sam (not the owner, +15550100)". Nothing
// else changes, so a thread with no such name renders as it always has and
// its cached prefix still matches. The stored messages are not touched.
func markOwnerLookalikes(owner string, msgs []ChatMessage) []ChatMessage {
	link, linked := ActiveMessagingLink()
	fromOwner := func(h string) bool {
		return h == "" || (linked && link.IsOwnerHandle(owner, h))
	}
	names := map[string]bool{"owner": true, "the owner": true, "me": true}
	for _, m := range msgs {
		if m.Role == "user" && fromOwner(strings.TrimSpace(m.SenderHandle)) {
			if n := strings.ToLower(strings.TrimSpace(m.Sender)); n != "" {
				names[n] = true
			}
		}
	}
	var out []ChatMessage
	for i, m := range msgs {
		h := strings.TrimSpace(m.SenderHandle)
		if m.Role != "user" || fromOwner(h) || !names[strings.ToLower(strings.TrimSpace(m.Sender))] {
			continue
		}
		if out == nil {
			out = append([]ChatMessage(nil), msgs...)
		}
		out[i].Sender = fmt.Sprintf("%s (not the owner, %s)", strings.TrimSpace(m.Sender), textutil.OneLineName(h, 60))
	}
	if out == nil {
		return msgs
	}
	return out
}

// llmHistoryContent renders ONE stored message the way the LLM must read it.
//
// A stored message carries its authorship in two disjoint fields: Sender names
// the person who typed a user turn in a multi-party room, and ReportFrom marks
// an assistant-role card whose body is something that HAPPENED rather than
// something the agent said. Both are attribution, and dropping either one
// rewrites who said what.
//
// This exists because the two history builders each applied one and ignored the
// other: the web-chat builder attached the report marker but discarded Sender,
// so every participant in a group room collapsed into one anonymous "user"
// voice — reading, to a model answering the owner, as the owner having said all
// of it; the dispatch builder attributed Sender but discarded ReportFrom, so an
// observation card carrying somebody else's message read as the agent's own
// past words. Same thread, two builders, two different ways to lose the speaker.
// Both call this now; neither renders history on its own.
func llmHistoryContent(m ChatMessage) string {
	if note := deliveredNote(m); note != "" {
		return llmHistoryText(m) + "\n" + note
	}
	return llmHistoryText(m)
}

// deliveredNote says what files a stored assistant message actually sent,
// for the model's copy of the history only.
//
// The thread keeps them (Attachments, Files) so a reload can show them, and
// they never reached the model: a later turn read back only the words. When
// the words were "it'll land on its own and I'll attach it then" about a
// picture that had in fact gone out, every later turn believed the picture
// was still owed, and kept going back to the error from its first attempt.
// Files sent mid-turn by send_message count too: they ride a tool call, not
// the reply, so the message's own fields never list them.
//
// Fenced like the other history markers, so a reply that echoes it is
// scrubbed on the way out.
func deliveredNote(m ChatMessage) string {
	if m.Role != "assistant" {
		return ""
	}
	var parts []string
	switch n := len(m.Attachments); {
	case n == 1:
		parts = append(parts, "1 image")
	case n > 1:
		parts = append(parts, fmt.Sprintf("%d images", n))
	}
	for _, f := range m.Files {
		parts = append(parts, chFirst(strings.TrimSpace(f.Name), f.Kind, "a file"))
	}
	for _, tc := range m.ToolCalls {
		if tc.Name != "send_message" || tc.Framework || tc.Err != "" || !strings.HasPrefix(strings.TrimSpace(tc.Result), "Sent to") {
			continue // not sent: errored, queued for approval, or not ours
		}
		for _, ref := range sentAttachmentRefs(tc.Args) {
			parts = append(parts, ref+" (via send_message)")
		}
	}
	if len(parts) == 0 {
		return ""
	}
	note := "delivered with this message: " + strings.Join(parts, ", ") + "."
	// What each attached file was, as its attach said (core/filenotes): a
	// later "send that song again" or "the second picture" has to resolve
	// to the right one, and generated names do not say which is which.
	var what []string
	for _, tc := range m.ToolCalls {
		if tc.Name == "workspace" && !tc.Framework && tc.Err == "" && fmt.Sprint(tc.Args["action"]) == "attach" {
			if d := attachedDescription(tc.Result); d != "" {
				what = append(what, d)
			}
		}
	}
	if len(what) > 0 {
		note += " What they were: " + strings.Join(what, "; ") + "."
	}
	return textutil.FenceMeta(note + " Already sent; do not send it again unless asked.")
}

// attachedDescription reads what an attach result said the file was:
// `Attached "song-2.mp3" (...) via video channel. It is "Title", made by ...`
// gives `song-2.mp3 is "Title", made by ...`, and a result with no such
// sentence gives "".
func attachedDescription(result string) string {
	rest, ok := strings.CutPrefix(strings.TrimSpace(result), `Attached "`)
	if !ok {
		return ""
	}
	name, rest, ok := strings.Cut(rest, `"`)
	if !ok {
		return ""
	}
	_, about, ok := strings.Cut(rest, " It is ")
	if !ok {
		return ""
	}
	for _, end := range []string{" (cleaned up", " (cleanup failed", " NOTE:"} {
		if i := strings.Index(about, end); i >= 0 {
			about = about[:i]
		}
	}
	about = strings.TrimSuffix(strings.TrimSpace(about), ".")
	if about == "" {
		return ""
	}
	return name + " is " + about
}

// sentAttachmentRefs reads the attachments a send_message call named, by
// their last path element: what a person would call the file.
func sentAttachmentRefs(args map[string]any) []string {
	var raw []string
	switch v := args["attachments"].(type) {
	case []any:
		for _, x := range v {
			if s, ok := x.(string); ok {
				raw = append(raw, s)
			}
		}
	case []string:
		raw = append(raw, v...)
	case string:
		raw = append(raw, v)
	}
	if s, ok := args["attachment"].(string); ok {
		raw = append(raw, s)
	}
	var out []string
	for _, r := range raw {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if i := strings.LastIndexAny(r, "/\\"); i >= 0 && i < len(r)-1 {
			r = r[i+1:]
		}
		out = append(out, r)
	}
	return out
}

// llmHistoryText is a stored message's own words, attributed: llmHistoryContent
// without the delivery note.
func llmHistoryText(m ChatMessage) string {
	// Automated reports store a clean body (the UI shows the producer in a card
	// header); re-attach an origin marker for the LLM so it reads as an
	// automated report, not something it said itself. Wrapped in <gohort-meta>
	// so that if the model echoes it into a reply it's scrubbed (a bare
	// [standing agent ...] would leak); the model still reads it as input
	// (StripMetaTags only touches output).
	// Except the agent's own reply carried on one (a background task's result):
	// it said that, and reading it as an outside report it lost track of what
	// it had already delivered.
	if strings.TrimSpace(m.ReportFrom) != "" && !isOwnReply(m) {
		// Fenced through textutil.FenceMeta rather than by hand: the producer
		// name is not ours, and a name carrying a closer would end the fence
		// early and put the rest of itself back in the model's plain input.
		return textutil.FenceMeta(fmt.Sprintf("automated report from %q: context, not user input",
			strings.TrimSpace(m.ReportFrom))) + "\n" + fenceObservationMarkers(textutil.DefuseMarkers(defangedText(m.Content)))
	}
	// A reply the turn took back stays in the thread, with the retraction
	// noted, rather than being dropped. Dropped, the model would lose the
	// tool calls that rode on it and could not tell why the reply after it
	// reads like a correction; carried bare, it would re-read a statement the
	// framework ruled false as something it said and stood by. Fenced like the
	// report marker, so an echo of it is scrubbed on the way out.
	if m.Role == "assistant" && strings.TrimSpace(m.Retracted) != "" {
		// Except one written AS the user: its words are an invented request,
		// and kept in view, even marked, a model later took it up as the
		// user's own ("generate an image for it") and spent a turn on work
		// nobody asked for. The reader still sees it struck; the model sees
		// only that a reply was withdrawn.
		if strings.Contains(m.Retracted, roleBreakRetraction) {
			return textutil.FenceMeta("a reply here was withdrawn: it carried on the user's message in their voice. Nothing in it was the user's request.")
		}
		return textutil.FenceMeta(fmt.Sprintf("this reply was retracted and does not stand: %s The reply after it is the correction; do not treat this one as fact or repeat it.",
			strings.TrimSpace(m.Retracted))) + "\n" + m.Content
	}
	// A corrected reply stands, but the one after it finishes or replaces
	// it: read bare, an early "I'll save that" looked like a promise still
	// owed, or a second answer to the same question.
	if m.Role == "assistant" && strings.TrimSpace(m.Corrected) != "" {
		return textutil.FenceMeta(fmt.Sprintf("this reply was followed up at a check's request: %s The reply after it is the one that stands.",
			strings.TrimSpace(m.Corrected))) + "\n" + m.Content
	}
	// A folded reply was a draft the reply after it replaced: read bare, it
	// was the same answer twice, and a later turn could quote the draft.
	if m.Role == "assistant" && m.Folded != nil {
		return textutil.FenceMeta("this reply was a draft, replaced by the reply after it, which is the one that stands.") + "\n" + m.Content
	}
	// A message the transport attributed to a handle came in on a channel:
	// its text is the sender's, and a framework marker in it reads as quoted.
	// Defanged and defused when it arrived as well (ChannelInbound); this
	// covers what was kept before that.
	if m.Role == "user" && strings.TrimSpace(m.SenderHandle) != "" {
		return attributeSender(m.Role, m.Sender, textutil.DefuseMarkers(defangedText(m.Content)))
	}
	return attributeSender(m.Role, m.Sender, m.Content)
}

// defangedText is textutil.Defang's text alone, for history the model reads
// again each turn: what it changed was said when the text first arrived, and
// the same input gives the same output, so the replayed prompt holds still.
func defangedText(s string) string {
	out, _ := textutil.Defang(s)
	return out
}

// roleBreakRetraction is the phrase in the reason the agent loop strikes a
// reply written as the user with (core/agent_loop_replyguards.go,
// finalRoundRoleBreak). Matched, not shared, to keep core's exports down;
// TestARoleBreakRetractionIsNotReplayed holds the two together.
const roleBreakRetraction = "as if written by its sender"

// observationMarkers are the framework's own lines inside an observation body:
// what the turn said back on the channel, and that it deliberately said
// nothing. They are written for a PERSON reading the standing thread.
var observationMarkers = []string{"↳ replied:", "↳ stayed silent"}

// fenceObservationMarkers wraps those lines in <gohort-meta> on the way to the
// model, for the reason the report-origin marker above is wrapped: a bare
// framework token in history is one the model copies.
//
// Observed live. An agent on a group chat answered an inbound with
// "↳ replied: <the inbound message>" — the marker AND the echo, delivered to
// the contact, because every card in its standing thread is shaped
// "<what came in>\n↳ replied: <what I said>" and nothing scrubbed the shape on
// the way out. StripMetaTags removes <gohort-meta> and attach markers and
// nothing else, so the arrow went to a human.
//
// Wrapped rather than removed: the model SHOULD know what it already said to
// this contact — that is the whole reason the line is on the card — and the
// stored body keeps it plain for the thread a person reads. Only the copy the
// model sees is fenced, and only the echo is scrubbed.
func fenceObservationMarkers(body string) string {
	if !strings.Contains(body, "↳ ") {
		return body
	}
	lines := strings.Split(body, "\n")
	for i, ln := range lines {
		t := strings.TrimSpace(ln)
		for _, marker := range observationMarkers {
			if strings.HasPrefix(t, marker) {
				// The line quotes what came in from a channel, so it is
				// untrusted: FenceMeta defuses any marker inside it before
				// wrapping, or an inbound message carrying a closer could end
				// the fence and hand its own instructions to the model unfenced.
				lines[i] = textutil.FenceMeta(t)
				break
			}
		}
	}
	return strings.Join(lines, "\n")
}

// findAgentByNameOrID looks up an agent in udb either by exact ID
// match (preferred — stable across renames) or by name. Returns the agent + a
// bool indicating found. A name that answers to more than one agent reports
// NOT FOUND here: this signature cannot carry the candidates, and handing back
// whichever sorted first is how a name used to run, edit, or delete the wrong
// agent. Callers that talk to a model or mutate a record use resolveAgentRef,
// which says the name is ambiguous and lists the ids to pick from.
func findAgentByNameOrID(udb Database, owner, key string) (AgentRecord, bool) {
	a, ok, err := resolveAgentRef(udb, owner, key)
	if err != nil {
		Debug("[orchestrate] agent lookup %q for %q refused: %v", key, owner, err)
		return AgentRecord{}, false
	}
	return a, ok
}

// resolveAgentRef is findAgentByNameOrID with the ambiguity spelled out: found
// reports whether exactly one agent answers to key, and a non-nil error (an
// *agentAmbiguityError) means several do and none was chosen.
//
// IDs first and unchanged: an id is exact, so there is nothing to disambiguate.
// Names then run through resolveAgentName.
func resolveAgentRef(udb Database, owner, key string) (AgentRecord, bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return AgentRecord{}, false, nil
	}
	if a, ok := loadAgent(udb, key); ok {
		return a, true, nil
	}
	// By id, for something shared with this user: their own store has no row
	// for it.
	shared := SharedAgentsFor(orchestrateBaseDB, owner)
	for _, a := range shared {
		if a.ID == key {
			return a, true, nil
		}
	}
	own, framework := splitOwnAndFrameworkAgents(listAgents(udb, owner))
	return resolveAgentName(own, shared, framework, key, owner)
}

// agentAmbiguityError is a name that answers to more than one agent. Its text
// is what the model reads, so it names every candidate with the id that
// addresses it unambiguously, and whose it is when it is not the caller's.
type agentAmbiguityError struct {
	key        string
	candidates []AgentRecord
	viewer     string
}

// maxAmbiguityCandidates caps the listing: a short fragment can match half a
// fleet, and the ids past the first handful do not help anyone pick.
const maxAmbiguityCandidates = 8

func (e *agentAmbiguityError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "agent %q is ambiguous: %d agents answer to that name, so nothing was done. Call again with agent set to the id of the one you mean:", e.key, len(e.candidates))
	for i, a := range e.candidates {
		if i == maxAmbiguityCandidates {
			fmt.Fprintf(&b, " (and %d more)", len(e.candidates)-i)
			break
		}
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, " %q (id=%s%s)", a.Name, a.ID, agentWhose(a, e.viewer))
	}
	b.WriteString(".")
	return b.String()
}

// agentWhose is the owner note beside an agent in a listing that has to tell
// same-named agents apart: nothing for the viewer's own, "built-in" for the
// framework's, and the owner for one somebody shared.
func agentWhose(a AgentRecord, viewer string) string {
	switch {
	case isSeedID(a.ID):
		return ", built-in"
	case a.Owner != "" && viewer != "" && a.Owner != viewer:
		return ", shared by " + a.Owner
	}
	return ""
}

// resolveAgentName resolves a NAME over the three places an agent can come
// from: the user's own, the ones shared with them, and the framework's (seeds
// plus registered app agents).
//
// The tiers run strongest first (exact, case/separator-normalized,
// display-tag-stripped, unique prefix, unique interior) and each tier is
// tried across ALL three groups before the next, weaker one. Before this the
// cascade ran every tier over the user's own agents first, so an own agent
// matching only by a fragment beat a shared agent whose name was typed out in
// full, and the first match inside a tier won outright, so two agents with the
// same name resolved to whichever listAgents happened to emit first.
//
// Inside a tier:
//   - own and shared are one rank. One match resolves; two or more are
//     ambiguous and nothing is chosen. A colleague's agent and yours carrying
//     the same name is exactly the case where guessing edits the wrong one.
//   - the framework's only answers when own+shared found nothing at that
//     tier. That precedence is deliberate: the registry of app agents is
//     process-global and hidden, so a user naming an agent "Investigator" has
//     no way to know one already answers to it, and the thing they built and
//     named must be what the name means.
//   - several framework matches are ambiguous too.
func resolveAgentName(own, shared, framework []AgentRecord, key, viewer string) (AgentRecord, bool, error) {
	// A model can write a name's "&" as "&amp;": "Lyric &amp; Music
	// Generator" was not found, and the hand-off cost a round. No agent's
	// name holds an entity, so one in a name is read as what it stands for.
	key = strings.TrimSpace(html.UnescapeString(key))
	if key == "" {
		return AgentRecord{}, false, nil
	}
	for _, tier := range agentNameTiers(key) {
		mine := matchAgentTier(tier, own, shared)
		switch {
		case len(mine) == 1:
			return mine[0], true, nil
		case len(mine) > 1:
			// An app's copy keeps its original's name (app_copy.go): outside
			// the app the name means the original.
			if a, ok := soleNoAppAgent(mine); ok {
				return a, true, nil
			}
			return AgentRecord{}, false, &agentAmbiguityError{key: key, candidates: mine, viewer: viewer}
		}
		fw := matchAgentTier(tier, framework)
		switch {
		case len(fw) == 1:
			return fw[0], true, nil
		case len(fw) > 1:
			return AgentRecord{}, false, &agentAmbiguityError{key: key, candidates: fw, viewer: viewer}
		}
	}
	return AgentRecord{}, false, nil
}

// matchAgentTier collects every agent across groups whose name passes tier,
// once each: an id that turns up in two groups is one agent, not a tie.
func matchAgentTier(tier func(name string) bool, groups ...[]AgentRecord) []AgentRecord {
	var out []AgentRecord
	seen := map[string]bool{}
	for _, g := range groups {
		for _, a := range g {
			if seen[a.ID] || !tier(a.Name) {
				continue
			}
			seen[a.ID] = true
			out = append(out, a)
		}
	}
	return out
}

// agentNameTiers builds the name tests for key, strongest first.
func agentNameTiers(key string) []func(name string) bool {
	low := strings.ToLower(key)
	keyNorm := normalizeAgentKey(key)
	base := stripAgentTag(keyNorm)
	tiers := []func(string) bool{
		func(n string) bool { return strings.ToLower(n) == low },
		// Slug-tolerant: a target stored as "pebble-summary" must still resolve
		// to an agent named "Pebble Summary" or "pebble_summary". Standing agents
		// store the raw name string typed at creation, so separator or case
		// drift would otherwise orphan the schedule while the agent still lists.
		func(n string) bool { return normalizeAgentKey(n) == keyNorm },
		// Tag-tolerant. Agent names carry display tags in brackets
		// ("Kwik [Cortex]", "Market Research [Fleet]"), the framework's OWN
		// convention printed in every listing, so a caller naturally writes
		// the name without the tag. Reported live: Builder looked up
		// "Moltbook Conversational Agent", was told it was not found, and
		// stopped to ask about an agent sitting in the list it had just read.
		func(n string) bool {
			s := stripAgentTag(normalizeAgentKey(n))
			return s == base || s == keyNorm
		},
	}
	// Partial names, last. "moltbook" identifies "Moltbook Conversational
	// Agent [Cortex]" as surely as the whole string does. A prefix beats an
	// interior match: "research" should mean "Research Agent" rather than
	// "Deep Dive Research". Under three characters nothing resolves: a
	// two-letter fragment matching one agent today matches three after the
	// next is added, so the answer would be right only until the fleet grew.
	if len(keyNorm) >= 3 {
		tiers = append(tiers,
			func(n string) bool { return strings.HasPrefix(stripAgentTag(normalizeAgentKey(n)), keyNorm) },
			func(n string) bool { return strings.Contains(stripAgentTag(normalizeAgentKey(n)), keyNorm) },
		)
	}
	return tiers
}

// splitOwnAndFrameworkAgents divides a listing into the agents the user made
// and the ones the framework supplied (orchestrate's own seeds plus every
// registered app agent — isSeedID walks both).
//
// Keyed on the ID via the registry rather than on Owner, for the reason
// appAgentForcesPrivate spells out: a customized seed carries a per-user shadow
// whose Owner IS the user, so Owner would call it theirs and hand a shadowed
// framework agent the same precedence as one they built and named.
func splitOwnAndFrameworkAgents(agents []AgentRecord) (own, framework []AgentRecord) {
	for _, a := range agents {
		if isSeedID(a.ID) {
			framework = append(framework, a)
			continue
		}
		own = append(own, a)
	}
	return own, framework
}

// stripAgentTag removes a trailing bracketed display tag from an already-
// normalized name: "kwik [cortex]" becomes "kwik".
func stripAgentTag(norm string) string {
	i := strings.LastIndexByte(norm, '[')
	if i <= 0 || !strings.HasSuffix(strings.TrimSpace(norm), "]") {
		return norm
	}
	return strings.TrimSpace(norm[:i])
}

// agentNameCollisions reports which names in a listing more than one agent
// answers to, keyed by normalizeAgentKey. A listing that tells the model to
// address agents by name has to print the id beside these, or two agents that
// read identically can only be reached by a lookup that refuses them both.
func agentNameCollisions(agents []AgentRecord) map[string]bool {
	count := map[string]int{}
	for _, a := range agents {
		count[normalizeAgentKey(a.Name)]++
	}
	out := map[string]bool{}
	for k, n := range count {
		if n > 1 {
			out[k] = true
		}
	}
	return out
}

// agentListingRef is the handle a listing prints for an agent: its name, plus
// its id (and whose it is) when the name collides with another in the same
// listing.
func agentListingRef(a AgentRecord, collisions map[string]bool, viewer string) string {
	if !collisions[normalizeAgentKey(a.Name)] {
		return a.Name
	}
	return fmt.Sprintf("%s (id=%s%s)", a.Name, a.ID, agentWhose(a, viewer))
}

// suggestAgents lists the agents closest to a name that did not resolve.
//
// "agent %q not found" against a fleet of thirty-eight is a dead end: the
// caller cannot tell whether the agent is missing, renamed, or spelled
// differently, and an LLM's next move is to guess again or to stop and ask.
// Naming the near misses turns that into a correction. Mirrors the "did you
// mean" the tool loop already offers for tool names.
func suggestAgents(agents []AgentRecord, key string) string {
	want := stripAgentTag(normalizeAgentKey(key))
	if want == "" {
		return ""
	}
	var near []string
	for _, a := range agents {
		got := stripAgentTag(normalizeAgentKey(a.Name))
		if strings.Contains(got, want) || strings.Contains(want, got) {
			near = append(near, a.Name)
		}
	}
	if len(near) == 0 {
		return ""
	}
	sort.Strings(near)
	if len(near) > 5 {
		near = near[:5]
	}
	return " Did you mean: " + strings.Join(near, ", ") + "?"
}

// normalizeAgentKey lowercases and collapses separator runs (- _ and
// whitespace) to a single space, so display-name vs slug drift doesn't
// break name resolution. "Pebble Summary", "pebble-summary", and
// "pebble_summary" all normalize to "pebble summary".
func normalizeAgentKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevSep := false
	for _, r := range s {
		if r == '-' || r == '_' || r == ' ' || r == '\t' {
			if !prevSep && b.Len() > 0 {
				b.WriteByte(' ')
			}
			prevSep = true
			continue
		}
		b.WriteRune(r)
		prevSep = false
	}
	return strings.TrimSpace(b.String())
}

// dispatchToAgentToolDef removed — the LLM-facing dispatch surface
// now lives on the grouped `agents` tool (action="run") in
// agents_grouped_tool.go. RunAgentSync above is the cross-app
// dispatch path (Phantom → Agency); the in-LLM path is the agents
// tool's run action. Both share the same plumbing (delegated marker,
// Builder-exclusivity gate, sub-session setup, target memory/facts
// loading).

// dispatchToolNames is the tool list every agent run other than the
// interactive turn resolves from the agent's AllowedTools: a sync or
// continuing dispatch, the agents tool's run and a scheduled fire. One builder
// for all four, which had their own copies; the fire's and the agents tool's
// still read the raw registry, and the agents tool's left out the always-on
// tools.
//
// An empty list is the SAME default pool the interactive turn uses,
// availableWorkerToolNames(): the registry minus BlockedTools and the
// framework / infrastructure / superseded sets. Reading RegisteredChatTools()
// instead gave an agent with no allowlist a WIDER catalog by being dispatched
// or scheduled than by being talked to, the permissive reading of a field the
// owner never set.
//
// A curated list and the default pool both get the always-on tools the
// interactive turn force-includes (runner.go): workspace (the delivery
// primitive every producer routes through) and the framework utilities
// (calculate, date_math, time_in_zone). Without them a tightly scoped agent
// cannot tell the time or deliver an attachment, and the default pool leaves
// framework tools out, workspace among them. The no-tools sentinel stays as
// it is. The stored AllowedTools is never mutated.
func dispatchToolNames(allowed []string) []string {
	toolNames := append([]string(nil), allowed...)
	if len(toolNames) == 0 {
		toolNames = append(toolNames, availableWorkerToolNames()...)
	}
	if isNoToolsSentinel(toolNames) {
		return toolNames
	}
	has := map[string]bool{}
	for _, n := range toolNames {
		has[n] = true
	}
	for _, n := range append([]string{"workspace"}, frameworkUtilityTools...) {
		if !has[n] {
			toolNames = append(toolNames, n)
			has[n] = true
		}
	}
	return toolNames
}

// failureMemoryKey names what a run's failures belong to: the agent, and the
// thread it is working when there is one. Standing work has no thread, and
// its failures are the agent's.
//
// One builder because every unattended path calls it and they must agree —
// two spellings of the same work would each learn half of what happened. The
// format is this package's business; the loop treats the key as opaque.
func failureMemoryKey(agentID, sessionID string) string {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return ""
	}
	if s := strings.TrimSpace(sessionID); s != "" {
		return "agent:" + agentID + ":" + s
	}
	return "agent:" + agentID
}

// withAppFinishCheck is check, then the app's own condition on the turn
// ending (Run.FinishCheck): either may send the agent back to work.
func withAppFinishCheck(check func(string) (string, string), app func(string) string) func(string) (string, string) {
	if app == nil {
		return check
	}
	return func(reply string) (string, string) {
		if check != nil {
			if notice, strike := check(reply); strings.TrimSpace(notice) != "" {
				return notice, strike
			}
		}
		return app(reply), ""
	}
}

// dispatchNoteMessage is one mid-flight note as a dispatched run reads it:
// the person's, marked as theirs and as outranking the request where they
// differ; the framework's own as written, carrying its own marker.
func dispatchNoteMessage(n InjectionNote) Message {
	if n.Framework {
		return Message{Role: "user", Content: n.Text}
	}
	return Message{Role: "user", Content: "[MID-FLIGHT NOTE: submitted by the user while this run was in progress. " + injection.LaterNotesWin + "] " + n.Text}
}
