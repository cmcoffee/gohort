// Scheduled orchestrate updates — the LLM can use schedule_recurring to
// set up a recurring task that posts back into the user's current
// session (e.g. "every 30 minutes, check the build status and post if
// it's red"). Same shape as apps/chat/scheduled_updates.go but
// scoped per-(user, agent) so each fire runs against the correct
// agent's persona / tools / memory.
//
// On fire:
//   1. PRE-ARM the next occurrence (persist it before running — the
//      scheduler dequeues before invoking us, and the loop below runs
//      minutes, so a process restart mid-fire must not end the chain).
//   2. Load the user's session under the per-(user, agent) sub-store.
//   3. Build messages from the session's history + a synthetic
//      "[SCHEDULED UPDATE — fire N]" user turn.
//   4. Run a worker-tier RunAgentLoop with the target agent's
//      orchestrator_prompt + memory + facts + allowed tools.
//   5. Append the model's reply as an assistant turn in the session,
//      renewing the armed occurrence's idle clock on productive work.
//
// Guardrails (matched to chat's):
//   - Min interval 60s
//   - Max 5 active updates per session
//   - MaxFires>0 = explicit total-fire bound; 0 = indefinite, watched
//     by the renewable idle guard (tune_orch_update_idle_days)

package orchestrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/gohort/core/pacing"
	"github.com/cmcoffee/gohort/core/timing"
)

const OrchestrateScheduledUpdateKind = "orchestrate.scheduled_update"

// scheduledFireDirective is appended to every recurring fire's synthetic user
// turn. A scheduled fire runs with no human watching the instant it happens, so
// the conversational reflexes that are fine in live chat ("let me check...",
// "starting cycle N...", "shall I proceed?") are pure noise here: nobody is there
// to read the narration or answer the question, and on this path the loop ends
// the moment the model emits text without a tool call, so an intent-stub becomes
// the whole reply and posts as a bogus report card. This tells the model to skip
// the narration, actually do the work, and report only the concrete result — or
// stay silent when there is nothing to report. Prompt-only by design: we prevent
// the intent-stub at the source rather than deterministically dropping a
// no-tool-call reply after the fact, which would also eat a legitimate pure-text
// fire. If preambles still leak on the 27B, the drop is a small follow-up.
// Written without em-dashes to match house style.
const scheduledFireDirective = "[This is an autonomous scheduled fire. No human is watching right now to read narration, answer a question, or approve anything. Do NOT announce what you are about to do or narrate intent (\"let me check...\", \"starting cycle N...\", \"shall I proceed?\"). Call your tools, do the work, and reply with ONLY the concrete result of what you actually did this cycle. If there is nothing to act on or report, produce no output at all rather than a status line or preamble.]"

func init() {
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_orch_update_min_interval", Category: "Scheduling", Label: "Scheduled update min interval", Help: "Minimum interval allowed for a recurring orchestrate update.", Kind: KindSeconds, Default: 60, Min: 10, Max: 3600})
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_orch_update_max_per_session", Category: "Scheduling", Label: "Scheduled updates per session", Help: "Max active recurring updates a single session may hold.", Kind: KindInt, Default: 5, Min: 1, Max: 50})
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_orch_update_idle_days", Category: "Scheduling", Label: "Recurring task idle-reap (days)", Help: "Auto-cancel a recurring task after this many days without a productive fire or an edit.",
		Detail: "A productive fire is one that called tools. A productive fire or an edit renews the task; 0 disables the guard. This replaces the old total fire cap, so a task set to max_fires=0 runs indefinitely.", Kind: KindInt, Default: 90, Min: 7, Max: 365})
}

// orchUpdateMinInterval is the floor on a recurring update's interval.
func orchUpdateMinInterval() time.Duration { return TuneDuration("tune_orch_update_min_interval") }

// orchUpdateMaxPerSession caps active recurring updates per session.
func orchUpdateMaxPerSession() int { return TuneInt("tune_orch_update_max_per_session") }

// orchUpdateIdleDays is how many days a recurring task may go without a
// productive fire or an edit before the idle guard reaps it (0 = disabled).
func orchUpdateIdleDays() int { return TuneInt("tune_orch_update_idle_days") }

type orchUpdatePayload struct {
	// UID is the task's OWN identity, minted once at create and copied forward
	// by every re-arm.
	//
	// The scheduler task id cannot serve: a recurring task has no record, it
	// lives as its scheduler entry, and each fire arms a fresh entry with a
	// fresh UUID. So the id a console row is actioned by names the next
	// OCCURRENCE, and anything keyed on it that has to outlive a fire (this
	// task's notes) would be written where no later fire could find it.
	//
	// Empty on tasks armed before this existed; recurringTaskUID falls back to
	// the pair that has always been carried forward untouched.
	UID string `json:"uid,omitempty"`

	// LinkGroup names the link group this task runs in (schedule_links.go).
	// While set, the task's own pattern is set aside: computeNextFire parks it
	// on a dormant tick, and the group's time fires it.
	LinkGroup string `json:"link_group,omitempty"`
	// Timing is when it fires in the shared form (core/timing). When set it
	// is the whole answer: computeNextFire uses it and the pattern fields
	// below are the older form, read only for tasks armed before it.
	Timing timing.Spec `json:"timing,omitzero"`

	SessionID string `json:"session_id"`
	AgentID   string `json:"agent_id"`
	Username  string `json:"username"`
	Prompt    string `json:"prompt"`
	Name      string `json:"name,omitempty"` // short task label; empty = derive from Prompt's first line

	// HistoryNote is what the thread KEEPS of this fire's prompt, when the
	// prompt itself shouldn't be kept. A background task's wake carries both a
	// fact (what came back, and the handle naming it) and an instruction for
	// this turn only; persisting the instruction leaves the model able to read
	// it again later and act on it a second time. Empty = keep nothing, which
	// is what an ordinary recurring fire wants.
	HistoryNote string `json:"history_note,omitempty"`

	// ChannelChatID / ChannelHandle are the conversation a BACKGROUND TASK was
	// started from, captured at detach time and carried to delivery.
	//
	// Recovering it afterwards from SessionID does not work in the case that
	// matters most: a whole-service channel binds with an empty Address (it
	// matches every thread on the service), and a cortex agent collapses all of
	// them into one home thread — so the id names the agent, not the person, and
	// there is nothing left to derive a recipient FROM. That configuration
	// silently delivered nothing, forever. Derivation stays as the fallback for
	// records written before this existed.
	ChannelChatID string `json:"channel_chat_id,omitempty"`
	ChannelHandle string `json:"channel_handle,omitempty"`
	// SpokenReply marks a background task's result for someone who asked by
	// voice: the reply is written to be heard and goes back spoken, as a voice
	// note on a channel and read aloud by a web page that is open and in view.
	SpokenReply bool `json:"spoken_reply,omitempty"`
	// Requester is who started the work a background task's wake delivers,
	// when it was not the owner. The wake answers them in their conversation,
	// so it carries the limits their own turn had; without it the wake ran as
	// the owner's turn (audit of v0.9.757, finding 3). Zero for the owner's
	// own work and for every scheduled fire.
	Requester taskRequester `json:"requester,omitzero"`

	IntervalSeconds int    `json:"interval_seconds"`
	FireCount       int    `json:"fire_count"`
	CreatedAt       string `json:"created_at"`

	// Surface was where the fire reported, as EventMonitor.Surface. No longer
	// read: a recurring task runs in its agent's cortex and links SessionID, the
	// session it was made in (console_surface.go). A task wake still returns to
	// SessionID. Kept so payloads made before still decode.
	Surface string `json:"surface,omitempty"`

	// Broken parks a recurring task that has stopped and is being KEPT. Unlike a
	// monitor/standing agent (which have a stored record), a recurring task lives
	// ONLY as its scheduler entry — so "keep it, don't drop it" means re-arming a
	// dormant no-op tick with this flag set (parkRecurringBroken) instead of the
	// old silent stop. The fire handler skips running a broken task.
	// BrokenReason records why in words; BrokenCause records which KIND of stop
	// it was (one of the ParkedBy* values), because a missing dependency wants a
	// relink and an unmet objective wants more attempts. Empty on tasks parked
	// before the split, which read as ParkedByDependency.
	Broken       bool   `json:"broken,omitempty"`
	BrokenReason string `json:"broken_reason,omitempty"`
	BrokenCause  string `json:"broken_cause,omitempty"`
	// Paused holds a task its owner (or an agent, with their say) stopped for
	// now. Kept apart from Broken on purpose: Broken is read in a dozen places
	// as "something needs fixing", and a paused task has nothing wrong with
	// it. It waits on the same dormant tick, and Resume puts it back on its
	// own time (setRecurringPaused).
	Paused bool `json:"paused,omitempty"`
	// LastActive (RFC3339) is renewed on a productive fire (one that called
	// tools) and on create / edit-in-place. The idle guard reaps a task whose
	// LastActive — or CreatedAt, for legacy tasks that predate this field — is
	// older than tune_orch_update_idle_days. See reschedule().
	LastActive string `json:"last_active,omitempty"`

	// Pattern modifiers (empty Pattern == fixed, the original every-N-minutes
	// behavior). See recurring_pattern.go for the scheduling math.
	Pattern       string `json:"pattern,omitempty"`         // "" | "fixed" | "random" | "daily"
	AtMinutes     []int  `json:"at_minutes,omitempty"`      // daily: times of day, minutes since local midnight
	TimesPerDay   int    `json:"times_per_day,omitempty"`   // random: fires per active window
	MinGapSeconds int    `json:"min_gap_seconds,omitempty"` // random: minimum spacing between fires
	MaxGapSeconds int    `json:"max_gap_seconds,omitempty"` // random (continuous): maximum spacing
	HasWindow     bool   `json:"has_window,omitempty"`      // whether the daily window applies
	WindowFromMin int    `json:"window_from_min,omitempty"` // window start, minutes since local midnight
	WindowToMin   int    `json:"window_to_min,omitempty"`   // window end, minutes since local midnight
	MaxFires      int    `json:"max_fires,omitempty"`       // per-task total cap; 0 = indefinite (run until cancelled or idle-reaped)

	// Objective (docs/design/loop-objectives.md). Until is the completion check in the
	// owner's own words; empty is an ordinary recurring task, which runs its
	// cadence and never asks whether it is finished. With it set, every fire is
	// judged and the one that reaches the goal is the last.
	//
	// MaxAttempts bounds the fires that may end UNMET before the task stops and
	// says so. Distinct from MaxFires on purpose: reaching the fire cap is a
	// budget running out and retires quietly, while reaching the attempt bound
	// means the goal was never met, which is a thing the owner needs told.
	// 0 leaves MaxFires as the only bound.
	Until       string `json:"until,omitempty"`
	MaxAttempts int    `json:"max_attempts,omitempty"`
	// Attempts is what earlier fires came to, oldest first, capped at
	// objectiveAttemptsKept. It rides the payload because the payload is what
	// carries forward to the next fire — the same reason RemainingToday and
	// LastActive live here — and because the next attempt needs the reasons
	// STRUCTURED, where the run ledger holds them as prose for a person.
	Attempts []ObjectiveAttempt `json:"attempts,omitempty"`
	// AttemptsBase is the fire count at which the CURRENT attempt allowance
	// began. Zero for a fresh objective; moved forward by a Resume, so an owner
	// who fixed what a stall named gets a fresh allowance instead of one fire
	// that stalls again immediately. See objectiveAttemptNumber.
	AttemptsBase int `json:"attempts_base,omitempty"`
	// Pacing (docs/design/objective-pacing.md): what the PREVIOUS attempt asked for
	// when it moved this occurrence, so the console can say why the next run is
	// when it is instead of showing a time nobody chose.
	//
	// Written onto the armed successor by the fire that paced it, and cleared
	// when that successor arms its own. A reason that outlived the occurrence it
	// belongs to would read as a standing preference, which is exactly what
	// pacing is not: it moves one attempt, never the cadence.
	NextAttemptAt  string `json:"next_attempt_at,omitempty"`
	NextAttemptWhy string `json:"next_attempt_why,omitempty"`
	// ConsecutiveFailures counts fires that errored back to back, and backs the
	// next one off (see failure_backoff.go). Named the way EventMonitor already
	// names the same idea. Reset by the first fire that works.
	ConsecutiveFailures int `json:"consecutive_failures,omitempty"`
	// GuardrailStreak counts fires a guardrail stopped back to back, and
	// GuardrailRule names the rule that stopped the latest. A stopped fire
	// records as needing attention but is not a failure, so without these a
	// task the same rule cuts short every time looked healthy on the Scheduler.
	// Reset by the first fire that completes.
	GuardrailStreak int    `json:"guardrail_streak,omitempty"`
	GuardrailRule   string `json:"guardrail_rule,omitempty"`
	// RemainingToday holds the random pattern's still-pending fire times for the
	// current day (RFC3339), so the plan survives restarts and each fire just
	// pops the next. Empty for fixed, or when a fresh day needs planning.
	RemainingToday []string `json:"remaining_today,omitempty"`

	// A long-running task (schedule_until.go). Plan is the checklist a task with a
	// goal works through: its first run commits it, and every run after picks
	// up where the last one left it. AfterEnd counts an every-N task's gap
	// from when a run ends rather than when it started, so its runs never
	// overlap and "every minute" means back to back. MaxHours stops it after
	// that many hours of work, and WorkedSeconds is the work so far.
	Plan          *WorkPlan `json:"plan,omitempty"`
	AfterEnd      bool      `json:"after_end,omitempty"`
	MaxHours      int       `json:"max_hours,omitempty"`
	WorkedSeconds int       `json:"worked_seconds,omitempty"`
}

// orchRef points at the running OrchestrateApp so scheduler callbacks
// (which fire async, off-request) can reach the LLM + app DB. Set
// once by Routes() at startup.
var (
	orchRef   *OrchestrateApp
	orchRefMu sync.Mutex
)

// registerOrchestrateScheduledUpdates wires the scheduler handler.
// Idempotent — safe to call multiple times.
func registerOrchestrateScheduledUpdates(o *OrchestrateApp) {
	orchRefMu.Lock()
	orchRef = o
	orchRefMu.Unlock()
	// Self-recovering: a fire cut off by a restart is settled by
	// recoverInterrupted below (a cortex note, and a re-fire under its own
	// rules), so the scheduler does not run it again as well.
	RegisterSelfRecoveringScheduleHandler(OrchestrateScheduledUpdateKind, handleOrchestrateScheduledUpdate)
	// A fire an earlier process never finished: a cortex note, and once more
	// where that still makes sense (scheduled_interrupted.go). After a short
	// wait, so it settles after start rather than on it.
	RegisterSelfRecoveringScheduleHandler(OrchestrateScheduledRefireKind, handleScheduledRefire)
	go func() {
		time.Sleep(20 * time.Second)
		o.recoverInterrupted()
	}()
	// Label recurring-update tasks in the admin scheduler view + logs with the
	// owning agent + interval + prompt snippet, instead of a bare kind + uuid.
	// Registered here (not in core) because resolving the agent id to a friendly
	// name needs the orchestrate agent store; core stays generic.
	RegisterTaskDescriber(OrchestrateScheduledUpdateKind, func(payload json.RawMessage) string {
		var p orchUpdatePayload
		if json.Unmarshal(payload, &p) != nil {
			return ""
		}
		agent := p.AgentID
		if a, ok := loadAgent(UserDB(o.DB, p.Username), p.AgentID); ok && strings.TrimSpace(a.Name) != "" {
			agent = a.Name
		}
		return fmt.Sprintf("%s, %s (agent: %s)", recurringDetail(p), recurringName(p), agent)
	})
}

