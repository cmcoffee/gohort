package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appassets"
	"github.com/cmcoffee/gohort/core/buildledger"
	"github.com/cmcoffee/gohort/core/decide"
	"github.com/cmcoffee/gohort/core/deps"
	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/gohort/core/outbound"
	"github.com/cmcoffee/gohort/core/replyguard"
	"github.com/cmcoffee/gohort/core/serverconf"
	"github.com/cmcoffee/gohort/core/tlsconf"
	"github.com/cmcoffee/snugforge/kvlite"
	"github.com/cmcoffee/snugforge/machineid"

	"github.com/cmcoffee/snugforge/nfo"
)

// DEFAULT_THINKING_BUDGET is the worker + lead default thinking budget when
// the operator hasn't set one — the Qwen 3.6 sweet spot in practice (the
// model card's 8192 is a safe ceiling, but 4096 is plenty for our worker).
// It also doubles as the hard ceiling for any per-agent/route budget
// (0 = unlimited / no ceiling).
const DEFAULT_THINKING_BUDGET = 4096

// dbCFG is a zero-value accessor for all persistent configuration stored in
// global.db. Callers use the package-level dbcfg variable; no initialization
// required. Adding a new config field means one new method here, not a new
// standalone function scattered across the file.
type dbCFG struct{}

var dbcfg dbCFG

func (d dbCFG) llm() LLMProviderConfig {
	var c LLMProviderConfig
	global.db.Get(LLMTable, "provider", &c.Provider)
	global.db.Get(LLMTable, "model", &c.Model)
	global.db.Get(LLMTable, "endpoint", &c.Endpoint)
	if err := c.LoadKey(global.db, LLMTable); err != nil {
		Warn("[llm] the worker tier: %v", err)
	}
	global.db.Get(LLMTable, "aws_region", &c.Region)
	global.db.Get(LLMTable, "aws_profile", &c.Profile)
	global.db.Get(LLMTable, "bedrock_api", &c.BedrockAPI)
	global.db.Get(LLMTable, "bill_role", &c.BillRole)
	global.db.Get(LLMTable, "bill_tag_key", &c.BillTagKey)
	global.db.Get(LLMTable, "bill_shared", &c.BillShared)
	global.db.Get(LLMTable, "context_size", &c.ContextSize)
	global.db.Get(LLMTable, "disable_thinking", &c.DisableThinking)
	c.ThinkingBudget = DEFAULT_THINKING_BUDGET
	global.db.Get(LLMTable, "thinking_budget", &c.ThinkingBudget)
	global.db.Get(LLMTable, "default_effort", &c.DefaultEffort)
	global.db.Get(LLMTable, "max_effort", &c.MaxEffort)
	global.db.Get(LLMTable, "no_images", &c.NoImages)
	global.db.Get(LLMTable, "native_tools", &c.NativeTools)
	global.db.Get(LLMTable, "ollama_max_parallel", &c.OllamaMaxParallel)
	global.db.Get(LLMTable, "llamacpp_max_parallel", &c.LlamacppMaxParallel)
	loadNoThinkConfig(LLMTable, &c)
	var timeout_seconds int
	global.db.Get(LLMTable, "request_timeout_seconds", &timeout_seconds)
	if timeout_seconds > 0 {
		c.RequestTimeout = time.Duration(timeout_seconds) * time.Second
	}
	return c
}

func (d dbCFG) leadLLM() LLMProviderConfig {
	var c LLMProviderConfig
	global.db.Get(LeadLLMTable, "provider", &c.Provider)
	global.db.Get(LeadLLMTable, "model", &c.Model)
	global.db.Get(LeadLLMTable, "endpoint", &c.Endpoint)
	if err := c.LoadKey(global.db, LeadLLMTable); err != nil {
		Warn("[llm] the lead tier: %v", err)
	}
	global.db.Get(LeadLLMTable, "aws_region", &c.Region)
	global.db.Get(LeadLLMTable, "aws_profile", &c.Profile)
	global.db.Get(LeadLLMTable, "bedrock_api", &c.BedrockAPI)
	global.db.Get(LeadLLMTable, "bill_role", &c.BillRole)
	global.db.Get(LeadLLMTable, "bill_tag_key", &c.BillTagKey)
	global.db.Get(LeadLLMTable, "bill_shared", &c.BillShared)
	global.db.Get(LeadLLMTable, "context_size", &c.ContextSize)
	global.db.Get(LeadLLMTable, "disable_thinking", &c.DisableThinking)
	c.ThinkingBudget = DEFAULT_THINKING_BUDGET
	global.db.Get(LeadLLMTable, "thinking_budget", &c.ThinkingBudget)
	global.db.Get(LeadLLMTable, "default_effort", &c.DefaultEffort)
	global.db.Get(LeadLLMTable, "max_effort", &c.MaxEffort)
	global.db.Get(LeadLLMTable, "no_images", &c.NoImages)
	global.db.Get(LeadLLMTable, "native_tools", &c.NativeTools)
	// Parallel limits load from LLMTable (the worker table) on purpose: they
	// describe the local inference server's slot count (Ollama / llama.cpp
	// --parallel), which is a single global property of the box, not a
	// per-tier setting. Worker and lead share the same backend, so there's
	// one source of truth.
	global.db.Get(LLMTable, "ollama_max_parallel", &c.OllamaMaxParallel)
	global.db.Get(LLMTable, "llamacpp_max_parallel", &c.LlamacppMaxParallel)
	loadNoThinkConfig(LeadLLMTable, &c)
	return c
}

// judgeLLM is the Judge model's config, the lead's shape, on a server of its
// own (SeparateServer): the worker's queue and slot counts are not its.
func (d dbCFG) judgeLLM() LLMProviderConfig {
	var c LLMProviderConfig
	global.db.Get(JudgeLLMTable, "provider", &c.Provider)
	global.db.Get(JudgeLLMTable, "model", &c.Model)
	global.db.Get(JudgeLLMTable, "endpoint", &c.Endpoint)
	if err := c.LoadKey(global.db, JudgeLLMTable); err != nil {
		Warn("[llm] the Offload model: %v", err)
	}
	global.db.Get(JudgeLLMTable, "context_size", &c.ContextSize)
	// The Judge model never thinks. A check that asks to think goes to the
	// worker (judgeFor), so every call that reaches the judge wants an
	// answer straight off; and a model that thinks by default (Qwen3.5)
	// asked by a check that forgot to say so would think for a minute on a
	// small card, as a confirmation reading did at 43s and 78s. Forced here
	// rather than offered as a setting, since no value but off is right.
	c.DisableThinking = true
	global.db.Get(JudgeLLMTable, "no_images", &c.NoImages)
	global.db.Get(JudgeLLMTable, "native_tools", &c.NativeTools)
	// A server of its own: not the worker's queue, and not its slot count.
	c.SeparateServer = true
	loadNoThinkConfig(JudgeLLMTable, &c)
	var timeout_seconds int
	global.db.Get(JudgeLLMTable, "request_timeout_seconds", &timeout_seconds)
	if timeout_seconds > 0 {
		c.RequestTimeout = time.Duration(timeout_seconds) * time.Second
	}
	return c
}

// reloadJudgeLLM builds the Judge model from its config and installs it, or
// installs none when none is set. A judge that fails to build, or is not one
// this deployment controls (JudgePrivate), is not installed: the checks stay
// on the worker, and the admin page says why.
func reloadJudgeLLM() error {
	cfg := dbcfg.judgeLLM()
	if cfg.Provider == "" {
		SetSharedJudgeLLM(nil, false, "", "")
		return nil
	}
	if ok, why := JudgePrivate(cfg.Provider, cfg.Endpoint); !ok {
		err := fmt.Errorf("the Offload model must run locally or on a peer: %s", why)
		SetSharedJudgeLLM(nil, false, "", err.Error())
		return err
	}
	judge, err := NewLLMFromConfig(cfg)
	if err != nil {
		SetSharedJudgeLLM(nil, false, "", err.Error())
		return fmt.Errorf("judge LLM: %w", err)
	}
	// Never given pictures: the checks it can be mapped to are text, and a
	// vision stack kept loaded for none of them costs VRAM the GPU it shares
	// needs. A check with pictures runs on the worker.
	live := describeLLMConfig(cfg)
	SetSharedJudgeLLM(judge, false, live, "")
	Log("[llm] the Offload model is %s: checks run there", live)
	// A decision model answers a chat with noise: one set here is found by
	// asking (it refuses instructions beside a System One question) and
	// taken out of use, its checks left on the worker, the card saying why.
	// Asked after it is installed, off the caller's path, so a server that
	// is slow to answer holds up nothing.
	if strings.EqualFold(cfg.Provider, "vllm") {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			decide.SetAsideDecisionOnlyJudge(ctx, judge, live)
		}()
	}
	return nil
}

