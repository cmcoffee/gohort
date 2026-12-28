package orchestrate

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/gohort/core/ui"
)

// handleChatPage renders the orchestrate chat surface — a single
// AgentLoopPanel with an Agent picker in the ExtraFields strip
// (mirroring servitor's appliance dropdown). Switching agents
// re-fetches the conversation list and scopes every send to the
// active agent. CRUD on the agent itself (edit / clone / delete /
// new) is exposed via toolbar actions that pivot off whatever the
// dropdown currently has selected.
func (T *OrchestrateApp) handleChatPage(w http.ResponseWriter, r *http.Request) {
	// Where a slow render actually goes.
	//
	// Reported at 2.3 SECONDS for a plain GET of this page, with no way to
	// tell which part of it — and reading the handler for a likely suspect is
	// how the last few investigations went wrong. Phases are timed and, when
	// the whole render is slow enough to notice, reported. Silent below the
	// threshold, so an ordinary load costs two clock reads and no log line.
	phases := newPhaseTimer()
	defer phases.report("chat page")

	user, udb, ok := RequireUser(w, r, T.DB)
	if !ok {
		return
	}
	phases.mark("auth")
	agents := listAgents(udb, user)
	phases.mark(fmt.Sprintf("list %d agents", len(agents)))
	c := &chatPage{T: T, w: w, r: r, phases: phases, user: user, agents: agents}
	if c.firstRun() {
		return
	}
	c.pickAgent()
	c.buildHead()
	c.takeBuilderBrief()
	c.hideEmptyActions()
	c.serve()
}

// chatPage is one render of the chat page: what each step of it works out,
// kept for the steps after it.
type chatPage struct {
	T      *OrchestrateApp
	w      http.ResponseWriter
	r      *http.Request
	phases *phaseTimer
	user   string
	agents []AgentRecord

	agentOpts         []ui.SelectOption
	cortexAgents      map[string]string
	subAgentsByParent map[string][]map[string]string
	defaultAgent      string
	headHTML          string
	builderBrief      string
	hiddenActions     map[string]bool
}

// firstRun sends a user with no agents of their own to the setup wizard,
// and reports whether it answered the request.
func (c *chatPage) firstRun() bool {
	// First-run setup: a user who owns no agents of their own is walked
	// into creating a personal assistant (agent/wizard first-run mode)
	// instead of landing on a picker of framework seeds, which are on
	// their way out of the user-facing list. Deep links (?agent= /
	// ?session=) bypass the redirect so a shared link still lands where
	// it points. The wizard's skip pill comes back here with
	// ?skip_first_run=1 — record the dismissal on the user record
	// (cross-device) and forward to the /agents directory when other
	// users' agents are shared with them, else fall through to the
	// normal surface.
	// Redirect targets are built from WebPrefix() rather than written
	// relative. The app is mounted with http.StripPrefix, so by the time a
	// handler runs, r.URL.Path has already lost the mount prefix — a relative
	// target like "agent/wizard" resolves against "/" and sends the browser to
	// the SERVER root, which 404s whenever the app is mounted anywhere but
	// root. It only ever worked in standalone mode, where the prefix is empty.
	// ("/agents" below is genuinely root-absolute: that is a different app.)
	q := c.r.URL.Query()
	if q.Get("skip_first_run") == "1" {
		AuthSetFirstRunDismissed(AuthDB(), c.user, true)
		if c.T.hasSharedReachableAgents(c.r, c.user) {
			http.Redirect(c.w, c.r, "/agents", http.StatusFound)
		} else {
			http.Redirect(c.w, c.r, c.T.WebPrefix()+"/", http.StatusFound)
		}
		return true
	}
	if needsFirstRunSetup(c.agents, c.user) && q.Get("agent") == "" && q.Get("session") == "" &&
		!AuthGetFirstRunDismissed(AuthDB(), c.user) {
		http.Redirect(c.w, c.r, c.T.WebPrefix()+"/agent/wizard?kind=assistant&first_run=1", http.StatusFound)
		return true
	}
	c.phases.mark("first-run checks")
	return false
}

// pickAgent builds the agent picker and chooses the agent it opens on.
func (c *chatPage) pickAgent() {
	// Load the user's visible agents into the picker. listAgents
	// already merges in-code seeds with any per-user shadows, so each
	// agent appears exactly once whether or not the user has tweaked
	// it. Built-ins (Builder, Chat, Research — in that explicit order)
	// at the top under the "Built-in" optgroup; everything else under
	// "Custom" sorted alphabetically. The "— select agent —"
	// placeholder is bare (no group) so it lands above both groups.
	c.agentOpts = []ui.SelectOption{
		{Value: "", Label: "(select agent)"},
	}
	// Grouped picker options (Built-in / Conversation Agents / Specialized
	// Agents / per-app) + the cortex-session and sub-agent maps. Built by the
	// shared agentPickerOptions so the client-side refreshAgentDropdown can
	// rebuild the SAME grouping from /api/agent-options instead of collapsing it
	// to Built-in/Custom after a Builder action. See agent_options.go.
	// pickerAgents drops the retired framework seeds (Builder stays) —
	// the same filter every picker surface applies.
	var grouped []ui.SelectOption
	grouped, c.cortexAgents, c.subAgentsByParent = agentPickerOptions(pickerAgents(c.agents))
	c.phases.mark("picker options")
	c.agentOpts = append(c.agentOpts, grouped...)

	// Default the dropdown to the requested agent if the URL carries
	// `?agent=<id>` AND the user can see it — used by the editor's
	// save-redirect so you land back on the agent you just edited.
	// With no deep link, the user's Default agent preference decides:
	// a specific agent, or (unset) the last-accessed cookie. When
	// neither resolves, fall back to the user's first OWN agent —
	// Builder (the one seed left in the picker) only when they have
	// nothing of their own yet.
	fallbackAgent := ""
	for _, opt := range c.agentOpts {
		if opt.Value == "" {
			continue
		}
		if !isSeedID(opt.Value) {
			fallbackAgent = opt.Value
			break
		}
		if fallbackAgent == "" {
			fallbackAgent = opt.Value
		}
	}
	c.defaultAgent = resolveDefaultAgent(c.r, c.user, fallbackAgent, c.agentOpts)
	c.phases.mark("resolve default agent")
	if a := c.r.URL.Query().Get("agent"); a != "" {
		for _, opt := range c.agentOpts {
			if opt.Value == a {
				c.defaultAgent = a
				break
			}
		}
	}
}

