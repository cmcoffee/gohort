// The settings an agent can answer for itself, and what answers when it has not.
//
// A setting stored as a bool on an agent cannot express this. "Off because the
// default is off" and "off because I set it" are the same false, and the
// difference only appears later, when the default changes: one agent should
// follow and the other should not, and nothing recorded which was which.
//
// So a setting that can be defaulted is stored as a STRING, empty meaning "not
// decided here". The same reason gob cannot carry a *bool in this codebase: a
// pointer that must distinguish unset from false does not survive the round
// trip, and a string does.
//
// THERE IS ONE DEFAULT AND AN ADMINISTRATOR SETS IT. There used to be a
// per-owner rung here as well - every owner carried their own default for
// their own fleet - and it was one rung too many. Two pages could answer the
// same question, an owner reading theirs could not see the deployment's, and
// the layer bought nothing a per-agent answer did not already buy. See
// deployment_defaults.go, which now holds both the default and the ceiling.

package orchestrate

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/effort"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/prompts"
)

// The settings that can carry a fleet default. Named, not open: a key nobody
// reads is a control that appears to work.
const (
	defaultWorkspaceNetwork = "workspace_network"
	defaultShareCortex      = "share_cortex"
	defaultShareReference   = "share_reference"
	defaultShareNotes       = "share_notes"
	defaultShareUploads     = "share_uploads"
	defaultInboundMode      = "inbound_mode"
	defaultGuardrailDepth   = "guardrail_depth"
	defaultConsultLead      = "consult_lead"
)

// Tri-state values. Empty is the third and is never written: it is what a
// record holds when nobody has decided.
const (
	settingOn  = "on"
	settingOff = "off"
)

// agentWorkspaceNetwork resolves whether code in this agent's workspace may
// open a connection, in the order the answers override each other.
//
// The agent's own answer, then the legacy bool for a record written before
// this existed, then the owner's default, then the framework's: allowed. The
// framework's answer is last and is OPEN, which is what every deployment did
// before any of this and must stay true for one that sets nothing.
func agentWorkspaceNetwork(db Database, rec AgentRecord) bool {
	return settingIsOn(db, rec, defaultWorkspaceNetwork)
}

// workspaceNetworkSource says WHERE that answer came from, for a page that has
// to show an override as an override rather than as a value.
func workspaceNetworkSource(db Database, rec AgentRecord) string {
	return settingSource(db, rec, defaultWorkspaceNetwork)
}


// triSetting describes one setting that can carry a fleet default.
//
// A table rather than a resolver each, because the shape is identical every
// time: the agent's own answer, a record written before the tri-state, the
// owner's default, the framework's. Written out four times it drifts in the
// order or in what an empty value means, and the difference between those is
// whether a fleet blocks something or opens it.
type triSetting struct {
	key string // the fleet-default key, and the record's json field
	// own reads the agent's own tri-state answer: "on", "off" or "".
	own func(AgentRecord) string
	// legacy reads a record written before this setting was tri-state, and
	// reports whether it said anything. Only a value the old field could
	// actually record counts: most were bools that could express one side.
	legacy func(AgentRecord) (string, bool)
	// framework is the answer when nobody has given one. It is what the
	// deployment did before any of this existed and must stay that way for
	// one that sets nothing.
	framework string
	// values are what may be stored, empty aside. Declared per setting
	// because they are not all on and off: inbound reach takes its own modes,
	// and a shared on/off check would refuse them while looking correct.
	values []string
	// words is what each value is CALLED, per setting, because the stored
	// value is not a word anybody can act on: "on" means allowed for the
	// workspace ceiling, shared for a memory layer and permitted for uploads.
	// A page that printed the stored value six times would be six rows of
	// "on" and nothing to choose between them.
	//
	// Declared here so the admin selects, the per-agent selects and the line
	// that says where an answer came from all say the same thing. They said
	// three different things when each built its own.
	words map[string]string
	// strictness orders every value this setting takes from LOOSEST to
	// STRICTEST, which is what lets the deployment ceiling clamp generically.
	//
	// Declared rather than derived, because "stricter" does not run the same
	// way for all of them: for workspace reach off is stricter, for the share
	// layers off is stricter, and for inbound the order runs any, only, none.
	// A ceiling that guessed would clamp half of these the wrong way, and
	// clamping the wrong way is the one failure a ceiling must not have.
	//
	// Includes the empty string where empty is a real value (inbound's "any"),
	// and omits it where empty only means "nobody decided".
	strictness []string
	// unknown is what a value outside strictness reads as, where reading it
	// as itself would fail open. Empty keeps the value as it is.
	unknown string
}

