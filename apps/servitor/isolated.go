// An isolated machine: a system its owner says nothing can reach out of, so
// commands on it run without asking.
//
// Approvals exist because a command on a real machine can delete, change data,
// stop services or send data out, and the investigator writing it can be
// steered by what it reads there. On a throwaway or walled-off lab box the
// first four cost nothing worth a question, and asking anyway trains the owner
// to click Allow without reading. So the owner may mark ONE system isolated,
// and on it every kind of command runs unasked, except sending data out, which
// keeps asking unless the owner ticks it as well: "isolated" is the owner's
// word for the box, gohort cannot check it, and if it is wrong, sending data
// out is the damage that matters.
//
// The switch is narrow on purpose:
//   - per system, never per person: the Permissions dialog's categories already
//     cover every system at once, which is the wrong reach for a lab box;
//   - only the owner's own runs and their own agents: someone the system is
//     shared with, or their agent, is asked as before;
//   - a grant made for one agent on this system still decides for that agent,
//     since it is the more specific choice (command_grants.go);
//   - the deployment decides whether anyone may use it (tune_servitor_isolated),
//     read at run time, so turning it off stops every switch at once.
//
// Every command is still shown in the session, with "via isolated machine" on
// its line: nothing becomes invisible, it only stops waiting.
package servitor

import (
	. "github.com/cmcoffee/gohort/core"
)

// isolatedTunable is who may mark a system isolated, deployment-wide.
const isolatedTunable = "tune_servitor_isolated"

// The setting's choices, by stored index.
const (
	isolatedNobody = iota
	isolatedAdmins
	isolatedEveryone
)

// ScopeIsolated names the switch as the reason a command ran unasked.
const ScopeIsolated GrantScope = "isolated machine"

func init() {
	RegisterTunable(TunableSpec{
		Key:      isolatedTunable,
		App:      "/servitor",
		Category: "Servitor",
		Label:    "Who may mark a system isolated",
		Help:     "On a system marked isolated, its owner's commands run without asking, except sending data out unless they tick that too.",
		Detail: "For a lab or throwaway machine nothing can reach out of. Only the system's owner can mark it, only their own runs and agents skip the questions, and every command still shows in the session. " +
			"Administrators only means the owner must be an administrator. Nobody turns off every system already marked, at once.",
		Kind:    KindChoice,
		Choices: []string{"Nobody", "Administrators only", "Everyone"},
		Default: isolatedAdmins,
		Min:     isolatedNobody,
		Max:     isolatedEveryone,
	})
}

// isolatedAllowedFor reports whether the deployment lets owner's systems be
// isolated. An unknown value reads as Nobody.
func isolatedAllowedFor(owner string) bool {
	switch TuneInt(isolatedTunable) {
	case isolatedEveryone:
		return owner != ""
	case isolatedAdmins:
		return UserIsAdmin(owner)
	}
	return false
}

// isolatedMayBeMarked reports whether a save may turn isolated ON for
// owner's system. Under Administrators only, the save must have proved one
// (an address on admin_allowed_ips): the owner's name alone, from anywhere
// else, is anybody's. A mark already on is kept either way, as before.
func isolatedMayBeMarked(owner string, proved bool) bool {
	if !isolatedAllowedFor(owner) {
		return false
	}
	return TuneInt(isolatedTunable) == isolatedEveryone || proved
}

// runsCommands is whether the switch means anything on a system of this type:
// an SSH machine. A local command system runs on the gohort server itself,
// which is never the isolated box, and the other kinds run no commands.
func runsCommands(typ string) bool { return typ == "ssh" || typ == "" }

// isolatedFor reports whether a run by user on a is spared the questions: the
// system is marked, user is its owner, and the deployment allows it.
//
// The owner is the one stamped on the record, never a run's own owner field:
// a run started without one fills it in with whoever started it, which would
// make anyone the system is shared with its owner here.
func isolatedFor(a Appliance, user string) bool {
	if !a.Isolated || !runsCommands(a.Type) || a.Owner == "" || user != a.Owner {
		return false
	}
	return isolatedAllowedFor(a.Owner)
}

// resolveRunGrant is what may run unasked for agentID on a, in a run by user,
// and which choice decided it. A grant for this agent on this system decides
// first; then an isolated system; then the usual scopes.
func resolveRunGrant(udb Database, agentID string, a Appliance, user string) (map[RiskCategory]bool, GrantScope) {
	set, scope := ResolveCommandGrant(udb, agentID, a.ID)
	if scope == ScopeAgentAppliance || !isolatedFor(a, user) {
		return set, scope
	}
	all := map[RiskCategory]bool{}
	for _, c := range AllRiskCategories {
		if c == RiskNetEgress && !a.IsolatedEgress {
			all[c] = set[c] // as the usual settings say
			continue
		}
		all[c] = true
	}
	return all, ScopeIsolated
}
