package orchestrate

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/changes"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/textutil"
)

// sessionTable returns the per-agent session table name. One bucket
// per agent keeps a delete-agent flow trivial (drop the bucket) and
// prevents any cross-agent leakage at the storage layer. The bucket
// prefix is intentionally still "orchestrate_sessions:" — matches the
// pre-merge layout so existing sessions stay accessible after the
// Template/Instance collapse migration (which reuses each instance's
// ID as the new agent ID).
func sessionTable(agentID string) string {
	return "orchestrate_sessions:" + agentID
}

// loadChatSession fetches a session from an agent's bucket.
func loadChatSession(db Database, agentID, sessionID string) (ChatSession, bool) {
	var s ChatSession
	if db == nil || agentID == "" || sessionID == "" {
		return s, false
	}
	ok := db.Get(sessionTable(agentID), sessionID, &s)
	if ok {
		s.AgentID = agentID
	}
	return s, ok
}

// appendToStoredSession appends msgs to the STORED copy of a thread, under the
// per-session append lock, and saves it. `fallback` is the caller's in-memory
// session, used only when the thread does not exist in the store yet (a
// synthesized cortex home, a scheduled thread nobody has posted to); when the
// store has the thread, the stored copy wins outright, because a caller that
// loaded its copy before a long run has no changes of its own to keep — every
// message it holds is already in the store, and every message it lacks was
// written by someone else while it ran. Taking the stored copy rather than
// grafting past a remembered count also survives a trim that made the thread
// SHORTER in the meantime, which a count-based graft reads as "nothing new"
// and then clobbers.
//
// The lock serializes only the read-append-write here; it does not hold across
// the caller's run, so concurrent runs on one thread still interleave, they just
// stop losing each other's output.
func appendToStoredSession(db Database, agentID, sessionID string, fallback ChatSession, msgs ...ChatMessage) error {
	return appendStoredBounded(db, agentID, sessionID, fallback, nil, msgs...)
}

// appendStoredBounded is appendToStoredSession with bound applied to the
// thread before it is saved, inside the same lock, so a trim never races an
// append. nil leaves the thread as it is.
func appendStoredBounded(db Database, agentID, sessionID string, fallback ChatSession, bound func([]ChatMessage) []ChatMessage, msgs ...ChatMessage) error {
	if db == nil {
		return fmt.Errorf("db not initialized")
	}
	var err error
	withSessionAppend(agentID, sessionID, func() {
		sess := fallback
		if latest, ok := loadChatSession(db, agentID, sessionID); ok {
			sess = latest
		}
		if sess.ID == "" {
			sess.ID = sessionID
		}
		if sess.AgentID == "" {
			sess.AgentID = agentID
		}
		if sess.Title == "" {
			sess.Title = reportThreadTitle(msgs)
		}
		sess.Messages = append(sess.Messages, msgs...)
		if bound != nil {
			sess.Messages = bound(sess.Messages)
		}
		sess.LastAt = time.Now()
		_, err = saveChatSession(db, sess)
	})
	return err
}

// reportThreadTitle names a thread that a card is about to start or bring
// back, from what sent the card: a monitor, a schedule, a report. A thread
// deleted while something still reports into it used to come back named by
// its session id. "" when no card says who sent it.
func reportThreadTitle(msgs []ChatMessage) string {
	for _, m := range msgs {
		if from := strings.TrimSpace(m.ReportFrom); from != "" {
			return from
		}
	}
	return ""
}

// saveChatSession upserts a session. Caller fills out fields; we stamp
// LastAt and assign an ID + Created if missing.
func saveChatSession(db Database, s ChatSession) (ChatSession, error) {
	if db == nil {
		return s, fmt.Errorf("db not initialized")
	}
	if s.AgentID == "" {
		return s, fmt.Errorf("AgentID is required")
	}
	now := time.Now()
	if s.ID == "" {
		s.ID = UUIDv4()
		s.Created = now
	}
	s.LastAt = now
	defer noteSessionChange(s.AgentID, s.ID)
	defer noteSessionsChanged(db)
	// Channel-model groundwork: every thread records its membership. Stage 1
	// has exactly one agent per thread (the lead); the human owner is implicit
	// in the user-scoped db. Additive — nothing reads it yet (see
	// docs/design/channel-model.md), so this just keeps the field populated for Stage 2.
	ensureLeadParticipant(&s)
	db.Set(sessionTable(s.AgentID), s.ID, s)
	return s, nil
}

