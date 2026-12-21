package admin

// Models > System One: what answers gohort's quick decisions (core/decide),
// a pick among fixed answers read from a model's first token. Off until
// someone chooses it here. The choices are a decision server (a vLLM server
// asked through its /v1/systemone only, at an address and model set here),
// gohort's own models (the Offload, Worker or Lead model) that answer a
// known-answer question right, found by asking each rather than set, and
// connections already made that give decisions (decide.choice). None is
// added from here: a decision server is the one way to a decision model, and
// offering a template beside it was two ways to the same server, the second
// broken on a decision model. The map and the check tests sit with it: they are where
// System One earns the checks it answers.
//
// Private first. A decision sees what the checks see, messages and replies,
// so a model or connection that sends them to a third party is not offered,
// unless every model is declared private (Admin > Models); then it is,
// listed after the ones that are private in their own right, and marked.
//
// A model is asked by vLLM's own /v1/systemone where its server has one
// (vLLM 0.32+, started with --logprobs-mode raw_logprobs) and by gohort's own
// first-token reading where it does not; a connection is asked only its own
// way. Which, and whether it works at all, is kept against what was asked
// and asked again when that changes, or after a failure has stood a while.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/decide"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/service"
	"github.com/cmcoffee/gohort/core/ui"
)

const (
	systemOneTable  = decide.ConfigTable
	systemOneSource = "api/system-one"
	// systemOneJudge is the provider "Use the Judge model".
	systemOneJudge = decide.ProviderJudge
	// systemOneRecheck is how long a failed check stands before the page
	// asks again: a model that was down comes back with nothing changed.
	systemOneRecheck = 10 * time.Minute
	// systemOneAskTimeout bounds one known-answer question.
	systemOneAskTimeout = 20 * time.Second
)

// systemOneModels are gohort's own models System One can use, in the order
// offered.
var systemOneModels = []struct{ value, label, unset string }{
	{decide.ProviderJudge, "Use the Offload model", "no Offload model is set (Admin > Models > Decision Offloading)"},
	{decide.ProviderWorker, "Use the Worker model", "no Worker model is set (Admin > Models)"},
	{decide.ProviderLead, "Use the Lead model", "no separate Lead model is set (Admin > Models)"},
}

// systemOneStatus is what the last check of one choice found.
type systemOneStatus struct {
	Of     string    `json:"of"` // what was checked (systemOneIdentity)
	At     time.Time `json:"at"`
	OK     bool      `json:"ok"`
	Native bool      `json:"native,omitempty"`
	Conf   float64   `json:"confidence,omitempty"`
	TookMS int64     `json:"took_ms,omitempty"`
	Err    string    `json:"error,omitempty"`
	// Checking: never checked, and its first check is running now. Not
	// stored; only answered while it runs.
	Checking bool `json:"-"`
}

// line is the status as the section says it.
func (s systemOneStatus) line() string {
	if s.Checking {
		return "Being checked now: its test question is on its way. Reload in a moment for the result."
	}
	if !s.OK {
		return "Unavailable: " + s.Err + ". Checks use their full answers."
	}
	how := "gohort's own first-token reading (this vLLM has no /v1/systemone: it needs vLLM 0.32 or later, started with --logprobs-mode raw_logprobs)"
	if s.Native {
		how = "native, the server's own System One"
	}
	return fmt.Sprintf("Working: %s. The test question answered right at confidence %.2f in %d ms.", how, s.Conf, s.TookMS)
}

// short is the status as one short phrase, for a row with no room for
// line's sentence (System Status): the section's Status says the rest.
func (s systemOneStatus) short() string {
	switch {
	case s.Checking:
		return "being checked"
	case !s.OK:
		return "unavailable (" + s.Err + ")"
	case !s.Native:
		return fmt.Sprintf("working, %d ms (first-token reading)", s.TookMS)
	}
	return fmt.Sprintf("working, %d ms", s.TookMS)
}

// systemOneProvider is what answers decisions: "" (off), a model, or a
// connection.
func systemOneProvider() string { return decide.Chosen() }

// systemOneModel is choice's entry in systemOneModels, if it is a model.
func systemOneModel(choice string) (label, unset string, ok bool) {
	for _, m := range systemOneModels {
		if m.value == choice {
			return m.label, m.unset, true
		}
	}
	return "", "", false
}

