package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/cmcoffee/gohort/core/effort"
	"github.com/cmcoffee/snugforge/apiclient"
)

const (
	anthropicEndpoint   = "https://api.anthropic.com/v1"
	anthropicAPIVersion = "2023-06-01"

	// Default output budgets. The agent loop never sets WithMaxTokens, so
	// these are what a lead final answer is capped at. 4096 (the old value)
	// silently truncated long answers mid-thought because stop_reason was
	// dropped; give real headroom. Streaming avoids the HTTP-timeout concern
	// so it gets a larger default.
	// anthDefaultThinkBudget is the reasoning allowance when a call asks for
	// thinking without naming a budget. Matches the framework's own default
	// (DEFAULT_THINKING_BUDGET) so a Claude call and a llama.cpp call asked for
	// the same thing get the same thing.
	anthDefaultThinkBudget = 4096
	// anthThinkAnswerHeadroom is what max_tokens is lifted above the budget by
	// when a caller's ceiling would not leave room to answer.
	anthThinkAnswerHeadroom = 4096

	anthDefaultMaxTokens = 8192
	// The STREAMING default is where a turn actually lives, and 16384 was the
	// documented ceiling for the NON-streaming path — applied here it left a
	// model with adaptive thinking (which shares this one allowance) able to
	// spend the entire budget reasoning and be cut off before it emitted the
	// tool call it had just announced. Anthropic's guidance is ~16k
	// non-streaming, ~64k streaming, precisely because streaming removes the
	// HTTP-timeout concern this constant's own comment cites; the models this
	// client serves accept up to 128k.
	anthDefaultStreamMaxTokens = 64000
)

// anthropicClient implements the LLM interface for the Anthropic Messages API.
//
// The same client serves AWS Bedrock, which fronts the identical Messages API
// under a path prefix with its own auth: see llm_bedrock.go, which sets
// pathPrefix and swaps api.AuthFunc and leaves everything else here alone.
type anthropicClient struct {
	apiKey string
	model  string
	api    *apiclient.APIClient
	// pathPrefix sits in front of /v1/messages. Empty for api.anthropic.com;
	// "/anthropic" for Bedrock.
	pathPrefix string
	// bedrock asks Bedrock's control plane about the model, on the Bedrock
	// mode only; nil on api.anthropic.com.
	bedrock *bedrockControl
	// hoistSystem folds system-role turns out of the message list. Bedrock
	// rejects them on BOTH its endpoints ("use the top-level 'system'
	// parameter"), while the first-party API accepts them mid-conversation on
	// current models and gohort relies on that — so this is opt-in per client
	// rather than a change to the shared builder.
	hoistSystem bool
	// contextSize is the operator-configured working context cap (tokens);
	// 0 falls back to anthropicDefaultContextSize. See ContextSize.
	contextSize int
	// effort is the tier's default and maximum effort; see resolveEffort.
	effort effortTier
}

// anthropicDefaultContextSize is the working window when none is configured
// and the model's own is not known: a Bedrock model its id does not name, and
// the first rounds before a lookup answers. Every current Claude model has
// at least this. Where the Models API says the model's max_input_tokens (1M on
// current models, 200K on Haiku 4.5), that is used instead, held to
// cloudWorkingContextCap: past that, each round costs more (input bills every
// round, and a cache miss bills it whole) and the model reads a long history
// less well. How much of the window a conversation keeps, and when it is
// folded, is the compaction's job, not this number's.
const anthropicDefaultContextSize = 200_000

// ContextSize implements ContextSizer. Before this existed, the Anthropic
// client silently failed the ContextSizer assertion: LeadContextSize() then
// fell back to the WORKER's window (so lead agent loops compacted against the
// local llama.cpp num_ctx — an arbitrary number belonging to a different
// model), and with no sized worker it returned 0, which disables compaction
// entirely and lets a runaway session grow until the API 400s — after
// billing its way there.
// apiError builds the failure this client reports, which is not the same for
// both of the things this type is.
//
// An anthropicClient with the Bedrock path prefix IS the Messages-API Bedrock
// mode - same wire format, different host and signing - so AWS's refusals
// arrive here rather than through the InvokeModel client, and they arrive
// worded for somebody holding the API reference. The hints existed and reached
// only the other mode, which means the deployment that picked this one got the
// raw AWS sentence and no idea which setting it was about.
//
// The provider name follows the same fact: reporting "anthropic" for a call
// that went to Bedrock sends a reader to the wrong settings page.
func (c *anthropicClient) apiError(status int, msg string) *APIError {
	if c.pathPrefix == bedrockPathPrefix {
		return refused(&APIError{StatusCode: status, Message: withBedrockHint(c.model, msg), Provider: "bedrock"}, c.model)
	}
	return refused(&APIError{StatusCode: status, Message: msg, Provider: "anthropic"}, c.model)
}

func (c *anthropicClient) ContextSize() int {
	if c.contextSize > 0 {
		return c.contextSize
	}
	return cloudWindow(c.modelWindow(), anthropicDefaultContextSize)
}

// modelWindow is the model's max_input_tokens from the Models API, 0 until it
// is known or where it cannot be asked (no key). Bedrock has no such call; its
// window comes from the model id (bedrockControl.window).
func (c *anthropicClient) modelWindow() int {
	if c.pathPrefix == bedrockPathPrefix {
		return c.bedrock.window(c.model)
	}
	if c.apiKey == "" || c.model == "" {
		return 0
	}
	scheme := c.api.URLScheme
	if scheme == "" {
		scheme = "https"
	}
	base := scheme + "://" + c.api.Server + c.pathPrefix + "/v1"
	return lookupWindow("anthropic\x00"+base+"\x00"+c.model, func(ctx context.Context) (int, error) {
		var m struct {
			MaxInputTokens int `json:"max_input_tokens"`
		}
		auth := func(req *http.Request) {
			req.Header.Set("x-api-key", c.apiKey)
			req.Header.Set("anthropic-version", anthropicAPIVersion)
		}
		err := getModelList(ctx, "anthropic", base+"/models/"+url.PathEscape(c.model), auth, &m)
		return m.MaxInputTokens, err
	})
}

// newAnthropicLLM creates an LLM client with optional APIClient.
// at points c at endpoint, an Anthropic-compatible API's address in place of
// Anthropic's own: its scheme and host, and any path in front of /v1.
func (c *anthropicClient) at(endpoint string) error {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(endpoint), "/"))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("the Anthropic address %q is not an http(s) address", endpoint)
	}
	c.api.Server, c.api.URLScheme = u.Host, u.Scheme
	c.pathPrefix = strings.TrimSuffix(u.Path, "/v1")
	return nil
}

func newAnthropicLLM(apiKey string, model string, api *apiclient.APIClient) LLM {
	if api == nil {
		api = &apiclient.APIClient{
			VerifySSL:      true,
			ConnectTimeout: llmConnectTimeout(),
			RequestTimeout: llmRequestTimeout(),
		}
	}
	api.Server = "api.anthropic.com"
	api.AuthFunc = func(req *http.Request) {
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("anthropic-version", anthropicAPIVersion)
	}
	return &anthropicClient{
		apiKey: apiKey,
		model:  model,
		api:    api,
	}
}

// Anthropic request/response types

// How long a Claude model keeps a cached prompt.
//
// A request marks up to three points to cache to: the end of the tools, the
// end of the system prompt, and the newest message, each covering everything
// before it. Each point may keep its cache for 5 minutes or an hour. A read
// costs a tenth of an input token at either lifetime; a write costs 1.25x
// input for 5 minutes and 2x for an hour.
//
// The tools and system prompt are the same on every call of an agent, so an
// hour of them is written about once an hour and read many times over. The
// conversation is another matter: every round of tool calls writes its new
// content, and on a busy deployment those writes are most of the cache bill,
// so the hour's 2x on all of them outweighs the rewrites it saves after a
// person's pause unless pauses are most of the writes. Auto therefore keeps
// the conversation 5 minutes, except on a person's turn (ChatConfig.PersonTurn):
// there the next turn often comes after a pause of a few minutes to an hour,
// and one such pause rewrites the whole conversation at 1.25x, many times what
// the hour adds to a turn's writes. Measured on a hosted model: a run's
// ordinary writes came to about 57k tokens, so ~43k extra at 2x, against
// ~290k for one rewrite of its 230k conversation. Always holds every
// conversation an hour, a schedule's included. A
// request may mix the two as long as the hour-long points come first, and
// here they do: tools, then system, then the conversation.

// tunePromptCache is the setting: promptCacheOff, Auto or Always.
const tunePromptCache = "tune_prompt_cache"

const (
	promptCacheOff    = 0 // 5 minutes everywhere
	promptCacheAuto   = 1 // the tools and system prompt an hour, the conversation 5 minutes (an hour on a person's turn)
	promptCacheAlways = 2 // an hour everywhere
)

// The hour-long cache needs no beta. It was introduced under
// extended-cache-ttl-2025-04-11, and Bedrock now refuses a request naming
// that beta ("Unexpected value(s) for the anthropic-beta header"), so a
// request carries the ttl alone.

