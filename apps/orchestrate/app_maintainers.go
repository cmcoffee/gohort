package orchestrate

// App maintainers: the people who keep somebody else's app working.
//
// An app shared with people gives them the app, not the record. A maintainer
// (AppSpec.Maintainers, named on the app's Share dialog) changes its sections
// and wording through Builder, in the owner's copy, the one there is, and the
// version they replace is kept under their name.
//
// What a maintainer may change is a LIST, applyAppMaintainerEdit, not a list
// of what they may not: every field off it is copied from the owner's record,
// so a field added to apps later is the owner's until somebody decides
// otherwise. Off it are the app's scripts (they run in the owner's sandbox,
// with the owner's credentials), its page code (it runs for everyone who
// opens the app), its reach and its settings. docs/design/app-maintainers.md.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appcheck"
	"github.com/cmcoffee/gohort/core/peershare"
	"github.com/cmcoffee/gohort/core/safefile"
)

// MaintainedAppsTable indexes app maintainers: maintainer -> (owner, slug).
const MaintainedAppsTable = "maintained_apps"

func init() {
	// The index follows the record on every save, so a maintainer named or
	// dropped on the Share dialog, or taken off with a deleted account, is
	// found (or not) at once. Every read re-checks the record.
	RegisterAppSpecSavedHook(func(s AppSpec) {
		if RootDB != nil && s.Owner != "" && s.Slug != "" {
			peershare.SetRecipients(RootDB, MaintainedAppsTable, s.Owner, s.Slug, s.Maintainers)
		}
	})
	RegisterAppSpecDeletedHook(func(owner, slug string) {
		if RootDB != nil {
			peershare.DropAll(RootDB, MaintainedAppsTable, owner, slug)
		}
	})
}

