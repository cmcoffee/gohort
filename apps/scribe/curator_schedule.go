// When the curator runs.
//
// Not on submission. A curator invoked per finding sees one finding, which is
// the same blindness the producer had — it could not tell that three reports
// from one investigation are one section, or that a later finding in the same
// batch supersedes an earlier one. Batching is not an optimization here; it is
// what makes the editorial judgments expressible at all.
//
// So: whichever comes first, a THRESHOLD (enough findings have piled up that
// there is a batch worth reasoning over) or an INTERVAL (a few findings should
// not sit unfiled forever because the threshold never gets reached).
package scribe

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

const (
	tuneCuratorThreshold = "tune_guides_curator_threshold"
	tuneCuratorInterval  = "tune_guides_curator_interval_min"
	tuneCuratorIdleMax   = "tune_guides_curator_idle_max_min"
)

func init() {
	RegisterTunable(TunableSpec{
		App: "/scribe",
		Key: tuneCuratorThreshold, Category: "Scribe",
		Label:  "Guide curator batch threshold",
		Help:   "Run the Guide Curator once this many findings are waiting for a user.",
		Detail: "0 disables threshold firing, leaving only the interval.",
		Kind:   KindInt, Default: 5, Min: 0, Max: 100,
	})
	RegisterTunable(TunableSpec{
		App: "/scribe",
		Key: tuneCuratorInterval, Category: "Scribe",
		Label:  "Guide curator interval (minutes)",
		Help:   "Run the Guide Curator for any user with waiting findings at least this often.",
		Detail: "It fires even if the threshold was never reached. 0 disables interval firing.",
		Kind:   KindInt, Default: 60, Min: 0, Max: 1440,
	})
	RegisterTunable(TunableSpec{
		App: "/scribe",
		Key: tuneCuratorIdleMax, Category: "Scribe",
		Label:  "Guide curator: longest wait for a free model (minutes)",
		Help:   "A new finding is filed the next time the worker model has been free for two minutes, or after this long at the latest.",
		Detail: "0 leaves new findings to the batch threshold and the interval.",
		Kind:   KindInt, Default: 60, Min: 0, Max: 1440,
	})
	// A manual trigger in the admin panel. Present because the two automatic
	// firings are both delayed by design: without this there is no way to see
	// what the curator does with a batch you just produced.
	RegisterMaintenanceFunc("Housekeeping", "guides_curate", "Run the Guide Curator",
		"Drain every user's pending guide findings now, instead of waiting for the batch threshold or interval.",
		func(ctx context.Context) int { return runCuratorForEveryone(ctx) })
}

func curatorThreshold() int { return TuneInt(tuneCuratorThreshold) }
func curatorIdleMax() time.Duration {
	return time.Duration(TuneInt(tuneCuratorIdleMax)) * time.Minute
}
func curatorInterval() time.Duration {
	return time.Duration(TuneInt(tuneCuratorInterval)) * time.Minute
}

// curatorGuard serializes runs per user. Two concurrent runs over one queue
// would both read the same pending findings and both file them — the threshold
// firing and the interval tick landing together is not hypothetical, it is what
// happens the moment a burst of findings arrives near an interval boundary.
var curatorGuard sync.Map // user -> *sync.Mutex