// loadNoThinkConfig overlays the no-think signal toggles from the given table
// onto c. When the operator has never configured no-think (no_think_configured
// key absent), it falls back to the empirically-proven combo — kwarg + budget
// on, prepends off — so a fresh install still sends sane signals on no-think
// calls instead of nothing. Shared by both the worker and lead loaders so the
// shape lives in one place.
func loadNoThinkConfig(table string, c *LLMProviderConfig) {
	var configured bool
	global.db.Get(table, "no_think_configured", &configured)
	if configured {
		global.db.Get(table, "no_think_use_kwarg", &c.NoThinkUseKwarg)
		global.db.Get(table, "no_think_send_budget", &c.NoThinkSendBudget)
		global.db.Get(table, "no_think_prepend_system", &c.NoThinkPrependSystem)
		global.db.Get(table, "no_think_prepend_user", &c.NoThinkPrependUser)
	} else {
		c.NoThinkUseKwarg = true
		c.NoThinkSendBudget = true
	}
	global.db.Get(table, "no_think_budget", &c.NoThinkBudget)
}

// reloadSharedLLMs rebuilds the shared worker + lead LLMs from current DB config
// and swaps them in live (no restart). Registered via RegisterLLMReloader; the
// admin UI calls core.ReloadLLMs() after saving LLM config. On error the prior
// LLMs stay active (SetSharedLLMs isn't reached), so a bad config can't break a
// running server. Apps hold reloadable handles, so the swap reaches them all.
// leadRetryInterval is how often a lead model that failed to initialize is
// tried again.
//
// Worth retrying at all because this failure class heals ITSELF: the usual cause
// is credentials rather than configuration — an expired AWS SSO session, an
// instance profile not yet attached, a role that gets fixed ten minutes later —
// and none of those produce a config change for the admin path to notice. Before
// this, a lead that lost its credentials at boot stayed dead until somebody
// restarted the process or re-saved the LLM settings, and the only symptom was
// answers quietly coming from the worker.
//
// Two minutes: short enough that a fixed credential is picked up before anybody
// finishes wondering, long enough that a permanently broken config costs
// nothing. The loop does no work at all while the lead is healthy or absent.
const leadRetryInterval = 2 * time.Minute

// start_lead_llm_retry runs that retry in the background for the life of the
// process. Deliberately NOT the full reloadSharedLLMs: rebuilding a WORKING
// worker on a timer swaps a live client under live traffic to fix something
// that isn't broken.
func start_lead_llm_retry() {
	go func() {
		for range time.Tick(leadRetryInterval) {
			if LeadInitError() == "" {
				continue // healthy, or none configured — nothing to retry
			}
			// Deliberately the INIT error and not the runtime one. A lead that
			// built and later stopped answering is recorded separately in core
			// and has a live client that re-resolves on its next call, so the
			// evidence it has recovered is a call that WORKS. Rebuilding would
			// clear that record having proved only that a constructor runs.
			cfg := dbcfg.leadLLM()
			if cfg.Provider == "" {
				SetLeadInitError("", "", nil) // it was removed; stop complaining
				continue
			}
			lead, err := NewLLMFromConfig(cfg)
			if err != nil {
				// Debug, not Warn: the boot failure was already loud and the
				// routing breadcrumb repeats the reason on every turn that
				// wanted the lead. Repeating it every two minutes forever would
				// teach somebody to filter the log line that matters.
				Debug("[llm] lead LLM (%s/%s) still unavailable: %s", cfg.Provider, cfg.Model, err)
				continue
			}
			// Swap the lead ALONE. Apps hold reloadable handles, so this reaches
			// every reference without re-threading anything.
			SetSharedLLMs(SharedWorkerLLM(), lead)
			liveWorker, _ := LiveLLMs()
			SetLiveLLMs(liveWorker, describeLLMConfig(cfg))
			SetLeadInitError("", "", nil)
			Log("[llm] lead LLM (%s/%s) recovered and is now serving escalations.", cfg.Provider, cfg.Model)
		}
	}()
}

// describeLLMConfig is the one-line "what is running" for a tier: enough to
// tell two configurations of the same provider apart, which for Bedrock means
// the region as well as the model.
func describeLLMConfig(c LLMProviderConfig) string {
	if c.Provider == "" {
		return ""
	}
	out := ProviderTitle(c.Provider) + "/" + c.Model
	switch c.Provider {
	case "bedrock":
		if c.Endpoint != "" {
			// The endpoint wins over the region, so it is what the reader
			// needs to see; showing the region here would repeat the lie the
			// form is already telling.
			return out + " via " + c.Endpoint
		}
		if c.Region == "" {
			// Blank does NOT mean "no region" - it means $AWS_REGION or the
			// framework default decided, and which one is the difference this
			// whole line exists to show. The client logs the resolved answer;
			// this says the setting is not the thing choosing it.
			return out + " in whatever region $AWS_REGION or the default names (not set on this tier)"
		}
		return out + " in " + c.Region
	}
	if c.Endpoint != "" {
		return out + " at " + c.Endpoint
	}
	return out
}

// applyBackgroundYield hands core the deployment's "background work yields to
// people" setting and each model's provider, which its Auto reads per model. At
// boot and on every reload, since a provider swap can change what Auto means.
func applyBackgroundYield() {
	var mode string
	global.db.Get(LLMTable, "background_yield", &mode)
	SetBackgroundYield(mode, dbcfg.llm().Provider, dbcfg.leadLLM().Provider)
}

func reloadSharedLLMs() error {
	cfg := dbcfg.llm()
	if cfg.Provider == "" {
		return fmt.Errorf("no worker LLM provider configured")
	}
	worker, err := NewLLMFromConfig(cfg)
	if err != nil {
		// The previous Worker keeps serving. With none (it never started),
		// this is now why every turn stops.
		if SharedWorkerLLM() == nil {
			SetWorkerInitError(cfg.Provider, cfg.Model, err)
		}
		return fmt.Errorf("worker LLM: %w", err)
	}
	var lead LLM
	leadCfg := dbcfg.leadLLM()
	if leadCfg.Provider != "" {
		if lead, err = NewLLMFromConfig(leadCfg); err != nil {
			// Returned AND recorded: the admin who pressed Save sees the error,
			// and the routing breadcrumb keeps saying why long after they have
			// closed the page.
			SetLeadInitError(leadCfg.Provider, leadCfg.Model, err)
			return fmt.Errorf("lead LLM: %w", err)
		}
	}
	// A reload that got this far has a working lead, or none configured at all.
	// Either way any recorded failure is stale — a complaint that outlives its
	// cause is how somebody stops believing the diagnostics.
	SetLeadInitError("", "", nil)
	SetWorkerInitError(cfg.Provider, cfg.Model, nil)
	SetSharedLLMs(worker, lead)
	applyBackgroundYield()
	// Record what is now RUNNING, beside the form that shows what is stored.
	// Only here and at boot, because only an install changes the answer - a
	// save that failed to rebuild must leave this reading the OLD client, or
	// it becomes the second place that says what should be true rather than
	// what is.
	SetLiveLLMs(describeLLMConfig(cfg), describeLLMConfig(leadCfg))
	// Recompute the tool-calling mode from the CONFIG THAT JUST LOADED. Without
	// this the process kept whatever mode it booted with, so turning "Native
	// tool calling" on in the admin UI rebuilt the LLM and changed nothing —
	// every call still went out prompt-parsed, arriving at tools with the name
	// recovered and the arguments dropped.
	promptTools := !cfg.NativeTools && !ProviderHasNativeTools(cfg.Provider)
	if prev, ok := PromptToolsMode(); !ok || prev != promptTools {
		Log("[llm] tool-calling mode is now %s (provider=%s native_tools=%v)",
			map[bool]string{true: "prompt-parsed", false: "native"}[promptTools],
			cfg.Provider, cfg.NativeTools)
	}
	SetPromptToolsMode(promptTools)
	Log("[llm] reloaded shared LLMs (worker=%s/%s)", cfg.Provider, cfg.Model)
	// The Judge model last: the worker and lead are already in place, so a
	// judge that will not build leaves its checks on a worker that works.
	return reloadJudgeLLM()
}

func (d dbCFG) mail() MailConfig {
	var c MailConfig
	global.db.Get(MailTable, "server", &c.Server)
	global.db.Get(MailTable, "from", &c.From)
	global.db.Get(MailTable, "username", &c.Username)
	global.db.Get(MailTable, "password", &c.Password)
	global.db.Get(MailTable, "recipient", &c.Recipient)
	global.db.Get(MailTable, "provider", &c.Provider)
	return c
}

func (d dbCFG) search() WebSearchConfig {
	var c WebSearchConfig
	global.db.Get(SearchTable, "provider", &c.Provider)
	global.db.Get(SearchTable, "api_key", &c.APIKey)
	global.db.Get(SearchTable, "endpoint", &c.Endpoint)
	// The settings Web Search holds for the connector it names.
	// Source, without which a peer-backed search cannot work at all.
	//
	// It is the pointer at the peer, and BOTH mechanisms that keep such a
	// search alive key off it: resolveSearchPeer overlays the peer's current
	// endpoint and credential onto the stored config, and searchSearXNG picks
	// the peer TRANSPORT — the one that authenticates with a freshly resolved
	// token and replays a refused request. Load the config without Source and
	// neither engages: the request goes out on whatever key was snapshotted
	// when the peer was first selected, and the far side answers
	//
	//	401 {"error":"unrecognized or disabled peer key"}
	//
	// The admin page wrote this key and read it back, so testing the peer there
	// resolved correctly and passed, while every search the agents actually ran
	// failed. Two surfaces disagreeing about which fields a config has is the
	// worst version of this bug: each looks right on its own.
	global.db.Get(SearchTable, "source", &c.Source)
	return c
}