// leadAgent returns the thread's lead agent — the agent that fields human
// input. In the 1:1 session case (Stage 1) that is the session's single
// AgentID. Falls back to the first agent participant for future shared threads.
func leadAgent(s ChatSession) string {
	if s.AgentID != "" {
		return s.AgentID
	}
	for _, p := range s.Participants {
		if p.Kind == ParticipantAgent && p.ID != "" {
			return p.ID
		}
	}
	return ""
}

// ensureLeadParticipant guarantees the session's lead agent is present in
// Participants exactly once. Idempotent; safe to call on every save.
func ensureLeadParticipant(s *ChatSession) {
	lead := leadAgent(*s)
	if lead == "" {
		return
	}
	for _, p := range s.Participants {
		if p.Kind == ParticipantAgent && p.ID == lead {
			return
		}
	}
	s.Participants = append(s.Participants, Participant{Kind: ParticipantAgent, ID: lead})
}

// ListChatSessions is the exported entry point for callers that need
// to enumerate an agent's sessions in a different per-user scope —
// notably phantom, which surfaces its phantom:<chatID>-scoped
// dispatches in Agency via the ExtraSessionsSource registry. Same
// shape as the unexported listChatSessions; just public.
func ListChatSessions(db Database, agentID string) []ChatSession {
	return listChatSessions(db, agentID)
}

// RecentThread returns the most recently used of an agent's threads whose id
// starts with prefix, when it was used within idle; "" when there is none.
// An external caller that names no thread of its own continues the
// conversation it is in, and a pause longer than idle starts another.
func (T *OrchestrateApp) RecentThread(owner, agentID, prefix string, idle time.Duration) string {
	udb := UserDB(T.DB, owner)
	if udb == nil || prefix == "" {
		return ""
	}
	tbl := sessionTable(agentID)
	var best ChatSession
	for _, k := range udb.Keys(tbl) {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		var s ChatSession
		if udb.Get(tbl, k, &s) && s.LastAt.After(best.LastAt) {
			best = s
		}
	}
	if best.ID == "" || time.Since(best.LastAt) > idle {
		return ""
	}
	return best.ID
}

// LoadChatSession is the exported variant of loadChatSession so
// external session sources (phantom) can resolve a session row
// back into a full transcript for Agency's load handler.
func LoadChatSession(db Database, agentID, sessionID string) (ChatSession, bool) {
	return loadChatSession(db, agentID, sessionID)
}

