package orchestrate

import (
	"context"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/effort"
)

// dispatchPriorReports is the standing activity dispatchSystemPrompt shows the
// agent, as the judge reads it: the same condition, the same lines. A reply
// recapping what that block told the agent is reporting, not inventing.
func dispatchPriorReports(target AgentRecord, sessID string, runtimeDB Database) []string {
	if !target.Cortex || sessID == cortexSessionID(target.ID) {
		return nil
	}
	var out []string
	for _, l := range cortexContextLines(runtimeDB, target.ID) {
		out = append(out, strings.TrimPrefix(l, "- "))
	}
	return out
}

// dispatchSystemPrompt assembles the system prompt for an external/channel
// dispatch (RunAgentSync / RunAgentSyncContinuingRich): the agent's context
// (rules + facts) over its OrchestratorPrompt, then the Available-agents/skills
// block, then the "Your custom tools (load before use)" section, then the
// capability blocks, and LAST, for a Cortex agent answering outside its own
// cortex thread, its recent cortex feed (the one block that changes run to
// run, so the cached prefix runs up to it).
// Single source of truth so adding a prompt block (as custom-tools just did)
// can't get appended to one dispatch site and forgotten on the other.
func dispatchSystemPrompt(ctx context.Context, target AgentRecord, subFacts []MemoryFact, availableBlock, customToolPrompt, sessID string, runtimeDB Database, user string, surface promptSurface) string {
	return dispatchSystemPromptMem(ctx, target, subFacts, availableBlock, customToolPrompt, sessID, runtimeDB, runtimeDB, user, surface, nil)
}

// dispatchSystemPromptMem is dispatchSystemPrompt for a run whose memory is
// memDB's, which differs from runtimeDB on an app's run for someone other
// than its owner (memory_scope.go rememberFor): the Working notes are that
// person's, and the owner's Cortex feed is left out. Everything else (skills,
// capability guidance) is the run's own.
//
// standing keeps the changing blocks as the conversation started with them
// (keepStanding); nil, for a run with no conversation to keep, builds them
// live.
func dispatchSystemPromptMem(ctx context.Context, target AgentRecord, subFacts []MemoryFact, availableBlock, customToolPrompt, sessID string, runtimeDB, memDB Database, user string, surface promptSurface, standing *standingContext) string {
	if memDB == nil {
		memDB = runtimeDB
	}
	forSomeoneElse := memDB != runtimeDB
	// The agent's own Working notes, unless this run is a scheduled fire that
	// carries the TASK's notes instead. Two always-in-prompt scratchpads with
	// no rule for choosing between them is how running state lands in the wrong
	// one; for the duration of a fire there is exactly one. See task_notes.go.
	agentNotes := agentOperatingNotes(memDB, target)
	if agentNotesSuppressed(ctx) {
		agentNotes = OperatingNotes{}
	}
	sysPrompt := prependAgentContextKept(gatedPersonaOn(target, target.OrchestratorPrompt, surface), target, subFacts, agentNotes, standing)
	sysPrompt += standing.block(standingAvailable, availableBlock)
	sysPrompt += customToolPrompt
	// Same per-agent capability guidance the web turn gets, so a capability
	// follows the AGENT to the channel/dispatch surface instead of silently
	// thinning out. Without this, an agent reached over a channel (e.g. an
	// iMessage bridge) ran on a materially thinner prompt than in web chat —
	// the "works in the web UI but not over a channel" drift.
	//
	// Not for an agent held to exactly its own tools, as on the web turn:
	// these describe the framework's tools (request_build, skills, Builder),
	// which its catalog does not carry.
	if !appAgentExactTools(target.ID) {
		sysPrompt = appendAgentCapabilityBlocks(sysPrompt, target, runtimeDB, user, turnShape{surface: surface})
	}
	// Last: it changes with every report that arrives, and everything after
	// it in the prompt was prefilled again each run.
	if target.Cortex && sessID != cortexSessionID(target.ID) && !forSomeoneElse {
		sysPrompt += standing.block(standingActivity, cortexContextBlock(runtimeDB, target.ID))
	}
	return sysPrompt
}

