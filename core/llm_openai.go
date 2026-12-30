package core

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cmcoffee/gohort/core/effort"
	"github.com/cmcoffee/gohort/core/flows"
	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/snugforge/apiclient"
	"github.com/cmcoffee/snugforge/iotimeout"

	"github.com/cmcoffee/gohort/core/textutil"
)

func visionMaxDim() int { return TuneInt("tune_vision_max_dim") }      // longest side for images sent to LLM
func visionJQQual() int { return TuneInt("tune_vision_jpeg_quality") } // JPEG quality for resized images

func init() {
	RegisterTunable(TunableSpec{Key: "tune_vision_max_dim", Category: "Model calls", Label: "Vision image max dimension", Help: "Longest-side pixel cap for images downscaled before sending to the LLM.", Kind: KindInt, Default: 1024, Min: 256, Max: 4096})
	RegisterTunable(TunableSpec{Key: "tune_vision_jpeg_quality", Category: "Model calls", Label: "Vision JPEG quality", Help: "JPEG quality (1-100) for resized images sent to the LLM.", Kind: KindInt, Default: 82, Min: 30, Max: 100})
}

// LLM API clients apply iotimeout.NewReadCloser to every response body using
// c.api.RequestTimeout as the per-read idle timeout. These defaults give:
//   - llmConnectTimeout:  dial + TLS handshake cap
//   - llmRequestTimeout:  fallback request timeout used by Gemini / model
//     listing endpoints. Chat calls go through
//     newLLMAPIClient (in llm.go) which honors the
//     operator-configured request_timeout_seconds and
//     falls back to 12 min when unset.
func llmConnectTimeout() time.Duration { return TuneDuration("tune_llm_connect_timeout") }
func llmRequestTimeout() time.Duration { return TuneDuration("tune_llm_request_timeout") }

// llmVisionRequestTimeout caps a single NON-STREAMING vision call (images or
// videos in the prompt). Vision rounds disable thinking and produce short
// factual answers, so they normally finish in seconds — but they are also the
// calls observed to hang without ever returning headers when the server is
// busy (280KB body queued behind a long prefill: 4m39s of silence until the
// channel turn's whole 10-minute budget died with no retry ever attempted).
// A tight budget here converts that hang into a fast failure the retry
// wrapper can actually act on.
func llmVisionRequestTimeout() time.Duration { return TuneDuration("tune_llm_vision_request_timeout") }

func init() {
	RegisterTunable(TunableSpec{Key: "tune_llm_connect_timeout", Category: "Model calls", Label: "LLM connect timeout", Help: "Dial + TLS handshake cap for LLM API connections.", Kind: KindSeconds, Default: 10, Min: 2, Max: 60})
	RegisterTunable(TunableSpec{Key: "tune_llm_request_timeout", Category: "Model calls", Label: "LLM request timeout (fallback)", Help: "Fallback per-request timeout for LLM endpoints when request_timeout_seconds is unset.", Kind: KindMinutes, Default: 12, Min: 1, Max: 60})
	RegisterTunable(TunableSpec{Key: "tune_llm_vision_request_timeout", Category: "Model calls", Label: "LLM vision request timeout", Help: "Total budget for a single non-streaming vision call, one whose prompt contains images.",
		Detail: "Video frames count too. Vision rounds skip thinking and normally answer in seconds; a hung one otherwise burns the caller's whole turn budget before a retry can happen. It only tightens the general request timeout, never extends it.", Kind: KindSeconds, Default: 120, Min: 15, Max: 1800})
}

const (
	openAIEndpoint = "https://api.openai.com/v1"
	ollamaEndpoint = "http://localhost:11434/v1"
)

// fmtThink stringifies a *bool Think flag as "true", "false", or "default"
// (when nil). Plain %v on a *bool prints a pointer address, which is noise.
func fmtThink(p *bool) string {
	if p == nil {
		return "default"
	}
	if *p {
		return "true"
	}
	return "false"
}

// fmtThinkBudget renders the resolved reasoning budget for the request-debug
// line. "omitted" means the field is NOT in the body (nil) — so llama.cpp
// applies no per-request cap — which is the tell when reasoning runs unbounded.
func fmtThinkBudget(p *int) string {
	if p == nil {
		return "omitted"
	}
	return fmt.Sprintf("%d", *p)
}

// thinkBlockRE matches <think>...</think> blocks that thinking models
// embed in content when using the OpenAI-compatible endpoint.
var thinkBlockRE = regexp.MustCompile(`(?s)<think>.*?</think>\s*`)

// thinkUnclosedRE matches truncated <think> blocks where the model hit
// the token limit before emitting </think>.
var thinkUnclosedRE = regexp.MustCompile(`(?s)^<think>.*`)

// StripThinkTags defensively removes thinking-channel delimiters and the
// reasoning they wrap from a content string. It handles every leak shape seen
// from llama.cpp + Qwen thinking models, not just the leading/whole-block cases:
//
//   - a full <think>...</think> block anywhere → removed
//   - an unclosed <think> (token limit hit) → everything from it onward is
//     reasoning, cut to that point
//   - an orphan </think> with no opener (server split the opener into
//     reasoning_content but leaked the closer + preceding text) → everything
//     up to and including the last </think> is reasoning, dropped
//
// Returns the cleaned text and whether any think delimiter was present. The
// bool is a signal that upstream thinking-channel separation failed; callers
// at user-facing boundaries (e.g. phantom outbound) should log it.
func StripThinkTags(s string) (string, bool) {
	if !strings.Contains(s, "<think>") && !strings.Contains(s, "</think>") {
		return s, false
	}
	// Full blocks anywhere.
	s = thinkBlockRE.ReplaceAllString(s, "")
	// Unclosed opener: reasoning runs from it to the end.
	if i := strings.Index(s, "<think>"); i >= 0 {
		s = s[:i]
	}
	// Orphan closer (no opener). The answer is normally AFTER it
	// (reasoning</think>answer). But a stray TRAILING closer — "answer</think>"
	// with nothing after, or the no-think degeneration "answer</think>answer"
	// where the model duplicated the answer across both channels — means the
	// answer is BEFORE it. Keep whichever side has content, favoring the after
	// side when both do (and collapsing the duplicate to one copy).
	if i := strings.LastIndex(s, "</think>"); i >= 0 {
		if after := strings.TrimSpace(s[i+len("</think>"):]); after != "" {
			s = after
		} else {
			s = strings.TrimSpace(s[:i])
		}
	}
	// Backstop: never let any delimiter survive, even pathological multi-tag
	// inputs (accepting that those may concatenate text — no tag is the
	// invariant that matters).
	s = strings.ReplaceAll(s, "</think>", "")
	s = strings.ReplaceAll(s, "<think>", "")
	return strings.TrimSpace(s), true
}

// thinkTagOutsideCode reports whether a think delimiter appears OUTSIDE
// inline-backtick spans and ``` fences. A genuine leak has raw tags in prose
// (strip it); an answer that merely DISCUSSES think tags carries them inside
// code markup (leave it alone — StripThinkTags' keep-one-side heuristics would
// clip legitimate content around them). The masking is a line-tolerant
// approximation: fenced blocks are removed first, then inline spans; good
// enough for a boundary guard whose false-negative cost is one cosmetic leak.
var (
	codeFenceRE  = regexp.MustCompile("(?s)```.*?```")
	inlineCodeRE = regexp.MustCompile("`[^`\n]*`")
)

func thinkTagOutsideCode(s string) bool {
	if !strings.Contains(s, "<think>") && !strings.Contains(s, "</think>") {
		return false
	}
	masked := codeFenceRE.ReplaceAllString(s, "")
	masked = inlineCodeRE.ReplaceAllString(masked, "")
	return strings.Contains(masked, "<think>") || strings.Contains(masked, "</think>")
}

// openAIClient implements the LLM interface for OpenAI-compatible APIs.
type openAIClient struct {
	apiKey               string
	model                string
	endpoint             string
	api                  *apiclient.APIClient
	streamIdleTimeout    time.Duration // Idle-read deadline for streaming chat calls; zero falls back to DefaultStreamIdleTimeout.
	ollama               bool          // true for a local Ollama endpoint
	llamacpp             bool          // true when provider is llama.cpp server, or vLLM (see vllm)
	vllm                 bool          // vLLM: the llama.cpp path (chat_template_kwargs, the local scheduler) without thinking_budget_tokens, which vLLM ignores.
	mlx                  bool          // MLX's server on a Mac: the llama.cpp path, named for its own logs.
	lmstudio             bool          // LM Studio's server: the llama.cpp path, named for its own logs.
	ownServer            bool          // a server of its own (LLMProviderConfig.SeparateServer): skips the process-wide local queue
	llamacppBudget       int           // llama.cpp: default thinking_budget_tokens (0 = server default, >0 = limit)
	contextSize          int           // Ollama num_ctx; 0 uses ollamaDefaultCtx
	disableThinking      bool          // master override forcing think=false / thinking_budget_tokens=0 on every call.
	nativeTools          bool          // When true, send native tool specs. When false, strip them (tools handled via text prompts at agent loop level).
	thinkingBudget       int           // Gemini thinking budget tokens (see llm_gemini.go); ignored by other providers.
	noThinkUseKwarg      bool          // llama.cpp: send chat_template_kwargs.enable_thinking=false on no-think calls.
	noThinkSendBudget    bool          // llama.cpp: send thinking_budget_tokens cap on no-think calls.
	noThinkPrependSystem bool          // llama.cpp: prepend "/no_think " to system prompt on no-think calls.
	noThinkPrependUser   bool          // llama.cpp: prepend "/no_think " to last user message on no-think calls.
	noThinkBudget        int           // llama.cpp: budget value when noThinkSendBudget is true. 0 falls back to llamacppNoThinkDefaultBudget.
	effort               effortTier    // the tier's default and maximum effort; see resolveEffort.
}

// llamacppNoThinkDefaultBudget is the thinking_budget_tokens cap used
// when WithThink(false) is honored via the budget strategy and the
// operator hasn't set an explicit NoThinkBudget. Sized to give the
// model enough runway for short classifier-style prompts (chat title,
// flip detect, verifier) without ballooning latency.
const llamacppNoThinkDefaultBudget = 512

// isOllama reports whether this client is talking to an Ollama instance.
func (c *openAIClient) isOllama() bool {
	return c.ollama
}

// isLocal reports whether this client is talking to a local inference
// server (llama.cpp or Ollama). Used to drop max_tokens caps from the
// payload — local servers have no per-token billing or rate limit, so
// caller-supplied caps are almost always defensive/legacy and have a
// nasty failure mode (clipping structured output mid-string when the
// caller underestimates the response size). Cloud providers (real
// OpenAI, Anthropic) keep enforcing the cap as a billing guard.
func (c *openAIClient) isLocal() bool {
	return c.llamacpp || c.ollama
}

// localMaxTokens is the max_tokens a call to this local server carries
// (localOutputCap), or none when it might not fit beside the prompt: vLLM
// refuses a request whose prompt and max_tokens pass its window, in words
// gohort reads as the prompt being too long. The prompt is an estimate that
// leaves out tool schemas, so a cap is sent only within three quarters of the
// window; past that the call goes uncapped, as every local call did before.
func (c *openAIClient) localMaxTokens(cfg ChatConfig, messages []Message) int {
	n := localOutputCap(cfg)
	if n == 0 {
		return 0
	}
	if estimatePromptTokens(messages, cfg.SystemPrompt)+n > c.ContextSize()*3/4 {
		return 0
	}
	return n
}

// provider returns the log tag for this client.
func (c *openAIClient) provider() string {
	if c.vllm {
		return "vllm"
	}
	if c.mlx {
		return "mlx"
	}
	if c.lmstudio {
		return "lmstudio"
	}
	if c.llamacpp {
		return "llama.cpp"
	}
	return "openai"
}

// resolveNoThinkBudget returns the thinking_budget_tokens value to send
// when noThinkSendBudget is true. Explicit operator setting wins;
// otherwise the package default applies.
func (c *openAIClient) resolveNoThinkBudget() int {
	if c.noThinkBudget > 0 {
		return c.noThinkBudget
	}
	return llamacppNoThinkDefaultBudget
}

// isQwen3Unified reports whether the model name matches a Qwen 3 unified
// (think + non-think) variant on llama.cpp. The no-think scaffold bug
// is specific to this family — DeepSeek-R1, Llama, GLM, and Qwen
// Instruct-only variants (e.g. Qwen3-*-Instruct-2507) are unaffected.
func isQwen3Unified(model string) bool {
	m := strings.ToLower(model)
	if !strings.Contains(m, "qwen3") && !strings.Contains(m, "qwen-3") && !strings.Contains(m, "qwen3.5") && !strings.Contains(m, "qwen3.6") {
		return false
	}
	// Instruct-only variants are non-thinking by training and don't
	// have the scaffold issue. Treat them as not-unified.
	if strings.Contains(m, "instruct") {
		return false
	}
	return true
}

// llamacppThinkBudget returns the thinking_budget_tokens value for a llama.cpp
// request, or nil to omit. On no-think calls (cfg.Think=&false), respects
// the operator-controlled NoThinkSendBudget toggle: when true, sends a
// hard cap (resolveNoThinkBudget); when false, omits and the model is
// expected to honor the soft signals (kwarg / directive) instead.
func (c *openAIClient) llamacppThinkBudget(cfg ChatConfig) *int {
	// vLLM ignores thinking_budget_tokens (measured: a 128-token budget still
	// thought for thousands), so sending one would only pad max_tokens for a
	// cap nothing enforces. Thinking depth there is reasoning_effort's job.
	if c.vllm {
		return nil
	}
	if cfg.Think != nil && !*cfg.Think {
		if c.noThinkSendBudget {
			b := c.resolveNoThinkBudget()
			return &b
		}
		// Operator turned off the budget cap — fall through to legacy
		// per-call/global logic so they can still override per-call.
	}
	// Per-call budget override (per-agent / per-route). The admin-configured
	// global budget (c.llamacppBudget) is a hard CEILING, not just a default:
	// an agent or route may request a SMALLER budget but never a larger one
	// than the deployment allows, so a request above the ceiling is clamped
	// down to it. A zero global means "no ceiling" (defer to the server) — the
	// request passes through unclamped.
	if cfg.ThinkBudget != nil && *cfg.ThinkBudget > 0 {
		b := *cfg.ThinkBudget
		if c.llamacppBudget > 0 && b > c.llamacppBudget {
			b = c.llamacppBudget
		}
		return &b
	}
	// An effort level, from the table below. The admin global is the same
	// hard ceiling here as for an explicit budget: effort picks a size, the
	// deployment still decides the most anything may spend.
	if b, ok := llamacppEffortBudgets[cfg.Effort]; ok {
		if c.llamacppBudget > 0 && b > c.llamacppBudget {
			b = c.llamacppBudget
		}
		return &b
	}
	// Global configured budget.
	if c.llamacppBudget > 0 {
		return &c.llamacppBudget
	}
	// No client-side cap — defer to the llama-server's launch-time
	// --reasoning-budget config. Apps that need a tighter cap should
	// pass WithThinkBudget(n) per-call, or operators can set the
	// global llamacppBudget via config / admin UI.
	return nil
}

// llamacppEffortBudgets is what an effort level buys on llama.cpp. Sized for
// Qwen, which fills whatever it is given. Medium is 4096, the allowance found
// to be the model's practical sweet spot, so the everyday default reasons that
// much; high is 8192, the model card's safe ceiling, for the turns that need
// it; low stays at the allowance the no-think path already trusts for short
// classifier-style calls, which are what ask for it. Xhigh and max double it
// twice, for the rare turn worth that much. The tier's thinking budget is
// still the hard ceiling: high reaches 8192, and max 32768, only where that
// is set at least that high.
var llamacppEffortBudgets = map[string]int{
	effortLow:    512,
	effortMedium: 4096,
	effortHigh:   8192,
	effortXHigh:  16384,
	effortMax:    32768,
}

// templateEffortDefault is the words a chat template is assumed to take for
// its reasoning level until one refuses and names its own: Qwen 3.8's (low,
// medium, xhigh), the first template that took one. A level is sent as the
// nearest of these (effort.Word), so High goes as xhigh here unless the tier
// caps effort below it. Off is not among them; enable_thinking=false says it.
var templateEffortDefault = []string{effortLow, effortMedium, effortXHigh}

