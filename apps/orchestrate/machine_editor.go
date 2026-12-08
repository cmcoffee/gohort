// A machine editor made of questions instead of JSON.
//
// The editor was a textarea holding the definition, which is fine if you
// already know what a phase is and hopeless otherwise — people do not
// think in JSON, and the concepts here (resident vs transient, next vs
// next_from, a guard) are unfamiliar enough that the format was hiding
// the meaning rather than carrying it.
//
// So the fields ask questions at the point of choice. "Does the
// conversation wait here, or hand straight on?" is the resident toggle.
// "Then go to" is a select of phases that actually exist. "Or let this
// step decide" lists the output fields this phase declares, because
// next_from names one of them and a free-text box invites a name that
// does not.
//
// THE SPEC IS BUILT SERVER-SIDE. Not for purity: the selects need the
// machine's own phase names and its declared output fields, which only
// the server has, and the help text is the part that carries the
// concepts and belongs where it can be reviewed and tested rather than
// in a string inside a browser file.
//
// The JSON editor stays. It is what the `machine` tool writes, what
// extras/ ships, and the fastest path for someone who does know the
// shape. This is the other door, not a replacement.

package orchestrate

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

// machineEditorSpec is what the modal mounts: a checklist of what is
// still missing, then the components to render in order.
// editorCatalog is everything the editor offers that comes from outside
// the machine: the user's agents (for delegation) and their tool pool
// (for narrowing a step). Bundled so the next externally-sourced list is
// a field, not a fourth positional slice at twelve call sites.
type editorCatalog struct {
	agents    []ui.SelectOption
	tools     []ui.SelectOption
	pipelines []ui.SelectOption
	machines  []ui.SelectOption
	// checklist is work remaining, composed by the caller (machineChecklist)
	// because part of it — whether a phase's tool names resolve — depends on
	// the user's own pool and the agents attached to this machine, which the
	// definition alone cannot know.
	checklist []string
	// runners is what does each step's work, by step name, where it is
	// not simply read off the step (see stepRunner). Empty for the most
	// part; a step missing from it is read off the step.
	runners map[string]string
}

// runnerOf is what does this step's work: the catalog's answer when it has
// one, else what the step stores.
func (cat editorCatalog) runnerOf(p MachinePhase) string {
	if r, ok := cat.runners[p.Name]; ok {
		return r
	}
	return storedRunner(p)
}

// What does a step's work. One answer, held in whichever of four fields is
// set, so the editor asks it once rather than four times over.
const (
	runnerSelf     = "self"
	runnerAgent    = "agent"
	runnerPipeline = "pipeline"
	runnerMachine  = "machine"
	runnerTool     = "tool"
)

// storedRunner reads the answer off the step, in the order the runtime
// tries them: a tool, a pipeline, a child machine, a delegate.
func storedRunner(p MachinePhase) string {
	switch {
	case strings.TrimSpace(p.Tool) != "":
		return runnerTool
	case strings.TrimSpace(p.Pipeline) != "":
		return runnerPipeline
	case strings.TrimSpace(p.Machine) != "":
		return runnerMachine
	case strings.TrimSpace(p.Agent) != "":
		return runnerAgent
	}
	return runnerSelf
}

// pendingRunnerTTL is how long a picked kind with nothing of it chosen is
// remembered. Long enough to go and make the pipeline it needs.
const pendingRunnerTTL = time.Hour

type pendingRunner struct {
	kind string
	at   time.Time
}

func pendingRunnerKey(machineID, step string) string { return machineID + "\x00" + step }

// stepRunner is what does a step's work as the editor shows it.
//
// Picking "A pipeline" chooses a kind before any pipeline, and the step
// stores nothing for a kind alone: its four fields hold a pipeline, not the
// wish for one. The choice reloads the page (the tool section beneath is
// its own form and is only rebuilt then), so without this the reload read
// the empty step back as "This agent" and the pick undid itself. Remembered
// here, in memory, until something of that kind is chosen, another kind is
// picked, or an hour passes. Until then this agent does the work, which
// the help says. Whatever the step stores wins over it.
func (T *OrchestrateApp) stepRunner(machineID string, p MachinePhase) string {
	if r := storedRunner(p); r != runnerSelf {
		return r
	}
	key := pendingRunnerKey(machineID, p.Name)
	v, ok := T.pendingRunners.Load(key)
	if !ok {
		return runnerSelf
	}
	if pr := v.(pendingRunner); time.Since(pr.at) < pendingRunnerTTL {
		return pr.kind
	}
	T.pendingRunners.Delete(key)
	return runnerSelf
}

// stepRunners is stepRunner for every step whose answer is not what it
// stores, for the catalog.
func (T *OrchestrateApp) stepRunners(def MachineDef) map[string]string {
	var out map[string]string
	for _, p := range def.Phases {
		if r := T.stepRunner(def.ID, p); r != storedRunner(p) {
			if out == nil {
				out = map[string]string{}
			}
			out[p.Name] = r
		}
	}
	return out
}

// applyRunner applies a "what does this step's work" answer to the step.
// Changing the kind clears the other three fields, since only one runs. The
// same kind posted again (every save of this form posts it) changes nothing,
// so a step an import left holding two keeps both, each visible, until
// somebody clears one. A kind with nothing of it chosen yet is remembered
// (see stepRunner).
func (T *OrchestrateApp) applyRunner(machineID string, before MachinePhase, ph *MachinePhase, kind string) error {
	switch kind {
	case runnerSelf, runnerAgent, runnerPipeline, runnerMachine, runnerTool:
	default:
		return fmt.Errorf("unknown kind %q", kind)
	}
	if kind != T.stepRunner(machineID, before) {
		if kind != runnerTool {
			ph.Tool, ph.Args = "", nil
		}
		if kind != runnerPipeline {
			ph.Pipeline = ""
		}
		if kind != runnerMachine {
			ph.Machine = ""
		}
		if kind != runnerAgent {
			ph.Agent = ""
		}
	}
	T.pendingRunners.Delete(pendingRunnerKey(machineID, before.Name))
	key := pendingRunnerKey(machineID, ph.Name)
	if kind != runnerSelf && storedRunner(*ph) == runnerSelf {
		T.pendingRunners.Store(key, pendingRunner{kind: kind, at: time.Now()})
	} else {
		T.pendingRunners.Delete(key)
	}
	return nil
}

// runnerOptions are the kinds a step can be handed to. A kind with nothing
// to pick from is left out, unless it is the step's answer already.
func runnerOptions(cat editorCatalog, current string) []ui.SelectOption {
	has := func(opts []ui.SelectOption) bool {
		for _, o := range opts {
			if o.Value != "" && o.Value != noToolsSentinel {
				return true
			}
		}
		return false
	}
	out := []ui.SelectOption{{Value: runnerSelf, Label: "This agent"}}
	for _, k := range []struct {
		kind, label string
		opts        []ui.SelectOption
	}{
		{runnerAgent, "Another agent", cat.agents},
		{runnerPipeline, "A pipeline", cat.pipelines},
		{runnerMachine, "A whole machine", cat.machines},
		{runnerTool, "One tool call, no model", cat.tools},
	} {
		if has(k.opts) || current == k.kind {
			out = append(out, ui.SelectOption{Value: k.kind, Label: k.label})
		}
	}
	return out
}

func machineEditorSpec(def MachineDef, cat editorCatalog) map[string]any {
	base := machineAPIBase(def)
	return map[string]any{
		"id":   def.ID,
		"name": def.Name,
		// Validate's own findings, as work remaining rather than as a
		// refusal. Same function behind both, so the list can never
		// disagree with what a save will accept.
		"checklist": cat.checklist,
		// Kept separate from the checklist: advice is a guess about
		// intent and must never read as "this is broken".
		"advice": def.Advice(),
		// Which of those findings a draft-and-review can settle, so the
		// live refresh redraws the same buttons the page rendered rather
		// than dropping them the first time anything is saved.
		"rewrites": def.PromptRewrites(),
		// The pieces, separately, so a PAGE can put each phase's panel in
		// its own section. "components" below is the same set flattened
		// for the modal, which mounts them in order into one body.
		//
		// The page used to index into that flat list and get this wrong:
		// with the panels wrapped in one Stack, the first phase's section
		// received EVERY phase's form and the second received the "add"
		// button. The menu and the diagram were right and the bodies
		// under them were not, which is a worse failure than either being
		// wrong on its own — it teaches that the structure means nothing.
		"meta":   metaPanel(def, base, cat),
		"phases": phasePanels(def, base, cat),
		"add":    addPanel(def, base),
		"components": []any{
			metaPanel(def, base, cat),
			ui.Stack{Children: phasePanels(def, base, cat)},
			addPanel(def, base),
		},
	}
}

// machineNameFields are a machine's name and what it is for: the start of
// the editor's form.
func machineNameFields() []ui.FormField {
	return []ui.FormField{
		// The page is titled with this, and so is the browser tab.
		// Renaming without a rebuild leaves both showing the old
		// name — the same staleness a step's rename had, and safe
		// for the same reason: ReloadOnChange commits on blur, never
		// mid-word.
		{Field: "name", Type: "text", Label: "Name", ReloadOnChange: true},
		{Field: "description", Type: "textarea", Rows: 2, Label: "When to use this",
			Help: "Shown wherever someone picks a machine. Say what kind of conversation it is for, not how it works."},
	}
}

