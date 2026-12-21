package admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/checktest"
	"github.com/cmcoffee/gohort/core/decide"
	"github.com/cmcoffee/gohort/core/effort"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/keystore"
	"github.com/cmcoffee/gohort/core/media"
)

// registerLLMRoutes wires the llm API under the admin sub-mux.
func (a *AdminApp) registerLLMRoutes(sub *http.ServeMux) {
	// Live connectivity check for the Worker and Lead LLM forms — POSTs the
	// form's current, possibly-unsaved values and actually talks to the
	// provider. Each tier falls back to its OWN stored key. Streams its
	// progress, so it stays a plain handler.
	sub.HandleFunc("/api/worker-llm/test", a.handleLLMTest(LLMTable))
	sub.HandleFunc("/api/lead-llm/test", a.handleLLMTest(LeadLLMTable))
	// The models each tier's provider offers, for the Model field's picker.
	// Same form values and same key fallback as the test above.
	sub.HandleFunc("/api/worker-llm/models", jsonapi.Post(a.db, a.handleLLMModels(LLMTable), a.gate()))
	sub.HandleFunc("/api/lead-llm/models", jsonapi.Post(a.db, a.handleLLMModels(LeadLLMTable), a.gate()))
	// What models have refused of a request, and what is sent instead
	// (core/request_adapt.go), with Forget.
	sub.HandleFunc("/api/llm-adaptations", jsonapi.Get(a.db, a.handleLLMAdaptations, a.gate()))
	sub.HandleFunc("/api/llm-adaptations/forget", jsonapi.Post(a.db, a.handleLLMAdaptationForget, a.gate()))
	// What an administrator edits in one model's requests (core/reqoverride),
	// with Need help? on a refusal gohort cannot adapt to (llm_override.go).
	a.registerLLMOverrideRoutes(sub)
	// Dismiss on the dashboard's lead notice: the failures so far are
	// acknowledged (still counted), and only a newer one brings it back.
	sub.HandleFunc("/api/lead-llm/dismiss", jsonapi.Post(a.db, func(c *jsonapi.Call, _ struct{}) (any, error) {
		AcknowledgeLeadFailures()
		return map[string]any{"ok": true}, nil
	}, a.gate()))

	// LLM routing: GET returns all stages + current values, POST updates one.
	sub.HandleFunc("/api/routing", jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.handleRouting, a.gate()),
		"POST": jsonapi.Post(a.db, a.handleRoutingSave, a.gate()),
	}.Serve)

	// Model privacy: whether every LLM this deployment uses stays under the
	// operator's control, and therefore whether a private stage may escalate.
	sub.HandleFunc("/api/llm-privacy", jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.handleLLMPrivacy, a.gate()),
		"POST": jsonapi.Post(a.db, a.handleLLMPrivacySave, a.gate()),
	}.Serve)

	// Worker LLM thinking defaults: GET returns current settings, POST updates.
	sub.HandleFunc("/api/worker-thinking", jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.handleWorkerThinking, a.gate()),
		"POST": jsonapi.Post(a.db, a.handleWorkerThinkingSave, a.gate()),
	}.Serve)

	// Worker LLM (primary / local) connection + thinking config. Mirrors the
	// --setup "Primary Provider" step. Writes llm_config. The API key is
	// CryptSet only when a new value is typed (blank = keep existing) and is
	// never returned by GET. Parallel-request caps live in the separate Local
	// Model Scheduler section. Takes effect on restart (the shared LLM is built
	// once at startup).
	sub.HandleFunc("/api/worker-llm", a.llmConfigRoutes(LLMTable, true))

	// Lead LLM (precision / remote) connection + thinking config. Mirrors the
	// --setup "Precision LLM" step. Writes lead_llm_config; an empty provider
	// means "use the primary worker". Same key-masking + restart semantics.
	sub.HandleFunc("/api/lead-llm", a.llmConfigRoutes(LeadLLMTable, false))

	// The Judge model (judge_llm_config): the checks' own model, local or a
	// peer only. Same form and key handling as the lead's; an empty provider
	// leaves every check on the worker. Its list says which checks run there.
	sub.HandleFunc("/api/judge-llm", a.llmConfigRoutes(JudgeLLMTable, false))
	sub.HandleFunc("/api/judge-llm/test", a.handleLLMTest(JudgeLLMTable))
	sub.HandleFunc("/api/judge-llm/models", jsonapi.Post(a.db, a.handleLLMModels(JudgeLLMTable), a.gate()))
	sub.HandleFunc("/api/judge-llm/calls", jsonapi.Get(a.db, a.handleJudgeCalls, a.gate()))
	sub.HandleFunc("/api/judge-llm/map", jsonapi.Get(a.db, a.handleJudgeMap, a.gate()))
	sub.HandleFunc("/api/judge-llm/mode", jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.handleOffloadMode, a.gate()),
		"POST": jsonapi.Post(a.db, a.handleOffloadModeSave, a.gate()),
	}.Serve)
	sub.HandleFunc("/api/judge-llm/calls/toggle", jsonapi.Post(a.db, a.handleJudgeCallToggle, a.gate()))
	sub.HandleFunc("/api/check-tests", jsonapi.Get(a.db, a.handleCheckTests, a.gate()))
	sub.HandleFunc("/api/check-tests/report", jsonapi.Get(a.db, a.handleCheckTestsReport, a.gate()))

	// Local model scheduler: GET returns max parallel for Ollama and for
	// llama.cpp / vLLM (one shared queue), POST updates both values. Applied
	// live by the LLM reload.
	sub.HandleFunc("/api/local-scheduler", jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.handleLocalScheduler, a.gate()),
		"POST": jsonapi.Post(a.db, a.handleLocalSchedulerSave, a.gate()),
	}.Serve)
}

// routingStage is one row of the routing table.
type routingStage struct {
	Key           string `json:"key"`
	Label         string `json:"label"`
	Value         string `json:"value"`
	Default       string `json:"default"`
	ThinkBudget   int    `json:"think_budget"`
	DefaultBudget int    `json:"default_budget"`
	Group         string `json:"group"`
	Private       bool   `json:"private"`
}

