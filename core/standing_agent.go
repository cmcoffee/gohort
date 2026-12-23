// Standing agents: the persistent, scheduled jobs the Operator console
// supervises. A standing agent is config — "run agent X on schedule Y with
// mission Z" — plus the glue that fires it on the global scheduler, records
// the outcome to the run-ledger, and escalates anything that isn't clean.
//
// Split mirrors the run-ledger decision: the STORE + SCHEDULE + LEDGER glue
// live here in core (domain-agnostic); the actual agent EXECUTION is
// supplied by an agent-aware package (orchestrate) via RegisterStandingRunner.
// core can't import AgentRecord/loadAgent, so it calls the registered
// closure to do the run and only owns the lifecycle around it.
//
// Blast-radius posture: until a runner is registered, a fired run records a
// non-fatal "attention" entry rather than doing anything. And the runner an
// agent-aware package supplies must NOT auto-approve high-consequence tools
// (no Confirm=true) — its Confirm routes through the consequence policy /
// approvals queue. core deliberately can't grant that authority itself.

package core

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/core/ui"

	"github.com/cmcoffee/gohort/core/notes"
	"github.com/cmcoffee/gohort/core/timing"
)

const (
	standingAgentsTable = "standing_agents" // <owner>:<name> -> StandingAgent
	standingRunKind     = "standing.run"
)

