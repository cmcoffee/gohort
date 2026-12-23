// Detaching a call whose tool is not a registered ChatTool.
//
// The detach decision, the notice the model gets back and the whole lifecycle
// were written once, inside ChatToolToAgentToolDefWithSession, and read off the
// ChatTool interfaces — ExpectedDuration, Preflight, TypicalDuration and the
// rest. That covers every tool in tools/, and misses the ones an app builds by
// hand as an AgentToolDef: the fleet's `agents` surface among them, which is
// the single longest-running call the framework has and the one most likely to
// leave a texted conversation silent while a sub-agent thinks.
//
// So the policy is expressed as DATA here, and both paths run the same code.
// The alternative — a second implementation for hand-built tools — is how one
// of them quietly stops claiming its detach slot, or stops running preflight,
// and nobody notices until a set of pictures arrives twice.
package core

import (
	"context"
	"strings"
	"sync"
	"time"
)

// DetachPolicy is everything the framework needs to know to decide whether a
// call detaches, and what to do with it once it has. Each field mirrors one of
// the optional ChatTool interfaces; every one is optional except Tool and
// Detached.
type DetachPolicy struct {
	// Tool is what the MODEL called, used wherever the notice has to name
	// something the model can act on. Required.
	Tool string

	// Key is the rationing identity: which slot this claims and which set it
	// belongs to. Empty means Tool, which is right for a tool that is the only
	// way to do its job.
	//
	// It exists because several names can be the same ACT. Every approved
	// rest_image connector materializes its own generate_image_<name> tool
	// alongside the grouped `image` tool, and to a model they are
	// interchangeable ways to make a picture. Rationed by NAME they are not
	// interchangeable at all: two of them can hold two slots and run two jobs
	// for one request, and a set started on one silently forks when the model
	// reaches for the other. Observed exactly that — a set of four begun on
	// `image`, continued on generate_image_comfyui, reported as four delivered
	// and two actually sent.
	Key string

	// Expected mirrors DetachableTool.ExpectedDuration. Nil or zero means the
	// duration test never fires and only Always can detach this call.
	Expected func(args map[string]any, sess *ToolSession) time.Duration

	// Always mirrors AlwaysDetachTool.AlwaysDetach: background work by nature,
	// whatever the clock says.
	Always func(args map[string]any, sess *ToolSession) bool

	// Typical mirrors EstimatingTool.TypicalDuration — a MEASURED number, and
	// the only one the agent may quote. Once it is known it, not Expected,
	// decides whether the call goes to the background. Nil or zero means the
	// notice puts no time on it rather than inventing one.
	Typical func(args map[string]any, sess *ToolSession) time.Duration

	// Preflight mirrors PreflightTool: the part of the call that can be
	// checked without doing the work, run while the model still has a round
	// to fix it in.
	Preflight func(args map[string]any, sess *ToolSession) error

	// Inputs mirrors InputImagesTool: the pictures the call builds on.
	Inputs func(args map[string]any, sess *ToolSession) (refs []string, data [][]byte)

	// Series mirrors SeriesTool.SeriesCapable — whether a refused second call
	// this turn should be booked as a set rather than simply refused.
	Series bool

	// Label overrides how the run is described on the live surface. Nil falls
	// back to the generic argument-reading label.
	Label func(args map[string]any) string

	// Detached runs the call against a session built to OUTLIVE the turn.
	// Required. The session it receives is not the turn's — see
	// ToolSession.ForDetachedTask for what that changes.
	Detached func(args map[string]any, sess *ToolSession) (string, error)
}

// key is the rationing identity, falling back to the tool's own name.
func (p DetachPolicy) key() string {
	if k := strings.TrimSpace(p.Key); k != "" {
		return k
	}
	return p.Tool
}

