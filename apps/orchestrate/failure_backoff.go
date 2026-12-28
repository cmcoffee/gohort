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
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notices"

	"github.com/cmcoffee/gohort/core/textutil"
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
			s = strings.TrimSpace(textutil.HeadBytes(s, n)) + "..."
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

// ---- What the schedule's recent runs show, told to the next one ----
//
// The note above looks one run back. A failure that comes every other run,
// or one a run "fixed" in its notes that came back anyway, never shows in
// one run, and the report card that does see the trend was shown only to
// the owner. So the next run also gets what its last runs show together,
// read from the ledger with no model call: whether the schedule is
// sliding (the report card's own judgement), and each failure that keeps
// coming back, sorted by what the record says caused it.
//
// Sorting is the point. A flaky service and a wrong call fail the same way
// in one run and look nothing alike across twenty: the same call working
// at another time, or an error that is the service's (a timeout, a rate
// limit, a server error), is the service; a call that fails while the tool
// works with other arguments is the caller, and the arguments of each say
// what to change; refused access, or a tool that has not worked once in
// many runs, is setup that no call fixes, so its owner is told. Each kind
// gets a different instruction, since "change how you call it" is the
// wrong advice for a service that is down half the time.

const (
	// patternMinRuns: a failure in this many runs of the window is a pattern.
	patternMinRuns = 3
	// patternNeverRuns: failing in this many runs and working in none is
	// setup, not a call the run can change.
	patternNeverRuns = cardRecent
	// patternsShown caps the note at a few patterns, worst first.
	patternsShown   = 3
	patternArgChars = 200
)

// failKind is what the record says a repeated failure comes from.
type failKind int

const (
	failCall    failKind = iota // how the run calls it
	failService                 // the service is unreliable
	failSetup                   // access or setup: no call fixes it
)

// failPattern is one failure that keeps coming back: one tool (and action)
// failing with one error, across runs.
type failPattern struct {
	tool     string // the tool, with its action when it has one
	err      string // the error as first recorded, one line
	kind     failKind
	why      string // what decided the kind, as the run is told it
	runs     []int  // the runs it failed in, as indexes newest first
	failArgs string // what the newest failing call sent
	workArgs string // what the newest working call of the tool sent, if any
	// notesAt is when the task's notes were last written after it had
	// failed this way, and since how many runs it failed in after that:
	// a fix in the notes that did not hold. Zero when no such write.
	notesAt time.Time
	since   int
}

// raise reports whether the owner should hear of it: setup, or a fix in
// the notes that has not held for 2 runs.
func (p failPattern) raise() bool {
	return p.kind == failSetup || (p.kind == failCall && p.since >= 2)
}

var (
	errIDRE        = regexp.MustCompile(`\b[0-9a-f]*[0-9][0-9a-f]*\b`)
	errServiceRE   = regexp.MustCompile(`\b(?:status|error|http|code)\D{0,4}(?:429|5\d\d)\b|\b(?:429|5\d\d) (?:too many|internal|bad gateway|service|gateway|server)`)
	errAuthRE      = regexp.MustCompile(`\b(?:status|error|http|code)\D{0,4}(?:401|403)\b|\b(?:401|403) (?:unauthori|forbidden)`)
	errServiceWord = []string{"timeout", "timed out", "deadline exceeded", "did not respond", "rate limit", "too many requests",
		"connection reset", "connection refused", "no such host", "temporarily", "unavailable", "unexpected eof", "overloaded",
		"try again later", "bad gateway", "gateway timeout", "internal server error"}
	errAuthWord = []string{"unauthorized", "forbidden", "permission denied", "access denied", "not authorized", "invalid api key",
		"invalid token", "expired token", "token expired", "token has expired", "authentication failed", "invalid credentials"}
)

// recordedErr is a step's error without the advice the framework added to
// it (the text after its first blank line), on one line.
func recordedErr(s string) string {
	if head, _, ok := strings.Cut(strings.TrimSpace(s), "\n\n"); ok && strings.TrimSpace(head) != "" {
		s = head
	}
	return oneLineError(s, lastRunErrorChars)
}

// errKey is what makes two errors the same: lowercase, with ids and other
// long numbers taken out, so the same failure on a different record groups.
// Three-digit numbers stay: they are status codes, and a 401 is not a 503.
func errKey(err string) string {
	return errIDRE.ReplaceAllStringFunc(strings.ToLower(err), func(t string) string {
		if len(t) >= 4 {
			return "#"
		}
		return t
	})
}

