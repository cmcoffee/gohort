package core

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/cmcoffee/snugforge/kvlite"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Thinking was honoured by llama.cpp, ollama and Gemini and silently dropped on
// every Claude path — direct Anthropic and both Bedrock modes. A route stage set
// to "lead (thinking)", a per-route budget and a per-agent budget all applied
// perfectly and produced a request with no thinking in it. The control said one
// thing and the model did another, on the tier where reasoning was most wanted.

func thinkOn(budget int) ChatConfig {
	on := true
	cfg := ChatConfig{Think: &on}
	if budget > 0 {
		cfg.ThinkBudget = &budget
	}
	return cfg
}

// TestNoThinkingUnlessAsked — a call that does not ask about thinking sends
// nothing, so it is byte-identical and no bill moves by surprise. A call that
// asks for thinking OFF sends the off-switch: leaving it out runs adaptive
// thinking on the newer models, which spent a short check's whole allowance
// and returned no text.
func TestNoThinkingUnlessAsked(t *testing.T) {
	blk, out, max := anthThinkingFor(ChatConfig{}, 8192)
	if blk != nil || out != nil || max != 8192 {
		t.Errorf("unset: sent %+v %+v, max %d; want nothing", blk, out, max)
	}
	off := false
	blk, out, max = anthThinkingFor(ChatConfig{Model: "claude-test-off-default", Think: &off}, 8192)
	if blk == nil || blk.Type != "disabled" || out != nil || max != 8192 {
		t.Errorf("off: sent %+v %+v, max %d; want thinking disabled", blk, out, max)
	}
}

// A model that refuses thinking "disabled" is believed about the off-switch
// it names, however the refusal is worded: the API's words and Bedrock's both
// name between_tools for Sonnet 5.5, with room to answer (a 600-token check
// came back empty on it); Opus 5.5 cannot turn thinking off and gets no
// setting, low effort and room to answer. A refusal that names no
// switch, or of the next step down, ends at sending nothing, the model's own
// default. Only a 400 naming what was sent counts, and none of it marks the
// model as wanting adaptive thinking when asked to think.
func TestTheThinkingOffSwitchIsLearned(t *testing.T) {
	off := false
	refuse := func(model, msg string) error {
		return noteIfAdaptiveThinking(model, &APIError{Provider: "bedrock-runtime", StatusCode: 400, Message: msg})
	}
	sent := func(model string, max int) (*anthThinking, *anthOutputConfig, int) {
		return anthThinkingFor(ChatConfig{Model: model, Think: &off}, max)
	}
	for name, msg := range map[string]string{
		"api":     `"thinking.type.disabled" is not supported for this model. Use "thinking.type.between_tools" for the lowest thinking setting, or "thinking.type.adaptive" and "output_config.effort" to control thinking behavior.`,
		"bedrock": `To turn thinking off on this model, send "thinking": {"type": "between_tools"} instead of {"type": "disabled"}. The model does not think before responding. The short updates it writes between tool calls come back as thinking blocks.`,
	} {
		model := "claude-test-sonnet-off-" + name
		if err := refuse(model, msg); !refusedThinkingOff(err) {
			t.Errorf("%s: the refusal is not marked for a retry: %v", name, err)
		}
		if blk, out, max := sent(model, 300); blk == nil || blk.Type != "between_tools" || out != nil || max != anthThinkOffFloor {
			t.Errorf("%s: sent %+v %+v, max %d; want between_tools, max %d", name, blk, out, max, anthThinkOffFloor)
		}
		if _, _, max := sent(model, 20000); max != 20000 {
			t.Errorf("%s: a larger allowance was cut to %d", name, max)
		}
		if thinkingStyleFor(model) != anthThinkAdaptive {
			t.Errorf("%s: an off-switch refusal moved the thinking shape", name)
		}
	}
	opus := "claude-test-opus-off"
	refuse(opus, `"thinking.type.disabled" is not supported for this model. Use "thinking.type.adaptive" and "output_config.effort" to control thinking behavior.`)
	if blk, out, max := sent(opus, 300); blk != nil || out == nil || out.Effort != "low" || max != anthThinkOffFloor {
		t.Errorf("opus: sent %+v %+v, max %d; want no setting, low effort, max %d", blk, out, max, anthThinkOffFloor)
	}
	// Low effort refused too: nothing, as before any of this.
	refuse(opus, `output_config.effort is not supported for this model`)
	if blk, out, max := sent(opus, 300); blk != nil || out != nil || max != 300 {
		t.Errorf("opus after low effort was refused: sent %+v %+v, max %d; want nothing", blk, out, max)
	}
	// A refusal of disabled that names no switch: nothing.
	odd := "claude-test-odd-off"
	refuse(odd, `thinking type disabled is unavailable here`)
	if blk, out, _ := sent(odd, 300); blk != nil || out != nil {
		t.Errorf("odd: sent %+v %+v; want nothing", blk, out)
	}
	// Not a refusal of what was sent: a thinking-ON refusal, another status.
	plain := "claude-test-plain"
	if err := refuse(plain, `"thinking.type.enabled" is not supported for this model. Use "thinking.type.adaptive"`); refusedThinkingOff(err) || thinkingOffFor(plain) != anthOffDisabled {
		t.Error("a thinking-on refusal moved the off-switch")
	}
	if err := noteIfAdaptiveThinking(plain, &APIError{StatusCode: 500, Message: "thinking disabled internal error"}); refusedThinkingOff(err) {
		t.Error("a 500 moved the off-switch")
	}
}

// TestAskingForThinkingSendsIt — adaptive thinking with an effort level, the
// shape every current model takes. A model on the budget gets the framework's
// own default budget when none is named, so a Claude call and a llama.cpp call
// asked for the same thing get the same thing.
func TestAskingForThinkingSendsIt(t *testing.T) {
	adaptTestDB(t)
	blk, out, _ := anthThinkingFor(thinkOn(0), 32000)
	if blk == nil || blk.Type != "adaptive" || out == nil || out.Effort == "" {
		t.Fatalf("asking for thinking: sent %+v %+v; want adaptive with an effort", blk, out)
	}
	const older = "claude-test-takes-a-budget"
	setAdaptedStep(older, fieldThinkingShape, anthThinkBudgeted, nil)
	cfg := thinkOn(0)
	cfg.Model = older
	blk, _, _ = anthThinkingFor(cfg, 32000)
	if blk == nil || blk.Type != "enabled" {
		t.Fatalf("a model on the budget: sent %+v; want enabled", blk)
	}
	if blk.BudgetTokens != anthDefaultThinkBudget {
		t.Errorf("budget = %d, want the framework default %d", blk.BudgetTokens, anthDefaultThinkBudget)
	}
	cfg = thinkOn(12000)
	cfg.Model = older
	if blk, _, _ := anthThinkingFor(cfg, 32000); blk.BudgetTokens != 12000 {
		t.Errorf("an explicit budget was not honoured: %d", blk.BudgetTokens)
	}
}

