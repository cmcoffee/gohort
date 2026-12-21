package decide

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/service"
)

// ConfigTable is where Models > System One (apps/admin) keeps what answers
// gohort's decisions: "provider" is one of the Provider choices, a service
// connector's name, or "" when System One is off.
const ConfigTable = "system_one_config"

// The models System One can be answered by, beside a connection.
const (
	ProviderJudge  = "judge"
	ProviderWorker = "worker"
	ProviderLead   = "lead"
	// ProviderServer is a decision server: a server asked through its
	// /v1/systemone only, at the address and model kept beside the choice
	// (ServerConfig). vLLM, llama.cpp and Ollama serve the same System One
	// API, so which one it is (ServerKind) changes only how it is named.
	ProviderServer = "server"
)

// The decision server's address and served model, in ConfigTable. Its key is
// kept there as a model tier's is (LLMProviderConfig.SaveKey), bound to the
// address it was given for.
const (
	ServerEndpointKey = "server_endpoint"
	ServerModelKey    = "server_model"
	// ServerKindKey is which server it is: "vllm" (or never set),
	// "llama.cpp" or "ollama".
	ServerKindKey = "server_kind"
)

// ServerKind is which server the decision server is: "vllm" when never set,
// as every one was before llama.cpp and Ollama were offered.
func ServerKind() string {
	var k string
	if RootDB != nil {
		RootDB.Get(ConfigTable, ServerKindKey, &k)
	}
	if k = strings.TrimSpace(k); k == "" {
		return "vllm"
	}
	return k
}

// ServerConfig is the decision server as kept: vLLM at its address, with its
// served model and its key (when one was given for that address).
func ServerConfig() (LLMProviderConfig, error) {
	cfg := LLMProviderConfig{Provider: "vllm", SeparateServer: true}
	if RootDB == nil {
		return cfg, nil
	}
	RootDB.Get(ConfigTable, ServerEndpointKey, &cfg.Endpoint)
	RootDB.Get(ConfigTable, ServerModelKey, &cfg.Model)
	cfg.Endpoint, cfg.Model = strings.TrimSpace(cfg.Endpoint), strings.TrimSpace(cfg.Model)
	return cfg, cfg.LoadKey(RootDB, ConfigTable)
}

// ServerLLM is a decision server for cfg: asked through its /v1/systemone
// only (NativeOnly), never sent a chat.
func ServerLLM(cfg LLMProviderConfig) (LLM, error) {
	if strings.TrimSpace(cfg.Endpoint) == "" {
		return nil, fmt.Errorf("no server address is set")
	}
	cfg.Provider, cfg.SeparateServer = "vllm", true
	m, err := NewLLMFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	return NativeOnly(m), nil
}

// server is the kept decision server's client, built once for what is kept
// and again when that changes.
var server struct {
	sync.Mutex
	of  string
	llm LLM
	err error
}

// serverModel is the decision server as kept, or nil (with why) when none is
// set or it cannot be built.
func serverModel() (LLM, error) {
	cfg, err := ServerConfig()
	if err != nil {
		return nil, fmt.Errorf("the vLLM server's key: %w", err)
	}
	of := cfg.Endpoint + "\x00" + cfg.Model + "\x00" + cfg.APIKey
	server.Lock()
	defer server.Unlock()
	if server.of != of || (server.llm == nil && server.err == nil) {
		server.of = of
		server.llm, server.err = ServerLLM(cfg)
	}
	return server.llm, server.err
}

// Chosen is what Models > System One has chosen: a provider, a connection,
// or "" (off).
func Chosen() string {
	var p string
	if RootDB != nil {
		RootDB.Get(ConfigTable, "provider", &p)
	}
	return strings.TrimSpace(p)
}

// Model is what answers decisions: Models > System One's choice, or nil
// when it is off, its choice cannot answer (For), or it is resting after a
// failure (Rest).
func Model() LLM {
	if _, _, resting := Resting(); resting {
		return nil
	}
	return For(Chosen())
}

// restFor is how long System One is passed over after a failed answer: a
// server that is down fails every ask, and one that hangs held each check
// for its whole timeout before it went on.
const restFor = 3 * time.Minute

var rest struct {
	sync.Mutex
	until time.Time
	why   string
}

// Rest sets System One aside for restFor after err, an answer that failed
// (an error, or no answer in time), with one warning for the whole rest.
// A stop from the caller is not a failure of System One's. Nor is an input
// longer than its server takes: that one check asks its full question, as
// every caller does on an error, and the next, shorter one is still
// answered. Resting on it would send every check to the worker for three
// minutes over one long tool result.
func Rest(err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	if IsContextExceededError(err) {
		Debug("[decide] System One refused an input as longer than it takes (%v): that check asks its full question; System One stays in use", err)
		return
	}
	rest.Lock()
	already := time.Now().Before(rest.until)
	if !already {
		rest.until, rest.why = time.Now().Add(restFor), err.Error()
	}
	rest.Unlock()
	if !already {
		Warn("[decide] System One failed (%v): checks skip it for %s", err, restFor)
	}
}

