package orchestrate

// Who handed this run over, on every kind of hand-off.
//
// An agents(run) chain carried three limits: a depth cap (maxDispatchDepth),
// a cycle guard, and transitive authority (a run cannot reach further than the
// agent at the root of its chain allows). They lived on the sub-turn, which
// only the inline path built from its caller. A delegate, a detached run, a
// machine step's delegate and a channel run each started a fresh turn knowing
// none of it, so delegate -> delegate -> delegate had no depth at all, could
// loop, and shed the root's allow-list at the first such hop. Its guardrails
// too: only the agent immediately above was read.
//
// So the lineage rides on the CONTEXT, which every hand-off passes on: the
// agents on the call path, root first, ending with the run's own agent, and
// the authority at the root. A hand-off reads it, adds what its own via names,
// checks the three limits, and stamps the run it starts.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/appreach"
)

type dispatchLineageKey struct{}

type dispatchLineage struct {
	chain  []string           // the agents on the call path, root first, ending with the running agent
	origin *dispatchAuthority // the authority at the root; nil when the root set none
}

// withDispatchLineage marks ctx as running under chain (ending with the
// running agent) and origin.
func withDispatchLineage(ctx context.Context, chain []string, origin *dispatchAuthority) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, dispatchLineageKey{}, dispatchLineage{chain: append([]string(nil), chain...), origin: origin})
}

// dispatchLineageFrom is the lineage ctx carries, or none.
func dispatchLineageFrom(ctx context.Context) ([]string, *dispatchAuthority) {
	if ctx == nil {
		return nil, nil
	}
	l, _ := ctx.Value(dispatchLineageKey{}).(dispatchLineage)
	return append([]string(nil), l.chain...), l.origin
}

// carryDispatchLineage puts from's lineage on to, for a hand-off that builds
// its context from somewhere else (a session's) rather than from the call's.
// A chain that may not think (no_thinking.go) stays that way too.
func carryDispatchLineage(from, to context.Context) context.Context {
	if !chainThink(from, true) {
		to = agenthost.WithoutThinking(to)
	}
	chain, origin := dispatchLineageFrom(from)
	if len(chain) == 0 {
		return to
	}
	return withDispatchLineage(to, chain, origin)
}

// carryHandOff puts on to everything a hand-off owes the run it starts in a
// context of its own (a detached session's): whether a non-owner asked, the
// chain it runs under, with that chain's dispatch limits and guardrails, and
// whether anybody is watching. A backgrounded agents(run), pipeline or machine
// carried only the first, or nothing, so handing work to the background was
// the way out from under the agent above it.
func carryHandOff(from, to context.Context) context.Context {
	to = carryNonOwnerRequester(from, to)
	to = carryAppReach(from, to)
	to = carryDispatchLineage(from, to)
	to = withHandOffTaint(to, handOffTaintFrom(from))
	to = withTaintRelay(to, taintRelayFrom(from))
	to = withHandOffRequest(to, handOffRequestFrom(from))
	if isUnattended(from) {
		to = withUnattended(to)
	}
	return to
}

type handOffTaintKey struct{}

// withHandOffTaint marks ctx as handed over by a turn that read content
// carrying instructions aimed at it: notes are what that content asked
// (the turn's flagged passages), added to any ctx already carries, once
// each. The run it starts takes them on (adoptHandOffTaint), so a brief
// written from a poisoned page is judged as one: the taint stayed on the
// turn that read it, and the agent it handed work to started clean.
func withHandOffTaint(ctx context.Context, notes []string) context.Context {
	if len(notes) == 0 {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	all := handOffTaintFrom(ctx)
	for _, n := range notes {
		if n = strings.TrimSpace(n); n != "" && !containsString(all, n) {
			all = append(all, n)
		}
	}
	return context.WithValue(ctx, handOffTaintKey{}, all)
}

type handOffRequestKey struct{}

// withHandOffRequest marks ctx with what the person asked, at the top of the
// chain of hand-offs ctx's run sits in. The first one set stays: a run deeper
// down hands on the same request, never its own brief. Empty leaves ctx alone.
//
// What a run's actions are judged against once it has read something steering
// it (checkTaintedAction). Its own "request" is the brief the agent above wrote,
// and when that agent had read the same content, the brief asked for what the
// content asked for: a send to a planted address was judged against a brief
// naming that address, and allowed.
func withHandOffRequest(ctx context.Context, req string) context.Context {
	if strings.TrimSpace(req) == "" || handOffRequestFrom(ctx) != "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, handOffRequestKey{}, req)
}

// handOffRequestFrom is the request ctx carries from the top of its chain, or
// "" for a run nobody handed over.
func handOffRequestFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	req, _ := ctx.Value(handOffRequestKey{}).(string)
	return req
}

