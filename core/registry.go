package core

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/core/filenotes"
)

// SetupSection represents a configuration section contributed by an app.
// Apps register these in init() so their settings appear in --setup
// without the framework needing to know about them.
type SetupSection struct {
	Name  string                     // display name for the setup menu
	Order int                        // display order (lower = earlier; framework uses 0-99, apps use 100+)
	Build func(db Database) *Options // build the interactive submenu
	Save  func(db Database)          // persist values after user exits setup
}

var (
	registryMu              sync.Mutex
	registeredApps          []Agent
	registeredChatTools     []ChatTool
	registeredSetupSections []SetupSection
)

// RegisterApp registers an app (structured pipeline with web UI).
func RegisterApp(agent Agent) {
	registryMu.Lock()
	defer registryMu.Unlock()
	registeredApps = append(registeredApps, agent)
}

// RegisterChatTool registers a chat tool. Also invalidates the
// classifier tool-index so the new tool enters the per-turn
// embedding-match pool on its next lookup. Most tools register via
// package init() (before the index has been built); this matters
// most for runtime registrations (e.g. mid-session temp-tool
// approval) so the new capability is immediately discoverable.
func RegisterChatTool(tool ChatTool) {
	registryMu.Lock()
	registeredChatTools = append(registeredChatTools, tool)
	registryMu.Unlock()
	InvalidateToolIndex()
}

// RegisterSetupSection registers a configuration section contributed by an app.
func RegisterSetupSection(s SetupSection) {
	registryMu.Lock()
	defer registryMu.Unlock()
	registeredSetupSections = append(registeredSetupSections, s)
}

// RegisteredSetupSections returns all registered setup sections sorted by Order.
func RegisteredSetupSections() []SetupSection {
	registryMu.Lock()
	defer registryMu.Unlock()
	out := make([]SetupSection, len(registeredSetupSections))
	copy(out, registeredSetupSections)
	sort.Slice(out, func(i, j int) bool { return out[i].Order < out[j].Order })
	return out
}

// RegisteredApps returns all registered apps.
func RegisteredApps() []Agent { return registeredApps }

// RegisteredChatTools returns all registered chat tools.
func RegisteredChatTools() []ChatTool { return registeredChatTools }

// LookupChatTool returns the registered chat tool with the given name,
// or nil + false. Static-registry only; dynamically generated tools
// (e.g. secure-API per-credential call_<name> tools) are not in this
// registry — callers that need to handle those route on the name
// prefix themselves.
func LookupChatTool(name string) (ChatTool, bool) {
	registryMu.Lock()
	defer registryMu.Unlock()
	for _, t := range registeredChatTools {
		if t.Name() == name {
			return t, true
		}
	}
	return nil, false
}

// FindAgentAs is FindAgent for a caller that needs the agent's concrete type,
// to reach another app's exported surface. ok is false when nothing by that
// name is registered or what is registered is not a T. Not cached: the lookup
// is cheap, and a cache taken before web init would hold the DB-less fallback
// FindAgent hands out then.
func FindAgentAs[T Agent](name string) (T, bool) {
	a, ok := FindAgent(name)
	if !ok {
		var zero T
		return zero, false
	}
	t, ok := a.(T)
	return t, ok
}

// FindAgent looks up a registered agent or app by name.
// Prefers agents that have a DB set (web mode initializes web app DBs, not CLI app DBs).
func FindAgent(name string) (Agent, bool) {
	registryMu.Lock()
	defer registryMu.Unlock()

	var fallback Agent
	check := func(a Agent) bool {
		if a.Name() != name {
			return false
		}
		if a.Get().DB != nil {
			return true
		}
		if fallback == nil {
			fallback = a
		}
		return false
	}

	for _, a := range registeredApps {
		if check(a) {
			return a, true
		}
	}
	webAppMu.Lock()
	defer webAppMu.Unlock()
	for _, wa := range registeredWebApps {
		if a, ok := wa.(Agent); ok && check(a) {
			return a, true
		}
	}
	if fallback != nil {
		return fallback, true
	}
	return nil, false
}

