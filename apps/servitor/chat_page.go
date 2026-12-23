// Servitor chat page. AgentLoopPanel scoped to an appliance, a
// chat-sessions list in the left rail, and a reserved terminal pane
// in the bottom-right.
//
// runSession emits probeEvents into a per-session queue; chat_bridge.go
// translates each event into the shape AgentLoopPanel understands.
// App-specific block renderers (intent, plan, draft)
// live in web_assets.go.

package servitor

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

// handleChatPage renders the servitor chat at /servitor/.
func (T *Servitor) handleChatPage(w http.ResponseWriter, r *http.Request) {
	userID, udb, ok := RequireUser(w, r, T.DB)
	if !ok {
		return
	}

	// Load appliances for this user so the picker has options at
	// render time. The select is part of ExtraFields so its value
	// (the appliance id) rides on every send body as `appliance_id`.
	// OptionPairs lets us show the human-readable name while keeping
	// the opaque UUID as the form value.
	applianceOpts := []ui.SelectOption{
		{Value: "", Label: "(select system)"},
	}
	// Client-side id→type map so the page can adapt per-type UI (e.g. hide
	// the terminal pane for repo appliances, which have nothing to attach to).
	applianceTypes := map[string]string{}
	// Bucket by type so the picker renders separated <optgroup> sections in a
	// stable order (SSH Hosts → Local Commands → Repositories → Evidence →
	// Workspaces), rather than one flat mixed list.
	var sshOpts, cmdOpts, repoOpts, bundleOpts, toolsetOpts, remoteOpts, workspaceOpts []ui.SelectOption
	seen := map[string]bool{}
	add := func(a Appliance, sharedByOther bool) {
		if a.ID == "" || seen[a.ID] {
			return
		}
		seen[a.ID] = true
		name := a.Name
		if name == "" {
			name = a.ID
		}
		if sharedByOther {
			name += " (shared)"
		}
		t := a.Type
		if t == "" {
			t = "ssh"
		}
		applianceTypes[a.ID] = t
		// Reached through a peer: grouped by HOW it is reached rather than what
		// it is, because that is the fact an operator needs when picking — the
		// stored type is the far side's, and deliberately indistinguishable
		// from a local one everywhere else.
		if strings.TrimSpace(a.PeerName) != "" {
			remoteOpts = append(remoteOpts, ui.SelectOption{
				Value: a.ID, Label: name + " - via " + a.PeerName, Group: "Remote (on a peer)"})
			return
		}
		switch t {
		case "command":
			cmdOpts = append(cmdOpts, ui.SelectOption{Value: a.ID, Label: name, Group: "Local Commands"})
		case "repo":
			repoOpts = append(repoOpts, ui.SelectOption{Value: a.ID, Label: name, Group: "Repositories"})
		case "bundle":
			bundleOpts = append(bundleOpts, ui.SelectOption{Value: a.ID, Label: name, Group: "Evidence Bundles"})
		case "toolset":
			toolsetOpts = append(toolsetOpts, ui.SelectOption{Value: a.ID, Label: name, Group: "Tool-backed Services"})
		case "workspace":
			workspaceOpts = append(workspaceOpts, ui.SelectOption{Value: a.ID, Label: name, Group: "Workspaces"})
		default:
			sshOpts = append(sshOpts, ui.SelectOption{Value: a.ID, Label: name, Group: "SSH Hosts"})
		}
	}
	// The user's own appliances.
	if udb != nil {
		for _, key := range udb.Keys(applianceTable) {
			var a Appliance
			if udb.Get(applianceTable, key, &a) {
				add(a, false)
			}
		}
	}
	// Shared appliances owned by others — usable by everyone.
	for id, owner := range T.systemsSharedWith(userID) {
		if owner == userID || seen[id] {
			continue
		}
		if ownerUDB := UserDB(T.DB, owner); ownerUDB != nil {
			var a Appliance
			if ownerUDB.Get(applianceTable, id, &a) {
				add(a, true)
			}
		}
	}
	applianceOpts = append(applianceOpts, sshOpts...)
	applianceOpts = append(applianceOpts, cmdOpts...)
	applianceOpts = append(applianceOpts, repoOpts...)
	applianceOpts = append(applianceOpts, bundleOpts...)
	applianceOpts = append(applianceOpts, toolsetOpts...)
	applianceOpts = append(applianceOpts, remoteOpts...)
	applianceOpts = append(applianceOpts, workspaceOpts...)
	typeMapJSON, _ := json.Marshal(applianceTypes)
	applianceTypesScript := "<script>window.servitorApplianceTypes = " + string(typeMapJSON) + ";</script>"

	page := ui.Page{
		Title:     "Servitor",
		ShowTitle: true,
		BackURL:   "/",
		MaxWidth:  "100%",
		// The ⚙ beside the title, where every app keeps what a person sets
		// for themselves. Here that is one thing, the categories of risky
		// command that run without asking, so it opens that dialog straight
		// away. Everything else on the toolbar is about one system.
		Nav: []ui.NavLink{{Label: "Settings: which risky commands run without asking", Icon: "settings", Action: "servitor_permissions"}},
		// ExtraHeadHTML loads servitor's block renderers + CSS for
		// app-specific events (intent, plan, etc.). See web_assets.go.
		// Dictation and reading replies aloud ride in last (dictation.go).
		ExtraHeadHTML: applianceTypesScript + servitorWebAssets + applianceMemoryModalScript + dictationHead(),
		Sections: []ui.Section{
			{
				NoChrome: true,
				Body: ui.AgentLoopPanel{
					// Left rail = chat sessions for the active appliance,
					// auto-created on the first message (see sessions.go).
					// {appliance_id} is substituted from the ExtraFields
					// value below; changing the picker re-fetches the list.
					// SESSION mode (default): clicking a row replays its
					// transcript and binds future sends to that session id;
					// the id rides back as session_id on every send.
					ListURL:       "api/sessions?appliance_id={appliance_id}",
					LoadURL:       "api/sessions/{id}?appliance_id={appliance_id}",
					DeleteURL:     "api/sessions/{id}?appliance_id={appliance_id}",
					TruncateURL:   "api/sessions/{id}?appliance_id={appliance_id}", // Edit on the last question
					MessageScrub:  true,                                            // and a ✕ on every message, as in the other chats
					MessagesField: "messages",
					ListTitle:     "Sessions",
					NewLabel:      "New session",
					// Same chat-app layout orchestrate uses: rail
					// extends full-height on the left, topbar lives
					// in the chat pane, Appliance picker lifts into a
					// top bundle alongside the action buttons.
					ListPosition:         "top",
					ExtraFieldsInSidebar: true,
					IDField:              "id",
					TitleField:           "name",
					DateField:            "updated",

					// SendURL returns JSON {session_id}; runtime then
					// subscribes to EventsURL. This separation buys
					// reconnect resilience — refreshing the page during
					// an in-flight chat picks up the same event stream.
					SendURL:       "api/chat",
					EventsURL:     "api/chat/v2/events",
					CancelURL:     "api/cancel",
					ConfirmURL:    "api/chat/v2/confirm",
					InjectURL:     "api/inject",
					DeepLinkParam: "session",
					EmptyText:     "Pick a system below, then ask anything.",
					Placeholder:   "Ask about this system...",
					Markdown:      true,
					Attachments:   true,
					BulkSelect:    true,
					// Terminal pane — framework provides the slot;
					// xterm.js wiring lives in apps/servitor/web_assets.go
					// where the script tags load from <head>. The
					// {appliance_id} placeholder is filled at connect
					// time from the appliance picker's current value.
					Terminal: &ui.AgentTerminal{
						URL:   "api/terminal?id={appliance_id}",
						Title: "Terminal",
					},
					// Appliance picker rides on every send body as
					// appliance_id. Toolbar actions reference it too
					// (Facts / Rules / Map).
					ExtraFields: []ui.ChatField{
						{
							Name:        "appliance_id",
							Label:       "System",
							Type:        "select",
							OptionPairs: applianceOpts,
						},
					},
					Actions: []ui.ToolbarAction{
						{Label: "New", Title: "Create a new system",
							Method: "client", URL: "servitor_new_appliance"},
						{Label: "Edit", Title: "Edit the active system",
							Method: "client", URL: "servitor_edit_appliance"},
						{Label: "Access", Title: "Which agents may use this system, and the commands they have asked to run on it",
							Method: "client", URL: "servitor_appliance_access"},
						{Label: "Profile", Title: "View the system profile",
							Method: "client", URL: "servitor_open_profile"},
						{Label: "Rules", Title: "Edit the assistant's rules for this system",
							Method: "client", URL: "servitor_open_rules"},
						{Label: "Memory", Title: "Manage this system's agent memory: Saved facts, Reference Memory, and Graph Memory",
							Method: "client", URL: "servitor_appliance_memory"},
						{Label: "Refresh", Title: "Re-map the selected system. Repositories also pull the latest code first.",
							Method: "client", URL: "servitor_run_map", Variant: "primary"},
						// Rarely-used actions collapse into a single "More ▾"
						// overflow menu so the toolbar stays lean.
						{Label: "Map App", Title: "Enumerate a specific command's subcommands and flags",
							Method: "client", URL: "servitor_run_mapapp", Group: "More"},
						{Label: "Permissions", Title: "Choose which categories of risky command run without asking: database writes, file changes, outbound calls, system control, software installs, unrecognized commands. Unchecked categories still prompt before each command. Also lists the commands you answered Always for, to remove.",
							Method: "client", URL: "servitor_permissions", Group: "More"},
						{Label: "Copy session", Title: "Copy the full session as markdown (every user message, every assistant round, every tool call/result) for pasting into a prompt-tuning chat.",
							Method: "client", URL: "copy_session", Group: "More"},
						{Label: "Export knowledge", Title: "Download this system's accumulated knowledge (profile, facts, techniques, logs) as a markdown file (credentials excluded) for handing to Claude to help build or improve a support tool.",
							Method: "client", URL: "servitor_export_knowledge", Group: "More"},
						{Label: "Clear Memory", Title: "Wipe stored profile, facts, knowledge, and notes for this system",
							Method: "client", URL: "servitor_clear_memory", Variant: "danger", Group: "More"},
					},
				},
			},
		},
	}
	page.ServeHTTP(w, r)
}

