package orchestrate

import (
	"encoding/json"
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appstores"
	"github.com/cmcoffee/gohort/tools/appscript"
)

func (t *chatTurn) appDefList() (string, error) {
	specs := ListAppSpecs(t.user)
	maintained := maintainedApps(t.user)
	drafts := t.draftsOfUser()
	if len(specs) == 0 && len(maintained) == 0 && len(drafts) == 0 {
		return "No apps yet. Author one with app_def(action=\"create\", name=..., sections=[...]).", nil
	}
	type row struct {
		Slug     string `json:"slug"`
		Name     string `json:"name"`
		Desc     string `json:"desc,omitempty"`
		URL      string `json:"url"`
		Verified string `json:"verified"`
		// MaintainedFor names the owner of an app this person maintains:
		// its sections and wording are theirs to change, nothing else.
		MaintainedFor string `json:"maintained_for,omitempty"`
		// Draft says the app has work of this turn's in progress, not live
		// yet ("not live yet" for an app with no live version at all).
		Draft string `json:"draft,omitempty"`
	}
	live := map[string]bool{}
	for _, s := range specs {
		live[s.Slug] = true
	}
	out := make([]row, 0, len(specs)+len(maintained)+len(drafts))
	for _, s := range specs {
		r := row{Slug: s.Slug, Name: s.Name, Desc: s.Desc, URL: "/apps/" + s.Slug + "/", Verified: appVerifyWord(s)}
		if d, ok := t.appDraftOf(s.Owner, s.Slug); ok {
			r.Draft, r.Verified = "changes in progress, not live yet", appVerifyWord(d.Spec)
		}
		out = append(out, r)
	}
	for _, d := range drafts {
		if !live[d.Spec.Slug] {
			out = append(out, row{Slug: d.Spec.Slug, Name: d.Spec.Name, Desc: d.Spec.Desc, Verified: appVerifyWord(d.Spec), Draft: "not live yet: a new app, live at its first commit"})
		}
	}
	for _, s := range maintained {
		out = append(out, row{Slug: s.Slug, Name: s.Name, Desc: s.Desc, URL: "/apps/" + s.Slug + "/", Verified: appVerifyWord(s), MaintainedFor: s.Owner})
	}
	b, _ := json.Marshal(out)
	return string(b), nil
}

