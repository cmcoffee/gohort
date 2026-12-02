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
	for _, f := range []string{FormatCLF, FormatSyslog, FormatJSONL, FormatISO} {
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
