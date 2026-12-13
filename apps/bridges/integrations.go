package bridges

// The message relays, Teams bots and linked services a person adds, listed
// and added under Extensions > Integrations with everything else they
// connect. Each messaging row has a Chats action: that source's chats and
// which channel answers each (docs/design/bridges-fold.md).

import (
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/governance"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/sections"
	"github.com/cmcoffee/gohort/core/ui"
)

// registerIntegrations registers this app's kinds, for the people who may
// use it.
func (T *Bridges) registerIntegrations(prefix string) {
	allowed := func(r *http.Request, _ string) bool { return UserHasAppAccess(r, prefix) }
	sections.RegisterIntegrationKind(sections.IntegrationKind{
		Name:    "relay",
		Label:   "Message relay",
		Order:   30,
		Blurb:   "A device or server that brings in messages from a service such as iMessage, and sends the replies.",
		Help:    relayHelp,
		Allowed: allowed,
		Fields:  relayFields,
		Add:     jsonapi.Post(T.DB, T.handleRelayAdd, jsonapi.MaxBody(1<<12)),
		List:    jsonapi.Get(T.DB, T.handleBridgeList),
		Actions: relayRowActions(),
		Row: func(rec map[string]any) sections.IntegrationRow {
			row := sections.IntegrationRow{Key: recStr(rec, "id"), Title: recStr(rec, "name"),
				Detail: joinParts(recStr(rec, "service"), recStr(rec, "seen"), "routes "+recStr(rec, "reach"))}
			switch recStr(rec, "state") {
			case "off":
				row.Status = sections.StatusOff
			case "stale":
				row.Status = sections.StatusTrouble
			}
			return row
		},
	})
	sections.RegisterIntegrationKind(sections.IntegrationKind{
		Name:    "teams_bot",
		Label:   "Teams bot",
		Order:   40,
		Blurb:   "A Microsoft Teams bot of your own, which answers in Teams with your agents under its own name.",
		Help:    teamsBotHelp,
		Allowed: allowed,
		CanAdd:  func(user string) (bool, string) { return governance.Offer(governance.TeamsBots, user) },
		Fields:  func(string) []ui.FormField { return teamsBotFields(true) },
		Add:     jsonapi.Post(T.DB, T.handleTeamsBotSave, jsonapi.MaxBody(1<<14)),
		List:    jsonapi.Get(T.DB, T.handleTeamsBots),
		Actions: teamsBotRowActions(),
		Row: func(rec map[string]any) sections.IntegrationRow {
			row := sections.IntegrationRow{Key: recStr(rec, "service"), Title: recStr(rec, "name"),
				Detail: joinParts("channel "+recStr(rec, "service"), recStr(rec, "endpoint"), "last call "+recStr(rec, "last_call"))}
			status := recStr(rec, "status")
			switch {
			case strings.HasPrefix(status, "waiting"):
				row.Status = sections.StatusWaiting
			case strings.HasPrefix(status, "switched off"):
				row.Status = sections.StatusOff
			case recBool(rec, "trouble"):
				row.Status = sections.StatusTrouble
			}
			return row
		},
	})
	sections.RegisterIntegrationKind(sections.IntegrationKind{
		Name:    "link",
		Label:   "Linked service",
		Order:   50,
		Blurb:   "A messaging service such as Slack or Discord, reached through a connector that fetches and sends its messages.",
		Help:    linkHelp,
		Allowed: allowed,
		Fields:  func(string) []ui.FormField { return linkFields() },
		Add:     jsonapi.Post(T.DB, T.handleLinkSave, jsonapi.MaxBody(1<<14)),
		List:    jsonapi.Get(T.DB, T.handleLinks),
		Actions: linkRowActions(),
		Row: func(rec map[string]any) sections.IntegrationRow {
			row := sections.IntegrationRow{Key: recStr(rec, "service"), Title: recStr(rec, "service"),
				Detail: joinParts("through "+recStr(rec, "connector"), "chats "+recStr(rec, "chats"), "every "+recStr(rec, "every"), "last poll "+recStr(rec, "last"))}
			if recBool(rec, "trouble") {
				row.Status = sections.StatusTrouble
			}
			return row
		},
	})
}