func (t *chatTurn) appDefGet(args map[string]any) (string, error) {
	key := slugify(firstNonEmptyStr(stringArg(args, "id"), stringArg(args, "slug"), stringArg(args, "name")))
	spec, _, ok := t.appForTurn(key)
	if !ok {
		return "", appNotFound(args, "")
	}
	records := appStoredRecords(t.user, spec)
	// One script's body, on request. Bodies are omitted from the full view for
	// size; an author about to patch one needs the exact current text.
	if want := strings.TrimSpace(stringArg(args, "script")); want != "" {
		ref, err := pickAppScriptQualified(spec, want)
		if err != nil {
			return "", err
		}
		lang, body := ref.body(spec)
		one := map[string]any{"kind": ref.kind, "language": lang, "script": body, "summary": appScriptSummary(lang, body)}
		if ref.kind == "data" {
			one["name"] = spec.DataSources[ref.idx].Name
			one["capabilities"] = spec.DataSources[ref.idx].Capabilities
		} else {
			one["name"] = spec.Actions[ref.idx].Name
			one["capabilities"] = spec.Actions[ref.idx].Capabilities
		}
		// How it went when it ran for real, next to the code that ran.
		if runs := scriptRuns(appscript.RecentRuns(t.user, spec.Slug), ref.kind, one["name"].(string)); len(runs) > 0 {
			one["recent_runs"] = runs
		}
		b, _ := json.Marshal(one)
		return string(b), nil
	}
	out := map[string]any{
		"slug":        spec.Slug,
		"name":        spec.Name,
		"desc":        spec.Desc,
		"record_key":  spec.RecordKey,
		"agent_id":    spec.AgentID,
		"revision":    spec.Updated,
		"change_note": spec.ChangeNote,
		"notes":       spec.Notes,
		"schema":      spec.SchemaVersion(),
		// The record shape, derived from the sections, next to what the store
		// actually holds — so a rename is a decision made with the count in view.
		"record_fields":               appFieldList(recordFieldsOf(spec)),
		"records":                     len(records),
		"stored_fields_not_in_schema": appStoredFieldsOutsideSchema(recordFieldsOf(spec), records),
		"sample":                      spec.Sample,
		// Its images, fonts and sounds, served to the page at assets/<name>.
		"assets": appAssetNames(t.user, spec.Slug),
		// The collections every user of the app reads in common.
		"shared_collections": spec.SharedCollections,
		// Which of them the page writes too (global: [{table, write: "page"}]).
		"global_page_write": spec.GlobalPageWrite,
		// What a later author most needs and could not know: whether the
		// revision serving now has ever passed verify.
		"status": spec.VerifyStatus(),
		// Echoed like agent_id so an author reading the app back can see what a
		// pipeline section is bound to — a get that omits a binding invites an
		// update that silently drops it.
		"pipeline_id": spec.PipelineID,
		// What the app is supposed to do, as tests that run on every save
		// (app_checks.go). Shown so an author changing a feature sees what
		// already pins it.
		"checks":     spec.Checks,
		"full_width": spec.FullWidth,
		"narrow":     spec.Narrow,
		"url":        "/apps/" + spec.Slug + "/",
	}
	// Hand back the AUTHORING sections — the shape action=update accepts — not
	// the rendered page. Returning the page invited the obvious next move (feed
	// it back to update), which fails the section parser on every section, so
	// the author either gave up or re-wrote the app blind.
	switch {
	case len(spec.Sections) > 0:
		full := ensureSectionIDsJSON(spec.Sections)
		// One section in full, on request, as script= does for a script.
		if want := strings.TrimSpace(stringArg(args, "section_id")); want != "" {
			one, ok := appSectionByID(full, want)
			if !ok {
				return "", Error("no section " + want + " in " + spec.Slug + ": get lists their ids")
			}
			return string(one), nil
		}
		short, omitted := abbreviateAppSections(full)
		out["sections"] = json.RawMessage(short)
		out["sections_note"] = "Each section carries a stable `id`. To change one, use update_section / add_section / remove_section with that id; update replaces the WHOLE array."
		if len(omitted) > 0 {
			out["sections_note"] = out["sections_note"].(string) + " Shortened in this view: " + strings.Join(omitted, ", ") +
				" (a field over " + fmt.Sprint(appSectionFieldMax) + " characters shows as a placeholder). get with section_id=<id> returns one in full; patch and replace_function edit one without it. " +
				"Never send a shortened section back: an edit carrying a placeholder is refused."
		}
	default:
		// Authored before sections were stored. Reconstruct from the rendered
		// page: exact where the authoring fields ARE the body's fields (an html
		// canvas, an empty state), best-effort otherwise. Say which, because a
		// best-effort section pasted into update would silently drop whatever
		// the reversal couldn't recover.
		secs, exact := authoringSectionsFromPage(spec.Page)
		if len(secs) == 0 {
			out["page"] = json.RawMessage(spec.Page)
			out["sections_note"] = "This app predates section storage and its page could not be reversed. `page` above is the RENDERED page: NOT valid input to action=update. Re-author the sections array from scratch (each section needs a `kind`); the next successful update stores it for real."
			break
		}
		out["sections"] = secs
		if exact {
			out["sections_note"] = "Reconstructed from the stored page (this app predates section storage): lossless for these section kinds. Edit and pass back to action=update."
		} else {
			out["sections_note"] = "Reconstructed BEST-EFFORT from the stored page (this app predates section storage). Section kinds are right, but per-kind fields may be incomplete: check them against action=help before passing back to action=update, since update REPLACES the page with what you send."
		}
	}
	// The file stores an admin has granted this app, and what each allows: the
	// author cannot grant them, only use what is there.
	if appstores.Provider != nil {
		if grants := appstores.Provider.GrantsFor(appstores.App{Owner: spec.Owner, Slug: spec.Slug}); len(grants) > 0 {
			out["file_stores"] = grants
			out["file_stores_note"] = "Granted by an admin on each store's page; you cannot change these. In a script (python): from gohort import store_path, store_action, store_command, store_pull, store_space. store_path(\"<store>\") is the store's folder, mounted read-only, or read-write where write is true (add, change and delete files there with ordinary file code); where per_person is true it is the folder of the person using the app, so each person sees only their own files. Where commands is true, a command with mapped actions runs only through store_action(\"<store>\", \"<command>\", \"<action>\", {\"<value>\": ...}) (app_def action=\"stores\" lists each action's line and values), and store_command(\"<store>\", \"<folder>\", \"<command>\") runs one with none as `<binary> <folder>`; a two-phase one returns its challenge, then store_command(..., input=<response>) finishes it, so put the challenge on the page and send back what the person types. store_pull(\"<store>\", \"<item>\") copies a file or folder from the store it pulls from into that store where pull is true (a folder adds to a copy already there, replace=True clears it first; a file replaces its copy). store_space(\"<store>\") is how full a store is, in bytes: {\"used\", \"cap\", \"left\"} (cap 0: none set; left -1: not known). Long work belongs in an action, which runs as a job with progress."
		}
	}
	// Surface the logic seam so an update can inspect + revise it (scripts omitted
	// for size; names/caps/schedule are what you edit). schedule is the self-update
	// cadence — present here means the action fires unattended.
	if len(spec.DataSources) > 0 {
		ds := make([]map[string]any, len(spec.DataSources))
		for i, d := range spec.DataSources {
			ds[i] = map[string]any{"name": d.Name, "language": d.Language, "capabilities": d.Capabilities, "script": appScriptSummary(d.Language, d.Script)}
			if len(d.Inputs) > 0 {
				ds[i]["inputs"] = d.Inputs
			}
		}
		out["data_sources"] = ds
		out["scripts_note"] = "Script bodies are omitted here; get with script=<name> returns one. Edit a script in place with patch (find/replace) or replace_function, both with script=<name>: never re-send the whole data_sources/actions array to change one line."
	}
	if len(spec.Actions) > 0 {
		acts := make([]map[string]any, len(spec.Actions))
		for i, a := range spec.Actions {
			m := map[string]any{"name": a.Name, "label": a.Label, "capabilities": a.Capabilities, "script": appScriptSummary(a.Language, a.Script)}
			if a.Confirm != "" {
				m["confirm"] = a.Confirm
			}
			if len(a.Inputs) > 0 {
				m["inputs"] = a.Inputs
			}
			if a.Schedule.Scheduled() {
				m["schedule"] = a.Schedule
			}
			acts[i] = m
		}
		out["actions"] = acts
	}
	if runs := appscript.RecentRuns(t.user, spec.Slug); len(runs) > 0 {
		out["recent_runs"] = runsAtAGlance(runs)
		out["runs_note"] = "The newest live runs of this app's scripts, newest first, with what failed around them: kind page is an error its page hit in someone's browser, kind ask an ask its agent could not answer. A run another user started shows its outcome only. near_limit marks a run that worked but took half its time limit or more: fix it before it grows into a failure. get with script=<name> lists that script's kept runs with what each logged."
	}
	if len(spec.Libraries) > 0 {
		libs := map[string]any{}
		for n, src := range spec.Libraries {
			libs[n] = appScriptSummary("python", src)
		}
		out["libraries"] = libs
	}
	b, _ := json.Marshal(out)
	return string(b), nil
}

