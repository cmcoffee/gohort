package core

// Effort is the everyday reasoning control, provider-neutral: "off", "low",
// "medium", "high". Each client turns it into its own dial. The raw token
// budget stays as the advanced override, and a caller that turned thinking off
// meant it. These pin the precedence and every provider's mapping, because a
// mapping that goes wrong does not fail - it just spends the wrong amount.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/cmcoffee/snugforge/apiclient"
)

func effortCfg(opts ...ChatOption) ChatConfig {
	var cfg ChatConfig
	for _, o := range opts {
		o(&cfg)
	}
	return cfg
}

func TestResolveEffortPrecedence(t *testing.T) {
	cases := []struct {
		name      string
		opts      []ChatOption
		def, max  string
		wantLevel string
		wantThink string // "", "on", "off"
	}{
		{"nothing set stays untouched", nil, "", "", "", ""},
		{"tier default applies", nil, "medium", "", "medium", "on"},
		{"per-call beats tier default", []ChatOption{WithEffort("high")}, "low", "", "high", "on"},
		{"explicit budget wins over per-call", []ChatOption{WithEffort("high"), WithThinkBudget(900)}, "", "", "", ""},
		{"explicit budget wins over tier default", []ChatOption{WithThinkBudget(900)}, "high", "", "", ""},
		{"think=false wins over per-call", []ChatOption{WithThink(false), WithEffort("high")}, "", "", "", "off"},
		{"think=false wins over tier default", []ChatOption{WithThink(false)}, "high", "", "", "off"},
		{"max caps a per-call level", []ChatOption{WithEffort("high")}, "", "low", "low", "on"},
		{"max caps a tier default", nil, "high", "medium", "medium", "on"},
		{"max leaves a lower level alone", []ChatOption{WithEffort("low")}, "", "high", "low", "on"},
		{"off disables thinking", []ChatOption{WithEffort("off")}, "", "", "off", "off"},
		{"off disables even an asked-for think", []ChatOption{WithThink(true), WithEffort("off")}, "", "", "off", "off"},
		{"a tier default of off does not veto an explicit think", []ChatOption{WithThink(true)}, "off", "", "", "on"},
		{"a tier default of off applies to a call that did not ask", nil, "off", "", "off", "off"},
		{"not a level reads as unset", []ChatOption{WithEffort("maximum")}, "", "", "", ""},
		{"levels are normalized", []ChatOption{WithEffort(" High ")}, "", "", "high", "on"},
	}
	for _, c := range cases {
		cfg := effortCfg(c.opts...)
		resolveEffort(&cfg, c.def, c.max)
		if cfg.Effort != c.wantLevel {
			t.Errorf("%s: effort = %q, want %q", c.name, cfg.Effort, c.wantLevel)
		}
		got := ""
		if cfg.Think != nil {
			got = map[bool]string{true: "on", false: "off"}[*cfg.Think]
		}
		if got != c.wantThink {
			t.Errorf("%s: think = %q, want %q", c.name, got, c.wantThink)
		}
	}
}

// --- Claude: direct, Bedrock Messages API, Bedrock InvokeModel ---------------

const anthOKBody = `{"content":[{"type":"text","text":"ok"}],"model":"m","usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"end_turn"}`

// captureServer answers every request with body and records what was sent.
func captureServer(t *testing.T, status int, reply func(sent []byte) (int, string)) (*httptest.Server, func() [][]byte) {
	t.Helper()
	var mu sync.Mutex
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		code, out := status, anthOKBody
		if reply != nil {
			code, out = reply(b)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		io.WriteString(w, out)
	}))
	t.Cleanup(srv.Close)
	return srv, func() [][]byte {
		mu.Lock()
		defer mu.Unlock()
		return append([][]byte(nil), bodies...)
	}
}

// claudeBodyFor sends one call through the named Claude path with the given
// tier default and returns the request body it sent.
func claudeBodyFor(t *testing.T, path, model, tierDefault string, opts ...ChatOption) map[string]any {
	t.Helper()
	srv, sent := captureServer(t, http.StatusOK, nil)
	host := strings.TrimPrefix(srv.URL, "http://")
	api := &apiclient.APIClient{URLScheme: "http", VerifySSL: false}
	tier := effortTier{def: tierDefault}
	var llm LLM
	switch path {
	case "direct":
		c := newAnthropicLLM("test-key", model, api).(*anthropicClient)
		c.api.Server = host
		c.effort = tier
		llm = c
	case "bedrock-messages":
		l, err := newBedrockLLM(bedrockAuth{bearer: "test-token"}, model, "us-west-2", host, api)
		if err != nil {
			t.Fatal(err)
		}
		l.(*anthropicClient).effort = tier
		llm = l
	case "bedrock-invoke":
		l, err := newBedrockRuntimeLLM(bedrockAuth{bearer: "test-token"}, model, "us-west-2", host, api)
		if err != nil {
			t.Fatal(err)
		}
		l.(*bedrockRuntimeClient).effort = tier
		llm = l
	}
	if _, err := llm.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, opts...); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	bodies := sent()
	if len(bodies) != 1 {
		t.Fatalf("%s: %d requests, want 1", path, len(bodies))
	}
	var out map[string]any
	if err := json.Unmarshal(bodies[0], &out); err != nil {
		t.Fatalf("%s: body is not JSON: %v", path, err)
	}
	return out
}

func thinkingOf(body map[string]any) (typ string, budget float64, effort string) {
	if th, ok := body["thinking"].(map[string]any); ok {
		typ, _ = th["type"].(string)
		budget, _ = th["budget_tokens"].(float64)
	}
	if oc, ok := body["output_config"].(map[string]any); ok {
		effort, _ = oc["effort"].(string)
	}
	return
}

