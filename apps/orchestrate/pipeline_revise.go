// Applying a change to a pipeline that already exists, and making a new one:
// the save path the record conversation's Apply and Create use
// (definition_assist.go). Builder proposes the whole pipeline; the person
// reviews it beside the conversation (pipelineChanges) and applies it here.
//
// The machine version (machine_revise.go) with one real difference: a
// pipeline is VALIDATED at every door, so a revision that would not run is
// refused rather than stored, and the reason says why.

package orchestrate

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// withPipelineRevision is def with a revision's parts in place of its own:
// name, description and stages. Everything else (who it is shared with,
// its follow-ups, its suggestion, its flags, its identity) stays the
// stored definition's. A revision used to be saved whole, and the drafter
// writes none of those, so each one quietly dropped them.
func withPipelineRevision(def, rev PipelineDef) PipelineDef {
	out := def
	if name := strings.TrimSpace(rev.Name); name != "" {
		out.Name = name
	}
	out.Description = rev.Description
	out.Stages = rev.Stages
	return out
}

// pipelineRevise applies a proposal: the pipeline as stored with the
// proposal's parts in place, refused unless it runs, the version before
// kept for Undo.
//
//	POST /api/pipelines/{id}/revise {"proposal": {...}, "from": "..."} → {id, name, changed[]}
func (T *OrchestrateApp) pipelineRevise(c *jsonapi.Call, body struct {
	Proposal PipelineDef `json:"proposal"`
	From     string      `json:"from"`
}) (any, error) {
	p, perr := T.pipelineAt(c)
	if perr != nil {
		return nil, perr
	}
	if err := p.editable("revise"); err != nil {
		return nil, err
	}
	udb, user, def := p.ed.db, p.ed.owner, p.def
	if len(body.Proposal.Stages) == 0 {
		return nil, jsonapi.BadRequest("the proposal has no stages")
	}
	if body.From != definitionFingerprint(def) {
		return nil, jsonapi.Status(http.StatusConflict, "the pipeline changed after this was drafted: ask for the change again")
	}
	after := withPipelineRevision(def, body.Proposal)
	// Validated at every door, this one included: the proposal came back
	// from the page.
	if verr := after.Validate(); verr != nil {
		return nil, jsonapi.BadRequest("this change would not run, so nothing was saved:\n" + verr.Error())
	}
	before := def
	before.Previous = nil // one deep
	after.Owner = user
	after.Previous = &before

	saved, err := SavePipelineDefBy(udb, after, "update", "")
	if err != nil {
		return nil, jsonapi.Forbidden(err.Error())
	}
	changed := describePipelineChange(before, saved)
	Log("[orchestrate.pipelines] user=%q revised pipeline %q (id=%s): %s", user, saved.Name, saved.ID,
		strings.Join(changed, "; "))
	return map[string]any{"id": saved.ID, "name": saved.Name, "changed": changed}, nil
}

// pipelineChanges is a proposal's review: each stage it adds, removes or
// changes, as it is and as it would be, in the order the pipeline runs them.
func pipelineChanges(before, after PipelineDef) []defChange {
	var out []defChange
	if before.Name != after.Name {
		out = append(out, defChange{Label: "Name", Current: before.Name, Value: after.Name})
	}
	if before.Description != after.Description {
		out = append(out, defChange{Label: "Description", Current: before.Description, Value: after.Description})
	}
	was := map[string]PipelineStage{}
	for _, s := range before.Stages {
		was[s.Name] = s
	}
	is := map[string]bool{}
	for _, s := range after.Stages {
		is[s.Name] = true
		old, existed := was[s.Name]
		switch {
		case !existed:
			out = append(out, defChange{Label: "New stage " + strconv.Quote(s.Name), Value: definitionJSON(s)})
		default:
			if old.Prompt != s.Prompt {
				out = append(out, defChange{Label: "Stage " + strconv.Quote(s.Name) + ": instructions", Current: old.Prompt, Value: s.Prompt})
			}
			if !samePipelineWiring(old, s) {
				ow, nw := old, s
				ow.Prompt, nw.Prompt = "", ""
				out = append(out, defChange{Label: "Stage " + strconv.Quote(s.Name) + ": settings", Current: definitionJSON(ow), Value: definitionJSON(nw)})
			}
		}
	}
	for _, s := range before.Stages {
		if !is[s.Name] {
			out = append(out, defChange{Label: "Removed stage " + strconv.Quote(s.Name), Current: definitionJSON(s)})
		}
	}
	// The order alone can change: the same stages, run in another order.
	if len(out) == 0 && len(before.Stages) == len(after.Stages) {
		var a, b []string
		for i := range before.Stages {
			a, b = append(a, before.Stages[i].Name), append(b, after.Stages[i].Name)
		}
		if strings.Join(a, "\n") != strings.Join(b, "\n") {
			out = append(out, defChange{Label: "The order of the stages", Current: strings.Join(a, "\n"), Value: strings.Join(b, "\n")})
		}
	}
	return out
}

