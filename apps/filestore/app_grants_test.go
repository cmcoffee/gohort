package filestore

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appstores"
	"github.com/cmcoffee/snugforge/kvlite"
)

// An app granted Intake (write, commands) and Analysis (pull): the grants
// resolve to folders and rights, a two-phase command gives its challenge and
// then takes the response, a pull lands, and anything not granted is refused
// with what would allow it.
func TestAnAppUsesOnlyWhatItsStoresGrant(t *testing.T) {
	app, intake, analysis := pullFixture(t)
	// A two-phase extractor: no response, it prints the challenge; with one,
	// it writes prepared/ beside the dump.
	bin := filepath.Join(t.TempDir(), "extract.sh")
	os.WriteFile(bin, []byte("#!/bin/sh\nif [ -z \"$2\" ]; then echo 'CHALLENGE 4711'; exit 0; fi\nmkdir -p \"$1/prepared\" && echo \"opened with $2\" > \"$1/prepared/dump.txt\"\n"), 0o755)
	if _, err := SaveStoreCommand(app.DB, StoreCommand{Slug: intake.Slug, Name: "extract", Label: "Extract", Command: bin, TwoPhase: true}); err != nil {
		t.Fatal(err)
	}
	intake.AppGrants = []AppGrant{{App: "alice/kwprep", Write: true, Commands: true}}
	analysis.AppGrants = []AppGrant{{App: "alice/kwprep", Pull: true}}
	SaveStore(app.DB, intake)
	SaveStore(app.DB, analysis)
	host := storeHost{app}

	grants := host.GrantsFor(appstores.App{Owner: "alice", Slug: "kwprep"})
	if len(grants) != 2 {
		t.Fatalf("grants: %+v", grants)
	}
	for _, g := range grants {
		if g.Store == intake.Slug && (!g.Write || !g.Commands || g.Pull || g.Path != intake.Path) {
			t.Errorf("Intake grant: %+v", g)
		}
		if g.Store == analysis.Slug && (g.Write || !g.Pull || !g.Read) {
			t.Errorf("Analysis grant: %+v", g)
		}
	}
	if len(host.GrantsFor(appstores.App{Owner: "alice", Slug: "other"})) != 0 || len(host.GrantsFor(appstores.App{Owner: "bob", Slug: "kwprep"})) != 0 {
		t.Error("another app, or another owner's app of that name, got the grants")
	}

	ctx := context.Background()
	challenge, err := host.RunCommand(ctx, appstores.App{Owner: "alice", Slug: "kwprep"}, intake.Slug, "CASE-2", "extract", "")
	if err != nil || !strings.Contains(challenge, "CHALLENGE 4711") {
		t.Fatalf("first phase: %q %v", challenge, err)
	}
	if _, err := host.RunCommand(ctx, appstores.App{Owner: "alice", Slug: "kwprep"}, intake.Slug, "CASE-2", "extract", "s3cret"); err != nil {
		t.Fatalf("second phase: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(intake.Path, "CASE-2", "prepared", "dump.txt")); !strings.Contains(string(b), "opened with s3cret") {
		t.Errorf("the response did not reach the command: %q", b)
	}
	out, err := host.Pull(ctx, appstores.App{Owner: "alice", Slug: "kwprep"}, analysis.Slug, "CASE-2", false)
	if err != nil || !strings.Contains(out, "Copied CASE-2") {
		t.Fatalf("pull: %q %v", out, err)
	}

	for name, call := range map[string]func() error{
		"a command on a store granted no commands": func() error {
			_, err := host.RunCommand(ctx, appstores.App{Owner: "alice", Slug: "kwprep"}, analysis.Slug, "CASE-2", "extract", "")
			return err
		},
		"a pull into a store granted no pulls": func() error {
			_, err := host.Pull(ctx, appstores.App{Owner: "alice", Slug: "kwprep"}, intake.Slug, "CASE-1", false)
			return err
		},
		"an app with no grant": func() error {
			_, err := host.RunCommand(ctx, appstores.App{Owner: "alice", Slug: "other"}, intake.Slug, "CASE-2", "extract", "")
			return err
		},
		"a folder that is a path out": func() error {
			_, err := host.RunCommand(ctx, appstores.App{Owner: "alice", Slug: "kwprep"}, intake.Slug, "../../etc", "extract", "")
			return err
		},
		"a response that is an option": func() error {
			_, err := host.RunCommand(ctx, appstores.App{Owner: "alice", Slug: "kwprep"}, intake.Slug, "CASE-2", "extract", "--output=/x")
			return err
		},
	} {
		if err := call(); err == nil {
			t.Errorf("%s was allowed", name)
		}
	}
}

// The admin grants, lists and removes an app on a store's page; the store's
// settings form never carries the grants, so saving it cannot erase them.
func TestAnAdminGrantsAnAppOnTheStoresPage(t *testing.T) {
	app, intake, _ := pullFixture(t)
	prevAuth := AuthDB
	authDB := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(authDB, "admin-a", "pw-admin-123", true)
	AuthDB = func() Database { return authDB }
	t.Cleanup(func() { AuthDB = prevAuth })
	token := AuthCreateSession(authDB, "admin-a")
	do := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: token})
		w := httptest.NewRecorder()
		if strings.Contains(path, "app-grants") {
			routed(app)(w, r)
		} else {
			routed(app)(w, r)
		}
		return w
	}
	if w := do(http.MethodPost, "/filestore/api/app-grants?slug="+intake.Slug, `{"app":"alice/kwprep","write":true,"commands":true}`); w.Code != http.StatusOK {
		t.Fatalf("grant: %d %s", w.Code, w.Body.String())
	}
	if w := do(http.MethodGet, "/filestore/api/app-grants?slug="+intake.Slug, ""); !strings.Contains(w.Body.String(), "read, write, run commands") {
		t.Errorf("list: %s", w.Body.String())
	}
	if w := do(http.MethodGet, "/filestore/api/stores?slug="+intake.Slug+"&view=form", ""); strings.Contains(w.Body.String(), "app_grants") {
		t.Errorf("the settings form carries the grants: %s", w.Body.String())
	}
	do(http.MethodPost, "/filestore/api/stores?slug="+intake.Slug, `{"name":"Intake renamed"}`)
	if st, _ := LoadStore(app.DB, intake.Slug); len(st.AppGrants) != 1 || st.Name != "Intake renamed" {
		t.Errorf("saving the settings dropped the grant: %+v", st)
	}
	do(http.MethodDelete, "/filestore/api/app-grants?slug="+intake.Slug+"&app=alice/kwprep", "")
	if st, _ := LoadStore(app.DB, intake.Slug); len(st.AppGrants) != 0 {
		t.Errorf("the grant was not removed: %+v", st.AppGrants)
	}
	var _ appstores.Host = storeHost{}
}

