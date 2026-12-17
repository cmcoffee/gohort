// Notifications — the owner-facing record of what an agent needed to say.
//
// core/notices holds them; this file decides who is told, and whether the
// telling also goes out to a phone or an inbox. The split is the usual one: the
// store knows what was said and how often, the app knows what a phantom bridge
// is.
//
// The FRAMEWORK writes these, not only the agent. The case that matters most is
// a tool refused on an unattended run, and that is precisely the case an agent
// is least likely to report: a model frequently does not register that it was
// refused, it narrates around the gap and finishes the turn looking successful.
// The gate knows. So the gate writes.
//
// See docs/design/task-notes.md's sibling reasoning about surfaces that only the model
// can see: a thing nobody can find is a thing that did not happen.

package orchestrate

import (
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notices"
)

// notify records a notice for an owner and forwards it if they asked for that.
//
// Forwarding happens on the FIRST occurrence only. The twenty-fourth identical
// alert is not more informative than the first; it is the one that makes
// somebody turn forwarding off, and then it is off when something new happens.
// The count on the row carries the rest.
func (T *OrchestrateApp) notify(owner string, n notices.Notice) {
	n.Owner = strings.TrimSpace(owner)
	if n.Owner == "" || RootDB == nil {
		return
	}
	stored, first := notices.Record(RootDB, n)
	// Something waiting on them was already sent on by notices.OnWaiting, for
	// every app's notices alike (registerNoticeTransports).
	if !first || stored.Kind == notices.KindBlocked {
		return
	}
	T.forwardNotice(stored)
}

// forwardNotice sends one notice out over whichever transports the owner chose.
//
// Both are best-effort and neither can fail the thing that produced the notice:
// the notice is already stored, and a bridge being down is not a reason for a
// scheduled run to report an error it did not have.
func (T *OrchestrateApp) forwardNotice(n notices.Notice) {
	body := n.Title
	if strings.TrimSpace(n.Body) != "" {
		body += "\n\n" + n.Body
	}
	forwardNoticeTo(n.Owner, T.noticeSource(n.Owner, n.Agent), n.Title, body)
}

// noticeSource is who a notice came from, in the owner's terms: the agent's
// NAME, not its id. An id is the right key and the wrong thing to read on a
// phone at seven in the morning.
func (T *OrchestrateApp) noticeSource(owner, agentID string) string {
	return noticeSourceName(UserDB(T.DB, owner), agentID)
}

// noticePrefix stamps a forwarded notice with where it came from.
//
// Only on the way OUT. Inside the app the page already says which agent a row
// belongs to, and a prefix there would be the same word on every line; on a
// phone or in an inbox it is the difference between a message you can act on
// and one you have to go and identify.
//
// "[<agent>@<service>]:" when there is an agent, "[<service>]:" when there is
// not, so the shape is always the same and the deployment is always named: a
// person with two gohorts needs to know which one is talking.
//
// The source is passed as EMPTY on any path whose transport already names the
// agent. The bridge tags an agent-aware send with "[<name>] " of its own
// (apps/bridges/bridges.go), which is per-channel configurable and the owner's
// to turn off, so repeating it here produced "[Wren] [Wren@Gohort] ...". The
// caller decides, rather than this function re-deriving the bridge's tagging
// rules and drifting from them the first time one of those options changes.
func noticePrefix(source string) string {
	service := strings.TrimSpace(ServiceName())
	if service == "" {
		service = "gohort"
	}
	if source = strings.TrimSpace(source); source != "" {
		return "[" + source + "@" + service + "]:"
	}
	return "[" + service + "]:"
}