// fieldTemplateEffort is the words a chat template takes for its reasoning
// level (chat_template_kwargs.reasoning_effort, on llama.cpp and vLLM):
// templateEffortLevels ("configured") until a template refuses one and names
// the ones it takes, then those, kept as the step ("xhigh,high,low,off").
// Qwen 3.8 takes low, medium and xhigh; Qwen 4 takes xhigh, high, low and off
// and raises on medium, gohort's everyday level, so every ordinary call to it
// failed. A served name ("local") stays when the model behind it changes, so
// a list that is refused in turn goes back to the configured words.
const fieldTemplateEffort = "template_effort"

// fieldTemplateOff is how a thinking-off call reaches a chat template:
// enable_thinking=false alone (the top step, "configured"), or with the
// template's lowest reasoning level beside it ("lowest"). Muse Glimmer's
// template has no off and does not read enable_thinking: it reasons at its
// default level, its highest, so every thinking-off call to it (the checks,
// quote extraction, triage) reasoned at length. Qwen 4's honours
// enable_thinking=false and raises on any level but off beside it.
//
// So a subject moves to "lowest" on what a model DID, not on a refusal: a
// thinking-off reply that is mostly reasoning (noteThinkOffIgnored). If the
// template then refuses the pair, it moves to "kept" (enable_thinking alone
// again), where a reasoning reply no longer moves it, so it cannot swing
// between the two.
const fieldTemplateOff = "template_off"

const (
	templateOffLowest = "lowest"
	templateOffKept   = "kept"
)

// templateOffReasoned is the reasoning a thinking-off reply may carry before
// its template is taken not to read enable_thinking=false: more than this,
// and more than half the reply. Qwen 4 with thinking off averaged 47 output
// tokens a call; Glimmer averaged 566, most of it reasoning.
const templateOffReasoned = 256

// templateOffWord is the level a thinking-off call to model carries beside
// enable_thinking=false, and false when it carries none.
func templateOffWord(model string) (string, bool) {
	if adaptedStep(model, fieldTemplateOff) != templateOffLowest {
		return "", false
	}
	return templateEffortWord(model, effortLow, "")
}

// noteThinkOffIgnored moves model to "lowest" when a thinking-off reply was
// mostly reasoning: its template did not read enable_thinking=false.
func (c *openAIClient) noteThinkOffIgnored(cfg ChatConfig, output, reasoning int) {
	if !c.llamacpp || cfg.Think == nil || *cfg.Think || cfg.DecidePrefix != "" {
		return
	}
	if reasoning <= templateOffReasoned || reasoning*2 <= output {
		return
	}
	if adaptedStep(cfg.Model, fieldTemplateOff) != "configured" {
		return
	}
	setAdaptedStep(cfg.Model, fieldTemplateOff, templateOffLowest,
		fmt.Errorf("asked not to think, it reasoned for %d of the %d tokens it wrote: its chat template does not read enable_thinking=false", reasoning, output))
}

func init() {
	registerRequestField(requestField{
		key: fieldTemplateOff,
		top: "configured",
		next: func(current string, err error) (string, bool) {
			var api *APIError
			if current != templateOffLowest || !errors.As(err, &api) || api.StatusCode != http.StatusBadRequest {
				return "", false
			}
			msg := strings.ToLower(api.Message)
			if strings.Contains(msg, "enable_thinking") || strings.Contains(msg, "reasoning_effort") || strings.Contains(msg, "reasoning effort") {
				return templateOffKept, true
			}
			return "", false
		},
		said: func(model, _, to string, _ error) {
			if to == templateOffKept {
				Log("[llm] %s: its chat template refused a reasoning level beside enable_thinking=false: sending enable_thinking=false alone again", model)
				return
			}
			Warn("[llm] %s: asked not to think, it reasoned anyway: its chat template does not read enable_thinking=false, so thinking-off calls now carry its lowest reasoning level too", model)
		},
		label: "Thinking off (chat template)",
		sends: func(step string) string {
			if step == templateOffKept {
				return "enable_thinking=false alone: it refused its lowest reasoning level beside it"
			}
			return "enable_thinking=false and its lowest reasoning level, since it reasoned with thinking off"
		},
	})
}

// templateEffortRefusedRE is a template refusing the reasoning level it was
// given: Qwen 4's template ("Unexpected reasoning effort medium") and its
// encoder ("unsupported reasoning_effort value", and with the model named
// between: "unsupported Qwen4 reasoning_effort").
var templateEffortRefusedRE = regexp.MustCompile(`(?i)(unexpected|unsupported|invalid|unknown)\s+(?:[\w.-]+\s+)?reasoning[ _]effort`)

// templateEffortListRE finds the words a refusal says it takes: "Supported
// efforts are xhigh, high, low and off", "expected one of ('xhigh', 'high')",
// "expected xhigh, high, low, or off".
var templateEffortListRE = regexp.MustCompile(`(?i)(?:supported (?:efforts|values|levels) are|\bexpected(?: one of)?|must be one of)\s*:?\s*([^.\n]*)`)

