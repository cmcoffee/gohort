package files

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// plantedLog writes a log of n lines of steady noise with five things
// planted in it, the kinds a person skimming a log is looking for:
//
//   - a failure with a stack trace, at 70%;
//   - a kind of line that starts at 60% and keeps coming;
//   - a burst of one that is otherwise background, at 75%;
//   - a heartbeat that stops at 80%;
//   - a line seen once.
func plantedLog(t *testing.T, dir string, n int) string {
	t.Helper()
	start := time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)
	var b strings.Builder
	at := func(i int) string {
		return start.Add(time.Duration(i) * 100 * time.Millisecond).Format("2006-01-02T15:04:05.000Z")
	}
	for i := 0; i < n; i++ {
		ts := at(i)
		switch {
		case i == n*70/100:
			fmt.Fprintf(&b, "%s ERROR worker-%d request req-%08x failed\n", ts, i%7, i)
			b.WriteString("java.lang.OutOfMemoryError: Java heap space\n")
			b.WriteString("\tat com.example.Cache.grow(Cache.java:212)\n\tat com.example.Worker.run(Worker.java:88)\n")
		case i == n*30/100:
			fmt.Fprintf(&b, "%s INFO config reloaded from /etc/app/app.yaml\n", ts)
		case i > n*60/100 && i%50 == 0:
			fmt.Fprintf(&b, "%s INFO replica lag %dms on db-%d\n", ts, 900+i%300, i%3)
		case i < n*80/100 && i%40 == 0:
			fmt.Fprintf(&b, "%s INFO heartbeat ok seq=%d\n", ts, i/40)
		case i%200 == 7 || (i > n*75/100 && i < n*76/100 && i%3 == 0):
			fmt.Fprintf(&b, "%s INFO connection reset by peer from 10.0.%d.%d:%d\n", ts, i%4, i%250, 40000+i%1000)
		case i%3 == 0:
			fmt.Fprintf(&b, "%s DEBUG cache hit key=user-%06x\n", ts, i*7919)
		default:
			fmt.Fprintf(&b, "%s INFO GET /api/items/%d 200 %dms\n", ts, i%5000, i%90)
		}
	}
	p := filepath.Join(dir, "app.log")
	if err := os.WriteFile(p, []byte(b.String()), 0644); err != nil {
		t.Fatal(err)
	}
	return p
}

