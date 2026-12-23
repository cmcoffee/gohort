// How the loop rations its silent re-prompts.
//
// It used to be one counter shared by every guard, which failed two ways.
// Corrections of UNRELATED kinds disarmed each other — an orphaned tool tag
// early in a turn meant a false delivery claim later went uncorrected, though
// nothing about the first says anything about the second. And a guard that
// spent the budget on the SAME problem twice simply stopped firing, so the
// content it had ruled wrong shipped anyway.
//
// Observed: the phantom-delivery guard fired 1/2, then 2/2, on one invented
// filename; the model rewrote the same claim both times; the third went to the
// user — a claim the framework had already judged false, twice.
package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core/replyguard"
	"github.com/cmcoffee/snugforge/kvlite"
)

func TestOneKindRunningOutLeavesTheOthersArmed(t *testing.T) {
	b := newCorrectionBudget()

	for i := 1; i <= maxCorrectionsPerKind; i++ {
		if !b.available(correctionPhantomDelivery) {
			t.Fatalf("attempt %d must be allowed", i)
		}
		if n := b.spend(correctionPhantomDelivery); n != i {
			t.Errorf("spend returned %d, want %d", n, i)
		}
	}
	if b.available(correctionPhantomDelivery) {
		t.Error("a third attempt on the same fault must be refused")
	}
	// The whole point: an unrelated guard is untouched.
	if !b.available(correctionOrphanedXML) {
		t.Error("an unrelated kind must still be armed")
	}
	if !b.available(correctionGiveUp) {
		t.Error("an unrelated kind must still be armed")
	}
}

func TestATurnWideCeilingStillStopsASpiral(t *testing.T) {
	// Per-kind budgets must not add up to unbounded. A turn going wrong in many
	// ways at once still has to terminate.
	b := newCorrectionBudget()
	kinds := []string{
		correctionOrphanedXML, correctionPhantomDelivery, correctionFakeToolCode,
		correctionAnnouncedCall, correctionToolMention, correctionCollapse, correctionGiveUp,
	}
	spent := 0
	for _, k := range kinds {
		for i := 0; i < maxCorrectionsPerKind; i++ {
			if !b.available(k) {
				continue
			}
			b.spend(k)
			spent++
		}
	}
	if spent != maxCorrectionsPerTurn {
		t.Errorf("spent %d corrections, want the turn ceiling of %d", spent, maxCorrectionsPerTurn)
	}
	for _, k := range kinds {
		if b.available(k) {
			t.Errorf("%s still armed past the turn ceiling", k)
		}
	}
}

func TestExhaustionBreadcrumbsExactlyOnce(t *testing.T) {
	// A guard that goes quiet without a word is indistinguishable from one that
	// never fired — the silent drop this codebase keeps paying for. But it is
	// checked every round after, so it must not repeat either.
	b := newCorrectionBudget()
	if b.exhausted(correctionGiveUp) {
		t.Error("a kind with budget left is not exhausted")
	}
	for i := 0; i < maxCorrectionsPerKind; i++ {
		b.spend(correctionGiveUp)
	}
	if !b.exhausted(correctionGiveUp) {
		t.Error("the first check after running out must report it")
	}
	for i := 0; i < 5; i++ {
		if b.exhausted(correctionGiveUp) {
			t.Fatal("exhaustion must breadcrumb once, not once per round")
		}
	}
}

func TestTheSubstitutedReplyIsTrueAndBlamesNobody(t *testing.T) {
	got := UnfulfilledDeliveryReply([]string{"the image"})

	if !strings.Contains(got, "the image") {
		t.Errorf("must name what was claimed: %q", got)
	}
	// It has to actually correct the claim, not soften it.
	if !strings.Contains(got, "nothing to send") {
		t.Errorf("must say plainly that there is no file: %q", got)
	}
	// The failure that started this whole line of work was a reply that
	// apologized for the REQUEST and asked the user to rephrase. The request
	// was fine every time.
	for _, blame := range []string{"rephrase", "try asking", "didn't understand", "could you clarify"} {
		if strings.Contains(strings.ToLower(got), blame) {
			t.Errorf("must not blame the request (%q): %q", blame, got)
		}
	}
	// A filename ref reads just as well as a noun phrase.
	if named := UnfulfilledDeliveryReply([]string{"garage.png"}); !strings.Contains(named, "garage.png") {
		t.Errorf("must name a filename ref too: %q", named)
	}
	// And it never renders an empty subject.
	if bare := UnfulfilledDeliveryReply(nil); strings.Contains(bare, "sending ,") || strings.Contains(bare, "sending .") {
		t.Errorf("no refs must still read cleanly: %q", bare)
	}
}

