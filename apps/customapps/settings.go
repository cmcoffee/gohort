// settings.go — an app's tunables. The author declares them on the spec
// (AppSpec.Settings); this file is the surface a person turns them on: the
// Settings page (a FormPanel over the declared fields, nothing bespoke), the
// values endpoint it reads and writes, and the reset that puts the defaults
// back. Values are strings all the way down because an environment variable
// is a string, and that is where every script reads them (see settingsFor).
//
// Where a set value lives follows the setting's scope. The owner's values sit
// in the owner's record base under the app's slug and serve every user of a
// shared app for owner-scoped settings. A user-scoped setting is one person's
// own: it lives in THEIR base, beside their copy of the records, so two people
// sharing one dashboard each keep their own city. The page shows the owner
// everything and a recipient only what is theirs to set.
package customapps

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

// settingsTable holds each person's set values, keyed by app slug, in their
// record base: map[setting name]value.
const settingsTable = "custom_settings"

// secretSettingsTable holds a secret setting's value (type "secret"), each
// encrypted on top of the database's own encryption, as gohort's own tokens
// are (CryptSet): a webhook token or a licence key. Never sent to a page: the
// Settings page shows whether it is set, and scripts get the value.
const secretSettingsTable = "custom_settings_secret"

// secretStandIn is what a secret reads as on a test load (person.go).
const secretStandIn = "stand-in-secret"

// isSecretSetting reports whether s holds a secret.
func isSecretSetting(s AppSetting) bool {
	return strings.EqualFold(strings.TrimSpace(s.Type), "secret")
}

func secretKey(slug, name string) string { return slug + "\x00" + name }

// loadSecret is a secret setting's value in db, and whether one is set.
func loadSecret(db Database, slug, name string) (string, bool) {
	var v string
	if db == nil || !db.Get(secretSettingsTable, secretKey(slug, name), &v) {
		return "", false
	}
	return v, v != ""
}

// saveSecret sets a secret setting's value, encrypted; "" clears it.
func saveSecret(db Database, slug, name, v string) {
	if db == nil {
		return
	}
	if v == "" {
		db.Unset(secretSettingsTable, secretKey(slug, name))
		return
	}
	db.CryptSet(secretSettingsTable, secretKey(slug, name), v)
}

// visibleSettings is the subset of an app's declared settings a person may
// set: the owner sets all of them; anyone else sets only the per-user ones.
func visibleSettings(spec AppSpec, owner bool) []AppSetting {
	out := []AppSetting{}
	for _, s := range spec.Settings {
		if strings.TrimSpace(s.Name) == "" {
			continue
		}
		if owner || s.PerUser() {
			out = append(out, s)
		}
	}
	return out
}

// loadSettingValues reads one person's set values for an app. Missing = none.
func loadSettingValues(db Database, slug string) map[string]string {
	vals := map[string]string{}
	if db != nil {
		db.Get(settingsTable, slug, &vals)
	}
	if vals == nil {
		vals = map[string]string{}
	}
	return vals
}

// settingField is the form control for one declared setting. The declared
// default rides in the help text so a person can see what "revert" means
// before pressing it.
func settingField(s AppSetting) ui.FormField {
	f := ui.FormField{Field: s.Name, Label: s.Label, Help: s.Help}
	if f.Label == "" {
		f.Label = s.Name
	}
	switch strings.ToLower(strings.TrimSpace(s.Type)) {
	case "number":
		f.Type = "number"
		if s.Max > s.Min {
			f.Min, f.Max = s.Min, s.Max
		}
	case "toggle":
		f.Type = "toggle"
	case "choice":
		f.Type = "select"
		for _, o := range s.Options {
			f.Options = append(f.Options, ui.SelectOption{Value: o, Label: o})
		}
	case "secret":
		// Never shown: blank on the page, whatever is set. Typing a value
		// replaces it; Reset clears it.
		f.Type = "password"
	default:
		f.Type = "text"
	}
	if s.Default != "" && f.Type != "toggle" {
		if f.Help != "" {
			f.Help += " "
		}
		f.Help += "Default: " + s.Default + "."
	}
	return f
}

