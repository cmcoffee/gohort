package bridges

// What a channel's own editor asks of the transport (messaging.ChannelSourcer):
// the sources a person receives messages on, the chats on one, and linking a
// channel to a source or one of its chats. The Conversations section's Link
// button links through the same linkChannel, so both say the same thing about
// which channel answers which chat.

import (
	"fmt"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/messaging"
	"github.com/cmcoffee/gohort/core/teamsbots"
)

// Sources is every service owner receives messages on: the services of
// their relay keys, linked services and Teams bots, and any service a chat
// of theirs has come in on.
func (c channelThreadsImpl) Sources(owner string) []messaging.ChannelSource {
	T := c.T
	via := map[string][]string{}
	add := func(svc, how string) {
		if svc = strings.TrimSpace(svc); svc == "" {
			return
		}
		for _, h := range via[svc] {
			if h == how {
				return
			}
		}
		via[svc] = append(via[svc], how)
	}
	for _, k := range T.listBridgeKeys(owner) {
		add(k.Service, "relay "+k.Name)
	}
	for _, l := range T.linksOf(owner) {
		add(l.Service, "linked service")
	}
	for _, b := range teamsbots.List(owner) {
		add(b.Service, "Teams bot "+b.Name)
	}
	for _, cv := range T.convosFor(owner, ownerIsAdmin(owner)) {
		if _, known := via[cv.Service]; !known {
			add(cv.Service, "chats on record")
		}
	}
	out := []messaging.ChannelSource{}
	for svc, how := range via {
		out = append(out, messaging.ChannelSource{ID: svc, Label: ServiceDisplayName(svc), Desc: "Through " + strings.Join(how, ", ")})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

// Chats is owner's chats on one service, newest first, each with the channel
// that answers it: one bound to the chat itself, else one that takes every
// chat on the service.
func (c channelThreadsImpl) Chats(owner, service string) []messaging.ChannelChat {
	T := c.T
	chans := ListChannels(RootDB, owner)
	whole := ""
	for _, ch := range chans {
		if ch.Service == service && ch.Address == "" {
			whole = firstNonEmpty(ch.Name, ch.ID)
		}
	}
	convos := T.convosFor(owner, ownerIsAdmin(owner))
	sort.SliceStable(convos, func(i, j int) bool { return convos[i].LastAt > convos[j].LastAt })
	out := []messaging.ChannelChat{}
	for _, cv := range convos {
		if cv.Service != service {
			continue
		}
		answered, label := whole, firstNonEmpty(cv.DisplayName, cv.Handle, cv.ChatID)
		if ch, ok := chatChannel(chans, cv); ok {
			// One name in both places: the chat goes by its channel's.
			answered = firstNonEmpty(ch.Name, ch.ID)
			label = firstNonEmpty(ch.Name, label)
		}
		desc := ""
		if msgs := T.recentMessages(cv.Owner, cv.ChatID, 1); len(msgs) > 0 {
			desc = truncateText(strings.TrimSpace(msgs[len(msgs)-1].Text), 80)
		}
		out = append(out, messaging.ChannelChat{ID: cv.ChatID, Handle: cv.Handle, Label: label, Desc: desc, AnsweredBy: answered})
	}
	return out
}

// ChatPreview is a chat's last n messages, for a person picking it by its
// number (messaging.ChatPreviewer). Only a chat owner has on record, on that
// service, read as Chats reads it.
func (c channelThreadsImpl) ChatPreview(owner, service, chatID string, n int) []messaging.ChatLine {
	T := c.T
	out := []messaging.ChatLine{}
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return out
	}
	for _, cv := range T.convosFor(owner, ownerIsAdmin(owner)) {
		if cv.ChatID != chatID || cv.Service != service {
			continue
		}
		for _, m := range T.recentMessages(cv.Owner, cv.ChatID, n) {
			from := "Sent"
			if m.Role != "assistant" {
				from = firstNonEmpty(m.DisplayName, m.Handle, cv.DisplayName, cv.Handle, "Them")
			}
			out = append(out, messaging.ChatLine{From: from, Text: truncateText(strings.TrimSpace(m.Text), 160), At: m.Timestamp})
		}
		break
	}
	return out
}

// Link points a channel at a service and chat (messaging.ChannelSourcer).
func (c channelThreadsImpl) Link(owner, channelID, service, chat string) error {
	_, err := c.T.linkChannel(owner, ownerIsAdmin(owner), channelID, service, chat)
	return err
}

// linkChannel points one of user's channels at a service and a chat on it.
// A chat is held by one channel: linking one frees any other there, and chat
// "" (every chat on the service) is refused while another channel already
// takes them all (the router would pick one of the two and the other would
// never hear anything). An Inbound channel, which never answers, shares a
// chat with anything and is never freed by another's link: any number of
// them are woken beside the one that holds it (messaging.ChannelListeners). A chat not on record is a number or
// handle typed in, and is curated as Add conversation does. service ""
// unlinks. A channel that answers inbound and has no wake rules gets the
// default ones, so it does not answer everyone. Whether the channel answers
// is left as it is.
func (T *Bridges) linkChannel(user string, admin bool, channelID, service, chat string) (Channel, error) {
	ch, found := GetChannel(RootDB, user, channelID)
	if !found {
		return ch, fmt.Errorf("channel not found")
	}
	service, chat = strings.TrimSpace(service), strings.TrimSpace(chat)
	if service == "" {
		ch.Service, ch.Address = "", ""
		SaveChannel(RootDB, ch)
		return ch, nil
	}
	addr := ""
	if chat != "" {
		cv, found := T.convoFor(chat, user, admin)
		if found && cv.Service != "" && cv.Service != service {
			return ch, fmt.Errorf("that chat is on %s, not %s", ServiceDisplayName(cv.Service), ServiceDisplayName(service))
		}
		if !found {
			// Typed in: a new entry is the caller's. One already on record
			// must be theirs too, as everywhere a chat id is named.
			if existing, ok := T.getConvo(user, chat); ok {
				cv = existing
			} else {
				cv = Convo{Owner: user}
			}
			cv.ChatID, cv.Service, cv.Handle = chat, service, chat
		}
		if !cv.Added {
			cv.Added = true
			T.saveConvo(cv)
		}
		// A group binds to its stable chat id (no single member owns the
		// room); a 1:1 binds to the contact's handle so it routes even if
		// the chat id varies.
		addr = firstNonEmpty(cv.Handle, cv.ChatID)
		if isGroupChat(cv.ChatID) {
			addr = cv.ChatID
		}
		chat = cv.ChatID
	}
	for _, other := range ListChannels(RootDB, user) {
		if other.ID == ch.ID || other.Service != service || ch.Shares() || other.Shares() {
			continue
		}
		if addr == "" {
			if other.Address == "" {
				return ch, fmt.Errorf("the channel %q already answers every chat on %s: pick one chat for this one, make one of the two Inbound (it then acts without answering), or change %q first", firstNonEmpty(other.Name, other.ID), ServiceDisplayName(service), firstNonEmpty(other.Name, other.ID))
			}
			continue
		}
		if other.Address != "" && (other.Address == addr || other.Address == chat) {
			other.Service, other.Address = "", ""
			SaveChannel(RootDB, other)
		}
	}
	ch.Service, ch.Address = service, addr
	if strings.TrimSpace(ch.Gatekeeper) == "" && ChannelDirection(ch) != DirectionOutbound {
		ch.Gatekeeper = AuthGetChannelDefaultWakeRules(AuthDB())
	}
	SaveChannel(RootDB, ch)
	Log("[bridges] linked channel %q (agent=%s) to %s %q", ch.Name, ch.AgentID, service, addr)
	return ch, nil
}
