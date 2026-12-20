package admin

import (
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The help index carries the administrator's own sections without a request:
// each one with the tab it is on, a link that opens it there, and what the
// page itself says it is for. Only an administrator can open them.
func TestTheAdministratorsSectionsAreInTheHelpIndex(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prevRoot, prevAuth := RootDB, AuthDB
	RootDB = db
	AuthDB = func() Database { return db }
	t.Cleanup(func() { RootDB, AuthDB = prevRoot, prevAuth })
	a := &AdminApp{db: db}

	entries := a.helpEntries()
	byTitle := map[string]int{}
	for i, e := range entries {
		byTitle[e.Title] = i
		if !e.AdminOnly || e.Area != "Administrator" {
			t.Errorf("%q is not marked as an administrator's place: %+v", e.Title, e)
		}
		if e.Group == AppsTabGroup {
			t.Errorf("%q is an app's section, built for a request, and should be left out", e.Title)
		}
	}
	missing := 0
	for _, tab := range adminLayout {
		for _, title := range tab.sections {
			if _, ok := byTitle[title]; !ok {
				missing++
				t.Logf("not in the index: %s > %s", tab.tab, title)
			}
		}
	}
	if len(entries) < 60 || missing > len(byTitle)/4 {
		t.Fatalf("the index holds %d of the administrator's sections, %d of the laid-out ones missing", len(entries), missing)
	}
	i, ok := byTitle["Users"]
	if !ok {
		t.Fatal("the Users section is not in the index")
	}
	users := entries[i]
	tab := sectionGroup["Users"]
	if users.Group != tab || users.Link != "/admin/"+ui.SectionSlug(tab)+ui.SectionOnTab(tab, "Users") {
		t.Errorf("Users should be on %q and open there, got %q and %q", tab, users.Group, users.Link)
	}
	if users.Link != "/admin/"+adminSectionLink("Users") {
		t.Errorf("the link %q is not the one the page itself uses, %q", users.Link, "/admin/"+adminSectionLink("Users"))
	}
	withWords := 0
	for _, e := range entries {
		if strings.TrimSpace(e.Purpose+e.Steps) != "" || len(e.Fields) > 0 {
			withWords++
		}
	}
	if withWords*10 < len(entries)*8 {
		t.Errorf("only %d of %d places say anything about themselves", withWords, len(entries))
	}
}