// metaPanel is the machine's own fields — name, when to use it, where a
// conversation starts.
//
// No ✨ of its own, nor on any step: the page has one, for the whole
// machine (definition_assist.go), as the agent editor does.
func metaPanel(def MachineDef, base string, cat editorCatalog) ui.FormPanel {
	return ui.FormPanel{
		Source:  base + "/meta",
		PostURL: base + "/meta",
		// The last few edits, each readable without applying it. On the
		// machine's own fields rather than on a step's, because history is a
		// fact about the whole definition and one button is enough.
		HistoryURL:   base + "/revisions",
		HistoryLabel: "Version history",
		Fields: append(machineNameFields(), []ui.FormField{
			{Field: "start", Type: "select", Label: "Starts at", Options: phaseOptions(def, false),
				Help: "The step a new conversation begins in. Usually the one that decides what kind of turn this is."},
			// No ReloadOnChange, though this DOES invert the checklist (the
			// resident rule flips both ways). A meta save already triggers
			// the page's redraw, which re-fetches the editor spec and
			// repaints the findings, so the list is right without a rebuild.
			// Nothing on the page is TITLED by this flag, which is what the
			// name field's reload is for.
			{Field: "unattended", Type: "toggle", Label: "This RUNS instead of converses",
				Help: "OFF: a conversation somebody talks to. ON: a job, started once, with nobody watching.",
				Detail: "OFF, one step waits for the person's replies. " +
					"ON, two things change, and they are the inverse of a conversation: " +
					"NO step may wait for the person (turn off \"the conversation waits here\" on every one), and ONE step must finish it " +
					"by handing off nowhere, that step's result is the run's result. " +
					"An existing conversational machine will not simply flip: its waiting steps are what a run cannot use. " +
					"Use it for work that takes many steps and no input: an overnight investigation, a nightly report."},
			// Hidden under unattended: a job has no messages, so the toggle
			// would be a control that does nothing (core/machine.go).
			{Field: "route_each_message", Type: "toggle", Label: "Route every message", ShowWhen: "!unattended",
				Help: "ON: every new message starts at the first step, wherever the last one left off. For a machine that routes, sending each message to whatever should answer it.",
				Detail: "OFF, a conversation settles: the steps before the waiting one run on the first message, and every later message goes straight to the step it landed in. That is right for intake and then a conversation. " +
					"ON, each message is judged again from the top, and what the previous message was routed to is cleared first, so it cannot leak into this answer. Lists that build up across a run (accumulators) are kept. " +
					"A job that runs unattended has no messages, so this does nothing there."},
			{Field: "deny", Type: "checklist", Label: "Never in any step",
				Options:     toolChecklistOptions(cat.tools, def.Deny),
				Placeholder: "(no tools to offer)",
				Help:        "Tools no step of this machine may reach, wherever it runs.",
				Detail: "A run with nobody watching (its Run button, a schedule, a pipeline stage) reaches your own tools the way an agent does, " +
					"except ones turned off, marked never to run unattended, or behind a credential that asks before every call. " +
					"This takes a tool away from the whole machine; each step's own \"Never in this step\" takes one away from that step."},
		}...),
	}
}

// addPanel mints a NEW step. Deliberately short: a step that does not
// exist yet has no fields to route on, and offering those choices anyway
// invites a guess. It is wired up in its own section afterwards, where
// every option is real.
func addPanel(def MachineDef, base string) ui.ModalButton {
	return ui.ModalButton{
		Label:    "Add a step",
		Title:    "Add a step",
		Subtitle: "One part of the conversation. Name it and say what it does; wire where it goes afterwards.",
		Width:    "640px",
		Body: ui.FormPanel{
			PostURL:     base + "/phases",
			SubmitLabel: "Add step",
			// The sections, the rail and every other step's selects are
			// built server-side from the phase list, so a step added in
			// the browser exists nowhere on screen until the page is
			// rebuilt. Rather than leave somebody looking at a dialog
			// that closed and changed nothing, land them ON the new
			// step — the redirect carries the section anchor, so the
			// editor reopens with that step's form already open.
			RedirectURL:    orchPath("machine?id={id}#{slug}"),
			RedirectTarget: "_self",
			Fields:         phaseFormFields(def),
		},
	}
}

// setRoutingTargets stores the allowed values on the field next_from
// names. A no-op when the phase routes statically — there is nowhere to
// put them, and inventing a field to hold them would be worse.
func setRoutingTargets(ph *MachinePhase, targets []string) {
	from := strings.TrimSpace(ph.NextFrom)
	if from == "" {
		return
	}
	for i := range ph.Output {
		if ph.Output[i].Name == from {
			ph.Output[i].Enum = targets
			return
		}
	}
}

// routingTargetsOf reads them back for the form.
func routingTargetsOf(p MachinePhase) []string {
	from := strings.TrimSpace(p.NextFrom)
	if from == "" {
		return nil
	}
	for _, f := range p.Output {
		if f.Name == from {
			return f.Enum
		}
	}
	return nil
}

// machineAPIBase is where this machine's endpoints live, relative to the
// page. One definition, because the panels, the preview and the assist
// all address the same machine.
func machineAPIBase(def MachineDef) string { return "api/machines/" + url_(def.ID) }

// toolChecklistOptions is the user's tool pool, plus any tool this step
// already names that the pool does not offer.
//
// The extras matter on an imported machine: its steps can name tools
// this deployment simply does not have, and a checklist only persists
// what it can show — so a name left off the list would be silently
// dropped by the next save. Broken-dependency posture: keep it, label
// it, and let the person uncheck it on purpose.
func toolChecklistOptions(offered []ui.SelectOption, current []string) []ui.SelectOption {
	// The explicit "nothing", first, because it is the one choice an empty
	// list can no longer express: unchecked means everything here, in both
	// kinds of step, and a control that can only widen is half a control.
	offered = append([]ui.SelectOption{{
		Value: noToolsSentinel, Label: "No tools at all",
		Group: "Nothing",
		Help:  "This step only decides or reshapes what it was given. Wins over anything else ticked below.",
	}}, offered...)
	return keepUnofferedValues(offered, current,
		"Named by this machine, not available here",
		"kept so a save does not lose it; uncheck to drop it")
}

// phasePanels builds one editing panel per phase, each carrying the
// choices computed for THAT phase. Order follows the machine's own,
// which is the order somebody reads them in.
func phasePanels(def MachineDef, base string, cat editorCatalog) []ui.Component {
	out := make([]ui.Component, 0, len(def.Phases))
	for _, p := range def.Phases {
		q := base + "/phases?name=" + url_(p.Name)
		children := []ui.Component{
			// Order IS the reading order here — the rail, and which waiting
			// step catches a hand-off — so moving a step is frequent work.
			// It sat under the collapsed reference block at the very bottom,
			// which is where you put something nobody needs twice.
			ui.Toolbar{Actions: []ui.ToolbarAction{{
				Label:  "↑ Move up",
				Title:  "Move " + p.Name + " one place earlier. Order is the reading order and which waiting step catches a step that hands off nowhere. In the map it only swaps steps that sit at the same depth AND come from the same step: everything else is placed under whatever leads to it.",
				Method: "client",
				URL:    "machine_move_step",
				Data:   p.Name + "|up",
			}, {
				Label:  "↓ Move down",
				Title:  "Move " + p.Name + " one place later. Order is the reading order and which waiting step catches a step that hands off nowhere. In the map it only swaps steps that sit at the same depth AND come from the same step: everything else is placed under whatever leads to it.",
				Method: "client",
				URL:    "machine_move_step",
				Data:   p.Name + "|down",
			}}},
			ui.FormPanel{Source: q, PostURL: q, Fields: phaseFieldsFor(def, p, cat)},
		}
		// The tool limit saves on its own, so no other setting on this step
		// can carry it (see phaseToolFields).
		if phaseShowsToolsAs(p, cat.runnerOf(p)) {
			children = append(children, ui.FormPanel{Source: q, PostURL: q, Fields: phaseToolFields(p, cat)})
		}
		children = append(children,
			// What the framework adds around the author's text, rendered
			// from the function a live turn calls. Collapsed, greyed, and
			// underneath: it is reference, not input.
			phasePreview(def, p),
			// Remove sits WITH the step it removes. It lived on the old
			// table's row and did not survive the move to per-step
			// sections, which left an editor that could only ever grow.
			//
			// A client action rather than a plain DELETE toolbar button:
			// the toolbar fires the request and does not refresh, so the
			// removed step would sit on screen looking removed-but-not.
			// Alone down here, deliberately: the two controls that used to
			// share this row are things you click often, and this one is
			// the one you cannot undo.
			ui.Toolbar{Actions: []ui.ToolbarAction{{
				Label:   "Remove this step",
				Title:   "Delete " + p.Name + " from this machine",
				Method:  "client",
				URL:     "machine_remove_step",
				Data:    p.Name,
				Variant: "danger",
				Confirm: removeStepConfirm(def, p.Name),
			}}},
		)
		out = append(out, ui.Stack{Children: children})
	}
	return out
}

// removeStepConfirm names what ELSE breaks, because the answer is
// knowable and the person deciding cannot see it from here.
func removeStepConfirm(def MachineDef, name string) string {
	// What ELSE this touches, worked out from the same walk that will do
	// the touching — so the warning cannot promise something the removal
	// does not do.
	preview := def
	preview.Phases = append([]MachinePhase(nil), def.Phases...)
	rewritten := preview.RemoveStep(name)

	msg := "Remove the step \"" + name + "\"?"
	if def.StartPhase() == name {
		msg += " This is where a conversation STARTS, so whichever step is first becomes the new beginning."
	}
	// A step whose ONLY way onward was this one is the case worth
	// spelling out: it is the one thing the removal cannot decide for
	// somebody, and it will sit in the checklist until they do.
	var stranded []string
	for _, p := range def.Phases {
		if p.Name != name && !p.Resident && strings.TrimSpace(p.Next) == name && len(p.RoutingChoices()) == 0 {
			stranded = append(stranded, p.Name)
		}
	}
	if others := withoutName(rewritten, "start"); len(others) > 0 {
		msg += " References to it in " + strings.Join(others, ", ") + " are removed with it."
	}
	if len(stranded) > 0 {
		msg += " " + strings.Join(stranded, " and ") + " then has nowhere to go, and you will need to say where."
	}
	return msg + " This cannot be undone."
}

// withoutName drops one entry from a list of step names — the pseudo
// entry RemoveStep uses to report that it moved the machine's start.
func withoutName(names []string, drop string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n != drop {
			out = append(out, n)
		}
	}
	return out
}

// phaseOptions lists the machine's phases for a select. withNone adds an
// empty choice for the fields where "nowhere" is a legitimate answer.
func phaseOptions(def MachineDef, withNone bool) []ui.SelectOption {
	var out []ui.SelectOption
	if withNone {
		out = append(out, ui.SelectOption{Value: "", Label: "(nowhere)"})
	}
	for _, p := range def.Phases {
		out = append(out, ui.SelectOption{Value: p.Name, Label: p.Name})
	}
	return out
}

// staticValueOptions is the wheel on the field NAME: the built-ins, by
// the name a field takes when it holds one.
//
// Built from the same table everything else reads, so a variable added
// to the vocabulary is selectable here without anybody remembering to
// come back. {state:...} is deliberately NOT offered — those name another
// step and its field, which is a picker with two dependent levels rather
// than a wheel, and typing one into "from" stays available.
func fieldKindOptions() []ui.SelectOption {
	out := []ui.SelectOption{{Value: "", Label: "(choose)"}}
	for _, v := range MachineVars() {
		if v.Ref == "{established}" {
			continue // a whole block is not one field's value
		}
		name := BuiltinFieldName(v.Ref)
		out = append(out, ui.SelectOption{Value: name, Label: name + " - " + v.Means})
	}
	// Last, and named plainly: this is the ordinary case, and the word
	// for it should be the one an author would use to a colleague. The
	// sentence version ("something this step works out") reads as a
	// description of one field rather than the standing choice it is.
	return append(out, ui.SelectOption{Value: customFieldKind, Label: "Variable"})
}