// The deployment runs Claude through Bedrock InvokeModel, so all three paths
// are checked on the wire rather than through the shared builder alone.
func TestClaudeAdaptiveModelsGetTheEffortItself(t *testing.T) {
	for _, path := range []string{"direct", "bedrock-messages", "bedrock-invoke"} {
		clearAdaptive(t)
		model := "us.anthropic.claude-test-adaptive"
		noteAdaptiveThinking(model)
		noteAdaptiveThinking(bedrockModelID(model))

		body := claudeBodyFor(t, path, model, "", WithEffort("high"))
		typ, budget, effort := thinkingOf(body)
		if typ != anthThinkAdaptive || effort != "high" || budget != 0 {
			t.Errorf("%s: thinking=%q budget=%v effort=%q, want adaptive with output_config.effort=high", path, typ, budget, effort)
		}
		// The tier default reaches the wire the same way.
		body = claudeBodyFor(t, path, model, "low")
		if typ, _, effort := thinkingOf(body); typ != anthThinkAdaptive || effort != "low" {
			t.Errorf("%s: tier default low sent thinking=%q effort=%q", path, typ, effort)
		}
		// A bare budget still translates through budgetAsEffort.
		body = claudeBodyFor(t, path, model, "high", WithThink(true), WithThinkBudget(1024))
		if _, _, effort := thinkingOf(body); effort != "low" {
			t.Errorf("%s: an explicit budget should win over the tier default: effort=%q", path, effort)
		}
	}
	clearAdaptive(t)
}

func TestClaudeBudgetedModelsGetTheBudgetTable(t *testing.T) {
	clearAdaptive(t)
	// A model on the budget: adaptive goes first, so the budget is a step a
	// model is moved to by refusing adaptive.
	setAdaptedStep("us.anthropic.claude-test-budgeted", fieldThinkingShape, anthThinkBudgeted, nil)
	want := map[string]float64{"low": 1024, "medium": 4096, "high": 12288}
	for _, path := range []string{"direct", "bedrock-messages", "bedrock-invoke"} {
		for level, budget := range want {
			body := claudeBodyFor(t, path, "us.anthropic.claude-test-budgeted", "", WithEffort(level))
			typ, got, effort := thinkingOf(body)
			if typ != anthThinkBudgeted || got != budget || effort != "" {
				t.Errorf("%s %s: thinking=%q budget=%v effort=%q, want enabled/%v and no output_config", path, level, typ, got, effort, budget)
			}
			if max, _ := body["max_tokens"].(float64); max <= got {
				t.Errorf("%s %s: max_tokens %v does not exceed the budget %v", path, level, max, got)
			}
		}
		// Effort off sends the off-switch rather than nothing: on the newer
		// models nothing runs adaptive thinking (anthThinkingOff).
		body := claudeBodyFor(t, path, "us.anthropic.claude-test-budgeted", "high", WithEffort("off"))
		if typ, _, _ := thinkingOf(body); typ != anthOffDisabled {
			t.Errorf("%s: effort off sent thinking %v, want disabled", path, body["thinking"])
		}
		if _, ok := body["output_config"]; ok {
			t.Errorf("%s: effort off still sent output_config", path)
		}
	}
}

// --- OpenAI reasoning_effort -------------------------------------------------

const oaiOKBody = `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`

func TestOpenAISendsReasoningEffortAndBelievesARefusal(t *testing.T) {
	forgetAdaptations(fieldReasoningEffort)

	srv, sent := captureServer(t, http.StatusOK, func(b []byte) (int, string) {
		if strings.Contains(string(b), `"model":"plain-model"`) && strings.Contains(string(b), "reasoning_effort") {
			return http.StatusBadRequest, `{"error":{"message":"Unsupported parameter: 'reasoning_effort' is not supported with this model."}}`
		}
		return http.StatusOK, oaiOKBody
	})
	api := func() *apiclient.APIClient { return &apiclient.APIClient{URLScheme: "http", VerifySSL: false} }
	msgs := []Message{{Role: "user", Content: "hi"}}

	// A reasoning model takes the level as reasoning_effort, and no `think`.
	reasoner := newOpenAILLM("test-key", "reasoning-model", srv.URL, api()).(*openAIClient)
	if _, err := (&retryLLM{inner: reasoner}).Chat(context.Background(), msgs, WithEffort("medium")); err != nil {
		t.Fatal(err)
	}
	var first map[string]any
	json.Unmarshal(sent()[0], &first)
	if first["reasoning_effort"] != "medium" {
		t.Errorf("reasoning_effort = %v, want medium", first["reasoning_effort"])
	}
	if _, ok := first["think"]; ok {
		t.Error("the gohort-local think flag went to a hosted OpenAI endpoint alongside reasoning_effort")
	}

	// A model that refuses it: one 400, one retry without it, then never again.
	plain := &retryLLM{inner: newOpenAILLM("test-key", "plain-model", srv.URL, api()).(*openAIClient)}
	before := len(sent())
	resp, err := plain.Chat(context.Background(), msgs, WithEffort("high"))
	if err != nil {
		t.Fatalf("the refusal was not recovered from: %v", err)
	}
	if resp.Content != "ok" {
		t.Errorf("content = %q", resp.Content)
	}
	bodies := sent()[before:]
	if len(bodies) != 2 {
		t.Fatalf("%d requests for the refusing model, want the refused one and one retry", len(bodies))
	}
	if strings.Contains(string(bodies[1]), "reasoning_effort") {
		t.Errorf("the retry still carried reasoning_effort: %s", bodies[1])
	}
	before = len(sent())
	if _, err := plain.Chat(context.Background(), msgs, WithEffort("high")); err != nil {
		t.Fatal(err)
	}
	if bodies := sent()[before:]; len(bodies) != 1 || strings.Contains(string(bodies[0]), "reasoning_effort") {
		t.Errorf("the model that refused was sent reasoning_effort again (%d requests)", len(bodies))
	}

	// off never asks for reasoning.
	before = len(sent())
	if _, err := (&retryLLM{inner: reasoner}).Chat(context.Background(), msgs, WithEffort("off")); err != nil {
		t.Fatal(err)
	}
	if b := sent()[before]; strings.Contains(string(b), "reasoning_effort") {
		t.Errorf("effort off still sent reasoning_effort: %s", b)
	}
}

