package core

// The signed-in person's own account, as they set it from a page: the name
// they go by (core/displayname), the timezone their browser reports, and
// whether they have put the getting-started card away (gettingstarted.go).

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/core/displayname"
	"github.com/cmcoffee/gohort/core/gettingstarted"
	"github.com/cmcoffee/gohort/core/notices"

	"github.com/cmcoffee/gohort/core/textutil"
)

const (
	// meNamePath reads and sets the person's own name, for their account page.
	meNamePath = "/api/me/name"
	// meZonePath is where a page reports the zone the browser is in.
	meZonePath = "/api/me/browser-zone"
	// mePageTimingPath is where the dashboard reports a slow load of itself.
	mePageTimingPath = "/api/me/page-timing"
)

// authDisplayName is the account's name, "" when it has none.
func authDisplayName(db Database, username string) string {
	u, _ := AuthGetUser(db, username)
	return strings.TrimSpace(u.DisplayName)
}

// authSetDisplayName stores name as the account's, cleaned. A blank clears
// it, since a name is optional; a name the rule refuses is the error, and
// nothing is stored.
func authSetDisplayName(db Database, username, name string) error {
	clean := ""
	if strings.TrimSpace(name) != "" {
		var err error
		if clean, err = displayname.Clean(name); err != nil {
			return err
		}
	}
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return errors.New("no such account")
	}
	user.DisplayName = clean
	db.Set(AuthTable, "user:"+username, user)
	return nil
}

// meNameHandler is the signed-in person's own name: GET {display_name,
// username}, and POST or PUT {display_name} to change it.
func meNameHandler(db Database) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user := AuthCurrentUser(r)
		if user == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodGet:
		case http.MethodPost, http.MethodPut:
			var req struct {
				DisplayName string `json:"display_name"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
				http.Error(w, "invalid JSON", http.StatusBadRequest)
				return
			}
			if err := authSetDisplayName(db, user, req.DisplayName); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"display_name": authDisplayName(db, user), "username": user})
	}
}

// authFollowsBrowserZone reports an account whose timezone is its browser's:
// none chosen yet, or one a browser set. A zone chosen on the account page
// (AuthSetUserTimezone) is the person's, and no browser moves it.
func authFollowsBrowserZone(u AuthUser) bool {
	return strings.TrimSpace(u.Timezone) == "" || u.TimezoneFromBrowser
}

// authFollowBrowserZone takes zone, as a browser reported it, as the
// account's timezone when it follows its browser. Whenever that moves the
// zone the account runs on, the person is told: the times they see and the
// schedules they own move with it.
func authFollowBrowserZone(db Database, username, zone string) {
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) || !authFollowsBrowserZone(user) {
		return
	}
	loc, iana, err := ResolveZone(zone)
	if err != nil {
		return
	}
	if user.Timezone == iana && user.TimezoneFromBrowser {
		return
	}
	// What it ran on until now: its own zone, or the server's. The server's
	// is named "Local" when it comes from the system, so zones are compared
	// by their clocks, not their names.
	before, beforeLoc := strings.TrimSpace(user.Timezone), time.Local
	if before == "" {
		before = "the server's zone"
		if name := time.Local.String(); name != "Local" {
			before += " (" + name + ")"
		}
	} else if l, _, err := ResolveZone(before); err == nil {
		beforeLoc = l
	}
	user.Timezone, user.TimezoneFromBrowser = iana, true
	db.Set(AuthTable, "user:"+username, user)
	if sameClock(beforeLoc, loc) {
		return
	}
	Log("[auth] %q follows their browser to the timezone %s (was %s)", username, iana, before)
	notices.Record(RootDB, notices.Notice{
		Owner: username,
		Kind:  notices.KindReport,
		Title: "Your timezone is now " + iana,
		Body: "It follows your browser. The times you see, and the schedules you own, use " + iana +
			" now, in place of " + before + ". To keep one zone wherever you are, choose it on your Account page.",
	})
}

// sameClock reports two zones that keep the same time as each other for the
// coming year, summer time included: whatever either is called, nothing that
// runs on one moves if it runs on the other.
func sameClock(a, b *time.Location) bool {
	now := time.Now()
	for m := 0; m < 12; m++ {
		at := now.AddDate(0, m, 0)
		_, oa := at.In(a).Zone()
		_, ob := at.In(b).Zone()
		if oa != ob {
			return false
		}
	}
	return true
}

// meZoneHandler takes the browser's zone from a page: POST {zone}. It changes
// nothing for an account with a zone of its own.
func meZoneHandler(db Database) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user := AuthCurrentUser(r)
		if user == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Zone string `json:"zone"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		authFollowBrowserZone(db, user, req.Zone)
		w.WriteHeader(http.StatusNoContent)
	}
}

