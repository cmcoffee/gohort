// Recurring-task scheduling patterns. The `recurring` tool supports two shapes:
//
//   fixed  — fire every N minutes (the original behavior).
//   random — fire TimesPerDay times at random points inside a daily window
//            [WindowFromMin, WindowToMin] (local time), each at least MinGap
//            apart, re-rolled fresh for each day.
//
// Both shapes accept the same modifiers: an optional daily active window
// (fires outside it are deferred to the next window open), a per-task MaxFires
// cap, and — for random — a minimum gap between fires.
//
// The time-planning math here is pure and deterministic given its rng, so it is
// unit-tested in recurring_pattern_test.go. The stateful reschedule loop that
// drives it lives in scheduled_updates.go.

package orchestrate

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/timing"
)

const (
	RecurringFixed  = "fixed"
	RecurringRandom = "random"
	// RecurringDaily fires at set times of day (AtMinutes), in the owner's
	// zone. "Daily" used to mean every 1440 minutes from whenever the task
	// was made, and a 24h interval with a window to pin the hour drifted with
	// every late fire until it slipped out of the window and skipped a day.
	RecurringDaily = "daily"
)

// RecurringSpec is the validated request the recurring(schedule) tool builds and
// hands to ScheduleOrchestrateUpdate. Struct-first so the pattern modifiers stay
// grouped instead of ballooning the function signature.
type RecurringSpec struct {
	SessionID string
	AgentID   string
	Username  string
	Prompt    string
	Name      string // short label identifying this task on its report card / rail; falls back to the prompt's first line when empty

	Pattern         string // RecurringFixed (default) | RecurringRandom
	IntervalSeconds int    // fixed: gap between fires
	TimesPerDay     int    // random: fires per active window (0 = continuous/unlimited)
	MinGapSeconds   int    // random: minimum spacing between fires
	MaxGapSeconds   int    // random (continuous): maximum spacing; 0 → 2× min
	AtMinutes       []int  // daily: times of day, minutes since local midnight, ascending

	HasWindow     bool // whether the daily active window applies
	WindowFromMin int  // window start, minutes since local midnight
	WindowToMin   int  // window end, minutes since local midnight

	MaxFires int // per-task total cap; 0 = deployment default

	// Until / MaxAttempts make this an objective rather than a cadence — see
	// orchUpdatePayload and docs/design/loop-objectives.md.
	Until       string
	MaxAttempts int

	// Surface was where the fire reported. No longer read: a recurring task
	// reports into its agent's cortex, linking SessionID (console_surface.go).
	// Kept so payloads made before still decode.
	Surface string

	// Carry-over identity, set ONLY by an edit-in-place (handleConsoleRecurringUpdate)
	// so a retime / directive edit preserves the task's history instead of resetting
	// it. Fresh schedules (the recurring tool, console create) leave these zero/empty:
	// FireCount 0 = start of budget, CreatedAt "" = stamp now.
	FireCount int    // fires already consumed (preserves max_fires progress on edit)
	CreatedAt string // original creation time (RFC3339); empty = stamp now
	// UID is the task's own identity (orchUpdatePayload.UID). It travels for
	// the same reason CreatedAt does, and one reason more: anything keyed on it
	// belongs to the task rather than to the schedule, so re-minting it on a
	// retime would orphan what the task had accumulated. Empty = mint one.
	UID string
	// LinkGroup travels for the same reason UID does: it belongs to the TASK,
	// not to its timing, so an edit that dropped it would quietly put a linked
	// task back on its own time.
	LinkGroup string
	// Timing, when set, replaces the pattern fields (core/timing).
	Timing timing.Spec
	// The objective's history travels under the same carry-over rule.
	// Until and MaxAttempts alone would re-arm the goal with a CLEAN
	// record: every verdict the judge had reached would be gone, and the
	// attempt allowance would start over, so a task one attempt from
	// stalling would get an unlimited supply of them by being retimed.
	Attempts     []ObjectiveAttempt
	AttemptsBase int

	// A long-running task's settings (schedule_until.go): back to back, and its
	// budget in hours of work.
	AfterEnd bool
	MaxHours int
	// And what it has done, carried over by an edit like the objective's
	// history: the plan its runs are working, and the hours already worked.
	Plan          *WorkPlan
	WorkedSeconds int
}

