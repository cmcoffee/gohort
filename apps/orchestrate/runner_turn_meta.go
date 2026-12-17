package orchestrate

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/replyguard"
	"github.com/cmcoffee/gohort/core/textutil"
)

// lastUserContent returns the .Content of the last user-role message
// in the LLM history, or "" when there isn't one. Used by the
// pre-plan knowledge search to query against the current user
// message before kicking off the orchestrator.
func lastUserContent(msgs []Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return msgs[i].Content
		}
	}
	return ""
}

// priorAssistantContext returns a continuity block for the worker —
// the user's immediately preceding turn (their question + the
// orchestrator's reply) so follow-ups like "tell me more" land with
// the right referent. Empty when this is the first turn or the
// session pointer isn't available.
//
// We pull from t.session.Messages (the in-memory mutable session
// the runner has been writing to), filter out the CURRENT user
// message (already the last entry), and surface the prior user +
// assistant exchange. Older history isn't included — the worker is
// step-focused, not conversation-aware; the orchestrator and the
// synthesis round handle deep history.
func (t *chatTurn) priorAssistantContext() string {
	if t == nil || t.session == nil {
		return ""
	}
	msgs := t.session.Messages
	// Last entry is the user's current message (handleSend appended
	// it). Look at what comes before that.
	if n := len(msgs); n > 0 && msgs[n-1].Role == "user" {
		msgs = msgs[:n-1]
	}
	if len(msgs) == 0 {
		return ""
	}
	var lastUser, lastAssistant string
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" && lastAssistant == "" {
			lastAssistant = strings.TrimSpace(msgs[i].Content)
			continue
		}
		if msgs[i].Role == "user" && lastUser == "" {
			lastUser = strings.TrimSpace(msgs[i].Content)
		}
		if lastUser != "" && lastAssistant != "" {
			break
		}
	}
	if lastAssistant == "" && lastUser == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Prior turn in this conversation\n")
	b.WriteString("Use this to resolve references like \"it\", \"that\", \"the X you mentioned\" in the user's new message.\n\n")
	if lastUser != "" {
		b.WriteString("**User previously asked:** ")
		b.WriteString(snippetOneLine(lastUser, 600))
		b.WriteString("\n\n")
	}
	if lastAssistant != "" {
		b.WriteString("**You replied:** ")
		b.WriteString(snippetOneLine(lastAssistant, 800))
		b.WriteString("\n\n")
	}
	return b.String()
}

// retitleIfDue fires a background goroutine that asks the worker LLM for a
// short, descriptive title and patches it onto the session, when the turn
// that just ended is one that names it (titleDue): the first real exchange,
// then once more from the first three. No-op when no title is due or there's
// no LLM. Failures stay local — title generation is an optimization, not part
// of the reply contract.
//
// The goroutine takes its own context (background + timeout) since
// the parent request returns as soon as the reply is delivered;
// keeping the title work on the request's ctx would cancel it the
// moment handleSend returns.
func (t *chatTurn) retitleIfDue() {
	if t == nil || t.app == nil || t.app.LLM == nil || t.session == nil || !titleDue(*t.session) {
		return
	}
	// A web conversation is NOT recorded in the cortex. It used to be, by its
	// title, on every new session, and the owner read the cortex as a copy of
	// the session list. The cortex is for what ARRIVES: channel messages,
	// scheduled runs, wakes. A conversation reaches it only when the agent
	// judges something worth keeping and says so with note_to_cortex.
	retitleSession(t.app.LLM, t.udb, t.agent.ID, t.session.ID)
}

// retitleSession writes a session's title in the background, from its stored
// exchanges. The caller decides it is due (titleDue); a title the person set
// in the meantime is left alone.
func retitleSession(llm LLM, udb Database, agentID, sessID string) {
	if llm == nil || udb == nil {
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				Log("[orchestrate.title] panicked for session=%s: %v", sessID, r)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// Re-load so the goroutine sees the persisted messages
		// (the parent already saved the assistant reply before
		// firing this).
		s, ok := loadChatSession(udb, agentID, sessID)
		if !ok {
			return
		}
		title := generateSessionTitle(ctx, llm, s)
		if title == "" {
			return
		}
		// The model call takes seconds, and a turn or a rename can land in
		// them: patch the title onto the stored copy as it is now, under the
		// lock appends take, rather than save the copy read before the call.
		renamed := false
		withSessionAppend(agentID, sessID, func() {
			latest, ok := loadChatSession(udb, agentID, sessID)
			if !ok || latest.Title != latest.AutoTitle || latest.Title == title {
				return
			}
			renamed = true
			latest.Title, latest.AutoTitle = title, title
			_, _ = saveChatSession(udb, latest)
		})
		if renamed {
			Log("[orchestrate.title] session=%s renamed: %q", sessID, title)
		}
	}()
}