// StandingAgent is one scheduled job. Name is unique per owner and is the
// ledger's Agent field. AgentID names which agent the registered runner
// should load and run; core treats it as an opaque string.
type StandingAgent struct {
	Name    string `json:"name"`
	Owner   string `json:"owner"`
	AgentID string `json:"agent_id"`
	// PipelineID targets a stored PipelineDef instead of an agent, for the
	// shape a schedule most often wants: run this workflow on this
	// timetable. Exactly one of AgentID / PipelineID is set.
	//
	// It exists because the alternative was a wrapper agent whose entire
	// job was to decide to call run_<pipeline> — an LLM turn spent
	// reaching a foregone conclusion, and an agent in somebody's fleet
	// that is pure plumbing. A pipeline already runs without a session
	// and already has a page and a run history; a schedule was the one
	// thing that could not point at it.
	//
	// AppSpec set the precedent: it carries AgentID ("a conversation
	// lives here") and PipelineID ("a multi-stage RUN lives here") side
	// by side, for the same reason.
	PipelineID string `json:"pipeline_id,omitempty"`

	// LinkGroup names the link group this schedule runs in, when it has been
	// linked with others: the group's one time fires every member in order,
	// and this schedule's own Cron / interval is set aside, kept for when it
	// is unlinked. Empty is a schedule on its own time. See
	// apps/orchestrate/schedule_links.go.
	LinkGroup string `json:"link_group,omitempty"`
	// MachineID targets a stored MachineDef, for the third shape: a RUN
	// that carries state between its steps. A pipeline is dataflow and a
	// machine holds a working set, so "gather every night, keep what is
	// new, report what changed" is a machine and not a pipeline.
	//
	// The machine must be marked Unattended. A conversational one has a
	// step that waits for a person, and a schedule fires at four in the
	// morning with nobody there; the runner refuses it by name rather
	// than entering a step the run could never leave.
	//
	// Exactly one of AgentID / PipelineID / MachineID is set.
	MachineID string `json:"machine_id,omitempty"`
	Mission   string `json:"mission"` // the standing brief handed to the agent each run, or the pipeline's input
	Cron      string `json:"cron"`    // schedule spec (NextCronOccurrence), e.g. "FRI 21:30"

	// MissionSummary is a short version of a long Mission, for lists: a
	// mission of a few paragraphs read as a wall of text on every row.
	// MissionSummaryOf fingerprints the mission it was written from, so a
	// changed mission shows its own words until a new summary replaces the
	// stale one. Display only: the run is always handed the whole Mission.
	MissionSummary   string `json:"mission_summary,omitempty"`
	MissionSummaryOf string `json:"mission_summary_of,omitempty"`

	// Interval scheduling — an alternative to Cron for schedules cron can't
	// express (specific start + arbitrary interval): first run at StartAt (or
	// now+interval when StartAt is empty/past), then every IntervalSeconds.
	// e.g. "start tomorrow 8am, every 24h" or "every 6 hours". Cron takes
	// precedence when both are set.
	StartAt         time.Time `json:"start_at,omitempty"`
	IntervalSeconds int       `json:"interval_seconds,omitempty"`
	Paused          bool      `json:"paused"`

	// MaxIntervalSeconds makes an interval schedule RANDOM: each gap is drawn
	// between IntervalSeconds and this, so "every 30-60 minutes at random"
	// stays random instead of being flattened to a fixed 45. Zero, or not
	// above IntervalSeconds, is the plain fixed interval.
	MaxIntervalSeconds int `json:"max_interval_seconds,omitempty"`

	// HasWindow keeps an interval schedule (fixed or random) inside a daily
	// window, WindowFromMin to WindowToMin minutes after local midnight: a run
	// that would land outside it waits for the next opening. "Every 30-60
	// minutes, between 9 and 5". Cron has its own times and ignores it.
	HasWindow     bool `json:"has_window,omitempty"`
	WindowFromMin int  `json:"window_from_min,omitempty"`
	WindowToMin   int  `json:"window_to_min,omitempty"`

	// Runs counts its scheduled runs, for a Timing that stops after a number
	// of them. A run started by hand or by its link group is not counted.
	// Resuming one that ended at its count starts the count again.
	Runs int `json:"runs,omitempty"`

	// Timing is when it fires, in the form every kind on the Scheduler shares
	// (core/timing). When set it is the whole answer and Cron / the interval
	// fields above are the old form, read only for records written before it
	// (EffectiveTiming converts them).
	Timing timing.Spec `json:"timing,omitzero"`
	// StopCause / StopNote say why a PAUSED-but-not-broken schedule is at rest,
	// which the bool alone cannot. A schedule that REACHED its objective was
	// stopped by setting Paused and nothing else, so the one outcome an
	// objective exists to produce rendered exactly like a schedule somebody
	// paused by hand — the reason lived only in the run ledger and the log.
	// One of the StoppedBy* causes, with the checker's sentence in StopNote;
	// both cleared on resume. Records written before this read as StoppedByOwner,
	// which is what a paused schedule used to mean. (The BROKEN causes are
	// separate — see BrokenCause — because a broken schedule and a finished one
	// are not the same kind of stop.)
	StopCause string `json:"stop_cause,omitempty"`
	StopNote  string `json:"stop_note,omitempty"`
	// Broken marks a standing agent that has stopped and is being KEPT rather
	// than silently deleted — auto-paused and unscheduled, distinct from a user
	// Pause. BrokenReason records why in words.
	//
	// BrokenCause records which KIND of stop it was, because the two that land
	// here want opposite recoveries: a missing dependency wants a relink, and
	// an objective that went unmet wants more attempts. One bool could only
	// offer the first, so a schedule whose goal was not reached told the owner
	// to re-point it at a live agent that was never the problem. One of the
	// ParkedBy* causes; empty on records written before the split, which read
	// as ParkedByDependency (the only thing that used to park one).
	Broken       bool      `json:"broken,omitempty"`
	BrokenReason string    `json:"broken_reason,omitempty"`
	BrokenCause  string    `json:"broken_cause,omitempty"`
	Created      time.Time `json:"created"`
	NextRun      time.Time `json:"next_run,omitempty"`     // display: next scheduled fire
	SchedulerID  string    `json:"scheduler_id,omitempty"` // current recurring task id (for cancel-and-replace)
	// Report target — the channel agent + session this standing agent was
	// created from, so each run's result posts back where the user is watching
	// (parallels EventMonitor's WakeAgent/WakeSession). Empty on legacy records;
	// the reporter then falls back to the target agent's channel home thread.
	ReportAgentID   string `json:"report_agent_id,omitempty"`
	ReportSessionID string `json:"report_session_id,omitempty"`
	// Surface was where the run reported, as EventMonitor.Surface. No longer
	// read: every run reports into its agent's cortex, linking
	// ReportSessionID. Kept so records and bundles made before still decode.
	Surface string `json:"surface,omitempty"`
	// DispatchedBy carries the live dispatch chain when this record is a
	// TRANSIENT one built for a runtime dispatch (RunDelegation) rather than a
	// stored schedule — the agent that delegated, and whoever delegated to it.
	// The runner hands it to the sub-run so the delegate can reach the channels
	// its delegator reaches (see orchestrate.channelsAccessibleToAgent).
	//
	// Deliberately NOT the same thing as ReportAgentID: that names where a run
	// REPORTS, which every stored schedule has, and treating it as an authority
	// grant would silently widen every scheduled agent's channel reach to its
	// creator's channels. A real (saved) standing agent leaves this empty.
	DispatchedBy []string `json:"dispatched_by,omitempty"`

	// Objective (docs/design/loop-objectives.md). Until is what must be TRUE for this
	// schedule to be finished, in the owner's own words; empty is an ordinary
	// standing agent, which runs its cron and never asks whether it is done.
	// With it set, every fire is judged from what it actually did, a met
	// objective PAUSES the schedule, and one that runs out of attempts is
	// marked broken with the reason — visible, resumable, not firing.
	//
	// UnmetCount is attempts spent in the CURRENT allowance, not a lifetime
	// count: ClearStandingAgentBroken resets it, so an owner who fixes what a
	// stall named gets a fresh allowance rather than one fire and the same
	// refusal. (The recurring path measures the same thing against its own
	// FireCount, which a standing agent does not have.)
	Until       string             `json:"until,omitempty"`
	MaxAttempts int                `json:"max_attempts,omitempty"`
	UnmetCount  int                `json:"unmet_count,omitempty"`
	Attempts    []ObjectiveAttempt `json:"attempts,omitempty"`

	// Pacing (docs/design/objective-pacing.md): when an attempt could not finish
	// because it was WAITING on something, it may say when the next one should
	// happen. Consumed by ScheduleStandingAgent, which is where the next fire
	// is armed.
	//
	// Unlike the recurring path there is nothing to MOVE here: a standing
	// agent's successor does not exist while the fire runs (the re-arm is
	// deferred and re-reads this record afterwards), so the ask only has to be
	// written down where the re-arm will find it.
	NextAttemptAt  time.Time `json:"next_attempt_at,omitempty"`
	NextAttemptWhy string    `json:"next_attempt_why,omitempty"`

	// ConsecutiveFailures counts runs that errored back to back, and backs the
	// next one off (apps/orchestrate/failure_backoff.go). Named the way
	// EventMonitor already names the same idea. Reset by the first run that
	// works. The app owns the policy; this is only where the count lives.
	ConsecutiveFailures int `json:"consecutive_failures,omitempty"`
}

