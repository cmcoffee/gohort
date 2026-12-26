package messaging

import (
	"context"
	"fmt"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"

	"github.com/cmcoffee/gohort/core/textutil"
	"github.com/cmcoffee/snugforge/nfo"
)

// Channel binds a messaging surface — a Service transport (imessage /
// telegram / slack) plus an address scope within it — to an orchestrate
// Agent. A message arriving on the channel runs the bound agent's loop;
// the reply goes back out the same surface. Phantom is the transport (it
// POSTs inbound and drains the outbox per Service); the binding here says
// WHICH agent handles a given channel. See docs/design/channels-and-agents.md.
//
// The binding is authoritative on the Channel (AgentID), so routing an
// inbound is a single lookup and "one channel, one agent" is an
// invariant rather than a convention. An agent's "attached channels" is
// the inverse view (ListChannelsForAgent), which is what the agent
// editor surfaces.
//
// Phase 1 (this) is data model + attach only — nothing routes inbound to
// the bound agent yet. Phase 2 wires ChannelForInbound into the inbound
// path. See [[project_channels_to_agents]].
type Channel struct {
	ID          string `json:"id"`
	Owner       string `json:"owner"`                 // gohort user who owns this channel
	Name        string `json:"name,omitempty"`        // friendly label
	Description string `json:"description,omitempty"` // what this interface is for
	// A Channel is the INTERFACE — the pipe to/from the bound agent's LLM. On
	// its own it's inert config (name/description/direction/auto-reply/
	// gatekeeper); it does nothing until a SOURCE is hooked in. Service +
	// Address are that hook: the transport the messages flow over. Empty
	// Service = no source hooked yet (inert) — nothing routes until one is.
	Service string `json:"service,omitempty"` // transport id: imessage / telegram / slack ("" = inert, no source)
	// Address scopes the binding within the service: "" means the WHOLE
	// service (every contact/room routes to AgentID); a specific value
	// (a handle / room id) binds just that conversation, overriding the
	// whole-service default.
	Address   string `json:"address,omitempty"`
	AgentID   string `json:"agent_id"`             // the orchestrate agent bound to this channel
	AutoReply bool   `json:"auto_reply,omitempty"` // channel-layer policy: answer inbound automatically (vs record-only)
	// Direction sets which way messages flow on this channel:
	//   "inbound"       — receives input; the agent processes it but does NOT
	//                     reply back out on this surface (a response, if any,
	//                     goes elsewhere — RespondsOn, a later slice).
	//   "bidirectional" — receives input and replies on the same surface. The
	//                     default; "" is treated as this.
	//   "outbound"      — the agent only SENDS here; inbound is not processed.
	Direction string `json:"direction,omitempty"`
	// AuthorizedSenders is an allow-list of agent IDs — OTHER than the bound
	// AgentID — permitted to deliver to this channel WITHOUT the proactive-send
	// approval queue. It's how a parent grants a sub-agent (a different AgentID)
	// the right to post to the parent's group channel: the sub-agent's send is
	// treated as pre-authorized for this conversation instead of queuing. Empty =
	// only the bound agent (and in-thread replies) deliver without approval.
	AuthorizedSenders []string `json:"authorized_senders,omitempty"`
	// Gatekeeper is this channel's own wake rule, layered on top of the
	// deployment-wide overall gatekeeper. A cheap pre-agent filter: the
	// transport evaluates it before spinning up the bound agent, and skips
	// the run on a no. Empty = no per-channel rule (the overall still applies).
	Gatekeeper string `json:"gatekeeper,omitempty"`
	// Senders is who on this channel the agent answers: "" or "anyone" (every
	// sender), "listed" (the owner and the handles in AllowedHandles), or
	// "owner" (the owner only). Anyone else's message is recorded, not
	// answered, like one the gatekeeper declines. Decided on the transport's
	// handle, never the display name; an unknown value answers the owner only.
	Senders        string   `json:"senders,omitempty"`
	AllowedHandles []string `json:"allowed_handles,omitempty"`
	// AgentBound marks a channel the bound AGENT created via its own
	// request_thread_binding (owner-approved), as opposed to an
	// owner-configured channel. Only AgentBound channels may be toggled
	// (set_thread_wake) or torn down (release_thread_binding) by the agent
	// itself — it can never touch its foundational channels or another agent's.
	AgentBound bool   `json:"agent_bound,omitempty"`
	// TagOverride / TagDisabled are the per-channel layer of the outbound name
	// tag (the "[Assistant] ..." prefix an agent adds to distinguish its messages
	// from the owner's own). TagOverride, when set, replaces the agent/global
	// name for THIS channel only (most specific wins). TagDisabled turns the tag
	// off on this channel even when the bound agent opted in — e.g. a private
	// thread where the name prefix reads as noise. Both are inert unless the
	// bound agent enabled tagging (AgentRecord.TagName).
	TagOverride string `json:"tag_override,omitempty"`
	TagDisabled bool   `json:"tag_disabled,omitempty"`
	Created     string `json:"created,omitempty"`
}