// recurringTaskRow pairs a recurring update's scheduler task id (the cancel
// key, needed for delete URLs) with its decoded payload. RunAt carries the
// scheduler's next-fire time (RFC3339 UTC) so status surfaces can show when the
// task fires next without re-deriving it.
type recurringTaskRow struct {
	TaskID  string
	RunAt   string
	Payload orchUpdatePayload
}

// listAgentRecurringTasks returns the recurring orchestrate updates owned by
// user that run as agentID (empty agentID = all of the user's). It filters the
// GLOBAL scheduler bucket by payload — unlike event monitors / standing agents,
// these tasks carry no <owner>:<name> storage key, so the Username filter is
// what prevents cross-user leakage and MUST NOT be dropped.
func listAgentRecurringTasks(user, agentID string) []recurringTaskRow {
	var out []recurringTaskRow
	for _, task := range ListScheduledTasks(OrchestrateScheduledUpdateKind) {
		var p orchUpdatePayload
		if json.Unmarshal(task.Payload, &p) != nil {
			continue
		}
		if p.Username != user {
			continue
		}
		if agentID != "" && p.AgentID != agentID {
			continue
		}
		out = append(out, recurringTaskRow{TaskID: task.ID, RunAt: task.RunAt, Payload: p})
	}
	return out
}

// firstLineLabel condenses a recurring task's prompt to a single short line for
// schedule rows / admin labels (first line, trimmed, rune-safe cap).
func firstLineLabel(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if r := []rune(s); len(r) > 60 {
		s = string(r[:59]) + "..."
	}
	return s
}

// recurringName is the stable label for a recurring task: its explicit Name when
// set, else the first line of its prompt. Same fallback everywhere a task is
// labelled — the admin describer, the Schedules rail, and the report card — so a
// given task reads the same in all three. Unlike the scheduler task id (which
// reschedule mints fresh each fire), this is stable across the task's lifetime.
func recurringName(p orchUpdatePayload) string {
	if n := strings.TrimSpace(p.Name); n != "" {
		return n
	}
	return firstLineLabel(p.Prompt)
}

// handleOrchestrateScheduledUpdate is the scheduler callback. Loads
// the session, runs the agent loop, appends the reply, reschedules.
// errSchedNotReady marks a fire that couldn't run because the app (or the
// user's store) wasn't wired yet — the boot race: a task that came due while
// the process was down dequeues at startup before orchestrate initializes.
// The handler re-arms a short retry instead of dropping the chain; with a
// high-frequency task this race is near-certain after any downtime, and the
// old "dropping task" path was a primary way recurring schedules evaporated.
var errSchedNotReady = errors.New("orchestrate not ready")

func handleOrchestrateScheduledUpdate(ctx context.Context, raw json.RawMessage) {
	var p orchUpdatePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		// The ONE drop that cannot leave a ledger row: the ledger is keyed by
		// owner and the owner lives inside the payload we just failed to read.
		// The log is the only place this can go.
		Log("[orchestrate/scheduled] payload unmarshal failed: %v", err)
		return
	}
	if err := fireOrchestrateUpdate(ctx, p, true); err != nil {
		if errors.Is(err, errSchedNotReady) {
			// Same payload, no fire counted — the retry IS this occurrence.
			if _, aerr := ScheduleTask(OrchestrateScheduledUpdateKind, p, time.Now().Add(2*time.Minute)); aerr != nil {
				Log("[orchestrate/scheduled] %v, retry re-arm FAILED for session %s: %v", err, p.SessionID, aerr)
				// The chain is dead: this occurrence did not run and nothing is
				// queued to try again. The successful-retry branch below stays
				// unrecorded on purpose — it is the ordinary boot race, it
				// resolves itself in two minutes, and a row per restart would
				// train the owner to ignore the ones that matter.
				recordScheduledDrop(p, RunFailed, fmt.Sprintf(
					"Did not run and could not be re-queued (%v). Nothing is scheduled, so this task is stopped until it is edited.", aerr))
			} else {
				Log("[orchestrate/scheduled] %v: retrying in 2m (session %s)", err, p.SessionID)
			}
			return
		}
		Log("[orchestrate/scheduled] %v", err)
		recordScheduledDrop(p, RunFailed, fmt.Sprintf("Did not run: %v", err))
	}
}

// scheduledOutcome is what a completed fire knows about how it went; resolve()
// turns that into the row its owner reads.
//
// A struct and a method rather than a run of inline if-statements, because this
// decision is the only surface a scheduled fire has. Nobody is watching a 4am
// run, so whatever this returns IS the report — and it was three lines of
// inline mutation reachable only by running a whole fire, which is how it
// stayed wrong without anything catching it: a run that read injected
// instructions and acted on them afterward recorded "ok", because the inputs
// were a stalled objective and the round cap and nothing else.
type scheduledOutcome struct {
	reply       string
	objLine     string // where an objective stands, when the task has one
	objStalled  bool
	hitCap      bool
	softCap     int
	stopWhy     string   // why the round check-ins ended it early (round_checkin.go)
	detections  int      // injection-scan hits during the fire
	taintBlocks int      // follow-up actions the tainted-action check stopped
	partly      []string // guardrails that blocked some of the fire's actions
}

// resolve returns the run's status and the summary that goes with it.
//
// The summary is built OUTWARD — each condition prefixes what is already there,
// so the most urgent thing ends up first. Ordering is the whole design here,
// because the Activity feed truncates: a row whose opening clause is the
// agent's own cheerful account of its work is a row that says nothing.
//
// Every condition resolves to Attention, never Failed. These are runs that DID
// their work and want a person to look at them; RunFailed means the run
// errored, and mixing the two puts a working task in the bucket for broken ones.
func (o scheduledOutcome) resolve() (RunStatus, string) {
	status, summary := RunOK, standingSummary(o.reply)
	if o.objLine != "" {
		summary = strings.ToUpper(o.objLine[:1]) + o.objLine[1:] + ". " + summary
		if o.objStalled {
			status = RunAttention
		}
	}
	if o.hitCap {
		status = RunAttention
		summary = fmt.Sprintf("stopped early after %d rounds, %s: cycle may be incomplete. %s", o.softCap, firstNonEmpty(o.stopWhy, "it used its rounds"), summary)
	}
	if len(o.partly) > 0 {
		status = RunAttention
		summary = fmt.Sprintf("Partly blocked by guardrail %s: those actions did not happen, the rest ran. %s", strings.Join(quoteAll(o.partly), ", "), summary)
	}
	// Applied last, so it reads first. Something this fire READ carried
	// instructions aimed at the agent, and flagged-and-delivered is the default
	// action — the turn carried on, and the work may well be fine. That is
	// exactly why it outranks a round cap: a truncated cycle announces itself in
	// the output, and this does not.
	//
	// A detection already lands in three places (the agent's Guardrail blocks,
	// the turn's ⚠ trail, the server log), and each is somewhere you go only
	// once you already suspect something. This row is the one that arrives
	// without being asked for.
	if o.detections > 0 {
		status = RunAttention
		summary = scanDetectionSummary(o.detections, o.taintBlocks) + " " + summary
	}
	return status, summary
}

// fireOrchestrateUpdate runs one recurring fire: load the session, assemble the
// full agent toolkit, run the loop, append the reply to the thread, and record
// the run in the ledger. When reArm is true (the scheduler-driven chain) it
// schedules the next tick on every normal exit path; when false (the console
// "Run now" test) it fires exactly once and leaves the schedule untouched — no
// reschedule, no FireCount increment, and the per-task fire cap is ignored so a
// test always runs. Returns a descriptive error only when the fire can't happen
// at all (app not ready, or the agent/session has been deleted); the scheduled
// caller logs it, the manual caller surfaces it.
//
// The fire's state is fireRun and each phase is a method on it. A phase that
// can end the fire early returns false, and what that return handed back is
// parked by exit for this function to return. The defers stay here, registered
// in the order they always were.
func fireOrchestrateUpdate(ctx context.Context, p orchUpdatePayload, reArm bool) error {
	fr := &fireRun{ctx: p.Requester.mark(withUnattended(ctx)), p: p, reArm: reArm}
	if !fr.admit() {
		return fr.ret
	}
	fr.connectNetwork()

	// PRE-ARM the next occurrence BEFORE running the fire. The scheduler
	// removed this task from the persistent queue before invoking us, and the
	// fire below runs a full agent loop — minutes on a local model. The old
	// order re-armed only after the fire returned, so a process restart (a
	// deploy, a crash) landing anywhere in that window silently ended the
	// chain with no trace: the #1 cause of "my recurring task evaporated".
	// From here on, the chain survives anything that kills this fire; the
	// productive path updates the armed payload's idle clock at the end, and
	// the panic guard below only falls back to reschedule() when the pre-arm
	// itself hadn't happened yet.
	if reArm {
		fr.preArm()
		defer fr.armAfterEnd()
		defer func() {
			if r := recover(); r != nil {
				if fr.armedID != "" {
					Log("[orchestrate/scheduled] fire panicked for session %s: %v (next fire already armed)", p.SessionID, r)
					return
				}
				Log("[orchestrate/scheduled] fire panicked for session %s: %v, rescheduling", p.SessionID, r)
				reschedule(p)
			}
		}()
	}
	fr.loadThread()
	fr.appTurn()
	defer fr.endAppTurn()
	fr.buildPrompt()
	fr.buildSession()
	defer DeleteSessionTempTools(fr.udb, fr.schedSessID)
	fr.buildToolkit()
	fr.prepareLoop()
	fr.startLiveRun()
	// Marked while it runs, so a restart that cuts it off is noticed on the
	// next start instead of leaving nothing behind.
	defer fr.app.markInflight(fr.ctx, fr.liveRun.ID, p, fr.armedID)()
	defer fr.reportUsage()
	defer bankScopedSpend(fr.ctx, spendOwner(fr.agent, p.Username), fr.agent) // a fire bills to the agent it ran (agent_spend.go)
	fr.subSess.Ctx = fr.ctx
	// Safety net only — Complete is idempotent (first call sticks), and the
	// explicit call right after the loop below lands first with the real
	// status. This catches a panic/early-return path so the run can't be
	// stuck "running" until the sweeper's retention window.
	defer fr.liveRun.Complete(RunStatusFailed)
	fr.workForSession()
	if p.SessionID != "" {
		defer func() {
			fr.liveRun.Complete(RunStatusFailed)
			noteSessionChange(p.AgentID, p.SessionID)
		}()
	}
	fr.runLoop()
	fr.countWork()
	fr.applyFinish()
	fr.prepareRecord()
	if !fr.reportable() {
		return fr.ret
	}
	fr.objectiveCheck()
	fr.composeDetail()
	fr.postReport()
	fr.recordOutcome()
	fr.renewArmed()
	return nil
}

// fireRun is one recurring fire, from its gates to the renewed successor.
// Each field is a local of the function it was cut from; the function is now
// the order of the phases and the defers between them.
type fireRun struct {
	// buildCheck is the build-plan finish check an authoring agent's run
	// gets on every dispatch path (newDispatchBuildCheck); nil otherwise.
	buildCheck *dispatchBuildCheck
	ctx        context.Context
	p          orchUpdatePayload
	reArm      bool
	app        *OrchestrateApp
	udb        Database
	agent      AgentRecord
	ok         bool
	// The network state this fire runs under - see withAgentNetwork for why
	// both halves are set together. There is no per-fire privacy toggle to OR
	// in the way a live turn ORs the user's, so the agent's own ForcePrivate is
	// the whole of it.
	//
	// Deliberately NOT registered in inflightConnectors: a fire is not a
	// session anybody is toggling, and leaving it unreachable means the one
	// thing that could loosen it mid-run cannot.
	fireConnector      *NetworkConnector
	armedID            string
	retireReason       string
	armed              orchUpdatePayload
	loadSession        string
	sess               ChatSession
	msgs               []Message
	tnotes             taskNotes
	schedSessID        string
	subSess            *ToolSession
	carriedAttachments int
	// held are the pictures a held step kept back, for this wake to send if
	// it starts no further pass (sendHeldIfStalled).
	held       []string
	tools      []AgentToolDef
	err        error
	extraTools []AgentToolDef
	// appTools are what the agent's app adds to its turn (appTurn), appPub
	// the publisher their cards go through, and appEnd ends their lifetime.
	appTools         []AgentToolDef
	appPub           *AppBlockPublisher
	appEnd           context.CancelFunc
	availableBlock   string
	customToolPrompt string
	subTurn          *chatTurn
	pacingAsk        *pacing.Ask
	facts            []MemoryFact
	sysPrompt        string
	started          time.Time
	think            bool
	softCap          int
	checkins         *roundCheckins // its round check-ins (round_checkin.go)
	// plan is the task's plan this run works (schedule_until.go), nil for a task
	// with no goal; occMu orders the writes onto the queued next run.
	plan      *WorkPlan
	occMu     sync.Mutex
	lastRound int
	// partlyBlocked names the guardrails that blocked some of this fire's
	// actions while the rest ran: reported, and marked for attention.
	partlyBlocked []string
	// Filled by the loop's OnPromptDigest hook, read by record() below.
	promptDigest PromptDigest
	// liveCalls accumulates the tool calls the model actually requested each
	// round, straight from OnStep — the SAME stream the live activity card
	// renders. This is the faithful record: a text-based-tool-call model (the
	// A3B emits calls as text, not native structures) doesn't always round-trip
	// every call into the transcript's structured ToolCalls, so reconstructing
	// the trace from the post-hoc transcript under-counts — the export then
	// showed fewer calls than the card. Recording live off OnStep closes that
	// gap; results get stitched back on from the transcript below.
	liveCalls   []ToolCall
	gate        *autonomousGate
	liveRun     *Run
	reportUsage func()
	gDecline    string
	resp        *Response
	transcript  []Message
	runErr      error
	trigger     string
	agentLabel  string
	toolTrace   []PersistedToolCall
	steps       []RunStep
	reply       string
	objLine     string
	objStopped  bool
	objStalled  bool
	pacedLine   string
	// finish is the ask of a run of a task with no goal to end it
	// (finishTool); finished and finishLine are what came of it.
	finish     *finishAsk
	finished   bool
	finishLine string
	hitCap     bool
	detail     string
	// ret is what an early return hands back, parked by exit.
	ret error
}