// templateEffortsNamed is the words a template's refusal names, in its order.
func templateEffortsNamed(msg string) []string {
	m := templateEffortListRE.FindStringSubmatch(msg)
	if m == nil {
		return nil
	}
	var out []string
	for _, w := range regexp.MustCompile(`[a-z]+`).FindAllString(strings.ToLower(m[1]), -1) {
		if w == "and" || w == "or" {
			continue
		}
		dup := false
		for _, o := range out {
			dup = dup || o == w
		}
		if !dup {
			out = append(out, w)
		}
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

// templateEffortWord is the word to send model for level, no higher than
// ceiling, and false when the template takes none that fits, which leaves the
// template its own default.
func templateEffortWord(model, level, ceiling string) (string, bool) {
	takes := templateEffortDefault
	if step := adaptedStep(model, fieldTemplateEffort); step != "" && step != "configured" {
		takes = strings.Split(step, ",")
	}
	return effort.Word(takes, level, ceiling)
}

// effortLevelsTop is every thinking level, the words a model that has refused
// none is taken to accept.
var effortLevelsTop = []string{effortLow, effortMedium, effortHigh, effortXHigh, effortMax}

// effortTakesStep and effortTakesOf write and read a field's step that holds
// the words a model was seen to take ("takes:low,medium,high"); nil when the
// step holds none.
func effortTakesStep(takes []string) string { return "takes:" + strings.Join(takes, ",") }

func effortTakesOf(step string) []string {
	if rest, ok := strings.CutPrefix(step, "takes:"); ok && rest != "" {
		return strings.Split(rest, ",")
	}
	return nil
}

// effortQuotedRE finds a reasoning level quoted in a refusal: the value it
// refused, as in "does not support 'max' with this model".
var effortQuotedRE = regexp.MustCompile("(?i)[\x60'\"](none|minimal|low|medium|high|xhigh|max)[\x60'\"]")

// learnedEffortTakes is the step a model moves to when it refuses the effort
// level it was sent: the levels its refusal names, else the ones it was
// taken to accept without the one it refused. False when the refusal names
// neither, or teaches nothing new.
func learnedEffortTakes(current, msg string) (string, bool) {
	if takes := templateEffortsNamed(msg); takes != nil {
		step := effortTakesStep(takes)
		return step, step != current
	}
	refused := map[string]bool{}
	for _, m := range effortQuotedRE.FindAllStringSubmatch(msg, -1) {
		refused[strings.ToLower(m[1])] = true
	}
	if len(refused) != 1 {
		return "", false
	}
	have := effortTakesOf(current)
	if have == nil {
		have = effortLevelsTop
	}
	var keep []string
	for _, w := range have {
		if !refused[w] {
			keep = append(keep, w)
		}
	}
	if len(keep) == len(have) || len(keep) == 0 {
		return "", false
	}
	return effortTakesStep(keep), true
}

func init() {
	registerRequestField(requestField{
		key: fieldTemplateEffort,
		top: "configured",
		next: func(current string, err error) (string, bool) {
			var api *APIError
			if !errors.As(err, &api) || api.StatusCode < 400 || !templateEffortRefusedRE.MatchString(api.Message) {
				return "", false
			}
			if takes := templateEffortsNamed(api.Message); takes != nil {
				if step := strings.Join(takes, ","); step != current {
					return step, true
				}
				return "", false
			}
			if current != "configured" {
				return "configured", true
			}
			return "", false
		},
		said: func(model, _, to string, _ error) {
			if to == "configured" {
				Log("[llm] %s: its chat template refused the reasoning levels it named before: sending gohort's own (low, medium, xhigh) again", model)
				return
			}
			Log("[llm] %s: its chat template takes the reasoning levels %s: sending the nearest of those from now on", model, strings.ReplaceAll(to, ",", ", "))
		},
		label: "Reasoning level words (chat template)",
		sends: func(step string) string {
			if step == "configured" {
				return "gohort's own: low, medium, xhigh"
			}
			var parts []string
			for _, lvl := range effortLevelsTop {
				if w, ok := effort.Word(strings.Split(step, ","), lvl, ""); ok {
					parts = append(parts, lvl+" as "+w)
				}
			}
			return "the template's own: " + strings.Join(parts, ", ")
		},
	})
}

// vllmBudgetEffort is the effort level a thinking budget stands for on vLLM,
// or "" when there is none to read. A budget outranks effort (resolveEffort),
// and vLLM ignores the budget, so a call that asked to think briefly (a
// 256-token judge call) sent neither and got the template's default, its
// costliest. The budget's intent carries across instead: the thresholds sit
// between llamacppEffortBudgets' sizes, so the two tables round-trip. The
// deployment's global budget is still the ceiling, and the tier's max effort
// still caps the level.
func (c *openAIClient) vllmBudgetEffort(cfg ChatConfig) string {
	if !c.vllm || cfg.Effort != "" || cfg.ThinkBudget == nil || *cfg.ThinkBudget <= 0 || (cfg.Think != nil && !*cfg.Think) {
		return ""
	}
	b := *cfg.ThinkBudget
	if c.llamacppBudget > 0 && b > c.llamacppBudget {
		b = c.llamacppBudget
	}
	level := effortHigh
	switch {
	case b <= 1536:
		level = effortLow
	case b <= 6144:
		level = effortMedium
	}
	if m := normEffort(c.effort.max); m != "" && effortRank(level) > effortRank(m) {
		level = m
	}
	if level == effortOff {
		return ""
	}
	return level
}

// reasoning_effort is OpenAI's own dial, and only reasoning models take it:
// the rest answer a 400 that names the parameter. Which models those are is not
// derivable from the id in a way that keeps working, so the field is sent and
// the model is BELIEVED when it refuses - the same bargain the Anthropic client
// makes over thinking shapes (noteAdaptiveThinking). One 400, once per model
// per process.
//
// A request field (request_adapt.go): sent until the model refuses it, then
// left out.
const fieldReasoningEffort = "reasoning_effort"

func init() {
	registerRequestField(requestField{
		key: fieldReasoningEffort,
		top: "send",
		// A refusal naming the levels the model takes, or the one it was
		// sent, teaches those (learnedEffortTakes); any other refusal of the
		// field leaves it out, as a model that takes no reasoning_effort.
		next: func(current string, err error) (string, bool) {
			if current == "omit" || !isUnsupportedReasoningEffortErr(err) {
				return "", false
			}
			var api *APIError
			errors.As(err, &api)
			if step, ok := learnedEffortTakes(current, api.Message); ok {
				return step, true
			}
			return "omit", true
		},
		said: func(model, _, to string, _ error) {
			if takes := effortTakesOf(to); takes != nil {
				Log("[llm] %s takes reasoning_effort %s: sending the nearest of those from now on", model, strings.Join(takes, ", "))
				return
			}
			Log("[llm] %s does not take reasoning_effort: leaving it out for this model", model)
		},
		label: "reasoning_effort",
		sends: func(step string) string {
			if takes := effortTakesOf(step); takes != nil {
				return "the nearest of: " + strings.Join(takes, ", ")
			}
			return "nothing: the field is left out"
		},
	})
}

// fieldContinueFinal is how a decision (ChatConfig.DecidePrefix) is put to a
// model: its reply pre-started and continued by one token (continue_final_
// message), until the model's chat template refuses that; vLLM's Qwen4
// renderers do, Rust and Python alike ("qwen4 renderer does not support
// continue_final_message"). Then it is asked to begin its reply with the
// prefix, and the decision is read at the position after it.
const fieldContinueFinal = "continue_final_message"

func init() {
	registerRequestField(requestField{
		key: fieldContinueFinal,
		top: "continue",
		next: func(current string, err error) (string, bool) {
			if current == "continue" && isContinueFinalRefusedErr(err) {
				return "instruct", true
			}
			return "", false
		},
		said: func(model, _, _ string, _ error) {
			Log("[llm] %s cannot continue a pre-started reply: decisions ask it to begin with the prefix instead", model)
		},
		label: "A pre-started reply (continue_final_message), for quick decisions",
		sends: func(string) string {
			return "an instruction to begin the reply with the same words; the decision is read at the token after them"
		},
	})
}

// decideInstructed reports whether this model's decisions go by instruction
// rather than a pre-started reply.
func decideInstructed(model string) bool {
	return adaptedStep(model, fieldContinueFinal) == "instruct"
}

// isContinueFinalRefusedErr reports whether a 400 refused continuing the
// final message.
func isContinueFinalRefusedErr(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusBadRequest {
		return false
	}
	msg := strings.ToLower(ae.Message)
	return strings.Contains(msg, "continue_final_message") || strings.Contains(msg, "does not support continuing")
}

// decideInstructedTokens is how far an instructed decision may run: the
// prefix, the token after it, and room for a model that adds a word first.
const decideInstructedTokens = 16

// tokenAfterPrefix is the position, among the reply's tokens, of the token
// after prefix: where an instructed decision reads its alternatives. When
// the prefix ends inside a token ("(A" after "Answer: ("), it is that token,
// whose alternatives then carry the label after the prefix's tail. -1 when
// the reply never wrote the prefix.
func tokenAfterPrefix(tokens []string, prefix string) int {
	want := strings.TrimSpace(prefix)
	if want == "" {
		return 0
	}
	acc := ""
	for i, tok := range tokens {
		acc += tok
		at := strings.Index(acc, want)
		if at < 0 {
			continue
		}
		if at+len(want) == len(acc) {
			return i + 1
		}
		return i
	}
	return -1
}

// reasoningEffortRefused reports whether this model has refused the field.
func reasoningEffortRefused(model string) bool {
	return adaptedStep(model, fieldReasoningEffort) == "omit"
}

// isUnsupportedReasoningEffortErr reports whether a provider refused
// reasoning_effort. Matched on a 400 that names the parameter, because a bare
// 400 is shared with every other malformed request.
func isUnsupportedReasoningEffortErr(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusBadRequest {
		return false
	}
	return strings.Contains(strings.ToLower(ae.Message), "reasoning_effort")
}

// noteIfReasoningEffortRefused records a refusal against the model id the
// request actually carried, then returns the error unchanged for the retry
// layer (doWithRetry) to rebuild the call without the field.
func noteIfReasoningEffortRefused(payload oaiRequest, err error) error {
	if payload.ContinueFinalMessage && adaptFrom(payload.Model, fieldContinueFinal, err) {
		return adaptedRetry{field: fieldContinueFinal, error: err}
	}
	if payload.ReasoningEffort != "" {
		adaptFrom(payload.Model, fieldReasoningEffort, err)
	}
	if _, sent := payload.ChatTemplateKwargs["reasoning_effort"]; sent && adaptFrom(payload.Model, fieldTemplateEffort, err) {
		return adaptedRetry{field: fieldTemplateEffort, error: err}
	}
	if _, sent := payload.ChatTemplateKwargs["reasoning_effort"]; sent && payload.ChatTemplateKwargs["enable_thinking"] == false && adaptFrom(payload.Model, fieldTemplateOff, err) {
		return adaptedRetry{field: fieldTemplateOff, error: err}
	}
	if payload.MaxTokens > 0 && adaptFrom(payload.Model, fieldMaxTokens, err) {
		return adaptedRetry{field: fieldMaxTokens, error: err}
	}
	if (payload.Temperature != nil || payload.TopP != nil || payload.TopK != nil) && adaptFrom(payload.Model, fieldSampling, err) {
		return adaptedRetry{field: fieldSampling, error: err}
	}
	return err
}

// applyAdaptations sets what this model has refused on payload: the output
// maximum it named, and no sampling settings once it refused them
// (request_adapt.go).
func applyAdaptations(payload *oaiRequest) {
	payload.MaxTokens = clampMaxTokens(payload.Model, payload.MaxTokens)
	if samplingOmitted(payload.Model) {
		payload.Temperature, payload.TopP, payload.TopK = nil, nil, nil
	}
}

// applyThinkFields sets the thinking fields for a hosted OpenAI-compatible
// request (not llama.cpp, not Ollama). With no effort in play it is exactly
// the old behaviour. With one, reasoning_effort carries it and the
// gohort-local `think` flag stays off the wire - it was never OpenAI's, and
// effort resolution sets Think itself rather than the caller asking.
func (c *openAIClient) applyThinkFields(payload *oaiRequest, cfg ChatConfig) {
	if cfg.Effort == "" {
		payload.Think = cfg.Think
		return
	}
	if cfg.Effort == effortOff || (cfg.Think != nil && !*cfg.Think) || reasoningEffortRefused(cfg.Model) {
		return
	}
	w, ok := effort.Word(effortTakesOf(adaptedStep(cfg.Model, fieldReasoningEffort)), cfg.Effort, cfg.effortCeiling)
	if !ok {
		return
	}
	payload.ReasoningEffort = w
}

// Thinking budgets are no longer auto-injected by input-token scaling.
// Resolution is now: per-call WithThinkBudget(N) > AgentLoopConfig.ThinkBudget
// (per-agent/per-loop) > the operator-configured global default
// (llamacppBudget, default 4096, a hard ceiling) > the server's
// --reasoning-budget. The
// DynamicThinkBudget utility below stays available for any caller that
// genuinely wants input-scaled sizing via WithThinkBudget(DynamicThinkBudget(n)).

// --- Sampling controls (temperature / top-k / top-p / min-p) --------------
//
// These mirror the think-budget model: an admin-configured global default,
// overridable per call via the With* options. A tunable value of -1 means
// "unset — defer to the model server's own default," so 0 stays a legal explicit
// value (temperature 0 for determinism). Per-call always wins.
//
// Each knob is split into a THINKING and a NON-THINKING profile, because a
// reasoning model wants different sampling in each mode: Qwen 3 recommends
// ~temp 0.6 / top-p 0.95 while thinking and ~temp 0.7 / top-p 0.8 in no-think
// (top-k 20 for both). A single blended value is wrong for at least one mode.
// The active profile is chosen per call from the effective think state
// (samplerThinking): the master no-think override forces the non-think profile;
// an explicit WithThink(bool) picks accordingly; a call that defers (Think=nil)
// takes the thinking profile, since Qwen 3 unified launches thinking-on and the
// lower-temperature profile is the safer default when the mode is unknown.

const (
	TunableSamplingTemperature = "tune_sampling_temperature" // base key; real keys append _think / _nothink
	TunableSamplingTopK        = "tune_sampling_top_k"
	TunableSamplingTopP        = "tune_sampling_top_p"
)

// samplerModes drives the paired think / non-think tunable registration and the
// suffix used by samplerKey. The suffix is appended to the base constants above.
var samplerModes = []struct{ suffix, label string }{
	{"_think", "thinking"},
	{"_nothink", "non-thinking"},
}

// samplerKey returns the mode-specific tunable key for a base sampler constant.
func samplerKey(base string, thinking bool) string {
	if thinking {
		return base + "_think"
	}
	return base + "_nothink"
}

func init() {
	for _, m := range samplerModes {
		RegisterTunable(TunableSpec{Key: TunableSamplingTemperature + m.suffix, Category: "Model calls",
			Label: "Temperature, " + m.label + " (-1 = server default)",
			Help:  "Sampling temperature for " + m.label + " calls when the call sets none. -1 defers to the model server; 0-2 pins it (0 = deterministic). Qwen 3 recommends ~0.6 thinking / ~0.7 non-thinking. Per-call WithTemperature always overrides.",
			Kind:  KindFloat, Default: -1, Min: -1, Max: 2, Decimals: 2})
		RegisterTunable(TunableSpec{Key: TunableSamplingTopK + m.suffix, Category: "Model calls",
			Label: "Top-k, " + m.label + " (-1 = server default)",
			Help:  "top-k for " + m.label + " calls when the call sets none. -1 defers to the server default. Qwen 3 recommends 20 for both modes. Per-call override always wins.",
			Kind:  KindInt, Default: -1, Min: -1, Max: 500})
		RegisterTunable(TunableSpec{Key: TunableSamplingTopP + m.suffix, Category: "Model calls",
			Label: "Top-p, " + m.label + " (-1 = server default)",
			Help:  "Nucleus-sampling top-p for " + m.label + " calls when the call sets none. -1 defers to the server default; 0-1 pins it. Qwen 3 recommends ~0.95 thinking / ~0.8 non-thinking. Per-call override always wins.",
			Kind:  KindFloat, Default: -1, Min: -1, Max: 1, Decimals: 2})
	}
}

// samplerThinking reports the effective thinking state used to pick the sampler
// profile. Best-effort: the master no-think override wins, then an explicit
// per-call Think, then a defer (nil) is treated as thinking (Qwen 3 unified
// launches thinking-on, and the lower-temp profile is the safer unknown-mode
// default).
func (c *openAIClient) samplerThinking(cfg ChatConfig) bool {
	if c.disableThinking {
		return false
	}
	if cfg.Think != nil {
		return *cfg.Think
	}
	return true
}

// resolveFloatSampler returns the per-call value if set, else the global tunable
// when it is >= 0 (a value of -1 means "defer to the server default"), else nil.
func resolveFloatSampler(perCall *float64, tunKey string) *float64 {
	if perCall != nil {
		return perCall
	}
	if v := TuneFloat(tunKey); v >= 0 {
		return &v
	}
	return nil
}

// resolveIntSampler is resolveFloatSampler for an integer knob (top-k).
func resolveIntSampler(perCall *int, tunKey string) *int {
	if perCall != nil {
		return perCall
	}
	if v := TuneInt(tunKey); v >= 0 {
		return &v
	}
	return nil
}

// applySamplers fills an OpenAI-compat request's sampling fields from the call
// config and the global defaults. llama.cpp's OpenAI endpoint accepts top_k/min_p
// as extensions alongside the standard temperature/top_p. min_p is per-call only
// (no global tunable yet). Penalties are intentionally omitted: presence_penalty
// alone costs ~23% throughput on llama.cpp even at 0.0.
func (c *openAIClient) applySamplers(p *oaiRequest, cfg ChatConfig) {
	think := c.samplerThinking(cfg)
	p.Temperature = resolveFloatSampler(cfg.Temperature, samplerKey(TunableSamplingTemperature, think))
	p.TopP = resolveFloatSampler(cfg.TopP, samplerKey(TunableSamplingTopP, think))
	p.TopK = resolveIntSampler(cfg.TopK, samplerKey(TunableSamplingTopK, think))
	p.MinP = cfg.MinP
}

// applySamplerOptions is applySamplers for Ollama's native `options` map, which
// carries the same sampler knobs by name. A method so it can read the client's
// effective think state to select the right sampler profile.
func (c *openAIClient) applySamplerOptions(options map[string]any, cfg ChatConfig) {
	think := c.samplerThinking(cfg)
	if t := resolveFloatSampler(cfg.Temperature, samplerKey(TunableSamplingTemperature, think)); t != nil {
		options["temperature"] = *t
	}
	if p := resolveFloatSampler(cfg.TopP, samplerKey(TunableSamplingTopP, think)); p != nil {
		options["top_p"] = *p
	}
	if k := resolveIntSampler(cfg.TopK, samplerKey(TunableSamplingTopK, think)); k != nil {
		options["top_k"] = *k
	}
	if m := cfg.MinP; m != nil {
		options["min_p"] = *m
	}
}

// applyNoThinkDirective prepends the `/no_think` soft-switch directive
// to the system prompt and/or the most recent user message based on
// the operator-controlled NoThinkPrependSystem and NoThinkPrependUser
// toggles. Either, both, or neither placement can be enabled. Pairs
// with the kwarg + budget signals; defaults are off because kwarg +
// budget alone is sufficient on Qwen 3 unified and Gemma 4. Enable
// these for models where the kwarg approach is unreliable (or as
// belt-and-suspenders).
func (c *openAIClient) applyNoThinkDirective(cfg *ChatConfig, messages []Message) []Message {
	if c.noThinkPrependSystem && !strings.Contains(cfg.SystemPrompt, "/no_think") {
		if cfg.SystemPrompt == "" {
			cfg.SystemPrompt = "/no_think"
		} else {
			cfg.SystemPrompt = "/no_think " + strings.TrimLeft(cfg.SystemPrompt, " \n")
		}
	}
	if !c.noThinkPrependUser {
		return messages
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		if strings.Contains(messages[i].Content, "/no_think") {
			return messages
		}
		out := make([]Message, len(messages))
		copy(out, messages)
		if out[i].Content == "" {
			out[i].Content = "/no_think"
		} else {
			out[i].Content = "/no_think " + strings.TrimLeft(out[i].Content, " \n")
		}
		return out
	}
	return messages
}

// shouldApplyNoThinkDirective reports whether the /no_think directive
// injection should fire. Triggered when either NoThinkPrependSystem or
// NoThinkPrependUser is enabled — both placements are individually
// controllable below, this just gates whether to enter the helper.
func (c *openAIClient) shouldApplyNoThinkDirective(cfg ChatConfig) bool {
	if !c.llamacpp {
		return false
	}
	if cfg.Think == nil || *cfg.Think {
		return false
	}
	return c.noThinkPrependSystem || c.noThinkPrependUser
}

// llamacppChatTemplateKwargs returns the chat_template_kwargs map for a
// llama.cpp request, or nil to omit the field. This is the reliable
// per-request thinking switch on Qwen 3.6+: setting enable_thinking
// overrides the launch-time --reasoning flag for this single request.
//
// Note: per-request thinking BUDGET is sent via top-level
// thinking_budget_tokens field (set in payload assembly elsewhere),
// NOT here. llama.cpp's check is `if (reasoning_budget == -1 &&
// body.contains("thinking_budget_tokens"))` — meaning the launch-time
// --reasoning-budget flag must be UNSET (default -1) for the
// per-request value to apply. See discussion #21445.
func (c *openAIClient) llamacppChatTemplateKwargs(cfg ChatConfig) map[string]any {
	kw := map[string]any{}
	// enable_thinking: cfg.Think nil => omit the key (the server's launch
	// default applies). On no-think calls send enable_thinking=false only if
	// NoThinkUseKwarg is enabled (default true — proven reliable on Qwen 3
	// unified + Gemma 4); operators on models where the kwarg breaks the
	// scaffold disable it and rely on the budget cap + optional /no_think
	// prepends instead.
	if cfg.Think != nil {
		if *cfg.Think {
			kw["enable_thinking"] = true
		} else {
			if c.noThinkUseKwarg {
				kw["enable_thinking"] = false
			}
			// A template that does not read enable_thinking is held to its
			// lowest level instead (fieldTemplateOff).
			if w, ok := templateOffWord(cfg.Model); ok {
				kw["reasoning_effort"] = w
			}
		}
	}
	// reasoning_effort: a chat template that takes a reasoning level reads it
	// here (Qwen 3.8: low | medium | xhigh). Without it the template's own
	// default applies to every thinking call, and Qwen 3.8's default is its
	// costliest, so Low and Medium only shrank the budget while the model was
	// still told to reason as hard as it can. A template with no such variable
	// ignores the key, as with lazy_tool_names below.
	if effort.Thinks(cfg.Effort) && (cfg.Think == nil || *cfg.Think) {
		if w, ok := templateEffortWord(cfg.Model, cfg.Effort, cfg.effortCeiling); ok {
			kw["reasoning_effort"] = w
		}
	} else if lvl := c.vllmBudgetEffort(cfg); lvl != "" {
		if w, ok := templateEffortWord(cfg.Model, lvl, normEffort(c.effort.max)); ok {
			kw["reasoning_effort"] = w
		}
	}
	// lazy_tool_names: tools flagged RenderLate are rendered at the BOTTOM of
	// the prompt by the split chat template, so loading one mid-session doesn't
	// invalidate the top-of-prompt KV cache. Harmless on the stock template,
	// which ignores the kwarg and renders every tool at the top as usual.
	var late []string
	for i := range cfg.Tools {
		if cfg.Tools[i].RenderLate {
			late = append(late, cfg.Tools[i].Name)
		}
	}
	if len(late) > 0 {
		kw["lazy_tool_names"] = late
	}
	if len(kw) == 0 {
		return nil
	}
	return kw
}

// Ping implements the Pinger interface. For Ollama it issues a bounded
// GET /api/ps which returns immediately regardless of whether a
// generation is currently in flight — so the caller can distinguish
// "server down" from "server busy" without waiting on the chat queue.
// For non-Ollama backends it currently returns nil (no queue-wait
// problem to work around); real reachability is still validated by the
// subsequent chat call.
func (c *openAIClient) Ping(ctx context.Context) error {
	if !c.ollama {
		return nil
	}
	req, err := c.api.NewRequestWithContext(ctx, "GET", "/api/ps")
	if err != nil {
		return err
	}
	resp, err := c.api.SendRawRequest("", req)
	if err != nil {
		return fmt.Errorf("ollama unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("ollama /api/ps returned %s", resp.Status)
	}
	return nil
}

// openAIModelList reads an OpenAI-compatible /v1/models: OpenAI itself,
// llama.cpp, vLLM and a peer. The endpoint is the one chat goes to, with or
// without its /v1. chatOnly narrows OpenAI's catalog, which lists its
// embedding, speech, image and moderation models beside the chat ones; a
// local server lists only what it was started with, so nothing is dropped.
func openAIModelList(ctx context.Context, provider, endpoint, apiKey string, chatOnly bool) ([]string, error) {
	modelsURL, err := openAIModelsURL(endpoint)
	if err != nil {
		return nil, err
	}
	var result struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	auth := func(req *http.Request) {
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}
	if err := getModelList(ctx, provider, modelsURL, auth, &result); err != nil {
		return nil, err
	}
	var ids []string
	for _, m := range result.Data {
		if chatOnly && !openAIChatModel(m.ID) {
			continue
		}
		ids = append(ids, m.ID)
	}
	return ids, nil
}

// openAIModelsURL is the /v1/models address beside a chat endpoint given
// with or without its /v1.
func openAIModelsURL(endpoint string) (string, error) {
	u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(endpoint), "/"))
	if err != nil || u.Host == "" {
		return "", Error("the endpoint " + endpoint + " is not a URL")
	}
	path := strings.TrimSuffix(u.Path, "/")
	path = strings.TrimSuffix(path, "/chat/completions")
	if !strings.HasSuffix(path, "/v1") {
		path += "/v1"
	}
	u.Path = path + "/models"
	u.RawQuery = ""
	return u.String(), nil
}

// servedModel is what a local server says is behind the name c.model: vLLM's
// root (the model's path), else llama.cpp's meta (its size and shape) as
// text. "" when it says neither, or cannot be asked.
func (c *openAIClient) servedModel(ctx context.Context) string {
	modelsURL, err := openAIModelsURL(c.endpoint)
	if err != nil {
		return ""
	}
	var result struct {
		Data []struct {
			ID   string          `json:"id"`
			Root string          `json:"root"`
			Meta json.RawMessage `json:"meta"`
		} `json:"data"`
	}
	auth := func(req *http.Request) {
		if c.apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+c.apiKey)
		}
	}
	if getModelList(ctx, c.provider(), modelsURL, auth, &result) != nil {
		return ""
	}
	for i, m := range result.Data {
		// llama.cpp serves one model whatever the request names it.
		if m.ID != c.model && len(result.Data) > 1 {
			continue
		}
		if m.Root != "" {
			return m.Root
		}
		if meta := strings.TrimSpace(string(m.Meta)); meta != "" && meta != "null" {
			return result.Data[i].ID + " " + meta
		}
		return ""
	}
	return ""
}

// openAIChatModel reports whether an OpenAI catalog id is a model the chat
// client can use, by leaving out the families that are not.
func openAIChatModel(id string) bool {
	id = strings.ToLower(id)
	for _, not := range []string{"embedding", "whisper", "tts", "dall-e", "moderation", "image", "transcribe", "realtime", "audio", "davinci", "babbage", "sora"} {
		if strings.Contains(id, not) {
			return false
		}
	}
	return true
}

