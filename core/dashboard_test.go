package core

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

type pinApp struct{ pins []DashboardCard }

func (pinApp) WebPath() string                                   { return "/apps" }
func (pinApp) WebName() string                                   { return "My Apps" }
func (pinApp) WebDesc() string                                   { return "apps" }
func (pinApp) RegisterRoutes(*http.ServeMux, string)             {}
func (p pinApp) DashboardPinnable(*http.Request) []DashboardCard { return p.pins }

// hidesCard is an app that leaves its own card off one viewer's dashboard.
type hidesCard struct {
	pinApp
	from string
}

func (h hidesCard) WebCardHidden(r *http.Request) bool { return AuthCurrentUser(r) == h.from }

// Each person picks what their own dashboard shows: a card they hide is gone
// from their page only, a card of their own they switch on appears, and
// nothing outside what they may see can be switched.
func TestADashboardShowsWhatItsViewerPicked(t *testing.T) {
	withUsers(t)
	host := dashboardHost{apps: []dashApp{
		{name: "Notes", desc: "notes", path: "/notes", app: pinApp{}},
		{name: "My Apps", desc: "apps", path: "/apps", app: pinApp{pins: []DashboardCard{{Name: "Voidrunner", Desc: "a space RPG", Path: "/apps/voidrunner", Group: "My apps"}}}},
	}}
	items := func(user string) map[string]bool {
		w := httptest.NewRecorder()
		host.handleDashboardItems(w, asUser(t, "/api/dashboard/items", user))
		var got struct{ Records []dashItem }
		json.Unmarshal(w.Body.Bytes(), &got)
		out := map[string]bool{}
		for _, it := range got.Records {
			out[it.Path] = it.Shown
		}
		return out
	}
	show := func(user, path string, on bool) int {
		w := httptest.NewRecorder()
		body := `{"shown": false}`
		if on {
			body = `{"shown": true}`
		}
		r := asUser(t, "/api/dashboard/show?path="+path, user)
		r.Method, r.Body = http.MethodPost, io.NopCloser(strings.NewReader(body))
		host.handleDashboardShow(w, r)
		return w.Code
	}
	page := func(user string) string {
		w := httptest.NewRecorder()
		host.handleRoot(w, asUser(t, "/", user))
		return w.Body.String()
	}

	if got := items("dale"); !got["/notes"] || got["/apps/voidrunner"] {
		t.Fatalf("defaults: %v", got)
	}
	if code := show("dale", "/notes", false); code != http.StatusOK {
		t.Fatalf("hide: %d", code)
	}
	if code := show("dale", "/apps/voidrunner", true); code != http.StatusOK {
		t.Fatalf("pin: %d", code)
	}
	p := page("dale")
	if strings.Contains(p, `href="/notes/"`) || !strings.Contains(p, `href="/apps/voidrunner/"`) {
		t.Errorf("the page does not show what was picked")
	}
	if got := items("dale"); got["/notes"] || !got["/apps/voidrunner"] {
		t.Errorf("items after picking: %v", got)
	}
	if code := show("dale", "/apps/someone-elses", true); code != http.StatusNotFound {
		t.Errorf("a card the viewer cannot see was switched: %d", code)
	}
	if code := show("dale", "/notes", true); code != http.StatusOK || !items("dale")["/notes"] {
		t.Errorf("a hidden card could not be brought back")
	}
}

// A card moves within its section of the dashboard, the dashboard draws it
// there, and a move past the end of its section stays put.
func TestADashboardCardMovesWithinItsSection(t *testing.T) {
	withUsers(t)
	host := dashboardHost{apps: []dashApp{
		{name: "Alpha", desc: "a", path: "/alpha", app: pinApp{}},
		{name: "Beta", desc: "b", path: "/beta", app: pinApp{}},
		{name: "Gamma", desc: "c", path: "/gamma", app: pinApp{}},
	}}
	move := func(path, dir string) {
		w := httptest.NewRecorder()
		r := asUser(t, "/api/dashboard/move?path="+path+"&dir="+dir, "dale")
		r.Method = http.MethodPost
		host.handleDashboardMove(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("move %s %s: %d %s", path, dir, w.Code, w.Body.String())
		}
	}
	order := func() string {
		w := httptest.NewRecorder()
		host.handleRoot(w, asUser(t, "/", "dale"))
		page := w.Body.String()
		var seen []string
		for _, p := range []string{"/alpha/", "/beta/", "/gamma/"} {
			seen = append(seen, p)
		}
		sortByIndex(seen, page)
		return strings.Join(seen, " ")
	}
	if got := order(); got != "/alpha/ /beta/ /gamma/" {
		t.Fatalf("default: %s", got)
	}
	move("/gamma", "up")
	if got := order(); got != "/alpha/ /gamma/ /beta/" {
		t.Errorf("after gamma up: %s", got)
	}
	move("/alpha", "up")  // already first: stays
	move("/beta", "down") // already last: stays
	if got := order(); got != "/alpha/ /gamma/ /beta/" {
		t.Errorf("a move past the end changed the order: %s", got)
	}
}

// sortByIndex orders paths by where their card's link appears in page.
func sortByIndex(paths []string, page string) {
	idx := func(p string) int { return strings.Index(page, `href="`+p+`"`) }
	for i := 1; i < len(paths); i++ {
		for j := i; j > 0 && idx(paths[j]) < idx(paths[j-1]); j-- {
			paths[j], paths[j-1] = paths[j-1], paths[j]
		}
	}
}

type cardApp struct{ cards []DashboardCard }

func (cardApp) WebPath() string                                { return "/orchestrate" }
func (cardApp) WebName() string                                { return "Agents" }
func (cardApp) WebDesc() string                                { return "agents" }
func (cardApp) RegisterRoutes(*http.ServeMux, string)          {}
func (c cardApp) DashboardCards(*http.Request) []DashboardCard { return c.cards }

// The Customize page lists cards by kind: the dashboard's own apps first,
// then each source's group in the order the source declares, so a person
// finds an app under Apps, their own under My apps and an agent under
// Agents, whichever source made the card.
func TestTheCustomizePageGroupsCardsByKind(t *testing.T) {
	withUsers(t)
	host := dashboardHost{apps: []dashApp{
		{name: "Agents", desc: "agents", path: "/orchestrate", app: cardApp{cards: []DashboardCard{{Name: "Helper", Desc: "a published agent", Path: "/agents/helper", Group: "Agents", GroupOrder: 20}}}},
		{name: "My Apps", desc: "apps", path: "/apps", app: pinApp{pins: []DashboardCard{{Name: "Voidrunner", Desc: "a space RPG", Path: "/apps/voidrunner", Group: "My apps", GroupOrder: 10}}}},
		{name: "Notes", desc: "notes", path: "/notes", app: pinApp{}},
	}}
	w := httptest.NewRecorder()
	host.handleDashboardItems(w, asUser(t, "/api/dashboard/items", "dale"))
	var got struct{ Records []dashItem }
	json.Unmarshal(w.Body.Bytes(), &got)
	var groups []string
	for _, it := range got.Records {
		groups = append(groups, it.Group+":"+it.Name)
	}
	want := "Running Now:Running Now Apps:Agents Apps:My Apps Apps:Notes My apps:Voidrunner Agents:Helper"
	if s := strings.Join(groups, " "); s != want {
		t.Errorf("groups: %s", s)
	}
	for _, it := range got.Records {
		if it.Path == "/apps/voidrunner" && it.Note != "only on your dashboard" {
			t.Errorf("a card of the viewer's own does not say so: %q", it.Note)
		}
		if it.Path == "/agents/helper" && it.Note != "" {
			t.Errorf("a published card carries a note: %q", it.Note)
		}
	}
}

