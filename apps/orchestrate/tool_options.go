package orchestrate

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/textutil"
	"github.com/cmcoffee/gohort/core/toolcat"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/gohort/tools/temptool"
)

// availableWorkerToolOptions returns the worker tool catalog as
// SelectOptions for the Tools modal in the agent editor / chat
// toolbar.
//
// Sources merged:
//
//  1. Globally-registered ChatTools minus BlockedTools, filtered to
//     capabilities {Read, Network}.
//  2. The given user's persistent temp tools — surfaces user-defined
//     tools (vapi-style API wrappers, scripts, etc.) so admin groups
//     that include them produce visible section headers in the modal.
//     Empty user → no temp tools surfaced (e.g. unauthenticated
//     preview path).
//
// keep_going is dropped because the agent loop auto-loads it; users
// shouldn't have to remember to enable it, and unchecking it would
// just silently get re-added.
//
// Sorting: capability buckets first (Network, Network+Read, Read,
// Other), then toolbox sections alphabetically. Within each section,
// tools sort by name. Tied priority breaks on group name so distinct
// toolbox sections never interleave.
// frameworkInfrastructureTools lists names of tools the framework
// auto-includes turn-bound (knowledge_save / store_fact / etc.)
// that aren't tagged via the FrameworkTool interface — typically
// because they're per-turn closures built by chatTurn rather than
// global registry entries. Most of these aren't in
// RegisteredChatTools() at all, so the picker doesn't see them
// anyway; this map is defense in depth for the few that ARE
// globally registered but framework-managed via different paths.
//
// New framework tools should implement the FrameworkTool
// interface (IsFrameworkTool() bool) rather than being added
// here — that hides them from every picker in one shot.
var frameworkInfrastructureTools = map[string]bool{
	"knowledge_save":     true,
	"knowledge_search":   true,
	"forget_knowledge":   true,
	"store_fact":         true,
	"forget_fact":        true,
	"list_facts":         true,
	"agents":             true,
	"present_build_plan": true,
	"mark_step_done":     true,
}

// frameworkUtilityTools are pure, deterministic, side-effect-free helpers
// (CapRead) the framework keeps ALWAYS-ON for every agent — arithmetic,
// date math, timezone conversion. There's no reason to ever withhold them
// (and the calculator in particular guards against the LLM's unreliable
// mental math), so they're force-included into the catalog (see runner.go,
// next to workspace) and hidden from the curation UI / default pool — the
// admin never manages them, but the model always has them. Keep this set to
// genuinely pure utilities; anything touching network/state stays curated.
var frameworkUtilityTools = []string{"calculate", "date_math", "time_in_zone", "parse_xml"}

// supersededWorkerTools are standalone registered tools whose function is
// fully covered by a grouped tool, so showing both just bloats the schema
// and invites LLM oscillation between near-duplicates. find_video /
// view_video / download_video / transcribe are all subsumed by the
// `video` action-grouped tool (find | download | view | transcribe |
// transcode). They stay REGISTERED — phantom (its own surface) and any
// agent that explicitly allowlists one keep working — but are dropped
// from orchestrate's default pool + curation picker so a default-pool
// agent sees one `video` tool instead of five near-duplicates.
var supersededWorkerTools = []string{
	// video family → the `video` grouped tool
	"find_video", "view_video", "download_video", "transcribe",
	// image family → the `image` grouped tool
	"find_image", "fetch_image", "generate_image",
}

// isSupersededWorkerTool covers the fixed list above plus the per-connector
// image backends, which can't be listed statically — every image backend
// connector materializes its own generate_image_<name> tool, and `image` now
// reaches all of them through its `backend` param. Ten connectors used to mean
// ten near-identical tools in the picker.
//
// They stay REGISTERED and grantable: an agent already allowlisted onto one
// specific backend keeps exactly that access, which is what makes the collapse
// non-breaking. This only drops them from the default pool and the picker.
func isSupersededWorkerTool(name string) bool {
	return slices.Contains(supersededWorkerTools, name) ||
		strings.HasPrefix(name, RestImageToolPrefix)
}

