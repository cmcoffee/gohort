// Log shape: a large log read the way a person skims one.
//
// Nobody good at this reads a log top to bottom. They look at its shape,
// find what is unusual and when it started, and read closely only around
// that. PatternsFileWS is that skim for one file and TimelineWS is the
// "what happened around then" across several. Neither calls a model, so an
// agent gets a page that says what is normal, what is odd and where, for
// the price of one small tool result, and spends its judgement on what the
// odd part means (docs/design/log-triage.md).
//
// The work is in four steps:
//
//   - each line is split into its time, its level and its message, and a
//     line that continues the one before (a stack trace) is grouped with it
//     rather than counted on its own;
//   - the parts of a message that vary between occurrences (times, numbers,
//     addresses, ids) are masked, so the millions of lines a log holds come
//     down to a few thousand kinds of line;
//   - each kind is counted across twenty slices of the file, which is what
//     tells one that started partway, one that burst and one that stopped;
//   - the kinds are ranked by how unusual they are: failures first, then
//     what started partway, bursts, what stopped and what is rare, with the
//     steady background last and shortest.

package files

import (
	"bufio"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"

	"github.com/cmcoffee/gohort/core/textutil"
)

const (
	// logSlices is how many equal parts of the file each kind of line is
	// counted in.
	logSlices = 20
	// maxLogPatterns bounds the kinds of line kept, so a file with no
	// repetition cannot exhaust memory. Lines past it are counted together.
	maxLogPatterns = 50000
	// logLineMax is how much of one line is read for its time, level and
	// kind. A 40 KB JSON line is one record either way.
	logLineMax = 2048
	// defaultLogTop is how many rows each section shows by default.
	defaultLogTop = 25
)

// logTime is a moment read from a line, with how much of it the line said.
type logTime struct {
	t    time.Time
	kind int // logFull: a date and a time; logNoYear: syslog's month and day; logClock: a time of day only
}

const (
	logFull = iota + 1
	logNoYear
	logClock
)

// logTimeRE finds a time near the start of a line: ISO 8601, Apache's
// [02/Jan/2006:15:04:05 -0700], syslog's "Jan  2 15:04:05", a bare time of
// day, and epoch seconds or milliseconds.
var logTimeRE = regexp.MustCompile(
	`(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?)` +
		`|(\d{2}/[A-Z][a-z]{2}/\d{4}:\d{2}:\d{2}:\d{2}(?: [+-]\d{4})?)` +
		`|((?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) {1,2}\d{1,2} \d{2}:\d{2}:\d{2})` +
		`|(\b\d{2}:\d{2}:\d{2}(?:[.,]\d+)?\b)` +
		`|(\b1\d{9}(?:\d{3})?(?:\.\d+)?\b)`)

// logTimeWindow is how far into a line its time is looked for.
const logTimeWindow = 120

// findLogTime returns the time a line starts with, and where in the line it
// was, or ok=false when it has none.
func findLogTime(line string) (lt logTime, start, end int, ok bool) {
	head := line
	if len(head) > logTimeWindow {
		head = head[:logTimeWindow]
	}
	m := logTimeRE.FindStringSubmatchIndex(head)
	if m == nil {
		return lt, 0, 0, false
	}
	for g := 1; g <= 5; g++ {
		if m[2*g] < 0 {
			continue
		}
		lt, ok = parseLogTime(head[m[2*g]:m[2*g+1]], g)
		return lt, m[0], m[1], ok
	}
	return lt, 0, 0, false
}

// parseLogTime reads one of logTimeRE's five forms; group says which.
func parseLogTime(s string, group int) (logTime, bool) {
	switch group {
	case 1:
		s = strings.Replace(s, ",", ".", 1)
		if s[10] == ' ' {
			s = s[:10] + "T" + s[11:]
		}
		// +0800 as +08:00, which RFC 3339 needs.
		if n := len(s); n > 5 && (s[n-5] == '+' || s[n-5] == '-') && !strings.Contains(s[n-5:], ":") {
			s = s[:n-2] + ":" + s[n-2:]
		}
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999"} {
			if t, err := time.Parse(layout, s); err == nil {
				return logTime{t: t, kind: logFull}, true
			}
		}
	case 2:
		for _, layout := range []string{"02/Jan/2006:15:04:05 -0700", "02/Jan/2006:15:04:05"} {
			if t, err := time.Parse(layout, s); err == nil {
				return logTime{t: t, kind: logFull}, true
			}
		}
	case 3:
		if t, err := time.Parse("Jan _2 15:04:05", strings.Join(strings.Fields(s), " ")); err == nil {
			return logTime{t: t, kind: logNoYear}, true
		}
		if t, err := time.Parse("Jan 2 15:04:05", strings.Join(strings.Fields(s), " ")); err == nil {
			return logTime{t: t, kind: logNoYear}, true
		}
	case 4:
		s = strings.Replace(s, ",", ".", 1)
		if t, err := time.Parse("15:04:05.999999999", s); err == nil {
			return logTime{t: t, kind: logClock}, true
		}
	case 5:
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return logTime{}, false
		}
		if f > 1e12 {
			f /= 1000
		}
		sec := int64(f)
		return logTime{t: time.Unix(sec, int64((f-float64(sec))*1e9)).UTC(), kind: logFull}, true
	}
	return logTime{}, false
}

// String is the time as a row shows it: as much as the line said.
func (lt logTime) String() string {
	switch lt.kind {
	case logFull:
		if lt.t.Nanosecond() != 0 {
			return lt.t.Format("2006-01-02 15:04:05.000")
		}
		return lt.t.Format("2006-01-02 15:04:05")
	case logNoYear:
		return lt.t.Format("Jan _2 15:04:05")
	case logClock:
		return lt.t.Format("15:04:05")
	}
	return ""
}

