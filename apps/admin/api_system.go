package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/deps"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/look"
	"github.com/cmcoffee/gohort/core/modelaccess"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/core/ui"
)

// settingsSaveMethod is how every panel backed by api/settings saves: PATCH,
// so a change sends only the field that changed. Several panels share the one
// record, and a POST sends back the whole of it as loaded, which wrote every
// tunable's effective value as an explicit setting and put back whatever
// another panel or another admin had changed since the page opened.
const settingsSaveMethod = "PATCH"

// registerSystemRoutes wires the system API under the admin sub-mux.
func (a *AdminApp) registerSystemRoutes(sub *http.ServeMux) {
	// API: list available apps.
	sub.HandleFunc("/api/apps", jsonapi.Get(a.db, a.handleListApps, a.gate()))

	// API: system status.
	sub.HandleFunc("/api/status", jsonapi.Get(a.db, a.handleStatus, a.gate()))

	// System Hooks — probes optional host binaries (ffmpeg, pdftotext,
	// bwrap, ...) so the admin panel can show what's installed and what each gates.
	sub.HandleFunc("/api/dependencies", jsonapi.Get(a.db, func(c *jsonapi.Call) (any, error) {
		return CheckDependencies(), nil
	}, a.gate()))

	// The settings panels save with PATCH, which sends only the field that
	// changed (see settingsForm). POST and PUT stay for the chip picker and
	// any older caller; every key here is optional, so the handler is a
	// partial update whichever verb carried it.
	sub.HandleFunc("/api/settings", jsonapi.Methods{
		"GET":   jsonapi.Get(a.db, a.handleGetSettings, a.gate()),
		"PUT":   jsonapi.Put(a.db, a.handleUpdateSettings, a.gate()),
		"POST":  jsonapi.Post(a.db, a.handleUpdateSettings, a.gate()),
		"PATCH": jsonapi.Patch(a.db, a.handleUpdateSettings, a.gate()),
	}.Serve)

	// API: revert retrieval/limit tunables to their code defaults.
	sub.HandleFunc("/api/settings/reset-tunables", jsonapi.Methods{
		"POST": jsonapi.Post(a.db, a.handleResetTunables, a.gate()),
	}.Serve)

}

// backgroundWorkLine is the System Status row for maintenance jobs: the ones
// whose last run failed, or that none did. Worded so it stays true of a job
// that has not run yet.
func backgroundWorkLine(failed []string) string {
	if len(failed) == 0 {
		return "No maintenance job failed on its last run"
	}
	return strings.Join(failed, "; ")
}

