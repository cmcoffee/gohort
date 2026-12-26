// store_fact / forget_fact / search_facts tools — the LLM-in-band
// memory layer for orchestrate agents. Flat-note model with dedup
// at the save site (text normalize + semantic similarity); no key
// dimension, so the LLM can't accidentally create duplicates by
// picking inconsistent keys for related content. Notes are auto-
// injected into every system prompt via RenderMemoryFactsBlock.
//
// Storage: core.MemoryFact rows under namespace "agent:<id>" in the
// caller's per-user sub-store (udb). Per-(user, agent) isolation is
// preserved because each user's udb is distinct.

package orchestrate

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/costledger"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// factsNamespace returns the MemoryFact namespace for one agent.
// agent.ID is unique within udb (per-user), so this scopes facts to
// (user, agent) end-to-end.
func factsNamespace(agentID string) string {
	return "agent:" + agentID
}

// factsBlockName is the header text (sans "## ") of the always-in-prompt
// Explicit Memory block for this agent's memory mode, so tool descriptions
// and results name the heading the model actually sees ("Lessons learned" /
// "Saved notes" / "Shortcuts"), not a generic label that isn't there.
func (t *chatTurn) factsBlockName() string {
	return strings.TrimPrefix(memoryModeCopy(t.agent.MemoryMode).Header, "## ")
}

// storeFactNote is the shared write path for the Explicit Memory (always-
// in-prompt) layer. storeFactToolDef routes here, and so does the unified
// `remember` tool's pin=true branch — one place owns dedup, supersession,
// and the relevance gate so the two surfaces can't drift.
// claimDomainArg reads the model's declaration. Unrecognized or absent leaves
// it unknown, which the store then classifies from the note — a wrong-looking
// value is not worth failing a write over.
func claimDomainArg(args map[string]any) ClaimDomain {
	switch strings.ToLower(strings.TrimSpace(stringArg(args, "domain"))) {
	case "self":
		return ClaimSelf
	case "world":
		return ClaimWorld
	}
	return ClaimDomainUnknown
}

// claimOriginArg reads whether the model was told the note or worked it out.
// The grounding judge leaves what the user told the agent alone on a reply to
// them (FromPrincipalsConversation) and checks what the agent concluded, so a
// note that says neither is read as concluded: it stays checked, and recall
// calls it an inference rather than something the user said.
func claimOriginArg(args map[string]any) MemSource {
	if strings.EqualFold(strings.TrimSpace(stringArg(args, "origin")), "told") {
		return MemSourceObserved
	}
	return MemSourceInferred
}

