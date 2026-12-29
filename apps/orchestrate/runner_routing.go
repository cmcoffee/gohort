package orchestrate

import (
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/tools/temptool"
)

// --- LLM rounds -------------------------------------------------------------

// shouldUseLeadModel reports whether this agent's main reasoning should
// escalate to the lead model this turn. Honors the per-agent opt-in, but
// the privacy gate wins (gate 2): a ForcePrivate agent or a Private-toggled
// turn keeps reasoning on the local worker so the conversation never leaves
// for the remote lead model. Gate 1 (no lead configured) and gate 3 (admin
// route ceiling) are enforced downstream by LeadChat / the route stage.
//
// Gate 2 is conditional on the lead actually being remote. When the operator
// has declared every model private, escalating keeps the conversation on
// hardware they control, and holding a private turn to the weaker model buys
// nothing — see core/llm_privacy.go.
func (t *chatTurn) shouldUseLeadModel() bool {
	if !t.agent.LeadModel {
		return false
	}
	return t.leadPermitted()
}

// leadPermitted answers the PRIVACY half of the tier question on its own: may
// this turn reach the lead at all, whatever anybody prefers.
//
// Split out because a machine phase that pins "lead" overrules the agent's own
// preference — and must not overrule this. A preference is a routing choice; the
// pin exists because the lead may be a third party, and "the phase said so" is
// exactly the kind of thing that would otherwise become the exception to it.
func (t *chatTurn) leadPermitted() bool {
	if AllLLMsPrivate() {
		return true
	}
	// The SPEC as well as the record. An app agent's per-user shadow can be
	// older than the flag — the same drift that let a stale shadow carry
	// Hidden=false — and here the consequence is an investigator holding SSH
	// credentials talking to a hosted model.
	if agentForcesPrivate(t.agent) {
		return false
	}
	return !t.privateMode
}

// turnRouting resolves this turn's tier ONCE, folding in the machine phase's
// pin, and returns both the per-run pin the agent loop takes and the route key
// that carries the stage's thinking preference.
//
// One answer with two consumers, because they used to be computed
// independently: the route key from the agent's own "Use Lead model" toggle,
// the pin from the phase. A phase naming "lead" therefore moved the pin and
// left the key behind — and the key is what RouteThink reads AND what the
// streaming path resolves the tier from, so a phase asking for the lead got
// neither the model nor its reasoning. Every interactive turn streams, so the
// phase's Model field did nothing at all on the path that matters.
func (t *chatTurn) turnRouting() (pin LLMTier, routeKey string) {
	lead := t.shouldUseLeadModel()
	switch t.machine.Tier() {
	case LEAD:
		// The most specific ROUTING setting in the chain, so it beats the
		// agent's toggle — but it is still a preference, and leadPermitted is
		// not. A pin that cannot be honored resolves DOWN rather than being
		// dropped, so the loop and the route key never disagree.
		lead = t.leadPermitted()
		pin = WORKER
		if lead {
			pin = LEAD
		}
		if !lead {
			// Said out loud, in the place the reader is already looking. A step
			// configured for the lead that runs on the worker is indistinguishable
			// from a step that ignored its configuration, and this is the
			// difference between "gohort is broken" and "turn private mode off".
			t.turnDiag("machine-tier-denied", "Step "+t.machine.Name()+" asks for the lead model, but this turn may not reach it (private mode, or this agent forces private). It ran on the worker.")
			Log("[orchestrate.routing] agent=%s step=%q pinned LEAD but privacy holds this turn on the worker (private=%v force=%v)",
				t.agent.ID, t.machine.Name(), t.privateMode, t.agent.ForcePrivate)
		}
	case WORKER:
		lead, pin = false, WORKER
	}
	return pin, orchestratorRouteKey(t.agent.ID, lead)
}