func (a *AdminApp) handleStatus(c *jsonapi.Call) (any, error) {
	var allow_signup bool
	a.db.Get(WebTable, "allow_signup", &allow_signup)
	sandbox := GetSandboxStatus()
	status := map[string]interface{}{
		// Surfaced because a one-time log line at first use is not somewhere
		// anyone looks, and "every shell command on this host runs at the
		// daemon's privilege" is not a fact an operator should have to
		// discover from scrollback — least of all on macOS, where it is the
		// permanent state and the old warning's advice was impossible.
		"sandbox_backend":  sandbox.Backend,
		"sandbox_confined": sandbox.Confined,
		// The severity the panel colours by. Decided here because only this
		// side knows that false is the bad direction — and a row reading
		// "confined: false" in the same grey as "user count: 3" is the row a
		// reader most needs to notice looking exactly like one they do not.
		"sandbox_status":   map[bool]string{true: "ok", false: "bad"}[sandbox.Confined],
		"sandbox_required": sandbox.Required,
		// Refusing is the state that changed meaning when confinement became
		// the default: an unconfined host no longer runs shell tools anyway,
		// it refuses them. Without this the panel says "confined: false" and
		// an operator reasonably concludes their tools are running wide open,
		// when in fact they are not running at all — opposite diagnoses, and
		// opposite fixes.
		"sandbox_refusing": sandbox.Refusing,
		// Which of the three bypass settings is live. "required: false" alone
		// cannot distinguish "everyone may run unconfined" from "admins may",
		// and those are very different deployments.
		"sandbox_bypass": sandbox.Bypass,
		// What a confined command may CONSUME. "Confined: true" reads as a
		// complete answer and is not one — a command inside a perfect mount
		// namespace can still fill the disk or pin a core — so the ceiling
		// gets its own row rather than living only in an env var nobody can
		// see from here.
		"sandbox_limits": sandbox.LimitSummary,
		"sandbox_advice": sandbox.Advice,
		// What an unconfined command reaches, named, while the bypass lets
		// one run on a host that cannot confine.
		"sandbox_exposure": sandbox.Exposure,
		"tls_enabled":      TLSEnabled(),
		"tls_self_signed":  TLSSelfSignedEnabled(),
		"auth_enabled":     AuthHasUsers(a.db),
		"user_count":       len(AuthListUsers(a.db)),
		"active_sessions":  len(AllLiveSessions()),
		"allow_signup":     allow_signup,
	}
	// A scheduled pass that gave up overnight (the vector repair with the
	// embedder down) said so only in the server log. Its last run is kept now,
	// and a failed one is named here until it next runs.
	failed := a.failedMaintenance()
	status["background_work"] = backgroundWorkLine(failed)
	// The interpreter every script runs on, and where it came from: a host
	// whose python3 is out of support used to run everything on it without
	// saying so (docs/design/sandbox-python.md).
	status["script_python"], status["script_python_status"] = scriptPythonLine(deps.ChosenPython())
	status["background_status"] = map[bool]string{true: "ok", false: "bad"}[len(failed) == 0]
	status["system_one"], status["system_one_status"] = systemOneStatusRow()
	// Two openings that otherwise show only on their own settings: admin
	// pages any address may reach, and features every person may use.
	adminList := ""
	if netgate.LoadAdminAllowedIPsFunc != nil {
		adminList = netgate.LoadAdminAllowedIPsFunc()
	}
	status["admin_addresses"], status["admin_addresses_status"] = adminAddressesRow(adminList)
	status["features_open"], status["features_open_status"] = a.featuresOpenRow()
	return status, nil
}

// adminAddressesRow says who may reach the admin pages: any address when the
// list is blank (a warning, not a fault: it is the default), else the list.
func adminAddressesRow(list string) (string, string) {
	if list = strings.TrimSpace(list); list == "" {
		return "Any address: Admin addresses is blank (Overview > Web Server)", "warn"
	}
	return "Only " + list, "ok"
}

// featuresOpenRow names each shareable feature every person may use as it
// reads now, a feature not set yet included: those read as Everyone so their
// arrival locked nobody out, and are seen otherwise only on Feature Access.
func (a *AdminApp) featuresOpenRow() (string, string) {
	var open []string
	for _, f := range ShareableFeatures() {
		if LoadFeaturePolicy(a.db, f.Key).Everyone() {
			open = append(open, f.Label)
		}
	}
	if len(open) == 0 {
		return "None: each is limited to the people and teams on its list", "ok"
	}
	return strings.Join(open, ", ") + " (Feature Access)", "warn"
}

