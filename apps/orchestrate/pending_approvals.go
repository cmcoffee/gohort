package orchestrate

import (
	"net/http"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/gohort/core/textutil"
)

// Pending approvals, in the conversation instead of only on the 🔑 tile.
//
// An approval is queued precisely when nobody is watching: an unattended fire
// wants a tool it isn't pre-authorized for, a scheduled run tries to message a
// real person. The record lands in the Authorizations store and the rail badge
// ticks up — and that was the whole surface. The work stalls somewhere the user
// isn't looking, and the only way to find out what stalled is to go read a list
// that names the agent but not the conversation it belongs to.
//
// So the cards are computed at session LOAD (not persisted): whatever is still
// pending for this agent renders as a card in the thread. Nothing to clean up
// when an approval is resolved elsewhere — it simply isn't in the next load.
// The buttons hit the same /api/console/approvals/{approve,always,deny}
// endpoints the pane uses, which re-check the owner server-side.

// pendingApprovalBlocks renders the owner's still-pending authorizations that
// belong to this agent — its own, plus any raised by a sub-agent it owns, since
// approving one of those grants at the parent anyway.
func pendingApprovalBlocks(udb Database, owner, agentID string) []UIBlock {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return nil
	}
	var out []UIBlock
	for _, a := range ListAuthorizations(RootDB, owner) {
		if approvalIsSuggestion(a.Action) || !approvalBelongsToAgent(udb, a, agentID) {
			continue
		}
		who, detail := approvalDisplay(udb, owner, a)
		data := map[string]string{
			"auth_id": a.ID,
			"action":  a.Action,
			"who":     who,
			"detail":  detail,
		}
		if approvalAlwaysMeans(a.Action) {
			data["always"] = "1"
		}
		if approvalIsProposal(a.Action) {
			data["proposal"] = "1"
		}
		out = append(out, UIBlock{
			Type:  "pending_approval",
			ID:    "approval-" + a.ID,
			Title: who,
			Text:  detail,
			Data:  data,
			// When it was asked for, so the card goes back to that point in
			// the thread. Without it every pending card loaded below the
			// latest reply, under whatever the agent said after asking.
			At: a.Requested,
		})
	}
	return out
}

// approvalBelongsToAgent decides which conversation an authorization shows up
// in: the agent that raised it, or an agent that OWNS the one that raised it.
// The parent matters because an autonomous_tool approval is granted at the
// parent (autonomousApprovedSet walks the chain), so the parent's thread is a
// legitimate place to decide it. A build request shows to whoever ASKED for the
// build rather than the Builder that would run it — that's the conversation the
// user was having.
func approvalBelongsToAgent(udb Database, a Authorization, agentID string) bool {
	home := strings.TrimSpace(a.Agent)
	if (a.Action == buildAgentAction || a.Action == changeApprovalAction || a.Action == builderAsOwnerAction) && strings.TrimSpace(a.FromAgent) != "" {
		home = strings.TrimSpace(a.FromAgent)
	}
	if home == "" {
		return false
	}
	if home == agentID {
		return true
	}
	// Walk up from the raiser: is this agent one of its ancestors?
	seen := map[string]bool{}
	for id := home; id != "" && !seen[id]; {
		seen[id] = true
		rec, ok := loadAgent(udb, id)
		if !ok {
			return false
		}
		if rec.OwnedBy == agentID {
			return true
		}
		id = rec.OwnedBy
	}
	return false
}

// approvalIsSuggestion separates the records that are OFFERS from the ones that
// are REQUESTS. They share the Authorizations store — same owner scoping, same
// resolve endpoints — but they are not the same thing to a user, and rendering
// them the same way made the store's shape leak into the product:
//
// A request is work that has already stopped. Something was refused, an agent is
// waiting, and the badge on the 🔑 rail is a count of things blocked on the
// person reading it. A suggestion is nothing of the sort — the tool it names is
// already working, the agent already calls it, and "denying" refuses nothing. It
// was showing up as a pending approval card, in the thread and in the count,
// which taught the user that routine curation was a permission they had to grant
// and quietly inflated the one number in the UI that should mean "you are the
// blocker".
//
// So: suggestions stay in the pane, where an offer is welcome, and stay out of
// the badge and the conversation, where they'd read as an obligation.
func approvalIsSuggestion(action string) bool {
	return action == "scope_tool" || action == orphanMemoryRefAction
}

// approvalIsProposal reports whether action is an agent's proposal, answered
// with Add it, Not now or No rather than Approve or Deny: its no is kept
// (proposal_declines.go), and Not now is a no that lapses.
func approvalIsProposal(action string) bool {
	return action == proposeRuleAction
}

// approvalAlwaysMeans reports whether "Always allow" does something DIFFERENT
// from a one-off approve for this action, so the card only offers the third
// button where it changes the outcome. For everything else resolveApproval
// returns before the always-branch — showing two buttons that do the same thing
// invites a standing grant the user didn't mean to give.
func approvalAlwaysMeans(action string) bool {
	switch action {
	case "send_message":
		return true // pre-authorizes that recipient
	case "", "delegate":
		return true // pre-authorizes delegation to that agent
	}
	return false
}

