// Grouped tool helper. Wraps several related operations into a single
// LLM-facing tool with an "action" discriminator + per-action handlers
// + lazy-loaded help docs. Cuts catalog noise — instead of registering
// list_X, create_X, delete_X separately (each with its own description
// pulling prompt budget every round), there's just one X tool whose
// brief catalog description points the LLM at action="help" for the
// full usage spec.
//
// Usage:
//
//   gt := NewGroupedTool("tool_def", "Manage runtime-defined tools.")
//   gt.AddAction("list", &GroupedToolAction{
//       Description: "List all session + persistent tools.",
//       Params:      map[string]ToolParam{},
//       Handler:     func(args map[string]any, sess *ToolSession) (string, error) { ... },
//   })
//   gt.AddAction("create", &GroupedToolAction{
//       Description: "Define a new tool.",
//       Params:      map[string]ToolParam{...},
//       Required:    []string{"name", "description"},
//       Handler:     func(args, sess) (string, error) { ... },
//   })
//   RegisterChatTool(gt)
//
// The catalog description is auto-built; help text is auto-generated
// from the action list + per-action params. Caps default to the union
// of all action caps (most permissive). NeedsConfirm defaults to true
// when ANY action declares it.

package core

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// GroupedToolAction is one sub-action of a GroupedTool. The Handler
// receives the full args map (not just this action's params) so it
// can pick fields freely; required-param validation runs before the
// handler is called.
type GroupedToolAction struct {
	Description string
	Params      map[string]ToolParam
	Required    []string
	// Accepts names keys the Handler reads that Params does not offer: ones
	// the framework passes itself (a tool folder's publish, an update's
	// round-trip) and ones a tool it forwards to still honors. A call's key
	// in neither is reported back as unused, so a key listed in neither but
	// read anyway would be reported as doing nothing when it did.
	// TestGroupedActionsDeclareWhatTheyRead holds the line.
	Accepts      []string
	Caps         []Capability
	NeedsConfirm bool
	// OwnModelReach marks an action whose network reach is the
	// deployment's own inference endpoint and nothing else. Keep
	// CapNetwork beside it: the result is still outside content and still
	// needs fencing. See OwnModelReachTool for what this does and does
	// not claim.
	OwnModelReach bool
	// FrameworkOutput marks an action whose result is the framework's own
	// report of what it did ("wrote 812 bytes to x.py"), never content read
	// from a file or the network. The result is marked so it is not fenced
	// as untrusted: a tool whose OTHER actions reach the network otherwise
	// gets every confirmation it prints wrapped as fetched web content,
	// which costs tokens per call and teaches the model to skim the fence.
	// Never set it on an action that returns anything it read.
	FrameworkOutput bool
	Handler         func(args map[string]any, sess *ToolSession) (string, error)
	// Touches is this action's answer to AgentToolDef.Touches.
	Touches func(args map[string]any) (key string, writes bool)
}