func (d dbCFG) imageProvider() string {
	var provider string
	global.db.Get(ImageTable, "provider", &provider)
	return provider
}

// setup_fuzz runs the interactive configuration.
// inputWithDefault prompts for a value, showing the default in brackets and
// returning it when the operator just presses enter. Keeps the express setup
// to "hit enter to accept" for the common case.
func inputWithDefault(prompt, def string) string {
	if def != "" {
		prompt = fmt.Sprintf("%s [%s]: ", prompt, def)
	} else {
		prompt = prompt + ": "
	}
	if v := strings.TrimSpace(GetInput(prompt)); v != "" {
		return v
	}
	return def
}

// serveAddr is where `gohort serve` listens: the address given on the command
// line, else the one setup saved for it (listenAddrForServe), else :8080.
// Before 0.9.427 the saved address was never read: a bare `gohort serve`,
// which is what setup tells you to run, listened on :8080 on every interface,
// and not where setup said to open it.
//
// Only an address saved with that promise is used. An install set up before
// it has an address saved too, which bare `serve` never used, and moving such
// an install off :8080 (an update relaunching it, from a version that does not
// carry the address over) cut off whoever reached it there.
func serveAddr(given string) string {
	if given = strings.TrimSpace(given); given != "" {
		return given
	}
	if global.cfg.Get(cfgWebSection, listenAddrForServe) == "yes" {
		if saved := loadWebString("addr", ""); saved != "" {
			return saved
		}
	}
	return ":8080"
}

// listenAddrForServe marks [web] addr as the address a bare `gohort serve`
// listens on: set when setup saves an address, from 0.9.428 on.
const listenAddrForServe = "addr_for_serve"

// saveListenAddr saves the address a bare `gohort serve` listens on.
func saveListenAddr(addr string) {
	saveWebString("addr", addr)
	_ = global.cfg.Set(cfgWebSection, listenAddrForServe, "yes")
	_ = global.cfg.TrimSave(cfgWebSection)
}

// noAccountsRefusal is why serve will not start: nobody has an account. It
// used to start and warn, and until somebody made one, anyone who could reach
// the server made themselves its administrator. "" once an account exists.
func noAccountsRefusal(db Database) string {
	if db == nil || AuthHasUsers(db) {
		return ""
	}
	return "No accounts yet, so gohort will not start: until there is an administrator, whoever reached it first could make themselves one. " +
		"Run `gohort --setup` to create the administrator, then start it again."
}

// newInstallApps are the apps a brand-new install's users get: someone an
// administrator adds can then talk to agents and keep documents, rather than
// arriving at a page with nothing on it. The administrator changes the list
// under Admin > Site > Default Apps.
var newInstallApps = []string{"/orchestrate", "/knowledge"}

// seedNewInstallApps sets the default apps on a brand-new install: one with
// no accounts yet whose default apps were never saved. An existing install
// keeps whatever it has, an empty list included, since who reaches what there
// is its administrator's decision already made.
func seedNewInstallApps(db Database) {
	if db == nil || AuthHasUsers(db) {
		return
	}
	var saved []string
	if db.Get(WebTable, "default_apps", &saved) {
		return
	}
	AuthSetDefaultApps(db, newInstallApps)
}

// maybeQuickstart runs the guided express setup when the install is missing
// anything a working deployment MUST have — an admin login or a bind address.
// A missing LLM no longer counts: that is configured at /admin. On an already-configured box it's a no-op, so the
// operator goes straight to the full menu. Called from setup_fuzz.
func maybeQuickstart() {
	needsAuth := !AuthHasUsers(global.db)
	needsAddr := loadWebString("addr", "") == ""
	if needsAuth || needsAddr {
		setup_quickstart()
	}
}

// setup_quickstart is the guided first-run path: the handful of settings a
// fresh install needs before it can serve at all — an admin login and the
// bind address. Everything else has a safe default and lives in the full menu
// that follows. Each step self-skips if already configured, so it's safe to
// re-enter to finish a partial setup. Writes to the SAME DB/INI keys the full
// menu saves to, so quitting right after still leaves a runnable box.
//
// LLM configuration is deliberately NOT here. It moved to the web UI, which
// owns the whole surface (worker, lead, routing, per-provider tuning) and can
// connection-test a provider properly; the terminal version of that step was
// the one part of first-run setup that never worked right. A fresh install
// serves with no model configured, and the first admin sets one up at /admin.
func setup_quickstart() {
	Stdout("\n=== Gohort first-time setup ===\n")
	Stdout("A few questions to get you running. Everything else has a safe\n")
	Stdout("default you can tune afterward in the full menu.\n")

	// 1. Admin login. Required: gohort serves nothing without an account.
	if !AuthHasUsers(global.db) {
		Stdout("\n--- Admin login ---\n")
		Stdout("gohort serves nothing until it has an administrator. Create one now:\n")
		user := ""
		for user == "" {
			user = strings.TrimSpace(GetInput("  Admin email/username: "))
			if user == "" {
				Stdout("  An administrator is required.\n")
			}
		}
		var pass string
		for {
			pass = nfo.GetSecret("  Password: ")
			if why := PasswordProblem(pass); why != "" {
				Stdout("  %s\n", why)
				continue
			}
			if nfo.GetSecret("  Confirm password: ") != pass {
				Stdout("  Passwords didn't match: try again.\n")
				continue
			}
			break
		}
		AuthSetUser(global.db, user, pass, true)
		Stdout("  Admin %q created.\n", user)
	}

	// 2. Bind address — where the dashboard listens.
	if loadWebString("addr", "") == "" {
		Stdout("\n--- Network ---\n")
		addr := inputWithDefault("  Web bind address", "127.0.0.1:8181")
		saveListenAddr(addr)
	}

	Stdout("\nDone. Start the server with:\n\n  gohort serve\n\n")
	Stdout("Then finish setting up in the browser:\n\n  %s\n\n", setupDashboardURL())
	Stdout("Sign in as the admin account above. The model, search, embeddings,\n")
	Stdout("transcription and the rest are configured there: this menu only\n")
	Stdout("covers what has to be set before the browser can reach you.\n")
	Stdout("\nOpening the remaining terminal settings next (press q to skip).\n")
}

// setupDashboardURL renders the address the operator should actually open,
// which is not the bind address: 0.0.0.0 and an empty host are things you
// LISTEN on, not things you can type into a browser. Printing the bind string
// verbatim is how a first run ends with someone pasting "https://0.0.0.0:8181"
// and concluding the server did not start.
func setupDashboardURL() string {
	return renderDashboardURL(
		loadWebString("addr", "127.0.0.1:8181"),
		loadWebBool("tls_self_signed", false),
		loadWebString("tls_cert", ""),
	)
}

// renderDashboardURL is the pure half, so the address arithmetic can be tested
// without a configured deployment.
func renderDashboardURL(bindAddr string, selfSigned bool, tlsCert string) string {
	addr := strings.TrimSpace(bindAddr)
	scheme := "http"
	if selfSigned || strings.TrimSpace(tlsCert) != "" {
		scheme = "https"
	}
	host, port := addr, ""
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		host, port = addr[:i], addr[i+1:]
	}
	switch strings.TrimSpace(host) {
	case "", "0.0.0.0", "::", "[::]":
		host = "localhost" // listening everywhere; localhost is what works here
	}
	if port == "" {
		return scheme + "://" + host
	}
	return scheme + "://" + host + ":" + port
}

