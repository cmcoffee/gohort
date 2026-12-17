package orchestrate

// A standing decision about one tool, for one agent.
//
// The grant itself is AutoApproveTools on the agent record, and that is what
// the unattended runner reads — this does not replace it and must not, or a
// tool would run on the strength of a record the runner never consults.
//
// What this adds is the OTHER answer. AutoApproveTools is a list, so it can
// only say yes: "needs approval" is the absence of an entry, which is
// indistinguishable from never having decided. The Permissions page offered a
// control with a "Needs approval" segment anyway; choosing it removed the entry
// and the row vanished, because the row existed only while the entry did. A
// control must not offer a state its row cannot hold.
//
// So a decision gets a record: allow (and the grant is in the list), or ask
// (and it is not). Either way the row stays and the segment shows which. Remove
// deletes the record and the row goes, which is what Remove means everywhere
// else on that page.
//
// BLOCK was left out of that list when this file was written, and the reason
// given was that the runner could not honor it: a segment reading "never" while
// the runner queued the tool for approval anyway would be a lie told by a
// control. That reason is gone. NoUnattendedTools on the agent record is the
// runner's half, autonomousToolAllowed refuses on it before every other clause,
// and the refusal is not queued because the owner is not being asked. So block
// is a real state now, stored the same way allow is: the record here, the list
// on the agent, written together.
//
// In this app rather than core: AutoApproveTools lives on AgentRecord here, the
// page is here, and core is at its file ceiling exactly (see
// TestCoreStaysUnderItsCeiling) — a file there would be a change to the shape
// of the hub for a record one page reads.

import (
	"slices"
	"sort"
	"strings"
	"sync"

	. "github.com/cmcoffee/gohort/core"
)

// autoToolPolicyTable stores one decision per (owner, agent, tool). Deployment
// -wide and owner-prefixed, matching the delegation and contact policy tables
// it sits beside conceptually.
const autoToolPolicyTable = "auto_tool_policy"

// unattendedAskEach is how a tool row's Ask is stored for unattended runs: a
// call with nobody watching is held, not run, and the owner told. Its own
// value rather than "ask", which this table held before and the gate never
// read; those records read as Unset (listAutoToolPolicies).
const unattendedAskEach = "ask_each"

// autoToolPolicy is one row's worth.
type autoToolPolicy struct {
	AgentID string
	Tool    string
	Policy  string // PolicyAllow | PolicyAsk | PolicyBlock
}

// autoToolKey is the storage key. Tool names can contain almost anything, so
// the agent id and the tool are joined with a separator that an id cannot
// contain and the owner leads, matching preauthKey's shape.
func autoToolKey(owner, agentID, tool string) string {
	return owner + ":" + agentID + "\x00" + tool
}

// setAutoToolPolicy records the decision AND makes the grant match it.
//
// Both, always, and in that order of importance: the record is what the page
// reads and the lists are what the runner reads, so a write that updated only
// one would show a state the deployment does not actually have. Unset removes
// the record (never having decided). Anything else that is neither an explicit
// allow nor an explicit block is Ask, stored as unattendedAskEach, which the
// gate reads: the call is held whenever nobody is watching.
func setAutoToolPolicy(db Database, udb Database, owner, agentID, tool, policy string) {
	if db == nil || strings.TrimSpace(agentID) == "" || strings.TrimSpace(tool) == "" {
		return
	}
	if policy == policyUnset {
		removeAutoToolPolicy(db, udb, owner, agentID, tool)
		return
	}
	if policy != PolicyAllow && policy != PolicyBlock {
		policy = PolicyAsk
	}
	stored := policy
	if policy == PolicyAsk {
		stored = unattendedAskEach
	}
	db.Set(autoToolPolicyTable, autoToolKey(owner, agentID, tool), stored)
	// The two lists are exclusive by construction. A tool cannot be both
	// pre-authorized to run unwatched and marked never to, and leaving a stale
	// entry in the other list would leave the runner reading a contradiction
	// that this page shows no sign of.
	switch policy {
	case PolicyAllow:
		removeNoUnattendedTool(udb, agentID, tool)
		addAutoApproveTool(udb, agentID, tool)
	case PolicyBlock:
		removeAutoApproveTool(udb, agentID, tool)
		addNoUnattendedTool(udb, agentID, tool)
	default:
		removeAutoApproveTool(udb, agentID, tool)
		removeNoUnattendedTool(udb, agentID, tool)
	}
}

