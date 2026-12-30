// Running a detached tool call, and delivering what it produces.
//
// core decides WHETHER to detach (a tool's own estimate against a threshold);
// this is the half that needs the run registry and the conversation, both of
// which live up here. See core/task_run.go.
//
// The run is registered with an EMPTY session id on purpose. Create cancels any
// prior run on the same session — that is what makes a fresh send abort the
// previous turn — so a task sharing the chat's session id would either kill the
// turn that spawned it or be killed by the next thing the user says. It gets its
// own entry, linked to the parent by Parent() so the live surface still nests it
// under the turn it came from.
package orchestrate

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/bgrun"
	"github.com/cmcoffee/gohort/core/costledger"
	"github.com/cmcoffee/gohort/core/filenotes"
	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/gohort/core/prompts"
)

func (T *OrchestrateApp) installTaskRunner() {
	// Anything recorded as running when gohort last stopped was stopped with
	// it: say so in its conversation (runningTaskRecord). The list is taken
	// now, before any task can start, so one started in the first moments is
	// not taken for one the restart stopped.
	if T.DB != nil {
		stopped := T.DB.Keys(runningTasksTable)
		go T.reportTasksStoppedByRestart(stopped)
	}
	// Where a background result for this turn would land, as a link: the
	// thread's agent and the conversation, the same two facts the runner
	// below delivers by.
	ConversationLinkFunc = func(sess *ToolSession) ConversationLink {
		sessionID := sess.DeliverySession()
		agentID, agentName := T.runsRegistry().threadAgent(sess)
		if sessionID == "" || agentID == "" {
			return ConversationLink{}
		}
		link := ConversationLink{
			Path:  T.WebPath() + "/?agent=" + url.QueryEscape(agentID) + "&session=" + url.QueryEscape(sessionID),
			Agent: agentName,
		}
		if cs, ok := loadChatSession(UserDB(T.DB, sess.Username), agentID, sessionID); ok {
			link.Title = strings.TrimSpace(cs.Title)
		}
		return link
	}
	TaskRunnerFunc = func(sess *ToolSession, label string, fn func(ctx context.Context) (TaskProduct, error)) (TaskRun, error) {
		if sess == nil {
			return TaskRun{}, fmt.Errorf("no session")
		}
		sessionID := sess.DeliverySession()
		if sessionID == "" {
			// Nowhere to deliver the result. Better to run inline than to
			// finish into a void — core falls back when this errors.
			return TaskRun{}, fmt.Errorf("no chat session to deliver into")
		}
		// The agent that owns the conversation, read off the turn that spawned
		// us: the wake has to run as that agent, or the result arrives in the
		// thread wearing the wrong identity.
		agentID, agentName := T.runsRegistry().threadAgent(sess)
		if agentID == "" {
			return TaskRun{}, fmt.Errorf("no owning agent to deliver as")
		}
		return T.startTask(backgroundTask{
			// The conversation this run is answering, read off the turn while
			// it is still here. Recovering it later from the session id fails
			// exactly where it matters — see orchUpdatePayload.ChannelChatID.
			origin: taskOrigin{
				SessionID: sessionID, User: sess.Username, AgentID: agentID,
				ChatID: strings.TrimSpace(sess.ChannelChatID), Handle: strings.TrimSpace(sess.ChannelHandle),
				Spoken:    sess.SpokenReply,
				Requester: requesterOfTask(sess),
			},
			agentName: agentName,
			title:     label,
			label:     label,
			parentID:  parentRunFromCtx(sess.Context()),
			// A render queues on the lane of the turn that asked for it: a
			// person's goes ahead of a schedule's (WithRenderLane). The job's
			// own model calls stay background, as a detached job's always have.
			lane: RunLaneOf(sess.Context()),
			// The SET it belonged to stops with it. Without this the button
			// lies: stop the second of four renders and the next wake
			// cheerfully starts the third, because the ledger still says there
			// are pieces left and nothing told it otherwise.
			onCancel: func(runID string) {
				if n := CloseTaskSeriesForSession(sessionID); n > 0 {
					Log("[task] cancelled run %s: closed %d set(s) still running in session %s", runID, n, sessionID)
				}
			},
		}, fn), nil
	}
}

// backgroundTask is work that runs on after the turn that started it, for a
// conversation, and wakes that conversation with what it produced.
type backgroundTask struct {
	origin    taskOrigin // where the result goes, and the agent it wakes
	agentName string     // that agent's name, for the live row
	title     string     // what the live row and the conversation's job list call it
	label     string     // what the wake calls it, to the agent reading the result
	parentID  string     // the run it nests under on the live surface; "" for none
	lane      RunLane
	onCancel  func(runID string) // optional: what else stops when it is stopped
}