// The administrator's card is last on the dashboard and on the Customize
// page whatever else is there, and the arrows do not move anything past it.
func TestTheAdministratorCardStaysLast(t *testing.T) {
	withUsers(t)
	host := dashboardHost{apps: []dashApp{
		{name: "Administrator", desc: "admin", path: adminAppPath, app: pinApp{}, order: 99},
		{name: "Notes", desc: "notes", path: "/notes", app: pinApp{pins: []DashboardCard{{Name: "Voidrunner", Desc: "a space RPG", Path: "/apps/voidrunner", Group: "My apps", GroupOrder: 10}}}},
	}}
	w := httptest.NewRecorder()
	r := asUser(t, "/api/dashboard/show?path=/apps/voidrunner", "dale")
	r.Method, r.Body = http.MethodPost, io.NopCloser(strings.NewReader(`{"shown": true}`))
	host.handleDashboardShow(w, r)
	last := func(where string) string {
		w := httptest.NewRecorder()
		if where == "page" {
			host.handleRoot(w, asUser(t, "/", "dale"))
			paths := []string{"/notes/", "/apps/voidrunner/", adminAppPath + "/"}
			sortByIndex(paths, w.Body.String())
			return paths[len(paths)-1]
		}
		host.handleDashboardItems(w, asUser(t, "/api/dashboard/items", "dale"))
		var got struct{ Records []dashItem }
		json.Unmarshal(w.Body.Bytes(), &got)
		return got.Records[len(got.Records)-1].Path + "/"
	}
	for _, where := range []string{"page", "items"} {
		if got := last(where); got != adminAppPath+"/" {
			t.Errorf("%s: last card is %s, want the administrator", where, got)
		}
	}
	w = httptest.NewRecorder()
	r = asUser(t, "/api/dashboard/move?path="+adminAppPath+"&dir=up", "dale")
	r.Method = http.MethodPost
	host.handleDashboardMove(w, r)
	if got := last("page"); got != adminAppPath+"/" {
		t.Errorf("after a move: last card is %s, want the administrator", got)
	}
}

// A page listing the same things as dashboard cards (My Apps) shares the
// dashboard's one order: what it sets the dashboard draws, what the dashboard
// moves it reads, and cards it does not name stay where they were.
func TestAPageAndTheDashboardShareOneOrder(t *testing.T) {
	withUsers(t)
	pins := []DashboardCard{
		{Name: "Alpha", Path: "/apps/alpha", Group: "My apps"},
		{Name: "Beta", Path: "/apps/beta", Group: "My apps"},
		{Name: "Gamma", Path: "/apps/gamma", Group: "My apps"},
	}
	host := dashboardHost{apps: []dashApp{
		{name: "Notes", desc: "n", path: "/notes", app: pinApp{}},
		{name: "My Apps", desc: "a", path: "/apps", app: pinApp{pins: pins}},
	}}
	apps := []string{"/apps/alpha", "/apps/beta", "/apps/gamma"}
	myApps := func() string {
		var seen []string
		for _, a := range host.orderedCards(asUser(t, "/", "dale"), loadDashPrefs("dale")) {
			if strings.HasPrefix(a.path, "/apps/") {
				seen = append(seen, a.path)
			}
		}
		return strings.Join(seen, " ")
	}

	if got := strings.Join(DashboardOrderOf("dale", apps), " "); got != "/apps/alpha /apps/beta /apps/gamma" {
		t.Fatalf("with nothing placed, the given order should stand: %s", got)
	}
	SetDashboardOrderOf("dale", []string{"/apps/gamma", "/apps/alpha", "/apps/beta"})
	if got := myApps(); got != "/apps/gamma /apps/alpha /apps/beta" {
		t.Errorf("the dashboard does not draw the order the page set: %s", got)
	}

	// The dashboard's own move is read back by the page.
	w := httptest.NewRecorder()
	r := asUser(t, "/api/dashboard/move?path=/apps/beta&dir=up", "dale")
	r.Method = http.MethodPost
	host.handleDashboardMove(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("move: %d %s", w.Code, w.Body.String())
	}
	if got := strings.Join(DashboardOrderOf("dale", apps), " "); got != "/apps/gamma /apps/beta /apps/alpha" {
		t.Errorf("the page does not read the dashboard's move: %s", got)
	}

	// Setting the apps' order leaves every other card where it was.
	p := loadDashPrefs("dale")
	p.Order = []string{"/notes", "/apps/alpha", "/x", "/apps/beta"}
	saveDashPrefs("dale", p)
	SetDashboardOrderOf("dale", []string{"/apps/beta", "/apps/gamma", "/apps/alpha"})
	if got := strings.Join(loadDashPrefs("dale").Order, " "); got != "/notes /apps/beta /apps/gamma /apps/alpha /x" {
		t.Errorf("other cards moved: %s", got)
	}
}

type featuredApp struct{ pinApp }

func (featuredApp) WebFeatured() bool { return true }

type hubApp struct {
	pinApp
	order int
}

func (h hubApp) HubTab() (string, int) { return "hub", h.order }

func bandFixture() dashboardHost {
	return dashboardHost{apps: []dashApp{
		{name: "Home", desc: "home", path: "/home", app: featuredApp{}},
		{name: "Bridges", desc: "b", path: "/bridges", app: hubApp{order: 2}},
		{name: "Knowledge", desc: "k", path: "/knowledge", app: hubApp{order: 1}},
		{name: "Notes", desc: "n", path: "/notes", app: pinApp{}},
		{name: "Wiki", desc: "w", path: "/wiki", app: pinApp{}},
		{name: "Mail", desc: "m", path: "/mail", app: pinApp{}},
		{name: "My Apps", desc: "apps", path: "/apps", app: pinApp{pins: []DashboardCard{
			{Name: "Alpha", Desc: "a", Path: "/apps/alpha", Group: "My apps", GroupOrder: 10},
			{Name: "Beta", Desc: "b", Path: "/apps/beta", Group: "My apps", GroupOrder: 10},
		}}},
		{name: "Directory", desc: "d", path: "/orchestrate", app: cardApp{cards: []DashboardCard{{Name: "Helper", Desc: "an agent", Path: "/agents/helper", Group: "Agents", GroupOrder: 20}}}},
		{name: "Administrator", desc: "admin", path: adminAppPath, app: pinApp{}, order: 99},
	}}
}

func customizeBands(t *testing.T, host dashboardHost) string {
	t.Helper()
	w := httptest.NewRecorder()
	host.handleDashboardItems(w, asUser(t, "/api/dashboard/items", "dale"))
	var got struct{ Records []dashItem }
	json.Unmarshal(w.Body.Bytes(), &got)
	var out []string
	for _, it := range got.Records {
		out = append(out, it.Group+":"+it.Path)
	}
	return strings.Join(out, " ")
}

