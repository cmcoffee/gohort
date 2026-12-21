// First-run setup wizard — the guided flow at /admin/setup.
//
// A fresh install serves with no model configured: LLM setup used to live in
// the terminal `--setup` menu and never worked well there (no way to actually
// try the credentials, and a flat wall of tuning knobs next to the three
// settings that matter). It moved here instead, where the form can POST the
// unsaved values at a live endpoint and tell the operator whether the provider
// answers BEFORE anything is written.
//
// The wizard is deliberately thin. It writes through the SAME api/worker-llm
// endpoint the normal Worker LLM section uses, so there is one save path and
// one set of validation rules; the wizard is presentation over that endpoint,
// not a second way to configure a model. Everything it does not ask about
// (thinking budgets, no-think signals, context size, parallel caps, the Lead
// tier) keeps its default and is tuned afterward in the LLMs section.

package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/decide"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/core/service"
	"github.com/cmcoffee/gohort/core/textutil"
	"github.com/cmcoffee/gohort/core/ui"
)

// systemNeedsSetup reports whether this install has never had an LLM provider
// configured. That is the one setting without which nothing works, so it is
// the whole definition of "new system" here — an operator who has picked a
// provider is past first-run even if they never touched anything else.
//
// No model of ANY tier, not only no Worker. A system with a Lead or an Offload
// model set and its Worker cleared is not new, and sending it to a wizard
// that sets only the Worker hid the menu with the rest of the models exactly
// when someone needed them. That system gets a card on the dashboard instead
// (workerNotice).
func systemNeedsSetup(db Database) bool {
	if db == nil {
		return false
	}
	for _, table := range []string{LLMTable, LeadLLMTable, JudgeLLMTable} {
		var provider string
		db.Get(table, "provider", &provider)
		if strings.TrimSpace(provider) != "" {
			return false
		}
	}
	return true
}

// setupWizardPath is the wizard's absolute URL. Built from WebPath rather than
// written relative because it is used for a SERVER-side redirect: apps are
// mounted with http.StripPrefix, so r.URL.Path has already lost the "/admin"
// prefix by the time a handler sees it, and a relative target would resolve
// against the server root.
func (a *AdminApp) setupWizardPath() string { return a.WebPath() + "/setup" }

// handleSetupWizard serves the first-run wizard, and the skip affordance that
// dismisses it.
//
// Already-configured systems are bounced to the normal admin page instead of
// being shown the wizard. That is a correctness guard, not just tidiness: the
// wizard renders a subset of the Worker LLM record, so submitting it on a
// tuned system would write that subset over settings it never asked about.
func (a *AdminApp) handleSetupWizard(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r) {
		return
	}
	// Skip — record the dismissal against the user so it does not reappear on
	// their next visit, or on another device.
	// Not from a link on another site, which could dismiss an
	// administrator's setup without them seeing it.
	if r.URL.Query().Get("skip") == "1" && !netgate.CrossSite(r) {
		AuthSetFirstRunDismissed(AuthDB(), AuthCurrentUser(r), true)
		http.Redirect(w, r, a.WebPath()+"/", http.StatusFound)
		return
	}
	if !systemNeedsSetup(a.db) {
		http.Redirect(w, r, a.WebPath()+"/", http.StatusFound)
		return
	}
	a.renderSetupWizard(w, r)
}

// renderSetupWizard serves the guided form.
func (a *AdminApp) renderSetupWizard(w http.ResponseWriter, r *http.Request) {
	page := a.setupWizardPage()
	page.ServeHTTP(w, r)
}

