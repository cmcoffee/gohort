// The agent's ACTUAL toolset, resolved rather than derived.
//
// The access page listed tools out of rec.AllowedTools. That field is empty on
// a default-pool agent, where empty means "every catalog tool", so the one
// surface built to answer "what can this thing do" showed nothing for the
// commonest kind of agent. It is the same root cause that took down the tool
// permission ladder: the control derived its own answer instead of asking the
// thing that decides.
//
// So ask it. resolveWorkerTools is what the runner calls to build a turn's
// catalog, and it already runs off-turn in one other place
// (inheritableParentTools) against a minimal chatTurn. This
// is the second, and the list is exact by construction because it is the list.

package orchestrate

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/core/toolcat"
	"github.com/cmcoffee/gohort/tools/temptool"
)

// accessToolRow is one tool this agent can actually call, with the standing
// decisions that govern it.
type accessToolRow struct {
	Name string `json:"name"`
	// Origin is where the tool comes from, because that decides what can be
	// done about it: a framework tool has no record to carry a flag, one in
	// the owner's pool does.
	Origin string `json:"origin"`
	Detail string `json:"detail,omitempty"`
	// Asks is the ask-before-every-call flag (in chat). Only a tool with a
	// record behind it can hold one.
	Asks bool `json:"asks"`
	// Governable says whether the controls apply at all. Every tool the agent
	// can actually CALL is: both marks are keyed by name, so neither needs the
	// tool to have a record behind it. A tool listed here but not loaded is
	// not, since there is nothing to govern until the agent has it.
	Governable bool `json:"governable"`
	// Unattended is the standing decision for scheduled and standing runs:
	// unset, allow, ask or block, read from what the gate reads
	// (unattendedChoice). Unset is no decision: the tool's default decides.
	Unattended string `json:"unattended,omitempty"`
	// Enabled says whether this agent actually loads the tool. A tool the
	// owner has that this agent does NOT is listed too, reading off: a page
	// that shows only what is on cannot answer what is off, and "off" is half
	// of what somebody securing an agent came to check.
	Enabled bool `json:"enabled"`
	// Chat is the in-chat decision: unset, allow (Always allow) or ask (every
	// call). There is no "block" for it - a
	// tool the agent must never call is not loaded at all, which is the Tools
	// modal's question, not this one's.
	Chat string `json:"chat"`
	// ChatLocked: the tool asks first EVERYWHERE (set on the tool itself in
	// Extensions › Tools › Security), so this agent shows Ask and cannot turn
	// it off here; that is the tool's page's to change.
	ChatLocked bool `json:"chat_locked,omitempty"`
	// Loaded is whether the agent HAS the tool, which the controls cannot say:
	// they set what happens when it is called, not whether it is there to
	// call.
	Loaded string `json:"loaded"`
	// Actions are a grouped tool's sub-actions, and Withheld the ones switched
	// off for this agent.
	Actions  []string `json:"actions,omitempty"`
	Withheld []string `json:"withheld,omitempty"`
	// Band is what this tool REACHES, and the table groups on it. See
	// agent_access_bands.go for why the reader navigates by that rather than
	// by where the tool came from.
	Band string `json:"band"`
	// Reaches names the system, for a band where there is one to name. The
	// difference between "reaches a system you connected" and knowing WHICH is
	// most of the decision.
	Reaches string `json:"reaches,omitempty"`
	// Category is the owner's own label for the tool, shown but never acted
	// on: it is editable by whoever wrote the tool, so it organises a list and
	// does not decide a band.
	Category string `json:"category,omitempty"`
	// StillAsks says why a call will ask anyway when the controls read as
	// though it runs: a credential that confirms, the tool's own ask-first,
	// a reach past the hook (stillAsks, below).
	StillAsks string `json:"still_asks,omitempty"`
}

