package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/gohort/core/staticembed"
	"github.com/cmcoffee/gohort/core/textutil"
)

// EmbeddingConfig says where embeddings are made for the semantic-search
// pipeline: a service connector (by its name, core/service) or a peer
// that lends them ("peer:<name>"). The connector keeps its own address, model
// and key; Endpoint and Model here name the SPACE the stored vectors are in
// (EmbedVersion), and Model is the one each embed asks the connector for. Set
// under Admin > Services > Embeddings.
type EmbeddingConfig struct {
	Endpoint string `json:"endpoint"` // names the space: the connector as it was first chosen (its name, or embed:<name> or service:<name> from before names were plain), the peer's endpoint, or the endpoint embeddings were made at before connectors
	Model    string `json:"model"`    // the model asked for; blank for a single-model server
	APIKey   string `json:"api_key"`  // a peer's credential, as last resolved; a connector's key is its credential's
	Enabled  bool   `json:"enabled"`  // false → ingestion and search become no-ops
	// Provider is what makes the embeddings: a connector's name or
	// "peer:<name>". Blank or "local" is a config stored before every
	// embedder was a connector: it embeds nothing until set again.
	//
	// For a peer it is NOT bookkeeping only: GetEmbeddingConfig reads it and
	// overlays the named peer's current endpoint, model and key, so the fields
	// above are a last-known cache rather than the operative values. That
	// indirection is what makes rotating a peer key take effect without
	// editing this record.
	Provider string `json:"provider,omitempty"`
	// QueryPrefix and DocPrefix are prepended to the text on the query side
	// and the document side respectively. Many retrieval embedders are
	// ASYMMETRIC: trained so that a question and the passage that answers it
	// land near each other only when each is marked for what it is — e5 wants
	// "query: " / "passage: ", nomic-embed wants "search_query: " /
	// "search_document: ", bge and Qwen3-Embedding want an instruction on the
	// query side only. Without the marks such a model still returns vectors,
	// just worse ones, and nothing reports it. Empty (the default, and every
	// config stored before these existed) sends the text as is, which is
	// right for symmetric models. Prepended verbatim: a trailing space or
	// newline is the operator's to include.
	//
	// DocPrefix is part of the embedding SPACE (see EmbedVersion and
	// spaceStamp): changing it means every stored vector was made a different
	// way, and they stop being comparable until re-embedded. QueryPrefix is
	// applied at query time only and can change freely.
	QueryPrefix string `json:"query_prefix,omitempty"`
	DocPrefix   string `json:"doc_prefix,omitempty"`
}

// spaceStamp names the space a vector embedded under cfg lives in, as it is
// stamped on chunk rows (EmbeddedChunk.Model) and compared by
// chunkVectorComparable: the model, plus the document prefix when one is
// set, since a prefix changes what the model was given. Deployments with no
// prefix keep the bare model name, so their existing rows still match.
//
// A service that names no model is stamped with its own name rather than
// nothing: a blank stamp is compared with every row, and a service chosen
// later is never the one an older row was made with. Not the connector made
// from the settings this instance embedded with before connectors: it keeps
// their endpoint (ResolveEmbeddingProvider), and their space with it.
func (cfg EmbeddingConfig) spaceStamp() string {
	model := cfg.Model
	// Stamped "service:<name>", however the setting names it now: the
	// spelling the rows were made under, so renaming the setting for its job
	// (llm:, embed:) does not make every stored vector a stranger.
	if name, ok := media.ChosenConnection(cfg.Provider); ok && model == "" && !strings.Contains(cfg.Endpoint, "://") {
		model = "service:" + name
	}
	if p := cfg.DocPrefix; p != "" {
		return model + "+doc:" + p
	}
	return model
}

var (
	embedCfgMu sync.RWMutex
	embedCfg   EmbeddingConfig
)

