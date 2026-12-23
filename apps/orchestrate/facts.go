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
	"time"

	. "github.com/cmcoffee/gohort/core"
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
	if scanTightens(t.agent) && t.turnTainted() {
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
