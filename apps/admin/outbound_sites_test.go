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
	for _, bad := range []string{`{"site":"169.254.169.254","value":"block"}`, `{"site":"paste.example","value":"ask"}`} {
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

// A whole domain is added from the same form with Covers, lists as its own
// row saying so, and its row's controls act on the domain, never on a site
// of the same name. Always allow on shared hosting is refused with why.
func TestTheAdminSiteListTakesAWholeDomain(t *testing.T) {
	adb := &DBase{Store: kvlite.MemStore()}
	adb.Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	prevAuth, prevRoot := AuthDB, RootDB
	AuthDB = func() Database { return adb }
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot })
	mux := http.NewServeMux()
	(&AdminApp{}).RegisterRoutes(mux, "")
	do := func(method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(adb, "root")})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}

	if code, body := do("POST", "/api/outbound-sites", `{"site":"*.Company.example","covers":"domain","value":"allow"}`); code >= 300 || AdminSites.Entry(RootDB, "company.example", true) != PolicyAllow {
		t.Fatalf("add a whole domain: %d %s", code, body)
	}
	if code, body := do("POST", "/api/outbound-sites", `{"site":"company.example","covers":"site","value":"block"}`); code >= 300 || AdminSites.Policy(RootDB, "company.example") != PolicyBlock {
		t.Fatalf("add the site of the same name: %d %s", code, body)
	}
	if code, body := do("POST", "/api/outbound-sites", `{"site":"github.io","covers":"domain","value":"allow"}`); code != http.StatusBadRequest || !strings.Contains(body, "shared hosting") {
		t.Errorf("Always allow on shared hosting: %d %s", code, body)
	}
	if code, _ := do("POST", "/api/outbound-sites", `{"site":"github.io","covers":"domain","value":"block"}`); code >= 300 {
		t.Fatalf("Never on shared hosting: %d", code)
	}
	if code, _ := do("POST", "/api/outbound-sites/policy?host=github.io&kind=domain", `{"_policy":"allow"}`); code != http.StatusBadRequest || AdminSites.Entry(RootDB, "github.io", true) != PolicyBlock {
		t.Errorf("switching shared hosting to Always allow: %d", code)
	}
	do("DELETE", "/api/outbound-sites?host=github.io&kind=domain", "")
	if AdminSites.Decision(RootDB, "hooks.company.example") != PolicyAllow {
		t.Error("the domain does not cover the sites under it")
	}
	code, body := do("GET", "/api/outbound-sites", "")
	if code != 200 || !strings.Contains(body, `"_id":"domain:company.example","host":"company.example","kind":"domain","covers":"Whole domain"`) ||
		!strings.Contains(body, `"_id":"site:company.example","host":"company.example","kind":"site","covers":"This site"`) {
		t.Fatalf("list: %d %s", code, body)
	}
	if code, body := do("POST", "/api/outbound-sites/policy?host=company.example&kind=domain", `{"_policy":"block"}`); code >= 300 || AdminSites.Entry(RootDB, "company.example", true) != PolicyBlock {
		t.Fatalf("switch the domain to Never: %d %s", code, body)
	}
	if code, _ := do("DELETE", "/api/outbound-sites?host=company.example&kind=domain", ""); code >= 300 || AdminSites.Entry(RootDB, "company.example", true) != "" || AdminSites.Policy(RootDB, "company.example") != PolicyBlock {
		t.Fatal("removing the domain must leave the site of the same name")
	}
	if code, _ := do("DELETE", "/api/outbound-sites?host=company.example&kind=domain", ""); code != http.StatusNotFound {
		t.Errorf("removing a domain not on the list: %d", code)
	}
}

// The list is a rule of the deployment's for everyone, so it sits on the
// Oversight tab with the others, not among the Tuning knobs.
func TestTheAdminSiteListIsOnOversight(t *testing.T) {
	found := false
	for _, s := range (&AdminApp{}).governanceSections() {
		if s.Title == "Sites Agents May Send To" {
			found = true
		}
	}
	if !found || sectionGroup["Sites Agents May Send To"] != "Oversight" {
		t.Errorf("the site list is not on the Oversight tab (built %v, tab %q)", found, sectionGroup["Sites Agents May Send To"])
	}
	for _, c := range tuningExtraPanes["Sign-in & security"] {
		if sub, ok := c.(ui.Subsection); ok && strings.Contains(sub.Title, "Sites Agents May Send To") {
			t.Error("the site list is still among the Tuning knobs too")
		}
	}
}