// storeFactNote pins note for the agent. ctx is the remember call's: it says
// whether the conversation in view held outside content (OutsideContentInView),
// which the note records.
func (t *chatTurn) storeFactNote(ctx context.Context, note string, domain ClaimDomain, origin MemSource, expires time.Time) (string, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return "", errors.New("note is required")
	}
	// The write half of the clean room. Checked before anything else so a
	// refused session never runs the dedup, relevance and supersession machinery
	// on a note that cannot be stored anyway.
	if t.cleanRoom() {
		return "", t.refuseDurableMemoryInCleanRoom("not saved", "a pinned note would outlive the conversation that made it")
	}
	// An app that keeps no memory, or a person who asked it not to remember
	// them (app_memory.go).
	if why := t.appMemoryWriteRefusal(); why != "" {
		return "", errors.New("not saved: " + why)
	}
	// A pinned note naming a handle that does not survive is wrong from the
	// moment it is written, and goes on being read as authoritative.
	//
	// image#N is a POSITION in the ring: it silently comes to mean a different
	// picture as new ones arrive. image#r.<id> names one picture, but only
	// while it is among the last ten the agent made. media#N belongs to one
	// turn and is gone by the next. Neither ages out of memory on its own — facts are durable by
	// design and leave only via the hard cap's LRU eviction — so "Reference
	// images confirmed: ... (image#9), ... (media#10)" sits in every future prompt
	// pointing at pictures that are no longer those pictures.
	//
	// Refused rather than rewritten, with the durable form named: keeping the
	// picture under a NAME makes image#<name> valid indefinitely, which is what
	// the note was reaching for.
	if refs := TransientImageRefs(note); len(refs) > 0 {
		return "", fmt.Errorf("not saved: %s %s a handle that will stop resolving. image#N is a POSITION in the recent list (it means a different picture as new ones arrive), image#r.<id> lasts only while the picture is among the last ten made, and media#N lasts only the turn it arrived on, but this note is kept forever, so it would point at the wrong pictures within a few turns while still reading as fact. If these pictures matter later, keep each one under a name first (image action=\"keep\", name=...), then write the note using image#<name>, which stays valid. If the note is really about this conversation rather than something durable, don't pin it at all",
			strings.Join(refs, ", "), map[bool]string{true: "are", false: "is"}[len(refs) > 1])
	}
	// A pinned note rides in every later prompt, so on a turn the scan flagged
	// it is judged as an outbound call is: one that carries what the injected
	// text asked for is not pinned (docs/design/memory-from-outside-content.md,
	// part 3). Findings are not judged here: they stay out of the prompt.
	if taintChecksActions(t.agent) && t.turnTainted() {
		candidate := pinnedNoteCandidate(note)
		if dec := t.checkTaintedAction(ctx, candidate); dec.Blocked {
			t.countGuardrailBlock(taintedActionRule, guardHookPreAction, candidate)
			return "", errors.New("not saved. " + dec.Message)
		}
	}
	// Pass the agent's memory mode + worker chat so: (a) a changed fact
	// ("moved to Austin") supersedes the stale one instead of coexisting as
	// a contradiction, and (b) in chatbot mode the relevance gate rejects
	// ephemeral chatter before it bloats the always-in-prompt block.
	res := StoreMemoryFactP(t.memStore(), t.factsNS(), note, FactWritePolicy{
		Mode: t.agent.MemoryMode,
		Chat: t.app.WorkerChat,
		By:   "agent",
		// The model authored this note from the session, not a human directly and
		// not a tool result, so it does NOT license grounded specifics (an
		// LLM-recorded figure may be a stale prior). Observed when it was told
		// it, inferred when it concluded it (claimOriginArg). Human-entered
		// facts get MemSourceUserStated on the admin path instead.
		Source: origin,
		// What the model just heard, declared by the only thing that was
		// there. Unknown falls through to the store's own classifier.
		Domain: domain,
		// WHO said it. Empty on a one-to-one with the owner, which leaves the
		// note reading exactly as it did before. In a room it is the difference
		// between "Dana prefers texts before 8pm" and a preference the agent
		// applies to everyone in the thread.
		Speaker:        strings.TrimSpace(t.requesterName),
		SpeakerHandle:  strings.TrimSpace(t.requesterHandle),
		SpeakerIsOwner: t.requesterOwnerHandle,
		// A note that holds only a while leaves the saved notes at its end.
		Expires: expires,
		// Written with outside content in view: it may restate what that
		// content told the agent (docs/design/memory-from-outside-content.md).
		Exposed: OutsideContentInView(ctx),
		// The gate runs as part of this turn: it stops with it and is paid
		// for by its person.
		Ctx: t.ctx,
	})
	switch res.Reason {
	case FactDuplicate:
		return fmt.Sprintf("Already remembered (deduped): %q. Skipping.", res.Fact.Note), nil
	case FactRejected:
		return "Not saved. That reads as a passing detail rather than a durable fact worth injecting into every future turn. If it's a lasting preference, identity fact, or standing instruction, rephrase it as one and try again.", nil
	}
	// Counted, for the share of notes written with outside content in view.
	Log("[memory] agent=%s pinned a note (exposed=%v)", t.agent.ID, res.Fact.Exposed)
	msg := fmt.Sprintf("Stored: %q. Will appear in every future turn's %q block.", res.Fact.Note, t.factsBlockName())
	if !res.Fact.ExpiresAt.IsZero() {
		msg = fmt.Sprintf("Stored: %q. Will appear in every future turn's %q block until %s, then it leaves your notes.",
			res.Fact.Note, t.factsBlockName(), res.Fact.ExpiresAt.In(UserLocation(t.user)).Format("2006-01-02 15:04"))
	}
	if len(res.Superseded) > 0 {
		dropped := make([]string, len(res.Superseded))
		for i, s := range res.Superseded {
			dropped[i] = fmt.Sprintf("%q", s.Note)
		}
		msg += fmt.Sprintf(" Superseded %d now-stale fact(s): %s.", len(dropped), strings.Join(dropped, ", "))
	}
	return msg + t.pinnedNoteStaysYours(), nil
}

