package bridges

// A channel's editor picks its source and chat through the transport
// (messaging.ChannelSourcer), and the Conversations Link button links
// through the same code: a chat is answered by one channel, a typed number
// is taken in as a chat, every chat on a source is taken by one channel at
// most, and linking leaves whether the channel answers to the channel.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/messaging"
)

func TestAChannelLinksToASourceFromItsEditor(t *testing.T) {
	f := newOwnershipFixture(t)
	var src messaging.ChannelSourcer = channelThreadsImpl{f.T}
	first := Channel{ID: "ch-1", Owner: "alice", Name: "Front desk", AgentID: "a1"}
	second := Channel{ID: "ch-2", Owner: "alice", Name: "Night desk", AgentID: "a2"}
	SaveChannel(RootDB, first)
	SaveChannel(RootDB, second)

	got := func(id string) Channel {
		ch, _ := GetChannel(RootDB, "alice", id)
		return ch
	}

	// Sources: a service alice has chats on is offered; bob's view is his own.
	if s := src.Sources("alice"); len(s) != 1 || s[0].ID != "imessage" {
		t.Fatalf("alice's sources: %+v", s)
	}
	if s := src.Sources("bob"); len(s) != 0 {
		t.Errorf("bob sees a source through alice's chats: %+v", s)
	}

	// One chat: linked, given wake rules, and left as it was on answering.
	if err := src.Link("alice", "ch-1", "imessage", "chat-alice"); err != nil {
		t.Fatal(err)
	}
	if ch := got("ch-1"); ch.Service != "imessage" || ch.Address != "chat-alice" || ch.AutoReply || ch.Gatekeeper == "" {
		t.Errorf("after the link: %+v", ch)
	}
	if chats := src.Chats("alice", "imessage"); len(chats) != 1 || chats[0].AnsweredBy != "Front desk" {
		t.Errorf("alice's chats: %+v", chats)
	}

	// The same chat on another channel moves it there.
	if err := src.Link("alice", "ch-2", "imessage", "chat-alice"); err != nil {
		t.Fatal(err)
	}
	if ch := got("ch-1"); ch.Service != "" || ch.Address != "" {
		t.Errorf("the chat is answered by two channels: %+v", ch)
	}

	// A number typed in becomes a chat of alice's, and the 1:1 binds to it.
	if err := src.Link("alice", "ch-1", "imessage", "+15550100"); err != nil {
		t.Fatal(err)
	}
	if cv, ok := f.T.getConvo("alice", "+15550100"); !ok || !cv.Added || cv.Owner != "alice" {
		t.Errorf("a typed number was not taken in as alice's chat: %+v", cv)
	}
	if ch := got("ch-1"); ch.Address != "+15550100" {
		t.Errorf("the typed number is not the channel's address: %+v", ch)
	}

	// Every chat on the source: one channel at most.
	if err := src.Link("alice", "ch-1", "imessage", ""); err != nil {
		t.Fatal(err)
	}
	if err := src.Link("alice", "ch-2", "imessage", ""); err == nil || !strings.Contains(err.Error(), "Front desk") {
		t.Errorf("a second channel took every chat on the source: %v", err)
	}
	// A chat answered by no channel of its own shows the one that takes all.
	if chats := src.Chats("alice", "imessage"); len(chats) == 0 || chats[len(chats)-1].AnsweredBy == "" {
		t.Errorf("a chat under the whole-source channel says nobody answers it: %+v", chats)
	}

	// Another person's channel, and a chat on another service, are refused.
	if err := src.Link("bob", "ch-1", "imessage", ""); err == nil {
		t.Error("bob linked alice's channel")
	}
	if err := src.Link("alice", "ch-2", "telegram", "chat-alice"); err == nil {
		t.Error("an iMessage chat was linked as a Telegram one")
	}

	// No source unlinks.
	if err := src.Link("alice", "ch-1", "", ""); err != nil {
		t.Fatal(err)
	}
	if ch := got("ch-1"); ch.Service != "" || ch.Address != "" {
		t.Errorf("unlinking left %+v", ch)
	}
}