// Channel flow directions (Channel.Direction).
// Senders values (Channel.Senders).
const (
	SendersAnyone = "anyone"
	SendersListed = "listed"
	SendersOwner  = "owner"
)

// Answers reports whether the agent on this channel answers a sender: the
// owner always, anyone else as Senders says.
func (c Channel) Answers(fromOwner bool, handle string) bool {
	if fromOwner {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(c.Senders)) {
	case "", SendersAnyone:
		return true
	case SendersListed:
		for _, h := range c.AllowedHandles {
			if sameHandle(h, handle) {
				return true
			}
		}
	}
	return false
}

// sameHandle compares two transport handles as written by people: case and
// phone punctuation aside, and a number with its country code against the
// same number without it.
func sameHandle(a, b string) bool {
	norm := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		return strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", "\t", "").Replace(s)
	}
	a, b = norm(a), norm(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	digits := func(s string) (string, bool) {
		s = strings.TrimPrefix(s, "+")
		for _, r := range s {
			if r < '0' || r > '9' {
				return "", false
			}
		}
		return s, len(s) >= 7
	}
	da, okA := digits(a)
	db, okB := digits(b)
	if !okA || !okB {
		return false
	}
	if len(da) > len(db) {
		da, db = db, da
	}
	// The shorter is the longer without its country code (at most three
	// digits), never any shorter tail.
	return len(db)-len(da) <= 3 && len(da) >= 10 && strings.HasSuffix(db, da)
}

const (
	DirectionInbound       = "inbound"       // input only; agent processes, no reply on this surface
	DirectionBidirectional = "bidirectional" // input + reply on the same surface (default)
	DirectionOutbound      = "outbound"      // output only; agent sends here, inbound not processed
)

// DefaultDMGatekeeperRule is the default per-channel wake ruleset seeded onto a
// new 1:1 DM channel — both an agent-initiated thread binding and an inbound DM
// connection the owner attaches. Two rules ship right out of the gate, each on
// its own line so the gatekeeper's rule enumerator numbers them as separate
// OR-triggers: (1) the agent is addressed by name, and (2) the message is a
// reply/continuation of something directed at the agent. The negative guardrail
// is folded into rule 2's line so it is not itself numbered as a wake trigger.
// (In a 1:1 every inbound is "directed at the agent", so rule 2 naturally admits
// ordinary 1:1 traffic; in a group it correctly narrows to messages aimed at the
// agent.)
const DefaultDMGatekeeperRule = "WAKE when the incoming message mentions or addresses the agent by name, including common nicknames or misspellings of that name.\n" +
	"WAKE when the incoming message is a fragment, direct reply, or continuation of a message that was directed at the agent specifically: it answers or clearly follows up on something the agent said or was asked in this thread. Otherwise (unrelated topics, or an exchange between other people the agent isn't part of), stay silent (recorded only)."

// BridgeService describes a known transport. Adding a new bridge is, on the
// gohort side, ONE entry here: the routing id is the lowercase map key (stays
// lowercase everywhere internally); DisplayName is the brand label shown to the
// user; RendersMarkdown reports whether the surface renders markdown — when
// false the outbound chokepoint flattens **bold** / # / `code` to plain text so
// they don't leak as literal punctuation. The connector (the external daemon
// that speaks /api/hook + /api/poll) is the only other piece.
type BridgeService struct {
	DisplayName     string
	RendersMarkdown bool
}