// handleChatConfirm answers one operator-approval card.
//
// The card's id names the session it was raised in and the command it is
// about (confirmCardID, stamped by the events bridge), so an answer is
// delivered to exactly that pending command and nowhere else. It used to be
// routed by owner alone: with two of one person's sessions waiting, the click
// on one card released whichever command the map visited first, and before
// that, any user's click could release any other user's command. A card that
// does not name its session is refused rather than routed by guesswork.
func (T *Servitor) handleChatConfirm(c *jsonapi.Call, body chatConfirmAnswer) (any, error) {
	allow := body.Value == "allow" || body.Value == "always"
	// Always is Allow that is remembered: this exact command, on this
	// appliance, runs without asking again. Written before the run is let go,
	// so the run's next identical command already finds it.
	var remember func(sid, cmd string)
	if body.Value == "always" {
		// Checked before anything is let go: a rule that no longer covers
		// the command it was made from is refused with the reason, and the
		// card stays live to fix it. Only for a card the caller could answer:
		// to anyone else it is not waiting, the same as every other refusal.
		if rule := strings.TrimSpace(body.Input); rule != "" && answerableBy(c.User, body.ID) {
			if cmd, ok := pendingCommand(body.ID); ok {
				if err := validAllowRule(rule, cmd); err != nil {
					return nil, jsonapi.BadRequest(err.Error())
				}
			}
		}
		remember = func(sid, cmd string) {
			rule := strings.TrimSpace(body.Input)
			if rule == "" || validAllowRule(rule, cmd) != nil {
				rule = cmd
			}
			rememberAlwaysAllow(c.UDB, c.User, sid, rule)
		}
	}

	delivered := deliverConfirmWith(c.User, body.ID, allow, remember)
	if delivered == "" {
		// Say so rather than answering 204. A silent success settles the card
		// as answered while the run stays blocked, which reads as servitor
		// ignoring the click; the runtime's catch re-enables the buttons.
		return nil, jsonapi.Status(http.StatusConflict, "that command is no longer waiting for approval: it may have already been answered, timed out, or the run may have ended")
	}
	Log("[servitor] %s answered confirm on session %s: allow=%v", c.User, delivered, allow)
	return jsonapi.Empty(http.StatusNoContent), nil
}

