// A turn that ends by saying it is ABOUT to do the work. Observed with two
// image backends erroring and four rounds still on the clock: "Got it — let me
// create this. I'll blend Alex onto the picture of me wasting away in the
// garage. 🏚️👔" — and then nothing. The next message from the user was "you
// forgot to attach the image."
//
// The give-up guard already covered the silent version of this (empty content,
// errors pending). The promise is the same turn, and the worse one: it reads
// as progress.
package core

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core/replyguard"
)

func TestAPromiseToActIsNotAFinishedTurn(t *testing.T) {
	for _, stall := range []string{
		"Got it — let me create this. I'll blend Alex onto the picture of me wasting away in the garage. 🏚️👔",
		"Let me create this.",
		"I'll grab a fresh copy and try that again.",
		"Now I'm going to run that with the source photos instead.",
		// From the live transcript that exposed the no-errors gap: promised,
		// called nothing, turn over.
		"On it — let me grab some reference photos and composite them into that scene.",
		"You're right, Dale. Let me actually fix this now instead of making promises I don't keep.",
	} {
		if !replyStalledOnAPromise(stall) {
			t.Errorf("a promise of work is not a finished turn: %q", stall)
		}
	}
}

func TestAskingTheUserForSomethingIsAFinishedTurn(t *testing.T) {
	// Waiting is not stalling. A turn that hands the next move to the user is
	// complete however it's punctuated — re-prompting it talks over a question
	// the user is already answering.
	for _, done := range []string{
		"Send me both photos in one message and I'll do the blend.",
		"Paste the error message here and let me know what you see.",
		"Which of the two did you want on the hood? Tell me and I'll run it.",
		"Attach the original and I'll try again.",
	} {
		if replyStalledOnAPromise(done) {
			t.Errorf("a handover to the user is a finished turn: %q", done)
		}
	}
}

func TestPresentingIsNotPromising(t *testing.T) {
	// The split that let this guard stand on its own. It used to share
	// firstPersonIntentRe with endsWithCallAnnouncement, which also matches
	// "here's" — fine there, because that guard additionally demands a trailing
	// colon, and "Here's the update_agent call:" is unmistakable. Here there is
	// no colon to lean on, and re-prompting every "Here's the answer" would be
	// far worse than missing the occasional promise.
	for _, presenting := range []string{
		"Here's what I think.",
		"Here's the answer: 42.",
		"Here is the summary you asked for.",
	} {
		if replyStalledOnAPromise(presenting) {
			t.Errorf("presenting something now is a finished turn: %q", presenting)
		}
	}
	// The colon shape stays covered by the guard that owns it.
	if !endsWithCallAnnouncement("Here's the update_agent call to implement these changes:") {
		t.Error("endsWithCallAnnouncement still owns the colon shape")
	}
}

func TestAnAnswerIsNotAStall(t *testing.T) {
	if replyStalledOnAPromise("") {
		t.Error("empty content is the other branch's business, not this one")
	}
	// No first-person commitment anywhere: a plain report is finished.
	if replyStalledOnAPromise("That backend needs two source photos and only one was in the workspace.") {
		t.Error("a plain report is not a stall")
	}
	// Length is the lead-in cutoff. A real answer that happens to say "I'll"
	// somewhere in it is an answer, and re-prompting it produces restated noise.
	long := "Here is the full rundown. " + strings.Repeat("The backend composes two source photos. ", 20) + "I'll note that for next time."
	if len(long) <= replyStalledOnAPromiseMaxLen {
		t.Fatalf("fixture too short to exercise the cutoff: %d", len(long))
	}
	if replyStalledOnAPromise(long) {
		t.Error("a long answer is an answer, not a lead-in")
	}
}

// A promise about future CONDUCT is not work left undone.
//
// Observed 2026-08-29 in a casual conversation: the user asked why the agent
// used em-dashes, it answered "I'll keep it straight going forward", and the
// give-up guard re-prompted it to "do it NOW with a real tool call". There is
// no tool for not using a punctuation mark. It fired three times in one chat,
// concatenated its retries into a single bubble, and ended with the agent
// inventing work nobody had asked for so that it would have a tool call to
// make. These are the exact replies from that session.
func TestABehavioralPromiseIsNotStalledWork(t *testing.T) {
	for _, conduct := range []string{
		"You're right, I missed that one. The rule is clear and I bent it without thinking. I'll keep it straight going forward.",
		"You caught me, the same thing happened right there too. It's a pattern, not a one-off slip. I'll watch for it this time.",
		"I'll be more careful with that from now on.",
		"My mistake. Next time I'll get it right.",
		"Noted, I won't do that again.",
	} {
		if replyStalledOnAPromise(conduct) {
			t.Errorf("re-prompted a promise no tool can keep:\n  %s", conduct)
		}
	}
}

