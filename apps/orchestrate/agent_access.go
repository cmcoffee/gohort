// What an agent can actually do, in one place, for the person who granted it.
//
// The pieces existed and none of them answered the question. The privileges
// card (privilege_card.go) classifies the toolset well, but it is emitted into
// the conversation at the moment an authoring tool changes an agent, so it is a
// receipt printed once rather than a standing answer — and its own header says
// why that matters: "the build happened in one place and its consequences were
// reviewed in another, and the common path was to never review them at all".
// The editor shows the inputs (an allowlist here, a dispatch policy there, a
// credential picker below) and never composes them.
//
// And nothing computed REACH. Every surface describes an agent in isolation,
// while the larger number is who else it can hand work to: an agent held to
// web_search that can dispatch to six others effectively holds what those six
// hold. That is the half this file adds.
//
// THE HONESTY RULE, which this surface lives or dies by. Two registers:
//
//   - EXACT, because the record determines it: the allowlist, the dispatch
//     policy and who it resolves to, the capability flags, the unattended
//     policy per tool.
//   - NAMED BUT NOT ENUMERATED: credential-backed tools, custom tools,
//     app-provided tools and MCP tools are assembled per session, which is why
//     effectiveExtraToolsets is prose rather than a list. A view that presents
//     an incomplete list as complete is worse than one that says so — the same
//     argument that file already makes for the model's own introspection.

package orchestrate

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/sandbox"
)

// agentReachRow is one thing this agent can hand work to.
type agentReachRow struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
	Kind string `json:"kind"`
	Adds string `json:"adds"`
}

// handoffRow is one row of the Delegation tab's table of rulings: an agent
// this one has a ruling about, what it would add, what a handoff to it does
// now and why, and the ruling, changed in place.
//
// Only the agents ruled on, not every agent it can reach: the whole fleet
// listed beside a handful of decisions buried the decisions. A row arrives
// when the owner adds one here or answers Always allow, and leaves on Clear.
type handoffRow struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Adds string `json:"adds"`
	// Now is what a handoff to it does right now, and why.
	Now string `json:"now"`
	// Policy is this agent's own ruling (allow, ask or block). A yes saved
	// before the ruling was the one record shows as allow, because the gate
	// honours it as one.
	Policy string `json:"_policy"`
	widens bool
}

