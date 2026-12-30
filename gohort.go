// The runtime behaves as go.mod's go line says, however the binary is built.
// A build in GOPATH mode ignores go.mod and takes the GODEBUG defaults of an
// old Go: the 1.21 ServeMux, where a "/api/sessions/{sid}" pattern is literal
// text and every such route answers 404, and TLS 1.0, RSA key exchange and
// 3DES on the server. A main package's //go:debug lines apply in either build
// mode, so the defaults are pinned here. Keep it equal to go.mod's go line
// (godebug_default_test.go checks).
//
//go:debug default=go1.26
package main

import (
	"context"
	_ "embed"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/cmcoffee/gohort/apps/ollama_proxy"
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/accountname"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/core/sandbox"
	"github.com/cmcoffee/gohort/core/service"
	"github.com/cmcoffee/gohort/core/tlsconf"

	"github.com/cmcoffee/snugforge/eflag"
	"github.com/cmcoffee/snugforge/nfo"
)

// APPNAME is the application name.
const APPNAME = "gohort"

//go:embed version.txt
var versionRaw string

// VERSION holds the application's version string. version.txt carries a
// trailing newline (most editors add one on save); trim it so the
// embedded value is clean everywhere VERSION is interpolated — HTTP
// headers, window titles, log banners, AppVersion.
var VERSION = strings.TrimSpace(versionRaw)

// global holds application-wide configuration and state.
var global struct {
	cfg           ConfigStore
	db            Database
	cache         Database
	root          string
	cfg_path      string // override for gohort.ini path; empty = next-to-binary default
	debug         bool
	snoop         bool
	trace         bool
	single_thread bool
}

// get_runtime_info returns the name of the executable.
func get_runtime_info() string {
	exec, err := os.Executable()
	Critical(err)

	localExec := filepath.Base(exec)

	global.root, err = filepath.Abs(filepath.Dir(exec))
	Critical(err)

	global.root = GetPath(global.root)

	return localExec
}

// registerModifiers wires the global verbosity / threading toggles
// onto a flagset. Used by both the top-level parser and the serve
// sub-command so a user can drop `--debug` / `--trace` / `--snoop`
// / `--serial` / `--config` on either side of the command name:
//
//	gohort --debug serve :8080
//	gohort serve --debug :8080
//
// both end with global.debug == true. Registering a flag sets its field
// to the flag's default, so the serve sub-command's registration wipes
// what the top-level parse read: it takes a modifiers snapshot first and
// keeps it after its own parse (see modifiers).
func registerModifiers(set *eflag.EFlagSet) {
	set.BoolVar(&global.single_thread, "serial", NONE)
	set.BoolVar(&global.debug, "debug", NONE)
	set.BoolVar(&global.snoop, "snoop", NONE)
	set.BoolVar(&global.trace, "trace", NONE)
	// --config <path> overrides the default <binary-dir>/gohort.ini
	// lookup. Useful for running multiple instances side-by-side, or
	// pointing a single binary at different environments. Same
	// modifier shape as --debug etc. — works on either side of the
	// subcommand:
	//   gohort --config /etc/gohort/dev.ini serve :8080
	//   gohort serve --config /etc/gohort/dev.ini :8080
	set.StringVar(&global.cfg_path, "config", NONE,
		"Path to the INI config file (default: <binary-dir>/gohort.ini)")
}

// modifiers are the values registerModifiers binds, as one snapshot.
type modifiers struct {
	serial, debug, snoop, trace bool
	config                      string
}

// currentModifiers is what the parse so far has set.
func currentModifiers() modifiers {
	return modifiers{global.single_thread, global.debug, global.snoop, global.trace, global.cfg_path}
}

// keep puts back what m had once a sub-command's flagset has parsed: a
// switch given on either side of the command counts, and a --config given
// after the command wins over one given before it. Without it,
// `gohort --config dev.ini serve` ran on the ini and data beside the binary.
func (m modifiers) keep() {
	global.single_thread = global.single_thread || m.serial
	global.debug = global.debug || m.debug
	global.snoop = global.snoop || m.snoop
	global.trace = global.trace || m.trace
	if global.cfg_path == "" {
		global.cfg_path = m.config
	}
}