// browserZoneScript reports the browser's zone from a page, for an account
// that follows it. One request per page load, and nothing when the browser
// does not say.
const browserZoneScript = `<script>(function(){try{var z=Intl.DateTimeFormat().resolvedOptions().timeZone;if(!z)return;fetch('` + meZonePath + `',{method:'POST',credentials:'same-origin',headers:{'Content-Type':'application/json'},body:JSON.stringify({zone:z})});}catch(e){}})();</script>`

// pageTimingScript has the dashboard report its own load when it was slow:
// returning to it from an app sometimes took seconds while the server answered
// the page in a fifth of one, so the time was going somewhere the server log
// cannot see. Four seconds after the page loads it reads the browser's own
// timings (the page, and the requests it started in its first moments) and
// sends them only when the page or its first data took over a second and a
// half. Requests that wait on purpose for news are left out: their length is
// not slowness. Nothing is sent on a quick load.
//
// queued is how long a request sat in the browser before it went out, which
// is the browser waiting for a free connection to the host.
//
// The browser's timings say only that the page arrived and was ready seconds
// apart, not where between, so the page marks its own way through (see
// loadMarkScript): the head started, the body reached, the cards drawn, its
// setup done, panel.js run. With them go the first paint, whether the window
// was hidden as it loaded, the long tasks the browser saw, and when the page
// before it was unloaded: in the desktop app the page left and the page opened
// share one thread, so a page that started running seconds after it arrived
// may have been waiting on the one before to let go. A page left
// before the four seconds are up (one slow load ended in a click away two
// seconds after it finished) reports as it goes, saying when it was left.
const pageTimingScript = `<script>(function(){try{
if(!window.performance||!performance.getEntriesByType)return;
var marks=window.__loadMarks||{};if(window.__loadMark)window.__loadMark('body');
var waits=/\/api\/changes|\/stream|[?&]wait=/,sent=false;
function ms(v){return Math.round(v||0);}
function send(left){
if(sent)return;
var n=performance.getEntriesByType('navigation')[0];if(!n)return;
var now=performance.now?performance.now():0;
var end=n.loadEventEnd||(left?now:0);if(!end)return;
var early=performance.getEntriesByType('resource').filter(function(e){
return e.name.indexOf('/api/')>=0&&e.startTime<end+1500&&!waits.test(e.name);});
var last=0;early.forEach(function(e){if(e.responseEnd>last)last=e.responseEnd;});
if(Math.max(end,last)<1500)return;
sent=true;
early.sort(function(a,b){return b.responseEnd-a.responseEnd;});
var reqs=early.slice(0,8).map(function(e){return{u:e.name,s:ms(e.startTime),q:ms((e.requestStart||e.startTime)-e.startTime),f:ms(e.responseStart),e:ms(e.responseEnd)};});
var lp=null;try{lp=JSON.parse(sessionStorage.getItem('ui-left-page')||'null');if(lp&&!(Date.now()-lp.at<60000))lp=null;}catch(e){}
var paint=0;(performance.getEntriesByType('paint')||[]).forEach(function(p){if(p.name==='first-contentful-paint')paint=p.startTime;});
fetch('` + mePageTimingPath + `',{method:'POST',credentials:'same-origin',keepalive:true,headers:{'Content-Type':'application/json'},
body:JSON.stringify({page:'dashboard',queued:ms(n.requestStart-n.fetchStart),first:ms(n.responseStart),html:ms(n.responseEnd),
ready:ms(n.domContentLoadedEventEnd),loaded:ms(n.loadEventEnd),us:ms(n.unloadEventStart),ue:ms(n.unloadEventEnd),reqs:reqs,
head:ms(marks.head),body:ms(marks.body),cards:ms(marks.cards),setup:ms(marks.setup),script:ms(marks.script),paint:ms(paint),
hidden:!!marks.hidden,shown:ms(marks.shown),long:ms(marks.long),longest:ms(marks.longest),left:left?Math.max(1,ms(now)):0,
before:lp?{p:String(lp.path||''),e:lp.elements|0,f:lp.frames|0,fe:lp.inFrames|0,o:lp.open|0,l:!!lp.loaded,a:lp.added|0,aw:Array.isArray(lp.addedWhere)?lp.addedWhere.slice(0,3):null,n:lp.anims==null?null:lp.anims|0,s:lp.scrolled|0,c:lp.cancelled==null?null:lp.cancelled|0,cm:lp.cancelMs|0,em:lp.emptyMs==null?null:lp.emptyMs|0,h:lp.held&&typeof lp.held==="object"?lp.held:null}:null})});}
window.addEventListener('load',function(){setTimeout(function(){send(false);},4000);});
window.addEventListener('pagehide',function(){send(true);});
}catch(e){}})();</script>`

