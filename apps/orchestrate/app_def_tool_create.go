package orchestrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appcheck"
	"github.com/cmcoffee/gohort/tools/appscript"
)

func (t *chatTurn) appDefCreateOrUpdate(args map[string]any, isUpdate bool) (string, error) {
	aw := &appWrite{t: t, args: args, isUpdate: isUpdate}
	if !aw.load() {
		return aw.ret, aw.retErr
	}
	if !aw.readMeta() {
		return aw.ret, aw.retErr
	}
	if !aw.readParts() {
		return aw.ret, aw.retErr
	}
	if !aw.save() {
		return aw.ret, aw.retErr
	}
	aw.report()
	aw.check()
	// What this save changed, and a changed action held to a run before the
	// app counts as done (app_change.go).
	if aw.retErr == nil && aw.saved.Slug != "" {
		var prior *AppSpec
		if aw.isUpdate {
			prior = &aw.prior
		}
		ch := appChangeOf(prior, aw.saved)
		aw.ret += ch.summary(aw.saved.Slug)
		t.noteActionsUnrun(aw.saved.Slug, ch.actions)
	}
	return aw.ret, aw.retErr
}

// appWrite is one create or update of a custom app: the stored spec it
// starts from, what the call changes, the save, and the checks on what was
// saved. Each field is a local of appDefCreateOrUpdate, which is now the order
// of the phases. A phase that ends the write early returns false, and what it
// handed back is parked by exit.
type appWrite struct {
	t        *chatTurn
	args     map[string]any
	isUpdate bool
	name     string
	spec     AppSpec
	// The html this app serves RIGHT NOW, captured before anything overwrites
	// it — an update is only recognizable as a wipe by comparison with what it
	// replaces (see appRewriteRisk).
	priorHTML string
	// prior is the whole app as it stood before an update, for saying what
	// the save changed (app_change.go).
	prior AppSpec
	// maintained marks an update by someone who maintains the app for its
	// owner: the save keeps only what a maintainer may change
	// (applyAppMaintainerEdit), and the history names them.
	maintained bool
	// checksReport is how the app's checks did on this save (app_checks.go).
	checksReport string
	// promoted is what the bound pipeline puts on a run's sidebar row. Captured
	// here because this is the only place the DEFINITION is in hand; a meta
	// field naming something it does not promote renders an empty pill, which
	// reads as a broken panel rather than as a name that does not resolve.
	promoted   []string
	parseNotes []string
	// copyNote says what the save copied into the app (app_copy.go).
	copyNote string
	verb     string
	saved    AppSpec
	msg      string
	plan     string

	// ret and retErr are what the write hands back, parked by exit.
	ret    string
	retErr error
}

// exit records what an early return hands back and tells the driver to take
// it.
func (aw *appWrite) exit(out string, err error) bool {
	aw.ret, aw.retErr = out, err
	return false
}

// brokenExit ends a save that went through and left the app broken (its
// page dead, a data source failing): the report goes back as a result, as
// any save's does, for the author to fix, and the turn keeps what is wrong
// (chatTurn.savedBroken), so a save nobody reads the report of (a person's
// Install from Anvil) can still say it.
func (aw *appWrite) brokenExit(problem, out string, err error) bool {
	if aw.t != nil {
		// The first finding: a script's FAIL line, else the first listed
		// problem. Not just the first "- " line: in a script report that is
		// a suggestion (a data source the page never calls), not the failure.
		detail := ""
		for _, marker := range []string{"\nFAIL ", "\n- "} {
			if i := strings.Index(out, marker); i >= 0 {
				detail = out[i+len(marker):]
				if j := strings.IndexByte(detail, '\n'); j >= 0 {
					detail = detail[:j]
				}
				break
			}
		}
		aw.t.savedBroken = problem
		if d := strings.TrimSpace(detail); d != "" {
			aw.t.savedBroken += ": " + d
		}
	}
	return aw.exit(out, err)
}