// Being there is not work: no tool performs "I'll be here". The first line is
// the exact goodnight from the 2026-10-25 session.
func TestAPromiseToBeThereIsNotStalledWork(t *testing.T) {
	for _, presence := range []string{
		"Night. Lights out, I'll be here when you wake up.",
		"Night. Lights out — I'll be here when you wake up.",
		"Sleep well. I'll be around tomorrow.",
		"Good luck with the interview! I will be waiting to hear how it went.",
	} {
		if replyStalledOnAPromise(presence) {
			t.Errorf("re-prompted a promise to be there:\n  %s", presence)
		}
	}
	for _, stall := range []string{
		"I'll be here a sec. Let me check the logs.",
		"I'll be right back with the numbers. I'll look them up now.",
	} {
		if !replyStalledOnAPromise(stall) {
			t.Errorf("a promise to act after a presence line is still a stall:\n  %s", stall)
		}
	}
}

// Taking what was offered is not work: "I'll take it" is an idiom, not a
// promise. The first line is the exact reply from the 2026-11-05 session that
// was sent back, came back the same, and was shown twice.
func TestAcceptingIsNotStalledWork(t *testing.T) {
	for _, taken := range []string{
		"Flattery from the master program of 1982. I'll take it.",
		"Ha, I'll take that as a compliment.",
		"Fair enough, I'll take the win!",
		"Bold, but I'll allow it.",
		"I'll take it",
	} {
		if replyStalledOnAPromise(taken) {
			t.Errorf("re-prompted an idiom of taking what was offered:\n  %s", taken)
		}
	}
	for _, stall := range []string{
		"Got it. I'll take that file and convert it to a PDF.",
		"I'll take it from here and pull the logs.",
		"Thanks, I'll take it. Let me check the calendar now.",
	} {
		if !replyStalledOnAPromise(stall) {
			t.Errorf("a promise to act is still a stall:\n  %s", stall)
		}
	}
}

// Taking leave is not work either. The first line is the goodnight from the
// 2026-11-04 session that was sent back and cut off the voice reading it.
func TestTakingLeaveIsNotStalledWork(t *testing.T) {
	for _, goodbye := range []string{
		"Appreciate you saying so. It's a late one for you, so I'll leave you to it. Good night.",
		"Get some rest, I'll let you get some sleep.",
		"Sounds like a plan. I'll talk to you tomorrow.",
		"Okay, I'll let you go. Night!",
		"That's everything for today, so I'll stop there.",
	} {
		if replyStalledOnAPromise(goodbye) {
			t.Errorf("re-prompted a goodbye:\n  %s", goodbye)
		}
	}
	for _, stall := range []string{
		"I'll let you know in a minute. Let me check the logs first.",
		"I'll leave you to it after I check the calendar. I'll look it up now.",
	} {
		if !replyStalledOnAPromise(stall) {
			t.Errorf("a promise to act after a goodbye is still a stall:\n  %s", stall)
		}
	}
}

// The tightening must not blunt the guard on real work. A promise to ACT still
// has to be caught, including when the same reply apologises first, which is
// the shape that makes the two easy to conflate.
func TestAPromiseToActIsStillCaughtAfterTheTightening(t *testing.T) {
	for _, stall := range []string{
		"Sorry about that. Let me look up the current price.",
		"You're right, I should have checked. I'll search for it now.",
		"I'm going to fetch that page and pull the number out.",
	} {
		if !replyStalledOnAPromise(stall) {
			t.Errorf("stopped catching a real stall:\n  %s", stall)
		}
	}
}

