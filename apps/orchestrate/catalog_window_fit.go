package orchestrate

// Fitting the catalog to the model's window.
//
// History already scales to the window; the system prompt and the tool
// schemas did not. Builder's ~13k-token prompt and ~55k tokens of schemas
// filled a 64k model before a word of history, so every round was refused, and
// recovery only cut history, which was never the bulk. Here the largest
// schemas step down behind load_tool until the fixed part fits, through the
// same index and lazy fallback the deferred authoring tools use. A model with
// room for the whole catalog gets it unchanged.
//
// What steps down first is what the agent does not use: a tool it has not
// called in toolUnusedAfter goes before one it has, however large, so a Chat
// that never schedules anything stops carrying schedule's 8 KB while workspace
// (its most used tool, and among the largest) stays. On a small window the
// fixed part's share is tighter too, once the agent's use has been recorded
// long enough (toolUseSettleIn) that a tool's absence means it is not used.

import (
	"fmt"
	"sort"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// catalogWindowShare is the most of the window, in percent, that the system
// prompt and the tool schemas together may take. The rest is history, the
// thinking and the reply, which is what the history budget already assumes.
const catalogWindowShare = 40

// tightWindowTokens and tightCatalogShare: at or under this window, once the
// agent's use is known, tools it does not use step down until the system
// prompt and the schemas take this share of it. Measured on a 60k window, Chat's fixed part was 45%,
// leaving a long troubleshooting thread little more than half the window.
const (
	tightWindowTokens = 65536
	tightCatalogShare = 30
)

// toolUnusedAfter is how long without a successful call before a tool counts
// as unused; toolUseSettleIn is how long an agent's every tool must have been
// recorded before the absence of one says it is unused.
const (
	toolUnusedAfter = 30 * 24 * time.Hour
	toolUseSettleIn = 7 * 24 * time.Hour
)

// catalogKeepAlways are the tools a turn cannot do without, so none of them is
// ever held back: the way to load the rest, the ways to reach the person, and
// the loop's own controls.
var catalogKeepAlways = map[string]bool{
	"load_tool": true, "find_tools": true,
	"ask_user": true, "ask_user_form": true, "send_status": true,
	"keep_going": true, "stay_silent": true,
}

// recordLightTools are what a record conversation sent from the record's page
// or window carries in full besides catalogKeepAlways, the host's own tools
// (the proposal) and the record's own kind's tool (machine or pipeline, for
// get, validate, run and repair; chatTurn.recordKind): agents (a step hands
// its work to one) and the way to read a long result. The other kind's tool,
// ~9 KB, waits behind load_tool like the rest.
// Everything else Builder has is held back behind load_tool, so a short
// question about one record does not prefill ~25k tokens of schemas for
// weather, flights and music. Phase 4 of docs/design/record-conversations.md.
var recordLightTools = map[string]bool{
	"agents": true, "read_output": true, "release_output": true,
}

const recordLightIndexHeader = "\n\n## More tools (load before use)\n" +
	"This conversation is about one record, so only the tools for it are loaded. These exist too, with their parameters not loaded yet. When the work calls for one (trying a step against a real system, a fetch, a tool that does not exist yet), call `load_tool(names=[\"<name>\", ...])` with every one you expect to need, then use them normally.\n\n"

const heldBackToolIndexHeader = "\n\n## Tools held back for this model's context (load before use)\n" +
	"These exist but their parameters aren't loaded, so the conversation fits this model. When a request calls for one, first call `load_tool(names=[\"<name>\"])`, then use it normally.\n\n"

// catalogFit is what fitting a catalog to a window weighs: the system
// prompt's tokens, the window (0: unknown, nothing held back), the tools never
// held back, and the agent's use (toolLastUsed; nil when there is no record,
// which holds back by size alone, as before use was counted).
type catalogFit struct {
	sysTokens int
	window    int
	keep      func(string) bool
	lastUsed  map[string]time.Time
	since     time.Time
	now       time.Time
}

// fitToolsToWindow is catalogFit.fit with no record of use: largest first.
func fitToolsToWindow(tools []AgentToolDef, sysTokens, window int, keep func(string) bool) (sent, held []AgentToolDef, over int) {
	return catalogFit{sysTokens: sysTokens, window: window, keep: keep}.fit(tools)
}

// tight reports whether the fixed part is held to tightCatalogShare: a small
// window, once the agent's use has been recorded long enough to trust.
func (f catalogFit) tight() bool {
	return f.window <= tightWindowTokens && !f.since.IsZero() && f.now.Sub(f.since) >= toolUseSettleIn
}

// unused reports whether the agent has not called the tool successfully in
// toolUnusedAfter. With no record of use every tool is, which leaves size
// alone to order them.
func (f catalogFit) unused(name string) bool {
	at, ok := f.lastUsed[name]
	return !ok || f.now.Sub(at) > toolUnusedAfter
}

// fit returns the tools to send and the tools to hold back, so that the
// system prompt plus the sent schemas take at most catalogWindowShare of the
// window. Unused tools go first, then the rest; the largest first within
// each, ties by name so a turn's catalog is the same every time it is built.
//
// On a tight window unused tools go on stepping down to tightCatalogShare,
// but a tool in use steps down only to reach catalogWindowShare: Chat's
// system prompt alone is ~9k tokens, so 30% of 60k held back workspace and
// recall too, and a tool in use held back costs a load_tool every turn.
func (f catalogFit) fit(tools []AgentToolDef) (sent, held []AgentToolDef, over int) {
	if f.window <= 0 {
		return tools, nil, 0
	}
	limit := f.window * catalogWindowShare / 100
	floor := limit
	if f.tight() {
		floor = f.window * tightCatalogShare / 100
	}
	size := make(map[string]int, len(tools))
	total := f.sysTokens
	for _, td := range tools {
		n := ToolSchemaTokens([]Tool{td.Tool})
		size[td.Tool.Name] = n
		total += n
	}
	if total <= floor {
		return tools, nil, 0
	}
	order := make([]AgentToolDef, 0, len(tools))
	for _, td := range tools {
		if !f.keep(td.Tool.Name) {
			order = append(order, td)
		}
	}
	sort.SliceStable(order, func(i, j int) bool {
		ni, nj := order[i].Tool.Name, order[j].Tool.Name
		if ui, uj := f.unused(ni), f.unused(nj); ui != uj {
			return ui
		}
		if a, b := size[ni], size[nj]; a != b {
			return a > b
		}
		return ni < nj
	})
	hold := map[string]bool{}
	for _, td := range order {
		if total <= floor || (total <= limit && !f.unused(td.Tool.Name)) {
			break
		}
		hold[td.Tool.Name] = true
		held = append(held, td)
		total -= size[td.Tool.Name]
	}
	for _, td := range tools {
		if !hold[td.Tool.Name] {
			sent = append(sent, td)
		}
	}
	if total > limit {
		over = total - limit
	}
	return sent, held, over
}

// fitCatalogToWindow holds back schemas behind load_tool, unused then largest
// first, when the system prompt and the catalog would take more than their
// share of the model's window (catalogFit.fit). Run once the catalog is final and before the blocks that
// list it, so the roster names only what was sent. Tools the turn's message
// names stay, as do catalogKeepAlways.
func (pr *planRun) fitCatalogToWindow() {
	t := pr.t
	intent := strings.ToLower(t.intentText)
	keep := func(name string) bool {
		return catalogKeepAlways[name] || (intent != "" && intentMentionsTool(intent, name, ""))
	}
	// A record conversation's light set first; what the window then needs
	// held back comes from what is left.
	var held []AgentToolDef
	header := heldBackToolIndexHeader
	if t.recordKind != "" {
		pr.allTools, held = recordLightSplit(pr.allTools, t.recordLightKeep(keep))
		header = recordLightIndexHeader
		Log("[orchestrate.tools] agent=%s: record conversation: %d tool(s) sent, %d held back behind load_tool",
			t.agent.ID, len(pr.allTools), len(held))
	}
	window := 0
	if t.app != nil {
		window = t.app.LoopContextWindow()
	}
	lastUsed, since := toolLastUsed(t.udb, t.agent.ID)
	// What joins the system prompt after this is counted here: the blocks
	// describing the catalog (appendCatalogPromptBlocks) and the loop's own
	// clauses (AgentLoopConfig.PromptClauses). Measured without them, Chat's fixed part read
	// 4.8k tokens of system prompt where 7.6k was sent, so it seemed just over
	// 40% of a 60k window while near 48% went, and only schedule stepped down.
	// Counted for the whole catalog, at most what the sent part will need. The
	// config here is never run, only read for the clauses it would add, so it
	// is not built from the loop base (withLoopBase).
	clauses := new(AgentLoopConfig).PromptClauses(pr.allTools)
	sysTokens := EstimateTokens(pr.sys + catalogPromptBlocks(pr.allTools) + clauses + pr.activity)
	f := catalogFit{sysTokens: sysTokens, window: window, keep: keep, lastUsed: lastUsed, since: since, now: time.Now()}
	sent, fitHeld, over := f.fit(pr.allTools)
	held = append(held, fitHeld...)
	if len(held) == 0 {
		return
	}
	if t.deferredAuthoringDefs == nil {
		t.deferredAuthoringDefs = map[string]AgentToolDef{}
		t.deferredAuthoringLoaded = map[string]bool{}
	}
	var index strings.Builder
	for _, td := range held {
		t.deferredAuthoringDefs[td.Tool.Name] = td
		index.WriteString(deferredIndexLine(td))
	}
	pr.allTools = sent
	pr.sys += header + index.String()
	if len(fitHeld) == 0 {
		return
	}
	names := make([]string, 0, len(fitHeld))
	for _, td := range fitHeld {
		names = append(names, td.Tool.Name)
	}
	note := ""
	if over > 0 {
		note = fmt.Sprintf("; still ~%d tokens over, the system prompt is the bulk", over)
	}
	tight := ""
	if f.tight() {
		tight = fmt.Sprintf(", unused ones to %d%%", tightCatalogShare)
	}
	Log("[orchestrate.tools] agent=%s: catalog fitted to a %d-token window%s: %d tool(s) held back behind load_tool, unused then largest first: %v%s",
		t.agent.ID, window, tight, len(fitHeld), names, note)
}

// recordLightKeep is what a record conversation sends in full: what every turn
// keeps, the light set, the record's own tool, the host's own tools (the
// proposal), and any tool
// already used in this conversation, so a tool Builder loaded to try a step is
// still there on the next message instead of costing another load.
func (t *chatTurn) recordLightKeep(keep func(string) bool) func(string) bool {
	host := map[string]bool{}
	for _, td := range t.appTools {
		host[td.Tool.Name] = true
	}
	used := map[string]bool{}
	if t.session != nil {
		used = toolsUsedInSession(t.udb, t.agent.ID, t.session.ID)
	}
	return func(name string) bool {
		return keep(name) || recordLightTools[name] || name == t.recordKind || host[name] || used[name]
	}
}

// recordLightSplit returns the tools to send and the tools to hold back, in
// the catalog's own order.
func recordLightSplit(tools []AgentToolDef, keep func(string) bool) (sent, held []AgentToolDef) {
	for _, td := range tools {
		if keep(td.Tool.Name) {
			sent = append(sent, td)
		} else {
			held = append(held, td)
		}
	}
	return sent, held
}
