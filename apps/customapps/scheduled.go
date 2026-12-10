// Self-updating custom apps: a scheduled AppAction fires its script unattended on
// a timer and upserts the records it returns, so a dashboard/tracker stays fresh
// while nobody has the page open. This rides entirely on the unified trigger
// engine (core/trigger.go) as target_kind "customapp_action" — NOT a parallel
// scheduler — so a scheduled action shows up in the same admin trigger surface as
// every other standing trigger, survives restart via the persisted trigger store,
// and reuses the exact run-and-upsert path a button click takes
// (runActionAndPersist).
//
// Lifecycle:
//   - reconcile-on-save: SaveAppSpec fires a hook (RegisterAppSpecSavedHook) that
//     diffs an app's actions and creates/updates/removes one trigger per scheduled
//     action. DeleteAppSpec removes them all.
//   - idle pause: a page view stamps last-viewed; a fire whose app hasn't been
//     viewed within MaxIdleDays pauses its own trigger. The next view re-arms it.
//   - review gate: a Disabled app registers no triggers, so an imported app runs
//     nothing unattended before its owner enables it.
package customapps

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/tools/appscript"
)

const (
	targetKindCustomAppAction = "customapp_action"
	lastViewTable             = "customapp_lastview" // owner:slug -> RFC3339 view time
)

// registerScheduling wires the self-update machinery once, from Routes(). It
// registers the trigger dispatcher for our target kind, starts the (idempotent)
// trigger scheduler, and installs the spec-lifecycle hooks that keep triggers in
// sync with each app's scheduled actions.
func (T *CustomApps) registerScheduling() {
	RegisterTriggerAction(targetKindCustomAppAction, func(ctx context.Context, t ScheduledTrigger, _ string) {
		T.dispatchScheduledAction(ctx, t)
	})
	StartTriggerScheduler()
	RegisterAppSpecSavedHook(func(s AppSpec) { T.reconcileAppSchedules(s) })
	RegisterAppSpecDeletedHook(func(owner, slug string) { removeAppTriggers(owner, slug) })
	RegisterAppSpecDeletedHook(T.forgetReports)
}

// schedTriggerName is the stable per-action trigger name (unique per owner).
func schedTriggerName(slug, action string) string {
	return "customapp:" + slug + ":" + action
}

// reconcileAppSchedules brings the owner's standing triggers into agreement with
// this spec's scheduled actions: upsert a trigger for each scheduled action of an
// enabled app, and remove any trigger for an action that lost its schedule, was
// deleted, or whose app is disabled. Idempotent — safe to call on every save.
func (T *CustomApps) reconcileAppSchedules(spec AppSpec) {
	want := map[string]AppAction{}
	if !spec.Disabled {
		for _, a := range spec.Actions {
			if a.Schedule.Scheduled() {
				want[schedTriggerName(spec.Slug, a.Name)] = a
			}
		}
	}
	// Drop triggers for this app that are no longer wanted.
	for _, tr := range ListScheduledTriggers(RootDB, spec.Owner) {
		if tr.TargetKind != targetKindCustomAppAction || tr.TargetID != spec.Slug {
			continue
		}
		if _, keep := want[tr.Name]; !keep {
			DeleteScheduledTrigger(RootDB, spec.Owner, tr.Name)
		}
	}
	// Upsert the wanted ones.
	for name, a := range want {
		secs, cron := T.scheduleCadence(spec, a)
		upsertAppTrigger(spec.Owner, spec.Slug, name, a.Name, secs, cron)
	}
}

// scheduleCadence is when a scheduled action runs: the value of the setting
// its schedule names when that reads (ScheduleFromSetting), else the
// schedule's own interval or cron. A setting is the owner's, as the fire is.
func (T *CustomApps) scheduleCadence(spec AppSpec, a AppAction) (secs int, cron string) {
	secs, cron = a.Schedule.IntervalSeconds, a.Schedule.Cron
	name := strings.TrimSpace(a.Schedule.Setting)
	if name == "" {
		return secs, cron
	}
	v := T.settingsFor(spec, spec.Owner)[name]
	s, c, err := ScheduleFromSetting(v)
	if err != nil {
		Log("[customapps] %s/%s: setting %q does not say when to run (%v): using the schedule's own", spec.Slug, a.Name, name, err)
		return secs, cron
	}
	return s, c
}

