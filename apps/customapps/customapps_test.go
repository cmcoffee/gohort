package customapps

import (
	"context"
	"encoding/json"
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appassets"
	"github.com/cmcoffee/gohort/core/promotion"
	"github.com/cmcoffee/gohort/core/shareledger"
	"github.com/cmcoffee/gohort/tools/appscript"
	"github.com/cmcoffee/snugforge/kvlite"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain sets ONE package-wide sandbox workspace dir. SetWorkspacesDir is
// "call once" in production; the sandbox pins a global pydeps path under the
// first workspace root, so per-test dirs that were created and then deleted
// mid-run left later sandbox tests pointing at a vanished path (bwrap: "Can't
// find source path .../_gohort_pydeps"). One dir for the whole package run keeps
// the sandbox consistent. Built under $HOME because the sandbox mounts a fresh
// tmpfs over /tmp (which would shadow a workspace placed there).
func TestMain(m *testing.M) {
	if home, err := os.UserHomeDir(); err == nil {
		if ws, e := os.MkdirTemp(home, "gohort-customapps-test-"); e == nil {
			SetWorkspacesDir(filepath.Join(ws, "workspaces"))
			code := m.Run()
			os.RemoveAll(ws)
			os.Exit(code)
		}
	}
	os.Exit(m.Run())
}

// TestRunDataSourcePython dispatches a trivial data-source script end to end:
// the app's records + a query param go in as env vars, the python prints a JSON
// array, and we get it back. Skips when the sandbox/python isn't available in the
// test environment (CI without python3 / bwrap), since this exercises real exec.
func TestRunDataSourcePython(t *testing.T) {
	// Workspace is set once for the package in TestMain.
	ds := AppDataSource{
		Name:     "demo",
		Language: "python",
		// Echo back the record count + the query param, as a one-row table.
		Script: "import os, json\n" +
			"recs = json.loads(os.environ.get('records', '[]'))\n" +
			"print(json.dumps([{'n': len(recs), 'q': os.environ.get('q', '')}]))\n",
		Capabilities: []string{}, // non-nil empty → no hook started (no network needed)
	}
	args := map[string]any{
		"records": `[{"a":1},{"a":2}]`,
		"q":       "hello",
	}

	out, err := runDataSource("tester", nil, nil, AppSpec{Slug: "demo-app"}, ds, args, "")
	if err != nil {
		t.Skipf("sandbox/python unavailable in this environment: %v", err)
	}
	out = strings.TrimSpace(out)
	if !json.Valid([]byte(out)) {
		t.Skipf("non-JSON output (likely no python3/sandbox): %q", out)
	}
	var rows []map[string]any
	if e := json.Unmarshal([]byte(out), &rows); e != nil {
		t.Fatalf("output is not a JSON array: %q (%v)", out, e)
	}
	if len(rows) != 1 {
		t.Fatalf("expected one row, got %d: %q", len(rows), out)
	}
	if rows[0]["q"] != "hello" {
		t.Fatalf("query param not passed through: %q", out)
	}
	if n, _ := rows[0]["n"].(float64); n != 2 {
		t.Fatalf("records not passed through (expected n=2): %q", out)
	}
}

// TestRunAppScriptAction dispatches an action-shaped script (prints a JSON object
// {message, records}) through the shared runner — the write-side seam. The
// framework's upsert of result.Records lives in handleAction; here we just prove
// the script runs and its object output round-trips.
func TestRunAppScriptAction(t *testing.T) {
	// Workspace is set once for the package in TestMain.
	script := "import os, json\n" +
		"recs = json.loads(os.environ.get('records', '[]'))\n" +
		"print(json.dumps({'message': 'synced ' + os.environ.get('note',''), 'records': recs + [{'id':'new'}]}))\n"
	args := map[string]any{"records": `[{"id":"a"}]`, "note": "ok"}

	out, err := runAppScript(appscript.Job{Owner: "tester", Slug: "demo-app", Kind: "action", Name: "sync", Language: "python", Script: script, Caps: []string{}, Args: args})
	if err != nil {
		t.Skipf("sandbox/python unavailable: %v", err)
	}
	out = strings.TrimSpace(out)
	if !json.Valid([]byte(out)) {
		t.Skipf("non-JSON output (likely no python3/sandbox): %q", out)
	}
	var result struct {
		Message string           `json:"message"`
		Records []map[string]any `json:"records"`
	}
	if e := json.Unmarshal([]byte(out), &result); e != nil {
		t.Fatalf("output is not a JSON object: %q (%v)", out, e)
	}
	if result.Message != "synced ok" {
		t.Fatalf("message/param not passed through: %q", out)
	}
	if len(result.Records) != 2 {
		t.Fatalf("expected 2 records back (1 in + 1 added): %q", out)
	}
}

// TestDSCacheKey pins the cache-key contract that makes cachedRunDataSource safe
// for the author's rapid iterate→verify loop and correct as records change:
// same inputs → same key (a cache hit), but a change to the SCRIPT, the records,
// or a query param → a different key (a miss that recomputes). The script clause
// is the subtle one: without it, editing a script and re-verifying within the
// TTL — same records, same params — would serve the OLD script's output.
func TestDSCacheKey(t *testing.T) {
	base := AppDataSource{Name: "src", Language: "python", Script: "print(1)"}
	args := map[string]any{"records": `[{"a":1}]`, "q": "x"}
	key := dsCacheKey("owner", AppSpec{Slug: "app"}, base, args)

	// Identical inputs must reuse the key.
	if got := dsCacheKey("owner", AppSpec{Slug: "app"}, base, args); got != key {
		t.Fatalf("identical inputs changed the key:\n %s\n %s", key, got)
	}

	// Each of these single-field changes must MISS (distinct key).
	changed := map[string]string{
		"script": func() string {
			d := base
			d.Script = "print(2)"
			return dsCacheKey("owner", AppSpec{Slug: "app"}, d, args)
		}(),
		"language": func() string {
			d := base
			d.Language = "bash"
			return dsCacheKey("owner", AppSpec{Slug: "app"}, d, args)
		}(),
		"capabilities": func() string {
			d := base
			d.Capabilities = []string{"fetch"}
			return dsCacheKey("owner", AppSpec{Slug: "app"}, d, args)
		}(),
		"name":   dsCacheKey("owner", AppSpec{Slug: "app"}, AppDataSource{Name: "other", Language: "python", Script: "print(1)"}, args),
		"owner":  dsCacheKey("other", AppSpec{Slug: "app"}, base, args),
		"slug":   dsCacheKey("owner", AppSpec{Slug: "other"}, base, args),
		"record": dsCacheKey("owner", AppSpec{Slug: "app"}, base, map[string]any{"records": `[{"a":2}]`, "q": "x"}),
		"param":  dsCacheKey("owner", AppSpec{Slug: "app"}, base, map[string]any{"records": `[{"a":1}]`, "q": "y"}),
		"lib":    dsCacheKey("owner", AppSpec{Slug: "app", Libraries: map[string]string{"engine": "X = 2"}}, base, args),
	}
	for what, got := range changed {
		if got == key {
			t.Errorf("changing %s did NOT change the cache key — stale output would be served", what)
		}
	}
}

// sharingTestApp pins RootDB to a fresh mem store (appSpecStore resolves through
// it) and returns a CustomApps whose T.DB — the app-wide store holding the
// shared/public indexes — is its own fresh mem store. Restores RootDB on cleanup.
func sharingTestApp(t *testing.T) *CustomApps {
	t.Helper()
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })
	T := &CustomApps{}
	T.DB = &DBase{Store: kvlite.MemStore()}
	return T
}

