package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/reqoverride"
	"github.com/cmcoffee/snugforge/kvlite"
)

// refusingModel is a store and a model that refuses every request with a
// setting no learned field reads, so it is kept as one gohort cannot adapt
// to: the row Need help? is for.
func refusingModel(t *testing.T, model string) {
	t.Helper()
	saved, savedAuth := RootDB, AuthDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	adb := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { RootDB, AuthDB = saved, savedAuth })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":{"message":"Unsupported parameter: 'frobnicate' is not supported with this model."}}`))
	}))
	t.Cleanup(srv.Close)
	llm, err := NewLLMFromConfig(LLMProviderConfig{Provider: "vllm", Model: model, Endpoint: srv.URL, SeparateServer: true})
	if err != nil {
		t.Fatal(err)
	}
	llm.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}})
}

// A refusal gohort cannot adapt to is marked for Need help?, and the repair
// form opens on it. Saving edits stores the override and clears the refusal
// it answers; edits that cannot apply are refused; an empty list removes it.
// The assistant is told the refusal and what an override can do.
func TestARefusalGohortCannotAdaptToCanBeRepaired(t *testing.T) {
	const model = "vllm/repair-test-model" // the client's identity, as refusals are kept under
	refusingModel(t, "repair-test-model")
	a := &AdminApp{db: RootDB}
	get := func(url string) *jsonapi.Call {
		return &jsonapi.Call{R: httptest.NewRequest("GET", url, nil), User: "root"}
	}

	out, _ := a.handleLLMAdaptations(get("/api/llm-adaptations"))
	rows := out.([]llmAdaptationRow)
	if len(rows) != 1 || !rows[0].Repairable || rows[0].Model != model || !strings.Contains(rows[0].Refusal, "frobnicate") {
		t.Fatalf("the refusal row: %+v", rows)
	}
	form, _ := a.handleLLMOverrideForm(get("/api/llm-overrides/form?model=" + model))
	if f := form.(map[string]any); !strings.Contains(f["refusal"].(string), "frobnicate") || f["edits"] != "[]" {
		t.Errorf("the form: %v", f)
	}
	about, err := llmOverrideFixAbout(httptest.NewRequest("GET", "/api/llm-overrides/fix?model="+model, nil))
	if err != nil || !strings.Contains(about, "frobnicate") || !strings.Contains(about, `"op":"omit"`) || !strings.Contains(about, "try_override") {
		t.Errorf("the assistant is told: %v %q", err, about)
	}

	save := func(edits string) (any, error) {
		return a.handleLLMOverrideSave(&jsonapi.Call{R: httptest.NewRequest("POST", "/api/llm-overrides/save?model="+model, nil), User: "root"},
			struct {
				Edits  string `json:"edits"`
				Reason string `json:"reason"`
			}{edits, "the model does not take frobnicate"})
	}
	if _, err := save(`[{"op":"drop","path":"frobnicate"}]`); err == nil {
		t.Error("an edit that is not omit, set or rename was saved")
	}
	if _, err := save(`not json`); err == nil {
		t.Error("edits that are not JSON were saved")
	}
	if _, err := save(`[{"op":"omit","path":"frobnicate"}]`); err != nil {
		t.Fatal(err)
	}
	if o, ok := reqoverride.Get(RootDB, model); !ok || len(o.Ops) != 1 || o.By != "root" {
		t.Errorf("stored: %+v %v", o, ok)
	}
	if out, _ := a.handleLLMAdaptations(get("/api/llm-adaptations")); len(out.([]llmAdaptationRow)) != 0 {
		t.Error("the refusal the override answers is still listed")
	}
	list, _ := a.handleLLMOverrides(get("/api/llm-overrides"))
	if l := list.([]llmOverrideRow); len(l) != 1 || l[0].Edits != "leave out frobnicate" {
		t.Errorf("listed: %+v", l)
	}
	if _, err := save(`[]`); err != nil {
		t.Fatal(err)
	}
	if _, ok := reqoverride.Get(RootDB, model); ok {
		t.Error("an empty list did not remove the override")
	}
}

// The repair assistant runs on the tier that is not running the broken model,
// so it does not meet the refusal it is there to fix; with no other tier it
// falls back to the default, and a model no tier runs changes nothing.
func TestTheRepairAssistantRunsOnTheOtherModel(t *testing.T) {
	worker, lead := &FakeLLM{}, &FakeLLM{}
	prevW, prevL := SharedWorkerLLM(), SharedLeadLLM()
	pw, pl := LiveLLMs()
	t.Cleanup(func() { SetSharedLLMs(prevW, prevL); SetLiveLLMs(pw, pl) })
	SetSharedLLMs(worker, lead)
	SetLiveLLMs("vllm qwen-local at host-a", "anthropic claude-x")
	pick := func(model string) LLM {
		return llmOverrideFixLLM(httptest.NewRequest("GET", "/api/llm-overrides/fix?model="+model, nil))
	}
	if pick("vllm/qwen-local") != lead {
		t.Error("a broken worker: the assistant should run on the lead")
	}
	if pick("anthropic/claude-x") != worker {
		t.Error("a broken lead: the assistant should run on the worker")
	}
	if pick("vllm/elsewhere") != nil {
		t.Error("a model no tier runs: the default should stand")
	}
	SetSharedLLMs(worker, nil)
	SetLiveLLMs("vllm qwen-local at host-a", "")
	if pick("vllm/qwen-local") != nil {
		t.Error("no other tier: the default should stand")
	}
}
