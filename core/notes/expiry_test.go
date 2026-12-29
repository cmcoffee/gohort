package notes

import (
	"errors"
	"testing"
	"time"
)

// One reader for every expiry: a date ends with that day in the person's
// zone, a date with a time ends then, a span runs from now. A date said to a
// note and to a ledger entry ends at the same moment; they once ended a day
// apart, read at the start of the day in the server's zone for one of them.
func TestAnExpiryReadsTheSameEverywhere(t *testing.T) {
	zone := time.FixedZone("UTC-8", -8*3600)
	now := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Time{
		"90m":                  now.Add(90 * time.Minute),
		"6h":                   now.Add(6 * time.Hour),
		"7d":                   now.Add(7 * 24 * time.Hour),
		"2w":                   now.Add(14 * 24 * time.Hour),
		"2027-01-05":           time.Date(2027, 1, 6, 0, 0, 0, 0, zone),
		"2027-01-05 10:30":     time.Date(2027, 1, 5, 10, 30, 0, 0, zone),
		"2027-01-05T10:00:00Z": time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC),
		" 3D ":                 now.Add(3 * 24 * time.Hour),
		"":                     {},
		"never":                {},
	} {
		got, err := Expiry(in, zone, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("%q: got %v (%v), want %v", in, got, err, want)
		}
	}
	// Today, written as a date, still holds until the day ends.
	if got, err := Expiry("2026-12-28", zone, now); err != nil || !got.Equal(time.Date(2026, 12, 29, 0, 0, 0, 0, zone)) {
		t.Errorf("today should hold until its end in the person's zone: %v %v", got, err)
	}
	for in, want := range map[string]error{
		"soon": ErrExpiryUnread, "0d": ErrExpiryUnread, "-1h": ErrExpiryUnread, "1h30m": ErrExpiryUnread,
		"2026-12-01": ErrExpiryPast, "2026-12-28 07:00": ErrExpiryPast,
	} {
		if _, err := Expiry(in, zone, now); !errors.Is(err, want) {
			t.Errorf("%q: want %v, got %v", in, want, err)
		}
	}
}
