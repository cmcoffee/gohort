package orchestrate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appagents"
	"github.com/cmcoffee/gohort/core/peershare"
	"github.com/cmcoffee/gohort/core/revisions"
)

const (
	agentsTable = "orchestrate_agents"
)

// loadAgent fetches an agent by ID. Returns false when not found.
//
// Seed-ID resolution: if the user has saved a shadow record under a
// seed's stable ID (e.g. "seed-research"), the shadow wins. Otherwise
// the in-code default from seedAgents() is returned with Owner =
// seedOwner so callers can detect "this is a virgin seed". Callers
// that want to know whether the result came from DB vs. in-code can
// check `Owner == seedOwner`.
func loadAgent(db Database, id string) (AgentRecord, bool) {
	var a AgentRecord
	if db == nil || id == "" {
		return a, false
	}
	// Builder special-case: the in-code seed is always authoritative
	// for the structural surface (persona, AllowedTools, DisableExplicit,
	// DisableInferred, IngestAttachments, MaxWorkerRounds, etc.). A
	// persisted shadow only contributes the user-curated `Rules`
	// field — which IS legitimate deployment customization the user
	// might add via the Rules modal. Everything else flows from the
	// current code defaults so prompt updates + new flags reach
	// existing deployments without manual revert. Matches Builder's
	// "locked from edits" UI posture.
	if id == "seed-builder" {
		seed, ok := seedAgentByID(id)
		if !ok {
			return a, false
		}
		var shadow AgentRecord
		if db.Get(agentsTable, id, &shadow) {
			applyBuilderDeploymentState(&seed, shadow)
		}
		return seed, true
	}
	// Other seeds (seed-chat, seed-research, ...): the framework owns the
	// PROMPT; the deployment owns operational state. A shadow gets created
	// the moment a user approves a tool for the agent (the approval path
	// persists an expanded AllowedTools list, see the seed-chat tool-enable
	// helper above) or saves Rules. The OLD behavior had that shadow win
	// ENTIRELY, which froze the OrchestratorPrompt at that instant, so
	// framework prompt updates never reached the deployment (the symptom:
	// a flat input-token count across redeploys even after prompt edits).
	// The fix after that was a hand-written list of fields to refresh from
	// the seed, which grew a rule per bug report and covered only the fields
	// somebody had already noticed. So the SEED is the base now, and the
	// shadow contributes exactly the fields the user decided for themselves
	// (AllowedTools, Rules, think budget, attached skills/collections,
	// exposure, and the rest). Everything else tracks. Builder above is the
	// stricter sibling: fully locked, so it rebases everything except a short
	// deployment list onto code.
	if seed, ok := seedAgentByID(id); ok {
		var shadow AgentRecord
		if db.Get(agentsTable, id, &shadow) {
			// The shadow is an OVERLAY: the framework's record wearing the
			// user's decisions. Anything they never decided tracks the seed,
			// which is what stops a fix from stopping at whoever happened to
			// approve a tool once. resolveSeedShadow carries the reasoning,
			// including which fields the framework keeps for itself.
			merged := resolveSeedShadow(seed, shadow)
			merged = selfHealAllowedTools(db, merged)
			return enforceSubAgentPosture(applyLegacyMode(migrateExposedFlag(merged))), true
		}
		// No shadow exists: return the framework default.
		return enforceSubAgentPosture(applyLegacyMode(migrateExposedFlag(seed))), true
	}
	// Non-seed (user-created / cloned) agent: the DB record is authoritative,
	// except for the fields a tracking instance has left to its shape.
	if db.Get(agentsTable, id, &a) {
		// A row saved before dispatch targets were pinned by id may still name
		// a pipeline or machine. Pin it on this read, to what carries the name
		// NOW, rather than leave it to match whatever takes the name later;
		// see pinDispatchTargetNames. Written to the raw row, before any shape
		// resolution, and without a revision: nothing the owner decided moved.
		if pinned, changed := pinDispatchTargetNames(db, a.Owner, a.AllowedDispatchTargets); changed {
			a.AllowedDispatchTargets = pinned
			db.Set(agentsTable, a.ID, a)
		}
		a = resolveShapeInstance(a)
		a = selfHealAllowedTools(db, a)
		a = enforceSubAgentPosture(applyLegacyMode(migrateExposedFlag(a)))
		return a, true
	}
	return a, false
}

// migrateExposedFlag splits the retired Exposed flag into the two decisions it
// used to make at once: Everyone (who may use this) and ShowOnDashboard (where
// it appears).
//
// On READ, like applyLegacyMode beside it, so a deployment that never saves an
// agent again still behaves. Published agents keep behaving exactly as they
// did — everybody could use them and they had a card — which is both halves
// set. Idempotent: an already-split record has Exposed clear and is untouched.
func migrateExposedFlag(a AgentRecord) AgentRecord {
	if !a.Exposed {
		return a
	}
	a.Everyone, a.ShowOnDashboard = true, true
	a.Exposed = false
	return a
}

// applyLegacyMode maps the retired Mode == "orchestrator" agent type onto
// the independent Channel + Fleet flags, so pre-split records — Operator
// shadows and agents cloned from the Operator — keep working until the
// one-time migration rewrites them. New code never sets Mode; it reads
// Channel and Fleet. Idempotent: setting both flags true again is a no-op.
func applyLegacyMode(a AgentRecord) AgentRecord {
	if a.Mode == "orchestrator" {
		a.Cortex = true
		a.Fleet = true
	}
	return a
}

// enforceSubAgentPosture pins the structural "sub-agent" fields when
// OwnedBy is set. A sub-agent is a focused capability component called
// by its parent via dispatch — not a user-facing standalone surface —
// so certain fields are meaningless or actively harmful and we ignore
// the stored value:
//
//   - Hidden    forced true:  sub-agents must not appear in the global
//     fleet "Available agents" prompt block; they're reachable only via
//     the parent's implicit dispatch authority.
//   - Exposed   forced false: sub-agents have no public /agents/ surface
//   - PublicName    cleared:  same reason
//   - IntakeForm    cleared:  sub-agents receive structured input from
//     the parent, not from a user filling in a form
//   - Cortex     → false: a sub-agent reads no Cortex and its page shows
//     none; what would reach its Cortex goes to its top-level parent's
//     (agent_family.go)
//   - DisableExplicit / DisableInferred → true ONLY for stateless specialists.
//     A plain dispatched sub-agent is one-shot, so accumulated facts / Reference
//     Memory can't be meaningfully scoped and would contaminate fresh lookups.
//     BUT a parent-inheriting sub-agent (InheritParentTools) is the persistent,
//     often SCHEDULED kind — e.g. a "summarize between time periods" agent that
//     must remember its last checkpoint across runs — and one whose author set
//     KeepsMemory builds up what it learns across runs, so both KEEP both
//     memory layers (forced ON here, overriding any stale stored disable).
//
// Think is left untouched — it's a legitimate per-agent author choice.
// Posture is enforced at the runtime read path so even if the stored
// record drifts (Builder mistake, manual DB edit, old data) the runtime
// treats sub-agents correctly. Editor + Builder also discipline the
// write path so wrong values don't end up persisted in the first place.
// agentParentExists reports whether a sub-agent's OwnedBy parent still exists —
// either an in-code seed (may have no stored shadow) or a stored agent record.
// Used to detect orphaned sub-agents (parent gone) so they can be promoted.
func agentParentExists(db Database, parentID string) bool {
	if strings.TrimSpace(parentID) == "" {
		return false
	}
	if _, isSeed := seedAgentByID(parentID); isSeed {
		return true
	}
	return db.Get(agentsTable, parentID, &AgentRecord{})
}

func enforceSubAgentPosture(a AgentRecord) AgentRecord {
	if a.OwnedBy == "" {
		return a
	}
	a.Hidden = true
	a.Everyone, a.ShowOnDashboard = false, false
	a.PublicName = ""
	a.IntakeForm = nil
	a.Cortex = false
	// Its limits are its parent's (familyBudgets): what it spends and runs
	// counts against them, and a second set of knobs on the sub-agent was one
	// more place a cap could hide.
	a.ActionQuotas, a.DailySpendUSD = nil, 0
	if a.InheritParentTools || a.KeepsMemory {
		// Stateful sub-agent: memory ON so it can persist state (a checkpoint,
		// what it has learned) between runs. Its own, never the parent's.
		a.DisableExplicit = false
		a.DisableInferred = false
	} else {
		a.DisableExplicit = true
		a.DisableInferred = true
	}
	return a
}

// saveAgent upserts an agent record, stamping timestamps + ID on new
// records. Owner must be set by the caller. Seed-IDs are written
// under the same ID as user-owned shadow records (no forking) — this
// is what makes "Edit a seed, then Revert" work.
func saveAgent(db Database, a AgentRecord) (AgentRecord, error) {
	return saveAgentAs(db, a, "update")
}

// saveAgentAs is saveAgent with a note about what is doing the writing, filed
// against the version being REPLACED so an owner reading the history sees
// "edited instructions" or "rolled back to #4" next to each entry instead of a
// column of timestamps. Pass revisions.NoHistory to suppress the snapshot.
//
// Two functions rather than a reason on saveAgent, because saveAgent has ~50
// call sites and every one of them would otherwise have to have an opinion.
// Same split as core's SaveAppSpec / SaveAppSpecAs, for the same reason.
func saveAgentAs(db Database, a AgentRecord, reason string) (AgentRecord, error) {
	return writeAgent(db, a, reason)
}

// rollbackAgent restores a kept version of an agent. ref is a revision id
// ("4" or "#4"), a stamp, or empty for the most recent.
//
// A rollback is an ordinary save of an old value, which means the version it
// REPLACES is filed like any other. That is what keeps going back reversible:
// undo a rollback by rolling back again. Suppressing the snapshot here would
// make the first rollback the one edit nobody can undo, which is the wrong
// edit to make final.
//
// What comes back is the stored ROW, so a seed shadow returns as the overlay
// it was rather than as a resolved agent, and the save path recomputes
// overrides against the seed as it stands today. The invariants run too: an
// agent restored from before a framework rule existed comes back obeying it.
func rollbackAgent(db Database, id, ref string) (AgentRecord, error) {
	if db == nil || strings.TrimSpace(id) == "" {
		return AgentRecord{}, fmt.Errorf("rollback needs an agent")
	}
	rev, ok := revisions.Find(db, revisions.KindAgent, id, ref)
	if !ok {
		if ref = strings.TrimSpace(ref); ref != "" {
			return AgentRecord{}, fmt.Errorf("no kept version %q for this agent", ref)
		}
		return AgentRecord{}, fmt.Errorf("this agent has no kept versions yet")
	}
	var restored AgentRecord
	if err := json.Unmarshal(rev.Body, &restored); err != nil {
		return AgentRecord{}, fmt.Errorf("kept version #%d could not be read: %w", rev.Seq, err)
	}
	// The id travels with the body, but a ring is only ever written under the
	// id it belongs to, so trust the argument over the payload: a body that
	// somehow names another agent must not become a write to that agent.
	restored.ID = id
	// The guardrails stay as they are now. They keep a history of their own
	// (guardrail_history.go), and going back to an earlier persona must not
	// quietly put back the guardrails it had.
	var current AgentRecord
	if db.Get(agentsTable, id, &current) {
		guardrailSetOf(current).applyTo(&restored)
		// So does how far it reaches past its owner: publishing to everyone
		// and exposing it are an administrator's approval, and one an
		// administrator took back is not brought back by restoring a version
		// from before.
		restored.Everyone, restored.MCPExposed, restored.Exposed = current.Everyone, current.MCPExposed, current.Exposed
		// Nor who maintains it: a maintainer taken off is not put back by
		// going back to a version from before.
		restored.Maintainers = current.Maintainers
		// Nor a maintainer's tool fix: only the owner's keep or discard
		// settles one, and going back must not put back one discarded.
		restored.ToolFixes = current.ToolFixes
	}
	return saveAgentAs(db, restored, fmt.Sprintf("rolled back to #%d", rev.Seq))
}

// writeAgent is the single store write.
func writeAgent(db Database, a AgentRecord, reason string) (AgentRecord, error) {
	var prior AgentRecord
	if db != nil && a.ID != "" {
		db.Get(agentsTable, a.ID, &prior)
	}
	appEdit := a.appEdit
	saved, err := writeAgentOnce(db, a, reason)
	// appEdit is said by each save, never carried: a record handed back and
	// saved again later is not Builder's or Anvil's save any more.
	saved.appEdit = ""
	// A change to an app's agent is a change to the app (app_owned.go).
	if err == nil {
		if app := firstNonEmptyStr(prior.OwningApp, saved.OwningApp); app != "" && agentDefinitionChanged(prior, saved) {
			AppOwnedChanged(saved.Owner, app, "agent", saved.Name, appEdit)
		}
	}
	return saved, err
}

func writeAgentOnce(db Database, a AgentRecord, reason string) (AgentRecord, error) {
	if db == nil {
		return a, fmt.Errorf("db not initialized")
	}
	// Emptying a tool list never widens the agent: only an explicit "all"
	// does (allToolsMarker). Settled against the stored row, before anything
	// below reads the list as decided.
	{
		var prior AgentRecord
		if a.ID != "" {
			db.Get(agentsTable, a.ID, &prior)
		}
		a.AllowedTools = settleAllowedTools(prior.AllowedTools, a.AllowedTools)
		// An app's agent is the app's: what it is changes only through
		// Builder or Anvil, so a change goes through the app's checks,
		// history and approval. What a person does with it as they use it
		// (always allowing a tool, sharing it, hiding it) is not that, and
		// is left alone.
		if why := appAgentEditRefusal(prior, a); why != "" {
			return a, errors.New(why)
		}
	}
	// What the CALLER decided, recorded before the invariants below get a
	// vote. A rule that fires on save is the framework's decision, not the
	// user's, and recording it as an override would freeze that field against
	// every future framework change.
	a = recordSeedOverrides(a)
	// After the override record, so a pinned list is not mistaken for a
	// decision the caller made: it is the same decision, written by id.
	a.AllowedDispatchTargets, _ = pinDispatchTargetNames(db, a.Owner, a.AllowedDispatchTargets)
	if strings.TrimSpace(a.Name) == "" {
		return a, fmt.Errorf("name is required: give the agent a name")
	}
	if strings.TrimSpace(a.OrchestratorPrompt) == "" {
		return a, fmt.Errorf("orchestrator prompt is required: say how the agent works")
	}
	// Who may dispatch to it is one of three answers. Anything else used to
	// read as "anyone", the loosest, past the deployment's ceiling too.
	switch a.InboundMode = strings.TrimSpace(a.InboundMode); a.InboundMode {
	case inboundAny, inboundOnly, inboundNone:
	default:
		return a, fmt.Errorf("inbound_mode %q is not one of \"\" (any agent), %q or %q", a.InboundMode, inboundOnly, inboundNone)
	}
	if err := checkOwnedByChain(db, a); err != nil {
		return a, err
	}
	// Builder-specific invariants. Hidden must stay true — Builder's
	// authoring flows require the user directly (one-question-at-a-
	// time intake, ask_user_form, draft sessions), none of which
	// survive a fleet dispatch. Even if a shadow edit tried to flip
	// it, the dispatch path's isBuilderAgent gate already refuses;
	// forcing it here keeps the record consistent with the runtime.
	if isBuilderAgent(a.ID) {
		a.Hidden = true
	}
	if a.Hidden && !a.ShowOnDashboard && newlyHidden(db, a) {
		// Reachability DEFAULT (not an invariant): a Hidden agent is
		// orphaned if it's also unexposed — hidden from the fleet AND
		// absent from the dashboard leaves the owner no surface to reach
		// it. So flipping Hide ON defaults Exposed ON.
		//
		// newlyHidden is what makes this a default instead of a cage. The
		// rule used to run on EVERY save, so a Hidden agent could never be
		// un-exposed: the same save that set Exposed=false immediately flipped
		// it back, and the dashboard card the user was trying to remove
		// reappeared every time. The comment here promised "they can still
		// manually turn Exposed off after" — the code made that impossible.
		//
		// Now it fires only on the transition into Hidden (or on create), so
		// the default still lands once and the user's later choice sticks.
		// A CARD, not reach. Hiding an agent from the fleet list leaves its
		// owner no way to open it, and a shortcut fixes that; widening who
		// may use it never did, and doing so here was the old flag meaning
		// two things at once.
		a.ShowOnDashboard = true
	}
	// Drop the retired "orchestrator" mode marker on save. The record now
	// carries the split Cortex + Fleet flags explicitly (the form's toggles),
	// so applyLegacyMode must stop re-forcing Cortex=Fleet=true on every load —
	// which is exactly what kept a cloned-from-Operator cortex agent from ever
	// going Fleet-off, and therefore from being publishable. Saving the record
	// IS its one-time migration to the split model.
	a.Mode = ""
	// Whether a new agent's memory pools, written once at creation.
	settleNewAgentMemoryPool(db, &a)
	now := time.Now()
	if a.ID == "" {
		a.ID = UUIDv4()
		a.Created = now
		// A new agent takes the tools there are now and not, on its own,
		// every one approved later (AgentRecord.ToolsSettledAt).
		if a.ToolsSettledAt.IsZero() {
			a.ToolsSettledAt = now
		}
		// A new agent's dispatch policy is written down rather than left to
		// a blank that reads as Allow all: what the editor shows is what is
		// stored, and nothing reaches "all" without having been chosen.
		if strings.TrimSpace(a.DispatchMode) == "" {
			a.DispatchMode = effectiveDispatchMode(a)
		}
	}
	if a.Created.IsZero() {
		a.Created = now
	}
	a.Updated = now
	// Keep the version this save replaces. Read RAW rather than through
	// loadAgent: that one RESOLVES a seed shadow into the seed wearing this
	// record's overrides, and filing the resolved agent would mean a later
	// rollback wrote a resolved snapshot back as the overlay row, freezing
	// every framework-owned field at the value it happened to have today.
	// The row is what a rollback has to put back, so the row is what is kept.
	//
	// After the invariants above, not before: they are part of what a save
	// produces, and comparing a pre-invariant record against a stored
	// post-invariant one would report a change on every single write.
	if reason != revisions.NoHistory && a.ID != "" {
		var prior AgentRecord
		if db.Get(agentsTable, a.ID, &prior) && revisions.Differs(prior, a, "updated") {
			revisions.Push(db, revisions.KindAgent, a.ID, prior, prior.Updated, reason)
		}
	}
	// Who this save takes OFF the recipient list, read before the write that
	// replaces it. A share taken back has to take back what it enabled, and
	// for an agent that includes whatever a fan-out granted on its behalf.
	var dropped []string
	var poolPrior *AgentRecord
	if RootDB != nil && isShareableAgent(a, a.Owner) {
		var prior AgentRecord
		if db.Get(agentsTable, a.ID, &prior) {
			poolPrior = &prior
			// Users and maintainers both are lent the owner's keys
			// (lendByDefault), so leaving either list, and holding neither,
			// takes the lend back.
			before := append(append([]string{}, prior.AllowedUsers...), prior.Maintainers...)
			after := append(append([]string{}, a.AllowedUsers...), a.Maintainers...)
			dropped = leftBehind(ShareMembers(before, a.Owner), ShareMembers(after, a.Owner))
		}
	}
	db.Set(agentsTable, a.ID, a)
	// The peer-share index follows the record in the same write, so a share and
	// the lookup that finds it cannot disagree about who has access. Only for a
	// shareable agent: a seed or a sub-agent cannot be shared, so an entry for
	// one would be a row nothing can act on.
	if RootDB != nil && isShareableAgent(a, a.Owner) {
		peershare.SetRecipients(RootDB, SharedAgentsTable, a.Owner, a.ID, a.AllowedUsers)
		peershare.SetRecipients(RootDB, MaintainedAgentsTable, a.Owner, a.ID, a.Maintainers)
		// Who has just come under pooled memory is told what it means for
		// them (memory_pool.go).
		tellPoolChanges(poolPrior, a)
	}
	// Only the credential lends this agent's share made, which is the whole
	// reason they were recorded: a key the owner lent somebody by hand months
	// ago, for reasons of their own, is not this write's to claw back. Nothing
	// else needs taking back — an agent's other dependencies travel with it
	// and were never granted to anybody.
	if len(dropped) > 0 {
		if lines := withdrawAgentShare(a.Owner, a.ID, dropped); len(lines) > 0 {
			Log("[orchestrate.share] %q left %q, so what its share had granted came back: %s",
				strings.Join(dropped, ", "), a.Name, strings.Join(lines, "; "))
		}
	}
	// Hand back what a load would now give, not the row that went to storage.
	// For a seed shadow those differ: the row is a full snapshot, while the
	// agent is the seed wearing this record's overrides, so returning the row
	// would report values a subsequent read does not agree with.
	if seed, ok := seedAgentByID(a.ID); ok && !isBuilderAgent(a.ID) {
		return resolveSeedShadow(seed, a), nil
	}
	return resolveShapeInstance(a), nil
}