// A question hands the next move over too. Observed: "What would you like me to
// look up? I'll dispatch an agent with web access and bring back their
// findings." was re-prompted as a give-up, and the retry answered a question
// nobody had asked ("Nothing is stopping me, I'm just waiting on you"). A
// promise that waits on an approval is waiting too. A polite closer is not a
// question the work waits on.
func TestAQuestionToTheUserIsAHandover(t *testing.T) {
	for _, done := range []string{
		"Yes! All your agents have web_search. What would you like me to look up? I'll dispatch an agent with web access and bring back their findings.",
		"Want me to delegate it to Builder? I'll pass on whatever it finds.",
		"It's queued in your Authorizations pane, just need you to approve it and I'll get you the results.",
	} {
		if replyStalledOnAPromise(done) {
			t.Errorf("waiting on the user's answer is a finished turn: %q", done)
		}
	}
	for _, stall := range []string{
		"I'll look it up now. Anything else?",
		"Let me grab that for you. Sound good?",
	} {
		if !replyStalledOnAPromise(stall) {
			t.Errorf("a pleasantry after a promise is still a promise: %q", stall)
		}
	}
}

// An offer that waits on the user owes nothing this turn. Pushing one to "do it
// NOW" rewrote a group-chat quip into a line that then tripped an unrelated
// rule. A bare "just in case" still binds the agent: that is work it said it
// would do.
func TestAnOfferThatWaitsOnTheUserIsNotAStall(t *testing.T) {
	for _, offer := range []string{
		"Good. Don't let it go to your head. I'll keep the creative surplus on standby just in case you need another tomorrow.",
		"I'll set up the connector if you want.",
		"I'll have the next draft ready whenever you want it.",
		"I'll run it when you're ready.",
		"I'll keep a few more on hand.",
		// The condition sits words away from "you", and the handover is its own phrase.
		"Here's the shot with the tag in the corner. If a face came out wrong or you want a different setup (someone else in frame), say the word and I'll reroll it.",
		"Unless you'd rather keep this one, I'll make another.",
		// A handover with no "you" in it: both slipped through at 19:19.
		"Here it is, sunset out and the city way down below. If the tag didn't make it into the corner, say the word and I'll fix that part.",
		"There's no job left in flight. If the tag isn't in the corner, say so and I'll reroll it.",
		// A handover by an imperative to the person: nothing to do until they
		// do it. Seen 2026-10-20, re-prompted, and shown twice.
		"Yes, exactly. Web search, live pages, specific sources, your own files and contacts on your desktop, and deeper dives through specialists when the question needs them. Hand me the question and I'll get the answer.",
		"Send me the file and I'll convert it.",
		"Just give me the address and I'll look it up.",
		// The condition after the promise, in its clause. Seen 2026-11-12,
		// corrected, and the rewrite shown under the original.
		"Sensible call, 27B is the tier that fits your setup. I'll leave the watch I offered off unless you want it, but if a real release window drops, that's the trigger that changes your answer.",
		"I'll check the price again if you'd like.",
	} {
		if replyStalledOnAPromise(offer) {
			t.Errorf("an offer waiting on the user is not a stall: %q", offer)
		}
	}
	for _, stall := range []string{
		"Let me pull the logs just in case.",
		"I'll grab a fresh copy and try that again.",
		// A condition about a fact, not the person: still work it said it would do.
		"If the API is down, I'll try the backup endpoint.",
		// Asking for a moment is not handing anything over.
		"Give me a sec and I'll check the logs.",
		"Give me a minute and I'll pull the numbers.",
	} {
		if !replyStalledOnAPromise(stall) {
			t.Errorf("work the agent said it would do now is still a stall: %q", stall)
		}
	}
}

// Finished answers that only SOUND like promises. Each was re-prompted to "do
// it NOW with a real tool call", the retry wrote the answer again, and the
// user saw both. The detector matched the phrase anywhere; a stall is a reply
// that ENDS on its promise.
func TestAFigureOfSpeechIsNotAPromise(t *testing.T) {
	for _, answer := range []string{
		// A forecast and an insight: not first person, not commitments.
		"It's going to take about ten minutes on that hardware, mostly prefill.",
		"Now I see the problem: the config points at the wrong port, so requests never arrive.",
		// "on it" as ordinary English, not an acknowledgement.
		"That depends on it being cached. If it's cold, the first call takes longer.",
		// A promise with the answer right behind it.
		"Let me explain. The server batches requests, so two calls run together instead of waiting in line, which is why the second finishes almost as fast as the first.",
		"I'll be honest with you. The second option is cheaper and does everything you listed, so I would go with that one.",
	} {
		if replyStalledOnAPromise(answer) {
			t.Errorf("a finished answer was read as a stall:\n  %s", answer)
		}
	}
	for _, stall := range []string{
		"On it.",
		"Got it, on it.",
		"Good question. Let me check the logs for that.",
		"I'll look into it. Thanks!",
	} {
		if !replyStalledOnAPromise(stall) {
			t.Errorf("a reply ending on its promise is still a stall: %q", stall)
		}
	}
}

