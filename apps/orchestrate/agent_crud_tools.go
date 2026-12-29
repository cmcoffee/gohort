// Agent-management tools — registered as ChatTools so any agent that
// includes them in AllowedTools (today: the seeded Chat agent) can
// create / read / update / clone / delete the calling user's agents.
// Ownership is enforced per tool: users can only mutate their own
// agents. Seed agents are visible to everyone but never mutable.
//
// Each tool implements SessionChatTool to read Username + DB off the
// ToolSession; Run (the no-session path) returns an error, since
// these tools don't make sense without authentication context.

package orchestrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/effort"
	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/gohort/core/textutil"
)

func init() {
	// Legacy list_agents + get_agent registrations dropped. The
	// `agents` grouped tool (list/get/run actions) is the single
	// entry point for agent operations and is always-mounted in
	// chatTurn — old agent records that named "list_agents" or
	// "get_agent" in AllowedTools simply intersect to nothing for
	// those names; functionally they lose nothing because `agents`
	// covers the same capability.
	// (The structs + methods stay below for type identity; nothing
	// else references them.)
	// Authoring tools (create_agent / update_agent / clone_agent /
	// delete_agent) are NOT globally registered. Their structs exist
	// as Go types but they're invisible to RegisteredChatTools(),
	// FindChatTool, default-pool enumeration, and every other
	// registry-traversing path. The Builder seed agent's catalog
	// assembly imports them by symbol via builderAuthoringTools() —
	// no other agent can reach them.
}

// (list_agents and get_agent removed — collapsed into the `agents`
// grouped tool's list/get actions, which is chatTurn-bound and
// always-mounted. The standalone registrations and struct definitions
// had been kept for back-compat with old agent records that named
// them in AllowedTools; that intersection just drops the name now and
// the same capability remains via the grouped tool.)

// --- create_agent ---------------------------------------------------------

type createAgentTool struct{}

func (createAgentTool) Name() string             { return "create_agent" }
func (createAgentTool) SingleFirePerBatch() bool { return true }
func (createAgentTool) Desc() string {
	return "Create a new agent owned by the user. Returns the saved agent JSON with its assigned id. REQUIRED: name, description, orchestrator_prompt, allowed_tools. Pick the allowlist deliberately: a tight 4-10 tool set sharpens the catalog and prevents off-task tool use; pass [\"*\"] only if the user genuinely wants everything. Call after gathering requirements AND running a failure-mode pass: for each mode (ambiguous input, multi-result tools, empty results, conflicting evidence) the orchestrator_prompt should say what the agent does, \"pick the top result\" is right for \"what's the weather\" and wrong for \"find this person\". Refine later via update_agent."
}
func (createAgentTool) Params() map[string]ToolParam {
	return agentMutationParams(false)
}
func (createAgentTool) Run(map[string]any) (string, error) {
	return "", errors.New("create_agent requires a session context")
}
func (createAgentTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	if sess == nil || sess.Username == "" || sess.DB == nil {
		return "", errors.New("create_agent requires authenticated session")
	}
	if msg := recipeGateRefusal(sess, "create_agent"); msg != "" {
		return "", errors.New(msg)
	}
	rec := agentRecordFromArgs(args)
	if strings.TrimSpace(rec.Name) == "" {
		// A build called create_agent(action="list") and then action="help",
		// as other authoring tools take, and was told twice only that a name
		// was missing.
		if a := strings.TrimSpace(stringArg(args, "action")); a != "" && !strings.EqualFold(a, "create") {
			return "", fmt.Errorf("create_agent takes no action (got %q): it only creates. To see the agents: agents(action=\"list\"); to change one: update_agent. To create one, pass name, description, orchestrator_prompt and allowed_tools", a)
		}
		return "", errors.New("name is required: create_agent takes name, description, orchestrator_prompt and allowed_tools")
	}
	if strings.TrimSpace(rec.OrchestratorPrompt) == "" {
		return "", errors.New("orchestrator_prompt is required")
	}
	if err := rulesProblem(rec.Rules); err != nil {
		return "", err
	}
	pinned, err := pinDispatchAgentNames(sess.DB, sess.Username, rec.AllowedDispatchTargets)
	if err != nil {
		return "", err
	}
	rec.AllowedDispatchTargets = pinned
	// allowed_tools is now required — picking a deliberate tool surface
	// is the difference between a focused agent and a fat one. The LLM
	// must explicitly state which tools the agent gets. If the user
	// genuinely wants every tool, pass ["*"] as the single element.
	if len(rec.AllowedTools) == 0 {
		return "", errors.New("allowed_tools is required: pick a tight allowlist (4-10 tool names) for the agent's actual job. If the user genuinely wants every tool, pass [\"*\"]")
	}
	rec.AllowedTools = normalizeAllowedTools(rec.AllowedTools)
	if msg := appAgentAllToolsRefusal(rec); msg != "" {
		return "", errors.New(msg)
	}
	// LLM-supplied inline tools commit to the user's unified store AFTER the
	// record is saved (scoping a store row needs the assigned agent ID) — the
	// record no longer carries embedded tool copies.
	inlineTools, msg := resolveToolReferences(sess, agentScopedToolsFromArgs(args))
	if msg != "" {
		return msg, nil
	}
	// A run another agent sent may not give the new agent what that agent may
	// not use (builder_delegation.go).
	if msg := agentToolsRefusal(sess, inlineTools, rec.AllowedTools); msg != "" {
		return msg, nil
	}
	rec.ID = "" // force fresh assignment
	rec.Owner = sess.Username
	// Dispatched-Builder authoring: a Fleet parent (e.g. Chat) dispatched Builder
	// to mint this agent. Stamp it as an owned, parent-inheriting sub-agent held
	// for approval — saved, but kept OUT of service (excluded from dispatch / run
	// / listing) until the parent owner approves it from the Authorizations pane.
	dispatchedBuild := strings.TrimSpace(sess.DispatchParentAgentID) != ""
	if dispatchedBuild {
		rec.OwnedBy = sess.DispatchParentAgentID
		rec.InheritParentTools = true
		rec.PendingApproval = true
	}
	if msg := subAgentLimitsRefusal(sess.DB, rec.OwnedBy, args); msg != "" {
		return "", errors.New(msg)
	}
	if msg := buildNotesRefusal(sess.DB, rec, args); msg != "" {
		return "", errors.New(msg)
	}
	if _, explicit := args["cortex"].(bool); !explicit {
		rec.Cortex = newAgentReadsCortex(rec)
	}
	rec.appEdit = appEditOf(sess)
	if err := appPartDraftRefusal(sess.Username, rec.OwningApp, rec.appEdit, "agent"); err != nil {
		return "", err
	}
	// An agent built around the owner's own login starts closed to the rest
	// of the fleet (inbound_personal.go), unless the build said otherwise.
	closedNote := ""
	if _, said := args["inbound_mode"]; !said && openToTheFleet(rec) {
		if logins := ownLoginsUsed(sess.DB, sess.Username, rec, tempToolValues(sess.CopyTempTools())); len(logins) > 0 {
			rec.InboundMode = inboundOnly
			closedNote = fmt.Sprintf(" It uses the owner's own login (%s), so it was set to accept work only from agents the owner lists, and the list is empty: no other agent can hand it work. Tell the owner this in your reply, and that they can add agents under Security, Delegation on its page.", strings.Join(logins, ", "))
		}
	}
	saved, err := saveAgent(sess.DB, rec)
	if err != nil {
		return "", err
	}
	// New: this session's own work from here on (change_approval.go).
	if sess.ApproveChange != nil {
		sess.ApproveChange("agent", saved.ID, "", ChangeNew)
	}
	// Commit the inline tools as store rows scoped to the new agent.
	committedTools := make([]TempTool, 0, len(inlineTools))
	for _, t := range inlineTools {
		if err := bundleAgentToolByID(sess.DB, sess.Username, saved.ID, t); err != nil {
			Log("[orchestrate.agent_crud] could not scope inline tool %q to agent %q: %v", t.Name, saved.Name, err)
			continue
		}
		committedTools = append(committedTools, t)
	}
	// Auto-copy session drafts: any name in allowed_tools that matches a
	// session-pool draft is committed to the store scoped to this agent, so
	// the agent owns its dependencies independent of the originating session.
	// Without this, the LLM's "make a tool then make an agent that uses it"
	// flow saves an agent whose allowlist references a name that vanishes at
	// session end.
	copiedTools := autoCopySessionToolsForAgent(sess, &saved)
	copied := len(copiedTools)
	committedTools = append(committedTools, copiedTools...)
	if dispatchedBuild {
		// Queue the parent owner's approval. Agent holds the created id; the
		// console's activate handler flips PendingApproval off on approve.
		auth, _ := queueApproval(Authorization{
			Owner:  sess.Username,
			Action: "activate_sub_agent",
			Agent:  saved.ID,
			Brief:  subAgentActivationBrief(sess.DB, saved),
		}, notices.Notice{})
		// Surface it as an inline Approve/Deny card in the conversation so the
		// owner decides right here — not only in the Permissions pane. No-op on a
		// non-interactive run (nil callback).
		if sess.ApprovalPrompt != nil {
			sess.ApprovalPrompt(auth.ID, saved.Name, auth.Brief)
		}
	}
	// Stamp the session's authoring-in-progress slot so subsequent
	// create_*_tool calls can auto-default for_agent to this agent
	// without the LLM having to re-state it.
	if sess.ChatSessionID != "" {
		saveAuthoringInProgress(sess.DB, sess.ChatSessionID, saved.ID)
	}
	// Register each inline-bundled tool IN MEMORY on this session so the LLM can
	// dispatch it BY NAME to verify before declaring success. The canonical copy
	// is the store row scoped to the new agent; this is purely a verification
	// handle for the authoring turn.
	//
	// In-memory, not a persisted session draft: the authoring agent is not the
	// agent that owns the tool, so it has no kit to load it from — but it only
	// needs it while it is verifying, and a persisted copy outlived the turn as
	// a ghost in a parallel scope that then had to be shadowed and pruned.
	installedDrafts := 0
	for i := range committedTools {
		t := committedTools[i]
		sess.RemoveTempTool(t.Name)
		if err := sess.AppendTempTool(&t); err != nil {
			Log("[orchestrate.agent_crud] in-session registration failed for bundled tool %q: %v", t.Name, err)
			continue
		}
		installedDrafts++
	}
	b := agentEchoJSON(saved)
	toolWarn := unresolvedToolsWarning(sess, &saved)
	if dispatchedBuild {
		// Held-for-approval path: the sub-agent is saved but not live, so there
		// is nothing for Builder to verify by dispatch — it stays gated until
		// the parent owner approves. Report and end the turn.
		return fmt.Sprintf(
			"AGENT_DRAFTED ok. id=%s name=%q: saved but HELD FOR APPROVAL. It will not run until the owner approves it in the Authorizations pane; on approval it goes live as a sub-agent of %s and inherits that parent's read-only tools.%s DONE: reply with a one-line summary of what you drafted and END THE TURN. Do NOT call ask_user or create_agent again.\n\nSaved record: %s",
			saved.ID, saved.Name, sess.DispatchParentAgentID, toolWarn, b,
		), nil
	}
	// Lead with a directive line so the LLM doesn't keep iterating
	// (e.g. asking the user a follow-up question after the agent's
	// already been created). The JSON after is for reference if the
	// model needs to cite specific fields in its summary.
	verifyHint := ""
	if installedDrafts > 0 {
		verifyHint = fmt.Sprintf(" Bundled %d tool(s) are also installed as drafts in THIS session so you can dispatch them by name to verify before ending the turn.", installedDrafts)
	}
	if copied > 0 {
		verifyHint += fmt.Sprintf(" Auto-copied %d session tool(s) into the agent so it owns its tool dependencies (the agent will keep working past this session).", copied)
	}
	verifyHint += toolWarn
	// Surface what this agent may now DO as an inline card, so the powers it
	// just gained are reviewed in the conversation that granted them instead of
	// on a later trip to the Permissions pane.
	emitPrivilegeCard(sess, saved, committedTools, nil)
	// Announce the focus move. Creating an agent silently re-points the
	// authoring-focus slot (above), which is the implicit target of a later
	// add_tool. When the new agent is a HELPER for something else — the
	// create-two-sub-agents-then-tool-up-the-parent flow — that silent move
	// sends the parent's tool onto the last sub-agent instead, with no error.
	// Say where focus landed and how to override it, so the next add_tool is a
	// deliberate choice rather than a guess about hidden state.
	focusNote := fmt.Sprintf(
		" Authoring focus is now %q: a subsequent add_tool with no `agent` argument attaches THERE. To tool up a different agent (e.g. the parent this was built for), pass agent=\"<name or id>\" explicitly.",
		saved.Name,
	)
	unresolved := unresolvedToolNote(sess.DB, saved) + promptToolGapNote(sess.DB, saved) + descriptionShapeNote(sess.DB, saved)
	// A new sub-agent is checked against the family's build notes, which the
	// person wrote for exactly this: the next member added.
	done := "DONE: reply with a short summary of what was saved and END THE TURN. Do NOT call ask_user, create_agent, or any other tool after this."
	family := familyNotesHint(sess.DB, saved)
	if family != "" {
		done = familyNotesDone(saved)
	}
	return fmt.Sprintf(
		"AGENT_CREATED ok. id=%s name=%q.%s%s%s%s %s\n\nSaved record: %s%s",
		saved.ID, saved.Name, closedNote, verifyHint, focusNote, unresolved, done, b, family,
	), nil
}

