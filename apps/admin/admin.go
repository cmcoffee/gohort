// Package admin provides an Administrator web panel for managing users,
// viewing system status, and configuring web server settings from the browser.
package admin

import (
	"encoding/json"
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/sitehelp"
)

func writeTestResult(w http.ResponseWriter, ok bool, message, errMsg string) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(testResultBody(ok, message, errMsg))
}

// testResultBody is a connectivity test's answer, for a handler built on
// jsonapi to return: {ok, message} or {ok, error}.
func testResultBody(ok bool, message, errMsg string) map[string]any {
	body := map[string]any{"ok": ok}
	if message != "" {
		body["message"] = message
	}
	if errMsg != "" {
		body["error"] = errMsg
	}
	return body
}

// testProgress switches a test response to a stream of lines and returns
// what writes one progress line. The result still goes out through
// writeTestResult, as the stream's last line. For a test that runs several
// checks in turn: the form shows each step as it starts, beside the elapsed
// seconds, rather than a bare "Testing..." for the whole minute.
func testProgress(w http.ResponseWriter) func(text string) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	fl, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	return func(text string) {
		enc.Encode(map[string]string{"progress": text})
		if fl != nil {
			fl.Flush()
		}
	}
}

func init() {
	RegisterWebApp(&AdminApp{})
	// Tool-group editor's ✨ Suggest button dispatches here. Worker
	// tier (private routing) so the prompt + member descriptions
	// stay local. Registered so the admin routing table surfaces
	// the stage like the other LLM-touching endpoints.
	RegisterRouteStage(RouteStage{
		Key:     "admin.tool_groups.suggest",
		Label:   "Admin: Tool Groups field-suggest",
		Default: "worker",
		Group:   "Admin",
		Private: true,
	})
}

// AdminApp implements WebApp for the administrator panel.
type AdminApp struct {
	db Database
}

func (a *AdminApp) WebPath() string { return "/admin" }
func (a *AdminApp) WebName() string { return "Administrator" }
func (a *AdminApp) WebDesc() string { return "User management, sessions, and system status" }
func (a *AdminApp) WebOrder() int   { return 99 }

// WebWide renders Administrator as a full-width row at regular height — a
// "double" button sitting on its own at the bottom of the dashboard.
func (a *AdminApp) WebWide() bool { return true }

// WebRestricted hides the admin card from non-admin users or disallowed IPs.
func (a *AdminApp) WebRestricted(r *http.Request) bool {
	if a.db == nil {
		return true
	}
	// If no users configured (auth disabled), hide admin panel.
	if !AuthHasUsers(a.db) {
		return true
	}
	// IP allowlist check.
	if !IsAdminAllowed(r) {
		return true
	}
	return !AuthIsAdmin(a.db, r)
}

