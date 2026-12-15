// ChannelThreads: the agent-aware seam to the messaging transport (Bridges),
// registered BY the transport so orchestrate's channel-scoped chat tools can
// read conversations and send on an agent's channels WITHOUT orchestrate
// importing the transport (Bridges already imports orchestrate — this inverts
// the dependency, same shape as RegisterStandingRunner / RegisterChannelAgentRunner).
//
// Scope is the CALLER's job: a tool resolves the agent's channels via
// ListChannelsForAgent and filters Threads() to them (a whole-service binding,
// Address=="", widens the scope to every thread on that service; a per-contact
// binding narrows it to one). This seam just exposes the transport's stored
// threads + outbound for an owner; it has no notion of which agent is asking.
package messaging

import "sync"

// ChannelThreadInfo is one conversation visible through the transport, for
// listing. Owner-scoped at the seam (the transport decides what the user owns).
type ChannelThreadInfo struct {
	ChatID      string `json:"chat_id"`
	Service     string `json:"service"`
	Handle      string `json:"handle,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	LastAt      string `json:"last_at,omitempty"`
}

// ChannelLine is one message in a thread. Role is "user" (the other party) or
// "assistant" (the agent); Sender is the per-message author name when known.
type ChannelLine struct {
	Role      string `json:"role"`
	Sender    string `json:"sender,omitempty"`
	Text      string `json:"text"`
	Timestamp string `json:"timestamp,omitempty"`
}

// ChannelMember is one participant in a conversation: a learned display name +
// their handle (phone/email). This is the roster a group-bound agent needs to
// reach a specific participant by number — group messages are attributed by
// name, but the handle lives here.
type ChannelMember struct {
	Name   string `json:"name,omitempty"`
	Handle string `json:"handle,omitempty"`
}

// ChannelThreads is implemented by the messaging transport (Bridges) and
// consumed by orchestrate's channel-scoped chat tools.
type ChannelThreads interface {
	// Threads returns the owner's recent conversations across the transport.
	// The caller filters these to the asking agent's channels.
	Threads(owner string) []ChannelThreadInfo
	// Messages returns recent messages from one conversation (oldest first).
	Messages(owner, chatID string, limit int) []ChannelLine
	// Members returns the participant roster (name + handle) for one
	// conversation, learned from messages. Lets a group-bound agent resolve a
	// participant's number. Empty / single-entry for a 1:1 (the contact is the
	// thread itself).
	Members(owner, chatID string) []ChannelMember
	// Deliver enqueues an outbound message to a conversation (by chatID) or a
	// handle, on a service. images are base64 attachments (nil for text-only).
	// agentName is the display name of the agent that composed the message, used
	// for the optional outbound name tag (empty = untagged / unknown sender).
	Deliver(owner, service, chatID, handle, text, agentName string, images []string) error
}

// ChannelMediaDeliverer is the OPTIONAL video capability a transport may add
// beside ChannelThreads, checked by type assertion so implementing the base
// seam stays sufficient.
//
// Deliver carries images and nothing else, which was invisible until a
// background job finished a video download: the reply went out, the file did
// not, and the only trace was one log line saying this path delivers text and
// images only. The outbound record has carried a Videos field the whole time;
// the seam in front of it did not, so nothing could reach it from here.
//
// Separate from Deliver rather than a wider signature, because nine callers
// send text or images and none of them should have to name a video to keep
// compiling.
type ChannelMediaDeliverer interface {
	// DeliverMedia is Deliver with videos alongside images. Both are base64.
	DeliverMedia(owner, service, chatID, handle, text, agentName string, images, videos []string) error
}

// ChannelVoiceDeliverer is the OPTIONAL capability to send a message with its
// own words spoken, as a voice note, the way a reply to a voice note goes out.
// A message sent later (a background result for someone who asked by voice)
// otherwise had only text to arrive as. Checked by type assertion like
// ChannelMediaDeliverer.
type ChannelVoiceDeliverer interface {
	// DeliverVoice is DeliverMedia with the text's voice note (base64 audio)
	// alongside. Where the transport delivers audio the note can stand in for
	// the text, as it does for a live reply.
	DeliverVoice(owner, service, chatID, handle, text, agentName string, images, videos []string, voice string) error
}

// ChannelSearcher is the OPTIONAL search capability a transport may add beside
// ChannelThreads (checked by type assertion, so implementing the base seam
// stays sufficient). It answers "what was said about X in this conversation"
// over the FULL stored history — read_chat's tail cannot, and pushing whole
// feeds into an agent's context so it could would trade the entire context
// budget for what is properly a lookup.
type ChannelSearcher interface {
	// SearchMessages returns messages in one conversation whose text contains
	// query (case-insensitive), NEWEST FIRST, capped at limit. The caller
	// enforces channel scope, exactly as it does for Messages.
	SearchMessages(owner, chatID, query string, limit int) []ChannelLine
}

// ChannelSourcer is the OPTIONAL capability a transport adds so a channel's
// own editor can say where its messages come from: the sources a person can
// receive on, the chats on one, and linking a channel to a source or one of
// its chats. Checked by type assertion like ChannelSearcher. Before it, a
// channel was made empty on the agent and finished on the transport's own
// page, the only place that could pick a chat.
type ChannelSourcer interface {
	// Sources lists the services owner can receive messages on, one each.
	Sources(owner string) []ChannelSource
	// Chats lists owner's chats on one service, each with the channel that
	// answers it, if any.
	Chats(owner, service string) []ChannelChat
	// Link points the channel at a service and chat, freeing any other
	// channel bound to that chat. chat "" takes every chat on the service;
	// a chat that is not on record is taken as a number or handle typed in.
	// service "" unlinks the channel. It does not change whether the
	// channel answers: that is the channel's own setting.
	Link(owner, channelID, service, chat string) error
}

// ChatPreviewer is the optional part of a ChannelSourcer that shows a chat's
// last few messages: a person picking a chat by its number can tell whose it
// is.
type ChatPreviewer interface {
	// ChatPreview is owner's chat's last n messages on service, oldest first;
	// none for a chat owner does not have.
	ChatPreview(owner, service, chatID string, n int) []ChatLine
}

// ChatLine is one message in a chat preview.
type ChatLine struct {
	From string `json:"from"` // who sent it: their name or handle, or "Sent" for one sent from here
	Text string `json:"text"`
	At   string `json:"at,omitempty"`
}

// ChannelSource is one service a person receives messages on.
type ChannelSource struct {
	ID    string `json:"id"`    // the service, as channels store it
	Label string `json:"label"` // the service as people say it
	Desc  string `json:"desc,omitempty"`
}

// ChannelChat is one chat on a source.
type ChannelChat struct {
	ID     string `json:"id"`               // the chat id
	Handle string `json:"handle,omitempty"` // the other party's, for a 1:1
	Label  string `json:"label"`
	Desc   string `json:"desc,omitempty"`
	// AnsweredBy names the channel that answers it, "" when none does.
	AnsweredBy string `json:"answered_by,omitempty"`
}

var (
	channelThreads   ChannelThreads
	channelThreadsMu sync.RWMutex
)

// RegisterChannelThreads installs the transport seam. Call once at startup from
// the transport (Bridges).
func RegisterChannelThreads(c ChannelThreads) {
	channelThreadsMu.Lock()
	channelThreads = c
	channelThreadsMu.Unlock()
}

// ActiveChannelThreads returns the registered transport seam, or (nil, false)
// when no transport has registered yet.
func ActiveChannelThreads() (ChannelThreads, bool) {
	channelThreadsMu.RLock()
	defer channelThreadsMu.RUnlock()
	return channelThreads, channelThreads != nil
}
