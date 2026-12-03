package orchestrate

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/recquery"
	"github.com/cmcoffee/gohort/core/ui"
)

// appSpecSections reads the stored AUTHORING sections off a spec — the shape
// update accepts, which is what a comparison against an incoming update needs.
// Empty for a spec written before that field existed; the guard then has
// nothing to compare and stays quiet, which is the right way to be wrong.
func appSpecSections(spec AppSpec) []map[string]any {
	if len(spec.Sections) == 0 {
		return nil
	}
	var raw []any
	if json.Unmarshal(spec.Sections, &raw) != nil {
		return nil
	}
	return appProposedSections(raw)
}

// appProposedSections normalizes an incoming sections array for comparison.
func appProposedSections(raw any) []map[string]any {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			out = append(out, normalizeSection(m))
		}
	}
	return out
}

// appFormFields converts the declarative fields array into ui.FormField values.
func appFormFields(raw any) []ui.FormField {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []ui.FormField
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		// `name` is accepted as an alias for `field`. The two spellings mean the
		// same thing to an author, the pipeline section already took `name`, and
		// refusing it here made ONE key behave differently in three sections —
		// which cost six round-trips of "a form section needs at least one
		// field" against a payload that plainly carried three.
		field := strings.TrimSpace(firstNonEmptyStr(mapStr(m, "field"), mapStr(m, "name")))
		if field == "" {
			continue
		}
		ff := ui.FormField{
			Field:       field,
			Label:       firstNonEmptyStr(mapStr(m, "label"), field),
			Type:        firstNonEmptyStr(strings.ToLower(mapStr(m, "type")), "text"),
			Placeholder: mapStr(m, "placeholder"),
			Help:        mapStr(m, "help"),
			Rows:        intFromArgs(m, "rows"),
		}
		if opts := appSelectOptions(m["options"]); len(opts) > 0 {
			ff.Options = opts
		}
		out = append(out, ff)
	}
	return out
}

func appSelectOptions(raw any) []ui.SelectOption {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []ui.SelectOption
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		v := strings.TrimSpace(mapStr(m, "value"))
		if v == "" {
			continue
		}
		out = append(out, ui.SelectOption{Value: v, Label: firstNonEmptyStr(mapStr(m, "label"), v)})
	}
	return out
}

func appTableCols(raw any) []ui.Col {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []ui.Col
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		// Same alias as appFormFields — one spelling, one meaning, everywhere.
		field := strings.TrimSpace(firstNonEmptyStr(mapStr(m, "field"), mapStr(m, "name")))
		if field == "" {
			continue
		}
		out = append(out, ui.Col{
			Field: field,
			Label: mapStr(m, "label"),
			Flex:  intFromArgs(m, "flex"),
			Mute:  boolArg(m, "mute"),
			Link:  strings.TrimSpace(mapStr(m, "link")),
		})
	}
	return out
}

// appRecordWriteInvalidations lists the data-source URLs a record write (a form
// save or an action) must refresh: the plain record lists ("records") PLUS every
// script-backed panel, because a data source computes its output FROM the stored
// records. Returning the data/<name> sources here is what connects a form/action
// (which changes records) to a source_script table/display (which renders a
// function of those records) — omit them and the computed panel silently goes
// stale after every save (the "set a city but the weather never updates" bug).
func appRecordWriteInvalidations(spec AppSpec) []string {
	out := []string{"records"}
	for _, ds := range spec.DataSources {
		out = append(out, "data/"+ds.Name)
	}
	return out
}

// appSectionSource resolves where a table/display reads its data: the generic
// record store ("records") by default, or a script-backed data source
// ("data/<name>") when the section names one via source_script.
func appSectionSource(m map[string]any) string {
	if name := slugify(mapStr(m, "source_script")); name != "" {
		return "data/" + name
	}
	return "records"
}

