package core

import (
	"context"
	"strings"
)

// Agent defines the interface for fuzz agents.
type Agent interface {
	Get() *AppCore
	Name() string
	Desc() string
	SystemPrompt() string
	Init() error
	Main() error
}

// CLIApp is an optional marker interface — opt-in for apps that
// have a meaningful command-line workflow beyond "use the dashboard."
// The menu hides every Agent that does NOT implement this from
// --help, and refuses CLI dispatch with a friendly "use serve"
// hint. Default is dashboard-only because that's where almost
// every app lives now; CLI is the exception.
//
// Implement as a no-op method on the agent struct:
//
//	func (T *MyApp) CLI() {}
type CLIApp interface {
	CLI()
}

// ChatTool defines the interface for chat tools.
// Tools are lightweight functions available in chat mode and the agent loop.
type ChatTool interface {
	Name() string
	Desc() string
	Params() map[string]ToolParam
	Run(args map[string]any) (string, error)
}

// ConfirmableTool is an optional interface that ChatTool implementations
// can implement to indicate the tool requires user confirmation before execution.
type ConfirmableTool interface {
	NeedsConfirm() bool
}

// InternetTool is an optional interface that ChatTool implementations
// can implement to indicate the tool contacts the internet. Tools that
// implement this are excluded from private-mode chat sessions.
type InternetTool interface {
	IsInternetTool() bool
}

// CapabilityTool is an optional interface ChatTool implementations can
// satisfy to declare what side effects they have (CapRead / CapNetwork /
// CapWrite / CapExecute). The agent loop reads these via Tool.Caps when
// AllowedCaps gating is active. A tool that doesn't implement this is
// treated as "unannotated" and passes the cap filter unconditionally —
// migration-safe; tighten gradually as tools opt in.
type CapabilityTool interface {
	Caps() []Capability
}

// CategorizedTool is an optional interface a ChatTool implements to CLAIM a
// category — the section header it groups under in every tool picker (see
// Tool.Category for the field this populates).
//
// Temp tools carry their category as a stored field; a registered Go tool had
// no way to state one, so its grouping fell back to the admin-curated
// ToolGroup.Members list. That works for a fixed set of built-ins and not at
// all for tools that appear at runtime: an MCP server's tools are discovered
// when it connects, so nobody can pre-list them as members of anything, and
// they all landed in the generic capability bucket together.
//
// ToolCategory below is the canonical accessor.
type CategorizedTool interface {
	Category() string
}

// ToolCategory returns the category a tool claims, or "" when it claims none —
// in which case the caller falls back to ToolGroup.Members and then to the
// capability label, in that order.
// ChatToolCaps is what a tool declares it can DO, or nil when it declares
// nothing. One accessor, because "read the optional interface if it is there"
// is the kind of three-line idiom that gets written five times and then
// disagrees with itself in one of them.
func ChatToolCaps(ct ChatTool) []Capability {
	if c, ok := ct.(CapabilityTool); ok {
		return c.Caps()
	}
	return nil
}

// ActionCapabilityTool is an optional interface a ChatTool implements when its
// capabilities differ PER ACTION — a grouped tool whose actions are not all the
// same shape.
//
// Caps() on such a tool is the UNION, which is right for deciding whether the
// tool appears at all: an action needing CapExecute must not be reachable from
// a session that was not granted it, and hiding the whole tool is the safe
// coarse answer. It is the wrong answer for anything asking what THIS CALL
// does. A grouped tool with one network action reads as network-capable on
// every call, so a purely local read inherits the treatment its outbound
// sibling earned.
//
// The map is by action name; an action absent from it has no caps of its own
// and falls back to the union.
type ActionCapabilityTool interface {
	ActionCaps() map[string][]Capability
}

// ChatToolActionCaps returns the per-action capabilities of a tool that
// declares them, or nil for one that does not.
func ChatToolActionCaps(ct ChatTool) map[string][]Capability {
	if c, ok := ct.(ActionCapabilityTool); ok {
		return c.ActionCaps()
	}
	return nil
}

// FrameworkWordsTool is an optional interface for a tool that can say what
// each of its actions does in the framework's own words (GroupedTool,
// SetFrameworkWords).
type FrameworkWordsTool interface {
	FrameworkActionDescs() map[string]string
}

// ChatToolActionDescs is what each action of ct does in the framework's own
// words, or nil for a tool that has none to give.
func ChatToolActionDescs(ct ChatTool) map[string]string {
	if c, ok := ct.(FrameworkWordsTool); ok {
		return c.FrameworkActionDescs()
	}
	return nil
}