// emitStats pushes a per-message stats payload (tk/s, input/output/
// thinking tokens, elapsed) into the conversation pane so the user can
// see throughput per assistant turn. Mirrors the chat app's
// "12.3 tk/s - 1450 in - 230 out - 187 think - 18.7s" footer.
//
// Nil-safe: tool-only LLM rounds (no content output) get an empty
// payload and the framework skips rendering.
func (t *chatTurn) emitStats(msgID string, resp *Response, start time.Time) {
	if msgID == "" {
		return
	}
	elapsedMs := time.Since(start).Milliseconds()
	payload := map[string]any{
		"kind":       "stats",
		"id":         msgID,
		"elapsed_ms": elapsedMs,
	}
	usage := &ChatMessageUsage{ElapsedMs: elapsedMs}
	if ms := t.thinkTotalMS(); ms > 0 {
		payload["think_ms"] = ms
		usage.ThinkMs = ms
	}
	if resp != nil {
		// Time the run gave way to someone else using the model: its own
		// figure, so a held reply reads as held rather than slow.
		if resp.LaneWait > 0 {
			payload["wait_ms"] = resp.LaneWait.Milliseconds()
			usage.WaitMs = resp.LaneWait.Milliseconds()
		}
		// The prompt is the SUM. A provider reports input_tokens as the
		// uncached remainder only, so on a conversation whose system prompt and
		// history are a cache hit it is near zero — the turn looks free while
		// costing whatever a large prompt costs.
		promptTokens := resp.InputTokens + resp.CacheReadTokens + resp.CacheWriteTokens
		payload["input_tokens"] = promptTokens
		payload["cache_read_tokens"] = resp.CacheReadTokens
		payload["cache_write_tokens"] = resp.CacheWriteTokens
		// Output and thinking are the WHOLE turn's. A turn that thinks, calls
		// a tool and thinks again made several calls, and the footer used to
		// show only the last one's, so a turn that reasoned for minutes before
		// its tools read as a few hundred tokens of thought. The prompt stays
		// the last call's: it is the context the reply was written from.
		output, reasoning := resp.OutputTokens, resp.ReasoningTokens
		if o, r, ok := t.thinkTokens(); ok {
			output, reasoning = o, r
		}
		payload["output_tokens"] = output
		payload["reasoning_tokens"] = reasoning
		usage.InputTokens = promptTokens
		usage.Model = resp.Model
		usage.CacheReadTokens = resp.CacheReadTokens
		usage.CacheWriteTokens = resp.CacheWriteTokens
		usage.OutputTokens = output
		usage.ReasoningTokens = reasoning
		// Decode speed of the final call: llama.cpp's own figure, or
		// the stream timed from its first token to its last. Never
		// output over the turn's elapsed time, which counts prefill,
		// every earlier round and the tools' run time, and read as a
		// fraction of the real speed. No figure beats that one.
		if resp.PredictedPerSecond > 0 {
			payload["tokens_per_sec"] = resp.PredictedPerSecond
			usage.TokensPerSec = resp.PredictedPerSecond
		}
		if resp.PromptPerSecond > 0 {
			payload["prompt_per_sec"] = resp.PromptPerSecond
			usage.PromptPerSec = resp.PromptPerSecond
		}
	}
	t.sse.Send(payload)
	t.lastUsageMu.Lock()
	t.lastUsage = usage
	t.lastUsageMu.Unlock()
}

