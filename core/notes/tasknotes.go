// Notes that belong to a TASK rather than to an agent.
//
// Same store, same cap, same section splice: what differs is the namespace and
// the lifetime. An agent's notes are permanent and live at "agent:<id>"; a
// task's are deleted when the task is, and live at "task:<surface>:<owner>:<id>".
//
// The lifetime IS the distinction. A working-notes block scoped to an agent
// outlives the work it describes, which is where every defect of that layer
// came from: a stale note steering every turn, a parked call outliving the tool
// it names, an audit rule to find both. A task's notes end with the task, so
// none of those can happen, and the model needs no rule for telling the two
// apart because it is never offered both at once.
//
// See docs/design/task-notes.md.

package notes

import (
	"fmt"
	"strings"
)

// The scheduling surfaces that carry notes. They are part of the key because
// ids are only unique WITHIN a surface: a standing agent and a monitor may both
// be called "nightly", and handing one the other's running state would be a
// silent cross-task leak rather than a visible error.
const (
	TaskSurfaceRecurring = "recurring"
	TaskSurfaceStanding  = "standing"
	TaskSurfaceMonitor   = "monitor"
)

// TaskNamespace is the notes row for one task. Owner is in the key because two
// people's schedules can share a name, and because the row lives in a store
// shared across the deployment, beside the task records themselves.
//
// Empty when anything it needs is missing, and every caller treats an empty
// namespace as "this task has no notes": a row keyed on a blank id would be one
// bucket that every unidentifiable task wrote into.
func TaskNamespace(surface, owner, id string) string {
	surface, owner, id = strings.TrimSpace(surface), strings.TrimSpace(owner), strings.TrimSpace(id)
	if surface == "" || owner == "" || id == "" {
		return ""
	}
	return "task:" + surface + ":" + owner + ":" + id
}

// LinkNotesMaxShares is how many members' worth a link group's shared note
// holds at most. Every member's every run carries the whole note, in the part
// of the prompt that is never cached, so past this the members share.
const LinkNotesMaxShares = 4

// LinkNotesCap is the cap of a link group's shared note: a task's cap per
// member, up to LinkNotesMaxShares of them. Linking replaces each member's own
// notes with the shared one, so a group holding less than its members held
// alone would leave every step less room for being linked.
func LinkNotesCap(members int) int {
	if members < 1 {
		members = 1
	}
	if members > LinkNotesMaxShares {
		members = LinkNotesMaxShares
	}
	return members * OperatingNotesCap
}

// NotesFrame is what a task's or a link group's notes block says around the
// notes: how full they are, and where what does not belong in them goes.
//
// Said before the run writes, every run. The block once told a run its notes
// were "the only thing that survives between runs", which was never true of
// pinned memory and stopped being true of a key-value store; told that, a run kept
// lessons, rules, id lists and a log of itself in 1,500 characters, and had
// most writes refused for length.
type NotesFrame struct {
	Limit    int  // the block's limit in characters
	KVStore  bool // the run has the agent's key-value store
	Remember bool // the run has pinned memory (remember)
}

// purpose is what notes are for and what they are not, in the frame's terms.
func (f NotesFrame) purpose() string {
	s := " They hand the next run what is still open and what to do next, under section names that say what it does with them. They are not a log of this run: its results are kept apart."
	switch {
	case f.Remember && f.KVStore:
		s += " A lesson every run should know goes to pinned memory with remember, and items handled or to skip, by id, go in the key-value store (kv_store)."
	case f.Remember:
		s += " A lesson every run should know goes to pinned memory with remember."
	case f.KVStore:
		s += " Items handled or to skip, by id, go in the key-value store (kv_store)."
	}
	return s
}

// fill is how full a block of text is against the frame's limit.
func (f NotesFrame) fill(text string) string {
	if f.Limit <= 0 {
		return ""
	}
	return fmt.Sprintf(" (%s of %s characters)", Thousands(len([]rune(text))), Thousands(f.Limit))
}

// RenderLinkNotesBlock is RenderTaskNotesBlock for a task in a link group: the
// group's one shared note, which every schedule in the group reads and writes,
// in run order, so a step can leave something for the step after it.
func RenderLinkNotesBlock(n OperatingNotes, f NotesFrame) string {
	text := strings.TrimSpace(n.Text)
	if text == "" {
		return "[Notes shared by this link group: nothing recorded yet" + f.fill(text) + ". The schedules in this group run one after another and share this note; write in it with update_notes what the next step, or the next round, should have." + f.purpose() + "]"
	}
	var b strings.Builder
	b.WriteString("[Notes shared by this link group, left by the schedules in it" + f.fill(text) + ": they run one after another and read and write this one note. Keep it current by rewriting rather than appending: update_notes replaces the whole block, or one section of it (a section per step keeps steps from overwriting each other)." + f.purpose() + "\n\n")
	b.WriteString(text)
	b.WriteString("]")
	return b.String()
}

// RenderTaskNotesBlock is what a fire carries: the task's notes, or, when
// nothing has been written yet, one line saying the register exists.
//
// The empty state is the whole reason this is not RenderOperatingNotesBlock,
// which renders "" when there is nothing stored. That is what kept the
// agent-wide layer from ever starting: the framing that teaches it lives INSIDE
// the block, so an agent with notes enabled and nothing written was never told
// it had them, and the only way to bootstrap was a seed somebody wrote by hand.
// A task cannot be configured with a seed by anyone, so the empty line is the
// seed.
//
// Bracketed and one paragraph because this rides the VOLATILE TAIL beside the
// objective block, not the cached prefix: it changes every fire by definition,
// and the tail is the part of the prompt that never caches anyway, so the fill
// it reports costs nothing in cache.
func RenderTaskNotesBlock(n OperatingNotes, f NotesFrame) string {
	text := strings.TrimSpace(n.Text)
	if text == "" {
		return "[Notes for this task: nothing recorded yet" + f.fill(text) + ". If this run leaves something open, write it down with update_notes before it ends." + f.purpose() + "]"
	}
	var b strings.Builder
	b.WriteString("[Notes for this task, left by earlier runs" + f.fill(text) + ". Keep them current by rewriting rather than appending: update_notes replaces the whole block, or one section of it." + f.purpose() + "\n\n")
	b.WriteString(text)
	b.WriteString("]")
	return b.String()
}