// OwnModelReachTool is an optional interface for a tool whose network reach is
// the deployment's OWN inference endpoint and nothing else — image description,
// summarisation, embedding: work done by asking the model that is already
// reading this turn.
//
// CapNetwork stays on such a tool and must: its RESULT is still outside
// content (a description of a fetched page is a description of a fetched
// page), so the untrusted fence and the injection scan are exactly as right as
// they were. What changes is the separate question of whether the call can
// carry data to an ATTACKER, and it cannot — not because it is harmless, but
// because the only party it reaches already has the entire conversation. There
// is nothing a page could gain by steering an agent into telling its own model
// something its own model just read.
//
// This is the distinction the tainted-action gate actually needs. "Reaches a
// network" and "can be pointed somewhere the injection chose" are different
// properties, and the second is what makes a fetch of
// somewhere-else.example/?q=the-secret the dangerous call.
//
// Keyed by ACTION name for a grouped tool; a tool with no actions answers under
// its own name. Deliberately NOT a Capability: capsAllowed requires every
// declared tier to be granted, so a new tier would quietly hide these tools
// from every session that had not been updated to allow it.
//
// THE BOUNDARY, because the obvious next step is wrong. This says the recipient
// ALREADY HAS the conversation, which is why sending it more of the same costs
// nothing. It does NOT say "the destination is fixed by configuration". Those
// come apart on a tool like transcribe: its endpoint is configured rather than
// supplied by the caller, so an injection cannot redirect it either — but it is
// a separate service that did not already have the data, and the reasoning
// above does not reach it. Such a tool stays gated, and the judge decides.
// Widening this to "not redirectable" is a real question with a real answer;
// it is just a different question, and it must not be answered by quietly
// reusing this name.
type OwnModelReachTool interface {
	OwnModelReach() map[string]bool
}

// ChatToolOwnModelReach returns the calls whose only outside reach is the
// deployment's own model, or nil for a tool that claims none.
func ChatToolOwnModelReach(ct ChatTool) map[string]bool {
	if c, ok := ct.(OwnModelReachTool); ok {
		return c.OwnModelReach()
	}
	return nil
}

func ToolCategory(t ChatTool) string {
	if c, ok := t.(CategorizedTool); ok {
		return strings.TrimSpace(c.Category())
	}
	return ""
}

// FrameworkTool is an optional interface tools implement to declare
// "I'm framework infrastructure — never offer me as a user-toggleable
// option in any picker." Tools tagged this way are still REGISTERED
// (they appear in RegisteredChatTools), still EXECUTABLE, and still
// wired into agent / phantom catalogs when the framework decides
// they're needed (workspace is always wired; stay_silent / keep_going
// ride along on every turn; skills appear when the owner
// has workers). They just don't show up in the chip pickers /
// allowed-tools lists that users see.
//
// IsFrameworkTool below is the canonical accessor — pickers consult
// it rather than maintaining their own skip lists.
type FrameworkTool interface {
	IsFrameworkTool() bool
}

// IsFrameworkTool reports whether the given ChatTool is framework
// infrastructure that should be hidden from user-facing pickers.
// Returns false for tools that don't implement FrameworkTool or
// implement it as false — back-compat default is "user-selectable".
func IsFrameworkTool(t ChatTool) bool {
	if ft, ok := t.(FrameworkTool); ok {
		return ft.IsFrameworkTool()
	}
	return false
}

// SingleFireTool is an optional interface ChatTool implementations
// can satisfy to declare "only one call to me per batch." When the LLM
// emits multiple parallel calls to a single-fire tool in one response,
// only the FIRST runs; the rest get a SKIPPED notice. The round itself
// CONTINUES — this isn't a round-abort; it's a per-tool batch dedup.
//
// Use for tools where multi-fire-per-batch is structurally wrong
// regardless of other tools: authoring actions (create_agent /
// add_tool), outbound communication (send_email / vapi_call), long-
// lived resource creation (watcher_create), or anything where
// bundling indicates the LLM is parallel-planning rather than
// reasoning step-by-step.
//
// For cross-tool single-fire (e.g. find_image + fetch_image attaching
// images — only one across the group fires), use AgentLoopConfig's
// SingleFireGroups field instead. Tool-level single-fire is implicit
// (auto-grouped as a one-element group); the explicit config handles
// multi-tool groups.
type SingleFireTool interface {
	SingleFirePerBatch() bool
}