// onOff is the common case, named once so a setting that takes it says so
// rather than repeating a literal that could drift.
func onOff() []string { return []string{settingOn, settingOff} }

// sharedOrPrivate names the two sides of a memory layer on a SHARED agent.
//
// Not "they see it" and "kept to yourself", which is what these said and which
// overstates both sides. A recipient's view of a shared agent is already
// narrow, so "they see it" reads as a disclosure it is not; and the off side
// is not withholding, it is the recipient building a layer of their own that
// the owner never reads either. Shared or private is what actually differs.
//
// "Private" here is about this LAYER, not about Private mode on the Network
// tab, which is the turn's network cutoff. They share a word and nothing else.
// In context the word is the plain one - the owner's cortex stays private -
// and inventing a second vocabulary to keep them apart would cost more than
// the collision does.
func sharedOrPrivate() map[string]string {
	return map[string]string{settingOn: "Shared", settingOff: "Private"}
}

// settingWord is what one value of one setting is CALLED. Falls back to the
// stored value, so a value added without a word still renders as something
// rather than as an empty option.
func settingWord(key, value string) string {
	if s, ok := triSettings[key]; ok {
		if w := s.words[value]; w != "" {
			return w
		}
	}
	if value == "" {
		return "not set"
	}
	return value
}

// looseToStrict is the strictness order for an on/off setting. On is the loose
// side of every one of them: the workspace may dial, the person it is shared
// with sees the layer.
func looseToStrict() []string { return []string{settingOn, settingOff} }

