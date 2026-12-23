package silent

import (
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// stay_silent marks the turn silenced with its reason, and marks it the last
// word of a goodbye only when the call says so.
func TestStaySilentMarksTheLastWordOnlyWhenAsked(t *testing.T) {
	sess := &ToolSession{}
	if _, err := new(StaySilentTool).RunWithSession(map[string]any{"reason": " they returned the wish ", "last_word": true}, sess); err != nil {
		t.Fatal(err)
	}
	if !sess.Silenced || sess.SilencedReason != "they returned the wish" || !sess.SilencedLastWord {
		t.Errorf("silenced=%v reason=%q last word=%v", sess.Silenced, sess.SilencedReason, sess.SilencedLastWord)
	}
	plain := &ToolSession{}
	new(StaySilentTool).RunWithSession(map[string]any{"reason": "the picture is the reply"}, plain)
	if !plain.Silenced || plain.SilencedLastWord {
		t.Errorf("a plain silence: silenced=%v last word=%v", plain.Silenced, plain.SilencedLastWord)
	}
}