// EmbedVersion identifies the embedding SPACE cached vectors live in —
// model + endpoint. Vectors cached under a different version must never be
// cosine-compared against fresh ones: a same-dimension model swap otherwise
// silently degrades every cached-vector comparison (fact dedup, the
// supersession band, chunk search) with no visible failure. Consumers treat
// a version mismatch as "no cached vector" and re-embed on touch.
// Limitation: single-model backends (llama.cpp) ignore Model, so a model
// swapped behind the SAME connector is undetectable: choose a new connector
// (or set Model informationally) when swapping embedders there.
func EmbedVersion() string {
	cfg := GetEmbeddingConfig()
	v := strings.TrimSpace(cfg.Model) + "@" + strings.TrimSpace(cfg.Endpoint)
	if cfg.DocPrefix != "" {
		v += "+doc:" + cfg.DocPrefix // a different way of making the vector is a different space
	}
	return v
}

// SetEmbeddingConfig installs the process-wide embedding config. Called
// from config.go during init_database.
func SetEmbeddingConfig(cfg EmbeddingConfig) {
	embedCfgMu.Lock()
	embedCfg = cfg
	embedCfgMu.Unlock()
}

// GetEmbeddingConfig returns the current embedding config.
//
// When it names a peer, the endpoint, model and key are read from that peer's
// CURRENT record rather than from whatever was copied in when the form was
// saved. Every consumer — Embed, EmbedVersion, the peer manifest, the admin
// test button — goes through here, so this is the one place that has to know.
func GetEmbeddingConfig() EmbeddingConfig {
	embedCfgMu.RLock()
	cfg := embedCfg
	embedCfgMu.RUnlock()
	return resolveEmbeddingPeer(cfg)
}

// LoadEmbeddingConfigFromDB reads persisted embedding config from the
// kvlite DB and installs it via SetEmbeddingConfig. An instance that has
// never saved one embeds with the built-in embedder (BuiltinEmbeddingConfig);
// a saved config, Off included, is used as saved. When the built-in is what
// embeds, its model is loaded, or downloaded if it is not here yet. Silent
// no-op when the DB handle is nil.
func LoadEmbeddingConfigFromDB(db Database) {
	if db == nil {
		return
	}
	var cfg EmbeddingConfig
	if !db.Get(EmbeddingTable, "current", &cfg) {
		cfg = BuiltinEmbeddingConfig()
	}
	SetEmbeddingConfig(cfg)
	if cfg.Enabled && cfg.Provider == EmbeddingProviderBuiltin {
		go func() {
			if _, err := builtinEmbedderModel(); err != nil {
				Debug("[embed] built-in embedder not ready at startup: %v", err)
			}
		}()
	}
}

// embedSlowWarn is when an embed stops being a detail and becomes the reason a
// message felt slow. Well under the recall-hint budget, so a hint that is about
// to be abandoned still leaves a trace explaining why.
const embedSlowWarn = 1500 * time.Millisecond