// cacheControl marks a prompt-cache breakpoint. Anthropic prompt caching is
// opt-in per content block; without it every request is billed as a full
// uncached prefill regardless of how stable the prefix is.
type cacheControl struct {
	Type string `json:"type"`          // always "ephemeral"
	TTL  string `json:"ttl,omitempty"` // "1h" for the extended cache; absent = the 5-minute default
}

var (
	shortCache = &cacheControl{Type: "ephemeral"}
	longCache  = &cacheControl{Type: "ephemeral", TTL: "1h"}
)

// cachePlan is a request's lifetimes: head for the tools and system prompt,
// tail for the conversation.
type cachePlan struct {
	head, tail *cacheControl
}

// promptCacheSetting is the deployment's setting.
func promptCacheSetting() int { return TuneInt(tunePromptCache) }

// cachePlanForCall is the lifetimes for one call: none at all for a call
// that is a one-off, else the deployment's (promptCachePlanFor).
//
// A cache mark makes the call pay to WRITE what it marks (1.25 times input
// for five minutes, twice for an hour) so that a later call starting with the
// same bytes reads it back at a tenth. A call with no tools and a single
// message (a pipeline step, a judge, a check) is the whole of its own
// conversation: nothing after it starts the same way, so the write is never
// read. Measured before this: over four days, one-off routes wrote 3.2M
// tokens to the cache and read back under 1% of it, each call costing up to
// twice what it would unmarked. An agent loop (tools) and a conversation
// (earlier turns) keep their marks; their next call does start the same way.
func cachePlanForCall(ctx context.Context, tools, messages int, person bool) cachePlan {
	if tools == 0 && messages <= 1 {
		return cachePlan{}
	}
	return promptCachePlanFor(ctx, person)
}

// promptCachePlanFor is the lifetimes for a request made under ctx; person
// is a loop's own call on a person's turn (ChatConfig.PersonTurn).
func promptCachePlanFor(ctx context.Context, person bool) cachePlan {
	switch promptCacheSetting() {
	case promptCacheOff:
		return cachePlan{shortCache, shortCache}
	case promptCacheAlways:
		return cachePlan{longCache, longCache}
	}
	if person {
		return cachePlan{longCache, longCache}
	}
	return cachePlan{longCache, shortCache}
}

// anthRequest carries no sampling params: temperature/top_p/top_k are rejected
// with a 400 on current Claude models (Opus 4.7/4.8, Sonnet 5).
type anthRequest struct {
	Model     string            `json:"model"`
	Messages  []anthMessage     `json:"messages"`
	MaxTokens int               `json:"max_tokens"`
	System    []anthSystemBlock `json:"system,omitempty"`
	Stream    bool              `json:"stream,omitempty"`
	Tools     []anthTool        `json:"tools,omitempty"`
	Thinking  *anthThinking     `json:"thinking,omitempty"`
	// OutputConfig carries the effort dial adaptive thinking uses. Absent for
	// the budgeted shape, which has no effort concept.
	OutputConfig *anthOutputConfig `json:"output_config,omitempty"`
}

// anthThinking is the extended-thinking block, shared by the direct Anthropic
// endpoint and both Bedrock modes because all three speak the Messages format.
//
// Until now none of them sent it. Thinking was honoured by llama.cpp, ollama and
// Gemini and silently dropped on every Claude path — so a route stage set to
// "lead (thinking)", a per-route budget and a per-agent budget all applied
// perfectly and produced a request with no thinking in it. The control said one
// thing and the model did another, on the tier where the reasoning was most
// likely to be wanted.
type anthThinking struct {
	Type string `json:"type"` // "enabled" (budgeted) or "adaptive" (effort-led)
	// BudgetTokens is the reasoning allowance for the BUDGETED shape. Omitted
	// for adaptive, where the model decides and effort is the dial.
	BudgetTokens int `json:"budget_tokens,omitempty"`
	// Display asks for the thinking as text. The newer models leave it out
	// unless asked ("summarized" sends a summary of it), and without it
	// nothing reaches ReasoningHandler, so the page's "Thinking" line never
	// starts while the model thinks. Set by anthThinkingFor on the adaptive
	// shape only, and only when a handler will see it (anthShowsThinking).
	Display string `json:"display,omitempty"`
}

// anthOutputConfig carries the effort dial that goes with adaptive thinking.
type anthOutputConfig struct {
	Effort string `json:"effort,omitempty"` // "low" | "medium" | "high"
}

// Two thinking shapes, because Claude has two.
//
// The older models take a budget: thinking {type: enabled, budget_tokens: N}.
// Newer ones reject that outright — "thinking.type.enabled is not supported for
// this model. Use thinking.type.adaptive and output_config.effort" — and decide
// their own depth from an effort level instead.
//
// Which a given model wants is not derivable from its id in any way that will
// keep working: Bedrock ids move constantly and a hardcoded list is a
// maintenance trap that fails closed on every model released after it was
// written. So one shape is tried first and the model is BELIEVED when it says
// otherwise (fieldThinkingShape). The adaptive shape goes first: every current
// model takes it and refuses the budget, so trying the budget first cost each
// of them a refused call and a row under the admin's "Learned from model
// refusals" that came back every time it was forgotten. An older model that
// refuses adaptive is moved to the budget the same way, once.
const (
	anthThinkBudgeted = "enabled"
	anthThinkAdaptive = "adaptive"
)

// fieldThinkingShape is the thinking shape a model takes, a request field
// (request_adapt.go): the adaptive shape until the model refuses it for the
// budget. Each step answers only a refusal of what it sent, so a model stored
// on the budget that later refuses it goes back to adaptive.
const fieldThinkingShape = "thinking.shape"

func init() {
	registerRequestField(requestField{
		key: fieldThinkingShape,
		top: anthThinkAdaptive,
		next: func(current string, err error) (string, bool) {
			switch {
			case current == anthThinkAdaptive && isAdaptiveThinkingRefusedErr(err):
				return anthThinkBudgeted, true
			case current == anthThinkBudgeted && isUnsupportedThinkingTypeErr(err) && !isAdaptiveThinkingRefusedErr(err):
				return anthThinkAdaptive, true
			}
			return "", false
		},
		said: func(model, _, step string, _ error) {
			if step == anthThinkBudgeted {
				Log("[llm] %s takes a thinking token budget rather than adaptive thinking: switching for this model", model)
				return
			}
			Log("[llm] %s takes adaptive thinking rather than a token budget: switching for this model", model)
		},
		label: "Thinking, when asked for",
		sends: func(step string) string {
			if step == anthThinkBudgeted {
				return "a thinking token budget, not adaptive thinking with an effort level"
			}
			return "adaptive thinking with an effort level, not a token budget"
		},
	})
}

// thinkingStyleFor reports which shape this model has told us it takes.
func thinkingStyleFor(model string) string {
	return adaptedStep(model, fieldThinkingShape)
}

// noteAdaptiveThinking records that a model rejected the budgeted shape, so the
// next call uses the one it asked for.
func noteAdaptiveThinking(model string) {
	if strings.TrimSpace(model) == "" {
		return
	}
	setAdaptedStep(model, fieldThinkingShape, anthThinkAdaptive, nil)
}

// Seeing the thinking. The newer models send their thinking as an empty
// block unless asked for display "summarized", so every adaptive call asks
// for it: a call with somebody watching shows it, and every call's stream
// keeps moving while the model thinks. Hidden, a long think was minutes of
// silence on the wire, which the stream's idle watchdog cannot tell from a
// stall (claudeStreamGuard). The summary is all that is shown, the thinking
// billed is the same, and gohort never sends it back. A model that refuses
// the field is believed and sent none from then on.
const (
	anthDisplaySummarized = "summarized"
	anthDisplayOmit       = "omit"
)

// fieldThinkingDisplay is whether a model is asked for its thinking as text,
// a request field (request_adapt.go): summarized until the model refuses it.
const fieldThinkingDisplay = "thinking.display"

func init() {
	registerRequestField(requestField{
		key: fieldThinkingDisplay,
		top: anthDisplaySummarized,
		next: func(current string, err error) (string, bool) {
			if current == anthDisplaySummarized && isThinkingDisplayErr(err) {
				return anthDisplayOmit, true
			}
			return "", false
		},
		said: func(model, _, _ string, _ error) {
			Log("[llm] %s refused a summary of its thinking: its thinking stays hidden from now on", model)
		},
		label: "Thinking shown",
		sends: func(string) string { return "no thinking summary: the model's thinking stays hidden" },
	})
}

// isThinkingDisplayErr reports a refusal of the thinking display field.
func isThinkingDisplayErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "thinking") && strings.Contains(msg, "display")
}

// anthShowsThinking is the display to ask for on an adaptive thinking block:
// a summary, unless the model has refused one. Asked whether or not anybody
// watches, so the stream carries the thinking as it happens (see above).
func anthShowsThinking(cfg ChatConfig) string {
	if adaptedStep(cfg.Model, fieldThinkingDisplay) != anthDisplaySummarized {
		return ""
	}
	return anthDisplaySummarized
}

