// Reading shape out of a log file: what format it is, what
// time each line carries, how severe it claims to be, which host emitted it.
//
// All of it is derived once during the ingest pass and stored on the file's
// index entry, because the alternative is re-deriving it on every question. The
// detection is deliberately shallow — five formats, matched on a sample — since
// the cost of being wrong is a file reported as "text" and searched literally,
// which is exactly what an unrecognized format should get anyway.
//
// Timestamps without a zone are read as UTC. Nothing in a bare log line says
// otherwise, and a consistent wrong zone still orders a timeline correctly,
// where a guessed local zone silently shifts one file against another. A zone
// NAME after the time ("PDT", "IST") counts as no zone: abbreviations are
// ambiguous (IST is three different offsets), so the time is read as written,
// the same wall-clock reading a since/until with no zone gets.
package bundle

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxSearchHits is how many hits one search_bundle call keeps. The
	// reply arrives as its first page and read_output reads on through the
	// rest (budget.go), so this bounds what one search holds, not what one
	// reply puts in front of the model.
	MaxSearchHits = 1000
	// MaxTimelineLines caps one merged timeline.
	MaxTimelineLines = 300
	// formatSample is how many lines are examined to decide a file's
	// format. Enough to get past a header banner, small enough that the
	// decision costs one slice.
	formatSample = 60
)

// Format names stored on File.Format.
const (
	FormatSyslog = "syslog" // "Mar 14 02:11:09 host proc[1]: msg"
	FormatISO    = "iso"    // leading ISO-8601 / RFC3339 timestamp
	FormatCLF    = "clf"    // Common/Combined Log Format (web access logs)
	FormatJSONL  = "jsonl"  // one JSON object per line
	FormatText   = "text"   // nothing recognized
)

var (
	// reISOTime matches an ISO-8601 date-time anywhere in a line, with an
	// optional fractional part and an optional zone. Anywhere rather than
	// anchored because a JSON line carries it inside a field. The date may
	// be written with slashes, "2026/10/27 23:25:22", as Go's log package
	// and many others write it: year first either way, so never ambiguous.
	reISOTime = regexp.MustCompile(`(\d{4})[-/](\d{2})[-/](\d{2})[T ](\d{2}):(\d{2}):(\d{2})(\.\d+)?(Z|[+-]\d{2}:?\d{2})?`)
	// reBracketDate matches a line that opens with a bracketed day-month-year
	// stamp and a zone, "[22-Nov-2026 21:41:31 UTC]", as PHP writes its error
	// log; the zone may be a name such as America/New_York. Anchored: it is
	// the line's own time, where an ISO time found anywhere in the line may be
	// one the line is quoting.
	reBracketDate = regexp.MustCompile(`^\[(\d{2}-[A-Z][a-z]{2}-\d{4} \d{2}:\d{2}:\d{2})(?: ([A-Za-z][A-Za-z0-9_/+-]*))?\]`)
	// reCLFTime matches the bracketed timestamp of a web access log.
	reCLFTime = regexp.MustCompile(`\[(\d{2}/\w{3}/\d{4}:\d{2}:\d{2}:\d{2} [+-]\d{4})\]`)
	// reSyslogTime matches the classic BSD syslog prefix — which carries no
	// year, the reason File.YearInferred exists.
	reSyslogTime = regexp.MustCompile(`^([A-Z][a-z]{2}) {1,2}(\d{1,2}) (\d{2}:\d{2}:\d{2})`)
	// reSyslogHost pulls the hostname that follows the syslog timestamp.
	reSyslogHost = regexp.MustCompile(`^[A-Z][a-z]{2} {1,2}\d{1,2} \d{2}:\d{2}:\d{2} (\S+) `)
	// reSeverity matches an uppercase severity token standing on its own.
	// Uppercase only: "error" inside prose is not a severity field, and
	// counting it would make every README look like an outage.
	reSeverity = regexp.MustCompile(`\b(EMERG|ALERT|CRITICAL|CRIT|FATAL|PANIC|ERROR|ERR|WARNING|WARN|NOTICE|INFO|DEBUG|TRACE)\b`)
	// reLevelField matches a level written as a field, in any case: the
	// JSON and key=value logs that say "level":"error" or level=warn, which
	// the uppercase token never sees. A field is a declaration, so its case
	// does not matter the way a bare word's does.
	reLevelField = regexp.MustCompile(`(?i)\b(?:level|severity|lvl|loglevel)"?\s*[:=]\s*"?(emerg|alert|critical|crit|fatal|panic|error|err|warning|warn|notice|info|debug|trace)\b`)
)