// startTask runs fn in the background as bt, with a live row and a Stop, and
// delivers what it returns into bt's conversation.
//
// The run is registered with no session id, for the reason at the top of this
// file, and with its own context: the turn that started it is usually over
// before it finishes, and its context with it.
func (T *OrchestrateApp) startTask(bt backgroundTask, fn func(ctx context.Context) (TaskProduct, error)) TaskRun {
	ctx, cancel := context.WithCancel(withParentRun(context.Background(), bt.parentID))
	ctx = costledger.WithSpender(ctx, costledger.Spender{Person: bt.origin.User, Agent: bt.origin.AgentID})
	ctx = WithRenderLane(ctx, bt.lane)
	run := T.runsRegistry().Create(bt.origin.User, bt.origin.AgentID, "", cancel).
		// The agent's NAME, not just its id: the live provider falls back to
		// the id when the name is empty, so a background task would sit in
		// the pill labelled with a raw UUID — which is how a user learns
		// nothing from the one surface that was meant to tell them work is
		// still running.
		Describe("task", bt.agentName, bt.title).
		Parent(bt.parentID)
	// The tree hangs off this run from here, so what fn starts nests under it.
	ctx = withRun(ctx, run)

	// Findable, and stoppable, from inside the conversation. The runs
	// registry keys by user and agent, and this run deliberately carries no
	// session id — so without this nothing could answer the only question
	// the agent actually has: what did I start in HERE, and can I stop it.
	job := TaskRun{ID: run.ID, Label: bt.title}
	RegisterBackgroundJob(bt.origin.SessionID, job, func() { run.Cancel() })
	// Recorded while it runs, so a restart that stops it is not silent.
	T.recordRunningTask(runningTaskRecord{RunID: run.ID, SessionID: bt.origin.SessionID, User: bt.origin.User,
		AgentID: bt.origin.AgentID, Label: bt.title, Started: time.Now()})
	// What it last said about its progress, for the job list
	// (background_work): asked "is it done?", the agent can say how far it is.
	SetBackgroundJobProgress(bt.origin.SessionID, run.ID, func() string { return run.Snapshot().Detail })
	// Its progress, when it reports any, beside it in the live pill.
	ctx = bgrun.WithTaskProgress(ctx, run.SetDetail)

	// The task outlives the turn that spawned it, so its spend is its
	// own — it cannot ride the turn's line, which has usually already
	// printed by the time a long render finishes. Scope it and it
	// reports when the work does. Covers the delivery wake too, since
	// that is part of what the detach costs.
	ctx, reportUsage := WithSubUsage(ctx, "task "+bt.agentName+" "+run.ID)

	go func() {
		// First defer, so it runs LAST — after the panic recovery below
		// has had its say, and after the result is delivered.
		defer reportUsage()
		defer T.forgetRunningTask(run.ID)
		defer CompleteBackgroundJob(bt.origin.SessionID, run.ID)
		defer func() {
			if r := recover(); r != nil {
				run.Complete(RunStatusFailed)
				FinishBackgroundJob(bt.origin.SessionID, run.ID)
				T.deliverTaskResult(bt.origin, run.ID, bt.label, TaskProduct{}, fmt.Errorf("task panicked: %v", r))
			}
		}()
		out, err := fn(ctx)
		withdrawn := runWithdrawn(run.ID)
		if ctx.Err() != nil {
			// Cancelled. The user already knows they stopped it; announcing
			// it again in the conversation is noise.
			run.Complete(RunStatusCanceled)
			SetBackgroundJobOutcome(bt.origin.SessionID, run.ID, "stopped before it finished; nothing from it was delivered")
			if bt.onCancel != nil {
				bt.onCancel(run.ID)
			}
			return
		}
		if withdrawn {
			// Finished in the moment the turn that started it was halted by a
			// guardrail, too late to be cancelled: it delivers nothing either.
			run.Complete(RunStatusCanceled)
			SetBackgroundJobOutcome(bt.origin.SessionID, run.ID, "withdrawn when its turn was halted; nothing from it was delivered")
			Log("[orchestrate/task] %s finished, but its turn was halted by a guardrail: withdrawn, nothing delivered", run.ID)
			return
		}
		if err != nil {
			run.Complete(RunStatusFailed)
			SetBackgroundJobOutcome(bt.origin.SessionID, run.ID, "failed ("+truncateObs(err.Error(), 160)+"); what it said was delivered into this conversation")
		} else {
			run.Complete(RunStatusCompleted)
			SetBackgroundJobOutcome(bt.origin.SessionID, run.ID, "finished; its result was delivered into this conversation")
		}
		// Finished now, not when delivered: delivering is a turn of its own,
		// and the turn delivering it was being told the work was still
		// running. It stays listed, as on its way, until it arrives.
		FinishBackgroundJob(bt.origin.SessionID, run.ID)
		T.deliverTaskResult(bt.origin, run.ID, bt.label, out, err)
	}()
	return job
}

// runningTasksTable holds a record of each background task while it runs,
// in the app's database: what it is, which conversation it reports to, and
// when it began. Deleted when the task ends however it ends. A gohort restart
// stops every task, and the process forgets them, so a conversation waited on
// a result that would never come and the agent, asked, guessed from files.
// At startup any record still here is a task the restart stopped.
const runningTasksTable = "orchestrate_running_tasks"

// runningTaskRecord is one task running in the background.
type runningTaskRecord struct {
	RunID     string    `json:"run_id"`
	SessionID string    `json:"session_id"`
	User      string    `json:"user"`
	AgentID   string    `json:"agent_id"`
	Label     string    `json:"label"`
	Started   time.Time `json:"started"`
}

func (T *OrchestrateApp) recordRunningTask(r runningTaskRecord) {
	if T == nil || T.DB == nil || r.RunID == "" || r.SessionID == "" || r.User == "" || r.AgentID == "" {
		return
	}
	T.DB.Set(runningTasksTable, r.RunID, r)
}

func (T *OrchestrateApp) forgetRunningTask(runID string) {
	if T == nil || T.DB == nil || runID == "" {
		return
	}
	T.DB.Unset(runningTasksTable, runID)
}

// reportTasksStoppedByRestart tells each conversation whose background task a
// restart stopped: a message saying what was stopped, when it had started, and
// that nothing from it arrived, with Run it again and Leave it to answer. ids
// are the records found at startup, before anything new could be recorded.
func (T *OrchestrateApp) reportTasksStoppedByRestart(ids []string) int {
	if T == nil || T.DB == nil {
		return 0
	}
	n := 0
	for _, id := range ids {
		var r runningTaskRecord
		ok := T.DB.Get(runningTasksTable, id, &r)
		T.DB.Unset(runningTasksTable, id)
		if !ok || r.SessionID == "" || r.User == "" || r.AgentID == "" {
			continue
		}
		label := strings.TrimSpace(r.Label)
		if label == "" {
			label = "background work"
		}
		text := fmt.Sprintf("The background work %q was stopped when gohort restarted, before it finished (it had started %s). Nothing from it arrived, and it is not running now. Run it again?",
			label, r.Started.In(UserLocation(r.User)).Format("Jan 2 3:04 PM"))
		msg := ChatMessage{Role: "assistant", Content: text, Created: time.Now(), ReportFrom: "Background work",
			Block: map[string]any{"kind": "block", "type": "ui_ask", "id": "restart-" + id,
				"question": text, "options": []string{"Run it again", "Leave it"}}}
		if err := T.appendToThread(UserDB(T.DB, r.User), r.AgentID, r.SessionID, ChatSession{ID: r.SessionID, AgentID: r.AgentID}, msg); err != nil {
			Warn("[task] could not tell session %s its task %s was stopped by the restart: %v", r.SessionID, id, err)
			continue
		}
		Log("[task] %s (%s) was stopped by the restart: told session %s", id, label, r.SessionID)
		n++
	}
	return n
}

// withdrawnRuns are background runs whose turn a guardrail halted: each is
// cancelled, and one that had already finished, too late to cancel, is
// dropped instead of delivered (runWithdrawn). By run id; an entry goes when
// its run ends.
var withdrawnRuns sync.Map

// runWithdrawn reports, once, whether run id was withdrawn.
func runWithdrawn(id string) bool {
	_, ok := withdrawnRuns.LoadAndDelete(id)
	return ok
}

// withdrawHaltedWork stops the background work a halted turn started. A
// guardrail that refused the reply refused what the reply was about: tonight
// the reply about a face swap was blocked, and the swap, already running,
// arrived a second later anyway.
func (t *chatTurn) withdrawHaltedWork(hook string) {
	for _, run := range t.detachLedger().Runs() {
		withdrawnRuns.Store(run.ID, time.Now())
		what := "stopped"
		if len(CancelBackgroundJobs(run.Session, run.ID)) == 0 {
			what = "withdrawn as it finished"
		}
		Log("[orchestrate.guardrail] agent=%s turn halted at %s: background task %s (%s) %s, so it delivers nothing", t.agent.ID, hook, run.ID, run.Label, what)
		if t.udb != nil && strings.TrimSpace(run.Session) != "" {
			appendSessionDiag(t.udb, t.agent.ID, run.Session, "guardrail-withdrew-task",
				fmt.Sprintf("A guardrail halted the turn at %s, so the background task it had started (%s) was %s and delivers nothing.", hook, run.Label, what))
		}
	}
}