// buildHead is the page's head: the window globals its scripts read, and
// the scripts.
func (c *chatPage) buildHead() {
	// Embed the worker-tool catalog into the page so the Tools modal
	// can render checkboxes without an extra round-trip. Same source
	// the editor uses (availableWorkerToolOptions) — sorted by group
	// + name. Inline JSON is fine; the list is short (<50 entries).
	catalogJSON, _ := json.Marshal(availableWorkerToolOptions(c.user))
	c.phases.mark("worker tool catalog")
	// Parallel list of tool names that contact the network. The Tools
	// button label uses this to subtract network-capability tools from
	// the count when Private mode is enabled (which hides them at
	// runtime — see filteredWorkerTools in runner.go). Kept as a
	// separate JS var rather than a field on SelectOption so the
	// shared SelectOption type stays domain-agnostic.
	internetJSON, _ := json.Marshal(internetWorkerToolNames())
	// subAgentsByParent → JS map for the secondary picker. Empty map
	// (no sub-agents in the fleet) is fine — the JS hides the picker
	// when the selected parent has no children.
	subAgentsJSON, _ := json.Marshal(c.subAgentsByParent)
	// Sub-agents have no Scheduler or Channels of their own: their parent's
	// show them (agent_family.go).
	subAgentOfJSON, _ := json.Marshal(subAgentParentsFor(pickerAgents(c.agents)))
	cortexAgentsJSON, _ := json.Marshal(c.cortexAgents)
	// Every other agent's cortex is a RECORD: kept for the owner, not read by
	// the agent, pinned at the top of its sessions and opened read-only.
	recordAgentsJSON, _ := json.Marshal(recordAgentsFor(pickerAgents(c.agents), c.cortexAgents))
	c.phases.mark("marshal head json")
	c.headHTML = "<script>window.ORCH_TOOL_CATALOG = " + string(catalogJSON) +
		";\nwindow.ORCH_INTERNET_TOOLS = " + string(internetJSON) +
		";\nwindow.ORCH_SUB_AGENTS = " + string(subAgentsJSON) +
		";\nwindow.ORCH_SUB_AGENT_OF = " + string(subAgentOfJSON) +
		";\nwindow.ORCH_CHANNEL_AGENTS = " + string(cortexAgentsJSON) +
		";\nwindow.ORCH_RECORD_AGENTS = " + string(recordAgentsJSON) +
		";\nwindow.ORCH_PICTURE_DAYS = " + strconv.Itoa(int(TuneDuration(TunableImageReapDeliveredDays)/(24*time.Hour))) +
		";</script>\n<script>" + ArtifactClientJS + "</script>\n" + TranscribeRuntimeFlagScript() + media.ReadAloudScript() + media.DictationScript() + "\n" + IntakeFormHead + orchestrateWebAssets + reviewCallHead() + ReplyFlagsHead() + ReportCardHead + StepLinesHead + agentDeleteAskJS
	c.phases.mark("head html concat")
}

// takeBuilderBrief claims a brief sent to Builder, for the panel to send
// when it mounts.
func (c *chatPage) takeBuilderBrief() {
	// Builder handoff: a ?builder_brief=<id> deep-link (from the send_to_builder
	// tool or the toolbar "Send to Builder" button) carries a one-shot brief.
	// Read + consume it server-side and hand it to the chat panel as AutoSend,
	// so Builder receives it on mount through its own send path — no fragile
	// client-side fetch + DOM injection.
	if bid := strings.TrimSpace(c.r.URL.Query().Get("builder_brief")); bid != "" {
		if udb := UserDB(c.T.DB, c.user); udb != nil {
			var brief builderBriefRecord
			if udb.Get(builderBriefTable, bid, &brief) {
				udb.Unset(builderBriefTable, bid) // one-shot
				c.builderBrief = brief.Text
				// The Builder session this text arrives in claims these.
				stageBuilderTriage(udb, brief.Text, brief.Candidates)
			}
		}
	}
	c.phases.mark("builder brief")
}

// hideEmptyActions marks the toolbar entries that would open onto nothing.
func (c *chatPage) hideEmptyActions() {
	// A toolbar entry that opens onto nothing is worse than a missing
	// one: it reads as a broken feature, and every user who has never
	// registered a source would meet it that way. Sources is the only
	// Configure entry whose subject can be entirely absent — an agent
	// always has tools, memory, rules — so it is the only one that
	// hides. Computed once here; the picker itself still says what to
	// do when a source disappears while the modal is open.
	c.hiddenActions = map[string]bool{}
	// AnyReferenceSource, not len(ReferenceGroups(...)): the question is
	// whether there is anything to show, and building the whole catalog to
	// answer it made every source enumerate everything it owns on every page
	// render. Measured as the largest single cost in this handler.
	if !AnyReferenceSource(c.user) {
		c.hiddenActions["orchestrate_sources_modal"] = true
	}
	// Nobody to ask when everything you can open is yours. See
	// hasSomeoneElsesAgent: the toolbar is fixed at render and the agent is
	// picked afterwards, so this is per-user rather than per-agent.
	if !hasSomeoneElsesAgent(c.agents, c.user) {
		c.hiddenActions["orchestrate_ask_owner"] = true
	}
	c.phases.mark("reference check")
}

// serve assembles the page and writes it.
func (c *chatPage) serve() {
	// The three CALLS inside the page literal, hoisted so each is timed on its
	// own. A 340-line composite literal reads as data, and two of these reach
	// registries that walk every app and every machine — which is invisible at
	// the call site and was where thirteen seconds went.
	nav := HubNav("/orchestrate")
	c.phases.mark("hub nav")
	c.phases.mark("pre-literal")
	page := c.page(nav)
	c.phases.mark("assemble page")
	// Counted, because "render" includes writing the body to the client and
	// those are different problems with different fixes. A slow ASSEMBLE is
	// server work to optimize; a slow SERVE of a large body is a page that is
	// too big, and no amount of tuning the handler touches it.
	counted := &countingWriter{ResponseWriter: c.w}
	page.ServeHTTP(counted, c.r)
	c.phases.mark(fmt.Sprintf("serve %s", HumanSize(counted.n)))
}

