// A project's checks: its check, then the stages after it, run in order and
// each only when every one before it passed (docs/design/qa-pipeline.md).
//
// check.go is how one command runs in the sandbox; this is the list around
// it. A stage gates a moment (the end of a turn, a commit, a push) and every
// moment after it, so a commit waits on the turn's checks as well as its own:
// the tree may have changed since the turn ended. A stage that gates nothing
// runs only when asked.
//
// A stage of kind action runs one of the project's commands (actions.go) on
// the host, by id, never a command of its own, so only what an operator wrote
// runs there, and only for someone who may run the project's commands. On
// the assistant's behalf (the end of its turn, its check tool, its commit)
// it runs only a command the operator lets the assistant run: the rest are
// the person's, and a commit that waits on one is the person's to make.
package anvil

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/checkrun"
	"github.com/cmcoffee/gohort/core/ui"
)

// stages is p's checks in the order they run: the check first, as the stage
// every project had before there was a list, then Checks.
func (p Project) stages() []checkrun.Stage {
	var out []checkrun.Stage
	if cmd := strings.TrimSpace(p.CheckCommand); cmd != "" {
		when := checkrun.AtTurn
		if p.CheckManual {
			when = checkrun.AtRequest
		}
		out = append(out, checkrun.Stage{Name: "Check", Kind: checkrun.KindCommand, Command: cmd, When: when})
	}
	return append(out, p.Checks...)
}

// gating is the stages that must pass before moment m goes ahead.
func gating(all []checkrun.Stage, m string) []checkrun.Stage {
	var out []checkrun.Stage
	for _, s := range all {
		if s.Gates(m) {
			out = append(out, s)
		}
	}
	return out
}

// whileWorking is what the check tool runs unless asked for every stage:
// those that gate the end of a turn, and those that run only when asked
// (a slow check a project leaves to the assistant's judgement). A stage that
// gates only a commit or a push waits for it.
func whileWorking(all []checkrun.Stage) []checkrun.Stage {
	var out []checkrun.Stage
	for _, s := range all {
		if s.Gates(checkrun.AtTurn) || s.Moment() == checkrun.AtRequest {
			out = append(out, s)
		}
	}
	return out
}

// forAssistant splits stages into those the assistant may run and those it
// may not: a command on the host the operator has not let it run, or any
// host command when the person it works for may not run the project's
// commands.
func (c *toolCtx) forAssistant(stages []checkrun.Stage) (run, held []checkrun.Stage) {
	for _, s := range stages {
		if s.Kind == checkrun.KindAction {
			a, ok := c.project.findAction(s.ActionID)
			if !actionsAllowed(c.project, c.user, c.isAdmin) || (ok && !a.ExposeToAgent) {
				held = append(held, s)
				continue
			}
		}
		run = append(run, s)
	}
	return run, held
}

// doStage runs one stage for moment.
func (c *toolCtx) doStage(ctx context.Context, s checkrun.Stage, moment string) checkrun.Outcome {
	switch s.Kind {
	case checkrun.KindAction:
		return c.doActionStage(ctx, s)
	case checkrun.KindReview:
		return c.doReviewStage(ctx, s, moment)
	}
	limit := s.Timeout(checkTimeout)
	res := c.sandboxed(ctx, s.Command, limit)
	out := tailOutput(res.Output, maxCheckOutput)
	if res.Err != nil && strings.TrimSpace(out) == "" {
		out = res.Err.Error()
	}
	if res.TimedOut {
		out = strings.TrimSpace(fmt.Sprintf("Did not finish within %s.\n%s", limit, out))
	}
	return checkrun.Outcome{OK: res.Err == nil && !res.TimedOut, Output: out}
}

// doActionStage runs the project command a stage names, with its gate.
func (c *toolCtx) doActionStage(ctx context.Context, s checkrun.Stage) checkrun.Outcome {
	if !actionsAllowed(c.project, c.user, c.isAdmin) {
		return checkrun.Outcome{Output: "This check runs one of the project's commands on the host, which only an administrator who may run them can do."}
	}
	a, ok := c.project.findAction(s.ActionID)
	if !ok {
		return checkrun.Outcome{Output: fmt.Sprintf("This check runs a command the project no longer has (%s). Fix the project's checks.", s.ActionID)}
	}
	if a.Detached {
		return checkrun.Outcome{Output: fmt.Sprintf("%s runs detached, so it has no result for a check to read.", a.Label)}
	}
	if s.TimeoutSec > 0 {
		a.TimeoutSec = s.TimeoutSec
	}
	res := c.project.runAction(ctx, c.base, a)
	return checkrun.Outcome{OK: res.OK, Output: tailOutput(res.Output, maxCheckOutput)}
}

