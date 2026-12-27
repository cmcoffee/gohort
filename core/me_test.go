package core

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/core/gettingstarted"
	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/snugforge/kvlite"
)

// meFixture is a deployment with one account, behind the real middleware,
// and a browser signed in as it.
type meFixture struct {
	db  Database
	srv *httptest.Server
	b   *http.Client
}

func newMeFixture(t *testing.T) *meFixture {
	t.Helper()
	f := &meFixture{db: &DBase{Store: kvlite.MemStore()}}
	prevAuth, prevRoot := AuthDB, RootDB
	AuthDB = func() Database { return f.db }
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot })
	AuthSetUser(f.db, "pat.smith@example.test", "pw-pat-123", true)
	mux := http.NewServeMux()
	mux.HandleFunc(meNamePath, meNameHandler(f.db))
	mux.HandleFunc(meZonePath, meZoneHandler(f.db))
	mux.HandleFunc(meHideStartPath, meHideStartHandler(f.db))
	mux.HandleFunc(mePageTimingPath, mePageTimingHandler)
	mux.HandleFunc("/signup", SignupHandler(f.db))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "page "+r.URL.Path) })
	f.srv = httptest.NewServer(AuthMiddleware(f.db, mux))
	t.Cleanup(f.srv.Close)
	jar, _ := cookiejar.New(nil)
	u, _ := url.Parse(f.srv.URL)
	jar.SetCookies(u, []*http.Cookie{{Name: auth_cookie_name, Value: AuthCreateSession(f.db, "pat.smith@example.test")}})
	f.b = &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return f
}

