package decide

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// privateWorld gives the test its own stores and models, put back after.
func privateWorld(t *testing.T) Database {
	t.Helper()
	root, auth := RootDB, AuthDB
	worker, lead := SharedWorkerLLM(), SharedLeadLLM()
	RootDB = &DBase{Store: kvlite.MemStore()}
	adb := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return adb }
	clearRest()
	t.Cleanup(func() {
		RootDB, AuthDB = root, auth
		SetSharedLLMs(worker, lead)
		SetSharedJudgeLLM(nil, false, "", "")
		clearRest()
	})
	return adb
}

// clearRest ends a rest a test's deliberate failure began.
func clearRest() {
	rest.Lock()
	rest.until, rest.why = time.Time{}, ""
	rest.Unlock()
}

// systemOneConnector saves a connector giving decisions at base, the shape
// the vLLM System One template installs.
func systemOneConnector(t *testing.T, name, base string) {
	t.Helper()
	spec := `{"provider":{"transport":"http","base_url":"` + base + `","auth":{"none":true},
		"operations":{"decide":{"method":"POST","path":"/systemone","body":{"model":"{model}","instructions":"{instructions}","state":"{state}",
		"questions":{"d":{"type":"choice","instructions":"{ask}","criteria":"{criteria}"}}}}}},
		"provides":[{"capability":"decide.choice","steps":[{"call":"decide"}],
		"output":{"probabilities":{"path":"answers.d.probabilities","as":"json"},"label_mass":{"path":"diagnostics.d.label_mass"}},
		"defaults":{"model":"judge"}}]}`
	if err := SaveConnector(RootDB, Connector{Name: name, Kind: "service", Spec: json.RawMessage(spec)}); err != nil {
		t.Fatal(err)
	}
}