func availableWorkerToolOptions(user string) []ui.SelectOption {
	// AuthDB is a hook the binary installs at start-up, so it is nil
	// wherever this app is exercised without one. Every other caller in
	// core nil-checks it and this function did not, which turned "list
	// the names a phase could legitimately name" into a segfault the
	// moment anything but the web editor asked. Both uses below are
	// ADDITIONS to the registered tools gathered here — the shared
	// temp-tool pool, and the group labels — so a nil store degrades to
	// a shorter, plainer list rather than a wrong one.
	var authDB Database
	if AuthDB != nil {
		authDB = AuthDB()
	}

	pool := FilterChatTools(BlockedTools)
	defs := make([]AgentToolDef, 0, len(pool))
	// The framework's own tools that reach outside: what Private mode
	// takes away, so the heading and the switch name the same set.
	builtinNet := map[string]bool{}
	for _, t := range pool {
		// Framework-tagged tools hide via the interface — single
		// source of truth across every picker in the codebase.
		if IsFrameworkTool(t) {
			continue
		}
		if frameworkInfrastructureTools[t.Name()] {
			continue
		}
		if slices.Contains(frameworkUtilityTools, t.Name()) {
			continue // always-on utilities — never curated, hidden from the picker + default pool
		}
		if isSupersededWorkerTool(t.Name()) {
			continue // covered by a grouped tool (image/video) — registered but out of the default pool
		}
		// Offered right now under other names (an MCP server's tools, one
		// way or the other as it is set): the picker shows the shape that is.
		if rt, ok := t.(RedirectedTool); ok && len(rt.RedirectTo(nil)) > 0 {
			continue
		}
		if privateDrops(t) {
			builtinNet[t.Name()] = true
		}
		defs = append(defs, ChatToolToAgentToolDefWithSession(t, nil))
	}
	// Research sources offered to agents, each a tool of its own, under
	// their own heading: in the default set, and taken off like any tool.
	defs = append(defs, ResearchSourceTools(nil)...)
	defs = FilterToolsByCaps(defs, []Capability{CapRead, CapNetwork})

	// Surface this user's persistent temp tools too — admin groups
	// often target these (vapi wrappers, etc.) and the modal needs
	// to see them for the group's section header to appear. Caps
	// gating doesn't apply here (these are admin-approved tools the
	// user already has access to at runtime).
	if user != "" {
		// Shared rows only — agent-scoped rows belong to specific agents' kits
		// and must not surface as user-wide picker options.
		for _, p := range SharedUserTools(authDB, user) {
			// Carry the tool's self-declared Category so it groups under that
			// header; default the user's OWN Builder-authored tools to a clear
			// "My Tools" group instead of the generic "Other" bucket, where they
			// were easy to miss when enabling them on an agent.
			cat, _ := toolcat.Of(user, p.Tool) // theirs, else the one it was filed under
			if cat == "" {
				cat = "My Tools"
			}
			defs = append(defs, AgentToolDef{
				Tool: Tool{
					Name:        p.Tool.Name,
					Description: p.Tool.Description,
					Category:    cat,
				},
			})
		}
		// Tools they added from the catalog (Extensions) for all their agents.
		// The runtime loads them like their own (runner_toolsession.go), but
		// they live apart from the pool above, so the Tools menu never listed
		// one: an agent with a list of its own could never be given it, and
		// one on the default set used it without it being shown. Their own
		// tool of the same name wins, as it does at runtime; a tool narrowed
		// to some agents stays out of a list every agent shares, as their own
		// agent-scoped tools do.
		ownNames := map[string]bool{}
		for _, d := range defs {
			ownNames[d.Tool.Name] = true
		}
		for _, p := range AdoptedToolsFor(authDB, user) {
			if len(p.ScopeAgents) > 0 || ownNames[p.Tool.Name] {
				continue
			}
			cat, _ := toolcat.Of(user, p.Tool)
			if cat == "" {
				cat = "Added tools"
			}
			ownNames[p.Tool.Name] = true
			defs = append(defs, AgentToolDef{
				Tool: Tool{
					Name:        p.Tool.Name,
					Description: p.Tool.Description,
					Category:    cat,
				},
			})
		}
		// What their apps offer beyond their pages (an action, a data source
		// or a pipeline marked expose), under each app's name. Here and not
		// in the default pool (the user-less list): an action writes, so an
		// agent gets one only when it is ticked.
		if AppToolsFor != nil {
			for _, d := range AppToolsFor(nil, user) {
				if ownNames[d.Tool.Name] {
					continue
				}
				ownNames[d.Tool.Name] = true
				defs = append(defs, AgentToolDef{Tool: Tool{Name: d.Tool.Name, Description: d.Tool.Description, Category: d.Tool.Category}})
			}
		}
		// Client-bridge tools (from_client_*) are NOT surfaced here.
		// The runtime includes them in the catalog of every chat-page
		// send once the user has registered a desktop (see
		// LocalToolsForUser + resolveWorkerTools), and each refuses to
		// run unless the message came from the desktop app (desktopOnly).
		// A per-agent checkbox here would create a confusing UX: the LLM
		// would see the tool in the catalog regardless of the toggle
		// state. If a user wants to disable the bridge surface entirely,
		// they close gohort-desktop; per-tool gating belongs on the
		// desktop side (the approval modal).
	}

	// Use group membership to drive the section header so admins see
	// toolbox organization without losing per-tool toggle granularity.
	// A tool in agent_management_toolbox shows up under the "Agent
	// Management" header; tools in no group fall back to their
	// capability label ("Network", "Read", ...).
	memberToGroup := map[string]string{}
	for _, g := range LoadToolGroups(authDB) {
		for _, m := range g.Members {
			if _, already := memberToGroup[m]; already {
				continue // first group wins on overlap
			}
			memberToGroup[m] = g.Name
		}
	}

	opts := make([]ui.SelectOption, 0, len(defs))
	for _, d := range defs {
		if d.Tool.Name == "keep_going" {
			continue
		}
		// Grouping precedence: the category the tool CLAIMS for itself wins
		// (self-declared, ownership-scoped), then Built-In Network for the
		// framework's own tools that reach outside, then the legacy
		// ToolGroup.Members mapping (admin-curated), then the capability
		// label as a last resort.
		group := capGroupLabel(d.Tool.Caps)
		if gName, ok := memberToGroup[d.Tool.Name]; ok {
			group = gName
		}
		if builtinNet[d.Tool.Name] {
			group = builtinNetworkGroup
		}
		if d.Tool.Category != "" {
			group = d.Tool.Category
		}
		opts = append(opts, ui.SelectOption{
			Value: d.Tool.Name,
			Label: d.Tool.Name,
			Help:  firstLine(d.Tool.Description),
			Group: group,
		})
	}
	sort.Slice(opts, func(i, j int) bool {
		if opts[i].Group != opts[j].Group {
			oi := capGroupOrder(opts[i].Group)
			oj := capGroupOrder(opts[j].Group)
			if oi != oj {
				return oi < oj
			}
			// Same priority bucket (e.g. multiple toolbox names all
			// returning the same constant) — break the tie by group
			// name so the comparator obeys strict ordering. Without
			// this, sort.Slice sees equal priority for distinct group
			// strings and interleaves the rows.
			return opts[i].Group < opts[j].Group
		}
		return opts[i].Value < opts[j].Value
	})
	return opts
}