var triSettings = map[string]triSetting{
	defaultWorkspaceNetwork: {
		key:   defaultWorkspaceNetwork,
		words: map[string]string{settingOn: "Allowed", settingOff: "Blocked"},
		own: func(a AgentRecord) string { return a.WorkspaceNetwork },
		// The old field could only ever record a BLOCK.
		legacy:    func(a AgentRecord) (string, bool) { return settingOff, a.WorkspaceNoNetwork },
		framework:  settingOn,
		values:     onOff(),
		strictness: looseToStrict(),
	},
	defaultShareCortex: {
		key:       defaultShareCortex,
		words:     sharedOrPrivate(),
		own:       func(a AgentRecord) string { return a.ShareCortex },
		legacy:    func(a AgentRecord) (string, bool) { return settingOff, a.ShareHoldCortex },
		framework:  settingOn,
		values:     onOff(),
		strictness: looseToStrict(),
	},
	defaultShareReference: {
		key:       defaultShareReference,
		words:     sharedOrPrivate(),
		own:       func(a AgentRecord) string { return a.ShareReference },
		legacy:    func(a AgentRecord) (string, bool) { return settingOff, a.ShareHoldReference },
		framework:  settingOn,
		values:     onOff(),
		strictness: looseToStrict(),
	},
	defaultShareNotes: {
		key:   defaultShareNotes,
		words: sharedOrPrivate(),
		own: func(a AgentRecord) string { return a.ShareNotes },
		// The one legacy flag stored POSITIVELY: it granted rather than
		// withheld, so a true means on and its framework answer is off.
		legacy:    func(a AgentRecord) (string, bool) { return settingOn, a.ShareMemoryExplicit },
		framework:  settingOff,
		values:     onOff(),
		strictness: looseToStrict(),
	},
	defaultShareUploads: {
		key:       defaultShareUploads,
		words:     map[string]string{settingOn: "Allowed", settingOff: "Not allowed"},
		own:       func(a AgentRecord) string { return a.ShareUploads },
		legacy:    func(a AgentRecord) (string, bool) { return settingOff, a.ShareNoUploads },
		framework:  settingOn,
		values:     onOff(),
		strictness: looseToStrict(),
	},
	defaultGuardrailDepth: {
		key: defaultGuardrailDepth,
		words: map[string]string{
			prompts.RuleDepthQuick: "Quick", prompts.RuleDepthModerate: "Moderate", prompts.RuleDepthThorough: "Thorough"},
		own:    func(a AgentRecord) string { return a.GuardrailDepth },
		legacy: func(AgentRecord) (string, bool) { return "", false },
		// Quick is what every agent's rules were checked at before this
		// existed, and a deployment that sets nothing keeps it.
		framework: prompts.RuleDepthQuick,
		values:    prompts.RuleDepths(),
		// Quicker is looser: a limit says "no agent's rules are checked more
		// hastily than this".
		strictness: prompts.RuleDepths(),
	},
	defaultConsultLead: {
		key:   defaultConsultLead,
		words: map[string]string{settingOn: "On", settingOff: "Off"},
		own:   func(a AgentRecord) string { return a.ConsultLead },
		// Off unless somebody chooses it, for every agent: consulting is the
		// first level that sends what the worker sees to the lead, which is
		// usually remote, so no agent does it by default. An agent that can
		// author used to have it on by default, from when consult rode along
		// with the authoring toolset; that made Builder, and any agent given
		// authoring, send its plans and questions out unasked.
		legacy:     func(AgentRecord) (string, bool) { return "", false },
		framework:  settingOff,
		values:     onOff(),
		strictness: looseToStrict(),
	},
	defaultInboundMode: {
		key: defaultInboundMode,
		words: map[string]string{
			inboundAny: "Anyone", inboundOnly: "Only its named callers", inboundNone: "Nobody"},
		// Not on/off: its values are the inbound modes, and "" already meant
		// "any agent". It carries a default the same way regardless.
		own:       func(a AgentRecord) string { return a.InboundMode },
		legacy:    func(AgentRecord) (string, bool) { return "", false },
		framework: inboundAny,
		values:    []string{inboundOnly, inboundNone},
		// inboundAny is the loosest and is spelled "", which here is a VALUE
		// and not an absence: an agent that has answered nothing accepts
		// anyone, so a ceiling has something to clamp.
		strictness: []string{inboundAny, inboundOnly, inboundNone},
		// A value it does not know (stored before saves were checked, or
		// written around them) refuses everyone: every reader's switch would
		// otherwise fall through to "anyone".
		unknown: inboundNone,
	},
}

// resolveSetting answers one setting for one agent, in the order the answers
// override each other.
func resolveSettingRaw(db Database, rec AgentRecord, key string) string {
	s, ok := triSettings[key]
	if !ok {
		return ""
	}
	if v := strings.TrimSpace(s.own(rec)); v != "" {
		return v
	}
	if v, said := s.legacy(rec); said {
		return v
	}
	if v := deploymentSetting(db, deploymentDefault, s.key); v != "" {
		return v
	}
	return s.framework
}

// resolveSetting answers one setting and applies the deployment's ceiling.
//
// Every reader goes through here. resolveSettingRaw is what the chain alone
// says, kept separate so a page can show an owner what they set beside what
// the deployment allows - a ceiling that silently rewrote the answer would
// leave somebody reading their own control and not believing it.
func resolveSetting(db Database, rec AgentRecord, key string) string {
	v := clampToDeploymentMaximum(db, key, resolveSettingRaw(db, rec, key))
	if s := triSettings[key]; s.unknown != "" && !slices.Contains(s.strictness, v) {
		return s.unknown
	}
	return v
}

// settingIsOn is the bool form, for a setting whose values are on and off.
func settingIsOn(db Database, rec AgentRecord, key string) bool {
	return resolveSetting(db, rec, key) == settingOn
}

