package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/cmcoffee/gohort/core/changes"
	"github.com/cmcoffee/gohort/core/textutil"
	"github.com/cmcoffee/gohort/core/webui"
)

// dashboardHTML renders the dashboard the way a browser gets it.
func dashboardHTML(t *testing.T) string {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/", nil)
	serve_dashboard(w, r, nil, nil, dashBands{}, false)
	return w.Body.String()
}

// rule returns the declaration block of the first CSS rule whose selector list
// contains sel, so a test asserts against THAT rule and not a substring that
// happens to appear elsewhere on the page.
func rule(t *testing.T, html, sel string) string {
	t.Helper()
	re := regexp.MustCompile(`(?s)(^|[\n,{}])\s*` + regexp.QuoteMeta(sel) + `\s*\{([^}]*)\}`)
	m := re.FindStringSubmatch(html)
	if m == nil {
		t.Fatalf("no CSS rule for %q on the dashboard", sel)
	}
	return m[2]
}

// A live row is badges + topic + status on one flex line, and a card-width
// column is about 320px wide. The label used to be flex:1 — basis 0, min-width auto — so
// once the badges and the status had taken the width it was handed whatever
// pixels were left, which was sometimes a handful. Text in a track that narrow
// wraps one character per line: the topic stacks on itself, the row grows far
// taller than the badges next to it, and the tail runs past the card's border.
func TestDashboardLiveRowCannotCrushTheLabel(t *testing.T) {
	html := dashboardHTML(t)

	item := rule(t, html, ".live-item")
	if !strings.Contains(item, "flex-wrap: wrap") {
		t.Error("the row must be allowed to become two lines; without wrap the label has nowhere to go but narrower")
	}

	label := rule(t, html, ".live-label")
	if strings.Contains(label, "flex: 1;") || strings.Contains(label, "flex: 1 1 0") {
		t.Error("a zero flex-basis is the crush: the label gets only leftover space")
	}
	if !strings.Contains(label, "min-width: 0") {
		t.Error("the label needs min-width: 0, or its content overflows the card instead of wrapping in it")
	}
	if !strings.Contains(label, "overflow-wrap: anywhere") {
		t.Error("a topic with no break opportunity must break anywhere rather than run out of the box")
	}

	badge := rule(t, html, ".live-badge")
	if !strings.Contains(badge, "flex: 0 0 auto") {
		t.Error("badges must not shrink; a nowrap badge that is shrunk clips its own word")
	}

	status := rule(t, html, ".live-status")
	if !strings.Contains(status, "min-width: 0") || !strings.Contains(status, "overflow-wrap: anywhere") {
		t.Error("the status is the other long string on the row and needs the same treatment")
	}
}

// A live card's rows are user content (a topic someone typed, an app name,
// later what another system said) going straight into innerHTML. An unescaped
// "<" opens a tag and eats the rest of the row, which looks exactly like a
// layout bug; and a link is kept only as a path here or an http(s) address,
// so a javascript: one from a source never runs.
func TestDashboardLiveRowEscapesUserText(t *testing.T) {
	html := dashboardHTML(t)
	at := strings.Index(html, "function liveRow")
	if at < 0 {
		t.Fatal("no live row builder on the page")
	}
	js := html[at:]
	js = js[:strings.Index(js, "\nfunction ")+1]
	for _, raw := range []string{"+ it.tag +", "+ it.status +", "+ label +", "+ it.href +"} {
		if strings.Contains(js, raw) {
			t.Errorf("user text interpolated raw into innerHTML: %s", raw)
		}
	}
	for _, want := range []string{"esc(it.tag)", "esc(it.status)", "esc(label)", "esc(it.href)", "https?"} {
		if !strings.Contains(js, want) {
			t.Errorf("expected %s in the live-row builder", want)
		}
	}
}

