package textutil

import (
	"testing"
	"time"
)

// Under a minute says so, then whole minutes, rounded, then hours.
func TestAgoRoundsToTheMinute(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want string
	}{
		{0, "less than a minute ago"},
		{59 * time.Second, "less than a minute ago"},
		{60 * time.Second, "1 minute ago"},
		{89 * time.Second, "1 minute ago"},
		{90 * time.Second, "2 minutes ago"},
		{12*time.Minute + 10*time.Second, "12 minutes ago"},
		{59*time.Minute + 40*time.Second, "1h 00m ago"},
		{2*time.Hour + 5*time.Minute, "2h 05m ago"},
	} {
		if got := Ago(c.d); got != c.want {
			t.Errorf("Ago(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

// One way to write a duration: seconds, then minutes and seconds, then hours
// and minutes, each tail two digits. The browser's uiFmtElapsed is held to
// this function over a range of values (core/ui), so the two cannot drift.
func TestElapsedIsOneFormat(t *testing.T) {
	for _, c := range []struct {
		secs int
		want string
	}{
		{0, "0s"}, {41, "41s"}, {59, "59s"}, {60, "1m00s"}, {65, "1m05s"},
		{190, "3m10s"}, {3599, "59m59s"}, {3600, "1h00m"}, {3840, "1h04m"},
		{26*3600 + 7*60, "26h07m"},
	} {
		if got := Elapsed(time.Duration(c.secs) * time.Second); got != c.want {
			t.Errorf("Elapsed(%ds) = %q, want %q", c.secs, got, c.want)
		}
	}
	if got := Elapsed(-5 * time.Second); got != "0s" {
		t.Errorf("a negative duration (a clock stepping back) reads %q, want 0s", got)
	}
	if got := Elapsed(41*time.Second + 900*time.Millisecond); got != "41s" {
		t.Errorf("Elapsed counts whole seconds: got %q, want 41s", got)
	}
}