// Adaptive goes first, so a current model is never refused for the budget. An
// older model's refusal of adaptive (its thinking type, or the effort that
// goes with it) moves it to the budget and the call is retried; a model on the
// budget that refuses it ("use thinking.type.adaptive") goes back. A
// refusal pointing TO adaptive never reads as a refusal OF it.
func TestAdaptiveThinkingGoesFirstAndABudgetIsLearned(t *testing.T) {
	adaptTestDB(t)
	refuse := func(model, msg string) error {
		return noteIfAdaptiveThinking(model, &APIError{Provider: "anthropic", StatusCode: 400, Message: msg})
	}
	const fresh = "claude-test-current"
	if thinkingStyleFor(fresh) != anthThinkAdaptive {
		t.Fatalf("a model never seen: %q, want adaptive first", thinkingStyleFor(fresh))
	}
	for name, msg := range map[string]string{
		"type":   `thinking.type: Input tag 'adaptive' found using 'type' does not match any of the expected tags: 'disabled', 'enabled'`,
		"effort": `output_config: Extra inputs are not permitted`,
	} {
		model := "claude-test-older-" + name
		if field, moved := adaptedField(refuse(model, msg)); !moved || field != fieldThinkingShape {
			t.Errorf("%s: the refusal of adaptive is not marked for a retry on the shape: %q %v", name, field, moved)
		}
		if got := thinkingStyleFor(model); got != anthThinkBudgeted {
			t.Errorf("%s: shape %q, want the budget", name, got)
		}
	}
	back := "claude-test-older-type"
	if _, moved := adaptedField(refuse(back, `"thinking.type.enabled" is not supported for this model. Use "thinking.type.adaptive" and "output_config.effort" to control thinking behavior.`)); !moved || thinkingStyleFor(back) != anthThinkAdaptive {
		t.Errorf("a model on the budget that refused it: shape %q, moved %v; want adaptive", thinkingStyleFor(back), moved)
	}
	if _, moved := adaptedField(refuse(fresh, `"thinking.type.enabled" is not supported for this model. Use "thinking.type.adaptive"`)); moved || thinkingStyleFor(fresh) != anthThinkAdaptive {
		t.Error("a refusal of the budget, which adaptive never sends, moved a model on adaptive")
	}
	if isAdaptiveThinkingRefusedErr(errors.New(`thinking.type.enabled is not supported for this model. Use thinking.type.adaptive and output_config.effort`)) {
		t.Error("a refusal pointing to adaptive read as a refusal of it")
	}
}

// A stored step that is now the field's first records nothing (adaptive, for
// a model learned when the budget went first): it is dropped as the store
// loads, so its row leaves the admin's list.
func TestAStoredStepThatIsNowTheDefaultIsDropped(t *testing.T) {
	adaptTestDB(t)
	RootDB.Set(adaptTable, adaptKey(fieldThinkingShape, "claude-test-was-learned"), RequestAdaptation{
		Field: fieldThinkingShape, Subject: "claude-test-was-learned", Step: anthThinkAdaptive, Since: time.Now()})
	reloadAdaptations()
	adaptEnsure()
	adaptState.RLock()
	_, kept := adaptState.steps[fieldThinkingShape]["claude-test-was-learned"]
	adaptState.RUnlock()
	var a RequestAdaptation
	if kept || RootDB.Get(adaptTable, adaptKey(fieldThinkingShape, "claude-test-was-learned"), &a) {
		t.Error("a stored step equal to the default was kept")
	}
}

// TestMaxTokensMakesRoomForAnAnswer — max_tokens and the thinking budget share
// one output allowance. A ceiling at or below the budget is rejected outright,
// and one only slightly above it spends the whole turn thinking and returns
// nothing, which reads as the model having failed.
func TestMaxTokensMakesRoomForAnAnswer(t *testing.T) {
	adaptTestDB(t)
	// A model on the budget: adaptive has no budget to make room for.
	const older = "claude-test-budget-room"
	setAdaptedStep(older, fieldThinkingShape, anthThinkBudgeted, nil)
	on := func(budget int) ChatConfig { c := thinkOn(budget); c.Model = older; return c }
	// The default ceiling is BELOW a large budget — the case that would 400.
	blk, _, max := anthThinkingFor(on(16000), anthDefaultMaxTokens)
	if max <= blk.BudgetTokens {
		t.Fatalf("max_tokens %d does not exceed the budget %d — the request is rejected outright",
			max, blk.BudgetTokens)
	}
	if max != blk.BudgetTokens+anthThinkAnswerHeadroom {
		t.Errorf("max_tokens = %d, want budget + headroom", max)
	}
	// A caller whose ceiling is already generous keeps it.
	if _, _, max := anthThinkingFor(on(4096), 64000); max != 64000 {
		t.Errorf("a generous ceiling was lowered to %d", max)
	}
}

// TestTheBlockSerializesAsTheAPIExpects — the field names are the contract, and
// a typo here is a silently-ignored parameter rather than an error.
func TestTheBlockSerializesAsTheAPIExpects(t *testing.T) {
	b, err := json.Marshal(anthRequest{Model: "m", MaxTokens: 8192,
		Thinking: &anthThinking{Type: "enabled", BudgetTokens: 4096}})
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	if !strings.Contains(got, `"thinking":{"type":"enabled","budget_tokens":4096}`) {
		t.Errorf("thinking did not serialize as the API expects: %s", got)
	}
	// Absent, not null, when off — an explicit null is a different request.
	b, _ = json.Marshal(anthRequest{Model: "m", MaxTokens: 8192})
	if strings.Contains(string(b), "thinking") {
		t.Errorf("a non-thinking request still mentions thinking: %s", b)
	}
}