// An app's author sees every store with its commands and the admin's guide
// to each, where it pulls from, and, for an app, what that app is granted.
func TestAnAppsAuthorSeesTheStoresAndTheirCommands(t *testing.T) {
	app, intake, analysis := pullFixture(t)
	SaveStoreCommand(app.DB, StoreCommand{Slug: intake.Slug, Name: "extract", Label: "Extract", Command: "/opt/bin/extract",
		TwoPhase: true, InputLabel: "Response", Guide: "Support answers the signature."})
	intake.AppGrants = []AppGrant{{App: "alice/kwprep", Write: true, Commands: true}}
	SaveStore(app.DB, intake)
	var cat appstores.Catalog = storeHost{app}

	byStore := map[string]appstores.StoreInfo{}
	for _, s := range cat.Stores("alice", "kwprep") {
		byStore[s.Store] = s
	}
	in, an := byStore[intake.Slug], byStore[analysis.Slug]
	if len(in.Commands) != 1 || in.Commands[0].Name != "extract" || !in.Commands[0].TwoPhase || in.Commands[0].Guide != "Support answers the signature." {
		t.Errorf("Intake's commands: %+v", in.Commands)
	}
	if in.Granted == nil || !in.Granted.Write || !in.Granted.Commands || in.Granted.Pull {
		t.Errorf("Intake's grant: %+v", in.Granted)
	}
	if an.Granted != nil || an.PullsFrom != intake.Slug || an.PullPart != "prepared" {
		t.Errorf("Analysis: %+v", an)
	}
	for _, s := range cat.Stores("alice", "") {
		if s.Granted != nil {
			t.Errorf("no app named, yet %s shows a grant", s.Store)
		}
	}
}

