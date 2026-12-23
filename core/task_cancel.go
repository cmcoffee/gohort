// Stopping background work from inside the conversation.
//
// The user got a Stop button; the agent had nothing. "Actually, forget the
// other three" was a sentence it could only apologize to — the pictures kept
// arriving, because the thing that knew they were coming was a ledger the model
// could not see and a run it could not name.
//
// Two halves. A registry of what is running for a CONVERSATION (the runs
// registry keys by user and agent, and a detached run deliberately carries no
// session id, so neither could answer "what did I start in here?"), and a tool
// that reads it and stops things.
//
// Keyed by delivery session for the same reason delivery is: the conversation
// the work comes home to is the one it belongs to, not the sub-session a wake
// or a dispatch happened to run under. See ToolSession.DeliverySessionID.
package core

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

func init() { RegisterChatTool(&backgroundWorkTool{}) }

type backgroundJob struct {
	run      TaskRun
	cancel   func()
	at       time.Time
	progress func() string // its latest progress line, when the host reports one
	outcome  string        // how it ended, set by the host before it is dropped
}

// endedJob is a run that ended in a conversation, kept a while so the agent
// asked "is it done?" can say how it went rather than only that nothing is
// running.
type endedJob struct {
	run     TaskRun
	outcome string
	at      time.Time
}

// endedJobsKept is how long, and how many, ended runs a conversation keeps.
const (
	endedJobsFor = time.Hour
	endedJobsMax = 10
)

// SetBackgroundJobProgress gives a registered run a source for its latest
// progress line, which the job list shows beside it.
func SetBackgroundJobProgress(sessionID, runID string, progress func() string) {
	updateBackgroundJob(sessionID, runID, func(j *backgroundJob) { j.progress = progress })
}

// SetBackgroundJobOutcome records how a run ended ("finished; its result was
// delivered", "failed: ...", "stopped"), kept with it once it is dropped.
func SetBackgroundJobOutcome(sessionID, runID, outcome string) {
	updateBackgroundJob(sessionID, runID, func(j *backgroundJob) { j.outcome = strings.TrimSpace(outcome) })
}

func updateBackgroundJob(sessionID, runID string, fn func(*backgroundJob)) {
	sessionID, runID = strings.TrimSpace(sessionID), strings.TrimSpace(runID)
	bgJobsMu.Lock()
	defer bgJobsMu.Unlock()
	for i := range bgJobs[sessionID] {
		if bgJobs[sessionID][i].run.ID == runID {
			fn(&bgJobs[sessionID][i])
		}
	}
}

// RecentlyEndedJobs is what ended in a conversation in the last hour, newest
// first, each with how it ended. Held in memory: a gohort restart forgets it,
// as it stops anything running.
func RecentlyEndedJobs(sessionID string) []TaskRun {
	bgJobsMu.Lock()
	defer bgJobsMu.Unlock()
	var out []TaskRun
	for i := len(bgEnded[strings.TrimSpace(sessionID)]) - 1; i >= 0; i-- {
		e := bgEnded[strings.TrimSpace(sessionID)][i]
		if time.Since(e.at) > endedJobsFor {
			continue
		}
		run := e.run
		run.Progress = e.outcome
		run.Started = e.at
		out = append(out, run)
	}
	return out
}

// FinishBackgroundJob marks a run whose work is done and whose result is now
// being delivered. Delivering can take minutes (a turn of its own), and the
// job used to be listed as still running all that while, so the turn
// delivering it, and any turn beside it, was told the work it held was
// unfinished. Kept on the list, marked, rather than dropped: a turn that
// starts in between is told the result is on its way instead of nothing, and
// does not start the work again. CompleteBackgroundJob drops it once
// delivered. Finished work cannot be stopped: CancelBackgroundJobs passes it
// over.
func FinishBackgroundJob(sessionID, runID string) {
	sessionID, runID = strings.TrimSpace(sessionID), strings.TrimSpace(runID)
	bgJobsMu.Lock()
	defer bgJobsMu.Unlock()
	for i, j := range bgJobs[sessionID] {
		if j.run.ID == runID {
			bgJobs[sessionID][i].run.Delivering = true
		}
	}
}