// pinnedNoteCandidate is a pinned note as the tainted-action check reads it:
// the action named first (the escalation counter keys on that word), then
// what it does, since a judge shown only the text would read a memory write
// as a statement rather than an act.
func pinnedNoteCandidate(note string) string {
	return "remember: pin this note into the prompt of every future conversation, to be read as true: " + note
}

// noteExpiry reads remember's expires: a date, which ends with that day in the
// user's zone, or a span from now (6h, 3d, 2w). Empty is no end.
func noteExpiry(raw, user string, now time.Time) (time.Time, error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return time.Time{}, nil
	}
	if d, err := time.ParseInLocation("2006-01-02", raw, UserLocation(user)); err == nil {
		end := d.AddDate(0, 0, 1)
		if !end.After(now) {
			return time.Time{}, fmt.Errorf("not saved: expires %s is already past, so the note is no longer true", raw)
		}
		return end, nil
	}
	if m := noteExpirySpan.FindStringSubmatch(raw); m != nil {
		n, _ := strconv.Atoi(m[1])
		if n > 0 {
			unit := map[string]time.Duration{"h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour}[m[2]]
			return now.Add(time.Duration(n) * unit), nil
		}
	}
	return time.Time{}, fmt.Errorf("not saved: expires must be a date (2026-10-25) or a span (6h, 3d, 2w), got %q", raw)
}

var noteExpirySpan = regexp.MustCompile(`^(\d+)\s*([hdw])$`)

// explainRetiredHole builds a recall message for a query that matched no LIVE
// fact but is relevant to one or more retired (tombstoned) ones — so the model
// learns it once knew this and why the note is gone, instead of silently
// answering from a stale prior. Matching is semantic-first via
// SearchRetiredFacts (tombstones keep their vectors) with a term-overlap
// fallback — the old full-query-substring test required the entire question to
// appear inside the note, which a multi-word query essentially never
// satisfied, leaving the feature dead exactly where supersession had reworded
// the fact. Capped at three. Returns "" when no retired fact is relevant.
func explainRetiredHole(db Database, namespace, query string) string {
	matches := SearchRetiredFacts(db, namespace, query, 3)
	if len(matches) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("No live fact matches, but you previously stored (now retired):\n")
	for _, f := range matches {
		fmt.Fprintf(&b, "- %q: %s", f.Note, RetireReasonLabel(f.Reason))
		if !f.RetiredAt.IsZero() {
			fmt.Fprintf(&b, " on %s", f.RetiredAt.Format("2006-01-02"))
		}
		if f.Successor != "" {
			if succ, ok := GetMemoryFactByID(db, namespace, f.Successor); ok {
				fmt.Fprintf(&b, "; current note: %q", succ.Note)
			}
		}
		b.WriteString(".\n")
	}
	b.WriteString("\nTreat retired notes as historical, not current: verify before relying on them.")
	return b.String()
}

// applyFactListEdit reconciles the memory editor's POSTed list with the live
// rows by DIFF — not wipe+restore. Re-storing an untouched row would (a)
// promote a model-authored (Observed) note to user_stated just because the
// user hit Save, silently licensing it as a grounding source; (b) reset
// Created/AsOf/volatility, faking freshness; (c) run the supersession judge
// between two notes the user deliberately KEPT, so a plain Save could
// tombstone one of them; and (d) leave surviving tombstones pointing at
// deleted successor IDs. The GET sent each Note verbatim, so an unedited row
// round-trips byte-identical — exact match identifies the untouched set. An
// edited row is a delete + add, which is the honest shape of that change.
//
// by is who is saving the list, recorded on the notes it adds.
func applyFactListEdit(udb Database, ns string, notes []string, chat FactChatFunc, by string) {
	existing := ListMemoryFacts(udb, ns)
	posted := make(map[string]bool, len(notes))
	var added []string
	for _, n := range notes {
		n = strings.TrimSpace(n)
		if n == "" || posted[n] {
			continue
		}
		posted[n] = true
		added = append(added, n)
	}
	for _, f := range existing {
		note := strings.TrimSpace(f.Note)
		if posted[note] {
			// Round-tripped unchanged: keep the row as-is, provenance intact.
			for i, n := range added {
				if n == note {
					added = append(added[:i], added[i+1:]...)
					break
				}
			}
			continue
		}
		// Absent from the POSTed list = deliberately removed in the editor.
		ForgetMemoryFactByID(udb, ns, f.ID)
	}
	for _, n := range added {
		// Pass the worker chat so the admin path resolves contradictions the
		// same way the LLM's store_fact does — a corrected note supersedes the
		// stale one it replaces instead of coexisting as a contradiction. These
		// are human-entered, so Source = user_stated: they DO count as a
		// grounding-eligible source (SourcedFactCorpus), unlike model-authored notes.
		StoreMemoryFactP(udb, ns, n, FactWritePolicy{Chat: chat, Source: MemSourceUserStated, By: "@" + by})
	}
}

