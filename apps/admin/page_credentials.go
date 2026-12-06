package admin

import (
	"github.com/cmcoffee/gohort/core/ui"
)

// credentialsSections is the credentials part of the admin page: API Credentials.
func (a *AdminApp) credentialsSections() []ui.Section {
	return []ui.Section{
		{
			Title:    "API Credentials",
			Subtitle: "Secure-API credentials the LLM can call via tools, never seeing the secret.",
			Detail:   "The secret is injected server-side, and the Allowed URL pattern rejects off-target requests before it is attached.\n\n\"Secure\" hides the direct call_<name> tool but leaves wrapped temp tools working; \"Disable\" suspends the credential entirely. OAuth2 credentials mint and refresh their own bearer token, and a \"Needs secret\" badge marks a Builder-authored draft awaiting its client secret.",
			Body: ui.Stack{
				Children: []ui.Component{
					ui.Table{
						Source: "api/secure-api",
						RowKey: "name",
						Columns: []ui.Col{
							{Field: "name", Flex: 1},
							{Field: "type", Mute: true},
							// Namespace: global (this admin surface) vs user-owned.
							// Every credential here is global today; the badge makes
							// the classification visible as user namespaces land.
							{
								Field: "namespace", Type: "badge",
								Badges: []ui.BadgeMapping{
									{Value: "global", Label: "Global", Color: "mute"},
									{Value: "user", Label: "User-owned", Color: "info"},
								},
							},
							// Status badges — at-a-glance current state.
							{
								Field: "disabled", Type: "badge",
								Badges: []ui.BadgeMapping{
									{Value: true, Label: "Disabled", Color: "danger"},
									{Value: false, Label: "Enabled", Color: "success"},
								},
							},
							// Lockdown level (open / secured) is shown and set by the
							// segmented pill in the row actions below — no separate
							// state badge needed here.
							// Dead-credential warning — locked and reached by
							// nothing (no declaring tool AND no connector). Only
							// renders when set.
							{
								Field: "orphaned", Type: "badge",
								Badges: []ui.BadgeMapping{
									{Value: true, Label: "⚠ Nothing uses this", Color: "danger"},
								},
							},
							// Owned by another configuration, not by this page.
							// The peer key is the case: peering writes it when a
							// peer is added and deletes it when the peer is
							// forgotten, so editing it here is a change the next
							// sync overwrites. It stays LISTED because somebody
							// asking "what holds this key" has to be able to
							// find it — a record that exists and appears nowhere
							// is its own kind of lie — but it should not read as
							// an ordinary credential.
							{
								Field: "managed", Type: "badge",
								Badges: []ui.BadgeMapping{
									{Value: "peer", Label: "Managed by Peers", Color: "info"},
								},
							},
							// Pending = oauth2 draft missing its secret.
							// Only renders the badge when true (mute/blank
							// otherwise keeps non-oauth rows uncluttered).
							{
								Field: "pending", Type: "badge",
								Badges: []ui.BadgeMapping{
									{Value: true, Label: "Needs secret", Color: "warning"},
								},
							},
						},
						RowActions: []ui.RowAction{
							// Edit — full add/edit form, OAuth-aware. Source
							// fetches the single record; secret stays blank so
							// leaving it untouched keeps the stored secret. The
							// Access ACL (which users may use this credential) is
							// edited by its own picker below the form, not as a
							// free-text tags field — so admins pick real users.
							ui.Expand("Edit", ui.FormPanel{
								Assist:     true,
								Source:     "api/secure-api?name={name}",
								PostURL:    "api/secure-api",
								Invalidate: costSources,
								TestURL:    "api/secure-api/test",
								TestLabel:  "Test token (oauth2)",
								// The test mints a token, so it can only fail
								// for a static secret, and authorization_code
								// has no token until a user connects.
								TestShowWhen: "type:oauth2;grant:!authorization_code",
								SubmitLabel:  "Save changes",
								Fields:       credentialFormFields(true),
							}),
							// Tools — the tools connected to this credential (they declare
							// it). What a Secured cred is bound to (and a scoped one
							// dispatches through). Empty on a Secured cred = dead-credential.
							ui.Expand("Tools", ui.Table{
								Source: "api/secure-api?tools={name}",
								RowKey: "tool",
								Columns: []ui.Col{
									{Field: "tool", Label: "Tool", Flex: 1},
									{Field: "agent", Label: "On", Mute: true},
									// "secret" tools break once Secured (raw key
									// blocked) — rework them to fetch_via first.
									{Field: "via", Label: "Via", Type: "badge", Badges: []ui.BadgeMapping{
										{Value: "fetch_via", Label: "fetch_via", Color: "success"},
										{Value: "secret", Label: "secret ⚠", Color: "warning"},
										{Value: "api", Label: "api", Color: "mute"},
										{Value: "connector", Label: "connector", Color: "mute"},
									}},
								},
								EmptyText: "No tool uses this credential.",
							}),
							// Bindings — for a SECURED credential, the tools bound to
							// it (auto-resolved from their declaration) and any the
							// admin has REVOKED (a durable deny). A bound tool
							// dispatches through the cred (secret server-side) and
							// access follows the tool's own scope. Revoke → dispatch
							// refuses it and a same-name re-author is blocked;
							// Approve un-revokes. Only meaningful when Secured.
							ui.ExpandIf("Bindings", "secured", "", ui.Table{
								Source: "api/secure-api?bindings={name}",
								RowKey: "tool",
								Columns: []ui.Col{
									{Field: "tool", Label: "Tool", Flex: 1},
									{Field: "status", Label: "Status", Type: "badge", Badges: []ui.BadgeMapping{
										{Value: "bound", Label: "Bound", Color: "success"},
										{Value: "revoked", Label: "Revoked", Color: "danger"},
									}},
								},
								RowActions: []ui.RowAction{
									// Approve only shows on a revoked row (un-revoke).
									{Type: "button", Label: "Approve", Method: "POST",
										PostTo: "api/secure-api?action=approve_binding&name={cred}&tool={tool}",
										HideIf: "_approved"},
									{Type: "button", Label: "Revoke", Method: "POST", Variant: "danger",
										PostTo: "api/secure-api?action=revoke_binding&name={cred}&tool={tool}",
										HideIf: "_revoked"},
								},
								EmptyText: "No tools bound yet. A tool that declares this secured credential is bound automatically and appears here.",
							}),
							// Access — tier-1 user ACL: which USERS may use this
							// credential. (Tier 2 — which of a user's OWN agents may
							// use it — is on the agent editor, "External
							// credentials", so each user scopes their own fleet instead of
							// the admin managing an unbounded per-agent list here.)
							// Shown for a Secured credential too: securing narrows HOW
							// the key is used (only through bound tools, server-side),
							// never WHO may use it, so the user list still applies and
							// has to be visible to be reviewed.
							ui.ModalActionIf("Access", "", "", ui.ACLPicker(ui.ACLPickerConfig{
								OptionsSource: "api/user-candidates",
								RecordSource:  "api/secure-api?name={name}",
								Field:         "allowed_users",
								PostTo:        "api/secure-api",
								Method:        "POST",
								Noun:          "user",
								Intro:         "Which users may use this credential. Empty = all users. Each user then chooses which of THEIR agents use it, on the agent editor.",
								EmptyText:     "No other users to grant yet.",
							})),
							// Enable/Disable pair — only one renders depending on
							// current state. Left NEUTRAL (no variant): the button
							// color used to encode action-severity (green Enable /
							// amber Disable), which contradicted the adjacent state
							// badge — a green Enable sat next to a red "Disabled"
							// badge. Only the label changes now; state color lives
							// on the badge alone.
							{Type: "button", Label: "Enable",
								PostTo: "api/secure-api?action=enable&name={name}",
								Method: "POST", OnlyIf: "disabled"},
							{Type: "button", Label: "Disable",
								PostTo: "api/secure-api?action=disable&name={name}",
								Method: "POST",
								HideIf: "disabled"},
							// Lockdown pill — Open (generic call tool + auto-route +
							// per-agent scope) vs 🔒 Secured (reachable only through the
							// tools that already declare it: off the auto-route + catalog,
							// scope no longer applies, no NEW tool can declare it). The
							// current level is highlighted; picking the other POSTs it.
							// "Secured" confirms first — it's consequential.
							{Type: "segmented", Field: "access_level",
								PostTo: "api/secure-api?action=access&name={name}",
								Options: []ui.SelectOption{
									{Value: "open", Label: "Open"},
									{Value: "secured", Label: "🔒 Secured",
										Confirm: "Secure this credential to the tools that already use it? It leaves the fetch_url auto-route and the tool catalog, its per-agent scope no longer applies, and NO new or edited tool can declare it (set it back to Open to change which tools use it). Reversible."},
								}},
							{Type: "button", Label: "Export", Method: "client",
								PostTo: "credentials_export", Compact: true},
							// Delete stays red — irreversible destruction.
							{Type: "button", Label: "Delete",
								PostTo:  "api/secure-api?name={name}",
								Method:  "DELETE",
								Confirm: "Delete this credential? The encrypted secret goes with it.",
								Variant: "danger",
								// Every tool that names this credential is
								// broken the moment it goes: the "⚠ missing"
								// badge in Persistent Tools is computed from
								// whether the credential still exists.
								Invalidate: []string{"api/persistent-tools"}},
						},
						EmptyText: "No credentials registered. Add one with the button below.",
					},
					// Add lives in the same card; pops the create form in a
					// modal. Edit an existing credential from its row (leave
					// the secret blank to keep the stored value).
					ui.ModalButton{
						Label:    "Add credential",
						Title:    "Add API credential",
						Subtitle: "Pick a type. Bearer, header, query and basic attach a static secret; OAuth2 mints and refreshes one from a grant.",
						Variant:  "primary",
						Width:    "640px",
						Body: ui.FormPanel{
							Assist:       true,
							AssistOpen:   true,
							PostURL:      "api/secure-api",
							TestURL:      "api/secure-api/test",
							TestLabel:    "Test token (oauth2)",
							TestShowWhen: "type:oauth2;grant:!authorization_code",
							SubmitLabel:  "Create credential",
							Fields:       credentialFormFields(false),
							// Supplying a credential a tool was waiting on
							// clears that tool's "⚠ missing" badge: the
							// usual reason to add one is the tool that has
							// been sitting there broken. The cost surfaces
							// go too, since a credential can arrive with a
							// per-call cost already set.
							Invalidate: append([]string{"api/secure-api", "api/persistent-tools"}, costSources...),
						},
					},
					// Export all credentials' CONFIG as one bundle. Secrets never
					// travel — imported credentials land inert (pending a secret)
					// until the admin supplies one here.
					ui.Toolbar{
						Actions: []ui.ToolbarAction{
							{Label: "Export all credentials", Method: "client", URL: "credentials_export_all"},
						},
					},
				},
			},
		},
	}
}