// FindChatTool looks up a registered chat tool by name.
// toolNameClaims answer whether a tool name is one something will register,
// though it has not yet: a connector's tool (a music or media generator's)
// is registered when the connector is served, which on a restart comes after
// the agents naming it are first read.
var (
	toolNameClaimsMu sync.Mutex
	toolNameClaims   []func(name string) bool
)

// RegisterToolNameClaim adds claim to what ToolNameClaimed asks: a package
// that registers tools from stored data (core/service, from connectors)
// says which names that data makes, without registering them.
func RegisterToolNameClaim(claim func(name string) bool) {
	toolNameClaimsMu.Lock()
	defer toolNameClaimsMu.Unlock()
	toolNameClaims = append(toolNameClaims, claim)
}

// ToolNameClaimed reports whether name is a tool something stored here makes,
// registered yet or not. A list naming it should keep it: dropping it as
// stale on a read that came before it was registered loses it for good.
func ToolNameClaimed(name string) bool {
	toolNameClaimsMu.Lock()
	claims := append([]func(string) bool(nil), toolNameClaims...)
	toolNameClaimsMu.Unlock()
	for _, c := range claims {
		if c(name) {
			return true
		}
	}
	return false
}

func FindChatTool(name string) (ChatTool, bool) {
	registryMu.Lock()
	defer registryMu.Unlock()
	for _, t := range registeredChatTools {
		if t.Name() == name {
			return t, true
		}
	}
	return nil, false
}

// ChatToolToAgentToolDef converts a ChatTool into an AgentToolDef for use
// with RunAgentLoop. If the tool implements ConfirmableTool, the NeedsConfirm
// flag is set accordingly. If it implements CapabilityTool, declared caps
// flow into Tool.Caps for AllowedCaps filtering at the agent-loop level.
func ChatToolToAgentToolDef(ct ChatTool) AgentToolDef {
	confirm := false
	if c, ok := ct.(ConfirmableTool); ok {
		confirm = c.NeedsConfirm()
	}
	caps := ChatToolCaps(ct)
	trusted := false
	if to, ok := ct.(TrustedOutputTool); ok {
		trusted = to.TrustedOutput()
	}
	return AgentToolDef{
		Tool: Tool{
			Name:          ct.Name(),
			Description:   ct.Desc(),
			Parameters:    ct.Params(),
			Caps:          caps,
			ActionCaps:    ChatToolActionCaps(ct),
			ActionDescs:   ChatToolActionDescs(ct),
			OwnModelReach: ChatToolOwnModelReach(ct),
			TrustedOutput: trusted,
			Category:      ToolCategory(ct),
		},
		Handler:      chatToolHandler(ct),
		NeedsConfirm: confirm,
		Touches:      chatToolTouches(ct),
	}
}

// chatToolTouches is a tool's Touches when it declares one: a GroupedTool
// answers per action.
func chatToolTouches(ct ChatTool) func(map[string]any) (string, bool) {
	if t, ok := ct.(interface {
		Touches(map[string]any) (string, bool)
	}); ok {
		return t.Touches
	}
	return nil
}

// GetAgentTools looks up registered chat tools by name and returns them as
// AgentToolDefs. Returns an error if any named tool is not found.
func GetAgentTools(names ...string) ([]AgentToolDef, error) {
	var tools []AgentToolDef
	for _, name := range names {
		ct, ok := FindChatTool(name)
		if !ok {
			return nil, fmt.Errorf("tool %q not found in registry", name)
		}
		tools = append(tools, ChatToolToAgentToolDef(ct))
	}
	return tools, nil
}

// snapshotWorkspaceFiles returns the files currently in the session's
// workspace root, each with its size and modification time. Used by the
// tool-call wrapper to detect files written during the dispatch, new or
// rewritten. Best-effort: returns an empty map on any error.
func snapshotWorkspaceFiles(sess *ToolSession) map[string]workspaceFileStamp {
	if sess == nil || sess.WorkspaceDir == "" {
		return nil
	}
	entries, err := os.ReadDir(sess.WorkspaceDir)
	if err != nil {
		return nil
	}
	out := make(map[string]workspaceFileStamp, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		// Skip dotfiles + framework bookkeeping (workspaces, recipes).
		n := e.Name()
		if strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") {
			continue
		}
		var st workspaceFileStamp
		if info, err := e.Info(); err == nil {
			st = workspaceFileStamp{size: info.Size(), mod: info.ModTime()}
		}
		out[n] = st
	}
	return out
}