type taintRelayKey struct{}

// taintRelay carries a detection in a run back up to the turn that handed
// the run its work (carry). The other half of withHandOffTaint: that one
// sends what the turn above read down to the run, this one sends what the run
// read up. Without it a specialist that read a hostile page and said so in
// its answer left the agent that asked untainted, and that agent's next
// action went unjudged with the page's request quoted in front of it.
type taintRelay struct{ turn *chatTurn }

// withTaintRelay marks ctx as a run handed over by r's turn. Nil leaves ctx
// as it was.
func withTaintRelay(ctx context.Context, r *taintRelay) context.Context {
	if r == nil || r.turn == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, taintRelayKey{}, r)
}

// taintRelayFrom is the relay to the turn above ctx's run, or nil.
func taintRelayFrom(ctx context.Context) *taintRelay {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(taintRelayKey{}).(*taintRelay)
	return r
}

// handOffTaintFrom is the taint ctx carries from the turns above, or none.
func handOffTaintFrom(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	notes, _ := ctx.Value(handOffTaintKey{}).([]string)
	return append([]string(nil), notes...)
}

// carryAppReach puts from's app credential rules on to (core/appreach): an
// app's agent run for someone else that hands work to a context of its own
// keeps meeting the app's choices there, as it keeps the non-owner mark.
func carryAppReach(from, to context.Context) context.Context {
	if r, ok := appreach.From(from); ok {
		return appreach.With(to, r)
	}
	return to
}

// agentAuthority is what an agent's own dispatch policy allows, as the root
// of a chain.
func agentAuthority(a AgentRecord) *dispatchAuthority {
	return &dispatchAuthority{
		AgentID:   a.ID,
		AgentName: a.Name,
		Mode:      effectiveDispatchMode(a),
		Targets:   append([]string(nil), a.AllowedDispatchTargets...),
		Builder:   builderDispatchAllowed(a),
	}
}

// handOffLineage is the chain of agents above target on this hand-off and the
// authority at its root, or why the hand-off is refused. via names the agents
// the caller says handed it over, added to what ctx already carries.
//
// The limits are the ones an agents(run) chain is held to: no agent twice on
// the path, no deeper than maxDispatchDepth, and past the first hop nothing
// the root's policy does not reach, except the calling agent's own sub-agent.
func handOffLineage(ctx context.Context, ownerDB Database, target AgentRecord, via ...string) ([]string, *dispatchAuthority, error) {
	chain, origin := dispatchLineageFrom(ctx)
	for _, id := range via {
		if id != "" && !containsString(chain, id) {
			chain = append(chain, id)
		}
	}
	if len(chain) == 0 {
		return nil, nil, nil
	}
	if containsString(chain, target.ID) {
		return nil, nil, fmt.Errorf("dispatch cycle: %q is already on the call chain for this run (%d agents up). Answer directly, or hand it to a different agent", agentName(target), len(chain))
	}
	if len(chain) > maxDispatchDepth {
		return nil, nil, fmt.Errorf("dispatch depth limit %d exceeded: %d agents have already handed this along. Do the work with your own tools, or report back what is still needed", maxDispatchDepth, len(chain))
	}
	if origin == nil {
		if root, ok := loadAgent(ownerDB, chain[0]); ok {
			origin = agentAuthority(root)
		}
	}
	// What the target accepts, along the whole chain (dispatch_target_gate.go).
	if why := inboundChainRefusal(ctx, ownerDB, target, chain); why != "" {
		return nil, nil, errors.New(why)
	}
	if caller := chain[len(chain)-1]; len(chain) >= 2 && origin != nil && target.OwnedBy != caller && !origin.allows(target) {
		return nil, nil, fmt.Errorf("%q is not reachable on this hand-off: this run is on behalf of %q, whose dispatch policy does not permit it, and a delegated agent cannot reach further than the agent that started the chain. Do what you can with your own tools, or report back that %q was needed",
			agentName(target), origin.AgentName, agentName(target))
	}
	return chain, origin, nil
}

// inheritChainGuardrails binds target by the guardrails of every agent above
// it on the chain, read from the owner's store. Accumulates like an
// agents(run) chain does, where each sub-turn's record already carries its
// parent's.
func inheritChainGuardrails(ownerDB Database, chain []string, target AgentRecord) AgentRecord {
	for _, id := range chain {
		if id == target.ID {
			continue
		}
		if from, ok := loadAgent(ownerDB, id); ok {
			target = inheritDelegatorGuardrails(from, target)
		}
	}
	return target
}