// serveOptions are the serve sub-command's own flags.
type serveOptions struct {
	max_concurrent    *int
	tls_cert, tls_key *string
	tls_self          *bool
}

// parseServe reads the serve sub-command's flags from args, the words after
// "serve". It owns its own flagset so TLS / max-concurrent options don't
// pollute the top-level help. The modifiers are registered on it as well, so
// `gohort serve --debug :8080` works the same as `gohort --debug serve :8080`,
// and the ones given before "serve" are kept (see modifiers). The bind
// address is the lone positional arg, left in the flagset's Args.
func parseServe(args []string) (*eflag.EFlagSet, serveOptions, error) {
	fs := eflag.NewFlagSet("serve", eflag.ReturnErrorOnly)
	// AdaptArgs lets flags appear in any position relative to the
	// bind-address positional, so `gohort serve :9090 --debug` parses
	// identically to `gohort serve --debug :9090`. Eflag re-orders trailing
	// non-flags after the flag list before handing it to the parser.
	fs.AdaptArgs = true
	var o serveOptions
	o.max_concurrent = fs.Int("max_concurrent", 1, "Max simultaneous apps. Others are queued.")
	o.tls_cert = fs.String("tls_cert", "", "Path to TLS certificate file (PEM).")
	o.tls_key = fs.String("tls_key", "", "Path to TLS private key file (PEM).")
	o.tls_self = fs.Bool("tls", "Enable TLS with auto-generated self-signed certificate.")
	fs.Order("tls", "tls_cert", "tls_key", "max_concurrent")
	given := currentModifiers()
	registerModifiers(fs)
	fs.Header = fmt.Sprintf("Usage: %s serve [flags] [addr]\n\n  addr defaults to the address --setup saved, or :8080 when none was saved.\n  TLS flags apply only when --tls is set\n  or both tls_cert and tls_key are provided.\n", os.Args[0])
	if err := fs.Parse(args); err != nil {
		return fs, o, err
	}
	given.keep()
	return fs, o, nil
}