// chatConfirmAnswer is a confirm card's answer: which card, which button.
type chatConfirmAnswer struct {
	ID    string `json:"id"`
	Value string `json:"value"`
	// Input is the rule an Always answer saves, as the card showed it and
	// the person left or edited it (allow_rules.go).
	Input string `json:"input"`
}

// answerableBy reports whether user could answer the card: it names a session
// of theirs that a person answers.
func answerableBy(user, cardID string) bool {
	sid, _, ok := parseConfirmCardID(cardID)
	if !ok || strings.TrimSpace(user) == "" {
		return false
	}
	val, _ := confirmChans.Load(sid)
	p, ok := val.(pendingConfirm)
	return ok && p.ch != nil && p.interactive && p.owner != "" && p.owner == user
}

// confirmCardSep separates the parts of a card id. Not a character a UUID, a
// hex tag or the bridge's own id uses; a client-chosen session id might, which
// is why the id is parsed from the right.
const confirmCardSep = "~"

// confirmCmdTag is a short, stable fingerprint of the command a card asks about.
func confirmCmdTag(cmd string) string {
	sum := sha256.Sum256([]byte(cmd))
	return hex.EncodeToString(sum[:6])
}

// confirmCardID builds the id an approval card carries: the session, the
// command's fingerprint, and the bridge's own id to keep cards unique.
func confirmCardID(sessionID, cmd, nonce string) string {
	nonce = strings.ReplaceAll(nonce, confirmCardSep, "-")
	return "c" + confirmCardSep + sessionID + confirmCardSep + confirmCmdTag(cmd) + confirmCardSep + nonce
}