// A connection answers decisions with the options keyed by where they are
// shown, so the reversed second ask means what it says even through a
// template that writes them as an object: a server that always answers the
// option shown first has no lean left, both ways. It is chosen by its name
// and answers nothing but decisions.
func TestAConnectionAnswersByPosition(t *testing.T) {
	privateWorld(t)
	var mu sync.Mutex
	var crits []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req map[string]any
		json.Unmarshal(b, &req)
		q := req["questions"].(map[string]any)["d"].(map[string]any)
		mu.Lock()
		crits = append(crits, q["criteria"].(map[string]any))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"answers":{"d":{"probabilities":{"o00":0.8,"o01":0.2}}},"diagnostics":{"d":{"label_mass":0.9}}}`))
	}))
	defer srv.Close()
	systemOneConnector(t, "local-system-one", srv.URL+"/v1")
	if Model() != nil {
		t.Fatal("System One answers while off")
	}
	RootDB.Set(ConfigTable, "provider", "local-system-one")
	m := Model()
	if m == nil {
		t.Fatal("a private connection that gives decisions does not answer them")
	}
	if _, err := m.Chat(context.Background(), nil); err == nil {
		t.Error("a System One connection answered a chat")
	}
	a, err := Ask(context.Background(), m, Question{Ask: "Take it up?", Options: []string{"yes", "no"}, Both: true})
	if err != nil || !a.OK || !a.Native || len(crits) != 2 {
		t.Fatalf("the decision: %+v %v after %d asks", a, err, len(crits))
	}
	if crits[0]["o00"] != "yes" || crits[0]["o01"] != "no" || crits[1]["o00"] != "no" || crits[1]["o01"] != "yes" {
		t.Errorf("the options were not keyed by where they are shown: %v", crits)
	}
	if math.Abs(a.Probs[0]-0.5) > 1e-9 || a.Confidence > 1e-9 || math.Abs(a.LabelMass-0.9) > 1e-9 {
		t.Errorf("a server answering whatever is shown first read as %v, confidence %v, mass %v", a.Probs, a.Confidence, a.LabelMass)
	}
}

// Private first: a hosted Lead, or a connection on a public address or one
// whose address cannot be read, does not answer decisions; once every model
// is declared private it does, and says it is allowed rather than private.
// A local worker is private in its own right.
func TestOnlyAPrivateChoiceAnswersDecisions(t *testing.T) {
	adb := privateWorld(t)
	adb.Set(LLMTable, "provider", "llama.cpp")
	adb.Set(LLMTable, "endpoint", "http://127.0.0.1:8080")
	adb.Set(LeadLLMTable, "provider", "anthropic")
	worker, lead := &FakeLLM{}, &FakeLLM{}
	SetSharedLLMs(worker, lead)
	systemOneConnector(t, "far-away", "http://203.0.113.5/v1")
	if ok, own, why := Privacy(ProviderWorker); !ok || !own || For(ProviderWorker) == nil {
		t.Errorf("a local worker: ok %v own %v (%s)", ok, own, why)
	}
	for _, p := range []string{ProviderLead, "far-away", "no-such-connection"} {
		if ok, _, why := Privacy(p); ok || For(p) != nil {
			t.Errorf("%s answers decisions while not private (%s)", p, why)
		}
	}
	SetAllLLMsPrivate(true)
	for _, p := range []string{ProviderLead, "far-away"} {
		ok, own, why := Privacy(p)
		if !ok || own || For(p) == nil || !strings.Contains(why, "every model is declared private") {
			t.Errorf("%s with every model declared private: ok %v own %v (%s)", p, ok, own, why)
		}
	}
	if For("no-such-connection") != nil {
		t.Error("a connection that does not exist answers decisions")
	}
}

// An input longer than System One's server takes is that one check's
// problem: it asks its full question, and System One stays in use for the
// next. Any other failure still sets it aside, so a broken server is not
// asked again and again.
func TestAnOverLongInputDoesNotSetSystemOneAside(t *testing.T) {
	clearRest()
	t.Cleanup(clearRest)
	Rest(fmt.Errorf("the server's System One answered HTTP 400: This model's maximum context length is 16384 tokens. However, you requested 20311 tokens"))
	if _, _, resting := Resting(); resting {
		t.Fatal("an over-long input set System One aside")
	}
	Rest(fmt.Errorf("the server's System One answered HTTP 500: internal error"))
	if _, why, resting := Resting(); !resting || !strings.Contains(why, "HTTP 500") {
		t.Errorf("a server failure did not set it aside (%q)", why)
	}
}

// decisionServer is a vLLM server running a decision model: its
// /v1/systemone refuses instructions beside the question and answers
// without them, its /v1/models lists what it serves, and a chat is counted.
func decisionServer(t *testing.T) (*httptest.Server, *int) {
	t.Helper()
	var mu sync.Mutex
	chats := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			w.Write([]byte(`{"data":[{"id":"decision","root":"/models/Decision-8B"}]}`))
		case strings.HasSuffix(r.URL.Path, "/systemone"):
			var req map[string]any
			json.NewDecoder(r.Body).Decode(&req)
			if _, ok := req["instructions"]; ok {
				w.WriteHeader(400)
				w.Write([]byte(`{"error":{"message":"this model reads the checkpoint's own prompt, so it takes no instructions or chat_template_kwargs","code":400}}`))
				return
			}
			w.Write([]byte(`{"answers":{"d":{"probabilities":{"o00":0.99,"o01":0.01}}},"diagnostics":{"d":{"label_mass":1}}}`))
		default:
			mu.Lock()
			chats++
			mu.Unlock()
			http.Error(w, "no", 500)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &chats
}

// A decision server is answered by what is kept beside the choice: its
// address and model, asked through /v1/systemone only, never a chat. What it
// is says the address, the model and the weights served; whether it may be
// used is where its address is.
func TestADecisionServerIsAskedAtItsKeptAddress(t *testing.T) {
	privateWorld(t)
	srv, chats := decisionServer(t)
	if For(ProviderServer) != nil {
		t.Fatal("a decision server with no address answers")
	}
	if ok, _, why := Privacy(ProviderServer); ok {
		t.Errorf("a decision server with no address may be used (%s)", why)
	}
	RootDB.Set(ConfigTable, ServerEndpointKey, srv.URL+"/v1")
	RootDB.Set(ConfigTable, ServerModelKey, "decision")
	m := For(ProviderServer)
	if _, ok := m.(nativeOnly); !ok {
		t.Fatalf("For gave %T, want it asked natively only", m)
	}
	a, err := Ask(context.Background(), m, Question{System: "You check colours.", State: "The sky is blue.", Ask: "What colour?", Options: []string{"blue", "green"}, Both: true})
	if err != nil || !a.OK || !a.Native || a.Choice != 0 || *chats != 0 {
		t.Errorf("the decision: %+v %v, %d chat(s)", a, err, *chats)
	}
	if id := Identity(ProviderServer); id != "server:"+srv.URL+"/v1|decision|/models/Decision-8B" {
		t.Errorf("identity %q", id)
	}
	if ok, own, _ := Privacy(ProviderServer); !ok || !own {
		t.Error("a decision server on this machine may not be used")
	}
	RootDB.Set(ConfigTable, ServerEndpointKey, "http://203.0.113.5/v1")
	if ok, _, _ := Privacy(ProviderServer); ok {
		t.Error("a decision server at a public address may be used")
	}
	if For(ProviderServer) != nil {
		t.Error("a decision server at a public address answers")
	}
}

// A decision model is found by the question it refuses; a chat model on
// vLLM answers it, and a server with no /v1/systemone is not one.
func TestADecisionModelIsFoundByWhatItRefuses(t *testing.T) {
	srv, chats := decisionServer(t)
	m, _ := NewLLMFromConfig(LLMProviderConfig{Provider: "vllm", Model: "decision", Endpoint: srv.URL + "/v1", SeparateServer: true})
	if !ReadsOwnPrompt(context.Background(), m) {
		t.Error("a decision model was not found")
	}
	if *chats != 0 {
		t.Errorf("finding it sent %d chat(s)", *chats)
	}
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"answers":{"d":{"probabilities":{"o00":0.9,"o01":0.1}}}}`))
	}))
	defer chat.Close()
	c, _ := NewLLMFromConfig(LLMProviderConfig{Provider: "vllm", Model: "local", Endpoint: chat.URL + "/v1", SeparateServer: true})
	if ReadsOwnPrompt(context.Background(), c) {
		t.Error("a chat model on vLLM was taken for a decision model")
	}
	if ReadsOwnPrompt(context.Background(), &FakeLLM{}) {
		t.Error("a model with no /v1/systemone was taken for a decision model")
	}
	// Any other refusal is not that one: a chat model refusing the ask for
	// its own reason is still a chat model.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		w.Write([]byte(`{"error":{"message":"This model's maximum context length is 4096 tokens"}}`))
	}))
	defer other.Close()
	o, _ := NewLLMFromConfig(LLMProviderConfig{Provider: "vllm", Model: "local", Endpoint: other.URL + "/v1", SeparateServer: true})
	if ReadsOwnPrompt(context.Background(), o) {
		t.Error("another refusal was taken for a decision model's")
	}
}

