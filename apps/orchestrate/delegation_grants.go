package orchestrate

// The user's standing decision about one agent handing work to another (the
// Permissions pane's Allow, Ask, Block), read the same way by both routes an
// agent hands work by: delegate and agents(run).
//
// Keyed by the target's id. An agent keeps its id across renames and edits,
// while a grant keyed by the name the model typed when the owner pressed
// Always allow stopped matching the first time the model typed it differently
// ("comedian", or the id), and an agent the owner had allowed was queued for
// approval again. Grants written before this carry a name, so a name (in any
// case) still matches, but a new one is written under the id.

import (
	"context"
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notices"
)

// delegationDecisionFor is the decision on from handing work to target, and
// whether one was made. typed is the text the call named the target by, for
// a grant written under it. The requester's own decision comes before the
// all-agents row, as in DelegationPolicy, and within each, the id before a
// name.
func delegationDecisionFor(owner, from string, target AgentRecord, typed string) (string, bool) {
	entries := ListDelegationPolicies(RootDB, owner)
	scopes := []string{strings.TrimSpace(from)}
	if scopes[0] != "" {
		scopes = append(scopes, "")
	}
	for _, scope := range scopes {
		if p, ok := delegationDecisionIn(entries, scope, target, typed); ok {
			return p, true
		}
	}
	return "", false
}

// delegationDecisionIn is the decision recorded in one scope ("" is every
// agent) on handing work to target: under its id first, then under a name.
func delegationDecisionIn(entries []PolicyEntry, scope string, target AgentRecord, typed string) (string, bool) {
	id := strings.TrimSpace(target.ID)
	names := []string{strings.TrimSpace(target.Name), strings.TrimSpace(typed)}
	var byName string
	for _, e := range entries {
		if e.Scope != scope {
			continue
		}
		if id != "" && e.Target == id {
			return e.Policy, true
		}
		if byName == "" {
			for _, n := range names {
				if n != "" && strings.EqualFold(e.Target, n) {
					byName = e.Policy
				}
			}
		}
	}
	return byName, byName != ""
}

// delegationAllowedFor reports the owner's standing Allow for exactly from
// handing target work: a Permissions row for that pairing, or a request
// approved with Always allow. A narrowed agent's first handoff
// (edgeApproval) asked again past one: the Allow was stored here and the
// edge read only its own grant, so the owner was asked for what they had
// already allowed. The every-agent row does not count: it was not a decision
// about this caller, and the edge is.
func delegationAllowedFor(owner, from string, target AgentRecord) bool {
	from = strings.TrimSpace(from)
	if owner == "" || from == "" {
		return false
	}
	p, ok := delegationDecisionIn(ListDelegationPolicies(RootDB, owner), from, target, "")
	return ok && p == PolicyAllow
}

// setDelegationDecision records the owner's decision on from handing agent
// work, under the agent's id when the name resolves to one, and drops any row
// in the scope still keyed by another name for the same agent. A grant
// written before grants were keyed by id carries a name, so approving the
// pairing again left two rows for it, shown as two identical entries, and
// removing one exposed the other.
func setDelegationDecision(owner, from, agent, policy string) {
	key := delegationGrantKey(owner, agent)
	SetDelegationPolicy(RootDB, owner, from, key, policy)
	dropDelegationAliases(owner, from, key)
	dropEdgeGrant(owner, from, agent)
}

// dropEdgeGrant takes away the older record of a yes for from handing agent
// work, a tool grant the gate still honours (edgeApproval). A ruling is now
// the one record, so once one is set or cleared the grant would only keep
// answering underneath it: an Ask set on the page while an old grant went on
// letting the handoff run.
func dropEdgeGrant(owner, from, agent string) {
	from = strings.TrimSpace(from)
	if from == "" {
		return
	}
	udb := UserDB(orchestrateBaseDB, owner)
	target, ok := findAgentByNameOrID(udb, owner, agent)
	if !ok {
		return
	}
	scope := dispatchGrantScope(from)
	for _, g := range listToolGrants(udb, scope) {
		if g.covers(scope, "agents", target.ID) {
			udb.Unset(toolGrantTable, g.ID)
		}
	}
}

