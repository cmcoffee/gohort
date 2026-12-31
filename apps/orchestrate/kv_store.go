// Key-value store: the kv_store tool, exact entries an agent keeps for itself in named
// lists.
//
// Notes are read whole on every run and capped small, so a list of handled
// items outgrows them: a scheduled agent kept the posts it had answered in its
// notes, the list passed the cap, and 13 of 20 runs had the notes write
// refused. Key-value store entries are looked up by key and never ride the prompt, so
// the notes keep the playbook (what each list means, when to check) and the
// entries live here. The store is core/notes/kvstore.go.
//
// Every entry is in a named list (replied, skip), each up to notes.KVCap,
// and an entry may expire. There is one key-value store per agent, "agent:<id>" in its
// memory store, so the agent never chooses (0.9.1328):
//   - a scheduled run that carries its task's notes gets it beside its
//     update_notes (taskNotes.kvStore); each entry it sets records the task
//     (From), so the agent's tasks see what each other kept.
//   - any other run gets the same one (frameworkConversationalTools), behind
//     load_tool on the web turn.
//   - a sub-agent called during a fire gets none, as it gets no notes: one
//     agent's errand never writes another's key-value store.
// A task's own key-value store from before 0.9.1328 moves into its agent's the first
// time it is reached (notes.Absorb). The Key-value store switch turns it off
// (AgentRecord.DisableLedger).
//
// It was first called Tracked (the tool was track); the stored tables keep
// that name. See docs/design/kv-store.md.

package orchestrate

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/notes"
	"github.com/cmcoffee/gohort/core/textutil"
	"github.com/cmcoffee/gohort/core/ui"
)

// kvScope is one scope's entries: the store and namespace they live at,
// the zone of the person they are kept for, which an expiry is read and shown
// in, and the scheduled task a run writing through it belongs to, which each
// entry it sets records (From).
type kvScope struct {
	db   Database
	ns   string
	loc  *time.Location
	from string
}

// zone is the scope's person's zone, or the server's when it has none.
func (s kvScope) zone() *time.Location {
	if s.loc == nil {
		return time.Local
	}
	return s.loc
}

// expiry reads an expiry said to the key-value store, in the scope's zone, by the
// reader every expiry shares.
func (s kvScope) expiry(raw string, now time.Time) (time.Time, error) {
	at, err := notes.Expiry(raw, s.zone(), now)
	switch {
	case errors.Is(err, notes.ErrExpiryPast):
		return time.Time{}, fmt.Errorf("expires %q is already past", strings.TrimSpace(raw))
	case err != nil:
		return time.Time{}, fmt.Errorf("expires %q: give %s", strings.TrimSpace(raw), notes.ExpiryHelp)
	}
	return at, nil
}

// shown is an expiry as the scope's person reads it.
func (s kvScope) shown(at time.Time) string { return at.In(s.zone()).Format(notes.ExpiryLayout) }

func (s kvScope) live() bool { return s.db != nil && strings.TrimSpace(s.ns) != "" }

// store is the scope as the store's calls take it.
func (s kvScope) store() notes.KVScope { return notes.KVScope{DB: s.db, NS: s.ns} }

// key-value store is the key-value store a scheduled task's runs use: its agent's own, the one
// the agent's chats use and its other tasks share, so what one task replied
// to is what the others find. Each entry a run sets says which task set it.
//
// A task kept a key-value store of its own until 0.9.1328, beside its records at its
// notes' namespace; two tasks of one agent answering on one account could
// not see each other's, and the same comment got a reply from each. What a
// task kept there moves into the agent's the first time its key-value store is
// reached (absorbKV), stamped with the task.
func (t taskNotes) kvStore() kvScope {
	s := kvScope{loc: ownerZone(t.owner), from: t.name}
	if t.agent == "" || strings.TrimSpace(t.owner) == "" || orchestrateBaseDB == nil {
		return s
	}
	s.db, s.ns = UserDB(orchestrateBaseDB, t.owner), factsNamespace(t.agent)
	t.absorbKV(s)
	return s
}