// isContinuousRandom reports the unbounded spaced-random shape: pattern=random
// with no times_per_day — fire at random gaps in [MinGap, MaxGap] indefinitely
// rather than N fixed times per window.
func (p orchUpdatePayload) isContinuousRandom() bool {
	return p.Pattern == RecurringRandom && p.TimesPerDay <= 0
}

// effectiveMaxFires resolves a payload's total-fire cap: the per-task MaxFires
// when set and below the deployment ceiling, otherwise the ceiling. A per-task
// value can only LOWER the cap, never raise it past the global guardrail —
// EXCEPT continuous spaced-random, whose whole point is "unlimited times per
// day": there MaxFires>0 is honored verbatim and 0 means no cap (run until
// cancelled). The MinGap floor is the real throttle for that mode.
func (p orchUpdatePayload) effectiveMaxFires() int {
	// MaxFires is now a uniform, pattern-independent rule: >0 means "fire
	// exactly this many times then stop" (an explicit bound); 0 means
	// INDEFINITE — run until cancelled, every pattern (fixed-rate random,
	// continuous, interval, cron alike). The old behavior capped everything
	// except continuous-random at a flat fire count, which silently killed a
	// high-frequency "run forever" task (a 24x/day poster burned the 50-cap in
	// ~2 days). Runaway protection is no longer a fire count — it's the 90-day
	// renewable idle guard in the fire/reschedule path (a task neither doing
	// useful work nor touched by the user for 90 days is reaped). See
	// effectiveMaxFires callers + reschedule().
	if p.MaxFires > 0 {
		return p.MaxFires
	}
	return math.MaxInt32
}

// idleReapDue reports whether the idle guard should cancel this task as of
// `now`: its LastActive — or CreatedAt, for legacy tasks that predate the field
// — is older than idleDays. A non-positive idleDays (guard disabled) or an
// unparseable timestamp returns false, the safe default of keeping the task.
// Pure so the reap decision is unit-testable apart from the fire/DB plumbing.
func (p orchUpdatePayload) idleReapDue(now time.Time, idleDays int) bool {
	if idleDays <= 0 {
		return false
	}
	ref := p.LastActive
	if ref == "" {
		ref = p.CreatedAt
	}
	last, err := time.Parse(time.RFC3339, ref)
	if err != nil {
		return false
	}
	return now.Sub(last) > time.Duration(idleDays)*24*time.Hour
}

// parseHHMM parses "H:MM" / "HH:MM" (24h) into minutes since midnight.
func parseHHMM(s string) (int, error) {
	s = strings.TrimSpace(s)
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, fmt.Errorf("time %q must be HH:MM (24-hour)", s)
	}
	var h, m int
	if _, err := fmt.Sscanf(parts[0], "%d", &h); err != nil {
		return 0, fmt.Errorf("bad hour in %q", s)
	}
	if _, err := fmt.Sscanf(parts[1], "%d", &m); err != nil {
		return 0, fmt.Errorf("bad minute in %q", s)
	}
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, fmt.Errorf("time %q out of range (00:00–23:59)", s)
	}
	return h*60 + m, nil
}

// fmtHHMM renders minutes-since-midnight back to "HH:MM" for labels.
func fmtHHMM(min int) string {
	if min < 0 {
		min = 0
	}
	return fmt.Sprintf("%02d:%02d", (min/60)%24, min%60)
}

// startOfLocalDay returns midnight (local) of t's calendar day.
func startOfLocalDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// nextWindowOpen returns the first instant at/after t that is inside the daily
// window [fromMin, toMin]. If t is already inside, t is returned unchanged; if
// before today's window, today's start; if past it, tomorrow's start. Windows
// are same-day (fromMin < toMin), validated at schedule time.
func nextWindowOpen(now, t time.Time, fromMin, toMin int) time.Time {
	day := startOfLocalDay(t)
	start := day.Add(time.Duration(fromMin) * time.Minute)
	end := day.Add(time.Duration(toMin) * time.Minute)
	if t.Before(start) {
		return start
	}
	if t.Before(end) {
		return t
	}
	// t overshot its day's window, so roll — but roll from NOW, not from t.
	//
	// This is what made a daily task run every other day, and sometimes less.
	// A fire scheduled for 09:00 runs whenever the scheduler reaches it, and
	// anything that delays it past 09:30 — a restart, a busy box, an overdue
	// task caught by the reconciler hours later — puts now+24h past the
	// following day's window too. Rolling from THAT lands on the day after,
	// skipping a window that was still hours in the future when the sum was
	// computed. Every late fire cost a day, and a box that restarts often loses
	// most of them: observed as a daily task with five fires in a month, its
	// next run a clean 09:00 exactly two days after the last one.
	//
	// The first opening after now is the answer that self-corrects instead. A
	// fire that ran late still runs the next morning, and lateness stops
	// compounding. Sub-daily cadences are untouched: when now and t share a day
	// this returns the same instant the old arithmetic did.
	for i := 0; i < 3; i++ {
		open := startOfLocalDay(now).AddDate(0, 0, i).Add(time.Duration(fromMin) * time.Minute)
		if open.After(now) && !open.Before(start) {
			return open
		}
	}
	return start.AddDate(0, 0, 1)
}