// deliverTaskResult wakes the conversation with what the task produced.
//
// The wake carries the ORIGINAL request as well as the result. Several turns
// may have passed, so "here is your image" with no antecedent is exactly the
// unanchored reference that gets bound to the wrong thing — the model needs to
// be told which request this answers.
//
// Attachments do NOT travel in the text. They are staged against the session
// and folded into whichever turn delivers the note (stageTaskAttachments), so
// the picture rides out on the same message that announces it. Putting them in
// the model's hands instead — "the file is at this path, attach it" — is what
// produced a finished render, an announcement that it was done, and no picture.
// taskOrigin is where a background task came FROM, and therefore where its
// result has to go back to. Grouped rather than passed as five arguments,
// because every hop between the detach and the delivery needs all of it.
type taskOrigin struct {
	SessionID string
	User      string
	AgentID   string
	ChatID    string // the messaging conversation, when the task began on one
	Handle    string
	Spoken    bool          // the person asked by voice, so the result is answered to be heard
	Requester taskRequester // who asked, when it was not the owner
}

// taskRequester is who started a background task, when it was not the owner:
// the wake that delivers its result answers them, in their conversation.
// Zero means the owner (or nobody: a schedule), and the wake runs as it always
// has.
type taskRequester struct {
	NonOwner bool   `json:"non_owner,omitempty"`
	Origin   string `json:"origin,omitempty"` // the conversation they wrote from (requestOrigin)
	Name     string `json:"name,omitempty"`   // what they call themselves: attribution only
	Handle   string `json:"handle,omitempty"`
}

// requesterOfTask reads who a detaching turn was answering. Only the
// non-owner mark decides: the owner's own work, a schedule's and a monitor's
// carry no requester and stay as they are.
func requesterOfTask(sess *ToolSession) taskRequester {
	ctx := sess.Context()
	if !nonOwnerRequester(ctx) {
		return taskRequester{}
	}
	return taskRequester{
		NonOwner: true,
		Origin:   requestOrigin(ctx),
		Name:     strings.TrimSpace(sess.SpeakerName),
		Handle:   strings.TrimSpace(sess.SpeakerHandle),
	}
}

// mark puts the non-owner mark back on a wake's context, as the turn that
// started the work had it, so every gate keyed on it (owner-only fleet tools,
// standing grants, chat tools held to the origin conversation) applies again.
func (r taskRequester) mark(ctx context.Context) context.Context {
	if !r.NonOwner {
		return ctx
	}
	return withNonOwnerRequester(ctx, r.Origin)
}

// applyTo sets the wake turn's requester the way a channel inbound from that
// person does, so the owner's facts stay out of a stranger's conversation.
func (r taskRequester) applyTo(t *chatTurn, sess *ToolSession, chatID string) {
	if !r.NonOwner || t == nil {
		return
	}
	t.requesterName = r.Name
	t.requesterHandle = r.Handle
	t.requesterOwnerHandle = false
	if strings.TrimSpace(chatID) != "" {
		t.requesterChannel = "channel"
	}
	if sess != nil {
		sess.SpeakerName, sess.SpeakerHandle, sess.SpeakerIsOwner = r.Name, r.Handle, false
		sess.OutsideParty = sess.OutsideParty || t.strangerOnChannel()
	}
	if t.ctx != nil {
		t.ctx = t.withChannelStranger(t.ctx)
	}
}

func (T *OrchestrateApp) deliverTaskResult(origin taskOrigin, runID, label string, out TaskProduct, taskErr error) {
	// What came back, and what to do about it, kept apart. The first half is
	// FACT and is worth keeping in the thread: it names the handle for a
	// finished picture, the id of a produced file — the thing the user's next
	// message ("make it brighter") has to refer to. The second half is an
	// instruction for one turn only, and an instruction left lying in history
	// is one the model can read again three turns later and obey a second time.
	note := buildWakeNote(origin.SessionID, label, out, taskErr)
	// A turn waiting on this work takes it as its call's result, in place of
	// a wake. Not a step in a longer chain: its wake turn starts the next
	// pass or sends what the step held, which a waiting call cannot.
	chainFree := len(out.Held)+len(out.Carried) == 0 && strings.TrimSpace(out.Continuation) == ""
	if handToTaskWaiter(runID, taskHandoff{runID: runID, note: note, own: chainFree}) {
		return
	}
	// Give a live turn a moment to take it as a note before starting one of our
	// own: landing mid-answer reads better than a second message arriving on
	// top of one already streaming.
	time.Sleep(taskWakeGrace)
	if err := T.wakeSessionWithNote(origin, note); err != nil {
		Warn("[task] could not deliver result into session %s: %v", origin.SessionID, err)
		T.reportUndelivered(origin, label, note, err)
	}
}

// --- Waiting on background work in the turn (background_work wait) --------

// How long a turn may wait on its background work, and how often the wait
// says how it is going.
const (
	taskWaitDefault = 120 * time.Second
	taskWaitMost    = 600 * time.Second
	taskWaitTick    = 2 * time.Second
)

// taskHandoff is a finished task's result handed to the turn waiting on it.
// own is false for a step in a longer chain, which its own wake delivers.
type taskHandoff struct {
	runID string
	note  wakeNote
	own   bool
}

var (
	taskWaitMu sync.Mutex
	// taskWaiters is run id to the channel of the turn waiting on it. One
	// waiter per run; the channel holds a slot for every run it waits on.
	taskWaiters = map[string]chan taskHandoff{}
)

// handToTaskWaiter gives a finished task's result to a turn waiting on it,
// and reports whether that turn takes it in place of a wake. Under the lock,
// with the waiter's registration removed in the same step, so a result goes
// to the waiting call or to a wake, never both and never neither.
func handToTaskWaiter(runID string, h taskHandoff) bool {
	taskWaitMu.Lock()
	defer taskWaitMu.Unlock()
	ch, ok := taskWaiters[runID]
	if !ok {
		return false
	}
	delete(taskWaiters, runID)
	ch <- h
	return h.own
}

// taskWait is one background_work wait: the runs it waits on and what came
// back for them.
type taskWait struct {
	t       *chatTurn
	sess    *ToolSession
	session string
	ids     []string
	labels  map[string]string
	ch      chan taskHandoff
	got     map[string]taskHandoff
	ended   map[string]bool
	limit   time.Duration
}

