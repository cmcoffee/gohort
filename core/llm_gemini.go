package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/cmcoffee/snugforge/apiclient"
	"github.com/cmcoffee/snugforge/iotimeout"
)

const (
	geminiEndpoint = "https://generativelanguage.googleapis.com/v1beta"
)

// geminiClient implements the LLM interface for Google's Gemini API.
type geminiClient struct {
	apiKey          string
	model           string
	api             *apiclient.APIClient
	disableThinking bool
	thinkingBudget  int        // 0 = default (16384); positive = cap at that many tokens
	effort          effortTier // the tier's default and maximum effort; see resolveEffort.
	contextSize     int        // the configured working window; 0 reads the model's own (ContextSize)
}

// ContextSize implements ContextSizer: the configured size, else the model's
// inputTokenLimit from the Gemini API held to the working cap (cloudWindow).
// Without it a Gemini worker had no window and its loops no compaction.
func (c *geminiClient) ContextSize() int {
	if c.contextSize > 0 {
		return c.contextSize
	}
	if c.apiKey == "" || c.model == "" {
		return cloudUnknownContextSize
	}
	key := "gemini\x00" + c.api.Server + "\x00" + c.model
	return cloudWindow(lookupWindow(key, func(ctx context.Context) (int, error) {
		var m struct {
			InputTokenLimit int `json:"inputTokenLimit"`
		}
		auth := func(req *http.Request) { req.Header.Set("x-goog-api-key", c.apiKey) }
		err := getModelList(ctx, "gemini", "https://"+c.api.Server+"/v1beta/models/"+url.PathEscape(strings.TrimPrefix(c.model, "models/")), auth, &m)
		return m.InputTokenLimit, err
	}), cloudUnknownContextSize)
}

// geminiEffortBudgets is what an effort level buys as a thinkingBudget. Low
// and medium sit below the 16384 this client sends when thinking is on and
// nothing is named, so an everyday level is cheaper than a bare "think"; high
// is the one deliberate step above it.
var geminiEffortBudgets = map[string]int{
	effortLow:    1024,
	effortMedium: 8192,
	effortHigh:   24576,
	// 24576 is the most Gemini 2.5 Flash takes, so the two levels above
	// high spend no more than high rather than risk a refused budget.
	effortXHigh: 24576,
	effortMax:   24576,
}

// thinkBudgetFor is the thinkingBudget for a call that thinks: an explicit
// budget, else the effort table, else the configured default, else 16384.
func (c *geminiClient) thinkBudgetFor(cfg ChatConfig) int {
	if cfg.ThinkBudget != nil && *cfg.ThinkBudget > 0 {
		return *cfg.ThinkBudget
	}
	if b, ok := geminiEffortBudgets[cfg.Effort]; ok {
		return b
	}
	if c.thinkingBudget > 0 {
		return c.thinkingBudget
	}
	return 16384
}

// newGeminiLLM creates a Gemini LLM client with optional APIClient.
func newGeminiLLM(apiKey string, model string, disableThinking bool, thinkingBudget int, api *apiclient.APIClient) LLM {
	if api == nil {
		api = &apiclient.APIClient{
			VerifySSL:      true,
			ConnectTimeout: llmConnectTimeout(),
			RequestTimeout: llmRequestTimeout(),
		}
	}
	api.Server = "generativelanguage.googleapis.com"
	// The key goes in the x-goog-api-key header, as the model list sends it,
	// not in ?key=: Go's error for a failed request quotes the whole URL, and
	// that text is logged and handed to whoever was chatting, which put the
	// deployment's key in front of people only meant to use it (audit of
	// v0.9.757, finding 12).
	api.AuthFunc = func(req *http.Request) {
		req.Header.Set("x-goog-api-key", apiKey)
	}
	return &geminiClient{
		apiKey:          apiKey,
		model:           model,
		api:             api,
		disableThinking: disableThinking,
		thinkingBudget:  thinkingBudget,
	}
}

// Gemini API types

type gemContent struct {
	Role  string    `json:"role,omitempty"`
	Parts []gemPart `json:"parts"`
}

