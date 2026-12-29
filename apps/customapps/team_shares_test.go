package customapps

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/apps/orchestrate"
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/appadmin"
	"github.com/cmcoffee/gohort/core/appreach"
	"github.com/cmcoffee/gohort/core/appstores"
	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/gohort/core/promotion"
	"github.com/cmcoffee/gohort/tools/appscript"
	"github.com/cmcoffee/snugforge/kvlite"
)

// teamFixture is alice's app Tally shared with her team, which lets members
// share; bob on the team, granted another app and not My Apps; carol on no
// team; dave on the team with My Apps.
func teamFixture(t *testing.T) (*CustomApps, AppGroup) {
	t.Helper()
	T := sharingTestApp(t)
	auth := &DBase{Store: kvlite.MemStore()}
	savedAuth, savedAdmin := AuthDB, requestIsAdmin
	AuthDB = func() Database { return auth }
	requestIsAdmin = func(*http.Request) bool { return false }
	t.Cleanup(func() { AuthDB, requestIsAdmin = savedAuth, savedAdmin })
	team, _ := SaveAppGroup(auth, AppGroup{Name: "Desk", Apps: []string{"/scribe"}, Shareable: true})
	t.Cleanup(func() { DeleteAppGroup(auth, team.ID) }) // teams are cached past the test
	auth.Set(AuthTable, "user:alice", AuthUser{Username: "alice", Apps: []string{"/apps"}, Groups: []string{team.ID}})
	auth.Set(AuthTable, "user:bob", AuthUser{Username: "bob", Apps: []string{"/scribe"}, Groups: []string{team.ID}})
	auth.Set(AuthTable, "user:carol", AuthUser{Username: "carol", Apps: []string{"/scribe"}})
	auth.Set(AuthTable, "user:dave", AuthUser{Username: "dave", Apps: []string{"/apps"}, Groups: []string{team.ID}})
	SaveAppSpec(AppSpec{Slug: "tally", Name: "Tally", Desc: "Counts things.", Owner: "alice", SharedGroups: []string{team.ID}})
	SetSharedOwner(T.DB, sharedAppsIndex, "tally", "alice", true)
	return T, team
}

// signedIn is r carrying user's session.
func signedIn(r *http.Request, user string) *http.Request {
	r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(AuthDB(), user)})
	return r
}

// An app shared with a team opens to the team's members without a grant to
// My Apps: the team is the permission. Not to someone off the team, not
// while it is switched off, not once the team stops letting members share,
// and not once its owner leaves the team.
func TestATeamShareOpensWithoutMyApps(t *testing.T) {
	T, team := teamFixture(t)
	if w := as(t, T, "bob", httptest.NewRequest(http.MethodGet, "/apps/tally/actions", nil)); w.Code != http.StatusOK {
		t.Errorf("bob, on the team without My Apps, got %d", w.Code)
	}
	if w := as(t, T, "carol", httptest.NewRequest(http.MethodGet, "/apps/tally/actions", nil)); w.Code == http.StatusOK {
		t.Error("someone off the team opened the app")
	}
	opens := func(user string) bool {
		return T.WebOpensFor(signedIn(httptest.NewRequest(http.MethodGet, "/apps/tally/actions", nil), user))
	}
	if !opens("bob") || opens("carol") || opens("alice") {
		t.Errorf("the coarse gate: bob %v, carol %v, the owner %v", opens("bob"), opens("carol"), opens("alice"))
	}
	if T.WebOpensFor(signedIn(httptest.NewRequest(http.MethodGet, "/apps/_app/list", nil), "bob")) {
		t.Error("the coarse gate opened My Apps' own routes")
	}
	spec, _ := loadSpec("alice", "tally")
	spec.Disabled = true
	SaveAppSpec(spec)
	if opens("bob") {
		t.Error("a switched-off app opened past the grant")
	}
	spec.Disabled = false
	SaveAppSpec(spec)
	team.Shareable = false
	SaveAppGroup(AuthDB(), team)
	if opens("bob") {
		t.Error("the app opened through a team that no longer lets members share")
	}
	team.Shareable = true
	SaveAppGroup(AuthDB(), team)
	AuthSetUserGroups(AuthDB(), "alice", nil)
	if opens("bob") {
		t.Error("the app opened through a team its owner left")
	}
}

