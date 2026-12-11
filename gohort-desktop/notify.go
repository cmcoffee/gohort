package main

import (
	"encoding/json"
	"net/http"
	"strings"
)

// NOTIFY_PATH is the page's Notification API. WebKit in an app has none, so
// the shim (popup_shim.js) supplies window.Notification and posts here, one
// action per request:
//
//	{"action":"status"}                          where the system stands
//	{"action":"ask"}                             ask the person (once, by the system)
//	{"action":"send","title":..,"body":..,"tag":..}
//
// Every answer carries "permission" as the page's Notification.permission
// reads it: "default", "granted", "denied", or "unsupported" where the
// platform has no notifications for this app (notify_other.go).
const NOTIFY_PATH = "/__desktop/notify"

// What a page may put in a notification: a line and a few, as the system
// shows them. Longer is cut, not refused.
const (
	notifyTitleMax = 200
	notifyBodyMax  = 1000
	notifyTagMax   = 200
)

func (gp *gohort_proxy) handle_notify_post(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var req struct {
		Action string `json:"action"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		Tag    string `json:"tag"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "bad request: " + err.Error()})
		return
	}
	switch req.Action {
	case "status":
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "permission": notifyPermission()})
	case "ask":
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "permission": notifyAsk()})
	case "send":
		// The page checks too, but a page is not what decides: nothing is
		// shown unless the person allowed it.
		perm := notifyPermission()
		if perm != "granted" {
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "permission": perm, "error": "notifications are not allowed"})
			return
		}
		title := notifyClip(req.Title, notifyTitleMax)
		if title == "" {
			title = "Gohort"
		}
		if err := notifySend(title, notifyClip(req.Body, notifyBodyMax), notifyClip(req.Tag, notifyTagMax)); err != nil {
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "permission": perm, "error": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "permission": perm})
	default:
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "unknown action"})
	}
}

// notifyClip trims s and cuts it to at most max bytes on a rune boundary,
// marking the cut with three dots. A NUL would end the string early on the
// way to the system, so none are kept.
func notifyClip(s string, max int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\x00", ""))
	if len(s) <= max {
		return s
	}
	cut := max - 3
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// utf8RuneStart reports whether b begins a UTF-8 sequence.
func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }
