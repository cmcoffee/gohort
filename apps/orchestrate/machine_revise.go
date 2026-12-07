// Applying a change to a machine already on screen, and making a new one:
// the save path the record conversation's Apply and Create use
// (definition_assist.go). Builder proposes the whole machine; the person
// reviews it beside the conversation (machineChanges) and applies it here.
//
// The contract: nothing is saved until it is applied; the ID and every
// setting a proposal does not describe survive; what changed is REPORTED in
// steps rather than as the word "revised"; and the version it replaced can
// be put back. A new machine with problems still saves: the editor's
// checklist is where they belong.

package orchestrate

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// withMachineRevision is def with a revision's parts in place of its own:
// name, description, start and steps. Everything else (who it is shared
// with, its flags, its deny list, its identity) stays the stored
// definition's. A revision used to be saved whole, and the drafter writes
// none of those, so each one quietly dropped them.
func withMachineRevision(def, rev MachineDef) MachineDef {
	out := def
	if name := strings.TrimSpace(rev.Name); name != "" {
		out.Name = name
	}
	out.Description = rev.Description
	out.Start = rev.Start
	out.Phases = rev.Phases
	return out
}

// machineSettings are the two settings a proposal may carry that decide what
// kind of machine it is: whether it runs unattended, and whether every
// message starts at the first step. Left out of a proposal (nil), the stored
// value stays, as with the machine tool's own update. Without them a machine
// made in a record conversation could not be unattended: Builder validated it
// unattended, and the proposal saved it conversing, with a checklist saying no
// step waits for the person.
type machineSettings struct {
	Unattended       *bool `json:"unattended,omitempty"`
	RouteEachMessage *bool `json:"route_each_message,omitempty"`
}

// machineSettingsOf reads the settings a proposal's arguments state.
func machineSettingsOf(args map[string]any) machineSettings {
	flag := func(key string) *bool {
		v, present := args[key]
		if !present || v == nil {
			return nil
		}
		on := v == true || strings.EqualFold(strings.TrimSpace(fmt.Sprint(v)), "true")
		return &on
	}
	return machineSettings{Unattended: flag("unattended"), RouteEachMessage: flag("route_each_message")}
}

// yesNo is a setting's value as the review shows it.
func yesNo(on bool) string {
	if on {
		return "yes"
	}
	return "no"
}

// apply is def with the stated settings in place.
func (ms machineSettings) apply(def MachineDef) MachineDef {
	if ms.Unattended != nil {
		def.Unattended = *ms.Unattended
	}
	if ms.RouteEachMessage != nil {
		def.RouteEachMessage = *ms.RouteEachMessage
	}
	return def
}

// machineRevise applies a proposal: the machine as stored with the
// proposal's parts in place, the version before kept for Undo.
//
//	POST /api/machines/{id}/revise {"proposal": {...}, "from": "..."} → {id, name, changed[], checklist}
func (T *OrchestrateApp) machineRevise(c *jsonapi.Call, body struct {
	Proposal MachineDef      `json:"proposal"`
	Settings machineSettings `json:"settings"`
	From     string          `json:"from"`
}) (any, error) {
	mc, perr := T.machineAt(c)
	if perr != nil {
		return nil, perr
	}
	if err := mc.editable("revise"); err != nil {
		return nil, err
	}
	udb, user, def := mc.ed.db, mc.ed.owner, mc.def
	if len(body.Proposal.Phases) == 0 {
		return nil, jsonapi.BadRequest("the proposal has no steps")
	}
	// Drafted against a version that is no longer the stored one: applying
	// it would quietly undo whatever changed in between.
	if body.From != definitionFingerprint(def) {
		return nil, jsonapi.Status(http.StatusConflict, "the machine changed after this was drafted: ask for the change again")
	}
	before := def
	before.Previous = nil // one deep: the snapshot must not carry its own
	after := body.Settings.apply(withMachineRevision(def, body.Proposal))
	after.Owner = user
	after.Previous = &before

	saved, err := SaveMachineDefBy(udb, after, "update", "")
	if err != nil {
		return nil, jsonapi.Forbidden(err.Error())
	}
	changed := describeMachineChange(before, saved)
	Log("[orchestrate.machines] user=%q revised machine %q (id=%s): %s", user, saved.Name, saved.ID,
		strings.Join(changed, "; "))
	return map[string]any{
		"id": saved.ID, "name": saved.Name,
		"changed":   changed,
		"checklist": saved.Problems(),
	}, nil
}

// machineChanges is a proposal's review: each step it adds, removes or
// changes, as it is and as it would be, in the order the machine runs them.
func machineChanges(before, after MachineDef) []defChange {
	var out []defChange
	if before.Name != after.Name {
		out = append(out, defChange{Label: "Name", Current: before.Name, Value: after.Name})
	}
	if before.Description != after.Description {
		out = append(out, defChange{Label: "Description", Current: before.Description, Value: after.Description})
	}
	if before.StartPhase() != after.StartPhase() {
		out = append(out, defChange{Label: "Where it starts", Current: before.StartPhase(), Value: after.StartPhase()})
	}
	if before.Unattended != after.Unattended {
		out = append(out, defChange{Label: "Runs unattended", Current: yesNo(before.Unattended), Value: yesNo(after.Unattended)})
	}
	if before.RouteEachMessage != after.RouteEachMessage {
		out = append(out, defChange{Label: "Every message starts at the first step", Current: yesNo(before.RouteEachMessage), Value: yesNo(after.RouteEachMessage)})
	}
	was := map[string]MachinePhase{}
	for _, p := range before.Phases {
		was[p.Name] = p
	}
	is := map[string]bool{}
	for _, p := range after.Phases {
		is[p.Name] = true
		old, existed := was[p.Name]
		switch {
		case !existed:
			out = append(out, defChange{Label: "New step " + strconv.Quote(p.Name), Value: definitionJSON(p)})
		default:
			if old.Prompt != p.Prompt {
				out = append(out, defChange{Label: "Step " + strconv.Quote(p.Name) + ": instructions", Current: old.Prompt, Value: p.Prompt})
			}
			// Not wiring, and not instructions, so neither of the others
			// shows it: a change to a step's one line alone was reviewed
			// as no change at all, with nothing to apply.
			if old.Desc != p.Desc {
				out = append(out, defChange{Label: "Step " + strconv.Quote(p.Name) + ": description", Current: old.Desc, Value: p.Desc})
			}
			if !samePhaseWiring(old, p) {
				ow, nw := old, p
				ow.Prompt, nw.Prompt = "", ""
				out = append(out, defChange{Label: "Step " + strconv.Quote(p.Name) + ": settings", Current: definitionJSON(ow), Value: definitionJSON(nw)})
			}
		}
	}
	for _, p := range before.Phases {
		if !is[p.Name] {
			out = append(out, defChange{Label: "Removed step " + strconv.Quote(p.Name), Current: definitionJSON(p)})
		}
	}
	return out
}

// machineUndo puts back the definition a revision replaced.
func (T *OrchestrateApp) machineUndo(c *jsonapi.Call, _ struct{}) (any, error) {
	mc, perr := T.machineAt(c)
	if perr != nil {
		return nil, perr
	}
	if err := mc.editable("undo a change to"); err != nil {
		return nil, err
	}
	udb, user, def := mc.ed.db, mc.ed.owner, mc.def
	if def.Previous == nil {
		return nil, jsonapi.BadRequest("there is no revision to undo")
	}
	back := *def.Previous
	back.ID = def.ID
	back.Owner = user
	// Who it reaches is not part of the revision: it is changed through
	// sharing and the publish request, never put back by an undo.
	back.AllowedUsers, back.Editors, back.Published = def.AllowedUsers, def.Editors, def.Published
	back.Created = def.Created
	// One step, deliberately. Keeping the revision as the new snapshot
	// would make undo a toggle, which is a different promise: somebody
	// pressing it twice expects to be where they started, not back where
	// they undid from.
	back.Previous = nil
	saved, err := SaveMachineDefBy(udb, back, "update", "")
	if err != nil {
		return nil, jsonapi.Forbidden(err.Error())
	}
	Log("[orchestrate.machines] user=%q undid the last revision of machine %q (id=%s)", user, saved.Name, saved.ID)
	return map[string]any{"id": saved.ID, "name": saved.Name, "checklist": saved.Problems()}, nil
}

