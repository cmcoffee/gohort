package bridges

// The deployment's messaging settings, on the admin page beside Channel
// Wake Rules: the master switch, the stop-everything button, and who the
// owner is on the messaging account. They were the top of the Bridges page
// (docs/design/bridges-fold.md); the endpoints are the same and stay an
// administrator's.

import (
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
)

func init() {
	RegisterAdminSection(AdminSectionEntry{App: "/bridges", Section: messagingAdminSection()})
}

// messagingAdminSectionTitle places it, by title, in the admin layout.
const messagingAdminSectionTitle = "Messaging"

func messagingAdminSection() ui.Section {
	return ui.Section{
		Title:    messagingAdminSectionTitle,
		Subtitle: "Whether messages come in from the services agents answer in, and go out to them, across the deployment.",
		Detail: "Off, messages that arrive are still recorded, but none reaches an agent and nothing is sent. " +
			"Stop all messaging turns it off at once, for when an agent is answering where it should not; switch it back on here.\n\n" +
			"Each relay, linked service and Teams bot is its owner's, under Extensions > Integrations, and a channel picks the one it answers from in its editor.",
		Body: ui.Stack{Children: []ui.Component{
			ui.ToggleGroup{
				Source:  "/bridges/api/config",
				Toggles: []ui.Toggle{{Field: "enabled", Label: "Messaging on (messages come in, replies go out)"}},
			},
			ui.Button{
				Label:      "Stop all messaging",
				URL:        "/bridges/api/panic",
				Confirm:    "Stop all messaging? Messages that arrive stop reaching agents and nothing is sent until it is switched back on here.",
				Invalidate: []string{"/bridges/api/config"},
				Variant:    "danger",
			},
			// The owner's own messages arrive with no handle; these label them,
			// so they read as the owner in group threads and to the agent.
			ui.FormPanel{
				Source: "/bridges/api/config",
				Method: "PATCH",
				Fields: []ui.FormField{
					{Field: "self_name", Label: "Your name", Type: "text", Placeholder: "e.g. Sam",
						Help: "How your own messages are labeled in group chats."},
					{Field: "self_handle", Label: "Your handle", Type: "text", Placeholder: "e.g. +15551234567",
						Help: "Your own phone number or email: lets an agent message you directly, and is who \"me\" means when you ask it to send something."},
					{Field: "tag_override", Label: "Outbound name tag (global override)", Type: "text", Placeholder: "(agent's own name)",
						Help:   "Optional. A deployment-wide signing name, so all agents present as one identity.",
						Detail: "When set, every agent that signs its outbound messages uses THIS name instead of its own. Leave it blank to let each agent sign with its own name. A per-channel override still wins over this, and whether an agent tags at all is set per-agent in the agent editor."},
				},
			},
		}},
	}
}