// workspaceFileStamp is what tells a file a call rewrote from one it left
// alone: its size and modification time.
type workspaceFileStamp struct {
	size int64
	mod  time.Time
}

// diffWorkspaceFiles returns the files a tool dispatch wrote: present now and
// not in the `before` snapshot, or there before and rewritten since. Used to
// tell the LLM what is available to attach, and as what the run made, which a
// delegation copies back to the agent that ran it. A tool that saves to the
// same name every time (generated_music.mp3) rewrote a file that was already
// there, and a names-only diff saw nothing made: the song never reached the
// agent that asked for it, which attached its own older file of that name.
func diffWorkspaceFiles(sess *ToolSession, before map[string]workspaceFileStamp) []string {
	if sess == nil || sess.WorkspaceDir == "" {
		return nil
	}
	after := snapshotWorkspaceFiles(sess)
	if len(after) == 0 {
		return nil
	}
	var written []string
	for name, now := range after {
		if was, ok := before[name]; !ok || was.size != now.size || !was.mod.Equal(now.mod) {
			written = append(written, name)
		}
	}
	return written
}

// renamedTools maps retired tool names to the ones that replaced them.
//
// Settings saved under a tool's name persist verbatim: an agent's allow list
// in each user's store, an ask-first mark. A rename would leave them naming
// nothing, and the loss is silent, in the worst direction for each: an agent
// quietly loses a tool, and a tool marked to ask before every call quietly
// stops asking. So an old name keeps meaning its tool: a list resolves it
// (CanonicalToolName), and a mark made under it still binds the new name
// (UserToolAsksInChat). Nothing stored is rewritten.
var renamedTools = map[string]string{
	"read_phantom_chat":  "read_chat",
	"list_phantom_chats": "list_chats",
	"get_local_time":     "time_in_zone",
	// The scheduling tools folded into one, schedule.
	"create_standing_agent": "schedule", "list_standing_agents": "schedule", "run_standing_now": "schedule",
	"set_standing_paused": "schedule", "delete_standing_agent": "schedule",
	"create_event_monitor": "schedule", "list_event_monitors": "schedule", "delete_event_monitor": "schedule",
	"set_timer": "schedule",
	// What it does, rather than where it is set up.
	"system_hook": "convert_file",
}

// CanonicalToolName is the live name for a possibly retired one, or name as
// it is (renamedTools).
func CanonicalToolName(name string) string {
	if live, ok := renamedTools[name]; ok {
		return live
	}
	return name
}

// formerToolNames are the retired names that now mean name, in order.
func formerToolNames(name string) []string {
	var out []string
	for old, live := range renamedTools {
		if live == name {
			out = append(out, old)
		}
	}
	sort.Strings(out)
	return out
}

// WatchWorkspaceWrites snapshots the session's workspace and returns what,
// called after a tool ran, lists the files it wrote there: new, or there
// before and rewritten. The one check every way a tool runs uses, built-in
// (the wrapper below) or authored (temptool): an authored tool's writes went
// unrecorded, so a song a custom music tool made was never handed back to the
// agent that asked for it, whatever its name.
func WatchWorkspaceWrites(sess *ToolSession) func() []string {
	before := snapshotWorkspaceFiles(sess)
	return func() []string { return diffWorkspaceFiles(sess, before) }
}

// unusedArgsNoter is a tool that can name the keys of a call it ignored
// (GroupedTool).
type unusedArgsNoter interface {
	unusedArgsNote(args map[string]any) string
}

// chatToolHandler adapts a plain ChatTool to the handler signature.
//
// The context is dropped, and that is the honest shape: a ChatTool's Run takes
// only args, so there is nothing to hand it. A tool of this kind that runs long
// gets its cancellation the way it always has — by implementing SessionChatTool
// and reading sess.Context(), which is the same context the loop passes here.
func chatToolHandler(ct ChatTool) ToolHandlerFunc {
	return func(_ context.Context, args map[string]any) (string, error) {
		return ct.Run(args)
	}
}