// describeMachineChange says what a revision actually did, in steps.
//
// The reply has to be checkable against the machine on screen. "Revised"
// is not: a model that ignored the instruction and one that followed it
// produce the same word, and the whole risk of this door is a rewrite
// nobody asked for.
func describeMachineChange(before, after MachineDef) []string {
	was := map[string]MachinePhase{}
	for _, p := range before.Phases {
		was[p.Name] = p
	}
	is := map[string]MachinePhase{}
	for _, p := range after.Phases {
		is[p.Name] = p
	}
	var added, removed, edited []string
	for name, p := range is {
		old, existed := was[name]
		switch {
		case !existed:
			added = append(added, name)
		case old.Prompt != p.Prompt:
			edited = append(edited, name+" (instructions)")
		case !samePhaseWiring(old, p):
			edited = append(edited, name+" (wiring)")
		case old.Desc != p.Desc:
			edited = append(edited, name+" (description)")
		}
	}
	for name := range was {
		if _, still := is[name]; !still {
			removed = append(removed, name)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(edited)

	var out []string
	if len(added) > 0 {
		out = append(out, "added "+strings.Join(added, ", "))
	}
	if len(removed) > 0 {
		out = append(out, "removed "+strings.Join(removed, ", "))
	}
	if len(edited) > 0 {
		out = append(out, "changed "+strings.Join(edited, ", "))
	}
	if before.Name != after.Name {
		out = append(out, "renamed the machine to "+strconv.Quote(after.Name))
	}
	if before.StartPhase() != after.StartPhase() {
		out = append(out, "it now starts in "+after.StartPhase())
	}
	if before.Unattended != after.Unattended {
		out = append(out, map[bool]string{true: "it now runs unattended", false: "it no longer runs unattended"}[after.Unattended])
	}
	if before.RouteEachMessage != after.RouteEachMessage {
		out = append(out, map[bool]string{true: "every message now starts at the first step", false: "a message no longer starts at the first step"}[after.RouteEachMessage])
	}
	if len(out) == 0 {
		out = append(out, "nothing: the revision came back identical to what was there")
	}
	return out
}

// samePhaseWiring compares everything about a phase except its prose, so
// "changed X (wiring)" means something a picture would show.
func samePhaseWiring(a, b MachinePhase) bool {
	a.Prompt, b.Prompt = "", ""
	a.Desc, b.Desc = "", ""
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// newMachineCreate saves the draft the person chose to create, as a new
// machine of their own. Only what a draft carries is taken (name,
// description, start, steps), since it comes back from the page. A draft
// with problems still saves: the editor's checklist is where they belong.
//
//	POST /api/machines/new/revise {"proposal": {...}} → {id, name, checklist}
func (T *OrchestrateApp) newMachineCreate(c *jsonapi.Call, body struct {
	Proposal MachineDef      `json:"proposal"`
	Settings machineSettings `json:"settings"`
}) (any, error) {
	if len(body.Proposal.Phases) == 0 {
		return nil, jsonapi.BadRequest("the draft has no steps")
	}
	def := body.Settings.apply(withMachineRevision(MachineDef{}, body.Proposal))
	def.Owner = c.User
	if strings.TrimSpace(def.Name) == "" {
		def.Name = "Drafted machine"
	}
	saved, err := SaveMachineDefBy(c.UDB, def, "update", "")
	if err != nil {
		return nil, jsonapi.Forbidden(err.Error())
	}
	Log("[orchestrate.machines] user=%q made machine %q with the assistant (id=%s, %d steps, %d problems left)",
		c.User, saved.Name, saved.ID, len(saved.Phases), len(saved.Problems()))
	return map[string]any{"id": saved.ID, "name": saved.Name, "checklist": saved.Problems()}, nil
}