// Every request for the owner's answer is queued here, and nowhere else.
//
// An approval is queued precisely when nobody is watching, so the queue is only
// as good as the owner finding out. Each kind used to be saved where it arose,
// and each remembered (or did not) to say so: three of fourteen rang the bell,
// and a held handoff waited in a tab until somebody happened to open it. Two
// identical handoffs asked a second apart were also two approvals, and the
// owner approving both ran the work twice.
//
// So one function: an identical request still waiting is that request, not a
// second; a new one rings the owner's bell, once, in the kind's own words when
// it has them; and a test refuses a SaveAuthorization anywhere else in this
// package. The dashboard's Waiting on you readout follows the same store
// through core's approvals topic.

// approvalsLink is where every waiting request is answered: the Requests tab
// of the all-agents Security page, at its Waiting on you section.
func approvalsLink() string {
	return orchPath("agent/"+fleetSecurityID+"/access") + "#requests/pending-requests"
}

// sameRequest reports whether two pending requests ask the same thing: the
// same kind, from the same agent, about the same target, with the same words.
func sameRequest(a, b Authorization) bool {
	return a.Action == b.Action && a.Agent == b.Agent && a.FromAgent == b.FromAgent &&
		a.ChatID == b.ChatID && a.Handle == b.Handle && a.Brief == b.Brief && a.Text == b.Text &&
		a.BindReply == b.BindReply && a.Deletes == b.Deletes
}

// queueApproval queues a for its owner's answer and reports whether it is new.
// When the same request is already waiting, that one comes back and nothing is
// added. A new one rings the owner's bell: with said when the kind has its own
// words, else with who asks and for what. A suggestion (approvalIsSuggestion)
// blocks nothing, so it is queued without the bell.
func queueApproval(a Authorization, said notices.Notice) (Authorization, bool) {
	for _, ex := range ListAuthorizations(RootDB, a.Owner) {
		if sameRequest(ex, a) {
			return ex, false
		}
	}
	a = SaveAuthorization(RootDB, a)
	if a.Owner == "" || approvalIsSuggestion(a.Action) {
		return a, true
	}
	n := said
	if strings.TrimSpace(n.Title) == "" {
		who, detail := approvalDisplay(approvalUserDB(a.Owner), a.Owner, a)
		where := "on the Requests tab."
		if a.FromSession != "" {
			where = "in the conversation it came from, or on the Requests tab."
		}
		n = notices.Notice{
			Title: chFirst(strings.TrimSpace(who), "An agent") + " is waiting for your approval",
			Body:  approvalNoticeGist(detail) + "\n\nNothing runs until you answer. Approve or deny it " + where,
		}
	}
	n.Owner, n.Kind = a.Owner, notices.KindBlocked
	if n.Agent == "" {
		n.Agent = approvalRequester(a)
	}
	if n.Link == "" {
		n.Link = approvalsLink()
	}
	if rec, _ := notices.Record(RootDB, n); rec.ID != "" {
		// Kept on the request, so answering it clears the notice.
		a.Notice = rec.ID
		a = SaveAuthorization(RootDB, a)
	}
	return a, true
}

// approvalNoticeGist is how much of a request its bell notice and the email
// or text it forwards carry: the start of it, on one line. A request that
// carried a whole hand-off brief made a notice a screen long; the request
// itself is a click away, in full.
func approvalNoticeGist(detail string) string {
	const max = 200
	detail = strings.Join(strings.Fields(detail), " ")
	if len(detail) <= max {
		return detail
	}
	cut := textutil.Clip(detail, max)
	cut = strings.TrimSuffix(cut, "...")
	if i := strings.LastIndexByte(cut, ' '); i > max/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,;:-") + "..."
}

// approvalUserDB is the owner's store, for naming the agents in a request,
// or nil before the app has mounted.
func approvalUserDB(owner string) Database {
	if orchestrateBaseDB == nil {
		return nil
	}
	return UserDB(orchestrateBaseDB, owner)
}

// WaitingApprovals is what waits on the viewer's answer, newest first, for the
// dashboard's Waiting on you readout, and where it is all answered, which is
// where each row leads too: the Requests tab answers every kind, where a
// conversation link built from what a request stored could land on a thread
// the chat page cannot open. Suggestions block nothing and are left to that
// tab.
func (T *OrchestrateApp) WaitingApprovals(r *http.Request) (string, []LiveEntry) {
	user := AuthCurrentUser(r)
	if user == "" {
		return approvalsLink(), nil
	}
	pending := ListAuthorizations(RootDB, user)
	udb := UserDB(T.DB, user)
	var out []LiveEntry
	var at []time.Time
	for _, a := range pending {
		if approvalIsSuggestion(a.Action) {
			continue
		}
		who, detail := approvalDisplay(udb, user, a)
		out = append(out, LiveEntry{ID: "approval-" + a.ID, App: who, Label: detail,
			Status: "asked " + textutil.Elapsed(time.Since(a.Requested)) + " ago", Href: approvalsLink()})
		at = append(at, a.Requested)
	}
	// Newest first, the order Running now keeps.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && at[j].After(at[j-1]); j-- {
			out[j], out[j-1] = out[j-1], out[j]
			at[j], at[j-1] = at[j-1], at[j]
		}
	}
	return approvalsLink(), out
}
