// Package appagents is the cross-app registry for "App Agents": any app can
// declare agents it owns (an investigator, a synthesizer, a domain persona) by
// calling RegisterAppAgent in its init(); orchestrate folds them into its agent
// resolution so they load, list, and accept a per-user customization shadow
// exactly like its own in-code seeds. The agent definition stays CODE/APP-
// DECLARED and read-mostly (a third tier between per-user agents and
// orchestrate's own seeds) — the deployment owns operational state (a user's
// Rules, approved tools) via the shadow overlay, but the prompt/structure is
// the app's.
//
// This is a pure leaf package: it depends on nothing in core (only the
// stdlib), so the owning app layer (orchestrate) maps AppAgentSpec → its own
// AgentRecord at resolution time. Keep this struct domain-agnostic.
//
// Extracted from core/ (was core.app_agents) as the first leaf seam off the
// core package — see the core dependency-graph map.
package appagents

import (
	"strings"
	"sync"
)

// AppAgentSpec is one app-owned agent definition. ID must be stable and
// globally unique (convention: "app-<owningapp>-<role>"). Prompt becomes the
// agent's orchestrator/system prompt. Hidden keeps a secret-sauce role out of
// public-facing pickers (it still resolves for dispatch).
type AppAgentSpec struct {
	ID           string   `json:"id"`
	OwningApp    string   `json:"owning_app"` // DISPLAY label for the App Agents grouping — the app's own optgroup in the picker (e.g. "My Apps"). Falls back to "App Agents" when empty.
	Name         string   `json:"name"`
	Description  string   `json:"description,omitempty"`
	Prompt       string   `json:"prompt"`
	AllowedTools []string `json:"allowed_tools,omitempty"`
	Hidden       bool     `json:"hidden,omitempty"`
	Cortex       bool     `json:"cortex,omitempty"`
	// MemoryMode shapes the Explicit Memory layer: "agent" (narrow — generalized
	// lessons only, specifics go to Reference Memory) or "chatbot" (broad — adds
	// user personalization). Empty defaults to "agent". A task-focused app agent
	// (an investigator, a probe) should set "agent"; a conversational one "chatbot".
	MemoryMode string `json:"memory_mode,omitempty"`
	// DisableExplicit turns the Explicit Memory layer OFF entirely (no store_fact,
	// no always-in-prompt facts block, and the UI hides the "Saved facts" section).
	// Set it for an app agent that records only into other layers (servitor writes
	// facts to the graph and prose to Reference Memory, never Explicit Memory).
	DisableExplicit bool `json:"disable_explicit,omitempty"`
	// MemoryPerDocument keeps the agent's Reference Memory with the document
	// each conversation is about, for an agent working across many documents
	// (orchestrate AgentRecord.MemoryPerDocument).
	MemoryPerDocument bool `json:"memory_per_document,omitempty"`
	// ForcePrivate declares that this agent handles material which must not
	// reach a third-party model — SSH credentials, log contents, system facts.
	// It locks the agent out of the lead tier the same way RouteStage.Private
	// locks a pipeline stage out of it, and lifts under the same condition: an
	// operator declaring that every configured model is private (see
	// core.AllLLMsPrivate).
	//
	// DECLARED, not defaulted. Servitor's investigator stayed off the lead tier
	// for a while only because LeadModel happens to be false in a zero
	// AgentRecord — a property nothing enforced and one edit would have undone.
	// An agent that must not escalate has to SAY so.
	ForcePrivate bool `json:"force_private,omitempty"`
	// DispatchMode is how far this agent may dispatch: which OTHER agents,
	// pipelines and machines its `agents` tool can reach.
	//
	// BLANK MEANS NONE, and that inversion is deliberate. Everywhere else a
	// blank dispatch mode resolves to "all" — every non-hidden agent in the
	// user's fleet — which is the right default for an agent someone built and
	// put in their fleet on purpose. It is the wrong one here. An app agent is
	// hidden, bound to its app's surface, and reached through that app rather
	// than chosen from a picker; and the `agents` tool is a FRAMEWORK tool
	// appended to every turn regardless of AllowedTools, so leaving it off a
	// spec's allowlist withholds nothing. Left to the ordinary default, every
	// app agent ever registered could dispatch to the user's whole fleet
	// without its author choosing that or being able to see it. Guides' Guide
	// Author was doing exactly that, to agents its guide had never attached.
	//
	// So reaching the fleet is opt-IN here: set DispatchAll to say an app agent
	// really is meant to delegate. DispatchOnly / DispatchExcept are accepted
	// but need a target list, which a static spec cannot name (agent ids are
	// per-user and made at runtime) — an app that wants a scoped list sets the
	// mode and the targets on its per-turn record copy instead, the way guides
	// binds dispatch to the open guide's attached agent Sources.
	DispatchMode string `json:"dispatch_mode,omitempty"`
	// ExactTools offers this agent's turns exactly its AllowedTools, the
	// tools its host app hands it for the turn, and ask_user / ask_user_form:
	// none of the tools the framework otherwise adds to every turn (memory,
	// find_tools, the workspace, scheduling, the custom-tool index, and the
	// rest). For an app agent with one narrow job, where every extra tool is
	// a way off it. Read from the spec on every turn, so a per-user copy of
	// the agent cannot lose it.
	ExactTools bool `json:"exact_tools,omitempty"`
	// RunPage is where the owner goes to one of this agent's runs: the
	// app's own page for that conversation, which rejoins the run in
	// flight. agentID is the run's (an app that scopes its agent per item
	// runs it as "<ID>:<item>"), sessionID its conversation. Nil, or "",
	// the run goes where any agent's does: a conversation on the agents
	// page, which shows only agents its picker offers. Never saved.
	RunPage func(agentID, sessionID string) string `json:"-"`
}