// ollamaModelList reads Ollama's installed models from /api/tags, which sits
// at the server root whatever path the chat endpoint was given.
func ollamaModelList(ctx context.Context, endpoint string) ([]string, error) {
	u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(endpoint), "/"))
	if err != nil || u.Host == "" {
		return nil, Error("the endpoint " + endpoint + " is not a URL")
	}
	u.Path = "/api/tags"
	u.RawQuery = ""
	var result struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := getModelList(ctx, "ollama", u.String(), nil, &result); err != nil {
		return nil, err
	}
	var ids []string
	for _, m := range result.Models {
		ids = append(ids, m.Name)
	}
	return ids, nil
}

// newOpenAILLM creates an openAIClient with optional APIClient.
func newOpenAILLM(apiKey string, model string, endpoint string, api *apiclient.APIClient) LLM {
	endpoint = strings.TrimSuffix(endpoint, "/")
	if api == nil {
		api = &apiclient.APIClient{
			VerifySSL:      true,
			ConnectTimeout: llmConnectTimeout(),
			RequestTimeout: llmRequestTimeout(),
		}
	}
	// Parse the endpoint to set the server and scheme on the APIClient.
	if u, err := url.Parse(endpoint); err == nil {
		api.Server = u.Host
		api.URLScheme = u.Scheme
	}
	// Set auth: Bearer token for OpenAI, no-op for Ollama.
	if apiKey != "" {
		api.StaticToken = apiKey
	} else {
		api.AuthFunc = func(req *http.Request) {}
	}
	return &openAIClient{
		apiKey:   apiKey,
		model:    model,
		endpoint: endpoint,
		api:      api,
	}
}

// openAI request/response types

type oaiResponseFormat struct {
	Type string `json:"type"`
}

type oaiRequest struct {
	Model                string             `json:"model"`
	Messages             []oaiMessage       `json:"messages"`
	MaxTokens            int                `json:"max_tokens,omitempty"`
	Temperature          *float64           `json:"temperature,omitempty"`
	TopP                 *float64           `json:"top_p,omitempty"` // standard OpenAI param; llama.cpp honors it
	TopK                 *int               `json:"top_k,omitempty"` // llama.cpp extension; accepted on its OpenAI endpoint
	MinP                 *float64           `json:"min_p,omitempty"` // llama.cpp extension
	Stream               bool               `json:"stream,omitempty"`
	StreamOptions        *oaiStreamOptions  `json:"stream_options,omitempty"` // OpenAI-compat: include_usage=true is required for streaming responses to carry a final usage block (input/output/reasoning_tokens). Without it, streamed responses arrive with zero token counts.
	Tools                []oaiTool          `json:"tools,omitempty"`
	ResponseFormat       *oaiResponseFormat `json:"response_format,omitempty"`
	Think                *bool              `json:"think,omitempty"`
	ReasoningEffort      string             `json:"reasoning_effort,omitempty"`       // hosted OpenAI: "low" | "medium" | "high"; see applyThinkFields
	ThinkingBudgetTokens *int               `json:"thinking_budget_tokens,omitempty"` // llama.cpp: budget when thinking is on; do NOT use 0 to disable (unreliable on Qwen 3.6)
	ChatTemplateKwargs   map[string]any     `json:"chat_template_kwargs,omitempty"`   // llama.cpp: per-request {"enable_thinking": bool} — works reliably even when launch is --reasoning on
	Options              map[string]any     `json:"options,omitempty"`                // Ollama-specific options (num_ctx, etc.)

	// A decision (ChatConfig.DecidePrefix), vLLM: the last message is a
	// pre-started reply the server continues rather than answers, and the
	// first token's alternatives come back with their log-probabilities.
	Logprobs             bool  `json:"logprobs,omitempty"`
	TopLogprobs          int   `json:"top_logprobs,omitempty"`
	ContinueFinalMessage bool  `json:"continue_final_message,omitempty"`
	AddGenerationPrompt  *bool `json:"add_generation_prompt,omitempty"`
}

type oaiStreamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

// ollamaDefaultCtx is the default context window size for Ollama when not configured.
// Set higher than Ollama's built-in 32K default to handle large prompts.
const ollamaDefaultCtx = 65536

// ollamaNumCtx returns the context size to use, preferring the configured value.
func (c *openAIClient) ollamaNumCtx() int {
	if c.contextSize > 0 {
		return c.contextSize
	}
	return ollamaDefaultCtx
}

// ContextSize implements the ContextSizer interface: the configured size; on a
// local server (Ollama, llama.cpp, vLLM, MLX) the num_ctx default when none is
// set; on a cloud API, which does not say its windows, the cloud default.
func (c *openAIClient) ContextSize() int {
	if c.contextSize > 0 || c.ollama || c.llamacpp || c.mlx {
		return c.ollamaNumCtx()
	}
	return cloudUnknownContextSize
}

// warmupContext sends a minimal request to Ollama's native /api/chat endpoint
// to force the model to load with the desired num_ctx. The OpenAI-compatible
// /v1/chat/completions endpoint ignores the options field, so this is needed
// to set the context window size.
func (c *openAIClient) warmupContext() {
	numCtx := c.ollamaNumCtx()

	payload := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"options":{"num_ctx":%d},"stream":false}`, c.model, numCtx)
	body := []byte(payload)

	req, err := c.api.NewRequest("POST", "/api/chat")
	if err != nil {
		Debug("[ollama] context warmup failed: %s", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))

	resp, err := c.api.SendRawRequest("", req)
	if err != nil {
		Debug("[ollama] context warmup failed: %s", err)
		return
	}
	resp.Body.Close()
	Debug("[ollama] context warmup: num_ctx=%d", numCtx)
}

// logPrefillReuse reports how much of the prompt the server had to
// re-process, which is the live read on prompt-cache reuse.
//
// The framework's worst latency bugs have all been the same shape: a byte
// somewhere in the prefix moves between turns, the server's KV cache misses,
// and a turn that should cost ~200ms pays a full multi-second prefill. Every
// one of them was found by hand-diffing request bodies against llama-server's
// own log. The server has been reporting the answer all along in
// timings.prompt_n; it was parsed and dropped. This puts it in gohort's log so
// "did the prefix hold?" is a grep, not an investigation.
//
// Silent on backends that don't report timings, and on the first call of a
// conversation where a full prefill is simply correct.
// logFirstToken says how long a streamed call waited for its first token:
// the time a person stares at nothing, made of the wait for a free slot on
// the server and the prompt's processing (most of it on a cache miss).
// logCallDone says how long a call took from send to its last byte, and its
// size, by what it was for. The send was logged and the end was not, so the
// time each call site costs (a judge, a check, a turn's round) could only be
// guessed from its neighbours in the log; one line per call makes it a sum.
func logCallDone(provider, route string, sent time.Time, r *Response) {
	if r == nil {
		return
	}
	Debug("[%s] call done in %dms (route=%s, in=%d out=%d)", provider, time.Since(sent).Milliseconds(), route, r.InputTokens, r.OutputTokens)
}

func logFirstToken(provider, route string, sent, first time.Time) {
	if first.IsZero() {
		return
	}
	Debug("[%s] first token after %dms (route=%s)", provider, first.Sub(sent).Milliseconds(), route)
}

func logPrefillReuse(provider string, r *Response) {
	if r == nil || r.PromptTokensPrefilled <= 0 || r.InputTokens <= 0 {
		return
	}
	cached := r.InputTokens - r.PromptTokensPrefilled
	if cached < 0 {
		cached = 0
	}
	if r.PrefillMS <= 0 {
		// The server said what it cached but not how long the rest took.
		Debug("[%s] prefill: %d of %d prompt tokens processed (%d%% served from cache)",
			provider, r.PromptTokensPrefilled, r.InputTokens, cached*100/r.InputTokens)
		return
	}
	Debug("[%s] prefill: %d of %d prompt tokens processed (%d%% served from cache) in %.0fms",
		provider, r.PromptTokensPrefilled, r.InputTokens, cached*100/r.InputTokens, r.PrefillMS)
}

type oaiTool struct {
	Type     string      `json:"type"`
	Function oaiFunction `json:"function"`
}

type oaiFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type oaiToolCallMsg struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaiMessage struct {
	Role       string           `json:"role"`
	Content    json.RawMessage  `json:"content"`
	ToolCalls  []oaiToolCallMsg `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

// oaiTextContent creates a Content field with a plain text string.
func oaiTextContent(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return b
}

// resizeImage resizes a single image to visionMaxDim on the longest side
// and encodes it as JPEG at visionJQQual quality. Returns the encoded bytes;
// on any decode/encode failure returns the original src unchanged.
//
// An image the model cannot read (an iPhone's HEIC) is first converted
// (core/flows): by heif-convert when installed, Go itself for TIFF and
// BMP, or a command the admin adapted.
//
// The agent loop sends the turn's image again on every round, and a hook's
// conversion or a large photo takes seconds, so the last few results are
// kept (resizedImages) and a later round reuses them. A conversion that
// failed is kept too, so a broken command is not run again every round.
func resizeImage(src []byte) []byte {
	key := fmt.Sprintf("%x:%d:%d", sha256.Sum256(src), visionMaxDim(), visionJQQual())
	if out, ok := resizedImages.get(key); ok {
		return out
	}
	out, keep := encodeVisionImage(src)
	if keep {
		resizedImages.put(key, out)
	}
	return out
}

// encodeVisionImage is resizeImage's work, uncached. keep says it is worth
// keeping: a conversion ran or the image was re-encoded.
func encodeVisionImage(src []byte) (out []byte, keep bool) {
	if _, readable := visionImageMIME(src); !readable {
		res, err := flows.Convert(context.Background(), src, "", flows.KindImage)
		switch {
		case err == nil:
			src, keep = res.Out, true
		case errors.Is(err, flows.ErrNoConversion):
		default:
			Log("[vision] could not make a %s readable: %v", flows.FormatLabel(flows.Sniff(src)), err)
			return src, true
		}
	}
	// Bounded decode: this is a user's upload, and a header claiming a
	// gigapixel would otherwise be allocated in full just to be shrunk. A
	// refused one goes on as sent, the same as any undecodable image.
	img, _, err := media.DecodeImage(src)
	if err != nil {
		return src, keep // fallback to original if decode fails
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	maxDim := visionMaxDim()
	if w <= maxDim && h <= maxDim {
		return src, keep // already small enough
	}
	// Compute new dimensions preserving aspect ratio.
	var nw, nh int
	if w >= h {
		nw = maxDim
		nh = h * maxDim / w
	} else {
		nh = maxDim
		nw = w * maxDim / h
	}
	resized := resizePNG(img, nw, nh)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, resized, &jpeg.Options{Quality: visionJQQual()}); err != nil {
		return src, keep
	}
	return buf.Bytes(), true
}

// resizedImages holds the last few images resizeImage converted.
var resizedImages = &imageMemo{max: 8}

// imageMemo is a small cache of converted images, oldest dropped first.
type imageMemo struct {
	mu    sync.Mutex
	max   int
	order []string
	byKey map[string][]byte
}

func (m *imageMemo) get(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out, ok := m.byKey[key]
	return out, ok
}

func (m *imageMemo) put(key string, out []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.byKey == nil {
		m.byKey = make(map[string][]byte)
	}
	if _, ok := m.byKey[key]; ok {
		return
	}
	m.byKey[key] = out
	m.order = append(m.order, key)
	if len(m.order) > m.max {
		delete(m.byKey, m.order[0])
		m.order = m.order[1:]
	}
}

// resizePNG scales img to nw×nh using a simple box filter (fast, good enough for vision).
func resizePNG(img image.Image, nw, nh int) image.Image {
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	dx, dy := float64(img.Bounds().Dx()), float64(img.Bounds().Dy())
	for y := 0; y < nh; y++ {
		for x := 0; x < nw; x++ {
			sx := float64(x) * dx / float64(nw)
			sy := float64(y) * dy / float64(nh)
			if sx >= dx {
				sx = dx - 1
			}
			if sy >= dy {
				sy = dy - 1
			}
			dst.Set(x, y, img.At(int(sx), int(sy)))
		}
	}
	return dst
}

// hasImages reports whether any message in the slice carries images or
// videos. Videos count because they're sampled into still frames at send
// time, so the same vision-mode defaults (no thinking, deterministic temp,
// authoritative-location directive) should apply.
func hasImages(messages []Message) bool {
	for _, m := range messages {
		if len(m.Images) > 0 || len(m.Videos) > 0 {
			return true
		}
	}
	return false
}

// applyVisionDefaults disables thinking and forces temperature=0 when images
// are present. Most backends don't support extended reasoning alongside image
// inputs, and image analysis is factual — deterministic output is the default.
//
// It also appends a directive to the system prompt telling the model to trust
// the resolved `location:` field in [image_context] over its own coordinate-
// based recall. Without this, the model has been observed to confabulate a
// landmark in a wrong country even when an authoritative place name was right
// there in the prompt — pure training-data prior overpowering the context.
func applyVisionDefaults(cfg *ChatConfig, messages []Message) {
	if !hasImages(messages) {
		return
	}
	if cfg.Think == nil {
		f := false
		cfg.Think = &f
	} else if *cfg.Think {
		*cfg.Think = false
	}
	if cfg.Temperature == nil {
		t := 0.0
		cfg.Temperature = &t
	}
	cfg.SystemPrompt += "\n\nWhen an image's [image_context] block contains a `location:` field, that field is the authoritative source of where the photo was taken. Do not infer a different location from the `gps:` coordinates, the `taken:` timestamp, or your training data, the resolved name comes from a geocoding service and supersedes coordinate-based recall."
}

// oaiVisionContent creates a Content field with text + base64 images
// in the OpenAI vision format that Ollama also supports.
func oaiVisionContent(text string, images [][]byte) json.RawMessage {
	type imgURL struct {
		URL string `json:"url"`
	}
	type part struct {
		Type     string  `json:"type"`
		Text     string  `json:"text,omitempty"`
		ImageURL *imgURL `json:"image_url,omitempty"`
	}
	var imgs []part
	var unread []string
	for _, img := range images {
		img = resizeImage(img)
		mime, ok := visionImageMIME(img)
		if !ok {
			unread = append(unread, imageFormatName(img))
			continue
		}
		b64 := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(img)
		imgs = append(imgs, part{Type: "image_url", ImageURL: &imgURL{URL: b64}})
	}
	if len(unread) > 0 {
		Debug("[vision] left out %d image(s) the model cannot read: %s", len(unread), strings.Join(unread, ", "))
		text = unreadableImagesNote(unread) + "\n\n" + text
	}
	b, _ := json.Marshal(append([]part{{Type: "text", Text: text}}, imgs...))
	return b
}

// visionImageMIME is the MIME type of image bytes a vision server reads, and
// false for any other. vLLM refuses the WHOLE request over one image it
// cannot open ("cannot identify image file"), so an iPhone's HEIC or an AVIF
// is left out rather than sent under a label it does not match.
func visionImageMIME(data []byte) (string, bool) {
	switch ct := http.DetectContentType(data); ct {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return ct, true
	}
	return "", false
}

// imageFormatName names an image format the model cannot read, for the note
// that stands in for it.
func imageFormatName(data []byte) string {
	// ISO Base Media File Format (HEIC, AVIF): bytes 4-7 are "ftyp", 8-11
	// the brand.
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		switch string(data[8:12]) {
		case "avif", "avis":
			return "AVIF"
		case "heic", "heix", "hevc", "hevx", "heim", "heis", "mif1", "msf1":
			return "HEIC"
		}
	}
	return "an unrecognised format"
}

// unreadableImagesNote is what the model is told in place of images it was
// not sent, so it says so instead of answering as if it saw them.
func unreadableImagesNote(formats []string) string {
	n := "An attached image was"
	if len(formats) > 1 {
		n = fmt.Sprintf("%d attached images were", len(formats))
	}
	return "[" + n + " not shown to you: " + strings.Join(formats, ", ") +
		" cannot be read here (JPEG, PNG, GIF and WebP can). Tell the user, and ask them to send it as a JPEG or PNG." +
		" An administrator can make these readable under Admin > Services > System Hooks.]"
}