func (a *AdminApp) RegisterRoutes(mux *http.ServeMux, prefix string) {
	// Grab the database from SetupWebAgentFunc's wiring. The admin app
	// isn't an Agent, so we use AuthDB which is set by the main app.
	if AuthDB != nil {
		a.db = AuthDB()
	}
	// The embedder can go wrong under an unchanged setting (embed_check.go).
	startEmbedderCheck()
	// The judge map maps what it is missing on its own (check_tests.go).
	startCheckMap()
	// How every maintenance pass ended, the scheduled ones too, is kept
	// beside its button (maintenance_history.go).
	OnMaintenanceEnded = a.recordMaintenanceEnd
	// Connectors nobody changed take what their templates write now: a
	// rebuild is how a template revision arrives (connector_template_update.go).
	// In line, not in the background: it is one pass over the connectors,
	// and the first page served should already show its outcome.
	updateFromTemplates()
	sitehelp.Register("admin", a.helpEntries)

	sub := http.NewServeMux()

	// Admin page — framework-rendered (core/ui). Lives at /admin/ (root).
	// Every section is declarative now; the old hand-rolled /admin/legacy
	// surface has been retired.
	// One page per tab: /admin/ is the first tab, /admin/<tab> the others.
	// Every route below is registered on its own path, so this is the only
	// handler a tab's address reaches.
	sub.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		tab := strings.Trim(r.URL.Path, "/")
		if strings.Contains(tab, "/") {
			http.NotFound(w, r)
			return
		}
		// The activity log was a tab of its own; a link to it still lands on
		// the log, wherever the layout puts it.
		if tab == "activity" {
			http.Redirect(w, r, a.WebPath()+"/"+adminSectionLink("Activity Log"), http.StatusFound)
			return
		}
		// A tab from an earlier layout goes to the one that took its sections.
		// The browser keeps the hash across the redirect.
		if to, ok := retiredTabs[tab]; ok {
			http.Redirect(w, r, a.WebPath()+"/"+to, http.StatusFound)
			return
		}
		// First run: an install with no LLM provider cannot do anything, so
		// walk the first admin through connecting one instead of dropping
		// them into a settings page with fifty sections. Dismissable, and
		// self-disabling the moment a provider is saved.
		if systemNeedsSetup(a.db) && !AuthGetFirstRunDismissed(AuthDB(), AuthCurrentUser(r)) {
			http.Redirect(w, r, a.setupWizardPath(), http.StatusFound)
			return
		}
		a.serveNewAdminPage(w, r, tab)
	})

	// First-run wizard (and its skip affordance).
	sub.HandleFunc("/setup", a.handleSetupWizard)

	// API: resource-sharing keys — mint/list, then toggle/delete per key.
	// These administer the grants; the peer-facing surface they authorize is
	// served by core at /api/peer/* and never touches this app. The exact
	// /mint pattern wins over the /api/peer-keys/ subtree that serves {id}:
	// net/http picks the LONGEST matching pattern, so order is cosmetic.
	sub.HandleFunc("/api/peer-keys", jsonapi.Get(a.db, a.handlePeerKeys, a.gate()))
	sub.HandleFunc("/api/peer-keys/mint", jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.peerKeyMintForm, a.gate()),
		"POST": jsonapi.Post(a.db, a.handlePeerKeyMint, a.gate()),
	}.Serve)
	sub.HandleFunc("/api/peer-keys/", a.peerKeyRoutes())

	// API: peers this instance borrows FROM — the consuming side. Adding one
	// probes it immediately, so a peer in the table is a peer that answered.
	sub.HandleFunc("/api/peers", jsonapi.Get(a.db, a.handlePeers, a.gate()))
	sub.HandleFunc("/api/peers/add", jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.peerAddForm, a.gate()),
		"POST": jsonapi.Post(a.db, a.handlePeerAdd, a.gate()),
	}.Serve)
	sub.HandleFunc("/api/peers/", a.peerRoutes())

	// Apps tab: the table of apps with its switches, and each app's page
	// (apps_tab.go).
	//
	// NOT /api/apps: that path is the permission picker's options source
	// (registerSystemRoutes → handleListApps), which answers with a different
	// population — it includes the dynamic per-agent surfaces a grant can name
	// and the switchboard cannot toggle. Both on one path is a duplicate
	// registration, which ServeMux answers with a panic at startup.
	sub.HandleFunc("/api/app-switches", jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.handleApps, a.gate()),
		"POST": jsonapi.Post(a.db, a.handleAppSwitch, a.gate()),
	}.Serve)
	sub.HandleFunc("/api/app-summary", jsonapi.Get(a.db, a.handleAppSummary, a.gate()))
	sub.HandleFunc("/api/app-panels", jsonapi.Get(a.db, a.handleAppPanels, a.gate()))
	// One app's own page, opened from its row in the table.
	sub.HandleFunc("/app", a.handleAppPage)

	// The rest of the API, one file per area. Each register*Routes lives in
	// api_<area>.go beside the handlers it wires; registration order does
	// not matter to the mux.
	a.registerUsersRoutes(sub)
	a.registerSystemRoutes(sub)
	a.registerMaintenanceRoutes(sub)
	a.registerCostRoutes(sub)
	a.registerLLMRoutes(sub)
	a.registerMediaRoutes(sub)
	a.registerTemplatesRoutes(sub)
	a.registerNetConfigRoutes(sub)
	a.registerPricesRoutes(sub)
	a.registerOutboundSiteRoutes(sub)
	a.registerCertExceptionRoutes(sub)
	a.registerAPIWritesRoutes(sub)
	a.registerOutboundRecordRoutes(sub)
	a.registerWebServerRoutes(sub)
	a.registerOfferedChoiceRoutes(sub)
	a.registerCredentialsRoutes(sub)
	a.registerMCPRoutes(sub)
	a.registerConnectorsRoutes(sub)
	a.registerConnectorFixRoutes(sub)
	a.registerConnectorCreateRoutes(sub)
	a.registerSystemDepsRoutes(sub)
	a.registerSystemDepsFixRoutes(sub)
	a.registerArtifactsRoutes(sub)
	a.registerRecipeRoutes(sub)
	a.registerResearchSourcesRoutes(sub)
	a.registerKeystoreRoutes(sub)
	a.registerMediaGenerationRoutes(sub)
	a.registerSystemOneRoutes(sub)
	a.registerCostSourceRoutes(sub)
	a.registerSpendingRoutes(sub)
	a.registerToolsRoutes(sub)
	a.registerSkillsRoutes(sub)
	a.registerGroupsRoutes(sub)
	a.registerRulesRoutes(sub)
	a.registerActivityRoutes(sub)
	a.registerUpdateRoutes(sub)
	a.registerSSORoutes(sub)

	// Gate the entire sub-mux behind IP allowlist + admin check.
	gated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !IsAdminAllowed(r) {
			http.NotFound(w, r)
			return
		}
		if a.db != nil && AuthHasUsers(a.db) && !AuthIsAdmin(a.db, r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		sub.ServeHTTP(w, r)
	})

	if prefix != "" {
		mux.Handle(prefix+"/", http.StripPrefix(prefix, gated))
	} else {
		mux.Handle("/", gated)
	}
}

// gate is requireAdmin as a jsonapi option: every admin endpoint built on
// jsonapi checks it for itself, behind the gate the whole surface sits behind,
// and an install with no accounts yet is admitted as requireAdmin admits it.
func (a *AdminApp) gate() jsonapi.Option { return jsonapi.Authorize(a.requireAdmin) }

// requireAdmin checks admin status and returns 403 if not.
func (a *AdminApp) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	if a.db == nil {
		http.Error(w, "database not available", http.StatusInternalServerError)
		return false
	}
	if AuthHasUsers(a.db) && !AuthIsAdmin(a.db, r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	return true
}

// --- API Handlers ---

// --- DB Browser ---

// truncStr returns s clipped to n runes with an ellipsis appended when
// trimmed. Used for row-level summary fields so the table response stays
// small without losing the head of long replies/triggers.
func truncStr(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