type gemPart struct {
	Text             string               `json:"text,omitempty"`
	Thought          bool                 `json:"thought,omitempty"`
	FunctionCall     *gemFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *gemFunctionResponse `json:"functionResponse,omitempty"`
	ThoughtSignature string               `json:"thoughtSignature,omitempty"`
}

type gemFunctionCall struct {
	Name string                 `json:"name"`
	Args map[string]interface{} `json:"args,omitempty"`
}

type gemFunctionResponse struct {
	Name     string                 `json:"name"`
	Response map[string]interface{} `json:"response"`
}

type gemTool struct {
	FunctionDeclarations []gemFunctionDecl `json:"functionDeclarations"`
}

type gemFunctionDecl struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type gemThinkingConfig struct {
	ThinkingBudget *int   `json:"thinkingBudget,omitempty"` // Max thinking tokens; nil = model default, -1 = disabled.
	ThinkingLevel  string `json:"thinkingLevel,omitempty"`  // Gemini 3: minimal|low|medium|high. Never sent with ThinkingBudget; the API refuses both.
}

// geminiThinkingOff is the thinkingConfig for a call that should not think,
// or nil where the model cannot be told so.
//
// Gemini 2.5 Flash turns thinking off with a zero budget. Gemini 3 replaced
// budgets with levels, and its Flash models think at least a little at every
// level, so "off" is the lowest one, "minimal". A zero budget still worked on
// 3.1 Flash-Lite, but 3.5 Flash-Lite refuses it as "Request contains an
// invalid argument", which failed every no-think call (the admin Test among
// them) while every thinking call succeeded. Pro models cannot be told not to
// think at all, so they get nothing and use their default.
func geminiThinkingOff(model string) *gemThinkingConfig {
	if !strings.Contains(model, "flash") {
		return nil
	}
	if geminiThirdGen(model) {
		return &gemThinkingConfig{ThinkingLevel: "minimal"}
	}
	zero := 0
	return &gemThinkingConfig{ThinkingBudget: &zero}
}

type gemGenerationConfig struct {
	MaxOutputTokens  int                `json:"maxOutputTokens,omitempty"`
	Temperature      *float64           `json:"temperature,omitempty"`
	ResponseMimeType string             `json:"responseMimeType,omitempty"`
	ThinkingConfig   *gemThinkingConfig `json:"thinkingConfig,omitempty"`
}

type gemSafetySetting struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
}

type gemRequest struct {
	Contents          []gemContent         `json:"contents"`
	SystemInstruction *gemContent          `json:"systemInstruction,omitempty"`
	Tools             []gemTool            `json:"tools,omitempty"`
	GenerationConfig  *gemGenerationConfig `json:"generationConfig,omitempty"`
	SafetySettings    []gemSafetySetting   `json:"safetySettings,omitempty"`
}