// appDataSources parses the declarative data_sources array into AppDataSource
// records. Each needs a name + script; language defaults to python at dispatch.
// notes reports back anything the author must know that the parse changed or
// dropped — a slugified name means every reference (source_script, an html
// section's fetch path) must use the NEW spelling, and a silently skipped entry
// reads as "saved" when it wasn't.
func appDataSources(raw any) (out []AppDataSource, notes []string) {
	arr, ok := raw.([]any)
	if !ok {
		return nil, nil
	}
	for i, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			notes = append(notes, fmt.Sprintf("data_sources entry %d IGNORED: not an object", i+1))
			continue
		}
		given := strings.TrimSpace(mapStr(m, "name"))
		name := slugify(given)
		script := mapStr(m, "script")
		if fixed, ok := appUnescapeScript(script); ok {
			script = fixed
			notes = append(notes, fmt.Sprintf("data source %q arrived as ONE line with its newlines written as \\n; it was decoded into real lines. Send a script's newlines as newlines", given))
		}
		if name == "" || strings.TrimSpace(script) == "" {
			notes = append(notes, fmt.Sprintf("data_sources entry %d IGNORED: needs both a name and a script", i+1))
			continue
		}
		if name != given {
			notes = append(notes, fmt.Sprintf("data source %q is registered as %q (names are slugified: lowercase, non-alphanumerics → \"-\"), reference it by the slugified name in source_script and in any fetch of data/%s", given, name, name))
		}
		caps, cnotes := appScriptCaps(m["capabilities"], "data source "+strconv.Quote(name))
		notes = append(notes, cnotes...)
		reads, rnote := appReads(m["reads"], "data source "+strconv.Quote(name))
		if rnote != "" {
			notes = append(notes, rnote)
		}
		out = append(out, AppDataSource{
			Name:         name,
			Language:     strings.ToLower(strings.TrimSpace(mapStr(m, "language"))),
			Script:       script,
			Capabilities: caps,
			Reads:        reads,
			Inputs:       appInputs(m["inputs"]),
			Expose:       mapBool(m, "expose"),
			ManagersOnly: mapBool(m, "managers_only"),
		})
	}
	return out, notes
}

