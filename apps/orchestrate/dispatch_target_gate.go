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
	"context"
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"
)

// targetAcceptsDispatch returns "" when caller may reach target, or the
// refusal to report when it may not.
//
// owner is whose fleet both agents belong to - the delegation block is recorded
// per (owner, caller, target), so it is read with the fleet's identity rather
// than the runtime user's, the same as every other read of it.
func targetAcceptsDispatch(ctx context.Context, owner string, caller, target AgentRecord) string {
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
	// And every agent the work passed through on its way to the caller, with
	// who asked for it in the first place.
	chain, _ := dispatchLineageFrom(ctx)
	return inboundChainRefusal(ctx, nil, target, append(append([]string(nil), chain...), caller.ID))
}

// inboundChainRefusal holds a restricted agent to its caller list along the
// whole chain that reaches it, or returns "". chain is every agent above the
// target, the immediate caller last.
//
// A caller list names the agents an owner trusts with this one. Checked on
// the immediate caller alone, it was a list of doorways: an agent on it could
// be handed work by any agent at all and pass it through, so an agent built
// around the owner's own login (their mail, say) answered whatever the fleet
// relayed. Every agent on the chain must be on the list now.
//
// And a restricted agent takes work its owner asked for. A chain started by
// someone else (a message from another person on a channel, a delegation from
// one) is refused here, not asked about: the owner is not the one waiting,
// and the restriction exists for exactly this. An app's own agents are the
// exception: they serve the app's users by design, and only the app's other
// agents reach them.
//
// A parent's own sub-agent is exempt, as in inboundAllows: the parent was
// held to all of this on its way in. udb names the agents in a refusal, when
// it is to hand.
func inboundChainRefusal(ctx context.Context, udb Database, target AgentRecord, chain []string) string {
	if len(chain) == 0 {
		return ""
	}
	if sub := strings.TrimSpace(target.OwnedBy); sub != "" && sub == chain[len(chain)-1] {
		return ""
	}
	switch resolveSetting(RootDB, target, defaultInboundMode) {
	case inboundNone:
		return inboundRefusal(target)
	case inboundOnly:
	default:
		return ""
	}
	name := agentName(target)
	if nonOwnerRequester(ctx) && !appOwnedAgent(target) {
		return name + " only takes work its owner asked for, and this work was started by someone else (Security -> Delegation on " + name +
			"). Do not retry or route around it: tell them this is not something you can do for them."
	}
	for _, id := range chain {
		if id == target.ID || dispatchListContainsID(target.AllowedCallers, id) {
			continue
		}
		via := "an agent (" + id + ")"
		if udb != nil {
			if a, ok := loadAgent(udb, id); ok {
				via = agentName(a)
			}
		}
		return name + " only accepts work from agents on its own caller list, and " + via + ", which handed this work along, is not on it" +
			" (Security -> Delegation on " + name + "). Do not retry; only the user can add it."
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
