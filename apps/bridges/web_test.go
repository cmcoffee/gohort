package bridges

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A contact's message to a conversation wakes the channel that holds it and
// every Inbound channel that listens: the conversation's own and the whole
// service's, not one switched off. Only the holder's reply goes out, and the
// message is charged to the sender's wake budget once, however many it woke.
// A conversation whose own channel is switched off still wakes the listeners.
func TestAListeningChannelIsWokenBesideTheOneThatAnswers(t *testing.T) {
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	T := &Bridges{AppCore{DB: &DBase{Store: kvlite.MemStore()}}}
	T.setConfig(bridgesConfig{Enabled: true})
	const chat, sender = "chat-listened", "+15550199"
	for _, ch := range []Channel{
		{ID: "a-listen", Name: "Task taker", Address: chat, AgentID: "taker", Direction: DirectionInbound, AutoReply: true},
		{ID: "b-holder", Name: "Front desk", Address: chat, AgentID: "desk", AutoReply: true},
		{ID: "c-logger", Name: "Logger", AgentID: "logger", Direction: DirectionInbound, AutoReply: true},
		{ID: "d-asleep", Name: "Asleep", Address: chat, AgentID: "asleep", Direction: DirectionInbound},
		{ID: "e-quiet", Name: "Quiet desk", Address: "chat-quiet", AgentID: "quiet"},
	} {
		ch.Owner, ch.Service = "alice", "imessage"
		SaveChannel(RootDB, ch)
	}
	ran := make(chan string, 8)
	RegisterChannelAgentRunner(func(_ context.Context, in ChannelInbound) (ChannelReply, error) {
		ran <- in.AgentID
		return ChannelReply{Text: "reply from " + in.AgentID}, nil
	})
	t.Cleanup(func() { RegisterChannelAgentRunner(nil) })

	T.ingestInbound(BridgeKey{Owner: "alice", Service: "imessage", Enabled: true},
		hookRequest{ChatID: chat, Handle: sender, Text: "please add milk to the list", RowID: 401})
	var got []string
	for len(got) < 3 {
		select {
		case id := <-ran:
			got = append(got, id)
		case <-time.After(10 * time.Second):
			t.Fatalf("only %v woke", got)
		}
	}
	select {
	case id := <-ran:
		t.Errorf("%s woke as well", id)
	case <-time.After(300 * time.Millisecond):
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "desk,logger,taker" {
		t.Errorf("woke %v, want the desk, the logger and the task taker", got)
	}
	deadline := time.Now().Add(5 * time.Second)
	for T.pendingOutboxCount("imessage", "alice") < 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if n := T.pendingOutboxCount("imessage", "alice"); n != 1 {
		t.Errorf("%d replies queued, want the desk's alone", n)
	}

	T.ingestInbound(BridgeKey{Owner: "alice", Service: "imessage", Enabled: true},
		hookRequest{ChatID: "chat-quiet", Handle: "+15550198", Text: "and eggs", RowID: 402})
	select {
	case id := <-ran:
		if id != "logger" {
			t.Errorf("the quiet conversation woke %s, want the logger", id)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a conversation whose own channel is off did not wake the listener")
	}
	select {
	case id := <-ran:
		t.Errorf("the quiet conversation woke %s as well", id)
	case <-time.After(300 * time.Millisecond):
	}

	inboundWakes.mu.Lock()
	spent := len(inboundWakes.wakes["sender\x00alice\x00imessage\x00"+normalizeIdentity(sender)])
	inboundWakes.mu.Unlock()
	if spent != 1 {
		t.Errorf("the message spent %d of the sender's wakes, want 1", spent)
	}
}