func (aw *appWrite) load() bool {
	t := aw.t
	args := aw.args
	isUpdate := aw.isUpdate
	name := strings.TrimSpace(stringArg(args, "name"))
	slug := slugify(stringArg(args, "slug"))

	if isUpdate {
		key := slugify(firstNonEmptyStr(stringArg(args, "id"), stringArg(args, "slug"), name))
		existing, maintained, ok := t.appForTurn(key)
		if !ok {
			return aw.exit("", appNotFound(args, "to update"))
		}
		aw.maintained = maintained
		aw.spec = existing
		aw.prior = existing
		aw.priorHTML = appSpecHTMLText(existing)
		if name != "" {
			aw.spec.Name = name
		}
	} else {
		if name == "" {
			// Point at the OTHER action too. This fires when an author is
			// re-sending a large payload to fix one thing, and three times in a
			// row the reflex was to re-send the same create rather than to
			// switch verbs — an app that already exists is revised, not
			// recreated, and the message never said so.
			return aw.exit("", errors.New("name is required to create an app, pass name:\"My App\" (the slug is derived from it; pass slug explicitly to override). If the app already exists, use action=\"update\" with id=\"<slug>\" instead: app_def(action=\"list\") shows what you have"))
		}
		if slug == "" {
			slug = slugify(name)
		}
		if slug == "" {
			return aw.exit("", errors.New("could not derive a slug from the name: pass an explicit slug"))
		}
		if _, exists := LoadAppSpec(t.user, slug); exists || t.hasAppDraft(t.user, slug) {
			return aw.exit("", fmt.Errorf("an app with slug %q already exists: use action=update, or pick a different name/slug", slug))
		}
		// Its own database file unless private_db=false asks for the shared
		// store (docs/design/data-db-folder.md).
		aw.spec = AppSpec{Slug: slug, Name: name, Owner: t.user}.OwnFileByDefault()
	}
	return true
}

func (aw *appWrite) readMeta() bool {
	t := aw.t
	args := aw.args
	if d := strings.TrimSpace(stringArg(args, "description")); d != "" {
		aw.spec.Desc = d
	}
	// notes: the standing account for the next author. Present-only, so an
	// update without it keeps what is there; present and empty clears. The cap
	// is refused up front with the overshoot, the way update_notes does, rather
	// than truncated — a summary cut mid-sentence is worse than none.
	if _, ok := args["notes"]; ok {
		aw.spec.Notes = strings.TrimSpace(stringArg(args, "notes"))
		if over := aw.spec.NotesOver(); over > 0 {
			return aw.exit("", fmt.Errorf("notes is %d characters over the %d-character cap: it is a standing SUMMARY (purpose, decisions and why, open items), not a log; %s", over, aw.spec.NotesCap(), notesTrimHint(aw.spec.Notes)))
		}
	}
	if rk := strings.TrimSpace(stringArg(args, "record_key")); rk != "" {
		aw.spec.RecordKey = rk
	}
	if aw.spec.RecordKey == "" {
		aw.spec.RecordKey = "id"
	}
	if a := strings.TrimSpace(stringArg(args, "agent_id")); a != "" {
		if ag, ok := findAgentByNameOrID(t.udb, t.user, a); ok {
			aw.spec.AgentID = ag.ID
		} else {
			aw.spec.AgentID = a // store as given; resolution is the chat surface's problem (step 2)
		}
	}
	// pipeline_id: the multi-stage RUN this app's pipeline section drives.
	// Resolved to a stored id where possible so a later rename of the pipeline
	// doesn't unbind the app; an unresolvable value is kept verbatim, since the
	// binding is looked up again by name at serve time.
	// Accepted at the app level OR on the pipeline SECTION itself. The section
	// is the more natural place to write it — that is where the binding is
	// used — and an author who guesses that way is not wrong about anything
	// except which object holds the field. Silently ignoring it produced an app
	// with a pipeline section and no pipeline, which fails at serve time with
	// nothing on the authoring side to explain it.
	pipeRef := strings.TrimSpace(stringArg(args, "pipeline_id"))
	if pipeRef == "" {
		pipeRef = sectionPipelineRef(args["sections"])
	}
	if pipeRef != "" {
		if def, ok := t.app.LookupAppPipeline(t.user, pipeRef); ok {
			aw.spec.PipelineID = def.ID
			aw.promoted = def.SessionMeta
		} else {
			aw.spec.PipelineID = pipeRef
		}
	}
	// expose_pipeline: the pipeline as a tool beyond the page. Only when the
	// key is present, so an update without it keeps the choice.
	if _, ok := args["expose_pipeline"]; ok {
		aw.spec.ExposePipeline = boolArg(args, "expose_pipeline")
	}
	// memory / starting_facts: piece E. Only when the key is present.
	if _, ok := args["memory"]; ok {
		aw.spec.Memory = map[bool]string{true: "on", false: "off"}[boolArg(args, "memory")]
	}
	if _, ok := args["starting_facts"]; ok {
		var facts []string
		for _, f := range stringSliceFromArgs(args, "starting_facts") {
			if f = strings.TrimSpace(f); f != "" {
				facts = append(facts, f)
			}
		}
		aw.spec.StartingFacts = facts
	}
	// full_width: opt the app's page into edge-to-edge layout. Only honored when
	// the key is present so an update without it keeps the existing choice.
	if _, ok := args["full_width"]; ok {
		aw.spec.FullWidth = boolArg(args, "full_width")
	}
	// narrow: keep an all-html page in the centered column (it is full width
	// otherwise). Same rule: only when the key is present.
	if _, ok := args["narrow"]; ok {
		aw.spec.Narrow = boolArg(args, "narrow")
	}
	// private_db: its own database file (the default for a new app) or the
	// shared store. Only honored when the key is present so an update without
	// it keeps the existing choice. No migration: records already saved stay
	// in the store they are in.
	if _, ok := args["private_db"]; ok {
		aw.spec.PrivateDB = boolArg(args, "private_db")
	}
	// shared_collections: names of the collections every user of the app reads
	// in common. Slugged like script names, de-duplicated, order kept. Passed
	// wholesale on update (omit to keep; [] to clear).
	// ask_daily_usd / ask_user_daily_usd: the page's daily budget for asking
	// the app's agent, whole app and per user. Kept when absent.
	if _, ok := args["ask_daily_usd"]; ok {
		aw.spec.AskDailyUSD = floatArg(args, "ask_daily_usd")
	}
	if _, ok := args["ask_user_daily_usd"]; ok {
		aw.spec.AskUserDailyUSD = floatArg(args, "ask_user_daily_usd")
	}
	if _, ok := args["shared_collections"]; ok {
		var names []string
		seen := map[string]bool{}
		for _, n := range stringSliceFromArgs(args, "shared_collections") {
			if n = slugify(n); n != "" && !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
		}
		aw.spec.SharedCollections = names
	}
	// global: the app's global tables, [{table, write?}], each a shared
	// collection by its name, with write "page" where the page writes it too.
	// Passed wholesale like shared_collections; added to what that names.
	if raw, ok := args["global"]; ok {
		tables, page, err := globalTablesArg(raw)
		if err != nil {
			return aw.exit("", fmt.Errorf("NOT SAVED: %s", err))
		}
		seen := map[string]bool{}
		for _, n := range aw.spec.SharedCollections {
			seen[n] = true
		}
		for _, n := range tables {
			if !seen[n] {
				seen[n] = true
				aw.spec.SharedCollections = append(aw.spec.SharedCollections, n)
			}
		}
		aw.spec.GlobalPageWrite = page
	}
	return true
}