// systemOneSet reports whether choice names something set up: a model
// configured, a decision server's address, or a connection that gives
// decisions.
func systemOneSet(choice string) bool {
	switch choice {
	case decide.ProviderServer:
		cfg, _ := decide.ServerConfig()
		return cfg.Endpoint != ""
	case decide.ProviderJudge:
		return JudgeLLM() != nil
	case decide.ProviderWorker:
		return SharedWorkerLLM() != nil
	case decide.ProviderLead:
		return LeadIsDistinct()
	}
	c, ok := GetConnector(RootDB, choice)
	return ok && service.Provides(c, service.DecideChoice)
}

// systemOneIdentity is what a check of choice was made on, so its finding is
// kept until that changes.
func systemOneIdentity(choice string) string { return decide.Identity(choice) }

// checkSystemOne asks choice a question with a known answer as a decision,
// and keeps what it found against what it asked. Nothing is asked of a
// choice that is not set up or not private.
func checkSystemOne(ctx context.Context, choice string) systemOneStatus {
	return checkSystemOneOn(ctx, choice, decide.For(choice), true)
}

// checkSystemOneOn is checkSystemOne asking m for choice, kept only when
// keep: a Test of a decision server's unsaved address asks that address,
// and what it found is not the kept choice's.
func checkSystemOneOn(ctx context.Context, choice string, m LLM, keep bool) systemOneStatus {
	st := systemOneStatus{Of: systemOneIdentity(choice), At: time.Now()}
	_, unset, isModel := systemOneModel(choice)
	ok, _, why := decide.Privacy(choice)
	if choice == decide.ProviderJudge && JudgeLLM() == nil {
		if _, initErr, _ := LiveJudgeLLM(); initErr != "" {
			unset = "the Offload model is not in use: " + initErr
		}
	}
	if !keep {
		ok = true
	}
	switch {
	case choice == decide.ProviderServer && keep && !systemOneSet(choice):
		st.Err = "no server address is set"
	case !systemOneSet(choice) && isModel:
		st.Err = unset
	case choice != decide.ProviderServer && !systemOneSet(choice):
		st.Err = fmt.Sprintf("no connection named %q gives System One decisions", choice)
	case !ok:
		st.Err = "it is not private (" + why + "), and only a private model may see what the checks see"
	case m == nil:
		st.Err = "it could not be set up"
	default:
		cctx, cancel := context.WithTimeout(ctx, systemOneAskTimeout)
		defer cancel()
		a, err := decide.Ask(cctx, m, decide.Question{
			State:   "The sky is clear and blue today.",
			Ask:     "What colour is the sky?",
			Options: []string{"blue", "green"},
		})
		switch {
		case err != nil:
			st.Err = err.Error()
		case !a.OK:
			st.Err = "the model put no weight on either answer's label"
		case a.Choice != 0:
			st.Err = fmt.Sprintf("it answered the test question wrong (P(blue)=%.2f)", a.Probs[0])
		default:
			st.OK, st.Native, st.Conf, st.TookMS = true, a.Native, a.Confidence, a.Took.Milliseconds()
		}
	}
	if keep && RootDB != nil {
		RootDB.Set(systemOneTable, "status:"+choice, st)
	}
	return st
}

// currentSystemOne is the last check of choice, asked again when what it
// names has changed since, or when it failed long enough ago.
//
// It never asks a model while a page waits: the Admin page built every tab's
// sections on every load, Overview included, and a choice not yet checked or
// last found not working (rechecked after systemOneRecheck) was asked its
// question there, holding the page for as long as the model took (1.35 s on
// Bedrock, up to systemOneAskTimeout). The finding kept is answered, and a
// check that is due runs in the background (one per choice at a time); a
// choice never checked answers as being checked.
func currentSystemOne(choice string) systemOneStatus {
	var st systemOneStatus
	have := RootDB != nil && RootDB.Get(systemOneTable, "status:"+choice, &st) && !st.At.IsZero() &&
		st.Of == systemOneIdentity(choice)
	if have && (st.OK || time.Since(st.At) < systemOneRecheck) {
		return st
	}
	checkSystemOneLater(choice)
	if have {
		return st
	}
	return systemOneStatus{Of: systemOneIdentity(choice), Checking: true}
}

// systemOneChecking are the choices whose check is running in the
// background, so a page loaded again meanwhile does not start another.
var systemOneChecking sync.Map

