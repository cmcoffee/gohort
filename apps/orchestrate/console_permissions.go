package orchestrate

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// handleConsoleApprovals lists pending delegations awaiting the user's
// approval (the authorizations queue).
func (T *OrchestrateApp) handleConsoleApprovals(c *jsonapi.Call) (any, error) {
	user, udb := c.User, c.UDB
	type apprRow struct {
		Agent     string `json:"agent"`
		Action    string `json:"action"`
		Requested string `json:"requested"`
		ID        string `json:"_id"`
	}
	out := []apprRow{}
	for _, a := range ListAuthorizations(RootDB, user) {
		agent, action := approvalDisplay(udb, user, a)
		out = append(out, apprRow{
			Agent:     agent,
			Action:    action,
			Requested: a.Requested.Local().Format("Jan 2 3:04 PM"),
			ID:        a.ID,
		})
	}
	return out, nil
}

// approvalDisplay maps a pending Authorization to its (who, detail) display
// pair, applying the same per-action relabeling the approvals queue shows.
// Shared by the approvals list and the combined Permissions view.
func approvalDisplay(udb Database, user string, a Authorization) (who, detail string) {
	who, detail = a.Agent, a.Brief
	switch a.Action {
	case "":
		// A held handoff. Named by both ends: shown by its target alone, the
		// row read as the agent the owner was chatting with asking, when the
		// request was some other agent's, queued from a run nobody watched,
		// and its Always allow lands on that other agent.
		who = handoffPair(udb, user, a)
		detail = "hand off: " + a.Brief
	case "send_message":
		who = operatorApprovalRecipient(user, a)
		detail = "text: " + a.Text
		if a.BindReply {
			detail += " - and read their reply (binds their 1:1 thread to the agent)"
		}
	case "converse_contact":
		who = operatorApprovalRecipient(user, a)
		detail = "converse toward: " + a.Brief
	case "activate_sub_agent":
		detail = "activate sub-agent: " + a.Brief
		if rec, found := loadAgent(udb, a.Agent); found {
			who = rec.Name
			// From the record as it stands: the draft can change after it
			// was queued, and the approval switches on what it holds now.
			if rec.PendingApproval {
				detail = "activate sub-agent: " + subAgentActivationBrief(udb, rec)
			}
		}
	case buildAgentAction:
		// The REQUESTER is who's asking; the build itself is the detail.
		if a.FromAgent != "" {
			if rec, found := loadAgent(udb, a.FromAgent); found {
				who = rec.Name
			} else {
				who = a.FromAgent
			}
		}
		detail = "build a sub-agent: " + a.Brief
	case builderAsOwnerAction:
		// Who asked, and what Builder would do as the owner.
		if rec, found := loadAgent(udb, a.FromAgent); found {
			who = rec.Name
		} else {
			who = a.FromAgent
		}
		detail = "run this Builder job with your permissions: " + a.Brief
		if why := strings.TrimSpace(a.Text); why != "" {
			detail += " (" + why + ")"
		}
	case "bind_thread":
		who = operatorApprovalRecipient(user, a)
		detail = "bind 1:1 thread so the agent can read replies"
		if a.Brief != "" {
			detail = "bind 1:1 thread (" + a.Brief + ")"
		}
	case proposeRuleAction:
		if rec, found := loadAgent(udb, a.Agent); found {
			who = rec.Name
		}
		detail = "add a rule it suggested: \"" + a.Brief + "\""
		if why := strings.TrimSpace(a.Text); why != "" {
			detail += ". Why: " + why
		}
	case changeApprovalAction:
		if rec, found := loadAgent(udb, a.Agent); found {
			who = rec.Name
		} else if isBuilderAgent(a.Agent) {
			who = "Builder"
		}
		detail = a.Brief + " (approving lets it make this change in its next run, for a day)"
	case outboundWriteAction:
		who, detail = outboundWriteDisplay(udb, a)
	case "autonomous_tool":
		if rec, found := loadAgent(udb, a.Agent); found {
			who = rec.Name
		}
		detail = "run \"" + a.Brief + "\" unattended (refused on a scheduled fire; approving pre-authorizes it)"
		if t := strings.TrimSpace(a.Text); t != "" {
			detail += ". It was about to send: " + t
		}
	case approveCallAction:
		if rec, found := loadAgent(udb, a.Agent); found {
			who = rec.Name
		}
		detail = "run \"" + a.Brief + "\" once, held from a run nobody was watching. Review shows what it acts on now, to keep or untick"
		if lines := namedArgs(a.Text); len(lines) > 0 {
			detail += ". " + truncateObs(strings.Join(lines, "; "), 600)
		}
	case "scope_tool":
		if rec, found := loadAgent(udb, a.Agent); found {
			who = rec.Name
		}
		// Says plainly that nothing is waiting on this. The old copy ("keep X in
		// this agent's own kit") read as a permission being withheld, when the
		// agent has been calling the tool all along — that IS the evidence.
		detail = "Suggestion: \"" + a.Brief + "\" looks like part of this agent's kit: scope it so it's always in the catalog instead of loaded on demand. It keeps working either way."
	case orphanMemoryRefAction:
		if rec, found := loadAgent(udb, a.Agent); found {
			who = rec.Name
		}
		// Says what is actually wrong — the agent's memory is now false — and
		// that nothing is blocked. It runs fine; it just runs believing it can
		// call something it cannot.
		detail = "Suggestion: this agent's memory still refers to \"" + a.Brief + "\", whose last agent was deleted, so nothing can call it. Approving re-homes the tool here so the memory is true again. Or edit the memory from the agent's Memory pane: nothing is blocked either way."
	}
	return who, detail
}

// approvalKinds names each kind of request in a few words, for the line under
// who it is from. The detail says what this one asks; the kind says what sort
// of thing it is, which is what a reader going down several decides by.
var approvalKinds = map[string]string{
	"":                    "Hand off work",
	"send_message":        "Send a message",
	"converse_contact":    "Hold a conversation",
	"activate_sub_agent":  "Turn on a sub-agent",
	buildAgentAction:      "Build a sub-agent",
	builderAsOwnerAction:  "Run a Builder job as you",
	"bind_thread":         "Read replies in a thread",
	proposeRuleAction:     "Add a rule",
	changeApprovalAction:  "Make a change",
	outboundWriteAction:   "Send to a site you have not trusted",
	"autonomous_tool":     "Run a tool unattended",
	approveCallAction:     "Run a held call",
	"scope_tool":          "Scope a tool",
	orphanMemoryRefAction: "Fix a memory",
}

