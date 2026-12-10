package admin

import (
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The team form posts the record it loaded. Its dashboard order is kept by
// its own list, so a save of the form keeps the stored order whatever the
// posted copy says, and a new team starts with none.
func TestSavingATeamKeepsItsDashboardOrder(t *testing.T) {
	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	call := &jsonapi.Call{R: httptest.NewRequest("POST", "/api/app-groups", nil)}
	out, err := a.handleAppGroupSave(call, teamForm{AppGroup: AppGroup{Name: "Desk", Order: []string{"/smuggled"}}})
	if err != nil {
		t.Fatal(err)
	}
	g := out.(AppGroup)
	if len(g.Order) != 0 {
		t.Errorf("a new team took an order from the form: %v", g.Order)
	}
	g.Order = []string{"/wiki", "/notes"}
	SaveAppGroup(a.db, g)

	stale := g
	stale.Order = []string{"/notes"}
	stale.SimpleDashboard = true
	if _, err := a.handleAppGroupSave(call, teamForm{AppGroup: stale}); err != nil {
		t.Fatal(err)
	}
	got, _ := LoadAppGroup(a.db, g.ID)
	if strings.Join(got.Order, " ") != "/wiki /notes" || !got.SimpleDashboard {
		t.Errorf("after a form save: order %v simple %v", got.Order, got.SimpleDashboard)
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
