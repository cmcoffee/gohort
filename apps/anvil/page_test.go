package anvil

import (
	"net/http/httptest"
	"regexp"
	"testing"
)

// Saving a project redraws the list of projects. The form announced
// api/projects while the list on the page reads api/projects/cards, so a
// project added by its address (or renamed) did not appear until the page
// was reloaded.
func TestASavedProjectRedrawsTheProjectList(t *testing.T) {
	T := evalApp(t)
	w := httptest.NewRecorder()
	T.serveHome(w, httptest.NewRequest("GET", "/anvil/", nil), "root", true)
	m := regexp.MustCompile(`"type":"table","source":"([^"]+)"`).FindStringSubmatch(w.Body.String())
	if m == nil {
		t.Fatal("no list of projects on the page")
	}
	list := m[1]
	for _, editing := range []bool{false, true} {
		form := T.projectForm(true, editing, nil)
		found := false
		for _, s := range form.Invalidate {
			if s == list {
				found = true
			}
		}
		if !found {
			t.Errorf("editing=%v: saving announces %v, and the list reads %s", editing, form.Invalidate, list)
		}
	}
}
