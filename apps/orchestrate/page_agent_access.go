package orchestrate

// The access page: "how much can this agent reach?", asked ABOUT an agent
// rather than while editing one.
//
// The two halves of it — what it can do, and what it can hand work to — were
// already built (agent_access.go) and lived as two sections near the bottom of
// the editor, behind everything you scroll past to get there. That is the
// wrong place for a question you ask when you are NOT editing: reviewing what
// you granted is its own errand, and the editor is a form.
//
// This page is that errand. It adds the two groups the editor never had, and
// it owns nothing: every row comes from /api/agent-access, which agent_access.go
// serves and whose honesty rule governs all of it — exact where the record
// determines it, named-but-not-enumerated where a session assembles it.
//
// READ-ONLY on purpose. It is useful the moment it exists, it cannot break
// anything, and it shows which rows somebody actually tries to click before
// any of them becomes a control. Every row names where its setting lives.

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/apphandlers"
	"github.com/cmcoffee/gohort/core/effort"
	"github.com/cmcoffee/gohort/core/ui"
)

// settingOptions is the option list for one per-agent tri-state: the inherited
// choice, then the setting's own values, all in the setting's own WORDS.
//
// The inherited option names the value it resolves to. "Use the default" does
// not tell the reader what would happen, and what would happen is the entire
// question: the difference between leaving a setting alone and setting it to
// the same value is whether it FOLLOWS the deployment when that changes.
// "Default (Allowed)" answers both at once.
//
// Words from the setting, never the stored value - "on" means allowed for the
// workspace ceiling and shared for a memory layer, so a list reading "on" six
// times is a list nobody can act on. Ordered loosest first, the same order the
// admin page and the ceiling use.
//
// Values looser than the deployment MAXIMUM are not offered. Picking one would
// be clamped on the way out, so the control would take the click, show the new
// value, and mean the old one - which reads as the control being broken rather
// than as a ceiling doing its job. The same rule this page applies everywhere
// else: never offer a state the value cannot be.
// AppAgentWorkspaceNetwork is, for owner's copy of the registered app agent
// agentID (one with no Security page of its own, such as Anvil's), whether
// code in its workspace may open connections: its own answer ("on", "off",
// or "" to follow the default), the line saying what applies and why, and
// the choices this deployment allows. ok is false when agentID is not an
// app agent.
//
// An app agent is the app's registered record with the person's own choices
// layered on (agent_overlay.go), never a stored record of its own, so it is
// found through loadAgent and saved as their copy, as its settings page does
// (saveAppAgentSettings).
func (T *OrchestrateApp) AppAgentWorkspaceNetwork(owner, agentID string) (own, source string, choices []ui.SelectOption, ok bool) {
	if T == nil || T.DB == nil || owner == "" || !isAppAgent(agentID) {
		return "", "", nil, false
	}
	rec, found := loadAgent(UserDB(T.DB, owner), agentID)
	if !found {
		return "", "", nil, false
	}
	return rec.WorkspaceNetwork, workspaceNetworkSource(RootDB, rec), settingOptions(RootDB, defaultWorkspaceNetwork), true
}

// SetAppAgentWorkspaceNetwork records owner's answer for their copy of an app
// agent: "on", "off", or "" to follow the default. A value the deployment's
// limit does not allow is refused rather than stored and silently clamped.
func (T *OrchestrateApp) SetAppAgentWorkspaceNetwork(owner, agentID, value string) error {
	if T == nil || T.DB == nil || owner == "" || !isAppAgent(agentID) {
		return fmt.Errorf("%q is not an app agent", agentID)
	}
	value = strings.TrimSpace(value)
	if value != "" && !slices.Contains(deploymentDefaultChoices(RootDB, defaultWorkspaceNetwork), value) {
		return fmt.Errorf("this deployment's limit does not allow %s here", strings.ToLower(settingWord(defaultWorkspaceNetwork, value)))
	}
	udb := UserDB(T.DB, owner)
	rec, found := loadAgent(udb, agentID)
	if !found {
		return fmt.Errorf("%q is not an app agent", agentID)
	}
	rec.WorkspaceNetwork = value
	rec.WorkspaceNoNetwork = false
	rec.Owner = owner
	_, err := saveAgent(udb, rec)
	return err
}

func settingOptions(db Database, key string) []ui.SelectOption {
	out := []ui.SelectOption{{
		Value: "",
		Label: "Default (" + settingWord(key, effectiveDeploymentDefault(db, key)) + ")",
	}}
	for _, v := range deploymentDefaultChoices(db, key) {
		out = append(out, ui.SelectOption{Value: v, Label: settingWord(key, v)})
	}
	return out
}

// shareChoice is one memory layer on a shared agent: the three options and the
// line saying whether this agent decided or is following.
//
// A shared helper because four of them differ only in the field and the noun,
// and four copies of a select is where one quietly keeps the wrong option
// list, or where the words drift apart from the line underneath.
func withShowWhen(f ui.FormField, when string) ui.FormField {
	f.ShowWhen = when
	return f
}

// memoryPoolChoice is the Share tab's switch for pooled memory
// (memory_pool.go). Off is listed first, so an agent stored before the
// setting existed, which reads as off, shows as off.
func memoryPoolChoice(agent AgentRecord) ui.FormField {
	on := ui.SelectOption{Value: memoryPoolOn, Label: "Pooled: shared with everyone who uses it"}
	help := "On, what it works out in anyone's conversation reaches everyone it is shared with, and you. Pinned notes stay with each person. Turning it on does not pull in what people already learned."
	if agent.MemoryMode != memoryModeAgent {
		// What a chatbot or an assistant remembers is about the person it
		// talks to, so pooling it is the owner's choice, made knowingly. The
		// warning is the help line under the select: an option's Confirm is
		// honoured on a row's segmented toggle, not in a form's select.
		help = "Careful: this agent remembers things about the people it talks to. Pooled, what it learns about each person reaches everyone it is shared with. " + help
	}
	return ui.FormField{
		Field: "memory_pool", Type: "select", Label: "What it learns from people using it",
		Options: []ui.SelectOption{{Value: memoryPoolOff, Label: "Each person's own"}, on},
		Help:    help,
		Detail:  "Each person can remove what they added; you and its maintainers can remove anything. While it is pooled, everyone reads what it worked out, so that choice is not shown below.",
	}
}

func shareChoice(field, noun, key string, db Database, owner string, agent AgentRecord) ui.FormField {
	return ui.FormField{
		Field: field, Type: "select", Label: noun,
		Options: settingOptions(db, key),
		Help:    settingSource(db, agent, key),
	}
}

// renderAgentAccess serves an agent's Security page. The page's state is
// accessPage: prepare works out the agent and what the forms offer (and ends
// the render for an agent this user may not see), buildPage lays the sections
// out tab by tab, and serve adds what depends on where the agent sits before
// sending it, as JSON when asked.
func (T *OrchestrateApp) renderAgentAccess(w http.ResponseWriter, r *http.Request, user string, udb Database, id string) {
	ap := &accessPage{T: T, w: w, r: r, user: user, udb: udb, id: id}
	if !ap.prepare() {
		return
	}
	// An app's agent lives inside its app: who it reaches and what it may
	// run are the app's, changed with Builder or Anvil.
	if T.serveAppOwnedPage(w, r, user, ap.agent.Owner, ap.agent.OwningApp, "agent", ap.name) {
		return
	}
	ap.buildPage()
	ap.serve()
}

// accessPage is one render of an agent's Security page: what the preamble
// works out once (the agent, its URLs, the choices the forms offer) and the
// sections built from it, a method per run of tabs.
type accessPage struct {
	T                *OrchestrateApp
	w                http.ResponseWriter
	r                *http.Request
	user             string
	udb              Database
	id               string
	agent            AgentRecord
	ok               bool
	name             string
	forcePrivateHelp string
	src              string
	toolWrite        string
	handoffURL       string
	handoffAddURL    string
	handoffable      []ui.SelectOption
	reach            []agentReachRow
	patchURL         string
	depthURL         string
	policyURL        string
	approveURL       string
	alwaysURL        string
	denyURL          string
	notNowURL        string
	removeURL        string
	contactPresets   []ui.FieldPreset
	policyChoice     []ui.SelectOption
	promoteURL       string
	narrowURL        string
	page             ui.Page
}

// unlistedHandoffs says what happens to an agent with no ruling here, which
// turns on whether this agent's tool list is narrowed (edgeApproval).
func (ap *accessPage) unlistedHandoffs() string {
	if agentIsNarrowed(ap.agent) {
		return "Its tool list is narrowed, so handing work to an agent not listed below asks you the first time. Add one to answer ahead of time."
	}
	return "Its tool list is not narrowed, so an agent not listed below runs without asking. Add one to make it ask first, or to refuse it."
}

// Standing decisions, one tab's worth at a time. Narrowed on the SERVER:
// a browser-side filter would have every tab fetch every row and hide
// most, and a count in a heading would then be counting what is not shown.
func (ap *accessPage) decisions(kind, scope string) string {
	T := ap.T
	u := T.WebPrefix() + "/api/console/permissions?agent=" + url.QueryEscape(ap.agent.ID) + "&kind=" + kind
	if scope != "" {
		u += "&scope=" + scope
	}
	return u
}

// The segmented control every decision row carries. Its value arrives in
// the POST body keyed by the field, which the policy handler now reads as
// well as ?value=, so this writes through the same setter the card list
// always did rather than a second endpoint kept in step by hand.
func (ap *accessPage) grantURL(kind string) string {
	T := ap.T
	return T.WebPrefix() + "/api/console/permissions/grant?kind=" + kind + "&agent=" + url.QueryEscape(ap.agent.ID)
}

