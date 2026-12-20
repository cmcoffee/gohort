package orchestrate

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// loopCallFor is the first call from index from that is the agent's own loop
// (its persona in the system prompt) answering text.
func loopCallFor(fake *FakeLLM, from int, persona, text string) int {
	for i := from; i < fake.Calls(); i++ {
		if !strings.Contains(fake.Config(i).SystemPrompt, persona) {
			continue
		}
		msgs := fake.Sent(i)
		if n := len(msgs); n > 0 && msgs[n-1].Role == "user" && strings.Contains(msgs[n-1].Content, text) {
			return i
		}
	}
	return -1
}

// A fact saved between turns used to change the system prompt, and with it
// the whole conversation after it, every time. The conversation now keeps the
// facts it started with in its system prompt, and the change goes on the next
// message in full, once. A new conversation starts with the facts as they are.
func TestAFactSavedMidConversationLeavesItsSystemPromptAlone(t *testing.T) {
	T, udb, user := newTestOrchestrate(t)
	pinRootDB(t)
	rec, err := saveAgent(udb, AgentRecord{Name: "Helper", Owner: user, OrchestratorPrompt: "You help."})
	if err != nil {
		t.Fatal(err)
	}
	StoreMemoryFact(udb, factsNamespace(rec.ID), "The user's dog is named Pickle.")
	fake := &FakeLLM{Turns: []FakeTurn{{Content: "Noted.", Repeat: true}}}
	T.LLM = fake
	agent, _ := loadAgent(udb, rec.ID)
	send := func(session, msg string) int {
		from := fake.Calls()
		body := strings.NewReader(`{"message":"` + msg + `","session_id":"` + session + `"}`)
		T.handleSend(httptest.NewRecorder(), asUser(httptest.NewRequest(http.MethodPost, "/api/send?agent_id="+rec.ID, body), user), udb, user, agent)
		i := loopCallFor(fake, from, "You help.", msg)
		if i < 0 {
			t.Fatalf("no loop call answered %q", msg)
		}
		return i
	}
	head := standingNoteHead(standingFacts)
	last := func(i int) string { m := fake.Sent(i); return m[len(m)-1].Content }

	first := send("s-kept", "First question")
	sys := fake.Config(first).SystemPrompt
	if !strings.Contains(sys, "Pickle") {
		t.Fatal("precondition: a new conversation starts with its facts in the system prompt")
	}
	if strings.Contains(last(first), head) {
		t.Error("the first turn has nothing changed to note")
	}

	StoreMemoryFact(udb, factsNamespace(rec.ID), "The user's cat is named Miso.")
	second := send("s-kept", "Second question")
	if got := fake.Config(second).SystemPrompt; got != sys {
		t.Errorf("a fact saved mid-conversation changed its system prompt at byte %d", firstDiffAt(sys, got))
	}
	if msg := last(second); !strings.Contains(msg, head) || !strings.Contains(msg, "Miso") || !strings.Contains(msg, "Pickle") {
		t.Errorf("the change goes on the next message, the whole list:\n%s", msg)
	}

	third := send("s-kept", "Third question")
	if got := fake.Config(third).SystemPrompt; got != sys {
		t.Error("the system prompt changed on a later turn")
	}
	if strings.Contains(last(third), head) {
		t.Error("a change already given is not given again while the conversation still holds it")
	}

	// A new conversation of the same agent starts with the facts as they are.
	fresh := send("s-new", "Hello")
	if got := fake.Config(fresh).SystemPrompt; !strings.Contains(got, "Miso") || strings.Contains(last(fresh), head) {
		t.Error("a new conversation must carry the facts live in its system prompt, with nothing to note")
	}
}

func firstDiffAt(a, b string) int {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	return i
}