// ChatToolToAgentToolDefWithSession converts a ChatTool into an AgentToolDef,
// binding a ToolSession so that tools implementing SessionChatTool receive it.
func ChatToolToAgentToolDefWithSession(ct ChatTool, sess *ToolSession) AgentToolDef {
	confirm := false
	if c, ok := ct.(ConfirmableTool); ok {
		confirm = c.NeedsConfirm()
	}
	var handler ToolHandlerFunc
	if sess != nil {
		if cct, ok := ct.(ContextSessionChatTool); ok {
			handler = func(ctx context.Context, args map[string]any) (string, error) {
				return cct.RunWithSessionContext(ctx, args, sess)
			}
		} else if sct, ok := ct.(SessionChatTool); ok {
			handler = func(ctx context.Context, args map[string]any) (string, error) {
				return sct.RunWithSession(args, sess)
			}
		}
	}
	if handler == nil {
		handler = chatToolHandler(ct)
	}
	// Detach a call the tool says will outrun the turn. Wrapping HERE rather
	// than inside each tool means the decision, the notice the model gets back,
	// and the lifecycle are written once — a tool only has to answer how long it
	// expects to take.
	//
	// The wrapper itself lives in task_detach.go, driven by a DetachPolicy, so
	// that a tool an app builds by hand as an AgentToolDef gets the identical
	// treatment instead of a second implementation that drifts.
	if sess != nil {
		handler = WrapDetachable(detachPolicyForChatTool(ct, sess), sess, handler)
	}
	// Framework-level attachment-success signal. Any tool that
	// produces attachments (calls sess.AppendImage / AppendVideo /
	// AppendFile) gets its result text appended with an explicit
	// "FILE WAS ATTACHED" notice. This gives worker LLMs an
	// unambiguous, tool-agnostic success signal so they don't
	// chain a second attach call wondering if the first worked.
	// The signal is computed by diffing the session's attachment
	// counts BEFORE vs AFTER the handler runs — no per-tool
	// changes needed; any future tool that attaches gets the
	// same notice for free.
	if sess != nil {
		base := handler
		handler = func(ctx context.Context, args map[string]any) (string, error) {
			imgBefore := len(sess.Images)
			vidBefore := len(sess.Videos)
			fileBefore := len(sess.Files)
			// Workspace file snapshot before the call. Lets us
			// detect new files the tool wrote (e.g. a Builder-
			// authored shell tool's output) and tell the LLM
			// about them explicitly. Without this, tools that
			// return JSON or other unfriendly formats leave the
			// LLM guessing at filenames that may or may not
			// exist in the workspace.
			writes := WatchWorkspaceWrites(sess)
			out, err := base(ctx, args)
			// A result that is purely a data:image/...;base64,... URI is a
			// vision attachment, not text. Decode it into the session's
			// image list so vision LLMs see it, and replace the unwieldy
			// base64 with a short note. This lets string-only tools —
			// desktop tools over the WS bridge (screenshot), MCP image
			// tools, etc. — return an image despite the (string, error)
			// contract. The imgDelta logic below then emits the standard
			// attachment notice for free.
			if err == nil {
				if b64, ok := dataURIImage(out); ok {
					sess.AppendImage(b64)
					out = "Image captured and attached."
				}
			}
			imgDelta := len(sess.Images) - imgBefore
			vidDelta := len(sess.Videos) - vidBefore
			fileDelta := len(sess.Files) - fileBefore
			if imgDelta > 0 || vidDelta > 0 || fileDelta > 0 {
				var notice strings.Builder
				notice.WriteString("\n\n[ATTACHMENT REQUEST COMPLETED]\n")
				if imgDelta > 0 {
					fmt.Fprintf(&notice, "- %d image(s) attached.\n", imgDelta)
				}
				if vidDelta > 0 {
					fmt.Fprintf(&notice, "- %d video/audio file(s) attached.\n", vidDelta)
				}
				if fileDelta > 0 {
					fmt.Fprintf(&notice, "- %d file(s) attached.\n", fileDelta)
				}
				notice.WriteString("The user will receive the file(s) with your reply.")
				out = out + notice.String()
			}
			// New-file detection. Tools that write to the
			// session workspace produce files the LLM can attach
			// via workspace(action="attach"). We diff the
			// workspace before/after the call and tell the LLM
			// what's new + how to deliver.
			//
			// Diagnostic value: when a script CLAIMS to write a
			// file but actually wrote to /tmp (ephemeral) or an
			// unmounted path, the diff shows nothing new and the
			// LLM gets a clear "no new files appeared in your
			// workspace" signal instead of chasing phantom paths.
			if newFiles := writes(); len(newFiles) > 0 {
				// Keep the list, not just the sentence. The workspace root is
				// shared across every session and agent this user has, so
				// "what is newest in there" answers a different question from
				// "what did this turn make" — and a delivery backstop that
				// asks the first one ships another conversation's picture.
				sess.AddStagedFiles(newFiles)
				// And what each one is: what made it, and the person's
				// words it answered (core/filenotes), so a generated name
				// is not all the agent has to tell it from the last one.
				by := ct.Name()
				if a := StringArg(args, "action"); a != "" {
					by += " " + a
				}
				for _, f := range newFiles {
					filenotes.Record(sess.WorkspaceDir, filepath.Join(sess.WorkspaceDir, f), filenotes.Note{By: by, Request: sess.Request})
				}
				var notice strings.Builder
				notice.WriteString("\n\n[WORKSPACE FILES CREATED]\n")
				for _, f := range newFiles {
					fmt.Fprintf(&notice, "- %s\n", f)
				}
				notice.WriteString("Use workspace(action=\"attach\", path=\"<filename>\", cleanup=true) to deliver any of these to the user.")
				out = out + notice.String()
			}
			return out, err
		}
	}
	// Say which keys a call sent that did nothing. Here rather than in the
	// tool's own dispatch, so it reaches the model and never the internal
	// callers that run a grouped tool and parse what it returns. A success
	// only: a refused call already names what was wrong with its keys.
	if n, ok := ct.(unusedArgsNoter); ok {
		inner := handler
		handler = func(ctx context.Context, args map[string]any) (string, error) {
			note := n.unusedArgsNote(args)
			out, err := inner(ctx, args)
			if err == nil && note != "" {
				out += "\n\n" + note
			}
			return out, err
		}
	}
	// Freeze positional image refs, OUTSIDE every wrapper above — including the
	// detach wrapper, which is the point. image#2 is a position in a ring that
	// renumbers on every save, so a call that is queued to run later, or that
	// runs after a sibling render in the same batch, resolves it against a ring
	// the model never saw. Rewriting to the stable id here binds the ref to the
	// picture the model was looking at when it wrote the call. See
	// SnapshotImageRefs for what "when it wrote the call" means.
	if sess != nil {
		inner := handler
		handler = func(ctx context.Context, args map[string]any) (string, error) {
			if n := FreezeImageRefs(sess, args); n > 0 {
				Debug("[image_space] froze %d positional image ref(s) to stable ids for %s", n, ct.Name())
			}
			return inner(ctx, args)
		}
	}
	var caps []Capability
	if c, ok := ct.(CapabilityTool); ok {
		caps = c.Caps()
	}
	singleFire := false
	if sf, ok := ct.(SingleFireTool); ok {
		singleFire = sf.SingleFirePerBatch()
	}
	serialFire := false
	if sf, ok := ct.(SerialFireTool); ok {
		serialFire = sf.SerialFirePerBatch()
	}
	trusted := false
	if to, ok := ct.(TrustedOutputTool); ok {
		trusted = to.TrustedOutput()
	}
	// Dynamic schema: a tool that computes what it advertises from live state
	// (see DynamicChatTool) so the model never sees an action whose backing
	// config is missing. Session-gated — a nil session carries no caller to
	// resolve against, so the static schema stands and the tool index / picker
	// surfaces keep seeing the full shape.
	desc, params := ct.Desc(), ct.Params()
	if d, ok := ct.(DynamicChatTool); ok && sess != nil {
		// Fall back to the static schema when the computed one isn't shippable
		// (see dynamicSchemaUsable). Worst case the model sees the full shape,
		// which is the pre-dynamic behavior — never a broken payload.
		if dd, dp := d.SchemaWithSession(sess); dynamicSchemaUsable(dp) {
			desc, params = dd, dp
		}
	}
	return AgentToolDef{
		Tool: Tool{
			Name:          ct.Name(),
			Description:   desc,
			Parameters:    params,
			Caps:          caps,
			ActionCaps:    ChatToolActionCaps(ct),
			ActionDescs:   ChatToolActionDescs(ct),
			OwnModelReach: ChatToolOwnModelReach(ct),
			TrustedOutput: trusted,
			Category:      ToolCategory(ct),
		},
		Handler:            handler,
		NeedsConfirm:       confirm,
		SingleFirePerBatch: singleFire,
		SerialFirePerBatch: serialFire,
		Touches:            chatToolTouches(ct),
	}
}