// page is the chat page itself: one agent loop panel and its toolbar.
func (c *chatPage) page(nav []ui.NavLink) ui.Page {
	return ui.Page{
		Title:         "Agents",
		ShowTitle:     true,
		BackURL:       "/",
		MaxWidth:      "100%",
		ExtraHeadHTML: c.headHTML,
		// Top nav — the shared hub tabs, single-sourced from the WebApp registry
		// (each member app's HubTab()); Agents is marked active here. Adding a
		// member is one HubTab() method on that app, no change to this list.
		Nav: nav,
		Sections: []ui.Section{
			{
				NoChrome: true,
				Body: ui.AgentLoopPanel{
					// The agent (the picker's choice) named above its replies.
					NameReplies: true,
					// All session URLs carry {agent_id}; the runtime
					// substitutes it from the ExtraFields select value
					// every fetch. Sessions live in their agent's bucket
					// so switching the picker swaps the rail contents.
					ListURL:   "api/sessions?agent_id={agent_id}",
					LoadURL:   "api/sessions/{id}?agent_id={agent_id}",
					DeleteURL: "api/sessions/{id}?agent_id={agent_id}",
					// Channels rail section — its own region above Sessions with
					// add/edit/remove. {id} → channel id on delete; save upserts.
					ChannelsURL:    "api/channels?agent_id={agent_id}",
					DiagnosticsURL: "api/session-diag?agent={agent_id}&session={session}",
					// Phase pill — empty for every session not running a
					// machine, which is the default (docs/design/agent-machines.md).
					StatusURL:        "api/session-status?agent={agent_id}&session={session}",
					SuggestURL:       "api/session-suggest?agent={agent_id}&session={session}",
					ChannelSaveURL:   "api/channels?agent_id={agent_id}",
					ChannelDeleteURL: "api/channels?id={id}",
					// A sub-agent's channels are its parent's.
					ChannelsHideFlag: "ORCH_SUB_AGENT_OF",
					// Where a channel's messages come from, picked in its own
					// editor (docs/design/bridges-fold.md).
					ChannelSourcesURL: "api/channel-sources",
					ChannelChatsURL:   "api/channel-chats",
					// A picked chat's last few messages, so a number
					// can be told apart (channelChatPreview).
					ChannelChatPreviewURL: "api/channel-chat-preview",
					// The deployment's wake rules for new channels: a channel added
					// here opens with them, and "Reset to default" puts them back.
					DefaultGatekeeperRule: AuthGetChannelDefaultWakeRules(AuthDB()),
					TruncateURL:           "api/sessions/{id}?agent_id={agent_id}",
					// Per-turn scrub (✕ on each bubble) — replaces the separate
					// History view's row-delete; works on every thread, not just
					// the home thread. See docs/design/channel-model.md.
					MessageScrub:   true,
					RenameURL:      "api/sessions/rename?agent_id={agent_id}",
					MarkAllReadURL: "api/sessions/mark-all-read?agent_id={agent_id}",
					ListTitle:      "Sessions",
					// The agent's own conversations (over MCP, hand-offs,
					// pipeline steps), listed apart and read-only (threads.go).
					ThreadsURL: "api/threads?agent_id={agent_id}",
					NewLabel:   "New session",
					// Same chat-app layout the public /agents/ surface
					// uses: sessions rail extends full-height on the
					// left, topbar lives inside the chat pane (not
					// spanning the rail), action buttons sit on the
					// right of the topbar.
					ListPosition: "top",
					// Move the Agent picker into the rail (above the
					// session list). The rail's sessions are scoped to
					// the active agent, so the picker reads naturally
					// as a rail header rather than a topbar control.
					ExtraFieldsInSidebar: true,
					SendURL:              "api/send",
					CancelURL:            "api/cancel",
					ConfirmURL:           "api/confirm",
					InjectURL:            "api/inject",
					RedirectURL:          "api/redirect",
					// A note the agent never read goes on as the next
					// message; handleSend takes it from_notes.
					ResendUnreadNotes: true,
					// Lets an actionable card (credential setup, a config-change
					// approval) record that it was answered. Without it those
					// cards settle in the DOM only and replay with live buttons
					// on every reload, asking again for a decision already made.
					BlockResolveURL: "api/sessions/{id}/blocks/{block_id}/resolve?agent_id={agent_id}",
					// Enables the run-resume probe in the chat panel:
					// on session-load the runtime asks
					// api/runs/active?session_id=... and, if there's an
					// in-flight run, opens api/runs/<id>/stream to pick
					// up live where the prior client left off. See
					// runs.go / runs_http.go for the server contract.
					RunsURLBase:   "api/runs/",
					DeepLinkParam: "session",
					AutoSend:      c.builderBrief,
					LockActivity:  true,
					// Each tool call is a line in the conversation as it runs,
					// and the turn's list folds under the reply once it starts.
					ShowSteps:   true,
					EmptyText:   "Ask anything. The orchestrator plans the steps, the worker runs each one (tool calls appear inline), then the orchestrator replies.",
					Placeholder: "What do you want to do?",
					// Orchestrator-mode agents (the Operator) swap the session
					// list for this nav; normal agents ignore it entirely.
					// No "Channel" or "History" rows anymore (channel model — see
					// docs/design/channel-model.md): the home thread is just the pinned
					// session at the top of the list (open it to read it), and
					// per-turn scrubbing is the inline ✕ on each bubble (works on
					// every thread, not only the home thread). What remains is the
					// fleet-management views + the channel-wide actions.
					// The menu is grouped, because it answers two different
					// questions and used to answer them in one undifferentiated
					// list. Everything under "This agent" acts on or reports on
					// the agent whose topbar the menu is in; everything under
					// "Your fleet" is about all of them. Without the headings the
					// fleet entries read as the open agent's, since that is what
					// every other control in this topbar means.
					//
					// "Active now" is deliberately absent. The Monitor app's first
					// table reads the same endpoint on the same interval and also
					// covers app and pipeline activity, so a second copy here was
					// the lesser of two identical views.
					OrchestratorNav: append(chatAgentNav(), chatFleetNav()...),
					// core/ui is domain-agnostic: it reads the opt-in agent set
					// from the named window-global this app sets — an agentId→
					// pinned-session map — so it knows which agents get the nav
					// and what thread to pin each to, without hardcoding the id
					// scheme.
					AltNavFlag:      "ORCH_CHANNEL_AGENTS",
					AltPrimaryLabel: "Cortex",
					// Every agent has a cortex. One that does not read it
					// keeps it as a record: pinned, read-only, and said so.
					RecordNavFlag:    "ORCH_RECORD_AGENTS",
					RecordLabel:      "Cortex",
					RecordHint:       "record only: this agent does not read it",
					RecordLockedText: "This is the agent's cortex, a record of what reached it: messages, requests, scheduled runs, monitor fires. The agent does not read it. Start a new session to talk to it.",
					// Every cortex is read here, never written: it holds what
					// arrives (channels, scheduled runs, wakes) and the agent's
					// own notes. A session is where a person talks to the agent,
					// and one of an agent that reads its cortex sees it anyway.
					AltLocked:     true,
					AltLockedText: "This is the agent's cortex: what reached it (messages, scheduled runs, monitor fires) and its own notes. It reads it on every turn. Start a new session to talk to it.",
					// "+ New ▾" offers a clean-room session. Picking it opens a
					// fresh thread and arms incognito on the first send, so the
					// runner stamps the session as a clean room at creation: no
					// cortex standing context, no memory/facts carried in, and
					// nothing stored back. A creation-time choice, which is why
					// it lives here rather than in the per-turn Modes pills.
					NewVariants: []ui.NewSessionVariant{
						{
							Label:  "New incognito session",
							Title:  "Start a clean-room session: no cortex standing context and no memory/facts carried in, and nothing stored back. Set when the session is created.",
							Extras: map[string]any{"incognito": true},
						},
					},
					Markdown:    true,
					BulkSelect:  true,
					Attachments: true,
					ExtraFields: []ui.ChatField{
						{
							Name:        "agent_id",
							Label:       "Agent",
							Type:        "select",
							OptionPairs: c.agentOpts,
							// Defaults to the Chat seed normally; when the
							// editor's save-redirect carries `?agent=<id>`
							// we land on THAT agent instead so the user
							// stays where they were editing.
							Default: c.defaultAgent,
						},
					},
					Modes: chatModes(),
					// Incognito is NOT a live toggle — it's a creation-time
					// choice (it severs cortex standing context + memory for the
					// NEW session and stores nothing back). Presenting it as a
					// pill alongside Private/Fresh read as a current-thread
					// switch, which it never was. It now rides the rail's
					// "+ New ▾" menu, where it actually applies: picking it
					// opens a fresh session and arms incognito onto that
					// session's first send (the server stamps it at creation).
					// Edit stays a flat button (the one you reach for mid-chat);
					// everything else collapses into Agent / Configure / Session
					// overflow menus so the toolbar isn't a wall of 15 buttons.
					//
					// These three and the nav dropdowns (Manage / Fleet)
					// share one bar, so no name may appear in both — two buttons
					// reading alike with different contents behind them makes both
					// meaningless. This group is the agent RECORD: create it,
					// clone it, delete it. What the agent is DOING is Manage.
					Actions: pruneToolbar(c.hiddenActions, chatToolbar()),
				},
			},
		},
	}
}

