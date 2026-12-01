// Package ollama_proxy exposes a fair-queued, standalone plain-HTTP server
// that speaks the Ollama protocol: the liveness reply, /api/tags, /api/chat
// with NDJSON chunks. Clients that only know how to talk to an Ollama server
// point their Ollama base URL to http://<gohort-host>:<port> and use the
// virtual model "gohort", the deployment's worker model with no agent in
// front of it. When the active provider is Ollama the proxy forwards
// requests directly. When the active provider is llama.cpp the proxy
// translates between Ollama's API format and OpenAI's /v1/chat/completions format.
//
// This is the Ollama protocol only, and the one door to the raw worker model:
// the main server's /v1 endpoint (apps/openaiapi) serves agents and
// conversations, and served the raw tiers until they were dropped, unused.
// From this machine it needs no key; from anywhere else it takes the one key
// an administrator sets for it (Administrator, Integrations, Ollama Proxy). No
// person's own key opens it, except an administrator's.
package ollama_proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/modelaccess"
	"github.com/cmcoffee/gohort/core/netgate"
)

const virtualModel = "gohort" // model name exposed to proxy clients

// StartOllamaServer starts a standalone plain-HTTP Ollama-compatible server on
// the given port. If port <= 0 or neither Ollama nor llama.cpp is configured,
// this is a no-op. The server shuts down when AppContext is cancelled.
func StartOllamaServer(port int) {
	if port <= 0 {
		return
	}

	// Determine which backend is active.
	hasOllama := OllamaBackendFunc != nil
	hasLlamaCpp := LlamaCppBackendFunc != nil
	if hasOllama {
		b, _, _ := OllamaBackendFunc()
		hasOllama = b != ""
	}
	if hasLlamaCpp {
		b, _ := LlamaCppBackendFunc()
		hasLlamaCpp = b != ""
	}
	if !hasOllama && !hasLlamaCpp {
		return
	}

	p := &ollamaProxy{
		client: &http.Client{
			Transport: &http.Transport{
				DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
				ResponseHeaderTimeout: 5 * time.Minute,
			},
		},
	}

	mux := p.routes()

	// Bind deliberately. This used to be ":port" — every interface — on a
	// server with no authentication of any kind, which on a host with a public
	// address is an open inference endpoint. Loopback is the default now, and
	// reaching past it is a choice the operator makes and can see.
	host := strings.TrimSpace(defaultBind)
	if OllamaProxyBindFunc != nil {
		if b := strings.TrimSpace(OllamaProxyBindFunc()); b != "" {
			host = b
		}
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	srv := newProxyServer(addr, mux)

	go func() {
		<-AppContext().Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}()

	go func() {
		// Say what is actually exposed, not just that it started. An operator
		// reading "Ollama Proxy: http://localhost:11435" while the thing is
		// bound to every interface has been told the reassuring half.
		if isLoopbackBind(host) {
			Log("Ollama Proxy: http://%s  (model: gohort, loopback only)\n", addr)
		} else {
			Warn("Ollama Proxy listening on %s, reachable from the network, and every request needs an API key (X-API-Key or Authorization: Bearer). Bind it to 127.0.0.1 in Admin if you did not mean to expose it.", addr)
		}
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			Warn("ollama proxy: %v", err)
		}
	}()
}

// defaultBind is where the proxy listens when the operator has not said.
// Loopback, because an inference endpoint with no authentication is not a
// thing to expose by omission.
const defaultBind = "127.0.0.1"

// proxyMaxBodyBytes caps a proxy request body. A chat request can carry
// images base64, so it matches the main server's default.
const proxyMaxBodyBytes = 64 << 20

// newProxyServer is the proxy's http.Server with the main server's limits, for
// the same reasons: a client that trickles its headers holds a connection
// forever without ReadHeaderTimeout, and a body has to stop somewhere. No
// whole-request deadline, since a streamed completion can run for minutes.
func newProxyServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           netgate.LimitRequestBody(h, proxyMaxBodyBytes),
		ReadHeaderTimeout: 20 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// isLoopbackBind reports whether a bind address reaches only this machine.
