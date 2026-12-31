package anvil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/apps/orchestrate"
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appcheck"
)

// An app project works in the app's own history: opening the app clones it;
// a change Builder saved and committed since is taken into the work before
// an install, the two merged when they touch different lines, and the
// install's commit is the one the checkout then stands on. Where both change
// the same line, the install stops on the conflict instead of being refused
// as a folder gone stale.
func TestAnAppProjectWorksInTheAppsHistory(t *testing.T) {
	T, serve := appProjectWorld(t)
	id := openWx(t, serve)
	var p Project
	UserDB(T.DB, "alice").Get(projectTable, id, &p)
	base, _ := p.baseDir()
	git := func(args ...string) string {
		out, _ := runGit(base, args...)
		return strings.TrimSpace(out)
	}
	if !strings.Contains(git("log", "--format=%s"), "history") {
		t.Fatalf("the checkout is not the app's history: %q", git("log", "--format=%s"))
	}
	if st := git("status", "--porcelain"); st != "" {
		t.Errorf("a fresh checkout has changes: %q", st)
	}

	// Builder changes the data source and commits it, while Anvil changes
	// the page.
	live, _ := LoadAppSpec("alice", "wx")
	live.DataSources[0].Script = "print('{\"t\": 7}')"
	live.ChangeNote = "Report seven"
	SaveAppSpecBy(live, "update", "alice", "Builder")
	if done, err := orchestrate.CommitAppHistory("alice", "wx", "alice", "Builder", "Report seven"); err != nil || !done {
		t.Fatalf("Builder's commit: %v %v", done, err)
	}
	page := filepath.Join(base, "page.html")
	orig, _ := os.ReadFile(page)
	os.WriteFile(page, []byte(strings.Replace(string(orig), "<h1>Wx</h1>", "<h1>Weather</h1>", 1)), 0o644)

	if w := installWait(t, serve, "alice", "/api/project/"+id+"/install"); w.Code != 200 {
		t.Fatalf("install over Builder's change: %d %s", w.Code, w.Body.String())
	}
	now, _ := LoadAppSpec("alice", "wx")
	if now.DataSources[0].Script != "print('{\"t\": 7}')" || !strings.Contains(pageHTML(now), "Weather</h1>") {
		t.Errorf("the live app does not hold both changes: %q, %s", now.DataSources[0].Script, pageHTML(now))
	}
	if git("log", "--format=%s") == "" || !strings.Contains(git("log", "--format=%an %s"), "alice Report seven") {
		t.Errorf("Builder's commit is not in the checkout's history:\n%s", git("log", "--format=%an %s"))
	}
	if st := git("status", "--porcelain"); st != "" {
		t.Errorf("the checkout is not on the install's commit: %q", st)
	}

	// Both change the same line: the install stops on the conflict.
	live, _ = LoadAppSpec("alice", "wx")
	live.Sections = withPageHTML(live, strings.Replace(pageHTML(live), "Weather</h1>", "Forecast</h1>", 1))
	SaveAppSpecBy(live, "update", "alice", "Builder")
	orchestrate.CommitAppHistory("alice", "wx", "alice", "Builder", "Call it Forecast")
	cur, _ := os.ReadFile(page)
	os.WriteFile(page, []byte(strings.Replace(string(cur), "Weather</h1>", "Outlook</h1>", 1)), 0o644)
	w := installWait(t, serve, "alice", "/api/project/"+id+"/install")
	if w.Code != 409 || !strings.Contains(w.Body.String(), "overlap in page.html") {
		t.Fatalf("an overlapping install: %d %s", w.Code, w.Body.String())
	}
	if after, _ := LoadAppSpec("alice", "wx"); !strings.Contains(pageHTML(after), "Forecast</h1>") {
		t.Error("a conflicting install changed the live app")
	}
	if b, _ := os.ReadFile(page); !strings.Contains(string(b), "<<<<<<<") {
		t.Error("the conflict is not marked in the file")
	}
}

// pageHTML is the app's first html section's markup, and withPageHTML its
// sections with that markup replaced.
func pageHTML(s AppSpec) string {
	var secs []map[string]any
	json.Unmarshal(s.Sections, &secs)
	if len(secs) == 0 {
		return ""
	}
	h, _ := secs[0]["html"].(string)
	return h
}

func withPageHTML(s AppSpec, html string) json.RawMessage {
	var secs []map[string]any
	json.Unmarshal(s.Sections, &secs)
	secs[0]["html"] = html
	b, _ := json.Marshal(secs)
	return b
}

// An install leaves the checkout on the install's commit with nothing
// changed: the history writes the app's files in its own form (NOTES.md
// trimmed, checks.json as the app holds it), and a file that says the same
// thing as that commit takes its form. One that says more keeps showing as
// changed.
func TestAnInstallLeavesTheCheckoutClean(t *testing.T) {
	T, serve := appProjectWorld(t)
	id := openWx(t, serve)
	var p Project
	UserDB(T.DB, "alice").Get(projectTable, id, &p)
	base, _ := p.baseDir()
	os.WriteFile(filepath.Join(base, "NOTES.md"), []byte("Shows the weather.\n\nAsk for a city first.\n"), 0o644)
	if w := installWait(t, serve, "alice", "/api/project/"+id+"/install"); w.Code != 200 {
		t.Fatalf("install: %d %s", w.Code, w.Body.String())
	}
	if st, _ := runGit(base, "status", "--porcelain"); strings.TrimSpace(st) != "" {
		t.Errorf("the install left changes: %q", st)
	}
	if live, _ := LoadAppSpec("alice", "wx"); !strings.Contains(live.Notes, "Ask for a city first.") {
		t.Errorf("the notes were not installed: %q", live.Notes)
	}
}

// checks.json as an assistant wrote it (its key order, an empty field, a
// plain >) says the same as the app's history writes it, and takes that
// form; one with a field the app does not keep says more, and is left.
func TestACheckoutTakesTheInstalledFormOnlyWhereItSaysTheSame(t *testing.T) {
	base := t.TempDir()
	initRepo(t, base)
	checks := []appcheck.Check{{Name: "a > b", Script: "now", Expect: []appcheck.Expect{{Path: "t", Equals: 5.0}}}}
	b, _ := json.MarshalIndent(checks, "", "  ")
	os.WriteFile(filepath.Join(base, "checks.json"), append(b, '\n'), 0o644)
	os.WriteFile(filepath.Join(base, "other.json"), []byte(`{"name": "x"}`), 0o644)
	os.WriteFile(filepath.Join(base, "NOTES.md"), []byte("Notes"), 0o644)
	commitAll(t, base, "installed")
	installed, _ := os.ReadFile(filepath.Join(base, "checks.json"))
	if !strings.Contains(string(installed), `\u003e`) {
		t.Fatalf("the history's form escapes >, which is what this case is about: %s", installed)
	}

	os.WriteFile(filepath.Join(base, "checks.json"), []byte(`[{"script":"now","name":"a > b","records":[],"expect":[{"equals":5,"path":"t"}]}]`), 0o644)
	os.WriteFile(filepath.Join(base, "other.json"), []byte(`{"name": "x", "kept_by_nothing": true}`), 0o644)
	os.WriteFile(filepath.Join(base, "NOTES.md"), []byte("Notes\n"), 0o644)
	takeCommittedForm(context.Background(), base)
	if st, _ := runGit(base, "status", "--porcelain"); strings.TrimSpace(st) != "M other.json" {
		t.Errorf("want only the file that says more left changed: %q", st)
	}
}