// An app a team shares is on its members' dashboards, not also offered as a
// pin; nobody else gets it, and a switched-off app is left out.
func TestATeamsAppsAreOnItsMembersDashboards(t *testing.T) {
	T, _ := teamFixture(t)
	cards := T.DashboardCards(signedIn(httptest.NewRequest(http.MethodGet, "/", nil), "bob"))
	if len(cards) != 1 || cards[0].Path != "/apps/tally" || cards[0].Group != "Apps" || cards[0].Tag != "Shared" {
		t.Fatalf("bob's dashboard cards: %+v", cards)
	}
	for _, c := range T.DashboardPinnable(signedIn(httptest.NewRequest(http.MethodGet, "/", nil), "dave")) {
		if c.Path == "/apps/tally" {
			t.Error("the app is offered as a pin as well as a card")
		}
	}
	for user, want := range map[string]int{"dave": 1, "carol": 0, "alice": 0} {
		if n := len(T.DashboardCards(signedIn(httptest.NewRequest(http.MethodGet, "/", nil), user))); n != want {
			t.Errorf("%s got %d cards, want %d", user, n, want)
		}
	}
	if len(T.DashboardCards(httptest.NewRequest(http.MethodGet, "/", nil))) != 0 {
		t.Error("a card was offered to nobody signed in")
	}
	spec, _ := loadSpec("alice", "tally")
	spec.Disabled = true
	SaveAppSpec(spec)
	if n := len(T.DashboardCards(signedIn(httptest.NewRequest(http.MethodGet, "/", nil), "bob"))); n != 0 {
		t.Errorf("a switched-off app is on the dashboard: %d cards", n)
	}
}

// A team's order list is told the apps the team carries: shared with it, by
// an owner still on it, while it lets members share, switched on.
func TestATeamIsToldTheAppsItCarries(t *testing.T) {
	T, team := teamFixture(t)
	names := func() string {
		var out []string
		for _, c := range T.TeamDashboardCards(team.ID) {
			out = append(out, c.Path+"="+c.Group)
		}
		return strings.Join(out, " ")
	}
	if got := names(); got != "/apps/tally=Apps" {
		t.Fatalf("the team's apps: %q", got)
	}
	// Another team the owner is on, which lets members share, that the app
	// is not shared with.
	other, _ := SaveAppGroup(AuthDB(), AppGroup{Name: "Floor", Shareable: true})
	t.Cleanup(func() { DeleteAppGroup(AuthDB(), other.ID) })
	AuthSetUserGroups(AuthDB(), "alice", []string{team.ID, other.ID})
	if n := len(T.TeamDashboardCards(other.ID)); n != 0 {
		t.Errorf("another team was told of %d apps", n)
	}
	team.Shareable = false
	SaveAppGroup(AuthDB(), team)
	if got := names(); got != "" {
		t.Errorf("a team that stopped sharing still carries %q", got)
	}
	team.Shareable = true
	SaveAppGroup(AuthDB(), team)
	spec, _ := loadSpec("alice", "tally")
	spec.Disabled = true
	SaveAppSpec(spec)
	if got := names(); got != "" {
		t.Errorf("a switched-off app is carried: %q", got)
	}
}

// An app moved to someone off the team it is shared with (an account
// deleted, its apps handed on) takes them onto the team, so the share holds
// for the people using it, but not onto a team that no longer carries it;
// the pickers list a team-shared app.
func TestAMovedAppKeepsItsTeamShare(t *testing.T) {
	T, team := teamFixture(t)
	old, _ := SaveAppGroup(AuthDB(), AppGroup{Name: "Old desk"})
	t.Cleanup(func() { DeleteAppGroup(AuthDB(), old.ID) })
	AuthSetUserGroups(AuthDB(), "alice", []string{team.ID, old.ID})
	spec, _ := loadSpec("alice", "tally")
	spec.SharedGroups = append(spec.SharedGroups, old.ID)
	SaveAppSpec(spec)
	if err := T.moveApp(spec, "carol"); err != nil {
		t.Fatal(err)
	}
	if !inGroup("carol", team.ID) {
		t.Fatal("the new owner was not put on the team")
	}
	if inGroup("carol", old.ID) {
		t.Error("the new owner was put on a team that no longer lets members share")
	}
	moved, ok := loadSpec("carol", "tally")
	if !ok || !teamShareOpens("bob", moved) {
		t.Error("the team lost the app with its move")
	}
	found := false
	for _, g := range T.ListGrantableApps() {
		found = found || (g.Path == "/apps/tally" && strings.Contains(g.Name, "shared with a team"))
	}
	if !found {
		t.Errorf("the pickers do not list a team-shared app: %+v", T.ListGrantableApps())
	}
}