// The dashboard rail is not the only place a live row is drawn by hand. The
// floating ribbon on pages that don't render through core/ui has the same
// shape — badges, then a topic — inside a fixed 360px box, and it shipped with
// no rule for the label at all. It exists in two copies: webui's base.css, and
// an inlined duplicate in webapp_html.go for pages that don't pull base.css in.
// Both are checked here so a fix to one can't quietly leave the other behind.
func TestLiveRibbonRowCannotCrushTheLabel(t *testing.T) {
	for name, css := range map[string]string{
		"webui/static/base.css":   webui.BaseCSS(),
		"webapp_html.go (inline)": liveRibbonCSS,
	} {
		item := rule(t, css, "#webui-live-ribbon .item")
		if !strings.Contains(item, "flex-wrap: wrap") {
			t.Errorf("%s: the ribbon row must be allowed a second line", name)
		}
		label := rule(t, css, "#webui-live-ribbon .item .label")
		if !strings.Contains(label, "min-width: 0") || !strings.Contains(label, "overflow-wrap: anywhere") {
			t.Errorf("%s: the topic must wrap inside the ribbon rather than walk out through its border", name)
		}
		if !strings.Contains(label, "flex: 1 1 7rem") {
			t.Errorf("%s: without a flex floor the label takes whatever the badges leave over, which is sometimes nothing", name)
		}
		badge := rule(t, css, "#webui-live-ribbon .badge")
		if !strings.Contains(badge, "flex: 0 0 auto") || !strings.Contains(badge, "white-space: nowrap") {
			t.Errorf("%s: a badge that shrinks clips its own word", name)
		}
	}
}

// The bell rides a FIXED bar, so it follows you down the dashboard. The panel
// it opens has to follow too.
//
// It used to be absolutely positioned, which resolves against the page rather
// than the viewport: the bell came with you and the panel stayed pinned near
// the top of the document, so clicking it anywhere but the very top opened it
// off-screen above. Whatever anchors the button has to anchor what the button
// opens, and this pins that they agree.
func TestTheNotificationsPanelFollowsItsBell(t *testing.T) {
	css := dashboardPageSource(t)
	// Two-space indent picks the top-level rule; the four-space twins inside
	// the mobile media query only nudge the offsets.
	bar := cssBlock(css, "\n  .auth-bar {")
	panel := cssBlock(css, "\n  .notify-panel {")
	if bar == "" || panel == "" {
		t.Fatal("the auth bar or the notifications panel lost its rule")
	}
	if !strings.Contains(bar, "position: fixed") {
		t.Fatal("the auth bar is no longer fixed; this test's premise needs rechecking")
	}
	if !strings.Contains(panel, "position: fixed") {
		t.Error("the panel is not fixed while the bell that opens it is: " +
			"it will open off-screen for anybody who has scrolled")
	}
	// Above the bar, not below it: a panel under it would open behind the
	// controls it belongs to.
	if cssZIndex(t, panel) <= cssZIndex(t, bar) {
		t.Error("the panel no longer sits above the fixed bar it hangs from")
	}
}

// dashboardPageSource reads this package's dashboard template, which is a Go
// string rather than an asset — so the source is the only place to check it.
func dashboardPageSource(t *testing.T) string {
	t.Helper()
	// The page is an asset now; the Go file still draws the cards and bars.
	var src strings.Builder
	for _, f := range []string{"dashboard_page.go", "assets/dashboard_page.html"} {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("reading the dashboard page: %v", err)
		}
		src.Write(raw)
	}
	return src.String()
}

// cssBlock returns the declarations of the first rule opening with sel.
func cssBlock(src, sel string) string {
	i := strings.Index(src, sel)
	if i < 0 {
		return ""
	}
	rest := src[i+len(sel):]
	end := strings.Index(rest, "}")
	if end < 0 {
		return ""
	}
	return rest[:end]
}