func TestReasoningEffortRefusalIsRecognizedNarrowly(t *testing.T) {
	if !isUnsupportedReasoningEffortErr(&APIError{StatusCode: 400, Message: "Unrecognized request argument supplied: reasoning_effort"}) {
		t.Error("the refusal is not recognized")
	}
	for _, other := range []error{
		nil,
		&APIError{StatusCode: 400, Message: "max_tokens is too large"},
		&APIError{StatusCode: 500, Message: "reasoning_effort backend crashed"},
	} {
		if isUnsupportedReasoningEffortErr(other) {
			t.Errorf("an unrelated failure was read as a reasoning_effort refusal: %v", other)
		}
	}
}

// Qwen 4's chat template takes xhigh, high, low and off, and raises on
// anything else, medium included: gohort's everyday level, so every ordinary
// call to it failed. Its refusal names the words it takes; the client learns
// them for the model, retries once with the nearest, and sends those from then
// on. A served name ("local") stays when the model behind it changes, so a
// template that then refuses a learned word puts it back on gohort's own.
func TestATemplatesOwnEffortWordsAreLearnedFromItsRefusal(t *testing.T) {
	forgetAdaptations(fieldTemplateEffort)
	t.Cleanup(func() { forgetAdaptations(fieldTemplateEffort) })

	var mu sync.Mutex
	takes := []string{"xhigh", "high", "low", "off"} // Qwen 4
	refusal := "Unexpected reasoning effort %s. Supported efforts are xhigh, high, low and off."
	srv, sent := captureServer(t, http.StatusOK, func(b []byte) (int, string) {
		var body struct {
			Kw map[string]any `json:"chat_template_kwargs"`
		}
		json.Unmarshal(b, &body)
		w, has := body.Kw["reasoning_effort"].(string)
		mu.Lock()
		defer mu.Unlock()
		if !has || slices.Contains(takes, w) {
			return http.StatusOK, oaiOKBody
		}
		msg, _ := json.Marshal(fmt.Sprintf(refusal, w))
		return http.StatusBadRequest, `{"error":{"message":` + string(msg) + `}}`
	})
	oc := newOpenAILLM("", "local", srv.URL, &apiclient.APIClient{URLScheme: "http"}).(*openAIClient)
	oc.llamacpp, oc.vllm, oc.noThinkUseKwarg = true, true, true
	llm := &retryLLM{inner: oc}
	msgs := []Message{{Role: "user", Content: "hi"}}
	effortOf := func(b []byte) any {
		var body struct {
			Kw map[string]any `json:"chat_template_kwargs"`
		}
		json.Unmarshal(b, &body)
		return body.Kw["reasoning_effort"]
	}
	call := func(level string) []any {
		t.Helper()
		before := len(sent())
		if _, err := llm.Chat(t.Context(), msgs, WithEffort(level)); err != nil {
			t.Fatalf("%s: %v", level, err)
		}
		var out []any
		for _, b := range sent()[before:] {
			out = append(out, effortOf(b))
		}
		return out
	}

	// The first medium call is refused, learned from and retried once.
	if got := call("medium"); !slices.Equal(got, []any{"medium", "high"}) {
		t.Fatalf("first medium call sent %v, want the refused medium then high", got)
	}
	// From then on the template's own words, with no refusal: each level as
	// itself where the template takes it (high is high, now that xhigh is a
	// level of its own), else the nearest above, else below.
	for level, want := range map[string]string{"medium": "high", "high": "high", "low": "low", "xhigh": "xhigh", "max": "xhigh"} {
		if got := call(level); !slices.Equal(got, []any{want}) {
			t.Errorf("%s sent %v, want just %q", level, got, want)
		}
	}
	// Thinking off still says so with enable_thinking alone: Qwen 4 raises on a
	// level beside enable_thinking=false.
	before := len(sent())
	if _, err := llm.Chat(t.Context(), msgs, WithThink(false)); err != nil {
		t.Fatal(err)
	}
	if e := effortOf(sent()[before]); e != nil {
		t.Errorf("a no-think call sent reasoning_effort %v", e)
	}
	// The Models page says what it learned.
	var row *RequestAdaptation
	for _, a := range ListRequestAdaptations() {
		if a.Field == fieldTemplateEffort && a.Subject == "local" {
			row = &a
		}
	}
	if row == nil || row.Step != "xhigh,high,low,off" || !strings.Contains(row.Sends, "medium as high") {
		t.Errorf("the learned words are not listed as such: %+v", row)
	}

	// The model behind "local" goes back to one taking gohort's own words
	// (Qwen 3.8), whose refusal names none: back to the configured words.
	mu.Lock()
	takes = []string{"low", "medium", "xhigh"}
	refusal = "Unexpected reasoning effort %s."
	mu.Unlock()
	if got := call("medium"); !slices.Equal(got, []any{"high", "medium"}) {
		t.Errorf("after the switch back, medium sent %v, want the refused high then medium", got)
	}
	if got := call("high"); !slices.Equal(got, []any{"xhigh"}) {
		t.Errorf("after the switch back, high sent %v", got)
	}
}

