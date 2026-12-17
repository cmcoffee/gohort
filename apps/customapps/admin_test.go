package customapps

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appadmin"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A control that has nothing to say must be ABSENT, not empty. A present
// control that moves nothing is the failure this surface exists to avoid.
func TestControlsThatDoNotApplyAreAbsent(t *testing.T) {
	appadmin.Register(appadmin.Control{
		Key: "test.only_public", Group: "Exposure",
		Render: func(spec appadmin.App) ui.Component {
			if spec.PublicToken == "" {
				return nil
			}
			return ui.Toolbar{}
		},
	})
	appadmin.Register(appadmin.Control{
		Key: "test.always", Group: "Access",
		Render: func(spec appadmin.App) ui.Component { return ui.Toolbar{} },
	})

	private := appadmin.For(appadmin.App{Slug: "a"})
	public := appadmin.For(appadmin.App{Slug: "a", PublicToken: "tok"})
	if len(public) != len(private)+1 {
		t.Errorf("a published app should gain exactly the public control: %d vs %d", len(public), len(private))
	}
}

// Last registration wins, the way a tunable does, so a key is defined once.
func TestARepeatedControlKeyReplaces(t *testing.T) {
	before := len(appadmin.For(appadmin.App{Slug: "x"}))
	c := appadmin.Control{Key: "test.dup", Group: "Access",
		Render: func(spec appadmin.App) ui.Component { return ui.Toolbar{} }}
	appadmin.Register(c)
	mid := len(appadmin.For(appadmin.App{Slug: "x"}))
	appadmin.Register(c)
	after := len(appadmin.For(appadmin.App{Slug: "x"}))
	if mid != before+1 || after != mid {
		t.Errorf("counts %d → %d → %d; a repeated key must replace, not append", before, mid, after)
	}
}

// The allowlist is additive: unset means what sharing has always meant, so
// this could be added to a running deployment without locking anybody out.
func TestAnUnsetAllowlistIsEverySignedInUser(t *testing.T) {
	if !appadmin.UserMayReach(nil, "owner", "slug", "anybody") {
		t.Error("an app with no allowlist must stay open to every signed-in user")
	}
	if appadmin.UserMayReach(nil, "owner", "slug", "") {
		t.Error("an anonymous request must never pass the reach check")
	}
}

// The tier dials are DERIVED from the stored definition when the pane renders,
// never registered when it was saved. That is what makes them survive a restart
// — and what makes a renamed stage lose its dial rather than keep one that
// applies to a stage no longer there.
func TestTierDialsOnlyExistForAnAppWithAPipeline(t *testing.T) {
	RegisterCustomAppTierControl("/custom/_admin")
	// No binding: no dial. A cost control on an app with no stages is a dial
	// for nothing, which is exactly what Render returning nil is for.
	for _, c := range appadmin.For(appadmin.App{Slug: "a", Owner: "u"}) {
		if _, isForm := c.(ui.FormPanel); isForm {
			t.Error("an app with no pipeline rendered a tier form")
		}
	}
	// With a binding but no resolvable definition (no orchestrate in a unit
	// test), it must still decline rather than render an empty form.
	for _, c := range appadmin.For(appadmin.App{Slug: "a", Owner: "u", PipelineID: "nope"}) {
		if f, isForm := c.(ui.FormPanel); isForm && len(f.Fields) == 0 {
			t.Error("an unresolvable pipeline rendered a form with no fields")
		}
	}
}

// An app with nothing sandboxed has nothing to review, and the control has to
// be absent rather than an empty panel promising a look at nothing.
func TestReviewControlOnlyForAppsThatRunCode(t *testing.T) {
	RegisterCustomAppReviewControl("/custom/_admin")
	for _, c := range appadmin.For(appadmin.App{Slug: "plain", Owner: "u"}) {
		if b, _ := json.Marshal(c); strings.Contains(string(b), "/parts") || strings.Contains(string(b), "/review") {
			t.Error("an app with no scripts rendered the review panel")
		}
	}
}

// "none declared" is a statement about the DECLARATION, not about the reach:
// fetch is granted by default and the owner's credentials are auto-granted to
// app scripts, so an operator reading an empty list must not read it as inert.
func TestEmptyCapabilityListSaysWhatItActuallyMeans(t *testing.T) {
	if got := capsOrNone(nil); got != "none declared" {
		t.Errorf("capsOrNone(nil) = %q", got)
	}
	if got := capsOrNone([]string{"fetch", "log"}); got != "fetch, log" {
		t.Errorf("capsOrNone = %q", got)
	}
}