// A tool call written as a BRACKETED DIRECTIVE. The shape that reached a
// contact verbatim: "[CALL_FUNCTION] fetch_image: find a photo of ..." wrapped in
// seven hundred characters of narration — invented progress, second thoughts,
// "OK found a good one" — none of which had happened.

func TestABracketedCallDirectiveIsMarkupNotProse(t *testing.T) {
	// The prose scan is gated off for a long body that finished cleanly, so a
	// narrated call this size was never going to be extracted as prose. It has
	// to be recognized as markup, where length is irrelevant.
	long := "[CALL_FUNCTION] fetch_image: find a photo of Shazz Barbaric first. " +
		strings.Repeat("I'll grab his actual face from the thumbnail or wherever we found him before. ", 10)
	if !containsFakeToolCodeBlock(long) {
		t.Fatal("a bracketed call directive must be caught however long the reply is")
	}
	if got := extractFakeToolCodeName(long); got != "fetch_image" {
		t.Errorf("attempted tool name = %q, want fetch_image", got)
	}
	for _, variant := range []string{
		"[TOOL_CALL] image: make it spooky",
		"[FUNCTION_CALL]: web_search",
		"[call_function] find_image: a cat",
	} {
		if !containsFakeToolCodeBlock(variant) {
			t.Errorf("not caught: %q", variant)
		}
	}
}

func TestOrdinaryBracketsAreNotCallDirectives(t *testing.T) {
	for _, plain := range []string{
		"I'll [probably] need a minute.",
		"[ATTACH: photo.png]",
		"See section [4] of the report.",
		"[BACKGROUND TASK FINISHED] The work you started earlier is done.",
	} {
		if containsFakeToolCodeBlock(plain) {
			t.Errorf("false positive on ordinary text: %q", plain)
		}
	}
}

func TestTheDirectiveIsStrippedAndTheSentenceSurvives(t *testing.T) {
	in := "Working on it.\n[CALL_FUNCTION] fetch_image: a photo of the bridge\nI'll have that shortly."
	out := stripFakeToolCodeBlocks(in)
	if strings.Contains(out, "CALL_FUNCTION") {
		t.Errorf("the directive must not reach the user:\n%s", out)
	}
	for _, keep := range []string{"Working on it.", "I'll have that shortly."} {
		if !strings.Contains(out, keep) {
			t.Errorf("stripping took more than the directive — lost %q:\n%s", keep, out)
		}
	}
}

// The STOP verdict is a contract carried in prose, which is the shape that
// broke the paste marker.
//
// Three places build one and one place recognises it, across two packages. A
// non-match is a LEGAL outcome there — a tool result that is not a guard
// verdict is the common case — so a producer whose wording drifts does not
// fail, it just stops being recognised, and the loop starts counting guard
// verdicts as successful tool calls.
//
// This scans the source because orchestrate cannot see an unexported const and
// should not gain an exported one for a string.

// stopProducerRE finds a literal that OPENS a STOP verdict. Only a literal:
// a comment mentioning one is not a producer.
var stopProducerRE = regexp.MustCompile(`"STOP[:\s]`)