// bridgeServices is the registry of known transports. Unknown ids fall back to
// the raw id for display and plain-text (RendersMarkdown=false) for delivery.
var bridgeServices = map[string]BridgeService{
	"imessage": {"iMessage", false},
	"sms":      {"SMS", false},
	// Telegram renders markdown, but only when the connector sends parse_mode
	// MarkdownV2 with proper escaping. Default false = gohort delivers plain
	// text (always safe); flip to true once a connector implements MarkdownV2.
	"telegram": {"Telegram", false},
	"slack":    {"Slack", true},
	// Teams renders markdown when an activity says textFormat "markdown", but the
	// other Teams transport (the rest_messaging graph preset) posts contentType
	// "html", where the same text shows literal asterisks. One service id, two
	// wire formats, so the conservative answer wins: gohort sends plain text and
	// the bot_framework connector stamps textFormat "plain" to match. Flip to
	// true only once BOTH transports render it.
	"teams":    {"Microsoft Teams", false},
	"whatsapp": {"WhatsApp", false},
	"signal":   {"Signal", false},
	"discord":  {"Discord", true},
	"email":    {"Email", false},
}

// addedServices holds the services a connector declared at run time (a
// bridge described as data names itself and says whether it renders
// markdown), guarded because they arrive while messages are flowing.
var (
	addedServicesMu sync.RWMutex
	addedServices   = map[string]BridgeService{}
)

// RegisterBridgeService adds a transport a connector declared. A built-in id
// keeps its own entry: a spec can name a new service, not restyle a known one.
func RegisterBridgeService(id string, svc BridgeService) {
	id = strings.ToLower(strings.TrimSpace(id))
	if id == "" || strings.TrimSpace(svc.DisplayName) == "" {
		return
	}
	if _, builtin := bridgeServices[id]; builtin {
		return
	}
	addedServicesMu.Lock()
	addedServices[id] = svc
	addedServicesMu.Unlock()
}

// WebhookSecretFn stores a webhook connector's signing secret or shared token
// (kept encrypted by the bridges app, out of the connector's spec).
type WebhookSecretFn func(connector, secret string) error

var webhookSecretSetter WebhookSecretFn

// RegisterWebhookSecretSetter installs the bridges-side secret store.
func RegisterWebhookSecretSetter(fn WebhookSecretFn) { webhookSecretSetter = fn }

// SetWebhookSecret stores a webhook connector's secret, so a template can set
// it the way it sets a credential's.
func SetWebhookSecret(connector, secret string) error {
	if webhookSecretSetter == nil {
		return fmt.Errorf("the bridges app is not loaded, so there is nowhere to keep a webhook secret")
	}
	return webhookSecretSetter(connector, secret)
}

// warnedUnknownServices dedupes the unknown-transport warning so a misspelled or
// not-yet-registered service id is surfaced once, not on every message.
var warnedUnknownServices sync.Map

// lookupBridgeService resolves a transport id to its registry entry. On an
// unknown (non-empty) id it warns ONCE — so a typo or an omission from
// bridgeServices is visible in the log instead of silently degrading to raw-id
// display and plain-text delivery.
func lookupBridgeService(service string) (BridgeService, bool) {
	id := strings.ToLower(strings.TrimSpace(service))
	if svc, ok := bridgeServices[id]; ok {
		return svc, true
	}
	addedServicesMu.RLock()
	svc, ok := addedServices[id]
	addedServicesMu.RUnlock()
	if ok {
		return svc, true
	}
	if id != "" {
		if _, seen := warnedUnknownServices.LoadOrStore(id, true); !seen {
			nfo.Warn("[channel] unknown transport service %q: falling back to raw-id display + plain-text delivery; add it to bridgeServices if it should render markdown", id)
		}
	}
	return BridgeService{}, false
}

// ServiceDisplayName returns the brand-correct display label for a transport id
// (e.g. "imessage" → "iMessage"), falling back to the id unchanged for unknown
// services. Use anywhere a service is shown to a user.
func ServiceDisplayName(service string) string {
	if svc, ok := lookupBridgeService(service); ok {
		return svc.DisplayName
	}
	return strings.TrimSpace(service)
}

// ServiceRendersMarkdown reports whether a transport renders markdown formatting,
// so the outbound chokepoint keeps it instead of flattening to plain text.
// Conservative: unknown services get plain text (and a one-time warning).
func ServiceRendersMarkdown(service string) bool {
	svc, _ := lookupBridgeService(service)
	return svc.RendersMarkdown
}

