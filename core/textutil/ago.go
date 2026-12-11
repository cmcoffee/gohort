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
