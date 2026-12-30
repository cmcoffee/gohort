// Secure API credential layer. Lets the operator register API keys /
// bearer tokens via the admin UI, and exposes one auto-generated tool
// per credential to the LLM. The LLM never sees the secret value:
//
//   - Secret is stored encrypted via kvlite CryptSet.
//   - The handler reads it into a transient header string at call time.
//   - The tool catalog shows the credential's name and allowed URL
//     pattern, but never the value.
//
// URL allowlist enforcement is the linchpin safety property — without
// it the LLM could redirect the credential to an attacker-controlled
// endpoint. Each credential records an `AllowedURLPattern` and the
// handler validates the resolved URL against it before any HTTP call.
//
// v1 supports four credential types: bearer (Authorization: Bearer ...),
// header (custom header name + value), query (custom query param), and
// basic_auth (HTTP basic). OAuth flow is a future addition; in the
// interim, paste a long-lived personal access token.
//
// All operations go through a singleton `*SecureAPI` accessed via
// Secure(). The store binds to the root global DB once (resolved from
// AuthDB) — secure-api credentials are intentionally global, so admin
// (which uses the root) and chat/phantom (which use bucketed views of
// the root) all read and write to the same namespace.

package core

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/core/appreach"
	"github.com/cmcoffee/gohort/core/costledger"
	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/gohort/core/peershare"
	"github.com/cmcoffee/gohort/core/promotion"
	"github.com/cmcoffee/gohort/core/safefile"
	"github.com/cmcoffee/gohort/core/shareledger"
	"github.com/cmcoffee/snugforge/mimebody"
)

// isTimeoutErr reports whether err is a request timeout (deadline exceeded or a
// net timeout) rather than a hard failure like connection-refused or DNS.
func isTimeoutErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

const (
	secureAPITable      = "secure_api_credentials"
	secureAPIAuditTable = "secure_api_audit"
)

// Credential types. Stored as plain strings so admin UI can round-trip.
const (
	SecureCredBearer    = "bearer"
	SecureCredHeader    = "header"
	SecureCredQuery     = "query"
	SecureCredBasicAuth = "basic_auth"
	// SecureCredNone is for unauthenticated public APIs (Open-Meteo,
	// wttr.in, etc.). Carries no secret, injects no auth header, but
	// still goes through the same allow-list, audit, and rate-limit
	// machinery as authenticated credentials. Lets the LLM wrap public
	// HTTPS endpoints as api-mode tools without writing a Python
	// urllib client around them.
	SecureCredNone = "none"
	// SecureCredAWS signs each request with AWS Signature Version 4, from a
	// stored access key pair ("ACCESS_KEY_ID:SECRET_ACCESS_KEY") or, on a
	// global credential only, this machine's own AWS identity (AWSMachine):
	// its profile, SSO session or environment (llm_bedrock.go).
	SecureCredAWS = "aws_sigv4"
)

// SecureCredential is the public-facing record. Secret is held in a
// separate encrypted entry so listing credentials in the admin UI
// (which doesn't need the value) never has to decrypt it. ParamName
// applies to header (the header name) and query (the query param).
type SecureCredential struct {
	// inlineSecret carries the secret for a credential SYNTHESIZED in-process
	// rather than stored — the media upload bridge is the one caller, handing
	// over the API key from a config the operator typed into an STT form.
	//
	// Unexported on purpose, and that is the whole security argument. dispatch
	// deliberately strips caller-supplied Authorization headers (auth comes
	// from the credential, never from the call), and the args map is reachable
	// by a model on api-mode tools — so neither of those could carry a secret
	// safely. A private field on a value passed inside the package can be set
	// by core and read by dispatch, never serialized to the store, never
	// present on a loaded credential, and never nameable by a model.
	inlineSecret string
	// publicOnly marks a credential synthesized for one call that must keep
	// to public addresses (the legacy no_auth path). Unexported: never stored.
	publicOnly bool
	// InternalReach lets a personal credential reach internal addresses. Save
	// works it out (GrantsInternalReach in core/sharing.go), never the caller: granted by a
	// save that proved its administrator owner, kept while its addresses
	// stay. Not in JSON, so no body or import sets it.
	InternalReach bool `json:"-"`
	// provedSave is this save having proved an administrator
	// (WithProvedSave). Unexported: never stored.
	provedSave bool
	// connection names the connection a credential was made from for one
	// call (ConnectionSignIn.Credential): its secret is the connection's, kept in
	// its own space, so there is no stored record to ask who may use it.
	connection string
	// appLend marks the in-memory copy of an owner's credential lent to the
	// person an app run is for (appLent): never stored. appOwnOnly holds it
	// to the person's own account, reads included ("own").
	appLend, appOwnOnly bool
	// lentForReads holds a deployment credential an administrator lends an
	// app for reads (deploymentLent) to reads: a deployment credential has no
	// owner, so the share lists cannot say it.
	lentForReads bool

	Name              string `json:"name"`
	Type              string `json:"type"`
	AllowedURLPattern string `json:"allowed_url_pattern"`
	// BaseURL + AllowedEndpoints are the preferred, clearer split of the
	// allow-list: BaseURL pins the server (e.g. https://192.168.0.1) and
	// AllowedEndpoints is an add/remove list of path globs under it (e.g.
	// "/api/core/**"). A request is allowed when it falls under BaseURL AND
	// its path matches one endpoint; an EMPTY endpoint list means anything
	// under BaseURL. When BaseURL is set it supersedes AllowedURLPattern;
	// legacy credentials carrying only AllowedURLPattern keep working.
	BaseURL          string   `json:"base_url,omitempty"`
	AllowedEndpoints []string `json:"allowed_endpoints,omitempty"`
	// AlsoCovers are further servers this credential's auth goes to, each
	// an origin (scheme://host[:port]) and any path on it: one service spread
	// over several hosts, as GitHub's API is on api.github.com and its git on
	// github.com. AllowedEndpoints narrow the Base URL alone; a deny pattern
	// applies everywhere. The key goes to no server the owner did not name,
	// and naming a new one counts as moving the credential
	// (credDestinationMoved).
	AlsoCovers []string `json:"also_covers,omitempty"`
	// Fields are a "fields" credential's declared fields (secure_fields.go):
	// plain ones with their values, secret ones by name only, their values
	// kept in the encrypted secret.
	Fields          []CredField `json:"fields,omitempty"`
	Description     string      `json:"description,omitempty"`
	ParamName       string      `json:"param_name,omitempty"`
	RequiresConfirm bool        `json:"requires_confirm"`
	// ConfirmWrites asks before each call that CHANGES something (any method
	// but GET, HEAD or OPTIONS) and lets reads through: the tier between
	// "ask every time" and "never ask" for a key an agent mostly reads with.
	ConfirmWrites bool `json:"confirm_writes,omitempty"`
	// CostPerCall, when > 0, prices each dispatched call through this
	// credential into the admin cost chart + per-source breakdown (a "cost
	// hook"). 0 = untracked (a free endpoint). Recorded via RecordExternalCost.
	CostPerCall float64 `json:"cost_per_call,omitempty"`
	// InsecureSkipTLS skips TLS certificate verification for this
	// credential's requests. Required for LAN appliances (firewalls, NAS,
	// switches) that present self-signed certs OR are addressed by IP — no
	// cert can validate against a bare IP. Off by default; it reduces
	// transport security, so the credential's AllowedURLPattern (already the
	// linchpin gate) should be scoped tightly to the one host.
	InsecureSkipTLS bool `json:"insecure_skip_tls,omitempty"`
	// Disabled skips this credential from the auto-generated tool
	// catalog AND blocks dispatch for any wrapped temp tool that
	// references it. Use to temporarily revoke access entirely
	// (suspected misbehavior, vendor outage, etc.) without deleting
	// the encrypted secret + config. Inverted (Disabled rather than
	// Enabled) so that records written before this field was added —
	// which deserialize to the zero value — keep their default-on
	// behavior.
	Disabled bool `json:"disabled,omitempty"`
	// AdminDisabled and AdminLendLocked are an administrator's holds on a
	// user's own credential: switched off, or its lending stopped. The owner
	// can re-enable or re-lend their credential, so without these an admin's
	// action lasted until the owner's next click. Only an admin clears them.
	AdminDisabled   bool `json:"admin_disabled,omitempty"`
	AdminLendLocked bool `json:"admin_lend_locked,omitempty"`
	// AwaitingApproval marks a user's own credential added while personal
	// credentials need an administrator's approval (core/governance): held
	// off, with AdminDisabled, until an administrator enables it, which
	// approves it. Said apart from an admin's hold so the owner and the
	// admin both read "waiting for approval", not "switched off".
	AwaitingApproval bool `json:"awaiting_approval,omitempty"`
	// AWSService and AWSRegion are what an aws_sigv4 credential signs for,
	// read from the address when blank (bedrock-runtime.us-east-1.amazonaws.com
	// signs as bedrock in us-east-1). AWSMachine signs with this machine's
	// AWS identity in place of a stored key pair, under AWSProfile when one
	// is named; only a global credential may (llm_bedrock.go).
	AWSService string `json:"aws_service,omitempty"`
	AWSRegion  string `json:"aws_region,omitempty"`
	AWSProfile string `json:"aws_profile,omitempty"`
	AWSMachine bool   `json:"aws_machine,omitempty"`
	// Secured locks the credential to the tools that DECLARE it
	// (hook_capabilities fetch_via:<name> / secret:<name>). A secured
	// credential has no access-scope of its own — access is whatever the
	// scope of those tools already permits — so the per-agent "Manage
	// scope" surface is redundant for it. Enforced by two exclusions:
	// it's dropped from the fetch_url auto-route (so a covered host can't
	// reach the secret without a declaring tool) and it gets no
	// auto-generated fetch_url_<name> / call_<name> catalog tool (which
	// would hand the default pool an open improvise route). The only paths
	// left are the explicit declaring tools, whose own scope is the access
	// control. The inverse state is "Open" — the generic call_<name> tool
	// is exposed and the credential auto-routes + honors per-agent scope.
	//
	// (The former middle "Restricted"/wrapper-only mode was removed 2026-07;
	// its records' inert `restricted` flag is ignored on decode, so they
	// read as Open. Open vs Secured is the whole ladder now.)
	Secured bool `json:"secured,omitempty"`
	// Managed names the SUBSYSTEM that owns this credential's lifecycle,
	// when something other than a person does. Empty = an operator made
	// it and an operator maintains it.
	//
	// It exists so a credential that is created and destroyed as part of
	// some other configuration stops being offered as a thing to wire
	// up. The peer key is the case: peering saves it when a peer is
	// added and deletes it when the peer is forgotten, so a menu
	// offering it invites an edit that the next peer save overwrites, or
	// a binding that breaks the day the peer is dropped.
	//
	// It HIDES from pickers; it does not hide from the admin's
	// credential list. Somebody asking "what holds this key" has to be
	// able to find it, and a record that exists but appears nowhere is
	// its own kind of lie.
	Managed string `json:"managed,omitempty"`
	// Owner classifies the credential's NAMESPACE. Empty = GLOBAL (a
	// deployment/system credential — what the admin page manages; access gated by
	// AllowedUsers). A username = USER-OWNED (lives in that user's namespace —
	// only their own sessions may use it, as if AllowedUsers were exactly
	// [Owner]). Admin-created credentials are global; user-created ones (via the
	// future user surface, phase 3) carry their owner. A hybrid
	// (cred_scope=per_user) stays GLOBAL config with per-user SECRETS — Owner is
	// still empty for it. See docs/design/tool-credential-namespacing.md.
	Owner string `json:"owner,omitempty"`
	// AllowedUsers is TIER 1 of credential access: which USERS may dispatch
	// through this credential. Empty = all users (open). Non-empty = only those
	// usernames — the scalable per-user grant that lives on the credential (vs. a
	// per-agent ACL the admin would have to manage across everyone). Applies to
	// global/shared and hybrid (per-user-secret) credentials — the ones whose
	// config lives on the admin page. User-OWNED credentials are governed by
	// ownership instead. A user's per-agent opt-out is tier 2
	// (AgentRecord.DisabledCredentials). Secured creds ignore this (their access
	// follows the tool-binding model). See docs/design/tool-credential-namespacing.md.
	AllowedUsers []string `json:"allowed_users,omitempty"`
	// OnlyAgents narrows a USER-OWNED credential to some of its owner's own
	// agents: non-empty = only these agent ids may dispatch through it (the
	// API's Security panel, "Only these agents"). Enforced with the rest of
	// an agent's credential deny-list, so an agent left off it loses the
	// credential's tools and its host routing alike. It says nothing about
	// people it is lent to; that is the share lists below. Owned by its own
	// setter, like Secured.
	OnlyAgents []string `json:"only_agents,omitempty"`
	// SharedReadOnly and SharedReadWrite are the OWNER's peer share of a
	// USER-OWNED credential: which colleagues may dispatch through their key,
	// and what those colleagues may do with it.
	//
	// Two lists rather than one, because the risk is not symmetric. A read
	// through somebody else's key returns data they could already ask them
	// for. A WRITE lands at the far end under the owner's identity: the page
	// says the owner edited it, the ticket says the owner commented, and
	// nothing downstream can tell the difference. Lending a key for reads and
	// lending one that can post as you are different decisions, so they are
	// different grants and the owner makes each one deliberately.
	//
	// Read-only is enforced at dispatch (see readOnlyForUser), not by editing
	// AllowedMethods: the owner's own use of their own credential is
	// unchanged, and the narrowing applies to the recipient's turns alone.
	//
	// Ignored on a GLOBAL credential, whose reach is AllowedUsers and the
	// admin's business. A name in both lists reads as read-write; the setter
	// normalizes that away rather than leaving it to a lookup order.
	SharedReadOnly  []string `json:"shared_read_only,omitempty"`
	SharedReadWrite []string `json:"shared_read_write,omitempty"`
	// SharedForAgents narrows a lend to the agents it was made FOR: recipient
	// -> agent ids. Absent, or absent for one recipient, means the lend is
	// unscoped, which is what every lend made before this was.
	//
	// A lend made because somebody needed to run one agent should not be a key
	// they can spend from anywhere. Without this it was: lend "wiki" to a
	// colleague so your troubleshooting agent works for them, and they could
	// dispatch through your key from any agent of their own, or from a tool
	// they wrote that afternoon. The grant was far wider than the reason for
	// it, and nothing said so.
	//
	// Enforced at RESOLUTION, and it fails closed: a scoped lend consulted
	// with no agent in context does not resolve. A caller that cannot say
	// which agent it is running is outside the scope by definition, and the
	// whole point of the field is that outside is where it does not work.
	SharedForAgents map[string][]string `json:"shared_for_agents,omitempty"`
	// SharedWriteForAgents narrows a WRITE lend to the agents it was made for:
	// recipient -> agent ids. A person on SharedReadWrite with an entry here
	// writes only in those agents and reads in the rest of SharedForAgents
	// (readOnlyForUser). Absent means the write lend is as wide as the lend.
	SharedWriteForAgents map[string][]string `json:"shared_write_for_agents,omitempty"`
	// Lending is the owner's STANDING answer to "may this key be lent at
	// all": LendNone, LendRead, LendAny, or empty.
	//
	// The lists above are a decision about an occasion; this is a decision
	// about the key. Without it the only place to say "I would never lend
	// this one" was inside a share flow, which asked again on every share and
	// where one careless pass lends something that should never have left.
	//
	// Empty means not decided, which behaves as LendAny: a policy that
	// defaulted to refusing would silently revoke every lend already made the
	// moment this field existed. It reads as "Not set" on the credential list
	// so the undecided ones are visible rather than merely permissive.
	//
	// Enforced where the lists are WRITTEN, so the agent's rows, the pickers,
	// the fan-out and the ledger cannot each hold a different opinion. And
	// tightening it reaches what already happened: a policy saying nobody,
	// over a key two people hold, would be a rule about the future pretending
	// to be a rule.
	Lending string `json:"lending,omitempty"`
	// ApprovedToolBindings is the authoritative "declaring tools" allowlist for a
	// SECURED credential — the tools an admin has approved to bind (fetch_via /
	// api-mode) and thereby dispatch through it. This is what makes access follow
	// TOOL scope: whoever has an approved tool scoped can use the cred through it,
	// secret server-side. A tool not listed can't newly bind the secured cred at
	// authoring time. Empty / ignored on Open creds. See
	// docs/design/secured-credential-tool-binding.md.
	ApprovedToolBindings []string `json:"approved_tool_bindings,omitempty"`
	// RevokedToolBindings are TOMBSTONES: tools an admin explicitly revoked. They
	// are the reason dispatch enforcement needs no eager backfill — a legacy
	// declaring tool that predates the binding record is grandfathered (auto-
	// approved) on its first dispatch, but a tombstoned tool is refused instead of
	// re-grandfathered, so revocation survives. Cleared when a binding is
	// re-approved.
	RevokedToolBindings []string `json:"revoked_tool_bindings,omitempty"`
	// AllowedMethods restricts which HTTP methods the LLM may use
	// against this credential. Empty/nil = all methods allowed
	// (legacy behavior). Set to ["GET","HEAD"] for a read-only
	// credential. Method check happens before any URL or auth work.
	AllowedMethods []string `json:"allowed_methods,omitempty"`
	// ReadCalls are the calls through this credential that only read although
	// they are sent as a write: a search posted as a POST, as Jira's is. Each
	// is "METHOD /path", matched segment by segment, "*" for one segment and
	// "**" at the end for the rest. The credential owner's to set
	// (SetReadCalls, AddReadCalls), never a tool's: somebody this key is lent
	// to for reads could otherwise write a tool that calls its write a read.
	// GET, HEAD and OPTIONS read without being listed (credentialCallReads).
	ReadCalls []string `json:"read_calls,omitempty"`
	// DeniedURLPatterns is a blacklist applied AFTER AllowedURLPattern.
	// Useful for "give it Vapi but never the billing endpoints" —
	// allow=https://api.vapi.ai/** + deny=https://api.vapi.ai/billing/**.
	// Glob shape matches AllowedURLPattern (* = single segment, ** = any).
	DeniedURLPatterns []string `json:"denied_url_patterns,omitempty"`
	// MaxCallsPerDay caps successful calls in a rolling 24-hour
	// window, counted from the audit log. 0 = unlimited (legacy).
	// When the cap is hit the dispatcher rejects with a clear "daily
	// cap of N reached for <name>" error so the operator sees it.
	MaxCallsPerDay int `json:"max_calls_per_day,omitempty"`
	// OAuth2 (Type == "oauth2"). Grant selects the flow; the encrypted
	// secret holds the grant's sensitive material (client_secret for
	// client_credentials, RSA private key for jwt_bearer, refresh token for
	// refresh_token). The minted access token is stored encrypted + cached
	// (apiclient TokenStore) and injected as Authorization: Bearer. See
	// secure_api_oauth.go.
	Grant        string `json:"grant,omitempty"`         // client_credentials | jwt_bearer | refresh_token | authorization_code
	AuthorizeURL string `json:"authorize_url,omitempty"` // authorization_code: the provider's consent (authorize) endpoint
	TokenURL     string `json:"token_url,omitempty"`     // OAuth token endpoint (https)
	ClientID     string `json:"client_id,omitempty"`     // client_credentials / refresh_token / password
	Username     string `json:"username,omitempty"`      // password grant: resource-owner username (config, not secret)
	Scope        string `json:"scope,omitempty"`         // requested scopes (space-separated)
	JWTIssuer    string `json:"jwt_issuer,omitempty"`    // jwt_bearer: iss claim
	JWTSubject   string `json:"jwt_subject,omitempty"`   // jwt_bearer: sub claim (optional)
	JWTAudience  string `json:"jwt_audience,omitempty"`  // jwt_bearer: aud (defaults to token_url)
	JWTKeyID     string `json:"jwt_key_id,omitempty"`    // jwt_bearer: kid header (optional)
	// ClientAuth is how a client_credentials sign-in proves the client: ""
	// with its client secret (HTTP Basic), or "private_key_jwt" with a
	// certificate, the secret then holding its key and certificate (PEM),
	// sent as a signed client assertion (core/clientcert).
	ClientAuth string `json:"client_auth,omitempty"`
	// CredScope selects whose secret a request uses:
	//   "" / "shared" — one deployment secret (the admin's), used for every
	//     user's calls (the legacy/default behavior). Right for a shared service
	//     account or a public-ish corporate read API.
	//   "per_user" — each user supplies + stores their OWN secret (key/token),
	//     entered on their Account page. The dispatch loads the CALLING user's
	//     secret (sess.Username); calls error until that user has set theirs.
	//     Right for "act as yourself" — per-user attribution, native permissions,
	//     bounded blast radius. The admin configures everything EXCEPT the secret.
	CredScope  string    `json:"cred_scope,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at,omitempty"`

	// Pending is a computed (non-persisted) flag set by List() for an
	// oauth2 credential whose secret is still the "(pending)" draft
	// placeholder — i.e. Builder authored the config but the admin
	// hasn't filled in the client secret yet. Drives the "needs secret"
	// badge in the admin UI.
	Pending bool `json:"pending,omitempty"`
}

// secureCredSecretKey is the DB key under which the encrypted secret
// for a named credential lives. Kept separate from the metadata key
// so listing credentials doesn't pull encrypted blobs into memory.
func secureCredSecretKey(name string) string { return name + "__secret" }

// credStoreKey is the DB metadata key for a credential. A GLOBAL credential
// (owner == "") keys by its bare name — unchanged, backward-compatible. A
// USER-OWNED credential keys by an "@u:<owner>:<name>" tuple: "@" and ":" can't
// appear in a credential name (lowercase/digits/underscore only), so a user
// credential never collides with a global one, users never collide with each
// other, and List() (global) skips the "@"-prefixed keys. The per-user SECRET
// of a hybrid (cred_scope=per_user) GLOBAL credential is a separate mechanism
// (secureCredUserSecretKey / __usecret__<user> on the bare name) — a user-owned
// credential is the whole record in the user's namespace, secret included.
func credStoreKey(owner, name string) string {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return name
	}
	return "@u:" + owner + ":" + name
}

// securePasswordKey is the DB key for the SECOND secret of an oauth2 password
// grant: the resource-owner password. Kept separate from __secret (which holds
// the client_secret) so the two secrets never share a blob (Option B). Only
// the password grant uses it.
func securePasswordKey(name string) string { return name + "__password" }