// runsShown is how many runs the whole-app view lists.
const runsShown = 8

// runsAtAGlance is the newest runs without their log lines: what ran and how
// it ended. A script's own view has the lines.
func runsAtAGlance(runs []appscript.AppRun) []appscript.AppRun {
	if len(runs) > runsShown {
		runs = runs[:runsShown]
	}
	out := make([]appscript.AppRun, len(runs))
	for i, r := range runs {
		r.Log = nil
		out[i] = r
	}
	return out
}

// scriptRuns is one script's kept runs.
func scriptRuns(runs []appscript.AppRun, kind, name string) []appscript.AppRun {
	var out []appscript.AppRun
	for _, r := range runs {
		if r.Kind == kind && r.Name == name {
			out = append(out, r)
		}
	}
	return out
}

// isFullHTMLDocument reports whether a blob is a whole page rather than a
// fragment — it opens with a doctype or an <html> tag, or carries its own
// <body>. Whole documents render in their own frame (see the html section);
// fragments splice into the page.
func isFullHTMLDocument(html string) bool {
	head := strings.ToLower(strings.TrimSpace(html))
	if len(head) > 2048 {
		head = head[:2048]
	}
	return strings.HasPrefix(head, "<!doctype") || strings.HasPrefix(head, "<html") || strings.Contains(head, "<body")
}