// TestInvokeModelCarriesItToo — Bedrock's legacy endpoint takes the Messages
// body verbatim, and it is the mode this deployment uses. Leaving it out would
// have fixed the two paths nobody here is on.
func TestInvokeModelCarriesItToo(t *testing.T) {
	b, err := json.Marshal(bedrockInvokeRequest{
		AnthropicVersion: "x", MaxTokens: 8192,
		Thinking: &anthThinking{Type: "enabled", BudgetTokens: 4096},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"budget_tokens":4096`) {
		t.Errorf("InvokeModel does not carry the thinking budget: %s", b)
	}
	b, _ = json.Marshal(bedrockInvokeRequest{AnthropicVersion: "x", MaxTokens: 8192})
	if strings.Contains(string(b), "thinking") {
		t.Errorf("a non-thinking InvokeModel request mentions thinking: %s", b)
	}
}

// --- the two shapes ----------------------------------------------------------

// Claude has two thinking APIs. Older models take a token budget; newer ones
// reject that outright — "thinking.type.enabled is not supported for this
// model. Use thinking.type.adaptive and output_config.effort" — and decide
// their own depth from an effort level.

func clearAdaptive(t *testing.T) {
	t.Helper()
	forgetAdaptations(fieldThinkingShape)
}

// TestTheProviderIsBelievedAboutItsOwnShape — which shape a model wants is not
// derivable from its id in a way that keeps working: Bedrock ids move
// constantly and a hardcoded list fails closed on everything released after it
// was written. So it is asked, once.
func TestTheProviderIsBelievedAboutItsOwnShape(t *testing.T) {
	clearAdaptive(t)
	cfg := thinkOn(4096)
	cfg.Model = "us.anthropic.claude-opus-4-8"

	// The first attempt is adaptive, the shape every current model takes.
	blk, out, _ := anthThinkingFor(cfg, 32000)
	if blk.Type != anthThinkAdaptive {
		t.Fatalf("the first attempt should use the adaptive shape, got %+v / %+v", blk, out)
	}
	if out == nil || out.Effort == "" {
		t.Error("adaptive thinking carries no effort — the model has no dial at all then")
	}
	// A budget is meaningless in the adaptive shape and must not be sent.
	if blk.BudgetTokens != 0 {
		t.Errorf("a token budget rode along with adaptive thinking: %d", blk.BudgetTokens)
	}
	// An older model that refuses adaptive is believed, and sent the budget.
	older := thinkOn(4096)
	older.Model = "anthropic.claude-3-5-sonnet"
	noteIfAdaptiveThinking(older.Model, &APIError{StatusCode: 400,
		Message: "thinking.type: Input tag 'adaptive' found using 'type' does not match any of the expected tags: 'disabled', 'enabled'"})
	if b, o, _ := anthThinkingFor(older, 32000); b.Type != anthThinkBudgeted || o != nil {
		t.Errorf("after the model refused adaptive, sent %+v / %+v; want the budget and no effort", b, o)
	}
	// One model's answer must not speak for another.
	if b, _, _ := anthThinkingFor(cfg, 32000); b.Type != anthThinkAdaptive {
		t.Error("one model's refusal changed the shape used for a different model")
	}
}

// TestTheRefusalIsRecognized — matched on the message because the status is a
// plain 400 shared with every other malformed request, and reacting to all of
// those by changing the thinking shape would turn one clear error into two
// confusing ones.
func TestTheRefusalIsRecognized(t *testing.T) {
	real := errors.New(`bedrock-runtime api error (400): "thinking.type.enabled" is not supported ` +
		`for this model. Use "thinking.type.adaptive" and "output_config.effort" to control thinking behavior.`)
	if !isUnsupportedThinkingTypeErr(real) {
		t.Error("the reported refusal is not recognized")
	}
	for _, other := range []error{
		nil,
		errors.New("bedrock-runtime api error (400): max_tokens must be greater than thinking.budget_tokens"),
		errors.New("api error (429): too many requests"),
		errors.New("context deadline exceeded"),
	} {
		if isUnsupportedThinkingTypeErr(other) {
			t.Errorf("an unrelated failure was read as a thinking-shape refusal: %v", other)
		}
	}
}

// TestEffortCarriesTheIntent — a budget and an effort are not convertible, and
// pretending otherwise would be worse. What crosses over is what the operator
// meant: less than standard, standard, or noticeably more.
func TestEffortCarriesTheIntent(t *testing.T) {
	for budget, want := range map[int]string{
		1024:  "low",
		4096:  "medium",
		8192:  "medium",
		12288: "high",
		32000: "high",
		0:     "",
	} {
		if got := budgetAsEffort(budget); got != want {
			t.Errorf("budget %d → effort %q, want %q", budget, got, want)
		}
	}
}

// TestAdaptiveDoesNotStealMaxTokens — there is no budget competing for the
// allowance in that shape, so carving headroom out of the caller's ceiling would
// shrink the answer for no reason.
func TestAdaptiveDoesNotStealMaxTokens(t *testing.T) {
	clearAdaptive(t)
	cfg := thinkOn(16000)
	cfg.Model = "m-adaptive"
	noteAdaptiveThinking(cfg.Model)
	if _, _, max := anthThinkingFor(cfg, 8192); max != 8192 {
		t.Errorf("adaptive thinking moved max_tokens to %d", max)
	}
}

// TestTheClientRecordsItsOwnModelName — the fallback was defeated TWICE by
// keying on the wrong copy of the model name: first on an empty per-call
// config, then on the configured string, which is not always what was sent.
// bedrockModelID prefixes a bare name and substitutes a default for an empty
// one, so a cache keyed from the caller's side misses on exactly the
// deployments that need it and the retry rebuilds an identical request forever.
func TestTheClientRecordsItsOwnModelName(t *testing.T) {
	clearAdaptive(t)
	refusal := errors.New(`api error (400): "thinking.type.enabled" is not supported for this model. ` +
		`Use "thinking.type.adaptive" and "output_config.effort"`)

	// The id the CLIENT sends, which may differ from the configured string.
	// On the budget, so its refusal of the budget is the lesson.
	sent := bedrockModelID("claude-opus-4-8")
	if sent == "claude-opus-4-8" {
		t.Fatalf("the fixture no longer exercises a transformed id: %q", sent)
	}
	setAdaptedStep(sent, fieldThinkingShape, anthThinkBudgeted, nil)
	if err := noteIfAdaptiveThinking(sent, refusal); !errors.Is(err, refusal) {
		t.Error("the error was lost on its way out — callers match on it")
	}
	cfg := thinkOn(4096)
	cfg.Model = sent
	if blk, _, _ := anthThinkingFor(cfg, 32000); blk.Type != anthThinkAdaptive {
		t.Error("the model's own answer was recorded under a name its own request builder " +
			"does not use, so every retry rebuilds the request that just failed")
	}
	// An unrelated error records nothing.
	clearAdaptive(t)
	setAdaptedStep(sent, fieldThinkingShape, anthThinkBudgeted, nil)
	noteIfAdaptiveThinking(sent, errors.New("api error (429): slow down"))
	cfg2 := thinkOn(4096)
	cfg2.Model = sent
	if blk, _, _ := anthThinkingFor(cfg2, 32000); blk.Type != anthThinkBudgeted {
		t.Error("an unrelated failure switched the thinking shape")
	}
}

// A streamed tool call carries its arguments in input_json_delta events, whose
// fragment field is partial_json — NOT text. Reading the wrong field yields a
// correctly-named call with empty arguments, which surfaces as every tool
// answering "required parameter missing" and reads like the model failing to
// send arguments rather than the client failing to read them.
func TestStreamedToolArgumentsComeFromPartialJSON(t *testing.T) {
	st := &anthStreamState{}
	for _, e := range []string{
		`{"type":"message_start","message":{"model":"claude-opus-5","usage":{"input_tokens":10}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tu_1","name":"web_search"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"world news\"}"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}`,
	} {
		st.feed([]byte(e))
	}
	resp := st.response("test")
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %d", len(resp.ToolCalls))
	}
	if got := resp.ToolCalls[0].Args["query"]; got != "world news" {
		t.Errorf("args = %+v — the fragments were dropped", resp.ToolCalls[0].Args)
	}
}

// Fragments must concatenate in order: each delta is a slice of one JSON
// document, so a single dropped or reordered piece makes the whole thing
// unparseable and the call arrives empty.
func TestStreamedToolArgumentsConcatenateAcrossManyFragments(t *testing.T) {
	st := &anthStreamState{}
	st.feed([]byte(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t","name":"fetch_url"}}`))
	for _, frag := range []string{`{"url"`, `:"https://`, `example.com`, `/news"}`} {
		st.feed([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":` +
			mustJSONString(frag) + `}}`))
	}
	st.feed([]byte(`{"type":"content_block_stop","index":0}`))

	resp := st.response("test")
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Args["url"] != "https://example.com/news" {
		t.Errorf("reassembled args = %+v", resp.ToolCalls)
	}
}

// Claude bills thinking as output and reports no breakdown, so the thinking
// share is estimated from the thinking text. Before this every Claude call read
// as zero thinking. The text is counted and streamed live, but kept off
// Response.Reasoning, which the agent loop would act on.
func TestStreamedThinkingIsCountedNotReturned(t *testing.T) {
	var live strings.Builder
	st := &anthStreamState{reasoning: func(s string) { live.WriteString(s) }}
	for _, e := range []string{
		`{"type":"message_start","message":{"model":"claude-opus-5","usage":{"input_tokens":10}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"` + strings.Repeat("t", 300) + `"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"` + strings.Repeat("a", 100) + `"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":400}}`,
	} {
		st.feed([]byte(e))
	}
	resp := st.response("test")
	if resp.ReasoningTokens != 300 {
		t.Errorf("thinking tokens = %d, want 300 (3/4 of 400 by text share)", resp.ReasoningTokens)
	}
	if resp.Reasoning != "" {
		t.Error("thinking text reached Response.Reasoning, where the loop would act on it")
	}
	if strings.Contains(resp.Content, "ttt") {
		t.Error("thinking text leaked into the reply")
	}
	if live.Len() != 300 {
		t.Errorf("live reasoning stream got %d chars, want 300", live.Len())
	}
}

// The same estimate on a non-streamed reply, and zero where no thinking text
// came back: counted only where it is known.
func TestThinkingEstimateOnAWholeReply(t *testing.T) {
	var result anthResponse
	if err := json.Unmarshal([]byte(`{"model":"claude-opus-5","content":[`+
		`{"type":"thinking","thinking":"`+strings.Repeat("t", 100)+`","signature":"sig"},`+
		`{"type":"text","text":"`+strings.Repeat("a", 100)+`"}],`+
		`"usage":{"output_tokens":200},"stop_reason":"end_turn"}`), &result); err != nil {
		t.Fatal(err)
	}
	if got := parseAnthResponse(result).ReasoningTokens; got != 100 {
		t.Errorf("thinking tokens = %d, want 100", got)
	}
	result.Content = result.Content[1:]
	if got := parseAnthResponse(result).ReasoningTokens; got != 0 {
		t.Errorf("no thinking text, but thinking tokens = %d", got)
	}
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// The cache lifetimes are an economic choice, so the tests are about the
// things that would silently cost money: which point gets which lifetime,
// the beta being declared only when used, the old switch carrying over, and
// the cost model pricing each write at its lifetime.

// withCacheSetting points the tunable store at a scratch DB holding the
// given stored values, restoring it afterwards.
func withCacheSetting(t *testing.T, stored map[string]float64) {
	t.Helper()
	db := &DBase{Store: kvlite.MemStore()}
	for k, v := range stored {
		db.Set(WebTable, k, v)
	}
	SetTunablesDB(db)
	t.Cleanup(func() { SetTunablesDB(nil) })
}

func ttlOf(cc *cacheControl) string {
	if cc == nil {
		return "none"
	}
	if cc.TTL == "" {
		return "5m"
	}
	return cc.TTL
}

func TestPromptCacheLifetimesFollowTheSetting(t *testing.T) {
	for _, c := range []struct {
		name       string
		stored     map[string]float64
		ctx        context.Context
		head, tail string
		person     bool
	}{
		{"auto", nil, context.Background(), "1h", "5m", false},
		{"auto, a person's turn holds the conversation an hour", nil, context.Background(), "1h", "1h", true},
		{"off, a person's turn too", map[string]float64{tunePromptCache: promptCacheOff}, context.Background(), "5m", "5m", true},
		{"off", map[string]float64{tunePromptCache: promptCacheOff}, context.Background(), "5m", "5m", false},
		{"always, a schedule included", map[string]float64{tunePromptCache: promptCacheAlways}, context.Background(), "1h", "1h", false},
		{"the old switch on reads as always", map[string]float64{"tune_prompt_cache_1h": 1}, context.Background(), "1h", "1h", false},
		{"the old switch off reads as auto", map[string]float64{"tune_prompt_cache_1h": 0}, context.Background(), "1h", "5m", false},
		{"a saved setting beats the old switch", map[string]float64{"tune_prompt_cache_1h": 1, tunePromptCache: promptCacheOff}, context.Background(), "5m", "5m", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			withCacheSetting(t, c.stored)
			p := promptCachePlanFor(c.ctx, c.person)
			if ttlOf(p.head) != c.head || ttlOf(p.tail) != c.tail {
				t.Errorf("head %s tail %s, want %s %s", ttlOf(p.head), ttlOf(p.tail), c.head, c.tail)
			}
		})
	}
}

// On the wire: the tools and system prompt carry the hour, the conversation
// its own lifetime, and the hour-long points come first, as the API requires
// of a request that mixes the two.
func TestAMixedRequestPutsTheHourFirst(t *testing.T) {
	withCacheSetting(t, nil)
	c := &bedrockRuntimeClient{model: "us.anthropic.claude-opus-4-8"}
	body, err := c.buildBody(context.Background(), []Message{{Role: "user", Content: "hi"}},
		applyOpts(c.model, 1024, []ChatOption{WithSystemPrompt("SYSTEM"), WithTools([]Tool{{Name: "a"}})}))
	if err != nil {
		t.Fatal(err)
	}
	// The API reads tools, then system, then messages, whatever order the
	// JSON names them in.
	var got struct {
		Tools []struct {
			CacheControl *cacheControl `json:"cache_control"`
		} `json:"tools"`
		System []struct {
			CacheControl *cacheControl `json:"cache_control"`
		} `json:"system"`
		Messages []struct {
			Content []struct {
				CacheControl *cacheControl `json:"cache_control"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &got); err != nil || len(got.Tools) != 1 || len(got.System) != 1 || len(got.Messages) != 1 {
		t.Fatalf("%v: %s", err, body)
	}
	last := got.Messages[0].Content
	order := []string{ttlOf(got.Tools[0].CacheControl), ttlOf(got.System[0].CacheControl), ttlOf(last[len(last)-1].CacheControl)}
	if strings.Join(order, ",") != "1h,1h,5m" {
		t.Errorf("tools, system, conversation = %v, want 1h,1h,5m: %s", order, body)
	}
	// No beta: Bedrock refuses a request that names the one the hour-long
	// cache was introduced under.
	if strings.Contains(string(body), "anthropic_beta") || strings.Contains(string(body), "extended-cache-ttl") {
		t.Errorf("a beta was declared: %s", body)
	}
}

// A one-off call (no tools, one message) carries no cache marks on any Claude
// path: it would pay to write a prefix nothing reads back. A call with tools,
// or with a conversation before it, keeps them.
func TestAOneOffCallIsSentWithoutCacheMarks(t *testing.T) {
	withCacheSetting(t, nil)
	one := []Message{{Role: "user", Content: "Judge this draft."}}
	talk := []Message{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "hello"}, {Role: "user", Content: "and?"}}
	tools := []ChatOption{WithSystemPrompt("SYSTEM"), WithTools([]Tool{{Name: "a"}})}
	plain := []ChatOption{WithSystemPrompt("SYSTEM")}

	// Bedrock InvokeModel, which speaks the Messages format as the direct API does.
	invoke := &bedrockRuntimeClient{model: "us.anthropic.claude-sonnet-5-5"}
	for _, c := range []struct {
		name   string
		msgs   []Message
		opts   []ChatOption
		marked bool
	}{
		{"a one-off", one, plain, false},
		{"one message with tools", one, tools, true},
		{"a conversation without tools", talk, plain, true},
	} {
		body, err := invoke.buildBody(context.Background(), c.msgs, applyOpts(invoke.model, 1024, c.opts))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(body), "cache_control"); got != c.marked {
			t.Errorf("InvokeModel, %s: marked %v, want %v: %s", c.name, got, c.marked, body)
		}
	}

	// The direct API.
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"m1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`))
	}))
	defer srv.Close()
	direct, err := NewLLMFromConfig(LLMProviderConfig{Provider: "anthropic", Model: "claude-test-one-off", APIKey: "k", Endpoint: srv.URL + "/v1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := direct.Chat(context.Background(), one, plain...); err != nil {
		t.Fatal(err)
	}
	if _, err := direct.Chat(context.Background(), talk, plain...); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 || strings.Contains(bodies[0], "cache_control") || !strings.Contains(bodies[1], "cache_control") {
		t.Errorf("direct API: a one-off should go unmarked and a conversation marked: %q", bodies)
	}
	// And streamed: only the request is read here, so whatever the canned
	// reply makes of the stream does not matter.
	bodies = nil
	direct.ChatStream(context.Background(), one, func(string) {}, plain...)
	direct.ChatStream(context.Background(), talk, func(string) {}, plain...)
	if len(bodies) != 2 || strings.Contains(bodies[0], "cache_control") || !strings.Contains(bodies[1], "cache_control") {
		t.Errorf("direct API, streamed: a one-off should go unmarked and a conversation marked: %q", bodies)
	}
}