// ChatToolAvailable reports whether ct has anything to offer under sess. Static
// tools are always available. A DynamicChatTool that returns nil params has
// nothing that would work for this caller, so catalog builders drop it instead
// of advertising a tool whose every action would refuse.
//
// Call this BEFORE ChatToolToAgentToolDefWithSession. It re-runs
// SchemaWithSession, which the interface requires to be cheap.
func ChatToolAvailable(ct ChatTool, sess *ToolSession) bool {
	d, ok := ct.(DynamicChatTool)
	if !ok || sess == nil {
		return true
	}
	_, params := d.SchemaWithSession(sess)
	return dynamicSchemaUsable(params)
}

// dynamicSchemaUsable reports whether a computed schema is safe to ship.
//
// Nil params means the tool has nothing to offer this caller. An EMPTY but
// non-nil Enum is worse than nothing: a single one of those invalidates the
// entire tool payload for the turn, disabling every OTHER tool along with it
// (the same failure TestNoEmptyEnumValuesInSource guards at the literal level —
// a dynamic schema can reach it at runtime by filtering its last value out).
// Either way the tool is dropped, or the caller falls back to its static shape.
func dynamicSchemaUsable(params map[string]ToolParam) bool {
	if params == nil {
		return false
	}
	for _, p := range params {
		if !paramEnumsPopulated(p) {
			return false
		}
	}
	return true
}

