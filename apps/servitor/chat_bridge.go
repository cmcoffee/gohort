// Bridge between servitor's probeEvent stream and the AgentLoopPanel
// SSE protocol. runSession emits probeEvents into a per-session queue
// (probeSessions); this file's handler taps that queue, translates each
// event into the shape AgentLoopPanel understands, and ships them
// over SSE.
//
// All servitor-specific event kinds (intent, plan_*, notes_consumed,
// confirm_technique, draft) become `kind: "block"` events with an
// app-registered renderer name. The renderers live in
// apps/servitor/web_assets.go and inject into the conversation pane
// via window.uiRegisterBlockRenderer — keeping the AgentLoopPanel
// primitive free of any servitor-specific knowledge.

package servitor

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// translateProbeEvent converts a probeEvent into the AgentLoopPanel
// SSE event shape. Returns the map ready for sse.Send (or nil to drop
// the event silently).
//
// Mapping:
//
//	status            → status              (status pill)
//	cmd               → activity{type:cmd}
//	output            → activity{type:output}
//	watch             → activity{type:watch}
//	error             → error
//	message           → activity{type:status} (intermediate narration)
//	reply             → message+message_done (final assistant reply)
//	done              → done
//	confirm           → confirm (operator approval card)
//	confirm_technique → confirm with save/skip buttons
//	intent            → block{type:servitor_intent}
//	plan_set/step     → block{type:servitor_plan}
//	notes_consumed    → block{type:ui_notes_consumed} (the framework's; drops the
//	                    edit/delete affordances on consumed notes)
//	draft             → block{type:servitor_draft}
func translateProbeEvent(ev probeEvent) map[string]any {
	switch ev.Kind {
	case "status":
		// Legacy shows every status update as a row in the
		// activity log so the user sees a running history of
		// "what stage are we in" — not a single pill that gets
		// overwritten on each new event. Connection chatter
		// ("Connected.", "SSH reconnected.") is noise once the
		// first command output flows; drop it entirely instead
		// of giving it a top-of-pane status bar to itself.
		if ev.Text == "Connected." ||
			strings.HasPrefix(ev.Text, "SSH reconnected") {
			return nil
		}
		return map[string]any{
			"kind": "activity", "type": "status",
			"id":   "a-" + cheapID(),
			"text": ev.Text,
		}
	case "cmd":
		return map[string]any{
			"kind": "activity", "type": "cmd",
			"id":   "a-" + cheapID(),
			"text": ev.Text,
		}
	case "output":
		return map[string]any{
			"kind": "activity", "type": "output",
			"id":   "a-" + cheapID(),
			"text": ev.Text,
		}
	case "watch":
		return map[string]any{
			"kind": "activity", "type": "watch",
			"id":   "a-" + cheapID(),
			"text": ev.Text,
		}
	case "error":
		return map[string]any{"kind": "error", "text": ev.Text}
	case "message":
		return map[string]any{
			"kind": "activity", "type": "status",
			"id":   "a-" + cheapID(),
			"text": ev.Text,
		}
	case "reply":
		// Final assistant reply — emit as a complete message bubble.
		// The runtime will markdown-render on message_done since the
		// panel was configured with Markdown: true.
		id := "m-" + cheapID()
		// Single payload carries both 'message' (creates the bubble
		// + sets initial text) and the runtime will run mdToHTML on
		// the followup message_done event.  But the bridge can only
		// emit one event per call, so the caller emits both —
		// the helper below produces a slice for that case.
		return map[string]any{
			"kind": "message", "role": "assistant", "id": id, "text": ev.Text,
			"_finalize": id, // sentinel — caller emits message_done after
		}
	case "done":
		return map[string]any{"kind": "done"}
	case "confirm":
		card := ev.Card
		if card == "" {
			card = cheapID()
		}
		return map[string]any{
			"kind":   "confirm",
			"id":     "c-" + card,
			"prompt": "Command needs approval",
			"detail": scriptLine(ev.Text) + ev.Text + "\n\nReason: " + ev.Reason,
			// The command alone, for the card's Code Review.
			"code":      ev.Text,
			"code_lang": "a shell command servitor wants to run on a system",
			"actions": []map[string]any{
				{"label": "Allow", "value": "allow", "variant": "primary"},
				// Always saves a rule, not the exact command: one naming a
				// file or a date never came round again (allow_rules.go). The
				// card shows the rule to edit before it is saved.
				// The rules offered come from choices_url, set once the
				// card's id names its session (chatEventFor).
				{"label": "Always", "value": "always", "input": map[string]string{
					"label": "Always allow commands like",
					"value": chFirstWord(suggestScriptRule(ev.Text), suggestAllowRule(ev.Text)),
					"help":  "<number> is any number, <text> any word that is not a path or a flag, and * any part of a name inside its folder. The rule has to cover this command.",
				}},
				{"label": "Deny", "value": "deny", "variant": "danger"},
			},
		}
	case "confirm_note":
		return map[string]any{
			"kind": "confirm_note",
			"id":   "c-" + ev.Card,
			"text": ev.Note,
		}
	case "confirm_resolved":
		return map[string]any{
			"kind":  "confirm_resolved",
			"id":    "c-" + ev.Card,
			"value": ev.Reason,
			"label": ev.Stamp,
		}
	case "origin":
		if ev.Origin == nil {
			return nil
		}
		return map[string]any{
			"kind": "block", "type": "servitor_origin",
			"id":    "b-origin",
			"agent": ev.Origin.Agent,
			"title": ev.Origin.Title,
			"url":   ev.Origin.URL,
		}
	case "confirm_technique":
		return map[string]any{
			"kind":   "confirm",
			"id":     "c-" + cheapID(),
			"prompt": "Save technique?",
			"detail": ev.Text,
			"actions": []map[string]string{
				{"label": "Save", "value": "allow", "variant": "primary"},
				{"label": "Skip", "value": "deny"},
			},
		}
	case "intent":
		return map[string]any{
			"kind": "block", "type": "servitor_intent",
			"id":     "b-" + cheapID(),
			"text":   ev.Text,
			"reason": ev.Reason,
		}
	case "plan_set", "plan_step":
		// One block per INVESTIGATION. This id was a constant, so a second
		// investigation in the same chat session silently rewrote the first
		// one's checklist — the follow-up's plan replaced the original's
		// findings in place. Keyed on the plan instance, each investigation
		// keeps its own card and its own history; step updates still land on
		// the right one because every event of a plan carries its id.
		blockID := "servitor-plan"
		if ev.PlanID != "" {
			blockID += "-" + ev.PlanID
		}
		return map[string]any{
			"kind": "block", "type": "servitor_plan",
			"id":   blockID,
			"plan": ev.Plan,
		}
	case "notes_consumed":
		// The framework's type, not a servitor one. Marking a drained note is
		// generic — the panel owns the bubble and its data-note-id — and
		// servitor's copy of that renderer is what the framework now does for
		// every app. Servitor's own interjection styling still keys off the
		// .consumed class the framework adds.
		out := map[string]any{
			"kind": "block", "type": "ui_notes_consumed",
			"ids": ev.IDs,
		}
		// The text, so a page that arrived after the note was written can
		// draw it (35_ask_cards.js).
		if len(ev.Notes) == len(ev.IDs) {
			notes := make([]map[string]string, len(ev.IDs))
			for i, id := range ev.IDs {
				notes[i] = map[string]string{"id": id, "text": ev.Notes[i]}
			}
			out["notes"] = notes
		}
		return out
	case "draft":
		return map[string]any{
			"kind": "block", "type": "servitor_draft",
			"id":   "b-" + cheapID(),
			"text": ev.Text,
		}
	}
	// Unknown kinds — surface as a generic status so events aren't
	// silently dropped; helps catch translator drift.
	return map[string]any{
		"kind": "activity", "type": "status",
		"id":   "a-" + cheapID(),
		"text": "[unhandled: " + ev.Kind + "] " + ev.Text,
	}
}

