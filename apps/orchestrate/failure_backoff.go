// Backing off a schedule that keeps failing.
//
// The sibling of docs/design/objective-pacing.md and deliberately a DIFFERENT feature:
// pacing is an attempt saying what it is waiting for, and this is the framework
// noticing that nothing is working. One has a reason written by something that
// knew; the other has a streak. They meet only at the end, where both move the
// next occurrence, and they share that machinery rather than growing a second.
//
// The gap: a recurring fire that errors is recorded and re-armed on the same
// cadence, forever. A task whose agent was misconfigured at 09:00 tries again at
// 09:05, and at 09:10, filing a failed run each time, until somebody notices or
// the idle reap takes it ninety days later. These two surfaces had no bound at
// all. Event monitors back off on their own curve (core's notePollFailure): they
// used to park after three failures, which on a one-minute watch was a host
// down for two minutes, and now park only at a limit their owner sets.
//
// An explicit ask always wins. A fire that failed but still said when to come
// back knows something the curve does not.

package orchestrate

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// maxBackoffDoublings caps the curve at 16x the schedule's own cadence. Past
// that the multiplier stops meaning "give it room" and starts meaning "stop",
// which is a decision for the owner rather than for a counter.
const maxBackoffDoublings = 4

// backoffDelay is how far out the next occurrence goes after n consecutive
// failures: double the cadence for the first, quadruple for the second, and so
// on to the cap. Zero for no failures, so the caller can treat "no backoff" and
// "no streak" as the same thing.
//
// Relative to the schedule's own cadence rather than an absolute ladder: five
// minutes is a long wait for a five-minute monitor and no wait at all for a
// daily report, and a curve that cannot tell them apart is wrong for both.
func backoffDelay(base time.Duration, streak int, ceiling time.Duration) time.Duration {
	if streak <= 0 || base <= 0 {
		return 0
	}
	if streak > maxBackoffDoublings {
		streak = maxBackoffDoublings
	}
	delay := base * time.Duration(1<<uint(streak))
	if ceiling > 0 && delay > ceiling {
		delay = ceiling
	}
	return delay
}

// recurringBackoffBase is the cadence a recurring task's backoff multiplies:
// its fixed interval, the minimum gap of a random pattern, or the deployment
// minimum when the payload says neither.
func recurringBackoffBase(p orchUpdatePayload) time.Duration {
	switch {
	case p.IntervalSeconds > 0:
		return time.Duration(p.IntervalSeconds) * time.Second
	case p.MinGapSeconds > 0:
		return time.Duration(p.MinGapSeconds) * time.Second
	}
	return orchUpdateMinInterval()
}

// standingBackoffBase is the same for a standing agent: how long until its next
// run would have been, which is the interval for an interval schedule and the
// gap to the next occurrence for a cron one.
//
// An estimate, not the arming decision — core's nextStandingRun still decides
// where the run actually lands. It only has to be the right ORDER of wait, so
// a daily job backs off in days and a five-minute one in minutes.
func standingBackoffBase(sa StandingAgent, now time.Time) time.Duration {
	if cron := strings.TrimSpace(sa.Cron); cron != "" {
		if next, err := NextCronOccurrence(cron, now); err == nil {
			if d := next.Sub(now); d > 0 {
				return d
			}
		}
	}
	if sa.IntervalSeconds > 0 {
		return time.Duration(sa.IntervalSeconds) * time.Second
	}
	return orchUpdateMinInterval()
}

// waitingForModel is what a run's row says when the model did not answer:
// not the schedule failing, so it runs again at its time.
const waitingForModel = " The model did not answer, so it runs again at its next time."

// recurringFailureNote is what a recurring fire that errored with err does
// to its schedule, and says of it: the model not answering (ModelUnavailable)
// leaves the streak and the next time as they are, as the model coming back
// is all it waits for; anything else counts and backs off.
func recurringFailureNote(err error, p orchUpdatePayload, armed *orchUpdatePayload, armedID string, reArm bool) string {
	if ModelUnavailable(err) {
		return waitingForModel
	}
	return noteRecurringFailure(p, armed, armedID, reArm)
}

