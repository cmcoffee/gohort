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