// RunPageFor is where the owner goes to a run of agentID in sessionID, as
// its app agent's RunPage says, or "" when none does.
// agentID may be an app's scoped id, "<ID>:<item>".
func RunPageFor(agentID, sessionID string) string {
	mu.RLock()
	s, ok := specs[agentID]
	if !ok {
		if i := strings.IndexByte(agentID, ':'); i > 0 {
			s, ok = specs[agentID[:i]]
		}
	}
	mu.RUnlock()
	if !ok || s.RunPage == nil {
		return ""
	}
	return s.RunPage(agentID, sessionID)
}

// Dispatch modes for AppAgentSpec.DispatchMode. Spelled here so a spec need not
// import orchestrate (this package is a stdlib-only leaf, on purpose) and so the
// two cannot drift: orchestrate's exported names alias the same strings.
const (
	DispatchAll    = "all"    // any non-hidden agent — opt in deliberately
	DispatchOnly   = "only"   // allowlist; needs targets set at runtime
	DispatchExcept = "except" // denylist; needs targets set at runtime
	DispatchNone   = "none"   // no dispatch at all (the default for an app agent)
)

// EffectiveDispatchMode resolves a spec's declared policy, applying the
// blank-means-none default above. Always ask through this rather than reading
// the field, so the default lives in one place.
func (s AppAgentSpec) EffectiveDispatchMode() string {
	switch s.DispatchMode {
	case DispatchAll, DispatchOnly, DispatchExcept, DispatchNone:
		return s.DispatchMode
	default:
		return DispatchNone
	}
}

var (
	mu    sync.RWMutex
	specs = map[string]AppAgentSpec{}
	order []string // registration order, for stable display
)

// RegisterAppAgent adds (or replaces, by ID) an app-owned agent. Call once per
// agent from the owning app's init(). A blank ID is ignored.
func RegisterAppAgent(spec AppAgentSpec) {
	if spec.ID == "" {
		return
	}
	mu.Lock()
	if _, exists := specs[spec.ID]; !exists {
		order = append(order, spec.ID)
	}
	specs[spec.ID] = spec
	mu.Unlock()
}

// AppAgents returns every registered app agent in registration order.
func AppAgents() []AppAgentSpec {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]AppAgentSpec, 0, len(order))
	for _, id := range order {
		out = append(out, specs[id])
	}
	return out
}

// AppAgentByID looks up one registered app agent. Lets the resolver/dashboard
// tell an app-owned agent (and its owning app) apart from orchestrate's own
// seeds and per-user records.
func AppAgentByID(id string) (AppAgentSpec, bool) {
	mu.RLock()
	defer mu.RUnlock()
	s, ok := specs[id]
	return s, ok
}

// UserAgent is a person's own agent that an app makes for them from something
// of its own (Servitor, from a workspace). Once made it is theirs like any
// other, on its page, with nothing tying it back to the app.
type UserAgent struct {
	Name        string
	Description string
	Prompt      string
	// MemoryMode is as on AppAgentSpec.
	MemoryMode string
}

// CreateUserAgent saves a new agent owned by owner and returns its id and its
// name, which is made unique among the owner's agents. Set by the app that
// owns agents (orchestrate); nil where none is compiled in.
var CreateUserAgent func(owner string, a UserAgent) (id, name string, err error)

// WithSource is one of a person's agents that has a given source among its
// Sources, and whether it may make changes through it (the Source's Writes).
type WithSource struct {
	ID     string
	Name   string
	Writes bool
}

// AgentsWithSource lists the owner's agents that have chosen a source (kind
// and item, as in core.ReferenceSelection), by name: for an app's own screen
// that shows which agents reach something of its, beside the add
// (core.SetAgentSource). Set by the app that owns agents (orchestrate); nil
// where none is compiled in, read as none.
var AgentsWithSource func(owner, kind, itemID string) []WithSource