// standingFailureNote is recurringFailureNote for a standing agent's run,
// re-reading the record first: the run may have taken minutes, and a pause or
// an edit during it is the owner's word.
func standingFailureNote(err error, sa StandingAgent) string {
	if ModelUnavailable(err) {
		return waitingForModel
	}
	cur, ok := GetStandingAgent(RootDB, sa.Owner, sa.Name)
	if !ok {
		return ""
	}
	note := noteStandingFailure(&cur)
	SaveStandingAgent(RootDB, cur)
	return note
}

// noteRecurringFailure counts this failure and pushes the already-armed
// successor out, returning the sentence the ledger row and the diag carry.
//
// It writes the payload itself rather than leaving it to the tail of the fire:
// the failure paths return early by design, so the tail never runs, and a
// streak that is not persisted is not a streak.
func noteRecurringFailure(p orchUpdatePayload, armed *orchUpdatePayload, armedID string, reArm bool) string {
	if !reArm || armedID == "" {
		return ""
	}
	armed.ConsecutiveFailures = p.ConsecutiveFailures + 1
	ceiling, _ := pacingCeiling(orchUpdateIdleDays())
	delay := backoffDelay(recurringBackoffBase(p), armed.ConsecutiveFailures, ceiling)
	if delay <= 0 {
		UpdateScheduledTaskPayload(armedID, *armed)
		return ""
	}
	at := time.Now().Add(delay)
	// An attempt that said when to come back beats the curve, and has already
	// moved the successor by the time this runs. Leave its time alone; the
	// streak still counts, so a run of failures that each ask for a minute do
	// not escape the bound entirely.
	if armed.NextAttemptAt != "" {
		UpdateScheduledTaskPayload(armedID, *armed)
		return ""
	}
	if !RescheduleTaskAt(armedID, at) {
		Log("[orchestrate/backoff] task %q: next fire already ran, backoff skipped", recurringName(p))
		return ""
	}
	// Same two fields an explicit ask writes, so every surface that explains a
	// next run reads ONE place and does not care which of the two moved it.
	armed.NextAttemptAt = at.UTC().Format(time.RFC3339)
	armed.NextAttemptWhy = fmt.Sprintf("backed off after %d consecutive failure(s)", armed.ConsecutiveFailures)
	UpdateScheduledTaskPayload(armedID, *armed)
	Log("[orchestrate/backoff] task %q failed %d time(s) in a row: next fire moved to %s",
		recurringName(p), armed.ConsecutiveFailures, at.UTC().Format(time.RFC3339))
	return backoffNote(armed.ConsecutiveFailures, at, UserLocation(p.Username))
}

// noteStandingFailure counts this failure on the record and writes the backed-off
// time where the deferred re-arm will find it. The caller saves.
func noteStandingFailure(sa *StandingAgent) string {
	sa.ConsecutiveFailures++
	now := time.Now()
	delay := backoffDelay(standingBackoffBase(*sa, now), sa.ConsecutiveFailures, maxPacingDelay)
	if delay <= 0 || !sa.NextAttemptAt.IsZero() {
		return "" // no curve to apply, or an explicit ask already owns the slot
	}
	at := now.Add(delay)
	sa.NextAttemptAt = at
	sa.NextAttemptWhy = fmt.Sprintf("backed off after %d consecutive failure(s)", sa.ConsecutiveFailures)
	Log("[orchestrate/backoff] standing %s/%s failed %d time(s) in a row: next run moved to %s",
		sa.Owner, sa.Name, sa.ConsecutiveFailures, at.UTC().Format(time.RFC3339))
	return backoffNote(sa.ConsecutiveFailures, at, UserLocation(sa.Owner))
}

