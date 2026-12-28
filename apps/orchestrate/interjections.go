// Mid-flight user interjections. The orchestrate runtime exposes
// HTTP endpoints that let a chat session push, edit, lock, unlock,
// or delete notes WHILE a turn is executing. The runner drains the
// queue between rounds and prepends the notes to the next LLM call.
//
// The queue PRIMITIVE itself (queue type, Push/Update/Lock/Unlock/
// Delete/Drain, the registry sync.Map, register/lookup/release
// helpers) lives in core/injection.go — servitor and phantom share
// the same machinery. This file keeps the orchestrate-specific HTTP
// handler and lightweight aliases so existing call sites in this
// package don't need to spell out core.InjectionQueue everywhere.
//
// Lifecycle:
//   - Queue registered on handleSend entry (registerInjectionQueue).
//   - Notes drained between rounds by the runner.
//   - Queue released on handleSend exit (releaseInjectionQueue).
//
// Authorization:
//   - The queue stores Owner so a second user can't write to another
//     user's session by guessing the UUID. RequireUser provides the
//     identity; the queue's Owner cross-checks.

package orchestrate

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// Aliases keep existing call sites in this package terse. The
// underlying types live in core/injection.go.
type injectionQueue = InjectionQueue
type injectionNote = InjectionNote

// Wrappers preserve the lowercase helper names used throughout the
// runner. Each just forwards to the core registry.
func registerInjectionQueue(sessionID, owner, agentID string) *injectionQueue {
	return RegisterInjectionQueue(sessionID, owner, agentID)
}

func releaseInjectionQueue(sessionID string) {
	ReleaseInjectionQueue(sessionID)
}

func lookupInjectionQueue(sessionID string) *injectionQueue {
	return LookupInjectionQueue(sessionID)
}

// injectRoute is orchestrate's inject endpoint (agenthost.InjectRoute), with
// a cortex run's queue closed to new notes, and a note that only says stop
// stopping the run.
func (T *OrchestrateApp) injectRoute() http.HandlerFunc {
	return agenthost.InjectRoute{Refuse: refuseCortexNote, Noted: stopOnRequest}.Handler(T.DB)
}

// stopWords is a note that asks for nothing but a stop: the whole of it, so
// "stop using the cache and rebuild" is an instruction to the turn, not one.
var stopWords = regexp.MustCompile(`^(please\s+)?(stop|halt|abort|cancel|give up|quit)(\s+(it|that|this|now|right now|here|please|immediately|everything|all|working))*(\s*,?\s*(and\s+)?(do not|don't|dont)\s+(continue|go on|do anything else|keep going))?$`)

// isStopRequest reports a note that only asks the run to stop.
func isStopRequest(text string) bool {
	t := strings.ToLower(strings.TrimSpace(text))
	t = strings.Trim(t, " .!?\u2019'\"")
	t = strings.Join(strings.Fields(strings.ReplaceAll(t, "\u2019", "'")), " ")
	return t != "" && len(t) <= 60 && stopWords.MatchString(t)
}

// stopOnRequest stops a run the person told to stop, as the Stop button
// does. Typed as a note, "Stop" joined the turn as one more message: the
// model answered "Stopped" and made another tool call in the same reply, five
// times over, with the person typing Stop each time.
func stopOnRequest(user, sessionID string, text string) {
	if !isStopRequest(text) {
		return
	}
	if v, ok := inflightCancels.Load(runSessKey(user, sessionID)); ok {
		if cancel, ok := v.(context.CancelFunc); ok {
			Log("[orchestrate] session=%s stopped: the person asked it to stop (%q)", sessionID, text)
			cancel()
		}
	}
}

// refuseCortexNote refuses a note into a cortex run: that is a write into the
// cortex, which a person reaches only by answering a question it asked.
func refuseCortexNote(q *injectionQueue, sessionID string) error {
	if sessionID == cortexSessionID(q.AgentID) {
		return jsonapi.Forbidden(cortexWriteRefusal)
	}
	// Nor into a thread's run (threads.go): a note there speaks in the
	// agent's conversation with someone else.
	if isThread(sessionID) {
		return jsonapi.Forbidden(threadWriteRefusal)
	}
	return nil
}