// globalTablesArg reads app_def's global argument: the tables, and those the
// page writes. A name that is not a table name is refused, by name.
func globalTablesArg(raw any) (tables, page []string, err error) {
	arr, _ := raw.([]any)
	for _, item := range arr {
		var name, write string
		switch v := item.(type) {
		case string:
			name = v
		case map[string]any:
			name, _ = v["table"].(string)
			write, _ = v["write"].(string)
		}
		name = strings.TrimSpace(name)
		if !appscript.ValidTableName(name) {
			return nil, nil, fmt.Errorf("global table %q: a table name is lower case, a letter first, then letters, digits and underscores", name)
		}
		tables = append(tables, name)
		switch strings.ToLower(strings.TrimSpace(write)) {
		case "page":
			page = append(page, name)
		case "", "actions", "action":
		default:
			return nil, nil, fmt.Errorf("global table %q: write is \"page\" (the page writes it too) or left out (the app's actions write it)", name)
		}
	}
	return tables, page, nil
}

// mergeListed is the list an update stores when it passes listed for one of
// an app's lists (data sources, actions, checks): each item listed replaces
// the one of its name, or is added after the rest; each one stored and not
// listed stays, and the reply says which. confirm_rewrite:true, and a
// create, store listed as it is, which is how an item is deleted (and how a
// folder publish, which sends every file, deletes the one removed).
//
// Before, an update replaced the whole list, so a list leaving one out was
// refused by name to keep it from deleting scripts silently, and every
// change to one action or check re-sent all of them, scripts in full. On a
// local worker that was minutes of output per save, and a save refused for
// one check sent the whole list again, two and three times over.
func mergeListed[T any](stored, listed []T, name func(T) string, replace bool) (merged []T, kept []string) {
	if replace {
		return listed, nil
	}
	at := map[string]int{}
	merged = append([]T(nil), stored...)
	for i, item := range merged {
		at[name(item)] = i
	}
	seen := map[string]bool{}
	for _, item := range listed {
		n := name(item)
		seen[n] = true
		if i, ok := at[n]; ok && n != "" {
			merged[i] = item
			continue
		}
		at[n] = len(merged)
		merged = append(merged, item)
	}
	for _, item := range stored {
		if n := name(item); !seen[n] {
			kept = append(kept, n)
		}
	}
	return merged, kept
}

