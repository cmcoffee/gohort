// A tool's Security panel: who can use it and how it runs, in one place.
//
// The answers used to be four separate things on the row: Access (which
// agents, Builder-only, bound only, never unattended), Share with users,
// Lock, and an ask-before-every-call mark that could only be set from the
// permissions screens. The Security button opens one panel with three parts,
// the same shape an API's has:
//
//   - How it runs: never run unattended, and ask me before every call. There
//     is no Lock: a change to an existing tool asks the owner every time
//     (apps/orchestrate/change_approval.go);
//   - Who can use it: All my agents, Only these agents (with the list), or
//     Apps only. Builder-only is not a choice of its own:
//     it is Only these agents with none ticked, since Builder reaches every
//     tool when the owner opens it;
//   - Other people: who it is shared with, for pool tools.

package extensions

import (
	"encoding/json"
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/gohort/tools/temptool"
)

// toolRunState is the "How it runs" pills, the same contract the access
// pills use.
func toolRunState(db Database, user, name string) map[string]any {
	row, inPool := UserToolByName(db, user, name)
	type pill struct {
		Key   string `json:"key"`
		Label string `json:"label"`
		On    bool   `json:"on"`
	}
	items := []pill{
		{Key: "never_unattended", Label: "Never run unattended", On: inPool && row.Tool.NoUnattended},
		{Key: "ask_first", Label: "Ask me before every call", On: UserToolAsksInChat(db, user, "", name)},
	}
	note := "Never run unattended: it is held for you in a schedule or a channel message, where nobody is there to ask. " +
		"Ask me before every call: every agent asks you first, in the chat or your approval queue. " +
		"Changes to it by Builder or an agent always ask you first."
	return map[string]any{"items": items, "note": note}
}