// checkSystemOneLater runs choice's check in the background, unless one is
// running. The check keeps what it found, for the next load to show.
func checkSystemOneLater(choice string) {
	if _, running := systemOneChecking.LoadOrStore(choice, true); running {
		return
	}
	go func() {
		defer systemOneChecking.Delete(choice)
		checkSystemOne(context.Background(), choice)
	}()
}

// systemOneChoices are the section's choices: Off; the models that answer
// the test right and the connections that give decisions, the private ones
// first and those allowed only because every model is declared private
// after, marked. The saved choice is always listed, so
// a choice that stopped working says so rather than vanishing.
func systemOneChoices() []ui.SelectOption {
	saved := decide.Chosen()
	found := make([]systemOneStatus, len(systemOneModels))
	var wg sync.WaitGroup
	for i, m := range systemOneModels {
		if ok, _, _ := decide.Privacy(m.value); !ok || !systemOneSet(m.value) {
			continue
		}
		wg.Add(1)
		go func(i int, choice string) {
			defer wg.Done()
			found[i] = currentSystemOne(choice)
		}(i, m.value)
	}
	wg.Wait()
	var own, allowed []ui.SelectOption
	place := func(o ui.SelectOption) {
		ok, isOwn, why := decide.Privacy(o.Value)
		switch {
		case !ok:
			o.Label += " (not private: unavailable)"
			o.Help = "Not offered: " + why + "."
			own = append(own, o)
		case isOwn:
			own = append(own, o)
		default:
			o.Label += " (allowed: every model declared private)"
			o.Help = strings.TrimSpace(o.Help + " Not private in its own right: " + why + ".")
			allowed = append(allowed, o)
		}
	}
	for i, m := range systemOneModels {
		works := found[i].OK
		// Being checked for the first time: offered, and said so, rather
		// than left out until the page is loaded again.
		if found[i].Checking {
			place(ui.SelectOption{Value: m.value, Label: m.label + " (checking)", Help: found[i].line()})
			continue
		}
		if !works && m.value != saved {
			continue
		}
		o := ui.SelectOption{Value: m.value, Label: m.label, Help: found[i].line()}
		if !works {
			if ok, _, _ := decide.Privacy(m.value); ok {
				o.Label += " (unavailable)"
			}
			if found[i].At.IsZero() {
				o.Help = ""
			}
		}
		place(o)
	}
	for _, o := range serviceProviderOptions(service.DecideChoice, "Decide") {
		if _, _, isModel := systemOneModel(o.Value); isModel || o.Value == decide.ProviderServer {
			continue // a connection named like a model would be read as the model
		}
		if _, isServer := serverChoice(o.Value); isServer {
			continue
		}
		if ok, _, _ := decide.Privacy(o.Value); !ok && o.Value != saved {
			continue
		}
		place(o)
	}
	out := append([]ui.SelectOption{{Value: "", Label: "Off"}}, systemOneServerOptions(saved)...)
	out = append(append(out, own...), allowed...)
	return out
}

// systemOneServer is a server that serves the System One API, offered under
// its own name as the tiers' providers are: each is the decision server
// (decide.ProviderServer) with its kind (decide.ServerKind), so the select
// gives each a value of its own and the save keeps the two apart.
type systemOneServer struct {
	value, kind, label, address, help string
}

// systemOneServers are the servers System One may be answered by: those
// with /v1/systemone. vLLM is the one tried with gohort; llama.cpp and
// Ollama are built to their docs and marked so until one is.
var systemOneServers = []systemOneServer{
	{decide.ProviderServer, "vllm", "vLLM", "http://host:8000/v1",
		"A vLLM server running a decision model (NVIDIA Nemotron Decision), at its own address: asked through its /v1/systemone only, never sent a chat."},
	{"server_llamacpp", "llama.cpp", "llama.cpp (untested)", "http://host:8080/v1",
		"A llama-server running a decision model (a ggml-org decision GGUF), asked through its /v1/systemone only. Built to llama.cpp's docs and not yet tried with gohort: Test tells you whether it answers."},
	{"server_ollama", "ollama", "Ollama (untested)", "http://host:11434/v1",
		"Ollama 0.35 or later running a decision model (Nimble, Tev1, Clef), asked through its /v1/systemone only. Built to Ollama's docs and not yet tried with gohort: Test tells you whether it answers."},
}