// availableWorkerToolNames returns just the names from the default
// pool — REGISTERED ChatTool names only, excluding persistent temp
// tools (which the modal displays via availableWorkerToolOptions but
// which the runner must NOT route through GetAgentToolsWithSession,
// since that lookup only knows about registered tools). Temp tools
// reach the runner separately, via temptool.BuildAgentToolDefs in
// runPlan/runWorkerStep. Passing user="" skips the temp-tool merge
// the options function would do — we don't want those names here.
func availableWorkerToolNames() []string {
	// Pass user="" so the options builder skips the temp-tool merge.
	// The result is purely the registered ChatTool surface filtered
	// by caps + blocklist, which is exactly what the runner's
	// AllowedTools intersection should match against.
	opts := availableWorkerToolOptions("")
	names := make([]string, 0, len(opts))
	for _, o := range opts {
		names = append(names, o.Value)
	}
	return names
}

// internetWorkerToolNames returns the names of worker tools that
// Private mode takes away, by the test it uses itself (privateDrops:
// the network capability or the older InternetTool flag, less a grouped
// tool it keeps with its network actions withheld). Reading the flag
// alone missed a tool that declares only the capability, so the count
// kept a tool the turn then dropped. Used by
// the chat page to ship a small filter list
// to the browser so the Tools button count can subtract these when
// Private mode is enabled — matching the runtime filter the agent
// loop applies in private mode (see resolveWorkerTools in runner.go).
func internetWorkerToolNames() []string {
	pool := FilterChatTools(BlockedTools)
	var out []string
	for _, t := range pool {
		if privateDrops(t) {
			out = append(out, t.Name())
		}
	}
	sort.Strings(out)
	return out
}