// The dashboard draws each section Customize lists as an outlined band of its
// own, in the same order: the featured card, the Orchestrator group, then a
// band per kind; the administrator's card comes after them all, in none.
func TestTheDashboardOutlinesTheSectionsCustomizeLists(t *testing.T) {
	withUsers(t)
	host := bandFixture()
	for _, path := range []string{"/apps/alpha", "/apps/beta", "/agents/helper"} {
		w := httptest.NewRecorder()
		r := asUser(t, "/api/dashboard/show?path="+path, "dale")
		r.Method, r.Body = http.MethodPost, io.NopCloser(strings.NewReader(`{"shown": true}`))
		host.handleDashboardShow(w, r)
	}
	want := "Featured:/home Running Now:/_running Orchestrator:/knowledge Orchestrator:/bridges " +
		"Apps:/orchestrate Apps:/mail Apps:/apps Apps:/notes Apps:/wiki " +
		"My apps:/apps/alpha My apps:/apps/beta Agents:/agents/helper :" + adminAppPath
	if got := customizeBands(t, host); got != want {
		t.Errorf("Customize bands:\n got  %s\n want %s", got, want)
	}
	w := httptest.NewRecorder()
	host.handleDashboardItems(w, asUser(t, "/api/dashboard/items", "dale"))
	var items struct{ Records []dashItem }
	json.Unmarshal(w.Body.Bytes(), &items)
	for _, it := range items.Records {
		if it.Fixed != (it.Path == adminAppPath) {
			t.Errorf("%s: fixed=%v; only the administrator's card stays put", it.Path, it.Fixed)
		}
	}

	w = httptest.NewRecorder()
	host.handleRoot(w, asUser(t, "/", "dale"))
	page := w.Body.String()
	at := func(s string) int { return strings.Index(page, s) }
	head := func(name string) string {
		return `<div class="cluster band"><div class="cluster-head"><span>` + name + `</span>`
	}
	for _, name := range []string{"Apps", "My apps", "Agents"} {
		if strings.Count(page, head(name)) != 1 {
			t.Errorf("the %s band is not drawn exactly once", name)
		}
	}
	// Running now is drawn as a readout: once, with no gear and no card
	// around its rows, between the featured card and the Orchestrator group.
	live := `<div class="cluster band live-band">`
	if strings.Count(page, live) != 1 {
		t.Error("Running now is not drawn exactly once as a live section")
	} else if band := page[at(live):at(`cluster-head"><span>Orchestrator`)]; strings.Contains(band, "band-gear") || !strings.Contains(band, ">Running Now<") {
		t.Errorf("Running now has a gear, or lost its title: %s", band)
	}
	if !(at(`href="/home/"`) < at(live) && at(live) < at(`cluster-head"><span>Orchestrator`) &&
		at(`cluster-head"><span>Orchestrator`) < at(head("Apps")) &&
		at(head("Apps")) < at(`href="/notes/"`) && at(`href="/notes/"`) < at(head("My apps")) &&
		at(head("My apps")) < at(`href="/apps/alpha/"`) && at(`href="/apps/alpha/"`) < at(head("Agents")) &&
		at(head("Agents")) < at(`href="/agents/helper/"`) && at(`href="/agents/helper/"`) < at(`href="`+adminAppPath+`/"`)) {
		t.Errorf("the bands, or the cards in them, are out of place")
	}
	if strings.Contains(page[at(`href="/agents/helper/"`):at(`href="`+adminAppPath+`/"`)], "cluster-head") {
		t.Errorf("the administrator's card was drawn in a band")
	}
}

// Dragging on Customize sets each band's order and nothing else: a card the
// list puts among another band's stays in its own, a path that is not one of
// the viewer's cards is not stored, and the administrator's card stays last.
func TestCustomizeOrdersEachBandAndNoCardLeavesIt(t *testing.T) {
	withUsers(t)
	host := bandFixture()
	order := func(user, body string) int {
		w := httptest.NewRecorder()
		r := asUser(t, "/api/dashboard/order", user)
		r.Method, r.Body = http.MethodPost, io.NopCloser(strings.NewReader(body))
		host.handleDashboardOrder(w, r)
		return w.Code
	}
	code := order("dale", `{"order":["/apps/beta","`+adminAppPath+`","/wiki","/nowhere","/mail","/apps/alpha","/notes"]}`)
	if code != http.StatusNoContent {
		t.Fatalf("saving the order: %d", code)
	}
	want := "Featured:/home Running Now:/_running Orchestrator:/knowledge Orchestrator:/bridges " +
		"Apps:/wiki Apps:/mail Apps:/notes Apps:/orchestrate Apps:/apps " +
		"My apps:/apps/beta My apps:/apps/alpha Agents:/agents/helper :" + adminAppPath
	if got := customizeBands(t, host); got != want {
		t.Errorf("after the drag:\n got  %s\n want %s", got, want)
	}
	if hasPath(loadDashPrefs("dale").Order, "/nowhere") {
		t.Error("a path that is not one of the viewer's cards was stored")
	}
	// The dashboard draws the same order.
	w := httptest.NewRecorder()
	host.handleRoot(w, asUser(t, "/", "dale"))
	paths := []string{"/notes/", "/mail/", "/wiki/"}
	sortByIndex(paths, w.Body.String())
	if got := strings.Join(paths, " "); got != "/wiki/ /mail/ /notes/" {
		t.Errorf("the dashboard draws %s", got)
	}

	w = httptest.NewRecorder()
	host.handleDashboardOrder(w, asUser(t, "/api/dashboard/order", "dale"))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("a GET was taken: %d", w.Code)
	}
	if code := order("", `{"order":[]}`); code != http.StatusUnauthorized {
		t.Errorf("nobody signed in: %d", code)
	}
}

// Ordering one band leaves the Orchestrator group in its tab order, on the
// dashboard and on Customize. The dashboard used to sort the group by tab
// order only while the person had no order at all, so a drag on My Apps
// reshuffled it by name.
func TestOrderingMyAppsLeavesTheOrchestratorGroupInTabOrder(t *testing.T) {
	withUsers(t)
	host := bandFixture()
	SetDashboardOrderOf("dale", []string{"/apps/beta", "/apps/alpha"})
	w := httptest.NewRecorder()
	host.handleRoot(w, asUser(t, "/", "dale"))
	paths := []string{"/bridges/", "/knowledge/"}
	sortByIndex(paths, w.Body.String())
	if got := strings.Join(paths, " "); got != "/knowledge/ /bridges/" {
		t.Errorf("the dashboard draws the group as %s", got)
	}
	if got := customizeBands(t, host); !strings.HasPrefix(got, "Featured:/home Running Now:/_running Orchestrator:/knowledge Orchestrator:/bridges ") {
		t.Errorf("Customize lists %s", got)
	}
}

func dashPage(t *testing.T, host dashboardHost, user string) string {
	t.Helper()
	w := httptest.NewRecorder()
	host.handleRoot(w, asUser(t, "/", user))
	return w.Body.String()
}

func dashPost(t *testing.T, h func(http.ResponseWriter, *http.Request), target, user, body string) int {
	t.Helper()
	w := httptest.NewRecorder()
	r := asUser(t, target, user)
	r.Method, r.Body = http.MethodPost, io.NopCloser(strings.NewReader(body))
	h(w, r)
	return w.Code
}

// Every section has a gear, the featured card on its corner, and a section
// with nothing switched on still gets its heading and gear. The first look
// counts every card already there as seen, so nothing is new at once; a card
// that arrives later is, on its section's gear and in its window, until the
// window is closed.
func TestEachSectionHasAGearThatMarksNewCards(t *testing.T) {
	withUsers(t)
	host := bandFixture()
	page := dashPage(t, host, "dale")
	for _, band := range []string{"Featured", "Orchestrator", "Apps", "My apps", "Agents"} {
		if !strings.Contains(page, `class="band-gear`) || !strings.Contains(page, `data-band="`+band+`"`) {
			t.Errorf("no gear for %s", band)
		}
	}
	if !strings.Contains(page, `<div class="hero-wrap"><button type="button" class="band-gear hero-gear" data-band="Featured"`) {
		t.Error("the featured card has no gear on its corner")
	}
	if !strings.Contains(page, `<div class="cluster band empty"><div class="cluster-head"><span>My apps</span>`) {
		t.Error("a section with nothing switched on was not drawn with its gear")
	}
	if strings.Contains(page, `<span class="band-new">`) {
		t.Error("cards already there on the first look read as new")
	}
	if strings.Contains(page, "/dashboard/customize") {
		t.Error("the page still links to Customize")
	}

	// A card that arrives later: an app shared with them.
	host.apps[6].app = pinApp{pins: append(host.apps[6].app.(pinApp).pins, DashboardCard{Name: "Gamma", Desc: "g", Path: "/apps/gamma", Group: "My apps", GroupOrder: 10})}
	if page := dashPage(t, host, "dale"); !strings.Contains(page, `data-band="My apps" title="Arrange My apps" aria-label="Arrange My apps">`) || !strings.Contains(page, `<span class="band-new">1 new</span>`) {
		t.Error("the new card is not counted on its section's gear")
	}
	w := httptest.NewRecorder()
	host.handleDashboardItems(w, asUser(t, "/api/dashboard/items?band=My+apps", "dale"))
	var got struct{ Records []dashItem }
	json.Unmarshal(w.Body.Bytes(), &got)
	var rows []string
	for _, it := range got.Records {
		rows = append(rows, it.Path+":"+it.Fresh)
	}
	if strings.Join(rows, " ") != "/apps/alpha: /apps/beta: /apps/gamma:new" {
		t.Errorf("the section's window lists %v", rows)
	}
	if code := dashPost(t, host.handleDashboardSeen, "/api/dashboard/seen?band=My+apps", "dale", ""); code != http.StatusNoContent {
		t.Fatalf("seen: %d", code)
	}
	if strings.Contains(dashPage(t, host, "dale"), `<span class="band-new">`) {
		t.Error("closing the window did not clear the new mark")
	}
}