// The empty string means Go's "all interfaces", which it does not.
func isLoopbackBind(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

type ollamaProxy struct {
	client *http.Client
}

// allow is the proxy's entire access control, and it has to be its own: this
// is a separate http.Server on its own port, so AuthMiddleware, the admin IP
// allowlist and the session cookie never see these requests.
//
// The rule is the one the rest of gohort already uses. A request that genuinely
// arrives on loopback is inside the trust boundary a local tool assumes, and
// Ollama clients speak no authentication at all — requiring a key there would
// break the ordinary case for no gain, since anyone on the box can reach the
// model server directly anyway. Anything from further away presents the
// proxy's key, the one an administrator sets for it (modelaccess.ProxyKey), or an
// administrator's own key; with no proxy key set, nothing off this machine
// gets in.
//
// Checked per REQUEST as well as at bind, so the two cannot disagree. A bind
// widened without the operator thinking about it still needs keys, and a
// loopback bind reached through some forwarding arrangement still gets asked.
func (p *ollamaProxy) allow(w http.ResponseWriter, r *http.Request) bool {
	if keylessLocal(r) {
		return true
	}
	if key := presentedKey(r); key != "" {
		// The key an administrator set for the proxy (Administrator, LLM,
		// Ollama Proxy). One key for the deployment, not a person's: nobody's
		// own key is a door to raw compute. An administrator's own key also
		// opens it, for model management, which only they may do.
		if want := modelaccess.ProxyKey(); want != "" && subtle.ConstantTimeCompare([]byte(key), []byte(want)) == 1 {
			return true
		}
		if user := APIKeyUser(r); user != "" && UserIsAdmin(user) {
			return true
		}
		Warn("[ollama-proxy] refused a key that is not the proxy's for %s %s from %s", r.Method, r.URL.Path, directPeer(r))
		http.Error(w, "this key does not open the model proxy: send the key an administrator set for it (Administrator, Integrations, Ollama Proxy)", http.StatusForbidden)
		return false
	}
	Warn("[ollama-proxy] refused unauthenticated request from %s %s %s", directPeer(r), r.Method, r.URL.Path)
	w.Header().Set("WWW-Authenticate", `Bearer realm="gohort"`)
	http.Error(w, "this endpoint needs the model proxy's key in X-API-Key or Authorization: Bearer: an administrator sets it under Administrator, Integrations, Ollama Proxy", http.StatusUnauthorized)
	return false
}

// workerThinkingOff reports an administrator capping the worker's thinking at
// off (Admin, Models, Worker LLM, Maximum effort). /v1 holds every call to the
// cap; the proxy passed a caller's own "think" through, so a raw model call
// could think on a tier set never to.
func workerThinkingOff() bool {
	if RootDB == nil {
		return false
	}
	var max string
	RootDB.Get(LLMTable, "max_effort", &max)
	return strings.EqualFold(strings.TrimSpace(max), "off")
}

// capThinking holds a request to the worker's maximum effort when it is off:
// for anyone but an administrator, the body's "think" becomes false, which the
// Ollama backend reads as is and the llama.cpp/vLLM path turns into a zero
// thinking budget. Anything not a JSON object passes as it came.
func capThinking(r *http.Request, data []byte) []byte {
	if callerIsAdmin(r) || !workerThinkingOff() || len(data) == 0 {
		return data
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(data, &obj) != nil || obj == nil {
		return data
	}
	obj["think"] = json.RawMessage("false")
	out, err := json.Marshal(obj)
	if err != nil {
		return data
	}
	return out
}

// keylessLocal reports a request the proxy serves with no key: from a program
// on this machine, the way an Ollama client is, which sends no credential.
//
// A loopback peer with no forwarding header is not enough on its own. A web
// page open in a browser on this machine reaches 127.0.0.1 too, by a name it
// controls that it re-points at this machine (DNS rebinding), and would read
// the deployment's models with no key and no limits. So the request must also
// name this machine as its host, and carry nothing a browser sends: an Origin,
// the Sec-Fetch headers, or an Accept for a page. A relay on this machine that
// strips forwarding headers and rewrites the host still looks local here; the
// administrator's choice of bind address and relay is what governs that.
func keylessLocal(r *http.Request) bool {
	if !IsLoopbackRequest(r) || IsBrowserRequest(r) || r.Header.Get("Origin") != "" {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ollamaClientPaths are the Ollama endpoints an inference client needs:
// chat, completion, embedding and model listing. Everything else the
// pass-through would forward is model management on the real server. The
// OpenAI-shaped /v1 paths are NOT here: they only ever passed through when
// the backend was Ollama itself and 404ed on llama.cpp, and the main
// server's /v1 endpoint serves that shape for every provider.
var ollamaClientPaths = map[string]bool{
	"/api/chat":       true,
	"/api/generate":   true,
	"/api/embed":      true,
	"/api/embeddings": true,
	"/api/show":       true,
	"/api/ps":         true,
	"/api/version":    true,
}

// ollamaManagePaths change what the model server holds (delete, pull, push,
// create, copy, blob upload). Forwarded for an administrator's key only.
var ollamaManagePaths = map[string]bool{
	"/api/delete": true,
	"/api/pull":   true,
	"/api/push":   true,
	"/api/create": true,
	"/api/copy":   true,
}

// allowPath narrows what an admitted caller may reach. allow says WHO may use
// the proxy; this says WHAT, because the pass-through forwards the request
// path verbatim to the real Ollama, and "may run inference" must not mean
// "may delete or replace the deployment's models". Loopback is admitted
// without a key, so it cannot prove it is an administrator and gets the
// client set only; the backend may be on another host a local user cannot
// otherwise reach.
// routes is the proxy's router: the liveness reply open, everything else
// through the key check, the path check and the Model access limits.
func (p *ollamaProxy) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tags", func(w http.ResponseWriter, r *http.Request) {
		if !p.allow(w, r) {
			return
		}
		p.handleTags(w)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			// The liveness probe every Ollama client makes before it will
			// talk to an endpoint. Left open on purpose: it discloses nothing
			// beyond "something is listening", which the TCP handshake
			// already said, and gating it means a client cannot even discover
			// it needs a key.
			w.Header().Set("Content-Type", "text/plain")
			w.Write([]byte("Ollama is running"))
			return
		}
		if !p.allow(w, r) {
			return
		}
		if !p.allowPath(w, r) {
			return
		}
		done, ok := p.admit(w, r)
		if !ok {
			return
		}
		defer done()
		p.handle(w, r)
	})
	return mux
}