// capGroupLabel maps a tool's capability set to a human-readable
// checklist group header. Tools with no caps fall under "Other" so
// they don't get silently bucketed with Network tools.
func capGroupLabel(caps []Capability) string {
	hasRead, hasNet := false, false
	for _, c := range caps {
		switch c {
		case CapRead:
			hasRead = true
		case CapNetwork:
			hasNet = true
		}
	}
	switch {
	case hasNet && hasRead:
		return "Network + Read"
	case hasNet:
		return "Network"
	case hasRead:
		return "Read"
	default:
		return "Other"
	}
}

// builtinNetworkGroup is the heading for the framework's own tools that
// reach outside this deployment (web search, fetching, the browser, images
// and video): exactly those Private mode takes away. First in the list, and
// apart from the "Network" heading an owner's own network tools keep, so
// what gohort itself reaches is always plain.
const builtinNetworkGroup = "Built-In Network"

// capGroupOrder sorts section headers in the checklist. Built-In Network
// comes first, then the capability groups in their familiar order
// (Network, Network+Read, Read, Other); anything else — i.e. a toolbox
// display name — sorts alphabetically below them by returning a high
// constant. Toolbox sections then cluster together, ordered by name within
// the alpha-sort below.
func capGroupOrder(g string) int {
	switch g {
	case builtinNetworkGroup:
		return -1
	case "Network":
		return 0
	case "Network + Read":
		return 1
	case "Read":
		return 2
	case "Other":
		return 3
	default:
		// Toolbox display name — sort after the capability groups.
		return 100
	}
}

// firstLine returns the first non-empty line of s, clipped to keep
// the checklist help text scannable. Tool descriptions sometimes run
// for paragraphs — we only want the lede.
func firstLine(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		ln = textutil.Clip(ln, 140)
		return ln
	}
	return ""
}

// buildAttachedSourceToolDefs mints the per-source tools for every reference
// source attached to this agent.
//
// Mirrors buildAttachedPipelineToolDefs: curated by the owner, small in number,
// so the tools go in directly rather than behind a lazy load_tool. Resolution
// runs through core.ReferenceItemTools, the same call the writer apps make, so
// an agent and a guide asking the same system a question get identical tools
// rather than two implementations that drift.
//
// A selection whose source is no longer registered — the app was removed, the
// item deleted — contributes nothing and is logged rather than erroring the
// turn: an agent that cannot start because one of five attachments went missing
// is worse than one that runs with four.
//
// sess is the turn's session and is passed straight through: a source
// whose tools dispatch their own sub-run (servitor's investigate_<system>)
// roots it on sess.Context(), so stopping this turn stops the work it sent
// out. Without it the sub-run is detached and a cancel reaches the agent
// but not the investigation it started.
func (t *chatTurn) buildAttachedSourceToolDefs(sess *ToolSession) []AgentToolDef {
	if t == nil || len(t.agent.AttachedSources) == 0 {
		return nil
	}
	// On a pooled agent, what this run reports to a Source that takes
	// findings goes to the owner's, as its findings go to the owner's copy.
	if sess != nil {
		sess.FindingsTo = t.poolOwner()
	}
	return attachedSourceToolDefs(sess, t.user, t.agent, &sourceToolNotes{clock: t.prep, empty: func(kind, item string) {
		// A BREADCRUMB, not just a server log. The attachment is a
		// frozen {kind, item_id}; when that id stops resolving — the
		// item was removed, unshared, or re-created on the far side of
		// a peer — ItemTools returns nil by contract and the agent
		// simply has no investigate_/search_ tool for it. Nothing said
		// so anywhere the person could see, so the tool "vanished" and
		// the only cure anybody found was detach-and-reattach, which
		// rewrites the id.
		t.turnDiag("attached_source_empty", "the attached source "+kind+"/"+item+
			" gave this turn no tools: it was removed, is no longer shared, or was re-created with a "+
			"different id on the far side. Detach and re-attach it (Configure → Sources) to point at "+
			"what is there now.")
	}, withheld: func(kind, item string, names []string) {
		// A breadcrumb for a drop nothing else recorded: a store's mapped
		// commands kept from an agent its owner meant to have them, with
		// the agent told by the store's own listing that they were its to
		// run. Not a fault: the switch is the person's, so a note.
		t.turnDiag("source_writes_off", "the attached source "+kind+"/"+item+" has tools that make changes ("+
			strings.Join(names, ", ")+") that this agent does not get: Can make changes is off for it in "+
			"Configure → Sources. Turn it on to give the agent them.")
	}})
}

