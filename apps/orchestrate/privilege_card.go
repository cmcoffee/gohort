package orchestrate

import (
	"encoding/json"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/tools/temptool"
)

// The inline privileges card. When an authoring tool creates or changes an
// agent, the powers that agent now holds — which tools it may call unattended,
// whether it can schedule, author, or be published — were only visible after
// the fact, in the Permissions pane and the agent editor. So the build happened
// in one place and its consequences were reviewed in another, and the common
// path was to never review them at all: the first sign that a tool needed a
// human was an unattended fire refusing it days later.
//
// This puts the same governed records in the conversation that produced them.
// The card is a VIEW, not an authority: every control POSTs to
// /api/console/privileges, which re-checks ownership server-side and writes the
// same AgentRecord fields the pane edits. The model can emit the card; only the
// user can resolve it. Same posture as the credential_setup and agent_approval
// cards (see emitCredentialSetupCard / ToolSession.ApprovalPrompt).

// privilegeGrant is one row on the card: a tool the agent may call, or a
// capability flag it holds.
type privilegeGrant struct {
	Name   string `json:"name"`
	Detail string `json:"detail"`
	// Policy is what happens on an UNATTENDED run:
	//   auto  — runs without asking (nothing configured to ask)
	//   allow — consequential, but pre-authorized (in AutoApproveTools, its
	//           own or an agent's above it)
	//   ask   — consequential and NOT pre-authorized: refused and queued
	// Only allow/ask are editable; auto has nothing to decide.
	Policy string `json:"policy"`
	// New marks a row the save that raised the card granted or changed,
	// so the card says what is new instead of only listing everything the
	// agent holds, which read as a request nobody had made.
	New bool `json:"new,omitempty"`
}

// privilegeFlag is one capability toggle (conductor tools, authoring, publish).
type privilegeFlag struct {
	Field string `json:"field"`
	Label string `json:"label"`
	On    bool   `json:"on"`
	// Locked marks a flag the card must not offer to change — a sub-agent's
	// posture is pinned by the framework, and showing a toggle that silently
	// won't take is worse than showing none.
	Locked bool `json:"locked,omitempty"`
	// New marks a flag the save turned on.
	New bool `json:"new,omitempty"`
}

// privilegeToolRows classifies every tool the agent can reach into card rows.
// bundled carries the temp tools the authoring call just committed, which are
// not yet resolvable through the registry — they're classified from the record
// in hand.
func privilegeToolRows(sess *ToolSession, rec AgentRecord, bundled []TempTool) []privilegeGrant {
	approved := map[string]bool{}
	for _, t := range rec.AutoApproveTools {
		approved[strings.TrimSpace(t)] = true
	}
	// A sub-agent holds what was granted above it, as the gate reads it
	// (autonomousApprovedSet), and nothing more: its parent's grants, not
	// its parent's whole toolset. The card used to show every consequential
	// tool of a sub-agent as running freely "via parent", which the gate no
	// longer does.
	inherited := map[string]bool{}
	if parent := strings.TrimSpace(rec.OwnedBy); parent != "" && sess != nil && sess.DB != nil {
		inherited = autonomousApprovedSet(sess.DB, parent)
	}

	byName := map[string]*TempTool{}
	// The user's stored tools first, then the ones this call just committed on
	// top — an update that rewrote a tool must be judged on what it is NOW.
	// Without the store lookup, editing an existing agent classified its whole
	// kit as "unresolved" (store-scoped tools aren't in the registry), which
	// reads as "everything needs approval" and is simply wrong.
	if ListUserAgentTools != nil && sess != nil {
		stored := ListUserAgentTools(sess.DB, sess.Username)
		for i := range stored {
			byName[stored[i].Name] = &stored[i]
		}
	}
	for i := range bundled {
		byName[bundled[i].Name] = &bundled[i]
	}
	names := map[string]bool{}
	for _, n := range rec.AllowedTools {
		if n = strings.TrimSpace(n); n != "" {
			names[n] = true
		}
	}
	// Tools committed by this very call count even when the allowlist hasn't
	// caught up yet. byName is only a LOOKUP table (it holds the user's whole
	// pool) — listing from it would show tools this agent can't call.
	for i := range bundled {
		if n := strings.TrimSpace(bundled[i].Name); n != "" {
			names[n] = true
		}
	}
	ordered := make([]string, 0, len(names))
	for n := range names {
		ordered = append(ordered, n)
	}
	sort.Strings(ordered)

	rows := make([]privilegeGrant, 0, len(ordered))
	for _, name := range ordered {
		detail, consequential := classifyPrivilegeTool(sess, name, byName[name])
		row := privilegeGrant{Name: name, Detail: detail}
		switch {
		case !consequential:
			row.Policy = "auto"
		case approved[name]:
			row.Policy = "allow"
		case inherited[name]:
			row.Policy = "allow"
			row.Detail = detail + " - granted to its parent"
		default:
			row.Policy = "ask"
		}
		rows = append(rows, row)
	}
	return rows
}