// runStages runs stages for moment, drawing the run in the conversation as
// one card that updates in place as each stage starts and as the run ends.
// A run that passes clears the tree's changed mark: every run includes the
// stages the end of a turn waits on.
func (c *toolCtx) runStages(ctx context.Context, stages []checkrun.Stage, moment string) checkrun.Run {
	c.checkMu.Lock()
	c.checkSeq++
	id := fmt.Sprintf("anvil-check-%s-%d", c.sessionID, c.checkSeq)
	c.checkMu.Unlock()
	title := c.runTitle(stages)
	// One run at a time per project (checks_live.go): a second waits, and
	// Stop from the page ends this one at the stage running.
	do := func(ctx context.Context, s checkrun.Stage) checkrun.Outcome { return c.doStage(ctx, s, moment) }
	runCtx, lr, err := liveChecks.begin(ctx, c.project.ID)
	if err != nil {
		return checkrun.Execute(ctx, stages, moment, do, nil)
	}
	run := checkrun.Execute(runCtx, stages, moment, do, func(r checkrun.Run) {
		liveChecks.update(lr, r)
		c.publishRun(id, title, r)
	})
	liveChecks.finish(lr, run)
	if run.State == checkrun.Passed {
		c.checkMu.Lock()
		c.editedSinceCheck = false
		c.checkMu.Unlock()
	}
	return run
}

// runTitle is what a run's card is called: the command, for a project with
// one check, as it always was; the number of checks otherwise.
func (c *toolCtx) runTitle(stages []checkrun.Stage) string {
	if len(stages) == 1 {
		return c.stageWhat(stages[0])
	}
	return fmt.Sprintf("%d checks", len(stages))
}

// stageWhat is what a stage runs, in words: its command, the label of the
// project command it names, or a review's rules.
func (c *toolCtx) stageWhat(s checkrun.Stage) string {
	if s.Kind == checkrun.KindReview {
		return "a review against: " + firstLine(s.Rules, 80)
	}
	if s.Kind == checkrun.KindAction {
		if a, ok := c.project.findAction(s.ActionID); ok {
			return a.Label
		}
		return s.ActionID
	}
	return s.Command
}

// publishRun puts a run's card in the conversation, or updates it. A run of
// more than one stage carries its stages, which the card draws as rows.
func (c *toolCtx) publishRun(id, title string, r checkrun.Run) {
	if c.emitBlock == nil {
		return
	}
	end := r.Ended
	if end.IsZero() {
		end = time.Now()
	}
	output := ""
	if f, ok := r.Failed(); ok {
		output = f.Output
	} else if u, ok := r.Unsure(); ok {
		output = u.Output
	} else if len(r.Stages) == 1 {
		output = r.Stages[0].Output
	}
	data := map[string]string{
		"state":   r.State,
		"output":  output,
		"started": r.Started.UTC().Format(time.RFC3339),
		"took":    fmt.Sprintf("%.0f", end.Sub(r.Started).Seconds()),
	}
	if len(r.Stages) > 1 {
		if b, err := json.Marshal(r.Stages); err == nil {
			data["stages"] = string(b)
		}
	}
	c.emitBlock(agenthost.Block{Type: checkBlock, ID: id, Title: title, Text: r.State, Data: data})
}

// checksFailedNote is what the agent is told when its turn ends on a failing
// check. For a project with one check it reads as it always has.
func (c *toolCtx) checksFailedNote(r checkrun.Run, stages []checkrun.Stage) string {
	f, _ := r.Failed()
	what := "fails"
	if strings.HasPrefix(f.Output, "Did not finish within") {
		what = "did not finish in time"
	}
	which := "this project's check"
	if len(stages) > 1 {
		which = fmt.Sprintf("the check %q, %d of %d of this project's checks,", f.Name, r.Done(), len(stages))
	}
	cmd := ""
	for _, s := range stages {
		if s.Name == f.Name {
			cmd = c.stageWhat(s)
			break
		}
	}
	return fmt.Sprintf("Before you finish: %s (%s) %s after your changes.\n\n%s\n\n"+
		"Fix what it reports and run the check tool again. If you cannot make it pass, say plainly in your reply what still fails and why.",
		which, strings.TrimSpace(cmd), what, f.Output)
}