// loadMarkScript opens the dashboard's head: it notes when the page started
// being read and whether the window was hidden then, and gives the page
// __loadMark(name) to note the later points (the first of each counts). It
// also notes when a hidden window was first shown, and adds up the long tasks
// where the browser reports them (not every browser does). pageTimingScript
// sends the marks with a slow load.
const loadMarkScript = `<script>(function(){try{
if(!window.performance||!performance.now)return;
var m={head:performance.now(),hidden:!!document.hidden};window.__loadMarks=m;
window.__loadMark=function(k){if(!m[k])m[k]=performance.now();};
document.addEventListener('visibilitychange',function(){if(!document.hidden&&!m.shown)m.shown=performance.now();});
if(window.PerformanceObserver){try{new PerformanceObserver(function(l){l.getEntries().forEach(function(e){
m.long=(m.long||0)+e.duration;if(e.duration>(m.longest||0))m.longest=e.duration;});}).observe({type:'longtask',buffered:true});}catch(e){}}
}catch(e){}})();</script>`

// leftPageHeld is what the page before held as it was left that could pile
// up while it was open: listeners on the window and document (with the types
// holding the most), timers, observers, event streams and fetches waiting.
// A pointer is a count that page could not keep.
type leftPageHeld struct {
	WindowListeners   int    `json:"wl"`
	DocumentListeners int    `json:"dl"`
	Top               string `json:"top"`
	Intervals         *int   `json:"iv"`
	Timeouts          *int   `json:"to"`
	Mutation          *int   `json:"om"`
	Resize            *int   `json:"or"`
	Intersection      *int   `json:"oi"`
	Streams           *int   `json:"es"`
	Fetches           *int   `json:"ff"`
}

// leftPageAdded is one element the page before added into in its last two
// seconds, as it named it, and how many elements went in.
type leftPageAdded struct {
	Where string `json:"w"`
	N     int    `json:"n"`
}

// addedIntoPhrase says where the page before's last additions went, the
// three that took the most, each name kept to one short line.
func addedIntoPhrase(into []leftPageAdded) string {
	var parts []string
	for _, a := range into {
		w := strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return -1
			}
			return r
		}, a.Where)
		if len(w) > 48 {
			w = w[:48]
		}
		if w == "" || a.N <= 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s %d", w, a.N))
		if len(parts) == 3 {
			break
		}
	}
	return strings.Join(parts, ", ")
}