// StandingRunResult is what a registered runner reports for one run.
type StandingRunResult struct {
	Status    RunStatus
	Summary   string
	Raw       string
	Artifacts []RunArtifact
	Err       string
	// Steps is the run's tool trace, and the reason it is here is that there was
	// nowhere to put it: a standing fire recorded its text and nothing about what
	// it DID, while every other scheduled surface recorded both. So the one kind
	// of run nobody watches happen — it fires at 5am with the tab closed — was
	// also the only one whose record could not answer "did it actually call
	// anything, and what came back".
	Steps []RunStep

	// Prompt is what the run's prompt was made of. Same reason as Steps: the
	// one kind of run nobody watches happen is the one whose record has to
	// answer every question about it afterwards, and "was this turn's prompt
	// about to overflow the window?" is one of them.
	Prompt PromptDigest

	// How the run went, copied to its RunRecord (see RunRecord.Rounds).
	Rounds     int
	RoundLimit int
	CutShort   string
}

// StandingRunnerFunc executes one run of a standing agent. Provided by an
// agent-aware package via RegisterStandingRunner.
type StandingRunnerFunc func(ctx context.Context, sa StandingAgent) StandingRunResult

// standingRunPayload is the scheduler payload for a standing.run task.
type standingRunPayload struct {
	Owner   string `json:"owner"`
	Name    string `json:"name"`
	Trigger string `json:"trigger"` // "schedule" (recurring) | "manual" (run-now)
}

var (
	standingRunner    StandingRunnerFunc
	standingEscalator func(RunRecord)
	standingReporter  func(context.Context, StandingAgent, RunRecord)
	standingMu        sync.RWMutex
	standingStarted   bool
)

// AgentNamerFunc lists one user's agents as picker options, most useful first.
//
// Options rather than names, because every caller of this is building a
// control: the Value is what gets stored and the Label is what a person reads,
// and a list of bare ids would make each caller re-derive the second from the
// first, differently.
type AgentNamerFunc func(user string) []ui.SelectOption

var agentNamer AgentNamerFunc

// RegisterAgentNamer installs the agent-listing closure. Call once at startup
// from the agent-aware package (orchestrate).
//
// The seam exists for the reason the runner above it does: core cannot reach
// AgentRecord, and the apps that need to OFFER a choice of agent — a knowledge
// collection picking a curator, an admin naming a publish destination's agent —
// are not agent-aware either. Without it each of them falls back to a free-text
// box, which is how a config field ends up holding a name nobody ever checked.
func RegisterAgentNamer(fn AgentNamerFunc) {
	standingMu.Lock()
	agentNamer = fn
	standingMu.Unlock()
}

// AgentNameOptions lists the agents a user can pick from, or nothing at all
// when no agent-aware package has registered.
//
// Returning empty rather than erroring is what lets a caller use this without
// branching: a picker built from no options is a picker with no suggestions,
// which is exactly the right degradation for a field that accepts a typed name
// anyway.
func AgentNameOptions(user string) []ui.SelectOption {
	standingMu.RLock()
	fn := agentNamer
	standingMu.RUnlock()
	if fn == nil || strings.TrimSpace(user) == "" {
		return nil
	}
	return fn(user)
}

// RegisterStandingRunner installs the agent-execution closure. Call once at
// startup from the agent-aware package (orchestrate).
func RegisterStandingRunner(fn StandingRunnerFunc) {
	standingMu.Lock()
	standingRunner = fn
	standingMu.Unlock()
}

// RegisterStandingEscalator installs a callback invoked when a run finishes
// with a status other than ok (attention/failed). Optional; nil = log only.
func RegisterStandingEscalator(fn func(RunRecord)) {
	standingMu.Lock()
	standingEscalator = fn
	standingMu.Unlock()
}

// RegisterStandingReporter installs a callback invoked after EVERY standing run
// (ok or not), so the agent-aware layer can post the result back into the
// channel/session the agent was created from. Distinct from the escalator,
// which fires only on non-OK runs for harder attention handling. Optional.
func RegisterStandingReporter(fn func(context.Context, StandingAgent, RunRecord)) {
	standingMu.Lock()
	standingReporter = fn
	standingMu.Unlock()
}

// --- store -------------------------------------------------------------------

func standingKey(owner, name string) string { return owner + ":" + name }

// ScheduleAgentFor, when set, is the agent a schedule may wake in place of
// agentID, with the task text as it should reach that agent. The orchestrate
// app sends a schedule made for a sub-agent to its top-level parent, which
// hands the work on: a sub-agent has no way in of its own, as a channel bound
// to one is its parent's. Applied wherever a standing agent or a monitor is
// saved, so every path that makes or edits one obeys it. Must be idempotent.
var ScheduleAgentFor func(owner, agentID, text string) (string, string)

