// The question half of the agent surface: handing an appliance question to
// servitor's own investigator instead of to the asking agent.
//
// request_capability covers "I need to DO something here, lastingly" —
// owner-authored, owner-approved, action-shaped. What it cannot cover is
// "what's the load right now?", because an open question has no fixed command
// to approve in advance. The wrong answer to that gap is giving the calling
// agent a shell; the right one is already in the building: the per-appliance
// investigator has the box mapped (facts, techniques, knowledge docs) and a
// worker with SSH — so the question ROUTES to it, and only the ANSWER comes
// back.
//
// The bridge is InvestigateForAgent: a command the classifier flags runs only
// on a standing grant for this agent or the owner's own approval of that exact
// command, asked for by a link the agent hands them, and is refused where
// nobody can answer. So connecting an agent (the same grant that lights
// request_capability) is a safe consent for this too: the caller gains "may
// ask about this machine", never "may change it" on its own say.
package servitor

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// askSystemTimeout bounds one investigation. The lead+worker loop is tens of
// seconds on a healthy box; a wedged SSH session must not hold the calling
// agent's turn open forever.
const askSystemTimeout = 5 * time.Minute

// AskSystemToolDef is the question tool offered beside request_capability.
// connected is the provider's sorted appliance list, named in the description
// for the same reason request_capability names it: an agent that cannot see
// its reach answers "no I can't" to a machine it holds.
// sess is the calling turn's session, and it is what makes a Stop mean
// something here: the handler dispatches a whole investigation (lead +
// SSH worker, tens of seconds) and a tool handler's signature carries no
// context of its own. Rooted on context.Background() that run survived the
// turn that asked for it — cancel the agent and the probe kept going
// against the live machine. Nil-safe; sess.Context() falls back to
// Background for a caller that has no session.
func AskSystemToolDef(sess *ToolSession, udb Database, owner, agentID string, connected []Appliance, via map[string]string) AgentToolDef {
	// "Servitor" appears by name because that is the word the OWNER uses. The
	// description described the capability perfectly and never named the thing
	// it belonged to, so an agent holding this tool answered "I have no
	// Servitor tools" when asked to consult Servitor — true of the vocabulary
	// it had been given, and wrong about what it could do.
	desc := "Ask Servitor a question about the live state or configuration of one of the owner's systems: \"what's the current load?\", \"is nginx running?\", \"how full is the data disk?\". " +
		"This is THE way to answer anything about the owner's machines, servers, devices, lab systems or infrastructure: a Servitor investigator that already knows the system answers it, consulting what it has recorded and probing over SSH where records aren't enough. " +
		"Meant for inspecting, not changing: a command the investigation needs that wants the owner's approval is asked of them on a card in this conversation; not answered there, it waits for them and you are given a link to hand them (where nobody can answer, it is declined). " +
		"Slow (tens of seconds): ask one well-formed question rather than many small ones. " +
		"For ACTIONS (restart, deploy, clean up), use request_capability or an approved tool instead."
	if list := connectedSystemList(connected, via); list != "" {
		desc += " Systems you may ask Servitor about: " + list + "."
	}
	desc += lookupHandBackNote
	return AgentToolDef{
		Tool: Tool{
			Name:        "ask_system",
			Description: desc,
			Parameters: map[string]ToolParam{
				"system":   {Type: "string", Description: "Which machine, by the exact name or id from the connected-systems list in this tool's description."},
				"question": {Type: "string", Description: "What you want to know about it, in plain words. Include what you'll do with the answer if it helps focus the probe."},
			},
			Required: []string{"system", "question"},
			Caps:     []Capability{CapRead, CapExecute},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			system := StringArg(args, "system")
			question := StringArg(args, "question")
			appliance, ok := findAppliance(udb, system)
			if !ok {
				return "", fmt.Errorf("no system called %q: use one of the names in this tool's description exactly", system)
			}
			// Askable, not merely connected: a member of a granted workspace
			// is reachable here. The narrow check would list a machine in this
			// tool's own description and then refuse it by name.
			if !applianceAskableForAgent(udb, owner, agentID, appliance.ID) {
				return "", fmt.Errorf("you are not enabled for %s. Tell the person the owner has to add that system to your Sources (on your agent page) before you can ask about it",
					applianceLabel(appliance.Name, appliance.ID))
			}
			if servitorRef == nil {
				return "", fmt.Errorf("servitor is not running: the investigator cannot be reached")
			}
			// The investigation acts for this agent, so its standing grants
			// apply (with none of its own it has the owner's auto-run
			// settings, as the console does). A command beyond them parks for
			// the owner where the turn can hand over a link, and is refused
			// where it cannot (agent_investigation.go).
			Log("[servitor] agent %q asking %s: %s", agentID, appliance.ID, question)
			// The turn's context under the timeout, so BOTH bounds apply
			// while the agent waits: a wedged SSH session still ends at
			// askSystemTimeout, and a stopped turn ends it immediately. A run
			// parked for the owner is the background's from then on.
			ctx, cancel := context.WithTimeout(sess.Context(), askSystemTimeout)
			defer cancel()
			answer, err := servitorRef.InvestigateForAgent(ctx, sess, owner, appliance.ID, question, agentID)
			if err != nil {
				return "", fmt.Errorf("the investigator could not answer: %w", err)
			}
			return answer, nil
		},
	}
}

// connectedSystemList renders the connected appliances for a tool description,
// annotating what each one IS.
//
// Two things an agent could not previously work out from a bare list of names.
//
// First, a WORKSPACE is not a machine. It reads exactly like one — a name in a
// list of "systems" — while asking it actually fans the question across every
// member. An agent front-ending a workspace has no way to know that the single
// entry it can see is the thing that reaches all the others, so it answers
// questions about the estate one machine at a time, or says it cannot.
//
// Second, the kind tells it what to expect. Asking a bundle of uploaded logs and
// asking a live SSH host are different acts with different latencies, and
// nothing in a name distinguishes them.
func connectedSystemList(connected []Appliance, via map[string]string) string {
	if len(connected) == 0 {
		return ""
	}
	parts := make([]string, 0, len(connected))
	for _, a := range connected {
		label := applianceLabel(a.Name, a.ID)
		switch {
		case via[strings.ToLower(a.ID)] != "":
			// Say WHY it is reachable. An agent that knows this machine came in
			// through a group also knows the group is the better place to send
			// anything that is not about this machine specifically.
			label += " (a member of " + via[strings.ToLower(a.ID)] + ", ask it directly for questions about this machine alone)"
		default:
			if k := applianceKindNote(a); k != "" {
				label += " (" + k + ")"
			}
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, "; ")
}

// applianceKindNote describes a type in the terms a CALLER needs, not the terms
// the record uses. An agent does not care that the type string is "workspace";
// it cares that one question reaches every member.
func applianceKindNote(a Appliance) string {
	switch a.Type {
	case "workspace":
		return "a GROUP of systems: one question here is answered across all of its members, so prefer it over asking each machine separately"
	case "repo":
		return "a source repository, not a live host: answers come from the code"
	case "bundle":
		return "uploaded evidence (logs, dumps): a snapshot, nothing live to probe"
	case "toolset":
		return "reached through curated tools rather than a shell"
	case "command":
		return "a local command target"
	}
	return ""
}