// sub is a-b in seconds, compared on what both say: a time of day only
// against a time of day, a month and day against a month and day.
func (lt logTime) sub(o logTime) float64 {
	a, b := lt.t, o.t
	switch {
	case lt.kind == logClock || o.kind == logClock:
		day := func(t time.Time) float64 {
			return float64(t.Hour()*3600+t.Minute()*60+t.Second()) + float64(t.Nanosecond())/1e9
		}
		return day(a) - day(b)
	case lt.kind == logNoYear || o.kind == logNoYear:
		a = time.Date(2000, a.Month(), a.Day(), a.Hour(), a.Minute(), a.Second(), a.Nanosecond(), time.UTC)
		b = time.Date(2000, b.Month(), b.Day(), b.Hour(), b.Minute(), b.Second(), b.Nanosecond(), time.UTC)
	}
	return a.Sub(b).Seconds()
}

// Levels, from the line's own word for it.
const (
	sevNone = iota
	sevWarn
	sevError
)

var (
	logLevelRE = regexp.MustCompile(`\b(TRACE|DEBUG|INFO|NOTICE|WARN|WARNING|ERROR|ERR|CRIT|CRITICAL|FATAL|PANIC|ALERT|EMERG|SEVERE)\b`)
	// level=error, "level":"warn", severity: error
	logLevelKVRE = regexp.MustCompile(`(?i)\b(?:level|severity|lvl)["']?\s*[=:]\s*["']?([a-z]+)`)
	// Words that say something failed, for a log that has no level.
	logFailRE = regexp.MustCompile(`(?i)\b(panic|fatal|exception|traceback|segfault|segmentation fault|out of memory|oom-kill|oom killer|killed process|core dumped|unhandled|stack overflow)\b`)
	logWarnRE = regexp.MustCompile(`(?i)\b(failed|failure|refused|denied|timed out|timeout|unreachable|retrying)\b`)
	// A stack frame: these are what a trace is made of, and not what it says.
	logFrameRE = regexp.MustCompile(`^\s*(at |File "|\.\.\. \d+ more|#\d+ |goroutine \d+|[a-zA-Z0-9_./]+\.go:\d+)`)
)

// logLevelWords are logLevelRE's words, for upperLevelWord.
var logLevelWords = map[string]bool{}

func init() {
	for _, w := range strings.Split("TRACE DEBUG INFO NOTICE WARN WARNING ERROR ERR CRIT CRITICAL FATAL PANIC ALERT EMERG SEVERE", " ") {
		logLevelWords[w] = true
	}
}

// upperLevelWord is the first whole word of s that is a level, as
// logLevelRE would find it, without the regex.
func upperLevelWord(s string) string {
	for i := 0; i < len(s); {
		if !isWordByte(s[i]) {
			i++
			continue
		}
		j := i
		for j < len(s) && isWordByte(s[j]) {
			j++
		}
		if j-i >= 3 && j-i <= 8 && logLevelWords[s[i:j]] {
			return s[i:j]
		}
		i = j
	}
	return ""
}

// bracketLevelWord is a level written in lower case inside brackets, as
// nginx's error log writes [error] and [warn] and a syslog priority reads
// <warning>: in capitals, as levelOf compares them. A bare lower-case
// "error" is a word in a sentence, not a level, so only bracketed ones count.
func bracketLevelWord(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] != '[' && s[i] != '<' {
			continue
		}
		closer := byte(']')
		if s[i] == '<' {
			closer = '>'
		}
		j := i + 1
		for j < len(s) && j-i <= 9 && s[j] >= 'a' && s[j] <= 'z' {
			j++
		}
		if j < len(s) && s[j] == closer && j > i+1 {
			if w := strings.ToUpper(s[i+1 : j]); logLevelWords[w] {
				return w
			}
		}
	}
	return ""
}

func isWordByte(c byte) bool {
	return c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// The words logFailRE and logWarnRE look for, lower case, as a cheap first
// test: a line with none of them cannot match.
var (
	logFailWords = []string{"panic", "fatal", "exception", "traceback", "segfault", "segmentation", "out of memory", "oom", "killed process", "core dumped", "unhandled", "stack overflow"}
	logWarnWords = []string{"fail", "refused", "denied", "timed out", "timeout", "unreachable", "retrying"}
)

// containsAny is whether s holds any of subs.
func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// mayHaveStatus is whether a line could hold an HTTP status where
// statusAt looks, as a cheap first test.
func mayHaveStatus(s string) bool {
	return containsAny(s, "HTTP/", "GET /", "POST /", "PUT /", "DELETE /", "PATCH /", "HEAD /", "OPTIONS /", "CONNECT /", "TRACE /", "tatus", "TATUS", "_code", "_CODE")
}

// levelOf reads a line's level, and its word for it.
func levelOf(line string) (sev int, word string) {
	head := line
	if len(head) > 200 {
		head = head[:200]
	}
	// Each pattern runs only on a line that has one of its words: most lines
	// of an access log have none, and five case-blind patterns over every
	// line were most of a skim's time.
	if m := upperLevelWord(head); m != "" {
		word = m
	} else if m := bracketLevelWord(head); m != "" {
		word = m
	} else if containsAny(strings.ToLower(head), "level", "severity", "lvl") {
		if m := logLevelKVRE.FindStringSubmatch(head); m != nil {
			word = strings.ToUpper(m[1])
		}
	}
	if word == "" && len(line) > 5 && strings.IndexByte("IWEF", line[0]) >= 0 && line[1] >= '0' && line[1] <= '9' {
		// glog: I1207 00:12:32.123456 ...
		word = map[byte]string{'I': "INFO", 'W': "WARN", 'E': "ERROR", 'F': "FATAL"}[line[0]]
	}
	switch word {
	case "WARN", "WARNING":
		sev = sevWarn
	case "ERROR", "ERR", "CRIT", "CRITICAL", "FATAL", "PANIC", "ALERT", "EMERG", "SEVERE":
		sev = sevError
	}
	if sev == sevNone && word == "" {
		low := strings.ToLower(line)
		switch {
		case httpStatus(head) >= 500:
			// An access log has no level: its status is the level.
			sev = sevError
		case containsAny(low, logFailWords...) && logFailRE.MatchString(line):
			sev = sevError
		case containsAny(low, logWarnWords...) && logWarnRE.MatchString(line):
			sev = sevWarn
		}
	}
	return sev, word
}

// maskLine is a line's kind: the line with what varies between occurrences
// masked. Times, numbers (with their units), addresses, UUIDs, hex and ids
// that mix letters with digits; words are kept, since the words are what
// make it the kind of line it is.
func maskLine(s string) string {
	// An HTTP status is what an access line says happened, so it is kept: a
	// 502 is not the same kind of line as a 200. Marked so the tokenizer
	// leaves it alone, and unmarked at the end.
	//
	// An access line's referrer and user agent are masked like an id: which
	// browser asked says nothing about what broke, and kept, each agent made
	// every status of every path a kind of its own.
	if mayHaveStatus(s) {
		s = keepStatuses(accessTailRE.ReplaceAllString(s, `$1"<ref>" "<agent>"`))
	}
	var b strings.Builder
	b.Grow(len(s))
	tok := 0 // start of the current token
	flush := func(end int) {
		if end > tok {
			b.WriteString(maskToken(s[tok:end]))
		}
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '"', '\'', '(', ')', '[', ']', '{', '}', ',', ';', '=', '<', '>', '|', '/', '@', '&', '?', '#', '!', '*', '\\', '`':
			flush(i)
			b.WriteByte(s[i])
			tok = i + 1
		}
	}
	flush(len(s))
	out := b.String()
	// Runs of masks are one mask: "<n> <n> <n>" is a list of numbers.
	for _, m := range []string{"<n>", "<id>", "<hex>"} {
		for strings.Contains(out, m+" "+m) {
			out = strings.ReplaceAll(out, m+" "+m, m)
		}
	}
	return strings.ReplaceAll(strings.Join(strings.Fields(out), " "), string(keepMark), "")
}