// sentence says what the page before held, leaving out what it could not
// count.
func (h *leftPageHeld) sentence() string {
	// Event type names from the page: kept to one short line.
	top := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, h.Top)
	top = textutil.HeadBytes(top, 120)
	out := fmt.Sprintf("it held %d listeners on the window and %d on the document", h.WindowListeners, h.DocumentListeners)
	if top != "" {
		out += " (most: " + top + ")"
	}
	if h.Intervals != nil && h.Timeouts != nil {
		out += fmt.Sprintf(", %d repeating timers and %d waiting timeouts", *h.Intervals, *h.Timeouts)
	}
	var obs []string
	for _, k := range []struct {
		n    *int
		name string
	}{{h.Mutation, "mutation"}, {h.Resize, "resize"}, {h.Intersection, "intersection"}} {
		if k.n != nil {
			obs = append(obs, fmt.Sprintf("%d %s", *k.n, k.name))
		}
	}
	if len(obs) > 0 {
		out += ", observers watching: " + strings.Join(obs, ", ")
	}
	if h.Streams != nil {
		out += fmt.Sprintf(", %d open event streams", *h.Streams)
	}
	if h.Fetches != nil {
		out += fmt.Sprintf(", %d fetches waiting", *h.Fetches)
	}
	return out
}

// pageTimingReport is what pageTimingScript sends, in milliseconds from the
// moment the page was asked for.
type pageTimingReport struct {
	Page   string `json:"page"`
	Queued int    `json:"queued"`
	First  int    `json:"first"`
	HTML   int    `json:"html"`
	Ready  int    `json:"ready"`
	Loaded int    `json:"loaded"`
	// The page's own marks (loadMarkScript); 0 is one it never reached.
	Head    int  `json:"head"`
	Body    int  `json:"body"`
	Cards   int  `json:"cards"`
	Setup   int  `json:"setup"`
	Script  int  `json:"script"`
	Paint   int  `json:"paint"`
	Hidden  bool `json:"hidden"`
	Shown   int  `json:"shown"`
	Long    int  `json:"long"`
	Longest int  `json:"longest"`
	Left    int  `json:"left"`
	// When the page before this one was unloaded, from the browser's own
	// navigation timing; both 0 when there was none or it was another site's.
	UnloadStart int `json:"us"`
	UnloadEnd   int `json:"ue"`
	// The size of the page before as it was left (00_prelude.js), nil when it
	// was not a runtime page or was left more than a minute ago.
	Before *struct {
		Path     string `json:"p"`
		Elements int    `json:"e"`
		Frames   int    `json:"f"`
		InFrames int    `json:"fe"`
		// How long it had been open, whether it had finished loading, and
		// how many elements it added in its last two seconds. Open is 0 from
		// a page that ran an older runtime, which noted none of the three.
		Open   int  `json:"o"`
		Loaded bool `json:"l"`
		Added  int  `json:"a"`
		// Where those went: the elements they were added into (an id, or a
		// tag and first class), the three that took the most. Nil from an
		// older runtime.
		AddedWhere []leftPageAdded `json:"aw"`
		// How many animations it was running and how many of them follow a
		// scroll position. Nil from a browser that cannot list them or a page
		// that ran an older runtime.
		Anims    *int `json:"n"`
		Scrolled int  `json:"s"`
		// How many of those scroll-following ones it cancelled itself as it
		// was left, and how long that took. Nil when it cancelled none: a page
		// kept to come back to, or one that ran an older runtime.
		Cancelled *int `json:"c"`
		CancelMs  int  `json:"cm"`
		// How long emptying its own body took as it was left. Nil when it
		// did not: a page kept to come back to, or an older runtime.
		EmptyMs *int `json:"em"`
		// What it held that could pile up while open (heldCounter in
		// 00_prelude.js). Nil from an older runtime; a count the browser
		// could not keep is nil within it.
		Held *leftPageHeld `json:"h"`
	} `json:"before"`
	Reqs []struct {
		URL      string `json:"u"`
		Start    int    `json:"s"`
		Queued   int    `json:"q"`
		FirstAt  int    `json:"f"`
		Finished int    `json:"e"`
	} `json:"reqs"`
}

