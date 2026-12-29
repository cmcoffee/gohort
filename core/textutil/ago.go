package textutil

import (
	"fmt"
	"time"
)

// Ago is how long ago something finished, as a person reads it: "less than a
// minute ago", then to the nearest minute ("1 minute ago", "12 minutes ago"),
// then hours and minutes ("2h 05m ago"). No seconds: a count that ticks every
// second on finished work reads as something still running.
func Ago(d time.Duration) string {
	if d < time.Minute {
		return "less than a minute ago"
	}
	m := int((d + 30*time.Second) / time.Minute)
	switch {
	case m == 1:
		return "1 minute ago"
	case m < 60:
		return fmt.Sprintf("%d minutes ago", m)
	default:
		return fmt.Sprintf("%dh %02dm ago", m/60, m%60)
	}
}

// Elapsed is how long work ran or has been running, the one way gohort writes
// it wherever it is shown: "41s", "3m10s", "1h04m". The browser's
// uiFmtElapsed (core/ui) writes the same, so a time a page ticks and a time
// the server sent never read differently side by side.
func Elapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	s := int(d / time.Second)
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm%02ds", s/60, s%60)
	default:
		return fmt.Sprintf("%dh%02dm", s/3600, s%3600/60)
	}
}
