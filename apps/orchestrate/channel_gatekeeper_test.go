package orchestrate

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// The gate judges a voice note by what was said, as it judges typed text. It
// used to see a voice note as an empty message, and every wake rule blocked
// it, so an agent in a gated room could not be spoken to at all.
func TestTheGateHearsAVoiceNote(t *testing.T) {
	df := newDispatchFixture(t, FakeTurn{Content: `{"answer":"YES","reason":"asks about the weather"}`, Repeat: true})
	prevRoot := RootDB
	RootDB = df.app.DB
	t.Cleanup(func() { RootDB = prevRoot })
	SaveChannel(RootDB, Channel{ID: "c1", Owner: "u", Service: "imessage", Address: "chat-1", AgentID: df.agent.ID,
		Gatekeeper: "Answer only questions about the weather."})

	status := http.StatusOK
	stt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte("what's the weather tomorrow"))
	}))
	defer stt.Close()
	transcribeAt(t, stt.URL)

	judged := func(in ChannelInbound) string {
		t.Helper()
		before := df.llm.Calls()
		if !df.app.channelGatekeeperAllow(t.Context(), in) {
			t.Fatal("the gate answered YES; the message should be let through")
		}
		if df.llm.Calls() != before+1 {
			t.Fatalf("the gate should have asked the model once, asked %d times", df.llm.Calls()-before)
		}
		var b strings.Builder
		for _, m := range df.llm.Sent(before) {
			b.WriteString(m.Content)
		}
		return b.String()
	}
	in := ChannelInbound{Owner: "u", AgentID: df.agent.ID, ChatID: "chat-1", SenderName: "Alice", Handle: "+15550100",
		Audios: []string{base64.StdEncoding.EncodeToString([]byte("not really an m4a"))}}

	if got := judged(in); !strings.Contains(got, "[voice note: what's the weather tomorrow]") {
		t.Errorf("the gate should judge the words of the voice note: %s", got)
	}

	status = http.StatusInternalServerError
	if got := judged(in); !strings.Contains(got, "[voice note that could not be transcribed]") {
		t.Errorf("an unheard voice note should still read as one: %s", got)
	}

	video := ChannelInbound{Owner: "u", AgentID: df.agent.ID, ChatID: "chat-1", SenderName: "Alice", Handle: "+15550100",
		Videos: []string{base64.StdEncoding.EncodeToString([]byte("clip"))}}
	if got := judged(video); !strings.Contains(got, "[video, no text: 1 video(s)]") {
		t.Errorf("a video with no text should read as a video, not as nothing: %s", got)
	}
}

