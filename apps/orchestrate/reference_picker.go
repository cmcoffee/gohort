// The Sources picker: attach cross-app REFERENCE SOURCES to an agent
// (core.ReferenceSource) from the chat toolbar.
//
//	GET  /api/reference-sources?agent=<id> → {items: [...], attached: [id]}
//	POST /api/reference-sources?agent=<id>   {references: [id]}
//
// Until this existed the field was reachable only through the agent CRUD
// tool — you asked Builder to attach a source, or you did not attach one.
// That is a poor door for the field MOST likely to be wrong, because an
// attachment is the difference between an agent that can read your logs
// and one that cannot, and the failure is silent: the tools simply are
// not there and the agent says it does not know what you are talking
// about.
//
// It speaks the generic chip_picker (attach) contract in the
// dedicated-endpoint mode — attached_field + save_key — rather than
// pointing at the agent record. The record stores {kind,item_id}
// objects and a chip picker submits a flat list of scalars, so a
// record-mode picker would have to teach the shared component this
// domain's shape. Guides made the same call for the same reason; the
// composite handle is core's (ReferenceSelection.Ref / ParseReferenceRef)
// so the two cannot drift apart.
//
// The one thing this shows that guides' equivalent does not: the TOOL
// NAMES each attachment mints. An attached system is not an abstraction
// the agent absorbs — it is search_<name>_knowledge and
// investigate_<name> appearing in its catalog, and "I attached it but
// the agent has no idea what I mean" is what happens when nobody can see
// that list.

package orchestrate