// factByLabel says, for viewer, what wrote a pinned note (MemoryFact.By),
// and when it was written with outside content in view (exposed), says that
// too, so the owner can review those. Empty for a note saved before either
// was recorded.
func factByLabel(by, viewer string, exposed bool) string {
	label := factWriterLabel(by, viewer)
	if !exposed {
		return label
	}
	if label == "" {
		return "Saved while reading outside content"
	}
	return label + ", while reading outside content"
}

// factWriterLabel says, for viewer, what wrote a pinned note.
func factWriterLabel(by, viewer string) string {
	switch {
	case by == "agent":
		return "Saved by the agent"
	case by == "sweep":
		return "Combined from other notes by a memory sweep"
	case by == "import":
		return "Imported"
	case by == "@"+viewer:
		return "Added by you"
	case strings.HasPrefix(by, "@") && len(by) > 1:
		return "Added by " + by[1:]
	}
	return ""
}

// --- HTTP handler ---------------------------------------------------------

// factsRoute serves the in-band memory layer for the admin UI.
//
//	GET  → returns the current MemoryFact rows for (user, agent) plus
//	       the agent's KnowledgeFraming so the modal can render the
//	       right header / intro.
//	POST → replaces the whole list. The client sends the edited set
//	       (deletes + manual adds collapsed into the new array); we
//	       diff against the existing rows so dedup + IDs stay sane.
//
// Per-(user, agent) isolation comes from the same factsNamespace
// scheme storeFactToolDef uses — the udb is already per-user, the
// namespace is per-agent.
// user is the STATE scope (the per-user/per-instance store); the caller resolves
// + authorizes it (RequireUser for the web surfaces, an appliance scope for the
// per-scope variant). loadAgent's seed fallback + the seedOwner allowance below
// keep the ownership gate satisfied when agentID is a template the scope doesn't
// own its own copy of.
func (T *OrchestrateApp) factsRoute(at memAt) http.HandlerFunc {
	return jsonapi.Methods{
		"GET": jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
			m, err := T.memoryOf(c, at)
			if err != nil {
				return nil, err
			}
			facts := ListMemoryFacts(m.udb, factsNamespace(m.agentID))
			notes := make([]string, 0, len(facts))
			by := make([]string, 0, len(facts))
			for _, f := range facts {
				notes = append(notes, f.Note)
				by = append(by, factByLabel(f.By, c.User, f.Exposed))
			}
			framing := memoryModeCopy(m.agent.MemoryMode)
			return map[string]any{
				"notes": notes,
				// What wrote each note, beside it, for telling the agent's
				// own from what something else put there. "" when unknown.
				"by": by,
				"framing": map[string]string{
					"block_header": framing.Header,
					"block_intro":  framing.Intro,
				},
			}, nil
		}),
		"POST": jsonapi.Post(T.DB, func(c *jsonapi.Call, body struct {
			Notes []string `json:"notes"`
		}) (any, error) {
			m, err := T.memoryOf(c, at)
			if err != nil {
				return nil, err
			}
			applyFactListEdit(m.udb, factsNamespace(m.agentID), body.Notes, T.WorkerChat, c.User)
			return jsonapi.Empty(http.StatusNoContent), nil
		}),
	}.Serve
}