// parseConfirmCardID splits a card id into its session and command tag.
func parseConfirmCardID(id string) (sessionID, tag string, ok bool) {
	if !strings.HasPrefix(id, "c"+confirmCardSep) {
		return "", "", false
	}
	rest := strings.TrimPrefix(id, "c"+confirmCardSep)
	k := strings.LastIndex(rest, confirmCardSep) // before the nonce
	if k < 0 {
		return "", "", false
	}
	rest = rest[:k]
	k = strings.LastIndex(rest, confirmCardSep) // before the tag
	if k <= 0 {
		return "", "", false
	}
	return rest[:k], rest[k+1:], true
}

// deliverConfirm hands one operator decision to the command a card is about
// and returns the session id it went to, or "" when it was not delivered.
//
// All of these must hold, and each one is a way an answer used to land in the
// wrong place:
//   - the card names a session (an unbound card is refused, never routed);
//   - that session belongs to user (an empty owner matches nobody);
//   - a person answers it (read-only runs feed their own standing denial);
//   - it is waiting on THIS command right now. A card for a command that
//     already timed out must not release the next one, and a decision sent
//     while nothing waits would sit in the buffered channel and answer
//     whatever the run asked next.
//
// Split out of the handler because this is the whole of the access decision,
// and a plain function of its inputs can be tested without a session cookie.
func deliverConfirm(user, cardID string, allow bool) string {
	return deliverConfirmWith(user, cardID, allow, nil)
}

// pendingCommand is the command a confirm card is about, while it waits.
func pendingCommand(cardID string) (string, bool) {
	sid, tag, ok := parseConfirmCardID(cardID)
	if !ok {
		return "", false
	}
	pending, _ := pendingCmds.Load(sid)
	cmd, ok := pending.(string)
	if !ok || confirmCmdTag(cmd) != tag {
		return "", false
	}
	return cmd, true
}

// rememberAlwaysAllow records an Always answer for sid's appliance. A session
// whose appliance is not known is not remembered: the answer still allows the
// command once, and the next one asks again rather than being trusted
// everywhere.
func rememberAlwaysAllow(udb Database, user, sid, cmd string) {
	v, ok := sessionAppliances.Load(sid)
	appliance, _ := v.(string)
	if udb == nil || !ok || appliance == "" {
		Log("[servitor] %s answered Always on session %s, but its appliance is not known: allowed once, not remembered", user, sid)
		return
	}
	udb.Set(alwaysAllowTable, alwaysAllowKey(appliance, cmd), true)
	Log("[servitor] %s set always-allow on %s for: %s", user, appliance, cmd)
}

// deliverConfirmWith is deliverConfirm that, for an answer it delivers, first
// tells remember (when set) which session and command were answered.
func deliverConfirmWith(user, cardID string, allow bool, remember func(sid, cmd string)) string {
	if strings.TrimSpace(user) == "" {
		return ""
	}
	sid, tag, ok := parseConfirmCardID(cardID)
	if !ok {
		return ""
	}
	val, ok := confirmChans.Load(sid)
	if !ok {
		return ""
	}
	p, ok := val.(pendingConfirm)
	if !ok || p.ch == nil || !p.interactive || p.owner == "" || p.owner != user {
		return ""
	}
	pending, _ := pendingCmds.Load(sid)
	cmd, ok := pending.(string)
	if !ok || confirmCmdTag(cmd) != tag {
		return ""
	}
	if allow && remember != nil && len(p.ch) < cap(p.ch) {
		remember(sid, cmd)
	}
	select {
	case p.ch <- allow:
		return sid
	default:
		return "" // an answer is already queued for it
	}
}

// handleProfile returns the saved system profile for an appliance
// (a markdown blob produced by the most recent Map run). Used by
// the Profile toolbar action.
func (T *Servitor) handleProfile(c *jsonapi.Call) (any, error) {
	id := c.R.URL.Query().Get("appliance_id")
	if id == "" {
		return nil, jsonapi.BadRequest("appliance_id required")
	}
	a, _, _, found := T.resolveAppliance(c.User, c.UDB, id)
	if !found {
		return nil, jsonapi.NotFound("system not found")
	}
	return map[string]any{
		"name":    a.Name,
		"profile": a.Profile,
		"scanned": a.Scanned,
	}, nil
}