// classifyPrivilegeTool reports a short human detail for a tool and whether it
// is consequential — which the Policy field defines as "would stop for approval
// on an unattended run", so the answer is the gate's, not a second opinion:
// toolAlwaysConfirms is the clause autonomousToolAllowed decides on once the
// pre-authorized bypass (handled by the caller) is out.
//
// It used to answer with temptool.NeedsConfirm, describing itself as "the same
// predicate autonomousGate honors". That stopped being true when the gate moved
// to the credential's own toggle, and the card kept marking tools "ask" — asking
// the user to grant something the runtime never withholds. NeedsConfirm still has
// a job (it selects the guardrail pre-action check), it just isn't this one.
//
// DETAIL still reports reach — "raw network", the credential's name — because the
// card's other job is disclosure, and a tool that runs freely is exactly the one
// worth being told about.
func classifyPrivilegeTool(sess *ToolSession, name string, tt *TempTool) (string, bool) {
	owner, udb := "", Database(nil)
	if sess != nil {
		owner, udb = sess.Username, sess.DB
	}
	if tt != nil {
		// The credential comes off the record in hand, not a name lookup: a tool
		// this very call committed is not in the session or the store yet, so
		// resolving it by name would find nothing and read as "runs freely".
		switch {
		case strings.TrimSpace(tt.Credential) != "":
			return "credential: " + strings.TrimSpace(tt.Credential), credentialAlwaysConfirms(owner, tt.Credential)
		case tt.RawNetwork:
			return "raw network", false
		case temptool.NeedsConfirm(tt, owner):
			return "consequential", false
		default:
			return "read-only", false
		}
	}
	defs, err := GetAgentToolsWithSession(sess, name)
	if err != nil || len(defs) == 0 {
		// Unresolvable at authoring time (a tool that doesn't exist yet, or one
		// scoped elsewhere). Say so rather than guessing a tier — and treat it
		// as consequential so the card never under-states what it can't see.
		return "unresolved", true
	}
	if defs[0].NeedsConfirm {
		return "needs approval", toolAlwaysConfirms(udb, owner, sess, name)
	}
	return "read-only", false
}

// privilegeFlagRows lists the capability toggles worth showing. The three that
// change what an agent IS are always shown (on or off, so their absence is
// visible); the narrower ones appear only when they're on.
func privilegeFlagRows(rec AgentRecord) []privilegeFlag {
	sub := strings.TrimSpace(rec.OwnedBy) != ""
	flags := []privilegeFlag{
		{Field: "fleet", Label: "Conductor tools (schedule, monitors, delegate)", On: rec.Fleet, Locked: sub},
		{Field: "exposed", Label: "Everyone can use it", On: rec.Everyone, Locked: sub},
		// Listed beside the reach, never folded into it. One says who may use
		// the agent and takes an administrator; the other says where it
		// appears for the people who already can, and takes nobody.
		{Field: "show_on_dashboard", Label: "Shortcut on the dashboard", On: rec.ShowOnDashboard, Locked: sub},
	}
	if rec.AllowBuilderDispatch {
		flags = append(flags, privilegeFlag{Field: "allow_builder_dispatch", Label: "May hand work to Builder", On: true, Locked: sub})
	}
	if rec.RunOverseer {
		flags = append(flags, privilegeFlag{Field: "run_overseer", Label: "Overseer: reads every agent's runs", On: true, Locked: sub})
	}
	return flags
}

