package orchestrate

import (
	"strings"

	. "github.com/cmcoffee/gohort/core"
)

// withLoopBase fills the part of an agent run's loop config that comes from
// the agent and its turn alone, and hands the config back.
//
// Every way an agent runs (the web turn, a sync or continuing dispatch, the
// agents tool, a scheduled fire, a lead plan's worker step and its dispatched
// step) builds its own AgentLoopConfig, because each streams, reports and
// confirms differently. What must NOT differ is what the agent is held to: its
// spend cap and action quotas, its family's budgets, its guardrails and its
// ask-first marks, and the think settings it was given. Each path used to set
// those by hand, and the agents tool's run left the caps out entirely, so an
// agent run that way spent past its own cap. The same goes for its
// duplicate-send guard, the user's zone it is stamped in, and prompt capture.
// Built here once, a path cannot drop one by leaving a line out.
//
// t is the turn the agent runs in (a dispatch's sub-turn, whose agent is the
// target). The fields below are set unconditionally, so a path that needs a
// different value (a continuing run's own Effort) sets it after this call.
// TestEveryAgentRunStartsFromTheLoopBase keeps every run path on it.
func (t *chatTurn) withLoopBase(cfg AgentLoopConfig) AgentLoopConfig {
	g := t.guardrailEnforcer()
	cfg.ActionQuotas = t.agent.ActionQuotas // per-agent 24h caps; empty = uncapped
	cfg.BudgetKey = t.agent.ID
	cfg.DailySpendUSD = t.agent.DailySpendUSD
	cfg.SharedBudgets = familyBudgets(t.agent) // a sub-agent counts against its parents' caps
	cfg.ThinkBudget = t.agent.ThinkBudget      // per-agent override; 0 = inherit route/global
	cfg.Effort = t.agent.Effort                // per-agent level; a budget above wins
	cfg.GuardrailCheck = g.Check
	cfg.GuardrailObserve = g.Observe
	cfg.GuardrailActionGate = g.ActionGate
	cfg.GuardrailHalted = g.Halted
	cfg.GuardrailReject = g.Reject
	cfg.GuardrailDeclines = t.agent.GuardrailDeclines
	cfg.AskFirst = t.asksFirst // its marks and, through delegation, its caller's (ask_first.go)
	cfg.HoldCall = t.skillHold // a skill's read_before: read it, then the call (skill_condition.go)
	// A call approved later on a kept card runs as approved (approval_resume.go).
	cfg.ConfirmingCall = t.noteConfirming
	cfg.ResumeCall = t.resumeCall
	// A test turn asks nobody: its probe holds every call that would act
	// (agent_tests.go), and a card or a queued approval would be for nothing.
	if inAgentTest(t.ctx) {
		cfg.Confirm = func(string, string) bool { return true }
		cfg.ConfirmRefusal = nil
	}
	// The duplicate-send guard, the acting user's zone on the turn, and the
	// agent's own "capture prompt" debug switch. A lead plan's dispatched step
	// had no guard, neither of its steps had the stamp, and the continuing
	// run, the agents tool and that step ignored capture.
	cfg.SendGuardKey = sendGuardKey
	// What a round sends the lead passes the privacy gate (lead_gate.go);
	// rounds on the worker are not touched.
	cfg.LeadGate = t.leadGate().messages()
	cfg.StampLocation = UserLocation(t.user)
	cfg.CapturePrompt = t.agent.CapturePrompt
	// What compaction takes out of view is kept for recall to read back,
	// where the run has recall (operator_compaction.go contextKeeper).
	if cfg.KeepDropped == nil {
		cfg.KeepDropped = t.contextKeeper(cfg.Tools)
	}
	// Which calls read back what was cut, for the run's record of its cuts:
	// recall of a kept id (res:, the placeholder's pointer) and read_output
	// paging a result capped as it arrived.
	if cfg.ReadsBackCut == nil {
		cfg.ReadsBackCut = readsBackCut
	}
	return cfg
}

// readsBackCut reports whether a call reads back text the loop cut to fit the
// window (AgentLoopConfig.ReadsBackCut).
func readsBackCut(name string, args map[string]any) bool {
	switch name {
	case "read_output":
		return true
	case "recall":
		id, _ := args["id"].(string)
		return strings.HasPrefix(strings.TrimSpace(id), "res:")
	}
	return false
}