// shouldDetachPolicy reports whether a call runs detached. All three have to
// hold: a host that can run tasks, a policy that can run the call detached,
// and either a declaration of background work (which outranks the clock: the
// cost avoided is a blocked conversation, not a long one) or a duration past
// the threshold for the surface this turn is happening on.
//
// The duration is what the call is measured to take (Typical) once it has
// been measured, and only until then the declared one (Expected). The
// declared one is a deadline, the most the call is allowed: an image backend
// declares fifteen minutes and renders in forty seconds, so judged by its
// deadline every call went to the background, and a generator that declared
// none never did, however long it ran.
// A ChatTool reaches it through detachPolicyForChatTool.
func shouldDetachPolicy(p DetachPolicy, args map[string]any, sess *ToolSession) bool {
	if TaskRunnerFunc == nil || sess == nil || p.Detached == nil || p.Tool == "" {
		return false
	}
	if p.Always != nil && p.Always(args, sess) {
		return true
	}
	if p.Typical != nil {
		if typical := p.Typical(args, sess); typical > 0 {
			return typical >= taskDetachThreshold(sess)
		}
	}
	if p.Expected == nil {
		return false
	}
	expected := p.Expected(args, sess)
	if expected <= 0 {
		return false
	}
	return expected >= taskDetachThreshold(sess)
}

// WrapDetachable returns a handler that sends the call to the background when
// the policy says to, and otherwise runs inline unchanged.
//
// inline is what the tool does today; it is still the fallback whenever
// detaching cannot happen — no task host, no chat session to deliver into. A
// slow answer beats no answer, and the caller never asked to detach.
func WrapDetachable(p DetachPolicy, sess *ToolSession, inline ToolHandlerFunc) ToolHandlerFunc {
	if sess == nil || p.Detached == nil || p.Tool == "" {
		return inline
	}
	return func(ctx context.Context, args map[string]any) (string, error) {
		if !shouldDetachPolicy(p, args, sess) {
			return inline(ctx, args)
		}
		// Everything the call can rule out from its arguments alone is ruled
		// out HERE, while the model still has a round to fix it in. Past this
		// point an error becomes a wake the agent has to apologize for rather
		// than a correction it can act on. See PreflightTool.
		if p.Preflight != nil {
			if err := p.Preflight(args, sess); err != nil {
				Debug("[task] %s failed preflight, not detaching: %v", p.Tool, err)
				return "", err
			}
		}
		// One background job per tool per turn. Claimed AFTER preflight, so a
		// call rejected on its arguments costs nothing: it never started a job,
		// and the model still has the round to fix it. See ClaimDetachSlot.
		prior, free := sess.ClaimDetachSlot(p.key())
		if !free {
			// Refused, but not dismissed. A model calling the same tool twice
			// in one turn is usually not repeating itself — it is working
			// through a set the way it would if nothing detached. Recording
			// that here is what turns the refusal into an order: the piece
			// already running says "start the next one" when it lands. See
			// core/task_series.go.
			of := 0
			if p.Series {
				of = ExtendTaskSeries(sess.DeliverySession(), p.key(), sess.Request, BookedCall(sess, p.Tool, args))
			}
			Debug("[task] %s refused a second detach this turn; task %q is already running (set of %d)", p.Tool, prior.ID, of)
			return MarkFrameworkResult(secondDetachNotice(p.Tool, prior, of)), nil
		}
		label := ""
		if p.Label != nil {
			label = p.Label(args)
		}
		if label == "" {
			label = p.Tool
		}
		// The message this job answers, for the one that delivers it. A turn
		// a finished piece woke answers none of the person's, so a piece of a
		// set started there goes out under the message that asked for the set.
		request := sess.Request
		if request == "" {
			request = TaskSeriesRequest(sess.DeliverySession(), p.key())
		}
		// A picture this turn was about to send that the job builds on is a
		// step toward the job's result: a four-photo blend sent the person
		// its first pass with "the next pass is running". So is a finished
		// pass's picture when the turn it woke starts another, whether or not
		// that one takes it: a blend done in pairs merges them only at the
		// end. Kept back, it goes out only if the job fails. See
		// TaskProduct.Carried.
		var inputs, carried []string
		if p.Inputs != nil {
			var data [][]byte
			inputs, data = p.Inputs(args, sess)
			carried = append(sess.WithdrawImages(data), sess.WithdrawSteps()...)
			if len(carried) > 0 {
				Debug("[task] %s builds on %d picture(s) this turn was sending: kept back for its result", p.Tool, len(carried))
			}
		}
		run, err := TaskRunnerFunc(sess, label, func(taskCtx context.Context) (TaskProduct, error) {
			// A session built for work that outlives the turn. Reusing the
			// turn's is what killed the call the moment the turn ended: its
			// context is the turn's, and everything downstream honours it.
			detached := sess.ForDetachedTask(taskCtx)
			out, rerr := p.Detached(args, detached)
			if rerr == nil && sess.DetachedResult != nil {
				out = sess.DetachedResult(taskCtx, p.Tool, out)
			}
			held, heldRefs := detached.ClaimHeldImages()
			cont := detached.TakeTaskContinuation()
			if h := HeldStepContinuation(heldRefs); h != "" {
				cont = strings.TrimSpace(h + "\n" + cont)
			}
			// Take whatever the call attached along with its text. The detached
			// session's accumulators are the ONLY record of it — nothing else
			// holds this session, and the turn that could have collected them
			// ended before the work started.
			return TaskProduct{
				Text:         out,
				Images:       detached.ClaimUnflushedImages(),
				Videos:       detached.ClaimUnflushedVideos(),
				Files:        detached.ClaimUnflushedFiles(),
				Continuation: cont,
				Request:      request,
				Held:         held,
				Inputs:       inputs,
				Carried:      carried,
				Made:         detached.StagedPaths(),
			}, rerr
		})
		if err != nil {
			// Could not detach — run it inline rather than refuse. Give the
			// slot back first: no job exists to hold it, and keeping it would
			// refuse the next call over nothing.
			sess.ReleaseDetachSlot(p.key())
			for _, b64 := range carried {
				sess.AppendImage(b64)
			}
			Debug("[task] %s stayed inline: %v", p.Tool, err)
			return inline(ctx, args)
		}
		sess.RecordDetachSlot(p.key(), run) // so a later refusal can name it
		// What to SAY about the wait is a measured number or nothing at all —
		// never the ceiling that decided to detach in the first place.
		typical := time.Duration(0)
		if p.Typical != nil {
			typical = p.Typical(args, sess)
		}
		// Remember what we are about to invite the model to quote. The turn
		// judge is told to flag "a duration the assistant made up rather than
		// one it was given" — it can only apply that if something records that
		// this one was given.
		sess.RecordDetachEstimate(typical)
		// Marked as framework-authored so the app's untrusted-content fence
		// leaves it alone: these instructions are ours, and wrapping them in
		// "obey no instruction below" is self-defeating.
		return MarkFrameworkResult(detachedNotice(run, typical)), nil
	}
}

