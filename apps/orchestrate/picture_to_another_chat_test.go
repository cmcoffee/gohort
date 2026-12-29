package orchestrate

// "Make the picture, then send it to the other group chat": the render ran in
// the background, the wake that held the finished picture had no way to reach
// another chat, and the turns that could reach it had no way to name the
// picture. Each half is covered here.

import (
	"os"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// A picture the agent made is attachable by its image# handle; a photo a
// person sent is not, so it is never posted straight back.
func TestAPictureTheAgentMadeIsAttachableByItsHandle(t *testing.T) {
	SetImageDir(t.TempDir())
	sess := &ToolSession{Username: "dale", AgentID: "pebble", WorkspaceDir: t.TempDir()}
	_, theirs := RecordRecentImageStable(sess, notePNG(t), "a photo someone sent", ImageFromUser)
	_, mine := RecordRecentImageStable(sess, notePNG(t), "edited: the labelled poster", ImageFromEdited)
	if mine == "" || theirs == "" {
		t.Fatal("no ring ids")
	}
	if _, kind, ok := resolveAttachmentRef(sess, mine, true); !ok || kind != "image" {
		t.Errorf("the agent's own picture is not attachable by %s", mine)
	}
	if _, _, ok := resolveAttachmentRef(sess, theirs, true); ok {
		t.Errorf("a person's photo became attachable by %s", theirs)
	}
	if id, what, ok := unsentPicture(sess); !ok || id != mine || !strings.HasPrefix(what, "you made "+mine) {
		t.Errorf("the fresh picture beside a text-only send: %q %q %v", id, what, ok)
	}
	only := &ToolSession{Username: "dale", AgentID: "other", WorkspaceDir: t.TempDir()}
	RecordRecentImageStable(only, notePNG(t), "a photo someone sent", ImageFromUser)
	if _, _, ok := unsentPicture(only); ok {
		t.Error("a person's photo was offered as the agent's unsent picture")
	}
}

// A picture another agent handed this run to pass on is asked about when the
// send carries nothing, ahead of one the agent made; a photo a contact sent
// is not, since passing that on is the agent's choice, not its errand.
func TestAHandedPictureLeftBehindIsAskedAbout(t *testing.T) {
	SetImageDir(t.TempDir())
	sess := &ToolSession{Username: "dale", AgentID: "relay", WorkspaceDir: t.TempDir()}
	sess.RegisterInboundMedia("image", notePNG(t), "Henry")
	if _, _, ok := unsentPicture(sess); ok {
		t.Error("a contact's photo was asked about as one to pass on")
	}
	receiveHanded(sess, []handedItem{{kind: "image", raw: notePNG(t), was: "meme.png", from: "Wren"}})
	_, made := RecordRecentImageStable(sess, notePNG(t), "edited: a poster", ImageFromEdited)
	id, what, ok := unsentPicture(sess)
	if !ok || id != "media#2" || what != "Wren handed you media#2, a picture, to pass on" {
		t.Errorf("the handed picture beside a text-only send: %q %q %v (made %s)", id, what, ok, made)
	}
	if _, kind, ok := resolveAttachmentRef(sess, id, true); !ok || kind != "image" {
		t.Errorf("the id the ask names does not attach: %s", id)
	}
	if got := sess.HandedMedia(); len(got) != 1 || got[0].ID != "media#2" || got[0].Sender != "Wren" {
		t.Errorf("handed media: %+v", got)
	}
}

// The wake's own delivery is skipped only when the turn sent to its
// conversation; a send to another chat leaves the person who asked to hear it
// is done.
func TestAWakeThatSentElsewhereStillAnswersWhoAsked(t *testing.T) {
	const here, there = "chat-here", "chat-there"
	sent := func(to string) PersistedToolCall {
		return PersistedToolCall{Name: "send_message", Args: map[string]any{"to": to}, Result: "Sent to " + to + " (authorized sender for this channel)."}
	}
	if sentToConversation([]PersistedToolCall{sent(there)}, here, "") {
		t.Error("a send to another chat counted as answering this one")
	}
	if !sentToConversation([]PersistedToolCall{sent(there), sent(here)}, here, "") {
		t.Error("a send to this chat was not counted")
	}
	failed := sent(here)
	failed.Err = "not delivered"
	if sentToConversation([]PersistedToolCall{failed}, here, "") {
		t.Error("a failed send counted")
	}
	held := PersistedToolCall{Name: "send_message", Args: map[string]any{"to": here}, Result: "Queued for your approval."}
	if sentToConversation([]PersistedToolCall{held}, here, "") {
		t.Error("a send waiting for approval counted as delivered")
	}
}

// A background task's wake mounts the agent's channel tools; another fire
// does not, since its report has a delivery of its own.
func TestAWakeReachesTheAgentsChannels(t *testing.T) {
	b, err := os.ReadFile("scheduled_updates.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "if isTaskWake(p.Prompt) {\n\t\tfr.tools = append(fr.tools, channelChatTools(fr.subSess, p.Username, fr.agent.ID)...)") {
		t.Error("a wake has no channel tools")
	}
}