// SavePassword stores (or, on empty, preserves) the oauth2 password-grant
// resource-owner password. Mirrors Save's "empty means keep existing"
// semantics so an admin editing config without re-typing the password keeps
// it. Encrypted at rest like the primary secret.
func (s *SecureAPI) SavePassword(name, password string) error {
	if !s.ready() || name == "" {
		return fmt.Errorf("name required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(password) == "" {
		return nil // keep existing (or none yet)
	}
	s.db.CryptSet(secureAPITable, securePasswordKey(name), password)
	return nil
}

// loadPassword reads the decrypted password-grant password. Mirrors loadSecret.
func (s *SecureAPI) loadPassword(name string) (string, bool) {
	if !s.ready() {
		return "", false
	}
	var p string
	ok := s.db.Get(secureAPITable, securePasswordKey(name), &p)
	return p, ok
}

// SecureAPIAuditEntry is one row in the audit log. Kept short to
// avoid bloating storage; the full response body is NOT recorded.
type SecureAPIAuditEntry struct {
	CredentialName string `json:"credential_name"`
	// Owner is the credential's namespace — empty for a GLOBAL credential, the
	// username for a USER-OWNED one. It is what makes the audit ring's key
	// unique: without it, a global "vapi" and alice's own "vapi" both wrote to
	// the bare-name ring, so one user's dispatch ledger showed another user's
	// calls (and the daily-cap counter counted across users). Keyed the same
	// way credentials themselves are — credStoreKey(Owner, CredentialName).
	Owner string `json:"owner,omitempty"`
	// DispatchedBy is the session user who actually made the call, which is a
	// different question from Owner: Owner is whose NAMESPACE the credential
	// lives in, DispatchedBy is whose hands were on it.
	//
	// They are the same person for every user-owned credential today, because
	// UserMayUse admits only the owner. The moment a credential can be lent to
	// somebody else, that stops being true, and a ledger that records only the
	// namespace would attribute a colleague's write to the owner with no way to
	// tell them apart. The field exists before the sharing does, so the ledger
	// is already answering "who" when the answer stops being obvious.
	//
	// For a GLOBAL credential the answer was never obvious: every user of the
	// deployment dispatches through the same bare-name ring, and until now the
	// rows said what was sent and not by whom.
	//
	// Empty means unattributed — a row written before this field existed, or a
	// call with no tool session behind it (a render, a boot-time probe). Absence
	// is not evidence that the owner made the call.
	DispatchedBy string `json:"dispatched_by,omitempty"`
	// Agent is the agent whose turn made the call (ToolSession.AgentID), so
	// an agent's own credential use can be read back: the agent's Security
	// page, Activity. Empty is a row written before this field existed, or a
	// call no agent made; it is shown as "not recorded", never guessed.
	Agent         string    `json:"agent,omitempty"`
	Method        string    `json:"method"`
	URL           string    `json:"url"`
	Status        int       `json:"status"`
	ResponseBytes int       `json:"response_bytes"`
	Timestamp     time.Time `json:"timestamp"`
	Error         string    `json:"error,omitempty"`
}

// secureAPIMaxResponseBytes caps response bodies returned to the
// LLM as text directly (no pipe). 256KB ≈ ~64K tokens — generous
// for most APIs but leaves room for prompt + tool history within
// a 200K-class context window. Use save_to for large binary
// content; use response_pipe in api-mode tool defs to jq-filter
// large JSON down to needed fields before context.
func secureAPIMaxResponseBytes() int { return TuneInt("tune_secure_api_max_response_bytes") }

// secureAPICutNote follows a response body cut at the text cap. Narrowing
// fits a long list; it cannot help a response that carries a file inline
// (audio, an image as base64), which was cut the same way every call.
const secureAPICutNote = "\n... [TRUNCATED: the response exceeded the 256KB cap and was cut, so what is above is incomplete. A long list: narrow the request (pagination or limit params, filters on the API side) or project it with response_pipe. A file carried inline (audio, an image, a document as base64): narrowing cannot help, the tool has to write the whole response to a file instead (a script tool, or save_to on a direct fetch).]"

// secureAPIMaxResponseBytesForPipe is the higher input cap used
// when the caller has a response_pipe configured. The pipe will
// project the response down to a small output, so reading more
// of it doesn't bloat the LLM's context. This is what enables
// list-style endpoints (Vapi /call?limit=50, etc.) to be safely
// jq-filtered to {id, status, cost} projections — without this,
// the prior 256KB read cap truncated the JSON mid-string and jq
// would fail with "Unfinished string at EOF".
func secureAPIMaxResponseBytesForPipe() int {
	return TuneInt("tune_secure_api_max_response_bytes_pipe")
}

// secureAPIMaxSaveBytes caps response bodies written to the
// workspace via save_to. Higher than the text cap because the
// LLM never reads the bytes — they go straight to disk and the
// LLM only sees a short metadata line. 100MB covers most
// generated audio (10+ minutes of ElevenLabs MP3), short videos,
// PDFs, etc. Larger downloads are still within the workspace
// disk-quota footprint so they don't escape the sandbox.
func secureAPIMaxSaveBytes() int64 { return int64(TuneInt("tune_secure_api_max_save_bytes")) }

// scriptReadsArg marks a call a script made (fetch_via, or a fetch routed
// through a credential): a body over the read cap is an error naming save_to,
// never a silently cut body.
const scriptReadsArg = "__script_reads"

// secureAPIRequestTimeout caps wall-clock time per call.
func secureAPIRequestTimeout() time.Duration {
	return TuneDuration("tune_secure_api_request_timeout")
}

// auditRingSize is the per-credential audit-log retention. Older
// entries are dropped FIFO.
func auditRingSize() int { return TuneInt("tune_secure_api_audit_ring_size") }

func init() {
	RegisterTunable(TunableSpec{Key: "tune_secure_api_max_response_bytes", Category: "Integrations", Label: "SecureAPI response byte cap", Help: "Max response body returned directly to the LLM as text (no response pipe).", Kind: KindInt, Default: 262144, Min: 16384, Max: 4194304})
	RegisterTunable(TunableSpec{Key: "tune_secure_api_max_response_bytes_pipe", Category: "Integrations", Label: "SecureAPI response byte cap (piped)", Help: "Higher response read cap used when a response_pipe is configured.", Kind: KindInt, Default: 4194304, Min: 262144, Max: 67108864})
	RegisterTunable(TunableSpec{Key: "tune_secure_api_max_save_bytes", Category: "Integrations", Label: "SecureAPI save byte cap", Help: "Max response body written to the workspace via save_to.", Kind: KindInt, Default: 104857600, Min: 1048576, Max: 1073741824})
	RegisterTunable(TunableSpec{Key: "tune_secure_api_upload_timeout", Category: "Integrations", Label: "SecureAPI upload timeout", Help: "Wall-clock cap for a streaming file upload through a credential.",
		Detail: "Separate from the request timeout: a file takes as long as the link allows.", Kind: KindSeconds, Default: 300, Min: 30, Max: 3600})
	RegisterTunable(TunableSpec{Key: "tune_secure_api_request_timeout", Category: "Integrations", Label: "SecureAPI request timeout", Help: "Wall-clock cap per SecureAPI call.", Kind: KindSeconds, Default: 30, Min: 5, Max: 300})
	RegisterTunable(TunableSpec{Key: "tune_secure_api_audit_ring_size", Category: "Integrations", Label: "SecureAPI audit ring size", Help: "Per-credential audit-log retention; older entries drop FIFO.", Kind: KindInt, Default: 50, Min: 10, Max: 1000})
}

// ----------------------------------------------------------------------
// SecureAPI singleton
// ----------------------------------------------------------------------

// SecureAPI is the singleton accessor for the credential store. Holds
// a reference to the root global DB and serializes mutations under a
// single mutex.
type SecureAPI struct {
	db Database
	mu sync.Mutex
}

var (
	secureAPIInstance   *SecureAPI
	secureAPIInstanceMu sync.Mutex
)

// Secure returns the singleton SecureAPI. The DB binding is resolved
// from AuthDB() the first time it's needed and re-resolved while it's
// still nil (covers very-early-startup paths where AuthDB isn't yet
// wired). Once a non-nil DB is bound it sticks.
func Secure() *SecureAPI {
	secureAPIInstanceMu.Lock()
	defer secureAPIInstanceMu.Unlock()
	if secureAPIInstance == nil {
		secureAPIInstance = &SecureAPI{}
	}
	if secureAPIInstance.db == nil && AuthDB != nil {
		secureAPIInstance.db = AuthDB()
		// One-time cleanup: legacy "none" / "no_auth" credential
		// records were used to back the unauthenticated fetch path.
		// fetch_url now handles that natively (no credential record
		// involved), so any vestigial rows from prior versions are
		// dead weight in the admin UI. Remove them on first attach.
		secureAPIInstance.cleanupLegacyNoAuth()
		secureAPIInstance.migrateLegacyURLPatterns()
	}
	return secureAPIInstance
}

// RebindSecure drops the credential store's database binding, so the next
// Secure() binds AuthDB as it is then: for a test that swaps AuthDB and
// must not see the credentials another test saved in the one bound before.
func RebindSecure() {
	secureAPIInstanceMu.Lock()
	defer secureAPIInstanceMu.Unlock()
	if secureAPIInstance != nil {
		secureAPIInstance.db = nil
	}
}

// migrateLegacyURLPatterns retires the legacy single-glob
// AllowedURLPattern from records where its meaning is exactly
// preservable as Base URL + (empty) Allowed Endpoints — i.e. plain
// prefix globs like "https://api.github.com/**". Two overlapping
// scoping fields on one record kept misleading both LLMs and admins
// about which one applied; the admin form no longer offers the legacy
// field, and this converges old records onto the one model. Patterns
// with mid-string globs are left untouched — the runtime fallback
// still honors them. Best-effort, idempotent, runs on first attach.
func (s *SecureAPI) migrateLegacyURLPatterns() {
	if s == nil || s.db == nil {
		return
	}
	for _, c := range s.List() {
		if strings.TrimSpace(c.BaseURL) != "" {
			continue
		}
		p := strings.TrimSpace(c.AllowedURLPattern)
		base := strings.TrimSuffix(p, "/**")
		if base == p || base == "" {
			continue // not a plain prefix glob
		}
		if strings.Contains(base, "*") ||
			(!strings.HasPrefix(base, "https://") && !strings.HasPrefix(base, "http://")) {
			continue
		}
		c.BaseURL = base
		c.AllowedURLPattern = ""
		s.db.Set(secureAPITable, c.Name, c)
		Log("[secure_api] migrated credential %q: legacy allowed_url_pattern %q → base_url %q (empty Allowed Endpoints = every path under it)", c.Name, p, base)
	}
}

// ensureNoAuthCredential installs a credential literally named
// cleanupLegacyNoAuth removes any legacy "none" or "no_auth"
// credential records left over from earlier versions. The
// unauthenticated fetch path now lives entirely in fetch_url's own
// runImpl — there's no credential record to back it. Leftover rows
// would just clutter the admin UI and confuse operators.
//
// Best-effort: failures are logged at Debug and don't block startup.
// Idempotent — re-runs on every process attach.
func (s *SecureAPI) cleanupLegacyNoAuth() {
	if s == nil || s.db == nil {
		return
	}
	for _, name := range []string{"none", "no_auth"} {
		if _, ok := s.Load(name); !ok {
			continue
		}
		if err := s.Delete(name); err != nil {
			Debug("[secure_api] cleanup of legacy %q credential failed: %v", name, err)
			continue
		}
		Log("[secure_api] removed vestigial %q credential: fetch_url now handles unauthenticated HTTP directly", name)
	}
}

// ready returns true when the store has a usable DB binding.
func (s *SecureAPI) ready() bool { return s != nil && s.db != nil }

// ----------------------------------------------------------------------
// CRUD
// ----------------------------------------------------------------------

// checkConfig is Save's judgement of a credential's configuration: its type
// and what that type needs, its address, its reach. It tidies c as it goes
// (field names, Also covers). secret is the key being saved with it, "" for
// an edit that keeps the stored one.
func (s *SecureAPI) checkConfig(c *SecureCredential, secret string) error {
	if err := s.internalReachRefusal(*c); err != nil {
		return err
	}
	switch c.Type {
	case SecureCredBearer, SecureCredHeader, SecureCredQuery, SecureCredBasicAuth, SecureCredNone:
	case SecureCredFields:
		if err := checkCredFields(c); err != nil {
			return err
		}
	case SecureCredAWS:
		if err := checkAWSCredential(*c, secret); err != nil {
			return err
		}
	case SecureCredOAuth2:
		switch c.Grant {
		case OAuthGrantClientCredentials, OAuthGrantJWTBearer, OAuthGrantRefreshToken, OAuthGrantPassword:
		case "authorization_code":
			// Each person connects their own account (secure_api_authcode.go).
			// The admin form offered this grant, the whole consent flow was
			// built for it, and this switch refused it, so it could never be
			// saved.
			if err := checkAuthCodeConfig(*c); err != nil {
				return err
			}
		default:
			return fmt.Errorf("oauth2 credential needs a grant: client_credentials, jwt_bearer, refresh_token, password, or authorization_code")
		}
		if strings.TrimSpace(c.TokenURL) == "" {
			return fmt.Errorf("oauth2 credential needs a token_url (the https token endpoint)")
		}
		if !strings.HasPrefix(strings.ToLower(c.TokenURL), "https://") {
			return fmt.Errorf("oauth2 token_url must be https")
		}
		if c.Grant == OAuthGrantJWTBearer && strings.TrimSpace(c.JWTIssuer) == "" {
			return fmt.Errorf("jwt_bearer grant needs jwt_issuer (the iss claim)")
		}
		if c.Grant == OAuthGrantPassword && strings.TrimSpace(c.Username) == "" {
			return fmt.Errorf("password grant needs a username (the resource-owner username)")
		}
	default:
		return fmt.Errorf("type must be bearer, header, query, basic_auth, oauth2, fields, or none")
	}
	if (c.Type == SecureCredHeader || c.Type == SecureCredQuery) && strings.TrimSpace(c.ParamName) == "" {
		return fmt.Errorf("type %q requires a param_name", c.Type)
	}
	if strings.TrimSpace(c.BaseURL) == "" && strings.TrimSpace(c.AllowedURLPattern) == "" {
		return fmt.Errorf("a base_url (e.g. https://192.168.0.1) or an allowed_url_pattern is required")
	}
	if _, _, isConn := connAddress(*c); isConn {
		// A connection gohort opens for a tool (secure_fields.go): one
		// server and port, nothing else.
		if err := checkConnAddress(*c); err != nil {
			return err
		}
	} else if b := strings.TrimSpace(c.BaseURL); b != "" {
		if !strings.HasPrefix(strings.ToLower(b), "https://") && !strings.HasPrefix(strings.ToLower(b), "http://") {
			if c.Type == SecureCredFields {
				return fmt.Errorf("base_url must start with https:// or http://, or for a connection tls:// or starttls://")
			}
			return fmt.Errorf("base_url must start with https:// or http://")
		}
		if why := baseURLProblem(b); why != "" {
			return fmt.Errorf("base_url %s", why)
		}
	} else if !strings.HasPrefix(c.AllowedURLPattern, "https://") && !strings.HasPrefix(c.AllowedURLPattern, "http://") {
		return fmt.Errorf("allowed_url_pattern must start with http:// or https://")
	}
	var err error
	if c.AlsoCovers, err = normalizeAlsoCovers(c.AlsoCovers); err != nil {
		return err
	}
	return nil
}

// CheckConfig says whether c would save as an edit that keeps its stored
// secret, without saving it: what a proposed change is checked against
// before anyone is asked to approve it.
func (s *SecureAPI) CheckConfig(c SecureCredential) error {
	if s.ready() {
		s.reachOnSave(&c)
	}
	return s.checkConfig(&c, "")
}

// Save upserts a credential record and (re)stores its secret value
// encrypted. Validates inputs.
func (s *SecureAPI) Save(c SecureCredential, secret string) error {
	if !s.ready() {
		return fmt.Errorf("secure-api store not initialized (AuthDB unset)")
	}
	if c.appLend {
		// The copy an app run lends one person (appLent): its share lists
		// are that run's, and saving it would rewrite the owner's lends.
		return fmt.Errorf("credential %q as lent in an app run is not a record to save", c.Name)
	}
	if !validToolNameStr(c.Name) {
		return fmt.Errorf("name must be lowercase letters/digits/underscores only")
	}
	if strings.Contains(c.Name, "__") && !s.db.Get(secureAPITable, credStoreKey(c.Owner, c.Name), &SecureCredential{}) {
		// New names only: a record saved before the rule keeps being editable.
		return fmt.Errorf("a credential name cannot contain \"__\" (it is how the store names a credential's secret)")
	}
	s.reachOnSave(&c)
	if err := s.checkConfig(&c, secret); err != nil {
		return err
	}
	if c.Type == SecureCredOAuth2 {
		// Config may have changed: drop any cached client + stored token so
		// the next call rebuilds from the new config.
		invalidateOAuthClient(c.Name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Owner-aware storage key: global creds key by bare name, user-owned creds by
	// the @u:<owner>:<name> tuple. secretKey follows the same key.
	key := credStoreKey(c.Owner, c.Name)
	secretKey := secureCredSecretKey(key)
	// Preserve CreatedAt + LastUsedAt across updates.
	var existing SecureCredential
	exists := s.db.Get(secureAPITable, key, &existing)
	if exists {
		c.CreatedAt = existing.CreatedAt
		c.LastUsedAt = existing.LastUsedAt
		// Disabled + Secured are owned by the enable/disable and
		// secure/unsecure action endpoints, never the upsert form (which
		// doesn't carry those fields). Preserve them so editing a
		// credential's config can't silently re-enable or unsecure it.
		c.Disabled = existing.Disabled
		c.Secured = existing.Secured
		c.OnlyAgents = existing.OnlyAgents
		c.AdminDisabled = existing.AdminDisabled
		c.AdminLendLocked = existing.AdminLendLocked
		c.AwaitingApproval = existing.AwaitingApproval
		// The share lists belong to SetCredentialShares for the same reason
		// Disabled and Secured belong to their own setters: the upsert form
		// does not carry them, so letting the body win would silently revoke
		// every share the moment somebody edited a base URL.
		c.SharedReadOnly = existing.SharedReadOnly
		c.SharedReadWrite = existing.SharedReadWrite
		// EVERY OTHER FIELD THE UPSERT FORMS DO NOT CARRY, for that same
		// reason. The rule was stated above and then applied to two fields;
		// these four were left to be zeroed by any edit, and each one is
		// load-bearing:
		//
		//   CredScope decides WHICH KEY the secret is read from. Clearing it
		//   on a per_user credential moves the lookup from __usecret__<user>
		//   to the owner-namespaced __secret, so a key that is present and
		//   correct stops being found. It reads as "the credential has no
		//   stored secret", and the secret is still sitting there untouched.
		//
		//   SharedForAgents is the per-agent lend scope. Zeroed, a lend
		//   narrowed to one agent silently widens to every agent - a
		//   restriction lost by editing a base URL.
		//
		//   The tool-binding lists are what a secured credential is locked to.
		//   Zeroed, a secured credential is bound to nothing.
		c.CredScope = existing.CredScope
		c.SharedForAgents = existing.SharedForAgents
		c.SharedWriteForAgents = existing.SharedWriteForAgents
		c.ReadCalls = existing.ReadCalls
		c.ApprovedToolBindings = existing.ApprovedToolBindings
		c.RevokedToolBindings = existing.RevokedToolBindings
		// Lending is NOT preserved: it is ordinary config the form carries,
		// and it governs the two lists above rather than being one of them.
		// Applied right here, so tightening the policy takes back the lends it
		// now forbids instead of leaving a rule that contradicts the record
		// under it.
		if dropped := applyLendingPolicy(&c); len(dropped) > 0 {
			Log("[secure_api] %q set credential %q to %q: %s no longer have it",
				c.Owner, c.Name, lendingLabel(c.Lending), strings.Join(dropped, ", "))
		}
		// Tokens and per-person keys given for the old address do not travel
		// to the new one: every user's refresh token and pasted key, and the
		// cached machine token, would otherwise be sent to whatever host an
		// edit named next. The people reconnect; the machine token re-mints.
		if credDestinationMoved(existing, c) {
			s.forgetPerPersonSecrets(key)
		}
	} else {
		c.CreatedAt = time.Now()
	}
	// An authorization_code credential is per-user by nature: each person's
	// own token is what it sends, and the consent flow serves only per-user
	// credentials. Set here, after the preservation above, so an edit that
	// switches a credential to this grant cannot leave it unconnectable.
	if c.IsAuthCode() {
		c.CredScope = "per_user"
	}
	// A field credential's secret is its secret fields' values, as one JSON
	// object: the ones given over the ones kept. Nothing is kept for a
	// credential moved to another server, whoever owns it: those values were
	// given for the old one.
	if c.Type == SecureCredFields {
		var prev string
		if exists && !credDestinationMoved(existing, c) {
			s.db.Get(secureAPITable, secretKey, &prev)
		}
		merged, err := mergeFieldSecrets(c, prev, secret)
		switch {
		case err == nil:
		case exists && len(fieldSecrets(prev)) == 0 && len(fieldSecrets(secret)) == 0:
			// An edit that gives no values, to one with none kept (a draft
			// still waiting, a disconnected one, or one just moved to
			// another server, whose old values are not carried): the edit
			// is kept and it waits for its values under Connected
			// accounts, as a key does.
			merged = "(pending)"
		case exists && prev == "":
			return fmt.Errorf("%w: it now goes to another server, so its secret values are given again", err)
		default:
			return err
		}
		s.db.Set(secureAPITable, key, c)
		s.db.CryptSet(secureAPITable, secretKey, merged)
		return nil
	}
	// Type "none" carries no secret. Persist a placeholder so the
	// dispatch path's loadSecret check still finds something (and
	// can short-circuit safely), and skip all the secret-required
	// branching below.
	if c.Type == SecureCredNone {
		s.db.Set(secureAPITable, key, c)
		s.db.CryptSet(secureAPITable, secretKey, "(none)")
		return nil
	}
	// The machine's AWS identity is resolved at each call, never stored: a
	// placeholder stands where a key pair would, as for "none".
	if c.Type == SecureCredAWS && c.AWSMachine {
		s.db.Set(secureAPITable, key, c)
		s.db.CryptSet(secureAPITable, secretKey, awsMachineSecret)
		return nil
	}
	// Turned from the machine to a key pair, it has none to keep.
	if c.Type == SecureCredAWS && strings.TrimSpace(secret) == "" {
		var prev string
		if s.db.Get(secureAPITable, secretKey, &prev) && prev == awsMachineSecret {
			return fmt.Errorf("credential %q signed as the machine and has no key pair to keep: give one, ACCESS_KEY_ID:SECRET_ACCESS_KEY", c.Name)
		}
	}
	// Secret is required on first save, optional on update — empty
	// secret on update means "leave the existing encrypted value in
	// place." Lets the operator change the URL pattern, description,
	// or other metadata without re-pasting the key on every edit.
	if strings.TrimSpace(secret) == "" {
		// A public OAuth client (PKCE) has no client secret; the code
		// exchange sends one only when it is set.
		if !exists && c.IsAuthCode() {
			s.db.Set(secureAPITable, key, c)
			return nil
		}
		if !exists {
			return fmt.Errorf("secret value is required for new credentials")
		}
		// A user-owned credential repointed at another server, or given one
		// more, keeps nothing: the stored key was entered for the old
		// address, and keeping it would let an edit (or an agent's proposed
		// edit) send it anywhere. It is dropped and the edit kept, so the
		// credential waits for its key under Connected accounts. Refusing
		// the edit instead left no way to make it: the edit form has no key
		// field. Global credentials are written by an administrator only.
		if c.Owner != "" && credDestinationMoved(existing, c) {
			s.db.Unset(secureAPITable, secretKey)
			s.db.Set(secureAPITable, key, c)
			return nil
		}
		var existingSecret string
		if !s.db.Get(secureAPITable, secretKey, &existingSecret) || existingSecret == "" {
			return fmt.Errorf("secret value is required (no existing secret to preserve)")
		}
		// Keep existing secret; just upsert the metadata record.
		s.db.Set(secureAPITable, key, c)
		return nil
	}
	s.db.Set(secureAPITable, key, c)
	s.db.CryptSet(secureAPITable, secretKey, secret)
	return nil
}

// contentRefusalMarkers are what a provider's refusal body says when it
// declined the content of a request under a content, safety or usage policy.
var contentRefusalMarkers = []string{
	"prohibited", "content_blocked", "content blocked", "content_filter", "content filter",
	"safety", "moderation", "usage policy", "use policy", "content policy",
	"input blocked", "prompt blocked", "blocked by", "responsible ai",
}

// serverReason is the reason a 4xx body gives in words, or "" when it gives
// none: the first of message, detail, error_description or error (as text,
// or the message inside an error object) that says more than a status
// phrase such as "Bad Request".
func serverReason(body []byte) string {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	for _, k := range []string{"message", "detail", "error_description", "error"} {
		v := m[k]
		if o, ok := v.(map[string]any); ok {
			v = o["message"]
		}
		r, _ := v.(string)
		r = strings.TrimSpace(r)
		if len(r) < 4 || isStatusPhrase(r) {
			continue
		}
		return r
	}
	return ""
}

// isStatusPhrase reports whether s only restates an HTTP status ("Bad
// Request", "Unprocessable Entity", "400 Bad Request").
func isStatusPhrase(s string) bool {
	s = strings.ToLower(strings.Trim(strings.TrimSpace(s), ".!"))
	for code := 400; code < 600; code++ {
		t := strings.ToLower(http.StatusText(code))
		if t != "" && (s == t || s == strconv.Itoa(code)+" "+t) {
			return true
		}
	}
	switch s {
	case "error", "invalid request", "validation error", "validation failed", "request failed":
		return true
	}
	return false
}

// contentRefusal reports whether an error body is a provider declining the
// content of a request rather than its shape.
func contentRefusal(body []byte) bool {
	b := strings.ToLower(string(body))
	for _, m := range contentRefusalMarkers {
		if strings.Contains(b, m) {
			return true
		}
	}
	return false
}

// checkAuthCodeConfig is what an authorization_code credential needs before a
// person can connect: the consent page to send them to, and the client they
// consent to.
func checkAuthCodeConfig(c SecureCredential) error {
	if a := strings.ToLower(strings.TrimSpace(c.AuthorizeURL)); !strings.HasPrefix(a, "https://") {
		return fmt.Errorf("authorization_code grant needs an https authorize_url (the provider's consent page)")
	}
	if strings.TrimSpace(c.ClientID) == "" {
		return fmt.Errorf("authorization_code grant needs a client_id (the OAuth app registered with the provider)")
	}
	return nil
}

// credOrigin reduces a URL or URL pattern to its lowercased scheme://host,
// which is what decides where a secret is sent. A path change on the same
// host is not a move.
func credOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return strings.ToLower(raw)
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

// credDestinationMoved reports whether next points a credential's secret at a
// different server than prev did: its base URL, URL pattern or token endpoint
// names a new origin. A field left empty moves nothing (a form that does not
// carry it is not an edit of it).
func credDestinationMoved(prev, next SecureCredential) bool {
	moved := func(a, b string) bool {
		b = credOrigin(b)
		return b != "" && b != credOrigin(a)
	}
	if moved(prev.BaseURL, next.BaseURL) ||
		moved(prev.AllowedURLPattern, next.AllowedURLPattern) ||
		moved(prev.TokenURL, next.TokenURL) {
		return true
	}
	// A server added to AlsoCovers is a new place the secret goes; one
	// taken off is not.
	had := map[string]bool{credOrigin(prev.BaseURL): true}
	for _, o := range prev.AlsoCovers {
		had[credOrigin(o)] = true
	}
	for _, o := range next.AlsoCovers {
		if !had[credOrigin(o)] {
			return true
		}
	}
	return false
}

// normalizeAlsoCovers checks and tidies a credential's further servers: each
// a plain origin (https://host, or http:// written out), stored lower-case,
// once. A path, query or wildcard is refused rather than dropped, because a
// list that silently meant less than it said is how a key ends up somewhere
// nobody expected.
func normalizeAlsoCovers(list []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, raw := range list {
		raw = strings.TrimRight(strings.TrimSpace(raw), "/")
		if raw == "" {
			continue
		}
		lower := strings.ToLower(raw)
		if !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://") {
			return nil, fmt.Errorf("also_covers %q must start with https:// (or http:// for a plain-http server)", raw)
		}
		if why := baseURLProblem(raw); why != "" {
			return nil, fmt.Errorf("also_covers %q %s", raw, why)
		}
		u, _ := url.Parse(raw)
		if u.Path != "" || u.RawQuery != "" {
			return nil, fmt.Errorf("also_covers %q names a path: each entry is a whole server, scheme and host only (e.g. https://github.com), and covers every path on it", raw)
		}
		if o := credOrigin(raw); !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
	}
	return out, nil
}

// credentialCovers reports whether rawURL is one this credential's auth goes
// to: under its Base URL, or on a server it also covers. The one answer to
// that question, for every path that asks it (routing a plain fetch, refusing
// a raw auth header, the secured-host refusal), so they cannot disagree.
func credentialCovers(c SecureCredential, rawURL string) bool {
	if base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/"); base != "" && urlUnderBase(rawURL, base) {
		return true
	}
	return alsoCoversURL(c, rawURL)
}

// alsoCoversURL reports whether rawURL is on one of the credential's
// AlsoCovers servers: the same scheme, host and port, any path.
func alsoCoversURL(c SecureCredential, rawURL string) bool {
	if len(c.AlsoCovers) == 0 {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	origin := strings.ToLower(u.Scheme + "://" + u.Host)
	for _, o := range c.AlsoCovers {
		if strings.EqualFold(o, origin) {
			return true
		}
	}
	return false
}

// Load fetches the public metadata for a credential by name. The
// legacy alias "none" resolves to "no_auth" so an LLM (or old record)
// still using the pre-migration name finds the renamed credential
// without a hard-error; matches migrateNoneRefsInRecords on the
// stored-record side.
func (s *SecureAPI) Load(name string) (SecureCredential, bool) {
	var c SecureCredential
	if !s.ready() || name == "" {
		return c, false
	}
	if name == "none" {
		name = "no_auth"
	}
	ok := s.db.Get(secureAPITable, name, &c)
	return c, ok
}

// List returns metadata for every registered credential. Secrets are
// not included.
func (s *SecureAPI) List() []SecureCredential {
	if !s.ready() {
		return nil
	}
	var out []SecureCredential
	for _, k := range s.db.Keys(secureAPITable) {
		// Skip the per-credential secret blobs (shared __secret, password, and
		// the per-user __usecret__<user> keys) — only metadata records list. Also
		// skip user-OWNED creds (@u:<owner>:<name>): List() is the GLOBAL namespace.
		if strings.Contains(k, "__") || strings.HasPrefix(k, "@") {
			continue
		}
		var c SecureCredential
		if s.db.Get(secureAPITable, k, &c) {
			out = append(out, c)
		}
	}
	return out
}

// LoadUser loads a USER-OWNED credential from owner's namespace.
func (s *SecureAPI) LoadUser(owner, name string) (SecureCredential, bool) {
	var c SecureCredential
	if !s.ready() || strings.TrimSpace(owner) == "" || name == "" {
		return c, false
	}
	ok := s.db.Get(secureAPITable, credStoreKey(owner, name), &c)
	return c, ok
}

// ListUser returns a user's OWN credentials (their namespace only).
func (s *SecureAPI) ListUser(owner string) []SecureCredential {
	if !s.ready() || strings.TrimSpace(owner) == "" {
		return nil
	}
	prefix := "@u:" + owner + ":"
	var out []SecureCredential
	for _, k := range s.db.Keys(secureAPITable) {
		if !strings.HasPrefix(k, prefix) || strings.Contains(k, "__") {
			continue
		}
		var c SecureCredential
		if s.db.Get(secureAPITable, k, &c) {
			out = append(out, c)
		}
	}
	return out
}

// DeleteUser removes a user-owned credential's metadata + secret.
func (s *SecureAPI) DeleteUser(owner, name string) error {
	if !s.ready() || strings.TrimSpace(owner) == "" || name == "" {
		return fmt.Errorf("owner and name required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := credStoreKey(owner, name)
	s.db.Unset(secureAPITable, key)
	s.db.Unset(secureAPITable, secureCredSecretKey(key))
	// The keys people put on it go with it: a credential made again under the
	// name, pointing somewhere else, must not inherit them.
	s.forgetPerPersonSecrets(key)
	// An index entry outliving its record points at nothing, which reads to a
	// recipient as access they lost rather than a credential that is gone.
	peershare.DropAll(s.db, sharedCredentialsTable, owner, name)
	return nil
}

// ListAllUserOwned returns every USER-OWNED credential across all users'
// namespaces (Owner != ""). The admin's governance view over the user plane —
// List() returns only global creds, so without this the admin is blind to
// credentials users create for themselves. Secret sub-keys are skipped (same
// "__" filter as ListUser).
func (s *SecureAPI) ListAllUserOwned() []SecureCredential {
	if !s.ready() {
		return nil
	}
	var out []SecureCredential
	for _, k := range s.db.Keys(secureAPITable) {
		if !strings.HasPrefix(k, "@u:") || strings.Contains(k, "__") {
			continue
		}
		var c SecureCredential
		if s.db.Get(secureAPITable, k, &c) {
			out = append(out, c)
		}
	}
	return out
}

// SetDisabledOwned toggles the disabled flag on a USER-OWNED credential (in the
// owner's namespace). An empty owner falls back to the global SetDisabled. This is
// the admin's revoke lever over the user plane — a hard kill that keeps the record
// (the owner still sees it) but stops it resolving.
func (s *SecureAPI) SetDisabledOwned(owner, name string, disabled bool) error {
	if strings.TrimSpace(owner) == "" {
		return s.SetDisabled(name, disabled)
	}
	if !s.ready() || name == "" {
		return fmt.Errorf("name required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := credStoreKey(owner, name)
	var c SecureCredential
	if !s.db.Get(secureAPITable, key, &c) {
		return fmt.Errorf("credential %q not found", name)
	}
	if !disabled && c.AwaitingApproval {
		return fmt.Errorf("credential %q is waiting for an administrator to approve it", name)
	}
	if !disabled && c.AdminDisabled {
		return fmt.Errorf("an administrator switched credential %q off: ask them to enable it", name)
	}
	c.Disabled = disabled
	s.db.Set(secureAPITable, key, c)
	return nil
}

// AdminSetDisabledOwned is an administrator switching a user's own credential
// off or on. Off holds until an administrator turns it on again: the owner's
// own switch cannot.
func (s *SecureAPI) AdminSetDisabledOwned(owner, name string, disabled bool) error {
	return s.mutateOwned(owner, name, func(c *SecureCredential) {
		c.Disabled, c.AdminDisabled = disabled, disabled
		if !disabled {
			c.AwaitingApproval = false // enabling one that waited approves it
		}
	})
}

// HoldForApproval holds a user's own credential off until an administrator
// approves it (AwaitingApproval): what a new one gets while personal
// credentials need approval.
func (s *SecureAPI) HoldForApproval(owner, name string) error {
	return s.mutateOwned(owner, name, func(c *SecureCredential) {
		c.Disabled, c.AdminDisabled, c.AwaitingApproval = true, true, true
	})
}

// AdminRevokeShares stops every lend of a user's credential and holds it
// stopped: the owner cannot lend it again until an administrator allows it.
func (s *SecureAPI) AdminRevokeShares(owner, name string) error {
	if err := s.SetCredentialShares(owner, name, nil, nil); err != nil {
		return err
	}
	return s.mutateOwned(owner, name, func(c *SecureCredential) { c.AdminLendLocked = true })
}

// AdminAllowLending lifts an administrator's hold on lending a credential.
func (s *SecureAPI) AdminAllowLending(owner, name string) error {
	return s.mutateOwned(owner, name, func(c *SecureCredential) { c.AdminLendLocked = false })
}

// mutateOwned is mutateCred for a user's own credential.
func (s *SecureAPI) mutateOwned(owner, name string, fn func(*SecureCredential)) error {
	if !s.ready() || strings.TrimSpace(owner) == "" || name == "" {
		return fmt.Errorf("owner and name required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := credStoreKey(owner, name)
	var c SecureCredential
	if !s.db.Get(secureAPITable, key, &c) {
		return fmt.Errorf("credential %q not found", name)
	}
	fn(&c)
	s.db.Set(secureAPITable, key, c)
	return nil
}

// Resolve returns the credential a tool reference `name` maps to for session user
// `user`: the user's OWN credential shadows a global one of the same name (their
// namespace wins), else the global credential. Empty user → global only.
func (s *SecureAPI) Resolve(name, user string) (SecureCredential, bool) {
	return s.ResolveIn(name, user, "")
}

// ResolveIn is Resolve for a caller that knows which agent it is running. A
// lend narrowed to one agent resolves there and nowhere else.
func (s *SecureAPI) ResolveIn(name, user, agentID string) (SecureCredential, bool) {
	if strings.TrimSpace(user) != "" {
		if c, ok := s.LoadUser(user, name); ok {
			// A personal draft never finished (no key) must not hide a
			// working credential of the same name: it can do nothing, and
			// resolving to it turned every call into "no stored secret" while
			// the working key sat unreachable, with nothing edited to explain
			// it. Builder no longer drafts over a working name; this covers
			// the drafts made before it stopped.
			if g, ok := s.workingGlobalBehindDraft(c, user, name); ok {
				return g, true
			}
			return c, true
		}
		// Then one somebody lent them. After their own, because a name they
		// chose should mean their own key; before the global, because a
		// colleague handing you a credential is the more specific answer.
		if c, owners := s.resolveShared(name, user, agentID); len(owners) == 1 {
			// A deployment credential of the same name that this user may
			// use is not taken over by a lend. Lending needs no acceptance,
			// so a lend named like it would have sent their calls (and their
			// request bodies) through the lender's key and host instead.
			if g, ok := s.Load(name); ok && s.UserMayUse(g, user) {
				if _, seen := shadowNoted.LoadOrStore("lend\x00"+user+"\x00"+name, true); !seen {
					Log("[secure_api] %s was lent a credential named %q by %s, the name of a deployment credential: using the deployment's", user, name, c.Owner)
				}
				return g, true
			}
			return c, true
		} else if len(owners) > 1 {
			// Two people lent this user a credential of the same name. Picking
			// one would post as the wrong person, which is the exact harm the
			// read/write split exists to prevent, so nothing resolves and the
			// dispatch path says whose keys collided.
			Log("[secure_api] %q is shared with %q by %s: ambiguous, refusing to pick one",
				name, user, strings.Join(owners, " and "))
			return SecureCredential{}, false
		}
	}
	return s.Load(name)
}

// shadowNoted keeps the "personal draft is hiding a working credential" line to
// one per user and name, since resolution runs on every call.
var shadowNoted sync.Map

// workingGlobalBehindDraft returns the deployment credential of this name when
// the user's own record is an unfinished draft (no key stored) and the
// deployment's is enabled with its key.
func (s *SecureAPI) workingGlobalBehindDraft(own SecureCredential, user, name string) (SecureCredential, bool) {
	if own.IsPerUser() || own.Type == SecureCredNone || !s.draftPending(credStoreKey(user, name), own.Type) {
		return SecureCredential{}, false
	}
	g, ok := s.Load(name)
	if !ok || g.Disabled {
		return SecureCredential{}, false
	}
	if _, _, hasSecret := s.CredentialStatusOwned("", name); !hasSecret && g.Type != SecureCredNone {
		return SecureCredential{}, false
	}
	if _, seen := shadowNoted.LoadOrStore(user+"\x00"+name, true); !seen {
		Log("[secure_api] %s has an unfinished personal credential %q with no key; using the deployment's working %q instead (delete the personal one under Extensions > Integrations)", user, name, name)
	}
	return g, true
}

// PerUserConnection describes one per_user credential's state for a given user —
// for the Account page. Never carries the secret value.
type PerUserConnection struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Connected   bool   `json:"connected"`
	OAuth       bool   `json:"oauth"` // true → connect via the consent flow (Connect button), false → paste a key
	// Kind identifies which subsystem owns this connection so the Account panel
	// routes Connect/Disconnect correctly: "" (SecureAPI, the default) or "mcp"
	// (a per-user OAuth MCP server). ConnectURL, when set, is the ABSOLUTE
	// consent path for OAuth kinds that don't use the default SecureAPI
	// route — absolute because the panel that renders it is not on the
	// account page, and a relative one resolved against whatever page
	// happened to be showing it.
	Kind       string `json:"kind,omitempty"`
	ConnectURL string `json:"connect_url,omitempty"`
	// Secured is the lock as it applies to THIS user, and AdminSecured says
	// whether the deployment set it — which is what tells the panel whether the
	// switch is theirs to move. A user may tighten their own key; they may not
	// lift a lock the admin put on the credential.
	Secured      bool `json:"secured"`
	AdminSecured bool `json:"admin_secured"`
	// Owner is whose credential a connKindLent entry is: the person who lent
	// it, which the save names so two people's "jira" never mix.
	Owner string `json:"owner,omitempty"`
	// Fields is a fields credential's form (SetOwnedFields), secrets by
	// name only.
	Fields []CredField `json:"fields,omitempty"`
}

// PerUserConnectionsFor returns the per_user credentials a user can connect, each
// flagged connected/not + whether it's OAuth (consent) vs a pasted key. Disabled
// credentials are omitted. Used by the Account page's Connected-accounts section.
func (s *SecureAPI) PerUserConnectionsFor(user string) []PerUserConnection {
	var out []PerUserConnection
	for _, c := range s.List() {
		if !c.IsPerUser() || c.Disabled {
			continue
		}
		out = append(out, PerUserConnection{
			Name:         c.Name,
			Description:  c.Description,
			Connected:    s.UserConnected(c, user),
			OAuth:        c.IsAuthCode(),
			Secured:      s.EffectiveSecured(c, user),
			AdminSecured: c.Secured,
		})
	}
	return out
}

// A credential has two halves, and the Extensions page keeps them apart: its
// CONFIGURATION (what the API is, how the key attaches, which agents may reach
// it, who it is lent to) lives under API credentials, and its KEY lives under
// Connected accounts beside every other key and sign-in the user holds. These
// two methods are the Connected-accounts side of a user's OWN credentials; the
// deployment's per-user ones go through PerUserConnectionsFor and
// SaveUserSecret.

// ConnKindOwn marks a PerUserConnection that is one of the user's own
// credentials. A user-owned and a deployment credential may share a name (they
// live in different namespaces), so the panel sends the kind back with a save
// and the handler routes on it.
const ConnKindOwn = "own"

// connKindLent marks a credential somebody lent the user: they can connect
// their own key on it, and every call to it then goes out as them. Unexported
// to keep core's names down; the account page and the panel's script match
// the value "lent".
const connKindLent = "lent"

// LentConnectionsFor is every key-based credential lent to user, whatever
// agent the lend was made for, as a connection they can put their own key on
// (SaveSharedAccount). An OAuth one is not listed: its calls already go out
// with the person's own sign-in.
func (s *SecureAPI) LentConnectionsFor(user string) []PerUserConnection {
	if !s.ready() || strings.TrimSpace(user) == "" {
		return nil
	}
	var out []PerUserConnection
	for _, ref := range peershare.List(s.db, sharedCredentialsTable, user) {
		c, ok := s.LoadUser(ref.Owner, ref.ID)
		if !ok || c.Disabled || c.Type == SecureCredNone || c.IsAuthCode() || !lentTo(c, user) {
			continue
		}
		_, has := s.recipientOwnSecret(c, user)
		out = append(out, PerUserConnection{
			Name: c.Name,
			Description: "Lent to you by " + c.Owner + "; its calls go to " + lentDestination(c) + ". Connect your own key and every call to it goes out as you, reads included: " +
				"you may then find less than you did, because it was reading with " + c.Owner + "'s access. A write through it needs your own.",
			Connected: has,
			Kind:      connKindLent,
			Owner:     c.Owner,
		})
	}
	// And the ones an app of somebody else's lends them, which are no record
	// of a lend: the app's runs lend them as it says (appLent).
	if appLendsFn != nil {
		listed := map[string]bool{}
		for _, o := range out {
			listed[o.Owner+"\x00"+o.Name] = true
		}
		for _, l := range appLendsFn(user) {
			if listed[l[0]+"\x00"+l[1]] {
				continue
			}
			c, ok := s.LoadUser(l[0], l[1])
			if !ok || c.Disabled || c.Type == SecureCredNone || c.IsAuthCode() {
				continue
			}
			listed[l[0]+"\x00"+l[1]] = true
			_, has := s.storedOwnSecret(c, user)
			out = append(out, PerUserConnection{
				Name: c.Name,
				Description: c.Owner + "'s, used by their app " + l[2] + "; its calls go to " + lentDestination(c) + ". Connect your own key and every call to it from there goes out as you, reads included. " +
					"A write through it needs your own, unless " + c.Owner + " lends it for writes.",
				Connected: has,
				Kind:      connKindLent,
				Owner:     c.Owner,
			})
		}
	}
	return out
}

// OwnConnectionsFor lists a user's own credentials that take a key, each with
// whether one is stored. A no-auth credential has nothing to connect and is
// left out.
func (s *SecureAPI) OwnConnectionsFor(user string) []PerUserConnection {
	var out []PerUserConnection
	for _, c := range s.ListUser(user) {
		if c.Type == SecureCredNone {
			continue
		}
		_, _, has := s.CredentialStatusOwned(user, c.Name)
		conn := PerUserConnection{
			Name:        c.Name,
			Description: c.Description,
			Connected:   has,
			Kind:        ConnKindOwn,
			Secured:     c.Secured,
		}
		if c.Type == SecureCredFields {
			// Its form, a line per field: a setting with its value, a
			// secret by name only (a stored field never holds one).
			conn.Fields = append([]CredField(nil), c.Fields...)
		}
		out = append(out, conn)
	}
	return out
}

// SetOwnedSecret sets the key on one of the user's own credentials, or clears
// it when secret is blank, leaving the configuration alone. Saving a key onto
// an unfinished draft (disabled, no key yet) also switches it on, the same as
// finishing it from the edit form does: otherwise the key saves and the
// credential stays silently off.
func (s *SecureAPI) SetOwnedSecret(owner, name, secret string) error {
	if !s.ready() {
		return fmt.Errorf("secure-api store not initialized (AuthDB unset)")
	}
	c, ok := s.LoadUser(owner, name)
	if !ok {
		return fmt.Errorf("no such credential")
	}
	if c.Type == SecureCredNone {
		return fmt.Errorf("%s is a public API and takes no key", name)
	}
	c.Owner = owner
	if strings.TrimSpace(secret) != "" && c.Type == SecureCredFields {
		return fmt.Errorf("%s is made of fields: its values are set each in its own field, under Connected accounts", name)
	}
	if strings.TrimSpace(secret) == "" {
		s.mu.Lock()
		s.db.Unset(secureAPITable, secureCredSecretKey(credStoreKey(owner, name)))
		s.mu.Unlock()
		return nil
	}
	_, wasEnabled, hadSecret := s.CredentialStatusOwned(owner, name)
	if err := s.Save(c, secret); err != nil {
		return err
	}
	if !wasEnabled && !hadSecret {
		return s.SetDisabledOwned(owner, name, false)
	}
	return nil
}

// SetOwnedFields sets the values of one of owner's fields credentials, as
// its form under Connected accounts gives them: a setting's value as typed,
// a secret's when one is typed (a blank one keeps what is saved). Every
// secret field must end with a value. A draft waiting for its values goes
// live, as SetOwnedSecret does for a key.
func (s *SecureAPI) SetOwnedFields(owner, name string, values map[string]string) error {
	if !s.ready() {
		return fmt.Errorf("secure-api store not initialized (AuthDB unset)")
	}
	c, ok := s.LoadUser(owner, name)
	if !ok {
		return fmt.Errorf("no such credential")
	}
	if c.Type != SecureCredFields {
		return fmt.Errorf("%s takes one key, not fields", name)
	}
	c.Owner = owner
	given := map[string]string{}
	for k, v := range values {
		i := -1
		for j := range c.Fields {
			if c.Fields[j].Name == k {
				i = j
			}
		}
		switch {
		case i < 0:
			return fmt.Errorf("%s has no field %q", name, k)
		case c.Fields[i].Secret:
			if strings.TrimSpace(v) != "" {
				given[k] = v
			}
		default:
			c.Fields[i].Value = strings.TrimSpace(v)
		}
	}
	// Here, unlike an edit of its configuration, every secret ends with a
	// value: one typed now, or one saved before.
	kept := map[string]string{}
	if stored, ok := s.loadSecret(credStoreKey(owner, name)); ok {
		kept = fieldSecrets(stored)
	}
	for _, f := range c.Fields {
		if f.Secret && given[f.Name] == "" && kept[f.Name] == "" {
			name := f.Label
			if name == "" {
				name = f.Name
			}
			return fmt.Errorf("give a value for %s", name)
		}
	}
	b, _ := json.Marshal(given)
	_, wasEnabled, hadSecret := s.CredentialStatusOwned(owner, name)
	if err := s.Save(c, string(b)); err != nil {
		return err
	}
	if _, _, has := s.CredentialStatusOwned(owner, name); has && !wasEnabled && !hadSecret {
		return s.SetDisabledOwned(owner, name, false)
	}
	return nil
}

// ListWithPending is List() plus the computed "needs secret" flag on each
// authenticated credential (an unfinished draft still holding the "(pending)"
// placeholder secret). It reads + decrypts the secret per credential, so it is
// the ADMIN-facing variant ONLY — the hot tool-building path (BuildTools) uses
// plain List() to avoid that per-credential read.
func (s *SecureAPI) ListWithPending() []SecureCredential {
	creds := s.List()
	for i := range creds {
		creds[i].Pending = s.draftPending(creds[i].Name, creds[i].Type)
	}
	return creds
}

// draftPending reports whether an authenticated credential still holds the
// "(pending)" placeholder secret (config authored by Builder, secret not yet
// supplied by the admin). Generalizes the old oauth-only check to every type
// — drives the "NEEDS SECRET" badge for draft_api_credential drafts too. A
// "none" credential carries no secret, so it is never pending.
func (s *SecureAPI) draftPending(name, ctype string) bool {
	if ctype == SecureCredNone {
		return false
	}
	secret, ok := s.loadSecret(name)
	return !ok || secret == "" || secret == "(pending)"
}

// SetDisabled toggles the per-credential disabled flag.
func (s *SecureAPI) SetDisabled(name string, disabled bool) error {
	if !s.ready() || name == "" {
		return fmt.Errorf("name required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var c SecureCredential
	if !s.db.Get(secureAPITable, name, &c) {
		return fmt.Errorf("credential %q not found", name)
	}
	c.Disabled = disabled
	s.db.Set(secureAPITable, name, c)
	return nil
}

// SetCostPerCall prices each call through credential name at cost dollars
// (0 untracked), from Overview > Cost by source as from its own form.
func (s *SecureAPI) SetCostPerCall(name string, cost float64) error {
	if !s.ready() || name == "" {
		return fmt.Errorf("name required")
	}
	if cost < 0 {
		return fmt.Errorf("a cost per call is not negative")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var c SecureCredential
	if !s.db.Get(secureAPITable, name, &c) {
		return fmt.Errorf("credential %q not found", name)
	}
	c.CostPerCall = cost
	s.db.Set(secureAPITable, name, c)
	return nil
}

// CredentialToolRef names one tool that declares a credential — via its api-mode
// Credential or a fetch_via:/secret: hook capability — with the agent it lives on
// (or a pool label for global tools). Lets the admin UI show what a credential is
// bound to and warn on a secured-but-unused ("dead") credential.
type CredentialToolRef struct {
	Agent string `json:"agent"`
	Tool  string `json:"tool"`
	// Via is how the tool uses the credential: "fetch_via" (server-side
	// dispatch, safe under Secured), "secret" (raw key to the script — BLOCKED
	// once secured, so such a tool must be reworked), or "api" (api-mode tool).
	Via string `json:"via,omitempty"`
}

// CredentialToolsResolver, when wired at startup (by orchestrate, which can reach
// every agent's tools + the global pool), returns every tool that declares the
// named credential. nil when orchestrate isn't loaded — callers treat nil as
// "unknown" (don't warn), not "none".
var CredentialToolsResolver func(cred string) []CredentialToolRef

// SetSecured toggles a credential's tool-locked mode: a secured credential is
// reachable only through the tools that declare it (its access follows their
// scope) — off the fetch_url auto-route and off the auto-generated catalog tool.
func (s *SecureAPI) SetSecured(name string, secured bool) error {
	if !s.ready() || name == "" {
		return fmt.Errorf("name required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var c SecureCredential
	if !s.db.Get(secureAPITable, name, &c) {
		return fmt.Errorf("credential %q not found", name)
	}
	c.Secured = secured
	s.db.Set(secureAPITable, name, c)
	return nil
}

// SetSecuredOwned is SetSecured for a USER-OWNED credential.
//
// SetSecured reads the GLOBAL key, so it could not reach a credential living in
// a user's namespace — which is why user-owned credentials had no way to be
// secured at all. Every one of them was Open, and an Open credential gets an
// auto-generated fetch_url_<name> in the catalog, so a person's own API key was
// reachable by every agent they had. The mode existed in the model and on the
// admin page; the surface where someone manages their OWN keys was the one
// surface that could not lock them down.
//
// A blank owner falls through to the global setter so callers need no branch.
func (s *SecureAPI) SetSecuredOwned(owner, name string, secured bool) error {
	if strings.TrimSpace(owner) == "" {
		return s.SetSecured(name, secured)
	}
	if !s.ready() || name == "" {
		return fmt.Errorf("name required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := credStoreKey(owner, name)
	var c SecureCredential
	if !s.db.Get(secureAPITable, key, &c) {
		return fmt.Errorf("credential %q not found", name)
	}
	c.Secured = secured
	s.db.Set(secureAPITable, key, c)
	return nil
}

// SetOnlyAgentsOwned sets which of its owner's agents may use a user-owned
// credential (OnlyAgents). Empty clears it: every agent the other rules allow.
func (s *SecureAPI) SetOnlyAgentsOwned(owner, name string, agents []string) error {
	if !s.ready() || strings.TrimSpace(owner) == "" || name == "" {
		return fmt.Errorf("owner and name required")
	}
	var clean []string
	for _, a := range agents {
		if a = strings.TrimSpace(a); a != "" && !credSliceHas(clean, a) {
			clean = append(clean, a)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := credStoreKey(owner, name)
	var c SecureCredential
	if !s.db.Get(secureAPITable, key, &c) {
		return fmt.Errorf("credential %q not found", name)
	}
	c.OnlyAgents = clean
	s.db.Set(secureAPITable, key, c)
	return nil
}

// --- secured-credential tool bindings ---------------------------------------
// The binding allowlist is how a SECURED credential's access follows TOOL scope:
// a tool must be an APPROVED binding to declare (and thus dispatch through) the
// cred. See docs/design/secured-credential-tool-binding.md. secret:<cred> is never a
// binding — that path stays hard-blocked in the authoring guard; only the
// secret-safe fetch_via / api-mode declarations are bindable.

// ToolBindingApproved reports whether tool is an approved declaring binding of
// credential cred.
func (s *SecureAPI) ToolBindingApproved(cred, tool string) bool {
	c, ok := s.Load(cred)
	if !ok {
		return false
	}
	return credSliceHas(c.ApprovedToolBindings, tool)
}

// ToolBindingRevoked reports whether an admin has explicitly REVOKED tool's
// binding to cred (a durable deny that survives edits + delete/recreate).
func (s *SecureAPI) ToolBindingRevoked(cred, tool string) bool {
	c, ok := s.Load(cred)
	if !ok {
		return false
	}
	return credSliceHas(c.RevokedToolBindings, tool)
}

// ApproveToolBinding records tool as an approved binding of cred. Under
// auto-resolve this is what declaring the cred does (no review); it's also the
// admin's "un-revoke" from the Bindings UI. Clears any revoke tombstone.
// Idempotent.
func (s *SecureAPI) ApproveToolBinding(cred, tool string) error {
	return s.mutateCred(cred, func(c *SecureCredential) {
		c.RevokedToolBindings = credSliceRemove(c.RevokedToolBindings, tool)
		if !credSliceHas(c.ApprovedToolBindings, tool) {
			c.ApprovedToolBindings = append(c.ApprovedToolBindings, tool)
		}
	})
}

// RevokeToolBinding is the admin's durable DENY: drop the approval and TOMBSTONE
// the tool so dispatch refuses it and a same-name (re)author is refused too. The
// tombstone survives edits + delete/recreate. Re-approve to undo.
func (s *SecureAPI) RevokeToolBinding(cred, tool string) error {
	return s.mutateCred(cred, func(c *SecureCredential) {
		c.ApprovedToolBindings = credSliceRemove(c.ApprovedToolBindings, tool)
		if !credSliceHas(c.RevokedToolBindings, tool) {
			c.RevokedToolBindings = append(c.RevokedToolBindings, tool)
		}
	})
}

// UserMayUse reports whether user passes the WHO axis of credential access for c:
// an open global grant (empty AllowedUsers), an explicit grant (user in
// AllowedUsers), or the user's OWN namespaced credential (Owner == user). It is
// orthogonal to Secured's WHAT axis (tool bindings) and the per-agent tier-2
// opt-out; composing them is what keeps "shared to a user" intact through a
// later securing. An empty user passes only for an open credential.
func (s *SecureAPI) UserMayUse(c SecureCredential, user string) bool {
	return s.userMayUseIn(c, user, "")
}

// userMayUseIn is UserMayUse inside the agent the call is running, so a key
// lent for one agent (an agent share's lend, SharedForAgents) is usable there.
// Asked with no agent, as every dispatch did, such a lend read as no lend and
// its calls were refused as "not shared with you": a lend the share dialog
// made never worked when the agent ran.
func (s *SecureAPI) userMayUseIn(c SecureCredential, user, agentID string) bool {
	if c.Owner != "" {
		return c.Owner == user || credShareGrantIn(c, user, agentID) != credShareNone
	}
	if len(c.AllowedUsers) == 0 {
		return true
	}
	return credSliceHas(c.AllowedUsers, user)
}

// EnforceSecuredBinding is the dispatch-time credential-access gate: may `user`
// dispatch `toolName` through `credName`? Returns nil (allow) or a directive error
// (refuse):
//   - OPEN cred → WHO axis: the user must be granted it (open / allowlist / own).
//   - SECURED cred → the WHO axis as above, AND the WHAT axis: the tool must be
//     a declaring binding (a revoked/tombstoned one is refused, an un-revoked
//     declaring tool is allowed and recorded).
//
// A tool only REACHES dispatch for a secured cred if it already DECLARES it (the
// fetch_via hook / api-mode wiring verified that), so an un-revoked declaring tool
// is legitimately bound — no approval step. toolName == "" (an unnamed caller:
// run_local / persistent shell) skips the WHAT axis. (Name kept for history; it
// now also gates the WHO axis for open creds.)
// EnforceSecuredBindingFor is EnforceSecuredBinding for a session, resolving
// the credential the way its dispatch will (resolveFor), so an app run for
// someone else is checked against the key it would actually use, a
// deployment key an administrator lends the app included. Every dispatch
// path that has a session checks through this one, and only through it does
// an administrator's run bind a new tool to a deployment key: the session
// says whether the send behind the run proved one (ToolSession.ProvedAdmin).
func (s *SecureAPI) EnforceSecuredBindingFor(sess *ToolSession, credName, toolName string) error {
	c, ok := s.resolveFor(sess, credName)
	return s.enforceSecuredBindingOn(c, ok, credName, toolName, sessUsername(sess), sessAgentID(sess), sess.ProvedAdmin())
}

func (s *SecureAPI) EnforceSecuredBinding(credName, toolName, user string, agentID ...string) error {
	// Resolve user-aware so the check runs against the credential the user actually
	// dispatches through — a user's OWN same-named cred shadows a global one, and
	// must not be false-denied against the global's grant. And agent-aware, as
	// dispatch resolves: a lend scoped to one agent resolves only there, so
	// checking without the agent could look at a different credential.
	agent := ""
	if len(agentID) > 0 {
		agent = agentID[0]
	}
	c, ok := s.ResolveIn(credName, user, agent)
	return s.enforceSecuredBindingOn(c, ok, credName, toolName, user, agent, false)
}

// enforceSecuredBindingOn is the binding check on a credential already
// resolved (ok false: none, which this check leaves to dispatch). admin is
// whether the run is a proved administrator's; with no session to say so,
// it is not (EnforceSecuredBinding).
func (s *SecureAPI) enforceSecuredBindingOn(c SecureCredential, ok bool, credName, toolName, user, agent string, admin bool) error {
	if !ok {
		return nil
	}
	if !s.EffectiveSecured(c, user) {
		// OPEN cred → access is the tier-1 user ACL (WHO). Enforce it here so the
		// fetch_via / api-mode paths can't reach a credential the user was never
		// shared — tier-1 AllowedUsers is otherwise only enforced at tool-BUILD (the
		// deny set removes the auto-route), which these dispatch paths bypass.
		// Applies to unnamed callers (persistent shell / run_local) too.
		if !s.userMayUseIn(c, user, agent) {
			return fmt.Errorf("credential %q is not shared with you: an admin grants access via Access in Administrator > Integrations > API Credentials", credName)
		}
		return nil
	}
	// SECURED cred → WHO and WHAT both apply. It used to be WHAT alone, on the
	// theory that the bound tools carry their own access. But a declaring tool
	// that is not yet recorded is bound automatically on its first dispatch
	// (below), and any user can author a tool that declares a credential, so
	// securing a credential restricted to one person made it reachable by
	// everybody. Securing narrows HOW the key is used (server-side only,
	// through bound tools); it never widens WHO. The admin's Access list is
	// shown for secured credentials again for the same reason.
	if !s.userMayUseIn(c, user, agent) {
		return fmt.Errorf("credential %q is not shared with you: an admin grants access via Access in Administrator > Integrations > API Credentials", credName)
	}
	toolName = strings.TrimSpace(toolName)
	if toolName == "" {
		return nil
	}
	if credSliceHas(c.RevokedToolBindings, toolName) {
		return fmt.Errorf("credential %q is SECURED and tool %q's binding was REVOKED: an admin re-approves it in Administrator > Integrations > API Credentials to restore access. Stop and ask the person; do not route around it with another tool, a fetch or a script", credName, toolName)
	}
	if !credSliceHas(c.ApprovedToolBindings, toolName) {
		// A DEPLOYMENT key is bound to a new tool only by an administrator:
		// anybody can author a tool that declares a credential, so binding on
		// first dispatch made a handed-over key everybody's, one tool away
		// (and a revoked binding came back under a new tool name). An admin's
		// own run still binds, so authoring for the deployment stays one step;
		// their run only, the send behind it proved: by the name alone, an
		// admin's schedule or wake bound whatever tool it was steered to.
		if c.Owner == "" && !admin {
			return fmt.Errorf("credential %q is SECURED and tool %q is not bound to it yet: an administrator approves the binding in Administrator > Integrations > API Credentials. To repair a tool that is bound, change it in place (tool_def action=\"update\") rather than making a new one. Otherwise stop and ask the person; do not route around it with another tool, a fetch or a script", credName, toolName)
		}
		// Declaring-but-unrecorded (a tool authored before the binding record, or
		// via a path that didn't record it): auto-bind it on first dispatch.
		_ = s.ApproveToolBinding(credName, toolName)
	}
	return nil
}

// ForgetToolBinding drops a tool's approval but KEEPS any revoke tombstone — used
// when the tool is deleted. Under auto-resolve a recreate re-binds automatically,
// so the approval is just tidy-up; the revoke must PERSIST so an admin's deny
// survives a delete + same-name recreate.
func (s *SecureAPI) ForgetToolBinding(cred, tool string) error {
	return s.mutateCred(cred, func(c *SecureCredential) {
		c.ApprovedToolBindings = credSliceRemove(c.ApprovedToolBindings, tool)
	})
}

// mutateCred loads a credential's config, applies fn, and re-saves — without
// touching the encrypted secret (stored under a separate key). Mirrors SetSecured.
func (s *SecureAPI) mutateCred(name string, fn func(*SecureCredential)) error {
	if !s.ready() || strings.TrimSpace(name) == "" {
		return fmt.Errorf("name required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var c SecureCredential
	if !s.db.Get(secureAPITable, name, &c) {
		return fmt.Errorf("credential %q not found", name)
	}
	fn(&c)
	s.db.Set(secureAPITable, name, c)
	return nil
}

func credSliceHas(list []string, v string) bool {
	for _, e := range list {
		if e == v {
			return true
		}
	}
	return false
}

func credSliceRemove(list []string, v string) []string {
	out := list[:0]
	for _, e := range list {
		if e != v {
			out = append(out, e)
		}
	}
	return out
}

// Delete removes both metadata and encrypted secret.
func (s *SecureAPI) Delete(name string) error {
	if !s.ready() || name == "" {
		return fmt.Errorf("name required")
	}
	s.mu.Lock()
	s.db.Unset(secureAPITable, name)
	s.db.Unset(secureAPITable, secureCredSecretKey(name))
	// What people and the grant put on it goes with it, as DeleteUser's does:
	// left behind, a credential made again under the name, pointing somewhere
	// else, sent a person's old access token as its bearer, posted their
	// refresh token and the old password to its own token URL.
	s.forgetPerPersonSecrets(name)
	for _, k := range s.db.Keys(secureAPIAuditTable) {
		if strings.HasPrefix(k, name+":") {
			s.db.Unset(secureAPIAuditTable, k)
		}
	}
	s.mu.Unlock()
	// A monitor that polls through this credential just lost its dependency —
	// mark those monitors broken (paused + kept) NOW instead of leaving them to
	// notice at their next poll. Runs outside the lock; the hook only scans
	// monitors, it never re-enters SecureAPI.
	if CredentialDeletedHook != nil {
		CredentialDeletedHook(name)
	}
	return nil
}

// CredentialDeletedHook, when set by the orchestrate app at startup, is called
// after a credential is deleted so dependent event monitors can be marked broken
// immediately. nil = no notification.
var CredentialDeletedHook func(cred string)

// LoadAudit returns the most recent audit entries for a credential in owner's
// namespace, newest first. owner empty = the GLOBAL credential of that name.
// Keyed the same way credentials are stored, so a user-owned credential's
// ledger can never be read (or written) under another namespace's name.
func (s *SecureAPI) LoadAudit(owner, name string) []SecureAPIAuditEntry {
	if !s.ready() || name == "" {
		return nil
	}
	var entries []SecureAPIAuditEntry
	if s.db.Get(secureAPIAuditTable, credStoreKey(owner, name), &entries) {
		return entries
	}
	return nil
}

// recordAudit prepends an entry, capping ring size. Keyed by
// credStoreKey(Owner, CredentialName): a global cred (Owner "") keeps the bare
// name — so existing global ledgers are preserved unchanged — while a
// user-owned cred writes to its own @u:<owner>:<name> ring instead of colliding
// on the bare name.
func (s *SecureAPI) recordAudit(e SecureAPIAuditEntry) {
	if !s.ready() {
		return
	}
	key := credStoreKey(e.Owner, e.CredentialName)
	s.mu.Lock()
	defer s.mu.Unlock()
	var entries []SecureAPIAuditEntry
	s.db.Get(secureAPIAuditTable, key, &entries)
	entries = append([]SecureAPIAuditEntry{e}, entries...)
	if ringSize := auditRingSize(); len(entries) > ringSize {
		entries = entries[:ringSize]
	}
	s.db.Set(secureAPIAuditTable, key, entries)
}

// touch bumps LastUsedAt for the named credential. Best-effort.
func (s *SecureAPI) touch(name string) {
	if !s.ready() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var c SecureCredential
	if !s.db.Get(secureAPITable, name, &c) {
		return
	}
	c.LastUsedAt = time.Now()
	s.db.Set(secureAPITable, name, c)
}

// loadSecret returns the decrypted SHARED secret value for a credential.
func (s *SecureAPI) loadSecret(name string) (string, bool) {
	secret, _, ok := s.readSecretAt(name)
	return secret, ok
}

// readSecretAt reads one secret and reports whether the store could ANSWER,
// separately from whether it held anything.
//
// Get collapses those two, and for a credential they are opposite problems: an
// absent secret means somebody has to paste a key, and an unreadable one means
// the key is fine and the STORE is not. Told apart only by TryGet, they
// produced the same "has no stored secret (re-add it)" - which sends somebody
// to replace a working credential because a disk hiccupped. This deployment
// keeps its database on NFS, so that is not a hypothetical.
//
// The failure direction is unchanged and correct either way: an unreadable
// secret still refuses the call. Only the WORDS change, and they are the whole
// difference between "paste your key again" and "look at the store".
func (s *SecureAPI) readSecretAt(key string) (secret string, readable bool, found bool) {
	if !s.ready() {
		return "", true, false
	}
	found, err := s.db.TryGet(secureAPITable, secureCredSecretKey(key), &secret)
	if err != nil {
		Log("[secure_api] could not READ the secret for %q (%v): the credential is not necessarily missing one", key, err)
		return "", false, false
	}
	return secret, true, found
}

// IsPerUser reports whether a credential is scoped so each user supplies their
// own secret.
func (c SecureCredential) IsPerUser() bool { return c.CredScope == "per_user" }

// secureCredUserSecretKey is the DB key for one user's secret on a per_user
// credential. Kept distinct from the shared __secret key so the two never mix.
func secureCredUserSecretKey(name, user string) string { return name + "__usecret__" + user }

// secureCredUserDestKey records where a person's own key on a lent credential
// was given for (credDestinationPrint), so it is never sent anywhere else.
func secureCredUserDestKey(name, user string) string { return name + "__usdest__" + user }

// forgetPerPersonSecrets drops every person's token and key, and the cached
// machine token, kept under a credential's store key. Called with s.mu held.
func (s *SecureAPI) forgetPerPersonSecrets(key string) {
	prefixes := []string{secureCredUserTokenKey(key, ""), secureCredUserSecretKey(key, ""), secureCredUserDestKey(key, "")}
	for _, k := range s.db.Keys(secureAPITable) {
		for _, p := range prefixes {
			if strings.HasPrefix(k, p) {
				s.db.Unset(secureAPITable, k)
				break
			}
		}
	}
	s.db.Unset(secureAPITable, oauthTokenKey(key))
	// The password grant's password is the credential's, not a person's, but
	// it goes where the token URL says just the same, so it does not outlive
	// a move either. An administrator saving the credential gives it again.
	s.db.Unset(secureAPITable, securePasswordKey(key))
}

// credDestinationPrint is every place c sends its secret, in one string: the
// same fields credDestinationMoved compares.
func credDestinationPrint(c SecureCredential) string {
	also := make([]string, 0, len(c.AlsoCovers))
	for _, o := range c.AlsoCovers {
		also = append(also, credOrigin(o))
	}
	sort.Strings(also)
	return strings.Join([]string{credOrigin(c.BaseURL), credOrigin(c.AllowedURLPattern), credOrigin(c.TokenURL), strings.Join(also, ",")}, "|")
}

// SaveUserSecret stores (encrypted) a user's own secret for a per_user
// credential. Empty value clears it (the user disconnecting).
func (s *SecureAPI) SaveUserSecret(name, user, value string) error {
	if !s.ready() || name == "" || user == "" {
		return fmt.Errorf("name and user required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(value) == "" {
		s.db.Unset(secureAPITable, secureCredUserSecretKey(name, user))
		return nil
	}
	s.db.CryptSet(secureAPITable, secureCredUserSecretKey(name, user), value)
	return nil
}

// loadUserSecret reads one user's decrypted secret for a per_user credential.
func (s *SecureAPI) loadUserSecret(name, user string) (string, bool) {
	if !s.ready() || user == "" {
		return "", false
	}
	var secret string
	ok := s.db.Get(secureAPITable, secureCredUserSecretKey(name, user), &secret)
	return secret, ok
}

// secureCredUserSecuredKey is the DB key for one user's OWN tool-lock on a
// per_user credential. Mirrors the per-user SECRET key, because it governs the
// same thing the secret belongs to.
func secureCredUserSecuredKey(name, user string) string { return name + "__usecured__" + user }

// SetUserSecured records one user's own Secured setting for a per_user
// credential.
//
// Secured lives on the credential RECORD, which is admin-owned — and for a
// per_user credential the record is the only admin-owned part. The secret is
// the user's, entered on their Account page, and whether every agent they have
// gets a generic call_<name> route to spend it is a decision about their key,
// not the deployment's. Unsecuring one in Administrator > Integrations > API Credentials opened EVERY user's own
// token to the auto-routed tool at once, including users who never asked.
//
// This is the same gap SetSecuredOwned closed for a fully user-owned
// credential, one case short: there the whole record moved into the user's
// namespace, so the mode came with it. A per_user hybrid keeps admin config and
// user secrets, and the mode stayed behind with the config.
func (s *SecureAPI) SetUserSecured(name, user string, secured bool) error {
	if !s.ready() || strings.TrimSpace(name) == "" || strings.TrimSpace(user) == "" {
		return fmt.Errorf("name and user required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !secured {
		// Absent means "no opinion", which reads the same as false and leaves
		// no row behind for a user who never had one.
		s.db.Unset(secureAPITable, secureCredUserSecuredKey(name, user))
		return nil
	}
	s.db.Set(secureAPITable, secureCredUserSecuredKey(name, user), true)
	return nil
}

// UserSecured reports one user's own tool-lock on a per_user credential.
func (s *SecureAPI) UserSecured(name, user string) bool {
	if !s.ready() || strings.TrimSpace(name) == "" || strings.TrimSpace(user) == "" {
		return false
	}
	var on bool
	return s.db.Get(secureAPITable, secureCredUserSecuredKey(name, user), &on) && on
}

// EffectiveSecured is the Secured state governing one user's calls: the
// admin's setting OR that user's own, on a per_user credential.
//
// OR, never a replacement, and the direction matters. A user may TIGHTEN a
// credential the admin left open — their key, their lock. A user may not
// LOOSEN one the admin secured, because that setting is about the deployment's
// exposure and is not theirs to lift. Every other credential kind reads exactly
// as it did: a shared credential has no per-user secret to protect, and a
// user-OWNED one already carries the mode on its own record.
func (s *SecureAPI) EffectiveSecured(c SecureCredential, user string) bool {
	if c.Secured {
		return true
	}
	if !c.IsPerUser() {
		return false
	}
	return s.UserSecured(c.Name, user)
}

// HasUserSecret reports whether a user has set their secret for a credential —
// never reveals the value (for the Account page's connected/disconnected badge).
func (s *SecureAPI) HasUserSecret(name, user string) bool {
	v, ok := s.loadUserSecret(name, user)
	return ok && strings.TrimSpace(v) != ""
}

// resolveSecret picks the secret to dispatch with: the calling user's own for a
// per_user credential, else the shared secret. user comes from the tool session.
func (s *SecureAPI) resolveSecret(c SecureCredential, user string) (string, bool) {
	secret, _, ok := s.resolveSecretRead(c, user)
	return secret, ok
}

// resolveSecretRead is resolveSecret with the store's ANSWER reported
// separately: readable is false when the store could not be read at all, which
// is not the same as a credential that has no secret. See readSecretAt.
func (s *SecureAPI) resolveSecretRead(c SecureCredential, user string) (secret string, readable bool, ok bool) {
	if c.IsPerUser() {
		v, found := s.loadUserSecret(c.Name, user)
		return v, true, found
	}
	if c.Owner != "" {
		// User-owned credential: its secret lives at the owner-namespaced key.
		return s.readSecretAt(credStoreKey(c.Owner, c.Name))
	}
	return s.readSecretAt(c.Name)
}

// CredentialStatus reports a credential's readiness as plain booleans — never
// the secret value. Lets Builder verify a credential it drafted is actually
// configured (enabled + secret pasted) before declaring a dependent build
// complete, while keeping the secret out of the LLM's context entirely.
func (s *SecureAPI) CredentialStatus(name string) (exists, enabled, hasSecret bool) {
	c, ok := s.Load(name)
	if !ok {
		return false, false, false
	}
	_, hasSecret = s.loadSecret(name)
	return true, !c.Disabled, hasSecret
}

// CredentialStatusOwned is CredentialStatus resolved in a user's namespace: a
// user-owned credential (their own "API credentials") is found, falling back
// to global. Empty owner = global only. hasSecret is false for an unfinished
// draft (the "(pending)" placeholder), so a caller can tell "needs its secret"
// from "ready".
// disabledError says why a disabled credential refused a call. A draft
// waiting for its secret is not a broken one: nothing is wrong with the call,
// and the person, not the caller, is the next step.
func (s *SecureAPI) disabledError(c SecureCredential) error {
	sec, ok := s.loadSecret(credStoreKey(c.Owner, c.Name))
	if sec = strings.TrimSpace(sec); !ok || sec == "" || sec == "(pending)" {
		return fmt.Errorf("credential %q is waiting for its secret: nothing is wrong with this call, it cannot run until the person enters the secret on its setup card and enables it. Stop here and tell them what to enter; when they say it is set, check_credential(%q) and try again", c.Name, c.Name)
	}
	return fmt.Errorf("credential %q is disabled", c.Name)
}

func (s *SecureAPI) CredentialStatusOwned(owner, name string) (exists, enabled, hasSecret bool) {
	c, ok := s.Resolve(name, owner)
	if !ok {
		return false, false, false
	}
	// Secret is keyed by the SAME store key the credential resolved under
	// (global = bare name; user-owned = the @u:<owner>:<name> tuple). Resolve
	// fills c.Owner, so credStoreKey reproduces that key.
	sec, ok2 := s.loadSecret(credStoreKey(c.Owner, c.Name))
	sec = strings.TrimSpace(sec)
	hasSecret = ok2 && sec != "" && sec != "(pending)"
	return true, !c.Disabled, hasSecret
}

// NotReady says why a tool on this credential cannot work yet, in words for
// the agent's catalog, or "" when it can (or the credential is not found,
// which dispatch reports itself). A per-user credential is left to dispatch:
// whether it is ready depends on who is calling.
func (s *SecureAPI) NotReady(owner, name string) string {
	c, ok := s.Resolve(name, owner)
	if !ok || c.IsPerUser() {
		return ""
	}
	if c.Disabled {
		return fmt.Sprintf("its credential %q is turned off", c.Name)
	}
	if c.Type == SecureCredNone {
		return ""
	}
	if _, _, hasSecret := s.CredentialStatusOwned(owner, name); !hasSecret {
		if c.Owner != "" {
			return fmt.Sprintf("its credential %q has no key yet (the user sets it under Extensions > Connected accounts)", c.Name)
		}
		return fmt.Sprintf("its credential %q has no key yet (an administrator sets it under Admin > Integrations > API Credentials)", c.Name)
	}
	return ""
}

// ----------------------------------------------------------------------
// Tool generation + dispatch
// ----------------------------------------------------------------------

// BuildTools converts every enabled registered credential into an
// AgentToolDef. The handler closure captures the credential's metadata
// + the calling session (so the save_to param can resolve to the
// session's workspace); secrets are loaded fresh at call time so
// rotations take effect immediately for in-flight sessions.
//
// sess may be nil for callers that don't have a session (e.g. tool
// catalog enumeration outside a request). With a nil session, save_to
// becomes unusable but text-mode responses still work.
//
// Respects both Disabled (hard kill) and Secured (tool-locked). A secured
// credential is unreachable as a direct call_<name> tool from any agent
// surface — chat, phantom, anywhere — but the tools that DECLARE it (api-mode
// temp tools) still dispatch through DispatchToolCall. That's the whole point:
// a secured credential is reachable only down its reviewed declaring tools.
func (s *SecureAPI) BuildTools(sess *ToolSession) []AgentToolDef {
	if !s.ready() {
		return nil
	}
	allKeys := s.db.Keys(secureAPITable)
	// Whose catalog this is. Nil session (enumeration outside a request) has no
	// user, so only the admin's setting applies — the safe reading, since a
	// per-user lock can only ever ADD to it.
	sessUser := ""
	if sess != nil {
		sessUser = strings.TrimSpace(sess.Username)
	}
	creds := s.List()
	out := make([]AgentToolDef, 0, len(creds))
	// seen dedupes by NAME so the session user's OWN credential shadows a global
	// of the same name — matching Resolve's dispatch-time precedence. A name is
	// marked seen even when it yields no tool (disabled/secured/none) so a global
	// can't slip in behind a user cred the owner deliberately turned off.
	seen := map[string]bool{}
	emit := func(cs []SecureCredential) {
		for _, c := range cs {
			if seen[c.Name] {
				continue
			}
			seen[c.Name] = true
			if c.Disabled || s.EffectiveSecured(c, sessUser) {
				// Disabled = hard kill; Secured = tool-locked. Neither gets a
				// direct LLM-callable fetch_url_<name> (for Secured that would
				// hand the default pool access, defeating the lock). Dispatch via
				// DispatchToolCall (api-mode temp tools / declaring wrappers) is
				// unaffected.
				//
				// EFFECTIVE, not the raw flag: on a per_user credential the
				// secret being spent is this user's own, and their lock counts
				// alongside the admin's.
				continue
			}
			// Only keys this user may spend, and not ones the agent has
			// switched off: dispatch refuses both, and a tool that can only
			// fail should not be offered (Builder gets every credential tool).
			if !s.UserMayUse(c, sessUser) || sess.CredentialDenied(c.Name) {
				continue
			}
			// SecureCredNone (the bootstrapped "no_auth" credential) is
			// the policy storage for the bare fetch_url tool — operators
			// tune its AllowedURLPattern / rate limit / audit verbosity to
			// scope unauthenticated HTTP. Do NOT generate a separate
			// fetch_url_no_auth tool — fetch_url already covers that path
			// and dispatches through this credential for the same policy.
			// Exposing it as a parallel LLM-callable would be a redundant
			// catalog entry and force the LLM to disambiguate two tools
			// that do the same thing.
			if c.Type == SecureCredNone {
				continue
			}
			out = append(out, s.agentToolFromCredential(c, sess))
		}
	}
	// The session user's OWN credentials come first (they shadow same-named
	// globals). This is what makes a user-owned credential a first-class
	// fetch_url_<name> tool for the owner's agents — without it, a cred created
	// on the Account page would be reachable only via a temp-tool fetch_via.
	if u := sessUsername(sess); u != "" {
		emit(s.ListUser(u))
		// Then the ones lent to them. Without this a share is decorative: the
		// owner picks recipients, the ACL admits them, and no tool the
		// recipient can call ever dispatches through it.
		emit(s.SharedWithUserIn(u, sessAgentID(sess)))
	}
	emit(creds)
	// Decode-mismatch diagnostic: only fires on the genuine failure
	// shape — the table has keys but nothing deserialized into a
	// SecureCredential. Empty-output states caused by Disabled or
	// Secured are normal and shouldn't emit noise.
	if len(allKeys) > 0 && len(creds) == 0 {
		Debug("[secure_api] BuildTools: %d keys in table but 0 credentials decoded, check struct compat against persisted records", len(allKeys))
	}
	return out
}

func (s *SecureAPI) agentToolFromCredential(c SecureCredential, sess *ToolSession) AgentToolDef {
	// fetch_url_<credential> mirrors fetch_url's shape (method / body /
	// request_headers / save_to) but injects this credential's auth
	// server-side and bounds the URL space to the credential's
	// AllowedURLPattern. Visually groups with fetch_url in the
	// alphabetical catalog so related tools cluster together. The
	// legacy call_<credential> name still resolves at dispatch time
	// (see normalizeLegacyCallToolName) so existing AllowedTools
	// lists and authored temp tools don't break.
	toolName := "fetch_url_" + c.Name
	//
	// Kept terse on purpose: every credential ships this whole schema on every
	// turn, so the generic parameter prose was paid once per credential (five
	// credentials, five copies of the same save_to paragraph). Only what differs
	// per credential — its name, allowed URLs, description, lend terms — is
	// spelled out. Each parameter still stands on its own, because an allowlist
	// can grant fetch_url_<name> without fetch_url, so "see fetch_url" would
	// point at a tool the agent may not have.
	//
	// An empty pattern means every path under the base URL is allowed. It used to
	// render as "Allowed URLs: .", which reads as a one-character allow-list.
	allowed := strings.TrimSpace(c.AllowedURLPattern)
	if allowed == "" {
		allowed = "any path under the API's base URL"
	}
	desc := fmt.Sprintf(
		"Call the %s API: auth is injected server-side (you never see it). Allowed URLs: %s. %s",
		c.Name, allowed, c.Description,
	)
	// A lent credential says so, and a read-only one says what it cannot do.
	// A tool whose limits only appear as a refusal is the shape that produces
	// an improvised substitute: the model tries a write, is turned away, and
	// reaches for some other route to the same effect rather than reporting
	// that it has no way to do it.
	switch user := sessUsername(sess); credShareGrant(c, user) {
	case credShareRead:
		desc += fmt.Sprintf(" %s lent you this credential FOR READS: GET and HEAD only, and anything else is refused. If the task needs a write, say so rather than looking for another way round.", c.Owner)
	case credShareWrite:
		desc += fmt.Sprintf(" %s lent you this credential, reads and writes. Anything you send through it arrives as THEM and is recorded against their name, so write only what they would.", c.Owner)
	}
	desc = strings.TrimSpace(desc)
	return AgentToolDef{
		Tool: Tool{
			Name:        toolName,
			Description: desc,
			Parameters: map[string]ToolParam{
				"url": {
					Type:        "string",
					Description: "Full URL, or a path like \"/v1/items\" when the API has a base URL.",
				},
				"method": {
					Type:        "string",
					Description: "GET (default), POST, PUT, PATCH or DELETE.",
				},
				"body": {
					Type:        "string",
					Description: "Request body, sent as JSON unless request_headers sets Content-Type.",
				},
				"request_headers": {
					Type:        "object",
					Description: "Extra {name: value} headers. Auth cannot be overridden.",
				},
				"save_to": {
					Type:        "string",
					Description: "Workspace path to write the raw response to. Required for binary (audio, image, PDF); returns a metadata line instead of the body.",
				},
			},
			Required: []string{"url"},
			Caps:     []Capability{CapNetwork},
		},
		// Consulted per call when the credential asks before writes: the
		// gate reads this call's method and lets a read through.
		NeedsConfirm: c.AsksAtAll(),
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			// Resolved again per call, not the record captured when the
			// catalog was built: a lend revoked or narrowed, a credential
			// secured or given an Access list mid-conversation, applies to
			// the next call rather than the next turn.
			cur, ok := s.resolveFor(sess, c.Name)
			if !ok || cur.Owner != c.Owner {
				return "", fmt.Errorf("credential %q changed since this conversation's tools were built: retry, the next turn has the current one", c.Name)
			}
			if s.EffectiveSecured(cur, sessUsername(sess)) {
				return "", fmt.Errorf("credential %q is now SECURED: it is reached only through the tools bound to it", c.Name)
			}
			// The model's arguments, without dispatch internals ("__" keys:
			// a raised timeout, the script read cap), which it could
			// otherwise set on its own calls.
			clean := make(map[string]any, len(args))
			for k, v := range args {
				if !strings.HasPrefix(k, "__") {
					clean[k] = v
				}
			}
			return s.dispatch(cur, clean, sess)
		},
	}
}

// DispatchToolCall is the entry point used by api-mode temp tools
// (create_api_tool). Loads the named credential and dispatches a
// pre-resolved request through the same path as the auto-generated
// per-credential tool. sess provides workspace context for save_to;
// nil disables the save_to capability for this call.
func (s *SecureAPI) DispatchToolCall(sess *ToolSession, credName, urlStr, method, body string) (string, error) {
	return s.DispatchToolCallRequest(sess, ToolCallRequest{
		Credential: credName, URL: urlStr, Method: method, Body: body,
	})
}

// ToolCallRequest is one api-mode dispatch through a named credential. It
// exists because the parameter list outgrew a readable signature once headers
// joined url/method/body/content-type/pipe-hint — and because a caller that
// forgets a field should get a zero value, not a silently shifted argument.
type ToolCallRequest struct {
	Credential  string
	URL         string
	Method      string
	Body        string
	ContentType string // empty defaults to application/json when a body is present
	// Headers are extra request headers ({name: value}). Auth headers are
	// dropped at the request-build layer — auth comes from the credential.
	Headers map[string]string
	// PipeFollowing signals the caller will run the response through a
	// sandboxed pipe, so the body is read with a higher byte cap and without
	// the truncation marker. Only set it when a pipe genuinely runs.
	PipeFollowing bool
	// Upload, when set, makes this a streaming multipart request. Body is
	// ignored — the form is built from Upload instead.
	Upload *FileUpload
	// TimeoutSecs overrides the general per-call wall-clock cap. Zero leaves it
	// alone. For a caller whose single request IS a long-running job — a
	// synchronous image render, where the response is the finished picture —
	// the general cap is the wrong clock entirely.
	TimeoutSecs int
	// Ctx is the request the call is made for, when it has no session: a
	// peer's carries its mark (PeerRequestOf), so its ledger row keeps no
	// query, and the call ends when the request does.
	Ctx context.Context
	// MaxBytes is the caller's own read limit, for a caller that parses the
	// whole reply (a service connector reading a picture back as base64 JSON).
	// The body is read up to it, within the save cap, and a body over it is an
	// error rather than a silently cut one: the piped cap (4MB) cut a Gemini
	// edit's reply with no marker, which then read as "not JSON". Zero leaves
	// the usual caps.
	MaxBytes int64
}

// secureReadCapArg keys ToolCallRequest.MaxBytes inside the dispatch args
// map. Typed int64, which no JSON-decoded argument from a model can be.
const secureReadCapArg = "__read_cap"

// secureUploadArg keys a *FileUpload inside the dispatch args map. Underscored
// like the other internal arg keys so it can never collide with a caller's
// declared parameter.
const secureUploadArg = "__upload"

// secureTimeoutArg keys a per-call wall-clock override, in seconds, inside the
// dispatch args map.
//
// The generic request cap is sized for an API call. A caller whose ONE request
// is a long-running job needs its own number, and uploads already had exactly
// this carve-out — a photo on a slow uplink outlives a 30s cap, so it got the
// upload timeout instead. A synchronous image render is the same shape: the
// submit IS the render, and it ran into the 30s cap while the image-render
// deadline the operator had actually set (900s for an edit) governed only the
// POLL loop that a synchronous backend never reaches.
const secureTimeoutArg = "__timeout_secs"

// secureCtxArg carries a sessionless call's request context into dispatch
// (ToolCallRequest.Ctx).
const secureCtxArg = "__ctx"

// FileUpload declares a STREAMING multipart upload. The source is read as the
// request is written rather than buffered, so a large file never sits in memory
// twice — which is the whole reason this exists rather than another
// hand-rolled mime/multipart building a string.
//
// It rides the same governed dispatch as every other call, which is the point:
// an upload gets the credential's URL allow-list, the audit entry, the rate
// limit, and the Private-mode kill switch. Code that builds its own
// http.Client to POST a file has none of those.
type FileUpload struct {
	Reader    io.Reader         // the source; required
	FieldName string            // form field the file goes in (default "file")
	FileName  string            // filename recorded in the part
	Fields    map[string]string // extra form fields, written before the file
	ByteLimit int64             // cap on bytes read from Reader; 0 or negative = unlimited
}

// DispatchToolCallRequest is the full-shape entry point behind the
// DispatchToolCall* wrappers.
func (s *SecureAPI) DispatchToolCallRequest(sess *ToolSession, r ToolCallRequest) (string, error) {
	return s.dispatchToolCallFull(sess, r.Credential, r.URL, r.Method, r.Body, r.ContentType, r.PipeFollowing, r.Headers, r.Upload, r.TimeoutSecs, r.MaxBytes)
}

// DispatchHostScoped makes r with no credential, allowed only to the scheme
// and host of scope: a service an admin approved that takes no auth (one on
// the LAN, which the public-only no_auth path refuses). The same governed
// path as a credential's call, so Private mode, the audit and the response
// limits apply. r.Credential is ignored.
func (s *SecureAPI) DispatchHostScoped(sess *ToolSession, scope string, r ToolCallRequest) (string, error) {
	u, err := url.Parse(strings.TrimSpace(scope))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("a host-scoped call needs an http(s) scope URL, got %q", scope)
	}
	scoped := SecureCredential{
		Name:              "host_scoped",
		Type:              SecureCredNone,
		AllowedURLPattern: u.Scheme + "://" + u.Host + "/**",
		Description:       "Unauthenticated dispatch, scoped to one approved service's host.",
	}
	args := map[string]any{"url": r.URL, "method": firstNonEmpty(r.Method, "GET")}
	if r.PipeFollowing {
		args["__pipe_following"] = true
	}
	if r.Body != "" {
		args["body"] = r.Body
	}
	if r.ContentType != "" {
		args["__content_type"] = r.ContentType
	}
	if h := toolCallHeaderArgs(r.Headers); h != nil {
		args["request_headers"] = h
	}
	if r.Upload != nil {
		args[secureUploadArg] = r.Upload
	}
	if r.TimeoutSecs > 0 {
		args[secureTimeoutArg] = r.TimeoutSecs
	}
	if r.Ctx != nil {
		args[secureCtxArg] = r.Ctx
	}
	if r.MaxBytes > 0 {
		args[secureReadCapArg] = r.MaxBytes
	}
	return s.dispatch(scoped, args, sess)
}

// DispatchUpload streams a file to url through the credential's governed
// dispatch. Prefer this over building an http.Client: the allow-list, audit
// log, rate limit, and Private-mode gate all live on this path.
func (s *SecureAPI) DispatchUpload(sess *ToolSession, credName, urlStr, method string, up FileUpload) (string, error) {
	return s.dispatchToolCallFull(sess, credName, urlStr, firstNonEmpty(method, "POST"), "", "", false, nil, &up, 0, 0)
}

// DispatchToolCallCT is DispatchToolCall with an explicit request Content-Type
// (empty defaults to application/json). Used by api-mode tools that declare a
// non-JSON body (e.g. application/xml for CalDAV/SOAP).
func (s *SecureAPI) DispatchToolCallCT(sess *ToolSession, credName, urlStr, method, body, contentType string) (string, error) {
	return s.dispatchToolCall(sess, credName, urlStr, method, body, contentType, false, nil)
}

// DispatchToolCallForPipeCT is DispatchToolCallForPipe with an explicit
// Content-Type (see DispatchToolCallCT).
func (s *SecureAPI) DispatchToolCallForPipeCT(sess *ToolSession, credName, urlStr, method, body, contentType string) (string, error) {
	return s.dispatchToolCall(sess, credName, urlStr, method, body, contentType, true, nil)
}

// DispatchToolCallForPipe is identical to DispatchToolCall but signals
// that the caller will run the response through a sandboxed pipe
// (jq/awk/sed) before exposing it to the LLM. The internal dispatch
// reads with a higher byte cap (secureAPIMaxResponseBytesForPipe) and
// skips the output truncation marker, since the pipe will project the
// body down to a small output that fits in context. Use only when a
// pipe is genuinely going to run; calling this without piping leaks
// the full response into LLM context.
func (s *SecureAPI) DispatchToolCallForPipe(sess *ToolSession, credName, urlStr, method, body string) (string, error) {
	return s.dispatchToolCall(sess, credName, urlStr, method, body, "", true, nil)
}

func (s *SecureAPI) dispatchToolCall(sess *ToolSession, credName, urlStr, method, body, contentType string, pipeFollowing bool, headers map[string]string) (string, error) {
	return s.dispatchToolCallFull(sess, credName, urlStr, method, body, contentType, pipeFollowing, headers, nil, 0, 0)
}

func (s *SecureAPI) dispatchToolCallFull(sess *ToolSession, credName, urlStr, method, body, contentType string, pipeFollowing bool, headers map[string]string, up *FileUpload, timeoutSecs int, maxBytes int64) (string, error) {
	if credName == "" {
		return "", fmt.Errorf("credential name required")
	}
	// Legacy "no_auth" / "none" references — api-mode temp tools
	// authored before fetch_url absorbed the unauthenticated path.
	// Synthesize a SecureCredNone credential on the fly so the
	// existing dispatch machinery still runs (URL pattern wide-open,
	// no auth header, audit log + rate limit through the standard
	// path). Lets persisted tools keep working without a DB record.
	if credName == "no_auth" || credName == "none" {
		synth := SecureCredential{
			Name:              "no_auth",
			Type:              SecureCredNone,
			AllowedURLPattern: "https://**",
			Description:       "Synthesized unauthenticated dispatch: back-compat for tools authored before fetch_url subsumed this path.",
			// The reach of a plain fetch, which is what it stands in for:
			// "https://**" otherwise let an old api tool call gohort itself,
			// the metadata address or the LAN.
			publicOnly: true,
		}
		args := map[string]any{
			"url":    urlStr,
			"method": method,
		}
		if body != "" {
			args["body"] = body
		}
		if contentType != "" {
			args["__content_type"] = contentType
		}
		if h := toolCallHeaderArgs(headers); h != nil {
			args["request_headers"] = h
		}
		if up != nil {
			args[secureUploadArg] = up
		}
		if timeoutSecs > 0 {
			args[secureTimeoutArg] = timeoutSecs
		}
		if maxBytes > 0 {
			args[secureReadCapArg] = maxBytes
		}
		return s.dispatch(synth, args, sess)
	}
	c, ok := s.resolveFor(sess, credName)
	if !ok {
		return "", fmt.Errorf("credential %q not registered", credName)
	}
	args := map[string]any{
		"url":    urlStr,
		"method": method,
	}
	if body != "" {
		args["body"] = body
	}
	if contentType != "" {
		args["__content_type"] = contentType
	}
	if pipeFollowing {
		args["__pipe_following"] = true
	}
	if h := toolCallHeaderArgs(headers); h != nil {
		args["request_headers"] = h
	}
	if up != nil {
		args[secureUploadArg] = up
	}
	if timeoutSecs > 0 {
		args[secureTimeoutArg] = timeoutSecs
	}
	if maxBytes > 0 {
		args[secureReadCapArg] = maxBytes
	}
	return s.dispatch(c, args, sess)
}

// toolCallHeaderArgs converts a tool's declared headers into the map shape
// dispatch reads. Returns nil for an empty set so the arg stays absent rather
// than present-and-empty. Auth headers are dropped by dispatch itself, so no
// filtering is needed here.
func toolCallHeaderArgs(headers map[string]string) map[string]any {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]any, len(headers))
	for k, v := range headers {
		out[k] = v
	}
	return out
}

// askBeforeAPIWritesKey is the deployment's "ask before writes through any
// API" switch, in the auth database's web table: "on" or "off". Set on the
// admin page (Oversight); off, and so each key's own setting, by default.
const askBeforeAPIWritesKey = "ask_before_api_writes"

// DeploymentAsksBeforeWrites reports whether the administrator has every API
// key ask before a call that changes something, whatever the key's own
// setting. A floor: a key set to ask before every call still does.
func (s *SecureAPI) DeploymentAsksBeforeWrites() bool { return deploymentAsksBeforeWrites() }

func deploymentAsksBeforeWrites() bool {
	if AuthDB == nil {
		return false
	}
	db := AuthDB()
	if db == nil {
		return false
	}
	var v string
	db.Get(WebTable, askBeforeAPIWritesKey, &v)
	return v == "on"
}

// AsksBeforeWrites reports whether a call through c that changes something
// is asked about first: the key's own setting, or the deployment's.
func (c SecureCredential) AsksBeforeWrites() bool {
	return c.ConfirmWrites || deploymentAsksBeforeWrites()
}

// AsksBefore reports whether a call with this HTTP method through c must be
// approved first: every call when RequiresConfirm, a call that changes
// something when it asks before writes. An unknown method ("") is read as a
// change, since it could be one. Where the call's address is known,
// AsksBeforeCall also passes the calls the owner listed as reads.
func (c SecureCredential) AsksBefore(method string) bool {
	return c.RequiresConfirm || (c.AsksBeforeWrites() && IsWriteMethod(method))
}

// AsksBeforeCall is AsksBefore for one call whose address is known: a write
// the owner listed as one that only reads (ReadCalls, a search sent as a
// POST) is not asked about. rawURL may be a tool's URL template, which
// counts as a listed read only with no {parameter} in its path: a value
// there could walk the path to another endpoint at the server. A body or a
// header that overrides the method is never a read.
func (c SecureCredential) AsksBeforeCall(method, rawURL, body string, headers map[string]any) bool {
	if !c.AsksBefore(method) {
		return false
	}
	return c.RequiresConfirm || !c.listedRead(method, rawURL, body, headers)
}

// listedRead reports whether a call through c is one its owner listed as a
// read although it is sent as a write (ReadCalls), judged on everything that
// could make it a write after all: a {parameter} in a template's path, a
// method override in the body, the query or a header, a path that could mean
// another endpoint at the server. A GET, HEAD or OPTIONS is not "listed": it
// reads by its method, which AsksBefore already says.
func (c SecureCredential) listedRead(method, rawURL, body string, headers map[string]any) bool {
	if !IsWriteMethod(method) {
		return false
	}
	path := rawURL
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	if strings.ContainsAny(path, "{}") || bodyOverridesMethod(method, body) {
		return false
	}
	for k := range headers {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "x-http-method-override", "x-http-method", "x-method-override":
			return false
		}
	}
	return credentialCallReads(c, method, rawURL)
}

// AsksAtAll reports whether any call through c may need approval: the flag a
// tool on it carries so the confirm gate is consulted per call.
func (c SecureCredential) AsksAtAll() bool { return c.RequiresConfirm || c.AsksBeforeWrites() }

// IsWriteMethod reports whether an HTTP method changes something: anything but
// GET, HEAD and OPTIONS, including an unknown or templated one.
func IsWriteMethod(method string) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case "GET", "HEAD", "OPTIONS":
		return false
	}
	return true
}

// reachesInternal says whether requests through c may go to internal
// addresses (loopback, private, link-local: gohort itself, the cloud metadata
// address, the LAN). A deployment credential may: an administrator set it up,
// often for exactly that (a firewall, a NAS). So may a personal one an
// administrator owns. A personal credential anybody else owns may not, or
// any signed-in user could point one at an internal service and have the
// server make the request for them; and neither may the synthesized no_auth
// credential old api tools use, which has the reach of a plain fetch.
//
// An administrator's counts only when a save proved them one (InternalReach,
// GrantsInternalReach in core/sharing.go): their name alone, from an address off
// admin_allowed_ips, is anybody's.
func (s *SecureAPI) reachesInternal(c SecureCredential) bool {
	if c.publicOnly {
		return false
	}
	return c.Owner == "" || (c.InternalReach && UserIsAdmin(c.Owner))
}

// WithProvedSave marks c's save as one that proved an administrator (a
// request from an address on admin_allowed_ips, or a turn that carried that
// proof), which grants its administrator owner's credential internal reach.
func (c SecureCredential) WithProvedSave(proved bool) SecureCredential {
	c.provedSave = proved
	return c
}

// reachOnSave sets the internal-reach mark a save stores: granted by a
// proved administrator's save, kept from the stored record while its
// addresses stay where they were, otherwise off. A deployment credential
// (no owner) has no mark to keep: it reaches by being the deployment's.
func (s *SecureAPI) reachOnSave(c *SecureCredential) {
	if GrantsInternalReach(c.Owner, c.provedSave) {
		c.InternalReach = true
		return
	}
	var prev SecureCredential
	c.InternalReach = c.Owner != "" && s.db.Get(secureAPITable, credStoreKey(c.Owner, c.Name), &prev) &&
		prev.InternalReach && sameCredentialReach(prev, *c)
}

// sameCredentialReach reports two versions of a credential that send to the
// same places: the base address on the same scheme and host, and the same
// pattern and further servers.
func sameCredentialReach(a, b SecureCredential) bool {
	norm := func(v string) string { return strings.ToLower(strings.TrimSpace(v)) }
	if norm(a.BaseURL) != norm(b.BaseURL) && !SameReachOrigin(a.BaseURL, b.BaseURL) {
		return false
	}
	if norm(a.AllowedURLPattern) != norm(b.AllowedURLPattern) {
		return false
	}
	set := func(list []string) map[string]bool {
		out := map[string]bool{}
		for _, v := range list {
			if v = norm(v); v != "" {
				out[v] = true
			}
		}
		return out
	}
	as, bs := set(a.AlsoCovers), set(b.AlsoCovers)
	if len(as) != len(bs) {
		return false
	}
	for v := range as {
		if !bs[v] {
			return false
		}
	}
	return true
}

// internalReachRefusal refuses saving a personal credential that names an
// internal address when its owner may not reach one: said when it is set up,
// rather than on its first call.
func (s *SecureAPI) internalReachRefusal(c SecureCredential) error {
	if s.reachesInternal(c) {
		return nil
	}
	for _, u := range append([]string{c.BaseURL, c.AllowedURLPattern}, c.AlsoCovers...) {
		if u = strings.TrimSpace(u); u == "" {
			continue
		}
		if _, _, isConn := connAddress(c); isConn && u == c.BaseURL {
			// A connection's address is a host and port: its host is
			// checked as a web address on it would be.
			u = "https://" + u[strings.Index(u, "://")+3:]
		}
		if err := RefuseNonPublicHost(strings.ReplaceAll(u, "*", "x")); err != nil {
			if UserIsAdmin(c.Owner) {
				return fmt.Errorf("this credential reaches public addresses only (%v): %s", err, InternalReachResaveHint)
			}
			return fmt.Errorf("a personal credential can reach public addresses only (%v): an administrator sets up credentials for internal services", err)
		}
	}
	return nil
}

// callerMayDispatch is WHO may spend this key, asked where every path meets.
// It used to be asked only in the tool wrappers (api tools, fetch_via), so a
// path that went around them spent keys its caller was never given: the
// fetch_url_<cred> catalog tools, standing polls with no user at all, and an
// agent whose scope had turned the credential off. The session's user must be
// allowed the credential (open, named in its Access list, their own, or lent
// to them) and the agent must not have it switched off. A call with no user
// reaches only open credentials. A credential synthesized in-process for one
// call (inlineSecret: a media upload's configured key) has no record to ask.
func (s *SecureAPI) callerMayDispatch(c SecureCredential, sess *ToolSession) error {
	if c.connection != "" {
		return sess.ConnectionBarred(c.connection)
	}
	if c.inlineSecret != "" {
		return nil
	}
	user := sessUsername(sess)
	if !s.userMayUseIn(c, user, sessAgentID(sess)) {
		if user == "" {
			return fmt.Errorf("credential %q is limited to named people, and this call runs as no one: it cannot use it", c.Name)
		}
		return fmt.Errorf("credential %q is not shared with you: an admin grants access via Access in Administrator > Integrations > API Credentials", c.Name)
	}
	if sess.CredentialDenied(c.Name) {
		return fmt.Errorf("credential %q is switched off for this agent (its credential scope)", c.Name)
	}
	return nil
}

// PollMayUse says whether owner may set a STANDING poll on a credential (the
// bridge tool, a rest_poll connector): both go live with no approval, so they
// are held to what the owner may spend, and a SECURED credential is refused,
// since it is reached only through the tools bound to it and a poll is not one.
// Nor is a call the credential asks about first (method, when given, is the
// poll's): a poll fires with nobody there to ask.
// Checked when the poll is made; dispatch asks again on every fire.
func (s *SecureAPI) PollMayUse(owner, name string, method ...string) error {
	c, ok := s.Resolve(name, owner)
	if !ok {
		return fmt.Errorf("no API credential named %q", name)
	}
	if !s.UserMayUse(c, owner) {
		return fmt.Errorf("credential %q is not shared with you: an admin grants access via Access in Administrator > Integrations > API Credentials", name)
	}
	if s.EffectiveSecured(c, owner) {
		return fmt.Errorf("credential %q is SECURED: a standing poll cannot use it; poll through a tool bound to it instead", name)
	}
	m := "GET"
	if len(method) > 0 && strings.TrimSpace(method[0]) != "" {
		m = method[0]
	}
	if c.AsksBefore(m) {
		return fmt.Errorf("credential %q asks before %s calls, and a standing poll runs with nobody there to ask", name, strings.ToUpper(m))
	}
	return nil
}

// dispatch is the handler logic for one credential's tool. Validates
// the URL, reads the encrypted secret, builds the request with auth
// attached, executes, and either returns the response body as text
// (capped at secureAPIMaxResponseBytes) or writes raw bytes to a
// workspace file when save_to is set (capped at secureAPIMaxSaveBytes).
//
// sess is consulted only for the save_to path, which needs a workspace
// dir. nil sess just disables save_to.
//
// The call's state is apiCall and each phase is a method on it. A phase
// that ends the call early returns false, and what it handed back is parked
// by exit for this function to return.
func (s *SecureAPI) dispatch(c SecureCredential, args map[string]any, sess *ToolSession) (string, error) {
	ac := &apiCall{s: s, c: c, args: args, sess: sess}
	if !ac.admit() {
		return ac.ret, ac.retErr
	}
	if !ac.target() {
		return ac.ret, ac.retErr
	}
	if !ac.allowed() {
		return ac.ret, ac.retErr
	}
	if !ac.loadSecret() {
		return ac.ret, ac.retErr
	}
	if !ac.online() {
		return ac.ret, ac.retErr
	}
	// Derive from the TURN's context, not Background. Every governed call —
	// fetch_url, api-mode temp tools, connectors, the image poll — went through
	// here detached, so Stop cancelled the agent loop while the HTTP call it was
	// waiting on ran to completion. On a single 30s request that reads as a slow
	// cancel; on a tool that makes many calls in sequence it reads as Stop not
	// working at all.
	parent := sess.Context()
	if sess == nil {
		if c, ok := args[secureCtxArg].(context.Context); ok && c != nil {
			parent = c
		}
	}
	baseCtx, releaseConn := ac.connector.DeriveCancelCtx(parent)
	defer releaseConn()
	ac.timeout()
	ctx, cancel := context.WithTimeout(baseCtx, ac.callTimeout)
	defer cancel()
	ac.ctx = ctx
	if !ac.build() {
		return ac.ret, ac.retErr
	}
	if !ac.authorize() {
		return ac.ret, ac.retErr
	}
	ac.redactions()
	if !ac.client() {
		return ac.ret, ac.retErr
	}
	if !ac.send() {
		return ac.ret, ac.retErr
	}
	defer ac.resp.Body.Close()
	ac.dropRejectedToken()
	if !ac.saveFile() {
		return ac.ret, ac.retErr
	}
	if !ac.read() {
		return ac.ret, ac.retErr
	}
	ac.reply()
	return ac.ret, ac.retErr
}

// StreamRequest is a call through a credential whose reply the caller reads
// as it arrives instead of having it collected: a git pack, far larger than
// any reply a tool or script reads whole.
type StreamRequest struct {
	URL, Method string
	Headers     map[string]string
	Body        io.Reader // nil for none; a *bytes.Reader sends its length
	Timeout     time.Duration
}

// OpenStream sends r through credName with every check a dispatch makes:
// who may spend the key, the allow and deny lists, Private mode, the daily
// cap, auth added last, the reply's secret redaction aside (a stream is
// passed on, not shown). It hands back the live response; the caller reads
// it and calls done with how many bytes it read, which closes it and records
// the call in the credential's audit.
func (s *SecureAPI) OpenStream(sess *ToolSession, credName string, r StreamRequest) (*http.Response, func(n int64), error) {
	c, ok := s.resolveFor(sess, credName)
	if !ok {
		return nil, nil, fmt.Errorf("credential %q not registered", credName)
	}
	return s.openStream(sess, c, r)
}

// openStream is OpenStream through credential c, resolved.
func (s *SecureAPI) openStream(sess *ToolSession, c SecureCredential, r StreamRequest) (*http.Response, func(n int64), error) {
	args := map[string]any{"url": r.URL, "method": r.Method}
	if h := toolCallHeaderArgs(r.Headers); h != nil {
		args["request_headers"] = h
	}
	ac := &apiCall{s: s, c: c, args: args, sess: sess, stream: r.Body}
	failed := func() error {
		if ac.retErr != nil {
			return ac.retErr
		}
		return fmt.Errorf("%s", strings.TrimSpace(ac.ret))
	}
	for _, phase := range []func() bool{ac.admit, ac.target, ac.allowed, ac.loadSecret, ac.online} {
		if !phase() {
			return nil, nil, failed()
		}
	}
	var parent context.Context = context.Background()
	if sess != nil {
		parent = sess.Context()
	}
	baseCtx, releaseConn := ac.connector.DeriveCancelCtx(parent)
	ac.callTimeout = r.Timeout
	ctx, cancel := context.WithTimeout(baseCtx, r.Timeout)
	ac.ctx = ctx
	release := func() { cancel(); releaseConn() }
	redactions := func() bool { ac.redactions(); return true } // a failure's message is redacted too
	for _, phase := range []func() bool{ac.build, ac.authorize, redactions, ac.client, ac.send} {
		if !phase() {
			release()
			return nil, nil, failed()
		}
	}
	ac.dropRejectedToken()
	resp := ac.resp
	done := func(n int64) {
		resp.Body.Close()
		ac.auditEntry.Status = resp.StatusCode
		ac.auditEntry.ResponseBytes = int(n)
		s.recordAudit(ac.auditEntry)
		s.touch(c.Name)
		release()
	}
	return resp, done, nil
}

// apiCall is one call through a credential: the checks that decide whether
// it may go, the request with the secret attached, and the reply the caller
// reads. Each field is a local of the function it was cut from; dispatch is
// now the order of the phases, and keeps the call's three cleanups as its
// defers.
type apiCall struct {
	s    *SecureAPI
	c    SecureCredential
	args map[string]any
	sess *ToolSession

	// What is asked for, resolved and checked (target, allowed).
	rawURL   string
	method   string
	body     string
	stream   io.Reader // a streamed request's body (OpenStream), in place of body
	saveTo   string
	savePath string
	saveRoot string // the workspace savePath is in, which the write may not leave
	parsed   *url.URL

	// The secret and whose call it is (loadSecret). recipientOwn: the caller
	// is somebody this key is lent to, and the call goes out with their own
	// account instead (recipientUsesOwn), decided in allowed.
	secret       string
	callUser     string
	recipientOwn bool

	// Where it may go and for how long (online, timeout). ctx is the call's
	// own, made in dispatch so its cancel is deferred there.
	connector   *NetworkConnector
	callTimeout time.Duration
	ctx         context.Context

	// The request, its auth, and what the reply must not show (build,
	// authorize, redactions, client).
	req         *http.Request
	oauthBearer string   // captured for redaction
	awsSecrets  []string // an AWS signing's secret key and session token, for redaction
	redactList  []string
	httpClient  *http.Client

	// The reply (send, saveFile, read, reply).
	resp       *http.Response
	auditEntry SecureAPIAuditEntry
	ct         string
	bodyBytes  []byte
	truncated  bool

	// ret and retErr are what the call hands back, parked by exit.
	ret    string
	retErr error
}

// exit records what an early return hands back and tells the driver to take
// it.
func (ac *apiCall) exit(out string, err error) bool {
	ac.ret, ac.retErr = out, err
	return false
}

func (ac *apiCall) admit() bool {
	s := ac.s
	c := ac.c
	sess := ac.sess
	if !s.ready() {
		return ac.exit("", fmt.Errorf("secure-api store not initialized"))
	}
	// Fail-closed on Disabled. BuildTools already hides disabled
	// credentials from the LLM catalog, but pre-existing watchers and
	// approved api-mode temp tools dispatch through this path
	// directly and would otherwise keep firing. Secured credentials
	// stay dispatchable on purpose (their declaring tools keep working);
	// Disabled is the hard kill switch.
	if c.Disabled {
		return ac.exit("", s.disabledError(c))
	}
	if err := s.callerMayDispatch(c, sess); err != nil {
		return ac.exit("", err)
	}
	return true
}

func (ac *apiCall) target() bool {
	c := ac.c
	args := ac.args
	sess := ac.sess
	ac.rawURL = strings.TrimSpace(StringArg(args, "url"))
	if ac.rawURL == "" {
		return ac.exit("", fmt.Errorf("url is required"))
	}
	// Resolve a path-only URL against the credential's Base URL. LLMs
	// routinely author api-mode tools with url_template "/v1/posts"
	// (natural, since the credential already names the host) — but the
	// allowlist below matches raw strings, so a relative path could
	// NEVER pass it, and the resulting refusal blamed the credential's
	// config. The admin then chased base_url/endpoint "fixes" that
	// couldn't help (observed: a four-round misconfiguration spiral).
	// Joining here makes the natural authoring shape work and keeps
	// the allowlist semantics unchanged for absolute URLs.
	if strings.HasPrefix(ac.rawURL, "/") && !strings.HasPrefix(ac.rawURL, "//") {
		if base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/"); base != "" {
			ac.rawURL = base + ac.rawURL
		} else {
			return ac.exit("", fmt.Errorf("url %q is a path with no host, and credential %q has no Base URL to resolve it against, author the tool with an absolute https:// URL, or set the credential's Base URL", ac.rawURL, c.Name))
		}
	}
	ac.method = strings.ToUpper(strings.TrimSpace(StringArg(args, "method")))
	if ac.method == "" {
		ac.method = "GET"
	}
	ac.body = StringArg(args, "body")
	ac.saveTo = strings.TrimSpace(StringArg(args, "save_to"))
	if ac.saveTo != "" && (sess == nil || sess.WorkspaceDir == "") {
		return ac.exit("", fmt.Errorf("save_to requires a session with WorkspaceDir set"))
	}
	// Pre-validate the save path before firing the request — no point
	// fetching megabytes of audio just to discover the path was bad.
	if ac.saveTo != "" {
		resolved, err := ResolveWorkspacePath(sess.WorkspaceDir, ac.saveTo)
		if err != nil {
			return ac.exit("", fmt.Errorf("save_to: %w", err))
		}
		ac.savePath, ac.saveRoot = resolved, sess.WorkspaceDir
	}
	return true
}

func (ac *apiCall) allowed() bool {
	s := ac.s
	c := ac.c
	sess := ac.sess
	// A credential lent for READS is held to reads, however wide the owner's
	// own use of it is. Enforced here rather than by narrowing AllowedMethods
	// on the record, so the owner's own turns are untouched and the grant
	// stays readable as what it is.
	//
	// This is the point of the two lists: a write through somebody else's key
	// arrives at the far end as THEM, and no allowlist downstream can tell the
	// two apart afterwards.
	//
	// Somebody who connected their own account for it goes out as themselves
	// on every call, so the lend's limit does not apply to them: it limits
	// what the OWNER's key does (recipientUsesOwn). A write by somebody who
	// has not is refused with the way to connect one, not with a request for
	// a wider lend.
	user := sessUsername(sess)
	ac.recipientOwn = s.recipientUsesOwn(c, user)
	// An app that lends this key to the people using it as theirs only
	// ("own"): every call, reads included, waits for their own account.
	if c.appOwnOnly && !ac.recipientOwn {
		refused := s.refuse(c, sess, ac.method, ac.rawURL, fmt.Sprintf(
			"%s was not sent: in this app, %q is used with your own account, not %s's. Connect yours under Extensions > Connected accounts (%q, from %s), and it can be made",
			ac.method, c.Name, c.Owner, c.Name, c.Owner))
		sessConnectNeeded(sess, c.Owner, c.Name)
		return ac.exit("", credentialConnectError{owner: c.Owner, name: c.Name, err: refused})
	}
	if readOnlyForUser(c, user, sessAgentID(sess)) && !ac.recipientOwn && !(credentialCallReads(c, ac.method, ac.rawURL) && !bodyOverridesMethod(ac.method, ac.body)) {
		refused := s.refuse(c, sess, ac.method, ac.rawURL, fmt.Sprintf(
			"%s was not sent: %s lent you %q for reads, and this call writes. A write goes out as you, with your own account: connect yours under Extensions > Connected accounts (%q, lent by %s), and it can be made. Until then, say what it would write",
			ac.method, c.Owner, c.Name, c.Name, c.Owner))
		sessConnectNeeded(sess, c.Owner, c.Name)
		return ac.exit("", credentialConnectError{owner: c.Owner, name: c.Name, err: refused})
	}

	// Method allowlist check. Empty list = all methods allowed
	// (legacy). When set, anything outside the list is rejected
	// before URL/auth work — a read-only credential with
	// AllowedMethods=["GET","HEAD"] denies POST/DELETE etc. cleanly.
	if len(c.AllowedMethods) > 0 {
		ok := false
		for _, m := range c.AllowedMethods {
			if strings.ToUpper(strings.TrimSpace(m)) == ac.method {
				ok = true
				break
			}
		}
		if !ok {
			return ac.exit("", s.refuse(c, sess, ac.method, ac.rawURL, fmt.Sprintf(
				"method %s not allowed for credential %q (allowed: %v)", ac.method, c.Name, c.AllowedMethods)))
		}
	}

	// URL allowlist check. THIS IS THE LINCHPIN. If the LLM somehow
	// produces a URL outside the allowed pattern, we refuse — no
	// header is ever attached.
	if why := credentialURLTrick(ac.rawURL); why != "" {
		return ac.exit("", s.refuse(c, sess, ac.method, ac.rawURL, fmt.Sprintf(
			"url %q is not sent with credential %q: it has %s, which reads as one path to the allow-list and another to the server. Write the plain path", ac.rawURL, c.Name, why)))
	}
	if !urlAllowedByCredential(c, ac.rawURL) {
		// Render the SEMANTICS of an empty endpoint list, not the bare
		// "[]" — models (and admins) reliably misread "endpoints=[]"
		// as "nothing is allowed" when empty actually means everything
		// under base_url. Show the resolved meaning inline, where it's
		// read, instead of hoping a rule sentence elsewhere wins.
		eps := "(empty: every path under base_url is allowed; the endpoint list is NOT the problem)"
		if len(c.AllowedEndpoints) > 0 {
			eps = fmt.Sprintf("%v", c.AllowedEndpoints)
		}
		baseErr := fmt.Sprintf("url %q is not allowed for credential %q (base_url=%q, endpoints=%s", ac.rawURL, c.Name, c.BaseURL, eps)
		if p := strings.TrimSpace(c.AllowedURLPattern); p != "" {
			baseErr += fmt.Sprintf(", legacy_pattern=%q", p)
		}
		if len(c.AlsoCovers) > 0 {
			baseErr += fmt.Sprintf(", also_covers=%v", c.AlsoCovers)
		}
		baseErr += ")"
		// Say WHICH check failed. The raw config dump alone has sent
		// both LLMs and admins down the wrong path — "endpoints=[]"
		// reads as "nothing is allowed" when empty actually means
		// EVERYTHING under base_url, and a www-vs-bare-host mismatch
		// is invisible unless someone diffs the strings by eye.
		if base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/"); base != "" {
			if ac.rawURL != base && !strings.HasPrefix(ac.rawURL, base+"/") {
				baseErr += fmt.Sprintf(". DIAGNOSIS: the request's scheme+host does not match Base URL %q or any server in Also covers, they must match EXACTLY (https vs http, and www.host vs bare host count as DIFFERENT hosts). The Allowed Endpoints list is NOT the problem. Fix: correct the Base URL, add the server to the credential's Also covers if the same key belongs there, or author the tool with a path-only url so it inherits the credential's host", c.BaseURL)
			} else {
				baseErr += fmt.Sprintf(". DIAGNOSIS: the host matches; the PATH is outside Allowed Endpoints %v. An EMPTY list allows every path under Base URL; a non-empty list allows ONLY the listed patterns: add the missing pattern or clear the list", c.AllowedEndpoints)
			}
		}
		return ac.exit("", credMisconfigEscalation(c.Name, baseErr, noteCredRejection(c.Name)))
	}

	// URL deny patterns: applied after the allowlist for fine-grained
	// carve-outs ("allow Vapi but never /billing/**"). Each pattern
	// uses the same glob shape as AllowedURLPattern.
	if deny := urlDeniedByCredential(c, ac.rawURL); deny != "" {
		return ac.exit("", fmt.Errorf("url %q matches deny pattern %q for credential %q", ac.rawURL, deny, c.Name))
	}

	// Daily call cap: count successful (non-error) audit entries in
	// the last 24h. Non-zero MaxCallsPerDay activates the cap.
	var err error
	ac.parsed, err = url.Parse(ac.rawURL)
	if err != nil {
		return ac.exit("", fmt.Errorf("invalid url: %w", err))
	}
	// http is allowed only when the credential's allow-list explicitly opts in
	// (e.g. a LAN appliance served over http). Honor BOTH the new BaseURL
	// scheme and the legacy AllowedURLPattern prefix — checking only the legacy
	// field left http base_url credentials unable to make any call.
	allowsHTTP := strings.HasPrefix(c.AllowedURLPattern, "http://") ||
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.BaseURL)), "http://") ||
		alsoCoversURL(c, ac.rawURL) // matched an entry written with its own scheme
	if ac.parsed.Scheme != "https" && !allowsHTTP {
		baseErr := fmt.Sprintf("non-https URL not allowed for credential %q (set the credential's Base URL to http:// if the host is plain-http)", c.Name)
		return ac.exit("", credMisconfigEscalation(c.Name, baseErr, noteCredRejection(c.Name)))
	}
	// Both config gates passed — the credential can reach this URL; reset the
	// repeated-rejection escalation so a later, unrelated mistake starts fresh.
	clearCredRejections(c.Name)
	return true
}

func (ac *apiCall) loadSecret() bool {
	// Type "none" carries no auth — public unauthenticated endpoints.
	// Skip the secret-load gate; the dispatch switch below also skips
	// the auth-injection branch for this type. AllowedURLPattern,
	// audit logging, rate limits, and HTTPS enforcement still apply.
	s := ac.s
	c := ac.c
	sess := ac.sess
	// Hoisted out of the branch below: the 401 handler after the response needs
	// to know WHOSE token was rejected, and an authorization_code credential is
	// per-user by definition.
	ac.callUser = sessUsername(sess)
	if c.Type == SecureCredAWS && c.AWSMachine {
		// Signed with this machine's AWS identity, resolved as it signs: no
		// stored secret to read.
		return true
	}
	if c.Type != SecureCredNone && c.inlineSecret != "" {
		// A synthesized credential brings its own secret; there is nothing in
		// the store under this name to look up.
		ac.secret = c.inlineSecret
	} else if c.Type != SecureCredNone {
		if c.IsAuthCode() {
			// Interactive OAuth: use the CALLING user's per-user access token
			// (refreshed when expired). secret holds the bearer token; the OAuth2
			// injection branch below uses it directly instead of minting one.
			// The turn's context, for the reason DeriveCancelCtx states below:
			// a mint that outlives a Stop holds the call it was minting for.
			tctx, cancel := context.WithTimeout(sess.Context(), 30*time.Second)
			tok, terr := s.userAccessToken(tctx, c, ac.callUser)
			cancel()
			if terr != nil || tok == "" {
				// userAccessToken already distinguishes "never connected" from
				// "connection expired and could not be renewed" — pass its
				// wording through rather than replacing both with the first one,
				// which sent people to click Connect on an account that WAS
				// connected and had just lost its refresh token.
				if terr != nil {
					return ac.exit("", terr)
				}
				return ac.exit("", fmt.Errorf("you haven't connected your %q account yet: click Connect on your Account page (Connected accounts)", c.Name))
			}
			ac.secret = tok
		} else {
			var ok bool
			var readable bool
			ac.secret, readable, ok = s.resolveSecretRead(c, ac.callUser)
			// Their own account, on a key lent to them: every call, reads
			// included, and no falling back to the owner's when it fails.
			if ac.recipientOwn {
				ac.secret, ok = s.recipientOwnSecret(c, ac.callUser)
				readable = true
			}
			if !readable {
				// The store could not answer. The credential is not missing
				// anything, and telling somebody to re-add it would have them
				// replace a key that is present and correct - which is what
				// the old wording did, because Get reports a failed read as
				// "not found".
				return ac.exit("", fmt.Errorf("could not read the stored secret for %q right now: the credential is intact, the STORE did not answer. Check Maintenance in the admin console for database read failures, and retry", c.Name))
			}
			if !ok || ac.secret == "" {
				if c.IsPerUser() {
					return ac.exit("", fmt.Errorf("you haven't connected your %q account yet: set your key on your Account page (Connected accounts)", c.Name))
				}
				// Named for WHERE it actually is, and whose it is. "the admin
				// UI" was wrong twice: credentials moved under Extensions, and
				// a user-owned one is not in the admin list at all (that list
				// is global-only), so it sent the owner to a page their
				// credential cannot appear on.
				//
				// The draft case is named because it is the likeliest: a
				// credential authored by Builder, or added and not finished,
				// exists with everything except its key.
				if c.Owner != "" {
					return ac.exit("", fmt.Errorf("credential %q has no stored secret. If it was drafted and never finished, open Extensions -> API credentials and set its key; the record is there, only the secret is missing", c.Name))
				}
				return ac.exit("", fmt.Errorf("credential %q has no stored secret. An administrator sets it under Admin -> Extensions -> API Credentials; if it was drafted and never finished, the record is there and only the secret is missing", c.Name))
			}
		}
	}
	return true
}

func (ac *apiCall) online() bool {
	// Derive ctx from the session's NetworkConnector so a Private
	// toggle mid-flight CANCELS this HTTP call (context.Canceled
	// propagates through client.Do, returning early instead of
	// completing the request). Layer the per-call timeout on top so
	// the call still has its own deadline cap.
	sess := ac.sess
	if sess != nil {
		ac.connector = sess.Network
		// A session built for one call (a media upload) carries only the
		// turn's context: read the turn's Private switch from it, or the
		// upload went out on a turn with the network off.
		if ac.connector == nil && sess.Ctx != nil {
			ac.connector = NetworkConnectorFromContext(sess.Ctx)
		}
	}
	// Network egress is OFF for this turn (Private mode). Fail fast with a CLEAR
	// reason — otherwise the request cancels and surfaces as a generic "context
	// canceled" that the model misreads as the host being down (it then tells
	// the user the firewall is unreachable, which is wrong).
	if ac.connector != nil && !ac.connector.Allowed() {
		return ac.exit("", fmt.Errorf("blocked by Private mode: network egress is OFF for this turn, so the call to %q was NOT attempted. The credential and host are fine: this is a local privacy setting, NOT a connectivity or firewall problem. To reach it, turn off Private mode on this agent (or dispatch to an agent that has network). Do NOT report the host as down or unreachable", ac.rawURL))
	}
	return true
}

func (ac *apiCall) timeout() {
	args := ac.args
	ac.callTimeout = secureAPIRequestTimeout()
	if _, isUpload := args[secureUploadArg].(*FileUpload); isUpload {
		// A file goes over the wire at whatever the link allows; the 30s cap
		// that suits an API call would abort a photo on a slow uplink.
		ac.callTimeout = TuneDuration("tune_secure_api_upload_timeout")
	}
	if secs := secureTimeoutSeconds(args); secs > 0 {
		ac.callTimeout = time.Duration(secs) * time.Second
	}
}

func (ac *apiCall) build() bool {
	c := ac.c
	args := ac.args
	sess := ac.sess
	upload, _ := args[secureUploadArg].(*FileUpload)
	var bodyReader io.Reader
	switch {
	case upload != nil:
		bodyReader = upload.Reader // wrapped into a multipart stream below
	case ac.stream != nil:
		bodyReader = ac.stream
	case ac.body != "":
		bodyReader = bytes.NewReader([]byte(ac.body))
	}
	var err error
	ac.req, err = http.NewRequestWithContext(ac.ctx, ac.method, ac.parsed.String(), bodyReader)
	if err != nil {
		return ac.exit("", fmt.Errorf("build request: %w", err))
	}

	// Default User-Agent — matches the sandbox hook fetch + fetch_url.
	// Terse, opaque, no version, no reference URL — slips past the
	// dumb anti-bot heuristics that trip on "Go-http-client",
	// "+http://" reference patterns, or words like "hook"/"bot".
	// Caller-supplied request_headers["User-Agent"] overrides.
	ac.req.Header.Set("User-Agent", "gohort/call")

	// Caller-supplied headers first; auth applied last so it can't
	// be overridden.
	// Where the methods are limited (the credential's own list, or a lend
	// for reads), a method-override header is dropped: APIs that honour one
	// turn a permitted GET or POST into the DELETE the limit refused.
	methodsLimited := len(c.AllowedMethods) > 0 || readOnlyForUser(c, sessUsername(sess), sessAgentID(sess))
	if hdrs, ok := args["request_headers"].(map[string]any); ok {
		for k, v := range hdrs {
			if str, ok := v.(string); ok {
				lower := strings.ToLower(k)
				// A field credential's auth is the caller's own, written with
				// stand-ins that are swapped as it leaves (secure_fields.go).
				if lower == "proxy-authorization" || (lower == "authorization" && c.Type != SecureCredFields) {
					continue
				}
				if methodsLimited && (lower == "x-http-method-override" || lower == "x-http-method" || lower == "x-method-override") {
					continue
				}
				ac.req.Header.Set(k, str)
			}
		}
	}
	// Multipart conversion runs AFTER caller headers so the boundary
	// Content-Type it sets cannot be overwritten by one of them. mimebody
	// rewrites Body into a stream that emits the form as the source is read and
	// sets ContentLength -1, so the file is never held whole.
	if upload != nil {
		field := strings.TrimSpace(upload.FieldName)
		if field == "" {
			field = "file"
		}
		if err := mimebody.ConvertFormFile(ac.req, field, upload.FileName, upload.Fields, upload.ByteLimit); err != nil {
			return ac.exit("", fmt.Errorf("build upload: %w", err))
		}
	}
	if ac.body != "" && ac.req.Header.Get("Content-Type") == "" {
		ct := ""
		if v, ok := args["__content_type"].(string); ok {
			ct = strings.TrimSpace(v)
		}
		if ct == "" {
			ct = "application/json"
		}
		ac.req.Header.Set("Content-Type", ct)
	}
	return true
}

func (ac *apiCall) authorize() bool {
	s := ac.s
	c := ac.c
	switch c.Type {
	case SecureCredBearer:
		ac.req.Header.Set("Authorization", "Bearer "+ac.secret)
	case SecureCredHeader:
		ac.req.Header.Set(c.ParamName, ac.secret)
	case SecureCredQuery:
		q := ac.req.URL.Query()
		q.Set(c.ParamName, ac.secret)
		ac.req.URL.RawQuery = q.Encode()
	case SecureCredBasicAuth:
		// Username is stored as plain config (c.Username) so it shows on
		// re-edit; the secret holds only the password. Combine them here.
		// Legacy credentials with no separate username carry "user:pass" in
		// the secret directly — the else-if keeps those working.
		pair := ac.secret
		if c.Username != "" {
			pair = c.Username + ":" + ac.secret
		} else if !strings.Contains(ac.secret, ":") {
			return ac.exit("", fmt.Errorf("basic_auth needs a username on the credential, or a 'username:password' secret"))
		}
		auth := base64.StdEncoding.EncodeToString([]byte(pair))
		ac.req.Header.Set("Authorization", "Basic "+auth)
	case SecureCredOAuth2:
		if c.IsAuthCode() {
			// Interactive consent: `secret` already holds the calling user's
			// per-user access token (resolved + refreshed above). Inject directly.
			ac.req.Header.Set("Authorization", "Bearer "+ac.secret)
			ac.oauthBearer = ac.secret
			break
		}
		// apiclient mints/caches/refreshes the access token and sets the
		// Authorization header; we capture the token for redaction.
		tok, oerr := s.oauthSetToken(c, ac.secret, ac.req)
		if oerr != nil {
			return ac.exit("", fmt.Errorf("oauth token for %q: %w", c.Name, oerr))
		}
		ac.oauthBearer = tok
	case SecureCredNone:
		// Public unauthenticated endpoint — no auth header injected.
	case SecureCredFields:
		// The caller wrote where the secrets go, with stand-ins.
		return ac.swapStandIns()
	case SecureCredAWS:
		// Last, over the request as it will be sent: the signature covers
		// its headers and the hash of its body.
		return ac.signAWS()
	default:
		return ac.exit("", fmt.Errorf("unknown credential type %q", c.Type))
	}
	return true
}

func (ac *apiCall) redact(s string) string {
	for _, sec := range ac.redactList {
		if sec == "" || len(sec) < 4 {
			continue
		}
		s = strings.ReplaceAll(s, sec, "[REDACTED]")
	}
	return s
}

func (ac *apiCall) redactions() {
	c := ac.c
	// Build the redaction set BEFORE the request fires. Any string in
	// this slice will be replaced with [REDACTED] in any text we
	// return to the LLM (response body OR error message). Covers the
	// raw secret plus, for basic_auth, the base64-encoded form.
	ac.redactList = []string{ac.secret}
	if c.Type == SecureCredBasicAuth {
		pair := ac.secret
		if c.Username != "" {
			pair = c.Username + ":" + ac.secret
		}
		ac.redactList = append(ac.redactList, base64.StdEncoding.EncodeToString([]byte(pair)))
	}
	if ac.oauthBearer != "" {
		ac.redactList = append(ac.redactList, ac.oauthBearer)
	}
	ac.redactList = append(ac.redactList, ac.awsSecrets...)
	if c.Type == SecureCredFields {
		ac.redactList = append(ac.redactList, ac.fieldRedactions()...)
	}
	// And each one as it appears once encoded: a query-param key sits in the
	// request URL percent-encoded, and Go's transport errors quote that URL
	// whole; a JSON body escapes "/" and "+". A key with any of those
	// characters walked past a match on its raw form alone.
	for _, sec := range append([]string(nil), ac.redactList...) {
		if sec == "" {
			continue
		}
		enc, _ := json.Marshal(sec)
		for _, v := range []string{url.QueryEscape(sec), url.PathEscape(sec), strings.Trim(string(enc), `"`), strings.ReplaceAll(sec, "/", `\/`)} {
			if v != sec {
				ac.redactList = append(ac.redactList, v)
			}
		}
	}
}

func (ac *apiCall) client() bool {
	s := ac.s
	c := ac.c
	// Client cap must match the context cap, or the shorter of the two wins
	// and the override above is silently undone.
	ac.httpClient = &http.Client{Timeout: ac.callTimeout, CheckRedirect: credentialRedirectCheck(c)}
	if !s.reachesInternal(c) {
		// Public addresses only, checked on the address actually dialled (a
		// name that resolves inward, a DNS answer that changes, a redirect),
		// not only on the URL as written.
		if err := RefuseNonPublicHost(ac.rawURL); err != nil {
			why := fmt.Errorf("%w: credential %q may reach public addresses only", err, c.Name)
			if c.Owner != "" && UserIsAdmin(c.Owner) {
				// An administrator's saved before the mark, or moved
				// without the proof: say how to get it back.
				why = fmt.Errorf("%w: %s", why, InternalReachResaveHint)
			}
			return ac.exit("", why)
		}
		ac.httpClient.Transport = NewPublicHTTPClient().Transport
	}
	if c.InsecureSkipTLS {
		// Per-credential opt-out of cert verification (self-signed / IP-addressed
		// LAN appliances). Scoped to this credential's allow-listed host only.
		ac.httpClient.Transport = skipVerify(ac.httpClient.Transport)
	}
	return true
}

// skipVerify is rt with certificate verification off, built on rt itself, so
// a credential held to public addresses stays held to them: replacing the
// transport with a fresh default one dropped that rule along with the check.
func skipVerify(rt http.RoundTripper) http.RoundTripper {
	base, _ := rt.(*http.Transport)
	if base == nil {
		base = http.DefaultTransport.(*http.Transport)
	}
	tr := base.Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	return tr
}

func (ac *apiCall) send() bool {
	s := ac.s
	c := ac.c
	sess := ac.sess
	// Counted on its own, not read off the audit ring: that keeps the last
	// 50 entries by default, so a cap above 50 could never be reached. The
	// call takes its place just before it is sent (two at once cannot both slip
	// under the cap) and gives it back if it never reaches the server.
	// A priced call that would take the person it is made for (or the key
	// that asked) past their monthly limit is not sent. Who that is rides
	// the call's context; a call made with none is its session's person's.
	payCtx := ac.req.Context()
	if costledger.SpenderFrom(payCtx).Person == "" && sess != nil {
		payCtx = costledger.WithSpender(payCtx, costledger.Spender{Person: sess.Username})
	}
	if c.CostPerCall > 0 {
		if why := costledger.OverCap(payCtx, c.CostPerCall); why != "" {
			return ac.exit("", fmt.Errorf("not sent through credential %q: %s", c.Name, why))
		}
	}
	capReserved := false
	if c.MaxCallsPerDay > 0 {
		count, ok := s.reserveDailyCall(c)
		if !ok {
			return ac.exit("", fmt.Errorf("daily cap of %d reached for credential %q (%d calls in the last 24h): raise the cap in admin if this is legitimate", c.MaxCallsPerDay, c.Name, count))
		}
		capReserved = true
	}
	var err error
	ac.resp, err = ac.httpClient.Do(ac.req)
	if err == nil {
		// Cost hook: the request reached the endpoint (any status code is
		// billable), so price it into the per-source cost ledger. No-op when
		// this credential's CostPerCall is 0.
		// Attributed through the request's own context, so a render or an
		// api-mode call a PEER triggered is priced to that peer instead of
		// reading exactly like the operator's own spend.
		RecordExternalCostFor(payCtx, "cred:"+c.Name, c.Name, c.CostPerCall)
	}
	ac.auditEntry = SecureAPIAuditEntry{
		CredentialName: c.Name,
		Owner:          c.Owner,
		DispatchedBy:   sessUsername(sess),
		Agent:          sessAgent(sess),
		Method:         ac.method,
		URL:            ac.rawURL,
		Timestamp:      time.Now(),
	}
	// A call made for a peer is kept as the peer's, by its address alone:
	// this instance keeps nothing of a peer's request, and a search's query
	// rides in the query string.
	if peer := PeerRequestOf(ac.req.Context()); peer != "" {
		ac.auditEntry.DispatchedBy = "peer:" + peer
		ac.auditEntry.URL = urlWithoutQuery(ac.rawURL)
	}
	if err != nil {
		ac.auditEntry.Error = ac.redact(err.Error())
		s.recordAudit(ac.auditEntry)
		// Private mode flipped ON mid-call → the context was cancelled. Report
		// the real reason, not a "request failed" the model reads as host-down.
		if ac.connector != nil && !ac.connector.Allowed() {
			return ac.exit("", fmt.Errorf("blocked by Private mode: network egress was turned OFF mid-call, so the request to %q was cancelled, this is a privacy setting, NOT a host/connectivity failure. Turn off Private mode to reach it", ac.rawURL))
		}
		// A TIMEOUT is usually transient (slow LAN appliance, connection warmup,
		// a momentary blip) — NOT a sign the IP / scheme / port / credential is
		// wrong. Steer the model away from confidently misdiagnosing a one-off
		// timeout as a config error and sending the user to change settings.
		if isTimeoutErr(err) {
			host := ac.rawURL
			if ac.parsed != nil && ac.parsed.Host != "" {
				host = ac.parsed.Host
			}
			// Retrying is the wrong advice for an endpoint that does real work
			// per request: a music generation timed out three times running
			// at the same cap, each retry told it was probably a blip.
			return ac.exit("", fmt.Errorf("%s did not respond within %s (timeout). That is a wait limit, not a sign the address, scheme, port or credential is wrong: do NOT tell the user to change them over a timeout. If this endpoint does real work per request (a generation, a render, a long report), a retry hits the same limit: raise the wait instead, with timeout_sec on the tool (api, toolbox or shell, up to 300s) or timeout= on a script's fetch_via/fetch_url call, and say so plainly if you cannot. If it is normally fast, it may be a momentary blip: retry once, and if it times out again, stop and report it", host, ac.callTimeout))
		}
		if capReserved {
			s.releaseDailyCall(c) // it never reached the server
		}
		return ac.exit("", fmt.Errorf("request failed: %s", ac.redact(err.Error())))
	}
	return true
}

func (ac *apiCall) dropRejectedToken() {
	s := ac.s
	c := ac.c
	// The provider says this token is no longer good. That is more
	// authoritative than any expiry we stored — and it is the ONLY signal we
	// have when the provider never sent an expires_in, which is the case that
	// used to wedge a credential until a human reconnected it.
	//
	// Drop the access token, keep the refresh token: THIS call still fails
	// (nothing is replayed, so a streaming upload or a non-idempotent request
	// is never re-sent behind the caller's back), and the next one mints a fresh
	// token and works. Placed before every return path below so the recovery
	// happens whatever shape the response takes.
	if ac.resp.StatusCode == http.StatusUnauthorized && c.IsAuthCode() && ac.callUser != "" {
		s.InvalidateUserAccessToken(c.Name, ac.callUser)
	}
	// A connection's client_credentials token, refused, is let go the same
	// way: this call fails, and the next signs in again.
	if ac.resp.StatusCode == http.StatusUnauthorized && c.Type == SecureCredOAuth2 && !c.IsAuthCode() {
		dropConnectionToken(c, ac.secret)
	}
}

func (ac *apiCall) saveFile() bool {
	s := ac.s
	c := ac.c
	// save_to path: read up to the larger save cap and stream straight
	// to disk. The LLM only sees a metadata line, so we don't pay the
	// cost of holding 100MB in memory just to redact-and-discard. Note
	// redaction is NOT applied to the saved bytes — the LLM never reads
	// them, and the typical use is binary content (audio, video) where
	// the secret string is statistically vanishingly unlikely to appear
	// anyway. The audit log records the metadata as usual.
	ac.ct = ac.resp.Header.Get("Content-Type")
	if ac.saveTo != "" {
		// Read with cap+1 so we can detect truncation. ResponseBytes
		// in the audit reflects what we actually wrote.
		var limited io.Reader = io.LimitReader(ac.resp.Body, secureAPIMaxSaveBytes()+1)
		if textualContentType(ac.ct) {
			// Text is redacted like a body the model reads: a reply that
			// echoes the key (a debug route, a next-page link carrying
			// ?api_key=) would otherwise put it in a file the agent, and a
			// script whose key is meant to stay on the server, can open.
			raw, rerr := io.ReadAll(limited)
			if rerr == nil {
				limited = strings.NewReader(ac.redact(string(raw)))
			} else {
				limited = strings.NewReader("")
			}
		}
		written, err := writeWorkspaceFile(ac.saveRoot, ac.savePath, limited, secureAPIMaxSaveBytes())
		if err != nil {
			ac.auditEntry.Status = ac.resp.StatusCode
			ac.auditEntry.Error = ac.redact("save_to write: " + err.Error())
			s.recordAudit(ac.auditEntry)
			return ac.exit("", fmt.Errorf("save_to: %s", ac.redact(err.Error())))
		}
		ac.auditEntry.Status = ac.resp.StatusCode
		ac.auditEntry.ResponseBytes = int(written)
		s.recordAudit(ac.auditEntry)
		s.touch(c.Name)
		return ac.exit(fmt.Sprintf("HTTP %d %s: saved %d bytes to %s (%s). Use attach_file(%q) to deliver to the user.",
			ac.resp.StatusCode, http.StatusText(ac.resp.StatusCode), written, ac.saveTo, ac.ct, ac.saveTo), nil)
	}
	return true
}

func (ac *apiCall) read() bool {
	s := ac.s
	c := ac.c
	args := ac.args
	// Read cap is higher when a response_pipe is going to project the
	// body down before the LLM sees it. Without that hint, we'd cut
	// large JSON mid-string and the pipe (jq) would fail to parse.
	// The pipe-output cap (maxOutput in temptool.go) handles the
	// LLM-visible side, so the pipe path is safe with a larger
	// upstream read.
	pipeFollowing, _ := args["__pipe_following"].(bool)
	scriptReads, _ := args[scriptReadsArg].(bool)
	readCap := secureAPIMaxResponseBytes()
	if pipeFollowing {
		readCap = secureAPIMaxResponseBytesForPipe()
	}
	callerCap, _ := args[secureReadCapArg].(int64)
	if callerCap > 0 {
		readCap = int(min(callerCap, secureAPIMaxSaveBytes()))
	}
	limited := io.LimitReader(ac.resp.Body, int64(readCap)+1)
	var err error
	ac.bodyBytes, err = io.ReadAll(limited)
	if err != nil {
		ac.auditEntry.Status = ac.resp.StatusCode
		ac.auditEntry.Error = ac.redact("body read: " + err.Error())
		s.recordAudit(ac.auditEntry)
		return ac.exit("", fmt.Errorf("read response: %s", ac.redact(err.Error())))
	}
	ac.truncated = false
	if len(ac.bodyBytes) > readCap {
		ac.bodyBytes = ac.bodyBytes[:readCap]
		ac.truncated = true
	}
	if ac.truncated && scriptReads {
		// A script cannot tell a cut body from a whole one: the pipe path
		// drops the marker, and even with it a base64 field just decodes
		// short. Songs came back cut at the same length every time with no
		// error anywhere. So a script gets none of it and the way to get all.
		ac.auditEntry.Status = ac.resp.StatusCode
		ac.auditEntry.Error = "response over the script read cap"
		s.recordAudit(ac.auditEntry)
		return ac.exit("", fmt.Errorf("the response is larger than the %s a script can read in one piece, so none of it was returned: a cut body decodes into a fragment with no error. Pass save_to=\"<file>\" to write the whole response to the workspace (up to %s) and read that file", HumanSize(int64(readCap)), HumanSize(secureAPIMaxSaveBytes())))
	}
	if ac.truncated && callerCap > 0 {
		ac.auditEntry.Status = ac.resp.StatusCode
		ac.auditEntry.Error = "response over the caller's read limit"
		s.recordAudit(ac.auditEntry)
		return ac.exit("", fmt.Errorf("the reply is larger than the %s limit, so none of it was used", HumanSize(int64(readCap))))
	}
	// When piping, suppress the truncation marker — the pipe filters
	// down anyway, the marker would just contaminate the LLM-visible
	// projected output. The pipe operates on whatever bytes we read.
	if pipeFollowing {
		ac.truncated = false
	}
	if redacted := ac.redact(string(ac.bodyBytes)); redacted != string(ac.bodyBytes) {
		ac.bodyBytes = []byte(redacted)
		Debug("[secure_api] redacted secret from response body for credential %q", c.Name)
	}

	ac.auditEntry.Status = ac.resp.StatusCode
	ac.auditEntry.ResponseBytes = len(ac.bodyBytes)
	s.recordAudit(ac.auditEntry)
	s.touch(c.Name)
	return true
}

func (ac *apiCall) reply() bool {
	var sb strings.Builder
	fmt.Fprintf(&sb, "HTTP %d %s\n", ac.resp.StatusCode, http.StatusText(ac.resp.StatusCode))
	// When to come back, on a refusal that says: a caller reading the reply
	// (a service connector, a model told it is rate limited) waits that out
	// instead of sending into the refusal again.
	if s := ac.resp.StatusCode; s == http.StatusTooManyRequests || s == http.StatusServiceUnavailable {
		if ra := strings.TrimSpace(ac.resp.Header.Get("Retry-After")); ra != "" {
			fmt.Fprintf(&sb, "Retry-After: %s\n", ra)
		}
	}
	// An HTML body on an error status is a web PAGE, not an API
	// response — the URL path missed the API entirely (wrong prefix,
	// SPA catch-all route). Dumping kilobytes of <script> tags buries
	// that signal and floods the context; say it outright instead.
	if ac.resp.StatusCode >= 400 {
		if b := strings.TrimSpace(string(ac.bodyBytes)); strings.HasPrefix(b, "<!DOCTYPE") || strings.HasPrefix(b, "<!doctype") || strings.HasPrefix(b, "<html") {
			sb.WriteString(secureAPIHTMLPageNote)
			return ac.exit(sb.String(), nil)
		}
	}
	// A request-shape 4xx (400/404/405/422 — not auth) means the server IS
	// reachable and speaking HTTP; the PATH/QUERY/BODY are wrong, not the
	// protocol or credential. Say the correct read outright — the observed
	// failure: a model gets a 400, concludes from generic web research that
	// "this service must be telnet/impossible," and ABANDONS a working HTTP
	// credential (rebuilds as a shell tool, or blocks the user for the
	// endpoint) instead of just fixing the path.
	if s := ac.resp.StatusCode; (s == 400 || s == 403 || s == 422 || s == 451) && contentRefusal(ac.bodyBytes) {
		// The provider refused WHAT was asked, not how. The request-shape
		// hint below told a model to "iterate the request", and it rephrased
		// the same refused idea a dozen times while a builder rewrote a
		// working tool. The fixed phrase REFUSED THE CONTENT is also how a
		// custom tool's failure reader tells a refusal from a broken tool.
		sb.WriteString(secureAPIRefusalNote + "\n")
	} else if s := ac.resp.StatusCode; slices.Contains(secureAPIReasonNoteStatuses, s) && serverReason(ac.bodyBytes) != "" {
		// The server said in words why it refused: a rule of the service
		// or a value that was wrong. The shape hint told an agent its
		// path was wrong over "You can't vote on your own post", and the
		// second such reply had it told moltbook "looks broken", so it
		// wrote into its notes that the service misgrades correct answers.
		// The fixed phrase SERVER SAID WHY is how a custom tool's failure
		// reader tells this from a broken tool.
		sb.WriteString(secureAPIReasonNote(s) + "\n")
	} else if s := ac.resp.StatusCode; s == 400 || s == 404 || s == 405 || s == 422 {
		sb.WriteString(secureAPIShapeNote(s) + "\n")
	}
	// With their own account on a key lent to them, a provider that answers
	// "not found" or "forbidden" is usually saying their account cannot see
	// it, which the owner's could: say that, not that the tool is broken.
	if s := ac.resp.StatusCode; ac.recipientOwn && (s == 403 || s == 404) {
		fmt.Fprintf(&sb, "This call went out with your own account. The service may answer this way for what your account cannot see; %s's account can. Ask them, or ask the service's administrator for access, before treating the tool as broken.\n", ac.c.Owner)
	}
	if strings.Contains(ac.ct, "json") {
		var anyVal interface{}
		if json.Unmarshal(ac.bodyBytes, &anyVal) == nil {
			if pretty, err := json.MarshalIndent(anyVal, "", "  "); err == nil {
				// Redacted again: re-encoding undoes escapes, so a key the
				// body carried escaped comes back out raw.
				sb.WriteString(ac.redact(string(pretty)))
				if ac.truncated {
					sb.WriteString(secureAPICutNote)
				}
				return ac.exit(sb.String(), nil)
			}
		}
	}
	sb.Write(ac.bodyBytes)
	if ac.truncated {
		sb.WriteString(secureAPICutNote)
	}
	return ac.exit(sb.String(), nil)
}

// CredentialAuthGuard refuses a raw auth header aimed at a host that a
// registered credential already covers. LLMs that hold a key in
// context (a self-registration response, a value quoted in chat) will
// otherwise keep sending it inline via fetch_url forever — which (a)
// leaks the key into every transcript and (b) goes stale the moment
// the admin rotates the stored secret, producing 401 loops the model
// misdiagnoses as "the key was rotated upstream". Observed: a 2-hour
// spiral where the agent hardcoded its registration key while the
// user had already rotated it into the credential. Dispatching
// through the credential is always correct; this guard makes it the
// only path once a credential covers the host.
func CredentialAuthGuard(rawURL string, headers map[string]any) error {
	hasAuth := false
	for k := range headers {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "authorization", "x-api-key", "api-key", "x-auth-token":
			hasAuth = true
		}
	}
	if !hasAuth {
		return nil
	}
	s := Secure()
	if s == nil || !s.ready() {
		return nil
	}
	for _, c := range s.List() {
		if credentialCovers(c, rawURL) {
			return fmt.Errorf("refusing to send a raw auth header to %s: registered credential %q covers this host. Dispatch through the credential instead (the fetch_url_%s tool, or fetch_via(%q, url) in a script): the server injects the CURRENT stored secret, so calls keep working after a key rotation, and the key stays out of the conversation. If you hold a NEWER key than the stored one, save it with store_credential_secret(%q, <key>) first: never keep using an inline key", rawURL, c.Name, c.Name, c.Name, c.Name)
		}
	}
	return nil
}

// AutoRouteCredential inspects rawURL for the fetch_url auto-route path: a
// plain fetch to a credential-covered host should be dispatched THROUGH that
// credential (auth injected server-side) instead of sent unauthenticated — the
// model reaches for the always-live fetch_url even on credentialed hosts, and
// an anonymous send just 401s and teaches it nothing. Returns:
//
//   - (name, nil): exactly ONE enabled, ready credential covers the host —
//     route through it.
//   - ("", err): coverage exists but routing can't be done unambiguously — the
//     host is covered by multiple credentials, or the only cover is disabled /
//     has no secret. The caller surfaces err instead of guessing.
//   - ("", nil): no credential covers the host — a genuine anonymous fetch.
//
// Host matching mirrors CredentialAuthGuard (BaseURL prefix).
//
// user, when given, is the session's user: their OWN credentials are checked
// first and win, as their namespace wins in Resolve. Only global credentials
// were ever considered, so a script's fetch to the host of a user's own
// credential went out with no key and came back 403, while the api tool on
// that same credential got a 200.
func (s *SecureAPI) AutoRouteCredential(rawURL string, user ...string) (string, error) {
	if s == nil || !s.ready() {
		return "", nil
	}
	if len(user) > 0 && strings.TrimSpace(user[0]) != "" {
		if name, err := s.autoRouteOwn(rawURL, user[0]); name != "" || err != nil {
			return name, err
		}
	}
	who := ""
	if len(user) > 0 {
		who = strings.TrimSpace(user[0])
	}
	var covering []string
	for _, c := range s.List() {
		if !s.UserMayUse(c, who) {
			// Not this user's key to spend: the host reads as uncovered, so a
			// plain fetch goes out without it rather than failing on access.
			continue
		}
		if s.EffectiveSecured(c, who) {
			// Secured credentials are reachable ONLY through the tools that
			// declare them — never via the fetch_url auto-route. Skipping here
			// means a covered host reads as "not credential-covered", so the
			// secret can't leak through an un-declared fetch. This exclusion is
			// what makes "access via the tool" actually hold.
			continue
		}
		if credentialCovers(c, rawURL) {
			covering = append(covering, c.Name)
		}
	}
	switch len(covering) {
	case 0:
		return "", nil
	case 1:
		name := covering[0]
		_, enabled, hasSecret := s.CredentialStatus(name)
		if !enabled {
			return "", fmt.Errorf("this host is covered by credential %q, but it's DISABLED: fetch_url will not send unauthenticated to a credential-covered host. An admin enables it in Administrator > Integrations > API Credentials; then retry", name)
		}
		if !hasSecret {
			return "", fmt.Errorf("this host is covered by credential %q, but no secret is set: an admin must paste the key in Administrator > Integrations > API Credentials, then retry. fetch_url will not send unauthenticated to a credential-covered host", name)
		}
		return name, nil
	default:
		return "", fmt.Errorf("this host is covered by MULTIPLE credentials %v: fetch_url can't auto-pick one. Call the specific credential tool directly (fetch_url_<name>) so the right auth is used", covering)
	}
}

// urlUnderBase reports whether rawURL is base itself (with or without a
// query) or a path under it.
func urlUnderBase(rawURL, base string) bool {
	return rawURL == base || strings.HasPrefix(rawURL, base+"/") || strings.HasPrefix(rawURL, base+"?")
}

// SameHostCredentials names the credentials this user may use whose base URL
// is on rawURL's host but does not contain it, each as "name (base_url)", and
// "name (secured: use fetch_url_name)" for one only its own tool reaches.
//
// For a refusal to say what was meant. Asked to wrap a service at a base
// URL with a path, a model fetched the host with the path left off
// (http://127.0.0.1:port/v1/tasks for a base of .../fixture/todo), which no
// credential covers, and the refusal said only "non-public host": nothing
// pointed at the credential it had been told about.
func (s *SecureAPI) SameHostCredentials(rawURL, user string) []string {
	if s == nil || !s.ready() {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(c SecureCredential) {
		base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
		b, err := url.Parse(base)
		if base == "" || err != nil || seen[c.Name] || !strings.EqualFold(b.Host, u.Host) || credentialCovers(c, rawURL) {
			return
		}
		seen[c.Name] = true
		if s.EffectiveSecured(c, user) {
			out = append(out, fmt.Sprintf("%s (secured: use fetch_url_%s)", c.Name, c.Name))
			return
		}
		out = append(out, fmt.Sprintf("%s (%s)", c.Name, base))
	}
	for _, c := range s.ListUser(user) {
		add(c)
	}
	for _, c := range s.List() {
		if s.UserMayUse(c, user) {
			add(c)
		}
	}
	sort.Strings(out)
	return out
}

// autoRouteOwn is AutoRouteCredential over one user's own credentials: the
// name of the one that covers rawURL, an error when that cannot be done
// cleanly, or ("", nil) when none of theirs covers it.
// SecuredCoverRefusal is the refusal for a plain fetch to a host a SECURED
// credential covers, or nil when none does. The auto-route skips a secured
// credential, so such a fetch used to go out without the key and come back
// 401: the caller read that as a broken credential and went looking for
// another way in. It is refused instead, as a disabled credential's host is,
// with what to do: repair the bound tools in place, or stop and ask. inTool
// is a script running inside an authored tool, which reaches the credential
// by declaring fetch_via.
func (s *SecureAPI) SecuredCoverRefusal(rawURL, user string, inTool bool) error {
	if s == nil || !s.ready() {
		return nil
	}
	var cover *SecureCredential
	consider := func(list []SecureCredential, global bool) {
		for i := range list {
			c := list[i]
			if cover != nil || !s.EffectiveSecured(c, user) || (global && !s.UserMayUse(c, user)) {
				continue
			}
			if credentialCovers(c, rawURL) {
				cover = &c
			}
		}
	}
	if strings.TrimSpace(user) != "" {
		consider(s.ListUser(user), false)
	}
	consider(s.List(), true)
	if cover == nil {
		return nil
	}
	if inTool {
		return fmt.Errorf("this host is covered by credential %q, which is SECURED: a plain fetch never carries its key. Declare fetch_via:%s in the tool's hook_capabilities and call fetch_via(%q, url, ...), which sends it server-side", cover.Name, cover.Name, cover.Name)
	}
	tools := "none bound yet"
	if len(cover.ApprovedToolBindings) > 0 {
		tools = strings.Join(cover.ApprovedToolBindings, ", ")
	}
	who := "an administrator can unsecure it in Administrator > Integrations > API Credentials"
	if cover.Owner != "" {
		who = "its owner can unsecure it in Extensions > Integrations"
	}
	return fmt.Errorf("this host is covered by credential %q, which is SECURED: its key is used only by the tools bound to it (%s), never by fetch_url or a script. To check or repair one of those tools, change it in place with tool_def action=\"update\" and run it with tool_def action=\"test\": an edit keeps its binding. Do not route around this with another fetch, a script or a new credential. If the work needs this API outside those tools, stop and ask the person: %s", cover.Name, tools, who)
}

// autoRouteFor is AutoRouteCredential for a session. In an app run for
// someone other than its owner, the host is routed through that person's own
// credential first, then through the owner's as the app lends them (a
// credential the app withholds is not a route), then through a deployment
// credential the person may use.
func (s *SecureAPI) autoRouteFor(sess *ToolSession, rawURL string) (string, error) {
	p := sessAppPerson(sess)
	if p == "" {
		return s.AutoRouteCredential(rawURL, sessUsername(sess))
	}
	if name, err := s.autoRouteOwn(rawURL, p); name != "" || err != nil {
		return name, err
	}
	if name, err := s.autoRouteOwn(rawURL, sess.Username); err != nil || name != "" {
		if err != nil {
			return "", err
		}
		if _, lent := s.appLent(sess, name); lent {
			return name, nil
		}
	}
	return s.AutoRouteCredential(rawURL, p)
}

func (s *SecureAPI) autoRouteOwn(rawURL, user string) (string, error) {
	var covering []string
	for _, c := range s.ListUser(user) {
		if s.EffectiveSecured(c, user) {
			continue // reachable only through the tools that declare it, as above
		}
		if credentialCovers(c, rawURL) {
			covering = append(covering, c.Name)
		}
	}
	switch len(covering) {
	case 0:
		return "", nil
	case 1:
		name := covering[0]
		_, enabled, hasSecret := s.CredentialStatusOwned(user, name)
		if !enabled {
			return "", fmt.Errorf("this host is covered by your credential %q, but it's DISABLED: fetch_url will not send unauthenticated to a credential-covered host. Enable it in Extensions > Integrations, then retry", name)
		}
		if !hasSecret {
			return "", fmt.Errorf("this host is covered by your credential %q, but no secret is set: paste the key in Extensions > Connected accounts, then retry. fetch_url will not send unauthenticated to a credential-covered host", name)
		}
		return name, nil
	}
	return "", fmt.Errorf("this host is covered by MULTIPLE of your credentials %v: fetch_url can't auto-pick one. Call the specific credential tool directly (fetch_url_<name>) so the right auth is used", covering)
}

// DispatchToolCallArgs dispatches a full request-arg map (url / method / body /
// request_headers / save_to) through a named credential — the args-preserving
// entry point the fetch_url auto-route uses so a routed call keeps the caller's
// save_to and extra headers (DispatchToolCall carries only method + body). The
// credential still injects auth server-side and overrides any caller auth
// header.
func (s *SecureAPI) DispatchToolCallArgs(sess *ToolSession, credName string, args map[string]any) (string, error) {
	if !s.ready() {
		return "", fmt.Errorf("secure-api store not initialized")
	}
	// Resolve in the session user's namespace: their OWN credential shadows a
	// global one of the same name. Nil session → global only.
	c, ok := s.resolveFor(sess, credName)
	if !ok {
		return "", fmt.Errorf("credential %q not registered", credName)
	}
	// An app check writes nothing outward, through a credential included: a
	// covered host never reaches OutboundWriteRefusal, so the check is here.
	method, _ := args["method"].(string)
	if strings.TrimSpace(method) == "" {
		method = "GET"
	}
	if refusal := sess.CheckRunRefusal(method); refusal != "" {
		return "", errors.New(refusal)
	}
	if used := sessAppRules(sess).Used; used != nil && c.Owner != "" && c.Owner == sess.Username {
		used(c.Name)
	}
	return s.dispatch(c, args, sess)
}

// sessUsername returns the session's user, or "" for a nil session.
// sessAgentID is the agent this session is running, or "" when the caller has
// none. Empty is outside every lend scope, deliberately: see credShareGrantIn.
func sessAgentID(sess *ToolSession) string {
	if sess == nil {
		return ""
	}
	return sess.AgentID
}

// sessUsername is whom the session's credential calls are for: the person
// an app run is for (CredentialPerson), else its user.
func sessUsername(sess *ToolSession) string {
	if sess == nil {
		return ""
	}
	if p := sessAppPerson(sess); p != "" {
		return p
	}
	return sess.Username
}

// sessAppRules are the app's credential rules for sess: set on the session
// itself by an app's script (CredentialPerson, CredentialLend,
// CredentialUsed), else carried on its context by the agent or pipeline the
// script ran (core/appreach), so every session that run makes, delegates
// included, follows them. Empty outside an app's run.
func sessAppRules(sess *ToolSession) appreach.Rules {
	if sess == nil {
		return appreach.Rules{}
	}
	if strings.TrimSpace(sess.CredentialPerson) != "" || sess.CredentialLend != nil || sess.CredentialUsed != nil || sess.DeploymentLend != nil {
		return appreach.Rules{Person: sess.CredentialPerson, Lend: sess.CredentialLend, Used: sess.CredentialUsed, DeploymentLend: sess.DeploymentLend}
	}
	r, _ := appreach.From(sess.Context())
	return r
}

// sessConnectNeeded tells whoever listens that a call on sess waited on the
// person's own account for owner's credential name: the session's own prompt
// (a chat turn's card, an app script's notice), and an app run's rules.
func sessConnectNeeded(sess *ToolSession, owner, name string) {
	if sess == nil {
		return
	}
	if sess.CredentialConnectPrompt != nil {
		sess.CredentialConnectPrompt(owner, name)
	}
	if f := sessAppRules(sess).ConnectNeeded; f != nil {
		f(owner, name)
	}
}

// sessAppPerson is the person an app run is for when that is not its owner,
// or "".
func sessAppPerson(sess *ToolSession) string {
	if sess == nil {
		return ""
	}
	p := strings.TrimSpace(sessAppRules(sess).Person)
	if p == "" || p == strings.TrimSpace(sess.Username) {
		return ""
	}
	return p
}

// resolveFor is ResolveIn for a session. In an app run for someone other
// than its owner it is that person's own credential, then the owner's as the
// app lends it to them (appLent), then whatever else they may use; in any
// other run, ResolveIn as before.
func (s *SecureAPI) resolveFor(sess *ToolSession, name string) (SecureCredential, bool) {
	p := sessAppPerson(sess)
	if p == "" {
		// The owner's own run: what they reach as always, and a deployment
		// credential an administrator lends the app when they reach none.
		c, ok := s.ResolveIn(name, sessUsername(sess), sessAgentID(sess))
		if ok && (c.Owner != "" || s.userMayUseIn(c, sessUsername(sess), sessAgentID(sess))) {
			return c, true
		}
		if d, lent := s.deploymentLent(sess, name); lent {
			return d, true
		}
		return c, ok
	}
	if c, ok := s.LoadUser(p, name); ok {
		return c, true
	}
	// The deployment's, as an administrator lends it to the app, ahead of
	// the owner's: the deployment chose it for this app.
	if c, ok := s.deploymentLent(sess, name); ok {
		return c, true
	}
	if c, ok := s.appLent(sess, name); ok {
		return c, true
	}
	return s.ResolveIn(name, p, sessAgentID(sess))
}

// deploymentLent is the deployment credential name as an administrator lends
// it to the app sess runs (ToolSession.DeploymentLend): to whoever
// the run is for, held to reads unless lent for writes. Never stored. A
// person who may use the credential anyway reaches it as they always do. A
// credential each person keys or signs in to for themselves is not lent: a
// lend of it would carry nobody's key.
func (s *SecureAPI) deploymentLent(sess *ToolSession, name string) (SecureCredential, bool) {
	choice := sessAppRules(sess).DeploymentChoice(name)
	if choice != "read" && choice != "write" {
		return SecureCredential{}, false
	}
	c, ok := s.Load(name)
	if !ok || c.Owner != "" || c.Disabled || c.IsPerUser() || c.IsAuthCode() {
		return SecureCredential{}, false
	}
	if s.userMayUseIn(c, sessUsername(sess), sessAgentID(sess)) {
		return c, true
	}
	c.AllowedUsers = nil
	c.appLend = true
	c.lentForReads = choice == "read"
	return c, true
}

// appLent is the owner's credential name as the app lends it to the person
// its run is for: an in-memory copy whose share lists hold that person alone,
// read-only unless the app lends it for writes, so the dispatch path's lend
// rules (readOnlyForUser, recipientUsesOwn, the connect refusal) apply to it
// as to an agent's lend. Never stored. False when the owner has no such
// credential or the app withholds it.
func (s *SecureAPI) appLent(sess *ToolSession, name string) (SecureCredential, bool) {
	p := sessAppPerson(sess)
	if p == "" {
		return SecureCredential{}, false
	}
	c, ok := s.LoadUser(sess.Username, name)
	if !ok || c.Owner == "" {
		return SecureCredential{}, false
	}
	choice := sessAppRules(sess).Choice(name)
	c.SharedReadOnly, c.SharedReadWrite = nil, nil
	c.SharedForAgents, c.SharedWriteForAgents = nil, nil
	c.appLend = true
	switch choice {
	case "withhold":
		return SecureCredential{}, false
	case "write":
		c.SharedReadWrite = []string{p}
	case "own":
		c.SharedReadOnly = []string{p}
		c.appOwnOnly = true
	default:
		c.SharedReadOnly = []string{p}
	}
	return c, true
}

// sessAgent is the agent whose turn sess is, or "" with none.
func sessAgent(sess *ToolSession) string {
	if sess == nil {
		return ""
	}
	return sess.AgentID
}

// ErrCredentialHasKey is StoreAgentSecret refusing a credential that already
// has its key: an agent may land a FIRST key, never replace a working one on
// its own. A replacement goes through the person's approval (ReplaceSecret).
const ErrCredentialHasKey = Error("the credential already has a key")

// agentSecretTarget resolves the credential an agent acting for user may write
// a key into: the user's own of that name, else (for an admin only) the
// deployment's. It returns the record and the store key its secret lives at.
func (s *SecureAPI) agentSecretTarget(user string, admin bool, name, secret string) (SecureCredential, string, error) {
	if !s.ready() {
		return SecureCredential{}, "", fmt.Errorf("secure-api store not initialized")
	}
	name = strings.TrimSpace(name)
	switch strings.TrimSpace(secret) {
	case "":
		return SecureCredential{}, "", fmt.Errorf("refusing to store an empty secret")
	case "(pending)", "(none)":
		// The store's own placeholders: writing one reads as "no key", which
		// would unset a working credential while looking like a store.
		return SecureCredential{}, "", fmt.Errorf("refusing to store %q: that is a placeholder, not a key", strings.TrimSpace(secret))
	}
	c, ok := s.LoadUser(user, name)
	if !ok {
		g, gok := s.Load(name)
		if !gok {
			return SecureCredential{}, "", fmt.Errorf("credential %q not registered: draft it first", name)
		}
		if !admin {
			return SecureCredential{}, "", fmt.Errorf("credential %q belongs to the deployment: only an administrator sets its key (Admin > Integrations > API Credentials)", name)
		}
		c = g
	}
	if c.Type == SecureCredFields {
		// Its values are typed into its form by the person, never passed
		// through an agent, which would then have read them.
		return SecureCredential{}, "", fmt.Errorf("credential %q is made of fields: the person fills its values in on its form", name)
	}
	if c.IsPerUser() {
		return SecureCredential{}, "", fmt.Errorf("credential %q takes each person's own key: it is set on the Account page (Connected accounts)", name)
	}
	if c.Type == SecureCredNone {
		return SecureCredential{}, "", fmt.Errorf("credential %q is no-auth: it carries no key", name)
	}
	return c, credStoreKey(c.Owner, c.Name), nil
}

// StoreAgentSecret lands a key an agent RECEIVED mid-flow (a self-registration
// response) in a credential that has none yet, instead of the key being
// echoed into the chat. It never replaces a working key: that returns
// ErrCredentialHasKey, and the person approves a replacement (ReplaceSecret).
// Enablement is untouched. The lock is here, in the store, so it holds for
// whichever agent or tool asks.
func (s *SecureAPI) StoreAgentSecret(user string, admin bool, name, secret string) error {
	c, key, err := s.agentSecretTarget(user, admin, name, secret)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Fails closed: a store that cannot answer may be holding a working key,
	// and "not found" is not evidence that it is not.
	cur, readable, found := s.readSecretAt(key)
	if !readable {
		return fmt.Errorf("could not read credential %q's current key right now, so nothing was written: retry", c.Name)
	}
	if found && strings.TrimSpace(cur) != "" && cur != "(pending)" {
		return ErrCredentialHasKey
	}
	s.db.CryptSet(secureAPITable, secureCredSecretKey(key), secret)
	Log("[secure_api] %s: an agent stored the first key for credential %q", user, c.Name)
	return nil
}

// ReplaceSecret overwrites a credential's key once the person has approved
// the replacement: the same reach as StoreAgentSecret (their own, or the
// deployment's for an admin), without the has-a-key refusal.
func (s *SecureAPI) ReplaceSecret(user string, admin bool, name, secret string) error {
	c, key, err := s.agentSecretTarget(user, admin, name, secret)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db.CryptSet(secureAPITable, secureCredSecretKey(key), secret)
	Log("[secure_api] %s approved replacing the key of credential %q", user, c.Name)
	return nil
}

// ----------------------------------------------------------------------
// URL allowlist matching
// ----------------------------------------------------------------------

// urlMatchesPattern reports whether u satisfies pattern. Pattern uses
// a simple glob — `*` matches any non-slash run, `**` matches any run
// including slashes. Designed for endpoint allowlisting, not arbitrary
// regex (regex is too easy to get wrong).
//
//	https://api.github.com/*           matches https://api.github.com/repos
//	                                   does NOT match https://api.github.com/repos/x/y
//	https://api.github.com/**          matches both above
//	https://api.example.com/users/*    matches /users/me, NOT /users/me/repos
//
// Repeated-rejection guard. A credential whose allow-list / scheme keeps
// rejecting requests in a short window is misconfigured (wrong base_url,
// endpoints, or scheme) — retrying different URLs can never fix that. After a
// few rejections the dispatch escalates the error with a hard "stop and report
// the config" directive so an agent quits the blind-retry loop. A request that
// passes the gates clears the counter for that credential.
type credRejectTracker struct {
	count int
	since time.Time
}

var (
	credRejectMu sync.Mutex
	credRejects  = map[string]*credRejectTracker{}
)

const (
	credRejectWindow    = 2 * time.Minute
	credRejectThreshold = 3
)

func noteCredRejection(name string) int {
	credRejectMu.Lock()
	defer credRejectMu.Unlock()
	t := credRejects[name]
	now := time.Now()
	if t == nil || now.Sub(t.since) > credRejectWindow {
		t = &credRejectTracker{since: now}
		credRejects[name] = t
	}
	t.count++
	return t.count
}

func clearCredRejections(name string) {
	credRejectMu.Lock()
	delete(credRejects, name)
	credRejectMu.Unlock()
}

// credMisconfigEscalation appends the stop-and-report directive to a config
// rejection once the same credential has been rejected credRejectThreshold
// times in the window.
func credMisconfigEscalation(name, baseErr string, count int) error {
	if count < credRejectThreshold {
		return fmt.Errorf("%s", baseErr)
	}
	return fmt.Errorf("%s. STOP: this credential has been rejected %d times in a row. Its Base URL, Allowed Endpoints, or scheme is MISCONFIGURED, and trying different URLs will NOT fix it. Do not retry. Report this exact error to the user and ask them to correct the %q credential in Administrator > Integrations > API Credentials (Base URL must match the request's scheme+host, e.g. http:// vs https://; an Allowed Endpoint like /api/* permits everything under /api/).", baseErr, count, name)
}

// credentialRedirectCheck keeps a credentialed request inside the credential's
// reach across redirects. Go's client strips Authorization on a cross-host
// redirect but forwards every other header, so a header-type key (X-API-Key)
// went wherever an allowed endpoint redirected, and the allowlist and deny
// patterns were checked only on the first URL. A redirect is followed only to
// a host the credential covers (the first request's own, its Base URL's, or
// one in AlsoCovers), and only when that URL passes both lists again.
//
// Covered hosts, not only the same one: a download that answers with a
// redirect to the service's media host (Confluence sends attachments to
// api.media.atlassian.com) was refused with that host in also_covers, which
// left no way to fetch it. The owner naming a host is what lets a key go
// there, for a redirect as for a direct call.
func credentialRedirectCheck(c SecureCredential) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) && !credentialCovers(c, req.URL.String()) {
			return fmt.Errorf("credential %q: refusing a redirect to %s, a host it does not cover (add it under also_covers to allow it)", c.Name, req.URL.Host)
		}
		if !urlAllowedByCredential(c, req.URL.String()) {
			return fmt.Errorf("credential %q: refusing a redirect outside its allowed endpoints", c.Name)
		}
		if urlDeniedByCredential(c, req.URL.String()) != "" {
			return fmt.Errorf("credential %q: refusing a redirect to a denied endpoint", c.Name)
		}
		return nil
	}
}

// urlAllowedByCredential is the request-time allow-list gate. It prefers the
// BaseURL + AllowedEndpoints split (BaseURL pins the host; each endpoint is a
// path glob under it; an empty endpoint list allows anything under BaseURL),
// and falls back to the legacy single AllowedURLPattern for credentials that
// predate the split.
func urlAllowedByCredential(c SecureCredential, rawURL string) bool {
	if credentialURLTrick(rawURL) != "" {
		return false
	}
	for _, read := range credentialURLReadings(rawURL) {
		if !urlReadingAllowed(c, read) {
			return false
		}
	}
	return true
}

// urlReadingAllowed is the allow-list check on one reading of a URL.
func urlReadingAllowed(c SecureCredential, rawURL string) bool {
	// A server the credential also covers takes any path; its Allowed
	// Endpoints are the Base URL's.
	if alsoCoversURL(c, rawURL) {
		return true
	}
	if base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/"); base != "" {
		eps := c.AllowedEndpoints
		if len(eps) == 0 {
			// The base itself is under the base: a service whose one endpoint
			// is its base URL (with or without a query) was refused here while
			// the router sent fetch_url to this credential for it, and the
			// refusal then blamed an endpoint list that is empty.
			bare, _, _ := strings.Cut(rawURL, "#")
			bare, _, _ = strings.Cut(bare, "?")
			if strings.TrimRight(bare, "/") == base {
				return true
			}
			return urlMatchesPattern(rawURL, base+"/**")
		}
		// An endpoint is a path: the query a request carries does not change
		// which one it asks, so "/v1/search" allows "/v1/search?q=x". Matched
		// whole, a search API's every request was refused by the endpoint the
		// credential was made for.
		path, _, _ := strings.Cut(rawURL, "?")
		for _, ep := range eps {
			ep = strings.TrimSpace(ep)
			if ep == "" {
				continue
			}
			if !strings.HasPrefix(ep, "/") {
				ep = "/" + ep
			}
			// "/api/*" intuitively means "everything under /api/", not just one
			// path segment. Bump a trailing single-star to "**" so a normal
			// user gets the breadth they expect without knowing the *-vs-**
			// glob convention. ("/api/core/*" -> "/api/core/**", etc.)
			if strings.HasSuffix(ep, "/*") {
				ep += "*"
			}
			if urlMatchesPattern(rawURL, base+ep) || urlMatchesPattern(path, base+ep) {
				return true
			}
		}
		return false
	}
	return urlMatchesPattern(rawURL, c.AllowedURLPattern)
}

// urlMatchesPattern matches a URL against an allow or deny pattern: the whole
// string by glob, and the HOST the URL actually names against the pattern's
// host. The string match alone let a "*" in a pattern's host run on past it:
// "https://*.corp.example/**" matched "https://evil.example?.corp.example/x",
// whose host is evil.example.
func urlMatchesPattern(u, pattern string) bool {
	if !globMatch(u, pattern) {
		return false
	}
	hostPat := pattern
	if i := strings.Index(hostPat, "://"); i >= 0 {
		hostPat = hostPat[i+3:]
	}
	if i := strings.IndexByte(hostPat, '/'); i >= 0 {
		hostPat = hostPat[:i]
	}
	if hostPat == "" || hostPat == "**" {
		return true
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return false
	}
	return globMatch(strings.ToLower(parsed.Host), strings.ToLower(hostPat))
}

// baseURLProblem says what is wrong with a credential's Base URL, or "": it
// pins the one server the key goes to, so it is a plain address. A "*" in it
// became a glob that matched other hosts, and a user name, query or fragment
// has no meaning there.
func baseURLProblem(b string) string {
	if strings.ContainsAny(b, "*?#\\") {
		return "must be a plain address, with no *, ?, # or backslash"
	}
	u, err := url.Parse(b)
	if err != nil || u.Host == "" {
		return "must be an address with a host, e.g. https://api.example.com"
	}
	if u.User != nil {
		return "must not carry a user name or password (the credential supplies auth)"
	}
	return ""
}

// credentialURLTrick names what makes a URL unsafe to match against a
// credential's allow and deny lists, or "" when nothing does. A server drops a
// "#fragment", treats a backslash its own way and resolves a literal "." or
// ".." segment, so each of those can read as an allowed path here and reach a
// different one there. Credentials in the URL ("user@host") are refused too:
// auth comes from the credential.
//
// An ENCODED separator (%2F, %5C, %2E) is not refused here: some APIs need
// one (GitLab names a project "group%2Fproject" and a file "dir%2Ffile"), and
// refusing it broke every such tool. It is judged instead by checking the
// lists against the URL both as written and as a server that decodes it
// reads it (credentialURLReadings): a URL is sent only when both readings
// pass.
func credentialURLTrick(rawURL string) string {
	if strings.ContainsAny(rawURL, "\\#") {
		return "a backslash or a #fragment"
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "no http(s) host"
	}
	if u.User != nil {
		return "a user name or password in it"
	}
	for _, seg := range strings.Split(u.EscapedPath(), "/") {
		if seg == "." || seg == ".." {
			return "a . or .. path segment"
		}
		// A server that strips ";params" from each segment before resolving
		// the path (Tomcat, and Jira on it) reads "..;" as "..".
		if i := strings.IndexByte(seg, ';'); i >= 0 {
			if base := strings.ToLower(seg[:i]); base == "." || base == ".." || base == "%2e" || base == "%2e%2e" || base == ".%2e" || base == "%2e." {
				return "a . or .. path segment behind ;parameters"
			}
		}
	}
	return ""
}

// credentialURLReadings is rawURL as the allow and deny lists must judge it:
// as written, and, when its path carries an encoded separator, as a server
// that decodes one reads it (%2F and %5C as "/", %2E as ".", then "." and
// ".." resolved). Either reading is what the request may reach, so a URL is
// allowed only when every reading is, and denied when any reading is.
func credentialURLReadings(rawURL string) []string {
	out := []string{rawURL}
	u, err := url.Parse(rawURL)
	if err != nil {
		return out
	}
	esc := u.EscapedPath()
	dec := strings.NewReplacer("%2f", "/", "%2F", "/", "%5c", "/", "%5C", "/", "%2e", ".", "%2E", ".").Replace(esc)
	if dec == esc {
		return out
	}
	served := path.Clean("/" + dec)
	if strings.HasSuffix(dec, "/") && served != "/" {
		served += "/"
	}
	read := u.Scheme + "://" + u.Host + served
	if u.RawQuery != "" {
		read += "?" + u.RawQuery
	}
	return append(out, read)
}

// urlDeniedByCredential is the deny pattern rawURL matches in any of its
// readings, or "".
func urlDeniedByCredential(c SecureCredential, rawURL string) string {
	for _, deny := range c.DeniedURLPatterns {
		if deny = strings.TrimSpace(deny); deny == "" {
			continue
		}
		for _, read := range credentialURLReadings(rawURL) {
			if urlMatchesPattern(read, deny) {
				return deny
			}
		}
	}
	return ""
}

func globMatch(s, pattern string) bool {
	si, pi := 0, 0
	for pi < len(pattern) {
		c := pattern[pi]
		if c == '*' {
			doubleStar := pi+1 < len(pattern) && pattern[pi+1] == '*'
			if doubleStar {
				pi += 2
				if pi == len(pattern) {
					return true
				}
				for k := si; k <= len(s); k++ {
					if globMatch(s[k:], pattern[pi:]) {
						return true
					}
				}
				return false
			}
			pi++
			if pi == len(pattern) {
				for ; si < len(s); si++ {
					if s[si] == '/' {
						return false
					}
				}
				return true
			}
			for k := si; k <= len(s); k++ {
				if k > si && s[k-1] == '/' {
					return false
				}
				if globMatch(s[k:], pattern[pi:]) {
					return true
				}
			}
			return false
		}
		if si == len(s) || s[si] != c {
			return false
		}
		si++
		pi++
	}
	return si == len(s)
}

// secureAPICallCountTable holds each credential's calls per hour over the last
// day, for its daily cap.
const secureAPICallCountTable = "secure_api_call_counts"

type dailyCallCount struct {
	Hours map[int64]int // hours since the epoch -> calls in that hour
}

// reserveDailyCall counts one call against c's daily cap. It reports the
// calls in the last 24 hours and false, without counting, when the cap is
// already reached.
func (s *SecureAPI) reserveDailyCall(c SecureCredential) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := credStoreKey(c.Owner, c.Name)
	var dc dailyCallCount
	s.db.Get(secureAPICallCountTable, key, &dc)
	hour := time.Now().Unix() / 3600
	kept, total := map[int64]int{}, 0
	for h, n := range dc.Hours {
		if h > hour-24 {
			kept[h] = n
			total += n
		}
	}
	if total >= c.MaxCallsPerDay {
		return total, false
	}
	kept[hour]++
	s.db.Set(secureAPICallCountTable, key, dailyCallCount{Hours: kept})
	return total + 1, true
}

// releaseDailyCall gives back a call that never reached its server.
func (s *SecureAPI) releaseDailyCall(c SecureCredential) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := credStoreKey(c.Owner, c.Name)
	var dc dailyCallCount
	if !s.db.Get(secureAPICallCountTable, key, &dc) {
		return
	}
	hour := time.Now().Unix() / 3600
	if dc.Hours[hour] > 0 {
		dc.Hours[hour]--
		s.db.Set(secureAPICallCountTable, key, dc)
	}
}

// textualContentType reports whether a response is text a key could be read
// out of (text/*, JSON, XML, JavaScript, form data), as opposed to binary.
func textualContentType(ct string) bool {
	ct = strings.ToLower(ct)
	for _, t := range []string{"text/", "json", "xml", "javascript", "x-www-form-urlencoded", "csv", "yaml"} {
		if strings.Contains(ct, t) {
			return true
		}
	}
	return false
}

// writeWorkspaceFile streams r to absPath, capping at maxBytes. Returns
// the byte count written. If the limit is hit the error reads
// "response exceeded %d byte cap"; partial output is left on disk so
// the LLM can decide whether to retry. Caller has already validated
// the path via ResolveWorkspacePath; the write is held inside root as it
// happens, since a script can swap a folder on the path after that check.
func writeWorkspaceFile(root, absPath string, r io.Reader, maxBytes int64) (int64, error) {
	f, err := safefile.CreateIn(root, absPath, 0666)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	written, err := io.Copy(f, r)
	if err != nil {
		return written, err
	}
	if written > maxBytes {
		return written, fmt.Errorf("response exceeded %d byte cap (got %d)", maxBytes, written)
	}
	return written, nil
}

// validCredName is a credential name: a tool-safe name with no "__". The
// store keeps a credential's secret, password and per-user tokens under
// "<name>__secret", "<name>__password", "<name>__usertok__<user>" and the
// like, so a name containing "__" can land ON another credential's secret
// and overwrite it (or read as it). "@" and ":" (a user's namespace) are
// already refused by the tool-name rule.
func validCredName(s string) bool {
	return validToolNameStr(s) && !strings.Contains(s, "__")
}

// TypedName is the name a credential typed into a form is saved under. A
// name already in the rule is kept, and so is one naming a credential this
// owner has (a record saved before a rule stays editable); anything else is
// lowercased with each run of other characters one _, so "My Confluence" is
// saved as my_confluence rather than refused.
func (s *SecureAPI) TypedName(owner, typed string) string {
	typed = strings.TrimSpace(typed)
	if validCredName(typed) {
		return typed
	}
	if typed != "" && s.ready() && s.db.Get(secureAPITable, credStoreKey(owner, typed), &SecureCredential{}) {
		return typed
	}
	name := RefToolSlug(typed)
	if len(name) > 64 {
		name = strings.TrimRight(name[:64], "_")
	}
	return name
}

// validToolNameStr matches the temptool name validator. Inlined here
// to avoid an import cycle.
func validToolNameStr(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '_':
		default:
			return false
		}
	}
	return true
}