// keepStatuses marks each HTTP status in s with keepMark.
func keepStatuses(s string) string {
	at := statusAt(s)
	if len(at) == 0 {
		return s
	}
	sort.Ints(at)
	var p strings.Builder
	last := 0
	for _, i := range at {
		if i < last {
			continue
		}
		p.WriteString(s[last:i])
		p.WriteByte(keepMark)
		last = i
	}
	p.WriteString(s[last:])
	return p.String()
}

// keepMark marks a token maskLine keeps as it is. maskToken leaves anything
// that carries it alone: it is no number, hex, id or address.
const keepMark = '\x01'

// statusAt finds where a log writes an HTTP status, and returns the index of
// each (at most four): after the request in an access log ("GET /x
// HTTP/1.1" 502), after a method and path (GET /x 200 34ms), and as
// status=502 or "status":502. A scan, not a regex: it runs on every line of
// an access log, and the regex was most of a skim's time.
func statusAt(s string) []int {
	var at []int
	add := func(i int) {
		if i >= 0 && len(at) < 4 {
			at = append(at, i)
		}
	}
	// "... HTTP/1.1" 502
	for from := 0; ; {
		i := strings.Index(s[from:], "HTTP/")
		if i < 0 {
			break
		}
		j := from + i + 5
		for j < len(s) && (s[j] == '.' || (s[j] >= '0' && s[j] <= '9')) {
			j++
		}
		if j < len(s) && s[j] == '"' {
			add(threeDigitStatus(s, skipSpaces(s, j+1), true))
		}
		from = j
	}
	// GET /path 200
	for _, m := range httpMethods {
		for from := 0; ; {
			i := strings.Index(s[from:], m)
			if i < 0 {
				break
			}
			i += from
			from = i + len(m)
			if i > 0 && isWordByte(s[i-1]) {
				continue
			}
			j := i + len(m)
			for j < len(s) && s[j] != ' ' && s[j] != '\t' && s[j] != '"' {
				j++
			}
			add(threeDigitStatus(s, skipSpaces(s, j), true))
		}
	}
	// status=502, "status":502
	low := strings.ToLower(s)
	for _, key := range []string{"status", "response_code"} {
		for from := 0; ; {
			i := strings.Index(low[from:], key)
			if i < 0 {
				break
			}
			i += from
			from = i + len(key)
			if i > 0 && isWordByte(low[i-1]) && !strings.HasPrefix(low[max(0, i-5):], "http_") {
				continue
			}
			j := i + len(key)
			if strings.HasPrefix(low[j:], "_code") {
				j += 5
			} else if strings.HasPrefix(low[j:], "code") {
				j += 4
			}
			if j < len(s) && (s[j] == '"' || s[j] == '\'') {
				j++
			}
			j = skipSpaces(s, j)
			if j >= len(s) || (s[j] != '=' && s[j] != ':') {
				continue
			}
			j = skipSpaces(s, j+1)
			if j < len(s) && (s[j] == '"' || s[j] == '\'') {
				j++
			}
			add(threeDigitStatus(s, j, false))
		}
	}
	return at
}

// httpMethods are the request methods a request log starts its request with.
var httpMethods = []string{"GET /", "POST /", "PUT /", "DELETE /", "PATCH /", "HEAD /", "OPTIONS /", "CONNECT /", "TRACE /"}

// skipSpaces is the first index from i that is not a space or tab.
func skipSpaces(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return i
}

// threeDigitStatus is i when s has a status (100-599) there, standing on its
// own, and -1 when it has not. spaced asks for a space or the end after it.
func threeDigitStatus(s string, i int, spaced bool) int {
	if i+3 > len(s) || s[i] < '1' || s[i] > '5' || s[i+1] < '0' || s[i+1] > '9' || s[i+2] < '0' || s[i+2] > '9' {
		return -1
	}
	if i+3 < len(s) {
		c := s[i+3]
		if isWordByte(c) || c == '.' || (spaced && c != ' ' && c != '\t') {
			return -1
		}
	}
	return i
}

// accessTailRE is an access log's status and size, then its quoted
// referrer and user agent (the combined log format).
var accessTailRE = regexp.MustCompile(`(HTTP/[0-9.]+"\s+[1-5][0-9][0-9]\s+(?:[0-9]+|-)\s+)"[^"]*"\s+"[^"]*"`)