// A section switched off takes its cards with it and is named at the foot,
// where it can be switched back on; a section the viewer does not have
// cannot be switched; and the Customize page sends people to the dashboard.
func TestASectionCanBeSwitchedOffAndBack(t *testing.T) {
	withUsers(t)
	host := bandFixture()
	dashPage(t, host, "dale")
	if code := dashPost(t, host.handleDashboardBand, "/api/dashboard/band?name=Apps", "dale", `{"shown": false}`); code != http.StatusNoContent {
		t.Fatalf("hide: %d", code)
	}
	page := dashPage(t, host, "dale")
	if strings.Contains(page, `href="/notes/"`) || strings.Contains(page, `<span>Apps</span>`) {
		t.Error("a hidden section was drawn")
	}
	if !strings.Contains(page, `<button type="button" class="band-show" data-band="Apps"`) {
		t.Error("a hidden section is not named at the foot")
	}
	if code := dashPost(t, host.handleDashboardBand, "/api/dashboard/band?name=Apps", "dale", `{"shown": true}`); code != http.StatusNoContent {
		t.Fatalf("show: %d", code)
	}
	if page := dashPage(t, host, "dale"); !strings.Contains(page, `href="/notes/"`) || strings.Contains(page, `class="band-show"`) {
		t.Error("the section did not come back")
	}
	if code := dashPost(t, host.handleDashboardBand, "/api/dashboard/band?name=Secrets", "dale", `{"shown": false}`); code != http.StatusNotFound {
		t.Errorf("a section the viewer does not have: %d", code)
	}
	w := httptest.NewRecorder()
	host.handleCustomize(w, asUser(t, "/dashboard/customize", "dale"))
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Errorf("Customize answered %d %q", w.Code, w.Header().Get("Location"))
	}
}

// The gear's window is the framework's own draggable table, narrowed to the
// section by the script, with the new mark and a switch per card; closing it
// counts the section as seen.
func TestTheGearWindowIsTheSharedTable(t *testing.T) {
	out := sectionWindowHTML()
	start := strings.Index(out, `type="application/json">`) + len(`type="application/json">`)
	end := strings.Index(out[start:], "</script>")
	var cfg map[string]any
	if err := json.Unmarshal([]byte(strings.ReplaceAll(out[start:start+end], `<\/`, "</")), &cfg); err != nil {
		t.Fatalf("the embedded table: %v", err)
	}
	if cfg["type"] != "table" || cfg["reorder_url"] != "/api/dashboard/order" || cfg["source"] != "/api/dashboard/items?band=" {
		t.Errorf("the table: %v", cfg)
	}
	for _, want := range []string{"encodeURIComponent(name)", "onClose:", "/api/dashboard/seen?band=", "/api/dashboard/band?name=", "insertBefore(css, document.head.querySelector('style'))"} {
		if !strings.Contains(out, want) {
			t.Errorf("the window's script is missing %q", want)
		}
	}
}

// Running now is a live card on everyone's dashboard, in place of the old
// side panel. Its name leads to the page that lists every session only for a
// viewer who may open it: one without it gets the name, not a link that
// refuses them.
func TestRunningNowLinksOnlyForWhoCanOpenIt(t *testing.T) {
	withUsers(t)
	AuthSetUser(AuthDB(), "bo", "pw", false)
	host := dashboardHost{}
	page := func(user string) string {
		w := httptest.NewRecorder()
		host.handleRoot(w, asUser(t, "/", user))
		return w.Body.String()
	}
	if p := page("dale"); !strings.Contains(p, `class="live-link" href="/monitor"`) {
		t.Error("an administrator is not offered the live sessions page")
	}
	p := page("bo")
	if strings.Contains(p, `href="/monitor"`) {
		t.Error("a viewer without the live sessions page is offered it")
	}
	if !strings.Contains(p, ">Running Now<") || !strings.Contains(p, `data-live="/api/dashboard/running"`) {
		t.Error("the running card is missing")
	}
	if strings.Contains(p, "live-panel") || strings.Contains(p, "%LIVEHEAD%") {
		t.Error("the old side panel is still on the page")
	}
	// It stands in for the panel someone already had: never New to a person
	// whose dashboard took its baseline before it arrived.
	saveDashPrefs("bo", dashPrefs{SeenInit: true})
	p = page("bo")
	if at := strings.Index(p, ">Running Now<"); at < 0 || strings.Contains(p[at:at+200], "card-new") {
		t.Error("the running card is marked New")
	}
}

// A live card is drawn at the size its person chose from the gear, among the
// sizes it takes, else at its first. Only a live card has a size, and only
// one it takes.
func TestALiveCardTakesTheSizeItsPersonChose(t *testing.T) {
	withUsers(t)
	AuthSetUser(AuthDB(), "bo", "pw", false)
	AuthSetUserApps(AuthDB(), "bo", []string{"/orchestrate", "/notes"})
	const path = "/orchestrate/queue"
	host := dashboardHost{apps: []dashApp{{name: "Agents", desc: "agents", path: "/orchestrate", app: cardApp{cards: []DashboardCard{
		{Name: "Queue", Desc: "what waits", Path: path, Group: "Watching", Live: "/orchestrate/api/queue", LiveSizes: []string{"wide", "card"}},
	}}}, {name: "Notes", desc: "notes", path: "/notes", app: pinApp{}}}}
	page := func() string {
		w := httptest.NewRecorder()
		host.handleRoot(w, asUser(t, "/", "bo"))
		return w.Body.String()
	}
	size := func(path, body string) int {
		r := asUser(t, "/api/dashboard/size?path="+url.QueryEscape(path), "bo")
		r.Method = http.MethodPost
		r.Body = io.NopCloser(strings.NewReader(body))
		w := httptest.NewRecorder()
		host.handleDashboardSize(w, r)
		return w.Code
	}
	if p := page(); !strings.Contains(p, `class="card live wide" data-kind="made" data-live="/orchestrate/api/queue"`) {
		t.Fatal("the live card does not start wide")
	}
	if c := size(path, `{"size":"card"}`); c != http.StatusOK {
		t.Fatalf("choosing card size: %d", c)
	}
	if p := page(); strings.Contains(p, `class="card live wide" data-kind="made" data-live="/orchestrate/api/queue"`) || !strings.Contains(p, `data-size="card"`) {
		t.Error("the card size was not kept")
	}
	if c := size(path, `{"size":"huge"}`); c != http.StatusBadRequest {
		t.Errorf("a size the card does not take: %d", c)
	}
	if c := size("/nowhere", `{"size":"wide"}`); c != http.StatusBadRequest {
		t.Errorf("a card that is not there: %d", c)
	}
	// Running now takes one size, so it offers no choice.
	if c := size(runningCardPath, `{"size":"card"}`); c != http.StatusBadRequest {
		t.Errorf("Running now took the card size: %d", c)
	}
	w := httptest.NewRecorder()
	host.handleDashboardItems(w, asUser(t, "/api/dashboard/items?band=Watching", "bo"))
	if b := w.Body.String(); !strings.Contains(b, `"sizable":true`) || !strings.Contains(b, `"size":"card"`) {
		t.Errorf("the gear does not offer the size: %s", b)
	}
}