// typedSetting turns a stored string into what the form control expects: a
// number for a number field, a bool for a toggle, the string otherwise.
func typedSetting(s AppSetting, v string) any {
	switch strings.ToLower(strings.TrimSpace(s.Type)) {
	case "number":
		if n, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return n
		}
		return v
	case "toggle":
		return settingTruthy(v)
	}
	return v
}

func settingTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "on", "1", "yes":
		return true
	}
	return false
}

// coerceSetting turns what the form posted into the stored string, refusing a
// value the declaration rules out: a number outside its range, a choice not
// in the list. A toggle is stored as "true"/"false" so a script can read it
// without guessing which spelling of yes it will get.
func coerceSetting(s AppSetting, v any) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s.Type)) {
	case "number":
		var n float64
		switch x := v.(type) {
		case float64:
			n = x
		case json.Number:
			f, err := x.Float64()
			if err != nil {
				return "", fmt.Errorf("%s must be a number", s.Name)
			}
			n = f
		case string:
			f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
			if err != nil {
				return "", fmt.Errorf("%s must be a number", s.Name)
			}
			n = f
		case bool:
			return "", fmt.Errorf("%s must be a number", s.Name)
		default:
			return "", fmt.Errorf("%s must be a number", s.Name)
		}
		if s.Max > s.Min && (n < float64(s.Min) || n > float64(s.Max)) {
			return "", fmt.Errorf("%s must be between %d and %d", s.Name, s.Min, s.Max)
		}
		return strconv.FormatFloat(n, 'f', -1, 64), nil
	case "toggle":
		switch x := v.(type) {
		case bool:
			return strconv.FormatBool(x), nil
		case string:
			return strconv.FormatBool(settingTruthy(x)), nil
		}
		return strconv.FormatBool(settingTruthy(fmt.Sprint(v))), nil
	case "choice":
		val := strings.TrimSpace(fmt.Sprint(v))
		if len(s.Options) > 0 {
			ok := false
			for _, o := range s.Options {
				if o == val {
					ok = true
					break
				}
			}
			if !ok {
				return "", fmt.Errorf("%s must be one of: %s", s.Name, strings.Join(s.Options, ", "))
			}
		}
		return val, nil
	}
	return strings.TrimSpace(fmt.Sprint(v)), nil
}

// settingLabel is what the Settings page calls s.
func settingLabel(s AppSetting) string {
	if l := strings.TrimSpace(s.Label); l != "" {
		return l
	}
	return s.Name
}

// settingsBase is where one person's set values for an app live — their own
// record base, which for a private-DB app is the app's file.
func (T *CustomApps) settingsBase(spec AppSpec, uid string) Database {
	return T.recordBase(spec, uid)
}

