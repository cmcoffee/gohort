package extensions

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/netgate"
)

// everyoneHarness drives one user's Extensions over HTTP.
type everyoneHarness struct {
	t    *testing.T
	app  *Extensions
	req  func(method, path string) *httptest.ResponseRecorder
	send func(method, path, body string)
}

func newEveryoneHarness(t *testing.T) everyoneHarness {
	app, build := authedExtensions(t)
	h := everyoneHarness{t: t, app: app}
	h.req = func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		serve(app)(w, build(method, path))
		return w
	}
	h.send = func(method, path, body string) {
		t.Helper()
		r := build(method, path)
		r.Body = readCloser(body)
		w := httptest.NewRecorder()
		serve(app)(w, r)
		if w.Code/100 != 2 {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
	}
	return h
}

func (h everyoneHarness) postJSON(path, body string)  { h.t.Helper(); h.send("POST", path, body) }
func (h everyoneHarness) patchJSON(path, body string) { h.t.Helper(); h.send("PATCH", path, body) }

func (h everyoneHarness) list(path, field string) []string {
	h.t.Helper()
	var out map[string]json.RawMessage
	if err := json.Unmarshal(h.req("GET", path).Body.Bytes(), &out); err != nil {
		h.t.Fatal(err)
	}
	var list []string
	json.Unmarshal(out[field], &list)
	return list
}

// everyoneLabelOf is how the candidates list names Everyone for a record.
func (h everyoneHarness) everyoneLabelOf(query string) string {
	h.t.Helper()
	var cands []struct{ Value, Label string }
	json.Unmarshal(h.req("GET", "/api/user-candidates?groups=1&"+query).Body.Bytes(), &cands)
	for _, c := range cands {
		if c.Value == ShareEveryone {
			return c.Label
		}
	}
	return ""
}

// A tool goes to Everyone from its share list: a user's pick asks an
// administrator and stays waiting, an administrator's applies at once, and
// taking Everyone out withdraws the request or takes the tool back.
func TestAToolIsSharedWithEveryoneFromItsList(t *testing.T) {
	h := newEveryoneHarness(t)
	if err := AdminPersistTempTool(RootDB, "alice", TempTool{Name: "lookup", Description: "d", CommandTemplate: "echo one"}); err != nil {
		t.Fatal(err)
	}
	shared := func() bool {
		p, _ := UserToolByName(AuthDB(), "alice", "lookup")
		return p.Shared
	}
	if got := h.everyoneLabelOf("everyone=tool&name=lookup"); got != "Everyone (an administrator approves)" {
		t.Fatalf("a user's picker names Everyone %q", got)
	}
	h.postJSON("/api/tools?action=share&name=lookup", `{"shared_with":["*","bob"]}`)
	if shared() || !PendingPromotion(AuthDB(), "alice", "tool", "lookup") {
		t.Fatal("a user's Everyone should wait for an administrator")
	}
	if got := h.list("/api/tools?share=lookup", "shared_with"); strings.Join(got, ",") != "*,bob" {
		t.Fatalf("the list while waiting: %v", got)
	}
	if got := h.everyoneLabelOf("everyone=tool&name=lookup"); got != "Everyone (waiting for an administrator)" {
		t.Fatalf("waiting, the picker names Everyone %q", got)
	}
	h.postJSON("/api/tools?action=share&name=lookup", `{"shared_with":["bob"]}`)
	if PendingPromotion(AuthDB(), "alice", "tool", "lookup") {
		t.Fatal("taking Everyone out did not withdraw the request")
	}

	AuthDB().Set(AuthTable, "user:alice", AuthUser{Username: "alice", Admin: true})
	h.postJSON("/api/tools?action=share&name=lookup", `{"shared_with":["*"]}`)
	if !shared() || PendingPromotion(AuthDB(), "alice", "tool", "lookup") {
		t.Fatal("an administrator's Everyone should apply at once")
	}
	if got := h.list("/api/tools?share=lookup", "shared_with"); strings.Join(got, ",") != "*" {
		t.Fatalf("the list once shared: %v", got)
	}
	h.postJSON("/api/tools?action=share&name=lookup", `{"shared_with":[]}`)
	if shared() {
		t.Fatal("taking Everyone out did not take the tool back")
	}
}