// Resting reports whether System One is set aside after a failure, until
// when, and why.
func Resting() (until time.Time, why string, resting bool) {
	rest.Lock()
	defer rest.Unlock()
	return rest.until, rest.why, time.Now().Before(rest.until)
}

// For is what provider answers decisions with, or nil: off, a model that is
// not set, a connection that gives no decisions, or one that may not be used
// because what it sends would leave this deployment (Privacy).
func For(provider string) LLM {
	p := strings.TrimSpace(provider)
	if p == "" {
		return nil
	}
	if ok, _, _ := Privacy(p); !ok {
		return nil
	}
	var m LLM
	switch p {
	case ProviderJudge:
		m = JudgeLLM()
	case ProviderServer:
		if s, err := serverModel(); err == nil {
			return s
		}
		return nil
	case ProviderWorker:
		m = SharedWorkerLLM()
	case ProviderLead:
		m = SharedLeadLLM()
	default:
		if c, ok := GetConnector(RootDB, p); ok && service.Provides(c, service.DecideChoice) {
			return connection{name: p}
		}
	}
	return m
}

// Identity is what a choice is: the model or connection behind it, so a
// result kept for one (a status, the judge map) is known to be stale when
// the choice now means something else.
func Identity(choice string) string {
	switch choice {
	case "":
		return ""
	case ProviderJudge:
		live, _, _ := LiveJudgeLLM()
		return "judge:" + live
	case ProviderWorker:
		return "worker:" + tierIdentity(LLMTable)
	case ProviderLead:
		return "lead:" + tierIdentity(LeadLLMTable)
	case ProviderServer:
		cfg, _ := ServerConfig()
		id := "server:" + cfg.Endpoint + "|" + cfg.Model
		// vLLM's identity is as it was before the kinds, so its findings
		// and mappings stand.
		if k := ServerKind(); k != "vllm" {
			id = "server:" + k + ":" + cfg.Endpoint + "|" + cfg.Model
		}
		if cfg.Endpoint != "" {
			if w := servedWeights(cfg.Endpoint, cfg.Model, cfg.APIKey); w != "" {
				id += "|" + w
			}
		}
		return id
	}
	return "connection:" + choice + "@" + service.Address(choice)
}

// tierIdentity is a model tier's provider, address and model, as stored,
// and for a local server the weights it actually serves under that name
// (served.go): a swap behind the same served name is a new model.
func tierIdentity(table string) string {
	var p, e, m, key string
	if AuthDB != nil {
		if db := AuthDB(); db != nil {
			db.Get(table, "provider", &p)
			db.Get(table, "endpoint", &e)
			db.Get(table, "model", &m)
			db.Get(table, "api_key", &key)
		}
	}
	id := p + "|" + e + "|" + m
	if servedLocal(p) && e != "" {
		if w := servedWeights(e, m, key); w != "" {
			id += "|" + w
		}
	}
	return id
}

// Privacy is whether provider may answer decisions (ok), and whether it is
// private in its own right (own) rather than allowed by the deployment's
// declaration that every model is (Admin > Models), with why. A decision
// sees what gohort's checks see, messages and replies, so a model or
// connection that sends them to a third party is refused unless the
// operator has said everything stays under their control.
func Privacy(provider string) (ok, own bool, why string) {
	switch provider {
	case ProviderJudge:
		own, why = true, "the Offload model, which is local or a peer's"
	case ProviderServer:
		if cfg, _ := ServerConfig(); cfg.Endpoint == "" {
			own, why = false, "no address is set for it"
		} else {
			own, why = ProviderLooksPrivate("vllm", cfg.Endpoint)
		}
	case ProviderWorker, ProviderLead:
		tier := "Worker"
		if provider == ProviderLead {
			tier = "Lead"
		}
		_, verdicts := RecommendAllLLMsPrivate()
		for _, v := range verdicts {
			if v.Tier == tier {
				own, why = v.Private, v.Reason
			}
		}
	default:
		// An address that cannot be read is not a local default: it is
		// unknown, and unknown is not private.
		if addr := service.Address(provider); addr == "" {
			own, why = false, "its address could not be read"
		} else {
			own, why = ProviderLooksPrivate("vllm", addr)
		}
	}
	if !own && AllLLMsPrivate() {
		return true, false, why + "; allowed because every model is declared private"
	}
	return own, own, why
}

// NativeOnly is m asked only through its server's /v1/systemone: a model
// that reads a prompt and never writes (a decision model on vLLM), the
// decision server. A decision it cannot answer that way fails, where any
// other model's would be read from a chat reply's first token instead, and a
// chat sent to it is refused here: a decision model answers one with noise.
func NativeOnly(m LLM) LLM { return nativeOnly{m} }