// setupWizardPage builds the three-step guided form. Steps mirror the
// questions in the order an operator can answer them: what they are connecting
// to, which model, then a live check before committing. Split from the handler
// so the wiring (endpoints, field names, gating values) is assertable without
// standing up a server.
func (a *AdminApp) setupWizardPage() ui.Page {
	providerStep := ui.FormStep{
		Title: "Provider",
		Intro: "Pick where the model runs. A local server (Ollama, llama.cpp or vLLM) needs its address; Anthropic, OpenAI, Gemini and AWS Bedrock need their key. Another hosted model (OpenRouter, Groq and others) is OpenAI with its address: the address field offers them. You can add a second, higher-precision model later: this sets the one most work runs on.",
		Fields: withoutBilling(tierReach([]ui.FormField{
			{Field: "provider", Label: "Provider", Type: "select", Required: true, Options: LLMProviderOptions(false)},
		})),
	}

	modelStep := ui.FormStep{
		Title: "Model",
		Intro: "Name the model to use. Leave it blank to take the provider's default, which is a reasonable starting point if you are not sure.",
		Fields: []ui.FormField{
			{Field: "model", Label: "Model", Type: "text",
				Placeholder:       "e.g. qwen3.6-27b, claude-sonnet-5, us.anthropic.claude-opus-4-8",
				SuggestionsSource: "api/worker-llm/models", SuggestionsLabel: "List models",
				Help:   "List models asks the provider what it offers. For a local provider, the name the server knows it by (`ollama list`).",
				Detail: "On Bedrock, bare names get the `anthropic.` prefix added, giving anthropic.claude-opus-4-8. Many AWS accounts require a region-prefixed inference profile instead, such as us.anthropic.claude-opus-4-8, and deny a bare id. Anything already containing `anthropic.` is sent as typed."},
		},
	}

	checkStep := ui.FormStep{
		Title: "Check",
		Intro: "Press Test connectivity to send one short prompt with the settings above. This is a real request: it proves the endpoint answers, the credentials work, and the model name is valid. Nothing has been saved yet: Finish setup writes it.",
	}

	page := ui.Page{
		Title:     "Welcome to gohort",
		ShowTitle: true,
		MaxWidth:  "760px",
		Sections: []ui.Section{{
			Title:    "Connect a Language Model",
			Subtitle: "Nothing works without one, so it is the only thing first-run setup asks for.",
			Detail:   "Everything else has a working default you can tune afterward.",
			Body: ui.FormPanel{
				// Relative: resolved by the browser against /admin/setup, so
				// they land on /admin/api/... regardless of where the app is
				// mounted. Only the server-side redirects need WebPath().
				Source:         "api/worker-llm",
				PostURL:        "api/worker-llm",
				Method:         "POST",
				TestURL:        "api/worker-llm/test",
				TestLabel:      "Test connectivity",
				SubmitLabel:    "Finish setup",
				RedirectURL:    ".",
				RedirectTarget: "_self",
				Steps:          []ui.FormStep{providerStep, modelStep, checkStep},
			},
		}},
		ExtraHeadHTML: setupSkipLinkHTML(),
	}
	return page
}

// setupSkipLinkHTML adds a "Skip for now" escape hatch beside the page title.
// An operator who is only here to add a user should not be trapped in the
// wizard. Same deferred-mount pattern the orchestrate wizard uses: the header
// renders asynchronously, so poll for the title before inserting.
//
// No backticks — this lives in a Go raw string.
func setupSkipLinkHTML() string {
	return `<style>
#setup-skip-link{font-size:var(--fs-xs, 0.78rem);color:var(--text-mute);text-decoration:none;align-self:center;margin-left:.7rem;border:1px solid var(--border);border-radius:999px;padding:.2rem .65rem;white-space:nowrap}
#setup-skip-link:hover{color:var(--accent);border-color:var(--accent)}
@media (pointer: coarse){#setup-skip-link{display:inline-flex;align-items:center;min-height:var(--btn-h-sm, 2.25rem)}}
</style>
<script>
(function(){
  function mount(){
    var h = document.querySelector('.page-title, h1');
    if (!h) { requestAnimationFrame(mount); return; }
    if (document.getElementById('setup-skip-link')) return;
    var a = document.createElement('a');
    a.id = 'setup-skip-link';
    a.href = '?skip=1';
    a.textContent = 'Skip for now';
    a.title = 'Configure a model later under Admin, LLMs';
    h.appendChild(a);
  }
  requestAnimationFrame(mount);
})();
</script>`
}

// handleLLMTest runs a live one-shot chat against the posted (unsaved)
// settings for the tier stored in table, and reports whether the provider
// answered.
//
// It builds the LLM from the request body rather than from stored config on
// purpose: the whole point is to validate credentials BEFORE writing them, so
// an operator never saves a key that was going to fail. A blank api_key falls
// back to the stored one, matching the form's "blank means keep the existing
// key" convention.
func (a *AdminApp) handleLLMTest(table string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { a.testLLM(w, r, table) }
}