// scope names which way a decision can move. A decision made for THIS
// agent can be widened to every agent; one that binds every agent can be
// brought back to this one. Both MOVE it rather than copying, because two
// records for one decision means the wider one goes on binding everything
// while the page shows the narrow one as the answer.
func (ap *accessPage) scopeMove(wide bool) ui.RowAction {
	if wide {
		return ui.RowAction{
			Type: "button", Label: "Just this agent", PostTo: ap.narrowURL,
			Confirm: "Narrow this to " + ap.name + " alone? Every other agent loses it.",
		}
	}
	return ui.RowAction{
		Type: "button", Label: "All agents", PostTo: ap.promoteURL,
		Confirm: "Widen this to every agent you have? Each of them carries its own persona and its own rules about what it may say.",
	}
}

// No panel here carries a submit button, and that is the whole difference
// between saving and not.
//
// SubmitLabel switches a FormPanel from per-field auto-save into
// submit-button mode, where the POST carries the WHOLE form state. With
// PATCH, auto-save sends only the field that changed; submit mode sends
// everything the panel loaded, protected keys included, which is what made
// every save here fail with a list of fields nobody had touched.
//
// It is also the right model for this page on its own terms. Each control
// is one decision, and a button that batches several is how "install an
// enforced check" ended up sharing a Save with "edit a preference". The
// segmented controls beside these have always written immediately.
//
// The two GRANT forms keep their button: they create something that does
// not exist yet and need every field before it means anything.
func (ap *accessPage) policyLadder() []ui.RowAction {
	return []ui.RowAction{{
		Type: "segmented", Field: "_policy", PostTo: ap.policyURL,
		Options: permissionLadder(),
	}, {
		Type: "button", Label: "Remove", Variant: "danger", OnlyIf: "_managed",
		PostTo:  ap.removeURL,
		Confirm: "Forget this decision entirely? It returns to the default and leaves this page.",
	}}
}

func (ap *accessPage) prepare() bool {
	T := ap.T
	ap.agent, ap.ok = loadAgent(ap.udb, ap.id)
	if !ap.ok || (ap.agent.Owner != "" && ap.agent.Owner != ap.user && ap.agent.Owner != seedOwner) {
		http.NotFound(ap.w, ap.r)
		return false
	}
	ap.name = chFirst(ap.agent.Name, ap.agent.ID)
	// A parent forced Private makes its sub-agents Private (privateParentOf).
	ap.forcePrivateHelp = "Permanently drops network and sub-agent dispatch tools, and holds the agent on the local model."
	if pp := privateParentOf(ap.agent); pp != "" {
		ap.forcePrivateHelp = pp + " is forced Private, so this agent is too, whatever this says. " + ap.forcePrivateHelp
	}
	ap.src = T.WebPrefix() + "/api/agent-access?id=" + url.QueryEscape(ap.agent.ID)
	// {name} is the row's own name FIELD, substituted per row. Not {row_key}:
	// the substituter resolves a placeholder by looking that key up ON THE
	// RECORD, so {row_key} finds no such field, resolves to empty, and leaves
	// a control that posts to a URL with no tool in it.
	ap.toolWrite = T.WebPrefix() + "/api/agent-access/tool?agent=" + url.QueryEscape(ap.agent.ID) + "&name={name}"
	ap.handoffURL = T.WebPrefix() + "/api/agent-access/handoff?agent=" + url.QueryEscape(ap.agent.ID) + "&target={id}"
	ap.handoffAddURL = T.WebPrefix() + "/api/agent-access/handoff?agent=" + url.QueryEscape(ap.agent.ID)
	// What the add form offers: the agents its policy reaches, less its own
	// sub-agents, which it always reaches, and app agents, which live in
	// their app.
	ap.handoffable = []ui.SelectOption{}
	for _, a := range listAgents(ap.udb, ap.user) {
		if dispatchReachable(ap.agent, a) && !ownSubAgent(ap.agent, a) && !appOwnedAgent(a) && !fleetHidden(a.ID) {
			ap.handoffable = append(ap.handoffable, ui.SelectOption{Value: a.ID, Label: a.Name, Group: agentGroupFor(a, "Your agents")})
		}
	}
	sort.SliceStable(ap.handoffable, func(i, j int) bool { return appGroupsLast(ap.handoffable[i].Group, ap.handoffable[j].Group) })
	ap.reach = agentReach(ap.udb, ap.user, ap.agent)

	// Absolute, not relative: this page sits one level deeper than the editor
	// (/agent/<id>/access), so a relative API path resolves against THIS page
	// and lands somewhere else. PATCH rather than POST because a form here
	// owns a few fields and must not carry the whole record: a FormPanel posts
	// everything it holds, and everything it does not hold would be blanked.
	ap.patchURL = T.WebPrefix() + "/api/agents/" + url.PathEscape(ap.agent.ID)
	ap.depthURL = ap.patchURL + "/guardrail-depth"
	ap.policyURL = T.WebPrefix() + "/api/console/permissions/policy?id={_id}"
	ap.approveURL = T.WebPrefix() + "/api/console/approvals/approve?id={_id}"
	ap.alwaysURL = T.WebPrefix() + "/api/console/approvals/always?id={_id}"
	ap.denyURL = T.WebPrefix() + "/api/console/approvals/deny?id={_id}"
	ap.notNowURL = T.WebPrefix() + "/api/console/approvals/not-now?id={_id}"
	ap.removeURL = T.WebPrefix() + "/api/console/permissions/remove?id={_id}"
	// The handles this owner already has a decision about, as one-click fills.
	// Presets rather than a closed list: a contact nobody has decided about
	// yet is exactly the one somebody is here to grant, and a picker offering
	// only what already exists could never originate anything.
	ap.contactPresets = []ui.FieldPreset{}
	for _, e := range ListContactPolicies(RootDB, ap.user) {
		if e.Target != "" && e.Scope == "" {
			ap.contactPresets = append(ap.contactPresets, ui.FieldPreset{Label: e.Target, Value: e.Target})
		}
	}
	ap.policyChoice = permissionLadder()
	ap.promoteURL = T.WebPrefix() + "/api/console/permissions/promote?id={_id}"
	ap.narrowURL = T.WebPrefix() + "/api/console/permissions/narrow?id={_id}&agent=" + url.QueryEscape(ap.agent.ID)
	return true
}

func (ap *accessPage) buildPage() {
	T := ap.T
	ap.page = ui.Page{
		Title: "Security: " + ap.name,
		// A default nobody can reach is not a default. The fleet page is one
		// arrow away from every agent that reads it.
		Nav: append(HubNav("/orchestrate"), ui.NavLink{
			Label: "All Agents",
			URL:   T.WebPrefix() + "/agent/" + fleetSecurityID + "/access",
		}),
		ShowTitle: true,
		BackURL:   T.WebPrefix() + "/agent/" + url.PathEscape(ap.agent.ID),
		MaxWidth:  "980px",
		// Tabs across the top, the same control the admin pages use: sections
		// sharing a Group land under one tab. Four, because four different
		// questions arrive here and one long scroll made the reader sort them.
		Tabbed:   true,
		Sections: ap.sections(),
		// Review on a held call's row (requestActions).
		ExtraHeadHTML: reviewCallHead(),
	}
}

// sections is the page's sections, tab by tab in the order the tabs appear: a
// tab is placed where its first section is, so the order is the page's.
func (ap *accessPage) sections() []ui.Section {
	var out []ui.Section
	for _, part := range [][]ui.Section{
		ap.requestsSections(),
		ap.toolsSections(),
		ap.delegationSections(),
		ap.limitsSections(),
		ap.guardrailsSections(),
		ap.networkSections(),
		ap.accessSections(),
		ap.shareSections(),
		ap.accessReachSections(),
		ap.activitySections(),
	} {
		out = append(out, part...)
	}
	return out
}

// requestActions is what answers a waiting request, on an agent's Security
// page and on the all-agents page alike: one list, so the page the dashboard
// opens for "Pending Requests" cannot show the requests without the buttons
// that answer them, as it once did. Ported from the card list one for one,
// conditions included. These unblock a stopped run, so a control that
// silently stopped appearing would leave a turn waiting with no way to
// answer it.
func requestActions(T *OrchestrateApp) []ui.RowAction {
	approve := T.WebPrefix() + "/api/console/approvals/approve?id={_id}"
	always := T.WebPrefix() + "/api/console/approvals/always?id={_id}"
	deny := T.WebPrefix() + "/api/console/approvals/deny?id={_id}"
	notNow := T.WebPrefix() + "/api/console/approvals/not-now?id={_id}"
	return []ui.RowAction{
		// A ONE-TIME decision (activating a drafted sub-agent, a Builder
		// job run as the owner):
		// approving it consumes the authorization, so "once" and
		// "always" have nothing to mean.
		{Type: "button", Label: "Approve", Variant: "success", OnlyIf: "_oneshot",
			PostTo:  approve,
			Confirm: "Approve this request, as described?"},
		{Type: "button", Label: "Allow once", OnlyIf: "_request", HideIf: "_oneshot",
			PostTo:  approve,
			Confirm: "Approve and run this once?"},
		{Type: "button", Label: "Always allow", Variant: "success", OnlyIf: "_request", HideIf: "_oneshot",
			PostTo:  always,
			Confirm: "Approve, run, and always allow this in future?"},
		{Type: "button", Label: "Deny", Variant: "danger", OnlyIf: "_request",
			PostTo: deny},
		// A held call: Review reads what it acts on now and answers it.
		{Type: "button", Label: "Review", Variant: "success", OnlyIf: "_review",
			Method: "client", PostTo: "orchestrate_review_call"},
		{Type: "button", Label: "Deny", Variant: "danger", OnlyIf: "_review",
			PostTo: deny},
		// An agent's proposal: its no is kept, so it is not
		// proposed again; Not now is a no that lapses.
		{Type: "button", Label: "Add it", Variant: "success", OnlyIf: "_proposal",
			PostTo: approve},
		{Type: "button", Label: "Not now", OnlyIf: "_proposal",
			PostTo: notNow},
		{Type: "button", Label: "No", Variant: "danger", OnlyIf: "_proposal",
			PostTo: deny},
		// An OFFER, not a request: nothing is blocked on it and
		// the tool already works. It never borrows approval
		// verbs, and neither button is destructive enough to
		// need a confirm.
		{Type: "button", Label: "Scope it", Variant: "success", OnlyIf: "_suggestion",
			PostTo: approve},
		{Type: "button", Label: "Dismiss", OnlyIf: "_suggestion",
			PostTo: deny},
	}
}