// approvalKind is a request's kind in words, "Request" for one not named.
func approvalKind(a Authorization) string {
	if a.Action == changeApprovalAction && a.Deletes {
		return "Delete something"
	}
	if k, ok := approvalKinds[a.Action]; ok {
		return k
	}
	return "Request"
}

// approvalAskedBy is the agent that asked, when the row is named for someone
// else: a message is named by who it goes to, a handoff by its target.
// Empty when the name on the row already says it.
func approvalAskedBy(udb Database, a Authorization, who string) string {
	from := strings.TrimSpace(a.FromAgent)
	if from == "" {
		from = strings.TrimSpace(a.Agent)
	}
	if from == "" {
		return ""
	}
	if rec, ok := loadAgent(udb, from); ok && rec.Name != "" {
		from = rec.Name
	}
	if from == who || strings.HasPrefix(who, from+" → ") {
		return ""
	}
	return from
}

// approvalDetail is one request whole, for its Details dialog. The row on the
// card is cut to fit, and a held call's arguments are cut before they reach
// it; a decision is made on all of it, so here nothing is.
func approvalDetail(udb Database, user string, a Authorization) map[string]any {
	who, detail := approvalDisplay(udb, user, a)
	if a.Action == approveCallAction {
		// The row's line carries the arguments cut at 600; here they are
		// in their own block, whole.
		detail = "run \"" + a.Brief + "\" once, held from a run nobody was watching. Review shows what it acts on now, to keep or untick"
	}
	out := map[string]any{
		"who":       who,
		"kind":      approvalKind(a),
		"asked":     a.Requested.Local().Format("Jan 2, 2006 3:04 PM"),
		"asked_by":  approvalAskedBy(udb, a, who),
		"request":   detail,
		"arguments": "",
		"message":   "",
	}
	switch a.Action {
	case approveCallAction:
		out["arguments"] = strings.Join(wholeArgs(a.Text), "\n")
	case "send_message":
		out["message"] = a.Text
	}
	var with []string
	if n := len(a.Images); n > 0 {
		with = append(with, plural2(n, "1 picture", fmt.Sprintf("%d pictures", n)))
	}
	if n := len(a.Videos); n > 0 {
		with = append(with, plural2(n, "1 video or audio file", fmt.Sprintf("%d video or audio files", n)))
	}
	out["attachments"] = strings.Join(with, ", ")
	switch {
	case a.FromSession != "":
		out["came_from"] = "a conversation in this app"
	case a.FromChatID != "" || a.FromHandle != "":
		out["came_from"] = "a channel conversation" + parenIf(a.FromHandle)
	default:
		out["came_from"] = "a run nobody was watching"
	}
	if a.FromPrivate {
		out["private"] = "Yes: the approved work runs Private too, with no network"
	}
	return out
}

// parenIf is " (s)", or nothing for an empty s.
func parenIf(s string) string {
	if s = strings.TrimSpace(s); s == "" {
		return ""
	}
	return " (" + s + ")"
}

// handleApprovalDetail is GET /api/console/approvals/detail?id=: one of the
// person's own pending requests, whole.
func (T *OrchestrateApp) handleApprovalDetail(c *jsonapi.Call) (any, error) {
	a, found := GetAuthorization(RootDB, c.User, c.R.URL.Query().Get("id"))
	if !found {
		return nil, jsonapi.NotFound("no such request")
	}
	return approvalDetail(c.UDB, c.User, a), nil
}

// handoffPair names a held handoff as "asker → target", or the target alone
// when the record names no asker.
func handoffPair(udb Database, user string, a Authorization) string {
	target := strings.TrimSpace(a.Agent)
	if udb != nil {
		if rec, ok := findAgentByNameOrID(udb, user, target); ok && rec.Name != "" {
			target = rec.Name
		}
	}
	from := strings.TrimSpace(a.FromAgent)
	if from == "" {
		return target
	}
	if rec, ok := loadAgent(udb, from); ok && rec.Name != "" {
		from = rec.Name
	}
	return from + " → " + target
}

