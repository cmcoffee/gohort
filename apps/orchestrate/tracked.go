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
	"net/url"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/notes"
	"github.com/cmcoffee/gohort/core/textutil"
	"github.com/cmcoffee/gohort/core/ui"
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

// --- the owner's side ---------------------------------------------------------
//
// What an agent or a scheduled task has kept, to read, correct, add to and
// clear. One editor for both scopes: a task's opens from its View on the
// Scheduler, beside its notes; an agent's from its Memory pane. Each is a table
// of the entries with Edit and Delete on every row, an Add form above it and
// Clear all below, declared here and opened in the shared component dialog, so
// neither page draws any of it by hand. Writes go through the same store calls
// the tool makes, marked as the owner's.

// trackedAt is one request's scope, what to call it, and the base URL of its
// routes, with any query it needs (a task's kind and id).
type trackedAt struct {
	scope trackedScope
	title string
	base  string
}

// trackedResolver resolves a request to the scope it names, or an error (a
// 404 for a scope that is not the caller's).
type trackedResolver func(c *jsonapi.Call) (trackedAt, error)

// taskTrackedAt is the caller's task's entries, by ?kind= and ?id=.
func taskTrackedAt(c *jsonapi.Call) (trackedAt, error) {
	q := c.R.URL.Query()
	tn, found := taskNotesFor(c.User, q.Get("kind"), q.Get("id"))
	if !found {
		return trackedAt{}, errNotFound
	}
	v := url.Values{"kind": {q.Get("kind")}, "id": {q.Get("id")}}
	return trackedAt{scope: tn.tracked(), title: "this task", base: "api/console/tracked?" + v.Encode()}, nil
}

// agentTrackedAt is the caller's own entries of the agent the path names,
// resolved and authorized as its memory is (memoryOf).
func (T *OrchestrateApp) agentTrackedAt(c *jsonapi.Call) (trackedAt, error) {
	m, err := T.memoryOf(c, ownAgent)
	if err != nil {
		return trackedAt{}, err
	}
	return trackedAt{
		scope: trackedScope{db: m.udb, ns: factsNamespace(m.agentID)},
		title: m.agent.Name,
		base:  "api/agents/" + url.PathEscape(m.agentID) + "/tracked",
	}, nil
}

// trackedPath is base with a sub-path and a query added: base may carry a
// query already.
func trackedPath(base, sub, query string) string {
	path, q, _ := strings.Cut(base, "?")
	out := path + sub
	switch {
	case q != "" && query != "":
		return out + "?" + q + "&" + query
	case q != "":
		return out + "?" + q
	case query != "":
		return out + "?" + query
	}
	return out
}

// trackedRow is one entry as the table shows it.
type trackedRow struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	When  string `json:"when"`
	By    string `json:"by"`
}

// registerTrackedRoutes mounts the editor's routes for both scopes.
func (T *OrchestrateApp) registerTrackedRoutes() {
	T.trackedRoutes("/api/console/tracked", taskTrackedAt)
	T.trackedRoutes("/api/agents/{id}/tracked", T.agentTrackedAt)
}

