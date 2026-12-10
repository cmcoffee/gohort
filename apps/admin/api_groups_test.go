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
	out, err := a.handleAppGroupSave(call, AppGroup{Name: "Desk", Order: []string{"/smuggled"}})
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
	if _, err := a.handleAppGroupSave(call, stale); err != nil {
		t.Fatal(err)
	}
	got, _ := LoadAppGroup(a.db, g.ID)
	if strings.Join(got.Order, " ") != "/wiki /notes" || !got.SimpleDashboard {
		t.Errorf("after a form save: order %v simple %v", got.Order, got.SimpleDashboard)
	}
}