// name is the server as a person says it: its label, without the mark.
func (s systemOneServer) name() string { return strings.TrimSuffix(s.label, " (untested)") }

// serverChoice is the server a select value names, if it names one.
func serverChoice(value string) (systemOneServer, bool) {
	for _, s := range systemOneServers {
		if s.value == value {
			return s, true
		}
	}
	return systemOneServer{}, false
}

// keptServer is the kept decision server's entry, by its kind.
func keptServer() systemOneServer {
	k := decide.ServerKind()
	for _, s := range systemOneServers {
		if s.kind == k {
			return s
		}
	}
	return systemOneServers[0]
}

// serverValues are the select's values for the servers, for ShowWhen.
func serverValues() string {
	v := make([]string, len(systemOneServers))
	for i, s := range systemOneServers {
		v[i] = s.value
	}
	return strings.Join(v, "|")
}

// systemOneServerOptions are the servers, always offered: each is set up by
// the fields it shows, so it is not found by asking. The kept one, once set,
// has its status as its help, and an address that is not private is marked
// as a model is.
func systemOneServerOptions(saved string) []ui.SelectOption {
	kept := keptServer()
	var out []ui.SelectOption
	for _, s := range systemOneServers {
		o := ui.SelectOption{Value: s.value, Label: s.label, Help: s.help}
		if s.kind == kept.kind && systemOneSet(decide.ProviderServer) {
			if saved == decide.ProviderServer {
				o.Help = currentSystemOne(decide.ProviderServer).line()
			}
			switch ok, own, why := decide.Privacy(decide.ProviderServer); {
			case !ok:
				o.Label += " (not private: unavailable)"
				o.Help = "Not used: " + why + "."
			case !own:
				o.Label += " (allowed: every model declared private)"
			}
		}
		out = append(out, o)
	}
	return out
}

func (a *AdminApp) registerSystemOneRoutes(sub *http.ServeMux) {
	sub.HandleFunc("/"+systemOneSource, jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.handleSystemOne, a.gate()),
		"POST": jsonapi.Post(a.db, a.handleSystemOneSave, a.gate()),
	}.Serve)
	sub.HandleFunc("/"+systemOneSource+"/test", jsonapi.Post(a.db, a.handleSystemOneTest, a.gate()))
	sub.HandleFunc("/"+systemOneSource+"/models", jsonapi.Post(a.db, a.handleSystemOneModels, a.gate()))
}

// systemOneForm is the section's own fields; a connection's settings ride
// beside them (withSettings).
type systemOneForm struct {
	Provider string `json:"provider"`
	// The decision server's, shown when it is chosen.
	ServerEndpoint string `json:"server_endpoint"`
	ServerModel    string `json:"server_model"`
	APIKeyFrom     string `json:"api_key_from"`
	APIKey         string `json:"api_key,omitempty"`
}

// serverConfig is the decision server the form describes, with the key it
// typed, or else the kept one while it was given for this address (as a
// model tier's Test takes its key).
func (f systemOneForm) serverConfig() LLMProviderConfig {
	cfg := LLMProviderConfig{Provider: "vllm", SeparateServer: true,
		Endpoint: strings.TrimSpace(f.ServerEndpoint), Model: strings.TrimSpace(f.ServerModel)}
	if k := strings.TrimSpace(f.APIKey); k != "" && k != secretUnchanged {
		cfg.UseKey(k)
	} else if RootDB != nil {
		cfg.LoadKey(RootDB, systemOneTable)
	}
	return cfg
}

// keyChoice is what the form says of the decision server's key.
func (f systemOneForm) keyChoice() tierKeyChoice {
	return tierKeyChoice{from: f.APIKeyFrom, typed: f.APIKey}
}

// systemOneConnection is the connection choice names, or "" for a model, the
// decision server, or off.
func systemOneConnection(choice string) string {
	if _, _, isModel := systemOneModel(choice); isModel || choice == decide.ProviderServer {
		return ""
	}
	return chosenConnection(choice)
}