// removeAutoToolPolicy forgets the decision entirely: the record goes, the
// grant goes, and the row leaves the page. Back to never having decided.
func removeAutoToolPolicy(db Database, udb Database, owner, agentID, tool string) {
	if db != nil {
		db.Unset(autoToolPolicyTable, autoToolKey(owner, agentID, tool))
	}
	removeAutoApproveTool(udb, agentID, tool)
	removeNoUnattendedTool(udb, agentID, tool)
}

// listAutoToolPolicies returns every recorded decision for this owner.
func listAutoToolPolicies(db Database, owner string) []autoToolPolicy {
	if db == nil || owner == "" {
		return nil
	}
	prefix := owner + ":"
	var out []autoToolPolicy
	for _, k := range db.Keys(autoToolPolicyTable) {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		agentID, tool, ok := strings.Cut(k[len(prefix):], "\x00")
		if !ok || tool == "" {
			continue
		}
		var p string
		if !db.Get(autoToolPolicyTable, k, &p) || p == "" {
			continue
		}
		switch p {
		case PolicyAllow, PolicyBlock:
		case unattendedAskEach:
			p = PolicyAsk
		default:
			// An "ask" written before Ask meant every call. The gate never
			// read it, so the tool ran unasked: it is shown as what it did,
			// Unset (owner decision, 2026-12-16).
			continue
		}
		out = append(out, autoToolPolicy{AgentID: agentID, Tool: tool, Policy: p})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AgentID != out[j].AgentID {
			return out[i].AgentID < out[j].AgentID
		}
		return out[i].Tool < out[j].Tool
	})
	return out
}

// addAutoApproveTool grants a tool, if it is not granted already. The mirror of
// removeAutoApproveTool, which existed on its own because until now the only
// way out of this list was out.
func addAutoApproveTool(udb Database, agentID, tool string) {
	rec, ok := loadAgent(udb, agentID)
	if !ok {
		return
	}
	for _, t := range rec.AutoApproveTools {
		if t == tool {
			return
		}
	}
	rec.AutoApproveTools = append(rec.AutoApproveTools, tool)
	if _, err := saveAgent(udb, rec); err != nil {
		Log("[orchestrate.permissions] granting %s to %s: %v", tool, agentID, err)
	}
}

// addNoUnattendedTool / removeNoUnattendedTool maintain the runner's half of a
// block, the mirror of the two above. Kept as their own pair rather than a
// parameterized list-editor: the two lists mean opposite things, and a helper
// that takes which-list-to-edit is one argument away from writing a grant where
// a restriction belongs.
func addNoUnattendedTool(udb Database, agentID, tool string) {
	rec, ok := loadAgent(udb, agentID)
	if !ok {
		return
	}
	for _, t := range rec.NoUnattendedTools {
		if t == tool {
			return
		}
	}
	rec.NoUnattendedTools = append(rec.NoUnattendedTools, tool)
	if _, err := saveAgent(udb, rec); err != nil {
		Log("[orchestrate.permissions] marking %s never-unattended on %s: %v", tool, agentID, err)
	}
}

func removeNoUnattendedTool(udb Database, agentID, tool string) {
	rec, ok := loadAgent(udb, agentID)
	if !ok {
		return
	}
	var kept []string
	changed := false
	for _, t := range rec.NoUnattendedTools {
		if t == tool {
			changed = true
			continue
		}
		kept = append(kept, t)
	}
	if changed {
		rec.NoUnattendedTools = kept
		if _, err := saveAgent(udb, rec); err != nil {
			Log("[orchestrate.permissions] clearing the never-unattended mark on %s/%s: %v", agentID, tool, err)
		}
	}
}

