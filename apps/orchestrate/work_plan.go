// The tracked plan, mounted on a conversation.
//
// core owns the plan and its six tools (core/plan.go, core/plan_tools.go). This
// is the half a conversation adds: the checklist is PERSISTED on the session, so
// a plan committed to in one message is still the plan in the next, and every
// movement paints the live card the browser already knows how to draw.
//
// The renderer is not new. `orchestrate_plan` has drawn a checklist with
// per-step status, findings and blocked reasons since Builder's build plan, and
// its payload is step-for-step what a plan snapshot is — so a host that emits a
// snapshot gets the card, and re-emitting under the same id updates it in place.

package orchestrate

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// workPlanTools mounts the group for this turn, or returns nothing when the
// agent does not carry a tracked plan.
//
// Built at most once per turn and cached, because the tools close over ONE
// plan: a second group would give the same conversation two checklists that
// overwrite each other's card.
func (t *chatTurn) workPlanTools() []AgentToolDef {
	if !t.agent.WorkPlan || t.session == nil {
		return nil
	}
	if t.workPlan != nil {
		return t.workPlan.All()
	}
	plan := t.session.WorkPlan
	if plan == nil {
		plan = &WorkPlan{}
		t.session.WorkPlan = plan
	}
	set := WorkPlanTools(WorkPlanToolSpec{
		Plan: plan,
		// Not minted per turn: the card the second turn updates has to be the
		// card the first turn drew. workPlanChanged paints the session's card,
		// which this names only for a session that has not had one yet.
		PlanID:   "workplan:" + t.session.ID,
		OnChange: t.workPlanChanged,
	})
	t.workPlan = &set
	return set.All()
}

// workPlanChanged paints the card and writes the plan down.
//
// Both, on every movement, and the order matters: the card is what the person
// is watching, and the save is what makes the plan survive a turn boundary, a
// reload, or the browser going away mid-run.
//
// The card is the session's, not the spec's fixed id: a plan committed after
// the last one finished is drawn on a card of its own, so the finished one
// stays where it was instead of being rewritten with the new steps.
func (t *chatTurn) workPlanChanged(c WorkPlanChange) {
	card := t.session.WorkPlanCard
	if card == "" {
		card = c.PlanID
	}
	if c.Kind == "set" {
		t.toolMu.Lock()
		prev := t.session.keptPlanCard(card)
		open := prev != nil && planStepsOpen(prev.Plan)
		t.toolMu.Unlock()
		card = t.nextPlanCard(card, open, "workplan:")
	}
	t.session.WorkPlanCard = card
	t.paintPlanCard(card, planCardSteps(c.Steps), c.Reason)
	t.saveSession()
}

// conversationPlanBlock is the tracked plan as the agent reads it, at the
// start of a turn and on a wake: "" with no plan, or none of it left to do.
//
// The plan is stored, and the agent used to see it only in the results of
// the calls that moved it. Those are what a long conversation trims, so a
// step late in the work went on a summary of what the early steps found
// rather than on the findings themselves. Given as it is stored, the record
// outlasts the trim; on a chat turn it is a kept block (memory.go), so it is
// given again when it changes or when its last copy falls out of view.
func conversationPlanBlock(plan *WorkPlan) string {
	if plan == nil || !plan.IsSet() || plan.Pending() == 0 {
		return ""
	}
	steps := plan.Snapshot()
	done, _ := planDone(plan)
	var b strings.Builder
	fmt.Fprintf(&b, "[YOUR PLAN IN THIS CONVERSATION, as it is stored: %d of %d steps done. Older tool results fall out of what you can see; this does not. What a done step found is what that step established: build on it rather than working it out again.\n", done, len(steps))
	b.WriteString(planStepLines(steps))
	b.WriteString("Carry on from the first step not done: mark_step_in_progress, do its work, then record_step_findings or mark_step_blocked. Use revise_plan when what is left no longer fits.]")
	return b.String()
}

// conversationPlanView is the plan block a wake's system prompt carries, for
// an agent that keeps a tracked plan. A run with a goal has the task's plan
// instead (taskPlanBlock): one plan per run.
func (fr *fireRun) conversationPlanView() string {
	if !fr.agent.WorkPlan || fr.p.hasGoal() {
		return ""
	}
	if block := conversationPlanBlock(fr.sess.WorkPlan); block != "" {
		return "\n\n" + block
	}
	return ""
}

// conversationPlanTools mounts the conversation's tracked plan on a wake, as
// a chat turn mounts it (workPlanTools). A background job finishing, a wait
// ending, a schedule firing: each is a turn in the conversation, and a
// tracked-plan agent woke with neither its plan nor the tools to move it.
func (fr *fireRun) conversationPlanTools() []AgentToolDef {
	if !fr.agent.WorkPlan {
		return nil
	}
	if fr.sess.WorkPlan == nil {
		fr.sess.WorkPlan = &WorkPlan{}
	}
	set := WorkPlanTools(WorkPlanToolSpec{
		Plan:     fr.sess.WorkPlan,
		PlanID:   "workplan:" + fr.loadSession,
		OnChange: fr.keepConversationPlan,
	})
	return set.All()
}