// handleConsolePermissions is the combined Security page: pending approval
// requests AND the standing grants you've already given, on one page. Pending
// rows come first (they need action) and carry _pending; granted rows carry
// _granted, so the table's conditional row actions show Approve/Always/Deny on
// the former and Revoke on the latter. The pinned rail badge counts _pending.
func (T *OrchestrateApp) handleConsolePermissions(c *jsonapi.Call) (any, error) {
	r := c.R
	user, udb := c.User, c.UDB
	// It refreshes every half minute while its page is open, twice (the
	// agent's rows and the fleet's), and took a third of a second or more on
	// the server: name where that goes before changing anything.
	phases := newPhaseTimer()
	var confirmCost, workspaceCost time.Duration
	confirmChecks := 0
	defer func() {
		phases.reportOver(fmt.Sprintf("console permissions (%s, agent=%q kind=%q; %d tool-confirm checks %s, workspace checks %s)",
			user, r.URL.Query().Get("agent"), r.URL.Query().Get("kind"), confirmChecks,
			confirmCost.Round(time.Millisecond), workspaceCost.Round(time.Millisecond)), consolePermissionsSlow)
	}()
	// Field order matters: the card layout uses the FIRST non-underscore field
	// as the title (Who), then Detail (mono box), Status (pill), Requested.
	type permRow struct {
		Who       string `json:"Who"`
		Detail    string `json:"Detail"`
		Status    string `json:"Status,omitempty"`
		Requested string `json:"Requested,omitempty"`
		ID        string `json:"_id"`
		// What is a request's kind in words and From the agent that asked
		// when the row is named for someone else: the lines under the name
		// on a request's card. Underscored so the chat's Security cards,
		// which show every plain field, are unchanged.
		What    string `json:"_what,omitempty"`
		From    string `json:"_from,omitempty"`
		Pending bool   `json:"_pending,omitempty"`
		Managed bool   `json:"_managed,omitempty"` // a standing policy row (Remove; segmented control when it has a Policy)
		// Promotable marks a row scoped to ONE agent, which can be widened to
		// every agent. The all-agents row does not carry it: a control offering
		// to do what is already done is the same fault as one offering a state
		// its row cannot hold.
		Promotable bool   `json:"_promotable,omitempty"`
		Policy     string `json:"_policy,omitempty"`     // allow | ask | block (the segmented state)
		OneShot    bool   `json:"_oneshot,omitempty"`    // one-time decision (Approve/Deny only) — no "Always" grant makes sense (e.g. activating a drafted sub-agent, which the approval consumes)
		Suggested  bool   `json:"_suggestion,omitempty"` // an OFFER, not a request: nothing is blocked on it (see approvalIsSuggestion)
		// Proposal marks an agent's proposal (a rule it suggested): Add it,
		// Not now or No, each no kept so it is not proposed again. Request
		// is a pending row that is not one, the rows Deny / Allow once /
		// Always allow belong on (a row action gates on one field). Pending
		// stays set on both, so a proposal still counts on the badge.
		Proposal bool `json:"_proposal,omitempty"`
		Request  bool `json:"_request,omitempty"`
		// Review marks a held call (approveCallAction), answered by opening
		// it: what it acts on is read then, to keep or untick, so it has
		// no Allow that runs without the list.
		Review bool `json:"_review,omitempty"`
		// NoAsk hides the "Needs approval" segment on a row that cannot hold
		// it. A sandbox does not queue: its network namespace is cut at spawn
		// or it is not, and a switched-off sub-action is gone from the schema
		// rather than waiting on anybody.
		NoAsk bool `json:"_noask,omitempty"`
		// NoBlock is its mirror, for a row whose only two states are ask and
		// allow. "Blocked" is the never-unattended mark and answers a
		// different question; offered here it would read as switching the tool
		// off, which is not what clearing an in-chat prompt does.
		NoBlock bool `json:"_noblock,omitempty"`
		// Kind sorts the row under one of the tabs along the top of the
		// window. Derived from the row ID rather than set at each construction
		// site, for the same reason the agent is: that grammar already exists
		// and two encodings of one fact drift.
		Kind string `json:"_kind,omitempty"`
		// Tool marks a tool row, whose choices are Unset / Always allow / Ask
		// / Never and whose Ask is every call (toolPermissionLadder). Its
		// Unset does what Remove does, so Remove is not offered beside it.
		Tool bool `json:"_tool,omitempty"`
	}
	out := []permRow{}
	// Zone 1 — live pending requests (a decision is blocked on the user), then
	// Zone 1b — suggestions. Both come out of the Authorizations store, but only
	// the first kind is holding anything up, so they are collected separately:
	// requests stay on top and own the rail badge, offers sit below them and are
	// counted nowhere. Mixing them made routine curation look like a permission.
	var suggested []permRow
	for _, a := range ListAuthorizations(RootDB, user) {
		who, detail := approvalDisplay(udb, user, a)
		if approvalIsSuggestion(a.Action) {
			suggested = append(suggested, permRow{
				Who: who, Detail: detail, Status: "Suggested",
				What: approvalKind(a), From: approvalAskedBy(udb, a, who),
				Requested: a.Requested.Local().Format("Jan 2 3:04 PM"),
				ID:        a.ID, Suggested: true,
			})
			continue
		}
		out = append(out, permRow{
			Who: who, Detail: detail, Status: "Pending",
			What: approvalKind(a), From: approvalAskedBy(udb, a, who),
			Requested: a.Requested.Local().Format("Jan 2 3:04 PM"),
			ID:        a.ID, Pending: true,
			// Activating a drafted sub-agent is a ONE-TIME decision — approving it
			// makes the agent live and the authorization disappears, so "Always"
			// has no meaning. Present just Approve / Deny for it.
			OneShot:  a.Action == "activate_sub_agent" || a.Action == outboundWriteAction || a.Action == builderAsOwnerAction,
			Proposal: approvalIsProposal(a.Action),
			Request:  !approvalIsProposal(a.Action) && a.Action != approveCallAction,
			Review:   a.Action == approveCallAction,
		})
	}
	out = append(out, suggested...)
	phases.mark("requests")
	// Zone 2 — standing permission policy per subject (Always allow / Needs
	// approval / Blocked, + Remove).
	// Agent delegation, scoped to the agent doing the delegating. A row with no
	// scope is the one the dispatch surfaces have always read: off limits (or
	// open) to everyone, whatever route is taken to reach the target.
	resolve := func(key string) string {
		if rec, found := findAgentByNameOrID(udb, user, key); found {
			return rec.ID
		}
		return ""
	}
	for _, e := range collapseDelegationAliases(ListDelegationPolicies(RootDB, user), resolve) {
		agentLabel := func(id string) string {
			if rec, found := loadAgent(udb, id); found && rec.Name != "" {
				return rec.Name
			}
			return id
		}
		row := permRow{
			Who: agentLabel(e.Target), Detail: "Agent delegation: from every agent",
			ID: "agent:" + e.Target, Managed: true, Policy: e.Policy,
		}
		if e.Scope != "" {
			row.Detail = "Agent delegation: from " + agentLabel(e.Scope)
			row.ID = "agentfor:" + e.Scope + ":" + e.Target
			row.Promotable = true
		}
		out = append(out, row)
	}
	phases.mark("delegation")
	// Contact messaging, per agent. A grant says WHICH agent may reach this
	// person, because an agent carries a persona and its own rules about what
	// it may say to them: a permission the whole fleet shares is one any other
	// agent can spend, and then those rules hold nothing. An owner who does not
	// want the distinction promotes the row to every agent and stops thinking
	// about it.
	for _, e := range ListContactPolicies(RootDB, user) {
		row := permRow{
			Who: e.Target, Detail: "Contact messaging: every agent",
			ID: "contact:" + e.Target, Managed: true, Policy: e.Policy,
		}
		if e.Scope != "" {
			who := e.Scope
			if rec, found := loadAgent(udb, e.Scope); found && rec.Name != "" {
				who = rec.Name
			}
			row.Detail = "Contact messaging: " + who
			row.ID = "contactfor:" + e.Scope + ":" + e.Target
			// Only a scoped row can be promoted. Offering it on the row that
			// already covers everything is a button that does what has been
			// done, which is the same fault as a control offering a state its
			// row cannot hold.
			row.Promotable = true
		}
		out = append(out, row)
	}
	phases.mark("contacts")
	// Hosts the owner decided about sending changes to (core/outbound_write.go):
	// writes to a host no credential covers ask unless it is here. One row per
	// host, binding every agent, because the trust is the owner's: a tool tried
	// on one agent and handed to another must not start asking again.
	// A whole domain is its own row, keyed apart from a site of the same
	// name: the two are separate entries, and the site's decides for it.
	for _, e := range ListWriteHostPolicies(RootDB, user) {
		row := permRow{
			Who: e.Target, Detail: "Sending changes (POST, PUT, PATCH, DELETE) to this host, and a script's proxy connecting to it: every agent",
			ID: "writehost:" + e.Target, Managed: true, Policy: e.Policy,
		}
		if e.Domain {
			row.Who = e.Target + " (whole domain)"
			row.Detail = "Sending changes (POST, PUT, PATCH, DELETE) to this domain and every site under it, and a script's proxy connecting to them: every agent. A site with its own entry follows that instead"
			row.ID = "writedomain:" + e.Target
		}
		out = append(out, row)
	}
	// Zone 3 — autonomous-run tool grants: the tools you "Always allowed" a
	// scheduled/standing agent to run unattended (AutoApproveTools). Surfaced so
	// the grant isn't invisible after approval; Remove revokes it, and the tool
	// re-queues on its next unattended fire.
	//
	// NO Policy, deliberately, so these get no segmented control.
	//
	// They used to carry Policy "allow" and so rendered the same three-way
	// Always allow / Needs approval / Blocked control the agent and contact rows
	// get. On those the middle option is a real stored state and the row stays,
	// showing it. Here there is no such state to store: the grant is the tool's
	// presence in AutoApproveTools and nothing else, so choosing "Needs
	// approval" revoked it and the row vanished — the control offering a state
	// its own row cannot hold, and a click reading as the setting being lost
	// rather than as the deliberate revoke it was.
	//
	// Remove already says what it does and asks first. That is the honest
	// control for a binary grant.
	//
	// Built from the UNION of the grants and the recorded decisions. A grant
	// with no record predates this table (or was made by approving a request,
	// which writes the list directly), and must still appear; a record with no
	// grant is the "needs approval" state, which exists only here and is the
	// whole reason the table does. Name resolution is per agent, so the grants
	// are walked first and the records fill in what they did not cover.
	phases.mark("write hosts")
	seenTool := map[string]bool{}
	agentName := map[string]string{}
	agents := listAgents(udb, user)
	phases.mark(fmt.Sprintf("list %d agents", len(agents)))
	for _, ag := range agents {
		agentName[ag.ID] = firstNonEmptyStr(ag.Name, ag.ID)
		for _, tool := range ag.AutoApproveTools {
			seenTool[ag.ID+"\x00"+tool] = true
			// A grant that grants nothing is not a permission, and listing it as
			// one is how this page came to show rows for tools that were never
			// gated: names approved under the old rule, which refused every
			// NeedsConfirm tool, and left behind when the rule became "a tool
			// attached to an agent is a tool it may use". The gate allows those
			// with or without the entry. So the row appears only while the grant
			// is load-bearing, which is while the tool would otherwise ask.
			confirmChecks++
			began := time.Now()
			confirms := toolAlwaysConfirms(udb, user, nil, tool)
			confirmCost += time.Since(began)
			if !confirms {
				continue
			}
			out = append(out, permRow{
				Who:     agentName[ag.ID],
				Detail:  "Autonomous tool: " + tool,
				ID:      "autotool:" + ag.ID + ":" + tool,
				Managed: true, Policy: PolicyAllow, Tool: true, NoAsk: true,
			})
		}
		// The other half of the same decision, and the one with nothing
		// conditional about it: a mark the owner made, which the runner refuses
		// on without asking. Listed whatever the tool's credential says, because
		// unlike a grant it is never inert.
		for _, tool := range ag.NoUnattendedTools {
			seenTool[ag.ID+"\x00"+tool] = true
			out = append(out, permRow{
				Who:     agentName[ag.ID],
				Detail:  "Never unattended: " + tool,
				ID:      "autotool:" + ag.ID + ":" + tool,
				Managed: true, Policy: PolicyBlock, Tool: true, NoAsk: true,
			})
		}
		// The WORKSPACE decisions, which are about the sandbox rather than a
		// tool and so had nowhere on this page to be seen or taken back. They
		// were set in the editor and reviewable nowhere.
		//
		// EVERY agent, not only the narrowed ones. This used to appear only
		// while the restriction was set, on the rule that a row shows up while
		// its decision is load-bearing, and the reasoning was that a page
		// listing every agent should not grow inert rows for the agents that
		// narrowed nothing.
		//
		// That was wrong twice. The state is a plain bool, so "allowed" and
		// "never decided" are the same value: setting an agent back to allowed
		// DELETED the row you had just used, which reads as the click having
		// failed. And an agent whose workspace can reach the network is not an
		// inert row, it is the answer to the question somebody opens this page
		// to ask. Who can reach the network is only legible next to who
		// cannot.
		//
		// The page is scoped to ONE agent, so this is a single row rather
		// than one per agent. The sub-action rows below deliberately do NOT
		// list exhaustively: those are (grouped tool x action) and listing
		// every action of thirteen grouped tools would bury the page.
		//
		// NoAsk, because "Needs approval" is not a state either can hold.
		// Nothing queues a sandbox: the namespace is cut at spawn or it is
		// not. Offering the segment would be offering something that cannot be
		// stored, which is what its own doc warns against.
		wsPolicy, wsDetail := PolicyAllow, "Workspace may reach the network"
		began := time.Now()
		wsNet := agentWorkspaceNetwork(RootDB, ag)
		workspaceCost += time.Since(began)
		if !wsNet {
			wsPolicy, wsDetail = PolicyBlock, "Workspace may not reach the network"
		}
		out = append(out, permRow{
			Who:     agentName[ag.ID],
			Detail:  wsDetail,
			ID:      "workspace:" + ag.ID + ":network",
			Managed: true, Policy: wsPolicy, NoAsk: true,
		})
		for _, pair := range ag.DisabledToolActions {
			if pair = strings.TrimSpace(pair); pair == "" {
				continue
			}
			out = append(out, permRow{
				Who:     agentName[ag.ID],
				Detail:  "Switched off: " + strings.Replace(pair, "/", " - ", 1),
				ID:      "subaction:" + ag.ID + ":" + pair,
				Managed: true, Policy: PolicyBlock, NoAsk: true,
			})
		}
	}
	// Tools set to ask before every call, in CHAT. One row per tool and not
	// per agent, because the flag lives on the tool record: a tool's riskiness
	// is a property of the tool, and two agents holding it must not disagree
	// about whether it asks.
	//
	// Its state is "ask" and its only other state is "allow". Blocked is the
	// unattended mark and belongs to a different question, so the segment is
	// hidden rather than offered to mean something it does not.
	//
	// EVERY tool of the user's, not only the ones currently asking. The flag
	// is a plain bool on the tool record, so "allow" and "never decided" are
	// the same value, and listing only the true ones made the control delete
	// itself: you clicked Always allow and the row vanished, which reads as
	// the click having failed rather than having worked.
	//
	// The autotool rows beside these never had the problem because they keep
	// their own decision record. This is the same fix without a second store:
	// show the whole set and let each row carry its state. It is also the
	// honest shape for a security page - "supervised" is only meaningful next
	// to the things that are not.
	phases.mark("agent rows")
	fleetAsks := map[string]bool{}
	for _, n := range AskInChatTools(AuthDB(), user, "") {
		fleetAsks[n] = true
	}
	phases.mark("ask-in-chat list")
	persistent := LoadPersistentTempTools(AuthDB(), user)
	phases.mark(fmt.Sprintf("load %d tools", len(persistent)))
	fleetAllows := chatAllowSet(user, "")
	for _, pt := range persistent {
		policy, detail := policyUnset, "In chat: each agent's own row decides, else the tool's default"
		switch {
		case fleetAsks[pt.Tool.Name]:
			policy, detail = PolicyAsk, "Asks on every call, in chat, on every agent"
		case fleetAllows[pt.Tool.Name]:
			policy, detail = PolicyAllow, "Runs without asking, in chat, on every agent without its own answer"
		}
		out = append(out, permRow{
			Who:     pt.Tool.Name,
			Detail:  detail,
			ID:      "confirmtool:" + pt.Tool.Name,
			Managed: true, Policy: policy, NoBlock: true, Tool: true, NoAsk: true,
		})
	}
	phases.mark("tool rows")
	for _, p := range listAutoToolPolicies(RootDB, user) {
		if seenTool[p.AgentID+"\x00"+p.Tool] {
			continue // already listed from the grant, which is the same fact
		}
		who, ok := agentName[p.AgentID]
		if !ok {
			continue // a decision about an agent that is gone is not actionable
		}
		detail := "Autonomous tool: " + p.Tool
		switch p.Policy {
		case PolicyBlock:
			detail = "Never unattended: " + p.Tool
		case PolicyAsk:
			detail = "Held when nobody is watching: " + p.Tool
		}
		out = append(out, permRow{
			Who:     who,
			Detail:  detail,
			ID:      "autotool:" + p.AgentID + ":" + p.Tool,
			Managed: true, Policy: p.Policy, Tool: true, NoAsk: true,
		})
	}
	// Narrow to the agent this page was opened from. These are the permissions
	// OF AN AGENT, not of the fleet: a page mixing every agent's decisions
	// answers "what have I decided somewhere" when the question is "what can
	// THIS one do", and leaves the reader filtering in their head on a security
	// surface, which is where that goes wrong most expensively.
	//
	// A row that binds EVERY agent is kept. A contact policy with no scope, or
	// a tool set to ask wherever it appears, governs this agent too, and
	// dropping it would let the page lie by omission, which is the dangerous
	// direction here.
	phases.mark("autotool decisions")
	want := strings.TrimSpace(r.URL.Query().Get("agent"))
	// kind narrows to one tab's worth. Server-side, because each tab on the
	// Security page asks for its own rows: a client-side filter would have
	// every tab fetch every row and hide most of them, and a count in a tab
	// heading would then be counting things the tab is not showing.
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	// scope separates a decision made for THIS agent from one that binds every
	// agent. They were listed together, which is the thing that makes a
	// permission surface hard to read: the reader cannot tell what they are
	// looking at without decoding a row id, and the two are set in different
	// places and mean different things.
	//
	// "agent" keeps only this agent's own; "fleet" keeps only the ones that
	// bind everything. Empty keeps both, which is what the cross-agent ledger
	// still wants.
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	kept := make([]permRow, 0, len(out))
	for _, row := range out {
		rowAgent := permRowAgent(row.ID)
		if want != "" && rowAgent != "" && rowAgent != want {
			continue
		}
		switch scope {
		case "agent":
			if rowAgent == "" {
				continue
			}
		case "fleet":
			if rowAgent != "" {
				continue
			}
		}
		row.Kind = permRowKind(row.ID)
		if kind != "" && row.Kind != kind {
			continue
		}
		kept = append(kept, row)
	}
	phases.mark(fmt.Sprintf("filter %d of %d rows", len(kept), len(out)))
	return kept, nil
}