// SaveStandingAgent upserts a standing-agent definition.
func SaveStandingAgent(db Database, sa StandingAgent) {
	if db == nil || sa.Owner == "" || sa.Name == "" {
		return
	}
	if f := ScheduleAgentFor; f != nil && sa.AgentID != "" {
		sa.AgentID, sa.Mission = f(sa.Owner, sa.AgentID, sa.Mission)
	}
	db.Set(standingAgentsTable, standingKey(sa.Owner, sa.Name), sa)
}

// GetStandingAgent fetches one definition, owner-scoped.
func GetStandingAgent(db Database, owner, name string) (StandingAgent, bool) {
	if db == nil || owner == "" || name == "" {
		return StandingAgent{}, false
	}
	var sa StandingAgent
	if !db.Get(standingAgentsTable, standingKey(owner, name), &sa) {
		return StandingAgent{}, false
	}
	return sa, true
}

// ListStandingAgents returns the owner's standing agents.
func ListStandingAgents(db Database, owner string) []StandingAgent {
	if db == nil || owner == "" {
		return nil
	}
	prefix := owner + ":"
	var out []StandingAgent
	for _, k := range db.Keys(standingAgentsTable) {
		if len(k) < len(prefix) || k[:len(prefix)] != prefix {
			continue
		}
		var sa StandingAgent
		if db.Get(standingAgentsTable, k, &sa) {
			out = append(out, sa)
		}
	}
	return out
}

// DeleteStandingAgent removes a definition and cancels its recurring task.
func DeleteStandingAgent(db Database, owner, name string) {
	if db == nil {
		return
	}
	if sa, ok := GetStandingAgent(db, owner, name); ok && sa.SchedulerID != "" {
		UnscheduleTask(sa.SchedulerID)
	}
	db.Unset(standingAgentsTable, standingKey(owner, name))
	// The task's notes go with the task. They describe work that no longer
	// exists, and a notes row nobody can reach from a record is exactly the
	// orphan the memory audit was built to hunt. Parking is different and does
	// NOT come through here: a parked schedule is kept, and what it had worked
	// out is most of what makes resuming different from starting over.
	SaveOperatingNotes(db, notes.TaskNamespace(notes.TaskSurfaceStanding, owner, name), "")
}

// Why a schedule is parked. Two very different situations used to share one
// Broken bool, so the console could only offer the recovery for one of them: a
// schedule whose GOAL was not reached showed "needs relink" and a picker
// asking the owner to re-point it at a live agent, when the agent was never
// the problem and nothing needed relinking.
//
// The recurring payload stores the same two values; see parkRecurringBroken.
const (
	ParkedByDependency = "dependency" // something it needs is gone — relink it at a live target
	ParkedByObjective  = "objective"  // its goal went unmet for every attempt it had — give it more, or let it stand
)

// Why a schedule that is NOT broken has stopped. Nothing is wrong in either
// case; only one of them is something a person did.
const (
	StoppedByOwner = "owner" // somebody paused it
	StoppedByMet   = "met"   // it reached the goal it was given, which is the point of having one
	StoppedByEnd   = "ended" // it reached the end it was given: its date, or its number of runs
)

// MarkStandingAgentBroken flags a standing agent as no longer usable (its target
// agent was deleted, or another dependency removed), pauses it, and cancels its
// recurring task — but KEEPS the record so the owner can relink or delete it
// deliberately. Idempotent; returns false if the standing agent is missing.
func MarkStandingAgentBroken(db Database, owner, name, reason string) bool {
	return parkStandingAgent(db, owner, name, ParkedByDependency, reason)
}

// MarkStandingAgentStalled parks a schedule whose OBJECTIVE went unmet for
// every attempt it was given. Same stop, different recovery: nothing is
// missing, so the answer is more attempts (Resume, which zeroes UnmetCount) or
// leaving it stopped — never a relink.
func MarkStandingAgentStalled(db Database, owner, name, reason string) bool {
	return parkStandingAgent(db, owner, name, ParkedByObjective, reason)
}

func parkStandingAgent(db Database, owner, name, cause, reason string) bool {
	sa, ok := GetStandingAgent(db, owner, name)
	if !ok {
		return false
	}
	if sa.SchedulerID != "" {
		UnscheduleTask(sa.SchedulerID)
		sa.SchedulerID = ""
	}
	sa.Broken = true
	sa.BrokenReason = reason
	sa.BrokenCause = cause
	sa.Paused = true
	sa.NextRun = time.Time{}
	SaveStandingAgent(db, sa)
	return true
}

// ClearStandingAgentBroken lifts the broken flag once the dependency is restored
// (e.g. a relink to a live agent). It deliberately LEAVES the standing agent
// paused: recovery is never an automatic restart — the owner must explicitly
// Resume it. Returns false if the standing agent is missing.
func ClearStandingAgentBroken(db Database, owner, name string) bool {
	sa, ok := GetStandingAgent(db, owner, name)
	if !ok {
		return false
	}
	sa.Broken = false
	sa.BrokenReason = ""
	sa.BrokenCause = ""
	sa.StopCause = ""
	sa.StopNote = ""
	// A stalled objective gets a FRESH allowance. Without this the resumed
	// schedule stalls again on its first fire and hands the owner — who has
	// just fixed whatever the reason named — the same refusal. The attempt
	// HISTORY is kept: the next fire still reads what the earlier ones tried.
	sa.UnmetCount = 0
	// Paused stays true on purpose — resume is an explicit owner action.
	SaveStandingAgent(db, sa)
	return true
}

