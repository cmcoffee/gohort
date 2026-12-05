package admin

// Repairing a model's requests: a refusal gohort cannot adapt to ("Something
// gohort cannot adapt to yet" under Learned from model refusals) gets Need
// help?, which opens the model's request override (core/reqoverride) beside an
// assistant. The assistant is told the model, its refusal and what an
// override can do; its one tool sends the model a short request with a draft
// override applied, a real call, and shows what came back. It proposes; the
// administrator saves. When the fix is not an edit to the request (a
// different way of asking, as Qwen4's decisions needed), it says so instead
// of forcing one.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/assist"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/reqoverride"
	"github.com/cmcoffee/gohort/core/ui"
)

// unmappedField is the adaptation field a refusal no learned field reads is
// kept under (core's fieldUnmapped).
const unmappedField = "unmapped"

func (a *AdminApp) registerLLMOverrideRoutes(sub *http.ServeMux) {
	sub.HandleFunc("/api/llm-overrides", jsonapi.Get(a.db, a.handleLLMOverrides, a.gate()))
	sub.HandleFunc("/api/llm-overrides/forget", jsonapi.Post(a.db, a.handleLLMOverrideForget, a.gate()))
	sub.HandleFunc("/api/llm-overrides/form", jsonapi.Get(a.db, a.handleLLMOverrideForm, a.gate()))
	sub.HandleFunc("/api/llm-overrides/save", jsonapi.Post(a.db, a.handleLLMOverrideSave, a.gate(), jsonapi.MaxBody(64<<10)))
	sub.HandleFunc("/api/llm-overrides/fix", assist.Handler(assist.Spec{
		Route: "app.admin.llm_override_fix", Label: "Models: repair a model's requests", App: "/admin",
		Allow: a.requireAdmin, About: llmOverrideFixAbout, Tools: llmOverrideFixTools, Web: true,
		PickLLM: llmOverrideFixLLM,
	}))
}

// llmOverrideRepairAction is a refusal row's Need help?: the override form
// beside its assistant, shown on refusals gohort cannot adapt to.
func llmOverrideRepairAction() ui.RowAction {
	form := ui.FormPanel{
		Source:      "api/llm-overrides/form?model={model}",
		PostURL:     "api/llm-overrides/save?model={model}",
		SubmitLabel: "Save",
		Fields: []ui.FormField{
			{Field: "model", Type: "readonly", Label: "Model"},
			{Field: "refusal", Type: "readonly", Label: "Its refusal"},
			{Field: "edits", Type: "textarea", Label: "Edits", Rows: 8,
				Help: "A JSON list of edits made to every request sent to this model: " +
					`{"op":"omit","path":"field"}, {"op":"set","path":"a.b","value":...}, {"op":"rename","path":"old","to":"new"}. An empty list removes the override.`},
			{Field: "reason", Type: "text", Label: "Why"},
		},
		Invalidate: []string{"api/llm-overrides", "api/llm-adaptations"},
		Assist:     true, AssistURL: "api/llm-overrides/fix?model={model}",
	}
	act := ui.AssistAction(needHelpLabel, ui.AssistPanel{
		Work: form, URL: "api/llm-overrides/fix?model={model}",
		Ask: "Why did this model refuse, and what edit to its requests would fix it?", Web: true,
		Intro: "It knows this model, its refusal and what an override can change, and runs on your other model where there is one. " +
			"It can send the model a short request with a draft override, a real call, to see whether the model takes it. " +
			"What it suggests fills the edits: nothing is saved until you save. Turn on web lookups to let it read the provider's documentation.",
		Placeholder: "Ask about it, or say what you know about the model...",
	})
	act.OnlyIf = "repairable"
	return act
}

// llmOverrideRow is one override, as the Models page lists it.
type llmOverrideRow struct {
	Model  string `json:"model"`
	Edits  string `json:"edits"`
	Reason string `json:"reason,omitempty"`
	By     string `json:"by,omitempty"`
	Since  string `json:"since"`
}

