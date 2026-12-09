// Giving a store to an agent, from the store's own row.
//
// An agent reaches a store by having it among its Sources, and this panel
// edits that same list, the way Servitor's machine page connects an agent to a
// machine. Nothing is stored here: the agent's page shows the store and can
// remove it, and this panel reads the agents back from them.
//
// The agents listed and offered are the admin's own. An agent works as its
// owner, so it reaches a store only when its owner does: giving one a store
// its owner is not on would add a Source that gives it nothing. "May make
// changes" is the Source's own switch (Writes): with it, and the owner's Full
// Access, the agent also gets the store's commands that have Agents on, and
// Pull. Giving a store approves no command.
package filestore

import (
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appagents"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// storeSourceKind is the kind a store goes by in an agent's Sources
// (storeSource.Kind).
const storeSourceKind = "files"

// agentGive is the "Give to an agent" form.
type agentGive struct {
	AgentID string `json:"agent_id"`
	Writes  bool   `json:"writes"`
}

// agentMay says what an agent may do with the store through its Source, for
// the panel.
func agentMay(writes bool) string {
	if writes {
		return "list, search and read; run the commands with Agents on, and pull, while you have Full Access"
	}
	return "list, search and read"
}

// handleStoreAgents is the store panel's "Agents that use it".
//
//	GET    /filestore/api/agents?slug=<store>                 your agents that have it
//	POST   /filestore/api/agents?slug=<store>                 give it to one {agent_id, writes}
//	DELETE /filestore/api/agents?slug=<store>&agent=<id>      take it back
func (T *FileStoreApp) handleStoreAgents(c *jsonapi.Call) (any, error) {
	st, err := T.adminStore(c)
	if err != nil {
		return nil, err
	}
	rows := []map[string]any{}
	for _, a := range agentsWithStore(c.User, st.Slug) {
		rows = append(rows, map[string]any{"agent": a.ID, "name": a.Name, "may": agentMay(a.Writes)})
	}
	return rows, nil
}

// handleStoreAgentGive adds the store to one of the admin's agents' Sources,
// or changes whether it may make changes through it.
func (T *FileStoreApp) handleStoreAgentGive(c *jsonapi.Call, g agentGive) (any, error) {
	st, err := T.adminStore(c)
	if err != nil {
		return nil, err
	}
	if SetAgentSource == nil {
		return nil, jsonapi.Status(http.StatusServiceUnavailable, "agents are not running on this server")
	}
	if g.AgentID = strings.TrimSpace(g.AgentID); g.AgentID == "" {
		return nil, jsonapi.BadRequest("pick an agent")
	}
	// The agent works as you, so it reaches only what you do.
	if !st.AllowsUser(c.User) {
		return nil, jsonapi.BadRequest("you are not on this store, so an agent of yours would get nothing from it: add yourself under Who may reach it first")
	}
	if g.Writes && !st.FullAccessFor(c.User) {
		return nil, jsonapi.BadRequest("running its commands and pulling need your Full Access on this store: raise yourself under Who may reach it, or give it without that")
	}
	sel := ReferenceSelection{Kind: storeSourceKind, ItemID: st.Slug, Writes: g.Writes}
	// SetAgentSource adds or removes; it does not change the switch on a
	// Source the agent has. A change of switch is taken off and put back.
	for _, a := range agentsWithStore(c.User, st.Slug) {
		if a.ID != g.AgentID {
			continue
		}
		if a.Writes == g.Writes {
			return map[string]any{"ok": true}, nil
		}
		if err := SetAgentSource(c.User, g.AgentID, sel, false); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	}
	if err := SetAgentSource(c.User, g.AgentID, sel, true); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	Log("[filestore] %s gave store %s to agent %q: %s", c.User, st.Name, g.AgentID, agentMay(g.Writes))
	return map[string]any{"ok": true}, nil
}

// handleStoreAgentTake takes the store off an agent's Sources.
func (T *FileStoreApp) handleStoreAgentTake(c *jsonapi.Call, _ struct{}) (any, error) {
	st, err := T.adminStore(c)
	if err != nil {
		return nil, err
	}
	if SetAgentSource == nil {
		return nil, jsonapi.Status(http.StatusServiceUnavailable, "agents are not running on this server")
	}
	agent := strings.TrimSpace(c.R.URL.Query().Get("agent"))
	if agent == "" {
		return nil, jsonapi.BadRequest("agent is required")
	}
	if err := SetAgentSource(c.User, agent, ReferenceSelection{Kind: storeSourceKind, ItemID: st.Slug}, false); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	Log("[filestore] %s took store %s from agent %q", c.User, st.Name, agent)
	return map[string]any{"ok": true}, nil
}

// agentsWithStore is the owner's agents that have the store among their
// Sources, or none without the agent runtime.
func agentsWithStore(owner, slug string) []appagents.WithSource {
	if appagents.AgentsWithSource == nil {
		return nil
	}
	return appagents.AgentsWithSource(owner, storeSourceKind, slug)
}