// pendingRequestsTable is the list of waiting requests, on an agent's Security
// page and on the all-agents page alike. Each is a card, not a line: who it is
// from and what kind of request on top, what it asks in full below, then when
// it was asked and by which agent. A line cut the request to one row, which
// left nothing to decide on. Details opens all of it, a held call's arguments
// included, which the card still shortens.
func pendingRequestsTable(T *OrchestrateApp, source, empty string) ui.Table {
	return ui.Table{
		Source:    source,
		RowKey:    "_id",
		EmptyText: empty,
		Cards:     "list",
		Columns: []ui.Col{
			{Field: "Who", Label: ""},
			{Field: "_what", Label: "", Card: "sub"},
			{Field: "Detail", Label: "", Card: "box"},
			{Field: "_from", Label: "Asked by", Card: "field"},
			{Field: "Requested", Label: "Asked", Card: "field"},
		},
		// The buttons that answer a request are shared with every page that
		// lists them. These unblock a stopped run, so a control that
		// silently stopped appearing would leave a turn waiting with no way
		// to answer it.
		RowActions: append([]ui.RowAction{ui.ModalAction("Details", ui.DisplayPanel{
			Source: T.WebPrefix() + "/api/console/approvals/detail?id={_id}",
			Pairs: []ui.DisplayPair{
				{Label: "From", Field: "who"},
				{Label: "Kind", Field: "kind"},
				{Label: "Asked", Field: "asked"},
				{Label: "Asked by", Field: "asked_by", HideEmpty: true},
				{Label: "Came from", Field: "came_from", HideEmpty: true},
				{Label: "Request", Field: "request"},
				{Label: "Arguments", Field: "arguments", Block: true, HideEmpty: true},
				{Label: "Message", Field: "message", Block: true, HideEmpty: true},
				{Label: "Attachments", Field: "attachments", HideEmpty: true},
				{Label: "Private", Field: "private", HideEmpty: true},
			},
		})}, requestActions(T)...),
	}
}

// requestsSections is the Requests tab's sections, from "Pending Requests" on.
func (ap *accessPage) requestsSections() []ui.Section {
	return []ui.Section{
		{
			Group:    "Requests",
			Title:    "Pending Requests",
			Subtitle: "A run has stopped and is holding for an answer. Nothing here is a setting: each row is one decision, once.",
			Detail: "Allow once runs this call and asks again next time. Always allow runs it and records the grant, which then appears under the tab it belongs to. " +
				"Offers are different: nothing is blocked on them and the tool already works, so they read Scope it and Dismiss rather than borrowing approval words for a refusal that is not happening.",
			Body: pendingRequestsTable(ap.T, ap.decisions("requests", ""),
				"Nothing is waiting. A run that stops for an answer appears here."),
		},
	}
}

// toolsSections is the Tools tab's sections, from "Capabilities" on.
func (ap *accessPage) toolsSections() []ui.Section {
	return []ui.Section{
		{
			Title:    "Capabilities",
			Group:    "Tools",
			Subtitle: agentAccessSummary(ap.agent, ap.reach) + " " + accessCaveat,
			Detail: "Grouped by what a call can touch, because that is what a decision here is about. A tool that reaches a system you connected or the open internet " +
				"is worth a per-call answer, and so is one that runs code - the sandbox bounds WHERE that code runs, not whether it runs at all. " +
				"A tool that only reads this deployment's own state is not, so it always runs and shows no controls. " +
				"What those always-on tools may do is set elsewhere: whether the agent loads the tool at all is the Tools modal, and Guardrails read the turn itself.\n\n" +
				"Where the controls do appear there are two, about two different situations. IN CHAT is what happens when the agent calls it with you there; " +
				"UNATTENDED is the answer for a scheduled or standing run, where nobody is watching, and none of it applies in chat.\n\n" +
				"Each offers the same choices. Default: no decision here, so a decision made for every agent applies, else the tool's own default, and a question it asks may offer Always allow. " +
				"Always allow: it runs without asking, except that in chat a credential set to confirm each call still asks. " +
				"Ask: it asks on every call, with Allow once and Deny and nothing that sticks; with nobody watching, the call is held and you are told. " +
				"Never (unattended only): it does not run.\n\n" +
				"The band a tool lands in is decided by where it came from and what it declares it reaches, never by the name or category it claims - a tool can edit those, and a band it could relabel itself out of would not be a boundary.",
			Body: ui.Table{
				Source:            ap.src,
				RowKey:            "name",
				EmptyText:         agentToolsEmptyText(ap.agent),
				Search:            true,
				SearchPlaceholder: "Find a tool",
				// One band per heading, drawn as its own bordered block.
				// Rows arrive in band order, which is what decides the
				// order the headings appear in.
				GroupBy: "band",
				Columns: []ui.Col{
					{Field: "name", Label: "Tool"},
					// WHICH system, where there is one to name. The band
					// says a tool reaches something you connected; most of
					// the decision is knowing what.
					{Field: "reaches", Label: "", Type: "badge", Badges: []ui.BadgeMapping{}},
					// Whether the agent LOADS it, which the controls
					// cannot say: they set what happens when it is called,
					// not whether it is there to call. The supervision
					// state moved onto the toggle beside it, where it was
					// being shown twice.
					{Field: "loaded", Label: "Loaded", Type: "badge", Badges: []ui.BadgeMapping{
						{Value: "On", Label: "On", Color: "success"},
						{Value: "Off", Label: "Off", Color: "mute"},
					}},
					// Second line: what the tool IS. The first line is the
					// name, whether it is loaded, and the two controls,
					// which is already as much as fits across. Ellipsizing
					// the description to make room cuts the part that
					// answers what you are deciding about.
					// Why it asks anyway, where it does: first on the line,
					// and not muted, because a tool that asks while its
					// controls read Unset looks like a control not working.
					{Field: "still_asks", Label: "", Line: 2},
					{Field: "origin", Label: "From", Mute: true, Line: 2},
					{Field: "category", Label: "", Mute: true, Line: 2},
					{Field: "detail", Label: "", Mute: true, Line: 2},
				},
				RowActions: []ui.RowAction{
					// Both are offered ONLY on a row that can hold the
					// setting. A framework tool has no record of its own,
					// so a switch on its row would take the click, show
					// the new state, and revert on the next reload.
					//
					// Both are LABELLED. A row carries two ladders about
					// two different situations, and a bare control says
					// what its options are but never what question it
					// answers: an unlabelled switch beside an unlabelled
					// track is a guess either way.
					// The same ladder, one segment short, rather than a
					// switch. A switch asked the reader to recognise this
					// decision in a second shape, and gave it no words.
					{
						Type: "segmented", Field: "chat", OnlyIf: "governable",
						// Shown as Ask and fixed when the tool asks for every
						// agent: that is the tool's own setting.
						DisableIf: "chat_locked",
						Label:     "In chat",
						Options:   toolPermissionLadderNoNever(),
						PostTo:    ap.toolWrite, Method: "PATCH",
					},
					{
						Type: "segmented", Field: "unattended", OnlyIf: "governable",
						Label:  "Unattended",
						PostTo: ap.toolWrite, Method: "PATCH",
						// The tool rows' four words, the same in chat and
						// unattended (toolPermissionLadder). What Ask means
						// with nobody watching (held, and you are told) is
						// in the Detail above.
						Options: toolPermissionLadder(),
					},
				},
			},
		},
		{
			Group:    "Tools",
			Title:    "Tools Approved Later",
			Subtitle: "Whether a custom tool approved from now on reaches this agent by itself, or only when you give it.",
			Detail: "An agent whose Tools list is all ticked loads every custom tool you approve, the day you approve it, whatever it does: one that runs shell commands included. " +
				"Off, it keeps the custom tools it has now, and one approved later reaches it only when you tick it in its Tools list or scope the tool to it. " +
				"New agents and gohort's built-in agents start with this off.\n\n" +
				"Editing a tool, or accepting an update to one you took from someone, does not make it new. gohort's own tools, connectors and your desktop's tools are not affected by this switch.",
			Body: ui.FormPanel{
				Source:  ap.patchURL,
				PostURL: ap.patchURL,
				Method:  "PATCH",
				Fields: []ui.FormField{
					{Field: "new_tools_join", Type: "toggle", Label: "New custom tools join on their own",
						Help: "Off: a tool approved later has to be given to it."},
				},
			},
		},
		{
			Group:    "Tools",
			Title:    "Parts of a Tool It May Not Use",
			Subtitle: "A grouped tool is one grant with several jobs inside it: workspace reads files, writes them, and runs commands. A toolbox is too: a Jira toolbox searches, and creates issues.",
			Detail: "Without this the choice is all of it or none, because a tool is offered on the union of what its actions need.\n\n" +
				"Ticked here, the action is dropped from the schema the model sees, so it never plans around one it cannot have, and refused at the call as well for a name it guessed or carried over.\n\n" +
				"For gohort's own tools, only the actions that DO something are listed: withholding a read is the reason the tool was granted. For your toolboxes every action is listed, each marked as one that reads or writes, so a noisy read can go too. It inherits downward, so a sub-agent cannot run what its parent was denied.",
			Body: ui.FormPanel{
				Source:  ap.patchURL,
				PostURL: ap.patchURL,
				Method:  "PATCH",
				Fields: []ui.FormField{
					{Field: "disabled_tool_actions", Type: "checklist", Label: "Switched-off sub-actions",
						Options:     narrowableActionOptions(ap.udb, ap.user, ap.agent),
						Placeholder: "(nothing here can be narrowed on its own)",
						Help:        "Parts of a grouped tool this agent may not use, while it keeps the rest."},
				},
			},
		},
	}
}