// ManagedElsewhere reports whether some other configuration owns this
// credential, in which case a menu should not offer it as something to
// choose or bind.
func (c SecureCredential) ManagedElsewhere() bool { return strings.TrimSpace(c.Managed) != "" }

// ----------------------------------------------------------------------
// Peer sharing of user-owned credentials
// ----------------------------------------------------------------------

// sharedCredentialsTable indexes peer shares: recipient -> (owner, credential
// name). The lists on the record are what the owner edits and an admin audits;
// this is the derived lookup that makes them findable from the other side.
const sharedCredentialsTable = "shared_credentials"

// The grant a dispatching user holds over a credential.
const (
	credShareNone = iota
	credShareRead
	credShareWrite
)

// credShareGrant reports what `user` was lent. The owner is not a recipient of
// their own credential: their access comes from owning it, and answering
// otherwise here would make an owner who never shared anything look like one
// who did.
func credShareGrant(c SecureCredential, user string) int {
	return credShareGrantIn(c, user, "")
}

// credShareGrantIn is credShareGrant with the agent the caller is running, so
// a lend narrowed to one agent answers for that agent and nothing else.
//
// An empty agent means the caller could not say. That is treated as outside
// every scope rather than inside all of them: a lend exists to work in one
// place, and a caller with no place is not it.
func credShareGrantIn(c SecureCredential, user, agentID string) int {
	if user = strings.TrimSpace(user); user == "" || c.Owner == "" || user == c.Owner {
		return credShareNone
	}
	if !credLendCoversAgent(c, user, agentID) {
		return credShareNone
	}
	if credSliceHas(c.SharedReadWrite, user) {
		return credShareWrite
	}
	if credSliceHas(c.SharedReadOnly, user) {
		return credShareRead
	}
	return credShareNone
}