// scheduleSettings names the settings that say when one of spec's actions
// runs.
func scheduleSettings(spec AppSpec) map[string]bool {
	out := map[string]bool{}
	for _, a := range spec.Actions {
		if a.Schedule != nil {
			if n := strings.TrimSpace(a.Schedule.Setting); n != "" {
				out[n] = true
			}
		}
	}
	return out
}

// removeAppTriggers deletes every scheduled-action trigger for one app (used when
// the app itself is deleted).
func removeAppTriggers(owner, slug string) {
	for _, tr := range ListScheduledTriggers(RootDB, owner) {
		if tr.TargetKind == targetKindCustomAppAction && tr.TargetID == slug {
			DeleteScheduledTrigger(RootDB, owner, tr.Name)
		}
	}
}

// upsertAppTrigger creates or updates one action's trigger, preserving its live
// scheduling state (SchedulerID/Created/Paused) across edits and only
// (re)scheduling when the cadence changed or nothing is scheduled yet.
func upsertAppTrigger(owner, slug, name, action string, secs int, cron string) {
	if cron != "" {
		secs = 0
	}
	if secs <= 0 && cron == "" {
		// A schedule run by a setting that says nothing usable and has no
		// cadence of its own: there is nothing to fire on.
		DeleteScheduledTrigger(RootDB, owner, name)
		return
	}
	if secs > 0 && secs < MinAppScheduleSeconds {
		secs = MinAppScheduleSeconds
	}
	tr := ScheduledTrigger{
		Name:            name,
		Owner:           owner,
		Gate:            GateAlways,
		Action:          ActionNotify, // unused by our dispatcher; a sane default for the ledger
		IntervalSeconds: secs,
		Cron:            cron,
		TargetKind:      targetKindCustomAppAction,
		TargetID:        slug,
		TargetMeta:      action,
		Created:         time.Now(),
	}
	prev, ok := GetScheduledTrigger(RootDB, owner, name)
	cadenceSame := ok && prev.IntervalSeconds == tr.IntervalSeconds && prev.Cron == tr.Cron
	if ok {
		// Preserve live state so a no-cadence-change save doesn't reset the timer.
		tr.SchedulerID = prev.SchedulerID
		tr.Created = prev.Created
		tr.Paused = prev.Paused
		tr.NextRun = prev.NextRun
		tr.LastFired = prev.LastFired
		tr.RepeatCount = prev.RepeatCount
	}
	SaveScheduledTrigger(RootDB, tr)
	if !cadenceSame || prev.NextRun.IsZero() {
		if err := ScheduleTrigger(RootDB, tr); err != nil {
			Log("[customapps] schedule %q failed: %v", name, err)
		}
	}
}

// dispatchScheduledAction runs one scheduled action's script in the owner's
// sandbox and upserts its records — the unattended twin of a button click. It
// self-heals (deletes its own trigger if the app/action/schedule vanished) and
// self-pauses when the app has gone unviewed past MaxIdleDays.
func (T *CustomApps) dispatchScheduledAction(_ context.Context, t ScheduledTrigger) {
	owner, slug, actName := t.Owner, t.TargetID, t.TargetMeta
	spec, ok := LoadAppSpec(owner, slug)
	if !ok || spec.Disabled {
		DeleteScheduledTrigger(RootDB, owner, t.Name)
		return
	}
	var act *AppAction
	for i := range spec.Actions {
		if spec.Actions[i].Name == actName {
			act = &spec.Actions[i]
			break
		}
	}
	if act == nil || !act.Schedule.Scheduled() {
		DeleteScheduledTrigger(RootDB, owner, t.Name)
		return
	}
	// Idle pause: stop firing for an app nobody looks at. A page view re-arms it.
	if d := act.Schedule.MaxIdleDays; d > 0 {
		if last := appLastViewed(owner, slug); !last.IsZero() &&
			time.Since(last) > time.Duration(d)*24*time.Hour {
			pauseTrigger(owner, t.Name)
			Log("[customapps] %s/%s idle > %dd: pausing self-update", slug, actName, d)
			return
		}
	}

	db := T.recordBase(spec, owner)
	recJSON, _ := json.Marshal(appscript.ReadRecords(db, slug))
	records := string(recJSON)
	args := map[string]any{"records": records}
	T.applySettings(args, spec, owner) // a scheduled fire is the owner's own run
	// Nobody is waiting on a timer's run, so it gets the long limits: it may
	// take as long as its work does, stopped only if it goes quiet.
	res, err := runActionAndPersist(owner, db, db, spec, *act, args, owner, scriptRun{Long: true, Ctx: context.Background()})
	if err != nil {
		Log("[customapps] scheduled action %q/%q failed: %v", slug, actName, err)
		return
	}
	// A poll may fire every 30 seconds: a run that went well is not news in
	// the log. A failure is, above.
	Debug("[customapps] self-update %s/%s: %s (%d saved)", slug, actName, res.Message, res.Saved)
}

