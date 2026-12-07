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

// levelOf reads a line's level, and its word for it.
func levelOf(line string) (sev int, word string) {
	head := line
	if len(head) > 200 {
		head = head[:200]
	}
	if m := logLevelRE.FindString(head); m != "" {
		word = m
	} else if m := logLevelKVRE.FindStringSubmatch(head); m != nil {
		word = strings.ToUpper(m[1])
	} else if len(line) > 5 && strings.IndexByte("IWEF", line[0]) >= 0 && line[1] >= '0' && line[1] <= '9' {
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
		switch {
		case logFailRE.MatchString(line):
			sev = sevError
		case logWarnRE.MatchString(line):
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
	return strings.Join(strings.Fields(out), " ")
}

// maskToken masks one token, or returns it as it is.
func maskToken(t string) string {
	// A trailing colon or period is punctuation, not part of the value.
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
			rest = line[:ts] + " " + line[te:]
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
		k := ls.kinds[tmpl]
		if k == nil {
			if len(ls.kinds) >= maxLogPatterns {
				if ls.overflow == nil {
					ls.overflow = &logKind{tmpl: "(every other kind of line, past " + strconv.Itoa(maxLogPatterns) + ")", firstLine: lineNo}
				}
				k = ls.overflow
			} else {
				k = &logKind{tmpl: tmpl, firstLine: lineNo, first: lt}
				ls.kinds[tmpl] = k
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
	cut := s[:maxQueryReturnBytes]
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
	cont int
}

// maxTimelineEntries bounds what one file contributes before the page is
// built, so a window over a flood of lines stays affordable.
const maxTimelineEntries = 200000

// TimelineWS is what several files said around one moment, merged in time
// order. around is the moment, in any of the forms a log line starts with;
// minutes is how far either side (0 for 5). A kind of line seen many times
// in the window is shown twice and then as one row that counts the rest,
// so a flood does not hide the line that matters.
func TimelineWS(sess *ToolSession, rels []string, around string, minutes int, match string) (string, error) {
	if len(rels) == 0 {
		return "", fmt.Errorf("paths is required")
	}
	at, _, _, ok := findLogTime(strings.TrimSpace(around))
	if !ok {
		return "", fmt.Errorf("around %q is not a time: give one as the log writes it, such as 2026-12-06T07:40:58, Dec  6 07:40:58 or 07:40:58", around)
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
	for _, rel := range rels {
		abs, err := resolveFor(sess, rel)
		if err != nil {
			return "", err
		}
		got, timed, err := readTimeline(abs, rel, at, window, re)
		if err != nil {
			return "", fmt.Errorf("read %q: %w", rel, err)
		}
		if !timed {
			untimed = append(untimed, rel)
		}
		all = append(all, got...)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].at.sub(all[j].at) < 0 })
	var b strings.Builder
	fmt.Fprintf(&b, "%s, %d minutes either side, from %s: %s lines.\n", at, minutes, strings.Join(rels, ", "), commas(len(all)))
	if len(untimed) > 0 {
		fmt.Fprintf(&b, "No times found in %s, so nothing from it is placed.\n", strings.Join(untimed, ", "))
	}
	// How often each kind occurs in the window, per file, to fold floods.
	total := map[string]int{}
	for _, e := range all {
		total[e.file+"\x00"+e.kind]++
	}
	shown := map[string]int{}
	for _, e := range all {
		key := e.file + "\x00" + e.kind
		shown[key]++
		n := shown[key]
		switch {
		case n <= 2:
			fmt.Fprintf(&b, "%s  %s:%d  %s", e.at, e.file, e.line, e.text)
			if e.cont > 0 {
				fmt.Fprintf(&b, "  [+%d trace lines]", e.cont)
			}
			b.WriteString("\n")
		case n == 3 && total[key] > 3:
			fmt.Fprintf(&b, "%s  %s  ... %s more like L%d in this window\n", e.at, e.file, commas(total[key]-2), e.line)
		case n == 3:
			fmt.Fprintf(&b, "%s  %s:%d  %s\n", e.at, e.file, e.line, e.text)
		}
		if b.Len() > maxQueryReturnBytes {
			break
		}
	}
	return capQuery(b.String()), nil
}

// readTimeline is one file's lines inside the window.
func readTimeline(path, rel string, at logTime, window float64, match *regexp.Regexp) ([]timelineEntry, bool, error) {
	_, timedShare, err := countLogLines(path)
	if err != nil {
		return nil, false, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	ls := &logShape{timed: timedShare >= 0.5}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var out []timelineEntry
	anyTime := false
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
			if inWindow && len(out) > 0 {
				out[len(out)-1].cont++
			}
			continue
		}
		inWindow = false
		if !hasTime {
			continue
		}
		anyTime = true
		d := lt.sub(at)
		if d < -window || d > window {
			continue
		}
		if match != nil && !match.MatchString(line) {
			continue
		}
		if len(out) >= maxTimelineEntries {
			continue
		}
		rest := strings.TrimSpace(line[:ts] + " " + line[te:])
		out = append(out, timelineEntry{at: lt, file: rel, line: lineNo, text: clipRunes(rest, 300), kind: maskLine(rest)})
		inWindow = true
	}
	return out, anyTime, sc.Err()
}