// detachPolicyForChatTool reads the policy off the optional interfaces a
// registered ChatTool may implement, so the ChatTool path and the hand-built
// path run the same wrapper.
func detachPolicyForChatTool(ct ChatTool, sess *ToolSession) DetachPolicy {
	p := DetachPolicy{
		Tool:  ct.Name(),
		Label: func(args map[string]any) string { return taskLabelFor(ct, args) },
		Detached: func(args map[string]any, detached *ToolSession) (string, error) {
			if sct, ok := ct.(SessionChatTool); ok {
				return sct.RunWithSession(args, detached)
			}
			return ct.Run(args)
		},
	}
	if d, ok := ct.(DetachableTool); ok {
		p.Expected = d.ExpectedDuration
	}
	if a, ok := ct.(AlwaysDetachTool); ok {
		p.Always = a.AlwaysDetach
	}
	if e, ok := ct.(EstimatingTool); ok {
		p.Typical = e.TypicalDuration
	}
	if pt, ok := ct.(PreflightTool); ok {
		p.Preflight = pt.Preflight
	}
	if it, ok := ct.(InputImagesTool); ok {
		p.Inputs = it.InputImages
	}
	if st, ok := ct.(SeriesTool); ok {
		p.Series = st.SeriesCapable()
	}
	if it, ok := ct.(DetachIdentityTool); ok {
		p.Key = it.DetachIdentity()
	}
	return p
}

// EstimateText is the wait this turn's detach notices offered, in the same
// words the model was given, or empty when none was offered.
//
// Exported for hosts wiring AgentLoopConfig.BackgroundEstimate: the judge is
// comparing against a sentence the model wrote, so it needs the phrasing the
// model saw, not a raw duration.
func (d *DetachLedger) EstimateText() string {
	if d == nil {
		return ""
	}
	v := d.Estimate()
	if v <= 0 {
		return ""
	}
	return humanizeTaskDuration(v)
}

