package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The administrator's site list through the real routes: only an
// administrator reaches it; adding keeps only the site and refuses what
// cannot be one; the row's control switches Always allow and Never; Ask
// first is not a choice at this level; Remove takes it off. Each change is
// the one the outbound check reads.
func TestTheAdminSiteListThroughItsRoutes(t *testing.T) {
	adb := &DBase{Store: kvlite.MemStore()}
	adb.Set(AuthTable, "user:alice", AuthUser{Username: "alice"})
	adb.Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	prevAuth, prevRoot := AuthDB, RootDB
	AuthDB = func() Database { return adb }
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot })

	mux := http.NewServeMux()
	(&AdminApp{}).RegisterRoutes(mux, "")
	do := func(user, method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(adb, user)})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}

	if code, _ := do("alice", "POST", "/api/outbound-sites", `{"site":"paste.example","value":"block"}`); code < 400 || AdminSites.Policy(RootDB, "paste.example") != "" {
		t.Fatalf("a user who is not an administrator added a site: %d", code)
	}
	if code, body := do("root", "POST", "/api/outbound-sites", `{"site":"https://Paste.Example/raw/abc","value":"block"}`); code >= 300 || AdminSites.Policy(RootDB, "paste.example") != PolicyBlock {
		t.Fatalf("add: %d %s", code, body)
	}
	for _, bad := range []string{`{"site":"192.168.1.5","value":"block"}`, `{"site":"paste.example","value":"ask"}`} {
		if code, _ := do("root", "POST", "/api/outbound-sites", bad); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", bad, code)
		}
	}
	if code, body := do("root", "GET", "/api/outbound-sites", ""); code != 200 || !strings.Contains(body, `"host":"paste.example"`) || !strings.Contains(body, `"_policy":"block"`) {
		t.Fatalf("list: %d %s", code, body)
	}
	if code, body := do("root", "POST", "/api/outbound-sites/policy?host=paste.example", `{"_policy":"allow"}`); code >= 300 || AdminSites.Policy(RootDB, "paste.example") != PolicyAllow {
		t.Fatalf("switch to Always allow: %d %s", code, body)
	}
	if code, _ := do("root", "POST", "/api/outbound-sites/policy?host=other.example", `{"_policy":"block"}`); code != http.StatusNotFound {
		t.Errorf("switching a site not on the list: %d, want 404", code)
	}
	if code, body := do("root", "DELETE", "/api/outbound-sites?host=paste.example", ""); code >= 300 || AdminSites.Policy(RootDB, "paste.example") != "" {
		t.Fatalf("remove: %d %s", code, body)
	}
}

// The list is a rule of the deployment's for everyone, so it sits on the
// Oversight tab with the others, not among the Tuning knobs.
func TestTheAdminSiteListIsOnOversight(t *testing.T) {
	found := false
	for _, s := range (&AdminApp{}).governanceSections() {
		if s.Title == "Sites agents may send to" {
			found = true
		}
	}
	if !found || sectionGroup["Sites agents may send to"] != "Oversight" {
		t.Errorf("the site list is not on the Oversight tab (built %v, tab %q)", found, sectionGroup["Sites agents may send to"])
	}
	for _, c := range tuningExtraPanes["Sign-in & security"] {
		if sub, ok := c.(ui.Subsection); ok && strings.Contains(sub.Title, "Sites agents may send to") {
			t.Error("the site list is still among the Tuning knobs too")
		}
	}
}

// The package sources through the real routes: an administrator only; a
// built-in removed and put back; a site added; Restore defaults; and what
// cannot be a source refused. Put back and Restore defaults post no body, as
// the page's buttons do.
func TestThePackageSourcesThroughTheirRoutes(t *testing.T) {
	adb := &DBase{Store: kvlite.MemStore()}
	adb.Set(AuthTable, "user:alice", AuthUser{Username: "alice"})
	adb.Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	prevAuth, prevRoot := AuthDB, RootDB
	AuthDB = func() Database { return adb }
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot })

	mux := http.NewServeMux()
	(&AdminApp{}).RegisterRoutes(mux, "")
	do := func(user, method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(adb, user)})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, _ := do("alice", "DELETE", "/api/package-sources?host=nodejs.org", ""); code < 400 || !AdminSites.PackageSources().Allowed(RootDB, "nodejs.org") {
		t.Fatalf("a user who is not an administrator removed a source: %d", code)
	}
	if code, body := do("root", "GET", "/api/package-sources", ""); code != 200 || !strings.Contains(body, `"host":"registry.npmjs.org","kind":"Built-in","state":"In use"`) {
		t.Fatalf("list: %d %s", code, body)
	}
	if code, body := do("root", "DELETE", "/api/package-sources?host=nodejs.org", ""); code >= 300 || AdminSites.PackageSources().Allowed(RootDB, "nodejs.org") {
		t.Fatalf("remove: %d %s", code, body)
	}
	if _, body := do("root", "GET", "/api/package-sources", ""); !strings.Contains(body, `"host":"nodejs.org","kind":"Built-in","state":"Removed","removed":true`) {
		t.Errorf("a removed built-in is not listed as removed: %s", body)
	}
	if code, body := do("root", "POST", "/api/package-sources?host=nodejs.org", ""); code >= 300 || !AdminSites.PackageSources().Allowed(RootDB, "nodejs.org") {
		t.Fatalf("put back: %d %s", code, body)
	}
	if code, body := do("root", "POST", "/api/package-sources", `{"site":"https://Mirror.Example/simple/"}`); code >= 300 || !AdminSites.PackageSources().Allowed(RootDB, "mirror.example") {
		t.Fatalf("add: %d %s", code, body)
	}
	for _, bad := range []string{`{"site":"192.168.1.5"}`, `{"site":"203.0.113.9"}`, `{"site":"*.example.com"}`, `{"site":"localhost"}`} {
		if code, _ := do("root", "POST", "/api/package-sources", bad); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", bad, code)
		}
	}
	do("root", "DELETE", "/api/package-sources?host=pypi.org", "")
	do("root", "DELETE", "/api/package-sources?host=github.com", "")
	if code, body := do("root", "POST", "/api/package-sources/restore", ""); code >= 300 || !strings.Contains(body, "Put back 2 built-in package sources") {
		t.Fatalf("restore: %d %s", code, body)
	}
	if !AdminSites.PackageSources().Allowed(RootDB, "pypi.org") || !AdminSites.PackageSources().Allowed(RootDB, "mirror.example") {
		t.Error("restore lost a built-in or the added site")
	}
	if code, _ := do("root", "DELETE", "/api/package-sources?host=other.example", ""); code != http.StatusNotFound {
		t.Errorf("removing a site not on the list: %d, want 404", code)
	}
	var found bool
	for _, sec := range (&AdminApp{}).governanceSections() {
		if sec.Title == "Package sources" {
			found = true
		}
	}
	if !found {
		t.Error("the Package sources section is not on the admin page")
	}
}