// backoffNote is what the owner reads. Both halves matter: the streak says this
// is not a one-off, and the time says when to expect the next word, so a
// schedule that has gone quiet can be told apart from one that has stopped.
func backoffNote(streak int, at time.Time, loc *time.Location) string {
	return fmt.Sprintf(" Failed %d time(s) in a row, so the next run is backed off to %s: fix what the error names and it returns to its normal schedule on the first run that works.",
		streak, at.In(loc).Format("Mon 2006-01-02 15:04"))
}

// ---- How the last run ended, told to the next one ----
//
// A run starts clean. A tool called wrong gets its error and, if it keeps
// failing, a note (tool_failure_advice.go), but only inside that run: the
// next morning's run makes the same call the same way, and a schedule that
// keeps running out of rounds or keeps failing is told nothing about it. The
// failures are on record (the run ledger keeps every run's ending and its
// failed calls) and the Scheduler shows them to the owner; the run itself
// never saw them.
//
// So the next run gets one line, read from the ledger when it starts: how
// the last run ended, and the calls that failed in it. Nothing is stored for
// this and nothing is written automatically. The line is rebuilt from the
// latest run every time, so a clean run is the end of it, and what is worth
// keeping beyond that is the run's to write in its task notes.

// Caps on the line, so a run that failed a dozen different ways still reads
// as one note and not as a log.
const (
	lastRunFailedToolsShown = 4
	lastRunErrorChars       = 160
	lastRunEndingChars      = 240
)

// lastRunNote is the note for a run of the schedule f selects, or "" when
// the last run ended cleanly or there is none. Read from the ledger at start,
// so the run this note is for has not been recorded yet.
func lastRunNote(owner string, f RunFilter) string {
	f.Limit = 3
	for _, r := range ListRuns(RootDB, owner, f) {
		if r.Status == RunRunning {
			continue
		}
		full, ok := GetRun(RootDB, owner, r.ID)
		if !ok {
			return ""
		}
		return lastRunLine(full, UserLocation(owner))
	}
	return ""
}

// doneListNote is what earlier runs of a repeating job did outside gohort,
// newest first: the calls markActed marked, read from the run ledger. A
// job's notes are free text the model keeps and condenses, and condensing
// lost what earlier runs had posted, so runs went back to threads they had
// already answered. This list is kept by the framework. It covers the last
// week, up to 30 entries in about 2,000 characters, and says how many it
// left out. Empty when no earlier run changed anything.
func doneListNote(owner string, f RunFilter, now time.Time) string {
	const (
		window   = 7 * 24 * time.Hour
		maxRuns  = 20
		maxItems = 30
		maxChars = 2000
	)
	f.Limit = maxRuns
	loc := UserLocation(owner)
	if loc == nil {
		loc = time.Local
	}
	var b strings.Builder
	items, more := 0, 0
	for _, r := range ListRuns(RootDB, owner, f) {
		if r.Status == RunRunning {
			continue
		}
		if now.Sub(r.Started) > window {
			break
		}
		full, ok := GetRun(RootDB, owner, r.ID)
		if !ok {
			continue
		}
		for i := len(full.Steps) - 1; i >= 0; i-- {
			if !full.Steps[i].Acted {
				continue
			}
			line := doneLine(full.Steps[i], r.Started.In(loc))
			if items >= maxItems || b.Len()+len(line) > maxChars {
				more++
				continue
			}
			b.WriteString(line)
			items++
		}
	}
	if items == 0 {
		return ""
	}
	out := "[Already done by earlier runs of this task, newest first. Do not repeat these unless the task says to.]\n" + b.String()
	if more > 0 {
		out += fmt.Sprintf("(and %d earlier)\n", more)
	}
	return strings.TrimRight(out, "\n")
}