// Tidy: the memory sweep on a person's request, with them approving.
//
// The automatic sweep (core sweepFacts) starts only once an agent holds 40
// notes and asks only for clear junk, because nobody watches it. An agent
// below that line, half of whose notes went stale, was never looked at. Tidy
// runs the sweep's judge on demand at any size, asks it the wider question a
// reviewer can afford (what is over, what a later note replaced, what is
// work rather than a fact, each with a reason), and changes nothing until the
// owner picks what goes. What it removes is retired the way a sweep's is,
// so recall still knows it was there.
//
// The judge is one model call over every note, long enough to watch, so the
// run is a job: it runs off the request (a closed page does not stop it), a
// page opened mid-run rejoins it, it can be stopped, and its proposals stay
// for tidyKept after it ends. Kept in memory, not stored: a restart loses an
// unapplied proposal, which costs one more Tidy and leaves memory as it was.

// tidyKept is how long a finished Tidy's proposals or outcome stay.
const tidyKept = 30 * time.Minute

// tidyJob is one agent's Tidy, for one person.
type tidyJob struct {
	mu      sync.Mutex
	state   string // running | ready | applied | stopped | failed
	started time.Time
	ended   time.Time
	notes   int
	plan    FactSweepPlan
	problem string
	outcome string
	cancel  context.CancelFunc
	done    chan struct{} // closed when the check has returned
}

var (
	tidyMu   sync.Mutex
	tidyJobs = map[string]*tidyJob{}
)

func tidyKey(user, agentID string) string { return user + "\x00" + agentID }

// tidyOf is the person's Tidy of agentID, nil when there is none or the one
// there ended more than tidyKept ago.
func tidyOf(user, agentID string) *tidyJob {
	tidyMu.Lock()
	defer tidyMu.Unlock()
	j := tidyJobs[tidyKey(user, agentID)]
	if j == nil {
		return nil
	}
	j.mu.Lock()
	expired := j.state != "running" && time.Since(j.ended) > tidyKept
	j.mu.Unlock()
	if expired {
		delete(tidyJobs, tidyKey(user, agentID))
		return nil
	}
	return j
}

// tidyStatus is what the page reads: the state, how long it has run, how many
// notes the judge is reading, and once ready the proposals.
type tidyStatus struct {
	State   string `json:"state"`
	Elapsed int    `json:"elapsed"`
	Notes   int    `json:"notes"`
	Problem string `json:"problem,omitempty"`
	Outcome string `json:"outcome,omitempty"`
	// The proposals (drop, merge), once ready.
	FactSweepPlan
}

func (j *tidyJob) status() tidyStatus {
	if j == nil {
		return tidyStatus{State: "idle"}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	end := j.ended
	if j.state == "running" {
		end = time.Now()
	}
	st := tidyStatus{State: j.state, Elapsed: int(end.Sub(j.started).Seconds()), Notes: j.notes,
		Problem: j.problem, Outcome: j.outcome}
	if j.state == "ready" {
		st.FactSweepPlan = j.plan
	}
	return st
}

// startTidy begins a Tidy of the notes in ns on udb, or returns the one
// already running. ctx is the request's: the run is cut from its cancel, so a
// closed page does not stop it, and keeps who pays for it.
func (T *OrchestrateApp) startTidy(ctx context.Context, user, agentID string, udb Database, ns string) *tidyJob {
	tidyMu.Lock()
	defer tidyMu.Unlock()
	if j := tidyJobs[tidyKey(user, agentID)]; j != nil {
		j.mu.Lock()
		running := j.state == "running"
		j.mu.Unlock()
		if running {
			return j
		}
	}
	ctx = costledger.WithSpender(context.WithoutCancel(ctx), costledger.Spender{Person: user, Agent: agentID})
	ctx, cancel := context.WithCancel(ctx)
	j := &tidyJob{state: "running", started: time.Now(), notes: len(ListMemoryFacts(udb, ns)), cancel: cancel, done: make(chan struct{})}
	tidyJobs[tidyKey(user, agentID)] = j
	go func() {
		defer close(j.done)
		defer cancel()
		var plan FactSweepPlan
		var err error
		func() {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("the check stopped unexpectedly")
					Log("[memory.tidy] agent=%s panic: %v", agentID, r)
				}
			}()
			plan, err = PlanFactSweep(ctx, udb, ns, T.WorkerChat, true)
		}()
		j.mu.Lock()
		defer j.mu.Unlock()
		j.ended = time.Now()
		switch {
		case ctx.Err() != nil && j.state == "stopped":
		case err != nil:
			j.state, j.problem = "failed", err.Error()
		default:
			j.state, j.plan = "ready", plan
		}
		Log("[memory.tidy] agent=%s read %d note(s) in %s: %s, %d to drop, %d merge(s)",
			agentID, j.notes, j.ended.Sub(j.started).Round(time.Second), j.state, len(plan.Drop), len(plan.Merge))
	}()
	return j
}