func TestTemplateEffortRefusalsAreReadNarrowly(t *testing.T) {
	for msg, want := range map[string][]string{
		"Unexpected reasoning effort medium. Supported efforts are xhigh, high, low and off.":           {"xhigh", "high", "low", "off"},
		"unsupported reasoning_effort value: 'medium', expected one of ('xhigh', 'high', 'low', 'off')": {"xhigh", "high", "low", "off"},
		"Unexpected reasoning effort high.":                                              nil,
		`unsupported Qwen4 reasoning_effort "medium"; expected xhigh, high, low, or off`: {"xhigh", "high", "low", "off"},
	} {
		if got := templateEffortsNamed(msg); !slices.Equal(got, want) {
			t.Errorf("%q: named %v, want %v", msg, got, want)
		}
	}
	f, _ := requestFieldFor(fieldTemplateEffort)
	for _, other := range []error{
		&APIError{StatusCode: 400, Message: "max_tokens is too large"},
		&APIError{StatusCode: 400, Message: "This model's maximum context length is 262144 tokens"},
		&APIError{StatusCode: 400, Message: "Unrecognized request argument supplied: reasoning_effort"},
		&APIError{StatusCode: 400, Message: "unsupported value for temperature; expected a number"},
	} {
		if _, moved := f.next("configured", other); moved {
			t.Errorf("an unrelated refusal moved the template's effort words: %v", other)
		}
	}
	// vLLM's encoder names the model between the words.
	if step, moved := f.next("configured", &APIError{StatusCode: 400, Message: `unsupported Qwen4 reasoning_effort "medium"; expected xhigh, high, low, or off`}); !moved || step != "xhigh,high,low,off" {
		t.Errorf("a refusal naming the model was not learned from: %q %v", step, moved)
	}
	// Nothing learned leaves gohort's own words.
	if w, ok := templateEffortWord("never-refused", effortMedium, ""); !ok || w != "medium" {
		t.Errorf("an unlearned model is sent %q", w)
	}
}

// --- llama.cpp, Gemini, Ollama -----------------------------------------------

func TestLlamacppEffortTableIsClampedByTheCeiling(t *testing.T) {
	for _, c := range []struct {
		ceiling int
		level   string
		want    int
	}{
		{0, "low", 512}, {0, "medium", 4096}, {0, "high", 8192},
		{4096, "low", 512}, {4096, "medium", 4096}, {4096, "high", 4096},
		{1024, "low", 512}, {1024, "medium", 1024}, {1024, "high", 1024},
	} {
		oc := &openAIClient{llamacpp: true, llamacppBudget: c.ceiling}
		cfg := effortCfg(WithEffort(c.level))
		resolveEffort(&cfg, "", "")
		got := oc.llamacppThinkBudget(cfg)
		if got == nil || *got != c.want {
			t.Errorf("ceiling %d, %s: budget %v, want %d", c.ceiling, c.level, fmtThinkBudget(got), c.want)
		}
	}
	// off takes the existing no-think path.
	oc := &openAIClient{llamacpp: true, llamacppBudget: 4096, noThinkSendBudget: true}
	cfg := effortCfg(WithEffort("off"))
	resolveEffort(&cfg, "", "")
	if got := oc.llamacppThinkBudget(cfg); got == nil || *got != llamacppNoThinkDefaultBudget {
		t.Errorf("effort off: budget %v, want the no-think cap %d", fmtThinkBudget(got), llamacppNoThinkDefaultBudget)
	}
	// An explicit budget still wins, clamped as before.
	cfg = effortCfg(WithEffort("high"), WithThinkBudget(300))
	resolveEffort(&cfg, "", "")
	if got := oc.llamacppThinkBudget(cfg); got == nil || *got != 300 {
		t.Errorf("explicit budget: %v, want 300", fmtThinkBudget(got))
	}
}

// The level also reaches the chat template, named the template's way. Qwen
// 3.8 reads reasoning_effort (low | medium | xhigh) and defaults to xhigh, so
// without it every thinking call reasoned at the maximum whatever the agent's
// effort said, and only the budget moved.
func TestLlamacppEffortReachesTheChatTemplate(t *testing.T) {
	oc := &openAIClient{llamacpp: true, noThinkUseKwarg: true}
	for level, want := range map[string]string{"low": "low", "medium": "medium", "high": "xhigh"} {
		cfg := effortCfg(WithEffort(level))
		resolveEffort(&cfg, "", "")
		kw := oc.llamacppChatTemplateKwargs(cfg)
		if kw["reasoning_effort"] != want || kw["enable_thinking"] != true {
			t.Errorf("%s: kwargs %v, want reasoning_effort=%q with thinking on", level, kw, want)
		}
	}
	// Off is said by enable_thinking=false; a level beside it would contradict it.
	cfg := effortCfg(WithEffort("off"))
	resolveEffort(&cfg, "", "")
	if kw := oc.llamacppChatTemplateKwargs(cfg); kw["reasoning_effort"] != nil || kw["enable_thinking"] != false {
		t.Errorf("effort off: kwargs %v, want thinking off and no level", kw)
	}
	// No effort in play, and an explicit budget (which outranks effort), both
	// leave the template's own default alone, exactly as before.
	for _, cfg := range []ChatConfig{effortCfg(), effortCfg(WithEffort("high"), WithThinkBudget(300))} {
		resolveEffort(&cfg, "", "")
		if kw := oc.llamacppChatTemplateKwargs(cfg); kw["reasoning_effort"] != nil {
			t.Errorf("no effort chosen: kwargs %v, want no reasoning_effort", kw)
		}
	}
	// And it is on the wire, inside chat_template_kwargs.
	cfg = effortCfg(WithEffort("medium"))
	resolveEffort(&cfg, "", "")
	body, _ := json.Marshal(oaiRequest{ChatTemplateKwargs: oc.llamacppChatTemplateKwargs(cfg)})
	if !strings.Contains(string(body), `"chat_template_kwargs":{"enable_thinking":true,"reasoning_effort":"medium"}`) {
		t.Errorf("request body %s, want reasoning_effort inside chat_template_kwargs", body)
	}
}