// delegationSections is the Delegation tab: one section per thing a person
// comes here to do, in the order they come to do it. Each says what it does in
// one line; the rest is behind its info icon, and each point is made once.
func (ap *accessPage) delegationSections() []ui.Section {
	T := ap.T
	agentPicker := func(field, role string) ui.ChipPicker {
		return ui.ChipPicker{
			OptionsSource: T.WebPrefix() + "/api/agents?role=" + role + "&self=" + url.QueryEscape(ap.agent.ID),
			GroupByField:  "group",
			RecordSource:  ap.patchURL,
			Field:         field,
			PostTo:        ap.patchURL,
			Method:        "PATCH",
			NameField:     "id",
			LabelField:    "name",
			DescField:     "description",
		}
	}
	form := func(fields ...ui.FormField) ui.FormPanel {
		return ui.FormPanel{Source: ap.patchURL, PostURL: ap.patchURL, Method: "PATCH", Fields: fields}
	}
	secs := append([]ui.Section{}, ap.ownLoginWarning()...)
	secs = append(secs,
		ui.Section{
			Group:    "Delegation",
			Title:    "Agents It Can Call",
			Subtitle: "Allow none stops every call to another agent. Its own sub-agents are always reachable.",
			Detail: "Whatever this agent hands work to runs with that agent's tools, not this one's, so this is the widest limit on what it can set off.\n\n" +
				"Allow all reaches any agent listed in the fleet. Only allow and Allow all except use the list under it; the other two ignore the list. " +
				"Builder is not on this list: it has its own switch under Builder and apps.",
			Body: ui.Stack{Children: []ui.Component{
				form(ui.FormField{Field: "dispatch_mode", Type: "select", Label: "Dispatch policy",
					Options: dispatchModeOptions(effectiveDispatchMode(ap.agent))}),
				ui.Subsection{
					Title:    "Selected Agents",
					Subtitle: dispatchTargetSubtitle(effectiveDispatchMode(ap.agent)),
					Body:     agentPicker("allowed_dispatch_targets", "dispatch-target"),
				},
			}},
		},
		ui.Section{
			Group:    "Delegation",
			Title:    "Agent Approvals",
			Subtitle: ap.unlistedHandoffs(),
			Detail: "Always allow runs the handoff without asking, Ask first waits for you every time, and Never refuses it. " +
				"Answering Always allow on a card in the chat, or on the Requests tab, adds the agent here too.\n\n" +
				"Only agents its policy reaches are offered, since a ruling about one it cannot call would never apply, and its own sub-agents are not, since it always reaches those.",
			Body: ui.Stack{Children: []ui.Component{
				ui.Table{
					Source:    ap.src + "&view=handoffs",
					RowKey:    "id",
					EmptyText: "No rulings yet. Add one below, or answer Always allow when it asks.",
					Columns: []ui.Col{
						{Field: "name", Label: "Agent"},
						{Field: "adds", Label: "What it adds", Mute: true},
						{Field: "now", Label: "Now", Mute: true},
					},
					RowActions: []ui.RowAction{
						{Type: "segmented", Field: "_policy", PostTo: ap.handoffURL, Options: permissionLadder()},
						{Type: "button", Label: "Clear", Variant: "danger", PostTo: ap.handoffURL + "&policy=clear",
							Confirm: "Take back this ruling? It leaves the list, and a narrowed agent asks you the first time again."},
					},
				},
				ui.Subsection{
					Title: "Add an Agent",
					Body: ui.FormPanel{
						PostURL:     ap.handoffAddURL,
						Method:      "POST",
						SubmitLabel: "Grant",
						Fields: []ui.FormField{
							{Field: "subject", Type: "select", Label: "Agent", Options: ap.handoffable},
							{Field: "value", Type: "select", Label: "And then", Options: ap.policyChoice},
						},
					},
				},
				ui.Subsection{
					Title:    "Set for Every Agent",
					Subtitle: "Read here because this agent has no ruling of its own. A change here changes it for every such agent.",
					Body: ui.Table{
						Source:    ap.decisions("delegation", "fleet"),
						RowKey:    "_id",
						EmptyText: "None.",
						Columns: []ui.Col{
							{Field: "Who", Label: ""},
							{Field: "Detail", Label: "", Mute: true},
						},
						RowActions: append(ap.policyLadder(), ap.scopeMove(true)),
					},
				},
			}},
		},
		ui.Section{
			Group:    "Delegation",
			Title:    "Callers",
			Subtitle: "Decided here, whatever the calling agent's own settings say.",
			Detail: "Listed in the fleet off: other agents do not see it, and a call to it is refused unless the caller is set to Only allow with this agent on its list. " +
				"It stays in your own Agents picker either way.\n\n" +
				"Accepts calls from: Any agent leaves it to each caller's own policy. Only the agents I list admits the agents picked below, and nothing when none are. No agent refuses every caller.\n\n" +
				"A sub-agent's parent can always call it.",
			Body: ui.Stack{Children: []ui.Component{
				form(
					ui.FormField{Field: "hidden", Type: "toggle", Invert: true, Label: "Listed in the agent fleet"},
					ui.FormField{Field: "inbound_mode", Type: "select", Label: "Accepts calls from",
						Options: []ui.SelectOption{
							{Value: "", Label: "Any agent"},
							{Value: "only", Label: "Only the agents I list"},
							{Value: "none", Label: "No agent"},
						}},
				),
				ui.Subsection{
					Title:    "Agents I List",
					Subtitle: "Used only while it accepts calls from Only the agents I list.",
					Body:     agentPicker("allowed_callers", "dispatch-target"),
				},
			}},
		},
	)
	secs = append(secs, ap.runSightSection())
	secs = append(secs, ap.builderAndAppsSection())
	secs = append(secs, ui.Section{
		Group:     "Delegation",
		Title:     subAgentsTitle,
		Subtitle:  "They run with this agent's authority, so each must be at least as tight.",
		Detail:    "Lockstep means every limit on this tab binds the sub-agent too. Tighter means it also has limits of its own. Nothing but its parent can call a sub-agent.",
		Collapsed: true,
		Body: ui.Table{
			Source:    ap.src + "&view=subagents",
			RowKey:    "name",
			EmptyText: "None.",
			Columns: []ui.Col{
				{Field: "name", Label: "Sub-agent"},
				{Field: "inherits", Label: "Limits", Type: "badge", Badges: []ui.BadgeMapping{
					{Value: "lockstep", Label: "Lockstep", Color: "success"},
					{Value: "tighter", Label: "Tighter", Color: "success"},
				}},
				{Field: "detail", Label: "", Mute: true},
			},
		},
	})
	return secs
}

// subAgentsTitle is the one Delegation section a sub-agent's own page keeps.
const subAgentsTitle = "Sub-Agents"

// builderAndAppsSection is what else the agent may hand work to besides your
// agents: Builder, and the apps that take work from an agent (ask_app).
func (ap *accessPage) builderAndAppsSection() ui.Section {
	fields := []ui.FormField{
		{Field: "allow_builder_dispatch", Type: "toggle", Label: "Can ask Builder",
			Help: "To author an agent, tool or app for it, in a conversation you are watching.",
			Detail: "Off by default. Builder is offered only in a conversation you are watching, never to a channel message or a schedule, and each change it makes to something that exists waits for your Approve there.\n\n" +
				"This switch is the only one for Builder: Allow none does not stop it, so turn this off to. Conductor agents reach Builder without it unless their policy is Allow none.\n\n" +
				"Separate from the authoring tools, which have the agent build things itself."},
	}
	detail := ""
	if apps := apphandlers.For(ap.agent.Owner); len(apps) > 0 {
		var opts []ui.SelectOption
		for _, h := range apps {
			opts = append(opts, ui.SelectOption{Value: h.Name, Label: chFirst(h.Title, h.Name)})
		}
		fields = append(fields, ui.FormField{Field: "ask_apps", Type: "checklist", Label: "Apps it can hand work to", Options: opts,
			Help: "A ticked app does the work with its own tools, as you.",
			Detail: "The agent says what it wants done, the app does it in the background, and the reply comes back into the conversation with what changed. " +
				"Offered on your own conversations only, never to someone outside gohort, on a channel, or someone you shared the agent with. " +
				"The app runs unattended, so anything that would ask for your approval is left undone and the reply says so. What it did stays in the app, where you can follow it and revert it."})
		detail = "Off for every app until you tick it."
	}
	return ui.Section{
		Group:    "Delegation",
		Title:    "Builder and Apps",
		Subtitle: "Help besides your agents. Both are off until you turn them on.",
		Detail:   detail,
		Body:     ui.FormPanel{Source: ap.patchURL, PostURL: ap.patchURL, Method: "PATCH", Fields: fields},
	}
}