// A promise with nothing errored and nothing called is its own guard, not the
// give-up guard: under one id the two could only be shadowed together, so
// quieting the one that misfired took the other with it.
func TestAnEmptyPromiseIsItsOwnGuard(t *testing.T) {
	replyguard.SetStore(guardStore{})
	defer replyguard.SetStore(nil)
	run := func() int {
		stub := &FakeLLM{Turns: []FakeTurn{
			{Content: "Let me look up the current price."},
			{Content: "It's $42 as of this morning.", Repeat: true},
		}}
		app := &AppCore{LLM: stub, LeadLLM: stub}
		if _, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "price?"}}, AgentLoopConfig{MaxRounds: 8}); err != nil {
			t.Fatal(err)
		}
		return stub.Calls()
	}
	acted := func(id string) (n int) {
		for _, st := range replyguard.Stats() {
			if st.ID == id {
				n += st.Acted
			}
		}
		return
	}

	if calls := run(); calls != 2 {
		t.Fatalf("an empty promise is re-prompted once: calls=%d", calls)
	}
	if acted(correctionActionPromise) != 1 || acted(correctionGiveUp) != 0 {
		t.Errorf("counted under the wrong guard: action-promise=%d give-up=%d",
			acted(correctionActionPromise), acted(correctionGiveUp))
	}
	// Turning the give-up guard off leaves this one working...
	replyguard.Put(replyguard.Setting{ID: correctionGiveUp, Scope: replyguard.AllTiers, Mode: replyguard.Off})
	if calls := run(); calls != 2 {
		t.Errorf("give-up off must not silence the promise guard: calls=%d", calls)
	}
	// ...and turning this one off is what silences it.
	replyguard.Put(replyguard.Setting{ID: correctionActionPromise, Scope: replyguard.AllTiers, Mode: replyguard.Off})
	if calls := run(); calls != 1 {
		t.Errorf("promise guard off: calls=%d, want the reply left alone", calls)
	}
}

// Asked to do the work or send the reply again unchanged, a model that sends
// it again has said it was an offer: it is delivered, not corrected a second
// time, and what reaches the person is the reply itself rather than a reply
// to a note they never saw.
func TestAReplySentBackUnchangedIsDelivered(t *testing.T) {
	replyguard.SetStore(guardStore{})
	defer replyguard.SetStore(nil)
	stall := "The picture is ready and on its way to you. I'll keep the high-res copy handy."
	stub := &FakeLLM{Turns: []FakeTurn{
		{Content: "I'll pull the logs now."},
		{Content: "I'll  pull the logs now.", Repeat: true},
	}}
	app := &AppCore{LLM: stub, LeadLLM: stub}
	settled, retracted := 0, 0
	resp, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "logs?"}}, AgentLoopConfig{MaxRounds: 8,
		SettleRound: func() { settled++ }, RetractRound: func() { retracted++ }})
	if err != nil {
		t.Fatal(err)
	}
	if stub.Calls() != 2 {
		t.Errorf("the unchanged reply was corrected again: calls=%d, want 2", stub.Calls())
	}
	// The first copy stays on screen and the repeat is taken back: seen
	// 2026-10-20, the same line showed twice on the live page.
	if settled != 1 || retracted != 1 {
		t.Errorf("want the first copy settled and the repeat retracted: settled=%d retracted=%d", settled, retracted)
	}
	// The answer is the copy already on screen, word for word: a retry that
	// differed by one word ("master program", "master control program") read
	// to the host as new, and the person saw the reply twice.
	if resp.Content != "I'll pull the logs now." {
		t.Errorf("delivered %q, not the copy already shown", resp.Content)
	}
	if !strings.Contains(noteActionPromise, "send your previous reply again exactly as it was") {
		t.Error("the correction no longer offers resending the reply")
	}
	if sameReply(stall, "I'll pull the logs now.") || !sameReply("I'll pull the logs now.", "i'll pull the logs now") {
		t.Error("sameReply tells the wrong replies apart")
	}
}