// exit records the error an early return hands back and tells the driver to
// take it.
// checked puts round check-ins on the fire's loop: nobody watches a fire, and
// before them it stopped at the agent's round number however well it was
// going.
func (fr *fireRun) checked(cfg AgentLoopConfig) AgentLoopConfig {
	fr.checkins = fr.subTurn.roundCheckinsFor("This fire")
	fr.checkins.asked = fr.p.Prompt
	fr.checkins.wire(&cfg)
	return cfg
}

func (fr *fireRun) exit(err error) bool {
	fr.ret = err
	return false
}

func (fr *fireRun) admit() bool {
	p := fr.p
	orchRefMu.Lock()
	fr.app = orchRef
	orchRefMu.Unlock()
	if fr.app == nil {
		return fr.exit(fmt.Errorf("%w for session %s", errSchedNotReady, p.SessionID))
	}
	// A parked (broken) task stays LISTED but never runs — re-arm its dormant tick
	// and return. Resume/relink clears Broken and puts it back on its real cadence.
	if p.Broken {
		if fr.reArm {
			parkRecurringBroken(p, "")
		}
		return fr.exit(nil)
	}
	// A paused task stays listed and waits; a Run now on its row still runs it
	// once, as it does for a paused scheduled agent.
	if p.Paused && fr.reArm {
		if _, err := ScheduleTask(OrchestrateScheduledUpdateKind, p, time.Now().Add(brokenDormantReArm)); err != nil {
			Log("[orchestrate/scheduled] paused task %s: dormant re-arm failed: %v", recurringName(p), err)
		}
		return fr.exit(nil)
	}
	// A linked task's own tick only keeps it listed: its group's time runs it
	// (schedule_links.go). A Run now on its row still runs it once.
	if p.LinkGroup != "" && fr.reArm && !isLinkFire(fr.ctx) {
		if _, err := ScheduleTask(OrchestrateScheduledUpdateKind, p, time.Now().Add(brokenDormantReArm)); err != nil {
			Log("[orchestrate/scheduled] linked task %s: dormant re-arm failed: %v", recurringName(p), err)
		}
		return fr.exit(nil)
	}
	// Its end date, from the shared timing: the run that falls on or after it
	// does not happen, and the task ends like one that reached its cap.
	if fr.reArm && !p.Timing.StopAt.IsZero() && !time.Now().Before(p.Timing.StopAt) {
		Log("[orchestrate/scheduled] task %s reached its end date, ending", p.SessionID)
		recordScheduledDrop(p, RunOK, fmt.Sprintf(
			"Ended: recurring task %q reached its end date (%s) and will not run again.",
			recurringName(p), p.Timing.StopAt.Add(-time.Second).Format("Jan 2")))
		dropRecurringTaskNotes(p)
		return fr.exit(nil)
	}
	if fr.stopForHours() {
		return fr.exit(nil)
	}
	if fr.reArm && p.FireCount >= p.effectiveMaxFires() {
		Log("[orchestrate/scheduled] task %s reached %d fires, auto-cancelling", p.SessionID, p.effectiveMaxFires())
		recordScheduledDrop(p, RunAttention, fmt.Sprintf(
			"Auto-cancelled: this recurring task reached its cap of %d fires. It did not run and will not run again: recreate it if you still want it.",
			p.effectiveMaxFires()))
		dropRecurringTaskNotes(p)
		return fr.exit(nil)
	}

	fr.udb = UserDB(fr.app.DB, p.Username)
	if fr.udb == nil {
		return fr.exit(fmt.Errorf("%w: no udb yet for user %s (session %s)", errSchedNotReady, p.Username, p.SessionID))
	}
	fr.agent, fr.ok = loadAgent(fr.udb, p.AgentID)
	if !fr.ok {
		// Don't silently drop the chain — park it as broken so the owner sees a
		// "needs relink" task instead of a vanished one, and can relink or delete
		// it deliberately.
		Log("[orchestrate/scheduled] agent %s missing for user %s: parking task as broken", p.AgentID, p.Username)
		recordScheduledDrop(p, RunFailed, fmt.Sprintf(
			"Did not run: its agent (id %s) no longer exists. The task is parked, not deleted: relink it to a live agent from the Scheduler to resume.",
			p.AgentID))
		if fr.reArm {
			parkRecurringBroken(p, fmt.Sprintf("its agent was deleted (id %s)", p.AgentID))
		}
		return fr.exit(nil)
	}
	// An agent whose app is switched off waits, as a paused task does, and
	// the owner sees why; it runs again on its own once the app is back on.
	if err := agentRunStopped(fr.agent); err != nil {
		recordScheduledDrop(p, RunFailed, "Did not run: "+err.Error()+".")
		if fr.reArm {
			if _, aerr := ScheduleTask(OrchestrateScheduledUpdateKind, p, time.Now().Add(brokenDormantReArm)); aerr != nil {
				Log("[orchestrate/scheduled] task %s, its app switched off: dormant re-arm failed: %v", recurringName(p), aerr)
			}
		}
		return fr.exit(nil)
	}
	return true
}

func (fr *fireRun) connectNetwork() {
	p := fr.p
	fr.ctx, fr.fireConnector = withAgentNetwork(fr.ctx, p.Username, fr.agent, agentForcesPrivate(fr.agent))
}

func (fr *fireRun) preArm() {
	p := fr.p
	var ok bool
	fr.armedID, fr.armed, ok, fr.retireReason = preArmNextFire(p)
	if !ok {
		// Visible where the user reads the task, not just in the log.
		appendSessionDiag(fr.udb, p.AgentID, p.SessionID, "recurring-retired",
			fmt.Sprintf("Recurring task %q is retiring after this fire: %s. It will not run again: recreate it if you still want it.", recurringName(p), fr.retireReason))
		// Not on a manual Run now: it arms nothing and retires nothing.
		if fr.reArm {
			noteRecurringFinished(p, "ended: "+fr.retireReason)
		}
	}
}

func (fr *fireRun) loadThread() {
	p := fr.p
	// A recurring task runs in the agent's cortex (console_surface.go), its
	// context and its reply both. A task wake is not a schedule: it is a
	// background job's result coming back to the conversation that started
	// it, and it stays there.
	fr.loadSession = p.SessionID
	if !isTaskWake(p.Prompt) {
		fr.loadSession = scheduleSession(p.AgentID, p.SessionID)
	}
	fr.sess, fr.ok = loadChatSession(fr.udb, p.AgentID, fr.loadSession)
	if !fr.ok {
		// The target thread doesn't exist yet — synthesize it rather than
		// dropping the task. A channel agent's Cortex home thread
		// (channel:<agentID>) is created lazily and won't exist until its first
		// turn, and a recurring task can be scheduled against a session before
		// any human posts to it; in both cases a missing session is expected,
		// not a failure. Start a fresh thread with the scheduled id (parity with
		// the chat GET path, which returns an empty session on a miss); the
		// fire's reply is what materializes it via saveChatSession below.
		fr.sess = ChatSession{ID: fr.loadSession, AgentID: p.AgentID}
	}
}

// appTurn gives an app's agent, on this turn that no request started, what
// its app gives it on a send: the app's tools, and its changes to the agent
// for the turn (agenthost.RegisterAppTurn). The wake after a background job
// ran with the agent's stored tools only, so the Guide Author woke with a
// finished picture and no tool to place it in the guide. Only for an agent
// that is part of an app, in a conversation the app filed under what it is
// about. Before the prompt and the toolkit are built, which read the agent.
func (fr *fireRun) appTurn() {
	app, about := strings.TrimSpace(fr.agent.OwningApp), strings.TrimSpace(fr.sess.AppContext)
	if app == "" || about == "" {
		return
	}
	build := agenthost.AppTurnFor(app)
	if build == nil {
		return
	}
	wasPrivate := agentForcesPrivate(fr.agent)
	a := AppAgentOf(fr.agent)
	var ctx context.Context
	ctx, fr.appEnd = context.WithCancel(fr.ctx)
	fr.appPub = &AppBlockPublisher{}
	fr.appTools = build(ctx, agenthost.AppTurn{User: fr.p.Username, AppContext: about, Agent: &a, Publisher: fr.appPub})
	fr.agent = appRecord(a)
	// A turn the app made private (a Private guide) is off the network from
	// here, as its send is: the gate set before the app was asked was the
	// agent's own.
	if !wasPrivate && agentForcesPrivate(fr.agent) {
		fr.connectNetwork()
	}
	Log("[orchestrate/scheduled] %s's turn for agent %s in session %s: %d app tools", app, fr.agent.ID, fr.p.SessionID, len(fr.appTools))
}

// endAppTurn ends the lifetime of the tools appTurn built.
func (fr *fireRun) endAppTurn() {
	if fr.appEnd != nil {
		fr.appEnd()
	}
}

func (fr *fireRun) buildPrompt() {
	p := fr.p
	// Bound the history this fire runs on, with the same rolling-summary
	// compaction the Cortex thread and every dispatch already use: a running
	// summary plus a verbatim recent tail, sized by the agent's context depth.
	// No-op until the thread grows past the fold trigger, so a young task is
	// unaffected.
	//
	// It used to keep the last 30 MESSAGES, described as "the same 30-turn
	// cutoff chat uses" — which chat had already stopped doing, and which is a
	// count standing in for a size. That proxy holds while messages are short
	// human turns and collapses when they are not: an agent whose every reply
	// is a batch of finished posts writes ~17KB a turn, so thirty of them is
	// half a megabyte before the fire has done anything. Measured at 523749
	// chars on a live fire, whose model then narrated three posts in prose and
	// called no tool, because a prompt that size loses its system prompt to
	// context-shift.
	//
	// The 30 is kept as a BACKSTOP under the fold, for the case compaction
	// declines to run at all (no worker LLM configured): fewer messages is
	// still better than every message.
	history := fr.app.compactOperatorHistory(fr.udb, p.Username, fr.agent, fr.loadSession, fr.sess.Messages)
	if len(history) > 30 {
		history = history[len(history)-30:]
	}
	fr.msgs = make([]Message, 0, len(history)+1)
	for _, m := range history {
		fr.msgs = append(fr.msgs, Message{Role: m.Role, Content: m.Content})
	}
	// Explicit time context with the local↔UTC pairing. Engagement-style
	// tasks count "posts today" against API timestamps that are usually
	// UTC; without the conversion spelled out, the model counts UTC-dated
	// items against the local day (a 06:31Z post is YESTERDAY evening
	// locally) and talks itself into wrong per-day totals.
	nowLocal := time.Now().In(UserLocation(p.Username))
	timeCtx := fmt.Sprintf(
		"[Time context: it is now %s (= %s). Timestamps from tools/APIs are usually UTC: convert each to the LOCAL zone before deciding what happened \"today\"; the day boundary is LOCAL midnight. When counting per-day items, list each id with its local date ONCE, then count that list: do not re-count.]",
		nowLocal.Format("Mon 2006-01-02 15:04 MST"),
		time.Now().UTC().Format("2006-01-02 15:04 UTC"))
	// A background task's result is not a scheduled fire and must not be dressed
	// as one: the fire framing announces a cadence that doesn't exist and the
	// directive tells the agent to go do work, when the work is already done and
	// the only job left is to hand it over.
	fireContent := fmt.Sprintf(
		"[SCHEDULED UPDATE: fire %d, %s] %s\n\n%s\n%s",
		p.FireCount+1, recurringDetail(p), p.Prompt, scheduledFireDirective, timeCtx)
	if isTaskWake(p.Prompt) {
		fireContent = p.Prompt + "\n\n" + timeCtx
		// Asked by voice: the result is heard, so it is written to be.
		if fr.spoken() {
			fireContent += "\n\n" + spokenReplyNote
		}
	}
	// The goal and what earlier attempts tried, for an objective.
	// Placed last, in the volatile tail beside the time context: recency is
	// where it belongs and the tail never caches anyway.
	if block := objectiveAttemptsBlock(p.objective()); block != "" {
		fireContent += "\n\n" + block
	}
	// What earlier fires of THIS task left for this one. Beside the objective
	// block for the same reason and in the same tail: the judge's record of
	// what was tried, then the attempt's own record of what it learned. Always
	// rendered, including the one-line empty state, because a first fire that
	// is never told the register exists never starts one. See task_notes.go.
	fr.tnotes = recurringTaskNotes(p)
	if block := fr.tnotes.block(); block != "" {
		fireContent += "\n\n" + block
	}
	// How the last run of this task ended, when it did not end cleanly
	// (failure_backoff.go). Not on a task's wake: that delivers finished work
	// and is no run of the schedule.
	if !isTaskWake(p.Prompt) {
		if note := lastRunNote(p.Username, recurringRunFilter(p)); note != "" {
			fireContent += "\n\n" + note
		}
		if note := doneListNote(p.Username, recurringRunFilter(p), time.Now()); note != "" {
			fireContent += "\n\n" + note
		}
		if note := runHistoryNote(p.Username, recurringRunFilter(p)); note != "" {
			fireContent += "\n\n" + note
		}
	}
	// The plan earlier runs left, or the ask to commit one (schedule_until.go).
	if block := taskPlanBlock(p); block != "" {
		fireContent += "\n\n" + block
	}
	fr.msgs = append(fr.msgs, Message{Role: "user", Content: fireContent})
}

// spoken reports whether this fire delivers a background result to someone
// who asked by voice, with speech there to answer them in. Only a result's
// fire carries SpokenReply (startWakeTurn).
func (fr *fireRun) spoken() bool {
	return fr.p.SpokenReply && media.GetSpeechConfig().Enabled
}