// recordSeedOverrides stamps an overlay record with the fields it has decided
// for itself, so every OTHER field keeps tracking what it came from. Two kinds
// of record are overlays: a seed shadow, and an instance that tracks a shape.
// Anything else is returned untouched, because an agent built from a brief is
// a whole agent and not an overlay on anything.
//
// Recomputed on every save rather than accumulated, which gives revert for
// free: set a field back to the framework's value and it stops being an
// override, so the next improvement to it lands.
//
// Builder is excluded because it resolves through applyBuilderDeploymentState,
// the inverse policy: an allowlist of what the deployment owns rather than a
// list of what the user changed.
func recordSeedOverrides(a AgentRecord) AgentRecord {
	if isBuilderAgent(a.ID) {
		return a
	}
	if seed, ok := seedAgentByID(a.ID); ok {
		a.OverriddenFields = agentOverrides(seed, a, frameworkOwnedSeedFields(seed.ID))
		a.OverlayRev = 1
		return a
	}
	if a.ShapeID == "" {
		return a
	}
	if base, ok := shapeBaseRecord(a.ShapeID); ok {
		a.OverriddenFields = instanceOverrides(base, a)
		a.OverlayRev = 1
		return a
	}
	// A shape that no longer exists: keep the record standing alone rather
	// than tracking something unresolvable.
	a.ShapeID = ""
	return a
}