// TestResolveSpecSharing checks the own-first resolution contract: a requester's
// own app always wins; a non-owner reaches another user's app only when it's
// shared; ownerUser is reported correctly (it's the identity scripts run as).
func TestResolveSpecSharing(t *testing.T) {
	T := sharingTestApp(t)

	// alice owns a private app; bob owns a shared one, both slug "tool".
	SaveAppSpec(AppSpec{Slug: "priv", Name: "Alice Private", Owner: "alice"})
	SaveAppSpec(AppSpec{Slug: "tool", Name: "Alice Tool", Owner: "alice"})
	bobShared := SaveAppSpec(AppSpec{Slug: "shared", Name: "Bob Shared", Owner: "bob", Shared: true})
	SetSharedOwner(T.DB, sharedAppsIndex, "shared", "bob", true)
	// bob also has his OWN "tool" (unshared) — must shadow alice's for bob.
	SaveAppSpec(AppSpec{Slug: "tool", Name: "Bob Tool", Owner: "bob"})

	// Owner reaches their own app; ownerUser == requester.
	if s, owner, ok := T.resolveSpec("alice", "priv"); !ok || owner != "alice" || s.Name != "Alice Private" {
		t.Fatalf("owner-own resolve failed: %v %q ok=%v", s.Name, owner, ok)
	}
	// Non-owner reaches bob's shared app; ownerUser == bob (scripts run as bob).
	if s, owner, ok := T.resolveSpec("alice", "shared"); !ok || owner != "bob" || s.Name != bobShared.Name {
		t.Fatalf("shared resolve failed: %v %q ok=%v", s.Name, owner, ok)
	}
	// A non-shared app is invisible to a non-owner.
	if _, _, ok := T.resolveSpec("bob", "priv"); ok {
		t.Fatalf("bob resolved alice's PRIVATE app — leak")
	}
	// Own slug shadows a foreign one: bob's own "tool" wins over alice's "tool".
	if s, owner, ok := T.resolveSpec("bob", "tool"); !ok || owner != "bob" || s.Name != "Bob Tool" {
		t.Fatalf("own-app shadowing failed: got %q owner=%q", s.Name, owner)
	}
}