// waitableBackgroundWork lets background_work's wait action run here, where
// the results are delivered: the core tool declares it, this turn does it.
func (t *chatTurn) waitableBackgroundWork(tools []AgentToolDef, sess *ToolSession) {
	for i := range tools {
		orig := tools[i].Handler
		if tools[i].Tool.Name != "background_work" || orig == nil {
			continue
		}
		tools[i].Handler = func(ctx context.Context, args map[string]any) (string, error) {
			if !strings.EqualFold(strings.TrimSpace(StringArg(args, "action")), "wait") {
				return orig(ctx, args)
			}
			return t.waitForBackgroundWork(ctx, args, sess)
		}
	}
}

// waitForBackgroundWork keeps the turn until the work it names ends, or the
// time runs out, and returns what came back. Work still running then comes
// back as its own message, as it would have.
func (t *chatTurn) waitForBackgroundWork(ctx context.Context, args map[string]any, sess *ToolSession) (string, error) {
	w, err := t.newTaskWait(args, sess)
	if w == nil || err != nil {
		return "Nothing is running in the background for this conversation, so there is nothing to wait for.", err
	}
	defer w.release()
	start := time.Now()
	deadline := time.NewTimer(w.limit)
	defer deadline.Stop()
	tick := time.NewTicker(taskWaitTick)
	defer tick.Stop()
	prog := t.newDispatchProgress(toolCardFrom(ctx), "background work")
	stopped := false
	for len(w.got)+len(w.ended) < len(w.ids) && !stopped {
		select {
		case <-ctx.Done():
			stopped = true
		case <-deadline.C:
			stopped = true
		case h := <-w.ch:
			w.got[h.runID] = h
		case <-tick.C:
			w.notice()
			prog.say(w.line(time.Since(start)))
		}
	}
	w.release()
	reply := w.reply(time.Since(start), ctx.Err() != nil)
	prog.say(w.line(time.Since(start)))
	return reply, nil
}

// newTaskWait registers a wait on the running work args names. nil when
// nothing is running to wait on.
func (t *chatTurn) newTaskWait(args map[string]any, sess *ToolSession) (*taskWait, error) {
	w := &taskWait{t: t, sess: sess, session: sess.DeliverySession(), labels: map[string]string{},
		got: map[string]taskHandoff{}, ended: map[string]bool{}, limit: taskWaitDefault}
	if n := intArg(args, "seconds"); n > 0 {
		w.limit = time.Duration(n) * time.Second
		if w.limit > taskWaitMost {
			w.limit = taskWaitMost
		}
	}
	want := strings.TrimSpace(StringArg(args, "task"))
	var running []TaskRun
	for _, j := range ListBackgroundJobs(w.session) {
		if !j.Delivering && (want == "" || j.ID == want) {
			running = append(running, j)
		}
	}
	if len(running) == 0 {
		if want != "" {
			return nil, fmt.Errorf("no work %q is running for this conversation: action=list shows what is", want)
		}
		return nil, nil
	}
	w.ch = make(chan taskHandoff, len(running))
	taskWaitMu.Lock()
	defer taskWaitMu.Unlock()
	for _, j := range running {
		if _, taken := taskWaiters[j.ID]; taken {
			continue // another turn is waiting on it already
		}
		taskWaiters[j.ID] = w.ch
		w.ids = append(w.ids, j.ID)
		w.labels[j.ID] = j.Label
	}
	if len(w.ids) == 0 {
		return nil, fmt.Errorf("another turn is already waiting on that work")
	}
	return w, nil
}

// release takes back the registrations of runs nothing came back for, and
// keeps any result handed over in the meantime. Safe to call twice.
func (w *taskWait) release() {
	taskWaitMu.Lock()
	defer taskWaitMu.Unlock()
	for _, id := range w.ids {
		if taskWaiters[id] == w.ch {
			delete(taskWaiters, id)
		}
	}
	w.drain()
}

// drain keeps every result already handed over.
func (w *taskWait) drain() {
	for {
		select {
		case h := <-w.ch:
			w.got[h.runID] = h
		default:
			return
		}
	}
}

// notice marks the runs that ended with nothing handed here: stopped, or
// gone some other way. A result is handed before its run leaves the list, so
// one not drained by then is not coming.
func (w *taskWait) notice() {
	w.drain()
	live := map[string]bool{}
	for _, j := range ListBackgroundJobs(w.session) {
		live[j.ID] = true
	}
	for _, id := range w.ids {
		if _, ok := w.got[id]; !ok && !live[id] {
			w.ended[id] = true
		}
	}
}

// line is the wait's progress: what it waits on, and for how long.
func (w *taskWait) line(d time.Duration) string {
	left := len(w.ids) - len(w.got) - len(w.ended)
	if left == 0 {
		return fmt.Sprintf("done waiting - %ds", int(d.Seconds()))
	}
	if len(w.ids) == 1 {
		line := "waiting on " + w.labels[w.ids[0]]
		for _, j := range ListBackgroundJobs(w.session) {
			if j.ID == w.ids[0] && strings.TrimSpace(j.Progress) != "" {
				line += " (" + truncateObs(j.Progress, 80) + ")"
			}
		}
		return fmt.Sprintf("%s - %ds", line, int(d.Seconds()))
	}
	return fmt.Sprintf("waiting on %d of %d - %ds", left, len(w.ids), int(d.Seconds()))
}

// reply is what the wait call returns: each result that came back, how each
// run that ended without one went, and what is still running.
func (w *taskWait) reply(d time.Duration, stopped bool) string {
	var b strings.Builder
	files := 0
	ended := map[string]string{}
	for _, j := range RecentlyEndedJobs(w.session) {
		ended[j.ID] = j.Progress
	}
	for _, id := range w.ids {
		h, ok := w.got[id]
		switch {
		case ok && h.own:
			b.WriteString(strings.TrimSpace(h.note.history) + "\n\n")
			if files == 0 {
				files = claimTaskAttachments(w.session, w.sess)
			}
		case ok:
			fmt.Fprintf(&b, "%s: finished. It is one step of a longer piece of work, so its result comes as its own message.\n\n", w.labels[id])
		case w.ended[id]:
			how := ended[id]
			if how == "" {
				how = "ended"
			}
			fmt.Fprintf(&b, "%s: %s.\n\n", w.labels[id], how)
		default:
			fmt.Fprintf(&b, "%s: still running after %ds. It comes back as its own message when it ends; nothing more to do for it now.\n\n", w.labels[id], int(d.Seconds()))
		}
	}
	if stopped {
		b.WriteString("The wait was stopped.\n")
	}
	if files > 0 {
		fmt.Fprintf(&b, "The %d file(s) it made are ATTACHED to the reply you are about to send: they go out with it. Do not attach them again.\n", files)
	}
	b.WriteString("Use what came back in your reply now.")
	return strings.TrimSpace(b.String())
}