// listAgents returns agents visible to the given user — their own
// records plus every seed (merged with the user's shadow when one
// exists). Sorted by name for stable display. Each seed appears
// exactly once: shadowed seeds show the user's tweaks; un-shadowed
// seeds show the in-code defaults.
func listAgents(db Database, owner string) []AgentRecord {
	if db == nil {
		return nil
	}
	out := make([]AgentRecord, 0)
	seen := map[string]bool{}
	// Pass 1: walk the user's own records.
	for _, k := range db.Keys(agentsTable) {
		var a AgentRecord
		if !db.Get(agentsTable, k, &a) {
			continue
		}
		// Seed shadows: route through loadAgent so framework-owned fields
		// (prompt, description, Mode) are refreshed from the in-code seed
		// instead of frozen at whatever the shadow captured. Without this a
		// Mode-less shadow would hide the orchestrator nav for the Operator.
		// This MUST run before the seedOwner skip below: a shadow created by a
		// scope mutation on a virgin seed inherits the seed's Owner=seedOwner
		// marker (that marker is load-bearing elsewhere, so we don't rewrite
		// it), and culling it as "stale" would drop the user's scope decisions
		// (denied credential / pipeline / tool) and re-add the pristine seed —
		// the "can't unselect Builder/seed via api scope" bug.
		if _, isSeed := seedAgentByID(a.ID); isSeed {
			if merged, ok := loadAgent(db, a.ID); ok {
				out = append(out, merged)
				seen[a.ID] = true
				continue
			}
		}
		// A tracking instance reads its unclaimed fields from its shape. This
		// listing walks rows directly rather than through loadAgent, so
		// without this the picker and every scope surface would show the
		// values frozen at the moment the agent was created.
		a = resolveShapeInstance(a)
		// Skip stale rows from the pre-shadow era when NON-seed records were
		// installed into per-user sub-stores with Owner=seedOwner.
		// Migration drops them on first list, but harden anyway.
		if a.Owner == seedOwner {
			continue
		}
		// Orphaned-sub-agent self-heal: OwnedBy points at a parent that no longer
		// exists (parent deleted before the cascade fix, cross-owner, legacy data).
		// A sub-agent is pinned Hidden, so an orphan is INVISIBLE and unmanageable —
		// promote it to a top-level agent (clear OwnedBy + un-hide) so it surfaces
		// and can be kept or deleted. Persisted once; after that it's a normal
		// agent and this never fires for it again.
		if a.OwnedBy != "" && !agentParentExists(db, a.OwnedBy) {
			a.OwnedBy = ""
			a.Hidden = false
			_, _ = saveAgent(db, a)
		}
		out = append(out, enforceSubAgentPosture(a))
		seen[a.ID] = true
	}
	// Pass 2: in-code seeds that the user hasn't shadowed. Adds the
	// framework default so every seed slot always has one entry in
	// the dropdown.
	for _, seed := range seedAgents() {
		if seen[seed.ID] {
			continue
		}
		out = append(out, enforceSubAgentPosture(seed))
	}
	sortAgentsByName(out)
	return out
}

// sortAgentsByName orders a listing by name, and by id where names tie. The
// store's key order is not stable across processes, so an unstable sort on
// name alone left two same-named agents in whatever order they arrived, and
// every surface that picked "the first" one (a listing, a name lookup) picked
// differently from one run to the next.
func sortAgentsByName(out []AgentRecord) {
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
}

// deleteAgent removes an agent. For seed-IDs the row is a shadow
// (user's customization); deleting it reverts the agent to the
// in-code default. For non-seed IDs the agent record, its session
// bucket, AND the per-(user, agent) memory + knowledge are all
// wiped — leaving those behind made the LLM see references to
// agents the user thought they'd deleted (memory notes prepended
// to every turn's prompt, knowledge chunks surfacing in semantic
// search, etc.). No-op on a virgin seed (no shadow row to remove).
func deleteAgent(db Database, id, owner string) error {
	orphaned, err := deleteAgentReporting(db, id, owner)
	// Fired from the top-level entry points rather than inside the recursive
	// body, so a cascade of sub-agent deletes queues one set of suggestions
	// for the whole operation instead of one per level.
	if err == nil {
		noteOrphanedToolMemory(db, owner, orphaned)
	}
	return err
}

