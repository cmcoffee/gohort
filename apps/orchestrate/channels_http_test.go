package orchestrate

// A channel's editor saves where its messages come from through the
// transport's source picker: a save that carries a source links it, one that
// does not leaves the link alone, and a new channel whose link is refused is
// not left behind for a second Save to duplicate.

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/messaging"
	"github.com/cmcoffee/snugforge/kvlite"
)

// sourcingThreads is a transport with a source picker that records links.
type sourcingThreads struct {
	namedThreads
	links  *[]string
	refuse bool
}

func (sourcingThreads) Sources(string) []messaging.ChannelSource {
	return []messaging.ChannelSource{{ID: "sms", Label: "SMS"}}
}

func (sourcingThreads) Chats(string, string) []messaging.ChannelChat { return nil }

func (s sourcingThreads) Link(owner, channelID, service, chat string) error {
	if s.refuse {
		return errors.New("refused")
	}
	*s.links = append(*s.links, owner+"/"+channelID+"/"+service+"/"+chat)
	ch, _ := GetChannel(RootDB, owner, channelID)
	ch.Service, ch.Address = service, chat
	SaveChannel(RootDB, ch)
	return nil
}

func TestAChannelSavesItsSourceThroughTheTransport(t *testing.T) {
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	var links []string
	src := &sourcingThreads{links: &links}
	prevThreads, had := ActiveChannelThreads()
	t.Cleanup(func() {
		if had {
			RegisterChannelThreads(prevThreads)
		} else {
			RegisterChannelThreads(nil)
		}
	})
	RegisterChannelThreads(src)
	T := &OrchestrateApp{AppCore: AppCore{DB: &DBase{Store: kvlite.MemStore()}}}
	call := func() *jsonapi.Call {
		return &jsonapi.Call{W: httptest.NewRecorder(), R: httptest.NewRequest("POST", "/api/channels?agent_id=a1", nil), User: "u"}
	}
	str := func(s string) *string { return &s }

	out, err := T.channelSave(call(), channelBody{Name: "Texts", Source: str("sms"), Chat: str("+15550100")})
	if err != nil {
		t.Fatal(err)
	}
	ch := out.(Channel)
	if len(links) != 1 || links[0] != "u/"+ch.ID+"/sms/+15550100" || ch.Service != "sms" {
		t.Fatalf("a new channel's source was not linked: %v %+v", links, ch)
	}

	// An edit that does not carry a source leaves the link alone.
	if _, err := T.channelSave(call(), channelBody{ID: ch.ID, Name: "Texts, renamed"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := GetChannel(RootDB, "u", ch.ID); len(links) != 1 || got.Service != "sms" || got.Name != "Texts, renamed" {
		t.Errorf("an edit without a source relinked or unlinked: %v %+v", links, got)
	}

	// A refused link on a new channel takes the channel back out.
	src.refuse = true
	before := len(ListChannels(RootDB, "u"))
	if _, err := T.channelSave(call(), channelBody{Name: "Another", Source: str("sms"), Chat: str("")}); err == nil {
		t.Fatal("a refused link was saved")
	}
	if after := len(ListChannels(RootDB, "u")); after != before {
		t.Errorf("a refused link left a channel behind: %d channels, was %d", after, before)
	}

	// With no transport offering sources, a save naming one is refused.
	RegisterChannelThreads(namedThreads{})
	if _, err := T.channelSave(call(), channelBody{ID: ch.ID, Name: "Texts", Source: str("sms")}); err == nil {
		t.Error("a source was saved with no transport to link it")
	}
}

// A chat is held by one channel that is not Inbound: a channel leaving Inbound
// where another holds the chat is refused, naming it, and so is a new one
// bound there. Any number may share it as Inbound, and a pair that already
// shares a chat does not block editing either one.
func TestOnlyOneChannelHoldsAChat(t *testing.T) {
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	T := &OrchestrateApp{AppCore: AppCore{DB: &DBase{Store: kvlite.MemStore()}}}
	call := func() *jsonapi.Call {
		return &jsonapi.Call{W: httptest.NewRecorder(), R: httptest.NewRequest("POST", "/api/channels?agent_id=a1", nil), User: "u"}
	}
	for _, ch := range []Channel{
		{ID: "holder", Name: "Front desk", Address: "+15550100", AutoReply: true},
		{ID: "listener", Name: "Task taker", Address: "+15550100", Direction: DirectionInbound, AutoReply: true},
		{ID: "old-1", Name: "Old one", Address: "+15550111"},
		{ID: "old-2", Name: "Old two", Address: "+15550111"},
	} {
		ch.Owner, ch.Service, ch.AgentID = "u", "sms", "a1"
		SaveChannel(RootDB, ch)
	}

	_, err := T.channelSave(call(), channelBody{ID: "listener", Name: "Task taker", AutoReply: true})
	if err == nil || !strings.Contains(err.Error(), "Front desk") {
		t.Errorf("a channel left Inbound on a chat another holds: %v", err)
	}
	if got, _ := GetChannel(RootDB, "u", "listener"); got.Direction != DirectionInbound {
		t.Errorf("the refused change was saved: %+v", got)
	}
	if _, err := T.channelSave(call(), channelBody{ID: "listener", Name: "Tasks", Direction: DirectionInbound, AutoReply: true}); err != nil {
		t.Errorf("an Inbound channel could not be edited: %v", err)
	}
	if _, err := T.channelSave(call(), channelBody{Name: "Second desk", Service: "sms", Address: "+15550100", AutoReply: true}); err == nil {
		t.Error("a second channel was made to hold the chat")
	}
	if _, err := T.channelSave(call(), channelBody{Name: "Logger", Service: "sms", Address: "+15550100", Direction: DirectionInbound, AutoReply: true}); err != nil {
		t.Errorf("a second Inbound channel was refused: %v", err)
	}
	if _, err := T.channelSave(call(), channelBody{ID: "old-2", Name: "Old two, renamed"}); err != nil {
		t.Errorf("an older pair sharing a chat blocked an edit: %v", err)
	}
}