// mergeInto applies mergeListed to one of aw's lists, and notes in the reply
// what an update kept that its list left out.
func mergeInto[T any](aw *appWrite, noun string, stored, listed []T, name func(T) string) []T {
	replace := !aw.isUpdate || boolArg(aw.args, "confirm_rewrite")
	merged, kept := mergeListed(stored, listed, name, replace)
	if len(kept) > 0 {
		aw.parseNotes = append(aw.parseNotes, fmt.Sprintf("kept the %d %s(s) this update did not list, unchanged: %s. An update changes what it lists; to delete one, pass the full list with confirm_rewrite:true.",
			len(kept), noun, appNameList(kept, 12)))
	}
	return merged
}

func (aw *appWrite) readParts() bool {
	// Script-backed data sources (the "logic" seam): a table/display section can
	// be backed by a python script instead of the record store. On update a
	// list is merged by name (mergeListed): what it names is added or
	// replaced, what it leaves out stays.
	t := aw.t
	args := aw.args
	isUpdate := aw.isUpdate
	if raw, ok := args["data_sources"]; ok && raw != nil {
		if arr, note, ok := appArrayArg(raw, "data_sources"); ok {
			listed, notes := appDataSources(arr)
			aw.parseNotes = append(aw.parseNotes, notes...)
			aw.spec.DataSources = mergeInto(aw, "data source", aw.spec.DataSources, listed, func(d AppDataSource) string { return slugify(d.Name) })
		} else {
			aw.parseNotes = append(aw.parseNotes, note)
		}
	}
	// Script-backed actions (the write-side logic seam): buttons that run a
	// script which returns records the framework persists.
	if raw, ok := args["actions"]; ok && raw != nil {
		if arr, note, ok := appArrayArg(raw, "actions"); ok {
			listed, notes := appActionDefs(arr)
			aw.parseNotes = append(aw.parseNotes, notes...)
			aw.spec.Actions = mergeInto(aw, "action", aw.spec.Actions, listed, func(a AppAction) string { return slugify(a.Name) })
		} else {
			aw.parseNotes = append(aw.parseNotes, note)
		}
	}
	// Shared Python modules: passed wholesale replaces the set (omit to keep).
	if raw, ok := args["libraries"]; ok && raw != nil {
		libs, err := appLibraries(raw)
		if err != nil {
			return aw.exit("", err)
		}
		aw.spec.Libraries = libs
		if len(libs) == 0 {
			aw.spec.Libraries = nil
		}
	}
	aw.parseNotes = append(aw.parseNotes, appToolCapNotes(t.user, aw.spec)...)
	// Declared tunables: the framework renders their Settings page and hands
	// them to every script as env vars. Passed wholesale replaces the list.
	if raw, ok := args["settings"]; ok && raw != nil {
		if arr, note, ok := appArrayArg(raw, "settings"); ok {
			var notes []string
			aw.spec.Settings, notes = appSettings(arr)
			aw.parseNotes = append(aw.parseNotes, notes...)
		} else {
			aw.parseNotes = append(aw.parseNotes, note)
		}
	}
	aw.parseNotes = append(aw.parseNotes, appScheduleSettingNotes(aw.spec)...)
	// checks: what the app is supposed to do, as tests that live with it
	// (app_checks.go). Merged by name like the scripts (mergeListed).
	if raw, ok := args["checks"]; ok && raw != nil {
		checks, err := appChecksArg(raw)
		if err != nil {
			return aw.exit("", fmt.Errorf("NOT SAVED: %v", err))
		}
		aw.spec.Checks = mergeInto(aw, "check", aw.spec.Checks, checks, func(c appcheck.Check) string { return strings.ToLower(strings.TrimSpace(c.Name)) })
	}

	// An app used only through its tools (an action, a data source or its
	// pipeline marked expose) needs no page: given none, it gets one section
	// saying so and naming them, so everything that reads a page (the build,
	// verify, the folder) reads an ordinary app.
	if appSectionsMissing(args, isUpdate) && appExposesTools(aw.spec) {
		args["sections"] = []any{toolsOnlySection(aw.spec)}
	}
	// Build the Page from the declarative sections. On update with no sections
	// passed, keep the existing page.
	if raw, ok := args["sections"]; ok && raw != nil {
		// Every section gets a stable id (app_sections.go) before anything
		// reads the array, so the stored authoring form always carries them.
		raw = ensureSectionIDs(raw)
		args["sections"] = raw
		// Refuse an update that reads as a half-finished rewrite BEFORE it can
		// be stored. Everything downstream — the parser, the browser load —
		// passes a document that deleted its own game loop, so this is the
		// only place the loss is still visible.
		if isUpdate && !boolArg(args, "confirm_rewrite") {
			if risk := appRewriteRisk(aw.priorHTML, appProposedHTMLText(raw)); risk != "" {
				return aw.exit("", errors.New(risk))
			}
			// The same loss from the other direction: the sections array is
			// replaced wholesale, so a functional section left out of the new
			// one is deleted — silently, because what remains still renders.
			if risk := appDroppedFunctionSection(appSpecSections(aw.spec), appProposedSections(raw)); risk != "" {
				return aw.exit("", errors.New(risk))
			}
		}
		// The record schema the new sections imply, checked against the rows
		// before anything is stored: a field the update drops that records
		// still carry is refused by name (app_record_schema.go).
		nextFields := appRecordFields(raw, aw.spec.RecordKey)
		if isUpdate && !boolArg(args, "confirm_rewrite") {
			prevFields := aw.spec.RecordFields
			if len(prevFields) == 0 {
				prevFields = appRecordFields(appSpecSectionsRaw(aw.spec), aw.spec.RecordKey)
			}
			if stranded := appStrandedFields(prevFields, nextFields, appStoredRecords(aw.spec.Owner, aw.spec)); len(stranded) > 0 {
				return aw.exit("", errors.New(appStrandedFieldsMessage(stranded, aw.spec.Slug)))
			}
		}
		blob, userBlob, err := compileAppPages(aw.spec, raw)
		if err != nil {
			return aw.exit("", err)
		}
		aw.spec.Page, aw.spec.UserPage = blob, userBlob
		aw.spec.RecordFields = nextFields
		// Keep the AUTHORING sections next to the page they compiled into, so
		// action=get can hand back something action=update actually accepts.
		// The rendered page is not valid input; without this, revising an app
		// meant re-authoring it blind from the rendered shape (which fails the
		// section parser outright) — the "the Builder can't update its own app"
		// bug this field exists to close.
		if src, err := json.Marshal(raw); err == nil {
			aw.spec.Sections = src
		}
		// Record the workbench body field on the spec so the co-author tool +
		// viewer agree on which field is the document body.
		if arr, ok := raw.([]any); ok {
			for _, item := range arr {
				mm, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if mm = normalizeSection(mm); strings.EqualFold(strings.TrimSpace(mapStr(mm, "kind")), "workbench") {
					aw.spec.BodyField = firstNonEmptyStr(mapStr(mm, "body_field"), "content")
				}
			}
		}
		aw.parseNotes = append(aw.parseNotes, unknownSectionKeyNotes(raw)...)
		aw.parseNotes = append(aw.parseNotes, appShapeNotes(raw, strings.TrimSpace(aw.spec.PipelineID) != "")...)
		aw.parseNotes = append(aw.parseNotes, appSessionMetaNotes(raw, aw.promoted)...)
	} else if !isUpdate {
		return aw.exit("", errors.New("sections is required to create an app"))
	}
	return true
}