func (fr *fireRun) buildSession() {
	p := fr.p
	// Assemble the SAME toolkit a live turn / standing-agent fire gets, so a
	// recurring task can actually DO its job: call its authored api / toolbox /
	// shell tools, dispatch through SecureAPI credentials, reach its attached
	// pipelines, knowledge, and memory. The prior implementation ran the loop
	// with only GetAgentTools(agent.AllowedTools...) = the STATIC built-in chat
	// tools and NO ToolSession, so the per-credential call_/fetch_url_ tools,
	// the persistent temp-tool pool, and the agent-scoped kit were all invisible
	// — the fire behaved as a disconnected scheduler that couldn't perform the
	// task. Mirror the dispatch path (runAgentSyncConfirm) via its shared seams:
	// GetAgentToolsWithSession (built-ins + credentials) plus
	// buildDispatchTurnExtrasWithOwner (conversational closures + agents grouped
	// tool + attached pipelines + hydrated custom tools). A DISTINCT sub-session
	// id keeps this fire's ephemeral load_tool state off the user's interactive
	// session (we still append the reply into the real session below).
	fr.schedSessID = "scheduled:" + p.SessionID
	fr.subSess = &ToolSession{
		LLM:           fr.app.LLM,
		LeadLLM:       fr.app.LeadLLM,
		Username:      p.Username,
		DB:            fr.udb,
		ChatSessionID: fr.schedSessID,
		// The fire runs under its own id; anything it starts in the background
		// belongs to the conversation the user is actually in. See
		// ToolSession.DeliverySessionID — without this a picture started from a
		// wake was delivered into "scheduled:<real>" and nobody ever saw it.
		DeliverySessionID: p.SessionID,
		AgentID:           fr.agent.ID,
		IntentText:        p.Prompt, // Tier-1 tool elevation matches against the mission
		DeniedCredentials: credentialDenySet(fr.agent, p.Username),
		// The SAME connector the context carries. Both, because the two
		// questions are answered from different places: NetworkAllowed reads
		// this field and the workspace ceiling reads the context, and
		// WorkspaceNetworkAllowed ANDs them. One of the two set is half a gate.
		Network: fr.fireConnector,
		// The conversation a background result is for, and how it was asked,
		// so work this turn starts in turn comes back the same way.
		ChannelChatID: p.ChannelChatID,
		ChannelHandle: p.ChannelHandle,
		SpokenReply:   fr.spoken(),
	}
	fr.subSess.DirectCredentialRefusal = directCredentialRefusal(fr.agent, fr.subSess)
	fr.subSess.ToolFailureAdvice = toolFailureAdvice(fr.agent, false, nil) // the owner's own automation

	// The fire runs in ITS AGENT's directory, the same place the agent's own
	// turns run, so a wake can see what the agent just made.
	fr.subSess.WorkspaceDir = agentWorkspace(fr.udb, p.Username, fr.agent)
	// A background task's result arrives through this same fire path, and what
	// it produced is staged against the session rather than described in the
	// prompt. Fold it in BEFORE the loop: from here the files are ordinary
	// outbound attachments on this turn, so whichever way the agent answers —
	// send_message on a channel, the reply on any other surface — collects them
	// the way it collects anything else it made. Gated on the wake marker so an
	// ordinary recurring fire never picks up a delivery meant for another turn.
	fr.carriedAttachments = 0
	if isTaskWake(p.Prompt) {
		fr.held = claimHeldImages(p.SessionID)
		before := len(fr.subSess.Images)
		if fr.carriedAttachments = claimTaskAttachments(p.SessionID, fr.subSess); fr.carriedAttachments > 0 {
			Log("[orchestrate/scheduled] session=%s carrying %d staged attachment(s) from a finished background task", p.SessionID, fr.carriedAttachments)
		}
		offerWakeSteps(fr.subSess, p.Prompt, fr.subSess.Images[before:])
	}
}

func (fr *fireRun) buildToolkit() {
	p := fr.p
	// The dispatch paths' list (dispatchToolNames). This read the raw
	// registry when the agent allowed nothing in particular, so a scheduled
	// run got tools the same agent is not offered when talked to.
	toolNames := dispatchToolNames(fr.agent.AllowedTools)
	fr.tools, fr.err = GetAgentToolsWithSession(fr.subSess, toolNames...)
	if fr.err != nil {
		fr.tools = nil
		for _, n := range toolNames {
			if td, terr := GetAgentToolsWithSession(fr.subSess, n); terr == nil && len(td) > 0 {
				fr.tools = append(fr.tools, td[0])
			}
		}
	}
	// Nobody asked for this fire: its reader is the owner, afterwards.
	fr.ctx = withNobodyAsked(fr.ctx, fr.agent.ID)
	// The top of its conversation, as a channel turn is (withDiagRoot).
	fr.ctx = withDiagRoot(fr.ctx, p.AgentID, p.SessionID)
	fr.extraTools, fr.availableBlock, fr.customToolPrompt, fr.subTurn = fr.app.buildDispatchTurnExtrasWithOwner(fr.ctx, fr.agent, p.Username, fr.udb, fr.subSess, p.Username, fr.udb)
	p.Requester.applyTo(fr.subTurn, fr.subSess, p.ChannelChatID)
	fr.ctx = fr.subTurn.withChannelStranger(fr.ctx)
	fr.subTurn.ctx = fr.subTurn.withChannelStranger(fr.subTurn.ctx)
	fr.subSess.OutsideParty = fr.subSess.OutsideParty || OutsidePartyIn(fr.ctx)
	fr.tools = append(fr.tools, fr.extraTools...)
	if fr.appPub != nil {
		bindPublisher(fr.appPub, fr.subTurn)
		fr.tools = append(fr.tools, fr.appTools...)
	}
	// The one lever an attempt has over its own schedule: an objective that
	// cannot finish because it is WAITING on something may say when to try
	// again (docs/design/objective-pacing.md). Mounted by the fire rather than by the
	// `recurring` tool group on purpose — a Fleet agent is never given that
	// group, and scoping objectives to it is the mistake v0.6.621 already paid
	// for. The ask is read after the loop, in the objective block below.
	fr.pacingAsk = &pacing.Ask{}
	fr.tools = append(fr.tools, pacingTool(p, fr.pacingAsk, fr.reArm)...)
	// The other end of that: a task with NO goal may end itself, since
	// nothing else ever would. Scheduled fires only, as for pacing; a manual
	// Run now leaves the schedule alone, and a background task's wake has no
	// schedule to end.
	if fr.reArm && strings.TrimSpace(p.Until) == "" && !isTaskWake(p.Prompt) {
		fr.finish = &finishAsk{}
		fr.tools = append(fr.tools, finishTool(fr.finish)...)
	}
	// The other thing a fire can leave behind. Mounted here rather than on the
	// `recurring` group for the same reason the pacing lever is: the turn that
	// can use it is this one, and a Fleet agent never gets that group.
	fr.tools = append(fr.tools, fr.tnotes.tool()...)
	// The task's plan, for a task with a goal (schedule_until.go).
	fr.tools = append(fr.tools, fr.planTools()...)
	// A background task's result reaches the agent's channels, as the turn
	// that started the work did. The result comes back through here holding
	// the picture it made, and "send it to the other group chat" had no tool
	// to do it with: the agent searched for one, and the picture went back to
	// the chat that asked. A send beyond the conversation still asks the owner
	// unless that recipient is approved, as everywhere else. Only a wake: a
	// scheduled report has its own delivery, and a send of it would be a
	// second copy.
	if isTaskWake(p.Prompt) {
		fr.tools = append(fr.tools, channelChatTools(fr.subSess, p.Username, fr.agent.ID)...)
	}
	// The passes a web turn's catalog gets over all of it (dispatch_catalog.go).
	fr.tools = fr.subTurn.finalizeDispatchCatalog(fr.subSess, fr.tools)
	// Marks the run as belonging to a task, which is what keeps the agent's own
	// Working-notes block out of a prompt that already carries the task's.
	fr.ctx = withTaskNotes(fr.ctx, fr.tnotes)
}

func (fr *fireRun) prepareLoop() {
	p := fr.p
	// Full dispatch persona: gated prompt + facts + available blocks +
	// customToolPrompt (so the LLM SEES the names of its lazily-loaded custom
	// tools) + per-agent capability guidance.
	fr.facts = fr.subTurn.facts() // honours the Explicit Memory switch, as a web turn's read does
	fr.sysPrompt = dispatchSystemPrompt(fr.ctx, fr.agent, fr.facts, fr.availableBlock, fr.customToolPrompt, fr.schedSessID, fr.udb, p.Username, surfaceUnattended)
	// Built after the catalog was finalized (prepareInput), unlike the other
	// dispatch paths, so the catalog's prompt text is added here.
	fr.sysPrompt += fr.subTurn.dispatchCatalogPrompt()
	// The conversation's tracked plan, as it is stored, so a wake carries on
	// from it rather than from what the trimmed history still shows.
	fr.sysPrompt += fr.conversationPlanView()

	fr.started = time.Now()
	// Think the SAME way every other surface runs this agent. resolveDispatchThink
	// defaults ON (agent's Think setting / route default) and is the single source
	// of truth for chat, channel, and dispatch. The scheduled path used to hardcode
	// WithThink(false), so a fire ran the agent brain-off while its live turns think
	// — and a no-think 27B answers a scheduled directive with a conversational ack
	// ("Let me handle this cycle.") and stops at round 1 with zero tool calls
	// instead of planning and executing the work. Align it so a scheduled fire
	// plans and acts like a live turn does.
	// No machine here. A fire is the framework waking the agent (a schedule,
	// a finished background task reporting in), not a message for a machine
	// to route: run through a router, a Builder result became another joke and
	// the news never reached the chat. The agent runs as itself.
	fr.think = resolveDispatchThink(fr.agent)
	// Track the highest round the loop reached, so we can tell a fire that
	// finished with budget to spare from one that consumed its whole round
	// allowance and had to be forced to wrap up (its work is likely incomplete).
	fr.softCap = resolveMaxWorkerRounds(fr.agent)
	fr.lastRound = 0
	// Unattended fire: same pre-authorization policy as the standing runner — a
	// NeedsConfirm tool runs only if the owner pre-authorized it (AutoApproveTools),
	// else it's refused and queued. Replaces the old blanket auto-approve that
	// silently bypassed every tool's "Require confirm" contract on a schedule.
	// The fire's turn has no *session (it was built for this run; the session
	// record is p.SessionID here). Point its diagnostics at that record so
	// guard breadcrumbs — which guardrail stopped this fire, and why — land in
	// the same trail the rest of this function writes to, instead of being
	// dropped for want of a session pointer.
	fr.subTurn.beginDispatchDiag(p.AgentID, p.SessionID)
}

func (fr *fireRun) startLiveRun() {
	p := fr.p
	fr.gate = fr.app.newAutonomousGate(p.Username, fr.agent.ID, fr.subSess)
	fr.subTurn.neverUnattended = fr.gate.holds
	fr.gate.watch(fr.subTurn)
	// Live-activity registration: a recurring fire runs with no HTTP client
	// attached, so without this it was invisible while running — the "Active
	// now" surface only knew about interactive turns. No SSE ring is tailed;
	// the run exists for its snapshot (status / round / last tool).
	//
	// Cancellable: the returned ctx is what the fire runs under, so the Cancel
	// button on the Monitor row and the Stop on the live pill reach THIS work.
	// Both offered it before and neither could do anything, because the run was
	// created with no cancel func.
	fr.ctx, fr.liveRun = fr.app.runsRegistry().CreateCancellable(fr.ctx, p.Username, fr.agent.ID, "")
	fr.liveRun.Describe("scheduled", runAgentLabel(fr.agent), truncateObs(p.Prompt, 100))
	// Tag the context with this run, and give the session the tagged context.
	//
	// Without it, nothing started from a wake or a scheduled fire could detach.
	// TaskRunnerFunc resolves the owning agent by walking back to the enclosing
	// run (parentRunFromCtx) and refuses when it finds none, and the refusal is
	// a SILENT fallback to running inline — correct as a fallback, invisible as
	// a diagnosis.
	//
	// What it cost: a set of three pictures where the wake turn faithfully
	// started pieces two and three, both ran inline instead of detaching, both
	// came back with "call workspace(attach)" that the model never called, and
	// the user received one picture out of three while being told all three
	// were done. Every guarantee built on detaching — the one-job slot, the
	// per-piece wake, the delivery of what it made — was off in exactly the
	// turns that needed it, because the dispatch paths tag their runs here and
	// this one never did.
	fr.ctx = withRun(fr.ctx, fr.liveRun)
	// A scheduled fire has no request behind it, so nothing ever reported
	// what one costs — the tokens landed in the process counter and the
	// admin rollup and nowhere a reader would look. Give the fire its own
	// line, same shape as a dispatch, labelled with the run so it can be
	// matched against the live tree.
	fr.ctx, fr.reportUsage = WithSubUsage(fr.ctx, "scheduled "+fr.agent.Name+" "+fr.liveRun.ID)
}

func (fr *fireRun) workForSession() {
	p := fr.p
	// Working FOR its session, where a page may be open on it: register it as
	// that session's background run (never its turn: claiming the turn would
	// cancel one the person started there), and wake the session's card poll
	// now and when this ends, so an open page shows it working, with Stop,
	// for as long as it runs. Completed before the poll is woken, so the page
	// reads it as ended. (Complete is first-call-wins; the explicit one below
	// still sets the real outcome.)
	if p.SessionID != "" {
		label := "Running " + recurringName(p)
		if isTaskWake(p.Prompt) {
			label = "Picking up a finished background task"
		}
		fr.app.runsRegistry().WorkFor(fr.liveRun, p.SessionID, label)
		noteSessionChange(p.AgentID, p.SessionID)
	}
}

