package orchestrate

// An app as a project folder in the author's workspace.
//
// An app was authored as one tool call carrying everything: the page's HTML,
// every Python script and the settings, escaped into JSON strings. A change
// meant re-sending all of it or patching by exact text, and most of what went
// wrong was the format, not the app: an escaped quote that broke a script, a
// re-sent list that dropped a data source, a patch whose find text had
// drifted. A folder is how a developer works instead: one file per part,
// edited in place (workspace write / edit), a backend file run on its own
// (app_def run), and the whole folder published through the same create /
// update, checks and finish check as before (app_def publish). app_def stays
// the one engine; the folder is only how its input is written.
//
//	<slug>.app/
//	  app.json          name, description, settings, shared collections, caps,
//	                    agent / pipeline, and the sections (an html section
//	                    names its file: "html_file": "page.html")
//	  page.html         the page
//	  data/<name>.py    each data source
//	  actions/<name>.py each action
//	  lib/<name>.py     code the scripts share: `from engine import price`
//	  assets/           images, sounds, models
//	  NOTES.md          the app's notes: the plan, decisions, what was left out
//	  checks.json       what the app is supposed to do, as tests (app_checks.go)

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appcheck"
	"github.com/cmcoffee/gohort/core/apppage"
	"github.com/cmcoffee/gohort/core/recquery"
	"github.com/cmcoffee/gohort/core/safefile"
	"github.com/cmcoffee/gohort/tools/appscript"
)