// chatAgentNav is the orchestrator menu's entries about the agent in view.
func chatAgentNav() []ui.OrchestratorNavItem {
	return []ui.OrchestratorNavItem{
		// What this agent has been doing, in one read: how much it
		// has run, what it costs, what it has standing, and what
		// needs a person. Every figure is gathered through the same
		// helper the detailed pane below uses, so the summary and
		// the list it summarizes cannot disagree. Details opens the
		// same run record the Runs pane opens.
		{Label: "Overview", Menu: "Manage", AllAgents: true, Source: "api/console/overview", Layout: "cards",
			RowActions: []ui.OrchestratorRowAction{
				{Label: "Details", Method: "GET", URL: "api/console/run-detail", ShowResult: true, OnlyIf: "_run"},
				// The failure count was a dead end: it counts a week
				// while the list under "Needs attention" is capped at
				// three, so a bad week said nine and showed three. This
				// opens the Runs pane holding exactly what it counted —
				// carrying {agent} so the per-agent figure does not land
				// on the whole fleet's failures.
				{Label: "Show failures", View: "Fleet/Runs", Query: "status=failed&agent={agent}", Note: "Showing this agent's failed runs", OnlyIf: "_failed"},
			}},
		// ONE entry for everything that runs on a clock. It was three
		// — Enabled agents, Recurring tasks, Event monitors — which is
		// three lists to open before you know what an agent will do on
		// its own, and the honest answer to "aren't these the same
		// thing" is nearly yes: two are a clock and an agent, the third
		// is a clock and a condition.
		//
		// They stay three RECORDS, so the rows still differ (a mission,
		// a fire count, an interval) and each keeps its own actions. The
		// section headings say which is which; the server composes one
		// flag per action so a row shows only its own (see
		// console_scheduler.go), which is why the same label appears
		// several times below pointing at different endpoints.
		//
		// PINNED, not a menu entry. It was a button on the left before
		// the rail was retired, and the page it opens is the same one
		// either way — what changed was how many clicks it took to
		// reach the answer to "what will this thing do on its own",
		// which is a question asked far too often to live behind a
		// dropdown.
		//
		// The two creators ride along as VIEW actions rather than
		// separate menu items, so the button that adds a schedule sits
		// on the page that lists them.
		// Goals — every objective in flight, across all three
		// scheduling surfaces. Beside the Scheduler because it
		// lists the same records, and NOT pinned because it is a
		// question you go and ask rather than a queue you work.
		//
		// Read-only. Each of these rows is editable, resumable and
		// deletable one entry up; a second surface with its own
		// copies of those buttons would be a second set of rules
		// for the same record.
		{Label: "Goals", Menu: "Manage", Icon: "◎", AllAgents: true, Source: "api/console/goals", Layout: "cards",
			SearchPlaceholder: goalsSearchHint,
			Filters:           goalsFilters(),
			// The one action this page carries, and it does not
			// break the read-only rule above: that rule is about
			// the verbs that CHANGE a schedule, which stay where
			// the record lives. What a goal's runs have worked
			// out is the same question this page asks, one row
			// down, and this is the Scheduler's own action
			// rather than a copy of it.
			RowActions: []ui.OrchestratorRowAction{
				{Label: "View", Method: "client", URL: "orchestrate_view_task", OnlyIf: "_kind"},
			}},
		// Not on a sub-agent's page: its schedules are on its
		// parent's Scheduler, with the rest of the family.
		{Label: "Scheduler", Icon: "⏰", Pinned: true, AllAgents: true, HideFlag: "ORCH_SUB_AGENT_OF", Source: "api/console/scheduler", Layout: "cards", TitleField: "name", NoBadge: true, SectionFrames: true,
			// The count is of what needs attention, from a list built off the
			// records alone: never the whole Scheduler (scheduler_load_test.go).
			BadgeSource: "api/console/scheduler/attention", BadgeField: "_attention",
			SearchPlaceholder: schedulerSearchHint,
			Filters:           schedulerFilters(),
			ViewActions: []ui.OrchestratorRowAction{
				// One button for both kinds: the dialog asks what it should
				// do (this agent works on something, or a machine runs).
				{Label: "+ New task", Method: "client", URL: newTaskAction},
			},
			RowActions: []ui.OrchestratorRowAction{
				// View: this item's overview, read only: how it has been going
				// (its last runs, or a monitor's checks) and what its fires have
				// left for each other, its notes, with Edit beside them. On the
				// task rather than on the agent, because that is the whole scope
				// of the notes: they end when the task does. It replaced Notes,
				// which opened them as an editor, and Recent checks.
				{Label: "View", Method: "client", URL: "orchestrate_view_task", OnlyIf: "_kind", HideIf: "_finished"},
				// Link groups (schedule_links.go): the group's own
				// controls on its header row, the order and the way
				// out on each member, and Link... on every row that
				// can join one.
				linkActEditTime, linkActRun, linkActPause, linkActResume,
				linkActUp, linkActDown, linkActUnlink, linkActLink,
				// Scheduled agents. "Edit" is a CLIENT action: the
				// modal that changes a cron or an interval lives in this app's
				// own JS, which is where anything knowing what a cron is
				// belongs.
				{Label: "Edit", Method: "client", URL: "orchestrate_edit_standing", OnlyIf: "_edit_standing"},
				{Label: "Run now", Icon: "once", Method: "POST", URL: "api/console/agents/run", OnlyIf: "_run_standing", Confirm: "Run this agent's mission once right now? This is a one-off test and does not change its schedule."},
				{Label: "Pause", Icon: "pause", Method: "POST", URL: "api/console/agents/pause", OnlyIf: "_pause_standing"},
				{Label: "Resume", Icon: "play", Method: "POST", URL: "api/console/agents/resume", OnlyIf: "_resume_standing"},
				{Label: "Relink", Method: "POST", URL: "api/console/agents/relink", PickerSource: "api/console/agent-options", PickerTitle: "Relink to a live target", OnlyIf: "_relink_standing"},
				{Label: "Delete", Method: "DELETE", URL: "api/console/agents/delete", Variant: "danger", OnlyIf: "_del_standing", Confirm: "Delete this standing agent and cancel its schedule?"},
				// Recurring tasks.
				{Label: "Edit", Method: "client", URL: "orchestrate_edit_schedule", OnlyIf: "_edit_recurring"},
				{Label: "Run now", Icon: "once", Method: "POST", URL: "api/console/recurring/run", OnlyIf: "_run_recurring", Confirm: "Run this recurring task's prompt once right now? This is a one-off test: it does not change the schedule or count against the fire cap."},
				{Label: "Relink", Method: "POST", URL: "api/console/recurring/relink", PickerSource: "api/console/agent-options", PickerTitle: "Relink to a live agent", OnlyIf: "_relink_recurring"},
				{Label: "Resume", Icon: "play", Method: "POST", URL: "api/console/recurring/resume", OnlyIf: "_resume_recurring", Confirm: "Put this parked task back on its schedule? A stalled objective gets a fresh attempt allowance; what it already tried is kept."},
				{Label: "Pause", Icon: "pause", Method: "POST", URL: "api/console/recurring/pause", OnlyIf: "_pause_recurring"},
				{Label: "Resume", Icon: "play", Method: "POST", URL: "api/console/recurring/resume", OnlyIf: "_unpause_recurring"},
				{Label: "Delete", Method: "DELETE", URL: "api/console/recurring/delete", Variant: "danger", OnlyIf: "_del_recurring", Confirm: "Delete this recurring task and cancel its schedule?"},
				// Event monitors.
				{Label: "Edit", Method: "client", URL: "orchestrate_edit_monitor", OnlyIf: "_edit_monitor"},
				// What its recent checks found, the ones that would
				// have fired included: a monitor that never fires
				// otherwise looks just like a broken one.
				{Label: "Test", Method: "POST", URL: "api/console/monitors/run", OnlyIf: "_test_monitor", Confirm: "Run this monitor's check once right now? If its condition matches, it will fire (wake/notify) as it would on a normal poll."},
				{Label: "Pause", Icon: "pause", Method: "POST", URL: "api/console/monitors/pause", OnlyIf: "_pause_monitor"},
				{Label: "Resume", Icon: "play", Method: "POST", URL: "api/console/monitors/resume", OnlyIf: "_resume_monitor"},
				{Label: "Relink", Method: "POST", URL: "api/console/monitors/relink", PickerSource: "api/console/agent-options?with_default=1", PickerTitle: "Relink (Default agent, or pick a specific one)", OnlyIf: "_relink_monitor"},
				{Label: "Delete", Method: "DELETE", URL: "api/console/monitors/delete", Variant: "danger", OnlyIf: "_del_monitor", Confirm: "Delete this event monitor?"},
				// Finished schedules: held past the 30-day cleanup, or let go.
				schedActReportCard, schedActRestart, schedActKeep, schedActUnkeep, schedActRemoveFinished,
			}},
		// Permissions — pinned ABOVE the session list (it's an action
		// queue, not browse-config), and combines BOTH pending
		// approval requests AND the standing grants you've given on
		// one page. Approve/Always/Deny show only on pending rows
		// (_pending); Revoke only on granted rows (_granted). The
		// rail badge counts just the pending ones.
		// Permissions: pending requests render as approval cards
		// (Deny / Allow once / Always allow); standing-policy rows
		// render with a segmented Always allow - Needs approval -
		// Blocked control + Remove. _pending vs _managed picks which.
		//
		// Scoped to the agent it is opened from. It carries no
		// Scope:"fleet", so the client stamps ?agent=<id> on the
		// source and the handler narrows to it: these are the
		// permissions of AN AGENT. AllAgents stays, and is a
		// different question - it decides which agents show the
		// button, and every agent should.
		//
		// Decisions that bind every agent (a contact policy with
		// no scope, a tool set to ask wherever it appears) are
		// still listed, because they govern this agent too and
		// hiding them would let the page lie by omission.
		// PageSource, not Source: Security is the agent's whole
		// console - tabs, forms, its own sections - and it is the
		// SAME page served at /agent/<id>/access. Declared once,
		// rendered here and there, so the panel and the page
		// cannot become two surfaces that resemble each other.
		//
		// Source stays alongside it for the badge, which counts
		// pending requests and has to be a number this menu can
		// read without rendering the page.
		// Build: Builder one press from any agent, its starting
		// form already pointed at the agent it was pressed on.
		// Building is central and Builder is hidden from the
		// rail, so it was a thing you had to go looking for.
		{Label: "Build", Icon: "🛠", Topbar: true, AllAgents: true,
			ActionMethod: "client", ActionURL: "orchestrate_build"},
		{Label: "Security", Icon: "🔑", PageSource: "agent/{agent}/access?format=json",
			Source: "api/console/permissions", Topbar: true, AllAgents: true, BadgeField: "_pending", Layout: "cards",
			// Tabs along the top, because four different
			// questions arrive here and an undifferentiated
			// list made the reader sort them in their head:
			// which tools it has and do they need watching,
			// what its sandbox may reach, who it may talk to,
			// what it may hand work to.
			//
			// All is first and so is the default, which is
			// what keeps a pending request in view: those
			// block a run and must not sit behind a tab
			// nobody clicked. Each chip carries its count, so
			// an empty tab says so before it is opened.
			Filters: []ui.OrchestratorViewFilter{{
				Options: []ui.OrchestratorFilterOption{
					{Label: "All"},
					{Label: "Tools", Field: "_kind", Equals: "tools"},
					{Label: "Workspace", Field: "_kind", Equals: "workspace"},
					{Label: "Access", Field: "_kind", Equals: "access"},
					{Label: "Delegation", Field: "_kind", Equals: "delegation"},
					{Label: "Requests", Field: "_kind", Equals: "requests"},
				},
			}},
			StateField: "_policy",
			StateOptions: []ui.OrchestratorStateOption{
				// A tool row's four choices (toolPermissionLadder): Unset
				// first, and Ask, which on a tool means every call, in place
				// of the softer "Ask first" the other rows keep.
				{Label: "Default", Value: policyUnset, URL: "api/console/permissions/policy", OnlyIf: "_tool"},
				{Label: "Always allow", Value: "allow", URL: "api/console/permissions/policy"},
				// Hidden on a row that cannot hold it. A sandbox does
				// not queue: its network namespace is cut at spawn or
				// it is not, and a switched-off sub-action is gone
				// from the schema rather than waiting on anybody.
				// "Ask first", the same word every ladder uses. It
				// says who does what, and it stays true in both
				// situations: in chat the turn stops and waits;
				// unattended it files a request answered later.
				{Label: "Ask first", Value: "ask", URL: "api/console/permissions/policy", HideIf: "_noask"},
				{Label: "Ask", Value: "ask", URL: "api/console/permissions/policy", OnlyIf: "_tool"},
				// Hidden on a row whose only two states are ask and
				// allow: Blocked is the never-unattended mark, and on
				// an in-chat prompt row it would read as switching the
				// tool off.
				//
				// On a tool row this now means something the runtime
				// enforces: refused on any run with nobody watching,
				// and not queued, because the owner is not being
				// asked. It was hidden here while that was untrue,
				// since a segment reading "never" over a tool that
				// went on queueing for approval is a control lying
				// about the state it sets.
				// "Never", not "Blocked": a ladder reads as a rule
				// about future calls, and Blocked reads as a state
				// the subject is already in.
				{Label: "Never", Value: "block", URL: "api/console/permissions/policy", HideIf: "_noblock"},
			},
			// The console for this agent, reached from here and
			// nowhere else. It used to live behind a button at the
			// bottom of the EDITOR, which is the wrong place for a
			// question you ask when you are not editing, and is
			// exactly what that page's own header complains about.
			ViewActions: []ui.OrchestratorRowAction{
				{Label: "Open the full console", Method: "client", URL: "orchestrate_secure_agent"},
			},
			RowActions: []ui.OrchestratorRowAction{
				// Widen a grant that belongs to one agent. Only on
				// the scoped rows: the all-agents row has nowhere
				// wider to go.
				{Label: "All agents", Method: "POST", URL: "api/console/permissions/promote", OnlyIf: "_promotable",
					Confirm: "Let every agent you have message this contact, with whatever persona and rules each of them carries? Any agent you have specifically blocked stays blocked."},
				{Label: "Deny", Method: "POST", URL: "api/console/approvals/deny", Variant: "danger", OnlyIf: "_request"},
				// A held call: Review reads what it acts on now and answers it.
				{Label: "Review", Method: "client", URL: "orchestrate_review_call", Variant: "success", OnlyIf: "_review"},
				{Label: "Deny", Method: "POST", URL: "api/console/approvals/deny", Variant: "danger", OnlyIf: "_review"},
				// An agent's proposal: its no is kept, so it is not
				// proposed again; Not now is a no that lapses.
				{Label: "Add it", Method: "POST", URL: "api/console/approvals/approve", Variant: "success", OnlyIf: "_proposal"},
				{Label: "Not now", Method: "POST", URL: "api/console/approvals/not-now", OnlyIf: "_proposal"},
				{Label: "No", Method: "POST", URL: "api/console/approvals/deny", Variant: "danger", OnlyIf: "_proposal"},
				// One-shot decisions (activating a drafted sub-agent): just
				// Approve — "Allow once"/"Always" don't apply, since approving
				// activates the agent and consumes the authorization.
				{Label: "Approve", Method: "POST", URL: "api/console/approvals/approve", Variant: "success", OnlyIf: "_oneshot", Confirm: "Approve this request, as described?"},
				{Label: "Allow once", Method: "POST", URL: "api/console/approvals/approve", OnlyIf: "_request", HideIf: "_oneshot", Confirm: "Approve and run this once?"},
				{Label: "Always allow", Method: "POST", URL: "api/console/approvals/always", Variant: "success", OnlyIf: "_request", HideIf: "_oneshot", Confirm: "Approve, run, and always allow this in future?"},
				// Suggestions (_suggestion) are offers, not requests —
				// nothing is blocked on them and the tool already works.
				// They reuse the same resolve endpoints but never borrow
				// approval verbs: "Deny" would imply a refusal that isn't
				// happening, and neither button is destructive enough to
				// need a Confirm.
				{Label: "Scope it", Method: "POST", URL: "api/console/approvals/approve", Variant: "success", OnlyIf: "_suggestion"},
				{Label: "Dismiss", Method: "POST", URL: "api/console/approvals/deny", OnlyIf: "_suggestion"},
				{Label: "Remove", Method: "POST", URL: "api/console/permissions/remove", Variant: "danger", OnlyIf: "_managed", HideIf: "_tool", Confirm: "Forget this permission entirely? It returns to the default (needs approval) and leaves this page."},
			}},
		// The Cortex commands are the agent's, so they belong in the
		// agent's menu — but they act on its THREAD rather than on
		// what it has standing, so they sit under their own heading
		// instead of continuing the list above. A menu of their own
		// was two entries wide and put a third button in a bar that
		// already has six.
		{Label: "Compact Cortex", Menu: "Manage", Group: "Cortex", ActionURL: "api/console/channel/compact",
			Confirm: "Compact this Cortex thread now? Older messages fold into its rolling summary (still searchable via history recall); the recent tail is kept verbatim. Runs in the background: reopen the thread to see the shorter view."},
		// RecordToo: an agent whose cortex is only a record (it does
		// not read it) had no way to clear it, since this menu was
		// for cortex-reading agents alone. Compact stays theirs: a
		// record has no summary to fold into.
		{Label: "Clear Cortex", Menu: "Manage", Group: "Cortex", ActionURL: "api/console/channel/clear", Variant: "warning", RecordToo: true,
			Confirm: "Clear this Cortex thread's conversation and rolling summary? Your monitors, standing agents, and approvals are kept."},
	}
}