// The package sources through the real routes: an administrator only; two
// lists, built-in and added; a removed site leaves its list; adding a removed
// built-in brings it back to its own list; Restore defaults puts the
// built-ins back and keeps what was added; and what cannot be a source is
// refused. Restore posts no body, as the page's button does.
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
	ps := AdminSites.PackageSources()
	if code, _ := do("alice", "DELETE", "/api/package-sources?host=nodejs.org", ""); code < 400 || !ps.Allowed(RootDB, "nodejs.org") {
		t.Fatalf("a user who is not an administrator removed a source: %d", code)
	}
	if code, body := do("root", "GET", "/api/package-sources/builtin", ""); code != 200 || !strings.Contains(body, `"host":"registry.npmjs.org"`) {
		t.Fatalf("built-ins: %d %s", code, body)
	}
	if code, body := do("root", "DELETE", "/api/package-sources?host=nodejs.org", ""); code >= 300 || ps.Allowed(RootDB, "nodejs.org") {
		t.Fatalf("remove a built-in: %d %s", code, body)
	}
	if _, body := do("root", "GET", "/api/package-sources/builtin", ""); strings.Contains(body, "nodejs.org") {
		t.Errorf("a removed built-in is still on the list: %s", body)
	}
	if code, body := do("root", "POST", "/api/package-sources", `{"site":"https://Mirror.Example/simple/"}`); code >= 300 || !ps.Allowed(RootDB, "mirror.example") {
		t.Fatalf("add: %d %s", code, body)
	}
	if _, body := do("root", "GET", "/api/package-sources", ""); !strings.Contains(body, `"host":"mirror.example"`) || strings.Contains(body, "registry.npmjs.org") {
		t.Errorf("the added list holds the built-ins, or not the added site: %s", body)
	}
	if _, body := do("root", "GET", "/api/package-sources/builtin", ""); strings.Contains(body, "mirror.example") {
		t.Errorf("an added site is on the built-in list: %s", body)
	}
	if code, _ := do("root", "POST", "/api/package-sources", `{"site":"mirror.example"}`); code != http.StatusBadRequest {
		t.Errorf("adding a site already on the list: %d, want 400", code)
	}
	if code, body := do("root", "POST", "/api/package-sources", `{"site":"nodejs.org"}`); code >= 300 || !ps.Allowed(RootDB, "nodejs.org") {
		t.Fatalf("adding a removed built-in: %d %s", code, body)
	}
	if _, body := do("root", "GET", "/api/package-sources/builtin", ""); !strings.Contains(body, "nodejs.org") {
		t.Errorf("a built-in added back is not on the built-in list: %s", body)
	}
	for _, bad := range []string{`{"site":"192.168.1.5"}`, `{"site":"203.0.113.9"}`, `{"site":"*.example.com"}`, `{"site":"169.254.169.254"}`} {
		if code, _ := do("root", "POST", "/api/package-sources", bad); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", bad, code)
		}
	}
	do("root", "DELETE", "/api/package-sources?host=pypi.org", "")
	do("root", "DELETE", "/api/package-sources?host=github.com", "")
	if code, body := do("root", "POST", "/api/package-sources/restore", ""); code >= 300 || !strings.Contains(body, "Put back 2 built-in package sources") {
		t.Fatalf("restore: %d %s", code, body)
	}
	if !ps.Allowed(RootDB, "pypi.org") || !ps.Allowed(RootDB, "mirror.example") {
		t.Error("restore lost a built-in or the added site")
	}
	if code, body := do("root", "DELETE", "/api/package-sources?host=mirror.example", ""); code >= 300 || ps.Allowed(RootDB, "mirror.example") {
		t.Fatalf("remove an added site: %d %s", code, body)
	}
	if _, body := do("root", "GET", "/api/package-sources", ""); body != "[]\n" && body != "[]" {
		t.Errorf("a removed added site is still listed: %q", body)
	}
	if code, _ := do("root", "DELETE", "/api/package-sources?host=other.example", ""); code != http.StatusNotFound {
		t.Errorf("removing a site not on the list: %d, want 404", code)
	}
	var found bool
	for _, sec := range (&AdminApp{}).governanceSections() {
		if sec.Title == "Package Sources" {
			found = true
		}
	}
	if !found {
		t.Error("the Package sources section is not on the admin page")
	}
}
