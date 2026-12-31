package anvil

import (
	"encoding/json"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core/ui"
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

// Anvil's settings carry its agent's model settings, as an agent's page does,
// and save them for all of the person's projects.
func TestAnvilsSettingsSetItsModel(t *testing.T) {
	_, serve := appProjectWorld(t)
	var have []string
	for _, f := range modelSection("alice").Body.(ui.FormPanel).Fields {
		have = append(have, f.Field)
	}
	if got := strings.Join(have, ","); got != "force_private,lead_use,reasoning" {
		t.Fatalf("the Model section's controls: %s", got)
	}
	read := func() map[string]any {
		w := serve("alice", "GET", "/api/model", "")
		var m map[string]any
		if json.Unmarshal(w.Body.Bytes(), &m); w.Code != 200 {
			t.Fatalf("read: %d %s", w.Code, w.Body.String())
		}
		return m
	}
	if m := read(); m["reasoning"] != "" || m["force_private"] != false {
		t.Fatalf("a person who set nothing follows the defaults: %v", m)
	}
	if w := serve("alice", "POST", "/api/model", `{"lead_use":"off","reasoning":"low","force_private":true}`); w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	if m := read(); m["reasoning"] != "low" || m["force_private"] != true {
		t.Fatalf("not saved: %v", m)
	}
	if w := serve("alice", "POST", "/api/model", `{"reasoning":"sometimes"}`); w.Code != 400 {
		t.Fatalf("a level that is not one must be refused: %d %s", w.Code, w.Body.String())
	}
}