// severityCanon collapses the spellings that mean the same thing, so a
// histogram over a bundle whose files disagree still adds up.
var severityCanon = map[string]string{
	"EMERG": "EMERG", "ALERT": "ALERT",
	"CRITICAL": "CRIT", "CRIT": "CRIT",
	"FATAL": "FATAL", "PANIC": "FATAL",
	"ERROR": "ERROR", "ERR": "ERROR",
	"WARNING": "WARN", "WARN": "WARN",
	"NOTICE": "NOTICE", "INFO": "INFO",
	"DEBUG": "DEBUG", "TRACE": "TRACE",
}

// DetectFormat decides a file's format from a sample of its lines. A
// format has to explain a majority of the non-empty sample to win, so a log
// with one ISO-stamped banner at the top is not misread as an ISO log.
func DetectFormat(sample []string) string {
	var nonEmpty int
	counts := map[string]int{}
	for _, ln := range sample {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		nonEmpty++
		switch {
		case reCLFTime.MatchString(t):
			counts[FormatCLF]++
		case reSyslogTime.MatchString(t):
			counts[FormatSyslog]++
		case len(stampLayoutsOf(t)) > 0:
			// A line that opens with its own time in a layout of the table.
			// Before the ISO case: such a line may quote an ISO time (a SAML
			// IssueInstant), and the time it opens with is its own. Every
			// layout that reads it counts, so a file of slash dates settles
			// day-first or month-first on the lines only one of them can read.
			for _, name := range stampLayoutsOf(t) {
				counts[formatStampPrefix+name]++
			}
		case strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}") && reISOTime.MatchString(t):
			counts[FormatJSONL]++
		case reISOTime.MatchString(t):
			counts[FormatISO]++
		}
	}
	if nonEmpty == 0 {
		return FormatText
	}
	best, bestN := FormatText, 0
	// Iterated in a fixed order so a tie resolves the same way every ingest;
	// ranging a map here would make the stored format non-deterministic.
	for _, f := range append([]string{FormatCLF, FormatSyslog}, append(stampFormats(), FormatJSONL, FormatISO)...) {
		if counts[f] > bestN {
			best, bestN = f, counts[f]
		}
	}
	if bestN*2 < nonEmpty {
		return FormatText
	}
	return best
}

// ParseTime extracts the timestamp from one line. year supplies the
// missing year for formats that carry none (syslog); it is ignored otherwise.
func ParseTime(format string, year int, line string) (time.Time, bool) {
	// A file settled on a layout of the table reads only that layout, at the
	// start of the line: a line without it (a stack trace's continuation) has
	// no time of its own.
	if name, ok := strings.CutPrefix(format, formatStampPrefix); ok {
		for _, l := range stampLayouts {
			if l.name == name {
				return l.read(strings.TrimSpace(line))
			}
		}
		return time.Time{}, false
	}
	switch format {
	case FormatCLF:
		if m := reCLFTime.FindStringSubmatch(line); m != nil {
			if t, err := time.Parse("02/Jan/2006:15:04:05 -0700", m[1]); err == nil {
				return t.UTC(), true
			}
		}
		return time.Time{}, false
	case FormatSyslog:
		m := reSyslogTime.FindStringSubmatch(line)
		if m == nil {
			return time.Time{}, false
		}
		if year <= 0 {
			return time.Time{}, false
		}
		t, err := time.ParseInLocation("2006 Jan 2 15:04:05",
			fmt.Sprintf("%d %s %s %s", year, m[1], m[2], m[3]), time.UTC)
		if err != nil {
			return time.Time{}, false
		}
		return t, true
	default:
		// A line opening with its own bracketed date (PHP's error log) is
		// dated by it, before any ISO time found anywhere in the line. Such a
		// file detects as text, and its lines were dated by whatever ISO time
		// they happened to quote (a SAML IssueInstant), with every line after
		// inheriting it.
		if t, ok := parseBracketDate(line); ok {
			return t, true
		}
		// A line that opens with a time no layout reads is left undated:
		// the ISO time found further along is one it quotes, and dating it
		// by that is how a quoted time came to stand for a whole stretch of
		// a file. OpensWithUnreadTime names it to whoever asked.
		if OpensWithUnreadTime(line) {
			if loc := reISOTime.FindStringIndex(line); loc == nil || loc[0] > openingStampSpan {
				return time.Time{}, false
			}
		}
		// iso / jsonl / text all resolve through the same ISO matcher: a
		// "text" file with timestamps is more useful searched by time than
		// declared untimed.
		m := reISOTime.FindString(line)
		if m == "" {
			return time.Time{}, false
		}
		return parseISOish(m)
	}
}

