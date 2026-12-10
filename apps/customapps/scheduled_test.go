package customapps

import (
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// An app may poll as often as every 30 seconds, so a tracker of an outside
// system's issues can look live; faster than that is held to 30, and 45 stays
// 45. It was five minutes.
func TestAnAppMayPollEveryThirtySeconds(t *testing.T) {
	T := sharingTestApp(t)
	spec := AppSpec{Slug: "tracker", Name: "Tracker", Owner: "alice", Actions: []AppAction{
		{Name: "fast", Script: "print('{}')", Schedule: &AppSchedule{IntervalSeconds: 10}},
		{Name: "brisk", Script: "print('{}')", Schedule: &AppSchedule{IntervalSeconds: 45}},
	}}
	T.reconcileAppSchedules(spec)
	t.Cleanup(func() { removeAppTriggers("alice", "tracker") })
	for action, want := range map[string]int{"fast": 30, "brisk": 45} {
		tr, ok := GetScheduledTrigger(RootDB, "alice", schedTriggerName("tracker", action))
		if !ok || tr.IntervalSeconds != want {
			t.Errorf("%s: every %d seconds (found %v), want %d", action, tr.IntervalSeconds, ok, want)
		}
	}
	if MinAppScheduleSeconds != 30 {
		t.Errorf("the floor is %d seconds, want 30", MinAppScheduleSeconds)
	}
}