// unattendedAsksEach reports whether the owner set this tool to Ask for
// unattended runs on this agent or on any agent above it: a restriction, so
// it travels down the ownership chain as a never-unattended mark does
// (autonomousNoUnattendedSet).
func unattendedAsksEach(db, udb Database, owner, agentID, tool string) bool {
	if db == nil || strings.TrimSpace(tool) == "" {
		return false
	}
	seen := map[string]bool{}
	for id := agentID; id != "" && !seen[id]; {
		seen[id] = true
		var p string
		if db.Get(autoToolPolicyTable, autoToolKey(owner, id, tool), &p) && p == unattendedAskEach {
			return true
		}
		rec, ok := loadAgent(udb, id)
		if !ok {
			break
		}
		id = rec.OwnedBy
	}
	return false
}

// unattendedChoice is the Unattended row as the gate will treat it, for one
// agent: Never, then Ask, then Always allow, then Unset. Read from the lists
// the gate reads as well as the records, because approving a held request
// writes the grant without a record, and a row reading Unset over a tool
// that runs unasked would be the control lying.
func unattendedChoice(rec AgentRecord, recorded map[string]string, tool string) string {
	if slices.Contains(rec.NoUnattendedTools, tool) {
		return PolicyBlock
	}
	if recorded[tool] == PolicyAsk {
		return PolicyAsk
	}
	if slices.Contains(rec.AutoApproveTools, tool) {
		return PolicyAllow
	}
	return policyUnset
}

// --- in chat -----------------------------------------------------------------

// chatAllowTable holds the in-chat Always allow decisions: tool names per
// (owner, agent), the agent "" being the row for every agent. The ask
// decisions are core's ask marks (SetUserToolAsksInChat); an allow is the
// other explicit answer, and neither means Unset.
//
// Here and not in core, which is at its exported-symbol ceiling, and keyed by
// name like the ask marks so a framework tool can carry one. A rename drops
// an allow, which falls the safe way: the tool goes back to its default.
const chatAllowTable = "chat_allow_tools"

func chatAllowKey(owner, agentID string) string { return owner + ":" + agentID }

// chatAllowSet is one level's Always allow decisions.
func chatAllowSet(owner, agentID string) map[string]bool {
	out := map[string]bool{}
	if RootDB == nil || owner == "" {
		return out
	}
	var names []string
	RootDB.Get(chatAllowTable, chatAllowKey(owner, agentID), &names)
	for _, n := range names {
		out[n] = true
	}
	return out
}

// chatAllowed reports whether this agent, or the row for every agent, set the
// tool to Always allow in chat. An Ask anywhere is checked before this and
// wins (confirmFuncForAsks).
func chatAllowed(owner, agentID, tool string) bool {
	if agentID != "" && chatAllowSet(owner, agentID)[tool] {
		return true
	}
	return chatAllowSet(owner, "")[tool]
}

func setChatAllow(owner, agentID, tool string, on bool) {
	tool = strings.TrimSpace(tool)
	if RootDB == nil || owner == "" || tool == "" {
		return
	}
	chatAllowMu.Lock()
	defer chatAllowMu.Unlock()
	key := chatAllowKey(owner, agentID)
	var names []string
	RootDB.Get(chatAllowTable, key, &names)
	kept := names[:0:0]
	for _, n := range names {
		if n != tool {
			kept = append(kept, n)
		}
	}
	if on {
		kept = append(kept, tool)
	}
	if len(kept) == 0 {
		RootDB.Unset(chatAllowTable, key)
		return
	}
	RootDB.Set(chatAllowTable, key, kept)
}

var chatAllowMu sync.Mutex

// setChatChoice writes one in-chat row: Always allow, Ask or Unset, at one
// level (agentID "" is the row for every agent, which is also the tool's own
// ask flag). The two marks are exclusive, so the row reads as one choice.
func setChatChoice(owner, agentID, tool, choice string) bool {
	switch choice {
	case PolicyAllow, PolicyAsk, policyUnset:
	default:
		return false
	}
	if !SetUserToolAsksInChat(AuthDB(), owner, agentID, tool, choice == PolicyAsk) {
		return false
	}
	setChatAllow(owner, agentID, tool, choice == PolicyAllow)
	return true
}