// maintainedApps returns the apps user maintains for other people, read from
// each owner's store and re-checked against the app's own list.
func maintainedApps(user string) []AppSpec {
	if RootDB == nil || strings.TrimSpace(user) == "" {
		return nil
	}
	var out []AppSpec
	for _, ref := range SharedRefsFor(RootDB, MaintainedAppsTable, user) {
		if s, ok := LoadAppSpec(ref.Owner, ref.ID); ok && s.MaintainedBy(user) {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// maintainedApp finds the app at slug that user maintains for its owner.
// False when they maintain none there.
func maintainedApp(user, slug string) (AppSpec, bool) {
	slug = strings.TrimSpace(slug)
	if RootDB == nil || slug == "" {
		return AppSpec{}, false
	}
	for _, ref := range SharedRefsFor(RootDB, MaintainedAppsTable, user) {
		if ref.ID != slug {
			continue
		}
		if s, ok := LoadAppSpec(ref.Owner, ref.ID); ok && s.MaintainedBy(user) {
			return s, true
		}
	}
	return AppSpec{}, false
}

// appForTurn is the app at slug this turn's person works on: their own, or
// one they maintain for its owner (maintained true).
//
// For a turn that edits drafts (app_draft.go) it is the turn's draft of the
// app when it has one, and its draft of an app of its own not live yet: what
// it changes and tests is its draft, never the live app.
func (t *chatTurn) appForTurn(slug string) (spec AppSpec, maintained, ok bool) {
	if s, found := LoadAppSpec(t.user, slug); found {
		if d, ok := t.appDraftOf(t.user, slug); ok {
			return d.Spec, false, true
		}
		return s, false, true
	}
	if s, found := maintainedApp(t.user, slug); found {
		if d, ok := t.appDraftOf(s.Owner, slug); ok {
			return d.Spec, true, true
		}
		return s, true, true
	}
	if s, ok := t.ownDraft(slug); ok {
		return s, false, true
	}
	return AppSpec{}, false, false
}

// appMaintainerActions are the app_def actions a maintainer may take on an
// app they maintain. Everything else is the owner's.
var appMaintainerActions = map[string]bool{
	"get": true, "update": true, "update_section": true, "add_section": true, "remove_section": true,
}

// appMaintainerUpdateKeys are the update keys a maintainer may send: the
// app's sections, its words, its layout, and the call's own bookkeeping.
var appMaintainerUpdateKeys = map[string]bool{
	"action": true, "id": true, "slug": true, "name": true, "description": true, "notes": true,
	"note": true, "sections": true, "full_width": true, "narrow": true, "confirm_rewrite": true, "_reason": true,
	"checks": true,
}

// appMaintainerRefusal is why a maintainer may not take this action on the
// app they maintain, or "".
func appMaintainerRefusal(action string, args map[string]any, spec AppSpec) string {
	owner := spec.Owner
	if !appMaintainerActions[action] {
		return fmt.Sprintf("NOT DONE: you maintain %q for %s. A maintainer changes its sections and wording (update_section, add_section, remove_section, or update with name, description, notes or sections) and reads it (get). %s is %s's: ask them.",
			spec.Slug, owner, appActionNoun(action), owner)
	}
	if action == "update" {
		var off []string
		for k := range args {
			if !appMaintainerUpdateKeys[k] {
				off = append(off, k)
			}
		}
		if len(off) > 0 {
			sort.Strings(off)
			return fmt.Sprintf("NOT SAVED: you maintain %q for %s, and %s %s theirs to change: its scripts, page code, sharing and settings stay with its owner. Send name, description, notes or sections only, or ask %s.",
				spec.Slug, owner, strings.Join(off, ", "), map[bool]string{true: "is", false: "are"}[len(off) == 1], owner)
		}
	}
	return ""
}

// appActionNoun names what an action changes, for the refusal.
func appActionNoun(action string) string {
	switch action {
	case "patch_html", "patch", "replace_function", "patch_function":
		return "Its page code"
	case "delete":
		return "Deleting it"
	case "revert", "undo", "restore":
		return "Restoring an earlier version"
	case "add_asset", "remove_asset":
		return "Its files"
	default:
		return "That"
	}
}

// applyAppMaintainerEdit is prior with what a maintainer may change taken from
// next, and everything else kept as the owner has it. It refuses an edit that
// would change the app's page code or point a section at another pipeline:
// both run as more than the words on the page.
func applyAppMaintainerEdit(prior, next AppSpec) (AppSpec, error) {
	out := prior
	// The app's words, layout and sections, and what the host derives from
	// them.
	out.Name, out.Desc, out.Notes, out.ChangeNote = next.Name, next.Desc, next.Notes, next.ChangeNote
	out.FullWidth, out.Narrow = next.FullWidth, next.Narrow
	out.Sections, out.Page, out.UserPage = next.Sections, next.Page, next.UserPage
	out.RecordFields, out.Sample, out.Verify = next.RecordFields, next.Sample, next.Verify
	out.Updated = next.Updated
	// Checks: a maintainer adds and changes them, and removes none, so a
	// check their change breaks cannot be cleared on the way.
	for _, had := range prior.Checks {
		if !appHasCheck(next.Checks, had.Name) {
			return prior, fmt.Errorf("NOT SAVED: this removes the check %q from %q. Removing a check is %s's: change it if the feature changed on purpose, or ask them", had.Name, prior.Slug, prior.Owner)
		}
	}
	out.Checks = next.Checks
	if !sameStringSet(prior.PageCode(), out.PageCode()) {
		return prior, fmt.Errorf("NOT SAVED: this changes the page code of %q (an html or card section's HTML, or script in the page). That runs for everyone who opens the app, so it is %s's to change: ask them", prior.Slug, prior.Owner)
	}
	// Which sections only managers see is who sees what, the owner's as
	// sharing is: a maintainer changes what a managers' section says, not
	// whether it is one.
	if !sameStringSet(appManagersOnlySections(prior), appManagersOnlySections(out)) {
		return prior, fmt.Errorf("NOT SAVED: this changes which sections of %q only its managers see. Who sees what is %s's to change: ask them", prior.Slug, prior.Owner)
	}
	if p := appSectionPipelines(out); !subsetOf(p, append(appSectionPipelines(prior), prior.PipelineID)) {
		return prior, fmt.Errorf("NOT SAVED: a section of %q now runs a pipeline the app did not run before. Which pipelines the app runs is %s's to change: ask them", prior.Slug, prior.Owner)
	}
	return out, nil
}

// appManagersOnlySections is the id of every section of spec marked
// managers_only.
func appManagersOnlySections(spec AppSpec) []string {
	secs, err := appAuthoringSections(spec)
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range secs {
		if mapBool(m, "managers_only") {
			out = append(out, firstNonEmptyStr(mapStr(m, "id"), mapStr(m, "title")))
		}
	}
	return out
}

// appSectionPipelines is every pipeline_id a section of spec names.
func appSectionPipelines(spec AppSpec) []string {
	secs, err := appAuthoringSections(spec)
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range secs {
		if id := strings.TrimSpace(mapStr(m, "pipeline_id")); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// sameStringSet reports whether a and b hold the same strings, as many times
// each.
func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	a, b = slices.Clone(a), slices.Clone(b)
	sort.Strings(a)
	sort.Strings(b)
	return slices.Equal(a, b)
}

// subsetOf reports whether every string in a is in b.
func subsetOf(a, b []string) bool {
	for _, s := range a {
		if !slices.Contains(b, s) {
			return false
		}
	}
	return true
}

// appHasCheck reports whether checks has one named name.
func appHasCheck(checks []appcheck.Check, name string) bool {
	for _, c := range checks {
		if strings.EqualFold(strings.TrimSpace(c.Name), strings.TrimSpace(name)) {
			return true
		}
	}
	return false
}

// MaintainedApps are the apps user maintains for other people: what Anvil
// offers them to open beside their own.
func MaintainedApps(user string) []AppSpec { return maintainedApps(user) }

// --- a maintainer's change as a folder (Anvil) -------------------------------
//
// A maintainer opening an app in Anvil works on its folder, where every file
// can be changed. An install takes from the folder only what a maintainer may
// change (appMaintainerFolderKeys) and refuses, naming it, anything else in
// it that differs from the app as live: a script change kept silently as the
// owner's would read as installed when it was not.

// appMaintainerFolderKeys are what an install of a maintainer's folder takes
// from it: the update keys a maintainer may send that a folder holds.
var appMaintainerFolderKeys = []string{"name", "description", "notes", "sections", "full_width", "narrow", "checks"}

// appFolderOwnerParts names, for a refusal, what each other key of a folder's
// install is.
var appFolderOwnerParts = map[string]string{
	"slug":               "its address (app.json's slug)",
	"data_sources":       "its data sources (data/, and app.json's data_sources)",
	"actions":            "its actions (actions/, and app.json's actions)",
	"libraries":          "its shared modules (lib/)",
	"settings":           "its settings",
	"shared_collections": "its shared collections",
	"global":             "its shared tables",
	"record_key":         "its record key",
	"agent_id":           "its agent",
	"pipeline_id":        "its pipeline",
	"expose_pipeline":    "its pipeline",
	"memory":             "its memory",
	"starting_facts":     "its memory",
	"ask_daily_usd":      "its spending caps",
	"ask_user_daily_usd": "its spending caps",
}

// folderMaintained is the live app at slug when t's person maintains it for
// its owner and has no app of their own there (theirs wins, as appForTurn's
// does).
func (t *chatTurn) folderMaintained(slug string) (AppSpec, bool) {
	if _, own := LoadAppSpec(t.user, slug); own {
		return AppSpec{}, false
	}
	return maintainedApp(t.user, slug)
}

// maintainerFolderChanges names what the folder at abs, read as in, changes
// of live that is its owner's to change. Both sides are read the same way:
// live is written as a folder and read back, so only a real change differs.
// What the app owns is not in a maintainer's folder at all
// (WriteMaintainedAppFolder), so any file there is a change.
func (t *chatTurn) maintainerFolderChanges(abs, rel string, in map[string]any, live AppSpec) ([]string, error) {
	tmp, err := os.MkdirTemp("", "app-maintained-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err := writeAppFolderOf(live, tmp, map[string][]byte{}); err != nil {
		return nil, err
	}
	had, _, err := t.appFolderRead(tmp, rel)
	if err != nil {
		return nil, err
	}
	mayChange := map[string]bool{}
	for _, k := range appMaintainerFolderKeys {
		mayChange[k] = true
	}
	keys := map[string]bool{}
	for k := range in {
		keys[k] = true
	}
	for k := range had {
		keys[k] = true
	}
	var names []string
	for k := range keys {
		if !mayChange[k] && k != "confirm_rewrite" {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	var off []string
	note := func(part string) {
		if !slices.Contains(off, part) {
			off = append(off, part)
		}
	}
	for _, k := range names {
		a, _ := json.Marshal(in[k])
		b, _ := json.Marshal(had[k])
		if !bytes.Equal(a, b) {
			note(firstNonEmptyStr(appFolderOwnerParts[k], k))
		}
	}
	if !sameFiles(folderAssets(abs), folderAssets(tmp)) {
		note("its assets (assets/)")
	}
	if len(folderOwnedFiles(abs)) > 0 {
		note("what it owns (agents/, pipelines/, machines/, tools/, knowledge/)")
	}
	return off, nil
}

// maintainerFolderArgs is the update a maintainer's folder makes to live: its
// name, description, notes, sections, layout and checks. Refused, naming it,
// when the folder changes anything else of live's.
func (t *chatTurn) maintainerFolderArgs(abs, rel string, in map[string]any, live AppSpec) (map[string]any, error) {
	off, err := t.maintainerFolderChanges(abs, rel, in, live)
	if err != nil {
		return nil, err
	}
	if len(off) > 0 {
		return nil, fmt.Errorf("NOT INSTALLED: you maintain %q for %s, and this changes %s. Those stay %s's: put them back as the app has them (git checkout on those files takes the app's version), or ask %s to make the change",
			live.Slug, live.Owner, strings.Join(off, ", "), live.Owner, live.Owner)
	}
	args := map[string]any{"id": live.Slug, "confirm_rewrite": true}
	for _, k := range appMaintainerFolderKeys {
		if v, ok := in[k]; ok {
			args[k] = v
		}
	}
	if msg := appMaintainerRefusal("update", args, live); msg != "" {
		return nil, errors.New(msg)
	}
	return args, nil
}

// buildMaintainedFolder is BuildAppFolder for a folder of an app t's person
// maintains: live with what they may change taken from the folder, as the
// owner's app, for a preview or the checks.
func (t *chatTurn) buildMaintainedFolder(abs, rel string, in map[string]any, live AppSpec) (AppSpec, error) {
	args, err := t.maintainerFolderArgs(abs, rel, in, live)
	if err != nil {
		return AppSpec{}, err
	}
	aw := &appWrite{t: t, args: args, isUpdate: true}
	if !aw.load() || !aw.readMeta() || !aw.readParts() {
		if aw.retErr != nil {
			return AppSpec{}, aw.retErr
		}
		return AppSpec{}, fmt.Errorf("%s", strings.TrimSpace(aw.ret))
	}
	return applyAppMaintainerEdit(live, aw.spec)
}

// installMaintainedFolder installs the folder at abs as t's person's change
// to live, an app they maintain: through the same save, checks and gates as
// their change through Builder, into the owner's app, committed in the
// owner's history under the maintainer's name.
func (t *chatTurn) installMaintainedFolder(abs, rel string, live AppSpec, note string) (string, error) {
	t.reportProgress("reading the app's files")
	in, _, err := t.appFolderRead(abs, rel)
	if err != nil {
		return "", err
	}
	if err := appFolderStale(abs, rel, live); err != nil {
		return "", err
	}
	args, err := t.maintainerFolderArgs(abs, rel, in, live)
	if err != nil {
		return "", err
	}
	if n := strings.TrimSpace(note); n != "" {
		args["note"] = n
	}
	// Notes as the app has them are not a change (publishAppFolder's rule).
	if strings.TrimSpace(stringArg(args, "notes")) == strings.TrimSpace(live.Notes) {
		delete(args, "notes")
	}
	t.reportProgress("checking it and saving it")
	out, err := t.appDefCreateOrUpdate(args, true)
	if err != nil {
		return "", fmt.Errorf("%s not published: %w", rel, err)
	}
	name := live.Name
	if saved, ok := LoadAppSpec(live.Owner, live.Slug); ok {
		name = saved.Name
		safefile.WriteFileIn(abs, filepath.Join(abs, appFolderBaseFile), []byte(appLiveFingerprint(saved)), 0o644)
	}
	head := fmt.Sprintf("Published %s/ to %s's app %q.", rel, live.Owner, name)
	if t.savedBroken != "" {
		return head + "\n\n" + out, AppSavedBroken{Problem: t.savedBroken, Report: out}
	}
	msg := strings.TrimSpace(note)
	if msg == "" {
		msg = "Install from Anvil"
	}
	if _, cerr := CommitAppHistory(live.Owner, live.Slug, t.user, t.via, msg); cerr != nil && !errors.Is(cerr, ErrNoAppHistory) {
		Log("[app-history] %s/%s installed by %s, but its history commit failed: %v", live.Owner, live.Slug, t.user, cerr)
	}
	return head + "\n\n" + out, nil
}