// settingSource is the whole line that goes under a per-agent control: what
// the setting is, and whether this agent decided it or is following.
//
// It LEADS with which of those it is, because that is what the reader is
// deciding about. The line used to open "Currently " and then name a rung
// ("from the default for all agents: off"), which buried both halves: the
// value arrived last and in its stored spelling, and "currently" is true of
// every value a control has ever shown.
//
// In the setting's own WORDS. "on" means allowed for the workspace ceiling and
// shared for a memory layer, and a line reading "on" tells a reader nothing
// they can act on.
func settingSource(db Database, rec AgentRecord, key string) string {
	s, ok := triSettings[key]
	if !ok {
		return ""
	}
	word := func(v string) string { return settingWord(key, v) }
	// The limit, said wherever one is set. A select missing the option
	// somebody came to pick, with nothing explaining why, reads as a broken
	// control - and the reason is a deployment limit they may not be able to
	// see. Absent where none is set: a line explaining a constraint nobody
	// imposed is noise on every other deployment.
	limit := ""
	if v := effectiveDeploymentMaximum(db, key); v != "" && len(s.strictness) > 0 && v != s.strictness[0] {
		limit = " Limit: " + word(v) + ", so nothing looser can be set here."
	}
	// The agent's OWN answer, which is the only one a limit can be said to
	// override. An agent that has decided nothing is not asking for anything,
	// so reporting it as held would tell somebody their setting was overruled
	// when they never made one - and it would say so on every agent in a
	// deployment that has a limit at all.
	own := strings.TrimSpace(s.own(rec))
	if own == "" {
		if v, said := s.legacy(rec); said {
			own = v
		}
	}
	if own != "" {
		if held := clampToDeploymentMaximum(db, key, own); held != own {
			return "Held at " + word(held) + " by the deployment limit - this agent asks for " + word(own) + "."
		}
		return "Set on this agent: " + word(own) + ". Default: " + word(effectiveDeploymentDefault(db, key)) + "." + limit
	}
	// Following. Named as the DEFAULT rather than as a rung it came from: an
	// owner does not care which store answered, they care that this agent has
	// not decided and will move if the default does.
	return "Default: " + word(effectiveDeploymentDefault(db, key)) + ". This agent has not decided, so it follows." + limit
}

// How an agent uses the lead model, as one choice. Two fields store it,
// LeadModel (every turn on the lead) and ConsultLead (the worker may ask the
// lead when stuck), and they made two controls whose fourth combination did
// nothing: a turn already on the lead gains nothing by consulting it. The
// editor shows one choice, lead_use, and these translate both ways.
const (
	leadUseLead    = "lead"
	leadUsePlan    = "plan"
	leadUseHybrid  = "hybrid"
	leadUseConsult = "consult"
	leadUseOff     = "off"
)

// The levels of lead help, least to most, as the editor's scale shows them:
//
//   - Worker only: the lead is never used.
//   - Lead as consultant: the worker drives, may ask the lead, and every plan
//     it makes goes past the lead first (lead_plan_check.go).
//   - Hybrid: as the consultant, and the lead reviews the finished reply of
//     a turn that did work (lead_review.go). The balance to tune for.
//   - Lead orchestrates: the lead plans every turn and writes the reply.
//   - Lead only: the lead runs the whole turn.
//
// Stored as the fields that were here before the levels (LeadModel,
// LeadPlans, LeadReview, ConsultLead): hybrid is LeadReview, so an agent
// saved on "Lead reviews" is a hybrid, with nothing rewritten.

// leadUseOf is the agent's choice as it stands, its consult setting resolved
// through the deployment default it may be following.
func leadUseOf(db Database, a AgentRecord) string {
	switch {
	case a.LeadModel && a.LeadPlans:
		return leadUsePlan
	case a.LeadModel:
		return leadUseLead
	case a.LeadReview:
		return leadUseHybrid
	case settingIsOn(db, a, defaultConsultLead):
		return leadUseConsult
	}
	return leadUseOff
}

// consultAllowed reports whether the deployment lets agents consult the lead
// at all: its ceiling on the consult setting.
func consultAllowed(db Database) bool {
	return slices.Contains(deploymentDefaultChoices(db, defaultConsultLead), settingOn)
}

// leadAsks reports whether the agent works with the lead beside the worker:
// consultant or hybrid, on a turn the worker drives. Both may consult the
// lead and send it their plans.
func leadAsks(db Database, a AgentRecord) bool {
	switch leadUseOf(db, a) {
	case leadUseConsult:
		return true
	case leadUseHybrid:
		return consultAllowed(db)
	}
	return false
}