// The running card is the work /api/live shows the viewer, less what a
// parent spawned, counted as running and queued; the logo beats only while
// something runs.
func TestTheRunningCardCountsWhatIsUnderWay(t *testing.T) {
	withUsers(t)
	AuthSetUser(AuthDB(), "bo", "pw", false)
	running := []LiveEntry{}
	RegisterLiveProvider(func() []LiveEntry { return running })
	t.Cleanup(func() { running = nil })
	host := dashboardHost{}
	view := func() liveView {
		w := httptest.NewRecorder()
		host.handleRunning(w, asUser(t, "/api/dashboard/running", "bo"))
		var v liveView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := view(); v.Active || len(v.Rows) != 0 || v.Empty == "" {
		t.Errorf("nothing running: %+v", v)
	}
	running = []LiveEntry{
		{ID: "unit-running-a", Label: "a", App: "Notes", Owner: "bo"},
		{ID: "unit-running-b", Label: "b", App: "Notes", Queued: true, Owner: "bo"},
		{ID: "unit-running-c", Label: "c", App: "Notes", Spawned: true, Owner: "bo"},
	}
	v := view()
	if !v.Active || len(v.Rows) != 2 || len(v.Figures) != 2 || v.Figures[0].Value != 1 || v.Figures[1].Value != 1 {
		t.Errorf("one running, one queued, one spawned: %+v", v)
	}
	// Work with no page of its own opens the Monitor.
	if v.Rows[0].Href != "/monitor" {
		t.Errorf("a row with no page of its own leads to %q", v.Rows[0].Href)
	}
	running = running[1:2]
	if v := view(); v.Active || v.Rows[0].State != "queued" {
		t.Errorf("only something queued: %+v", v)
	}
}

// teamCardApp is a card source that also says what is shared with each team.
type teamCardApp struct {
	cardApp
	shared map[string][]DashboardCard
}

func (c teamCardApp) TeamDashboardCards(team string) []DashboardCard { return c.shared[team] }

// teamFixture is a dashboard with two apps, an agent and a team-shared app,
// and bea, who is not an administrator, on the teams given.
func teamFixture(t *testing.T, teams ...AppGroup) dashboardHost {
	t.Helper()
	withUsers(t)
	db := AuthDB()
	AuthSetUser(db, "bea", "pw", false)
	u, _ := AuthGetUser(db, "bea")
	for _, g := range teams {
		saved, err := SaveAppGroup(db, g)
		if err != nil {
			t.Fatal(err)
		}
		u.Groups = append(u.Groups, saved.ID)
		dale, _ := AuthGetUser(db, "dale")
		dale.Groups = append(dale.Groups, saved.ID)
		db.Set(AuthTable, "user:dale", dale)
	}
	db.Set(AuthTable, "user:bea", u)
	agent := DashboardCard{Name: "Helper", Desc: "an agent", Path: "/agents/helper", Group: "Agents", GroupOrder: 20}
	app := DashboardCard{Name: "Tally", Desc: "counts", Path: "/apps/tally", Group: "Apps"}
	return dashboardHost{apps: []dashApp{
		{name: "Notes", desc: "n", path: "/notes", app: pinApp{}},
		{name: "Wiki", desc: "w", path: "/wiki", app: pinApp{}},
		{name: "Directory", desc: "d", path: "/orchestrate", app: teamCardApp{
			cardApp: cardApp{cards: []DashboardCard{agent, app}},
			shared:  map[string][]DashboardCard{"t1": {app, agent}},
		}},
		{name: "Administrator", desc: "admin", path: adminAppPath, app: pinApp{}, order: 99},
	}}
}

func pageFor(t *testing.T, host dashboardHost, user string) string {
	t.Helper()
	w := httptest.NewRecorder()
	host.handleRoot(w, asUser(t, "/", user))
	return w.Body.String()
}

// A member of a team with the simple dashboard sees their agents, then their
// apps, under two plain headings: no outlined sections, no gears.
func TestATeamCanGiveItsMembersTheSimpleDashboard(t *testing.T) {
	host := teamFixture(t, AppGroup{ID: "t1", Name: "Desk", Apps: []string{"/notes", "/wiki"}, SimpleDashboard: true})
	p := pageFor(t, host, "bea")
	at := func(s string) int { return strings.Index(p, s) }
	if strings.Contains(p, `class="cluster band"`) || strings.Contains(p, `class="band-gear"`) {
		t.Error("the simple dashboard drew a section frame or a gear")
	}
	agents, apps := at(`<h2 class="simple-head">Agents</h2>`), at(`<h2 class="simple-head">Apps</h2>`)
	if agents < 0 || apps < 0 || !(agents < at(`href="/agents/helper/"`) && at(`href="/agents/helper/"`) < apps && apps < at(`href="/notes/"`) && apps < at(`href="/apps/tally/"`)) {
		t.Errorf("agents, then apps, under their headings: agents %d apps %d", agents, apps)
	}
}

// The least restricted view wins: a member also on a team without the simple
// dashboard keeps the full one, and so does an administrator.
func TestTheSimpleDashboardNeedsEveryTeamAndNoAdministrator(t *testing.T) {
	host := teamFixture(t,
		AppGroup{ID: "t1", Name: "Desk", Apps: []string{"/notes"}, SimpleDashboard: true},
		AppGroup{ID: "t2", Name: "Everything", Apps: []string{"/notes", "/wiki"}})
	if p := pageFor(t, host, "bea"); strings.Contains(p, `class="simple"`) || !strings.Contains(p, `class="cluster band"`) {
		t.Error("a member of a full-dashboard team got the simple one")
	}
	host = teamFixture(t, AppGroup{ID: "t1", Name: "Desk", Apps: []string{"/notes"}, SimpleDashboard: true})
	if p := pageFor(t, host, "dale"); strings.Contains(p, `class="simple"`) {
		t.Error("an administrator got the simple dashboard")
	}
	if p := pageFor(t, host, "bea"); !strings.Contains(p, `class="simple"`) {
		t.Error("a member of only simple teams did not get it")
	}
}

// Someone with only one kind of card gets the cards with no heading.
func TestOneKindNeedsNoHeading(t *testing.T) {
	host := teamFixture(t, AppGroup{ID: "t1", Name: "Desk", Apps: []string{"/notes"}, SimpleDashboard: true})
	host.apps[2].app = teamCardApp{}
	p := pageFor(t, host, "bea")
	if !strings.Contains(p, `href="/notes/"`) || strings.Contains(p, `<h2 class="simple-head">`) {
		t.Error("a single kind was given a heading, or its cards are missing")
	}
}

// The team sets where its cards start. On the simple dashboard it alone
// decides: nothing a member set before hides a card or moves one. On the full
// dashboard a member's own arrangement goes first, as ever.
func TestATeamOrdersItsCards(t *testing.T) {
	host := teamFixture(t, AppGroup{ID: "t1", Name: "Desk", Apps: []string{"/notes", "/wiki"}, SimpleDashboard: true,
		Order: []string{"/apps/tally", "/wiki", "/notes"}})
	p := pageFor(t, host, "bea")
	at := func(s string) int { return strings.Index(p, s) }
	if !(at(`href="/apps/tally/"`) < at(`href="/wiki/"`) && at(`href="/wiki/"`) < at(`href="/notes/"`)) {
		t.Errorf("the team's order was not followed")
	}
	pr := loadDashPrefs("bea")
	pr.Order = []string{"/notes"}
	pr.Hidden = []string{"/wiki"}
	saveDashPrefs("bea", pr)
	p = pageFor(t, host, "bea")
	if !strings.Contains(p, `href="/wiki/"`) {
		t.Error("a member hid a card the team gives them")
	}
	if !(strings.Index(p, `href="/apps/tally/"`) < strings.Index(p, `href="/notes/"`)) {
		t.Error("a member's own order moved a card on the simple dashboard")
	}

	full := teamFixture(t, AppGroup{ID: "t1", Name: "Desk", Apps: []string{"/notes", "/wiki"},
		Order: []string{"/apps/tally", "/wiki", "/notes"}})
	pr = loadDashPrefs("bea")
	pr.Order = []string{"/notes", "/wiki"}
	saveDashPrefs("bea", pr)
	p = pageFor(t, full, "bea")
	if !(strings.Index(p, `href="/notes/"`) < strings.Index(p, `href="/wiki/"`)) {
		t.Error("on the full dashboard the member's own order did not go first")
	}
}

// The team's order list is the administrator's: it lists the team's apps and
// what is shared with it in the team's order, and stores only the team's own
// cards.
func TestTheTeamOrderListIsTheAdministrators(t *testing.T) {
	host := teamFixture(t, AppGroup{ID: "t1", Name: "Desk", Apps: []string{"/notes", "/gone"}})
	list := func(user string) (int, []teamOrderRow) {
		w := httptest.NewRecorder()
		host.handleTeamOrder(w, asUser(t, "/api/dashboard/team-order?team=t1", user))
		var rows []teamOrderRow
		json.Unmarshal(w.Body.Bytes(), &rows)
		return w.Code, rows
	}
	post := func(user, body string) int {
		w := httptest.NewRecorder()
		r := asUser(t, "/api/dashboard/team-order?team=t1", user)
		r.Method, r.Body = http.MethodPost, io.NopCloser(strings.NewReader(body))
		host.handleTeamOrder(w, r)
		return w.Code
	}
	if code, _ := list("bea"); code != http.StatusForbidden {
		t.Errorf("a member read the team's order list: %d", code)
	}
	if code := post("bea", `{"order":["/notes"]}`); code != http.StatusForbidden {
		t.Errorf("a member set the team's order: %d", code)
	}
	_, rows := list("dale")
	var got []string
	for _, r := range rows {
		got = append(got, r.Path+"="+r.Kind)
	}
	if strings.Join(got, " ") != "/notes=App /apps/tally=App /agents/helper=Agent" {
		t.Errorf("the team's cards: %v", got)
	}
	if code := post("dale", `{"order":["/agents/helper","/nowhere","/notes","/agents/helper"]}`); code != http.StatusNoContent {
		t.Fatalf("saving the order: %d", code)
	}
	g, _ := LoadAppGroup(AuthDB(), "t1")
	if strings.Join(g.Order, " ") != "/agents/helper /notes" {
		t.Errorf("stored order: %v", g.Order)
	}
	_, rows = list("dale")
	if len(rows) != 3 || rows[0].Path != "/agents/helper" || rows[1].Path != "/notes" {
		t.Errorf("the list does not follow the stored order: %+v", rows)
	}
}

// A card the team opens in a panel says so on its members' dashboards, full
// or simple, and on no one else's; the page loads the panel to open it in.
func TestATeamOpensACardInAPanel(t *testing.T) {
	for _, simple := range []bool{false, true} {
		host := teamFixture(t, AppGroup{ID: "t1", Name: "Desk", Apps: []string{"/notes", "/wiki"},
			SimpleDashboard: simple, Panel: []string{"/agents/helper", "/wiki"}})
		p := pageFor(t, host, "bea")
		if !strings.Contains(p, `<script src="/_ui/panel.js"></script>`) {
			t.Fatal("the dashboard does not load the panel")
		}
		for _, want := range []string{`href="/agents/helper/" data-kind="agent" title="an agent" data-panel="Helper"`, `href="/wiki/" data-kind="builtin" title="w" data-panel="Wiki"`} {
			if !strings.Contains(p, want) {
				t.Errorf("simple=%v: a card the team opens in a panel is not marked: %s", simple, want)
			}
		}
		if strings.Contains(p, `title="n" data-panel=`) {
			t.Errorf("simple=%v: a card the team did not mark opens in a panel", simple)
		}
	}
	host := teamFixture(t, AppGroup{ID: "t1", Name: "Desk", Apps: []string{"/wiki"}, Panel: []string{"/wiki"}})
	AuthSetUser(AuthDB(), "cy", "pw", false)
	// A card marked for the panel, not the page's own script that reads the mark.
	if p := pageFor(t, host, "cy"); regexp.MustCompile(`<a [^>]*data-panel=`).MatchString(p) {
		t.Error("someone on no team got a team's panel")
	}
}

// The In a panel switch on a row of the team's order list is the
// administrator's, takes only the team's own cards, and leaves the order as
// it was.
func TestTheTeamSwitchesACardIntoAPanel(t *testing.T) {
	host := teamFixture(t, AppGroup{ID: "t1", Name: "Desk", Apps: []string{"/notes", "/wiki"},
		Order: []string{"/wiki", "/notes"}, Panel: []string{"/notes"}})
	set := func(user, path, body string) int {
		w := httptest.NewRecorder()
		r := asUser(t, "/api/dashboard/team-panel?team=t1&path="+url.QueryEscape(path), user)
		r.Method, r.Body = http.MethodPost, io.NopCloser(strings.NewReader(body))
		host.handleTeamPanel(w, r)
		return w.Code
	}
	stored := func() AppGroup { g, _ := LoadAppGroup(AuthDB(), "t1"); return g }
	if code := set("bea", "/wiki", `{"panel":true}`); code != http.StatusForbidden || slices.Contains(stored().Panel, "/wiki") {
		t.Errorf("a member switched a team card into a panel: %d", code)
	}
	if code := set("dale", "/nowhere", `{"panel":true}`); code != http.StatusBadRequest || slices.Contains(stored().Panel, "/nowhere") {
		t.Errorf("a card that is not the team's was stored: %d", code)
	}
	if code := set("dale", "/agents/helper", `{"panel":true}`); code != http.StatusNoContent {
		t.Fatalf("switching on: %d", code)
	}
	if code := set("dale", "/notes", `{"panel":false}`); code != http.StatusNoContent {
		t.Fatalf("switching off: %d", code)
	}
	g := stored()
	if strings.Join(g.Panel, " ") != "/agents/helper" || strings.Join(g.Order, " ") != "/wiki /notes" {
		t.Errorf("stored panel %v order %v", g.Panel, g.Order)
	}
	w := httptest.NewRecorder()
	host.handleTeamOrder(w, asUser(t, "/api/dashboard/team-order?team=t1", "dale"))
	var rows []teamOrderRow
	json.Unmarshal(w.Body.Bytes(), &rows)
	var on []string
	for _, r := range rows {
		if r.Panel {
			on = append(on, r.Path)
		}
	}
	if strings.Join(on, " ") != "/agents/helper" {
		t.Errorf("the list shows these switched on: %v", on)
	}
}

// arrivalFixture is dale's dashboard with Notes and an app source whose pins
// are given.
func arrivalFixture(pins ...DashboardCard) dashboardHost {
	return dashboardHost{apps: []dashApp{
		{name: "Notes", desc: "n", path: "/notes", app: pinApp{}},
		{name: "My Apps", desc: "apps", path: "/apps", app: pinApp{pins: pins}},
	}}
}

var (
	ownPin    = DashboardCard{Name: "Mine", Desc: "m", Path: "/apps/mine", Group: "My apps", Arrives: true}
	sharedPin = DashboardCard{Name: "Theirs", Desc: "t", Path: "/apps/theirs", Group: "Apps", Tag: "Shared", Arrives: true}
	quietPin  = DashboardCard{Name: "Quiet", Desc: "q", Path: "/apps/quiet", Group: "My apps"}
)

// A card that arrives by itself lands on the dashboard the first time it is
// offered, marked New and tagged; one that does not still waits in its gear.
// What someone was offered before stays as they left it, and a card they
// switch off stays off.
func TestACardThatArrivesLandsOnTheDashboardMarkedNew(t *testing.T) {
	withUsers(t)
	// dale already had a dashboard, with Mine offered in its gear.
	pr := loadDashPrefs("dale")
	pr.SeenInit, pr.Seen = true, []string{"/notes", "/apps/mine"}
	saveDashPrefs("dale", pr)

	p := pageFor(t, arrivalFixture(ownPin, quietPin), "dale")
	if strings.Contains(p, `href="/apps/mine/"`) {
		t.Error("a card offered before arriving by itself was put on the dashboard")
	}
	host := arrivalFixture(ownPin, quietPin, sharedPin)
	p = pageFor(t, host, "dale")
	if !strings.Contains(p, `href="/apps/theirs/" data-kind="made" title="t" data-new="/apps/theirs"`) {
		t.Errorf("the arriving card is missing or not marked new")
	}
	if !strings.Contains(p, `<span class="card-tag">Shared</span><span class="card-new">New</span>`) {
		t.Error("the arriving card does not carry its tag and New")
	}
	if strings.Contains(p, `href="/apps/quiet/"`) {
		t.Error("a card that does not arrive by itself was put on the dashboard")
	}
	if strings.Contains(p, `data-new="/notes"`) {
		t.Error("a card already seen is marked new")
	}

	w := httptest.NewRecorder()
	r := asUser(t, "/api/dashboard/show?path=/apps/theirs", "dale")
	r.Method, r.Body = http.MethodPost, io.NopCloser(strings.NewReader(`{"shown": false}`))
	host.handleDashboardShow(w, r)
	if p = pageFor(t, host, "dale"); strings.Contains(p, `href="/apps/theirs/"`) {
		t.Error("a card switched off came back")
	}
}

// Someone with no dashboard yet has been offered nothing, so what arrives for
// them is on it from the first look, and not marked new on that first look.
func TestOnAFirstDashboardEverythingArrivesQuietly(t *testing.T) {
	withUsers(t)
	p := pageFor(t, arrivalFixture(ownPin, sharedPin), "dale")
	if !strings.Contains(p, `href="/apps/mine/"`) || !strings.Contains(p, `href="/apps/theirs/"`) {
		t.Error("a first dashboard is missing what arrives by itself")
	}
	if strings.Contains(p, `data-new=`) {
		t.Error("a first dashboard marked everything new")
	}
}

// New goes when the card is opened, or a week after it was first drawn,
// whichever is first; opening another person's card is refused quietly.
func TestNewGoesWhenOpenedOrAfterAWeek(t *testing.T) {
	withUsers(t)
	pr := loadDashPrefs("dale")
	pr.SeenInit, pr.OfferedInit, pr.Seen = true, true, []string{"/notes", "/apps"}
	saveDashPrefs("dale", pr)
	host := arrivalFixture(ownPin, sharedPin)
	p := pageFor(t, host, "dale")
	if !strings.Contains(p, `data-new="/apps/mine"`) || !strings.Contains(p, `data-new="/apps/theirs"`) {
		t.Fatal("the arrivals are not marked new")
	}
	seen := func(path string) {
		w := httptest.NewRecorder()
		r := asUser(t, "/api/dashboard/seen?path="+path, "dale")
		r.Method = http.MethodPost
		host.handleDashboardSeen(w, r)
	}
	seen("/apps/mine")
	seen("/apps/elsewhere")
	if hasPath(loadDashPrefs("dale").Seen, "/apps/elsewhere") {
		t.Error("a card that is not the viewer's was counted seen")
	}
	p = pageFor(t, host, "dale")
	if strings.Contains(p, `data-new="/apps/mine"`) || !strings.Contains(p, `data-new="/apps/theirs"`) {
		t.Error("opening one card did not clear its New alone")
	}
	pr = loadDashPrefs("dale")
	pr.NewSince["/apps/theirs"] = time.Now().Add(-newFor + time.Hour)
	saveDashPrefs("dale", pr)
	if p = pageFor(t, host, "dale"); !strings.Contains(p, `data-new="/apps/theirs"`) {
		t.Error("New went before its week was up")
	}
	pr = loadDashPrefs("dale")
	pr.NewSince["/apps/theirs"] = time.Now().Add(-newFor)
	saveDashPrefs("dale", pr)
	if p = pageFor(t, host, "dale"); strings.Contains(p, `data-new="/apps/theirs"`) {
		t.Error("New outlived its week")
	}
	if p = pageFor(t, host, "dale"); strings.Contains(p, `data-new=`) {
		t.Error("New came back")
	}
}

// The simple dashboard shows what arrives by itself, marked New, without the
// tag saying whose it is.
func TestTheSimpleDashboardShowsArrivalsWithoutTags(t *testing.T) {
	host := teamFixture(t, AppGroup{ID: "t1", Name: "Desk", Apps: []string{"/notes"}, SimpleDashboard: true})
	pr := loadDashPrefs("bea")
	pr.SeenInit, pr.OfferedInit, pr.Seen = true, true, []string{"/notes"}
	saveDashPrefs("bea", pr)
	host.apps = append(host.apps, dashApp{name: "My Apps", desc: "apps", path: "/apps", app: pinApp{pins: []DashboardCard{sharedPin}}})
	p := pageFor(t, host, "bea")
	if !strings.Contains(p, `data-new="/apps/theirs"`) {
		t.Error("the simple dashboard left out an arrival, or did not mark it new")
	}
	if strings.Contains(p, `<span class="card-tag">`) {
		t.Error("the simple dashboard drew whose a card is")
	}
}

// An app that leaves its card off a viewer's dashboard is off it, and off
// Customize, for that viewer only; it stays reachable, so work running in it
// keeps its link.
func TestAnAppMayLeaveItsCardOffOneDashboard(t *testing.T) {
	withUsers(t)
	AuthSetUser(AuthDB(), "bo", "pw", false)
	AuthSetUserApps(AuthDB(), "bo", []string{"/apps", "/notes"})
	host := dashboardHost{apps: []dashApp{
		{name: "My Apps", desc: "apps", path: "/apps", app: hidesCard{from: "bo"}},
		{name: "Notes", desc: "notes", path: "/notes", app: pinApp{}},
	}}
	paths := func(user string) string {
		defaults, _ := host.cards(asUser(t, "/", user))
		var out []string
		for _, a := range defaults {
			out = append(out, a.path)
		}
		return strings.Join(out, " ")
	}
	if got := paths("bo"); strings.Contains(got, "/apps") || !strings.Contains(got, "/notes") {
		t.Errorf("bo's cards: %s", got)
	}
	if got := paths("dale"); !strings.Contains(got, "/apps") {
		t.Errorf("dale's cards: %s", got)
	}
	if !userCanReachApp(asUser(t, "/", "bo"), host.apps, "/apps") {
		t.Error("hiding the card put the app out of reach")
	}
}

// /api/live lists everyone's running work, whose it is and how it is going,
// but what someone else's is working on (what they asked, a command's output)
// reaches nobody else's page; nor does a Stop the endpoint would refuse them.
// The dashboard's Running now draws the same list, with a "You" badge on the
// viewer's own and the note that says the details are the owner's.
func TestOtherPeoplesWorkReachesThePageMasked(t *testing.T) {
	withUsers(t)
	AuthSetUser(AuthDB(), "bo", "pw", false)
	AuthSetUser(AuthDB(), "cy", "pw", false)
	work := []LiveEntry{
		{ID: "unit-bo-chat", App: "helper", Label: "bo's question", Detail: "printed 2 lines: bo-output", Owner: "bo", CancelURL: "/stop/bo"},
		{ID: "unit-cy-chat", App: "Paperwork helper", Label: "draft the filing", Status: "round 3 - web_search", Detail: "printed 40 lines: case 4471", Owner: "cy", CancelURL: "/stop/cy"},
		{ID: "unit-cy-research", App: "Research", Label: "cy's topic", Owner: "cy"},
	}
	RegisterLiveProvider(func() []LiveEntry { return work })
	t.Cleanup(func() { work = nil })
	host := dashboardHost{}

	w := httptest.NewRecorder()
	host.handleLive(w, asUser(t, "/api/live", "bo"))
	body := w.Body.String()
	for _, leak := range []string{"draft the filing", "case 4471", "cy's topic", "/stop/cy"} {
		if strings.Contains(body, leak) {
			t.Errorf("bo's /api/live carries %q: %s", leak, body)
		}
	}
	var items []struct {
		ID, Topic, Status, App string
		You                    bool
	}
	if err := json.Unmarshal(w.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, it := range items {
		got[it.ID] = it.App + " | " + it.Topic + " | " + it.Status + " | " + strconv.FormatBool(it.You)
	}
	want := map[string]string{
		"unit-bo-chat":     "helper | bo's question | printed 2 lines: bo-output | true",
		"unit-cy-chat":     "Paperwork helper | Paperwork helper - cy | round 3 - web_search | false",
		"unit-cy-research": "Research | Research - cy |  | false",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("bo's rows:\n got %v\nwant %v", got, want)
	}

	w = httptest.NewRecorder()
	host.handleRunning(w, asUser(t, "/api/dashboard/running", "bo"))
	var v liveView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Rows) != 3 || len(v.Figures) != 1 || v.Figures[0].Value != 3 || v.Footnote != LiveDetailsNote {
		t.Errorf("Running now: %+v", v)
	}
	for _, r := range v.Rows {
		if r.You != (r.ID == "unit-bo-chat") {
			t.Errorf("the You badge on %s: %v", r.ID, r.You)
		}
	}
	if strings.Contains(w.Body.String(), "draft the filing") || strings.Contains(w.Body.String(), "case 4471") {
		t.Errorf("the dashboard carries what someone else's work is doing: %s", w.Body.String())
	}

	// Nothing running: the note is still said.
	work = nil
	w = httptest.NewRecorder()
	host.handleRunning(w, asUser(t, "/api/dashboard/running", "bo"))
	v = liveView{}
	json.Unmarshal(w.Body.Bytes(), &v)
	if v.Footnote != LiveDetailsNote {
		t.Errorf("no note with nothing running: %+v", v)
	}
	if src := dashboardPageSource(t); !strings.Contains(src, "liveFoot(card, v.footnote)") || !strings.Contains(src, "live-badge you") {
		t.Error("the dashboard does not draw the note or the badge")
	}
}

// slowCards is an app whose dashboard cards take a while to work out.
type slowCards struct {
	pinApp
	took time.Duration
}

func (s slowCards) DashboardCards(*http.Request) []DashboardCard {
	time.Sleep(s.took)
	return nil
}

// A dashboard that took long to build says where the time went: its stages,
// and the apps whose calls took it. Every load took 200 to 300ms and the log
// said only the total.
func TestASlowDashboardBuildSaysWhereItsTimeWent(t *testing.T) {
	withUsers(t)
	lines := captureLog(t)
	host := dashboardHost{apps: []dashApp{
		{name: "Notes", desc: "notes", path: "/notes", app: pinApp{}},
		{name: "Slow", desc: "slow", path: "/slow", app: slowCards{took: dashSlowBuild + 20*time.Millisecond}},
	}}
	host.handleRoot(httptest.NewRecorder(), asUser(t, "/", "dale"))
	got := strings.Join(*lines, "\n")
	for _, want := range []string{"[dashboard-timing] the dashboard for dale took", "cards ", "notices ", "page ", "slowest app calls: /slow cards "} {
		if !strings.Contains(got, want) {
			t.Errorf("the slow build's line is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "/notes") {
		t.Errorf("an app that took no time is named among the slowest:\n%s", got)
	}

	// A quick build says nothing.
	*lines = nil
	host.apps[1].app = slowCards{}
	host.handleRoot(httptest.NewRecorder(), asUser(t, "/", "dale"))
	if strings.Contains(strings.Join(*lines, "\n"), "[dashboard-timing]") {
		t.Errorf("a quick build was logged:\n%s", strings.Join(*lines, "\n"))
	}
}

// A request that is not being timed times nothing, without a check at each
// call.
func TestAnUntimedRequestHasANilClock(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	c := dashClockOf(r)
	c.stage("cards")
	c.app("/x", time.Now())
	if c != nil || c.report("u") != "" {
		t.Error("an untimed request reported a build")
	}
}

// countsCalls is an app that counts how often the dashboard asks it for its
// cards and its pins.
type countsCalls struct {
	pinApp
	cards, pins *int
}

func (c countsCalls) DashboardCards(*http.Request) []DashboardCard {
	*c.cards++
	return nil
}
func (c countsCalls) DashboardPinnable(*http.Request) []DashboardCard {
	*c.pins++
	return nil
}

// A dashboard load asks each app for its cards and its pins once. Its
// sections collected them a second time, so every app's calls ran twice a
// load, and one app's took most of the page's time.
func TestADashboardLoadAsksEachAppOnce(t *testing.T) {
	withUsers(t)
	cards, pins := 0, 0
	host := dashboardHost{apps: []dashApp{
		{name: "Notes", desc: "notes", path: "/notes", app: pinApp{}},
		{name: "Counted", desc: "counted", path: "/counted", app: countsCalls{cards: &cards, pins: &pins}},
	}}
	host.handleRoot(httptest.NewRecorder(), asUser(t, "/", "dale"))
	if cards != 1 || pins != 1 {
		t.Errorf("one load asked for cards %d times and pins %d times, want once each", cards, pins)
	}
}

// /api/live carries the dashboard panel's "Go to" for each row (liveGoto),
// so the live pill opens work in the same panel with the same way on: the
// owner's own destination for their work, and nobody else's.
func TestTheLiveListCarriesTheDashboardsGoTo(t *testing.T) {
	withUsers(t)
	AuthSetUser(AuthDB(), "bo", "pw", false)
	AuthSetUser(AuthDB(), "cy", "pw", false)
	work := []LiveEntry{
		{ID: "unit-bo-run", App: "helper", Label: "bo's run", Owner: "bo", Goto: "/agents/chat?id=bo1"},
		{ID: "unit-cy-run", App: "Tax helper", Label: "cy's run", Owner: "cy", Goto: "/agents/chat?id=cy1"},
	}
	RegisterLiveProvider(func() []LiveEntry { return work })
	t.Cleanup(func() { work = nil })
	w := httptest.NewRecorder()
	dashboardHost{}.handleLive(w, asUser(t, "/api/live", "bo"))
	var items []struct {
		ID        string `json:"id"`
		Goto      string `json:"goto"`
		GotoLabel string `json:"goto_label"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, it := range items {
		got[it.ID] = it.Goto + " | " + it.GotoLabel
	}
	if got["unit-bo-run"] != "/agents/chat?id=bo1 | Go to helper" {
		t.Errorf("bo's own run: %q", got["unit-bo-run"])
	}
	if g, ok := got["unit-cy-run"]; !ok || g != " | " {
		t.Errorf("cy's run, to bo: %q (listed %v)", g, ok)
	}
	if strings.Contains(w.Body.String(), "cy1") {
		t.Errorf("cy's destination reached bo: %s", w.Body.String())
	}
}
