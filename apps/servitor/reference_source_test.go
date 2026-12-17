package servitor

import (
	"strings"
	"testing"
)

// A live system's investigate tool does not call itself read-only. An agent
// read "run read-only SSH commands" as the whole of what it may do and told
// the person it had read-only access before trying anything; what happens to
// a command that changes something is the safety note's to say.
func TestALiveSystemIsNotDescribedAsReadOnly(t *testing.T) {
	for _, a := range []Appliance{{Type: "ssh"}, {Type: ""}, {Type: "command"}} {
		_, live := refTargetWords(a)
		if strings.Contains(strings.ToLower(live.dispatchPhrase), "read-only") {
			t.Errorf("a %q system's dispatch phrase says read-only: %q", a.Type, live.dispatchPhrase)
		}
		if !strings.Contains(live.safetyNote, "asked of them on a card") || !strings.Contains(live.safetyNote, "declined") {
			t.Errorf("a %q system's safety note no longer says what happens to a command that needs approval: %q", a.Type, live.safetyNote)
		}
	}
}