// handleRouting is the routing table: every stage, its tier and thinking
// budget.
func (a *AdminApp) handleRouting(c *jsonapi.Call) (any, error) {
	r := c.R
	// ?app=<mount> narrows the table to the stages that app has claimed,
	// for its pane on the Apps tab. Same rows, same keys, same POST: the
	// app view is a filter over this table, never a store of its own.
	stages := ListRouteStages()
	if app := strings.TrimSpace(r.URL.Query().Get("app")); app != "" {
		stages = RouteStagesForApp(app)
	}
	out := make([]routingStage, len(stages))
	for i, s := range stages {
		val := ""
		if a.db != nil {
			a.db.Get(RoutingTable, s.Key, &val)
		}
		if val == "" {
			val = s.Default
		}
		if val == "" {
			val = "lead"
		}
		def := s.Default
		if def == "" {
			def = "lead"
		}
		var thinkBudget int
		if a.db != nil {
			a.db.Get(RoutingTable, s.Key+".think_budget", &thinkBudget)
		}
		group := s.Group
		if group == "" {
			parts := strings.SplitN(s.Key, ".", 2)
			group = strings.Title(parts[0])
		}
		// PrivateStageEnforced, not s.Private: the row's private flag drives
		// which options the picker offers, so it has to mean "the server
		// would refuse lead here" rather than "this stage is registered
		// private". With the all-private toggle on, those differ, and a
		// picker hiding an option the server would accept reads as broken.
		out[i] = routingStage{Key: s.Key, Label: s.Label, Value: val, Default: def, ThinkBudget: thinkBudget, DefaultBudget: s.DefaultBudget, Group: group, Private: PrivateStageEnforced(s.Key)}
	}
	return out, nil
}

