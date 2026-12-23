package orchestrate

import (
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"
)

// A handed-over run's catalog, given what a web turn's gets.
//
// A web turn builds its catalog through resolveWorkerTools and runPlan, which
// apply three things over ALL of it: the agent's guardrails withhold the tools
// they make unusable, every result is scanned and fenced as the agent's scan
// scope says, and the session learns which tools and actions this caller
// really has. A dispatched run assembled its catalog elsewhere and applied the
// first two to its custom tools only and the third not at all, so a tool a
// rule forbade was still offered, a built-in's web result went unscanned, and
// an action the owner turned off (DisabledToolActions) could still be called.

// finalizeDispatchCatalog applies those passes to a dispatched run's whole
// catalog. Call it once the catalog is complete and before the machine
// narrows it, and add dispatchCatalogPrompt to the run's system prompt.
//
// Two more a web turn makes and a dispatched run did not. A tool offered
// twice under one name is offered once, the first kept (keep_going and
// stay_silent rode in twice). And Builder's less-used building tools go
// behind load_tool: a Builder another agent handed work to carried connector,
// machine, schedule, the credential tools and the rest inline, ~14k tokens
// on every round. They are deferred after wrapping, so one load_tool brings
// back keeps its wrappers, and after the session is told the names: they are
// still tools this run has. The run's dynamic feed and fallback resolver
// (lazyToolFallback) surface one once it is loaded, or called by name.
func (t *chatTurn) finalizeDispatchCatalog(sess *ToolSession, tools []AgentToolDef) []AgentToolDef {
	// The consultant and hybrid levels on everything an agent does, not only
	// its chat page: a channel message, a schedule, a task, a dispatch. Not
	// for a person outside gohort: this pass runs after their kit was cut to
	// what the owner lent (outsideKit), and the lead was never lent.
	if t.consultsLead() && !t.outsideAudience() {
		tools = append(tools, consultTool(t))
	}
	tools = t.applyGuardrailToolWithholding(tools)
	for i := range tools {
		if !t.activityWrappedHas(tools[i].Tool.Name) {
			t.wrapToolsForActivity(sess, tools[i:i+1], t.agent)
		}
	}
	names := make([]string, 0, len(tools))
	for _, td := range tools {
		names = append(names, td.Tool.Name)
	}
	tools, names = dedupeToolsByName(tools, names)
	sess.SetWithheldActions(t.withheldToolActions())
	tools, names = withoutWithheldToolboxActions(sess, tools, names)
	// A chain of reads in one round, over what this run kept (authoring_primitives.go).
	n := len(tools)
	if tools = t.withToolScript(tools); len(tools) > n {
		names = append(names, tools[n].Tool.Name)
	}
	sess.SetAvailableTools(names)
	tools, _ = t.deferBuilderOnDemandTools(tools, nil)
	return tools
}

// dispatchCatalogPrompt is what a dispatched run's system prompt needs beside
// its finalized catalog: the index of the tools it deferred, without which
// the model cannot know they exist, and for Builder the user's existing
// custom tools, read-only, so a request for something like one already built
// finds it rather than building it twice. A web turn adds both (runner.go);
// "" for an agent that has neither.
func (t *chatTurn) dispatchCatalogPrompt() string {
	// Not for a person outside gohort: the owner's custom tools are not
	// theirs to know of, and their turn cannot build anything.
	if t.outsideAudience() {
		return ""
	}
	db, user := t.ownerDB, t.ownerUser
	if db == nil || user == "" {
		db, user = t.udb, t.user
	}
	return t.builderOnDemandIndexText() + t.builderExistingToolsBlockFor(db, user)
}

// dispatchTurnContext is what a web turn puts beside the person's message
// (runner.go, turnContext): the conditional skills the message matches,
// checked now;
// the skills already consulted; skill and agent trigger hints; recall hints.
// A dispatched run built none of it, so a skill whose rules the message called
// for was never delivered. Run-only, beside the message, never stored, and
// kept out of the system prompt so its prefix stays cached.
func (t *chatTurn) dispatchTurnContext(message string) string {
	t.conditionMsg = message
	t.checkConditionalSkills(message)
	out := t.renderTriggeredSkills()
	out += t.renderSkillTriggerHints(message)
	// The owner's other agents, by name, with a nudge to hand the work to
	// one: not for a person outside gohort, whose turn cannot delegate and
	// is not told what else the owner runs.
	if !t.outsideAudience() {
		out += t.renderAgentTriggerHints(message)
	}
	out += t.renderRecallHints(message)
	return strings.TrimSpace(out)
}

// withTurnContext is message with the turn context after it.
func withTurnContext(message, context string) string {
	if context = strings.TrimSpace(context); context == "" {
		return message
	}
	if strings.TrimSpace(message) == "" {
		return context
	}
	return message + "\n\n" + context
}

// dispatchGapFollowUp is the agent's gap check (GapCheck) over a dispatched
// run's reply, as the follow-up that asks the agent to fill what it found, or
// "" when it found nothing or the agent does not check. A web turn checks its
// workers' findings and runs fills before synthesis; a dispatched run is one
// loop with no workers, so the check reads its reply and the fill is one more
// pass of the same loop.
func (t *chatTurn) dispatchGapFollowUp(message, reply string) string {
	if t == nil || !t.agent.GapCheck || strings.TrimSpace(reply) == "" {
		return ""
	}
	gaps := t.runGapCheck(message, []PlanStep{{ID: 1, Title: message, Status: StepDone, Findings: reply, Output: reply}}, 2)
	if len(gaps) == 0 {
		return ""
	}
	t.turnDiag("gap_check", fmt.Sprintf("the gap check found %d gap(s) in the reply; one more pass fills them", len(gaps)))
	var b strings.Builder
	b.WriteString("Before you finish: your answer leaves gaps. Fill each with something concrete (a named example, a date, a number, a source), or say plainly that you could not find it. Then give the whole answer again, complete:\n")
	for _, g := range gaps {
		b.WriteString("- " + g.Title + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