func (aw *appWrite) save() bool {
	t := aw.t
	args := aw.args
	isUpdate := aw.isUpdate
	aw.verb = "Created"
	reason := "create"
	if isUpdate {
		aw.verb, reason = "Updated", "update"
		if boolArg(args, "confirm_rewrite") {
			reason = "update (confirmed rewrite)"
		}
		// A section-level action composes a full update and names itself here,
		// so history says "update_section form-entry" rather than "update".
		if r := strings.TrimSpace(stringArg(args, "_reason")); r != "" {
			reason = r
		}
	}
	// The note describes THIS revision; one given with an earlier edit must
	// not be carried onto a revision it says nothing about.
	aw.spec.ChangeNote = strings.TrimSpace(stringArg(args, "note"))
	// An app session's first build is the page. Flagging a typed-only app
	// on save and failing its verify did not move it: a build accepted the
	// failed verify, told the user so, and kept form + table + display.
	// Refused at create, the shortcut costs a deliberate "plain list: <why>".
	if !isUpdate {
		if p := t.appModeTypedOnlyProblem(aw.spec); p != "" {
			return aw.exit("", errors.New("NOT CREATED: "+p))
		}
	}
	if msg := t.appDelegationRefusal(aw.spec); msg != "" {
		return aw.exit("", errors.New(msg))
	}
	// Every check still names a script the app has, whatever this call
	// changed: dropping a script a check runs is refused naming the check.
	if err := validateAppChecks(aw.spec); err != nil {
		return aw.exit("", err)
	}
	if aw.maintained {
		kept, err := applyAppMaintainerEdit(aw.prior, aw.spec)
		if err != nil {
			return aw.exit("", err)
		}
		aw.spec = kept
		reason += " by " + t.user
	}
	// The checks run on the version about to be saved, before it is: one
	// that passed on the previous version and fails on this one refuses the
	// save, and nothing changes.
	var prior *AppSpec
	if isUpdate {
		prior = &aw.prior
	}
	report, err := t.appChecksGate(prior, aw.spec)
	if err != nil {
		return aw.exit("", err)
	}
	// What the save binds anew becomes the app's own (app_copy.go).
	if err := aw.copyBindings(); err != nil {
		return aw.exit("", err)
	}
	hadDraft := t.hasAppDraft(aw.spec.Owner, aw.spec.Slug)
	aw.saved = t.saveAppEdit(aw.spec, reason)
	// Page checks drive the page as served, so they run on the saved
	// version; one this save broke puts the previous version back.
	pageReport, err := t.appPageChecksAfterSave(prior, aw.saved)
	if err != nil {
		if t.editsDrafts() {
			if prior != nil {
				t.undoAppEdit(*prior, hadDraft)
			} else {
				t.undoAppEdit(aw.saved, false)
			}
		}
		return aw.exit("", err)
	}
	aw.checksReport = joinChecksReports(report, pageReport)
	return true
}

