package admin

import (
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
)

// signInTunables are the Tuning tab's knobs that are about signing in. They
// show on Sign-in as well, the way an app's knobs show on its own page as well
// as on Tuning: both forms write the same keys through PATCH, so neither can
// put back what the other changed.
var signInTunables = []string{"tune_reset_token_expiry", "tune_account_key_lifetime", "tune_activity_retention_days"}

// systemSections is the system part of the admin page: System Status, Site, Sign-in, Channel Wake Rules, Add account, Users, Teams, Feature Access, Default Apps.
func (a *AdminApp) systemSections() []ui.Section {
	secs := []ui.Section{
		{
			Title:    "System Status",
			Subtitle: "Live readiness summary. Refreshes every 10 seconds.",
			Body: ui.DisplayPanel{
				Source:        "api/status",
				AutoRefreshMS: 10000,
				Pairs: []ui.DisplayPair{
					{Label: "TLS enabled", Field: "tls_enabled"},
					{Label: "TLS self-signed", Field: "tls_self_signed"},
					// Says what it measures: true once any account exists,
					// and with none every page opens without signing in.
					{Label: "Sign-in required", Field: "auth_enabled"},
					{Label: "User count", Field: "user_count"},
					// Agent turns, runs and queued jobs going now, the top
					// bar's live list; not who is signed in. "Active
					// sessions" read as signed-in people, so 0 looked wrong.
					{Label: "Running now", Field: "active_sessions"},
					{Label: "Public signup", Field: "allow_signup"},
					{Label: "Admin pages reachable from", Field: "admin_addresses", StatusField: "admin_addresses_status"},
					{Label: "Features open to everyone", Field: "features_open", StatusField: "features_open_status"},
					// What is confining LLM-issued shell commands on this
					// host. Sits in System Status rather than behind a
					// tools page because when it reads "none" it applies
					// to every tool at once.
					{Label: "Background work", Field: "background_work", StatusField: "background_status"},
					// What answers the checks' quick decisions, and a setup
					// that leaves it unused (the retired Offload model
					// still chosen), seen without opening Models.
					{Label: "System One", Field: "system_one", StatusField: "system_one_status"},
					{Label: "Shell sandbox", Field: "sandbox_backend", StatusField: "sandbox_status"},
					{Label: "Script Python", Field: "script_python", StatusField: "script_python_status"},
					{Label: "Shell tools confined", Field: "sandbox_confined", StatusField: "sandbox_status"},
					{Label: "Sandbox required (fail closed)", Field: "sandbox_required"},
					// The row an operator on an unconfined host actually
					// needs: not "are we confined" (no) but "is anything
					// running" (also no). Reading only the row above, the
					// natural conclusion is the dangerous one.
					{Label: "Shell tools refused (no sandbox)", Field: "sandbox_refusing", StatusField: "sandbox_status"},
					{Label: "Unsandboxed bypass (off / admin / on)", Field: "sandbox_bypass"},
					// Reach and consumption are different questions, and
					// the rows above answer only the first.
					{Label: "Resource limits per command", Field: "sandbox_limits"},
					{Label: "Sandbox note", Field: "sandbox_advice"},
					{Label: "Unconfined commands reach", Field: "sandbox_exposure"},
				},
			},
		},
		{
			Title:    "Site",
			Subtitle: "What this deployment is called, how it looks, and where it is. Saved automatically as you edit.",
			Body: ui.FormPanel{
				Assist: true,
				Source: "api/settings",
				Method: settingsSaveMethod,
				Fields: []ui.FormField{
					{Field: "service_name", Label: "Service name", Type: "text",
						Placeholder: "Gohort", Help: "Shown in the page title, the email From: line, and as this app's name when gohort signs in to an outside service (an MCP server's consent page). A service already connected keeps the name it was given until it is added again."},
					{Field: "site_name", Label: "Site name", Type: "text",
						Placeholder: "e.g. SnugLab", Help: "Shown in exported-document footers."},
					{Field: "doc_brand", Label: "Document brand", Type: "text",
						Placeholder: "e.g. SnugLab Research",
						Help:        "Header label on exported documents (guide PDF/HTML) and the PDF branding line. Falls back to the site name."},
					// The page reloads into the new theme once it saves: every
					// page draws its theme at render, so asking the person to
					// reload was a step the form could take for them.
					{Field: "ui_theme", Label: "Theme", Type: "select",
						Options:        themePickerOptions(),
						ReloadOnChange: true,
						Help:           "Platform-wide UI theme. The page reloads in it when you pick one."},
					{Field: "ui_style", Label: "Style", Type: "select",
						Options:        ui.StyleOptions(),
						ReloadOnChange: true,
						Help:           "The shape of the UI in any theme: Modern or Retro. The page reloads in it when you pick one."},
					{Field: "people_choose_look", Label: "People may choose their own theme", Type: "toggle",
						Help:   "On, each person may pick their own theme and style on their Account page; the two above are the default for anyone who has not.",
						Detail: "Off, everyone sees the theme and style above. What people chose is kept, and comes back when this is switched on again. The sign-in page always uses the default."},
					{Field: "external_url", Label: "External URL", Type: "text",
						Placeholder: "https://gohort.example.com",
						Help:        "This site's public address, with https://. Links in emails, and the address given to services that post here (a Teams bot's messaging endpoint, a webhook) are built from it.",
						Detail:      "Blank, they use the address the page was opened at, which is wrong when that is 127.0.0.1 or a name only your network knows: a bot or webhook then says so instead of showing an address that cannot work. A site with no public address can be reached through a peer instead (Peers, Relay).\n\nSign-ins (OAuth) are sent back to it too. Blank, the first sign-in to an administrator's MCP server is an administrator's, since the address it is registered at would otherwise come from whoever connected first."},
					{Field: "timezone", Label: "Timezone", Type: "select",
						Options: TimezoneSelectOptions("System default (host zone)"),
						Help:    "Deployment timezone for day boundaries, schedules, and displayed times.",
						Detail:  "Day boundaries are what cost and usage roll up on. Blank uses the host zone. Applies on restart."},
					// Kept here, not moved beside Mail's own From Address: set,
					// it overrides that one (core/notify.go), and a field that
					// overrides another is the one that has to stay in sight.
					{Field: "notify_from", Label: "Notification From", Type: "text",
						Placeholder: "noreply@example.com",
						Help:        "When set, notification emails come from this address instead of Mail's From Address."},
				},
			},
		},
		// Where it listens and who may reach it, under what it is called.
		webServerSection(),
		{
			Title:    "Sign-In",
			Subtitle: "Who may sign up, how long a sign-in lasts, and what locks an account out. Saved automatically as you edit.",
			Body: ui.FormPanel{
				Assist: true,
				Source: "api/settings",
				Method: settingsSaveMethod,
				Fields: append([]ui.FormField{
					{Field: "allow_signup", Label: "Allow public signup", Type: "toggle",
						Help: "When off, only existing accounts can sign in. Approvals can still happen via the user list."},
					{Field: "session_days", Label: "Session idle lifetime (days)", Type: "number",
						Min: 1, Max: 90, Help: "Default 7. How long a session survives WITHOUT use.",
						Detail: "It renews while someone is actively working, so this is the idle timeout, not a countdown from login."},
					{Field: "session_absolute_days", Label: "Session maximum age (days)", Type: "number",
						Min: 0, Max: 3650, Help: "Default 90. The ceiling renewal cannot cross, counted from login.",
						Detail: "This is what still forces a fresh sign-in eventually, and what bounds a stolen session cookie. 0 removes the ceiling, so a session in continuous use never expires."},
					{Field: "max_login_attempts", Label: "Max login attempts", Type: "number",
						Min: 1, Max: 100, Help: "Default 5. Failed attempts at one account from one address before that account is locked from there.",
						Detail: "Two looser limits, four times this, stop one address guessing many accounts and many addresses guessing one account. A browser or address the account has signed in from before passes those two, so a guess at someone's account never locks the person out, and one person's mistakes never lock out everyone behind the same office address."},
					{Field: "lockout_minutes", Label: "Lockout duration (minutes)", Type: "number",
						Min: 1, Max: 1440, Help: "Default 15."},
					{Field: "password_min_length", Label: "Minimum password length", Type: "number",
						Min: 8, Max: 128, Help: "Default 8, and never lower. The fewest characters a new password may have.",
						Detail: "Checked wherever a password is set: sign-up, a reset link, changing your own, an admin setting one, and gohort --setup. A password already set keeps working until it is next changed."},
					{Field: "password_require_special", Label: "Require a special character", Type: "toggle",
						Help: "Default on. A new password needs a character that is not a letter, digit or space, such as ! or -."},
					{Field: "api_key_allow_query", Label: "Accept the deployment API key in the URL", Type: "toggle",
						Help:   "Off, the recommended setting, accepts the key only as the X-Gohort-Key header.",
						Detail: "A credential in a URL reaches browser history, Referer headers on any outbound link, and the log of every proxy in between, and the key is a blanket authentication bypass.\n\nTurn this on only while an integration that cannot send a header is being moved, and expect a refused call to say exactly this."},
				}, tunableFieldsFor(signInTunables...)...),
			},
		},
		{
			Title:    "Channel Wake Rules",
			Subtitle: "When an inbound message wakes a channel's agent: the rules every channel is checked against, and the rules a new channel starts with.",
			Detail:   "Rules are OR'd: a message matching ANY rule wakes the agent. Master rules are added to every channel's own rules on every message; with none, no deployment rule applies. Default rules are copied onto a channel once, when it is created, and from then on they are that channel's own, edited in the channel rail.",
			Body: ui.FormPanel{
				Source: "api/settings",
				Method: settingsSaveMethod,
				Fields: []ui.FormField{
					{Field: "channel_wake_rules", Label: "Master rules", Type: "rules",
						Placeholder: "when an agent should answer a message here...",
						Help:        "A cheap worker-LLM check runs these on each inbound.",
						Detail:      "Follow-ups to the agent's own last message bypass the rules. Owner messages are evaluated like anyone else's unless a rule says otherwise."},
					{Field: "channel_default_wake_rules", Label: "Default rules for new channels", Type: "rules",
						Placeholder: "when a new channel's agent should answer...",
						Help:        "Copied onto each new channel; existing channels keep the rules they have.",
						Detail:      "A channel added from the rail opens with these filled in, to keep, edit or clear before saving. A chat connected through Bridges to a channel with no rules, and a thread an agent opens itself, start with them too.\n\nClear them all to go back to the built-in rules: wake when the agent is named, or when a message answers or follows up on something said to it; otherwise stay silent."},
				},
			},
		},
		{
			Title:    "Users",
			Subtitle: "Add people, approve pending signups, manage access, sign someone out everywhere, or delete accounts.",
			Detail:   "Add user invites someone by email (they open a link and set their own password) or sets a password for them now. Granting or revoking admin is here too, and Reset password on a row sets a new one or sends a reset link. Deleting revokes every credential the account holds: sessions, access tokens, desktop and bridge keys, connected accounts. Pending users see a placeholder page until approved.",
			Body: ui.Stack{Children: []ui.Component{ui.ModalButton{
				Label: "Add user", Title: "Add User", Variant: "primary",
				Subtitle: "Invite them by email, or set a password for them now.",
				Body:     ui.Card{HTML: userAdminHTML},
			}, ui.Table{
				Source: "api/users",
				RowKey: "username",
				Columns: []ui.Col{
					// The name they go by, beside the username: two people may
					// pick one name, and the username is who they are.
					{Field: "display_name", Label: "Name", Flex: 1},
					{Field: "username", Label: "Username", Flex: 1, Mute: true},
				},
				RowActions: []ui.RowAction{
					// Admin toggle — partial PUT with {admin: bool}.
					// Label clarifies what the switch controls
					// (without it, the lone switch in the row was
					// ambiguous — users couldn't tell if it was
					// "user enabled" or "admin role").
					{
						Type:   "toggle",
						Field:  "admin",
						Label:  "Admin",
						PostTo: "api/users/{username}",
						Method: "PUT",
					},
					// Reset password — per-row modal (set a new one, or send a
					// reset link). "client" so the modal can show the returned
					// link for manual copy when mail isn't configured.
					{Type: "button", Label: "Reset password", Method: "client",
						PostTo: "admin_reset_password", Compact: true, HideIf: "pending"},
					// Approve / reject — visible only while the user is pending.
					{Type: "button", Label: "Approve", PostTo: "api/users/{username}/approve",
						Method: "POST", OnlyIf: "pending"},
					{Type: "button", Label: "Reject", PostTo: "api/users/{username}/reject",
						Method: "POST", OnlyIf: "pending", Variant: "danger"},
					// Apps access via chip picker. RecordSource hits the
					// per-user GET we just added so the picker shows the
					// user's actual current apps (not the global list).
					//
					// "App access" and not "Apps": the bare noun had come to
					// mean two things, this one (which apps a PERSON may
					// open) and the operator controls ON an app, which live
					// on their own tab. Inside a user's row the qualifier
					// costs nothing and the noun was the ambiguous half.
					// Their name: a PATCH of that one field, so an older copy of
					// the record in this form cannot undo an Admin switch.
					func() ui.RowAction {
						a := ui.Expand("Name", ui.FormPanel{
							Source:  "api/users/{username}",
							PostURL: "api/users/{username}",
							Method:  "PATCH",
							Fields: []ui.FormField{
								{Field: "display_name", Label: "Name", Type: "text",
									Help: "What gohort calls them; others see it beside their username. Optional. Saved as you leave the field."},
							},
						})
						a.Compact = true
						return a
					}(),
					func() ui.RowAction {
						a := ui.Expand("App access", ui.ChipPicker{
							OptionsSource: "api/apps",
							RecordSource:  "api/users/{username}",
							Field:         "apps",
							PostTo:        "api/users/{username}/apps",
							Method:        "PUT",
							NameField:     "path", // value stored in user.apps[]
							LabelField:    "name", // friendly label rendered on the chip
						})
						a.Compact = true
						return a
					}(),
					// Teams: which teams this person is on. Value stored is
					// the team's group ID; access resolves it to its apps at
					// check time. Sits alongside App access: a user's access
					// is the union of both. Called Teams on screen, the
					// section below too, because a team is also who its
					// members share with; storage keeps the group names.
					func() ui.RowAction {
						a := ui.Expand("Teams", ui.ChipPicker{
							OptionsSource: "api/app-groups",
							RecordSource:  "api/users/{username}",
							Field:         "groups",
							PostTo:        "api/users/{username}/groups",
							Method:        "PUT",
							NameField:     "id",   // value stored in user.groups[]
							LabelField:    "name", // friendly label rendered on the chip
						})
						a.Compact = true
						return a
					}(),
					// Sign out everywhere — ends every live session without
					// touching the account. The answer to a lost laptop, which
					// previously had none: a session only ended when the person
					// holding it clicked Log out, and sliding renewal means one
					// in use keeps pushing its own expiry out.
					{Type: "button", Label: "Sign out everywhere", Method: "POST",
						PostTo:  "api/users/{username}/revoke-sessions",
						Confirm: "Sign this user out of every browser? They keep their account and can log back in.",
						Compact: true, HideIf: "pending"},
					// Delete asks first what happens to what they own: moved to
					// someone, or deleted (delete_user.go).
					{Type: "button", Label: "Delete", Method: "client", PostTo: "admin_delete_user",
						Variant: "danger"},
				},
				EmptyText: "No users yet.",
			}}},
		},
		{
			Title:    "External Contacts",
			Subtitle: "Everyone a user's agents have served as external contacts, through Teams or an External contacts key, across every owner.",
			Detail:   "They have no account, so they never appear above. Each runs in a store of their own. Their owner looks after them on the agent's Access page; this is the same list for every owner, for when one is gone or a request to be forgotten reaches you. Delete removes the person from every agent of that owner's they reached.",
			Body:     outsidePeopleAdminTable(),
		},
		{
			Title:    "Teams",
			Subtitle: "Name a team, give it apps, and put people on it with the Teams button on their row above.",
			Detail:   "For example \"Writers\" or \"Ops\". A team's apps are resolved when a member opens one, so editing a team re-provisions everyone on it at once. Sharing says how far members may share what they own: with people only, also with their own teams, or with any team.\n\nSimple dashboard gives members a dashboard of their agents and their apps under two plain headings, in the order set under Dashboard order. It changes the layout only, not what anyone can open. A member gets it only when every team they are on has it, and an administrator never does.",
			Body: ui.Stack{
				Children: []ui.Component{
					// A new team, from a dialog as the other lists make
					// theirs: its name and a note. Its row's Edit below gives
					// it apps, sharing and the rest.
					ui.ModalButton{Label: "＋ New team", Variant: "primary", Align: "left", Title: "New Team",
						Subtitle: "Name it here, then use Edit on its row to give it apps.",
						Body: ui.FormPanel{
							PostURL:     "api/app-groups",
							Method:      "POST",
							SubmitLabel: "Create team",
							Fields: []ui.FormField{
								{Field: "name", Type: "text", Label: "Name", Placeholder: "e.g. Writers", Required: true},
								{Field: "description", Type: "text", Label: "Description", Placeholder: "Optional note"},
							},
							Invalidate: []string{"api/app-groups"},
						}},
					// Existing teams: per-row editor (name/description + the
					// apps chip picker) and delete.
					ui.Table{
						Source: "api/app-groups",
						RowKey: "id",
						Columns: []ui.Col{
							{Field: "name", Flex: 1},
							{Field: "description", Flex: 2, Mute: true},
						},
						RowActions: []ui.RowAction{
							ui.Expand("Edit", ui.Stack{
								Children: []ui.Component{
									ui.FormPanel{
										Source:  "api/app-groups/{id}",
										PostURL: "api/app-groups",
										Method:  "POST",
										Fields: []ui.FormField{
											{Field: "name", Type: "text", Label: "Name"},
											{Field: "description", Type: "text", Label: "Description"},
											{Field: "sharing", Type: "select", Label: "Sharing",
												Options: []ui.SelectOption{
													{Value: "individuals", Label: "Individuals", Help: "Members share what they own with people by name only."},
													{Value: "team", Label: "Share among team members", Help: "Members may also share with this team, and with other teams they are on that allow it."},
													{Value: "anyone", Label: "Share with anyone", Help: "Members may share with people and with any team, including teams they are not on."},
												},
												Help:   "How far members may share what they own (apps, agents, skills, collections, tools), with no request to you.",
												Detail: "Share among team members is for people who work together. Keep a broad bundle such as everyone on Individuals: sharing with a team most people are on is close to sharing with everyone, which stays your call.\n\nShare with anyone is for a team that looks after others, such as maintainers who share into a restricted team they are not on. Anyone on such a team can share with every team, so keep it to people you trust with that.\n\nSomeone on several teams may share as far as the widest of them. Administrators may always share with any team. Sharing with every signed-in user still needs your approval either way. A share to a team stops the moment its owner no longer may share with it. Members need My Apps among the team's apps to open an app shared with them."},
											{Field: "simple_dashboard", Type: "toggle", Label: "Simple dashboard",
												Help:   "Members see their agents and their apps under two plain headings, in the order below, instead of the sectioned dashboard.",
												Detail: "Layout only: what they can open is still up to their grants. A member gets it only when every team they are on has it, so someone also on a team without it keeps the full dashboard. Administrators always keep the full dashboard."},
										},
									},
									// The order the team's cards start in on members'
									// dashboards. Its own list and endpoint: the form
									// above posts the whole record, and would put back
									// a stale order.
									ui.Card{HTML: "<strong>Dashboard order</strong><br>Drag to set where the team's cards start on members' dashboards. A member who arranged their own keeps theirs. Switch on <em>In a panel</em> for a card that should open beside the dashboard rather than in place of it."},
									ui.Table{
										Source:     "/api/dashboard/team-order?team={id}",
										RowKey:     "path",
										ReorderURL: "/api/dashboard/team-order?team={id}",
										Columns: []ui.Col{
											{Field: "name", Flex: 2},
											{Field: "kind", Flex: 0, Mute: true},
											{Field: "how", Flex: 2, Mute: true},
										},
										RowActions: []ui.RowAction{
											{Type: "toggle", Field: "panel", Label: "In a panel", PostTo: "/api/dashboard/team-panel?team={id}&path={path}"},
										},
										EmptyText: "The team puts nothing on members' dashboards yet: give it apps below, or have members share agents and apps with it.",
									},
									// Which apps this team grants.
									ui.ChipPicker{
										OptionsSource: "api/apps",
										RecordSource:  "api/app-groups/{id}",
										Field:         "apps",
										PostTo:        "api/app-groups",
										Method:        "POST",
										NameField:     "path",
										LabelField:    "name",
									},
								},
							}),
							// The second way onto a team, beside the Teams
							// picker on a person's row: both edit the person's
							// own list of teams.
							ui.Expand("Members", ui.ChipPicker{
								OptionsSource: "api/app-groups/{id}/members",
								AttachedField: "selected",
								SaveKey:       "members",
								PostTo:        "api/app-groups/{id}/members",
								NameField:     "value",
								LabelField:    "label",
								DescField:     "desc",
								Noun:          "member",
								EmptyText:     "No accounts yet.",
								Invalidate:    []string{"api/users"},
							}),
							{Type: "button", Label: "Delete",
								PostTo:  "api/app-groups?id={id}",
								Method:  "DELETE",
								Confirm: "Delete this team? Its members lose the apps it granted (unless they have them another way), and what was shared with the team stops reaching them.",
								Variant: "danger"},
						},
						EmptyText: "No teams yet. Create one above, add its apps, then put people on it from their row under Users.",
					},
				},
			},
		},
		{
			Title:    "Feature Access",
			Subtitle: "Which people and teams may use each feature: their own API keys, connected accounts, data and desktop tools, and the surfaces their keys reach.",
			Detail:   "Add people, teams (every member, now and later) or Everyone. Once a list is set, an empty one means nobody. A feature not set yet reads as Everyone, so its arrival did not lock anyone out; a feature marked closed reads as nobody but the administrators. Administrators always keep API keys, Connected accounts, Your data and Desktop tools.\n\nReaching the OpenAI /v1 endpoint bypasses cookie auth, being guarded only by a token, so this is the gate on who may use it at all. A surface's own per-key scope still applies: each person granted one decides which of their keys use it and what each key may reach. Each feature is declared by its app.",
			Body: ui.Table{
				Source: "api/feature-access",
				RowKey: "feature",
				Columns: []ui.Col{
					{Field: "label", Flex: 1},
					{Field: "access", Label: "Allowed", Flex: 0},
					{Field: "desc", Flex: 2, Mute: true},
				},
				RowActions: []ui.RowAction{
					ui.Expand("Who may use it", ui.ACLPicker(ui.ACLPickerConfig{
						OptionsSource: "api/feature-candidates",
						RecordSource:  "api/feature-access?feature={feature}",
						Field:         "allowed_users",
						PostTo:        "api/feature-access?feature={feature}",
						Method:        "POST",
						Noun:          "person or team",
						Intro:         "People, teams or Everyone. Empty means nobody once saved.",
						EmptyText:     "No users to grant yet.",
						// "Allowed" on the row is this list, summarised. A
						// picker broadcasts nothing on its own, so setting
						// users left the column saying what it said before.
						Invalidate: []string{"api/feature-access"},
					})),
				},
				EmptyText: "No shareable features are registered.",
			},
		},
		{
			Title:    "Default Apps",
			Subtitle: "Apps every newly-approved user gets access to by default. Per-user overrides above take precedence. An app switched off on the Apps tab is marked: nobody reaches it, granted or not, until it is switched back on there.",
			Body: ui.ChipPicker{
				OptionsSource: "api/apps",
				RecordSource:  "api/settings",
				Field:         "default_apps",
				PostTo:        "api/settings",
				Method:        "PUT",
				NameField:     "path",
				LabelField:    "name",
			},
		},
	}
	// The activity log second, after System Status: the status says what is
	// running now, the log who did what afterwards. It was a tab of its own,
	// one section wide, on a header row already folding tabs under More.
	// Software Update after it: what is running, and what could replace it.
	// Microsoft sign-in goes with Sign-in; the layout places it.
	return append(append(append(append(secs[:1:1], a.activitySections()...), a.updateSections()...), secs[1:]...), a.ssoSections()...)
}