// keepConversationPlan writes a wake's change to the plan onto the stored
// conversation, with its card, under the lock appends take. The stored copy,
// not the wake's: a message that arrived while the wake ran is kept.
//
// The card is chosen as a chat turn chooses it (workPlanChanged): a plan set
// over a finished one gets a card of its own. It is not drawn live; the page
// shows it from the stored conversation.
func (fr *fireRun) keepConversationPlan(c WorkPlanChange) {
	agentID, sid := fr.p.AgentID, fr.loadSession
	withSessionAppend(agentID, sid, func() {
		sess, ok := loadChatSession(fr.udb, agentID, sid)
		if !ok {
			sess = fr.sess
		}
		sess.WorkPlan = fr.sess.WorkPlan.Copy()
		card := sess.WorkPlanCard
		if card == "" {
			card = c.PlanID
		}
		if c.Kind == "set" {
			if prev := sess.keptPlanCard(card); prev == nil || !planStepsOpen(prev.Plan) {
				card = "workplan:" + sess.ID + "-" + UUIDv4()[:8]
			}
		}
		sess.WorkPlanCard = card
		at := time.Now()
		if prev := sess.keptPlanCard(card); prev != nil && !prev.At.IsZero() {
			at = prev.At
		}
		sess.upsert_ui_block(UIBlock{Type: "orchestrate_plan", ID: card, Plan: planCardSteps(c.Steps), At: at}, nil)
		if _, err := saveChatSession(fr.udb, sess); err != nil {
			Log("[orchestrate/scheduled] keeping the plan for session %s: %v", sid, err)
		}
	})
}

// restoreWorkPlanCard re-paints the checklist at the head of a turn that
// inherits one with steps still open, so a conversation resumed in a new
// browser tab shows the plan it is actually working rather than a blank pane
// until the next movement. A finished plan is left where it is: re-painting
// it drew it again at the end of the thread.
func (t *chatTurn) restoreWorkPlanCard() {
	if !t.agent.WorkPlan || t.session == nil || t.session.WorkPlan == nil {
		return
	}
	if t.session.WorkPlan.Pending() == 0 {
		return
	}
	card := t.session.WorkPlanCard
	if card == "" {
		card = "workplan:" + t.session.ID
		t.session.WorkPlanCard = card
	}
	t.paintPlanCard(card, planCardSteps(t.session.WorkPlan.Snapshot()), "")
}

// The to-do list: a light checklist any agent keeps for the turn it is in.
//
// It is the tracked plan's card (orchestrate_plan, plan_card.go) with one tool
// in front of it instead of six. The agent sends the whole list each time,
// each item waiting, doing or done, and the card redraws in place. Nothing is
// kept past the turn but the card itself: when the turn ends, an item still
// open is closed as not reached, so the card says what was left and does not
// pin itself over the next turn as live.
//
// An agent with a tracked plan (AgentRecord.WorkPlan) or Builder's build plan
// already has a checklist and does not get this one: one checklist per agent.
// plan_set is a different thing (it hands steps to workers) and stays.

const (
	// todoMaxItems bounds a list: past it, a list is a plan, and the agent
	// is breaking work down further than a checklist helps.
	todoMaxItems = 20
	// todoItemChars cuts an item's text: a checklist line, not a paragraph.
	todoItemChars = 160
	// todoLeftOpen is what an item still open at the end of the turn says.
	todoLeftOpen = "not reached this turn"
)

// turnTodo is a turn's list and the card it is drawn on.
type turnTodo struct {
	mu    sync.Mutex
	card  string
	items []WorkPlanStep
}

// todoState is an item's state as an agent may write it, read to the card's.
func todoState(s string) (WorkStepStatus, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "waiting", "pending", "todo", "to do", "not_started", "open":
		return WorkStepPending, true
	case "doing", "in_progress", "in progress", "active", "started", "working":
		return WorkStepInProgress, true
	case "done", "completed", "complete", "finished":
		return WorkStepDone, true
	}
	return "", false
}