// A skill the same way, from its Edit's share list. Taking Everyone out of a
// shared skill brings it back to its author with the people named beside it.
func TestASkillIsSharedWithEveryoneFromItsList(t *testing.T) {
	h := newEveryoneHarness(t)
	rec, err := SaveSkill(AuthDB(), "alice", SkillRecord{Name: "pdf", Instructions: "extract"})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/skills?id=" + rec.ID
	h.patchJSON(path, `{"allowed_users":["*","bob"]}`)
	if !PendingPromotion(AuthDB(), "alice", SkillPromotionKind, "pdf") || len(DeploymentSkills(AuthDB())) != 0 {
		t.Fatal("a user's Everyone should wait for an administrator")
	}
	if got := h.list(path, "allowed_users"); strings.Join(got, ",") != "*,bob" {
		t.Fatalf("the list while waiting: %v", got)
	}
	h.patchJSON(path, `{"allowed_users":["bob"]}`)
	if PendingPromotion(AuthDB(), "alice", SkillPromotionKind, "pdf") {
		t.Fatal("taking Everyone out did not withdraw the request")
	}

	AuthDB().Set(AuthTable, "user:alice", AuthUser{Username: "alice", Admin: true})
	h.patchJSON(path, `{"allowed_users":["*"]}`)
	if got := DeploymentSkills(AuthDB()); len(got) != 1 || got[0].Name != "pdf" {
		t.Fatalf("an administrator's Everyone should apply at once: %+v", got)
	}
	if got := h.everyoneLabelOf("everyone=skill&id=" + rec.ID); got != "Everyone" {
		t.Fatalf("shared, the picker names Everyone %q", got)
	}
	if got := h.list(path, "allowed_users"); strings.Join(got, ",") != "*" {
		t.Fatalf("the list once shared: %v", got)
	}
	h.patchJSON(path, `{"allowed_users":["carol"]}`)
	if len(DeploymentSkills(AuthDB())) != 0 {
		t.Fatal("taking Everyone out did not bring the skill back")
	}
	back, ok := findOwnSkill("alice", rec.ID)
	if !ok || back.published || strings.Join(back.AllowedUsers, ",") != "carol" {
		t.Fatalf("back with its author, shared with carol: %+v", back)
	}
}

// The separate publish and take-back buttons are gone: Everyone in the share
// list is the one way, and both pickers offer it.
func TestToolsAndSkillsHaveNoPublishButtons(t *testing.T) {
	h := newEveryoneHarness(t)
	b, _ := json.Marshal([]any{h.app.toolsSection("alice"), h.app.skillsSection()})
	page := string(b)
	for _, gone := range []string{"Request to publish", `"label":"Publish"`, "Publish deployment-wide", `"label":"Withdraw"`, `"label":"Take back"`} {
		if strings.Contains(page, gone) {
			t.Errorf("%s is still offered", gone)
		}
	}
	if !strings.Contains(page, `everyone=skill\u0026id={id}`) {
		t.Error("the skill picker does not offer Everyone")
	}
	if !strings.Contains(toolSharePickerJSON(), "everyone=tool") {
		t.Error("the tool picker does not offer Everyone")
	}
}

// offTheAdminList puts the test's requests (from 192.0.2.1) off
// admin_allowed_ips, so an administrator's name proves nothing.
func offTheAdminList(t *testing.T) {
	t.Helper()
	prev := netgate.LoadAdminAllowedIPsFunc
	netgate.LoadAdminAllowedIPsFunc = func() string { return "10.0.0.0/8" }
	t.Cleanup(func() { netgate.LoadAdminAllowedIPsFunc = prev })
}

// An administrator's Everyone applies at once only from a request that proved
// them one. From an address off admin_allowed_ips it waits like anybody's,
// for a tool and for a skill, and the picker says so (0.9.1349).
func TestAnAdministratorsEveryoneWaitsFromAnUnlistedAddress(t *testing.T) {
	h := newEveryoneHarness(t)
	AuthDB().Set(AuthTable, "user:alice", AuthUser{Username: "alice", Admin: true})
	offTheAdminList(t)
	if err := AdminPersistTempTool(RootDB, "alice", TempTool{Name: "lookup", Description: "d", CommandTemplate: "echo one"}); err != nil {
		t.Fatal(err)
	}
	if got := h.everyoneLabelOf("everyone=tool&name=lookup"); got != "Everyone (an administrator approves)" {
		t.Errorf("unproved, the picker names Everyone %q", got)
	}
	h.postJSON("/api/tools?action=share&name=lookup", `{"shared_with":["*"]}`)
	if p, _ := UserToolByName(AuthDB(), "alice", "lookup"); p.Shared || !PendingPromotion(AuthDB(), "alice", "tool", "lookup") {
		t.Error("an unproved administrator's tool went to Everyone at once")
	}
	rec, err := SaveSkill(AuthDB(), "alice", SkillRecord{Name: "pdf", Instructions: "extract"})
	if err != nil {
		t.Fatal(err)
	}
	h.patchJSON("/api/skills?id="+rec.ID, `{"allowed_users":["*"]}`)
	if len(DeploymentSkills(AuthDB())) != 0 || !PendingPromotion(AuthDB(), "alice", SkillPromotionKind, "pdf") {
		t.Error("an unproved administrator's skill went to Everyone at once")
	}
}