// kvOff reports whether the task's agent has its key-value store switched off
// (AgentRecord.DisableLedger): its runs then get no key-value store tool and no
// key-value store line, and its notes point nowhere at one. The key-value store itself is
// still what its View and the editor open.
func (t taskNotes) kvOff() bool {
	a, ok := t.agentRecord()
	return ok && a.DisableLedger
}

// agentRecord is the agent that runs the task, when it has one and it loads.
func (t taskNotes) agentRecord() (AgentRecord, bool) {
	if t.agent == "" || strings.TrimSpace(t.owner) == "" || orchestrateBaseDB == nil {
		return AgentRecord{}, false
	}
	return loadAgent(UserDB(orchestrateBaseDB, t.owner), t.agent)
}

// frame is what the run's notes block says around the notes: its limit, and
// whether the run has a key-value store and pinned memory to send things to. With no
// agent to read, both are assumed, as a run gets them by default.
func (t taskNotes) frame() notes.NotesFrame {
	f := notes.NotesFrame{Limit: t.cap(), KVStore: true, Remember: true}
	if a, ok := t.agentRecord(); ok {
		f.KVStore, f.Remember = !a.DisableLedger, !a.DisableExplicit
	}
	return f
}

// ownKV is where a task kept its key-value store before its agent's took over:
// beside its records, at its notes' namespace. Read only to move what is
// there, and dropped with the task in case it never was.
func (t taskNotes) ownKV() notes.KVScope {
	return notes.KVScope{DB: RootDB, NS: t.ns}
}

// kvStoresAbsorbed are the task namespaces whose own key-value stores this process has
// already moved (or found empty), so a task's key-value store is looked for once, not
// on every reach.
var kvStoresAbsorbed sync.Map

// absorbKV moves what the task kept in a key-value store of its own into into, its
// agent's, once.
func (t taskNotes) absorbKV(into kvScope) {
	if RootDB == nil || t.ns == "" {
		return
	}
	if _, done := kvStoresAbsorbed.LoadOrStore(t.ns, true); done {
		return
	}
	own := t.ownKV()
	if len(own.Lists()) == 0 {
		return
	}
	n, err := into.store().Absorb(own, t.name, time.Now())
	if err != nil {
		Log("[kv_store] task %q: moved %d entries into agent %s's key-value store; %v", t.name, n, t.agent, err)
		return
	}
	Log("[kv_store] task %q: moved %d entries into agent %s's key-value store", t.name, n, t.agent)
}

// ownerZone is a person's zone, or nil (the server's) for no one.
func ownerZone(owner string) *time.Location {
	if strings.TrimSpace(owner) == "" {
		return nil
	}
	return UserLocation(owner)
}

// agentKV is the agent's own entries, in its memory store (the person's
// copy for an app run on someone else's behalf, as its memory is).
func (t *chatTurn) agentKV() kvScope {
	return kvScope{db: t.memStore(), ns: factsNamespace(t.agent.ID), loc: ownerZone(t.user)}
}

// kvListPage is how many entries a list returns at a time.
const kvListPage = 50

// kvExpiresHelp says what an expiry may be.
const kvExpiresHelp = notes.ExpiryHelp + "; omit to keep until removed. An expired entry reads as not there."