// doneLine is one entry of the already-done list: when, the tool and its
// action, what it acted on (ids, addresses, names), and the start of any text
// it sent.
func doneLine(st RunStep, when time.Time) string {
	var args map[string]any
	_ = json.Unmarshal([]byte(st.Args), &args)
	name := st.Name
	if a := strings.TrimSpace(StringArg(args, "action")); a != "" {
		name += " " + a
	}
	clip := func(s string, n int) string {
		s = strings.Join(strings.Fields(s), " ")
		if len(s) > n {
			s = strings.TrimSpace(s[:n]) + "..."
		}
		return s
	}
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var targets []string
	for _, k := range keys {
		lk := strings.ToLower(k)
		if !(lk == "id" || lk == "url" || lk == "to" || lk == "channel" || lk == "recipient" || lk == "name" || lk == "path" ||
			strings.HasSuffix(lk, "_id") || strings.HasSuffix(lk, "_name") || strings.HasSuffix(lk, "_url")) {
			continue
		}
		switch v := args[k].(type) {
		case string:
			if v = strings.TrimSpace(v); v != "" {
				targets = append(targets, k+"="+clip(v, 80))
			}
		case float64:
			targets = append(targets, k+"="+strconv.FormatFloat(v, 'f', -1, 64))
		}
	}
	line := "- " + when.Format("Jan 2 15:04") + " " + name
	if len(targets) > 0 {
		line += " (" + strings.Join(targets, ", ") + ")"
	}
	for _, k := range []string{"title", "content", "text", "body", "message", "comment", "subject"} {
		if v := strings.TrimSpace(StringArg(args, k)); v != "" {
			line += ": \"" + clip(v, 100) + "\""
			break
		}
	}
	return line + "\n"
}

// lastRunLine renders the note for one finished run. A run that completed
// with no failed calls has nothing to say.
func lastRunLine(r RunRecord, loc *time.Location) string {
	ending := lastRunEnding(r)
	failed := failedCallsLine(r.Steps)
	if ending == "" && failed == "" {
		return ""
	}
	when := r.Ended
	if when.IsZero() {
		when = r.Started
	}
	var b strings.Builder
	b.WriteString("[How the last run of this schedule went")
	if !when.IsZero() {
		if loc == nil {
			loc = time.UTC
		}
		b.WriteString(" (" + when.In(loc).Format("2006-01-02 15:04") + ")")
	}
	b.WriteString(":")
	if ending != "" {
		b.WriteString(" " + ending)
	}
	if failed != "" {
		b.WriteString(" Calls that failed in it: " + failed + ".")
	}
	b.WriteString(" Do not repeat a failure whose cause you can see. If you work out what went wrong, put the fix in this task's notes so later runs have it.]")
	return b.String()
}

// lastRunEnding says how a run that did not finish cleanly ended, from what
// the ledger recorded. The summary of a flagged run leads with the reason, so
// its start is the part kept.
func lastRunEnding(r RunRecord) string {
	switch r.Status {
	case RunFailed:
		why := oneLineError(firstNonEmpty(r.Err, r.Summary), lastRunEndingChars)
		if why == "" {
			return "it failed."
		}
		return "it failed: " + strings.TrimSuffix(why, ".") + "."
	case RunAttention:
		why := oneLineError(r.Summary, lastRunEndingChars)
		if why == "" {
			return "it was flagged for attention."
		}
		return "it was flagged for attention: " + strings.TrimSuffix(why, ".") + "."
	}
	return ""
}

// failedCallsLine lists the tools whose calls failed, in the order they first
// failed, each with how often and its first error.
func failedCallsLine(steps []RunStep) string {
	type failure struct {
		name  string
		count int
		err   string
	}
	var order []*failure
	byName := map[string]*failure{}
	for _, s := range steps {
		name := strings.TrimSpace(s.Name)
		if name == "" || strings.TrimSpace(s.Err) == "" {
			continue
		}
		f := byName[name]
		if f == nil {
			f = &failure{name: name, err: oneLineError(s.Err, lastRunErrorChars)}
			byName[name] = f
			order = append(order, f)
		}
		f.count++
	}
	if len(order) == 0 {
		return ""
	}
	var parts []string
	for i, f := range order {
		if i == lastRunFailedToolsShown {
			parts = append(parts, fmt.Sprintf("and %d more", len(order)-i))
			break
		}
		part := f.name
		if f.count > 1 {
			part += fmt.Sprintf(" (%d times)", f.count)
		}
		if f.err != "" {
			part += ": " + f.err
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}