// credentialFormFields is the shared field list for the API Credentials
// add (modal) and edit (row Expand) forms. Type-specific inputs collapse
// via value-matched ShowWhen so a bearer token doesn't surface OAuth /
// JWT fields. The secret is a password that stays blank on edit — leaving
// it blank keeps the stored secret; the OAuth config of an existing draft
// is preserved server-side when only the secret is resent. editing shows
// Whose credentials read-only: Save keeps the stored scope on an update, so
// a select there would change nothing.
func credentialFormFields(editing bool) []ui.FormField {
	credScope := ui.FormField{Field: "cred_scope", Label: "Whose credentials", Type: "select",
		Options: []ui.SelectOption{
			{Value: "shared", Label: "Shared: one key for everyone (you set it here)"},
			{Value: "per_user", Label: "Per user: each user sets their own key (on their Account page)"},
		},
		Help:   "Whether one shared secret covers everybody, or each user supplies their own.",
		Detail: "Shared uses this credential's secret above for every user's calls: a service account or shared key. Per user means each user supplies their OWN key on their Account page, and calls run as that user with it. A new per-user credential still needs a secret above, though its calls do not use it. authorization_code is always per user, and its secret is the app's client secret, which a public PKCE client leaves blank. Use per-user when writes need real attribution and per-user permissions."}
	if editing {
		credScope.Type = "readonly"
		credScope.Options = nil
		credScope.Help = "Set when the credential is created and cannot be changed afterwards. per_user means each user sets their own key; blank or shared means one key for everyone."
	}
	return []ui.FormField{
		{Field: "ident", Type: "header", Label: "Identity"},
		{Field: "name", Label: "Name", Placeholder: "github_api", Help: "snake_case. Becomes call_<name> in the LLM catalog. Re-using a name updates that credential."},
		{Field: "type", Label: "Type", Type: "select", Options: []ui.SelectOption{
			{Value: "bearer", Label: "Bearer (Authorization: Bearer ...)"},
			{Value: "header", Label: "Custom header"},
			{Value: "query", Label: "Query param"},
			{Value: "basic_auth", Label: "HTTP Basic (user:pass)"},
			{Value: "oauth2", Label: "OAuth2 (token-minting)"},
			{Value: "aws_sigv4", Label: "AWS (Signature Version 4)"},
		}},
		{Field: "param_name", Label: "Header / Param name", Placeholder: "X-Api-Key or api_key", ShowWhen: "type:header|query"},

		{Field: "aws_hdr", Type: "header", Label: "AWS signing", ShowWhen: "type:aws_sigv4"},
		{Field: "aws_machine", Label: "Sign as this machine", Type: "toggle", ShowWhen: "type:aws_sigv4",
			Help:   "Use this machine's own AWS identity (its profile, SSO session or environment) in place of a stored key pair.",
			Detail: "Resolved at each call through the AWS CLI's export-credentials, then the credentials file, and refreshed before it expires, so SSO and assumed roles work: run aws sso login on this machine first. It signs with whatever the machine's AWS role may do, within the Base URL and endpoints below. Only a global credential may sign as the machine. Off, the secret is the key pair: ACCESS_KEY_ID:SECRET_ACCESS_KEY."},
		{Field: "aws_profile", Label: "AWS profile", Placeholder: "(default)", ShowWhen: "type:aws_sigv4;aws_machine",
			Help: "Which of the machine's AWS profiles to sign as. Blank uses $AWS_PROFILE, then the default chain."},
		{Field: "aws_service", Label: "AWS service", Placeholder: "(from the Base URL)", ShowWhen: "type:aws_sigv4",
			Help:   "The service name the request is signed for. Blank reads it from the Base URL.",
			Detail: "polly.us-east-1.amazonaws.com signs as polly, bedrock-runtime.us-west-2.amazonaws.com as bedrock. Set it for an address that does not say, such as a VPC endpoint."},
		{Field: "aws_region", Label: "AWS region", Placeholder: "(from the Base URL)", ShowWhen: "type:aws_sigv4",
			Help: "The region the request is signed for. Blank reads it from the Base URL."},

		{Field: "oauth_hdr", Type: "header", Label: "OAuth2 config", ShowWhen: "type:oauth2"},
		{Field: "grant", Label: "Grant", Type: "select", ShowWhen: "type:oauth2", Options: []ui.SelectOption{
			{Value: "client_credentials", Label: "client_credentials"},
			{Value: "jwt_bearer", Label: "jwt_bearer"},
			{Value: "refresh_token", Label: "refresh_token"},
			{Value: "password", Label: "password (user login)"},
			{Value: "authorization_code", Label: "authorization_code (user connects their own account)"},
		}},
		{Field: "token_url", Label: "Token URL (https)", Placeholder: "https://api.ebay.com/identity/v1/oauth2/token", ShowWhen: "type:oauth2"},
		{Field: "authorize_url", Label: "Authorize URL (https)", Placeholder: "https://accounts.google.com/o/oauth2/v2/auth", ShowWhen: "type:oauth2;grant:authorization_code", Help: "The provider's consent page, where each user is sent to approve.",
			Detail: "They are redirected back to /account/oauth/callback (PKCE). Register that callback URL with the provider, and set Whose credentials to Per user. The Client Secret below is the app's client secret; leave it blank for a public, PKCE-only client."},
		{Field: "client_id", Label: "Client / App ID", Placeholder: "non-secret app/client ID", ShowWhen: "type:oauth2;grant:!jwt_bearer"},
		// Single shared secret field (one input avoids the duplicate-name
		// clobber the form's submit loop would otherwise cause). For OAuth it
		// IS the client secret; positioned right after Client/App ID so the
		// OAuth block reads Token URL → Client/App ID → Client Secret → Scope.
		{Field: "username", Label: "Username", Placeholder: "the user / API key to log in as", ShowWhen: "type:basic_auth||type:oauth2;grant:password", Help: "HTTP Basic auth and the OAuth2 password grant.",
			Detail: "For OPNsense (basic_auth) this is the API key, and the secret goes in the Secret/Password field below. Stored as plain config, so it shows when you re-edit; only the secret stays hidden."},
		{Field: "client_auth", Label: "Client authentication", Type: "select", ShowWhen: "type:oauth2;grant:client_credentials", Options: []ui.SelectOption{
			{Value: "", Label: "Client secret"},
			{Value: "private_key_jwt", Label: "Certificate (private key JWT)"},
		}, Help: "How the client proves itself at the token URL: its secret, or a signed assertion from a certificate whose key stays here.",
			Detail: "A certificate is what Microsoft Entra recommends over a client secret, and what Okta, Auth0 and others call private key JWT. Leave Your certificate blank and one is made here: download its public part under Edit and register it with the provider (for Entra, the app registration's Certificates & secrets). JWT key id, when set, is sent as kid, for a provider that finds the key by id."},
		{Field: "secret", Label: "Client Secret / Secret / Password", Type: "password", ShowWhen: "client_auth:!private_key_jwt", Help: "The secret for this credential. Stored encrypted; leave it blank when editing to keep it.",
			Detail: "Which secret depends on the kind. OAuth wants the CLIENT secret (jwt_bearer wants the RSA private key, refresh_token wants the refresh token, authorization_code wants the app's client secret, optional for a public, PKCE-only client). bearer wants the token. header and query want the API key. basic_auth wants the PASSWORD, paired with the Username above; on OPNsense that is the API secret. AWS wants ACCESS_KEY_ID:SECRET_ACCESS_KEY, or nothing when it signs as this machine."},
		{Field: "client_cert", Label: "Your certificate", Type: "textarea", Rows: 4, ShowWhen: "type:oauth2;grant:client_credentials;client_auth:private_key_jwt",
			Placeholder: "certificate and private key, PEM",
			Help:        "Leave it blank to have one made here, or to keep the one it has. To use one an authority issued, paste its certificate and private key, without a passphrase."},
		{Field: "cert_info", Label: "Certificate", Type: "readonly", ShowWhen: "type:oauth2;grant:client_credentials;client_auth:private_key_jwt;cert_info"},
		{Field: "cert_download", Label: "Public certificate", Type: "link", Placeholder: "Download the public certificate",
			ShowWhen: "type:oauth2;grant:client_credentials;client_auth:private_key_jwt;cert_download",
			Help:     "Register it with the provider (for Microsoft Entra, the app registration's Certificates & secrets). It holds no secret."},
		{Field: "client_cert_new", Label: "Make a new certificate", Type: "toggle",
			ShowWhen: "type:oauth2;grant:client_credentials;client_auth:private_key_jwt;cert_download",
			Help:     "Replaces the one it has when you save. Sign-in fails until the new one is registered with the provider, so do it before the old one runs out."},
		{Field: "scope", Label: "Scope (optional)", Placeholder: "https://api.ebay.com/oauth/api_scope", ShowWhen: "type:oauth2"},
		{Field: "jwt_issuer", Label: "JWT issuer (iss)", Placeholder: "service-account@project.iam.gserviceaccount.com", ShowWhen: "type:oauth2;grant:jwt_bearer"},
		{Field: "jwt_subject", Label: "JWT subject (sub, optional)", ShowWhen: "type:oauth2;grant:jwt_bearer"},
		{Field: "jwt_audience", Label: "JWT audience (aud, optional)", Placeholder: "defaults to token URL", ShowWhen: "type:oauth2;grant:jwt_bearer"},
		{Field: "jwt_key_id", Label: "JWT key id (kid, optional)", ShowWhen: "type:oauth2;grant:jwt_bearer||type:oauth2;grant:client_credentials;client_auth:private_key_jwt"},
		{Field: "password", Label: "Password", Type: "password", ShowWhen: "type:oauth2;grant:password", Help: "The resource-owner password: the second secret of the password grant.",
			Detail: "The Client Secret field above holds the CLIENT secret. This one is stored encrypted, separately. Leave it blank when editing to keep it."},

		{Field: "safety", Type: "header", Label: "Safety + limits"},
		{Field: "base_url", Label: "Base URL", Placeholder: "https://192.168.0.1", Help: "The server this credential talks to, and where you change which one it reaches.",
			Detail: "Requests are allowed only under this host, and under the endpoints below."},
		{Field: "allowed_endpoints", Label: "Allowed Endpoints", Type: "tags", Help: "Paths under the Base URL this credential may call.",
			Detail: "For example /api/* allows everything under /api/, while /api/core/* scopes to one module. Add or remove entries. Leave it empty to allow ANY path under the Base URL."},
		{Field: "also_covers", Label: "Also covers", Type: "tags", Placeholder: "https://github.com", Help: "Other servers this credential's auth also goes to, for a service spread over several hosts.",
			Detail: "GitHub is the usual case: the API is https://api.github.com and git is https://github.com, both taking the same token. Each entry is a whole server, scheme and host only, and the credential is sent to any path on it. Allowed Endpoints narrow the Base URL alone; denied URL patterns apply everywhere. Adding a server counts as moving the credential: per-person keys and sign-ins given for it are cleared."},
		// (The legacy "Allowed URL pattern" single-glob field is retired
		// from the form: two overlapping scoping fields kept misleading
		// admins and LLMs about which applied. Old records that still
		// carry a pattern keep working — simple prefix globs are
		// auto-migrated onto Base URL at startup, complex ones are
		// honored by the runtime fallback.)
		{Field: "insecure_skip_tls", Label: "Allow self-signed / skip TLS verification", Type: "toggle", Help: "Turn it on only for LAN appliances with self-signed certs, or hosts addressed by IP.",
			Detail: "An OPNsense box at https://192.168.0.1 is the case: no cert can validate. This disables certificate checking for THIS credential's requests only. Leave it off for public internet APIs."},
		{Field: "denied_url_patterns", Label: "Denied URL patterns", Type: "tags", Help: "Optional explicit denies, checked before the allow pattern."},
		// A closed set, so it is ticked rather than typed. As free text it
		// invited "Get" and "POST " — values that match nothing, narrowing a
		// credential to less than the admin believed while reading as though
		// they had granted it.
		{Field: "allowed_methods", Label: "Allowed methods", Type: "checklist",
			Options: []ui.SelectOption{
				{Value: "GET", Label: "GET", Help: "read"},
				{Value: "HEAD", Label: "HEAD", Help: "read, headers only"},
				{Value: "OPTIONS", Label: "OPTIONS", Help: "read, capability probe"},
				{Value: "POST", Label: "POST", Help: "create or invoke"},
				{Value: "PUT", Label: "PUT", Help: "replace"},
				{Value: "PATCH", Label: "PATCH", Help: "modify"},
				{Value: "DELETE", Label: "DELETE", Help: "remove"},
			},
			Help:   "Which HTTP methods this credential may use. None checked means all of them.",
			Detail: "All of them is the default. Tick some to narrow it, most usefully to the read-only three when a credential exists to fetch and nothing else."},
		{Field: "max_calls_per_day", Label: "Max calls / day", Type: "number", Min: 0, Help: "0 = unlimited."},
		{Field: "cost_per_call", Label: "Cost per call ($)", Type: "number", Decimals: 6, Min: 0, Help: "Optional. Dollar cost of one dispatched call through this credential.",
			Detail: "It feeds the Costs tab chart and the per-source breakdown. 0 means untracked, for a free endpoint."},
		{Field: "requires_confirm", Label: "Require confirm before each call", Type: "toggle", Help: "The escalation tier: whether a call through this credential has to be approved first.",
			Detail: "On, every agent call renders an Allow once / Deny card in the chat and waits for the session owner; headless runs, meaning channel wakes and schedules, are denied outright. Use it for services that reach real people, such as messaging, or that spend money.\n\nOff, calls dispatch silently, which is right for an agent's own low-stakes accounts."},
		{Field: "confirm_writes", Label: "Confirm writes", Type: "toggle", ShowWhen: "!requires_confirm", Help: "Ask before a call that changes something (POST, PUT, PATCH, DELETE); reads go straight through.",
			Detail: "The tier between asking every time and never asking, for a key an agent mostly reads with. A write shows an Allow once / Deny card to the session owner; in an unattended run (a schedule, a channel message) it waits in the owner's approval queue, whoever sent the message. Scripts are asked about as a whole, since their method is not known before they run. A standing poll cannot write through it."},
		credScope,
		{Field: "description", Label: "Description", Type: "textarea", Rows: 2, Help: "Shown to the LLM as the call_<name> tool description."},
	}
}