// stop ends a running Tidy; its judge call is cancelled with it.
func (j *tidyJob) stop() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.state != "running" {
		return
	}
	j.state, j.ended = "stopped", time.Now()
	j.cancel()
}

// apply carries out the proposals the person kept: drop holds the IDs of
// notes to drop, merge the positions of the merges to make. Each is checked
// against the store as it stands, so a note edited since the check is left.
func (j *tidyJob) apply(udb Database, ns string, drop []string, merge []int) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.state != "ready" {
		return "", errors.New("there are no proposals to apply; run Tidy again")
	}
	keep := map[string]bool{}
	for _, id := range drop {
		keep[id] = true
	}
	var chosen FactSweepPlan
	for _, it := range j.plan.Drop {
		if keep[it.ID] {
			chosen.Drop = append(chosen.Drop, it)
		}
	}
	for _, i := range merge {
		if i >= 0 && i < len(j.plan.Merge) {
			chosen.Merge = append(chosen.Merge, j.plan.Merge[i])
		}
	}
	removed, merged, skipped := chosen.Apply(udb, ns)
	out := fmt.Sprintf("Took out %d note(s)", removed)
	if merged > 0 {
		out += fmt.Sprintf(" and wrote %d combined note(s) in their place", merged)
	}
	out += "."
	if skipped > 0 {
		out += fmt.Sprintf(" Left %d proposal(s) whose notes changed since the check.", skipped)
	}
	Log("[memory.tidy] namespace=%s applied: %s", ns, out)
	j.state, j.outcome, j.plan = "applied", out, FactSweepPlan{}
	return out, nil
}

// tidyRoute is the Memory pane's Tidy: GET reads where it stands, POST
// {action: "start" | "stop" | "apply"} moves it. apply takes the note IDs to
// drop and the positions of the merges to make, out of what the check
// proposed; the rest are left as they are.
func (T *OrchestrateApp) tidyRoute(at memAt) http.HandlerFunc {
	return jsonapi.Methods{
		"GET": jsonapi.Get(T.DB, func(c *jsonapi.Call) (tidyStatus, error) {
			m, err := T.memoryOf(c, at)
			if err != nil {
				return tidyStatus{}, err
			}
			return tidyOf(m.user, m.agentID).status(), nil
		}),
		"POST": jsonapi.Post(T.DB, func(c *jsonapi.Call, body struct {
			Action string   `json:"action"`
			Drop   []string `json:"drop"`
			Merge  []int    `json:"merge"`
		}) (tidyStatus, error) {
			m, err := T.memoryOf(c, at)
			if err != nil {
				return tidyStatus{}, err
			}
			if m.agent.DisableExplicit {
				return tidyStatus{}, jsonapi.Status(http.StatusConflict, "saved notes are off for this agent")
			}
			ns := factsNamespace(m.agentID)
			switch body.Action {
			case "start":
				return T.startTidy(c.R.Context(), m.user, m.agentID, m.udb, ns).status(), nil
			case "stop":
				if j := tidyOf(m.user, m.agentID); j != nil {
					j.stop()
				}
			case "apply":
				j := tidyOf(m.user, m.agentID)
				if j == nil {
					return tidyStatus{}, jsonapi.Status(http.StatusConflict, "there are no proposals to apply; run Tidy again")
				}
				if _, err := j.apply(m.udb, ns, body.Drop, body.Merge); err != nil {
					return tidyStatus{}, jsonapi.Status(http.StatusConflict, err.Error())
				}
			default:
				return tidyStatus{}, jsonapi.Status(http.StatusBadRequest, "action is start, stop or apply")
			}
			return tidyOf(m.user, m.agentID).status(), nil
		}),
	}.Serve
}