// reportUndelivered puts a result that could not wake its conversation into
// that conversation anyway, as a plain message with what the work said, and
// tells the owner. A failed delivery used to be one warning in the server log:
// the conversation waited on a result that had ended, the agent asked "is it
// done?" could only guess, and nobody learned anything had gone wrong.
func (T *OrchestrateApp) reportUndelivered(origin taskOrigin, label string, note wakeNote, why error) {
	said := strings.TrimSpace(note.history)
	if said == "" {
		said = strings.TrimSpace(note.prompt)
	}
	said = truncateObs(said, 4000)
	content := fmt.Sprintf("The background work %q ended, but its result could not be delivered into this conversation (%s). What it said:\n\n%s",
		label, truncateObs(why.Error(), 200), said)
	if origin.User != "" && origin.AgentID != "" && origin.SessionID != "" {
		udb := UserDB(T.DB, origin.User)
		if err := T.appendToThread(udb, origin.AgentID, origin.SessionID, ChatSession{ID: origin.SessionID, AgentID: origin.AgentID},
			ChatMessage{Role: "assistant", Content: content, Created: time.Now(), ReportFrom: "Background work"}); err != nil {
			Warn("[task] could not add the undelivered result to session %s either: %v", origin.SessionID, err)
		}
	}
	if origin.User != "" && RootDB != nil {
		notices.Record(RootDB, notices.Notice{
			Owner: origin.User, Agent: origin.AgentID, Kind: notices.KindStopped,
			Title: "A background job's result could not be delivered",
			Body:  fmt.Sprintf("%q ended, but its result could not reach its conversation (%s). It has been added there as a message.", label, truncateObs(why.Error(), 200)),
		})
	}
}

// buildWakeNote writes both halves of a finished task's result and stages
// whatever it attached against the session.
func buildWakeNote(sessionID, label string, out TaskProduct, taskErr error) wakeNote {
	var fact strings.Builder
	fact.WriteString(taskWakeMarker + " The work you started earlier is done: " + label + ".\n")
	// The message that asked for it, quoted. With several jobs out at once
	// the label alone could not say which request this answers: two blends of
	// the same three people read "All three men from the three reference
	// pictures, together in..." and "...standing sid...", and the reply named the
	// wrong one.
	act := "Deliver this to the user now, and say what it was for: several messages may have passed since they asked, so name the request rather than assuming they are still looking at it."
	if req := wakeRequestQuote(out.Request); req != "" {
		fact.WriteString("They asked for it with: " + req + "\n")
		act = "Deliver this to the user now, as the answer to the message quoted above and to no other: several messages, and other work, may have passed since they asked, so say which request it answers."
	}
	if taskErr != nil {
		fact.WriteString("It FAILED: " + taskErr.Error() + "\n")
		act = "Tell the user it failed and what went wrong. Do not silently retry it."
		// The picture this turn kept back because the job built on it is
		// the furthest the work got: it goes out with the reply.
		stageHeldImages(sessionID, out.Carried)
	} else {
		fact.WriteString(strings.TrimSpace(out.Text) + "\n")
		// What went into it, by the names the agent gave. A four-photo
		// blend stopped after two passes and its reply described the fourth
		// photo in the picture: nothing told the turn delivering it which
		// photos it was made from.
		if len(out.Inputs) > 0 {
			fmt.Fprintf(&fact, "It was made from %d picture(s): %s. Nothing else went into it: a picture the request asked for that is not among these is not in it.\n",
				len(out.Inputs), strings.Join(out.Inputs, "; "))
		}
		stageHeldImages(sessionID, out.Held)
		if n := stageTaskAttachments(sessionID, out); n > 0 {
			// The fact for the thread; the instruction for this turn alone.
			// "Do not attach them again", kept in history, was read by later
			// turns as "this picture is not to be attached", and a turn asked
			// to send it again rendered a new one instead.
			fmt.Fprintf(&fact, "It produced %d file(s), sent with the message that delivered this result.\n", n)
			act += fmt.Sprintf("\nThe %d file(s) are ATTACHED to the message you are about to send: they go out with it automatically. Do not attach them again and do not describe how to find them.", n)
		}
		// What it saved rather than attached (a song, a render written to
		// disk): named, and made this turn's own when the turn claims them
		// (claimTaskAttachments), so attaching one sends what was just made.
		if made := deliverableNames(out.Made); len(made) > 0 {
			fmt.Fprintf(&fact, "It saved %s in your working folder; that is the result, and it is not attached yet. Attach what this request was for: an older file of a similar name is not it.\n", strings.Join(made, ", "))
		}
		// More of this work to do. It joins the ACT half deliberately: the
		// count and the order belong to this one turn, and an instruction to
		// "start the next one" left in the thread is one a later turn can read
		// again and act on, long after the series finished. See
		// core.SeriesContinuation.
		if c := strings.TrimSpace(out.Continuation); c != "" {
			act += "\n" + c
		}
	}
	return wakeNote{prompt: fact.String() + act, history: strings.TrimSpace(fact.String())}
}

// wakeRequestQuote is the person's request as the wake quotes it: on one line,
// clipped, in quote marks, or "" when there is none.
func wakeRequestQuote(request string) string {
	request = strings.Join(strings.Fields(request), " ")
	if request == "" {
		return ""
	}
	if r := []rune(request); len(r) > 300 {
		request = string(r[:300]) + "..."
	}
	return "\"" + request + "\""
}

// wakeNote is one finished task's result in its two forms: what the delivering
// turn is asked to do, and what the thread keeps afterwards.
type wakeNote struct {
	prompt  string // reaches the model as this turn's message
	history string // persisted (hidden) so later turns can still name the result
}

// pendingWakes buffers results for a session that has no live turn, so several
// tasks finishing together produce ONE turn instead of racing.
//
// This is the same problem the channel coalescer solves for rapid inbound
// messages, but NOT the same remedy: that one cancels and reprocesses a running
// turn with both messages folded in, which would be destructive here. A
// background result must never abort a conversation the user is having. When a
// turn IS live the note goes to the interjection queue and the turn picks it up
// between rounds; coalescing only applies to the idle case, where the
// alternative is N competing turns.
var (
	pendingWakeMu sync.Mutex
	pendingWakes  = map[string][]wakeNote{}
)

// wakeSessionWithNote delivers text into a chat session. A live turn takes it
// through the interjection queue it already drains between rounds; otherwise it
// becomes a fresh turn, merged with any sibling that lands in the same window.
//
// A result WITH attachments never takes the interjection route. The staged
// files are folded into the turn that carries the note, and a live turn built
// its session before this result existed — joining it would deliver the text
// and strand the picture, which is the exact failure this staging exists to
// end. It gets its own turn, where the fold is deterministic.
func (T *OrchestrateApp) wakeSessionWithNote(origin taskOrigin, note wakeNote) error {
	sessionID, user := origin.SessionID, origin.User
	if q := lookupInjectionQueue(sessionID); q != nil && q.Owner == user && !hasStagedAttachments(sessionID) {
		q.PushFramework(note.prompt, note.history)
		return nil
	}
	if T.bufferWake(origin, note) {
		return nil // an earlier completion owns the turn and will carry this one
	}
	return T.startWakeTurn(origin, note)
}