// The dashboard draws its own bell, because it is hand-rolled HTML that never
// loads the runtime. Two copies of one control are already a liability; two
// copies that look different are worse, so the glyph is pinned to the same
// artwork the framework header uses.
func TestTheDashboardBellIsTheDrawnOne(t *testing.T) {
	src := dashboardPageSource(t)
	if strings.Contains(src, "\U0001F514") {
		t.Error("the dashboard bell is a platform-drawn emoji again: it renders at a " +
			"different size on every device and cannot be muted")
	}
	runtime, err := os.ReadFile(filepath.Join("ui", "assets", "runtime", "71_notice_bell.js"))
	if err != nil {
		t.Fatalf("reading the runtime bell: %v", err)
	}
	// The path data is the artwork. If one copy is redrawn and the other is
	// not, the same control looks like two controls.
	for _, d := range []string{
		"M32 6c-9 0-16 7-16 16v8c0 7-2 11-6 15-1 1 0 3 2 3h40c2 0 3-2 2-3-4-4-6-8-6-15v-8c0-9-7-16-16-16z",
		"M23 53h18c-1 6-4 9-9 9s-8-3-9-9z",
	} {
		if !strings.Contains(src, d) {
			t.Errorf("the dashboard bell no longer draws the shared artwork (%.20s...)", d)
		}
		if !strings.Contains(string(runtime), d) {
			t.Errorf("the header bell no longer draws the shared artwork (%.20s...)", d)
		}
	}
}

// A card's description is whatever its author typed, and an agent's often runs
// to a paragraph: every line made its card taller than the rest of its row. It
// is held to two lines, the featured card excepted, and the whole text rides on
// the card's title.
func TestACardDescriptionIsHeldToTwoLines(t *testing.T) {
	w := httptest.NewRecorder()
	long := strings.Repeat("Researches products across retailers and writes a buying guide. ", 6)
	serve_dashboard(w, httptest.NewRequest("GET", "/", nil),
		[]dashApp{{name: "Product Researcher", desc: long, path: "/agents/a1", group: "Agents"}}, nil, dashBands{}, false)
	html := w.Body.String()
	if desc := rule(t, html, ".card-desc"); !strings.Contains(desc, "max-height: calc(2 * 1lh)") || !strings.Contains(desc, "overflow: hidden") || !strings.Contains(desc, "animation: ui-cut-fade-y") {
		t.Errorf(".card-desc is not held to two lines: %s", desc)
	}
	if hero := rule(t, html, ".card.featured .card-desc"); !strings.Contains(hero, "max-height: none") {
		t.Errorf("the featured card's description should not be cut: %s", hero)
	}
	if !strings.Contains(html, `title="`+long+`"`) {
		t.Error("the card should carry its whole description as its title")
	}
}

// A live row on the dashboard goes back to the work itself, as the live pill
// does, and to the Monitor only when the work has no page of its own. Every
// row used to open the Monitor, so a running debate's row never led to it.
func TestALiveRowOpensTheWorkItself(t *testing.T) {
	withUsers(t)
	AuthSetUser(AuthDB(), "bo", "pw", false)
	AuthSetUserApps(AuthDB(), "bo", []string{"/notes"})
	work := []LiveEntry{
		{ID: "unit-own-page", Label: "a", App: "Notes", Path: "/notes", Owner: "bo"},
		{ID: "unit-cy-page", Label: "b", App: "Notes", Path: "/notes", Owner: "cy"},
	}
	RegisterLiveProvider(func() []LiveEntry { return work })
	t.Cleanup(func() { work = nil })
	AuthSetUser(AuthDB(), "cy", "pw", false)
	AuthSetUserApps(AuthDB(), "cy", []string{"/wiki"})
	host := dashboardHost{apps: []dashApp{{name: "Notes", path: "/notes", app: pinApp{}}}}
	rows := func(user string) []liveRow {
		w := httptest.NewRecorder()
		host.handleRunning(w, asUser(t, "/api/dashboard/running", user))
		var v liveView
		json.Unmarshal(w.Body.Bytes(), &v)
		return v.Rows
	}
	// Everyone's work is a row; where it goes is the viewer's reach.
	for _, r := range rows("bo") {
		if !strings.HasPrefix(r.Href, "/notes") {
			t.Errorf("work with a page bo can open: %+v", r)
		}
	}
	for _, r := range rows("cy") {
		if r.Href != "/monitor" {
			t.Errorf("work whose page cy cannot reach: %+v", r)
		}
	}
	if len(rows("bo")) != 2 || len(rows("cy")) != 2 {
		t.Errorf("everyone's work is listed: bo %+v, cy %+v", rows("bo"), rows("cy"))
	}
	if src := dashboardPageSource(t); !strings.Contains(src, "esc(it.href)") {
		t.Error("a live row does not link where its source says")
	}
}