// LooksLikeHandle reports whether a string is phone/email-shaped: an email
// (contains "@") or a phone-like token (only + - ( ) space and digits, with at
// least 5 digits). Used so a whole-service channel can address a brand-new
// recipient not yet in any thread. This is the CANONICAL handle test shared by
// the transport (bridges) and the agent tools (orchestrate) — keeping one
// definition here so both sides agree on what counts as a handle (two divergent
// copies previously disagreed, e.g. on "3 apples").
func LooksLikeHandle(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	if strings.Contains(s, "@") {
		return true // email
	}
	digits := 0
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r == '+' || r == '-' || r == '(' || r == ')' || r == ' ':
		default:
			return false
		}
	}
	return digits >= 5
}

// ChannelDirection returns a channel's flow direction, defaulting to
// bidirectional when unset so existing bindings behave as before.
func ChannelDirection(ch Channel) string {
	if ch.Direction == "" {
		return DirectionBidirectional
	}
	return ch.Direction
}

const channelsTable = "channels"

func channelKey(owner, id string) string { return owner + ":" + id }

// NewChannelID returns a random, unguessable channel id.
func NewChannelID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ChannelAgentFor, when set, is the agent a channel may be bound to for the
// one asked for: the app that owns agents registers it, and answers a
// sub-agent with its top-level parent (a sub-agent has no front door of its
// own). Applied by SaveChannel, the one path every binding is written by.
var ChannelAgentFor func(owner, agentID string) string

// SaveChannel upserts a channel binding (requires Owner + ID).
func SaveChannel(db Store, ch Channel) {
	if db == nil || ch.Owner == "" || ch.ID == "" {
		return
	}
	if f := ChannelAgentFor; f != nil && ch.AgentID != "" {
		if to := f(ch.Owner, ch.AgentID); to != "" {
			ch.AgentID = to
		}
	}
	db.Set(channelsTable, channelKey(ch.Owner, ch.ID), ch)
}

// GetChannel fetches one channel, owner-scoped.
func GetChannel(db Store, owner, id string) (Channel, bool) {
	if db == nil || owner == "" || id == "" {
		return Channel{}, false
	}
	var ch Channel
	if !db.Get(channelsTable, channelKey(owner, id), &ch) {
		return Channel{}, false
	}
	return ch, true
}

// ListChannels returns all of the owner's channels.
func ListChannels(db Store, owner string) []Channel {
	if db == nil || owner == "" {
		return nil
	}
	prefix := owner + ":"
	var out []Channel
	for _, k := range db.Keys(channelsTable) {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		var ch Channel
		if db.Get(channelsTable, k, &ch) {
			out = append(out, ch)
		}
	}
	return out
}

// ListChannelsForAgent returns the owner's channels bound to a given agent —
// the inverse view that backs the agent editor's "attached channels".
func ListChannelsForAgent(db Store, owner, agentID string) []Channel {
	var out []Channel
	for _, ch := range ListChannels(db, owner) {
		if ch.AgentID == agentID {
			out = append(out, ch)
		}
	}
	return out
}

// ChannelAllowsSender reports whether agentID is authorized to deliver to the
// owner's channel identified by chatID or handle WITHOUT the proactive-send
// approval queue — either it's the bound agent, or it's in the channel's
// AuthorizedSenders grant. Matches an exact Address binding (per-conversation) or
// a whole-service channel (Address==""). Used by the send path to let a granted
// sub-agent post to a parent's channel.
func ChannelAllowsSender(db Store, owner, chatID, handle, agentID string) bool {
	if agentID == "" {
		return false
	}
	for _, ch := range ListChannels(db, owner) {
		if ch.Address != "" && ch.Address != chatID && ch.Address != handle {
			continue // a per-conversation channel that isn't this conversation
		}
		if ch.AgentID == agentID {
			return true
		}
		for _, s := range ch.AuthorizedSenders {
			if s == agentID {
				return true
			}
		}
	}
	return false
}

// DeleteChannel removes a channel binding.
func DeleteChannel(db Store, owner, id string) {
	if db == nil {
		return
	}
	db.Unset(channelsTable, channelKey(owner, id))
}