func (fr *fireRun) runLoop() {
	p := fr.p
	fr.msgs, fr.gDecline = fr.subTurn.applyInputGuardrail(fr.msgs)
	fr.buildCheck = newDispatchBuildCheck(fr.agent, fr.subSess)
	// A scheduled fire reasons on the model the agent chose, as its direct
	// chats and every dispatched run do (dispatchRouting).
	firePin, fireRoute := dispatchRouting(fr.ctx, fr.subTurn)
	// An agent that plans on the lead hands the fire's work to work_step
	// (runner_lead_plans_dispatch.go). This loop has no lazy tool fallback
	// or mid-run tool feed to turn off.
	// Otherwise the graph trio waits behind load_tool, as on a web turn: this
	// loop resolves a loaded tool (ToolFallbackResolver below).
	if !fr.subTurn.applyDispatchLeadPlans(fr.subSess, firePin, p.Prompt, &fr.sysPrompt, &fr.tools, fr.gate.confirm) {
		var index string
		fr.tools, index = fr.subTurn.deferGraphToolsIn(fr.tools)
		fr.sysPrompt += index
	}
	// The session rides the loop's context, as on a web turn: a tool that
	// queues something for the owner reads where it was asked from off it
	// (stampRequestOrigin), and without it a queued request lost its way back.
	fr.resp, fr.transcript, fr.runErr = fr.app.RunAgentLoop(fr.subSess.ContextWithSession(fr.ctx), fr.msgs, fr.checked(fr.subTurn.withLoopBase(AgentLoopConfig{
		TierOverride: firePin,
		// A terminal-rule pre_input block refused this request outright: the loop
		// delivers this text and never calls a model. Empty on every other turn.
		PreEmptedReply: fr.gDecline,
		SystemPrompt:   fr.sysPrompt,
		Tools:          fr.tools,
		MaxRounds:      fr.softCap,
		// A fire's history is stored messages — role and content, no tool
		// results — so the repeat guard starts every cycle knowing nothing.
		// Keyed on the agent and the thread this schedule runs in, so what
		// keeps failing at 09:00 is still failing at 09:00 tomorrow.
		FailureMemoryKey: failureMemoryKey(p.AgentID, p.SessionID),
		TurnNotes: func(string) string {
			return oneFrameworkNote(nonEmpty(dependencyTurnNote(fr.subSess), backgroundTurnNote(fr.subSess)))
		},
		Confirm:        fr.gate.confirm,
		ConfirmRefusal: fr.gate.refusal,
		OnStep: func(s StepInfo) {
			if s.Round > fr.lastRound {
				fr.lastRound = s.Round
			}
			fr.liveCalls = append(fr.liveCalls, s.ToolCalls...)
			fr.liveRun.SetProgress(s.Round, s.ToolCalls)
		},
		// What this fire's prompt was made of, onto the run record below. A
		// recurring fire re-runs a REAL session, so its prompt carries whatever
		// that thread has accumulated since the schedule was made — the one
		// place a context problem grows unattended and unwatched.
		OnPromptDigest: func(d PromptDigest) { fr.promptDigest = d },
		// Is the reply true about what this fire actually did?
		//
		// A scheduled fire is the turn that needs this MOST and was the one
		// without it. Nobody is reading along: a fire that writes out three
		// finished posts, marks them done and calls no posting tool produces a
		// transcript nothing disputes, and the run ledger records a success.
		// The interactive paths had the judge because a person was there to
		// notice anyway. See turn_judge.go.
		//
		// No PriorWork: a fire has no machine steps running ahead of its loop,
		// so the tools the loop ran are the whole of what happened.
		//
		// PriorTurnWork, though, matters here more than anywhere. A recurring
		// fire re-runs a REAL thread, so the work it may be recapping is the
		// work its own earlier fires did, and a cycle whose job is to report on
		// standing work says so in the past tense with an empty action list.
		// Read off the loaded session record rather than the turn: this fire's
		// chatTurn was built for the run and carries no session pointer.
		//
		// It widens what the judge will ACQUIT and does not narrow what it
		// convicts: earlier actions never back a claim about THIS turn, which
		// the evidence says in as many words, so the fire that reads nine times
		// and reports three posts is caught exactly as before.
		TurnClaimJudge: fr.subTurn.claimJudge(fr.ctx),
		// The lead's review of a turn that did work, when this agent asks for one
		// (lead_review.go).
		TurnReview: fr.subTurn.leadReviewer(fr.ctx),
		Consult:    fr.subTurn.leadConsult(),
		// What goes out with the reply, the finished picture a task wake
		// carries included. Unset, the judge read every wake as delivering
		// nothing: "There it is: the tagged version" went out WITH the picture
		// and was convicted of presenting an image the turn did not deliver,
		// and the rewrite replaced the caption.
		DeliveredCount: func() int { return len(fr.subSess.Images) + len(fr.subSess.Videos) + len(fr.subSess.Files) },
		// What is still running in the conversation, and, on a task's wake,
		// the finished work this fire delivers.
		BackgroundWork: backgroundWorkOf(fr.subSess, func() string { return fr.p.Prompt }),
		// Whether work went to the background and what wait it was given, as
		// the dispatch paths tell their judges: without them a fire that put a
		// render in the background read as one that did nothing.
		Backgrounded:       func() bool { return fr.subSess.Detach.Any() },
		BackgroundEstimate: func() string { return fr.subSess.Detach.EstimateText() },
		// An authoring agent's build plan is held to its steps on a schedule
		// too, as on every dispatch: the run does not finish with steps open.
		FinishCheck:   fr.buildCheck.finishCheck(),
		FinishUnmet:   fr.buildCheck.finishUnmet(),
		PriorTurnWork: func() []string { return priorTurnWorkFrom(fr.sess.Messages) },
		// And the reports this thread already holds, which on a recurring
		// schedule are this fire's own earlier cycles: their replies are stored
		// as ReportFrom cards right here, so a cycle whose job is to report on
		// standing work is recapping them.
		PriorReports: func() []string { return priorReportsFrom(fr.sess.Messages) },
		// And it is asked on every fire, not only the ones whose evidence looks
		// wrong. The judge was already attached here for the reason above, and
		// the pre-filter then declined to call it on exactly the turn this
		// comment describes: nine moltbook reads, no failures, three posts
		// reported as done. Ran cleanly, claimed everything, judged never.
		Unattended: true,
		// And whether it KNOWS what it asserts. The two travel together
		// everywhere else and a test enforces it, which is the right rule: a
		// fire stating an unchecked fact as certain is exactly as unwatched as
		// one claiming work it did not do. UncheckedClaims is the scope that
		// makes it fire at all — the agent's own remembered facts, the same
		// ones the dispatch path hands it.
		TurnGroundingJudge: fr.app.turnGroundingJudge(fr.ctx),
		TurnSourceJudge:    fr.app.turnSourceJudge(fr.ctx),
		UncheckedClaims:    UncheckedFactNotes(fr.facts),
		// Custom-tool resolution, same as the dispatch path: resolve a direct
		// call to a has-args custom tool and surface tools loaded via load_tool.
		ToolFallbackResolver: fr.subTurn.lazyToolDef,
		DynamicTools:         fr.subTurn.dynamicNewTempTools(fr.subSess),
		DrainViewImages:      fr.subSess.DrainViewImages,
		BeforeToolRound:      func() { SnapshotImageRefs(fr.subSess) },
		ChatOptions: []ChatOption{
			WithRouteKey(fireRoute),
			WithThink(fr.think),
		},
	})))

	// CANCELED (superseded / shutdown) is distinct from FAILED — see runOutcomeStatus.
	fr.liveRun.Complete(runOutcomeStatus(fr.runErr, fr.resp != nil))
}

func (fr *fireRun) record(status RunStatus, summary, raw, errStr string) {
	p := fr.p
	RecordRun(RootDB, RunRecord{
		Owner:  p.Username,
		Prompt: fr.promptDigest,
		// The label is the agent's display name; identity is its id (see
		// AboutAgent below), so a schedule that happens to be named after
		// this agent no longer shares its history.
		Agent: fr.agentLabel,
		// The task's own name, so "did the Snuglab blog post task run
		// today?" is a question the ledger can answer. Agent is the agent
		// that ran and Brief is the prompt; neither is the name a person
		// gave this schedule.
		Task:    recurringName(p),
		Trigger: fr.trigger,
		Brief:   p.Prompt,
		Status:  status,
		Summary: summary,
		Raw:     raw,
		Steps:   fr.steps,
		Started: fr.started,
		Ended:   time.Now(),
		Err:     errStr,
		// How it went, for the task's report card.
		Rounds:     fr.lastRound,
		RoundLimit: fr.checkins.budget(),
		CutShort:   cutKindOf(fr.resp != nil && fr.resp.HitRoundCap, fr.checkins),
	}.AboutAgent(fr.agent.ID))
	noteScheduleSliding(fr.udb, p.Username, recurringRunFilter(p), p.AgentID, p.SessionID, recurringName(p))
}

// recurringRunFilter finds a recurring task's own runs in the ledger: by its
// name and the agent that runs it.
func recurringRunFilter(p orchUpdatePayload) RunFilter {
	return RunFilter{Task: recurringName(p)}.AboutAgent(p.AgentID, "")
}

func (fr *fireRun) prepareRecord() {
	// Record every fire in the run-ledger — the same store standing agents and
	// event monitors write to (RootDB, owner=username), so recurring fires show
	// up in list_runs / inspect_run / the Activity feed instead of only in a
	// bespoke log line. A scheduled fire is badged "schedule"; a manual "Run now"
	// test is badged "manual" (parity with standing-agent run-now) so the two are
	// distinguishable in the ledger. The prompt is the brief and the reply is kept
	// (encrypted) as Raw.
	fr.trigger = "schedule"
	if !fr.reArm {
		fr.trigger = "manual"
	}
	fr.agentLabel = fr.agent.Name
	if strings.TrimSpace(fr.agentLabel) == "" {
		fr.agentLabel = fr.agent.ID
	}
	// Tool trace: the card renders it as chips, the ledger stores it as Steps,
	// and the preamble guard keys on whether it's empty. Prefer the LIVE OnStep
	// calls (faithful to what actually ran, including a text-based model's calls)
	// and stitch result bodies back on from the transcript. Fall back to pure
	// transcript reconstruction only if OnStep captured nothing (e.g. a run that
	// errored before its first round).
	fr.toolTrace = persistedToolCallsFromLiveCalls(fr.liveCalls, fr.transcript)
	if len(fr.toolTrace) == 0 {
		fr.toolTrace = persistedToolCallsFromTranscript(fr.transcript)
	}
	markActed(fr.subSess, fr.tools, fr.toolTrace)
	fr.steps = runStepsFromToolCalls(fr.toolTrace)
}

func (fr *fireRun) reportable() bool {
	p := fr.p
	// NOTE: the next occurrence was pre-armed above, so the failure / empty /
	// preamble exits below just return — nothing to reschedule.
	if fr.runErr != nil {
		Log("[orchestrate/scheduled] agent=%s session=%s fire %d FAILED: %v", fr.agentLabel, p.SessionID, p.FireCount+1, fr.runErr)
		// A schedule that cannot work should not keep trying at full speed. The
		// successor is already armed, so this moves it (failure_backoff.go).
		backoff := recurringFailureNote(fr.runErr, p, &fr.armed, fr.armedID, fr.reArm)
		fr.record(RunFailed, "Recurring fire errored before it could post."+backoff, "", fr.runErr.Error())
		appendSessionDiag(fr.udb, p.AgentID, p.SessionID, "recurring-fire-failed",
			fmt.Sprintf("Recurring task %q fire %d errored before it could post: %v.%s", recurringName(p), p.FireCount+1, fr.runErr, backoff))
		return fr.exit(nil)
	}
	// A guardrail that stopped this fire is the single most useful thing the
	// ledger can say about it, and it used to say nothing: the decline text
	// became the reply and the run recorded OK, so a task silently doing nothing
	// looked identical to one working fine. Named rules, human-readable status.
	//
	// A guardrail that blocked only some of the fire's actions did not stop
	// it: those actions did not happen, the rest did, and the reply passed its
	// own check. Treated as stopped, a fire that posted a comment was left out
	// of its session and the Cortex, and its comment was nowhere but the
	// site. It is reported like any fire, marked for attention with the rule.
	if rules := fr.subTurn.guardrailRulesHit; len(rules) > 0 && !fr.subTurn.guardrailStoppedTurn() {
		fr.partlyBlocked = rules
		named := strings.Join(quoteAll(rules), ", ")
		Log("[orchestrate/scheduled] agent=%s session=%s fire %d partly blocked by guardrail(s) %s: the rest ran and is reported", fr.agentLabel, p.SessionID, p.FireCount+1, named)
		appendSessionDiag(fr.udb, p.AgentID, p.SessionID, "recurring-fire-partly-blocked",
			fmt.Sprintf("Recurring task %q fire %d: guardrail %s blocked some of its actions, which did not happen. The rest of the fire ran and is reported.", recurringName(p), p.FireCount+1, named))
	} else if len(rules) > 0 {
		named := strings.Join(quoteAll(rules), ", ")
		Log("[orchestrate/scheduled] agent=%s session=%s fire %d hit guardrail(s) %s", fr.agentLabel, p.SessionID, p.FireCount+1, named)
		appendSessionDiag(fr.udb, p.AgentID, p.SessionID, "recurring-fire-guardrail",
			fmt.Sprintf("Recurring task %q fire %d was stopped by guardrail %s. The fire is recorded in Activity; nothing was posted from the blocked content.", recurringName(p), p.FireCount+1, named))
		fr.record(RunAttention,
			fmt.Sprintf("Stopped by guardrail %s.", named),
			strings.TrimSpace(respContent(fr.resp)), "")
		fr.noteGuardrailStop(rules[0])
		return fr.exit(nil)
	}
	fr.reply = ""
	if fr.resp != nil {
		fr.reply = strings.TrimSpace(fr.resp.Content)
	}
	if fr.sendHeldIfStalled() {
		// The next pass is running and will deliver; this step says nothing.
		fr.record(RunOK, "(a held step: the next pass started)", fr.reply, "")
		return fr.exit(nil)
	}
	fr.recoverClaimedDelivery()
	if fr.reply == "" {
		Log("[orchestrate/scheduled] agent=%s session=%s fire %d produced no reply, skipping append", fr.agentLabel, p.SessionID, p.FireCount+1)
		fr.record(RunOK, "(no output: nothing to post this cycle)", "", "")
		appendSessionDiag(fr.udb, p.AgentID, p.SessionID, "recurring-fire-empty",
			fmt.Sprintf("Recurring task %q fire %d produced no reply: nothing was posted this cycle.", recurringName(p), p.FireCount+1))
		return fr.exit(nil)
	}

	// Preamble guard (backstop to scheduledFireDirective): a fire that produced
	// text but called ZERO tools did no real work this cycle — it narrated intent
	// ("Starting cycle 5. Let me check notifications...") and stopped. On this path
	// the loop ends the instant the model emits text without a tool call, so that
	// intent-stub becomes resp.Content and would post as a bogus report card.
	// Don't append it. Still record the fire in the ledger (Raw = the preamble) so
	// it stays inspectable via list_runs / inspect_run, then reschedule. The
	// prompt directive prevents most of these; this catches the ones the 27B emits
	// anyway. NOTE: a recurring task that legitimately produces pure text with no
	// tools would also be skipped — not a shape these action-oriented fires use;
	// add an opt-out flag if that ever becomes real.
	//
	// NOT for a background-task wake. There the model has nothing left to do but
	// say what came back — answering in one line with no tool call is the
	// CORRECT shape, and suppressing it threw away the result the user was
	// waiting for and left the conversation looking like the task never
	// finished.
	if len(fr.toolTrace) == 0 && !isTaskWake(p.Prompt) {
		Log("[orchestrate/scheduled] agent=%s session=%s fire %d produced text but no tool calls (preamble only), skipping append", fr.agentLabel, p.SessionID, p.FireCount+1)
		fr.record(RunOK, "(no tool activity: preamble only, nothing posted)", fr.reply, "")
		appendSessionDiag(fr.udb, p.AgentID, p.SessionID, "recurring-fire-suppressed",
			fmt.Sprintf("Recurring task %q fire %d produced text but called no tools: treated as a preamble stub and NOT posted. The full text is preserved in the run ledger (Activity).", recurringName(p), p.FireCount+1))
		return fr.exit(nil)
	}
	return true
}