// On vLLM a budget becomes the level it stands for. vLLM ignores
// thinking_budget_tokens and a budget outranks effort, so a call that asked to
// think briefly sent neither and the template reasoned at xhigh, its default.
func TestVLLMBudgetBecomesTheEffortItStandsFor(t *testing.T) {
	oc := &openAIClient{llamacpp: true, vllm: true, noThinkUseKwarg: true}
	for budget, want := range map[int]string{256: "low", 1536: "low", 2048: "medium", 4096: "medium", 6144: "medium", 8192: "xhigh", 16000: "xhigh"} {
		cfg := effortCfg(WithEffort("high"), WithThinkBudget(budget))
		resolveEffort(&cfg, "", "")
		if kw := oc.llamacppChatTemplateKwargs(cfg); kw["reasoning_effort"] != want {
			t.Errorf("budget %d: kwargs %v, want reasoning_effort=%q", budget, kw, want)
		}
		if b := oc.llamacppThinkBudget(cfg); b != nil {
			t.Errorf("budget %d: thinking_budget_tokens %d sent to vLLM, which ignores it", budget, *b)
		}
	}
	// The deployment's global budget is the ceiling, and the tier's max effort
	// caps the level, as for an effort chosen outright.
	ceiled := &openAIClient{llamacpp: true, vllm: true, llamacppBudget: 512}
	cfg := effortCfg(WithThinkBudget(8000))
	resolveEffort(&cfg, "", "")
	if kw := ceiled.llamacppChatTemplateKwargs(cfg); kw["reasoning_effort"] != "low" {
		t.Errorf("under a 512 ceiling: kwargs %v, want low", kw)
	}
	capped := &openAIClient{llamacpp: true, vllm: true, effort: effortTier{max: "medium"}}
	cfg = effortCfg(WithThinkBudget(8000))
	resolveEffort(&cfg, "", "medium")
	if kw := capped.llamacppChatTemplateKwargs(cfg); kw["reasoning_effort"] != "medium" {
		t.Errorf("tier max medium: kwargs %v, want medium", kw)
	}
	// Thinking off stays off, with no level beside it.
	cfg = effortCfg(WithThink(false), WithThinkBudget(300))
	resolveEffort(&cfg, "", "")
	if kw := oc.llamacppChatTemplateKwargs(cfg); kw["reasoning_effort"] != nil {
		t.Errorf("thinking off: kwargs %v, want no level", kw)
	}
	// llama.cpp honours the budget itself, so it is left to do so.
	lc := &openAIClient{llamacpp: true}
	cfg = effortCfg(WithThinkBudget(300))
	resolveEffort(&cfg, "", "")
	if kw := lc.llamacppChatTemplateKwargs(cfg); kw["reasoning_effort"] != nil {
		t.Errorf("llama.cpp with a budget: kwargs %v, want no level", kw)
	}
}

func TestGeminiEffortTable(t *testing.T) {
	c := &geminiClient{thinkingBudget: 2000}
	for level, want := range map[string]int{"low": 1024, "medium": 8192, "high": 24576} {
		cfg := effortCfg(WithEffort(level))
		resolveEffort(&cfg, "", "")
		if got := c.thinkBudgetFor(cfg); got != want {
			t.Errorf("%s: thinkingBudget %d, want %d", level, got, want)
		}
	}
	if got := c.thinkBudgetFor(effortCfg(WithThink(true))); got != 2000 {
		t.Errorf("no effort: %d, want the configured 2000", got)
	}
	cfg := effortCfg(WithEffort("high"), WithThinkBudget(512))
	resolveEffort(&cfg, "", "")
	if got := c.thinkBudgetFor(cfg); got != 512 {
		t.Errorf("explicit budget: %d, want 512", got)
	}
	// off is Think=false, which the request builder turns into thinkingBudget 0
	// on Flash, exactly as DisableThinking does.
	cfg = effortCfg(WithEffort("off"))
	resolveEffort(&cfg, "", "")
	if cfg.Think == nil || *cfg.Think {
		t.Error("effort off did not turn thinking off for Gemini")
	}
}

func TestOllamaEffortIsOnOrOff(t *testing.T) {
	for level, want := range map[string]bool{"off": false, "low": true, "high": true} {
		cfg := effortCfg(WithEffort(level))
		resolveEffort(&cfg, "", "")
		if cfg.Think == nil || *cfg.Think != want {
			t.Errorf("%s: think = %v, want %v", level, cfg.Think, want)
		}
	}
}

// --- the agent loop ----------------------------------------------------------

func TestAgentLoopEffortReachesTheCall(t *testing.T) {
	run := func(cfg AgentLoopConfig) ChatConfig {
		t.Helper()
		fake := &FakeLLM{Turns: []FakeTurn{{Content: "done", Repeat: true}}}
		app := &AppCore{LLM: fake}
		if _, _, err := app.RunAgentLoop(context.Background(), []Message{{Role: "user", Content: "go"}}, cfg); err != nil {
			t.Fatalf("loop: %v", err)
		}
		return fake.Config(0)
	}
	if got := run(AgentLoopConfig{Effort: "high", MaxRounds: 2}); got.Effort != "high" {
		t.Errorf("the agent's effort did not reach the call: %q", got.Effort)
	}
	// A per-loop budget is the advanced override: effort is not sent at all.
	got := run(AgentLoopConfig{Effort: "high", ThinkBudget: 2048, MaxRounds: 2})
	if got.Effort != "" || got.ThinkBudget == nil || *got.ThinkBudget != 2048 {
		t.Errorf("with a budget: effort=%q budget=%v, want no effort and 2048", got.Effort, got.ThinkBudget)
	}
	if got := run(AgentLoopConfig{MaxRounds: 2}); got.Effort != "" {
		t.Errorf("no effort configured, but %q was sent", got.Effort)
	}
}