// removeDelegationDecision forgets the pairing, under every key it is stored by.
func removeDelegationDecision(owner, from, agent string) {
	dropEdgeGrant(owner, from, agent)
	key := delegationGrantKey(owner, agent)
	RemoveDelegationPolicy(RootDB, owner, from, key)
	if key != strings.TrimSpace(agent) {
		RemoveDelegationPolicy(RootDB, owner, from, agent)
	}
	dropDelegationAliases(owner, from, key)
}

// dropDelegationAliases removes the rows in from's scope that name the agent
// with this id by anything but the id.
func dropDelegationAliases(owner, from, id string) {
	for _, e := range ListDelegationPolicies(RootDB, owner) {
		if e.Scope == from && e.Target != id && delegationGrantKey(owner, e.Target) == id {
			RemoveDelegationPolicy(RootDB, owner, from, e.Target)
		}
	}
}

// collapseDelegationAliases is the Permissions list with one row per scope
// and agent: where a name-keyed row and an id-keyed one name the same agent,
// the id's, which is the one delegationDecisionFor reads first. resolve maps
// a row's key to the agent id it names, "" when it names none.
func collapseDelegationAliases(entries []PolicyEntry, resolve func(string) string) []PolicyEntry {
	byID := map[string]bool{}
	for _, e := range entries {
		if resolve(e.Target) == e.Target {
			byID[e.Scope+"\x00"+e.Target] = true
		}
	}
	out := entries[:0:0]
	for _, e := range entries {
		if id := resolve(e.Target); id != "" && id != e.Target && byID[e.Scope+"\x00"+id] {
			continue
		}
		out = append(out, e)
	}
	return out
}

// delegationGrantKey is what a new grant for agent is written under: its id
// when the name resolves to one agent, else the text as given.
func delegationGrantKey(owner, agent string) string {
	if rec, ok := findAgentByNameOrID(UserDB(orchestrateBaseDB, owner), owner, agent); ok && rec.ID != "" {
		return rec.ID
	}
	return strings.TrimSpace(agent)
}

// delegateGate checks a delegation the way agents(run) checks a dispatch, and
// returns the agent it names.
type delegateGate func(agent, brief string) (AgentRecord, error)

type delegateGateKey struct{}

func delegateGateFrom(ctx context.Context) delegateGate {
	g, _ := ctx.Value(delegateGateKey{}).(delegateGate)
	return g
}

// gateDelegate hands the delegate tool among tools this turn's dispatch
// checks (agentsRunGate, which has no side effects). The delegate tool is
// built where there is no turn to ask, and asking the user was the only check
// it made: so a delegation now runs without asking only where these hold.
func (t *chatTurn) gateDelegate(tools []AgentToolDef) []AgentToolDef {
	for i := range tools {
		if tools[i].Tool.Name != "delegate" {
			continue
		}
		h := tools[i].Handler
		gate := delegateGate(func(agent, brief string) (AgentRecord, error) {
			target, _, err := t.agentsRunGate(map[string]any{"agent": agent, "message": brief})
			return target, err
		})
		tools[i].Handler = func(ctx context.Context, args map[string]any) (string, error) {
			// What waits for the owner from a turn nobody watches waits by
			// this door as by agents(run) (holdForOwner).
			if note, held := t.holdForOwner(ToolSessionFromContext(ctx), map[string]any{"agent": oArgStr(args, "agent"), "message": oArgStr(args, "brief"), "attach": args["attach"]}); held {
				return note, nil
			}
			return h(context.WithValue(ctx, delegateGateKey{}, gate), args)
		}
	}
	return tools
}