// dispatchListNamesARunnable reports whether this agent's dispatch list names a
// non-agent target that still exists — a pipeline or a machine.
//
// It exists to stop the deleted-target self-heal from firing on a list that is
// perfectly healthy. That heal reads "no listed AGENT still exists" as "this
// allowlist is stale, fall back to Allow all" — which was right while the list
// could only hold agents, and became a privilege escalation the moment it could
// hold anything else: an owner who allowed exactly one pipeline and no agents
// would have been granted the entire fleet.
//
// Machines joined the list the moment they became dispatch targets, and this is
// the function that had to be told. It is the second time the same lesson has
// been paid for: whenever a shared identifier list gains a new kind of member,
// re-check every place that reasons about the list being "empty" or "stale".
func (t *chatTurn) dispatchListNamesARunnable() bool {
	return dispatchListNamesARunnable(t.agent.AllowedDispatchTargets, t.udb, t.user)
}

// dispatchListNamesARunnable reports whether a dispatch list names one of the
// user's pipelines or machines.
func dispatchListNamesARunnable(list []string, udb Database, user string) bool {
	if len(list) == 0 {
		return false
	}
	for _, d := range ListPipelineDefs(udb, user) {
		if dispatchListNames(list, d.ID, d.Name) {
			return true
		}
	}
	for _, d := range ListMachineDefs(udb, user) {
		if dispatchListNames(list, d.ID, d.Name) {
			return true
		}
	}
	return false
}

// frameworkConversationalTools is the single source of truth for the always-on
// framework toolset every CONVERSATIONAL turn gets — IDENTICAL on the web
// (runPlan) and the channel/dispatch (buildDispatchTurnExtras) surfaces. Built
// once here so the two catalogs can't drift: the recurring "works in the web UI
// but not over a channel" class of bug (send_status, stay_silent, graph memory,
// fetch_knowledge_doc, ...) all came from these being hand-maintained in two
// places. Genuinely path-specific tools stay in their callers: compact_context
// (web closure var), the Builder authoring set, the agents-grouped tool's
// per-path gating, recurring, Fleet, and attached pipelines (the web wraps those
// for its activity pane). Session-bound where the handler needs it: find_tools
// searches the session catalog, send_status reaches the StatusCallback,
// stay_silent sets Silenced.
// corpusToolDefs is this turn's reach into the agent's own corpus, in whichever
// memory mode is live: the knowledge pair normally, the unified surface when
// that flag is on and the agent has a layer to reach.
//
// Extracted because a SECOND caller needed it and the gate had been written
// inline. A transient machine step builds its own pool (machineCatalog) out of
// resolveWorkerTools plus the agent's attachments, and framework tools are
// appended by the conversational catalog and by nothing else — so a step never
// had knowledge_search at all, whatever its tool list said, and clearing that
// list could not give it one.
//
// That is the same omission the comment above buildAttachedSourceToolDefs
// describes for attached sources, hit again with a different set of tools: "the
// step that goes and looks is the whole reason a step names tools at all, and
// the things it looks IN are attachments." A corpus is one of the things it
// looks in.
//
// Nil when the agent has nothing retrievable — the gate the conversational
// catalog already applied, and for its stated reason: a knowledge tool over an
// empty corpus invites doc_ids the handler must then refuse.
func (t *chatTurn) corpusToolDefs() []AgentToolDef {
	// recall fronts knowledge search, and recall(id="doc:...") is the drill-down.
	if t.hasAnyMemoryLayer() {
		return t.unifiedMemoryTools()
	}
	// The predicate above INFERS from configuration what a search can answer
	// outright, and the recall nudge has usually already run that search this
	// turn. When it came back with documents, that is proof and it outranks the
	// inference.
	//
	// Withholding over the disagreement is the worse of the two readings,
	// because the same turn is about to show the model those documents:
	// renderRecallHints prints their titles and names the way to read them. A
	// door is advertised and the handle removed, and the agent reports,
	// accurately and repeatedly, that the tool is not in its tool set.
	//
	// This lived only in the legacy branch. The collapsed surface never had it,
	// so removing the legacy surface would have made a fixed bug permanent
	// instead of retiring it.
	if n := t.knowledgeHitsThisTurn(); n > 0 {
		Log("[orchestrate.orch] agent=%s memory tools minted over a negative config check: the recall search found %d curated hit(s) this turn", t.agent.ID, n)
		t.turnDiag("corpus-config-disagrees", fmt.Sprintf(
			"This agent's configuration says it has no knowledge corpus, but the recall search found %d document(s) in one this turn, so the memory tools were provided anyway. Until the collection is attached to the agent itself (or marked deployment-scope), the tools appear only on turns whose question happens to match something, which reads from inside the turn as a tool that comes and goes.", n))
		return t.unifiedMemoryTools()
	}
	t.noteToolWithheld("remember, recall and forget", corpusWithheldWhy)
	return nil
}