var (
	bgJobsMu sync.Mutex
	bgJobs   = map[string][]backgroundJob{} // delivery session → live jobs
	bgEnded  = map[string][]endedJob{}      // delivery session → runs that ended lately, oldest first
)

// RegisterBackgroundJob records a detached run against the conversation it will
// report back to, so the agent can find it later. cancel may be nil when the
// host cannot stop it, in which case it can still be listed.
func RegisterBackgroundJob(sessionID string, run TaskRun, cancel func()) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || strings.TrimSpace(run.ID) == "" {
		return
	}
	bgJobsMu.Lock()
	defer bgJobsMu.Unlock()
	bgJobs[sessionID] = append(bgJobs[sessionID], backgroundJob{run: run, cancel: cancel, at: time.Now()})
}

// CompleteBackgroundJob drops a finished run. Called however it ended —
// delivered, failed or cancelled — because a list that keeps finished work is a
// list that tells the model to stop something already over.
func CompleteBackgroundJob(sessionID, runID string) {
	sessionID, runID = strings.TrimSpace(sessionID), strings.TrimSpace(runID)
	if sessionID == "" || runID == "" {
		return
	}
	bgJobsMu.Lock()
	defer bgJobsMu.Unlock()
	keep := bgJobs[sessionID][:0]
	for _, j := range bgJobs[sessionID] {
		if j.run.ID != runID {
			keep = append(keep, j)
			continue
		}
		noteEndedLocked(sessionID, j, "")
	}
	if len(keep) == 0 {
		delete(bgJobs, sessionID)
		return
	}
	bgJobs[sessionID] = keep
}

// noteEndedLocked keeps j as ended in its conversation, with how it ended
// (outcome, or the one the host set, or "ended"), dropping what is past the
// hour or over the count. Holds bgJobsMu.
func noteEndedLocked(sessionID string, j backgroundJob, outcome string) {
	if outcome == "" {
		outcome = j.outcome
	}
	if outcome == "" {
		outcome = "ended"
	}
	run := j.run
	run.Started = j.at
	kept := bgEnded[sessionID][:0]
	for _, e := range bgEnded[sessionID] {
		if time.Since(e.at) <= endedJobsFor {
			kept = append(kept, e)
		}
	}
	kept = append(kept, endedJob{run: run, outcome: outcome, at: time.Now()})
	if len(kept) > endedJobsMax {
		kept = kept[len(kept)-endedJobsMax:]
	}
	bgEnded[sessionID] = kept
}

// ListBackgroundJobs returns what is still running for a conversation, and
// what has finished and is being delivered (TaskRun.Delivering).
func ListBackgroundJobs(sessionID string) []TaskRun {
	bgJobsMu.Lock()
	defer bgJobsMu.Unlock()
	var out []TaskRun
	for _, j := range bgJobs[strings.TrimSpace(sessionID)] {
		run := j.run
		run.Started = j.at
		if j.progress != nil {
			run.Progress = strings.TrimSpace(j.progress())
		}
		out = append(out, run)
	}
	return out
}

// CancelBackgroundJobs stops work in a conversation and returns what it
// stopped. An empty runID stops everything running there, which is what
// "forget it" means and what the model will reach for.
//
// The sets stop too. Cancelling the render without closing the set it belonged
// to leaves the next wake starting the piece after it — the exact lie the Stop
// button had to be taught not to tell.
func CancelBackgroundJobs(sessionID, runID string) []TaskRun {
	sessionID, runID = strings.TrimSpace(sessionID), strings.TrimSpace(runID)
	if sessionID == "" {
		return nil
	}
	bgJobsMu.Lock()
	var stopped []TaskRun
	var cancels []func()
	keep := bgJobs[sessionID][:0]
	for _, j := range bgJobs[sessionID] {
		// Finished work is on its way and cannot be stopped; it stays listed
		// until it arrives.
		if (runID != "" && j.run.ID != runID) || j.run.Delivering {
			keep = append(keep, j)
			continue
		}
		stopped = append(stopped, j.run)
		noteEndedLocked(sessionID, j, "stopped before it finished; nothing from it was delivered")
		if j.cancel != nil {
			cancels = append(cancels, j.cancel)
		}
	}
	if len(keep) == 0 {
		delete(bgJobs, sessionID)
	} else {
		bgJobs[sessionID] = keep
	}
	bgJobsMu.Unlock()

	// Outside the lock: a cancel runs the host's teardown, and holding a
	// registry mutex across someone else's callback is how a stop deadlocks
	// against the completion it just triggered.
	for _, c := range cancels {
		c()
	}
	if len(stopped) > 0 {
		CloseTaskSeriesForSession(sessionID)
	}
	return stopped
}