// chatFleetNav is the menu's Your fleet entries: everything the user owns, not
// the agent in view. Each of these is fleet-scoped, so the selected agent
// is NOT appended to the request.
func chatFleetNav() []ui.OrchestratorNavItem {
	return []ui.OrchestratorNavItem{
		// What every agent is doing on the owner's behalf, in one
		// read: how much has run, what it cost, what is standing, and
		// what has stopped and is waiting on a person.
		{Label: "Overview", Menu: "Fleet", AllAgents: true, Scope: "fleet", Source: "api/console/fleet", Layout: "cards",
			RowActions: []ui.OrchestratorRowAction{
				{Label: "Details", Method: "GET", URL: "api/console/run-detail", ShowResult: true, OnlyIf: "_run"},
				// No {agent}: this figure counts the fleet, so the list
				// it opens is the fleet's.
				{Label: "Show failures", View: "Fleet/Runs", Query: "status=failed", Note: "Showing failed runs across the fleet", OnlyIf: "_failed"},
			}},
		// The same three panes as "This agent", asked about everyone —
		// and named the same, because they ARE the same view. The
		// heading is what differs, which is the one thing that
		// differs about them; qualifying the labels as well said it
		// twice and made the pair read as two features.
		// Their handlers have always answered fleet-wide when given
		// no agent — the standing filter's own comment calls that
		// "unscoped view: everything" — but the menu stamped the
		// selected agent onto every request, so nothing could ask.
		// Each row keeps the full control it has on the per-agent
		// pane, which is what makes the inventory actionable rather
		// than a report.
		//
		// This is what replaced Decommission. That button deleted
		// every monitor, standing agent and grant the owner had, in
		// one irreversible click, showing no list of what it was
		// about to destroy — and it missed recurring tasks, so the
		// clean slate it promised left a third of the standing work
		// still firing. Everything it did is here, per row, in front
		// of the thing it acts on.
		// The same one entry, fleet-wide. Scope "fleet" sends no agent
		// parameter, so the handler answers for everything the owner
		// has rather than for the agent whose pane this is — the only
		// difference between this and the Manage entry above, and the
		// reason both exist.
		//
		{Label: "Goals", Menu: "Fleet", AllAgents: true, Scope: "fleet", Source: "api/console/goals", Layout: "cards",
			SearchPlaceholder: goalsSearchHint,
			Filters:           goalsFilters(),
			// Same one action as the Manage entry, for the same
			// reason: reading what a goal's runs worked out is
			// this page's own question, and it is the
			// Scheduler's action rather than a copy of it.
			RowActions: []ui.OrchestratorRowAction{
				{Label: "View", Method: "client", URL: "orchestrate_view_task", OnlyIf: "_kind"},
			}},
		{Label: "Scheduler", Menu: "Fleet", AllAgents: true, Scope: "fleet", Source: "api/console/scheduler", Layout: "cards", TitleField: "name", NoBadge: true, SectionFrames: true,
			// The count is of what needs attention, from a list built off the
			// records alone: never the whole Scheduler (scheduler_load_test.go).
			BadgeSource: "api/console/scheduler/attention", BadgeField: "_attention",
			SearchPlaceholder: schedulerSearchHint,
			Filters:           schedulerFilters(),
			RowActions: []ui.OrchestratorRowAction{
				linkActEditTime, linkActRun, linkActPause, linkActResume,
				linkActUp, linkActDown, linkActUnlink, linkActLink,
				// Scheduled agents. "Edit" is a CLIENT action: the
				// modal that changes a cron or an interval lives in this app's
				// own JS, which is where anything knowing what a cron is
				// belongs.
				{Label: "Edit", Method: "client", URL: "orchestrate_edit_standing", OnlyIf: "_edit_standing"},
				{Label: "Run now", Icon: "once", Method: "POST", URL: "api/console/agents/run", OnlyIf: "_run_standing", Confirm: "Run this agent's mission once right now? This is a one-off test and does not change its schedule."},
				{Label: "Pause", Icon: "pause", Method: "POST", URL: "api/console/agents/pause", OnlyIf: "_pause_standing"},
				{Label: "Resume", Icon: "play", Method: "POST", URL: "api/console/agents/resume", OnlyIf: "_resume_standing"},
				{Label: "Relink", Method: "POST", URL: "api/console/agents/relink", PickerSource: "api/console/agent-options", PickerTitle: "Relink to a live target", OnlyIf: "_relink_standing"},
				{Label: "Delete", Method: "DELETE", URL: "api/console/agents/delete", Variant: "danger", OnlyIf: "_del_standing", Confirm: "Delete this standing agent and cancel its schedule?"},
				// Recurring tasks.
				{Label: "Edit", Method: "client", URL: "orchestrate_edit_schedule", OnlyIf: "_edit_recurring"},
				{Label: "Run now", Icon: "once", Method: "POST", URL: "api/console/recurring/run", OnlyIf: "_run_recurring", Confirm: "Run this recurring task's prompt once right now? This is a one-off test: it does not change the schedule or count against the fire cap."},
				{Label: "Relink", Method: "POST", URL: "api/console/recurring/relink", PickerSource: "api/console/agent-options", PickerTitle: "Relink to a live agent", OnlyIf: "_relink_recurring"},
				{Label: "Resume", Icon: "play", Method: "POST", URL: "api/console/recurring/resume", OnlyIf: "_resume_recurring", Confirm: "Put this parked task back on its schedule? A stalled objective gets a fresh attempt allowance; what it already tried is kept."},
				{Label: "Pause", Icon: "pause", Method: "POST", URL: "api/console/recurring/pause", OnlyIf: "_pause_recurring"},
				{Label: "Resume", Icon: "play", Method: "POST", URL: "api/console/recurring/resume", OnlyIf: "_unpause_recurring"},
				{Label: "Delete", Method: "DELETE", URL: "api/console/recurring/delete", Variant: "danger", OnlyIf: "_del_recurring", Confirm: "Delete this recurring task and cancel its schedule?"},
				// Event monitors.
				{Label: "Edit", Method: "client", URL: "orchestrate_edit_monitor", OnlyIf: "_edit_monitor"},
				{Label: "Pause", Icon: "pause", Method: "POST", URL: "api/console/monitors/pause", OnlyIf: "_pause_monitor"},
				{Label: "Resume", Icon: "play", Method: "POST", URL: "api/console/monitors/resume", OnlyIf: "_resume_monitor"},
				{Label: "Relink", Method: "POST", URL: "api/console/monitors/relink", PickerSource: "api/console/agent-options?with_default=1", PickerTitle: "Relink (Default agent, or pick a specific one)", OnlyIf: "_relink_monitor"},
				{Label: "Delete", Method: "DELETE", URL: "api/console/monitors/delete", Variant: "danger", OnlyIf: "_del_monitor", Confirm: "Delete this event monitor?"},
				// Finished schedules: held past the 30-day cleanup, or let go.
				schedActReportCard, schedActRestart, schedActKeep, schedActUnkeep, schedActRemoveFinished,
			}},
		// The durable record behind the live view: every scheduled,
		// standing, monitor and dispatched run this user owns, newest
		// first, long after the activity registry has forgotten it.
		// Details opens the full record — the step trace with each
		// call's arguments and result, the output, and the prompt
		// digest — which until now only the Operator agent could read
		// (list_runs / inspect_run), so "what did my 3am run actually
		// do" meant asking an agent.
		{Label: "Runs", Menu: "Fleet", AllAgents: true, Scope: "fleet", Source: "api/console/runs", Layout: "cards", RowActions: []ui.OrchestratorRowAction{
			{Label: "Details", Method: "GET", URL: "api/console/run-detail", ShowResult: true},
		}},
		// What each agent costs: every run banks its own scoped usage
		// against the agent it ran (agent_spend.go), priced at read time
		// with the configured rates and in tokens always. One row per
		// agent, so this is a fleet view however it is opened.
		{Label: "Spend", Menu: "Fleet", AllAgents: true, Scope: "fleet", Source: "api/console/spend", Layout: "cards"},
		// What the enforced rules have actually STOPPED, across every
		// agent. The per-agent log lives in the Rules modal, which is
		// the right place while editing one agent's rules and the
		// wrong one for "is anything being blocked that shouldn't
		// be" — that question is about the fleet. Read-only: the
		// block already happened; the only action is to go and look
		// at the rule.
		//
		// Fleet-scoped on purpose. This handler answers fleet-wide
		// only when given no agent, and the menu appended one to
		// every request, so until now it could never actually do so.
		{Label: "Guardrail Blocks", Menu: "Fleet", AllAgents: true, Scope: "fleet", Source: "api/console/guardrail-blocks", Layout: "cards"},
		// Tool actions that have failed repeatedly and never once
		// succeeded — the standing tally the outcome ledger keeps per
		// action, which until now surfaced as ONE breadcrumb on the
		// fifth failure in whichever thread tripped it. Forget clears
		// one tally after the definition is fixed; a success clears it
		// on its own.
		{Label: "Broken Tools", Menu: "Fleet", AllAgents: true, Scope: "fleet", Source: "api/console/broken-tools", Layout: "cards", RowActions: []ui.OrchestratorRowAction{
			{Label: "Forget", Method: "POST", URL: "api/console/broken-tools/forget", Confirm: "Forget this action's failure tally? It starts counting again from zero; if the definition is still wrong it will be back here after five more failures."},
		}},
	}
}