// paramEnumsPopulated checks a param and its nested shapes for an empty enum.
func paramEnumsPopulated(p ToolParam) bool {
	if p.Enum != nil && len(p.Enum) == 0 {
		return false
	}
	if p.Items != nil && !paramEnumsPopulated(*p.Items) {
		return false
	}
	for _, nested := range p.Properties {
		if !paramEnumsPopulated(nested) {
			return false
		}
	}
	return true
}

// dataURIImage returns the base64 payload of a tool result that is
// nothing but a data:image/<type>;base64,<data> URI, and true. Any other
// result returns ("", false). Used so a string-only tool can hand back
// an image that becomes a vision attachment (see the wrapper above).
func dataURIImage(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "data:image/") {
		return "", false
	}
	i := strings.Index(s, ";base64,")
	if i < 0 {
		return "", false
	}
	b64 := s[i+len(";base64,"):]
	if b64 == "" {
		return "", false
	}
	return b64, true
}

// AppToolsFor, when set (by the custom apps host), is the tools user's apps
// offer beyond their pages: each action, data source or pipeline its app
// marks expose (AppAction.Expose), runnable, and with the app's name as their
// Category. sess binds a call to a run, and is nil for a listing (an agent's
// tool picker) or a call from outside one (an MCP client), where a call runs
// in the caller's context.
var AppToolsFor func(sess *ToolSession, user string) []AgentToolDef

// findAgentToolDef is the def in defs named name.
func findAgentToolDef(defs []AgentToolDef, name string) (AgentToolDef, bool) {
	for _, d := range defs {
		if d.Tool.Name == name {
			return d, true
		}
	}
	return AgentToolDef{}, false
}