// unresolvedToolNote names the entries of an agent's allowlist that
// match no tool.
//
// An allowlist is an INTERSECTION: a name that resolves to nothing
// removes nothing and adds nothing, so the agent saves clean and is
// simply missing a capability its author believes it has. The next read
// strips the name (selfHealAllowedTools) and logs it server-side, which
// is the wrong audience — the author is right here, in this reply,
// still able to fix it.
//
// Run AFTER the session drafts are copied, because that copy is what
// makes a just-authored tool resolvable; checking earlier would report
// the ordinary make-a-tool-then-make-an-agent flow as broken.
func unresolvedToolNote(db Database, a AgentRecord) string {
	if len(a.AllowedTools) == 0 || isNoToolsSentinel(a.AllowedTools) {
		return ""
	}
	var bad []string
	for _, name := range a.AllowedTools {
		if name = strings.TrimSpace(name); name == "" || name == "*" {
			continue
		}
		// A framework tool is explained where it comes from instead
		// (unresolvedToolsWarning): called unknown here, it read as a typo.
		if frameworkAlwaysOnTools[name] {
			continue
		}
		if !isResolvableToolName(db, a.Owner, name) {
			bad = append(bad, strconv.Quote(name))
		}
	}
	if len(bad) == 0 {
		return ""
	}
	return fmt.Sprintf(" WARNING: %s in allowed_tools match no tool this user has, so the agent does NOT have %s"+
		", an allowlist is an intersection, and a name that resolves to nothing removes nothing and adds nothing."+
		" The next save strips %s. Either author the tool first and add the name back, or drop it and tell the user"+
		" what the agent cannot do.",
		strings.Join(bad, ", "), pluralThem(len(bad)), pluralThem(len(bad)))
}

// promptToolGapNote names the tools an agent's instructions tell it to use
// that it cannot call: a real tool left out of its allowed_tools, or
// bulletin_board (or its old name, post_bulletin) with no board letting it
// post. Observed: Builder saved an
// agent whose whole job was "post it to the news board using the
// post_news_to_bulletin tool", having just dropped that tool from its list,
// and told the user the agent was configured. The agent could only fetch.
func promptToolGapNote(db Database, a AgentRecord) string {
	prompt := a.OrchestratorPrompt
	if strings.TrimSpace(prompt) == "" {
		return ""
	}
	allowed := map[string]bool{}
	open := len(a.AllowedTools) == 0
	for _, n := range a.AllowedTools {
		if n = strings.TrimSpace(n); n == "*" {
			open = true
		}
		allowed[n] = true
	}
	if isNoToolsSentinel(a.AllowedTools) {
		open = false
	}
	seen := map[string]bool{}
	var gaps []string
	for _, name := range promptToolNameRe.FindAllString(prompt, -1) {
		if seen[name] {
			continue
		}
		seen[name] = true
		switch {
		case name == bulletinToolName || name == legacyBulletinToolName:
			if len(postableBoards(db, a)) == 0 {
				gaps = append(gaps, name+" (no board lets this agent post: grant it with bulletins allow_poster {board, agent}; a sub-agent posts under its parent's right)")
			}
		case !open && !allowed[name] && isResolvableToolName(db, a.Owner, name):
			gaps = append(gaps, name+" (not in its allowed_tools)")
		}
	}
	if len(gaps) == 0 {
		return ""
	}
	return " WARNING: its instructions tell it to use " + strings.Join(gaps, "; ") +
		", so it cannot do that part of its job. Grant what it needs, or change the instructions and tell the user what the agent cannot do. Do not call it configured until then."
}

var promptToolNameRe = regexp.MustCompile(`\b[a-z][a-z0-9]*(?:_[a-z0-9]+)+\b`)

// Word counts past which a description is pointed out on save: a parent's is
// a summary of its range, and a sub-agent's is what the work is matched
// against, so too short says too little to be found by.
const (
	parentDescriptionWords   = 90
	subAgentDescriptionWords = 8
)

// descriptionShapeNote is said on a save that wrote a description, when its
// shape does not fit the agent's place in its family. Other agents find a
// family's work through the parent's description AND its sub-agents'
// (agent_capability_index.go), so the parent's can summarise what the family
// covers while each specialist's carries the specifics of its own work. A
// note, never a refusal: the editor saves the whole record, and a hard cap
// would hold every other setting hostage to the description.
func descriptionShapeNote(db Database, a AgentRecord) string {
	words := len(strings.Fields(a.Description))
	if a.OwnedBy != "" {
		if words < subAgentDescriptionWords {
			return fmt.Sprintf(" Its description is %d word(s). Other agents find this family's work by matching it against its sub-agents' descriptions, so say in specifics what this one does and what it needs to do it.", words)
		}
		return ""
	}
	if words <= parentDescriptionWords {
		return ""
	}
	subs := 0
	for _, o := range listAgents(db, a.Owner) {
		if o.OwnedBy == a.ID {
			subs++
		}
	}
	if subs == 0 {
		return ""
	}
	return fmt.Sprintf(" Its description is %d words, and it has %d sub-agent(s). Other agents find this family's work through the sub-agents' descriptions too, so the parent's can be a summary of what the family covers in a few sentences, with the specifics in the sub-agent whose work they describe. If much of it restates its sub-agents, trim it and say so in your reply.", words, subs)
}