// drainLastUsage returns the most-recent emitStats usage and clears
// the slot. Called from handleSend right before persisting an
// assistant ChatMessage so the saved record carries the stats footer.
// Returns nil when no stats event has fired (tool-only round, error
// before any LLM call) — callers omit Usage in that case.
func (t *chatTurn) drainLastUsage() *ChatMessageUsage {
	t.lastUsageMu.Lock()
	u := t.lastUsage
	t.lastUsage = nil
	t.lastUsageMu.Unlock()
	return u
}

// leadInMaxLen is the cutoff that separates a mid-round lead-in (one
// short sentence the model writes before a tool call — finalized as its
// own message bubble) from a full answer mis-emitted before a tool
// (cleared, so it doesn't double the answer the model then writes in its
// final reply). See the onStep !info.Done branch.
const leadInMaxLen = 600

// earlyAnswerGuard is the lead-in length check as a reply guard, so an admin
// can see how often it holds text back on each model and turn it down where
// it misfires.
const earlyAnswerGuard = "early-answer"

func init() {
	replyguard.Register(replyguard.Guard{ID: earlyAnswerGuard, Name: "Answer written before a tool",
		Desc: "A long paragraph written alongside a tool call is usually the answer given early and repeated at the end, so it would show twice. It is held back, and put back if the final reply comes out much shorter."})
}

// earlyAnswerActs is the early-answer guard's decision point: on, it holds
// the text back; shadow, it only counts it; off, nothing.
func earlyAnswerActs(tier, model, text string) bool {
	replyguard.NoteModel(tier, model)
	switch replyguard.ModeFor(earlyAnswerGuard, tier) {
	case replyguard.Off:
		return false
	case replyguard.Shadow:
		replyguard.Record(earlyAnswerGuard, tier, model, text, false)
		return false
	}
	replyguard.Record(earlyAnswerGuard, tier, model, text, true)
	return true
}

// emitStatus pushes a phase-narration row into the activity pane.
// Mirrors servitor's status events ("Investigator: synthesizing...",
// "Verifying names...") — high-level signposts distinct from the plan
// block's per-step pips and the per-tool-call cmd/output rows.
//
// No bubble reset here. orchestrate locks the activity pane off, so
// the status text is invisible in this surface anyway; resetting
// currentMsgID would split consecutive tool calls across separate
// bubbles for an invisible event. Visible new cards (intent blocks
// at worker-step boundaries, message_done at round close) own the
// bubble reset explicitly.
func (t *chatTurn) emitStatus(text string) {
	t.sse.Send(map[string]any{
		"kind": "activity",
		"type": "status",
		"id":   activityCheapID(),
		"text": text,
	})
}

// resolveTopic returns the turn's knowledge topic. With the per-turn
// classifier removed, this is just the value passed at chatTurn
// construction (sub-agent dispatches set it from the parent) or
// generalTopic. Kept as a method so callers don't reach into the
// field directly — leaves room to evolve scope without churning
// every call site.
func (t *chatTurn) resolveTopic() string {
	if t == nil || t.topic == "" {
		return generalTopic
	}
	return t.topic
}

// agentHasRetrievableContent reports whether the agent has any
// corpus the knowledge tools could surface this turn. Used to gate
// knowledge_search + fetch_knowledge_doc out of catalogs where they
// would only produce empty / not-found results — the LLM sees the
// tools, reaches for them, hallucinates doc_ids, and burns rounds.
// Considers:
//   - the agent's own AttachedCollections
//   - IngestAttachments (uploaded files land in the agent's per-(user,agent) bucket)
//   - active skills' AttachedCollections (active-path only)
//   - deployment-scope collections that auto-attach when the agent's
//     AttachedCollections list is empty (the open-pool default)
func (t *chatTurn) agentHasRetrievableContent() bool {
	if t == nil {
		return false
	}
	if len(t.agent.AttachedCollections) > 0 || t.agent.IngestAttachments {
		return true
	}
	for _, sk := range t.skillsActive {
		if len(sk.AttachedCollections) > 0 {
			return true
		}
	}
	// Open-pool default: when the agent has NO explicit collections,
	// deployment-scope collections auto-attach. If any exist, the agent
	// effectively has retrievable content.
	if len(t.agent.AttachedCollections) == 0 && !t.agent.KnowledgeAttachedOnly {
		for _, c := range ListCollections(nil, "") {
			if IsDeploymentScope(c) {
				return true
			}
		}
	}
	return false
}

