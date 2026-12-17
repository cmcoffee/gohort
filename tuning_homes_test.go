package main

import (
	"testing"

	"github.com/cmcoffee/gohort/apps/admin"
	. "github.com/cmcoffee/gohort/core"
)

// Every knob the admin page gives a home beside what it tunes is a registered
// knob. Checked here, where every app is loaded: one that is not (renamed,
// removed) would be taken off the Tuning tab and shown nowhere.
func TestEveryHomedKnobIsRegistered(t *testing.T) {
	for _, k := range admin.TuningHomeKeys() {
		if _, ok := LookupTunable(k); !ok {
			t.Errorf("the admin page homes %s, which is not a registered knob", k)
		}
	}
}