// appFolderScript is one data source or action in app.json; its body is in
// File.
type appFolderScript struct {
	Name         string            `json:"name"`
	File         string            `json:"file"`
	Language     string            `json:"language,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	Label        string            `json:"label,omitempty"`
	Desc         string            `json:"desc,omitempty"`
	Confirm      string            `json:"confirm,omitempty"`
	Inputs       map[string]string `json:"inputs,omitempty"`
	Schedule     *AppSchedule      `json:"schedule,omitempty"`
	Expose       bool              `json:"expose,omitempty"`
	ManagersOnly bool              `json:"managers_only,omitempty"`
	// Reads is the part of the records the script is handed
	// (AppDataSource.Reads, core/recquery).
	Reads *recquery.Query `json:"reads,omitempty"`
}

// appFolderManifest is app.json.
type appFolderManifest struct {
	Name              string            `json:"name"`
	Slug              string            `json:"slug"`
	Description       string            `json:"description,omitempty"`
	RecordKey         string            `json:"record_key,omitempty"`
	AgentID           string            `json:"agent_id,omitempty"`
	PipelineID        string            `json:"pipeline_id,omitempty"`
	ExposePipeline    bool              `json:"expose_pipeline,omitempty"`
	Memory            string            `json:"memory,omitempty"`
	StartingFacts     []string          `json:"starting_facts,omitempty"`
	FullWidth         bool              `json:"full_width,omitempty"`
	Narrow            bool              `json:"narrow,omitempty"`
	AskDailyUSD       float64           `json:"ask_daily_usd,omitempty"`
	AskUserDailyUSD   float64           `json:"ask_user_daily_usd,omitempty"`
	SharedCollections []string          `json:"shared_collections,omitempty"`
	Global            []appGlobalTable  `json:"global,omitempty"`
	Settings          []AppSetting      `json:"settings,omitempty"`
	Sections          []map[string]any  `json:"sections"`
	DataSources       []appFolderScript `json:"data_sources,omitempty"`
	Actions           []appFolderScript `json:"actions,omitempty"`
}

// appFolderDir resolves the folder an action names (dir, else "<id>.app")
// inside the turn's workspace.
func (t *chatTurn) appFolderDir(args map[string]any) (abs, rel string, err error) {
	rel = strings.TrimSpace(stringArg(args, "dir"))
	if rel == "" {
		if id := slugify(firstNonEmptyStr(stringArg(args, "id"), stringArg(args, "slug"), stringArg(args, "name"))); id != "" {
			rel = id + ".app"
		} else if t.session != nil && t.session.AppFolder != "" {
			rel = t.session.AppFolder
		} else {
			return "", "", errors.New("name the folder (dir, e.g. \"weather.app\") or the app (id)")
		}
	}
	ws, _ := t.turnWorkspace()
	abs, err = ResolveWorkspacePath(ws, rel)
	if err == nil && t.session != nil {
		t.session.AppFolder = rel
	}
	return abs, rel, err
}

// folderMark is an app folder as it stood at one moment: its newest file's
// time, which file that is, and how many files it holds. Taken from the files
// themselves, not the clock: the filesystem stamps a file with its own clock,
// which on a network mount runs apart from this process's.
type folderMark struct {
	at    time.Time
	name  string
	files int
}

// unsavedFolderMaxFiles bounds the files looked at in one app folder.
const unsavedFolderMaxFiles = 2000

// markAppFolders takes the turn's starting look at its workspace's app
// folders, the first time it is asked (when the turn's checks are built).
func (t *chatTurn) markAppFolders() {
	if t.foldersTaken || !agentCanAuthor(t.agent) {
		return
	}
	t.foldersTaken = true
	ws, _ := t.turnWorkspace()
	if ws == "" {
		return
	}
	for _, rel := range appFoldersIn(ws, t.session) {
		t.markFolder(rel, markOf(filepath.Join(ws, rel)))
		t.markChecks(rel, filepath.Join(ws, rel))
	}
}

// markChecks takes the checks in the folder at abs as the ones the app had
// before this turn changed anything. Only at the turn's start and at a
// checkout: a publish installs what the turn wrote, which is not what the app
// had before.
func (t *chatTurn) markChecks(rel, abs string) {
	checks, ok := checksOf(abs)
	if !ok {
		return
	}
	if t.checksSeen == nil {
		t.checksSeen = map[string]map[string]string{}
	}
	t.checksSeen[filepath.Clean(rel)] = checks
}

// checkoutFolder is a checkout that also takes the checks it wrote out as
// the app's own (markChecks).
func (t *chatTurn) checkoutFolder(args map[string]any) (string, error) {
	out, err := t.syncedFolder(args, t.appDefCheckout)
	if err != nil {
		return out, err
	}
	if abs, rel, rerr := t.appFolderDir(args); rerr == nil {
		t.markChecks(rel, abs)
	}
	return out, nil
}

// checksOf is the checks in an app folder's checks.json, each one's JSON
// (keys in order, so the same check reads the same) by its name. False when
// the folder has no checks.json or it does not read: a publish without one
// keeps the app's own checks, so nothing was taken away.
func checksOf(dir string) (map[string]string, bool) {
	b, err := safefile.ReadFileIn(dir, filepath.Join(dir, "checks.json"))
	if err != nil {
		return nil, false
	}
	list, err := appFolderChecks(b)
	if err != nil {
		return nil, false
	}
	out := map[string]string{}
	for _, c := range list {
		m, ok := c.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		if strings.TrimSpace(name) == "" {
			continue
		}
		if j, err := json.Marshal(m); err == nil {
			out[name] = string(j)
		}
	}
	return out, true
}

// rewrittenChecksNotice holds back a reply that would end the turn after it
// changed or removed a check the app already had. Observed in Measure, 10 of
// 22 runs of "add a field": the agent made the new field required, saw the
// app's existing check (add a plant by its name alone) fail, and rewrote the
// check to send the field, so the change broke what the app did and its
// checks no longer said so. Adding checks is free.
//
// The notice quotes each check as the app had it, and the reply is held a
// second time when they still differ: told once to put a check back, an
// agent that had removed the action it ran wrote a different check under
// the same name and said it had put it back. Held at most twice a turn;
// "" otherwise.
func (t *chatTurn) rewrittenChecksNotice() string {
	if t.checksHeld >= rewrittenChecksHolds || !t.foldersTaken || !agentCanAuthor(t.agent) {
		return ""
	}
	ws, _ := t.turnWorkspace()
	if ws == "" {
		return ""
	}
	for _, rel := range appFoldersIn(ws, t.session) {
		was := t.checksSeen[filepath.Clean(rel)]
		if len(was) == 0 {
			continue
		}
		now, ok := checksOf(filepath.Join(ws, rel))
		if !ok {
			continue
		}
		var touched, names []string
		for name, def := range was {
			switch cur, kept := now[name]; {
			case !kept:
				touched = append(touched, fmt.Sprintf("%q removed", name))
			case cur != def:
				touched = append(touched, fmt.Sprintf("%q changed", name))
			default:
				continue
			}
			names = append(names, name)
		}
		if len(touched) == 0 {
			continue
		}
		sort.Strings(touched)
		sort.Strings(names)
		var asHad []string
		for _, name := range names {
			asHad = append(asHad, was[name])
		}
		t.checksHeld++
		Log("[builder] reply held on session %s (%d of %d): %s/checks.json had checks the app already had changed (%s)", t.chatSessionID(), t.checksHeld, rewrittenChecksHolds, rel, strings.Join(touched, ", "))
		quoted := "\n\nAs the app had them, to put back in checks.json exactly as they are:\n" + strings.Join(asHad, "\n")
		if t.checksHeld > 1 {
			return fmt.Sprintf("Your reply was held back again: %s/checks.json still does not have the checks the app already had (%s). Putting a check back means the same check, the same script or steps, inputs and expectations, not a new check under its name. Put each back exactly as below and make the app pass it, then publish again. If the change cannot keep one passing, leave it as below, and say plainly in your reply which check the change breaks and why.", rel, strings.Join(touched, ", ")) + quoted
		}
		return fmt.Sprintf("Your reply was held back: this turn changed checks the app already had, in %s/checks.json (%s). A check that passed before your change is what the app already did, for whoever relies on it, and rewriting it to fit the change hides that the change broke it. Put each one back exactly as it was (below) and make the change keep it passing (a new field stays optional for a caller that does not send it, unless the person asked for it to be required; an action or data source a check runs stays), then publish again. A different check under the same name is not putting it back. If the person asked for that behaviour to change, keep your edit and say in your reply which check you changed and why.", rel, strings.Join(touched, ", ")) + quoted
	}
	return ""
}

// rewrittenChecksHolds is how many times one turn's reply is held for checks
// the app already had: once to put them back, once more when they are still
// not back.
const rewrittenChecksHolds = 2

func (t *chatTurn) markFolder(rel string, m folderMark) {
	if t.foldersSeen == nil {
		t.foldersSeen = map[string]folderMark{}
	}
	t.foldersSeen[filepath.Clean(rel)] = m
}

// syncedFolder runs a folder action (checkout, publish) and, when it worked,
// takes the folder as matching the app now, so the finish check does not
// take what the action itself wrote for an unsaved change.
func (t *chatTurn) syncedFolder(args map[string]any, action func(map[string]any) (string, error)) (string, error) {
	out, err := action(args)
	if err != nil {
		return out, err
	}
	if abs, rel, rerr := t.appFolderDir(args); rerr == nil {
		t.markFolder(rel, markOf(abs))
	}
	return out, nil
}

// unsavedFolderNotice holds back a reply that would end the turn while an app
// folder in the turn's workspace has changed during this turn, since the
// turn began or since its last checkout or publish. Observed in Measure:
// Builder added a data source by writing the folder's files with workspace,
// never saved the app, and answered "The change is complete." The script had
// a syntax error that the save's script check would have caught, and the app
// never had the change at all. Said once a turn; "" otherwise.
func (t *chatTurn) unsavedFolderNotice() string {
	if t.unsavedAsked || !t.foldersTaken || !agentCanAuthor(t.agent) {
		return ""
	}
	ws, _ := t.turnWorkspace()
	if ws == "" {
		return ""
	}
	for _, rel := range appFoldersIn(ws, t.session) {
		now := markOf(filepath.Join(ws, rel))
		was, seen := t.foldersSeen[rel]
		if seen && !now.at.After(was.at) && now.files == was.files {
			continue
		}
		changed := now.name
		if seen && !now.at.After(was.at) {
			changed = "a file" // removed: the newest is as it was
		}
		t.unsavedAsked = true
		Log("[builder] reply held on session %s: %s/ changed (%s) and the app was not saved after it", t.chatSessionID(), rel, changed)
		return fmt.Sprintf("Your reply was held back: %s changed during this turn (%s) and the app was not saved after it, so the app does not have the change and none of its checks ran on it. Install it with app_def(action=\"publish\", dir=%q), fix what its checks report, then give your reply. If you meant to leave the change unsaved, say so plainly in your reply instead of calling the work done.", rel+"/", changed, rel)
	}
	return ""
}

// appFoldersIn is the app folders in workspace ws: each folder at its top
// holding an app.json, and the session's own app folder wherever it is.
func appFoldersIn(ws string, sess *ChatSession) []string {
	var out []string
	seen := map[string]bool{}
	add := func(rel string) {
		rel = filepath.Clean(rel)
		if seen[rel] {
			return
		}
		if fi, err := os.Stat(filepath.Join(ws, rel, "app.json")); err == nil && fi.Mode().IsRegular() {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	entries, _ := os.ReadDir(ws)
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			add(e.Name())
		}
	}
	if sess != nil && strings.TrimSpace(sess.AppFolder) != "" {
		if abs, err := ResolveWorkspacePath(ws, sess.AppFolder); err == nil {
			if rel, err := filepath.Rel(ws, abs); err == nil {
				add(rel)
			}
		}
	}
	sort.Strings(out)
	return out
}

// appScreenshotFile is where a verify's screenshot of the page is saved in
// an app folder (saveAppScreenshot), for the author to look at. No publish
// reads it.
const appScreenshotFile = "preview.jpg"

// markOf is dir as it stands, skipping hidden folders such as .git, and the
// screenshot a verify saves there: it is not part of the app, and counting it
// held Builder's reply in Measure for a change it never made ("preview.jpg
// changed and the app was not saved after it").
func markOf(dir string) folderMark {
	var m folderMark
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != dir && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Dir(p) == dir && d.Name() == appScreenshotFile {
			return nil
		}
		if m.files++; m.files > unsavedFolderMaxFiles {
			return filepath.SkipAll
		}
		if fi, err := d.Info(); err == nil && fi.ModTime().After(m.at) {
			m.at = fi.ModTime()
			if rel, err := filepath.Rel(dir, p); err == nil {
				m.name = filepath.ToSlash(rel)
			}
		}
		return nil
	})
	return m
}

func scriptExt(language string) string {
	if l := strings.ToLower(strings.TrimSpace(language)); l == "bash" || l == "sh" {
		return ".sh"
	}
	return ".py"
}

// appDefCheckout writes app id out as a project folder, or a starter folder
// for an app that does not exist yet.
func (t *chatTurn) appDefCheckout(args map[string]any) (string, error) {
	abs, rel, err := t.appFolderDir(args)
	if err != nil {
		return "", err
	}
	id := slugify(firstNonEmptyStr(stringArg(args, "id"), stringArg(args, "slug"), stringArg(args, "name")))
	// The app as this turn changes it: its draft, for a turn that edits
	// drafts (app_draft.go).
	spec, _, exists := t.appForTurn(id)
	if _, err := os.Stat(filepath.Join(abs, "app.json")); err == nil && !boolArg(args, "overwrite") {
		// A folder for an app that was never published is work in progress,
		// not a conflict: refusing it sent a build to inspect and second-guess
		// its own leftovers. Hand it back to build on.
		if !exists {
			return fmt.Sprintf("%s/ is already here and was never published (no live app %q): build on it. List its files with workspace(action=\"ls\", path=%q); pass overwrite=true for a fresh starter instead.", rel, id, rel), nil
		}
		return "", fmt.Errorf("%s already holds an app folder: edit it, publish it, or pass overwrite=true to replace it with the live app", rel)
	}
	if !exists {
		return t.appFolderScaffold(abs, rel, args)
	}
	assets := map[string][]byte{}
	if names, err := ListAppAssets(spec.Owner, spec.Slug); err == nil {
		for _, n := range names {
			if data, _, err := ReadAppAsset(spec.Owner, spec.Slug, n); err == nil {
				assets[n] = data
			}
		}
	}
	w, err := writeAppFolderOwned(abs, spec, assets, appLiveFingerprint(spec), t.draftOwned(spec))
	if err != nil {
		return "", err
	}
	pages, m, nAssets := w.pages, w.manifest, w.assets
	return fmt.Sprintf("Checked out app %q into %s/: app.json, %d page file(s), %d data source(s) in data/, %d action(s) in actions/, %d shared module(s) in lib/, %d asset(s) in assets/, NOTES.md. Edit the files (workspace write, or workspace edit for a few lines), run one backend file with app_def(action=\"run\", dir=%q, file=\"data/<name>.py\", sample=[...]), and publish with app_def(action=\"publish\", dir=%q).",
		spec.Name, rel, pages, len(m.DataSources), len(m.Actions), len(spec.Libraries), nAssets, rel, rel), nil
}

// appFolderWrite is what writeAppFolder wrote.
type appFolderWrite struct {
	pages, assets int
	manifest      appFolderManifest
}

// writeAppFolder writes spec into a folder as its files: the pages, each
// script, the shared modules, the assets given, app.json and NOTES.md. base is
// the live state the folder holds (appLiveFingerprint), or "" when it holds
// none. Shared by checkout (the live app) and unpack (a bundle).
func writeAppFolder(abs string, spec AppSpec, assets map[string][]byte, base string) (appFolderWrite, error) {
	return writeAppFolderOwned(abs, spec, assets, base, nil)
}

// writeAppFolderOwned is writeAppFolder with what the app owns as owned has
// it (a draft's, core/appdraft): its files by their path in the folder, nil
// for the app's as they are live.
func writeAppFolderOwned(abs string, spec AppSpec, assets map[string][]byte, base string, owned map[string][]byte) (appFolderWrite, error) {
	var out appFolderWrite
	var sections []map[string]any
	if len(spec.Sections) == 0 || json.Unmarshal(spec.Sections, &sections) != nil {
		return out, fmt.Errorf("app %q has no editable sections stored (it predates them): use app_def get / update for it", spec.Slug)
	}
	write := func(name string, data []byte) error {
		// Through the folder's root, replacing a link at the name rather
		// than writing through it: a run writes this folder, and a link
		// planted at app.json would otherwise have this overwrite its target.
		p := filepath.Join(abs, name)
		if err := os.MkdirAll(abs, 0o755); err != nil {
			return err
		}
		if err := safefile.MkdirAllIn(abs, filepath.Dir(p), 0o755); err != nil {
			return err
		}
		return safefile.WriteFileIn(abs, p, data, 0o644)
	}
	pages := 0
	for i, sec := range sections {
		html, ok := sec["html"].(string)
		if !ok {
			continue
		}
		name := "page.html"
		if pages > 0 {
			name = fmt.Sprintf("page-%d.html", i+1)
		}
		pages++
		if err := write(name, []byte(html)); err != nil {
			return out, err
		}
		delete(sec, "html")
		sec["html_file"] = name
	}
	m := appFolderManifest{Name: spec.Name, Slug: spec.Slug, Description: spec.Desc, RecordKey: spec.RecordKey,
		AgentID: spec.AgentID, PipelineID: spec.PipelineID, ExposePipeline: spec.ExposePipeline, FullWidth: spec.FullWidth, Narrow: spec.Narrow,
		Memory: folderMemory(spec), StartingFacts: spec.StartingFacts,
		AskDailyUSD: spec.AskDailyUSD, AskUserDailyUSD: spec.AskUserDailyUSD,
		Settings: spec.Settings, Sections: sections}
	m.SharedCollections, m.Global = folderGlobal(spec)
	for _, ds := range spec.DataSources {
		f := "data/" + ds.Name + scriptExt(ds.Language)
		if err := write(f, []byte(ds.Script)); err != nil {
			return out, err
		}
		m.DataSources = append(m.DataSources, appFolderScript{Name: ds.Name, File: f, Language: ds.Language, Capabilities: ds.Capabilities, Inputs: ds.Inputs, Expose: ds.Expose, ManagersOnly: ds.ManagersOnly, Reads: ds.Reads})
	}
	for _, a := range spec.Actions {
		f := "actions/" + a.Name + scriptExt(a.Language)
		if err := write(f, []byte(a.Script)); err != nil {
			return out, err
		}
		m.Actions = append(m.Actions, appFolderScript{Name: a.Name, File: f, Language: a.Language, Capabilities: a.Capabilities,
			Label: a.Label, Desc: a.Desc, Confirm: a.Confirm, Inputs: a.Inputs, Schedule: a.Schedule, Expose: a.Expose, ManagersOnly: a.ManagersOnly, Reads: a.Reads})
	}
	for name, src := range spec.Libraries {
		if err := write("lib/"+name+".py", []byte(src)); err != nil {
			return out, err
		}
	}
	manifest, _ := json.MarshalIndent(m, "", "  ")
	if err := write("app.json", manifest); err != nil {
		return out, err
	}
	if len(spec.Checks) > 0 {
		b, _ := json.MarshalIndent(spec.Checks, "", "  ")
		if err := write("checks.json", append(b, '\n')); err != nil {
			return out, err
		}
	}
	if err := write("NOTES.md", []byte(spec.Notes)); err != nil {
		return out, err
	}
	// The live state the folder holds; none for a folder that holds no live
	// app (an unpacked bundle), which a publish over a same-named app sees.
	if base != "" {
		if err := write(appFolderBaseFile, []byte(base)); err != nil {
			return out, err
		}
	} else {
		safefile.RemoveIn(abs, filepath.Join(abs, appFolderBaseFile))
	}
	// What the app owns: its agents, pipelines, machines and tools (app_owned.go).
	if owned == nil {
		owned = appOwnedFiles(spec.Owner, spec.Slug)
	}
	for n, data := range owned {
		if err := write(n, data); err != nil {
			return out, err
		}
	}
	for n, data := range assets {
		if !ValidAppAssetName(n) {
			continue
		}
		if write("assets/"+n, data) == nil {
			out.assets++
		}
	}
	out.pages, out.manifest = pages, m
	return out, nil
}

// appFolderStarterPage is a new app's page: a complete document already wired
// to its backend through window.app, for the author to design from.
const appFolderStarterPage = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>APP_NAME</title>
<style>
  :root { color-scheme: light dark; --bg: #0f1420; --card: #172033; --text: #e8edf5; --muted: #8ea0bd; --accent: #5b8cff; }
  * { box-sizing: border-box; }
  body { margin: 0; font: 16px/1.5 system-ui, sans-serif; background: var(--bg); color: var(--text); }
  main { max-width: 760px; margin: 0 auto; padding: 24px 16px; }
  h1 { margin: 0 0 16px; font-size: 1.6rem; }
  .card { background: var(--card); border-radius: 14px; padding: 18px; margin-bottom: 14px; }
  .muted { color: var(--muted); }
</style>
</head>
<body>
<main>
  <h1>APP_NAME</h1>
  <div class="card" id="content"><span class="muted">Loading...</span></div>
</main>
<script>
// The backend: app.data(name, params) loads a data source (data/<name>.py),
// app.action(name, body) runs an action, app.records.list/save/remove keep
// this person's entries, and app.onChange(fn) fires when they change.
async function load() {
  const el = document.getElementById('content');
  try {
    // const d = await app.data('main');
    el.innerHTML = '<span class="muted">Design the page here.</span>';
  } catch (e) {
    el.textContent = 'Could not load: ' + e.message;
  }
}
load();
app.onChange(load);
</script>
</body>
</html>
`

// appFolderStarterFiles are the files a new app's folder starts with:
// app.json naming one html section, a page wired to window.app, and NOTES.md.
func appFolderStarterFiles(name, slug, description string) (map[string][]byte, string) {
	slug = slugify(firstNonEmptyStr(slug, name))
	m := appFolderManifest{Name: name, Slug: slug, Description: description,
		Sections: []map[string]any{{"id": "page", "kind": "html", "html_file": "page.html", "height": "100vh"}}}
	manifest, _ := json.MarshalIndent(m, "", "  ")
	return map[string][]byte{
		"app.json":  manifest,
		"page.html": []byte(strings.ReplaceAll(appFolderStarterPage, "APP_NAME", name)),
		"NOTES.md":  []byte("# " + name + "\n\n" + appNotesStarter + "\n"),
	}, slug
}

// AppFolderStarter is a new app's starter folder, by file, and its slug: what
// Builder's checkout writes for a name with no app, for an assistant that
// starts one somewhere else (an Anvil project).
func AppFolderStarter(name, slug, description string) (map[string][]byte, string) {
	return appFolderStarterFiles(strings.TrimSpace(name), strings.TrimSpace(slug), strings.TrimSpace(description))
}

// AppFolderGuide is how an app's folder is built, for an assistant that is
// not Builder (Anvil) and has none of app_def's help: what each file holds,
// how a script reads and answers, what the page may call, and the checks.
// Unsaid, an assistant porting code into an app guessed at all four.
func AppFolderGuide() string {
	return appFolderGuideLayout +
		"\n\n" + apppage.Contract +
		"\n\nDATA SOURCES (data/<name>.py):\n" + appDefDataSourcesHelp +
		"\n\nACTIONS (actions/<name>.py):\n" + appDefActionsHelp +
		"\n\nTHE PAGE: its backend is window.app, which offers exactly these calls (nothing else exists):\n\n" + apppage.API +
		"\n\n" + apppage.Work +
		"\n\nCHECKS (checks.json):\n" + appcheck.Reference
}

// AppFolderParts are the names at a folder's top that an install reads;
// anything else there stays behind.
var AppFolderParts = []string{"app.json", "page.html", "data", "actions", "lib", "assets", "NOTES.md", "checks.json", "agents", "pipelines", "machines", "tools"}

// appFolderGuideLayout is the folder's files, as an author writes them.
const appFolderGuideLayout = `A gohort app is a folder: install reads it, and nothing else in the folder matters.

  app.json          {"name", "slug", "description", "sections": [{"id": "page", "kind": "html", "html_file": "page.html", "height": "100vh"}],
                     "data_sources": [{"name", "file": "data/<name>.py", "capabilities"?, "inputs"?}],
                     "actions": [{"name", "label", "file": "actions/<name>.py", "confirm"?, "inputs"?, "schedule"?}],
                     "settings"?, "global"?: [{"table", "write"?: "page"}]}
  page.html         the whole page: HTML, CSS and JavaScript, calling its backend through window.app
  data/<name>.py    a data source: reads the records and query params from env vars, PRINTS JSON
  actions/<name>.py an action: reads the records and its inputs, PRINTS {message?, records?, result?}
  lib/<name>.py     code several scripts share, imported as "from <name> import ..." (no listing needed)
  assets/<file>     images, fonts, sounds, 3D models, and the page's own scripts (.js, .mjs), stylesheets (.css),
                    data (.json) and WebAssembly (.wasm), served to the page at assets/<file>; 8 MB each, 64 at most
  NOTES.md          what the app is, the choices made and why, what was left out
  checks.json       a JSON list of checks, [{"name": ..., ...}, ...]: what the app is supposed to do, as tests that run on every install

PORTING an app built with a framework (React, Vue, a bundler): the installed app runs no build step, so build it in the project (npm and pip install through gohort's proxy when the workspace's network is allowed) and keep the built output, or write the page in plain JavaScript (React from a CDN without JSX works too). Put each built script and stylesheet in assets/ and reference it as <script src="assets/app.js"> (type="module" kept) or <link rel="stylesheet" href="assets/app.css">: the page loads them as files. A build split into chunks works when every chunk is in assets/ beside the script that imports it ("./chunk.js"), with no sub-folders. Scripts and stylesheets can be read by anyone who can open the app, so keep data out of them: it belongs in records. Calls the app made to its own server (fetch("/api/...")) become its data sources and actions through window.app.

A RECORD'S KEY: every record is stored under the value of one field, the one app.json's record_key names ("id" when it names none). app.records.save(rec) with that field set REPLACES the record with that key, whole: send every field, not only the changed ones. Without it, a new key is made, set on the record, and the saved record is what save() answers. app.records.remove(key) deletes the record whose key field is key. A script works the same way: each record it prints under records with the key set replaces that record, and one without it is added under a new key. A script cannot delete one of the app's records; the page's app.records.remove does.

Only these are installed. Anything else in the folder (the code an app was ported from, a data file at the top such as flows.json) stays behind, and the installed app cannot read it: a data file the app ships goes in assets/ (the page fetches assets/<file>), and a file the person brings is picked in the page (<input type="file">, read there or sent to an action).

Every script runs in a sandbox with no network of its own: it reaches the web through the gohort module (fetch_url), never requests or urllib.request. In the folder a script entry names its file; the help below says "script" for the same thing.`

// appFolderScaffold starts a folder for an app that does not exist yet.
func (t *chatTurn) appFolderScaffold(abs, rel string, args map[string]any) (string, error) {
	name := strings.TrimSpace(firstNonEmptyStr(stringArg(args, "name"), stringArg(args, "id")))
	if name == "" {
		return "", errors.New("no app by that id; to start a new one, pass name")
	}
	files, _ := appFolderStarterFiles(name, stringArg(args, "slug"), stringArg(args, "description"))
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", err
	}
	for f, data := range files {
		p := filepath.Join(abs, f)
		if err := safefile.MkdirAllIn(abs, filepath.Dir(p), 0o755); err != nil {
			return "", err
		}
		if err := safefile.WriteFileIn(abs, p, data, 0o644); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("Started a new app folder %s/ for %q: app.json (one html section, page.html), a starter page.html already wired to window.app, and NOTES.md. Add a data source by writing data/<name>.py and listing it in app.json's data_sources ({\"name\", \"file\", \"capabilities\"}); an action likewise under actions/. Code more than one script needs goes in lib/<name>.py once (no listing needed), imported as `from <name> import ...`. Run a backend file with app_def(action=\"run\", dir=%q, file=...), then app_def(action=\"publish\", dir=%q) creates the app.", rel, name, rel, rel), nil
}

// appFolderScriptFile is the file a script entry that names none stands for:
// the one at the conventional path, when it exists. An author who listed
// {"name": "stats"} next to data/stats.py meant that file.
func appFolderScriptFile(abs, name string, isAction bool) string {
	if name == "" {
		return ""
	}
	dirs := []string{"data"}
	if isAction {
		dirs = []string{"actions", "action"}
	}
	for _, d := range dirs {
		f := d + "/" + name + ".py"
		if _, err := os.Stat(filepath.Join(abs, f)); err == nil {
			return f
		}
	}
	return ""
}

// appFolderRead loads a folder into app_def's create/update arguments.
func (t *chatTurn) appFolderRead(abs, rel string) (map[string]any, appFolderManifest, error) {
	var m appFolderManifest
	// Every file is read through the folder's root: a run writes this
	// folder, and a file there that is a link would put whatever it named
	// into the published app.
	raw, err := safefile.ReadFileIn(abs, filepath.Join(abs, "app.json"))
	if err != nil {
		return nil, m, fmt.Errorf("no app.json in %s: start one with app_def(action=\"checkout\", name=...)", rel)
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, m, fmt.Errorf("%s/app.json is not valid JSON: %v", rel, err)
	}
	if strings.TrimSpace(m.Name) == "" {
		return nil, m, fmt.Errorf("%s/app.json needs a name", rel)
	}
	if m.Slug == "" {
		m.Slug = slugify(m.Name)
	}
	readFile := func(f string) (string, error) {
		p, err := ResolveWorkspacePath(abs, f)
		if err != nil {
			return "", err
		}
		b, err := safefile.ReadFileIn(abs, p)
		if err != nil {
			return "", fmt.Errorf("%s/app.json names %s, which is not in the folder", rel, f)
		}
		return string(b), nil
	}
	sections := make([]any, 0, len(m.Sections))
	for _, sec := range m.Sections {
		out := map[string]any{}
		for k, v := range sec {
			out[k] = v
		}
		if f, ok := out["html_file"].(string); ok && f != "" {
			html, err := readFile(f)
			if err != nil {
				return nil, m, err
			}
			out["html"] = html
			delete(out, "html_file")
		}
		sections = append(sections, out)
	}
	scripts := func(list []appFolderScript, isAction bool) ([]any, error) {
		out := []any{}
		for _, s := range list {
			if s.File == "" {
				s.File = appFolderScriptFile(abs, s.Name, isAction)
			}
			if s.File == "" {
				kind, dir := "data source", "data"
				if isAction {
					kind, dir = "action", "actions"
				}
				return nil, fmt.Errorf("%s/app.json lists the %s %q with no file: write it as {\"name\": %q, \"file\": \"%s/%s.py\"}", rel, kind, s.Name, s.Name, dir, s.Name)
			}
			body, err := readFile(s.File)
			if err != nil {
				return nil, err
			}
			e := map[string]any{"name": s.Name, "script": body}
			if s.Language != "" {
				e["language"] = s.Language
			}
			if s.Reads != nil {
				var reads map[string]any
				b, _ := json.Marshal(s.Reads)
				json.Unmarshal(b, &reads)
				e["reads"] = reads
			}
			if s.Capabilities != nil {
				caps := make([]any, len(s.Capabilities))
				for i, c := range s.Capabilities {
					caps[i] = c
				}
				e["capabilities"] = caps
			}
			if len(s.Inputs) > 0 {
				in := map[string]any{}
				for k, v := range s.Inputs {
					in[k] = v
				}
				e["inputs"] = in
			}
			if s.Expose {
				e["expose"] = true
			}
			if s.ManagersOnly {
				e["managers_only"] = true
			}
			if isAction {
				for k, v := range map[string]string{"label": s.Label, "desc": s.Desc, "confirm": s.Confirm} {
					if v != "" {
						e[k] = v
					}
				}
				if s.Schedule != nil {
					var sch map[string]any
					b, _ := json.Marshal(s.Schedule)
					_ = json.Unmarshal(b, &sch)
					e["schedule"] = sch
				}
			}
			out = append(out, e)
		}
		return out, nil
	}
	ds, err := scripts(m.DataSources, false)
	if err != nil {
		return nil, m, err
	}
	acts, err := scripts(m.Actions, true)
	if err != nil {
		return nil, m, err
	}
	// Every lib/*.py is a library: the folder is the whole app, so one
	// deleted here is gone from the app too.
	libs := map[string]any{}
	files, _ := filepath.Glob(filepath.Join(abs, "lib", "*.py"))
	for _, p := range files {
		// Through the folder's root: a lib file that is a link would put
		// whatever it named into the published app.
		b, err := safefile.ReadFileIn(abs, p)
		if err != nil {
			return nil, m, err
		}
		libs[strings.TrimSuffix(filepath.Base(p), ".py")] = string(b)
	}
	args := map[string]any{
		"name": m.Name, "slug": m.Slug, "sections": sections,
		"data_sources": ds, "actions": acts, "libraries": libs, "confirm_rewrite": true,
	}
	for k, v := range map[string]string{"description": m.Description, "record_key": m.RecordKey, "agent_id": m.AgentID, "pipeline_id": m.PipelineID} {
		if v != "" {
			args[k] = v
		}
	}
	// Always passed, as the folder is the whole app: an update without the key
	// would keep a pipeline exposed after the folder stopped saying so.
	args["expose_pipeline"] = m.ExposePipeline
	// The folder is the whole app: memory and starting facts as it says
	// ("memory": "on", or nothing for off; folderMemory).
	args["memory"] = m.Memory == "on"
	facts := make([]any, len(m.StartingFacts))
	for i, f := range m.StartingFacts {
		facts[i] = f
	}
	args["starting_facts"] = facts
	if m.FullWidth {
		args["full_width"] = true
	}
	if m.Narrow {
		args["narrow"] = true
	}
	if m.AskDailyUSD > 0 {
		args["ask_daily_usd"] = m.AskDailyUSD
	}
	if m.AskUserDailyUSD > 0 {
		args["ask_user_daily_usd"] = m.AskUserDailyUSD
	}
	if m.SharedCollections != nil {
		list := make([]any, len(m.SharedCollections))
		for i, c := range m.SharedCollections {
			list[i] = c
		}
		args["shared_collections"] = list
	}
	if m.Global != nil {
		list := make([]any, len(m.Global))
		for i, g := range m.Global {
			list[i] = map[string]any{"table": g.Table, "write": g.Write}
		}
		args["global"] = list
	}
	if m.Settings != nil {
		var list []any
		b, _ := json.Marshal(m.Settings)
		_ = json.Unmarshal(b, &list)
		args["settings"] = list
	}
	// checks.json is the app's checks; absent keeps the app's own, and a
	// file that does not parse is refused rather than read as none.
	if b, err := safefile.ReadFileIn(abs, filepath.Join(abs, "checks.json")); err == nil {
		list, err := appFolderChecks(b)
		if err != nil {
			return nil, appFolderManifest{}, fmt.Errorf("%s/checks.json %v", rel, err)
		}
		args["checks"] = list
	}
	if notes, err := safefile.ReadFileIn(abs, filepath.Join(abs, "NOTES.md")); err == nil {
		args["notes"] = strings.TrimSpace(string(notes))
	}
	return args, m, nil
}

// appFolderChecks reads checks.json: a list of checks, or an object holding
// one under "checks" ({"checks": [...]}), which an assistant porting an app
// wrote and the install refused although it meant only the one thing.
func appFolderChecks(b []byte) ([]any, error) {
	var list []any
	if err := json.Unmarshal(b, &list); err == nil {
		return list, nil
	}
	var wrapped struct {
		Checks []any `json:"checks"`
	}
	if err := json.Unmarshal(b, &wrapped); err == nil && wrapped.Checks != nil {
		return wrapped.Checks, nil
	}
	if err := json.Unmarshal(b, new(any)); err != nil {
		return nil, fmt.Errorf("is not valid JSON: %v", err)
	}
	return nil, fmt.Errorf(`must be a list of checks, [{"name": ..., ...}, ...]`)
}

// appDefPublish loads a folder into the live app: created if new, updated if
// not, through the same create / update path and checks, then its assets.
func (t *chatTurn) appDefPublish(args map[string]any) (string, error) {
	abs, rel, err := t.appFolderDir(args)
	if err != nil {
		return "", err
	}
	return t.publishAppFolder(abs, rel, folderPublish{
		note: stringArg(args, "note"), notes: stringArg(args, "notes"),
		overwriteLive: boolArg(args, "overwrite_live"),
		// Publishing over the live app changes it: the owner says so first
		// (change_approval.go). A new one is this session's own.
		approve: func(slug, rel string, exists bool) string {
			return t.approveChange("app", slug, "Publish the folder "+rel+" over the live app.", editOrNew(exists))
		},
	})
}

// folderPublish is how one publish of an app folder goes: the note for the
// app's history, notes for NOTES.md, whether it may replace a live app
// changed since the folder was written, and who approves the change. A nil
// approve is a person's own Install: pressing it is the approval.
type folderPublish struct {
	note, notes   string
	overwriteLive bool
	approve       func(slug, rel string, exists bool) string
}

// publishAppFolder installs the app in the folder at abs as t's user: the
// same create or update Builder's app_def runs, with every check and gate it
// has, then the folder's assets. rel is how the folder is named in messages.
func (t *chatTurn) publishAppFolder(abs, rel string, o folderPublish) (string, error) {
	// Where it is, for whoever waits on it as background work (an Anvil
	// install): no-op otherwise.
	t.reportProgress("reading the app's files")
	in, m, err := t.appFolderRead(abs, rel)
	if err != nil {
		return "", err
	}
	// What the app owns (agents/, pipelines/, machines/), read before
	// anything is saved, so a file that does not parse stops the install.
	owned, err := readAppOwnedFolder(abs, rel)
	if err != nil {
		return "", err
	}
	live, _, exists := t.appForTurn(m.Slug)
	if exists {
		in["id"] = m.Slug
		if err := appFolderStale(abs, rel, live); err != nil && !o.overwriteLive {
			return "", err
		}
	}
	if o.approve != nil {
		if msg := o.approve(m.Slug, rel, exists); msg != "" {
			return msg, nil
		}
	}
	prevAgent := ""
	if exists {
		prevAgent = strings.TrimSpace(live.AgentID)
	}
	if n := strings.TrimSpace(o.note); n != "" {
		in["note"] = n
	}
	// Notes passed to publish over a starter NOTES.md are the notes meant:
	// the folder copy won, and a build that wrote good notes in the call was
	// told its notes were still the starter. They go into NOTES.md too, so
	// the folder and the live app keep one copy.
	if n := strings.TrimSpace(o.notes); n != "" && appNotesIsStarter(stringArg(in, "notes"), m.Name) {
		in["notes"] = n
		safefile.WriteFileIn(abs, filepath.Join(abs, "NOTES.md"), []byte(n+"\n"), 0o644)
	}
	// Notes the folder holds as the live app has them are not a change, and
	// are not sent: the length cap is for notes being written. An app whose
	// notes were saved before the cap, checked out and installed again with
	// them untouched, was refused for them.
	if exists && strings.TrimSpace(stringArg(in, "notes")) == strings.TrimSpace(live.Notes) {
		delete(in, "notes")
	}
	t.reportProgress("checking it and saving it")
	out, err := t.appDefCreateOrUpdate(in, exists)
	if err != nil {
		return "", fmt.Errorf("%s not published: %w", rel, err)
	}
	t.reportProgress("saving what it owns")
	// Then what it owns, changed as the folder says (app_owned.go). The app
	// is saved by now, so a refusal here leaves it installed and says so.
	// For a live app Builder changes, what it owns changes in the draft,
	// and goes live with it (app_draft.go); otherwise it is saved now.
	var ownedLine string
	var ownedErr error
	if _, isLive := LoadAppSpec(t.user, m.Slug); isLive && t.editsDrafts() {
		if cur, _, ok := t.appForTurn(m.Slug); ok {
			changed, err := t.keepOwnedInDraft(cur, abs)
			ownedErr = err
			if changed {
				ownedLine = " What it owns (its agents, pipelines, machines, tools, collections) changed in your draft as the folder has it, and goes live with your commit: verify the draft first."
			}
		}
	} else {
		ownedLine, ownedErr = t.applyAppOwned(m.Slug, owned)
	}
	if ownedErr != nil && t.savedBroken == "" {
		t.savedBroken = "what it owns was not all saved: " + ownedErr.Error()
	}
	notesNote := ""
	if saved, _, ok := t.appForTurn(m.Slug); ok {
		// The save settles what the folder may not have said: whether the
		// app keeps a memory (app_memory.go), and the app's own copies it
		// binds in place of what the folder named (app_copy.go). The folder
		// is written again as the app now is, so it holds what was installed
		// and not a version the app's history no longer has.
		if folderMemory(saved) != m.Memory || saved.AgentID != m.AgentID || saved.PipelineID != m.PipelineID || t.seedsIndexed {
			if err := writeAppFolderOf(saved, abs, t.draftOwned(saved)); err != nil {
				Log("[app-folder] %s/%s: the folder could not be brought up to what was installed: %v", t.user, m.Slug, err)
			}
		}
		safefile.WriteFileIn(abs, filepath.Join(abs, appFolderBaseFile), []byte(appLiveFingerprint(saved)), 0o644)
		var prev *AppSpec
		if exists {
			prev = &live
		}
		notesNote = appNotesNote(prev, saved, rel)
	}
	assets, _ := filepath.Glob(filepath.Join(abs, "assets", "*"))
	sort.Strings(assets)
	var saved, refused []string
	for _, p := range assets {
		name := filepath.Base(p)
		// Through the folder's root: an asset that is a link would serve
		// whatever it named from the app.
		data, err := safefile.ReadFileIn(abs, p)
		if err != nil {
			continue
		}
		if have, _, err := ReadAppAsset(t.user, m.Slug, name); err == nil && string(have) == string(data) {
			continue
		}
		if _, err := SaveAppAsset(t.user, m.Slug, name, data); err != nil {
			refused = append(refused, fmt.Sprintf("%s (%v)", name, err))
			continue
		}
		saved = append(saved, name)
	}
	head := fmt.Sprintf("Published %s/ to app %q.", rel, m.Name) + ownedLine
	if ownedErr != nil {
		head += " What it owns was NOT all saved: " + ownedErr.Error() + "."
	}
	if notesNote != "" {
		head += "\n\n" + notesNote
	}
	if prevAgent != "" {
		// An agent the app stopped using that nothing else uses
		// (agent_used_by.go).
		head += t.appAgentLeftoverNote(m.Slug, prevAgent)
	}
	if len(saved) > 0 {
		head += " Assets saved: " + strings.Join(saved, ", ") + "."
	}
	if len(refused) > 0 {
		head += " Assets REFUSED: " + strings.Join(refused, "; ") + "."
	}
	return head + "\n\n" + out, nil
}

// appDefRun runs one backend file from a folder against sample records (or
// the live app's), with the same checks a save runs on it, and publishes
// nothing.
func (t *chatTurn) appDefRun(args map[string]any) (string, error) {
	abs, rel, err := t.appFolderDir(args)
	if err != nil {
		return "", err
	}
	in, m, err := t.appFolderRead(abs, rel)
	if err != nil {
		return "", err
	}
	file := strings.TrimSpace(stringArg(args, "file"))
	if file == "" {
		return "", errors.New("file is required: the backend file to run, e.g. \"data/forecast.py\"")
	}
	ds, _ := appDataSources(in["data_sources"])
	acts, _ := appActionDefs(in["actions"])
	spec := AppSpec{Owner: t.user, Slug: m.Slug, Name: m.Name, SharedCollections: m.SharedCollections, Settings: m.Settings,
		AgentID: m.AgentID, PipelineID: m.PipelineID, ExposePipeline: m.ExposePipeline, AskDailyUSD: m.AskDailyUSD, AskUserDailyUSD: m.AskUserDailyUSD}
	if libs, err := appLibraries(in["libraries"]); err != nil {
		return "", fmt.Errorf("%s/lib: %w", rel, err)
	} else if len(libs) > 0 {
		spec.Libraries = libs
	}
	if b, err := json.Marshal(in["sections"]); err == nil {
		spec.Sections = b
	}
	match := func(s appFolderScript) bool { return filepath.Clean(s.File) == filepath.Clean(file) }
	for i, s := range m.DataSources {
		if match(s) && i < len(ds) {
			spec.DataSources = []AppDataSource{ds[i]}
		}
	}
	for i, s := range m.Actions {
		if match(s) && i < len(acts) {
			spec.Actions = []AppAction{acts[i]}
		}
	}
	if len(spec.DataSources)+len(spec.Actions) == 0 {
		return "", fmt.Errorf("%s is not listed in %s/app.json's data_sources or actions: list it there ({\"name\", \"file\", \"capabilities\"}) so the run knows its name and grants", file, rel)
	}
	var sample []map[string]any
	if raw, ok := args["sample"].([]any); ok {
		for _, r := range raw {
			if mm, ok := r.(map[string]any); ok {
				sample = append(sample, mm)
			}
		}
	}
	report, _, _, fail := t.runScriptChecks(spec, appScriptRun{includeActions: true, sample: sample, params: mapArg(args["params"]), preview: testOutputPreview, scriptsOnly: true})
	verdict := "It ran clean."
	if fail > 0 {
		verdict = "Fix the file (workspace edit) and run it again."
	}
	return fmt.Sprintf("Ran %s from %s/ (not published).\n\n%s\n%s", file, rel, strings.TrimSpace(report), verdict), nil
}

// saveAppScreenshot writes a page check's screenshot where the author can
// look at it: into the app's folder when there is one, else the workspace.
// "" when there is no screenshot or nowhere to put it.
func (t *chatTurn) saveAppScreenshot(slug string, shot []byte) string {
	if len(shot) == 0 {
		return ""
	}
	ws, _ := t.turnWorkspace()
	if ws == "" {
		return ""
	}
	rel := slug + "-preview.jpg"
	if st, err := os.Stat(filepath.Join(ws, slug+".app")); err == nil && st.IsDir() {
		rel = slug + ".app/" + appScreenshotFile
	}
	p, err := ResolveWorkspacePath(ws, rel)
	if err != nil || safefile.MkdirAllIn(ws, filepath.Dir(p), 0o755) != nil || safefile.WriteFileIn(ws, p, shot, 0o644) != nil {
		return ""
	}
	return rel
}

// appFolderBaseFile records, in a folder, which state of the live app the
// folder holds: written on checkout and on each publish.
//
// A folder and the live app are two copies of one app. A build published
// its folder, then made four fixes to the live page with patch_html; the
// folder never had them, and its next publish would have undone all four
// without a word. With this, a publish over live changes is refused, and a
// live edit of an app whose folder is current is sent to the folder.
const appFolderBaseFile = ".live"

// appLiveFingerprint is a digest of what an app is, as stored: what a folder
// holds and a publish writes. What changes on its own (verify state, samples)
// is left out, so a verify does not read as an edit.
func appLiveFingerprint(spec AppSpec) string {
	parts := []any{spec.Name, spec.Desc, spec.Notes, spec.RecordKey, spec.AgentID, spec.PipelineID,
		spec.FullWidth, spec.AskDailyUSD, spec.AskUserDailyUSD, spec.SharedCollections, spec.Settings,
		spec.Sections, spec.DataSources, spec.Actions, spec.Libraries}
	// Appended only when set: a field added to the list would change every
	// existing app's digest, and every folder would read as edited live.
	if spec.Narrow {
		parts = append(parts, "narrow")
	}
	b, _ := json.Marshal(parts)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// appFolderStale says why publishing this folder would undo changes made to
// the live app outside it, or nil when the folder holds the live app as it
// is (it was checked out from it, or last published to it).
func appFolderStale(abs, rel string, live AppSpec) error {
	base, err := safefile.ReadFileIn(abs, filepath.Join(abs, appFolderBaseFile))
	if err == nil && strings.TrimSpace(string(base)) == appLiveFingerprint(live) {
		return nil
	}
	what := "the live app was changed since this folder was checked out or last published"
	if err != nil {
		what = "this folder has no record of being checked out from the live app (it predates that record, or it was started new while an app of this name exists)"
	}
	if note := strings.TrimSpace(live.ChangeNote); note != "" {
		what += fmt.Sprintf("; the latest live change: %q", note)
	}
	return fmt.Errorf("NOT PUBLISHED: %s, and publishing %s/ would undo what is live and not in the folder. Either make those changes in the folder's files too and publish with overwrite_live=true, or take the live app back into the folder with app_def(action=\"checkout\", id=%q, overwrite=true) (that replaces the folder's files, so redo any change in them that is not live) and publish from there", what, rel, live.Slug)
}

// appFolderOwnsEdit refuses a live edit of an app whose folder holds it as it
// is: the change belongs in the folder, or the next publish undoes it.
func (t *chatTurn) appFolderOwnsEdit(args map[string]any) error {
	slug := slugify(firstNonEmptyStr(stringArg(args, "id"), stringArg(args, "slug")))
	if slug == "" {
		return nil
	}
	live, _, ok := t.appForTurn(slug)
	if !ok {
		return nil
	}
	ws, _ := t.turnWorkspace()
	if ws == "" {
		return nil
	}
	rel := slug + ".app"
	abs, err := ResolveWorkspacePath(ws, rel)
	if err != nil || appFolderStale(abs, rel, live) != nil {
		return nil
	}
	return fmt.Errorf("NOT CHANGED: app %q is built in %s/, which holds it as it is live: make this change in the folder's files (workspace edit on %s/page.html, data/, actions/, lib/, app.json) and app_def(action=\"publish\", dir=%q). An edit made here would be undone by the next publish of the folder", slug, rel, rel, rel)
}

// appNotesStarter is the line a new folder's NOTES.md starts with.
const appNotesStarter = "Plan: what a complete version of this app includes beyond the request, and anything left out and why."

// appNotesNote asks for the notes a publish should have left, or "". The
// notes are the app's memory, for whoever changes it next (and, packed into a
// bundle, for whoever it is handed to): a placeholder tells them nothing, and
// a fix that changed the code and not the notes loses its cause. A prompt,
// not a refusal: what the notes say is the author's call.
func appNotesNote(prev *AppSpec, saved AppSpec, rel string) string {
	notes := strings.TrimSpace(saved.Notes)
	if appNotesIsStarter(notes, saved.Name) {
		return fmt.Sprintf("NOTES: %s/NOTES.md is still the starter. Write what this app is, the choices you made and why, and what you left out, then publish again: it is what the next person to change it (or anyone the app is packed for) starts from.", rel)
	}
	// What changed is the revision's note, not the notes. Asking for it in
	// NOTES.md on every code change ("add what you changed, then publish
	// again") grew the notes into a changelog until the cap refused a publish,
	// and Builder spent rounds trimming a log the revisions already keep.
	if prev != nil && strings.TrimSpace(prev.Notes) == notes && appCodeFingerprint(*prev) != appCodeFingerprint(saved) && strings.TrimSpace(saved.ChangeNote) == "" {
		return fmt.Sprintf("NOTE: this publish had no note= saying what changed. Nothing to redo now: pass note=\"what changed and why\" on the next publish, which the revision history keeps. %s/NOTES.md is the standing summary, so change it only when a decision or an open item changes.", rel)
	}
	return ""
}

// appNotesIsStarter reports notes that say nothing yet: none, or the starter
// line under the app's name.
func appNotesIsStarter(notes, name string) bool {
	notes = strings.TrimSpace(notes)
	return notes == "" || strings.Contains(notes, appNotesStarter) && len(notes) < len(appNotesStarter)+len(name)+16
}

// appCodeFingerprint is a digest of what an app does, notes left out.
func appCodeFingerprint(spec AppSpec) string {
	b, _ := json.Marshal([]any{spec.Sections, spec.DataSources, spec.Actions, spec.Libraries, spec.Settings, spec.SharedCollections})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// folderMemory is what app.json says of an app's memory (app_memory.go):
// "on", or nothing for an app that keeps none. An app not saved since memory
// was the app's (Memory "") is written "on", which is what its first change
// makes it, so its folder installs as what it will be.
func folderMemory(spec AppSpec) string {
	if spec.Memory == "off" {
		return ""
	}
	return "on"
}

// appGlobalTable is one of an app's global tables in its app.json: rows every
// user of the app reads (docs/design/app-database.md), written by its actions
// and, with write "page", by its page.
type appGlobalTable struct {
	Table string `json:"table"`
	Write string `json:"write,omitempty"`
}

// folderGlobal is an app's shared collections as its app.json writes them:
// each one a table name can be under global, with write "page" where the page
// writes it; any other (an older app's name with a hyphen) under
// shared_collections, as it was.
func folderGlobal(spec AppSpec) (legacy []string, global []appGlobalTable) {
	page := map[string]bool{}
	for _, n := range spec.GlobalPageWrite {
		page[n] = true
	}
	for _, n := range spec.SharedCollections {
		if !appscript.ValidTableName(n) {
			legacy = append(legacy, n)
			continue
		}
		g := appGlobalTable{Table: n}
		if page[n] {
			g.Write = "page"
		}
		global = append(global, g)
	}
	return legacy, global
}