// Running now is a readout, not a card: a section with its title and figures
// on the frame's line, no gear, the rows straight inside, marked while work
// runs. Its title leads to the Monitor only for whoever may open it, and the
// simple dashboard draws it the same way.
func TestRunningNowIsAReadoutNotACard(t *testing.T) {
	withUsers(t)
	band := liveBandHTML("Running now", "/monitor", `<div class="card live wide"></div>`)
	if strings.Contains(band, "band-gear") || !strings.Contains(band, `<a class="live-link" href="/monitor">Running now</a><span class="live-figs"></span>`) {
		t.Errorf("the readout: %s", band)
	}
	if strings.Contains(liveBandHTML("Running now", "", ""), "<a ") {
		t.Error("a readout with nowhere to go links anyway")
	}
	src := dashboardPageSource(t)
	for _, want := range []string{
		"card.closest('.live-band')",
		"band.classList.toggle('active', !!v.active)",
		"band.querySelector('.cluster-head .live-figs')",
		".live-band .cluster-head a { pointer-events: auto; }",
		".live-band .card.live > .card-name { display: none; }",
		"if (v.rows && v.rows.length) liveRows(body, v.rows);",
		"' data-id=\"' + esc(it.id) + '\"'",
		"if (el) el.replaceWith(fresh);",
		"this.classList.remove('arriving')",
		"var liveShows = 3;",
		"body.style.maxHeight = (last.offsetTop + last.offsetHeight + 1) + 'px';",
		"liveFit(body);\n  if (still) return;",
		"el.classList.add('leaving');",
		"el.style.transform = 'translateY(' + dy + 'px)';",
		"if (it.state === 'ended')",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("the page lost %q", want)
		}
	}
	AuthSetUser(AuthDB(), "bo", "pw", false)
	simple := simpleDashboardCards([]dashApp{runningCard(asUser(t, "/", "bo")), {name: "Notes", desc: "notes", path: "/notes", app: pinApp{}}})
	if !strings.Contains(simple, `<div class="cluster band live-band">`) || strings.Index(simple, "live-band") > strings.Index(simple, `href="/notes/"`) {
		t.Errorf("the simple dashboard does not lead with the readout: %s", simple)
	}
}

// keepsFinished is an app that keeps finished work, as the Monitor does, and
// is registered as the Monitor is: as an app, not as a bare web app.
type keepsFinished struct {
	mockHubApp
	done []LiveEntry
}

func (k *keepsFinished) RecentlyFinished(_ *http.Request, n int) []LiveEntry { return k.done }

