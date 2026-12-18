package orchestrate

// An approval nobody answered in time.
//
// The card used to wait five minutes with the turn parked behind it, then deny
// the call and let the turn go on: the agent was told the call was refused,
// which it reads as the owner saying no, and the answer, when it came, had
// nowhere to go. Now a card that times out is kept: the turn ends saying it is
// waiting, the card stays in the conversation with its buttons live (a reload
// or a restart draws it again), and answering it later wakes the agent in that
// conversation to carry on. An approval comes with a pass for exactly that
// call, used once, so the woken turn is not asked the same question again.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/outbound"
	"github.com/cmcoffee/gohort/core/textutil"
	"github.com/cmcoffee/gohort/tools/temptool"
)

// pendingApprovalTable keeps the cards waiting on an answer, by card id.
const pendingApprovalTable = "pending_call_approvals"

// approvalWakeMarker opens the note a woken turn carries. It is a wake like a
// finished background task's (isTaskWake), not a scheduled fire.
const approvalWakeMarker = "[APPROVAL ANSWERED]"

// pendingApprovalTTL is how long a kept card stays answerable, and a pass the
// answer grants stays usable.
const pendingApprovalTTL = 7 * 24 * time.Hour

// pendingApproval is one call waiting on its owner's answer.
type pendingApproval struct {
	ID        string    `json:"id"`
	Owner     string    `json:"owner"`
	AgentID   string    `json:"agent_id"`
	SessionID string    `json:"session_id"`
	Tool      string    `json:"tool"`
	Args      string    `json:"args"` // the call's arguments as the loop handed them to Confirm
	// Call is the call's arguments whole, as JSON: what runs when it is
	// approved (approvedCall). Empty on a card kept before it was recorded,
	// which falls back to a pass for the text in Args.
	Call string `json:"call,omitempty"`
	// Review is set when the call's card carried a checklist (a toolbox
	// action whose approval lists what it acts on): the kept card is answered
	// by a Review that reads that list again, and Allow holds Call to what
	// stays ticked (narrowKeptCall).
	Review bool `json:"review,omitempty"`
	Prompt    string    `json:"prompt"`
	Detail    string    `json:"detail"`
	Created   time.Time `json:"created"`
	Answer    string    `json:"answer,omitempty"` // "", "allow" or "deny"
	// narrowed is "n of m" when this answer held the call to fewer of its
	// items; for the reply and the wake only, never stored.
	narrowed string
}

// keepForLater turns a card that timed out into one that waits: the record,
// the card drawn in its place (live, and saved with the turn), and what the
// model is told instead of a denial. False when this turn has no conversation
// to keep a card in, or the question is not about one call; the caller then
// denies as before.
func (t *chatTurn) keepForLater(req toolConfirmRequest, oldCardID string) bool {
	if t == nil || t.sse == nil || t.session == nil || RootDB == nil || strings.TrimSpace(req.args) == "" {
		return false
	}
	p := pendingApproval{
		ID: "approval-" + UUIDv4()[:12], Owner: t.user, AgentID: t.agent.ID, SessionID: t.session.ID,
		Tool: req.tool, Args: req.args, Prompt: req.prompt, Detail: req.detail, Created: time.Now(),
		Call: t.confirmingArgs(req.tool),
	}
	p.Review = len(req.items) > 0 && p.Call != ""
	RootDB.Set(pendingApprovalTable, p.ID, p)
	t.sendConfirmResolvedLabel(oldCardID, "deny", "Not answered yet: kept below")
	block := p.block()
	t.sse.Send(block)
	t.bubblesMu.Lock()
	t.midTurnBubbles = append(t.midTurnBubbles, ChatMessage{
		Role: "assistant", Content: "Waiting for your approval: " + p.Prompt, Created: time.Now(), Block: block,
	})
	t.bubblesMu.Unlock()
	t.waitingRefusal = "NOT RUN YET: the owner has not answered the approval for this " + req.tool + " call. " +
		"It is kept in the conversation as a card they can answer later, and when they do you will be woken to carry on. " +
		"End your turn now with one short line saying you are waiting for their approval of " + req.tool +
		". Do not try to get the same result another way."
	t.recordApproval(req, "Not answered yet: kept for later")
	return true
}

// confirmRefusal is the agent loop's ConfirmRefusal: what the model is told
// when the last no was a card kept for later rather than a person saying no.
// Taken once.
func (t *chatTurn) confirmRefusal(string) string {
	if t == nil {
		return ""
	}
	t.bubblesMu.Lock()
	defer t.bubblesMu.Unlock()
	why := t.waitingRefusal
	t.waitingRefusal = ""
	return why
}