// credLendCoversAgent reports whether this recipient's lend reaches the agent
// in hand. An unscoped lend reaches everything, which is what every lend made
// before the field existed does.
func credLendCoversAgent(c SecureCredential, user, agentID string) bool {
	scope := c.SharedForAgents[user]
	if len(scope) == 0 {
		return true
	}
	return credSliceHas(scope, strings.TrimSpace(agentID))
}

// readOnlyForUser reports whether this dispatch is a lent-for-reads one, and so
// must be held to GET/HEAD however wide the owner's own use of the key is.
//
// The read list alone, whatever agent the lend was made for: which agent it
// reaches decides WHETHER the person gets the key (credShareGrantIn), and
// once they have it, it is held to reads everywhere. Asked through
// credShareGrant, which reads an agent-scoped lend from no agent as no lend
// at all, every lend made through an agent share came out as "not read-only",
// and its writes went through as the owner.
//
// A write lend made for some agents (SharedWriteForAgents) writes only in
// those: in any other agent the person reaches the key in, it reads. Without
// it a write lend for one agent widened a read lend the same person held for
// another, both being one name on one list.
func readOnlyForUser(c SecureCredential, user, agentID string) bool {
	if c.lentForReads {
		return true
	}
	user = strings.TrimSpace(user)
	if user == "" || c.Owner == "" || user == c.Owner {
		return false
	}
	if !credSliceHas(c.SharedReadWrite, user) {
		return credSliceHas(c.SharedReadOnly, user)
	}
	if scope := c.SharedWriteForAgents[user]; len(scope) > 0 {
		return !credSliceHas(scope, strings.TrimSpace(agentID))
	}
	return false
}