// handleRoutingSave sets one stage's tier, its thinking budget, or both.
// Each routing-table control posts only its own field: the tier select sends
// value, the budget box sends think_budget. Only what was sent changes.
// Requiring both made every budget save fail as "invalid value", and every
// tier change reset the budget to none.
func (a *AdminApp) handleRoutingSave(c *jsonapi.Call, req struct {
	Key         string  `json:"key"`
	Value       *string `json:"value"`
	ThinkBudget *int    `json:"think_budget"`
}) (any, error) {
	if strings.TrimSpace(req.Key) == "" || (req.Value == nil && req.ThinkBudget == nil) {
		return nil, jsonapi.BadRequest("key and a value or think_budget are required")
	}
	if req.Value != nil {
		allowed := map[string]bool{}
		for _, v := range RouteValues() {
			allowed[v] = true
		}
		if !allowed[*req.Value] {
			return nil, jsonapi.BadRequest("invalid value")
		}
		// Private stages can't route to lead, but allow worker ↔ worker
		// (thinking). Tested by TIER, not by one literal, so a new lead
		// value can't slip past this guard.
		if PrivateStageEnforced(req.Key) && RouteValueIsLead(*req.Value) {
			return nil, jsonapi.Forbidden("private stage: cannot route to lead")
		}
	}
	if req.ThinkBudget != nil && (*req.ThinkBudget < 0 || *req.ThinkBudget > 65536) {
		return nil, jsonapi.BadRequest("think_budget must be between 0 and 65536")
	}
	if a.db != nil {
		if req.Value != nil {
			a.db.Set(RoutingTable, req.Key, *req.Value)
		}
		if req.ThinkBudget != nil {
			if *req.ThinkBudget > 0 {
				a.db.Set(RoutingTable, req.Key+".think_budget", *req.ThinkBudget)
			} else {
				a.db.Unset(RoutingTable, req.Key+".think_budget")
			}
		}
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleLLMPrivacy is whether every model is declared private, what the
// configured tiers suggest, and why.
func (a *AdminApp) handleLLMPrivacy(c *jsonapi.Call) (any, error) {
	recommended, verdicts := RecommendAllLLMsPrivate()
	var lines []string
	for _, v := range verdicts {
		p := "NOT private"
		if v.Private {
			p = "private"
		}
		where := ProviderTitle(v.Provider)
		if where == "" {
			where = "(unset)"
		}
		if v.Endpoint != "" {
			where += " at " + v.Endpoint
		}
		lines = append(lines, v.Tier+": "+where+" - "+p+" ("+v.Reason+")")
	}
	advice := strings.Join(lines, "\n")
	if recommended {
		advice += "\n\nBoth tiers look local, so turning this on is consistent with how the deployment is configured."
	} else {
		advice += "\n\nAt least one tier reaches a third party. Turning this on anyway would send private-stage data: " +
			"including SSH credentials and log contents, to it."
	}
	return map[string]any{
		"all_private": AllLLMsPrivate(),
		"recommended": recommended,
		"advice":      advice,
	}, nil
}

// handleLLMPrivacySave records whether every model is declared private.
func (a *AdminApp) handleLLMPrivacySave(c *jsonapi.Call, req struct {
	AllPrivate bool `json:"all_private"`
}) (any, error) {
	SetAllLLMsPrivate(req.AllPrivate)
	// Logged loudly because of what it unlocks: with this on, stages
	// holding SSH credentials and system data may reach the lead tier.
	// An audit asking "when did servitor start using the lead model"
	// needs to find an answer.
	adminChange(c.R, activity.Settings, "set all-LLMs-private=%v: private stages %s escalate to the lead tier",
		req.AllPrivate,
		map[bool]string{true: "MAY now", false: "may no longer"}[req.AllPrivate])
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleWorkerThinking is the worker's thinking defaults.
func (a *AdminApp) handleWorkerThinking(c *jsonapi.Call) (any, error) {
	var disabled bool
	var budget int
	if a.db != nil {
		a.db.Get(LLMTable, "disable_thinking", &disabled)
		a.db.Get(LLMTable, "thinking_budget", &budget)
	}
	return map[string]any{
		"enabled": !disabled,
		"budget":  budget,
	}, nil
}

// handleWorkerThinkingSave sets the worker's thinking defaults.
func (a *AdminApp) handleWorkerThinkingSave(c *jsonapi.Call, req struct {
	Enabled bool `json:"enabled"`
	Budget  int  `json:"budget"`
}) (any, error) {
	if a.db != nil {
		a.db.Set(LLMTable, "disable_thinking", !req.Enabled)
		if req.Budget > 0 {
			a.db.Set(LLMTable, "thinking_budget", req.Budget)
		} else {
			a.db.Unset(LLMTable, "thinking_budget")
		}
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleLocalScheduler is the local model scheduler's caps and yields.
func (a *AdminApp) handleLocalScheduler(c *jsonapi.Call) (any, error) {
	var ollamaMP, llamacppMP int
	var yield, renderYield string
	if a.db != nil {
		a.db.Get(LLMTable, "ollama_max_parallel", &ollamaMP)
		a.db.Get(LLMTable, "llamacpp_max_parallel", &llamacppMP)
		a.db.Get(LLMTable, "background_yield", &yield)
		a.db.Get(LLMTable, "image_render_yield", &renderYield)
	}
	if ollamaMP < 1 {
		ollamaMP = 1
	}
	if llamacppMP < 1 {
		// Unset: show the cap actually running, which for a vLLM tier is
		// a wider default than 1. Showing 1 would let an unrelated save
		// on this form store 1 and quietly serialize a batching server.
		llamacppMP = LlamacppSchedulerStats().MaxParallel
		if llamacppMP < 1 {
			llamacppMP = 1
		}
	}
	return map[string]any{
		"ollama_max_parallel":   ollamaMP,
		"llamacpp_max_parallel": llamacppMP,
		"background_yield":      yield,
		"image_render_yield":    renderYield,
	}, nil
}

// handleLocalSchedulerSave sets the local model scheduler's caps and yields,
// and reloads the LLMs so they apply.
func (a *AdminApp) handleLocalSchedulerSave(c *jsonapi.Call, req struct {
	OllamaMaxParallel   int    `json:"ollama_max_parallel"`
	LlamacppMaxParallel int    `json:"llamacpp_max_parallel"`
	BackgroundYield     string `json:"background_yield"`
	ImageRenderYield    string `json:"image_render_yield"`
}) (any, error) {
	if a.db != nil {
		if req.OllamaMaxParallel < 1 {
			req.OllamaMaxParallel = 1
		}
		if req.LlamacppMaxParallel < 1 {
			req.LlamacppMaxParallel = 1
		}
		a.db.Set(LLMTable, "ollama_max_parallel", req.OllamaMaxParallel)
		a.db.Set(LLMTable, "llamacpp_max_parallel", req.LlamacppMaxParallel)
		switch req.BackgroundYield {
		case BackgroundYieldAlways, BackgroundYieldNever:
		default:
			req.BackgroundYield = BackgroundYieldAuto
		}
		a.db.Set(LLMTable, "background_yield", req.BackgroundYield)
		if req.ImageRenderYield != "never" {
			req.ImageRenderYield = ""
		}
		a.db.Set(LLMTable, "image_render_yield", req.ImageRenderYield)
	}
	// Parallel caps are read when the LLM client is built, so a reload
	// re-applies them live (no restart).
	if err := ReloadLLMs(); err != nil {
		Log("[admin] LLM reload after scheduler save failed: %v", err)
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// llmConfigRoutes serves one tier's LLM section: GET reads it, POST saves it.
func (a *AdminApp) llmConfigRoutes(table string, worker bool) http.HandlerFunc {
	return jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.handleLLMConfig(table, worker), a.gate()),
		"POST": jsonapi.Post(a.db, a.handleLLMConfigPost(table, worker), a.gate()),
	}.Serve
}

// handleLLMConfig is the read side of the Worker (llm_config) and Lead
// (lead_llm_config) LLM sections. worker=true includes the worker-only fields
// (request timeout). The API key is masked — never returned. Mirrors the
// --setup save in config.go.
func (a *AdminApp) handleLLMConfig(table string, worker bool) func(c *jsonapi.Call) (any, error) {
	return func(c *jsonapi.Call) (any, error) {
		if a.db == nil {
			return nil, jsonapi.Status(http.StatusInternalServerError, "no database")
		}
		// GET — current values; api_key is masked (never returned).
		var provider, model, endpoint, awsRegion, awsProfile, bedrockAPI string
		var billRole, billTagKey, billShared string
		var contextSize, reqTimeout, noThinkBudget int
		var nativeTools, disableThinking, noImages, ntPrependSys, ntPrependUser bool
		ntKwarg, ntBudget := true, true // defaults when no-think was never configured
		thinkingBudget := 4096          // default budget when unset (matches config.go)
		a.db.Get(table, "provider", &provider)
		a.db.Get(table, "model", &model)
		a.db.Get(table, "endpoint", &endpoint)
		a.db.Get(table, "aws_region", &awsRegion)
		a.db.Get(table, "aws_profile", &awsProfile)
		a.db.Get(table, "bedrock_api", &bedrockAPI)
		a.db.Get(table, "bill_role", &billRole)
		a.db.Get(table, "bill_tag_key", &billTagKey)
		a.db.Get(table, "bill_shared", &billShared)
		a.db.Get(table, "native_tools", &nativeTools)
		a.db.Get(table, "disable_thinking", &disableThinking)
		a.db.Get(table, "no_images", &noImages)
		if table == LeadLLMTable && provider == "" {
			noImages = a.newLeadSkipsImages()
		}
		a.db.Get(table, "thinking_budget", &thinkingBudget)
		var defaultEffort, maxEffort string
		a.db.Get(table, "default_effort", &defaultEffort)
		a.db.Get(table, "max_effort", &maxEffort)
		var ntConfigured bool
		a.db.Get(table, "no_think_configured", &ntConfigured)
		if ntConfigured {
			a.db.Get(table, "no_think_use_kwarg", &ntKwarg)
			a.db.Get(table, "no_think_send_budget", &ntBudget)
			a.db.Get(table, "no_think_prepend_system", &ntPrependSys)
			a.db.Get(table, "no_think_prepend_user", &ntPrependUser)
		}
		a.db.Get(table, "no_think_budget", &noThinkBudget)
		out := map[string]any{
			"provider":                provider,
			"model":                   model,
			"endpoint":                endpoint,
			"aws_region":              awsRegion,
			"aws_profile":             awsProfile,
			"bedrock_api":             bedrockAPI,
			"bill_role":               billRole,
			"bill_tag_key":            billTagKey,
			"bill_shared":             billShared,
			"_live":                   liveTierDescription(table),
			"_kept_key":               LLMProviderConfig{Provider: provider, Endpoint: endpoint}.KeptKey(a.db, table),
			"api_key_from":            tierKeyFrom(a.db, table, LLMProviderConfig{Provider: provider, Endpoint: endpoint}),
			"native_tools":            nativeTools,
			"disable_thinking":        disableThinking,
			"no_images":               noImages,
			"thinking_budget":         thinkingBudget,
			"default_effort":          defaultEffort,
			"max_effort":              maxEffort,
			"no_think_use_kwarg":      ntKwarg,
			"no_think_send_budget":    ntBudget,
			"no_think_budget":         noThinkBudget,
			"no_think_prepend_system": ntPrependSys,
			"no_think_prepend_user":   ntPrependUser,
			"api_key":                 "", // masked; blank on the form means "keep existing"
		}
		// The way a check's decision goes, on the Offload model's form only.
		if p := decisionPathFor(table); p != "" {
			out["_path"] = p
		}
		a.db.Get(table, "context_size", &contextSize)
		out["context_size"] = contextSize
		if worker {
			a.db.Get(table, "request_timeout_seconds", &reqTimeout)
			out["request_timeout_seconds"] = reqTimeout
		}
		// The deployment knobs in this tier's Advanced area, at their
		// effective values, as the Tuning tab reads them.
		for _, k := range tierTunables[table] {
			if s, ok := LookupTunable(k); ok {
				out[k] = tunableWireValue(s)
			}
		}
		// A tier still naming a connection, which tiers no longer use, reads
		// as not set, and says so: never as some other provider.
		if name, ok := media.LegacyConnection(provider); ok {
			out["provider"] = ""
			out["_stale"] = "This tier named the connection " + name + ", which tiers no longer use. Choose its provider again below."
		}
		return out, nil
	}
}

// llmConfigSave is what the Worker and Lead LLM forms post.
type llmConfigSave struct {
	Provider             string `json:"provider"`
	Model                string `json:"model"`
	APIKey               string `json:"api_key"`
	APIKeyFrom           string `json:"api_key_from"`
	Endpoint             string `json:"endpoint"`
	AWSRegion            string `json:"aws_region"`
	AWSProfile           string `json:"aws_profile"`
	BedrockAPI           string `json:"bedrock_api"`
	BillRole             string `json:"bill_role"`
	BillTagKey           string `json:"bill_tag_key"`
	BillShared           string `json:"bill_shared"`
	ContextSize          int    `json:"context_size"`
	RequestTimeout       int    `json:"request_timeout_seconds"`
	NativeTools          bool   `json:"native_tools"`
	DisableThinking      bool   `json:"disable_thinking"`
	NoImages             bool   `json:"no_images"`
	ThinkingBudget       int    `json:"thinking_budget"`
	DefaultEffort        string `json:"default_effort"`
	MaxEffort            string `json:"max_effort"`
	NoThinkUseKwarg      bool   `json:"no_think_use_kwarg"`
	NoThinkSendBudget    bool   `json:"no_think_send_budget"`
	NoThinkBudget        int    `json:"no_think_budget"`
	NoThinkPrependSystem bool   `json:"no_think_prepend_system"`
	NoThinkPrependUser   bool   `json:"no_think_prepend_user"`
}

// handleLLMConfigPost is a tier form's save: the tier's own settings
// (handleLLMConfigSave), then the deployment knobs in its Advanced area
// (tierTunables), off the same body, as api/settings stores them: a value
// equal to the default is no setting, and one unchanged is left alone. Only
// the tier's own knobs are taken, so this form cannot set another's.
func (a *AdminApp) handleLLMConfigPost(table string, worker bool) func(c *jsonapi.Call, raw json.RawMessage) (any, error) {
	save := a.handleLLMConfigSave(table, worker)
	return func(c *jsonapi.Call, raw json.RawMessage) (any, error) {
		// Decoded as jsonapi.Post would have, so a bad body is refused in the
		// same words.
		var req llmConfigSave
		if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&req); err != nil {
			return nil, jsonapi.BadRequest("invalid JSON: " + err.Error())
		}
		out, err := save(c, req)
		if err != nil {
			return out, err
		}
		var specs []TunableSpec
		for _, k := range tierTunables[table] {
			if s, ok := LookupTunable(k); ok {
				specs = append(specs, s)
			}
		}
		var generic map[string]any
		if len(specs) > 0 && json.Unmarshal(raw, &generic) == nil && a.applyTunables(generic, specs, c.R) {
			InvalidateTunables()
			// A connect timeout is read as a client is built.
			if err := ReloadLLMs(); err != nil {
				Log("[admin] LLM reload after a tier's call settings changed failed: %v", err)
			}
		}
		return out, nil
	}
}

// handleLLMConfigSave saves a tier's config and rebuilds the LLMs from it.
// The key is kept only when a new value is typed (blank on the form keeps the
// existing one), with the address it is now given for: a key goes only where
// it was given.
func (a *AdminApp) handleLLMConfigSave(table string, worker bool) func(c *jsonapi.Call, req llmConfigSave) (any, error) {
	return func(c *jsonapi.Call, req llmConfigSave) (any, error) {
		if a.db == nil {
			return nil, jsonapi.Status(http.StatusInternalServerError, "no database")
		}
		// Refused at the moment of typing, rather than on the next escalation.
		// A model id with invisible rubbish in it reaches AWS and comes back as
		// "the provided model identifier is invalid" or "your account is not
		// authorized", neither of which is about the field it came from - so
		// the person goes and reads their IAM policy.
		if err := ValidateModelID(strings.TrimSpace(req.Provider), req.Model); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
		if err := tierProviderOK(req.Provider); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
		if err := billRoleOK(req.BillRole); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
		// The checks read what the worker reads, so the Judge model is one
		// this deployment runs: a local server, or a peer.
		if table == JudgeLLMTable && strings.TrimSpace(req.Provider) != "" {
			if ok, why := JudgePrivate(strings.TrimSpace(req.Provider), strings.TrimSpace(req.Endpoint)); !ok {
				return nil, jsonapi.BadRequest("the Offload model must run locally or on a peer, since the checks read everything the worker does: " + why)
			}
		}
		// A Keystore key is checked before anything is saved: one that does
		// not fit the provider and address being saved refuses the save.
		tierCfg := LLMProviderConfig{Provider: strings.TrimSpace(req.Provider), Endpoint: strings.TrimSpace(req.Endpoint)}
		key := tierKeyChoice{from: req.APIKeyFrom, typed: req.APIKey}
		if err := key.check(tierCfg); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
		// Trimmed on the way in, so the STORED value is clean and the form
		// stops displaying a leading space nobody can see. The providers trim
		// defensively too; this is what keeps the two from disagreeing about
		// what was saved.
		a.db.Set(table, "provider", strings.TrimSpace(req.Provider))
		a.db.Set(table, "model", strings.TrimSpace(req.Model))
		a.db.Set(table, "endpoint", strings.TrimSpace(req.Endpoint))
		a.db.Set(table, "aws_region", strings.TrimSpace(req.AWSRegion))
		a.db.Set(table, "aws_profile", strings.TrimSpace(req.AWSProfile))
		a.db.Set(table, "bedrock_api", req.BedrockAPI)
		a.db.Set(table, "bill_role", strings.TrimSpace(req.BillRole))
		a.db.Set(table, "bill_tag_key", strings.TrimSpace(req.BillTagKey))
		a.db.Set(table, "bill_shared", strings.TrimSpace(req.BillShared))
		a.db.Unset(table, "config")
		a.db.Set(table, "native_tools", req.NativeTools)
		a.db.Set(table, "disable_thinking", req.DisableThinking)
		a.db.Set(table, "no_images", req.NoImages)
		a.db.Set(table, "thinking_budget", req.ThinkingBudget)
		a.db.Set(table, "default_effort", effortLevel(req.DefaultEffort))
		a.db.Set(table, "max_effort", effortLevel(req.MaxEffort))
		a.db.Set(table, "no_think_configured", true)
		a.db.Set(table, "no_think_use_kwarg", req.NoThinkUseKwarg)
		a.db.Set(table, "no_think_send_budget", req.NoThinkSendBudget)
		a.db.Set(table, "no_think_budget", req.NoThinkBudget)
		a.db.Set(table, "no_think_prepend_system", req.NoThinkPrependSystem)
		a.db.Set(table, "no_think_prepend_user", req.NoThinkPrependUser)
		// context_size applies to both tiers: num_ctx for local providers,
		// the compaction working cap for Anthropic/Bedrock leads.
		a.db.Set(table, "context_size", req.ContextSize)
		if worker {
			a.db.Set(table, "request_timeout_seconds", req.RequestTimeout)
		}
		if err := key.save(a.db, table, tierCfg); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
		// Apply live — rebuild the shared LLMs from the new config so the change
		// takes effect without a restart. Best-effort: on a bad config the prior
		// LLMs stay active and we log it (the config is still saved).
		// A rebuild that fails leaves the PREVIOUS client live (see
		// reloadSharedLLMs, which returns before SetSharedLLMs). Saying 204
		// here reported "saved" for a config the process is not running, and
		// the only evidence was a log line - which is an evening of changing a
		// setting that was already correct.
		wasWorker, wasLead := LiveLLMs()
		if err := ReloadLLMs(); err != nil {
			Log("[admin] LLM reload after %s save failed (config saved; prior LLM still active): %v", table, err)
			_, lead := LiveLLMs()
			still := "the previously loaded model"
			if table == LeadLLMTable && lead != "" {
				still = lead
			}
			return nil, jsonapi.Status(http.StatusConflict, "Saved, but NOT applied: "+err.Error()+
				". Calls keep going to "+still+" until this is fixed and the settings are saved again.")
		}
		adminChange(c.R, activity.Settings, "updated %s (provider=%q model=%q)", table, req.Provider, req.Model)
		// A tier now on another model is probed in the background, so what
		// it refuses of a request is learned before real work meets it.
		nowWorker, nowLead := LiveLLMs()
		switch {
		case table == LLMTable && nowWorker != wasWorker:
			ProbeOnce(nowWorker, SharedWorkerLLM())
		case table == LeadLLMTable && nowLead != wasLead && SharedLeadLLM() != nil:
			ProbeOnce(nowLead, SharedLeadLLM())
		}
		return jsonapi.Empty(http.StatusNoContent), nil
	}
}

// liveTierDescription is what this tier is ACTUALLY running, for a form that
// otherwise only shows what is stored.
//
// The two differ whenever a save could not rebuild: the config is written
// first and the rebuild is best-effort, so a failure leaves the previous
// client serving every call while the form reads back the new values. The
// difference is invisible without this, and it is the difference between
// "my setting is wrong" and "my setting never took".
// newLeadSkipsImages is where Reads images starts on a lead not set up yet:
// off when the worker reads them, so the lead, usually a hosted model, gets
// the worker's description of a picture and never the picture. On when
// nothing else would see it, or when the operator has declared every model
// private (Model Privacy), since then the lead is no third party.
//
// Only the form's starting point. What a set-up lead has stored is left as
// it is, so no install changes until someone saves its lead.
func (a *AdminApp) newLeadSkipsImages() bool {
	var workerProvider string
	var workerNoImages bool
	a.db.Get(LLMTable, "provider", &workerProvider)
	a.db.Get(LLMTable, "no_images", &workerNoImages)
	return workerProvider != "" && !workerNoImages && !AllLLMsPrivate()
}

// handleOffloadMode is whether full checks may go to the Offload model.
// System One's part of the stored mode is set by choosing what answers it
// (Models > System One), so this switch says only the Offload model's.
func (a *AdminApp) handleOffloadMode(c *jsonapi.Call) (any, error) {
	return map[string]any{"full_checks": OffloadUses(MapJudge)}, nil
}

// handleOffloadModeSave switches full checks to the Offload model on or off,
// keeping whether System One is used as it was: the stored mode is the pair.
func (a *AdminApp) handleOffloadModeSave(c *jsonapi.Call, req struct {
	FullChecks bool `json:"full_checks"`
}) (any, error) {
	SetOffloadMode(offloadModeFor(req.FullChecks, OffloadUses(MapSystemOne)))
	adminChange(c.R, activity.Settings, "Decision Offloading: full checks %s", map[bool]string{true: "on", false: "off"}[req.FullChecks])
	return map[string]any{"full_checks": OffloadUses(MapJudge)}, nil
}

// offloadModeFor is the stored mode for whether full checks may go to the
// Offload model and whether System One may be asked.
func offloadModeFor(fullChecks, systemOne bool) string {
	switch {
	case fullChecks && systemOne:
		return OffloadBoth
	case fullChecks:
		return OffloadModelOnly
	case systemOne:
		return OffloadSystemOne
	}
	return OffloadOff
}

// preguardLine is the warden pre-guard's record as the section says it.
func preguardLine(r PreguardRecord) string {
	var b strings.Builder
	switch {
	case r.On && !MappedTo(PreguardRoute, MapSystemOne):
		b.WriteString("Pre-guard on, but not used yet: its cases are not mapped to System One, or System One is off.")
	case r.On:
		b.WriteString("Pre-guard on: System One skips the agent's own rules it is sure are not engaged.")
	default:
		b.WriteString("Pre-guard off: switch it on here to let System One skip rules that are not engaged.")
	}
	if r.Skipped > 0 || r.Missed > 0 {
		fmt.Fprintf(&b, " Skipped %d rule(s) so far; %d of those re-checked by the full warden after the turn; %d found violated.", r.Skipped, r.Verified, r.Missed)
	}
	if r.OffWhy != "" && !r.On {
		b.WriteString("\nTurned itself off: " + r.OffWhy + ".")
	}
	return b.String()
}

// decisionPathFor is the Decision Offloading section's path, for the
// Offload model's form: "" on the other tiers' forms.
func decisionPathFor(table string) string {
	if table != JudgeLLMTable {
		return ""
	}
	return decisionPath()
}

// decisionPath is the way a check's decision goes, from what is set: System
// One when a connection or model answers it, the Offload model when one is
// set, and the worker always last. Said outright because an unset Offload
// model reads as "offloading is off" while System One is still in use.
func decisionPath() string {
	var steps, idle []string
	// Resting after a failure, System One is skipped: said so, with until
	// when, rather than left out as if it were not set.
	resting := ""
	if until, why, ok := decide.Resting(); ok && decide.For(decide.Chosen()) != nil {
		resting = fmt.Sprintf("\nSystem One failed (%s); checks skip it until %s, then try it again.", why, until.Format("15:04"))
	}
	if decide.Model() != nil {
		if OffloadUses(MapSystemOne) {
			steps = append(steps, "System One ("+systemOneChoiceName(decide.Chosen())+")")
		} else {
			idle = append(idle, "System One")
		}
	}
	if JudgeLLM() != nil {
		live, _, _ := LiveJudgeLLM()
		if OffloadUses(MapJudge) {
			steps = append(steps, "Offload model ("+live+")")
		} else {
			idle = append(idle, "the Offload model")
		}
	}
	steps = append(steps, "Worker")
	out := strings.Join(steps, " → ") + "\nA check takes a step only where the Check Map (under System One) shows it earned it; otherwise it goes on to the next."
	if len(steps) == 1 {
		out = "Worker only: every check runs on the worker."
	}
	if len(idle) > 0 {
		out += "\nSet but switched off: " + strings.Join(idle, " and ") + "."
	}
	return out + resting
}

// systemOneChoiceName is a System One choice as the path says it.
func systemOneChoiceName(choice string) string {
	switch choice {
	case decide.ProviderJudge:
		return "the Offload model"
	case decide.ProviderWorker:
		return "the worker model"
	case decide.ProviderLead:
		return "the lead model"
	case decide.ProviderServer:
		return keptServer().name()
	}
	return choice
}

func liveTierDescription(table string) string {
	if table == JudgeLLMTable {
		return liveJudgeDescription()
	}
	worker, lead := LiveLLMs()
	live := worker
	if table == LeadLLMTable {
		live = lead
	}
	if live == "" {
		if table == LeadLLMTable {
			return "No lead model is loaded; escalations run on the worker."
		}
		return ""
	}
	out := "Running now: " + live
	if table == LeadLLMTable {
		if e := LeadInitError(); e != "" {
			out += ". " + e
		}
		if c := leadCallsLine(LeadCalls()); c != "" {
			out += ".\n" + c
		}
	}
	return out
}

// leadCallsLine is how the lead's calls went over the last day, or "" before
// any. A failure that hits some calls and not others reads as the lead
// working from every other surface, so this says how many.
func leadCallsLine(st LeadCallStats) string {
	if st.Calls == 0 {
		return ""
	}
	if st.Failed == 0 {
		return fmt.Sprintf("Last 24 hours: %d lead calls, none failed.", st.Calls)
	}
	line := fmt.Sprintf("Last 24 hours: %d lead calls, %d failed (%d%%), and a failed lead call runs on the worker.", st.Calls, st.Failed, st.Failed*100/st.Calls)
	if st.TopError != "" {
		line += fmt.Sprintf(" Most often: %s (%d times, last at %s).", st.TopError, st.TopErrorCount, st.LastFailure.Format("Jan 2 15:04"))
	}
	// A recovered lead says so: the failures above read as current otherwise.
	if !st.LastSuccess.IsZero() && st.LastSuccess.After(st.LastFailure) {
		line += fmt.Sprintf(" It has worked since: last succeeded at %s, %d in a row.", st.LastSuccess.Format("Jan 2 15:04"), st.OKStreak)
	}
	return line
}

// effortLevel keeps only a real effort level, so a hand-edited or stale form
// value is stored as "not set" rather than reaching a provider as a parameter
// it rejects. The client normalizes again; this keeps the form honest about
// what is saved.
func effortLevel(v string) string {
	return effort.Norm(v)
}

// handleLLMModels answers the Model field's "List models" button: what the
// provider in the form offers, asked with the form's current (possibly
// unsaved) provider, endpoint, region and key. The key falls back to the
// tier's own stored one, never the other tier's. A refusal is answered as
// {error} with status 200, because the reason the list cannot be had is what
// the picker shows in its place.
func (a *AdminApp) handleLLMModels(table string) func(c *jsonapi.Call, req llmModelsQuery) (any, error) {
	return func(c *jsonapi.Call, req llmModelsQuery) (any, error) {
		if strings.TrimSpace(req.Provider) == "" {
			return map[string]any{"error": "Pick a provider first."}, nil
		}
		cfg := req.config()
		if err := a.formTierKey(table, req.APIKey, &cfg); err != nil {
			return map[string]any{"error": err.Error()}, nil
		}
		choices, err := ListModels(c.R.Context(), cfg)
		if err != nil {
			return map[string]any{"error": "Could not list the models: " + err.Error()}, nil
		}
		note := fmt.Sprintf("What %s offers. Pick one, or type any id in the field.", ProviderTitle(req.Provider))
		if cur := strings.TrimSpace(req.Model); cur != "" {
			note += currentModelNote(choices, cur)
		}
		// A plain id goes as itself, as it always has; only a named choice
		// needs the {value, label, help} the picker also reads.
		list := make([]any, len(choices))
		for i, ch := range choices {
			if ch.Label == "" {
				list[i] = ch.Value
			} else {
				list[i] = ch
			}
		}
		return map[string]any{"suggestions": list, "note": note}, nil
	}
}

// currentModelNote is what the picker says of the field's current value:
// what a named choice (an application profile, whose ARN says nothing) is and
// runs, or that the value is not in the list.
func currentModelNote(choices []ModelChoice, cur string) string {
	for _, c := range choices {
		if c.Value != cur {
			continue
		}
		if c.Label == "" {
			return ""
		}
		return fmt.Sprintf(" The current value is %s (%s).", c.Label, c.Help)
	}
	return fmt.Sprintf(" The current value, %s, is not in this list.", cur)
}

// llmModelsQuery is the LLM form's current values a model list is asked
// with.
type llmModelsQuery struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	APIKey   string `json:"api_key"`
	Endpoint string `json:"endpoint"`
	// Bedrock's: the profile and region its credentials and host come from,
	// and the API, which decides whether only Claude's models are listed.
	// Left out, the listing signed as the machine's default profile in
	// us-east-1, and refused with "no AWS credentials found" a tier that
	// chats fine through its own profile.
	AWSRegion  string `json:"aws_region"`
	AWSProfile string `json:"aws_profile"`
	BedrockAPI string `json:"bedrock_api"`
}

// config is the provider config the form's values describe, before its key.
func (q llmModelsQuery) config() LLMProviderConfig {
	return LLMProviderConfig{
		Provider:   strings.TrimSpace(q.Provider),
		Endpoint:   q.Endpoint,
		Region:     strings.TrimSpace(q.AWSRegion),
		Profile:    strings.TrimSpace(q.AWSProfile),
		BedrockAPI: strings.TrimSpace(q.BedrockAPI),
	}
}

// tierKeyChoice is what a form says of a model's key: where it comes from
// (a Keystore key's id, keyOwn or keyNone) and a key typed in. The model
// tiers and the decision server (Models > System One) keep theirs alike.
type tierKeyChoice struct{ from, typed string }

// check refuses a choice that cannot be kept for cfg, before anything is
// saved: no key where the provider needs one, or a Keystore key that is
// gone, of the wrong kind, or not given for cfg's address.
func (k tierKeyChoice) check(cfg LLMProviderConfig) error {
	from := strings.TrimSpace(k.from)
	if from == keyNone && !cfg.KeyOptional() {
		return fmt.Errorf("%s's own API needs a key: give one, or pick one from the Keystore", ProviderTitle(cfg.Provider))
	}
	if from != "" && from != keyOwn && from != keyNone {
		e, ok := keystore.Get(RootDB, from)
		if !ok {
			return fmt.Errorf("no such Keystore key")
		}
		if err := cfg.KeystoreFits(e); err != nil {
			return err
		}
	}
	return nil
}

// save keeps the choice in table: none, the Keystore key it names, the key
// typed (the first for its provider goes into the Keystore, which the table
// then names), or, back to a key of its own with none typed, none.
func (k tierKeyChoice) save(db Database, table string, cfg LLMProviderConfig) error {
	from, typed := strings.TrimSpace(k.from), strings.TrimSpace(k.typed)
	switch {
	case from == keyNone:
		cfg.ClearKey(db, table)
	case from != "" && from != keyOwn:
		return cfg.SaveKeyRef(db, table, from)
	case typed != "" && typed != secretUnchanged:
		_, err := cfg.KeepTypedKey(db, table, typed)
		return err
	case from == keyOwn && TierKeystoreRef(db, table) != "":
		cfg.SaveKeyRef(db, table, "")
	}
	return nil
}

// tierKeyFrom is what the tier's "API key from" shows: the Keystore key it
// names; else one that fits, offered when it holds no key; else None when it
// holds none and may go without; else its own.
func tierKeyFrom(db Database, table string, cfg LLMProviderConfig) string {
	if id := TierKeystoreRef(db, table); id != "" {
		return id
	}
	if id := cfg.DefaultKeystoreFor(db, table); id != "" {
		return id
	}
	if !HasKey(db, table) && cfg.KeyOptional() {
		return keyNone
	}
	return keyOwn
}

// formTierKey fills cfg's key for a Test or a model list: the one typed, else
// the tier's own stored one, never the other tier's, and only while it was
// given for the address cfg goes to.
func (a *AdminApp) formTierKey(table, typed string, cfg *LLMProviderConfig) error {
	if k := strings.TrimSpace(typed); k != "" && k != secretUnchanged {
		cfg.UseKey(k)
		return nil
	}
	return cfg.LoadKey(a.db, table)
}

// tierProviders are the providers a tier runs on, by the name its
// provider setting stores; a peer offering models is peer:<name>.
var tierProviders = map[string]bool{"anthropic": true, "openai": true, "gemini": true, "bedrock": true,
	"ollama": true, "llama.cpp": true, "vllm": true, "mlx": true, "lmstudio": true}

// tierProviderOK refuses a provider a tier cannot run on: anything but a
// built-in provider, a peer, or none (the lead's "use primary").
func tierProviderOK(provider string) error {
	p := strings.TrimSpace(provider)
	if p == "" || tierProviders[p] || strings.HasPrefix(p, PeerProviderValue("")) {
		return nil
	}
	name, ok := media.LegacyConnection(p)
	if !ok {
		if _, found := GetConnector(RootDB, p); found {
			name, ok = p, true
		}
	}
	if ok {
		return fmt.Errorf("a tier no longer runs on a connection (%s): choose its provider, and give an address for an OpenAI- or Anthropic-compatible one", name)
	}
	return fmt.Errorf("%q is not a provider a tier runs on", p)
}

// liveJudgeDescription is what the Judge model is running as, or why it is
// not, and whether a failure has the checks on the worker for now.
func liveJudgeDescription() string {
	live, initErr, rest := LiveJudgeLLM()
	switch {
	case initErr != "":
		return "Not running: " + initErr + ". The checks run on the worker."
	case live == "":
		return "No Offload model: the checks run on the worker."
	}
	out := "Running now: " + live
	if time.Now().Before(rest) {
		out += ". It failed a call, so the checks run on the worker until " + rest.Format("15:04") + ", then try it again."
	}
	return out
}

// judgeCallRow is one check on the Judge model's list.
type judgeCallRow struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Help  string `json:"help"`
	On    bool   `json:"on"`
	// Tested is "untested" for a check with no check-test cases: no run
	// says how a model does on it before it is moved.
	Tested string `json:"tested,omitempty"`
}

// handleJudgeCalls is every check that may run on the Judge model, and
// whether it does.
func (a *AdminApp) handleJudgeCalls(c *jsonapi.Call) (any, error) {
	rows := []judgeCallRow{}
	tested := map[string]bool{}
	for _, ch := range checktest.Checks() {
		tested[ch.Key] = true
	}
	for _, jc := range JudgeCalls() {
		row := judgeCallRow{Key: jc.Key, Label: jc.Label, Help: jc.Help, On: JudgeCallOn(jc.Key)}
		if !tested[jc.Key] {
			row.Tested = "untested"
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// handleJudgeCallToggle switches check ?key= on or off for the Judge model:
// off, it stays on the worker. Every check is on until switched off.
func (a *AdminApp) handleJudgeCallToggle(c *jsonapi.Call, req struct {
	On bool `json:"on"`
}) (any, error) {
	key := strings.TrimSpace(c.R.URL.Query().Get("key"))
	known := false
	for _, jc := range JudgeCalls() {
		known = known || jc.Key == key
	}
	for _, ch := range checktest.Checks() {
		known = known || (ch.Key == key && ch.Structured)
	}
	if !known {
		return nil, jsonapi.BadRequest("no check named " + key)
	}
	// The pre-guard's switch is its own record, off until switched on, and
	// switching it on clears why it last turned itself off.
	if key == PreguardRoute {
		UpdatePreguard(func(r *PreguardRecord) {
			r.On = req.On
			if req.On {
				r.OffWhy = ""
			}
		})
		adminChange(c.R, activity.Settings, "Warden pre-guard: %s", map[bool]string{true: "on", false: "off"}[req.On])
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	var off []string
	a.db.Get(JudgeLLMTable, "off", &off)
	off = slices.DeleteFunc(off, func(k string) bool { return k == key })
	if !req.On {
		off = append(off, key)
	}
	a.db.Set(JudgeLLMTable, "off", off)
	adminChange(c.R, activity.Settings, "Offload model: %s %s", key, map[bool]string{true: "on", false: "off (stays on the worker)"}[req.On])
	return jsonapi.Empty(http.StatusNoContent), nil
}

// llmAdaptationRow is one model's refusal on the Models page: what it
// refused, what is sent instead, since when, and its own words.
type llmAdaptationRow struct {
	Model   string `json:"model"`
	What    string `json:"what"`
	Sends   string `json:"sends"`
	Since   string `json:"since"`
	Refusal string `json:"refusal,omitempty"`
	ID      string `json:"_id"`
	// Repairable marks a refusal gohort cannot adapt to on its own, which
	// gets Need help? (llm_override.go).
	Repairable bool `json:"repairable,omitempty"`
}

// handleLLMAdaptations lists every model moved off part of a request.
func (a *AdminApp) handleLLMAdaptations(c *jsonapi.Call) (any, error) {
	rows := []llmAdaptationRow{}
	for _, ad := range ListRequestAdaptations() {
		rows = append(rows, llmAdaptationRow{
			Model: ad.Subject, What: ad.What, Sends: ad.Sends,
			Since: ad.Since.Format(time.RFC3339), Refusal: ad.Refusal,
			ID: ad.Field + "|" + ad.Subject, Repairable: ad.Field == unmappedField,
		})
	}
	return rows, nil
}

// handleLLMAdaptationForget puts one model back on a field as configured:
// ?id=field|model, as the row carries it.
func (a *AdminApp) handleLLMAdaptationForget(c *jsonapi.Call, _ struct{}) (any, error) {
	field, model, ok := strings.Cut(c.R.URL.Query().Get("id"), "|")
	if !ok || field == "" || model == "" {
		return nil, jsonapi.BadRequest("expected ?id=field|model")
	}
	if !ForgetRequestAdaptation(field, model) {
		return nil, jsonapi.NotFound("nothing learned about " + model + " for " + field)
	}
	adminChange(c.R, activity.Settings, "forgot what %s refused (%s): it is sent as configured again", model, field)
	return map[string]bool{"ok": true}, nil
}

// billRoleRE is an IAM role's ARN, in any AWS partition.
var billRoleRE = regexp.MustCompile(`^arn:aws[a-z-]*:iam::\d{12}:role/[\w+=,.@/-]+$`)

// billRoleOK refuses a "Bill each person separately" value that is not a
// role's ARN, at the moment it is typed: anything else comes back from STS
// on the first call as a refusal naming nothing in the form.
func billRoleOK(role string) error {
	role = strings.TrimSpace(role)
	if role == "" || billRoleRE.MatchString(role) {
		return nil
	}
	if strings.Contains(role, ":inference-profile/") || strings.Contains(role, ":application-inference-profile/") {
		return fmt.Errorf("%q is an inference profile; Bill each person separately takes the ARN of an IAM role (arn:aws:iam::<account>:role/<name>)", role)
	}
	return fmt.Errorf("%q is not an IAM role's ARN (arn:aws:iam::<account>:role/<name>)", role)
}