type nativeOnly struct{ m LLM }

func (n nativeOnly) Chat(context.Context, []Message, ...ChatOption) (*Response, error) {
	return nil, errDecidesOnly
}

func (n nativeOnly) ChatStream(context.Context, []Message, StreamHandler, ...ChatOption) (*Response, error) {
	return nil, errDecidesOnly
}

// SystemOne is the model's own, through whatever wraps it.
func (n nativeOnly) SystemOne(ctx context.Context, req map[string]any) (int, []byte, error) {
	so, ok := n.m.(systemOner)
	if !ok {
		return 0, nil, nil
	}
	return so.SystemOne(ctx, req)
}

var errDecidesOnly = fmt.Errorf("this model answers System One decisions only")

// ownPromptRefusal is what vLLM says, refusing a System One ask with
// instructions beside the question, of a model that reads its checkpoint's
// own prompt: a decision model ("this model reads the checkpoint's own
// prompt, so it takes no instructions or chat_template_kwargs").
const ownPromptRefusal = "own prompt"

// readsOwnPrompt reports a System One reply that is that refusal.
func readsOwnPrompt(status int, body []byte) bool {
	return status == 400 && strings.Contains(strings.ToLower(string(body)), ownPromptRefusal)
}

// ReadsOwnPrompt reports whether m is a decision model: one that reads a
// prompt and never writes, answering /v1/systemone and nothing else of use.
// It is asked one decision with instructions beside the question, which such
// a model refuses before reading anything; any other model on vLLM answers
// it. A model with no /v1/systemone is not one.
func ReadsOwnPrompt(ctx context.Context, m LLM) bool {
	so, ok := m.(systemOner)
	if !ok {
		return false
	}
	status, body, err := so.SystemOne(ctx, map[string]any{
		"instructions": "Answer the question.",
		"state":        "The sky is clear and blue today.",
		"questions":    json.RawMessage(`{"d":{"type":"choice","instructions":"What colour is the sky?","criteria":{"o00":"blue","o01":"green"}}}`),
	})
	return err == nil && readsOwnPrompt(status, body)
}

// DecidesOnlyNote is why a decision model set as the Offload model is not
// used, as its card and System Status say it.
const DecidesOnlyNote = "it answers System One decisions only, so it is not used as the Offload model: set it under Models > System One, Answered by: vLLM"

// SetAsideDecisionOnlyJudge takes judge, just installed as the Offload model
// as live, out of use when it is a decision model: the Offload model is a
// chat model, and a decision model answers a chat with noise. Its checks run
// on the worker, and the card says why. A judge replaced meanwhile is left
// alone.
func SetAsideDecisionOnlyJudge(ctx context.Context, judge LLM, live string) bool {
	if judge == nil || !ReadsOwnPrompt(ctx, judge) {
		return false
	}
	if now, _, _ := LiveJudgeLLM(); now != live {
		return false
	}
	SetSharedJudgeLLM(nil, false, "", DecidesOnlyNote)
	Warn("[llm] the Offload model (%s): %s", live, DecidesOnlyNote)
	return true
}

// connection is a service connector answering decisions (decide.choice): a
// System One server that is not one of gohort's models. It answers nothing
// else.
type connection struct{ name string }

func (c connection) Chat(context.Context, []Message, ...ChatOption) (*Response, error) {
	return nil, fmt.Errorf("%s answers System One decisions only", c.name)
}

func (c connection) ChatStream(context.Context, []Message, StreamHandler, ...ChatOption) (*Response, error) {
	return nil, fmt.Errorf("%s answers System One decisions only", c.name)
}

// choose asks the connection with the options in order (order[k] is the
// option shown at label k) and returns each option's probability, in
// Question.Options order, and the label mass. The options are keyed by where
// they are shown, so their order survives a template that writes them as an
// object.
func (c connection) choose(ctx context.Context, q Question, order []int) ([]float64, float64, error) {
	crit := map[string]any{}
	for k, i := range order {
		crit[fmt.Sprintf("o%02d", k)] = q.Options[i]
	}
	res, err := service.Call(ctx, nil, c.name, service.DecideChoice, map[string]any{
		"instructions": strings.TrimSpace(q.System),
		"state":        strings.TrimSpace(q.State),
		"ask":          strings.TrimSpace(q.Ask),
		"criteria":     crit,
	})
	if err != nil {
		return nil, 0, err
	}
	p, err := service.Probabilities(res)
	if err != nil {
		return nil, 0, err
	}
	probs := make([]float64, len(q.Options))
	for k, i := range order {
		probs[i] = p[fmt.Sprintf("o%02d", k)]
	}
	mass, _ := strconv.ParseFloat(strings.TrimSpace(res["label_mass"].Text), 64)
	return probs, mass, nil
}
