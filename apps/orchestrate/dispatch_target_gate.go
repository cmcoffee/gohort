// What the agent being CALLED will accept, asked the same way whatever route
// the call arrived by.
//
// There were three routes and one of them asked. agents(run) checked the
// target's inbound policy and the user's delegation block; a machine's
// delegating step and a pipeline's agent stage both resolved a target by name
// and dispatched straight to it. So an agent that accepts no inbound
// dispatches was still reachable by authoring a machine or a pipeline that
// names it - and since Builder can author both, that is the laundering route
// the inbound gate exists to close.
//
// The two checks here are the ones that belong to the TARGET. The caller's own
// dispatch policy (Allow none, an allowlist, the Builder carve-out) stays where
// it is: it is about the caller, its refusals each say something different, and
// agents(run) is the only surface that has one. What a target accepts is not
// like that - it is one fact about one agent, and a route that skips it is not
// a different policy, it is the policy not being enforced.
//
// A run with NO calling agent is not gated. Inbound mode answers "which agents
// may call me"; a machine started from its own page, or a pipeline launched by
// the person who owns it, has a human on the other end, and a rule about agents
// must not quietly become a rule about the owner reaching their own fleet.

package orchestrate

import (
	"fmt"

	. "github.com/cmcoffee/gohort/core"
)

// targetAcceptsDispatch returns "" when caller may reach target, or the
// refusal to report when it may not.
//
// owner is whose fleet both agents belong to - the delegation block is recorded
// per (owner, caller, target), so it is read with the fleet's identity rather
// than the runtime user's, the same as every other read of it.
func targetAcceptsDispatch(owner string, caller, target AgentRecord) string {
	if caller.ID == "" {
		return ""
	}
	// A parent always reaches its own sub-agent (ownSubAgent): a Block there
	// would strand the child, which nothing else can call. The Permissions
	// pane refuses to set one; this holds for a block set before it did.
	if ownSubAgent(caller, target) {
		return ""
	}
	// The user's own Block on this target, which is about the TARGET and so
	// holds whatever route reached it. This was already honoured by the
	// Operator's delegate tool and by agents(run), and by neither of the two
	// routes below - "blocked" governed the surfaces that thought to ask.
	if p, ok := delegationDecisionFor(owner, caller.ID, target, ""); ok && p == PolicyBlock {
		return fmt.Sprintf("delegation to %q is BLOCKED in the user's permission settings, so this call was refused. "+
			"Do NOT retry and do NOT route around it; only the user can change this in the Permissions pane.", agentName(target))
	}
	// What the target accepts. A sub-agent's parent is exempt inside
	// inboundAllows: ownership IS the link, and a rule that locked a parent
	// out of its own child would strand the child with no way to be reached.
	if !inboundAllows(target, caller) {
		return inboundRefusal(target)
	}
	return ""
}

// awaitingApproval refuses to run an agent held for the owner's approval (a
// sub-agent a sent Builder drafted), whatever route reaches it. agents(run)
// refused one, and a pipeline stage, a machine step or a run started any other
// way went straight through, so a held agent ran with its tools before the
// owner had answered (audit of v0.9.757, finding 16).
func awaitingApproval(a AgentRecord) error {
	if !a.PendingApproval {
		return nil
	}
	return fmt.Errorf("%q is awaiting approval and is not live yet: it can run once the owner approves it in the Authorizations pane", chFirst(a.Name, a.ID))
}