// Running now lists the newest work first, so a run that starts comes in at
// the top and pushes the rest down; below it, the last ten that finished,
// from the app that keeps them, each row carrying its id so the page moves
// it rather than redrawing it. Work both running and finished is listed once,
// as running.
func TestRunningNowKeepsTheLastTenFinishedBelowTheNewest(t *testing.T) {
	withUsers(t)
	AuthSetUser(AuthDB(), "bo", "pw", false)
	saved := registeredApps
	t.Cleanup(func() { registeredApps = saved })
	var done []LiveEntry
	for i := 0; i < 13; i++ {
		done = append(done, LiveEntry{ID: fmt.Sprintf("unit-done-%d", i), App: "Notes", Label: fmt.Sprint(i), Status: "ended"})
	}
	done[0].ID = "unit-new-a" // still running: listed once, as running
	RegisterApp(&keepsFinished{mockHubApp: mockHubApp{path: "/keeps", label: "Keeps"}, done: done})
	running := []LiveEntry{{ID: "unit-old-a", Label: "old", App: "Notes", Owner: "bo"}}
	RegisterLiveProvider(func() []LiveEntry { return running })
	t.Cleanup(func() { running = nil })
	view := func() liveView {
		w := httptest.NewRecorder()
		dashboardHost{}.handleRunning(w, asUser(t, "/api/dashboard/running", "bo"))
		var v liveView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	view()
	time.Sleep(5 * time.Millisecond)
	running = append(running, LiveEntry{ID: "unit-new-a", Label: "new", App: "Notes", Owner: "bo"})
	var ids []string
	for _, r := range view().Rows {
		ids = append(ids, r.ID+":"+r.State)
		// Followed beside the dashboard, running or finished.
		if r.Panel == "" || r.Panel != r.Label {
			t.Errorf("%s opens as a page, not in the panel under its name (panel %q)", r.ID, r.Panel)
		}
	}
	want := "unit-new-a:running unit-old-a:running"
	for i := 1; i <= 10; i++ {
		want += fmt.Sprintf(" unit-done-%d:ended", i)
	}
	if got := strings.Join(ids, " "); got != want {
		t.Errorf("rows\n got %s\nwant %s", got, want)
	}
	if v := view(); !v.Active || len(v.Figures) != 1 || v.Figures[0].Value != 2 {
		t.Errorf("finished work is not counted as running: %+v", v.Figures)
	}
	running = running[:1]
	view()
	runningSeen.mu.Lock()
	_, held := runningSeen.at["unit-new-a"]
	runningSeen.mu.Unlock()
	if held {
		t.Error("work no longer running is still remembered as first seen")
	}
}

// Each row of Running now carries how long its work has run, for the page to
// tick before the status: when the work says it started, else since it was
// first seen running; a finished row its start and end; queued work, which
// has not started, nothing. The page draws it before the status, whole, in
// the format every page uses.
func TestRunningNowCarriesHowLong(t *testing.T) {
	withUsers(t)
	AuthSetUser(AuthDB(), "bo", "pw", false)
	saved := registeredApps
	t.Cleanup(func() { registeredApps = saved })
	began := time.Now().Add(-3 * time.Minute).Truncate(time.Second)
	ended := time.Now().Add(-time.Minute).Truncate(time.Second)
	RegisterApp(&keepsFinished{mockHubApp: mockHubApp{path: "/keeps-t", label: "Keeps"},
		done: []LiveEntry{{ID: "unit-t-done", App: "Notes", Label: "d", Status: "ended", Started: began, Ended: ended}}})
	running := []LiveEntry{
		{ID: "unit-t-says", Label: "a", App: "Notes", Owner: "bo", Started: began},
		{ID: "unit-t-quiet", Label: "b", App: "Notes", Owner: "bo"},
		{ID: "unit-t-queued", Label: "c", App: "Notes", Owner: "bo", Queued: true},
	}
	RegisterLiveProvider(func() []LiveEntry { return running })
	t.Cleanup(func() { running = nil })
	w := httptest.NewRecorder()
	dashboardHost{}.handleRunning(w, asUser(t, "/api/dashboard/running", "bo"))
	var v liveView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	rows := map[string]liveRow{}
	for _, r := range v.Rows {
		rows[r.ID] = r
	}
	if r := rows["unit-t-says"]; !r.Started.Equal(began) || !r.Ended.IsZero() {
		t.Errorf("running work that says when it started: %v, %v", r.Started, r.Ended)
	}
	if r := rows["unit-t-quiet"]; r.Started.IsZero() || time.Since(r.Started) > time.Minute {
		t.Errorf("running work that does not say counts from first seen: %v", r.Started)
	}
	if r := rows["unit-t-queued"]; !r.Started.IsZero() {
		t.Errorf("queued work has not started: %v", r.Started)
	}
	if r := rows["unit-t-done"]; !r.Started.Equal(began) || !r.Ended.Equal(ended) {
		t.Errorf("finished work carries its start and end: %v, %v", r.Started, r.Ended)
	}

	src := dashboardPageSource(t)
	at, status := strings.Index(src, `html += '<span class="live-time"`), strings.Index(src, `html += '<span class="live-status">'`)
	if at < 0 || status < 0 || at > status {
		t.Error("the page draws the time before the status")
	}
	if !strings.Contains(src, ".live-time {\n    flex: 0 0 auto; margin-left: auto; white-space: nowrap;") {
		t.Error("the time keeps whole and takes the push to the right edge")
	}
	if _, err := exec.LookPath("node"); err != nil {
		return
	}
	i := strings.Index(src, "function fmtElapsed(")
	end := strings.Index(src[i:], "\n}\n")
	if i < 0 || end < 0 {
		t.Fatal("fmtElapsed is gone from the page")
	}
	secs := []int{0, 41, 60, 65, 190, 3599, 3600, 3840, 90061}
	in, _ := json.Marshal(secs)
	out, err := exec.Command("node", "-e", src[i:i+end+2]+"console.log(JSON.stringify("+string(in)+".map(fmtElapsed)))").CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	var got []string
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	for k, n := range secs {
		if want := textutil.Elapsed(time.Duration(n) * time.Second); got[k] != want {
			t.Errorf("%ds: the dashboard writes %q, every other page %q", n, got[k], want)
		}
	}
}

// Running now follows the live topic, so a run that starts and ends between
// two polls is still seen: the card says which topic it follows, a card that
// follows none says nothing, and the page holds the change feed for it.
func TestRunningNowFollowsTheLiveFeed(t *testing.T) {
	withUsers(t)
	AuthSetUser(AuthDB(), "bo", "pw", false)
	var b strings.Builder
	renderLiveCard(&b, runningCard(asUser(t, "/", "bo")))
	if !strings.Contains(b.String(), ` data-follows="live" `) {
		t.Errorf("Running now does not follow the live feed: %s", b.String())
	}
	b.Reset()
	renderLiveCard(&b, dashApp{name: "Queue", path: "/q", live: "/q/api", sizes: []string{"wide"}})
	if strings.Contains(b.String(), "data-follows") {
		t.Errorf("a card that follows nothing says it does: %s", b.String())
	}
	src := dashboardPageSource(t)
	for _, want := range []string{
		"card.__load = load;",
		"fetch('/api/changes?wait=1&' + q",
		"if (primed && now !== seen[t]) {",
		"if (c.getAttribute('data-follows') === t && c.__load) c.__load();",
		"if (document.hidden) { if (abort) abort.abort(); return; }",
		"followChanges();",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("the page lost %q", want)
		}
	}
	found := false
	for _, pt := range pageTopics {
		found = found || pt.name == liveTopic && !pt.perUser
	}
	if !found {
		t.Error("the live topic is not one a page may follow")
	}
}