// startWakeTurn opens a fresh turn carrying a finished task's result.
func (T *OrchestrateApp) startWakeTurn(origin taskOrigin, note wakeNote) error {
	return fireOrchestrateUpdate(context.Background(), orchUpdatePayload{
		SessionID:     origin.SessionID,
		AgentID:       origin.AgentID,
		Username:      origin.User,
		ChannelChatID: origin.ChatID,
		ChannelHandle: origin.Handle,
		SpokenReply:   origin.Spoken,
		Requester:     origin.Requester,
		Prompt:        note.prompt,
		HistoryNote:   note.history,
		Name:          "background task",
	}, false)
}

// bufferWake reports whether someone else is going to deliver this result.
//
// The FIRST result opens a window and is delivered immediately by its caller —
// it is not buffered, and buffering it was the bug: the caller sent it, then
// the window closed and sent it a second time, so one finished render produced
// two announcements fifteen seconds apart and the second one promised a picture
// the first had already carried off.
//
// Anything arriving inside the window is buffered instead, and goes out as one
// further message when the window closes. That keeps a lone result prompt (the
// common case) while a burst still collapses to two messages rather than N.
func (T *OrchestrateApp) bufferWake(origin taskOrigin, note wakeNote) bool {
	sessionID, user := origin.SessionID, origin.User
	if !claimWakeWindow(sessionID, note) {
		return true // a window is open; whoever owns it will carry this one
	}
	go func() {
		time.Sleep(taskWakeCoalesce)
		notes := takeBufferedWakes(sessionID)
		if len(notes) == 0 {
			return // nothing else finished in the window — the owner already sent its own
		}
		// A live turn may have started during the window — prefer it, since
		// joining a conversation beats interrupting one. Unless files are
		// staged: see wakeSessionWithNote.
		if q := lookupInjectionQueue(sessionID); q != nil && q.Owner == user && !hasStagedAttachments(sessionID) {
			joined := joinWakeNotes(notes)
			q.PushFramework(joined.prompt, joined.history)
			return
		}
		if err := T.startWakeTurn(origin, joinWakeNotes(notes)); err != nil {
			Warn("[task] could not deliver %d result(s) into session %s: %v", len(notes), sessionID, err)
		}
	}()
	return false
}

// claimWakeWindow reports whether the caller OWNS delivery for this session —
// meaning it must send its own note now. An owner's note is deliberately not
// buffered; only results that land while its window is open are, and those go
// out together when it closes.
func claimWakeWindow(sessionID string, note wakeNote) bool {
	pendingWakeMu.Lock()
	defer pendingWakeMu.Unlock()
	if _, open := pendingWakes[sessionID]; open {
		pendingWakes[sessionID] = append(pendingWakes[sessionID], note)
		return false
	}
	// Present-but-empty marks the window open without queuing anything.
	pendingWakes[sessionID] = nil
	return true
}

// takeBufferedWakes closes the window and returns what accumulated in it.
func takeBufferedWakes(sessionID string) []wakeNote {
	pendingWakeMu.Lock()
	defer pendingWakeMu.Unlock()
	notes := pendingWakes[sessionID]
	delete(pendingWakes, sessionID)
	return notes
}

// joinWakeNotes merges several finished tasks into one message. Blank-line
// joined and never numbered — the same rule the channel coalescer follows,
// because numbering invents an ordering the user did not ask about and the
// model then explains. Both halves merge: one turn to deliver them, one record
// naming everything that came back.
func joinWakeNotes(notes []wakeNote) wakeNote {
	if len(notes) == 1 {
		return notes[0]
	}
	var prompts, history []string
	for _, n := range notes {
		prompts = append(prompts, n.prompt)
		if strings.TrimSpace(n.history) != "" {
			history = append(history, n.history)
		}
	}
	return wakeNote{
		prompt:  strings.Join(prompts, "\n\n"),
		history: strings.Join(history, "\n\n"),
	}
}

// --- Staged attachments -----------------------------------------------------
//
// What a detached call produced, held between the moment the task finishes and
// the moment a turn delivers its result. The turn that carries the wake note
// folds these into its own session, so they ride out on the message that
// announces them.
//
// In memory on purpose. These are the bytes of a single pending delivery, not a
// record of anything: a restart loses them, and losing them is correct — the
// wake note is gone too, and the picture is still in the image space under a
// handle the user can ask for by name.

type stagedTaskMedia struct {
	at     time.Time
	images []string
	videos []string
	files  []FileAttachment
	// held are pictures a pass kept back as a step toward a later one: not
	// folded into the turn, and sent only if that turn starts nothing more
	// (claimHeldImages).
	held []string
	// made are the files the task wrote, as absolute paths (TaskProduct.Made),
	// for the claiming turn to take as its own.
	made []string
}

var (
	stagedMediaMu sync.Mutex
	stagedMedia   = map[string]*stagedTaskMedia{}
)

// stagedMediaTTL bounds how long unclaimed bytes sit in memory. Only reached
// when a wake never produced a turn at all (the agent was deleted, the session
// went away); the normal path claims within seconds of staging.
const stagedMediaTTL = 30 * time.Minute

// stageTaskAttachments holds a finished task's attachments for the session and
// reports how many were staged. Several tasks completing together accumulate —
// their notes coalesce into one turn, so their files have to as well.
func stageTaskAttachments(sessionID string, out TaskProduct) int {
	n := len(out.Images) + len(out.Videos) + len(out.Files)
	if (n == 0 && len(deliverableNames(out.Made)) == 0) || strings.TrimSpace(sessionID) == "" {
		return 0
	}
	stagedMediaMu.Lock()
	defer stagedMediaMu.Unlock()
	sweepStagedMediaLocked()
	s := stagedMedia[sessionID]
	if s == nil {
		s = &stagedTaskMedia{}
		stagedMedia[sessionID] = s
	}
	s.at = time.Now()
	s.images = append(s.images, out.Images...)
	s.videos = append(s.videos, out.Videos...)
	s.files = append(s.files, out.Files...)
	s.made = append(s.made, out.Made...)
	return n
}

// deliverableNames are the base names of the files among paths that are made
// to be sent (isDeliverableFile), each with what its note says it is: a
// scratch file a tool also wrote is not one.
func deliverableNames(paths []string) []string {
	var out []string
	for _, p := range paths {
		name := filepath.Base(p)
		if !isDeliverableFile(name) || strings.HasPrefix(name, "_") {
			continue
		}
		// Read only: the folder the path names is the root, which keeps a
		// note file there from being a link out.
		if line := filenotes.LineFor(filepath.Dir(p), p); line != "" {
			name += " (" + line + ")"
		}
		out = append(out, name)
	}
	return out
}