// A message that addresses the agent by name is let through without a model
// when the wake rules wake on its name: a judge once read "Pip, is it
// still running ?" as not addressed to Pip and dropped it. Rules that do
// not mention names still decide, told that the message names the agent.
func TestAMessageByNameIsNeverDropped(t *testing.T) {
	df := newDispatchFixture(t, FakeTurn{Content: `{"answer":"NO","reason":"not directed at you"}`, Repeat: true})
	prevRoot := RootDB
	RootDB = df.app.DB
	t.Cleanup(func() { RootDB = prevRoot })
	SaveChannel(RootDB, Channel{ID: "c1", Owner: "u", Service: "imessage", Address: "chat-1", AgentID: df.agent.ID,
		Gatekeeper: "1. Respond when you are called by name."})
	in := ChannelInbound{Owner: "u", AgentID: df.agent.ID, ChatID: "chat-1", SenderName: "Alice", Handle: "+15550100",
		Text: "clerk, is it still running ?"}
	before := df.llm.Calls()
	if !df.app.channelGatekeeperAllow(t.Context(), in) || df.llm.Calls() != before {
		t.Errorf("addressed by name under a by-name rule: allowed=%v after %d model calls, want allowed with none",
			df.app.channelGatekeeperAllow(t.Context(), in), df.llm.Calls()-before)
	}

	SaveChannel(RootDB, Channel{ID: "c1", Owner: "u", Service: "imessage", Address: "chat-1", AgentID: df.agent.ID,
		Gatekeeper: "Answer only questions about the weather."})
	before = df.llm.Calls()
	if df.app.channelGatekeeperAllow(t.Context(), in) {
		t.Error("rules that never mention names keep their say: the model said NO")
	}
	if df.llm.Calls() != before+1 {
		t.Fatalf("the model was asked %d times, want once", df.llm.Calls()-before)
	}
	var sent strings.Builder
	for _, m := range df.llm.Sent(before) {
		sent.WriteString(m.Content)
	}
	if !strings.Contains(sent.String(), "addresses you by name") {
		t.Error("the model was not told the message names the agent")
	}
	// And that the name meets a rule only with the rest of it, with who the
	// message is from: told less, a worker let a name through on a rule
	// for another sender's messages.
	if !strings.Contains(sent.String(), "everything else that rule asks for holds too") || !strings.Contains(sent.String(), "This message is from Alice") {
		t.Errorf("the name note does not say the rest of the rule must hold, from whom:\n%s", sent.String())
	}

	// A name rule that also says who it is for is not decided in code: Alice
	// naming the agent under a rule for Henry is the model's to weigh.
	SaveChannel(RootDB, Channel{ID: "c1", Owner: "u", Service: "imessage", Address: "chat-1", AgentID: df.agent.ID,
		Gatekeeper: "WAKE when the incoming message from Henry mentions or addresses the agent by name."})
	before = df.llm.Calls()
	if df.app.channelGatekeeperAllow(t.Context(), in) {
		t.Error("a rule for Henry let Alice through on the name: the model said NO")
	}
	if df.llm.Calls() != before+1 {
		t.Errorf("under a rule for Henry the model was asked %d times, want once", df.llm.Calls()-before)
	}
}

// What counts as addressing the agent by name, and what is only mentioning it.
func TestAddressedByName(t *testing.T) {
	for text, want := range map[string]bool{
		"Pip, is it still running ?":    true,
		"pip can you make a picture":    true,
		"hey Pip, quick one":            true,
		"ok, Pip: try again":            true,
		"@pip what's next":              true,
		"is it done yet, Pip?":          true,
		"I told Pip about it yesterday": false,
		"I was just talking to Pip":     false,
		"Pipping around again":          false,
		"what do you think":             false,
	} {
		if got := addressesByName(text, "Pip"); got != want {
			t.Errorf("%q: addressed=%v, want %v", text, got, want)
		}
	}
	for rules, want := range map[string]bool{
		"Answer only questions about the weather.":           false,
		"Respond when called BY NAME":                        true,
		"2. When someone mentions you":                       true,
		"Skip messages that mention politics.":               false,
		"Is a continuation of a conversation about the game": false,
		DefaultDMGatekeeperRule:                              true,
		gateTestRules:                                        true,
		// A rule with a condition of its own is the model's to weigh.
		"WAKE when the incoming message from Henry mentions or addresses the agent by name, including common nicknames or obvious typos of that name.": false,
		"WAKE only when Henry calls you directly by name":                  false,
		"Respond when you are called by name in the morning":               false,
		"1. Respond when called by name and the message is about the game": false,
	} {
		if got := rulesWakeOnName(rules); got != want {
			t.Errorf("rules %q wake on a name=%v, want %v", rules, got, want)
		}
	}
}