// StandingStopCause is why a schedule is at rest, or empty for one that is
// running: a park cause when it is broken, otherwise a StoppedBy* cause. One
// reader so a caller never has to know which of the two flags is set.
func StandingStopCause(sa StandingAgent) string {
	if sa.Broken {
		return StandingParkCause(sa)
	}
	if !sa.Paused {
		return ""
	}
	if c := strings.TrimSpace(sa.StopCause); c != "" {
		return c
	}
	return StoppedByOwner
}

// StandingStopNote is the sentence behind the cause — the checker's reason for
// a met objective, the failure for a park.
func StandingStopNote(sa StandingAgent) string {
	if sa.Broken {
		return sa.BrokenReason
	}
	return sa.StopNote
}

// ParkCauseOf is why a parked schedule is parked, or empty for one that is
// running. Records written before the cause existed carry none and read as a
// dependency, which is the only thing that used to park one.
//
// Takes the two FIELDS rather than a record, and that is deliberate. They sit
// on three different types (a standing agent, a recurring payload, a monitor),
// and the obvious tidy — fold them into one embedded struct — would change what
// every armed schedule decodes to: gob NESTS an embedded struct, and these are
// already stored flat. A shared reader costs nothing; a shared field layout
// would cost a migration on records that are firing.
//
// Slice 2 of docs/design/scheduling-unification.md.
func ParkCauseOf(broken bool, storedCause string) string {
	if !broken {
		return ""
	}
	if c := strings.TrimSpace(storedCause); c != "" {
		return c
	}
	return ParkedByDependency
}

// RelinkFixesIt reports whether re-pointing the schedule at a live target is
// the repair for this park.
//
// One predicate because it is one question, asked at three row builders that
// each used to spell the comparison themselves. A stalled objective is parked
// too, and offering it a picker of live agents describes a problem it does not
// have — it needs attempts, not a new target.
//
// Event monitors answer the same question against their OWN vocabulary
// (MonitorStopBroken), which is richer: a monitor distinguishes "the thing it
// needs is gone" from "everything resolves and the checks keep failing", and
// only the first is a relink. Unifying the two vocabularies means rewriting a
// stored StopReason on every monitor, which is the migration this slice exists
// to avoid.
func RelinkFixesIt(parkCause string) bool {
	return parkCause == ParkedByDependency
}

// StandingParkCause is ParkCauseOf for a standing agent.
func StandingParkCause(sa StandingAgent) string {
	return ParkCauseOf(sa.Broken, sa.BrokenCause)
}

// StandingAgentDependencyError, when set by the orchestrate app at startup,
// returns a non-empty reason if a standing agent can no longer run because its
// target agent was removed. The run handler consults it before firing and marks
// the standing agent broken instead of fail-looping. nil = no check.
var StandingAgentDependencyError func(sa StandingAgent) string

// --- schedule + run ----------------------------------------------------------

// standingRearmGrace is how stale a NextRun must be before the reconciler
// treats a taskless active agent as stranded, rather than one that's just
// mid-fire or mid-create. Comfortably above fire+re-arm latency (milliseconds)
// and below any real schedule cadence.
const standingRearmGrace = 10 * time.Minute

// RearmStrandedStandingAgents reschedules active (non-paused) standing agents
// that have no live scheduler task — the "fired, but the re-arm never
// completed" state that freezes NextRun and silently kills the schedule (a
// restart or panic between task-consumption and reschedule, or a binary that
// predated the deferred re-arm). Each is rescheduled from now, advancing
// NextRun to the next FUTURE occurrence; missed runs are not backfilled.
// Returns the number revived. Safe to call repeatedly: it skips any agent that
// already has a live task or whose next fire is imminent.
func RearmStrandedStandingAgents(db Database) int {
	if db == nil {
		return 0
	}
	// Which schedules currently have a live task queued.
	live := map[string]bool{}
	for _, t := range ListScheduledTasks(standingRunKind) {
		var p standingRunPayload
		if json.Unmarshal(t.Payload, &p) == nil {
			live[standingKey(p.Owner, p.Name)] = true
		}
	}
	now := time.Now()
	revived := 0
	for _, k := range db.Keys(standingAgentsTable) {
		var sa StandingAgent
		if !db.Get(standingAgentsTable, k, &sa) {
			continue
		}
		if sa.Paused || sa.LinkGroup != "" || live[standingKey(sa.Owner, sa.Name)] {
			continue
		}
		// Leave future or only-just-passed fires to the normal path — re-arming
		// there could skip an imminent legitimate fire. Only a NextRun that's
		// zero (never scheduled) or well in the past is genuinely stranded.
		if !sa.NextRun.IsZero() && !sa.NextRun.Before(now.Add(-standingRearmGrace)) {
			continue
		}
		frozen := sa.NextRun
		if err := ScheduleStandingAgent(db, sa); err != nil {
			Log("[standing] re-arm failed for %s/%s: %v", sa.Owner, sa.Name, err)
			continue
		}
		revived++
		Log("[standing] re-armed stranded schedule %s/%s (NextRun was frozen at %s)",
			sa.Owner, sa.Name, frozen.Format(time.RFC3339))
	}
	if revived > 0 {
		Log("[standing] reconciler revived %d stranded schedule(s)", revived)
	}
	return revived
}