// A shared custom app becomes its own grantable path, so an admin can hand out
// one app from the Users picker instead of the whole surface.
func TestSharedAppsAreIndividuallyGrantable(t *testing.T) {
	app := &CustomApps{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })

	shared := AppSpec{Slug: "weather", Name: "Weather", Owner: "alice", RecordKey: "id", Shared: true}
	SaveAppSpec(shared)
	SaveAppSpec(AppSpec{Slug: "private-notes", Name: "Notes", Owner: "alice", RecordKey: "id"})
	SetSharedOwner(app.DB, sharedAppsIndex, "weather", "alice", true)

	got := app.ListGrantableApps()
	if len(got) != 1 {
		t.Fatalf("grantable apps = %+v, want just the shared one", got)
	}
	if got[0].Path != "/apps/weather" {
		t.Errorf("path = %q, want /apps/weather — the per-slug path the grant checks", got[0].Path)
	}
	// An unshared app in the picker would be a grant that admits nobody to
	// anything: it is its owner's alone whatever anyone is granted.
	for _, g := range got {
		if strings.Contains(g.Path, "private-notes") {
			t.Error("an unshared app was offered as grantable")
		}
	}
}

// The mount moved from /custom to /apps. Everything stored against the old
// path — a grant, a published link, an absolute self-reference inside a page —
// has to keep working, because none of it is ours to invalidate.
func TestTheLegacyMountIsStillHonoured(t *testing.T) {
	app := &CustomApps{}
	if app.WebPath() != "/apps" {
		t.Fatalf("WebPath = %q, want /apps", app.WebPath())
	}
	if customAppsLegacyPath != "/custom" {
		t.Fatalf("legacy path = %q — the redirect and the grant migration both read it", customAppsLegacyPath)
	}

	// The page-bytes half of this test went with the anonymous surface: the
	// /custom -> /apps rewrite lived only in publicPageBytes, so there is
	// nothing left that rewrites a page's own absolute self-references. What
	// still has to hold is the mount and the grant migration above, which are
	// what a stale bookmark and a stored grant actually go through.
}

// A tier dial is offered only for a stage kind that reads the override. The
// interpreter reads it for worker, synthesize, fanout and panel stages; an
// agent runs on its own model and the rest make no call of their own, so a
// dial on one would be a setting that silently does nothing.
func TestTierDialsOnlyForStagesThatReadATier(t *testing.T) {
	for kind, want := range map[PipelineStageKind]bool{
		StageWorker:     true,
		StageSynthesize: true,
		StageFanout:     true,
		StagePanel:      true,
		StageAgent:      false,
		StageLoop:       false,
		StageBranch:     false,
		StageTool:       false,
		StageMachine:    false,
	} {
		if got := stageTierHonoured(kind); got != want {
			t.Errorf("stageTierHonoured(%q) = %v, want %v", kind, got, want)
		}
	}
}

// Every owner's apps are rows in admin's list of apps, each with what the list
// says about it and, when it has controls, a page that holds them.
func TestEveryAuthoredAppIsARowInTheAdminList(t *testing.T) {
	prevRoot, prevAuth := RootDB, AuthDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	authDB := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return authDB }
	t.Cleanup(func() { RootDB, AuthDB = prevRoot, prevAuth })
	authDB.Set(AuthTable, "user:alice", AuthUser{Username: "alice", Admin: true})
	authDB.Set(AuthTable, "user:bob", AuthUser{Username: "bob"})
	SaveAppSpec(AppSpec{Slug: "weather", Name: "Weather", Desc: "the forecast", Owner: "bob", RecordKey: "id", Shared: true})
	SaveAppSpec(AppSpec{Slug: "notes", Name: "Notes", Owner: "alice", RecordKey: "id", Disabled: true})
	appadmin.Register(appadmin.Control{Key: "test.adminlist", Group: "Access",
		Render: func(app appadmin.App) ui.Component {
			if app.Slug != "weather" {
				return nil
			}
			return ui.Toolbar{}
		}})
	t.Cleanup(func() {
		appadmin.Register(appadmin.Control{Key: "test.adminlist", Group: "Access",
			Render: func(appadmin.App) ui.Component { return nil }})
	})

	app := &CustomApps{}
	r := httptest.NewRequest("GET", "/admin/apps", nil)
	if got := app.adminApps(r); got != nil {
		t.Fatalf("a request that is not an admin's got %d rows", len(got))
	}
	r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(authDB, "alice")})
	rows := app.adminApps(r)
	if len(rows) != 2 || rows[0].Key != "alice/notes" || rows[1].Key != "bob/weather" {
		t.Fatalf("rows by owner, keyed owner/slug: %+v", rows)
	}
	notes, weather := rows[0], rows[1]
	if weather.Name != "Weather" || weather.Owner != "bob" || weather.Desc != "the forecast" ||
		weather.Access != "shared" || weather.Disabled {
		t.Errorf("weather's row: %+v", weather)
	}
	if !notes.Disabled || notes.Access != "its owner only" {
		t.Errorf("notes' row: %+v", notes)
	}
	// Weather has a control, so a page holding it; notes may have others
	// registered by tests here, so only its agreement is checked.
	if weather.Page == nil || !strings.HasSuffix(weather.Settings, "control") && !strings.HasSuffix(weather.Settings, "controls") {
		t.Fatalf("weather has a control and no page: %+v", weather)
	}
	if secs := weather.Page(); len(secs) != 1 || secs[0].Title != "Operator Controls" {
		t.Errorf("weather's page: %+v", secs)
	} else if st, ok := secs[0].Body.(ui.Stack); !ok || len(st.Children) == 0 {
		t.Errorf("weather's controls are not on its page: %#v", secs[0].Body)
	}
	if (notes.Page == nil) != (notes.Settings == "") {
		t.Errorf("a page and its count should agree: %+v", notes)
	}
}