// Turning thinking off, per model. Claude's models each have their own
// off-switch, and leaving the setting out is not one of them on the newer
// ones: there it runs adaptive thinking at the model's default effort.
//
//   - Most take thinking {type: disabled}.
//   - Sonnet 5.5 refuses it and names {type: between_tools}, its lowest setting.
//   - Opus 5.5 and Fable cannot turn thinking off: the setting is left out and
//     effort set low, with room in max_tokens for what it still thinks.
//
// As with the budgeted and adaptive shapes, which one a model takes is not
// read from its id (Bedrock ids move): disabled is sent first, and a model
// that refuses what it was sent moves one step down a ladder, believed about
// the switch its refusal names (nextThinkingOff):
//
//	disabled -> between_tools (named) or low effort (cannot turn it off)
//	between_tools -> low effort
//	any refusal not read, or of low effort -> nothing: the setting left out,
//	the model's own default, as every call was before this existed
//
// so a thinking-off call never ends in an error because of its off-switch.
// Kept per model for the process; retryLLM rebuilds the call that met the
// refusal (thinkingOffRetry), each time with the next step.
const (
	anthOffDisabled     = "disabled"
	anthOffBetweenTools = "between_tools"
	anthOffEffortLow    = "effort_low"
	anthOffNothing      = "nothing"
)

// anthThinkOffFloor is the least max_tokens a thinking-off call is sent with
// on a model that still thinks: enough that a short check's answer is not
// spent on thinking first. An allowance not used is not billed.
//
// between_tools gets it too. Bedrock's refusal says the model "does not think
// before responding" there, but Sonnet 5.5 on it went from answering a
// 600-token check in under a second to 5.5 seconds and an empty or cut-off
// reply, the day it was moved from disabled to between_tools.
const anthThinkOffFloor = 4096

// fieldThinkingOff is how a model turns thinking off, a request field
// (request_adapt.go) whose ladder is nextThinkingOff.
const fieldThinkingOff = "thinking.off"

func init() {
	registerRequestField(requestField{
		key:  fieldThinkingOff,
		top:  anthOffDisabled,
		next: nextThinkingOff,
		said: func(model, from, to string, _ error) {
			how := map[string]string{
				anthOffBetweenTools: "a thinking setting of between_tools",
				anthOffEffortLow:    "no thinking setting and low effort, since it cannot turn thinking off",
				anthOffNothing:      "no thinking setting at all, its own default, since it took none of the off-switches",
			}[to]
			Log("[llm] %s refused thinking off as %s: sending %s from now on", model, from, how)
		},
		label: "Thinking off",
		sends: func(step string) string {
			return map[string]string{
				anthOffBetweenTools: `thinking "between_tools", its lowest setting`,
				anthOffEffortLow:    "no thinking setting and low effort: it cannot turn thinking off",
				anthOffNothing:      "no thinking setting at all, its own default",
			}[step]
		},
	})
}

// thinkingOffFor is the off-switch this model is on, disabled until it says
// otherwise.
func thinkingOffFor(model string) string {
	return adaptedStep(model, fieldThinkingOff)
}

// anthThinkingOff is the thinking off-switch for model, as anthThinkingFor
// returns it.
func anthThinkingOff(model string, maxTokens int) (*anthThinking, *anthOutputConfig, int) {
	switch thinkingOffFor(model) {
	case anthOffBetweenTools:
		return &anthThinking{Type: anthOffBetweenTools}, nil, max(maxTokens, anthThinkOffFloor)
	case anthOffEffortLow:
		return nil, &anthOutputConfig{Effort: effortLow}, max(maxTokens, anthThinkOffFloor)
	case anthOffNothing:
		return nil, nil, maxTokens
	}
	return &anthThinking{Type: anthOffDisabled}, nil, maxTokens
}

// nextThinkingOff is the step a model on off-switch current moves to on
// refusal err, or ok false when err is not a refusal of that switch.
//
// A refusal is read by what it NAMES, not by one wording: the API says
// `"thinking.type.disabled" is not supported for this model. Use
// "thinking.type.between_tools"...`, Bedrock says `To turn thinking off on
// this model, send "thinking": {"type": "between_tools"} instead of {"type":
// "disabled"}`. Each step answers only a 400 that names what it sent, so a
// refused thinking-ON request (which names "enabled") teaches nothing here.
func nextThinkingOff(current string, err error) (next string, ok bool) {
	var api *APIError
	if !errors.As(err, &api) || api.StatusCode != http.StatusBadRequest {
		return "", false
	}
	msg := strings.ToLower(api.Message)
	switch current {
	case anthOffDisabled:
		if !strings.Contains(msg, "thinking") || !strings.Contains(msg, "disabled") {
			return "", false
		}
		switch {
		case strings.Contains(msg, "between_tools") && !betweenToolsRefusedRE.MatchString(msg):
			return anthOffBetweenTools, true
		case strings.Contains(msg, "adaptive") || strings.Contains(msg, "effort") ||
			strings.Contains(msg, "cannot be disabled") || strings.Contains(msg, "can't be disabled"):
			return anthOffEffortLow, true
		}
		return anthOffNothing, true
	case anthOffBetweenTools:
		if strings.Contains(msg, "between_tools") {
			return anthOffEffortLow, true
		}
	case anthOffEffortLow:
		if strings.Contains(msg, "output_config") || strings.Contains(msg, "effort") {
			return anthOffNothing, true
		}
	}
	return "", false
}

// betweenToolsRefusedRE is a refusal of between_tools itself ("...between_tools"
// is not supported), quoted or escaped any way.
var betweenToolsRefusedRE = regexp.MustCompile(`between_tools[\\"'\s]*is not supported`)

// refusedThinkingOff reports whether err is a thinking-off refusal the client
// moved the model down the ladder on (adaptedRetry).
func refusedThinkingOff(err error) bool {
	field, ok := adaptedField(err)
	return ok && field == fieldThinkingOff
}

// budgetAsEffort maps a token budget onto the effort dial adaptive thinking
// uses.
//
// The two are not convertible, and pretending otherwise would be worse than
// this: a budget says "spend up to N", an effort says "try this hard". What
// carries across is the operator's INTENT, so the thresholds sit either side of
// the framework default (4096) — below it they wanted less than standard, well
// above it they wanted noticeably more.
func budgetAsEffort(budget int) string {
	switch {
	case budget <= 0:
		return ""
	case budget < anthDefaultThinkBudget:
		return "low"
	case budget >= anthDefaultThinkBudget*3:
		return "high"
	}
	return "medium"
}

// anthEffortBudgets is what an effort level buys on a model that takes the
// budgeted shape. 1024 is the API's minimum budget; medium is the framework
// default (anthDefaultThinkBudget), so "medium" and "thinking on" agree; high
// sits at the threshold budgetAsEffort already reads as high, so the two
// translations round-trip.
var anthEffortBudgets = map[string]int{
	effortLow:    1024,
	effortMedium: anthDefaultThinkBudget,
	effortHigh:   anthDefaultThinkBudget * 3,
	effortXHigh:  anthDefaultThinkBudget * 6,
	effortMax:    anthDefaultThinkBudget * 8,
}

// fieldEffortLevels is the effort levels a model takes on adaptive thinking:
// any gohort names ("any") until it refuses one, then what its refusal names,
// or what it was taken to accept without the one refused (learnedEffortTakes).
// Claude models differ (one stops at high, one has max but no xhigh), and
// which is which is learned, not listed.
const fieldEffortLevels = "effort_levels"

func init() {
	registerRequestField(requestField{
		key: fieldEffortLevels,
		top: "any",
		next: func(current string, err error) (string, bool) {
			var api *APIError
			if !errors.As(err, &api) || api.StatusCode != http.StatusBadRequest || !strings.Contains(strings.ToLower(api.Message), "effort") {
				return "", false
			}
			return learnedEffortTakes(current, api.Message)
		},
		said: func(model, _, to string, _ error) {
			Log("[llm] %s takes the effort levels %s: sending the nearest of those from now on", model, strings.Join(effortTakesOf(to), ", "))
		},
		label: "Effort levels",
		sends: func(step string) string { return "the nearest of: " + strings.Join(effortTakesOf(step), ", ") },
	})
}

// anthEffortWord is the effort word to send model for level: the nearest it
// takes, no higher than ceiling. "" leaves effort to the model's default.
func anthEffortWord(model, level, ceiling string) string {
	w, _ := effort.Word(effortTakesOf(adaptedStep(model, fieldEffortLevels)), level, ceiling)
	return w
}

// noteClaudeRefusal reads a refused Claude request, on every path that sends
// one: as an effort level the model does not take when the call sent one
// (noteIfEffortRefused), else as the thinking shapes noteIfAdaptiveThinking
// learns. The call's thinking block is rebuilt from cfg (anthThinkingFor
// reads only it and what was learned), as the paths that build the body
// elsewhere do not keep it.
func noteClaudeRefusal(model string, cfg ChatConfig, err error) error {
	thinking, out, _ := anthThinkingFor(cfg, cfg.MaxTokens)
	if e, moved := noteIfEffortRefused(model, thinking, out, err); moved {
		return e
	}
	return noteIfAdaptiveThinking(model, err)
}