// admit counts a keyed request against the proxy's limits, returning the
// func that ends it, or false with a 429 written: everyone using the proxy's
// key counts together, since the key names nobody, and an administrator
// using their own key counts alone. A request from this machine with no key
// is not counted.
func (p *ollamaProxy) admit(w http.ResponseWriter, r *http.Request) (func(), bool) {
	key := presentedKey(r)
	if key == "" {
		return func() {}, true
	}
	// Counted by the key, not by a name: a new key starts a new count.
	sum := sha256.Sum256([]byte(key))
	who := "ollama-proxy-key:" + hex.EncodeToString(sum[:6])
	if user := APIKeyUser(r); user != "" && UserIsAdmin(user) {
		who = user
	}
	done, refusal := modelaccess.Admit(who)
	if refusal != "" {
		w.Header().Set("Retry-After", "30")
		http.Error(w, refusal, http.StatusTooManyRequests)
		return nil, false
	}
	return done, true
}

func (p *ollamaProxy) allowPath(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path
	if ollamaClientPaths[path] {
		return true
	}
	if strings.HasPrefix(path, "/v1/") {
		http.Error(w, "this is the Ollama-protocol proxy; the main server's /v1 endpoint serves agents to OpenAI-shaped clients, not raw models", http.StatusNotFound)
		return false
	}
	if ollamaManagePaths[path] || strings.HasPrefix(path, "/api/blobs/") {
		if user := APIKeyUser(r); user != "" && UserIsAdmin(user) {
			return true
		}
		Warn("[ollama-proxy] refused model-management %s %s from %s", r.Method, path, directPeer(r))
		http.Error(w, "model management through the proxy needs an administrator's key", http.StatusForbidden)
		return false
	}
	http.NotFound(w, r)
	return false
}