// An administrator's switch-off stops the app and what it owns, and is the
// administrator's to undo: the owner's Enable is refused, the owner's list
// offers no Enable, and switching back on lets it all run again.
func TestAnAdministratorsSwitchOffIsTheirsToUndo(t *testing.T) {
	T := sharingTestApp(t)
	auth := &DBase{Store: kvlite.MemStore()}
	saved := AuthDB
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = saved })
	AuthSetUser(auth, "alice", "pw", false)
	AuthSetUser(auth, "root", "pw", true)
	SaveAppSpec(AppSpec{Slug: "desk", Name: "Desk", Owner: "alice", RecordKey: "id"})
	h := routed(T)
	do := func(user, method, path string) (int, string) {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(auth, user)})
		w := httptest.NewRecorder()
		h(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := do("root", "POST", "/_admin/switch?owner=alice&slug=desk&on=false"); code != 200 {
		t.Fatalf("switch off: %d %s", code, body)
	}
	if why := AppOwnedStopped("alice", "desk", "agent", "Clerk"); !strings.Contains(why, "switched off") {
		t.Errorf("what the app owns still runs: %q", why)
	}
	if code, _ := do("alice", "POST", "/_app/enable?slug=desk"); code != http.StatusForbidden {
		t.Errorf("the owner switched an administrator's switch-off back on: %d", code)
	}
	if spec, _ := LoadAppSpec("alice", "desk"); !spec.Disabled {
		t.Fatal("the app is on after the owner's refused Enable")
	}
	if _, body := do("alice", "GET", "/_apps"); strings.Contains(body, `"disabled":"1"`) || !strings.Contains(body, "switched off by an administrator") {
		t.Errorf("the owner's list offers Enable or does not say who: %s", body)
	}
	if code, _ := do("root", "POST", "/_admin/switch?owner=alice&slug=desk&on=true"); code != 200 {
		t.Fatalf("switch back on: %d", code)
	}
	if why := AppOwnedStopped("alice", "desk", "agent", "Clerk"); why != "" {
		t.Errorf("switched back on, what it owns is still stopped: %q", why)
	}
}

// Admin's list of apps marks one that runs an agent or pipeline and does not
// hold its own tools yet: what is left of making apps self-contained.
func TestAdminsListMarksAnAppNotSelfContainedYet(t *testing.T) {
	spec := AppSpec{Slug: "desk", Name: "Desk", AgentID: "a-1"}
	if got := adminAccess(spec, "u"); !strings.Contains(got, "not self-contained yet") {
		t.Errorf("an app pointing at its owner's agent: %q", got)
	}
	spec.OwnTools = true
	if got := adminAccess(spec, "u"); strings.Contains(got, "self-contained") {
		t.Errorf("an app holding its own tools: %q", got)
	}
	if got := adminAccess(AppSpec{Slug: "plain", Name: "Plain"}, "u"); strings.Contains(got, "self-contained") {
		t.Errorf("an app with no agent or pipeline: %q", got)
	}
}