// waitsApp holds requests waiting on people, as orchestrate's approvals do.
type waitsApp struct {
	mockHubApp
	rows []LiveEntry
}

func (w *waitsApp) WaitingApprovals(*http.Request) (string, []LiveEntry) {
	return "/waits/requests", w.rows
}

// Waiting on you: a readout above Running now, only where an app holds
// requests and the viewer may open it, not drawn while nothing waits, amber
// while something does, and moved the moment a request is queued or answered.
func TestWaitingOnYouShowsWhatWaitsAndHidesWhenNothingDoes(t *testing.T) {
	withUsers(t)
	AuthSetUser(AuthDB(), "bo", "pw", false)
	AuthSetUser(AuthDB(), "cy", "pw", false)
	r := asUser(t, "/", "bo")
	if _, ok := waitingCard(r); ok {
		t.Fatal("a waiting card with no app holding requests")
	}
	saved := registeredApps
	t.Cleanup(func() { registeredApps = saved })
	app := &waitsApp{mockHubApp: mockHubApp{path: "/waits", label: "Waits"}}
	RegisterApp(app)
	AuthSetUserApps(AuthDB(), "bo", []string{"/waits"})
	AuthSetUserApps(AuthDB(), "cy", []string{"/notes"})
	if _, ok := waitingCard(asUser(t, "/", "cy")); ok {
		t.Error("someone who cannot open the app holding requests gets its readout")
	}
	a, ok := waitingCard(r)
	if !ok || !a.quiet || a.link != "/waits/requests" || a.follows != approvalsTopic || a.groupAt >= runningCard(r).groupAt {
		t.Fatalf("the waiting card, nothing waiting: %+v", a)
	}
	var b strings.Builder
	renderLiveCard(&b, a)
	if !strings.Contains(b.String(), ` quiet-empty"`) || !strings.Contains(b.String(), `data-follows="approvals"`) {
		t.Errorf("an empty readout is drawn: %s", b.String())
	}
	view := func() liveView {
		w := httptest.NewRecorder()
		dashboardHost{}.handleWaiting(w, asUser(t, "/api/dashboard/waiting", "bo"))
		var v liveView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := view(); !v.Quiet || v.Active || len(v.Rows) != 0 {
		t.Errorf("nothing waiting: %+v", v)
	}
	app.rows = []LiveEntry{{ID: "approval-1", App: "Editor → Briefing Bot", Label: "hand off: summarize", Status: "asked 2m ago", Href: "/waits/requests"}}
	if a, _ := waitingCard(r); a.quiet {
		t.Error("a readout with something waiting starts hidden")
	}
	v := view()
	if v.Quiet || !v.Active || v.Tone != "attention" || len(v.Rows) != 1 || v.Rows[0].State != "waiting" || v.Rows[0].Href != "/waits/requests" || v.Rows[0].Panel == "" || len(v.Figures) != 1 || v.Figures[0].Value != 1 {
		t.Errorf("one waiting: %+v", v)
	}
	app.rows[0].Label = "hand off: " + strings.Repeat("a long delegated task ", 100)
	if v := view(); len(v.Rows) != 1 || len(v.Rows[0].Label) > readoutLineMax+3 {
		t.Errorf("a long request fills the readout: %+v", v.Rows)
	}
	found := false
	for _, pt := range pageTopics {
		found = found || pt.name == approvalsTopic && pt.perUser
	}
	if !found {
		t.Error("a page may not follow its viewer's approvals")
	}
	topic := changes.ForUser(approvalsTopic, "bo")
	before, _ := changes.Version(topic)
	q := SaveAuthorization(AuthDB(), Authorization{Owner: "bo", Agent: "x", Brief: "y"})
	queued, _ := changes.Version(topic)
	DeleteAuthorization(AuthDB(), "bo", q.ID)
	answered, _ := changes.Version(topic)
	if before == queued || queued == answered {
		t.Errorf("the approvals topic did not move: %q %q %q", before, queued, answered)
	}
	src := dashboardPageSource(t)
	for _, want := range []string{
		".card.live.quiet-empty, .live-band:has(.card.live.quiet-empty) { display: none; }",
		".live-band.active.attention {",
		"band.classList.toggle('attention', v.tone === 'attention');",
		"card.classList.toggle('quiet-empty', !!v.quiet);",
		"liveActive[card.getAttribute('data-live')] = !!v.active && v.tone !== 'attention';",
		"else if (it.state === 'waiting') badge =",
		"if (it.panel && it.href) attrs += ' data-panel=\"' + esc(it.panel) + '\"';",
		"JSON.stringify([it.label, it.status, it.href, it.tag, it.state, it.panel, it.goto, it.you])",
		"t.closest('a.card[data-panel], a.live-item[data-panel]')",
		"item: pc.classList.contains('live-item')",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("the page lost %q", want)
		}
	}
}