// applyFinish ends the task when the run asked to (finishTool). Right after
// the loop, before anything that may end the fire early: a run that ended its
// task and had nothing else to say still ended it.
//
// The successor was armed before the run, so ending is cancelling it, exactly
// as a met objective does. A run that failed does not get to end its task: the
// failure is the news, and the owner decides.
func (fr *fireRun) applyFinish() {
	why, ok := fr.finish.get()
	if !ok {
		return
	}
	p := fr.p
	if fr.runErr != nil {
		Log("[orchestrate/scheduled] task %q asked to finish, but the fire failed (%v): it keeps its schedule", recurringName(p), fr.runErr)
		return
	}
	// Cut short: out of rounds, or ended by its round check-ins (the
	// ceiling, or a check that found it stuck or drifting). Set aside, and
	// said on the card and in the log.
	if fr.checkins.ranOut() || (fr.resp != nil && fr.resp.HitRoundCap) {
		fr.finishLine = finishHeld(why)
		Log("[orchestrate/scheduled] task %q %s", recurringName(p), fr.finishLine)
		appendSessionDiag(fr.udb, p.AgentID, p.SessionID, "recurring-finish-held",
			fmt.Sprintf("Recurring task %q %s.", recurringName(p), fr.finishLine))
		return
	}
	if fr.armedID != "" {
		if err := CancelOrchestrateUpdate(p.SessionID, fr.armedID); err != nil {
			Log("[orchestrate/scheduled] task %q asked to finish, but its next fire could not be cancelled: %v", recurringName(p), err)
			return
		}
	}
	fr.finished = true
	fr.finishLine = "finished, it will not run again: " + why
	Log("[orchestrate/scheduled] task %q finished itself after fire %d: %s", recurringName(p), p.FireCount+1, why)
	appendSessionDiag(fr.udb, p.AgentID, p.SessionID, "recurring-finished",
		fmt.Sprintf("Recurring task %q ended itself on fire %d: %s", recurringName(p), p.FireCount+1, why))
	recordScheduledDrop(p, RunOK, "Finished: "+why+". The run ended its schedule; it will not run again.")
	// Its own run's word, not a goal judged met: the row says who ended it.
	noteRecurringFinished(p, endedByItsRun+why)
	dropRecurringTaskNotes(p)
}

func (fr *fireRun) objectiveCheck() {
	p := fr.p
	// Objective check (docs/design/loop-objectives.md): a task carrying an `until` is
	// asking for a state of the world, so the fire that reaches it should be the
	// last one, and the fire that runs out of attempts should say so rather than
	// keep going. Judged from what this attempt RAN and reported, never from the
	// reply alone — see objective_judge.go.
	//
	// Acted on only when there is an armed successor to stand down. A manual Run
	// now reports the verdict on its card and deliberately leaves the schedule
	// alone, which is that path's whole contract; it is also how an owner retries
	// a stalled objective after fixing what the reason named.
	fr.objLine, fr.objStopped, fr.objStalled = "", false, false
	fr.pacedLine = ""
	if objective := strings.TrimSpace(p.Until); objective != "" {
		// AttemptsBase moves forward on Resume rather than resetting a counter,
		// so the fire count and the history survive — which is why the attempt
		// number is derived here and not inside the settlement.
		attempt := objectiveAttemptNumber(p)
		settled := fr.app.settleObjective(fr.ctx, objectiveFire{
			Objective: objective, Reply: fr.reply, Trace: fr.toolTrace,
			Attempt: attempt, MaxAttempts: p.MaxAttempts,
		})
		fr.objLine, fr.objStopped, fr.objStalled = settled.Line, settled.Stop, settled.Stalled
		if fr.reArm {
			// Onto the SUCCESSOR's payload, which is what carries forward. Also
			// recorded when the chain stops: a stalled objective is parked with
			// its history, so a resume picks up knowing what was already tried.
			fr.armed.Attempts = appendObjectiveAttempt(fr.armed.Attempts, settled.Met, settled.Reason)
		}
		if fr.objStopped && fr.reArm && fr.armedID != "" {
			// Stand the chain down. The successor was pre-armed BEFORE this fire
			// ran (so a crash could not orphan the chain), which is exactly why
			// it has to be cancelled here rather than simply not scheduled.
			if err := CancelOrchestrateUpdate(p.SessionID, fr.armedID); err != nil {
				Log("[orchestrate/objective] task %q: could not cancel the armed successor: %v, it will fire once more", recurringName(p), err)
			} else {
				Log("[orchestrate/objective] task %q stopped after attempt %d: %s", recurringName(p), attempt, fr.objLine)
			}
			// A goal that was never reached must not VANISH. Cancelling alone
			// removes the last trace of the task from the console — the fired
			// occurrence was already off the queue and the successor is now
			// gone — so an owner who was never going to get their objective
			// would also never see that it stopped. Park it instead, the way a
			// task whose agent was deleted is parked: still listed, still
			// carrying its reason and its history, not firing. A met objective
			// is genuinely finished and retires like any capped task.
			if fr.objStalled {
				parkRecurringStalled(fr.armed, fmt.Sprintf("objective not met after %d attempt(s): %s", attempt, settled.Reason))
			} else {
				noteRecurringFinished(p, "✓ goal met: "+settled.Reason)
			}
		}
		kind := "objective-not-met"
		switch {
		case fr.objStalled:
			kind = "objective-stalled"
		case fr.objStopped:
			kind = "objective-met"
		}
		appendSessionDiag(fr.udb, p.AgentID, p.SessionID, kind,
			fmt.Sprintf("Recurring task %q, attempt %d: %s (goal: %s)", recurringName(p), attempt, fr.objLine, truncateObs(objective, 200)))
		// Pacing, last: it moves the successor the stand-down above may just
		// have cancelled. A met objective has nothing left to move, and a
		// stalled one is parked and must stay parked — an attempt does not get
		// to defer its way out of a bound it has already reached.
		if fr.reArm && !fr.objStopped {
			fr.pacedLine = applyPacing(p, &fr.armed, fr.armedID, fr.pacingAsk)
		} else if _, _, asked := fr.pacingAsk.Get(); asked {
			Log("[orchestrate/pacing] task %q asked to move its next attempt, but the objective %s: the ask was dropped", recurringName(p), fr.objLine)
		}
	}
}

// offerWakeSteps marks what a wake carries from a finished pass as a step if
// the turn starts another pass: a blend done in pairs sent its first pair with
// "final pass is running". Not for a set, whose every piece is one the person
// asked to see.
func offerWakeSteps(sess *ToolSession, prompt string, carried []string) {
	if len(carried) == 0 || strings.Contains(prompt, SeriesContinuationMarker) {
		return
	}
	sess.OfferAsSteps(carried)
}

// sendHeldIfStalled settles a wake that carried a held step. Reports true when
// the turn started the next pass, which delivers in its place, so this turn
// posts nothing. When it started none, the chain stopped here, and what the
// step made goes out with the reply rather than nowhere.
func (fr *fireRun) sendHeldIfStalled() bool {
	if len(fr.held) == 0 {
		return false
	}
	if fr.subSess.Detach.Any() {
		Log("[orchestrate/task] agent=%s session=%s: a held step's wake started the next pass", fr.agentLabel, fr.p.SessionID)
		fr.postHandOff()
		return true
	}
	for _, img := range fr.held {
		fr.subSess.AppendImage(img)
	}
	fr.carriedAttachments += len(fr.held)
	Log("[orchestrate/task] agent=%s session=%s: a held step's wake started no further pass; sending its %d picture(s)", fr.agentLabel, fr.p.SessionID, len(fr.held))
	appendSessionDiag(fr.udb, fr.p.AgentID, fr.p.SessionID, "held-step-sent",
		"A pass of a chain was held back as a step toward a later one, and the turn it woke started no further pass, so the held picture was sent with that turn's reply instead of being left unsent.")
	if fr.reply == "" {
		fr.reply = "Here is where the picture got to."
	}
	return false
}

// postHandOff marks in a web thread that a held step finished and the next
// pass is running: the step's picture and a line saying so. Without it the
// thread showed a background task end with nothing, which read as a result
// that was promised and never came. Not on a messaging channel, where every
// step sent is the noise holding a step exists to avoid; the live row says
// the next pass is running, with its progress and its time, either way.
func (fr *fireRun) postHandOff() {
	p := fr.p
	if fr.app == nil || fr.udb == nil {
		return
	}
	if _, _, ok := wakeChannelTarget(p); ok || strings.HasPrefix(p.SessionID, "chan:") || p.SessionID == cortexSessionID(p.AgentID) {
		return
	}
	card := ChatMessage{
		Role:         "assistant",
		Content:      "A step toward the picture is done: this is where it has got to, not the finished one. The next pass is running.",
		Created:      time.Now(),
		ReportFrom:   recurringName(p),
		ReportKind:   cortexKindResult,
		ReportDetail: "a held step",
		Attachments:  keepDeliveredAttachments(p.Username, fr.held),
	}
	if err := fr.app.appendToThread(fr.udb, p.AgentID, fr.loadSession, fr.sess, card); err != nil {
		Log("[orchestrate/scheduled] save of a hand-off failed for session %s: %v", p.SessionID, err)
	}
}

// recoverClaimedDelivery ships the file a fire's reply says it sent when
// nothing was attached: the backstop the web turn and the dispatch path
// already run (recoverStagedDeliverable), which a fire went without. Live, a
// background song finished, the turn its result woke said "Attached." with
// nothing attached, and the song never went: the file was on disk, and the
// claim was the model's own signal that it was meant to go.
func (fr *fireRun) recoverClaimedDelivery() {
	s := fr.subSess
	if s == nil || len(s.Images)+len(s.Videos)+len(s.Files) > 0 {
		return
	}
	staged := recoverStagedDeliverable(s, fr.reply, turnProducedDeliverable(fr.toolTrace))
	if staged == "" {
		return
	}
	b64s := resolveWorkspaceImages(s, []string{staged})
	if len(b64s) == 0 {
		return
	}
	Log("[orchestrate/scheduled] agent=%s session=%s: reply claimed a delivery but attached nothing: backstop attaching staged %q", fr.agentLabel, fr.p.SessionID, staged)
	for _, b := range b64s {
		switch stagedFileKind(staged) {
		case "video":
			s.AppendVideo(b)
		case "file":
			s.AppendFile(stagedFileAttachment(staged, b))
		default:
			s.AppendImage(b)
		}
	}
	fr.carriedAttachments += len(b64s)
}

func (fr *fireRun) composeDetail() {
	p := fr.p
	// Round-budget exhaustion: the loop reached its soft cap and had to be forced
	// to wrap up, so this fire's work is probably incomplete (it ran out of rounds
	// mid-task rather than finishing). Surface it — badge the ledger run "attention"
	// and mark the card — instead of letting a truncated cycle read as a clean one.
	// Raising the agent's max_worker_rounds is the fix when this recurs.
	fr.hitCap = fr.checkins.ranOut()
	fr.detail = fmt.Sprintf("%s - %s - fire %d", fr.agentLabel, recurringDetail(p), p.FireCount+1)
	// A background task shares this path but has no cadence and no fire count.
	// The recurring subtitle read "recurring - every 0m - fire 1" on it, which
	// announces a schedule that does not exist.
	if isTaskWake(p.Prompt) {
		fr.detail = fr.agentLabel + " - finished in the background"
	}
	// A wake that was told to start the next piece, and started nothing.
	//
	// The no-tool-call suppression above is deliberately OFF for a task wake,
	// because an ordinary one has nothing left to do but say what came back.
	// A wake carrying a continuation is the opposite shape: the tool call WAS
	// the job. Observed — "Here is your first take... Starting the second
	// variation now", no call, set stranded at 1 of 3, and the only trace was
	// a ledger entry that expired half an hour later.
	//
	// The reply still posts: the picture it delivered is real and the user is
	// waiting for it. What changes is that the set closes now rather than
	// lingering to renumber the next unrelated render, and the stall leaves a
	// breadcrumb instead of looking like a set that simply ended.
	if strings.Contains(p.Prompt, SeriesContinuationMarker) && len(fr.toolTrace) == 0 {
		CloseTaskSeries(p.SessionID, RenderDetachIdentity)
		Log("[orchestrate/task] agent=%s session=%s delivered a piece but called no tool: the set stops here", fr.agentLabel, p.SessionID)
		appendSessionDiag(fr.udb, p.AgentID, p.SessionID, "series-abandoned",
			"A background set was told to start its next piece and the turn made no tool call: it answered in prose only. The finished piece was delivered; the rest of the set was NOT started, and the set has been closed rather than left open. If this recurs, the continuation instruction is not reaching the model, or the model is answering before acting.")
		fr.detail += " - set not continued"
	}
	if fr.hitCap {
		fr.detail += " - stopped early, " + fr.checkins.stopped + ": may be incomplete"
	}
	// The verdict rides the card this fire posts, so the person reading the
	// thread sees where the goal stands without opening Activity.
	if fr.objLine != "" {
		fr.detail += " - " + fr.objLine
	}
	// A fire that moved its own successor accounts for it where the owner is
	// already reading, rather than leaving a next-run time nobody chose.
	if fr.finishLine != "" {
		fr.detail += " - " + fr.finishLine
	}
	if fr.pacedLine != "" {
		fr.detail += " - " + fr.pacedLine
	}
	// FINAL fire: the pre-arm declined to schedule a successor, so this task
	// stops here. Say so on the card. Retirement used to be a single log line
	// and a row that quietly stopped existing — indistinguishable, from the
	// outside, from a schedule the framework had dropped, which is exactly how
	// it got read. The last thing a task posts should be the fact that it is
	// the last thing it will post.
	if fr.retireReason != "" {
		fr.detail += " - FINAL FIRE: " + fr.retireReason + "; this task will not run again"
	}
}

// fireCardKind is the kind of card a fire posts. A background task's result
// shares this path but is no schedule's report: it is the agent's own reply in
// the conversation that started the work, and drawn or read as a scheduled
// report it looked like a recurring task had answered the person.
func fireCardKind(p orchUpdatePayload) string {
	if isTaskWake(p.Prompt) {
		return cortexKindResult
	}
	return cortexKindScheduled
}