// deleteAgentReporting is deleteAgent plus the names of any tools the delete
// took out of every catalog (the agent was their last carrier, so they went
// to the orphan pool). Cascaded sub-agent deletes contribute theirs too.
//
// The list exists because the drop was otherwise silent everywhere it
// mattered: the tool stopped being callable by ANY agent, no surface said so,
// and a model that had used it before went looking for other ways to reach
// it — inventing a shell invocation for a tool that no longer existed. A
// delete that removes capability has to say which capability it removed.
func deleteAgentReporting(db Database, id, owner string) ([]string, error) {
	// An app agent is its app's: Scribe cannot write a guide without its
	// Guide Author. Deleting it went down the seed path below, which reverts
	// the person's copy AND drops its memory and knowledge. Reset to default
	// (resetAppAgent) is the way back, and it keeps those.
	if spec, isApp := appagents.AppAgentByID(id); isApp {
		return nil, fmt.Errorf("%s belongs to %s and cannot be deleted; Reset to default, in %s's Agent settings, puts it back as the app set it up", chFirst(spec.Name, id), chFirst(spec.OwningApp, "its app"), chFirst(spec.OwningApp, "its app"))
	}
	if isSeedID(id) {
		// Shadow record (if any) is owned by the user; nothing to
		// guard since the user is mutating their own copy.
		if exists := db.Get(agentsTable, id, &AgentRecord{}); !exists {
			return nil, fmt.Errorf("agent %q is at framework defaults (nothing to revert)", id)
		}
		db.Unset(agentsTable, id)
		// A seed revert ALSO drops the user's accumulated memory +
		// knowledge under that agent — those were tied to the
		// customized persona the user is throwing away. Keeping
		// them would make the reverted-default agent inherit the
		// shadow's accumulated context, which contradicts "revert
		// to defaults".
		dropAgentSideData(db, owner, id)
		return nil, nil
	}
	a, ok := loadAgent(db, id)
	if !ok {
		return nil, fmt.Errorf("agent %q not found", id)
	}
	if a.Owner != owner {
		return nil, fmt.Errorf("agent %q is not yours", id)
	}
	// Agent-scoped tools live INSIDE this record, so they'd vanish with it.
	// Capture any that aren't also global into the owner's orphan pool so the
	// admin can re-home or discard them deliberately (Orphaned Tools surface).
	orphaned := captureOrphanedTools(db, owner, a)
	// Cascade-delete sub-agents — anything where OwnedBy points at the
	// agent being deleted. Recursive (a sub-agent that owns its own
	// sub-agents propagates the delete down). Idempotent: a sub-agent
	// already gone (manual delete prior) is just skipped. Owned
	// children's session buckets, memory, knowledge get cleaned up by
	// the recursive deleteAgent call's normal path.
	for _, k := range db.Keys(agentsTable) {
		if k == id {
			continue
		}
		var child AgentRecord
		if !db.Get(agentsTable, k, &child) {
			continue
		}
		if child.OwnedBy == id && child.Owner == owner {
			Log("[orchestrate.agents] cascade-deleting sub-agent %q (owned_by=%q)", child.Name, a.Name)
			childOrphans, _ := deleteAgentReporting(db, child.ID, owner)
			orphaned = append(orphaned, childOrphans...)
		}
	}
	// Clear cross-references so a deleted agent doesn't dangle in the fleet:
	// channels that route to it, monitors / standing agents that wake it, and —
	// importantly — every OTHER agent's dispatch allowlist that names it. A stale
	// id left in an allowlist keeps that agent in restrict-mode, which hides all
	// NON-listed agents (so a freshly added/imported agent silently won't appear
	// as available). Channels/monitors/standing agents live in RootDB.
	for _, ch := range ListChannelsForAgent(RootDB, owner, id) {
		DeleteChannel(RootDB, owner, ch.ID)
	}
	// Monitors / standing agents that target the deleted agent are NOT removed —
	// silently losing them is the friction we're avoiding. Mark them broken +
	// paused (cancels their live schedule) so they survive, show a "needs relink"
	// state in the console, and can be re-pointed at a live agent or deleted
	// deliberately.
	for _, m := range ListEventMonitors(RootDB, owner) {
		if m.WakeAgent == id {
			MarkEventMonitorBroken(RootDB, owner, m.Name,
				fmt.Sprintf("wakes deleted agent %q", a.Name))
		}
	}
	for _, s := range ListStandingAgents(RootDB, owner) {
		if s.AgentID == id {
			MarkStandingAgentBroken(RootDB, owner, s.Name,
				fmt.Sprintf("runs deleted agent %q", a.Name))
		}
	}
	_ = pipelineScheduleGuard // see pipelineDeleted: the same rule for a pipeline target
	// Recurring tasks have no stored record — they live only as scheduler
	// entries — so "keep, don't drop" means cancelling the live entry and re-arming
	// a dormant broken one (parkRecurringBroken) rather than a mark-in-place.
	for _, row := range listAgentRecurringTasks(owner, id) {
		UnscheduleTask(row.TaskID)
		parkRecurringBroken(row.Payload, fmt.Sprintf("its agent %q was deleted", a.Name))
	}
	for _, k := range db.Keys(agentsTable) {
		if k == id {
			continue
		}
		var other AgentRecord
		if !db.Get(agentsTable, k, &other) || other.Owner != owner || len(other.AllowedDispatchTargets) == 0 {
			continue
		}
		var kept []string
		changed := false
		for _, t := range other.AllowedDispatchTargets {
			if t == id {
				changed = true
				continue
			}
			kept = append(kept, t)
		}
		if changed {
			other.AllowedDispatchTargets = kept
			_, _ = saveAgent(db, other)
		}
	}
	dropChatSessionBucket(db, id)
	db.Unset(agentsTable, id)
	// The history goes with the agent. Left behind it is a ring nothing can
	// name again, and an agent that later reused the id would inherit it.
	revisions.Delete(db, revisions.KindAgent, id)
	dropAgentSideData(db, owner, id)
	if len(orphaned) > 0 {
		Warn("[orchestrate.agents] deleting %q left %d tool(s) callable by NO agent: %s. Re-home them in Admin › Orphaned Tools or they stay dark.",
			a.Name, len(orphaned), strings.Join(orphaned, ", "))
	}
	return orphaned, nil
}