// stageHeldImages keeps a held step's pictures for the session's next wake.
func stageHeldImages(sessionID string, held []string) {
	if len(held) == 0 || strings.TrimSpace(sessionID) == "" {
		return
	}
	stagedMediaMu.Lock()
	defer stagedMediaMu.Unlock()
	sweepStagedMediaLocked()
	s := stagedMedia[sessionID]
	if s == nil {
		s = &stagedTaskMedia{}
		stagedMedia[sessionID] = s
	}
	s.at = time.Now()
	s.held = append(s.held, held...)
}

// claimHeldImages takes the held pictures waiting for a session, leaving its
// attachments for claimTaskAttachments. Called first.
func claimHeldImages(sessionID string) []string {
	stagedMediaMu.Lock()
	defer stagedMediaMu.Unlock()
	s := stagedMedia[sessionID]
	if s == nil {
		return nil
	}
	held := s.held
	s.held = nil
	// A saved file with nothing attached (a song a background task wrote) is
	// still something to claim. Dropping the entry here lost it: the wake
	// named generated_music.mp3, nothing was copied in, and the agent sent
	// its own ten-day-old file by that name.
	if len(s.images)+len(s.videos)+len(s.files)+len(s.made) == 0 {
		delete(stagedMedia, sessionID)
	}
	return held
}

// hasStagedAttachments reports whether anything is waiting for this session.
func hasStagedAttachments(sessionID string) bool {
	stagedMediaMu.Lock()
	defer stagedMediaMu.Unlock()
	return stagedMedia[sessionID] != nil
}

// claimTaskAttachments folds everything staged for a session into sess, so the
// reply that turn produces carries it. Appending (rather than handing the
// caller a slice to deliver itself) puts the files in the ONE place every
// surface already collects outbound attachments from — the channel reply path,
// the messaging tools, and chat's SSE flush all read sess.Images.
//
// Returns how many were folded in, for the log line that tells you delivery
// happened at all.
func claimTaskAttachments(sessionID string, sess *ToolSession) int {
	if sess == nil || strings.TrimSpace(sessionID) == "" {
		return 0
	}
	stagedMediaMu.Lock()
	s := stagedMedia[sessionID]
	delete(stagedMedia, sessionID)
	stagedMediaMu.Unlock()
	if s == nil {
		return 0
	}
	for _, b64 := range s.images {
		sess.AppendImage(b64)
	}
	for _, b64 := range s.videos {
		sess.AppendVideo(b64)
	}
	for _, f := range s.files {
		sess.AppendFile(f)
	}
	adoptMadeFiles(sess, s.made)
	return len(s.images) + len(s.videos) + len(s.files)
}

// adoptMadeFiles makes the files a finished task wrote this turn's own work:
// offered to attach as what was just made, found by the backstop when the
// reply says it sent one and attached nothing, and refused when the agent
// reaches for an older file of the same name instead (workspace attach). A
// file already in the turn's folder is recorded by its name there; one
// written somewhere else (the folder of an agent this one ran) is copied in,
// under the next free name when the name is taken, which is the case that
// sent an old song in place of a new one.
func adoptMadeFiles(sess *ToolSession, made []string) {
	dir := filepath.Clean(sess.WorkspaceDir)
	if strings.TrimSpace(sess.WorkspaceDir) == "" || len(made) == 0 {
		return
	}
	var elsewhere []string
	for _, p := range made {
		if _, err := os.Stat(p); err != nil {
			continue // removed since (an attach with cleanup)
		}
		if rel, err := filepath.Rel(dir, p); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			sess.AddStagedFiles([]string{filepath.ToSlash(rel)})
			continue
		}
		elsewhere = append(elsewhere, p)
	}
	if len(elsewhere) > 0 {
		handBackFiles("the background task", elsewhere, sess)
	}
}

func sweepStagedMediaLocked() {
	for id, s := range stagedMedia {
		if time.Since(s.at) > stagedMediaTTL {
			Log("[task] staged attachments for session %s expired unclaimed after %s", id, stagedMediaTTL)
			delete(stagedMedia, id)
		}
	}
}

// taskWakeMarker opens every wake note. The turn that carries one claims the
// session's staged files; a turn that doesn't must not, or a picture goes out
// attached to whatever unrelated thing the user happened to say next.
const taskWakeMarker = "[BACKGROUND TASK FINISHED]"

// toolCallsInclude reports whether a turn's trace contains a named tool.
func toolCallsInclude(calls []PersistedToolCall, name string) bool {
	for _, c := range calls {
		if c.Name == name {
			return true
		}
	}
	return false
}

// isTaskWake reports whether a fire's prompt is a finished task's result rather
// than a scheduled task's brief. The two share the fire path and want opposite
// treatment at three points: the framing, the no-tool-calls guard, and the
// staged attachments.
func isTaskWake(prompt string) bool {
	return strings.Contains(prompt, taskWakeMarker) || strings.Contains(prompt, approvalWakeMarker) || strings.Contains(prompt, replyWakeMarker)
}

// taskWakeGrace is how long a completed task waits for a live turn to pick its
// result up before starting one. A result landing mid-answer reads better than
// a second assistant message arriving on top of one already streaming.
const taskWakeGrace = 2 * time.Second

// taskWakeCoalesce is how long the first completion waits for siblings before
// starting a turn. Longer than the grace period: two renders kicked off in the
// same breath finish minutes apart, not seconds.
const taskWakeCoalesce = 15 * time.Second

// --- Delivering a wake into the conversation it came from ----------------
//
// The scheduled-fire path this wake rides APPENDS to a stored session and
// stops. That is right for a recurring task posting into a web thread, and
// wrong for a background result whose conversation lives on a phone: the turn
// did everything correctly — attached the finished picture, wrote its line —
// and then the reply sat in the session record while the contact who asked for
// it got nothing.
//
// Observed end to end: the edit finished at 22:31:56, the wake turn attached
// 1.27 MB of PNG at 22:32:00, posted 103 characters at 22:32:01, and the
// outbox never saw any of it.

// wakeHasSomethingToSend reports whether a finished result has anything for
// the conversation. Audio and video count: a result that is only a song has
// no text and no picture, and is still the whole answer.
func wakeHasSomethingToSend(text string, imgs, vids []string) bool {
	return text != "" || len(imgs) > 0 || len(vids) > 0
}