// todoItems reads the tool's items: objects with text and state, or bare
// strings, which are waiting.
func todoItems(raw any) ([]WorkPlanStep, error) {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return nil, fmt.Errorf("todo takes items: the whole list, each {\"text\": ..., \"state\": \"waiting\" | \"doing\" | \"done\"}")
	}
	if len(list) > todoMaxItems {
		return nil, fmt.Errorf("todo takes at most %d items (got %d): group the small ones", todoMaxItems, len(list))
	}
	var out []WorkPlanStep
	for i, it := range list {
		var text, state string
		switch v := it.(type) {
		case string:
			text = v
		case map[string]any:
			for _, k := range []string{"text", "title", "content", "item"} {
				if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
					text = s
					break
				}
			}
			for _, k := range []string{"state", "status"} {
				if s, ok := v[k].(string); ok {
					state = s
					break
				}
			}
		}
		text = strings.Join(strings.Fields(text), " ")
		if text == "" {
			return nil, fmt.Errorf("item %d has no text", i+1)
		}
		st, ok := todoState(state)
		if !ok {
			return nil, fmt.Errorf("item %d: state %q is not waiting, doing or done", i+1, state)
		}
		out = append(out, WorkPlanStep{ID: i + 1, Title: cutRunes(text, todoItemChars), Status: st})
	}
	return out, nil
}

// cutRunes is s cut to n runes, marked "..." when cut.
func cutRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-3]) + "..."
}

// todoSummary is the line the tool returns and the check-ins read.
func todoSummary(items []WorkPlanStep) string {
	done, doing := 0, ""
	for _, it := range items {
		switch it.Status {
		case WorkStepDone:
			done++
		case WorkStepInProgress:
			if doing == "" {
				doing = it.Title
			}
		}
	}
	if done == len(items) {
		return fmt.Sprintf("All %d done.", len(items))
	}
	line := fmt.Sprintf("%d of %d done.", done, len(items))
	if doing != "" {
		line += " Now: " + doing + "."
	}
	return line
}

// offersTodo reports whether this turn's agent gets the to-do list: not when
// it already keeps a checklist of another kind.
func (t *chatTurn) offersTodo() bool {
	return t.session != nil && !t.agent.WorkPlan && !agentCanAuthor(t.agent)
}

func (t *chatTurn) todoToolDef() AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name:        "todo",
			Description: "Your checklist for this turn, shown to the person as it moves. Use it when the work has three or more steps to get through: send the list before starting, then again each time an item starts or finishes. Send the WHOLE list every time; it replaces the one before. Skip it for a question one or two calls answer.",
			Parameters: map[string]ToolParam{
				"items": {
					Type:        "array",
					Description: "Every item, in order. Each an object: text (one line, what the step does) and state: waiting, doing or done. One item doing at a time.",
					Items: &ToolParam{
						Type: "object",
						Properties: map[string]ToolParam{
							"text":  {Type: "string", Description: "One line: what this step does."},
							"state": {Type: "string", Description: "waiting, doing or done."},
						},
						Required: []string{"text", "state"},
					},
				},
			},
			Required: []string{"items"},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			items, err := todoItems(args["items"])
			if err != nil {
				return "", err
			}
			td := t.turnTodo()
			td.mu.Lock()
			if td.card == "" {
				td.card = "todo:" + t.session.ID + "-" + UUIDv4()[:8]
			}
			td.items = items
			card := td.card
			td.mu.Unlock()
			t.paintTodoCard(card, items)
			return "To-do list updated: " + todoSummary(items), nil
		},
	}
}

// turnTodo is this turn's list, made on first use.
func (t *chatTurn) turnTodo() *turnTodo {
	t.toolMu.Lock()
	defer t.toolMu.Unlock()
	if t.todo == nil {
		t.todo = &turnTodo{}
	}
	return t.todo
}

// todoLine is the list as the check-ins read it, or "" with none. A list
// exists only once a call has set it, and a call always has items.
func (t *chatTurn) todoLine() string {
	t.toolMu.Lock()
	td := t.todo
	t.toolMu.Unlock()
	if td == nil {
		return ""
	}
	td.mu.Lock()
	defer td.mu.Unlock()
	var b strings.Builder
	for _, it := range td.items {
		fmt.Fprintf(&b, "[%s] %s\n", it.Status, it.Title)
	}
	b.WriteString(todoSummary(td.items))
	return b.String()
}

// endTodo closes the turn's list: an item still open is marked as not
// reached, so the card stops reading as live.
func (t *chatTurn) endTodo() {
	t.toolMu.Lock()
	td := t.todo
	t.toolMu.Unlock()
	if td == nil {
		return
	}
	td.mu.Lock()
	open := false
	for i := range td.items {
		if s := td.items[i].Status; s == WorkStepPending || s == WorkStepInProgress {
			td.items[i].Status, td.items[i].BlockedReason = WorkStepBlocked, todoLeftOpen
			open = true
		}
	}
	card, items := td.card, append([]WorkPlanStep(nil), td.items...)
	td.mu.Unlock()
	if open && card != "" {
		t.paintTodoCard(card, items)
		t.saveSession()
	}
}

func (t *chatTurn) paintTodoCard(card string, items []WorkPlanStep) {
	t.paintPlanCardAs(card, "To do", planCardSteps(items), "")
}