func TestEveryGuardStopUsesTheSharedPrefix(t *testing.T) {
	root := ".."
	var offenders []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			if info != nil && info.IsDir() {
				switch info.Name() {
				case ".git", "node_modules", "vendor":
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if !stopProducerRE.MatchString(line) {
				continue
			}
			// The shared const is how a producer SHOULD spell it; a literal is
			// only acceptable when it carries the exact prefix the matcher
			// looks for.
			// A comment is not a producer.
			if t := strings.TrimSpace(line); strings.HasPrefix(t, "//") || strings.HasPrefix(t, "*") {
				continue
			}
			// Acceptable two ways: built from the shared const, or spelled
			// with the exact opening the matcher anchors on.
			if strings.Contains(line, "guardStopPrefix") {
				continue
			}
			if guardStopRE.MatchString(strings.ReplaceAll(strings.Trim(strings.TrimSpace(line), "\t"), `"`, "\n")) {
				continue
			}
			offenders = append(offenders, strings.TrimSpace(path+": "+strings.TrimSpace(line)))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	for _, o := range offenders {
		if len(o) > 160 {
			o = o[:160] + "..."
		}
		t.Errorf("a STOP verdict that isGuardStopResult will not recognise:\n  %s", o)
	}
}

// And the matcher really does recognise what the producers build.
func TestTheMatcherRecognisesAProducedVerdict(t *testing.T) {
	for _, s := range []string{
		guardStopPrefix + "you have already called 'x' with these exact arguments 3 times",
		"[untrusted content follows]\n" + guardStopPrefix + "you have tried 4 different ways past an enforced limit",
		// The three the old Contains("STOP: you") scan missed.
		guardStopPrefix + "'send_email' was NOT called. It has already run 6 time(s)",
		"fence\n" + guardStopPrefix + "'x' was NOT called. Its id is \"z\", an identifier nothing produced",
		guardStopPrefix + "you've dispatched \"Comedian\" 120 times this turn",
	} {
		if !isGuardStopResult(s) {
			t.Errorf("a real verdict was not recognised: %q", s)
		}
	}
	// Ordinary output that merely mentions stopping is not a verdict.
	for _, s := range []string{
		"The deploy will STOP if the check fails.",
		"stop: you should see the log",
		// Mid-sentence, which the old Contains-anywhere scan would have taken.
		"the log said STOP: you can ignore that line",
		"",
	} {
		if isGuardStopResult(s) {
			t.Errorf("ordinary output was taken for a guard verdict: %q", s)
		}
	}
}

// The reported turn: a lead spent its whole output allowance thinking, emitted
// 133 characters and no tool call, and the loop read that as a finished turn —
// exit=respond_directly at rounds_used=1/30, twice in a row, on a promise.
//
// stop_reason said so both times. Nothing was listening: providerRefused covers
// safety reasons only, and llm_openai's finish_reason==length check requires
// content AND tool calls to both be empty, which is exactly what a truncated
// turn is not.
func TestATruncatedReplyIsNotAFinishedOne(t *testing.T) {
	for _, stop := range []string{"max_tokens", "length", "MAX_TOKENS", " length ", stopInterrupted} {
		resp := &Response{Content: "No — I said I was writing it. Doing it now.", StopReason: stop}
		if !responseWasTruncated(resp) {
			t.Errorf("stop_reason=%q did not read as truncated", stop)
		}
	}
}

// The distinction that makes it worth having: a truncated turn normally HAS
// content. A guard that fires only on an empty response misses the case that
// actually strands the user.
func TestTruncationIsDetectedWithContentPresent(t *testing.T) {
	withContent := &Response{Content: "Doing it now.", StopReason: "max_tokens"}
	if !responseWasTruncated(withContent) {
		t.Error("a truncated reply that carries a preamble was not detected")
	}
}

// A clean finish must not be re-prompted — that would spend a round and an LLM
// call on every normal turn in the system.
func TestACleanFinishIsLeftAlone(t *testing.T) {
	for _, stop := range []string{"stop", "end_turn", "tool_use", "", "pause_turn"} {
		if responseWasTruncated(&Response{Content: "Here you go.", StopReason: stop}) {
			t.Errorf("stop_reason=%q was misread as truncated", stop)
		}
	}
	if responseWasTruncated(nil) {
		t.Error("a nil response read as truncated")
	}
}

// Truncation and refusal are different terminal conditions and must not both
// claim the same response.
func TestTruncationAndRefusalDoNotOverlap(t *testing.T) {
	refusal := &Response{StopReason: "safety"}
	if responseWasTruncated(refusal) {
		t.Error("a safety stop read as truncated")
	}
	if !providerRefused(refusal) {
		t.Error("the refusal guard stopped recognizing its own case")
	}
	truncated := &Response{Content: "partial", StopReason: "max_tokens"}
	if providerRefused(truncated) {
		t.Error("a truncated reply read as a provider refusal")
	}
}

// A refusal that arrives WITH content is the provider's classifier stopping a
// reply partway. It is neither a truncation (no continuation would pass the
// same classifier) nor providerRefused's empty case (that re-runs the round on
// the worker); it is its own thing, and the loop must notice it — before this
// the fragment shipped as the answer with nothing in the turn's diagnostics.
func TestAProviderCutReplyIsNoticed(t *testing.T) {
	cut := &Response{Content: "All twelve folder rows are gone while the child", StopReason: "refusal"}
	if !providerCutReply(cut) {
		t.Error("a refusal with content must be recognized as a cut reply")
	}
	if responseWasTruncated(cut) || providerRefused(cut) {
		t.Error("a cut reply is neither a truncation nor an empty refusal")
	}
	empty := &Response{StopReason: "refusal"}
	if !providerRefused(empty) || providerCutReply(empty) {
		t.Error("an empty refusal is providerRefused's case, not a cut reply")
	}
	for _, r := range []*Response{
		{Content: "Here you go.", StopReason: "end_turn"},
		{Content: "partial", StopReason: "max_tokens"},
		{Content: "calling", StopReason: "refusal", ToolCalls: []ToolCall{{Name: "x"}}},
		nil,
	} {
		if providerCutReply(r) {
			t.Errorf("%+v misread as a provider cut", r)
		}
	}
}

// The checks that rewrite a reply share one limit per turn, whichever asks:
// on a log-bundle diagnosis the source check and the lead review each sent the
// reply back twice. The mechanical re-asks (a cut-off reply, a malformed
// call) are not rewrites and stay outside it, and an authored guard counts.
func TestATurnsReplyIsRewrittenAtMostTwice(t *testing.T) {
	b := newCorrectionBudget()
	b.spend(correctionUnsourced)
	b.spend(correctionLeadReview)
	for _, k := range []string{correctionUnsourced, correctionLeadReview, correctionUnkeptClaim, correctionUngrounded, "authored:no-hedging"} {
		if b.available(k) {
			t.Errorf("%s may rewrite a reply already rewritten twice", k)
		}
	}
	if !b.available(correctionTruncated) || !b.available(correctionMalformedCall) {
		t.Error("a mechanical re-ask was blocked by the rewrite limit")
	}
	if !b.exhausted(correctionUnkeptClaim) {
		t.Error("a check stopped by the limit does not say so")
	}
	g := newCorrectionBudget()
	g.spend("authored:no-hedging")
	g.spend(correctionTruncated)
	if !g.available(correctionUnsourced) {
		t.Error("a mechanical re-ask used up a rewrite")
	}
}

// silentTool stands in for tools/silent's stay_silent, which core cannot
// import: it marks the turn's session silenced with the reason given.
func silentTool() AgentToolDef {
	return AgentToolDef{
		Tool: Tool{Name: "stay_silent", Description: "Say nothing this turn.", Parameters: map[string]ToolParam{"reason": {Type: "string"}}},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			if sess := ToolSessionFromContext(ctx); sess != nil {
				sess.Silenced = true
				sess.SilencedReason, _ = args["reason"].(string)
				sess.SilencedLastWord, _ = args["last_word"].(bool)
			}
			return "Silence acknowledged.", nil
		},
	}
}

func runSilence(t *testing.T, sess *ToolSession, turns ...FakeTurn) (*Response, *FakeLLM, []string) {
	t.Helper()
	stub := &FakeLLM{Turns: turns}
	var diags []string
	resp, _, err := (&AppCore{LLM: stub}).RunAgentLoop(sess.ContextWithSession(context.Background()),
		[]Message{{Role: "user", Content: "How are you doing"}}, AgentLoopConfig{
			MaxRounds: 4, Tools: []AgentToolDef{silentTool()},
			OnDiag: func(kind, detail string) { diags = append(diags, kind) },
		})
	if err != nil {
		t.Fatal(err)
	}
	return resp, stub, diags
}

func quiet(id string) []ToolCall {
	return []ToolCall{{ID: id, Name: "stay_silent", Args: map[string]any{"reason": "a greeting, answered inline above"}}}
}

// A person waiting in their chat gets the reply the model wrote beside a
// silence: it read stay_silent as "I have answered, end the turn", and the
// loop blanked the reply it had just written.
func TestASilenceBesideAReplySendsTheReplyToAPersonWaiting(t *testing.T) {
	sess := &ToolSession{PersonWaiting: true}
	resp, stub, diags := runSilence(t, sess, FakeTurn{Content: "Doing well, thanks for asking!", ToolCalls: quiet("q1")})
	if resp == nil || resp.Content != "Doing well, thanks for asking!" {
		t.Fatalf("the reply was not sent: %+v", resp)
	}
	if sess.Silenced || sess.SilencedReason != "" || stub.Calls() != 1 {
		t.Errorf("silenced=%v reason=%q calls=%d", sess.Silenced, sess.SilencedReason, stub.Calls())
	}
	if len(diags) != 1 || diags[0] != "silence-kept-reply" {
		t.Errorf("breadcrumbs: %v", diags)
	}
}

// A silence with no reply and nothing made would leave a person waiting with
// nothing: it is sent back and the model answers on the next round.
func TestASilenceThatDeliversNothingIsSentBackToTheModel(t *testing.T) {
	sess := &ToolSession{PersonWaiting: true}
	resp, stub, diags := runSilence(t, sess, FakeTurn{ToolCalls: quiet("q1")}, FakeTurn{Content: "I'm doing well. You?"})
	if resp == nil || resp.Content != "I'm doing well. You?" || stub.Calls() != 2 {
		t.Fatalf("calls=%d resp=%+v", stub.Calls(), resp)
	}
	if sess.Silenced {
		t.Error("the turn was left silenced")
	}
	var told bool
	for _, m := range stub.Sent(1) {
		for _, r := range m.ToolResults {
			if r.ID == "q1" && r.IsError && strings.Contains(r.Content, "the person is waiting for your reply") {
				told = true
			}
		}
	}
	if !told {
		t.Error("the model was not told why its silence came back")
	}
	if len(diags) != 1 || diags[0] != "silence-sent-back" {
		t.Errorf("breadcrumbs: %v", diags)
	}
}

// Where nobody waits (a room, a fire, a dispatch) a silence still blanks what
// was written beside it, and one whose reply is a picture stands.
func TestASilenceStandsWhereNobodyWaitsOrAPictureIsTheReply(t *testing.T) {
	room := &ToolSession{}
	resp, _, diags := runSilence(t, room, FakeTurn{Content: "They were talking to someone else.", ToolCalls: quiet("q1")})
	if resp == nil || resp.Content != "" || !room.Silenced || len(diags) != 0 {
		t.Errorf("a room's silence: content=%q silenced=%v diags=%v", resp.Content, room.Silenced, diags)
	}
	pic := &ToolSession{PersonWaiting: true, Images: []string{"aGk="}}
	_, stub, diags := runSilence(t, pic, FakeTurn{ToolCalls: quiet("q1")})
	if !pic.Silenced || stub.Calls() != 1 || len(diags) != 0 {
		t.Errorf("a picture as the reply: silenced=%v calls=%d diags=%v", pic.Silenced, stub.Calls(), diags)
	}
}

// A check set to Ask puts its finding to the agent before correcting. The
// agent agrees and is corrected; cites a result the record holds and its reply
// stands; cites one it does not hold and is corrected. Set to Correct, nobody
// is asked. Asked or not, a reply that is corrected is struck as before.
func TestACheckSetToAskHearsTheAgentFirst(t *testing.T) {
	replyguard.SetStore(guardStore{})
	defer replyguard.SetStore(nil)
	sent := "Sent to the team: message id 4471 delivered at 09:12"
	history := []Message{
		{Role: "user", Content: "email the summary to the team"},
		{Role: "assistant", ToolCalls: []ToolCall{{Name: "send_email"}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "1", Content: sent}}},
		{Role: "user", Content: "did it go?"},
	}
	type outcome struct {
		resp         *Response
		stub         *FakeLLM
		h            *correctionHooks
		asked, acted []string
	}
	run := func(answer string) outcome {
		var o outcome
		turns := []FakeTurn{{Content: "I emailed the summary to the team."}}
		if answer != "" {
			turns = append(turns, FakeTurn{Content: answer})
		}
		turns = append(turns, FakeTurn{Content: "I have not sent it.", Repeat: true})
		o.stub = &FakeLLM{Turns: turns}
		o.h = &correctionHooks{}
		judged := 0
		app := &AppCore{LLM: o.stub, LeadLLM: o.stub}
		resp, _, err := app.RunAgentLoop(context.Background(), append([]Message{}, history...), o.h.wire(AgentLoopConfig{
			MaxRounds: 6,
			TurnClaimJudge: func(ev TurnClaimEvidence) (TurnClaimVerdict, bool) {
				judged++
				if judged > 1 {
					return TurnClaimVerdict{}, true
				}
				return TurnClaimVerdict{Unkept: true, Claim: "I emailed the summary to the team.", Why: "no email was sent this turn.",
					Asked: func(out, ans string) { o.asked = append(o.asked, out) },
					Acted: func(kind string) { o.acted = append(o.acted, kind) }}, true
			},
		}))
		if err != nil {
			t.Fatal(err)
		}
		o.resp = resp
		return o
	}
	correction := func(o outcome) string {
		for _, m := range o.stub.LastSent() {
			if m.Role == "user" && strings.Contains(m.Content, "did not happen") {
				return m.Content
			}
		}
		return ""
	}

	// Correct, the default: struck at once, nobody asked.
	o := run("")
	if o.stub.Calls() != 2 || len(o.h.struck) != 1 || len(o.asked) != 0 {
		t.Fatalf("Correct asks nobody: calls %d struck %v asked %v", o.stub.Calls(), o.h.struck, o.asked)
	}

	if err := replyguard.Put(replyguard.Setting{ID: correctionUnkeptClaim, Scope: replyguard.AllTiers, OnTrip: replyguard.TripAsk}); err != nil {
		t.Fatal(err)
	}

	// It cites a result the record holds: the reply stands, unstruck.
	o = run("EVIDENCE: send_email | message id 4471 delivered")
	if len(o.h.struck) != 0 || len(o.h.labels) != 0 || o.resp == nil || o.resp.Content != "I emailed the summary to the team." {
		t.Errorf("a reply backed by the record must stand: struck %v labels %v reply %+v", o.h.struck, o.h.labels, o.resp)
	}
	if o.stub.Calls() != 2 || !o.h.sawDiag("unkept-claim-disputed") {
		t.Errorf("one ask and no rewrite: calls %d diags %v", o.stub.Calls(), o.h.diags)
	}
	if len(o.asked) != 1 || o.asked[0] != replyguard.AskStood || len(o.acted) != 1 || o.acted[0] != "unkept-claim-disputed" {
		t.Errorf("the record must hear it stood: asked %v acted %v", o.asked, o.acted)
	}
	// The question went to the model on the turn's own history, and joined
	// none of it.
	if q := o.stub.Sent(1); len(q) == 0 || !strings.Contains(q[len(q)-1].Content, "Were you mistaken?") {
		t.Errorf("the ask did not carry the question: %+v", q)
	}

	// It agrees: corrected, and the correction opens with its own answer.
	o = run("MISTAKEN")
	if len(o.h.struck) != 1 || len(o.asked) != 1 || o.asked[0] != replyguard.AskAgreed {
		t.Errorf("an agent that agrees is corrected: struck %v asked %v", o.h.struck, o.asked)
	}
	if c := correction(o); !strings.HasPrefix(strings.TrimPrefix(c, frameworkNoticeTag), "Asked, you said you were mistaken.") {
		t.Errorf("the correction should follow from its answer: %q", c)
	}
	if strings.Contains(strings.Join(contents(o.stub.LastSent()), "\n"), "Were you mistaken?") {
		t.Error("the question joined the history")
	}

	// It cites words no result holds, or answers neither way: corrected.
	for _, answer := range []string{"EVIDENCE: send_email | the email was sent successfully to everyone", "Yes, I am sure I sent it.", "EVIDENCE: send_email | 4471"} {
		o = run(answer)
		if len(o.h.struck) != 1 || len(o.asked) != 1 || o.asked[0] != replyguard.AskUnbacked || o.h.sawDiag("unkept-claim-disputed") {
			t.Errorf("%q must not stand: struck %v asked %v diags %v", answer, o.h.struck, o.asked, o.h.diags)
		}
		if c := correction(o); !strings.Contains(c, "Asked, you disputed it, but") {
			t.Errorf("%q: the correction should say why the dispute failed: %q", answer, c)
		}
	}

	var st replyguard.Stat
	for _, s := range replyguard.Stats() {
		if s.ID == correctionUnkeptClaim {
			st = s
		}
	}
	if st.Agreed != 1 || st.Stood != 1 || st.Unbacked != 3 {
		t.Errorf("the guard's tally of asks: agreed %d stood %d unbacked %d", st.Agreed, st.Stood, st.Unbacked)
	}
}