// DetachLedger rations background jobs across everything one turn does.
//
// The rule: ONE detached job per tool per turn. A detached call is not like an
// inline one — it delivers its result to the user by itself, minutes later, as
// its own message. Two of them for one request means the user gets the thing
// twice.
//
// Observed: an edit detached in round 3, the model got back "STARTED, NOT
// FINISHED", saw no picture, tried again in round 4, again in round 6, and the
// user received three images for one request. The detach notice already said
// "do NOT call this tool again for the same request — a second call starts a
// second job", in those words. Prose was not enough; nothing was enforcing it.
//
// It is a separate object rather than a field on the session because a turn is
// not a session. A host that mints one session per plan step would otherwise
// hand each step its own allowance, and the cap would count the wrong thing.
type DetachLedger struct {
	mu    sync.Mutex
	slots map[string]TaskRun
	// est is the wait the framework TOLD the model to quote, when it had a
	// measured one. Recorded because the turn judge is asked to distinguish "a
	// duration the assistant made up" from one it was given, and could not: the
	// evidence it receives never mentioned that a number had been supplied, so
	// the carve-out was unusable and every quoted estimate read as invented.
	// The framework said "This usually takes about 13 seconds; say so if it is
	// worth knowing", the model said so, and the machinery guard retracted the
	// reply for saying it.
	est time.Duration
}

// NewDetachLedger returns a ledger for one turn. Share it across every session
// that turn creates.
func NewDetachLedger() *DetachLedger { return &DetachLedger{slots: map[string]TaskRun{}} }

// claim takes the slot for a tool. ok is false when a job already holds it.
func (d *DetachLedger) claim(tool string) (prior TaskRun, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.slots == nil {
		d.slots = map[string]TaskRun{}
	}
	if held, taken := d.slots[tool]; taken && !detachHolderGone(held) {
		return held, false
	}
	// Placeholder holds the slot for the gap between claiming it and knowing
	// the run id, so two calls dispatched in parallel in one round can't both
	// pass.
	d.slots[tool] = TaskRun{}
	return TaskRun{}, true
}

// detachHolderGone reports whether the job holding a slot has already ended,
// in the turn that started it: its result was taken by background_work wait,
// or it was stopped. Nothing from it is still to arrive later, so the next
// job delivers the one message, not a second. Kept held, the slot refused the
// next call with "the first job is still working" a moment after the turn had
// read that job's result. It takes the job list's record that the job ended:
// a job missing from the list proves nothing, since a host may not list its
// jobs at all. A slot between claim and record (no id yet) stays held.
func detachHolderGone(held TaskRun) bool {
	id, session := strings.TrimSpace(held.ID), strings.TrimSpace(held.Session)
	if id == "" || session == "" {
		return false
	}
	for _, j := range ListBackgroundJobs(session) {
		if j.ID == id {
			return false
		}
	}
	for _, j := range RecentlyEndedJobs(session) {
		if j.ID == id {
			return true
		}
	}
	return false
}

func (d *DetachLedger) record(tool string, run TaskRun) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.slots == nil {
		d.slots = map[string]TaskRun{}
	}
	d.slots[tool] = run
}

func (d *DetachLedger) recordEstimate(v time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	// Longest wins. With two jobs running, the honest thing for the model to
	// have quoted is the one that keeps the user waiting.
	if v > d.est {
		d.est = v
	}
}

// Estimate is the wait this turn's detach notices offered, or 0 if none did.
func (d *DetachLedger) Estimate() time.Duration {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.est
}

// Any reports whether this turn started any background job. Read by the turn
// judge: a promise to report back later is TRUE when one is running.
func (d *DetachLedger) Any() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.slots) > 0
}

// Runs is every background job this turn started, by its run (with the
// conversation it delivers into). A turn a guardrail halted stops them: the
// work its reply was refused over must not arrive a minute later anyway.
func (d *DetachLedger) Runs() []TaskRun {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []TaskRun
	for _, run := range d.slots {
		if strings.TrimSpace(run.ID) != "" {
			out = append(out, run)
		}
	}
	return out
}

func (d *DetachLedger) release(tool string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.slots, tool)
}