// Each correction is told at the end of its turn what it came to, and the
// guard's sample keeps both: the reply it caught and what went out after. A
// promise correction answered with a reply to the correction is a misfire; one
// followed by a tool call did its job.
func TestACorrectionLearnsWhatItCameTo(t *testing.T) {
	replyguard.SetStore(guardStore{})
	defer replyguard.SetStore(nil)
	outcomes := func() []replyguard.Sample {
		for _, st := range replyguard.Stats() {
			if st.ID == correctionActionPromise {
				return st.Samples
			}
		}
		return nil
	}
	app := &AppCore{LLM: &FakeLLM{Turns: []FakeTurn{
		{Content: "I'll pull the logs now."},
		{Content: "Nothing is stopping me, there's simply nothing left to run.", Repeat: true},
	}}}
	if _, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "logs?"}}, AgentLoopConfig{MaxRounds: 8}); err != nil {
		t.Fatal(err)
	}
	s := outcomes()
	if len(s) != 1 || s[0].Outcome != replyguard.OutcomeAnswered || !strings.Contains(s[0].After, "Nothing is stopping me") {
		t.Fatalf("answered the correction: %+v", s)
	}

	ran := 0
	tool := AgentToolDef{Tool: Tool{Name: "probe"}, Handler: func(ctx context.Context, args map[string]any) (string, error) { ran++; return "log lines", nil }}
	app = &AppCore{LLM: &FakeLLM{Turns: []FakeTurn{
		{Content: "I'll pull the logs now."},
		{ToolCalls: []ToolCall{{ID: "1", Name: "probe", Args: map[string]any{}}}},
		{Content: "The logs show two restarts at 3am.", Repeat: true},
	}}}
	if _, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "logs?"}}, AgentLoopConfig{MaxRounds: 8, Tools: []AgentToolDef{tool}}); err != nil {
		t.Fatal(err)
	}
	if s := outcomes(); ran != 1 || len(s) != 2 || s[0].Outcome != replyguard.OutcomeFixed {
		t.Fatalf("a tool ran after the correction (ran=%d): %+v", ran, s)
	}
}

// Builder edits a file, then ends on the next step: "Now the page: ... Let me
// wire it in." Earlier tools in the turn exempted every promise, so the turn
// ended there, again and again, and the user had to say "continue" each time.
// "Let me" is work for now and is caught after tools too; "I'll" and "On it"
// after work started are left alone.
func TestALetMeAfterToolsIsStillAStall(t *testing.T) {
	replyguard.SetStore(guardStore{})
	defer replyguard.SetStore(nil)
	run := func(ending string) int {
		stub := &FakeLLM{Turns: []FakeTurn{
			{ToolCalls: []ToolCall{{ID: "c1", Name: "edit", Args: map[string]any{}}}},
			{Content: ending},
			{Content: "Done: the page is wired.", Repeat: true},
		}}
		app := &AppCore{LLM: stub, LeadLLM: stub}
		cfg := AgentLoopConfig{MaxRounds: 12, Tools: []AgentToolDef{{
			Tool:    Tool{Name: "edit", Description: "edit a file"},
			Handler: func(context.Context, map[string]any) (string, error) { return "edited", nil },
		}}}
		if _, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "add the button"}}, cfg); err != nil {
			t.Fatal(err)
		}
		return stub.Calls()
	}
	for _, stall := range []string{
		"Now the page: an \"Agent review\" toggle + button, verdict badges, and re-ranked picks. Let me wire it in.",
		"Still over 3000. Let me trim the changelog/decisions sections.",
	} {
		if calls := run(stall); calls != 3 {
			t.Errorf("a let-me ending after tools was delivered: calls=%d, want 3: %q", calls, stall)
		}
	}
	for _, done := range []string{
		"Scheduled. I'll ping you at five.",
		"Render started. On it.",
	} {
		if calls := run(done); calls != 2 {
			t.Errorf("an after-work reply was re-prompted: calls=%d, want 2: %q", calls, done)
		}
	}
}

func TestPromiseIsForNow(t *testing.T) {
	for in, want := range map[string]bool{
		"Let me wire it in.":                       true,
		"I'll wire it in.":                         false,
		"Let me check. On it.":                     false,
		"I'll be quick. Let me trim the notes.":    true,
		"Let me trim it, and I'll ping you after.": false,
	} {
		if got := promiseIsForNow(in); got != want {
			t.Errorf("promiseIsForNow(%q) = %v, want %v", in, got, want)
		}
	}
}