func (f *meFixture) get(t *testing.T, path string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, f.srv.URL+path, nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,*/*;q=0.8")
	resp, err := f.b.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func (f *meFixture) post(t *testing.T, path, body string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", f.srv.URL)
	resp, err := f.b.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, string(out)
}

const mePat = "pat.smith@example.test"

// A name is optional: pages open without one, nothing asks first.
func TestAPageOpensWithoutAName(t *testing.T) {
	f := newMeFixture(t)
	if resp, body := f.get(t, "/orchestrate/?agent=a1"); resp.StatusCode != http.StatusOK || body != "page /orchestrate/" {
		t.Errorf("a page without a name: %d %q", resp.StatusCode, body)
	}
}

// The account page sets the name through /api/me/name, under the one rule,
// and a blank clears it, after which everyone reads the username alone.
func TestTheAccountPageSetsAndClearsTheName(t *testing.T) {
	f := newMeFixture(t)
	if _, body := f.get(t, meNamePath); !strings.Contains(body, `"display_name":""`) || !strings.Contains(body, `"username":"`+mePat+`"`) {
		t.Errorf("before: %s", body)
	}
	if resp, _ := f.post(t, meNamePath, `{"display_name":"  Pat   S. "}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("set: %d", resp.StatusCode)
	}
	if got := authDisplayName(f.db, mePat); got != "Pat S." {
		t.Errorf("stored %q", got)
	}
	if resp, _ := f.post(t, meNamePath, `{"display_name":"Pat\u0007"}`); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a name the rule refuses: %d", resp.StatusCode)
	}
	if resp, _ := f.post(t, meNamePath, `{"display_name":"  "}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("clear: %d", resp.StatusCode)
	}
	if got := authDisplayName(f.db, mePat); got != "" {
		t.Errorf("a blank left the name %q", got)
	}
	if bar := dashboardAuthBar(mePat); !strings.Contains(bar, `<span class="auth-user">`+mePat+`</span>`) {
		t.Errorf("with the name cleared the dashboard reads: %s", bar)
	}
}

// Signing up may give a name, or not; a name given is held to the rule.
func TestSigningUpMayGiveAName(t *testing.T) {
	f := newMeFixture(t)
	prevSignup := AuthSignupAllowed
	AuthSignupAllowed = func() bool { return true }
	t.Cleanup(func() { AuthSignupAllowed = prevSignup })
	anon := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	signup := func(email, name string) {
		form := url.Values{"display_name": {name}, "email": {email}, "password": {"pw-x-123"}, "confirm": {"pw-x-123"}}
		resp, err := anon.Post(f.srv.URL+"/signup", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	signup("lee@example.test", "")
	if u, ok := AuthGetUser(f.db, "lee@example.test"); !ok || u.DisplayName != "" {
		t.Errorf("without a name: %+v %v", u, ok)
	}
	signup("ana@example.test", " Ana ")
	if u, _ := AuthGetUser(f.db, "ana@example.test"); u.DisplayName != "Ana" {
		t.Errorf("with a name: %q", u.DisplayName)
	}
	signup("bad@example.test", "Bad\u0007")
	if _, ok := AuthGetUser(f.db, "bad@example.test"); ok {
		t.Error("an account was made with a name the rule refuses")
	}
}

// Pickers that name people show each as everyone else reads them: their name
// beside the username, the username alone while they have none.
func TestPickersNamePeopleBesideTheirUsername(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "pat@example.test", "pw-pat-123", false)
	AuthSetUser(db, "lee@example.test", "pw-lee-123", false)
	if err := authSetDisplayName(db, "pat@example.test", "Pat"); err != nil {
		t.Fatal(err)
	}
	got := string(UserCandidatesJSON(db, ""))
	if !strings.Contains(got, `{"value":"pat@example.test","label":"Pat (pat@example.test)"}`) ||
		!strings.Contains(got, `{"value":"lee@example.test","label":"lee@example.test"}`) {
		t.Errorf("candidates: %s", got)
	}
}

// The dashboard shows someone their name beside their username, as everyone
// else reads them.
func TestTheDashboardShowsYourNameBesideYourUsername(t *testing.T) {
	f := newMeFixture(t)
	authSetDisplayName(f.db, mePat, "Pat")
	if bar := dashboardAuthBar(mePat); !strings.Contains(bar, `<span class="auth-user">Pat (`+mePat+`)</span>`) {
		t.Errorf("with a name: %s", bar)
	}
}

// An account that has not chosen a zone follows its browser: the first
// report sets it, a later one moves it and says so, and a zone chosen on the
// account page stays put whatever a browser reports. A zone the browser
// cannot name changes nothing.
func TestTheTimezoneFollowsTheBrowserUntilOneIsChosen(t *testing.T) {
	f := newMeFixture(t)
	prevLocal := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = prevLocal })
	zone := func() (string, bool) {
		u, _ := AuthGetUser(f.db, mePat)
		return u.Timezone, u.TimezoneFromBrowser
	}
	said := func() []string {
		var titles []string
		for _, n := range notices.List(RootDB, mePat) {
			titles = append(titles, n.Title)
		}
		return titles
	}
	if resp, _ := f.post(t, meZonePath, `{"zone":"America/New_York"}`); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("report: %d", resp.StatusCode)
	}
	if tz, fromBrowser := zone(); tz != "America/New_York" || !fromBrowser {
		t.Fatalf("after the first report: %q %v", tz, fromBrowser)
	}
	if got := said(); len(got) != 1 || got[0] != "Your timezone is now America/New_York" {
		t.Errorf("moving off the server's zone was not said: %v", got)
	}
	if n := notices.List(RootDB, mePat); len(n) == 1 && !strings.Contains(n[0].Body, "in place of the server's zone (UTC)") {
		t.Errorf("the notice: %s", n[0].Body)
	}
	f.post(t, meZonePath, `{"zone":"America/New_York"}`)
	if got := said(); len(got) != 1 {
		t.Errorf("the same zone again said something: %v", got)
	}
	f.post(t, meZonePath, `{"zone":"Not/AZone"}`)
	if tz, _ := zone(); tz != "America/New_York" {
		t.Errorf("a zone the browser cannot name moved it to %q", tz)
	}
	f.post(t, meZonePath, `{"zone":"Europe/London"}`)
	if tz, _ := zone(); tz != "Europe/London" || len(said()) != 2 {
		t.Errorf("travelling: %q, %v", tz, said())
	}
	AuthSetUserTimezone(f.db, mePat, "Asia/Tokyo")
	f.post(t, meZonePath, `{"zone":"Europe/Paris"}`)
	if tz, fromBrowser := zone(); tz != "Asia/Tokyo" || fromBrowser {
		t.Errorf("a chosen zone was moved: %q %v", tz, fromBrowser)
	}
	// The first report, matching the server's zone, sets it and says nothing,
	// though the server's zone from the system is named "Local".
	time.Local = time.FixedZone("Local", 0)
	AuthSetUser(f.db, "lee@example.test", "pw-lee-123", false)
	authFollowBrowserZone(f.db, "lee@example.test", "UTC")
	if u, _ := AuthGetUser(f.db, "lee@example.test"); u.Timezone != "UTC" || len(notices.List(RootDB, "lee@example.test")) != 0 {
		t.Errorf("the server's own zone: %q, %d notices", u.Timezone, len(notices.List(RootDB, "lee@example.test")))
	}
}

// The getting-started card lists the steps that apply to whoever is looking,
// done ones ticked, and goes once every step is done or they hide it.
func TestTheGettingStartedCardShowsWhatAppliesUntilDone(t *testing.T) {
	f := newMeFixture(t)
	only := false
	gettingstarted.Register(gettingstarted.Step{ID: "zz-test-only", Order: 99, Title: "Only for some", Link: "/x/",
		Applies: func(*http.Request, string) bool { return only },
		Done:    func(string) bool { return false }})
	t.Cleanup(func() {
		gettingstarted.Register(gettingstarted.Step{ID: "zz-test-only", Applies: func(*http.Request, string) bool { return false }, Done: func(string) bool { return true }})
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: auth_cookie_name, Value: AuthCreateSession(f.db, mePat)})
	card := gettingStartedCard(req)
	if !strings.Contains(card, `<a href="/account/">Tell us your name</a>`) || strings.Contains(card, "Only for some") {
		t.Fatalf("the card: %s", card)
	}
	only = true
	if card := gettingStartedCard(req); !strings.Contains(card, "Only for some") {
		t.Error("a step that applies is missing")
	}
	only = false
	authSetDisplayName(f.db, mePat, "Pat")
	if card := gettingStartedCard(req); card != "" {
		t.Errorf("with every step done the card stays: %s", card)
	}
	authSetDisplayName(f.db, mePat, "")
	if card := gettingStartedCard(req); card == "" {
		t.Fatal("with a step to do there is no card")
	}
	if resp, _ := f.post(t, meHideStartPath, ``); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("hide: %d", resp.StatusCode)
	}
	if card := gettingStartedCard(req); card != "" {
		t.Errorf("hidden, the card stays: %s", card)
	}
}

// A slow dashboard load is one line in the server log, naming how long the
// page and each of its first requests waited in the browser before going out:
// returning to the dashboard from an app was sometimes seconds slow while the
// server answered in a fifth of one. Spaced out per person, and only for
// someone signed in.
func TestASlowDashboardLoadIsLogged(t *testing.T) {
	f := newMeFixture(t)
	lines := captureLog(t)
	pageTimingMu.Lock()
	delete(pageTimingLast, mePat)
	pageTimingMu.Unlock()
	report := `{"page":"dashboard","queued":3200,"first":3400,"html":3420,"ready":3600,"loaded":3900,
		"reqs":[{"u":"https://den.example.test/api/dashboard/items?band=apps","s":3700,"q":2100,"f":5850,"e":5860}]}`
	if resp, _ := f.post(t, mePageTimingPath, report); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("report: %d", resp.StatusCode)
	}
	got := strings.Join(*lines, "\n")
	for _, want := range []string{"[page-timing] dashboard loaded slowly for " + mePat, "the page waited 3200ms in the browser",
		"loaded 3900ms", "/api/dashboard/items started 3700ms, waited 2100ms in the browser, first byte 5850ms, done 5860ms"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "in the page:") || strings.Contains(got, "unloaded") || strings.Contains(got, "started running") {
		t.Errorf("a report with no marks named some: %s", got)
	}
	if strings.Contains(got, "band=apps") {
		t.Error("a request's query went into the log")
	}
	before := len(*lines)
	f.post(t, mePageTimingPath, report)
	if len(*lines) != before {
		t.Error("a second report seconds later was logged too")
	}
	pageTimingMu.Lock()
	delete(pageTimingLast, mePat)
	pageTimingMu.Unlock()
	marked := `{"page":"dashboard","queued":0,"first":160,"html":170,"ready":7100,"loaded":7200,"head":210,"body":7000,
		"cards":7050,"setup":7060,"script":7090,"paint":7150,"hidden":true,"shown":6900,"long":300,"longest":200,"left":9000}`
	f.post(t, mePageTimingPath, marked)
	got = strings.Join((*lines)[before:], "\n")
	for _, want := range []string{"loaded 7200ms; in the page: head started 210ms, body reached 7000ms, cards drawn 7050ms, setup done 7060ms, panel.js run 7090ms, first paint 7150ms",
		"the window was hidden as it loaded, first shown at 6900ms", "long tasks 300ms in all, the longest 200ms", "sent as it was left, at 9000ms"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "started running") {
		t.Errorf("a page whose head ran 40ms after it arrived was called late: %s", got)
	}

	// A page that sat for seconds after it arrived says so, with when the
	// page before it was unloaded, or that it gave no time.
	for _, c := range []struct {
		body string
		want []string
	}{
		{`{"page":"dashboard","first":200,"html":202,"ready":11886,"loaded":11887,"head":11825,"us":11790,"ue":11820}`,
			[]string{"it started running 11623ms after it arrived;", "the page before was unloaded from 11790ms to 11820ms"}},
		{`{"page":"dashboard","first":200,"html":202,"ready":11886,"loaded":11887,"head":11825}`,
			[]string{"it started running 11623ms after it arrived, and the page before gave no unload time"}},
	} {
		pageTimingMu.Lock()
		delete(pageTimingLast, mePat)
		pageTimingMu.Unlock()
		n := len(*lines)
		f.post(t, mePageTimingPath, c.body)
		got := strings.Join((*lines)[n:], "\n")
		for _, want := range c.want {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in:\n%s", want, got)
			}
		}
	}
	w := httptest.NewRecorder()
	mePageTimingHandler(w, httptest.NewRequest(http.MethodPost, mePageTimingPath, strings.NewReader(report)))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("someone signed out was heard: %d", w.Code)
	}
}

// The dashboard's script reads the browser's own timings after the page loads
// and sends them only when the page or its first data took over a second and a
// half, leaving out the requests that wait on purpose for news.
func TestTheDashboardReportsOnlyASlowLoad(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	js := strings.TrimSuffix(strings.TrimPrefix(pageTimingScript, "<script>"), "</script>")
	run := func(loaded, itemsEnd int) string {
		harness := `
var sent = null, onload = null;
global.window = {addEventListener: function(ev, fn) { if (ev === 'load') onload = fn; }};
global.setTimeout = function(fn) { fn(); };
global.fetch = function(url, opts) { sent = opts.body; return {then: function() {}}; };
global.performance = {getEntriesByType: function(kind) {
  if (kind === 'navigation') return [{fetchStart: 0, requestStart: 900, responseStart: 1000, responseEnd: 1010, domContentLoadedEventEnd: 1100, loadEventEnd: ` + itoaTest(loaded) + `}];
  return [
    {name: 'http://127.0.0.1/api/dashboard/items?band=apps', startTime: 1200, requestStart: 1250, responseStart: 1300, responseEnd: ` + itoaTest(itemsEnd) + `},
    {name: 'http://127.0.0.1/api/changes?since=1', startTime: 1200, requestStart: 1200, responseStart: 9000, responseEnd: 9000},
  ];
}};
window.performance = performance;
` + js + `
onload();
console.log(sent === null ? 'NONE' : sent);
`
		tmp := filepath.Join(t.TempDir(), "timing.js")
		os.WriteFile(tmp, []byte(harness), 0644)
		out, err := exec.Command("node", tmp).CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if got := run(1200, 1400); got != "NONE" {
		t.Errorf("a quick load was reported: %s", got)
	}
	got := run(1200, 4200)
	if !strings.Contains(got, `"queued":900`) || !strings.Contains(got, "/api/dashboard/items") || !strings.Contains(got, `"q":50`) {
		t.Errorf("a slow first request was not reported as it was: %s", got)
	}
	if strings.Contains(got, "/api/changes") {
		t.Errorf("a request that waits on purpose counted as slow: %s", got)
	}
}

// The page marks its own way through its load, and a slow load sends the
// marks: the browser's timings alone said only that the page arrived and was
// ready seconds apart. A page left before the report's four seconds sends as
// it goes, saying when; a quick one left sends nothing.
func TestTheDashboardSendsItsMarksAndReportsWhenLeft(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	marks := strings.TrimSuffix(strings.TrimPrefix(loadMarkScript, "<script>"), "</script>")
	js := strings.TrimSuffix(strings.TrimPrefix(pageTimingScript, "<script>"), "</script>")
	run := func(loaded, now int, leave bool) string {
		harness := `
var sent = [], on = {}, clock = 210;
global.document = {hidden: true, addEventListener: function(ev, fn) { on[ev] = fn; }};
global.window = {addEventListener: function(ev, fn) { on[ev] = fn; }};
global.setTimeout = function(fn) { fn(); };
global.fetch = function(url, opts) { sent.push(opts.body); return {then: function() {}}; };
global.performance = {now: function() { return clock; }, getEntriesByType: function(kind) {
  if (kind === 'navigation') return [{fetchStart: 0, requestStart: 10, responseStart: 160, responseEnd: 170, unloadEventStart: 180, unloadEventEnd: 195, domContentLoadedEventEnd: 7100, loadEventEnd: ` + itoaTest(loaded) + `}];
  if (kind === 'paint') return [{name: 'first-contentful-paint', startTime: 7150}];
  return [];
}};
window.performance = performance;
` + marks + `
clock = 300; document.hidden = false; on.visibilitychange();
clock = 7000;
` + js + `
clock = 7050; window.__loadMark('cards'); window.__loadMark('setup');
clock = 7090; window.__loadMark('script'); clock = 9999; window.__loadMark('cards');
clock = ` + itoaTest(now) + `;
if (` + map[bool]string{true: "true", false: "false"}[leave] + `) on.pagehide(); else on.load();
on.pagehide();
console.log(sent.length === 0 ? 'NONE' : sent.join(' | '));
`
		tmp := filepath.Join(t.TempDir(), "marks.js")
		os.WriteFile(tmp, []byte(harness), 0644)
		out, err := exec.Command("node", tmp).CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	got := run(7200, 7300, false)
	for _, want := range []string{`"head":210`, `"body":7000`, `"cards":7050`, `"setup":7050`, `"script":7090`,
		`"paint":7150`, `"hidden":true`, `"shown":300`, `"left":0`, `"us":180`, `"ue":195`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	if strings.Contains(got, " | ") {
		t.Errorf("one load sent twice: %s", got)
	}
	if got := run(0, 3000, true); !strings.Contains(got, `"left":3000`) || !strings.Contains(got, `"loaded":0`) {
		t.Errorf("a slow page left before it loaded did not report as it went: %s", got)
	}
	if got := run(0, 900, true); got != "NONE" {
		t.Errorf("a quick page left was reported: %s", got)
	}
}

// A dashboard that sat before its first line ran says how large the page
// before it was as it was left: in the desktop app the two share a thread,
// and every such stall so far followed a large agent page.
func TestASlowLoadSaysHowLargeThePageBeforeWas(t *testing.T) {
	var rep pageTimingReport
	if err := json.Unmarshal([]byte(`{"html":320,"head":3190,"before":{"p":"/orchestrate/","e":48000,"f":2,"fe":900}}`), &rep); err != nil {
		t.Fatal(err)
	}
	got := rep.inPage()
	for _, want := range []string{"it started running 2870ms after it arrived", "the page before (/orchestrate/) had 48000 elements and 2 frames holding 900 more"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in: %s", want, got)
		}
	}
	rep.Before = nil
	if strings.Contains(rep.inPage(), "page before (") {
		t.Error("a report with no page before named one")
	}
}

// The page left writes what the dashboard reads, under the same key.
func TestThePageBeforeIsWrittenWhereTheDashboardReadsIt(t *testing.T) {
	prelude, err := os.ReadFile("ui/assets/runtime/00_prelude.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prelude), "sessionStorage.setItem('ui-left-page'") || !strings.Contains(pageTimingScript, "sessionStorage.getItem('ui-left-page')") {
		t.Error("the page left and the dashboard do not agree on where its size is kept")
	}
}

// A page left while it was still being built says so: how long it had been
// open, that it had not finished loading, and how much it was still adding.
// A note from an older runtime has none of the three and claims none.
func TestASlowLoadSaysWhetherThePageBeforeWasStillBeingBuilt(t *testing.T) {
	var rep pageTimingReport
	if err := json.Unmarshal([]byte(`{"html":96,"head":2052,"before":{"p":"/an-app/","e":6577,"o":1100,"l":false,"a":4200}}`), &rep); err != nil {
		t.Fatal(err)
	}
	want := "it was left 1100ms after it opened, had not finished loading, and added 4200 elements in its last 2s"
	if got := rep.inPage(); !strings.Contains(got, want) {
		t.Errorf("missing %q in: %s", want, got)
	}
	rep.Before.Loaded = true
	if got := rep.inPage(); !strings.Contains(got, "had finished loading") || strings.Contains(got, "not finished") {
		t.Errorf("a loaded page read as unfinished: %s", got)
	}
	rep.Before.Open = 0
	if got := rep.inPage(); strings.Contains(got, "after it opened") {
		t.Errorf("a note with no open time claimed one: %s", got)
	}
}

// A slow load says how many animations the page before was running and how
// many followed a scroll position, and says nothing of them when that page
// could not count them.
func TestASlowLoadSaysHowManyAnimationsThePageBeforeRan(t *testing.T) {
	var rep pageTimingReport
	if err := json.Unmarshal([]byte(`{"html":96,"head":9562,"before":{"p":"/an-app/","e":6499,"o":3908044,"l":true,"a":0,"n":412,"s":380}}`), &rep); err != nil {
		t.Fatal(err)
	}
	want := "it was running 412 animations, 380 of them following a scroll position"
	if got := rep.inPage(); !strings.Contains(got, want) {
		t.Errorf("missing %q in: %s", want, got)
	}
	if err := json.Unmarshal([]byte(`{"html":96,"head":9562,"before":{"p":"/an-app/","e":6499,"o":3908044,"l":true,"a":0,"n":null,"s":0}}`), &rep); err != nil {
		t.Fatal(err)
	}
	if got := rep.inPage(); strings.Contains(got, "animations") {
		t.Errorf("a page that could not count them was reported as running some: %s", got)
	}
}

// A page left for good cancels its scroll-following animations itself, and
// the slow load after it says how many and how long that took; a page that
// cancelled none says nothing of it.
func TestASlowLoadSaysWhatCancellingThePageBeforesAnimationsTook(t *testing.T) {
	var rep pageTimingReport
	if err := json.Unmarshal([]byte(`{"html":96,"head":9562,"before":{"p":"/an-app/","e":6659,"o":2416981,"l":true,"a":0,"n":1539,"s":1537,"c":1537,"cm":8900}}`), &rep); err != nil {
		t.Fatal(err)
	}
	want := "it cancelled 1537 of those as it was left, which took 8900ms"
	if got := rep.inPage(); !strings.Contains(got, want) {
		t.Errorf("missing %q in: %s", want, got)
	}
	var kept pageTimingReport
	if err := json.Unmarshal([]byte(`{"html":96,"head":9562,"before":{"p":"/an-app/","e":6659,"o":2416981,"l":true,"a":0,"n":1539,"s":1537,"c":null,"cm":0}}`), &kept); err != nil {
		t.Fatal(err)
	}
	if got := kept.inPage(); strings.Contains(got, "cancelled") {
		t.Errorf("a page that cancelled nothing was reported as cancelling: %s", got)
	}
}

// A page left for good empties itself, and the slow load after it says how
// long that took; a page that did not empty itself says nothing of it.
func TestASlowLoadSaysHowLongThePageBeforeTookToEmpty(t *testing.T) {
	var rep pageTimingReport
	if err := json.Unmarshal([]byte(`{"html":92,"head":1971,"before":{"p":"/an-app/","e":6808,"o":479302,"l":true,"a":0,"n":1548,"s":1546,"c":1546,"cm":2,"em":1650}}`), &rep); err != nil {
		t.Fatal(err)
	}
	want := "it then emptied itself, which took 1650ms"
	if got := rep.inPage(); !strings.Contains(got, want) {
		t.Errorf("missing %q in: %s", want, got)
	}
	var kept pageTimingReport
	if err := json.Unmarshal([]byte(`{"html":92,"head":1971,"before":{"p":"/an-app/","e":6808,"o":479302,"l":true,"a":0,"em":null}}`), &kept); err != nil {
		t.Fatal(err)
	}
	if got := kept.inPage(); strings.Contains(got, "emptied") {
		t.Errorf("a page that did not empty itself was reported as emptying: %s", got)
	}
}

// The slow load after a page says what that page held that could pile up
// while it was open, and leaves out a count its browser could not keep.
func TestASlowLoadSaysWhatThePageBeforeHeld(t *testing.T) {
	var rep pageTimingReport
	if err := json.Unmarshal([]byte(`{"html":92,"head":1971,"before":{"p":"/an-app/","e":6808,"o":5932710,"l":true,"a":0,"h":{"wl":41,"dl":12,"top":"resize 30, keydown\n 9","iv":6,"to":14,"om":2,"or":7,"oi":0,"es":1,"ff":2}}}`), &rep); err != nil {
		t.Fatal(err)
	}
	got := rep.inPage()
	for _, want := range []string{
		"it held 41 listeners on the window and 12 on the document (most: resize 30, keydown 9)",
		"6 repeating timers and 14 waiting timeouts",
		"observers watching: 2 mutation, 7 resize, 0 intersection",
		"1 open event streams", "2 fetches waiting",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in: %s", want, got)
		}
	}
	var some pageTimingReport
	if err := json.Unmarshal([]byte(`{"html":92,"head":1971,"before":{"p":"/an-app/","e":6808,"o":1000,"l":true,"a":0,"h":{"wl":3,"dl":1,"top":"","or":2}}}`), &some); err != nil {
		t.Fatal(err)
	}
	got = some.inPage()
	if !strings.Contains(got, "it held 3 listeners on the window and 1 on the document, observers watching: 2 resize") {
		t.Errorf("a page with some counts was reported wrongly: %s", got)
	}
	for _, gone := range []string{"most:", "timers", "mutation", "event streams", "fetches"} {
		if strings.Contains(got, gone) {
			t.Errorf("a count the page did not keep was reported (%q): %s", gone, got)
		}
	}
	var old pageTimingReport
	if err := json.Unmarshal([]byte(`{"html":92,"head":1971,"before":{"p":"/an-app/","e":6808,"o":1000,"l":true,"a":0,"h":null}}`), &old); err != nil {
		t.Fatal(err)
	}
	if got := old.inPage(); strings.Contains(got, "held") {
		t.Errorf("a page that counted nothing was reported as holding: %s", got)
	}
}

// A page that added elements in its last two seconds says where they went,
// the three that took the most; a name is kept to one short line, and a
// page that added nothing, or ran an older runtime, names nowhere.
func TestASlowLoadSaysWhereThePageBeforesLastElementsWent(t *testing.T) {
	var rep pageTimingReport
	if err := json.Unmarshal([]byte(`{"html":101,"head":2605,"before":{"p":"/an-app/","e":7062,"o":456230,"l":true,"a":6396,"aw":[{"w":"div.ui-chat-messages","n":4100},{"w":"#rail\n","n":2000},{"w":"","n":200},{"w":"span","n":0},{"w":"`+strings.Repeat("y", 70)+`","n":90},{"w":"ul.more","n":6}]}}`), &rep); err != nil {
		t.Fatal(err)
	}
	want := "added 6396 elements in its last 2s (most into div.ui-chat-messages 4100, #rail 2000, " + strings.Repeat("y", 48) + " 90)"
	if got := rep.inPage(); !strings.Contains(got, want) {
		t.Errorf("missing %q in: %s", want, got)
	}
	rep.Before.Added = 0
	if got := rep.inPage(); strings.Contains(got, "most into") {
		t.Errorf("a page that added nothing named where: %s", got)
	}
	rep.Before.Added, rep.Before.AddedWhere = 6396, nil
	if got := rep.inPage(); strings.Contains(got, "most into") || !strings.Contains(got, "added 6396 elements in its last 2s") {
		t.Errorf("an older runtime named where: %s", got)
	}
}

// The dashboard forwards the page before's notes under the keys the report reads.
func TestTheDashboardForwardsHowThePageBeforeWasLeft(t *testing.T) {
	for _, want := range []string{"o:lp.open|0", "l:!!lp.loaded", "a:lp.added|0", "aw:Array.isArray(lp.addedWhere)?lp.addedWhere.slice(0,3):null", "n:lp.anims==null?null:lp.anims|0", "s:lp.scrolled|0", "c:lp.cancelled==null?null:lp.cancelled|0", "cm:lp.cancelMs|0", "em:lp.emptyMs==null?null:lp.emptyMs|0", `h:lp.held&&typeof lp.held==="object"?lp.held:null`} {
		if !strings.Contains(pageTimingScript, want) {
			t.Errorf("the dashboard's report does not forward %q", want)
		}
	}
}
