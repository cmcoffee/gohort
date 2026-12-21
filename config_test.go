package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/decide"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A tier is built with its key only while the key was given for the address
// the tier goes to: the worker's at the address it was saved for, the lead's
// pointed elsewhere since, with none.
func TestATierIsBuiltWithTheKeyForItsAddress(t *testing.T) {
	saved := global.db
	t.Cleanup(func() { global.db = saved })
	db := &DBase{Store: kvlite.MemStore()}
	global.db = db

	db.Set(LLMTable, "provider", "openai")
	db.Set(LLMTable, "endpoint", "https://api.groq.example/openai/v1")
	LLMProviderConfig{Provider: "openai", Endpoint: "https://api.groq.example/openai/v1"}.SaveKey(db, LLMTable, "gsk-worker-key-0000")
	if got := dbcfg.llm(); got.APIKey != "gsk-worker-key-0000" {
		t.Errorf("the worker's key: %q", got.APIKey)
	}

	db.Set(LeadLLMTable, "provider", "anthropic")
	LLMProviderConfig{Provider: "anthropic"}.SaveKey(db, LeadLLMTable, "sk-ant-lead-key-0000")
	db.Set(LeadLLMTable, "endpoint", "https://gateway.example/anthropic")
	if got := dbcfg.leadLLM(); got.APIKey != "" {
		t.Errorf("the lead's key went to an address it was not given for: %q", got.APIKey)
	}
}

// The Judge model is built with thinking off, whatever is stored: a check
// that asks to think goes to the worker, and a model that thinks by default
// would otherwise think through every check that forgot to say so. It is
// also built as a server of its own, outside the worker's queue.
func TestTheJudgeModelNeverThinks(t *testing.T) {
	saved := global.db
	t.Cleanup(func() { global.db = saved })
	db := &DBase{Store: kvlite.MemStore()}
	global.db = db
	db.Set(JudgeLLMTable, "provider", "vllm")
	db.Set(JudgeLLMTable, "disable_thinking", false)
	got := dbcfg.judgeLLM()
	if !got.DisableThinking || !got.SeparateServer {
		t.Errorf("the Judge model's config: thinking disabled %v, its own server %v", got.DisableThinking, got.SeparateServer)
	}
}

// A bare `gohort serve` listens where --setup said it would: the saved
// address, else :8080. An address given on the command line wins.
func TestServeListensWhereSetupSaid(t *testing.T) {
	savedDB := global.db
	prev := global.cfg.Get(cfgWebSection, "addr")
	t.Cleanup(func() {
		global.db = savedDB
		_ = global.cfg.Set(cfgWebSection, "addr", prev)
	})
	prevFlag := global.cfg.Get(cfgWebSection, listenAddrForServe)
	t.Cleanup(func() { _ = global.cfg.Set(cfgWebSection, listenAddrForServe, prevFlag) })
	global.db = nil
	_ = global.cfg.Set(cfgWebSection, "addr", "127.0.0.1:8181")
	_ = global.cfg.Set(cfgWebSection, listenAddrForServe, "")
	if got := serveAddr(""); got != ":8080" {
		t.Errorf("an address saved before setup promised to use it moved the server: %q", got)
	}
	_ = global.cfg.Set(cfgWebSection, listenAddrForServe, "yes")
	if got := serveAddr(""); got != "127.0.0.1:8181" {
		t.Errorf("with an address saved for serve: %q", got)
	}
	if got := serveAddr(" :9000 "); got != ":9000" {
		t.Errorf("with an address given: %q", got)
	}
	_ = global.cfg.Set(cfgWebSection, "addr", "")
	if got := serveAddr(""); got != ":8080" {
		t.Errorf("with none saved: %q", got)
	}
}

// A brand-new install's users get Agents and Knowledge; an install with
// accounts, or whose default apps were ever saved (even as none), keeps its
// own.
func TestANewInstallsUsersGetAgentsAndKnowledge(t *testing.T) {
	fresh := &DBase{Store: kvlite.MemStore()}
	seedNewInstallApps(fresh)
	got := AuthResolveUserApps(fresh, AuthUser{Username: "pat"})
	if len(got) != 2 || got[0] != "/orchestrate" || got[1] != "/knowledge" {
		t.Errorf("a new install's user gets %v", got)
	}

	chosen := &DBase{Store: kvlite.MemStore()}
	AuthSetDefaultApps(chosen, []string{})
	seedNewInstallApps(chosen)
	if got := AuthGetDefaultApps(chosen); len(got) != 0 {
		t.Errorf("an administrator's empty list was replaced: %v", got)
	}

	existing := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(existing, "root", "pw", true)
	seedNewInstallApps(existing)
	if got := AuthGetDefaultApps(existing); len(got) != 0 {
		t.Errorf("an existing install's defaults changed: %v", got)
	}
}

