// Tracked: the track tool, exact entries an agent keeps for itself.
//
// Notes are read whole on every run and capped small, so a list of handled
// items outgrows them: a scheduled agent kept the posts it had answered in its
// notes, the list passed the cap, and 13 of 20 runs had the notes write
// refused. Tracked entries are looked up by key and never ride the prompt, so
// the notes keep the playbook (what a key means, when to check) and the ledger
// lives here. The store is core/notes/tracked.go.
//
// Scoped as notes are, and picked for the agent so it never chooses:
//   - a scheduled run that carries its task's notes gets the TASK's entries,
//     at the notes' own namespace, mounted beside its update_notes
//     (taskNotes.tool). Deleted with the task, kept when it parks, shared by a
//     link group, as the notes are.
//   - any other run gets the AGENT's own, "agent:<id>" in its memory store
//     (frameworkConversationalTools), behind load_tool on the web turn.
//   - a sub-agent called during a fire gets neither, as it gets neither set of
//     notes: one agent's errand never writes another's ledger.
//
// See docs/design/tracked.md.

package orchestrate

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notes"
)

// trackedScope is one scope's entries: the store and namespace they live at.
type trackedScope struct {
	db   Database
	ns   string
	task bool
}

func (s trackedScope) live() bool { return s.db != nil && strings.TrimSpace(s.ns) != "" }

// tracked is a task's entries, at its notes' namespace beside its records.
func (t taskNotes) tracked() trackedScope { return trackedScope{db: RootDB, ns: t.ns, task: true} }

// agentTracked is the agent's own entries, in its memory store (the person's
// copy for an app run on someone else's behalf, as its memory is).
func (t *chatTurn) agentTracked() trackedScope {
	return trackedScope{db: t.memStore(), ns: factsNamespace(t.agent.ID)}
}

// trackListPage is how many entries a list returns at a time.
const trackListPage = 50

// trackToolDef is the track tool bound to scope.
func trackToolDef(scope trackedScope) AgentToolDef {
	whose := "your own, kept until you or the owner remove them"
	if scope.task {
		whose = "THIS SCHEDULED TASK's, read by every run of it and deleted with the task"
	}
	return AgentToolDef{
		Tool: Tool{
			Name:        "track",
			Description: fmt.Sprintf("Your ledger: exact entries by key, such as items handled or ids to skip. These are %s. For a list that outgrows notes: each item handled (a post replied to, a message answered), each to skip (an id that failed three times). Entries never appear in your prompt, so check before acting on an item you may have handled. A key is an id (\"post:490a7b72\"), a value a few words (\"replied 12-28\"). Notes say what keys mean; facts about the user go to remember.\n\nactions: check (keys), set (entries, or key + value), remove (keys), list (newest first, optional prefix, offset). Holds %d; when full the oldest set are dropped and the set says how many.", whose, notes.TrackedCap),
			Parameters: map[string]ToolParam{
				"action":  {Type: "string", Enum: []string{"check", "set", "remove", "list"}, Description: "What to do."},
				"keys":    {Type: "array", Items: &ToolParam{Type: "string"}, Description: "check / remove: the keys, as many as you need at once."},
				"entries": {Type: "array", Items: &ToolParam{Type: "object", Properties: map[string]ToolParam{"key": {Type: "string", Description: "The id."}, "value": {Type: "string", Description: "A few words about it."}}, Required: []string{"key"}}, Description: "set: the entries to write. Setting a key again replaces its value."},
				"key":     {Type: "string", Description: "set: one key, instead of entries."},
				"value":   {Type: "string", Description: fmt.Sprintf("set: its value, up to %d characters.", notes.TrackedValueCap)},
				"prefix":  {Type: "string", Description: "list: only keys that start with this (\"post:\")."},
				"offset":  {Type: "integer", Description: fmt.Sprintf("list: skip this many, for the next %d.", trackListPage)},
			},
			Required: []string{"action"},
			Caps:     []Capability{CapWrite},
		},
		Handler: scope.handle,
	}
}

// handle runs one track call.
func (s trackedScope) handle(ctx context.Context, args map[string]any) (string, error) {
	if !s.live() {
		return "", fmt.Errorf("track has nowhere to keep entries on this run")
	}
	switch action := strings.ToLower(strings.TrimSpace(StringArg(args, "action"))); action {
	case "check":
		return s.check(stringSliceFromArgs(args, "keys"))
	case "set":
		return s.set(ctx, trackEntriesArg(args))
	case "remove":
		keys := stringSliceFromArgs(args, "keys")
		if len(keys) == 0 {
			return "", fmt.Errorf("remove needs keys")
		}
		n := notes.RemoveTracked(s.db, s.ns, keys)
		return fmt.Sprintf("Removed %d of %d (the rest were not tracked). %s", n, len(keys), s.held()), nil
	case "list":
		return s.list(StringArg(args, "prefix"), IntArg(args, "offset")), nil
	default:
		return "", fmt.Errorf("action %q is not one of check, set, remove, list", action)
	}
}