// privilegeSnapshot is what an agent could do BEFORE an update touched it:
// the same rows the card would have drawn for the stored record. An update
// compares its result against this so the card appears for what the update
// granted, not for what the agent already held.
//
// It is taken before the merge and before any inline tool is committed to the
// store. Taking it afterwards would classify a rewritten tool by its NEW
// definition on both sides of the comparison and miss, say, a credential swap.
type privilegeSnapshot struct {
	tools []privilegeGrant
	flags []privilegeFlag
}

// snapshotPrivileges captures the card rows for a stored record as it stands,
// its own bundled tools included. Without them a tool the agent carries on its
// record could not be resolved here and read as "unresolved", while the rows
// after the save, built with the tools that save sent, described it properly:
// the same tool at the same policy came out "new", and the card asked about
// tools already set to Allow.
func snapshotPrivileges(sess *ToolSession, rec AgentRecord) *privilegeSnapshot {
	return &privilegeSnapshot{
		tools: privilegeToolRows(sess, rec, rec.Tools),
		flags: privilegeFlagRows(rec),
	}
}

// widenedBy reports whether the new rows hold anything to decide that the
// snapshot did not: a consequential tool the agent could not call before, one
// whose policy or reach changed, or a capability flag newly on. Narrowing —
// a tool dropped, a flag turned off — never prompts; there is nothing to grant.
func (p *privilegeSnapshot) widenedBy(tools []privilegeGrant, flags []privilegeFlag) bool {
	return p.markNew(tools, flags) > 0
}

// markNew sets New on each row the snapshot did not hold (the rows widenedBy
// counts), and says how many. A row is new when the tool was not there, its
// policy changed, or its reach did (another credential). A description going
// from "unresolved" to a resolved one is not a change: it is the same tool,
// seen on one side and not the other.
func (p *privilegeSnapshot) markNew(tools []privilegeGrant, flags []privilegeFlag) int {
	before := map[string]privilegeGrant{}
	for _, t := range p.tools {
		before[t.Name] = t
	}
	n := 0
	for i := range tools {
		tools[i].New = false
		if tools[i].Policy == "auto" {
			continue
		}
		was, had := before[tools[i].Name]
		reachChanged := was.Detail != tools[i].Detail && was.Detail != "unresolved" && tools[i].Detail != "unresolved"
		if !had || was.Policy != tools[i].Policy || reachChanged {
			tools[i].New = true
			n++
		}
	}
	on := map[string]bool{}
	for _, f := range p.flags {
		if f.On {
			on[f.Field] = true
		}
	}
	for i := range flags {
		if flags[i].On && !on[flags[i].Field] {
			flags[i].New = true
			n++
		}
	}
	return n
}

// privilegeNewSummary names the new rows for the log: "post_update (ask,
// credential: loud_api), flag fleet".
func privilegeNewSummary(tools []privilegeGrant, flags []privilegeFlag) string {
	var parts []string
	for _, t := range tools {
		if t.New {
			parts = append(parts, t.Name+" ("+t.Policy+", "+t.Detail+")")
		}
	}
	for _, f := range flags {
		if f.New {
			parts = append(parts, "flag "+f.Field)
		}
	}
	return strings.Join(parts, ", ")
}