func setup_fuzz() {
	init_database()

	// Fresh (or partial) install → run the guided express quickstart first
	// so the operator sets the must-haves (LLM, admin, bind addr) as a short
	// linear flow, then falls through to the full menu below for the rest.
	// No-op once those are configured.
	maybeQuickstart()

	// Load current mail values.
	var mailServer, mailFrom, mailUser, mailPass, mailRecipient string
	global.db.Get(MailTable, "server", &mailServer)
	global.db.Get(MailTable, "from", &mailFrom)
	global.db.Get(MailTable, "username", &mailUser)
	global.db.Get(MailTable, "password", &mailPass)
	global.db.Get(MailTable, "recipient", &mailRecipient)

	setup := NewOptions("--- Gohort Configuration ---", "(selection or 'q' to save & exit)", 'q')

	// LLM settings are NOT here. Routing, providers and image generation all
	// live at /admin, which owns the whole surface — worker and lead tiers,
	// per-route stages, per-provider tuning — and can connection-test what it
	// saves. This menu wrote the same keys with none of that, so an operator
	// could configure a provider here that the web UI would then report as
	// untested, and two ways in meant one of them was always the stale one.
	// The terminal's job is to get the web UI reachable; configuration is the
	// web UI's job.

	// Web Server Settings.
	var webAddr, webTLSCert, webTLSKey string
	var webTLSSelfSigned bool
	var webMaxConcurrent int
	var webAdminIPs, webTrustedProxies string
	var webAdminUser, webAdminPass string
	var webMaxLoginAttempts int
	// Operator-set-once settings live in gohort.ini (with one-time
	// migration from the kvlite store baked into the helpers). The
	// remaining DB-only settings stay on the global.db.Get path.
	webAddr = loadWebString("addr", "")
	savedAddr := webAddr
	webTLSCert = loadWebString("tls_cert", "")
	webTLSKey = loadWebString("tls_key", "")
	webTLSSelfSigned = loadWebBool("tls_self_signed", false)
	webMaxConcurrent = loadWebInt("max_concurrent", 0)
	webAdminIPs = loadWebString("admin_allowed_ips", "")
	webTrustedProxies = global.cfg.Get(cfgWebSection, "trusted_proxies")
	global.db.Get(WebTable, "max_login_attempts", &webMaxLoginAttempts)
	if webMaxLoginAttempts == 0 {
		webMaxLoginAttempts = 5
	}
	if webMaxConcurrent == 0 {
		webMaxConcurrent = 1
	}

	// Pre-fill admin email and password indicator from existing admin user.
	for _, u := range AuthListUsers(global.db) {
		if u.Admin {
			webAdminUser = u.Username
			if u.PassHash != "" {
				webAdminPass = "(configured)"
			}
			break
		}
	}

	webmenu := NewOptions(" [Web Server Settings] ", "(selection or 'q' to return to previous)", 'q')
	webmenu.StringVar(&webAddr, "Listen Address", webAddr, "Address for web dashboard (e.g. ':8080', '0.0.0.0:443'). `gohort serve` with no address listens here once you change it in this menu.")
	webmenu.IntVar(&webMaxConcurrent, "Max Concurrent Tasks", webMaxConcurrent, "Max simultaneous apps. Others are queued.", 1, 32)
	webmenu.ToggleVar(&webTLSSelfSigned, "TLS (self-signed auto-certificate)", webTLSSelfSigned)
	webmenu.StringVar(&webTLSCert, "TLS Certificate", webTLSCert, "Path to PEM certificate file (overrides self-signed).")
	webmenu.ShowWhen(func() bool { return !webTLSSelfSigned })
	webmenu.StringVar(&webTLSKey, "TLS Key", webTLSKey, "Path to PEM private key file.")
	webmenu.ShowWhen(func() bool { return !webTLSSelfSigned && webTLSCert != "" })
	webmenu.StringVar(&webAdminUser, "Administrator Email", webAdminUser, "Login email for the web admin account.")
	webmenu.SecretVar(&webAdminPass, "Administrator Password", webAdminPass, "Password for the web admin account (leave blank to keep current).")
	webmenu.ShowWhen(func() bool { return webAdminUser != "" })
	webmenu.IntVar(&webMaxLoginAttempts, "Max Login Attempts", webMaxLoginAttempts, "Failed login attempts at one account from one address before a lockout.", 1, 100)
	webmenu.StringVar(&webAdminIPs, "Admin Allowed IPs", webAdminIPs, "Comma-separated CIDR/IP allowlist for /admin (empty = no IP restriction). Reaching it from this machine (an SSH tunnel) needs 127.0.0.1 listed.")
	webmenu.StringVar(&webTrustedProxies, "Trusted Proxies", webTrustedProxies, "Comma-separated CIDR/IP of reverse proxies on OTHER hosts whose X-Forwarded-For is believed (a proxy on this machine always is). Empty = none.")

	authmenu, _ := BuildAuthSetup(global.db)
	webmenu.Options("Manage Additional Users", authmenu, false)

	setup.Options("Web Server Settings", webmenu, false)

	// --- Network Settings ---
	var netConnectSec, netRequestSec int
	global.db.Get(NetworkTable, "connect_timeout_seconds", &netConnectSec)
	global.db.Get(NetworkTable, "request_timeout_seconds", &netRequestSec)
	if netConnectSec <= 0 {
		netConnectSec = 10
	}
	if netRequestSec <= 0 {
		netRequestSec = 15
	}
	netmenu := NewOptions(" [Network Settings] ", "(selection or 'q' to return to previous)", 'q')
	netmenu.IntVar(&netConnectSec, "Connect Timeout (seconds)", netConnectSec, "TCP+TLS connection timeout for outbound HTTP calls (research sources, search APIs). Default: 10.", 1, 120)
	netmenu.IntVar(&netRequestSec, "Request Timeout (seconds)", netRequestSec, "Per-read I/O timeout for HTTP response bodies. Default: 15.", 1, 300)
	setup.Options("Network Settings", netmenu, false)

	// App-contributed setup sections.
	app_sections := RegisteredSetupSections()
	if len(app_sections) > 0 {
		setup.Separator()
		for _, section := range app_sections {
			opts := section.Build(global.db)
			setup.Options(section.Name, opts, false)
		}
	}

	setup.Select(false)

	// Save app-contributed sections.
	for _, section := range app_sections {
		section.Save(global.db)
	}

	// Save mail configuration.
	global.db.Set(MailTable, "server", mailServer)
	global.db.Set(MailTable, "from", mailFrom)
	global.db.Set(MailTable, "recipient", mailRecipient)
	global.db.Set(MailTable, "username", mailUser)
	if mailPass != "" {
		global.db.CryptSet(MailTable, "password", mailPass)
	}

	// Save network timeouts and apply immediately so the running process
	// picks them up without a restart.
	global.db.Set(NetworkTable, "connect_timeout_seconds", netConnectSec)
	global.db.Set(NetworkTable, "request_timeout_seconds", netRequestSec)
	ApplyHTTPTimeouts(global.db)

	// Save Web Server configuration.
	// Operator-set-once infrastructure (bind addr, TLS, max
	// concurrency, admin IP allowlist) goes to the INI file so it
	// can be edited / version-controlled / shipped alongside the
	// install. saveWebX helpers also mirror to the DB during the
	// migration window so any code path still reading from kvlite
	// keeps seeing the latest value.
	// Changing the address here makes it the one a bare `gohort serve` uses;
	// saving the menu with it unchanged leaves that as it was.
	if webAddr != savedAddr {
		saveListenAddr(webAddr)
	} else {
		saveWebString("addr", webAddr)
	}
	saveWebString("tls_cert", webTLSCert)
	saveWebString("tls_key", webTLSKey)
	saveWebBool("tls_self_signed", webTLSSelfSigned)
	saveWebInt("max_concurrent", webMaxConcurrent)
	saveWebString("admin_allowed_ips", strings.TrimSpace(webAdminIPs))
	saveWebString("trusted_proxies", strings.TrimSpace(webTrustedProxies))
	global.db.Set(WebTable, "max_login_attempts", webMaxLoginAttempts)

	// Create or update the administrator account.
	// Skip password update if unchanged from the placeholder.
	if webAdminUser != "" {
		pass := webAdminPass
		if pass == "(configured)" {
			pass = ""
		}
		if why := PasswordProblem(pass); pass != "" && why != "" {
			Stdout("  Administrator password not saved: %s\n", why)
			pass = ""
		}
		// No account made without a password: one nobody can sign in to
		// would still count as an administrator.
		if _, exists := AuthGetUser(global.db, webAdminUser); exists || pass != "" {
			AuthSetUser(global.db, webAdminUser, pass, true)
		}
	}

	Stdout(NONE)
}

// Web cfg section name. Same shape used by snugforge/cfg consumers
// elsewhere — section header + per-key entries; written back via
// global.cfg.TrimSave when --setup updates a value.
const cfgWebSection = "web"

// Path cfg section. Holds operator-tuned filesystem locations
// (data dir, logs dir) so an install can put data on a separate
// volume / mount without recompiling. Defaults shipped via
// defaultINITemplate point everything at `<root>/data` and
// `<root>/logs` so vanilla installs match the historical layout.
const cfgPathsSection = "paths"

// loadPath reads a path setting from the [paths] section, falling
// back to defaultPath (typically "<root>/<subdir>") and FormatPath-
// normalizing the result so trailing slashes / relative segments
// resolve consistently. Pure read — no DB fallback because path
// settings are new (never previously stored in kvlite).
func loadPath(key, defaultPath string) string {
	if v := global.cfg.Get(cfgPathsSection, key); v != "" {
		return FormatPath(v)
	}
	return FormatPath(defaultPath)
}

// cfgFilePath returns the absolute path of the operator-tuned INI
// config file. Defaults to <binary-dir>/<APPNAME>.ini so it ships
// alongside the install rather than buried in the data directory.
// Overridable via --config <path> for multi-instance / per-env
// setups (same binary, different configs).
func cfgFilePath() string {
	if global.cfg_path != "" {
		return FormatPath(global.cfg_path)
	}
	return FormatPath(fmt.Sprintf("%s/%s.ini", global.root, APPNAME))
}

// loadWebString reads a web setting, preferring the INI file and
// falling back to the kvlite store for any value not yet migrated.
// When a value is found in the DB but missing from the INI, it gets
// copied to cfg + persisted so subsequent boots skip the DB lookup.
// Pass an explicit defaultValue to seed fresh installs (returned
// only when neither store has the key).
func loadWebString(key, defaultValue string) string {
	if v := global.cfg.Get(cfgWebSection, key); v != "" {
		return v
	}
	var dbValue string
	if global.db != nil {
		global.db.Get(WebTable, key, &dbValue)
	}
	if dbValue != "" {
		// Migrate — write to cfg, persist, leave the DB row untouched
		// so a downgrade keeps working. Subsequent reads short-circuit
		// at the cfg.Get above.
		_ = global.cfg.Set(cfgWebSection, key, dbValue)
		_ = global.cfg.TrimSave(cfgWebSection)
		return dbValue
	}
	return defaultValue
}