// handleSystemOne is the section: what answers decisions, how it is doing,
// the decision server's settings, and a chosen connection's.
func (a *AdminApp) handleSystemOne(c *jsonapi.Call) (any, error) {
	p := systemOneProvider()
	cfg, _ := decide.ServerConfig()
	shown := p
	if p == decide.ProviderServer {
		shown = keptServer().value
	}
	out := withValues(systemOneForm{Provider: shown, ServerEndpoint: cfg.Endpoint, ServerModel: cfg.Model,
		APIKeyFrom: tierKeyFrom(RootDB, systemOneTable, cfg)}, systemOneConnection(p), service.DecideChoice)
	if kept := cfg.KeptKey(RootDB, systemOneTable); kept != "" {
		out["_kept_key"] = kept
	}
	if p != "" {
		line := currentSystemOne(p).line()
		if !OffloadUses(MapSystemOne) {
			line = "Switched off by an earlier Decision Offloading setting: save here to use it.\n" + line
		}
		out["_status"] = line
	}
	var shadows []string
	for _, t := range decide.Shadows() {
		shadows = append(shadows, t.Line())
	}
	if len(shadows) > 0 {
		out["_shadows"] = strings.Join(shadows, "\n")
	}
	return out, nil
}

// handleSystemOneSave sets what answers decisions, the decision server's
// address, model and key, and a connection's settings. A choice that is not
// set up, or not private, is refused. Choosing one uses it: a mode that left
// System One out (Decision Offloading's old Use setting) is set to ask it.
func (a *AdminApp) handleSystemOneSave(c *jsonapi.Call, form withSettings[systemOneForm]) (any, error) {
	p := strings.TrimSpace(form.Form.Provider)
	if srv, ok := serverChoice(p); ok {
		p = decide.ProviderServer
		RootDB.Set(systemOneTable, decide.ServerKindKey, srv.kind)
		// Chosen before its address is typed (the select saves first): kept,
		// and unused until the address is set, Status saying so.
		cfg := form.Form.serverConfig()
		if own, why := ProviderLooksPrivate("vllm", cfg.Endpoint); cfg.Endpoint != "" && !own && !AllLLMsPrivate() {
			return nil, jsonapi.BadRequest("Not private (" + why + "): System One sees what the checks see, so the " + srv.name() + " server must be on this machine or its network, unless every model is declared private (Admin > Models)")
		}
		key := form.Form.keyChoice()
		if err := key.check(cfg); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
		RootDB.Set(systemOneTable, decide.ServerEndpointKey, cfg.Endpoint)
		RootDB.Set(systemOneTable, decide.ServerModelKey, cfg.Model)
		if err := key.save(RootDB, systemOneTable, cfg); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	}
	if p != "" && p != decide.ProviderServer {
		if !systemOneSet(p) {
			return nil, jsonapi.BadRequest("System One is off, vLLM, one of gohort's models, or a connection that gives decisions")
		}
		if ok, _, why := decide.Privacy(p); !ok {
			return nil, jsonapi.BadRequest("Not private (" + why + "): System One sees what the checks see, so it must be a private model or connection, unless every model is declared private (Admin > Models)")
		}
	}
	conn := systemOneConnection(p)
	if err := form.Settings.save(conn, service.DecideChoice); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	RootDB.Set(systemOneTable, "provider", p)
	if p != "" && !OffloadUses(MapSystemOne) {
		SetOffloadMode(offloadModeFor(OffloadUses(MapJudge), true))
	}
	acceptChanges(conn)
	what := p
	if p == "" {
		what = "off"
	}
	adminChange(c.R, activity.Settings, "System One: %s", what)
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleSystemOneTest checks the form's choice now, whatever was found
// before: a decision server at the form's address, model and key, and a
// connection with its settings as the form holds them.
func (a *AdminApp) handleSystemOneTest(c *jsonapi.Call, form withSettings[systemOneForm]) (any, error) {
	p := strings.TrimSpace(form.Form.Provider)
	if p == "" {
		p = systemOneProvider()
	}
	if p == "" {
		return testResultBody(false, "", "System One is off: choose what answers it first."), nil
	}
	ctx := c.R.Context()
	var st systemOneStatus
	if srv, ok := serverChoice(p); ok {
		p = decide.ProviderServer
		cfg := form.Form.serverConfig()
		m, err := decide.ServerLLM(cfg)
		if err != nil {
			return testResultBody(false, "", err.Error()+"."), nil
		}
		if own, why := ProviderLooksPrivate("vllm", cfg.Endpoint); !own && !AllLLMsPrivate() {
			return testResultBody(false, "", "Not asked: it is not private ("+why+"), and only a private model may see what the checks see."), nil
		}
		kept, _ := decide.ServerConfig()
		same := kept.Endpoint == cfg.Endpoint && kept.Model == cfg.Model && strings.TrimSpace(form.Form.APIKey) == "" &&
			srv.kind == decide.ServerKind()
		st = checkSystemOneOn(ctx, p, m, same && systemOneProvider() == p)
	} else {
		if conn := systemOneConnection(p); conn != "" {
			ctx = form.Settings.testContext(ctx, conn, service.DecideChoice)
		}
		st = checkSystemOne(ctx, p)
	}
	if !st.OK {
		return testResultBody(false, "", st.line()), nil
	}
	return testResultBody(true, st.line(), ""), nil
}

// handleSystemOneModels answers the decision server's List models: what the
// server at the form's address serves, so the model is picked by the name it
// is served as rather than guessed.
func (a *AdminApp) handleSystemOneModels(c *jsonapi.Call, form systemOneForm) (any, error) {
	cfg := form.serverConfig()
	if cfg.Endpoint == "" {
		return map[string]any{"error": "Give the server's address first."}, nil
	}
	choices, err := ListModels(c.R.Context(), cfg)
	if err != nil {
		return map[string]any{"error": "Could not list the models: " + err.Error()}, nil
	}
	note := "What the server serves. Pick the one it was started with (its --served-model-name)."
	if cur := strings.TrimSpace(form.ServerModel); cur != "" {
		note += currentModelNote(choices, cur)
	}
	list := make([]any, len(choices))
	for i, ch := range choices {
		list[i] = ch.Value
	}
	return map[string]any{"suggestions": list, "note": note}, nil
}

// systemOneSection is Models > System One: what answers it, then the map of
// which checks it (and the Offload model) answer, then their test cases.
func systemOneSection() ui.Section {
	fields := []ui.FormField{
		{Field: "provider", Label: "Answered by", Type: "select", Options: systemOneChoices(),
			Help:   "Off, a server running a decision model (vLLM, llama.cpp, Ollama), one of gohort's own models that answers System One, or a connection already made that does.",
			Detail: "vLLM, llama.cpp and Ollama are servers running a decision model, asked through their /v1/systemone and never sent a chat; llama.cpp and Ollama are built to their docs and marked untested until tried. A model is offered once it answers a test question right, and only while it is private: System One sees what the checks see, messages and replies. A model or connection that is not private is offered only when every model is declared private (Admin > Models), and then marked. A connection's settings (its address, its model, a key) are set here below it."},
		{Field: "server_endpoint", Label: "Server address", Type: "text", Placeholder: "http://host:port/v1", SaveOnBlur: true,
			ShowWhen: "provider:" + serverValues(),
			Help:     "Where the server listens, ending in /v1: vLLM usually on port 8000, llama.cpp 8080, Ollama 11434. On this machine or its network: System One sees what the checks see."},
		{Field: "server_model", Label: "Model", Type: "text", Placeholder: "its --served-model-name", SaveOnBlur: true,
			ShowWhen:          "provider:" + serverValues(),
			SuggestionsSource: systemOneSource + "/models", SuggestionsLabel: "List models",
			Help: "The name the server serves it as. List models asks the server."},
		{Field: "api_key_from", Label: "API key from", Type: "select", Default: keyOwn,
			ShowWhen:      "provider:" + serverValues(),
			OptionsSource: keystoreSource + "/choices?tier=1",
			Help:          "Only for a server started with --api-key: a key kept under Services > Keystore, or one kept here.",
			Detail:        "A key goes only to the address it was given for: change the address and give the key again."},
		{Field: "api_key", Label: "API key", Type: "password", Placeholder: "(leave blank to keep current)", SaveOnBlur: true,
			ShowWhen: "provider:" + serverValues() + ";api_key_from:" + keyOwn,
			Help:     "Stored encrypted, for the address above, and sent as a bearer token."},
		{Field: "_kept_key", Type: "readonly", Label: "Saved API key", ShowWhen: "provider:" + serverValues() + ";_kept_key"},
	}
	fields = append(fields, connectorSettingsFields(service.DecideChoice, "", "provider")...)
	fields = append(fields, ui.FormField{Field: "_status", Label: "Status", Type: "readonly", ShowWhen: "provider"},
		ui.FormField{Field: "_shadows", Label: "Router shadows", Type: "readonly", ShowWhen: "_shadows",
			Help:   "How System One does on machine steps that only choose where to go, asked beside each step and never deciding.",
			Detail: fmt.Sprintf("Sure means both asks (the options shown in order, then reversed) chose the route, the weaker with probability %.2f or more, the mark a route would need to stand on System One. Each step's own choice still decides; a router that is sure and agrees nearly every time on your traffic is one System One could take.", decide.RouteSure)})
	return ui.Section{
		Title:    "System One",
		Subtitle: "Quick decisions for gohort's checks: a pick among fixed answers, read in one pass of the prompt.",
		Detail: "A check asked as a System One decision gets its answer in one read of the prompt, with no reason written, and a confidence; it falls back to its full answer when that is not confident. " +
			"Off until chosen here. vLLM is the usual choice: a vLLM server running a decision model, asked only through its /v1/systemone. " +
			"gohort's own models are asked by vLLM's /v1/systemone where their server has one (vLLM 0.32 or later, started with --logprobs-mode raw_logprobs), and by gohort's own reading of the first token where it does not, which also needs vLLM. " +
			"A connection is a System One server reached through a connector. Status says which way it is answered, from a test question asked when this page opens after the choice changed; Test asks it again.\n\n" +
			"A check asks System One only once the map below shows its test cases all right there, twice in a row; until then it asks its full question. The check tests at the foot show each case's answers beside the full check's.",
		Body: ui.Stack{Children: []ui.Component{
			ui.FormPanel{
				Source:       systemOneSource,
				TestURL:      systemOneSource + "/test",
				TestLabel:    "Test",
				TestShowWhen: "provider",
				TestLink:     &ui.FormLink{Label: "Test the checks ↓", Href: "#" + checkTestsAnchor},
				Invalidate:   []string{"api/judge-llm/map", "api/judge-llm/mode"},
				Fields:       fields,
			},
			// Which checks System One (and the Offload model) answer, and
			// how each does on its cases: here, where they are earned.
			ui.Subsection{
				Title:    "Check Map",
				Subtitle: "A check asks System One first, or goes to the Offload model, only once its test cases came out all right there twice in a row. Everything else stays on the worker. A row's switch keeps that check on the worker whatever the map says.",
				Detail: "A mapping is kept against what earned it: System One's choice, the Offload model as it runs, and the check's own prompts. When any of those changes, that check goes back to the worker, and the map tests it again on its own a few minutes later. " +
					"A model that missed a case is not tested on it again until Map the checks (below) is pressed, so a check it cannot do does not cost a run every few minutes. " +
					"A check with no test cases is never mapped.",
				Body: judgeMapTable(),
			},
			checkTestsPanel(),
		}},
	}
}

// systemOneStatusRow is System One as System Status says it, with its state
// (ok, warn or bad; "" when it is off, which reads "Disabled" in grey). A
// decision model set as the Offload model, which is not used, is said here
// only while System One is set to use the Offload model (the way a decision
// model was reached before): otherwise the leftover is the Offload card's to
// say.
func systemOneStatusRow() (line, status string) {
	choice := decide.Chosen()
	if choice == "" {
		// Off is a choice, not a fault: grey, whatever else is set.
		return "Disabled", ""
	}
	if _, initErr, _ := LiveJudgeLLM(); initErr == decide.DecidesOnlyNote && choice == decide.ProviderJudge {
		return "Not answered: the Offload model is a decision model. Choose vLLM under Models > System One.", "bad"
	}
	return systemOneChoiceStatus(choice)
}

// systemOneChoiceStatus is how choice is doing, for systemOneStatusRow: one
// short line, "vLLM: working, 97 ms", as a status row has room for.
func systemOneChoiceStatus(choice string) (line, status string) {
	if choice == "" {
		return "Disabled", ""
	}
	name := systemOneChoiceName(choice)
	if n := []rune(name); strings.HasPrefix(name, "the ") {
		name = strings.ToUpper(string(n[4:5])) + string(n[5:])
	}
	if until, why, resting := decide.Resting(); resting {
		return fmt.Sprintf("%s: failed (%s), skipped until %s", name, why, until.Format("15:04")), "warn"
	}
	st := currentSystemOne(choice)
	switch {
	case st.Checking:
		return name + ": " + st.short(), "warn"
	case !st.OK:
		return name + ": " + st.short(), "bad"
	case !OffloadUses(MapSystemOne):
		return name + ": switched off by an earlier setting; save Models > System One", "warn"
	}
	return name + ": " + st.short(), "ok"
}