// PublicHandleInject is the landing an app routes its AgentLoopPanel's
// InjectURL to, so a message typed while a turn is running joins that turn
// instead of replacing it.
//
// Without an InjectURL the panel has nowhere to put a mid-flight message, so
// it falls through to its ordinary send path — which tears down the running
// stream and starts again. That reads as the app cancelling your work because
// you had a second thought, and it throws away everything the turn had done.
//
// Safe to expose without a check of its own: the queue is looked up by session
// id and the owner is compared against the caller, so a note can only ever
// join a run the caller started. A session that is not currently running has
// no queue and answers 404, which is the correct answer to "add this to the
// turn in progress" when there is no turn in progress.
func (T *OrchestrateApp) PublicHandleInject(w http.ResponseWriter, r *http.Request) {
	T.injectRoute()(w, r)
}

// leftoverNotesWait bounds how long a send of unread notes waits for the turn
// that left them to save them (handleSend's leftover drain, which runs as that
// turn's request ends, just after the panel hears it is done).
var leftoverNotesWait = 5 * time.Second

// awaitLeftoverNotes waits until the session's last turn has released its
// note queue, which it does only after saving any notes it left unread, and
// returns the session as it now stands.
func (T *OrchestrateApp) awaitLeftoverNotes(udb Database, agentID string, sess ChatSession) ChatSession {
	deadline := time.Now().Add(leftoverNotesWait)
	for lookupInjectionQueue(sess.ID) != nil && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if latest, ok := loadChatSession(udb, agentID, sess.ID); ok {
		return latest
	}
	return sess
}

// trailingNotesMatch reports whether the conversation ends on the person's
// own messages whose text, joined, is text: the notes a turn saved unread.
func trailingNotesMatch(msgs []ChatMessage, text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	var tail []string
	for i := len(msgs) - 1; i >= 0 && msgs[i].Role == "user"; i-- {
		tail = append([]string{strings.TrimSpace(msgs[i].Content)}, tail...)
		if strings.Join(tail, "\n\n") == text {
			return true
		}
	}
	return false
}

// hideFrameworkNotes marks, on a copy being served, the framework's own notes
// that a conversation saved as the person's messages before they were kept
// hidden: a background task's result and the framework's notes to the agent.
// The model still reads them; the transcript no longer shows them as
// something the person wrote.
func hideFrameworkNotes(msgs []ChatMessage) {
	for i := range msgs {
		if msgs[i].Role != "user" || msgs[i].Hidden {
			continue
		}
		c := strings.TrimSpace(msgs[i].Content)
		if strings.HasPrefix(c, taskWakeMarker) || strings.HasPrefix(c, replyWakeMarker) || strings.HasPrefix(c, strings.TrimSpace(frameworkNoteTag)) {
			msgs[i].Hidden = true
		}
	}
}

// redirectGrace is how long a redirect lets a tool call already running
// finish before stopping it as Stop does.
var redirectGrace = 20 * time.Second

// redirectTurn is POST /api/redirect?id=<session>: the person sent something
// to do instead of the turn in progress. The turn stops between its steps: the
// model stops writing at once, a tool call already running finishes (for up to
// redirectGrace, then it is stopped as Stop stops it), and what the turn did is
// saved with why it stopped. What they sent goes next as their message (the
// panel's sendUnreadNotes). Keyed by the caller and the session, as Stop is, so
// it reaches only a turn the caller started. 404 when nothing is running: the
// turn ended first, and their message goes as it would have anyway.
func (T *OrchestrateApp) redirectTurn(c *jsonapi.Call, in *cancelTarget) (any, error) {
	sid := strings.TrimSpace(c.R.URL.Query().Get("id"))
	if sid == "" && in != nil {
		sid = strings.TrimSpace(in.SessionID)
	}
	v, ok := inflightRedirects.Load(runSessKey(c.User, sid))
	if sid == "" || !ok {
		return nil, jsonapi.NotFound("nothing is running in this conversation")
	}
	rd := v.(*turnRedirect)
	if rd.asked.Swap(true) {
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	Log("[orchestrate] session=%s redirected: the person sent something to do instead", sid)
	rd.soft()
	time.AfterFunc(redirectGrace, rd.hard)
	return jsonapi.Empty(http.StatusNoContent), nil
}