func (fr *fireRun) postReport() {
	p := fr.p
	// Render the fire as a scheduled-report card (ReportFrom/ReportKind), the
	// same distinct-bubble treatment standing-agent reports and monitor wakes
	// get — a bare assistant bubble hid that the message was an automated fire.
	// Carry the full tool trace too (extracted from the loop transcript, since a
	// scheduled fire has no live chatTurn to snapshot from) so the export and the
	// session UI show WHAT the agent did to produce the reply, not just the text.
	toParent := false // a sub-agent's report went to its parent's Cortex
	// A task wake's note is the only record of WHAT came back — the handle
	// for a finished picture, the id of a produced file. It reached this
	// turn's model as a prompt and was then thrown away, so the next thing
	// the user said ran against a history where the agent announced a
	// result that nothing identifies. Asked for one more change to it, the
	// model has no handle to name, invents one, and the edit fails.
	//
	// Hidden: the LLM reads it, the transcript doesn't render it. The user
	// already saw the reply it produced; showing them the machinery that
	// prompted it would be showing the same news twice.
	var cards []ChatMessage
	if note := strings.TrimSpace(p.HistoryNote); note != "" {
		cards = append(cards, ChatMessage{
			Role:    "user",
			Content: note,
			Created: time.Now(),
			Hidden:  true,
		})
	}
	content := fr.reply
	if !isTaskWake(p.Prompt) && strings.TrimSpace(content) != "" {
		content = withScheduleSource(content, fr.app.scheduleSourceNote(fr.udb, p.AgentID, p.SessionID))
	}
	cards = append(cards, ChatMessage{
		Role:         "assistant",
		Content:      content,
		Created:      time.Now(),
		ReportFrom:   recurringName(p),
		ReportKind:   fireCardKind(p),
		ReportDetail: fr.detail,
		Spoken:       fr.spoken(),
		ToolCalls:    fr.toolTrace,
		// This turn had no live stream to paint an attachment onto — it ran
		// with nobody watching. Keeping the bytes is the only way the thread
		// can ever show what it delivered.
		Attachments: keepDeliveredAttachments(p.Username, fr.subSess.Images),
		Files:       keepDeliveredFiles(p.Username, fr.subSess.Videos, fr.subSess.Files),
	})
	// `sess` was loaded before the agent loop ran, minutes ago on a local
	// model. Two fires on the same thread at the same instant (the scheduler
	// starts every due task in its own goroutine, and a 09:00 daily task
	// plus a 09:00–23:00 random one for the same agent are both due at
	// 09:00:00) each carried their own stale copy to this point, and the
	// second save overwrote the first's card. Observed: the daily blog post
	// card missing whenever the engagement fire overlapped it, while the
	// run ledger and the log both said it posted. The append goes through
	// the per-session lock and re-reads the stored thread first, the same
	// discipline RunAgentSyncContinuing uses.
	if err := fr.app.appendToThread(fr.udb, p.AgentID, fr.loadSession, fr.sess, cards...); err != nil {
		Log("[orchestrate/scheduled] save failed for session %s: %v", p.SessionID, err)
	}
	// Run by a sub-agent: the report also goes to its parent's home
	// thread, where somebody reads it (agent_family.go). A task wake is
	// the agent's own work coming back to it, not a report.
	if !isTaskWake(p.Prompt) {
		toParent = reportToParent(fr.udb, p.AgentID, cards[len(cards)-1])
	}
	// The agent's cortex records every scheduled fire that reported somewhere
	// else. Not a background task's own result coming back to it: that is the
	// agent's work returning, not something reaching it. Nor a sub-agent's
	// fire whose report its parent's Cortex (where its notes go) already has.
	if fr.loadSession != cortexSessionID(p.AgentID) && !isTaskWake(p.Prompt) && !toParent {
		appendCortexObs(fr.udb, p.AgentID, recurringName(p), cortexKindScheduled, cortexPointer(fr.reply, "full reply in its session"))
	}
	// A background result whose conversation lives on a messaging channel has to
	// be SENT there — appending it to the stored session is what the recurring
	// path wants and leaves the person who asked with nothing.
	isChannel, sent := deliverWakeToChannel(p, fr.subSess, fr.reply, fr.toolTrace)
	// Where a wake's files went, judged after every route had its turn. A
	// channel result goes out by the send above or by the turn's own
	// send_message; a web thread's goes out as the card appended above, which
	// keeps them. This used to be checked before the send, so it reported a
	// picture as undelivered one line before the log said it was delivered.
	if fr.carriedAttachments > 0 {
		delivered := sent || toolCallsInclude(fr.toolTrace, "send_message") || !isChannel
		if delivered {
			// A turn that started this work may still be running on the
			// same session: tell it (see background_deliveries.go).
			recordBackgroundDelivery(p.SessionID, fr.carriedAttachments, StripMetaTags(fr.reply))
		} else {
			Log("[orchestrate/scheduled] WARN session=%s wake carried %d attachment(s) but nothing sent them: they were not delivered",
				p.SessionID, fr.carriedAttachments)
		}
	}
}

func (fr *fireRun) recordOutcome() {
	p := fr.p
	outcome := scheduledOutcome{
		reply:       fr.reply,
		objLine:     fr.objLine,
		objStalled:  fr.objStalled,
		hitCap:      fr.hitCap,
		softCap:     fr.checkins.budget(),
		stopWhy:     fr.checkins.stopped,
		detections:  fr.subTurn.scanDetectionCount(),
		taintBlocks: fr.subTurn.taintBlockCount(),
		partly:      fr.partlyBlocked,
	}
	status, summary := outcome.resolve()
	if fr.hitCap {
		Log("[orchestrate/scheduled] agent=%s session=%s fire %d STOPPED EARLY at round %d (%s): likely incomplete", fr.agentLabel, p.SessionID, p.FireCount+1, fr.lastRound, fr.checkins.stopped)
	}
	if outcome.detections > 0 {
		Log("[orchestrate/scheduled] agent=%s session=%s fire %d INJECTION DETECTED x%d (%d follow-up action(s) stopped): run flagged for attention",
			fr.agentLabel, p.SessionID, p.FireCount+1, outcome.detections, outcome.taintBlocks)
	}
	fr.record(status, summary, fr.reply, "")
	Log("[orchestrate/scheduled] agent=%s session=%s posted fire %d (%d chars)",
		fr.agentLabel, p.SessionID, p.FireCount+1, len(fr.reply))
}

// noteGuardrailStop carries a guardrail stop onto the already-armed next
// occurrence, so the Scheduler can say a task keeps being stopped
// (GuardrailStreak). Nothing to carry it on when nothing is armed.
func (fr *fireRun) noteGuardrailStop(rule string) {
	if !fr.reArm || fr.armedID == "" {
		return
	}
	fr.armed.GuardrailStreak = fr.p.GuardrailStreak + 1
	fr.armed.GuardrailRule = strings.TrimSpace(rule)
	if !UpdateScheduledTaskPayload(fr.armedID, fr.armed) {
		Log("[orchestrate/scheduled] session=%s: armed next fire already consumed, guardrail streak not carried", fr.p.SessionID)
	}
}

func (fr *fireRun) renewArmed() {
	p := fr.p
	if fr.reArm && fr.armedID != "" && !fr.objStopped && !fr.finished {
		// Productive fire — reaching here means toolTrace was non-empty (a
		// preamble-only fire returns at the guard above), so the task did real
		// work this cycle. Renew the idle clock ON THE ALREADY-ARMED next
		// occurrence. If that occurrence has fired already (a fire that
		// outlived its own gap), skip the renewal — never re-create a consumed
		// task, that's how chains duplicate.
		fr.armed.LastActive = time.Now().UTC().Format(time.RFC3339)
		// This fire worked, so whatever was failing is not failing now. Clearing
		// it here (rather than on every path that does not fail) means an empty
		// or suppressed fire leaves the streak where it was, which is the honest
		// reading: neither of those proves the thing is fixed.
		fr.armed.ConsecutiveFailures = 0
		fr.armed.GuardrailStreak, fr.armed.GuardrailRule = 0, ""
		if !UpdateScheduledTaskPayload(fr.armedID, fr.armed) {
			Log("[orchestrate/scheduled] session=%s: armed next fire already consumed, idle-clock renewal skipped", p.SessionID)
		}
	}
}

// preArmNextFire persists the NEXT occurrence of a recurring task BEFORE the
// current fire runs (see the call site for why). Applies the same retire
// gates the old post-fire reschedule did — idle reap, total fire cap, pattern
// exhaustion — each logged; on any of them the chain intentionally ends here
// while the current (final) fire still runs. Returns the armed task id and
// the payload it was armed with.
func preArmNextFire(p orchUpdatePayload) (string, orchUpdatePayload, bool, string) {
	if idleDays := orchUpdateIdleDays(); p.idleReapDue(time.Now(), idleDays) {
		Log("[orchestrate/scheduled] task %q (session=%s) reaped: idle > %d days, recurring task auto-cancelled", recurringName(p), p.SessionID, idleDays)
		return "", p, false, fmt.Sprintf("idle for more than %d days", idleDays)
	}
	armed := p
	armed.FireCount++
	// A pacing reason belongs to the occurrence it moved. Clear it here so the
	// next one starts unpaced and the console never attributes this fire's time
	// to an attempt two fires ago.
	armed.NextAttemptAt, armed.NextAttemptWhy = "", ""
	if armed.FireCount >= armed.effectiveMaxFires() {
		Log("[orchestrate/scheduled] task %q (session=%s) retiring: this fire reaches the fire cap %d (recurring task auto-cancelled after it)", recurringName(p), p.SessionID, armed.effectiveMaxFires())
		return "", p, false, fmt.Sprintf("reached its %d-fire cap (max_fires)", armed.effectiveMaxFires())
	}
	next, err := computeNextFire(&armed, time.Now().In(UserLocation(p.Username)))
	if err != nil {
		Log("[orchestrate/scheduled] cannot compute next fire for task %q (session=%s): %v, stopping after this fire", recurringName(p), p.SessionID, err)
		return "", p, false, fmt.Sprintf("no next fire could be computed (%v)", err)
	}
	// Back to back: held until this run ends, which moves it to the end plus
	// the gap (armAfterEnd).
	if armed.afterEnd() {
		next = time.Now().Add(afterEndHold)
	}
	id, err := ScheduleTask(OrchestrateScheduledUpdateKind, armed, next)
	if err != nil {
		Log("[orchestrate/scheduled] pre-arm failed for task %q (session=%s): %v", recurringName(p), p.SessionID, err)
		return "", p, false, fmt.Sprintf("the next fire could not be scheduled (%v)", err)
	}
	return id, armed, true, ""
}

// RunOrchestrateUpdateNow fires one recurring task immediately by its scheduler
// task id — a one-off manual test that does NOT touch the schedule (no
// reschedule, no FireCount increment); the recurring chain keeps firing on its
// own timer. Ownership is enforced by matching the task's payload username via
// listAgentRecurringTasks, so a user can't fire another user's task by guessing
// its id. Backs the console "Run now" action.
func RunOrchestrateUpdateNow(ctx context.Context, user, taskID string) error {
	for _, rt := range listAgentRecurringTasks(user, "") {
		if rt.TaskID == taskID {
			return fireOrchestrateUpdate(ctx, rt.Payload, false)
		}
	}
	return fmt.Errorf("recurring task not found")
}

// reschedule emits the next fire of a recurring orchestrate update. The next
// time — and, for the random pattern, the mutation of p.RemainingToday — is
// computed by computeNextFire so the fixed/random branch lives in one place.
// brokenDormantReArm is how often a parked (broken) recurring task re-checks. It
// never runs the agent while broken — this just keeps a scheduler entry alive so
// the task stays LISTED for the owner to resume/relink or delete.
const brokenDormantReArm = 24 * time.Hour

// parkRecurringBroken keeps a recurring task LISTED but dormant: it marks the
// task broken and re-arms a no-op tick at a slow cadence WITHOUT counting a fire,
// tripping the fire cap, or idle-reaping it. This replaces the old silent drop
// when a task's agent is gone, so the owner sees a "needs relink" task instead of
// a vanished one. A subsequent resume/relink clears Broken and reschedules the
// task on its real cadence.
// recordScheduledDrop files a run-ledger row for a fire that ended before the
// agent ever ran, or for a chain that has stopped for good.
//
// Every one of these paths used to Log and return. That is invisible from the
// only surface a person opens: an owner asking "did my task run today?" got
// silence from the ledger, which reads exactly like a task that ran and did
// nothing. Worse, FireCount increments at PRE-ARM, before the turn executes —
// so a schedule that died at the front of the handler twelve times in a row
// still showed twelve fires and no runs, and the honest reading of that pair
// (it fired and recorded nothing) is not available to anyone.
//
// Only TERMINAL and TRANSITION events land here. A dormant tick on a task
// already parked broken is a routine no-op that repeats every few hours, and
// filing a row each time would bury the ledger in the state it is trying to
// report. The console already shows a parked task as broken.
//
// The agent's display name is not on the payload and the agent may be the very
// thing that went missing, so the row identifies itself by Task (the name the
// owner gave the schedule, see RunRecord.Task) and falls back to the agent id
// for the label.
func recordScheduledDrop(p orchUpdatePayload, status RunStatus, summary string) {
	if strings.TrimSpace(p.Username) == "" {
		return // nothing to file it under; the caller logs
	}
	label := "agent " + p.AgentID
	if app := orchRef; app != nil {
		if udb := UserDB(app.DB, p.Username); udb != nil {
			if a, ok := loadAgent(udb, p.AgentID); ok && strings.TrimSpace(a.Name) != "" {
				label = a.Name
			}
		}
	}
	now := time.Now()
	RecordRun(RootDB, RunRecord{
		Owner:   p.Username,
		Agent:   label,
		Task:    recurringName(p),
		Trigger: "schedule",
		Brief:   p.Prompt,
		Status:  status,
		Summary: summary,
		Started: now,
		Ended:   now,
	}.AboutAgent(p.AgentID))
}

func parkRecurringBroken(p orchUpdatePayload, reason string) {
	parkRecurring(p, ParkedByDependency, reason)
}

// parkRecurringStalled parks a task whose OBJECTIVE went unmet for every
// attempt it had. Nothing is missing here, so the recovery is more attempts
// (Resume, which moves AttemptsBase) or leaving it stopped — never a relink.
func parkRecurringStalled(p orchUpdatePayload, reason string) {
	parkRecurring(p, ParkedByObjective, reason)
}

func parkRecurring(p orchUpdatePayload, cause, reason string) {
	p.Broken = true
	p.BrokenCause = cause
	if reason != "" {
		p.BrokenReason = reason
	}
	next := time.Now().Add(brokenDormantReArm)
	if _, err := ScheduleTask(OrchestrateScheduledUpdateKind, p, next); err != nil {
		Log("[orchestrate/scheduled] park-broken reschedule failed for session %s: %v", p.SessionID, err)
	}
}