// chatModes is the per-message switches in the composer.
func chatModes() []ui.ChatMode {
	return []ui.ChatMode{
		{
			Label:     "Private",
			Icon:      "globe-off",
			Title:     "Private: no internet tools (web search, fetching and browsing pages) for this and later messages, until you switch it off. Local and agent-management tools still work.",
			GetURL:    "api/settings/private",
			PostURL:   "api/settings/private/set",
			Field:     "private_mode",
			SendField: "private_mode",
		},
		{
			Label:     "Fresh",
			Icon:      "eraser",
			Title:     "Fresh: the agent answers without anything from past conversations (no notes it took, no findings, no earlier sessions) and saves nothing from this one, for this and later messages until you switch it off. Facts you saved yourself and uploaded documents still apply. Use it when you want an answer not shaped by its own history.",
			GetURL:    "api/settings/memory",
			PostURL:   "api/settings/memory/set",
			Field:     "inferred_disabled",
			SendField: "inferred_disabled",
		},
	}
}

// chatToolbar is every toolbar entry, before pruneToolbar drops the ones
// with nothing behind them.
func chatToolbar() []ui.ToolbarAction {
	return []ui.ToolbarAction{
		{Group: "Agent", Label: "Edit", Title: "Edit the active agent",
			Method: "client", URL: "orchestrate_edit_agent"},
		{Group: "Agent", Label: "Create", Title: "Create a new agent. When a parent agent is currently selected, asks whether to mint a top-level agent or a sub-agent owned by that parent (sub-agent layout masks public / intake / memory fields).",
			Method: "client", URL: "orchestrate_create_agent"},
		{Group: "Agent", Label: "Clone", Title: "Clone the active agent into a new draft",
			Method: "client", URL: "orchestrate_clone_agent"},
		{Group: "Agent", Label: "Move", Title: "Make the active agent a sub-agent of another of your agents, or a sub-agent top-level again. It stays the same agent, with its sessions, knowledge and memory.",
			Method: "client", URL: "orchestrate_move_agent"},
		{Group: "Agent", Label: "Import", Title: "Import an agent recipe from a JSON file",
			Method: "client", URL: "orchestrate_import_agent"},
		{Group: "Agent", Label: "Export", Title: "Download the active agent, choosing which of its tools, skills and knowledge go with it",
			Method: "client", URL: "orchestrate_export_agent"},
		// A shortcut to the Security view's Share tab: who else may
		// use this agent and whose memory it keeps. Never a page.
		{Group: "Agent", Label: "Share", Title: "Share the active agent: who else may use it, and whose memory it keeps.",
			Method: "client", URL: "orchestrate_share_agent"},
		{Group: "Agent", Label: "Delete", Title: "Delete the active agent",
			Method: "client", URL: "orchestrate_delete_agent", Variant: "danger"},
		{Group: "Configure", Label: "Tools", Title: "Review and edit the active agent's tool allowlist",
			Method: "client", URL: "orchestrate_tools_modal"},
		{Group: "Configure", Label: "Memory", Title: "Review and prune the active agent's learned notes",
			Method: "client", URL: "orchestrate_memory_modal"},
		{Group: "Configure", Label: "Knowledge", Title: "Manage what data this agent draws on: your uploaded docs, attached Document Collections, and the bulletins it follows.",
			Method: "client", URL: "orchestrate_knowledge_modal"},
		{Group: "Configure", Label: "Sources", Title: "Attach what this agent can reach INTO: file stores, servitor systems, connected document services. Each attachment adds its own named tools to the agent.",
			Method: "client", URL: "orchestrate_sources_modal"},
		{Group: "Configure", Label: "Rules", Title: "Review and edit the active agent's standing rules",
			Method: "client", URL: "orchestrate_rules_modal"},
		{Group: "Configure", Label: "Skills", Title: "Manage what this agent can do: allowlist skills (behavior modifications) and experts (consultable brains).",
			Method: "client", URL: "orchestrate_skills_modal"},
		{Group: "Configure", Label: "Pipelines", Title: "Attach saved multi-stage pipelines to this agent: each becomes a callable run_<pipeline> tool.",
			Method: "client", URL: "orchestrate_pipelines_modal"},
		{Group: "Configure", Label: "Machines", Title: "Phase machines: give this agent a workflow it moves through and stays in, instead of re-deciding its approach every turn.",
			Method: "client", URL: "orchestrate_machines_modal"},
		// A shortcut to the Security button's view, not a page or
		// a modal of its own. It used to carry force_private,
		// hidden and the dispatch targets directly, which made
		// three surfaces holding one fact; then it opened the
		// standalone page, a second way to reach the same view.
		{Group: "Configure", Label: "Security", Title: "Everything that bounds this agent: its tools and whether they need watching, what its sandbox may reach, who it may talk to, and what it may hand work to.",
			Method: "client", URL: "orchestrate_secure_agent"},
		{Group: "Session", Label: "Copy session", Title: "Copy the full session as markdown (every user message, every assistant round, every tool call/result) for pasting into a prompt-tuning chat.",
			Method: "client", URL: "copy_session"},
		{Group: "Session", Label: "Save log", Title: "Download the current session as a Markdown transcript (full trace with tool calls). Useful for sharing or debugging.",
			Method: "client", URL: "orchestrate_export_session"},
		{Group: "Session", Label: "Export", Title: "Download this conversation as a file another gohort can import. It opens there read-only, with a Continue to carry it on.",
			Method: "client", URL: "orchestrate_bundle_session"},
		{Group: "Session", Label: "Continue", Title: "Carry an imported conversation into a new one. The imported transcript goes along as quoted background, never as the agent's own history.",
			Method: "client", URL: "orchestrate_continue_session"},
		{Group: "Session", Label: "Send to Builder", Title: "Something wrong with this agent? Say what it is, and the session goes to Builder with it so Builder fixes what you meant rather than whatever it notices first.",
			Method: "client", URL: "orchestrate_send_to_builder"},
		// Its sibling for an agent that is not yours to fix.
		// Send to Builder assumes you can change the thing;
		// this one asks the person who can. The agent offers
		// the same by tool when it hits a wall — a button is
		// for the user who has already decided to ask and
		// should not have to phrase it so a model picks a tool.
		{Group: "Session", Label: "Ask the owner", Title: "Need something this agent cannot reach — a document collection, a tool, a credential? Ask the person who owns it. It goes to their notifications; there is no reply here, so try again once they grant it.",
			Method: "client", URL: "orchestrate_ask_owner"},
	}
}