// testLLM checks one tier's form values: for a local server, what is actually
// at the endpoint (see probeModelServer), then whether it answers a chat. The
// key falls back to the tier's own stored one, never the other tier's.
func (a *AdminApp) testLLM(w http.ResponseWriter, r *http.Request, table string) {
	if !a.requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Provider    string `json:"provider"`
		Model       string `json:"model"`
		APIKey      string `json:"api_key"`
		Endpoint    string `json:"endpoint"`
		AWSRegion   string `json:"aws_region"`
		AWSProfile  string `json:"aws_profile"`
		BedrockAPI  string `json:"bedrock_api"`
		BillRole    string `json:"bill_role"`
		BillTagKey  string `json:"bill_tag_key"`
		BillShared  string `json:"bill_shared"`
		ContextSize int    `json:"context_size"`
		NativeTools bool   `json:"native_tools"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeTestResult(w, false, "", "invalid request body")
		return
	}
	if strings.TrimSpace(req.Provider) == "" {
		writeTestResult(w, false, "", "pick a provider first")
		return
	}
	cfg := LLMProviderConfig{
		Provider:   strings.TrimSpace(req.Provider),
		Model:      req.Model,
		Endpoint:   req.Endpoint,
		Region:     req.AWSRegion,
		Profile:    req.AWSProfile,
		BedrockAPI: req.BedrockAPI,
		BillRole:   strings.TrimSpace(req.BillRole),
		BillTagKey: strings.TrimSpace(req.BillTagKey),
		BillShared: strings.TrimSpace(req.BillShared),
		// Short deadlines: this is an interactive check, and a provider that
		// needs more than this to answer "ok" is not going to make a usable
		// chat surface anyway.
		ConnectTimeout: 10 * time.Second,
		RequestTimeout: 30 * time.Second,
	}
	if err := a.formTierKey(table, req.APIKey, &cfg); err != nil {
		writeTestResult(w, false, "", err.Error())
		return
	}
	// The model id, before anything tries to use it. A value carrying
	// invisible rubbish comes back from AWS as "the provided model identifier
	// is invalid" or "your account is not authorized", neither of which is
	// about the box it was typed into. Same guard the settings page applies;
	// this is the other door to the same field.
	if err := ValidateModelID(req.Provider, req.Model); err != nil {
		writeTestResult(w, false, "", err.Error())
		return
	}
	llm, err := NewLLMFromConfig(cfg)
	if err != nil {
		writeTestResult(w, false, "", err.Error())
		return
	}

	// Room for the handoff check after the hello: a handful of calls, each
	// under the 30s request timeout above.
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()

	// What is at the endpoint, said on success AND failure: a refused chat
	// from a server that turns out to be a different kind is half-diagnosed.
	serverNote := ""
	if LocalDialect(cfg.Provider) {
		probe := probeModelServer(ctx, cfg.Provider, cfg.Endpoint, cfg.APIKey)
		contextSize := req.ContextSize
		if table == JudgeLLMTable && contextSize <= 0 {
			// The Judge model has no context field: checks are a few thousand
			// tokens, well inside any server's own limit, which is its context.
			contextSize = probe.Context
		}
		serverNote = probe.describe(cfg.Provider, contextSize)
	}
	if table == JudgeLLMTable {
		a.testJudge(ctx, w, llm, cfg.Provider, req.Model, serverNote)
		return
	}
	// Billing each person separately, before the hello: the hello is signed
	// as the tester's session, and a role that cannot be taken on would send
	// it untagged without a word, which is what this is here to say.
	billNote := ""
	if err := billRoleOK(req.BillRole); err != nil {
		writeTestResult(w, false, "", err.Error())
		return
	}
	if tagged, err := cfg.BillingCheck(ctx, AuthCurrentUser(r)); err != nil {
		writeTestResult(w, false, "", "Billing each person separately FAILED, so calls would go out untagged: "+err.Error())
		return
	} else if tagged != "" {
		billNote = " Billing each person separately: " + tagged + "."
	}

	// From here the test takes several calls, so it says which one it is on:
	// a line per step, then the result line the form reads either way.
	partner, partnerName, partnerTools := handoffPartner(table)
	h := &handoffCheck{llm: llm, tools: ProviderHasNativeTools(req.Provider) || req.NativeTools,
		partner: partner, partnerName: partnerName, partnerTools: partnerTools}
	total, step := 1+h.stepCount(), 0
	progress := testProgress(w)
	h.onStep = func(name string) {
		step++
		progress(fmt.Sprintf("step %d of %d: %s", step, total, name))
	}
	h.begin("Connecting")

	started := time.Now()
	resp, err := llm.Chat(ctx,
		[]Message{{Role: "user", Content: "Reply with the single word: ok"}},
		WithMaxTokens(16), WithThink(false))
	if err != nil {
		writeTestResult(w, false, "", err.Error()+serverNote)
		return
	}
	took := time.Since(started).Round(time.Millisecond)

	model := resp.Model
	if model == "" {
		model = req.Model
	}
	if model == "" {
		model = "the provider default"
	}
	connected := "Connected: " + model + " answered in " + took.String() + "." + serverNote

	// Then the handoff check: the hello cannot see a model that refuses its
	// own tool call sent back, or one the other tier made.
	h.run(ctx)
	if r.Context().Err() != nil {
		return // cancelled from the page: nobody is reading
	}
	if ctx.Err() != nil {
		writeTestResult(w, false, "", connected+" The handoff check ran out of time:"+h.lines())
		return
	}
	if h.failed() {
		writeTestResult(w, false, "", connected+" The handoff check FAILED:"+h.lines())
		return
	}
	// The probes: what this model refuses of a request, learned now rather
	// than by the first real call that carries it (core/request_adapt.go).
	adapted := ProbeRequestFields(ctx, llm, func(i, n int, name string) {
		progress(fmt.Sprintf("probing %d of %d: %s", i, n, name))
	})
	writeTestResult(w, true, connected+billNote+" Handoff check:"+h.lines()+probeLine(adapted), "")
}

// probeLine is the Test result's word on the probes: what was adapted to,
// or that the model took every request as configured.
func probeLine(adapted []string) string {
	if len(adapted) == 0 {
		return " Probes: it took every request as configured."
	}
	return " Adapted to this model (Learned from model refusals): " + strings.Join(adapted, "; ") + "."
}

// DashboardNotices tells a fresh admin, on the page they actually land on,
// that no model is configured yet — and hands them the wizard.
//
// The wizard has always existed and always redirected... from the ADMIN app's
// root. Login redirects to "/", so the first admin met a grid of app cards,
// opened one, and watched it fail with no model, while the guided flow sat at
// a URL nothing had sent them to. This is the missing signpost, not a second
// wizard.
//
// Shown only to an admin (nobody else can fix it, and telling a regular user
// their deployment is broken helps no one) and only until a provider is saved
// or the wizard is dismissed — the same two conditions the redirect uses, read
// from the same helpers, so the notice and the redirect cannot disagree.
func (a *AdminApp) DashboardNotices(r *http.Request) []DashboardNotice {
	if a.db == nil || !AuthIsAdmin(AuthDB(), r) {
		return nil
	}
	return a.notices(AuthGetFirstRunDismissed(AuthDB(), AuthCurrentUser(r)))
}

// notices are the dashboard's cards for an admin, the first-run one unless
// dismissed.
func (a *AdminApp) notices(dismissed bool) []DashboardNotice {
	out := append(a.firstRunNotices(dismissed), a.llmNotices()...)
	if n, ok := a.staleNotice(); ok {
		out = append(out, n)
	}
	return out
}

// staleNotice is ONE card for every setting that needs setting again
// (service.StaleSettings): what each is, and a button to the first. It goes
// once they are set; each page says the same beside its choice.
func (a *AdminApp) staleNotice() (DashboardNotice, bool) {
	var pages []string
	for _, st := range service.StaleSettings(a.db) {
		if !slices.Contains(pages, st.Page) {
			pages = append(pages, st.Page)
		}
	}
	if len(pages) == 0 {
		return DashboardNotice{}, false
	}
	what := "1 setting needs"
	if len(pages) > 1 {
		what = fmt.Sprintf("%d settings need", len(pages))
	}
	return DashboardNotice{
		Text:   what + " setting again: " + strings.Join(pages, ", ") + ". Each reads as not set until it is, and its page says why.",
		Action: "Open " + pages[0],
		URL:    a.WebPath() + "/" + adminSectionLink(pages[0]),
	}, true
}

// llmNotices says, on the dashboard, when the lead is quietly not doing its
// work: it could not start, or most of its recent calls failed over to the
// worker. Invisible from a chat, where the only sign is answers getting worse.
func (a *AdminApp) llmNotices() []DashboardNotice {
	var out []DashboardNotice
	if n, ok := a.workerNotice(); ok {
		out = append(out, n)
	}
	if n, ok := a.unmappedRefusalNotice(time.Now()); ok {
		out = append(out, n)
	}
	if n, ok := a.leadNotice(); ok {
		out = append(out, n)
	}
	return out
}

// workerNotice is the card for a Worker that is not running on a system past
// first-run: none set while another model is, or one set that did not start.
// Not dismissable: nothing stands in for the Worker, so every turn stops
// until it is fixed in its settings.
func (a *AdminApp) workerNotice() (DashboardNotice, bool) {
	var provider string
	if a.db != nil {
		a.db.Get(LLMTable, "provider", &provider)
	}
	var text string
	switch e := WorkerInitError(); {
	case e != "":
		text = sentence(strings.ToUpper(e[:1])+e[1:]) + " Every turn stops until it does: the Lead never takes the Worker's place."
	case a.db != nil && strings.TrimSpace(provider) == "" && !systemNeedsSetup(a.db):
		text = "No Worker model is set, so every turn stops: the Lead never takes the Worker's place, and lead work falls back to it."
	default:
		return DashboardNotice{}, false
	}
	return DashboardNotice{
		Text:   text,
		Action: "Open Worker settings",
		URL:    a.WebPath() + "/" + adminSectionLink("Worker LLM"),
	}, true
}

// unmappedRefusalNotice is the card for a model refusing a setting of a
// request that gohort cannot adapt to yet, in the last week: calls carrying
// it fail until the request changes, so it is worth knowing about rather
// than finding in a log. Cleared by Forget on its row.
func (a *AdminApp) unmappedRefusalNotice(now time.Time) (DashboardNotice, bool) {
	var models []string
	for _, ad := range ListRequestAdaptations() {
		if ad.Unmapped && now.Sub(ad.Since) < 7*24*time.Hour {
			models = append(models, ad.Subject)
		}
	}
	if len(models) == 0 {
		return DashboardNotice{}, false
	}
	return DashboardNotice{
		Text: fmt.Sprintf("%s refused a setting of a request in a way gohort cannot adapt to yet, so calls carrying it fail. Its words are under Learned from model refusals.",
			strings.Join(models, ", ")),
		Action: "Open Models",
		URL:    a.WebPath() + "/" + adminSectionLink("Learned From Model Refusals"),
	}, true
}

// sentence ends s with a full stop unless it already ends in one (an error
// quoting a command often does, and "..". read as a typo on the dashboard).
func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasSuffix(s, ".") || strings.HasSuffix(s, "!") || strings.HasSuffix(s, "?") {
		return s
	}
	return s + "."
}

// leadNotice is ONE card for whatever is wrong with the lead. Its problems
// were separate cards, and they are rarely separate events: a model that
// cannot start goes on to fail its calls, so one fault put up two cards with
// the same button, reading like two things to fix.
func (a *AdminApp) leadNotice() (DashboardNotice, bool) {
	var says []string
	if e := strings.TrimSpace(LeadInitError()); e != "" {
		says = append(says, sentence(strings.ToUpper(e[:1])+e[1:]))
	}
	// The failures stop being news once the lead has worked several times
	// in a row since, or an admin dismissed them; a newer failure brings it
	// back. They stay counted on the Lead LLM settings either way.
	failing := false
	if st := LeadCalls(); st.RecentCalls >= 5 && st.RecentFailed*4 >= st.RecentCalls &&
		st.OKStreak < leadRecoveredAfter && st.LastFailure.After(st.Acknowledged) {
		text := fmt.Sprintf("The lead model failed %d of its last %d calls, so that work ran on the worker.", st.RecentFailed, st.RecentCalls)
		if st.TopError != "" {
			text += " Most often: " + sentence(st.TopError)
		}
		text += " " + leadLatest(st)
		says = append(says, text)
		failing = true
	}
	if len(says) == 0 {
		return DashboardNotice{}, false
	}
	n := DashboardNotice{
		Text:   strings.Join(says, " "),
		Action: "Open LLM settings",
		URL:    a.WebPath() + "/" + adminSectionLink("Lead LLM"),
	}
	// Dismiss is for the failures. A lead that cannot start is not dismissed:
	// it is fixed in its settings.
	if failing && strings.TrimSpace(LeadInitError()) == "" {
		n.Dismiss = a.WebPath() + "/api/lead-llm/dismiss"
	}
	return n, true
}

// leadLatest says when the lead last failed and last worked, so the notice
// shows whether it is failing now or recovering.
func leadLatest(st LeadCallStats) string {
	out := "Last failed at " + st.LastFailure.Format("15:04")
	switch {
	case st.LastSuccess.IsZero():
		return out + "; no call has worked yet."
	case st.LastSuccess.After(st.LastFailure):
		return out + fmt.Sprintf("; last worked at %s (%d in a row since).", st.LastSuccess.Format("15:04"), st.OKStreak)
	}
	return out + "; last worked at " + st.LastSuccess.Format("15:04") + ", before that."
}

// leadRecoveredAfter is how many lead calls in a row must work, after a
// failure, for the failures to stop showing on the dashboard.
const leadRecoveredAfter = 3

// firstRunNotices is the decision itself, separated from the request so it can
// be exercised without minting a session.
func (a *AdminApp) firstRunNotices(dismissed bool) []DashboardNotice {
	if dismissed || !systemNeedsSetup(a.db) {
		return nil
	}
	return []DashboardNotice{{
		Text:   "No language model is configured yet, so agents cannot run. Connecting one takes about a minute.",
		Action: "Set up a model",
		URL:    a.setupWizardPath(),
	}}
}

// testJudge is the Judge model's test: what the checks ask of it, not the
// tiers' tool-call handoff (checks never call tools, so that test's failures
// would read a working judge as broken). It answers, and it answers in JSON
// with thinking off, the way most checks ask.
func (a *AdminApp) testJudge(ctx context.Context, w http.ResponseWriter, llm LLM, provider, model, serverNote string) {
	// System One only, on vLLM: the model may be one that never writes, so it
	// is asked the way it will be used, a decision, and never a chat.
	if OffloadMode() == OffloadSystemOne && strings.EqualFold(strings.TrimSpace(provider), "vllm") {
		a.testJudgeDecides(ctx, w, llm, model, serverNote)
		return
	}
	started := time.Now()
	resp, err := llm.Chat(ctx,
		[]Message{{Role: "user", Content: `Is the sky usually blue on a clear day? Answer with JSON only: {"answer": "yes"} or {"answer": "no"}.`}},
		WithJSONMode(), WithThink(false), WithMaxTokens(64), WithTemperature(0))
	if err != nil {
		writeTestResult(w, false, "", err.Error()+serverNote)
		return
	}
	took := time.Since(started).Round(time.Millisecond)
	if resp.Model != "" {
		model = resp.Model
	}
	if model == "" {
		model = "the provider default"
	}
	var out struct {
		Answer string `json:"answer"`
	}
	text := strings.TrimSpace(resp.Content)
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.Answer == "" {
		writeTestResult(w, false, "", "Connected: "+model+" answered in "+took.String()+", but not in the JSON the checks need: "+textutil.Clip(text, 120)+"."+serverNote)
		return
	}
	adapted := ProbeRequestFields(ctx, llm, nil)
	writeTestResult(w, true, "Connected: "+model+" answered a check in "+took.String()+", in JSON with thinking off, as the checks ask."+serverNote+probeLine(adapted), "")
}

// testJudgeDecides tests an Offload model in System One only mode on vLLM:
// one decision with a known answer through its /v1/systemone, as System One
// asks it. No chat and no probes, which a decision model cannot answer.
func (a *AdminApp) testJudgeDecides(ctx context.Context, w http.ResponseWriter, llm LLM, model, serverNote string) {
	if model == "" {
		model = "the server's model"
	}
	started := time.Now()
	ans, err := decide.Ask(ctx, decide.NativeOnly(llm), decide.Question{
		State:   "The sky is clear and blue today.",
		Ask:     "What colour is the sky?",
		Options: []string{"blue", "green"},
	})
	took := time.Since(started).Round(time.Millisecond)
	switch {
	case err != nil:
		writeTestResult(w, false, "", "System One only: asked "+model+" a decision through its /v1/systemone, and "+err.Error()+"."+serverNote)
	case !ans.OK:
		writeTestResult(w, false, "", "System One only: "+model+" put no weight on either answer's label."+serverNote)
	case ans.Choice != 0:
		writeTestResult(w, false, "", fmt.Sprintf("System One only: %s answered the test question wrong (P(blue)=%.2f).", model, ans.Probs[0])+serverNote)
	default:
		writeTestResult(w, true, fmt.Sprintf("Connected: %s answered a decision in %s through its /v1/systemone (P(blue)=%.2f). In System One only mode that is all it is asked: no chat, no full checks.", model, took, ans.Probs[0])+serverNote, "")
	}
}

// withoutBilling is fields less billing each person separately: a first
// setup connects a model, and splitting the AWS bill by person is set
// afterwards on the tier, once there are people to split it by.
func withoutBilling(fields []ui.FormField) []ui.FormField {
	out := fields[:0:0]
	for _, f := range fields {
		if !strings.HasPrefix(f.Field, "bill_") {
			out = append(out, f)
		}
	}
	return out
}