// forwardNoticeTo is registered as core's NoticeForwarder, so a notice written
// by ANY app reaches the owner the same way. Core owns the store, the bell and
// the preference; this owns the transports, because knowing what a phantom
// bridge is does not belong in the hub.
func forwardNoticeTo(owner, source, subject, body string) {
	// AuthDB is a hook, and a hook can be unset: during boot, in a test, in any
	// host that wires the runtime without the auth surface. Forwarding is the
	// optional half of this feature and must never be the reason a refusal
	// takes the process down with it.
	if AuthDB == nil {
		return
	}
	// Resolved, not raw: an owner who has never been asked has their existing
	// behaviour filled in rather than being silently switched off. See
	// ResolveNotifyForward.
	where := ResolveNotifyForward(AuthDB(), owner)
	if where == "" || where == "off" {
		return
	}
	prefix := noticePrefix(source)
	if where == "email" || where == "both" {
		// NotifyUser is a no-op unless the username is itself an address and
		// mail is configured, which is the existing contract everywhere else.
		NotifyUser(owner, prefix+" "+subject, body)
	}
	if where == "phone" || where == "both" {
		link, ok := ActiveMessagingLink()
		if !ok {
			Log("[orchestrate.notify] %s wants phone forwarding but no messaging bridge is active", owner)
			return
		}
		self, ok := link.OwnerHandle(owner)
		if !ok {
			Log("[orchestrate.notify] %s wants phone forwarding but no owner handle is configured", owner)
			return
		}
		if err := link.SendToChat(owner, self, prefix+" "+body); err != nil {
			Log("[orchestrate.notify] forwarding to %s failed: %v", owner, err)
		}
	}
}

// noticePhoneReady answers core's one question about the phone transport: can
// this user be reached by text at all. Registered as NoticePhoneReady so the
// forwarding chooser can say which options actually deliver, without core
// learning what a bridge is.
func noticePhoneReady(user string) bool {
	link, ok := ActiveMessagingLink()
	if !ok {
		return false
	}
	_, ok = link.OwnerHandle(user)
	return ok
}

// registerNoticeTransports wires this app's transports into core's hooks. Call
// once at startup.
//
// OnWaiting sends on every notice that says something is waiting on its owner,
// the first time, whoever wrote it: a queued change approval, someone asking
// for a share, a tool waiting to run unattended. Before, only the ones written
// through notify went out, so with forwarding on, a change waiting for
// approval still reached nobody's phone.
func registerNoticeTransports(T *OrchestrateApp) {
	NoticeForwarder = forwardNoticeTo
	NoticePhoneReady = noticePhoneReady
	notices.OnWaiting = func(n notices.Notice) { go T.forwardNotice(n) }
}

// notifyToolWithheld is the refusal that is the owner's own standing decision.
//
// Nothing is queued and nothing is waiting on them, which is exactly why it
// needs saying somewhere durable: the run reports it in a line nobody reads
// unless they already suspect something, and there is no pending badge to
// notice. A schedule quietly doing three quarters of its job is the failure
// this catches.
func (T *OrchestrateApp) notifyToolWithheld(owner, agentID, tool string) {
	T.notify(owner, notices.Notice{
		Agent: agentID,
		Kind:  notices.KindStopped,
		Title: fmt.Sprintf("%q was not run on an unattended fire", tool),
		Body: fmt.Sprintf("%s is marked never unattended for this agent, so the run stopped short of it rather than asking. "+
			"Nothing is waiting on you. If this schedule is meant to do that work, clear the mark on the agent (or on the one that owns it); "+
			"otherwise the work belongs in a conversation where you are present.", tool),
	})
}

// notifyToolHeld tells the owner a call to a tool they set to Ask was held on
// a run nobody was watching. Nothing is queued: Ask needs an answer on each
// call, and the run that made this one has ended.
func (T *OrchestrateApp) notifyToolHeld(owner, agentID, tool string) {
	T.notify(owner, notices.Notice{
		Agent: agentID,
		Kind:  notices.KindStopped,
		Title: fmt.Sprintf("%q was held on an unattended run", tool),
		Body: fmt.Sprintf("%s is set to Ask for this agent's unattended runs, which means asking you on every call, and nobody was watching this one, so it was not run. "+
			"To let scheduled runs use it, set its Unattended row to Always allow or Default on the agent's Security page; "+
			"otherwise do that work in a conversation where you are present.", tool),
	})
}

// toolQueuedNotice is the other refusal: something IS waiting on the owner.
// queueApproval rings it as the request is queued.
//
// The Permissions pane already carries it and owns the badge, so this does not
// duplicate that job; it exists so the fact can leave the building. A schedule
// that fires at 5am and needs a decision is useless news at 9am if the only
// place it lives is a pane nobody opened.
func toolQueuedNotice(tool string) notices.Notice {
	return notices.Notice{
		Title: fmt.Sprintf("%q needs your approval to run unattended", tool),
		Body: fmt.Sprintf("An unattended run wanted %s and it dispatches through a credential set to ask before every call. "+
			"The call was refused for that fire and queued: approve it once in the Permissions pane and later fires run it.", tool),
	}
}