// httpStatus is the first HTTP status in a line, or 0.
func httpStatus(line string) int {
	if !mayHaveStatus(line) {
		return 0
	}
	at := statusAt(line)
	if len(at) == 0 {
		return 0
	}
	sort.Ints(at)
	n, _ := strconv.Atoi(line[at[0] : at[0]+3])
	return n
}

// kindKey is what kinds of line are told apart by. The masks for a varying
// value are one: an id that happened to draw only digits (<n>) is the same
// field as one that drew letters (<hex>, <id>), and a line is one kind
// whichever it drew. The page shows the first line's own masks.
func kindKey(tmpl string) string {
	k := strings.NewReplacer("<hex>", "<n>", "<id>", "<n>").Replace(tmpl)
	for strings.Contains(k, "<n> <n>") {
		k = strings.ReplaceAll(k, "<n> <n>", "<n>")
	}
	return k
}

// cutTime is a line with its time taken out, and the brackets round it when
// the time was all they held ([06/Dec/2026:02:41:09 +0000]).
func cutTime(line string, ts, te int) string {
	if ts > 0 && te < len(line) && line[ts-1] == '[' && line[te] == ']' {
		ts, te = ts-1, te+1
	}
	return line[:ts] + " " + line[te:]
}

// maskToken masks one token, or returns it as it is.
func maskToken(t string) string {
	// A trailing colon or period is punctuation, not part of the value.
	if strings.IndexByte(t, keepMark) >= 0 {
		return t
	}
	// A leading colon is the end of a key ("took":12), not part of the value.
	if len(t) > 1 && t[0] == ':' {
		return ":" + maskToken(t[1:])
	}
	trail := ""
	for len(t) > 1 && (t[len(t)-1] == ':' || t[len(t)-1] == '.') {
		trail = t[len(t)-1:] + trail
		t = t[:len(t)-1]
	}
	switch {
	case isUUID(t):
		return "<id>" + trail
	case isIPv4(t):
		return "<ip>" + trail
	case strings.Count(t, ":") >= 2 && isHexColons(t):
		if strings.Count(t, ":") == 2 && len(t) <= 15 && isClock(t) {
			return "<time>" + trail
		}
		return "<ip>" + trail
	case isClock(t):
		return "<time>" + trail
	case isNumberish(t):
		return "<n>" + trail
	case isHexish(t):
		return "<hex>" + trail
	case isMixedID(t) && !namedID(t):
		return "<id>" + trail
	}
	// key:value with a value that varies, as in "pid:4411" or "took:12ms".
	if i := strings.IndexByte(t, ':'); i > 0 && i < len(t)-1 {
		if v := maskToken(t[i+1:]); v != t[i+1:] {
			return t[:i+1] + v + trail
		}
	}
	// A dotted or dashed run with numbers in it: a version or a date.
	if digits(t) > 0 && strings.Trim(t, "0123456789.-_+:TZ") == "" {
		return "<n>" + trail
	}
	// A name with an id joined on: worker-3, user-3dfcef, db_2.
	if namedID(t) {
		parts := strings.FieldsFunc(t, func(r rune) bool { return r == '-' || r == '_' })
		changed := false
		for i, p := range parts {
			switch {
			case isNumberish(p):
				parts[i], changed = "<n>", true
			case (len(p) >= 4 && digits(p) > 0 && isHexWord(p)) || (len(p) >= 6 && isHexWord(p)):
				parts[i], changed = "<hex>", true
			case i > 0 && isMixedID(p):
				parts[i], changed = "<hex>", true
			}
		}
		if changed {
			// Put the separators back as they were.
			var b strings.Builder
			j := 0
			for i := 0; i < len(t); i++ {
				if t[i] == '-' || t[i] == '_' {
					b.WriteByte(t[i])
					continue
				}
				if i == 0 || t[i-1] == '-' || t[i-1] == '_' {
					b.WriteString(parts[j])
					j++
				}
			}
			return b.String() + trail
		}
	}
	return t + trail
}

// namedID is a name with an id joined on by a dash or underscore, the name
// first: worker-3, req-7f3a9c21, user_88f1ab. Masked part by part, so the
// name stays and the kind does not depend on how many digits the id drew.
func namedID(t string) bool {
	i := strings.IndexAny(t, "-_")
	return i > 0 && digits(t[:i]) == 0 && digits(t) > 0 || i > 0 && digits(t[:i]) == 0 && len(t)-i > 6 && isHexWord(strings.Map(func(r rune) rune {
		if r == '-' || r == '_' {
			return -1
		}
		return r
	}, t[i+1:]))
}

// isHexWord is made of hex digits only.
func isHexWord(t string) bool {
	for i := 0; i < len(t); i++ {
		if !isHexByte(t[i]) {
			return false
		}
	}
	return t != ""
}

func digits(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			n++
		}
	}
	return n
}

func isHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isUUID(t string) bool {
	if len(t) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if t[i] != '-' {
				return false
			}
		} else if !isHexByte(t[i]) {
			return false
		}
	}
	return true
}

func isIPv4(t string) bool {
	if i := strings.LastIndexByte(t, ':'); i > 0 {
		if _, err := strconv.Atoi(t[i+1:]); err == nil {
			t = t[:i]
		}
	}
	parts := strings.Split(t, ".")
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if n, err := strconv.Atoi(p); err != nil || n < 0 || n > 255 || len(p) > 3 {
			return false
		}
	}
	return true
}

func isHexColons(t string) bool {
	for i := 0; i < len(t); i++ {
		if t[i] != ':' && t[i] != '.' && !isHexByte(t[i]) {
			return false
		}
	}
	return true
}

