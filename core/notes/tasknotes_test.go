package notes

import (
	"strings"
	"testing"
)

// A task's notes block says, before the run writes, how full it is and what
// it is for, and sends what does not belong to the places the run has: a
// lesson to remember, items by id to the key-value store. It no longer says notes are
// the only thing that survives between runs, which a run took as a reason to
// keep everything in them.
func TestANotesBlockSaysWhatItIsForAndHowFull(t *testing.T) {
	both := NotesFrame{Limit: 1500, KVStore: true, Remember: true}
	for _, c := range []struct {
		why, got string
	}{
		{"empty", RenderTaskNotesBlock(OperatingNotes{}, both)},
		{"written", RenderTaskNotesBlock(OperatingNotes{Text: "## OPEN\npost 12 awaits a reply"}, both)},
		{"a link group's", RenderLinkNotesBlock(OperatingNotes{Text: "## OPEN\nx"}, both)},
	} {
		if strings.Contains(c.got, "only thing that") || strings.Contains(c.got, "survives") {
			t.Errorf("%s: still says notes are all that lasts: %q", c.why, c.got)
		}
		for _, want := range []string{"of 1,500 characters)", "what is still open and what to do next", "not a log of this run", "with remember", "go in the key-value store"} {
			if !strings.Contains(c.got, want) {
				t.Errorf("%s: no %q in %q", c.why, want, c.got)
			}
		}
	}
	if got := RenderTaskNotesBlock(OperatingNotes{Text: "## OPEN\npost 12 awaits a reply"}, both); !strings.Contains(got, "(30 of 1,500 characters)") {
		t.Errorf("the fill is not the notes' own length: %q", got)
	}
	if got := RenderTaskNotesBlock(OperatingNotes{Text: "x"}, NotesFrame{}); strings.Contains(got, "characters") {
		t.Errorf("a frame with no limit gives a fill: %q", got)
	}
	none := RenderTaskNotesBlock(OperatingNotes{Text: "x"}, NotesFrame{Limit: 1500})
	if strings.Contains(none, "remember") || strings.Contains(none, "kv_store") {
		t.Errorf("a run with neither is sent to them: %q", none)
	}
	if got := RenderTaskNotesBlock(OperatingNotes{Text: "x"}, NotesFrame{Limit: 1500, Remember: true}); !strings.Contains(got, "with remember") || strings.Contains(got, "kv_store") {
		t.Errorf("remember only: %q", got)
	}
	if got := RenderTaskNotesBlock(OperatingNotes{Text: "x"}, NotesFrame{Limit: 1500, KVStore: true}); strings.Contains(got, "remember") || !strings.Contains(got, "kv_store") {
		t.Errorf("key-value store only: %q", got)
	}
}