// Each planted thing lands in its own section, near the top of the page,
// and the noise it hides in comes down to a handful of kinds.
func TestALogsShapeFindsWhatWasPlanted(t *testing.T) {
	dir := t.TempDir()
	plantedLog(t, dir, 200000)
	out, err := PatternsFileWS(&ToolSession{WorkspaceDir: dir}, "app.log", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	section := func(title string) string {
		i := strings.Index(out, "\n"+title)
		if i < 0 {
			return ""
		}
		rest := out[i+1:]
		if j := strings.Index(rest, "\n\n"); j >= 0 {
			rest = rest[:j]
		}
		return rest
	}
	for _, c := range []struct{ section, want string }{
		{"Errors and failures", "ERROR worker-<n> request req-<hex> failed  [+3 trace lines: java.lang.OutOfMemoryError: Java heap space]"},
		{"Started partway through", "INFO  replica lag <n> on db-<n>"},
		{"Bursts", "INFO  connection reset by peer from <ip>"},
		{"Stopped", "INFO  heartbeat ok seq=<n>"},
		{"Rare", "INFO  config reloaded from /etc/app/app.yaml"},
	} {
		if !strings.Contains(section(c.section), c.want) {
			t.Errorf("%s should hold %q:\n%s", c.section, c.want, out)
		}
	}
	if !strings.Contains(out, "app.log: 200,") || !strings.Contains(out, "2026-12-06 03:00:00 to 2026-12-06 08:33:19.900") {
		t.Errorf("the header lacks the size or the span:\n%s", strings.SplitN(out, "\n", 2)[0])
	}
	// 200,000 lines of noise are a few kinds of line, not thousands. Seven:
	// a key=user-%06x that drew only digits is the same kind as one that
	// drew letters (it used to count as an eighth).
	if !strings.Contains(out, " 7 kinds of line") {
		t.Errorf("the noise did not collapse:\n%s", strings.SplitN(out, "\n", 2)[0])
	}
	if len(out) > 6000 {
		t.Errorf("the page is %d bytes; it should be small", len(out))
	}
	t.Log("\n" + out)
}

// What varies between occurrences is masked; the words are kept.
func TestMaskingKeepsTheWords(t *testing.T) {
	for in, want := range map[string]string{
		"GET /api/items/4411 200 12ms":                                       "GET /api/items/<n> 200 <n>",
		"connection reset by peer from 10.0.3.17:40211":                      "connection reset by peer from <ip>",
		"session 9b2f6c1e-1d3a-4a7b-9c2e-5f6a7b8c9d0e expired":               "session <id> expired",
		"request req-7f3a9c21 took 1.25s":                                    "request req-<hex> took <n>",
		"pointer 0x7ffd5e8c at ffe4a91b20":                                   "pointer <hex> at <hex>",
		"retry at 07:41:10.123 for pid:4411":                                 "retry at <time> for pid:<n>",
		"upgraded to v2.14.0 on fe80::1ff:fe23:4567:890a via http2 and ipv4": "upgraded to <id> on <ip> via http2 and ipv4",
		"cache hit key=user-1a2b3c":                                          "cache hit key=user-<hex>",
	} {
		if got := maskLine(in); got != want {
			t.Errorf("maskLine(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

// Each of the forms a log line starts with is read as a time.
func TestTheTimesLogsWrite(t *testing.T) {
	for in, want := range map[string]string{
		"2026-12-06T07:40:58.123Z ERROR x":                  "2026-12-06 07:40:58.123",
		"2026-12-06 07:40:58,500 WARN x":                    "2026-12-06 07:40:58.500",
		"2026-12-06T07:40:58+0800 x":                        "2026-12-06 07:40:58",
		`10.0.0.1 - - [06/Dec/2026:07:40:58 -0800] "GET /"`: "2026-12-06 07:40:58",
		"Dec  6 07:40:58 host sshd[411]: x":                 "Dec  6 07:40:58",
		"Dec 16 07:40:58 host sshd[411]: x":                 "Dec 16 07:40:58",
		"[07:40:58] x":                                      "07:40:58",
		"1765006858 x":                                      "2025-12-06 07:40:58",
	} {
		lt, _, _, ok := findLogTime(in)
		if !ok || lt.String() != want {
			t.Errorf("findLogTime(%q) = %q, %v; want %q", in, lt.String(), ok, want)
		}
	}
}

// The timeline puts several files in time order around a moment, and folds
// a flood into one row so it does not hide the line that matters.
func TestATimelineAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	var app strings.Builder
	for s := 0; s < 600; s++ {
		fmt.Fprintf(&app, "2026-12-06T07:%02d:%02dZ INFO connection reset by peer from 10.0.0.%d\n", 35+s/60, s%60, s%200)
	}
	app.WriteString("2026-12-06T07:40:58Z ERROR disk quota exceeded on /var/lib/pgsql\n")
	write("app.log", app.String())
	write("db.log", "2026-12-06T07:20:00Z LOG checkpoint complete\n"+
		"2026-12-06T07:40:51Z FATAL remaining connection slots are reserved\n"+
		"2026-12-06T07:41:10Z LOG OOM killer invoked for pid 4411\n"+
		"\tdetail: postmaster\n")
	out, err := TimelineWS(&ToolSession{WorkspaceDir: dir}, []string{"app.log", "db.log"}, "07:41:00", 2, "")
	if err != nil {
		t.Fatal(err)
	}
	fatal := strings.Index(out, "db.log:2  FATAL remaining connection slots")
	disk := strings.Index(out, "app.log:601  ERROR disk quota exceeded")
	oom := strings.Index(out, "db.log:3  LOG OOM killer invoked for pid 4411  [+1 trace lines]")
	if fatal < 0 || disk < 0 || oom < 0 || !(fatal < disk && disk < oom) {
		t.Errorf("the three lines are not there in time order:\n%s", out)
	}
	if strings.Contains(out, "checkpoint complete") {
		t.Errorf("a line outside the window was shown:\n%s", out)
	}
	// The flood runs through the window and the context either side: it is
	// background, one masked row after the lines in time order.
	bg := strings.Index(out, "Background through the window")
	if bg < 0 || strings.Count(out, "connection reset") != 1 || strings.Index(out, "connection reset") < bg {
		t.Errorf("the flood was not counted as background:\n%s", out)
	}
	t.Log("\n" + out)
}

// An access line keeps its status, and a 5xx is its level: the status is
// what an access line says happened. Who asked (referrer, user agent) is
// masked, so a status of a path is one kind of line whatever the browser.
func TestAnAccessLineKeepsItsStatus(t *testing.T) {
	for in, want := range map[string]string{
		`10.2.3.4 - - [06/Dec/2026:02:41:09 +0000] "GET /api/orders/1 HTTP/1.1" 502 157 "-" "okhttp/4.12.0" rt=0.004`:                       `<ip> - - "GET /api/orders/<n> HTTP/<n>" 502 <n> "<ref>" "<agent>" rt=<n>`,
		`10.2.3.5 - - [06/Dec/2026:02:41:09 +0000] "GET /api/orders/2 HTTP/1.1" 502 157 "https://x.example/" "Mozilla/5.0 (iPhone)" rt=0.1`: `<ip> - - "GET /api/orders/<n> HTTP/<n>" 502 <n> "<ref>" "<agent>" rt=<n>`,
		`POST /api/orders 201 25ms user=u-29972`:     `POST /api/orders 201 <n> user=u-<n>`,
		`upstream said status=503 after 30000ms`:     `upstream said status=503 after <n>`,
		`{"msg":"done","status_code":404,"took":12}`: `{"msg":"done","status_code":404,"took":<n>}`,
		`retried 3 times, 200 rows`:                  `retried <n> times, <n> rows`,
	} {
		ts, te := 0, 0
		if _, a, b, ok := findLogTime(in); ok {
			ts, te = a, b
		}
		line := in
		if te > 0 {
			line = cutTime(in, ts, te)
		}
		if got := maskLine(line); got != want {
			t.Errorf("maskLine(%q)\n got %q\nwant %q", line, got, want)
		}
	}
	for in, want := range map[string]int{
		`10.2.3.4 - - "GET /x HTTP/1.1" 502 157 "-" "-"`: sevError,
		`10.2.3.4 - - "GET /x HTTP/1.1" 404 157 "-" "-"`: sevNone,
		`GET /x 503 4ms`: sevError,
		`2026/12/06 02:36:21 [error] 11#11: *5 connect() failed (111: Connection refused) while connecting to upstream`: sevError,
		`2026/12/06 02:36:21 [warn] 11#11: *5 an upstream response is buffered to a temporary file`:                     sevWarn,
		`db-01 diskmon[1022]: <warning> /var/lib/postgresql 100% used`:                                                  sevWarn,
		`it said [errors] in a sentence about an error`:                                                                 sevNone,
	} {
		if got, _ := levelOf(in); got != want {
			t.Errorf("levelOf(%q) = %d, want %d", in, got, want)
		}
	}
}

// An id that happened to draw only digits is the same field as one that
// drew letters, so the two lines are one kind.
func TestAnIdIsOneKindWhateverItDrew(t *testing.T) {
	a := kindKey(maskLine("GET /api/orders/1 200 4ms req=8ad9c0845adf18eb"))
	b := kindKey(maskLine("GET /api/orders/2 200 9ms req=1234567890123456"))
	if a != b {
		t.Errorf("one kind of line read as two:\n%q\n%q", a, b)
	}
}

// A moment can be given without its seconds.
func TestTheMomentWithoutSeconds(t *testing.T) {
	for _, in := range []string{"02:41", "2:41", "02:41:00", "2026-12-06T02:41", "Dec  6 02:41:00"} {
		at, ok := timelineAround(in)
		if !ok || at.t.Hour() != 2 || at.t.Minute() != 41 {
			t.Errorf("timelineAround(%q) = %v, %v", in, at, ok)
		}
	}
}

// A busy window is mostly background. The page lists in time order what
// says something happened (the crash, the 502s that start with it, the
// 200s that stop at it) and counts the background once, instead of spending
// itself on the window's first seconds of routine traffic.
func TestABusyWindowShowsWhatHappened(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 6, 2, 0, 0, 0, time.UTC)
	crash := base.Add(41 * time.Minute)
	var web, db strings.Builder
	paths := []string{"/api/orders/7", "/api/items?page=3", "/api/users/me", "/healthz"}
	for i := 0; i < 60*60*20; i++ { // an hour at 20 requests a second
		at := base.Add(time.Duration(i) * 50 * time.Millisecond)
		p := paths[i%len(paths)]
		status := 200
		if !at.Before(crash) && p != "/healthz" {
			status = 502
		}
		fmt.Fprintf(&web, "10.0.%d.%d - - [%s] \"GET %s HTTP/1.1\" %d %d \"-\" \"agent-%d\" req=%016x\n",
			i%4, i%250+1, at.Format("02/Jan/2006:15:04:05 -0700"), p, status, 100+i%900, i%7, i*7919)
	}
	for m := 0; m < 60; m++ {
		fmt.Fprintf(&db, "%s LOG:  checkpoint complete\n", base.Add(time.Duration(m)*time.Minute).Format("2006-01-02 15:04:05.000 UTC"))
		if m == 41 {
			fmt.Fprintf(&db, "%s PANIC:  could not write to file \"pg_wal/xlogtemp.4711\": No space left on device\n", crash.Format("2006-01-02 15:04:05.000 UTC"))
		}
	}
	os.WriteFile(filepath.Join(dir, "web.log"), []byte(web.String()), 0644)
	os.WriteFile(filepath.Join(dir, "db.log"), []byte(db.String()), 0644)

	out, err := TimelineWS(&ToolSession{WorkspaceDir: dir}, []string{"web.log", "db.log"}, "02:41", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	bg := strings.Index(out, "Background through the window")
	for _, want := range []string{
		"PANIC:  could not write to file",  // the crash
		`"GET /api/orders/7 HTTP/1.1" 502`, // what it caused
		"(error; ",                         // marked as such
		"stops: the last of",               // the 200s that stopped at it
		`"GET /healthz HTTP/<n>" 200`,      // and the background, counted
	} {
		if i := strings.Index(out, want); i < 0 {
			t.Errorf("%q is not on the page", want)
		} else if want != `"GET /healthz HTTP/<n>" 200` && bg >= 0 && i > bg {
			t.Errorf("%q is in the background, not in time order", want)
		}
	}
	if bg < 0 || len(out) > maxQueryReturnBytes {
		t.Errorf("no background section, or the page is %d bytes", len(out))
	}
	if strings.Contains(out[:max(bg, 0)], "checkpoint complete") {
		t.Errorf("a steady line was listed in time order")
	}
	if strings.Contains(out, "[ ]") {
		t.Errorf("the brackets the time was cut from were left behind")
	}
	t.Log("\n" + out)
}