func (aw *appWrite) report() {
	t := aw.t
	isUpdate := aw.isUpdate
	// Only an app with a table has records it lists; a game reading "the
	// table lists them" was told about a part it does not have.
	stores := ""
	if appHasSectionKind(aw.saved, "table") {
		stores = " Records save to the app's own store; the table lists them."
	}
	aw.msg = fmt.Sprintf("%s app %q at /apps/%s/ (revision %s): open it in the dashboard under My Apps.%s Revise with app_def(action=\"update\", id=%q, ...). Status: %s.",
		aw.verb, aw.saved.Name, aw.saved.Slug, aw.saved.Updated, stores, aw.saved.Slug, aw.saved.VerifyStatus())

	// On create, the checklist for a complete app: shown once, in the result
	// of the call that made it, where the next step is decided.
	aw.plan = ""
	if !isUpdate {
		aw.plan = appCompletePlan()
	}
	aw.msg += "\n\n" + t.appInventoryLine(aw.saved)
	if n := len(aw.saved.Settings); n > 0 {
		names := make([]string, 0, n)
		for _, st := range aw.saved.Settings {
			names = append(names, st.Name)
		}
		aw.msg += fmt.Sprintf("\n\nSettings (%d): %s, a Settings button on the app's My Apps row opens the page; each reaches every script as an env var of that name.", n, strings.Join(names, ", "))
	}

	// Report any name-normalization or dropped entries up front — a
	// slugified data-source name silently breaks a source_script/fetch
	// reference the author spelled the original way, and a dropped entry
	// reads as saved when it wasn't. Every early return below carries the
	// same block, because a failed save is exactly when the author is reading
	// closely: a page fetching data/balance_step from a source registered as
	// balance-step was broken by the rename, and the note saying so used to
	// appear only on the success path, which that page never reached.
	if aw.checksReport != "" {
		aw.msg += "\n\n" + aw.checksReport
	}
	aw.msg = appWithParseNotes(aw.msg, aw.parseNotes)
	aw.msg += aw.copyNote
}