// Each app grant on a store names who reaches the store through the app: its
// owner, and whoever the app is shared with.
func TestAStoresAppGrantNamesWhoReachesItThroughTheApp(t *testing.T) {
	authDB := &DBase{Store: kvlite.MemStore()}
	prevAuth, prevRoot := AuthDB, RootDB
	AuthDB = func() Database { return authDB }
	RootDB = authDB
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot })
	SaveAppSpec(AppSpec{Owner: "alice", Slug: "solo", Name: "Solo", RecordKey: "id"})
	SaveAppSpec(AppSpec{Owner: "alice", Slug: "wide", Name: "Wide", RecordKey: "id", Shared: true, SharedWith: []string{"bob", "alice"}, Maintainers: []string{"mia"}})
	for key, want := range map[string]string{
		"alice/solo": "alice only",
		"alice/wide": "alice, and Everyone, bob, mia",
		"alice/gone": "nobody: the app no longer exists",
	} {
		if got := appAudience(key); got != want {
			t.Errorf("%s: %q, want %q", key, got, want)
		}
	}
}

// An app may ask how full a store it was granted is, on a read-only grant
// too, and gets the figures a write into it is checked against; an app with
// no grant on the store is refused.
func TestAnAppAsksHowFullAStoreItWasGranted(t *testing.T) {
	withTunables(t, nil) // a 1 GB floor, so the test disk does not decide what is left
	var _ appstores.SpaceReader = storeHost{}
	app, intake, _ := pullFixture(t)
	intake.MaxGB = 1
	intake.AppGrants = []AppGrant{{App: "alice/kwprep"}}
	SaveStore(app.DB, intake)
	pretendUsage(t, intake, 900<<20)
	host := storeHost{app}

	sp, err := host.Space(appstores.App{Owner: "alice", Slug: "kwprep"}, intake.Slug)
	if err != nil {
		t.Fatalf("a granted store: %v", err)
	}
	if sp.Used != 900<<20 || sp.Cap != 1<<30 || sp.Left != 124<<20 {
		t.Errorf("space = %+v, want 900 MB used of a 1 GB cap with 124 MB left", sp)
	}
	// With no cap, what is left is the disk's free space above its floor.
	intake.MaxGB = 0
	SaveStore(app.DB, intake)
	sp, err = host.Space(appstores.App{Owner: "alice", Slug: "kwprep"}, intake.Slug)
	if err != nil || sp.Cap != 0 || sp.Left <= 0 {
		t.Errorf("a store with no cap: %+v %v, want cap 0 and the disk's room left", sp, err)
	}
	if _, err := host.Space(appstores.App{Owner: "alice", Slug: "other"}, intake.Slug); err == nil || !strings.Contains(err.Error(), "no grant") {
		t.Errorf("an app with no grant was answered: %v", err)
	}
}

// A grant is filed under the app's owner and name, so it follows the app:
// moved to another account, its grants are the new owner's, replacing any
// left at that name, and the old name keeps none; deleted, it takes its
// grants with it, so the next app given its name starts with none. Other
// apps' grants are left alone.
func TestAnAppsGrantsFollowItAndGoWithIt(t *testing.T) {
	app, intake, analysis := pullFixture(t)
	prevProvider := appstores.Provider
	appstores.Provider = storeHost{app}
	t.Cleanup(func() { appstores.Provider = prevProvider })
	intake.AppGrants = []AppGrant{{App: "alice/tally", Write: true}, {App: "root/tally", Commands: true}, {App: "bob/other"}}
	analysis.AppGrants = []AppGrant{{App: "alice/tally", Pull: true}}
	SaveStore(app.DB, intake)
	SaveStore(app.DB, analysis)
	host := storeHost{app}
	of := func(owner, slug string) map[string]appstores.Grant {
		out := map[string]appstores.Grant{}
		for _, g := range host.GrantsFor(appstores.App{Owner: owner, Slug: slug}) {
			out[g.Store] = g
		}
		return out
	}

	var mover appstores.GrantMover = host
	mover.MoveGrants(appstores.App{Owner: "alice", Slug: "tally"}, appstores.App{Owner: "root", Slug: "tally"})
	got := of("root", "tally")
	if g := got[intake.Slug]; len(got) != 2 || !g.Write || g.Commands || !got[analysis.Slug].Pull {
		t.Errorf("the moved app's grants, the stale one replaced: %+v", got)
	}
	if left := of("alice", "tally"); len(left) != 0 {
		t.Errorf("the old name kept grants: %+v", left)
	}
	if len(of("bob", "other")) != 1 {
		t.Error("moving one app took another's grant")
	}

	DeleteAppSpec("bob", "other")
	if left := of("bob", "other"); len(left) != 0 {
		t.Errorf("a deleted app's grant stayed for the next app of its name: %+v", left)
	}
	if len(of("root", "tally")) != 2 {
		t.Error("deleting one app took another's grants")
	}
}