// handleSettingsPage renders the app's Settings page: the framework's form
// over the settings this person may set, loading from and saving to the
// values endpoint, with a revert that clears their overrides.
//
// It is the app's ⚙: everything about the app that is the person's own,
// also what it remembers about them (app_memory.go) and, for whoever may
// change the app, the way to Builder.
func (T *CustomApps) handleSettingsPage(w http.ResponseWriter, r *http.Request, spec AppSpec, user, ownerUser string) {
	owner := user == ownerUser
	base := T.WebPath() + "/" + spec.Slug
	fields := []ui.FormField{}
	for _, s := range visibleSettings(spec, owner) {
		f := settingField(s)
		if isSecretSetting(s) {
			state := "Not set."
			if _, set := loadSecret(T.settingsBase(spec, user), spec.Slug, s.Name); set {
				state = "Set: kept encrypted and never shown. Type a new value to replace it; Reset clears it."
			}
			f.Help = strings.TrimSpace(f.Help + " " + state)
		}
		fields = append(fields, f)
	}
	var body ui.Component
	if len(fields) == 0 {
		body = ui.EmptyState{
			Icon:  "⚙",
			Title: "Nothing to set",
			Hint:  "This app declares no settings you can change.",
		}
	} else {
		body = ui.FormPanel{
			Source:       base + "/_settings/values",
			Fields:       fields,
			ResetURL:     base + "/_settings/reset",
			ResetConfirm: "Put every setting on this page back to its default?",
		}
	}
	subtitle := "Each change saves as you make it. Scripts read these the next time they run."
	if !owner {
		subtitle = "Your own settings for this shared app. " + subtitle
	}
	sections := []ui.Section{}
	// The agent the app asks: its chat, and every ask() and run_agent in its
	// scripts. The owner's to change, and the place to put it right when the
	// agent it named was deleted.
	// An agent that is part of the app is not picked here: it is the app's,
	// changed with the app (Builder or Anvil), and the people's agents the
	// picker offers never include it.
	if own := T.appOwnAgent(spec); owner && own != "" {
		sections = append(sections, ui.Section{Title: "Agent", Subtitle: own + " is this app's own agent: it answers the app's chat and every question its page and scripts put to a model. It is part of the app, so it changes with the app, through Builder or Anvil."})
	} else if owner && strings.TrimSpace(spec.AgentID) != "" {
		agentSub := "The agent this app asks: its chat, and every question its page and scripts put to a model. Pick another to switch it."
		if !T.appAgentExists(spec) {
			agentSub = "This app's agent was deleted, so its chat and the questions it asks a model stop working. Pick another agent to get it working again."
		}
		sections = append(sections, ui.Section{Title: "Agent", Subtitle: agentSub, Body: ui.FormPanel{
			Source: base + "/_settings/agent",
			Fields: []ui.FormField{{Field: "agent", Label: "Agent", Type: "select",
				OptionsSource: "/orchestrate/api/console/agent-options"}},
		}})
	}
	conns := connectionsSection(r.Context(), spec, user, ownerUser, base)
	mem := memorySection(spec, base)
	curation := curationSection(spec, user, ownerUser, base)
	change := changeSection(spec, user, ownerUser)
	mcp := T.mcpSection(r, spec, user, ownerUser, base)
	view := viewSection(T.recordBase(spec, user), spec, base)
	reach := reachSection(spec, user, ownerUser, base)
	managers := managersSection(user, ownerUser, base)
	runs := runsSection(user, ownerUser, base)
	// "Nothing to set" says something only where nothing else is shown.
	if len(fields) > 0 || (conns == nil && mem == nil && curation == nil && change == nil && mcp == nil && runs == nil && reach == nil && managers == nil && len(sections) == 0) {
		sections = append(sections, ui.Section{Title: "Settings", Subtitle: subtitle, Body: body})
	}
	// What an imported app needs answered comes first: until it is, the
	// app stays off (app_connections.go).
	if conns != nil {
		sections = append([]ui.Section{*conns}, sections...)
	}
	if mem != nil {
		sections = append(sections, *mem)
	}
	if curation != nil {
		sections = append(sections, *curation)
	}
	if reach != nil {
		sections = append(sections, *reach)
	}
	if managers != nil {
		sections = append(sections, *managers)
	}
	if change != nil {
		sections = append(sections, *change)
	}
	if runs != nil {
		sections = append(sections, *runs)
	}
	if mcp != nil {
		sections = append(sections, *mcp)
	}
	// Last: it is for a page that will not work, not a setting.
	if view != nil {
		sections = append(sections, *view)
	}
	ui.Page{
		Title:     spec.Name + " Settings",
		ShowTitle: true,
		BackURL:   base + "/",
		MaxWidth:  "720px",
		Sections:  sections,

		// The one showing of a key made for the app (app_mcp.go).
		Head: ui.NewHead().ClientAction(appMCPKeyAction, appMCPKeyJS),
	}.ServeHTTP(w, r)
}

// handleSettingsValues is the form's record: GET returns the declared
// defaults overlaid with this person's set values, typed for the controls;
// POST stores what the form sent for the settings this person may set,
// leaving the rest as they were, and refuses a value the declaration rules
// out. Only visible settings are ever read or written here — a recipient
// cannot reach the owner's values by naming them.
func (T *CustomApps) settingsValues(a *appCall) (any, error) {
	stored := loadSettingValues(T.settingsBase(a.spec, a.User), a.spec.Slug)
	out := map[string]any{}
	for _, s := range visibleSettings(a.spec, a.mine()) {
		if isSecretSetting(s) {
			out[s.Name] = "" // never sent: the field's help says whether it is set
			continue
		}
		v, ok := stored[s.Name]
		if !ok {
			v = s.Default
		}
		out[s.Name] = typedSetting(s, v)
	}
	return out, nil
}