// noteIfEffortRefused moves a model that refused the effort level it was sent
// (thinking on, adaptive, an effort named) to the levels it takes, and marks
// the error for a retry. Ahead of the thinking-shape fields: their off-switch
// step reads any refusal naming effort as its own.
func noteIfEffortRefused(model string, thinking *anthThinking, out *anthOutputConfig, err error) (error, bool) {
	if thinking == nil || thinking.Type != anthThinkAdaptive || out == nil || out.Effort == "" {
		return err, false
	}
	if adaptFrom(model, fieldEffortLevels, err) {
		return adaptedRetry{field: fieldEffortLevels, error: err}, true
	}
	return err, false
}

// isUnsupportedThinkingTypeErr reports whether a provider refused the budgeted
// shape and asked for the adaptive one.
//
// Matched on the message because that is what the API gives: the status is a
// plain 400 shared with every other malformed request, and reacting to all of
// those by changing the thinking shape would turn one clear error into two
// confusing ones.
func isUnsupportedThinkingTypeErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "thinking.type") &&
		(strings.Contains(msg, "adaptive") || strings.Contains(msg, "not supported"))
}

// isAdaptiveThinkingRefusedErr reports whether a model refused the adaptive
// shape: adaptive named as what it does not take, or output_config refused as
// a field it does not know (a model older than adaptive thinking).
//
// Strict, because adaptive is named in other refusals too. The newer models'
// refusal of the budget and of thinking "disabled" both SUGGEST it ("use
// thinking.type.adaptive"), and "output_config.effort is not supported" is a
// model that knows the field refusing low effort as an off-switch. None of
// those is this, and reading one as this would move a current model to a
// budget it refuses.
func isAdaptiveThinkingRefusedErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, w := range []string{`"thinking.type.adaptive" is not supported`, "thinking.type.adaptive is not supported",
		"input tag 'adaptive'", `input tag "adaptive"`, "adaptive thinking is not supported"} {
		if strings.Contains(msg, w) {
			return true
		}
	}
	if strings.Contains(msg, "output_config") {
		for _, w := range []string{"extra inputs", "not permitted", "unrecognized", "unknown field"} {
			if strings.Contains(msg, w) {
				return true
			}
		}
	}
	return false
}

// anthThinkingFor builds the thinking block for a call, and returns the
// max_tokens that must accompany it.
//
// max_tokens has to EXCEED the budget: the two share one output allowance, and a
// request whose ceiling is at or below its thinking budget is rejected outright.
// Raising it here rather than asking every caller to remember is the difference
// between a feature that works and one that 400s the first time somebody sets a
// budget near the default ceiling.
//
// Returns nil when thinking is off or unasked-for, which keeps every existing
// call byte-identical — this changes nothing until a route or an agent asks for
// thinking, so no bill moves by surprise. The one exception is a model that
// thinks unasked anyway: it is sent its own default, adaptive, with the
// display that lets the thinking be seen and keeps its stream moving.
//
// Thinking asked OFF is sent as the model's own off-switch (anthThinkingOff),
// not left out: on the newer models leaving it out runs adaptive thinking,
// which spent a short check's whole allowance and returned no text at all.
// Thinking not asked about is still left out, so those calls are unchanged.
func anthThinkingFor(cfg ChatConfig, maxTokens int) (*anthThinking, *anthOutputConfig, int) {
	if (cfg.Think != nil && !*cfg.Think) || cfg.Effort == effortOff {
		return anthThinkingOff(cfg.Model, maxTokens)
	}
	if cfg.Think == nil {
		// A model seen thinking when the setting was left out
		// (noteThinksUnasked) is sent its default, {type: adaptive}: the same
		// call, sent only to carry the display, so the thinking streams (and a
		// page watching sees it). Only such a model: adaptive is every model's
		// first shape now, and a model never seen thinking unasked is sent
		// nothing, so no call that left thinking alone changes.
		if display := anthShowsThinking(cfg); display != "" && thinksUnasked(cfg.Model) && thinkingStyleFor(cfg.Model) == anthThinkAdaptive {
			return &anthThinking{Type: anthThinkAdaptive, Display: display}, nil, maxTokens
		}
		return nil, nil, maxTokens
	}
	budget := anthDefaultThinkBudget
	effort := ""
	if cfg.ThinkBudget != nil && *cfg.ThinkBudget > 0 {
		budget = *cfg.ThinkBudget
	} else if b, ok := anthEffortBudgets[cfg.Effort]; ok {
		budget, effort = b, cfg.Effort
	}
	if thinkingStyleFor(cfg.Model) == anthThinkAdaptive {
		// The model decides its own depth here, so max_tokens needs no headroom
		// carved out of it — there is no budget competing for the allowance.
		// A named effort goes across as itself; only a bare budget has to be
		// translated, and budgetAsEffort is that translation.
		if effort == "" {
			effort = budgetAsEffort(budget)
		}
		var out *anthOutputConfig
		if w := anthEffortWord(cfg.Model, effort, cfg.effortCeiling); w != "" {
			out = &anthOutputConfig{Effort: w}
		}
		return &anthThinking{Type: anthThinkAdaptive, Display: anthShowsThinking(cfg)}, out, maxTokens
	}
	if maxTokens <= budget {
		// Headroom for an actual answer on top of the reasoning. Without it a
		// turn could spend its entire allowance thinking and return nothing,
		// which reads as the model having failed.
		maxTokens = budget + anthThinkAnswerHeadroom
	}
	return &anthThinking{Type: anthThinkBudgeted, BudgetTokens: budget}, nil, maxTokens
}

// anthSystemBlock is the block form of the system prompt so a cache_control
// breakpoint can be attached (the plain-string form cannot be cached).
type anthSystemBlock struct {
	Type         string        `json:"type"`
	Text         string        `json:"text"`
	CacheControl *cacheControl `json:"cache_control,omitempty"`
}

type anthTool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"input_schema"`
	CacheControl *cacheControl   `json:"cache_control,omitempty"`
}

type anthMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthContentBlock struct {
	Type         string           `json:"type"`
	Text         string           `json:"text,omitempty"`
	Thinking     string           `json:"thinking,omitempty"`     // a thinking block's text, and a thinking_delta's
	PartialJSON  string           `json:"partial_json,omitempty"` // streamed tool args; NOT Text — see anthStreamState.feed
	ID           string           `json:"id,omitempty"`
	Name         string           `json:"name,omitempty"`
	Input        json.RawMessage  `json:"input,omitempty"`
	ToolUseID    string           `json:"tool_use_id,omitempty"`
	Content      string           `json:"content,omitempty"`
	IsError      bool             `json:"is_error,omitempty"`
	CacheControl *cacheControl    `json:"cache_control,omitempty"`
	StopReason   string           `json:"stop_reason,omitempty"`  // carried on the message_delta stream event
	StopDetails  *anthStopDetails `json:"stop_details,omitempty"` // beside it: why a refusal stopped
	Source       *anthImageSource `json:"source,omitempty"`       // an image block's picture
}

// anthImageSource is an image block's picture, inline as base64.
type anthImageSource struct {
	Type      string `json:"type"` // "base64"
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

// anthImageMaxBytes is the most an image may weigh as sent. Anthropic takes
// 5 MB; Bedrock, which this format also goes to, 3.75 MB. A larger one is
// scaled down first rather than refused.
const anthImageMaxBytes = 3_750_000

// anthImageBlocks are a message's pictures as image blocks: each in a format
// the API takes (PNG, JPEG, GIF, WebP), converted when it is another, and
// scaled down when too large to send. One that still cannot be sent is left
// out. Without these the pictures were dropped: a model on Anthropic, or on
// Bedrock's Messages or InvokeModel API, was never shown what view_image or
// an upload handed it, and a message that was only a picture was skipped.
func anthImageBlocks(images [][]byte) []anthContentBlock {
	var out []anthContentBlock
	for _, img := range images {
		if converseImageFormat(img) == "" || len(img) > anthImageMaxBytes {
			img = resizeImage(img)
		}
		f := converseImageFormat(img)
		if f == "" || len(img) > anthImageMaxBytes {
			continue
		}
		out = append(out, anthContentBlock{Type: "image", Source: &anthImageSource{
			Type: "base64", MediaType: "image/" + f, Data: base64.StdEncoding.EncodeToString(img),
		}})
	}
	return out
}

type anthResponse struct {
	Content []anthContentBlock `json:"content"`
	Model   string             `json:"model"`
	Usage   struct {
		InputTokens              int               `json:"input_tokens"`
		OutputTokens             int               `json:"output_tokens"`
		CacheCreationInputTokens int               `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int               `json:"cache_read_input_tokens"`
		CacheCreation            anthCacheCreation `json:"cache_creation"`
	} `json:"usage"`
	StopReason  string           `json:"stop_reason"`
	StopDetails *anthStopDetails `json:"stop_details,omitempty"`
}

// anthStopDetails is what the API says beside a refusal: which kind of
// policy declined it ("cyber", "reasoning_extraction", ...), and sometimes a
// sentence. Either may be missing or null. Without it a refusal read only
// "stopped: refusal", and a check that the model declined every time could
// not be told a prompt to change from a topic it will not take.
type anthStopDetails struct {
	Category    string `json:"category"`
	Explanation string `json:"explanation"`
}