// countingWriter records how many bytes a handler wrote, so a slow response
// can be attributed to its size rather than guessed at.
type countingWriter struct {
	http.ResponseWriter
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n += int64(n)
	return n, err
}

// Flush forwards to the underlying writer when it supports it — a page render
// does not stream, but wrapping a ResponseWriter that silently loses Flush is
// the kind of thing that breaks something else later.
func (c *countingWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// pruneToolbar drops the toolbar entries whose client action is in hide.
// Written as a filter over the whole list rather than a conditional
// append inside it, because the list is one long literal and splicing a
// conditional entry into the middle of it is how the Configure group
// ends up in a different order depending on what you have configured.
func pruneToolbar(hide map[string]bool, in []ui.ToolbarAction) []ui.ToolbarAction {
	if len(hide) == 0 {
		return in
	}
	out := in[:0:0]
	for _, a := range in {
		if a.Method == "client" && hide[a.URL] {
			continue
		}
		out = append(out, a)
	}
	return out
}

// phaseTimer records how long the named parts of a request took, and says so
// only when the whole thing was slow enough to be worth a line.
//
// Cheap by construction: a slice append and a clock read per phase, and no
// output at all on a normal request. The alternative — reading a long handler
// and picking a likely suspect — is what turned a 2.3-second page load into
// several rounds of confident wrong answers elsewhere in this codebase.
type phaseTimer struct {
	start  time.Time
	last   time.Time
	phases []string
}

// slowPageThreshold is when a render becomes worth reporting. Well above a
// healthy load and well below anything a person would call slow, so the log
// stays empty until something is actually wrong.
const slowPageThreshold = 750 * time.Millisecond

// The goroutine dump that used to live here is gone. It answered its one
// question — every phase in this handler is map and slice work that cannot
// take seconds, so was the goroutine BLOCKED? — and the answer was no: on
// every slow render it was the only one running while the rest of the process
// sat in IO wait. That redirected the search from locks to actual work.
//
// Removed rather than kept, because runtime.Stack(_, true) writes every
// goroutine in the process: close to a megabyte per slow load on a server with
// live terminals and SSE streams open. A diagnostic that costs a megabyte to
// answer a question already answered is noise, and it lands in the log the
// operator has to read.

func newPhaseTimer() *phaseTimer {
	now := time.Now()
	return &phaseTimer{start: now, last: now}
}

// mark closes the phase that just ran.
func (p *phaseTimer) mark(name string) {
	if p == nil {
		return
	}
	now := time.Now()
	p.phases = append(p.phases, fmt.Sprintf("%s %s", name, now.Sub(p.last).Round(time.Millisecond)))
	p.last = now
}

// report logs the breakdown if the total crossed the threshold.
func (p *phaseTimer) report(what string) { p.reportOver(what, slowPageThreshold) }

// reportOver is report with the caller's own threshold, for a request that
// runs often enough that a few hundred milliseconds is already worth naming.
func (p *phaseTimer) reportOver(what string, threshold time.Duration) {
	if p == nil {
		return
	}
	total := time.Since(p.start)
	if total < threshold {
		return
	}
	// Only add a trailing bucket when the caller did not close the last phase
	// itself. A handler that marks its own final step would otherwise show a
	// spurious near-zero "render" after it.
	if time.Since(p.last) > time.Millisecond {
		p.mark("remainder")
	}
	Log("[orchestrate.page] %s took %s: %s", what, total.Round(time.Millisecond), strings.Join(p.phases, ", "))
}

// A finished schedule's Keep and its undo (done_schedules.go).
var (
	schedActKeep   = ui.OrchestratorRowAction{Label: "Keep", Method: "POST", URL: "api/console/scheduler/keep", OnlyIf: "_keep", IDField: "_ref"}
	schedActUnkeep = ui.OrchestratorRowAction{Label: "Don't keep", Method: "POST", URL: "api/console/scheduler/unkeep", OnlyIf: "_unkeep", IDField: "_ref"}
	// A finished recurring task's Completed row is only a note, so it can be
	// cleared now rather than waiting out the thirty days.
	// One whose note kept the whole task can be edited and put back on its
	// schedule (done_schedules.go).
	schedActRestart = ui.OrchestratorRowAction{Label: "Edit and restart", Method: "client", URL: "orchestrate_restart_schedule", OnlyIf: "_restart"}
	// How a scheduled agent's or recurring task's recent runs went against the
	// ones before (schedule_row_state.go), in the framework's detail view.
	schedActReportCard     = ui.OrchestratorRowAction{Label: "Report card", Method: "GET", URL: "api/console/scheduler/report_card", ShowResult: true, OnlyIf: "_card", IDField: "_ref"}
	schedActRemoveFinished = ui.OrchestratorRowAction{Label: "Remove", Method: "DELETE", URL: "api/console/scheduler/finished/remove", OnlyIf: "_finished", IDField: "_ref", Variant: "danger", Confirm: "Remove this finished task from the list? The task itself already ended."}
)

// The Scheduler's link-group buttons (schedule_links.go), named so both
// Scheduler views list the same ones. The header row of a group carries the
// group's own controls; each member carries its place in the order and the
// way out; Link... is on every row that can join a group.
var (
	linkActEditTime = ui.OrchestratorRowAction{Label: "Edit time", Method: "client", URL: "orchestrate_edit_link", OnlyIf: "_link_head"}
	linkActRun      = ui.OrchestratorRowAction{Label: "Run now", Icon: "once", Method: "POST", URL: "api/console/links/run", OnlyIf: "_link_head",
		Confirm: "Run every schedule in this group now, one after another? Its time is not changed."}
	linkActPause  = ui.OrchestratorRowAction{Label: "Pause", Icon: "pause", Method: "POST", URL: "api/console/links/pause", OnlyIf: "_link_pause"}
	linkActResume = ui.OrchestratorRowAction{Label: "Resume", Icon: "play", Method: "POST", URL: "api/console/links/resume", OnlyIf: "_link_go"}
	linkActUp     = ui.OrchestratorRowAction{Label: "↑", Method: "POST", URL: "api/console/links/up", OnlyIf: "_link_up", IDField: "_ref"}
	linkActDown   = ui.OrchestratorRowAction{Label: "↓", Method: "POST", URL: "api/console/links/down", OnlyIf: "_link_down", IDField: "_ref"}
	linkActUnlink = ui.OrchestratorRowAction{Label: "Unlink", Method: "POST", URL: "api/console/links/unlink", OnlyIf: "_linked", IDField: "_ref",
		Confirm: "Take this out of the group? It goes back to its own time, as it was before it was linked."}
	linkActLink = ui.OrchestratorRowAction{Label: "Link", Method: "POST", URL: "api/console/links/link", OnlyIf: "_link", IDField: "_ref",
		PickerSource: "api/console/links/options", PickerTitle: "Link with: they then run at one time, one after another"}
)
