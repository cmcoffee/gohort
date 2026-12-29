package orchestrate

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/messaging"
	"github.com/cmcoffee/gohort/core/notices"
)

// canonicalToolName maps a possibly-retired tool name to the live name, or
// returns it unchanged (core's CanonicalToolName, where the renames are kept).
// Used when intersecting an agent's AllowedTools with the live catalog: those
// lists persist verbatim, so an agent authored before a rename keeps the dead
// name, and resolving it when the allow-set is built self-heals every such
// agent in place.
func canonicalToolName(name string) string { return CanonicalToolName(name) }

// localChatTime reformats a message timestamp into the deployment's LOCAL zone
// — the same zone the model sees in the [Current date & time] stamp — and
// appends a coarse relative age. The bridge stores timestamps as RFC3339 UTC
// ("2026-07-15T02:00:30Z"); handing those to the model alongside a local
// current-time stamp forces it to convert UTC in its head, and a worker LLM is
// bad at that ("an hour ago" when it was six). Rendering local + "(5h ago)"
// removes the conversion entirely. Unparseable input is returned unchanged so a
// timestamp is never silently dropped.
func localChatTime(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.Local().Format("Jan 2 3:04 PM MST") + " (" + relativeAge(time.Now(), t) + ")"
}

// relativeAge renders now-then as a short human span ("just now", "20m ago",
// "5h ago", "3d ago"). A negative span (clock skew / future stamp) reads as
// "just now" rather than a confusing negative.
func relativeAge(now, then time.Time) string {
	d := now.Sub(then)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// channelChatTools builds the CHANNEL-SCOPED messaging tools for an agent that
// reservedDynamicToolNames are the per-agent framework tools assembled at
// dispatch (channel messaging + operator/fleet) — not in the static catalog, so
// temp-tool creation can't see them without this. Registered so an agent can't
// author a temp tool named e.g. send_message that shadows the real one.
func init() {
	RegisterReservedToolName(
		// channel-scoped messaging
		"send_message", "list_chats", "read_chat", "list_members", "search_chat",
		// operator / fleet
		"message_contact", "notify_owner", "await_result", "delegate",
		"request_thread_binding", "release_thread_binding", "set_thread_wake",
		"authorize_channel_sender",
		"create_event_monitor", "delete_event_monitor", "list_event_monitors", "set_timer", "schedule",
		"create_standing_agent", "delete_standing_agent", "list_standing_agents",
		"set_standing_paused", "run_standing_now", "inspect_run", "list_runs",
	)
}

// inheritedChannelChain gates the DELEGATED half of channel access against the
// target's own tool allow-list, and returns the chain to actually pass through
// (nil = own channels only).
//
// The channel tools are force-added AFTER the allow-list resolves, so they land
// in the catalog whether or not the agent lists them. That's long-standing and
// deliberate for an agent's OWN channels — binding a channel to an agent is the
// grant. Extending it to a dispatch chain, though, would hand messaging tools to
// a delegate that never had any: an agent curated down to a narrow list, or set
// to no tools at all, would gain list_chats / read_chat / send_message purely by
// being delegated to. A delegation should widen what an agent can REACH, never
// what it can DO.
//
// So: an agent with no explicit allow-list (everything) takes the inherited
// channels; a curated one takes them only if it actually lists a channel tool.
// Its own channels are unaffected either way — that path is untouched.
func inheritedChannelChain(target AgentRecord, via []string) []string {
	if len(via) == 0 || len(target.AllowedTools) == 0 {
		return via // nothing inherited, or "everything" — unchanged behavior
	}
	for _, n := range target.AllowedTools {
		switch canonicalToolName(n) {
		case "list_chats", "read_chat", "send_message", "list_members":
			return via
		}
	}
	return nil
}

// channelsAccessibleToAgent returns the channels an agent may read/send on: its
// own bound channels, channels an ANCESTOR (up the OwnedBy chain) is bound to (a
// sub-agent inheriting its parent's channels), and channels it — or an ancestor —
// has been explicitly granted as an AuthorizedSender. This is the SEE side of the
// hybrid model: a sub-agent can resolve + list exactly the channels it may act on,
// matching the send-authority predicate (channelSenderAuthorized) so visibility
// and delivery agree.
//
// via carries the agent ids of the LIVE DISPATCH CHAIN — the agent that
// dispatched this run and whoever dispatched that one. Ownership is a standing
// relationship; a dispatch is a runtime edge, and an agent handed a task by a
// parent needs to reach the channels that parent reaches, or every delivery has
// to bounce back through the parent to be relayed. Each via id contributes its
// OWN accessible set (its bindings, its ancestors', its grants), so the result
// can never exceed what the dispatching parent itself could reach — authority
// narrows down a chain, exactly as dispatchOrigin enforces for dispatch targets.
//
// Note the deliberate asymmetry with channelSenderAuthorized: visibility follows
// the dispatch chain, the proactive-send BYPASS does not. A dispatched sub-agent
// can address the parent's channels, and its proactive sends land in the same
// approval queue the parent's own would — a runtime edge grants reach, not
// standing authority to message people unprompted.
func channelsAccessibleToAgent(udb Database, owner, agentID string, via ...string) []Channel {
	chain := map[string]bool{} // the agent + every ancestor + the dispatch chain
	seen := map[string]bool{}
	for _, seed := range append([]string{agentID}, via...) {
		for id := seed; id != "" && !seen[id]; {
			seen[id] = true
			chain[id] = true
			rec, ok := loadAgent(udb, id)
			if !ok {
				break
			}
			id = rec.OwnedBy
		}
	}
	var out []Channel
	for _, ch := range ListChannels(RootDB, owner) {
		if chain[ch.AgentID] { // bound to the agent or an ancestor
			out = append(out, ch)
			continue
		}
		for _, s := range ch.AuthorizedSenders {
			if chain[s] { // explicitly granted to the agent or an ancestor
				out = append(out, ch)
				break
			}
		}
	}
	return out
}

// has channels — list_chats / read_chat / send_message. Scope is the agent's
// bound channels: a whole-service binding (Address=="") widens to every thread
// on that service; a per-contact binding narrows to that chat. The "global view"
// is just the special case of holding a whole-service channel — no separate
// mode. Returns nil when the agent has no channels or no messaging transport
// (Bridges) has registered. via carries the live dispatch chain — see
// channelsAccessibleToAgent — so a dispatched sub-agent can reach the channels
// the agent that dispatched it reaches.
func channelChatTools(sess *ToolSession, owner, agentID string, via ...string) []AgentToolDef {
	chans := channelsAccessibleToAgent(UserDB(orchestrateBaseDB, owner), owner, agentID, via...)
	if len(chans) == 0 {
		return nil
	}
	ct, ok := ActiveChannelThreads()
	if !ok {
		return nil
	}
	wholeService := map[string]bool{}
	addrSet := map[string]bool{}
	// Recipients already told, this turn, that a text-only send had a fresh
	// picture beside it: the next text-only send to them goes (unsentPicture).
	var textOnlyMu sync.Mutex
	textOnlyOK := map[string]bool{}
	for _, ch := range chans {
		if ch.Service == "" {
			continue // inert channel — no source hooked, nothing to read/send
		}
		if ch.Address == "" {
			wholeService[ch.Service] = true
		} else {
			addrSet[ch.Address] = true
		}
	}
	inScope := func(t ChannelThreadInfo) bool {
		if wholeService[t.Service] {
			return true
		}
		return (t.ChatID != "" && addrSet[t.ChatID]) || (t.Handle != "" && addrSet[t.Handle])
	}
	scopedThreads := func() []ChannelThreadInfo {
		var out []ChannelThreadInfo
		for _, t := range ct.Threads(owner) {
			if inScope(t) {
				out = append(out, t)
			}
		}
		return out
	}
	// channelOf names the channel a conversation belongs to: the one bound to
	// it, or else the whole-service one it rides. The owner calls a chat by its
	// channel's name ("send it to Family"), and the transport's own name for the
	// conversation is often something else.
	channelOf := func(t ChannelThreadInfo) string {
		whole := ""
		for _, ch := range chans {
			name := strings.TrimSpace(ch.Name)
			if name == "" || ch.Service != t.Service {
				continue
			}
			if ch.Address == "" {
				whole = chFirst(whole, name)
			} else if ch.Address == t.ChatID || (t.Handle != "" && ch.Address == t.Handle) {
				return name
			}
		}
		return whole
	}
	// channelNamed finds one of the agent's channels by name, as the owner
	// might say it: "Family", or "the Family channel".
	channelNamed := func(to string) (Channel, bool) {
		want := strings.TrimSpace(to)
		low := strings.ToLower(want)
		low = strings.TrimSpace(strings.TrimPrefix(low, "the "))
		low = strings.TrimSpace(strings.TrimSuffix(low, " channel"))
		for _, ch := range chans {
			if ch.Service != "" && strings.TrimSpace(ch.Name) != "" && strings.EqualFold(strings.TrimSpace(ch.Name), low) {
				return ch, true
			}
		}
		return Channel{}, false
	}
	// resolve turns a loose recipient (display name / handle / chat_id, or the
	// name of a channel bound to one conversation) into a concrete (chatID,
	// handle) WITHIN the agent's scope. A whole-service channel also allows a
	// brand-new handle not yet in a thread; a per-contact channel can only
	// reach its bound chats.
	resolve := func(to string) (chatID, handle string, ok bool) {
		for _, t := range scopedThreads() {
			if to == t.ChatID || (t.Handle != "" && to == t.Handle) || (t.DisplayName != "" && strings.EqualFold(to, t.DisplayName)) {
				return t.ChatID, t.Handle, true
			}
		}
		if ch, named := channelNamed(to); named && ch.Address != "" {
			for _, t := range scopedThreads() {
				if t.Service == ch.Service && (ch.Address == t.ChatID || (t.Handle != "" && ch.Address == t.Handle)) {
					return t.ChatID, t.Handle, true
				}
			}
			// Bound to a contact with no thread yet: its address is the handle.
			if LooksLikeHandle(ch.Address) {
				return "", ch.Address, true
			}
		}
		if len(wholeService) > 0 && LooksLikeHandle(to) {
			return "", to, true
		}
		return "", "", false
	}

	// visible: a request someone else started reads only the conversation it
	// came from; the owner's other chats on the channel stay the owner's
	// (standingGrantApplies).
	visible := func(ctx context.Context, t ChannelThreadInfo) bool {
		return standingGrantApplies(ctx, operatorRecipientKey(t.ChatID, t.Handle))
	}
	// readable finds chatID among the threads this request may read.
	readable := func(ctx context.Context, chatID string) error {
		for _, t := range scopedThreads() {
			if t.ChatID != chatID {
				continue
			}
			if !visible(ctx, t) {
				return fmt.Errorf("chat %q is not readable on this request: someone other than the owner asked, and only the conversation they wrote from is open to them", chatID)
			}
			return nil
		}
		return fmt.Errorf("no chat %q on your channels: use a chat_id from list_chats", chatID)
	}

	tools := []AgentToolDef{
		{
			Tool: Tool{
				Name: "list_chats",
				// What comes back is other people's messages and the names they
				// chose: outside content, fenced and scanned like a fetched page.
				FetchesExternal: true,
				Description:     "List the conversations on the channels YOU can reach (your own, plus any inherited from the agent that dispatched you) with display name, handle, the channel each belongs to, and chat id, so you can read or message one. Scoped to those channels only (you can't see chats outside them). Read-only.",
				Parameters:      map[string]ToolParam{"limit": {Type: "number", Description: "Max conversations (default 20)."}},
			},
			Handler: func(ctx context.Context, args map[string]any) (string, error) {
				limit := oArgInt(args, "limit")
				if limit <= 0 {
					limit = 20
				}
				var threads []ChannelThreadInfo
				for _, t := range scopedThreads() {
					if visible(ctx, t) {
						threads = append(threads, t)
					}
				}
				if len(threads) == 0 {
					return "No conversations on your channels yet.", nil
				}
				if len(threads) > limit {
					threads = threads[:limit]
				}
				var b strings.Builder
				for _, t := range threads {
					name := chFirst(t.DisplayName, t.Handle, t.ChatID)
					fmt.Fprintf(&b, "- %s", name)
					if t.Handle != "" && t.Handle != name {
						fmt.Fprintf(&b, " (%s)", t.Handle)
					}
					if chName := channelOf(t); chName != "" {
						fmt.Fprintf(&b, " on the %q channel", chName)
					}
					fmt.Fprintf(&b, " [%s, chat_id: %s]", ServiceDisplayName(t.Service), t.ChatID)
					if t.LastAt != "" {
						fmt.Fprintf(&b, " last %s", localChatTime(t.LastAt))
					}
					b.WriteString("\n")
				}
				return strings.TrimSpace(b.String()), nil
			},
		},
		{
			Tool: Tool{
				Name: "read_chat",
				// What comes back is other people's messages and the names they
				// chose: outside content, fenced and scanned like a fetched page.
				FetchesExternal: true,
				Description:     "Read recent messages from one conversation, plus its participants and their handles (phone/email), so in a group you can reach a specific person by number. Use a chat_id from list_chats. Read-only.",
				Parameters: map[string]ToolParam{
					"chat_id": {Type: "string", Description: "The conversation's chat id (from list_chats)."},
					"limit":   {Type: "number", Description: "How many recent messages (default 20)."},
				},
				Required: []string{"chat_id"},
			},
			Handler: func(ctx context.Context, args map[string]any) (string, error) {
				chatID := strings.TrimSpace(oArgStr(args, "chat_id"))
				if chatID == "" {
					return "", fmt.Errorf("chat_id is required")
				}
				// Enforce scope — only chats on this agent's channels are readable.
				if err := readable(ctx, chatID); err != nil {
					return "", err
				}
				msgs := ct.Messages(owner, chatID, oArgInt(args, "limit"))
				if len(msgs) == 0 {
					return "No messages in that conversation yet.", nil
				}
				var b strings.Builder
				// Lead with the participant roster (name + handle) so a group-bound
				// agent can reach a specific person by number — group messages are
				// attributed by name, but the handle lives in the roster.
				if members := ct.Members(owner, chatID); len(members) > 0 {
					b.WriteString("Participants:\n")
					for _, m := range members {
						nm := m.Name
						if nm == "" {
							nm = m.Handle
						}
						fmt.Fprintf(&b, "  - %s (%s)\n", nm, m.Handle)
					}
					b.WriteString("\nMessages:\n")
				}
				for _, m := range msgs {
					who := m.Sender
					if who == "" {
						if m.Role == "assistant" {
							who = "me"
						} else {
							who = "them"
						}
					}
					ts := ""
					if m.Timestamp != "" {
						ts = "[" + localChatTime(m.Timestamp) + "] "
					}
					fmt.Fprintf(&b, "%s%s: %s\n", ts, who, m.Text)
				}
				return strings.TrimSpace(b.String()), nil
			},
		},
		{
			Tool: Tool{
				Name:        "list_members",
				Description: "List a conversation's participants with their handles (phone/email): the roster you need to reach a specific person in a group by number. Use a chat_id from list_chats. Read-only.",
				Parameters: map[string]ToolParam{
					"chat_id": {Type: "string", Description: "The conversation's chat id (from list_chats)."},
				},
				Required: []string{"chat_id"},
			},
			Handler: func(ctx context.Context, args map[string]any) (string, error) {
				chatID := strings.TrimSpace(oArgStr(args, "chat_id"))
				if chatID == "" {
					return "", fmt.Errorf("chat_id is required")
				}
				if err := readable(ctx, chatID); err != nil {
					return "", err
				}
				members := ct.Members(owner, chatID)
				if len(members) == 0 {
					return "No known participants for that conversation yet.", nil
				}
				var b strings.Builder
				for _, m := range members {
					nm := m.Name
					if nm == "" {
						nm = m.Handle
					}
					fmt.Fprintf(&b, "- %s: %s\n", nm, m.Handle)
				}
				return strings.TrimSpace(b.String()), nil
			},
		},
		{
			Tool: Tool{
				Name:        "send_message",
				Description: "Send a message OUT over one of the channels you can reach (your own, or one inherited from the agent that dispatched you), to a contact or group on your channels. Set `to` to a display name, handle (phone/email), or chat_id from list_chats, or to the name of a channel that is bound to one conversation. Scoped to those channels only. To send an image/file, pass its workspace path in `attachments`. NOTE: if you are simply REPLYING to someone who just messaged you, you don't need this tool, put your text in your reply and attach images to it; it delivers in-thread. Use this to reach a DIFFERENT contact/group or to message proactively. Contacting a real person is consequential, so it queues for the user's approval unless they've pre-authorized that recipient (replies in-thread send without a gate).",
				Parameters: map[string]ToolParam{
					"to":          {Type: "string", Description: "Recipient as shown by list_chats: a display name, handle (phone/email), or chat_id; or a channel's name when that channel is bound to one conversation. (Alias: chat_id.)"},
					"text":        {Type: "string", Description: "The message text to send to the channel. (Alias: message.)"},
					"parts":       {Type: "array", Items: &ToolParam{Type: "string"}, Description: "Several messages to send one after another, each its own message, in order (after text, if text is set too). Only when the person asked for separate messages; never for alternative drafts of one message. A second send_message to the same recipient in one turn is held, so this is the way to send several."},
					"chat_id":     {Type: "string", Description: "Alias for `to` (a conversation's chat id): accepted for compatibility; prefer `to`."},
					"message":     {Type: "string", Description: "Alias for `text`: accepted for compatibility; prefer `text`."},
					"attachments": {Type: "array", Items: &ToolParam{Type: "string"}, Description: attachmentsParamDesc},
					"attachment":  {Type: "string", Description: "Singular alias for `attachments`: a single attachment ref (workspace file, media id, or image/video URL). Accepted for compatibility; prefer `attachments`."},
				},
				// No hard-required set: a recipient may arrive as `to` OR `chat_id`
				// and the body as `text` OR `message`; the handler validates the pair.
			},
			Handler: func(ctx context.Context, args map[string]any) (string, error) {
				to := strings.TrimSpace(oArgStr(args, "to"))
				if to == "" {
					to = strings.TrimSpace(oArgStr(args, "chat_id")) // alias
				}
				text := strings.TrimSpace(oArgStr(args, "text"))
				if text == "" {
					text = strings.TrimSpace(oArgStr(args, "message")) // alias
				}
				msgs := messageParts(text, args["parts"])
				if to == "" || len(msgs) == 0 {
					return "", fmt.Errorf("a recipient (`to`, or its alias `chat_id`) and message text (`text`, its alias `message`, or `parts`) are both required")
				}
				text = strings.Join(msgs, "\n\n")
				chatID, handle, ok := resolve(to)
				if !ok {
					// A channel over a whole service names no one conversation:
					// say which it could be rather than guess.
					if ch, named := channelNamed(to); named && ch.Address == "" {
						var opts []string
						for _, t := range scopedThreads() {
							if t.Service == ch.Service && visible(ctx, t) {
								opts = append(opts, chFirst(t.DisplayName, t.Handle, t.ChatID))
							}
							if len(opts) == 8 {
								break
							}
						}
						return "", fmt.Errorf("the %q channel covers every %s conversation, so it names no one recipient: say which (%s), or check list_chats", strings.TrimSpace(ch.Name), ServiceDisplayName(ch.Service), strings.Join(opts, ", "))
					}
					// The usual miss is naming the person who just spoke, in a
					// group, instead of the conversation itself.
					if sess != nil && sess.ReplyAuthorizedKey != "" {
						return "", fmt.Errorf("no recipient %q on your channels. To write in the conversation you are answering, put the text in your reply, or use to=%q; otherwise use a name, handle, or chat_id from list_chats", to, sess.ReplyAuthorizedKey)
					}
					return "", fmt.Errorf("no recipient %q on your channels: use a name, handle, or chat_id from list_chats", to)
				}
				recip := operatorRecipientKey(chatID, handle)
				label := chFirst(handle, chatID)
				images, videos := messageMedia(sess, args, text)
				// Only for another conversation: a reply where the person is
				// carries the turn's own pictures already.
				if len(images) == 0 && len(videos) == 0 && !isReplyToActiveInbound(sess, recip) {
					if id, what, ok := unsentPicture(sess); ok {
						textOnlyMu.Lock()
						asked := textOnlyOK[recip]
						textOnlyOK[recip] = true
						textOnlyMu.Unlock()
						if !asked {
							return "", fmt.Errorf("not sent yet: nothing is attached, and %s. If this message is meant to carry it, call send_message again with attachments [%q]. If it is text only, call again as it is and it goes", what, id)
						}
					}
				}
				if familyContactBlocked(owner, agentID, recip) {
					return fmt.Sprintf("Messaging %s is blocked in the user's permission settings: not sent.", label), nil
				}
				// Replying to the conversation that just messaged us is in-thread,
				// not a proactive reach-out, so no approval queue; and it is the
				// turn's reply rather than a message beside it (replyInThread).
				if isReplyToActiveInbound(sess, recip) {
					return replyInThread(sess, label, msgs, images, videos), nil
				}
				// A standing approval is the owner's say-so for the owner's own
				// asks, not for someone else's (standingGrantApplies).
				standing := standingGrantApplies(ctx, recip)
				if standing && familyContactAllowed(owner, agentID, recip) {
					// If this chat is a bound channel, make its agent see the post
					// (channel session + cortex) so it can field follow-ups.
					if err := deliverParts(sess, owner, agentID, chatID, handle, msgs, images, videos); err != nil {
						return "", err
					}
					return fmt.Sprintf("Sent %sto %s (you've pre-authorized this recipient).", partsCount(msgs), label), nil
				}
				// Authorized sender: this agent — or a parent it's owned by — may
				// deliver to this channel (inherited down the ownership chain). Send
				// without queuing; the grant is the approval.
				if standing && channelSenderAuthorized(UserDB(orchestrateBaseDB, owner), owner, chatID, handle, agentID) {
					if err := deliverParts(sess, owner, agentID, chatID, handle, msgs, images, videos); err != nil {
						return "", err
					}
					return fmt.Sprintf("Sent %sto %s (authorized sender for this channel).", partsCount(msgs), label), nil
				}
				// Agent rides the queued record so the approved send tags with
				// this agent's name (if it opted into TagName). The direct-send
				// paths above pass agentID straight to operatorDeliverMessage, but
				// this approval-gated path delivers LATER from the stored
				// Authorization — and it dropped agentID, so an approved proactive
				// message went out UNsigned while an authorized one to the same
				// contact was signed. The delivery reads a.Agent (console.go
				// send_message approval), so populate it.
				a, _ := queueApproval(Authorization{
					Owner: owner, Action: "send_message", Agent: agentID, ChatID: chatID, Handle: handle, Text: text, Images: images, Videos: videos,
				}, notices.Notice{})
				// Decide it here if someone is watching, instead of leaving the
				// user to find it on the Permissions tile.
				if sess != nil && sess.PendingApprovalPrompt != nil {
					sess.PendingApprovalPrompt(a)
				}
				joined := ""
				if len(msgs) > 1 {
					joined = fmt.Sprintf(" Its %d parts go as ONE message: an approval sends one.", len(msgs))
				}
				return fmt.Sprintf("Queued a message to %s for the user's approval (id %s): it sends once approved.%s", label, a.ID, joined), nil
			},
		},
	}
	// search_chat — the retrieval half of "channels store, cortex pulls". An
	// inbound-only channel with no wake accumulates history nobody pushed into
	// the agent's context; this is how "what was the last thing said about X"
	// gets answered from another conversation without that feed living in the
	// prompt. Present only when the transport implements the optional
	// ChannelSearcher capability, so a minimal transport still registers.
	if searcher, ok := ct.(ChannelSearcher); ok {
		tools = append(tools, AgentToolDef{
			Tool: Tool{
				Name: "search_chat",
				// What comes back is other people's messages and the names they
				// chose: outside content, fenced and scanned like a fetched page.
				FetchesExternal: true,
				Description: "Search past messages on your channels for a word or phrase: the way to answer \"what was the last thing said about X?\" from a conversation you aren't currently reading. " +
					"Searches the FULL stored history (read_chat only shows the recent tail), newest matches first. Case-insensitive. Read-only.",
				Parameters: map[string]ToolParam{
					"query":   {Type: "string", Description: "The word or phrase to find: a topic, a name, an error string."},
					"chat_id": {Type: "string", Description: "Optional: limit to one conversation (chat_id from list_chats). Omit to search every conversation on your channels."},
					"limit":   {Type: "number", Description: "Max matches to return (default 10)."},
				},
				Required: []string{"query"},
			},
			Handler: func(ctx context.Context, args map[string]any) (string, error) {
				query := strings.TrimSpace(oArgStr(args, "query"))
				if query == "" {
					return "", fmt.Errorf("query is required")
				}
				limit := oArgInt(args, "limit")
				if limit <= 0 {
					limit = 10
				}
				chatID := strings.TrimSpace(oArgStr(args, "chat_id"))
				type hit struct {
					chat string
					line ChannelLine
				}
				var hits []hit
				if chatID != "" {
					if err := readable(ctx, chatID); err != nil {
						return "", err
					}
				}
				for _, t := range scopedThreads() {
					if (chatID != "" && t.ChatID != chatID) || !visible(ctx, t) {
						continue
					}
					name := chFirst(t.DisplayName, t.Handle, t.ChatID)
					for _, ln := range searcher.SearchMessages(owner, t.ChatID, query, limit) {
						hits = append(hits, hit{chat: name, line: ln})
					}
				}
				if len(hits) == 0 {
					return fmt.Sprintf("No messages mentioning %q on your channels.", query), nil
				}
				// Newest first across conversations; RFC3339 timestamps sort
				// lexically. Then cap — per-chat search already capped, this
				// bounds the cross-chat union.
				sort.SliceStable(hits, func(i, j int) bool { return hits[i].line.Timestamp > hits[j].line.Timestamp })
				if len(hits) > limit {
					hits = hits[:limit]
				}
				var b strings.Builder
				for _, h := range hits {
					who := chFirst(h.line.Sender, h.line.Role)
					fmt.Fprintf(&b, "[%s] %s, %s: %s\n", h.chat, localChatTime(h.line.Timestamp), who, h.line.Text)
				}
				return strings.TrimSpace(b.String()), nil
			},
		})
	}
	return tools
}

// looksLikeHandle moved to core.LooksLikeHandle — the canonical, shared handle
// test (orchestrate + bridges) so both sides agree on what counts as a handle.
// The prior local copy was laxer (first-char check) and disagreed with the
// transport side; the shared version requires an email or a ≥5-digit phone.

// channelForChat finds the channel (any of the owner's) bound to a chat — by a
// per-contact/group binding whose Address is the chat id or the contact handle.
// Whole-service channels (Address=="") are skipped: matching one needs the
// service to disambiguate, which the send path doesn't carry. Returns false when
// no channel is bound to the chat.
func channelForChat(owner, chatID, handle string) (Channel, bool) {
	chatID, handle = strings.TrimSpace(chatID), strings.TrimSpace(handle)
	want := messaging.ConversationAddresses(owner, "", chatID, handle)
	var wholeService *Channel
	for _, ch := range ListChannels(RootDB, owner) {
		if ch.Address == "" {
			if ch.Service != "" && wholeService == nil {
				c := ch
				wholeService = &c
			}
			continue
		}
		if want[ch.Address] {
			return ch, true // exact per-contact binding wins, under any of the chat's ids
		}
	}
	// Fall back to a whole-service ("global view") channel when no per-contact
	// channel claims the chat — so a send to a conversation only covered by the
	// agent's global channel still records (notify_owner to the owner, the owner's
	// own 1:1 reached via a whole-service binding). Single-service deployments
	// resolve uniquely; with multiple whole-service channels this picks the
	// first — fine until per-service disambiguation actually matters.
	if wholeService != nil {
		return *wholeService, true
	}
	return Channel{}, false
}

// recordChannelPost makes a channel's bound agent SEE a message sent down its
// channel — by ANY agent (the Operator sharing a profile into a group Pebble
// fronts) OR by the channel agent itself via a dispatch (which runs in a
// throwaway dispatch:<...> session, disconnected from the channel thread). Direct
// messaging is allowed; the rule is just that the channel's agent sees
// everything on its channel. Without this the post is delivered but never enters
// the channel agent's session or cortex, so when the group replies the agent has
// no idea what was "said" (relayed-and-forgot). Records the text as an assistant
// turn in the channel session (so it's in-context on the next inbound) AND feeds
// the cortex (durable awareness past compaction). The dedupe below absorbs a
// double-send (sent directly AND via a dispatch). No-op when no channel is bound
// to the chat. db is the owner's per-user session store.
func recordChannelPost(db Database, owner, chatID, handle, text string) {
	text = strings.TrimSpace(text)
	if db == nil || owner == "" || text == "" {
		return
	}
	ch, ok := channelForChat(owner, chatID, handle)
	if !ok || ch.AgentID == "" {
		return
	}
	// Channel = relay, Cortex = thread: a DEDICATED cortex agent's traffic lives
	// in its cortex — the same session channel_runner runs its inbound in — so
	// write the post there, as a real assistant turn, where the agent reads it.
	// A per-room agent (non-cortex, or multi-channel) writes to its channel
	// session and gets a separate cortex digest.
	toCortex := false
	if ag, ok := loadAgent(db, ch.AgentID); ok && ag.Cortex &&
		len(ListChannelsForAgent(RootDB, owner, ch.AgentID)) == 1 {
		toCortex = true
	}
	sid := ChannelSessionKey(ch, chatID)
	if toCortex {
		sid = cortexSessionID(ch.AgentID)
	}
	sess, _ := loadChatSession(db, ch.AgentID, sid)
	now := time.Now()
	if strings.TrimSpace(sess.ID) == "" {
		sess.ID, sess.AgentID, sess.Created = sid, ch.AgentID, now
	}
	// Dedupe a double-send (the agent both sent directly AND dispatched the
	// channel agent to post): if the last turn is the same text, do nothing.
	if n := len(sess.Messages); n > 0 && strings.TrimSpace(sess.Messages[n-1].Content) == text {
		return
	}
	sess.Messages = append(sess.Messages, ChatMessage{Role: "assistant", Content: text, Created: now})
	sess.LastAt = now
	if _, err := saveChatSession(db, sess); err != nil {
		Log("[orchestrate] recordChannelPost: session save failed (%s): %v", sid, err)
	}
	// Per-room agents also get a cortex DIGEST (awareness past compaction). For a
	// dedicated cortex agent the post is already IN the cortex above, so skip the
	// duplicate report card.
	if !toCortex {
		dest := "Posted to " + chFirst(ch.Name, handle, chatID)
		if svc := ServiceDisplayName(ch.Service); svc != "" {
			dest += " (" + svc + ")"
		}
		appendCortexObs(db, ch.AgentID, dest, cortexKindMessage, text)
	}
}

// chFirst returns the first non-blank string.
func chFirst(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// unsentPicture is the picture a send that attaches nothing may be leaving
// behind, by its id and a clause saying what it is: one another agent handed
// this run to pass on, else the newest the agent made in the last few
// minutes. A message announcing a picture went to another chat as its caption
// alone, twice, while the picture sat in the turn that rendered it; and a
// meme one agent made and handed another to post went out the same way, the
// handed picture never asked about. Asked about once per recipient per turn,
// never blocked.
func unsentPicture(sess *ToolSession) (id, what string, ok bool) {
	for _, m := range sess.HandedMedia() {
		if m.Kind != "image" && m.Kind != "video" {
			continue
		}
		from := strings.TrimSpace(m.Sender)
		if from == "" {
			from = "another agent"
		}
		what := "a picture"
		if m.Kind == "video" {
			what = "a clip"
		}
		return m.ID, fmt.Sprintf("%s handed you %s, %s, to pass on", from, m.ID, what), true
	}
	for _, r := range RecentImages(sess) {
		if !r.Origin.AgentMade() || r.ID == "" {
			continue
		}
		if !r.When.IsZero() && time.Since(r.When) <= unsentPictureWindow {
			return r.ID, "you made " + r.ID + " " + pictureAge(r), true
		}
		return "", "", false // newest first: the rest are older
	}
	return "", "", false
}

// unsentPictureWindow is how recent a picture must be to be asked about.
const unsentPictureWindow = 15 * time.Minute

// pictureAge says what a picture is and when it was made, for the ask.
func pictureAge(r RecentImage) string {
	what := strings.TrimSpace(r.Caption)
	if what == "" {
		what = strings.TrimSpace(r.Note)
	}
	when := "just now"
	if m := int(time.Since(r.When).Minutes()); m >= 1 {
		when = fmt.Sprintf("%d minute(s) ago", m)
	}
	if what == "" {
		return when
	}
	return "(" + truncateObs(what, 120) + ") " + when
}