// embedOutcome renders what happened for the log line — a transport failure and
// a 500 are different problems and the operator should not have to guess which.
func embedOutcome(err error, resp *http.Response) string {
	if err != nil {
		return "FAILED"
	}
	if resp != nil && resp.StatusCode != 200 {
		return fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return "ok"
}

// Embed embeds a QUERY — a search string, a user message, a note being
// matched against stored ones — using the globally-configured embedding
// backend, with the config's query prefix applied. Text that will be STORED
// and searched against (a chunk, a fact's note, a tool description) goes
// through embedDocument instead, so that an asymmetric model sees each side
// marked for what it is.
func Embed(ctx context.Context, text string) ([]float32, error) {
	return EmbedWith(ctx, GetEmbeddingConfig(), text)
}

// embedDocument is the document side of Embed: for text that is stored and
// later searched against. Applies the config's document prefix. One vector
// for the whole text, so a text longer than the embedder takes is embedded by
// its start (embedFitting); a stored chunk splits instead (vector_store.go).
func embedDocument(ctx context.Context, text string) ([]float32, error) {
	cfg := GetEmbeddingConfig()
	return embedFitting(ctx, cfg, cfg.DocPrefix, text)
}

// EmbedDocument is embedDocument for a package outside core that keeps its own
// index of stored text (an app's catalog of what its records do), so its
// entries are embedded as documents and matched against Embed's queries.
func EmbedDocument(ctx context.Context, text string) ([]float32, error) {
	return embedDocument(ctx, text)
}

// embedDocumentWith is embedDocument against an explicit config.
func embedDocumentWith(ctx context.Context, cfg EmbeddingConfig, text string) ([]float32, error) {
	return embedRaw(ctx, cfg, cfg.DocPrefix+text)
}

// embedCallerKey carries who an embed is on behalf of, for fair queueing.
type embedCallerKey struct{}

// embedCallerLocal is the default: work this instance started for itself.
const embedCallerLocal = "local"

// WithEmbedCaller labels embeds made under ctx, so the scheduler can round-robin
// between them and everyone else. Without a label every embed looks like the
// same caller and fair-share has nothing to be fair between — a peer running
// bulk ingestion would be indistinguishable from the local turn it is delaying.
func WithEmbedCaller(ctx context.Context, caller string) context.Context {
	if caller = strings.TrimSpace(caller); caller == "" {
		return ctx
	}
	return context.WithValue(ctx, embedCallerKey{}, caller)
}

// embedCaller reads the label, defaulting to local.
func embedCaller(ctx context.Context) string {
	if ctx == nil {
		return embedCallerLocal
	}
	if s, ok := ctx.Value(embedCallerKey{}).(string); ok && s != "" {
		return s
	}
	return embedCallerLocal
}

// EmbedWith is Embed (the QUERY side) against an explicitly-provided
// embedding config, so a caller (an SDK consumer, an injected AppCore) can
// supply its own backend without touching the process-global config. SDK
// Phase 1.
func EmbedWith(ctx context.Context, cfg EmbeddingConfig, text string) ([]float32, error) {
	return embedFitting(ctx, cfg, cfg.QueryPrefix, text)
}

// embedFitting embeds prefix+text as one vector, and when the embedder refuses
// it as too large, embeds the start of the text instead. An embedder takes so
// many tokens in one input (llama.cpp: its batch size), and a query, a
// note or a tool's description past that was refused outright: the search
// it was for found nothing, and through a peer it was a 502 the asking
// instance retried unchanged. The start is what such a text is mostly about,
// and sized from the counts in the refusal when it gives them, so one retry
// usually fits; a stored chunk is not cut but split (embedWithSplitFallback),
// since every part of a document has to stay findable.
func embedFitting(ctx context.Context, cfg EmbeddingConfig, prefix, text string) ([]float32, error) {
	v, err := embedRaw(ctx, cfg, prefix+text)
	for tries := 0; err != nil && isEmbedSizeError(err) && tries < 4 && ctx.Err() == nil; tries++ {
		cut := embedFitLength(len(text), err.Error())
		if cut <= 0 || cut >= len(text) {
			break
		}
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		Debug("[embed] %d chars is more than the embedder takes in one input: embedding the first %d", len(text), cut)
		text = text[:cut]
		v, err = embedRaw(ctx, cfg, prefix+text)
	}
	return v, err
}

// embedSizeCountsRE reads the counts a llama.cpp refusal gives: "input (4624
// tokens) is too large ... (current batch size: 2048)".
var embedSizeCountsRE = regexp.MustCompile(`\((\d+) tokens\).*?batch size: (\d+)`)

// embedFitLength is how many characters of a text n characters long to keep
// after the embedder refused it: in proportion to the tokens it allows, with
// room to spare, from the counts in msg; half when it gives none.
func embedFitLength(n int, msg string) int {
	if m := embedSizeCountsRE.FindStringSubmatch(msg); m != nil {
		got, _ := strconv.Atoi(m[1])
		limit, _ := strconv.Atoi(m[2])
		if got > 0 && limit > 0 && limit < got {
			return n * limit / got * 9 / 10
		}
	}
	return n / 2
}

// embedRaw sends text to the embedder exactly as given — no prefix. The one
// path for the two callers that must not mark the text: the peer-serve
// endpoint, which embeds on behalf of another instance that has already
// applied its own prefixes, and the dimension probe.
func embedRaw(ctx context.Context, cfg EmbeddingConfig, text string) ([]float32, error) {
	vecs, err := embedTexts(ctx, cfg, []string{text})
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

// embedTexts embeds several texts in one request (the OpenAI input array),
// exactly as given, and returns a vector for each in order, or an error. One
// request for many is what lets a bulk pass get through an endpoint that
// limits requests, a peer key's per-minute ceiling among them. A backend that
// answers with fewer vectors than it was sent is an error, so a caller can
// fall back to one at a time.
func embedTexts(ctx context.Context, cfg EmbeddingConfig, texts []string) ([][]float32, error) {
	vecs, err := embedTextsVia(ctx, cfg, texts)
	if err == nil {
		vectorEmbedderAnswered() // chunks an outage left without vectors can be repaired now
	}
	return vecs, err
}

// embedTextsVia sends texts to whichever backend cfg names; see embedTexts.
func embedTextsVia(ctx context.Context, cfg EmbeddingConfig, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, fmt.Errorf("nothing to embed")
	}
	chars := 0
	for _, t := range texts {
		chars += len(t)
	}
	if !cfg.Enabled {
		return nil, fmt.Errorf("embeddings disabled")
	}
	if strings.TrimSpace(cfg.Provider) == EmbeddingProviderBuiltin {
		return embedBuiltin(ctx, texts)
	}
	if name, ok := media.ChosenConnection(cfg.Provider); ok {
		return embedThroughService(ctx, cfg, name, texts, chars)
	}
	if strings.HasPrefix(strings.TrimSpace(cfg.Provider), peerProviderPrefix) {
		return embedFromPeer(ctx, cfg, texts, chars)
	}
	return nil, fmt.Errorf("embeddings are not set to a connector or a peer: choose one under Admin > Services > Embeddings")
}

// embedFromPeer embeds through a peer instance that lends embeddings: its
// OpenAI-shaped endpoint (/api/peer/v1/embeddings), with the peer key resolved
// as it is sent. Not queued behind the local model: the peer does the work,
// and schedules it against its own load.
func embedFromPeer(ctx context.Context, cfg EmbeddingConfig, texts []string, chars int) ([][]float32, error) {
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("the peer's embedding endpoint is not known yet")
	}
	// Model is optional: a peer serving a single-model backend names none,
	// and is not sent one it would refuse.
	var payload []byte
	if cfg.Model != "" {
		payload, _ = json.Marshal(struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}{cfg.Model, texts})
	} else {
		payload, _ = json.Marshal(struct {
			Input []string `json:"input"`
		}{texts})
	}

	url := embedEndpointURL(cfg)

	// A peer that said "too many" (its key's per-minute ceiling) is left
	// alone until it said to come back, within this call's own deadline.
	if err := media.WaitPause(ctx, url); err != nil {
		return nil, fmt.Errorf("embed %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	// 60s is the CEILING for a caller that sets no deadline (bulk ingestion).
	// Latency-sensitive callers pass a ctx with their own budget — the request
	// is context-aware, so the shorter of the two wins.
	//
	// Through PeerClientForProvider, so the peer key is the one live when the
	// request is SENT: the Authorization set above carries whatever key was
	// live when this config was read, and reads happen far from sends. The
	// transport replaces it with a credential resolved now and re-exchanges if
	// the peer refuses it.
	client := PeerClientForProvider(cfg.Provider, 60*time.Second)
	started := time.Now()
	resp, err := client.Do(req)
	elapsed := time.Since(started)
	// A blocking call on the turn's critical path has to be visible. This one
	// logged NOTHING, so 45 seconds of a 50-second turn appeared in the log as
	// a silent gap between two unrelated lines, and finding it took reading the
	// source to work out what could even live there. Slow embeds warn without
	// DEBUG on, because that is the case an operator needs to see.
	if elapsed > embedSlowWarn {
		Log("[embed] SLOW %s in %s (peer endpoint=%s, %d chars): an embed on a turn's critical path delays the whole message",
			embedOutcome(err, resp), elapsed.Round(time.Millisecond), url, chars)
	} else {
		Debug("[embed] %s in %s (endpoint=%s, %d input(s), %d chars)", embedOutcome(err, resp), elapsed.Round(time.Millisecond), url, len(texts), chars)
	}
	if err != nil {
		return nil, fmt.Errorf("embed request failed (%s): %w", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusTooManyRequests {
		media.NotePause(url, resp.Header.Get("Retry-After"))
	}
	if resp.StatusCode != 200 {
		// Include the URL and response body in the error so the
		// operator can see at a glance whether the request even
		// reached the intended endpoint, or accidentally landed on
		// a different HTTP server (e.g., gohort itself, a proxy).
		bodySnip := strings.TrimSpace(string(body))
		bodySnip = textutil.Clip(bodySnip, 160)
		return nil, fmt.Errorf("embed HTTP %d from %s: %s", resp.StatusCode, url, bodySnip)
	}

	// Ollama returns {"embeddings": [[float, float, ...]], "model": "..."}.
	// Older versions returned {"embedding": [...]}. OpenAI-compatible
	// servers (llama.cpp, etc.) return {"data": [{"embedding": [...]}]}.
	// Handle all three.
	type openAIItem struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	}
	var out struct {
		Embeddings [][]float32  `json:"embeddings"`
		Embedding  []float32    `json:"embedding"`
		Data       []openAIItem `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("embed response parse: %w", err)
	}
	var vecs [][]float32
	switch {
	case len(out.Data) > 0:
		// Placed by index: the index is what says which input a vector is for.
		vecs = make([][]float32, len(texts))
		for i, d := range out.Data {
			at := d.Index
			if at < 0 || at >= len(texts) || vecs[at] != nil {
				at = i
			}
			if at < len(vecs) {
				vecs[at] = d.Embedding
			}
		}
	case len(out.Embeddings) > 0:
		vecs = out.Embeddings
	case len(out.Embedding) > 0:
		vecs = [][]float32{out.Embedding}
	}
	if len(vecs) != len(texts) {
		return nil, fmt.Errorf("embed response had %d vector(s) for %d input(s)", len(vecs), len(texts))
	}
	for _, v := range vecs {
		if len(v) == 0 {
			return nil, fmt.Errorf("embed response had no vector")
		}
	}
	return vecs, nil
}

// embedThroughService is embedTexts for a service connector, logged the same
// way, slow or not. A service's limits and health are the service's: its
// transport waits out a "too many requests" itself.
func embedThroughService(ctx context.Context, cfg EmbeddingConfig, name string, texts []string, chars int) ([][]float32, error) {
	if media.EmbedService == nil {
		return nil, fmt.Errorf("embeddings are set to the service %q, and services are not available here", name)
	}
	// A connector on this machine or its network is usually served by the
	// SAME process as the worker model (Ollama, llama.cpp), so it queues
	// behind the local model scheduler, the one chat completions use: an
	// unscheduled embed competes with chat for exactly the resource the queue
	// exists to protect. A hosted service does its own work and is not queued.
	local := embedderIsLocal(name)
	if local {
		release, err := AcquireEmbedSlot(ctx, embedCaller(ctx))
		if err != nil {
			return nil, fmt.Errorf("embed queue: %w", err)
		}
		defer release()
	}
	started := time.Now()
	vecs, err := media.EmbedService(ctx, name, cfg.Model, texts)
	if elapsed := time.Since(started); elapsed > embedSlowWarn {
		// The likeliest cause, named: a bare duration sends the reader back to
		// guessing.
		cause := "the service is slow to answer"
		if local {
			cause = "check whether this connector's server shares a server with the worker model"
		}
		Log("[embed] SLOW through service %s in %s (%d chars): an embed on a turn's critical path delays the whole message; %s",
			name, elapsed.Round(time.Millisecond), chars, cause)
	} else {
		Debug("[embed] through service %s in %s (%d input(s), %d chars)", name, elapsed.Round(time.Millisecond), len(texts), chars)
	}
	if err != nil {
		return nil, fmt.Errorf("embed through service %s: %w", name, err)
	}
	if len(vecs) != len(texts) {
		return nil, fmt.Errorf("embed through service %s: %d vector(s) for %d input(s)", name, len(vecs), len(texts))
	}
	for _, v := range vecs {
		if len(v) == 0 {
			return nil, fmt.Errorf("embed through service %s: a vector came back empty", name)
		}
	}
	return vecs, nil
}

// embedServiceAddress is the address of the service connector named name,
// or "" when it cannot be read.
func embedServiceAddress(name string) string {
	if media.ServiceAddress == nil {
		return ""
	}
	return media.ServiceAddress(name)
}

// embedderIsLocal reports whether the service connector named name reaches
// this machine or its network: judged by its address, as a local model
// server's privacy is, and not local when it cannot be read.
func embedderIsLocal(name string) bool {
	addr := embedServiceAddress(name)
	if addr == "" {
		return false
	}
	local, _ := ProviderLooksPrivate("llama.cpp", addr)
	return local
}

// embedPauseAddress is where cfg's embeds go, as its pause is kept
// (core/media): the service connector's address, or the peer's endpoint.
func embedPauseAddress(cfg EmbeddingConfig) string {
	if name, ok := media.ChosenConnection(cfg.Provider); ok {
		return embedServiceAddress(name)
	}
	return embedEndpointURL(cfg)
}

// embedEndpointURL is the URL a peer's embeds are posted to.
func embedEndpointURL(cfg EmbeddingConfig) string {
	return strings.TrimRight(cfg.Endpoint, "/") + "/embeddings"
}

// Cosine returns the cosine similarity between two vectors. Returns 0
// for mismatched dimensions or zero vectors — safe default for ranking
// without blowing up the search loop.
func Cosine(a, b []float32) float32 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i, v := range a {
		va := float64(v)
		vb := float64(b[i])
		dot += va * vb
		na += va * va
		nb += vb * vb
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return float32(dot / (math.Sqrt(na) * math.Sqrt(nb)))
}

// --- the built-in embedder ----------------------------------------------------

// EmbeddingProviderBuiltin is the Provider of the embedder that runs inside
// this process (core/staticembed): no connector, no peer, no GPU. It is what
// an instance that never chose one embeds with.
const EmbeddingProviderBuiltin = "builtin"

// BuiltinEmbeddingConfig is the config that embeds with the built-in
// embedder. It takes no prefixes: the model is symmetric, a question and a
// passage embedded alike.
func BuiltinEmbeddingConfig() EmbeddingConfig {
	return EmbeddingConfig{Enabled: true, Provider: EmbeddingProviderBuiltin,
		Endpoint: EmbeddingProviderBuiltin, Model: staticembed.Name}
}

// builtinEmbedKey is the maintenance pass that downloads the built-in
// embedder's model, listed under Admin > Embeddings.
const builtinEmbedKey = "builtin_embedder_download"

// builtinRetryAfter is how long after a failed download or load the next
// embed waits before trying again on its own, so an outage does not start a
// 130 MB download on every embed. Run, on the page, tries again at once.
const builtinRetryAfter = 5 * time.Minute

var builtinEmbed struct {
	mu       sync.Mutex
	dir      string
	model    *staticembed.Model
	err      error     // why the last download or load failed
	failedAt time.Time // when
}

// SetBuiltinEmbedderDir sets the folder models are kept in (<data
// dir>/models); the built-in embedder's is the folder in it named for the
// model. Called from config.go.
func SetBuiltinEmbedderDir(models string) {
	builtinEmbed.mu.Lock()
	builtinEmbed.dir = filepath.Join(models, staticembed.Name)
	builtinEmbed.mu.Unlock()
}

func builtinEmbedderDir() string {
	builtinEmbed.mu.Lock()
	defer builtinEmbed.mu.Unlock()
	if builtinEmbed.dir != "" {
		return builtinEmbed.dir
	}
	return filepath.Join(os.TempDir(), "gohort-models", staticembed.Name)
}

// BuiltinEmbedderReady reports whether the built-in embedder's model is
// loaded, so an embed through it would answer now.
func BuiltinEmbedderReady() bool {
	builtinEmbed.mu.Lock()
	defer builtinEmbed.mu.Unlock()
	return builtinEmbed.model != nil
}

// builtinEmbedderModel is the loaded model, loading it from disk the first
// time. When it is not on disk yet it starts the download (once; an embed
// arriving meanwhile is told it is downloading) and says so.
func builtinEmbedderModel() (*staticembed.Model, error) {
	builtinEmbed.mu.Lock()
	if m := builtinEmbed.model; m != nil {
		builtinEmbed.mu.Unlock()
		return m, nil
	}
	if builtinEmbed.err != nil && time.Since(builtinEmbed.failedAt) < builtinRetryAfter {
		err := builtinEmbed.err
		builtinEmbed.mu.Unlock()
		return nil, fmt.Errorf("the built-in embedder is not ready: %w (Run under Admin > Embeddings tries again)", err)
	}
	dir := builtinEmbed.dir
	builtinEmbed.mu.Unlock()
	if dir == "" {
		dir = builtinEmbedderDir()
	}
	if !staticembed.Present(dir) {
		startBuiltinEmbedderDownload()
		return nil, fmt.Errorf("the built-in embedder is downloading its model (%s, once): progress is under Admin > Embeddings", HumanSize(staticembed.TotalBytes()))
	}
	return loadBuiltinEmbedder(dir)
}

// loadBuiltinEmbedder loads the model from dir and keeps it, or keeps why it
// could not.
func loadBuiltinEmbedder(dir string) (*staticembed.Model, error) {
	builtinEmbed.mu.Lock()
	defer builtinEmbed.mu.Unlock()
	if builtinEmbed.model != nil {
		return builtinEmbed.model, nil
	}
	started := time.Now()
	m, err := staticembed.Load(dir)
	if err != nil {
		builtinEmbed.err, builtinEmbed.failedAt = err, time.Now()
		Log("[embed] the built-in embedder did not load from %s: %v", dir, err)
		return nil, err
	}
	builtinEmbed.model, builtinEmbed.err = m, nil
	Log("[embed] built-in embedder %s loaded in %s", staticembed.Name, time.Since(started).Round(time.Millisecond))
	return m, nil
}

// startBuiltinEmbedderDownload runs the download pass in the background,
// joining one already running. Never from a test against the real source: a
// test points staticembed.Source at its own server first.
var startBuiltinEmbedderDownload = func() {
	if testing.Testing() && staticembed.Source == staticembed.DefaultSource {
		return
	}
	go RunMaintenanceFunc(AppContext(), builtinEmbedKey) // stopped by shutdown, not by any request
}

// embedBuiltin is embedTexts for the built-in embedder: in this process, on
// the CPU, at well under a millisecond a text, so nothing is queued.
func embedBuiltin(ctx context.Context, texts []string) ([][]float32, error) {
	m, err := builtinEmbedderModel()
	if err != nil {
		return nil, err
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		if i%64 == 0 && ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		out[i] = m.Embed(t)
	}
	return out, nil
}

// runBuiltinEmbedderDownload is the download pass: what the model is missing
// is fetched and checked, with how far along on a two-second tick, then the
// model is loaded. Files already here that fail their check are deleted and
// fetched again, once. When the built-in is what embeds, the vector repair
// runs after, to embed what was stored while it was downloading.
func runBuiltinEmbedderDownload(ctx context.Context) int {
	dir := builtinEmbedderDir()
	builtinEmbed.mu.Lock()
	builtinEmbed.err = nil // Run is a retry now, whatever failed before
	builtinEmbed.mu.Unlock()
	if staticembed.Present(dir) {
		if _, err := loadBuiltinEmbedder(dir); err != nil {
			Log("[embed] the built-in embedder's files did not pass their check, downloading them again: %v", err)
			if err := staticembed.Remove(dir); err != nil {
				ReportMaintenanceFailure(ctx, "the files here did not pass their check and could not be removed: "+err.Error())
				return 0
			}
		}
	}
	started := time.Now()
	fetched := false
	if !staticembed.Present(dir) {
		fetched = true
		ReportMaintenanceProgress(ctx, fmt.Sprintf("Downloading %s: starting", staticembed.Name))
		var last time.Time
		err := staticembed.Fetch(ctx, dir, func(done, total int64) {
			if time.Since(last) < 2*time.Second {
				return
			}
			last = time.Now()
			ReportMaintenanceProgress(ctx, fmt.Sprintf("Downloading %s: %s of %s - %ds",
				staticembed.Name, HumanSize(done), HumanSize(total), int(time.Since(started).Seconds())))
		})
		if err != nil {
			builtinEmbed.mu.Lock()
			builtinEmbed.err, builtinEmbed.failedAt = err, time.Now()
			builtinEmbed.mu.Unlock()
			Log("[embed] downloading the built-in embedder failed: %v", err)
			ReportMaintenanceFailure(ctx, "the download did not finish: "+err.Error())
			return 0
		}
	}
	ReportMaintenanceProgress(ctx, "Checking and loading the model")
	builtinEmbed.mu.Lock()
	builtinEmbed.err = nil
	builtinEmbed.mu.Unlock()
	if _, err := loadBuiltinEmbedder(dir); err != nil {
		ReportMaintenanceFailure(ctx, "the model did not load: "+err.Error())
		return 0
	}
	took := time.Since(started).Round(time.Second)
	if fetched {
		ReportMaintenanceOutcome(ctx, fmt.Sprintf("downloaded %s (%s), checked and loaded in %s", staticembed.Name, HumanSize(staticembed.TotalBytes()), took))
	} else {
		ReportMaintenanceOutcome(ctx, fmt.Sprintf("%s is here and loaded; nothing to download", staticembed.Name))
	}
	if cfg := GetEmbeddingConfig(); cfg.Enabled && cfg.Provider == EmbeddingProviderBuiltin && TuneBool(TunableVectorUpkeep) {
		startVectorUpkeep("the built-in embedder is ready")
	}
	return 1
}

func init() {
	RegisterMaintenanceFunc("Embeddings", builtinEmbedKey, "Download the built-in embedder",
		fmt.Sprintf("Downloads the model the Built-in choice embeds with (%s, %s) from Hugging Face, once, and checks it. "+
			"It runs on its own when Built-in is chosen; run it again if it failed. "+
			"On a machine that cannot reach Hugging Face, copy model.safetensors and tokenizer.json from that model's page into the data folder's models/%s folder instead.",
			staticembed.Name, HumanSize(staticembed.TotalBytes()), staticembed.Name),
		runBuiltinEmbedderDownload)
}