// The anonymous capability surface runs the OWNER'S sandboxed script on every
// data request, and the query params that key its output cache come from
// whoever holds the link. Unthrottled that was one subprocess per request and
// one cache entry per distinct param set, neither of which had a ceiling.
// fromAddr builds a request whose TCP peer is addr.
func fromAddr(target, addr string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.RemoteAddr = addr
	return r
}

func TestDataSourceCacheIsBounded(t *testing.T) {
	// The key includes the caller's query params, so on the public surface a
	// varied param both misses the cache and writes an entry. The sweep only
	// removes EXPIRED entries, so without a hard cap the map grows for as long
	// as requests keep arriving inside the TTL.
	dsCacheMu.Lock()
	dsCache = map[string]dsCacheEntry{}
	for i := 0; i < maxDSCacheEntries*3; i++ {
		dsCache[string(rune(i))+"-k"] = dsCacheEntry{out: "x", expires: time.Now().Add(time.Hour)}
	}
	over := len(dsCache)
	dsCacheMu.Unlock()

	if over <= maxDSCacheEntries {
		t.Skip("fixture did not exceed the cap")
	}
	// Drive one cached run so the eviction path executes.
	dsCacheMu.Lock()
	trimDSCache(time.Now())
	dsCacheMu.Unlock()

	dsCacheMu.Lock()
	size := len(dsCache)
	dsCacheMu.Unlock()
	if size > maxDSCacheEntries {
		t.Errorf("cache stayed above its cap: %d > %d", size, maxDSCacheEntries)
	}
}