// GetAgentToolsWithSession looks up registered chat tools by name and returns
// them as AgentToolDefs bound to sess. Session-aware tools (SessionChatTool)
// receive sess on each call; stateless tools fall back to Run as usual.
func GetAgentToolsWithSession(sess *ToolSession, names ...string) ([]AgentToolDef, error) {
	// Drop the near-duplicates a grouped tool already covers. An agent granted
	// both `image` and a connector's generate_image_<name> sees two ways to
	// make a picture, and picks between them per call — which is how a set of
	// four begun on one was continued on the other and reported as finished
	// after two. The grant stays valid: an agent granted ONLY the specific
	// backend keeps exactly that access, because nothing supersedes it there.
	names = dropSupersededNames(sess, redirectedNames(sess, names))
	var tools []AgentToolDef
	var secureCache []AgentToolDef // built lazily, only when a name isn't in the static registry
	secureBuilt := false
	var appToolsCache []AgentToolDef
	appToolsBuilt := false
	for _, name := range names {
		if ct, ok := FindChatTool(name); ok {
			// A dynamic tool with nothing to offer this caller is omitted
			// rather than advertised-then-refused. Not an error: the grant is
			// still valid, the backing config just isn't there right now, so a
			// later turn with the provider configured resolves it normally.
			if !ChatToolAvailable(ct, sess) {
				continue
			}
			tools = append(tools, ChatToolToAgentToolDefWithSession(ct, sess))
			continue
		}
		// A research source offered to agents is a tool of its own, named
		// by its tool name; one this caller may not reach is left out, as an
		// unavailable dynamic tool is.
		if def, isSource, ok := ResearchSourceTool(sess, name); isSource {
			if ok {
				tools = append(tools, def)
			}
			continue
		}
		// A tool one of the person's apps offers beyond its page (an action,
		// a data source or its pipeline marked expose), named by its tool
		// name. Built once per lookup, and only when a name gets this far.
		if AppToolsFor != nil && sess != nil {
			if !appToolsBuilt {
				appToolsCache = AppToolsFor(sess, sess.Username)
				appToolsBuilt = true
			}
			if def, ok := findAgentToolDef(appToolsCache, name); ok {
				tools = append(tools, def)
				continue
			}
		}
		// Fallback: the dynamic secure-API tools (call_<credential>)
		// are generated per-session by Secure().BuildTools(sess) and
		// never registered globally. Pipeline steps + other resolvers
		// that look these up by name would otherwise fail with
		// "not found in registry" even though the credential exists
		// and the calling context (e.g. Builder) has the tool in its
		// effective catalog. Per-caller gating (PipelineTools list,
		// agent.AllowedTools, etc.) stays the responsibility of the
		// caller — this is just registry resolution.
		if !secureBuilt {
			secureCache = Secure().BuildTools(sess)
			secureBuilt = true
		}
		// Legacy alias: pre-0.3.1 the secure-API tools were named
		// call_<credential>. They're now fetch_url_<credential> for
		// shape parity with fetch_url. Old AllowedTools lists, old
		// pipeline_steps, and authored temp tools that reference the
		// legacy name still resolve here so the rename doesn't break
		// existing deployments. Drop this fallback when callers
		// have all been migrated.
		lookupName := name
		if strings.HasPrefix(lookupName, "call_") && lookupName != "call_no_auth" {
			lookupName = "fetch_url_" + strings.TrimPrefix(lookupName, "call_")
		}
		var found *AgentToolDef
		for i := range secureCache {
			if secureCache[i].Tool.Name == lookupName {
				found = &secureCache[i]
				break
			}
		}
		if found == nil {
			return nil, fmt.Errorf("tool %q not found in registry", name)
		}
		tools = append(tools, *found)
	}
	return tools, nil
}

// SecureToolLegacyAlias translates a legacy call_<credential> tool
// name to its current fetch_url_<credential> form. Returns name
// unchanged for anything that isn't a legacy call_* reference, or
// for the special call_no_auth case (which no longer has a direct
// tool — fetch_url covers it). Lookup paths that accept tool names
// from authored records / persisted AllowedTools should pass them
// through this before matching against the live catalog.
func SecureToolLegacyAlias(name string) string {
	if strings.HasPrefix(name, "call_") && name != "call_no_auth" {
		return "fetch_url_" + strings.TrimPrefix(name, "call_")
	}
	return name
}