// ChannelSessionKey returns the orchestrate session id a channel's inbound runs
// under. A per-contact channel (Address set) keys by the channel itself, so the
// agent keeps one stable thread for that contact AND the rail can show the
// binding as a row before any message has arrived. A whole-service channel
// (Address == "") has no single thread, so it falls back to per-chat keying via
// the supplied chatID. Inbound routing and the session rail must agree on this,
// so they both call here.
func ChannelSessionKey(ch Channel, chatID string) string {
	if ch.Address != "" {
		return "chan:" + ch.Address
	}
	return "chan:" + chatID
}

// ChannelForInbound resolves which channel — and therefore which agent —
// handles an inbound message on a service for an owner. An exact Address
// binding wins over a whole-service binding (Address==""), so a per-contact
// channel overrides the service-wide default. Returns false when nothing is
// bound. Phase 2 routing uses this; Phase 1 just stores the bindings.
// addresses are the inbound's candidate identifiers (sender handle, chat id,
// and any conversation aliases). A channel bound to ANY non-empty one matches —
// owner self-chats have an empty handle and group rooms vary by sender, but the
// chat id is stable, so matching on the set is what makes routing robust.
//
// It is the channel that holds the conversation. Several channels can share
// one: at most one that is not Inbound, and any number that are (woken beside
// it: ChannelListeners). So within a scope the one that is not Inbound is
// preferred; a conversation whose own channels are all Inbound still has one
// of them returned, and the whole-service channel does not answer there.
func ChannelForInbound(db Store, owner, service string, addresses ...string) (Channel, bool) {
	service = strings.TrimSpace(service)
	want := inboundAddresses(addresses)
	var exact, wholeService *Channel
	for _, ch := range ListChannels(db, owner) {
		if ch.Service != service {
			continue
		}
		c := ch
		switch {
		case ch.Address != "" && want[ch.Address]:
			if !ch.Shares() {
				return ch, true // exact-address binding wins
			}
			if exact == nil {
				exact = &c
			}
		case ch.Address == "":
			if wholeService == nil || wholeService.Shares() {
				wholeService = &c
			}
		}
	}
	if exact != nil {
		return *exact, true
	}
	if wholeService != nil {
		return *wholeService, true
	}
	return Channel{}, false
}

// ConversationIdentities, when set, is every id one conversation is known by:
// its chat id in each form, its handle, the aliases linked to it. The
// transport registers it and routes an inbound by the same set.
var ConversationIdentities func(owner, service, chatID, handle string) []string

// ConversationAddresses is what a SEND matches a channel's Address against:
// the conversation's identities when the transport registered them, and the
// two ids given either way. Matched on the raw ids alone, a send missed a
// channel bound under the chat's other id form or an alias, and went out
// without it: its service guessed, its tag switch unread, its post recorded
// on another channel or none.
func ConversationAddresses(owner, service, chatID, handle string) map[string]bool {
	ids := []string{chatID, handle}
	if f := ConversationIdentities; f != nil {
		ids = append(ids, f(owner, service, chatID, handle)...)
	}
	return inboundAddresses(ids)
}

// inboundAddresses is the set of an inbound's non-empty candidate ids.
func inboundAddresses(addresses []string) map[string]bool {
	want := map[string]bool{}
	for _, a := range addresses {
		if a = strings.TrimSpace(a); a != "" {
			want[a] = true
		}
	}
	return want
}

// Shares reports whether a channel shares its conversation with others: an
// Inbound one, which never answers there. Any other holds it alone, whether
// it answers yet or not, so that switching one on never finds a second.
func (c Channel) Shares() bool {
	return ChannelDirection(c) == DirectionInbound
}

// Listens reports whether a channel is woken by an inbound and never replies
// on its surface: Inbound, waking.
func (c Channel) Listens() bool {
	return c.AutoReply && ChannelDirection(c) == DirectionInbound
}

// ChannelListeners are the listening channels an inbound wakes besides the
// one ChannelForInbound chose (skip, its ID; "" when none was): each Inbound
// channel bound to the conversation, and each bound to the whole service,
// which hears every conversation on it, its own channels or not.
func ChannelListeners(db Store, owner, service, skip string, addresses ...string) []Channel {
	service = strings.TrimSpace(service)
	want := inboundAddresses(addresses)
	var out []Channel
	for _, ch := range ListChannels(db, owner) {
		if ch.Service != service || ch.ID == skip || !ch.Listens() {
			continue
		}
		if ch.Address == "" || want[ch.Address] {
			out = append(out, ch)
		}
	}
	return out
}