// consolePermissionsSlow is when a permissions refresh names its phases in the
// log. Below the third of a second it typically takes, so the first few after
// a restart say where that goes; a tuned one stays quiet.
const consolePermissionsSlow = 250 * time.Millisecond

// permRowKind sorts a row under one of the tabs along the top of the window.
//
// Four subjects, because they are four different questions somebody arrives
// with: which tools does it have and do they need watching, what may its
// sandbox reach, who may it talk to, and what may it hand work to. A single
// undifferentiated list made the reader do that sorting in their head.
//
// A pending request carries no prefix, so it lands under "requests" and shows
// on the All tab, which is the one the window opens on. That is deliberate:
// something blocking a run must not be filed behind a tab nobody clicked.
func permRowKind(id string) string {
	kind, _, found := strings.Cut(id, ":")
	if !found {
		return "requests"
	}
	switch kind {
	case "confirmtool", "autotool", "subaction":
		return "tools"
	case "workspace", "writehost":
		return "workspace"
	case "contact", "contactfor":
		return "access"
	case "agent", "agentfor":
		return "delegation"
	}
	return "requests"
}

// permRowAgent returns the agent a permissions row is about, or "" when it
// binds every agent.
//
// Read back out of the row ID rather than carried as a second field, because
// that grammar already exists and is already what handleConsolePermissionPolicy
// parses from the other end. Two encodings of one fact drift; one does not.
func permRowAgent(id string) string {
	kind, rest, found := strings.Cut(id, ":")
	if !found {
		return "" // a pending request, which is always the user's to see
	}
	switch kind {
	case "agentfor", "contactfor", "autotool", "workspace", "subaction":
		// The agent leads and its subject follows, which is why it leads: the
		// subject carries its own colon or slash and neither has to be escaped.
		if a, _, ok := strings.Cut(rest, ":"); ok {
			return a
		}
	}
	// agent: / contact: / confirmtool: bind every agent by construction.
	return ""
}