func curatorLock(user string) *sync.Mutex {
	m, _ := curatorGuard.LoadOrStore(user, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// lastCuratorRun tracks per-user interval firing in memory. Deliberately not
// persisted: after a restart the worst case is one extra run, which files the
// same findings it would have filed anyway, and a persisted timestamp would add
// a write on a path whose whole job is to be cheap.
var lastCuratorRun sync.Map // user -> time.Time

// maybeRunCurator fires a run if this user has crossed the threshold. Called
// after a finding is submitted; returns without blocking the submitter.
func (T *Scribe) maybeRunCurator(user string) {
	n := curatorThreshold()
	if n <= 0 {
		return
	}
	udb := UserDB(T.DB, user)
	if udb == nil || len(udb.Keys(findingsTable)) < n {
		return
	}
	go T.runCuratorGuarded(AppContext(), user, "threshold")
}

// runCuratorGuarded runs the curator for one user under that user's lock, and
// swallows the "nothing pending" case so callers can fire freely.
//
// A call while a run is in flight asks it to go again when it ends. The run
// read its batch when it started, so a finding filed during it would
// otherwise sit until the next threshold or interval: for a guide that
// curates as findings arrive, that is up to an hour.
func (T *Scribe) runCuratorGuarded(ctx context.Context, user, why string) {
	mu := curatorLock(user)
	for {
		if !mu.TryLock() {
			curatorAgain.Store(user, true)
			return
		}
		curatorAgain.Delete(user)
		run, err := T.RunCurator(ctx, user)
		lastCuratorRun.Store(user, time.Now())
		switch {
		case err != nil:
			Log("[guides.curator] %s run for %q failed: %v", why, user, err)
		case run.ID == "":
			// Nothing was pending. Not worth a log line — the interval sweep hits
			// this for every user with an empty queue.
		default:
			T.notifyDigest(user, run)
		}
		mu.Unlock()
		if _, again := curatorAgain.Load(user); !again || ctx.Err() != nil {
			return
		}
		why = "again"
	}
}

// nextCuratorSweep is when the interval sweep next looks at the queues, for
// the Curator window to say when what is waiting gets filed on its own.
var nextCuratorSweep atomic.Value // time.Time

// curatorWhen is when the findings waiting for user are filed without anyone
// pressing Curate now, said as the Curator window says it; "" when nothing
// is waiting. The window offered Curate now and said only "on a timer", which
// read as a queue that waits for the button.
func curatorWhen(udb Database, user string, pending int, now time.Time) string {
	if pending <= 0 || udb == nil {
		return ""
	}
	n, every := curatorThreshold(), curatorInterval()
	more := ""
	if n > pending {
		more = fmt.Sprintf(", or as soon as %d are waiting", n)
	}
	if heldAndNothingNew(udb, now) {
		return "The last run held these: no document fits them yet. They are offered again when a new finding comes in, or in a day."
	}
	// Waiting for the model to be free: by the latest it will wait.
	if latest, ok := curateIdleLatest(user); ok {
		return fmt.Sprintf("Filed on its own the next time the model is free, by %s at the latest. Curate now files them straight away.", latest.Format("15:04"))
	}
	if every <= 0 {
		if n <= 0 {
			return "Filing on its own is switched off (Admin > Tuning, Scribe): Curate now files them."
		}
		return fmt.Sprintf("Filed on its own once %d are waiting.", n)
	}
	at, _ := nextCuratorSweep.Load().(time.Time)
	if at.IsZero() || at.Before(now) {
		at = now.Add(every)
	}
	// The sweep passes over a user it ran for less than an interval ago.
	if last, ok := lastCuratorRun.Load(user); ok {
		if t, isTime := last.(time.Time); isTime && at.Sub(t) < every {
			at = at.Add(every)
		}
	}
	return fmt.Sprintf("Filed on its own by about %s%s. Curate now files them straight away.", at.Format("15:04"), more)
}

// curatorAgain marks a user whose findings arrived while a run was in flight.
var curatorAgain sync.Map // user -> true

// curateSettle is how long curateSoon waits after the latest finding before it
// runs: a burst from one investigation is curated as one batch, which is what
// lets the curator see that three reports are one section.
var curateSettle = 30 * time.Second

// curateSettleMax bounds how long new findings can push the run back, so an
// agent reporting steadily still has its findings curated.
var curateSettleMax = 5 * time.Minute

var (
	curateSoonMu     sync.Mutex
	curateSoonTimers = map[string]*time.Timer{}
	curateSoonFirst  = map[string]time.Time{} // when the waiting batch began
)

// curateSoon runs the curator for user once findings stop arriving for
// curateSettle: each new finding pushes the run back, but never past
// curateSettleMax from the first one waiting.
func (T *Scribe) curateSoon(user string) {
	curateSoonMu.Lock()
	defer curateSoonMu.Unlock()
	first, waiting := curateSoonFirst[user]
	if !waiting {
		first = time.Now()
		curateSoonFirst[user] = first
	}
	wait := curateSettle
	if left := curateSettleMax - time.Since(first); left < wait {
		wait = left
	}
	if wait < 0 {
		wait = 0
	}
	if t, ok := curateSoonTimers[user]; ok {
		t.Stop()
	}
	curateSoonTimers[user] = time.AfterFunc(wait, func() {
		curateSoonMu.Lock()
		delete(curateSoonTimers, user)
		delete(curateSoonFirst, user)
		curateSoonMu.Unlock()
		T.runCuratorGuarded(AppContext(), user, "on report")
	})
}

// The wait for a free model. A finding with no document that asked to be
// curated on arrival waited for the hourly sweep, or for enough to pile up,
// and sat in Waiting for most of an hour while the GPU was often idle. Now it
// is filed the first time the worker model has been free for curateIdleQuiet,
// and after curatorIdleMax at the latest. An investigation reports its
// findings while it keeps the model busy, so they land as one batch.
// Variables so a test can shorten them.
var (
	curateIdleQuiet = 2 * time.Minute
	curateIdleTick  = 15 * time.Second
	curateIdleMu    sync.Mutex
	curateIdleSince = map[string]time.Time{} // user -> when their wait began
	// curateModelFree says whether the worker model has been free for quiet.
	curateModelFree = func(quiet time.Duration) bool { return !ModelInUse(WORKER, quiet) }
	curateIdleCap   = curatorIdleMax
)

// curateWhenFree starts the wait for user, unless one is already going: the
// finding joins the batch that wait will run.
func (T *Scribe) curateWhenFree(user string) {
	max := curateIdleCap()
	if max <= 0 {
		return
	}
	curateIdleMu.Lock()
	if _, waiting := curateIdleSince[user]; waiting {
		curateIdleMu.Unlock()
		return
	}
	began := time.Now()
	curateIdleSince[user] = began
	curateIdleMu.Unlock()
	go func() {
		ctx := AppContext()
		// One tick before the first look, so findings reported together
		// land in one batch even on a model nobody else is using.
		for {
			select {
			case <-ctx.Done():
				curateIdleMu.Lock()
				delete(curateIdleSince, user)
				curateIdleMu.Unlock()
				return
			case <-time.After(curateIdleTick):
			}
			if time.Since(began) >= max || curateModelFree(curateIdleQuiet) {
				break
			}
		}
		curateIdleMu.Lock()
		delete(curateIdleSince, user)
		curateIdleMu.Unlock()
		T.runCuratorGuarded(ctx, user, "model free")
	}()
}

// curateIdleLatest is when the wait for user runs at the latest, while one
// is going.
func curateIdleLatest(user string) (time.Time, bool) {
	curateIdleMu.Lock()
	defer curateIdleMu.Unlock()
	began, ok := curateIdleSince[user]
	if !ok {
		return time.Time{}, false
	}
	return began.Add(curateIdleCap()), true
}

// startCuratorLoop begins the interval sweep. Called once from Routes.
func (T *Scribe) startCuratorLoop() {
	go func() {
		// A short initial delay so a restart does not run the curator before
		// the rest of the app (orchestrate, the agent registry) is up.
		time.Sleep(30 * time.Second)
		for {
			every := curatorInterval()
			if every <= 0 {
				// Interval firing disabled — keep the loop alive at a slow
				// poll so re-enabling the tunable takes effect without a
				// restart.
				time.Sleep(10 * time.Minute)
				continue
			}
			T.sweepCurator(AppContext())
			nextCuratorSweep.Store(time.Now().Add(every))
			time.Sleep(every)
		}
	}()
}

// sweepCurator runs the curator for every user whose queue has waited longer
// than the interval.
func (T *Scribe) sweepCurator(ctx context.Context) {
	every := curatorInterval()
	if every <= 0 || T.DB == nil {
		return
	}
	for _, u := range AuthListUsers(AuthDB()) {
		user := u.Username
		if user == "" {
			continue
		}
		udb := UserDB(T.DB, user)
		if udb == nil || len(udb.Keys(findingsTable)) == 0 {
			continue
		}
		// What is waiting was all held last time, and nothing new came: it
		// would only be held again (heldAndNothingNew).
		if heldAndNothingNew(udb, time.Now()) {
			continue
		}
		if last, ok := lastCuratorRun.Load(user); ok {
			if t, isTime := last.(time.Time); isTime && time.Since(t) < every {
				continue
			}
		}
		T.runCuratorGuarded(ctx, user, "interval")
	}
}

// runCuratorForEveryone drains every user's queue now, ignoring the interval.
// Returns how many runs produced entries, for the maintenance panel.
func runCuratorForEveryone(ctx context.Context) int {
	app, ok := FindAgent("guides")
	if !ok {
		return 0
	}
	g, ok := app.(*Scribe)
	if !ok || g.DB == nil {
		return 0
	}
	ran := 0
	for _, u := range AuthListUsers(AuthDB()) {
		// Stopped: no further user is started. Each would only open a run
		// that fails at once on the cancelled context and leaves a failed
		// record behind.
		if ctx.Err() != nil {
			ReportMaintenanceOutcome(ctx, fmt.Sprintf("stopped after %d run(s); the rest stay queued", ran))
			break
		}
		if u.Username == "" {
			continue
		}
		before := len(g.pendingKeys(u.Username))
		if before == 0 {
			continue
		}
		g.runCuratorGuarded(ctx, u.Username, "manual")
		ran++
	}
	return ran
}

// heldRecheckEvery is how long findings the curator held wait before the
// sweep offers them again, with nothing new beside them: a guide they fit may
// have been made since.
const heldRecheckEvery = 24 * time.Hour

// heldAndNothingNew reports whether every finding waiting in udb was held by
// the curator's latest finished run, under heldRecheckEvery ago: a run now
// would hold them again, as it did hourly for two findings no guide fit. A
// finding filed since, a run that failed, or a day gone by is a reason to
// run.
func heldAndNothingNew(udb Database, now time.Time) bool {
	pending := udb.Keys(findingsTable)
	if len(pending) == 0 {
		return false
	}
	for _, r := range listCuratorRuns(udb) {
		if r.Error != "" || r.Finished == "" {
			continue
		}
		finished, err := time.Parse(time.RFC3339, r.Finished)
		if err != nil || now.Sub(finished) > heldRecheckEvery {
			return false
		}
		// Every decision but a hold takes its finding out of the queue
		// (curatorSession.record), so one still waiting with an entry in the
		// run was held by it.
		held := map[string]bool{}
		for _, e := range r.Entries {
			held[e.FindingID] = true
		}
		for _, id := range pending {
			if !held[id] {
				return false
			}
		}
		return true
	}
	return false
}

// pendingKeys is the cheap queue-depth probe used by the sweep and the
// maintenance runner.
func (T *Scribe) pendingKeys(user string) []string {
	udb := UserDB(T.DB, user)
	if udb == nil {
		return nil
	}
	return udb.Keys(findingsTable)
}

// notifyDigest tells the user a run happened, but only when it did something
// they would want to know about. A run that filed two findings into an existing
// guide is routine; one that CREATED a guide or flagged a contradiction made a
// claim a human should see, and those are the two cases the spec singles out.
//
// Routine runs are still in the digest list — this is about what interrupts
// someone, not about what is recorded.
func (T *Scribe) notifyDigest(user string, run CuratorRun) {
	counts := run.Counts()
	created, flagged := counts[OutcomeCreated], counts[OutcomeContradiction]
	if created == 0 && flagged == 0 {
		return
	}
	var msg string
	switch {
	case created > 0 && flagged > 0:
		msg = "The Guide Curator created a guide and flagged " + itoa(flagged) + " contradiction(s) for you to look at."
	case created > 0:
		msg = "The Guide Curator created a new guide from findings that fit nowhere existing."
	default:
		msg = "The Guide Curator flagged " + itoa(flagged) + " contradiction(s) between new findings and your guides."
	}
	NotifyUser(user, "Scribe", msg)
}
