package orchestrate

import (
	"context"
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// resolveApproval approves a queued delegation: optionally pre-authorizes the
// agent (always-allow), drops the pending entry, and runs the delegation async
// (the result lands in Activity / the run-ledger).
// approvalRequester names the agent a queued request came FROM, which is the
// agent a standing grant should be written for.
//
// A send carries its requester on Agent (the agent running when it asked);
// FromAgent is set on the paths that queue on behalf of somebody else and takes
// precedence there, because that is the one whose rules the grant gets spent
// under. Empty means nothing identified itself, and an unattributable grant
// falls back to all-agents rather than being dropped: the owner said yes to
// something, and losing the yes would re-queue it forever.
func approvalRequester(a Authorization) string {
	if from := strings.TrimSpace(a.FromAgent); from != "" {
		return from
	}
	return strings.TrimSpace(a.Agent)
}

func (T *OrchestrateApp) resolveApproval(c *jsonapi.Call, always bool, picked *[]string) (any, error) {
	r := c.R
	user, udb := c.User, c.UDB
	a, found := GetAuthorization(RootDB, user, r.URL.Query().Get("id"))
	if !found {
		return nil, jsonapi.NotFound("no such authorization")
	}
	DeleteAuthorization(RootDB, user, a.ID)
	RecordActivity(r, activity.Approval, user, approvalActivity(udb, user, a, map[bool]string{true: "approved and always allowed", false: "approved"}[always]))
	// activate_sub_agent: a dispatched Builder drafted this sub-agent and held it
	// for approval. Approval just clears the PendingApproval hold so it goes
	// live — no delegation runs. ("Always allow" has no meaning here.)
	if a.Action == "activate_sub_agent" {
		if rec, ok := loadAgent(udb, a.Agent); ok {
			rec.PendingApproval = false
			if _, err := saveAgent(udb, rec); err != nil {
				Log("[operator.approval] activate_sub_agent %s save failed: %v", a.Agent, err)
			}
		}
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	// build_agent: a non-Fleet agent asked (via request_build) to have a sub-agent
	// built. The user approving THIS is the human-in-the-loop the Fleet gate
	// protects — so now run Builder on the requester's behalf. a.FromAgent rides
	// as the dispatch origin, which runAgentSyncConfirm turns into the sub-session
	// DispatchParentAgentID, so Builder's create_agent stamps OwnedBy=<requester>
	// exactly as a live Fleet dispatch would. Builder's own creation then queues
	// its usual activate_sub_agent approval, so the built agent still lands
	// held-for-activation — this approval authorizes the BUILD, the next the
	// switch-on. Async, like the delegate approval below.
	// approve_change: a change to something that already existed, tried with
	// nobody watching (change_approval.go). Approving runs that agent again to
	// make that one change, and nothing more.
	if a.Action == changeApprovalAction {
		T.runApprovedChange(a)
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	// approve_call: one call a run nobody watched was held from making. It
	// runs now, once, on what the Review left ticked, and the person sees what
	// came of it. Not on the request's context: closing the page does not stop
	// a call already allowed. "Always" grants nothing here.
	if a.Action == approveCallAction {
		return map[string]string{"result": T.runHeldCall(context.WithoutCancel(r.Context()), a, picked)}, nil
	}
	// propose_rule: an agent suggested a rule of its own (propose_rule.go).
	// Approving adds it to the agent's Rules.
	if a.Action == proposeRuleAction {
		if err := addAgentRule(udb, a.Agent, a.Brief); err != nil {
			Log("[operator.approval] propose_rule %s save failed: %v", a.Agent, err)
		}
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	// builder_as_owner: a Builder job an agent sent touched a tool the agent
	// may not use (builder_owner_job.go). Approving runs it as the owner.
	if a.Action == builderAsOwnerAction {
		go T.runApprovedOwnerJob(a)
		Log("[operator.approval] builder_as_owner approved: running Builder as owner=%s for requester=%s", a.Owner, a.FromAgent)
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	if a.Action == buildAgentAction {
		go T.runApprovedDelegation(a, "builder")
		Log("[operator.approval] build_agent approved: dispatching Builder for owner=%s requester=%s", a.Owner, a.FromAgent)
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	// outbound_write: an unattended run was held from sending to a host no
	// credential covers. Approving trusts the host for every agent the owner
	// has, so the next run sends (outbound_write.go).
	if a.Action == outboundWriteAction {
		SetWriteHostPolicy(RootDB, user, PolicyEntry{Target: a.Handle, Policy: PolicyAllow})
		Log("[outbound] %s approved %s: trusted for every agent", user, a.Handle)
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	// autonomous_tool: an unattended (standing/scheduled) fire wanted a
	// NeedsConfirm tool the agent isn't pre-authorized for. Approving adds the tool
	// to the PARENT's AutoApproveTools when the requester is a sub-agent — the grant
	// is inherited down the ownership chain, so the owner authorizes ONCE at the
	// parent and every sub-agent inherits it (autonomousApprovedSet), rather than
	// re-approving the same tool per sub-agent. Top-level agents grant on themselves.
	if a.Action == "autonomous_tool" {
		grantTo := a.Agent
		if rec, ok := loadAgent(udb, a.Agent); ok && rec.OwnedBy != "" {
			grantTo = rec.OwnedBy
		}
		if rec, ok := loadAgent(udb, grantTo); ok {
			has := false
			for _, t := range rec.AutoApproveTools {
				if t == a.Brief {
					has = true
					break
				}
			}
			if !has && a.Brief != "" {
				rec.AutoApproveTools = append(rec.AutoApproveTools, a.Brief)
				if _, err := saveAgent(udb, rec); err != nil {
					Log("[operator.approval] autonomous_tool %s/%s save failed: %v", grantTo, a.Brief, err)
				}
			}
		}
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	// orphan_memory_ref: an agent's memory names a tool whose last carrier was
	// deleted. Approving RE-HOMES the orphan onto this agent, which makes the
	// remembered capability real again — the repair the memory implies. The
	// other repair (editing the memory) stays manual in the Memory pane,
	// because the audit never deletes on the owner's behalf.
	if a.Action == orphanMemoryRefAction {
		if a.Brief != "" {
			if err := rehomeOrphanTool(RootDB, user, a.Brief, a.Agent); err != nil {
				return nil, jsonapi.BadRequest(err.Error())
			}
			Log("[orchestrate.memaudit] approved: re-homed orphaned %q onto agent=%s", a.Brief, a.Agent)
		}
		DeleteAuthorization(RootDB, user, a.ID)
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	// scope_tool: the Tier-2 elevation suggestion — this agent load_tool'd the
	// same shared tool across enough sessions that it's evidently kit.
	// Approving ADDS the agent to the tool's ScopeAgents: first-class in its
	// catalog from then on, and (when the tool was shared) withdrawn from the
	// general pool — the approval text says so.
	if a.Action == "scope_tool" {
		if a.Brief != "" {
			p, ok := UserToolByName(udb, user, a.Brief)
			if !ok {
				return nil, jsonapi.NotFound("tool no longer exists")
			}
			scope := p.ScopeAgents
			has := false
			for _, id := range scope {
				if id == a.Agent {
					has = true
					break
				}
			}
			if !has {
				scope = append(scope, a.Agent)
				if !SetUserToolScopeAgents(udb, user, a.Brief, scope) {
					return nil, jsonapi.Status(http.StatusInternalServerError, "scope update failed")
				}
				Log("[orchestrate.elevate] approved: scoped %q to agent=%s", a.Brief, a.Agent)
			}
		}
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	// send_message: deliver the queued text to the contact via the phantom
	// bridge. ("Always allow" doesn't pre-authorize a contact — each outbound
	// to a real person stays a deliberate approval.)
	if a.Action == "send_message" {
		recip := operatorRecipientKey(a.ChatID, a.Handle)
		// "Always allow" pre-authorizes THIS recipient, so future texts (and
		// autonomous conversations) to the same chat/handle send without
		// re-queuing.
		if always {
			// Granted to the agent that ASKED, not to every agent the owner
			// has. An agent carries a persona and its own rules about what it
			// may say to this person; a grant the whole fleet shares is one any
			// other agent can spend, which would make those rules decorative.
			// Promote it to all agents from the Permissions page when that is
			// genuinely what is meant. A sub-agent's grant is its top-level
			// parent's, where its messaging is decided (agent_family.go).
			SetContactPreAuthorized(RootDB, a.Owner, contactHolder(a.Owner, approvalRequester(a)), recip, true)
		}
		if _, err := operatorDeliverMedia(a.Owner, a.Agent, a.ChatID, a.Handle, a.Text, a.Images, a.Videos); err != nil {
			Log("[operator.approval] send_message to %s failed: %v", recip, err)
		} else if a.FromSession != "" {
			// Their answer goes back to the conversation that asked.
			armReplyRelay(a.Owner, a.ChatID, a.Handle, a.Text, approvedOrigin(a))
		}
		// Approved post: if the target is a bound channel, make its agent see it
		// (channel session + cortex) so it can field follow-ups.
		recordChannelPost(UserDB(T.DB, a.Owner), a.Owner, a.ChatID, a.Handle, a.Text)
		// Asked as "send this and read the reply": the same approval binds
		// their 1:1 thread to the agent that asked.
		if a.BindReply {
			if agent := approvalRequester(a); agent != "" {
				bindReplyThread(a.Owner, agent, a.ChatID, a.Handle, a.Brief, true)
			}
		}
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	// bind_thread: the agent asked to bind a person's 1:1 thread so it can read
	// their replies. Approval creates a persistent, agent-bound channel scoped to
	// that handle, with a gatekeeper rule that keeps it to replies-to-its-own
	// messages. Idempotent; "Always allow" has no separate meaning here.
	if a.Action == "bind_thread" {
		bindReplyThread(a.Owner, a.Agent, a.ChatID, a.Handle, a.Brief, a.Text != "nowake")
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	// converse_contact: hand the goal to phantom, which runs the autonomous
	// multi-turn conversation and wakes the Operator back here when done.
	// (Like send_message, "Always allow" does NOT pre-authorize a contact —
	// each conversation stays a deliberate approval.)
	if a.Action == "converse_contact" {
		// Goal-conversations are retired; an approval for a stale queued one just
		// clears (nothing to start). Guard kept so it doesn't fall through to the
		// delegation path below.
		Log("[operator.approval] converse_contact retired; clearing stale approval")
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	if always {
		// Granted to the agent that ASKED (a.FromAgent), not to every agent the
		// owner has. NOT approvalRequester: on a delegation, a.Agent is the
		// TARGET, so the contact path's fallback would write a grant scoped to
		// the very agent being delegated to. A legacy record with no requester
		// falls back to all agents rather than losing the owner's yes.
		// Under the agent's id, which a rename or another spelling of its
		// name does not change (delegation_grants.go).
		// The one record: the first handoff of a narrowed agent reads it too
		// (edgeApproval), and the agent's Delegation table shows it.
		setDelegationDecision(user, strings.TrimSpace(a.FromAgent), a.Agent, PolicyAllow)
	}
	// a.FromAgent (captured when the delegation was queued) keeps an approved
	// delegation's channel reach identical to a pre-authorized one's. Empty on
	// legacy records — that run just keeps its own scope. The asking
	// conversation's privacy is re-applied, and its result goes back there.
	go T.runApprovedDelegation(a, a.Agent)
	return jsonapi.Empty(http.StatusNoContent), nil
}

// bindReplyThread binds a person's 1:1 thread to agent so it can read their
// replies: a persistent, agent-bound channel scoped to that address, with a
// gatekeeper keeping it to replies to the agent's own messages (wake), or
// record-only (no wake). Idempotent: an existing binding is left as it is.
func bindReplyThread(owner, agent, chatID, handle, name string, wake bool) {
	addr := chatID
	if addr == "" {
		addr = handle
	}
	if addr == "" || agent == "" {
		return
	}
	for _, ch := range ListChannelsForAgent(RootDB, owner, agent) {
		if ch.Service == "imessage" && (ch.Address == addr || ch.Address == handle || ch.Address == chatID) {
			return
		}
	}
	if name == "" {
		name = addr
	}
	gk := threadBindingGatekeeperRule()
	if !wake {
		gk = "" // no-wake = record-only; the gatekeeper is skipped anyway
	}
	SaveChannel(RootDB, Channel{
		ID:         UUIDv4(),
		Owner:      owner,
		AgentID:    agent,
		Name:       "DM: " + name,
		Service:    "imessage",
		Address:    addr,
		AutoReply:  wake,
		Gatekeeper: gk,
		AgentBound: true,
	})
}

// approvalAnswer is what an approve may carry: for a held call, the ids its
// Review left ticked. Absent is a page that drew no list.
type approvalAnswer struct {
	Picked *[]string `json:"picked"`
}

func (T *OrchestrateApp) handleApprovalApprove(c *jsonapi.Call, in *approvalAnswer) (any, error) {
	return T.resolveApproval(c, false, in.picks())
}

func (T *OrchestrateApp) handleApprovalAlways(c *jsonapi.Call, in *approvalAnswer) (any, error) {
	return T.resolveApproval(c, true, in.picks())
}

func (a *approvalAnswer) picks() *[]string {
	if a == nil {
		return nil
	}
	return a.Picked
}

// handleCredentialUpdateApply applies a user-APPROVED config change to the
// caller's OWN api credential (the credential_update card's Approve button).
// Config-only: base_url / param_name / description. It loads the existing
// record, overlays only the provided fields, and saves with an EMPTY secret —
// which Secure().Save treats as "keep the existing secret" and also preserves
// the Disabled/Secured state. So approving an update can never wipe the secret
// or silently enable/disable a working credential. Scoped to the user's
// namespace (LoadUser + Owner=user), so it can't touch a global/admin cred.
func (T *OrchestrateApp) handleCredentialUpdateApply(call *jsonapi.Call, body struct {
	Name        string `json:"name"`
	BaseURL     string `json:"base_url"`
	ParamName   string `json:"param_name"`
	Description string `json:"description"`
}) (any, error) {
	user := call.User
	name := strings.TrimSpace(body.Name)
	c, found := Secure().LoadUser(user, name)
	if !found {
		return nil, jsonapi.NotFound("no credential named " + name + " in your API credentials")
	}
	// Overlay only the provided config fields; leave the rest as-is.
	if v := strings.TrimSpace(body.BaseURL); v != "" {
		c.BaseURL = v
	}
	if v := strings.TrimSpace(body.ParamName); v != "" {
		c.ParamName = v
	}
	if v := strings.TrimSpace(body.Description); v != "" {
		c.Description = v
	}
	c.Owner = user
	// Empty secret => preserve the existing secret + enabled/secured state.
	// A new address reaches this network only when this request proved an
	// administrator (GrantsInternalReach in core/sharing.go).
	if err := Secure().Save(c.WithProvedSave(RequestIsAdmin(call.R)), ""); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

func (T *OrchestrateApp) handleApprovalDeny(c *jsonapi.Call, _ struct{}) (any, error) {
	return T.denyApproval(c, declineNo)
}

// handleApprovalNotNow is Deny for a proposal the owner may want later: the
// decline holds for declineNotNowFor, then the agent may propose it again.
// Anything that is not a proposal it denies as Deny does.
func (T *OrchestrateApp) handleApprovalNotNow(c *jsonapi.Call, _ struct{}) (any, error) {
	return T.denyApproval(c, declineNotNow)
}

// denyApproval drops the ?id= request, and for a proposal keeps the owner's
// no (mode) so it is not put to them again (proposal_declines.go).
func (T *OrchestrateApp) denyApproval(c *jsonapi.Call, mode string) (any, error) {
	r := c.R
	user, udb := c.User, c.UDB
	id := r.URL.Query().Get("id")
	// Denying a sub-agent activation rejects the draft outright — delete the
	// held agent so it doesn't linger dormant (PendingApproval) forever.
	a, found := GetAuthorization(RootDB, user, id)
	if found && a.Action == "activate_sub_agent" {
		// (id, owner): the arguments were the other way round, so the draft
		// was looked up under the user's name, never found, and stayed.
		deleteAgent(udb, a.Agent, user)
	}
	// A denied delegation is news to the agent that asked, which otherwise
	// goes on telling the user it is waiting for approval.
	if found && a.Action == "" {
		T.noteDeniedDelegation(a)
	}
	// A held call: the agent's next run knows it was turned down.
	if found && a.Action == approveCallAction {
		appendCortexObs(udb, a.Agent, "Owner's answer", cortexKindOverflow, "The owner denied the held call to "+a.Brief+": it did not run. Do not try it again unless asked.")
	}
	if found && a.Action == proposeRuleAction {
		recordProposalDecline(udb, a.Agent, proposalKindRule, a.Brief, a.Text, mode)
	}
	// A Builder job held for the owner: the no is kept, and the agent told.
	if found && a.Action == builderAsOwnerAction {
		recordProposalDecline(udb, a.FromAgent, proposalKindBuilderJob, a.Brief, "", mode)
		T.noteDeniedDelegation(a)
	}
	if found {
		RecordActivity(r, activity.Approval, user, approvalActivity(udb, user, a, "denied"))
	}
	DeleteAuthorization(RootDB, user, id)
	return jsonapi.Empty(http.StatusNoContent), nil
}

// approvalActivity says, for the activity log, which request was decided. It
// names the kind of request and the agent, never the request's own words:
// those are the user's conversation, and the log is read by administrators.
func approvalActivity(udb Database, user string, a Authorization, verb string) string {
	kind := strings.ReplaceAll(strings.TrimSpace(a.Action), "_", " ")
	if kind == "" {
		// Both ends, or the log cannot say whose handoff it was.
		return verb + " a handoff request: " + handoffPair(udb, user, a)
	}
	if who := strings.TrimSpace(a.Agent); who != "" {
		return verb + " a " + kind + " request for " + who
	}
	return verb + " a " + kind + " request"
}
