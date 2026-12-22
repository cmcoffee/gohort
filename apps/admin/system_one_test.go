package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/decide"
	"github.com/cmcoffee/gohort/core/service"
	"github.com/cmcoffee/snugforge/kvlite"
)

// System One is off until chosen under Models. Its choices are found, not
// set: a model is offered once it answers the test question right, and only
// while it is private; a connection that gives decisions is offered while
// its address is private; with every model declared private the rest are
// offered too, after, and marked; nothing is added from here. A finding is
// kept against what it was made on, asked again once that changes or a
// failure has stood a while, and a choice that is not set up or not private
// is refused.
// settleSystemOneChecks waits for the System One checks running in the
// background to finish, at a test's start and again at its end before its
// database is put back. A check started by one test (a page load, a save)
// writes what it found into RootDB when it ends, which may be the next
// test's: CI saw a status set by the next test overwritten, and its row
// read "being checked".
func settleSystemOneChecks(t *testing.T) {
	t.Helper()
	wait := func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			running := false
			systemOneChecking.Range(func(any, any) bool { running = true; return false })
			if !running {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Error("a background System One check was still running after 10s")
	}
	wait()
	t.Cleanup(wait)
}

func TestSystemOneIsChosenUnderModels(t *testing.T) {
	savedRoot, savedAuth := RootDB, AuthDB
	savedWorker, savedLead := SharedWorkerLLM(), SharedLeadLLM()
	RootDB = &DBase{Store: kvlite.MemStore()}
	adb := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return adb }
	t.Cleanup(func() {
		RootDB, AuthDB = savedRoot, savedAuth
		SetSharedLLMs(savedWorker, savedLead)
	})
	settleSystemOneChecks(t)
	// A worker on llama.cpp (no decisions) and a hosted Lead.
	adb.Set(LLMTable, "provider", "llama.cpp")
	adb.Set(LLMTable, "endpoint", "http://127.0.0.1:8080")
	adb.Set(LeadLLMTable, "provider", "anthropic")
	worker, lead := &FakeLLM{}, &FakeLLM{}
	SetSharedLLMs(worker, lead)

	a := &AdminApp{db: RootDB}
	sub := http.NewServeMux()
	a.registerSystemOneRoutes(sub)
	call := func(method, path, body string) map[string]any {
		w := httptest.NewRecorder()
		sub.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		var out map[string]any
		json.Unmarshal(w.Body.Bytes(), &out)
		if out == nil {
			out = map[string]any{"_code": float64(w.Code)}
		}
		return out
	}
	// A page shows what was found and never waits for a check, so each
	// reading here starts the checks due, waits for them, and reads again.
	values := func() []string {
		systemOneChoices()
		waitSystemOneChecks(t)
		var out []string
		for _, o := range systemOneChoices() {
			out = append(out, o.Value+"="+o.Label)
		}
		return out
	}
	if got := call("GET", "/"+systemOneSource, ""); got["provider"] != "" || got["_status"] != nil {
		t.Errorf("System One before it is chosen: %v", got)
	}
	for _, p := range []string{"jev", decide.ProviderJudge, decide.ProviderLead} {
		if got := call("POST", "/"+systemOneSource, `{"provider":"`+p+`"}`); got["_code"] != float64(http.StatusBadRequest) {
			t.Errorf("%s (not set up, or not private) was not refused: %v", p, got)
		}
	}
	if systemOneProvider() != "" {
		t.Error("a refused choice was stored")
	}
	if got := strings.Join(values(), " | "); got != "=Off | server=vLLM | server_llamacpp=llama.cpp (untested) | server_ollama=Ollama (untested)" {
		t.Errorf("with no model that answers and no connection: %s", got)
	}
	if worker.Calls() == 0 || lead.Calls() != 0 {
		t.Errorf("the private worker must be asked and the hosted Lead never (%d, %d asks)", worker.Calls(), lead.Calls())
	}

	// Connections on a private and on a public address.
	native := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		native++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"answers":{"d":{"probabilities":{"o00":0.9,"o01":0.1}}},"diagnostics":{"d":{"label_mass":1}}}`)
	}))
	defer srv.Close()
	conn := func(name, base string) {
		spec := `{"provider":{"transport":"http","base_url":"` + base + `","auth":{"none":true},
			"operations":{"decide":{"method":"POST","path":"/systemone","body":{"state":"{state}","questions":{"d":{"type":"choice","instructions":"{ask}","criteria":"{criteria}"}}}}}},
			"provides":[{"capability":"decide.choice","steps":[{"call":"decide"}],
			"output":{"probabilities":{"path":"answers.d.probabilities","as":"json"},"label_mass":{"path":"diagnostics.d.label_mass"}}}]}`
		if err := SaveConnector(RootDB, Connector{Name: name, Kind: service.Kind, Spec: json.RawMessage(spec)}); err != nil {
			t.Fatal(err)
		}
	}
	conn("home-system-one", srv.URL+"/v1")
	conn("far-system-one", "http://203.0.113.5/v1")
	got := strings.Join(values(), " | ")
	if !strings.HasPrefix(got, "=Off | server=vLLM | server_llamacpp=llama.cpp (untested) | server_ollama=Ollama (untested) | home-system-one=") || strings.Contains(got, "far-system-one") ||
		strings.Contains(got, "worker=") || strings.Contains(got, "lead=") || strings.Contains(got, "Add another") {
		t.Errorf("the private choices: %s", got)
	}
	SetAllLLMsPrivate(true)
	got = strings.Join(values(), " | ")
	if !strings.Contains(got, "home-system-one=") || !strings.Contains(got, "far-system-one=") ||
		strings.Index(got, "far-system-one") < strings.Index(got, "home-system-one") || !strings.Contains(got, "(allowed: every model declared private)") {
		t.Errorf("with every model declared private, the rest after the private ones and marked: %s", got)
	}
	SetAllLLMsPrivate(false)

	call("POST", "/"+systemOneSource, `{"provider":"home-system-one"}`)
	call("GET", "/"+systemOneSource, "")
	waitSystemOneChecks(t)
	got2 := call("GET", "/"+systemOneSource, "")
	if got2["provider"] != "home-system-one" || !strings.Contains(asText(got2["_status"]), "Working:") {
		t.Errorf("a connection chosen: %v", got2)
	}
	if decide.Model() == nil {
		t.Error("the chosen connection does not answer decisions")
	}
	// Kept against what it was made on; a failure is asked again after a
	// while, and a finding about something else at once.
	var st systemOneStatus
	RootDB.Get(systemOneTable, "status:home-system-one", &st)
	st.OK, st.Err = false, "an older finding"
	RootDB.Set(systemOneTable, "status:home-system-one", st)
	if got := call("GET", "/"+systemOneSource, ""); !strings.Contains(asText(got["_status"]), "an older finding") {
		t.Errorf("a recent finding was not kept: %v", got["_status"])
	}
	st.At = time.Now().Add(-2 * systemOneRecheck)
	RootDB.Set(systemOneTable, "status:home-system-one", st)
	// Shown as it stands while it is asked again in the background, and the
	// new finding is what the next load shows.
	if got := call("GET", "/"+systemOneSource, ""); !strings.Contains(asText(got["_status"]), "an older finding") {
		t.Errorf("a page waited for the check instead of showing the finding it had: %v", got["_status"])
	}
	waitSystemOneChecks(t)
	if got := call("GET", "/"+systemOneSource, ""); strings.Contains(asText(got["_status"]), "an older finding") {
		t.Error("a failure that has stood a while was not asked again")
	}
	RootDB.Get(systemOneTable, "status:home-system-one", &st)
	st.Of, st.Err, st.OK = "a connection that is no longer set", "an older finding", false
	RootDB.Set(systemOneTable, "status:home-system-one", st)
	if got := call("GET", "/"+systemOneSource, ""); strings.Contains(asText(got["_status"]), "an older finding") || !strings.Contains(asText(got["_status"]), "Being checked now") {
		t.Errorf("a finding about something else was shown as current, or the new check not said: %v", got["_status"])
	}
	waitSystemOneChecks(t)
	if got := call("GET", "/"+systemOneSource, ""); !strings.Contains(asText(got["_status"]), "Working:") {
		t.Errorf("after the check: %v", got["_status"])
	}
	// A connection is chosen and tested the same way.
	call("POST", "/"+systemOneSource, `{"provider":"home-system-one"}`)
	if systemOneProvider() != "home-system-one" {
		t.Fatal("a private connection could not be chosen")
	}
	if test := call("POST", "/"+systemOneSource+"/test", `{"provider":"home-system-one"}`); test["ok"] != true {
		t.Errorf("Test of the connection: %v", test)
	}
	if got := call("POST", "/"+systemOneSource, `{"provider":"far-system-one"}`); got["_code"] != float64(http.StatusBadRequest) {
		t.Errorf("a connection on a public address was not refused: %v", got)
	}

	// Router shadows show once a machine step has been shadowed.
	if got := call("GET", "/"+systemOneSource, ""); got["_shadows"] != nil {
		t.Errorf("router shadows before any: %v", got["_shadows"])
	}
	RootDB.Set(decide.ShadowTable, "m\x00route", decide.ShadowTally{Machine: "m", Step: "route", Agreed: 3})
	if got := call("GET", "/"+systemOneSource, ""); !strings.Contains(asText(got["_shadows"]), "m, step route: sure 3 of 3 times") {
		t.Errorf("router shadows: %v", got["_shadows"])
	}

	found := false
	for _, tab := range adminLayout {
		for _, s := range tab.sections {
			found = found || (tab.tab == "Models" && s == "System One")
		}
	}
	if !found {
		t.Error("System One is not a section of the Models tab")
	}
}

// waitSystemOneChecks waits for the checks running in the background.
func waitSystemOneChecks(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		n := 0
		systemOneChecking.Range(func(_, _ any) bool { n++; return true })
		if n == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("a System One check did not finish")
}

// A decision server is set by its fields: the address is required and must
// be private, the model is listed from the server, the key is kept for the
// address and sent, and Test asks the form's values through /v1/systemone
// without a chat, keeping what it found only for what is saved. Choosing it
// turns System One on where an older mode left it out.
func TestADecisionServerIsSetUpUnderSystemOne(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })
	settleSystemOneChecks(t)
	SetOffloadMode(OffloadModelOnly)

	var bearer []string
	chats := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			w.Write([]byte(`{"data":[{"id":"decision","root":"/models/Decision-8B"}]}`))
		case strings.HasSuffix(r.URL.Path, "/systemone"):
			bearer = append(bearer, r.Header.Get("Authorization"))
			w.Write([]byte(`{"answers":{"d":{"probabilities":{"o00":0.98,"o01":0.02}}},"diagnostics":{"d":{"label_mass":1}}}`))
		default:
			chats++
			http.Error(w, "no", 500)
		}
	}))
	defer srv.Close()
	a := &AdminApp{db: RootDB}
	sub := http.NewServeMux()
	a.registerSystemOneRoutes(sub)
	call := func(path, body string) (map[string]any, int) {
		t.Helper()
		w := httptest.NewRecorder()
		sub.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader(body)))
		var out map[string]any
		if json.Unmarshal(w.Body.Bytes(), &out) != nil {
			out = map[string]any{"_body": w.Body.String()}
		}
		return out, w.Code
	}
	addr := srv.URL + "/v1"

	if _, code := call("/"+systemOneSource, `{"provider":"server","server_endpoint":"http://203.0.113.5/v1","server_model":"decision"}`); code < 400 {
		t.Error("a decision server at a public address was saved")
	}
	if systemOneProvider() != "" {
		t.Fatal("a refused decision server was chosen")
	}
	// Chosen before its address is typed (the select saves first): kept,
	// unused, and the status says what is missing.
	if _, code := call("/"+systemOneSource, `{"provider":"server"}`); code >= 400 || systemOneProvider() != decide.ProviderServer {
		t.Fatalf("choosing a decision server before its address: %d", code)
	}
	if decide.Model() != nil {
		t.Error("a decision server with no address answers")
	}
	if got := checkSystemOne(t.Context(), decide.ProviderServer); got.OK || !strings.Contains(got.Err, "no server address") {
		t.Errorf("a decision server with no address: %+v", got)
	}

	out, _ := call("/"+systemOneSource+"/models", `{"provider":"server","server_endpoint":"`+addr+`"}`)
	if fmt.Sprint(out["suggestions"]) != "[decision]" {
		t.Errorf("List models: %+v", out)
	}

	// Test before saving: the form's address, not kept.
	out, _ = call("/"+systemOneSource+"/test", `{"provider":"server","server_endpoint":"`+addr+`","server_model":"decision"}`)
	if out["ok"] != true || !strings.Contains(fmt.Sprint(out["message"]), "native") {
		t.Errorf("Test of the form's decision server: %+v", out)
	}
	var st systemOneStatus
	if RootDB.Get(systemOneTable, "status:"+decide.ProviderServer, &st); st.OK || !strings.Contains(st.Err, "no server address") {
		t.Errorf("an unsaved Test was kept as the choice's finding: %+v", st)
	}

	if out, code := call("/"+systemOneSource, `{"provider":"server","server_endpoint":"`+addr+`","server_model":"decision","api_key_from":"`+keyOwn+`","api_key":"sk-decision-0123456789"}`); code >= 400 {
		t.Fatalf("saving the decision server: %d %+v", code, out)
	}
	cfg, err := decide.ServerConfig()
	if systemOneProvider() != decide.ProviderServer || cfg.Endpoint != addr || cfg.Model != "decision" || cfg.APIKey != "sk-decision-0123456789" || err != nil {
		t.Fatalf("kept: %q, %+v, %v", systemOneProvider(), cfg, err)
	}
	if !OffloadUses(MapSystemOne) {
		t.Errorf("choosing System One left the mode at %q", OffloadMode())
	}
	if got := checkSystemOne(t.Context(), decide.ProviderServer); !got.OK || !got.Native {
		t.Errorf("the saved decision server: %+v", got)
	}
	if last := bearer[len(bearer)-1]; last != "Bearer sk-decision-0123456789" {
		t.Errorf("the key was sent as %q", last)
	}
	if chats != 0 {
		t.Errorf("%d chat(s) reached the decision server", chats)
	}
	got, _ := a.handleSystemOne(nil)
	if g := got.(map[string]any); g["server_endpoint"] != addr || g["server_model"] != "decision" || !strings.Contains(fmt.Sprint(g["_kept_key"]), "6789") {
		t.Errorf("the form read back: %+v", g)
	}
}

// llama.cpp and Ollama are offered beside vLLM, each the decision server
// with its kind: chosen by its own value, kept as the server and the kind,
// read back as the value chosen, asked through /v1/systemone with the model
// named (Ollama requires it) and with no label mass (neither sends one), and
// named by its kind. A vLLM server's identity is as it was before kinds, so
// its findings and mappings stand.
func TestLlamaCppAndOllamaAnswerSystemOneAsServers(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })
	settleSystemOneChecks(t)
	var models []string
	chats := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			chats++
		}
		if !strings.HasSuffix(r.URL.Path, "/v1/systemone") {
			http.Error(w, "no", 404)
			return
		}
		var req struct {
			Model string `json:"model"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		models = append(models, req.Model)
		w.Write([]byte(`{"model":"nimble","answers":{"d":{"type":"choice","choice":"o00","probabilities":{"o00":0.97,"o01":0.03},"confidence":0.8}},"usage":{"input_tokens":90,"output_tokens":1}}`))
	}))
	defer srv.Close()
	a := &AdminApp{db: RootDB}
	sub := http.NewServeMux()
	a.registerSystemOneRoutes(sub)
	save := func(body string) {
		t.Helper()
		w := httptest.NewRecorder()
		sub.ServeHTTP(w, httptest.NewRequest("POST", "/"+systemOneSource, strings.NewReader(body)))
		if w.Code >= 400 {
			t.Fatalf("save %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	addr := srv.URL + "/v1"

	save(`{"provider":"server"}`)
	vllmID := decide.Identity(decide.ProviderServer)
	if strings.Contains(vllmID, "vllm") {
		t.Errorf("vLLM's identity changed with the kinds: %q", vllmID)
	}
	values := func() string {
		var v []string
		for _, o := range systemOneChoices() {
			v = append(v, o.Value+"="+o.Label)
		}
		return strings.Join(v, " | ")
	}
	if got := values(); !strings.Contains(got, "server=vLLM | server_llamacpp=llama.cpp (untested) | server_ollama=Ollama (untested)") {
		t.Errorf("the servers offered: %s", got)
	}

	for _, tc := range []struct{ value, kind, name string }{
		{"server_llamacpp", "llama.cpp", "llama.cpp"},
		{"server_ollama", "ollama", "Ollama"},
	} {
		save(`{"provider":"` + tc.value + `","server_endpoint":"` + addr + `","server_model":"nimble"}`)
		if systemOneProvider() != decide.ProviderServer || decide.ServerKind() != tc.kind {
			t.Fatalf("%s kept as %q, kind %q", tc.value, systemOneProvider(), decide.ServerKind())
		}
		got, _ := a.handleSystemOne(nil)
		if g := got.(map[string]any); g["provider"] != tc.value {
			t.Errorf("%s read back as %v", tc.value, g["provider"])
		}
		if id := decide.Identity(decide.ProviderServer); id == vllmID || !strings.Contains(id, tc.kind) {
			t.Errorf("%s's identity %q is not its own", tc.value, id)
		}
		st := checkSystemOne(t.Context(), decide.ProviderServer)
		if !st.OK || !st.Native {
			t.Errorf("%s: %+v", tc.value, st)
		}
		if line, _ := systemOneStatusRow(); !strings.HasPrefix(line, tc.name+": working") {
			t.Errorf("%s's status row: %q", tc.value, line)
		}
	}
	if len(models) == 0 || models[len(models)-1] != "nimble" {
		t.Errorf("the model was not named in the request: %q", models)
	}
	if chats != 0 {
		t.Errorf("%d chat(s) reached the server", chats)
	}
}

// System Status says what answers System One and how it is doing, names a
// saved "Use the Offload model" as retired, and reads Disabled when off.
func TestSystemStatusSaysHowSystemOneIs(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })
	settleSystemOneChecks(t)
	if line, st := systemOneStatusRow(); st != "" || line != "Disabled" {
		t.Errorf("off: %q %q", line, st)
	}
	RootDB.Set(systemOneTable, "provider", decide.ProviderServer)
	RootDB.Set(systemOneTable, "status:"+decide.ProviderServer, systemOneStatus{Of: decide.Identity(decide.ProviderServer), At: time.Now(), Err: "connection refused"})
	if line, st := systemOneStatusRow(); st != "bad" || !strings.HasPrefix(line, "vLLM: unavailable") || !strings.Contains(line, "connection refused") {
		t.Errorf("a decision server that fails: %q %q", line, st)
	}
	RootDB.Set(systemOneTable, "status:"+decide.ProviderServer, systemOneStatus{Of: decide.Identity(decide.ProviderServer), At: time.Now(), OK: true, Native: true, Conf: 0.98, TookMS: 40})
	if _, st := systemOneStatusRow(); st != "ok" {
		t.Errorf("a decision server that works: %q", st)
	}
	if line, _ := systemOneStatusRow(); line != "vLLM: working, 40 ms" {
		t.Errorf("a decision server that works says: %q", line)
	}
	// "Use the Offload model", saved before it was retired: nothing answers
	// it, said as a fault with what to do, and the select still shows it.
	RootDB.Set(systemOneTable, "provider", decide.ProviderJudge)
	if line, st := systemOneStatusRow(); st != "bad" || !strings.Contains(line, "Not answered") || !strings.Contains(line, "retired") {
		t.Errorf("the retired Offload choice: %q %q", line, st)
	}
	listed := false
	for _, o := range systemOneChoices() {
		listed = listed || (o.Value == decide.ProviderJudge && strings.Contains(o.Label, "retired"))
	}
	if !listed {
		t.Error("a saved retired choice is not listed as retired")
	}
	// Off is grey: off is a choice, not a fault.
	RootDB.Set(systemOneTable, "provider", "")
	if line, st := systemOneStatusRow(); st != "" || line != "Disabled" {
		t.Errorf("off: %q %q", line, st)
	}
}