// linkHelp is how to set one up.
const linkHelp = "How to set one up: an administrator adds the service's connector from its template (Slack messages, Discord messages) with its token. " +
	"Link it here under a service name, with the chats to read where the service fetches one at a time. " +
	"Then pick it as a channel's Source, in the channel's editor on its agent, and its agent answers there.\n\n" +
	"gohort asks the service for new messages on each poll, as you, so a connector limited to named users is linked only by one of them. " +
	"The first poll of each chat passes over what is already there. A reply that cannot be sent is kept and tried again on the next poll. " +
	"One link a service: a service another bridge already carries for you cannot be linked too."

// linkFields are the form a service is linked with.
func linkFields() []ui.FormField {
	return []ui.FormField{
		{Field: "connector", Label: "Connector", Type: "select", Required: true, OptionsSource: "/bridges/api/links?options=connectors",
			Help: "A connector that both fetches and sends messages, which you may use."},
		{Field: "service", Label: "Service name", Required: true, Placeholder: "e.g. slack",
			Help: "What channels bind to. Use slack or discord for those services."},
		{Field: "chats", Label: "Chats", Type: "tags", Placeholder: "e.g. C0123456789",
			Help: "The conversations to read, one each. Slack needs them (its channel ids); Discord reads the channel its connector is set to when blank."},
		{Field: "interval_secs", Label: "Poll every (seconds)", Type: "number", Min: linkMinSecs, Placeholder: "30"},
	}
}

// linkRowActions are a link's actions on its row.
func linkRowActions() []ui.RowAction {
	return []ui.RowAction{
		chatsAction("service"),
		{Type: "button", Label: "Unlink", Method: "DELETE", PostTo: "/bridges/api/links?service={service}", Variant: "danger",
			Confirm: "Unlink this service? Its messages stop coming in, and replies waiting to go out stay queued.", Compact: true},
	}
}

// relayHelp is how to set one up.
const relayHelp = "The gohort desktop app adds its own relay the first time it connects, so there is nothing to add here for iMessage. " +
	"Add one for a server-side connector: it gets a key, shown once, that goes in the connector's config. " +
	"Then pick the relay's service as a channel's Source, in the channel's editor on its agent.\n\n" +
	"Switching a relay off pauses just that relay. Revoking its key stops its connector signing in."

// relayFields is the form a relay is added with. A key for a messaging
// service drains the deployment's outgoing messages for it, so only an
// administrator names one; anyone else's is a general connector key.
func relayFields(user string) []ui.FormField {
	fields := []ui.FormField{
		{Field: "name", Label: "Name", Required: true, Placeholder: "e.g. Office relay",
			Help: "How it is listed, and named in its log."},
	}
	if UserIsAdmin(user) {
		fields = append(fields, ui.FormField{Field: "service", Label: "Service", Placeholder: "e.g. telegram",
			Help: "The service it carries, which channels pick as their Source. Blank makes a general connector key."})
	}
	return fields
}

// handleRelayAdd mints a relay's key, as Connector keys did, and hands it
// back to be shown once: it is stored hashed and cannot be shown again.
func (T *Bridges) handleRelayAdd(c *jsonapi.Call, req *keyMintReq) (any, error) {
	out, err := T.handleKeyMint(c, req)
	if err != nil {
		return nil, err
	}
	k := out.(BridgeKey)
	return map[string]any{
		"id": k.ID, "name": k.Name, "service": k.Service,
		"message": "Added " + firstNonEmpty(k.Name, "the relay") + ".",
		"show_once": map[string]string{
			"title": "Key for " + firstNonEmpty(k.Name, "the relay"),
			"value": k.Key,
			"note":  "Copy it now: this is the only time it is shown. It goes in the connector's config. If it is lost, revoke it and add the relay again.",
		},
	}, nil
}