type oaiResponse struct {
	Choices []struct {
		Message struct {
			Content          string           `json:"content"`
			Reasoning        string           `json:"reasoning,omitempty"`         // some forks / older llama.cpp builds
			ReasoningContent string           `json:"reasoning_content,omitempty"` // current llama.cpp + Qwen 3.6
			ToolCalls        []oaiToolCallMsg `json:"tool_calls,omitempty"`
		} `json:"message"`
		FinishReason string `json:"finish_reason,omitempty"`
		Logprobs     *struct {
			Content []struct {
				Token       string `json:"token"`
				TopLogprobs []struct {
					Token   string  `json:"token"`
					Logprob float64 `json:"logprob"`
				} `json:"top_logprobs"`
			} `json:"content"`
		} `json:"logprobs,omitempty"`
	} `json:"choices"`
	Model string `json:"model"`
	Usage struct {
		PromptTokens            int `json:"prompt_tokens"`
		CompletionTokens        int `json:"completion_tokens"`
		CompletionTokensDetails struct {
			ReasoningTokens int `json:"reasoning_tokens,omitempty"`
		} `json:"completion_tokens_details,omitempty"`
		PromptTokensDetails oaiPromptDetails `json:"prompt_tokens_details,omitempty"`
	} `json:"usage"`
	// Timings is llama.cpp-specific — pure-decode and pure-prefill
	// throughput numbers, without the wall-clock-elapsed muddling that
	// comes from including network round-trip + prefill in the same
	// metric. Mirrors what llama.cpp's built-in web UI displays.
	Timings *oaiTimings `json:"timings,omitempty"`
}

// oaiPromptDetails is the OpenAI-shaped report of how much of the prompt the
// server served from its cache. vLLM sends it when started with
// --enable-prompt-tokens-details; llama.cpp reports the same through timings.
type oaiPromptDetails struct {
	CachedTokens int `json:"cached_tokens,omitempty"`
}

// prefilledFromCacheReport is how many prompt tokens a server that reports
// cached tokens had to process: the rest of the prompt. Zero when it sent no
// report, which reads as "unknown", not "everything cached".
func prefilledFromCacheReport(prompt, cached int) int {
	if prompt <= 0 || cached <= 0 {
		return 0
	}
	if cached >= prompt {
		return 1 // a server counts at least the last token as processed
	}
	return prompt - cached
}

type oaiTimings struct {
	PromptN            int     `json:"prompt_n,omitempty"`             // prompt tokens
	PromptMS           float64 `json:"prompt_ms,omitempty"`            // prefill wall-time
	PromptPerSecond    float64 `json:"prompt_per_second,omitempty"`    // prefill throughput
	PredictedN         int     `json:"predicted_n,omitempty"`          // generated tokens
	PredictedMS        float64 `json:"predicted_ms,omitempty"`         // decode wall-time
	PredictedPerSecond float64 `json:"predicted_per_second,omitempty"` // decode throughput — what llama.cpp's UI displays
}

type oaiStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content          string           `json:"content"`
			Reasoning        string           `json:"reasoning,omitempty"`
			ReasoningContent string           `json:"reasoning_content,omitempty"`
			ToolCalls        []oaiToolCallMsg `json:"tool_calls,omitempty"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason,omitempty"`
	} `json:"choices"`
	Model string `json:"model"`
	Usage *struct {
		PromptTokens            int `json:"prompt_tokens"`
		CompletionTokens        int `json:"completion_tokens"`
		CompletionTokensDetails struct {
			ReasoningTokens int `json:"reasoning_tokens,omitempty"`
		} `json:"completion_tokens_details,omitempty"`
		PromptTokensDetails oaiPromptDetails `json:"prompt_tokens_details,omitempty"`
	} `json:"usage,omitempty"`
	Timings *oaiTimings `json:"timings,omitempty"`
}

type oaiError struct {
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

// oaiToolID is a call's ID within OpenAI's 40-character limit. A call another
// model made keeps that model's ID, and Gemini's ("gem:<name>:<uuid>") runs
// past it. A long one is replaced by a digest of itself, so the call and its
// result, mapped the same way, still match.
func oaiToolID(id string) string {
	if len(id) <= 40 {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "call_" + hex.EncodeToString(sum[:16])
}

func (c *openAIClient) buildMessages(cfg ChatConfig, messages []Message) []oaiMessage {
	var msgs []oaiMessage
	if cfg.SystemPrompt != "" {
		msgs = append(msgs, oaiMessage{Role: "system", Content: oaiTextContent(cfg.SystemPrompt)})
	}
	// Images/videos are encoded on exactly ONE message — the most recent
	// one that carries them — so attachments aren't re-sent (and don't
	// re-inflate context) every turn. We target the last message WITH
	// visuals, NOT the literal last message: callers legitimately append
	// trailing user messages AFTER the image-bearing turn (orchestrator
	// round-budget notes, mid-flight injections). Keying off the literal
	// last index there would serialize the image as plain text and silently
	// blind the vision model. Since visuals are ephemeral (never persisted
	// into history), the last visual-bearing message is always the current
	// turn.
	lastVisualIdx := -1
	for i := range messages {
		if len(messages[i].Images) > 0 || len(messages[i].Videos) > 0 {
			lastVisualIdx = i
		}
	}
	for i, m := range messages {
		switch {
		case m.Role == "assistant" && len(m.ToolCalls) > 0:
			var calls []oaiToolCallMsg
			for _, tc := range m.ToolCalls {
				argsJSON := toolArgsJSON(tc.Args)
				calls = append(calls, oaiToolCallMsg{
					ID:   oaiToolID(tc.ID),
					Type: "function",
					Function: struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					}{Name: tc.Name, Arguments: string(argsJSON)},
				})
			}
			msgs = append(msgs, oaiMessage{Role: "assistant", Content: oaiTextContent(m.Content), ToolCalls: calls})
		case len(m.ToolResults) > 0:
			for _, tr := range m.ToolResults {
				msgs = append(msgs, oaiMessage{Role: "tool", Content: oaiTextContent(tr.Content), ToolCallID: oaiToolID(tr.ID)})
			}
		default:
			// Only include images/videos from the last message — older
			// attachments in history would be re-sent on every turn,
			// ballooning the context window.
			if (len(m.Images) > 0 || len(m.Videos) > 0) && i == lastVisualIdx {
				// Prepend [image_context] / [video_context] blocks (mime/
				// size/dimensions + EXIF or container metadata, GPS →
				// place name) so the vision model has ambient grounding
				// alongside the pixels.
				text := m.Content
				var contextBlocks []string
				if meta := ExtractImagesMetadata(m.Images); meta != "" {
					Debug("[vision] extracted metadata for %d image(s):\n%s", len(m.Images), meta)
					contextBlocks = append(contextBlocks, meta)
				} else if len(m.Images) > 0 {
					Debug("[vision] no metadata extracted for %d image(s) (no EXIF, undecodable, or empty)", len(m.Images))
				}

				// Videos: extract container metadata and sample N frames.
				// The frames are concatenated onto Images so the LLM sees
				// them as a temporal sequence of stills. Failures (ffmpeg
				// missing, bad container, no decodable streams) silently
				// degrade — we send what we have, including raw text.
				images := m.Images
				if len(m.Videos) > 0 {
					if meta := ExtractVideosMetadata(m.Videos); meta != "" {
						Debug("[vision] extracted metadata for %d video(s):\n%s", len(m.Videos), meta)
						contextBlocks = append(contextBlocks, meta)
					}
					if frames := ExtractVideosFrames(m.Videos, VideoFrameSampleCount); len(frames) > 0 {
						Debug("[vision] sampled %d frame(s) across %d video(s)", len(frames), len(m.Videos))
						images = append(images, frames...)
					} else {
						Debug("[vision] no frames extracted from %d video(s): ffmpeg missing or unreadable", len(m.Videos))
					}
				}

				if joined := strings.Join(contextBlocks, "\n\n"); joined != "" {
					if text != "" {
						text = joined + "\n\n" + text
					} else {
						text = joined
					}
				}
				msgs = append(msgs, oaiMessage{Role: m.Role, Content: oaiVisionContent(text, images)})
			} else {
				msgs = append(msgs, oaiMessage{Role: m.Role, Content: oaiTextContent(m.Content)})
			}
		}
	}
	// A local server renders messages through the model's own chat template,
	// and Qwen's raises "System message must be at the beginning" for a
	// system message anywhere but first: the guardrail's steer (inserted just
	// before the request it governs) failed the whole run with a 400. There
	// it goes as a user turn in the same place, so the steer still lands and
	// the prompt cache still holds. OpenAI's own API takes it where it is.
	if c.vllm || c.llamacpp {
		for i := 1; i < len(msgs); i++ {
			if msgs[i].Role == "system" {
				msgs[i].Role = "user"
			}
		}
	}
	return msgs
}

// renderLateToolsInline does for vLLM what the split chat template did for
// llama.cpp: keeps a tool that arrived mid-turn (RenderLate: a lazy tool once
// loaded, a deferred one called directly, one authored this turn) out of the
// tools block at the TOP of the prompt.
//
// A template renders the request's tools ahead of the conversation, so adding
// one changes the start of the prompt and nothing after it can come from the
// prefix cache: the whole prompt, tens of thousands of tokens, is computed
// again, seconds with nothing generated. llama.cpp ran a template that read
// chat_template_kwargs.lazy_tool_names and put those tools last; vLLM serves
// the model's own template, which ignores the key (checked against the live
// server with /tokenize). So here the late tools leave the tools block and are
// described in a note at the END of the conversation instead, where only the
// tail is new. vLLM parses a call to a tool that is not in the block, so they
// stay callable; the loop dispatches them as before.
func (c *openAIClient) renderLateToolsInline(cfg ChatConfig, messages []Message) (ChatConfig, []Message) {
	if !c.vllm || len(cfg.Tools) == 0 {
		return cfg, messages
	}
	var early, late []Tool
	for _, t := range cfg.Tools {
		if t.RenderLate {
			late = append(late, t)
		} else {
			early = append(early, t)
		}
	}
	if len(late) == 0 {
		return cfg, messages
	}
	var b strings.Builder
	b.WriteString("Tools loaded during this conversation, callable the same way as the others:\n<tools>\n")
	for _, t := range buildOAITools(late) {
		line, _ := json.Marshal(t)
		b.Write(line)
		b.WriteString("\n")
	}
	b.WriteString("</tools>")
	cfg.Tools = early
	out := make([]Message, 0, len(messages)+1)
	out = append(out, messages...)
	out = append(out, Message{Role: "user", Content: b.String()})
	return cfg, out
}

// toolArgsJSON is a call's arguments as the JSON text an OpenAI-compatible
// request carries in "arguments". Without HTML escaping: that text is a
// string inside the request, so the model reads it as written, and
// json.Marshal's default turns every < and > into a six-character \u003c /
// \u003e. A page or a file sent as an argument came back to the model on
// every later round two to three times its size, which on an authoring
// thread is most of the prompt.
func toolArgsJSON(args map[string]any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(args); err != nil {
		return "{}"
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func buildOAITools(tools []Tool) []oaiTool {
	var out []oaiTool
	for _, t := range tools {
		out = append(out, oaiTool{
			Type: "function",
			Function: oaiFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  buildToolParamsSchema(t),
			},
		})
	}
	return out
}

func parseOAIToolCalls(calls []oaiToolCallMsg) []ToolCall {
	var out []ToolCall
	for _, tc := range calls {
		args, argsErr := decodeOAIToolArgs(tc.Function.Arguments)
		out = append(out, ToolCall{ID: tc.ID, Name: tc.Function.Name, Args: args, ArgsError: argsErr})
	}
	return out
}

// decodeOAIToolArgs reads a tool call's arguments string. Blank is a call with
// no arguments. Anything else that does not parse is reported, not swallowed:
// it used to become an empty map, and the tool ran as if called with nothing.
func decodeOAIToolArgs(s string) (map[string]any, string) {
	if strings.TrimSpace(s) == "" {
		return map[string]any{}, ""
	}
	var raw map[string]interface{}
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return map[string]any{}, fmt.Sprintf("%v (%d bytes received)", err, len(s))
	}
	return parseToolArgs(raw), ""
}

// snoopOAIRequest logs the outbound HTTP request details via Trace.
func (c *openAIClient) snoopRequest(body []byte, stream bool) {
	if !TraceEnabled() {
		return // body reformatting below is pure waste when nothing reads it
	}
	provider := "openai"
	if c.isOllama() {
		provider = "ollama"
	}
	Trace("[%s]: %s", provider, c.endpoint)
	if stream {
		Trace("--> METHOD: \"POST\" PATH: \"/chat/completions\" (streaming)")
	} else {
		Trace("--> METHOD: \"POST\" PATH: \"/chat/completions\"")
	}
	Trace("--> HEADER: Content-Type: application/json")
	if c.apiKey != "" {
		Trace("--> HEADER: Authorization: Bearer [HIDDEN]")
	}

	var pretty map[string]interface{}
	if json.Unmarshal(body, &pretty) == nil {
		formatted, _ := json.MarshalIndent(pretty, "", "  ")
		Trace("--> REQUEST BODY:\n%s", string(formatted))
	}
}

// The prefix watch (debug log). A local server's prefix cache reuses a
// request only as far as it matches an earlier one from the start, and
// prefills the rest again, which is the wait before the first token. For
// each request it says how far the request matched the closest of the last
// few on its route and where the first difference is, so a prompt that
// changes near its top shows in the log by the message that moved. Nothing
// is logged for a request that extends an earlier one, whose whole prefix
// is reusable.

// prefixSeen is one request as the watch keeps it.
type prefixSeen struct {
	route string
	// head is the tool list and template settings, which render before
	// the messages: a change there reuses nothing.
	head [32]byte
	msgs []json.RawMessage
}

// prefixWatcher is the last prefixWatchKeep requests, all routes.
type prefixWatcher struct {
	mu   sync.Mutex
	seen []prefixSeen
}

const prefixWatchKeep = 12

var llmPrefixWatch prefixWatcher

// logPrefixDivergence logs where body stops matching the closest earlier
// request on route; run off the request's path.
func logPrefixDivergence(provider, route string, body []byte) {
	if said := llmPrefixWatch.note(route, body); said != "" {
		Debug("[%s] prefix: %s", provider, said)
	}
}

// note records body and says where it stops matching the closest earlier
// request on route, "" when it extends one (or there is none to compare).
func (w *prefixWatcher) note(route string, body []byte) string {
	var req struct {
		Messages []json.RawMessage `json:"messages"`
		Tools    json.RawMessage   `json:"tools"`
		Kwargs   json.RawMessage   `json:"chat_template_kwargs"`
	}
	if json.Unmarshal(body, &req) != nil || len(req.Messages) == 0 {
		return ""
	}
	head := append(append([]byte{}, req.Tools...), 0)
	cur := prefixSeen{route: route, head: sha256.Sum256(append(head, req.Kwargs...)), msgs: req.Messages}
	w.mu.Lock()
	defer w.mu.Unlock()
	var prev *prefixSeen
	matched := -1
	for i := len(w.seen) - 1; i >= 0; i-- {
		s := &w.seen[i]
		if s.route != route {
			continue
		}
		m := 0
		if s.head == cur.head {
			for m < len(s.msgs) && m < len(cur.msgs) && bytes.Equal(s.msgs[m], cur.msgs[m]) {
				m++
			}
		}
		if m > matched {
			p := *s
			prev, matched = &p, m
		}
	}
	w.seen = append(w.seen, cur)
	if len(w.seen) > prefixWatchKeep {
		w.seen = append([]prefixSeen(nil), w.seen[len(w.seen)-prefixWatchKeep:]...)
	}
	if prev == nil || matched == len(prev.msgs) || matched == len(cur.msgs) {
		return ""
	}
	if prev.head != cur.head {
		return fmt.Sprintf("route=%s: the tool list or template settings differ from the last request on this route, so nothing is reused (%d messages)", route, len(cur.msgs))
	}
	shared, total := 0, 0
	for i, m := range cur.msgs {
		if i < matched {
			shared += len(m)
		}
		total += len(m)
	}
	was, now := prev.msgs[matched], cur.msgs[matched]
	at := 0
	for at < len(was) && at < len(now) && was[at] == now[at] {
		at++
	}
	return fmt.Sprintf("route=%s: %d of %d messages match the closest earlier request (%d of %d chars), then message %d (%s) differs at char %d: was %q, now %q",
		route, matched, len(cur.msgs), shared, total, matched+1, prefixRole(now), at, prefixAround(was, at), prefixAround(now, at))
}

// prefixRole is a raw message's role.
func prefixRole(raw json.RawMessage) string {
	var m struct {
		Role string `json:"role"`
	}
	json.Unmarshal(raw, &m)
	return m.Role
}

// prefixAround is a short piece of b from a little before at, cut between
// characters.
func prefixAround(b []byte, at int) string {
	from, to := max(at-30, 0), min(at+50, len(b))
	for from > 0 && !utf8.RuneStart(b[from]) {
		from--
	}
	for to < len(b) && !utf8.RuneStart(b[to]) {
		to++
	}
	return string(b[from:to])
}

// snoopOAIResponse logs the HTTP response details via Trace.
func snoopOAIResponse(statusCode int, body []byte) {
	if !TraceEnabled() {
		return
	}
	Trace("<-- RESPONSE STATUS: %d", statusCode)
	var generic map[string]interface{}
	if json.Unmarshal(body, &generic) == nil {
		formatted, _ := json.MarshalIndent(generic, "", "  ")
		Trace("<-- RESPONSE BODY:\n%s", string(formatted))
	} else {
		Trace("<-- RESPONSE BODY:\n%s", string(body))
	}
}

// streamReadTimeout is the per-read idle deadline for streaming response
// bodies: the stream idle-watchdog value, but never shorter than the
// operator's RequestTimeout. Decoupled from the short header-wait
// RequestTimeout so a slow FIRST token on a large/thinking generation
// (prefill + reasoning before any byte) doesn't false-positive as a
// "context deadline exceeded" mid-stream kill. The watchdog
// (newStreamWatchdog) remains the real stall guard. See ChatStream.
func (c *openAIClient) streamReadTimeout() time.Duration {
	t := c.streamIdleTimeout
	if t == 0 {
		t = DefaultStreamIdleTimeout()
	}
	if c.api.RequestTimeout > t {
		t = c.api.RequestTimeout
	}
	return t
}

// totalResponseBudget is the hard upper bound on a single generation —
// the "give up on the response from the LLM" deadline. The header-wait
// RequestTimeout bounds first-byte and the idle watchdog bounds
// inter-token gaps, but neither caps TOTAL wall time: a model that keeps
// trickling tokens within the idle window runs unbounded. This caps the
// whole call (queue + prefill + thinking + streaming). Tracks
// RequestTimeout so operators tune it via request_timeout_seconds
// (defaultLLMRequestTimeout when unset); deep-thinking workloads that
// legitimately need longer bump that knob and get a longer total budget too.
func (c *openAIClient) totalResponseBudget() time.Duration {
	if c.api.RequestTimeout > 0 {
		return c.api.RequestTimeout
	}
	return defaultLLMRequestTimeout
}

// SystemOne posts a structured decision to a vLLM server's /v1/systemone
// (vLLM 0.32+, started with --logprobs-mode raw_logprobs), the model filled
// in as this client's, and returns the HTTP status and the reply's body.
// core/decide asks through it when the model has it, and reads its own
// answer from the first token's probabilities when it does not (a status of
// 404 or 501, or a server that is not vLLM: status 0).
func (c *openAIClient) SystemOne(ctx context.Context, req map[string]any) (int, []byte, error) {
	if !c.vllm {
		return 0, nil, nil
	}
	req["model"] = c.model
	body, err := json.Marshal(req)
	if err != nil {
		return 0, nil, err
	}
	if c.llamacpp && !c.ownServer {
		if err := AcquireLlamacppSlot(ctx, "systemone"); err != nil {
			return 0, nil, err
		}
		defer ReleaseLlamacppSlot("systemone")
	}
	path := "/v1/systemone"
	if u, err := url.Parse(c.endpoint); err == nil && u.Path != "" {
		path = u.Path + "/systemone"
	}
	hreq, err := c.api.NewRequestWithContext(ctx, "POST", path)
	if err != nil {
		return 0, nil, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Body = io.NopCloser(bytes.NewReader(body))
	hreq.ContentLength = int64(len(body))
	hreq.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	resp, err := c.api.SendRawRequest("", hreq)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, out, err
}

func (c *openAIClient) doRequest(ctx context.Context, body []byte, readTimeout time.Duration) (*http.Response, error) {
	Debug("[%s]: Sending request to %s/chat/completions", c.provider(), c.endpoint)

	// Extract the path portion from the endpoint for APIClient.
	path := "/v1/chat/completions"
	if u, err := url.Parse(c.endpoint); err == nil && u.Path != "" {
		path = u.Path + "/chat/completions"
	}

	req, err := c.api.NewRequestWithContext(ctx, "POST", path)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}

	resp, err := c.api.SendRawRequest("", req)
	if err != nil {
		Debug("[%s]: Request failed: %v", c.provider(), err)
	} else {
		Debug("[%s]: Response status: %d", c.provider(), resp.StatusCode)
		resp.Body = iotimeout.NewReadCloser(resp.Body, readTimeout)
	}
	return resp, err
}

// nativeOllamaChatRequest is the request format for ollama's native /api/chat.
// Note: this uses nativeOllamaMessage (not oaiMessage) so that tool_calls
// arguments are sent as structured objects instead of JSON strings.
type nativeOllamaChatRequest struct {
	Model            string                `json:"model"`
	Messages         []nativeOllamaMessage `json:"messages"`
	Stream           bool                  `json:"stream"`
	Think            *bool                 `json:"think,omitempty"`
	PreserveThinking *bool                 `json:"preserve_thinking,omitempty"`
	Options          map[string]any        `json:"options,omitempty"`
	Format           any                   `json:"format,omitempty"`
	Tools            []oaiTool             `json:"tools,omitempty"`
}

// nativeOllamaMessage is the message format ollama's /api/chat expects.
// Differs from oaiMessage in that ToolCalls.Function.Arguments is an
// object/map, not a JSON string.
type nativeOllamaMessage struct {
	Role      string                 `json:"role"`
	Content   string                 `json:"content"`
	Thinking  string                 `json:"thinking,omitempty"` // preserve_thinking: prior turn's reasoning content
	Images    []string               `json:"images,omitempty"`   // base64-encoded images for vision
	ToolCalls []nativeOllamaToolCall `json:"tool_calls,omitempty"`
}

// nativeOllamaToolCall mirrors ollama's response format for tool calls.
// Ollama returns arguments as a structured object (map), not a JSON string,
// which differs from the OpenAI-compatible /v1 endpoint.
type nativeOllamaToolCall struct {
	Function struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	} `json:"function"`
}