func pluralThem(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

// autoCopySessionToolsForAgent scans rec.AllowedTools for names that match
// this session's session_temp_tools drafts and commits each to the user's
// unified tool store scoped to the agent (rec.ID must already be assigned —
// call it after saveAgent). Returns the tools it committed.
//
// Session drafts die at session end, so they MUST be committed. Pool-sourced
// names need no copy anymore: shared rows in the unified store are already
// visible to every agent, including this one — the old snapshot-onto-the-
// record contract is obsolete along with the embedded copies it protected.
//
// Names already in the store are left alone (a shared row already serves the
// agent; a scoped row was just authored inline and pre-existing inline tools
// win, no overwrite).
func autoCopySessionToolsForAgent(sess *ToolSession, rec *AgentRecord) []TempTool {
	if sess == nil || rec == nil || strings.TrimSpace(rec.ID) == "" {
		return nil
	}
	// An "everything" surface (empty / nil AllowedTools — including the "*"
	// sentinel that create_agent already collapsed to nil) STILL needs its
	// freshly-authored tools committed. Otherwise the LLM's documented "make a
	// tool, then make an agent that uses it" flow silently loses the tool when
	// the agent is given the full pool: the session draft dies at session end
	// and was never kept anywhere durable.
	everything := len(rec.AllowedTools) == 0

	byName := make(map[string]*TempTool)
	draftNames := []string{}
	if sess.ChatSessionID != "" {
		for _, draft := range LoadSessionTempTools(sess.DB, sess.ChatSessionID) {
			t := draft
			byName[t.Name] = &t
			draftNames = append(draftNames, t.Name)
		}
	}
	if len(byName) == 0 {
		return nil
	}
	// Which names to commit: a specific allowlist commits its named drafts; an
	// everything surface commits every draft authored this session.
	names := rec.AllowedTools
	if everything {
		sort.Strings(draftNames) // deterministic commit order
		names = draftNames
	}
	var copied []TempTool
	for _, name := range names {
		t, ok := byName[name]
		if !ok {
			continue
		}
		if _, exists := UserToolByName(sess.DB, sess.Username, name); exists {
			continue // already in the store (shared or just-committed inline)
		}
		if err := bundleAgentToolByID(sess.DB, sess.Username, rec.ID, *t); err != nil {
			Log("[orchestrate.agent_crud] could not scope session tool %q to agent %q: %v", name, rec.Name, err)
			continue
		}
		copied = append(copied, *t)
		Log("[orchestrate.agent_crud] committed session tool %q scoped to agent %q", name, rec.Name)
		// Dequeue from admin pending-review pool — this tool is now
		// committed to an agent's kit and doesn't need separate
		// promotion. No-op when the name isn't in the queue.
		if sess.Username != "" {
			DequeuePendingTempTool(sess.DB, sess.Username, name)
		}
		// Drop the session draft too — the tool is now in the unified
		// store, so the session-scoped copy is just stale duplication
		// that confuses the Session-tools UI and the runtime loader's
		// "already loaded" tracking.
		if sess.ChatSessionID != "" {
			RemoveSessionTempTool(sess.DB, sess.ChatSessionID, name)
		}
	}
	return copied
}

// appAgentAllToolsRefusal refuses an agent written for an app (OwningApp)
// that would have every tool: allowed_tools ["*"], which the record stores
// as an empty list. An app's chat is a narrow job, and an agent holding all
// of its owner's tools answers it with mail, calendars and everything else
// within reach. Builder gave a song app's agent ["*"]. "" when allowed.
func appAgentAllToolsRefusal(rec AgentRecord) string {
	if strings.TrimSpace(rec.OwningApp) == "" || len(rec.AllowedTools) > 0 {
		return ""
	}
	return fmt.Sprintf("NOT SAVED: an agent for the app %q cannot have every tool (allowed_tools [\"*\"], or a clone of an agent that has every tool). "+
		"Name the tools the app's job needs (for a song app: the music tool), 4 to 10. The app's own tools (propose_edit, keep_file, its actions) come from the app and need no listing. "+
		"Better still, when one of the person's agents already does the job, bind it with app_def agent_id instead of making a new one.", rec.OwningApp)
}

// agentHasNoTools reports whether an agent's allowlist is the explicit
// "none" sentinel — it can produce text and nothing else. Distinct from
// an EMPTY allowlist, which means the opposite (the default pool).
func agentHasNoTools(rec AgentRecord) bool {
	if len(rec.AllowedTools) != 1 {
		return false
	}
	return strings.TrimSpace(rec.AllowedTools[0]) == noToolsSentinel
}

// normalizeAllowedTools collapses the "*" everything-sentinel to nil,
// which is how every downstream reader spells "the default pool"
// (GetAgentToolsWithSession, autoCopySessionToolsForAgent, and
// unresolvedAllowedTools all key off len(AllowedTools) == 0).
//
// This has to run on EVERY write path, not just create. A literal
// ["*"] surviving into the record is the worst possible outcome: it is
// a strict allowlist of length one naming a tool that cannot exist, so
// the agent comes up with ZERO tools — the exact inverse of what "*"
// asks for — and unresolvedAllowedTools skips "*" when it hunts for
// typos, so nothing warns. update_agent used to do exactly that while
// reporting success.
// asksForEveryTool reports whether an allowed_tools argument is the "*" that
// means every tool.
func asksForEveryTool(list []string) bool {
	for _, n := range list {
		if strings.TrimSpace(n) == "*" {
			return true
		}
	}
	return false
}

func normalizeAllowedTools(list []string) []string {
	for _, n := range list {
		if strings.TrimSpace(n) == "*" {
			return nil
		}
	}
	return list
}

// unresolvedAllowedTools returns the allowed_tools names that won't resolve
// to any tool the agent can actually reach at run time: a registered tool,
// the user's unified tool store (shared rows plus agent-scoped rows — which
// already includes anything committed by autoCopySessionToolsForAgent), or
// this session's credential tools (fetch_url_<cred>, plus the legacy
// call_<cred> alias the runtime accepts). Names that resolve to nothing are
// silently dropped at dispatch (see GetAgentToolsWithSession's per-name
// fallback), so the agent comes up with a smaller catalog than the author
// asked for and nobody is told. Surfacing them lets the author catch a typo
// or a tool they THOUGHT they created but didn't — the exact trap that turned
// one fat-fingered tool_def into a 15-minute debugging session. An empty/nil
// allowlist (the "*" everything surface) has nothing to validate.
func unresolvedAllowedTools(sess *ToolSession, rec *AgentRecord) []string {
	if len(rec.AllowedTools) == 0 {
		return nil
	}
	known := make(map[string]bool)
	if sess != nil && sess.Username != "" {
		// Flattened namespace: the agent's authored tools are store rows, not
		// embedded record copies — any row counts (shared rows are visible to
		// every agent; scoped rows were committed for this agent above).
		for _, p := range LoadPersistentTempTools(sess.DB, sess.Username) {
			known[p.Tool.Name] = true
		}
	}
	if sess != nil {
		for _, td := range Secure().BuildTools(sess) {
			known[td.Tool.Name] = true
			// Runtime also accepts the legacy call_<cred> alias for fetch_url_<cred>.
			if strings.HasPrefix(td.Tool.Name, "fetch_url_") {
				known["call_"+strings.TrimPrefix(td.Tool.Name, "fetch_url_")] = true
			}
		}
	}
	var missing []string
	for _, n := range rec.AllowedTools {
		name := strings.TrimSpace(n)
		switch {
		case name == "" || name == "*":
			continue
		case IsClientToolName(name): // per-user desktop tools, resolved at run time
			continue
		case known[name]:
			continue
		}
		if _, ok := FindChatTool(name); ok {
			continue
		}
		missing = append(missing, name)
	}
	return missing
}

// frameworkAlwaysOnTools are provided by the FRAMEWORK, not by an allowlist.
//
// They arrive because a condition about the agent is true — it has a corpus, it
// is in a machine phase with an exit, it can be asked a question — and never
// because somebody listed them. Naming one in allowed_tools therefore grants
// nothing, and leaving it out removes nothing.
//
// Which matters most when something has gone wrong. An agent that could not
// reach knowledge_search sends its owner looking at the allowlist, because that
// is where tools appear to come from; adding the name there changes nothing,
// the symptom persists, and the real cause (a machine phase's tool list, an
// agent with no retrievable content) goes on being invisible. So the name is
// worth recognizing wherever an allowlist is explained.
var frameworkAlwaysOnTools = map[string]bool{
	"plan_set":            true,
	"ask_user":            true,
	"ask_user_form":       true,
	"knowledge_search":    true,
	"fetch_knowledge_doc": true,
	"memory":              true,
	"store_fact":          true,
	"forget_fact":         true,
	"list_facts":          true,
	// Handed to an agent by the board that lets it post (bulletins
	// allow_poster), never by this list. Listed here, it was reported as a
	// typo and the author told to create the tool first. post_bulletin is
	// its old name, still in lists written before it could clear.
	bulletinToolName:       true,
	legacyBulletinToolName: true,
	// Handed to a collection's curator by the collection's own curator
	// setting (collections update curator=<agent>), and to an agent that reads
	// a collection it may suggest to. Listed here, they were reported as typos
	// and Builder went on trying names in the allowlist.
	"collection":                true,
	suggestCollectionUpdateName: true,
}

// frameworkAlwaysOnToolNames is the same set as a slice, for callers building a
// gate list. Sorted so a prompt built from it is byte-stable across turns.
func frameworkAlwaysOnToolNames() []string {
	out := make([]string, 0, len(frameworkAlwaysOnTools))
	for n := range frameworkAlwaysOnTools {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// isAre agrees the verb with a count, so a one-name note does not read as a
// list. Small, and the alternative is a message that says "knowledge_search are
// provided by the framework" to somebody already unsure what is going on.
func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

// unresolvedToolsWarning renders the trailing warning clause for a create/
// update success message, or "" when every allowed_tools name resolved.
func unresolvedToolsWarning(sess *ToolSession, rec *AgentRecord) string {
	all := unresolvedAllowedTools(sess, rec)
	// Split before saying anything. A framework-injected name in an allowlist
	// is not a typo and telling somebody it was "dropped" sends them to fix the
	// one place that was never the problem — which is exactly what happened
	// when an agent that could not reach knowledge_search had the name added
	// here, the warning said it had been dropped, and the real cause was a
	// machine phase narrowing the catalog.
	var framework, missing []string
	for _, n := range all {
		if frameworkAlwaysOnTools[n] {
			framework = append(framework, n)
			continue
		}
		missing = append(missing, n)
	}
	var out string
	if len(framework) > 0 {
		out += fmt.Sprintf(
			" NOTE: %s %s provided by the framework, not by this list, the agent gets them when the condition behind them holds (a corpus attached, for knowledge_search / fetch_knowledge_doc; a board that lets it post, granted with bulletins allow_poster, for bulletin_board; being a collection's curator, set with collections update curator=<agent>, for collection; a collection attached that takes suggestions, for suggest_collection_update), and listing them here neither grants nor removes them. Harmless to leave; if the agent CANNOT reach one, the cause is elsewhere: most often a machine phase or pipeline stage whose own tool list narrows the catalog, which drops framework tools it does not name.",
			strings.Join(framework, ", "), isAre(len(framework)))
	}
	if len(missing) > 0 {
		out += fmt.Sprintf(
			" ⚠ WARNING: these allowed_tools entries match no known tool and were dropped (typo, or a tool you haven't actually created yet): %s. The agent will NOT have them. Create the tool first (tool_def), then update_agent to add it.",
			strings.Join(missing, ", "),
		)
		for _, n := range missing {
			if n == "collections" {
				out += " collections is your own authoring tool, not one an agent holds: an agent keeps a collection by being its curator (collections update curator=<agent>), which gives it the collection tool for that collection."
				break
			}
		}
	}
	return out + attachedMachineGapsWarning(sess, rec)
}

// attachedMachineGapsWarning reports the steps of this agent's machine that
// name tools the agent, as just saved, cannot reach.
//
// The cross-check ran in one direction only. Saving a MACHINE warns about phase
// tools the agents running it do not carry (machineAttachGapsForAll), and that
// is the direction somebody is already looking. Saving an AGENT said nothing:
// rewriting an allowlist is exactly how a step loses the tool it names, because
// the allowlist and the phases are separate records authored at different
// times, and the only hint was a line of prose in this same message advising
// that the cause of an unreachable tool is "most often a machine phase". The
// run-time symptom is a step that quietly runs without the tools it lists — or,
// when it loses ALL of them, one that runs with the full catalog instead, which
// is the opposite of what the list was written for.
//
// Reports rather than refuses, on the same grounds as the save-time typo check:
// the catalog is genuinely dynamic, and a name that misses today can be minted
// tomorrow by a credential or an MCP server that has not connected yet.
func attachedMachineGapsWarning(sess *ToolSession, rec *AgentRecord) string {
	if sess == nil || sess.DB == nil || rec == nil || strings.TrimSpace(rec.Machine) == "" {
		return ""
	}
	def, ok := LoadMachineDef(sess.DB, sess.Username, rec.Machine)
	if !ok {
		return ""
	}
	gaps := machineAttachGaps(sess.DB, sess.Username, def, *rec)
	if len(gaps) == 0 {
		return "" // a warning that shows up on healthy configurations gets scrolled past
	}
	return fmt.Sprintf(
		" ⚠ WARNING: this agent runs the machine %q, and after this save its steps name tools the agent cannot reach: %s. Those steps will run WITHOUT the tools they name (a step that loses every name it lists runs with the FULL catalog instead). Add the names back to allowed_tools, or edit the steps with machine(action=\"update_phase\").",
		def.Name, strings.Join(gaps, "; "),
	)
}

// --- update_agent ---------------------------------------------------------

type updateAgentTool struct{}

func (updateAgentTool) Name() string             { return "update_agent" }
func (updateAgentTool) SingleFirePerBatch() bool { return true }
func (updateAgentTool) Desc() string {
	return "Update fields on an existing agent the user owns. Only fields you supply are changed; omitted fields stay as-is. Returns the saved agent JSON. Cannot mutate seed agents: use clone_agent first if the user wants to customize a starter."
}
func (updateAgentTool) Params() map[string]ToolParam {
	return agentMutationParams(true)
}
func (updateAgentTool) Run(map[string]any) (string, error) {
	return "", errors.New("update_agent requires a session context")
}
func (updateAgentTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	if sess == nil || sess.Username == "" || sess.DB == nil {
		return "", errors.New("update_agent requires authenticated session")
	}
	if msg := recipeGateRefusal(sess, "update_agent"); msg != "" {
		return "", errors.New(msg)
	}
	id, err := agentTargetArg(args, "update_agent")
	if err != nil {
		return "", err
	}
	// By id or by name, the same resolution agents(action="get") uses. The
	// model reads an agent by name and then names it again here; an id-only
	// lookup turned that into "not found" for an agent it had just been shown.
	// A name two agents answer to is refused with both ids rather than
	// resolved: this rewrites the record, and the wrong one is not undone by
	// a second call.
	existing, ok, err := resolveAgentRef(sess.DB, sess.Username, id)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("agent %q not found by id or name", id)
	}
	if existing.Owner != sess.Username {
		return "", fmt.Errorf("agent %q is not yours: clone it first to customize", id)
	}
	parentID := existing.OwnedBy
	if v, ok := args["owned_by"]; ok && v != nil {
		parentID = strings.TrimSpace(fmt.Sprint(v))
	}
	if msg := subAgentLimitsRefusal(sess.DB, parentID, args); msg != "" {
		return "", errors.New(msg)
	}
	// No editing another agent's sub-agent (see agentFamilyRefusal).
	if msg := agentFamilyRefusal(&existing, sess); msg != "" {
		return "", errors.New(msg)
	}
	// A new parent is a MOVE, the same one the agent menu makes
	// (agent_move.go). Checked here, before anything is written, so a shared
	// agent or one with sub-agents of its own is refused rather than half
	// moved; applied at the save, so its schedules, channels and memory
	// follow it then and not at the next start-up.
	var move *agentMove
	if strings.TrimSpace(parentID) != strings.TrimSpace(existing.OwnedBy) {
		m, err := newAgentMove(sess.DB, sess.Username, existing.ID, parentID)
		if err != nil {
			return "", fmt.Errorf("owned_by: %v. Nothing was saved", err)
		}
		_, m.memorySet = args["keeps_memory"].(bool)
		move = m
	}
	// A live app's own agent changes in Builder's draft of the app, never
	// here: refused before the owner is asked to approve what would be.
	if err := appPartDraftRefusal(existing.Owner, existing.OwningApp, appEditOf(sess), "agent"); err != nil {
		return "", err
	}
	// A change to an agent that already exists asks the owner first, once per
	// agent per session (change_approval.go).
	if sess.ApproveChange != nil {
		if msg := sess.ApproveChange("agent", existing.ID, "Update its settings ("+strings.Join(sortedArgKeys(args, "id"), ", ")+").", ChangeEdit); msg != "" {
			return msg, nil
		}
	}
	// What the agent could do before this update, so the privileges card can
	// tell a grant from a save that merely carried existing powers along.
	before := snapshotPrivileges(sess, existing)
	// The record as it stood, for the ratchet below. AgentRecord is a struct
	// and mergeAgentArgs REPLACES ActionQuotas rather than mutating it, but
	// the map is cloned anyway: a shallow copy that is correct only because of
	// how the far end happens to be written is one refactor from being wrong.
	priorLimits := existing
	priorLimits.ActionQuotas = maps.Clone(existing.ActionQuotas)
	priorFields := agentFieldValues(existing)
	mergeAgentArgs(&existing, args)
	// A guide distilled from one this agent makes changes to is its own work
	// coming back: refused here, where Builder attaches it. (create_agent
	// cannot pair them: a new agent changes no source until its person
	// switches Can make changes on.)
	if v, ok := args["attached_sources"]; ok && v != nil {
		if why := derivedSourceRefusal(sess.Username, existing.AttachedSources); why != "" {
			return "", errors.New("attached_sources refused: " + why)
		}
	}
	// Only rules this call writes: an agent whose stored rules have a stray
	// heading still takes other edits.
	if v, ok := args["rules"]; ok && v != nil {
		if err := rulesProblem(existing.Rules); err != nil {
			return "", err
		}
	}
	// An app's agent is not given every tool by this call: not by
	// allowed_tools ["*"], and not by making an agent that has every tool
	// the app's (a clone of a general agent, say). An app agent that
	// already had them keeps taking other edits.
	if _, setsTools := args["allowed_tools"]; setsTools || existing.OwningApp != priorLimits.OwningApp {
		if msg := appAgentAllToolsRefusal(existing); msg != "" {
			return "", errors.New(msg)
		}
	}
	if move != nil {
		// The move sets the parent when it saves.
		existing.OwnedBy = move.agent.OwnedBy
	}
	// Judged where the agent will stand once saved: notes on an agent moving
	// out to the top level are its own, on one moving under a parent are not.
	landing := existing
	if move != nil {
		landing.OwnedBy = move.parent.ID
	}
	if msg := buildNotesRefusal(sess.DB, landing, args); msg != "" {
		return "", errors.New(msg)
	}
	if _, ok := args["allowed_dispatch_targets"]; ok {
		pinned, err := pinDispatchAgentNames(sess.DB, sess.Username, existing.AllowedDispatchTargets)
		if err != nil {
			return "", err
		}
		existing.AllowedDispatchTargets = pinned
	}
	// An agent may tighten its own ceilings and not raise them. See
	// keepEnforcementTight: the Limits tab calls these ceilings the framework
	// keeps, and this is what makes that true of how they are SET as well as
	// of how they are enforced.
	raised := keepEnforcementTight(priorLimits, &existing)
	// LLM-supplied inline tools commit via the unified store (scoped to this
	// agent) after the record saves — mergeAgentArgs no longer writes them
	// onto the record.
	var inlineTools []TempTool
	if v, ok := args["tools"]; ok && v != nil {
		var msg string
		if inlineTools, msg = resolveToolReferences(sess, agentScopedToolsFromArgs(args)); msg != "" {
			return msg, nil
		}
	}
	// A run another agent sent may not give the agent what that agent may not
	// use (builder_delegation.go). Before anything is written: the auto-copy
	// below commits.
	var granted []string
	if v, ok := args["allowed_tools"]; ok && v != nil {
		granted = existing.AllowedTools
	}
	given := stringSliceFromArgs(args, "give_tools")
	if len(given) > 0 {
		granted = append(append([]string{}, granted...), given...)
	}
	if msg := agentToolsRefusal(sess, inlineTools, granted); msg != "" {
		return msg, nil
	}
	for _, name := range given {
		if _, err := giveToolToAgent(sess.DB, sess.Username, &existing, name); err != nil {
			return "", err
		}
	}
	// Auto-copy session tools into the agent when allowed_tools picks up
	// a name that exists in this session's draft pool — same rule as
	// create_agent. Lets the LLM extend an agent's tool set across the
	// "make a session tool, then add it to my agent" flow without the
	// reference going stale at session end.
	copiedTools := autoCopySessionToolsForAgent(sess, &existing)
	copied := len(copiedTools)
	// A call that changes nothing must SAY so. It used to report
	// AGENT_UPDATED ok and order the turn to end, so a call that re-sent only
	// the name the agent already had read as the whole edit landing: the model
	// stopped, and told the user a description and prompt had changed that
	// were never sent.
	changed := changedAgentFields(priorFields, agentFieldValues(existing))
	if move != nil {
		changed = append(changed, "owned_by")
		sort.Strings(changed)
	}
	if len(changed) == 0 && len(inlineTools) == 0 && copied == 0 && len(raised) == 0 && len(given) == 0 {
		return fmt.Sprintf("NOTHING CHANGED on %q (id=%s): every field this call set already had that value (it set: %s). To change the agent, pass the fields you want changed with their NEW values in the same call, e.g. description, orchestrator_prompt, rules. Nothing was saved, so the edit you meant to make has NOT happened yet; do not report it as done.",
			existing.Name, existing.ID, chFirst(strings.Join(sortedArgKeys(args, "id", "agent"), ", "), "no fields")), nil
	}
	// ["*"] asks for every tool. Said explicitly to the save, which reads a
	// list emptied any other way as no tools (settleAllowedTools).
	if v, ok := args["allowed_tools"]; ok && v != nil && len(existing.AllowedTools) == 0 && asksForEveryTool(stringSliceFromArgs(args, "allowed_tools")) {
		existing.AllowedTools = []string{allToolsMarker}
	}
	var saved AgentRecord
	moveNote := ""
	existing.appEdit = appEditOf(sess)
	if err := appPartDraftRefusal(existing.Owner, existing.OwningApp, existing.appEdit, "agent"); err != nil {
		return "", err
	}
	if move != nil {
		move.agent = existing
		saved, moveNote, err = move.apply()
	} else {
		saved, err = saveAgentAs(sess.DB, existing, agentEditReason(sess, changed))
	}
	if err != nil {
		return "", err
	}
	for _, t := range inlineTools {
		if err := bundleAgentToolByID(sess.DB, sess.Username, saved.ID, t); err != nil {
			Log("[orchestrate.agent_crud] could not scope inline tool %q to agent %q: %v", t.Name, saved.Name, err)
		}
	}
	// If tools[] was in the update, register each in memory so the LLM can
	// dispatch them by name to verify before ending the turn. Same testability
	// principle as create_agent, and the same reason it isn't persisted: the
	// canonical copy is the store row scoped to the target agent, and this
	// handle is only needed for the authoring turn.
	installedDrafts := 0
	for i := range inlineTools {
		t := inlineTools[i]
		sess.RemoveTempTool(t.Name)
		if err := sess.AppendTempTool(&t); err != nil {
			Log("[orchestrate.agent_crud] in-session registration failed for updated tool %q: %v", t.Name, err)
			continue
		}
		installedDrafts++
	}
	verifyHint := ""
	if installedDrafts > 0 {
		verifyHint = fmt.Sprintf(" %d tool(s) on this agent are also installed as drafts in THIS session so you can dispatch them by name to verify.", installedDrafts)
	}
	if copied > 0 {
		verifyHint += fmt.Sprintf(" Auto-copied %d session tool(s) into the agent so it owns its tool dependencies.", copied)
	}
	if moveNote != "" {
		verifyHint += " Moved: " + moveNote
	}
	verifyHint += unresolvedToolsWarning(sess, &saved)
	verifyHint += enforcementNote(raised)
	// An update can widen what an agent may do as easily as a create can —
	// same card, same reason — but only when it actually did (see before).
	emitPrivilegeCard(sess, saved, append(append([]TempTool{}, inlineTools...), copiedTools...), before)
	b := agentEchoJSON(saved)
	// Same check as create: an update is where a tool name goes stale,
	// because the allowlist is rewritten while the tools it references
	// were authored somewhere else.
	// Changed names the fields that actually moved, so the summary the model
	// writes next is of this call and not of what it meant to send.
	done := "DONE: reply with a short summary of what changed and END THE TURN. Do NOT call ask_user, update_agent, or any other tool after this."
	// Only when this call wrote the description, or moved the agent into or
	// out of a family: an edit of anything else is not a time to be told.
	shape := ""
	if slices.Contains(changed, "description") || move != nil {
		shape = descriptionShapeNote(sess.DB, saved)
	}
	family := ""
	// Only where the update made the agent a sub-agent: a later edit of one
	// already got the notes from agents(get) before it was written.
	if move != nil {
		if family = familyNotesHint(sess.DB, saved); family != "" {
			done = familyNotesDone(saved)
		}
	}
	return fmt.Sprintf(
		"AGENT_UPDATED ok. id=%s name=%q. Changed: %s.%s%s %s\n\nSaved record: %s%s",
		saved.ID, saved.Name, chFirst(strings.Join(changed, ", "), "its tools only"), verifyHint, unresolvedToolNote(sess.DB, saved)+promptToolGapNote(sess.DB, saved)+shape, done, b, family,
	), nil
}

// --- clone_agent ----------------------------------------------------------

type cloneAgentTool struct{}

func (cloneAgentTool) Name() string             { return "clone_agent" }
func (cloneAgentTool) SingleFirePerBatch() bool { return true }
func (cloneAgentTool) Desc() string {
	return "Clone an agent the user can see (their own or a seed) into a fresh owned copy. Returns the new agent JSON. Use when the user wants to customize a starter without affecting the original."
}
func (cloneAgentTool) Params() map[string]ToolParam {
	return map[string]ToolParam{
		"id":   {Type: "string", Description: "Source agent id or name."},
		"name": {Type: "string", Description: "Optional new name. Defaults to source name + \" (copy)\"."},
	}
}
func (cloneAgentTool) Run(map[string]any) (string, error) {
	return "", errors.New("clone_agent requires a session context")
}
func (cloneAgentTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	if sess == nil || sess.Username == "" || sess.DB == nil {
		return "", errors.New("clone_agent requires authenticated session")
	}
	id, err := agentTargetArg(args, "clone_agent")
	if err != nil {
		return "", err
	}
	// A clone carries the source's grants, credentials and scoped tools whole,
	// live at once, under a new id that no Block or "all except" list names.
	// From a run another agent sent, that made a copy of an agent the sender
	// was kept from and handed it over (audit of v0.9.757, finding 17).
	// create_agent stays: it is held to the sender's limits and to approval.
	if from, sent := builderDelegator(sess, sess.DB); sent {
		who := delegatorName(from)
		return fmt.Sprintf("NOT DONE: %s sent this job, and a run another agent sent cannot clone an agent: a copy goes live at once with the source's grants, outside %s's limits. Build what is needed with create_agent instead, which is held for the owner's approval, or say in your reply that the owner has to make the copy.", who, who), nil
	}
	newName := strings.TrimSpace(stringArg(args, "name"))
	// LLM-initiated clone preserves the source's OwnedBy (no promotion).
	// Promotion (sub-agent → top-level) is a deliberate user choice
	// available only via the chat UI's Clone button prompt.
	src, ok, err := resolveAgentRef(sess.DB, sess.Username, id)
	if err != nil {
		return "", err
	}
	if ok {
		id = src.ID
	}
	saved, err := cloneAgent(sess.DB, id, sess.Username, newName, false)
	if err != nil {
		return "", err
	}
	// A clone copies the source's grants verbatim, which is exactly the case
	// where they go unexamined — show them.
	emitPrivilegeCard(sess, saved, nil, nil)
	b := agentEchoJSON(saved)
	return fmt.Sprintf(
		"AGENT_CLONED ok. id=%s name=%q. DONE: reply with a short summary of what was cloned and END THE TURN. Do NOT call ask_user, clone_agent, or any other tool after this.\n\nSaved record: %s",
		saved.ID, saved.Name, b,
	), nil
}

// --- delete_agent ---------------------------------------------------------

type deleteAgentTool struct{}

func (deleteAgentTool) Name() string             { return "delete_agent" }
func (deleteAgentTool) SingleFirePerBatch() bool { return true }
func (deleteAgentTool) Desc() string {
	return "Delete an owned agent and all of its sessions. CONFIRM with the user before calling: this is irreversible. Seed agents cannot be deleted."
}
func (deleteAgentTool) Params() map[string]ToolParam {
	return map[string]ToolParam{
		"id": {Type: "string", Description: "Agent id or name to delete (must be owned by the user)."},
	}
}
func (deleteAgentTool) NeedsConfirm() bool { return true }
func (deleteAgentTool) Run(map[string]any) (string, error) {
	return "", errors.New("delete_agent requires a session context")
}
func (deleteAgentTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	if sess == nil || sess.Username == "" || sess.DB == nil {
		return "", errors.New("delete_agent requires authenticated session")
	}
	id, err := agentTargetArg(args, "delete_agent")
	if err != nil {
		return "", err
	}
	// LOCK — an agent may only delete a sub-agent IT owns (target.OwnedBy ==
	// caller). Another agent's sub-agent is off-limits to tools; only its owner
	// or the user (via the dashboard) can remove it. Prevents one agent from
	// deleting another's. The human dashboard path (deleteAgent direct) is
	// unrestricted.
	//
	// An ambiguous name stops here. It used to resolve to whichever same-named
	// agent sorted first, and this is the one call that cannot be taken back.
	target, ok, err := resolveAgentRef(sess.DB, sess.Username, id)
	if err != nil {
		return "", err
	}
	if ok {
		if msg := agentFamilyRefusal(&target, sess); msg != "" {
			return "", errors.New(msg)
		}
		if sess.ApproveChange != nil {
			what := "Delete it."
			if uses := agentUsedBy(sess.DB, sess.Username, target); len(uses) > 0 {
				what += " These run through it and will stop working: " + agentUsesText(uses) + "."
			}
			if msg := sess.ApproveChange("agent", target.ID, what, ChangeDelete); msg != "" {
				return msg, nil
			}
		}
		id = target.ID
	}
	orphaned, err := deleteAgentReporting(sess.DB, id, sess.Username)
	if err != nil {
		return "", err
	}
	noteOrphanedToolMemory(sess.DB, sess.Username, orphaned)
	if len(orphaned) > 0 {
		// The delete took these tools out of EVERY agent's catalog, not just
		// this one's. Say so in the result the model reads, so it can tell the
		// user — a capability that quietly stops existing is the thing that
		// later gets worked around instead of reported.
		out, _ := json.Marshal(map[string]any{
			"deleted":        id,
			"orphaned_tools": orphaned,
			"warning": fmt.Sprintf("%d tool(s) were only carried by this agent and are now callable by NO agent: %s. Their definitions survive in Admin › Orphaned Tools and must be re-homed to work again. Tell the user.",
				len(orphaned), strings.Join(orphaned, ", ")),
		})
		return string(out), nil
	}
	return fmt.Sprintf(`{"deleted":%q}`, id), nil
}

// agentFamilyRefusal gates tool-initiated delete/update of an agent.
//
// An agent may change only its own sub-agents, never another agent's: an agent
// that dispatched Builder (sess.DispatchParentAgentID) gets its own family and
// no other. Builder in a conversation with the user, not dispatched by any
// agent, is the user's hands, so it may change any of their agents, sub-agents
// included; the empty caller used to compare unequal to every owner, which
// left Builder unable to touch a sub-agent the user asked it to change.
//
// Checked before the change question (change_approval.go): it holds whatever
// the person answers, so asking first would be a question whose yes changes
// nothing.
func agentFamilyRefusal(target *AgentRecord, sess *ToolSession) string {
	caller := strings.TrimSpace(sess.DispatchParentAgentID)
	forTheUser := caller == "" && isBuilderAgent(sess.AgentID)
	if target.OwnedBy != "" && target.OwnedBy != caller && !forTheUser {
		return fmt.Sprintf("can't modify %q: it belongs to another agent; only its owner or the user (from the dashboard, or by asking Builder directly) can change it", target.ID)
	}
	return ""
}

// subAgentLimitsRefusal is what setting limits on a sub-agent says: they are
// its parent's, named. "" when the agent is not a sub-agent or the call sets
// no limits.
func subAgentLimitsRefusal(db Database, parentID string, args map[string]any) string {
	if strings.TrimSpace(parentID) == "" {
		return ""
	}
	// Clearing them is not setting them: a call carrying an empty list or a
	// zero asks for what a sub-agent already has.
	var set []string
	if len(actionQuotasFromArgs(args)) > 0 {
		set = append(set, "action_quotas")
	}
	if floatFromArgs(args, "daily_spend_usd") > 0 {
		set = append(set, "daily_spend_usd")
	}
	if len(set) == 0 {
		return ""
	}
	parent := parentID
	if p, ok := loadAgent(db, parentID); ok {
		parent = chFirst(p.Name, p.ID)
	}
	return fmt.Sprintf("%s: a sub-agent has no limits of its own. What it spends and runs counts against its parent's, so set them on %q instead (update_agent on the parent), or leave them out.", strings.Join(set, " and "), parent)
}

// --- shared param + merge helpers -----------------------------------------

// orchestratorPromptParam describes orchestrator_prompt to Builder in the
// outline the agent editor offers (orchestratorPromptSections, the same
// words ✨ Suggest drafts from), so a prompt Builder writes opens in the
// editor's sections rather than as one block above them with every section
// empty. update adds how to change one part without losing the rest.
func orchestratorPromptParam(update bool) string {
	d := "System prompt for the thinking LLM (talks to user, decomposes work, briefs the worker per step, synthesizes), " +
		"written to the agent in the second person (\"You are...\"). Do not list its tools or describe the orchestration machinery: the framework supplies that. " +
		fieldOutline("orchestrator_prompt") +
		"A rule the worker must also keep (it makes the tool calls) belongs in the rules field instead, which both of them read: put each rule in one place, not both. "
	if update {
		d += "To change one part, send the whole prompt back under the same headings, every other section as it was."
	}
	return strings.TrimSpace(d)
}

// agentMutationParams returns the ToolParam schema shared by
// create_agent and update_agent. The includeID flag adds the id
// parameter (required for update, omitted for create).
// ownedByParam describes owned_by. Only an update can move an agent, so only
// update_agent pays for saying what a move does.
func ownedByParam(update bool) string {
	d := "Parent agent ID, making this a sub-agent: deleting the parent cascade-deletes it, and the parent may dispatch to it with no allowed_dispatch_targets entry."
	if update {
		d += " Changing it MOVES the agent (\"\" = top-level again): its schedules and channels go to the parent, and memory it had stays on."
	}
	return d
}

func agentMutationParams(includeID bool) map[string]ToolParam {
	params := map[string]ToolParam{
		"name":                {Type: "string", Description: "Human-readable agent name."},
		"description":         {Type: "string", Description: "What the agent is for, opening with a sentence or two for people: they see its first two lines, and agents routing to it read all of it."},
		"orchestrator_prompt": {Type: "string", Description: orchestratorPromptParam(includeID)},
		"plan_guidance":       {Type: "string", Description: "Optional decomposition-style nudge appended to orchestrator prompt."},
		"rules":               {Type: "string", Description: "Optional standing rules, one per line, applied to every turn. They render above memory and above the persona and win every conflict, so put here the constraints the agent must keep when a turn pulls the other way (\"never state a value you did not see\", \"never message anyone the brief does not name\"); how it works and how it sounds stay in the persona."},
		"allowed_tools": {
			Type:        "array",
			Description: "Explicit allowlist of worker tool names. REQUIRED on create: a deliberate 4-10 tool set, or [\"*\"] for everything. Omit on update to leave it unchanged. An empty stored list runs the default pool (read + network).",
			Items:       &ToolParam{Type: "string"},
		},
		"max_plan_steps":           {Type: "integer", Description: fmt.Sprintf("Optional 1-12. Default %d.", defaultMaxPlanSteps)},
		"max_worker_rounds":        {Type: "integer", Description: fmt.Sprintf("Optional 1-%d. Default %d. Anything under %d is raised to %d.", maxWorkerRoundsCeiling, defaultMaxWorkerRounds, minWorkerRounds, minWorkerRounds)},
		"think_budget":             {Type: "integer", Description: "Max thinking tokens per LLM call; applies only when thinking is on. 0 (default) = deployment default (4096). The admin global budget is a hard ceiling, so this can only LOWER it."},
		"action_quotas":            {Type: "array", Description: "How often one action may run in a rolling 24 hours, as \"action = number\" entries (\"moltbook/create_post = 6\"). Names a grouped tool's action or a whole tool. Enforced by the framework (the call is refused when the allowance is spent), so do NOT also write the limit into the prompt and ask the agent to count for itself. Only successful calls count. Omit for no limit. A sub-agent has none of its own: it counts against its parent's.", Items: &ToolParam{Type: "string"}},
		"daily_spend_usd":          {Type: "number", Description: "What this agent may cost in a rolling 24 hours, in US dollars. 0 (default) = no limit. Crossing it drops the rest of the running turn to the local worker model and declines the next turn until the window frees up. Does nothing where no cost rates are configured. A sub-agent has none of its own: it counts against its parent's."},
		"lead_model":               {Type: "boolean", Description: "When true, MAIN reasoning (plan + synthesis) escalates to the lead/precision LLM; per-step workers stay on the worker model. Ignored when no distinct lead is configured, or when force_private or the Private toggle is on. Default false."},
		"gap_check":                {Type: "boolean", Description: "When true, the runner runs a structural-gap review pass after the plan finishes (research-style quality bar). Default false."},
		"source_check":             {Type: "boolean", Description: "When true, a reply's dates, numbers and names are checked against the pages it read and corrected before delivery. One model call per such reply: for research and news, not chat. Default false."},
		"work_plan":                {Type: "boolean", Description: "When true, the agent gets a TRACKED plan: it commits to a visible checklist, marks each step in progress, closes it with findings or blocks it with a reason, and states anything unfinished in its answer. The checklist survives the turn. Replaces plan_set for that agent. Default false: set it for work with several results that build on each other, leave it off for question-answering."},
		"disable_explicit":         {Type: "boolean", Description: rewriteMemoryToolNames("Turns off Explicit Memory (store_fact / list_facts / forget_fact + the always-in-prompt facts block). For agents that should hold no standing state. Orthogonal to disable_inferred. Default false.")},
		"disable_inferred":         {Type: "boolean", Description: rewriteMemoryToolNames("Turns off Reference Memory: memory_save / memory_search / memory_forget stripped from the catalog, derived chunks excluded from recall. For agents that must answer from authoritative sources only. The per-turn Clean toggle is this switch scoped to one turn. Default false.")},
		"disable_ledger":           {Type: "boolean", Description: "Turns off its ledger; entries are kept. Default false."},
		"keeps_memory":             {Type: "boolean", Description: "Sub-agents only: keeps its own facts and findings between runs, never read by its parent. Default false."},
		"memory_mode":              {Type: "string", Description: rewriteMemoryToolNames("Explicit Memory framing: \"agent\" (default) or \"chatbot\". agent = store_fact holds generalized lessons only; specifics go to Reference Memory via memory_save. chatbot = those PLUS user personalization and conversation-coherence notes. chatbot for conversational agents, agent for task-focused ones. No-op when disable_explicit is true.")},
		"session_recall":            {Type: "string", Enum: []string{"default", "on", "off"}, Description: "Whether the agent finds its earlier sessions with recall ([session] hits, each with a link to the session): \"on\", \"off\", or \"default\", which is on in chatbot memory mode and off in agent mode. On for an assistant people come back to, off for a task specialist."},
		"allow_private_mode":       {Type: "boolean", Description: "Exposes a per-turn Private toggle that drops internet-capability tools. Default false."},
		"force_private":            {Type: "boolean", Description: "Locks the agent into Private mode: every turn drops network-capability tools (web_search, fetch_url, dispatch, ...) regardless of the user toggle, and the toggle is hidden. Overrides allow_private_mode. Default false."},
		"disable_skills":           {Type: "boolean", Description: "Fully suppresses skills: no activation, no prompt addendum, no skill_knowledge chunks, no skill-attached tools. For agents that must faithfully report one source. The per-turn Clean toggle also suppresses skills. Default false."},
		"allowed_skills":           {Type: "array", Description: "The skill IDs this agent may use: a skill applies when a message matches its triggers or description, and only if it is listed here. Empty (default) = none. IDs from skill_def(action=list).", Items: &ToolParam{Type: "string"}},
		"hidden":                   {Type: "boolean", Description: "When true, hidden from other agents' \"Available agents\" block and refused by agents(run), unless a caller lists it in allowed_dispatch_targets. Default false."},
		"cortex":                   {Type: "boolean", Description: "Reads its Cortex: what reached it outside the conversation (schedule reports, monitor wakes, other contacts) rides into every session. Default ON for a top-level agent with no intake form and memory_mode other than \"agent\", OFF otherwise. Pass false for an assistant that should start every session clean."},
		"allowed_dispatch_targets": {Type: "array", Description: "Dispatch allowlist of TARGETS: agent IDs, and pipeline IDs or names. Empty (default) = may call any non-hidden agent and any of the owner's pipelines. Non-empty = ONLY these, hidden or not (the explicit pick wins, so it reaches hidden specialists), and a pipeline not listed is not reachable either.", Items: &ToolParam{Type: "string"}},
		"attached_collections":     {Type: "array", Description: "Document Collection IDs merged into this agent's RAG recall: a curated reference corpus without authoring a skill. Bound at the agent layer, no activation needed. IDs from the Collections surface. Default empty.", Items: &ToolParam{Type: "string"}},
		"attached_sources":         {Type: "array", Description: "Cross-app REFERENCE SOURCES this agent may draw on, each as \"<kind>:<item_id>\". Each attachment mints its own NAMED tools on the agent, shaped by what the source is. \"system:<appliance-id>\", a servitor system, evidence bundle, tool-backed service, or a whole WORKSPACE spanning several: gives search_<name>_knowledge (instant, already-gathered), get_<name>_facts, investigate_<name> (live read-only investigation, slow). \"files:<store-slug>\", a registered FOLDER on this host (log bundles, captures, exports): gives list_<slug> (subfolders/files, newest first), search_<slug> (regex over raw lines, reads .gz, takes an optional subfolder), read_<slug> (a bounded line window around a hit); read-only, so a Private agent keeps them. \"guide:<guide-id>\", a Scribe guide: gives read_<slug>_guide and search_<slug>_guide, plus report_to_<slug>_guide (files what the agent learns into the guide) once Can make changes is on. Any other source gets a named search over its content. Use list_reference_sources for the valid kinds and ids and the tools each item actually mints. A source attached here is READ-ONLY: its tools that make changes (list_reference_sources names them \"with Can make changes\") reach the agent only after the person switches Can make changes on that source's pill in the agent's Sources, which you cannot do. When the agent needs them, tell the person to switch it, and do not tell them the agent can change the source until they have; a source you keep attached keeps the setting they chose. Attach a workspace when the agent needs answers that span code, live state, evidence and services at once; attach a file store when it must ground answers in files somebody else drops there. Default empty.", Items: &ToolParam{Type: "string"}},
		"attached_pipelines":       {Type: "array", Description: "Pipeline IDs (pipeline action=list). Each becomes its own callable tool here (run_<pipeline>), so a saved multi-stage workflow is on hand without the generic pipeline tool. Author the pipeline first. Default empty.", Items: &ToolParam{Type: "string"}},
		"recall_hints":             {Type: "boolean", Description: "Each turn surfaces a short scored list of the agent's OWN knowledge relevant to the message: pointers (title + doc_id for fetch_knowledge_doc), not content. Needs a real corpus. Default false."},
		"triggers":                 {Type: "array", Description: "Words or phrases matched as whole words against each user message (plurals and -ed/-ing endings count), or a glob like *.pdf against attachment names. On a match the host agent gets a per-turn nudge to dispatch HERE first. Author SPECIFIC patterns the domain's questions actually contain (criminal law: \"penal code\", \"felony\", \"sentencing\"), loose ones over-fire and train the host to ignore the hint. Empty = in the catalog, no nudge.", Items: &ToolParam{Type: "string"}},
		"owning_app":               {Type: "string", Description: "The slug of the custom app this agent is written for (its brain): it is listed under \"App agents: <app>\" instead of among the owner's agents, and offered for deletion with the app. Set it for an agent created for an app; leave it empty for one meant for general use. Before creating an agent for an app, check agents(action=\"list\"): an existing agent that fits should be bound with app_def's agent_id instead."},
		"owned_by":                 {Type: "string", Description: ownedByParam(includeID)},
		"build_notes":              {Type: "string", Description: "Top-level only: notes for whoever changes this family next (purpose, binding decisions and why, open items). Never shown to the agent. Rewrite whole; max 3000 chars."},
		"ingest_attachments":       {Type: "boolean", Description: "Extracted text from uploaded documents (PDF/DOCX/text) is ALSO ingested into the agent's knowledge store under topic=\"attachments\", searchable in later sessions. For document-Q&A agents whose uploads are referenced repeatedly. Default false."},
		"think":                    {Type: "string", Description: "Reasoning override: \"on\", \"off\", or \"auto\" (the route decides). Create defaults: top-level \"on\", sub-agents (owned_by set) \"off\"; update keeps the stored value when omitted. \"on\" for planners/synthesizers, \"off\" for lookups, transformers, routers. When effort is set, effort takes precedence and this is ignored."},
		"effort":                   {Type: "string", Description: "Reasoning effort: \"off\", \"low\", \"medium\", \"high\", \"xhigh\" or \"max\"; \"default\" follows the deployment's setting for the model tier. The everyday reasoning control: each model gets its own dial. Takes precedence over think (\"off\" = no reasoning, any other level = reasoning on); an explicit think_budget still wins over it. \"low\" for lookups and routers, \"high\" for hard planning or analysis. Update keeps the stored value when omitted."},
		"intake_form": {
			Type:        "array",
			Description: "Intake form shown on the first turn of every new session (chat input hidden until submitted). Values pack into a markdown user message; file fields upload as attachments (PDF/DOCX text-extracted, images to vision). Each entry: {name, label, type, placeholder, help, required, options, allow_other}. type: \"text\" (default), \"textarea\", \"select\" (one), \"checklist\" (many, comma-joined), \"number\", \"file\", \"button\" (submits immediately with the label as value). options feeds select/checklist/button; allow_other (checklist only) adds an \"Other:\" free-text row. Omit for chat-first agents.",
			Items:       &ToolParam{Type: "object"},
		},
		"tools": {
			Type:        "array",
			Description: "Agent-scoped tools that auto-load whenever this agent runs: bespoke shell/api tools for THIS agent's job, kept out of the user-wide pool. A tool name is one tool across all your agents: reusing a name another agent's tool already has shares that tool, and a different definition under it is refused, so give a new tool a new name. Each entry a TempTool: {name, description, params, mode (\"shell\"|\"api\"), command_template, body_template, credential, method}. An entry with only a name (and mode/description, as agents get lists them) attaches that existing tool of yours unchanged. Listing adds: a tool left out stays on the agent. Do NOT also list these in allowed_tools; they attach automatically. For a multi-stage workflow use attached_pipelines instead.",
			Items:       &ToolParam{Type: "object"},
		},
		// exposed / public_name are intentionally OMITTED here — they're
		// admin-only overrides set via the agent editor. Keeping them out
		// of the LLM-facing CRUD surface stops a self-managing agent from
		// accidentally publishing or rebranding itself.
	}
	if includeID {
		params["id"] = ToolParam{Type: "string", Description: "Agent id or name (from agents(action=\"list\"))."}
		params["give_tools"] = ToolParam{Type: "array", Items: &ToolParam{Type: "string"},
			Description: "Tools to add, keeping the ones it has. Use this, not allowed_tools, to add a tool."}
		// Update only: the catalog's budget is tight, and filing an agent is
		// a second step after it exists.
		params["category"] = ToolParam{Type: "string", Description: "Top-level only: picker heading shared with related agents (\"Markets\", \"Shopping\", \"Gaming\", \"Medical\"); \"\" clears."}
	}
	return params
}

// agentEchoJSON renders the "Saved record:" blob that create/update/clone hand
// back to the authoring LLM, trimmed to the fields those tools can actually
// WRITE (agentMutationParams) plus the id.
//
// The full record also carries owner-only deployment state — disabled_credentials,
// disabled_pipelines, disabled_persistent_tools, guardrail_*, exposure, machine.
// The model can neither set those nor tell current from stale, and echoing them
// invites a confident misreading: a per-agent credential opt-out left over from
// before that credential was secured read back as a live misconfiguration, and
// got reported to the user as a bug in the agent the model had just edited.
// Show back only what the call could have changed.
func agentEchoJSON(rec AgentRecord) string {
	b, err := json.Marshal(rec)
	if err != nil {
		return "{}"
	}
	var all map[string]any
	if err := json.Unmarshal(b, &all); err != nil {
		return string(b)
	}
	writable := agentMutationParams(true)
	out := make(map[string]any, len(writable))
	for k := range writable {
		if v, ok := all[k]; ok {
			out[k] = v
		}
	}
	trimmed, err := json.Marshal(out)
	if err != nil {
		return string(b)
	}
	return string(trimmed)
}

// agentRecordFromArgs builds an AgentRecord from tool args. Used by
// create_agent (fresh record). update_agent uses mergeAgentArgs
// instead so omitted fields stay as-is.
// newAgentReadsCortex is whether an agent created without saying decides to
// read its Cortex: on for a chat assistant, off for a specialist. The agent
// wizard draws the same line (wizard_kinds): a conversational agent resumes
// a standing thread, so what reached it between sessions is in front of it;
// a focused agent for one job starts each run clean. A sub-agent, an agent
// with an intake form, and one whose memory is framed for lessons rather
// than people are the focused kind; everything else Builder makes is a
// chat assistant.
func newAgentReadsCortex(rec AgentRecord) bool {
	if strings.TrimSpace(rec.OwnedBy) != "" || len(rec.IntakeForm) > 0 {
		return false
	}
	return !memoryForAJob(rec.MemoryMode)
}

func agentRecordFromArgs(args map[string]any) AgentRecord {
	rec := AgentRecord{
		Name:               strings.TrimSpace(stringArg(args, "name")),
		Description:        strings.TrimSpace(stringArg(args, "description")),
		OrchestratorPrompt: stringArg(args, "orchestrator_prompt"),
		PlanGuidance:       stringArg(args, "plan_guidance"),
		Rules:              strings.TrimSpace(stringArg(args, "rules")),
		AllowedTools:       stringSliceFromArgs(args, "allowed_tools"),
		MaxPlanSteps:       intFromArgs(args, "max_plan_steps"),
		MaxWorkerRounds:    intFromArgs(args, "max_worker_rounds"),
		ThinkBudget:        intFromArgs(args, "think_budget"),
		ActionQuotas:       actionQuotasFromArgs(args),
		DailySpendUSD:      floatFromArgs(args, "daily_spend_usd"),
		IntakeForm:         intakeFormFromArgs(args),
		// Tools deliberately NOT set: LLM-supplied inline tools commit to the
		// unified store scoped to the agent (see create_agent, post-save) —
		// the record no longer embeds tool copies.
		// The hook set a new agent starts on. Inert until a guardrail is
		// authored (resolveGuardrailHooks returns nil with no rules), so this
		// costs a brand-new agent nothing — it just decides what happens the
		// first time someone writes a rule.
		GuardrailHooks: defaultNewAgentGuardrailHooks(),
		// Inert until a rule is authored, like the hooks above — this only
		// decides what happens the first time a check cannot reach a verdict.
		GuardrailFailClosed: defaultNewAgentFailClosed,
	}
	if v, ok := args["gap_check"].(bool); ok {
		rec.GapCheck = v
	}
	if v, ok := args["source_check"].(bool); ok {
		rec.SourceCheck = v
	}
	if v, ok := args["work_plan"].(bool); ok {
		rec.WorkPlan = v
	}
	if v, ok := args["disable_explicit"].(bool); ok {
		rec.DisableExplicit = v
	}
	if v, ok := args["disable_inferred"].(bool); ok {
		rec.DisableInferred = v
	}
	if v, ok := args["disable_ledger"].(bool); ok {
		rec.DisableLedger = v
	}
	if v, ok := args["keeps_memory"].(bool); ok {
		rec.KeepsMemory = v
	}
	if v := strings.TrimSpace(stringArg(args, "memory_mode")); v != "" {
		rec.MemoryMode = v
	}
	if v, ok := args["session_recall"].(string); ok {
		rec.SessionRecall = normalizeSessionRecall(v)
	}
	if v, ok := args["allow_private_mode"].(bool); ok {
		rec.AllowPrivateMode = v
	}
	if v, ok := args["force_private"].(bool); ok {
		rec.ForcePrivate = v
	}
	if v, ok := args["lead_model"].(bool); ok {
		rec.LeadModel = v
	}
	if v, ok := args["disable_skills"].(bool); ok {
		rec.DisableSkills = v
	}
	if _, ok := args["allowed_skills"]; ok {
		rec.AllowedSkills = stringSliceFromArgs(args, "allowed_skills")
	}
	if v, ok := args["hidden"].(bool); ok {
		rec.Hidden = v
	}
	if v, ok := args["cortex"].(bool); ok {
		rec.Cortex = v
	}
	if v, ok := args["recall_hints"].(bool); ok {
		rec.RecallHints = v
	}
	if _, ok := args["allowed_dispatch_targets"]; ok {
		rec.AllowedDispatchTargets = stringSliceFromArgs(args, "allowed_dispatch_targets")
	}
	if _, ok := args["attached_collections"]; ok {
		rec.AttachedCollections = stringSliceFromArgs(args, "attached_collections")
	}
	if _, ok := args["attached_sources"]; ok {
		// Builder names sources as strings, which cannot say "Can make
		// changes": a source it keeps attached keeps the person's setting.
		rec.AttachedSources = keepSourceWrites(referenceSelectionsFromArgs(args, "attached_sources"), rec.AttachedSources)
	}
	if _, ok := args["attached_pipelines"]; ok {
		rec.AttachedPipelines = stringSliceFromArgs(args, "attached_pipelines")
	}
	if _, ok := args["triggers"]; ok {
		rec.Triggers = stringSliceFromArgs(args, "triggers")
	}
	if v, ok := args["owned_by"]; ok && v != nil {
		rec.OwnedBy = strings.TrimSpace(fmt.Sprint(v))
	}
	if v, ok := args["build_notes"]; ok && v != nil {
		rec.BuildNotes = strings.TrimSpace(fmt.Sprint(v))
	}
	if v, ok := args["category"]; ok && v != nil {
		rec.Category = strings.Join(strings.Fields(fmt.Sprint(v)), " ")
	}
	if v, ok := args["owning_app"]; ok && v != nil {
		rec.OwningApp = slugify(fmt.Sprint(v))
	}
	if v, ok := args["ingest_attachments"].(bool); ok {
		rec.IngestAttachments = v
	}
	// Think tri-state on CREATE: explicit value wins; otherwise pick
	// the right default based on the agent's role. Top-level agents are
	// usually conversational / planning surfaces that benefit from
	// reasoning; sub-agents are usually fast focused specialists where
	// reasoning adds latency without improving the answer. Author can
	// override either default by passing think explicitly.
	rec.Think = parseThinkArg(args, rec.OwnedBy != "")
	if level, ok := parseEffortArg(args); ok {
		rec.Effort = level
		rec.Think = thinkForEffort(level, rec.Think)
	}
	return rec
}

// parseEffortArg reads the "effort" arg. ok is false when the arg is absent,
// null or not a level, so a typo leaves the stored value alone rather than
// quietly clearing it; "default" / "auto" / "" clear it on purpose.
func parseEffortArg(args map[string]any) (level string, ok bool) {
	v, present := args["effort"]
	if !present || v == nil {
		return "", false
	}
	l := strings.ToLower(strings.TrimSpace(fmt.Sprint(v)))
	switch l {
	case "default", "auto", "":
		return "", true
	}
	if effort.Norm(l) != "" {
		return l, true
	}
	return "", false
}

// thinkForEffort is the Think value that agrees with an effort level, so the
// stored record reads the same as it runs (see AgentRecord.thinkMode). No
// level keeps whatever think was.
func thinkForEffort(level, think string) string {
	switch level {
	case "off":
		return "off"
	case "":
		return think
	}
	return "on"
}

// parseThinkArg reads the "think" arg as a tri-state ("on" / "off" /
// "auto") and returns the canonical string to store on the record.
// When the arg is missing, returns the default for the agent's role:
// sub-agents (isSubAgent=true) default to "off"; top-level agents
// default to "on". Returns "" only for explicit "auto" — the empty
// string is the "let the route decide" signal at the call site.
func parseThinkArg(args map[string]any, isSubAgent bool) string {
	v, ok := args["think"]
	if !ok || v == nil {
		if isSubAgent {
			return "off"
		}
		return "on"
	}
	switch strings.ToLower(strings.TrimSpace(fmt.Sprint(v))) {
	case "on", "true", "yes", "1":
		return "on"
	case "off", "false", "no", "0":
		return "off"
	case "auto", "":
		return ""
	}
	if isSubAgent {
		return "off"
	}
	return "on"
}

// mergeAgentArgs overlays only the fields present in args onto rec.
// Used by update_agent so callers can patch one field at a time.
//
// Presence semantics (uniform across scalar, slice, and object fields):
// an OMITTED key or an explicit `null` value is a no-op — the stored
// value is left untouched. This honors update_agent's contract ("only
// fields you supply are changed") even when a model re-emits the schema
// and fills unchanged fields with null. An explicit EMPTY value ([] for
// slices, "" for strings) is an intentional clear and IS applied. The
// `v != nil` guard on every block is what draws that line — without it a
// stray `"allowed_tools": null` from the LLM silently wiped an agent's
// tool grant, collapsing it to the default pool.
func mergeAgentArgs(rec *AgentRecord, args map[string]any) {
	if v, ok := args["name"]; ok && v != nil {
		rec.Name = strings.TrimSpace(fmt.Sprint(v))
	}
	if v, ok := args["description"]; ok && v != nil {
		rec.Description = strings.TrimSpace(fmt.Sprint(v))
	}
	if v, ok := args["orchestrator_prompt"]; ok && v != nil {
		rec.OrchestratorPrompt = fmt.Sprint(v)
	}
	if v, ok := args["plan_guidance"]; ok && v != nil {
		rec.PlanGuidance = fmt.Sprint(v)
	}
	if v, ok := args["rules"]; ok && v != nil {
		rec.Rules = strings.TrimSpace(fmt.Sprint(v))
	}
	if v, ok := args["allowed_tools"]; ok && v != nil {
		rec.AllowedTools = normalizeAllowedTools(stringSliceFromArgs(args, "allowed_tools"))
	}
	if v, ok := args["max_plan_steps"]; ok && v != nil {
		rec.MaxPlanSteps = coerceInt(v)
	}
	if v, ok := args["max_worker_rounds"]; ok && v != nil {
		rec.MaxWorkerRounds = coerceInt(v)
	}
	if v, ok := args["think_budget"]; ok && v != nil {
		rec.ThinkBudget = coerceInt(v)
	}
	if v, ok := args["action_quotas"]; ok && v != nil {
		rec.ActionQuotas = actionQuotasFromArgs(args)
	}
	if v, ok := args["daily_spend_usd"]; ok && v != nil {
		rec.DailySpendUSD = floatFromArgs(args, "daily_spend_usd")
	}
	if v, ok := args["gap_check"].(bool); ok {
		rec.GapCheck = v
	}
	if v, ok := args["source_check"].(bool); ok {
		rec.SourceCheck = v
	}
	if v, ok := args["work_plan"].(bool); ok {
		rec.WorkPlan = v
	}
	if v, ok := args["disable_explicit"].(bool); ok {
		rec.DisableExplicit = v
	}
	if v, ok := args["capture_prompt"].(bool); ok {
		rec.CapturePrompt = v
	}
	if v, ok := args["disable_inferred"].(bool); ok {
		rec.DisableInferred = v
	}
	if v, ok := args["disable_ledger"].(bool); ok {
		rec.DisableLedger = v
	}
	if v, ok := args["keeps_memory"].(bool); ok {
		rec.KeepsMemory = v
	}
	if v := strings.TrimSpace(stringArg(args, "memory_mode")); v != "" {
		rec.MemoryMode = v
	}
	if v, ok := args["session_recall"].(string); ok {
		rec.SessionRecall = normalizeSessionRecall(v)
	}
	if v, ok := args["allow_private_mode"].(bool); ok {
		rec.AllowPrivateMode = v
	}
	if v, ok := args["force_private"].(bool); ok {
		rec.ForcePrivate = v
	}
	if v, ok := args["lead_model"].(bool); ok {
		rec.LeadModel = v
	}
	if v, ok := args["disable_skills"].(bool); ok {
		rec.DisableSkills = v
	}
	if v, ok := args["allowed_skills"]; ok && v != nil {
		rec.AllowedSkills = stringSliceFromArgs(args, "allowed_skills")
	}
	if v, ok := args["hidden"].(bool); ok {
		rec.Hidden = v
	}
	if v, ok := args["cortex"].(bool); ok {
		rec.Cortex = v
	}
	if v, ok := args["recall_hints"].(bool); ok {
		rec.RecallHints = v
	}
	if v, ok := args["allowed_dispatch_targets"]; ok && v != nil {
		rec.AllowedDispatchTargets = stringSliceFromArgs(args, "allowed_dispatch_targets")
	}
	if v, ok := args["attached_collections"]; ok && v != nil {
		rec.AttachedCollections = stringSliceFromArgs(args, "attached_collections")
	}
	if v, ok := args["attached_sources"]; ok && v != nil {
		// Builder names sources as strings, which cannot say "Can make
		// changes": a source it keeps attached keeps the person's setting.
		rec.AttachedSources = keepSourceWrites(referenceSelectionsFromArgs(args, "attached_sources"), rec.AttachedSources)
	}
	if v, ok := args["attached_pipelines"]; ok && v != nil {
		rec.AttachedPipelines = stringSliceFromArgs(args, "attached_pipelines")
	}
	if v, ok := args["triggers"]; ok && v != nil {
		rec.Triggers = stringSliceFromArgs(args, "triggers")
	}
	if v, ok := args["owned_by"]; ok && v != nil {
		rec.OwnedBy = strings.TrimSpace(fmt.Sprint(v))
	}
	if v, ok := args["build_notes"]; ok && v != nil {
		rec.BuildNotes = strings.TrimSpace(fmt.Sprint(v))
	}
	if v, ok := args["category"]; ok && v != nil {
		rec.Category = strings.Join(strings.Fields(fmt.Sprint(v)), " ")
	}
	if v, ok := args["owning_app"]; ok && v != nil {
		rec.OwningApp = slugify(fmt.Sprint(v))
	}
	if v, ok := args["ingest_attachments"].(bool); ok {
		rec.IngestAttachments = v
	}
	// Think on UPDATE: only touch when the caller passed think
	// explicitly and non-null. Omitted OR null = preserve whatever's
	// stored (the author's last decision). "auto" still flips to nil —
	// that's the explicit "go back to route default" intent.
	if v, ok := args["think"]; ok && v != nil {
		rec.Think = parseThinkArg(args, rec.OwnedBy != "")
	}
	// Effort after think, so a call passing both ends with the effort's
	// answer: the level already says whether to reason.
	if level, ok := parseEffortArg(args); ok {
		rec.Effort = level
		rec.Think = thinkForEffort(level, rec.Think)
	}
	if v, ok := args["intake_form"]; ok && v != nil {
		rec.IntakeForm = intakeFormFromArgs(args)
	}
	// "tools" deliberately NOT merged onto the record: inline tools commit to
	// the unified store scoped to the agent (see update_agent, post-save).
}

// agentScopedToolsFromArgs coerces the LLM-supplied `tools` array
// into []TempTool. Round-trips through JSON so loose typing on the
// LLM side gets normalized to the strict struct shape. Bad entries
// (missing name, etc.) get logged and skipped; the rest still save.
func agentScopedToolsFromArgs(args map[string]any) []TempTool {
	raw, ok := args["tools"]
	if !ok || raw == nil {
		return nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		Log("[orchestrate.agent_crud] tools marshal failed: %v", err)
		return nil
	}
	var tools []TempTool
	if err := json.Unmarshal(data, &tools); err != nil {
		Log("[orchestrate.agent_crud] tools unmarshal failed: %v", err)
		return nil
	}
	// Drop entries without a name — they'd fail AppendTempTool at
	// load time anyway and leaving them in pollutes the record.
	out := make([]TempTool, 0, len(tools))
	for _, t := range tools {
		t.Name = strings.TrimSpace(t.Name)
		if t.Name == "" {
			continue
		}
		out = append(out, t)
	}
	return out
}

// isToolReference reports whether a tools[] entry names a tool without
// defining one: nothing set beyond name, mode and description, the shape
// agents(action="get") lists an agent's tools in. A model that edits that list
// and sends it back means "this agent has these tools", not "replace each with
// an empty definition".
func isToolReference(t TempTool) bool {
	t.Name, t.Mode, t.Description = "", "", ""
	return reflect.DeepEqual(t, TempTool{})
}

// resolveToolReferences swaps each name-only tools[] entry for the definition
// it names: the owner's stored tool, else one drafted in this session. Bundled
// unchanged, the tool only gains the agent in its scope, so nothing asks to
// replace it. A name that names no such tool is refused, since there is
// nothing to attach and an empty definition is never what was meant.
func resolveToolReferences(sess *ToolSession, tools []TempTool) ([]TempTool, string) {
	for i, t := range tools {
		if !isToolReference(t) {
			continue
		}
		if p, ok := UserToolByName(sess.DB, sess.Username, t.Name); ok {
			tools[i] = p.Tool
			continue
		}
		if d := sess.LookupTempTool(t.Name); d != nil {
			tools[i] = *d
			continue
		}
		return nil, fmt.Sprintf("NOT DONE: tools entry %q has no definition and you have no tool by that name to attach. An entry with only a name attaches an existing tool of yours unchanged; a new tool needs its definition (command_template, or url_template and credential). A built-in tool goes in allowed_tools instead.", t.Name)
	}
	return tools, ""
}

// intakeFormFromArgs coerces the LLM-supplied intake_form payload
// into an IntakeFormSpec. Accepts three shapes (mirrors
// IntakeFormSpec.UnmarshalJSON):
//
//   - []any (the natural shape: an array of {name, label, type, ...}
//     objects). Each object is JSON-roundtripped through IntakeField
//     so the LLM's loose typing gets normalized.
//   - string (JSON text containing the array). Some models pass the
//     whole spec as a string when they're unsure of nested schema.
//   - nil / missing → empty form.
//
// Any conversion failure is logged and treated as "no intake form"
// so a malformed payload doesn't break the create/update call.
func intakeFormFromArgs(args map[string]any) IntakeFormSpec {
	raw, ok := args["intake_form"]
	if !ok || raw == nil {
		return nil
	}
	// Roundtrip through JSON so IntakeFormSpec.UnmarshalJSON handles
	// the shape variants uniformly. Cheap; the form is small.
	data, err := json.Marshal(raw)
	if err != nil {
		Log("[orchestrate.agent_crud] intake_form marshal failed: %v", err)
		return nil
	}
	var spec IntakeFormSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		preview := string(data)
		preview = textutil.Clip(preview, 200)
		Log("[orchestrate.agent_crud] intake_form unmarshal failed: %v (raw=%s)", err, preview)
		return nil
	}
	return spec
}

// stringArg is a defensive fmt.Sprint that tolerates non-string
// values (numbers, bools) the LLM occasionally emits even when the
// schema asks for string.
func stringArg(args map[string]any, key string) string {
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func stringSliceFromArgs(args map[string]any, key string) []string {
	v, ok := args[key]
	if !ok || v == nil {
		return nil
	}
	switch s := v.(type) {
	case []string:
		out := make([]string, 0, len(s))
		for _, x := range s {
			if t := strings.TrimSpace(x); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(s))
		for _, x := range s {
			switch e := x.(type) {
			case string:
				if t := strings.TrimSpace(e); t != "" {
					out = append(out, t)
				}
			case map[string]any:
				// Object-shaped elements — smaller models emit options as
				// {label}/{value}/{name} objects (mirroring SelectOption /
				// IntakeField shapes they see elsewhere). Silently dropping
				// them rendered "the multi-select never populates": the step
				// showed checkboxes' worth of nothing. Take the first
				// conventional key that yields text.
				for _, k := range []string{"label", "value", "name", "option", "text"} {
					if t := strings.TrimSpace(stringArg(e, k)); t != "" {
						out = append(out, t)
						break
					}
				}
			default:
				// Numbers etc. — render as text rather than vanish.
				if t := strings.TrimSpace(fmt.Sprintf("%v", x)); t != "" && t != "<nil>" {
					out = append(out, t)
				}
			}
		}
		return out
	case string:
		// LLM fallback shapes: smaller models occasionally emit the
		// array as a JSON-encoded string ('["a","b"]') or as a
		// comma-separated string ("a, b, c"). Both render as a plain
		// textarea when we return nil; the user perceives this as
		// "the multi-select didn't show." Coerce here so the array
		// reaches the renderer regardless of the wrapping shape.
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			return nil
		}
		// Try JSON array first, forgiving a trailing comma.
		if strings.HasPrefix(trimmed, "[") {
			if arr, ok := looseJSONList(trimmed); ok {
				out := make([]string, 0, len(arr))
				for _, x := range arr {
					if str, ok := x.(string); ok {
						if t := strings.TrimSpace(str); t != "" {
							out = append(out, t)
						}
					}
				}
				if len(out) > 0 {
					return out
				}
			}
		}
		// Fall back to comma-separated. A list in brackets that is still not
		// JSON (['a', 'b'], or one with a quote left open) is split the same
		// way without its brackets, and each item without the quotes around
		// it: they are the list's punctuation, not the choice.
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			trimmed = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
		}
		if strings.Contains(trimmed, ",") {
			parts := strings.Split(trimmed, ",")
			out := make([]string, 0, len(parts))
			for _, p := range parts {
				if t := unquoteItem(strings.TrimSpace(p)); t != "" {
					out = append(out, t)
				}
			}
			if len(out) > 0 {
				return out
			}
		}
		// Single value — wrap in a one-element slice.
		return []string{trimmed}
	}
	return nil
}