// customFieldKind is the kind marker for a field the step establishes
// itself. It is never a field NAME — outputsFromAny reads the typed name
// for these rows — so it cannot collide with the built-in vocabulary.
const customFieldKind = "custom"

// toolRunnerOptions is the tool list as a single-choice runner: the same pool
// the narrowing checklist offers, plus the empty first entry that means "no
// tool — this step runs".
func toolRunnerOptions(pool []ui.SelectOption) []ui.SelectOption {
	out := make([]ui.SelectOption, 0, len(pool)+1)
	out = append(out, ui.SelectOption{Value: "", Label: "(none picked: this agent does the work)"})
	for _, o := range pool {
		if o.Value == noToolsSentinel {
			continue // a runner cannot be "nothing"; that is what empty means
		}
		out = append(out, o)
	}
	return out
}

// toolsLabel and toolsHelp say what the tools list MEANS here, which is
// two different things.
//
// A step the conversation waits in runs as the turn itself, so it has
// the agent's whole catalog and this narrows it — empty means
// everything. A step that passes on runs before the turn has a catalog
// at all and gets exactly what it names — empty means NOTHING. Saying
// "empty inherits all" in both places (as this did) tells an author
// their investigating step has every tool, when in fact it has none.
func toolsLabel(p MachinePhase) string {
	if p.Resident {
		return "Only these tools"
	}
	return "Tools this step may use"
}

// routingShowWhen keeps the two routing mechanisms exclusive while only
// one is in use, and shows BOTH when a step somehow has both.
//
// This was the sharpest instance of the whole class: choices hid itself
// behind "!next_from" and next_from hid itself behind "!choices", so a
// step carrying both — which no editor session produces but an import,
// an older save or the tool can — showed NEITHER control, while the
// checklist reported "keep one". There was no way to keep one.
func routingShowWhen(p MachinePhase, expr string) string {
	if len(p.Choices) > 0 && strings.TrimSpace(p.NextFrom) != "" {
		return ""
	}
	return expr
}

func toolsHelp(p MachinePhase) string {
	// The one state where this control is visible and inert. Saying so
	// where the control is beats leaving somebody to find it in a
	// findings list two sections down.
	if strings.TrimSpace(p.Agent) != "" {
		return "This step is delegated, so these do nothing: the delegate works from its own catalog. " +
			"Untick them, or clear the delegate above to let this step do the work itself."
	}
	if p.Resident {
		return "Check tools to narrow the agent's catalog while the conversation waits here; none checked = everything it normally has. " +
			"What the agent's attached SOURCES grant comes along either way: attaching is what granted those, and this list picks from the worker pool. " +
			"Tick one of a source's tools and this list governs them too, so you can say \"that source, not the others\". " +
			"Note this changes the tool list mid-conversation, which re-writes the cached prompt prefix."
	}
	return "Check tools to narrow what this step may reach; none checked = everything the agent normally has, the same rule a step that waits here follows. " +
		"What the agent's attached SOURCES grant comes along either way, unless you tick one of their tools and take charge of them here. " +
		"For a step that only decides or reshapes what it was given, tick \"No tools at all\": it runs before the turn has a catalog, so that also spares it the cost of building one. " +
		"For work that needs a whole different reach, delegate the step to an agent instead (above)."
}

// builtinNameExpr is the row condition "this field IS a built-in",
// written in the form's own show_when grammar and built from the same
// table the resolver reads.
//
// Once a row is one of these there is nothing left to decide about it:
// the name is the choice, the value comes from the framework, and the
// type is text. So the name locks and the rest of the row goes away —
// picked once when the field is added, never edited into something it
// cannot be.
func builtinNameExpr() string {
	return "builtin:" + strings.Join(builtinFieldNames(), "|")
}

// builtinOrUnansweredExpr matches a row that is NOT a field of the
// step's own: one holding a built-in, or one whose kind is still
// unanswered. Everything that describes a field the step works out
// hides behind it, so a fresh row is one question — pick a built-in, or
// say this is something the step establishes — rather than a name box
// inviting you to start typing before deciding what you are naming.
//
// The trailing empty alternative is the unanswered case: the row
// condition grammar compares values as strings, so "" is a value like
// any other.
func builtinOrUnansweredExpr() string {
	return builtinNameExpr() + "|"
}

// builtinFieldNames is the vocabulary by the name a field takes when it
// holds one, minus the block that no single field can hold.
func builtinFieldNames() []string {
	var names []string
	for _, v := range MachineVars() {
		if v.Ref == "{established}" {
			continue
		}
		names = append(names, BuiltinFieldName(v.Ref))
	}
	return names
}

// builtinVarHelp writes the fixed vocabulary out, from the table core
// resolves against (MachineVars).
//
// Generated rather than described, for the reason everything else on
// this page is: a variable documented in one file and implemented in
// another is how one of them silently stops being true. These need no
// declaring and mean the same thing in every machine, which is exactly
// what makes them worth listing at the point somebody is writing.
func builtinVarHelp() string {
	var parts []string
	for _, v := range MachineVars() {
		part := v.Ref + " - " + v.Means
		if v.Auto != "" {
			part += " (" + v.Auto + ")"
		}
		parts = append(parts, part)
	}
	return "Always available: " + strings.Join(parts, "; ") + "."
}

// stateRefsAvailableTo lists the {state:...} references a phase can
// actually use — every field declared by every OTHER phase, spelled the
// way it goes in a prompt.
//
// This is the single biggest piece of guesswork in authoring one of
// these: the prompt is where somebody types {state:triage.observation}
// from memory, and Validate only says otherwise after a save. Computing
// it removes the memory step entirely.
func stateRefsAvailableTo(def MachineDef, phase string) []string {
	var out []string
	for _, p := range def.Phases {
		if p.Name == phase {
			continue // a phase cannot read what it is about to write
		}
		for _, f := range p.Output {
			if f.Name != "" {
				out = append(out, "{state:"+p.Name+"."+f.Name+"}")
			}
		}
	}
	return out
}

// ownFieldOptions lists the fields THIS phase declares, for next_from.
// The shared form could only offer every field in the machine and hope;
// a per-phase form can offer exactly the ones that are legal here.
func ownFieldOptions(p MachinePhase) []ui.SelectOption {
	out := []ui.SelectOption{{Value: "", Label: "(always the same phase)"}}
	for _, f := range p.Output {
		if f.Name == "" {
			continue
		}
		if f.Type != "" && f.Type != "string" {
			continue // only a string can name a phase
		}
		out = append(out, ui.SelectOption{Value: f.Name, Label: f.Name})
	}
	return out
}

// otherPhaseOptions lists every phase except this one — for keep, which
// names phases whose findings survive re-entry.
// replyWithOptions is the "Reply with the answer from" picker: nothing, or a
// step that passes on (a waiting step's reply is the conversation's, not an
// answer to relay). A template the picker cannot express, written through
// the machine tool, is offered as itself so opening the editor never drops it.
func replyWithOptions(def MachineDef, self MachinePhase) []ui.SelectOption {
	out := []ui.SelectOption{{Value: "", Label: "(nothing: the step answers from its prompt)"}}
	for _, p := range def.Phases {
		if p.Resident || p.Name == self.Name {
			continue
		}
		label := p.Name
		if a := strings.TrimSpace(p.Agent); a != "" {
			label += " (" + a + ")"
		}
		out = append(out, ui.SelectOption{Value: p.Name, Label: label})
	}
	if tmpl := strings.TrimSpace(self.ReplyWith); tmpl != "" && replyWithChoice(def, tmpl) == tmpl {
		out = append(out, ui.SelectOption{Value: tmpl, Label: "Custom: " + tmpl})
	}
	return out
}

// replyWithChoice is the picker value for a stored reply_with: the step's name
// when it is exactly one step's answer, the template itself otherwise.
func replyWithChoice(def MachineDef, tmpl string) string {
	tmpl = strings.TrimSpace(tmpl)
	if name, ok := strings.CutPrefix(tmpl, "{state:"); ok {
		if name, ok = strings.CutSuffix(name, "}"); ok {
			if _, found := def.Phase(name); found {
				return name
			}
		}
	}
	return tmpl
}

// replyWithFromChoice turns the picker's value back into a template: a step's
// name becomes that step's answer, anything else (empty, or a Custom template
// left as it was) is stored as it came.
func replyWithFromChoice(def MachineDef, choice string) string {
	choice = strings.TrimSpace(choice)
	if _, found := def.Phase(choice); found {
		return "{state:" + choice + "}"
	}
	return choice
}

func otherPhaseOptions(def MachineDef, self string) []ui.SelectOption {
	var out []ui.SelectOption
	for _, p := range def.Phases {
		if p.Name != self {
			out = append(out, ui.SelectOption{Value: p.Name, Label: p.Name})
		}
	}
	return out
}

// attachAgentOptions lists the user's agents for the "Assign to agents"
// checklist, each labelled with what it runs TODAY when that is some
// other machine — moving an agent should be a choice made while looking
// at what it costs, not a discovery.
func attachAgentOptions(udb Database, user string, def MachineDef) []ui.SelectOption {
	names := map[string]string{}
	for _, m := range ListMachineDefs(udb, user) {
		names[m.ID] = m.Name
	}
	var out []ui.SelectOption
	for _, a := range listAgents(udb, user) {
		if isAppAgent(a.ID) || a.Hidden || appOwnedAgent(a) {
			continue
		}
		opt := ui.SelectOption{Value: a.ID, Label: chFirst(a.Name, a.ID)}
		if a.Machine != "" && a.Machine != def.ID {
			if n := names[a.Machine]; n != "" {
				opt.Help = "runs “" + n + "” today: checking this moves it here"
			} else {
				opt.Help = "points at a machine that no longer exists: checking this repairs it"
			}
		}
		out = append(out, opt)
	}
	return out
}

// agentOptions lists the user's agents, so delegation is a choice rather
// than a remembered name.
func agentOptions(udb Database, user string) []ui.SelectOption {
	out := []ui.SelectOption{{Value: "", Label: "(this agent runs the step)"}}
	for _, a := range listAgents(udb, user) {
		if isAppAgent(a.ID) || a.Hidden || appOwnedAgent(a) {
			continue
		}
		out = append(out, ui.SelectOption{Value: a.ID, Label: chFirst(a.Name, a.ID)})
	}
	return out
}