// kvToolDef is the kv_store tool bound to scope.
func kvToolDef(scope kvScope) AgentToolDef {
	whose := "your own, shared by your chats and scheduled tasks, kept until you or the owner remove them"
	return AgentToolDef{
		Tool: Tool{
			Name:        "kv_store",
			Description: fmt.Sprintf("Exact entries by key in named lists, like ids handled or to skip. These are %s. Every entry is in a list, one per kind (replied, skip, muted), checked, sized and cleared on its own. A key is an id (\"post:490a7b72\"), a value a few words (\"replied 12-28\"). Entries never appear in your prompt, so check before acting on an item you may have handled. Notes say what each list means; facts about the user go to remember.\n\nactions: check (list, keys), set (list, entries or key + value, optional expires), remove (list, keys), list (with a list: its entries newest first, optional prefix, offset; without: your lists and their sizes). A list holds %d and there are at most %d lists; when one is full its oldest (the expired first) are dropped and the set says how many.", whose, notes.KVCap, notes.KVListCap),
			Parameters: map[string]ToolParam{
				"action":  {Type: "string", Enum: []string{"check", "set", "remove", "list"}, Description: "What to do."},
				"list":    {Type: "string", Description: "The list, a word or two in lowercase for the kind of entry (replied, skip_for_now). Required for check, set and remove."},
				"keys":    {Type: "array", Items: &ToolParam{Type: "string"}, Description: "check / remove: the keys, as many as you need at once."},
				"entries": {Type: "array", Items: &ToolParam{Type: "object", Properties: map[string]ToolParam{"key": {Type: "string", Description: "The id."}, "value": {Type: "string", Description: "A few words about it."}, "expires": {Type: "string", Description: "When this one stops counting, if not the same as the rest."}}, Required: []string{"key"}}, Description: "set: the entries to write. Setting a key again replaces it."},
				"key":     {Type: "string", Description: "set: one key, instead of entries."},
				"value":   {Type: "string", Description: fmt.Sprintf("set: its value, up to %d characters.", notes.KVValueCap)},
				"expires": {Type: "string", Description: "set: when these stop counting: " + kvExpiresHelp},
				"prefix":  {Type: "string", Description: "list: only keys that start with this (\"post:\")."},
				"offset":  {Type: "integer", Description: fmt.Sprintf("list: skip this many, for the next %d.", kvListPage)},
			},
			Required: []string{"action"},
			Caps:     []Capability{CapWrite},
		},
		Handler: scope.handle,
	}
}

// handle runs one key-value store call.
func (s kvScope) handle(ctx context.Context, args map[string]any) (string, error) {
	if !s.live() {
		return "", fmt.Errorf("the key-value store has nowhere to keep entries on this run")
	}
	now := time.Now()
	action := strings.ToLower(strings.TrimSpace(StringArg(args, "action")))
	named := strings.TrimSpace(StringArg(args, "list"))
	if action == "list" && named == "" {
		return s.overview(), nil
	}
	list, err := s.listArg(named)
	if err != nil {
		return "", err
	}
	switch action {
	case "check":
		return s.check(list, stringSliceFromArgs(args, "keys"), now)
	case "set":
		entries, err := s.entriesArg(args, now)
		if err != nil {
			return "", fmt.Errorf("not saved: %v", err)
		}
		return s.set(ctx, list, entries, now)
	case "remove":
		keys := stringSliceFromArgs(args, "keys")
		if len(keys) == 0 {
			return "", fmt.Errorf("remove needs keys")
		}
		n := s.store().Remove(list, keys, now)
		return fmt.Sprintf("Removed %d of %d from %s (the rest were not in it). %s", n, len(keys), list, s.held(list)), nil
	case "list":
		return s.list(list, StringArg(args, "prefix"), IntArg(args, "offset"), now), nil
	default:
		return "", fmt.Errorf("action %q is not one of check, set, remove, list", action)
	}
}

// listArg is the list a call names, or why it cannot be used. A call naming
// none is told the lists there are, so it picks one rather than coining a
// near-duplicate.
func (s kvScope) listArg(named string) (string, error) {
	list, err := notes.KVListName(named)
	if err == nil {
		return list, nil
	}
	if named == "" {
		if _, said := kvListsSaid(s.store().Lists()); said != "" {
			return "", fmt.Errorf("%v. The lists there are: %s", err, said)
		}
	}
	return "", err
}