// ChatClash is the channel that already holds the conversation ch would: another
// of the owner's channels bound to the same service and conversation (or both
// to the whole service), neither of them Inbound. Only one may hold it, or two
// agents answer the same message; any number may share it (Shares).
func ChatClash(db Store, ch Channel) (Channel, bool) {
	if ch.Shares() || strings.TrimSpace(ch.Service) == "" {
		return Channel{}, false
	}
	for _, other := range ListChannels(db, ch.Owner) {
		if other.ID != ch.ID && other.Service == ch.Service && other.Address == ch.Address && !other.Shares() {
			return other, true
		}
	}
	return Channel{}, false
}

// --- Phase 2: routing inbound to the bound agent -----------------------------

// ChannelInbound is one inbound message routed to a channel's bound agent.
type ChannelInbound struct {
	Owner     string // the channel owner — whose agent runs and under whose store
	AgentID   string // the bound agent (channel.AgentID)
	SessionID string // per-contact session id, stable per conversation, so each contact accumulates its own thread under the agent
	// ChatID + Handle identify the inbound conversation itself, so the agent's
	// messaging tools can recognize a reply BACK to it as in-thread (no approval
	// gate) versus a proactive reach-out to someone else (gated). ChatID is the
	// transport chat id; Handle the sender's handle (empty for the owner / some
	// groups). Either may be empty; the recipient key derives from whichever is set.
	ChatID           string
	Handle           string
	// FromOwner is the TRANSPORT's verdict that the channel owner sent this,
	// set only by the bridge that received it, which knows its service: an
	// iMessage the owner sent from their own device arrives with no handle,
	// while on any other service an empty handle is only a sender it could
	// not name (an app, a bot, a webhook). Everything downstream asks this
	// rather than reading ownership off the handle.
	FromOwner bool
	// OutsideScope is the store the transport proposes for this sender when
	// they are not the owner and the agent serves people outside gohort
	// (agenthost.OutsideScope): a Teams DM's person, a group's conversation.
	// Set by the transport, never by a connector's payload.
	OutsideScope string
	SenderName       string   // the inbound message's author display name (falls back to handle) — the per-message sender in the transcript
	ConversationName string   // the conversation/room display name (the title editable on the transport side) — names the session
	Roster           []string // known participant display names for a GROUP conversation, so the agent is handed who-is-here up front instead of having to call list_members. Empty for 1:1 chats or unknown rosters.
	Text             string   // the inbound message text
	// Defanged is what cleaned() changed in Text before the agent side reads
	// it (textutil.Defang): invisible characters, text hidden in tag
	// characters, role tokens. Zero for an ordinary message. Set here, never
	// by a transport.
	Defanged textutil.DefangReport `json:"-"`
	Images           []string // base64 inbound attachments (a contact's photo) — delivered to the agent as multimodal content it can see this turn
	Videos           []string // base64 inbound video clips (e.g. an mp4 in a text) — the runner samples frames into the multimodal stream so the vision model can analyze them (it can't ingest raw mp4)
	Audios           []string // base64 inbound audio (a voice memo / m4a) — the runner transcribes it so the agent gets the spoken words (it can't ingest raw audio)
	// MergedCount is how many separate inbound messages this one carries, after
	// the coalescer folded rapid follow-ups together (see channel_coalesce.go).
	// 0 or 1 means a single message; higher means Text is several bubbles the
	// person sent in quick succession, joined in order.
	//
	// It exists because merging is LOSSY in the one way that matters: two asks
	// become one user turn, and nothing in the text says they were two. A model
	// answers the salient one and drops the rest, which is why the same code
	// path sometimes produced a complete answer and sometimes half of one. The
	// count travels so the runner can say so — out of band, never in the
	// message itself, which is the stored transcript of what the person wrote.
	MergedCount int
	// StatusCallback, when set, receives mid-turn status pings (the agent's
	// send_status / progress notes) so the transport can deliver them ahead
	// of the final reply. nil = no status (graceful).
	StatusCallback func(string)
}