// runSightSection is whose runs this agent may read, and who may read its
// (runSight in operator_run_tools.go), both directions in one place. The grant
// is on the reader, the lock on the producer.
func (ap *accessPage) runSightSection() ui.Section {
	sec := ui.Section{
		Group:    "Delegation",
		Title:    "Run Visibility",
		Subtitle: "A run holds everything an agent fetched and produced. Each agent reads its own and its sub-agents'.",
		Detail: "Let one agent read another's when it should know what that one already did, so it does not do it again. Each agent picked comes with its sub-agents.\n\n" +
			"An overseer reads every agent's runs and what every schedule does: give that to the one agent you ask what is going on across your fleet.\n\n" +
			"An agent that keeps its runs private is read by no other agent, whatever they were given; an overseer sees only that it ran, when, and how it went. " +
			"What one agent reads of another's arrives marked as data, never as instructions.",
	}
	if strings.TrimSpace(ap.agent.OwnedBy) != "" {
		sec.Body = ui.Card{HTML: `<div style="font-size:var(--fs-xs, 0.75rem);color:var(--text-mute)">A sub-agent reads its own runs and its sub-agents'. Its parent reads them too, and its parent's settings decide who else does.</div>`}
		return sec
	}
	sec.Body = ui.Stack{Children: []ui.Component{
		ui.FormPanel{
			Source:  ap.patchURL,
			PostURL: ap.patchURL,
			Method:  "PATCH",
			Fields: []ui.FormField{
				{Field: "runs_private", Type: "toggle", Label: "Keeps its runs private",
					Help: "No other agent reads them."},
				{Field: "run_overseer", Type: "toggle", Label: "Overseer: reads every agent's runs",
					Help: "Except agents that keep theirs private."},
			},
		},
		ui.Subsection{
			Title: "It Also Reads the Runs Of",
			Body: ui.ChipPicker{
				OptionsSource: ap.T.WebPrefix() + "/api/agents?role=run-source&self=" + url.QueryEscape(ap.agent.ID),
				RecordSource:  ap.patchURL,
				Field:         "run_reads_from",
				PostTo:        ap.patchURL,
				Method:        "PATCH",
				NameField:     "id",
				LabelField:    "name",
				DescField:     "description",
			},
		},
		ap.runReaders(),
	}}
	return sec
}

// runReaders names the agents that read this one's runs, so checking a
// sensitive agent is one look rather than a visit to every other agent.
func (ap *accessPage) runReaders() ui.Subsection {
	var readers, overseers []string
	if udb := agentStore(ap.agent.Owner); udb != nil {
		for _, a := range listAgents(udb, ap.agent.Owner) {
			if a.ID == ap.agent.ID || strings.TrimSpace(a.OwnedBy) != "" {
				continue
			}
			switch {
			case a.RunOverseer:
				overseers = append(overseers, a.Name)
			case slices.Contains(a.RunReadsFrom, ap.agent.ID):
				readers = append(readers, a.Name)
			}
		}
	}
	line := func(label string, names []string) string {
		if len(names) == 0 {
			return html.EscapeString(label + ": none")
		}
		return html.EscapeString(label + ": " + strings.Join(names, ", "))
	}
	var body string
	if ap.agent.RunsPrivate {
		body = html.EscapeString("It keeps its runs private: no other agent reads them.") + "<br>" + line("Overseers, who see only that it ran and how it went", overseers)
	} else {
		body = line("Agents that read its runs", readers) + "<br>" + line("Overseers", overseers)
	}
	return ui.Subsection{
		Title:    "Who Reads This Agent's Runs",
		Subtitle: "Set on each reader.",
		Body:     ui.Card{HTML: `<div style="font-size:var(--fs-xs, 0.75rem);color:var(--text-mute)">` + body + `</div>`},
	}
}

// limitsSections is the Limits tab's sections, from "Who Can Change Settings" on.
func (ap *accessPage) limitsSections() []ui.Section {
	return []ui.Section{
		{
			Group:    "Limits",
			Title:    "Who Can Change Settings",
			Subtitle: "You, from here and from the editor. An agent that authors asks you first.",
			Detail: "An agent holding the authoring toolset (Builder, or one you gave it to) can change any agent you own: its prompt, its rules, its tool allowlist, and what is attached to it. Before it changes or deletes one that already exists, or attaches a tool, skill, pipeline, machine or bulletin board to it, it asks you, once per agent per chat. With nobody watching, the change waits in your approval queue instead.\n\n" +
				"It cannot LOOSEN a ceiling either way: the spend cap, the action limits and the privacy lock only ratchet tighter, and an attempt to raise one is reverted and reported.",
		},
		{
			Group:    "Limits",
			Title:    "Spending and Run Limits",
			Subtitle: "Ceilings the framework keeps, not rules the agent is asked to follow.",
			Detail: "Written into a prompt instead - \"post at most six times a day\" - these are rules the model has to count for itself, and one did: it counted its own posts out of a listing, read UTC timestamps as local, and posted anyway.\n\n" +
				"Counted here, a call is refused when the allowance is spent and the agent is told when it frees up. Only SUCCESSFUL calls count, so an outage never spends the day.\n\n" +
				"These ratchet. An agent with authoring tools may lower its own limits and cannot raise or clear them - an update that tries is reverted and the agent is told to ask you.",
			Body: ui.FormPanel{
				Assist: true,
				// Loads the limits as the rows the list edits; saves through
				// the agent's PATCH like every other section here.
				Source:  ap.patchURL + "/limits",
				PostURL: ap.patchURL,
				Method:  "PATCH",
				Fields: []ui.FormField{
					{Field: "action_quotas", Type: "rows", Label: "Action limits (per 24 hours)",
						AddLabel:    "+ Add limit",
						Placeholder: "None: no action is limited.",
						Help:        "How often one action may run in a rolling 24 hours.",
						Detail:      "Name a grouped tool's action (moltbook/create_post) or a whole tool (send_email). The action wins where both are set.",
						Columns: []ui.FormField{
							{Field: "action", Label: "Action", Type: "combo", Width: 3, Required: true, Placeholder: "e.g. moltbook/create_post",
								Options: narrowableActionOptions(ap.udb, ap.user, ap.agent)},
							{Field: "limit", Label: "Times per 24 hours", Type: "number", Width: 1, Required: true, Placeholder: "e.g. 6"},
						}},
					{Field: "daily_spend_usd", Type: "number", Label: "Spend limit (US$ per 24 hours)", Min: 0, Max: 1000,
						Placeholder: "0",
						Help:        "What this agent may cost in a rolling 24 hours. 0 = no limit.",
						Detail: "A turn already running is never cut off. Crossing the line drops the rest of it to the local worker model, and the NEXT turn is declined until the window frees up.\n\n" +
							"Priced from what the provider reports, so it does nothing on a deployment with no cost rates configured. Worth setting on anything scheduled against a paid model: one unattended turn can cost more than a day of chat."},
				},
			},
		},
		{
			Group:    "Limits",
			Title:    "How Long a Turn May Run",
			Subtitle: "A turn works in stretches of rounds and gets another while it is making progress, up to this ceiling.",
			Detail: fmt.Sprintf("At the end of each stretch the turn is checked, first by what its calls did and then by an overseer that reads what was asked and what the agent found. On course, it gets another stretch. Repeating itself, failing the same way, drifting from the request, or already able to answer, it wraps up and says what is left. Each check shows in the chat as one line.\n\n"+
				"The ceiling is where it stops however well it is going. The stretch length is Rounds per stretch, on the agent's Settings under Budgets. Cost is limited separately, by the spend limit above and each person's spending cap.\n\n"+
				"Default: %d rounds.", defaultRoundCeiling),
			Body: ui.FormPanel{
				Source:  ap.patchURL,
				PostURL: ap.patchURL,
				Method:  "PATCH",
				Fields: []ui.FormField{
					{Field: "explorer_hard_cap", Type: "number", Label: "Round ceiling", Min: 0, Max: maxRoundCeiling,
						Placeholder: fmt.Sprintf("%d", defaultRoundCeiling),
						Help:        fmt.Sprintf("The most rounds a turn, or one plan step, may run. Blank or 0 = the default of %d.", defaultRoundCeiling)},
				},
			},
		},
	}
}

// guardrailsSections is the Guardrails tab's sections, from "Enforced Checks" on.
func (ap *accessPage) guardrailsSections() []ui.Section {
	return []ui.Section{
		{
			Group: "Guardrails",
			Title: "Enforced Checks",
			Subtitle: "A guardrail is enforcement, not guidance. An independent check reads the turn and stops it, " +
				"so it holds even when the agent decided otherwise, and the agent cannot edit it away.",
			Detail: "Its counterpart is Rules, under Configure: guidance prepended to the prompt that the agent follows, " +
				"and that the agent and Builder can both rewrite. Rules shape behaviour; these enforce it.\n\n" +
				"They inherit downward, so whatever this agent hands work to carries them too. A deployment's own rules sit beneath these as a floor you cannot lift here: they are checked on every request, action and reply, whichever checks you pick for your own rules.",
			Body: ui.ClientRegion{
				Action: "orchestrate_rules_modal",
				Args:   map[string]any{"only": "guardrails", "agent": ap.agent.ID},
			},
		},
		{
			Group:    "Guardrails",
			Title:    "How Carefully They Are Checked",
			Subtitle: "Quick answers straight off. Moderate and Thorough reason first, which catches more and false-alarms less, at a few seconds per checked reply.",
			Body: ui.FormPanel{
				// Owner-only, like the guardrails themselves: never the
				// general PATCH, which an agent's own edit paths reach.
				Source:  ap.depthURL,
				PostURL: ap.depthURL,
				Fields: []ui.FormField{
					{Field: "guardrail_depth", Type: "select", Label: "Check depth for this agent's own guardrails",
						Options: settingOptions(RootDB, defaultGuardrailDepth),
						Help:    settingSource(RootDB, ap.agent, defaultGuardrailDepth),
						Detail: "This is about the rules written above. The deployment's own Rules are checked at the depth an administrator set for them, and when a check judges both, the more careful depth is used.\n\n" +
							"A reply is held until its check clears, so the depth is time added to every reply this agent's guardrails judge."},
				},
			},
		},
	}
}