func reschedule(p orchUpdatePayload) {
	// Idle guard — reap a task that has gone tune_orch_update_idle_days without a
	// productive fire or an edit. A task that keeps doing useful work (or gets
	// edited) renews LastActive and never trips this; only a spinning or
	// forgotten one ages out. This replaced the old flat fire cap so max_fires=0
	// can mean "indefinite" without a task running forever unwatched.
	if idleDays := orchUpdateIdleDays(); p.idleReapDue(time.Now(), idleDays) {
		Log("[orchestrate/scheduled] session=%s reaped: idle > %d days, recurring task auto-cancelled", p.SessionID, idleDays)
		recordScheduledDrop(p, RunAttention, fmt.Sprintf(
			"Auto-cancelled: %d days without a productive fire or an edit. It will not run again: recreate it if you still want it.", idleDays))
		dropRecurringTaskNotes(p)
		return
	}
	p.FireCount++
	if p.FireCount >= p.effectiveMaxFires() {
		// A recurring task that hits its total fire cap retires here. Log it —
		// otherwise the task simply stops rescheduling and vanishes with no
		// trace (the sibling error path below logs; this one used to be silent,
		// which made a capped-out schedule impossible to distinguish from a
		// delete). A high-frequency pattern (e.g. 24x/day) burns the default
		// cap in days, so this fires more than the name "cap" suggests.
		Log("[orchestrate/scheduled] session=%s retired: reached fire cap %d (recurring task auto-cancelled)", p.SessionID, p.effectiveMaxFires())
		recordScheduledDrop(p, RunAttention, fmt.Sprintf(
			"Retired: reached its cap of %d fires. This fire ran; there will not be another.", p.effectiveMaxFires()))
		dropRecurringTaskNotes(p)
		return
	}
	next, err := computeNextFire(&p, time.Now().In(UserLocation(p.Username)))
	if err != nil {
		Log("[orchestrate/scheduled] cannot compute next fire for session %s: %v, stopping", p.SessionID, err)
		recordScheduledDrop(p, RunFailed, fmt.Sprintf(
			"The schedule stopped: its next fire time could not be computed (%v). Edit the schedule to restart it.", err))
		return
	}
	if _, err := ScheduleTask(OrchestrateScheduledUpdateKind, p, next); err != nil {
		Log("[orchestrate/scheduled] reschedule failed for session %s: %v", p.SessionID, err)
		recordScheduledDrop(p, RunFailed, fmt.Sprintf(
			"The schedule stopped: the next fire could not be armed (%v). Nothing is queued, so it will not run again until it is edited.", err))
	}
}

// ListOrchestrateUpdates returns the active scheduled updates for one
// (agent, session) pair.
func ListOrchestrateUpdates(sessionID string) []orchUpdatePayload {
	var out []orchUpdatePayload
	for _, t := range ListScheduledTasks(OrchestrateScheduledUpdateKind) {
		var p orchUpdatePayload
		if json.Unmarshal(t.Payload, &p) != nil || p.SessionID != sessionID {
			continue
		}
		out = append(out, p)
	}
	return out
}

// ScheduleOrchestrateUpdate is the public helper the recurring(schedule) tool
// calls. Validates the spec (per-pattern), enforces guardrails, and schedules
// the first fire (which for the random pattern also seeds the day's plan).
func ScheduleOrchestrateUpdate(spec RecurringSpec) (string, error) {
	if spec.SessionID == "" || spec.AgentID == "" || spec.Username == "" {
		return "", errors.New("recurring(schedule) needs session, agent, and user")
	}
	if strings.TrimSpace(spec.Prompt) == "" {
		return "", errors.New("recurring(schedule) requires a prompt")
	}
	// Made for a sub-agent: it wakes the top-level parent, which hands the
	// work on, and reports in the parent's thread (agent_family.go).
	if to, text := scheduleAgentFor(spec.Username, spec.AgentID, spec.Prompt); to != spec.AgentID && !isTaskWake(spec.Prompt) {
		if strings.TrimSpace(spec.Name) == "" {
			spec.Name = firstLineLabel(spec.Prompt)
		}
		spec.AgentID, spec.Prompt, spec.SessionID = to, text, cortexSessionID(to)
	}
	if spec.Pattern == "" {
		spec.Pattern = RecurringFixed
	}
	if spec.HasWindow {
		if spec.WindowFromMin < 0 || spec.WindowToMin > 24*60 || spec.WindowFromMin >= spec.WindowToMin {
			return "", errors.New("active window must be a same-day range with from < to (00:00–24:00)")
		}
	}
	minInterval := orchUpdateMinInterval()
	if spec.Timing.Set() {
		// The shared form (core/timing) is the whole answer; the pattern
		// fields are the older one. The deployment floor applies the same.
		if err := spec.Timing.Validate(); err != nil {
			return "", err
		}
		if err := recurringTimingFloor(spec.Timing, minInterval); err != nil {
			return "", err
		}
	} else {
		switch spec.Pattern {
		case RecurringFixed:
			if time.Duration(spec.IntervalSeconds)*time.Second < minInterval {
				return "", fmt.Errorf("interval too small: minimum %s", minInterval)
			}
		case RecurringDaily:
			if len(spec.AtMinutes) == 0 {
				return "", errors.New("a daily task needs daily_at: one or more HH:MM times, e.g. 08:00")
			}
			if spec.HasWindow {
				return "", errors.New("a daily task runs at its set times: leave out active_from / active_to")
			}
		case RecurringRandom:
			// Default and floor the gap to the deployment minimum interval.
			if time.Duration(spec.MinGapSeconds)*time.Second < minInterval {
				spec.MinGapSeconds = int(minInterval / time.Second)
			}
			if spec.TimesPerDay > 0 {
				// N random times inside a daily window.
				if !spec.HasWindow {
					return "", errors.New("random pattern with times_per_day needs an active window (active_from / active_to) to place the fires within")
				}
				if spec.TimesPerDay > 48 {
					return "", errors.New("times_per_day is capped at 48")
				}
				windowSec := (spec.WindowToMin - spec.WindowFromMin) * 60
				if need := spec.MinGapSeconds * (spec.TimesPerDay - 1); windowSec < need {
					return "", fmt.Errorf("window %s–%s can't hold %d fires spaced %dm apart: widen the window, lower the count, or shorten the gap",
						fmtHHMM(spec.WindowFromMin), fmtHHMM(spec.WindowToMin), spec.TimesPerDay, spec.MinGapSeconds/60)
				}
			} else {
				// Continuous spaced-random: unlimited fires at random gaps in
				// [min, max]; default max to 2× min so the spacing actually varies.
				// The window is optional here (fires outside it defer to the next
				// open); the min gap is the throttle.
				if spec.MaxGapSeconds <= spec.MinGapSeconds {
					spec.MaxGapSeconds = spec.MinGapSeconds * 2
				}
				if spec.HasWindow {
					windowSec := (spec.WindowToMin - spec.WindowFromMin) * 60
					if windowSec < spec.MinGapSeconds {
						return "", fmt.Errorf("active window %s–%s is shorter than the minimum gap (%dm): widen it or lower the gap",
							fmtHHMM(spec.WindowFromMin), fmtHHMM(spec.WindowToMin), spec.MinGapSeconds/60)
					}
				}
			}
		default:
			return "", fmt.Errorf("unknown pattern %q: use fixed, random or daily", spec.Pattern)
		}
	}
	active := ListOrchestrateUpdates(spec.SessionID)
	if len(active) >= orchUpdateMaxPerSession() {
		return "", fmt.Errorf("session %s already has %d active recurring tasks (cap %d): cancel one first", spec.SessionID, len(active), orchUpdateMaxPerSession())
	}
	p := orchUpdatePayload{
		// Preserved on edit-in-place (the spec carries the existing task's
		// fields), minted on a genuinely new schedule. An edit that re-minted
		// it would orphan the notes the task had built up, which is the one
		// thing this id exists to prevent.
		UID:             firstNonEmptyStr(strings.TrimSpace(spec.UID), UUIDv4()),
		LinkGroup:       strings.TrimSpace(spec.LinkGroup),
		Timing:          spec.Timing,
		SessionID:       spec.SessionID,
		AgentID:         spec.AgentID,
		Username:        spec.Username,
		Prompt:          spec.Prompt,
		Name:            strings.TrimSpace(spec.Name),
		Pattern:         spec.Pattern,
		AtMinutes:       spec.AtMinutes,
		IntervalSeconds: spec.IntervalSeconds,
		TimesPerDay:     spec.TimesPerDay,
		MinGapSeconds:   spec.MinGapSeconds,
		MaxGapSeconds:   spec.MaxGapSeconds,
		HasWindow:       spec.HasWindow,
		WindowFromMin:   spec.WindowFromMin,
		WindowToMin:     spec.WindowToMin,
		MaxFires:        spec.MaxFires,
		Until:           spec.Until,
		MaxAttempts:     spec.MaxAttempts,
		Attempts:        spec.Attempts,
		AttemptsBase:    spec.AttemptsBase,
		Plan:            spec.Plan,
		AfterEnd:        spec.AfterEnd,
		MaxHours:        spec.MaxHours,
		WorkedSeconds:   spec.WorkedSeconds,
		Surface:         strings.TrimSpace(spec.Surface),
		// Preserve fire count + creation time on edit-in-place; fresh schedules
		// pass zero/empty and start clean.
		FireCount: spec.FireCount,
		CreatedAt: firstNonEmptyStr(strings.TrimSpace(spec.CreatedAt), time.Now().UTC().Format(time.RFC3339)),
		// Create AND edit-in-place both renew the idle clock — reaching this
		// path is a deliberate user action. The automatic re-arm does NOT come
		// through here (it goes reschedule -> ScheduleTask, preserving LastActive),
		// so only real user/productive activity renews.
		LastActive: time.Now().UTC().Format(time.RFC3339),
	}
	next, err := computeNextFire(&p, time.Now().In(UserLocation(p.Username)))
	if err != nil {
		return "", err
	}
	id, err := ScheduleTask(OrchestrateScheduledUpdateKind, p, next)
	if err != nil {
		return "", err
	}
	return id, nil
}

// CancelOrchestrateUpdate removes a scheduled update by task id.
// Validates the session id matches so one session's tools can't
// cancel another session's updates.
func CancelOrchestrateUpdate(sessionID, taskID string) error {
	if sessionID == "" || taskID == "" {
		return errors.New("session and task id required")
	}
	for _, t := range ListScheduledTasks(OrchestrateScheduledUpdateKind) {
		if t.ID != taskID {
			continue
		}
		var p orchUpdatePayload
		if json.Unmarshal(t.Payload, &p) != nil || p.SessionID != sessionID {
			return errors.New("task does not belong to this session")
		}
		UnscheduleTask(taskID)
		dropRecurringTaskNotes(p)
		return nil
	}
	return errors.New("task not found")
}

// persistedToolCallsFromLiveCalls builds the fire's tool trace from the calls
// OnStep observed live — the authoritative record of what the model requested
// each round — and stitches each call's result body back on from the transcript
// (results land in tool-role messages keyed by call ID). This is faithful where
// the pure-transcript reconstruction is lossy: a text-based-tool-call model
// doesn't always record every call in an assistant message's structured
// ToolCalls, so reconstructing from the transcript alone under-counts, and the
// export showed fewer calls than the live card. A call whose ID doesn't match a
// transcript result (a text-parsed call may carry no stable ID) is still kept —
// better a call with no result body than a missing call.
func persistedToolCallsFromLiveCalls(calls []ToolCall, transcript []Message) []PersistedToolCall {
	if len(calls) == 0 {
		return nil
	}
	results := map[string]ToolResult{}
	for _, m := range transcript {
		for _, tr := range m.ToolResults {
			results[tr.ID] = tr
		}
	}
	out := make([]PersistedToolCall, 0, len(calls))
	for _, tc := range calls {
		pc := PersistedToolCall{Name: tc.Name, Args: tc.Args}
		if tr, ok := results[tc.ID]; ok {
			if tr.IsError {
				pc.Err = tr.Content
			} else {
				pc.Result = tr.Content
			}
		}
		out = append(out, pc)
	}
	return out
}

// persistedToolCallsFromTranscript reconstructs the per-message tool trace from
// a completed RunAgentLoop transcript. The live chat path snapshots calls off a
// chatTurn as they fire; a scheduled fire has no chatTurn, so we recover the
// same [ ]PersistedToolCall shape from the returned messages instead: each
// assistant message carries its ToolCalls, and the following tool-role message
// carries the matching ToolResults keyed by call ID. Order is preserved so the
// export reads top-to-bottom like a live turn.
func persistedToolCallsFromTranscript(transcript []Message) []PersistedToolCall {
	if len(transcript) == 0 {
		return nil
	}
	// Index every tool result by its call ID across the whole transcript — a
	// result can land in any later message, not strictly the next one.
	results := map[string]ToolResult{}
	for _, m := range transcript {
		for _, tr := range m.ToolResults {
			results[tr.ID] = tr
		}
	}
	var out []PersistedToolCall
	for _, m := range transcript {
		for _, tc := range m.ToolCalls {
			// ID is the model's id for the call: a dispatched agent's calls name
			// it as their parent (chatTurn.dispatchCard), so they nest under it.
			pc := PersistedToolCall{Name: tc.Name, Args: tc.Args, ID: tc.ID}
			if tr, ok := results[tc.ID]; ok {
				if tr.IsError {
					pc.Err = tr.Content
				} else {
					pc.Result = tr.Content
				}
			}
			out = append(out, pc)
		}
	}
	return out
}

// runStepsFromToolCalls flattens the card's tool trace into the ledger's []RunStep
// so inspect_run shows WHICH tools a fire ran (name, args, result/err), not just
// its final text. Args are JSON-encoded to match how the trace was serialized.
func runStepsFromToolCalls(calls []PersistedToolCall) []RunStep {
	if len(calls) == 0 {
		return nil
	}
	out := make([]RunStep, 0, len(calls))
	for _, c := range calls {
		args := ""
		if len(c.Args) > 0 {
			if b, err := json.Marshal(c.Args); err == nil {
				args = string(b)
			}
		}
		out = append(out, RunStep{Name: c.Name, Args: args, Result: c.Result, Err: c.Err, Acted: c.Acted})
	}
	return out
}

// persistedToolCallsFromSteps is runStepsFromToolCalls inverted: the ledger's
// trace turned back into the card's, so a run that only ever existed as a
// ledger entry can still show its tool chips on the thread.
//
// It exists because the two directions serve different readers. A RunStep is
// what inspect_run shows an operator; a PersistedToolCall is what the chat
// panel replays as chips under a message. A standing run produces the first
// and its report card needs the second, and without the conversion the card
// was the one surface that said what happened without saying what was done.
//
// Args come back through JSON because that is how the forward direction
// serialized them. A trace whose args will not parse keeps the call and drops
// the arguments: the NAME is the load-bearing half — it is what tells the
// reader a write ran rather than a read — and losing the chip over an
// unreadable argument blob would throw away the answer to keep the footnote.
func persistedToolCallsFromSteps(steps []RunStep) []PersistedToolCall {
	if len(steps) == 0 {
		return nil
	}
	out := make([]PersistedToolCall, 0, len(steps))
	for _, st := range steps {
		pc := PersistedToolCall{Name: st.Name, Result: st.Result, Err: st.Err, Acted: st.Acted}
		if a := strings.TrimSpace(st.Args); a != "" {
			var args map[string]any
			if err := json.Unmarshal([]byte(a), &args); err == nil {
				pc.Args = args
			}
		}
		out = append(out, pc)
	}
	return out
}

// quoteAll wraps each entry in quotes for a human-readable list — guardrail
// rules are user-authored sentences, and an unquoted join of them reads as one
// run-on rule rather than several.
func quoteAll(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, fmt.Sprintf("%q", s))
	}
	return out
}

// respContent is the reply text, nil-safe.
func respContent(r *Response) string {
	if r == nil {
		return ""
	}
	return r.Content
}