// saveSettingsValues is the POST: see settingsValues.
func (T *CustomApps) saveSettingsValues(a *appCall, in map[string]any) (any, error) {
	spec := a.spec
	db := T.settingsBase(spec, a.User)
	stored := loadSettingValues(db, spec.Slug)
	timing := scheduleSettings(spec)
	retime := false
	for _, s := range visibleSettings(spec, a.mine()) {
		v, ok := in[s.Name]
		if !ok {
			continue
		}
		if isSecretSetting(s) {
			// Blank keeps what is set (the form never holds it); a value
			// replaces it.
			if val := strings.TrimSpace(fmt.Sprint(v)); val != "" && v != nil {
				saveSecret(db, spec.Slug, s.Name, val)
			}
			continue
		}
		val, err := coerceSetting(s, v)
		if err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
		// A setting that says when the app refreshes is refused when it
		// does not read as a time, rather than saved and quietly ignored.
		if timing[s.Name] {
			if _, _, err := ScheduleFromSetting(val); err != nil {
				return nil, jsonapi.BadRequest(settingLabel(s) + ": " + err.Error())
			}
			retime = retime || stored[s.Name] != val
		}
		stored[s.Name] = val
	}
	db.Set(settingsTable, spec.Slug, stored)
	if retime && a.mine() {
		T.reconcileAppSchedules(spec)
	}
	return map[string]bool{"ok": true}, nil
}

// resetSettings clears this person's set values for the settings they may
// set, so the declared defaults apply again. The form re-loads itself.
func (T *CustomApps) resetSettings(a *appCall, _ struct{}) (any, error) {
	spec := a.spec
	db := T.settingsBase(spec, a.User)
	stored := loadSettingValues(db, spec.Slug)
	for _, s := range visibleSettings(spec, a.mine()) {
		delete(stored, s.Name)
		if isSecretSetting(s) {
			saveSecret(db, spec.Slug, s.Name, "")
		}
	}
	if len(stored) == 0 {
		db.Unset(settingsTable, spec.Slug)
	} else {
		db.Set(settingsTable, spec.Slug, stored)
	}
	if a.mine() && len(scheduleSettings(spec)) > 0 {
		T.reconcileAppSchedules(spec)
	}
	return map[string]bool{"ok": true}, nil
}

// settingsFor resolves the values an app's scripts see when run for one
// person: the declared defaults, then the owner's set values for owner-scoped
// settings, then the person's own for per-user ones. An anonymous reader (a
// public link) and the owner both get the owner's own copy, so uid is the
// owner there. Every declared setting is present, so a script reads each one
// without a default of its own.
func (T *CustomApps) settingsFor(spec AppSpec, uid string) map[string]string {
	vals := map[string]string{}
	if len(spec.Settings) == 0 {
		return vals
	}
	ownerVals := loadSettingValues(T.settingsBase(spec, spec.Owner), spec.Slug)
	userVals := ownerVals
	if uid != "" && uid != spec.Owner {
		userVals = loadSettingValues(T.settingsBase(spec, uid), spec.Slug)
	}
	for _, s := range spec.Settings {
		if strings.TrimSpace(s.Name) == "" {
			continue
		}
		if isSecretSetting(s) {
			who := spec.Owner
			if s.PerUser() && uid != "" {
				who = uid
			}
			v, _ := loadSecret(T.settingsBase(spec, who), spec.Slug, s.Name)
			vals[s.Name] = v
			continue
		}
		src := ownerVals
		if s.PerUser() {
			src = userVals
		}
		v := s.Default
		if set, ok := src[s.Name]; ok {
			v = set
		}
		vals[s.Name] = v
	}
	return vals
}

// applySettings adds the resolved settings to a script's args, named after
// each setting like every other input. It runs LAST, after the query params
// and the body, so a param — which anyone holding a public link can set —
// never overrides a value someone chose on the Settings page.
//
// It also sets caller, the id of the person the script runs for, and
// caller_role, what they are to the app (owner, manager or user), after
// everything else so neither a param nor a setting can name someone else.
// Without it a shared app's script could not tell who clicked: "one vote per
// person" had nothing to check against but whatever the page chose to send.
// A scheduled fire passes the owner, which is who the shared write stamps.
// caller is the person's alias in this app (appscript.CallerAlias); who they
// are (caller_username, caller_name, caller_email) is told beside it, as an
// agent knows who it is talking to (person.go).
func (T *CustomApps) applySettings(args map[string]any, spec AppSpec, uid string, r ...*http.Request) {
	test := len(r) > 0 && isTestLoad(r[0])
	for k, v := range T.settingsFor(spec, uid) {
		args[k] = v
	}
	// On a test load a secret is a stand-in, so the owner's token never
	// reaches a check's run or an assistant's (person.go).
	if test {
		for _, s := range spec.Settings {
			if isSecretSetting(s) {
				args[s.Name] = secretStandIn
			}
		}
	}
	// Who they are and what they are to the app (AppSpec.Role), set here for
	// the same reason: a script that lets a manager do more must not take
	// that from a param. person.go says what an app is told.
	withPerson(args, spec, uid, r...)
}