// ScheduleStandingAgent (re)schedules the recurring task for a standing
// agent: it cancels any existing task and creates the next cron occurrence,
// storing the new task id and next-run time back on the record. Use on
// create, on resume, and after each fire.
// nextStandingRun computes the next fire time for a standing agent: cron when
// set, otherwise interval (StartAt if it's still in the future, else
// from+interval). Errors when neither schedule is configured.
func nextStandingRun(sa StandingAgent, from time.Time) (time.Time, error) {
	if sa.StartAt.After(from) && (sa.IntervalSeconds > 0 || sa.Timing.Set()) {
		return sa.StartAt, nil
	}
	if spec, ok := sa.EffectiveTiming(); ok {
		return spec.Next(from, rand.Float64)
	}
	if strings.TrimSpace(sa.Cron) != "" {
		return NextCronOccurrence(sa.Cron, from) // a form Timing cannot say: an annual date
	}
	return time.Time{}, fmt.Errorf("standing agent %q has no schedule (set cron or interval)", sa.Name)
}

// EffectiveTiming is when it fires as a timing.Spec: Timing when set, else the
// old Cron / interval fields read into one. False only for an old form a Spec
// cannot say (an annual date), or no schedule at all.
func (sa StandingAgent) EffectiveTiming() (timing.Spec, bool) {
	if sa.Timing.Set() {
		return sa.Timing, true
	}
	if c := strings.TrimSpace(sa.Cron); c != "" {
		return timing.FromCron(c)
	}
	if sa.IntervalSeconds <= 0 {
		return timing.Spec{}, false
	}
	s := timing.Spec{How: timing.HowEvery, EverySeconds: sa.IntervalSeconds}
	if sa.MaxIntervalSeconds > sa.IntervalSeconds {
		s = timing.Spec{How: timing.HowRandomGap, MinGapSeconds: sa.IntervalSeconds, MaxGapSeconds: sa.MaxIntervalSeconds}
	}
	if sa.HasWindow && sa.WindowToMin > sa.WindowFromMin {
		s.HasWindow, s.WindowFrom, s.WindowTo = true, sa.WindowFromMin, sa.WindowToMin
	}
	return s, true
}

// StandingScheduleLabel is a human-readable schedule description for display
// (cron spec, or "every <interval>").
func StandingScheduleLabel(sa StandingAgent) string {
	if sa.LinkGroup != "" {
		return "on its link group's time"
	}
	if spec, ok := sa.EffectiveTiming(); ok {
		return spec.Label()
	}
	if c := strings.TrimSpace(sa.Cron); c != "" {
		return c
	}
	return "(no schedule)"
}

func ScheduleStandingAgent(db Database, sa StandingAgent) error {
	if sa.SchedulerID != "" {
		UnscheduleTask(sa.SchedulerID) // cancel-and-replace
	}
	// A linked schedule runs on its group's time, not its own: nothing is
	// armed, and its own Cron / interval stays as it was for when it leaves.
	if sa.LinkGroup != "" {
		sa.SchedulerID, sa.NextRun = "", time.Time{}
		SaveStandingAgent(db, sa)
		return nil
	}
	// Its stops: a run count reached, or a date the next run would be past.
	// Checked here, where every next run is armed, so it ends the moment it
	// is done rather than showing a next run it will never make.
	spec, hasSpec := sa.EffectiveTiming()
	if hasSpec && spec.MaxRuns > 0 && sa.Runs >= spec.MaxRuns {
		endStandingAgent(db, sa, fmt.Sprintf("ran %d times, as it was set to", sa.Runs))
		return nil
	}
	// Compute the next fire in the owner's zone so a cron like "daily 08:00"
	// means 08:00 for them, not the server. Interval schedules are unaffected
	// (absolute). Falls back to the deployment zone when the owner has none.
	next, err := nextStandingRun(sa, time.Now().In(UserLocation(sa.Owner)))
	if err != nil {
		return err
	}
	// An attempt that asked to come back later wins over the cadence, for this
	// occurrence only. Computed after nextStandingRun rather than instead of it
	// so a schedule that is broken still errors here, where it is reported,
	// rather than silently running on pacing alone.
	//
	// The ask is CONSUMED (cleared) as it is honoured, and the reason outlives
	// it by exactly one occurrence: it explains the run now being armed, and is
	// cleared by the arming after that. A reason that stayed would read as a
	// standing preference, which is what pacing is not.
	if hasSpec && !spec.StopAt.IsZero() && !next.Before(spec.StopAt) {
		endStandingAgent(db, sa, "reached its end date, "+spec.StopAt.Add(-time.Second).Format("Jan 2"))
		return nil
	}
	if !sa.NextAttemptAt.IsZero() && sa.NextAttemptAt.After(time.Now()) {
		next = sa.NextAttemptAt
		sa.NextAttemptAt = time.Time{}
	} else {
		sa.NextAttemptAt = time.Time{}
		sa.NextAttemptWhy = ""
	}
	id, err := ScheduleTask(standingRunKind, standingRunPayload{
		Owner: sa.Owner, Name: sa.Name, Trigger: "schedule",
	}, next)
	if err != nil {
		return err
	}
	sa.SchedulerID = id
	sa.NextRun = next
	SaveStandingAgent(db, sa)
	return nil
}