// recordAgentNotice files what an agent said to its owner in its own words.
//
// Kind is KindReport: no decision is implied and nothing is waiting. The title
// is the message's first line, because a notice is a row in a list and a row
// that is four paragraphs long is one nobody scans past.
//
// Stored directly rather than through notify, so it does NOT forward. The
// caller (notify_owner) is already an explicit reach-out; running it through the
// forwarding preference as well would either double-send or, since that
// preference is off by default, quietly turn a tool that always texted into
// one that usually does not.
func recordAgentNotice(owner, agentID, text string) {
	text = strings.TrimSpace(text)
	if text == "" || RootDB == nil {
		return
	}
	title, body := text, ""
	if line, rest, ok := strings.Cut(text, "\n"); ok && strings.TrimSpace(rest) != "" {
		title, body = strings.TrimSpace(line), strings.TrimSpace(rest)
	}
	if r := []rune(title); len(r) > 120 {
		title, body = strings.TrimSpace(string(r[:120]))+"...", text
	}
	notices.Record(RootDB, notices.Notice{
		Owner: owner, Agent: agentID, Kind: notices.KindReport,
		Title: title, Body: body,
	})
}

// noticeSourceName is the db-handle form of noticeSource, for the call sites
// that hold a store rather than the app.
func noticeSourceName(udb Database, agentID string) string {
	if strings.TrimSpace(agentID) == "" {
		return ""
	}
	if rec, ok := loadAgent(udb, agentID); ok && strings.TrimSpace(rec.Name) != "" {
		return rec.Name
	}
	return agentID
}

// notifySent is what notify_owner tells the agent, on every path that worked.
//
// One sentence, and deliberately no routing. WHERE a notification went is the
// owner's setting and none of the agent's business, and a result that hands the
// model those mechanics gets them narrated straight back at the owner: the tool
// description says the routing is not the agent's concern, and then the result
// used to describe it in detail, so an agent answered "it's in your
// Notifications, forwarding to your phone is off, want me to turn that on?" —
// reporting on plumbing and offering to change a preference it does not own.
//
// The one exception is an attachment that could not be delivered, because that
// changes what the agent should do next rather than merely describing what
// happened.
const notifySent = "Sent."

// notifyMissingDependencies tells an agent's OWNER that a run by somebody else
// found the agent referencing things it can no longer reach.
//
// To the owner, because they are the only one who can do anything about it:
// remove the reference, or ask whoever shared the thing to share it again. The
// person running the agent cannot, and telling them would be reporting somebody
// else's configuration at them. An owner running their own agent is not told
// here: the session's breadcrumb is in front of them, and the take-back that
// caused it already sent them a notice.
//
// This replaces a collections-only notice from the search path, written when a
// shared agent's collections resolved as the RUNNER and were withheld for being
// private to the owner. They resolve as the owner now, so the only way one is
// withheld is the one every kind shares: its owner took it back or deleted it.
//
// Folded per (owner, agent) by the notice's own fingerprint, so an agent run
// hourly by three people is one row with a count rather than a stream. The body
// names the things, because "something was missing" is a support ticket and
// "Runbooks was missing" is something to act on.
func notifyMissingDependencies(owner, runBy, agentID string, refs []missingRef) {
	if orchRef == nil || strings.TrimSpace(owner) == "" || owner == runBy || len(refs) == 0 {
		return
	}
	names := make([]string, 0, len(refs))
	for _, r := range refs {
		names = append(names, "\""+r.Name+"\"")
	}
	orchRef.notify(owner, notices.Notice{
		Agent: agentID,
		Kind:  notices.KindStopped,
		Title: "An agent you shared ran without " + strings.Join(names, ", "),
		Body: "Somebody else ran this agent, and it references " + missingRefList(refs) +
			", which it can no longer reach: each was taken back by whoever shared it, or deleted. The agent answered without them. " +
			"Remove them from the agent's Tools, Skills or Knowledge, or ask whoever shared them to share them again.",
	})
}