// cleaned is the inbound as the agent side may use it. The names come from
// the transport and were chosen by whoever sent the message or named the
// room, and they are written into the framework's own notes about the
// message ("This message is from X, who is NOT the owner"): each is put on
// one line without brackets, quotes or meta tags, and clipped, so one cannot
// close a note and open a forged one. The text keeps every word, but a
// framework marker inside it reads as quoted (textutil.DefuseMarkers): it
// arrives in the same message as the framework's notes, and the agent side
// matches a few of those markers in code. The transport's own transcript is
// its own and is not changed.
func (in ChannelInbound) cleaned() ChannelInbound {
	in.SenderName = textutil.OneLineName(in.SenderName, 60)
	in.ConversationName = textutil.OneLineName(in.ConversationName, 80)
	if len(in.Roster) > 0 {
		roster := make([]string, 0, len(in.Roster))
		for _, n := range in.Roster {
			if n = textutil.OneLineName(n, 60); n != "" {
				roster = append(roster, n)
			}
		}
		in.Roster = roster
	}
	// Defanged first, so a marker spelled with invisible characters in it is
	// a marker DefuseMarkers can see. Owner or not: a role token or a
	// sentence in invisible characters is never something a person meant to
	// send, and nothing a person sees changes.
	in.Text, in.Defanged = textutil.Defang(in.Text)
	in.Text = textutil.DefuseMarkers(in.Text)
	return in
}

// ChannelReply is the bound agent's response for the transport to deliver
// back out the channel.
type ChannelReply struct {
	Text string
	// More is further messages to send after Text, each its own message, in
	// order. Set only when the agent deliberately sent several (the person
	// asked for them as separate messages); a transport that cannot send more
	// than one joins them onto Text.
	More   []string
	Images []string // base64 image attachments the agent produced this turn
	Videos []string // base64 video attachments (kept separate so the transport delivers them as video, not mislabeled images)
	Audios []string // base64 audio: the reply spoken, when it answers a voice note and speech is configured
	// AgentName is the display name of the bound agent that produced this reply,
	// so the transport can prefix an outbound name tag (opt-in) letting the
	// recipient tell an agent's message apart from the owner's own texts. Empty
	// when unresolved; the transport then leaves the message untagged.
	AgentName string
	// Silenced reports that the agent DELIBERATELY said nothing (stay_silent),
	// as opposed to producing nothing by accident. The transport must deliver
	// no message at all in that case: telling a channel bot "don't reply to
	// this" and getting "I wasn't able to put together a response" back is the
	// framework overriding an instruction the user gave and the model obeyed.
	Silenced bool
}

// ChannelAgentRunnerFunc runs a channel's bound agent on one inbound message
// and returns its reply. Registered by orchestrate (it owns the agent loop);
// the transport (phantom) calls it via RunChannelAgent when an inbound
// matches a bound Channel. Mirrors the standing-runner seam.
type ChannelAgentRunnerFunc func(ctx context.Context, in ChannelInbound) (ChannelReply, error)

var (
	channelAgentRunner   ChannelAgentRunnerFunc
	channelAgentRunnerMu sync.RWMutex
)

// RegisterChannelAgentRunner installs the agent-execution closure. Call once
// at startup from the agent-aware package (orchestrate).
func RegisterChannelAgentRunner(fn ChannelAgentRunnerFunc) {
	channelAgentRunnerMu.Lock()
	channelAgentRunner = fn
	channelAgentRunnerMu.Unlock()
}

// ChannelAgentRunnerReady reports whether an agent runner is registered, so
// the transport can fall back to its own engine when orchestrate isn't loaded.
func ChannelAgentRunnerReady() bool {
	channelAgentRunnerMu.RLock()
	defer channelAgentRunnerMu.RUnlock()
	return channelAgentRunner != nil
}

// RunChannelAgent runs the bound agent on an inbound message. Errors when no
// runner is registered.
func RunChannelAgent(ctx context.Context, in ChannelInbound) (ChannelReply, error) {
	channelAgentRunnerMu.RLock()
	fn := channelAgentRunner
	channelAgentRunnerMu.RUnlock()
	if fn == nil {
		return ChannelReply{}, errors.New("no channel agent runner registered")
	}
	return fn(ctx, in.cleaned())
}