// WritesWithAnotherKey reports whether user's call on credential name, in
// agentID, can write with a key that is not their own: the owner's lent with
// writes, or a deployment credential. False when it resolves to their own
// credential, their own connected account on a lent one, or a lend held to
// reads; also false when it resolves to nothing, which cannot call at all.
// Used where somebody other than the key's owner shaped the request (a
// maintainer's tool fix), so it runs only where it cannot write as anyone
// but the person running it.
func (s *SecureAPI) WritesWithAnotherKey(name, user, agentID string) bool {
	c, ok := s.ResolveIn(name, user, agentID)
	if !ok {
		return false
	}
	user = strings.TrimSpace(user)
	if c.Owner != "" && c.Owner == user {
		return false
	}
	if c.Owner == "" {
		return true
	}
	return !s.recipientUsesOwn(c, user) && !readOnlyForUser(c, user, agentID)
}

// bodyOverridesMethod reports whether a write-method call's body carries a
// method override (a form or JSON "_method"), which a listed read must not.
func bodyOverridesMethod(method, body string) bool {
	return IsWriteMethod(method) && strings.Contains(strings.ToLower(body), "_method")
}

// lentTo reports whether c is a user-owned credential on one of whose share
// lists user is, whatever agent the lend was made for.
func lentTo(c SecureCredential, user string) bool {
	user = strings.TrimSpace(user)
	if user == "" || c.Owner == "" || user == c.Owner {
		return false
	}
	return credSliceHas(c.SharedReadOnly, user) || credSliceHas(c.SharedReadWrite, user)
}