// runSummary is a run in words, for the check tool's result: one line per
// stage, then the output of the one that failed.
func runSummary(r checkrun.Run, held []checkrun.Stage) string {
	var b strings.Builder
	switch r.State {
	case checkrun.Passed:
		fmt.Fprintf(&b, "All %d checks passed.\n", len(r.Stages))
	case checkrun.Unreviewed:
		u, _ := r.Unsure()
		fmt.Fprintf(&b, "No check failed, but %q could not review the change.\n", u.Name)
	case checkrun.Stopped:
		b.WriteString("The checks were stopped.\n")
	default:
		f, _ := r.Failed()
		fmt.Fprintf(&b, "The check %q failed.\n", f.Name)
	}
	for _, s := range r.Stages {
		switch s.State {
		case checkrun.Skipped, checkrun.Pending:
			fmt.Fprintf(&b, "- %s: not run\n", s.Name)
		case checkrun.Unreviewed:
			fmt.Fprintf(&b, "- %s: not reviewed: %s\n", s.Name, s.Output)
		default:
			fmt.Fprintf(&b, "- %s: %s (%.0fs)\n", s.Name, s.State, s.Took)
		}
	}
	for _, s := range held {
		fmt.Fprintf(&b, "- %s: not run for you; it runs a command on the host that only the person runs\n", s.Name)
	}
	if f, ok := r.Failed(); ok && f.Output != "" {
		fmt.Fprintf(&b, "\n%s output:\n%s", f.Name, f.Output)
	}
	return strings.TrimSpace(b.String())
}

// validateChecks normalizes a project's stages as they are saved. A stage
// that runs one of the project's commands is for someone who may run them to
// add, and has to name one that finishes; one that gates the end of a turn
// runs on the assistant's behalf, so its command has to let the assistant
// run it.
func validateChecks(in []checkrun.Stage, actions []ProjectAction, mayRunActions bool) ([]checkrun.Stage, error) {
	stages, err := checkrun.Normalize(in)
	if err != nil {
		return nil, err
	}
	for _, s := range stages {
		if s.Kind != checkrun.KindAction {
			continue
		}
		if !mayRunActions {
			return nil, fmt.Errorf("the check %q runs one of the project's commands, which only an administrator who may run them can add", s.Name)
		}
		var a *ProjectAction
		for i := range actions {
			if actions[i].ID == s.ActionID {
				a = &actions[i]
			}
		}
		switch {
		case a == nil:
			return nil, fmt.Errorf("the check %q runs a command this project does not have (%s)", s.Name, s.ActionID)
		case a.Detached:
			return nil, fmt.Errorf("the check %q runs %s, which is detached and so has no result to check", s.Name, a.Label)
		case s.Moment() == checkrun.AtTurn && !a.ExposeToAgent:
			return nil, fmt.Errorf("the check %q runs %s at the end of the assistant's turn, so %s has to let the assistant run it", s.Name, a.Label, a.Label)
		}
	}
	return stages, nil
}

// checksField is the editor's list of the stages after the check. The
// kind and command picker appear only for someone who may run the
// project's commands, and only when it has some that finish.
func checksField(actions []ProjectAction, mayRunActions bool) ui.FormField {
	var picks []ui.SelectOption
	if mayRunActions {
		for _, a := range actions {
			if !a.Detached {
				picks = append(picks, ui.SelectOption{Value: a.ID, Label: a.Label})
			}
		}
	}
	cols := []ui.FormField{{Field: "name", Label: "Name", Type: "text", Placeholder: "Tests"}}
	kinds := []ui.SelectOption{{Value: checkrun.KindCommand, Label: "A command, in the sandbox"}}
	if len(picks) > 0 {
		kinds = append(kinds, ui.SelectOption{Value: checkrun.KindAction, Label: "One of this project's commands, on the host"})
	}
	kinds = append(kinds, ui.SelectOption{Value: checkrun.KindReview, Label: "A review: a model reads the change against rules"})
	cols = append(cols,
		ui.FormField{Field: "kind", Label: "Runs", Type: "select", Default: checkrun.KindCommand, Options: kinds},
		ui.FormField{Field: "command", Label: "Command", Type: "text", Placeholder: "go vet ./...", ShowWhen: "kind:" + checkrun.KindCommand})
	if len(picks) > 0 {
		cols = append(cols, ui.FormField{Field: "action_id", Label: "Command", Type: "select", Options: picks, ShowWhen: "kind:" + checkrun.KindAction})
	}
	cols = append(cols,
		ui.FormField{Field: "rules", Label: "Rules", Type: "textarea", Rows: 3, ShowWhen: "kind:" + checkrun.KindReview,
			Placeholder: "What the change must keep to, one rule per line"},
		ui.FormField{Field: "model", Label: "Reviewer", Type: "select", ShowWhen: "kind:" + checkrun.KindReview,
			Options: []ui.SelectOption{
				{Value: "", Label: "The worker"},
				{Value: checkrun.ModelLead, Label: "The lead (never for a Private project or conversation)"},
			}})
	cols = append(cols,
		ui.FormField{Field: "when", Label: "Must pass", Type: "select",
			Options: []ui.SelectOption{
				{Value: "", Label: "Default: a sandbox command at the end of each turn, a project command or a review before a commit"},
				{Value: checkrun.AtTurn, Label: "At the end of each turn, and before a commit or a push"},
				{Value: checkrun.AtCommit, Label: "Before a commit or a push"},
				{Value: checkrun.AtPublish, Label: "Before a push"},
				{Value: checkrun.AtRequest, Label: "Never: runs only when asked"},
			}},
		ui.FormField{Field: "timeout_sec", Label: "Timeout (s)", Type: "number", Min: 0, Max: checkrun.MaxTimeout},
	)
	help := "Run after the check, in order, each only when every one before it passed. A check must pass before the moment it names and every one after it: one at the end of each turn also has to pass before a commit. " +
		"A review reads what the turn changed at the end of a turn, and the change since the last commit before a commit or a push. One that cannot review (no model, too large a change) is marked not reviewed at the end of a turn and holds up a commit or a push, which you may make with the checks skipped."
	if len(picks) > 0 {
		help += " A project command runs on the host. At the end of a turn, or for a commit the assistant makes, it runs only if the assistant may run it."
	}
	return ui.FormField{Field: "checks", Label: "More checks", Type: "rows", AddLabel: "＋ Add a check", Help: help, Columns: cols}
}