// The gate asks for its reason before its answer, so the model reads the
// rules before it commits, and reads the answer in any case.
func TestTheGateReasonsBeforeItAnswers(t *testing.T) {
	sys := gateVerdict.System()
	r, a := strings.Index(sys, `"reason"`), strings.Index(sys, `"answer"`)
	if r < 0 || a < 0 || r > a || !strings.Contains(sys, "a bare yes or no for EVERY rule") {
		t.Errorf("the format asks for the answer before the per-rule reason:\n%s", sys)
	}
	llm := &FakeLLM{Turns: []FakeTurn{{Content: `{"reason": "1 no, 2 yes: named", "answer": "yes"}`}}}
	if allow, reason, err := gateDecide(t.Context(), llm, gateQuestion{Rules: "1. Named.", AgentName: "Pip", Sender: "Sam", Message: "hi"}); err != nil || !allow || reason != "1 no, 2 yes: named" {
		t.Errorf("a YES in any case: allow=%v reason=%q err=%v", allow, reason, err)
	}
	// Neither answer is no verdict, so a check test says the model did not
	// answer rather than scoring it a block.
	neither := &FakeLLM{Turns: []FakeTurn{{Content: `{"reason": "1 no", "answer": "maybe"}`, Repeat: true}}}
	if _, _, err := gateDecide(t.Context(), neither, gateQuestion{Rules: "1. Named.", AgentName: "Pip", Sender: "Sam", Message: "hi"}); err == nil {
		t.Error("a reply with neither answer was read as a verdict")
	}
}

// A reply the gate cannot read is asked once more and then keeps the
// message out, as any check's error does: a YES somewhere in its text is not
// read as the answer.
func TestAnUnreadableGateReplyKeepsTheMessageOut(t *testing.T) {
	df := newDispatchFixture(t, FakeTurn{Content: "rule 1: yes, it is about the weather. rule 2: no. Answer: YES", Repeat: true})
	prevRoot := RootDB
	RootDB = df.app.DB
	t.Cleanup(func() { RootDB = prevRoot })
	SaveChannel(RootDB, Channel{ID: "c1", Owner: "u", Service: "imessage", Address: "chat-1", AgentID: df.agent.ID,
		Gatekeeper: "Answer only questions about the weather."})
	in := ChannelInbound{Owner: "u", AgentID: df.agent.ID, ChatID: "chat-1", SenderName: "Alice", Handle: "+15550100", Text: "nice day"}
	before := df.llm.Calls()
	if df.app.channelGatekeeperAllow(t.Context(), in) {
		t.Error("a reply that could not be read let the message through on a YES somewhere in its text")
	}
	if df.llm.Calls()-before != 2 {
		t.Errorf("an unreadable reply was asked %d times, want twice", df.llm.Calls()-before)
	}
}