// sourceToolNotes is what attachedSourceToolDefs reports about an agent's
// Sources as it builds their tools: an attachment that resolved to nothing,
// and the tools that make changes an attachment's switch kept out. Either may
// be nil.
type sourceToolNotes struct {
	// clock is the turn's prep clock, which each Source is timed on as a step
	// of its own; nil times them all the same, for the log alone.
	clock    *prepClock
	empty    func(kind, item string)
	withheld func(kind, item string, names []string)
}

// attachedSourceToolDefs is the tools an agent's Sources contribute, for any
// run of it: a chat turn, and the runs that build their catalog themselves (a
// scheduled fire, a delegation, a monitor wake, an inline dispatch), which
// had none of them, so an agent whose Sources answered in chat had nothing to
// ask them with on a schedule. notes, when set, hears of a Source that
// resolved to nothing and of tools a Source's switch withheld.
func attachedSourceToolDefs(sess *ToolSession, user string, a AgentRecord, notes *sourceToolNotes) []AgentToolDef {
	var out []AgentToolDef
	seen := map[string]bool{}
	for _, ref := range a.AttachedSources {
		kind, item := strings.TrimSpace(ref.Kind), strings.TrimSpace(ref.ItemID)
		if kind == "" || item == "" {
			continue
		}
		// Each Source timed on its own: fifty tools from one agent's Sources
		// is one line saying how long they all took, and when that was four
		// seconds nothing said which Source the four seconds were.
		var clock *prepClock
		if notes != nil {
			clock = notes.clock
		}
		endSource := clock.step("source " + kind + "/" + item + " for agent=" + a.ID)
		// Tools that make changes only when the attachment allows them.
		all := ReferenceItemToolsWithSession(sess, user, kind, item)
		endSource()
		defs := sourceToolsFor(ref, all)
		if len(defs) < len(all) && notes != nil && notes.withheld != nil {
			var names []string
			for _, d := range sourceWriteTools(all) {
				names = append(names, d.Tool.Name)
			}
			notes.withheld(kind, item, names)
		}
		if len(defs) == 0 {
			Log("[orchestrate.tools] agent=%s: attached source %s/%s resolved to no tools (removed or no longer shared?)",
				a.ID, kind, item)
			if notes != nil && notes.empty != nil {
				notes.empty(kind, item)
			}
			continue
		}
		for _, d := range defs {
			// Two attachments can mint the same tool name — the same system
			// attached twice, or two items whose names slug identically. First
			// wins, because the alternative is a catalog with a duplicate name
			// where which one runs is undefined.
			if seen[d.Tool.Name] {
				continue
			}
			seen[d.Tool.Name] = true
			out = append(out, d)
		}
	}
	return out
}

// withSourceTools appends an agent's Sources' tools to a catalog a run built
// itself, skipping any name already in it.
func withSourceTools(tools []AgentToolDef, sess *ToolSession, user string, a AgentRecord) []AgentToolDef {
	have := map[string]bool{}
	for _, d := range tools {
		have[d.Tool.Name] = true
	}
	for _, d := range attachedSourceToolDefs(sess, user, a, nil) {
		if !have[d.Tool.Name] {
			have[d.Tool.Name] = true
			tools = append(tools, d)
		}
	}
	return tools
}