// appendAgentCapabilityBlocks appends the per-agent capability guidance that
// must follow an agent to ANY surface — the web runPlan turn AND the channel/
// dispatch turn — so behavior doesn't diverge by which code path built the
// prompt. This is THE single place these blocks live; both paths call it, so a
// new capability block added here reaches every surface at once (the tool
// catalog was unified this way via frameworkConversationalTools; this does the
// same for the prompt). Every block self-gates on agent config, so a worker or
// plain chat agent that lacks a capability gets nothing extra. Message-dependent
// content (triggered-skill instructions, per-turn trigger hints) is deliberately
// NOT here — it rides the user message for prompt-cache stability.
// turnShape is what a turn's prompt is assembled for: whether it gets the web
// chat's own guidance (How to decide, clarifying questions, plan_set, working
// honestly), who reads its reply, and which tools it has, where that is known
// before its catalog is (a machine step's narrowing; nil is every tool).
type turnShape struct {
	chat    bool
	surface promptSurface
	offers  func(name string) bool
}

func (s turnShape) has(name string) bool { return s.offers == nil || s.offers(name) }

func appendAgentCapabilityBlocks(sys string, agent AgentRecord, udb Database, user string, shape turnShape) string {
	hasPlanSet, surface := shape.chat, shape.surface
	// Framework orchestration blocks lifted out of individual seed personas
	// (see framework_prompts.go) so every capable agent inherits them, not
	// just whichever seed happened to hand-author the prose. Gated by
	// capability; splices in ahead of the agent's own plan-guidance addendum.
	// Passes the prompt-so-far so a block a cloned persona already carries
	// isn't injected twice.
	// Worded for the surface: the blocks were written for a person watching
	// the web chat (prompt_surface.go).
	sys += forSurface(frameworkPromptBlocks(sys, agent, hasPlanSet), surface)
	if g := strings.TrimSpace(agent.PlanGuidance); g != "" {
		sys += "\n\n## Plan guidance\n" + g
	}
	sys += availableSkillsBlock(agent, udb, user)
	// "Search your knowledge first" is for a turn that has both to choose
	// between; a machine step that left either out does not.
	if shape.has("knowledge_search") && shape.has("web_search") {
		sys += searchOrderGuidanceBlock(agent, agentRecordHasRetrievableContent(agent))
	}
	// Plan-first + pre-mortem discipline. On for an explicit PreMortem opt-in AND
	// by default for any Cortex agent: a persistent channel/home-thread presence
	// IS an orchestrator that accomplishes goals over a channel, which is exactly
	// the case this discipline is for (the Pebble/iMessage case). The block self-
	// scopes to GOALS, so a Cortex agent still handles casual chat directly — the
	// default costs nothing on ordinary messages.
	if agent.PreMortem || agent.Cortex {
		// await_result only mounts for Fleet agents; plan_set only exists on
		// the web runPlan surface (the caller knows which surface it is).
		sys += "\n\n" + preMortemPlanningBlock(hasPlanSet, agent.Fleet, surface)
	}
	// The guidance blocks appended above (search-order guidance, plan/pre-mortem,
	// skills) also hardcode legacy tool names in prose. Re-run the mode-aware
	// rewrite over the full assembled prompt so those are covered too on the
	// interactive surfaces. Idempotent with the prependAgentContext pass — the
	// unified replacements carry no legacy token, so a second run changes nothing.
	return rewriteMemoryToolNames(sys)
}

// resolveDispatchThink decides whether a dispatched agent thinks, the SAME way
// the chat surface does — so an agent reached via a channel, an external
// dispatch, or an inline agents(run) runs with the same default as if invoked
// directly from Agency. Base = the orchestrator route default; the target's
// explicit Think="on"/"off" wins; empty Think falls through to the route default
// rather than a dispatch-only override. Single source of truth: this was
// copy-pasted at three dispatch sites.
func resolveDispatchThink(target AgentRecord) bool {
	think := true
	if p := RouteThink("app.orchestrate.orchestrator"); p != nil {
		think = *p
	}
	switch target.thinkMode() {
	case "on":
		think = true
	case "off":
		think = false
	}
	return think
}

// thinkMode is the agent's effective think override: "on", "off" or "" (the
// route decides). A set Effort takes precedence over the legacy Think field,
// because a level already says whether to reason: "off" means no, any other
// level means yes. Without this an agent at effort "high" whose Think was left
// "off" would never reason, since a call with thinking off ignores effort.
func (a AgentRecord) thinkMode() string {
	switch e := effort.Norm(a.Effort); {
	case e == effort.Off:
		return "off"
	case effort.Thinks(e):
		return "on"
	}
	return a.Think
}