// themePickerOptions builds the Theme dropdown from the core/ui theme
// registry, so a newly-registered theme appears here with no edit.
func themePickerOptions() []ui.SelectOption {
	opts := make([]ui.SelectOption, 0)
	for _, t := range ui.Themes() {
		opts = append(opts, ui.SelectOption{Value: t.Name, Label: t.Label})
	}
	return opts
}

// userAdminHTML is the Add user dialog, opened from the Users section. It must
// surface the invite LINK for manual copy when mail isn't configured — which
// the declarative FormPanel can't do — so it rides in a Card. Posts to
// api/users. Reset lives on each user's row (see admin_reset_password).
const userAdminHTML = `<div class="uadm">
  <input id="uadm-add-email" class="uadm-in" type="email" placeholder="email@example.com" autocomplete="off">
  <input id="uadm-add-name" class="uadm-in" type="text" maxlength="64" placeholder="Their name (optional)" autocomplete="off">
  <label class="uadm-chk"><input type="checkbox" id="uadm-add-admin"> Administrator</label>
  <div class="uadm-methods">
    <label><input type="radio" name="uadm-add-method" value="invite" checked> Send registration link</label>
    <label><input type="radio" name="uadm-add-method" value="password"> Set password now</label>
  </div>
  <input id="uadm-add-pw" class="uadm-in" type="password" placeholder="New password (6+ characters)" style="display:none" autocomplete="new-password">
  <div class="uadm-row"><button class="ui-row-btn primary" id="uadm-add-btn">Add account</button><span id="uadm-add-msg" class="uadm-msg"></span></div>
  <div id="uadm-add-link" class="uadm-link" style="display:none"></div>
</div>
<style>
.uadm { display:flex; flex-direction:column; gap:0.5rem; max-width:26rem; }
.uadm-in { background:var(--bg-0); color:var(--text); border:1px solid var(--border); border-radius:var(--btn-radius, 6px); padding:0.4rem 0.55rem; font:inherit; font-size:var(--fs-md, 0.9rem); }
.uadm-chk { display:flex; align-items:center; gap:0.4rem; font-size:var(--fs-sm, 0.85rem); color:var(--text); }
.uadm-methods { display:flex; flex-direction:column; gap:0.25rem; font-size:var(--fs-sm, 0.85rem); color:var(--text-mute); }
.uadm-methods label { display:flex; align-items:center; gap:0.4rem; }
.uadm-row { display:flex; align-items:center; gap:0.6rem; margin-top:0.2rem; }
.uadm-msg { font-size:var(--fs-sm, 0.82rem); }
.uadm-msg.ok { color:var(--success); }
.uadm-msg.err { color:var(--danger); }
.uadm-link { border:1px solid var(--accent); border-radius:8px; padding:0.55rem 0.7rem; background:var(--bg-2); display:flex; flex-direction:column; gap:0.35rem; }
.uadm-link-lbl { font-size:var(--fs-xs, 0.78rem); color:var(--text-mute); }
.uadm-link code { font-family:ui-monospace,SFMono-Regular,Menlo,monospace; font-size:var(--fs-xs, 0.78rem); color:var(--text); word-break:break-all; }
.uadm-link button { align-self:flex-start; }
</style>
<script>
(function(){
  var root = document.querySelector('.uadm');
  if(!root) return;
  function $(id){ return document.getElementById(id); }
  // In the Add user dialog, its button joins Close in the footer.
  var box = root.closest && root.closest('.ui-modal-box');
  if(box && box.addAction) box.addAction($('uadm-add-btn'));
  function setMsg(el, t, ok){ el.textContent=t||''; el.className='uadm-msg '+(ok?'ok':'err'); }
  function showLink(box, link, emailed){
    box.innerHTML=''; box.style.display='';
    var lbl=document.createElement('div'); lbl.className='uadm-link-lbl';
    lbl.textContent = emailed ? 'Emailed to the user. Link (copy if needed):' : 'Mail is not configured, copy this link and send it to the user:';
    var code=document.createElement('code'); code.textContent=link;
    var copy=document.createElement('button'); copy.className='ui-row-btn'; copy.textContent='Copy';
    copy.addEventListener('click', function(){ if(navigator.clipboard) navigator.clipboard.writeText(link); copy.textContent='Copied'; setTimeout(function(){ copy.textContent='Copy'; }, 1200); });
    box.appendChild(lbl); box.appendChild(code); box.appendChild(copy);
  }
  var rbs=document.querySelectorAll('input[name="uadm-add-method"]');
  for(var i=0;i<rbs.length;i++){ rbs[i].addEventListener('change', function(){ var s=document.querySelector('input[name="uadm-add-method"]:checked'); $('uadm-add-pw').style.display=(s&&s.value==='password')?'':'none'; }); }
  $('uadm-add-btn').addEventListener('click', function(){
    var email=$('uadm-add-email').value.trim(), msg=$('uadm-add-msg'), linkbox=$('uadm-add-link');
    linkbox.style.display='none'; setMsg(msg,'',true);
    if(!email){ setMsg(msg,'Enter an email.',false); return; }
    var method=(document.querySelector('input[name="uadm-add-method"]:checked')||{}).value;
    var body={username:email, admin:$('uadm-add-admin').checked, invite: method==='invite'};
    var shownName=$('uadm-add-name').value.trim(); if(shownName) body.display_name=shownName;
    if(method==='password'){ body.password=$('uadm-add-pw').value; }
    var btn=$('uadm-add-btn'); btn.disabled=true; var orig=btn.textContent; btn.textContent='Working...';
    fetch('api/users',{method:'POST',credentials:'same-origin',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)})
      .then(function(r){ return r.ok ? r.json() : r.text().then(function(t){ throw new Error(t||('HTTP '+r.status)); }); })
      .then(function(d){
        btn.disabled=false; btn.textContent=orig; $('uadm-add-email').value=''; $('uadm-add-name').value=''; $('uadm-add-pw').value='';
        if(window.uiInvalidate) window.uiInvalidate('api/users');
        if(d.status==='invited'){ setMsg(msg,'Invite created for '+email+'.',true); showLink(linkbox,d.link,d.emailed); }
        else { setMsg(msg,'Account created for '+email+'.',true); }
      })
      .catch(function(e){ btn.disabled=false; btn.textContent=orig; setMsg(msg,'Failed: '+(e&&e.message||e),false); });
  });
})();
</script>`