// nativeOllamaChatResponse is the response format from ollama's native /api/chat.
type nativeOllamaChatResponse struct {
	Model   string `json:"model"`
	Message struct {
		Role      string                 `json:"role"`
		Content   string                 `json:"content"`
		Thinking  string                 `json:"thinking,omitempty"`
		ToolCalls []nativeOllamaToolCall `json:"tool_calls,omitempty"`
	} `json:"message"`
	Done            bool `json:"done"`
	PromptEvalCount int  `json:"prompt_eval_count"`
	EvalCount       int  `json:"eval_count"`
}

// nativeOllamaToolCallsToFramework converts ollama's native tool calls into
// the framework's ToolCall type, collapsing byte-identical duplicates.
//
// Ollama's native /api/chat has no per-call `index` to coalesce on the way
// the OpenAI-compatible delta format does. When the backend repeats the same
// tool call across streamed chunks — or emits an accumulating list on each
// chunk — a blind append produces genuine duplicates that the agent loop then
// runs twice in parallel. Collapse on a name+arguments signature: two calls
// with identical name AND args carry no additional information, while calls
// that differ in either survive (legitimate parallel fan-out is preserved).
func nativeOllamaToolCallsToFramework(in []nativeOllamaToolCall) []ToolCall {
	var out []ToolCall
	seen := make(map[string]bool, len(in))
	for _, tc := range in {
		// json.Marshal sorts map keys, so the signature is stable
		// regardless of the order the arguments arrived in.
		argsJSON, _ := json.Marshal(tc.Function.Arguments)
		sig := tc.Function.Name + "\x00" + string(argsJSON)
		if seen[sig] {
			Debug("[ollama]: dropping duplicate tool call name=%s", tc.Function.Name)
			continue
		}
		seen[sig] = true
		out = append(out, ToolCall{
			ID:   fmt.Sprintf("call_%d", len(out)),
			Name: tc.Function.Name,
			Args: tc.Function.Arguments,
		})
	}
	return out
}

// convertToNativeOllamaMessages translates OpenAI-shaped messages into
// ollama's native /api/chat shape. The key difference is that tool_calls
// arguments are sent as parsed objects, not as JSON-encoded strings.
func convertToNativeOllamaMessages(msgs []oaiMessage) []nativeOllamaMessage {
	out := make([]nativeOllamaMessage, len(msgs))
	for i, m := range msgs {
		// Extract text content from the raw JSON. It's either a plain
		// string or an array of content parts (vision format).
		var contentText string
		var images []string
		var plainStr string
		if json.Unmarshal(m.Content, &plainStr) == nil {
			contentText = plainStr
		} else {
			// Try vision array format.
			var parts []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ImageURL *struct {
					URL string `json:"url"`
				} `json:"image_url"`
			}
			if json.Unmarshal(m.Content, &parts) == nil {
				for _, p := range parts {
					if p.Type == "text" {
						contentText = p.Text
					} else if p.Type == "image_url" && p.ImageURL != nil {
						// Strip data URI prefix — Ollama expects raw base64.
						url := p.ImageURL.URL
						if idx := strings.Index(url, ","); idx >= 0 {
							url = url[idx+1:]
						}
						images = append(images, url)
					}
				}
			}
		}
		out[i] = nativeOllamaMessage{
			Role:    m.Role,
			Content: contentText,
			Images:  images,
		}
		for _, tc := range m.ToolCalls {
			args := make(map[string]any)
			if tc.Function.Arguments != "" {
				if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
					Debug("[ollama] failed to parse tool call args for round-trip: %v", err)
				}
			}
			var native nativeOllamaToolCall
			native.Function.Name = tc.Function.Name
			native.Function.Arguments = args
			out[i].ToolCalls = append(out[i].ToolCalls, native)
		}
	}
	return out
}

// modelPreservesThinking reports whether the given Ollama model should run
// with preserve_thinking=true. Auto-enabled for Qwen 3.6+, which supports
// replaying prior thinking blocks in assistant history.
func modelPreservesThinking(model string) bool {
	return strings.Contains(strings.ToLower(model), "qwen3.6")
}

// enrichThinking copies reasoning from the original Message slice into the
// corresponding assistant entries in the native ollama message slice.
// Called when preserve_thinking is enabled so Ollama can replay prior
// thinking blocks in subsequent turns.
func enrichThinking(msgs []nativeOllamaMessage, origMessages []Message) {
	var assistants []string
	for _, m := range origMessages {
		if m.Role == "assistant" {
			assistants = append(assistants, m.Reasoning)
		}
	}
	idx := 0
	for i, m := range msgs {
		if m.Role == "assistant" && idx < len(assistants) {
			msgs[i].Thinking = assistants[idx]
			idx++
		}
	}
}

// truncateForDebug shortens a string for safe debug logging.
func truncateForDebug(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return textutil.HeadBytes(s, max) + fmt.Sprintf("\n... [truncated, %d total bytes]", len(s))
}