// appUnescapeScript decodes a script that arrived escaped a second time: one
// line, its newlines written as the two characters \n. A build sent its data
// source that way and python stopped at line 1, a SyntaxError that read as
// the script's fault rather than the encoding's. A script with real newlines,
// or a one-liner whose only \n is inside a string, is left alone.
func appUnescapeScript(script string) (string, bool) {
	if strings.Contains(script, "\n") || strings.Count(script, `\n`) < 3 {
		return script, false
	}
	r := strings.NewReplacer(`\\`, `\`, `\n`, "\n", `\t`, "\t", `\"`, `"`, `\'`, `'`)
	return r.Replace(script), true
}

// appInputs is an action's declared inputs: an object of name to what to give
// it. Names are kept as written (they arrive as the script's env vars), blank
// ones dropped.
func appInputs(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := map[string]string{}
	for k, d := range m {
		if k = strings.TrimSpace(k); k != "" {
			out[k] = strings.TrimSpace(fmt.Sprint(d))
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// appConfirm is an action's confirm prompt. It is text, but an author reads
// it as a switch: confirm:false was stored as the prompt "false", so the
// button asked "false" before every click. false (or "false") is no prompt,
// true asks a plain question, and anything else is the prompt itself.
func appConfirm(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case bool:
		if t {
			return "Are you sure?"
		}
		return ""
	}
	s := strings.TrimSpace(fmt.Sprint(v))
	switch strings.ToLower(s) {
	case "false", "no", "0", "none":
		return ""
	case "true", "yes":
		return "Are you sure?"
	}
	return s
}

// appScriptCaps keeps the capabilities the sandbox hook knows: fetch, log,
// browse_page, and the per-credential secret:<name> / fetch_via:<name>. An
// unknown one is dropped with a note. Dropping matters more than it looks: ANY
// list replaces the default grant (fetch, log), so capabilities:["json"]
// silently took fetch away from a script that needed it. A list of nothing
// but unknown names therefore becomes no list, which keeps the defaults.
func appScriptCaps(raw any, label string) ([]string, []string) {
	given := appStringList(raw)
	if len(given) == 0 {
		return given, nil
	}
	var keep, dropped []string
	for _, c := range given {
		switch {
		// run_agent and run_pipeline are documented to the author and served
		// by the hook, and were missing here, so a script declaring either
		// had it dropped at save and was refused at run.
		case c == "fetch", c == "log", c == "browse_page", c == "ask", c == "run_agent", c == "run_pipeline", c == "knowledge_add",
			strings.HasPrefix(c, "secret:") && len(c) > len("secret:"),
			strings.HasPrefix(c, "fetch_via:") && len(c) > len("fetch_via:"),
			strings.HasPrefix(c, "tool:") && len(c) > len("tool:"):
			keep = append(keep, c)
		default:
			dropped = append(dropped, c)
		}
	}
	var notes []string
	if len(dropped) > 0 {
		notes = append(notes, fmt.Sprintf("%s: capabilities %s IGNORED (known: fetch, log, browse_page, ask, run_agent, run_pipeline, knowledge_add, secret:<credential>, fetch_via:<credential>, tool:<tool name>; reading env vars and printing JSON need none)", label, strings.Join(dropped, ", ")))
	}
	if len(keep) == 0 {
		return nil, notes
	}
	return keep, notes
}

// appActionDefs parses the declarative actions array into AppAction records.
// notes mirrors appDataSources: renames and dropped entries are reported, not
// swallowed.
func appActionDefs(raw any) (out []AppAction, notes []string) {
	arr, ok := raw.([]any)
	if !ok {
		return nil, nil
	}
	for i, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			notes = append(notes, fmt.Sprintf("actions entry %d IGNORED: not an object", i+1))
			continue
		}
		given := strings.TrimSpace(mapStr(m, "name"))
		name := slugify(given)
		script := mapStr(m, "script")
		if fixed, ok := appUnescapeScript(script); ok {
			script = fixed
			notes = append(notes, fmt.Sprintf("action %q arrived as ONE line with its newlines written as \\n; it was decoded into real lines. Send a script's newlines as newlines", given))
		}
		if name == "" || strings.TrimSpace(script) == "" {
			notes = append(notes, fmt.Sprintf("actions entry %d IGNORED: needs both a name and a script", i+1))
			continue
		}
		if name != given {
			notes = append(notes, fmt.Sprintf("action %q is registered as %q (names are slugified: lowercase, non-alphanumerics → \"-\"), its endpoint is action/%s", given, name, name))
		}
		caps, cnotes := appScriptCaps(m["capabilities"], "action "+strconv.Quote(name))
		notes = append(notes, cnotes...)
		reads, rnote := appReads(m["reads"], "action "+strconv.Quote(name))
		if rnote != "" {
			notes = append(notes, rnote)
		}
		act := AppAction{
			Reads:        reads,
			Name:         name,
			Label:        strings.TrimSpace(mapStr(m, "label")),
			Desc:         strings.TrimSpace(firstNonEmptyStr(mapStr(m, "desc"), mapStr(m, "description"))),
			Language:     strings.ToLower(strings.TrimSpace(mapStr(m, "language"))),
			Script:       script,
			Capabilities: caps,
			Confirm:      appConfirm(m["confirm"]),
			Inputs:       appInputs(m["inputs"]),
			Expose:       mapBool(m, "expose"),
			ManagersOnly: mapBool(m, "managers_only"),
		}
		sch, snotes := appSchedule(m["schedule"], name)
		act.Schedule = sch
		notes = append(notes, snotes...)
		out = append(out, act)
	}
	return out, notes
}

// appSchedule parses an action's optional `schedule` object into an *AppSchedule
// (the self-update cadence). Returns nil when there's no schedule or it names no
// cadence. Notes report a floored interval, a cron/interval clash, or a schedule
// object that would do nothing — the same "report, don't swallow" contract the
// rest of app_def parsing follows.
func appSchedule(raw any, action string) (*AppSchedule, []string) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, nil
	}
	var notes []string
	sch := &AppSchedule{Cron: strings.TrimSpace(mapStr(m, "cron")), Setting: strings.TrimSpace(mapStr(m, "setting"))}
	if f, ok := floatVal(m["interval_seconds"]); ok && f > 0 {
		sch.IntervalSeconds = int(f)
	}
	if f, ok := floatVal(m["max_idle_days"]); ok && f > 0 {
		sch.MaxIdleDays = int(f)
	}
	// Cron and interval are mutually exclusive at the engine (cron wins); make the
	// stored spec unambiguous and say so.
	if sch.Cron != "" && sch.IntervalSeconds > 0 {
		notes = append(notes, fmt.Sprintf("action %q schedule sets both cron and interval_seconds: using cron, ignoring the interval", action))
		sch.IntervalSeconds = 0
	}
	if sch.IntervalSeconds > 0 && sch.IntervalSeconds < MinAppScheduleSeconds {
		notes = append(notes, fmt.Sprintf("action %q schedule interval_seconds %d is below the %d-second minimum for unattended updates: it will run every %d seconds", action, sch.IntervalSeconds, MinAppScheduleSeconds, MinAppScheduleSeconds))
		sch.IntervalSeconds = MinAppScheduleSeconds
	}
	if !sch.Scheduled() {
		notes = append(notes, fmt.Sprintf("action %q has a schedule object with no cron, interval_seconds or setting: it will NOT self-update (add one)", action))
		return nil, notes
	}
	return sch, notes
}

// appScheduleSettingNotes checks each schedule that names a setting against
// the app's settings: it must be one, the owner's (only the owner's copy
// fires), and its default should say when to run, or the action runs on the
// schedule's own cadence (or not at all) until the owner sets it.
func appScheduleSettingNotes(spec AppSpec) []string {
	byName := map[string]AppSetting{}
	for _, s := range spec.Settings {
		byName[s.Name] = s
	}
	var notes []string
	for _, a := range spec.Actions {
		if a.Schedule == nil || a.Schedule.Setting == "" {
			continue
		}
		s, ok := byName[a.Schedule.Setting]
		switch {
		case !ok:
			notes = append(notes, fmt.Sprintf("action %q schedule names setting %q, which the app does not declare: add it to settings (scope owner, default like \"06:00\")", a.Name, a.Schedule.Setting))
		case s.PerUser():
			notes = append(notes, fmt.Sprintf("action %q schedule names setting %q, which is per user: only the owner's copy self-updates, so make it scope owner", a.Name, s.Name))
		default:
			if _, _, err := ScheduleFromSetting(s.Default); err != nil {
				fallback := "it will not run until the owner sets it"
				if a.Schedule.IntervalSeconds > 0 || a.Schedule.Cron != "" {
					fallback = "it runs on the schedule's own cron or interval until the owner sets it"
				}
				notes = append(notes, fmt.Sprintf("action %q schedule setting %q has a default that does not say when to run (%v): %s", a.Name, s.Name, err, fallback))
			}
		}
	}
	return notes
}

// appStringList coerces a declarative value to []string: a JSON array of
// strings, or a single string. Empty entries are dropped.
func appStringList(raw any) []string {
	var out []string
	switch v := raw.(type) {
	case []any:
		for _, e := range v {
			if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	case string:
		if strings.TrimSpace(v) != "" {
			out = append(out, strings.TrimSpace(v))
		}
	}
	return out
}

func appDisplayPairs(raw any) []ui.DisplayPair {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []ui.DisplayPair
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		field := strings.TrimSpace(mapStr(m, "field"))
		if field == "" {
			continue
		}
		out = append(out, ui.DisplayPair{Label: firstNonEmptyStr(mapStr(m, "label"), field), Field: field})
	}
	return out
}

// appChartSeries parses the declarative series array into ui.ChartSeries.
// Each item is {name?, points?:[numbers]} for bar/line/area, or
// {name?, value?:number} for a pie slice.
func appChartSeries(raw any) []ui.ChartSeries {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []ui.ChartSeries
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		s := ui.ChartSeries{
			Name:   strings.TrimSpace(mapStr(m, "name")),
			Points: appFloatList(m["points"]),
		}
		if v, ok := floatVal(m["value"]); ok {
			s.Value = &v
		}
		if len(s.Points) == 0 && s.Value == nil && s.Name == "" {
			continue
		}
		out = append(out, s)
	}
	return out
}

// appChartOptions reads the flat chart tweaks off a section map (height /
// width / stacked / legend). Returns nil when none are set so the
// renderer's defaults apply.
func appChartOptions(m map[string]any) *ui.ChartOptions {
	opt := ui.ChartOptions{
		Height:  intFromArgs(m, "height"),
		Width:   intFromArgs(m, "width"),
		Stacked: boolArg(m, "stacked"),
	}
	if lv, ok := m["legend"].(bool); ok {
		opt.Legend = &lv
	}
	if opt.Height == 0 && opt.Width == 0 && !opt.Stacked && opt.Legend == nil {
		return nil
	}
	return &opt
}

// appChartLabels coerces a chart's labels array to []string, keeping
// index alignment with the series points. Unlike appStringList it does
// NOT drop non-strings: a numeric label (2020, from a JSON number) is
// stringified rather than silently dropped, which would otherwise leave
// the axis blank / renumbered 0,1,2. A bare comma-string list falls back
// to the shared string parser.
func appChartLabels(raw any) []string {
	arr, ok := raw.([]any)
	if !ok {
		return appStringList(raw)
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		out = append(out, labelString(e))
	}
	return out
}

// labelString renders one chart label value as display text: strings
// pass through, integer-valued numbers render without a trailing ".0"
// (2020, not 2020.0), other numbers use their shortest form, nil is "".
func labelString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return ""
	}
	if f, ok := floatVal(v); ok {
		if f == float64(int64(f)) {
			return strconv.FormatInt(int64(f), 10)
		}
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return fmt.Sprintf("%v", v)
}

// appFloatList coerces a JSON array to []float64, keeping index
// alignment (a non-numeric entry becomes 0 so a series stays aligned
// with its labels).
func appFloatList(raw any) []float64 {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]float64, 0, len(arr))
	for _, e := range arr {
		f, _ := floatVal(e)
		out = append(out, f)
	}
	return out
}

// floatVal coerces the common JSON-decoded numeric shapes (and a
// stringified number) to float64.
func floatVal(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f, err == nil
	}
	return 0, false
}

// appSettingTypes are the control kinds a declared setting may take.
var appSettingTypes = map[string]bool{"string": true, "number": true, "toggle": true, "choice": true, "secret": true}

// appScriptInputs are the env vars the framework hands every script. A
// setting is applied over the params, so one named records would hand the
// scripts its value instead of the records, and one named caller would let
// the owner's Settings page decide who clicked.
var appScriptInputs = map[string]bool{"records": true, "shared": true, "caller": true, "caller_role": true, "caller_username": true,
	"caller_name": true, "caller_email": true, "pipeline_output": true, "pipeline_run": true}

// appSettings coerces the LLM-supplied `settings` array into AppSettings.
// A setting needs a name; the rest has defaults. Names are slugified with
// underscores, not hyphens, because a setting becomes an environment
// variable and a hyphen is not legal in one. A choice with no options, a
// number whose default is not one, and an unknown type are reported and
// corrected rather than dropped: the declaration still exists, the note
// says what changed.
func appSettings(raw any) (out []AppSetting, notes []string) {
	arr, ok := raw.([]any)
	if !ok {
		return nil, nil
	}
	seen := map[string]bool{}
	for i, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			notes = append(notes, fmt.Sprintf("settings entry %d IGNORED: not an object", i+1))
			continue
		}
		given := strings.TrimSpace(mapStr(m, "name"))
		name := strings.ReplaceAll(slugify(given), "-", "_")
		if name == "" {
			notes = append(notes, fmt.Sprintf("settings entry %d IGNORED: needs a name", i+1))
			continue
		}
		if name != given {
			notes = append(notes, fmt.Sprintf("setting %q is registered as %q (a setting is an env var: lowercase, non-alphanumerics → \"_\"), read os.environ.get(%q) in scripts", given, name, name))
		}
		if appScriptInputs[name] {
			notes = append(notes, fmt.Sprintf("setting %q IGNORED: %s is an input every script already gets, and a setting of that name would replace it; choose another name", name, name))
			continue
		}
		if seen[name] {
			notes = append(notes, fmt.Sprintf("setting %q declared twice: the later one IGNORED", name))
			continue
		}
		seen[name] = true
		typ := strings.ToLower(strings.TrimSpace(mapStr(m, "type")))
		if typ == "" {
			typ = "string"
		}
		if !appSettingTypes[typ] {
			notes = append(notes, fmt.Sprintf("setting %q has unknown type %q, treated as string (types: string, number, toggle, choice)", name, typ))
			typ = "string"
		}
		st := AppSetting{
			Name:    name,
			Label:   strings.TrimSpace(mapStr(m, "label")),
			Type:    typ,
			Default: strings.TrimSpace(fmt.Sprint(m["default"])),
			Help:    strings.TrimSpace(mapStr(m, "help")),
			Scope:   strings.ToLower(strings.TrimSpace(mapStr(m, "scope"))),
			Options: appStringList(m["options"]),
			Min:     mapInt(m, "min"),
			Max:     mapInt(m, "max"),
		}
		if m["default"] == nil {
			st.Default = ""
		}
		switch st.Scope {
		case "", "owner", "user":
		default:
			notes = append(notes, fmt.Sprintf("setting %q has unknown scope %q, treated as owner (scopes: owner, user)", name, st.Scope))
			st.Scope = ""
		}
		switch typ {
		case "choice":
			if len(st.Options) == 0 {
				notes = append(notes, fmt.Sprintf("setting %q is a choice with no options: it renders as free text until options are given", name))
				st.Type = "string"
			} else if st.Default != "" && !containsString(st.Options, st.Default) {
				notes = append(notes, fmt.Sprintf("setting %q defaults to %q, which is not one of its options (%s): the first option is the default", name, st.Default, strings.Join(st.Options, ", ")))
				st.Default = st.Options[0]
			}
		case "number":
			if st.Default != "" {
				if _, err := strconv.ParseFloat(st.Default, 64); err != nil {
					notes = append(notes, fmt.Sprintf("setting %q is a number but defaults to %q: default cleared", name, st.Default))
					st.Default = ""
				}
			}
		case "toggle":
			st.Default = strconv.FormatBool(st.Default == "true" || st.Default == "on" || st.Default == "1" || st.Default == "yes")
		}
		out = append(out, st)
	}
	return out, notes
}

// appArrayArg is a list argument (data_sources, actions, settings) as a JSON
// array, from the shapes a model sends one in: an array, the same array as a
// JSON string, or a single object meaning a list of one. ok is false for
// anything else, with a note saying so: the parsers read a non-array as "none",
// which on an update silently wiped every stored data source or action, and
// the save then reported "no data sources" as if that had been asked for.
func appArrayArg(raw any, field string) (arr []any, note string, ok bool) {
	switch v := raw.(type) {
	case []any:
		return v, "", true
	case map[string]any:
		return []any{v}, "", true
	case string:
		var parsed any
		if err := json.Unmarshal([]byte(strings.TrimSpace(v)), &parsed); err == nil {
			switch p := parsed.(type) {
			case []any:
				return p, "", true
			case map[string]any:
				return []any{p}, "", true
			}
		}
	}
	return nil, fmt.Sprintf("%s IGNORED: it must be an array of objects, got %s; what was stored before is kept", field, appArgShape(raw)), false
}

// appArgShape names a value's JSON shape for a note.
func appArgShape(raw any) string {
	switch raw.(type) {
	case string:
		return "a string that is not a JSON array"
	case bool:
		return "a boolean"
	case float64, int:
		return "a number"
	}
	return fmt.Sprintf("%T", raw)
}

// appLibraryNameRE is a module name a script can import.
var appLibraryNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// appLibraryShadowed are module names a library may not take: the helper
// every script imports, and the standard modules app scripts use, which a
// library of the same name would replace for every script of the app.
var appLibraryShadowed = map[string]bool{"gohort": true, "json": true, "os": true, "sys": true, "re": true,
	"math": true, "random": true, "time": true, "datetime": true, "hashlib": true, "secrets": true,
	"string": true, "collections": true, "itertools": true, "functools": true, "urllib": true,
	"base64": true, "struct": true, "zlib": true, "statistics": true, "typing": true, "types": true}

const (
	appMaxLibraries    = 20
	appMaxLibraryBytes = 256 << 10
)

// appLibraries reads the libraries argument, {module name: source}, or a
// list of {name, script}. A ".py" on a name is dropped.
func appLibraries(raw any) (map[string]string, error) {
	out := map[string]string{}
	add := func(name string, src any) error {
		name = strings.TrimSuffix(strings.TrimSpace(name), ".py")
		body, ok := src.(string)
		if !ok {
			return fmt.Errorf("library %q: its source must be a string of Python", name)
		}
		if !appLibraryNameRE.MatchString(name) {
			return fmt.Errorf("library %q: a library is named as a script imports it, letters, digits and _ (engine, game_rules)", name)
		}
		if appLibraryShadowed[name] {
			return fmt.Errorf("library %q would replace the module of that name for every script: name it after what it holds (engine, rules)", name)
		}
		out[name] = body
		return nil
	}
	switch v := raw.(type) {
	case map[string]any:
		for k, src := range v {
			if err := add(k, src); err != nil {
				return nil, err
			}
		}
	case []any:
		for _, e := range v {
			m, _ := e.(map[string]any)
			if err := add(mapStr(m, "name"), m["script"]); err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("libraries is {module name: Python source}")
	}
	total := 0
	for _, src := range out {
		total += len(src)
	}
	if len(out) > appMaxLibraries {
		return nil, fmt.Errorf("%d libraries, over the %d an app may have", len(out), appMaxLibraries)
	}
	if total > appMaxLibraryBytes {
		return nil, fmt.Errorf("the libraries come to %d bytes, over the %d an app may have", total, appMaxLibraryBytes)
	}
	return out, nil
}

// appReads is a script's declared reads (core/recquery), checked: nil when it
// declares none, and a note naming what is wrong when it is malformed, so
// the script is handed every record rather than none.
func appReads(raw any, what string) (*recquery.Query, string) {
	if raw == nil {
		return nil, ""
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, what + ": reads IGNORED, not a JSON object"
	}
	q, err := recquery.Parse(string(b))
	if err != nil {
		return nil, what + ": reads IGNORED (" + err.Error() + "); the script is handed every record until it is fixed"
	}
	return &q, ""
}