// corpusWithheldWhy names every input agentHasRetrievableContent consults. All
// of them are false whenever it returns false, so this is the whole reason
// rather than a summary of one.
const corpusWithheldWhy = "the agent has no attached collections, uploaded-file ingestion is off, no skill active this turn carries a collection, and no deployment-scope collection exists"

// noteToolWithheld is the breadcrumb a self-gating framework tool leaves when it
// decides not to appear.
//
// The framework logs what a catalog CONTAINS and never why something is absent,
// so every diagnosis of "the model says it lacks X" starts by trying to prove a
// negative from a positive list. The narrowing path solved this already:
// narrowCatalog reports what it dropped, what a phase named that the catalog
// lacks, and when an allow-list missed entirely. The minting path reported
// nothing at all, and one silent `return nil` here cost days of a live support
// agent answering from recollection while three plausible causes were ruled out
// one at a time.
//
// Log rather than turnDiag: most agents have no corpus and never wanted one, so
// a per-turn entry in the trail a person reads would be noise. The trail is
// reserved for the disagreement above, which is always worth acting on.
func (t *chatTurn) noteToolWithheld(tools, reason string) {
	if t == nil {
		return
	}
	Log("[orchestrate.orch] agent=%s withheld %s: %s", t.agent.ID, tools, reason)
}