// Nor on the direct API, as a header.
func TestTheHourLongCacheDeclaresNoBetaHeader(t *testing.T) {
	withCacheSetting(t, map[string]float64{tunePromptCache: promptCacheAlways})
	var beta []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		beta = append(beta, r.Header.Values("anthropic-beta")...)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"m1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`))
	}))
	defer srv.Close()
	llm, err := NewLLMFromConfig(LLMProviderConfig{Provider: "anthropic", Model: "claude-test-cache-beta", APIKey: "k", Endpoint: srv.URL + "/v1"})
	if err != nil {
		t.Fatal(err)
	}
	// A conversation, so the hour-long marks are sent: a one-off goes unmarked.
	talk := []Message{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "hello"}, {Role: "user", Content: "and?"}}
	if _, err := llm.Chat(context.Background(), talk, WithSystemPrompt("SYSTEM")); err != nil {
		t.Fatal(err)
	}
	for _, b := range beta {
		if strings.Contains(b, "extended-cache-ttl") {
			t.Errorf("the hour-long cache sent a beta header: %q", beta)
		}
	}
}

// Each write is priced at its lifetime, and a 1.25 or 2.0 the cost page
// saved back is not a price of the operator's own.
func TestCacheWritesArePricedAtTheirLifetime(t *testing.T) {
	withCacheSetting(t, nil)
	d := UsageDiff{LeadCacheWrite: 1000, LeadCacheWrite1h: 400}
	for _, c := range []struct {
		name  string
		rates CostRates
		want  float64
	}{
		{"unset", CostRates{LeadInputPer1K: 1}, 0.6*1.25 + 0.4*2},
		{"the page saved 1.25", CostRates{LeadInputPer1K: 1, CacheWriteMultiplier: 1.25}, 0.6*1.25 + 0.4*2},
		{"the page saved 2.0", CostRates{LeadInputPer1K: 1, CacheWriteMultiplier: 2}, 0.6*1.25 + 0.4*2},
		{"a price of the operator's own", CostRates{LeadInputPer1K: 1, CacheWriteMultiplier: 1.4}, 1.4},
	} {
		if got := c.rates.Estimate(d); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if got := (CostRates{}).EffectiveCacheWriteMultiplier(); got != 1.25 {
		t.Errorf("the page shows %v, want 1.25", got)
	}
	// Always: every write is an hour long, the history recorded before
	// writes were counted by lifetime included.
	withCacheSetting(t, map[string]float64{tunePromptCache: promptCacheAlways})
	if got := (CostRates{LeadInputPer1K: 1}).Estimate(UsageDiff{LeadCacheWrite: 1000}); math.Abs(got-2) > 1e-9 {
		t.Errorf("always: %v, want 2", got)
	}
}

// The response says how much of a write went to the hour-long cache, and it
// reaches the counters the cost is computed from.
func TestTheHourLongShareOfAWriteIsCounted(t *testing.T) {
	var res anthResponse
	json.Unmarshal([]byte(`{"model":"m","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":5,"output_tokens":2,"cache_creation_input_tokens":900,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":300,"ephemeral_1h_input_tokens":600}}}`), &res)
	resp := parseAnthResponse(res)
	if resp.CacheWriteTokens != 900 || resp.CacheWrite1hTokens != 600 {
		t.Fatalf("writes %d, hour-long %d", resp.CacheWriteTokens, resp.CacheWrite1hTokens)
	}
	if d := responseUsage(LEAD, resp); d.LeadCacheWrite != 900 || d.LeadCacheWrite1h != 600 {
		t.Errorf("usage = %+v", d)
	}
	var st anthStreamState
	st.feed([]byte(`{"type":"message_start","message":{"model":"m","usage":{"input_tokens":5,"cache_creation_input_tokens":900,"cache_creation":{"ephemeral_1h_input_tokens":600}}}}`))
	if st.cacheWrite1h != 600 {
		t.Errorf("stream: hour-long %d", st.cacheWrite1h)
	}
}

// The API refuses a system message in first place ("messages.0: use the
// top-level 'system' parameter for the initial system prompt"), and every lead
// call that opened with one ran on the worker. The opening system turns go to
// the top-level system prompt; a later one stays where it was said, which the
// API still takes.
func TestTheOpeningSystemTurnsGoToTheSystemPrompt(t *testing.T) {
	msgs, err := buildAnthMessages([]Message{
		{Role: "user", Content: "  "}, // skipped by the builder, leaving a system turn first
		{Role: "system", Content: "You are terse."},
		{Role: "system", Content: "Answer in English."},
		{Role: "user", Content: "hi"},
		{Role: "system", Content: "The user is on a phone."},
		{Role: "assistant", Content: "hello"},
	})
	if err != nil {
		t.Fatal(err)
	}
	lead, rest := leadingSystemTurns(msgs)
	if lead != "You are terse.\n\nAnswer in English." {
		t.Errorf("lead = %q", lead)
	}
	if len(rest) != 3 || rest[0].Role != "user" || rest[1].Role != "system" {
		t.Fatalf("rest: %+v", rest)
	}
	if lead, rest := leadingSystemTurns(rest); lead != "" || len(rest) != 3 {
		t.Errorf("a conversation that opens with the person lost a turn: %q %d", lead, len(rest))
	}
	// Both ways a request goes out (Chat and Stream) take them out.
	if n := strings.Count(readRepoSource(t, "llm_anthropic.go"), "leadingSystemTurns(msgs)"); n != 2 {
		t.Errorf("leadingSystemTurns is applied on %d send paths, want 2", n)
	}
}

// A user turn's pictures reach Anthropic, and Bedrock's Messages and
// InvokeModel APIs, as image blocks ahead of its text. They were dropped,
// and a turn that was only a picture (view_image's) was skipped whole, so the
// model was never shown it. A picture in a format the API does not take is
// converted; an assistant turn carries none.
func TestAnthropicMessagesCarryImages(t *testing.T) {
	png := smallPNG(t)
	msgs, err := buildAnthMessages([]Message{
		{Role: "user", Content: "What is in this?", Images: [][]byte{png}},
		{Role: "user", Images: [][]byte{png}}, // view_image: a picture and no text
		{Role: "assistant", Content: "A square.", Images: [][]byte{png}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Fatalf("got %d messages, want all 3 (an image-only turn must not be skipped)", len(msgs))
	}
	var first, only []anthContentBlock
	if err := json.Unmarshal(msgs[0].Content, &first); err != nil {
		t.Fatalf("a turn with a picture is not content blocks: %s", msgs[0].Content)
	}
	if len(first) != 2 || first[0].Type != "image" || first[1].Type != "text" || first[1].Text != "What is in this?" {
		t.Fatalf("blocks = %+v, want the image then the text", first)
	}
	if s := first[0].Source; s == nil || s.Type != "base64" || s.MediaType != "image/png" || s.Data == "" {
		t.Errorf("image source = %+v", first[0].Source)
	}
	if err := json.Unmarshal(msgs[1].Content, &only); err != nil || len(only) != 1 || only[0].Type != "image" {
		t.Errorf("the image-only turn: %s", msgs[1].Content)
	}
	if !strings.Contains(string(msgs[2].Content), `"A square."`) || strings.Contains(string(msgs[2].Content), "image") {
		t.Errorf("an assistant turn carried a picture: %s", msgs[2].Content)
	}
}

// End to end: a model that refuses thinking "disabled" the way Sonnet 5.5
// does is asked again with the switch it named, and the call returns its
// answer; the next thinking-off call goes right the first time.
func TestAThinkingOffRefusalIsRetriedWithTheNamedSwitch(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		sent = append(sent, string(b))
		n := len(sent)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"\"thinking.type.disabled\" is not supported for this model. Use \"thinking.type.between_tools\" for the lowest thinking setting, or \"thinking.type.adaptive\" and \"output_config.effort\" to control thinking behavior."}}`))
			return
		}
		w.Write([]byte(`{"id":"m1","type":"message","role":"assistant","content":[{"type":"text","text":"{\"status\": \"on_task\"}"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":5}}`))
	}))
	defer srv.Close()
	llm, err := NewLLMFromConfig(LLMProviderConfig{Provider: "anthropic", Model: "claude-test-e2e-off", APIKey: "k", Endpoint: srv.URL + "/v1"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := llm.Chat(context.Background(), []Message{{Role: "user", Content: "judge"}}, WithThink(false), WithMaxTokens(300))
	if err != nil || !strings.Contains(resp.Content, "on_task") {
		t.Fatalf("the call: %v, %+v", err, resp)
	}
	if _, err := llm.Chat(context.Background(), []Message{{Role: "user", Content: "again"}}, WithThink(false), WithMaxTokens(300)); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 3 || !strings.Contains(sent[0], `"type":"disabled"`) || !strings.Contains(sent[1], `"type":"between_tools"`) || !strings.Contains(sent[2], `"type":"between_tools"`) {
		t.Errorf("sent %d requests:\n%s", len(sent), strings.Join(sent, "\n"))
	}
}

// End to end, the fallback: a model that refuses every off-switch in words
// that name none ends with the setting left out, and the call answers rather
// than failing on its off-switch.
func TestAThinkingOffThatIsNeverAcceptedFallsBackToNothing(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		sent = append(sent, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(b), `"thinking"`) {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"thinking: disabled is not a value this deployment takes"}}`))
			return
		}
		w.Write([]byte(`{"id":"m1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`))
	}))
	defer srv.Close()
	llm, err := NewLLMFromConfig(LLMProviderConfig{Provider: "anthropic", Model: "claude-test-e2e-nothing", APIKey: "k", Endpoint: srv.URL + "/v1"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := llm.Chat(context.Background(), []Message{{Role: "user", Content: "judge"}}, WithThink(false), WithMaxTokens(300))
	if err != nil || strings.TrimSpace(resp.Content) != "ok" {
		t.Fatalf("the call: %v, %+v", err, resp)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2 || strings.Contains(sent[1], `"thinking"`) {
		t.Errorf("sent %d requests:\n%s", len(sent), strings.Join(sent, "\n"))
	}
}

// A refusal says which kind of policy declined it, streamed or not, so a
// check the model declines every time can be told a prompt to change from a
// topic it will not take. A null category, or none at all, says nothing.
func TestARefusalSaysWhyItStopped(t *testing.T) {
	st := &anthStreamState{}
	for _, e := range []string{
		`{"type":"message_start","message":{"model":"claude-sonnet-5-5","usage":{"input_tokens":10}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"findings\": ["}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"reasoning_extraction","explanation":"asks for the reasoning in the reply"}},"usage":{"output_tokens":44}}`,
	} {
		st.feed([]byte(e))
	}
	resp := st.response("test")
	if resp.StopReason != "refusal" || resp.StopDetail != "category reasoning_extraction, the model said: asks for the reasoning in the reply" {
		t.Errorf("a streamed refusal: %q %q", resp.StopReason, resp.StopDetail)
	}
	if resp.StopCategory != "reasoning_extraction" {
		t.Errorf("a streamed refusal's category: %q", resp.StopCategory)
	}

	var whole anthResponse
	if err := json.Unmarshal([]byte(`{"model":"m","content":[],"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":null}}`), &whole); err != nil {
		t.Fatal(err)
	}
	if r := parseAnthResponse(whole); r.StopDetail != "category cyber" || r.StopCategory != "cyber" {
		t.Errorf("a whole refusal: %q %q", r.StopDetail, r.StopCategory)
	}

	for _, d := range []string{`null`, `{"type":"refusal","category":null,"explanation":null}`} {
		var r anthResponse
		if err := json.Unmarshal([]byte(`{"model":"m","content":[],"stop_reason":"refusal","stop_details":`+d+`}`), &r); err != nil {
			t.Fatal(err)
		}
		if got := parseAnthResponse(r).StopDetail; got != "" {
			t.Errorf("stop_details %s said %q", d, got)
		}
	}
	if got := anthStopDetail(&anthStopDetails{Explanation: "  only a sentence  "}); got != "the model said: only a sentence" {
		t.Errorf("an explanation alone: %q", got)
	}
}

// A call somebody watches (a ReasoningHandler) asks an adaptive model for a
// summary of its thinking, since the newer models send it as an empty block
// otherwise and the page's "Thinking" line never starts. Only the adaptive
// shape carries it: never the off-switch (between_tools refuses it), never
// the budgeted shape. Asked whether or not anybody watches: hidden thinking
// is silence on the wire, which the stream's idle watchdog would take for a
// stall. A call that leaves thinking unasked is sent the model's own default,
// adaptive, only to carry the display, and only once the model is known to
// think unasked.
func TestEveryAdaptiveCallAsksToSeeTheThinking(t *testing.T) {
	adaptTestDB(t)
	on, off := true, false
	watch := func(string) {}
	const adaptive, budgeted = "claude-test-display-adaptive", "claude-test-display-budgeted"
	noteThinkingUnasked(adaptive) // seen thinking unasked, so unasked calls carry the display
	setAdaptedStep(budgeted, fieldThinkingShape, anthThinkBudgeted, nil)

	cases := []struct {
		name    string
		cfg     ChatConfig
		want    string // the thinking type sent, "" for none
		display string
	}{
		{"asked, watched", ChatConfig{Model: adaptive, Think: &on, ReasoningHandler: watch}, "adaptive", "summarized"},
		{"asked, unwatched", ChatConfig{Model: adaptive, Think: &on}, "adaptive", "summarized"},
		{"unasked, watched", ChatConfig{Model: adaptive, ReasoningHandler: watch}, "adaptive", "summarized"},
		{"unasked, unwatched", ChatConfig{Model: adaptive}, "adaptive", "summarized"},
		{"off, watched", ChatConfig{Model: adaptive, Think: &off, ReasoningHandler: watch}, "disabled", ""},
		{"budgeted, watched", ChatConfig{Model: budgeted, Think: &on, ReasoningHandler: watch}, "enabled", ""},
		{"budgeted unasked, watched", ChatConfig{Model: budgeted, ReasoningHandler: watch}, "", ""},
	}
	for _, c := range cases {
		blk, out, _ := anthThinkingFor(c.cfg, 8192)
		got, display := "", ""
		if blk != nil {
			got, display = blk.Type, blk.Display
		}
		if got != c.want || display != c.display {
			t.Errorf("%s: sent %q display %q; want %q display %q", c.name, got, display, c.want, c.display)
		}
		if c.cfg.Think == nil && out != nil {
			t.Errorf("%s: unasked call sent an effort %+v; want the model's own default", c.name, out)
		}
	}

	blk, _, _ := anthThinkingFor(ChatConfig{Model: adaptive, ReasoningHandler: watch}, 8192)
	b, _ := json.Marshal(blk)
	if string(b) != `{"type":"adaptive","display":"summarized"}` {
		t.Errorf("wire = %s", b)
	}
}

// A model that refuses the display is believed: the refusal moves the field,
// so the call is rebuilt without it, and the thinking shape is left alone.
func TestARefusedThinkingDisplayIsDropped(t *testing.T) {
	adaptTestDB(t)
	on := true
	const model = "claude-test-display-refused"
	noteAdaptiveThinking(model)
	err := noteIfAdaptiveThinking(model, &APIError{Provider: "bedrock-runtime", StatusCode: 400,
		Message: "thinking.adaptive.display: Extra inputs are not permitted"})
	if f, moved := adaptedField(err); !moved || f != fieldThinkingDisplay {
		t.Fatalf("refusal moved %q (%v); want %q", f, moved, fieldThinkingDisplay)
	}
	blk, _, _ := anthThinkingFor(ChatConfig{Model: model, Think: &on, ReasoningHandler: func(string) {}}, 8192)
	if blk == nil || blk.Type != anthThinkAdaptive || blk.Display != "" {
		t.Errorf("after the refusal sent %+v; want adaptive, no display", blk)
	}
	if blk, _, _ := anthThinkingFor(ChatConfig{Model: model, ReasoningHandler: func(string) {}}, 8192); blk != nil {
		t.Errorf("unasked after the refusal sent %+v; want nothing", blk)
	}
	if isThinkingDisplayErr(errors.New(`"thinking.type.enabled" is not supported for this model`)) {
		t.Error("a refusal of the thinking type read as one of the display")
	}
}

// A reply that holds a thinking block on a call that left thinking unasked
// says the model thinks on its own: it is on the adaptive shape from there,
// so the next watched call asks to see it. Hidden thinking counts, on both
// streams: the Messages stream opens an empty block, Converse sends only a
// signature. A call that asked about thinking, or a reply with none, teaches
// nothing.
func TestAModelThatThinksUnaskedIsOnTheAdaptiveShape(t *testing.T) {
	adaptTestDB(t)
	messages := func(model string, thinks bool) {
		st := &anthStreamState{unasked: model}
		if thinks {
			st.feed([]byte(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`))
			st.feed([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`))
		}
		st.feed([]byte(`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`))
		st.feed([]byte(`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hi"}}`))
		st.feed([]byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`))
		st.finish("test", nil)
	}
	converse := func(model string) {
		st := &anthStreamState{unasked: model}
		cs := &converseStream{st: st, started: map[int]bool{}}
		cs.apply("contentBlockDelta", []byte(`{"contentBlockIndex":0,"delta":{"reasoningContent":{"signature":"sig"}}}`))
		cs.apply("contentBlockStop", []byte(`{"contentBlockIndex":0}`))
		cs.apply("contentBlockDelta", []byte(`{"contentBlockIndex":1,"delta":{"text":"hi"}}`))
		cs.apply("messageStop", []byte(`{"stopReason":"end_turn"}`))
		st.finish("test", nil)
	}

	setAdaptedStep("claude-test-budget-thinks", fieldThinkingShape, anthThinkBudgeted, nil)
	messages("claude-test-thinks-unasked", true)
	converse("claude-test-thinks-unasked-converse")
	messages("claude-test-thinks-not", false)
	messages("claude-test-budget-thinks", true)
	messages("", true) // the call asked about thinking

	for model, want := range map[string]bool{
		"claude-test-thinks-unasked":          true,
		"claude-test-thinks-unasked-converse": true,
		"claude-test-budget-thinks":           true,
		"claude-test-thinks-not":              false,
	} {
		if got := thinksUnasked(model); got != want {
			t.Errorf("%s: seen thinking unasked %v, want %v", model, got, want)
		}
	}
	// A model stored on the budget that thinks unasked takes adaptive.
	if got := thinkingStyleFor("claude-test-budget-thinks"); got != anthThinkAdaptive {
		t.Errorf("a model on the budget seen thinking unasked: shape %q, want adaptive", got)
	}
	on := true
	if unaskedThinking(ChatConfig{Model: "m", Think: &on}) != "" || unaskedThinking(ChatConfig{Model: "m"}) != "m" {
		t.Error("unaskedThinking: want the model only when thinking was left unasked")
	}
}

// orchestrate's thread warmth (conversationCacheLifetime) reads this setting
// by its key and its Always value, so neither can move without it.
func TestThePromptCacheSettingKeepsItsKeyAndAlwaysValue(t *testing.T) {
	if tunePromptCache != "tune_prompt_cache" || promptCacheAlways != 2 {
		t.Error("the prompt cache setting's key or its Always value changed: update apps/orchestrate conversationCacheLifetime")
	}
}

// On a person's turn the conversation's mark carries the hour on the wire
// (Bedrock InvokeModel, which builds the same Messages request as the direct
// API); the same call off a person's turn keeps five minutes.
func TestAPersonsTurnSendsTheConversationForAnHour(t *testing.T) {
	withCacheSetting(t, nil)
	c := &bedrockRuntimeClient{model: "us.anthropic.claude-sonnet-5-5"}
	talk := []Message{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "hello"}, {Role: "user", Content: "and?"}}
	tail := func(opts ...ChatOption) string {
		t.Helper()
		body, err := c.buildBody(context.Background(), talk, applyOpts(c.model, 1024, append([]ChatOption{WithSystemPrompt("SYSTEM"), WithTools([]Tool{{Name: "a"}})}, opts...)))
		if err != nil {
			t.Fatal(err)
		}
		// Earlier messages go as plain text; the newest carries the mark.
		var got struct {
			Messages []struct {
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		var last []struct {
			CacheControl *cacheControl `json:"cache_control"`
		}
		if err := json.Unmarshal(got.Messages[len(got.Messages)-1].Content, &last); err != nil || len(last) == 0 {
			t.Fatalf("the newest message carries no blocks: %s", got.Messages[len(got.Messages)-1].Content)
		}
		return ttlOf(last[len(last)-1].CacheControl)
	}
	if got := tail(WithPersonTurn()); got != "1h" {
		t.Errorf("a person's turn sent its conversation for %s, want 1h", got)
	}
	if got := tail(); got != "5m" {
		t.Errorf("a run nobody sent sent its conversation for %s, want 5m", got)
	}

	// The direct API, plain and streamed. Counted, not decoded: the tools
	// and system prompt carry the hour either way, so a person's turn sends
	// four hour-long marks (with the conversation's two: the newest message
	// and where the previous request ended) and any other run two.
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"m1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`))
	}))
	defer srv.Close()
	direct, err := NewLLMFromConfig(LLMProviderConfig{Provider: "anthropic", Model: "claude-test-person-turn", APIKey: "k", Endpoint: srv.URL + "/v1"})
	if err != nil {
		t.Fatal(err)
	}
	base := []ChatOption{WithSystemPrompt("SYSTEM"), WithTools([]Tool{{Name: "a"}})}
	person := append(append([]ChatOption{}, base...), WithPersonTurn())
	direct.Chat(context.Background(), talk, person...)
	direct.Chat(context.Background(), talk, base...)
	direct.ChatStream(context.Background(), talk, func(string) {}, person...)
	direct.ChatStream(context.Background(), talk, func(string) {}, base...)
	hours := func(b string) int { return strings.Count(b, `"ttl":"1h"`) }
	if len(bodies) != 4 {
		t.Fatalf("direct API: %d requests, want 4", len(bodies))
	}
	for i, want := range []int{4, 2, 4, 2} {
		if got := hours(bodies[i]); got != want {
			t.Errorf("direct API request %d (%s): %d hour-long marks, want %d", i+1, []string{"person", "other", "person, streamed", "other, streamed"}[i], got, want)
		}
	}
}