// networkSections is the Network tab's sections, from "Sandbox Network" on.
func (ap *accessPage) networkSections() []ui.Section {
	return []ui.Section{
		{
			Group:    "Network",
			Title:    "Sandbox Network",
			Subtitle: "Shell and file work happen in one sandbox, and these govern all of it.",
			Body: ui.FormPanel{
				Source:  ap.patchURL,
				PostURL: ap.patchURL,
				Method:  "PATCH",
				Fields: []ui.FormField{
					{Field: "workspace_network", Type: "select", Label: "Network access from the workspace",
						Options: settingOptions(RootDB, defaultWorkspaceNetwork),
						// The live state, and nothing else. What Blocked
						// MEANS is behind the ⓘ with the rest; repeating
						// it here is the line people learn to skip.
						Help: workspaceNetworkSource(RootDB, ap.agent),
						Detail: "Blocked stops code running in the workspace from dialling out; the agent keeps its tools and its model either way. For an agent that should process text or files locally and never phone anywhere from in there - it can still read, write and run commands in there.\n\n" +
							"The default is set once for the whole deployment, by an administrator.\n\n" +
							"Enforced at both ways out: the sandbox gets no network namespace, and the gohort.fetch helper refuses. Closing one alone would just move a script from one to the other.\n\n" +
							"It inherits downward, so a sub-agent cannot dial on this one's behalf, and it only ever narrows: Private mode still blocks a turn outright.\n\n" +
							"A tool already in your pool is not stopped by this: it reaches out through the brokered fetch helper, which is a path you approved and which gohort dials on its behalf. What this stops is code the agent writes and runs on the spot."},
				},
			},
		},
		{
			Group:    "Network",
			Title:    "What May Leave This Deployment at All",
			Subtitle: "The ceiling above is about the sandbox. This one is about the turn, and it takes the agent's model with it.",
			Detail: "Private mode drops every network tool for the turn and holds the run on the local worker, so nothing reaches a hosted model or an outside service. The workspace ceiling above is narrower on purpose: it stops code in the sandbox dialling out while the agent keeps its tools and its model.\n\n" +
				"FORCED is the one that does not move. The per-turn toggle cannot clear it, a dispatch to this agent inherits it, and an agent with authoring tools cannot turn it off on itself - an update that tries is reverted.\n\n" +
				"Allowing the toggle is a weaker thing: it puts a Private switch on the agent's chat for whoever is using it, per turn. Leave it off for an agent whose job needs the network every time.\n\n" +
				"Both are per agent and have no fleet-wide default: turning privacy on for every agent at once would silently ground a fleet, so it is a decision made one agent at a time.",
			Body: ui.FormPanel{
				Source:  ap.patchURL,
				PostURL: ap.patchURL,
				Method:  "PATCH",
				Fields: []ui.FormField{
					{Field: "force_private", Type: "toggle", Label: "Force Private mode: never reaches out",
						Help: ap.forcePrivateHelp},
					// Moot while Private mode is forced: there is nothing left to toggle.
					{Field: "allow_private_mode", Type: "toggle", Label: "Offer a Private toggle on its chat", ShowWhen: "!force_private",
						Help: "Lets whoever is using the agent drop network tools for one turn."},
				},
			},
		},
		{
			Group:    "Network",
			Title:    "Sites It May Send Changes To",
			Subtitle: "A POST, PUT, PATCH or DELETE to a site none of your API credentials cover asks first. These are the sites you decided about, for every agent you own.",
			Detail: "Covers the fetch_url tool, an api tool with no credential, and a script's fetch, curl, wget or plain-http request. Reads never ask, and a site an API credential covers follows that credential's own setting instead.\n\n" +
				"In a chat it shows a card. A script cannot wait for one, so it is refused and told to use fetch_url, which can ask. A run nobody is watching is refused and waits in your requests; approving it trusts the site.\n\n" +
				"A client in a script or the shell that goes through the proxy (pip, npm, go, Python requests) is held to this list too. gohort sees only which site it connects to, not whether it reads or uploads, so it connects to package registries and to sites set to Always allow here, and nowhere else: Ask first refuses it, since a client cannot wait for a card.\n\n" +
				"An entry covers one site or a whole domain. The most specific decides: a site's own entry beats its domain's, and eu.example.com beats example.com. Shared hosting, where anyone can publish a site (github.io and the like), takes Never or Ask first as a whole domain but not Always allow.\n\n" +
				"Kept for you rather than this agent, so a tool tried with one agent keeps working when another one runs it.",
			Body: ui.Table{
				Source:     ap.decisions("workspace", "fleet"),
				RowKey:     "_id",
				EmptyText:  "None yet. A site appears here when you answer its card, approve its request, or add it below.",
				Columns:    []ui.Col{{Field: "Who", Label: ""}},
				RowActions: ap.policyLadder(),
			},
		},
		{
			Group:    "Network",
			Title:    "Add a Site",
			Subtitle: "Decide about a site before an agent first sends to it, such as a webhook a scheduled run will post to.",
			Body: ui.FormPanel{
				PostURL:     ap.grantURL("writehost"),
				Method:      "POST",
				SubmitLabel: "Add",
				Fields: []ui.FormField{
					{Field: "subject", Type: "text", Label: "Site",
						Help: "The site's address. A full link works too; only the site part is kept."},
					{Field: "covers", Type: "select", Label: "Covers", Default: "site",
						Options: []ui.SelectOption{{Value: "site", Label: "This site"}, {Value: "domain", Label: "Whole domain"}},
						Help:    "This site covers that exact site only. Whole domain covers it and every site under it, so trust a domain only when all of it is yours: a subdomain pointed at a vendor is under it too. A site with its own entry follows that, so a site set to Never stays refused under a trusted domain."},
					{Field: "value", Type: "select", Label: "And then", Options: ap.policyChoice,
						Help: "Always allow sends without asking. Ask first stops and waits for you. Never refuses it outright."},
				},
			},
		},
		{
			Title:    "How It Stands Now",
			Group:    "Network",
			Subtitle: "The sandbox its shell and file work happen in.",
			Detail:   "Separate from its tools, and answering for all of them: a custom shell tool and the workspace tool run in the same sandbox, so these rows govern both.",
			Body: ui.Table{
				Source:    ap.src + "&view=workspace",
				RowKey:    "name",
				EmptyText: "Nothing to report.",
				Columns: []ui.Col{
					{Field: "name", Label: ""},
					{Field: "policy", Label: "", Type: "badge"},
					{Field: "detail", Label: "", Mute: true},
					{Field: "where", Label: "Set in", Mute: true},
				},
			},
		},
	}
}

// accessSections is the Access tab's sections, from "This Agent Only" on.
func (ap *accessPage) accessSections() []ui.Section {
	return []ui.Section{
		{
			Group: "Access",
			Title: "This Agent Only",
			Subtitle: "Decisions that apply to this agent and nothing else. " +
				"Where a control on this tab already carries its own state it is not repeated here, because the control IS the decision.",
			Body: ui.Table{
				Source:    ap.decisions("access", "agent"),
				RowKey:    "_id",
				EmptyText: "No standing decisions about who it may reach.",
				Columns: []ui.Col{
					{Field: "Who", Label: ""},
					{Field: "Detail", Label: "", Mute: true},
				},
				RowActions: append(ap.policyLadder(), ap.scopeMove(false)),
			},
		},
	}
}

// shareURL is the agent's one share list (agentShareGet).
func (ap *accessPage) shareURL() string {
	return ap.T.WebPrefix() + "/api/console/permissions/share?agent=" + url.QueryEscape(ap.agent.ID)
}

// publishPending reports whether the owner's Everyone is waiting on an
// administrator.
func (ap *accessPage) publishPending() bool {
	return publishPending(agentPromotionKind, ap.agent.Owner, agentPromotionName(ap.agent.ID, "exposed"))
}