// unquoteItem takes the quotes off one item of a list written by hand: a
// matching pair of " or ' around it.
func unquoteItem(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func intFromArgs(args map[string]any, key string) int {
	v, ok := args[key]
	if !ok || v == nil {
		return 0
	}
	return coerceInt(v)
}

func coerceInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case string:
		out := 0
		started := false
		for _, c := range n {
			if c < '0' || c > '9' {
				if started {
					return out
				}
				continue
			}
			out = out*10 + int(c-'0')
			started = true
		}
		if started {
			return out
		}
	}
	return 0
}

// actionQuotasFromArgs reads the per-action allowances an authoring call
// supplied, accepting the "action = N" entries a person writes and the object
// a program would send. Entries that name no action or no positive number are
// dropped rather than guessed at.
func actionQuotasFromArgs(args map[string]any) ActionQuotaMap {
	out := ActionQuotaMap{}
	switch v := args["action_quotas"].(type) {
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				if name, n, ok := parseActionQuotaLine(s); ok {
					out[name] = n
				}
			}
		}
	case map[string]any:
		for k, raw := range v {
			if n := coerceInt(raw); n > 0 && strings.TrimSpace(k) != "" {
				out[strings.TrimSpace(k)] = n
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// floatFromArgs reads a number an LLM may have sent as a string.
func floatFromArgs(args map[string]any, key string) float64 {
	switch v := args[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return f
		}
	}
	return 0
}

// sortedArgKeys names the fields a call sets, minus skip, for a one-line
// summary of what it would change.
func sortedArgKeys(args map[string]any, skip ...string) []string {
	out := make([]string, 0, len(args))
	for k := range args {
		if !slices.Contains(skip, k) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// agentTargetArg reads which agent an update/clone/delete call names: id, or
// agent, which is what agents() and add_tool call the same thing.
//
// Read with stringArg, never fmt.Sprint: a missing key Sprints as "<nil>", which
// is not empty, so the required check passed and "<nil>" was looked up as an
// agent's NAME. The model was told agent "<nil>" did not exist, could not see
// that it had passed nothing, and spent a session theorising about authoring
// focus instead of adding the id.
func agentTargetArg(args map[string]any, tool string) (string, error) {
	id := strings.TrimSpace(firstNonBlank(stringArg(args, "id"), stringArg(args, "agent")))
	if id == "" {
		return "", fmt.Errorf("%s needs id: the agent's id or exact name, e.g. id=\"TechHelper\" (agents(action=\"list\") shows them). It does not act on whatever agent you last opened. Nothing was changed", tool)
	}
	return id, nil
}

// agentFieldValues is a record's fields by their JSON names, for telling which
// ones an update moved. Updated is left out: the save stamps it whatever else
// happened.
func agentFieldValues(a AgentRecord) map[string]string {
	raw, err := json.Marshal(a)
	if err != nil {
		return nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if k != "updated" {
			out[k] = string(v)
		}
	}
	return out
}

// changedAgentFields lists the fields whose values differ, sorted.
func changedAgentFields(before, after map[string]string) []string {
	var out []string
	for k, v := range after {
		if before[k] != v {
			out = append(out, k)
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// agentEditReason is what an agent's edit of another agent files in that
// agent's version history: which agent made it and the fields it changed.
// Without it the edit read "update", like most of the owner's own changes,
// and the history could not say an agent had done it (the Security page's
// Activity tab, Changes to it).
func agentEditReason(sess *ToolSession, changed []string) string {
	who := "an agent"
	if sess != nil && strings.TrimSpace(sess.AgentID) != "" {
		who = sess.AgentID
		if a, ok := loadAgent(sess.DB, sess.AgentID); ok {
			who = chFirst(a.Name, a.ID)
		}
	}
	reason := "edited by " + who
	if len(changed) > 0 {
		reason += ": " + strings.Join(changed, ", ")
	}
	return reason
}

// appEditOf is what sess's agent is when it may change an app's agent:
// "Builder", or "" for any other (AgentRecord.appEdit).
func appEditOf(sess *ToolSession) string {
	if sess != nil && isBuilderAgent(sess.AgentID) {
		return "Builder"
	}
	return ""
}

// appEditOfTurn is appEditOf for a chat turn: "Builder" for Builder's.
func appEditOfTurn(t *chatTurn) string {
	if t != nil && isBuilderAgent(t.agent.ID) {
		return "Builder"
	}
	return ""
}
