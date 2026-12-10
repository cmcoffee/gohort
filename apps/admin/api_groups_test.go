package admin

import (
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The team form posts the record it loaded. Its dashboard order, and which
// cards open in a panel, are kept by their own list, so a save of the form
// keeps the stored ones whatever the posted copy says, and a new team starts
// with neither.
func TestSavingATeamKeepsItsDashboardOrder(t *testing.T) {
	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	call := &jsonapi.Call{R: httptest.NewRequest("POST", "/api/app-groups", nil)}
	out, err := a.handleAppGroupSave(call, teamForm{AppGroup: AppGroup{Name: "Desk", Order: []string{"/smuggled"}, Panel: []string{"/smuggled"}}})
	if err != nil {
		t.Fatal(err)
	}
	g := out.(AppGroup)
	if len(g.Order) != 0 || len(g.Panel) != 0 {
		t.Errorf("a new team took an order or panels from the form: %v %v", g.Order, g.Panel)
	}
	g.Order = []string{"/wiki", "/notes"}
	g.Panel = []string{"/wiki"}
	SaveAppGroup(a.db, g)

	stale := g
	stale.Order = []string{"/notes"}
	stale.Panel = nil
	stale.SimpleDashboard = true
	if _, err := a.handleAppGroupSave(call, teamForm{AppGroup: stale}); err != nil {
		t.Fatal(err)
	}
	got, _ := LoadAppGroup(a.db, g.ID)
	if strings.Join(got.Order, " ") != "/wiki /notes" || strings.Join(got.Panel, " ") != "/wiki" || !got.SimpleDashboard {
		t.Errorf("after a form save: order %v panel %v simple %v", got.Order, got.Panel, got.SimpleDashboard)
	}
}

// The editor shows a team's sharing as one of three answers and saves the
// answer back as the record's two switches; a post without one keeps the
// switches it carries.
func TestATeamsSharingIsOneOfThreeAnswers(t *testing.T) {
	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	post := &jsonapi.Call{R: httptest.NewRequest("POST", "/api/app-groups", nil)}
	out, _ := a.handleAppGroupSave(post, teamForm{AppGroup: AppGroup{Name: "Desk"}})
	id := out.(AppGroup).ID
	read := func() (AppGroup, string) {
		got, err := a.handleAppGroup(&jsonapi.Call{R: httptest.NewRequest("GET", "/api/app-groups/"+id, nil)})
		if err != nil {
			t.Fatal(err)
		}
		f := got.(teamForm)
		return f.AppGroup, f.Sharing
	}
	if _, s := read(); s != "individuals" {
		t.Errorf("a new team shares as %q", s)
	}
	for _, want := range []string{"anyone", "team", "individuals"} {
		g, _ := read()
		a.handleAppGroupSave(post, teamForm{AppGroup: g, Sharing: want})
		g, got := read()
		if got != want || g.Shareable != (want != "individuals") || g.ShareAnyone != (want == "anyone") {
			t.Errorf("saved %q: read %q, shareable %v, anyone %v", want, got, g.Shareable, g.ShareAnyone)
		}
	}
	g, _ := read()
	g.Shareable = true
	a.handleAppGroupSave(post, teamForm{AppGroup: g})
	if _, s := read(); s != "team" {
		t.Errorf("a post without an answer did not keep its switches: %q", s)
	}
}

// A team's Members picker is a second way onto the team: it offers every
// account, shows who is on it, and a save puts the team on the people named
// and takes it off the rest, leaving their other teams alone.
func TestATeamsMembersPickerPutsPeopleOnIt(t *testing.T) {
	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	SaveAppGroup(a.db, AppGroup{ID: "desk", Name: "Desk"})
	a.db.Set(AuthTable, "user:ann", AuthUser{Username: "ann", Groups: []string{"desk", "other"}})
	a.db.Set(AuthTable, "user:ben", AuthUser{Username: "ben", Groups: []string{"other"}})
	a.db.Set(AuthTable, "user:cy", AuthUser{Username: "cy"})
	call := func(method string) *jsonapi.Call {
		return &jsonapi.Call{R: httptest.NewRequest(method, "/api/app-groups/desk/members", nil), W: httptest.NewRecorder(), User: "root"}
	}
	out, err := a.handleTeamMembers(call("GET"))
	if err != nil {
		t.Fatal(err)
	}
	state := out.(map[string]any)
	if got := state["selected"].([]string); strings.Join(got, " ") != "ann" {
		t.Errorf("members before: %v", got)
	}
	if n := len(state["records"].([]teamMemberOpt)); n != 3 {
		t.Errorf("offered %d accounts, want 3", n)
	}

	if _, err := a.handleTeamMembersSave(call("POST"), struct {
		Members []string `json:"members"`
	}{Members: []string{"ben", "cy"}}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"ann": "other", "ben": "other desk", "cy": "desk"} {
		u, _ := AuthGetUser(a.db, name)
		if got := strings.Join(u.Groups, " "); got != want {
			t.Errorf("%s's teams: %q, want %q", name, got, want)
		}
	}
	if _, err := a.handleTeamMembers(&jsonapi.Call{R: httptest.NewRequest("GET", "/api/app-groups/gone/members", nil), W: httptest.NewRecorder()}); err == nil {
		t.Error("a team that does not exist answered")
	}
}