// Lent keys reach the app only in the version they were lent on, while a
// team carries it and it is switched on: not a draft in preview, not
// a changed version, and never an app nothing is lent to. Script runs and
// agent runs carry the same lend.
func TestLentKeysReachOnlyTheVersionTheyWereLentOn(t *testing.T) {
	teamFixture(t)
	spec, _ := loadSpec("alice", "tally")
	appadmin.Save(RootDB, "alice", "tally", appadmin.State{Lends: map[string]string{"news": "read"}, LentOn: spec.ServedPrint()})
	if got := lendFor("alice", spec)("news"); got != "read" {
		t.Fatalf("the version they were lent on: %q", got)
	}
	if got := lendFor("alice", spec)("other"); got != "" {
		t.Errorf("a key nobody lent: %q", got)
	}
	var j appscript.Job
	withAppCredentials(&j, "alice", spec)
	if j.DeploymentLend == nil || j.DeploymentLend("news") != "read" {
		t.Error("a script run of the app is not lent the key")
	}
	if r, _ := appreach.From(withAppReach(context.Background(), "alice", spec, "bob")); r.DeploymentChoice("news") != "read" {
		t.Error("an agent run of the app is not lent the key")
	}
	draft := spec
	draft.DataSources = []AppDataSource{{Name: "feed", Script: "print('{}')", Capabilities: []string{"fetch_via:news"}}}
	if got := lendFor("alice", draft)("news"); got != "" {
		t.Errorf("a draft in preview was lent the key: %q", got)
	}
	off := spec
	off.Disabled = true
	SaveAppSpec(off)
	if got := lendFor("alice", spec)("news"); got != "" {
		t.Errorf("a switched-off app was lent the key: %q", got)
	}
	unshared := spec
	unshared.SharedGroups = nil
	SaveAppSpec(unshared)
	if got := lendFor("alice", unshared)("news"); got != "" {
		t.Errorf("an app no team carries was lent the key: %q", got)
	}
	appadmin.Save(RootDB, "alice", "tally", appadmin.State{})
	if lendFor("alice", spec) != nil {
		t.Error("an app nothing is lent to has a lend")
	}
}

// A change to the scripts pauses the lend and asks the administrators again,
// once for that version, after its review; approving lends the keys to the
// version that asked, and they reach it again. The lend here was made before
// the pin narrowed (the whole app's fingerprint), and still held until the
// change.
func TestAChangedAppAsksForItsKeysAgain(t *testing.T) {
	teamFixture(t)
	reviewAnswers(t, "")
	spec, _ := loadSpec("alice", "tally")
	appadmin.Save(RootDB, "alice", "tally", appadmin.State{Lends: map[string]string{"news": "read"}, LentOn: spec.ServedPrint()})
	changed := spec
	changed.DataSources = []AppDataSource{{Name: "feed", Script: "print('{}')", Capabilities: []string{"fetch_via:news"}}}
	SaveAppSpec(changed)
	changed, _ = loadSpec("alice", "tally")
	if got := lendFor("alice", changed)("news"); got != "" {
		t.Fatalf("a changed version was lent the key: %q", got)
	}
	lendReviews.Wait()
	id := promotion.RequestKey(lendRequestKind, "alice", "tally")
	req, ok := promotion.GetPromotionRequest(AuthDB(), id)
	if !ok || req.State != promotion.PromotionPendingState {
		t.Fatalf("the change did not ask again: %v %+v", ok, req)
	}
	if st := appadmin.Load(RootDB, "alice", "tally"); st.AskedFor != changed.KeysPrint() {
		t.Errorf("asked for %q, want the changed version", st.AskedFor)
	}
	promotion.SetPromotionRequestState(AuthDB(), id, promotion.PromotionDeniedState, "root")
	lendFor("alice", changed)("news")
	lendReviews.Wait()
	if req, _ := promotion.GetPromotionRequest(AuthDB(), id); req.State != promotion.PromotionDeniedState {
		t.Error("a version an administrator turned down asked again")
	}
	promotion.SetPromotionRequestState(AuthDB(), id, promotion.PromotionPendingState, "")
	if err := promotion.Approve(AuthDB(), id, "root"); err != nil {
		t.Fatal(err)
	}
	if got := lendFor("alice", changed)("news"); got != "read" {
		t.Errorf("approved, the changed version is still not lent the key: %q", got)
	}
	if st := appadmin.Load(RootDB, "alice", "tally"); st.LentOn != changed.KeysPrint() || st.AskedFor != "" {
		t.Errorf("after approval: %+v", st)
	} else if was, ok := lentVersion(st); !ok || was.KeysPrint() != changed.KeysPrint() {
		t.Errorf("what the approved version could use was not kept: %v", ok)
	}
	if err := approveLendAgain("alice", "tally"); err == nil {
		t.Error("approved with nothing asking")
	}
}

