package orchestrate

import (
	"strings"
	"testing"
)

// The list's subtitle names the CURRENT policy, and says plainly when the list
// does nothing. The policy select sits right above it in the same section,
// so it needs no pointer to it.
func TestDispatchTargetSubtitle(t *testing.T) {
	for _, mode := range []string{dispatchAll, dispatchOnly, dispatchExcept, dispatchNone} {
		got := dispatchTargetSubtitle(mode)
		if !strings.Contains(got, "Currently") {
			t.Errorf("%s: subtitle must state the current policy: %s", mode, got)
		}
	}
	// The two modes that ignore the list must say so plainly.
	for _, mode := range []string{dispatchAll, dispatchNone} {
		if !strings.Contains(dispatchTargetSubtitle(mode), "no effect") {
			t.Errorf("%s: should tell the reader the list is inert", mode)
		}
	}
}