// pipelineOptions lists the user's pipelines so a step picks one rather
// than somebody typing a name from memory. Stores the NAME, not the id: a
// machine is portable and an exported recipe should name the pipeline
// somebody wrote, not the row it happened to live in here.
func pipelineOptions(udb Database, user string) []ui.SelectOption {
	out := []ui.SelectOption{{Value: "", Label: "(this agent runs the step)"}}
	for _, d := range ListPipelineDefs(udb, user) {
		if d.OwningApp != "" {
			continue // the app's own, run from inside it
		}
		out = append(out, ui.SelectOption{Value: d.Name, Label: chFirst(d.Name, d.ID), Help: firstLine(d.Description)})
	}
	return out
}

// childMachineOptions lists the machines a step may run as a child: the
// user's own, and only the ones that RUN. A conversational machine offered
// here would be a choice that cannot work, and finding that out at run time
// is worse than not being offered it.
//
// The machine being edited is excluded. Depth is capped at one, so a
// machine running itself is a run that could never complete.
func childMachineOptions(udb Database, user string, self MachineDef) []ui.SelectOption {
	out := []ui.SelectOption{{Value: "", Label: "(this agent runs the step)"}}
	for _, d := range ListMachineDefs(udb, user) {
		// An app's own machine runs only as a step of the same app's.
		if !d.Unattended || d.ID == self.ID || (d.OwningApp != "" && (d.OwningApp != self.OwningApp || d.Owner != self.Owner)) {
			continue
		}
		out = append(out, ui.SelectOption{Value: d.Name, Label: chFirst(d.Name, d.ID), Help: firstLine(d.Description)})
	}
	return out
}