// The Conversations Link button still turns answering on: linking a chat
// there has always meant the agent answers it.
func TestTheLinkButtonStillAnswers(t *testing.T) {
	f := newOwnershipFixture(t)
	SaveChannel(RootDB, Channel{ID: "ch-1", Owner: "alice", Name: "Front desk", AgentID: "a1"})
	w := f.call("alice", http.MethodPost, "/api/connect-channel?chat_id=chat-alice&channel_id=ch-1", "", f.routes())
	if w.Code != http.StatusOK {
		t.Fatalf("link: %d %s", w.Code, w.Body.String())
	}
	if ch, _ := GetChannel(RootDB, "alice", "ch-1"); !ch.AutoReply || ch.Address != "chat-alice" {
		t.Errorf("after the Link button: %+v", ch)
	}
}

// A chat linked to a channel goes by one name in both places: the channel's,
// as the agent's rail shows it. Renaming it in Bridges renames the channel,
// and unlinking brings back the chat's own name, which was never overwritten.
func TestALinkedChatGoesByItsChannelsName(t *testing.T) {
	f := newOwnershipFixture(t)
	var src messaging.ChannelSourcer = channelThreadsImpl{f.T}
	SaveChannel(RootDB, Channel{ID: "ch-1", Owner: "alice", Name: "Front desk", AgentID: "a1"})
	rowName := func() (name, answer string) {
		t.Helper()
		w := f.call("alice", http.MethodGet, "/api/conversations", "", f.routes())
		var rows []struct {
			ChatID string `json:"chat_id"`
			Name   string `json:"name"`
			Answer string `json:"answer"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
			t.Fatalf("list: %v (%s)", err, w.Body.String())
		}
		for _, r := range rows {
			if r.ChatID == "chat-alice" {
				return r.Name, r.Answer
			}
		}
		t.Fatal("chat-alice not listed")
		return "", ""
	}
	if n, _ := rowName(); n != "Alice's friend" {
		t.Errorf("an unlinked chat shows %q, not its own name", n)
	}
	if err := src.Link("alice", "ch-1", "imessage", "chat-alice"); err != nil {
		t.Fatal(err)
	}
	if n, _ := rowName(); n != "Front desk" {
		t.Errorf("a linked chat shows %q, not its channel's name", n)
	}
	if chats := src.Chats("alice", "imessage"); len(chats) != 1 || chats[0].Label != "Front desk" {
		t.Errorf("the channel editor's chat list names the chat differently: %+v", chats)
	}
	w := f.call("alice", http.MethodGet, "/api/conv-info/chat-alice", "", f.routes())
	if !strings.Contains(w.Body.String(), `"display_name":"Front desk"`) {
		t.Errorf("the Rename box opens on another name: %s", w.Body.String())
	}

	w = f.call("alice", http.MethodPatch, "/api/conversation/chat-alice", `{"display_name":"Reception"}`, f.routes())
	if w.Code != http.StatusOK {
		t.Fatalf("rename: %d %s", w.Code, w.Body.String())
	}
	if ch, _ := GetChannel(RootDB, "alice", "ch-1"); ch.Name != "Reception" {
		t.Errorf("renaming a linked chat left its channel %q", ch.Name)
	}
	if n, _ := rowName(); n != "Reception" {
		t.Errorf("after the rename the row shows %q", n)
	}
	w = f.call("alice", http.MethodPatch, "/api/conversation/chat-alice", `{"display_name":"  "}`, f.routes())
	if w.Code != http.StatusBadRequest {
		t.Errorf("a blank name blanked the channel: %d %s", w.Code, w.Body.String())
	}

	if err := src.Link("alice", "ch-1", "", ""); err != nil {
		t.Fatal(err)
	}
	if n, _ := rowName(); n != "Alice's friend" {
		t.Errorf("after unlinking the chat shows %q, not its own name", n)
	}
}

// An Inbound channel shares a chat: linking it frees nothing, and a channel
// linked where it listens leaves it there. Every chat on a source takes one
// channel that is not Inbound, and any number that are.
func TestAnInboundChannelSharesAChat(t *testing.T) {
	f := newOwnershipFixture(t)
	var src messaging.ChannelSourcer = channelThreadsImpl{f.T}
	for _, ch := range []Channel{
		{ID: "desk", Name: "Front desk", AgentID: "a1"},
		{ID: "taker", Name: "Task taker", AgentID: "a2", Direction: DirectionInbound},
		{ID: "logger", Name: "Logger", AgentID: "a3", Direction: DirectionInbound},
	} {
		ch.Owner = "alice"
		SaveChannel(RootDB, ch)
	}
	got := func(id string) Channel {
		ch, _ := GetChannel(RootDB, "alice", id)
		return ch
	}
	if err := src.Link("alice", "taker", "imessage", "chat-alice"); err != nil {
		t.Fatal(err)
	}
	if err := src.Link("alice", "desk", "imessage", "chat-alice"); err != nil {
		t.Fatal(err)
	}
	if err := src.Link("alice", "logger", "imessage", "chat-alice"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"desk", "taker", "logger"} {
		if ch := got(id); ch.Address != "chat-alice" {
			t.Errorf("%s was freed from the chat it shares: %+v", id, ch)
		}
	}
	if err := src.Link("alice", "desk", "imessage", ""); err != nil {
		t.Fatal(err)
	}
	if err := src.Link("alice", "logger", "imessage", ""); err != nil {
		t.Errorf("an Inbound channel could not take every chat beside the one that answers: %v", err)
	}
}

// A chat picked by its number shows its last few messages, so the person
// adding a channel can tell whose it is: the sender by name, a message sent
// from here as "Sent", oldest first, cut to a line. Only a chat the person
// has, on that service.
func TestAPickedChatShowsItsLastMessages(t *testing.T) {
	f := newOwnershipFixture(t)
	var p messaging.ChatPreviewer = channelThreadsImpl{f.T}
	f.T.saveConvo(Convo{ChatID: "chat-num", Service: "imessage", Owner: "alice", Added: true, Handle: "+15550100"})
	f.T.storeMessage("alice", StoredMessage{ID: "n1", ChatID: "chat-num", Role: "user", Handle: "+15550100", DisplayName: "Sam", Text: "are we still on for friday?", Timestamp: "2026-12-14T10:00:00Z"})
	f.T.storeMessage("alice", StoredMessage{ID: "n2", ChatID: "chat-num", Role: "assistant", Text: "yes, 7pm", Timestamp: "2026-12-14T10:01:00Z"})
	f.T.storeMessage("alice", StoredMessage{ID: "n3", ChatID: "chat-num", Role: "user", Handle: "+15550100", Text: strings.Repeat("long ", 60), Timestamp: "2026-12-14T10:02:00Z"})
	got := p.ChatPreview("alice", "imessage", "chat-num", 5)
	if len(got) != 3 || got[0].From != "Sam" || got[1].From != "Sent" || got[2].From != "+15550100" {
		t.Fatalf("the preview: %+v", got)
	}
	if !strings.HasSuffix(got[2].Text, "...") || len([]rune(got[2].Text)) > 163 {
		t.Errorf("a long message was not cut to a line: %d runes", len([]rune(got[2].Text)))
	}
	if l := p.ChatPreview("alice", "imessage", "chat-num", 2); len(l) != 2 || l[1].Text != got[2].Text {
		t.Errorf("the last two: %+v", l)
	}
	for who, svc := range map[string]string{"bob": "imessage", "alice": "telegram"} {
		if l := p.ChatPreview(who, svc, "chat-num", 5); len(l) != 0 {
			t.Errorf("%s on %s saw alice's chat: %+v", who, svc, l)
		}
	}
}