// recipientUsesOwn reports whether a call by user through c, a key lent to
// them, goes out with their own account: an OAuth credential always does (its
// token is per person), a key once they connected one (SaveSharedAccount).
func (s *SecureAPI) recipientUsesOwn(c SecureCredential, user string) bool {
	if !lentTo(c, user) {
		return false
	}
	if c.IsAuthCode() {
		return true
	}
	_, ok := s.recipientOwnSecret(c, user)
	return ok
}

// recipientOwnSecret is the key user connected for themselves on c, a
// credential lent to them: kept in the per-person slot under the owner's
// name for it, so two people's "jira" never mix.
func (s *SecureAPI) recipientOwnSecret(c SecureCredential, user string) (string, bool) {
	if !lentTo(c, user) {
		return "", false
	}
	return s.storedOwnSecret(c, user)
}

// appLendsFn, set by the apps host (SetAppLends), lists what other people's
// apps lend person: each the owner, the credential's name and the apps it is
// lent in, joined for reading. Nil: no app lends anything.
var appLendsFn func(person string) [][3]string

// SetAppLends gives core the apps host's answer to what apps lend a person,
// so they can connect their own key on such a credential as on one lent to
// them directly (LentConnectionsFor, SaveSharedAccount). A method, not a
// package function, so core's exported surface does not grow.
func (s *SecureAPI) SetAppLends(fn func(person string) [][3]string) { appLendsFn = fn }

