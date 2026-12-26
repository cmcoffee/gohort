package orchestrate

// What a scheduled row says about itself beyond "active".
//
// Three records run on a clock and each had grown its own answer to "how is it
// going": a recurring task put its objective in the state cell, a monitor
// appended it to a detail string, and a standing agent said nothing at all. A
// failing streak was invisible on all three until it ended in a park or pushed
// the next fire somewhere nobody chose — leaving a row reading "active", a next
// run hours off its cadence, and nothing joining the two.
//
// One vocabulary now, the same on all three: State is whether it is running,
// Objective is where its goal stands, Failing is whether it is in trouble. The
// labels are built here so the three rows cannot drift into saying the same
// thing three ways again.

import (
	"fmt"
	"reflect"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// scheduleFailingLabel is what a schedule in trouble says on its row. Empty
// while nothing is wrong, so a healthy row gains no line at all.
//
// Both halves matter. The count says whether this is one bad run or six, and
// the time says when to expect the next word — a schedule that has gone quiet
// because it backed off reads nothing like one that has stopped. stopsAt is the
// streak at which this kind of schedule parks itself, 0 where none does.
// scheduleGuardedLabel says a guardrail keeps stopping a task, or "" while it
// is not: "stopped by guardrail "<rule>" 3 times in a row".
func scheduleGuardedLabel(streak int, rule string) string {
	if streak <= 0 {
		return ""
	}
	label := fmt.Sprintf("stopped by a guardrail %d time(s) in a row", streak)
	if rule = strings.TrimSpace(rule); rule != "" {
		label = fmt.Sprintf("stopped by guardrail %q %d time(s) in a row", truncateObs(rule, 80), streak)
	}
	return label
}

func scheduleFailingLabel(streak, stopsAt int, nextAt time.Time, loc *time.Location) string {
	if streak <= 0 {
		return ""
	}
	label := fmt.Sprintf("failed %d time(s) in a row", streak)
	if stopsAt > 0 {
		label += fmt.Sprintf(" (stops at %d)", stopsAt)
	}
	if !nextAt.IsZero() && loc != nil {
		label += ", next try " + nextAt.In(loc).Format("Mon 2006-01-02 15:04")
	}
	return label
}

// parseSchedTime reads a stored RFC3339 stamp, returning the zero time for an
// empty or unparseable one. The recurring payload keeps its next-attempt time
// as a string (it rides a scheduler payload); the standing record keeps a
// time.Time. One reader here rather than a parse at each call site.
func parseSchedTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// monitorNextRun is when a monitor next checks, in the same RFC3339 UTC form
// the other two scheduled kinds report. Empty where there is no next check to
// name: a push-triggered monitor is not on a clock at all, and one that is
// paused or parked has a stored NextCheck left over from before it stopped,
// which would read as a promise it is not going to keep.
func monitorNextRun(m EventMonitor) string {
	if !IsScheduledEventKind(m.Kind) || m.Paused || m.Broken || m.NextCheck.IsZero() {
		return ""
	}
	return m.NextCheck.UTC().Format(time.RFC3339)
}

// monitorNeedsRearm reports whether an edit has to replace the monitor's armed
// check.
//
// A timing change obviously does. An edit that only changed what it watches for
// or what it tells the agent does NOT, and re-arming anyway is not harmless:
// ScheduleEventMonitor computes the next check as now plus the WHOLE interval,
// so a one-word fix to a six-hourly watch would push its next look six hours
// out. Before the editor reached the condition, an interval change was the only
// edit there was, and resetting the clock came free with it.
//
// A record that is not armed re-arms regardless of what changed: a save is a
// chance to repair one that lost its task, and it had no clock to preserve.
func monitorNeedsRearm(before, after EventMonitor) bool {
	if before.IntervalSeconds != after.IntervalSeconds || fmtDailyAt(before.DailyAt) != fmtDailyAt(after.DailyAt) {
		return true
	}
	if before.OnlyDays != after.OnlyDays || before.OnlyWindow != after.OnlyWindow || before.OnlyFrom != after.OnlyFrom || before.OnlyTo != after.OnlyTo {
		return true
	}
	return after.SchedulerID == "" || after.NextCheck.IsZero() || after.NextCheck.Before(time.Now())
}

// standingNeedsRearm is the same judgement for a scheduled agent: its cron or
// its interval moved, or it is not currently armed. A cron schedule re-arms to
// the same instant either way, so this only really spares the interval ones.
func standingNeedsRearm(before, after StandingAgent) bool {
	if before.Cron != after.Cron || before.IntervalSeconds != after.IntervalSeconds || before.MaxIntervalSeconds != after.MaxIntervalSeconds {
		return true
	}
	if before.HasWindow != after.HasWindow || before.WindowFromMin != after.WindowFromMin || before.WindowToMin != after.WindowToMin {
		return true
	}
	if !reflect.DeepEqual(before.Timing, after.Timing) {
		return true
	}
	return after.SchedulerID == "" || after.NextRun.IsZero() || after.NextRun.Before(time.Now())
}

// A schedule's report card: how its recent runs went against the ones before
// them, from the run ledger, with no model call. cardRecent runs are judged
// against up to cardRuns-cardRecent earlier ones.
const (
	cardRecent = 5
	cardRuns   = 20
)

// reportCard is one schedule's card. New means too few runs to judge.
type reportCard struct {
	Runs    []RunRecord // newest first, at most cardRuns
	New     bool
	Sliding bool
	Reasons []string // what slid, when Sliding
}

// reportCardOf judges runs (newest first, finished only). A schedule is
// sliding when 2 or more of its last 5 runs were cut short, when its runs
// needing attention or failing rose by 2 or more against the rate before,
// or when its tool errors per run doubled and reached 3.
func reportCardOf(runs []RunRecord) reportCard {
	if len(runs) > cardRuns {
		runs = runs[:cardRuns]
	}
	c := reportCard{Runs: runs}
	if len(runs) < cardRecent {
		c.New = true
		return c
	}
	recent, earlier := runs[:cardRecent], runs[cardRecent:]
	count := func(rs []RunRecord, f func(RunRecord) bool) (n int) {
		for _, r := range rs {
			if f(r) {
				n++
			}
		}
		return n
	}
	errs := func(rs []RunRecord) (n int) {
		for _, r := range rs {
			n += r.ToolErrors
		}
		return n
	}
	cut := func(r RunRecord) bool { return r.CutShort != "" }
	bad := func(r RunRecord) bool { return r.Status == RunAttention || r.Status == RunFailed }
	if n := count(recent, cut); n >= 2 {
		c.Reasons = append(c.Reasons, fmt.Sprintf("%d of the last %d runs were cut short", n, cardRecent))
	}
	nowBad, before := count(recent, bad), 0.0
	if len(earlier) > 0 {
		before = float64(count(earlier, bad)) * cardRecent / float64(len(earlier))
	}
	if float64(nowBad)-before >= 2 {
		c.Reasons = append(c.Reasons, fmt.Sprintf("%d of the last %d runs needed attention or failed, against about %.0f in %d before",
			nowBad, cardRecent, before, cardRecent))
	}
	nowErr, beforeErr := float64(errs(recent))/cardRecent, 0.0
	if len(earlier) > 0 {
		beforeErr = float64(errs(earlier)) / float64(len(earlier))
	}
	if nowErr >= 3 && nowErr >= 2*beforeErr {
		c.Reasons = append(c.Reasons, fmt.Sprintf("tool errors rose to %.1f a run, from %.1f", nowErr, beforeErr))
	}
	c.Sliding = len(c.Reasons) > 0
	return c
}

// slidingLabel is the line a sliding schedule's row carries; empty otherwise.
func (c reportCard) slidingLabel() string {
	if !c.Sliding {
		return ""
	}
	return "sliding: " + strings.Join(c.Reasons, "; ")
}

// card is a schedule's report card from the request's one read of the
// ledger: a list of schedules refreshes often, and a read per row would
// decode the whole ledger once for every row.
func (ix *standingRunIndex) card(f RunFilter) reportCard {
	var mine []RunRecord
	for _, r := range ix.all() {
		if r.Status != RunRunning && f.Matches(r) {
			if mine = append(mine, r); len(mine) == cardRuns {
				break
			}
		}
	}
	return reportCardOf(mine)
}

// addReportCard gives a live scheduled agent's or recurring task's Scheduler
// row its Report card action, and when it is sliding, says so on the row's
// warning line beside any failing streak or park. It does not raise the
// attention badge, which is read from the schedule records alone.
func addReportCard(m map[string]any, ix *standingRunIndex, f RunFilter) {
	if kind := m["_kind"]; (kind != schedKindStanding && kind != schedKindRecurring) || schedFlag(m, "_done") {
		return
	}
	m["_card"] = true
	if label := ix.card(f).slidingLabel(); label != "" {
		m["_warn"] = true
		m["_warn_why"] = strings.Join(nonBlank([]string{schedStr(m, "_warn_why"), label}), "; ")
	}
}

// noteScheduleSliding leaves one notice in a schedule's report session when
// the run just recorded turned it sliding: judged with and without that run,
// so the notice comes once, when it slides, and not on every run after. It
// also tells the owner of any failure in those runs that no call will fix
// (raiseStuckFailures), which folds into one notice however often it holds.
func noteScheduleSliding(udb Database, owner string, f RunFilter, agentID, sessionID, name string) {
	if udb == nil || agentID == "" {
		return
	}
	runs := finishedRuns(owner, f, cardRuns+1, true)
	if len(runs) > 0 {
		raiseStuckFailures(owner, agentID, name, runs[:min(len(runs), cardRuns)])
	}
	now := reportCardOf(runs)
	if !now.Sliding || reportCardOf(runs[1:]).Sliding {
		return
	}
	if sessionID == "" {
		sessionID = cortexSessionID(agentID)
	}
	why := strings.Join(now.Reasons, "; ")
	Log("[orchestrate/schedule] %s/%s is sliding: %s", owner, name, why)
	appendSessionDiag(udb, agentID, sessionID, "schedule-sliding",
		fmt.Sprintf("Scheduled %q is sliding: %s. Its Report card on the Scheduler shows its recent runs.", name, why))
}

// handleConsoleReportCard is a schedule's report card, for its row's Report
// card action (GET ?id=<the row's _ref>): the verdict, what slid, and one line per
// recent run, newest first.
func (T *OrchestrateApp) handleConsoleReportCard(c *jsonapi.Call) (any, error) {
	f, name, ok := reportCardFilter(c.User, strings.TrimSpace(c.R.URL.Query().Get("id")))
	if !ok {
		return nil, jsonapi.NotFound("no such schedule")
	}
	runs := finishedRuns(c.User, f, cardRuns, true)
	card := reportCardOf(runs)
	verdict := "steady: its last runs went no worse than the ones before"
	switch {
	case card.New:
		verdict = fmt.Sprintf("new: %d run(s) so far, %d needed to judge", len(card.Runs), cardRecent)
	case card.Sliding:
		verdict = card.slidingLabel()
	}
	loc := UserLocation(c.User)
	if loc == nil {
		loc = time.Local
	}
	lines := []string{}
	for _, r := range card.Runs {
		lines = append(lines, reportCardLine(r, loc))
	}
	out := map[string]any{"schedule": name, "verdict": verdict, "runs": lines}
	var repeats []string
	for _, p := range failurePatterns(runs) {
		repeats = append(repeats, p.cardLine())
	}
	if len(repeats) > 0 {
		out["failures that repeat"] = repeats
	}
	return out, nil
}

// reportCardLine is one run on a report card: when, how it ended, rounds of
// its limit, failed calls, and why it was cut short. A run recorded before
// these were kept says so rather than reading as a clean one.
func reportCardLine(r RunRecord, loc *time.Location) string {
	parts := []string{r.Started.In(loc).Format("Jan 2 15:04"), string(r.Status)}
	how := runHowItWent(r)
	if how == nil {
		return strings.Join(append(parts, "(recorded before rounds were kept)"), " - ")
	}
	return strings.Join(append(parts, how...), " - ")
}

// runHowItWent is how a run went, as a report card and list_runs say it:
// rounds of its limit, failed calls, and why it was cut short. Nil for a run
// recorded before these were kept, or one that does not report them.
func runHowItWent(r RunRecord) []string {
	if r.RoundLimit == 0 {
		return nil
	}
	how := []string{fmt.Sprintf("%d of %d rounds", r.Rounds, r.RoundLimit), fmt.Sprintf("%d failed call(s)", r.ToolErrors)}
	if r.CutShort != "" {
		how = append(how, "cut short ("+r.CutShort+")")
	}
	return how
}

// reportCardFilter finds the runs a Scheduler row's _ref names (kind:id: a
// scheduled agent by name, a recurring task by its task id), and the
// schedule's name.
func reportCardFilter(user, ref string) (RunFilter, string, bool) {
	kind, id, _ := strings.Cut(ref, ":")
	switch kind {
	case schedKindStanding:
		name := id
		if _, ok := GetStandingAgent(RootDB, user, name); ok {
			return RunFilter{}.AboutStanding(name), name, true
		}
	case schedKindRecurring:
		for _, rt := range listAgentRecurringTasks(user, "") {
			if rt.TaskID == id {
				return recurringRunFilter(rt.Payload), firstNonEmptyStr(firstLineLabel(rt.Payload.Prompt), recurringName(rt.Payload)), true
			}
		}
	}
	return RunFilter{}, "", false
}