// bodyTypeToKind maps a RENDERED section body's component type back to the
// authoring section kind that produces it. Reverse of buildAppSection's switch.
var bodyTypeToKind = map[string]string{
	"card":             "html",
	"frame":            "html",
	"empty_state":      "empty",
	"form_panel":       "form",
	"modal_button":     "form",
	"table":            "table",
	"display_panel":    "display",
	"chart_panel":      "chart",
	"chat_panel":       "chat",
	"agent_loop_panel": "chat",
	"workbench_panel":  "workbench",
	"action_list":      "actions",
}

// exactReverseKinds are the kinds whose authoring fields ARE the rendered
// body's fields, so reversing loses nothing: an html canvas is its html, an
// empty state its icon/title/hint. Everything else reverses best-effort —
// the kind is certain, individual fields may not survive.
var exactReverseKinds = map[string]bool{"html": true, "empty": true}

// authoringSectionsFromPage turns a stored pageConfig back into the authoring
// sections array, for specs written before AppSpec.Sections existed. Returns
// the sections and whether every one of them reversed exactly. Callers must
// surface the exactness — update REPLACES the page with what it is handed, so
// a lossy reversal fed back would quietly drop fields.
func authoringSectionsFromPage(page json.RawMessage) ([]map[string]any, bool) {
	if len(page) == 0 {
		return nil, false
	}
	var pc struct {
		Sections []struct {
			Title    string         `json:"title"`
			Subtitle string         `json:"subtitle"`
			Body     map[string]any `json:"body"`
		} `json:"sections"`
	}
	if err := json.Unmarshal(page, &pc); err != nil || len(pc.Sections) == 0 {
		return nil, false
	}
	// Plumbing the framework wires itself (endpoints, cache invalidation). It is
	// not authoring input and re-emitting it only invites confusion.
	plumbing := map[string]bool{"type": true, "source": true, "post_url": true, "invalidate": true}
	out := make([]map[string]any, 0, len(pc.Sections))
	exact := true
	for _, s := range pc.Sections {
		body := s.Body
		kind, ok := bodyTypeToKind[strings.TrimSpace(mapStr(body, "type"))]
		if !ok {
			return nil, false
		}
		sec := map[string]any{"kind": kind}
		if s.Title != "" {
			sec["title"] = s.Title
		}
		if s.Subtitle != "" {
			sec["subtitle"] = s.Subtitle
		}
		// A modal form renders as a ModalButton wrapping the form; the section's
		// own chrome moved onto the modal, so read the title back from there.
		if mapStr(body, "type") == "modal_button" {
			sec["modal"] = true
			if lbl := mapStr(body, "label"); lbl != "" {
				sec["submit_label"] = lbl
			}
			if ttl := mapStr(body, "title"); ttl != "" {
				sec["title"] = ttl
			}
			inner, _ := body["body"].(map[string]any)
			body = inner
		}
		for k, v := range body {
			if plumbing[k] || k == "" {
				continue
			}
			if _, taken := sec[k]; taken {
				continue
			}
			sec[k] = v
		}
		// A script-backed panel points at "data/<name>"; authoring names the
		// data source directly.
		if src := mapStr(body, "source"); strings.HasPrefix(src, "data/") {
			sec["source_script"] = strings.TrimPrefix(src, "data/")
		}
		if !exactReverseKinds[kind] {
			exact = false
		}
		out = append(out, sec)
	}
	return out, exact
}

// appVerifyWord is the listing's one-word verify standing.
func appVerifyWord(spec AppSpec) string {
	switch v := spec.Verify; {
	case v == nil:
		return "never"
	case !v.Current(spec):
		return "stale"
	case v.Pass:
		return "pass"
	default:
		return "fail"
	}
}

// recordFieldsOf returns the stored schema, deriving it for a spec saved
// before the field existed so a get never shows an empty shape for an app
// that plainly has one.
func recordFieldsOf(spec AppSpec) map[string]string {
	if len(spec.RecordFields) > 0 {
		return spec.RecordFields
	}
	return appRecordFields(appSpecSectionsRaw(spec), spec.RecordKey)
}

