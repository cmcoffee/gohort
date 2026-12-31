package anvil

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core/outbound"
)

// What names a project is what its searches are checked for: its name, its
// app, its repository, a host that is not a public forge, a directory's
// folder. And the agent is told, since nothing else says the work is private.
func TestAProjectsNamesAreKeptOutOfItsSearches(t *testing.T) {
	cases := []struct {
		p    Project
		want []string
		not  []string
	}{
		{Project{Name: "Kestrel", Kind: KindClone, RepoURL: "https://github.com/acme/kestrel-control.git"},
			[]string{"Kestrel", "acme/kestrel-control", "kestrel-control"}, []string{"github.com"}},
		{Project{Name: "Ops", Kind: KindClone, RepoURL: "git@git.acme.example:infra/osprey.git", PushURL: "https://code.acme.example/infra/osprey-pub"},
			[]string{"infra/osprey", "osprey", "git.acme.example", "osprey-pub", "code.acme.example"}, nil},
		{Project{Name: "Tool", Kind: KindClone, Source: sourceApp, AppSlug: "harrier-intake"},
			[]string{"harrier-intake"}, nil},
		{Project{Name: "Live", Kind: KindRoot, Root: "/srv/merlin-gateway/"},
			[]string{"merlin-gateway"}, nil},
	}
	for _, c := range cases {
		got := searchPrivateTerms(c.p)
		for _, w := range c.want {
			if !slices.Contains(got, w) {
				t.Errorf("%s: terms %q lack %q", c.p.Name, got, w)
			}
		}
		for _, n := range c.not {
			if slices.Contains(got, n) {
				t.Errorf("%s: terms %q name the public forge %q", c.p.Name, got, n)
			}
		}
	}
	// End to end with the check the search makes.
	terms := searchPrivateTerms(cases[0].p)
	if outbound.Leak("kestrel-control reconcile loop", terms) == "" || outbound.Leak("kubernetes reconcile loop", terms) != "" {
		t.Error("the project's names and the general concept are not told apart")
	}
	T := &Anvil{}
	if text := T.projectContext(cases[0].p, t.TempDir()); !strings.Contains(text, "never this project's own names") {
		t.Error("the agent is not told to keep the project's names out of its searches")
	}
}

// An app project's agent is told what window.app offers, and that the page's
// localStorage already follows the person: one run searched the web for the
// page API, guessed app.records.get, and rebuilt per-person storage the page
// already had.
func TestAnAppProjectIsToldWhatItsPageCanCall(t *testing.T) {
	T := &Anvil{}
	text := T.projectContext(Project{Name: "Tool", Kind: KindClone, Source: sourceApp, AppSlug: "harrier-intake"}, t.TempDir())
	for _, want := range []string{"app.records.list(query)", "app.records.count(where)", "app.records.remove(id)", "a fresh run", `app.database.user.set("prefs"`} {
		if !strings.Contains(text, want) {
			t.Errorf("the app project's context lacks %q", want)
		}
	}
	if strings.Contains(text, "app.state") {
		t.Error("the app project's context still teaches app.state, which is retired")
	}
	if text := T.projectContext(Project{Name: "Repo", Kind: KindClone, RepoURL: "https://example.com/r.git"}, t.TempDir()); strings.Contains(text, "window.app") {
		t.Error("a repository that is not an app was told about window.app")
	}
}

// app_checks is slow (page checks drive a browser), and "run them after a
// change" read as after each one: a turn ran them four times on work not
// yet done. An app project is told to run them once, when the work is done,
// and with Install on every save not at all, since the install as the turn
// ends runs them. try_page is the look while it works.
func TestAnAppProjectRunsItsChecksOnceTheWorkIsDone(t *testing.T) {
	T := &Anvil{}
	p := Project{Name: "Tool", Kind: KindClone, Source: sourceApp, AppSlug: "tool"}
	text := T.projectContext(p, t.TempDir())
	if !strings.Contains(text, "finish the change first, then run app_checks once before you say the work is done") || !strings.Contains(text, "try_page") {
		t.Errorf("not told to run the checks once the work is done:\n%s", text)
	}
	if strings.Contains(text, "app_checks after a change") || strings.Contains(text, "Do not run app_checks") {
		t.Error("told to run the checks after each change, or not at all, with no install on save")
	}
	p.InstallOnSave = true
	text = T.projectContext(p, t.TempDir())
	if !strings.Contains(text, "Do not run app_checks: the install as your turn ends runs them") || strings.Contains(text, "run app_checks once") {
		t.Errorf("with Install on every save, still told to run the checks:\n%s", text)
	}
	if d := (&toolCtx{project: p}).appChecksTool().Tool.Description; !strings.Contains(d, "run it once your change is complete") || strings.Contains(d, "Run it after a change") {
		t.Errorf("app_checks' description does not say when: %q", d)
	}
}

// An empty project asked for an app is told what an app most likely means
// here and how to start one; a project with files, or one already holding
// an app's folder, is not.
func TestAnEmptyProjectIsToldAppsAreGohortApps(t *testing.T) {
	T := &Anvil{}
	empty := t.TempDir()
	os.MkdirAll(filepath.Join(empty, ".git"), 0o755)
	p := Project{Name: "Call Center", Kind: KindClone, Source: sourceNew}
	if text := T.projectContext(p, empty); !strings.Contains(text, "build a gohort app") || !strings.Contains(text, "A light app is the page alone") || !strings.Contains(text, "A full app adds data sources") {
		t.Errorf("an empty project is not told about gohort apps:\n%s", text)
	}
	withCode := t.TempDir()
	os.WriteFile(filepath.Join(withCode, "main.go"), []byte("package main\n"), 0o644)
	if text := T.projectContext(p, withCode); strings.Contains(text, "A light app is the page alone") {
		t.Error("a project with code in it was told an app means a gohort app")
	}
	app := t.TempDir()
	os.WriteFile(filepath.Join(app, "app.json"), []byte(`{"name":"x"}`), 0o644)
	if text := T.projectContext(p, app); strings.Contains(text, "A light app is the page alone") {
		t.Error("a project holding an app's folder got the empty project's note")
	}
}