// toolRound is one round of a tool loop: a reply calling n tools at once, and
// their n results.
func toolRound(round, n int) []Message {
	var calls []ToolCall
	var results []ToolResult
	for i := 0; i < n; i++ {
		id := "call-" + string(rune('a'+round)) + "-" + string(rune('a'+i))
		calls = append(calls, ToolCall{ID: id, Name: "look", Args: map[string]any{"i": i}})
		results = append(results, ToolResult{ID: id, Content: "found it"})
	}
	return []Message{{Role: "assistant", ToolCalls: calls}, {Role: "user", ToolResults: results}}
}

// cacheMarksByMessage is the index of each message whose blocks carry a cache
// mark, and how many marks the request carries in all.
func cacheMarksByMessage(t *testing.T, body []byte) (marked []int, total int) {
	t.Helper()
	var got struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	for i, m := range got.Messages {
		var blocks []struct {
			CacheControl *cacheControl `json:"cache_control"`
		}
		json.Unmarshal(m.Content, &blocks)
		for _, b := range blocks {
			if b.CacheControl != nil {
				marked = append(marked, i)
			}
		}
	}
	return marked, strings.Count(string(body), `"cache_control"`)
}

// A round of many tool calls added more blocks than the cache's 20-block look
// back, so with the newest message as the conversation's only mark, the
// previous request's cache was out of reach and the whole conversation was
// written again. The conversation is also marked where the previous request
// ended, its lookup starting on that entry; with the tools and the system
// prompt that is four marks, the most a request may carry.
func TestTheConversationIsMarkedWhereThePreviousRequestEnded(t *testing.T) {
	withCacheSetting(t, nil)
	c := &bedrockRuntimeClient{model: "us.anthropic.claude-sonnet-5-5"}
	opts := applyOpts(c.model, 1024, []ChatOption{WithSystemPrompt("SYSTEM"), WithTools([]Tool{{Name: "look"}})})
	talk := []Message{{Role: "user", Content: "find everything"}}
	talk = append(talk, toolRound(0, 12)...)
	talk = append(talk, toolRound(1, 12)...)

	body, since, err := c.buildMarkedBody(context.Background(), talk, opts)
	if err != nil {
		t.Fatal(err)
	}
	marked, total := cacheMarksByMessage(t, body)
	// Messages: 0 the ask, 1-2 round one, 3-4 round two. The previous request
	// ended with round one's results.
	if len(marked) != 2 || marked[0] != 2 || marked[1] != 4 {
		t.Errorf("conversation marks on messages %v, want [2 4]", marked)
	}
	if total != 4 {
		t.Errorf("%d marks in the request, want 4 (tools, system, two in the conversation)", total)
	}
	if since != 24 {
		t.Errorf("%d blocks past the earlier mark, want 24 (12 calls and 12 results)", since)
	}

	// A conversation's first call has no earlier request: the newest message
	// alone, and every block counted.
	first, since, err := c.buildMarkedBody(context.Background(), talk[:1], opts)
	if err != nil {
		t.Fatal(err)
	}
	if marked, total := cacheMarksByMessage(t, first); len(marked) != 1 || marked[0] != 0 || total != 3 {
		t.Errorf("first call: conversation marks %v and %d in all, want [0] and 3", marked, total)
	}
	if since != 1 {
		t.Errorf("first call: %d blocks counted, want 1", since)
	}

	// A one-off (no tools, one message) is still sent with no mark at all.
	one, _, err := c.buildMarkedBody(context.Background(), talk[:1], applyOpts(c.model, 1024, nil))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(one), "cache_control") {
		t.Errorf("a one-off carries a cache mark: %s", one)
	}
}

// The previous request's end, in the shapes a conversation comes in.
func TestPreviousRequestEnd(t *testing.T) {
	msgs := func(roles ...string) []anthMessage {
		out := make([]anthMessage, len(roles))
		for i, r := range roles {
			out[i] = anthMessage{Role: r, Content: json.RawMessage(`"x"`)}
		}
		return out
	}
	for _, c := range []struct {
		roles []string
		want  int
	}{
		{[]string{"user"}, -1},
		{[]string{"user", "assistant", "user"}, 0},
		{[]string{"user", "assistant", "user", "assistant", "user"}, 2},
		// The newest message is never its own previous end, even a reply.
		{[]string{"user", "assistant"}, -1},
		{[]string{"user", "assistant", "user", "assistant"}, 0},
	} {
		if got := previousRequestEnd(msgs(c.roles...)); got != c.want {
			t.Errorf("%v: %d, want %d", c.roles, got, c.want)
		}
	}
}