// holdForOwner queues a run from a turn nobody is watching (a channel
// message, a wake, a schedule) for the owner's approval when the run is one
// that needs them, and reports whether it did. With a person watching, the
// same question is a card in the chat; with nobody there, it was a refusal
// the agent then explained wrongly ("it is in the Authorizations pane", "only
// you can run it"), and nothing reached the owner at all. Held, it is one
// item on the Requests tab, and the result of approving it comes back to the
// conversation that asked:
//
//   - The first handoff of a narrowed agent to an agent it is not yet allowed
//     to reach (dispatch_escalation.go). Approving runs it; Always allow saves
//     the pairing, so the next one runs at once.
//
// Builder is not held here: with nobody watching it is not offered at all
// (canDispatchBuilder), since what it changes has to be approved by the
// person who asked, where they asked. Who may send it work is the agent's own
// setting, not a request.
//
// Block, and anything else the gate refuses, are left to the tool to report.
func (t *chatTurn) holdForOwner(sess *ToolSession, args map[string]any) (string, bool) {
	if t.chatAsker() != nil {
		return "", false
	}
	target, msg, err := t.agentsRunGate(args)
	if err != nil {
		return "", false
	}
	_, owner := t.fleetView()
	policy, decided := delegationDecisionFor(owner, t.agent.ID, target, stringArg(args, "agent"))
	if decided && policy == PolicyBlock {
		return "", false
	}
	unkept := ""
	if len(stringSliceFromArgs(args, "attach")) > 0 {
		unkept = " What you attached is not kept with a queued request: hand it over again when it runs."
	}
	switch {
	case !t.dispatchEdgeApproved(target):
		a, qctx, fresh := t.queueDispatch(sess, owner, target, msg)
		return alreadyQueued(fresh) + fmt.Sprintf("Not run yet: your tool list is narrowed, so handing work to %s needs the user's approval the first time, and nobody is here to give it. It is queued for them on the Requests tab (id %s): approving it runs it, and Always allow lets you hand %s work from now on without asking. %s%s%s Tell them it is waiting on their approval.",
			target.Name, a.ID, target.Name, requestOriginNote(a), privateDelegationNote(qctx, false), unkept), true
	}
	return "", false
}

// queueDispatch saves a run of target for the owner's approval, with where it
// was asked from so the approved run reports back there. fresh is false when
// the same request was already waiting: that one comes back, and nothing new
// is asked of the owner.
func (t *chatTurn) queueDispatch(sess *ToolSession, owner string, target AgentRecord, msg string) (Authorization, context.Context, bool) {
	a := Authorization{Owner: owner, Agent: chFirst(target.Name, target.ID), Brief: msg, FromAgent: t.agent.ID}
	qctx := stampRequestOrigin(&a, sess)
	a, fresh := queueApproval(a, notices.Notice{})
	if fresh && sess != nil && sess.PendingApprovalPrompt != nil {
		sess.PendingApprovalPrompt(a)
	}
	return a, qctx, fresh
}

// alreadyQueued opens the answer to a request that was already waiting, so
// the agent stops asking: the same request asked again is the same one.
func alreadyQueued(fresh bool) string {
	if fresh {
		return ""
	}
	return "Already asked: this exact request is still waiting for the user, so nothing new was queued. Do not ask again. "
}

// queueAskedDispatch queues agents(run) for the user's approval when they set
// its target to Ask, as delegate does, and reports whether it did. Until this
// only delegate read Ask, so an agent told to wait could reach the same agent
// by the other tool. An agent's own sub-agent is exempt, as it is from Block:
// the parent is the only one that can call it.
//
// Anything the gate refuses is left to agentsRunActionFor to report.
func (t *chatTurn) queueAskedDispatch(ctx context.Context, args map[string]any) (string, bool) {
	if note, held := t.holdForOwner(ToolSessionFromContext(ctx), args); held {
		return note, true
	}
	target, msg, err := t.agentsRunGate(args)
	if err != nil || ownSubAgent(t.agent, target) {
		return "", false
	}
	_, owner := t.fleetView()
	policy, decided := delegationDecisionFor(owner, t.agent.ID, target, stringArg(args, "agent"))
	if !decided || policy != PolicyAsk {
		return "", false
	}
	a, qctx, fresh := t.queueDispatch(ToolSessionFromContext(ctx), owner, target, msg)
	return alreadyQueued(fresh) + fmt.Sprintf("Not run yet: the user set %q to Ask, so it is queued for their approval in the Authorizations pane (id %s) and runs once approved. Tell them it is waiting. %s%s",
		a.Agent, a.ID, requestOriginNote(a), privateDelegationNote(qctx, false)), true
}