// phaseFieldsFor builds the form for ONE phase, with every choice
// computed for it: the fields it declares, the phases it can reach, the
// state it can read. Nothing here is typed from memory.
func phaseFieldsFor(def MachineDef, p MachinePhase, cat editorCatalog) []ui.FormField {
	refs := stateRefsAvailableTo(def, p.Name)
	// One line under the box; the rest behind its ⓘ. This was one paragraph
	// of up to nine lines (the method, what is composed for you, every
	// variable, every field reference) sitting between the box and the
	// controls under it, which buried both.
	promptLabel := "How to go about it"
	promptHelp := "The method: where to look first, what a good answer needs, what this step tends to get wrong."
	detail := []string{"What each field below should contain is already an instruction (the framework sends every field you declare, with the description you gave it), so this is for what a list of fields cannot say. " +
		"\"Read enough to have a real hypothesis rather than a plausible one\" belongs here; \"return a hypothesis field\" does not."}
	if p.Resident {
		promptLabel = "Instructions for this step"
		promptHelp = "What the agent should be doing here, on top of its own persona."
		detail = []string{"Write the JOB, not the identity, and write it to a person. " +
			"What earlier steps established and where else the conversation can go are composed for you: do not paste them in."}
	} else if len(p.Output) == 0 {
		promptHelp = "What this step should do. With no fields declared yet, this is the whole instruction."
		detail = []string{"Once you add fields below, each one becomes an instruction of its own and this can shrink to the method: where to look, what a good answer requires, what usually goes wrong."}
	}
	if p.Resident {
		detail = append(detail, "This prompt is pinned across turns, so {input}, {prev} and {now} do not exist here: the person's message is already in the conversation, and what earlier steps established is composed for you. The stable variables work: {original_input}, {user}, {agent}, {step}, {machine}.")
	} else {
		detail = append(detail, "You do not have to ask for the person's message or for what earlier steps worked out: both are handed to this step whether you mention them or not. "+
			"Place a variable only when you want the value INSIDE a sentence.", builtinVarHelp())
	}
	if len(refs) > 0 {
		detail = append(detail, "One field at a time, if you need it that way: "+strings.Join(refs, "  ")+
			", but the same values already arrive pinned, so reach for one only when the phrasing genuinely matters.")
	}
	detail = append(detail, "Open \"What this step actually receives\" below to read exactly what it gets.")
	promptDetail := strings.Join(detail, "\n\n")

	fields := []ui.FormField{
		// Renaming rewrites every reference machine-wide (RenameStep) and
		// reloads the page: the rail, the other steps' selects and this
		// form's own post URL all carry the old name until it does.
		{Field: "name", Type: "text", Label: "Name", ReloadOnChange: true,
			Help:   "Short handle, lowercase. It is how other steps point here.",
			Detail: "Renaming updates every step that refers to this one."},
		{Field: "desc", Type: "text", Label: "What this step does",
			Help: "One line, for whoever reads the machine later. Not shown to the agent."},
		// The ✨ opens the shared assist workbench: a draft beside a
		// conversation about it. Worth having HERE more than anywhere
		// else in the app, because this is the one box whose right answer
		// depends on parts the author cannot see — what the framework
		// composes around it, and what the other steps already establish.
		// The endpoint knows all of that (machine_suggest.go).
		{Type: "header", Label: "What kind of step is this?",
			Help:   "The one answer everything below depends on.",
			Detail: "A step the conversation WAITS in replies to the person and cannot record fields: its reply goes to them, not to a decoder. A step that passes through records what it worked out and hands to the next one."},
		// The sections below are built from this answer, server-side, so
		// the promise in the help text ("the sections below change to
		// match") is only true if the page rebuilds. Toggling it left a
		// step showing controls its new kind cannot use — an output
		// contract on a step that now waits, a guard on one that does
		// not — which is the same lie as an added step that never
		// appears. A toggle saves on change, never on a debounce, so
		// reloading here costs nothing typed.
		{Field: "resident", Type: "toggle", Label: "The conversation waits here", ReloadOnChange: true,
			Help:   "Whether a turn ends here and the person replies into it.",
			Detail: "On, this is where a conversation lives, and the sections below change to match. Off, the step runs, records what it establishes, and passes straight on within the same turn.\n\nA machine needs at least one step with this on, or a turn has nowhere to finish."},
	}
	if !p.Resident {
		fields = append(fields, ui.FormField{Field: "required", Type: "toggle", Label: "Never skip this step",
			Help: "ON: the step does its work or the run fails. OFF (the default): it may be skipped as not applicable, and the run moves on to its next.",
			Detail: "A step that runs its own model with tools can say it does not apply (nothing to act on, no tool that fits) instead of forcing a call, " +
				"and a tool step whose argument comes out empty is skipped rather than called with a blank. Either way the reason is kept with the run. " +
				"Turn this on where skipping would leave the result wrong."})
		// Filed WITH the kind toggle, because it is the same class of
		// question: both reshape the form rather than fill it in. A
		// delegate takes over the model, the reasoning and the tools, which
		// is why those controls disappear under one, so an author who
		// answers this last has configured three things that stopped
		// applying while they were doing it.
		//
		// ONE question. It was four selects ("Or run it through a pipeline",
		// "Or run a whole machine for it", "Or just call a tool", "Who runs
		// this step"), each hiding once another was set and each with its
		// own paragraph, which asked the same thing four times. The pipeline
		// editor already asks it once ("What it does"). The answer is read
		// off whichever field is set (storedRunner); nothing new is stored.
		//
		// It reloads because the tool section below is a separate form,
		// built only with the page, and whether it applies is part of the
		// answer. A kind picked with nothing of it chosen survives the
		// reload (stepRunner).
		runner := cat.runnerOf(p)
		fields = append(fields,
			ui.FormField{Field: "runner", Type: "select", Label: "What does this step's work",
				Options: runnerOptions(cat, runner), ReloadOnChange: true,
				Help: "This agent, unless you hand the step to something else.",
				Detail: "Another agent works with its own persona, tools and memory, for work that needs different reach. " +
					"A pipeline is a fixed recipe, run the same way every time. A whole machine is a smaller run of the same shape. " +
					"One tool call spends no model at all, for a step that only fetches, posts or checks one thing. " +
					"Until one of them is picked below, this agent does the work."},
			ui.FormField{Field: "agent", Type: "select", Label: "Which agent", Options: cat.agents,
				ShowWhen: keepWhileSet(p.Agent, "runner:agent"),
				Help:     "It gets the instructions below, works, and reports back.",
				Detail:   "A delegate has its own persona, tools and memory, and what it reports is recorded further down. Use it when the work needs different REACH, not different wording. How the step runs, meaning model, reasoning and tools, becomes the delegate's own configuration."},
			ui.FormField{Field: "pipeline", Type: "select", Label: "Which pipeline",
				Options: cat.pipelines, ShowWhen: keepWhileSet(p.Pipeline, "runner:pipeline"),
				Help: "A recipe: fixed stages, run the same way every time.",
				Detail: "Fan out over a list, loop until something is true. Reach for it when the step is a procedure, and for an agent when it needs judgement and its own tools. " +
					"A pipeline whose last stage declares the same fields this step declares costs one model call instead of two, because the shape it produced is taken as the step's own."},
			ui.FormField{Field: "machine", Type: "select", Label: "Which machine",
				Options: cat.machines, ShowWhen: keepWhileSet(p.Machine, "runner:machine"),
				Help: "A child run, whose result comes back as this step's.",
				Detail: "Another machine, started for this step, with its own steps and its own working set. " +
					"Only machines marked \"this RUNS instead of converses\" can be run this way, because nobody is waiting inside a step. " +
					"Depth is capped at one, so a child may not run a child. Reach for it when the work is a smaller version of the same shape."},
			// The cheap runner, and the only one that spends nothing: the
			// others say WHO thinks about this step, and this one says
			// nobody has to.
			ui.FormField{Field: "tool", Type: "select", Label: "Which tool",
				Options: toolRunnerOptions(cat.tools), ShowWhen: keepWhileSet(p.Tool, "runner:tool"),
				Help: "Called with the arguments below; the result is handed on.",
				Detail: "No model, no tokens. For the steps that fetch one thing, post one thing, or check one thing, where a model call would only " +
					"decide to do the only thing it could do. A step that has to CHOOSE which tool, or read the result and " +
					"judge it, is not this: leave it to this agent."},
			ui.FormField{Field: "args", Type: "rows", Label: "Arguments",
				ShowWhen: keepWhileMap(p.Args, "runner:tool"),
				Columns: []ui.FormField{
					{Field: "name", Type: "text", Label: "Name", Width: 4, Placeholder: "e.g. url"},
					{Field: "value", Type: "text", Label: "Value", Width: 8, Placeholder: "e.g. {state:plan.url}"},
				},
				Help: "One row per argument the tool takes.",
				Detail: "A value may template what earlier steps produced: {input}, {prev}, {state:STEP.field}. " +
					"A placeholder fills a VALUE only: the names are yours, and nothing a model wrote upstream can add or rename one."},
		)
	}
	// The instructions come AFTER the two questions that decide what they
	// are FOR. Both change this box under the author's hand — its label,
	// its help, and the whole group beneath it — so a form that asked for
	// ten lines of prose first was asking somebody to write against a
	// spec they had not been shown yet.
	fields = append(fields,
		// Markdown, read as a document and edited on Edit (Markdown or Raw):
		// a step's instructions are what its model follows, and headings and
		// lists are how a long one stays readable.
		ui.FormField{Field: "prompt", Type: "sections", SectionsAllowFree: true, Rows: 10, Label: promptLabel, Help: promptHelp, Detail: promptDetail},
	)
	if p.Resident {
		fields = append(fields,
			// The section keeps its place in the reading order even
			// though it has no controls. Flipping a step to "waits here"
			// used to make "What this step establishes" vanish without a
			// word, which reads as a bug — the rule is worth a sentence
			// exactly where the thing it removed used to be.
			ui.FormField{Type: "header", Label: "What this step establishes",
				Help: "Nothing, and that is the rule rather than an omission.",
				Detail: "A step the conversation waits in replies to the PERSON, so there is no decoder to hand fields to. " +
					"Its reply is never pinned to the blackboard either, which would paste it into every later step's prompt, forever. " +
					"Anything later steps need has to be worked out by the step that feeds this one."},
			ui.FormField{Field: "reply_with", Type: "select", Label: "Reply with the answer from", Options: replyWithOptions(def, p),
				Help: "Pick a step and its answer IS the reply, sent as it is with no model call. Nothing picked: this step answers from its prompt.",
				Detail: "For a step that only passes along what an earlier step produced, such as a delegate's answer. A model asked to relay tends to rewrite it, hand it off again, or decline. " +
					"The agent's output rules still judge the answer; if one stops it, or the step picked did not run this turn, this step answers from its prompt instead. " +
					"A template of your own (fixed words around an answer, two steps together) can be set through Builder, and shows here as Custom."},
			ui.FormField{Field: "next", Type: "select", Label: "After one turn, go to", Options: phaseOptions(def, true),
				Help:   "Leave it empty for the usual case: the conversation stays here.",
				Detail: "Set it to make this a ONE-turn step: it replies once, then moves on. That is how an intake beat asks its questions and continues."},
			ui.FormField{Type: "header", Label: "Leaving early"},
			ui.FormField{Field: "guard", Type: "textarea", Rows: 2, Label: "Leave this step when...",
				Placeholder: "the sign that the conversation no longer belongs in this step...",
				Help:        "Plain words, judged on each new turn that arrives here.",
				Detail:      "Empty means the conversation stays until something else moves it. It costs one model call per turn, so say something worth checking."},
			ui.FormField{Field: "guard_to", Type: "select", Label: "...and go to", Options: phaseOptions(def, true),
				ShowWhen: keepWhileSet(p.GuardTo, "guard"),
				Help:     "Empty means back to the start."},
			// Both ways a conversation leaves on the AGENT's initiative —
			// change_phase mid-turn, and the guard naming somewhere — are
			// bounded by this one list. It lives here, with the other
			// leaving controls, and only on a step the conversation waits
			// in: those are the only steps a turn is ever parked in, so on
			// a step that passes on it would be a control that could never
			// apply.
			ui.FormField{Field: "exits_to", Type: "checklist", Label: "It may move the conversation to", Options: otherPhaseOptions(def, p.Name),
				Help: "Leave every box empty and the conversation can be moved to any step.",
				Detail: "That is right for most machines. Tick some and the agent may only move it to those, which is how the two arms of a branch stay separate." +
					"\n\nIt bounds what the AGENT decides on its own, by either door: change_phase mid-turn, and the guard above naming somewhere to go. Where this step hands off itself, and the target you set above, are your wiring and always allowed."},
		)
	} else {
		fields = append(fields,
			ui.FormField{Type: "header", Label: "What this step establishes",
				Help: "The things it works out, and between them most of the instruction.",
				Detail: "Each field is sent to the model with the description you write here, so a description is a directive: \"the single best explanation, stated so it could be wrong\" does more work than \"the hypothesis\". " +
					"Each one is validated on its own and arrives in every later step under \"Established earlier in this conversation\", labelled with this step's name. A step that decides something should record WHAT it decided, or the next step has to guess. " +
					"Name a field after a built-in and it is FILLED instead of asked for: the model never sees it, its description goes unused, and it holds text, everything a variable carries is words."},
			ui.FormField{Field: "output", Type: "rows", Label: "", AddLabel: "+ Add field",
				Placeholder: "(nothing yet)",
				Columns: []ui.FormField{
					// WHAT KIND of thing this is, chosen before anything is
					// typed. A combo box asked both questions at once —
					// click it and you are typing, with the built-ins
					// hidden behind a dropdown arrow nobody looks for — so
					// the two decisions are now in order: pick a built-in
					// and the framework fills it, or pick Variable and name
					// it yourself.
					//
					// Deliberately NOT locked once answered. It settled the
					// moment it was picked, which turned a mis-click into
					// a remove-and-re-add; the row reshapes on every change
					// anyway, so letting somebody correct themselves costs
					// nothing and is what everything else on this page
					// already allows.
					{Field: "builtin", Type: "select", Label: "What is this?", Width: 4,
						Options: fieldKindOptions(),
						Help:    "A built-in is filled from what the framework already holds. A variable is something this step works out."},
					// The placeholder shows the SHAPE, not an example noun.
					// A bare "hypothesis" sitting in a box labelled Field
					// reads as neither a value nor an instruction — it
					// just asks the reader why hypothesis.
					{Field: "name", Type: "text", Label: "Name", Width: 3, HideWhen: builtinOrUnansweredExpr(),
						Placeholder: "short_lowercase_name",
						Help:        "What to call this value.",
						Detail:      "Later steps read it as {state:<step>.<name>}, and it is the label it appears under in what they are handed."},
					// The columns below are the STEP's work to configure. A
					// field filled from a built-in has none of it: its type
					// is text, it is always present, and there is nothing
					// to instruct. Leaving them on screen would be three
					// controls that quietly do nothing.
					{Field: "type", Type: "select", Label: "Type", Width: 2, HideWhen: builtinOrUnansweredExpr(), Options: []ui.SelectOption{
						{Value: "string", Label: "text"},
						{Value: "list", Label: "list"},
						{Value: "number", Label: "number"},
						{Value: "bool", Label: "yes/no"},
						{Value: "object", Label: "object"},
					}},
					{Field: "required", Type: "toggle", Label: "Required", HideWhen: builtinOrUnansweredExpr()},
					// The instruction, on its own line. It is where the work
					// of the step is actually specified, and sharing a line
					// with the short cells meant either it was too narrow
					// to write in or they were too narrow to read.
					{Field: "desc", Type: "textarea", Rows: 3, OwnLine: true, HideWhen: builtinOrUnansweredExpr(),
						Label:       "What to work out: write it as the instruction for this field",
						Placeholder: "what this field holds, written as an instruction to the model..."},
				}},

			ui.FormField{Type: "header", Label: "What it adds to the running lists", Collapsed: true,
				Help: "For a step that adds to a list the whole run is building: the answers so far, the sources, the questions still open.",
				Detail: "Most steps decide something and hand it on; these CONTRIBUTE. A list lives under its own name, so several steps can add to one, " +
					"and it survives coming back here (\"keep only\" prunes step findings, never the lists). Read one in a prompt with {state:LIST}."},
			ui.FormField{Field: "accumulates", Type: "rows", Label: "", AddLabel: "+ Add to a list",
				Placeholder: "(this step adds to nothing)",
				Columns: []ui.FormField{
					{Field: "name", Type: "text", Label: "List", Width: 3,
						Help: "The list's own name, e.g. answers. Not the same as any step name: they share the blackboard."},
					{Field: "from", Type: "select", Label: "Takes", Width: 3, Options: ownFieldOptions(p),
						Help: "One of THIS step's own output fields. A list field adds its elements; a single value adds itself."},
					{Field: "mode", Type: "select", Label: "How", Width: 3, Options: []ui.SelectOption{
						{Value: "", Label: "Append: add to the end"},
						{Value: "union", Label: "Union: skip what is already there"},
						{Value: "replace", Label: "Replace: this becomes the list"},
					}},
					{Field: "by", Type: "text", Label: "Same when", Width: 3, ShowWhen: "mode:union",
						Placeholder: "e.g. id",
						Help:        "Union only: the field that decides two entries are the same one. Leave empty to compare whole values."},
				}},
			ui.FormField{Type: "header", Label: "Where it goes next"},
			ui.FormField{Field: "next", Type: "select", Label: "Then go to", Options: phaseOptions(def, true),
				Help: "Where this step hands off when it does not choose."},
			// Picking the destinations IS the whole routing decision. The
			// field that carries the choice, its type, and the list of
			// legal values are all derivable from this, so the framework
			// derives them (core: MachinePhase.Choices → next_step).
			// Hidden while the step routes by hand. The two mechanisms are
			// mutually exclusive — the field wins, and Problems() says so
			// — but saying it AFTER somebody has ticked five boxes is the
			// worst way to enforce it. Live, because show_when reads the
			// form rather than the stored record: pick a field to route
			// on and this goes away under your hand.
			ui.FormField{Field: "choices", Type: "checklist", Label: "...or let this step choose between", ShowWhen: routingShowWhen(p, "!next_from"),
				Options: otherPhaseOptions(def, p.Name),
				Help:    "Tick the steps it may send the conversation to, and it decides at run time.",
				Detail:  "You do not declare a field for the decision. The framework adds next_step to what this step returns, writes the instruction naming each destination and what that step is for, draws those arrows, and refuses to save a name that is not a step. \"Then go to\" is the fallback if the choice does not resolve."},
		)
		// The hand-wired form, kept because machines that use it exist and
		// because a routing value that is ALSO a real finding is worth
		// naming yourself. Collapsed, and shown open only when it is in
		// use, so it stops being the first thing anybody meets.
		if strings.TrimSpace(p.NextFrom) != "" || len(ownFieldOptions(p)) > 1 {
			// And the mirror image: while the step has choices ticked,
			// the hand-wired controls are the ones that would be ignored.
			// "!choices" is live too — an empty checklist counts as
			// unanswered (core/ui: hasValue), which is what makes the two
			// halves of this exclusivity symmetrical instead of one
			// server-side and one not.
			fields = append(fields,
				ui.FormField{Type: "header", Label: "Routing by hand", ShowWhen: routingShowWhen(p, "!choices"),
					Collapsed: strings.TrimSpace(p.NextFrom) == "",
					Help:      "Only if the destination is also a finding worth naming.",
					Detail:    "\"Severity\", say, where the value routes AND means something. Otherwise use the list above."},
				ui.FormField{Field: "next_from", Type: "select", Label: "Route on the field", ShowWhen: routingShowWhen(p, "!choices"),
					Options: ownFieldOptions(p),
					Help:    "One of this step's own text fields, whose value is a step NAME.",
					Detail:  "A step can route ONE way: picking a field here hides the list above, and ticking that list hides this."},
				ui.FormField{Field: "targets", Type: "checklist", Label: "...which may name", ShowWhen: routingShowWhen(p, "!choices"),
					Options: otherPhaseOptions(def, p.Name),
					Help:    "The steps that field is allowed to name.",
					Detail:  "Leave it empty and anything the step returns is tried, with \"Then go to\" as the fallback."},
			)
		}
	}
	fields = append(fields,
		// State, not runtime. What survives coming back here is about what
		// this step SEES; it sat with the model select only because both
		// were leftovers, and it made "How this step runs" mean two things.
		ui.FormField{Type: "header", Label: "Coming back to this step"},
		ui.FormField{Field: "keep", Type: "checklist", Label: "On re-entry, keep only", Options: otherPhaseOptions(def, p.Name),
			Help:   "Steps whose findings survive coming BACK here a second time.",
			Detail: "Choose none to keep everything, which is the safe default. A re-route that silently wipes what earlier steps established is the expensive mistake."},
		// NOT collapsed. Which model answers here is a routing decision an
		// author makes deliberately and re-reads constantly; behind a shut
		// accordion it reads as a setting nobody has touched. The one thing
		// that WAS worth hiding — the tool limit — has left this panel
		// entirely (see phaseToolFields).
		ui.FormField{Type: "header", Label: "How this step runs"},
		// Hidden the moment the step is delegated: a delegate runs on its
		// OWN model, reasoning and tools, so these would be controls
		// somebody can change and be ignored for. The same rule the
		// built-in field rows follow. A tool step runs no model at all.
		// Kept while set: a stored value is not even inert under a
		// delegate, since a delegate missing from this deployment runs the
		// step INLINE with exactly these.
		ui.FormField{Field: "model", Type: "select", Label: "Which model", ShowWhen: keepWhileSet(p.Model, "runner:!agent|tool"), Options: []ui.SelectOption{
			{Value: "", Label: "Inherit the agent's routing"},
			{Value: "worker", Label: "Worker: the cheap, local one"},
			{Value: "lead", Label: "Lead: the precise, remote one"},
		},
			Help: "A routing decision or a transform is worker work; a step that commits to an explanation is usually lead."},
		ui.FormField{Field: "think", Type: "select", Label: "Reasoning", ShowWhen: keepWhileSet(p.Think, "runner:!agent|tool"), Options: []ui.SelectOption{
			{Value: "", Label: "Inherit the agent's setting"},
			{Value: "on", Label: "On: this step is a judgement"},
			{Value: "off", Label: "Off: this step is a transform"},
		}},
	)
	return fields
}