type gemResponse struct {
	Candidates []struct {
		Content      gemContent `json:"content"`
		FinishReason string     `json:"finishReason"`
	} `json:"candidates"`
	UsageMetadata struct {
		PromptTokenCount     int `json:"promptTokenCount"`
		CandidatesTokenCount int `json:"candidatesTokenCount"`
		ThoughtsTokenCount   int `json:"thoughtsTokenCount"`
		// CachedContentTokenCount is the part of the prompt served from
		// Gemini's (implicit) cache, and is INSIDE PromptTokenCount.
		CachedContentTokenCount int `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
	ModelVersion string `json:"modelVersion"`
	Error        *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// buildMessages converts generic Messages to Gemini contents.
func (c *geminiClient) buildMessages(messages []Message) []gemContent {
	var contents []gemContent
	// A result names its call by ID, and Gemini wants the function's NAME on
	// it. Our own IDs carry the name ("gem:<name>:<uuid>"); a call another
	// model made (a worker round between two lead rounds) has that model's ID,
	// which went out as the function name. The calls earlier in the history
	// say which name each ID belongs to.
	callNames := map[string]string{}
	for _, m := range messages {
		for _, tc := range m.ToolCalls {
			callNames[tc.ID] = tc.Name
		}
	}
	for _, m := range messages {
		switch {
		case m.Role == "assistant" && len(m.ToolCalls) > 0:
			var parts []gemPart
			if m.Content != "" {
				parts = append(parts, gemPart{Text: m.Content})
			}
			for i, tc := range m.ToolCalls {
				args := make(map[string]interface{})
				for k, v := range tc.Args {
					args[k] = v
				}
				parts = append(parts, gemPart{
					FunctionCall: &gemFunctionCall{
						Name: tc.Name,
						Args: args,
					},
					ThoughtSignature: c.callSignature(i, tc),
				})
			}
			contents = append(contents, gemContent{Role: "model", Parts: parts})

		case len(m.ToolResults) > 0:
			var parts []gemPart
			for _, tr := range m.ToolResults {
				resp := map[string]interface{}{"content": tr.Content}
				if tr.IsError {
					resp["error"] = tr.Content
				}
				// Extract tool name from ID format "gem:<name>:<uuid>".
				name := tr.ID
				if n := callNames[tr.ID]; n != "" {
					name = n
				} else if parts := strings.SplitN(name, ":", 3); len(parts) == 3 && parts[0] == "gem" {
					name = parts[1]
				}
				parts = append(parts, gemPart{
					FunctionResponse: &gemFunctionResponse{
						Name:     name,
						Response: resp,
					},
				})
			}
			contents = append(contents, gemContent{Role: "user", Parts: parts})

		default:
			// An empty message has nothing to send. Its part would carry no
			// field at all (Text is omitempty), and Gemini rejects the whole
			// request for it: "contents[n].parts[0].data: required oneof field
			// 'data' must have one initialized field". A stored turn with no
			// text (one that ended on a question card, a blank reply) in
			// replayed history was enough to knock a lead-pinned run onto
			// the worker for every round.
			if strings.TrimSpace(m.Content) == "" {
				continue
			}
			// System text goes in systemInstruction (geminiSystemText);
			// contents takes only user and model turns.
			if m.Role == "system" {
				continue
			}
			role := m.Role
			if role == "assistant" {
				role = "model"
			}
			contents = append(contents, gemContent{
				Role:  role,
				Parts: []gemPart{{Text: m.Content}},
			})
		}
	}
	return mergeAdjacentRoles(contents)
}

// geminiSystemText is a request's system instruction: the configured system
// prompt, then the text of any system-role messages. Gemini takes system text
// only as systemInstruction and answers a "system" turn in contents with a 400
// ("Role 'system' is not supported"). Callers that pass their brief as a system
// message rather than WithSystemPrompt (judges, proposers, reviewers) failed on
// every call, and each fell back to the worker without anyone choosing it.
func geminiSystemText(prompt string, messages []Message) string {
	var parts []string
	if strings.TrimSpace(prompt) != "" {
		parts = append(parts, prompt)
	}
	for _, m := range messages {
		if m.Role == "system" && strings.TrimSpace(m.Content) != "" {
			parts = append(parts, m.Content)
		}
	}
	return strings.Join(parts, "\n\n")
}

// mergeAdjacentRoles folds consecutive contents of the same role into one, so
// dropping an empty turn never leaves two user (or two model) turns side by
// side, which multi-turn requests do not accept.
func mergeAdjacentRoles(contents []gemContent) []gemContent {
	out := contents[:0:0]
	for _, c := range contents {
		if n := len(out); n > 0 && out[n-1].Role == c.Role {
			out[n-1].Parts = append(out[n-1].Parts, c.Parts...)
			continue
		}
		out = append(out, c)
	}
	return out
}

// buildGeminiTools converts generic Tool definitions to Gemini format.
func buildGeminiTools(tools []Tool) []gemTool {
	if len(tools) == 0 {
		return nil
	}
	var decls []gemFunctionDecl
	for _, t := range tools {
		decls = append(decls, gemFunctionDecl{
			Name:        t.Name,
			Description: t.Description,
			Parameters:  sanitizeGeminiSchema(buildToolParamsSchema(t)),
		})
	}
	return []gemTool{{FunctionDeclarations: decls}}
}

// sanitizeGeminiSchema fixes the one way our shared JSON schema is invalid to
// Gemini specifically: Gemini REQUIRES every "array" to declare "items", and
// rejects the whole request (400 "...items: missing field") when one doesn't.
// Anthropic and OpenAI infer array element shape from the description and never
// complain, so buildToolParamsSchema omits items when a ToolParam has no Items.
// Rather than force every array param across the codebase to spell out Items
// (easy to forget, and it would change what Claude/OpenAI receive), we patch it
// here, on the Gemini path only: any array missing items gets a permissive
// string-items default. The param description still carries the real element
// shape, so object-arrays keep working; this just satisfies Gemini's validator.
func sanitizeGeminiSchema(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var node map[string]interface{}
	if err := json.Unmarshal(raw, &node); err != nil {
		return raw // leave malformed schema as-is; not our failure to mask
	}
	fixGeminiArrayItems(node)
	out, err := json.Marshal(node)
	if err != nil {
		return raw
	}
	return out
}

// fixGeminiArrayItems walks a JSON-schema node tree and gives every array that
// lacks "items" a permissive {"type":"string"} default, recursing through
// items, properties, and nested arrays so deep object/array params are covered.
func fixGeminiArrayItems(node map[string]interface{}) {
	if t, _ := node["type"].(string); t == "array" {
		if _, ok := node["items"]; !ok {
			node["items"] = map[string]interface{}{"type": "string"}
		}
	}
	if items, ok := node["items"].(map[string]interface{}); ok {
		fixGeminiArrayItems(items)
	}
	if props, ok := node["properties"].(map[string]interface{}); ok {
		for _, v := range props {
			if sub, ok := v.(map[string]interface{}); ok {
				fixGeminiArrayItems(sub)
			}
		}
	}
}

// parseGeminiResponse extracts text content, thinking, and tool calls from a Gemini response.
// Returns (content, reasoning, toolCalls) — thinking model parts with thought=true
// go to reasoning; regular text parts go to content.
func parseGeminiResponse(resp gemResponse) (string, string, []ToolCall) {
	if len(resp.Candidates) == 0 {
		return "", "", nil
	}
	var textParts []string
	var thinkParts []string
	var toolCalls []ToolCall
	for _, part := range resp.Candidates[0].Content.Parts {
		if part.Text != "" {
			if part.Thought {
				thinkParts = append(thinkParts, part.Text)
			} else {
				textParts = append(textParts, part.Text)
			}
		}
		if part.FunctionCall != nil {
			args := parseToolArgs(part.FunctionCall.Args)
			toolCalls = append(toolCalls, ToolCall{
				ID:        fmt.Sprintf("gem:%s:%s", part.FunctionCall.Name, UUIDv4()),
				Name:      part.FunctionCall.Name,
				Args:      args,
				Signature: part.ThoughtSignature,
			})
		}
	}
	return strings.Join(textParts, ""), strings.Join(thinkParts, ""), toolCalls
}

// geminiSkipSignature is the value Google documents for a function call
// that has no signature of its own: one another model made (a worker round
// between two lead rounds), or one from a turn stored before signatures were
// kept. Without it Gemini 3 refuses the whole request.
const geminiSkipSignature = "skip_thought_signature_validator"

// callSignature is the thoughtSignature to send with the i-th call of a model
// turn. Gemini 3 signs the first call of a turn (later parallel calls carry
// none), so only that one is filled in when the call came without its own.
func (c *geminiClient) callSignature(i int, tc ToolCall) string {
	if tc.Signature != "" {
		return tc.Signature
	}
	if i == 0 && geminiThirdGen(c.model) {
		return geminiSkipSignature
	}
	return ""
}

// geminiSupportsThinking reports whether the model accepts a ThinkingConfig.
// Covers gemini-2.5-* and Gemini 3 onward; older models ignore the field
// but some return an error, so we gate it explicitly.
func geminiSupportsThinking(model string) bool {
	return strings.Contains(model, "2.5") || geminiThirdGen(model)
}

// geminiThirdGen reports whether a model is Gemini 3 or later, whose rules
// differ: thinking is set by level, and every function call in history must
// carry a thought signature. Asked by ruling OUT the older families rather
// than matching the version, because the aliases name no version at all:
// gemini-flash-lite-latest answers as gemini-3.5-flash-lite, and matched by
// version it got none of these rules, so Google refused its tool calls for a
// missing thought signature. A model that is not Gemini (Gemma, served
// through the same API) gets none of them either.
func geminiThirdGen(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "gemini") && !strings.Contains(m, "gemini-1") && !strings.Contains(m, "gemini-2")
}

func (c *geminiClient) doRequest(ctx context.Context, urlPath string, body []byte) (*http.Response, error) {
	path := "/v1beta/" + urlPath

	Trace("--> GEMINI REQUEST: POST %s", path)
	Trace("--> BODY:\n%s", string(body))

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
	if err == nil {
		resp.Body = iotimeout.NewReadCloser(resp.Body, c.api.RequestTimeout)
	}
	return resp, err
}

// Chat sends a non-streaming request to Gemini.
func (c *geminiClient) Chat(ctx context.Context, messages []Message, opts ...ChatOption) (*Response, error) {
	cfg := applyOpts(c.model, 4096, opts)
	c.effort.resolve(&cfg)

	payload := gemRequest{
		Contents: c.buildMessages(messages),
		Tools:    buildGeminiTools(cfg.Tools),
		SafetySettings: []gemSafetySetting{
			{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_NONE"},
			{Category: "HARM_CATEGORY_HATE_SPEECH", Threshold: "BLOCK_NONE"},
			{Category: "HARM_CATEGORY_SEXUALLY_EXPLICIT", Threshold: "BLOCK_NONE"},
			{Category: "HARM_CATEGORY_DANGEROUS_CONTENT", Threshold: "BLOCK_NONE"},
			{Category: "HARM_CATEGORY_CIVIC_INTEGRITY", Threshold: "BLOCK_NONE"},
		},
	}
	if sys := geminiSystemText(cfg.SystemPrompt, messages); sys != "" {
		payload.SystemInstruction = &gemContent{
			Parts: []gemPart{{Text: sys}},
		}
	}
	genCfg := &gemGenerationConfig{}
	if cfg.MaxTokens > 0 {
		genCfg.MaxOutputTokens = cfg.MaxTokens
	}
	if cfg.Temperature != nil {
		genCfg.Temperature = cfg.Temperature
	}
	if cfg.JSONMode {
		genCfg.ResponseMimeType = "application/json"
	}
	// Enable thinking for models that support it (gemini-2.5-* and gemini-3.*).
	// Turning it off is per family (geminiThinkingOff): a zero budget on 2.5
	// Flash, the "minimal" level on Gemini 3 Flash, nothing on Pro.
	// When thinking is on, bump maxOutputTokens so visible output isn't
	// starved by thinking tokens.
	if c.disableThinking {
		f := false
		cfg.Think = &f
	}
	if geminiSupportsThinking(cfg.Model) {
		if cfg.Think != nil && !*cfg.Think {
			genCfg.ThinkingConfig = geminiThinkingOff(cfg.Model)
			Debug("[gemini]: thinking disabled: model=%s", cfg.Model)
		} else {
			budget := c.thinkBudgetFor(cfg)
			genCfg.ThinkingConfig = &gemThinkingConfig{ThinkingBudget: &budget}
			if genCfg.MaxOutputTokens > 0 {
				genCfg.MaxOutputTokens += budget
			}
			Debug("[gemini]: thinking enabled: model=%s budget=%d maxOutputTokens=%d", cfg.Model, budget, genCfg.MaxOutputTokens)
		}
	}
	payload.GenerationConfig = genCfg

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	Debug("[gemini]: Sending request: model=%s body=%d bytes think=%s maxOutputTokens=%d",
		cfg.Model, len(body), fmtThink(cfg.Think), genCfg.MaxOutputTokens)

	urlPath := fmt.Sprintf("models/%s:generateContent", cfg.Model)
	resp, err := c.doRequest(ctx, urlPath, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	Trace("<-- GEMINI RESPONSE (%d):\n%s", resp.StatusCode, string(respBody))

	if resp.StatusCode != http.StatusOK {
		msg := string(respBody)
		var gemResp gemResponse
		if json.Unmarshal(respBody, &gemResp) == nil && gemResp.Error != nil {
			msg = gemResp.Error.Message
		}
		return nil, refused(&APIError{StatusCode: resp.StatusCode, Message: msg, Provider: "gemini"}, cfg.Model)
	}

	var result gemResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("gemini: failed to parse response: %w", err)
	}

	content, reasoning, toolCalls := parseGeminiResponse(result)

	finishReason := ""
	if len(result.Candidates) > 0 {
		finishReason = result.Candidates[0].FinishReason
	}
	cached := geminiCached(result.UsageMetadata.PromptTokenCount, result.UsageMetadata.CachedContentTokenCount)
	Debug("[gemini]: Chat complete: model=%s input_tokens=%d cached=%d output_tokens=%d thinking_tokens=%d tool_calls=%d finish=%s",
		result.ModelVersion, result.UsageMetadata.PromptTokenCount, cached, result.UsageMetadata.CandidatesTokenCount, result.UsageMetadata.ThoughtsTokenCount, len(toolCalls), finishReason)
	if finishReason == "SAFETY" || finishReason == "RECITATION" || finishReason == "BLOCKLIST" {
		Debug("[gemini]: response blocked by safety filter: %s", finishReason)
	}
	if reasoning != "" {
		Trace("[gemini]: <-- THINKING:\n%s", reasoning)
	}

	return &Response{
		Content:         content,
		Reasoning:       reasoning,
		ToolCalls:       toolCalls,
		Model:           result.ModelVersion,
		StopReason:      geminiStopReason(finishReason),
		InputTokens:     result.UsageMetadata.PromptTokenCount - cached,
		CacheReadTokens: cached,
		// Gemini counts thinking apart from the candidates and bills it as
		// output, so the output is both, and the thinking is its own figure.
		OutputTokens:    result.UsageMetadata.CandidatesTokenCount + result.UsageMetadata.ThoughtsTokenCount,
		ReasoningTokens: result.UsageMetadata.ThoughtsTokenCount,
	}, nil
}

// ChatStream sends a streaming request to Gemini.
func (c *geminiClient) ChatStream(ctx context.Context, messages []Message, handler StreamHandler, opts ...ChatOption) (*Response, error) {
	cfg := applyOpts(c.model, 4096, opts)
	c.effort.resolve(&cfg)

	payload := gemRequest{
		Contents: c.buildMessages(messages),
		Tools:    buildGeminiTools(cfg.Tools),
		SafetySettings: []gemSafetySetting{
			{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_NONE"},
			{Category: "HARM_CATEGORY_HATE_SPEECH", Threshold: "BLOCK_NONE"},
			{Category: "HARM_CATEGORY_SEXUALLY_EXPLICIT", Threshold: "BLOCK_NONE"},
			{Category: "HARM_CATEGORY_DANGEROUS_CONTENT", Threshold: "BLOCK_NONE"},
			{Category: "HARM_CATEGORY_CIVIC_INTEGRITY", Threshold: "BLOCK_NONE"},
		},
	}
	if sys := geminiSystemText(cfg.SystemPrompt, messages); sys != "" {
		payload.SystemInstruction = &gemContent{
			Parts: []gemPart{{Text: sys}},
		}
	}
	genCfg := &gemGenerationConfig{}
	if cfg.MaxTokens > 0 {
		genCfg.MaxOutputTokens = cfg.MaxTokens
	}
	if cfg.Temperature != nil {
		genCfg.Temperature = cfg.Temperature
	}
	if cfg.JSONMode {
		genCfg.ResponseMimeType = "application/json"
	}
	if geminiSupportsThinking(cfg.Model) {
		if cfg.Think != nil && !*cfg.Think {
			genCfg.ThinkingConfig = geminiThinkingOff(cfg.Model)
		} else {
			budget := c.thinkBudgetFor(cfg)
			genCfg.ThinkingConfig = &gemThinkingConfig{ThinkingBudget: &budget}
			if genCfg.MaxOutputTokens > 0 {
				genCfg.MaxOutputTokens += budget
			}
		}
	}
	payload.GenerationConfig = genCfg

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	Debug("[gemini]: Sending stream request: model=%s body=%d bytes think=%s maxOutputTokens=%d",
		cfg.Model, len(body), fmtThink(cfg.Think), genCfg.MaxOutputTokens)

	urlPath := fmt.Sprintf("models/%s:streamGenerateContent?alt=sse", cfg.Model)
	resp, err := c.doRequest(ctx, urlPath, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		Trace("<-- GEMINI STREAM ERROR (%d):\n%s", resp.StatusCode, string(respBody))
		msg := string(respBody)
		var gemResp gemResponse
		if json.Unmarshal(respBody, &gemResp) == nil && gemResp.Error != nil {
			msg = gemResp.Error.Message
		}
		return nil, refused(&APIError{StatusCode: resp.StatusCode, Message: msg, Provider: "gemini"}, cfg.Model)
	}

	var full strings.Builder
	var thinking strings.Builder
	var toolCalls []ToolCall
	var modelVersion string
	// Last non-empty finishReason across chunks — the terminal chunk carries
	// it, and it must reach Response.StopReason or the agent loop's
	// clean-finish gate stays permanently closed for Gemini.
	var streamFinishReason string
	var inputTokens, outputTokens, cachedTokens, thoughtTokens int
	var clock decodeClock

	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")

		var chunk gemResponse
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}

		if chunk.ModelVersion != "" {
			modelVersion = chunk.ModelVersion
		}
		if len(chunk.Candidates) > 0 && chunk.Candidates[0].FinishReason != "" {
			streamFinishReason = chunk.Candidates[0].FinishReason
		}
		if chunk.UsageMetadata.PromptTokenCount > 0 {
			inputTokens = chunk.UsageMetadata.PromptTokenCount
		}
		if chunk.UsageMetadata.CachedContentTokenCount > 0 {
			cachedTokens = chunk.UsageMetadata.CachedContentTokenCount
		}
		if chunk.UsageMetadata.CandidatesTokenCount > 0 {
			outputTokens = chunk.UsageMetadata.CandidatesTokenCount
		}
		if chunk.UsageMetadata.ThoughtsTokenCount > 0 {
			thoughtTokens = chunk.UsageMetadata.ThoughtsTokenCount
		}

		if len(chunk.Candidates) > 0 {
			for _, part := range chunk.Candidates[0].Content.Parts {
				if part.Text != "" || part.FunctionCall != nil {
					clock.mark()
				}
				if part.Text != "" {
					if part.Thought {
						thinking.WriteString(part.Text)
					} else {
						full.WriteString(part.Text)
						if handler != nil {
							handler(part.Text)
						}
					}
				}
				if part.FunctionCall != nil {
					args := parseToolArgs(part.FunctionCall.Args)
					toolCalls = append(toolCalls, ToolCall{
						ID:        fmt.Sprintf("gem:%s:%s", part.FunctionCall.Name, UUIDv4()),
						Name:      part.FunctionCall.Name,
						Args:      args,
						Signature: part.ThoughtSignature,
					})
				}
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("gemini: stream read error: %w", err)
	}

	cachedTokens = geminiCached(inputTokens, cachedTokens)
	Debug("[gemini]: Stream complete: model=%s input_tokens=%d cached=%d output_tokens=%d tool_calls=%d thinking=%d finish=%s",
		modelVersion, inputTokens, cachedTokens, outputTokens, len(toolCalls), thinking.Len(), chooseStr(streamFinishReason, "(none)"))
	if thinking.Len() > 0 {
		Trace("[gemini]: <-- THINKING:\n%s", thinking.String())
	}
	if full.Len() > 0 {
		Trace("<-- GEMINI RESPONSE TEXT:\n%s", full.String())
	}
	for _, tc := range toolCalls {
		argsJSON, _ := json.Marshal(tc.Args)
		Trace("<-- GEMINI TOOL CALL: id=%s name=%s args=%s", tc.ID, tc.Name, string(argsJSON))
	}

	// Thinking is counted apart from the output. It falls inside the timed
	// span only when its text was streamed; otherwise it ran before the first
	// part, and counting it would credit the span with work done outside it.
	decodedTokens := outputTokens
	if thinking.Len() > 0 {
		decodedTokens += thoughtTokens
	}
	return &Response{
		Content:         full.String(),
		Reasoning:       thinking.String(),
		ToolCalls:       toolCalls,
		Model:           modelVersion,
		StopReason:      geminiStopReason(streamFinishReason),
		InputTokens:     inputTokens - cachedTokens,
		CacheReadTokens: cachedTokens,
		// Thinking is billed as output; see Chat.
		OutputTokens:    outputTokens + thoughtTokens,
		ReasoningTokens: thoughtTokens,

		PredictedPerSecond: clock.rate(decodedTokens),
	}, nil
}

// geminiCached is the cached share of a prompt, kept apart from InputTokens
// the way Anthropic reports it, so a cache hit is priced as one and the turn's
// lead budget counts what was actually processed. Observed: a Builder turn
// re-sent a ~60k prompt (mostly tool schemas) eight times, the budget counted
// every copy in full, and the rest of the build fell to the worker at round 8.
func geminiCached(prompt, cached int) int {
	if cached < 0 || prompt <= 0 {
		return 0
	}
	if cached > prompt {
		return prompt
	}
	return cached
}

// geminiStopReason maps Gemini's finishReason onto the vocabulary the rest of
// the framework uses ("stop" / "length"), which OpenAI and Anthropic already
// speak.
//
// This was previously left EMPTY on every Gemini response, and an empty stop
// reason is not neutral — the agent loop reads it:
//
//	if resp.StopReason == "stop" && len(resp.Content) >= cleanFinishProseFloor {
//	    // model finished cleanly; skip the prose tool-call scan
//	}
//
// So the scan that is meant to be SKIPPED after a clean finish always ran on
// Gemini output, and could cut a turn short on prose that merely resembles a
// tool call. The local (OpenAI-compatible) model populated the field and got
// the skip — which is exactly why Gemini "just stopped" where the local model
// kept going.
// stopMalformedCall is the stop reason for a tool call the provider could not
// read and dropped: the turn is unfinished, not answered (see the agent loop's
// malformed-call retry).
const stopMalformedCall = "malformed_call"

func geminiStopReason(finish string) string {
	switch strings.ToUpper(strings.TrimSpace(finish)) {
	case "STOP":
		return "stop"
	case "MAX_TOKENS":
		return "length"
	case "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL":
		// The model tried to call a tool and Gemini could not read the call,
		// so it dropped it and returned only the text before it. Read as a
		// plain stop, that turn ended on a lead-in ("I need a couple more
		// details:") with the question form it was about to send gone.
		return stopMalformedCall
	case "":
		// No candidate / no reason reported. Treat as a clean stop rather
		// than an empty string: empty is the value that silently disabled
		// the clean-finish gate in the first place.
		return "stop"
	default:
		// SAFETY, RECITATION, BLOCKLIST, OTHER — surfaced verbatim (lowered)
		// so callers can tell a filtered response from a finished one.
		return strings.ToLower(finish)
	}
}

// geminiModelList reads Google's model catalog, keeping the models that
// answer generateContent: the catalog also lists embedding and image models,
// which the chat client cannot use. Ids come back as "models/<id>"; the Model
// field takes the bare id.
func geminiModelList(ctx context.Context, apiKey string) ([]string, error) {
	if apiKey == "" {
		return nil, Error("enter the Gemini API key first")
	}
	var ids []string
	page := ""
	for i := 0; i < 10; i++ {
		q := url.Values{"pageSize": {"1000"}}
		if page != "" {
			q.Set("pageToken", page)
		}
		var result struct {
			Models []struct {
				Name    string   `json:"name"`
				Methods []string `json:"supportedGenerationMethods"`
			} `json:"models"`
			Next string `json:"nextPageToken"`
		}
		auth := func(req *http.Request) { req.Header.Set("x-goog-api-key", apiKey) }
		if err := getModelList(ctx, "gemini", geminiEndpoint+"/models?"+q.Encode(), auth, &result); err != nil {
			return nil, err
		}
		for _, m := range result.Models {
			for _, meth := range m.Methods {
				if meth == "generateContent" {
					ids = append(ids, strings.TrimPrefix(m.Name, "models/"))
					break
				}
			}
		}
		if page = result.Next; page == "" {
			break
		}
	}
	return ids, nil
}