func (s kvScope) check(list string, keys []string, now time.Time) (string, error) {
	if len(keys) == 0 {
		return "", fmt.Errorf("check needs keys")
	}
	got := s.store().Check(list, keys, now)
	var b strings.Builder
	fmt.Fprintf(&b, "%d of %d in %s:\n", len(got), len(keys), list)
	for _, k := range keys {
		key := strings.TrimSpace(k)
		if e, ok := got[key]; ok {
			fmt.Fprintf(&b, "%s = %s\n", key, s.valueLine(e))
		} else {
			fmt.Fprintf(&b, "%s: not in it\n", key)
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// set writes entries, their expiry already read, to list.
func (s kvScope) set(ctx context.Context, list string, entries []notes.KVEntry, now time.Time) (string, error) {
	if len(entries) == 0 {
		return "", fmt.Errorf("set needs entries, or key and value")
	}
	keys := make([]string, len(entries))
	for i, e := range entries {
		keys[i] = e.Key
	}
	had := len(s.store().Check(list, keys, now))
	by, session := "", ""
	if kvByPerson(ctx) {
		by = notes.KVByPerson
	} else if sess := ToolSessionFromContext(ctx); sess != nil {
		session = sess.ChatSessionID
	}
	for i := range entries {
		entries[i].By, entries[i].Session, entries[i].From = by, session, ""
		if by == "" {
			entries[i].From = s.from
		}
	}
	dropped, err := s.store().Set(list, entries, now)
	if err != nil {
		return "", fmt.Errorf("not saved: %v", err)
	}
	msg := fmt.Sprintf("Set %d (%d new) in %s. %s", len(entries), len(entries)-had, list, s.held(list))
	if dropped > 0 {
		msg += fmt.Sprintf(" It was full, so the %d oldest were dropped.", dropped)
	}
	return msg, nil
}

// overview is the scope's lists and their sizes.
func (s kvScope) overview() string {
	_, said := kvListsSaid(s.store().Lists())
	if said == "" {
		return "Nothing in the key-value store yet."
	}
	return "Lists: " + said + ". List one by name for its entries."
}

func (s kvScope) list(list, prefix string, offset int, now time.Time) string {
	page, total := s.store().List(notes.KVQuery{List: list, Prefix: prefix, Offset: offset, Limit: kvListPage}, now)
	if total == 0 {
		if prefix != "" {
			return fmt.Sprintf("No keys in %s start with %q. %s", list, prefix, s.held(list))
		}
		return fmt.Sprintf("Nothing in %s.", list)
	}
	if len(page) == 0 {
		return fmt.Sprintf("Nothing past %d in %s: %d match.", offset, list, total)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s, %d to %d of %d, newest first:\n", list, offset+1, offset+len(page), total)
	for _, e := range page {
		fmt.Fprintf(&b, "%s = %s\n", e.Key, s.valueLine(e))
	}
	if next := offset + len(page); next < total {
		fmt.Fprintf(&b, "More: list with offset %d.", next)
	}
	return strings.TrimRight(b.String(), "\n")
}

// held is how full a list is, for the end of a write.
func (s kvScope) held(list string) string {
	return fmt.Sprintf("It holds %s of %s.", notes.Thousands(s.store().CountList(list)), notes.Thousands(notes.KVCap))
}

// valueLine is an entry's value, when it was set, by the owner when it
// was, and when it expires when it does.
func (s kvScope) valueLine(e notes.KVEntry) string {
	v := e.Value
	if v == "" {
		v = "(no value)"
	}
	when := "set " + e.Set.In(s.zone()).Format("2006-01-02 15:04")
	switch {
	case e.By == notes.KVByPerson:
		when = "set by the owner " + e.Set.In(s.zone()).Format("2006-01-02 15:04")
	case e.From != "":
		when += " by " + e.From
	}
	if !e.Expires.IsZero() {
		when += ", until " + s.shown(e.Expires)
	}
	return fmt.Sprintf("%s (%s)", v, when)
}

// entriesArg reads set's entries: the entries array, and a lone key and
// value beside it, each with its expiry (its own, or the call's).
func (s kvScope) entriesArg(args map[string]any, now time.Time) ([]notes.KVEntry, error) {
	all, err := s.expiry(StringArg(args, "expires"), now)
	if err != nil {
		return nil, err
	}
	var out []notes.KVEntry
	if list, ok := args["entries"].([]any); ok {
		for _, item := range list {
			switch v := item.(type) {
			case map[string]any:
				e := notes.KVEntry{Key: fmt.Sprint(orEmpty(v["key"])), Value: fmt.Sprint(orEmpty(v["value"])), Expires: all}
				if own := strings.TrimSpace(fmt.Sprint(orEmpty(v["expires"]))); own != "" {
					if e.Expires, err = s.expiry(own, now); err != nil {
						return nil, fmt.Errorf("%s: %v", e.Key, err)
					}
				}
				out = append(out, e)
			case string:
				out = append(out, notes.KVEntry{Key: v, Expires: all})
			}
		}
	}
	if k := StringArg(args, "key"); strings.TrimSpace(k) != "" {
		out = append(out, notes.KVEntry{Key: k, Value: StringArg(args, "value"), Expires: all})
	}
	return out, nil
}

func orEmpty(v any) any {
	if v == nil {
		return ""
	}
	return v
}

// kvByPersonKey marks a write the owner made by hand.
type kvByPersonKey struct{}

func kvByPerson(ctx context.Context) bool {
	by, _ := ctx.Value(kvByPersonKey{}).(bool)
	return by
}

// kvToolForTurn is the agent's own key-value store for a run that is not a fire,
// refused in a clean room as every carry-over is. A fire's comes with its
// task's notes instead, and a sub-agent inside one gets none.
func (t *chatTurn) kvToolForTurn() []AgentToolDef {
	if agentNotesSuppressed(t.ctx) || t.agent.DisableLedger {
		return nil
	}
	td := kvToolDef(t.agentKV())
	td.Handler = t.cleanRoomRefuses("not saved", "key-value store entries carry over to later conversations", td.Handler)
	return []AgentToolDef{td}
}

// kvListsSaid is a scope's lists as a reader is told them, "replied
// 1,300, skip 12", and how many entries they hold in all.
func kvListsSaid(lists []notes.KVList) (int, string) {
	total := 0
	parts := make([]string, 0, len(lists))
	for _, l := range lists {
		total += l.Count
		parts = append(parts, l.Name+" "+notes.Thousands(l.Count))
	}
	return total, strings.Join(parts, ", ")
}

// kvSummary is one line on what a scope holds, for whose ("its runs
// have", "it has"): how many, in which lists.
func kvSummary(lists []notes.KVList, whose string) string {
	if len(lists) == 0 {
		return ""
	}
	total, said := kvListsSaid(lists)
	return fmt.Sprintf("%s entries %s kept in the key-value store, looked up by key: %s.", notes.Thousands(total), whose, said)
}

// introspectKV is introspect's line on the entries this run's key-value store
// reaches: the agent's own, which a fire reaches through its task (so what
// the task kept on its own has moved in). Counts and list names only; the
// entries are the kv_store tool's to read.
func (t *chatTurn) introspectKV() string {
	if t.agent.DisableLedger {
		return "- Key-value store: off for this agent\n"
	}
	scope, label := t.agentKV(), "Key-value store (your own exact entries by key, in lists, via kv_store; shared by your chats and scheduled tasks)"
	if tn := taskNotesFromContext(t.ctx); tn.live() && tn.agent == t.agent.ID {
		scope = tn.kvStore()
	}
	lists := scope.store().Lists()
	if len(lists) == 0 {
		return "- " + label + ": nothing yet\n"
	}
	total, said := kvListsSaid(lists)
	noun := "lists"
	if len(lists) == 1 {
		noun = "list"
	}
	return fmt.Sprintf("- %s: %s in %d %s: %s\n", label, notes.Thousands(total), len(lists), noun, said)
}

// --- the owner's side ---------------------------------------------------------
//
// What an agent or a scheduled task has kept, to read, correct, add to and
// clear. One editor for both scopes: a task's opens from its View on the
// Scheduler, beside its notes; an agent's from its Memory pane. A list picker
// at the top (ui.SelectView) with New list and Clear list beside it, the
// chosen list's entries below with New entry above them and Edit and Delete
// on each. Declared here and opened in the shared component dialog, so neither
// page draws any of it by hand. Writes go through the same calls the tool
// makes, marked as the owner's.

// kvAt is one request's scope, what to call it, and the base URL of its
// routes, with any query it needs (a task's kind and id).
type kvAt struct {
	scope kvScope
	title string
	base  string
}

// kvResolver resolves a request to the scope it names, or an error (a
// 404 for a scope that is not the caller's).
type kvResolver func(c *jsonapi.Call) (kvAt, error)

// taskKVAt is the key-value store the caller's task, by ?kind= and ?id=, uses: its
// agent's, the same one the agent's Memory pane opens.
func taskKVAt(c *jsonapi.Call) (kvAt, error) {
	q := c.R.URL.Query()
	tn, found := taskNotesFor(c.User, q.Get("kind"), q.Get("id"))
	if !found {
		return kvAt{}, errNotFound
	}
	v := url.Values{"kind": {q.Get("kind")}, "id": {q.Get("id")}}
	title := "this task's agent"
	if a, ok := loadAgent(UserDB(orchestrateBaseDB, c.User), tn.agent); ok && strings.TrimSpace(a.Name) != "" {
		title = a.Name
	}
	return kvAt{scope: tn.kvStore(), title: title, base: "api/console/kv-store?" + v.Encode()}, nil
}

// agentKVAt is the caller's own key-value store of the agent the path names,
// resolved and authorized as its memory is (memoryOf).
func (T *OrchestrateApp) agentKVAt(c *jsonapi.Call) (kvAt, error) {
	m, err := T.memoryOf(c, ownAgent)
	if err != nil {
		return kvAt{}, err
	}
	return kvAt{
		scope: kvScope{db: m.udb, ns: factsNamespace(m.agentID), loc: ownerZone(c.User)},
		title: m.agent.Name,
		base:  "api/agents/" + url.PathEscape(m.agentID) + "/kv-store",
	}, nil
}

// kvPath is base with a sub-path and a query added: base may carry a
// query already.
func kvPath(base, sub, query string) string {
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

// kvRow is one entry as the list shows it.
type kvRow struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	When  string `json:"when"`
	By    string `json:"by"`
	Until string `json:"until"`
}

// registerKVRoutes mounts the editor's routes for both scopes.
func (T *OrchestrateApp) registerKVRoutes() {
	T.kvRoutes("/api/console/kv-store", taskKVAt)
	T.kvRoutes("/api/agents/{id}/kv-store", T.agentKVAt)
}

// kvRoutes serves one scope's editor at prefix: one list's entries
// (?list=), the lists, one entry (read, write, delete), clear, and the panel
// that holds them.
func (T *OrchestrateApp) kvRoutes(prefix string, at kvResolver) {
	T.HandleFunc(prefix, jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
		a, err := at(c)
		if err != nil {
			return nil, err
		}
		now := time.Now()
		page, _ := a.scope.store().List(notes.KVQuery{List: c.R.URL.Query().Get("list")}, now)
		rows := make([]kvRow, 0, len(page))
		for _, e := range page {
			by := "the agent"
			switch {
			case e.By == notes.KVByPerson:
				by = "you"
			case e.From != "":
				by = "the agent, in " + e.From
			}
			until := ""
			if !e.Expires.IsZero() {
				until = a.scope.shown(e.Expires)
			}
			rows = append(rows, kvRow{Key: e.Key, Value: e.Value, When: textutil.Ago(now.Sub(e.Set)), By: by, Until: until})
		}
		return rows, nil
	}))
	// The lists, as the picker's options.
	T.HandleFunc(prefix+"/lists", jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
		a, err := at(c)
		if err != nil {
			return nil, err
		}
		lists := a.scope.store().Lists()
		opts := make([]ui.SelectOption, 0, len(lists))
		for _, l := range lists {
			opts = append(opts, ui.SelectOption{Value: l.Name, Label: fmt.Sprintf("%s (%s of %s)", l.Name, notes.Thousands(l.Count), notes.Thousands(notes.KVCap))})
		}
		return opts, nil
	}))
	T.HandleFunc(prefix+"/entry", jsonapi.Methods{
		"GET": jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
			a, err := at(c)
			if err != nil {
				return nil, err
			}
			q := c.R.URL.Query()
			key := strings.TrimSpace(q.Get("key"))
			e, ok := a.scope.store().Check(q.Get("list"), []string{key}, time.Now())[key]
			if !ok {
				return nil, errNotFound
			}
			out := map[string]any{"key": e.Key, "value": e.Value, "expires": ""}
			if !e.Expires.IsZero() {
				out["expires"] = a.scope.shown(e.Expires)
			}
			return out, nil
		}),
		// Adding names the list in the query (New entry, into the list on
		// screen) or in the form (New list); editing also names the key in
		// the query, and cannot move or rename the entry.
		"POST": jsonapi.Post(T.DB, func(c *jsonapi.Call, body struct {
			List    string `json:"list"`
			Key     string `json:"key"`
			Value   string `json:"value"`
			Expires string `json:"expires"`
		}) (any, error) {
			a, err := at(c)
			if err != nil {
				return nil, err
			}
			q := c.R.URL.Query()
			list, key := q.Get("list"), q.Get("key")
			if strings.TrimSpace(list) == "" {
				list = body.List
			}
			if strings.TrimSpace(key) == "" {
				key = body.Key
			}
			now := time.Now()
			exp, err := a.scope.expiry(body.Expires, now)
			if err != nil {
				return nil, jsonapi.BadRequest(err.Error())
			}
			ctx := context.WithValue(c.R.Context(), kvByPersonKey{}, true)
			msg, err := a.scope.set(ctx, list, []notes.KVEntry{{Key: key, Value: body.Value, Expires: exp}}, now)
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
			q := c.R.URL.Query()
			a.scope.store().Remove(q.Get("list"), []string{q.Get("key")}, time.Now())
			return map[string]any{"ok": true}, nil
		}),
	}.Serve)
	// Clear takes ?list= for one list; without it, every list.
	T.HandleFunc(prefix+"/clear", jsonapi.Post(T.DB, func(c *jsonapi.Call, _ struct{}) (any, error) {
		a, err := at(c)
		if err != nil {
			return nil, err
		}
		if list := c.R.URL.Query().Get("list"); list != "" {
			a.scope.store().DropList(list)
		} else {
			a.scope.store().Drop()
		}
		return map[string]any{"ok": true, "message": "Cleared."}, nil
	}))
	T.HandleFunc(prefix+"/panel", jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
		a, err := at(c)
		if err != nil {
			return nil, err
		}
		return kvPanel(a), nil
	}))
}