func (t *chatTurn) frameworkConversationalTools(sess *ToolSession) []AgentToolDef {
	out := []AgentToolDef{t.introspectToolDef()} // self-awareness — always
	// Knowledge — only when the agent has a corpus, else it hallucinates
	// doc_ids the handler must refuse. Skipped under the unified surface:
	// recall fronts knowledge search, and recall(id="doc:...") the drill-down.
	out = append(out, t.corpusToolDefs()...)
	// read_output / release_output are round-shape plumbing, not reach: every
	// capped reply names read_output in its trailer, so an agent without it is
	// shown the way to the rest of a result and finds no such tool — the exact
	// shape that produces improvisation instead of a second call. release_output
	// is its other half, and costs nothing to carry.
	// Telling the owner something out of band, which every agent can do.
	// Framework rather than Operator: anything that runs can have something
	// worth saying, and the agents that need it most are the scheduled and
	// standing ones, which have no live conversation to speak into. Safe to
	// hand out because forwarding is opt-in, so by default it writes a
	// notification and nothing leaves the machine.
	out = append(out, notifyOwnerToolDef(sess, t.user, t.agent.ID, t.agent.ID))
	// Posting to and clearing a bulletin board, for an agent the owner
	// allowed to post to one (bulletins.go). Absent otherwise: a tool with
	// nowhere to post is one the model would try anyway.
	if def, ok := t.bulletinBoardToolDef(); ok {
		out = append(out, def)
	}
	// Publishing to the owner's publishing targets, for an agent switched on
	// for at least one (publish_tool.go).
	if def, ok := t.publishToolDef(); ok {
		out = append(out, def)
	}
	// Handing work to one of the owner's apps, for an agent the owner ticked
	// an app for, on the owner's own turns (ask_app, app_agents.go).
	if def, ok := t.askAppToolDef(); ok {
		out = append(out, def)
	}
	// Keeping a script it wrote in the CodeWriter library of the person on
	// the turn (save_to_codewriter, codewriter_tool.go).
	if def, ok := t.saveToCodeWriterToolDef(); ok {
		out = append(out, def)
	}
	// Asking the person whose agent this is for something only they can grant.
	// Only on somebody ELSE's: on your own there is nobody to ask, and a tool
	// offering to write to yourself is one the model will eventually use.
	if t.ownerUser != "" && t.ownerUser != t.user {
		out = append(out, askOwnerToolDef(sess, t.user, t.ownerUser, t.agent.ID, chFirst(t.agent.Name, t.agent.ID)))
	}
	// Suggesting a rule of its own for the owner to add (propose_rule.go).
	// Every agent may: the owner decides each one, so nothing is gained by
	// withholding the question.
	out = append(out, t.proposeRuleToolDef())
	// Keeping approval cards for later instead of waiting on each, by the
	// agent's choice, on a turn that can keep one (approval_resume.go).
	if def, ok := t.queueApprovalsToolDef(); ok {
		out = append(out, def)
	}
	// Writing a finding down as it works, so the finding outlives the result
	// it came from once compaction trims that result (noteToolDef).
	out = append(out, t.noteToolDef())
	// Keeping the exact lines a finding rests on, checked against where they
	// came from (evidenceToolDef).
	out = append(out, t.evidenceToolDef())
	for _, n := range []string{"find_tools", "gohort_help", "send_status", "stay_silent", "keep_going", "read_output", "release_output"} {
		if ct, ok := LookupChatTool(n); ok {
			out = append(out, ChatToolToAgentToolDefWithSession(ct, sess))
		}
	}
	if t.hasMachineExit() {
		out = append(out, t.changePhaseToolDef()) // way out of a resident phase (machine.go)
	}
	// The appeal channel belongs here, not in the web caller. Guardrails are
	// enforced on the dispatch path too (subTurn.guardrailEnforcer), and a
	// contestable block there appends "you may say so ONCE by calling
	// guardrail_appeal" — so a dispatched agent was invited to call a tool its
	// catalog did not contain, which is an invitation to improvise instead of
	// report. Same gate the web turn used, so no agent gains a schema it could
	// never use; the def also self-gates at call time, refusing unless a block
	// is actually pending.
	if agentHasContestableRule(t.agent) {
		out = append(out, t.guardrailAppealToolDef())
	}
	out = append(out, t.loadToolToolDef(sess)) // gateway for the agent's lazy custom tools
	out = append(out, t.skillToolDefs()...)    // read_skill / skill_knowledge_*; nil when skills off
	// remember / recall / forget came in with corpusToolDefs above, which
	// returns them for any agent with a memory layer. They were appended here a
	// second time on the same condition, so every such agent's catalog carried
	// each of them twice. The GRAPH tools are not part of the collapse (a
	// relationship between named entities is a different question from a
	// passage about a topic), so they stay their own trio, gated by explicitOff.
	if !t.explicitOff() {
		out = append(out, t.linkEntitiesToolDef(), t.recallAboutToolDef(), t.forgetGraphToolDef())
	}
	// The agent's own tracked entries (tracked.go): not on a fire, which
	// carries its task's beside its notes.
	out = append(out, t.trackToolForTurn()...)
	// Working notes (rewritable running-state block) — its own opt-in layer,
	// independent of the Explicit/Reference memory toggles.
	if t.agent.EnableNotes {
		out = append(out, t.updateNotesToolDef())
	}
	// Not on a run that remembers for someone else (memName): the feed is the
	// owner's, and an app's run for another person neither writes nor reads it.
	if t.memUser == "" {
		for _, d := range cortexDeliverableTools(t.udb, t.agent.ID, t.datedText) { // file_deliverable + note_to_cortex; nil for non-cortex
			if d.Tool.Name == "note_to_cortex" {
				d.Handler = t.cleanRoomRefuses("not noted", "a note to your home thread is read in later conversations", d.Handler)
			}
			out = append(out, d)
		}
	}
	// (send_to_builder removed — agents reach Builder by DIRECT dispatch
	// (agents action="run", agent="builder") and iterate with it in-thread, rather
	// than handing the user a one-click link into a separate Builder session.)
	return out
}

