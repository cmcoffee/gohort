package core

import (
	"testing"
	"time"
)

// A session is running from its registration until its last event marks it
// done: what a page opening it reads to join it rather than show it ended.
func TestALiveSessionIsRunningUntilItsLastEvent(t *testing.T) {
	m := NewLiveSessionMap[string](4)
	if m.Running("s1") {
		t.Fatal("a session never registered is running")
	}
	m.Register("s1", "probe", nil)
	if !m.Running("s1") {
		t.Fatal("a registered session is not running")
	}
	m.AppendEvent("s1", "the end", true)
	if m.Running("s1") {
		t.Error("a session whose last event came is still running")
	}
}

// A live session says when it started, for the live feed: how long it has
// run is shown from that, ticking in the page, rather than written into its
// status where it went stale and was faded off the end.
func TestALiveSessionSaysWhenItStarted(t *testing.T) {
	m := NewLiveSessionMap[string](4)
	before := time.Now()
	m.Register("s-started", "probe", nil)
	var got LiveEntry
	for _, e := range m.ActiveSessions() {
		if e.ID == "s-started" {
			got = e
		}
	}
	if got.ID == "" {
		t.Fatal("the session is not in the live feed")
	}
	if got.Started.Before(before) || got.Started.After(time.Now()) {
		t.Errorf("the entry says when the session started: %v", got.Started)
	}
}