// appendSearchOrderGuidance inserts a "knowledge before web" stub
// into the system prompt when the agent has both a knowledge corpus
// AND web tools enabled. Without this, most models default to
// web_search for any question they're unsure about, even when the
// agent's own corpus, skill-attached documents, or accumulated
// findings already have the answer. The stub reorders that default.
//
// Skipped when:
//   - the agent has no web tools in its catalog (no choice to reorder)
//   - the agent is Builder (its persona has its own search rhythm)
func (t *chatTurn) appendSearchOrderGuidance(sys string) string {
	return sys + searchOrderGuidanceBlock(t.agent, t.agentHasRetrievableContent())
}

// agentRecordHasRetrievableContent is the chatTurn-free approximation of
// agentHasRetrievableContent — the static signals readable off the record
// alone (own collections, uploaded-file ingestion, the deployment-scope
// auto-attach fallback). It can't see active skills' collections (a mid-turn
// state), which only means a skill-corpus-only agent misses this block on the
// channel path — harmless, vs. the old bug of PROMISING knowledge_search to
// agents that don't carry it.
func agentRecordHasRetrievableContent(agent AgentRecord) bool {
	if len(agent.AttachedCollections) > 0 || agent.IngestAttachments {
		return true
	}
	if len(agent.AttachedCollections) == 0 && !agent.KnowledgeAttachedOnly {
		for _, c := range ListCollections(nil, "") {
			if IsDeploymentScope(c) {
				return true
			}
		}
	}
	return false
}

// searchOrderGuidanceBlock is the chatTurn-free form so the shared capability
// assembler can render it for the channel/dispatch path too. Returns "" when
// the agent has no web tools (nothing to reorder), no retrievable corpus
// (hasCorpus — without it the block told the agent to call knowledge_search
// FIRST while the corpus gate kept that tool OUT of its catalog: a prompt
// naming a tool the agent doesn't carry, burning an unknown-tool round; prompt
// audit finding #6), or is Builder.
func searchOrderGuidanceBlock(agent AgentRecord, hasCorpus bool) string {
	if isBuilderAgent(agent.ID) || !hasCorpus {
		return ""
	}
	// Only fire when web tools are actually in the agent's effective
	// catalog — otherwise there's nothing to deprioritize. AllowedTools
	// empty = default pool (web tools likely present); otherwise check
	// the explicit list.
	hasWeb := len(agent.AllowedTools) == 0
	if !hasWeb {
		for _, name := range agent.AllowedTools {
			if name == "web_search" || name == "fetch_url" || name == "browse_page" {
				hasWeb = true
				break
			}
		}
	}
	if !hasWeb {
		return ""
	}
	return `

## Search order: knowledge first

Before reaching for web_search / fetch_url, ask: "Does this question require information that has CHANGED since my documents were written?" If no, call ` + "`knowledge_search`" + ` first: APIs don't change daily, runbooks haven't been edited, last year's policies haven't moved. Web is the exception. One cheap query beats an unnecessary web round.

If results from different documents disagree on a specific point, surface the conflict ("Doc A says X but Doc B says Y") rather than averaging or silently picking one.`
}