func contents(ms []Message) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.Content)
	}
	return out
}

func TestReadingTheAgentsAnswer(t *testing.T) {
	for in, want := range map[string][3]string{
		"MISTAKEN":      {"", "", "mistaken"},
		"**Mistaken.**": {"", "", "mistaken"},
		"EVIDENCE: send_email | \"id 4471 delivered\"": {"send_email", "id 4471 delivered", "evidence"},
		"Evidence: id 4471 delivered":                  {"", "id 4471 delivered", "evidence"},
		"I think so.\nEVIDENCE: a | b c":               {"a", "b c", "evidence"},
		"Yes it happened":                              {"", "", ""},
	} {
		tool, quote, verb := readClaimAnswer(in)
		if [3]string{tool, quote, verb} != want {
			t.Errorf("%q: got %q %q %q, want %v", in, tool, quote, verb, want)
		}
	}
}

// mentionTool is a tool with a required argument, named in prose by the
// replies below.
func mentionTool() AgentToolDef {
	return AgentToolDef{
		Tool:    Tool{Name: "fetch_url", Description: "Fetch a page.", Parameters: map[string]ToolParam{"url": {Type: "string"}}},
		Handler: func(ctx context.Context, args map[string]any) (string, error) { return "page", nil },
	}
}

func runMention(t *testing.T, history []Message, turns ...FakeTurn) (*FakeLLM, []string) {
	t.Helper()
	stub := &FakeLLM{Turns: turns}
	var diags []string
	_, _, err := (&AppCore{LLM: stub}).RunAgentLoop(context.Background(), history, AgentLoopConfig{
		MaxRounds: 4, Tools: []AgentToolDef{mentionTool()},
		OnDiag: func(kind, detail string) { diags = append(diags, kind) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return stub, diags
}

// A reply naming a tool that ran earlier in the conversation describes that
// work: it is left alone. Corrected, the retry answered the correction's
// note ("Nothing new ran for that one"), which the person never saw.
func TestAToolThatRanBeforeNamedInAReplyIsLeftAlone(t *testing.T) {
	history := []Message{
		{Role: "user", Content: "how bad could the flood advisory get?"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: "fetch_url", Args: map[string]any{"url": "https://example.com/tides"}}}},
		{Role: "user", ToolResults: []ToolResult{{ID: "c1", Content: "tides"}}},
		{Role: "assistant", Content: "Thursday morning's high is the one to watch."},
		{Role: "user", Content: "I think both my GPUs are earning their keep now"},
	}
	stub, diags := runMention(t, history, FakeTurn{Content: "Sure, though tonight's weather work was mostly fetch_url, not inference: the big card read the pages and wrote them back."})
	if stub.Calls() != 1 || slices.Contains(diags, "tool-mention-corrected") {
		t.Errorf("a reply describing earlier fetch_url work was corrected: %d call(s), %v", stub.Calls(), diags)
	}
}

// A tool named as a step about to be taken is still a missed call, even when
// it ran before; the retry is told the person cannot see the note, so it
// answers their message and not the note.
func TestALeadInToAToolStillGetsCorrected(t *testing.T) {
	for name, history := range map[string][]Message{
		"never ran": {{Role: "user", Content: "what does the tide page say?"}},
		"ran before": {
			{Role: "user", Content: "check the tides"},
			{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: "fetch_url", Args: map[string]any{"url": "https://example.com/tides"}}}},
			{Role: "user", ToolResults: []ToolResult{{ID: "c1", Content: "tides"}}},
			{Role: "assistant", Content: "High at 9:27."},
			{Role: "user", Content: "and the surf?"},
		},
	} {
		stub, diags := runMention(t, history, FakeTurn{Content: "Let me fetch_url the surf report."}, FakeTurn{Content: "Surf is 15 to 25 feet."})
		if !slices.Contains(diags, "tool-mention-corrected") || stub.Calls() != 2 {
			t.Errorf("%s: a lead-in to fetch_url was not corrected: %d call(s), %v", name, stub.Calls(), diags)
			continue
		}
		if p := stub.Prompt(1); !strings.Contains(p, "they cannot see it, so do not mention it") {
			t.Errorf("%s: the retry is not told the person cannot see the note", name)
		}
	}
}