// A call that should not think tells each Gemini family so in the one form it
// accepts. 3.5 Flash-Lite refuses a zero budget as an invalid argument, which
// failed every no-think call to it (the admin Test among them); Gemini 3 Flash
// takes the "minimal" level instead, and the two are never sent together.
func TestGeminiThinkingOffPerFamily(t *testing.T) {
	const ok = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}`
	for model, want := range map[string]string{
		"gemini-3.5-flash-lite": `{"thinkingLevel":"minimal"}`,
		"gemini-3.1-flash-lite": `{"thinkingLevel":"minimal"}`,
		"gemini-3.5-flash":      `{"thinkingLevel":"minimal"}`,
		"gemini-2.5-flash":      `{"thinkingBudget":0}`,
		"gemini-3.1-pro":        ``,
		// An alias names no version and answers as the current model.
		"gemini-flash-lite-latest": `{"thinkingLevel":"minimal"}`,
		"gemini-pro-latest":        ``,
	} {
		srv, sent := captureServer(t, http.StatusOK, func([]byte) (int, string) { return http.StatusOK, ok })
		c := newGeminiLLM("test-key", model, false, 0, &apiclient.APIClient{URLScheme: "http", VerifySSL: false}).(*geminiClient)
		c.api.Server = strings.TrimPrefix(srv.URL, "http://")
		if _, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, WithThink(false)); err != nil {
			t.Fatalf("%s: %v", model, err)
		}
		var body struct {
			GenerationConfig struct {
				ThinkingConfig json.RawMessage `json:"thinkingConfig"`
			} `json:"generationConfig"`
		}
		json.Unmarshal(sent()[0], &body)
		if got := string(body.GenerationConfig.ThinkingConfig); got != want {
			t.Errorf("%s: thinkingConfig = %s, want %s", model, got, want)
		}
	}
}

// Gemini 3 rules (thinking levels, a thought signature on every call in
// history) follow the model's generation, and an alias names none: it gets
// them as the current generation it answers as. Older families and Gemma,
// served through the same API, do not.
func TestGeminiThirdGen(t *testing.T) {
	for model, want := range map[string]bool{
		"gemini-3.5-flash-lite":    true,
		"gemini-3.1-pro":           true,
		"gemini-flash-lite-latest": true,
		"gemini-flash-latest":      true,
		"gemini-pro-latest":        true,
		"gemini-2.5-flash":         false,
		"gemini-2.0-flash":         false,
		"gemini-1.5-pro":           false,
		"gemma-3-27b-it":           false,
	} {
		if got := geminiThirdGen(model); got != want {
			t.Errorf("geminiThirdGen(%q) = %v, want %v", model, got, want)
		}
	}
	alias := &geminiClient{model: "gemini-flash-lite-latest"}
	if got := alias.callSignature(0, ToolCall{}); got != geminiSkipSignature {
		t.Errorf("an alias's unsigned call should carry the skip signature, got %q", got)
	}
	old := &geminiClient{model: "gemini-2.5-flash"}
	if got := old.callSignature(0, ToolCall{}); got != "" {
		t.Errorf("Gemini 2.5 should get no signature, got %q", got)
	}
}

// --- xhigh and max, and the levels a model takes ----------------------------

// What a refusal teaches: the levels it names, else the ones the model was
// taken to accept without the one it refused, else nothing.
func TestARefusedEffortLevelTeachesWhatTheModelTakes(t *testing.T) {
	for _, c := range []struct {
		current, msg string
		want         string
		moved        bool
	}{
		{"any", "Unsupported value: 'reasoning_effort' does not support 'max' with this model. Supported values are: 'low', 'medium', and 'high'.", "takes:low,medium,high", true},
		{"any", "output_config.effort: 'xhigh' is not supported for this model", "takes:low,medium,high,max", true},
		{"takes:low,medium,high,max", "output_config.effort: 'max' is not supported for this model", "takes:low,medium,high", true},
		{"takes:low,medium,high", "output_config.effort: 'max' is not supported for this model", "", false},
		{"any", "output_config.effort: Extra inputs are not permitted", "", false},
		{"any", "effort must be 'low' or 'high', not 'medium'", "", false},
		{"takes:low", "output_config.effort: 'low' is not supported", "", false},
	} {
		got, moved := learnedEffortTakes(c.current, c.msg)
		if got != c.want || moved != c.moved {
			t.Errorf("%s / %q: %q %v, want %q %v", c.current, c.msg, got, moved, c.want, c.moved)
		}
	}
}

// OpenAI: a refusal of the value it was sent that names what the model takes
// is learned from and retried, and later calls send the nearest of those.
func TestOpenAILearnsTheReasoningLevelsAModelTakes(t *testing.T) {
	forgetAdaptations(fieldReasoningEffort)
	t.Cleanup(func() { forgetAdaptations(fieldReasoningEffort) })
	srv, sent := captureServer(t, http.StatusOK, func(b []byte) (int, string) {
		for _, w := range []string{`"xhigh"`, `"max"`} {
			if strings.Contains(string(b), `"reasoning_effort":`+w) {
				return http.StatusBadRequest, `{"error":{"message":"Unsupported value: 'reasoning_effort' does not support ` + strings.Trim(w, `"`) + ` with this model. Supported values are: 'low', 'medium', and 'high'."}}`
			}
		}
		return http.StatusOK, oaiOKBody
	})
	llm := &retryLLM{inner: newOpenAILLM("test-key", "o-model", srv.URL, &apiclient.APIClient{URLScheme: "http"}).(*openAIClient)}
	msgs := []Message{{Role: "user", Content: "hi"}}
	effortsFrom := func(from int) []string {
		var out []string
		for _, b := range sent()[from:] {
			var body map[string]any
			json.Unmarshal(b, &body)
			s, _ := body["reasoning_effort"].(string)
			out = append(out, s)
		}
		return out
	}
	if _, err := llm.Chat(t.Context(), msgs, WithEffort("max")); err != nil {
		t.Fatalf("the refusal was not recovered from: %v", err)
	}
	if got := effortsFrom(0); !slices.Equal(got, []string{"max", "high"}) {
		t.Errorf("max: sent %v, want the refused max then high", got)
	}
	n := len(sent())
	if _, err := llm.Chat(t.Context(), msgs, WithEffort("xhigh")); err != nil {
		t.Fatal(err)
	}
	if got := effortsFrom(n); !slices.Equal(got, []string{"high"}) {
		t.Errorf("xhigh after learning: sent %v, want just high", got)
	}
	if !strings.Contains(adaptedStep("o-model", fieldReasoningEffort), "takes:") || reasoningEffortRefused("o-model") {
		t.Error("a value refusal left the field out instead of learning the levels")
	}
}