// block is the card as the page draws it (the "kept_approval" renderer).
func (p pendingApproval) block() map[string]any {
	return map[string]any{
		"kind": "block", "type": "kept_approval", "id": p.ID,
		"prompt": p.Prompt, "detail": p.Detail, "answer": p.Answer, "review": p.Review,
		// Answerable until answered, whatever is written after it.
		"keep_open": true,
	}
}

// --- a pass for exactly the approved call ------------------------------------

var resumePasses = struct {
	sync.Mutex
	until map[string]time.Time // a pass for a call's text, for a card kept before Call was recorded
	calls []approvedCall
}{until: map[string]time.Time{}}

func resumePassKey(owner, agentID, tool, args string) string {
	return owner + "\x00" + agentID + "\x00" + tool + "\x00" + strings.TrimSpace(args)
}

func grantResumePass(p pendingApproval) {
	resumePasses.Lock()
	defer resumePasses.Unlock()
	var call map[string]any
	if p.Call != "" && json.Unmarshal([]byte(p.Call), &call) == nil {
		resumePasses.calls = append(resumePasses.calls, approvedCall{
			owner: p.Owner, agentID: p.AgentID, tool: p.Tool, args: call, until: time.Now().Add(pendingApprovalTTL),
		})
		return
	}
	resumePasses.until[resumePassKey(p.Owner, p.AgentID, p.Tool, p.Args)] = time.Now().Add(pendingApprovalTTL)
}

// approvedCall is one call approved on a kept card, its arguments whole.
type approvedCall struct {
	owner, agentID, tool string
	args                 map[string]any
	until                time.Time
}

// takeApprovedCall finds the approval for a call the woken turn is making and
// spends it, returning the arguments that were approved. The call matches
// when it is the same tool and every argument it gives agrees with the
// approved one, compared as text so false and "false" agree. One it leaves
// out is fine, since the approved arguments are what run; one it adds, or
// changes, is a different call and is asked about as usual.
func takeApprovedCall(owner, agentID, tool string, made map[string]any) (map[string]any, bool) {
	resumePasses.Lock()
	defer resumePasses.Unlock()
	now := time.Now()
	kept := resumePasses.calls[:0]
	var found map[string]any
	for _, c := range resumePasses.calls {
		if now.After(c.until) {
			continue
		}
		if found == nil && c.owner == owner && c.agentID == agentID && c.tool == tool && callAgrees(made, c.args) {
			found = c.args
			continue
		}
		kept = append(kept, c)
	}
	resumePasses.calls = kept
	return found, found != nil
}

// callAgrees reports whether every argument of made has the same value in
// approved.
func callAgrees(made, approved map[string]any) bool {
	for k, v := range made {
		a, ok := approved[k]
		if !ok || argText(a) != argText(v) {
			return false
		}
	}
	return true
}