// An administrator lends an app shared with a team the deployment's
// credentials its scripts name, one choice each, on the version
// it is now; a credential each person keys for themselves is not offered;
// the owner sees the lend on the app's Settings and cannot change it there.
// An app no team carries is refused.
func TestAnAdministratorLendsKeysToATeamSharedApp(t *testing.T) {
	t.Cleanup(func() { RebindSecure() })
	T, team := teamFixture(t)
	RebindSecure()
	if err := Secure().Save(SecureCredential{Name: "news", Type: SecureCredBearer, BaseURL: "https://news.example"}, "k"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().Save(SecureCredential{Name: "mine", Type: SecureCredBearer, BaseURL: "https://mine.example", CredScope: "per_user"}, "k"); err != nil {
		t.Fatal(err)
	}
	spec, _ := loadSpec("alice", "tally")
	spec.DataSources = []AppDataSource{{Name: "feed", Script: "print('{}')", Capabilities: []string{"fetch_via:news", "fetch_via:mine", "fetch_via:missing"}}}
	SaveAppSpec(spec)
	spec, _ = loadSpec("alice", "tally")
	if got := deploymentKeyNames(spec, nil); len(got) != 1 || got[0] != "news" {
		t.Fatalf("offered: %v", got)
	}
	save := func(body string) error {
		_, err := adminLentKeys("root", spec, "alice", "tally", json.RawMessage(body))
		return err
	}
	if err := save(`{"news":"write","` + lendAutoField + `":true}`); err != nil {
		t.Fatal(err)
	}
	st := appadmin.Load(RootDB, "alice", "tally")
	if st.Lends["news"] != "write" || len(st.Lends) != 1 || st.LentOn != spec.KeysPrint() || !st.AutoRelend {
		t.Fatalf("stored: %+v", st)
	}
	if was, ok := lentVersion(st); !ok || was.KeysPrint() != spec.KeysPrint() {
		t.Errorf("what the keys were lent on was not kept: %v", ok)
	}
	if out, _ := adminLentKeys("", spec, "alice", "tally", nil); out.(map[string]any)["news"] != "write" || out.(map[string]any)[lendAutoField] != true {
		t.Errorf("read back: %v", out)
	}
	if err := save(`{"news":"everything"}`); err == nil {
		t.Error("an unknown choice was saved")
	}
	w := as(t, T, "alice", httptest.NewRequest(http.MethodGet, "/apps/tally/_settings/reach", nil))
	if !strings.Contains(w.Body.String(), "news (the deployment's)") || !strings.Contains(w.Body.String(), "lent by an administrator, reads and writes") || !strings.Contains(w.Body.String(), `"admin_lent":true`) {
		t.Errorf("the owner's Settings do not show the lend: %s", w.Body.String())
	}
	if err := save(`{"news":""}`); err != nil {
		t.Fatal(err)
	}
	if st := appadmin.Load(RootDB, "alice", "tally"); st.Lends != nil || st.LentOn != "" || st.LentCode != nil {
		t.Errorf("a cleared lend is still stored: %+v", st)
	}
	team.Shareable = false
	SaveAppGroup(AuthDB(), team)
	if err := save(`{"news":"read"}`); err == nil {
		t.Error("an app no team carries was lent the deployment's key")
	}
}

// An administrator takes a shared app over: it becomes theirs at the same
// address, shared as it was, with its records, its history and what it owns
// (bound to its agent and pipeline by name, as an import binds, then made
// theirs), and the former owner's copies of what it owns go but for one
// something else of theirs uses. The former owner is told. Refused for an app
// nobody else reaches, for its own owner, and where the administrator has an
// app of their own at the slug.
func TestAnAdministratorTakesASharedAppOver(t *testing.T) {
	T, _ := teamFixture(t)
	var calls []string
	prevExp, prevImp := AppOwnedExport, AppOwnedImport
	prevDel, prevMove := deleteOwnedOf, moveHistory
	t.Cleanup(func() {
		AppOwnedExport, AppOwnedImport = prevExp, prevImp
		deleteOwnedOf, moveHistory = prevDel, prevMove
	})
	AppOwnedExport = func(owner, slug string) (map[string][]byte, string, string) {
		calls = append(calls, "export "+owner+"/"+slug)
		return map[string][]byte{"agents/clerk.json": []byte("{}")}, "Clerk", "Intake"
	}
	AppOwnedImport = func(owner, slug string, files map[string][]byte, proved bool) error {
		s, _ := loadSpec(owner, slug)
		// A take-over is a proved administrator's (adminOnly), so what the
		// app owns arrives as theirs without taking it out of sharing.
		if !proved {
			t.Error("a take-over's import was not told it is a proved administrator's")
		}
		calls = append(calls, fmt.Sprintf("import %s/%s %d bound %s %s", owner, slug, len(files), s.AgentID, s.PipelineID))
		return nil
	}
	deleteOwnedOf = func(owner, slug string) ([]string, []string) {
		calls = append(calls, "delete "+owner+"/"+slug)
		return []string{"agent \"Clerk\""}, []string{"pipeline \"Intake\" (machine \"Night\" uses it)"}
	}
	stores := &movingStores{}
	prevProvider := appstores.Provider
	appstores.Provider = stores
	t.Cleanup(func() { appstores.Provider = prevProvider })
	var moved []string
	moveHistory = func(from, fromSlug, to, toSlug string) error {
		moved = append(moved, from+"/"+fromSlug+">"+to+"/"+toSlug)
		return nil
	}

	spec, _ := loadSpec("alice", "tally")
	auth := AuthDB()
	auth.Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	// Set as an administrator would, so the change does not wait for one.
	spec.AgentID, spec.PipelineID, spec.Shared = "a-1", "p-1", true
	spec = SaveAppSpecBy(spec, AppSaveNoHistory, "root", "")
	if !spec.Shared {
		t.Fatal("the fixture is not shared with everyone")
	}
	T.recordBase(spec, "alice").Set(recTable("tally"), "r1", map[string]any{"id": "r1"})
	// Two kept revisions, the older bound to another agent.
	older := spec
	older.Name, older.Updated, older.AgentID = "Tally v1", "2026-12-01T10:00:00Z", "a-0"
	PushAppRevision(older, "update")
	prior := spec
	prior.Name, prior.Updated = "Tally v2", "2026-12-02T10:00:00Z"
	PushAppRevision(prior, "replace_function draw")

	if _, err := T.adminTakeOver("alice", spec, "alice"); err == nil || !strings.Contains(err.Error(), "already yours") {
		t.Errorf("the owner took over their own app: %v", err)
	}
	private := spec
	private.Shared, private.SharedGroups, private.SharedWith = false, nil, nil
	if _, err := T.adminTakeOver("root", private, "alice"); err == nil || !strings.Contains(err.Error(), "only a shared app") {
		t.Errorf("an app nobody else reaches was taken over: %v", err)
	}
	SaveAppSpec(AppSpec{Slug: "tally", Name: "Root's own", Owner: "root"})
	if _, err := T.adminTakeOver("root", spec, "alice"); err == nil {
		t.Error("taken over onto a slug the administrator already has")
	}
	DeleteAppSpec("root", "tally")
	if len(calls) != 0 {
		t.Fatalf("a refused takeover did something: %v", calls)
	}

	// Through the administrator's route, as the control's button sends it.
	requestIsAdmin = func(*http.Request) bool { return true }
	r := signedIn(httptest.NewRequest(http.MethodPost, "/_admin/takeover?owner=alice&slug=tally", nil), "root")
	w := httptest.NewRecorder()
	routed(T)(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("take over: %d %s", w.Code, w.Body.String())
	}
	out := w.Body.String()
	want := []string{"export alice/tally", "import root/tally 1 bound Clerk Intake", "delete alice/tally"}
	if strings.Join(calls, " | ") != strings.Join(want, " | ") {
		t.Errorf("what it owns:\n got %v\nwant %v", calls, want)
	}
	if len(moved) != 1 || moved[0] != "alice/tally>root/tally" {
		t.Errorf("the history did not go with it: %v", moved)
	}
	if len(stores.moved) != 1 || stores.moved[0] != "alice/tally>root/tally" {
		t.Errorf("its file store grants did not go with it: %v", stores.moved)
	}
	if !strings.Contains(out, `machine \"Night\" uses it`) {
		t.Errorf("the administrator is not told what stayed: %v", out)
	}
	got, ok := loadSpec("root", "tally")
	if !ok || !got.Shared || len(got.SharedGroups) != 1 || !sharedWithTeam(got) {
		t.Fatalf("the app as it arrived: %v %+v", ok, got)
	}
	if !strings.Contains(out, "so it stays shared with that team") {
		t.Errorf("the administrator is not told they joined the team: %v", out)
	}
	if _, still := loadSpec("alice", "tally"); still {
		t.Error("the former owner still has the app")
	}
	if owner, _ := LookupSharedOwner(T.DB, sharedAppsIndex, "tally"); owner != "root" {
		t.Errorf("the address now finds %q", owner)
	}
	var rec map[string]any
	if !T.recordBase(got, "root").Get(recTable("tally"), "r1", &rec) {
		t.Error("its records stayed behind")
	}
	// Its kept revisions came too, in order with their stamps and reasons,
	// each the administrator's and bound as the app now is, but for the one
	// that bound something else.
	revs := ListAppRevisions("root", "tally")
	if len(revs) != 2 || revs[0].Reason != "replace_function draw" || revs[0].Stamp != "2026-12-02T10:00:00Z" || revs[1].Reason != "update" || revs[1].Stamp != "2026-12-01T10:00:00Z" {
		t.Fatalf("its revisions: %+v", revs)
	}
	for i, want := range []string{"Clerk", "a-0"} {
		r, ok := LoadAppRevision("root", "tally", strconv.Itoa(revs[i].Seq))
		if !ok || r.Owner != "root" || r.Slug != "tally" || r.AgentID != want || r.PipelineID != "Intake" {
			t.Errorf("revision %d as it arrived: %v %q %q %q %q", i, ok, r.Owner, r.Slug, r.AgentID, r.PipelineID)
		}
	}
	if len(ListAppRevisions("alice", "tally")) != 0 {
		t.Error("the former owner keeps the app's revisions")
	}
	told := false
	for _, n := range notices.List(RootDB, "alice") {
		told = told || strings.Contains(n.Title, "root took over your app")
	}
	if !told {
		t.Error("the former owner was not told")
	}
}

// movingStores is a file-store side that records the grants it is asked to
// move.
type movingStores struct {
	reachStores
	moved []string
}

func (m *movingStores) MoveGrants(from, to appstores.App) {
	m.moved = append(m.moved, from.Owner+"/"+from.Slug+">"+to.Owner+"/"+to.Slug)
}

// My Apps is where apps are made and changed. Someone who only uses apps
// shared with them (owns none, maintains none, cannot reach Builder) has
// nothing to do there, so its card stays off their dashboard; their apps
// arrive as cards of their own. The owner, a maintainer, an administrator and
// anyone who can make an app with Builder keep it.
func TestMyAppsIsOffTheDashboardOfSomeoneWhoOnlyUsesApps(t *testing.T) {
	T, team, _ := groupShareFixture(t)
	prev := agenthost.Get()
	t.Cleanup(func() { agenthost.Register(prev) })
	agenthost.Register(&orchestrate.OrchestrateApp{})
	if err := T.setGroupShare("alice", "tally", team.ID, true); err != nil {
		t.Fatal(err)
	}
	AuthSetUser(AuthDB(), "root", "pw", true)
	hidden := func(user string) bool {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(AuthDB(), user)})
		return T.WebCardHidden(r)
	}
	if !hidden("bob") {
		t.Error("bob only uses tally, and has My Apps")
	}
	for _, user := range []string{"alice", "root"} {
		if hidden(user) {
			t.Errorf("%s lost My Apps", user)
		}
	}
	if err := T.setMaintainer("alice", "tally", "bob", true); err != nil {
		t.Fatal(err)
	}
	if hidden("bob") {
		t.Error("bob maintains tally, and lost My Apps")
	}
	if err := T.setMaintainer("alice", "tally", "bob", false); err != nil {
		t.Fatal(err)
	}
	AuthSetUserApps(AuthDB(), "bob", []string{"/apps", agenthost.Get().WebPath()})
	if hidden("bob") {
		t.Error("bob can make an app with Builder, and lost My Apps")
	}
	// An administrator keeps it with no Builder at all.
	agenthost.Register(nil)
	if hidden("root") {
		t.Error("an administrator lost My Apps")
	}
}