// referenceSelectionsFromArgs parses the "<kind>:<item_id>" strings the agent
// CRUD tools accept into selections.
//
// A flat string list rather than an array of objects because that is the shape
// models reliably produce, and the id half can itself contain colons (a UUID
// will not, a future kind's id might), so the split is on the FIRST colon only.
// Anything without a colon is dropped rather than guessed at: inventing a kind
// would attach the agent to a source nobody chose.
func referenceSelectionsFromArgs(args map[string]any, key string) []ReferenceSelection {
	var out []ReferenceSelection
	seen := map[string]bool{}
	for _, raw := range stringSliceFromArgs(args, key) {
		kind, item, found := strings.Cut(strings.TrimSpace(raw), ":")
		kind, item = strings.TrimSpace(kind), strings.TrimSpace(item)
		if !found || kind == "" || item == "" {
			Log("[orchestrate.agents] ignoring attached source %q, expected \"<kind>:<item_id>\"", raw)
			continue
		}
		if seen[kind+":"+item] {
			continue
		}
		seen[kind+":"+item] = true
		out = append(out, ReferenceSelection{Kind: kind, ItemID: item})
	}
	return out
}

// listReferenceSourcesToolDef lets the Builder discover what an agent can be
// attached to. Without it, attached_sources is a parameter whose valid values
// are undiscoverable — the Builder would have to be told the ids by the user,
// which defeats the point of it doing the wiring.
func listReferenceSourcesToolDef(user string) AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name: "list_reference_sources",
			Description: "List the cross-app knowledge sources an agent can be attached to (attached_sources): servitor systems, evidence bundles, tool-backed services, whole servitor workspaces, registered file-store folders, connected document spaces. " +
				"Returns each source's kind and its items with ids, ready to pass as \"<kind>:<item_id>\". " +
				"Attaching one gives the agent named tools for it, shaped by the source: instant search over what has already been gathered, its recorded facts and a live read-only investigation for a system; list/search/read for a folder of files. No arguments.",
		},
		Handler: func(context.Context, map[string]any) (string, error) { return renderReferenceSources(user), nil },
	}
}

// renderReferenceSources is the tool body, split out so it is testable without a
// session.
func renderReferenceSources(user string) string {
	return formatReferenceSources(user, ReferenceGroups(user))
}