// chatViaOllamaNative sends a chat request to ollama's native /api/chat
// endpoint instead of the OpenAI-compatible /v1/chat/completions. This is
// needed for gemma4 because the v1 endpoint silently drops the `think` and
// `options` fields, leaving thinking enabled by default.
func (c *openAIClient) chatViaOllamaNative(ctx context.Context, cfg ChatConfig, messages []Message) (*Response, error) {
	// Acquire a slot from the global Ollama fair-queueing scheduler.
	// The scheduler enforces a global parallelism cap plus per-caller
	// round-robin so one app can't monopolize the local model.
	// Unconfigured → passes through immediately.
	caller := cfg.Caller
	if !c.ownServer {
		if err := AcquireOllamaSlot(checkPriority(ctx, cfg), caller); err != nil {
			return nil, err
		}
		defer ReleaseOllamaSlot(caller)
	}

	// Master override: if DisableThinking is set in the provider config,
	// force think=false regardless of what the caller passed. This is the
	// escape hatch for thinking hangs on local models.
	if c.disableThinking {
		f := false
		cfg.Think = &f
	}
	applyVisionDefaults(&cfg, messages)
	// Strip native tool specs when the model doesn't support function calling.
	// Tools are handled via text prompts at the agent loop level instead.
	if !c.nativeTools {
		cfg.Tools = nil
	}

	// Build messages using the same logic as the OpenAI path, then convert
	// to ollama's native shape (tool_call arguments as object, not string).
	oaiMsgs := c.buildMessages(cfg, messages)
	msgs := convertToNativeOllamaMessages(oaiMsgs)

	options := map[string]any{"num_ctx": c.ollamaNumCtx()}
	c.applySamplerOptions(options, cfg)
	// num_predict (Ollama's max_tokens) intentionally omitted — local
	// inference doesn't need a billing/rate-limit cap, and Ollama's
	// default of -1 (unlimited) lets EOS terminate naturally. See
	// isLocal() comment.
	_ = cfg.MaxTokens
	payload := nativeOllamaChatRequest{
		Model:    cfg.Model,
		Messages: msgs,
		Stream:   false,
		Think:    cfg.Think,
		Options:  options,
		Tools:    buildOAITools(cfg.Tools),
	}
	preserve := modelPreservesThinking(cfg.Model)
	if preserve {
		t := true
		payload.PreserveThinking = &t
		enrichThinking(msgs, messages)
	}
	if cfg.JSONMode {
		payload.Format = "json"
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	c.snoopRequest(body, false)
	go logPrefixDivergence(c.provider(), routeForLog(cfg), body)

	Debug("[ollama]: Sending request to %s/api/chat (tools=%d, body=%d bytes, think=%s, preserve_thinking=%v, json=%v)", c.api.Server, len(payload.Tools), len(body), fmtThink(cfg.Think), preserve, cfg.JSONMode)
	req, err := c.api.NewRequestWithContext(ctx, "POST", "/api/chat")
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	// Force the transport to hard-close the connection after this request
	// rather than returning it to the idle pool. When ctx is cancelled
	// mid-flight, this ensures ollama sees a TCP disconnect on its next
	// write and aborts generation instead of silently finishing the
	// zombie call while blocking the NUM_PARALLEL slot.
	req.Close = true

	resp, err := c.api.SendRawRequest("", req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	resp.Body = iotimeout.NewReadCloser(resp.Body, c.api.RequestTimeout)

	// Abort promptly if the caller cancelled while we were waiting for
	// the response to start.
	if ctx.Err() != nil {
		resp.Body.Close()
		return nil, ctx.Err()
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	snoopOAIResponse(resp.StatusCode, respBody)

	if resp.StatusCode != http.StatusOK {
		Debug("[ollama] error response: status=%d body=%s", resp.StatusCode, string(respBody))
		if !cfg.MaskDebug {
			Debug("[ollama] outgoing payload (truncated to 4KB):\n%s", truncateForDebug(string(body), 4096))
		}
		return nil, refused(&APIError{StatusCode: resp.StatusCode, Message: string(respBody), Provider: "ollama"}, c.model)
	}

	var result nativeOllamaChatResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to decode native ollama response: %w", err)
	}

	Debug("[ollama]: Response: model=%s input_tokens=%d output_tokens=%d tool_calls=%d", result.Model, result.PromptEvalCount, result.EvalCount, len(result.Message.ToolCalls))

	// Convert ollama's structured tool calls into the framework's ToolCall type.
	toolCalls := nativeOllamaToolCallsToFramework(result.Message.ToolCalls)

	return &Response{
		Content:      result.Message.Content,
		Reasoning:    result.Message.Thinking,
		Model:        result.Model,
		InputTokens:  result.PromptEvalCount,
		OutputTokens: result.EvalCount,
		ToolCalls:    toolCalls,
	}, nil
}

// chatStreamViaOllamaNative streams a chat completion through ollama's native
// /api/chat endpoint. The native endpoint emits newline-delimited JSON objects
// rather than SSE, with each chunk containing a `message.content` delta.
func (c *openAIClient) chatStreamViaOllamaNative(ctx context.Context, cfg ChatConfig, messages []Message, handler StreamHandler) (*Response, error) {
	// Acquire a slot from the global Ollama fair-queueing scheduler.
	// See chatViaOllamaNative for details.
	caller := cfg.Caller
	if !c.ownServer {
		if err := AcquireOllamaSlot(checkPriority(ctx, cfg), caller); err != nil {
			return nil, err
		}
		defer ReleaseOllamaSlot(caller)
	}

	// Master overrides: see chatViaOllamaNative for rationale.
	if c.disableThinking {
		f := false
		cfg.Think = &f
	}
	applyVisionDefaults(&cfg, messages)
	if !c.nativeTools {
		cfg.Tools = nil
	}

	oaiMsgs := c.buildMessages(cfg, messages)
	msgs := convertToNativeOllamaMessages(oaiMsgs)

	options := map[string]any{"num_ctx": c.ollamaNumCtx()}
	c.applySamplerOptions(options, cfg)
	// num_predict intentionally omitted for the same reason as the
	// non-streaming path above — let EOS terminate naturally.
	_ = cfg.MaxTokens
	payload := nativeOllamaChatRequest{
		Model:    cfg.Model,
		Messages: msgs,
		Stream:   true,
		Think:    cfg.Think,
		Options:  options,
		Tools:    buildOAITools(cfg.Tools),
	}
	preserve := modelPreservesThinking(cfg.Model)
	if preserve {
		t := true
		payload.PreserveThinking = &t
		enrichThinking(msgs, messages)
	}
	if cfg.JSONMode {
		payload.Format = "json"
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	c.snoopRequest(body, true)
	go logPrefixDivergence(c.provider(), routeForLog(cfg), body)

	Debug("[ollama]: Sending stream request to %s/api/chat (tools=%d, body=%d bytes, think=%s, preserve_thinking=%v, json=%v)", c.api.Server, len(payload.Tools), len(body), fmtThink(cfg.Think), preserve, cfg.JSONMode)
	req, err := c.api.NewRequestWithContext(ctx, "POST", "/api/chat")
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	// Force the transport to hard-close the connection on completion or
	// cancellation rather than pooling it.
	req.Close = true

	resp, err := c.api.SendRawRequest("", req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// Streaming: per-read idle deadline tracks the watchdog value, not
	// the short header-wait RequestTimeout — see streamReadTimeout.
	resp.Body = iotimeout.NewReadCloser(resp.Body, c.streamReadTimeout())

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(resp.Body)
		return nil, refused(&APIError{StatusCode: resp.StatusCode, Message: string(errBody), Provider: "ollama"}, c.model)
	}

	var content, reasoning strings.Builder
	var model string
	var inputTokens, outputTokens int
	var streamedToolCalls []nativeOllamaToolCall

	watchdog := newStreamWatchdog(resp.Body, c.streamIdleTimeout, "ollama")
	defer watchdog.Stop()

	scanner := bufio.NewScanner(watchdog)
	scanner.Buffer(make([]byte, 0, 1024*1024), 1024*1024)
	for scanner.Scan() {
		// Check for cancellation on every chunk. When ctx is cancelled,
		// break out of the scan loop, explicitly close the body to force
		// an immediate TCP teardown, and return the ctx error. Without
		// this check the scanner would keep processing any chunks that
		// were already buffered from the server before the cancel fired.
		if ctx.Err() != nil {
			resp.Body.Close()
			return nil, ctx.Err()
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var chunk struct {
			Model   string `json:"model"`
			Message struct {
				Role      string                 `json:"role"`
				Content   string                 `json:"content"`
				Thinking  string                 `json:"thinking,omitempty"`
				ToolCalls []nativeOllamaToolCall `json:"tool_calls,omitempty"`
			} `json:"message"`
			Done            bool `json:"done"`
			PromptEvalCount int  `json:"prompt_eval_count"`
			EvalCount       int  `json:"eval_count"`
		}
		if err := json.Unmarshal([]byte(line), &chunk); err != nil {
			continue
		}
		if chunk.Model != "" {
			model = chunk.Model
		}
		if chunk.Message.Content != "" {
			content.WriteString(chunk.Message.Content)
			if handler != nil {
				handler(chunk.Message.Content)
			}
		}
		if chunk.Message.Thinking != "" {
			reasoning.WriteString(chunk.Message.Thinking)
		}
		if len(chunk.Message.ToolCalls) > 0 {
			streamedToolCalls = append(streamedToolCalls, chunk.Message.ToolCalls...)
		}
		if chunk.Done {
			inputTokens = chunk.PromptEvalCount
			outputTokens = chunk.EvalCount
		}
	}
	// If ctx was cancelled while the scanner was mid-read, surface that
	// as the primary error rather than whatever scanner.Err() returns
	// from the aborted connection.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if watchdog.Fired() {
		return nil, fmt.Errorf("%w from ollama (model=%s)", errStreamIdleTimeout, model)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("native stream read error: %w", err)
	}

	// Convert ollama's structured tool calls into the framework's ToolCall type.
	toolCalls := nativeOllamaToolCallsToFramework(streamedToolCalls)

	Debug("[ollama]: Stream complete: model=%s input_tokens=%d output_tokens=%d tool_calls=%d", model, inputTokens, outputTokens, len(toolCalls))

	return &Response{
		Content:      content.String(),
		Reasoning:    reasoning.String(),
		Model:        model,
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
		ToolCalls:    toolCalls,
	}, nil
}

// Chat sends a non-streaming request.
func (c *openAIClient) Chat(ctx context.Context, messages []Message, opts ...ChatOption) (*Response, error) {
	cfg := applyOpts(c.model, 0, opts)
	c.effort.resolve(&cfg)

	// Hard total-response deadline: give up on the LLM if the whole call
	// (queue + prefill + thinking + streaming) exceeds the budget. The
	// per-read/header timeouts don't bound a continuously-trickling
	// generation; this does. See totalResponseBudget. Vision calls get a
	// tighter cap (llmVisionRequestTimeout) — never a looser one — so a
	// hung image round fails fast enough for the retry wrapper to matter.
	budget := c.totalResponseBudget()
	if hasImages(messages) {
		if v := llmVisionRequestTimeout(); v > 0 && v < budget {
			budget = v
		}
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	// Ollama runs locally with no per-token cost — always remove the
	// token limit so the model generates until its natural stop token.
	if c.isOllama() {
		cfg.MaxTokens = 0
	}

	// Route ALL ollama traffic through the native /api/chat endpoint.
	// The /v1/chat/completions endpoint silently drops `think` and `options`
	// fields, which breaks thinking control and context window sizing.
	if c.isOllama() {
		return c.chatViaOllamaNative(ctx, cfg, messages)
	}

	// Which model is behind the name, asked now and then (watchServedModel).
	c.watchServedModel()

	// llama.cpp is single-threaded. Serialize requests so concurrent
	// callers (e.g. background consolidation + a new session) queue up
	// here instead of racing to the server and getting 503s.
	if c.llamacpp && !c.ownServer {
		if err := AcquireLlamacppSlot(checkPriority(ctx, cfg), cfg.Caller); err != nil {
			return nil, err
		}
		defer ReleaseLlamacppSlot(cfg.Caller)
	}

	// At this point we know it's NOT ollama (ollama is routed through native).
	if c.disableThinking {
		f := false
		cfg.Think = &f
	}
	applyVisionDefaults(&cfg, messages)
	if c.shouldApplyNoThinkDirective(cfg) {
		messages = c.applyNoThinkDirective(&cfg, messages)
	}
	// A local server is not sent the caller's cap as is (localOutputCap):
	// local inference has no per-token billing, and a cap the caller
	// underestimated clips structured output mid-string. Cloud providers
	// keep the cap as a billing guard.
	maxTokens := cfg.MaxTokens
	if c.isLocal() {
		maxTokens = c.localMaxTokens(cfg, messages)
	}
	cfg, messages = c.renderLateToolsInline(cfg, messages)
	payload := oaiRequest{
		Model:     cfg.Model,
		Messages:  c.buildMessages(cfg, messages),
		MaxTokens: maxTokens,
		Tools:     buildOAITools(cfg.Tools),
	}
	if cfg.DecidePrefix != "" {
		if !c.vllm {
			return nil, &APIError{Provider: c.provider(), Message: "a decision needs a vLLM server: this model is served by " + c.provider()}
		}
		if decideInstructed(cfg.Model) {
			// This model cannot continue a pre-started reply
			// (fieldContinueFinal): it is asked to begin with the prefix,
			// and the decision is read at the token after it
			// (tokenAfterPrefix).
			payload.Messages = append(payload.Messages, oaiMessage{Role: "user", Content: oaiTextContent("Begin your reply with exactly: " + cfg.DecidePrefix)})
			payload.MaxTokens = decideInstructedTokens
		} else {
			// The reply is pre-started and continued by one token, whose
			// alternatives are the decision's answer.
			no := false
			payload.Messages = append(payload.Messages, oaiMessage{Role: "assistant", Content: oaiTextContent(cfg.DecidePrefix)})
			payload.ContinueFinalMessage, payload.AddGenerationPrompt, payload.MaxTokens = true, &no, 1
		}
		payload.Logprobs, payload.TopLogprobs = true, max(cfg.TopLogprobs, 1)
	}
	c.applySamplers(&payload, cfg)
	if c.llamacpp {
		payload.ChatTemplateKwargs = c.llamacppChatTemplateKwargs(cfg)
		payload.ThinkingBudgetTokens = c.llamacppThinkBudget(cfg)
		// llama.cpp counts thinking tokens against max_tokens, so inflate
		// the limit by the budget to ensure response tokens remain after thinking.
		if payload.ThinkingBudgetTokens != nil && *payload.ThinkingBudgetTokens > 0 && payload.MaxTokens > 0 {
			payload.MaxTokens += *payload.ThinkingBudgetTokens
		}
	} else {
		c.applyThinkFields(&payload, cfg)
	}
	if cfg.JSONMode {
		payload.ResponseFormat = &oaiResponseFormat{Type: "json_object"}
	}

	applyAdaptations(&payload)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	body = overrideBody(ctx, body)

	c.snoopRequest(body, false)
	go logPrefixDivergence(c.provider(), routeForLog(cfg), body)

	ctxDeadline := "none"
	if d, ok := ctx.Deadline(); ok {
		ctxDeadline = time.Until(d).Round(time.Millisecond).String()
	}
	Debug("[%s]: Sending request (route=%s, body=%d bytes, think=%s, thinking_budget=%s, json=%v, budget=%s ctx_deadline=%s)", c.provider(), routeForLog(cfg), len(body), fmtThink(cfg.Think), fmtThinkBudget(payload.ThinkingBudgetTokens), cfg.JSONMode, budget, ctxDeadline)
	// Non-streaming: the whole body arrives as one read, so the
	// operator's RequestTimeout (the header-wait / response budget)
	// applies directly.
	// What the call is for rides with it, so a peer serving it can say so.
	sentAt := time.Now()
	resp, err := c.doRequest(withCallRoute(ctx, routeForLog(cfg)), body, c.api.RequestTimeout)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	snoopOAIResponse(resp.StatusCode, respBody)

	if resp.StatusCode != http.StatusOK {
		msg := string(respBody)
		var apiErr oaiError
		if json.Unmarshal(respBody, &apiErr) == nil && apiErr.Error.Message != "" {
			msg = apiErr.Error.Message
		}
		return nil, noteIfReasoningEffortRefused(payload, refused(&APIError{StatusCode: resp.StatusCode, Message: msg, Provider: c.provider()}, c.model))
	}

	var result oaiResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	content := ""
	reasoning := ""
	finishReason := ""
	var toolCalls []ToolCall
	if len(result.Choices) > 0 {
		content = result.Choices[0].Message.Content
		// Prefer reasoning_content (current llama.cpp + Qwen 3.6); fall back
		// to reasoning for older builds and other backends. Don't silently
		// drop one if the other is empty.
		reasoning = result.Choices[0].Message.ReasoningContent
		if reasoning == "" {
			reasoning = result.Choices[0].Message.Reasoning
		}
		finishReason = result.Choices[0].FinishReason
		toolCalls = parseOAIToolCalls(result.Choices[0].Message.ToolCalls)

		// Ollama's OpenAI-compatible endpoint embeds <think> blocks
		// directly in content rather than separating them into reasoning.
		if reasoning == "" && strings.Contains(content, "<think>") {
			if thinkBlockRE.MatchString(content) {
				if m := thinkBlockRE.FindString(content); m != "" {
					reasoning = strings.TrimSpace(m[len("<think>") : len(m)-len("</think>")-1])
				}
				content = strings.TrimSpace(thinkBlockRE.ReplaceAllString(content, ""))
			} else if thinkUnclosedRE.MatchString(content) {
				// Token limit hit before </think> — entire content is reasoning.
				reasoning = strings.TrimSpace(content[len("<think>"):])
				content = ""
			}
		}
		// Defensive cleanup for backends that populate reasoning_content AND
		// still leak think delimiters into content (Qwen3 dense + llama.cpp
		// chat-template variants do this). StripThinkTags handles full blocks,
		// unclosed openers, and orphan closers anywhere — not just the leading
		// cases the prior inline logic caught.
		content, _ = StripThinkTags(content)

		// Always trace reasoning when present.
		if reasoning != "" {
			Trace("[%s]: <-- REASONING:\n%s", c.provider(), reasoning)
		}
	}

	reasoningTokens := result.Usage.CompletionTokensDetails.ReasoningTokens
	if reasoningTokens == 0 && reasoning != "" && (content != "" || len(toolCalls) > 0) {
		// Backend didn't report a reasoning-token breakdown but we
		// have visible reasoning + content; estimate by char ratio so
		// debug output still surfaces "where did the budget go."
		reasoningTokens = estimateReasoningTokens(result.Usage.CompletionTokens, reasoning, content, toolCalls)
	}
	Debug("[%s]: Response: model=%s input_tokens=%d output_tokens=%d (reasoning=%d) tool_calls=%d finish=%s",
		c.provider(), result.Model, result.Usage.PromptTokens, result.Usage.CompletionTokens, reasoningTokens, len(toolCalls), finishReason)
	c.noteThinkOffIgnored(cfg, result.Usage.CompletionTokens, reasoningTokens)

	// finish_reason == "length" with empty content means thinking burned the
	// entire output budget. Surface this so the agent loop can retry instead
	// of accepting an empty response as terminal.
	if finishReason == "length" && content == "" && len(toolCalls) == 0 {
		return nil, &APIError{Message: fmt.Sprintf("empty LLM response: finish_reason=length after %d output tokens (raise max_tokens or disable thinking for this call)", result.Usage.CompletionTokens), Provider: c.provider()}
	}

	out := &Response{
		Content:         content,
		Reasoning:       reasoning,
		ToolCalls:       toolCalls,
		Model:           result.Model,
		InputTokens:     result.Usage.PromptTokens,
		OutputTokens:    result.Usage.CompletionTokens,
		ReasoningTokens: reasoningTokens,
		// finish_reason was read above but only ever reached the Debug
		// line, so StopReason was empty for every OpenAI-compatible
		// backend — the whole local fleet. Callers were left inferring
		// "the model is done" from an empty ToolCalls slice, which is
		// exactly what the field's doc comment says not to do, and what
		// let a cleanly-finished answer get re-read as a tool call.
		StopReason: finishReason,
	}
	if len(result.Choices) > 0 && result.Choices[0].Logprobs != nil && len(result.Choices[0].Logprobs.Content) > 0 {
		// A pre-started reply's decision is its first token; an instructed
		// one's is the token after the prefix the reply was told to begin
		// with, and none when it did not write it.
		content := result.Choices[0].Logprobs.Content
		at := 0
		if cfg.DecidePrefix != "" && !payload.ContinueFinalMessage {
			tokens := make([]string, len(content))
			for i := range content {
				tokens[i] = content[i].Token
			}
			at = tokenAfterPrefix(tokens, cfg.DecidePrefix)
		}
		if at >= 0 && at < len(content) {
			for _, tl := range content[at].TopLogprobs {
				out.TopLogprobs = append(out.TopLogprobs, struct {
					Token   string
					Logprob float64
				}{tl.Token, tl.Logprob})
			}
		}
	}
	if result.Timings != nil {
		out.PredictedPerSecond = result.Timings.PredictedPerSecond
		out.PromptPerSecond = result.Timings.PromptPerSecond
		out.PromptTokensPrefilled = result.Timings.PromptN
		out.PrefillMS = result.Timings.PromptMS
	} else {
		out.PromptTokensPrefilled = prefilledFromCacheReport(result.Usage.PromptTokens, result.Usage.PromptTokensDetails.CachedTokens)
	}
	logPrefillReuse(c.provider(), out)
	logCallDone(c.provider(), routeForLog(cfg), sentAt, out)
	return out, nil
}

// estimateReasoningTokens approximates the reasoning-channel share of
// total output tokens via char ratio when the backend doesn't report
// the breakdown directly. Tokenization isn't perfectly proportional
// to char count, but for surfacing "thinking ate 90% of the budget"
// patterns this is plenty accurate.
func estimateReasoningTokens(total int, reasoning, content string, toolCalls []ToolCall) int {
	if total <= 0 || reasoning == "" {
		return 0
	}
	rChars := len(reasoning)
	cChars := len(content)
	tChars := 0
	for _, tc := range toolCalls {
		tChars += len(tc.Name) + 4
		for k, v := range tc.Args {
			tChars += len(k) + len(fmt.Sprint(v)) + 6
		}
	}
	denom := rChars + cChars + tChars
	if denom == 0 {
		return 0
	}
	// int64 for the product: total*rChars can exceed 2^31 (e.g. 32k tokens *
	// 100k chars) and overflow a 32-bit int before the divide.
	return int(int64(total) * int64(rChars) / int64(denom))
}

// ChatStream sends a streaming request.
func (c *openAIClient) ChatStream(ctx context.Context, messages []Message, handler StreamHandler, opts ...ChatOption) (*Response, error) {
	cfg := applyOpts(c.model, 0, opts)
	c.effort.resolve(&cfg)

	// Hard total-response deadline — see Chat(). A streaming generation
	// that keeps emitting tokens within the idle window would otherwise
	// run unbounded; this is the "give up on the response" cap.
	ctx, cancel := context.WithTimeout(ctx, c.totalResponseBudget())
	defer cancel()

	// See Chat() — Ollama runs locally, no token limit needed.
	if c.isOllama() {
		cfg.MaxTokens = 0
	}

	// Route ALL ollama traffic through the native /api/chat endpoint.
	if c.isOllama() {
		return c.chatStreamViaOllamaNative(ctx, cfg, messages, handler)
	}

	c.watchServedModel()

	// Serialize llama.cpp requests — see Chat() for rationale.
	if c.llamacpp && !c.ownServer {
		if err := AcquireLlamacppSlot(checkPriority(ctx, cfg), cfg.Caller); err != nil {
			return nil, err
		}
		defer ReleaseLlamacppSlot(cfg.Caller)
	}

	if c.disableThinking {
		f := false
		cfg.Think = &f
	}
	applyVisionDefaults(&cfg, messages)
	if c.shouldApplyNoThinkDirective(cfg) {
		messages = c.applyNoThinkDirective(&cfg, messages)
	}
	// A local server's cap: see the non-streaming path above.
	streamMaxTokens := cfg.MaxTokens
	if c.isLocal() {
		streamMaxTokens = c.localMaxTokens(cfg, messages)
	}
	cfg, messages = c.renderLateToolsInline(cfg, messages)
	payload := oaiRequest{
		Model:         cfg.Model,
		Messages:      c.buildMessages(cfg, messages),
		MaxTokens:     streamMaxTokens,
		Stream:        true,
		StreamOptions: &oaiStreamOptions{IncludeUsage: true},
		Tools:         buildOAITools(cfg.Tools),
	}
	c.applySamplers(&payload, cfg)
	if c.llamacpp {
		payload.ChatTemplateKwargs = c.llamacppChatTemplateKwargs(cfg)
		payload.ThinkingBudgetTokens = c.llamacppThinkBudget(cfg)
		if payload.ThinkingBudgetTokens != nil && *payload.ThinkingBudgetTokens > 0 && payload.MaxTokens > 0 {
			payload.MaxTokens += *payload.ThinkingBudgetTokens
		}
	} else {
		c.applyThinkFields(&payload, cfg)
	}
	if cfg.JSONMode {
		payload.ResponseFormat = &oaiResponseFormat{Type: "json_object"}
	}

	applyAdaptations(&payload)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	body = overrideBody(ctx, body)

	c.snoopRequest(body, true)
	go logPrefixDivergence(c.provider(), routeForLog(cfg), body)

	// Streaming per-read deadline. A slow FIRST token on a large /
	// thinking generation is normal — prefill + reasoning happen before
	// any byte is emitted — so the short header-wait RequestTimeout must
	// NOT bound inter-token gaps. Doing so produced false "context
	// deadline exceeded" kills mid-stream even though the server was
	// healthily working (200 headers received, then prefilling). Use the
	// stream idle-watchdog value as the per-read deadline (never shorter
	// than RequestTimeout); newStreamWatchdog below is the real stall
	// guard. Operators tune fail-fast via RequestTimeout without
	// strangling legitimately-slow streams.
	watchdogTimeout := c.streamIdleTimeout
	if watchdogTimeout == 0 {
		watchdogTimeout = DefaultStreamIdleTimeout()
	}
	streamRead := c.streamReadTimeout()
	ctxDeadline := "none"
	if d, ok := ctx.Deadline(); ok {
		ctxDeadline = time.Until(d).Round(time.Millisecond).String()
	}
	Debug("[%s]: Sending stream request (route=%s, body=%d bytes, think=%s, thinking_budget=%s, json=%v, per_read=%s watchdog=%s req_timeout=%s ctx_deadline=%s)",
		c.provider(), routeForLog(cfg), len(body), fmtThink(cfg.Think), fmtThinkBudget(payload.ThinkingBudgetTokens), cfg.JSONMode, streamRead, watchdogTimeout, c.api.RequestTimeout, ctxDeadline)
	sentAt := time.Now()
	resp, err := c.doRequest(withCallRoute(ctx, routeForLog(cfg)), body, streamRead)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		snoopOAIResponse(resp.StatusCode, respBody)
		msg := string(respBody)
		var apiErr oaiError
		if json.Unmarshal(respBody, &apiErr) == nil && apiErr.Error.Message != "" {
			msg = apiErr.Error.Message
		}
		return nil, noteIfReasoningEffortRefused(payload, refused(&APIError{StatusCode: resp.StatusCode, Message: msg, Provider: c.provider()}, c.model))
	}

	var full strings.Builder
	var reasoning strings.Builder
	var model string
	var inputTokens, outputTokens, reasoningTokens int
	var predictedPerSecond, promptPerSecond, promptMS float64
	var promptN, cachedTokens int

	// Accumulate tool call fragments by index.
	toolCallBuilders := make(map[int]*struct {
		id   string
		name strings.Builder
		args strings.Builder
	})

	// Idle-read watchdog: if no bytes arrive from the server for
	// c.streamIdleTimeout (60s default), close the body to abort the
	// blocking Read. Distinct from iotimeout's per-Read 5-minute
	// deadline (which is too long to catch stream stalls before the
	// operator gives up). Catches the "200 OK then silence" pattern
	// from KV-cache contention, slot deadlock, or upstream hiccups.
	watchdog := newStreamWatchdog(resp.Body, c.streamIdleTimeout, c.provider())
	defer watchdog.Stop()

	scanner := bufio.NewScanner(watchdog)
	scanner.Buffer(make([]byte, 0, 1024*1024), 1024*1024) // 1MB buffer for thinking models
	totalLines := 0
	skipCount := 0
	contentCount := 0
	finishReason := ""
	sawDone := false
	var clock decodeClock
	for scanner.Scan() {
		totalLines++
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			sawDone = true
			break
		}

		var chunk oaiStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			skipCount++
			continue
		}

		if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != "" {
			contentCount++
		}

		if chunk.Model != "" {
			model = chunk.Model
		}
		if chunk.Usage != nil {
			inputTokens = chunk.Usage.PromptTokens
			outputTokens = chunk.Usage.CompletionTokens
			reasoningTokens = chunk.Usage.CompletionTokensDetails.ReasoningTokens
			cachedTokens = chunk.Usage.PromptTokensDetails.CachedTokens
		}
		if chunk.Timings != nil {
			predictedPerSecond = chunk.Timings.PredictedPerSecond
			promptPerSecond = chunk.Timings.PromptPerSecond
			promptN = chunk.Timings.PromptN
			promptMS = chunk.Timings.PromptMS
		}

		if len(chunk.Choices) > 0 {
			delta := chunk.Choices[0].Delta
			if chunk.Choices[0].FinishReason != "" {
				finishReason = chunk.Choices[0].FinishReason
			}
			if delta.Content != "" || delta.ReasoningContent != "" || delta.Reasoning != "" || len(delta.ToolCalls) > 0 {
				clock.mark()
			}

			// Thinking models (qwen3, deepseek-r1, etc.) emit reasoning in
			// a separate field. llama.cpp + Qwen 3.6 use reasoning_content;
			// some other backends use reasoning. Accept both. When the
			// caller installed a reasoning handler (via WithReasoningStream),
			// fan out reasoning chunks to it for live-thinking UI.
			if delta.ReasoningContent != "" {
				reasoning.WriteString(delta.ReasoningContent)
				if cfg.ReasoningHandler != nil {
					cfg.ReasoningHandler(delta.ReasoningContent)
				}
			}
			if delta.Reasoning != "" {
				reasoning.WriteString(delta.Reasoning)
				if cfg.ReasoningHandler != nil {
					cfg.ReasoningHandler(delta.Reasoning)
				}
			}

			if delta.Content != "" {
				full.WriteString(delta.Content)
				if handler != nil {
					handler(delta.Content)
				}
			}
			for _, tc := range delta.ToolCalls {
				idx := tc.Index
				if _, ok := toolCallBuilders[idx]; !ok {
					toolCallBuilders[idx] = &struct {
						id   string
						name strings.Builder
						args strings.Builder
					}{}
				}
				b := toolCallBuilders[idx]
				if tc.ID != "" {
					b.id = tc.ID
				}
				if tc.Function.Name != "" {
					b.name.WriteString(tc.Function.Name)
				}
				if tc.Function.Arguments != "" {
					b.args.WriteString(tc.Function.Arguments)
				}
			}
		}
	}

	// Ollama's OpenAI-compatible endpoint embeds <think> blocks
	// directly in streamed content rather than using the reasoning field.
	if reasoning.Len() == 0 && strings.Contains(full.String(), "<think>") {
		raw := full.String()
		if thinkBlockRE.MatchString(raw) {
			if m := thinkBlockRE.FindString(raw); m != "" {
				reasoning.Reset()
				reasoning.WriteString(strings.TrimSpace(m[len("<think>") : len(m)-len("</think>")-1]))
			}
			full.Reset()
			full.WriteString(strings.TrimSpace(thinkBlockRE.ReplaceAllString(raw, "")))
		} else if thinkUnclosedRE.MatchString(raw) {
			reasoning.Reset()
			reasoning.WriteString(strings.TrimSpace(raw[len("<think>"):]))
			full.Reset()
		}
	}
	// Defensive cleanup for backends that stream reasoning into a
	// separate field AND still leak think-block fragments into content
	// (Qwen3 dense + llama.cpp chat-template variants).
	if strings.Contains(full.String(), "<think>") {
		cleaned := strings.TrimSpace(thinkBlockRE.ReplaceAllString(full.String(), ""))
		full.Reset()
		full.WriteString(cleaned)
	}
	if trimmed := strings.TrimLeft(full.String(), " \t\r\n"); strings.HasPrefix(trimmed, "</think>") {
		cleaned := strings.TrimSpace(strings.TrimPrefix(trimmed, "</think>"))
		full.Reset()
		full.WriteString(cleaned)
	}

	// Always trace reasoning when present.
	if reasoning.Len() > 0 {
		Trace("[%s]: <-- REASONING:\n%s", c.provider(), reasoning.String())
	}

	if reasoning.Len() > 0 {
		Debug("[%s]: reasoning present (%d chars), content=%d chars", c.provider(), reasoning.Len(), full.Len())
	}

	if watchdog.Fired() {
		// Idle deadline tripped — body was force-closed under the
		// scanner. Surface as a transient error (matched on the
		// streamIdleTimeoutMarker substring by isTransientError) so
		// the retry layer takes another shot. Include byte/line counts
		// at the moment of stall for future log-correlation.
		return nil, fmt.Errorf("%w from %s after %d lines, %d content chunks, %d body chars (model=%s, finish=%s)",
			errStreamIdleTimeout, c.provider(), totalLines, contentCount, full.Len(), model, finishReason)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("stream read error: %w", err)
	}

	var toolCalls []ToolCall
	for _, b := range toolCallBuilders {
		args, argsErr := decodeOAIToolArgs(b.args.String())
		toolCalls = append(toolCalls, ToolCall{
			ID:        b.id,
			Name:      b.name.String(),
			Args:      args,
			ArgsError: argsErr,
		})
	}

	if reasoningTokens == 0 && reasoning.Len() > 0 && (full.Len() > 0 || len(toolCalls) > 0) {
		reasoningTokens = estimateReasoningTokens(outputTokens, reasoning.String(), full.String(), toolCalls)
	}
	Debug("[%s]: Stream complete: model=%s input_tokens=%d output_tokens=%d (reasoning=%d) tool_calls=%d finish=%s (lines=%d content=%d skipped=%d, resp=%d chars)", c.provider(), model, inputTokens, outputTokens, reasoningTokens, len(toolCalls), finishReason, totalLines, contentCount, skipCount, full.Len())
	c.noteThinkOffIgnored(cfg, outputTokens, reasoningTokens)
	Trace("<-- STREAM COMPLETE: model=%s input_tokens=%d output_tokens=%d", model, inputTokens, outputTokens)
	if full.Len() > 0 {
		Trace("<-- RESPONSE TEXT:\n%s", full.String())
	}
	for _, tc := range toolCalls {
		argsJSON, _ := json.Marshal(tc.Args)
		Trace("<-- TOOL CALL: id=%s name=%s args=%s", tc.ID, tc.Name, string(argsJSON))
	}

	// Detect empty response with consumed output tokens — the model hit its
	// output ceiling mid-generation and the stream completed with no content.
	// Return an error so the agent loop can retry (thinking disabled or lower
	// max_tokens gives the model room for actual output).
	if outputTokens > 0 && full.Len() == 0 && reasoning.Len() == 0 && len(toolCalls) == 0 {
		return nil, &APIError{Message: fmt.Sprintf("empty LLM response after consuming %d output tokens (model hit output ceiling mid-generation)", outputTokens), Provider: c.provider()}
	}
	// finish_reason == "length" with empty content is the same problem — thinking
	// burned the entire budget and no answer was emitted. Surface explicitly so
	// the agent loop's retry kicks in.
	if finishReason == "length" && full.Len() == 0 && len(toolCalls) == 0 {
		return nil, &APIError{Message: fmt.Sprintf("empty LLM response: finish_reason=length after %d output tokens (raise max_tokens or disable thinking for this call)", outputTokens), Provider: c.provider()}
	}
	// The body ended with neither a finish_reason nor [DONE]: the backend
	// never said the reply was over, so it is not. A peer proxy that gave up
	// on a silent upstream, or a connection that dropped mid-generation, ends
	// the body cleanly from here — and what had arrived was returned as a
	// finished answer, delivered with nothing to say it stopped short.
	if finishReason == "" && !sawDone && (full.Len() > 0 || len(toolCalls) > 0) {
		Warn("[%s]: stream ended before finish_reason or [DONE], returning %d chars as an interrupted reply", c.provider(), full.Len())
		finishReason = stopInterrupted
	}

	// llama.cpp reports its own decode rate; anything else is timed here.
	if predictedPerSecond == 0 {
		predictedPerSecond = clock.rate(outputTokens)
	}
	streamed := &Response{
		Content:            full.String(),
		Reasoning:          reasoning.String(),
		ToolCalls:          toolCalls,
		Model:              model,
		InputTokens:        inputTokens,
		OutputTokens:       outputTokens,
		ReasoningTokens:    reasoningTokens,
		PredictedPerSecond: predictedPerSecond,
		PromptPerSecond:    promptPerSecond,

		PromptTokensPrefilled: promptN,
		PrefillMS:             promptMS,
		// See the non-streaming path: finish_reason reached the Debug
		// line and nowhere else, leaving StopReason empty for every
		// OpenAI-compatible backend.
		StopReason: finishReason,
	}
	// A server with no timings (vLLM) still says how much came from its
	// cache; its prefill time is not reported, so the wait for the first
	// token stands in for it below.
	if promptN == 0 {
		streamed.PromptTokensPrefilled = prefilledFromCacheReport(inputTokens, cachedTokens)
	}
	logFirstToken(c.provider(), routeForLog(cfg), sentAt, clock.first)
	logPrefillReuse(c.provider(), streamed)
	logCallDone(c.provider(), routeForLog(cfg), sentAt, streamed)
	return streamed, nil
}

// routeForLog names what a call is for in the request log: its route key, or
// its caller, so a call seen at the model server can be traced to the feature
// that made it. "unnamed" when it carries neither.
func routeForLog(cfg ChatConfig) string {
	if r := strings.TrimSpace(cfg.RouteKey); r != "" {
		return r
	}
	if c := strings.TrimSpace(cfg.Caller); c != "" {
		return "caller:" + c
	}
	return "unnamed"
}