// appLendsTo reports whether an app of owner's lends their credential name
// to person.
func appLendsTo(owner, name, person string) bool {
	if appLendsFn == nil || strings.TrimSpace(person) == "" || person == owner {
		return false
	}
	for _, l := range appLendsFn(person) {
		if l[0] == owner && l[1] == name {
			return true
		}
	}
	return false
}

// storedOwnSecret is the key user keeps for themselves on owner c.Owner's
// credential, for where it points now: recipientOwnSecret without asking
// whether the key is lent to them, for a caller that has asked another way.
func (s *SecureAPI) storedOwnSecret(c SecureCredential, user string) (string, bool) {
	key := credStoreKey(c.Owner, c.Name)
	v, ok := s.loadUserSecret(key, user)
	if !ok || strings.TrimSpace(v) == "" {
		return "", false
	}
	// Given for where the credential pointed then, and nowhere else: if it
	// points somewhere new by any route, the key is not sent there.
	var dest string
	if !s.db.Get(secureAPITable, secureCredUserDestKey(key, user), &dest) || dest != credDestinationPrint(c) {
		return "", false
	}
	return v, true
}

// SaveSharedAccount stores user's own key for owner's credential name, which
// is lent to them, so their calls through it go out as them. Empty clears it,
// and their calls go back to the lend.
func (s *SecureAPI) SaveSharedAccount(owner, name, user, value string) error {
	c, ok := s.LoadUser(owner, name)
	if !ok {
		return fmt.Errorf("no credential %q of %s's", name, owner)
	}
	if !lentTo(c, user) && !appLendsTo(owner, name, user) {
		return fmt.Errorf("%s has not lent you %q", owner, name)
	}
	if c.IsAuthCode() {
		return fmt.Errorf("%q signs in with your own account already: connect it with its Connect button", name)
	}
	key := credStoreKey(owner, name)
	if err := s.SaveUserSecret(key, user, value); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(value) == "" {
		s.db.Unset(secureAPITable, secureCredUserDestKey(key, user))
	} else {
		s.db.Set(secureAPITable, secureCredUserDestKey(key, user), credDestinationPrint(c))
	}
	return nil
}

// HasSharedAccount reports whether user connected their own key for owner's
// credential name, which is lent to them.
func (s *SecureAPI) HasSharedAccount(owner, name, user string) bool {
	c, ok := s.LoadUser(owner, name)
	if !ok || (!lentTo(c, user) && !appLendsTo(owner, name, user)) {
		return false
	}
	_, has := s.storedOwnSecret(c, user)
	return has
}

// credentialConnectError is a write refused on a key lent for reads, to
// somebody who can make it with their own account once they connect one.
type credentialConnectError struct {
	owner, name string
	err         error
}

func (e credentialConnectError) Error() string { return e.err.Error() }
func (e credentialConnectError) Unwrap() error { return e.err }

// credentialConnectNeeded reports whether err is a write that waits for the
// caller to connect their own account for owner's credential name. The chat
// learns of it through ToolSession.CredentialConnectPrompt instead.
func credentialConnectNeeded(err error) (owner, name string, ok bool) {
	var e credentialConnectError
	if errors.As(err, &e) {
		return e.owner, e.name, true
	}
	return "", "", false
}