// cheapID returns a short, monotonic id. Each translated event needs
// a unique id so the runtime can target it for updates; the legacy
// probeEvent shape doesn't carry one, so we generate here. Resolution
// is nanoseconds which is comfortably finer than the event rate.
var idCounter uint64

func cheapID() string {
	idCounter++
	return time.Now().Format("150405.000000") + "-" + uitoa(idCounter)
}

func uitoa(n uint64) string {
	if n == 0 {
		return "0"
	}
	buf := make([]byte, 0, 20)
	for n > 0 {
		buf = append(buf, byte('0'+n%10))
		n /= 10
	}
	// reverse
	for i, j := 0, len(buf)-1; i < j; i, j = i+1, j-1 {
		buf[i], buf[j] = buf[j], buf[i]
	}
	return string(buf)
}

// handleChatEvents is the AgentLoopPanel-facing SSE endpoint. It
// taps probeSessions's queue for the requested session id and
// streams translated events to the response. Reuses the queue's
// snapshot+poll pattern so reconnects after a page reload replay
// buffered events and pick up new ones live.
func (T *Servitor) handleChatEvents(w http.ResponseWriter, r *http.Request) {
	user, _, ok := RequireUser(w, r, T.DB)
	if !ok {
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "id required", http.StatusBadRequest)
		return
	}
	// Resolving the caller is not the same as checking the session is theirs,
	// and this handler used to do only the first. What streams below is an
	// appliance investigation: the commands run on someone's box and the
	// output they returned. Every servitor session is tagged at Register, so
	// the framework's own rule is the whole check. 404 rather than 403, so a
	// probe cannot learn that somebody else's session exists.
	if !probeSessions.MayView(user, id) {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	events, _ := probeSessions.SnapshotEvents(id)
	if events == nil {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	sse, err := NewSSEWriter(w)
	if err != nil {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	// First event: tell the client which session it's bound to,
	// matching the AgentLoopPanel protocol. Include the appliance
	// id so the client can auto-set the appliance picker on
	// reconnect (without it the picker stays empty and the
	// terminal can't auto-connect).
	applianceID := ""
	if v, ok := sessionAppliances.Load(id); ok {
		if aid, ok := v.(string); ok {
			applianceID = aid
		}
	}
	sse.Send(map[string]any{
		"kind":         "session",
		"id":           id,
		"appliance_id": applianceID,
	})

	// Helper that emits one probeEvent through the translator and
	// handles the reply→message+message_done two-event special case.
	// Nil return from the translator = "drop silently" (e.g. SSH
	// connection chatter that we don't want surfacing to the user).
	sendEvent := func(ev probeEvent) bool {
		out := chatEventFor(id, ev)
		if out == nil {
			return true
		}
		if finalize, ok := out["_finalize"].(string); ok {
			delete(out, "_finalize")
			if err := sse.Send(out); err != nil {
				return false
			}
			if err := sse.Send(map[string]any{
				"kind": "message_done", "id": finalize,
			}); err != nil {
				return false
			}
			return true
		}
		return sse.Send(out) == nil
	}

	// Every buffered event, then each new one the moment it is appended
	// (LiveSessionMap.Tail, which also keeps the heartbeat). This kept its own
	// copy of a 500ms poll, which sent the chat's streamed text in half-second
	// clumps.
	probeSessions.Tail(r.Context(), sse, id, func(ev probeEvent) error {
		if !sendEvent(ev) {
			return errViewerLeft
		}
		return nil
	})
}

// chatEventFor is one event of session sid as the chat stream sends it.
//
// An approval card names the session and the command it is about, so the
// answer can only land on THAT pending command (see deliverConfirm); the
// bridge's id alone could not say. The settle that answers it is named the
// same way, or a page arriving later draws the card armed again.
func chatEventFor(sid string, ev probeEvent) map[string]any {
	out := translateProbeEvent(ev)
	if out == nil {
		return nil
	}
	if ev.Kind == "confirm" || ev.Kind == "confirm_resolved" || ev.Kind == "confirm_note" {
		if cid, ok := out["id"].(string); ok {
			out["id"] = confirmCardID(sid, ev.Text, cid)
			// Always offers rules worked out for this card (rule_reach.go):
			// each checked for what it lets through, the broadest safe one
			// chosen, one that lets a watched kind through marked.
			if acts, ok := out["actions"].([]map[string]any); ok {
				for _, a := range acts {
					if in, ok := a["input"].(map[string]string); ok && a["value"] == "always" {
						in["choices_url"] = "api/chat/v2/always-options?id=" + url.QueryEscape(out["id"].(string))
					}
				}
			}
		}
	}
	return out
}

// errViewerLeft ends a tail whose viewer's stream can no longer be written.
var errViewerLeft = errors.New("viewer left")