// appAgentExists reports whether the agent an app names still resolves for
// its owner. True when orchestrate is not running here, so nothing claims an
// agent is gone without having looked.
func (T *CustomApps) appAgentExists(spec AppSpec) bool {
	orch := agenthost.Get()
	if orch == nil || strings.TrimSpace(spec.AgentID) == "" {
		return true
	}
	_, ok := orch.LookupAppAgent(spec.Owner, spec.AgentID)
	return ok
}

// appOwnAgent is the name of the agent spec asks when that agent is part of
// the app (its own, made for it), "" when it is one of the person's own
// agents, is gone, or no agent host runs here.
func (T *CustomApps) appOwnAgent(spec AppSpec) string {
	orch := agenthost.Get()
	if orch == nil || strings.TrimSpace(spec.AgentID) == "" {
		return ""
	}
	if orch.AgentOwningApp(spec.Owner, spec.AgentID) == "" {
		return ""
	}
	ag, ok := orch.LookupAppAgent(spec.Owner, spec.AgentID)
	if !ok {
		return ""
	}
	return firstNonEmpty(strings.TrimSpace(ag.Name), ag.ID)
}

// settingsAgent is the Agent form's record: {agent}, empty when the agent it
// names is gone. saveSettingsAgent rebinds the app to another of the owner's
// agents. The owner's only.
func (T *CustomApps) settingsAgent(a *appCall) (any, error) {
	orch, err := ownerAgents(a)
	if err != nil {
		return nil, err
	}
	id := ""
	if ag, ok := orch.LookupAppAgent(a.spec.Owner, a.spec.AgentID); ok {
		id = ag.ID
	}
	a.W.Header().Set("Cache-Control", "no-store")
	return map[string]any{"agent": id}, nil
}

func (T *CustomApps) saveSettingsAgent(a *appCall, body struct {
	Agent string `json:"agent"`
}) (any, error) {
	orch, err := ownerAgents(a)
	if err != nil {
		return nil, err
	}
	spec := a.spec
	// The app's own agent is part of it, and so is another app's: neither is
	// swapped here.
	if own := T.appOwnAgent(spec); own != "" {
		return nil, jsonapi.Status(http.StatusConflict, own+" is this app's own agent: it changes with the app, through Builder or Anvil")
	}
	ag, ok := orch.LookupAppAgent(spec.Owner, strings.TrimSpace(body.Agent))
	if !ok || orch.AgentOwningApp(spec.Owner, ag.ID) != "" {
		return nil, jsonapi.BadRequest("pick one of your agents")
	}
	if ag.ID != spec.AgentID {
		spec.AgentID = ag.ID
		// The person's own change, committed to the app's history at once:
		// its note is its message, not the last save's.
		spec.ChangeNote = "Answer with the agent " + firstNonEmpty(strings.TrimSpace(ag.Name), ag.ID) + "\n\nChosen on the app's Settings page."
		SaveAppSpecProved(spec, "agent changed in Settings", a.User, "", RequestIsAdmin(a.R))
	}
	name := strings.TrimSpace(ag.Name)
	if name == "" {
		name = ag.ID
	}
	return map[string]any{"ok": true, "message": "This app now asks " + name + "."}, nil
}

// ownerAgents is the agent host, for the app's owner alone.
func ownerAgents(a *appCall) (agenthost.Host, error) {
	if !a.mine() {
		return nil, jsonapi.Forbidden("only the app's owner can change its agent")
	}
	orch := agenthost.Get()
	if orch == nil {
		return nil, jsonapi.Status(http.StatusServiceUnavailable, "agents are not available here")
	}
	return orch, nil
}