// trackedRoutes serves one scope's editor at prefix: the list, one entry
// (read, write, delete), clear, and the panel that holds them.
func (T *OrchestrateApp) trackedRoutes(prefix string, at trackedResolver) {
	T.HandleFunc(prefix, jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
		a, err := at(c)
		if err != nil {
			return nil, err
		}
		page, _ := notes.ListTracked(a.scope.db, a.scope.ns, "", "", 0, 0)
		rows := make([]trackedRow, 0, len(page))
		now := time.Now()
		for _, e := range page {
			by := "the agent"
			if e.By == notes.TrackedByPerson {
				by = "you"
			}
			rows = append(rows, trackedRow{Key: e.Key, Value: e.Value, When: textutil.Ago(now.Sub(e.Set)), By: by})
		}
		return rows, nil
	}))
	T.HandleFunc(prefix+"/entry", jsonapi.Methods{
		"GET": jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
			a, err := at(c)
			if err != nil {
				return nil, err
			}
			key := c.R.URL.Query().Get("key")
			e, ok := notes.CheckTracked(a.scope.db, a.scope.ns, []string{key})[strings.TrimSpace(key)]
			if !ok {
				return nil, errNotFound
			}
			return map[string]any{"key": e.Key, "value": e.Value}, nil
		}),
		"POST": jsonapi.Post(T.DB, func(c *jsonapi.Call, body struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}) (any, error) {
			a, err := at(c)
			if err != nil {
				return nil, err
			}
			// Editing names its entry in the query and cannot rename it;
			// adding names it in the form.
			key := c.R.URL.Query().Get("key")
			if strings.TrimSpace(key) == "" {
				key = body.Key
			}
			ctx := context.WithValue(c.R.Context(), trackedByPersonKey{}, true)
			msg, err := a.scope.set(ctx, []notes.TrackedEntry{{Key: key, Value: body.Value}})
			if err != nil {
				return nil, jsonapi.BadRequest(err.Error())
			}
			return map[string]any{"ok": true, "message": msg}, nil
		}),
		"DELETE": jsonapi.Delete(T.DB, func(c *jsonapi.Call, _ struct{}) (any, error) {
			a, err := at(c)
			if err != nil {
				return nil, err
			}
			notes.RemoveTracked(a.scope.db, a.scope.ns, []string{c.R.URL.Query().Get("key")})
			return map[string]any{"ok": true}, nil
		}),
	}.Serve)
	T.HandleFunc(prefix+"/clear", jsonapi.Post(T.DB, func(c *jsonapi.Call, _ struct{}) (any, error) {
		a, err := at(c)
		if err != nil {
			return nil, err
		}
		notes.DropTracked(a.scope.db, a.scope.ns)
		return map[string]any{"ok": true, "message": "Cleared."}, nil
	}))
	T.HandleFunc(prefix+"/panel", jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
		a, err := at(c)
		if err != nil {
			return nil, err
		}
		return trackedPanel(a), nil
	}))
}

// trackedPanel is the editor for a: the dialog's title and its component.
func trackedPanel(a trackedAt) map[string]any {
	list := a.base
	entry := func(query string) string { return trackedPath(a.base, "/entry", query) }
	n := notes.CountTracked(a.scope.db, a.scope.ns)
	whose := "What this task's runs have kept, looked up by key with track. Every run of it reads these; they are deleted with the task."
	if !a.scope.task {
		whose = "What this agent has kept for itself, looked up by key with track. Kept until removed."
	}
	add := ui.FormPanel{
		PostURL:     entry(""),
		SubmitLabel: "Add",
		Fields: []ui.FormField{
			{Field: "key", Label: "Key", Placeholder: "The id the agent checks for"},
			{Field: "value", Label: "Value", Placeholder: "A few words about it"},
		},
		Invalidate: []string{list},
	}
	edit := ui.FormPanel{
		Source:      entry("key={key}"),
		PostURL:     entry("key={key}"),
		SubmitLabel: "Save",
		Fields: []ui.FormField{
			{Field: "key", Label: "Key", Type: "readonly"},
			{Field: "value", Label: "Value"},
		},
		Invalidate: []string{list},
	}
	return map[string]any{
		"title":    "Tracked: " + a.title,
		"subtitle": fmt.Sprintf("%s It holds %s of %s; when full the oldest go first.", whose, notes.Thousands(n), notes.Thousands(notes.TrackedCap)),
		"width":    "720px",
		"panel": ui.Stack{Children: []ui.Component{
			// Its own stack, so the dialog leaves Add beside its fields and
			// stays open after it, rather than taking it for the footer.
			ui.Stack{Children: []ui.Component{add}},
			ui.Table{
				Source:            list,
				RowKey:            "key",
				Search:            true,
				SearchPlaceholder: "Find a key or value",
				Columns: []ui.Col{
					// Up to two lines each: a key is often a long id, and one
					// cut mid-id cannot be told from its neighbours.
					{Field: "key", Label: "Key", Flex: 2, Line: 2},
					{Field: "value", Label: "Value", Flex: 3, Line: 2},
					{Field: "when", Label: "Set", Mute: true},
					{Field: "by", Label: "By", Mute: true},
				},
				RowActions: []ui.RowAction{
					ui.ModalAction("Edit", edit),
					{Type: "button", Label: "Delete", PostTo: entry("key={key}"), Method: "DELETE", Confirm: "Delete this entry? A run that checks for it finds nothing.", Variant: "danger"},
				},
				EmptyText: "Nothing tracked yet.",
			},
			ui.Button{Label: "Clear all", URL: trackedPath(a.base, "/clear", ""), Confirm: "Clear every entry? Runs that check for them find nothing.", Variant: "danger", Invalidate: []string{list}},
		}},
	}
}