// A decision model installed as the Offload model is taken out of use, with
// why; a chat model stays, and so does one installed in its place meanwhile.
func TestADecisionModelIsSetAsideAsTheOffloadModel(t *testing.T) {
	privateWorld(t)
	srv, _ := decisionServer(t)
	m, _ := NewLLMFromConfig(LLMProviderConfig{Provider: "vllm", Model: "decision", Endpoint: srv.URL + "/v1", SeparateServer: true})

	SetSharedJudgeLLM(m, false, "vLLM/decision", "")
	SetSharedJudgeLLM(&FakeLLM{}, false, "vLLM/other", "")
	if SetAsideDecisionOnlyJudge(context.Background(), m, "vLLM/decision") || JudgeLLM() == nil {
		t.Error("a judge replaced meanwhile was set aside")
	}
	SetSharedJudgeLLM(m, false, "vLLM/decision", "")
	if !SetAsideDecisionOnlyJudge(context.Background(), m, "vLLM/decision") || JudgeLLM() != nil {
		t.Fatal("a decision model stayed the Offload model")
	}
	if _, initErr, _ := LiveJudgeLLM(); initErr != DecidesOnlyNote {
		t.Errorf("why it is not in use: %q", initErr)
	}
	SetSharedJudgeLLM(&FakeLLM{}, false, "vLLM/chat", "")
	if SetAsideDecisionOnlyJudge(context.Background(), JudgeLLM(), "vLLM/chat") || JudgeLLM() == nil {
		t.Error("a chat model was set aside")
	}
}