// BlockedTools is the set of tool names that are never exposed in chat,
// regardless of mode. Tools that perform real-world side effects are
// blocked from the testing UI to keep it sandboxed.
//
// `workspace` is intentionally NOT blocked here: chat auto-mints a
// per-user workspace dir (EnsureWorkspaceDir) so the LLM rarely needs
// the lifecycle actions (create/use/pin/etc.), but the same grouped
// tool also exposes the file-ops surface (ls/cat/write/rm/run) which
// IS needed for any script-wrapping flow. Blocking the whole tool to
// hide the lifecycle would also strip the file ops; the lifecycle
// noise is a tolerable cost.
var BlockedTools = map[string]bool{
	"run_command": true, // shell execution — risky in a web UI
	// send_email is registered and available — its side effects are
	// gated by the per-agent allowlist + capability tiers like every
	// other tool with real-world consequences (download_video,
	// generate_image, attach_file, etc.). Blocking by name here was
	// historical noise from before those gates existed.
	//
	// run_local / write_file are no longer registered as standalone
	// tools — both live as actions on the `workspace` GroupedTool
	// (run / write). The shell + write gating happens via Caps on
	// those actions, not via blocklist by name. Keeping dead entries
	// here would suggest blocked names that are no longer reachable.
}

// FilterChatTools returns a copy of tools excluding those whose names are
// in the provided blocklist.
func FilterChatTools(blocklist map[string]bool) []ChatTool {
	var out []ChatTool
	for _, t := range RegisteredChatTools() {
		if blocklist[t.Name()] {
			continue
		}
		out = append(out, t)
	}
	return out
}

// SupersedingTool is a grouped tool that fully covers other registered tools,
// so a caller granted both should only ever see this one.
//
// Declared by the tool rather than listed centrally, for the same reason tasks
// register themselves: the grouped tool is the thing that knows what it
// absorbed, and a list somewhere else goes stale the first time a new backend
// materializes a tool nobody remembered to add to it.
//
// It only ever REMOVES a name the caller was granted anyway, and only when the
// superseding tool is granted too — so a caller holding just the specific tool
// is untouched.
type SupersedingTool interface {
	ChatTool
	// Supersedes reports that this tool covers everything the named one does.
	Supersedes(name string) bool
}

// ActionRedirectTool is a tool whose grant reaches one action of another
// (a one-tool MCP server's proxy). RedirectAction names the tool and the
// action, or ("", "") when the grant is not redirected now.
type ActionRedirectTool interface {
	RedirectAction() (tool, action string)
}

// redirectedNames follows each name to the names it is offered under for this
// caller (RedirectedTool), keeping the order and dropping repeats.
func redirectedNames(sess *ToolSession, names []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(names))
	add := func(n string) {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, n := range names {
		ct, ok := FindChatTool(n)
		if !ok {
			add(n)
			continue
		}
		rt, ok := ct.(RedirectedTool)
		if !ok {
			add(n)
			continue
		}
		to := rt.RedirectTo(sess)
		if len(to) == 0 {
			add(n)
			continue
		}
		for _, t := range to {
			add(t)
		}
	}
	return out
}

// dropSupersededNames removes any requested name that another requested tool
// declares it supersedes. Order is preserved, and a name that resolves to
// nothing is left alone for the resolver below to handle as it always has.
func dropSupersededNames(sess *ToolSession, names []string) []string {
	var superseders []SupersedingTool
	for _, n := range names {
		ct, ok := FindChatTool(n)
		if !ok || !ChatToolAvailable(ct, sess) {
			continue
		}
		if st, ok := ct.(SupersedingTool); ok {
			superseders = append(superseders, st)
		}
	}
	if len(superseders) == 0 {
		return names
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		dropped := false
		for _, st := range superseders {
			// Never let a tool supersede itself into nonexistence.
			if st.Name() != n && st.Supersedes(n) {
				Debug("[tools] %s supersedes %s for this caller; %s dropped from the catalog", st.Name(), n, n)
				dropped = true
				break
			}
		}
		if !dropped {
			out = append(out, n)
		}
	}
	return out
}