// emitPrivilegeCard builds the card for a just-saved agent and hands it to the
// app's PrivilegePrompt. No-op without a live viewer (a wake or scheduled
// authoring run has no one to show it to) — the tool's text result stands on
// its own in that case.
//
// prev is the agent's privileges before an update, or nil for a record that
// did not exist before this call (create, clone). With prev set, the card is
// shown only when the save WIDENED something. It used to be recomputed from
// the whole saved record on every update, so an agent holding one
// consequential tool or one capability flag re-raised the card — and re-armed
// one the user had already settled — on a save that only touched its prompt.
// The user saw "approve these permissions" for a change nobody had proposed.
func emitPrivilegeCard(sess *ToolSession, rec AgentRecord, bundled []TempTool, prev *privilegeSnapshot) {
	if sess == nil || sess.PrivilegePrompt == nil || rec.ID == "" {
		return
	}
	tools := privilegeToolRows(sess, rec, bundled)
	flags := privilegeFlagRows(rec)
	// A card with nothing consequential and no capability on is noise — the
	// agent got read-only tools and holds no powers. Stay quiet.
	if !privilegeCardWorthShowing(tools, flags) {
		return
	}
	// Why it is showing, in the log: a card someone reads as asking for
	// nothing new is a misfire or a grant they missed, and only this line
	// tells the two apart afterwards.
	var already []string
	if prev != nil {
		if prev.markNew(tools, flags) == 0 {
			return
		}
		Log("[privileges] card for agent %q (%s): this save granted %s", rec.Name, rec.ID, privilegeNewSummary(tools, flags))
		tools, flags, already = onlyNewPrivileges(tools, flags)
	} else {
		Log("[privileges] card for new agent %q (%s): %d tool row(s) and %d flag(s) to review", rec.Name, rec.ID, len(tools), len(flags))
	}
	toolsJSON, _ := json.Marshal(tools)
	flagsJSON, _ := json.Marshal(flags)
	data := map[string]string{
		"tools": string(toolsJSON),
		"flags": string(flagsJSON),
	}
	if len(already) > 0 {
		alreadyJSON, _ := json.Marshal(already)
		data["already"] = string(alreadyJSON)
	}
	if strings.TrimSpace(rec.OwnedBy) != "" {
		data["sub_agent"] = "1"
	}
	sess.PrivilegePrompt(rec.ID, rec.Name, data)
}

// onlyNewPrivileges keeps, of an update's card, only the rows the save granted
// or changed: those are the decisions. What the agent already held and the
// owner already settled comes back as names (with their setting) for one line
// of context, not as controls. Listing the whole kit with its controls armed
// asked the owner to decide again what they had decided, and buried the one
// new thing among it; the names stay because a new tool means something
// beside the old ones (a new way to send next to an existing way to read).
// Tools that run freely are left out of the line: there was nothing to settle.
func onlyNewPrivileges(tools []privilegeGrant, flags []privilegeFlag) ([]privilegeGrant, []privilegeFlag, []string) {
	var newTools []privilegeGrant
	var newFlags []privilegeFlag
	var already []string
	for _, t := range tools {
		switch {
		case t.New:
			newTools = append(newTools, t)
		case t.Policy == "allow":
			already = append(already, t.Name+" (Allow)")
		case t.Policy == "ask":
			already = append(already, t.Name+" (Ask)")
		}
	}
	for _, f := range flags {
		switch {
		case f.New:
			newFlags = append(newFlags, f)
		case f.On:
			already = append(already, firstNonEmptyStr(f.Label, f.Field))
		}
	}
	return newTools, newFlags, already
}

// privilegeCardWorthShowing keeps the card off screen unless it holds a
// decision: a tool row with an Ask or Allow to pick, or a capability that is
// on and the user may switch. A locked flag is the framework's call, not the
// user's, so it never raises the card on its own; counting it put a sub-agent
// (every tool runs via its parent, every flag pinned to it) in front of the
// user as a card with nothing on it to change.
func privilegeCardWorthShowing(tools []privilegeGrant, flags []privilegeFlag) bool {
	for _, t := range tools {
		if t.Policy != "auto" {
			return true
		}
	}
	for _, f := range flags {
		if f.On && !f.Locked {
			return true
		}
	}
	return false
}