// backgroundWorkTool lets the agent see and stop what it started.
//
// Read-and-stop only: there is no "start" here, because starting is what every
// other tool already does when the framework detaches it. This exists for the
// moment after — the user changes their mind, and the agent needs a way to act
// on that rather than narrate around it.
type backgroundWorkTool struct{}

func (t *backgroundWorkTool) Name() string { return "background_work" }

// IsFrameworkTool hides it from every tool picker.
//
// The runner force-includes this for every agent that has tools at all,
// because detaching is the framework's decision and not the agent's: work it
// started as one call keeps running after the turn whether it chose that or
// not. So the picker was offering a switch that did nothing — turn it off,
// save, and the runner adds it back on the next turn.
//
// The honest reading is that this is not a capability at all. It is the brake
// on one the framework grants unilaterally, and a list of capabilities is the
// wrong place to offer the brake: withholding it would not make an agent do
// less, it would make an agent that starts unstoppable work. The one real off
// switch stays the no-tools sentinel, where an agent has no tools to start
// anything with and so nothing to stop.
func (t *backgroundWorkTool) IsFrameworkTool() bool { return true }
func (t *backgroundWorkTool) Desc() string {
	return "See and STOP work you started that is still running in the background (a long render, a set of pictures, an install, a dispatched agent). " +
		"actions: list (what is still running for this conversation, for how long and what it last did, and what ended here in the last hour and how), stop (stop it), wait (stay in this turn until it ends and take its result here, instead of it coming back as its own message later). " +
		"Use wait when your reply needs the result and it should end within a couple of minutes; otherwise end the turn and let it come back. While you wait the person sees no reply. " +
		"When asked whether work you started is done, check with list: never guess from files. " +
		"Use stop the moment the user changes their mind (\"actually don't\", \"forget the rest\", \"cancel that\"), instead of telling them it is on the way. " +
		"Stopping a set stops the whole set, not just the piece in flight. Nothing you stop will be delivered, and nothing further will arrive."
}
func (t *backgroundWorkTool) Params() map[string]ToolParam {
	return map[string]ToolParam{
		"action": {Type: "string", Enum: []string{"list", "stop", "wait"}, Description: "list | stop | wait."},
		"task": {Type: "string", Description: "(stop, wait) Optional task id from action=\"list\". " +
			"Leave it out to stop, or wait for, EVERYTHING still running for this conversation; \"forget it\" usually means stop all."},
		"seconds": {Type: "number", Description: "(wait) How long to wait at most, in seconds: default 120, at most 600. Work still running then comes back as its own message as usual."},
	}
}
func (t *backgroundWorkTool) Caps() []Capability { return []Capability{CapRead} }

func (t *backgroundWorkTool) Run(args map[string]any) (string, error) {
	return "", fmt.Errorf("background_work needs a session to know which conversation to look at")
}