// relayRowActions are a relay's actions on its row: its switch, its chats,
// its connector's log, and revoking its key.
func relayRowActions() []ui.RowAction {
	return []ui.RowAction{
		{Type: "toggle", Field: "enabled", Method: "PATCH", PostTo: "/bridges/api/keys/{id}", Leading: true},
		chatsAction("service_id"),
		ui.Expand("Relay log", ui.Table{
			Source:        "/bridges/api/relay-tail?id={id}",
			RowKey:        "id",
			AutoRefreshMS: 5000,
			Columns: []ui.Col{
				{Field: "at", Label: "When", Mute: true},
				{Field: "line", Label: "Line", Flex: 4},
			},
			EmptyText: "Nothing from this connector yet. The iMessage relay sends what it logs on each poll, newest first here; the last few hundred lines are kept until the server restarts.",
		}),
		{Type: "button", Label: "Revoke", Method: "DELETE", PostTo: "/bridges/api/keys/{id}", Variant: "danger",
			Confirm: "Revoke this relay's key? Its connector stops signing in.", Compact: true},
	}
}

// chatsAction opens a source's chats: each with the channel that answers
// it, its messages and participants, renaming and removing. Which channel
// answers a chat is set in that channel's editor, by its Chat.
func chatsAction(serviceField string) ui.RowAction {
	return ui.ModalAction("Chats", ui.Table{
		Source: "/bridges/api/conversations?service={" + serviceField + "}",
		RowKey: "chat_id",
		Cards:  "list",
		Columns: []ui.Col{
			{Field: "name", Label: "Chat"},
			{Field: "link", Label: "Answered", Type: "badge", Badges: []ui.BadgeMapping{
				{Value: "linked", Label: "Answered", Color: "success"},
				{Value: "paused", Label: "Replies off", Color: "warning"},
				{Value: "unlinked", Label: "Not answered", Color: "mute"},
			}},
			{Field: "answer", Label: "Who answers", Card: "sub"},
			{Field: "last_at", Label: "Last message", Format: "reltime", Card: "field"},
		},
		RowActions: []ui.RowAction{
			ui.Expand("Messages", ui.HistoryPanel{
				Source:    "/bridges/api/messages/{chat_id}",
				Header:    "Recent messages",
				EmptyText: "No messages yet.",
			}),
			ui.Expand("Participants", ui.MemberEditor{
				Source:            "/bridges/api/conv-info/{chat_id}",
				PostTo:            "/bridges/api/conversation/{chat_id}",
				Method:            "PATCH",
				Field:             "members",
				AliasHandlesField: "alias_handles",
				EmptyText:         "No members yet. Add one: handle is the phone/email; aliases are the same person's other handles.",
			}),
			ui.Expand("Rename", ui.FormPanel{
				Source:      "/bridges/api/conv-info/{chat_id}",
				PostURL:     "/bridges/api/conversation/{chat_id}",
				Method:      "PATCH",
				SubmitLabel: "Rename",
				Fields:      []ui.FormField{{Field: "display_name", Label: "Name", Type: "text", Placeholder: "Family chat"}},
			}),
			{Type: "button", Label: "Remove", Method: "DELETE", PostTo: "/bridges/api/conversation/{chat_id}", Variant: "danger",
				Confirm: "Remove this chat and its messages? A channel bound to it stops hearing from it.", Compact: true},
		},
		EmptyText: "No chats on this source yet. A chat appears once someone messages you on it, or when a channel's Chat names one.",
	})
}

func recStr(rec map[string]any, f string) string {
	s, _ := rec[f].(string)
	return strings.TrimSpace(s)
}

func recBool(rec map[string]any, f string) bool {
	b, _ := rec[f].(bool)
	return b
}

// joinParts joins the parts with "; ".
func joinParts(parts ...string) string { return strings.Join(parts, "; ") }