// Claude: a refused level is retried as the nearest the model still takes,
// within the tier's cap, and the lesson stands for later calls. A thinking-off
// request that names effort is not read as one.
func TestClaudeLearnsTheEffortLevelsAModelTakes(t *testing.T) {
	forgetAdaptations(fieldEffortLevels)
	t.Cleanup(func() { forgetAdaptations(fieldEffortLevels) })
	srv, sent := captureServer(t, http.StatusOK, func(b []byte) (int, string) {
		if strings.Contains(string(b), `"effort":"xhigh"`) {
			return http.StatusBadRequest, `{"type":"error","error":{"type":"invalid_request_error","message":"output_config.effort: 'xhigh' is not supported for this model"}}`
		}
		return http.StatusOK, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	})
	api := &apiclient.APIClient{URLScheme: "http"}
	c := newAnthropicLLM("test-key", "claude-opus-4-6", api).(*anthropicClient)
	c.api.Server = strings.TrimPrefix(srv.URL, "http://")
	llm := &retryLLM{inner: c}
	msgs := []Message{{Role: "user", Content: "hi"}}
	effortsFrom := func(from int) []string {
		var out []string
		for _, b := range sent()[from:] {
			var body map[string]any
			json.Unmarshal(b, &body)
			_, _, e := thinkingOf(body)
			out = append(out, e)
		}
		return out
	}
	if _, err := llm.Chat(t.Context(), msgs, WithEffort("xhigh")); err != nil {
		t.Fatalf("the refusal was not recovered from: %v", err)
	}
	if got := effortsFrom(0); !slices.Equal(got, []string{"xhigh", "max"}) {
		t.Errorf("xhigh: sent %v, want the refused xhigh then max, the nearest above", got)
	}
	// Capped at xhigh by the tier, the nearest it takes is high.
	c.effort = effortTier{max: effortXHigh}
	n := len(sent())
	if _, err := llm.Chat(t.Context(), msgs, WithEffort("xhigh")); err != nil {
		t.Fatal(err)
	}
	if got := effortsFrom(n); !slices.Equal(got, []string{"high"}) {
		t.Errorf("xhigh under an xhigh cap: sent %v, want high", got)
	}
	// A refusal naming effort on a call with no effort in it teaches nothing.
	before := adaptedStep("claude-opus-4-6", fieldEffortLevels)
	if _, moved := noteIfEffortRefused("claude-opus-4-6", &anthThinking{Type: anthOffDisabled}, &anthOutputConfig{Effort: "low"},
		&APIError{StatusCode: 400, Message: "output_config.effort: 'low' is not supported"}); moved || adaptedStep("claude-opus-4-6", fieldEffortLevels) != before {
		t.Error("a thinking-off refusal was read as an effort level the model does not take")
	}
}

// The new levels reach the backends that size a budget, under the same
// ceilings as before, and a tier's cap keeps a template from being sent a
// word above it.
func TestXHighAndMaxReachEveryBackend(t *testing.T) {
	for _, c := range []struct {
		ceiling int
		level   string
		want    int
	}{
		{0, "xhigh", 16384}, {0, "max", 32768}, {8192, "max", 8192},
	} {
		oc := &openAIClient{llamacpp: true, llamacppBudget: c.ceiling}
		cfg := effortCfg(WithEffort(c.level))
		resolveEffort(&cfg, "", "")
		if got := oc.llamacppThinkBudget(cfg); got == nil || *got != c.want {
			t.Errorf("llama.cpp ceiling %d, %s: %v, want %d", c.ceiling, c.level, fmtThinkBudget(got), c.want)
		}
	}
	if anthEffortBudgets[effortMax] <= anthEffortBudgets[effortXHigh] || anthEffortBudgets[effortXHigh] <= anthEffortBudgets[effortHigh] {
		t.Error("Claude's budgeted shape does not grow with the level")
	}
	if geminiEffortBudgets[effortMax] < geminiEffortBudgets[effortHigh] {
		t.Error("Gemini's max spends less than high")
	}
	oc := &openAIClient{llamacpp: true, noThinkUseKwarg: true}
	for _, c := range []struct{ level, max, want string }{
		{"max", "", "xhigh"}, {"high", "", "xhigh"}, {"high", "high", "medium"}, {"max", "medium", "medium"},
	} {
		cfg := effortCfg(WithEffort(c.level))
		resolveEffort(&cfg, "", c.max)
		if kw := oc.llamacppChatTemplateKwargs(cfg); kw["reasoning_effort"] != c.want {
			t.Errorf("%s under a %q cap: template sent %v, want %s", c.level, c.max, kw["reasoning_effort"], c.want)
		}
	}
	if effortRank(effortMax) <= effortRank(effortXHigh) || effortRank(effortXHigh) <= effortRank(effortHigh) || normEffort("XHIGH") != effortXHigh {
		t.Error("the core ranks do not know the new levels")
	}
}

// Every path that sends Claude a request, plain or streamed, reads a refused
// effort level the same way: learned, and marked for a retry. A path that
// skipped it would resend the refused level on every call.
func TestEveryClaudePathLearnsARefusedEffortLevel(t *testing.T) {
	model := "us.anthropic.claude-test-adaptive"
	srv, _ := captureServer(t, http.StatusOK, func(b []byte) (int, string) {
		if strings.Contains(string(b), `"effort":"xhigh"`) {
			return http.StatusBadRequest, `{"message":"output_config.effort: 'xhigh' is not supported for this model","error":{"type":"invalid_request_error","message":"output_config.effort: 'xhigh' is not supported for this model"}}`
		}
		return http.StatusOK, `{}`
	})
	host := strings.TrimPrefix(srv.URL, "http://")
	msgs := []Message{{Role: "user", Content: "hi"}}
	for _, path := range []string{"direct", "bedrock-messages", "bedrock-invoke", "bedrock-converse"} {
		for _, stream := range []bool{false, true} {
			clearAdaptive(t)
			forgetAdaptations(fieldEffortLevels)
			noteAdaptiveThinking(model)
			noteAdaptiveThinking(bedrockModelID(model))
			api := &apiclient.APIClient{URLScheme: "http", VerifySSL: false}
			var llm LLM
			var err error
			switch path {
			case "direct":
				c := newAnthropicLLM("test-key", model, api).(*anthropicClient)
				c.api.Server = host
				llm = c
			case "bedrock-messages":
				llm, err = newBedrockLLM(bedrockAuth{bearer: "t"}, model, "us-west-2", host, api)
			case "bedrock-invoke":
				llm, err = newBedrockRuntimeLLM(bedrockAuth{bearer: "t"}, model, "us-west-2", host, api)
			case "bedrock-converse":
				llm, err = newBedrockConverseLLM(bedrockAuth{bearer: "t"}, model, "us-west-2", host, api)
			}
			if err != nil {
				t.Fatal(err)
			}
			if stream {
				_, err = llm.ChatStream(t.Context(), msgs, func(string) {}, WithEffort("xhigh"))
			} else {
				_, err = llm.Chat(t.Context(), msgs, WithEffort("xhigh"))
			}
			var retry adaptedRetry
			if !errors.As(err, &retry) || retry.field != fieldEffortLevels {
				t.Errorf("%s stream=%v: the refusal was not marked for a retry: %v", path, stream, err)
			}
			if learned := adaptedStep(model, fieldEffortLevels); learned != "takes:low,medium,high,max" {
				t.Errorf("%s stream=%v: learned %q, want the levels without xhigh", path, stream, learned)
			}
		}
	}
	clearAdaptive(t)
	forgetAdaptations(fieldEffortLevels)
}