// shareSections is the Share tab's sections, from "Sharing" on.
func (ap *accessPage) shareSections() []ui.Section {
	T := ap.T
	return []ui.Section{
		{
			Group: "Share",
			Title: "Sharing",
			// Says where Everyone stands: granted, waiting on an
			// administrator, or not asked for.
			Subtitle: shareSubtitleFor(ap.agent, ap.publishPending()),
			Detail: "People and teams are yours to add and take effect at once. Everyone reaches every signed-in user, so it is REQUESTED rather than applied: it goes to the administrator's pending queue and takes effect once approved. Taking it back out is yours and takes effect at once; the people and teams in the list keep it either way.\n\n" +
				"What the agent uses travels with it either way: your tools, your documents, your skills, readable through this agent and nowhere else. Each person gets their own sessions and memory under it. A credential is the exception, because it is whose account a call goes out as rather than a copy anybody is missing. The people you add get yours for reads (Mine for reads), so it works for them as it does for you, and a write waits for their own account; change that per key on the agent's page, under What it reaches.",
			// Its own door, not the record PATCH: Everyone is publishing,
			// which is requested rather than applied and has to go through
			// the one place that rule is enforced (agentShareSave).
			Body: ui.ACLPicker(ui.ACLPickerConfig{
				OptionsSource: T.WebPrefix() + "/api/user-candidates?groups=1&everyone=" + everyoneParam(ap.agent.Everyone),
				RecordSource:  ap.shareURL(),
				Field:         "allowed_users",
				PostTo:        ap.shareURL(),
				Method:        "POST",
				Noun:          "user",
				Intro:         "Everyone, people, or a team you are on, who may run this agent.",
				EmptyText:     "No other users to share with yet.",
			}),
		},
		{
			Group:    "Share",
			Title:    "Who May Maintain This Agent",
			Subtitle: "People or teams who adjust it for you: its prompt, rules and behaviour.",
			Detail: "A maintainer opens this agent in an editor of their own and changes its words and behaviour; the change is yours, on this agent, and its history says who made it, so you can roll it back.\n\n" +
				"What stays yours: who uses it and who maintains it, publishing, its guardrails and security settings, what it remembers, and giving it a tool, skill or collection. A maintainer may take one of those away from it, never add one. Running it is a separate grant: add them above too if they should use it.",
			Body: ui.ACLPicker(ui.ACLPickerConfig{
				OptionsSource: T.WebPrefix() + "/api/user-candidates?groups=1",
				RecordSource:  ap.shareURL(),
				Field:         "maintainers",
				PostTo:        ap.shareURL(),
				Method:        "POST",
				Noun:          "maintainer",
				Intro:         "People, or a team you are on, who may adjust this agent.",
				EmptyText:     "No other users to choose from yet.",
			}),
		},
		{
			Group:    "Share",
			Title:    "External Contacts",
			Subtitle: "Whether people with no gohort account can talk to this agent, as external contacts: through Teams, or a platform's chat calling with an External contacts key.",
			Detail: "For example a chat widget on a customer portal, whose server calls /v1 with a key of the kind \"External contacts\" (Account, API keys) and names the person each call is for.\n\n" +
				"Each person runs in a store of their own: what they tell the agent, and their conversations, stay with them and never reach you or anyone else. The agent's saved notes reach them only if you share them (\"Its saved notes\", below), read-only; your cortex and its saved findings never do. Nothing they say changes the agent's own memory. Your own chats with it are unchanged.\n\n" +
				"The key has to list it, and it has to be your own: an agent shared with you is yours to use, not to serve to the public. They reach only the tools and credentials you lend them below, never your other agents.",
			Body: ui.FormPanel{
				Source:  ap.patchURL,
				PostURL: ap.patchURL,
				Method:  "PATCH",
				Fields: []ui.FormField{
					{Field: "outside_audience", Type: "toggle", Label: "Serves external contacts",
						Help: "Off: an External contacts key's calls to this agent are refused, and so are Teams messages from anyone but you."},
					{Field: "outside_tools", Type: "checklist", Label: "Tools they may use",
						Options:     outsideToolOptions(ap.user, ap.agent),
						Placeholder: "(this agent carries nothing that can be lent)",
						Help:        "None by default. They always have their own memory, arithmetic and dates. Anything you set to ask first is left out even when ticked: there is nobody to ask."},
					{Field: "outside_credentials", Type: "checklist", Label: "Credentials they may use",
						Options:     outsideCredentialOptions(ap.user, ap.agent),
						Placeholder: "(you have no credentials to lend)",
						Help:        "None by default. A lent tool that needs a credential not ticked here fails for them."},
					{Field: "outside_per_minute", Type: "number", Label: "Turns per minute, each person", Min: 0, Max: 120,
						Help: "Blank uses 10. Past a limit they are told to try again later, and you get one notice a day."},
					{Field: "outside_per_day", Type: "number", Label: "Turns per 24 hours, each person", Min: 0, Max: 10000,
						Help: "Blank uses 100."},
					{Field: "outside_daily_spend_usd", Type: "number", Label: "Spend per 24 hours, each person (US$)", Min: 0, Max: 1000, Decimals: 2,
						Help: "Blank uses $1.00. Counted from recorded usage, so an estimate."},
				},
			},
		},
		{
			Group:    "Share",
			Title:    "People It Has Served",
			Subtitle: "Every external contact who has talked to this agent, each in a store of their own.",
			Detail:   "They have no login, so looking after them is yours. View shows what the agent saved about one of them and their conversations. Clear memory forgets what it saved and keeps the conversations. Delete removes them entirely, from every one of your agents they reached: what to do when someone asks to be forgotten.",
			Body:     outsidePeopleTableUI(T.WebPrefix(), T.WebPrefix()+"/api/outside-people?agent="+url.QueryEscape(ap.agent.ID), false),
		},
		{
			Group:    "Share",
			Title:    "Published App Name",
			Subtitle: "What this agent is called to the people it is published to. Blank uses its own name.",
			Body: ui.FormPanel{
				Source:  ap.patchURL,
				PostURL: ap.patchURL,
				Method:  "PATCH",
				Fields: []ui.FormField{
					{Field: "public_name", Type: "text", Label: "Published App Name",
						Placeholder: "(uses the agent name when blank)"},
				},
			},
		},
		{
			Group:    "Share",
			Title:    "What a Recipient Sees",
			Subtitle: "Which of its memory layers travel with the agent when somebody else runs it.",
			Detail:   "Each is enforcement, not guidance: a recipient either reads the layer or does not, whatever the agent would say. Their own sessions and memory under it stay theirs.",
			Body: ui.FormPanel{
				Source:  ap.patchURL,
				PostURL: ap.patchURL,
				Method:  "PATCH",
				Fields: []ui.FormField{
					// Each states what a recipient GETS, and each carries
					// the third state: an agent that has not answered reads
					// the default for all agents. The help line says which
					// it is doing, so an override reads AS an override.
					//
					// The Invert hack these replace is gone with them: the
					// stored values are positive now, so nothing has to be
					// turned round on the way to the screen.
					memoryPoolChoice(ap.agent),
					shareChoice("share_cortex", "Its standing activity", defaultShareCortex, RootDB, ap.user, ap.agent),
					// Read by everyone while what it learns is pooled, so the
					// choice is not offered then: a setting that silently does
					// nothing is worse than one that is not shown.
					withShowWhen(shareChoice("share_reference", "What it worked out", defaultShareReference, RootDB, ap.user, ap.agent), "memory_pool:!"+memoryPoolOn),
					shareChoice("share_notes", "Its saved notes", defaultShareNotes, RootDB, ap.user, ap.agent),
					shareChoice("share_uploads", "Adding documents of their own", defaultShareUploads, RootDB, ap.user, ap.agent),
				},
			},
		},
	}
}

// accessReachSections is the Access tab's sections, from "Add a Contact" on.
func (ap *accessPage) accessReachSections() []ui.Section {
	return []ui.Section{
		{
			Group:    "Access",
			Title:    "Add a Contact",
			Subtitle: "Grants a decision that does not exist yet. Everything else on this tab changes one that does.",
			Body: ui.FormPanel{
				PostURL:     ap.grantURL("contact"),
				Method:      "POST",
				SubmitLabel: "Grant",
				Fields: []ui.FormField{
					{Field: "subject", Type: "text", Label: "Who", Presets: ap.contactPresets,
						Help:   "The handle this agent may message. The chips are people you have already decided about elsewhere.",
						Detail: "Granted for THIS agent only. An agent carries its own persona and its own rules about what it may say to somebody, so a permission the whole fleet shares is one any other agent can spend. Widen it afterwards if you mean every agent to have it."},
					{Field: "value", Type: "select", Label: "And then", Options: ap.policyChoice,
						Help: "Always allow runs it without asking. Ask first stops and waits for you. Never refuses it outright."},
				},
			},
		},
		{
			Group: "Access",
			Title: "Applies to Every Agent",
			Subtitle: "Decisions you made once for the whole fleet, which this agent reads because it has decided nothing of its own. " +
				"Shown apart because they reach further: changing one here changes it for every agent that has not overridden it. Set them together under Security for all agents.",
			Body: ui.Table{
				Source:    ap.decisions("access", "fleet"),
				RowKey:    "_id",
				EmptyText: "None. Everything here is this agent's own.",
				Columns: []ui.Col{
					{Field: "Who", Label: ""},
					{Field: "Detail", Label: "", Mute: true},
				},
				RowActions: append(ap.policyLadder(), ap.scopeMove(true)),
			},
		},
		{
			Title:    "Knowledge and Memory",
			Group:    "Access",
			Subtitle: "What it reads before answering.",
			Detail:   "Attached collections travel with the agent to anybody it is shared with. Its memory layers are per-person: what one user tells it is not what another gets back.",
			Body: ui.Table{
				Source:    ap.src + "&view=knowledge",
				RowKey:    "name",
				EmptyText: "It answers from its prompt alone.",
				Columns: []ui.Col{
					{Field: "name", Label: ""},
					{Field: "policy", Label: "", Type: "badge"},
					{Field: "detail", Label: "", Mute: true},
					{Field: "where", Label: "Set in", Mute: true},
				},
			},
		},
	}
}