// isClock is 15:04:05, with or without fractions.
func isClock(t string) bool {
	if len(t) < 8 || t[2] != ':' || t[5] != ':' {
		return false
	}
	for i, c := range []byte(t) {
		if i == 2 || i == 5 {
			continue
		}
		if i == 8 && (c == '.' || c == ',') {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// logUnits are what may follow a number and still leave it a number.
var logUnits = []string{"ms", "us", "µs", "ns", "s", "m", "h", "d", "kb", "mb", "gb", "tb", "kib", "mib", "gib", "b", "k", "%", "x"}

// isNumberish is a number, with a sign, a decimal part and a unit allowed.
func isNumberish(t string) bool {
	t = strings.TrimLeft(t, "+-")
	i := 0
	for i < len(t) && ((t[i] >= '0' && t[i] <= '9') || t[i] == '.' || t[i] == '_') {
		i++
	}
	if i == 0 || digits(t[:i]) == 0 {
		return false
	}
	if i == len(t) {
		return true
	}
	unit := strings.ToLower(t[i:])
	for _, u := range logUnits {
		if unit == u {
			return true
		}
	}
	return false
}

// isHexish is 0x... or a run of 8 or more hex digits with a digit in it.
func isHexish(t string) bool {
	if len(t) > 2 && (t[:2] == "0x" || t[:2] == "0X") {
		t = t[2:]
		for i := 0; i < len(t); i++ {
			if !isHexByte(t[i]) {
				return false
			}
		}
		return len(t) > 0
	}
	if len(t) < 8 || digits(t) == 0 {
		return false
	}
	for i := 0; i < len(t); i++ {
		if !isHexByte(t[i]) {
			return false
		}
	}
	return true
}

// isMixedID is a token of 6 or more that mixes letters with at least two
// digits: req-7f3a9c21, session_88f1, job42x17. A word with one digit in it
// (http2, ipv4) is left alone.
func isMixedID(t string) bool {
	if len(t) < 6 || digits(t) < 2 {
		return false
	}
	letters := false
	for i := 0; i < len(t); i++ {
		c := t[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			letters = true
		case (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.':
		default:
			return false
		}
	}
	return letters
}

// logKind is one kind of line and where it was seen.
type logKind struct {
	tmpl                string
	count               int
	firstLine, lastLine int
	first, last         logTime
	sev                 int
	word                string
	cont                int    // lines that continued it (a trace)
	trace               string // the first of those that says something
	slices              [logSlices]int32
	section             string
	note                string
}

// logShape is what one pass over a file found.
type logShape struct {
	name             string
	lines, records   int
	matched          bool // a match filter was given
	timed            bool // most lines start with a time
	first, last      logTime
	errors, warnings int
	kinds            map[string]*logKind
	overflow         *logKind
	order            []*logKind
}

// readLogShape reads a file into kinds of line, in two passes: one to count
// the lines (so each can be placed in its slice), one to read them.
func readLogShape(path, name string, match *regexp.Regexp) (*logShape, error) {
	total, timedShare, err := countLogLines(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ls := &logShape{name: name, lines: total, matched: match != nil, timed: timedShare >= 0.5, kinds: map[string]*logKind{}}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var cur *logKind // the kind the current record belongs to, nil when it was filtered out
	skipping := false
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := sc.Text()
		if len(line) > logLineMax {
			line = line[:logLineMax]
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		lt, ts, te, hasTime := findLogTime(line)
		if ls.isContinuation(line, hasTime, ts) {
			if skipping || cur == nil {
				continue
			}
			cur.cont++
			if cur.trace == "" && !logFrameRE.MatchString(line) {
				cur.trace = clipRunes(strings.TrimSpace(line), 160)
			}
			continue
		}
		if match != nil && !match.MatchString(line) {
			skipping, cur = true, nil
			continue
		}
		skipping = false
		ls.records++
		rest := line
		if hasTime {
			rest = cutTime(line, ts, te)
			if ls.first.kind == 0 {
				ls.first = lt
			}
			ls.last = lt
		}
		sev, word := levelOf(rest)
		// The level has its own column, so it is not part of the kind.
		if word != "" {
			if i := strings.Index(rest, word); i >= 0 && i < 200 {
				rest = rest[:i] + rest[i+len(word):]
			}
		}
		switch sev {
		case sevError:
			ls.errors++
		case sevWarn:
			ls.warnings++
		}
		tmpl := clipRunes(maskLine(rest), 240)
		key := kindKey(tmpl)
		k := ls.kinds[key]
		if k == nil {
			if len(ls.kinds) >= maxLogPatterns {
				if ls.overflow == nil {
					ls.overflow = &logKind{tmpl: "(every other kind of line, past " + strconv.Itoa(maxLogPatterns) + ")", firstLine: lineNo}
				}
				k = ls.overflow
			} else {
				k = &logKind{tmpl: tmpl, firstLine: lineNo, first: lt}
				ls.kinds[key] = k
				ls.order = append(ls.order, k)
			}
		}
		k.count++
		k.lastLine = lineNo
		if hasTime {
			if k.first.kind == 0 {
				k.first = lt
			}
			k.last = lt
		}
		if sev > k.sev {
			k.sev, k.word = sev, word
		} else if k.word == "" {
			k.word = word
		}
		k.slices[sliceOf(lineNo, total)]++
		cur = k
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return ls, nil
}

// countLogLines counts a file's lines, and what share of its first 2,000
// non-empty lines start with a time.
func countLogLines(path string) (int, float64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	n, sampled, timed := 0, 0, 0
	for sc.Scan() {
		n++
		if sampled < 2000 {
			line := sc.Text()
			if strings.TrimSpace(line) == "" {
				continue
			}
			sampled++
			if _, start, _, ok := findLogTime(line); ok && start < 40 {
				timed++
			}
		}
	}
	if sampled == 0 {
		return n, 0, sc.Err()
	}
	return n, float64(timed) / float64(sampled), sc.Err()
}

// isContinuation says whether a line carries on the record before it. In a
// log whose lines start with a time, a line that does not is a
// continuation; in one without times, an indented line or a trace's own
// lines are.
func (ls *logShape) isContinuation(line string, hasTime bool, at int) bool {
	if ls.timed {
		return !hasTime || at >= 40
	}
	if line[0] == ' ' || line[0] == '\t' {
		return true
	}
	return strings.HasPrefix(line, "Caused by") || logFrameRE.MatchString(line)
}

func sliceOf(lineNo, total int) int {
	if total <= 0 {
		return 0
	}
	s := (lineNo - 1) * logSlices / total
	if s >= logSlices {
		s = logSlices - 1
	}
	return s
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

// firstSlice and lastSlice are the parts of the file a kind first and last
// appears in.
func (k *logKind) firstSlice() int {
	for i, n := range k.slices {
		if n > 0 {
			return i
		}
	}
	return 0
}

func (k *logKind) lastSlice() int {
	for i := logSlices - 1; i >= 0; i-- {
		if k.slices[i] > 0 {
			return i
		}
	}
	return 0
}

// rank sorts the kinds into sections by how unusual they are. Each kind is
// in one section, the first that fits.
func (ls *logShape) rank() map[string][]*logKind {
	out := map[string][]*logKind{}
	put := func(section string, k *logKind, note string) {
		k.section, k.note = section, note
		out[section] = append(out[section], k)
	}
	for _, k := range ls.order {
		fs, lsl := k.firstSlice(), k.lastSlice()
		mean := float64(k.count) / logSlices
		peak, peakAt := int32(0), 0
		active := 0
		for i, n := range k.slices {
			if n > peak {
				peak, peakAt = n, i
			}
			if i >= fs && i <= lsl && n > 0 {
				active++
			}
		}
		span := lsl - fs + 1
		switch {
		case k.sev == sevError:
			put("failures", k, "")
		case fs >= 4 && k.count >= 3:
			put("started", k, "not in the first "+strconv.Itoa(fs*100/logSlices)+"% of the file")
		case fs < 4 && peak >= 20 && float64(peak) >= 4*mean:
			put("bursts", k, fmt.Sprintf("%d in lines %d-%d, %.0fx its usual rate", peak, ls.sliceStart(peakAt), ls.sliceStart(peakAt+1)-1, float64(peak)/mean))
		case k.count >= 20 && fs <= 2 && lsl <= 15 && float64(active) >= 0.7*float64(span):
			put("stopped", k, "steady, then not after line "+strconv.Itoa(k.lastLine))
		case k.sev == sevWarn:
			put("warnings", k, "")
		case k.count <= 3:
			put("rare", k, "")
		default:
			out["background"] = append(out["background"], k)
		}
	}
	byFirst := func(ks []*logKind) {
		sort.SliceStable(ks, func(i, j int) bool { return ks[i].firstLine < ks[j].firstLine })
	}
	for _, s := range []string{"failures", "started", "bursts", "stopped", "warnings", "rare"} {
		byFirst(out[s])
	}
	sort.SliceStable(out["background"], func(i, j int) bool { return out["background"][i].count > out["background"][j].count })
	return out
}

// sliceStart is the first line of slice s.
func (ls *logShape) sliceStart(s int) int {
	return s*ls.lines/logSlices + 1
}

// logSection is one section of the page: its heading and what it holds.
var logSections = []struct{ key, title string }{
	{"failures", "Errors and failures"},
	{"started", "Started partway through"},
	{"bursts", "Bursts"},
	{"stopped", "Stopped"},
	{"warnings", "Warnings"},
	{"rare", "Rare (3 times or fewer)"},
	{"background", "Background (the most frequent)"},
}

// render is the page for one file.
func (ls *logShape) render(top int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s lines, %s records, %s kinds of line", ls.name, commas(ls.lines), commas(ls.records), commas(len(ls.kinds)))
	if ls.first.kind != 0 {
		fmt.Fprintf(&b, ", %s to %s", ls.first, ls.last)
	}
	fmt.Fprintf(&b, ". %s, %s.", countOf(ls.errors, "error"), countOf(ls.warnings, "warning"))
	if ls.matched {
		b.WriteString(" Only lines matching the filter were counted.")
	}
	b.WriteString("\nEach row: how many, the first line it is on (read_lines from there for the real thing), when, the level, and the line with what varies masked (<n> numbers, <ip>, <id>, <hex>, <time>).\n")
	sections := ls.rank()
	for _, s := range logSections {
		ks := sections[s.key]
		if len(ks) == 0 {
			continue
		}
		limit := top
		if s.key == "background" {
			limit = min(top, 10)
		}
		fmt.Fprintf(&b, "\n%s (%d):\n", s.title, len(ks))
		for i, k := range ks {
			if i == limit {
				fmt.Fprintf(&b, "  ... and %d more\n", len(ks)-limit)
				break
			}
			b.WriteString(k.row())
		}
	}
	if ls.overflow != nil {
		fmt.Fprintf(&b, "\nPast %s kinds of line, the rest (%s lines) were counted together and are not ranked; filter with match to look at them.\n",
			commas(maxLogPatterns), commas(ls.overflow.count))
	}
	return b.String()
}

// row is one kind of line on the page.
func (k *logKind) row() string {
	when := k.first.String()
	if when == "" {
		when = "-"
	}
	word := k.word
	if word == "" {
		word = "-"
	}
	s := fmt.Sprintf("  %7s  L%-9d %-19s %-5s %s", commas(k.count), k.firstLine, when, word, k.tmpl)
	if k.cont > 0 {
		s += fmt.Sprintf("  [+%s trace lines", commas(k.cont))
		if k.trace != "" {
			s += ": " + k.trace
		}
		s += "]"
	}
	if k.note != "" {
		s += "  (" + k.note + ")"
	}
	return s + "\n"
}

// countOf is "1 error", "3 errors".
func countOf(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return commas(n) + " " + noun + "s"
}

// commas writes 2184330 as 2,184,330.
func commas(n int) string {
	s := strconv.Itoa(n)
	if n < 0 {
		return "-" + commas(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// PatternsFileWS is a log's shape: its kinds of line, the unusual ones first.
// match, when given, counts only the lines it matches; top is how many rows
// each section shows (0 for the default).
func PatternsFileWS(sess *ToolSession, rel, match string, top int) (string, error) {
	var re *regexp.Regexp
	if strings.TrimSpace(match) != "" {
		var err error
		if re, err = regexp.Compile(match); err != nil {
			return "", fmt.Errorf("invalid match: %w", err)
		}
	}
	if top <= 0 {
		top = defaultLogTop
	}
	abs, err := resolveFor(sess, rel)
	if err != nil {
		return "", err
	}
	ls, err := readLogShape(abs, rel, re)
	if err != nil {
		return "", fmt.Errorf("read %q: %w", rel, err)
	}
	if ls.records == 0 {
		if re != nil {
			return fmt.Sprintf("[no lines in %s match %q (%s lines)]", rel, match, commas(ls.lines)), nil
		}
		return fmt.Sprintf("[%s has no lines]", rel), nil
	}
	return capQuery(ls.render(top)), nil
}

// capQuery holds a page to maxQueryReturnBytes, cut at a line.
func capQuery(s string) string {
	if len(s) <= maxQueryReturnBytes {
		return strings.TrimRight(s, "\n")
	}
	cut := textutil.HeadBytes(s, maxQueryReturnBytes)
	if i := strings.LastIndexByte(cut, '\n'); i > 0 {
		cut = cut[:i]
	}
	return cut + "\n... [cut at 32 KB: ask for fewer rows with top, or filter with match]"
}

// timelineEntry is one line of one file inside the window.
type timelineEntry struct {
	at   logTime
	file string
	line int
	text string
	kind string
	sev  int
	cont int
}

// maxTimelineEntries bounds what one file contributes before the page is
// built, so a window over a flood of lines stays affordable.
const maxTimelineEntries = 200000

// timelineBackgroundRows is how many background kinds the page counts.
const timelineBackgroundRows = 15

// timelineContext is how many windows' worth either side of the window is
// read, not shown, to judge the window by: whether a kind is rare, whether
// it was there before or goes on after. A ten-minute window alone cannot
// tell a line that is unusual from one that is merely sparse.
const timelineContext = 4

// timelineFile is what one file said in and around the window.
type timelineFile struct {
	entries []timelineEntry
	timed   bool
	// How often each kind was seen in the context before and after the
	// window, and how much of the context the file covers each side (a log
	// that starts inside the window has nothing before it to judge by).
	pre, post         map[string]int
	preSpan, postSpan float64
}

// timelineKind is one kind of line of one file, across the window.
type timelineKind struct {
	count       int
	first, last logTime
	firstAt     int // index in the merged entries
	lastAt      int
	sev         int
	pre, post   int
	note        string // why it is in time order, when it is
	stops       bool   // shown at its last line, where it stopped
}

// timelineAround reads the moment: as a log writes it, or a clock time
// without seconds (02:41, 2:41).
func timelineAround(around string) (logTime, bool) {
	around = strings.TrimSpace(around)
	for _, try := range []string{around, around + ":00", "0" + around + ":00"} {
		if at, start, end, ok := findLogTime(try); ok && start == 0 && end == len(try) {
			return at, true
		}
	}
	at, _, _, ok := findLogTime(around)
	return at, ok
}

// TimelineWS is what several files said around one moment. around is the
// moment, in any of the forms a log line starts with; minutes is how far
// either side (0 for 5).
//
// A busy window is mostly background, and listing it in time order spends
// the page on the first seconds of it. So the page is in two parts. In time
// order, the lines that say something happened: errors and warnings, kinds
// rare around the window, kinds that start in it, and kinds that stop in it
// (shown at their last line). A kind seen often is shown twice and then
// counted. After that, the background, one row per kind with how many and
// over what span. Each judgement is made against what the files said for
// timelineContext windows either side, which the page does not show.
func TimelineWS(sess *ToolSession, rels []string, around string, minutes int, match string) (string, error) {
	if len(rels) == 0 {
		return "", fmt.Errorf("paths is required")
	}
	at, ok := timelineAround(around)
	if !ok {
		return "", fmt.Errorf("around %q is not a time: give one as the log writes it, such as 2026-12-06T07:40:58, Dec  6 07:40:58, 07:40:58 or 07:40", around)
	}
	if minutes <= 0 {
		minutes = 5
	}
	var re *regexp.Regexp
	if strings.TrimSpace(match) != "" {
		var err error
		if re, err = regexp.Compile(match); err != nil {
			return "", fmt.Errorf("invalid match: %w", err)
		}
	}
	window := float64(minutes * 60)
	var all []timelineEntry
	var untimed []string
	files := map[string]*timelineFile{}
	for _, rel := range rels {
		abs, err := resolveFor(sess, rel)
		if err != nil {
			return "", err
		}
		tf, err := readTimeline(abs, rel, at, window, re)
		if err != nil {
			return "", fmt.Errorf("read %q: %w", rel, err)
		}
		if !tf.timed {
			untimed = append(untimed, rel)
		}
		files[rel] = tf
		all = append(all, tf.entries...)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].at.sub(all[j].at) < 0 })

	kinds := map[string]*timelineKind{}
	var order []string
	for i, e := range all {
		key := e.file + "\x00" + e.kind
		k := kinds[key]
		if k == nil {
			tf := files[e.file]
			k = &timelineKind{first: e.at, firstAt: i, pre: tf.pre[e.kind], post: tf.post[e.kind]}
			kinds[key] = k
			order = append(order, key)
		}
		k.count++
		k.last, k.lastAt = e.at, i
		k.sev = max(k.sev, e.sev)
	}
	ctxMin := minutes * timelineContext
	for _, key := range order {
		k := kinds[key]
		tf := files[key[:strings.IndexByte(key, 0)]]
		// The kind's rate in the window, and so how many it would have had
		// in the context either side had it gone on as it did here.
		rate := float64(k.count) / (2 * window)
		before := rate * tf.preSpan
		after := rate * (tf.postSpan + max(0, window-k.last.sub(at)))
		switch {
		case k.sev != sevNone:
			k.note = "error"
			if k.sev == sevWarn {
				k.note = "warning"
			}
			if k.pre > 0 {
				k.note += fmt.Sprintf("; already %s in the %d minutes before", commas(k.pre), ctxMin)
			}
		case k.pre+k.count+k.post <= 3:
			k.note = "rare"
		// A start or a stop needs enough lines to be one: a kind seen twice
		// in ten minutes that is not seen after is just sparse.
		case k.count >= 5 && k.pre == 0 && before >= 5:
			k.note = "starts here"
		case k.count >= 5 && k.post == 0 && after >= 5:
			k.note = fmt.Sprintf("stops: the last of %s in the window, none in the %d minutes after", commas(k.count), ctxMin)
			k.stops = true
		}
	}

	var head, timed, bg strings.Builder
	fmt.Fprintf(&head, "%s, %d minutes either side, from %s: %s lines in %s kinds.\n", at, minutes, strings.Join(rels, ", "), commas(len(all)), commas(len(kinds)))
	if len(untimed) > 0 {
		fmt.Fprintf(&head, "No times found in %s, so nothing from it is placed.\n", strings.Join(untimed, ", "))
	}
	row := func(b *strings.Builder, e timelineEntry) {
		fmt.Fprintf(b, "%s  %s:%d  %s", e.at, e.file, e.line, e.text)
		if e.cont > 0 {
			fmt.Fprintf(b, "  [+%d trace lines]", e.cont)
		}
	}
	shown := map[string]int{}
	notable := 0
	for i, e := range all {
		key := e.file + "\x00" + e.kind
		k := kinds[key]
		if k.note == "" {
			continue
		}
		if k.stops {
			if i == k.lastAt {
				notable++
				row(&timed, e)
				fmt.Fprintf(&timed, "  (%s)\n", k.note)
			}
			continue
		}
		shown[key]++
		switch n := shown[key]; {
		case n == 1:
			notable++
			row(&timed, e)
			switch {
			case k.count > 1:
				fmt.Fprintf(&timed, "  (%s; %s in the window)", k.note, commas(k.count))
			case k.note != "rare":
				fmt.Fprintf(&timed, "  (%s)", k.note)
			}
			timed.WriteString("\n")
		case n <= 3 && k.count <= 3:
			row(&timed, e)
			timed.WriteString("\n")
		case n == 2:
			fmt.Fprintf(&timed, "%s  %s  ... %s more like L%d, to %s\n", e.at, e.file, commas(k.count-1), all[k.firstAt].line, k.last)
		}
	}
	var quiet []string
	for _, key := range order {
		if kinds[key].note == "" {
			quiet = append(quiet, key)
		}
	}
	sort.SliceStable(quiet, func(i, j int) bool { return kinds[quiet[i]].count > kinds[quiet[j]].count })
	if len(quiet) > 0 {
		fmt.Fprintf(&bg, "\nBackground through the window (%s kinds, the most frequent first; each row: how many, file and first line, span, the line with what varies masked):\n", commas(len(quiet)))
		for i, key := range quiet {
			if i == timelineBackgroundRows {
				fmt.Fprintf(&bg, "  ... and %s more kinds\n", commas(len(quiet)-i))
				break
			}
			k := kinds[key]
			e := all[k.firstAt]
			fmt.Fprintf(&bg, "  %7s  %s:%d  %s to %s  %s\n", commas(k.count), e.file, e.line, k.first, k.last, clipRunes(maskLine(e.text), 200))
		}
	}
	if notable > 0 {
		fmt.Fprintf(&head, "\nIn time order: errors, warnings, lines rare around the window, and kinds that start or stop in it, each judged against the %d minutes either side (%s kinds):\n", ctxMin, commas(notable))
	} else {
		head.WriteString("\nNothing in the window stands out: no errors or warnings, no rare lines, and no kind starts or stops in it.\n")
	}
	// The background is short and always shown; time order gets the rest.
	room := maxQueryReturnBytes - head.Len() - bg.Len() - 200
	body := timed.String()
	if len(body) > room && room > 0 {
		cut := body[:room]
		if i := strings.LastIndexByte(cut, '\n'); i > 0 {
			cut = cut[:i+1]
		}
		body = cut + "... [cut: narrow the window with minutes, or filter with match]\n"
	}
	return capQuery(head.String() + body + bg.String()), nil
}

// readTimeline is one file's lines inside the window, and its kinds counted
// in the context either side.
func readTimeline(path, rel string, at logTime, window float64, match *regexp.Regexp) (*timelineFile, error) {
	_, timedShare, err := countLogLines(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ls := &logShape{timed: timedShare >= 0.5}
	tf := &timelineFile{pre: map[string]int{}, post: map[string]int{}}
	ctx := window * (1 + timelineContext)
	var firstD, lastD float64
	seen := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	inWindow := false
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := sc.Text()
		if len(line) > logLineMax {
			line = line[:logLineMax]
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		lt, ts, te, hasTime := findLogTime(line)
		if ls.isContinuation(line, hasTime, ts) {
			if inWindow && len(tf.entries) > 0 {
				tf.entries[len(tf.entries)-1].cont++
			}
			continue
		}
		inWindow = false
		if !hasTime {
			continue
		}
		tf.timed = true
		d := lt.sub(at)
		if d < -ctx || d > ctx {
			continue
		}
		if !seen || d < firstD {
			firstD = d
		}
		if !seen || d > lastD {
			lastD = d
		}
		seen = true
		if match != nil && !match.MatchString(line) {
			continue
		}
		rest := strings.TrimSpace(cutTime(line, ts, te))
		if d < -window || d > window {
			if len(tf.pre)+len(tf.post) < maxLogPatterns {
				k := kindKey(maskLine(rest))
				if d < 0 {
					tf.pre[k]++
				} else {
					tf.post[k]++
				}
			}
			continue
		}
		if len(tf.entries) >= maxTimelineEntries {
			continue
		}
		sev, _ := levelOf(rest)
		tf.entries = append(tf.entries, timelineEntry{at: lt, file: rel, line: lineNo, text: clipRunes(rest, 300), kind: kindKey(maskLine(rest)), sev: sev})
		inWindow = true
	}
	if seen {
		tf.preSpan = max(0, -window-firstD)
		tf.postSpan = max(0, lastD-window)
	}
	return tf, sc.Err()
}