// agentHandoffs is caller's rulings on agents its policy reaches, the ones
// that add the most first.
func agentHandoffs(udb Database, user string, caller AgentRecord) []handoffRow {
	out := []handoffRow{}
	entries := ListDelegationPolicies(RootDB, user)
	for _, target := range listAgents(udb, user) {
		if !dispatchReachable(caller, target) || ownSubAgent(caller, target) {
			continue
		}
		own, owned := delegationDecisionIn(entries, caller.ID, target, "")
		_, granted := findToolGrant(udb, dispatchGrantScope(caller.ID), "agents", target.ID)
		if !owned && !granted {
			continue
		}
		row := handoffRow{ID: target.ID, Name: target.Name, Adds: dispatchEscalationNote(caller, target), Policy: own}
		if !owned {
			row.Policy = PolicyAllow
		}
		row.widens = row.Adds != ""
		if !row.widens {
			row.Adds = "nothing this agent does not already have"
		}
		row.Now = handoffNow(udb, user, caller, target, entries, owned)
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].widens != out[j].widens {
			return out[i].widens
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

// handoffNow says what handing target work does right now, and why: the same
// answer the gate acts on, from the rulings and edgeApproval.
func handoffNow(udb Database, user string, caller, target AgentRecord, entries []PolicyEntry, owned bool) string {
	policy, decided := delegationDecisionIn(entries, caller.ID, target, "")
	whose := "your ruling"
	if !decided {
		policy, decided = delegationDecisionIn(entries, "", target, "")
		whose = "your ruling for every agent"
	}
	if decided && policy == PolicyBlock {
		return "Never: " + whose
	}
	if decided && policy == PolicyAsk {
		return "Asks you every time: " + whose
	}
	switch edgeApproval(udb, user, caller, target) {
	case edgeListed:
		return "Runs: on its dispatch list"
	case edgeGranted:
		return "Runs: you allowed it"
	case edgeAsks:
		return "Asks you the first time: its tool list is narrowed"
	}
	if owned {
		return "Runs: your ruling"
	}
	return "Runs: its tool list is not narrowed, so it does not ask"
}

// dispatchReachable answers whether the caller's POLICY reaches target, by the
// same rules agentsRunGate enforces one refusal at a time.
//
// Policy, not "may this call happen right now". The difference is the user's
// per-target Block, which this deliberately does NOT read: the permissions page
// asks this before recording a decision about a target, and a Block is a
// decision recorded there. Folding it in would mean the control that sets a
// Block refuses to unset it - the control that deletes itself, for the fourth
// time in this codebase. A caller that wants ACTUAL reach asks this and then
// asks targetAcceptsDispatch; see agentReach.
//
// A MIRROR otherwise, and the drift that implies is real: the gate must keep
// its own branches because each one writes a different refusal for the model to
// act on, while a listing needs one predicate. The matrix test beside this is
// what holds them together — if the gate grows a rule, that test is where the
// disagreement shows up.
func dispatchReachable(caller, target AgentRecord) bool {
	if target.ID == caller.ID {
		return false
	}
	// An app's own agent is reached only by the other agents of its app.
	if appOwnedAgent(target) && !sameAppAgent(caller, target) {
		return false
	}
	// A parent always reaches its own sub-agents (ownSubAgent), whatever the
	// policy says about the rest of the fleet. Checked first, as the gate does.
	if ownSubAgent(caller, target) {
		return true
	}
	// Allow none stops every OTHER agent. Builder is the one exception, through
	// its own grant, exactly as in the gate.
	if effectiveDispatchMode(caller) == dispatchNone && !(isBuilderAgent(target.ID) && builderDispatchAllowed(caller)) {
		return false
	}
	// The agent being CALLED gets a say. Asked before the caller's remaining
	// policy because it cannot be widened by it: an agent that accepts nothing
	// is unreachable however open the caller is.
	if !inboundAllows(target, caller) {
		return false
	}
	// Builder answers to its grant, not to the policy switch below: it is
	// Hidden by seed posture, so the switch would call it unreachable for every
	// caller, including the ones the gate lets through.
	if isBuilderAgent(target.ID) {
		return builderDispatchAllowed(caller)
	}
	if sub := strings.TrimSpace(target.OwnedBy); sub != "" {
		// A sub-agent is private to its owner: it runs with that parent's
		// authority, so reaching it from elsewhere would hand over the parent's.
		return sub == caller.ID
	}
	switch effectiveDispatchMode(caller) {
	case dispatchNone:
		return false
	case dispatchOnly:
		// The explicit pick wins both ways, Hidden included.
		return dispatchListContains(caller, target.ID)
	case dispatchExcept:
		return !dispatchListExcludes(caller.AllowedDispatchTargets, target) && !target.Hidden
	default: // dispatchAll
		return !target.Hidden
	}
}

// agentReach lists everything this agent can hand work to, annotated with what
// that target adds beyond the caller's own reach.
//
// Recipes are listed only when they REACH AN AGENT. A pipeline of worker stages
// cannot exceed its caller (a stage's tool list is an intersection with the
// inherited catalog, and a dispatched pipeline inherits none), so listing it
// under "what this agent can reach" would pad the answer with rows that grant
// nothing. See dispatch_escalation.go.
func agentReach(udb Database, user string, caller AgentRecord) []agentReachRow {
	var out []agentReachRow
	auth := dispatchAuthority{
		AgentID: caller.ID, AgentName: caller.Name,
		Mode:    effectiveDispatchMode(caller),
		Targets: caller.AllowedDispatchTargets,
		Builder: builderDispatchAllowed(caller),
	}
	for _, target := range listAgents(udb, user) {
		// Both halves, because this list answers what the agent can ACTUALLY
		// hand work to. The policy reaches it, AND no standing decision stops
		// the call: a target the user has Blocked is not reach, and on the page
		// built to answer "what can this thing get to" an overstatement is the
		// direction that matters.
		if !dispatchReachable(caller, target) ||
			targetAcceptsDispatch(context.Background(), user, caller, target) != "" {
			continue
		}
		adds := dispatchEscalationNote(caller, target)
		if adds == "" {
			adds = "nothing this agent does not already have"
		}
		out = append(out, agentReachRow{ID: target.ID, Name: target.Name, Kind: "agent", Adds: adds})
	}
	for _, def := range ListPipelineDefs(udb, user) {
		if r := pipelineReach(def); r.escalates() && auth.allowsPipeline(def) && inAppOf(caller, def.OwningApp, def.Owner) {
			out = append(out, agentReachRow{Name: def.Name, Kind: "pipeline", Adds: r.note()})
		}
	}
	for _, def := range ListMachineDefs(udb, user) {
		if r := machineReach(def); r.escalates() && auth.allowsMachine(def) && inAppOf(caller, def.OwningApp, def.Owner) {
			out = append(out, agentReachRow{Name: def.Name, Kind: "machine", Adds: r.note()})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

// agentAccessSummary is the one line the owner reads first: how much, before
// how exactly.
func agentAccessSummary(rec AgentRecord, reach []agentReachRow) string {
	var parts []string
	switch {
	case isNoToolsSentinel(rec.AllowedTools):
		parts = append(parts, "No tools of its own")
	case len(rec.AllowedTools) == 0:
		parts = append(parts, "The default tool pool (every read and network tool)")
	default:
		parts = append(parts, fmt.Sprintf("%d tool(s) by allowlist", len(rec.AllowedTools)))
	}
	var caps []string
	if rec.Fleet {
		caps = append(caps, "conductor")
	}
	if agentCanAuthor(rec) {
		caps = append(caps, "authoring")
	}
	if len(caps) > 0 {
		parts = append(parts, "plus the "+strings.Join(caps, " and ")+" toolset(s)")
	}
	if n := len(reach); n == 0 {
		parts = append(parts, "and hands work to nothing")
	} else {
		parts = append(parts, fmt.Sprintf("and can hand work to %d other target(s)", n))
	}
	if agentForcesPrivate(rec) {
		parts = append(parts, "- network OFF (Private)")
	}
	return strings.Join(parts, " ")
}

// accessCaveat is the second register, said once rather than implied by a gap.
const accessCaveat = "The list is resolved through the same call a real turn makes, so your own tools, credential-backed ones and the tools an installed app contributes are all in it, each shown by what it reaches. A run can still add MCP tools that only exist once a session is open."

// handleAgentAccess serves the two lists the access sections read.
func (T *OrchestrateApp) handleAgentAccess(c *jsonapi.Call) (any, error) {
	r := c.R
	user, udb := c.User, c.UDB
	rec, found := findAgentByNameOrID(udb, user, strings.TrimSpace(r.URL.Query().Get("id")))
	if !found {
		return nil, errNotFound
	}
	switch strings.TrimSpace(r.URL.Query().Get("view")) {
	case "handoffs":
		return agentHandoffs(udb, user, rec), nil
	case "workspace":
		return T.accessWorkspaceRows(rec), nil
	case "knowledge":
		return accessKnowledgeRows(rec), nil
	case "subagents":
		return agentSubAgents(udb, user, rec), nil
	case "activity":
		return T.accessActivityRows(r.Context(), udb, user, rec, time.Now()), nil
	case "credentials":
		return accessCredentialUseRows(udb, user, rec, time.Now()), nil
	case "changes":
		return accessChangeRows(udb, user, rec), nil
	}
	// The tools this agent's worker would actually be handed, resolved through
	// the same call the runner makes.
	//
	// This used to list from privilegeToolRows, which reads rec.AllowedTools.
	// That field is EMPTY on a default-pool agent, where empty means "every
	// catalog tool", so the one page built to answer "what can this thing do"
	// showed nothing at all for the commonest kind of agent.
	//
	// A resolution failure says so instead of rendering an empty list. "No
	// tools" and "could not work out the tools" are opposite facts and this
	// page is only worth having if it never confuses them.
	rows, err := T.resolvedAgentTools(r.Context(), udb, user, rec)
	if err != nil {
		return map[string]any{
			"error": "This agent's toolset could not be resolved, so nothing below is the full picture: " + err.Error(),
		}, nil
	}
	return rows, nil
}

// accessSideRow is a row in the two groups that are not a tool list: a fact,
// a short verdict, and where the verdict is set.
type accessSideRow struct {
	Name   string `json:"name"`
	Policy string `json:"policy"`
	Detail string `json:"detail,omitempty"`
	Where  string `json:"where,omitempty"`
}

// accessWorkspaceRows answers for the SANDBOX, which is not a tool and is
// shared by every tool that runs a command.
//
// Three questions an owner actually has, in the order they think of them: can
// it run things, can it change files, can it reach out. Each row says where
// the answer is set, because a reader who disagrees with one wants to go and
// change it rather than hunt for which of six surfaces owns it.
func (T *OrchestrateApp) accessWorkspaceRows(rec AgentRecord) []accessSideRow {
	off := map[string]bool{}
	for _, pair := range rec.DisabledToolActions {
		off[strings.TrimSpace(pair)] = true
	}
	shell := accessSideRow{Name: "Runs commands", Policy: "yes", Where: "Agent → Switched-off sub-actions"}
	if off["workspace/run"] {
		shell.Policy, shell.Detail = "no", "its file actions still work"
	}
	files := accessSideRow{Name: "Writes files", Policy: "yes", Where: "Agent → Switched-off sub-actions"}
	if off["workspace/write"] {
		files.Policy, files.Detail = "no", "it can still read what is there"
	}
	net := accessSideRow{Name: "Opens network connections", Where: "Agent → Workspace may not reach the network"}
	switch {
	case rec.ForcePrivate:
		net.Policy, net.Detail = "no", "forced private, which cuts all network, not only the workspace's"
		net.Where = "Agent → Force Private mode"
	case privateParentOf(rec) != "":
		net.Policy, net.Detail = "no", privateParentOf(rec)+" is forced private, and so is every agent under it"
		net.Where = privateParentOf(rec) + " → Force Private mode"
	case rec.WorkspaceNoNetwork:
		net.Policy, net.Detail = "no", "its tools and its model are unaffected"
	case sandbox.ShellNetworkClosedByDefault():
		net.Policy, net.Detail = "when declared", "this deployment requires raw_network on the tool record"
		net.Where = "Administrator → Tuning → Sign-in & security"
	default:
		net.Policy, net.Detail = "yes", "code in the workspace shares the host's network"
	}
	return []accessSideRow{shell, files, net}
}

// accessKnowledgeRows answers what it reads before it answers.
func accessKnowledgeRows(rec AgentRecord) []accessSideRow {
	rows := []accessSideRow{}
	if n := len(rec.AttachedCollections); n > 0 {
		rows = append(rows, accessSideRow{
			Name:   fmt.Sprintf("%d collection%s", n, plural(n)),
			Policy: "attached", Detail: strings.Join(rec.AttachedCollections, ", ") +
				" - searched every turn, and carried to anybody it is shared with",
			Where: "Agent → Knowledge",
		})
	}
	if n := len(rec.AllowedSkills); n > 0 {
		rows = append(rows, accessSideRow{
			Name: fmt.Sprintf("%d skill%s", n, plural(n)), Policy: "attached",
			Detail: strings.Join(rec.AllowedSkills, ", "), Where: "Agent → Skills",
		})
	}
	rows = append(rows,
		accessSideRow{Name: "Saved notes", Policy: accessOnOff(!rec.DisableExplicit),
			Detail: "facts it keeps in every prompt", Where: "Agent → Memory"},
		accessSideRow{Name: "Inferred memory", Policy: accessOnOff(!rec.DisableInferred),
			Detail: "what it works out for itself and searches later", Where: "Agent → Memory"},
	)
	return rows
}

func accessOnOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

// privilegePolicyLabel says what happens on an UNATTENDED run in words, because
// "ask" on a row the owner is reading in a browser invites the reading that
// THEY will be asked. Nobody is asked on a schedule: the call is refused and
// queued.
func privilegePolicyLabel(policy string) string {
	switch policy {
	case "auto":
		return "runs unattended"
	case "allow":
		return "pre-authorized"
	default:
		return "queued for approval"
	}
}

// agentToolsEmptyText is what the tool table says when it has no rows, and it
// is the difference between a truthful view and a dangerous one.
//
// The rows come from the ALLOWLIST, and an empty allowlist means the default
// pool — the widest an agent gets. An empty table under a heading that says
// "what this agent can do" would read as "nothing", which is exactly backwards,
// and is the failure effectiveExtraToolsets warns about in the model's own
// introspection: a surface that under-reports is worse than none.
func agentToolsEmptyText(rec AgentRecord) string {
	if isNoToolsSentinel(rec.AllowedTools) {
		return "No tools at all. This agent answers from what it knows and cannot act."
	}
	if len(rec.AllowedTools) == 0 {
		return "No allowlist, which means the DEFAULT POOL: every read and network tool this deployment has. Narrow it above to change that."
	}
	return "No tools resolved from this agent's allowlist: every name on it matches nothing, so the agent cannot act."
}

// Inbound reach: who may dispatch TO an agent, decided by the agent being
// called.
//
// Every other reachability rule is expressed from the CALLER's side, so "only
// these two may call me" could previously only be arranged by visiting every
// other agent in the fleet and excluding this one. Nobody does that, and
// nothing checks it held.
const (
	inboundAny  = ""     // any agent, subject to Hidden and the caller's policy
	inboundOnly = "only" // only AllowedCallers
	inboundNone = "none" // nothing reaches it
)

// ownSubAgent reports whether target is a sub-agent of caller.
//
// The one relationship every dispatch gate honours: a sub-agent runs with its
// parent's authority and exists to be called by it. Creating it under the
// parent (or approving the one Builder drafted for it) is the owner drawing
// that link, so no later setting asks the question again: not Allow none, not
// a Block in the Permissions pane, not the narrowed-tools approval. Runaways
// are bounded by the per-turn dispatch cap and the depth limit, which apply to
// sub-agents like any other target.
func ownSubAgent(caller, target AgentRecord) bool {
	sub := strings.TrimSpace(target.OwnedBy)
	return sub != "" && caller.ID != "" && sub == caller.ID
}

// inboundAllows reports whether target accepts a dispatch from caller.
//
// Asked AFTER the caller's own policy, never instead of it: the two narrow
// together and neither widens the other. A caller allowed to reach everything
// still cannot reach an agent that accepts nothing.
//
// A sub-agent's parent is exempt. Ownership IS the link - a sub-agent runs
// with its parent's authority and exists to be called by it - and an inbound
// rule that locked a parent out of its own child would strand the child with
// no way to be reached at all.
func inboundAllows(target, caller AgentRecord) bool {
	if ownSubAgent(caller, target) {
		return true
	}
	// The deployment's default reaches an agent that has not answered, the same
	// way every other setting does.
	switch resolveSetting(RootDB, target, defaultInboundMode) {
	case inboundNone:
		return false
	case inboundOnly:
		return dispatchListContainsID(target.AllowedCallers, caller.ID)
	}
	return true
}

// dispatchListContainsID is the plain membership test, separate from
// dispatchListContains because that one reads a caller's OWN list off its
// record and this asks about a list belonging to somebody else.
func dispatchListContainsID(list []string, id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	for _, v := range list {
		if strings.TrimSpace(v) == id {
			return true
		}
	}
	return false
}

// inboundRefusal is what the model is told, in the words that let it stop
// rather than retry. It names the agent that refused and who has to change it,
// because a refusal the caller could act on is one it will try to route round.
func inboundRefusal(target AgentRecord) string {
	name := agentName(target)
	if resolveSetting(RootDB, target, defaultInboundMode) == inboundNone {
		return "agents(run): " + name + " accepts no dispatches from any agent (Security -> Delegation on " + name +
			"). This is set on the agent being called, so nothing on this side changes it: do the work yourself, or ask the user."
	}
	return "agents(run): " + name + " only accepts dispatches from agents on its own caller list, and this one is not on it" +
		" (Security -> Delegation on " + name + "). Do not retry; only the user can add it."
}

// An agent built around its owner's own login is the owner's door.
//
// An agent whose tools spend the owner's own credential (their mail, their
// calendar, a login only they hold) acts as the owner wherever it is reached
// from. "Accepts dispatches from: Any agent", the default, lets every other
// agent in the fleet hand it work, so an agent made to read the owner's mail
// answered any agent that asked it to. Builder now starts such an agent on
// "Only the agents I list", and the agent's page says so when one is still
// open, with the change one click away.

// ownLoginsUsed names the owner's own credentials a's tools spend: one the
// owner holds, or a per-person login they connect for themselves. extra is
// tools not saved yet (a build's session drafts). Empty for a sub-agent, which
// only its parent reaches, and for an agent with no tool list of its own.
func ownLoginsUsed(db Database, owner string, a AgentRecord, extra []TempTool) []string {
	if strings.TrimSpace(a.OwnedBy) != "" || len(a.AllowedTools) == 0 || owner == "" {
		return nil
	}
	own := map[string]bool{}
	for _, c := range Secure().ListUser(owner) {
		own[c.Name] = true
	}
	for _, c := range Secure().List() {
		if c.IsPerUser() {
			own[c.Name] = true
		}
	}
	if len(own) == 0 {
		return nil
	}
	allowed := map[string]bool{}
	for _, n := range a.AllowedTools {
		allowed[strings.TrimSpace(n)] = true
	}
	var out []string
	add := func(cred string) {
		if own[cred] && !containsString(out, cred) {
			out = append(out, cred)
		}
	}
	tools := append([]TempTool(nil), extra...)
	if db != nil {
		for _, p := range LoadPersistentTempTools(db, owner) {
			tools = append(tools, p.Tool)
		}
	}
	for _, tt := range tools {
		if !allowed[tt.Name] {
			continue
		}
		for _, c := range toolCredentials(tt) {
			add(c)
		}
	}
	// A credential's own call tool names it.
	for n := range allowed {
		for _, prefix := range []string{"fetch_url_", "call_"} {
			if rest, ok := strings.CutPrefix(n, prefix); ok {
				add(rest)
			}
		}
	}
	return out
}

// openToTheFleet reports whether a accepts dispatches from any agent.
func openToTheFleet(a AgentRecord) bool {
	return resolveSetting(RootDB, a, defaultInboundMode) == inboundAny
}

// tempToolValues copies the tools behind ps.
func tempToolValues(ps []*TempTool) []TempTool {
	out := make([]TempTool, 0, len(ps))
	for _, p := range ps {
		if p != nil {
			out = append(out, *p)
		}
	}
	return out
}
