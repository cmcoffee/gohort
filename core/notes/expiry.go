package notes

// When something an agent keeps stops counting: a pinned note it remembered,
// an entry in its ledger. Both take the same words, so "until 2027-01-05"
// ends at the same moment wherever it is said. They once had a reader each,
// and a date ended a day apart in the two (the end of that day in the
// person's zone for a note, its start in the server's for a ledger entry).

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ExpiryLayout is how an expiry is shown to a reader, and read again when
// they save it unchanged.
const ExpiryLayout = "2006-01-02 15:04"

// ExpiryHelp says what an expiry may be, for a tool's description.
const ExpiryHelp = "a date (2027-01-05, it ends with that day; or 2027-01-05 18:00) or a span from now (90m, 6h, 3d, 2w)"

var (
	// ErrExpiryPast is a moment that has already gone by.
	ErrExpiryPast = errors.New("already past")
	// ErrExpiryUnread is words that are not a date or a span.
	ErrExpiryUnread = errors.New("not a date or a span")
)

var expirySpan = regexp.MustCompile(`^(\d+)\s*(m|h|d|w)$`)

// Expiry reads when something given raw stops counting, from now, with dates
// read in loc (the person's zone; nil is the server's). A date ends with that
// day; a date with a time ends then; a span (90m, 6h, 3d, 2w) is from now.
// "" and "never" are no end, the zero time. A moment already past is
// ErrExpiryPast, anything else unread ErrExpiryUnread; callers say each in
// their own words.
func Expiry(raw string, loc *time.Location, now time.Time) (time.Time, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" || v == "never" {
		return time.Time{}, nil
	}
	if loc == nil {
		loc = time.Local
	}
	var at time.Time
	if m := expirySpan.FindStringSubmatch(v); m != nil {
		n, _ := strconv.Atoi(m[1])
		if n <= 0 {
			return time.Time{}, ErrExpiryUnread
		}
		unit := map[string]time.Duration{"m": time.Minute, "h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour}[m[2]]
		at = now.Add(time.Duration(n) * unit)
	} else if d, err := time.ParseInLocation("2006-01-02", v, loc); err == nil {
		at = d.AddDate(0, 0, 1)
	} else if t, err := time.ParseInLocation(ExpiryLayout, v, loc); err == nil {
		at = t
	} else if t, err := time.Parse(time.RFC3339, strings.TrimSpace(raw)); err == nil {
		at = t
	} else {
		return time.Time{}, ErrExpiryUnread
	}
	if !at.After(now) {
		return time.Time{}, ErrExpiryPast
	}
	return at, nil
}