// loadWebInt is the integer-typed variant of loadWebString. Stored
// as a decimal string in the INI; the DB still holds the value as a
// raw int per its native type. Returns defaultValue when the key
// is missing or unparseable in both stores.
func loadWebInt(key string, defaultValue int) int {
	if v := global.cfg.Get(cfgWebSection, key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	var dbValue int
	if global.db != nil {
		global.db.Get(WebTable, key, &dbValue)
	}
	if dbValue != 0 {
		_ = global.cfg.Set(cfgWebSection, key, fmt.Sprintf("%d", dbValue))
		_ = global.cfg.TrimSave(cfgWebSection)
		return dbValue
	}
	return defaultValue
}

// loadWebBool — bool-typed variant. Stored as "true"/"false" in INI.
func loadWebBool(key string, defaultValue bool) bool {
	if global.cfg.Exists(cfgWebSection, key) {
		switch strings.ToLower(global.cfg.Get(cfgWebSection, key)) {
		case "true", "yes", "1", "on":
			return true
		case "false", "no", "0", "off":
			return false
		}
	}
	var dbValue bool
	if global.db != nil {
		global.db.Get(WebTable, key, &dbValue)
	}
	if dbValue {
		_ = global.cfg.Set(cfgWebSection, key, "true")
		_ = global.cfg.TrimSave(cfgWebSection)
		return true
	}
	return defaultValue
}

// saveWebString writes a setting to the INI file. Mirrors the change
// to the DB-backed mirror so any code path that hasn't been migrated
// yet still sees the new value during the transition.
func saveWebString(key, value string) {
	_ = global.cfg.Set(cfgWebSection, key, value)
	_ = global.cfg.TrimSave(cfgWebSection)
	if global.db != nil {
		global.db.Set(WebTable, key, value)
	}
}

func saveWebInt(key string, value int) {
	_ = global.cfg.Set(cfgWebSection, key, fmt.Sprintf("%d", value))
	_ = global.cfg.TrimSave(cfgWebSection)
	if global.db != nil {
		global.db.Set(WebTable, key, value)
	}
}

func saveWebBool(key string, value bool) {
	if value {
		_ = global.cfg.Set(cfgWebSection, key, "true")
	} else {
		_ = global.cfg.Set(cfgWebSection, key, "false")
	}
	_ = global.cfg.TrimSave(cfgWebSection)
	if global.db != nil {
		global.db.Set(WebTable, key, value)
	}
}

// init_config_file loads the operator-tuned INI config file
// (<root>/gohort.ini) into global.cfg. Missing-file is not fatal —
// the cfg.Store still records the path so the next TrimSave creates
// it on disk. Defaults from defaultINITemplate seed any keys absent
// from both the file and (later) the kvlite-mirror migration.
//
// Settings live in cfg (vs the DB) when they're operator-set-once
// infrastructure (bind addr, TLS paths, max concurrent slots) rather
// than user-toggled-at-runtime state (autoblog scheduler, LLM
// routing, OAuth tokens). The migration helpers in loadWebX copy any
// pre-existing DB value into cfg and drop the DB row, so upgrades
// don't lose existing settings and the DB stops shadowing the file.
func init_config_file() {
	cfgPath := cfgFilePath()
	// cfg.File records the target path before attempting to open,
	// so even when the file is missing the cfg.Store knows where
	// to write on the next TrimSave. Missing-file is the expected
	// fresh-install case and is intentionally NOT fatal — only
	// parse/permission errors are.
	if err := global.cfg.File(cfgPath); err != nil && !os.IsNotExist(err) {
		Critical(err)
	}
	// Seed any keys not yet set from the shipped template. Defaults
	// only fills missing entries, so existing values from a parsed
	// file are preserved.
	if err := global.cfg.Defaults(defaultINITemplate); err != nil {
		Critical(err)
	}
	// Materialize the file on disk on first startup so operators
	// have something to inspect / edit without having to run --setup
	// first. TrimSave is a no-op when the file already exists and
	// matches the in-memory state, so this is cheap on subsequent
	// boots. Quiet failure — if the path isn't writable we keep
	// running on in-memory defaults.
	if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
		_ = global.cfg.TrimSave()
	}
}

// defaultINITemplate seeds a fresh gohort.ini with the operator-tuned
// settings, each commented so a human editing the file knows what
// every entry means. Defaults are deliberately empty for paths/IPs
// (so an unset cert path falls through to self-signed generation)
// and conservative for capacity (max_concurrent=1).
const defaultINITemplate = `# gohort configuration file
#
# Settings here are operator-set-once infrastructure: bind address,
# TLS paths, capacity ceilings, IP allowlists. Edit then restart the
# server, or run --setup for an interactive prompt that writes here.
#
# Runtime-toggleable state (autoblog scheduler, LLM routing, OAuth
# tokens, per-conversation overrides) lives in the kvlite database
# under data/<APPNAME>.db and is configured from the admin UI.

[web]
# Bind address for the dashboard. Examples:
#   :8080               (all interfaces, plain)
#   127.0.0.1:8181      (loopback only)
#   0.0.0.0:443         (public, requires TLS)
addr =

# TLS certificate + private key paths. When both are empty AND
# tls_self_signed is true, the server auto-generates a 1-year
# self-signed cert covering localhost + LAN IPs. When both are set,
# they take precedence regardless of tls_self_signed.
tls_cert =
tls_key =
tls_self_signed = false

# Max simultaneous app runs. Additional submissions queue.
max_concurrent = 1

# Comma-separated list of CIDRs / IPs allowed to reach the admin
# panel. Empty disables the IP gate (anyone with admin credentials
# can access). Example: "10.0.0.0/8, 192.168.1.42"
# Reaching the panel from this machine itself (an SSH tunnel to
# 127.0.0.1) needs 127.0.0.1 in the list like any other address.
admin_allowed_ips =

# Comma-separated list of CIDRs / IPs of reverse proxies on OTHER
# hosts (a load balancer, a Docker network, a remote nginx) whose
# X-Forwarded-For and X-Forwarded-Proto are believed. A proxy on this
# machine always is. Leave a remote proxy off and every client looks
# like the proxy: one address for the login lockout and for
# admin_allowed_ips, and the session cookie loses its Secure flag.
# Example: "10.0.0.5, 172.18.0.0/16"
trusted_proxies =

[database]
# lock = portable (default): the database padlock is kept in this file
#   under [do_not_modify], and the data directory opens anywhere alongside
#   it. Keep this file with the data directory, and back them up together.
# lock = machine: the database opens only on this machine. Its padlock
#   comes from the operating system's install ID and is never stored. To
#   move to new hardware: set portable here, start once on the old machine,
#   move the data directory with this file, then set it back.
# Switching re-wraps the database key in place on the next start. A
# database no padlock here opens has its stored secrets cleared.
lock = portable

[paths]
# Filesystem locations for runtime state. Empty values fall back
# to the historical layout under the binary's directory:
#   data_dir → <binary-dir>/data
#   logs_dir → <binary-dir>/logs
# Override to put state on a separate volume (e.g. /var/lib/gohort,
# /var/log/gohort) without symlinks. Sub-directories (images,
# browser, geocode, workspaces) live inside data_dir and follow it
# automatically. The databases live in data_dir/db (the per-app files
# in data_dir/db/apps), the one folder to back up.
data_dir =
logs_dir =
# vector_dir holds the embedding/vector store (gohort_vectors.db)
# a derived, regenerable cache that is the hot path for semantic
# search. Empty = data_dir/db, beside gohort.db.
# Point it at a fast LOCAL disk (e.g. an SSD) when data_dir lives on
# network storage: the cold-load full-table scan that gates the first
# search is dominated by per-row latency, so local storage is the
# single biggest win. It need not be backed up: if lost, re-ingest.
vector_dir =

# repo_dir holds the repo browser's cloned+encrypted source cache
# (gohort_repos.db). Like vector_dir it is a bulk, re-clonable cache
# point it at a fast LOCAL disk when data_dir lives on network storage,
# and it need not be backed up (if lost, re-clone). Empty = data_dir/db.
repo_dir =

# python is the interpreter gohort runs scripts with (app, tool and
# pipeline scripts, exports, monitors), a path or a name on PATH.
# Empty = the newest python3.N on PATH that is 3.9 or newer, else
# python3. On RHEL 8 and its relatives python3 is 3.6, out of support,
# with newer ones installed beside it as python3.11 / python3.12.
# Example: /usr/bin/python3.12
python =

[update]
# Where Admin > Overview > Software Update checks for a newer release: a
# dist folder holding version.txt, manifest.json and its signature, and a
# folder per release. Empty = the dist site release builds come from.
# Nothing checks on its own: the check runs when an administrator asks.
url =
# The public keys a release list must be signed with, base64, separated by
# commas. Empty = the keys built into gohort. Set it only for a deployment
# that publishes its own builds with its own key.
key =
`