// planRandomFireTimes returns n times within [start, end], sorted ascending and
// each at least minGap apart, drawn using randFloat (a source of values in
// [0,1)). It reserves the minimum gaps first, then scatters the remaining slack
// uniformly — guaranteeing spacing without rejection sampling. Errors when the
// window can't hold n fires at the requested spacing.
func planRandomFireTimes(start, end time.Time, n int, minGap time.Duration, randFloat func() float64) ([]time.Time, error) {
	if n <= 0 {
		return nil, errors.New("times_per_day must be >= 1")
	}
	span := end.Sub(start)
	if span <= 0 {
		return nil, errors.New("active window has no room left")
	}
	reserved := time.Duration(n-1) * minGap
	if span < reserved {
		return nil, fmt.Errorf("window %s can't hold %d fires spaced %s apart", span.Round(time.Minute), n, minGap)
	}
	slack := float64(span - reserved)
	offs := make([]float64, n)
	for i := range offs {
		offs[i] = randFloat() * slack
	}
	sort.Float64s(offs)
	out := make([]time.Time, n)
	for i := 0; i < n; i++ {
		d := time.Duration(offs[i]) + time.Duration(i)*minGap
		out[i] = start.Add(d)
	}
	return out, nil
}

// parseFutureTimes decodes RFC3339 strings, keeping only those strictly after
// now, sorted ascending. Malformed entries are skipped.
func parseFutureTimes(raw []string, now time.Time) []time.Time {
	var out []time.Time
	for _, s := range raw {
		if t, err := time.Parse(time.RFC3339, s); err == nil && t.After(now) {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Before(out[j]) })
	return out
}

// formatTimes renders times as RFC3339 for payload storage.
func formatTimes(ts []time.Time) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.Format(time.RFC3339))
	}
	return out
}

// computeNextFire resolves when the schedule should next fire, given the current
// time. For random it also MUTATES p.RemainingToday: it consumes the earliest
// planned time and stores the rest, re-planning a fresh day when the queue is
// empty. Returns an error only when a random plan can't be built (bad window).
func computeNextFire(p *orchUpdatePayload, now time.Time) (time.Time, error) {
	// Linked: the group's time runs it, and its own pattern waits, kept, for
	// when it is unlinked. The tick only keeps the task listed.
	if p.LinkGroup != "" {
		return now.Add(brokenDormantReArm), nil
	}
	if p.Timing.Set() {
		return p.Timing.Next(now, rand.Float64)
	}
	if p.Pattern == RecurringDaily {
		if len(p.AtMinutes) == 0 {
			return time.Time{}, errors.New("a daily task needs at least one time of day")
		}
		return nextDailyFire(p.AtMinutes, now), nil
	}
	if p.Pattern == RecurringRandom {
		if p.isContinuousRandom() {
			return nextSpacedRandomFire(p, now, rand.Float64), nil
		}
		return nextRandomFire(p, now, rand.Float64)
	}
	next := now.Add(time.Duration(p.IntervalSeconds) * time.Second)
	if p.HasWindow {
		next = nextWindowOpen(now, next, p.WindowFromMin, p.WindowToMin)
	}
	return next, nil
}

// nextSpacedRandomFire schedules the next fire a random gap in [MinGap, MaxGap]
// from now, clamped into the daily window when one is set. Count is unbounded —
// the min gap is the throttle. Never errors: with no window it's always a valid
// future time; with a window it defers to the next open.
func nextSpacedRandomFire(p *orchUpdatePayload, now time.Time, randFloat func() float64) time.Time {
	minGap := time.Duration(p.MinGapSeconds) * time.Second
	maxGap := time.Duration(p.MaxGapSeconds) * time.Second
	if maxGap < minGap {
		maxGap = minGap
	}
	gap := minGap + time.Duration(randFloat()*float64(maxGap-minGap))
	next := now.Add(gap)
	if p.HasWindow {
		next = nextWindowOpen(now, next, p.WindowFromMin, p.WindowToMin)
	}
	return next
}