func errHas(e string, re *regexp.Regexp, words []string) bool {
	e = strings.ToLower(e)
	if re.MatchString(e) {
		return true
	}
	for _, w := range words {
		if strings.Contains(e, w) {
			return true
		}
	}
	return false
}

// stepLabel is a step's tool, with its action when it has one.
func stepLabel(st RunStep) string {
	var args map[string]any
	_ = json.Unmarshal([]byte(st.Args), &args)
	if a := strings.TrimSpace(StringArg(args, "action")); a != "" {
		return st.Name + " " + a
	}
	return st.Name
}

// failurePatterns finds the failures that keep coming back in runs (newest
// first, with their steps), worst first: each failing in patternMinRuns or
// more of them, and in one of the last cardRecent, so one that has stopped
// is not raised again.
func failurePatterns(runs []RunRecord) []failPattern {
	byKey := map[string]*failPattern{}
	var order []*failPattern
	failedArgs := map[string]map[string]bool{} // pattern key -> args of its failing calls
	worked := map[string]bool{}                // label + args of calls that worked
	workArgs := map[string]string{}            // label -> args of its newest working call
	var notesRuns []int
	for i, r := range runs {
		wroteNotes := false
		for _, st := range r.Steps {
			name := strings.TrimSpace(st.Name)
			if name == "" {
				continue
			}
			label := stepLabel(st)
			if strings.TrimSpace(st.Err) == "" {
				worked[label+"\x00"+st.Args] = true
				if _, ok := workArgs[label]; !ok {
					workArgs[label] = st.Args
				}
				if name == "update_notes" {
					wroteNotes = true
				}
				continue
			}
			e := recordedErr(st.Err)
			key := label + "\x00" + errKey(e)
			p := byKey[key]
			if p == nil {
				p = &failPattern{tool: label, err: e, failArgs: st.Args}
				byKey[key], failedArgs[key] = p, map[string]bool{}
				order = append(order, p)
			}
			failedArgs[key][st.Args] = true
			if n := len(p.runs); n == 0 || p.runs[n-1] != i {
				p.runs = append(p.runs, i)
			}
		}
		if wroteNotes {
			notesRuns = append(notesRuns, i)
		}
	}
	var out []failPattern
	for _, p := range order {
		if len(p.runs) < patternMinRuns || p.runs[0] >= cardRecent {
			continue
		}
		key := p.tool + "\x00" + errKey(p.err)
		sameWorked := false
		for args := range failedArgs[key] {
			if worked[p.tool+"\x00"+args] {
				sameWorked = true
			}
		}
		p.workArgs = workArgs[p.tool]
		switch {
		case errHas(p.err, errAuthRE, errAuthWord):
			p.kind, p.why = failSetup, "the error says access was refused"
		case p.workArgs == "" && len(p.runs) >= patternNeverRuns:
			p.kind, p.why = failSetup, fmt.Sprintf("it has not worked once in the last %d runs", len(runs))
		case errHas(p.err, errServiceRE, errServiceWord):
			p.kind, p.why = failService, "the error is the service's (a timeout, a rate limit or a server error)"
		case sameWorked:
			p.kind, p.why = failService, "the same call worked at another time"
		default:
			p.kind = failCall
			// The newest notes write that came at or after a failure of
			// this kind and was followed by another.
			for _, j := range notesRuns {
				before, after := false, 0
				for _, k := range p.runs {
					if k >= j {
						before = true
					} else {
						after++
					}
				}
				if before && after > 0 {
					p.notesAt, p.since = runs[j].Started, after
					break
				}
			}
		}
		out = append(out, *p)
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].raise() != out[b].raise() {
			return out[a].raise()
		}
		return len(out[a].runs) > len(out[b].runs)
	})
	return out
}

// clipArgs is a call's arguments, short enough to read in a line.
func clipArgs(args string) string {
	args = strings.TrimSpace(args)
	if args == "" || args == "{}" {
		return "no arguments"
	}
	return oneLineError(args, patternArgChars)
}