// init_database initializes the application database.
func init_database() {
	var err error

	// Load operator-tuned cfg before the DB so web bootstrap can
	// pick up addr/tls overrides from the INI file without
	// round-tripping through the kvlite store.
	init_config_file()

	// data_dir holds the kvlite database and every per-app
	// subdirectory (images, browser, geocode, workspaces). Operators
	// override via [paths] data_dir = ... in gohort.ini to relocate
	// state onto a dedicated volume.
	data_dir := loadPath("data_dir", fmt.Sprintf("%s/data", global.root))
	MkDir(data_dir + "/")
	SetImageDir(data_dir + "/images")
	SetBrowserDir(data_dir + "/browser")
	SetGeocodeDir(data_dir + "/geocode")
	SetWorkspacesDir(data_dir + "/workspaces")
	// The interpreter scripts run with, before anything runs one
	// (docs/design/sandbox-python.md).
	deps.SetPythonOverride(global.cfg.Get(cfgPathsSection, "python"))
	// The built-in embedder's model, downloaded once when it is chosen.
	SetBuiltinEmbedderDir(data_dir + "/models")
	// Per-app static assets (images/fonts an app references), served read-only
	// at /custom/<slug>/assets/<name>.
	SetAppAssetsDir(data_dir + "/app_assets")
	// Files a record keeps (a song's rendered takes), one folder per record.
	appassets.SetRecordFilesDir(data_dir + "/app_record_files")

	// The databases live in data_dir/db (db_folder.go); an install from
	// before has them moved there, once, before any is opened.
	dbs, err := dbRelocation{
		dataDir: data_dir,
		set:     func(setting string) bool { return global.cfg.Get(cfgPathsSection, setting) != "" },
		link:    os.Symlink,
		note:    Notice,
	}.run()
	Critical(err)

	global.db, err = SecureDatabase(FormatPath(dbs.mainFile()))
	Critical(err)
	// RootDB is set HERE, not by the caller. It used to be assigned on one
	// line after init_database() in the serve path, and init_database has
	// four callers — the CLI task runner, interactive chat, and setup left
	// it nil. Everything keyed off RootDB then degraded quietly, cost
	// persistence included: recordDailyUsage no-ops without it, so a
	// deployment could report a per-request cost of $3.00 from the
	// in-process tracker while the admin history recorded nothing at all.
	// An invariant maintained by hand in four places and honoured in one is
	// not an invariant.
	RootDB = global.db
	seedNewInstallApps(global.db)
	SetErrTable(global.db.Table("fuzz_errors"))
	// Published tools run from approved releases; a deployment from before
	// releases gets one per published tool (its definition now, as version 1)
	// before anything resolves an adoption. Once, marker-guarded.
	MigrateToolReleases(global.db)
	global.cache = global.db.Sub("cache")

	// Install the operator-configured deployment timezone as the process
	// time.Local before anything formats a time or computes a day boundary.
	// Blank config leaves the host zone in place (historical behavior); a
	// change takes effect on restart (see ApplyDeploymentTimezone).
	ApplyDeploymentTimezone(global.db)

	// Dedicated vector store. Defaults to data_dir/db, beside gohort.db;
	// operators relocate it to local SSD via
	// [paths] vector_dir when data_dir is on network storage. Opened
	// with the same padlocked encryption as the main DB. The
	// startup migration (see core) copies existing shared chunks here
	// on first boot after upgrade.
	vector_dir := loadPath("vector_dir", dbs.dir)
	MkDir(vector_dir + "/")
	vec_filename := FormatPath(fmt.Sprintf("%s/%s_vectors.db", vector_dir, APPNAME))
	VectorDB, err = SecureDatabase(vec_filename)
	Critical(err)
	// Build the chunk snapshot now, in the background, so the first person to
	// send a message after a restart does not wait for it. See WarmChunkCache.
	WarmChunkCache(VectorDB)

	// Dedicated repo-file store — cloned+encrypted source for the repo
	// browser. A bulk, re-clonable cache (thousands of files per repo), kept
	// off the main DB and relocatable to local SSD via [paths] repo_dir.
	// SecureDatabase gives padlocked at-rest encryption, so file bodies
	// are encrypted on disk automatically.
	repo_dir := loadPath("repo_dir", dbs.dir)
	MkDir(repo_dir + "/")
	repo_filename := FormatPath(fmt.Sprintf("%s/%s_repos.db", repo_dir, APPNAME))
	RepoFilesDB, err = SecureDatabase(repo_filename)
	Critical(err)

	// Dedicated evidence-bundle store — uploaded dumps and log archives,
	// unpacked and ingested into padlocked encrypted storage. Split from
	// the repo store because a bundle is NOT re-clonable: it is the only copy of
	// evidence someone handed us. Relocatable to local SSD via [paths]
	// bundle_dir, which also hosts the staging area an upload streams into
	// before it is unpacked, ingested, and deleted — so the transient extract
	// and the permanent store land on the same (fast, chosen) volume instead of
	// wherever os.TempDir happens to point.
	// Staging is a transient extract, not a database, so with bundle_dir
	// unset it stays at data_dir/staging rather than in db/.
	bundle_dir := loadPath("bundle_dir", dbs.dir)
	MkDir(bundle_dir + "/")
	bundle_filename := FormatPath(fmt.Sprintf("%s/%s_bundles.db", bundle_dir, APPNAME))
	BundleFilesDB, err = SecureDatabase(bundle_filename)
	Critical(err)
	staging_dir := loadPath("bundle_dir", data_dir)
	SetBulkStagingDir(FormatPath(staging_dir + "/staging"))

	// Per-app private databases (core.OpenAppDB): apps that opt in get their own
	// dedicated, padlocked kvlite file in data_dir/db/apps, same at-rest
	// encryption as the main DB, instead of a bucket of global.db. main owns
	// the padlock + data dir, so it injects the concrete open (and the delete
	// of a file a deleted app leaves) here; core caches the handle per name.
	SetPrivateDBOpener(func(name string) (Database, error) {
		return SecureDatabase(FormatPath(dbs.appFile(name)))
	}, func(name string) error {
		return dbs.removeAppFile(data_dir, name)
	})

	// Wire the persistent source hook cache to the global cache sub-database.
	// This persists results from source hooks so repeated runs on the same
	// topic don't re-hit rate-limited upstream APIs. TTL default is 30 days.
	SetHookCacheDB(global.cache)
	// Keep that cache bounded: daily background sweep of expired entries
	// (lazy delete-on-read handles the re-queried ones).
	StartHookCacheSweeper()

	// Wire the operator-set retrieval / limit tunables (admin Site Settings)
	// to the main DB. Until this runs, every getter sits on its const fallback.
	SetTunablesDB(global.db)
	// Wire prompt-block overrides (Optimize's wording, the Style rules) to the
	// main DB. Until this runs, every block sits on its in-code default.
	SetPromptOverrideDB(global.db)

	// Wire the per-source external-call cost ledger (cost hooks). Until this
	// runs, RecordExternalCost is a no-op.
	SetCostLedgerDB(global.db)

	// Wire the reply guards' per-model modes and firing tallies (Admin, Reply
	// guards). Until this runs, every guard is on and nothing is counted.
	replyguard.SetStore(global.db)

	// Wire the Outbound record: what agents sent out that someone should see
	// (Admin, Oversight). Until this runs, events are logged and not kept.
	outbound.SetStore(global.db)

	// User profiles are retired: tell the administrators, once, what the
	// ones kept here did (core/retired_profiles.go).
	RetireUserProfiles(global.db)

	// Wire the build ledger: every tool test and app verify, kept per target
	// (Admin, Build outcomes). Until this runs, nothing is recorded.
	buildledger.SetStore(global.db)

	// Apply configurable HTTP timeouts for the outbound API clients.
	ApplyHTTPTimeouts(global.db)

	// Load persisted cost rates so per-run usage telemetry shows dollar
	// estimates instead of "rates not configured." Must happen after the
	// DB handle is live; called from here so every entry point that opens
	// the DB (web, chat, CLI, setup) picks up saved rates automatically.
	InitCostRates(global.db)
	// Load agent-loop tuning (history-budget cap, future LLM-retry knobs).
	// In-memory defaults are conservative; a stored record overrides them.
	InitAgentLoopTuning(global.db)

	// Load persisted embedding config so the vector-DB ingestion and
	// semantic_search tool have their endpoint + model. Silent no-op
	// when the record doesn't exist (embeddings default to disabled).
	LoadEmbeddingConfigFromDB(global.db)
	// Load persisted STT config for audio transcription (used by
	// download_video to add a transcript alongside sampled frames).
	// Silent no-op when unconfigured — videodl falls back to
	// frames-only.
	LoadTranscribeConfigFromDB(global.db)
	// And speech, for spoken replies to voice notes. Off until configured.
	media.LoadSpeechConfigFromDB(global.db)
	// Where page rendering happens. Restored here so a peer chosen for browsing
	// survives a restart — otherwise BrowserFetchFunc silently reverts to the
	// local browser (or to nothing, on a machine that has none) and every
	// browse quietly changes behaviour after a bounce.
	LoadBrowseConfigFromDB(global.db)

	// Deployment document branding — set the PDF export header line from the
	// admin-configured brand (falls back to the built-in default when unset).
	if b := AuthGetDocBrand(global.db); strings.TrimSpace(b) != "" {
		media.PDFBranding = b
	}
}