// serve will not start while nobody has an account, since until somebody does
// anyone who reached it would make themselves its administrator; once an
// account exists it starts.
func TestServeRefusesWhileThereAreNoAccounts(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	if why := noAccountsRefusal(db); !strings.Contains(why, "No accounts yet") || !strings.Contains(why, "gohort --setup") {
		t.Errorf("with no accounts: %q", why)
	}
	AuthSetUser(db, "root", "pw", true)
	if why := noAccountsRefusal(db); why != "" {
		t.Errorf("with an account: %q", why)
	}
	src := func(name string) string {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if !strings.Contains(src("gohort.go"), "if why := noAccountsRefusal(global.db); why != \"\" {\n\t\t\tFatal(why)") {
		t.Error("serve does not refuse to start with no accounts")
	}
	if strings.Contains(src("config.go"), "blank to skip") {
		t.Error("setup still lets the administrator be skipped")
	}
}

// The server log rotates at the size the settings give and keeps the number
// of old files they give, and both read their defaults before the database
// is open.
func TestTheServerLogRotatesAsTheSettingsSay(t *testing.T) {
	if TuneInt(tuneLogFileMB) != 10 || TuneInt(tuneLogFilesKept) != 10 {
		t.Fatalf("defaults %d MB x %d, want 10 x 10", TuneInt(tuneLogFileMB), TuneInt(tuneLogFilesKept))
	}
	db := &DBase{Store: kvlite.MemStore()}
	db.Set(WebTable, tuneLogFileMB, float64(1))
	db.Set(WebTable, tuneLogFilesKept, float64(1))
	SetTunablesDB(db)
	t.Cleanup(func() { SetTunablesDB(nil) })

	path := filepath.Join(t.TempDir(), "server.log")
	w, err := openLogFile(path)
	if err != nil {
		t.Fatal(err)
	}
	chunk := []byte(strings.Repeat("x", 600<<10) + "\n")
	for i := 0; i < 6; i++ {
		if _, err := w.Write(chunk); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond) // a rotation runs beside the writes
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, one := os.Stat(path + ".1")
		_, two := os.Stat(path + ".2")
		if one == nil && os.IsNotExist(two) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after 3.6 MB at 1 MB x 1 kept: %s.1 exists=%v, %s.2 exists=%v", path, one == nil, path, two == nil)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st, err := os.Stat(path + ".1"); err != nil || st.Size() > 2<<20 {
		t.Errorf("the kept file is not one rotation's worth: %v %v", st, err)
	}
}

// Every server log opens through openLogFile, so none keeps a size and count
// of its own that the settings do not reach.
func TestEveryServerLogOpensAtTheSettings(t *testing.T) {
	src, err := os.ReadFile("config.go")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(src), "nfo.LogFile("); n != 1 {
		t.Errorf("nfo.LogFile is called %d times in config.go, want once, in openLogFile", n)
	}
	if n := strings.Count(string(src), "openLogFile(FormatPath("); n != 2 {
		t.Errorf("%d logs open through openLogFile, want 2 (the server log and the trace log)", n)
	}
}

// A decision model saved as the Offload model is loaded, found by the
// question it refuses, and taken out of use with why: its checks run on the
// worker. A chat model on vLLM stays.
func TestADecisionModelIsNotLoadedAsTheOffloadModel(t *testing.T) {
	saved, savedRoot := global.db, RootDB
	prev := JudgeLLM()
	live, initErr, _ := LiveJudgeLLM()
	t.Cleanup(func() {
		global.db, RootDB = saved, savedRoot
		SetSharedJudgeLLM(prev, false, live, initErr)
	})
	db := &DBase{Store: kvlite.MemStore()}
	global.db, RootDB = db, db
	decision := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/systemone") && decision {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":{"message":"this model reads the checkpoint's own prompt, so it takes no instructions or chat_template_kwargs"}}`))
			return
		}
		w.Write([]byte(`{"answers":{"d":{"probabilities":{"o00":0.9,"o01":0.1}}}}`))
	}))
	defer srv.Close()
	db.Set(JudgeLLMTable, "provider", "vllm")
	db.Set(JudgeLLMTable, "model", "decision")
	db.Set(JudgeLLMTable, "endpoint", srv.URL+"/v1")

	settled := func(want bool) bool {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, why, _ := LiveJudgeLLM(); (why == decide.DecidesOnlyNote) == want {
				return true
			}
		}
		return false
	}
	if err := reloadJudgeLLM(); err != nil {
		t.Fatal(err)
	}
	if !settled(true) || JudgeLLM() != nil {
		t.Fatal("a decision model stayed the Offload model")
	}
	decision = false
	if err := reloadJudgeLLM(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if !settled(false) || JudgeLLM() == nil {
		t.Error("a chat model on vLLM was taken out of use")
	}
}