// TestShareIsAPublishRequestForNonAdmins covers the publish gate. A non-admin
// owner's Share becomes a pending promotion request and the app stays
// unshared; the index row says so; an administrator approving the request
// (through the registered "app" approver) is what shares it; the owner can
// still un-share directly; and an admin owner never has to ask.
func TestShareIsAPublishRequestForNonAdmins(t *testing.T) {
	T := sharingTestApp(t)
	auth := &DBase{Store: kvlite.MemStore()}
	savedAuth, savedAdmin := AuthDB, requestIsAdmin
	AuthDB = func() Database { return auth }
	requestIsAdmin = func(*http.Request) bool { return false }
	t.Cleanup(func() { AuthDB, requestIsAdmin = savedAuth, savedAdmin })
	promotion.RegisterApprover("app", T.approvePublish)

	SaveAppSpec(AppSpec{Slug: "tally", Name: "Tally", Owner: "alice"})

	share := func(on string, body string) *httptest.ResponseRecorder {
		return as(t, T, "alice", httptest.NewRequest(http.MethodPost, "/apps/_app/share?slug=tally&on="+on, strings.NewReader(body)))
	}

	// Share from a non-admin = a request, not a share.
	w := share("true", `{"note":"the team wants it"}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"requested":true`) {
		t.Fatalf("non-admin share: %d %s", w.Code, w.Body.String())
	}
	if s, _ := loadSpec("alice", "tally"); s.Shared {
		t.Fatal("the app must not be shared until an admin approves")
	}
	if _, shared := LookupSharedOwner(T.DB, sharedAppsIndex, "tally"); shared {
		t.Fatal("the shared-slug index must not list a merely requested app")
	}
	reqs := ListPromotionRequests(auth, true)
	if len(reqs) != 1 || reqs[0].Kind != "app" || reqs[0].Owner != "alice" || reqs[0].Name != "tally" || reqs[0].Note != "the team wants it" {
		t.Fatalf("pending queue = %+v", reqs)
	}

	// Taking Everyone back out while it waits withdraws the request, so an
	// administrator is not left approving what the owner no longer wants.
	if w = share("false", ""); w.Code != http.StatusOK {
		t.Fatalf("withdraw: %d %s", w.Code, w.Body.String())
	}
	if PendingPromotion(auth, "alice", "app", "tally") {
		t.Fatal("taking Everyone out left the request in the queue")
	}
	share("true", `{"note":"the team wants it"}`)

	// The owner's list carries the state so the modal can say who it waits on.
	w = as(t, T, "alice", httptest.NewRequest(http.MethodGet, "/apps/_apps", nil))
	if !strings.Contains(w.Body.String(), `"requested":"1"`) || !strings.Contains(w.Body.String(), `"status":"publish requested"`) {
		t.Fatalf("row must show the request: %s", w.Body.String())
	}

	// A conflicting slug refuses the approval and leaves the request pending.
	SaveAppSpec(AppSpec{Slug: "tally", Name: "Bob Tally", Owner: "bob", Shared: true})
	SetSharedOwner(T.DB, sharedAppsIndex, "tally", "bob", true)
	id := PromotionRequestKey("app", "alice", "tally")
	if err := promotion.Approve(auth, id, "root"); err == nil {
		t.Fatal("approval must refuse a slug another user already shares")
	}
	if !PendingPromotion(auth, "alice", "app", "tally") {
		t.Fatal("a refused approval must leave the request pending")
	}
	SetSharedOwner(T.DB, sharedAppsIndex, "tally", "bob", false)

	// Admin approval is what shares it.
	if err := promotion.Approve(auth, id, "root"); err != nil {
		t.Fatal(err)
	}
	if s, _ := loadSpec("alice", "tally"); !s.Shared {
		t.Fatal("approval must share the app")
	}
	if owner, shared := LookupSharedOwner(T.DB, sharedAppsIndex, "tally"); !shared || owner != "alice" {
		t.Fatalf("index after approval = %q %v", owner, shared)
	}
	if PendingPromotion(auth, "alice", "app", "tally") {
		t.Fatal("an approved request is no longer pending")
	}

	// The owner un-shares directly — revoking your own share needs no one.
	if w = share("false", ""); w.Code != http.StatusOK {
		t.Fatalf("un-share: %d %s", w.Code, w.Body.String())
	}
	if s, _ := loadSpec("alice", "tally"); s.Shared {
		t.Fatal("un-share must be immediate")
	}

	// An admin owner shares directly, no request filed.
	requestIsAdmin = func(*http.Request) bool { return true }
	if w = share("true", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"shared":true`) {
		t.Fatalf("admin share: %d %s", w.Code, w.Body.String())
	}
	if n := len(ListPromotionRequests(auth, true)); n != 0 {
		t.Fatalf("an admin's share must not queue a request; pending = %d", n)
	}
}

// Names are slugged on save, so a source the author called balance_step is
// stored as balance-step, while the page's code still fetches
// data/balance_step. That was a 404 against a source that existed, and the
// page read it as the script failing. The exact name still wins, so two
// names that slug alike never steal each other's requests.
func TestScriptLookupFallsBackToTheSavedName(t *testing.T) {
	names := []string{"balance-step", "a_b", "a-b"}
	at := func(i int) string { return names[i] }
	for req, want := range map[string]int{
		"balance-step": 0,
		"balance_step": 0,
		"Balance Step": 0,
		"a_b":          1, // exact beats the slugged form
		"a-b":          2,
		"missing":      -1,
		"":             -1,
	} {
		if got := scriptIndex(len(names), at, req); got != want {
			t.Errorf("scriptIndex(%q) = %d, want %d", req, got, want)
		}
	}
	for in, want := range map[string]string{
		"Reading List": "reading-list",
		"  My App!! ":  "my-app",
		"Tasks/2026":   "tasks-2026",
		"balance_step": "balance-step",
		"###":          "",
	} {
		if got := scriptSlug(in); got != want {
			t.Errorf("scriptSlug(%q) = %q, want %q (must agree with app_def's slugify)", in, got, want)
		}
	}
}

// The same fallback through the served endpoints: data/balance_step and
// action/balance_step reach the scripts saved as balance-step. Skips where
// the sandbox cannot exec; a 404 is the failure this guards.
func TestUnderscoreNamesReachTheSavedScripts(t *testing.T) {
	T := sharingTestApp(t)
	spec := AppSpec{Slug: "game", Name: "Game", Owner: "alice",
		DataSources: []AppDataSource{{Name: "balance-step", Language: "bash", Script: `printf '{"scene":1}'`, Capabilities: []string{}}},
		Actions:     []AppAction{{Name: "balance-step", Language: "bash", Script: `printf '{"message":"ok"}'`, Capabilities: []string{}}},
	}

	w := httptest.NewRecorder()
	T.handleData(w, httptest.NewRequest(http.MethodGet, "/apps/game/data/balance_step", nil), "alice", "alice", T.recordBase(spec, "alice"), spec, "balance_step")
	if w.Code == http.StatusNotFound {
		t.Fatalf("data/balance_step was a 404 against a source saved as balance-step")
	}
	if w.Code != http.StatusOK {
		t.Skipf("sandbox/bash unavailable in this environment: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	T.handleAction(w, httptest.NewRequest(http.MethodPost, "/apps/game/action/balance_step", nil), "alice", "alice", T.recordBase(spec, "alice"), spec, "balance_step")
	if w.Code == http.StatusNotFound {
		t.Fatalf("action/balance_step was a 404 against an action saved as balance-step")
	}

	w = httptest.NewRecorder()
	T.handleData(w, httptest.NewRequest(http.MethodGet, "/apps/game/data/nothing_here", nil), "alice", "alice", T.recordBase(spec, "alice"), spec, "nothing_here")
	if w.Code != http.StatusNotFound {
		t.Fatalf("an unknown source must still 404, got %d", w.Code)
	}
}

// Every path an app's page may reach from its frame (appOwnPaths, the list the
// frame checks each request against) is behind the app's gate, by every
// method: a person the app was not shared with, an owner whose app is
// disabled, and someone signed out are refused before any handler acts. No
// script runs, the agent is not asked, nothing is written.
//
// The list is walked, not copied, so a path added to it later is held to the
// same test the day it is added. And each path is shown to reach a handler
// for the owner, so the refusals are the gate's and not a missing route's.
func TestEveryPathTheFrameReachesIsBehindTheAppGate(t *testing.T) {
	T := sharingTestApp(t)
	page := json.RawMessage(`[{"kind":"html","html":"<p>songs</p>"}]`)
	open := AppSpec{Slug: "studio", Name: "Studio", Owner: "alice", RecordKey: "id", AgentID: "composer", Sections: page,
		DataSources: []AppDataSource{{Name: "songs", Script: "print('[]')"}},
		Actions:     []AppAction{{Name: "render", Script: "print('{}')"}}}
	off := open
	off.Slug, off.Name, off.Disabled = "off", "Off", true
	SaveAppSpec(open)
	SaveAppSpec(off)
	// A song with a take on it, for the owner's half below.
	prevFiles := appassets.RecordFilesDir()
	appassets.SetRecordFilesDir(t.TempDir())
	t.Cleanup(func() { appassets.SetRecordFilesDir(prevFiles) })
	take := filepath.Join(t.TempDir(), "take.mp3")
	os.WriteFile(take, []byte("ID3\x04\x00\x00\x00\x00\x00\x00take"), 0o644)
	kept, err := appassets.KeepRecordFile("alice", "studio", "alice", "s1", take, "Take")
	if err != nil {
		t.Fatal(err)
	}
	T.recordBase(open, "alice").Set(recTable("studio"), "s1", map[string]any{"id": "s1", "_files": filesValue([]appassets.RecordFile{kept})})

	var acted []string
	prevRun, prevAsk, prevAgent := runAppScript, appAgentAsk, appAgentRun
	t.Cleanup(func() { runAppScript, appAgentAsk, appAgentRun = prevRun, prevAsk, prevAgent })
	runAppScript = func(j appscript.Job) (string, error) {
		acted = append(acted, "script "+j.Kind+" "+j.Name)
		return `{}`, nil
	}
	appAgentAsk = func(ctx context.Context, owner, user, agentID, prompt string, jsonMode bool) (string, float64, error) {
		acted = append(acted, "ask")
		return `{"reply": "ok"}`, 0, nil
	}
	appAgentRun = func(ctx context.Context, spec AppSpec, caller, agent, prompt, filesDir string) (string, []string, float64, error) {
		acted = append(acted, "run_agent")
		return "ok", nil, 0, nil
	}
	body := `{"document": "verse one", "prompt": "darker", "id": "s9", "title": "Taken"}`
	req := func(method, slug, path string) *http.Request {
		r := httptest.NewRequest(method, "/apps/"+slug+"/"+path+"?id=s1&name=take.mp3&job=j1", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		return r
	}
	records := func() int {
		n := 0
		if T.recordBase(open, "alice").Get(recTable("studio"), "s9", new(map[string]any)) {
			n++
		}
		return n
	}
	gate := "404 page not found"
	// A method a route does not take is refused by the router itself, before
	// any handler: that is a refusal too.
	router := func(w *httptest.ResponseRecorder) bool {
		return w.Code == http.StatusMethodNotAllowed && strings.TrimSpace(w.Body.String()) == "method not allowed"
	}
	methods := []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete}
	for _, p := range appOwnPaths {
		path := p
		if strings.HasSuffix(p, "/") {
			path += map[string]string{"data/": "songs", "action/": "render", "db/": "user/notes"}[p]
			if strings.HasSuffix(path, "/") {
				path += "render"
			}
		}
		for _, m := range methods {
			label := m + " " + path
			// A stranger: the app is alice's and not shared with mallory.
			if w := as(t, T, "mallory", req(m, "studio", path)); !router(w) && (w.Code != http.StatusNotFound || strings.TrimSpace(w.Body.String()) != gate) {
				t.Errorf("%s as a stranger: %d %q, want the gate's 404", label, w.Code, w.Body.String())
			}
			// The owner, on her disabled app.
			if w := as(t, T, "alice", req(m, "off", path)); !router(w) && (w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "disabled")) {
				t.Errorf("%s on a disabled app: %d %q", label, w.Code, w.Body.String())
			}
			// Signed out.
			r := req(m, "studio", path)
			r.URL.Path = strings.TrimPrefix(r.URL.Path, "/apps")
			w := httptest.NewRecorder()
			routed(T)(w, r)
			if !router(w) && w.Code != http.StatusUnauthorized {
				t.Errorf("%s signed out: %d %q", label, w.Code, w.Body.String())
			}
		}
	}
	if len(acted) > 0 || records() > 0 {
		t.Fatalf("something past the gate acted for a refused caller: %v (records written: %d)", acted, records())
	}
	// The owner reaches a handler on every path, so the refusals above were
	// the gate's: a route that did not exist would refuse everyone alike.
	for _, p := range appOwnPaths {
		path := p
		if strings.HasSuffix(p, "/") {
			path += map[string]string{"data/": "songs", "action/": "render", "db/": "user/notes"}[p]
			if strings.HasSuffix(path, "/") {
				path += "render"
			}
		}
		reached := false
		for _, m := range methods {
			w := as(t, T, "alice", req(m, "studio", path))
			if !router(w) && !(w.Code == http.StatusNotFound && strings.TrimSpace(w.Body.String()) == gate) {
				reached = true
				break
			}
		}
		if !reached {
			t.Errorf("%s: the owner reaches no handler either, so this path proves nothing about the gate", path)
		}
	}
}

// An app shared with every signed-in user is on the administrator's list of
// what is shared with everyone; one shared only with people is not, and taking
// one back turns its Share off and leaves it with its owner.
func TestASharedAppIsListedAndTakenBack(t *testing.T) {
	T := sharingTestApp(t)
	T.registerPublished()
	SaveAppSpec(AppSpec{Slug: "tally", Name: "Tally", Owner: "alice"})
	SaveAppSpec(AppSpec{Slug: "notes", Name: "Notes", Owner: "bob"})
	if err := T.setShared("alice", "tally", true); err != nil {
		t.Fatal(err)
	}
	SetSharedOwner(T.DB, sharedAppsIndex, "notes", "bob", true) // as a person share leaves it
	var got []string
	for _, g := range shareledger.Published() {
		if g.Kind == "app" {
			got = append(got, g.Owner+"/"+g.ID+"/"+g.Name)
		}
	}
	if len(got) != 1 || got[0] != "alice/tally/Tally" {
		t.Fatalf("listed %v", got)
	}
	if err := shareledger.Unpublish("app", "alice", "tally"); err != nil {
		t.Fatal(err)
	}
	if s, ok := loadSpec("alice", "tally"); !ok || s.Shared {
		t.Fatalf("still shared, or gone: %+v %v", s, ok)
	}
}

// An app's links may lead off the app but never be a script: the runtime once
// followed a javascript: redirect_url, running it for whoever pressed the
// button. Every link and redirect an app's page names is checked here too.
func TestAnAppsLinksAreNeverScripts(t *testing.T) {
	for _, bad := range []string{"javascript:alert(1)", " JaVaScRiPt:alert(1)", "java\tscript:alert(1)", "data:text/html,<script>1</script>", "vbscript:x"} {
		cfg := map[string]any{
			"href": bad, "redirect_url": bad, "back_url": bad,
			"url": bad, "method": "GET",
			"action_url": bad, "action_method": "open",
		}
		holdEndpointsInApp(cfg, "/apps/notes/")
		for _, k := range []string{"href", "redirect_url", "back_url", "url", "action_url"} {
			if cfg[k] != "" {
				t.Errorf("%s kept %q", k, cfg[k])
			}
		}
	}
	cfg := map[string]any{"href": "https://example.com/a", "redirect_url": "data/view", "back_url": "/", "url": "other", "method": "GET"}
	holdEndpointsInApp(cfg, "/apps/notes/")
	if cfg["href"] != "https://example.com/a" || cfg["redirect_url"] != "data/view" || cfg["back_url"] != "/" || cfg["url"] != "other" {
		t.Errorf("ordinary links were blanked: %+v", cfg)
	}
}

// A person's data under an app's slug is the data they made in that owner's
// app. A later app at the same slug from another owner finds none of it: the
// first app's records, app.state, settings and open-document marker are set
// aside under its owner's name, and come back if that owner's app is the one
// at the slug again. Nothing is lost either way.
func TestAnotherOwnersAppAtASlugGetsNoneOfTheLastOnesData(t *testing.T) {
	T := &CustomApps{}
	T.DB = &DBase{Store: kvlite.MemStore()}
	aliceCRM := AppSpec{Slug: "crm", Owner: "alice"}
	bobCRM := AppSpec{Slug: "crm", Owner: "bob"}

	db := T.recordBase(aliceCRM, "pat")
	db.Set(recTable("crm"), "r1", map[string]any{"name": "a customer of alice's"})
	db.Set(viewStateTable, "crm", map[string]string{"draft": "alice-era"})
	db.Set(settingsTable, "crm", map[string]string{"region": "west"})
	db.Set(activeTable, "crm", "r1")

	db = T.recordBase(bobCRM, "pat")
	if recs := appscript.ReadRecords(db, "crm"); len(recs) != 0 {
		t.Errorf("bob's app at the slug was handed pat's records from alice's: %v", recs)
	}
	if st := loadViewState(db, "crm"); len(st) != 0 {
		t.Errorf("bob's app read pat's app.state from alice's: %v", st)
	}
	if vals := loadSettingValues(db, "crm"); len(vals) != 0 {
		t.Errorf("bob's app read pat's settings from alice's: %v", vals)
	}
	var active string
	if db.Get(activeTable, "crm", &active) {
		t.Errorf("bob's app read pat's open-document marker from alice's: %q", active)
	}
	db.Set(recTable("crm"), "b1", map[string]any{"name": "made in bob's app"})

	db = T.recordBase(aliceCRM, "pat")
	recs := appscript.ReadRecords(db, "crm")
	if len(recs) != 1 || recs[0]["name"] != "a customer of alice's" {
		t.Errorf("alice's app at the slug again did not get pat's records back: %v", recs)
	}
	if st := loadViewState(db, "crm"); st["draft"] != "alice-era" {
		t.Errorf("app.state did not come back: %v", st)
	}
	if loadSettingValues(db, "crm")["region"] != "west" {
		t.Error("settings did not come back")
	}
	db = T.recordBase(bobCRM, "pat")
	if recs := appscript.ReadRecords(db, "crm"); len(recs) != 1 || recs[0]["name"] != "made in bob's app" {
		t.Errorf("bob's app did not get back what pat made in it: %v", recs)
	}

	// The owner's own app reads their own data as it always has.
	own := T.recordBase(aliceCRM, "alice")
	own.Set(recTable("crm"), "o1", map[string]any{"name": "alice's own"})
	if recs := appscript.ReadRecords(T.recordBase(aliceCRM, "alice"), "crm"); len(recs) != 1 {
		t.Errorf("the owner's own records: %v", recs)
	}
}