func (a *AdminApp) handleGetSettings(c *jsonapi.Call) (any, error) {
	// ?app=<mount> is one app's pane on the Apps tab: only the knobs that app
	// claimed, at the same effective values the full record reports.
	if app := strings.TrimSpace(c.R.URL.Query().Get("app")); app != "" {
		resp := map[string]any{}
		for _, s := range TunablesForApp(app) {
			resp[s.Key] = tunableWireValue(s)
		}
		return resp, nil
	}
	var allow_signup, ollama_proxy_enabled bool
	var session_days, session_absolute_days, max_attempts, lockout_minutes, ollama_proxy_port, fetch_cache_quota_mb int
	var service_name, external_url, notify_from string
	a.db.Get(WebTable, "allow_signup", &allow_signup)
	a.db.Get(WebTable, "session_days", &session_days)
	// Presence, not value: 0 is a legal setting here (no ceiling), so an
	// absent key has to be told apart from an operator who chose zero.
	session_absolute_set := a.db.Get(WebTable, "session_absolute_days", &session_absolute_days)
	a.db.Get(WebTable, "max_login_attempts", &max_attempts)
	a.db.Get(WebTable, "lockout_minutes", &lockout_minutes)
	var pwMin int
	var pwSpecial string
	a.db.Get(WebTable, "password_min_length", &pwMin)
	a.db.Get(WebTable, "password_require_special", &pwSpecial)
	pwMin = max(pwMin, 8)
	a.db.Get(WebTable, "service_name", &service_name)
	a.db.Get(WebTable, "external_url", &external_url)
	a.db.Get(WebTable, "notify_from", &notify_from)
	a.db.Get(WebTable, "ollama_proxy_enabled", &ollama_proxy_enabled)
	a.db.Get(WebTable, "ollama_proxy_port", &ollama_proxy_port)
	var ollama_proxy_bind string
	a.db.Get(WebTable, "ollama_proxy_bind", &ollama_proxy_bind)
	if ollama_proxy_bind == "" {
		ollama_proxy_bind = "127.0.0.1" // matches the proxy's own default
	}
	// Presence again: 0 is the documented "disables caching", and showing an
	// operator who chose it the 100 default would have the next save of this
	// panel turn the cache back on.
	if !a.db.Get(WebTable, "fetch_cache_quota_mb", &fetch_cache_quota_mb) || fetch_cache_quota_mb < 0 {
		fetch_cache_quota_mb = 100
	}
	if session_days == 0 {
		session_days = 7
	}
	if !session_absolute_set {
		session_absolute_days = DefaultSessionAbsoluteDays
	}
	if max_attempts == 0 {
		max_attempts = 5
	}
	if lockout_minutes == 0 {
		lockout_minutes = 15
	}
	// Build the proxy URL from the configured port and external host (if set).
	// A loopback-bound proxy answers on localhost and nowhere else, so showing
	// the deployment's external hostname there would hand the operator a URL
	// that cannot work and read as the endpoint being broken.
	//
	// Worked on its own copy: this used to blank external_url itself, which
	// is also what this GET returns for the Site Settings form, so the next
	// save of any panel wrote an empty External URL back (breaking email
	// links and OAuth redirects).
	var proxy_url string
	if ollama_proxy_port > 0 {
		host := "localhost"
		proxy_host_src := external_url
		if ollama_proxy_bind == "127.0.0.1" {
			proxy_host_src = ""
		}
		if proxy_host_src != "" {
			// Strip scheme and path, keep just the hostname.
			h := strings.TrimRight(proxy_host_src, "/")
			h = strings.TrimPrefix(h, "https://")
			h = strings.TrimPrefix(h, "http://")
			if slash := strings.Index(h, "/"); slash >= 0 {
				h = h[:slash]
			}
			if colon := strings.Index(h, ":"); colon >= 0 {
				h = h[:colon]
			}
			if h != "" {
				host = h
			}
		}
		proxy_url = fmt.Sprintf("http://%s:%d", host, ollama_proxy_port)
	}
	// Only expose proxy config when Ollama is the active provider.
	ollama_active := OllamaBackendFunc != nil
	if ollama_active {
		_, m, _ := OllamaBackendFunc()
		ollama_active = m != ""
	}
	ui_theme := AuthGetUITheme(a.db)
	if ui_theme == "" {
		ui_theme = "indigo"
	}
	ui_style := AuthGetUIStyle(a.db)
	if !ui.IsValidStyle(ui_style) {
		ui_style = ui.StyleModern
	}
	var apiKeyAllowQuery string
	a.db.Get(WebTable, "api_key_allow_query", &apiKeyAllowQuery)
	resp := map[string]interface{}{
		"api_key_allow_query":      apiKeyAllowQuery == "on",
		"allow_signup":             allow_signup,
		"session_days":             session_days,
		"session_absolute_days":    session_absolute_days,
		"max_login_attempts":       max_attempts,
		"lockout_minutes":          lockout_minutes,
		"password_min_length":      pwMin,
		"password_require_special": pwSpecial != "off",
		"service_name":             service_name,
		"external_url":             external_url,
		"notify_from":              notify_from,
		"default_apps":             AuthGetDefaultApps(a.db),
		"ollama_proxy_enabled":     ollama_proxy_enabled,
		"ollama_proxy_port":        ollama_proxy_port,
		"ollama_proxy_bind":        ollama_proxy_bind,
		// The proxy's key is never sent back: blank on the form keeps it.
		"ollama_proxy_key":           "",
		"_proxy_key_state":           proxyKeyState(),
		"ollama_proxy_url":           proxy_url,
		"ollama_active":              ollama_active,
		"fetch_cache_quota_mb":       fetch_cache_quota_mb,
		"channel_wake_rules":         AuthGetChannelWakeRules(a.db),
		"channel_default_wake_rules": AuthGetChannelDefaultWakeRules(a.db),
		"ui_theme":                   ui_theme,
		"ui_style":                   ui_style,
		"people_choose_look":         look.PeopleChoose(a.db),
		"doc_brand":                  AuthGetDocBrand(a.db),
		"site_name":                  AuthGetSiteName(a.db),
		"timezone":                   DeploymentTimezoneName(a.db),
	}
	// Tunables — effective values (stored override or spec default), generated
	// from the registry so a newly-registered knob surfaces here automatically.
	for _, s := range AllTunableSpecs() {
		resp[s.Key] = tunableWireValue(s)
	}
	return resp, nil
}