func argText(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// noteConfirming keeps the arguments of the call Confirm is about to be
// asked about (AgentLoopConfig.ConfirmingCall).
func (t *chatTurn) noteConfirming(name string, args map[string]any) {
	if t == nil {
		return
	}
	b, err := json.Marshal(args)
	if err != nil {
		return
	}
	t.confirmingMu.Lock()
	defer t.confirmingMu.Unlock()
	if t.confirming == nil {
		t.confirming = map[string]string{}
	}
	t.confirming[name] = string(b)
	if t.confirmingLive == nil {
		t.confirmingLive = map[string]map[string]any{}
	}
	t.confirmingLive[name] = args
}

// confirmingLiveArgs is the argument map of the call Confirm is being asked
// about, the one the loop runs, or nil.
func (t *chatTurn) confirmingLiveArgs(name string) map[string]any {
	if t == nil {
		return nil
	}
	t.confirmingMu.Lock()
	defer t.confirmingMu.Unlock()
	return t.confirmingLive[name]
}

// keepChecklistNote keeps the line the reply of a call narrowed on its
// approval card starts with, for withChecklistNote.
func (t *chatTurn) keepChecklistNote(name string, args map[string]any, note string) {
	t.confirmingMu.Lock()
	defer t.confirmingMu.Unlock()
	if t.checklistNotes == nil {
		t.checklistNotes = map[string]string{}
	}
	t.checklistNotes[toolCallKey(name, args)] = note
}

// withChecklistNote starts the reply of a call narrowed on its approval card
// with what ran and what the person kept out, so the model does not read the
// items left alone as a failure and try them again.
func (t *chatTurn) withChecklistNote(name string, args map[string]any, out string) string {
	if t == nil {
		return out
	}
	t.confirmingMu.Lock()
	k := toolCallKey(name, args)
	note, ok := t.checklistNotes[k]
	delete(t.checklistNotes, k)
	t.confirmingMu.Unlock()
	if !ok {
		return out
	}
	return note + "\n\n" + out
}

func (t *chatTurn) confirmingArgs(name string) string {
	if t == nil {
		return ""
	}
	t.confirmingMu.Lock()
	defer t.confirmingMu.Unlock()
	return t.confirming[name]
}

// resumeCall is AgentLoopConfig.ResumeCall: a call this agent's owner
// approved on a kept card, run with the arguments approved.
func (t *chatTurn) resumeCall(name string, args map[string]any) (map[string]any, bool) {
	if t == nil {
		return nil, false
	}
	if approved, ok := takeApprovedCall(t.user, t.agent.ID, name, args); ok {
		return approved, true
	}
	if owner := t.chatRowOwner(); owner != t.user {
		return takeApprovedCall(owner, t.agent.ID, name, args)
	}
	return nil, false
}

// takeResumePass reports whether this exact call was approved on a kept card
// and not yet made, and spends the pass if so.
func takeResumePass(owner, agentID, tool, args string) bool {
	resumePasses.Lock()
	defer resumePasses.Unlock()
	k := resumePassKey(owner, agentID, tool, args)
	exp, ok := resumePasses.until[k]
	if !ok {
		return false
	}
	delete(resumePasses.until, k)
	return time.Now().Before(exp)
}

// --- answering a kept card ---------------------------------------------------

// handleApprovalAnswer is POST /api/approvals/answer {id, answer: allow|deny,
// picked}. picked is what a kept card's Review left ticked.
func (T *OrchestrateApp) handleApprovalAnswer(c *jsonapi.Call, body struct {
	ID     string    `json:"id"`
	Answer string    `json:"answer"`
	Picked *[]string `json:"picked"`
}) (any, error) {
	user := c.User
	if body.Answer != "allow" && body.Answer != "deny" {
		return nil, jsonapi.BadRequest("send id and answer (allow or deny)")
	}
	p, err := T.answerKeptCard(user, strings.TrimSpace(body.ID), body.Answer, body.Picked)
	if err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	result := "Denied. The agent was told and will not make it."
	if p.Answer == "allow" {
		result = "Approved. The agent was woken to make the call and carry on."
		if p.narrowed != "" {
			result = "Approved on what stayed ticked (" + p.narrowed + "). The agent was woken to make that call and carry on."
		}
	}
	return map[string]any{"ok": true, "answer": p.Answer, "result": result}, nil
}

// answerPendingApproval records the answer and wakes the agent in the
// conversation the card is in.
func (T *OrchestrateApp) answerPendingApproval(user, id, answer string) (pendingApproval, error) {
	return T.answerKeptCard(user, id, answer, nil)
}

// answerKeptCard is answerPendingApproval with what a Review left ticked: an
// Allow on a card with a checklist holds the call to those of its own ids
// (narrowKeptCall), and the agent is woken to make that narrower call. With
// nothing picked (nil: an answer that did not come through the Review) the
// call stays as the card asked it.
func (T *OrchestrateApp) answerKeptCard(user, id, answer string, picked *[]string) (pendingApproval, error) {
	var p pendingApproval
	if RootDB == nil || id == "" || !RootDB.Get(pendingApprovalTable, id, &p) || p.Owner != user {
		return p, Error("no such approval waiting")
	}
	if p.Answer != "" {
		return p, Error("this was already answered")
	}
	if time.Since(p.Created) > pendingApprovalTTL {
		RootDB.Unset(pendingApprovalTable, id)
		return p, Error("this approval expired; ask the agent again")
	}
	if answer == "allow" && p.Review && picked != nil {
		call, kept, err := T.narrowKeptCall(p, *picked)
		if err != nil {
			return p, err
		}
		if call != p.Call {
			p.Call, p.narrowed = call, kept
		}
	}
	p.Answer = answer
	RootDB.Set(pendingApprovalTable, id, p)
	T.stampKeptCard(p)
	args := strings.ReplaceAll(strings.TrimSpace(p.Args), "\n", "; ")
	if p.narrowed != "" {
		args = strings.Join(namedArgs(p.Call), "; ")
	}
	var note wakeNote
	if answer == "allow" {
		grantResumePass(p)
		// The arguments as they are sent, where they were kept: a summary of
		// them was retyped with a value missing, and that is another call.
		how := "Make that call now with exactly those arguments"
		if p.Call != "" {
			how = "Make that call now with exactly these arguments: " + p.Call
		}
		if p.narrowed != "" {
			how = "They approved it on fewer items than you asked: the arguments below hold only what they left ticked. " +
				"Leave the rest alone and do not try them again unless asked. " + how
		}
		note = wakeNote{
			prompt: approvalWakeMarker + " The owner APPROVED the call you were waiting on: " + p.Tool + " (" + args + "). " +
				how + ", then finish what you were doing for them.",
			history: "The owner approved " + p.Tool + " (" + args + ").",
		}
	} else {
		note = wakeNote{
			prompt: approvalWakeMarker + " The owner DENIED the call you were waiting on: " + p.Tool + " (" + args + "). " +
				"Do not make it, and do not get the same result another way. Tell them in a line what that leaves undone.",
			history: "The owner denied " + p.Tool + " (" + args + ").",
		}
	}
	Log("[orchestrate.approval] %s answered %q on %s (%s) for agent %s", user, answer, id, p.Tool, p.AgentID)
	go func() {
		if err := T.wakeSessionWithNote(taskOrigin{SessionID: p.SessionID, User: p.Owner, AgentID: p.AgentID}, note); err != nil {
			Warn("[orchestrate.approval] could not wake session %s after %s: %v", p.SessionID, id, err)
		}
	}()
	return p, nil
}

// narrowKeptCall is a kept card's call held to what its Review left ticked:
// the ids the call itself named, never one it did not, and how many those are
// as "n of m". An error, and nothing answered, when none would be left or the
// action no longer lists what it acts on.
func (T *OrchestrateApp) narrowKeptCall(p pendingApproval, picked []string) (call, kept string, err error) {
	var args map[string]any
	if json.Unmarshal([]byte(p.Call), &args) != nil || args == nil {
		return "", "", Error("its arguments were not kept")
	}
	param := checklistParam(heldCallTool(nil, T.DB, p.Owner, p.Tool, args))
	if param == "" {
		return "", "", Error(p.Tool + " no longer lists what it acts on; open the card again")
	}
	before := len(listIDs(args[param]))
	if temptool.NarrowCall(args, param, picked) == "" {
		return p.Call, "", nil
	}
	after := len(listIDs(args[param]))
	if after == 0 {
		return "", "", Error("nothing it named was left ticked, so nothing was approved")
	}
	b, err := json.Marshal(args)
	if err != nil {
		return "", "", err
	}
	return string(b), fmt.Sprintf("%d of %d", after, before), nil
}

// listIDs is the entries of a list argument, as NarrowCall reads one: a list,
// or a string holding a JSON list.
func listIDs(v any) []any {
	if s, ok := v.(string); ok {
		var list []any
		if json.Unmarshal([]byte(strings.TrimSpace(s)), &list) == nil {
			return list
		}
		return nil
	}
	switch l := v.(type) {
	case []any:
		return l
	case []string:
		out := make([]any, len(l))
		for i, x := range l {
			out[i] = x
		}
		return out
	}
	return nil
}

// stampKeptCard writes the answer onto the card saved in the conversation, so
// a page drawing it again shows it answered, not waiting. Done before the
// woken turn loads the conversation, so that turn's save carries it too.
func (T *OrchestrateApp) stampKeptCard(p pendingApproval) {
	udb := UserDB(T.DB, p.Owner)
	if udb == nil {
		return
	}
	sess, ok := loadChatSession(udb, p.AgentID, p.SessionID)
	if !ok {
		return
	}
	for i := range sess.Messages {
		if b := sess.Messages[i].Block; b != nil && b["type"] == "kept_approval" && b["id"] == p.ID {
			sess.Messages[i].Block = p.block()
			_, _ = saveChatSession(udb, sess)
			return
		}
	}
}

// approveCallAction is one call an unattended run was held from making, to a
// toolbox action whose approval lists what it acts on (queueCall). It is
// answered on the Requests tab: Review runs the action's read then and draws
// the checklist, and Allow runs that one call, as the agent, on what stays
// ticked. Nothing about later calls changes.
const approveCallAction = "approve_call"

// heldCall is a queued call made ready to show or run: a tool session as the
// agent that asked, its toolbox and action, and the call's arguments.
type heldCall struct {
	agent  AgentRecord
	sess   *ToolSession
	tool   *TempTool
	action string
	args   map[string]any
}

// heldCallTool is the toolbox and action a call names: from the run's own
// session when there is one, else from the owner's stored tools, an action
// expanded into its own tool (box_action) included. Nil for anything that is
// not a toolbox.
func heldCallTool(sess *ToolSession, db Database, owner, name string, args map[string]any) (*TempTool, string) {
	tt, action := toolForCall(sess, name)
	if tt == nil && db != nil {
		for _, p := range LoadPersistentTempTools(db, owner) {
			t := p.Tool
			if t.Name == name {
				tt, action = &t, ""
				break
			}
			if t.Mode == TempToolModeToolbox && t.Expand && strings.HasPrefix(name, t.Name+"_") {
				tt, action = &t, strings.TrimPrefix(name, t.Name+"_")
			}
		}
	}
	if tt == nil || tt.Mode != TempToolModeToolbox {
		return nil, ""
	}
	if action == "" {
		action = StringArg(args, "action")
	}
	return tt, action
}

// checklistParam is the list parameter an action's approval shows, or "" when
// it shows nothing first.
func checklistParam(tt *TempTool, action string) string {
	if tt == nil {
		return ""
	}
	for _, a := range tt.Actions {
		if a.Name == action && a.CheckWith != "" && a.CheckItems != "" {
			return a.CheckItems
		}
	}
	return ""
}

// checklistItems is a checklist's rows as a card draws them.
func checklistItems(cl temptool.Checklist) []confirmItem {
	out := make([]confirmItem, len(cl.Items))
	for i, it := range cl.Items {
		out[i] = confirmItem{ID: it.ID, Fields: it.Fields, Note: it.Note, Ticked: it.Ticked}
	}
	return out
}

// openHeldCall readies a queued call to run as the agent that asked: its own
// network setting, workspace and credential limits, as its runs have.
func (T *OrchestrateApp) openHeldCall(ctx context.Context, a Authorization) (*heldCall, error) {
	udb := UserDB(T.DB, a.Owner)
	agent, ok := loadAgent(udb, a.Agent)
	if !ok {
		return nil, fmt.Errorf("the agent that asked is gone")
	}
	var args map[string]any
	if json.Unmarshal([]byte(a.Text), &args) != nil || args == nil {
		return nil, fmt.Errorf("its arguments were not kept")
	}
	ctx, conn := withAgentNetwork(ctx, a.Owner, agent, agentForcesPrivate(agent))
	ctx = outbound.WithActor(ctx, outbound.Actor{Agent: agent.ID, AgentName: agent.Name, Owner: agent.Owner, User: a.Owner})
	sess := &ToolSession{
		LLM: T.LLM, LeadLLM: T.LeadLLM,
		Username: a.Owner, DB: udb, AgentID: agent.ID,
		ChatSessionID:     "approved:" + a.ID,
		DeniedCredentials: credentialDenySet(agent, a.Owner),
		Network:           conn,
		Ctx:               ctx,
	}
	sess.WorkspaceDir = agentWorkspace(udb, a.Owner, agent)
	sess.DirectCredentialRefusal = directCredentialRefusal(agent, sess)
	tt, action := heldCallTool(nil, T.DB, a.Owner, a.Brief, args)
	if tt == nil {
		return nil, fmt.Errorf("%s is no longer one of your toolboxes", a.Brief)
	}
	return &heldCall{agent: agent, sess: sess, tool: tt, action: action, args: args}, nil
}

// handleHeldCallReview is what the Review of a queued call shows: who asks,
// the call, and the action's checklist read now, or why there is none.
func (T *OrchestrateApp) handleHeldCallReview(c *jsonapi.Call) (any, error) {
	a, found := GetAuthorization(RootDB, c.User, c.R.URL.Query().Get("id"))
	if !found || a.Action != approveCallAction {
		return nil, jsonapi.NotFound("no such request")
	}
	who, _ := approvalDisplay(c.UDB, c.User, a)
	return T.reviewHeldCall(c.R.Context(), a, who), nil
}

// handleKeptCardReview is the Review of a kept card whose call had a
// checklist: the same read as a held call's, as the agent that asked.
func (T *OrchestrateApp) handleKeptCardReview(c *jsonapi.Call) (any, error) {
	var p pendingApproval
	id := strings.TrimSpace(c.R.URL.Query().Get("id"))
	if RootDB == nil || id == "" || !RootDB.Get(pendingApprovalTable, id, &p) || p.Owner != c.User || !p.Review {
		return nil, jsonapi.NotFound("no such approval waiting")
	}
	if p.Answer != "" {
		return nil, jsonapi.BadRequest("this was already answered")
	}
	return T.reviewHeldCall(c.R.Context(), Authorization{ID: p.ID, Owner: p.Owner, Agent: p.AgentID, Brief: p.Tool, Text: p.Call}, ""), nil
}

// reviewHeldCall is what a Review shows: who asks (the agent's name when who
// is empty), the call, and the action's checklist read now, or why there is
// none.
func (T *OrchestrateApp) reviewHeldCall(ctx context.Context, a Authorization, who string) map[string]any {
	out := map[string]any{"who": who, "tool": a.Brief, "args": namedArgs(a.Text)}
	hc, err := T.openHeldCall(ctx, a)
	if err != nil {
		out["note"] = "It cannot run: " + err.Error() + "."
		return out
	}
	if who == "" {
		out["who"] = hc.agent.Name
	}
	cl := temptool.ChecklistFor(hc.sess, hc.tool, hc.action, hc.args)
	switch {
	case cl.Missing != "":
		out["note"] = "No list of what it acts on: " + cl.Missing + "."
	case len(cl.Items) > 0:
		out["items"] = checklistItems(cl)
	}
	return out
}

// runHeldCall runs a queued call the owner allowed, once, as the agent that
// asked, and notes what came of it in the agent's cortex, where its next run
// reads it. picked is what the Review left ticked; nil (allowed from a card
// that drew no list) keeps what the read finds now, and a call whose read
// cannot be drawn runs as it was asked, as an ordinary card's Allow does. A
// tick can only narrow the call: the ids that run are the call's own.
func (T *OrchestrateApp) runHeldCall(ctx context.Context, a Authorization, picked *[]string) string {
	udb := UserDB(T.DB, a.Owner)
	said := func(text string) string {
		appendCortexObs(udb, a.Agent, "Owner's answer", cortexKindOverflow, text)
		Log("[orchestrate/approve-call] agent=%s %s: %s", a.Agent, a.Brief, textutil.Clip(text, 200))
		return text
	}
	what := "the held call to " + a.Brief
	hc, err := T.openHeldCall(ctx, a)
	if err != nil {
		return said("The owner allowed " + what + ", but it did not run: " + err.Error() + ".")
	}
	// Decided since it was queued: the owner's never-unattended mark, or a
	// credential this agent may no longer use.
	if T.newAutonomousGate(a.Owner, a.Agent, hc.sess).neverUnattended(a.Brief) {
		return said("The owner allowed " + what + ", but it did not run: " + a.Brief + " has since been marked never to run without somebody watching.")
	}
	if cred := hc.tool.Credential; cred != "" && hc.sess.CredentialDenied(cred) {
		return said("The owner allowed " + what + ", but it did not run: this agent may no longer use the API " + cred + ".")
	}
	note := ""
	if param := checklistParam(hc.tool, hc.action); param != "" {
		var kept []string
		if picked != nil {
			kept = *picked
		} else if cl := temptool.ChecklistFor(hc.sess, hc.tool, hc.action, hc.args); cl.Missing == "" && len(cl.Items) > 0 {
			kept = keptItems(checklistItems(cl), nil)
			if kept == nil {
				kept = []string{}
			}
		}
		if kept != nil {
			if len(kept) == 0 && picked != nil {
				return said("The owner allowed " + what + " with nothing ticked, so it did not run.")
			}
			if len(kept) == 0 {
				return said("The owner allowed " + what + ", but none of what it named is there any more, so it did not run.")
			}
			note = temptool.NarrowCall(hc.args, param, kept)
		}
	}
	if hc.action != "" && StringArg(hc.args, "action") == "" {
		hc.args["action"] = hc.action
	}
	tool := *hc.tool
	res, err := temptool.DispatchTempToolDirect(hc.sess, &tool, hc.args)
	head := "The owner allowed " + what + " that a run nobody was watching was held from making, and it ran."
	if note != "" {
		head += " " + note
	}
	if err != nil {
		return said("The owner allowed " + what + ", and it ran but failed: " + err.Error())
	}
	return said(head + "\n\nResult: " + truncateObs(strings.TrimSpace(res), 1500))
}