// appSpecSectionsRaw is the stored authoring sections as the []any shape the
// parsers take, or nil when the spec predates section storage.
func appSpecSectionsRaw(spec AppSpec) any {
	if len(spec.Sections) == 0 {
		return nil
	}
	var raw any
	if json.Unmarshal(spec.Sections, &raw) != nil {
		return nil
	}
	return raw
}

// appSectionFieldMax is the longest a section's text field may be in get's
// full view. An html canvas carries its whole document, and one app's get
// came back at 72 KB, about 20k tokens that then rode on every later round of
// Builder's turn. A field past it shows as a placeholder naming how to fetch
// it (section_id=<id>); the edits that work on a long body (patch,
// replace_function) do not need it in view.
const appSectionFieldMax = 4000

// appOmittedMarker opens every placeholder, and is what the write actions
// look for to refuse one sent back.
const appOmittedMarker = "[omitted from this view: "

// abbreviateAppSections shortens every text field over appSectionFieldMax in
// the sections array and returns it with the ids of the sections touched.
// The array is returned unchanged when nothing is long or it cannot be read.
func abbreviateAppSections(sections json.RawMessage) (json.RawMessage, []string) {
	var secs []any
	if json.Unmarshal(sections, &secs) != nil {
		return sections, nil
	}
	var omitted []string
	for i, sec := range secs {
		m, ok := sec.(map[string]any)
		if !ok {
			continue
		}
		id := strings.TrimSpace(mapStr(m, "id"))
		if id == "" {
			id = fmt.Sprintf("#%d", i+1)
		}
		if shortenLongStrings(m, id) {
			omitted = append(omitted, id)
		}
	}
	if len(omitted) == 0 {
		return sections, nil
	}
	b, err := json.Marshal(secs)
	if err != nil {
		return sections, nil
	}
	return b, omitted
}

// shortenLongStrings replaces, in place, every string under v longer than
// appSectionFieldMax with a placeholder, and reports whether it replaced any.
func shortenLongStrings(v any, id string) bool {
	changed := false
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if s, ok := val.(string); ok && len([]rune(s)) > appSectionFieldMax {
				x[k] = fmt.Sprintf("%s%d characters of %s; get with section_id=%q returns it in full]", appOmittedMarker, len([]rune(s)), k, id)
				changed = true
				continue
			}
			if shortenLongStrings(val, id) {
				changed = true
			}
		}
	case []any:
		for i, val := range x {
			if s, ok := val.(string); ok && len([]rune(s)) > appSectionFieldMax {
				x[i] = fmt.Sprintf("%s%d characters; get with section_id=%q returns it in full]", appOmittedMarker, len([]rune(s)), id)
				changed = true
				continue
			}
			if shortenLongStrings(val, id) {
				changed = true
			}
		}
	}
	return changed
}

// appSectionByID is one section of the array, in full, by its id.
func appSectionByID(sections json.RawMessage, id string) (json.RawMessage, bool) {
	var secs []json.RawMessage
	if json.Unmarshal(sections, &secs) != nil {
		return nil, false
	}
	for _, raw := range secs {
		var head struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &head) == nil && strings.EqualFold(strings.TrimSpace(head.ID), strings.TrimSpace(id)) {
			return raw, true
		}
	}
	return nil, false
}

// appOmittedRefusal is the refusal for a write action whose arguments still
// carry a placeholder from get's shortened view: sent as it is, the
// placeholder would replace the content it stands for. "" otherwise.
func appOmittedRefusal(action string, args map[string]any) string {
	switch action {
	case "", "get", "list", "help", "revisions", "history", "test", "verify", "run", "pack":
		return ""
	}
	b, err := json.Marshal(args)
	if err != nil || !strings.Contains(string(b), appOmittedMarker) {
		return ""
	}
	return "NOT DONE: this " + action + " still carries a placeholder from get's shortened view (\"" + appOmittedMarker + "...\"), " +
		"which would replace the content it stands for. Fetch that section in full with get section_id=<id> and send its real content, " +
		"or edit it with patch / replace_function, which need only the part you change."
}