// appScheduleStatus summarizes an app's self-update state for the index badge:
// whether it has any scheduled action, whether every one is currently paused,
// and the soonest next run across the active ones.
func appScheduleStatus(owner, slug string) (has, allPaused bool, next time.Time) {
	active := 0
	for _, tr := range ListScheduledTriggers(RootDB, owner) {
		if tr.TargetKind != targetKindCustomAppAction || tr.TargetID != slug {
			continue
		}
		has = true
		if tr.Paused {
			continue
		}
		active++
		if !tr.NextRun.IsZero() && (next.IsZero() || tr.NextRun.Before(next)) {
			next = tr.NextRun
		}
	}
	return has, has && active == 0, next
}

// setAppSchedulesPaused pauses or resumes every scheduled action of one app and
// returns how many triggers changed. Resuming reschedules the next fire.
func setAppSchedulesPaused(owner, slug string, paused bool) int {
	n := 0
	for _, tr := range ListScheduledTriggers(RootDB, owner) {
		if tr.TargetKind != targetKindCustomAppAction || tr.TargetID != slug || tr.Paused == paused {
			continue
		}
		tr.Paused = paused
		SaveScheduledTrigger(RootDB, tr)
		if !paused {
			if err := ScheduleTrigger(RootDB, tr); err != nil {
				Log("[customapps] resume %q failed: %v", tr.Name, err)
			}
		}
		n++
	}
	return n
}

// humanizeNext renders a next-run time as a coarse relative string for the badge.
func humanizeNext(t time.Time) string {
	d := time.Until(t)
	switch {
	case d < 0:
		return "due"
	case d < time.Minute:
		return "in <1m"
	case d < time.Hour:
		return fmt.Sprintf("in %dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("in %dh", int(d.Hours()))
	default:
		return fmt.Sprintf("in %dd", int(d.Hours()/24))
	}
}

// pauseTrigger marks a trigger paused without deleting it; a later page view
// clears the flag and reschedules via reconcileAppSchedules.
func pauseTrigger(owner, name string) {
	if tr, ok := GetScheduledTrigger(RootDB, owner, name); ok && !tr.Paused {
		tr.Paused = true
		SaveScheduledTrigger(RootDB, tr)
	}
}

// touchAppView stamps an app's last-viewed time and re-arms any of its schedules
// that had self-paused from idleness. Called on every page render.
func (T *CustomApps) touchAppView(spec AppSpec) {
	if RootDB == nil {
		return
	}
	RootDB.Set(lastViewTable, spec.Owner+":"+spec.Slug, time.Now().UTC().Format(time.RFC3339))
	// Re-arm any schedule this app self-paused from idleness: clear the flag and
	// reschedule the next fire. Only writes when a paused trigger actually exists.
	for _, tr := range ListScheduledTriggers(RootDB, spec.Owner) {
		if tr.TargetKind != targetKindCustomAppAction || tr.TargetID != spec.Slug || !tr.Paused {
			continue
		}
		tr.Paused = false
		SaveScheduledTrigger(RootDB, tr)
		if err := ScheduleTrigger(RootDB, tr); err != nil {
			Log("[customapps] re-arm %q failed: %v", tr.Name, err)
		}
	}
}

func appLastViewed(owner, slug string) time.Time {
	if RootDB == nil {
		return time.Time{}
	}
	var s string
	if !RootDB.Get(lastViewTable, owner+":"+slug, &s) || strings.TrimSpace(s) == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}