// dispatchExtraTools assembles the framework + custom-tool catalog every
// SUB-AGENT surface shares: the channel/dispatch path (RunAgentSync /
// RunAgentSyncContinuingRich) and the inline agents(action="run") path. It
// operates on an ALREADY-BUILT subTurn (receiver t) so each caller keeps its own
// subTurn wiring — dispatchChain, network, topic — that this shared assembly must
// not clobber. Returns the framework conversational tools (+ the agents grouped
// tool, attached pipelines, and direct custom tools) plus the custom-tool prompt
// section the caller appends to the system prompt. The caller MUST also wire
// ToolFallbackResolver = t.lazyToolFallback and DynamicTools =
// t.dynamicNewTempTools(sess) on the agent loop, and supplies poolUser/poolDB =
// the AGENT OWNER (so a synthetic channel runtime user still draws the owner's
// custom-tool pool). channel-chat tools and parent-tool inheritance stay in the
// callers — their gating differs per surface.
func (t *chatTurn) dispatchExtraTools(sess *ToolSession, poolUser string, poolDB Database) (extraTools []AgentToolDef, customToolPrompt string) {
	extraTools = append(extraTools, t.frameworkConversationalTools(sess)...)
	// agents grouped tool — sub-agents (OwnedBy set) are LEAVES (no dispatch
	// surface → no depth cascades); top-level targets get the full surface.
	// Builder's run reaches only what it is building (builder_run_scope.go).
	if t.agent.OwnedBy == "" && t.agentsToolWanted() {
		t.dispatchSess = sess
		extraTools = append(extraTools, t.agentsGroupedToolDef(true))
	}
	extraTools = append(extraTools, t.buildAttachedPipelineToolDefs()...)
	// A curator keeps its collection however it is run: delegated to, on a
	// schedule, from a channel. This catalog left them out, so a curator its
	// parent sent to tidy the collection arrived unable to.
	extraTools = append(extraTools, t.collectionKeepingTools(sess)...)
	// App-contributed tools for this agent (core/agent_tool_providers.go). The
	// pool USER is the agent's owner, not the acting runtime identity, for the
	// same reason the custom-tool pool below uses it: a channel run acts as a
	// synthetic per-chat user, and asking an app about that identity would find
	// nothing bound to it.
	extraTools = append(extraTools, AgentProvidedTools(sess, poolUser, t.agent.ID)...)
	// Custom (temp) tools — hydrate the session from the owner's pool + the
	// agent-scoped kit, then split direct/lazy. Without the hydrate the session
	// is empty (the ts3_client_status-over-a-channel bug).
	t.privateMode = agentForcesPrivate(t.agent)
	t.loadAgentTempTools(sess, poolUser, poolDB)
	direct, ctp := t.setupCustomTools(sess)
	extraTools = append(extraTools, direct...)
	// A dispatched agent is bound by its own rules exactly as it is on its own
	// chat surface, so its catalog loses the same tools here.
	return t.applyGuardrailToolWithholding(extraTools), ctp
}