// pageTimingLast spaces the reports out per person, so a page reloaded in a
// loop cannot fill the log.
var (
	pageTimingMu   sync.Mutex
	pageTimingLast = map[string]time.Time{}
)

// mePageTimingHandler logs a slow dashboard load as one line: when the page
// went out, arrived and was ready, and its slowest first requests with how
// long each waited in the browser before it was sent.
func mePageTimingHandler(w http.ResponseWriter, r *http.Request) {
	user := AuthCurrentUser(r)
	if user == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var rep pageTimingReport
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&rep); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
	pageTimingMu.Lock()
	if time.Since(pageTimingLast[user]) < 15*time.Second {
		pageTimingMu.Unlock()
		return
	}
	pageTimingLast[user] = time.Now()
	pageTimingMu.Unlock()
	where := "a browser"
	if DesktopClientUser(r) != "" {
		where = "the desktop app"
	}
	var reqs []string
	for i, q := range rep.Reqs {
		if i == 8 {
			break
		}
		path := q.URL
		if u, err := url.Parse(q.URL); err == nil && u.Path != "" {
			path = u.Path
		}
		if len(path) > 80 {
			path = path[:80]
		}
		reqs = append(reqs, fmt.Sprintf("%s started %dms, waited %dms in the browser, first byte %dms, done %dms", path, q.Start, q.Queued, q.FirstAt, q.Finished))
	}
	page := strings.TrimSpace(rep.Page)
	if len(page) > 40 {
		page = page[:40]
	}
	Log("[page-timing] %s loaded slowly for %s (%s): the page waited %dms in the browser, first byte %dms, arrived %dms, ready %dms, loaded %dms%s; slowest first requests: %s",
		page, user, where, rep.Queued, rep.First, rep.HTML, rep.Ready, rep.Loaded, rep.inPage(), strings.Join(reqs, "; "))
}

// inPage says where the page's own time went, from its marks: the points it
// reached and when, whether it loaded hidden, its long tasks, and when it was
// left if it went before reporting. Empty when the page sent no marks.
func (rep pageTimingReport) inPage() string {
	var at []string
	for _, p := range []struct {
		name string
		ms   int
	}{{"head started", rep.Head}, {"body reached", rep.Body}, {"cards drawn", rep.Cards},
		{"setup done", rep.Setup}, {"panel.js run", rep.Script}, {"first paint", rep.Paint}} {
		if p.ms > 0 {
			at = append(at, fmt.Sprintf("%s %dms", p.name, p.ms))
		}
	}
	var out string
	if len(at) > 0 {
		out = "; in the page: " + strings.Join(at, ", ")
	}
	// A page that arrived and then sat before its first line ran: say how
	// long, and what the page before it was doing meanwhile.
	if rep.Head > 0 && rep.HTML > 0 && rep.Head-rep.HTML >= 1000 {
		out += fmt.Sprintf("; it started running %dms after it arrived", rep.Head-rep.HTML)
		if rep.UnloadEnd == 0 {
			out += ", and the page before gave no unload time"
		}
	}
	if rep.UnloadEnd > 0 {
		out += fmt.Sprintf("; the page before was unloaded from %dms to %dms", rep.UnloadStart, rep.UnloadEnd)
	}
	if b := rep.Before; b != nil {
		path := b.Path
		if len(path) > 60 {
			path = path[:60]
		}
		out += fmt.Sprintf("; the page before (%s) had %d elements", path, b.Elements)
		if b.Frames > 0 {
			out += fmt.Sprintf(" and %d frames holding %d more", b.Frames, b.InFrames)
		}
		if b.Open > 0 {
			state := "had finished loading"
			if !b.Loaded {
				state = "had not finished loading"
			}
			out += fmt.Sprintf("; it was left %dms after it opened, %s, and added %d elements in its last 2s", b.Open, state, b.Added)
			if into := addedIntoPhrase(b.AddedWhere); b.Added > 0 && into != "" {
				out += " (most into " + into + ")"
			}
		}
		if b.Anims != nil {
			out += fmt.Sprintf("; it was running %d animations, %d of them following a scroll position", *b.Anims, b.Scrolled)
		}
		if b.Cancelled != nil {
			out += fmt.Sprintf("; it cancelled %d of those as it was left, which took %dms", *b.Cancelled, b.CancelMs)
		}
		if b.EmptyMs != nil {
			out += fmt.Sprintf("; it then emptied itself, which took %dms", *b.EmptyMs)
		}
		if b.Held != nil {
			out += "; " + b.Held.sentence()
		}
	}
	if rep.Hidden {
		if rep.Shown > 0 {
			out += fmt.Sprintf("; the window was hidden as it loaded, first shown at %dms", rep.Shown)
		} else {
			out += "; the window was hidden as it loaded and not shown by then"
		}
	}
	if rep.Long > 0 {
		out += fmt.Sprintf("; long tasks %dms in all, the longest %dms", rep.Long, rep.Longest)
	}
	if rep.Left > 0 {
		out += fmt.Sprintf("; sent as it was left, at %dms", rep.Left)
	}
	return out
}

