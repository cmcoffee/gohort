package orchestrate

// One target-side answer, asked by every route that reaches an agent.
//
// There were three routes and one of them asked. Authoring a machine or a
// pipeline that named a locked agent was a way around the lock, and Builder
// can author both.

import (
	"context"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

func TestATargetAnswersTheSameWhicheverRouteAsked(t *testing.T) {
	pinRootDB(t)
	caller := AgentRecord{ID: "caller", Name: "Caller", Owner: "alice"}

	// Open by default: an agent that has answered nothing accepts anyone.
	open := AgentRecord{ID: "open", Name: "Open", Owner: "alice"}
	if refusal := targetAcceptsDispatch(context.Background(), "alice", caller, open); refusal != "" {
		t.Errorf("an agent with no inbound rule refused a dispatch: %s", refusal)
	}

	// Accepts nothing.
	shut := AgentRecord{ID: "shut", Name: "Shut", Owner: "alice", InboundMode: inboundNone}
	refusal := targetAcceptsDispatch(context.Background(), "alice", caller, shut)
	if refusal == "" {
		t.Fatal("an agent that accepts no dispatches took one")
	}
	if !strings.Contains(refusal, "Shut") {
		t.Errorf("the refusal does not name who refused: %s", refusal)
	}

	// Accepts a named list.
	picky := AgentRecord{ID: "picky", Name: "Picky", Owner: "alice",
		InboundMode: inboundOnly, AllowedCallers: []string{"someone_else"}}
	if targetAcceptsDispatch(context.Background(), "alice", caller, picky) == "" {
		t.Error("an agent off the caller list was reached anyway")
	}
	picky.AllowedCallers = append(picky.AllowedCallers, "caller")
	if refusal := targetAcceptsDispatch(context.Background(), "alice", caller, picky); refusal != "" {
		t.Errorf("an agent ON the caller list was refused: %s", refusal)
	}

	// A sub-agent's parent is exempt: ownership IS the link, and a rule that
	// locked a parent out of its own child would strand the child.
	child := AgentRecord{ID: "child", Name: "Child", Owner: "alice",
		OwnedBy: "caller", InboundMode: inboundNone}
	if refusal := targetAcceptsDispatch(context.Background(), "alice", caller, child); refusal != "" {
		t.Errorf("a parent was locked out of its own sub-agent: %s", refusal)
	}

	// Nor can a Block: one set before the Permissions pane refused them would
	// otherwise strand the child, which nothing else can call.
	SetDelegationPolicy(RootDB, "alice", caller.ID, child.Name, PolicyBlock)
	SetDelegationPolicy(RootDB, "alice", caller.ID, child.ID, PolicyBlock)
	if refusal := targetAcceptsDispatch(context.Background(), "alice", caller, child); refusal != "" {
		t.Errorf("a Block locked a parent out of its own sub-agent: %s", refusal)
	}

	// The user's Block is about the target, so it holds whatever route reached
	// it. This one governed only the surfaces that thought to ask.
	SetDelegationPolicy(RootDB, "alice", caller.ID, open.Name, PolicyBlock)
	refusal = targetAcceptsDispatch(context.Background(), "alice", caller, open)
	if refusal == "" {
		t.Fatal("a BLOCKED target was reachable")
	}
	if !strings.Contains(refusal, "BLOCKED") || !strings.Contains(refusal, "only the user") {
		t.Errorf("the refusal does not say who can change it: %s", refusal)
	}
}

// A run with no calling agent is not gated. Inbound mode answers "which agents
// may call me"; a machine started from its own page, or a pipeline the owner
// launched, has a person on the other end, and a rule about agents must not
// quietly become a rule about the owner reaching their own fleet.
func TestTheOwnerIsNotAnAgentCaller(t *testing.T) {
	pinRootDB(t)
	shut := AgentRecord{ID: "shut", Name: "Shut", Owner: "alice", InboundMode: inboundNone}
	if refusal := targetAcceptsDispatch(context.Background(), "alice", AgentRecord{}, shut); refusal != "" {
		t.Errorf("the owner was refused their own agent: %s", refusal)
	}
}

// The machine route reports the drop rather than swallowing it, and runs the
// phase inline - the safe direction, since the calling agent doing the work
// itself is strictly less reach than handing it to somebody else.
func TestTheRefusedMachineStepLeavesABreadcrumb(t *testing.T) {
	src := mustReadFile(t, "machine_host.go")
	if !strings.Contains(src, `h.diag("phase_delegate_refused"`) {
		t.Error("a refused delegation leaves no trace, so it cannot be told from a machine that never delegated")
	}
	if !strings.Contains(src, "return base(ctx, ph, prompt)") {
		t.Error("the refused step no longer falls back to running inline")
	}
}

// A restricted agent is held to its caller list along the whole chain, and
// takes only work its owner asked for. Checked on the immediate caller alone,
// an agent on the list passed through whatever any other agent handed it, so
// an agent built around the owner's own mail answered the whole fleet.
func TestARestrictedAgentChecksTheWholeChain(t *testing.T) {
	pinRootDB(t)
	mail := AgentRecord{ID: "mail", Name: "Mail", Owner: "alice", InboundMode: inboundOnly, AllowedCallers: []string{"trusted"}}
	trusted := AgentRecord{ID: "trusted", Name: "Trusted", Owner: "alice"}
	bg := context.Background()

	if why := targetAcceptsDispatch(bg, "alice", trusted, mail); why != "" {
		t.Fatalf("the trusted caller asking for the owner was refused: %s", why)
	}
	relayed := withDispatchLineage(bg, []string{"stranger-agent"}, nil)
	why := targetAcceptsDispatch(relayed, "alice", trusted, mail)
	if !strings.Contains(why, "handed this work along") {
		t.Errorf("work relayed through a trusted caller by an agent not on the list was let through: %q", why)
	}
	if _, _, err := handOffLineage(relayed, &DBase{Store: kvlite.MemStore()}, mail, "trusted"); err == nil || !strings.Contains(err.Error(), "handed this work along") {
		t.Errorf("the hand-off route lets the relay through: %v", err)
	}
	listed := withDispatchLineage(bg, []string{"trusted"}, nil)
	if _, _, err := handOffLineage(listed, &DBase{Store: kvlite.MemStore()}, mail, "trusted"); err != nil {
		t.Errorf("a chain of listed callers was refused: %v", err)
	}

	// Someone else started the work: refused, whoever relays it.
	theirs := withNonOwnerRequester(bg, "chat:someone")
	if why := targetAcceptsDispatch(theirs, "alice", trusted, mail); !strings.Contains(why, "only takes work its owner asked for") {
		t.Errorf("a restricted agent took work someone other than its owner started: %q", why)
	}
	// An app's own agents serve the app's users by design.
	appMail := mail
	appMail.OwningApp = "someapp"
	if why := inboundChainRefusal(theirs, nil, appMail, []string{"trusted"}); why != "" {
		t.Errorf("an app's agent refused its app's user: %s", why)
	}
	// An agent with no restriction is not touched by any of it.
	open := AgentRecord{ID: "open", Name: "Open", Owner: "alice"}
	if why := targetAcceptsDispatch(theirs, "alice", trusted, open); why != "" {
		t.Errorf("an unrestricted agent refused: %s", why)
	}
	// A parent reaches its own sub-agent: it was held to all of this itself.
	child := AgentRecord{ID: "child", Name: "Child", Owner: "alice", OwnedBy: "trusted", InboundMode: inboundOnly}
	if why := targetAcceptsDispatch(relayed, "alice", trusted, child); why != "" {
		t.Errorf("a parent was refused its own sub-agent: %s", why)
	}
}