// handleLLMOverrides lists every model's request override.
func (a *AdminApp) handleLLMOverrides(c *jsonapi.Call) (any, error) {
	rows := []llmOverrideRow{}
	for _, o := range reqoverride.List(RootDB) {
		rows = append(rows, llmOverrideRow{Model: o.Model, Edits: describeOverrideOps(o.Ops), Reason: o.Reason, By: o.By,
			Since: o.Since.Format(time.RFC3339)})
	}
	return rows, nil
}

// describeOverrideOps is ops in words, one per edit.
func describeOverrideOps(ops []reqoverride.Op) string {
	var parts []string
	for _, op := range ops {
		switch op.Op {
		case "omit":
			parts = append(parts, "leave out "+op.Path)
		case "set":
			v, _ := json.Marshal(op.Value)
			parts = append(parts, "set "+op.Path+" to "+string(v))
		case "rename":
			parts = append(parts, "send "+op.Path+" as "+op.To)
		}
	}
	return strings.Join(parts, "; ")
}

// handleLLMOverrideForget removes ?model='s override.
func (a *AdminApp) handleLLMOverrideForget(c *jsonapi.Call, _ struct{}) (any, error) {
	model := strings.TrimSpace(c.R.URL.Query().Get("model"))
	if !reqoverride.Forget(RootDB, model) {
		return nil, jsonapi.NotFound("no override for " + model)
	}
	adminChange(c.R, activity.Settings, "removed the request override for %s", model)
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleLLMOverrideForm is ?model='s override for the repair form, with the
// refusal that brought it there.
func (a *AdminApp) handleLLMOverrideForm(c *jsonapi.Call) (any, error) {
	model := strings.TrimSpace(c.R.URL.Query().Get("model"))
	o, _ := reqoverride.Get(RootDB, model)
	ops := o.Ops
	if ops == nil {
		ops = []reqoverride.Op{}
	}
	edits, _ := json.MarshalIndent(ops, "", "  ")
	return map[string]any{"model": model, "refusal": modelRefusal(model), "edits": string(edits), "reason": o.Reason}, nil
}

// modelRefusal is model's latest refusal gohort could not adapt to, "" when
// there is none.
func modelRefusal(model string) string {
	for _, ad := range ListRequestAdaptations() {
		if ad.Field == unmappedField && ad.Subject == model {
			return ad.Refusal
		}
	}
	return ""
}

// handleLLMOverrideSave saves the repair form's edits on ?model=.
func (a *AdminApp) handleLLMOverrideSave(c *jsonapi.Call, body struct {
	Edits  string `json:"edits"`
	Reason string `json:"reason"`
}) (any, error) {
	model := strings.TrimSpace(c.R.URL.Query().Get("model"))
	var ops []reqoverride.Op
	if s := strings.TrimSpace(body.Edits); s != "" {
		if err := json.Unmarshal([]byte(s), &ops); err != nil {
			return nil, jsonapi.BadRequest("the edits are not a JSON list of edits: " + err.Error())
		}
	}
	o := reqoverride.Override{Model: model, Ops: ops, Reason: strings.TrimSpace(body.Reason), By: c.User}
	if err := reqoverride.Set(RootDB, o); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	if len(ops) == 0 {
		adminChange(c.R, activity.Settings, "removed the request override for %s", model)
		return map[string]any{"message": "Removed: every request goes to this model as gohort builds it."}, nil
	}
	// The refusal it answers is cleared, so a refusal that comes back after
	// the edit shows as new.
	ForgetRequestAdaptation(unmappedField, model)
	adminChange(c.R, activity.Settings, "set the request override for %s: %s", model, describeOverrideOps(ops))
	return map[string]any{"message": "Saved: every request to this model now carries these edits."}, nil
}

// llmOverrideFixAbout is what the repair assistant is told.
func llmOverrideFixAbout(r *http.Request) (string, error) {
	model := strings.TrimSpace(r.URL.Query().Get("model"))
	if model == "" {
		return "", fmt.Errorf("no model named")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "The model %q refused a request gohort sent it, in a way gohort cannot adapt to on its own. Its refusal:\n%s\n\n", model, modelRefusal(model))
	b.WriteString("gohort already adapts by itself to refusals it knows: thinking settings, reasoning effort and the words a chat template takes for it, output limits, sampling, pictures, and pre-started replies for quick decisions. This refusal is none of those.\n\n")
	b.WriteString("What can fix it here is a request override: edits made to every request sent to this model, as it goes out. " +
		`Each edit is {"op":"omit","path":"field"} to leave a field out, {"op":"set","path":"a.b","value":...} to set one (objects on the path are made), or {"op":"rename","path":"old","to":"new"}. ` +
		"Paths are dotted field names; a path into a list is not supported. The form's Edits field is the list, as JSON.\n\n")
	if o, ok := reqoverride.Get(RootDB, model); ok {
		edits, _ := json.Marshal(o.Ops)
		fmt.Fprintf(&b, "It already has an override: %s.\n\n", edits)
	}
	b.WriteString("Work out from the refusal which field the model refuses and what it wants instead, try a draft with try_override before proposing it, and fill Edits only with a draft the model took. " +
		"If the fix is not an edit to the request (the model needs a different way of asking, or the refusal is about content, size, access or the server), say so plainly and what would need to change in gohort, and leave Edits as it is.")
	return b.String(), nil
}

// llmOverrideFixTools is the repair assistant's one tool: a short real call
// to the model with a draft override.
func llmOverrideFixTools(r *http.Request) []AgentToolDef {
	model := strings.TrimSpace(r.URL.Query().Get("model"))
	return []AgentToolDef{{
		Tool: Tool{
			Name: "try_override",
			Description: "Send the model a short request (a one-word reply) with a draft override applied, and report whether it took it or what it refused. " +
				"A real call to the model. The draft is not saved.",
			Parameters: map[string]ToolParam{"edits": {Type: "string", Description: "The draft edits, as the JSON list the Edits field takes."}},
			Required:   []string{"edits"},
			Caps:       []Capability{CapRead},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			var ops []reqoverride.Op
			if err := json.Unmarshal([]byte(fmt.Sprint(args["edits"])), &ops); err != nil {
				return "", fmt.Errorf("the edits are not a JSON list of edits: %v", err)
			}
			if err := reqoverride.Validate(ops); err != nil {
				return "", err
			}
			return tryOverride(ctx, model, ops), nil
		},
	}}
}

// llmOverrideFixLLM is the model the repair assistant runs on: a tier other
// than the one running the broken model, so the assistant does not meet the
// refusal it is there to fix. nil (the shared worker) when no other tier is
// configured; a refusal that hits only some requests (decisions, pictures)
// still leaves that model able to talk it through.
func llmOverrideFixLLM(r *http.Request) LLM {
	broken := overrideTrialLLM(strings.TrimSpace(r.URL.Query().Get("model")))
	if broken == nil {
		return nil
	}
	for _, tier := range []LLM{SharedLeadLLM(), SharedWorkerLLM()} {
		if tier != nil && tier != broken {
			return tier
		}
	}
	return nil
}

// tryOverride sends model a short request with ops applied and says how it
// went. The tier whose running model names model takes the call.
func tryOverride(ctx context.Context, model string, ops []reqoverride.Op) string {
	llm := overrideTrialLLM(model)
	if llm == nil {
		return "No configured tier runs " + model + ", so it cannot be tried from here."
	}
	ctx, cancel := context.WithTimeout(reqoverride.WithTrial(ctx, model, ops), 90*time.Second)
	defer cancel()
	resp, err := llm.Chat(ctx, []Message{{Role: "user", Content: "Reply with the single word: ok"}}, WithMaxTokens(16))
	if err != nil {
		return "The model refused or failed with these edits: " + err.Error()
	}
	return "The model took the request with these edits and replied: " + strings.TrimSpace(resp.Content)
}

// overrideTrialLLM is the tier client running model, an identity as refusals
// are kept under ("provider/model"): the lead when its running model names
// the model part, else the worker when it does.
func overrideTrialLLM(model string) LLM {
	name := model
	if _, m, ok := strings.Cut(model, "/"); ok && m != "" {
		name = m
	}
	worker, lead := LiveLLMs()
	switch {
	case lead != "" && strings.Contains(lead, name) && SharedLeadLLM() != nil:
		return SharedLeadLLM()
	case worker != "" && strings.Contains(worker, name):
		return SharedWorkerLLM()
	}
	return nil
}