// channelTargetForWake resolves the conversation a wake should be delivered to,
// or ok=false when the session isn't a channel thread (a plain web session
// needs no send — the user is looking at it).
func channelTargetForWake(owner, agentID, sessionID string) (chatID, handle string, ok bool) {
	addr := ""
	switch {
	case strings.HasPrefix(sessionID, "chan:"):
		// Per-contact thread: the address is in the id.
		addr = strings.TrimPrefix(sessionID, "chan:")
	case sessionID == cortexSessionID(agentID):
		// The cortex home IS the channel thread for a one-channel agent — that
		// collapse is exactly what effectiveChannelSession does. With more than
		// one bound channel there is no single right recipient, and guessing
		// would send a private result to the wrong conversation.
		var bound []Channel
		for _, ch := range ListChannelsForAgent(RootDB, owner, agentID) {
			if strings.TrimSpace(ch.Service) != "" {
				bound = append(bound, ch)
			}
		}
		if len(bound) != 1 {
			return "", "", false
		}
		addr = bound[0].Address
	default:
		return "", "", false
	}
	if strings.TrimSpace(addr) == "" {
		return "", "", false
	}
	// The address may be a chat id or a bare handle; the transport knows which.
	if link, has := ActiveMessagingLink(); has {
		if sum, found := link.ResolveRecipient(owner, addr); found {
			return sum.ChatID, sum.Handle, true
		}
	}
	return addr, "", true
}

// wakeChannelTarget answers where a finished task's result should be SENT.
//
// The captured origin wins. It is the conversation the work was actually asked
// for in, recorded while the turn that started it was still running, and it is
// right in the cases derivation cannot reach: a whole-service channel binds
// with an empty Address, and a cortex agent collapses every contact into one
// home thread, so the session id names the agent rather than the person. That
// combination — the ordinary way to put an agent on a messaging service —
// resolved no recipient at all, and every background result it ever produced
// went to the transcript while the person who asked heard nothing.
//
// Derivation stays as the fallback, for a task that detached before the origin
// was carried and whose payload therefore has none.
func wakeChannelTarget(p orchUpdatePayload) (chatID, handle string, ok bool) {
	if c, h := strings.TrimSpace(p.ChannelChatID), strings.TrimSpace(p.ChannelHandle); c != "" || h != "" {
		return c, h, true
	}
	return channelTargetForWake(p.Username, p.AgentID, p.SessionID)
}

// deliverWakeToChannel sends a finished task's result out over the conversation
// that asked for it. No-op for a web session, and no-op when the turn already
// sent to that conversation itself: a second copy there is worse than none.
//
// Reports whether the conversation is a channel at all, and whether this sent
// the result: the caller's "carried files but delivered nothing" warning has to
// be judged after the send, not before it.
func deliverWakeToChannel(p orchUpdatePayload, subSess *ToolSession, reply string, toolTrace []PersistedToolCall) (isChannel, sent bool) {
	if !isTaskWake(p.Prompt) {
		return false, false
	}
	chatID, handle, ok := wakeChannelTarget(p)
	// A send_message to THIS conversation delivered it. One to another chat
	// (the picture sent where the person asked) did not: the person who asked
	// still hears it is done, here.
	if ok && sentToConversation(toolTrace, chatID, handle) {
		return false, false
	}
	if !ok {
		// Say so. A silent return here is what hid this for as long as it was
		// broken: the work finished, the thread showed it, and the only person
		// who could tell it had not been delivered was the one waiting for it.
		// A web session is the ordinary case and says nothing; a session that
		// LOOKS like a channel and resolved nobody is the one worth a line.
		if strings.HasPrefix(p.SessionID, "chan:") || p.SessionID == cortexSessionID(p.AgentID) {
			Log("[task] finished work for session %s has no deliverable recipient: it is in the thread but was NOT sent to the conversation", p.SessionID)
			return true, false
		}
		return false, false
	}
	// House style holds here too. It used to run only on the interactive chat
	// path, so a scheduled report was the one reply nobody had read yet and the
	// one nothing corrected.
	text := strings.TrimSpace(prompts.ApplyRuleEnforcers(StripMetaTags(reply)))
	imgs, vids := collectMessageMedia(subSess, reply)
	if !wakeHasSomethingToSend(text, imgs, vids) {
		return true, false
	}
	// Asked by voice, answered by voice: the result goes as a voice note too,
	// as a reply to a voice note does.
	voice := ""
	if p.SpokenReply {
		voice = speakReply(subSess.Context(), p.Username, p.AgentID, text)
	}
	if _, err := operatorDeliverSpoken(p.Username, p.AgentID, chatID, handle, text, imgs, vids, voice); err != nil {
		Warn("[task] could not deliver the finished result to the conversation (%s): %v", chFirst(chatID, handle), err)
		return true, false
	}
	Log("[task] delivered a finished background result to %s (%d char(s), %d image(s), %d video(s), voice note %v)",
		chFirst(chatID, handle), len(text), len(imgs), len(vids), voice != "")
	return true, true
}

// sentToConversation reports whether a turn's send_message reached the chat
// given by chatID or handle: a successful send whose recipient or result names
// it. A send naming someone by display name alone is not counted, which only
// errs toward the person also hearing it in their own chat.
func sentToConversation(trace []PersistedToolCall, chatID, handle string) bool {
	for _, tc := range trace {
		if tc.Name != "send_message" || tc.Err != "" || !strings.HasPrefix(strings.TrimSpace(tc.Result), "Sent") {
			continue
		}
		for _, key := range []string{"to", "chat_id"} {
			v, _ := tc.Args[key].(string)
			if v = strings.TrimSpace(v); v != "" && (strings.EqualFold(v, chatID) || strings.EqualFold(v, handle)) {
				return true
			}
		}
		for _, id := range []string{chatID, handle} {
			if id != "" && strings.Contains(tc.Result, id) {
				return true
			}
		}
	}
	return false
}

// backgroundWorkOf is what a turn in sess's conversation knows of its
// background work, for the turn judge: what is still running there, and,
// when prompt is a task's wake, the work it delivers.
func backgroundWorkOf(sess *ToolSession, prompt func() string) func() ([]string, string) {
	return func() ([]string, string) {
		if sess == nil {
			return nil, ""
		}
		var running []string
		for _, j := range ListBackgroundJobs(sess.DeliverySession()) {
			if !j.Delivering {
				running = append(running, j.Label)
			}
		}
		return running, wakeLabel(prompt())
	}
}

// wakeLabel is the work a task's wake delivers, read from its prompt, or ""
// when prompt is not a wake, or is one reporting that the work failed: then
// nothing is delivered, and "here it is" would be false.
func wakeLabel(prompt string) string {
	const done = " The work you started earlier is done: "
	i := strings.Index(prompt, taskWakeMarker+done)
	if i < 0 || strings.Contains(prompt, "\nIt FAILED: ") {
		return ""
	}
	rest := prompt[i+len(taskWakeMarker+done):]
	if j := strings.Index(rest, ".\n"); j >= 0 {
		rest = rest[:j]
	}
	return strings.TrimSpace(rest)
}