// formatStampPrefix marks a format that is a layout of the table: the format
// stored for a file is "stamp:" and the layout's name.
const formatStampPrefix = "stamp:"

// openingStampSpan is how far into a line its own time may start (a level or
// a bracket ahead of it) and still be the time the line opens with.
const openingStampSpan = 24

// stampLayout is a timestamp a line opens with, read only at its start, since
// a time further along is one the line quotes. A file is read by one layout,
// chosen when it is taken in (DetectFormat), never line by line, which is what
// makes a date that could be read either way (11/12/2026) safe: the file's
// other lines settle it.
type stampLayout struct {
	name string
	re   *regexp.Regexp // anchored at the line's start
	from func(m []string) (time.Time, bool)
}

func (l stampLayout) read(line string) (time.Time, bool) {
	m := l.re.FindStringSubmatch(line)
	if m == nil {
		return time.Time{}, false
	}
	t, ok := l.from(m)
	if !ok || t.Year() < 1990 || t.Year() > 2100 {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// stampLayouts are the opening times read beyond ISO, web access and syslog,
// in the order a tie between them is settled.
var stampLayouts = []stampLayout{
	// PHP's error log: [22-Nov-2026 21:41:31 UTC], or a named zone.
	{"php", reBracketDate, func(m []string) (time.Time, bool) { return parseBracketDate(m[0]) }},
	// Apache's error log: [Sun Nov 22 21:41:31.123456 2026].
	{"apache", regexp.MustCompile(`^\[(?:[A-Z][a-z]{2} )?([A-Z][a-z]{2}) {1,2}(\d{1,2}) (\d{2}:\d{2}:\d{2})(?:\.\d+)? (\d{4})\]`),
		func(m []string) (time.Time, bool) {
			return parseIn("Jan 2 15:04:05 2006", m[1]+" "+m[2]+" "+m[3]+" "+m[4])
		}},
	// Java and log4j: 22 Nov 2026 21:41:31,123 (or with a period).
	{"day-month-year", regexp.MustCompile(`^\[?(\d{1,2}) ([A-Z][a-z]{2}) (\d{4}),? (\d{2}:\d{2}:\d{2})(?:[.,]\d+)?`),
		func(m []string) (time.Time, bool) {
			return parseIn("2 Jan 2006 15:04:05", m[1]+" "+m[2]+" "+m[3]+" "+m[4])
		}},
	// Java's default and Tomcat: Nov 22, 2026 9:41:31 PM.
	{"month-day-year", regexp.MustCompile(`^\[?([A-Z][a-z]{2}) (\d{1,2}), (\d{4}),? (\d{1,2}:\d{2}:\d{2}) ?([AaPp][Mm])`),
		func(m []string) (time.Time, bool) {
			return parseIn("Jan 2 2006 3:04:05 PM", m[1]+" "+m[2]+" "+m[3]+" "+m[4]+" "+strings.ToUpper(m[5]))
		}},
	// Slash dates, month first (US, Windows): 11/22/2026 9:41:31 PM or 21:41:31.
	{"slash-month-first", reSlashDate, func(m []string) (time.Time, bool) { return slashDate(m, false) }},
	// Slash dates, day first: 22/11/2026 21:41:31.
	{"slash-day-first", reSlashDate, func(m []string) (time.Time, bool) { return slashDate(m, true) }},
	// MySQL's older error log: 261122 21:41:31 (year, month, day).
	{"mysql", regexp.MustCompile(`^(\d{2})(\d{2})(\d{2}) {1,2}(\d{1,2}:\d{2}:\d{2})\b`),
		func(m []string) (time.Time, bool) {
			return parseIn("060102 15:04:05", m[1]+m[2]+m[3]+" "+fmt.Sprintf("%08s", m[4]))
		}},
	// Seconds or milliseconds since 1970, opening the line, in a shape that
	// says it is a time and not an id: bracketed [1795390891], with a
	// fraction 1795390891.123, or thirteen digits of milliseconds. A bare ten
	// digit number opens too many lines that are not times.
	{"epoch", regexp.MustCompile(`^(?:\[(\d{10})(?:\.\d{1,9})?\]|(\d{10})\.\d{3,9}\b|(\d{13})\b)`),
		func(m []string) (time.Time, bool) {
			if m[3] != "" {
				ms, err := strconv.ParseInt(m[3], 10, 64)
				return time.UnixMilli(ms), err == nil
			}
			secs, err := strconv.ParseInt(m[1]+m[2], 10, 64)
			return time.Unix(secs, 0), err == nil
		}},
}

// reSlashDate is a slash date opening a line, the order of day and month
// left to the layout reading it.
var reSlashDate = regexp.MustCompile(`^\[?(\d{1,2})/(\d{1,2})/(\d{4})[ ,]+(\d{1,2}):(\d{2}):(\d{2})(?:[.,]\d+)?(?: ?([AaPp][Mm]))?`)

// slashDate reads a slash date day-first or month-first; a value that cannot
// be the month it is read as (13 and over) fails, which is how a file's lines
// settle which one it is.
func slashDate(m []string, dayFirst bool) (time.Time, bool) {
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	month, day := a, b
	if dayFirst {
		month, day = b, a
	}
	hour, _ := strconv.Atoi(m[4])
	min, _ := strconv.Atoi(m[5])
	sec, _ := strconv.Atoi(m[6])
	year, _ := strconv.Atoi(m[3])
	switch strings.ToUpper(m[7]) {
	case "PM":
		if hour < 12 {
			hour += 12
		}
	case "AM":
		if hour == 12 {
			hour = 0
		}
	}
	if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || min > 59 || sec > 59 {
		return time.Time{}, false
	}
	t := time.Date(year, time.Month(month), day, hour, min, sec, 0, time.UTC)
	if t.Day() != day { // 31/11 rolled into December
		return time.Time{}, false
	}
	return t, true
}

// parseIn parses s by layout in UTC (the file header's rule for a time with no
// zone).
func parseIn(layout, s string) (time.Time, bool) {
	t, err := time.ParseInLocation(layout, s, time.UTC)
	return t, err == nil
}

// stampLayoutsOf names every layout that reads the time line opens with.
func stampLayoutsOf(line string) []string {
	var out []string
	for _, l := range stampLayouts {
		if _, ok := l.read(line); ok {
			out = append(out, l.name)
		}
	}
	return out
}

// stampFormats are the stored formats of the table's layouts, in its order.
func stampFormats() []string {
	out := make([]string, len(stampLayouts))
	for i, l := range stampLayouts {
		out[i] = formatStampPrefix + l.name
	}
	return out
}

// reOpeningTime is a clock time near the start of a line: what a line that
// opens with its own time has, whatever the date around it looks like.
var reOpeningTime = regexp.MustCompile(`\b\d{1,2}:\d{2}:\d{2}\b`)

// OpensWithUnreadTime reports a line that opens with a time no layout here
// reads: a clock time near its start that neither the table, ISO, a web
// access stamp nor syslog explains. Such a line is left undated rather than
// dated by a time it quotes further along, and a count over time names it so
// whoever asked knows why its lines are off the axis.
func OpensWithUnreadTime(line string) bool {
	t := strings.TrimSpace(line)
	loc := reOpeningTime.FindStringIndex(t)
	if loc == nil || loc[0] > openingStampSpan {
		return false
	}
	// What comes before the clock is a date (it has a digit) or at most a
	// bracket: "the meeting at 10:00:00" is prose that mentions a time.
	if lead := strings.TrimLeft(t[:loc[0]], "[( "); lead != "" && !strings.ContainsAny(lead, "0123456789") {
		return false
	}
	if len(stampLayoutsOf(t)) > 0 || reSyslogTime.MatchString(t) {
		return false
	}
	if loc := reCLFTime.FindStringIndex(t); loc != nil && loc[0] <= openingStampSpan {
		return false
	}
	if loc := reISOTime.FindStringIndex(t); loc != nil && loc[0] <= openingStampSpan {
		return false
	}
	return true
}

// parseBracketDate reads a line's leading "[22-Nov-2026 21:41:31 UTC]". No
// zone, or UTC/GMT, is UTC; a named zone is read in that zone. A zone this
// machine cannot resolve leaves the line undated rather than placed at a
// wrong hour.
func parseBracketDate(line string) (time.Time, bool) {
	m := reBracketDate.FindStringSubmatch(line)
	if m == nil {
		return time.Time{}, false
	}
	loc := time.UTC
	switch zone := m[2]; zone {
	case "", "UTC", "GMT", "Z":
	default:
		l, err := time.LoadLocation(zone)
		if err != nil {
			return time.Time{}, false
		}
		loc = l
	}
	t, err := time.ParseInLocation("02-Jan-2006 15:04:05", m[1], loc)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// parseISOish parses the ISO-8601 variants reISOTime can match, most specific
// first. A value with no zone is read as UTC (see the file header).
func parseISOish(s string) (time.Time, bool) {
	s = strings.ReplaceAll(strings.Replace(s, " ", "T", 1), "/", "-")
	for _, layout := range []string{
		time.RFC3339Nano, time.RFC3339,
		"2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// LineInWindow reports whether a line's own timestamp falls inside the
// window. A line with no parseable timestamp is KEPT: continuation lines of a
// stack trace carry no time of their own, and dropping them would cut the
// exception off from its message.
func LineInWindow(format string, year int, line string, since, until time.Time) bool {
	ts, ok := ParseTime(format, year, line)
	if !ok {
		return true
	}
	if !since.IsZero() && ts.Before(since) {
		return false
	}
	if !until.IsZero() && ts.After(until) {
		return false
	}
	return true
}

// FileSpan returns the file's parsed first/last timestamps. known is
// false when the format carries no timestamp, which is the signal callers use
// to exclude the file from a timeline rather than mis-order it.
func FileSpan(bf File) (first, last time.Time, known bool) {
	f, err1 := time.Parse(time.RFC3339, bf.First)
	l, err2 := time.Parse(time.RFC3339, bf.Last)
	if err1 != nil || err2 != nil {
		return time.Time{}, time.Time{}, false
	}
	return f, l, true
}

// fileYear supplies the year for a format that omits it. Taken from the
// span recorded at ingest (which took it from the staged file's modification
// time), falling back to the ingest timestamp.
func fileYear(bf File) int {
	if t, err := time.Parse(time.RFC3339, bf.First); err == nil {
		return t.Year()
	}
	if t, err := time.Parse(time.RFC3339, bf.Ingested); err == nil {
		return t.Year()
	}
	return 0
}

// severityOf returns the canonical severity token a line declares, or ""
// for none. Only the FIRST match counts — a line reading "ERROR: failed to
// parse DEBUG flag" is an error, not one of each.
//
// A level field (level=error, "level":"error") is read first: it is the
// line's own declaration, and a JSON line can carry an uppercase word in its
// message that is not its level.
func severityOf(line string) string {
	if m := reLevelField.FindStringSubmatch(line); m != nil {
		return severityCanon[strings.ToUpper(m[1])]
	}
	m := reSeverity.FindStringSubmatch(line)
	if m == nil {
		return ""
	}
	return severityCanon[m[1]]
}

// severityRank orders the canonical severities, worst first.
var severityRank = map[string]int{
	"EMERG": 1, "ALERT": 2, "CRIT": 3, "FATAL": 3, "ERROR": 4,
	"WARN": 5, "NOTICE": 6, "INFO": 7, "DEBUG": 8, "TRACE": 9,
}

// ParseLevel reads a severity a search should keep, at it or worse, as the
// threshold Filter.Level takes: zero for none.
func ParseLevel(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	if r, ok := severityRank[severityCanon[strings.ToUpper(s)]]; ok {
		return r, nil
	}
	return 0, fmt.Errorf("level %q is not a severity: use fatal, error, warn, notice, info or debug", s)
}

// hostOf extracts the emitting host, for the one format that names it.
func hostOf(format, line string) string {
	if format != FormatSyslog {
		return ""
	}
	if m := reSyslogHost.FindStringSubmatch(line); m != nil {
		return m[1]
	}
	return ""
}

// FormatSpan renders a file's time span for display, carrying the
// year-inferred caveat with it. The caveat travels with the value rather than
// being mentioned once elsewhere: a span that is silently a year off is worse
// than no span at all.
func FormatSpan(bf File) string {
	if bf.First == "" || bf.Last == "" {
		return "no timestamps"
	}
	span := bf.First + " → " + bf.Last
	if bf.YearInferred {
		span += " (year inferred from file mtime: the log itself carries none)"
	}
	return span
}