// phaseToolFields is the tool limit, alone, for its own panel.
//
// Alone because a FormPanel with no SubmitLabel auto-saves by POSTing the
// WHOLE record on every field change (see save() in the form runtime:
// "PATCH endpoints take just the changed field; POST gets full record").
// While this control shared a panel with the model select, changing a step
// to lead posted the tool list along with it — so a save whose intent was
// "run this step on the precise model" was also the save that wrote what
// the step may reach. Nothing decided that; the two just travelled in the
// same request. A separate panel is a separate request, and applyPhaseEdit
// touches only the keys a body carries, so neither can write the other now.
//
// Collapsed, because it is the rare setting and an unopened accordion is
// the right resting state for one — but the header carries the count, so a
// step that IS limited says so without being opened. A restriction you
// cannot see is the whole failure this came out of.
func phaseToolFields(p MachinePhase, cat editorCatalog) []ui.FormField {
	label := toolsLabel(p)
	switch {
	case PhaseReach(p) == ReachNone:
		label += ", nothing"
	case PhaseReach(p) == ReachRead:
		label += ", read-only"
	case len(p.Tools) > 0:
		label += " - " + strconv.Itoa(len(p.Tools)) + " named"
	}
	// Reached only with something stored (see phaseShowsTools), so this says
	// what is kept and that it is doing nothing, rather than hiding it.
	inert := strings.TrimSpace(p.Tool) != ""
	if inert {
		label += ", NOT IN EFFECT: this step calls " + p.Tool + " directly"
	}
	fields := []ui.FormField{
		ui.FormField{Type: "header", Label: label, Collapsed: true},
		// The primary control, and the only part of this panel that stays
		// true when the machine is run by a different agent or carried to
		// another deployment. A capability travels; a tool name does not.
		ui.FormField{Field: "reach", Type: "select", Label: "Tools this step may reach",
			Options: []ui.SelectOption{
				{Value: ReachAll, Label: "Everything the agent has",
					Help: "The default for a step the conversation waits in, or one that names tools. What the agent carries is what this step can use."},
				{Value: ReachRead, Label: "Read-only: nothing that writes or reaches the network",
					Help: "For a step that gathers and reports. Searching, listing and reading stay; posting, running and fetching go."},
				{Value: ReachNone, Label: "Nothing: this step only decides",
					Help:   "The default for a step that runs and hands on without naming tools. For a step that routes, classifies, or reshapes what it was handed.",
					Detail: "It also spares the step building a catalog it will not use."},
			},
			Help:   "Says what KIND of thing this step may do.",
			Detail: "Prefer it to naming tools. A catalog is assembled fresh every turn: an MCP server publishes its tools when it connects, a credential mints its own per session, an attachment mints more per agent. So a name can stop resolving without anybody changing this machine."},
		// The precise instrument, below the coarse one and shown only
		// where it can act: with the reach set to nothing there is
		// nothing left to narrow, and a control that cannot do anything
		// is a control somebody will spend time on anyway.
		//
		// Folded away while it holds nothing, so the reach above it reads
		// as the control and a hundred-row checklist does not bury it —
		// and OPEN the moment it holds something, because a restriction
		// you cannot see is the failure this whole panel came out of.
		// Same rule the groups inside it follow.
		ui.FormField{Type: "header", Label: nameNarrowingLabel(p),
			Collapsed: len(p.Tools) == 0,
			ShowWhen:  "reach:!none"},
		ui.FormField{Field: "tools", Type: "checklist", Label: toolsLabel(p),
			ShowWhen:    "reach:!none",
			Options:     toolChecklistOptions(cat.tools, p.Tools),
			Placeholder: "(no tools to offer)",
			Help:        toolsHelp(p)},
		// The other direction, and the one that keeps working as the agent
		// grows: the list above freezes a step at today's catalog, while this
		// one holds back what it names and lets everything else through.
		// Open whenever it holds something, for the same reason the list above
		// is — a restriction nobody can see is what this panel exists to end.
		ui.FormField{Type: "header", Label: denyHeaderLabel(p),
			Collapsed: len(p.Deny) == 0,
			ShowWhen:  "reach:!none"},
		ui.FormField{Field: "deny", Type: "checklist", Label: "Never in this step",
			ShowWhen:    "reach:!none",
			Options:     toolChecklistOptions(cat.tools, p.Deny),
			Placeholder: "(no tools to offer)",
			Help:        "Subtracted last, after everything above.",
			Detail:      "Ticking one here keeps the step current with the agent's catalog while holding back just this tool, which is what you want when a step should do its ordinary work but must not, say, search the public web. The workflow controls cannot be denied."},
	}
	if !inert {
		return fields
	}
	// A note ABOVE the controls, not buried in one help string: an author who
	// opens this drawer is looking at three live-looking selects, and the fact
	// that none of them does anything has to arrive before they start choosing.
	return append([]ui.FormField{
		ui.FormField{Type: "header", Label: "Kept, not applied",
			Help: "This step calls " + p.Tool + " directly, so it has no model and nothing below applies: " +
				"it reaches exactly that one tool whatever these say. They are kept because they would take " +
				"effect again the moment the tool is cleared and the step runs on a model. To make this step " +
				"CHOOSE a tool, or read a result and judge it, clear the tool above."},
	}, fields...)
}

// denyHeaderLabel titles the deny section, carrying its count when it has one,
// so a closed drawer still states what the step withholds.
func denyHeaderLabel(p MachinePhase) string {
	if n := len(p.Deny); n > 0 {
		return fmt.Sprintf("Withheld tools (%d)", n)
	}
	return "Withheld tools"
}

// nameNarrowingLabel titles the by-name section, carrying its count when
// it has one. A collapsed header that says only "advanced" is a drawer
// with no label on the front; one that says "3 named" is a statement
// about this step that can be read without opening anything.
func nameNarrowingLabel(p MachinePhase) string {
	if n := len(p.Tools); n > 0 {
		return "Narrow by name: " + strconv.Itoa(n) + " named"
	}
	return "Narrow by name (advanced)"
}

// phaseShowsTools decides whether the tool panel is rendered at all.
//
// This was a ShowWhen ("!agent") while the control lived beside the
// delegate field. A ShowWhen reads the values of ITS OWN form, and the
// delegate is now in the other panel, where this one cannot see it — so the
// decision moves to the server, which knows the same thing. Costs liveness:
// setting a delegate hides this on the next render rather than instantly.
//
// Hidden under a delegate because a delegate works from its own catalog and
// the list would be inert — EXCEPT when the step is already carrying one.
// Then hiding it is how a finding becomes unactionable: the checklist says
// "it names tools AND delegates, keep one" and one of the two ways to keep
// one is behind a control nothing can open.
func phaseShowsTools(p MachinePhase) bool { return phaseShowsToolsAs(p, storedRunner(p)) }

// phaseShowsToolsAs is phaseShowsTools for the step's answer to "what does
// this step's work", which may be a kind picked with nothing of it chosen
// yet (see stepRunner).
func phaseShowsToolsAs(p MachinePhase, runner string) bool {
	// A TOOL step has no model, so nothing in this panel can apply to it:
	// runToolPhase builds its own pool holding exactly the one tool the author
	// named, whatever the reach says. machine_try.go has said so for as long as
	// rehearsal has existed ("a tool step reaches exactly one thing, whatever
	// the reach says — there is no model to give a catalog to"); the editor
	// went on offering three choices about what a model may reach, next to a
	// control that says "No model, no tokens". An author reading both at once
	// is being told a step with no model decides something.
	//
	// Hidden when there is nothing stored. KEPT when there is — a leftover
	// reach or tool list from before this became a tool step is a setting that
	// would come back the moment the tool is cleared, and this panel exists
	// because a restriction you cannot see is worse than one you can. It says
	// it is not in effect instead of pretending it is.
	if runner == runnerTool {
		return len(p.Tools) > 0 || strings.TrimSpace(p.Reach) != ""
	}
	return len(p.Tools) > 0 || runner != runnerAgent
}