// removeAutoApproveTool revokes a standing autonomous-tool grant from an agent.
func removeAutoApproveTool(udb Database, agentID, tool string) {
	rec, ok := loadAgent(udb, agentID)
	if !ok {
		return
	}
	var kept []string
	changed := false
	for _, t := range rec.AutoApproveTools {
		if t == tool {
			changed = true
			continue
		}
		kept = append(kept, t)
	}
	if changed {
		rec.AutoApproveTools = kept
		if _, err := saveAgent(udb, rec); err != nil {
			Log("[console.perm] revoke autonomous tool %s/%s failed: %v", agentID, tool, err)
		}
	}
}

// handleConsolePrivileges is the write side of the inline privileges card: it
// applies the same edits the Permissions pane and the agent editor make, to the
// same AgentRecord, for an agent the CALLER owns.
//
// The card is a shortcut, never an authority. The model can emit a card; only a
// request carrying the owner's session can change anything, and the record is
// loaded from that user's own store — an id belonging to someone else simply
// isn't there. POST body:
//
//	{"agent_id":"...","tools":{"send_message":"allow","call_x":"ask"},
//	 "flags":{"fleet":true,"exposed":false}}
//
// Tool policy is binary: "allow" pre-authorizes the tool for unattended runs
// (AutoApproveTools), anything else revokes so it queues again on its next
// fire. Flags map to the capability toggles by their form field names.
func (T *OrchestrateApp) handleConsolePrivileges(c *jsonapi.Call, body struct {
	AgentID string            `json:"agent_id"`
	Tools   map[string]string `json:"tools"`
	Flags   map[string]bool   `json:"flags"`
}) (any, error) {
	r := c.R
	user := c.User
	udb := UserDB(T.DB, user)
	rec, found := loadAgent(udb, strings.TrimSpace(body.AgentID))
	if !found {
		return nil, jsonapi.NotFound("no such agent")
	}
	// A sub-agent's posture is the framework's to decide (it carries its
	// parent's authority and is never published on its own), so the card shows
	// those rows locked and the server refuses them too — a locked control that
	// only the UI enforces is not a control.
	if strings.TrimSpace(rec.OwnedBy) != "" && len(body.Flags) > 0 {
		return nil, jsonapi.Status(http.StatusConflict, "a sub-agent's capabilities follow its parent")
	}
	for tool, policy := range body.Tools {
		tool = strings.TrimSpace(tool)
		if tool == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(policy), "allow") {
			rec.AutoApproveTools = appendUnique(rec.AutoApproveTools, tool)
			continue
		}
		var kept []string
		for _, t := range rec.AutoApproveTools {
			if t != tool {
				kept = append(kept, t)
			}
		}
		rec.AutoApproveTools = kept
	}
	// Flags whose ON was filed as a request rather than applied. Reported back
	// so the UI can leave the box clear and say who it is waiting on, instead
	// of showing a capability that is not actually live.
	var requested []string
	for field, on := range body.Flags {
		switch strings.TrimSpace(field) {
		case "fleet":
			rec.Fleet = on
		// REACH. Turning this on lets every signed-in user of the deployment
		// use the agent, which is the same reach a shared app has and has
		// needed an administrator since v0.6.710; an agent is the larger
		// grant, since it carries its owner's tools, documents and skills.
		// Turning OFF stays direct: nobody needs permission to stop sharing.
		// See agent_promotion.go.
		case "exposed":
			if T.agentPublishNeedsApproval(r, user, rec.ID, "exposed", on, rec.Everyone) {
				requested = append(requested, "exposed")
				continue
			}
			rec.Everyone = on
		// PRESENTATION. A card on the dashboard and a page at /agents/<slug>,
		// for the people who can already use the agent. It grants nothing, so
		// it asks nobody: a shortcut to something you already have is not a
		// decision anybody else has a stake in. This used to be the same flag
		// as the reach above, which meant an owner could not add a shortcut
		// without widening who could use it.
		case "show_on_dashboard":
			rec.ShowOnDashboard = on
		case "allow_builder_dispatch":
			rec.AllowBuilderDispatch = on
		// Reads every agent's runs (runSight in operator_run_tools.go). The owner's own call;
		// a sub-agent was refused above.
		case "run_overseer":
			rec.RunOverseer = on
		default:
			return nil, jsonapi.BadRequest("unknown capability " + field)
		}
	}
	if _, err := saveAgent(udb, rec); err != nil {
		Log("[console.privileges] save %s failed: %v", rec.ID, err)
		return nil, jsonapi.Status(http.StatusInternalServerError, "could not save")
	}
	if len(requested) > 0 {
		// A body rather than 204, because "requested" and "done" are different
		// outcomes and a caller that cannot tell them apart will show the
		// capability as live when an administrator has not looked at it yet.
		return map[string]any{"ok": true, "requested": requested}, nil
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// appendUnique adds s to list unless it's already there.
func appendUnique(list []string, s string) []string {
	for _, v := range list {
		if v == s {
			return list
		}
	}
	return append(list, s)
}

// handleConsolePermissionPolicy sets a subject's standing policy.
// POST ?id=<agent:...|contact:...>&value=<allow|ask|block>.
func (T *OrchestrateApp) handleConsolePermissionPolicy(c *jsonapi.Call, body *struct {
	Policy string `json:"_policy"` // a table row's segmented control
}) (any, error) {
	r := c.R
	user := c.User
	kind, target, found := strings.Cut(strings.TrimSpace(r.URL.Query().Get("id")), ":")
	value := strings.TrimSpace(r.URL.Query().Get("value"))
	// A segmented control on a TABLE row sends the new value as a JSON body
	// keyed by its field; the card list sends it as ?value=. Same decision and
	// the same setter below, so this reads whichever arrived rather than
	// growing a second endpoint that would have to be kept in step.
	if value == "" && body != nil {
		value = strings.TrimSpace(body.Policy)
	}
	if !found || target == "" {
		return nil, jsonapi.BadRequest("bad id")
	}
	switch kind {
	case "agent":
		setDelegationDecision(user, "", target, value)
	case "agentfor":
		if from, tgt, ok := strings.Cut(target, ":"); ok && tgt != "" {
			setDelegationDecision(user, from, tgt, value)
		}
	case "writehost", "writedomain":
		if err := SetWriteHostPolicy(RootDB, user, PolicyEntry{Target: target, Policy: value, Domain: kind == "writedomain"}); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	case "contact":
		SetContactPolicy(RootDB, user, "", target, value)
	case "contactfor":
		// Scoped to one agent, in the shape autotool already uses: the agent
		// leads and the subject follows, so neither has to be escaped.
		if aid, handle, ok := strings.Cut(target, ":"); ok && handle != "" {
			SetContactPolicy(RootDB, user, aid, handle, value)
		}
	case "confirmtool":
		// Keyed by TOOL, not agent: Ask is the flag on the tool record, Always
		// allow its own mark, Unset neither. No Never: that is the unattended
		// mark and is not this control's question.
		// Fleet-wide here, deliberately: this row is the one that binds EVERY
		// agent, which is what permRowAgent reports it as. A decision for one
		// agent is set on that agent's Security page, where the tool row
		// carries it.
		if value != PolicyAllow && value != PolicyAsk && value != policyUnset {
			return nil, jsonapi.BadRequest("in chat a tool is Default, Always allow or Ask")
		}
		if !setChatChoice(user, "", target, value) {
			return nil, jsonapi.Status(http.StatusInternalServerError, "could not record that")
		}
	case "workspace":
		// The sandbox's own reach. Two states only, and "allow" CLEARS the
		// mark rather than storing one: the absence is the permission.
		if aid, what, ok := strings.Cut(target, ":"); ok && what == "network" {
			udb := UserDB(T.DB, user)
			if rec, found := loadAgent(udb, aid); found && rec.Owner == user {
				// Writes the tri-state and clears the legacy bool, so the two
				// cannot disagree and the resolver is not reading a stale
				// block underneath a fresh allow.
				rec.WorkspaceNetwork = settingOn
				if value == PolicyBlock {
					rec.WorkspaceNetwork = settingOff
				}
				rec.WorkspaceNoNetwork = false
				if _, err := saveAgent(udb, rec); err != nil {
					return nil, jsonapi.Status(http.StatusInternalServerError, err.Error())
				}
			}
		}
	case "subaction":
		// tool/action carries its own slash, so the agent leads and the pair
		// follows and neither has to be escaped.
		if aid, pair, ok := strings.Cut(target, ":"); ok && pair != "" {
			udb := UserDB(T.DB, user)
			if rec, found := loadAgent(udb, aid); found && rec.Owner == user {
				kept := []string{}
				for _, p := range rec.DisabledToolActions {
					if strings.TrimSpace(p) != pair {
						kept = append(kept, p)
					}
				}
				if value == PolicyBlock {
					kept = append(kept, pair)
				}
				rec.DisabledToolActions = kept
				if _, err := saveAgent(udb, rec); err != nil {
					return nil, jsonapi.Status(http.StatusInternalServerError, err.Error())
				}
			}
		}
	case "autotool":
		// Records the decision and makes the grant match it. "ask" keeps a
		// record where the list cannot hold one, so the row stays showing the
		// state you chose instead of disappearing as though the click failed.
		if aid, tool, ok := strings.Cut(target, ":"); ok && tool != "" {
			setAutoToolPolicy(RootDB, UserDB(T.DB, user), user, aid, tool, value)
		}
	default:
		return nil, jsonapi.BadRequest("unknown subject")
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleConsolePermissionRemove forgets a subject's policy entirely (back to
// the ask default, dropped from the list). POST ?id=<agent:...|contact:...>.
func (T *OrchestrateApp) handleConsolePermissionRemove(c *jsonapi.Call, _ struct{}) (any, error) {
	r := c.R
	user := c.User
	kind, target, found := strings.Cut(strings.TrimSpace(r.URL.Query().Get("id")), ":")
	if !found || target == "" {
		return nil, jsonapi.BadRequest("bad id")
	}
	switch kind {
	case "agent":
		removeDelegationDecision(user, "", target)
	case "agentfor":
		if from, tgt, ok := strings.Cut(target, ":"); ok && tgt != "" {
			removeDelegationDecision(user, from, tgt)
		}
	case "writehost", "writedomain":
		SetWriteHostPolicy(RootDB, user, PolicyEntry{Target: target, Domain: kind == "writedomain"})
	case "contact":
		RemoveContactPolicy(RootDB, user, "", target)
	case "contactfor":
		if aid, handle, ok := strings.Cut(target, ":"); ok && handle != "" {
			RemoveContactPolicy(RootDB, user, aid, handle)
		}
	case "autotool":
		if aid, tool, ok := strings.Cut(target, ":"); ok && tool != "" {
			removeAutoToolPolicy(RootDB, UserDB(T.DB, user), user, aid, tool)
		}
	case "confirmtool":
		setChatChoice(user, "", target, policyUnset)
	default:
		return nil, jsonapi.BadRequest("unknown subject")
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleConsolePermissionPromote widens one agent's grant, contact or
// delegation, to every agent the owner has.
//
// The scoped row is the default because a permission and a guardrail have to
// share a scope, and this is the escape hatch for when that distinction is not
// worth the owner's attention. It writes the all-agents row and DROPS the
// scoped one, because leaving both would leave a row claiming to decide
// something that the row above it already decided.
//
// It does not touch any OTHER agent's row. Promoting is "everyone else may too",
// not "everyone now agrees with this one": an agent the owner has deliberately
// blocked from this contact stays blocked, which is the precedence rule the
// resolution follows everywhere else.
func (T *OrchestrateApp) handleConsolePermissionPromote(c *jsonapi.Call, _ struct{}) (any, error) {
	r := c.R
	user := c.User
	kind, target, found := strings.Cut(strings.TrimSpace(r.URL.Query().Get("id")), ":")
	if !found || (kind != "contactfor" && kind != "agentfor") {
		return nil, jsonapi.BadRequest("only a grant scoped to one agent can be promoted")
	}
	aid, subject, ok := strings.Cut(target, ":")
	if !ok || subject == "" {
		return nil, jsonapi.BadRequest("bad id")
	}
	if kind == "agentfor" {
		policy := DelegationPolicy(RootDB, user, aid, subject)
		setDelegationDecision(user, "", subject, policy)
		removeDelegationDecision(user, aid, subject)
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	policy := ContactPolicy(RootDB, user, aid, subject)
	SetContactPolicy(RootDB, user, "", subject, policy)
	RemoveContactPolicy(RootDB, user, aid, subject)
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleConsolePermissionNarrow is promote's opposite: it takes a decision
// that binds every agent and makes it this agent's alone.
//
// The pair is what makes the two scopes usable. Without it a decision can only
// ever widen, so an owner who granted something fleet-wide once has no way
// back except to remove it and remember to set it again on the one agent that
// needed it - and in between, nothing has it.
//
// It MOVES, like promote does. Leaving both would be two records for one
// decision, and the fleet one would go on binding every other agent while the
// page showed the narrow one as the answer.
//
// This takes reach AWAY from every other agent, which is the direction that
// needs saying out loud rather than the one that grants.
func (T *OrchestrateApp) handleConsolePermissionNarrow(c *jsonapi.Call, _ struct{}) (any, error) {
	r := c.R
	user := c.User
	agentID := strings.TrimSpace(r.URL.Query().Get("agent"))
	kind, subject, found := strings.Cut(strings.TrimSpace(r.URL.Query().Get("id")), ":")
	if !found || subject == "" || agentID == "" {
		return nil, jsonapi.BadRequest("bad id")
	}
	switch kind {
	case "agent":
		policy := DelegationPolicy(RootDB, user, "", subject)
		setDelegationDecision(user, agentID, subject, policy)
		removeDelegationDecision(user, "", subject)
	case "contact":
		policy := ContactPolicy(RootDB, user, "", subject)
		SetContactPolicy(RootDB, user, agentID, subject, policy)
		RemoveContactPolicy(RootDB, user, "", subject)
	default:
		return nil, jsonapi.BadRequest("only a decision that binds every agent can be narrowed")
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// operatorApprovalRecipient renders a human-readable recipient for a phantom
// messaging approval. When the message was addressed by chat_id (e.g. a group,
// which has no single handle), it resolves the chat to its display name/handle
// via the bridge so the approval row names WHO it's going to — otherwise the
// row would show a bare chat id (or nothing) and the user couldn't tell.
func operatorApprovalRecipient(owner string, a Authorization) string {
	if strings.TrimSpace(a.Handle) != "" {
		return a.Handle
	}
	if strings.TrimSpace(a.ChatID) != "" {
		if link, ok := ActiveMessagingLink(); ok {
			if s, ok := link.DescribeChat(owner, a.ChatID); ok {
				switch {
				case s.DisplayName != "" && s.Handle != "":
					return s.DisplayName + " (" + s.Handle + ")"
				case s.DisplayName != "":
					return s.DisplayName
				case s.Handle != "":
					return s.Handle
				}
			}
		}
		return a.ChatID
	}
	return "(unknown recipient)"
}

// handleConsolePermissionGrant CREATES a decision for one agent, rather than
// reshaping one that already exists.
//
// Every other control on this page acts on a decision that is already there:
// change its policy, widen it to every agent, narrow it back, forget it. None
// of them can originate one, so a decision could only be born from something
// REQUESTING it - an agent tried, you approved, a record appeared.
//
// That left a gap with no way across. Narrowing a fleet-wide decision gives it
// to one agent and removes the fleet record, so the second agent that wanted
// it had lost it and its own page offered nothing: both bands list what
// exists, and nothing existed for it any more.
//
// Per agent, always. The fleet-wide form is reached by granting here and then
// widening, which keeps "this binds everything" a deliberate second step
// rather than something you can do by accident on the way in.
func (T *OrchestrateApp) handleConsolePermissionGrant(c *jsonapi.Call, body struct {
	Subject string `json:"subject"`
	Value   string `json:"value"`
	// Covers, for a site: "domain" lists the whole domain, anything else the
	// one site.
	Covers string `json:"covers"`
}) (any, error) {
	r := c.R
	user, udb := c.User, c.UDB
	agentID := strings.TrimSpace(r.URL.Query().Get("agent"))
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if agentID == "" {
		return nil, jsonapi.BadRequest("agent required")
	}
	subject := strings.TrimSpace(body.Subject)
	value := strings.TrimSpace(body.Value)
	if subject == "" {
		return nil, jsonapi.BadRequest("nothing named to grant")
	}
	// A policy the gate does not know reads as SOME state on the page and
	// behaves as none, so it is refused rather than stored.
	if value != PolicyAllow && value != PolicyAsk && value != PolicyBlock {
		return nil, jsonapi.BadRequest("policy must be allow, ask or block")
	}
	switch kind {
	case "writehost":
		// The owner's, for every agent: the agent in the URL is only the page
		// it was added from (outbound_write.go says why it is not per agent).
		domain := body.Covers == "domain"
		if domain {
			// The way people write "everything under": the list takes the name.
			subject = strings.TrimPrefix(strings.TrimPrefix(subject, "*."), ".")
		}
		host, why := SiteFromInput(subject)
		if why != "" {
			return nil, jsonapi.BadRequest(why)
		}
		if err := SetWriteHostPolicy(RootDB, user, PolicyEntry{Target: host, Policy: value, Domain: domain}); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	case "contact":
		SetContactPolicy(RootDB, user, agentID, subject, value)
	case "agent":
		// Its own id, which would be a decision about talking to itself.
		if subject == agentID {
			return nil, jsonapi.BadRequest("an agent does not dispatch to itself")
		}
		// A decision about an agent the dispatch policy does not reach can
		// never fire: the call is refused a layer earlier, before anything
		// here is consulted. Storing it would leave a row on the page saying
		// "always allow" about a call that does not happen, which is worse
		// than refusing to write it.
		if caller, ok := loadAgent(udb, agentID); ok {
			// A parent always reaches its own sub-agent, so a Block there
			// would read as a setting and do nothing.
			if target, ok := loadAgent(udb, subject); ok && value == PolicyBlock && ownSubAgent(caller, target) {
				return nil, jsonapi.BadRequest(agentName(target) + " is a sub-agent of this agent, and an agent can always call its own sub-agents. " +
					"To stop it being used, delete the sub-agent or narrow its tools.")
			}
			if target, ok := loadAgent(udb, subject); ok && !dispatchReachable(caller, target) {
				return nil, jsonapi.BadRequest("this agent's dispatch policy does not reach " + agentName(target) +
					", so a decision about it could never take effect. Widen the policy above first, or pick a target it can already call.")
			}
		}
		setDelegationDecision(user, agentID, subject, value)
	default:
		return nil, jsonapi.BadRequest("unknown kind " + kind)
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleConsolePermissionAudience sets who may RUN an agent: everyone signed
// in, or only the people its owner names.
//
// Its own door rather than the record PATCH, because publishing is not the
// owner's to apply. It reaches every signed-in user, so it is REQUESTED and
// takes effect once an administrator approves; turning it back is direct,
// since nobody needs permission to stop sharing. That rule has one enforcement
// point, agentPublishNeedsApproval, and this goes through it like the
// privileges card does.
//
// It reads the "everyone" key and ignores the rest of the body. A FormPanel
// sends back the whole record it loaded, and the alternative - a panel with no
// Source - could not show which audience is currently set.
//
// NOT the legacy "exposed" flag, which is read-only and migrates to two
// decisions at once: everyone may use it, AND put a card on the dashboard.
// Those were deliberately split, and writing the old flag would weld them
// back together.
func (T *OrchestrateApp) handleConsolePermissionAudience(call *jsonapi.Call, body map[string]any) (any, error) {
	r := call.R
	user, udb := call.User, call.UDB
	rec, found := findAgentByNameOrID(udb, user, strings.TrimSpace(r.URL.Query().Get("agent")))
	if !found {
		return nil, errNotFound
	}
	field, current := "exposed", rec.Everyone
	raw, present := body["everyone"]
	if !present {
		return nil, jsonapi.BadRequest("no reach flag given")
	}
	on := truthyPatchValue(raw)
	if on == current {
		return jsonapi.Empty(http.StatusNoContent), nil // already what was asked for
	}
	if T.agentPublishNeedsApproval(r, user, rec.ID, field, on, current) {
		// A body rather than 204: "requested" and "done" are different
		// outcomes, and a caller that cannot tell them apart shows the agent
		// as published while an administrator has not looked at it yet.
		return map[string]any{"ok": true, "requested": []string{field}}, nil
	}
	rec.Everyone = on
	if _, err := saveAgent(udb, rec); err != nil {
		return nil, jsonapi.Status(http.StatusInternalServerError, err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}