// endStandingAgent stops a schedule that reached the end it was given. Kept,
// like one that met its goal: it is done, not broken.
func endStandingAgent(db Database, sa StandingAgent, note string) {
	sa.Paused, sa.StopCause, sa.StopNote = true, StoppedByEnd, note
	sa.SchedulerID, sa.NextRun = "", time.Time{}
	SaveStandingAgent(db, sa)
	Log("[standing] %s/%s ended: %s", sa.Owner, sa.Name, note)
}

// RunStandingNow fires a one-off manual run immediately (async, via the
// scheduler loop). It does not disturb the recurring schedule.
func RunStandingNow(db Database, owner, name string) error {
	sa, ok := GetStandingAgent(db, owner, name)
	if !ok {
		return nil
	}
	_, err := ScheduleTask(standingRunKind, standingRunPayload{
		Owner: sa.Owner, Name: sa.Name, Trigger: "manual",
	}, time.Now())
	return err
}

// StartStandingScheduler registers the standing.run handler. Call once at
// startup (idempotent). The handler reads/writes RootDB so its view matches
// the Operator console's. Execution itself is delegated to the registered
// runner.
func StartStandingScheduler() {
	standingMu.Lock()
	if standingStarted {
		standingMu.Unlock()
		return
	}
	standingStarted = true
	standingMu.Unlock()

	// Self-heal stranded schedules. Reconcilers run once when the scheduler
	// loop starts (revives anything that stranded before a restart) and every
	// 30 minutes (revives anything that strands while running). This closes the
	// "active but NextRun frozen, no live task" hole that the per-fire deferred
	// re-arm can't cover, because that hole opens precisely when a fire dies
	// BEFORE its re-arm (restart or panic mid-fire, or an older binary).
	RegisterReconciler("standing_rearm", func(ctx context.Context) error {
		RearmStrandedStandingAgents(RootDB)
		return nil
	})

	RegisterScheduleHandler(standingRunKind, func(ctx context.Context, raw json.RawMessage) {
		var p standingRunPayload
		if err := json.Unmarshal(raw, &p); err != nil {
			Log("[standing] bad payload: %v", err)
			return
		}
		// ALWAYS re-arm the recurring cadence — even if the run panics. The
		// schedule is a self-rescheduling chain: each fire schedules the next.
		// Before this, a panicking run (or its registered runner) died BEFORE
		// the reschedule and left the standing agent "active" but dead forever,
		// needing a manual pause/resume to revive — the exact failure that
		// event monitors (event_monitor.go) and the trigger engine already
		// guard against with a deferred re-arm. Only scheduled fires re-arm; a
		// manual run-now is a one-off. Deferred so it runs no matter how the
		// fire exits; recover() stops one bad run from taking down the
		// scheduler goroutine; the re-read honors a pause/edit/delete that
		// happened during the run.
		if p.Trigger == "schedule" {
			defer func() {
				if r := recover(); r != nil {
					Log("[standing] run %s/%s PANICKED: %v, re-arming next fire anyway", p.Owner, p.Name, r)
				}
				if cur, ok := GetStandingAgent(RootDB, p.Owner, p.Name); ok && !cur.Paused {
					if err := ScheduleStandingAgent(RootDB, cur); err != nil {
						Log("[standing] reschedule failed for %s/%s: %v", p.Owner, p.Name, err)
					}
				}
			}()
		}
		sa, ok := GetStandingAgent(RootDB, p.Owner, p.Name)
		if !ok {
			Log("[standing] no such standing agent %s/%s: dropping task", p.Owner, p.Name)
			return
		}
		if sa.Paused {
			Log("[standing] %s/%s is paused: skipping fire", p.Owner, p.Name)
			return
		}
		// Its own timer, left over from before it was linked: the group's
		// time runs it now.
		if sa.LinkGroup != "" && p.Trigger == "schedule" {
			Log("[standing] %s/%s is linked: its own timer no longer runs it", p.Owner, p.Name)
			return
		}
		// Dependency guard: if the target agent was deleted since the last fire,
		// mark broken (pauses + unschedules) instead of fail-looping. The deferred
		// re-arm re-reads and honors the fresh Paused, so it won't reschedule.
		if StandingAgentDependencyError != nil {
			if reason := StandingAgentDependencyError(sa); reason != "" {
				MarkStandingAgentBroken(RootDB, sa.Owner, sa.Name, reason)
				return
			}
		}
		if p.Trigger == "schedule" {
			sa.Runs++ // counted as it starts, so the re-arm after it sees it
			SaveStandingAgent(RootDB, sa)
		}
		executeStandingRun(ctx, RootDB, sa, p.Trigger)
	})
}