func (p *ollamaProxy) handle(w http.ResponseWriter, r *http.Request) {
	Debug("[ollama-proxy] %s %s from %s", r.Method, r.URL.Path, callerIP(r))
	if OllamaProxyEnabledFunc == nil || !OllamaProxyEnabledFunc() {
		Debug("[ollama-proxy] proxy disabled: returning 503")
		http.Error(w, "ollama proxy disabled", http.StatusServiceUnavailable)
		return
	}

	// Route to the active backend.
	if LlamaCppBackendFunc != nil {
		if ep, model := LlamaCppBackendFunc(); ep != "" {
			p.handleLlamaCpp(w, r, ep, model)
			return
		}
	}
	if OllamaBackendFunc != nil {
		if backend, model, numCtx := OllamaBackendFunc(); backend != "" {
			p.handleOllama(w, r, backend, model, numCtx)
			return
		}
	}

	http.Error(w, "no backend configured", http.StatusServiceUnavailable)
}

// --- Ollama pass-through ---

func (p *ollamaProxy) handleOllama(w http.ResponseWriter, r *http.Request, backend, model string, numCtx int) {
	var (
		bodyBytes []byte
		tag       string
	)
	if r.Body != nil {
		var err error
		bodyBytes, err = io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		if !callerIsAdmin(r) {
			var ok bool
			if bodyBytes, ok = holdToLentModel(bodyBytes, model); !ok {
				http.Error(w, "this proxy lends the deployment's model (\""+virtualModel+"\"); other installed models are not offered", http.StatusForbidden)
				return
			}
		}
		tag = virtualModelTag(bodyBytes)
		bodyBytes = rewriteModel(bodyBytes, virtualModel, model)
		bodyBytes = injectNumCtx(bodyBytes, numCtx)
		if tag == "no-think" {
			bodyBytes = injectOptions(bodyBytes, "think", false)
		}
		bodyBytes = capThinking(r, bodyBytes)
	}

	callerID := callerIP(r)
	if err := AcquireOllamaSlot(r.Context(), callerID); err != nil && err != ErrOllamaSchedulerDisabled {
		http.Error(w, "queue: "+err.Error(), http.StatusServiceUnavailable)
		return
	} else if err == nil {
		defer ReleaseOllamaSlot(callerID)
	}

	targetURL := backendRoot(backend) + r.URL.RequestURI()
	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	req.Header.Set("Content-Type", ct)

	resp, err := p.client.Do(req)
	if err != nil {
		http.Error(w, "upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	flusher, canFlush := w.(http.Flusher)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		line := rewriteModel(scanner.Bytes(), model, virtualModel)
		w.Write(line)
		w.Write([]byte("\n"))
		if canFlush {
			flusher.Flush()
		}
	}
}

// --- llama.cpp translation ---

// ollamaChatRequest is the Ollama /api/chat request shape.
type ollamaChatRequest struct {
	Model    string            `json:"model"`
	Messages []json.RawMessage `json:"messages"`
	Stream   bool              `json:"stream"`
	Think    *bool             `json:"think,omitempty"`
	Options  map[string]any    `json:"options,omitempty"`
}

// oaiChatRequest is the OpenAI /v1/chat/completions request shape.
type oaiChatRequest struct {
	Model                string            `json:"model"`
	Messages             []json.RawMessage `json:"messages"`
	Stream               bool              `json:"stream,omitempty"`
	StreamOptions        *oaiStreamOptions `json:"stream_options,omitempty"`
	Temperature          *float64          `json:"temperature,omitempty"`
	MaxTokens            int               `json:"max_tokens,omitempty"`
	TopP                 *float64          `json:"top_p,omitempty"`
	ThinkingBudgetTokens *int              `json:"thinking_budget_tokens,omitempty"`
}

type oaiStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

func (p *ollamaProxy) handleLlamaCpp(w http.ResponseWriter, r *http.Request, endpoint, model string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	bodyBytes, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	bodyBytes = capThinking(r, bodyBytes)

	switch r.URL.Path {
	case "/api/chat":
		p.llamaCppChat(w, r.Context(), endpoint, model, bodyBytes)
	case "/api/generate":
		p.llamaCppGenerate(w, r.Context(), endpoint, model, bodyBytes)
	default:
		http.Error(w, "not supported via llama.cpp backend", http.StatusNotFound)
	}
}

func (p *ollamaProxy) llamaCppChat(w http.ResponseWriter, ctx context.Context, endpoint, model string, body []byte) {
	var req ollamaChatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	tag := virtualModelTag(body)

	oai := oaiChatRequest{
		Model:    model,
		Messages: req.Messages,
		Stream:   req.Stream,
	}
	if req.Stream {
		t := true
		_ = t
		oai.StreamOptions = &oaiStreamOptions{IncludeUsage: true}
	}

	// Translate Ollama options → OpenAI top-level fields.
	if v, ok := req.Options["temperature"]; ok {
		if f, ok := floatVal(v); ok {
			oai.Temperature = &f
		}
	}
	if v, ok := req.Options["top_p"]; ok {
		if f, ok := floatVal(v); ok {
			oai.TopP = &f
		}
	}
	if v, ok := req.Options["num_predict"]; ok {
		if f, ok := floatVal(v); ok {
			oai.MaxTokens = int(f)
		}
	}

	// Thinking budget: gohort:no-think or think:false → budget 0.
	if tag == "no-think" || (req.Think != nil && !*req.Think) {
		zero := 0
		oai.ThinkingBudgetTokens = &zero
	}

	oaiBody, err := json.Marshal(oai)
	if err != nil {
		http.Error(w, "encode error", http.StatusInternalServerError)
		return
	}

	targetURL := strings.TrimRight(endpoint, "/") + "/chat/completions"
	upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(oaiBody))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	upstream.Header.Set("Content-Type", "application/json")

	resp, err := p.client.Do(upstream)
	if err != nil {
		http.Error(w, "upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		http.Error(w, string(respBody), resp.StatusCode)
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	if req.Stream {
		p.streamOAIToOllama(w, resp.Body, virtualModel)
	} else {
		p.convertOAIToOllama(w, resp.Body, virtualModel)
	}
}

// llamaCppGenerate handles /api/generate by wrapping the prompt as a chat message.
func (p *ollamaProxy) llamaCppGenerate(w http.ResponseWriter, ctx context.Context, endpoint, model string, body []byte) {
	var req struct {
		Model   string         `json:"model"`
		Prompt  string         `json:"prompt"`
		Stream  bool           `json:"stream"`
		Think   *bool          `json:"think,omitempty"`
		Options map[string]any `json:"options,omitempty"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	msgJSON, _ := json.Marshal(map[string]string{"role": "user", "content": req.Prompt})
	synth := ollamaChatRequest{
		Model:    req.Model,
		Messages: []json.RawMessage{msgJSON},
		Stream:   req.Stream,
		Think:    req.Think,
		Options:  req.Options,
	}
	synthBody, _ := json.Marshal(synth)
	p.llamaCppChat(w, ctx, endpoint, model, synthBody)
}

// convertOAIToOllama reads a non-streaming OpenAI response and writes an Ollama response.
func (p *ollamaProxy) convertOAIToOllama(w http.ResponseWriter, body io.Reader, outModel string) {
	respBody, err := io.ReadAll(body)
	if err != nil {
		http.Error(w, "read error", http.StatusBadGateway)
		return
	}

	var oaiResp struct {
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(respBody, &oaiResp); err != nil || len(oaiResp.Choices) == 0 {
		http.Error(w, "bad upstream response", http.StatusBadGateway)
		return
	}

	out := map[string]any{
		"model":      outModel,
		"created_at": time.Now().UTC().Format(time.RFC3339),
		"message": map[string]string{
			"role":    oaiResp.Choices[0].Message.Role,
			"content": oaiResp.Choices[0].Message.Content,
		},
		"done":                 true,
		"done_reason":          oaiResp.Choices[0].FinishReason,
		"prompt_eval_count":    oaiResp.Usage.PromptTokens,
		"eval_count":           oaiResp.Usage.CompletionTokens,
		"total_duration":       0,
		"load_duration":        0,
		"prompt_eval_duration": 0,
		"eval_duration":        0,
	}
	json.NewEncoder(w).Encode(out)
}

// streamOAIToOllama reads an OpenAI SSE stream and writes Ollama NDJSON chunks.
func (p *ollamaProxy) streamOAIToOllama(w http.ResponseWriter, body io.Reader, outModel string) {
	flusher, canFlush := w.(http.Flusher)
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)

	var promptTokens, completionTokens int

	writeChunk := func(content string, done bool, doneReason string) {
		chunk := map[string]any{
			"model":      outModel,
			"created_at": time.Now().UTC().Format(time.RFC3339),
			"message": map[string]string{
				"role":    "assistant",
				"content": content,
			},
			"done": done,
		}
		if done {
			chunk["done_reason"] = doneReason
			chunk["prompt_eval_count"] = promptTokens
			chunk["eval_count"] = completionTokens
			chunk["total_duration"] = 0
			chunk["load_duration"] = 0
			chunk["prompt_eval_duration"] = 0
			chunk["eval_duration"] = 0
		}
		line, _ := json.Marshal(chunk)
		w.Write(line)
		w.Write([]byte("\n"))
		if canFlush {
			flusher.Flush()
		}
	}

	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			break
		}

		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}

		if chunk.Usage != nil {
			promptTokens = chunk.Usage.PromptTokens
			completionTokens = chunk.Usage.CompletionTokens
		}

		if len(chunk.Choices) == 0 {
			continue
		}

		choice := chunk.Choices[0]
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			writeChunk("", true, *choice.FinishReason)
			return
		}
		if choice.Delta.Content != "" {
			writeChunk(choice.Delta.Content, false, "")
		}
	}

	// Emit final done if stream ended without a finish_reason chunk.
	writeChunk("", true, "stop")
}

// --- helpers shared by both backends ---

func (p *ollamaProxy) handleTags(w http.ResponseWriter) {
	resp := map[string]any{
		"models": []map[string]any{
			makeModelEntry("latest"),
			makeModelEntry("no-think"),
		},
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func makeModelEntry(tag string) map[string]any {
	name := virtualModel + ":" + tag
	return map[string]any{
		"name":        name,
		"model":       name,
		"modified_at": "2024-01-01T00:00:00Z",
		"size":        0,
		"digest":      "",
		"details": map[string]any{
			"parent_model":       "",
			"format":             "gguf",
			"family":             virtualModel,
			"families":           []string{virtualModel},
			"parameter_size":     "",
			"quantization_level": "",
		},
	}
}

func floatVal(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func virtualModelTag(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return ""
	}
	raw, ok := obj["model"]
	if !ok {
		return ""
	}
	var modelStr string
	if err := json.Unmarshal(raw, &modelStr); err != nil {
		return ""
	}
	if strings.HasPrefix(modelStr, virtualModel+":") {
		return strings.TrimPrefix(modelStr, virtualModel+":")
	}
	return ""
}

func injectNumCtx(data []byte, numCtx int) []byte {
	if numCtx <= 0 {
		return data
	}
	return injectOptions(data, "num_ctx", numCtx)
}

func injectOptions(data []byte, key string, value any) []byte {
	if len(data) == 0 {
		return data
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return data
	}
	var options map[string]json.RawMessage
	if raw, ok := obj["options"]; ok {
		if err := json.Unmarshal(raw, &options); err != nil {
			options = nil
		}
	}
	if options == nil {
		options = make(map[string]json.RawMessage)
	}
	valBytes, err := json.Marshal(value)
	if err != nil {
		return data
	}
	options[key] = valBytes
	optRaw, err := json.Marshal(options)
	if err != nil {
		return data
	}
	obj["options"] = optRaw
	out, err := json.Marshal(obj)
	if err != nil {
		return data
	}
	return out
}

// callerIsAdmin reports whether the request carries an administrator's key.
// Loopback without a key is admitted to the client paths but cannot prove it.
func callerIsAdmin(r *http.Request) bool {
	user := APIKeyUser(r)
	return user != "" && UserIsAdmin(user)
}

// holdToLentModel keeps a non-administrator's request to the model this proxy
// lends: one naming any other installed model is refused, since loading it
// evicts the deployment's own, and a keep_alive is dropped, since keep_alive:0
// unloads the model gohort is working with on every call. Reports false to
// refuse. A body without a model (or not JSON) passes as it came.
func holdToLentModel(data []byte, lent string) ([]byte, bool) {
	var obj map[string]json.RawMessage
	if len(data) == 0 || json.Unmarshal(data, &obj) != nil {
		return data, true
	}
	if raw, ok := obj["model"]; ok {
		var m string
		if json.Unmarshal(raw, &m) == nil {
			m = strings.TrimSpace(m)
			if m != "" && m != lent && m != virtualModel && !strings.HasPrefix(m, virtualModel+":") && !strings.HasPrefix(m, virtualModel+"-") {
				return data, false
			}
		}
	}
	if _, ok := obj["keep_alive"]; !ok {
		return data, true
	}
	delete(obj, "keep_alive")
	out, err := json.Marshal(obj)
	if err != nil {
		return data, true
	}
	return out, true
}

func rewriteModel(data []byte, from, to string) []byte {
	if len(data) == 0 || !bytes.Contains(data, []byte(`"`+from)) {
		return data
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return data
	}
	raw, ok := obj["model"]
	if !ok {
		return data
	}
	var modelStr string
	if err := json.Unmarshal(raw, &modelStr); err != nil {
		return data
	}
	if modelStr != from && !strings.HasPrefix(modelStr, from+":") {
		return data
	}
	toJSON, _ := json.Marshal(to)
	obj["model"] = toJSON
	out, err := json.Marshal(obj)
	if err != nil {
		return data
	}
	return out
}

func backendRoot(backend string) string {
	u, err := url.Parse(backend)
	if err != nil {
		return strings.TrimRight(backend, "/")
	}
	u.Path = ""
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// callerIP identifies the caller for the fair-queue scheduler.
//
// X-Forwarded-For is deliberately NOT honored. The returned value is the key
// the scheduler round-robins on, so trusting a caller-supplied header let one
// client present a fresh identity per request and take as many slots as it
// liked while everyone else waited their turn. The same reasoning
// peerRequestSource documents in core/peer_key.go: behind a proxy every caller
// then shares one key, which schedules them together rather than not at all,
// and that is the safe direction to be wrong in.
func callerIP(r *http.Request) string { return directPeer(r) }

// directPeer returns the real TCP peer address, ignoring forwarding headers.
func directPeer(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// presentedKey is the key a request carries: X-API-Key, else
// Authorization: Bearer.
func presentedKey(r *http.Request) string {
	if k := strings.TrimSpace(r.Header.Get("X-API-Key")); k != "" {
		return k
	}
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}