// checksPromptLine tells the assistant about the stages after the check, or
// nothing for a project that has none (its prompt reads as it always did).
func checksPromptLine(p Project) string {
	if len(p.Checks) == 0 {
		return ""
	}
	moment := map[string]string{
		checkrun.AtTurn:    "end of your turn",
		checkrun.AtCommit:  "before a commit",
		checkrun.AtPublish: "before a push",
		checkrun.AtRequest: "only when asked",
	}
	var parts []string
	for _, s := range p.Checks {
		what := "`" + s.Command + "`"
		if s.Kind == checkrun.KindReview {
			what = "a review of your change against: " + firstLine(s.Rules, 120)
		}
		if s.Kind == checkrun.KindAction {
			what = "a command on the host"
			if a, ok := p.findAction(s.ActionID); ok {
				what = a.Label + ", a command on the host"
			}
		}
		parts = append(parts, fmt.Sprintf("%s (%s, %s)", s.Name, what, moment[s.Moment()]))
	}
	lead := "This project's checks"
	if strings.TrimSpace(p.CheckCommand) != "" {
		lead = "After the check, this project's checks"
	}
	return lead + " are: " + strings.Join(parts, "; ") + ". The check tool runs them in order, each only when the one before it passed. " +
		"Those at the end of your turn run before it ends, and a failing one sends your reply back; a commit waits on every check up to it.\n"
}

// gateWords is how a gated moment is said: what is done, and that it was not.
var gateWords = map[string][2]string{
	checkrun.AtCommit:  {"commit", "committed"},
	checkrun.AtPublish: {"push", "pushed"},
}

// gate runs the stages that must pass before moment (a commit, a push) and
// says why it may not go ahead, or "" when it may. For the assistant a host
// command it may not run is not run: the moment is the person's to make.
func (c *toolCtx) gate(ctx context.Context, moment string, byAssistant bool) string {
	words := gateWords[moment]
	stages := gating(c.project.stages(), moment)
	if byAssistant {
		var held []checkrun.Stage
		stages, held = c.forAssistant(stages)
		if len(held) > 0 {
			return fmt.Sprintf("this %s waits on the check %q, which runs a command on the host that only the person runs: ask them to %s",
				words[0], held[0].Name, words[0])
		}
	}
	if len(stages) == 0 {
		return ""
	}
	r := c.runStages(ctx, stages, moment)
	switch r.State {
	case checkrun.Passed:
		return ""
	case checkrun.Stopped:
		return "the checks were stopped, so nothing was " + words[1]
	}
	f, _ := r.Failed()
	return fmt.Sprintf("the check %q failed, so nothing was %s.\n\n%s", f.Name, words[1], f.Output)
}

// skipChecks is a person going past the checks a moment waits on, from the
// Commit or Publish dialog: the checks are not run, the log says who, and a
// commit made says so in its message. Only a person has this. The
// assistant's commit waits on them: a check holds up the assistant and never
// the person, the rule the design set for a review that gives no verdict.
func skipChecks(p Project, user, moment string) {
	Log("[anvil] %s: %s went ahead with its checks skipped, by %s", p.Name, gateWords[moment][0], user)
}

// checksSkippedNote ends the message of a commit made past its checks.
const checksSkippedNote = "\n\nChecks skipped."

// buttonCtx runs p's checks for a person outside a turn: from Commit,
// Publish or Run checks. It has no conversation to draw a card in, and no
// turn's relay, so a command downloads only through what the project's
// cache already holds.
func buttonCtx(p Project, user string, isAdmin bool) (*toolCtx, error) {
	base, err := p.baseDir()
	if err != nil {
		return nil, err
	}
	return &toolCtx{project: p, base: base, user: user, isAdmin: isAdmin, sessionID: "page"}, nil
}