// anthStopDetail is d said beside the stop reason, or "" when d says nothing.
func anthStopDetail(d *anthStopDetails) string {
	if d == nil {
		return ""
	}
	var parts []string
	if c := strings.TrimSpace(d.Category); c != "" {
		parts = append(parts, "category "+c)
	}
	if e := strings.TrimSpace(d.Explanation); e != "" {
		parts = append(parts, "the model said: "+truncateRunes(e, 200))
	}
	return strings.Join(parts, ", ")
}

// anthStopCategory is d's category alone, or "".
func anthStopCategory(d *anthStopDetails) string {
	if d == nil {
		return ""
	}
	return strings.TrimSpace(d.Category)
}

// anthCacheCreation splits a response's cache writes by lifetime.
type anthCacheCreation struct {
	Ephemeral5m int `json:"ephemeral_5m_input_tokens"`
	Ephemeral1h int `json:"ephemeral_1h_input_tokens"`
}

type anthStreamEvent struct {
	Type         string            `json:"type"`
	Index        int               `json:"index,omitempty"`
	ContentBlock *anthContentBlock `json:"content_block,omitempty"`
	Delta        *anthContentBlock `json:"delta,omitempty"`
	Message      *anthResponse     `json:"message,omitempty"`
	Usage        *struct {
		OutputTokens             int               `json:"output_tokens"`
		CacheCreationInputTokens int               `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int               `json:"cache_read_input_tokens"`
		CacheCreation            anthCacheCreation `json:"cache_creation"`
	} `json:"usage,omitempty"`
}

type anthError struct {
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

// snoopRequest logs the outbound HTTP request details via Trace.
func (c *anthropicClient) snoopRequest(body []byte, stream bool) {
	if !TraceEnabled() {
		return // body reformatting below is pure waste when nothing reads it
	}
	Trace("[anthropic]: %s", c.api.Server)
	if stream {
		Trace("--> METHOD: \"POST\" PATH: \"/messages\" (streaming)")
	} else {
		Trace("--> METHOD: \"POST\" PATH: \"/messages\"")
	}
	Trace("--> HEADER: x-api-key: [HIDDEN]")
	Trace("--> HEADER: anthropic-version: %s", anthropicAPIVersion)
	Trace("--> HEADER: Content-Type: application/json")

	// Pretty-print the request body with API key redacted.
	var pretty map[string]interface{}
	if json.Unmarshal(body, &pretty) == nil {
		formatted, _ := json.MarshalIndent(pretty, "", "  ")
		Trace("--> REQUEST BODY:\n%s", string(formatted))
	}
}

// snoopResponse logs the HTTP response details via Trace.
func snoopAnthResponse(statusCode int, body []byte) {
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

func (c *anthropicClient) doRequest(ctx context.Context, body []byte, stream bool) (*http.Response, error) {
	c.snoopRequest(body, stream)
	path := c.pathPrefix + "/v1/messages"
	Debug("[anthropic]: Sending request to %s%s (stream=%v)", c.api.Server, path, stream)

	req, err := c.api.NewRequestWithContext(ctx, "POST", path)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}

	resp, err := c.api.SendRawRequest("", req)
	if err != nil {
		Debug("[anthropic]: Request failed: %v", err)
	} else {
		Debug("[anthropic]: Response status: %d", resp.StatusCode)
	}
	return resp, err
}

// anthToolID is a call's ID as Anthropic accepts it: letters, digits, "_" and
// "-" only. A call another model made keeps that model's ID, and Gemini's
// ("gem:<name>:<uuid>") was refused outright, so a lead round after a Gemini
// round failed. The same mapping runs on the call and on its result, so the
// two still match.
func anthToolID(id string) string {
	ok := true
	for _, r := range id {
		if !(r == '_' || r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			ok = false
			break
		}
	}
	if ok && id != "" {
		return id
	}
	b := []byte(id)
	for i, c := range b {
		if !(c == '_' || c == '-' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			b[i] = '_'
		}
	}
	if len(b) == 0 {
		return "call"
	}
	return string(b)
}

// buildAnthMessages converts generic Messages into Anthropic-formatted messages.
func buildAnthMessages(messages []Message) ([]anthMessage, error) {
	var msgs []anthMessage
	for _, m := range messages {
		switch {
		case m.Role == "assistant" && len(m.ToolCalls) > 0:
			// Assistant message with tool calls: build content blocks.
			var blocks []anthContentBlock
			if m.Content != "" {
				blocks = append(blocks, anthContentBlock{Type: "text", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				inputJSON, err := json.Marshal(tc.Args)
				if err != nil {
					return nil, err
				}
				blocks = append(blocks, anthContentBlock{
					Type:  "tool_use",
					ID:    anthToolID(tc.ID),
					Name:  tc.Name,
					Input: json.RawMessage(inputJSON),
				})
			}
			raw, err := json.Marshal(blocks)
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, anthMessage{Role: "assistant", Content: raw})

		case len(m.ToolResults) > 0:
			// Tool result message.
			var blocks []anthContentBlock
			for _, tr := range m.ToolResults {
				blocks = append(blocks, anthContentBlock{
					Type:      "tool_result",
					ToolUseID: anthToolID(tr.ID),
					Content:   tr.Content,
					IsError:   tr.IsError,
				})
			}
			raw, err := json.Marshal(blocks)
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, anthMessage{Role: "user", Content: raw})

		default:
			// A user turn's pictures go as image blocks, ahead of its text,
			// the order Anthropic recommends.
			if m.Role == "user" && len(m.Images) > 0 {
				blocks := anthImageBlocks(m.Images)
				if strings.TrimSpace(m.Content) != "" {
					blocks = append(blocks, anthContentBlock{Type: "text", Text: m.Content})
				}
				if len(blocks) > 0 {
					raw, err := json.Marshal(blocks)
					if err != nil {
						return nil, err
					}
					msgs = append(msgs, anthMessage{Role: m.Role, Content: raw})
					continue
				}
			}
			// Simple text message. An empty one has nothing to send, and the
			// API refuses empty content anywhere but a final assistant turn;
			// the same stored turn with no text broke Gemini (llm_gemini.go).
			if strings.TrimSpace(m.Content) == "" {
				continue
			}
			raw, err := json.Marshal(m.Content)
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, anthMessage{Role: m.Role, Content: raw})
		}
	}
	return msgs, nil
}

// leadingSystemTurns takes the system-role turns at the head of msgs out, as
// text for the top-level system prompt. The API takes a system message later
// in the conversation but refuses one in first place:
//
//	messages.0: use the top-level 'system' parameter for the initial system prompt
//
// which failed every lead call that opened with one, each of them run on the
// worker instead. Taken after the messages are built, so a turn the builder
// skips (an empty one) cannot leave a system turn first.
func leadingSystemTurns(msgs []anthMessage) (string, []anthMessage) {
	var lead []string
	i := 0
	for ; i < len(msgs) && msgs[i].Role == "system"; i++ {
		var text string
		if json.Unmarshal(msgs[i].Content, &text) == nil && strings.TrimSpace(text) != "" {
			lead = append(lead, strings.TrimSpace(text))
		}
	}
	return strings.Join(lead, "\n\n"), msgs[i:]
}

// buildAnthTools converts generic Tool definitions to Anthropic format and
// caches the tools block. Tools render first in the prefix, so a breakpoint on
// the last tool caches the entire (large, stable) tool schema block for reuse.
func buildAnthTools(tools []Tool, cc *cacheControl) []anthTool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]anthTool, 0, len(tools))
	for _, t := range tools {
		out = append(out, anthTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: buildToolParamsSchema(t),
		})
	}
	out[len(out)-1].CacheControl = cc
	return out
}

// buildSystemBlocks renders the system prompt as a single cached text block.
// System renders after tools, so this breakpoint caches tools+system together.
func buildSystemBlocks(system string, cc *cacheControl) []anthSystemBlock {
	if system == "" {
		return nil
	}
	return []anthSystemBlock{{Type: "text", Text: system, CacheControl: cc}}
}

// addCacheBreakpoint stamps an ephemeral breakpoint on the last content block
// of the newest message so the whole prior-conversation prefix is written once
// and read on subsequent turns. Best-effort: on any decode issue it leaves the
// message untouched. A plain-string message is promoted to a single text block
// so the marker has somewhere to live.
func addCacheBreakpoint(msgs []anthMessage, cc *cacheControl) {
	if len(msgs) == 0 {
		return
	}
	last := &msgs[len(msgs)-1]
	var blocks []anthContentBlock
	if err := json.Unmarshal(last.Content, &blocks); err == nil && len(blocks) > 0 {
		blocks[len(blocks)-1].CacheControl = cc
		if raw, err := json.Marshal(blocks); err == nil {
			last.Content = raw
		}
		return
	}
	var text string
	if err := json.Unmarshal(last.Content, &text); err == nil {
		wrapped := []anthContentBlock{{Type: "text", Text: text, CacheControl: cc}}
		if raw, err := json.Marshal(wrapped); err == nil {
			last.Content = raw
		}
	}
}

// markConversationCache sets the conversation's cache points: the newest
// message, as addCacheBreakpoint always has, and the last message of the
// request before this one (previousRequestEnd).
//
// A request's cache is found by looking back from each point at most 20
// content blocks for an entry an earlier request wrote. With the newest
// message as the only point, a round that added 20 blocks or more (a reply
// with many tool calls and their results; outside the Claude API a run of
// tool blocks counts block by block) put the previous request's entry out of
// reach, and the whole conversation was written again at write prices. The
// second point sits where the previous request wrote, so its lookup starts
// on that entry: a read, and no extra write. Four points are allowed; the
// tools and the system prompt hold the other two.
//
// It returns how many content blocks follow the earlier point (all of them
// when there is none), for the cache log line (logClaudeCache).
func markConversationCache(msgs []anthMessage, cc *cacheControl) (since int) {
	addCacheBreakpoint(msgs, cc)
	prev := previousRequestEnd(msgs)
	if cc != nil && prev >= 0 {
		addCacheBreakpoint(msgs[prev:prev+1], cc)
	}
	for _, m := range msgs[prev+1:] {
		since += anthBlockCount(m)
	}
	return since
}

// previousRequestEnd is the index of the message the request before this one
// ended with: the user message before the newest reply. In a tool loop that is
// the last round's tool results; on a new turn, the previous turn's last call.
// -1 when the conversation has no earlier reply.
func previousRequestEnd(msgs []anthMessage) int {
	return previousRequestEndOf(len(msgs), func(i int) string { return msgs[i].Role })
}

// previousRequestEndOf is previousRequestEnd over any message shape, given
// the count and each message's role (Converse's messages are their own type).
func previousRequestEndOf(n int, role func(int) string) int {
	reply := -1
	for i := n - 2; i >= 0; i-- {
		if role(i) == "assistant" {
			reply = i
			break
		}
	}
	for i := reply - 1; i >= 0; i-- {
		if role(i) == "user" {
			return i
		}
	}
	return -1
}

// anthBlockCount is how many content blocks a message holds: a plain string
// is one.
func anthBlockCount(m anthMessage) int {
	var blocks []json.RawMessage
	if err := json.Unmarshal(m.Content, &blocks); err == nil {
		return len(blocks)
	}
	return 1
}

// logClaudeCache says what one Claude call did with the prompt cache, by what
// the call was for: read, written for 5 minutes or an hour, and how many
// content blocks the request added past its earlier cache point (since, -1
// when the path does not count them). A route that writes and rarely reads is
// what the cache bill is made of, and the totals alone could not say which.
func logClaudeCache(tag string, cfg ChatConfig, since int, r *Response) {
	if r == nil {
		return
	}
	blocks := ""
	if since >= 0 {
		blocks = fmt.Sprintf(" since_mark=%d", since)
	}
	Debug("[%s] cache (route=%s, read=%d write=%d write_1h=%d%s)",
		tag, routeForLog(cfg), r.CacheReadTokens, r.CacheWriteTokens, r.CacheWrite1hTokens, blocks)
}

// parseAnthResponse extracts text content and tool calls from an Anthropic response.
//
// Claude bills thinking as output and reports no breakdown, so its thinking
// tokens are estimated from the thinking text by the same char ratio the
// OpenAI path falls back on. Counted only where the text arrives: it runs low
// on models that return a summary of their thinking, and is zero where the
// thinking is omitted. The stream path (anthStreamState.response) does the same.
//
// The text itself stays OFF Response.Reasoning. The agent loop acts on that
// field (an empty reply promotes it to the answer, tool markup in it runs), and
// a Claude call truncated mid-thinking would hand back its raw thinking as the
// reply. It is counted here and streamed live through ReasoningHandler, no more.
func parseAnthResponse(result anthResponse) *Response {
	var text, thinking strings.Builder
	var toolCalls []ToolCall
	for _, block := range result.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "thinking":
			thinking.WriteString(block.Thinking)
		case "tool_use":
			args, err := decodeToolInput(block.Input)
			if err != nil {
				// Loud, because the tool is about to be called with nothing and
				// will answer with its usage spec — which reads like success.
				Warn("[anthropic]: tool %q: %v", block.Name, err)
			}
			// The raw input, whenever the decode produced nothing. An empty
			// argument map is indistinguishable downstream from a model that
			// meant to send none, and it is the shape that turns a grouped
			// tool into a usage-spec loop — so record what actually arrived.
			if len(args) == 0 {
				Debug("[anthropic]: tool %q called with NO arguments; raw input was: %s",
					block.Name, truncateRunes(string(block.Input), 300))
			}
			toolCalls = append(toolCalls, ToolCall{
				ID:   block.ID,
				Name: block.Name,
				Args: args,
			})
		}
	}
	return &Response{
		Content:            text.String(),
		ToolCalls:          toolCalls,
		Model:              result.Model,
		InputTokens:        result.Usage.InputTokens,
		CacheReadTokens:    result.Usage.CacheReadInputTokens,
		CacheWriteTokens:   result.Usage.CacheCreationInputTokens,
		CacheWrite1hTokens: result.Usage.CacheCreation.Ephemeral1h,
		OutputTokens:       result.Usage.OutputTokens,
		ReasoningTokens:    estimateReasoningTokens(result.Usage.OutputTokens, thinking.String(), text.String(), toolCalls),
		StopReason:         result.StopReason,
		StopDetail:         anthStopDetail(result.StopDetails),
		StopCategory:       anthStopCategory(result.StopDetails),
	}
}

// warnStopReason surfaces terminal stop reasons that would otherwise be
// invisible. A refusal or a max_tokens truncation arrives as an assistant
// message with no tool calls, so the agent loop finalizes it as a normal
// answer; log it so the truncation/refusal isn't silent.
func warnStopReason(stopReason, detail string) {
	switch stopReason {
	case "max_tokens":
		Warn("[anthropic]: response truncated (stop_reason=max_tokens), raise max_tokens or the answer is cut off mid-thought")
	case "refusal":
		if detail != "" {
			detail = ", " + detail
		}
		Warn("[anthropic]: model declined the request (stop_reason=refusal%s)", detail)
	}
}

// Chat sends a non-streaming request.
func (c *anthropicClient) Chat(ctx context.Context, messages []Message, opts ...ChatOption) (*Response, error) {
	cfg := applyOpts(c.model, anthDefaultMaxTokens, opts)
	c.effort.resolve(&cfg)

	systemPrompt := cfg.SystemPrompt
	if cfg.JSONMode {
		jsonInstr := "You must respond with valid JSON only. No markdown, no explanation, just JSON."
		if systemPrompt != "" {
			systemPrompt = systemPrompt + "\n\n" + jsonInstr
		} else {
			systemPrompt = jsonInstr
		}
	}

	if c.hoistSystem {
		var lead string
		if lead, messages = hoistSystemMessages(messages); lead != "" {
			systemPrompt = strings.TrimSpace(systemPrompt + "\n\n" + lead)
		}
	}
	msgs, err := buildAnthMessages(messages)
	if err != nil {
		return nil, err
	}
	if lead, rest := leadingSystemTurns(msgs); lead != "" {
		systemPrompt, msgs = strings.TrimSpace(systemPrompt+"\n\n"+lead), rest
	}
	plan := cachePlanForCall(ctx, len(cfg.Tools), len(msgs), cfg.PersonTurn)
	since := markConversationCache(msgs, plan.tail)

	thinking, outCfg, maxTokens := anthThinkingFor(cfg, cfg.MaxTokens)
	payload := anthRequest{
		Model:        cfg.Model,
		Messages:     msgs,
		MaxTokens:    clampMaxTokens(cfg.Model, maxTokens),
		Thinking:     thinking,
		OutputConfig: outCfg,
		System:       buildSystemBlocks(systemPrompt, plan.head),
		Tools:        buildAnthTools(cfg.Tools, plan.head),
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	body = overrideBody(ctx, body)

	resp, err := c.doRequest(ctx, body, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	snoopAnthResponse(resp.StatusCode, respBody)

	if resp.StatusCode != http.StatusOK {
		msg := string(respBody)
		var apiErr anthError
		if json.Unmarshal(respBody, &apiErr) == nil && apiErr.Error.Message != "" {
			msg = apiErr.Error.Message
		}
		return nil, noteClaudeRefusal(c.model, cfg, c.apiError(resp.StatusCode, msg))
	}

	var result anthResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	r := parseAnthResponse(result)
	warnStopReason(r.StopReason, r.StopDetail)
	Debug("[anthropic]: Response: model=%s input_tokens=%d output_tokens=%d cache_read=%d cache_write=%d tool_calls=%d stop=%s", r.Model, r.InputTokens, r.OutputTokens, result.Usage.CacheReadInputTokens, result.Usage.CacheCreationInputTokens, len(r.ToolCalls), r.StopReason)
	logClaudeCache("anthropic", cfg, since, r)
	return r, nil
}

// decodeToolInput turns a tool_use block's input into arguments.
//
// It exists because the failure it replaces was silent and expensive. The old
// code was `if json.Unmarshal(...) == nil { args = ... }` — an unparseable
// input left an EMPTY map and said nothing, so the model's carefully
// constructed call arrived at the tool with no arguments at all. For a grouped
// tool that means no "action", which answers with its usage spec; the model
// reads a long successful-looking result, learns nothing, and calls again.
// Observed as an entire turn of archetype({}) / collections({}) / agents({})
// returning help text on repeat.
//
// Two shapes are accepted. The object form is what the API documents. The
// string form — input carrying JSON as a string — turns up in provider
// variations, and unwrapping it costs one type switch versus losing every
// argument. Anything else is an ERROR the caller must surface rather than
// silently degrade into a bare call.
func decodeToolInput(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil {
		return parseToolArgs(obj), nil
	}
	// String-encoded JSON: unwrap once and retry.
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		if strings.TrimSpace(asString) == "" {
			return map[string]any{}, nil
		}
		if err := json.Unmarshal([]byte(asString), &obj); err == nil {
			return parseToolArgs(obj), nil
		}
	}
	return map[string]any{}, fmt.Errorf("tool arguments could not be decoded: %s", truncateRunes(string(raw), 200))
}

// anthStreamState accumulates a streamed Anthropic response event by event.
//
// Extracted from ChatStream so a second transport can reuse it: Bedrock's
// InvokeModel streaming endpoint delivers the SAME event JSON, just wrapped in
// AWS's binary event-stream framing instead of SSE (see
// llm_bedrock_eventstream.go). Duplicating this switch was the alternative,
// and the two copies would have drifted the first time a block type changed.
type anthStreamState struct {
	handler StreamHandler
	// reasoning receives thinking_delta text as it arrives (ChatConfig's
	// ReasoningHandler), so a caller can show that the model is thinking.
	reasoning StreamHandler

	// unasked is the model id sent, on a call that left thinking unasked
	// (Think nil); thought is set when the reply held a thinking block
	// anyway. Together they say the model thinks on its own, the adaptive
	// shape (noteThinksUnasked).
	unasked string
	thought bool

	textContent  strings.Builder
	thinking     strings.Builder
	model        string
	inputTokens  int
	outputTokens int
	// The cached halves of the prompt. Without these, a turn whose system
	// prompt and history are a cache hit reports a two-token prompt.
	cacheRead  int
	cacheWrite int
	// The hour-long share of cacheWrite.
	cacheWrite1h int
	stopReason   string
	stopDetail   string // what the provider says beside stopReason (anthStopDetail)
	toolCalls    []ToolCall

	// stopCategory is a refusal's kind, alone (anthStopCategory).
	stopCategory string

	// blocks tracks in-flight content blocks by index, for tool_use assembly
	// (a tool call's arguments arrive as partial JSON across many deltas).
	blocks []anthBlockState

	// clock times generation for the decode rate: every delta counts,
	// thinking included, since thinking is billed as output too.
	clock decodeClock
}

type anthBlockState struct {
	blockType string
	id        string
	name      string
	inputBuf  strings.Builder
}

// feed applies one event's JSON. Unparseable events are skipped rather than
// failing the stream: a single malformed frame should not discard a response
// that is otherwise arriving fine.
func (a *anthStreamState) feed(data []byte) {
	var event anthStreamEvent
	if err := json.Unmarshal(data, &event); err != nil {
		return
	}

	switch event.Type {
	case "message_start":
		if event.Message != nil {
			a.model = event.Message.Model
			a.inputTokens = event.Message.Usage.InputTokens
			a.cacheRead = event.Message.Usage.CacheReadInputTokens
			a.cacheWrite = event.Message.Usage.CacheCreationInputTokens
			a.cacheWrite1h = event.Message.Usage.CacheCreation.Ephemeral1h
		}
	case "content_block_start":
		if event.ContentBlock == nil {
			Debug("[anthropic]: content_block_start at index %d carried no content_block, any tool input for this block will be dropped", event.Index)
		}
		if event.ContentBlock != nil {
			if event.ContentBlock.Type != "text" && event.ContentBlock.Type != "tool_use" && event.ContentBlock.Type != "thinking" {
				Debug("[anthropic]: content_block_start index=%d type=%q (not text/tool_use/thinking), deltas for it are ignored",
					event.Index, event.ContentBlock.Type)
			}
			bs := anthBlockState{blockType: event.ContentBlock.Type}
			if t := event.ContentBlock.Type; t == "thinking" || t == "redacted_thinking" {
				a.thought = true
			}
			if event.ContentBlock.Type == "tool_use" {
				bs.id = event.ContentBlock.ID
				bs.name = event.ContentBlock.Name
			}
			for len(a.blocks) <= event.Index {
				a.blocks = append(a.blocks, anthBlockState{})
			}
			a.blocks[event.Index] = bs
		}
	case "content_block_delta":
		if event.Delta != nil {
			a.clock.mark()
			if event.Index < len(a.blocks) {
				bs := &a.blocks[event.Index]
				switch bs.blockType {
				case "text":
					if event.Delta.Text != "" {
						a.textContent.WriteString(event.Delta.Text)
						if a.handler != nil {
							a.handler(event.Delta.Text)
						}
					}
				case "thinking":
					// The signature_delta that closes the block carries no
					// text; only thinking_delta does.
					if event.Delta.Thinking != "" {
						a.thinking.WriteString(event.Delta.Thinking)
						if a.reasoning != nil {
							a.reasoning(event.Delta.Thinking)
						}
					}
				case "tool_use":
					if event.Delta.Type == "input_json_delta" {
						// A streamed tool call's arguments arrive as fragments
						// across many input_json_delta events, in partial_json
						// — a SEPARATE wire field from text. This read text,
						// which is always empty on those events, so every
						// streamed tool call arrived correctly named with NO
						// arguments and every tool answered "required
						// parameter missing". That reads as the model failing
						// to send arguments rather than the client failing to
						// read them, and it cost a long evening.
						//
						// Text is kept as a fallback only because a provider
						// that put the fragment there would otherwise fail
						// exactly as silently.
						if frag := event.Delta.PartialJSON; frag != "" {
							bs.inputBuf.WriteString(frag)
						} else if event.Delta.Text != "" {
							bs.inputBuf.WriteString(event.Delta.Text)
						}
					}
				}
			} else if event.Delta.Text != "" {
				// Fallback for simple text deltas without content_block_start.
				a.textContent.WriteString(event.Delta.Text)
				if a.handler != nil {
					a.handler(event.Delta.Text)
				}
			}
		}
	case "content_block_stop":
		if event.Index < len(a.blocks) {
			bs := &a.blocks[event.Index]
			if bs.blockType == "tool_use" {
				args, err := decodeToolInput(json.RawMessage(bs.inputBuf.String()))
				argsErr := ""
				if err != nil {
					Warn("[anthropic]: tool %q: %v", bs.name, err)
					// Reported on the call, so the loop refuses it rather than
					// running it with the empty map (see ToolCall.ArgsError).
					argsErr = fmt.Sprintf("%v (%d bytes received)", err, bs.inputBuf.Len())
				}
				if len(args) == 0 {
					// blockType matters: input_json_delta is only accumulated
					// for a block marked "tool_use", so a content_block_start
					// whose shape this misses drops every argument while text
					// keeps working perfectly — indistinguishable downstream
					// from a model that sent nothing.
					Debug("[anthropic]: tool %q called with NO arguments; blockType=%q accumulated=%q",
						bs.name, bs.blockType, truncateRunes(bs.inputBuf.String(), 300))
				}
				a.toolCalls = append(a.toolCalls, ToolCall{ID: bs.id, Name: bs.name, Args: args, ArgsError: argsErr})
			}
		}
	case "message_delta":
		if event.Usage != nil {
			a.outputTokens = event.Usage.OutputTokens
			// Restated here by some providers; take the larger so a
			// message_start value is never lost to a zero.
			if n := event.Usage.CacheReadInputTokens; n > a.cacheRead {
				a.cacheRead = n
			}
			if n := event.Usage.CacheCreationInputTokens; n > a.cacheWrite {
				a.cacheWrite = n
			}
			if n := event.Usage.CacheCreation.Ephemeral1h; n > a.cacheWrite1h {
				a.cacheWrite1h = n
			}
		}
		// Terminal stop reason is delivered here on the stream. Without
		// capturing it, a refusal or a max_tokens truncation is invisible
		// (it arrives as an assistant turn with no tool calls).
		if event.Delta != nil && event.Delta.StopReason != "" {
			a.stopReason = event.Delta.StopReason
		}
		if event.Delta != nil {
			if d := anthStopDetail(event.Delta.StopDetails); d != "" {
				a.stopDetail = d
			}
			if c := anthStopCategory(event.Delta.StopDetails); c != "" {
				a.stopCategory = c
			}
		}
	}
}

// finish closes out a stream. cause is what ended it: nil for EOF, else the
// read or decode error.
//
// Before this, both transports returned whatever had accumulated as a
// finished response the moment the body ended — no stop reason, no error —
// so the loop finalized the fragment as the answer and the user saw a reply
// that stopped mid-sentence with nothing to say why. A stream is complete
// only when the terminal stop_reason arrived; anything short of that with
// content in hand is returned marked interrupted, and with nothing in hand
// it is the error it always should have been.
func (a *anthStreamState) finish(tag string, cause error) (*Response, error) {
	a.noteThinksUnasked()
	if a.stopReason != "" {
		return a.response(tag), nil
	}
	if a.textContent.Len() == 0 && len(a.toolCalls) == 0 {
		if cause == nil {
			cause = errors.New("stream ended before any content arrived")
		}
		return nil, fmt.Errorf("stream read error: %w", cause)
	}
	why := "connection closed"
	if cause != nil {
		why = cause.Error()
	}
	Warn("[%s]: stream ended before the terminal event (%s), returning %d chars as an interrupted reply",
		tag, why, a.textContent.Len())
	a.stopReason = stopInterrupted
	return a.response(tag), nil
}

// noteThinksUnasked records that a model thought on a call that left thinking
// unasked. Only the adaptive models do (the older ones think only when given
// a budget), so it is on that shape from here, and the next watched call asks
// to see the thinking (anthThinkingFor). Keyed by the id sent, as
// noteIfAdaptiveThinking is.
func (a *anthStreamState) noteThinksUnasked() {
	if !a.thought || a.unasked == "" {
		return
	}
	noteThinkingUnasked(a.unasked)
	if thinkingStyleFor(a.unasked) != anthThinkAdaptive {
		noteAdaptiveThinking(a.unasked)
	}
}

// thinksUnaskedModels is the models seen thinking on a call that left
// thinking unasked, for this process. Held apart from the thinking shape: the
// shape said it while the budget went first, and with adaptive first it says
// nothing about whether a model thinks unasked.
var thinksUnaskedModels sync.Map

// noteThinkingUnasked records that model thought on a call that left
// thinking unasked.
func noteThinkingUnasked(model string) {
	if model = strings.TrimSpace(model); model != "" {
		thinksUnaskedModels.Store(model, true)
	}
}

// thinksUnasked reports whether model has been seen thinking unasked.
func thinksUnasked(model string) bool {
	_, ok := thinksUnaskedModels.Load(strings.TrimSpace(model))
	return ok
}

// unaskedThinking is the model id to learn from (anthStreamState.unasked):
// the id sent, when the call left thinking unasked.
func unaskedThinking(cfg ChatConfig) string {
	if cfg.Think != nil {
		return ""
	}
	return cfg.Model
}

// response materializes the accumulated state, emitting the same trace lines
// both transports relied on.
func (a *anthStreamState) response(tag string) *Response {
	// Prompt size is the SUM. Logging input_tokens alone is what made a
	// cache-hit turn read as a two-token prompt.
	Debug("[%s]: Stream complete: model=%s prompt=%d (uncached=%d cache_read=%d cache_write=%d) output_tokens=%d tool_calls=%d thinking=%d chars",
		tag, a.model, a.inputTokens+a.cacheRead+a.cacheWrite, a.inputTokens, a.cacheRead, a.cacheWrite,
		a.outputTokens, len(a.toolCalls), a.thinking.Len())
	Trace("<-- STREAM COMPLETE: model=%s prompt=%d (uncached=%d cache_read=%d cache_write=%d) output_tokens=%d",
		a.model, a.inputTokens+a.cacheRead+a.cacheWrite, a.inputTokens, a.cacheRead, a.cacheWrite, a.outputTokens)
	if a.textContent.Len() > 0 {
		Trace("<-- RESPONSE TEXT:\n%s", a.textContent.String())
	}
	for _, tc := range a.toolCalls {
		argsJSON, _ := json.Marshal(tc.Args)
		Trace("<-- TOOL CALL: id=%s name=%s args=%s", tc.ID, tc.Name, string(argsJSON))
	}
	warnStopReason(a.stopReason, a.stopDetail)
	return &Response{
		Content:            a.textContent.String(),
		ReasoningTokens:    estimateReasoningTokens(a.outputTokens, a.thinking.String(), a.textContent.String(), a.toolCalls),
		ToolCalls:          a.toolCalls,
		Model:              a.model,
		InputTokens:        a.inputTokens,
		CacheReadTokens:    a.cacheRead,
		CacheWriteTokens:   a.cacheWrite,
		CacheWrite1hTokens: a.cacheWrite1h,
		OutputTokens:       a.outputTokens,
		StopReason:         a.stopReason,
		StopDetail:         a.stopDetail,
		StopCategory:       a.stopCategory,

		PredictedPerSecond: a.clock.rate(a.outputTokens),
	}
}

// ChatStream sends a streaming request.
func (c *anthropicClient) ChatStream(ctx context.Context, messages []Message, handler StreamHandler, opts ...ChatOption) (*Response, error) {
	cfg := applyOpts(c.model, anthDefaultStreamMaxTokens, opts)
	c.effort.resolve(&cfg)

	systemPrompt := cfg.SystemPrompt
	if cfg.JSONMode {
		jsonInstr := "You must respond with valid JSON only. No markdown, no explanation, just JSON."
		if systemPrompt != "" {
			systemPrompt = systemPrompt + "\n\n" + jsonInstr
		} else {
			systemPrompt = jsonInstr
		}
	}

	if c.hoistSystem {
		var lead string
		if lead, messages = hoistSystemMessages(messages); lead != "" {
			systemPrompt = strings.TrimSpace(systemPrompt + "\n\n" + lead)
		}
	}
	msgs, err := buildAnthMessages(messages)
	if err != nil {
		return nil, err
	}
	if lead, rest := leadingSystemTurns(msgs); lead != "" {
		systemPrompt, msgs = strings.TrimSpace(systemPrompt+"\n\n"+lead), rest
	}
	plan := cachePlanForCall(ctx, len(cfg.Tools), len(msgs), cfg.PersonTurn)
	since := markConversationCache(msgs, plan.tail)

	thinking, outCfg, maxTokens := anthThinkingFor(cfg, cfg.MaxTokens)
	payload := anthRequest{
		Model:        cfg.Model,
		Messages:     msgs,
		MaxTokens:    clampMaxTokens(cfg.Model, maxTokens),
		Thinking:     thinking,
		OutputConfig: outCfg,
		System:       buildSystemBlocks(systemPrompt, plan.head),
		Stream:       true,
		Tools:        buildAnthTools(cfg.Tools, plan.head),
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	body = overrideBody(ctx, body)

	resp, err := c.doRequest(ctx, body, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		msg := string(respBody)
		var apiErr anthError
		if json.Unmarshal(respBody, &apiErr) == nil && apiErr.Error.Message != "" {
			msg = apiErr.Error.Message
		}
		return nil, noteClaudeRefusal(c.model, cfg, c.apiError(resp.StatusCode, msg))
	}

	st := &anthStreamState{handler: handler, reasoning: cfg.ReasoningHandler, unasked: unaskedThinking(cfg)}
	guard := claudeStreamGuard(resp.Body, "anthropic", c.model)
	defer guard.Stop()

	scanner := bufio.NewScanner(guard)
	// Default Scanner caps a line at 64KB; a single large SSE `data:` line
	// (a big content block) would trip bufio.ErrTooLong and abort the stream.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		st.feed([]byte(strings.TrimPrefix(line, "data: ")))
	}

	r, err := st.finish("anthropic", guard.stalled(scanner.Err(), "anthropic", c.model))
	logClaudeCache("anthropic", cfg, since, r)
	return r, err
}

// noteIfAdaptiveThinking records the model's own answer about which thinking
// shape it takes, then returns the error unchanged.
//
// Recorded HERE, by the client, because only the client knows the model id it
// actually sent. The configured string and the sent string are not always the
// same — bedrockModelID prefixes a bare name and substitutes a default for an
// empty one — so a cache keyed from the caller's side would miss on exactly the
// deployments that need it, and the retry would rebuild an identical request
// forever. That is the second time this fallback was defeated by keying on the
// wrong copy of the model name; doing it where the name is unambiguous is what
// stops there being a third.
func noteIfAdaptiveThinking(model string, err error) error {
	// A refused off-switch is its own lesson: it says how this model turns
	// thinking off, not that it wants adaptive thinking when asked to think.
	if strings.TrimSpace(model) != "" {
		// The shape first: an older model's refusal of adaptive lists the
		// types it takes ('disabled', 'enabled'), which the off-switch would
		// otherwise read as a refusal of its own "disabled". Its own matcher
		// is strict enough that no off-switch refusal reads as one of adaptive.
		for _, field := range []string{fieldThinkingShape, fieldThinkingOff, fieldThinkingDisplay, fieldMaxTokens} {
			if adaptFrom(model, field, err) {
				return adaptedRetry{field: field, error: err}
			}
		}
	}
	return err
}

// anthropicModelList reads Anthropic's /v1/models, following its pages.
func anthropicModelList(ctx context.Context, apiKey, endpoint string) ([]string, error) {
	if apiKey == "" {
		return nil, Error("enter the Anthropic API key first")
	}
	var ids []string
	after := ""
	for i := 0; i < 10; i++ {
		q := url.Values{"limit": {"1000"}}
		if after != "" {
			q.Set("after_id", after)
		}
		var result struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
			HasMore bool   `json:"has_more"`
			LastID  string `json:"last_id"`
		}
		auth := func(req *http.Request) {
			req.Header.Set("x-api-key", apiKey)
			req.Header.Set("anthropic-version", anthropicAPIVersion)
		}
		if err := getModelList(ctx, "anthropic", chooseStr(strings.TrimRight(strings.TrimSpace(endpoint), "/"), anthropicEndpoint)+"/models?"+q.Encode(), auth, &result); err != nil {
			return nil, err
		}
		for _, m := range result.Data {
			ids = append(ids, m.ID)
		}
		if !result.HasMore || result.LastID == "" {
			break
		}
		after = result.LastID
	}
	return ids, nil
}