// The server log's rotation: each file grows to a size, then the oldest of
// the files kept is dropped. By size rather than by days, so how far back it
// reaches depends on how busy the deployment is (about five days at 10 x
// 10 MB on a busy one). It is a debugging tool, not a record: the activity
// log is the record. Read when the log opens, so a change applies at the
// next start.
const (
	tuneLogFileMB    = "tune_log_file_mb"
	tuneLogFilesKept = "tune_log_files_kept"
)

func init() {
	RegisterTunable(TunableSpec{
		Key: tuneLogFileMB, Category: "Storage & retention",
		Label:  "Server log file size (MB)",
		Help:   "How large the server log (gohort.log, and the trace log when tracing) grows before it starts a new file.",
		Detail: "With the files kept, this sets how far back the log reaches: on a busy deployment 10 files of 10 MB is about five days. It applies when gohort next starts. The server log is for finding faults; what people and gohort did is in the activity log.",
		Kind:   KindInt, Default: 10, Min: 1, Max: 1024,
	})
	RegisterTunable(TunableSpec{
		Key: tuneLogFilesKept, Category: "Storage & retention",
		Label:  "Server log files kept",
		Help:   "How many full server log files are kept beside the current one; the oldest is removed when a new one starts.",
		Detail: "The log keeps about this many times the file size on disk. It applies when gohort next starts.",
		Kind:   KindInt, Default: 10, Min: 1, Max: 1000,
	})
}

// openLogFile opens a rotating log at path, at the size and count the
// settings say (their defaults until the database is open).
func openLogFile(path string) (io.Writer, error) {
	return nfo.LogFile(path, uint(TuneInt(tuneLogFileMB)), uint(TuneInt(tuneLogFilesKept)))
}

// init_logging initializes the logging system. STD/AUX go to the
// main gohort.log; TRACE (wire-level HTTP / streaming chatter) goes
// to a sibling gohort.trace.log so the main log stays readable. The
// trace file is only opened when --trace or --snoop is set —
// creating an empty rotating file on every run for nothing wastes
// inodes and confuses anyone debugging.
func init_logging() {
	logs_dir := loadPath("logs_dir", fmt.Sprintf("%s/logs", global.root))
	file, err := openLogFile(FormatPath(fmt.Sprintf("%s/%s.log", logs_dir, APPNAME)))
	Critical(err)
	nfo.SetFile(nfo.STD|nfo.AUX, file)
	// AUX2 = a file-ONLY channel (nfo.AuxLog / core.AuxLog): it writes to the log
	// file (via the STD file sink above, which includes AUX2) but its terminal
	// output is silenced, so high-volume success noise (HTTP 2xx access lines,
	// successful fetch completions) stays in the log without flooding a watched
	// terminal. Non-success lines keep using Log (terminal + file).
	nfo.SetOutput(nfo.AUX2, nfo.None)
	if global.debug {
		nfo.SetOutput(nfo.DEBUG, os.Stderr)
		nfo.SetFile(nfo.DEBUG, nfo.GetFile(nfo.ERROR))
	}
	if global.trace || global.snoop {
		setupTraceFile(logs_dir)
	}
	if global.snoop {
		nfo.SetOutput(nfo.TRACE, os.Stderr)
	}
}

// enable_trace enables trace output to stdout AND routes the file
// sink to the dedicated trace log (created on demand if init_logging
// hasn't already opened it). Mirrors init_logging's split so a flag
// set after the top-level parse still gets the same routing.
func enable_trace() {
	nfo.SetOutput(nfo.TRACE, os.Stdout)
	logs_dir := loadPath("logs_dir", fmt.Sprintf("%s/logs", global.root))
	setupTraceFile(logs_dir)
}

// setupTraceFile opens (or reuses, if already opened this run) the
// dedicated trace log file and routes the TRACE level at it. Safe
// to call multiple times — nfo.LogFile reopens an existing rotating
// log without truncating.
func setupTraceFile(logs_dir string) {
	// The single point where the TRACE level gets routed anywhere, so it
	// is also where core learns tracing is live. Until this runs, core
	// skips building trace-only payloads (whole LLM request/response
	// bodies) that nothing would read. Set before the file is opened so
	// the error-fallback path below is covered too.
	SetTraceEnabled(true)
	tfile, err := openLogFile(FormatPath(fmt.Sprintf("%s/%s.trace.log", logs_dir, APPNAME)))
	if err != nil {
		// Falling back to the main log preserves trace output instead
		// of silently dropping it — better noisy log than no log.
		Err("trace log open failed (%v); trace output will land in %s.log instead", err, APPNAME)
		nfo.SetFile(nfo.TRACE, nfo.GetFile(nfo.ERROR))
		return
	}
	nfo.SetFile(nfo.TRACE, tfile)
}

// SecureDatabase opens a database file under the padlock the [database] lock
// setting asks for (padlockPlan), moving one still under an older padlock to
// it in place. When no padlock this machine has opens it, its encrypted
// values are cleared and the rest opens, as gohort always did, over refusing
// to start. That is more than secrets: a record saved encrypted whole (a
// Servitor system, an Anvil project, a peer, a run's details) goes with
// them. So the file is copied aside first (copyAside): with the padlock that
// opens it back, the copy has everything.
func SecureDatabase(file string) (Database, error) {
	return secureDatabaseWith(file, currentPadlocks())
}

func secureDatabaseWith(file string, plan padlockPlan) (Database, error) {
	Debug("Opening database: %s (lock = %s).", file, plan.mode)
	st, note, err := kvlite.OpenRekeying(file, plan.target, plan.fallbacks, nil)
	if note != "" {
		// kvlite numbers the padlock it moved from; say which one it was.
		for i, name := range plan.names {
			note = strings.Replace(note, fmt.Sprintf("from padlock %d", i+1), "from its "+name+" padlock", 1)
		}
		Notice("Database %s: %s (lock = %s).", file, note, plan.mode)
	}
	if err == ErrBadPadlock {
		saved, cerr := copyAside(file)
		if cerr != nil {
			Err("Database %s: no padlock this machine has opens it, and it could not be copied aside before its encrypted values are cleared: %v", file, cerr)
			saved = "no copy was made"
		} else {
			saved = "a copy of the file as it was is at " + saved + ", which opens again with the padlock that was lost"
		}
		Notice("Database %s: no padlock this machine has opens it (lock = %s), so everything stored encrypted in it was cleared: API keys, credential secrets and OAuth tokens, and whole records saved encrypted, such as Servitor systems, Anvil projects, peers and run details. Everything else is kept; %s.", file, plan.mode, saved)
		if err := ResetDB(file); err != nil {
			return nil, err
		}
		st, err = kvlite.Open(file, plan.target...)
	}
	if err != nil {
		return nil, err
	}
	Debug("Database opened successfully.")
	go upgradeDatabaseCipher(file, st)
	return &DBase{Store: st}, nil
}

// copyAside copies a database file beside itself before a reset clears what
// it holds encrypted, and returns the copy's path.
func copyAside(file string) (string, error) {
	to := file + ".before-reset-" + time.Now().Format("20060102-150405")
	src, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		os.Remove(to)
		return "", err
	}
	if err := dst.Sync(); err != nil {
		dst.Close()
		os.Remove(to)
		return "", err
	}
	return to, dst.Close()
}

// upgradeDatabaseCipher re-encrypts a database's AES-CFB values with
// AES-256-GCM (kvlite.UpgradeCipher), in the background: both ciphers read,
// so nothing waits on it, and a store of repository files or evidence can
// hold many values. Each value is rewritten in the same write transaction it
// is re-read in, so a write made meanwhile is never lost. A run cut short
// (the server stopped) carries on at the next start, since only CFB values
// are touched.
func upgradeDatabaseCipher(file string, st kvlite.Store) {
	report := newCipherProgress(file)
	n, err := kvlite.UpgradeCipher(st, report.tick)
	report.finish(n, err)
}

// cipherProgress turns UpgradeCipher's reports into log lines: how far on a
// ~2s tick, then the pass's own ending. A pass spends most of its time on
// tables with nothing left to upgrade, so the line says how many of the
// tables are done, not only how many values were re-encrypted.
type cipherProgress struct {
	file        string
	start, last time.Time
	told        bool // a progress line went out, so an ending must follow
	now         func() time.Time
	logf        func(format string, args ...interface{})
}

func newCipherProgress(file string) *cipherProgress {
	t := time.Now()
	return &cipherProgress{file: file, start: t, last: t, now: time.Now, logf: func(f string, a ...interface{}) { Log(fmt.Sprintf(f, a...)) }}
}

func (c *cipherProgress) tick(p kvlite.UpgradeProgress) {
	if c.now().Sub(c.last) < 2*time.Second {
		return
	}
	c.last, c.told = c.now(), true
	c.logf("Database %s: re-encrypting stored secrets with AES-256-GCM: %d of %d tables done, %d secret(s) so far (%s).",
		c.file, p.TablesDone, p.Tables, p.Upgraded, c.elapsed())
}