// toolRunSet is one pill's toggle {target, on}.
func toolRunSet(db Database, user, name string, raw json.RawMessage) (any, error) {
	var body struct {
		Target string `json:"target"`
		On     bool   `json:"on"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, jsonapi.BadRequest("bad body: " + err.Error())
	}
	if code, err := toolRunApply(db, user, name, strings.TrimSpace(body.Target), body.On); err != nil {
		return nil, jsonapi.Status(code, err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// toolRunApply sets one How it runs setting on one tool: ask_first (the
// fleet-wide ask-before-every-call mark) or never_unattended (on the tool's
// record, so only a tool kept for the user's agents). Shared by the tool's
// panel and its category's.
func toolRunApply(db Database, user, name, target string, on bool) (int, error) {
	switch target {
	case "ask_first":
		if !SetUserToolAsksInChat(db, user, "", name, on) {
			return http.StatusBadRequest, Error("could not mark the tool")
		}
	case "never_unattended":
		row, inPool := UserToolByName(db, user, name)
		if !inPool {
			return http.StatusBadRequest, Error("keep the tool for your agents first (Who can use it), then set this")
		}
		if row.Tool.NoUnattended == on {
			return http.StatusOK, nil
		}
		row.Tool.NoUnattended = on
		if !UpdatePersistentTempTool(db, user, row.Tool) {
			return http.StatusBadRequest, Error("update failed")
		}
	default:
		return http.StatusBadRequest, Error("unknown setting " + target)
	}
	return http.StatusOK, nil
}

// toolSharePickerJSON is the "Other people" picker as the panel mounts it,
// with __NAME__ where the tool's name goes. Built from the same ui.ACLPicker
// the row used to carry, so the picker's wire form stays core/ui's.
func toolSharePickerJSON() string {
	b, _ := json.Marshal(ui.ACLPicker(ui.ACLPickerConfig{
		OptionsSource: "api/user-candidates?groups=1&everyone=tool&name=__NAME__",
		RecordSource:  "api/tools?share=__NAME__",
		Field:         "shared_with",
		PostTo:        "api/tools?action=share&name=__NAME__",
		Method:        "POST",
		Noun:          "user",
		Intro: "People, a team you are on, or Everyone. They can take this tool into their own catalog, and it runs in THEIR session against their own credentials. " +
			"Nothing loads for their agents until they take it: a share is an offer, not a push. " +
			"Everyone waits for an administrator, and everybody else runs the version they approved until they approve your next one.",
		EmptyText:  "No other users to share with yet.",
		Invalidate: []string{"api/tools"},
	}))
	return string(b)
}

// toolScopeToggle switches one scope target for a tool: "global" (every one
// of the user's agents) or an agent id. A tool not in any scope yet (a session
// draft, an orphan whose agent was deleted) is kept or re-homed by the first
// target switched on; switching one off is then a no-op. The status code goes
// with the error.
func toolScopeToggle(prov ScopeProvider, db Database, user, name, target string, on bool) (int, error) {
	if _, found := prov.State(db, user, name); found {
		if err := prov.Set(db, user, name, target, on); err != nil {
			return http.StatusBadRequest, err
		}
		return http.StatusOK, nil
	}
	if !on {
		return http.StatusOK, nil
	}
	// Orphan first: it is already a committed tool that simply lost its
	// agent, so it re-homes rather than promotes.
	for _, o := range LoadOrphanedTempTools(db, user) {
		if o.Tool.Name != name {
			continue
		}
		if AdminRehomeOrphanTool == nil {
			return http.StatusServiceUnavailable, Error("re-homing unavailable")
		}
		if err := AdminRehomeOrphanTool(db, user, name, target); err != nil {
			return http.StatusBadRequest, err
		}
		return http.StatusOK, nil
	}
	sid, agentID := "", ""
	for _, d := range ListScopedTools(user) {
		if d.Scope == ScopeSessionTool && d.Tool.Name == name {
			sid, agentID = d.SessionID, d.AgentID
			break
		}
	}
	if sid == "" {
		return http.StatusNotFound, Error("not found")
	}
	promoteTarget := ScopeTargetGlobal
	if target != scopeAllAgents {
		promoteTarget = ScopeTargetAgent
		agentID = target // keep it on the agent whose pill was switched on
	}
	if _, err := PromoteScopedTool(user, agentID, sid, name, promoteTarget); err != nil {
		return http.StatusBadRequest, err
	}
	return http.StatusOK, nil
}

// Who can use a tool, as one choice:
//
//   - all: every one of the user's agents (the user-wide pool);
//   - agents: only the agents ticked. None ticked is the tool's Builder-only
//     flag: no agent loads it, and Builder still does when the owner opens it,
//     since Builder reaches every tool of the owner's then
//     (apps/orchestrate/builder_delegation.go). The scope under the flag is
//     kept, so the first agent ticked again is all it takes;
//   - bound ("Apps only"): only apps that attach it on purpose (a Servitor
//     system's tools, for instance), none of the user's agents; the BoundOnly
//     flag.
//
// Leaving "Only these agents" remembers who was ticked (toolWhoRemembered),
// and choosing it again puts them back.
const (
	toolWhoAll    = "all"
	toolWhoAgents = "agents"
	toolWhoBound  = "bound"
)

// toolWhoGet is "Who can use it": {mode, agents, note}; mode is "" for a
// tool not kept anywhere yet.
func toolWhoGet(db Database, user, name string) (any, error) {
	prov, ok := ScopeProviderFor("tool")
	if !ok {
		return nil, toolScopeUnavailable
	}
	return toolWhoState(prov, db, user, name), nil
}

// toolWhoSet picks one of the three with {mode}, or ticks one agent under
// "agents" with {agent, on}.
func toolWhoSet(db Database, user, name string, raw json.RawMessage) (any, error) {
	prov, ok := ScopeProviderFor("tool")
	if !ok {
		return nil, toolScopeUnavailable
	}
	var body struct {
		Mode  string `json:"mode"`
		Agent string `json:"agent"`
		On    bool   `json:"on"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, jsonapi.BadRequest("bad body: " + err.Error())
	}
	var code int
	var err error
	if a := strings.TrimSpace(body.Agent); a != "" {
		code, err = toolWhoTick(prov, db, user, name, a, body.On)
	} else {
		code, err = toolWhoPick(prov, db, user, name, strings.TrimSpace(body.Mode))
	}
	if err != nil {
		return nil, jsonapi.Status(code, err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// toolScopeUnavailable answers when no agent scope backend is registered.
var toolScopeUnavailable = jsonapi.Status(http.StatusServiceUnavailable, "tool scope unavailable")

type toolWhoAgent struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	On    bool   `json:"on"`
	Under string `json:"under,omitempty"`
}

func toolWhoState(prov ScopeProvider, db Database, user, name string) map[string]any {
	st, found := prov.State(db, user, name)
	row, kept := UserToolByName(db, user, name)
	agents := []toolWhoAgent{}
	listed := map[string]bool{}
	for _, a := range st.Agents {
		if listed[a.ID] {
			continue // one checkbox per agent
		}
		listed[a.ID] = true
		agents = append(agents, toolWhoAgent{ID: a.ID, Label: a.Name, On: a.On && !(kept && row.Tool.BuilderOnly), Under: a.ParentID})
	}
	out := map[string]any{"agents": agents}
	switch {
	case kept && row.Tool.BoundOnly:
		out["mode"] = toolWhoBound
		out["note"] = "None of your agents load it. Apps that attach it on purpose use it (a Servitor system's tools, for instance), and Builder can still test and fix it."
	case kept && row.Tool.BuilderOnly:
		out["mode"] = toolWhoAgents
		out["note"] = "No agent can use it. Builder still can when you open it yourself."
	case found && st.Global:
		out["mode"] = toolWhoAll
		out["note"] = "Every one of your agents can use it."
	case found:
		out["mode"] = toolWhoAgents
		out["note"] = "Only the agents ticked can use it."
	default:
		out["mode"] = ""
		out["note"] = "Not kept yet: choose who can use it to keep it."
		for _, o := range LoadOrphanedTempTools(db, user) {
			if o.Tool.Name == name {
				out["note"] = "Orphaned: the agent that held it was deleted. Choose who can use it to keep it, or Delete to discard."
				break
			}
		}
	}
	if len(st.Missing) > 0 {
		out["note"] = "Missing dependency: " + strings.Join(st.Missing, ", ") + ". " + out["note"].(string)
	}
	return out
}

// toolWhoFlags writes the Builder-only and bound-only flags, homing an orphan
// to the user-wide pool first so it has a record to carry them.
func toolWhoFlags(db Database, user, name string, builderOnly, boundOnly bool) (int, error) {
	row, ok := UserToolByName(db, user, name)
	if !ok && AdminRehomeOrphanTool != nil {
		for _, o := range LoadOrphanedTempTools(db, user) {
			if o.Tool.Name == name {
				if err := AdminRehomeOrphanTool(db, user, name, scopeAllAgents); err != nil {
					return http.StatusBadRequest, err
				}
				row, ok = UserToolByName(db, user, name)
				break
			}
		}
	}
	if !ok {
		return http.StatusNotFound, Error("tool not found")
	}
	if row.Tool.BuilderOnly == builderOnly && row.Tool.BoundOnly == boundOnly {
		return http.StatusOK, nil
	}
	row.Tool.BuilderOnly, row.Tool.BoundOnly = builderOnly, boundOnly
	if !UpdatePersistentTempTool(db, user, row.Tool) {
		return http.StatusBadRequest, Error("update failed")
	}
	return http.StatusOK, nil
}

// toolWhoPick moves a tool to one of the three choices.
func toolWhoPick(prov ScopeProvider, db Database, user, name, mode string) (int, error) {
	switch mode {
	case toolWhoAll:
		toolWhoRemember(prov, db, user, name)
		if code, err := toolScopeToggle(prov, db, user, name, scopeAllAgents, true); err != nil {
			return code, err
		}
		return toolWhoFlags(db, user, name, false, false)
	case toolWhoBound:
		toolWhoRemember(prov, db, user, name)
		return toolWhoFlags(db, user, name, false, true)
	case toolWhoAgents:
		if _, kept := UserToolByName(db, user, name); !kept {
			if _, found := prov.State(db, user, name); !found {
				return http.StatusOK, nil // kept by the first agent ticked
			}
		}
		// The agents ticked last time, if any are still there.
		if ids := toolWhoRemembered(db, user, name); len(ids) > 0 {
			if code, err := toolWhoOnly(prov, db, user, name, ids); err != nil || code != http.StatusNoContent {
				return code, err
			}
			return http.StatusOK, nil
		}
		// Nobody ticked yet: no agent loads it until one is.
		return toolWhoFlags(db, user, name, true, false)
	}
	return http.StatusBadRequest, Error("unknown choice " + mode)
}

// toolWhoTick ticks or unticks one agent under "Only these agents".
func toolWhoTick(prov ScopeProvider, db Database, user, name, agent string, on bool) (int, error) {
	row, kept := UserToolByName(db, user, name)
	st, found := prov.State(db, user, name)
	if !found {
		return toolScopeToggle(prov, db, user, name, agent, on)
	}
	if on {
		if kept && (row.Tool.BuilderOnly || row.Tool.BoundOnly) {
			// Leaving "nobody" (or bound-only): the agent ticked is the only
			// one, whatever scope sat under the flag.
			if code, err := toolWhoOnly(prov, db, user, name, []string{agent}); err != nil {
				return code, err
			}
			return http.StatusOK, nil
		}
		return toolScopeToggle(prov, db, user, name, agent, true)
	}
	// Unticking the last agent leaves nobody: that is Builder-only, with the
	// last agent's scope kept under it rather than taken away.
	others := 0
	for _, a := range st.Agents {
		if a.On && a.ID != agent {
			others++
		}
	}
	if others == 0 && !st.Global {
		return toolWhoFlags(db, user, name, true, false)
	}
	return toolScopeToggle(prov, db, user, name, agent, false)
}

// toolWhoOnly makes exactly these agents the ones that use the tool (any that
// no longer exist are skipped) and clears both flags. Returns
// http.StatusNoContent when it applied a selection, http.StatusOK with nothing
// applied when none of the agents exist any more.
func toolWhoOnly(prov ScopeProvider, db Database, user, name string, ids []string) (int, error) {
	st, _ := prov.State(db, user, name)
	exists := map[string]bool{}
	for _, a := range st.Agents {
		exists[a.ID] = true
	}
	want := map[string]bool{}
	for _, id := range ids {
		if exists[id] {
			want[id] = true
		}
	}
	if len(want) == 0 {
		return toolWhoFlags(db, user, name, true, false)
	}
	if st.Global {
		if code, err := toolScopeToggle(prov, db, user, name, scopeAllAgents, false); err != nil {
			return code, err
		}
	}
	for id := range want {
		if code, err := toolScopeToggle(prov, db, user, name, id, true); err != nil {
			return code, err
		}
	}
	st, _ = prov.State(db, user, name)
	off := map[string]bool{}
	for _, a := range st.Agents {
		// Once per agent: an agent the list names twice (a sub-agent under
		// its parent and again on its own) is turned off once.
		if a.On && !want[a.ID] && !off[a.ID] {
			off[a.ID] = true
			if code, err := toolScopeToggle(prov, db, user, name, a.ID, false); err != nil {
				return code, err
			}
		}
	}
	if code, err := toolWhoFlags(db, user, name, false, false); err != nil {
		return code, err
	}
	return http.StatusNoContent, nil
}

// toolWhoMemory is where a tool's last "Only these agents" selection is kept
// while another choice is in force. A side table rather than a field on the
// tool: writing the tool record re-versions a shared tool.
const toolWhoMemory = "tool_who_agents"

func toolWhoMemoryKey(user, name string) string { return user + "\x00" + name }

// toolWhoRemember keeps the agents ticked now, when "Only these agents" is
// what is in force and somebody is ticked.
func toolWhoRemember(prov ScopeProvider, db Database, user, name string) {
	if db == nil {
		return
	}
	st, found := prov.State(db, user, name)
	if !found || st.Global {
		return
	}
	if row, kept := UserToolByName(db, user, name); kept && (row.Tool.BuilderOnly || row.Tool.BoundOnly) {
		return
	}
	var ids []string
	for _, a := range st.Agents {
		if a.On {
			ids = append(ids, a.ID)
		}
	}
	if len(ids) > 0 {
		db.Set(toolWhoMemory, toolWhoMemoryKey(user, name), ids)
	}
}

// toolWhoRemembered is the last "Only these agents" selection, if any.
func toolWhoRemembered(db Database, user, name string) []string {
	var ids []string
	if db != nil {
		db.Get(toolWhoMemory, toolWhoMemoryKey(user, name), &ids)
	}
	return ids
}

// toolStepsState serves "Replies may ask for": a toolbox action's declared
// next steps (TempToolAction.FollowUps), the service's own protocol that a
// reply to that action asks the agent for, such as a post the service answers
// with a verification challenge to send back. The injection check reads such
// a reply as that step, not an attack. GET the actions and the declared
// steps; POST {action, follow, on} to declare or drop one, with action "*"
// for the reply to every action (TempTool.FollowUpsFromAny).
//
// The owner's say, as data on the tool: not free text for the check to
// weigh, which an attacker's post could argue past, but a pair of this tool's
// own actions, which it cannot reach.
func toolStepsState(db Database, user, name string) (any, error) {
	tool, _, found := ownedToolbox(db, user, name)
	if !found {
		return nil, toolNotYourToolbox
	}
	type step struct {
		Action string `json:"action"`
		Follow string `json:"follow"`
	}
	actions := []string{}
	steps := []step{}
	for _, f := range tool.FollowUpsFromAny {
		steps = append(steps, step{"*", f})
	}
	for _, a := range tool.Actions {
		actions = append(actions, a.Name)
		for _, f := range a.FollowUps {
			steps = append(steps, step{a.Name, f})
		}
	}
	return map[string]any{"actions": actions, "steps": steps,
		"note": "A step the service asks for in its own reply, such as a post it answers with a verification challenge to send back. " +
			"When a reply to the first action asks for the second, the injection check treats it as the service's next step rather than an attack. " +
			"Pick the step, then which actions' replies may ask for it. Only those replies count, and only this tool's own actions can be asked for, so text in anything else the agent reads never does. " +
			"Every action includes what it reads, a feed or a search, where other accounts write: that is safe because only the step you picked is allowed, never anything else."}, nil
}

// toolStepsSet declares or drops one step, {action, follow, on}.
func toolStepsSet(db Database, user, name string, raw json.RawMessage) (any, error) {
	tool, save, found := ownedToolbox(db, user, name)
	if !found {
		return nil, toolNotYourToolbox
	}
	var body struct {
		Action string `json:"action"`
		Follow string `json:"follow"`
		On     bool   `json:"on"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, jsonapi.BadRequest("bad body: " + err.Error())
	}
	updated, err := setFollowUp(tool, strings.TrimSpace(body.Action), strings.TrimSpace(body.Follow), body.On)
	if err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	if err := save(updated); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// toolNotYourToolbox answers a steps request for anything but one of the
// caller's own toolboxes.
var toolNotYourToolbox = jsonapi.NotFound("not one of your toolboxes")

// setFollowUp declares (on) or drops a follow-up of one action of tool,
// held to another action of the same toolbox. action "*" is the reply to
// every action (TempTool.FollowUpsFromAny).
func setFollowUp(tool TempTool, action, follow string, on bool) (TempTool, error) {
	has := map[string]bool{}
	for _, a := range tool.Actions {
		has[a.Name] = true
	}
	if action == "*" {
		if !has[follow] {
			return tool, Error("no action " + follow + " on this tool")
		}
		tool.FollowUpsFromAny = toggled(tool.FollowUpsFromAny, follow, on)
		return tool, nil
	}
	switch {
	case !has[action]:
		return tool, Error("no action " + action + " on this tool")
	case !has[follow]:
		return tool, Error("no action " + follow + " on this tool")
	case action == follow:
		return tool, Error("an action is not its own next step")
	}
	tool.Actions = append([]TempToolAction(nil), tool.Actions...)
	for i, a := range tool.Actions {
		if a.Name != action {
			continue
		}
		tool.Actions[i].FollowUps = toggled(a.FollowUps, follow, on)
	}
	return tool, nil
}

// toggled is list with name in it (on) or out of it, nil when empty.
func toggled(list []string, name string, on bool) []string {
	var kept []string
	for _, f := range list {
		if f != name {
			kept = append(kept, f)
		}
	}
	if on {
		kept = append(kept, name)
	}
	return kept
}

// ownedToolbox finds one of the user's toolboxes, in their pool or kept on
// their agents, and how to save it back: the pool record, or every agent's
// copy, as the page's other per-tool edits do.
func ownedToolbox(db Database, user, name string) (TempTool, func(TempTool) error, bool) {
	if row, inPool := UserToolByName(db, user, name); inPool && row.Tool.Mode == TempToolModeToolbox {
		return row.Tool, func(t TempTool) error {
			if !UpdatePersistentTempTool(db, user, t) {
				return Error("update failed")
			}
			return nil
		}, true
	}
	var agents []string
	var tool TempTool
	for _, st := range ListScopedTools(user) {
		if st.Shadowed || st.Scope != ScopeAgentTool || st.Tool.Name != name || st.Tool.Mode != TempToolModeToolbox {
			continue
		}
		if len(agents) == 0 {
			tool = st.Tool
		}
		agents = append(agents, st.AgentID)
	}
	if len(agents) == 0 {
		return TempTool{}, nil, false
	}
	return tool, func(t TempTool) error {
		for _, id := range agents {
			if err := AttachToolToAgent(AuthDB(), user, id, t); err != nil {
				return err
			}
		}
		return nil
	}, true
}

// toolChecksState serves "Before you approve": for each action of a toolbox
// that changes something and takes a list of items, the owner's approval
// checklist (TempToolAction.CheckWith / CheckItems): which of the toolbox's
// reads shows what a call acts on, and which of the action's list parameters
// names the items. The approval card then lists them to untick
// (docs/design/approval-gate.md). Offered only while the tool asks before
// every call (owner decision, 2026-12-17), or when one is already set, so it
// can be taken away.
func toolChecksState(db Database, user, name string) (any, error) {
	tool, _, found := ownedToolbox(db, user, name)
	if !found {
		return nil, toolNotYourToolbox
	}
	type row struct {
		Action string   `json:"action"`
		With   string   `json:"with"`
		Items  string   `json:"items"`
		Lists  []string `json:"lists"`
	}
	reads := []string{}
	for _, a := range tool.Actions {
		if !temptool.ActionWrites(a) && !a.Disabled {
			reads = append(reads, a.Name)
		}
	}
	rows := []row{}
	set := false
	for _, a := range tool.Actions {
		lists := temptool.ChecklistParams(tool, a.Name)
		if !temptool.ActionWrites(a) || len(lists) == 0 {
			continue
		}
		rows = append(rows, row{a.Name, a.CheckWith, a.CheckItems, lists})
		set = set || a.CheckWith != ""
	}
	asks := tool.ConfirmInChat || UserToolAsksInChat(db, user, "", name)
	note := "Before you approve a call, the card lists what it acts on, read with the action you choose, so you see the items rather than their ids and can untick any to leave alone. The call then runs once on what stays ticked."
	switch {
	case len(rows) == 0:
		note = "None of this tool's actions that change something takes a list of items, so there is nothing to list before asking."
	case len(reads) == 0:
		note = "This tool has no action that only reads, so there is nothing to show what a call acts on."
	case !asks && !set:
		note = "Turn on Ask me before every call above to list what a call acts on before you approve it."
	}
	return map[string]any{"show": (asks || set) && len(rows) > 0 && len(reads) > 0, "asks": asks,
		"actions": rows, "reads": reads, "note": note}, nil
}

// toolChecksSet sets one action's checklist, {action, with, items}; both
// blank turns it off. Held to the tool (temptool.ValidateChecklist): the
// action changes something, the read only reads, the items are one of the
// action's lists.
func toolChecksSet(db Database, user, name string, raw json.RawMessage) (any, error) {
	tool, save, found := ownedToolbox(db, user, name)
	if !found {
		return nil, toolNotYourToolbox
	}
	var body struct {
		Action string `json:"action"`
		With   string `json:"with"`
		Items  string `json:"items"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, jsonapi.BadRequest("bad body: " + err.Error())
	}
	action, with, items := strings.TrimSpace(body.Action), strings.TrimSpace(body.With), strings.TrimSpace(body.Items)
	if err := temptool.ValidateChecklist(tool, action, with, items); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	tool.Actions = append([]TempToolAction(nil), tool.Actions...)
	for i := range tool.Actions {
		if tool.Actions[i].Name == action {
			tool.Actions[i].CheckWith, tool.Actions[i].CheckItems = with, items
		}
	}
	if err := save(tool); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}