// The note is judged against what the conversation was last given: the kept
// text, or the newest note for the block in its history.
func TestAChangeIsNotedAgainstWhatTheConversationWasLastGiven(t *testing.T) {
	sess := &ChatSession{}
	st := keepStanding(sess)
	if got := st.block(standingNotes, "## Working notes\n\n- one"); got != "## Working notes\n\n- one" {
		t.Fatalf("a new conversation carries the block live: %q", got)
	}
	if st.notes(nil) != "" {
		t.Error("a new conversation has nothing to note")
	}

	// A later turn: the notes changed.
	st = keepStanding(sess)
	if got := st.block(standingNotes, "## Working notes\n\n- two"); got != "## Working notes\n\n- one" {
		t.Errorf("a later turn carries the kept block: %q", got)
	}
	note := st.notes(nil)
	if !strings.Contains(note, "- two") || !strings.HasPrefix(note, standingNoteHead(standingNotes)) {
		t.Fatalf("the change is noted in full: %q", note)
	}
	given := []Message{{Role: "user", Content: "earlier\n\n" + note + "\n\n[a hint after it]"}, {Role: "assistant", Content: "ok"}}
	if st.notes(given) != "" {
		t.Error("a change the conversation holds is not noted again")
	}
	if st.notes([]Message{{Role: "user", Content: "earlier"}}) == "" {
		t.Error("a change whose note fell out of the conversation is noted again")
	}

	// Changed back to what the system prompt carries, after a note said
	// otherwise: the note would stand, so the kept text is noted.
	st = keepStanding(sess)
	st.block(standingNotes, "## Working notes\n\n- one")
	if back := st.notes(given); !strings.Contains(back, "- one") {
		t.Errorf("a change back must be noted over the note that stands: %q", back)
	}
	if st.notes(nil) != "" {
		t.Error("with no note in the conversation, the kept text is what it was given")
	}

	// Shrunk to the start of what the newest note says (its last line
	// forgotten): not the note that stands.
	st = keepStanding(sess)
	st.block(standingNotes, "## Working notes\n\n- two\n- three")
	longer := st.notes(nil)
	st = keepStanding(sess)
	st.block(standingNotes, "## Working notes\n\n- two")
	if st.notes([]Message{{Role: "user", Content: longer}}) == "" {
		t.Error("a block cut back to the start of its last note must be noted")
	}

	// Emptied, and a block the conversation started without.
	st = keepStanding(sess)
	st.block(standingNotes, "")
	st.block(standingTopics, "## Known topics\n\n- dogs")
	notes := st.notes(nil)
	if !strings.Contains(notes, "now empty") || !strings.Contains(notes, "- dogs") {
		t.Errorf("an emptied block and a new one are both noted: %q", notes)
	}

	// No session: nothing is kept.
	var none *standingContext
	if none.block(standingFacts, "live") != "live" || none.notes(nil) != "" {
		t.Error("without a conversation, blocks are live and nothing is noted")
	}
}

// The same on a continuing thread (channels, dispatches), which builds its
// prompt on its own path.
func TestAFactSavedMidThreadLeavesAChannelsSystemPromptAlone(t *testing.T) {
	df := newDispatchFixture(t, FakeTurn{Content: "Noted.", Repeat: true})
	StoreMemoryFact(df.udb, factsNamespace(df.agent.ID), "Order 7 ships from the east warehouse.")
	turn := func(msg string) int {
		from := df.llm.Calls()
		df.run(AgentSyncRun{SubSessionID: "chan-kept", Message: msg})
		i := loopCallFor(df.llm, from, "You answer questions about orders.", msg)
		if i < 0 {
			t.Fatalf("no loop call answered %q", msg)
		}
		return i
	}
	first := turn("Where is order 7?")
	sys := df.llm.Config(first).SystemPrompt
	if !strings.Contains(sys, "east warehouse") {
		t.Fatal("precondition: the thread starts with its facts in the system prompt")
	}
	StoreMemoryFact(df.udb, factsNamespace(df.agent.ID), "Order 9 was cancelled.")
	second := turn("And order 9?")
	if got := df.llm.Config(second).SystemPrompt; got != sys {
		t.Errorf("a fact saved mid-thread changed its system prompt at byte %d", firstDiffAt(sys, got))
	}
	msgs := df.llm.Sent(second)
	if msg := msgs[len(msgs)-1].Content; !strings.Contains(msg, standingNoteHead(standingFacts)) || !strings.Contains(msg, "cancelled") {
		t.Errorf("the change goes on the thread's next message:\n%s", msg)
	}
	if kept := df.thread("chan-kept").Standing; kept[standingFacts] == "" || strings.Contains(kept[standingFacts], "cancelled") {
		t.Errorf("the thread keeps the facts it started with: %q", kept[standingFacts])
	}
}