// listChatSessions returns all sessions for an agent, most-recently-used
// first. The AgentLoopPanel's session sidebar sorts client-side too,
// but ordering here keeps the wire payload tidy.
func listChatSessions(db Database, agentID string) []ChatSession {
	if db == nil {
		return nil
	}
	tbl := sessionTable(agentID)
	// A sub-agent's Cortex id is its working thread, kept for its recurring
	// tasks and monitor wakes and read by nobody: its reports and notes are
	// on its parent's Cortex (agent_family.go).
	workingThread := ""
	if isSubAgent(db, agentID) {
		workingThread = cortexSessionID(agentID)
	}
	var out []ChatSession
	for _, k := range db.Keys(tbl) {
		if k == workingThread {
			continue
		}
		// Ephemeral agents(run) dispatch continuity is stored as a session
		// keyed "dispatch:<conversation>:<target.ID>" so follow-ups re-thread,
		// and a machine step's delegate keeps one per (conversation, step) as
		// "machine:<thread>:<step>". Both are internal plumbing, not threads
		// anybody opened; the request reaches the target's cortex instead
		// (recordMachineDelegation), and the rail keeps to real sessions.
		// An app's conversation its script keeps with its agent for a caller
		// (app_agent_ask.go appThreadRun) is the app's working state, not shown in v1.
		if strings.HasPrefix(k, "dispatch:") || strings.HasPrefix(k, "machine:") || strings.HasPrefix(k, appThreadPrefix) {
			continue
		}
		var s ChatSession
		if !db.Get(tbl, k, &s) {
			continue
		}
		// Don't leak messages into the listing payload — sidebar only
		// needs ID / Title / LastAt + the computed unread flag. Saves
		// bandwidth on long sessions.
		out = append(out, ChatSession{
			ID:      s.ID,
			AgentID: agentID,
			Title:   s.Title,
			Created: s.Created,
			LastAt:  s.LastAt,
			Unread:  s.LastAt.After(s.LastSeen),
			// Carried so a caller can scope the list to one document. Dropping
			// it here would make every session read as unfiled and the filter a
			// no-op — silently, since an unfiled session is deliberately shown
			// in every scope.
			AppContext: s.AppContext,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastAt.After(out[j].LastAt) })
	return out
}

// noteSessionsChanged wakes the owner's open pages to re-read their session
// lists (the core/changes "sessions" topic): a thread saved, renamed, read or
// deleted, here or by work running on its own.
func noteSessionsChanged(db Database) {
	if user := UserOfDB(db); user != "" {
		changes.Note(changes.ForUser("sessions", user))
	}
}

// renameChatSession sets a session's Title. Writes directly (NOT via
// saveChatSession) so it does NOT bump LastAt — renaming isn't activity and
// shouldn't reorder the session to the top. No-op if the session is missing or
// the name is blank.
func renameChatSession(db Database, agentID, sessionID, name string) {
	name = strings.TrimSpace(name)
	if db == nil || agentID == "" || sessionID == "" || name == "" {
		return
	}
	if len(name) > 120 {
		name = name[:120]
	}
	tbl := sessionTable(agentID)
	var s ChatSession
	if !db.Get(tbl, sessionID, &s) {
		return
	}
	s.Title = name
	db.Set(tbl, sessionID, s)
	noteSessionsChanged(db)
}

// markAllSessionsSeen clears the unread state on every session of an agent —
// the "mark all read" action. Like markSessionSeen it writes LastSeen only
// (never bumps LastAt), so it doesn't count as activity. Returns how many it
// updated.
func markAllSessionsSeen(db Database, agentID string) int {
	if db == nil || agentID == "" {
		return 0
	}
	tbl := sessionTable(agentID)
	n := 0
	for _, k := range db.Keys(tbl) {
		var s ChatSession
		if !db.Get(tbl, k, &s) {
			continue
		}
		if !s.LastAt.After(s.LastSeen) {
			continue
		}
		s.LastSeen = s.LastAt
		db.Set(tbl, k, s)
		n++
	}
	if n > 0 {
		noteSessionsChanged(db)
	}
	return n
}

// markSessionSeen records that the user has now viewed a session: it sets
// LastSeen to the session's current LastAt, clearing the unread state. It
// writes directly (NOT via saveChatSession) so it does NOT bump LastAt —
// viewing a thread is not activity on it. Idempotent and cheap: a no-op when
// the session is already seen or doesn't exist.
func markSessionSeen(db Database, agentID, sessionID string) {
	if db == nil || agentID == "" || sessionID == "" {
		return
	}
	tbl := sessionTable(agentID)
	var s ChatSession
	if !db.Get(tbl, sessionID, &s) {
		return
	}
	if !s.LastAt.After(s.LastSeen) {
		return // already seen
	}
	s.LastSeen = s.LastAt
	db.Set(tbl, sessionID, s)
	noteSessionsChanged(db)
}

// deleteChatSession removes one session from an agent's bucket and
// clears the side-table slots keyed by the same session id (authoring
// state, draft temp tools) so dead pointers don't accumulate.
func deleteChatSession(db Database, agentID, sessionID string) {
	if db == nil || agentID == "" || sessionID == "" {
		return
	}
	// Under the lock a save takes after loading, so a write already in
	// flight (a title arriving, a turn appending) cannot put back a session
	// deleted between its load and its save.
	withSessionAppend(agentID, sessionID, func() { db.Unset(sessionTable(agentID), sessionID) })
	defer noteSessionsChanged(db)
	clearAuthoringInProgress(db, sessionID)
	clearToolVerifications(db, sessionID)
	DeleteSessionTempTools(db, sessionID)
	// Also drop the rolling-summary / fold cursor for this session, so
	// clearing an orchestrator thread is a COMPLETE wipe. Otherwise the
	// summary (prepended to every turn) outlives the history and re-primes
	// the thread with its old context. No-op when no compact-state row exists.
	deleteCompactState(db, agentID, sessionID)
	// Its marker goes with it: recall must not find a session that is gone.
	dropSessionMarker(db, agentID, sessionID)
	// And the continuity archive: folded spans ingested for [history] recall
	// live under lcm:<agent>:<session> in this same db. Without this wipe,
	// "clear thread" left the conversation's content recoverable via recall —
	// a privacy hole — and the archive grew without bound.
	if n := WipeChunksBySourcePrefix(db, operatorLCMSource(agentID, sessionID)); n > 0 {
		Log("[orchestrate.sessions] dropped %d archived history chunk(s) for agent=%s session=%s", n, agentID, sessionID)
	}
	// And what compaction kept of it for recall to read back.
	dropKeptContext(db, operatorLCMSource(agentID, sessionID)+"|")
}

// dropChatSessionBucket wipes every session for an agent. Called from
// the agent-delete path so removing an agent fully reclaims its
// storage.
func dropChatSessionBucket(db Database, agentID string) {
	if db == nil || agentID == "" {
		return
	}
	tbl := sessionTable(agentID)
	for _, k := range db.Keys(tbl) {
		// Per-session side tables go with each session — the same set
		// deleteChatSession clears (authoring-in-progress rows, session temp
		// tools, the compact state's summary + fold cursor). Unsetting only
		// the session row orphaned all three on agent delete. The chunk
		// archive is NOT wiped per session here — the bucket-level prefix
		// sweep below reclaims every session's archive in one pass instead
		// of one table walk per session.
		db.Unset(tbl, k)
		clearAuthoringInProgress(db, k)
		clearToolVerifications(db, k)
		DeleteSessionTempTools(db, k)
		deleteCompactState(db, agentID, k)
	}
	// Every session's continuity archive shares the lcm:<agent>: source
	// prefix — one sweep reclaims them all (operatorLCMSource with an empty
	// session id IS that prefix).
	if n := WipeChunksBySourcePrefix(db, operatorLCMSource(agentID, "")); n > 0 {
		Log("[orchestrate.sessions] dropped %d archived history chunk(s) for deleted agent=%s", n, agentID)
	}
	dropKeptContext(db, operatorLCMSource(agentID, ""))
	// And every session's marker.
	dropAgentSessionMarkers(db, agentID)
}

// sessionTitleChars is how much of the first message names a new session
// in the sidebar, the moment it is saved; an LLM-generated title replaces
// it after the first turn completes (see generateSessionTitle below).
const sessionTitleChars = 60

// titleExchanges is how far into a conversation its title keeps up: the
// last automatic title is written from the first this many exchanges.
const titleExchanges = 3

// titleDue reports whether the turn that just ended should name the session.
// A conversation that opens with a bare greeting was named "Casual Greeting"
// from that greeting and kept it, so a title waits for the first exchange
// with something in it, and is written once more from the first
// titleExchanges, when there is more to go on. Only while the title is still
// the automatic one: a name the user gave is never replaced, and a session
// from before AutoTitle existed keeps the title it has.
func titleDue(s ChatSession) bool {
	if s.Title != s.AutoTitle {
		return false
	}
	var asked []string
	for _, m := range s.Messages {
		if m.Role == "user" {
			asked = append(asked, m.Content)
		}
	}
	switch len(asked) {
	case 1:
		return !isBareGreeting(asked[0])
	case 2:
		return isBareGreeting(asked[0])
	case titleExchanges:
		return true
	}
	return false
}

// greetingWords open a message that is only saying hello.
var greetingWords = map[string]bool{
	"hello": true, "hi": true, "hey": true, "heya": true, "hiya": true, "howdy": true,
	"yo": true, "sup": true, "hola": true, "greetings": true, "gm": true,
	"morning": true, "afternoon": true, "evening": true,
}

// isBareGreeting reports whether a message is a greeting with nothing to name
// a conversation by: a few words opening with a hello ("Hello", "hey there",
// "good morning team", "hi how are you"). Anything longer has a subject.
func isBareGreeting(msg string) bool {
	words := strings.FieldsFunc(strings.ToLower(msg), func(r rune) bool {
		return !unicode.IsLetter(r) && r != '\''
	})
	if len(words) == 0 || len(words) > 4 {
		return false
	}
	if words[0] == "good" && len(words) > 1 {
		return greetingWords[words[1]] || words[1] == "day"
	}
	return greetingWords[words[0]]
}

// generateSessionTitle asks the worker LLM to produce a short,
// descriptive 4-7 word title for a conversation given its first
// exchanges (up to titleExchanges). Falls back to the truncated first
// message on LLM error. Ports chat.GenerateSessionTitle for orchestrate so
// the sidebar surfaces what each conversation is actually about
// instead of "Tell me about how to...".
func generateSessionTitle(ctx context.Context, llm LLM, s ChatSession) string {
	if llm == nil || len(s.Messages) == 0 {
		return fallbackTitle(s)
	}
	var exchanges strings.Builder
	asked, replied := 0, false
	for _, m := range s.Messages {
		if m.Role == "user" {
			if asked == titleExchanges {
				break
			}
			asked++
			replied = false
			exchanges.WriteString("\n\nUser: " + titleInput(m.Content))
		} else if m.Role == "assistant" && m.Retracted == "" && asked > 0 && !replied {
			// A struck reply is not what the conversation is about; the
			// correction after it is.
			replied = true
			exchanges.WriteString("\n\nAssistant: " + titleInput(m.Content))
		}
	}
	if asked == 0 {
		return fallbackTitle(s)
	}
	prompt := "Write a short, specific 4-7 word title for what this chat is about; a greeting is not a topic. No quotes, no trailing period, no prefix like \"Title:\". Just the title itself." + exchanges.String()
	resp, err := llm.Chat(ctx, []Message{{Role: "user", Content: prompt}},
		WithSystemPrompt("You name chat conversations with short descriptive titles. Reply with ONLY the title."),
		WithMaxTokens(64),
		WithRouteKey("app.orchestrate.title"),
		WithThink(false),
	)
	if err != nil || resp == nil {
		return fallbackTitle(s)
	}
	title := strings.TrimSpace(resp.Content)
	// A title is one line. A reply of more is the model talking about the
	// task instead of doing it ("Title generation for short specific
	// titles.\n\nWait, let me re-read..."), and no line of it is the title.
	if strings.ContainsAny(title, "\r\n") {
		Debug("[orchestrate.title] the title call answered with more than one line; using the first message instead: %q", textutil.Clip(title, 120))
		return fallbackTitle(s)
	}
	if strings.HasPrefix(strings.ToLower(title), "title:") {
		title = strings.TrimSpace(title[len("title:"):])
	}
	title = strings.Trim(title, "\"'.")
	if len(title) > 80 {
		title = title[:80]
	}
	if len(strings.Fields(title)) > 14 || title == "" {
		return fallbackTitle(s)
	}
	return title
}

// titleInput is one message as the title prompt reads it: its first 600
// bytes, enough to say what it is about.
func titleInput(msg string) string {
	if len(msg) > 600 {
		return textutil.HeadBytes(msg, 600)
	}
	return msg
}

// fallbackTitle derives a best-effort title from the session's first
// user message when the LLM can't be used.
func fallbackTitle(s ChatSession) string {
	for _, m := range s.Messages {
		if m.Role == "user" {
			t := strings.TrimSpace(m.Content)
			if words := strings.Fields(t); len(words) > 8 {
				t = strings.Join(words[:8], " ") + "..."
			}
			if t != "" {
				return t
			}
		}
	}
	return "New session"
}

// --- the suggested next message ----------------------------------------------
//
// The suggested next message (AgentLoopPanel.SuggestURL): after a turn the
// chat panel asks what the person might say next, and shows it greyed in the
// empty message box for Tab to take. One short call on the worker, after the
// turn's done, so no turn waits for it; nothing is stored. A person turns it
// off in their account preferences (Agents), which is the only thing kept:
// the off, so unset is on.

const (
	// suggestPrefTable and suggestOffKey keep a person's choice to go without
	// suggestions, in their own store. Absent is on.
	suggestPrefTable = "orchestrate_prefs"
	suggestOffKey    = "suggest_next_off"
	// suggestExchanges is how many of the latest exchanges the suggestion
	// reads, and suggestWords the longest one it offers.
	suggestExchanges = 3
	suggestWords     = 20
	// suggestHead and suggestTail are how much of a long message the
	// suggestion reads, in characters: its start and its end, where a reply
	// usually closes on the question the next message answers.
	suggestHead = 600
	suggestTail = 1200
)

// suggestNextOn reports whether the person in udb gets suggestions.
func suggestNextOn(udb Database) bool {
	var off bool
	return udb == nil || !udb.Get(suggestPrefTable, suggestOffKey, &off) || !off
}

// setSuggestNext records the person's choice; on removes the off.
func setSuggestNext(udb Database, on bool) {
	if udb == nil {
		return
	}
	if on {
		udb.Unset(suggestPrefTable, suggestOffKey)
		return
	}
	udb.Set(suggestPrefTable, suggestOffKey, true)
}

// PublicHandleSessionSuggest answers a panel's SuggestURL for one of the
// caller's sessions with agentID: {text}, "" for none.
func (T *OrchestrateApp) PublicHandleSessionSuggest(w http.ResponseWriter, r *http.Request, agentID, sessionID string) {
	jsonapi.Get(T.DB, func(c *jsonapi.Call) (any, error) {
		return map[string]string{"text": T.suggestFor(c.R.Context(), c.UDB, agentID, sessionID)}, nil
	})(w, r)
}

// handleSessionSuggest is the main chat's: GET /api/session-suggest?agent=&session=.
func (T *OrchestrateApp) handleSessionSuggest(c *jsonapi.Call) (any, error) {
	agentID := strings.TrimSpace(c.R.URL.Query().Get("agent"))
	sessionID := strings.TrimSpace(c.R.URL.Query().Get("session"))
	return map[string]string{"text": T.suggestFor(c.R.Context(), c.UDB, agentID, sessionID)}, nil
}

// suggestFor is the suggestion for a session of the caller's, "" when they
// turned suggestions off, the session is not theirs or not at a reply, or
// nothing obvious comes next.
func (T *OrchestrateApp) suggestFor(ctx context.Context, udb Database, agentID, sessionID string) string {
	if agentID == "" || sessionID == "" || T.LLM == nil || !suggestNextOn(udb) {
		return ""
	}
	s, ok := loadChatSession(udb, agentID, sessionID)
	if !ok || len(s.Messages) == 0 || s.Messages[len(s.Messages)-1].Role != "assistant" {
		return ""
	}
	// The page asked because a turn just ended; a person who closes it
	// meanwhile wants nothing, so the request's context bounds the call.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return suggestNext(ctx, T.LLM, s)
}

// suggestNext asks the model for the person's likely next message.
func suggestNext(ctx context.Context, llm LLM, s ChatSession) string {
	exchanges := suggestInput(s)
	if exchanges == "" {
		return ""
	}
	prompt := "Below is the end of a conversation between a person and an assistant. Write the message the person is most likely to send next, as they would type it: in their own words, at most 15 words, no quotes. " +
		"Prefer the concrete next step the conversation points to: a confirmation, a follow-up request, the obvious next task. " +
		"A message marked as shortened was whole when it was sent, so the person saw all of it. " +
		"If there is no clear next message, reply with exactly NONE." + exchanges
	resp, err := llm.Chat(ctx, []Message{{Role: "user", Content: prompt}},
		WithSystemPrompt("You predict what a person will type next in a chat. Reply with ONLY that message, or NONE."),
		WithMaxTokens(48),
		WithRouteKey("app.orchestrate.suggest_next"),
		WithThink(false),
		WithMaxRetries(0),
	)
	if err != nil || resp == nil {
		return ""
	}
	return cleanNextMessage(resp.Content)
}

// suggestInput is the latest exchanges as the prompt reads them, "" when
// there is no exchange to read.
func suggestInput(s ChatSession) string {
	var picked []ChatMessage
	users := 0
	for i := len(s.Messages) - 1; i >= 0 && users < suggestExchanges; i-- {
		m := s.Messages[i]
		if m.Role != "user" && (m.Role != "assistant" || m.Retracted != "") {
			continue
		}
		if strings.TrimSpace(m.Content) == "" {
			continue
		}
		if m.Role == "user" {
			users++
		}
		picked = append(picked, m)
	}
	if users == 0 {
		return ""
	}
	var b strings.Builder
	for i := len(picked) - 1; i >= 0; i-- {
		who := "Person"
		if picked[i].Role == "assistant" {
			who = "Assistant"
		}
		b.WriteString("\n\n" + who + ": " + suggestPart(picked[i].Content))
	}
	return b.String()
}

// suggestPart is a message as the suggestion reads it: whole when short,
// otherwise its start and its end with the cut marked. An unmarked cut reads
// to the model as a reply that broke off, and it then predicts the person
// asking what was lost.
func suggestPart(msg string) string {
	r := []rune(msg)
	if len(r) <= suggestHead+suggestTail {
		return msg
	}
	head := strings.TrimSpace(string(r[:suggestHead]))
	if i := strings.LastIndexAny(head, " \n"); i > 0 {
		head = head[:i]
	}
	tail := strings.TrimSpace(string(r[len(r)-suggestTail:]))
	if i := strings.IndexAny(tail, " \n"); i >= 0 {
		tail = strings.TrimSpace(tail[i:])
	}
	return head + "\n[shortened here: the middle of this message is left out]\n" + tail
}

// cleanNextMessage is the model's answer as a suggestion: one line, without
// quotes or a label, "" for NONE or for anything that is not a short
// message.
//
// NONE counts anywhere as a word of its own, in capitals: a model explaining
// itself first ("The conversation is just a greeting exchange with no clear
// next step. NONE") was offered as the person's next message. So is an
// answer that describes the chat instead of speaking in it.
func cleanNextMessage(raw string) string {
	text := strings.TrimSpace(raw)
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = strings.TrimSpace(text[:i])
	}
	for _, p := range []string{"Person:", "User:", "Next message:"} {
		if len(text) >= len(p) && strings.EqualFold(text[:len(p)], p) {
			text = strings.TrimSpace(text[len(p):])
		}
	}
	text = strings.TrimSpace(strings.Trim(text, "\"'`"))
	if text == "" || strings.EqualFold(strings.Trim(text, "."), "none") || len(strings.Fields(text)) > suggestWords || len(text) > 200 {
		return ""
	}
	for _, w := range strings.Fields(text) {
		if strings.Trim(w, ".,;:!?()-") == "NONE" {
			return ""
		}
	}
	for _, p := range suggestNarration {
		if len(text) >= len(p) && strings.EqualFold(text[:len(p)], p) {
			return ""
		}
	}
	return text
}

// suggestNarration opens an answer about the conversation rather than a
// message in it.
var suggestNarration = []string{"The conversation", "This conversation", "The person", "The user", "The assistant"}