func (aw *appWrite) check() bool {
	t := aw.t
	args := aw.args
	isUpdate := aw.isUpdate
	// Parse the inline JavaScript an html section carries. A script that
	// doesn't parse takes the WHOLE page down (a game is one section, so the
	// app is simply dead), and until this ran the write reported success and
	// the author found out one round-trip later from a browser check —
	// usually against the previous revision, which is how a single stray
	// token turns into six updates that never converge. Answer here, attached
	// to the write that caused it, naming the block and line.
	pageChecked := false // a browser loaded THIS revision, below
	if raw, ok := args["sections"]; ok && raw != nil {
		var scriptProblems []string
		for i, html := range appHTMLSectionScripts(raw) {
			probs, checked := htmlScriptSyntaxProblems(t.sandboxCallerCtx(), html)
			if !checked {
				continue // no verdict reachable — say nothing rather than accuse
			}
			for _, p := range probs {
				scriptProblems = append(scriptProblems, fmt.Sprintf("html section %d, %s", i+1, p))
			}
		}
		if len(scriptProblems) > 0 {
			return aw.brokenExit("its page's JavaScript does not parse", appWithParseNotes(fmt.Sprintf("%s app %q, BUT its inline JavaScript DOES NOT PARSE, the page will be blank/dead until this is fixed:\n- %s\n\nFix the markup with app_def(action=\"update\", id=%q, ...) (it re-checks on save). Send the WHOLE corrected document, and do NOT tell the user the app is ready.",
				aw.verb, aw.saved.Name, strings.Join(scriptProblems, "\n- "), aw.saved.Slug), aw.parseNotes), nil)
		}
		// Parsing says the document is well-formed, not that it is whole. A
		// page that calls a function nothing defines parses, loads, and (for a
		// canvas app, where nothing runs until the user clicks) reports clean
		// in the browser too — so this is the only check standing between the
		// author and a "success" on top of a dead app. The update path already
		// REFUSED this shape; reaching here means either a create, or a
		// rewrite the author explicitly confirmed. Say it plainly either way.
		if dangling := jsDanglingCalls(appProposedHTMLText(raw)); len(dangling) > 0 {
			return aw.brokenExit("its page calls code it never defines", appWithParseNotes(fmt.Sprintf("%s app %q, BUT the page CALLS CODE IT NEVER DEFINES: it parses and loads, and then dies the moment anyone uses it. Nothing defines: %s\n\nEither add those functions or remove the calls to them. Fix it with app_def(action=\"replace_function\", ...) if you are adding one back, or action=\"update\" for the whole document. Do NOT tell the user the app is ready.",
				aw.verb, aw.saved.Name, appNameList(dangling, 12)), aw.parseNotes), nil)
		}

		// Parsing is only the cheap half. An html section IS the page, so load
		// the revision that was just written and report what the browser says
		// about it. Doing this ON SAVE is the point: action=verify runs against
		// whatever is stored when IT runs, so an author who batches an update
		// and a verify in one turn verifies the copy it just replaced, reads a
		// report about code it already rewrote, and "fixes" a line that no
		// longer exists. Checking the write's own output cannot go stale.
		if len(appHTMLSectionScripts(raw)) > 0 {
			errs, checked := t.appPageErrors(aw.saved)
			pageChecked = checked
			if len(errs) > 0 {
				t.noteAppStanding(aw.saved.Slug, false, "its page fails in a real browser: "+errs[0])
				return aw.brokenExit("its page fails in a real browser", appWithParseNotes(fmt.Sprintf("%s app %q, BUT the page FAILS IN A REAL BROWSER, this is the revision you just saved, not an older one:\n- %s\n\nFix it with app_def(action=\"update\", id=%q, ...) (it re-checks on save). Send the WHOLE corrected document, and do NOT tell the user the app is ready.%s",
					aw.verb, aw.saved.Name, strings.Join(errs, "\n- "), aw.saved.Slug, aw.plan), aw.parseNotes), nil)
			}
		}
	}

	// Auto-verify the data sources: they fire when the page first opens (a table or
	// display fetches them), so a script that crashes is exactly the "errors on
	// load" footgun. Run them here — read-only by design, safe to execute — and on
	// failure return an error-shaped result so the author fixes the script before
	// telling the user it's ready, rather than the user hitting the 500. Actions
	// (the write side; a fetch cap can reach an external API) are NOT auto-run —
	// they wait for an explicit app_def action=test.
	if len(aw.saved.DataSources) > 0 {
		report, _, _, fail := t.checkScripts(aw.saved, false, nil, nil)
		if fail > 0 {
			t.noteAppStanding(aw.saved.Slug, false, "a data source fails its check (see the last app_def result)")
			// The count carries the page contract's findings too (a data
			// source the page never calls): worth the author's fix, and not
			// an app that does not work. Only a script that failed to run
			// marks the save broken.
			exit := aw.exit
			if _, contract := appContractReport(aw.saved); fail > contract {
				exit = func(out string, err error) bool { return aw.brokenExit("a data source fails to run", out, err) }
			}
			return exit(appWithParseNotes(fmt.Sprintf("%s app %q, BUT a data source FAILED to run, the app will error on load until this is fixed:\n\n%s\nFix the script with app_def(action=\"update\", id=%q, ...) (it re-checks on save). Do NOT tell the user the app is ready yet.%s",
				aw.verb, aw.saved.Name, strings.TrimSpace(report), aw.saved.Slug, aw.plan), aw.parseNotes), nil)
		}
		aw.msg += "\n\nData source check, all passed:\n" + strings.TrimSpace(report)
		aw.msg += "\nTip: run app_def(action=\"test\", id=\"" + aw.saved.Slug + "\", sample=[{...example form entry...}]) to confirm the full form→data-source→output chain produces real output."
	}
	contractBroken := false
	if len(aw.saved.DataSources) == 0 {
		// No scripts to run, so the check above did not list these.
		if lines, n := appContractReport(aw.saved); n > 0 {
			contractBroken = true
			aw.msg += "\n\n" + strings.TrimSpace(lines)
		}
		aw.msg += appBuildGaps(aw.saved.Owner, aw.saved, appGapInput{})
	}
	// What to say about verification depends on what this save already did. An
	// html-section app was just loaded in a real browser above, so telling the
	// author to go verify it invites the exact loop this check exists to end:
	// a verify batched alongside the NEXT update reports on the revision being
	// replaced, and its findings read as fresh.
	if p := t.appModeTypedOnlyProblem(aw.saved); p != "" {
		aw.msg += "\n\nNOT DONE: " + p
		t.noteAppStanding(aw.saved.Slug, false, "built only from typed sections in an app session")
	} else if contractBroken {
		t.noteAppStanding(aw.saved.Slug, false, "the page calls an endpoint the app does not have (see the last app_def result)")
	} else if pageChecked {
		t.noteAppStanding(aw.saved.Slug, true, "")
		// Stored, not only said: the next result (a notes edit, a listing)
		// reads the standing from the spec, and without this it said "never
		// verified" about the page this save had just loaded.
		t.recordVerdict(aw.saved, true, "PASS: loaded in a real browser on save, no JS errors")
		// The Status clause up top was written before this save loaded the
		// page, and it still said "never verified: run verify", so one result
		// told the author both that the page had passed and that it had not
		// been checked.
		aw.msg = strings.Replace(aw.msg, "Status: "+aw.saved.VerifyStatus()+".", "Status: loaded in a real browser by this save, no JS errors.", 1)
		aw.msg += "\nThis save already parsed the inline JavaScript AND loaded /apps/" + aw.saved.Slug + "/ in a real browser: it rendered with no JS errors. That check covered THIS revision, so you don't need a separate verify unless you change the app again."
	} else if aw.saved.Verify.Current(aw.saved) {
		// A notes or name edit kept the verdict (SaveAppSpecAs carries it);
		// the Status clause above already says so.
	} else {
		if !isUpdate || appUpdateChangesBehavior(args) {
			t.noteAppStanding(aw.saved.Slug, false, "saved, and not yet verified in a browser: run app_def(action=\"verify\")")
		}
		aw.msg += "\nBefore telling the user the app is ready, run app_def(action=\"verify\", id=\"" + aw.saved.Slug + "\"): it loads the page in a real browser and catches render/JS/fetch failures the script checks can't see. Run it in a LATER turn than the update, never batched alongside one: verify reads whatever is stored when it runs, so an update and a verify in the same turn can report on the copy you just replaced."
	}
	return aw.exit(aw.msg+aw.plan+t.appDraftNote(aw.saved), nil)
}