// dropAgentSideData wipes per-(user, agent) state that lives outside
// the AgentRecord + sessions bucket. Called on full delete (record +
// state goes) and seed revert (the shadow's state was specific to
// the customized version, doesn't belong to the framework default).
//
// Four stores get cleaned:
//
//   - Memory facts: MemoryFactsTable namespace "agent:<agent_id>" in
//     the per-user db — live rows AND tombstones. Without this an
//     agent delete stranded the whole fact store, and recreating an
//     agent under the same ID resurrected the old one's memory.
//   - Entity graph: GraphEntityTable/GraphEdgeTable under the same
//     namespace (populated by link_entities + auto-extraction).
//   - Knowledge topics accumulator: orchestrate_knowledge_topics
//     keyed by "<user>:<agent_id>".
//   - Embedded chunks: EmbeddedChunks rows with Source starting with
//     "orchestrate:<user>:<agent_id>" (every topic-suffixed variant
//     belongs to this agent). Scanned in one pass against AuthDB
//     since chunks live in the deployment-wide vector store.
func dropAgentSideData(db Database, owner, agentID string) {
	if db == nil || owner == "" || agentID == "" {
		return
	}
	key := owner + ":" + agentID
	ns := factsNamespace(agentID)
	if n := WipeMemoryFactNamespace(db, ns); n > 0 {
		Log("[orchestrate.agents] dropped %d memory fact(s) for deleted agent %s/%s", n, owner, agentID)
	}
	if ents, edges := WipeGraphNamespace(db, ns); ents+edges > 0 {
		Log("[orchestrate.agents] dropped graph for deleted agent %s/%s (%d entities, %d edges)", owner, agentID, ents, edges)
	}
	db.Unset(knowledgeTopicsTable, key)
	dropPoolRemovals(db, agentID)

	// Knowledge chunks are ingested into VectorDB (knowledge.go), and this
	// used to clear AuthDB, where they lived before that move: a deleted
	// agent's knowledge stayed in the vector store, searchable by source. Both
	// are cleared, so chunks from before the move go too.
	var stores []Database
	if VectorDB != nil {
		stores = append(stores, VectorDB)
	}
	if AuthDB != nil {
		if a := AuthDB(); a != nil {
			stores = append(stores, a)
		}
	}
	if len(stores) == 0 {
		return
	}
	prefix := knowledgeSource(owner, agentID, "")
	// Legacy agent-shared bucket — removed as a live surface but
	// still wiped on agent delete to clean up any stranded chunks
	// from before the move to attached collections.
	sharedPrefix := "agent-shared:" + agentID
	// Match either the bare per-(user, agent) source OR any
	// topic-suffixed variant. Both forms share the prefix. Also
	// wipe the admin-curated agent-shared bucket — when the agent
	// itself is deleted, its shared KB has nowhere to live.
	removed := 0
	for _, store := range stores {
		removed += DeleteChunksWhere(store, func(x EmbeddedChunk) bool {
			return sourceInScope(x.Source, prefix) || x.Source == sharedPrefix
		})
	}
	if removed > 0 {
		Log("[orchestrate.agents] dropped %d knowledge chunk(s) for deleted agent %s/%s", removed, owner, agentID)
	}
}

// appAgentEditRefusal is why a save of a may not change it, or "": the
// definition of an app's agent (or making an agent an app's, or taking it
// out of one) changes only by Builder or Anvil (AgentRecord.appEdit).
func appAgentEditRefusal(prior, a AgentRecord) string {
	app := firstNonEmptyStr(strings.TrimSpace(prior.OwningApp), strings.TrimSpace(a.OwningApp))
	if app == "" || a.appEdit != "" || !agentDefinitionChanged(prior, a) {
		return ""
	}
	name := firstNonEmptyStr(strings.TrimSpace(prior.Name), strings.TrimSpace(a.Name), "This agent")
	return fmt.Sprintf("%s is part of the app %q: change it with Builder or Anvil, which run the app's checks and keep its history", name, app)
}

// agentDefinitionChanged reports whether what an agent is changed between
// prior and next. Everything counts but what is bookkeeping or the choices
// of whoever uses it, named here; a field added later counts until it is
// named, so the boundary fails closed.
func agentDefinitionChanged(prior, next AgentRecord) bool {
	strip := func(a AgentRecord) []byte {
		a.ID, a.Owner, a.Created, a.Updated = "", "", time.Time{}, time.Time{}
		a.appEdit = ""
		// Builder's own notes on the agent, and what records the framework
		// keeps on it.
		a.BuildNotes, a.PendingApproval, a.OverriddenFields, a.OverlayRev, a.ShapeID = "", false, nil, 0, ""
		// Who sees and shares it.
		a.Hidden, a.ShowOnDashboard, a.Everyone = false, false, false
		a.AllowedUsers, a.Maintainers = nil, nil
		a.ShareHoldCortex, a.ShareHoldReference, a.ShareMemoryExplicit, a.ShareNoUploads = false, false, false, false
		a.ShareCortex, a.ShareReference, a.ShareNotes, a.ShareUploads = "", "", "", ""
		// The permissions a person grants it as they use it.
		a.AutoApproveTools, a.NoUnattendedTools, a.AuthorizedIdentities = nil, nil, nil
		a.GuardrailExceptions, a.GuardrailDeclines = nil, nil
		b, _ := json.Marshal(a)
		return b
	}
	return !bytes.Equal(strip(prior), strip(next))
}