func (c *cipherProgress) finish(n int, err error) {
	switch {
	case err != nil:
		Warn("Database %s: re-encrypting stored secrets stopped after %d: %v. The rest are read as they are and are tried again at the next start.", c.file, n, err)
	case n > 0:
		Notice("Database %s: %d stored secret(s) re-encrypted with AES-256-GCM in %s. Their old copies can stay in the file's freed pages until later writes reuse them.", c.file, n, c.elapsed())
	case c.told:
		c.logf("Database %s: checked every table in %s; no stored secrets were left to re-encrypt.", c.file, c.elapsed())
	}
}

func (c *cipherProgress) elapsed() time.Duration { return c.now().Sub(c.start).Round(time.Second) }

// hashBytes computes the SHA256 hash of the input values.
func hashBytes(input ...interface{}) []byte {
	var combine []string
	for _, v := range input {
		if x, ok := v.([]byte); ok {
			v = string(x)
		}
		combine = append(combine, fmt.Sprintf("%v", v))
	}
	sum := sha256.Sum256([]byte(strings.Join(combine[0:], NONE)))
	var output []byte
	output = append(output[0:], sum[0:]...)
	return output
}

// encrypt encrypts the input data using AES encryption with CFB mode.
func encrypt(input []byte, key []byte) []byte {
	var block cipher.Block

	key = hashBytes(key)
	block, _ = aes.NewCipher(key)

	buff := make([]byte, len(input))
	copy(buff, input)

	cipher.NewCFBEncrypter(block, key[0:block.BlockSize()]).XORKeyStream(buff, buff)

	return []byte(base64.RawStdEncoding.EncodeToString(buff))
}

// decrypt decrypts a base64 encoded ciphertext using AES-CFB.
func decrypt(input []byte, key []byte) (decoded []byte) {
	var block cipher.Block

	key = hashBytes(key)

	decoded, _ = base64.RawStdEncoding.DecodeString(string(input))
	block, _ = aes.NewCipher(key)
	cipher.NewCFBDecrypter(block, key[0:block.BlockSize()]).XORKeyStream(decoded, decoded)

	return
}

// padlockPlan is the padlock databases should be under, and the ones they
// may still be under from before (tried, in order, only to open and move
// them).
type padlockPlan struct {
	target    []byte
	fallbacks [][]byte
	names     []string // what each fallback is, for the notice
	mode      string   // machine | portable | network address
}

var (
	padlockOnce sync.Once
	padlocks    padlockPlan
)

// currentPadlocks is this process's plan, worked out once.
func currentPadlocks() padlockPlan {
	padlockOnce.Do(func() {
		var note string
		padlocks, note = planPadlocks(&global.cfg, cfgFilePath(), machineid.ID, get_mac_addr())
		if note != "" {
			Notice("%s", note)
		}
	})
	return padlocks
}

// planPadlocks decides the padlock from the [database] lock setting.
//
//   - portable (the default): random bytes kept in gohort.ini under
//     [do_not_modify] db_locker; the data directory opens anywhere with that
//     ini.
//   - machine (opt-in): this machine's OS install identity, hashed for
//     gohort (snugforge/machineid). Never stored: the database opens only on
//     this machine. Not a MAC address: those reorder between starts.
//
// Before either, every database was under the first MAC address, so the MAC
// stays a fallback for opening (and moving) an old one, never a target.
// With no machine ID the lock is portable, said in note. The one case the
// MAC stays the target: no machine ID AND the ini cannot be written, since
// an unsaved random padlock is new every start and opens nothing (that is
// how v0.7.363 lost every secret on a restart).
func planPadlocks(store *ConfigStore, iniPath string, id func(string) ([]byte, error), mac []byte) (plan padlockPlan, note string) {
	saved := savedPadlock(store)
	mid, idErr := id(APPNAME)
	lock := strings.ToLower(strings.TrimSpace(store.Get("database", "lock")))
	if lock == "machine" {
		if idErr == nil {
			return padlockPlan{target: mid, fallbacks: [][]byte{saved, mac}, names: []string{"gohort.ini's saved", "network-address (MAC)"}, mode: "machine"}, ""
		}
		note = "lock = machine is set, but this machine has no usable machine ID, so the database is not machine-locked: its padlock is kept in gohort.ini instead (as with lock = portable)."
	}
	var others [][]byte
	var otherNames []string
	if idErr == nil {
		others = append(others, mid)
		otherNames = append(otherNames, "machine-ID")
	}
	others = append(others, mac)
	otherNames = append(otherNames, "network-address (MAC)")
	target, err := ensureSavedPadlock(store, iniPath, saved)
	if err == nil {
		return padlockPlan{target: target, fallbacks: append([][]byte{saved}, others...), names: append([]string{"gohort.ini's saved"}, otherNames...), mode: "portable"}, note
	}
	if len(mac) == 0 {
		// Nothing stable to use at all; refusing at open says so.
		return padlockPlan{target: saved, fallbacks: others, names: otherNames, mode: "portable"}, "Could not save a database padlock to " + iniPath + " (" + err.Error() + "), and this machine has no network address to fall back on."
	}
	return padlockPlan{target: mac, fallbacks: [][]byte{saved}, names: []string{"gohort.ini's saved"}, mode: "network address"},
		"Could not save a database padlock to " + iniPath + " (" + err.Error() + "), so the database stays under this machine's network address until it can be."
}

// savedPadlock is the padlock kept in the ini, or nil.
func savedPadlock(store *ConfigStore) []byte {
	dbs := store.Get("do_not_modify", "db_locker")
	if len(dbs) <= 40 {
		return nil
	}
	return decrypt([]byte(dbs[40:]), []byte(dbs[0:40]))
}

// ensureSavedPadlock is the ini's padlock, made and SAVED if there is none.
// cfg.Set alone only changes the copy in memory: the line the old code
// "stored" never reached the file. The save is checked by reading the file
// back, so a padlock that would be lost on restart is never used.
func ensureSavedPadlock(store *ConfigStore, iniPath string, saved []byte) ([]byte, error) {
	if saved != nil {
		return saved, nil
	}
	padlock := RandBytes(32)
	random := RandBytes(40)
	line := string(random) + string(encrypt(padlock, random))
	if err := store.Set("do_not_modify", "db_locker", line); err != nil {
		return nil, err
	}
	if err := store.Save("do_not_modify"); err != nil {
		store.Unset("do_not_modify", "db_locker")
		return nil, err
	}
	raw, err := os.ReadFile(iniPath)
	if err != nil || !strings.Contains(string(raw), line) {
		store.Unset("do_not_modify", "db_locker")
		return nil, fmt.Errorf("the padlock did not read back from the file")
	}
	return padlock, nil
}

// get_mac_addr is the first network interface's hardware address: the
// padlock every database was under before machine IDs, kept as a fallback
// to open and move them.
func get_mac_addr() []byte {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, v := range ifaces {
		if len(v.HardwareAddr) == 0 {
			continue
		}
		return v.HardwareAddr
	}
	return nil
}

// enable_debug enables debug output to stdout.
func enable_debug() {
	nfo.SetOutput(nfo.DEBUG, os.Stdout)
	nfo.SetFile(nfo.DEBUG, nfo.GetFile(nfo.ERROR))
}

// parseDollarRate converts a setup-menu string back into a float. Blank,
// whitespace-only, or unparseable input all return 0 — the same value as
// "not configured" so the operator can clear a rate by emptying the field.
func parseDollarRate(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	// Accept leading "$" in case the operator types it instinctively.
	s = strings.TrimPrefix(s, "$")
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return v
}

// wireServerSettings lets the admin page read and save the [web] settings
// (core/serverconf), and tells it what this process is running with, so it
// can say which saved changes wait for a restart. listen is the address
// being served; given is the one the command line named, if any.
func wireServerSettings(listen, given string) {
	serverconf.Load = func() serverconf.Settings {
		return serverconf.Settings{
			Addr:            loadWebString("addr", ""),
			TLSCert:         loadWebString("tls_cert", ""),
			TLSKey:          loadWebString("tls_key", ""),
			TLSSelfSigned:   loadWebBool("tls_self_signed", false),
			MaxConcurrent:   loadWebInt("max_concurrent", 1),
			AdminAllowedIPs: loadWebString("admin_allowed_ips", ""),
			TrustedProxies:  global.cfg.Get(cfgWebSection, "trusted_proxies"),
		}.Normalize()
	}
	serverconf.Save = func(s serverconf.Settings) error {
		s = s.Normalize()
		if s.Addr != "" {
			saveListenAddr(s.Addr)
		}
		saveWebString("tls_cert", s.TLSCert)
		saveWebString("tls_key", s.TLSKey)
		saveWebBool("tls_self_signed", s.TLSSelfSigned)
		saveWebInt("max_concurrent", s.MaxConcurrent)
		saveWebString("admin_allowed_ips", s.AdminAllowedIPs)
		saveWebString("trusted_proxies", s.TrustedProxies)
		return nil
	}
	serverconf.Running = serverconf.Settings{
		Addr:          listen,
		TLSCert:       tlsconf.TLSCert,
		TLSKey:        tlsconf.TLSKey,
		TLSSelfSigned: tlsconf.TLSSelfSigned,
		MaxConcurrent: MaxConcurrentTasks,
	}
	serverconf.AddrGiven = strings.TrimSpace(given) != ""
}