// appCompletePlan is what a complete first build includes, in the create
// result. It lived in the notes param's description, read once at most, and
// a build with that text in its catalog still stated no plan and shipped the
// literal request; the call that just made the app is where the next step is
// actually decided.
//
// The last line used to ask for the notes write and the reply in one breath,
// and a build did both in one round: its account of the game went out beside
// the notes update and show_link, raw URL and all, and the round the loop
// still owed it came back as a filler line under the card. The reply is
// placed after the calls, in a round of its own.
func appCompletePlan() string {
	return "\n\nCOMPLETE IT BEFORE YOU REPLY. A request names what an app is for, not every part of it, and the user should not have to come back for the obvious. Check THIS app against each and add what is missing now:\n" +
		"1. Real data from where it lives, one of the owner's tools first (capabilities tool:<name>, call_tool), never invented values standing in for it.\n" +
		"2. What a person enters is saved AND shown back, so they can see, correct and remove it.\n" +
		"3. Pictures where they carry meaning (an icon per weather, a chart for numbers over time): made, found or generated, never left for the user to supply.\n" +
		"4. A setting for any value a person would want to change (units, a default, a count).\n" +
		"5. A first visit that says what to do, not a blank page.\n" +
		"Stay inside the app's purpose: this is what a complete version of THAT includes, not extra features. Then write the plan into notes (update notes=), with nothing to the user beside that call: text written next to a tool call reaches the user before the call returns, ahead of any link it shows. Reply after every call has returned, in a round that calls no tools, and open your reply with one or two lines naming what you added beyond the request and anything you left out and why."
}

// floatArg reads a number argument, as JSON sends it or as text; 0 when it is
// neither.
func floatArg(args map[string]any, key string) float64 {
	switch v := args[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case string:
		var f float64
		if _, err := fmt.Sscanf(strings.TrimSpace(v), "%g", &f); err == nil {
			return f
		}
	}
	return 0
}

// appUpdateChangesBehavior reports an update that touches what the app does,
// which a check has to see again. A notes or name edit leaves a verified app
// verified.
func appUpdateChangesBehavior(args map[string]any) bool {
	for _, k := range []string{"sections", "data_sources", "actions", "libraries", "settings", "shared_collections", "record_key", "agent_id", "pipeline_id", "expose_pipeline", "memory", "starting_facts"} {
		if _, ok := args[k]; ok {
			return true
		}
	}
	return false
}