// futureTimes keeps only the times strictly after now. The input is already
// sorted ascending (planRandomFireTimes guarantees it), so the first future
// entry marks the start of the tail.
func futureTimes(ts []time.Time, now time.Time) []time.Time {
	for i, t := range ts {
		if t.After(now) {
			return ts[i:]
		}
	}
	return nil
}

// nextRandomFire pops the next fire from the current day's plan, re-planning the
// next window occurrence when the queue is exhausted. randFloat is injected so
// the logic is testable; production passes rand.Float64.
//
// The day's plan is drawn across the FULL active window [from, to] — the window
// DURATION is the planning variable — and only the fires still ahead of `now`
// are kept. Earlier code planned from `now` to the window end, which (a) crammed
// the whole day's fires into whatever sliver of the window was left when a task
// was created/edited mid-window, skewing the spacing, and (b) ERRORED when that
// sliver couldn't hold TimesPerDay fires — even though ScheduleOrchestrateUpdate
// had already validated the count against the full window. That erroring path is
// what rejected mid-window schedule edits ("can't hold N fires"). Planning the
// full window and dropping the past slots means a task started at 16:30 in a
// 09:00–17:00 window simply gets the fire(s) that happened to fall after 16:30,
// with the same day-wide density — not all N jammed into 30 minutes.
func nextRandomFire(p *orchUpdatePayload, now time.Time, randFloat func() float64) (time.Time, error) {
	future := parseFutureTimes(p.RemainingToday, now)
	if len(future) == 0 {
		planDay := func(day time.Time) ([]time.Time, error) {
			start := day.Add(time.Duration(p.WindowFromMin) * time.Minute)
			end := day.Add(time.Duration(p.WindowToMin) * time.Minute)
			return planRandomFireTimes(start, end, p.TimesPerDay, time.Duration(p.MinGapSeconds)*time.Second, randFloat)
		}
		day := startOfLocalDay(nextWindowOpen(now, now, p.WindowFromMin, p.WindowToMin))
		times, err := planDay(day)
		if err != nil {
			return time.Time{}, err
		}
		future = futureTimes(times, now)
		if len(future) == 0 {
			// Every slot planned for today's window already passed (we're near
			// its close) — roll to tomorrow's full window, all of which is ahead.
			times, err = planDay(day.AddDate(0, 0, 1))
			if err != nil {
				return time.Time{}, err
			}
			future = times
		}
	}
	next := future[0]
	p.RemainingToday = formatTimes(future[1:])
	return next, nil
}

// recurringDetail renders a one-line human summary of a schedule's cadence for
// the Schedules rail, introspect, and the admin describer.
func recurringDetail(p orchUpdatePayload) string {
	if p.Timing.Set() {
		return p.Timing.Label()
	}
	if p.Pattern == RecurringDaily {
		return "daily at " + fmtDailyAt(p.AtMinutes)
	}
	win := ""
	if p.HasWindow {
		win = fmt.Sprintf(" - %s–%s", fmtHHMM(p.WindowFromMin), fmtHHMM(p.WindowToMin))
	}
	if p.Pattern == RecurringRandom {
		if p.isContinuousRandom() {
			return fmt.Sprintf("random - every %d–%dm%s", p.MinGapSeconds/60, effectiveMaxGapMin(p.MinGapSeconds, p.MaxGapSeconds), win)
		}
		gap := ""
		if p.MinGapSeconds > 0 {
			gap = fmt.Sprintf(" (≥%dm apart)", p.MinGapSeconds/60)
		}
		return fmt.Sprintf("random - %d×/day%s%s", p.TimesPerDay, win, gap)
	}
	return fmt.Sprintf("recurring - every %dm%s", p.IntervalSeconds/60, win)
}

// effectiveMaxGapMin returns the continuous-mode max gap in minutes, applying
// the "2× min when unset" default so labels match what the scheduler will use.
func effectiveMaxGapMin(minSec, maxSec int) int {
	if maxSec <= minSec {
		maxSec = minSec * 2
	}
	return maxSec / 60
}