// meHideStartPath puts the getting-started card away for good.
const meHideStartPath = "/api/me/getting-started/hide"

// The account's own step: a name, for everyone, since it is how the people
// they share with, and who share with them, tell who they are.
func init() {
	gettingstarted.Register(gettingstarted.Step{
		ID: "name", Order: 10,
		Title: "Tell us your name",
		Help:  "So the people you share with know who you are. Optional.",
		Link:  "/account/",
		Done: func(user string) bool {
			if AuthDB == nil {
				return true
			}
			db := AuthDB()
			return db == nil || authDisplayName(db, user) != ""
		},
	})
}

// gettingStartedCard is the dashboard's getting-started card for whoever is
// looking: the steps that apply to them, done ones ticked, and a way to put
// it away. Nothing once they have, or once nothing is left to do.
func gettingStartedCard(r *http.Request) string {
	user := AuthCurrentUser(r)
	if user == "" || AuthDB == nil {
		return ""
	}
	db := AuthDB()
	if db == nil {
		return ""
	}
	if u, ok := AuthGetUser(db, user); !ok || u.GettingStartedHidden {
		return ""
	}
	items := gettingstarted.For(r, user)
	if gettingstarted.Remaining(items) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(`<div class="notice gs-card"><span class="gs-title">Getting started</span><ul class="gs-steps">`)
	for _, it := range items {
		if it.Finished {
			b.WriteString(`<li class="gs-done"><span class="gs-mark">&#10003;</span><span class="gs-step">` + html.EscapeString(it.Title) + `</span></li>`)
			continue
		}
		b.WriteString(`<li><span class="gs-mark">&#9675;</span><span class="gs-step"><a href="` + html.EscapeString(it.Link) + `">` +
			html.EscapeString(it.Title) + `</a>`)
		if it.Help != "" {
			b.WriteString(`<span class="gs-help">` + html.EscapeString(it.Help) + `</span>`)
		}
		b.WriteString(`</span></li>`)
	}
	b.WriteString(`</ul><div class="notice-acts"><button type="button" class="notice-dismiss" data-dismiss="` + meHideStartPath + `">Hide</button></div></div>`)
	return b.String()
}

// meHideStartHandler puts the card away: POST.
func meHideStartHandler(db Database) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user := AuthCurrentUser(r)
		if user == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var u AuthUser
		if db.Get(AuthTable, "user:"+user, &u) {
			u.GettingStartedHidden = true
			db.Set(AuthTable, "user:"+user, u)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