// Muse Glimmer's chat template does not read enable_thinking and has no off:
// asked not to think, it reasons at its default level, its highest. The
// client learns that from what the model did (a thinking-off reply that is
// mostly reasoning) and holds it to its lowest level from then on. Qwen 4's
// template refuses a level beside enable_thinking=false: that refusal puts
// the model back on enable_thinking alone, and keeps it there.
func TestAModelThatReasonsWithThinkingOffIsHeldToItsLowestLevel(t *testing.T) {
	forgetAdaptations(fieldTemplateOff)
	forgetAdaptations(fieldTemplateEffort)
	t.Cleanup(func() { forgetAdaptations(fieldTemplateOff); forgetAdaptations(fieldTemplateEffort) })

	var mu sync.Mutex
	refuseBoth := false // Qwen 4: a level beside enable_thinking=false is a conflict
	reasoned := `{"choices":[{"message":{"content":"ok","reasoning_content":"thinking"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":700,"completion_tokens_details":{"reasoning_tokens":600}}}`
	srv, sent := captureServer(t, http.StatusOK, func(b []byte) (int, string) {
		var body struct {
			Kw map[string]any `json:"chat_template_kwargs"`
		}
		json.Unmarshal(b, &body)
		_, level := body.Kw["reasoning_effort"]
		mu.Lock()
		defer mu.Unlock()
		if refuseBoth && level && body.Kw["enable_thinking"] == false {
			return http.StatusBadRequest, `{"error":{"message":"conflict thinking settings: enable_thinking=False reasoning_effort='low'"}}`
		}
		if level {
			return http.StatusOK, oaiOKBody
		}
		return http.StatusOK, reasoned
	})
	oc := newOpenAILLM("", "local", srv.URL, &apiclient.APIClient{URLScheme: "http"}).(*openAIClient)
	oc.llamacpp, oc.vllm, oc.noThinkUseKwarg = true, true, true
	llm := &retryLLM{inner: oc}
	msgs := []Message{{Role: "user", Content: "hi"}}
	kwargs := func(b []byte) map[string]any {
		var body struct {
			Kw map[string]any `json:"chat_template_kwargs"`
		}
		json.Unmarshal(b, &body)
		return body.Kw
	}
	last := func() map[string]any { return kwargs(sent()[len(sent())-1]) }
	off := func() map[string]any {
		t.Helper()
		if _, err := llm.Chat(t.Context(), msgs, WithThink(false)); err != nil {
			t.Fatal(err)
		}
		return last()
	}

	// Some reasoning in a reply that is mostly answer is not taken for it.
	no := false
	oc.noteThinkOffIgnored(ChatConfig{Model: "local", Think: &no}, 1000, 300)
	if got := adaptedStep("local", fieldTemplateOff); got != "configured" {
		t.Fatalf("a reply mostly answer moved the model to %q", got)
	}
	if kw := off(); kw["reasoning_effort"] != nil || kw["enable_thinking"] != false {
		t.Fatalf("the first thinking-off call sent %v, want enable_thinking=false alone", kw)
	}
	if got := adaptedStep("local", fieldTemplateOff); got != templateOffLowest {
		t.Fatalf("a mostly-reasoning reply with thinking off left the model on %q", got)
	}
	if kw := off(); kw["reasoning_effort"] != "low" || kw["enable_thinking"] != false {
		t.Fatalf("after it reasoned anyway, a thinking-off call sent %v, want its lowest level beside enable_thinking=false", kw)
	}
	// A call with thinking on is untouched by it.
	if _, err := llm.Chat(t.Context(), msgs, WithThink(true)); err != nil {
		t.Fatal(err)
	}
	if kw := last(); kw["enable_thinking"] != true || kw["reasoning_effort"] != nil {
		t.Errorf("a thinking call sent %v", kw)
	}

	// The model behind the name is now one that refuses the pair.
	mu.Lock()
	refuseBoth = true
	mu.Unlock()
	before := len(sent())
	if _, err := llm.Chat(t.Context(), msgs, WithThink(false)); err != nil {
		t.Fatalf("the refused pair was not retried without the level: %v", err)
	}
	if got := adaptedStep("local", fieldTemplateOff); got != templateOffKept {
		t.Fatalf("after the template refused the pair, the model is on %q", got)
	}
	if kw := last(); kw["reasoning_effort"] != nil || len(sent())-before != 2 {
		t.Errorf("the retry sent %v after %d call(s)", kw, len(sent())-before)
	}
	// And a reply that reasons does not move it back.
	if kw := off(); kw["reasoning_effort"] != nil {
		t.Errorf("a model that refused the pair was sent it again: %v", kw)
	}
	if got := adaptedStep("local", fieldTemplateOff); got != templateOffKept {
		t.Errorf("a reasoning reply moved a model that refused the pair to %q", got)
	}
}