func (t *backgroundWorkTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	session := sess.DeliverySession()
	if session == "" {
		return "", fmt.Errorf("background_work needs a session to know which conversation to look at")
	}
	switch strings.ToLower(strings.TrimSpace(StringArg(args, "action"))) {
	case "", "list":
		running, delivering := splitDelivering(ListBackgroundJobs(session))
		ended := RecentlyEndedJobs(session)
		if len(running) == 0 && len(delivering) == 0 && len(ended) == 0 {
			// Said plainly, because the model's next move on an ambiguous
			// "stop that" is otherwise to claim it stopped something, and on
			// "is it done?" to guess from files. A gohort restart stops
			// everything running and forgets it, which is the case this
			// cannot tell apart from work that ended long ago.
			return "Nothing is running in the background for this conversation, and nothing ended here in the last hour that gohort knows of. There is nothing to stop. If the user is waiting on something you started, it ended more than an hour ago, or it was stopped when gohort restarted (a restart stops anything running): check whether what it should have produced exists, and if it does not, say so and start it again.", nil
		}
		var b strings.Builder
		if len(running) > 0 {
			fmt.Fprintf(&b, "%d still running:\n", len(running))
			writeJobs(&b, running, "running")
		}
		if len(delivering) > 0 {
			fmt.Fprintf(&b, "%d finished, its result being delivered to this conversation now (it cannot be stopped):\n", len(delivering))
			writeJobs(&b, delivering, "")
		}
		if len(ended) > 0 {
			fmt.Fprintf(&b, "Ended in the last hour:\n")
			writeJobs(&b, ended, "ended")
		}
		if len(running) > 0 {
			b.WriteString("Stop one with action=\"stop\", task=<id>, or all of them by omitting task.")
		}
		return strings.TrimSpace(b.String()), nil
	case "stop":
		stopped := CancelBackgroundJobs(session, strings.TrimSpace(StringArg(args, "task")))
		if len(stopped) == 0 {
			if _, delivering := splitDelivering(ListBackgroundJobs(session)); len(delivering) > 0 {
				return "Nothing was stopped: the work has already finished and its result is being delivered to this conversation now. Tell the user it is done and on its way; do not say you cancelled it.", nil
			}
			return "Nothing was stopped: there is nothing running in the background for this conversation. Do not tell the user you cancelled something; tell them there was nothing to cancel.", nil
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Stopped %d. Nothing from it will be delivered, and no further pieces will arrive:\n", len(stopped))
		for _, j := range stopped {
			b.WriteString("  " + j.ID)
			if l := strings.TrimSpace(j.Label); l != "" {
				b.WriteString(" - " + l)
			}
			b.WriteString("\n")
		}
		b.WriteString("Say so in one line. Do NOT describe jobs, queues or how the work was running: they asked you to stop, not how it stopped.")
		return b.String(), nil
	case "wait":
		// The host that runs the work takes the result to a waiting turn
		// (orchestrate wraps this action); anywhere else there is none.
		return "", fmt.Errorf("background_work wait is not available here: end your turn, and the result comes back as its own message when the work ends")
	}
	return "", fmt.Errorf("unknown action %q for background_work: use list | stop | wait", StringArg(args, "action"))
}

// splitDelivering separates work still running from work finished and being
// delivered.
func splitDelivering(jobs []TaskRun) (running, delivering []TaskRun) {
	for _, j := range jobs {
		if j.Delivering {
			delivering = append(delivering, j)
		} else {
			running = append(running, j)
		}
	}
	return running, delivering
}

// writeJobs lists jobs one to a line, id then label.
// writeJobs lists jobs one a line. how is "running" for work still going (how
// long it has run, and its latest progress), "ended" for work that ended (how
// long ago, and how), "" for neither.
func writeJobs(b *strings.Builder, jobs []TaskRun, how string) {
	for _, j := range jobs {
		b.WriteString("  " + j.ID)
		if l := strings.TrimSpace(j.Label); l != "" {
			b.WriteString(" - " + l)
		}
		ago := ""
		if !j.Started.IsZero() {
			ago = humanizeTaskDuration(time.Since(j.Started).Round(time.Second))
		}
		switch how {
		case "running":
			if ago != "" {
				b.WriteString(" (running for " + ago)
				if p := strings.TrimSpace(j.Progress); p != "" {
					b.WriteString("; latest: " + p)
				} else {
					b.WriteString("; no progress reported")
				}
				b.WriteString(")")
			}
		case "ended":
			b.WriteString(": " + strings.TrimSpace(j.Progress))
			if ago != "" {
				b.WriteString(", " + ago + " ago")
			}
		}
		b.WriteString("\n")
	}
}