// setupCustomTools resolves the agent's custom (temp) tools the SAME way on the
// web (runPlan) and channel/dispatch surfaces — the third catalog beside the
// framework set. Zero-arg customs (and the agent's own deliberately-attached
// kit) come back as DIRECTLY callable tools; has-args customs are presented as a
// name+desc prompt section (returned) and loaded on demand via load_tool, with
// the turn's lazy-tool maps populated so load_tool + lazyToolFallback resolve
// them. Callers must: append the direct tools to the catalog, append the prompt
// section to the system prompt, and wire ToolFallbackResolver = lazyToolFallback
// + DynamicTools = dynamicNewTempTools(sess) on the agent loop. Without this on
// the dispatch path, a channel agent simply never sees its own custom tools
// (e.g. ts3_client_status works in the web chat but is absent over a channel).
func (t *chatTurn) setupCustomTools(sess *ToolSession) (direct []AgentToolDef, lazyPromptSection string) {
	allCustomTools := temptool.BuildAgentToolDefs(sess)
	// Credential scope enforcement: drop any tool whose backing credential this
	// agent may not use. credentialDenySet resolves the effective deny set — tier 1
	// (a credential's AllowedUsers vs the session user) ∪ tier 2 (the agent's own
	// DisabledCredentials opt-outs). The backing TempTool carries .Credential;
	// api/toolbox tools have one, shell tools don't (empty → never denied).
	if deny := credentialDenyFor(t.agent, sess); len(deny) > 0 {
		kept := allCustomTools[:0]
		var dropped []string
		for _, td := range allCustomTools {
			if lt := sess.LookupTempTool(td.Tool.Name); lt != nil && deny[lt.Credential] {
				dropped = append(dropped, td.Tool.Name)
				continue
			}
			kept = append(kept, td)
		}
		allCustomTools = kept
		if len(dropped) > 0 {
			Log("[orchestrate.scope] agent=%s credential-denied, dropped %d tool(s): %v", t.agent.ID, len(dropped), dropped)
		}
	}
	t.wrapToolsForActivity(sess, allCustomTools, t.agent)
	t.staticTempToolNames = map[string]bool{}
	t.lazyCustomToolNames = map[string]bool{}
	t.loadedCustomTools = map[string]bool{}
	t.lazyCustomToolDefs = map[string]AgentToolDef{}
	// agentOwnTools is populated by loadAgentTempTools on EVERY surface (web,
	// channel, dispatch, scheduled) — the agent's scoped kit rides the direct
	// catalog everywhere. Only shared-pool has-args tools take the lazy path.
	agentKit := t.agentOwnTools
	// Auto-elevation (visibility only, never access): a lazy shared tool the
	// turn's intent literally names (Tier 1) or that this agent load_tool's
	// every run (Tier 2) joins the direct catalog for this turn — the
	// fetch_url-over-moltbook class dies here instead of relying on the
	// owner noticing and scoping.
	elevated := t.elevatedToolSet(sess, allCustomTools, agentKit)
	var lazyCustomTools []AgentToolDef
	var trialDemoted int
	for _, td := range allCustomTools {
		// The agent-kit bypass exists so an agent's CURATED kit is callable
		// without a load_tool round-trip — worth the schema's prompt cost
		// because someone chose to put it there. A Trial tool is the opposite:
		// it landed on this agent because an authoring turn had to put it
		// somewhere, and nobody has vouched for it yet. Letting those through
		// the bypass means an authoring agent's prompt grows by a full JSON
		// schema for every tool it has ever drafted — the whole reason the
		// lazy split exists. Trial tools take the lazy path until confirmed.
		kit := agentKit[td.Tool.Name]
		if kit && isTrialTool(sess, td.Tool.Name) {
			kit = false
			trialDemoted++
		}
		if reason := elevated[td.Tool.Name]; reason != "" && !kit {
			Log("[orchestrate.elevate] agent=%s: %q elevated to the direct catalog (%s)", t.agent.ID, td.Tool.Name, reason)
		}
		if len(td.Tool.Parameters) == 0 || kit || elevated[td.Tool.Name] != "" {
			direct = append(direct, td)
			t.staticTempToolNames[td.Tool.Name] = true
		} else {
			lazyCustomTools = append(lazyCustomTools, td)
			t.lazyCustomToolNames[td.Tool.Name] = true
			t.lazyCustomToolDefs[td.Tool.Name] = td
		}
	}
	if trialDemoted > 0 {
		// Not silent: a tool moving out of the always-loaded catalog changes
		// how the LLM must reach it (load_tool first), so leave a trail.
		Log("[orchestrate.tools] agent=%s: %d unconfirmed (trial) tool(s) kept out of the inline catalog, reachable via load_tool; Confirm them in Extensions › Tools to pin their schemas", t.agent.ID, trialDemoted)
	}
	// Tools on one API, or one job, list as one line; load_tool takes the
	// group's name. Presentation only: see tool_groups.go.
	t.lazyToolGroups = t.toolGroupsFor(sess, lazyCustomTools)
	lazyPromptSection = lazyToolSectionWith(lazyCustomTools, t.lazyToolGroups)

	return direct, lazyPromptSection
}