// typoHint scans supplied args for keys that are NOT known params of this
// action and, when one is an obvious misspelling of a real param, returns
// a directive naming both the wrong key and the intended one. Empty when
// nothing is close enough. This is what breaks the required-param typo
// loop: without it a misspelled required param surfaces only as "requires
// param X", the model never sees it sent "Xa", and it re-emits the same
// wrong call.
//
// sibling names the OTHER action a key belongs to, or "". It is asked
// first: a key that is a real param of a neighbouring action is not a typo
// at all, it is the right param sent with the wrong action, and guessing a
// look-alike here produced "cases: did you mean hook_capabilities?" for a
// call that belonged to action="test".
func (def *GroupedToolAction) typoHint(action string, args map[string]any, sibling func(key string) string) string {
	known := map[string]bool{"action": true, "_": true}
	for k := range def.Params {
		known[strings.ToLower(k)] = true
	}
	var unknown []string
	for k := range args {
		if !known[strings.ToLower(k)] {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown) // deterministic message across identical calls
	var hints []string
	for _, k := range unknown {
		if sibling != nil {
			if owner := sibling(k); owner != "" {
				hints = append(hints, fmt.Sprintf("you supplied %q, which belongs to action=%q, not %q", k, owner, action))
				continue
			}
		}
		if near := def.nearestParamName(k); near != "" {
			hints = append(hints, fmt.Sprintf("you supplied %q: did you mean %q?", k, near))
		}
	}
	return strings.Join(hints, " ")
}

// NearestParamName is nearestParamName for callers outside core: a tool
// that checks its own inputs against a param set (a test case's args, say)
// and wants the same did-you-mean as a grouped tool's dispatch.
func (def *GroupedToolAction) NearestParamName(key string) string {
	return def.nearestParamName(key)
}

// nearestParamName returns the action's known param whose name most
// closely matches the (unknown) supplied key, or "" when nothing is close
// enough to be a confident typo.
//
// Two ways to qualify, and nothing else does. A Dice coefficient of at
// least 0.6 over character bigrams, which scores against BOTH names'
// lengths: the old test counted only how much of the supplied key landed
// in the candidate, so a short key matched any long name that happened to
// contain two of its bigrams ("cases" -> "hook_capabilities", through
// "ca" and "es"). Or a single edit or transposition, which Dice scores
// low on short names: "titel" shares only two of its four bigrams with
// "title", and is still plainly a typo of it.
func (def *GroupedToolAction) nearestParamName(key string) string {
	k := strings.ToLower(strings.TrimSpace(key))
	if len(k) < 3 {
		return "" // too short for bigram matching to be meaningful
	}
	names := make([]string, 0, len(def.Params))
	for name := range def.Params {
		names = append(names, name)
	}
	sort.Strings(names) // stable winner on ties → stable message
	best := ""
	bestScore := 0.0
	for _, name := range names {
		n := strings.ToLower(name)
		score := bigramDice(k, n)
		if score < 0.6 {
			if !oneEditApart(k, n) {
				continue
			}
			score = 0.6 // a single typo ranks with a strong overlap
		}
		if score > bestScore {
			bestScore = score
			best = name
		}
	}
	return best
}

// bigramDice is the Dice coefficient of two strings' character bigrams:
// twice the shared bigrams over the total, each bigram matched at most once.
// 1 for identical strings, 0 for nothing in common.
func bigramDice(a, b string) float64 {
	if len(a) < 2 || len(b) < 2 {
		return 0
	}
	pool := map[string]int{}
	for i := 0; i < len(b)-1; i++ {
		pool[b[i:i+2]]++
	}
	shared := 0
	for i := 0; i < len(a)-1; i++ {
		if bg := a[i : i+2]; pool[bg] > 0 {
			pool[bg]--
			shared++
		}
	}
	return float64(2*shared) / float64(len(a)-1+len(b)-1)
}

// oneEditApart reports whether a becomes b by one insertion, deletion,
// substitution, or swap of two neighbouring characters.
func oneEditApart(a, b string) bool {
	if a == b {
		return false
	}
	la, lb := len(a), len(b)
	if la-lb > 1 || lb-la > 1 {
		return false
	}
	i := 0
	for i < la && i < lb && a[i] == b[i] {
		i++
	}
	switch {
	case la == lb:
		if a[i+1:] == b[i+1:] {
			return true // substitution
		}
		return i+1 < la && a[i] == b[i+1] && a[i+1] == b[i] && a[i+2:] == b[i+2:]
	case la > lb:
		return a[i+1:] == b[i:]
	default:
		return a[i:] == b[i+1:]
	}
}

// siblingAction names an action other than self that declares key as a
// param, or "" when none does. Sorted, so a key two actions share always
// names the same one.
func (g *GroupedTool) siblingAction(self, key string) string {
	k := strings.ToLower(strings.TrimSpace(key))
	names := make([]string, 0, len(g.actions))
	for name := range g.actions {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if name == self {
			continue
		}
		for p := range g.actions[name].Params {
			if strings.ToLower(p) == k {
				return name
			}
		}
	}
	return ""
}

// unusedArgsNote names the keys a call sent that its action neither offers
// nor reads, or "" when there are none. A handler reads the keys it knows and
// passes over the rest without a word, so a key the action does not take used
// to vanish: an agent paged a spilled file with workspace grep, offset=200,
// lines=100, got the first matches back as a success each time, and never
// learned that grep has no offset. Keys starting with "_" are the framework's
// own and are never named. Case is ignored, as an authored tool's dispatch
// ignores it ("URL" reaches a url param), so a near-miss on case errs toward
// saying nothing.
func (g *GroupedTool) unusedArgsNote(args map[string]any) string {
	action := strings.TrimSpace(StringArg(args, "action"))
	def, ok := g.actions[action]
	if !ok {
		return ""
	}
	used := map[string]bool{"action": true}
	for k := range def.Params {
		used[strings.ToLower(k)] = true
	}
	for _, k := range def.Accepts {
		used[strings.ToLower(k)] = true
	}
	unused := map[string]any{}
	var names []string
	for k, v := range args {
		if used[strings.ToLower(k)] || strings.HasPrefix(k, "_") {
			continue
		}
		unused[k] = v
		names = append(names, strconv.Quote(k))
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	note := fmt.Sprintf("[PARAMS NOT USED] %s action=%q does not take %s, so it ran without them.",
		g.name, action, strings.Join(names, ", "))
	if hint := def.typoHint(action, unused, func(k string) string { return g.siblingAction(action, k) }); hint != "" {
		note += " " + hint + "."
	}
	params := make([]string, 0, len(def.Params))
	for k := range def.Params {
		params = append(params, k)
	}
	sort.Strings(params)
	if len(params) == 0 {
		return note + " It takes no params."
	}
	return note + " Its params: " + strings.Join(params, ", ") + "."
}

// GroupedTool implements ChatTool + SessionChatTool. Build via
// NewGroupedTool + AddAction; register normally via RegisterChatTool.
type GroupedTool struct {
	name       string
	brief      string
	preamble   string
	actions    map[string]*GroupedToolAction
	singleFire bool
	serialFire bool
	framework  bool
	trusted    bool
	// ownWords marks the actions' descriptions as written in this program's
	// Go code (SetFrameworkWords), so a judge may read a call by them.
	ownWords bool
	// trackOutcomes reports each action's outcome to RecordToolOutcome, so
	// an action that has never once worked is called broken. Off unless the
	// tool's definition is the user's: see SetTrackOutcomes.
	trackOutcomes bool
}

// SetTrackOutcomes has every call to this tool's actions reported to
// RecordToolOutcome, which tells the model an action that keeps failing and
// has never once worked is broken. For a tool whose DEFINITION the user wrote
// (a toolbox), where a run of failures says the definition is wrong. Never for
// a built-in tool: its definition is not the user's to fix, and for an
// authoring tool like tool_def nearly every failure is the caller's arguments,
// which a "broken definition" verdict tells the model to stop correcting.
func (g *GroupedTool) SetTrackOutcomes(v bool) { g.trackOutcomes = v }

// Touches answers for the action a call named (AgentToolDef.Touches).
func (g *GroupedTool) Touches(args map[string]any) (string, bool) {
	def := g.actions[strings.TrimSpace(StringArg(args, "action"))]
	if def == nil || def.Touches == nil {
		return "", false
	}
	return def.Touches(args)
}

// SetFrameworkWords marks this tool's action descriptions as the framework's
// own, written in its Go code: a judge deciding whether a call serves the
// person may read the call by what its action does (FrameworkActionDescs).
// Never for a tool whose actions come from somewhere else (an MCP server's
// tools, a tool someone defined), whose words anybody could have chosen.
func (g *GroupedTool) SetFrameworkWords(v bool) { g.ownWords = v }

// FrameworkActionDescs is what each action does, in the framework's words,
// keyed by action; nil unless SetFrameworkWords.
func (g *GroupedTool) FrameworkActionDescs() map[string]string {
	if !g.ownWords {
		return nil
	}
	out := make(map[string]string, len(g.actions))
	for name, a := range g.actions {
		if d := strings.TrimSpace(a.Description); d != "" {
			out[name] = d
		}
	}
	return out
}

// SetTrustedOutput marks this grouped tool's result as framework-generated
// control / authoring output (not raw external content), suppressing the
// untrusted-content fence even when the tool's union Caps() include CapNetwork
// for one action (e.g. tool_def's "test"). Use for authoring/control tools;
// NEVER for a tool that fetches external content.
func (g *GroupedTool) SetTrustedOutput(v bool) { g.trusted = v }

// TrustedOutput satisfies the TrustedOutputTool interface.
func (g *GroupedTool) TrustedOutput() bool { return g.trusted }

// SetSingleFirePerBatch marks the whole grouped tool as single-fire-
// per-batch. When the LLM emits multiple calls to this tool in one
// response (regardless of which action), only the first runs; the
// rest get a SKIPPED notice. Use for tools whose actions are
// structurally one-at-a-time (authoring tools, scheduling, etc.).
func (g *GroupedTool) SetSingleFirePerBatch(v bool) {
	g.singleFire = v
}

// SingleFirePerBatch satisfies the SingleFireTool interface.
func (g *GroupedTool) SingleFirePerBatch() bool { return g.singleFire }

// SetSerialFirePerBatch marks the grouped tool as serial-fire: when the LLM
// emits multiple calls to it in one response, they ALL run but SEQUENTIALLY in
// submission order (each observing the prior's mutations), instead of the
// single-fire first-wins skip. Use for stateful authoring tools where a batch
// like [delete X, create Y] is a legit two-step edit — see SerialFireTool.
func (g *GroupedTool) SetSerialFirePerBatch(v bool) {
	g.serialFire = v
}

// SerialFirePerBatch satisfies the SerialFireTool interface.
func (g *GroupedTool) SerialFirePerBatch() bool { return g.serialFire }

// SetFrameworkTool marks the tool as framework infrastructure so
// pickers hide it. The tool stays registered + executable; the
// framework wires it in automatically when conditions apply. Use
// for: workspace (always available), stay_silent / keep_going
// (round-shape essentials), agents grouped tool (always available); skills (when the
// owner has workers), etc.
func (g *GroupedTool) SetFrameworkTool(v bool) {
	g.framework = v
}

// IsFrameworkTool satisfies the FrameworkTool interface.
func (g *GroupedTool) IsFrameworkTool() bool { return g.framework }

// SetHelpPreamble attaches a rich text block that is prepended to the
// auto-generated action listing in formatHelp. Use it when the tool
// has cross-action concepts (workspace flows, decision matrices,
// common pitfalls) that don't fit in any single action description.
// Empty by default.
func (g *GroupedTool) SetHelpPreamble(text string) {
	g.preamble = text
}

// NewGroupedTool creates a new grouped tool with the given catalog name
// and brief description (one-liner; the full per-action docs live in
// the help action).
func NewGroupedTool(name, brief string) *GroupedTool {
	return &GroupedTool{
		name:    name,
		brief:   brief,
		actions: map[string]*GroupedToolAction{},
	}
}

// AddAction registers a sub-action. Action name must be lowercase
// snake_case. "help" is reserved.
func (g *GroupedTool) AddAction(action string, def *GroupedToolAction) {
	if action == "help" {
		panic("'help' is a reserved action name")
	}
	g.actions[action] = def
}

// Action returns a COPY of one registered action, or false when this tool has
// no such action.
//
// A copy, deeply, because the only reason to reach for this is to derive a
// NARROWER tool from a broad one — the same actions with a parameter removed,
// a value forced, or a handler wrapped in a check. Handing back the live
// definition would let that derivation edit the tool it derived from, so the
// broad tool would quietly acquire the narrow one's restrictions and every
// caller of it would get them too.
func (g *GroupedTool) Action(name string) (GroupedToolAction, bool) {
	a, ok := g.actions[name]
	if !ok || a == nil {
		return GroupedToolAction{}, false
	}
	out := *a
	if a.Params != nil {
		out.Params = make(map[string]ToolParam, len(a.Params))
		for k, v := range a.Params {
			out.Params[k] = v
		}
	}
	out.Required = append([]string(nil), a.Required...)
	out.Caps = append([]Capability(nil), a.Caps...)
	return out, true
}

// ActionNames lists the actions this tool carries, sorted, so a derivation can
// be checked against what actually exists rather than against a list somebody
// kept in their head.
func (g *GroupedTool) ActionNames() []string {
	out := make([]string, 0, len(g.actions))
	for k := range g.actions {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// --- ChatTool interface ---

func (g *GroupedTool) Name() string { return g.name }

func (g *GroupedTool) Desc() string {
	actions := g.sortedActionNames()
	return g.brief + ` Call with action="help" to see the full usage spec for each sub-action. Available actions: ` + strings.Join(actions, ", ") + ", help."
}

func (g *GroupedTool) Caps() []Capability {
	// Union of all action caps. The agent loop's AllowedCaps filter
	// uses these to decide whether the tool appears at all; if any
	// action requires CapExecute and the session doesn't grant it,
	// the whole grouped tool is hidden. Coarse but safe — mixing
	// CapExecute and CapRead actions in one grouped tool means the
	// less-restricted session has to opt into the more-restricted
	// tier to use any action.
	seen := map[Capability]bool{}
	var out []Capability
	for _, a := range g.actions {
		for _, c := range a.Caps {
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	return out
}

// ActionCaps gives each action's own capabilities, so a caller asking what a
// particular CALL does is not answered with what the whole tool can do.
//
// Caps() above is the union and stays the union: it decides whether the tool is
// offered at all, where coarse is the safe direction. This is for the questions
// where coarse is simply wrong — whether THIS call can carry data out, most of
// all, which decides whether a local read gets put in front of a model judge.
func (g *GroupedTool) ActionCaps() map[string][]Capability {
	out := make(map[string][]Capability, len(g.actions))
	for name, a := range g.actions {
		if a == nil {
			continue
		}
		out[name] = append([]Capability(nil), a.Caps...)
	}
	return out
}

// OwnModelReach names the actions whose only outside reach is the deployment's
// own model, for the tainted-action gate. See OwnModelReachTool.
func (g *GroupedTool) OwnModelReach() map[string]bool {
	out := map[string]bool{}
	for name, a := range g.actions {
		if a != nil && a.OwnModelReach {
			out[name] = true
		}
	}
	return out
}

// isRunLikeAction reports whether an unknown action reads as "execute the
// thing" — the intent that has no home on a management tool and sends a model
// looking for a workaround. Kept to the words a model actually reaches for;
// a wrong guess here only adds one clarifying sentence to an error.
func isRunLikeAction(action string) bool {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "run", "call", "execute", "exec", "invoke", "use", "fetch", "do":
		return true
	}
	return false
}

// NeedsConfirm returns true if any action in the group requires
// confirmation. The per-action handler can re-check and skip the
// prompt when the specific action doesn't need it; this is the
// catalog-level signal.
func (g *GroupedTool) NeedsConfirm() bool {
	for _, a := range g.actions {
		if a.NeedsConfirm {
			return true
		}
	}
	return false
}

func (g *GroupedTool) Params() map[string]ToolParam {
	out := map[string]ToolParam{
		"action": {
			Type:        "string",
			Description: `Which sub-action to invoke. Call with "help" first if you don't know which action you need or what its params look like.`,
		},
	}
	// Union of every action's params. JSON-schema-wise, all are
	// optional at the top level — per-action required validation
	// happens in the dispatcher.
	//
	// Iterate actions in SORTED order, not raw map order. When two
	// actions share a param name (e.g. "path", "id"), this union keeps
	// the first writer's definition — so map-random iteration would let
	// a DIFFERENT action's description win on each call, changing the
	// serialized tool schema every turn. That silently breaks the worker
	// model's prompt-cache prefix (the tools block diverges), forcing a
	// full ~16k re-prefill on every chat turn. Sorted order makes the
	// winning description deterministic so the schema is byte-stable.
	for _, name := range g.sortedActionNames() {
		a := g.actions[name]
		for k, v := range a.Params {
			if _, exists := out[k]; !exists {
				out[k] = v
			}
		}
	}
	return out
}

// Run is the no-session fallback. Some grouped tools (the help action
// in particular) work without a session; others don't. We invoke the
// handler unconditionally and let it fail if it needs the session.
func (g *GroupedTool) Run(args map[string]any) (string, error) {
	return g.RunWithSession(args, nil)
}

// RunWithSession dispatches by action. The "help" action is auto-handled.
func (g *GroupedTool) RunWithSession(args map[string]any, sess *ToolSession) (out string, err error) {
	action := strings.TrimSpace(StringArg(args, "action"))
	if action == "help" {
		// help + operation params is a MISS, not a request for the manual.
		// A model that writes action="help", name="foo" is asking about ONE
		// thing; the generic spec answers a different question and answers it
		// with a SUCCESS, so the miss is invisible. Observed live: an agent
		// asked for help on a published tool twice, got the authoring guide
		// both times, concluded the tool needed building, and ran the verifier
		// three times before it thought to just call the tool. Hand back the
		// spec (it was asked for) behind a banner naming the ignored params
		// and the actions that DO take them.
		if extras := nonActionArgKeys(args); len(extras) > 0 {
			return g.helpIgnoredParamsBanner(extras) + g.formatHelpFor(sess), nil
		}
		return g.formatHelpFor(sess), nil
	}
	if action == "" {
		// No action given. A bare call (no other args) is a probe — return
		// the usage spec. But a call that carries operation params with NO
		// action is a MISFIRE: the model picked the wrong arg shape (e.g.
		// passed create's fields without action="create"). Returning the
		// help dump as a SUCCESS there is a trap — the model can't tell help
		// text from a real result, "sees" the long spec, and proceeds as if
		// the operation ran. (This is exactly how one fat-fingered tool_def
		// call cascaded into building an agent around a tool that never got
		// created.) Return a directive ERROR so the misfire is unmistakable.
		if extras := nonActionArgKeys(args); len(extras) > 0 {
			// When the params can only mean one action, run it and say so.
			// An agent sent workspace a command with no action six times in
			// one turn, each refused, while "command" belongs to run alone.
			// Only an unambiguous shape is inferred: every key a param of
			// the action, at least one of them no other action's.
			if inferred := g.inferAction(extras); inferred != "" {
				withAction := make(map[string]any, len(args)+1)
				for k, v := range args {
					withAction[k] = v
				}
				withAction["action"] = inferred
				defer func() {
					if err == nil {
						out = "(action=\"" + inferred + "\" was inferred from the params given; name it next time.)\n" + out
					}
				}()
				return g.RunWithSession(withAction, sess)
			}
			return "", fmt.Errorf(
				"%s was called with no \"action\" but WITH params (%s): nothing was done. Pick an action: %s. Re-call with action=\"<one>\" plus its params (action=\"help\" for the full spec)",
				g.name, strings.Join(extras, ", "), strings.Join(g.sortedActionNames(), ", "))
		}
		// A COMPLETELY bare call used to return the usage spec, on the theory
		// that it was a probe. In practice it is the shape a dropped-argument
		// call arrives in, and answering it with help is the same trap the
		// params-but-no-action branch above exists to avoid — worse, because
		// there is nothing in the result to suggest anything went wrong. One
		// observed turn spent 79 seconds re-calling archetype({}),
		// collections({}) and agents({}), each answering with its spec, each
		// read as a result, nothing learned.
		//
		// Probing is still available and is now explicit: action="help". An
		// error that NAMES the actions keeps discovery cheap while making it
		// unmistakable that nothing ran.
		return "", fmt.Errorf(
			"%s was called with no arguments: nothing was done, and this is NOT a result. Pick an action: %s. Re-call with action=\"<one>\" plus its params, or action=\"help\" for the full spec. If you meant to pass arguments, they did not arrive: send them again with the action",
			g.name, strings.Join(g.offeredActionNames(sess), ", "))
	}
	// Withheld for this caller: refused here as well as hidden from the
	// schema. The schema narrowing is what stops a model PLANNING around an
	// action it cannot have; this is what stops one it named anyway — guessed,
	// carried over from an earlier turn, or read out of its own history.
	if sess.ActionWithheld(g.name, action) {
		return "", fmt.Errorf(
			"%s: action %q is switched off for this agent. It is not a failure and retrying will not change it. Available actions: %s",
			g.name, action, strings.Join(g.offeredActionNames(sess), ", "))
	}
	def, ok := g.actions[action]
	if !ok {
		// Naming the valid actions is not enough when the model wanted one that
		// was never here. The observed dead end: an agent inspected a custom tool
		// through tool_def (list → get → test, all fine), then reached for
		// action="run" to actually USE it, got back only the list of actions, and
		// spent the rest of the turn improvising — inventing routes, then trying
		// to execute the tool's underlying script by hand in the workspace with
		// guessed paths. It never learned the one thing that would have worked:
		// a custom tool is called DIRECTLY by its own name, and the loop's lazy
		// fallback resolves it whether or not it is in the visible catalog. So
		// say that, rather than leaving the model to guess a fourth time.
		hint := ""
		if isRunLikeAction(action) {
			hint = " NOTE: to RUN a tool you do not go through " + g.name +
				", call the tool DIRECTLY by its own name with its own params, even if you do not see it listed in your catalog."
		}
		return "", fmt.Errorf("unknown action %q for tool %q. Available: %s.%s Call with action=\"help\" for the full usage spec",
			action, g.name, strings.Join(g.sortedActionNames(), ", "), hint)
	}
	// Validate required params in ONE pass and report EVERY problem at once.
	// The old first-miss-returns loop made the model discover its mistakes
	// serially: fix the named param, get told about the next one, and often
	// DROP a previously-correct param while refitting (observed live: a
	// reply_to_comment call missing post_id was "fixed" into one missing
	// content, and after two rounds of that the model abandoned the action).
	// One complete report — all missing, all empty, plus the typo hint for
	// unknown keys — converges in a single round.
	var missing, empty []string
	for _, r := range def.Required {
		v, ok := args[r]
		if !ok || v == nil {
			missing = append(missing, strconv.Quote(r))
			continue
		}
		if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
			empty = append(empty, strconv.Quote(r))
		}
	}
	// Every outcome from here down is reported, including the ones this argument
	// validation rejects before the handler ever runs. A call bounced for a
	// missing param is a call that failed — and those WERE the failure: 371 in
	// two days, not one of which reached a handler. Counting only handler results
	// would have seen nothing wrong at all. Placed after the action lookup on
	// purpose: an action that does not exist is not an action that never works.
	// See ToolOutcomeRecorder.
	// The advisory comes back OUT of the recorder and onto the error, because the
	// host is the only thing that knows this action has failed twenty times
	// running and the model is the only thing that can stop calling it.
	defer func() {
		if !g.trackOutcomes {
			return
		}
		if advice := noteToolOutcome(sess, g.name, action, err); advice != "" && err != nil {
			err = fmt.Errorf("%w%s", err, advice)
		}
	}()
	if len(missing)+len(empty) > 0 {
		var parts []string
		if len(missing) > 0 {
			parts = append(parts, "requires param(s) "+strings.Join(missing, ", "))
		}
		if len(empty) > 0 {
			parts = append(parts, "requires non-empty "+strings.Join(empty, ", "))
		}
		// A missing required param is often a TYPO on that very param
		// (submolt_name → submolta_name, comment_id → parent_id), not an
		// omission. Name the near-miss so the correction is unmistakable.
		if hint := def.typoHint(action, args, func(k string) string { return g.siblingAction(action, k) }); hint != "" {
			parts = append(parts, hint)
		}
		return "", fmt.Errorf("action %q %s (call %q with action=\"help\" for the full param list; re-send the COMPLETE call: every required param in one go)", action, strings.Join(parts, " - "), g.name)
	}
	out, err = def.Handler(args, sess)
	if def.FrameworkOutput && err == nil {
		out = MarkFrameworkResult(out)
	}
	return out, err
}

// --- internals ---

// nonActionArgKeys returns the arg keys other than "action", sorted. Used to
// tell a bare probe (no args → show help) from a misfire (operation params
// but no action → directive error).
// inferAction names the one action a call without "action" can only mean: the
// action whose params include every key given, where at least one of those keys
// belongs to no other action. "" unless exactly one action fits.
func (g *GroupedTool) inferAction(keys []string) string {
	owners := func(k string) int {
		n := 0
		for _, def := range g.actions {
			if _, ok := def.Params[k]; ok {
				n++
			}
		}
		return n
	}
	match := ""
	for name, def := range g.actions {
		covers, distinctive := true, false
		for _, k := range keys {
			if _, ok := def.Params[k]; !ok {
				covers = false
				break
			}
			if owners(k) == 1 {
				distinctive = true
			}
		}
		if covers && distinctive {
			if match != "" {
				return ""
			}
			match = name
		}
	}
	return match
}

func nonActionArgKeys(args map[string]any) []string {
	keys := make([]string, 0, len(args))
	for k := range args {
		if k == "action" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (g *GroupedTool) sortedActionNames() []string {
	names := make([]string, 0, len(g.actions))
	for n := range g.actions {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// formatHelp renders the per-action documentation as a single
// readable block. Returned by action="help" or when no action given.
func (g *GroupedTool) formatHelp() string { return g.formatHelpFor(nil) }

// formatHelpFor is formatHelp narrowed to what this caller may call. help is
// how a model finds out what it HAS, so listing an action it would be refused
// makes the tool's own documentation the source of a dead end.
func (g *GroupedTool) formatHelpFor(sess *ToolSession) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s, usage:\n\n", g.name)
	if g.preamble != "" {
		b.WriteString(strings.TrimSpace(g.preamble))
		b.WriteString("\n\n")
	}
	for _, name := range g.offeredActionNames(sess) {
		def := g.actions[name]
		fmt.Fprintf(&b, "  action=%q: %s\n", name, def.Description)
		if len(def.Params) > 0 {
			// Sort params alphabetically for consistency.
			keys := make([]string, 0, len(def.Params))
			for k := range def.Params {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			required := map[string]bool{}
			for _, r := range def.Required {
				required[r] = true
			}
			for _, k := range keys {
				p := def.Params[k]
				req := ""
				if required[k] {
					req = " (required)"
				}
				fmt.Fprintf(&b, "    %s (%s)%s: %s\n", k, p.Type, req, p.Description)
			}
		} else {
			b.WriteString("    (no params)\n")
		}
		if def.NeedsConfirm {
			b.WriteString("    note: requires per-call user confirmation.\n")
		}
		b.WriteString("\n")
	}
	b.WriteString(`  action="help": show this usage spec.` + "\n")
	return b.String()
}

// helpIgnoredParamsBanner heads the spec when action="help" arrived carrying
// operation params. It names what was ignored and routes each ignored key to
// the actions that actually declare it, so the caller's real question ("tell
// me about THIS one") gets an address instead of a manual.
func (g *GroupedTool) helpIgnoredParamsBanner(extras []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "NOTE: action=\"help\" ignores every other param, %s had no effect here, and nothing was looked up. This is the GENERIC usage spec for %s, not information about %s.\n",
		strings.Join(extras, ", "), g.name, strings.Join(extras, "/"))
	for _, k := range extras {
		if takers := g.actionsWithParam(k); len(takers) > 0 {
			fmt.Fprintf(&b, "  To act on %q, call one of: %s, e.g. %s(action=%q, %s=...).\n",
				k, strings.Join(takers, ", "), g.name, takers[0], k)
		}
	}
	b.WriteString("\n")
	return b.String()
}

// actionsWithParam lists, in sorted order, the actions that declare a param.
func (g *GroupedTool) actionsWithParam(param string) []string {
	var out []string
	for _, name := range g.sortedActionNames() {
		if _, ok := g.actions[name].Params[param]; ok {
			out = append(out, name)
		}
	}
	return out
}

// --- per-caller sub-action narrowing --------------------------------------

// offeredActionNames is sortedActionNames minus whatever this caller may not
// call. The whole set when nothing is withheld.
func (g *GroupedTool) offeredActionNames(sess *ToolSession) []string {
	withheld := sess.WithheldActionsFor(g.name)
	if len(withheld) == 0 {
		return g.sortedActionNames()
	}
	var out []string
	for _, n := range g.sortedActionNames() {
		if !withheld[n] {
			out = append(out, n)
		}
	}
	return out
}

// SchemaWithSession narrows what the MODEL is offered to the actions this
// caller may actually call.
//
// This is the half that matters for behaviour: an action the model cannot see
// is one it does not plan around, so an agent with no workspace shell does not
// spend a turn writing a script it will then be refused. RunWithSession
// refuses as well, because a name can still be guessed or carried over from
// an earlier turn's context.
//
// help is left in place: it is how a model finds out what it HAS, and it
// renders from the same narrowed list.
func (g *GroupedTool) SchemaWithSession(sess *ToolSession) (string, map[string]ToolParam) {
	offered := g.offeredActionNames(sess)
	if len(offered) == len(g.actions) {
		return g.Desc(), g.Params()
	}
	desc := g.brief + ` Call with action="help" to see the full usage spec for each sub-action. Available actions: ` +
		strings.Join(offered, ", ") + ", help."
	// The params union is rebuilt from the offered actions only, so a param
	// that exists solely to serve a withheld action stops being advertised.
	params := map[string]ToolParam{
		"action": {
			Type:        "string",
			Description: `Which sub-action to invoke. Call with "help" first if you don't know which action you need or what its params look like.`,
		},
	}
	for _, name := range offered {
		a := g.actions[name]
		if a == nil {
			continue
		}
		for k, v := range a.Params {
			if _, exists := params[k]; !exists {
				params[k] = v
			}
		}
	}
	return desc, params
}