// resolvedAgentTools returns what this agent's worker would actually be handed.
//
// forOrchestrator=true so the Fleet block is included: those are the
// consequential tools, and a page for securing an agent that omitted exactly
// the tools worth securing would be worse than no page.
//
// A resolution error yields nil, not a partial list. Half a toolset presented
// as the toolset is the failure this file exists to end, and the caller says
// so rather than rendering an empty section that reads as "no tools".
func (T *OrchestrateApp) resolvedAgentTools(ctx context.Context, udb Database, user string, rec AgentRecord) ([]accessToolRow, error) {
	sess := &ToolSession{Username: user, DB: udb, Ctx: ctx}
	turn := &chatTurn{
		app:     T,
		agent:   rec,
		user:    user,
		udb:     udb,
		ctx:     ctx,
		network: netgate.NewNetworkConnector(false),
	}
	defs, _, err := turn.resolveWorkerTools(sess, true)
	if err != nil {
		return nil, err
	}
	// BOTH feeds, because resolveWorkerTools is REGISTERED chat tools only:
	// the user's own tools reach a real turn by a separate path and would
	// otherwise be missing from the one page that lists what an agent holds.
	// They are also the tools most worth securing, being the ones somebody
	// wrote rather than the ones that shipped.
	turn.loadAgentTempTools(sess, user, udb)
	defs = append(defs, temptool.BuildAgentToolDefs(sess)...)
	// Which app contributed which tool. resolveWorkerTools already folded the
	// app-provided ones into the catalog above, where they are indistinguishable
	// from framework tools - that is exactly the thing this page got wrong, so
	// ask the registry that knows.
	providers := AgentProvidedToolOrigins(sess, user, rec.ID)
	// The owner's pool, read once: it answers both "can this tool carry a
	// flag" and "is the flag set", and a lookup per row would re-read it for
	// every tool in the catalog.
	pool := map[string]*TempTool{}
	for _, p := range LoadPersistentTempTools(AuthDB(), user) {
		t := p.Tool
		pool[t.Name] = &t
	}
	// The standing unattended decisions for THIS agent, read once. A per-row
	// lookup would walk the whole list again for every tool in the catalog.
	unattended := map[string]string{}
	for _, p := range listAutoToolPolicies(RootDB, user) {
		if p.AgentID == rec.ID {
			unattended[p.Tool] = p.Policy
		}
	}
	// This agent's own In chat Always allow decisions.
	chatAllows := chatAllowSet(user, rec.ID)
	// The owner's ask marks, read once by name.
	asks := map[string]bool{}
	var markDB Database
	if AuthDB != nil {
		markDB = AuthDB()
	}
	for _, n := range AskInChatTools(markDB, user, rec.ID) {
		asks[n] = true
	}
	// The marks that bind every agent, which this page shows and cannot lift.
	everywhere := map[string]bool{}
	for _, n := range AskInChatTools(markDB, user, "") {
		everywhere[n] = true
	}
	withheld := map[string][]string{}
	for _, pair := range rec.DisabledToolActions {
		if tool, action, ok := strings.Cut(strings.TrimSpace(pair), "/"); ok {
			withheld[tool] = append(withheld[tool], action)
		}
	}
	// Sub-actions come from the REGISTERED tool, not from the def: AgentToolDef
	// carries a flat core.Tool, so a grouped tool's actions are not on it and a
	// type assertion there does not compile, let alone answer.
	grouped := map[string][]string{}
	for _, ct := range RegisteredChatTools() {
		if g, ok := ct.(*GroupedTool); ok {
			grouped[g.Name()] = g.ActionNames()
		}
	}
	seen := map[string]bool{}
	out := []accessToolRow{}
	for _, d := range defs {
		name := strings.TrimSpace(d.Tool.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		row := accessToolRow{
			Name:     name,
			Origin:   "framework",
			Detail:   firstLine(d.Tool.Description),
			Withheld: withheld[name],
		}
		// What the gate will do, read from what it reads. No decision is
		// Unset, a state of its own now: the tool's default decides.
		row.Unattended = unattendedChoice(rec, unattended, name)
		row.Enabled = true
		// Every loaded tool. The ask mark is keyed by NAME and the unattended
		// policy by (agent, name), so neither wants a record: web_search and
		// browse_page are the consequential ones and used to be the only tools
		// that could not be stopped on, which was exactly backwards.
		row.Governable = true
		row.Asks = asks[name]
		cred, own := "", false
		if tt, ok := pool[name]; ok {
			own = true
			cred = strings.TrimSpace(tt.Credential)
			row.Category, _ = toolcat.Of(user, *tt) // theirs, else the one it was filed under
			row.Origin = "your tools"
			if cred != "" && !strings.EqualFold(cred, "no_auth") {
				row.Origin = "credential: " + cred
			}
		} else if p := providers[name]; p != "" {
			row.Origin = "provided by " + p
		}
		row.Band, row.Reaches = classifyTool(providers[name], cred, own, d.Tool.Caps)
		// The controls are offered per BAND. A tool that reaches nothing
		// outside this deployment always runs: the decision worth making about
		// it is whether the agent has it at all, which the Tools modal asks.
		//
		// UNLESS a decision was already made about it - by an owner who set
		// one before this page had bands, or through the Tools modal, which
		// marks by name and does not ask what a tool reaches. The gate still
		// honours that mark, so hiding the control would leave a setting that
		// fires and cannot be seen or undone. No NEW decisions are offered in
		// this band; existing ones stay visible and reversible.
		row.Governable = bandGoverns(row.Band) || row.Asks || chatAllows[name] || row.Unattended != policyUnset
		row.Actions = grouped[name]
		row.Chat = policyUnset
		switch {
		case row.Asks:
			row.Chat = PolicyAsk
		case chatAllows[name]:
			row.Chat = PolicyAllow
		}
		if everywhere[name] {
			row.Chat, row.ChatLocked = "ask", true
		}
		row.StillAsks = stillAsksFor(user, name, pool[name], row).note()
		row.Loaded = "On"
		out = append(out, row)
	}
	// The owner's tools this agent does NOT load. Off is a state, not an
	// absence: without these rows the page answers "what is on" and silently
	// refuses "what is off", which is the half somebody tightening an agent
	// is usually looking for.
	for name, tt := range pool {
		if seen[name] {
			continue
		}
		out = append(out, accessToolRow{
			Name: name, Origin: "your tools", Detail: firstLine(tt.Description),
			Enabled: false, Governable: false, Asks: asks[name],
			Loaded: "Off", Unattended: unattendedChoice(rec, unattended, name),
			Band: bandOff, Category: toolCategoryOf(user, *tt),
		})
	}
	// By BAND, because the table groups in record order and this is therefore
	// the order the headings appear in. Descending by what a call can touch, so
	// the tools worth a decision are the first thing on screen rather than the
	// last - the flat alphabetical list buried them under the framework
	// catalog, which is how a control surface becomes a list nobody scrolls.
	sort.SliceStable(out, func(i, j int) bool { return bandRank(out[i], out[j]) })
	return out, nil
}

// handleAgentAccessTool writes one tool's standing decisions from the access
// page. POST ?agent=<id>&name=<tool>, body {"chat":"unset|allow|ask"} or
// {"unattended":"unset|allow|ask|block"}.
//
// A thin handler over the SAME setters the Permissions page calls, not a
// second way to store the decision. Two surfaces that write the same fact
// through different code is how they start disagreeing, and this pair already
// has to agree: a tool set to ask here must read as asking there.
//
// The ask flag is keyed by TOOL and the unattended policy by (agent, tool),
// which is not an inconsistency: a tool's riskiness in chat is a property of
// the tool, while whether it may run with nobody watching is a property of the
// agent doing the running.
func (T *OrchestrateApp) handleAgentAccessTool(c *jsonapi.Call, body struct {
	Chat       *string `json:"chat"`
	Unattended *string `json:"unattended"`
}) (any, error) {
	r := c.R
	user, udb := c.User, c.UDB
	rec, found := findAgentByNameOrID(udb, user, strings.TrimSpace(r.URL.Query().Get("agent")))
	if !found {
		return nil, errNotFound
	}
	if appOwnedAgent(rec) {
		return nil, appAgentAccessRefusal(rec)
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		return nil, jsonapi.BadRequest("name required")
	}
	switch {
	case body.Chat != nil:
		v := strings.TrimSpace(*body.Chat)
		// Three values here, not four. A tool the agent must never call is not
		// loaded at all, which the Tools modal decides.
		if v != PolicyAllow && v != PolicyAsk && v != policyUnset {
			return nil, jsonapi.BadRequest("in chat a tool is Default, Always allow or Ask")
		}
		// Refused rather than silently ignored when the tool has no record to
		// hold the flag. A control that accepts a click and stores nothing is
		// worse than one that is not offered: the row would show the new state
		// until the next reload and then quietly revert.
		// By name, so this works for a framework tool as well as an authored
		// one. There is no "no such tool" to report: the mark is about a NAME,
		// and the tools most worth stopping on have no record to look up.
		// A tool that asks everywhere is set on the tool, not here: turning
		// it off for this agent would read as done and change nothing.
		if v != PolicyAsk {
			for _, n := range AskInChatTools(AuthDB(), user, "") {
				if n == name {
					return nil, jsonapi.Status(http.StatusConflict, "this tool is set to Ask for every agent (in Extensions › Tools, its Security, or Standing decisions: all agents); change it there")
				}
			}
		}
		if !setChatChoice(user, rec.ID, name, v) {
			return nil, jsonapi.Status(http.StatusInternalServerError, "could not record that")
		}
	case body.Unattended != nil:
		v := strings.TrimSpace(*body.Unattended)
		if v != PolicyAllow && v != PolicyAsk && v != PolicyBlock && v != policyUnset {
			return nil, jsonapi.BadRequest("unattended must be unset, allow, ask or block")
		}
		setAutoToolPolicy(RootDB, udb, user, rec.ID, name, v)
	default:
		return nil, jsonapi.BadRequest("nothing to set")
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handoffRuling is what the Delegation tab posts: a row's _policy, or the
// add form's subject and value.
type handoffRuling struct {
	Policy  string `json:"_policy"`
	Subject string `json:"subject"`
	Value   string `json:"value"`
}

// handleAgentAccessHandoff sets this agent's ruling on handing one target
// work, from the Delegation tab: allow, ask or block, or clear to take it
// back. A row's segmented control sends the ruling as _policy and Clear as
// ?policy=; the add form sends the target and ruling as subject and value.
//
// The one writer for the table. Approving ahead of the first handoff is
// picking allow here, the same record a request's Always allow writes.
func (T *OrchestrateApp) handleAgentAccessHandoff(c *jsonapi.Call, body *handoffRuling) (any, error) {
	r := c.R
	user, udb := c.User, c.UDB
	q := r.URL.Query()
	if body == nil {
		body = &handoffRuling{}
	}
	caller, found := findAgentByNameOrID(udb, user, strings.TrimSpace(q.Get("agent")))
	if !found {
		return nil, errNotFound
	}
	// A row names its target in the address; the add form, in its body.
	target, found := findAgentByNameOrID(udb, user, chFirst(strings.TrimSpace(q.Get("target")), strings.TrimSpace(body.Subject)))
	if !found {
		return nil, errNotFound
	}
	switch {
	case appOwnedAgent(caller):
		return nil, appAgentAccessRefusal(caller)
	case appOwnedAgent(target):
		return nil, appAgentAccessRefusal(target)
	}
	policy := chFirst(strings.TrimSpace(q.Get("policy")), strings.TrimSpace(body.Policy), strings.TrimSpace(body.Value))
	if policy == "clear" {
		removeDelegationDecision(user, caller.ID, target.ID)
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	if policy != PolicyAllow && policy != PolicyAsk && policy != PolicyBlock {
		return nil, jsonapi.BadRequest("policy must be allow, ask, block or clear")
	}
	// A parent always reaches its own sub-agent, so a ruling there would read
	// as a setting and do nothing.
	if ownSubAgent(caller, target) {
		return nil, jsonapi.BadRequest(agentName(target) + " is a sub-agent of this agent, and an agent can always call its own sub-agents.")
	}
	// Nor one its policy does not reach: the call is refused a layer earlier.
	if !dispatchReachable(caller, target) {
		return nil, jsonapi.BadRequest("this agent's dispatch policy does not reach " + agentName(target) + ", so a ruling about it could never take effect.")
	}
	setDelegationDecision(user, caller.ID, target.ID, policy)
	return jsonapi.Empty(http.StatusNoContent), nil
}

// accessSubAgentRow is one sub-agent and how its parent's restrictions reach it.
type accessSubAgentRow struct {
	Name string `json:"name"`
	// Inherits is the one-word mode, and the thing this band exists to make
	// visible: a restriction set on the parent either binds the child or it
	// does not, and until now that was true silently and stated nowhere.
	Inherits string `json:"inherits"`
	Detail   string `json:"detail,omitempty"`
	Tools    int    `json:"tools,omitempty"`
}

// agentSubAgents lists the sub-agents this agent owns.
//
// A sub-agent runs with its parent's authority, which is exactly why this
// belongs on a page about blast radius: tightening the parent is worth
// nothing if a child it owns is looser, and the page that says "these are
// the tools" has to say who else is holding them.
func agentSubAgents(udb Database, user string, parent AgentRecord) []accessSubAgentRow {
	out := []accessSubAgentRow{}
	for _, a := range listAgents(udb, user) {
		if strings.TrimSpace(a.OwnedBy) != parent.ID {
			continue
		}
		row := accessSubAgentRow{
			Name:     a.Name,
			Inherits: "lockstep",
			Detail:   "Every restriction on " + chFirst(parent.Name, parent.ID) + " binds it too.",
			Tools:    len(a.AllowedTools),
		}
		// A sub-agent carrying its own workspace cut is TIGHTER than its
		// parent, which is allowed and worth saying: lockstep means the
		// parent's limits reach it, not that the two are identical.
		if a.WorkspaceNoNetwork && !parent.WorkspaceNoNetwork {
			row.Inherits = "tighter"
			row.Detail = "Inherits everything above, and additionally may not reach the network from its workspace."
		}
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

// appAgentAccessRefusal is the refusal of a change to what an app's agent
// may run or reach from outside its app: those are the app's, changed with
// Builder or Anvil (its Security page is closed the same way).
func appAgentAccessRefusal(a AgentRecord) error {
	return jsonapi.Status(http.StatusConflict, fmt.Sprintf("%s is part of the app %q and lives inside it: change it with Builder or Anvil", chFirst(a.Name, a.ID), appAgentName(a)))
}

// --- why a tool this agent has still asks, said on its row ---------------
//
// Loaded and Unset read as "it runs", and for most tools that is right. But a
// few things outside the two controls stop a call anyway: a credential set to
// confirm each call or each change, the tool's own ask-first, a script with
// raw network access or a key handed to it. None of them showed on the row,
// so a tool that kept asking looked like a control that was not working.
//
// The note says which, in the words of the card it raises. It is predicted
// from the same settings the two gates read (confirmFuncForAsks in chat,
// autonomousGate.confirm unattended), and says nothing a control on the row
// already shows.
// stillAsks is what one row's note is worked out from.
type stillAsks struct {
	// confirmsEach is a credential the tool calls through that confirms every
	// call, and confirmsWrites one that confirms a call that changes
	// something. Empty when none.
	confirmsEach   string
	confirmsWrites string
	// reach is reachPastHook's account of what the tool can do past the
	// audited hook, or "".
	reach string
	// asksFirst: the tool asks first in chat, by its own setting or an ask
	// mark. Shown on the In chat control, but it holds unattended runs too.
	asksFirst  bool
	chat       string
	unattended string
}

// stillAsksFor reads a row's inputs: the credentials its calls spend and
// whether each asks, and what its record says it reaches.
func stillAsksFor(owner, name string, tt *TempTool, row accessToolRow) stillAsks {
	s := stillAsks{asksFirst: row.Asks || row.ChatLocked, chat: row.Chat, unattended: row.Unattended}
	var creds []string
	if tt != nil {
		creds = toolCredentials(*tt)
		s.reach = reachPastHook(tt)
		s.asksFirst = s.asksFirst || tt.ConfirmInChat
	} else {
		creds = credentialsForToolCall(nil, name)
	}
	for _, cn := range creds {
		c, ok := Secure().Resolve(cn, owner)
		switch {
		case !ok:
			continue
		case c.RequiresConfirm && s.confirmsEach == "":
			s.confirmsEach = cn
		case c.AsksBeforeWrites() && s.confirmsWrites == "":
			s.confirmsWrites = cn
		}
	}
	return s
}

// note is the row's sentence, or "" when the controls already say it all.
//
// In chat, a credential's confirm is not lifted by Always allow, and a reach
// past the hook is. Unattended, Always allow lifts everything, Ask and Never
// are shown, so only Unset gets a note.
func (s stillAsks) note() string {
	var parts []string
	if s.chat != PolicyAsk {
		switch {
		case s.confirmsEach != "":
			parts = append(parts, fmt.Sprintf("in chat on every call, because credential %q confirms each call", s.confirmsEach))
		case s.confirmsWrites != "":
			parts = append(parts, fmt.Sprintf("in chat before a change, because credential %q confirms changes", s.confirmsWrites))
		case s.reach != "" && s.chat == policyUnset:
			parts = append(parts, "in chat until you allow it, because it "+s.reach)
		}
	}
	if s.unattended == policyUnset {
		switch {
		case s.confirmsEach != "":
			parts = append(parts, "unattended, it waits for your approval")
		case s.confirmsWrites != "":
			parts = append(parts, "unattended, a change waits for your approval")
		case s.asksFirst:
			parts = append(parts, "unattended, a call waits for your approval, because it asks first in chat")
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "Still asks " + strings.Join(parts, "; ") + "."
}