// RunStandingAgentNow fires a standing agent's run immediately, off its normal
// schedule, as a one-off. It backs the console "Run now" action so an agent can
// be exercised on demand. The run is stamped with the "manual" trigger, which
// (unlike "schedule") does NOT re-arm the cadence — the recurring schedule keeps
// firing on its own timer, undisturbed. A paused agent still runs (a manual test
// is explicit intent). Returns an error if no such agent exists; otherwise the
// stored ledger record for the run. trigger, when given, names what ran it in
// the ledger in place of "manual" (a link group's time says "link").
func RunStandingAgentNow(ctx context.Context, db Database, owner, name string, trigger ...string) (RunRecord, error) {
	sa, ok := GetStandingAgent(db, owner, name)
	if !ok {
		return RunRecord{}, fmt.Errorf("no such standing agent")
	}
	how := "manual"
	if len(trigger) > 0 && trigger[0] != "" {
		how = trigger[0]
	}
	return executeStandingRun(ctx, db, sa, how), nil
}

// NextRunFrom is when this schedule's timing next fires after from. Exposed as
// a method so a group of linked schedules, which keeps the same timing fields,
// computes its time by the same rule.
func (sa StandingAgent) NextRunFrom(from time.Time) (time.Time, error) {
	return nextStandingRun(sa, from)
}

// executeStandingRun runs a standing agent via the registered runner and
// records the outcome to the run-ledger. With no runner registered it
// records a non-fatal "attention" entry rather than doing anything. Returns
// the stored ledger record. Factored out of the scheduler handler so it is
// unit-testable without the scheduler loop.
func executeStandingRun(ctx context.Context, db Database, sa StandingAgent, trigger string) RunRecord {
	standingMu.RLock()
	runner := standingRunner
	esc := standingEscalator
	rpt := standingReporter
	standingMu.RUnlock()

	if trigger == "" {
		trigger = "schedule"
	}
	rec := RunRecord{
		Owner:   sa.Owner,
		Agent:   sa.Name,
		Trigger: trigger,
		Brief:   sa.Mission,
		Started: time.Now(),
	}.AboutStanding(sa.Name)

	if runner == nil {
		rec.Status = RunAttention
		rec.Summary = "No standing-agent runner is registered yet; the run could not execute."
		rec.Ended = time.Now()
		rec = RecordRun(db, rec)
		Log("[standing] %s/%s fired but no runner is registered", sa.Owner, sa.Name)
		if esc != nil {
			esc(rec)
		}
		return rec
	}

	res := runner(ctx, sa)
	rec.Status = res.Status
	if rec.Status == "" {
		rec.Status = RunOK
	}
	rec.Summary = res.Summary
	rec.Raw = res.Raw
	rec.Artifacts = res.Artifacts
	rec.Steps = res.Steps
	rec.Prompt = res.Prompt
	rec.Rounds, rec.RoundLimit, rec.CutShort = res.Rounds, res.RoundLimit, res.CutShort
	rec.Err = res.Err
	rec.Ended = time.Now()
	// Captured before RecordRun, which moves BOTH to encrypted side tables and
	// returns a record carrying neither.
	fullOutput, fullSteps := rec.Raw, rec.Steps
	rec = RecordRun(db, rec)

	// Report EVERY run back to the channel/session it was created from. Pass the
	// full output and the tool trace explicitly, for the same reason and by the
	// same mechanism: the returned record no longer carries either.
	//
	// Raw was restored here from the start and Steps was not, so a reporter
	// could say what the run CONCLUDED and never what it DID. The card it
	// writes is the only account of an unattended run, which is exactly where
	// nobody watched the tools go by — and the sibling recurring card has
	// carried its trace all along, so the two surfaces disagreed about the same
	// kind of run.
	if rpt != nil {
		forReport := rec
		forReport.Raw = fullOutput
		forReport.Steps = fullSteps
		rpt(ctx, sa, forReport)
	}

	if rec.Status != RunOK {
		Log("[standing] %s/%s finished with status=%s", sa.Owner, sa.Name, rec.Status)
		if esc != nil {
			esc(rec)
		}
	}
	return rec
}

// TargetsPipeline reports whether this schedule fires a pipeline rather
// than an agent.
func (sa StandingAgent) TargetsPipeline() bool {
	return strings.TrimSpace(sa.PipelineID) != ""
}

// TargetsMachine reports whether this schedule fires a machine.
func (sa StandingAgent) TargetsMachine() bool {
	return strings.TrimSpace(sa.MachineID) != ""
}

// ValidateTarget checks that exactly one target is named.
//
// Both is refused rather than resolved by precedence: a record carrying
// an agent AND a pipeline has one of them silently ignored forever, and
// which one depends on the order of an if. Neither is refused because a
// schedule that fires nothing still fires — it just records an attention
// entry every time, which is a job that exists to fail.
func (sa StandingAgent) ValidateTarget() error {
	var named []string
	if strings.TrimSpace(sa.AgentID) != "" {
		named = append(named, "an agent")
	}
	if strings.TrimSpace(sa.PipelineID) != "" {
		named = append(named, "a pipeline")
	}
	if strings.TrimSpace(sa.MachineID) != "" {
		named = append(named, "a machine")
	}
	switch {
	case len(named) > 1:
		return Error("a schedule names " + strings.Join(named, " and ") + ", it fires ONE of them " +
			"and whichever the runner happened to check first would be the one that ran. Drop the others.")
	case len(named) == 0:
		return Error("a schedule needs something to run: an agent_id, a pipeline_id, or a machine_id")
	}
	return nil
}