// phaseFormFields is the ADD form — a phase that does not exist yet, so
// its choices cannot be computed from it. Deliberately short: name it,
// say what it does, wire it afterwards where every option is real.
func phaseFormFields(def MachineDef) []ui.FormField {
	return []ui.FormField{
		{Field: "name", Type: "text", Label: "Name", Placeholder: "short_lowercase_name",
			Help: "Short handle, lowercase: triage, hunch, verify. It is how other steps point here."},
		{Field: "desc", Type: "text", Label: "What this step does",
			Placeholder: "what this step does, in one line...",
			Help:        "One line, for whoever reads the machine later. Not shown to the agent."},
		{Field: "prompt", Type: "textarea", Rows: 8, Label: "Instructions for this step",
			Help:   "What the agent should be doing here. Write the JOB, not the identity.",
			Detail: "Write it to a person. Do not ask for JSON: declare fields in the step's own section afterwards and the framework encodes them."},
		{Field: "resident", Type: "toggle", Label: "The conversation waits here",
			Help: "ON: a turn ENDS here and the person replies into it. OFF: it runs and hands straight on within the same turn."},
	}
}

// nameValueRows reads a "rows" field back into the map it edits. Rows are how
// a form edits a map at all — there is no map control — so the two halves of
// that translation live next to each other rather than at opposite ends of the
// file where one can be changed without the other.
func nameValueRows(v any) map[string]string {
	rows, ok := v.([]any)
	if !ok {
		return nil
	}
	out := map[string]string{}
	for _, r := range rows {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		name := strings.TrimSpace(mapStr(m, "name"))
		if name == "" {
			continue // a value with no name is a row somebody started and left
		}
		out[name] = mapStr(m, "value")
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// nameValueRowsOf is the other half: the map as the form reads it, sorted so
// the rows do not reshuffle between two loads of the same step.
func nameValueRowsOf(m map[string]string) []map[string]any {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, k := range names {
		out = append(out, map[string]any{"name": k, "value": m[k]})
	}
	return out
}

// url_ is a tiny path-escaper for ids that are already slugs; kept
// separate so the intent reads at the call site.
func url_(s string) string { return strings.TrimSpace(s) }

// machineEditor serves the spec the modal mounts.
func (T *OrchestrateApp) machineEditor(c *jsonapi.Call) (any, error) {
	mc, perr := T.machineAt(c)
	if perr != nil {
		return nil, perr
	}
	udb, user, def := c.UDB, c.User, mc.def
	return machineEditorSpec(def, editorCatalog{
		agents: agentOptions(udb, user), tools: phaseToolOptions(user),
		pipelines: pipelineOptions(udb, user), machines: childMachineOptions(udb, user, def),
		checklist: machineChecklist(udb, user, def), runners: T.stepRunners(def),
	}), nil
}

// machineMeta reads, and machineMetaSave merges, the machine-level fields.
//
// A MERGE, not a replace: this form holds three fields and the record
// has phases. A form panel that posts what it holds would otherwise take
// the phases with it — which is the exact failure patchAgent exists to
// prevent on the agent record.
func (T *OrchestrateApp) machineMeta(c *jsonapi.Call) (any, error) {
	mc, perr := T.machineAt(c)
	if perr != nil {
		return nil, perr
	}
	if err := mc.editable("edit"); err != nil {
		return nil, err
	}
	def := mc.def
	return map[string]any{
		"name": def.Name, "description": def.Description,
		"start": def.StartPhase(), "unattended": def.Unattended,
		"route_each_message": def.RouteEachMessage,
		"deny":               def.Deny,
	}, nil
}

// machineMetaSave merges the posted fields into the machine.
func (T *OrchestrateApp) machineMetaSave(c *jsonapi.Call, body map[string]any) (any, error) {
	mc, perr := T.machineAt(c)
	if perr != nil {
		return nil, perr
	}
	if err := mc.editable("edit"); err != nil {
		return nil, err
	}
	udb, user, def := mc.ed.db, mc.ed.owner, mc.def
	if v, ok := body["name"]; ok {
		def.Name = strings.TrimSpace(fmt.Sprint(v))
	}
	if v, ok := body["description"]; ok {
		def.Description = strings.TrimSpace(fmt.Sprint(v))
	}
	if v, ok := body["start"]; ok {
		def.Start = strings.TrimSpace(fmt.Sprint(v))
	}
	if _, ok := body["unattended"]; ok {
		def.Unattended = BoolArg(body, "unattended")
	}
	if _, ok := body["route_each_message"]; ok {
		def.RouteEachMessage = BoolArg(body, "route_each_message")
	}
	if _, ok := body["deny"]; ok {
		def.Deny = stringSliceFromArgs(body, "deny")
	}
	// Saved even when it does not validate. This is an editor: a
	// machine half-built is the normal state while somebody is
	// building it, and refusing to store the third field until the
	// tenth exists is how an editor becomes a puzzle. The checklist
	// says what is still wrong, and enterMachine already degrades to
	// an ordinary turn rather than breaking a conversation.
	saved, err := SaveMachineDefBy(udb, def, "update", "")
	if err != nil {
		return nil, jsonapi.Forbidden(err.Error())
	}
	return map[string]any{"ok": true, "checklist": machineChecklist(udb, user, saved)}, nil
}

// machinePhases is the phase CRUD the table and its forms use.
func (T *OrchestrateApp) machinePhases(c *jsonapi.Call) (any, error) {
	mc, perr := T.machineAt(c)
	if perr != nil {
		return nil, perr
	}
	if err := mc.editable("edit"); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(c.R.URL.Query().Get("name"))
	r, def := c.R, mc.def
	if name != "" {
		ph, found := def.Phase(name)
		if !found {
			return nil, errNotFound
		}
		// ?preview=1 — just the composed block and its framing, for
		// the in-place refresh after a save. Same function the page
		// renders from, so the two cannot drift.
		if r.URL.Query().Get("preview") == "1" {
			block, note := phasePreviewParts(def, ph)
			return map[string]any{"block": block, "note": note}, nil
		}
		rec := phaseRecord(ph)
		rec["reply_with"] = replyWithChoice(def, ph.ReplyWith) // the picker holds a step's name
		rec["runner"] = T.stepRunner(def.ID, ph)
		return rec, nil
	}
	rows := make([]map[string]any, 0, len(def.Phases))
	for _, p := range def.Phases {
		rows = append(rows, phaseRow(p))
	}
	return rows, nil
}

// machinePhaseSave edits the named step, or adds one.
func (T *OrchestrateApp) machinePhaseSave(c *jsonapi.Call, body map[string]any) (any, error) {
	mc, perr := T.machineAt(c)
	if perr != nil {
		return nil, perr
	}
	if err := mc.editable("edit"); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(c.R.URL.Query().Get("name"))
	udb, user, def := mc.ed.db, mc.ed.owner, mc.def
	target := name
	if target == "" {
		target = strings.TrimSpace(fmt.Sprint(body["name"]))
	}
	if target == "" || target == "<nil>" {
		return nil, jsonapi.BadRequest("give the phase a name")
	}
	idx := -1
	for i, p := range def.Phases {
		if p.Name == target {
			idx = i
			break
		}
	}
	// A CREATE names the step in its body and posts to the bare
	// collection. A form still addressing ?name=X after X was renamed
	// or removed is stale, and treating its save as a create would
	// resurrect the old step next to the new one — the kind of ghost
	// nobody notices until the router starts offering both.
	if idx < 0 && name != "" {
		return nil, jsonapi.NotFound("no step called " + strconv.Quote(name) + ", it was renamed or removed; reload the editor")
	}
	// And the mirror image: the ADD form naming a step that already
	// exists must not quietly merge onto it — the rename path refuses
	// this exact collision, and a create that half-overwrites a step
	// someone built is worse than either.
	if idx >= 0 && name == "" {
		return nil, jsonapi.BadRequest("a step called " + strconv.Quote(target) + " already exists: edit it in its own section, or pick another name")
	}
	var ph MachinePhase
	if idx >= 0 {
		ph = def.Phases[idx]
	} else {
		ph = MachinePhase{Name: target}
	}
	before := ph
	applyPhaseEdit(&ph, body)
	// Every save of the step form posts the runner; a body without one (the
	// add form, Builder, an older page) leaves the four fields as it set them.
	if v, sent := body["runner"]; sent && v != nil && strings.TrimSpace(fmt.Sprint(v)) != "" {
		if err := T.applyRunner(def.ID, before, &ph, strings.TrimSpace(fmt.Sprint(v))); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	}
	// The picker posts a step's name; stored, it is that step's answer.
	if _, sent := body["reply_with"]; sent {
		ph.ReplyWith = replyWithFromChoice(def, ph.ReplyWith)
	}
	if idx >= 0 {
		// A rename. Two names are in play, and both need care: the
		// new one must not collide with another step (references
		// would silently re-point at it), and every reference to the
		// old one is rewritten so a rename is one edit rather than a
		// scavenger hunt through the checklist.
		//
		// The edited copy is placed FIRST and RenameStep runs on the
		// slice after — never the other way round: RenameStep also
		// rewrites the renamed step's OWN references (a guard_to
		// pointing at itself, its old name in its own guard), and a
		// stale copy assigned afterwards would quietly undo exactly
		// those.
		if ph.Name != target {
			if _, taken := def.Phase(ph.Name); taken {
				return nil, jsonapi.BadRequest("a step called " + strconv.Quote(ph.Name) + " already exists: renaming this one onto it would point its references somewhere else")
			}
			def.Phases[idx] = ph
			def.RenameStep(target, ph.Name)
			Log("[orchestrate.machines] user=%q renamed step %q to %q in %q (references rewritten)", user, target, ph.Name, def.Name)
		} else {
			def.Phases[idx] = ph
		}
	} else {
		def.Phases = append(def.Phases, ph)
		// The first phase added to an empty machine is where it
		// starts, because there is nowhere else it could.
		if strings.TrimSpace(def.Start) == "" {
			def.Start = ph.Name
		}
	}
	saved, err := SaveMachineDefBy(udb, def, "update", "")
	if err != nil {
		return nil, jsonapi.Forbidden(err.Error())
	}
	Log("[orchestrate.machines] user=%q edited phase %q of %q", user, ph.Name, def.Name)
	// id/name/slug are what the ADD form's redirect substitutes to
	// reopen the editor on the step just created. The per-step
	// panels post here too and ignore them.
	return map[string]any{
		"ok": true, "checklist": machineChecklist(udb, user, saved),
		"id": saved.ID, "name": ph.Name, "slug": ui.SectionSlug(ph.Name),
	}, nil
}

// machinePhaseDelete removes the named step.
func (T *OrchestrateApp) machinePhaseDelete(c *jsonapi.Call, _ struct{}) (any, error) {
	mc, perr := T.machineAt(c)
	if perr != nil {
		return nil, perr
	}
	if err := mc.editable("edit"); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(c.R.URL.Query().Get("name"))
	udb, user, def := mc.ed.db, mc.ed.owner, mc.def
	// The references go with it. A name left pointing at a deleted
	// step is not work the author forgot — it is part of the
	// deletion, and reporting it as something to fix blames somebody
	// for doing what they meant.
	rewritten := def.RemoveStep(name)
	saved, err := SaveMachineDefBy(udb, def, "update", "")
	if err != nil {
		return nil, jsonapi.Forbidden(err.Error())
	}
	Log("[orchestrate.machines] user=%q removed phase %q from %q (rewrote %v)", user, name, def.Name, rewritten)
	return map[string]any{"deleted": name, "rewritten": rewritten, "checklist": machineChecklist(udb, user, saved)}, nil
}

// applyPhaseEdit merges a form's fields onto a phase. Only keys the form
// actually sent are touched, so a partial save from one section cannot
// blank a field another section owns.
func applyPhaseEdit(ph *MachinePhase, body map[string]any) {
	str := func(k string) (string, bool) {
		v, ok := body[k]
		if !ok {
			return "", false
		}
		return strings.TrimSpace(fmt.Sprint(v)), true
	}
	if v, ok := str("name"); ok && v != "" {
		ph.Name = v
	}
	if v, ok := str("desc"); ok {
		ph.Desc = v
	}
	if v, ok := str("prompt"); ok {
		ph.Prompt = v
	}
	if v, ok := str("next"); ok {
		ph.Next = v
	}
	if v, ok := str("next_from"); ok {
		ph.NextFrom = v
	}

	if _, ok := body["choices"]; ok {
		ph.Choices = stringSliceFromArgs(body, "choices")
	}
	if v, ok := str("agent"); ok {
		ph.Agent = v
	}
	if v, ok := str("pipeline"); ok {
		ph.Pipeline = v
	}
	if v, ok := str("machine"); ok {
		ph.Machine = v
	}
	if v, ok := str("guard"); ok {
		ph.Guard = v
	}
	if v, ok := str("reply_with"); ok {
		ph.ReplyWith = v
	}
	if v, ok := str("guard_to"); ok {
		ph.GuardTo = v
	}
	if v, ok := str("think"); ok {
		ph.Think = normalizePhaseThink(v)
	}
	if v, ok := str("model"); ok {
		ph.Model = v
	}
	if _, ok := body["keep"]; ok {
		ph.Keep = stringSliceFromArgs(body, "keep")
	}
	if _, ok := body["exits_to"]; ok {
		ph.ExitsTo = stringSliceFromArgs(body, "exits_to")
	}
	if _, ok := body["resident"]; ok {
		ph.Resident = BoolArg(body, "resident")
	}
	if _, ok := body["required"]; ok {
		ph.Required = BoolArg(body, "required")
	}
	if v, ok := str("tool"); ok {
		ph.Tool = v
	}
	if v, ok := body["args"]; ok {
		ph.Args = nameValueRows(v)
	}
	if v, ok := str("reach"); ok {
		ph.Reach = strings.ToLower(strings.TrimSpace(v))
	}
	if _, ok := body["tools"]; ok {
		ph.Tools = stringSliceFromArgs(body, "tools")
	}
	if _, ok := body["deny"]; ok {
		ph.Deny = stringSliceFromArgs(body, "deny")
	}
	if v, ok := body["output"]; ok {
		ph.Output = outputsFromAny(v)
	}
	if v, ok := body["accumulates"]; ok {
		ph.Accumulates = accumulatorsFromAny(v)
	}
	// "targets" is not a phase field of its own: it is the allowed-value
	// set of the field next_from points at. Kept flat in the form because
	// that is where the choice is made — a person picking where a step can
	// go should not have to know it is stored on the field.
	//
	// Applied AFTER output, necessarily: the rows the form posts carry no
	// enum (outputsFromAny never reads one), so writing targets onto the
	// OLD rows and then replacing them wiped the routing set on every
	// full-record save.
	if _, ok := body["targets"]; ok {
		setRoutingTargets(ph, stringSliceFromArgs(body, "targets"))
	}
}

// accumulatorsFromAny reads the rows field back into contributions. A row
// with neither a list nor a field is the empty one the editor leaves
// behind, not an authoring mistake, so it is dropped in silence.
func accumulatorsFromAny(v any) []MachineAccumulator {
	rows, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []MachineAccumulator
	for _, r := range rows {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		acc := MachineAccumulator{
			Name: strings.TrimSpace(mapStr(m, "name")),
			From: strings.TrimSpace(mapStr(m, "from")),
			Mode: strings.ToLower(strings.TrimSpace(mapStr(m, "mode"))),
			By:   strings.TrimSpace(mapStr(m, "by")),
		}
		if acc.Name == "" && acc.From == "" {
			continue
		}
		out = append(out, acc)
	}
	return out
}

// accumulatorRows renders a phase's contributions for the rows editor.
func accumulatorRows(p MachinePhase) []map[string]any {
	out := make([]map[string]any, 0, len(p.Accumulates))
	for _, a := range p.Accumulates {
		out = append(out, map[string]any{"name": a.Name, "from": a.From, "mode": a.Mode, "by": a.By})
	}
	return out
}

// outputsFromAny reads the rows field back into declared output fields.
// Rows with no name are dropped rather than stored: the editor adds a
// blank row the moment somebody clicks Add, and an unnamed field is a
// problem the checklist would then report at them for existing.
func outputsFromAny(v any) []PipelineField {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]PipelineField, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name := strings.TrimSpace(fmt.Sprint(m["name"]))
		if name == "<nil>" {
			name = ""
		}
		// A row that picked a built-in IS that built-in, whatever is in
		// the name box — the box is hidden for those rows, and a stale
		// value left in it from before the choice must not win.
		if kind := strings.TrimSpace(fmt.Sprint(m["builtin"])); kind != "" && kind != "<nil>" && kind != customFieldKind {
			if _, isBuiltin := BuiltinRefForFieldName(kind); isBuiltin {
				name = kind
			}
		}
		if name == "" {
			continue
		}
		f := PipelineField{Name: name}
		if t := strings.TrimSpace(fmt.Sprint(m["type"])); t != "" && t != "<nil>" {
			f.Type = PipelineFieldType(t)
		}
		if d := strings.TrimSpace(fmt.Sprint(m["desc"])); d != "" && d != "<nil>" {
			f.Desc = d
		}
		// A "from" written by hand survives; a field NAMED after a
		// built-in needs nothing here, because that rule lives in core
		// where every door passes through it (MachinePhase.normalized).
		if from := strings.TrimSpace(fmt.Sprint(m["from"])); from != "" && from != "<nil>" {
			f.From = from
		}
		f.Required = BoolArg(m, "required")
		out = append(out, f)
	}
	return out
}