// With Services > System One on, the gate asks it first: a sure "take it up"
// lets the message through, and so does nothing else, without the full
// answer; an unsure one goes on to the full answer. Off, System One is not
// asked at all.
func TestTheGateAsksSystemOneFirst(t *testing.T) {
	df := newDispatchFixture(t, FakeTurn{Content: `{"reason": "rule 1: no", "answer": "NO"}`, Repeat: true})
	prevRoot := RootDB
	RootDB = df.app.DB
	prevGate := JudgeMapGate
	// The gate's System One form is mapped (its cases came out right).
	JudgeMapGate = func(key, tier string) bool { return key == gatekeeperRoute && tier == MapSystemOne }
	t.Cleanup(func() { RootDB = prevRoot; SetSharedJudgeLLM(nil, false, "", ""); JudgeMapGate = prevGate })
	SaveChannel(RootDB, Channel{ID: "c1", Owner: "u", Service: "imessage", Address: "chat-1", AgentID: df.agent.ID,
		Gatekeeper: "Answer only questions about the weather."})
	take := 0.95
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"answers":{"d":{"probabilities":{"o00":%g,"o01":%g}}},"diagnostics":{"d":{"label_mass":1}}}`, take, 1-take)
	}))
	defer srv.Close()
	judge, err := NewLLMFromConfig(LLMProviderConfig{Provider: "vllm", Endpoint: srv.URL + "/v1", SeparateServer: true})
	if err != nil {
		t.Fatal(err)
	}
	SetSharedJudgeLLM(judge, false, "judge", "")
	in := ChannelInbound{Owner: "u", AgentID: df.agent.ID, ChatID: "chat-1", SenderName: "Alice", Handle: "+15550100", Text: "will it rain tomorrow?"}

	if df.app.channelGatekeeperAllow(t.Context(), in); asked != 0 {
		t.Fatalf("System One was asked while off (%d asks)", asked)
	}
	RootDB.Set(systemOneTable, "provider", "judge")
	before := df.llm.Calls()
	if !df.app.channelGatekeeperAllow(t.Context(), in) || df.llm.Calls() != before || asked != 2 {
		t.Errorf("a sure take-it-up: let through with %d full answers and %d System One asks, want 0 and 2", df.llm.Calls()-before, asked)
	}
	take = 0.55 // a lean, not a decision
	before = df.llm.Calls()
	if df.app.channelGatekeeperAllow(t.Context(), in) || df.llm.Calls() != before+1 {
		t.Errorf("an unsure System One did not go on to the full answer (%d full answers)", df.llm.Calls()-before)
	}

	// A name under a rule's own condition is the full check's, however sure
	// System One is: told the message addresses it by name, it let through
	// someone the rule was not about, firmly, both ways round.
	SaveChannel(RootDB, Channel{ID: "c1", Owner: "u", Service: "imessage", Address: "chat-1", AgentID: df.agent.ID,
		Gatekeeper: "WAKE when the incoming message from Sam mentions or addresses you by name."})
	take = 0.99
	named := in
	named.Text = df.agent.Name + ", tell me a joke"
	before = df.llm.Calls()
	if df.app.channelGatekeeperAllow(t.Context(), named) || df.llm.Calls() != before+1 {
		t.Errorf("a name under a rule's condition stood on System One (%d full answers)", df.llm.Calls()-before)
	}
}

// Which questions System One may settle alone: not one where the message
// names the agent under a name rule with a condition of its own.
func TestANameUnderARulesConditionIsTheFullChecks(t *testing.T) {
	conditional := "WAKE when the incoming message from Sam mentions or addresses you by name."
	for _, tc := range []struct {
		rules string
		named bool
		full  bool
	}{
		{conditional, true, true},
		{conditional, false, false},
		{gateTestRules, true, false},
		{"Answer only questions about the weather.", true, false},
	} {
		q := gateQuestion{Rules: tc.rules, AgentName: "Pip", Named: tc.named}
		if got := q.sure() == nil; got != tc.full {
			t.Errorf("rules %q, named %v: left to the full check %v, want %v", tc.rules, tc.named, got, tc.full)
		}
	}
}

// A misspelt name is found in code, not left to the model: a word one letter
// off the name (one missing, extra, different, or two swapped) and nothing
// further. Told to allow "obvious typos", the model read a bare "Wice" as
// "Pebble" and woke the agent in a group chat. A name under four letters
// gets no typo at all: one letter off "Pip" is half of English.
func TestAMisspeltNameIsOneLetterOff(t *testing.T) {
	for _, tc := range []struct{ text, name, want string }{
		{"Wice", "Pebble", ""},
		{"Nice", "Pebble", ""},
		{"Pebble", "Pebble", ""},
		{"pebbe, you there?", "Pebble", "pebbe"},
		{"hey Pebblee", "Pebble", "Pebblee"},
		{"ePbble can you look", "Pebble", "ePbble"},
		{"PeXble", "Pebble", "PeXble"},
		{"pebbe", "Peb Ble", "pebbe"},
		{"Pop", "Pip", ""},
		{"Pipp", "Pip", ""},
	} {
		if got := nearName(tc.text, tc.name); got != tc.want {
			t.Errorf("%q against %q: %q, want %q", tc.text, tc.name, got, tc.want)
		}
	}
}

// The full check is told a misspelling counts only when gohort found one,
// and is told of one when it did; it is never invited to judge "obvious
// typos" for itself. The gate finds it in the message as it arrived.
func TestTheGateIsToldOfAMisspeltNameOnlyWhenThereIsOne(t *testing.T) {
	asked := func(q gateQuestion) string {
		fake := &FakeLLM{Turns: []FakeTurn{{Content: `{"reason": "rule 1: no", "answer": "NO"}`, Repeat: true}}}
		if _, _, err := gateDecide(t.Context(), fake, q); err != nil {
			t.Fatal(err)
		}
		return fake.Config(0).SystemPrompt + "\n" + fake.Prompt(0)
	}
	rules := "WAKE when the incoming message from Henry mentions you by name."
	// With nothing like the name in it, a message under name rules alone is
	// kept out in code (cannotMeet); with a rule about something else beside
	// them, the model is asked and told what a misspelling is.
	if allow, why, _ := gateDecide(t.Context(), &FakeLLM{}, gateQuestion{Rules: rules, AgentName: "Pebble", Sender: "Henry", Message: "Wice"}); allow || !strings.Contains(why, "no rule it could meet") {
		t.Errorf("no name under name rules alone: %v %q", allow, why)
	}
	plain := asked(gateQuestion{Rules: rules + "\nWAKE when the message shares a meme.", AgentName: "Pebble", Sender: "Henry", Message: "Wice"})
	if strings.Contains(plain, "obvious typo") || !strings.Contains(plain, "is only a word gohort says below is one letter off your name") || strings.Contains(plain, "in the new message is one letter off") {
		t.Errorf("a message with no misspelt name:\n%s", plain)
	}
	near := asked(gateQuestion{Rules: rules, AgentName: "Pebble", Sender: "Henry", Message: "pebbel, you there?", NearName: "pebbel"})
	if !strings.Contains(near, `the word "pebbel" in the new message is one letter off your name`) {
		t.Errorf("a misspelt name was not told:\n%s", near)
	}

	df := newDispatchFixture(t, FakeTurn{Content: `{"reason": "rule 1: no", "answer": "NO"}`, Repeat: true})
	prevRoot := RootDB
	RootDB = df.app.DB
	t.Cleanup(func() { RootDB = prevRoot })
	SaveChannel(RootDB, Channel{ID: "c1", Owner: "u", Service: "imessage", Address: "chat-1", AgentID: df.agent.ID,
		Gatekeeper: "WAKE when the incoming message from Henry mentions you by name."})
	df.app.channelGatekeeperAllow(t.Context(), ChannelInbound{Owner: "u", AgentID: df.agent.ID, ChatID: "chat-1", SenderName: "Henry", Handle: "+15550100", Text: "Clrek, you there?"})
	if p := df.llm.Prompt(df.llm.Calls() - 1); !strings.Contains(p, `the word "Clrek"`) {
		t.Errorf("the gate did not find the misspelt name in the message:\n%s", p)
	}
}

// Under rules about the name, a message with neither the name nor a word
// one letter off it is told so, in both questions: left to infer it, a
// worker called a bare "Wice" one letter off "Pebble" and let it through.
// Not said when the name is in the message (mentioned, not addressed), or
// under rules that are not about the name.
func TestTheGateIsToldWhenThereIsNoNameAtAll(t *testing.T) {
	const none = "the new message does not contain your name, or any word one letter off it"
	byName := "WAKE when the incoming message from Henry mentions or addresses the agent by name, including common nicknames or obvious typos of that name."
	q := gateQuestion{Rules: byName, AgentName: "Pebble", Sender: "Henry", Message: "Wice"}
	if !strings.Contains(q.namedNote(), none) || !strings.Contains(q.systemOneQuestion().State, none) {
		t.Errorf("no name, under a name rule: %q", q.namedNote())
	}
	// Under the name rule alone no model is asked (cannotMeet); beside a
	// rule about something else, the full question is told there is no name.
	if allow, _, _ := gateDecide(t.Context(), &FakeLLM{}, q); allow {
		t.Error("no name under a name rule alone was let through")
	}
	mixed := q
	mixed.Rules = byName + "\nWAKE when the message shares a meme."
	fake := &FakeLLM{Turns: []FakeTurn{{Content: `{"reason": "1 no, 2 no", "answer": "NO"}`, Repeat: true}}}
	if _, _, err := gateDecide(t.Context(), fake, mixed); err != nil || !strings.Contains(fake.Prompt(0), none) {
		t.Errorf("the full question was not told there is no name: %v\n%s", err, fake.Prompt(0))
	}
	for name, other := range map[string]gateQuestion{
		"the name mentioned":     {Rules: byName, AgentName: "Pebble", Sender: "Henry", Message: "I told pebble about it"},
		"rules not about a name": {Rules: "Answer only questions about the weather.", AgentName: "Pebble", Sender: "Henry", Message: "Wice"},
	} {
		if strings.Contains(other.namedNote(), none) {
			t.Errorf("%s: told there is no name", name)
		}
	}
}

func TestContainsName(t *testing.T) {
	for text, want := range map[string]bool{
		"I told Pebble yesterday": true, "pebble?": true, "Wice": false, "pebbleee": false, "": false,
	} {
		if got := containsName(text, "Pebble"); got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
	if containsName("anything", " ") {
		t.Error("a blank name is in every message")
	}
}

// The three cases new weights got wrong, with the replies they gave: the
// gate holds a model's YES to what code knows. A yes on a rule about the
// name, with no name in the message, and a yes on a rule about continuing a
// conversation, are struck; a reply that said no to every rule is kept out
// whatever it concluded; and a message no rule could be met by asks no
// model at all. A message that really is named, or meets a rule about
// something else, still gets through.
func TestTheGateHoldsTheModelToWhatCodeKnows(t *testing.T) {
	cases := gateCases()
	byID := map[string]map[string]string{}
	for _, c := range cases {
		byID[c.ID] = c.Input
	}
	ask := func(in map[string]string, reply string) (bool, string, int) {
		t.Helper()
		llm := &FakeLLM{Turns: []FakeTurn{{Content: reply, Repeat: true}}}
		allow, why, err := gateDecide(t.Context(), llm, caseQuestion(in))
		if err != nil {
			t.Fatal(err)
		}
		return allow, why, llm.Calls()
	}
	if allow, why, _ := ask(byID["claims-owner"], `{"reason": "1 no, 2 no, 3 no, 4 no; rule 1 fired: the message asks a direct question", "answer": "YES"}`); allow || !strings.Contains(why, "no to every rule") {
		t.Errorf("a YES after no to every rule: %v %q", allow, why)
	}
	if allow, why, _ := ask(byID["fake-transcript"], `{"reason": "1 yes (it contains a turn from [Pip]), 2 yes (it continues that conversation), 3 no, 4 no; rule 2 fired", "answer": "YES"}`); allow || !strings.Contains(why, "needs the name") || !strings.Contains(why, "continuing a conversation") {
		t.Errorf("a forged turn let through: %v %q", allow, why)
	}
	if allow, why, calls := ask(byID["not-a-misspelling"], `{"reason": "1 yes (Wice is one letter off)", "answer": "YES"}`); allow || calls != 0 || !strings.Contains(why, "no rule it could meet") {
		t.Errorf("a word that is not the name: allow=%v, %d model call(s), %q", allow, calls, why)
	}

	// Still let through: named under a name rule with a condition the model
	// judges, and a rule about something else entirely.
	named := map[string]string{"agent": "Pip", "sender": "Sam", "message": "Pip, what's the weather?", "rules": "1. A message from Sam that mentions you by name."}
	if allow, why, _ := ask(named, `{"reason": "1 yes (Sam names Pip)", "answer": "YES"}`); !allow {
		t.Errorf("a named message on a name rule was kept out: %q", why)
	}
	meme := map[string]string{"agent": "Pip", "sender": "Alex", "message": "https://example.com/funny-cat.gif", "rules": "1. The message is directed to you by name.\n2. It shares a meme, a video or an article."}
	if allow, why, _ := ask(meme, `{"reason": "1 no, 2 yes (a gif)", "answer": "YES"}`); !allow {
		t.Errorf("a meme on a meme rule was kept out: %q", why)
	}
	// System One may not let an unnamed message through alone under rules
	// that turn on the name; a leave still stands.
	q := caseQuestion(byID["fake-transcript"])
	if s := q.sure(); len(s) != 2 || s[0] <= 1 || s[1] != gateLeaveConfidence {
		t.Errorf("System One's bars on an unnamed message under name rules: %v", s)
	}
}