// A row's dialog shows the work, and its Go to leaves for what is doing it:
// an owner's run opens its own view, not the conversation the owner rejoins,
// which Go to leaves for; someone else's run has no Go to; an app's work goes
// to the app's home; finished work keeps the Go to its keeper gives it.
func TestARowsGoToLeavesForWhatDoesTheWork(t *testing.T) {
	withUsers(t)
	saved := registeredApps
	t.Cleanup(func() { registeredApps = saved })
	RegisterApp(&keepsFinished{mockHubApp: mockHubApp{path: "/keeps2", label: "Keeps"}, done: []LiveEntry{
		{ID: "goto-done", App: "Helper", Label: "done", Goto: "/agents/?agent=a1"}}})
	running := []LiveEntry{
		{ID: "goto-mine", App: "Helper", Label: "mine", Owner: "dale", URL: "/monitor?run=goto-mine",
			OwnerURL: "/agents/?agent=a1&session=s1", Goto: "/agents/?agent=a1&session=s1"},
		{ID: "goto-theirs", App: "Other", Label: "theirs", Owner: "cy", URL: "/monitor?run=goto-theirs", Goto: "/agents/?agent=a2"},
		{ID: "goto-app", App: "Notes", Label: "app", Owner: "dale", Path: "/notes", URL: "/notes/live?id=n1"},
	}
	RegisterLiveProvider(func() []LiveEntry { return running })
	t.Cleanup(func() { running = nil })
	w := httptest.NewRecorder()
	dashboardHost{}.handleRunning(w, asUser(t, "/api/dashboard/running", "dale"))
	var v liveView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	rows := map[string]liveRow{}
	for _, r := range v.Rows {
		rows[r.ID] = r
	}
	if r := rows["goto-mine"]; r.Href != "/monitor?run=goto-mine" || r.Goto != "/agents/?agent=a1&session=s1" || r.GotoLabel != "Go to Helper" {
		t.Errorf("the owner's run: %+v", r)
	}
	if r := rows["goto-theirs"]; r.Goto != "" {
		t.Errorf("someone else's run offers Go to: %+v", r)
	}
	if r := rows["goto-app"]; r.Href != "/notes/live?id=n1" || r.Goto != "/notes/" || r.GotoLabel != "Go to Notes" {
		t.Errorf("an app's work: %+v", r)
	}
	if r := rows["goto-done"]; r.Goto != "/agents/?agent=a1" || r.GotoLabel != "Go to Helper" {
		t.Errorf("finished work: %+v", r)
	}
	src := dashboardPageSource(t)
	for _, want := range []string{"data-goto=", "go: go});"} {
		if !strings.Contains(src, want) {
			t.Errorf("the page lost %q", want)
		}
	}
}