import (
	"fmt"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appagents"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// referenceSourcesGet drives the Sources modal.
func (T *OrchestrateApp) referenceSourcesGet(c *jsonapi.Call) (any, error) {
	user, udb := c.User, c.UDB
	rec, err := referenceAgentAt(c)
	if err != nil {
		return nil, err
	}
	items := []map[string]any{}
	for _, grp := range ReferenceGroups(user) {
		for _, it := range grp.Items {
			tools := pickerTools(user, grp.Kind, it.ID)
			row := map[string]any{
				"id":    ReferenceSelection{Kind: grp.Kind, ItemID: it.ID}.Ref(),
				"name":  it.Name,
				"desc":  refPickerDesc(it, tools),
				"group": grp.Label,
				// Offers the "Can make changes" switch on its pill: only
				// a source with tools that write has anything to switch.
				"can_write": len(sourceWriteTools(tools)) > 0,
			}
			items = append(items, row)
		}
	}
	// Its own sub-agents, which the shared list leaves out: they are hidden
	// from the fleet, and the list is the same for every agent. Attached
	// here, the parent reads what its sub-agent recorded (search_<sub>_memory,
	// agent_catalog.go) before running it, which is how a Librarian sub-agent
	// is asked first. Only this agent's own: another agent's sub-agent is
	// private to its parent.
	listed := map[string]bool{}
	for _, row := range items {
		listed[row["id"].(string)] = true
	}
	for _, sub := range listAgents(udb, user) {
		if sub.OwnedBy != rec.ID {
			continue
		}
		ref := ReferenceSelection{Kind: AgentReferenceKind, ItemID: sub.ID}.Ref()
		if listed[ref] {
			continue
		}
		it := ReferenceItem{ID: sub.ID, Name: sub.Name, Desc: strings.TrimSpace("This agent's sub-agent. " + sub.Description)}
		items = append(items, map[string]any{
			"id": ref, "name": sub.Name, "group": agentReferenceSource{}.Label(),
			"desc": refPickerDesc(it, ReferenceItemTools(user, AgentReferenceKind, sub.ID)),
		})
	}
	attached, writes := []string{}, []string{}
	for _, s := range rec.AttachedSources {
		attached = append(attached, s.Ref())
		if s.Writes {
			writes = append(writes, s.Ref())
		}
	}
	return map[string]any{"items": items, "attached": attached, "writes": writes}, nil
}

// referenceSourcesSave sets the sources attached to the agent, and which of
// them may make changes.
func (T *OrchestrateApp) referenceSourcesSave(c *jsonapi.Call, body struct {
	References []string `json:"references"`
	// Writes is the attached sources whose "Can make changes" is on.
	Writes []string `json:"writes"`
}) (any, error) {
	user, udb := c.User, c.UDB
	rec, err := referenceAgentAt(c)
	if err != nil {
		return nil, err
	}
	writes := map[string]bool{}
	for _, ref := range body.Writes {
		if s, ok := ParseReferenceRef(ref); ok {
			writes[s.Ref()] = true
		}
	}
	sel := make(ReferenceSelections, 0, len(body.References))
	for _, ref := range body.References {
		if s, ok := ParseReferenceRef(ref); ok {
			s.Writes = writes[s.Ref()]
			sel = append(sel, s)
		}
	}
	// A selection is NOT validated against the live catalog. A source
	// can be temporarily absent (an app not yet registered this boot, a
	// disconnected MCP server) and dropping the attachment because the
	// producer is down would quietly rewrite the agent — the
	// broken-dependency posture is to keep the link and let the tools
	// be missing until it comes back.
	rec.AttachedSources = sel
	if _, err := saveAgent(udb, rec); err != nil {
		// saveAgent enforces the record's own invariants, so a save
		// CAN be refused here for a reason that has nothing to do with
		// sources. Reporting ok on a refused write is the failure that
		// looks exactly like a picker that does not persist.
		return nil, jsonapi.BadRequest(err.Error())
	}
	Log("[orchestrate.sources] user=%q agent=%q now attached to %d source(s)", user, rec.ID, len(sel))
	return map[string]bool{"ok": true}, nil
}

// referenceAgentAt is the agent the Sources modal is open on (?agent=).
func referenceAgentAt(c *jsonapi.Call) (AgentRecord, error) {
	agentID := strings.TrimSpace(c.R.URL.Query().Get("agent"))
	if agentID == "" {
		return AgentRecord{}, jsonapi.BadRequest("agent required")
	}
	rec, found := loadAgent(c.UDB, agentID)
	if !found {
		return AgentRecord{}, errNotFound
	}
	return rec, nil
}

// refPickerDesc is the item's own description plus what attaching it
// actually DOES: the tools it mints on the agent.
//
// Named tools are the whole mechanism (see ReferenceToolProvider), and
// they are invisible everywhere else in the UI. Somebody who attaches a
// file store and then asks the agent to "check the logs in the log
// folder" has no way to learn the tool is called search_prod_logs unless
// this line says so.
//
// A tool that makes changes is listed apart, as what "Can make changes"
// adds, so the line does not promise it to an attachment left read-only.
func refPickerDesc(it ReferenceItem, tools []AgentToolDef) string {
	desc := strings.TrimSpace(it.Desc)
	if len(tools) == 0 {
		return desc
	}
	var reads, writes []string
	for _, t := range tools {
		if toolWrites(t) {
			writes = append(writes, t.Tool.Name)
		} else {
			reads = append(reads, t.Tool.Name)
		}
	}
	line := "Adds: " + strings.Join(reads, ", ")
	if len(writes) > 0 {
		line += "; with Can make changes, also " + strings.Join(writes, ", ")
	}
	if desc == "" {
		return line
	}
	return desc + " - " + line
}

// pickerTools is what one attachable item would give an agent, for showing:
// its tools, plus the ones that make changes it builds only inside a turn (a
// file store's commands and pull), as definitions with no handler. Without
// those the Sources picker never offered "Can make changes" for a file store,
// so its commands could reach no agent. For pickers and lists of names only:
// a catalog takes its tools from ReferenceItemToolsWithSession.
func pickerTools(user, kind, itemID string) []AgentToolDef {
	tools := ReferenceItemTools(user, kind, itemID)
	have := make(map[string]bool, len(tools))
	for _, t := range tools {
		have[t.Tool.Name] = true
	}
	for _, t := range ReferenceItemTurnWriteTools(user, kind, itemID) {
		if !have[t.Name] {
			tools = append(tools, AgentToolDef{Tool: t})
		}
	}
	return tools
}

// toolWrites reports whether a tool declares that it makes changes.
func toolWrites(td AgentToolDef) bool {
	for _, c := range td.Tool.Caps {
		if c == CapWrite {
			return true
		}
	}
	return false
}

// sourceWriteTools is the tools among an attachment's that make changes.
func sourceWriteTools(tools []AgentToolDef) []AgentToolDef {
	var out []AgentToolDef
	for _, t := range tools {
		if toolWrites(t) {
			out = append(out, t)
		}
	}
	return out
}

// sourceToolsFor is the tools an attachment gives its agent: all of them when
// "Can make changes" is on, otherwise only those that do not write.
func sourceToolsFor(ref ReferenceSelection, tools []AgentToolDef) []AgentToolDef {
	if ref.Writes {
		return tools
	}
	out := tools[:0:0]
	for _, t := range tools {
		if !toolWrites(t) {
			out = append(out, t)
		}
	}
	return out
}

// derivedSourceRefusal is why an agent should not hold sels together, or "":
// it writes to one of them (Can make changes) and another is derived from it
// (ReferenceItem.DerivedFrom, a guide distilled from the guide it writes,
// directly or down a chain). It would read its own work back and could
// report it back in. Builder is refused it; the person's Sources picker
// shows the relationship and leaves it to them.
func derivedSourceRefusal(user string, sels []ReferenceSelection) string {
	writes := map[string]bool{}
	for _, s := range sels {
		if s.Writes {
			writes[s.Ref()] = true
		}
	}
	if len(writes) == 0 || len(sels) < 2 {
		return ""
	}
	from := map[string][]string{}
	name := map[string]string{}
	for _, g := range ReferenceGroups(user) {
		for _, it := range g.Items {
			ref := ReferenceSelection{Kind: g.Kind, ItemID: it.ID}.Ref()
			from[ref] = it.DerivedFrom
			name[ref] = it.Name
		}
	}
	// root: for each item derived from a written one, directly or down a
	// chain, the written one it comes from. A written item can be derived
	// too (an agent writing a guide and its distillation both).
	root := map[string]string{}
	for changed := true; changed; {
		changed = false
		for ref, srcs := range from {
			if _, done := root[ref]; done {
				continue
			}
			for _, s := range srcs {
				r, ok := root[s]
				if writes[s] {
					r, ok = s, true
				}
				if ok && r != ref {
					root[ref] = r
					changed = true
					break
				}
			}
		}
	}
	for _, s := range sels {
		ref := s.Ref()
		if r, ok := root[ref]; ok {
			return fmt.Sprintf("%q is distilled from %q, which this agent makes changes to: it would read its own work back and could report it in again. "+
				"Attach one of them, not both (the person can still do it themselves in the agent's Sources)", firstNonEmptyStr(name[ref], ref), firstNonEmptyStr(name[r], r))
		}
	}
	return ""
}

// keepSourceWrites carries each source's "Can make changes" over from old to
// sel, for a save that names its sources without it (Builder's
// attached_sources is a list of "kind:item" strings). A source new to sel
// starts off: the switch is the person's, in the Sources picker.
func keepSourceWrites(sel, old []ReferenceSelection) []ReferenceSelection {
	had := map[string]bool{}
	for _, s := range old {
		if s.Writes {
			had[s.Ref()] = true
		}
	}
	for i := range sel {
		sel[i].Writes = had[sel[i].Ref()]
	}
	return sel
}

// agentSourcesFor is core.AgentSourcesFor: the Sources an agent has chosen,
// read from its owner's store.
func agentSourcesFor(owner, agentID string) []ReferenceSelection {
	db := agentStore(owner)
	if db == nil {
		return nil
	}
	a, ok := loadAgent(db, agentID)
	if !ok || (a.Owner != "" && a.Owner != owner) {
		return nil
	}
	return a.AttachedSources
}

// agentsWithSource is appagents.AgentsWithSource: the owner's own agents that
// have the source among their Sources, by name.
func agentsWithSource(owner, kind, itemID string) []appagents.WithSource {
	db := agentStore(owner)
	if db == nil {
		return nil
	}
	var out []appagents.WithSource
	for _, a := range listAgents(db, owner) {
		if a.Owner != "" && a.Owner != owner {
			continue
		}
		for _, s := range a.AttachedSources {
			if s.Kind == kind && s.ItemID == itemID {
				name := strings.TrimSpace(a.Name)
				if name == "" {
					name = a.ID
				}
				out = append(out, appagents.WithSource{ID: a.ID, Name: name, Writes: s.Writes})
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

// setAgentSource is core.SetAgentSource: adds or removes one Source on an
// agent the owner owns, saved like any other edit to it.
func setAgentSource(owner, agentID string, sel ReferenceSelection, on bool) error {
	db := agentStore(owner)
	if db == nil {
		return fmt.Errorf("no agent store")
	}
	a, ok := loadAgent(db, agentID)
	if !ok || (a.Owner != "" && a.Owner != owner) {
		return fmt.Errorf("no agent %q of yours", agentID)
	}
	has := false
	kept := a.AttachedSources[:0:0]
	for _, s := range a.AttachedSources {
		if s.Kind == sel.Kind && s.ItemID == sel.ItemID {
			has = true
			if !on {
				continue
			}
		}
		kept = append(kept, s)
	}
	if on == has {
		return nil
	}
	if on {
		kept = append(kept, sel)
	}
	a.AttachedSources = kept
	_, err := saveAgentAs(db, a, map[bool]string{true: "added source " + sel.Ref(), false: "removed source " + sel.Ref()}[on])
	return err
}

// createUserAgent is appagents.CreateUserAgent: a new agent of the owner's,
// under a name none of their agents answers to, since a name two agents share
// resolves to neither.
func createUserAgent(owner string, ua appagents.UserAgent) (string, string, error) {
	db := agentStore(owner)
	if db == nil {
		return "", "", fmt.Errorf("no agent store")
	}
	base := strings.TrimSpace(ua.Name)
	if base == "" {
		return "", "", fmt.Errorf("an agent needs a name")
	}
	taken := map[string]bool{}
	for _, a := range listAgents(db, owner) {
		taken[strings.ToLower(strings.TrimSpace(a.Name))] = true
	}
	name := base
	for n := 2; taken[strings.ToLower(name)]; n++ {
		name = fmt.Sprintf("%s %d", base, n)
	}
	rec := AgentRecord{
		Owner: owner, Name: name,
		Description:        strings.TrimSpace(ua.Description),
		OrchestratorPrompt: ua.Prompt,
		MemoryMode:         strings.TrimSpace(ua.MemoryMode),
	}
	rec.Cortex = newAgentReadsCortex(rec)
	saved, err := saveAgentAs(db, rec, "created")
	if err != nil {
		return "", "", err
	}
	return saved.ID, saved.Name, nil
}
