package extensions

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/revisions"
)

// A skill's maintainer changes its behaviour on the owner's record, and
// nothing else: not its name, its tools, its collections or its share. The
// owner marks them on the share list, and taking them off the share takes the
// mark with it. Everyone else it is shared with only uses it.
func TestASkillMaintainerChangesItsBehaviourOnly(t *testing.T) {
	app, asAlice := authedExtensions(t)
	adb := AuthDB()
	as := func(user string) func(method, path string) *http.Request {
		adb.Set(AuthTable, "user:"+user, AuthUser{Username: user})
		token := AuthCreateSession(adb, user)
		return func(method, path string) *http.Request {
			r := httptest.NewRequest(method, path, nil)
			r.AddCookie(&http.Cookie{Name: "gohort_session", Value: token})
			return r
		}
	}
	asBob, asCarol := as("bob"), as("carol")
	call := func(req func(string, string) *http.Request, method, path, body string) *httptest.ResponseRecorder {
		r := req(method, path)
		if body != "" {
			r.Body = io.NopCloser(strings.NewReader(body))
		}
		w := httptest.NewRecorder()
		serve(app)(w, r)
		return w
	}
	made, err := SaveSkill(adb, "alice", SkillRecord{Name: "Triage", Instructions: "Assess first.",
		AllowedTools: []string{"lookup"}, AllowedUsers: []string{"bob", "carol"}})
	if err != nil {
		t.Fatal(err)
	}
	alices := func() SkillRecord {
		for _, s := range LoadSkills(adb, "alice") {
			if s.ID == made.ID {
				return s
			}
		}
		t.Fatal("alice's skill is gone")
		return SkillRecord{}
	}
	rows := func(req func(string, string) *http.Request) []map[string]any {
		w := call(req, "GET", "/api/maintained-skills", "")
		var out []map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("list: %d %s", w.Code, w.Body.String())
		}
		return out
	}
	save := "/api/maintained-skills?owner=alice&id=" + made.ID

	// Shared to use, not to maintain: nothing to change.
	if len(rows(asBob)) != 0 {
		t.Fatal("a skill shared to use is listed to maintain")
	}
	if w := call(asBob, "POST", save, `{"instructions":"x"}`); w.Code != http.StatusForbidden {
		t.Fatalf("a user of the skill changed it: %d", w.Code)
	}
	rb := "/api/skill-read-before?owner=alice&id=" + made.ID
	if w := call(asBob, "POST", rb, `{"read_before":["image"]}`); w.Code != http.StatusForbidden {
		t.Fatalf("a user of the skill changed what it is read before: %d", w.Code)
	}

	// The owner marks bob a maintainer, on the share picker.
	if w := call(asAlice, "PATCH", "/api/skills?id="+made.ID, `{"maintainers":["bob"]}`); w.Code/100 != 2 {
		t.Fatalf("mark: %d %s", w.Code, w.Body.String())
	}
	var rec map[string]any
	json.Unmarshal(call(asAlice, "GET", "/api/skills?id="+made.ID, "").Body.Bytes(), &rec)
	if m, _ := rec["maintainers"].([]any); len(m) != 1 || m[0] != "bob" {
		t.Fatalf("the picker does not read the mark back: %+v", rec["maintainers"])
	}
	if got := rows(asBob); len(got) != 1 || got[0]["owner"] != "alice" || got[0]["name"] != "Triage" {
		t.Fatalf("bob's list: %+v", got)
	}
	if len(rows(asCarol)) != 0 {
		t.Error("carol, who only uses it, is listed as maintaining it")
	}

	// Bob changes it, and tries to change what is not his to change.
	body := `{"name":"Renamed","description":"When a case arrives","triggers":["case"],"instructions":"Assess, then route.",
		"allowed_tools":["shell"],"attached_collections":["c9"],"allowed_users":["dave"],"maintainers":["dave"]}`
	if w := call(asBob, "POST", save, body); w.Code/100 != 2 {
		t.Fatalf("maintainer save: %d %s", w.Code, w.Body.String())
	}
	s := alices()
	if s.Instructions != "Assess, then route." || s.Description != "When a case arrives" || len(s.Triggers) != 1 {
		t.Errorf("the behaviour did not change: %+v", s)
	}
	if s.Name != "Triage" || len(s.AllowedTools) != 1 || s.AllowedTools[0] != "lookup" || len(s.AttachedCollections) != 0 ||
		strings.Join(s.AllowedUsers, ",") != "bob,carol" || strings.Join(s.Maintainers, ",") != "bob" {
		t.Errorf("a maintainer changed what stays the owner's: %+v", s)
	}
	// Read before is behaviour: a maintainer picks it, on the owner's skill.
	if w := call(asBob, "POST", rb, `{"read_before":["Image Generate"]}`); w.Code/100 != 2 {
		t.Fatalf("maintainer pick: %d %s", w.Code, w.Body.String())
	}
	if got := strings.Join(alices().ReadBefore, ","); got != "image:generate" {
		t.Errorf("the maintainer's pick landed as %q", got)
	}
	if w := call(asBob, "GET", rb, ""); !strings.Contains(w.Body.String(), `"read_before":["image:generate"]`) {
		t.Errorf("the maintainer's picker does not read it back: %s", w.Body.String())
	}
	store, key := SkillRevisionRing(adb, "alice", made.ID)
	if revs := revisions.List(store, revisions.KindSkill, key); len(revs) == 0 || !strings.Contains(revs[0].Reason, "bob") {
		t.Errorf("the history does not name the maintainer: %+v", revs)
	}
	// The owner's own routes stay the owner's.
	if w := call(asBob, "PATCH", "/api/skills?id="+made.ID, `{"allowed_users":["bob","dave"]}`); w.Code/100 == 2 {
		t.Error("a maintainer changed the share")
	}
	if w := call(asBob, "DELETE", "/api/skills?id="+made.ID, ""); w.Code/100 == 2 {
		t.Error("a maintainer deleted the skill")
	}

	// Taken off the share, bob is no longer its maintainer either.
	if w := call(asAlice, "PATCH", "/api/skills?id="+made.ID, `{"allowed_users":["carol"]}`); w.Code/100 != 2 {
		t.Fatalf("unshare: %d %s", w.Code, w.Body.String())
	}
	if len(alices().Maintainers) != 0 || len(rows(asBob)) != 0 {
		t.Error("a maintainer kept the mark after leaving the share")
	}
	if w := call(asBob, "POST", save, `{"instructions":"again"}`); w.Code != http.StatusForbidden {
		t.Errorf("an ex-maintainer still changes it: %d", w.Code)
	}
	if w := call(asBob, "POST", rb, `{"read_before":[]}`); w.Code != http.StatusForbidden {
		t.Errorf("an ex-maintainer still changes what it is read before: %d", w.Code)
	}
}

// A maintainer is a person or a team: never Everyone, and never someone the
// skill is not shared with.
func TestEveryoneIsNeverASkillMaintainer(t *testing.T) {
	_, _ = authedExtensions(t)
	s, err := SaveSkill(AuthDB(), "alice", SkillRecord{Name: "Wide", Instructions: "x",
		AllowedUsers: []string{ShareEveryone, "bob"}, Maintainers: []string{ShareEveryone, "bob", "erin"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(s.Maintainers, ",") != "bob" {
		t.Errorf("maintainers kept: %v, want only bob", s.Maintainers)
	}
	if SkillMaintainedBy(s, "alice", "erin") || SkillMaintainedBy(s, "alice", "alice") {
		t.Error("someone not on the share, or the owner, counts as a maintainer")
	}
}