// SerialFireTool is an optional interface for stateful tools whose batched
// calls are a legit SEQUENCE, not a duplicate. When the LLM emits several
// calls in one response, they all run — but SEQUENTIALLY in submission order,
// each observing the prior call's mutations — instead of the single-fire
// first-wins skip. Other tools in the same batch still run in parallel.
//
// Use for authoring tools where a batch like [delete X, create Y] is a real
// two-step edit: single-fire would run the delete and SKIP the create,
// leaving state half-changed (the tool gone, its replacement never made) and
// costing a round to recover. Serial-fire runs both in order, this turn, with
// no concurrent-mutation race. tool_def is the canonical case.
//
// Prefer SingleFireTool for tools where a second call is genuinely wrong
// (send_email, an image attach) rather than the next step of a sequence.
type SerialFireTool interface {
	SerialFirePerBatch() bool
}

// TrustedOutputTool is an optional interface a ChatTool implements to declare
// its result is framework-generated control / authoring text, not raw external
// content — so the untrusted-content fence should be suppressed even when the
// tool declares CapNetwork for a sub-capability (e.g. tool_def's "test"
// action). Maps to Tool.TrustedOutput at conversion time. A tool whose PURPOSE
// is fetching external content must NOT implement this as true.
type TrustedOutputTool interface {
	TrustedOutput() bool
}

// SessionChatTool extends ChatTool for tools that need per-session state.
// When a *ToolSession is provided via GetAgentToolsWithSession, RunWithSession
// is called in preference to Run.
type SessionChatTool interface {
	ChatTool
	RunWithSession(args map[string]any, sess *ToolSession) (string, error)
}

// ContextSessionChatTool is a SessionChatTool that also wants the call's
// context, for what rides on it (TurnToolsFromContext). Preferred over
// RunWithSession when a tool has both.
type ContextSessionChatTool interface {
	ChatTool
	RunWithSessionContext(ctx context.Context, args map[string]any, sess *ToolSession) (string, error)
}

// turnToolsKey carries the tools the running round was given.
type turnToolsKey struct{}

// TurnToolsFromContext is the tools the agent loop gave the round this call
// is part of, read at call time. A search for a capability (find_tools) needs
// it: a tool handed to this turn alone is in no index, so without it the
// search reports a tool the agent already has as not installed. Nil outside
// an agent loop.
func TurnToolsFromContext(ctx context.Context) []Tool {
	if ctx == nil {
		return nil
	}
	if f, ok := ctx.Value(turnToolsKey{}).(func() []Tool); ok && f != nil {
		return f()
	}
	return nil
}

// withTurnTools puts the round's tool list on ctx for TurnToolsFromContext.
func withTurnTools(ctx context.Context, f func() []Tool) context.Context {
	return context.WithValue(ctx, turnToolsKey{}, f)
}

// DynamicChatTool is an optional interface for tools whose SCHEMA — the
// description and parameters the LLM actually sees — depends on live state:
// what's configured, what's registered, what this caller can reach. A static
// tool advertises everything and refuses at call time ("that provider isn't
// configured"), burning a round the model had no way to predict; a dynamic one
// advertises only what will actually run.
//
// SchemaWithSession REPLACES Desc/Params when the catalog is built with a
// session. Desc() stays meaningful and must keep returning a stable,
// session-independent string: it feeds the semantic tool index (tool_index.go),
// which is global and can't be re-embedded per session, and every admin/picker
// surface that lists tools without a caller.
//
// Returning NIL params means "nothing to offer under this session" — the tool
// is dropped from the catalog entirely (see ChatToolAvailable). Never return a
// non-nil schema with an empty action enum: an empty Enum invalidates the
// whole tool payload for the turn, which is the failure TestNoEmptyEnumValues
// guards against at the source level and a dynamic enum can reach at runtime.
//
// The returned schema MUST be deterministic for identical state. Tool schemas
// sit at the front of the prompt, so a description or enum that reorders
// between turns invalidates the prompt prefix cache and re-pays cold prefill
// every turn. Sort anything derived from a map, and keep fixed orders fixed.
//
// Implementations must be CHEAP: this runs on every catalog build, not once
// per call. Read config, not the database; memoize on the session if a lookup
// is genuinely expensive.
type DynamicChatTool interface {
	ChatTool
	SchemaWithSession(sess *ToolSession) (desc string, params map[string]ToolParam)
}

// RedirectedTool is a tool offered, for this caller right now, under other
// names: an MCP server's tools offered one way (each its own tool) or the
// other (one tool with an action per tool), as the server is set. A grant
// naming it in the shape it is not offered in reaches the shape it is, so
// switching a server between the two keeps every agent that lists its tools.
// nil means it is offered as itself.
type RedirectedTool interface {
	ChatTool
	RedirectTo(sess *ToolSession) []string
}