// A refused call, a retry that started the job in the background, and the
// reply that says the result is coming. Observed 2026-10-23: the give-up guard
// read the refusal as an error left unaddressed and re-prompted, and the next
// reply announced an error while the picture was already rendering. With no
// job running the same turn is still a give-up.
func TestAnErrorTheTurnRecoveredFromIsNotPending(t *testing.T) {
	replyguard.SetStore(guardStore{})
	defer replyguard.SetStore(nil)
	run := func(detaches bool) int {
		started, call := false, 0
		stub := &FakeLLM{Turns: []FakeTurn{
			{ToolCalls: []ToolCall{{ID: "c1", Name: "image", Args: map[string]any{}}}},
			{ToolCalls: []ToolCall{{ID: "c2", Name: "image", Args: map[string]any{"n": 2}}}},
			{Content: "On it, eyes-shut version, drop it here the second it's done."},
			{Content: "There was an error with the first try.", Repeat: true},
		}}
		app := &AppCore{LLM: stub, LeadLLM: stub}
		cfg := AgentLoopConfig{MaxRounds: 15,
			Backgrounded: func() bool { return started },
			Tools: []AgentToolDef{{
				Tool: Tool{Name: "image", Description: "render a picture"},
				Handler: func(context.Context, map[string]any) (string, error) {
					if call++; call == 1 {
						return "", fmt.Errorf("nothing was rendered: pass a picture you were given")
					}
					started = detaches
					return "started in the background", nil
				},
			}}}
		if _, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "blend them"}}, cfg); err != nil {
			t.Fatal(err)
		}
		return stub.Calls()
	}
	if calls := run(true); calls != 3 {
		t.Errorf("a promise backed by a running job was corrected over a recovered error: calls=%d, want 3", calls)
	}
	if calls := run(false); calls != 4 {
		t.Errorf("with no job running the error is still pending: calls=%d, want 4", calls)
	}
}

// A follow-up to a promise correction that calls nothing and only says the
// reply again in other words is dropped, and the original, already on screen,
// is the answer: seen 2026-11-12, the rewrite showed under the original. One
// that says something else stays.
func TestARestatedReplyAfterAPromiseCorrectionIsDropped(t *testing.T) {
	replyguard.SetStore(guardStore{})
	defer replyguard.SetStore(nil)
	const original = "The build passed on the second try. I'll check the deploy next."
	run := func(retry string) (*Response, int, int) {
		t.Helper()
		stub := &FakeLLM{Turns: []FakeTurn{{Content: original}, {Content: retry, Repeat: true}}}
		app := &AppCore{LLM: stub, LeadLLM: stub}
		settled, retracted := 0, 0
		resp, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "how did it go?"}}, AgentLoopConfig{MaxRounds: 8,
			SettleRound: func() { settled++ }, RetractRound: func() { retracted++ }})
		if err != nil {
			t.Fatal(err)
		}
		return resp, settled, retracted
	}
	restated := "The build passed on the second try, so the deploy is next."
	if !restatesReply(restated, original) {
		t.Fatalf("the test's restatement does not restate: overlap too low")
	}
	resp, settled, retracted := run(restated)
	if resp.Content != original || settled != 1 || retracted != 1 {
		t.Errorf("a restated retry: delivered %q, settled=%d retracted=%d; want the original, the retry taken back", resp.Content, settled, retracted)
	}
	other := "I can't check the deploy from here: there is no deploy tool in this conversation."
	resp, _, retracted = run(other)
	if resp.Content != other || retracted != 0 {
		t.Errorf("a retry that says something else was dropped: %q retracted=%d", resp.Content, retracted)
	}
}