// leadUseDefault is what an agent that has decided nothing gets.
func leadUseDefault(db Database, a AgentRecord) string {
	a.LeadModel, a.LeadPlans, a.LeadReview, a.ConsultLead = false, false, false, ""
	return leadUseOf(db, a)
}

// applyLeadUse sets the stored fields for choice v. Choosing what the agent
// already has changes nothing, so a form that sends back every field it
// loaded never pins an agent that is following the default. A consult choice
// that matches the default is stored as following it, for the same reason.
func applyLeadUse(db Database, a *AgentRecord, v string) {
	v = strings.TrimSpace(v)
	if v == "review" { // the hybrid level, saved when it was "Lead reviews"
		v = leadUseHybrid
	}
	if v == "" || v == leadUseOf(db, *a) {
		return
	}
	switch v {
	case leadUseLead, leadUsePlan:
		a.LeadModel = true
		a.LeadPlans = v == leadUsePlan
		a.LeadReview = false
	case leadUseHybrid:
		// The worker runs the turn with the lead as its partner: the
		// consultant, every plan, and the review of a finished reply. The
		// consultant comes with the level (consultOffered), so the agent's
		// own consult setting is left to follow the default.
		a.LeadModel, a.LeadPlans, a.LeadReview = false, false, true
		a.ConsultLead = ""
	case leadUseConsult, leadUseOff:
		a.LeadModel, a.LeadPlans, a.LeadReview = false, false, false
		want := settingOn
		if v == leadUseOff {
			want = settingOff
		}
		probe := *a
		probe.ConsultLead = ""
		if resolveSetting(db, probe, defaultConsultLead) == want {
			a.ConsultLead = ""
		} else {
			a.ConsultLead = want
		}
	}
}

// How an agent reasons, as one choice. Two fields store it, Think (on, off,
// or "" for the route to decide) and Effort (a level, or "" for the tier's),
// and a set Effort already decides Think (AgentRecord.thinkMode), so they made
// two controls where Effort Off and Think Off were the same thing. The editor
// shows one choice, reasoning: Default, Off, or a level. Think "on" with no
// level reads as Default: the route reasons unless the admin turned it off,
// and a forced on with nothing to say how hard is what a level is for.

// reasoningOf is the agent's choice as it runs: a set Effort, else Think.
func reasoningOf(a AgentRecord) string {
	if e := effort.Norm(a.Effort); e != "" {
		return e
	}
	if a.Think == "off" {
		return "off"
	}
	return ""
}

// applyReasoning sets the stored fields for choice v: "" (the route decides
// whether, the tier how hard), "off", or an effort level. Each choice stores
// one exact pair, so a form sending back what it loaded runs as it did; a
// value that is not a choice is ignored.
func applyReasoning(a *AgentRecord, v string) {
	switch v = strings.ToLower(strings.TrimSpace(v)); v {
	case "":
		a.Effort, a.Think = "", ""
	default:
		if effort.Norm(v) != "" {
			a.Effort, a.Think = v, thinkForEffort(v, a.Think)
		}
	}
}

// applyEditorChoices applies the editor's one-choice fields, lead_use and
// reasoning, from a posted body onto a. They go after the stored fields they
// stand for, so the choice wins over the echoed fields beside it.
func applyEditorChoices(db Database, a *AgentRecord, sent map[string]json.RawMessage) {
	var choice string
	if v, ok := sent["lead_use"]; ok && json.Unmarshal(v, &choice) == nil {
		applyLeadUse(db, a, choice)
	}
	choice = ""
	if v, ok := sent["reasoning"]; ok && json.Unmarshal(v, &choice) == nil {
		applyReasoning(a, choice)
	}
	var join bool
	if v, ok := sent["new_tools_join"]; ok && json.Unmarshal(v, &join) == nil {
		applyNewToolsJoin(a, join)
	}
}