// lazyToolSectionFor renders the held-back-tools section of the prompt.
// Extracted so its wording can be asserted on: the difference between an agent
// using its own tools and reaching for fetch_url instead lives in this text,
// and nothing else would catch it changing.
func lazyToolSectionFor(lazyCustomTools []AgentToolDef) string {
	return lazyToolSectionWith(lazyCustomTools, nil)
}

// lazyToolSectionWith is lazyToolSectionFor with groups collapsed: each group
// is one line where its first member would have been, its members skipped.
func lazyToolSectionWith(lazyCustomTools []AgentToolDef, groups map[string]toolGroup) string {
	if len(lazyCustomTools) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n## Your custom tools (load before use)\n")
	// These lose an unfair fight without this paragraph. A tool listed here
	// is a BULLET; a generic tool like fetch_url or web_search is a real
	// entry in the tool-calling API with a full schema, one call away. A
	// model comparing "purpose-built, but load it first" against "generic,
	// callable right now" takes the generic one nearly every time — and
	// nothing in the old wording said the first was preferable, only that
	// it was possible.
	//
	// Reported live: an agent built to talk to a social network reached for
	// fetch_url on every turn while its own posting tools sat in this list.
	// It was not ignoring instructions; it was never told these were the
	// right tools, only that they existed.
	b.WriteString("These are tools built for THIS agent's job. Their full definitions aren't loaded yet, so call `load_tool(names=[\"<name>\", ...])` first: pass ALL the ones you'll need in that one call; it returns their parameters and makes them callable. Then call them normally.\n\n")
	b.WriteString("**Prefer these over a generic tool.** If one of them covers what the user asked for, load it and use it: do NOT reach for `fetch_url`, `browse_page`, `web_search` or your own knowledge to do the same job by hand. A purpose-built tool here knows the service's endpoints, auth and shapes; doing it generically re-derives all of that and usually gets it wrong. The extra `load_tool` call is cheap and expected.\n\n")
	member := map[string]string{}
	for name, g := range groups {
		for _, m := range g.Members {
			member[m] = name
		}
	}
	if len(groups) > 0 {
		b.WriteString("Tools on the same API or for the same job are listed together on one line. Load the whole group with its `group:` name, or single tools by their own names.\n\n")
	}
	// Same short lead as the deferred-authoring index (deferredIndexLine): the
	// line only has to say what the tool is FOR, which is what wins it the
	// comparison above; its full description comes back with the schema.
	written := map[string]bool{}
	for _, td := range lazyCustomTools {
		if g, ok := member[td.Tool.Name]; ok {
			if !written[g] {
				written[g] = true
				b.WriteString(groupIndexLine(groups[g]))
			}
			continue
		}
		b.WriteString(deferredIndexLine(td))
	}
	return b.String()
}

// isTrialTool reports whether the session's live record for name is an
// unconfirmed (Trial) tool — authored on some turn and attached to an agent
// because it needed a durable home, not because anyone chose to keep it.
// Absent record → false: the caller's fallback is the existing behavior.
func isTrialTool(sess *ToolSession, name string) bool {
	if sess == nil {
		return false
	}
	if lt := sess.LookupTempTool(name); lt != nil {
		return lt.Trial
	}
	return false
}