// pipelineUndo puts back the definition a revision replaced.
func (T *OrchestrateApp) pipelineUndo(c *jsonapi.Call, _ struct{}) (any, error) {
	p, perr := T.pipelineAt(c)
	if perr != nil {
		return nil, perr
	}
	if err := p.editable("undo a change to"); err != nil {
		return nil, err
	}
	udb, user, def := p.ed.db, p.ed.owner, p.def
	if def.Previous == nil {
		return nil, jsonapi.BadRequest("there is no revision to undo")
	}
	back := *def.Previous
	back.ID = def.ID
	back.Owner = user
	// Who it reaches is not part of the revision: it is changed through
	// sharing and the publish request, never put back by an undo.
	back.AllowedUsers, back.Editors, back.Published = def.AllowedUsers, def.Editors, def.Published
	// One step, deliberately: keeping the revision as the new snapshot
	// would make undo a toggle, which promises something else.
	back.Previous = nil
	saved, err := SavePipelineDefBy(udb, back, "update", "")
	if err != nil {
		return nil, jsonapi.Forbidden(err.Error())
	}
	Log("[orchestrate.pipelines] user=%q undid the last revision of pipeline %q", user, saved.Name)
	return map[string]any{"id": saved.ID, "name": saved.Name}, nil
}

// describePipelineChange says what a revision actually did, in stages.
//
// The reply has to be checkable against the pipeline on screen.
// "Revised" is not: a model that ignored the instruction and one that
// followed it produce the same word, and the risk of this door is a
// rewrite nobody asked for.
func describePipelineChange(before, after PipelineDef) []string {
	was := map[string]PipelineStage{}
	for _, s := range before.Stages {
		was[s.Name] = s
	}
	is := map[string]PipelineStage{}
	for _, s := range after.Stages {
		is[s.Name] = s
	}
	var added, removed, edited []string
	for name, s := range is {
		old, existed := was[name]
		switch {
		case !existed:
			added = append(added, name)
		case old.Prompt != s.Prompt:
			edited = append(edited, name+" (instructions)")
		case !samePipelineWiring(old, s):
			edited = append(edited, name+" (wiring)")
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
		out = append(out, "renamed the pipeline to "+strconv.Quote(after.Name))
	}
	if len(before.Stages) != len(after.Stages) {
		out = append(out, "now "+strconv.Itoa(len(after.Stages))+" stages")
	}
	if len(out) == 0 {
		out = append(out, "nothing: the revision came back identical to what was there")
	}
	return out
}

// samePipelineWiring compares everything about a stage except its prose,
// so "changed X (wiring)" means something the picture would show.
func samePipelineWiring(a, b PipelineStage) bool {
	a.Prompt, b.Prompt = "", ""
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// newPipelineCreate saves the draft the person chose to create, as a new
// pipeline of their own: only what a draft carries (name, description,
// stages), and refused unless it runs, since it comes back from the page.
//
//	POST /api/pipelines/new/revise {"proposal": {...}} → {id, name}
func (T *OrchestrateApp) newPipelineCreate(c *jsonapi.Call, body struct {
	Proposal PipelineDef `json:"proposal"`
}) (any, error) {
	if len(body.Proposal.Stages) == 0 {
		return nil, jsonapi.BadRequest("the draft has no stages")
	}
	def := withPipelineRevision(PipelineDef{}, body.Proposal)
	if verr := def.Validate(); verr != nil {
		return nil, jsonapi.BadRequest("this pipeline would not run, so nothing was saved:\n" + verr.Error())
	}
	def.Owner = c.User
	if strings.TrimSpace(def.Name) == "" {
		def.Name = "Drafted pipeline"
	}
	saved, err := SavePipelineDefBy(c.UDB, def, "update", "")
	if err != nil {
		return nil, jsonapi.Forbidden(err.Error())
	}
	Log("[orchestrate.pipelines] user=%q made pipeline %q with the assistant (id=%s, %d stages)",
		c.User, saved.Name, saved.ID, len(saved.Stages))
	return map[string]any{"id": saved.ID, "name": saved.Name}, nil
}