// applyNewToolsJoin is the access page's "New tools join on their own"
// switch over ToolsSettledAt: on clears it, off settles the agent now. Off
// again keeps the moment it first settled, so a save that echoes the switch
// does not move it.
func applyNewToolsJoin(a *AgentRecord, join bool) {
	switch {
	case join:
		a.ToolsSettledAt = time.Time{}
	case a.ToolsSettledAt.IsZero():
		a.ToolsSettledAt = time.Now()
	}
}

// takesNewTools reports whether a loads every custom tool its owner approves
// from now on, the day it is approved, whatever it does: never settled, and
// nothing narrower deciding its tools (a tool list of its own, no tools at
// all). Builder is not counted: it loads every tool on purpose, to run and fix
// them. The same rule as poolToolGate.heldBack, read the other way round.
func takesNewTools(db Database, a AgentRecord) bool {
	g := newPoolToolGate(db, a)
	return !g.builder && !g.noTools && g.allow == nil && g.settled.IsZero()
}

// agentsTakingNewTools is the person's agents that take every new custom
// tool, for the all-agents page: their own and the built-in ones they use,
// not an app's agents, which the app's settings govern.
func agentsTakingNewTools(udb Database, user string) []AgentRecord {
	var out []AgentRecord
	for _, a := range listAgents(udb, user) {
		if isAppAgent(a.ID) || a.OwningApp != "" {
			continue
		}
		if a.Owner != user && a.Owner != seedOwner {
			continue
		}
		if takesNewTools(udb, a) {
			out = append(out, a)
		}
	}
	return out
}

// newToolsRows is that list as table rows.
func (T *OrchestrateApp) newToolsRows(c *jsonapi.Call) (any, error) {
	rows := []map[string]any{}
	for _, a := range agentsTakingNewTools(c.UDB, c.User) {
		detail := "Made by you"
		if _, seed := seedAgentByID(a.ID); seed {
			detail = "Built in"
		} else if a.OwnedBy != "" {
			detail = "A sub-agent"
		}
		rows = append(rows, map[string]any{"id": a.ID, "Who": firstNonEmpty(a.Name, a.ID), "Detail": detail})
	}
	return rows, nil
}

// newToolsAction is the row that stops it for all of them at once.
func (T *OrchestrateApp) newToolsAction(c *jsonapi.Call) (any, error) {
	n := len(agentsTakingNewTools(c.UDB, c.User))
	if n == 0 {
		return []map[string]any{}, nil
	}
	return []map[string]any{{
		"Label": "Stop it for all of them",
		"Desc":  fmt.Sprintf("Settles all %d: each keeps the custom tools it has now, and a tool you approve later reaches one only when you give it.", n),
	}}, nil
}

// newToolsStop settles one agent (?id=) or, with no id, every one listed:
// the same as turning off "New custom tools join on their own" on its
// Security page.
func (T *OrchestrateApp) newToolsStop(c *jsonapi.Call, _ struct{}) (any, error) {
	id := strings.TrimSpace(c.R.URL.Query().Get("id"))
	stopped := 0
	for _, a := range agentsTakingNewTools(c.UDB, c.User) {
		if id != "" && a.ID != id {
			continue
		}
		applyNewToolsJoin(&a, false)
		if a.Owner == "" || a.Owner == seedOwner {
			a.Owner = c.User
		}
		if _, err := saveAgent(c.UDB, a); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
		stopped++
	}
	if id != "" && stopped == 0 {
		return nil, errNotFound
	}
	Log("[orchestrate.agents] %s settled %d agent(s) against new tools", c.User, stopped)
	return map[string]any{"ok": true, "message": fmt.Sprintf("Stopped for %d %s.", stopped, map[bool]string{true: "agent", false: "agents"}[stopped == 1])}, nil
}

// withEditorChoices is the agent's JSON with lead_use and reasoning beside its
// fields, for a form that shows the one choice.
func withEditorChoices(db Database, a AgentRecord) map[string]json.RawMessage {
	raw, _ := json.Marshal(a)
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	v, _ := json.Marshal(leadUseOf(db, a))
	m["lead_use"] = v
	v, _ = json.Marshal(reasoningOf(a))
	m["reasoning"] = v
	v, _ = json.Marshal(a.ToolsSettledAt.IsZero())
	m["new_tools_join"] = v
	return m
}