// facts loads the agent's structured key/value Explicit Memory entries
// (the always-in-prompt facts layer). Re-read every call — cheap and
// ensures store_fact mid-turn lands in subsequent worker steps.
// Gated on DisableExplicit; the framing of WHAT goes here is shaped
// by the agent's KnowledgeFraming.
func (t *chatTurn) facts() []MemoryFact {
	if t.agent.DisableExplicit {
		return nil
	}
	// Incognito is a clean room, and the promise on it is the user's own: they
	// opened the session from "+ New ▾" specifically to get "no baggage in,
	// nothing out" (see ChatSession.Incognito). Nothing sets that flag
	// programmatically — one assignment in the tree, straight from the request —
	// so honouring it here is carrying out an explicit instruction, not
	// overriding a default.
	//
	// The rule lives in this function because runPlan used to blank a local copy
	// instead, and a turn builds more than one prompt: the worker step and the
	// synthesis step each called facts() again and got everything back. The
	// clean room held for the orchestrator's prompt and for nothing downstream
	// of it. operatingNotes has always guarded here rather than at its callers;
	// its comment even claimed this function did the same.
	if t.incognitoSession() {
		return nil
	}
	// What an app's agents know from the start (app_memory.go) comes first,
	// apart from anything learned.
	own := t.startingFacts()
	// The owner's own saved facts reach a stranger on a channel only when the
	// owner shares them (memory_scope.go): the run is the owner's account.
	if t.ownLayerShared(defaultShareNotes) {
		own = append(own, ListMemoryFacts(t.memStore(), t.factsNS())...)
	}
	// The owner's saved notes, underneath, when they turned that on. This is
	// the one layer that has never travelled, so it is the one switch that
	// grants rather than withholds: see AgentRecord.ShareMemoryExplicit.
	//
	// Underneath means literally that. They are appended AFTER the runner's
	// own, so where the two disagree the last word belongs to whoever is
	// actually in the conversation. A recipient correcting the agent has to be
	// able to correct it.
	//
	// Read-only, and that costs nothing to enforce here: every write path
	// (storeFactNote, the forget tool, the sweep) addresses t.udb by name, so
	// no owner fact can be edited or retired through a recipient's turn. One
	// they try to forget is simply not in their namespace.
	// An app's memory is each person's own: the owner's never underlies it.
	if t.readsOwnerFacts() && t.factsNS() == factsNamespace(t.agent.ID) {
		if odb := UserDB(t.app.DB, t.memoryUnderlay()); odb != nil {
			own = append(own, ListMemoryFacts(odb, factsNamespace(t.agent.ID))...)
		}
	}
	// Fresh: only what the person saved themselves.
	if t.cleanRoom() {
		return ownSavedFacts(own)
	}
	return own
}

// incognitoSession reports whether this turn runs in a clean room — the session
// a user opens from "+ New ▾" to get "no baggage in, nothing out" (see
// ChatSession.Incognito).
//
// ONE predicate, because the rule now governs both directions across five
// surfaces: the facts a prompt inherits, the operating notes beside them, and
// the three tools that would otherwise write or delete durable memory from
// inside the room. Written out five times it would be wrong in one of them
// within a release; that is the entire lesson of the audit this came out of.
func (t *chatTurn) incognitoSession() bool {
	return t.session != nil && t.session.Incognito
}

// cleanRoom reports whether this turn takes nothing from past conversations
// and leaves nothing for later ones: an incognito session, or Fresh (the
// composer's switch, read per agent, carried to the sub-agents a Fresh turn
// starts). The two differ only in the facts block: Fresh keeps the facts the
// person saved themselves (ownSavedFacts), incognito keeps none.
func (t *chatTurn) cleanRoom() bool {
	return t != nil && (t.incognitoSession() || t.inferredDisabled)
}

// freshKey marks a context whose runs are Fresh: "on" from a Fresh turn, so
// the sub-agents it starts are Fresh too, or "setting" from a message the
// person sent another way (MCP, withOwnSettings), read from their per-agent
// setting when the run is built (freshFor, privateAsSet).
type freshKey struct{}

func withFresh(ctx context.Context, on bool) context.Context {
	if !on {
		return ctx
	}
	return context.WithValue(ctx, freshKey{}, "on")
}

// withOwnSettings marks a message the person sent from somewhere other than
// the chat page (an MCP client): their own Fresh and Private for the agent
// apply, as the page would have sent them.
func withOwnSettings(ctx context.Context) context.Context {
	return context.WithValue(ctx, freshKey{}, "setting")
}

// freshFor reports whether a run built under ctx for user's agent is Fresh.
// A scheduled run or a channel message carries no mark: Fresh is switched on
// by the person in a conversation, and it is theirs.
func freshFor(ctx context.Context, user, agentID string) bool {
	if ctx == nil {
		return false
	}
	switch ctx.Value(freshKey{}) {
	case "on":
		return true
	case "setting":
		return user != "" && agentID != "" && AuthGetInferredDisabledForAgent(AuthDB(), user, agentID)
	}
	return false
}