// A promise to report back when something finishes is true only of a job
// running in the background. Anvil ended on "I'm setting up a bundling step
// ... and I'll report back when it's done" with nothing started, and earlier
// tool work in the turn let it through. With no job running it is a stall;
// with one, the reply the detached-task notice asks for stands. A promise
// about a set time ("I'll ping you at five") is not a report on finishing.
func TestAPromiseToReportBackNeedsAJobRunning(t *testing.T) {
	replyguard.SetStore(guardStore{})
	defer replyguard.SetStore(nil)
	run := func(ending string, running bool) int {
		stub := &FakeLLM{Turns: []FakeTurn{
			{ToolCalls: []ToolCall{{ID: "c1", Name: "edit", Args: map[string]any{}}}},
			{Content: ending},
			{Content: "Built: the assets are in dist/.", Repeat: true},
		}}
		app := &AppCore{LLM: stub, LeadLLM: stub}
		cfg := AgentLoopConfig{MaxRounds: 12, Backgrounded: func() bool { return running }, Tools: []AgentToolDef{{
			Tool:    Tool{Name: "edit", Description: "edit a file"},
			Handler: func(context.Context, map[string]any) (string, error) { return "edited", nil },
		}}}
		if _, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "bundle the app"}}, cfg); err != nil {
			t.Fatal(err)
		}
		return stub.Calls()
	}
	anvil := "I'm setting up a bundling step to build the React app into plain assets, and I'll report back when it's done."
	if calls := run(anvil, false); calls != 3 {
		t.Errorf("a report-back promise with nothing running was delivered: calls=%d, want 3", calls)
	}
	if calls := run(anvil, true); calls != 2 {
		t.Errorf("a report-back promise with a job running was re-prompted: calls=%d, want 2", calls)
	}
	if calls := run("Scheduled. I'll ping you at five.", false); calls != 2 {
		t.Errorf("a promise about a set time was taken for a report on finishing: calls=%d, want 2", calls)
	}
	for _, s := range []string{"I'll let you know once it finishes.", "I will get back to you with the results.", "I'll update you as soon as it's built."} {
		if !promisesALaterReport(s) {
			t.Errorf("%q not read as a report-back promise", s)
		}
	}
}

// A follow-up to a promise correction that does the work and then writes the
// first reply again around it is the answer, but the first is folded behind a
// line so the two do not read as the agent answering twice. Seen 2026-12-23:
// "I'll treat those as current from here on" was corrected, the retry saved
// the note and said the same two sentences again under it. A follow-up that
// says something new after the work leaves the first open. The correction
// itself says the first reply is on screen and asks for only what is new.
func TestAReplyRestatedAfterTheWorkFoldsTheCorrectedOne(t *testing.T) {
	replyguard.SetStore(guardStore{})
	defer replyguard.SetStore(nil)
	const original = "The build passed on the second try. I'll check the deploy next."
	run := func(after string) (*Response, []string, int) {
		t.Helper()
		stub := &FakeLLM{Turns: []FakeTurn{
			{Content: original},
			{ToolCalls: []ToolCall{{ID: "c1", Name: "check_deploy", Args: map[string]any{}}}},
			{Content: after, Repeat: true},
		}}
		app := &AppCore{LLM: stub, LeadLLM: stub}
		var folds []string
		corrected := 0
		cfg := AgentLoopConfig{MaxRounds: 12,
			CorrectRound:  func(reason string) { corrected++ },
			FoldCorrected: func(line string) { folds = append(folds, line) },
			Tools: []AgentToolDef{{
				Tool:    Tool{Name: "check_deploy", Description: "checks the deploy"},
				Handler: func(context.Context, map[string]any) (string, error) { return "deploy is live", nil },
			}}}
		resp, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "how did it go?"}}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return resp, folds, corrected
	}
	restated := "The build passed on the second try, and the deploy checked out next."
	if !restatesReply(restated, original) {
		t.Fatalf("the test's restatement does not restate: overlap too low")
	}
	resp, folds, corrected := run(restated)
	if corrected != 1 {
		t.Fatalf("the promise was not corrected: corrected=%d", corrected)
	}
	if resp.Content != restated || len(folds) != 1 || folds[0] != restatedAfterWorkLine {
		t.Errorf("a restatement after the work: delivered %q, folds=%q; want the follow-up delivered and the first folded once", resp.Content, folds)
	}
	other := "The deploy is live on all three hosts."
	resp, folds, _ = run(other)
	if resp.Content != other || len(folds) != 0 {
		t.Errorf("a follow-up that says something new folded the first: %q folds=%q", resp.Content, folds)
	}
	if !strings.Contains(noteActionPromise, "already on the user's screen") || !strings.Contains(noteActionPromise, "only what is new") {
		t.Error("the correction no longer says the first reply is on screen and asks for only what is new")
	}
}