// phaseRecord is one phase as the edit form reads it.
func phaseRecord(p MachinePhase) map[string]any {
	rows := make([]map[string]any, 0, len(p.Output))
	for _, f := range p.Output {
		// The kind column is derived, never stored: a field named after
		// a built-in IS that built-in (core decides this, at every door),
		// so the form is told what the definition already means rather
		// than carrying a second copy that could disagree with it.
		kind, name := customFieldKind, f.Name
		if _, isBuiltin := BuiltinRefForFieldName(f.Name); isBuiltin {
			// The kind carries the identity for these, and the name box
			// is hidden — so leave it EMPTY. Handing back "now" would
			// pre-fill that box the moment somebody switched the row to
			// Variable, and a variable named after a built-in is read as
			// that built-in at every door: the switch would appear to do
			// nothing.
			kind, name = f.Name, ""
		}
		rows = append(rows, map[string]any{
			"name": name, "type": string(f.Type), "required": f.Required,
			"desc": f.Desc, "from": f.From, "builtin": kind,
		})
	}
	return map[string]any{
		"name": p.Name, "desc": p.Desc, "prompt": p.Prompt,
		"resident": p.Resident, "required": p.Required, "next": p.Next, "next_from": p.NextFrom, "agent": p.Agent,
		"pipeline": p.Pipeline, "machine": p.Machine, "accumulates": accumulatorRows(p),
		"guard": p.Guard, "guard_to": p.GuardTo, "reply_with": p.ReplyWith,
		"think": p.Think, "reach": PhaseReach(p), "tools": p.Tools, "deny": p.Deny, "output": rows,
		"tool": p.Tool, "args": nameValueRowsOf(p.Args),
		"model": p.Model, "keep": p.Keep, "targets": routingTargetsOf(p), "exits_to": p.ExitsTo,
		"choices": p.Choices,
	}
}

// phaseRow is one phase as the table shows it — in the terms the form
// asks about, not the field names it stores.
func phaseRow(p MachinePhase) map[string]any {
	kind := "moves on"
	if p.Resident {
		kind = "waits here"
	}
	goes := p.Next
	switch {
	case p.RoutesBy() != "" && len(p.RoutingChoices()) > 0:
		goes = "chooses: " + strings.Join(p.RoutingChoices(), ", ")
		if p.Next != "" {
			goes += " (else " + p.Next + ")"
		}
	case p.NextFrom != "" && p.Next != "":
		goes = "decided by " + p.NextFrom + " (else " + p.Next + ")"
	case p.NextFrom != "":
		goes = "decided by " + p.NextFrom
	case p.Resident && p.Next == "":
		goes = "-"
	case goes == "":
		goes = "nowhere yet"
	}
	var names []string
	for _, f := range p.Output {
		names = append(names, f.Name)
	}
	establishes := strings.Join(names, ", ")
	if establishes == "" {
		establishes = "-"
	}
	return map[string]any{
		"name": p.Name, "kind": kind, "goes": goes, "establishes": establishes,
		"outputs": strconv.Itoa(len(p.Output)),
	}
}