// privateAsSet is ctx made Private when it carries the person's own settings
// (withOwnSettings) and they set Private for this agent: a blocked network
// connector, which applyForcePrivateToDispatch then enforces as it does a
// Private caller's.
func privateAsSet(ctx context.Context, user, agentID string) context.Context {
	if ctx == nil || ctx.Value(freshKey{}) != "setting" || user == "" || agentID == "" {
		return ctx
	}
	if !AuthGetPrivateModeForAgent(AuthDB(), user, agentID) {
		return ctx
	}
	return WithNetworkConnector(ctx, NewNetworkConnector(true))
}

// ownSavedFacts keeps the facts a person entered themselves (the memory
// editor, an app's starting facts). Under Fresh the rest are notes the agent
// took from conversations: what it was told, what it concluded, what a
// sub-agent handed back, and facts from before sources were recorded, which
// cannot be told apart.
func ownSavedFacts(facts []MemoryFact) []MemoryFact {
	var out []MemoryFact
	for _, f := range facts {
		if f.Source == MemSourceUserStated {
			out = append(out, f)
		}
	}
	return out
}

// refuseDurableMemoryInCleanRoom is the single refusal for a durable-memory
// write or delete attempted in an incognito session.
//
// A refusal the model can READ, not a silent no-op. A tool that quietly does
// nothing and reports success is how an agent comes to tell someone it saved
// something it did not. Withholding the tool instead is no better: the prompt
// still describes the capability, and an absent tool gets improvised around
// rather than reported. So the tool stays mounted and explains itself.
func (t *chatTurn) refuseDurableMemoryInCleanRoom(verb, because string) error {
	if !t.incognitoSession() {
		return fmt.Errorf("%s: Fresh is on for this conversation, where %s. Notes from past conversations are neither read into it nor saved from it: the user switched that on, it is not a fault to route around. Say so plainly instead of retrying; they can save it themselves in your memory editor, or switch Fresh off and tell you again.", verb, because)
	}
	return fmt.Errorf("%s: this is an incognito (clean-room) session, where %s. Durable memory is neither read into this conversation nor written out of it, that is what the user asked for when they opened it, not a fault to route around. Say so plainly instead of retrying; if it should persist, they can tell you again in an ordinary session.", verb, because)
}

// gatedPersona returns the agent's persona prompt with any
// `<!-- @requires-tools: ... -->` sections stripped when the
// listed tools aren't in the effective tool set. Empty AllowedTools
// = no restriction (nil sentinel → strip nothing). When AllowedTools
// is explicit, the gate set is (framework always-on tools) +
// (agent's allowlist) so framework-provided things like plan_set
// and store_fact stay visible regardless of what the admin trimmed.
func (t *chatTurn) gatedPersona(prompt string) string {
	return gatedPersonaFor(t.agent, prompt)
}

// gatedPersonaFor is gatedPersona without a turn, so the dispatch prompt
// builder can gate a target it was handed as a record. The dispatch path used
// to skip gating entirely — it passed OrchestratorPrompt raw — which meant an
// agent reached over a channel carried persona sections for tools it does not
// have, and shipped the raw `@requires-tools` marker comments to the model
// besides.
func gatedPersonaFor(agent AgentRecord, prompt string) string {
	if len(agent.AllowedTools) == 0 {
		return StripPromptSectionsForTools(prompt, nil)
	}
	gate := append(frameworkAlwaysOnToolNames(), agent.AllowedTools...)
	return StripPromptSectionsForTools(prompt, gate)
}

// webOnlyTools are the framework tools only the web chat mounts: asking the
// person, and fanning the turn out to workers. The agent's own list allows
// them everywhere, so the gate above keeps their sections on every surface.
var webOnlyTools = []string{"ask_user", "ask_user_form", "plan_set"}

// gatedPersonaOn is gatedPersonaFor for a run on a surface: off the web it
// first drops the persona sections that need a tool only the web mounts, so a
// seed telling itself "call ask_user" or "use plan_set" does not carry that
// into a run that has neither (Research run by an app, for one).
func gatedPersonaOn(agent AgentRecord, prompt string, surface promptSurface) string {
	if surface != surfaceWeb {
		prompt = textutil.StripPromptSectionsRequiring(prompt, webOnlyTools)
	}
	return gatedPersonaFor(agent, prompt)
}