// line is a pattern as the next run is told it.
func (p failPattern) line(window int, loc *time.Location) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- %s failed with %q in %d of the last %d runs.", p.tool, p.err, len(p.runs), window)
	switch p.kind {
	case failService:
		fmt.Fprintf(&b, " %s, so this is the service being unreliable, not how you call it: if the run needs it, try it once more, then go on without it and say what is missing. Do not change how you call it, and do not write a fix for it in the notes.",
			upperFirst(p.why))
	case failSetup:
		fmt.Fprintf(&b, " %s, so no different call fixes it: do not work around it with other tools or calls. Do the rest of the task and say plainly in your result that %s needs fixing by its owner, who has been told.",
			upperFirst(p.why), p.tool)
	default:
		if p.workArgs != "" {
			fmt.Fprintf(&b, " It worked in other calls, so it is how it is called: a call that failed sent %s; one that worked sent %s. Call it the way that worked, or read the error for what it wants.",
				clipArgs(p.failArgs), clipArgs(p.workArgs))
		} else {
			fmt.Fprintf(&b, " The error is not the service's, so check how it is called: a call that failed sent %s. Read the error for what it wants.", clipArgs(p.failArgs))
		}
		if !p.notesAt.IsZero() {
			fmt.Fprintf(&b, " This task's notes were changed on %s, after it had failed this way, and it has failed the same way in %d run(s) since: what the notes say about it did not fix it. Work out the cause again from the error and correct the notes.",
				p.notesAt.In(loc).Format("Jan 2 15:04"), p.since)
			if p.raise() {
				b.WriteString(" Its owner has been told.")
			}
		}
	}
	return b.String()
}

// cardLine is a pattern as the owner reads it on the report card.
func (p failPattern) cardLine() string {
	kind := "how it is called"
	switch p.kind {
	case failService:
		kind = "the service is unreliable: " + p.why
	case failSetup:
		kind = "needs fixing, no call will: " + p.why
	}
	line := fmt.Sprintf("%s failed with %q in %d run(s) - %s", p.tool, p.err, len(p.runs), kind)
	if p.since > 0 {
		line += fmt.Sprintf("; failed in %d run(s) since its notes were changed", p.since)
	}
	return line
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// finishedRuns is the newest n finished runs f selects, newest first; with
// steps, each is read in full (GetRun) for its tool trace.
func finishedRuns(owner string, f RunFilter, n int, steps bool) []RunRecord {
	f.Limit = 0
	var runs []RunRecord
	for _, r := range ListRuns(RootDB, owner, f) {
		if r.Status == RunRunning {
			continue
		}
		if steps {
			if full, ok := GetRun(RootDB, owner, r.ID); ok {
				r = full
			}
		}
		if runs = append(runs, r); len(runs) == n {
			break
		}
	}
	return runs
}

// runHistoryNote is what the last runs of the schedule f selects show
// together, for its next run: that it is sliding, and the failures that
// keep coming back. "" when neither.
func runHistoryNote(owner string, f RunFilter) string {
	runs := finishedRuns(owner, f, cardRuns, true)
	card := reportCardOf(runs)
	pats := failurePatterns(runs)
	if !card.Sliding && len(pats) == 0 {
		return ""
	}
	loc := UserLocation(owner)
	if loc == nil {
		loc = time.Local
	}
	var b strings.Builder
	b.WriteString("[What this schedule's last runs show, from its run record:")
	if card.Sliding {
		b.WriteString(" it has been going worse lately: " + strings.Join(card.Reasons, "; ") + ".")
	}
	if len(pats) > 0 {
		b.WriteString(" Failures that keep coming back:")
		for i, p := range pats {
			if i == patternsShown {
				fmt.Fprintf(&b, "\n(and %d more)", len(pats)-i)
				break
			}
			b.WriteString("\n" + p.line(len(runs), loc))
		}
	}
	b.WriteString("]")
	return b.String()
}

// raiseStuckFailures tells the owner of each failure in runs that no call
// will fix, or that a fix in the notes did not. Told after every run it
// holds for: notices fold on their title, so a repeat is a count on one
// notice, not a new one.
func raiseStuckFailures(owner, agentID, name string, runs []RunRecord) {
	if orchRef == nil {
		return
	}
	for _, p := range failurePatterns(runs) {
		if !p.raise() {
			continue
		}
		body := fmt.Sprintf("It failed with %q in %d of its last %d runs, and %s. ", p.err, len(p.runs), len(runs), p.why)
		if p.kind == failCall {
			body = fmt.Sprintf("It failed with %q in %d of its last %d runs. Its notes were changed after it failed, and it has failed the same way in %d run(s) since, so the agent has not found the fix. ",
				p.err, len(p.runs), len(runs), p.since)
		}
		body += "Its runs are told to carry on without it. The schedule's Report card on the Scheduler lists its runs."
		Log("[orchestrate/schedule] %s/%s keeps failing at %s: %s", owner, name, p.tool, p.err)
		orchRef.notify(owner, notices.Notice{
			Agent: agentID,
			About: name,
			Kind:  notices.KindStopped,
			Title: fmt.Sprintf("%q keeps failing at %s", name, p.tool),
			Body:  body,
		})
	}
}