// ChannelGatekeeperFunc evaluates whether an inbound message should wake the
// bound agent. It returns true to ALLOW (run the agent) and false to BLOCK
// (record only, no run). The agent-aware package (orchestrate) owns the logic
// because the decision reads the agent's name and the worker LLM; the transport
// (bridges) calls it via ChannelGatekeeperAllow before dispatching. Mirrors the
// ChannelAgentRunnerFunc seam.
type ChannelGatekeeperFunc func(ctx context.Context, in ChannelInbound) bool

var (
	channelGatekeeper   ChannelGatekeeperFunc
	channelGatekeeperMu sync.RWMutex
)

// RegisterChannelGatekeeper installs the wake-rule evaluator. Call once at
// startup from orchestrate.
func RegisterChannelGatekeeper(fn ChannelGatekeeperFunc) {
	channelGatekeeperMu.Lock()
	channelGatekeeper = fn
	channelGatekeeperMu.Unlock()
}

// ChannelGatekeeperAllow reports whether an inbound may wake its bound agent.
// Fails OPEN (allow) when no evaluator is registered — orchestrate not loaded
// means there are no channel agents to gate anyway. The evaluator itself fails
// open when no rules are configured and fails closed only when rules exist but
// could not be evaluated (see orchestrate channel_gatekeeper.go).
func ChannelGatekeeperAllow(ctx context.Context, in ChannelInbound) bool {
	channelGatekeeperMu.RLock()
	fn := channelGatekeeper
	channelGatekeeperMu.RUnlock()
	if fn == nil {
		return true
	}
	return fn(ctx, in.cleaned())
}

// ChannelSilentRecorderFunc mirrors an inbound that the gatekeeper BLOCKED
// (recorded-only, no wake) into the bound agent's own conversation transcript,
// so the message shows in the agent's chat and is in-context on its next wake —
// the agent reads along even when it stays silent, instead of waking amnesiac.
// The agent-aware package (orchestrate) owns it because the transcript lives in
// the agent's per-user store; the transport (bridges) calls it via
// RecordChannelSilent at the block point. Mirrors the ChannelGatekeeperFunc seam.
type ChannelSilentRecorderFunc func(in ChannelInbound)

var (
	channelSilentRecorder   ChannelSilentRecorderFunc
	channelSilentRecorderMu sync.RWMutex
)

// RegisterChannelSilentRecorder installs the recorded-only mirror. Call once at
// startup from orchestrate.
func RegisterChannelSilentRecorder(fn ChannelSilentRecorderFunc) {
	channelSilentRecorderMu.Lock()
	channelSilentRecorder = fn
	channelSilentRecorderMu.Unlock()
}

// RecordChannelSilent mirrors a blocked inbound into the bound agent's
// transcript. No-op when no recorder is registered (orchestrate not loaded), so
// the transport can call it unconditionally at the block point.
func RecordChannelSilent(in ChannelInbound) {
	channelSilentRecorderMu.RLock()
	fn := channelSilentRecorder
	channelSilentRecorderMu.RUnlock()
	if fn == nil {
		return
	}
	fn(in.cleaned())
}

// ChannelOverflowFunc absorbs an agent's reply that a transport COULDN'T deliver
// (a bidirectional channel bound to a service with no output path) into the
// agent's cortex feed instead of stranding it in an undeliverable outbox. The
// cortex is a non-triggering awareness surface, so this never re-runs the agent —
// no reply→observe→reply loop. Owned by orchestrate (the cortex lives in the
// agent's per-user store); the transport calls OverflowChannelReply at the point
// it would otherwise enqueue an undeliverable reply.
type ChannelOverflowFunc func(in ChannelInbound, replyText string)

var (
	channelOverflow   ChannelOverflowFunc
	channelOverflowMu sync.RWMutex
)

// RegisterChannelOverflow installs the reply-overflow sink. Call once at startup
// from orchestrate.
func RegisterChannelOverflow(fn ChannelOverflowFunc) {
	channelOverflowMu.Lock()
	channelOverflow = fn
	channelOverflowMu.Unlock()
}

// OverflowChannelReply routes an undeliverable reply to the agent's cortex.
// Reports whether a sink handled it (false when orchestrate isn't loaded, so the
// transport can fall back to its previous behavior).
func OverflowChannelReply(in ChannelInbound, replyText string) bool {
	channelOverflowMu.RLock()
	fn := channelOverflow
	channelOverflowMu.RUnlock()
	if fn == nil {
		return false
	}
	fn(in, replyText)
	return true
}