func TestLeadsIntoTool(t *testing.T) {
	for content, want := range map[string]bool{
		"Let me fetch_url the surf report.":                            true,
		"I'll run fetch_url on that page now.":                         true,
		"Checking the page with fetch_url":                             true,
		"Next step: fetch_url:":                                        true,
		"Tonight's work was mostly fetch_url, not inference.":          false,
		"The fetch_url call earlier got the tide table, so we're set.": false,
	} {
		if got := leadsIntoTool(content, "fetch_url"); got != want {
			t.Errorf("leadsIntoTool(%q) = %v, want %v", content, got, want)
		}
	}
}

// A run that ends with a reply is counted against the tier and model that
// wrote it, so a guard's firings can be read per run on each model.
func TestAFinishedRunIsCountedForItsModel(t *testing.T) {
	replyguard.SetStore(&DBase{Store: kvlite.MemStore()})
	defer replyguard.SetStore(nil)
	lr := &loopRun{}
	lr.exit(&Response{Content: "done", Tier: WORKER, Model: "model-a"}, nil, nil)
	lr.exit(&Response{Content: "done", Tier: LEAD, Model: "model-l"}, nil, nil)
	lr.exit(&Response{Content: "failed", Tier: WORKER, Model: "model-a"}, nil, errors.New("down"))
	if replyguard.CurrentModel(replyguard.Worker) != "model-a" || replyguard.CurrentModel(replyguard.Lead) != "model-l" {
		t.Fatalf("runs did not note their models: worker %q lead %q", replyguard.CurrentModel(replyguard.Worker), replyguard.CurrentModel(replyguard.Lead))
	}
	lr.exit(&Response{Content: "done", Tier: WORKER, Model: "model-b"}, nil, nil)
	old, cur, ok := replyguard.ModelChangeOn(replyguard.Worker)
	if !ok || old.Turns != 1 || cur.Turns != 1 {
		t.Errorf("a failed run was counted, or a finished one missed: old %+v cur %+v", old, cur)
	}
}