// formatReferenceSources is the listing of groups, apart from where they come
// from: the registry is the whole process's, so a test of the empty listing
// cannot rely on it being empty.
func formatReferenceSources(user string, groups []ReferenceGroup) string {
	if len(groups) == 0 {
		return "No reference sources are available to this user. Servitor systems appear once one is added; file stores once an admin registers a folder (and the user is allowed to reach it); document spaces once connected."
	}
	var b strings.Builder
	b.WriteString("Attachable reference sources. Pass these as attached_sources entries in the form \"<kind>:<item_id>\":\n\n")
	for _, g := range groups {
		fmt.Fprintf(&b, "## %s (kind: %s)\n", g.Label, g.Kind)
		for _, it := range g.Items {
			// The item's description with the tools it mints, the ones that
			// make changes named apart: they need the person's Can make
			// changes, which an attachment made here does not have.
			fmt.Fprintf(&b, "- %s:%s, %s", g.Kind, it.ID, it.Name)
			if d := refPickerDesc(it, pickerTools(user, g.Kind, it.ID)); d != "" {
				fmt.Fprintf(&b, " (%s)", d)
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// attachedSourceToolOptions lists the tools an attached reference source
// contributes, as options a phase's / stage's Tools list may name.
//
// These names exist NOWHERE in availableWorkerToolOptions: an attached
// source's tools are minted per agent at turn time (see
// buildAttachedSourceToolDefs) and are in no global registry, so every
// picker that offers "the tools a step may name" was offering a catalog
// that omitted them — while the runtime filter those lists feed
// (narrowCatalog) ran against a catalog that HAS them. A phase that named
// any tool therefore stripped every attached source from the turn, and
// the author had no way to put them back: the name they needed was not
// on the list they were ticking.
//
// Reported live: an agent attached to a file store, standing in a phase
// with a Tools list, said its "Diagnostic logs" tools were not in its
// catalog — correctly, and for a reason no surface stated.
//
// Grouped by source label, and the ITEM is named in the help rather than
// the group, because two stores mint three tools each and what the author
// needs to see is which store a name belongs to.
//
// Offered whether or not any given agent is attached to the item: a
// machine is portable and is edited without an agent in hand, and the
// runtime narrowing is a name match either way. An unattached name simply
// matches nothing, which is the same cost as any other unticked box.
func attachedSourceToolOptions(user string) []ui.SelectOption {
	if strings.TrimSpace(user) == "" {
		return nil
	}
	var out []ui.SelectOption
	seen := map[string]bool{}
	for _, g := range ReferenceGroups(user) {
		for _, it := range g.Items {
			for _, td := range pickerTools(user, g.Kind, it.ID) {
				name := td.Tool.Name
				if name == "" || seen[name] {
					continue
				}
				seen[name] = true
				// Grouped per ITEM, not per source kind. One header for
				// "File stores" puts three stores' nine tools in one
				// undifferentiated run, and which store a name belongs to
				// is the only thing the author is actually choosing by.
				out = append(out, ui.SelectOption{
					Value: name, Label: name,
					Group: g.Label + " - " + chFirst(it.Name, it.ID),
					Help:  firstLine(td.Tool.Description),
				})
			}
		}
	}
	return out
}

// approvableToolOptions is the pool worth PRE-APPROVING: the tools that would
// otherwise stop and ask.
//
// Read-only tools never prompt, so listing one grants nothing and reads as
// though it did. Filtering them out is not tidiness — it is the difference
// between a list of decisions somebody made and a list that also contains
// seven that had no effect.
//
// A tool declaring NO capabilities stays in. The point of this list is
// unattended execution, and "nobody classified it" is not evidence that it is
// safe to run at 3am without asking.
func approvableToolOptions(user string) []ui.SelectOption {
	caps, _ := toolCapIndex(user)
	var out []ui.SelectOption
	for _, o := range availableWorkerToolOptions(user) {
		if cs, known := caps[o.Value]; known && capsAreReadOnly(cs) {
			continue
		}
		out = append(out, o)
	}
	return out
}

// keepUnofferedValues appends an option for every stored value the offered
// list does not carry, so a checklist cannot silently drop what it cannot
// show. The broken-dependency posture, in the one place all the checklists
// share: keep it, label it, and let somebody untick it on purpose.
func keepUnofferedValues(offered []ui.SelectOption, current []string, group, help string) []ui.SelectOption {
	known := make(map[string]bool, len(offered))
	for _, o := range offered {
		known[o.Value] = true
	}
	out := offered
	for _, name := range current {
		if name = strings.TrimSpace(name); name == "" || known[name] {
			continue
		}
		known[name] = true
		out = append(out[:len(out):len(out)], ui.SelectOption{
			Value: name, Label: name, Group: group, Help: help,
		})
	}
	return out
}

// phaseToolOptions is the pool a PHASE or a pipeline STAGE may narrow to:
// the worker catalog plus what this user's attached sources mint.
//
// Distinct from availableWorkerToolOptions, which the AGENT editor uses.
// The two lists answer different questions: the agent's list decides what
// the agent CARRIES (attached sources are chosen in the Sources picker,
// not there), while a phase's list decides what it may REACH out of
// whatever the turn assembled — and that assembly includes its sources.
func phaseToolOptions(user string) []ui.SelectOption {
	out := append(availableWorkerToolOptions(user), attachedSourceToolOptions(user)...)
	return append(out, frameworkPhaseToolOptions()...)
}

// frameworkPhaseToolOptions are the framework-injected tools a phase or stage
// must be able to NAME.
//
// They belong here for exactly the reason attached-source tools do, and the
// reason they are absent from the agent editor is the same one in reverse. The
// agent's list decides what it CARRIES, and a framework tool is not carried —
// it arrives because a condition about the agent holds, so ticking it there
// would be a control that does nothing. A phase's list decides what it may
// REACH out of what the turn assembled, and the turn assembled these. A phase
// with a tool list drops every one it does not name.
//
// Which left an author with no way out: the phase prompt says "call
// knowledge_search FIRST", the narrowing removes it, the picker does not offer
// it, and typing the name by hand got it reported as a tool that does not exist
// (knownAgentToolNames is built from this same list). Three surfaces agreeing
// that a real, working tool was not real.
//
// The control plane is excluded: change_phase, plan_set and the rest survive
// narrowing whatever a phase names, so offering them would be a tick that
// changes nothing.
func frameworkPhaseToolOptions() []ui.SelectOption {
	var out []ui.SelectOption
	for _, name := range frameworkAlwaysOnToolNames() {
		if machineControlTools[name] {
			continue
		}
		out = append(out, ui.SelectOption{
			Value: name,
			Label: name,
			Group: "Framework (provided automatically)",
			Help: "Provided by the framework rather than by the agent's tool list: it arrives when the condition behind it holds " +
				"(a corpus attached, for knowledge_search / fetch_knowledge_doc). A step that names ANY tools drops the ones it does not name, " +
				"including this one, so tick it here if this step's prompt calls for it.",
		})
	}
	return out
}

// narrowableActionOptions lists the grouped-tool sub-actions worth switching
// off one at a time, as "tool/action".
//
// Only the ones that DO something. A grouped tool's read actions are the
// reason it was granted, and a list that offers to withhold workspace/ls
// alongside workspace/run is a longer list answering the same question worse.
// The predicate is the action's own capabilities, so a tool added later is
// covered without touching this.
//
// After them, every action of the toolboxes this agent has: its owner's
// pool and the agent's own. All of them, each marked as one that reads or
// writes (temptool.ActionWrites), since a toolbox's reads are what the owner
// wrote it for and a noisy one is theirs to take away.
func narrowableActionOptions(udb Database, user string, agent AgentRecord) []ui.SelectOption {
	var out []ui.SelectOption
	for _, ct := range FilterChatTools(BlockedTools) {
		g, ok := ct.(*GroupedTool)
		if !ok || IsFrameworkTool(ct) && g.Name() != "workspace" {
			// Framework tools are hidden from every picker EXCEPT workspace,
			// which is the one an owner most wants to narrow: it is always on,
			// it is never in the allowlist, and its run action is the only
			// shell some agents have.
			continue
		}
		caps := g.ActionCaps()
		for _, action := range g.ActionNames() {
			if capsAreReadOnly(caps[action]) {
				continue
			}
			out = append(out, ui.SelectOption{
				Value: g.Name() + "/" + action,
				Label: g.Name() + " - " + action,
				Group: "Sub-actions",
				Help:  actionHelpFor(g, action),
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Value < out[j].Value })
	return append(out, toolboxActionOptions(udb, user, agent)...)
}

// actionHelpFor is the action's own first sentence, trimmed to a row.
func actionHelpFor(g *GroupedTool, action string) string {
	a, ok := g.Action(action)
	if !ok {
		return ""
	}
	d := strings.TrimSpace(a.Description)
	if i := strings.IndexByte(d, '.'); i > 0 {
		d = d[:i+1]
	}
	return truncateObs(d, 140)
}

// toolboxActionOptions is one row per action of each toolbox the agent has,
// grouped by toolbox, writes marked.
func toolboxActionOptions(udb Database, user string, agent AgentRecord) []ui.SelectOption {
	var boxes []TempTool
	seen := map[string]bool{}
	add := func(tt TempTool) {
		if tt.Mode != TempToolModeToolbox || seen[tt.Name] {
			return
		}
		seen[tt.Name] = true
		boxes = append(boxes, tt)
	}
	for _, tt := range agent.Tools {
		add(tt) // the agent's own copy wins over a pool tool of the same name
	}
	if udb != nil && user != "" {
		for _, p := range LoadPersistentTempTools(udb, user) {
			add(p.Tool)
		}
	}
	sort.Slice(boxes, func(i, j int) bool { return boxes[i].Name < boxes[j].Name })
	var out []ui.SelectOption
	for _, tt := range boxes {
		for _, a := range tt.Actions {
			what := "reads"
			if temptool.ActionWrites(a) {
				what = "writes"
			}
			help := strings.TrimSpace(a.Description)
			if i := strings.IndexByte(help, '.'); i > 0 {
				help = help[:i+1]
			}
			out = append(out, ui.SelectOption{
				Value: tt.Name + "/" + a.Name,
				Label: tt.Name + " - " + a.Name + " (" + what + ")",
				Group: "Toolbox " + tt.Name,
				Help:  truncateObs(help, 140),
			})
		}
	}
	return out
}
