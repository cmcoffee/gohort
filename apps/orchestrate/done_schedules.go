package orchestrate

// Schedules that finished.
//
// A monitor that saw its condition come true or spent the fires it was given,
// and a scheduled agent that reached its goal or its end, stop on their own
// and nothing is wrong with them. Listed among the running ones they read as
// clutter, and nothing ever cleared them. They are filed under Done on the
// Scheduler instead, and deleted doneExpiry after they finished unless their
// owner keeps them.
//
// A recurring task is different: finishing deletes it, since a task is its
// next scheduled occurrence and there is no record left to file. So the
// moment it finishes leaves a small note of its own (finishedRecurring), and
// the Scheduler lists that under Completed for the same thirty days.
//
// Like the parked sweep beside it (parked_schedules.go), when a schedule was
// first seen done, and whether it is kept, live in side tables, never on the
// schedule: every path that stops one is covered without each remembering to
// stamp it, and nothing stored changes shape.

import (
	"context"
	"net/http"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

const (
	doneSinceTable = "schedule_done_since"
	doneKeptTable  = "schedule_done_kept"
	doneExpiry     = 30 * 24 * time.Hour
	// recurringFinishedTable holds a note per recurring task that finished,
	// keyed like the side tables beside it (parkedKey).
	recurringFinishedTable = "schedule_recurring_finished"
)

// finishedRecurring is what is left of a recurring task that finished: what
// the Scheduler's Completed row says about it.
type finishedRecurring struct {
	Owner   string    `json:"owner"`
	AgentID string    `json:"agent_id"`
	UID     string    `json:"uid"`
	Label   string    `json:"label"`
	Task    string    `json:"task"`
	Cadence string    `json:"cadence"`
	Why     string    `json:"why"`
	Ended   time.Time `json:"ended"`
}

// noteRecurringFinished records that a recurring task finished and why. Every
// way one finishes calls it: its goal met, its fire cap or end reached, an
// idle reap, or a run ending it (finish_schedule). Not a delete by its owner,
// which is a choice rather than an ending, and not a park, which is still a
// task waiting on somebody.
func noteRecurringFinished(p orchUpdatePayload, why string) {
	uid := recurringTaskUID(p)
	if RootDB == nil || strings.TrimSpace(p.Username) == "" || uid == "" {
		return
	}
	label := firstLineLabel(p.Prompt)
	if label == "" {
		label = "recurring task"
	}
	RootDB.Set(recurringFinishedTable, parkedKey(schedKindRecurring, p.Username, uid), finishedRecurring{
		Owner: p.Username, AgentID: p.AgentID, UID: uid, Label: label,
		Task: recurringName(p), Cadence: recurringDetail(p),
		Why: strings.TrimSpace(why), Ended: time.Now(),
	})
}

// listFinishedRecurring is the owner's finished tasks, for one agent or, with
// an empty agentID, all of them. Past the expiry and not kept, they are left
// out here and removed by the sweep.
func listFinishedRecurring(owner, agentID string) []finishedRecurring {
	if RootDB == nil {
		return nil
	}
	prefix := parkedKey(schedKindRecurring, owner, "")
	var out []finishedRecurring
	for _, k := range RootDB.Keys(recurringFinishedTable) {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		var f finishedRecurring
		if !RootDB.Get(recurringFinishedTable, k, &f) || (agentID != "" && f.AgentID != agentID) {
			continue
		}
		if !doneKept(schedKindRecurring, owner, f.UID) && time.Since(f.Ended) > doneExpiry {
			continue
		}
		out = append(out, f)
	}
	return out
}

// finishedRecurringRows are the Completed rows for an owner's finished tasks.
// Read only: the task is gone, so there is nothing to run, pause or edit.
// Keep holds a row past the expiry, and Remove clears it now.
func finishedRecurringRows(owner, agentID string) []map[string]any {
	var out []map[string]any
	for _, f := range listFinishedRecurring(owner, agentID) {
		kept := doneKept(schedKindRecurring, owner, f.UID)
		state := f.Why
		if state == "" {
			state = "✓ done"
		}
		if kept {
			state += " (kept)"
		} else {
			state += " (removed " + f.Ended.Add(doneExpiry).In(UserLocation(owner)).Format("Jan 2") + " unless kept)"
		}
		out = append(out, map[string]any{
			"name":      f.Label,
			"cadence":   f.Cadence,
			"state":     state,
			"_section":  schedSectionDone,
			"_kind":     schedKindRecurring,
			"_finished": true,
			"_done":     true,
			"_id":       f.UID,
			"_uid":      f.UID,
			"_ref":      schedKindRecurring + ":" + f.UID,
			"_agent":    f.AgentID,
			"_task":     f.Task,
			"_keep":     !kept,
			"_unkeep":   kept,
			"_at_rest":  true,
			"ended":     f.Ended.UTC().Format(time.RFC3339),
		})
	}
	return out
}

// handleConsoleFinishedRemove clears a finished task's Completed row now
// (DELETE .../scheduler/finished/remove?id=recurring:<uid>).
func (T *OrchestrateApp) handleConsoleFinishedRemove(c *jsonapi.Call, _ struct{}) (any, error) {
	kind, uid, _ := strings.Cut(strings.TrimSpace(c.R.URL.Query().Get("id")), ":")
	k := parkedKey(schedKindRecurring, c.User, uid)
	var f finishedRecurring
	if kind != schedKindRecurring || uid == "" || RootDB == nil || !RootDB.Get(recurringFinishedTable, k, &f) {
		return nil, jsonapi.NotFound("no finished task by that id")
	}
	RootDB.Unset(recurringFinishedTable, k)
	RootDB.Unset(doneKeptTable, k)
	return jsonapi.Empty(http.StatusNoContent), nil
}

// standingDone reports whether a scheduled agent stopped because it finished:
// it met its goal, or reached the date or number of runs it was given.
func standingDone(sa StandingAgent) bool {
	if sa.Broken || !sa.Paused {
		return false
	}
	c := StandingStopCause(sa)
	return c == StoppedByMet || c == StoppedByEnd
}

// monitorDone reports whether a monitor stopped because it finished: its
// condition came true, or it spent the fires it was created with.
func monitorDone(m EventMonitor) bool {
	if m.Broken || !m.Paused {
		return false
	}
	c := m.StopCause()
	return c == MonitorStopMet || c == MonitorStopFinished
}

// doneSince is when a schedule was first seen done, recording now the first
// time it is asked.
func doneSince(kind, owner, id string) time.Time {
	if RootDB == nil {
		return time.Now()
	}
	var at time.Time
	k := parkedKey(kind, owner, id)
	if RootDB.Get(doneSinceTable, k, &at) && !at.IsZero() {
		return at
	}
	at = time.Now()
	RootDB.Set(doneSinceTable, k, at)
	return at
}

func doneKept(kind, owner, id string) bool {
	if RootDB == nil {
		return false
	}
	var kept bool
	return RootDB.Get(doneKeptTable, parkedKey(kind, owner, id), &kept) && kept
}

func setDoneKept(kind, owner, id string, keep bool) {
	if RootDB == nil {
		return
	}
	if keep {
		RootDB.Set(doneKeptTable, parkedKey(kind, owner, id), true)
		return
	}
	RootDB.Unset(doneKeptTable, parkedKey(kind, owner, id))
}

// doneStateNote is what a done row adds to its state: kept, or when it goes.
func doneStateNote(kind, owner, id string) string {
	if doneKept(kind, owner, id) {
		return " (kept)"
	}
	at := doneSince(kind, owner, id).Add(doneExpiry)
	return " (removed " + at.In(UserLocation(owner)).Format("Jan 2") + " unless kept)"
}

// sweepDoneSchedules deletes schedules that finished more than doneExpiry ago
// and were not kept, and forgets the done time and the keep of any that are
// running again or gone.
func sweepDoneSchedules(owners []string) int {
	if RootDB == nil {
		return 0
	}
	seen := map[string]bool{}
	removed := 0
	expired := func(kind, owner, id string) bool {
		k := parkedKey(kind, owner, id)
		seen[k] = true
		return !doneKept(kind, owner, id) && time.Since(doneSince(kind, owner, id)) > doneExpiry
	}
	forget := func(kind, owner, id string) {
		k := parkedKey(kind, owner, id)
		RootDB.Unset(doneSinceTable, k)
		RootDB.Unset(doneKeptTable, k)
	}
	for _, owner := range owners {
		for _, sa := range ListStandingAgents(RootDB, owner) {
			if !standingDone(sa) || !expired(schedKindStanding, owner, sa.Name) {
				continue
			}
			DeleteStandingAgent(RootDB, owner, sa.Name)
			forget(schedKindStanding, owner, sa.Name)
			Log("[orchestrate/done] deleted scheduled agent %s/%s: finished over %s ago and not kept", owner, sa.Name, doneExpiry)
			removed++
		}
	}
	for _, m := range ListAllEventMonitors(RootDB) {
		if !monitorDone(m) || !expired(schedKindMonitor, m.Owner, m.Name) {
			continue
		}
		DeleteEventMonitor(RootDB, m.Owner, m.Name)
		forget(schedKindMonitor, m.Owner, m.Name)
		Log("[orchestrate/done] deleted monitor %s/%s: finished over %s ago and not kept", m.Owner, m.Name, doneExpiry)
		removed++
	}
	// Finished recurring tasks: their note goes past the expiry, unless kept.
	for _, k := range RootDB.Keys(recurringFinishedTable) {
		var f finishedRecurring
		if !RootDB.Get(recurringFinishedTable, k, &f) {
			continue
		}
		seen[k] = true
		if doneKept(schedKindRecurring, f.Owner, f.UID) || time.Since(f.Ended) <= doneExpiry {
			continue
		}
		RootDB.Unset(recurringFinishedTable, k)
		RootDB.Unset(doneKeptTable, k)
		removed++
	}
	// Anything no longer done (resumed, deleted): forget when it finished
	// and whether it was kept, so finishing again starts a fresh clock.
	for _, table := range []string{doneSinceTable, doneKeptTable} {
		for _, k := range RootDB.Keys(table) {
			if !seen[k] {
				RootDB.Unset(table, k)
			}
		}
	}
	return removed
}

// registerDoneSweep wires the sweep into the scheduler's reconcilers.
func registerDoneSweep() {
	RegisterReconciler("done_schedule_expiry", func(ctx context.Context) error {
		if AuthDB == nil || AuthDB() == nil {
			return nil
		}
		var owners []string
		for _, u := range AuthListUsers(AuthDB()) {
			owners = append(owners, u.Username)
		}
		if n := sweepDoneSchedules(owners); n > 0 {
			Log("[orchestrate/done] removed %d finished schedule(s) past %s", n, doneExpiry)
		}
		return nil
	})
}

// handleConsoleScheduleKeep keeps a finished schedule past the cleanup
// (POST .../keep?id=<kind>:<name>), or lets it go again (.../unkeep).
func (T *OrchestrateApp) handleConsoleScheduleKeep(c *jsonapi.Call, _ struct{}) (any, error) {
	kind, name, _ := strings.Cut(strings.TrimSpace(c.R.URL.Query().Get("id")), ":")
	done := false
	switch kind {
	case schedKindStanding:
		for _, sa := range ListStandingAgents(RootDB, c.User) {
			if sa.Name == name {
				done = standingDone(sa)
			}
		}
	case schedKindMonitor:
		if m, ok := GetEventMonitor(RootDB, c.User, name); ok {
			done = monitorDone(m)
		}
	case schedKindRecurring:
		var f finishedRecurring
		done = RootDB != nil && RootDB.Get(recurringFinishedTable, parkedKey(schedKindRecurring, c.User, name), &f)
	}
	if !done {
		return nil, jsonapi.NotFound("no finished schedule by that name")
	}
	setDoneKept(kind, c.User, name, !strings.HasSuffix(c.R.URL.Path, "/unkeep"))
	return jsonapi.Empty(http.StatusNoContent), nil
}