func main() {
	AppVersion = VERSION
	nfo.HideTS()
	defer Exit(0)

	// Install the process-lifetime app context. SIGINT handlers below
	// call ShutdownApp() to cancel it so in-flight LLM streams,
	// persistent pipelines, and the interactive REPL all wind down
	// cleanly instead of being killed mid-call on daemon close.
	InitAppContext(context.Background())
	// Registered first so it runs last: shutdown runs its deferred work newest
	// first, and an installed update starts only after every database the
	// work below opens has closed (selfupdate.go).
	Defer(relaunchIfUpdated)

	get_runtime_info()

	// Initial modifier flags. Top-level only — command-specific flags
	// (TLS, max-concurrent) live on the serve sub-command's own
	// flagset so `gohort --help` doesn't show them on every other
	// command, and `gohort serve --help` shows the right scope.
	flags := eflag.NewFlagSet(NONE, eflag.ReturnErrorOnly)
	version := flags.Bool("version", "")
	setup := flags.Bool("setup", "First-run setup and server settings: listen address, TLS, admin account, mail.")
	doctor := flags.Bool("sandbox-doctor", "Report what is confining shell commands, and how to fix it.")
	dryRun := flags.Bool("migrate-dry-run", "List what the one-time connection migration would change, changing nothing it covers. Run it on a copy of the data directory, with gohort stopped.")

	flags.Footer = " "

	registerModifiers(flags)

	flags.Header = fmt.Sprintf("Usage: %s [options]... <command> [parameters]...\n", os.Args[0])

	f_err := flags.Parse(os.Args[1:])

	loadAgents()
	loadTools()

	// Wire up agent-to-agent delegation.
	RunAgentFunc = func(name string, args []string) (string, error) {
		command.mutex.RLock()
		entry, ok := command.entries[name]
		command.mutex.RUnlock()
		if !ok {
			return "", fmt.Errorf("unknown agent: %s", name)
		}
		return execAgent(entry, args)
	}

	// Wire up mail config loader.
	LoadMailConfigFunc = func() MailConfig {
		return dbcfg.mail()
	}

	// Wire up web search config loader.
	LoadWebSearchConfigFunc = func() WebSearchConfig {
		return dbcfg.search()
	}

	// Wire up Ollama proxy backend. Returns the base URL and model for the
	// configured worker LLM when it is Ollama; empty strings otherwise.
	OllamaBackendFunc = func() (string, string, int) {
		cfg := dbcfg.llm()
		if cfg.Provider != "ollama" {
			return "", "", 0
		}
		ep := cfg.Endpoint
		if ep == "" {
			ep = "http://localhost:11434"
		}
		return ep, cfg.Model, cfg.ContextSize
	}
	LlamaCppBackendFunc = func() (string, string) {
		cfg := dbcfg.llm()
		// vLLM, MLX and LM Studio serve the same OpenAI-compatible API, so
		// the proxy fronts them the same way.
		if cfg.Provider != "llama.cpp" && cfg.Provider != "vllm" && cfg.Provider != "mlx" && cfg.Provider != "lmstudio" {
			return "", ""
		}
		ep := cfg.Endpoint
		if ep == "" {
			ep = "http://localhost:8080/v1"
			switch cfg.Provider {
			case "vllm":
				ep = "http://localhost:8000/v1"
			case "lmstudio":
				ep = "http://localhost:1234/v1"
			}
		}
		return ep, cfg.Model
	}
	OllamaProxyEnabledFunc = func() bool {
		var enabled bool
		global.db.Get(WebTable, "ollama_proxy_enabled", &enabled)
		return enabled
	}
	OllamaProxyPortFunc = func() int {
		var port int
		global.db.Get(WebTable, "ollama_proxy_port", &port)
		return port
	}
	OllamaProxyBindFunc = func() string {
		var bind string
		global.db.Get(WebTable, "ollama_proxy_bind", &bind)
		return bind
	}

	// Wire up LLM routing lookup. Reads per-stage setting from db.
	LookupRouteFunc = func(key string) string {
		var val string
		global.db.Get(RoutingTable, key, &val)
		return val
	}
	LookupRouteThinkBudgetFunc = func(key string) *int {
		var n int
		if global.db.Get(RoutingTable, key+".think_budget", &n) && n > 0 {
			return &n
		}
		return nil
	}

	// Wire up web agent setup for the central dashboard.
	// Initialize LLMs once and share across all web apps.
	var shared_llm, shared_lead_llm LLM
	var shared_prompt_tools bool
	SetupWebAgentFunc = func(agent Agent) {
		set_agent_db(agent, get_agentstore(AppStoreName(agent), wantsPrivateDB(agent)))
		if shared_llm == nil {
			set_agent_llm(agent)
			T := agent.Get()
			// Register the concrete worker/lead as the process shared pair (also
			// what stateless tools read via SharedWorkerLLM), then hand THIS agent
			// and every later one RELOADABLE handles instead of the concrete LLM —
			// so an admin LLM-config change (core.ReloadLLMs) swaps the concretes
			// live and every app's reference follows, no restart.
			SetSharedLLMs(T.LLM, T.LeadLLM)
			applyBackgroundYield()
			// Boot's own record of what is running, so the admin page can show
			// it from the first request rather than only after a save. See
			// SetLiveLLMs for why stored and running are different questions.
			SetLiveLLMs(describeLLMConfig(dbcfg.llm()), describeLLMConfig(dbcfg.leadLLM()))
			noteRetiredOffload()
			shared_llm = ReloadableWorkerLLM()
			shared_lead_llm = ReloadableLeadLLM()
			shared_prompt_tools = T.PromptTools
			T.LLM = shared_llm
			T.LeadLLM = shared_lead_llm
		} else {
			T := agent.Get()
			T.LLM = shared_llm
			T.LeadLLM = shared_lead_llm
			T.PromptTools = shared_prompt_tools
		}
	}
	// Wire the live LLM-config reload (admin UI applies model/provider/key
	// changes without a restart) — rebuilds from DB and swaps the shared pair.
	RegisterLLMReloader(reloadSharedLLMs)
	// And retry a lead that failed to START, which the reloader cannot help
	// with: it only runs when an admin saves the settings, and the settings are
	// not what is wrong. See leadRetryInterval.
	start_lead_llm_retry()

	if global.debug {
		enable_debug()
	}

	if global.snoop || global.trace {
		enable_trace()
	}

	if *version {
		Stdout(`
      ____       _                _
     / ___| ___ | |__   ___  _ __| |_
    | |  _ / _ \| '_ \ / _ \| '__| __|
    | |_| | (_) | | | | (_) | |  | |_
     \____|\___/|_| |_|\___/|_|   \__|

      v%s

      Gohort Agent Framework
`, VERSION)
		Exit(0)
	}

	if *setup {
		setup_fuzz()
		Exit(0)
	}

	// What the connection migration would do, on a copy of the database,
	// before the build that runs it is started on the real one.
	if *dryRun {
		init_database()
		AuthDB = func() Database { return global.db }
		if service.IntegrationMigrated(global.db) {
			Stdout("The connection migration (%s) has already run on this database.\n", service.IntegrationMigration)
		}
		plan := service.IntegrationPlan(global.db)
		if len(plan) == 0 {
			Stdout("The connection migration has nothing to change here.\n")
		}
		for _, line := range plan {
			Stdout("- %s\n", line)
		}
		Exit(0)
	}

	// Diagnose confinement without starting the daemon. Exits non-zero when
	// shell tools would be refused, so a provisioning run can gate on it
	// rather than parse the report.
	if *doctor {
		report, ok := SandboxDoctor()
		Stdout("%s", report)
		if !ok {
			Exit(1)
		}
		Exit(0)
	}

	// "serve" subcommand — start the long-running dashboard daemon.
	// Owns its own flagset so TLS / max-concurrent options don't
	// pollute the top-level help. Bind address is the lone
	// positional arg: `gohort serve [flags] [addr]` (default: the address
	// --setup saved, else :8080; see serveAddr).
	serveArgs := flags.Args()
	if len(serveArgs) > 0 && serveArgs[0] == "serve" {
		serveFlags, so, err := parseServe(serveArgs[1:])
		if err != nil {
			if err != eflag.ErrHelp {
				Stderr(err)
				Stderr(NONE)
			}
			serveFlags.Usage()
			if err == eflag.ErrHelp {
				return
			}
			Exit(1)
		}
		max_concurrent, tls_cert, tls_key, tls_self := so.max_concurrent, so.tls_cert, so.tls_key, so.tls_self
		bindAddr := ""
		if rest := serveFlags.Args(); len(rest) > 0 && rest[0] != "" {
			bindAddr = rest[0]
		}
		// Re-apply modifier side-effects in case --debug/--trace
		// landed on the serve sub-command rather than the top-level
		// (the top-level enable_debug call ran before serveFlags
		// parsed). Mirrors the kitebroker pattern where each task
		// re-checks debug/snoop/trace post-parse.
		if global.debug {
			enable_debug()
		}
		if global.snoop || global.trace {
			enable_trace()
		}
		Log("### %s v%s ###", APPNAME, VERSION)
		go LogDependencyHealth() // probe external tools; warn on any missing or stale (e.g. an out-of-date yt-dlp)
		init_database()          // sets RootDB itself — see the note there
		// Legacy chunk homes to fold into the dedicated VectorDB on the
		// first boot after the split: RootDB root (deployment-collection
		// chunks) and the orchestrate bucket (agent knowledge + user
		// collections). wireToolDB() registers the private-side homes
		// (research / debate buckets). Phantom's bucket is deliberately
		// never registered — its personal corpus stays isolated.
		RegisterLegacyChunkSource(global.db)
		RegisterLegacyChunkSource(global.db.Bucket("orchestrate"))
		wireToolDB()
		MigrateLegacyChunksToVectorDB()
		init_logging()

		// Load saved web config as defaults; CLI flags override.
		// Values come from the INI file (gohort.ini) with a one-time
		// fallback to the kvlite-backed mirror so existing installs
		// don't lose their settings on first boot after this migration.
		saved_max := loadWebInt("max_concurrent", 1)
		saved_cert := loadWebString("tls_cert", "")
		saved_key := loadWebString("tls_key", "")
		saved_self_signed := loadWebBool("tls_self_signed", false)

		if *max_concurrent != 1 {
			MaxConcurrentTasks = *max_concurrent
		} else if saved_max > 0 {
			MaxConcurrentTasks = saved_max
		}
		if *tls_cert != "" {
			tlsconf.TLSCert = *tls_cert
		} else {
			tlsconf.TLSCert = saved_cert
		}
		if *tls_key != "" {
			tlsconf.TLSKey = *tls_key
		} else {
			tlsconf.TLSKey = saved_key
		}
		if *tls_self {
			tlsconf.TLSSelfSigned = true
		} else {
			tlsconf.TLSSelfSigned = saved_self_signed
		}

		// Wire auth database.
		AuthDB = func() Database { return global.db }
		// Old SHA-256 password hashes of accounts nobody has signed in to
		// since bcrypt came in are kept under bcrypt, so none sits in the
		// database as a fast hash. Only bare ones are touched.
		AuthWrapLegacyHashes(global.db)
		// The one connection migration, once: it needs the credential store
		// just wired, for the keys it moves.
		service.MigrateIntegration(global.db)
		// What is wrong with a saved connection, in the log now rather than
		// when a call first meets it.
		service.LogSelfCheck(global.db)
		// Account names made before the name rule that it would refuse now:
		// said once at start, for an administrator, since nothing renames them.
		var names []string
		for _, u := range AuthListUsers(global.db) {
			names = append(names, u.Username)
		}
		for _, line := range accountname.Audit(names) {
			Log("[auth] account name to look at: %s", line)
		}

		AuthEnabled = func() bool { return AuthHasUsers(global.db) }
		AuthSignupAllowed = func() bool {
			var allowed bool
			global.db.Get(WebTable, "allow_signup", &allowed)
			return allowed
		}
		AuthSessionDays = func() int {
			var days int
			global.db.Get(WebTable, "session_days", &days)
			if days == 0 {
				days = 7
			}
			return days
		}
		// The ceiling a session cannot slide past, counted from when it was
		// created. session_days is now the IDLE window (it renews while you
		// work); this is what still ends a session that never goes idle, and
		// what bounds a stolen cookie. 0 = no ceiling.
		AuthSessionAbsoluteDays = func() int {
			var days int
			if !global.db.Get(WebTable, "session_absolute_days", &days) {
				return DefaultSessionAbsoluteDays
			}
			return days // an explicit 0 is the operator choosing no ceiling
		}
		AuthAPIKey = func() string {
			var key string
			global.db.Get(WebTable, "api_key", &key)
			return key
		}
		// Off unless the operator has said otherwise. Stored as a string
		// rather than a bool because gob omits a false bool, which would make
		// "turned off" and "never set" indistinguishable on read — the same
		// trap the framework's other on/off settings hit.
		AuthAPIKeyAllowQuery = func() bool {
			var v string
			global.db.Get(WebTable, "api_key_allow_query", &v)
			return v == "on"
		}

		WebBaseURL = func() string {
			var url string
			global.db.Get(WebTable, "external_url", &url)
			return url
		}
		ServiceNameFunc = func() string {
			var name string
			global.db.Get(WebTable, "service_name", &name)
			return name
		}
		AuthMaxAttempts = func() int {
			var n int
			global.db.Get(WebTable, "max_login_attempts", &n)
			if n == 0 {
				n = 5
			}
			return n
		}
		AuthLockoutMinutes = func() int {
			var n int
			global.db.Get(WebTable, "lockout_minutes", &n)
			if n == 0 {
				n = 15
			}
			return n
		}
		NotifyFromFunc = func() string {
			var from string
			global.db.Get(WebTable, "notify_from", &from)
			return from
		}

		// Wire persistent queue.
		SetQueueDB(func() Database { return global.db })

		// Wire CMS config loader AND saver. Both on global.db, not a per-agent
		// bucket — setup writes here and the publisher reads here, so anything
		// that saves anywhere else is invisible to both.
		LoadGhostConfigFunc = func() GhostConfig {
			var cfg GhostConfig
			global.db.Get("ghost_config", "url", &cfg.URL)
			global.db.Get("ghost_config", "api_key", &cfg.APIKey)
			return cfg
		}
		SaveGhostConfigFunc = func(cfg GhostConfig) {
			global.db.Set("ghost_config", "url", cfg.URL)
			if cfg.APIKey != "" {
				global.db.CryptSet("ghost_config", "api_key", cfg.APIKey)
			}
		}

		// Wire admin IP allowlist. Sourced from gohort.ini with a
		// one-time fallback to the legacy DB-backed value. Set on the
		// netgate leaf directly — a mutable func var can't be re-exported
		// through core.go (the alias would copy it, not share it).
		netgate.LoadAdminAllowedIPsFunc = func() string {
			return loadWebString("admin_allowed_ips", "")
		}
		// The reverse proxies whose forwarding headers are believed, beyond
		// loopback. Read from the ini alone: a new key has no legacy DB
		// value, and ClientIP asks on every request.
		netgate.TrustedProxiesFunc = func() string {
			return global.cfg.Get(cfgWebSection, "trusted_proxies")
		}
		warnBadAddressLists(loadWebString("admin_allowed_ips", ""), global.cfg.Get(cfgWebSection, "trusted_proxies"))
		sandbox.WarnIfUnconfined()
		netgate.UnforwardedProxyFunc = func(proxy net.IP) {
			Warn("A request from %s, a proxy in trusted_proxies, named no client (no X-Forwarded-For or X-Real-IP): every client behind it reads as %s, for the login lockout and for admin_allowed_ips. Have the proxy add the client address (nginx: proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for).", proxy, proxy)
		}

		ollama_proxy.StartOllamaServer(OllamaProxyPortFunc())
		wireSelfUpdate()
		if why := noAccountsRefusal(global.db); why != "" {
			Fatal(why)
		}
		listen := serveAddr(bindAddr)
		wireServerSettings(listen, bindAddr)
		keepAddrAcrossUpdates(updaterOf(), bindAddr, listen, os.Args)
		if err := ServeDashboard(listen); err != nil {
			Fatal(err)
		}
		Exit(0)
	}

	// Check for chat mode before processing other flags.
	nfo.SignalCallback(syscall.SIGINT, func() bool {
		Log("Application interrupt received. (shutting down)")
		ShutdownApp()
		return true
	})

	if f_err != nil {
		if f_err != eflag.ErrHelp {
			Stderr(f_err)
			Stderr(NONE)
		}
		flags.Usage()
		command.Show()
		return
	}

	// Read and process CLI arguments.
	args := flags.Args()

	// No command given — say what this is and how to start it.
	//
	// This used to drop into a single-model CLI chat: one agent, one model, no
	// fleet, no delegation, no scoped memory, no guardrails. It was the first
	// thing anyone typed after downloading a release, and it demonstrated an
	// early version of the product at the front door of the current one.
	// Terminal access is servitor over MCP now — a governed agent with its own
	// loop and memory — and the dashboard is where the rest lives.
	if len(args) == 0 {
		Stdout("gohort: run a fleet of agents on your own hardware.\n\n")
		Stdout("  %s --setup    first-time setup: admin account, listen address, TLS\n", os.Args[0])
		Stdout("  %s serve      start the web dashboard\n", os.Args[0])
		Stdout("\nEverything else (models, agents, credentials, schedules), is configured\nin the dashboard once it is running.\n\n")
		flags.Usage()
		command.Show()
		return
	}

	var task_args [][]string
	args = append(args, "cli")
	task_args = append(task_args, args)

	if err := command.Select(task_args); err != nil {
		if err != eflag.ErrHelp {
			Stderr(err)
		}
		flags.Usage()
		command.Show()
		if err == eflag.ErrHelp {
			return
		} else {
			Exit(1)
		}
	}
}