func (s trackedScope) check(keys []string) (string, error) {
	if len(keys) == 0 {
		return "", fmt.Errorf("check needs keys")
	}
	got := notes.CheckTracked(s.db, s.ns, keys)
	var b strings.Builder
	fmt.Fprintf(&b, "%d of %d tracked:\n", len(got), len(keys))
	for _, k := range keys {
		key := strings.TrimSpace(k)
		if e, ok := got[key]; ok {
			fmt.Fprintf(&b, "%s = %s\n", key, trackedValueLine(e))
		} else {
			fmt.Fprintf(&b, "%s: not tracked\n", key)
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func (s trackedScope) set(ctx context.Context, entries []notes.TrackedEntry) (string, error) {
	if len(entries) == 0 {
		return "", fmt.Errorf("set needs entries, or key and value")
	}
	keys := make([]string, len(entries))
	for i, e := range entries {
		keys[i] = e.Key
	}
	had := len(notes.CheckTracked(s.db, s.ns, keys))
	by, session := "", ""
	if trackedByPerson(ctx) {
		by = notes.TrackedByPerson
	} else if sess := ToolSessionFromContext(ctx); sess != nil {
		session = sess.ChatSessionID
	}
	for i := range entries {
		entries[i].By, entries[i].Session = by, session
	}
	dropped, err := notes.SetTracked(s.db, s.ns, entries, time.Now())
	if err != nil {
		return "", fmt.Errorf("not saved: %v", err)
	}
	msg := fmt.Sprintf("Tracked %d (%d new). %s", len(entries), len(entries)-had, s.held())
	if dropped > 0 {
		msg += fmt.Sprintf(" It was full, so the %d oldest were dropped.", dropped)
	}
	return msg, nil
}

func (s trackedScope) list(prefix string, offset int) string {
	page, total := notes.ListTracked(s.db, s.ns, prefix, "", offset, trackListPage)
	if total == 0 {
		if prefix != "" {
			return fmt.Sprintf("No keys start with %q. %s", prefix, s.held())
		}
		return "Nothing tracked yet."
	}
	if len(page) == 0 {
		return fmt.Sprintf("Nothing past %d: %d match.", offset, total)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d to %d of %d, newest first:\n", offset+1, offset+len(page), total)
	for _, e := range page {
		fmt.Fprintf(&b, "%s = %s\n", e.Key, trackedValueLine(e))
	}
	if next := offset + len(page); next < total {
		fmt.Fprintf(&b, "More: list with offset %d.", next)
	}
	return strings.TrimRight(b.String(), "\n")
}

// held is how full the scope is, for the end of a write.
func (s trackedScope) held() string {
	return fmt.Sprintf("%d of %d held.", notes.CountTracked(s.db, s.ns), notes.TrackedCap)
}

// trackedValueLine is an entry's value and when it was set, and by the owner
// when it was.
func trackedValueLine(e notes.TrackedEntry) string {
	v := e.Value
	if v == "" {
		v = "(no value)"
	}
	when := e.Set.Local().Format("2006-01-02 15:04")
	if e.By == notes.TrackedByPerson {
		return fmt.Sprintf("%s (set by the owner %s)", v, when)
	}
	return fmt.Sprintf("%s (set %s)", v, when)
}

// trackEntriesArg reads set's entries: the entries array, and a lone key and
// value beside it.
func trackEntriesArg(args map[string]any) []notes.TrackedEntry {
	var out []notes.TrackedEntry
	if list, ok := args["entries"].([]any); ok {
		for _, item := range list {
			switch v := item.(type) {
			case map[string]any:
				out = append(out, notes.TrackedEntry{Key: fmt.Sprint(orEmpty(v["key"])), Value: fmt.Sprint(orEmpty(v["value"]))})
			case string:
				out = append(out, notes.TrackedEntry{Key: v})
			}
		}
	}
	if k := StringArg(args, "key"); strings.TrimSpace(k) != "" {
		out = append(out, notes.TrackedEntry{Key: k, Value: StringArg(args, "value")})
	}
	return out
}

func orEmpty(v any) any {
	if v == nil {
		return ""
	}
	return v
}

// trackedByPersonKey marks a write the owner made by hand.
type trackedByPersonKey struct{}

func trackedByPerson(ctx context.Context) bool {
	by, _ := ctx.Value(trackedByPersonKey{}).(bool)
	return by
}

// trackToolForTurn is the agent's own track for a run that is not a fire,
// refused in a clean room as every carry-over is. A fire's comes with its
// task's notes instead, and a sub-agent inside one gets none.
func (t *chatTurn) trackToolForTurn() []AgentToolDef {
	if agentNotesSuppressed(t.ctx) {
		return nil
	}
	td := trackToolDef(t.agentTracked())
	td.Handler = t.cleanRoomRefuses("not saved", "tracked entries carry over to later conversations", td.Handler)
	return []AgentToolDef{td}
}