// runSilenceOn is runSilence answering msg.
func runSilenceOn(t *testing.T, sess *ToolSession, msg string, turns ...FakeTurn) (*Response, *FakeLLM, []string) {
	t.Helper()
	stub := &FakeLLM{Turns: turns}
	var diags []string
	resp, _, err := (&AppCore{LLM: stub}).RunAgentLoop(sess.ContextWithSession(context.Background()),
		[]Message{{Role: "assistant", Content: "Merry Christmas, Sam!"}, {Role: "user", Content: msg}}, AgentLoopConfig{
			MaxRounds: 4, Tools: []AgentToolDef{silentTool()},
			OnDiag: func(kind, detail string) { diags = append(diags, kind) },
		})
	if err != nil {
		t.Fatal(err)
	}
	return resp, stub, diags
}

// A person waiting who only returns a goodbye or wish already given can be
// left the last word: a silence marked last_word stands on a short message
// that asks nothing, with a breadcrumb. Marked so on a message that asks
// something or says more, or not marked at all, it is sent back as before.
func TestTheLastWordOfAGoodbyeCanGoUnanswered(t *testing.T) {
	lastWord := func(id string) []ToolCall {
		return []ToolCall{{ID: id, Name: "stay_silent", Args: map[string]any{"reason": "they returned the wish", "last_word": true}}}
	}
	for _, msg := range []string{"Merry Christmas to you too, Max!", "Merry Xmas, Sam. You too.", "thanks, you too"} {
		sess := &ToolSession{PersonWaiting: true}
		resp, stub, diags := runSilenceOn(t, sess, msg, FakeTurn{ToolCalls: lastWord("q1")}, FakeTurn{Content: "And to you!"})
		if !sess.Silenced || stub.Calls() != 1 || resp.Content != "" || len(diags) != 1 || diags[0] != "silence-last-word" {
			t.Errorf("%q: silenced=%v calls=%d content=%q diags=%v", msg, sess.Silenced, stub.Calls(), resp.Content, diags)
		}
	}
	for _, msg := range []string{"You too! Are we still on for Friday?", "Merry Christmas! I also wanted to ask you about the order that was late last week and whether it shipped"} {
		sess := &ToolSession{PersonWaiting: true}
		resp, stub, diags := runSilenceOn(t, sess, msg, FakeTurn{ToolCalls: lastWord("q1")}, FakeTurn{Content: "Yes, Friday stands."})
		if sess.Silenced || stub.Calls() != 2 || resp.Content != "Yes, Friday stands." || len(diags) != 1 || diags[0] != "silence-sent-back" {
			t.Errorf("%q: silenced=%v calls=%d content=%q diags=%v", msg, sess.Silenced, stub.Calls(), resp.Content, diags)
		}
	}
	unmarked := &ToolSession{PersonWaiting: true}
	if _, stub, _ := runSilenceOn(t, unmarked, "You too!", FakeTurn{ToolCalls: quiet("q1")}, FakeTurn{Content: "Thanks!"}); unmarked.Silenced || stub.Calls() != 2 {
		t.Errorf("a silence not marked last_word stood: calls=%d", stub.Calls())
	}
}

func TestWhatCanOnlyCloseAnExchange(t *testing.T) {
	for msg, want := range map[string]bool{
		"You too!": true, "Merry Xmas, Sam. You too.": true, "": false, "   ": false,
		"You too? Wait, what did you mean": false, "それはどう？": false,
		"one two three four five six seven eight nine ten eleven twelve":          true,
		"one two three four five six seven eight nine ten eleven twelve thirteen": false,
		strings.Repeat("a", 81): false,
	} {
		if got := closesAnExchange(msg); got != want {
			t.Errorf("%q: %v, want %v", msg, got, want)
		}
	}
}
