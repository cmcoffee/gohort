package orchestrate

// A monitor set to check at times of day leaves its interval at zero. Its
// listing line printed the interval, so a watch that looks every morning at
// 09:00 read as "every 0s" to the agent reading the list.

import (
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

func TestADailyMonitorListsItsTimesNotItsInterval(t *testing.T) {
	daily := EventMonitor{Name: "price-watch", Kind: EventKindPoll, CheckAgent: "checker", DailyAt: []int{9 * 60}}
	line := monitorStatusLine(daily, "alice")
	if !strings.Contains(line, "daily at 09:00 via") || strings.Contains(line, "every 0s") {
		t.Errorf("a daily monitor lists as %q, want its time of day", line)
	}
	every := EventMonitor{Name: "release-watch", Kind: EventKindWatch, ToolName: "fetch_url", IntervalSeconds: 3600}
	if line := monitorStatusLine(every, "alice"); !strings.Contains(line, "every 3600s run fetch_url") {
		t.Errorf("an interval monitor lists as %q, want its interval", line)
	}
}