// specCadence renders a RecurringSpec's cadence as a natural phrase for the
// schedule confirmation string ("every 30 min", "at 5 random times per day
// between 09:00 and 17:00, at least 30m apart").
func specCadence(s RecurringSpec) string {
	if s.Pattern == RecurringDaily {
		return "every day at " + fmtDailyAt(s.AtMinutes)
	}
	win := ""
	if s.HasWindow {
		win = fmt.Sprintf(" between %s and %s", fmtHHMM(s.WindowFromMin), fmtHHMM(s.WindowToMin))
	}
	if s.Pattern == RecurringRandom {
		if s.TimesPerDay <= 0 {
			return fmt.Sprintf("at random times %d–%dm apart%s, unlimited per day", s.MinGapSeconds/60, effectiveMaxGapMin(s.MinGapSeconds, s.MaxGapSeconds), win)
		}
		gap := ""
		if s.MinGapSeconds > 0 {
			gap = fmt.Sprintf(", at least %dm apart", s.MinGapSeconds/60)
		}
		return fmt.Sprintf("at %d random time(s) per day%s%s", s.TimesPerDay, win, gap)
	}
	return fmt.Sprintf("every %d min%s", s.IntervalSeconds/60, win)
}

// nextDailyFire is the first of the set times strictly after now, today or
// tomorrow, in now's zone. Worked out from the calendar each time, never from
// the last fire: a fire that runs late (a restart, a busy box) still leaves
// the next one on the hour. Built with time.Date, so a daylight-saving change
// keeps 08:00 at 08:00 rather than shifting it by the hour gained or lost.
func nextDailyFire(at []int, now time.Time) time.Time {
	for d := 0; d <= 1; d++ {
		y, mo, day := now.AddDate(0, 0, d).Date()
		for _, m := range at {
			if t := time.Date(y, mo, day, m/60, m%60, 0, 0, now.Location()); t.After(now) {
				return t
			}
		}
	}
	return now.Add(24 * time.Hour) // unreachable with a non-empty list
}

// parseDailyAt reads "08:00" or "08:00, 18:30" into sorted, de-duplicated
// minutes since midnight.
func parseDailyAt(s string) ([]int, error) {
	seen := map[int]bool{}
	var out []int
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		m, err := parseHHMM(part)
		if err != nil {
			return nil, err
		}
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("daily_at needs at least one time, HH:MM (24-hour), e.g. 08:00 or 08:00,18:00")
	}
	if len(out) > 24 {
		return nil, errors.New("daily_at takes at most 24 times")
	}
	sort.Ints(out)
	return out, nil
}

// fmtDailyAt renders the times for labels and the editor: "08:00, 18:30".
func fmtDailyAt(at []int) string {
	parts := make([]string, 0, len(at))
	for _, m := range at {
		parts = append(parts, fmtHHMM(m))
	}
	return strings.Join(parts, ", ")
}

// recurringTimingFloor holds a recurring task's shared timing to the
// deployment's minimum interval, as the old patterns were: the every interval
// and the shortest random gap.
func recurringTimingFloor(t timing.Spec, min time.Duration) error {
	switch t.How {
	case timing.HowEvery:
		if time.Duration(t.EverySeconds)*time.Second < min {
			return fmt.Errorf("interval too small: minimum %s", min)
		}
	case timing.HowRandomGap:
		if time.Duration(t.MinGapSeconds)*time.Second < min {
			return fmt.Errorf("shortest gap too small: minimum %s", min)
		}
	}
	return nil
}

// recurringTimingOut is a recurring task's timing for the shared dialog:
// Timing when set, otherwise its pattern read into a Spec.
func recurringTimingOut(p orchUpdatePayload) timing.Spec {
	if p.Timing.Set() {
		return p.Timing
	}
	var s timing.Spec
	switch p.Pattern {
	case RecurringDaily:
		s = timing.Spec{How: timing.HowTimes, Times: append([]int(nil), p.AtMinutes...)}
		if len(p.AtMinutes) == 1 {
			s.How = timing.HowDaily
		}
		return s
	case RecurringRandom:
		if p.TimesPerDay > 0 {
			s = timing.Spec{How: timing.HowRandomCount, PerDay: p.TimesPerDay}
		} else {
			s = timing.Spec{How: timing.HowRandomGap, MinGapSeconds: p.MinGapSeconds, MaxGapSeconds: p.MaxGapSeconds}
		}
	default:
		s = timing.Spec{How: timing.HowEvery, EverySeconds: p.IntervalSeconds}
	}
	if p.HasWindow {
		s.HasWindow, s.WindowFrom, s.WindowTo = true, p.WindowFromMin, p.WindowToMin
	}
	return s
}