// credentialCallReads reports whether a call through c only reads: its
// method does (GET, HEAD, OPTIONS), or the owner listed it (ReadCalls). A path
// that could mean something else at the server (dot segments, an encoded
// slash or dot) is never a listed read.
func credentialCallReads(c SecureCredential, method, rawURL string) bool {
	if !IsWriteMethod(method) {
		return true
	}
	if len(c.ReadCalls) == 0 {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	esc := strings.ToLower(u.EscapedPath())
	if strings.Contains(esc, "%2f") || strings.Contains(esc, "%2e") || strings.Contains(esc, "%5c") || strings.Contains(esc, ";") {
		return false
	}
	// A method override turns a listed POST into something else at a server
	// that honours one (Rails, Laravel): never a listed read.
	for k := range u.Query() {
		if strings.EqualFold(k, "_method") || strings.EqualFold(k, "x-http-method-override") || strings.EqualFold(k, "x-http-method") || strings.EqualFold(k, "x-method-override") {
			return false
		}
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	for _, rc := range c.ReadCalls {
		m, p, ok := strings.Cut(strings.TrimSpace(rc), " ")
		if ok && strings.EqualFold(m, method) && readCallPathMatches(strings.TrimSpace(p), u.Path) {
			return true
		}
	}
	return false
}

// readCallPathMatches matches a ReadCalls path pattern against a request
// path, segment by segment: "*" is one segment, "**" last is the rest.
func readCallPathMatches(pattern, reqPath string) bool {
	ps := strings.Split(strings.Trim(pattern, "/"), "/")
	xs := strings.Split(strings.Trim(reqPath, "/"), "/")
	for i, seg := range ps {
		if seg == "**" && i == len(ps)-1 {
			return true
		}
		if i >= len(xs) || (seg != "*" && seg != xs[i]) {
			return false
		}
	}
	return len(ps) == len(xs)
}

// cleanReadCalls normalizes ReadCalls entries: "METHOD /path", the method a
// write (a read needs no entry) and the path absolute, without duplicates.
func cleanReadCalls(calls []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, rc := range calls {
		m, p, ok := strings.Cut(strings.TrimSpace(rc), " ")
		m, p = strings.ToUpper(strings.TrimSpace(m)), strings.TrimSpace(p)
		if !ok || m == "" || p == "" {
			return nil, fmt.Errorf("%q is not a call: write it as METHOD /path, such as POST /rest/api/3/search/jql", rc)
		}
		if !IsWriteMethod(m) {
			continue // already a read
		}
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		e := m + " " + p
		if !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	return out, nil
}

// SetReadCalls replaces the calls owner's credential name counts as reads.
func (s *SecureAPI) SetReadCalls(owner, name string, calls []string) error {
	return s.updateReadCalls(owner, name, calls, false)
}

// AddReadCalls adds to them: what marking a toolbox action as one that only
// reads does, on a toolbox on its author's own credential.
func (s *SecureAPI) AddReadCalls(owner, name string, calls []string) error {
	return s.updateReadCalls(owner, name, calls, true)
}

// RemoveReadCalls takes calls off them: an action of the owner's own toolbox
// marked as one that does not only read.
func (s *SecureAPI) RemoveReadCalls(owner, name string, calls []string) error {
	drop, err := cleanReadCalls(calls)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := credStoreKey(owner, name)
	var c SecureCredential
	if !s.db.Get(secureAPITable, key, &c) {
		return fmt.Errorf("credential %q not found", name)
	}
	var kept []string
	for _, rc := range c.ReadCalls {
		if !credSliceHas(drop, rc) {
			kept = append(kept, rc)
		}
	}
	c.ReadCalls = kept
	s.db.Set(secureAPITable, key, c)
	return nil
}

func (s *SecureAPI) updateReadCalls(owner, name string, calls []string, add bool) error {
	if !s.ready() || name == "" {
		return fmt.Errorf("a credential name is required")
	}
	clean, err := cleanReadCalls(calls)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := credStoreKey(owner, name)
	var c SecureCredential
	if !s.db.Get(secureAPITable, key, &c) {
		return fmt.Errorf("credential %q not found", name)
	}
	if add {
		clean, _ = cleanReadCalls(append(append([]string{}, c.ReadCalls...), clean...))
	}
	c.ReadCalls = clean
	s.db.Set(secureAPITable, key, c)
	return nil
}

// SetCredentialShares replaces both share lists on a user-owned credential and
// brings the index along with them.
//
// The whole set each time, not a delta: the owner edits a set, and a caller
// computing additions and removals would be a second place that knows the rule.
// A name in both lists resolves to read-write here rather than at lookup time,
// so what is stored is what was granted.
func (s *SecureAPI) SetCredentialShares(owner, name string, readOnly, readWrite []string) error {
	return s.setCredentialShares(owner, name, readOnly, readWrite, false)
}

// setCredentialShares is SetCredentialShares; takeOnly says the write only
// removes people. Taking a lend back is always allowed, so the checks on
// lending (an admin's lock, the key's own policy, a deployment key of the
// same name) do not apply to it: refusing would leave someone holding a key
// because somebody else still does.
func (s *SecureAPI) setCredentialShares(owner, name string, readOnly, readWrite []string, takeOnly bool) error {
	if !s.ready() || strings.TrimSpace(owner) == "" || name == "" {
		return fmt.Errorf("owner and name required")
	}
	s.mu.Lock()
	key := credStoreKey(owner, name)
	var c SecureCredential
	if !s.db.Get(secureAPITable, key, &c) {
		s.mu.Unlock()
		return fmt.Errorf("credential %q not found", name)
	}
	write := cleanShareList(readWrite, owner, nil)
	read := cleanShareList(readOnly, owner, write)
	if !takeOnly && len(read)+len(write) > 0 && c.AdminLendLocked {
		s.mu.Unlock()
		return fmt.Errorf("an administrator stopped the lending of credential %q: ask them to allow it again", name)
	}
	if !takeOnly && len(read)+len(write) > 0 && s.db.Get(secureAPITable, name, &SecureCredential{}) {
		s.mu.Unlock()
		return fmt.Errorf("the deployment has a credential named %q, so a lend of yours under that name would not reach anyone: rename yours to lend it", name)
	}
	// The policy is enforced where the lists are WRITTEN, which is here for
	// every door: the agent's rows, both pickers, the fan-out and the ledger.
	// A flow that merely declined to OFFER a lend would be one refusal that
	// any other caller walks straight past.
	if !takeOnly && len(read)+len(write) > 0 {
		if why := lendingRefusal(c, len(write) > 0); why != "" {
			s.mu.Unlock()
			return errString(why)
		}
	}
	c.SharedReadWrite, c.SharedReadOnly = write, read
	// The scope follows the lend. An entry for somebody who no longer holds it
	// would outlive the grant it narrowed, and be waiting to narrow the next
	// one made for another reason entirely.
	for u := range c.SharedForAgents {
		if !credSliceHas(read, u) && !credSliceHas(write, u) {
			delete(c.SharedForAgents, u)
		}
	}
	if len(c.SharedForAgents) == 0 {
		c.SharedForAgents = nil
	}
	for u := range c.SharedWriteForAgents {
		if !credSliceHas(write, u) {
			delete(c.SharedWriteForAgents, u)
		}
	}
	if len(c.SharedWriteForAgents) == 0 {
		c.SharedWriteForAgents = nil
	}
	s.db.Set(secureAPITable, key, c)
	s.mu.Unlock()
	peershare.SetRecipients(s.db, sharedCredentialsTable, owner, name, append(append([]string{}, read...), write...))
	return nil
}

// cleanShareList trims, drops blanks, the owner (sharing with yourself is not a
// share) and anybody already holding the stronger grant, then dedupes and sorts
// so two equivalent lists store identically.
func cleanShareList(users []string, owner string, stronger []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, u := range users {
		u = strings.TrimSpace(u)
		if u == "" || u == owner || seen[u] || credSliceHas(stronger, u) {
			continue
		}
		seen[u] = true
		out = append(out, u)
	}
	sort.Strings(out)
	return out
}

// SharedWithUser returns the user-owned credentials other people have lent to
// this user, read from each owner's own record.
//
// The index is derived and the record is the source: a share revoked on the
// record is gone here even if an index entry lingers, because a derived thing
// that can outvote its source is how a revoked share keeps working. A disabled
// credential is nobody's to use, the owner's included.
func (s *SecureAPI) SharedWithUser(user string) []SecureCredential {
	return s.SharedWithUserIn(user, "")
}

// SharedWithUserIn is SharedWithUser for a caller that knows which agent it is
// running, so a lend narrowed to one agent appears only there.
//
// The catalog path matters as much as dispatch: a scoped lend that still
// produced a fetch_url_<name> tool in somebody's general catalog would be
// offering a capability that refuses when called, which is worse than not
// offering it.
func (s *SecureAPI) SharedWithUserIn(user, agentID string) []SecureCredential {
	if !s.ready() || strings.TrimSpace(user) == "" {
		return nil
	}
	var out []SecureCredential
	for _, ref := range peershare.List(s.db, sharedCredentialsTable, user) {
		c, ok := s.LoadUser(ref.Owner, ref.ID)
		if !ok || c.Disabled || credShareGrantIn(c, user, agentID) == credShareNone {
			continue
		}
		out = append(out, c)
	}
	return out
}

// resolveShared finds the credential of this name lent to this user, and every
// owner who lent them one of that name. More than one owner is not a tie to
// break: see Resolve.
func (s *SecureAPI) resolveShared(name, user, agentID string) (SecureCredential, []string) {
	var found SecureCredential
	var owners []string
	for _, c := range s.SharedWithUserIn(user, agentID) {
		if c.Name != name {
			continue
		}
		found = c
		owners = append(owners, c.Owner)
	}
	return found, owners
}

// refuse records a call that was blocked before it was sent, and returns the
// error to report.
//
// Refusals used to leave no trace at all: the method and URL gates return above
// the point where the audit entry is built, so a blocked call was reported to
// whoever made it and to nobody else. That was survivable while a credential
// had exactly one possible caller. It stops being survivable the moment a
// credential is lent out, because the attempt somebody else's key turned away
// is precisely the row its owner wants to see — a colleague repeatedly trying
// to write through a read-only share is worth knowing about, and the refusal
// working is not a reason to say nothing.
//
// Status stays 0 to mean NOT SENT. A reader who cannot tell a refusal from a
// 403 learns the wrong thing from both.
func (s *SecureAPI) refuse(c SecureCredential, sess *ToolSession, method, rawURL, reason string) error {
	s.recordAudit(SecureAPIAuditEntry{
		CredentialName: c.Name,
		Owner:          c.Owner,
		DispatchedBy:   sessUsername(sess),
		Agent:          sessAgent(sess),
		Method:         method,
		URL:            rawURL,
		Timestamp:      time.Now(),
		Error:          "refused before sending: " + reason,
	})
	return errors.New(reason)
}

// ----------------------------------------------------------------------
// Personal key -> service account
// ----------------------------------------------------------------------

// CredentialPromotionKind is the promotion kind for turning a user's own
// credential into a deployment one.
const CredentialPromotionKind = "credential"

func init() {
	promotion.RegisterApprover(CredentialPromotionKind, func(owner, name string) error {
		return promoteCredentialToService(owner, name)
	})
}

// promoteCredentialToService turns a personal key into the deployment's.
//
// Unexported, and reached only through the promotion approver registered above:
// handing a key over is an administrator's decision, not a call another package
// makes on its own.
//
// This is a different ask from the other promotions, and worth saying plainly:
// lending a credential widens who may use something that stays YOURS, and this
// ends the ownership. Afterwards the key belongs to the deployment, its secret
// lives in the global namespace, and the person who built it reaches it the
// same way everybody else does. That is what makes a tuned agent shareable as a
// RESOURCE rather than as a copy somebody has to reassemble: the credential
// underneath stops belonging to a person.
//
// It lands SECURED, which is the whole mechanism. A secured credential has no
// user ACL at all — access follows the tools bound to it, so whoever can run a
// bound tool dispatches through it and nobody ever holds the secret. An open
// global credential would instead be usable by the entire deployment through
// the auto-generated fetch_url tool, which is a far larger grant than the owner
// asked for and not one an admin approving "make this the team's key" would
// expect to be granting.
//
// The declaring tools become the initial bindings, because they are already the
// tools this credential was built for. What they are NOT is automatically
// reachable by anybody else: a personal tool stays personal, and sharing it is
// its own decision on its own rung. The owner is told so rather than left to
// discover it when a colleague reports that nothing works.
//
// There is no way back from here for the owner. Narrowing a deployment key to
// one person is a grant, not a revocation, so it is not theirs to do; an admin
// deletes it if it should not exist. The confirm copy says this before the ask.
func promoteCredentialToService(owner, name string) error {
	owner, name = strings.TrimSpace(owner), strings.TrimSpace(name)
	if owner == "" || name == "" {
		return errString("owner and credential name are required")
	}
	s := Secure()
	if !s.ready() {
		return errString("secure-api store not initialized")
	}
	c, ok := s.LoadUser(owner, name)
	if !ok || c.Owner != owner {
		return errString("no credential " + name + " owned by " + owner)
	}
	// A deployment credential of this name already existing is not a conflict to
	// resolve by preferring one: the tools out there naming it would silently
	// start dispatching through a different key, to a possibly different host,
	// with a different identity behind it.
	if _, taken := s.Load(name); taken {
		return errString("the deployment already has a credential called " + name +
			"; rename yours before promoting it, so the tools naming it keep meaning what they mean")
	}
	userKey := credStoreKey(owner, name)
	secret, hasSecret := s.loadSecret(userKey)
	if !hasSecret && c.Type != SecureCredNone {
		return errString("credential " + name + " has no stored secret to hand over")
	}

	global := c
	global.Owner = "" // the deployment's, not anybody's
	global.Secured = true
	// The lend lists go with the ownership. Everybody reaches it through the
	// bound tools now, so a list naming two people decides nothing, and leaving
	// it would have a later un-securing silently restore an ACL from before the
	// key changed hands.
	global.SharedReadOnly, global.SharedReadWrite = nil, nil
	global.ApprovedToolBindings, global.RevokedToolBindings = credentialDeclaringTools(name), nil

	s.mu.Lock()
	s.db.Set(secureAPITable, name, global)
	if hasSecret {
		s.db.CryptSet(secureAPITable, secureCredSecretKey(name), secret)
	}
	s.db.Unset(secureAPITable, userKey)
	s.db.Unset(secureAPITable, secureCredSecretKey(userKey))
	s.mu.Unlock()
	peershare.DropAll(s.db, sharedCredentialsTable, owner, name)

	Log("[secure_api] %q handed credential %q to the deployment: secured, %d tool binding(s)",
		owner, name, len(global.ApprovedToolBindings))
	noteCredentialHandover(owner, name, global.ApprovedToolBindings)
	return nil
}

// credentialDeclaringTools is the initial binding set: the tools that already
// dispatch through this credential SERVER-SIDE.
//
// A "secret" tool — one handed the raw key to use in a script — is left out on
// purpose. Securing a credential blocks that path, so binding such a tool would
// record an approval for something that cannot work, and the owner is told
// separately rather than finding out from a failing run.
func credentialDeclaringTools(name string) []string {
	if CredentialToolsResolver == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, ref := range CredentialToolsResolver(name) {
		if ref.Via == "secret" || ref.Tool == "" || seen[ref.Tool] {
			continue
		}
		seen[ref.Tool] = true
		out = append(out, ref.Tool)
	}
	sort.Strings(out)
	return out
}

// noteCredentialHandover tells the former owner what changed and what is still
// theirs to do.
//
// They asked for one thing and several follow. The key is no longer theirs to
// edit, the tools bound to it are the only way anybody reaches it, and those
// tools are still personal until each is shared on its own terms. A handover
// that reports success and says none of this leaves somebody believing their
// team can use a thing that only they can reach.
func noteCredentialHandover(owner, name string, bindings []string) {
	if RootDB == nil || owner == "" {
		return
	}
	body := "It is the deployment's now, and secured: nobody holds the secret, and it is reachable only through the tools bound to it. " +
		"You reach it the same way everybody else does."
	switch len(bindings) {
	case 0:
		body += " Nothing is bound to it yet, so nothing can currently use it — an admin binds the tools in Administrator > Integrations > API Credentials."
	case 1:
		body += " One tool is bound to it: " + bindings[0] + "."
	default:
		body += " " + strconv.Itoa(len(bindings)) + " tools are bound to it: " + strings.Join(bindings, ", ") + "."
	}
	body += " A bound tool that is still yours alone is still yours alone — share each one from Extensions for your colleagues to reach the key through it. " +
		"Any tool that used this credential by taking the raw key into a script stops working, because a secured credential never hands the secret out; those have to be reworked to dispatch server-side."
	notices.Record(RootDB, notices.Notice{
		Owner: owner,
		Kind:  notices.KindStopped,
		Title: "\"" + name + "\" is now a deployment credential",
		Body:  body,
	})
}

func init() {
	shareledger.Register("credential", shareledger.Provider{
		Label: "Credential",
		Mine: func(owner string) []shareledger.Grant {
			var out []shareledger.Grant
			for _, c := range Secure().ListUser(owner) {
				if len(c.SharedReadOnly)+len(c.SharedReadWrite) == 0 {
					continue
				}
				// Reads and writes never read the same here either: one hands
				// over data they could have asked for, the other lets a call
				// go out wearing the owner's name.
				var parts []string
				if len(c.SharedReadOnly) > 0 {
					parts = append(parts, strings.Join(c.SharedReadOnly, ", ")+" can read")
				}
				if len(c.SharedReadWrite) > 0 {
					parts = append(parts, strings.Join(c.SharedReadWrite, ", ")+" can write as you")
				}
				out = append(out, shareledger.Grant{
					ID: c.Name, Name: c.Name,
					Recipients: append(append([]string{}, c.SharedReadOnly...), c.SharedReadWrite...),
					Reach:      strings.Join(parts, "; "),
					Detail:     "Every call through it is recorded with the name of whoever made it.",
					Revocable:  true,
				})
			}
			return out
		},
		ToMe: func(user string) []shareledger.Grant {
			var out []shareledger.Grant
			for _, c := range Secure().SharedWithUser(user) {
				reach := "Reads only (GET and HEAD)"
				detail := "Anything else is refused, and the refusal is recorded."
				if credShareGrant(c, user) == credShareWrite {
					reach = "Reads and writes"
					detail = "What you write arrives at the far end as " + c.Owner + ", under their name."
				}
				out = append(out, shareledger.Grant{
					ID: c.Name, Name: c.Name, Owner: c.Owner, Reach: reach, Detail: detail,
				})
			}
			return out
		},
		Revoke: func(owner, id, recipient string) error {
			c, ok := Secure().LoadUser(owner, id)
			if !ok {
				return errString("no credential " + id + " owned by " + owner)
			}
			// Take-only: a take-back never answers to the lending checks.
			if recipient == "" {
				return Secure().setCredentialShares(owner, id, nil, nil, true)
			}
			return Secure().setCredentialShares(owner, id,
				dropRecipient(c.SharedReadOnly, recipient), dropRecipient(c.SharedReadWrite, recipient), true)
		},
	})

	// takenToolsView is what a user's agents actually load under each name
	// they could take: whose adopted tool resolves (AdoptedToolsFor, the
	// runtime's own resolver), and which names their own tools hold, for every
	// agent (ownAll) or only the agents a scoped copy is on (ownSome). An own
	// copy wins. The ledger used to say "Taken: your agents load it" whenever
	// the name was on the adoption list, which was false when the adoption was
	// pinned to somebody else's tool of that name and false when the user's
	// own tool held the name.
	takenToolsView := func(user string) (loadedFrom map[string]string, ownAll, ownSome, changed map[string]bool) {
		loadedFrom, ownAll, ownSome, changed = map[string]string{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
		for _, p := range AdoptedToolsFor(nil, user) {
			loadedFrom[p.Tool.Name] = p.Owner
			// A peer tool runs the copy the user took; the owner may have
			// changed theirs since.
			changed[p.Tool.Name] = p.Update != nil
		}
		for _, p := range LoadPersistentTempTools(nil, user) {
			if len(p.ScopeAgents) == 0 {
				ownAll[p.Tool.Name] = true
			} else {
				ownSome[p.Tool.Name] = true
			}
		}
		return
	}
	shareledger.Register("tool", shareledger.Provider{
		Label: "Tool",
		Mine: func(owner string) []shareledger.Grant {
			var out []shareledger.Grant
			for _, p := range LoadPersistentTempTools(nil, owner) {
				switch {
				case p.Shared:
					reach := "Everyone"
					for _, r := range ToolReleases(nil) {
						if r.Owner == owner && r.Name == p.Tool.Name && r.Version > 0 {
							reach += fmt.Sprintf(" (v%d)", r.Version)
						}
					}
					if len(p.AllowedUsers) > 0 {
						reach += "; may be added by " + strings.Join(p.AllowedUsers, ", ")
					}
					out = append(out, shareledger.Grant{
						ID: p.Tool.Name, Name: p.Tool.Name, Reach: reach, Wide: true,
						Detail: "Shared with Everyone: others run the version an administrator approved. Your edits reach only your own agents until an update you request is approved; you can take Everyone out of its share list under Extensions, Tools.",
					})
				case len(p.SharedWith) > 0:
					out = append(out, shareledger.Grant{
						ID: p.Tool.Name, Name: p.Tool.Name, Recipients: p.SharedWith,
						Reach:     "Offered to " + ShareRecipientsText(p.SharedWith),
						Detail:    "It loads for their agents once they take it, and runs in their session against their own credentials.",
						Revocable: true,
					})
				}
			}
			return out
		},
		ToMe: func(user string) []shareledger.Grant {
			var out []shareledger.Grant
			loadedFrom, ownAll, ownSome, changed := takenToolsView(user)
			for _, p := range PeerSharedToolsFor(nil, user) {
				name := p.Tool.Name
				detail := "Take it from your Tools catalog to load it for your agents."
				switch other := loadedFrom[name]; {
				case ownAll[name]:
					detail = "Your own tool of this name runs instead; rename yours to use this one."
				case other == p.Owner && ownSome[name]:
					detail = "Taken: your agents load it, except those that carry your own tool of this name."
				case other == p.Owner && changed[name]:
					detail = "Taken: your agents run the copy you took; " + p.Owner + " has changed it since. Accept the update in your Tools catalog to switch."
				case other == p.Owner:
					detail = "Taken: your agents load it."
				case other != "":
					detail = "Your agents load " + other + "'s tool of this name instead; take this one from your Tools catalog to switch."
				}
				out = append(out, shareledger.Grant{
					ID: name, Name: name, Owner: p.Owner,
					Reach: "Offered to you", Detail: detail,
				})
			}
			return out
		},
		Manifest: func(owner, id, recipient string) []string {
			// A shared tool is an offer: it sits in their catalog until they
			// take it. Somebody who was never told that has a tool their
			// agents do not load and no reason to look. "Loads" is the
			// resolver's answer, not a name on their list: the name may be
			// pinned to somebody else's tool, or their own tool may hold it.
			loadedFrom, ownAll, _, _ := takenToolsView(recipient)
			if loadedFrom[id] == owner && !ownAll[id] {
				return nil
			}
			if ownAll[id] {
				return []string{"You have a tool of your own called \"" + id + "\", and yours runs instead of this one; rename yours to use it."}
			}
			return []string{"Take \"" + id + "\" from your Tools catalog in Extensions; until you do, your agents do not load it."}
		},
		Revoke: func(owner, id, recipient string) error {
			for _, p := range LoadPersistentTempTools(nil, owner) {
				if p.Tool.Name != id {
					continue
				}
				if recipient == "" {
					return SetPersistentTempToolSharedWith(nil, owner, id, nil)
				}
				return SetPersistentTempToolSharedWith(nil, owner, id, dropRecipient(p.SharedWith, recipient))
			}
			return errString("no tool " + id + " owned by " + owner)
		},
		// Only the people who TOOK this owner's copy can be relying on it: a
		// tool is referenced by name, so an offer nobody took, or a name their
		// own tool already holds, leaves their agents untouched either way.
		Dependents: func(owner, id string, users []string) []shareledger.Dependent {
			takers := toolTakersOf(owner, id)
			if users != nil {
				var in []string
				for _, u := range takers {
					if sliceHas(users, u) {
						in = append(in, u)
					}
				}
				takers = in
			}
			if len(takers) == 0 || shareledger.FindDependents == nil {
				return nil
			}
			return shareledger.FindDependents("tool", owner, id, takers)
		},
	})
	// A peer share of a tool narrows through one setter, reached from the
	// Tools page, the Sharing page and anything later; the index write under
	// it is the one place all of them pass. See peershare.OnDropped.
	peershare.OnDropped(sharedToolsTable, func(owner, name string, dropped []string) {
		// A group dropped is its members, each told unless the tool still
		// reaches them another way (noteToolWithdrawn checks). Nobody left to
		// tell is a return: nil there means "everybody who took it".
		if lost := ShareMembers(dropped, owner); len(lost) > 0 {
			noteToolWithdrawn(owner, name, lost)
		}
	})
}

// noteToolWithdrawn tells the people who just lost owner's tool that they
// lost it, naming the agents of theirs that loaded it.
//
// THE hook for a tool leaving people: a peer share narrowed (wired through
// the share index above), and - for the paths that live with the tool store -
// unpublishing, narrowing a published tool's adopt list, or deleting it. Pass
// lost as nil when the tool reached the deployment rather than named people:
// everybody who took this owner's copy is then asked about. Either way, anybody
// the tool still reaches by another door (published AND shared with them) is
// left out, since nothing was taken from them.
//
// Call it AFTER the store write, so "still reaches them" reads the new state.
func noteToolWithdrawn(owner, name string, lost []string) {
	owner, name = strings.TrimSpace(owner), strings.TrimSpace(name)
	if owner == "" || name == "" {
		return
	}
	if lost == nil {
		lost = toolTakersOf(owner, name)
	}
	var gone []string
	for _, u := range lost {
		if u != owner && !toolStillOffered(owner, name, u) {
			gone = append(gone, u)
		}
	}
	shareledger.Withdrawn("tool", owner, name, name, gone)
}

// toolTakersOf lists who took owner's tool of this name into their agents: an
// adoption pinned to that owner, and no tool of their own holding the name for
// every agent. The pin survives the tool going away, which is what makes this
// answerable after a delete.
func toolTakersOf(owner, name string) []string {
	db := tempToolStore(nil)
	if db == nil {
		return nil
	}
	// Both tables: an adoption lives in the legacy string list until the
	// user's list is next written. loadAdoptions reads the two as one.
	users := map[string]bool{}
	for _, t := range []string{adoptedGlobalToolsTable, toolAdoptionsTable} {
		for _, u := range db.Keys(t) {
			users[u] = true
		}
	}
	var out []string
	for u := range users {
		if u == owner || loadAdoptions(db, u)[name].Owner != owner {
			continue
		}
		shadowed := false
		for _, p := range SharedUserTools(db, u) {
			if p.Tool.Name == name {
				shadowed = true
				break
			}
		}
		if !shadowed {
			out = append(out, u)
		}
	}
	sort.Strings(out)
	return out
}

// toolStillOffered reports whether owner's tool of this name still reaches user
// by any door: shared with them, or published with an adopt list admitting them.
func toolStillOffered(owner, name, user string) bool {
	for _, p := range LoadPersistentTempTools(nil, owner) {
		if p.Tool.Name != name || p.Tool.Disabled {
			continue
		}
		if SharedWithUser(p.SharedWith, owner, user) {
			return true
		}
		if p.Shared && (len(p.AllowedUsers) == 0 || sliceHas(p.AllowedUsers, user)) {
			return true
		}
	}
	return false
}

// ----------------------------------------------------------------------
// Lending policy
// ----------------------------------------------------------------------

// What an owner will allow their own key to be lent for. Values rather than
// two booleans: "may be lent" and "may be lent for writes" as separate flags
// have a fourth state that means nothing, and somebody eventually sets it.
const (
	LendNone = "none" // never lent, whatever a share flow offers
	LendRead = "read" // lent for reads; a write lend is refused
	LendAny  = "any"  // lent either way, which is also what an unset one does
)

// MayLend reports whether this key may be lent at all, and whether it may be
// lent for writes.
//
// Unset reads as LendAny for the reason the field says: a policy that defaulted
// to refusing would revoke every lend already made the moment it existed.
//
// A method rather than a function so core's export ceiling is not spent on it:
// the three policy VALUES have to be exported, because the form that sets them
// and the flow that reads them both live outside this package, and duplicating
// those strings is how two packages come to disagree about what "read" means.
func (c SecureCredential) MayLend() (lend bool, write bool) {
	switch c.Lending {
	case LendNone:
		return false, false
	case LendRead:
		return true, false
	default:
		return true, true
	}
}

// lendingLabel is the policy in the owner's words, for a log line or a list
// column. "read" tells a reader nothing on its own.
func lendingLabel(policy string) string {
	switch policy {
	case LendNone:
		return "lent to nobody"
	case LendRead:
		return "lent for reads only"
	case LendAny:
		return "lent either way"
	}
	return "not decided"
}

// applyLendingPolicy drops the lends the policy forbids and returns the names
// it took it from, so the change can be reported rather than discovered.
func applyLendingPolicy(c *SecureCredential) []string {
	lend, write := c.MayLend()
	var dropped []string
	if !lend {
		dropped = append(dropped, c.SharedReadOnly...)
		dropped = append(dropped, c.SharedReadWrite...)
		c.SharedReadOnly, c.SharedReadWrite = nil, nil
		return dropped
	}
	if !write && len(c.SharedReadWrite) > 0 {
		// Narrowed rather than revoked: they were trusted with the key, and
		// the policy says only that they may no longer write with it.
		dropped = append(dropped, c.SharedReadWrite...)
		c.SharedReadOnly = cleanShareList(append(append([]string{}, c.SharedReadOnly...), c.SharedReadWrite...), c.Owner, nil)
		c.SharedReadWrite = nil
	}
	return dropped
}

// lendingRefusal says why a lend cannot happen, or "" when it can.
func lendingRefusal(c SecureCredential, wantWrite bool) string {
	lend, write := c.MayLend()
	switch {
	case !lend:
		return "\"" + c.Name + "\" is set to be lent to nobody. Change that on the credential itself if you mean to lend it."
	case wantWrite && !write:
		return "\"" + c.Name + "\" is set to be lent for reads only, so it cannot be lent for writes. " +
			"Change that on the credential itself if you mean to let somebody write as you."
	}
	return ""
}

// LendForAgent lends this key to these people FOR ONE AGENT.
//
// The narrow form of SetCredentialShares, and the one a share flow should
// reach for: somebody needing to run an agent needs the key inside that agent,
// not a key they can spend from anywhere. Additive, like every other share
// door — it adds the people and the scope, and leaves alone anybody already
// holding it for other reasons.
//
// An existing UNSCOPED lend stays unscoped. Narrowing a grant somebody already
// holds is a different act from making one, and doing it as a side effect of
// sharing an agent would quietly take away access that was granted on purpose.
func (s *SecureAPI) LendForAgent(owner, name, agentID string, users []string, write bool) error {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return errString("an agent is required: use SetCredentialShares for a lend that is not about one")
	}
	c, ok := s.LoadUser(owner, name)
	if !ok {
		return errString("no credential " + name + " owned by " + owner)
	}
	scope := map[string][]string{}
	for u, ids := range c.SharedForAgents {
		scope[u] = append([]string{}, ids...)
	}
	wscope := map[string][]string{}
	for u, ids := range c.SharedWriteForAgents {
		wscope[u] = append([]string{}, ids...)
	}
	read, wr := c.SharedReadOnly, c.SharedReadWrite
	for _, u := range users {
		if u = strings.TrimSpace(u); u == "" || u == owner {
			continue
		}
		held := credSliceHas(read, u) || credSliceHas(wr, u)
		if held && len(scope[u]) == 0 {
			// An unscoped lend made by hand already covers this agent.
			continue
		}
		writes := credSliceHas(wr, u)
		// A write lend scoped to agents but recorded before writes had a
		// scope of their own wrote in all of them: those agents are its
		// write scope, so what is added now does not inherit it.
		if writes && len(wscope[u]) == 0 && len(scope[u]) > 0 {
			wscope[u] = append([]string{}, scope[u]...)
		}
		if !credSliceHas(scope[u], agentID) {
			scope[u] = append(scope[u], agentID)
		}
		if write {
			if !writes {
				wr = append(wr, u)
			}
			if !credSliceHas(wscope[u], agentID) {
				wscope[u] = append(wscope[u], agentID)
			}
		} else if !credSliceHas(read, u) && !writes {
			read = append(read, u)
		}
	}
	if err := s.SetCredentialShares(owner, name, read, wr); err != nil {
		return err
	}
	return s.setLendScope(owner, name, scope, wscope)
}

// TakeBackForAgent undoes LendForAgent for these people and this agent only,
// and returns who it took the key from.
//
// The agent comes off each person's scope; the lend itself goes only when no
// agent is left in it. A lend with no scope is left alone: it was made by hand
// on the credential, not by sharing an agent, and is not this call's to undo.
func (s *SecureAPI) TakeBackForAgent(owner, name, agentID string, users []string) ([]string, error) {
	agentID = strings.TrimSpace(agentID)
	c, ok := s.LoadUser(owner, name)
	if !ok || agentID == "" {
		return nil, errString("no credential " + name + " owned by " + owner)
	}
	scope := map[string][]string{}
	for u, ids := range c.SharedForAgents {
		scope[u] = append([]string{}, ids...)
	}
	wscope := map[string][]string{}
	for u, ids := range c.SharedWriteForAgents {
		wscope[u] = append([]string{}, ids...)
	}
	read, wr := c.SharedReadOnly, c.SharedReadWrite
	changed := false
	var gone []string
	for _, u := range users {
		u = strings.TrimSpace(u)
		if !credSliceHas(scope[u], agentID) {
			continue
		}
		rest := credWithout(scope[u], agentID)
		if len(rest) > 0 {
			scope[u] = rest
			// Writes taken back from this agent: when no agent left writes,
			// what remains of the lend reads.
			if ws := wscope[u]; len(ws) > 0 {
				if ws = credWithout(ws, agentID); len(ws) > 0 {
					wscope[u] = ws
				} else {
					delete(wscope, u)
					wr, read = credWithout(wr, u), append(credWithout(read, u), u)
					changed = true
				}
			}
			continue
		}
		delete(scope, u)
		delete(wscope, u)
		read, wr = credWithout(read, u), credWithout(wr, u)
		gone = append(gone, u)
		changed = true
	}
	if changed {
		if err := s.setCredentialShares(owner, name, read, wr, true); err != nil {
			return nil, err
		}
	}
	return gone, s.setLendScope(owner, name, scope, wscope)
}

func credWithout(list []string, drop string) []string {
	out := []string{}
	for _, u := range list {
		if u != drop {
			out = append(out, u)
		}
	}
	return out
}

// setLendScope writes the scope map beside the lists SetCredentialShares just
// wrote. Separate because that setter owns the lists and this owns the scope;
// one function writing both would be the door that decides two things.
func (s *SecureAPI) setLendScope(owner, name string, scope, wscope map[string][]string) error {
	if !s.ready() {
		return errString("secure-api store not initialized")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := credStoreKey(owner, name)
	var c SecureCredential
	if !s.db.Get(secureAPITable, key, &c) {
		return errString("no credential " + name + " owned by " + owner)
	}
	// Only for people who still hold it: a scope naming somebody with no lend
	// is a row that decides nothing and outlives the grant it described.
	clean := map[string][]string{}
	for u, ids := range scope {
		if len(ids) == 0 {
			continue
		}
		if credSliceHas(c.SharedReadOnly, u) || credSliceHas(c.SharedReadWrite, u) {
			clean[u] = ids
		}
	}
	if len(clean) == 0 {
		c.SharedForAgents = nil
	} else {
		c.SharedForAgents = clean
	}
	// A write scope only for people who write, and only within their lend.
	wclean := map[string][]string{}
	for u, ids := range wscope {
		if !credSliceHas(c.SharedReadWrite, u) {
			continue
		}
		var in []string
		for _, id := range ids {
			if credSliceHas(clean[u], id) {
				in = append(in, id)
			}
		}
		if len(in) > 0 {
			wclean[u] = in
		}
	}
	if len(wclean) == 0 {
		c.SharedWriteForAgents = nil
	} else {
		c.SharedWriteForAgents = wclean
	}
	s.db.Set(secureAPITable, key, c)
	return nil
}

// forgetRecipient takes a deleted account off every credential it was lent or
// allowed: the lend lists, the per-agent scope of a lend, and the allow list.
// Metadata records only (keys without "__"); the encrypted secrets are other
// keys and are not touched. An allow list that would be left empty, which
// reads as everyone, keeps a marker for the removed account instead.
func (s *SecureAPI) forgetRecipient(uid string) {
	if !s.ready() || uid == "" {
		return
	}
	s.mu.Lock()
	for _, k := range s.db.Keys(secureAPITable) {
		if strings.Contains(k, "__") {
			continue
		}
		var c SecureCredential
		if !s.db.Get(secureAPITable, k, &c) {
			continue
		}
		var a, b, d bool
		c.SharedReadOnly, a = dropListedUser(c.SharedReadOnly, uid, false)
		c.SharedReadWrite, b = dropListedUser(c.SharedReadWrite, uid, false)
		c.AllowedUsers, d = dropListedUser(c.AllowedUsers, uid, true)
		_, scoped := c.SharedForAgents[uid]
		if scoped {
			delete(c.SharedForAgents, uid)
			if len(c.SharedForAgents) == 0 {
				c.SharedForAgents = nil
			}
		}
		// The agents a write lend was narrowed to: left, it narrowed a later
		// lend to whoever is next given the name.
		_, wscoped := c.SharedWriteForAgents[uid]
		if wscoped {
			delete(c.SharedWriteForAgents, uid)
			if len(c.SharedWriteForAgents) == 0 {
				c.SharedWriteForAgents = nil
			}
		}
		if a || b || d || scoped || wscoped {
			s.db.Set(secureAPITable, k, c)
		}
	}
	s.mu.Unlock()
	peershare.DropRecipient(s.db, sharedCredentialsTable, uid)
}

// forgetOwner deletes what a deleted account kept in the credential store as
// its own: each credential it owned (its secret, the keys people put on it,
// and the lends of it), and the keys it put on anyone's credential (its own
// secret on one each person keys, where that may be sent, and its own
// tool-lock). Left, the people a credential was lent to kept calling out with
// a deleted person's key, and a new account later given the name took over
// the credentials, the keys and the lends. Returns how many credentials and
// keys went.
func (s *SecureAPI) forgetOwner(uid string) (owned, keys int) {
	uid = strings.TrimSpace(uid)
	if !s.ready() || uid == "" {
		return 0, 0
	}
	for _, c := range s.ListUser(uid) {
		if s.DeleteUser(uid, c.Name) == nil {
			owned++
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.db.Keys(secureAPITable) {
		for _, kind := range []string{"__usecret__", "__usdest__", "__usecured__"} {
			if strings.HasSuffix(k, kind+uid) {
				s.db.Unset(secureAPITable, k)
				keys++
				break
			}
		}
	}
	return owned, keys
}

// The notes the API tool writes into a response it reads back, in one place:
// the response formatter writes them, and the injection scan leaves exactly
// these out of what it judges (frameworkAdviceForScan). They address the agent
// on purpose, and the scan read "iterate the request: try a different path" as
// instructions planted in the response.
const (
	secureAPIHTMLPageNote = "[HTML error page suppressed: the server returned a web PAGE, not an API response. The URL path is almost certainly wrong for this API (missing prefix like /api, or a route the API doesn't serve). Re-check the endpoint path against the provider's docs; do NOT retry the same URL.]"
	secureAPIRefusalNote  = "[The provider REFUSED THE CONTENT of the request (a content, safety or usage policy), not its shape: the path, parameters, credential and tool are fine, and the same wording gets the same refusal. Rephrase what is being asked for. A common cause is naming a real person, artist, brand or copyrighted work to imitate: describe the style or qualities instead (\"90s West Coast G-funk\", not an artist's name). If the request itself is what the policy refuses, tell the user plainly.]"
)

// secureAPIShapeNoteStatuses are the request-shape statuses that get
// secureAPIShapeNote.
var secureAPIShapeNoteStatuses = []int{400, 404, 405, 422}

// secureAPIReasonNoteStatuses are the statuses whose body is read for the
// server's own reason (serverReason), and get secureAPIReasonNote when it
// gives one. 404 and 405 stay with the shape note: they point at the path.
// 403 is left out: forbidden is about the account, and a lent key's own note
// says so.
var secureAPIReasonNoteStatuses = []int{400, 409, 422}

// secureAPIReasonNote is for a 4xx whose body says why in words. It carries
// no part of the body: a framework note is left out of the injection scan,
// so what the service said must stay outside it.
func secureAPIReasonNote(status int) string {
	return fmt.Sprintf("[The server answered HTTP %d and SERVER SAID WHY, in its own words below. Read that first. If it is about what you sent (a wrong value, something the service does not allow), change that and do not send the same thing again. If it names a parameter or a path, fix the request. The tool reached the service and is working: do not rebuild it, switch it to a shell, or ask for the credential to be changed over this.]", status)
}

func secureAPIShapeNote(status int) string {
	return fmt.Sprintf("[The server RESPONDED with HTTP %d: it is reachable and speaking HTTP, so the credential and protocol are FINE. A %d means the PATH, QUERY PARAMS, or BODY are wrong FOR THIS ENDPOINT, iterate the request: try a different path/params, copy the shape of a working sibling tool on this credential (check_credential lists them), or read the provider's HTTP-API docs. Do NOT switch this tool to shell/telnet, and do NOT ask the user to reconfigure the credential, over a 4xx.]", status, status)
}

// minRedactedSecret is the shortest stored value redacted by value. Shorter
// ones ("1234", "true") are too likely to be ordinary text, and replacing them
// would mangle what goes out without protecting anything a pattern misses.
const minRedactedSecret = 8

// RedactSecretsFor replaces every stored credential value the user's turns can
// reach (the shared credentials and the user's own, with the user's secret for
// a per-user one) with "[credential: name]" wherever it appears in text, and
// reports how many it replaced. The values never leave this method: it is how
// text bound for somewhere outside, such as the lead model, is made safe
// without anything else reading the vault.
//
// By value, not by shape: a key gohort holds is known exactly, so there are no
// false positives, and a shape match catches only what looks like a key.
func (s *SecureAPI) RedactSecretsFor(user, text string) (string, int) {
	if s == nil || strings.TrimSpace(text) == "" || !s.ready() {
		return text, 0
	}
	return s.SecretRedactorFor(user)(text)
}

// SecretRedactorFor is RedactSecretsFor with the vault read once: the values
// the user's turns can reach are loaded now, and the function returned
// replaces them in any text it is given. For a caller with many texts to
// clean (a whole conversation bound for the lead), where reading the vault
// per text would cost a store read and a decryption per credential each time.
// A credential added after this call is not in it.
func (s *SecureAPI) SecretRedactorFor(user string) func(text string) (string, int) {
	if s == nil || !s.ready() {
		return func(text string) (string, int) { return text, 0 }
	}
	type known struct{ name, value string }
	var secrets []known
	creds := s.List()
	if user = strings.TrimSpace(user); user != "" {
		creds = append(creds, s.ListUser(user)...)
	}
	for _, c := range creds {
		v, ok := s.resolveSecret(c, user)
		if !ok {
			continue
		}
		if c.Type == SecureCredFields {
			// Each secret field's value, not the object they are kept in.
			for _, fv := range fieldSecrets(v) {
				if len(strings.TrimSpace(fv)) >= minRedactedSecret {
					secrets = append(secrets, known{c.Name, strings.TrimSpace(fv)})
				}
			}
			continue
		}
		if len(strings.TrimSpace(v)) >= minRedactedSecret {
			secrets = append(secrets, known{c.Name, strings.TrimSpace(v)})
		}
	}
	// Longest first, so a secret that contains another is replaced whole.
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i].value) > len(secrets[j].value) })
	return func(text string) (string, int) {
		n := 0
		for _, k := range secrets {
			if c := strings.Count(text, k.value); c > 0 {
				text = strings.ReplaceAll(text, k.value, "[credential: "+k.name+"]")
				n += c
			}
		}
		return text, n
	}
}

// urlWithoutQuery is raw with its query string and fragment taken off.
func urlWithoutQuery(raw string) string {
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		return raw[:i]
	}
	return raw
}

// lentDestination is where a lent credential's calls go, for the person it is
// lent to: what their own key would be sent to.
func lentDestination(c SecureCredential) string {
	for _, v := range []string{credOrigin(c.BaseURL), credOrigin(c.AllowedURLPattern)} {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return "where its owner set it"
}