// kvPanel is the editor for a: the dialog's title and its component.
func kvPanel(a kvAt) map[string]any {
	lists := kvPath(a.base, "/lists", "")
	// {list} is the picker's choice, filled in when it is made; {key} the
	// entry's, filled per row.
	entries := kvPath(a.base, "", "list={list}")
	entry := kvPath(a.base, "/entry", "list={list}&key={key}")
	whose := "What this agent has kept in the key-value store, in lists, looked up by key: shared by its chats and scheduled tasks, kept until removed."
	expires := ui.FormField{Field: "expires", Label: "Expires", Placeholder: "When it stops counting: a span or a date; empty for never"}
	key := ui.FormField{Field: "key", Label: "Key", Placeholder: "The id the agent checks for"}
	value := ui.FormField{Field: "value", Label: "Value", Placeholder: "A few words about it"}
	newList := ui.ModalButton{
		Label:    "New list",
		Subtitle: "A list holds one kind of entry. It starts with its first entry.",
		Body: ui.FormPanel{
			PostURL:     kvPath(a.base, "/entry", ""),
			SubmitLabel: "Create",
			Fields: []ui.FormField{
				{Field: "list", Label: "List", Placeholder: "A word or two in lowercase for the kind of entry"},
				key, value, expires,
			},
			Invalidate: []string{lists},
		},
	}
	newEntry := ui.ModalButton{
		Label:   "New entry",
		Title:   "New entry in {list}",
		Variant: "primary",
		Align:   "left",
		Body: ui.FormPanel{
			PostURL:     kvPath(a.base, "/entry", "list={list}"),
			SubmitLabel: "Add",
			Fields:      []ui.FormField{key, value, expires},
			Invalidate:  []string{entries, lists},
		},
	}
	edit := ui.FormPanel{
		Source:      entry,
		PostURL:     entry,
		SubmitLabel: "Save",
		Fields: []ui.FormField{
			{Field: "key", Label: "Key", Type: "readonly"},
			{Field: "value", Label: "Value"},
			expires,
		},
		Invalidate: []string{entries},
	}
	table := ui.Table{
		Source:            entries,
		RowKey:            "key",
		Search:            true,
		SearchPlaceholder: "Find a key or value in this list",
		// A list runs to thousands: it scrolls inside its box, so the
		// dialog's own controls stay in reach.
		ScrollRows: 10,
		Columns: []ui.Col{
			// Up to two lines each: a key is often a long id, and one cut
			// mid-id cannot be told from its neighbours.
			{Field: "key", Label: "Key", Flex: 2, Line: 2},
			{Field: "value", Label: "Value", Flex: 3, Line: 2},
			{Field: "when", Label: "Set", Mute: true},
			{Field: "until", Label: "Expires", Mute: true},
			{Field: "by", Label: "By", Mute: true},
		},
		RowActions: []ui.RowAction{
			ui.ModalAction("Edit", edit),
			{Type: "button", Label: "Delete", PostTo: entry, Method: "DELETE", Confirm: "Delete this entry? A run that checks for it finds nothing.", Variant: "danger", Invalidate: []string{lists}},
		},
		EmptyText: "Nothing in this list.",
	}
	return map[string]any{
		"title":    "Key-Value Store: " + a.title,
		"subtitle": fmt.Sprintf("%s Each list holds up to %s, and there are at most %d; when one is full its oldest go first.", whose, notes.Thousands(notes.KVCap), notes.KVListCap),
		"width":    "760px",
		"panel": ui.SelectView{
			Label:         "List",
			OptionsSource: lists,
			Param:         "list",
			Actions: []ui.Component{
				newList,
				ui.Button{Label: "Clear list", URL: kvPath(a.base, "/clear", "list={list}"), Confirm: "Clear every entry in this list? Runs that check for them find nothing.", Variant: "danger", Invalidate: []string{lists}},
			},
			Body: ui.Stack{Children: []ui.Component{newEntry, table}},
			Empty: ui.Stack{Children: []ui.Component{
				ui.EmptyState{Title: "Nothing in the key-value store yet", Hint: "Entries go in lists, one per kind: items handled, ids to skip. Start one here, or let the agent start them."},
				newList,
			}},
		},
	}
}

// kvStoreSwitchArg is the key-value store switch an agent tool was given:
// disable_kv_store, or disable_ledger, its name before 0.9.1396, which an
// agent or Builder that learned the old name still sends.
func kvStoreSwitchArg(args map[string]any) (bool, bool) {
	if v, ok := args["disable_kv_store"].(bool); ok {
		return v, true
	}
	v, ok := args["disable_ledger"].(bool)
	return v, ok
}