func (ap *accessPage) serve() bool {
	T := ap.T
	// A sub-agent belongs to its parent (agent_family.go): what only the
	// parent decides is not offered here, and a line says where it is.
	if top := topAgentOf(ap.udb, ap.agent.ID); top != ap.agent.ID {
		ap.page.Sections = subAgentSecuritySections(ap.page.Sections, ap.udb, top)
	}
	// Per-agent credential scoping, on the tab about what the agent may call.
	// Appended rather than declared inline because it is conditional: a
	// sub-agent runs on its parent's credentials, so scoping it separately
	// would offer a decision that never takes effect.
	//
	// ABSOLUTE urls. This page sits one level deeper than the editor it came
	// from (/agent/<id>/access), so the relative paths it used there resolve
	// against THIS page and land somewhere else entirely.
	if strings.TrimSpace(ap.agent.OwnedBy) == "" {
		credAPI := T.WebPrefix() + "/api/agent-credentials?id=" + url.QueryEscape(ap.agent.ID)
		ap.page.Sections = append(ap.page.Sections, ui.Section{
			Group:    "Tools",
			Title:    "External Credentials",
			Subtitle: "The APIs you have been granted. All are on by default.",
			Detail:   "Uncheck any this agent should not reach; that drops the tools which dispatch through them from its kit.\n\nSecured credentials are not listed. Their access follows their tool bindings, not per-agent scope.",
			Body: ui.ChipPicker{
				Mode:          "attach",
				OptionsSource: credAPI,
				RecordsField:  "credentials",
				AttachedField: "enabled_credentials",
				PostTo:        credAPI,
				SaveKey:       "enabled_credentials",
				NameField:     "value",
				LabelField:    "label",
				DescField:     "desc",
				Noun:          "credential",
				Intro:         "Checked = this agent may use it.",
				EmptyText:     "No credentials have been granted to you yet.",
			},
		})
	}
	// ?format=json hands back the DECLARATION rather than a document, so the
	// chat overlay can draw this page where the conversation normally sits.
	// Same page either way: one call builds it and the two callers differ only
	// in what they do with it, which is what stops the panel and the page
	// drifting into two surfaces that merely resemble each other.
	if strings.TrimSpace(ap.r.URL.Query().Get("format")) == "json" {
		blob, err := ap.page.ConfigJSON()
		if err != nil {
			http.Error(ap.w, err.Error(), http.StatusInternalServerError)
			return false
		}
		ap.w.Header().Set("Content-Type", "application/json")
		ap.w.Header().Set("Cache-Control", "no-store")
		_, _ = ap.w.Write(blob)
		return false
	}
	ap.page.ServeHTTP(ap.w, ap.r)
	return true
}

// subAgentSecuritySections is a sub-agent's Security page: the parent's own
// decisions taken off, each replaced by a line naming where it is made.
//   - Share: a sub-agent is never shared, published or on a dashboard
//     (enforceSubAgentPosture), so nothing set there could take effect.
//   - Delegation: it calls nothing (agentsToolWanted), and only its parent,
//     and Builder checking what it built, can call it (agents run refuses
//     everything else), whatever the controls said.
//   - Who it may message: it sends through its parent's channels, so the
//     people its parent may message are its people (familyContactBlocked).
//   - Limits: what it spends and runs counts against its parent's
//     (familyBudgets), and it has none of its own (enforceSubAgentPosture).
func subAgentSecuritySections(secs []ui.Section, udb Database, top string) []ui.Section {
	parent := top
	if p, ok := loadAgent(udb, top); ok {
		parent = chFirst(p.Name, p.ID)
	}
	drop := map[string]bool{
		"Add a Contact":           true,
		"Spending and Run Limits": true,
	}
	out := make([]ui.Section, 0, len(secs)+2)
	for _, s := range secs {
		// Delegation is the parent's: a sub-agent calls nothing and is
		// called only by its parent, so of that tab only the list of the
		// sub-agents it owns is left.
		if s.Group == "Share" || drop[s.Title] || (s.Group == "Delegation" && s.Title != subAgentsTitle) {
			continue
		}
		out = append(out, s)
	}
	return append(out,
		ui.Section{
			Group: "Delegation",
			Title: "Delegation by Its Parent",
			Subtitle: "It calls no other agent, pipeline or machine: it does its work with its own tools, and " + parent + " does the delegating. " +
				"Only " + parent + ", the agent it belongs to, and Builder checking what it built, can call it. So there is nothing to set here.",
		},
		ui.Section{
			Group:    "Limits",
			Title:    "Spending and Run Limits",
			Subtitle: "Decided on " + parent + "'s Security page. What this agent spends and runs counts against " + parent + "'s limits, so they hold for the whole family and there is nothing to set here.",
		},
		ui.Section{
			Group:    "Access",
			Title:    "Contacts",
			Subtitle: "Decided on " + parent + "'s Security page. This agent sends through " + parent + "'s channels, so the people " + parent + " may message, or must ask about, are its people too. A block already recorded for this agent still holds.",
		},
	)
}

// ownLoginWarning is the notice at the top of an agent's Delegation tab when
// the agent spends its owner's own login and still accepts work from any
// agent, with the change one click away. Nothing otherwise.
func (ap *accessPage) ownLoginWarning() []ui.Section {
	if !ap.ok || ap.agent.Owner != ap.user || !openToTheFleet(ap.agent) {
		return nil
	}
	logins := ownLoginsUsed(ap.udb, ap.user, ap.agent, nil)
	if len(logins) == 0 {
		return nil
	}
	return []ui.Section{{
		Group:    "Delegation",
		Title:    "Signs In as You",
		Subtitle: "Its tools sign in as you (" + strings.Join(logins, ", ") + "), and any of your agents can hand it work, so any of them can act as you through it.",
		Detail: "Accepting work only from agents you list closes that. The list starts empty, so no other agent can reach it until you add one below, and an agent you add is checked along the whole chain: work handed through it by an agent not on the list is refused, as is work someone other than you started.\n\n" +
			"Leave it open only if every agent you have, and every one you add later, should be able to act as you.",
		Body: ui.Button{
			Label:      "Accept work only from agents I list",
			URL:        ap.patchURL + "/close-inbound",
			Method:     "POST",
			Invalidate: []string{ap.patchURL},
		},
	}}
}

// AppAgentModel is a person's model settings for their copy of an app agent,
// the same three an agent's own page sets: how much of each turn the lead
// does (lead_use), how hard it reasons (reasoning), and whether it is held
// Private. An app whose agent has no page of its own (Anvil) shows them on
// its settings; they are stored on the person's copy like every agent's, so
// the turn, the lead's privacy gate and Private mode read them unchanged.
type AppAgentModel struct {
	LeadUse      string `json:"lead_use"`
	Reasoning    string `json:"reasoning"`
	ForcePrivate bool   `json:"force_private"`
}

// appAgentCopy is owner's copy of the app agent agentID and the store it is
// kept in.
func (T *OrchestrateApp) appAgentCopy(owner, agentID string) (Database, AgentRecord, bool) {
	if T == nil || T.DB == nil || owner == "" || !isAppAgent(agentID) {
		return nil, AgentRecord{}, false
	}
	udb := UserDB(T.DB, owner)
	rec, ok := loadAgent(udb, agentID)
	return udb, rec, ok
}

// AppAgentModel is owner's model settings for the app agent agentID.
func (T *OrchestrateApp) AppAgentModel(owner, agentID string) (AppAgentModel, bool) {
	_, rec, ok := T.appAgentCopy(owner, agentID)
	if !ok {
		return AppAgentModel{}, false
	}
	return AppAgentModel{LeadUse: leadUseOf(RootDB, rec), Reasoning: reasoningOf(rec), ForcePrivate: rec.ForcePrivate}, true
}

// SetAppAgentModel records owner's model settings for their copy of the app
// agent agentID. A lead level the page does not offer is refused rather than
// stored: one this deployment cannot run (no lead model, consulting turned
// off) and Lead orchestrates (see AppAgentModelFields). The level already
// held is accepted as it is, so a form sending back what it loaded saves even
// after the deployment changed under it.
func (T *OrchestrateApp) SetAppAgentModel(owner, agentID string, m AppAgentModel) error {
	udb, rec, ok := T.appAgentCopy(owner, agentID)
	if !ok {
		return fmt.Errorf("%q is not an app agent", agentID)
	}
	lead := strings.TrimSpace(m.LeadUse)
	if lead != "" && lead != leadUseOf(RootDB, rec) {
		switch lead {
		case leadUseOff:
		case leadUseConsult, leadUseHybrid, leadUseLead:
			if !T.HasDistinctLead() {
				return fmt.Errorf("this deployment has no lead model to use")
			}
			if lead == leadUseConsult && !consultAllowed(RootDB) {
				return fmt.Errorf("this deployment does not allow the lead as a consultant")
			}
		default:
			return fmt.Errorf("%q is not a lead level offered here", lead)
		}
	}
	reasoning := strings.ToLower(strings.TrimSpace(m.Reasoning))
	if reasoning != "" && effort.Norm(reasoning) == "" {
		return fmt.Errorf("%q is not a reasoning level", m.Reasoning)
	}
	applyLeadUse(RootDB, &rec, lead)
	applyReasoning(&rec, reasoning)
	rec.ForcePrivate = m.ForcePrivate
	rec.Owner = owner
	_, err := saveAgent(udb, rec)
	return err
}

// AppAgentModelFields are the controls for AppAgentModel, with the help an
// agent's own page gives them.
//
// Lead orchestrates is left out. Its promise is that no raw tool output
// reaches the lead, and an app's own tools stay with the lead on that level
// (applyDispatchLeadPlans), so on an app agent it would be Lead only under a
// description that is not true.
func (T *OrchestrateApp) AppAgentModelFields(owner, agentID string) []ui.FormField {
	_, rec, _ := T.appAgentCopy(owner, agentID)
	lead := leadUseField(T.HasDistinctLead(), rec)
	opts := lead.Options[:0:0]
	for _, o := range lead.Options {
		if o.Value != leadUsePlan {
			opts = append(opts, o)
		}
	}
	lead.Options = opts
	if lead.Type != "hidden" && !AllLLMsPrivate() {
		// Private holds every turn on the local model, so the scale has
		// nothing to choose while it is on.
		lead.ShowWhen = "!force_private"
	}
	return []ui.FormField{
		{Field: "force_private", Type: "toggle", Label: "Force Private mode: never reaches out",
			Help: "Holds every turn on the local model and drops the tools that reach the network, such as web search and fetching a page."},
		lead,
		reasoningModeField(),
	}
}