// tunableWireValue is a knob's effective value as a form reads it: a bool for a
// toggle, the option's index as text for a select, otherwise the number.
func tunableWireValue(s TunableSpec) any {
	switch s.Kind {
	case KindBool:
		return TunableEffectiveValue(s.Key) != 0
	case KindChoice:
		return strconv.Itoa(int(TunableEffectiveValue(s.Key)))
	}
	return TunableEffectiveValue(s.Key)
}

// handleUpdateSettings saves what the body names. The body is taken whole: the
// static settings decode into the typed struct below, the tunables come off
// the same bytes as a generic map (validated against the registry).
func (a *AdminApp) handleUpdateSettings(c *jsonapi.Call, raw json.RawMessage) (any, error) {
	r := c.R
	var req struct {
		AllowSignup             *bool     `json:"allow_signup,omitempty"`
		SessionDays             *int      `json:"session_days,omitempty"`
		SessionAbsoluteDays     *int      `json:"session_absolute_days,omitempty"`
		MaxLoginAttempts        *int      `json:"max_login_attempts,omitempty"`
		LockoutMinutes          *int      `json:"lockout_minutes,omitempty"`
		PasswordMinLength       *int      `json:"password_min_length,omitempty"`
		PasswordRequireSpecial  *bool     `json:"password_require_special,omitempty"`
		ServiceName             *string   `json:"service_name,omitempty"`
		ExternalURL             *string   `json:"external_url,omitempty"`
		NotifyFrom              *string   `json:"notify_from,omitempty"`
		DefaultApps             *[]string `json:"default_apps,omitempty"`
		OllamaProxyEnabled      *bool     `json:"ollama_proxy_enabled,omitempty"`
		OllamaProxyPort         *int      `json:"ollama_proxy_port,omitempty"`
		OllamaProxyBind         *string   `json:"ollama_proxy_bind,omitempty"`
		OllamaProxyKey          *string   `json:"ollama_proxy_key,omitempty"`
		FetchCacheQuotaMB       *int      `json:"fetch_cache_quota_mb,omitempty"`
		ChannelWakeRules        *string   `json:"channel_wake_rules,omitempty"`
		ChannelDefaultWakeRules *string   `json:"channel_default_wake_rules,omitempty"`
		UITheme                 *string   `json:"ui_theme,omitempty"`
		UIStyle                 *string   `json:"ui_style,omitempty"`
		PeopleChooseLook        *bool     `json:"people_choose_look,omitempty"`
		DocBrand                *string   `json:"doc_brand,omitempty"`
		SiteName                *string   `json:"site_name,omitempty"`
		Timezone                *string   `json:"timezone,omitempty"`
		APIKeyAllowQuery        *bool     `json:"api_key_allow_query,omitempty"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, jsonapi.BadRequest("invalid request")
	}
	current := c.User
	// ?app=<mount> is an app's pane saving: it may set that app's knobs and
	// nothing else. Without this the address would read as scoped while still
	// accepting every site setting, which is a promise the URL makes and the
	// handler would not keep.
	if app := strings.TrimSpace(r.URL.Query().Get("app")); app != "" {
		var generic map[string]any
		if json.Unmarshal(raw, &generic) == nil && a.applyTunables(generic, TunablesForApp(app), r) {
			InvalidateTunables()
		}
		return map[string]string{"status": "updated"}, nil
	}
	if req.AllowSignup != nil {
		a.db.Set(WebTable, "allow_signup", *req.AllowSignup)
		adminChange(r, activity.Settings, "set allow_signup=%v", *req.AllowSignup)
	}
	if req.SessionAbsoluteDays != nil && *req.SessionAbsoluteDays >= 0 && *req.SessionAbsoluteDays <= 3650 {
		// Written even when 0 — that is the "no ceiling" choice, and storing it
		// is what keeps it from reading as unset on the next load.
		a.db.Set(WebTable, "session_absolute_days", *req.SessionAbsoluteDays)
		adminChange(r, activity.Settings, "set session_absolute_days=%d", *req.SessionAbsoluteDays)
	}
	if req.SessionDays != nil && *req.SessionDays >= 1 && *req.SessionDays <= 90 {
		a.db.Set(WebTable, "session_days", *req.SessionDays)
		adminChange(r, activity.Settings, "set session_days=%d", *req.SessionDays)
	}
	if req.MaxLoginAttempts != nil && *req.MaxLoginAttempts >= 1 && *req.MaxLoginAttempts <= 100 {
		a.db.Set(WebTable, "max_login_attempts", *req.MaxLoginAttempts)
		adminChange(r, activity.Settings, "set max_login_attempts=%d", *req.MaxLoginAttempts)
	}
	if req.PasswordMinLength != nil {
		if *req.PasswordMinLength < 8 || *req.PasswordMinLength > 128 {
			return nil, jsonapi.BadRequest("the minimum password length is 8 to 128 characters")
		}
		a.db.Set(WebTable, "password_min_length", *req.PasswordMinLength)
		adminChange(r, activity.Settings, "set password_min_length=%d", *req.PasswordMinLength)
	}
	if req.PasswordRequireSpecial != nil {
		v := map[bool]string{true: "on", false: "off"}[*req.PasswordRequireSpecial]
		a.db.Set(WebTable, "password_require_special", v)
		adminChange(r, activity.Settings, "set password_require_special=%s", v)
	}
	if req.LockoutMinutes != nil && *req.LockoutMinutes >= 1 && *req.LockoutMinutes <= 1440 {
		a.db.Set(WebTable, "lockout_minutes", *req.LockoutMinutes)
		adminChange(r, activity.Settings, "set lockout_minutes=%d", *req.LockoutMinutes)
	}
	if req.ServiceName != nil {
		a.db.Set(WebTable, "service_name", *req.ServiceName)
		adminChange(r, activity.Settings, "set service_name=%q", *req.ServiceName)
	}
	if req.ExternalURL != nil {
		a.db.Set(WebTable, "external_url", *req.ExternalURL)
		adminChange(r, activity.Settings, "set external_url=%q", *req.ExternalURL)
	}
	if req.APIKeyAllowQuery != nil {
		// Stored as "on"/"off" rather than a bool: gob omits a false bool, so
		// a stored false and a value that was never set read the same, and for
		// this setting those two must not be the same — unset has to mean off.
		v := "off"
		if *req.APIKeyAllowQuery {
			v = "on"
		}
		a.db.Set(WebTable, "api_key_allow_query", v)
		// Logged as the security decision it is, with who made it: turning
		// this on puts a blanket auth bypass back into URLs, where it reaches
		// browser history and every proxy log in between.
		adminChange(r, activity.Settings, "set api_key_allow_query=%s", v)
	}
	if req.NotifyFrom != nil {
		a.db.Set(WebTable, "notify_from", *req.NotifyFrom)
		adminChange(r, activity.Settings, "set notify_from=%q", *req.NotifyFrom)
	}
	if req.DefaultApps != nil {
		AuthSetDefaultApps(a.db, *req.DefaultApps)
		adminChange(r, activity.Settings, "set default_apps=%v", *req.DefaultApps)
	}
	if req.OllamaProxyEnabled != nil {
		a.db.Set(WebTable, "ollama_proxy_enabled", *req.OllamaProxyEnabled)
		adminChange(r, activity.Settings, "set ollama_proxy_enabled=%v", *req.OllamaProxyEnabled)
	}
	if req.OllamaProxyPort != nil && *req.OllamaProxyPort >= 0 && *req.OllamaProxyPort <= 65535 {
		a.db.Set(WebTable, "ollama_proxy_port", *req.OllamaProxyPort)
		adminChange(r, activity.Settings, "set ollama_proxy_port=%d", *req.OllamaProxyPort)
	}
	// Blank keeps the key (the form never shows it); anything else replaces it.
	if req.OllamaProxyKey != nil && strings.TrimSpace(*req.OllamaProxyKey) != "" {
		modelaccess.SetProxyKey(*req.OllamaProxyKey)
		adminChange(r, activity.Settings, "set a new Ollama proxy key")
	}
	if req.OllamaProxyBind != nil {
		bind := strings.TrimSpace(*req.OllamaProxyBind)
		// Only the two answers the form offers. A free-typed address that does
		// not parse would silently fail to bind at next start, and the operator
		// would find out from a missing endpoint rather than from this form.
		if bind != "127.0.0.1" && bind != "0.0.0.0" {
			return nil, jsonapi.BadRequest("ollama_proxy_bind must be 127.0.0.1 (this machine only) or 0.0.0.0 (all interfaces)")
		}
		a.db.Set(WebTable, "ollama_proxy_bind", bind)
		// Logged at Warn when it widens: this is the one setting on the page
		// that turns a local endpoint into a network-reachable one.
		if bind == "0.0.0.0" {
			Warn("[admin] user %q exposed the Ollama proxy on all interfaces: requests from other machines now need the proxy key", current)
		} else {
			adminChange(r, activity.Settings, "set ollama_proxy_bind=%s", bind)
		}
	}
	if req.FetchCacheQuotaMB != nil && *req.FetchCacheQuotaMB >= 0 && *req.FetchCacheQuotaMB <= 10240 {
		a.db.Set(WebTable, "fetch_cache_quota_mb", *req.FetchCacheQuotaMB)
		adminChange(r, activity.Settings, "set fetch_cache_quota_mb=%d", *req.FetchCacheQuotaMB)
	}
	if req.ChannelWakeRules != nil {
		AuthSetChannelWakeRules(a.db, strings.TrimSpace(*req.ChannelWakeRules))
		adminChange(r, activity.Settings, "updated channel_wake_rules (%d chars)", len(strings.TrimSpace(*req.ChannelWakeRules)))
	}
	if req.ChannelDefaultWakeRules != nil && strings.TrimSpace(*req.ChannelDefaultWakeRules) != strings.TrimSpace(AuthGetChannelDefaultWakeRules(a.db)) {
		AuthSetChannelDefaultWakeRules(a.db, *req.ChannelDefaultWakeRules)
		adminChange(r, activity.Settings, "updated channel_default_wake_rules (%d chars)", len(strings.TrimSpace(*req.ChannelDefaultWakeRules)))
	}
	if req.UITheme != nil {
		// Validate against the theme registry (core/ui) so a typo can't blank
		// the whole UI — and so it stays correct as themes are added.
		if t := strings.TrimSpace(*req.UITheme); ui.IsValidTheme(t) {
			AuthSetUITheme(a.db, t)
			adminChange(r, activity.Settings, "set ui_theme=%q", t)
		} else {
			Log("[admin] user %q tried to set unknown ui_theme=%q: ignored", current, t)
		}
	}
	if req.PeopleChooseLook != nil {
		look.SetPeopleChoose(a.db, *req.PeopleChooseLook)
		adminChange(r, activity.Settings, "set people_choose_look=%v", *req.PeopleChooseLook)
	}
	if req.UIStyle != nil {
		if s := strings.TrimSpace(*req.UIStyle); ui.IsValidStyle(s) {
			AuthSetUIStyle(a.db, s)
			adminChange(r, activity.Settings, "set ui_style=%q", s)
		} else {
			Log("[admin] user %q tried to set unknown ui_style=%q: ignored", current, s)
		}
	}
	if req.DocBrand != nil {
		AuthSetDocBrand(a.db, strings.TrimSpace(*req.DocBrand)) // also syncs PDFBranding live
		adminChange(r, activity.Settings, "set doc_brand=%q", strings.TrimSpace(*req.DocBrand))
	}
	if req.SiteName != nil {
		AuthSetSiteName(a.db, strings.TrimSpace(*req.SiteName))
		adminChange(r, activity.Settings, "set site_name=%q", strings.TrimSpace(*req.SiteName))
	}
	if req.Timezone != nil {
		// Validate against the zone resolver so a typo can't strand the
		// deployment in the wrong zone on next boot. Blank clears the override
		// (back to host zone). Stored as the canonical IANA name. Takes effect
		// on restart — reassigning time.Local live would race concurrent
		// formatting.
		if tz := strings.TrimSpace(*req.Timezone); tz == "" {
			a.db.Set(WebTable, TimezoneKey, "")
			adminChange(r, activity.Settings, "cleared timezone (host zone; applies on restart)")
		} else if _, iana, err := ResolveZone(tz); err != nil {
			Log("[admin] user %q tried to set unknown timezone=%q: ignored", current, tz)
		} else {
			a.db.Set(WebTable, TimezoneKey, iana)
			adminChange(r, activity.Settings, "set timezone=%q (applies on restart)", iana)
		}
	}
	// Tunables — validated against the registry, so adding a knob needs no
	// change here. A present numeric key within its spec's [Min, Max] is
	// stored as float64 (TuneInt casts); out-of-range or non-numeric is
	// silently ignored. Invalidate the cache once if anything changed.
	//
	// A value is stored only when it is an actual override. The GET reports
	// every knob at its EFFECTIVE value, and a panel that posts back the whole
	// record it loaded used to write each one as an explicit setting, so
	// saving one unrelated field froze every knob at today's default and a
	// later release's better default never reached this deployment. So a
	// value equal to what is already stored is left alone, and a value equal
	// to the default is stored as no value at all (which also clears a pin
	// the old behaviour left behind).
	var generic map[string]any
	if json.Unmarshal(raw, &generic) == nil && a.applyTunables(generic, AllTunableSpecs(), r) {
		InvalidateTunables()
	}
	return map[string]string{"status": "updated"}, nil
}

// applyTunables stores the knobs in generic that specs names, validated against
// each spec, and reports whether anything changed. The caller invalidates the
// cache once.
func (a *AdminApp) applyTunables(generic map[string]any, specs []TunableSpec, r *http.Request) bool {
	tuned := false
	for _, s := range specs {
		v, ok := generic[s.Key]
		if !ok {
			continue
		}
		// Numbers decode as float64; a KindBool toggle POSTs true/false, and
		// a KindChoice select its option's index as text.
		var f float64
		switch val := v.(type) {
		case float64:
			f = val
		case string:
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if s.Kind != KindChoice || err != nil {
				continue
			}
			f = float64(n)
		case bool:
			if s.Kind != KindBool {
				continue // a bool for a non-bool knob is malformed; ignore
			}
			if val {
				f = 1
			}
		default:
			continue
		}
		if f < s.Min || f > s.Max {
			continue
		}
		// Saving a knob retires the one it replaced, whose stored value
		// was being read as this one's until now.
		if s.FormerKey != "" {
			var former float64
			if a.db.Get(WebTable, s.FormerKey, &former) {
				a.db.Unset(WebTable, s.FormerKey)
				adminChange(r, activity.Settings, "removed %s, replaced by %s", s.FormerKey, s.Key)
				tuned = true
			}
		}
		var stored float64
		has := a.db.Get(WebTable, s.Key, &stored)
		if f == s.Default {
			if has {
				a.db.Unset(WebTable, s.Key)
				adminChange(r, activity.Settings, "set %s back to its default (%g)", s.Key, f)
				tuned = true
			}
			continue
		}
		if has && stored == f {
			continue
		}
		a.db.Set(WebTable, s.Key, f)
		adminChange(r, activity.Settings, "set %s=%g", s.Key, f)
		tuned = true
	}
	return tuned
}

// handleResetTunables clears every retrieval/limit tunable override so the
// getters fall back to their code defaults. Backs the "Revert to defaults"
// button on the admin Retrieval & limits panel.
func (a *AdminApp) handleResetTunables(c *jsonapi.Call, _ struct{}) (any, error) {
	r := c.R
	// Optional ?category=X scopes the revert to one section's knobs; absent,
	// every tunable resets. Either way the getters fall back to spec defaults.
	//
	// ?app=X scopes it to the knobs that app claimed instead, for its pane on
	// the Apps tab. Checked first and never combined with the unscoped case: an
	// app with no claims must revert nothing, not fall through to everything.
	cat := r.URL.Query().Get("category")
	if app := strings.TrimSpace(r.URL.Query().Get("app")); app != "" {
		for _, s := range TunablesForApp(app) {
			a.db.Unset(WebTable, s.Key)
		}
		InvalidateTunables()
		adminChange(r, activity.Settings, "reverted tunables to defaults (app=%q)", app)
		return map[string]string{"status": "reset"}, nil
	}
	for _, s := range AllTunableSpecs() {
		if cat == "" || s.Category == cat {
			a.db.Unset(WebTable, s.Key)
		}
	}
	InvalidateTunables()
	adminChange(r, activity.Settings, "reverted tunables to defaults (category=%q)", cat)
	return map[string]string{"status": "reset"}, nil
}

// appInfo is one app the access pickers offer.
type appInfo struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

// appSwitchedOffMark follows the name of an app switched off on the Apps tab
// wherever an app is granted.
const appSwitchedOffMark = " (switched off on the Apps tab)"

// handleListApps returns all registered web apps (excluding admin and
// any app that implements WebHidden() returning true) for the app
// assignment UI. Hidden apps are routing-only surfaces (e.g. the
// /agents/ umbrella that fans out to per-slug exposed agents) — they
// shouldn't appear as togglable items in the per-user / default-apps
// pickers.
func (a *AdminApp) handleListApps(c *jsonapi.Call) (any, error) {
	type hidden interface{ WebHidden() bool }
	isHidden := func(wa WebApp) bool {
		if h, ok := wa.(hidden); ok && h.WebHidden() {
			return true
		}
		return false
	}
	var apps []appInfo
	// AllWebApps rather than the same three-registry walk written out again. It
	// was correct in reach — this is where the pattern came from — but it dedups
	// nothing, so an app arriving as both a WebApp and an App was listed twice.
	// One function answering "what runs here" is also what keeps this list from
	// disagreeing with the dashboard and the Apps tab, which is how the tab came
	// to render sections for apps its own lookup could not find.
	for _, wa := range AllWebApps() {
		if wa.WebPath() == "/admin" || isHidden(wa) {
			continue
		}
		apps = append(apps, appInfo{Path: wa.WebPath(), Name: wa.WebName()})
	}
	// Dynamic grantable apps — surfaces (like orchestrate) that
	// produce one logical "app" per record (e.g. each exposed agent
	// at /agents/<slug>) implement GrantableAppListSource so we can
	// surface them in the user-apps picker. Without this, admins
	// can't grant per-agent access through the standard permission UI.
	for _, ag := range RegisteredApps() {
		if src, ok := ag.(GrantableAppListSource); ok {
			for _, ga := range src.ListGrantableApps() {
				apps = append(apps, appInfo{Path: ga.Path, Name: ga.Name})
			}
		}
	}
	// Deduplicate, and mark an app switched off on the Apps tab. Granting
	// and switching on are separate: an app granted to everyone, and a
	// default, stayed off the dashboard for everyone, gear list included,
	// while every one of these pickers showed it as granted. Marked rather
	// than left out, so a grant already saved stays in view.
	seen := make(map[string]bool)
	var unique []appInfo
	for _, ap := range apps {
		if !seen[ap.Path] {
			seen[ap.Path] = true
			if !AppEnabled(a.db, ap.Path) {
				ap.Name += appSwitchedOffMark
			}
			unique = append(unique, ap)
		}
	}
	return unique, nil
}

// scriptPythonLine is the Script Python row: the version, its path and where
// it came from, and the severity it shows in. Out of support (older than
// 3.9) or not answering shows as bad, since every script runs on it.
func scriptPythonLine(c deps.PythonChoice) (string, string) {
	if !c.OK {
		return "none answered (" + c.Path + "): scripts cannot run. Install python3." + strconv.Itoa(deps.MinPreferredPython) + " or newer, or set [paths] python in gohort.ini", "bad"
	}
	from := map[string]string{"gohort.ini": "set in gohort.ini", "search": "the newest on PATH", "fallback": "plain python3"}[c.Source]
	line := c.Version() + " (" + c.Path + ", " + from + ")"
	if c.Major == 3 && c.Minor < deps.MinPreferredPython {
		return line + ": out of support. Install python3." + strconv.Itoa(deps.MinPreferredPython) + " or newer, or set [paths] python in gohort.ini", "bad"
	}
	return line, "ok"
}

// proxyKeyState says whether the Ollama proxy has a key, for the settings
// form, without the key.
func proxyKeyState() string {
	if modelaccess.ProxyKey() != "" {
		return "Set. Requests from other machines must carry it."
	}
	return "Not set: nothing from another machine gets in."
}