// A held handoff carries the whole task it would hand over. Three of them, a
// couple of thousand characters each, filled a phone's screen with the
// Waiting on you readout. A row shows a line or so, cut at a word, and the
// page it opens has the words whole.
func TestWaitingRowIsCondensed(t *testing.T) {
	long := "hand off: [This is an autonomous scheduled fire.]\n\nRun a follow-up engagement cycle. " + strings.Repeat("Reply only to direct callouts on me. ", 60)
	got := readoutLine(long)
	if len(got) > readoutLineMax+3 || !strings.HasSuffix(got, "...") {
		t.Errorf("a long request is not cut to a line: %d bytes %q", len(got), got)
	}
	if strings.Contains(got, "\n") || strings.Contains(got, "  ") {
		t.Errorf("the cut keeps line breaks or runs of spaces: %q", got)
	}
	flat, body := strings.Join(strings.Fields(long), " "), strings.TrimSuffix(got, "...")
	if !strings.HasPrefix(flat, body) || len(body) >= len(flat) || flat[len(body)] != ' ' {
		t.Errorf("the cut lands mid-word: %q", got)
	}
	if strings.ContainsRune(got, '…') {
		t.Errorf("the cut uses the ellipsis character: %q", got)
	}
	if s := "hand off: summarize"; readoutLine(s) != s {
		t.Errorf("a short request is changed: %q", readoutLine(s))
	}
	multi := strings.Repeat("é", 200)
	if r := readoutLine(multi); !utf8.ValidString(r) {
		t.Errorf("the cut splits a character: %q", r)
	}
}
