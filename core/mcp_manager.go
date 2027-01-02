// MCP manager: the SERVER-SIDE Model Context Protocol client. It holds
// the admin-configured list of remote MCP servers, connects to the
// enabled ones over HTTP, and surfaces each server's tools to the agent
// loop as native ChatTools (and, in a later stage, as a ReferenceSource
// for the writer apps' source picker).
//
// This is the server-side counterpart to the per-user stdio host in
// gohort-desktop/mcp. Here the connections are shared and always-on, so
// an org knowledge source (Confluence, etc.) is available to every
// agent and pipeline without a user's laptop in the loop.
//
// Auth reuses the SecureAPI/apiclient OAuth machinery (see
// AuthorizeRequest); static bearer tokens are stored encrypted in the
// same kvlite table as the server config.
package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cmcoffee/gohort/core/appreach"
	"github.com/cmcoffee/gohort/core/internal/mcpclient"
	"github.com/cmcoffee/gohort/core/sourcehooks"
	"github.com/cmcoffee/gohort/core/textutil"
)

const (
	// mcpServersTable holds both the per-server config records (keyed by
	// server name) and the encrypted bearer tokens (keyed name+"__token").
	mcpServersTable = "mcp_servers"
)

// mcpHandshakeTimeout bounds initialize + tools/list at connect time.
func mcpHandshakeTimeout() time.Duration { return TuneDuration("tune_mcp_handshake_timeout") }

// mcpCallTimeout bounds a single tools/call. Generous: remote search
// over a wiki can be slow, but a hung call must not pin a round.
func mcpCallTimeout() time.Duration { return TuneDuration("tune_mcp_call_timeout") }

// mcpRedialBackoff is the quiet period after a failed connect before a tool
// call tries to dial that server again. Without it a genuinely-down server
// costs one full handshake timeout PER CALL, and the model — which retries a
// failing tool — turns that into minutes of a stalled turn.
const mcpRedialBackoff = 30 * time.Second

// mcpRateLimitMax caps how long a server's own Retry-After holds its connects
// and calls off: a server that names an hour must not leave a connector
// unusable for the hour on our side.
const mcpRateLimitMax = 10 * time.Minute

// mcpSlowWait is where a connect or a token wait earns a line of its own. Under
// it the wait is routine; over it a person waiting on a turn can feel it, and
// without the line nothing says which server they were waiting on. A turn that
// stalled 46 seconds after a 429 from one server logged nothing at all while it
// waited.
const mcpSlowWait = time.Second

// mcpDialHold is a connection held off after a failure: until when, and the
// failure, so a call refused in the meantime says why.
type mcpDialHold struct {
	until time.Time
	why   string
}

// mcpHoldFor is how long to hold a connection off after err: the server's own
// Retry-After when it rate limited us (within mcpRateLimitMax), and never less
// than the usual backoff.
func mcpHoldFor(err error) time.Duration {
	wait := mcpRedialBackoff
	var rl *mcpclient.RateLimitedError
	if errors.As(err, &rl) && rl.After > wait {
		wait = min(rl.After, mcpRateLimitMax)
	}
	return wait
}

// mcpUserKey is a per-user OAuth connection's key: in userConns, and in
// dialFail beside the shared servers' plain names, which cannot collide with it.
func mcpUserKey(user, server string) string { return user + "\x00" + server }

// mcpWho names whose connection a log line is about: nobody's for a shared one.
func mcpWho(user string) string {
	if user == "" {
		return ""
	}
	return fmt.Sprintf(" for user %q", user)
}

func init() {
	RegisterTunable(TunableSpec{Key: "tune_mcp_handshake_timeout", Category: "Integrations", Label: "MCP handshake timeout", Help: "Caps initialize + tools/list when connecting to an MCP server.", Kind: KindSeconds, Default: 20, Min: 4, Max: 120})
	RegisterTunable(TunableSpec{Key: "tune_mcp_call_timeout", Category: "Integrations", Label: "MCP call timeout", Help: "Caps a single MCP tools/call invocation.", Kind: KindSeconds, Default: 55, Min: 10, Max: 300})
}

// MCPAuthMode selects how outbound requests to a server are authorized.
type MCPAuthMode string

const (
	MCPAuthNone   MCPAuthMode = ""           // no credentials
	MCPAuthBearer MCPAuthMode = "bearer"     // static token, stored encrypted
	MCPAuthSecure MCPAuthMode = "secure_api" // a SecureAPI OAuth2 credential
	MCPAuthOAuth  MCPAuthMode = "oauth"      // MCP-spec OAuth 2.1 (hosted SaaS), PER-USER tokens
)

// mcpNameRE constrains server names so they namespace tools cleanly
// (<server>.<tool>) and never collide with the token-key suffix.
var mcpNameRE = regexp.MustCompile(`^[a-z0-9_-]+$`)

// MCPServerConfig is one remote MCP server. Persisted as-is (JSON) under
// its Name; the bearer token, when any, lives encrypted under a sibling
// key and is never part of this struct.
type MCPServerConfig struct {
	Name            string      `json:"name"`
	URL             string      `json:"url"`              // Streamable-HTTP endpoint
	AuthMode        MCPAuthMode `json:"auth_mode"`        // none | bearer | secure_api
	SecureCred      string      `json:"secure_cred"`      // SecureAPI credential name (secure_api mode)
	ExposeTools     bool        `json:"expose_tools"`     // register the server's tools for agents
	ExposeReference bool        `json:"expose_reference"` // expose as a ReferenceSource (Stage 5)
	SearchTool      string      `json:"search_tool"`      // MCP tool used for reference Fetch (default "search")
	Enabled         bool        `json:"enabled"`

	// Manual OAuth client (oauth mode) — the fallback when the authorization
	// server does NOT support Dynamic Client Registration (RFC 7591). The admin
	// pre-registers an OAuth app at the provider and supplies its client_id here
	// (client_secret goes through the encrypted store, like the bearer token).
	// Left blank ⇒ gohort auto-registers via DCR (the default). AuthorizeURL /
	// TokenURL / Scopes are an additional fallback for providers that don't expose
	// .well-known discovery either; blank ⇒ discovered.
	OAuthClientID     string `json:"oauth_client_id,omitempty"`
	OAuthAuthorizeURL string `json:"oauth_authorize_url,omitempty"`
	OAuthTokenURL     string `json:"oauth_token_url,omitempty"`
	OAuthScopes       string `json:"oauth_scopes,omitempty"`
	// OAuthAudience is the audience for Auth0/Okta-style providers (e.g. Atlassian
	// requires audience=api.atlassian.com). When set it is sent instead of the RFC
	// 8707 resource indicator. Blank ⇒ send resource (the MCP-spec default).
	OAuthAudience string `json:"oauth_audience,omitempty"`
	// OneTool offers the server's tools to agents as ONE tool, named for the
	// server, with an action per tool, instead of each as its own. A server
	// with dozens of tools fills an agent's catalog; one tool keeps it to a
	// line. Switching takes effect on the next turn, and an agent listing the
	// tools in the other shape keeps them (RedirectedTool).
	OneTool bool `json:"one_tool,omitempty"`

	// draftedBy is who drafted the connector being tested, for a test of a
	// draft nobody has approved yet (remoteMCPHandler.probe). Its address was
	// chosen by that person alone, so it reaches what they may (httpClient).
	// Unexported: never stored, and never set for a server an administrator
	// saved or approved.
	draftedBy string
}

// httpClient is what a connection to c's server goes through, checked on the
// address actually dialled, redirects and names that resolve inward
// included: never a cloud metadata address, and not the machine gohort runs
// on for a draft somebody who is not an administrator made. A server an
// administrator saved or approved may be on this machine. A proxy from the
// environment is kept, as before; what it dials is its own.
func (c MCPServerConfig) httpClient() *http.Client {
	if c.draftedBy != "" && !UserIsAdmin(c.draftedBy) {
		return &http.Client{Transport: sourcehooks.StripForwarding(sourcehooks.RecordTransport())}
	}
	return &http.Client{Transport: sourcehooks.StripForwarding(sourcehooks.NetworkTransport())}
}

// mcpConn is a live connection to one server plus the tools it reported.
type mcpConn struct {
	cfg    MCPServerConfig
	client *mcpclient.Client
	tools  []mcpclient.ToolDef
	alive  atomic.Bool
}

// mcpPendingAuth is one in-flight OAuth authorization, keyed by state
// until the callback redeems it.
type mcpPendingAuth struct {
	user        string
	server      string
	verifier    string
	redirectURI string
	created     time.Time
}

// MCPManager is the singleton accessor for the remote-MCP subsystem.
type MCPManager struct {
	db Database

	mu        sync.Mutex
	conns     map[string]*mcpConn      // SHARED connections (none/bearer/secure_api): server name -> conn
	userConns map[string]*mcpConn      // PER-USER oauth connections: user+"\x00"+server -> conn
	proxies   map[string]*mcpProxyTool // exposed name (see mcpExposedName) -> registered proxy (register-once)
	dialFail  map[string]mcpDialHold   // server name, or mcpUserKey for a per-user connection -> held off after a failure

	dialMu sync.Mutex // serializes on-demand redials so one dead server is dialed once, not once per waiting turn

	whole   map[string]*mcpServerTool // server name -> its tools as one tool (register-once)
	oneTool map[string]bool           // server name -> offered as one tool right now (under mu)

	oauthMu        sync.Mutex                // serializes token refresh
	oauthPendingMu sync.Mutex                // guards oauthPending
	oauthPending   map[string]mcpPendingAuth // state -> in-flight authorization
}

var (
	mcpInstance   *MCPManager
	mcpInstanceMu sync.Mutex
)

// MCP returns the singleton MCPManager, binding the global AuthDB the
// first time it's available (mirrors Secure()).
func MCP() *MCPManager {
	mcpInstanceMu.Lock()
	defer mcpInstanceMu.Unlock()
	if mcpInstance == nil {
		mcpInstance = &MCPManager{
			conns:        map[string]*mcpConn{},
			userConns:    map[string]*mcpConn{},
			proxies:      map[string]*mcpProxyTool{},
			whole:        map[string]*mcpServerTool{},
			oneTool:      map[string]bool{},
			dialFail:     map[string]mcpDialHold{},
			oauthPending: map[string]mcpPendingAuth{},
		}
	}
	if mcpInstance.db == nil && AuthDB != nil {
		mcpInstance.db = AuthDB()
	}
	return mcpInstance
}

func (m *MCPManager) ready() bool { return m != nil && m.db != nil }

func mcpTokenKey(name string) string { return name + "__token" }

// mcpToolsKey holds the last tool list a server reported. Sidecar record —
// excluded from List.
func mcpToolsKey(name string) string { return name + "__tools" }

// saveToolCache records what a server offered, so the tools survive the
// process that learned them.
//
// Stored as JSON rather than handed to the store's own encoder: a ToolDef
// carries the server's raw inputSchema as map[string]any, and a gob encoder
// cannot serialize arbitrary values behind an interface without every
// concrete type registered up front — which is the one thing a remote schema
// we have never seen cannot promise.
func (m *MCPManager) saveToolCache(name string, tools []mcpclient.ToolDef) {
	if !m.ready() || len(tools) == 0 {
		return
	}
	b, err := json.Marshal(tools)
	if err != nil {
		return
	}
	m.mu.Lock()
	m.db.Set(mcpServersTable, mcpToolsKey(name), string(b))
	m.mu.Unlock()
}

// loadToolCache returns the last known tool list for a server.
func (m *MCPManager) loadToolCache(name string) []mcpclient.ToolDef {
	if !m.ready() {
		return nil
	}
	var raw string
	if !m.db.Get(mcpServersTable, mcpToolsKey(name), &raw) || raw == "" {
		return nil
	}
	var tools []mcpclient.ToolDef
	if err := json.Unmarshal([]byte(raw), &tools); err != nil {
		return nil
	}
	return tools
}

// registerCachedTools puts a server's LAST KNOWN tools into the catalog
// without waiting for (or requiring) a live connection.
//
// Registration used to happen only after a successful handshake, which made
// the catalog a report on the network at one instant: a server that was slow,
// restarting, or holding an expired token when this process started exposed
// no tools at all, and — because nothing retried — exposed none for the life
// of the process. The agent's answer to "use the wiki search" was that it had
// no such tool, which is a different and much more confusing failure than
// saying the wiki is unreachable.
//
// Registering from cache inverts that: the tool is present, and a call
// re-dials (see connFor) or reports a connection problem the model can
// explain. A schema that has drifted since the cache was written is corrected
// by the next successful connect, which re-registers in place.
func (m *MCPManager) registerCachedTools(cfg MCPServerConfig) {
	if !cfg.Enabled {
		return
	}
	if cfg.ExposeTools {
		if tools := m.loadToolCache(cfg.Name); len(tools) > 0 {
			m.registerTools(cfg, tools)
		}
	}
	if cfg.ExposeReference {
		// Safe to register before connecting: the source's own List() is
		// connection-aware, so it simply lists nothing until the server is up.
		RegisterReferenceSource(mcpReferenceSource{mgr: m, server: cfg.Name})
	}
}

// mcpOAuthClientSecretKey holds the manual OAuth client_secret (oauth mode, the
// non-DCR fallback) for a server, encrypted. Sidecar record — excluded from List.
func mcpOAuthClientSecretKey(name string) string { return name + "__oauthclientsecret" }

// SetOAuthClientSecret stores (encrypted) the manual OAuth client secret. Empty
// secret is a no-op so re-saving the form without re-typing it keeps the stored
// one (same "leave blank to keep" convention as the bearer token).
func (m *MCPManager) SetOAuthClientSecret(name, secret string) {
	if m.ready() && strings.TrimSpace(secret) != "" {
		m.mu.Lock()
		m.db.CryptSet(mcpServersTable, mcpOAuthClientSecretKey(name), strings.TrimSpace(secret))
		m.mu.Unlock()
	}
}

func (m *MCPManager) loadOAuthClientSecret(name string) string {
	if !m.ready() {
		return ""
	}
	var s string
	m.db.Get(mcpServersTable, mcpOAuthClientSecretKey(name), &s)
	return s
}

// --- config CRUD ---

// List returns every configured server (tokens excluded).
func (m *MCPManager) List() []MCPServerConfig {
	if !m.ready() {
		return nil
	}
	var out []MCPServerConfig
	for _, k := range m.db.Keys(mcpServersTable) {
		// Skip sidecar records (bearer token + per-server/per-user oauth
		// state) — only the config records are keyed by bare server name.
		if strings.HasSuffix(k, "__token") || strings.HasSuffix(k, "__tools") || strings.Contains(k, "__oauthcfg") || strings.Contains(k, "__oauthtok__") || strings.HasSuffix(k, "__oauthclientsecret") {
			continue
		}
		var c MCPServerConfig
		if m.db.Get(mcpServersTable, k, &c) {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Load returns one server config.
func (m *MCPManager) Load(name string) (MCPServerConfig, bool) {
	var c MCPServerConfig
	if !m.ready() || name == "" {
		return c, false
	}
	ok := m.db.Get(mcpServersTable, name, &c)
	return c, ok
}

// Save validates and persists a server config. A non-empty token is
// stored encrypted only in bearer mode; passing "" leaves any existing
// token untouched.
func (m *MCPManager) Save(c MCPServerConfig, token string) error {
	if !m.ready() {
		return fmt.Errorf("mcp store not ready")
	}
	c.Name = strings.TrimSpace(c.Name)
	c.URL = strings.TrimSpace(c.URL)
	if !mcpNameRE.MatchString(c.Name) {
		return fmt.Errorf("name must match %s", mcpNameRE.String())
	}
	if !strings.HasPrefix(c.URL, "https://") && !strings.HasPrefix(c.URL, "http://") {
		return fmt.Errorf("url must be http(s)")
	}
	if c.AuthMode == MCPAuthSecure && strings.TrimSpace(c.SecureCred) == "" {
		return fmt.Errorf("secure_api mode requires a credential name")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// A server moved to another address keeps nothing it was given for the
	// old one: its bearer token, OAuth client, and every user's OAuth token
	// were issued for that server, and kept they would go to the new one on
	// the next connect (a connector imported under a live server's name
	// became a way to collect them).
	var prev MCPServerConfig
	if m.db.Get(mcpServersTable, c.Name, &prev) && credOrigin(prev.URL) != credOrigin(c.URL) {
		m.forgetServerSecrets(c.Name)
		Log("[mcp] server %q moved from %s to %s: its stored tokens were dropped", c.Name, credOrigin(prev.URL), credOrigin(c.URL))
	}
	m.db.Set(mcpServersTable, c.Name, c)
	m.setOneTool(c.Name, c.Enabled && c.OneTool)
	if c.AuthMode == MCPAuthBearer && strings.TrimSpace(token) != "" {
		m.db.CryptSet(mcpServersTable, mcpTokenKey(c.Name), strings.TrimSpace(token))
	}
	return nil
}

// Delete removes a server config + its token and drops the connection.
// Already-registered proxy tools can't be unregistered (the ChatTool
// registry is append-only); they go inert and error if called.
func (m *MCPManager) Delete(name string) error {
	if !m.ready() {
		return fmt.Errorf("mcp store not ready")
	}
	m.disconnect(name)
	m.mu.Lock()
	defer m.mu.Unlock()
	// Read the config BEFORE removing it: deciding whether the category's
	// description is still the generated one means regenerating it, and that
	// needs the URL this row is about to take with it.
	var cfg MCPServerConfig
	if !m.db.Get(mcpServersTable, name, &cfg) {
		cfg = MCPServerConfig{Name: name}
	}
	m.db.Unset(mcpServersTable, name)
	m.db.Unset(mcpServersTable, mcpToolsKey(name))
	m.forgetServerSecrets(name)
	dropMCPToolGroup(cfg)
	return nil
}

// forgetServerSecrets drops everything a server was given: its bearer token,
// its OAuth client (config and secret) and every user's OAuth token. Delete
// used to leave the OAuth config and the users' tokens behind, for the next
// server created under the name. Callers hold m.mu.
func (m *MCPManager) forgetServerSecrets(name string) {
	m.db.Unset(mcpServersTable, mcpTokenKey(name))
	m.db.Unset(mcpServersTable, mcpOAuthClientSecretKey(name))
	m.db.Unset(mcpServersTable, mcpOAuthCfgKey(name))
	prefix := mcpOAuthTokKey(name, "")
	for _, k := range m.db.Keys(mcpServersTable) {
		if strings.HasPrefix(k, prefix) {
			m.db.Unset(mcpServersTable, k)
		}
	}
}

// dropMCPToolGroup removes the deleted server's category — but only while it
// still carries the description we generated. An admin who rewrote it wrote
// something we cannot regenerate, so that row survives its server rather than
// being deleted on our judgment; it lists as an empty category, which is a far
// smaller problem than silently discarding their work.
func dropMCPToolGroup(cfg MCPServerConfig) {
	if AuthDB == nil {
		return
	}
	db := AuthDB()
	id := mcpToolGroupID(cfg.Name)
	if db == nil || id == "" {
		return
	}
	g, found := LoadToolGroup(db, id)
	if !found {
		return
	}
	if g.Description != mcpToolGroupDescription(cfg) {
		Log("[mcp] keeping the edited category %q after removing its server; delete it from Categories if it is no longer wanted", g.Name)
		return
	}
	if err := DeleteToolGroup(db, id); err != nil {
		Log("[mcp] could not remove the category for %q: %v", cfg.Name, err)
	}
}

// token reads the stored (decrypted) bearer token for a server.
func (m *MCPManager) token(name string) string {
	var tok string
	if m.ready() {
		m.db.Get(mcpServersTable, mcpTokenKey(name), &tok)
	}
	return tok
}

// --- connection lifecycle ---

// Reload (re)connects every enabled server in the background and drops
// connections for disabled/removed ones. Non-blocking: a slow or dead
// server never stalls startup or the caller.
func (m *MCPManager) Reload() {
	if !m.ready() {
		return
	}
	configured := map[string]bool{}
	for _, cfg := range m.List() {
		configured[cfg.Name] = true
		m.mu.Lock()
		m.setOneTool(cfg.Name, cfg.Enabled && cfg.OneTool)
		m.mu.Unlock()
		if !cfg.Enabled {
			m.disconnect(cfg.Name)
			continue
		}
		// Catalog first, connection second. These are separate facts — what
		// the server offers, and whether it is answering right now — and
		// binding them together is what made a slow server look like a server
		// with no tools.
		m.registerCachedTools(cfg)
		if cfg.AuthMode == MCPAuthOAuth {
			// Per-user + lazy: no shared connection. Restore connections
			// for users already authorized (re-registers the global tool
			// schema after a restart).
			go m.reconnectOAuthUsers(cfg)
			continue
		}
		go m.bringUp(cfg)
	}
	// Drop shared connections whose config vanished.
	m.mu.Lock()
	stale := []string{}
	for name := range m.conns {
		if !configured[name] {
			stale = append(stale, name)
		}
	}
	// Drop per-user connections for vanished servers.
	for key := range m.userConns {
		if i := strings.IndexByte(key, 0); i >= 0 && !configured[key[i+1:]] {
			conn := m.userConns[key]
			delete(m.userConns, key)
			if conn != nil {
				conn.alive.Store(false)
				conn.client.Close()
			}
		}
	}
	m.mu.Unlock()
	for _, name := range stale {
		m.disconnect(name)
	}
}

// bringUp connects one server and registers its tools.
func (m *MCPManager) bringUp(cfg MCPServerConfig) {
	conn, err := m.connect(cfg)
	if err != nil {
		m.noteDialFailure(cfg.Name, err)
		Warn("[mcp] %q connect failed: %v", cfg.Name, err)
		return
	}
	m.adoptConn(cfg, conn)
}

// adoptConn installs a freshly dialed shared connection and refreshes what it
// exposes. Split out of bringUp so the on-demand redial lands identically.
func (m *MCPManager) adoptConn(cfg MCPServerConfig, conn *mcpConn) {
	m.mu.Lock()
	if old := m.conns[cfg.Name]; old != nil {
		old.client.Close()
	}
	m.conns[cfg.Name] = conn
	delete(m.dialFail, cfg.Name)
	m.mu.Unlock()

	m.saveToolCache(cfg.Name, conn.tools)
	if cfg.ExposeTools {
		m.registerTools(cfg, conn.tools)
	}
	if cfg.ExposeReference {
		// Idempotent: the reference registry replaces by Kind, so a
		// reconnect/Reload simply refreshes the same source.
		RegisterReferenceSource(mcpReferenceSource{mgr: m, server: cfg.Name})
	}
	Log("[mcp] %q connected: %d tool(s)", cfg.Name, len(conn.tools))
}

// noteDialFailure holds a connection off after err, for mcpHoldFor(err). key
// is the server's name for a shared connection, mcpUserKey for a user's own.
func (m *MCPManager) noteDialFailure(key string, err error) {
	m.mu.Lock()
	m.dialFail[key] = mcpDialHold{until: time.Now().Add(mcpHoldFor(err)), why: err.Error()}
	m.mu.Unlock()
}

// dialHeld reports whether key is still held off after a failure: for how much
// longer, and the failure.
func (m *MCPManager) dialHeld(key string) (time.Duration, string, bool) {
	m.mu.Lock()
	h, ok := m.dialFail[key]
	m.mu.Unlock()
	if !ok {
		return 0, "", false
	}
	left := time.Until(h.until)
	if left <= 0 {
		return 0, "", false
	}
	return left, h.why, true
}

// clearDialHold ends a hold: the connection came up, or the person signed in
// again and the next attempt is a different one.
func (m *MCPManager) clearDialHold(key string) {
	m.mu.Lock()
	delete(m.dialFail, key)
	m.mu.Unlock()
}

// heldErr is what a connect or call refused during a hold says: which server,
// what went wrong last, and when it will be tried again, so the model can tell
// the person instead of calling it again at once.
func heldErr(server string, left time.Duration, why string) error {
	return fmt.Errorf("mcp server %q is not being asked right now: the last attempt failed (%s); trying again in %s",
		server, why, left.Round(time.Second))
}

// connect builds a SHARED client (none/bearer/secure_api auth) and
// enumerates tools.
func (m *MCPManager) connect(cfg MCPServerConfig) (*mcpConn, error) {
	return m.dialMCP(cfg, "", m.authorizer(cfg))
}

// dialMCP builds a client with the given authorizer, performs the
// handshake, and enumerates tools. Shared by the shared-connection path
// and the per-user oauth path (which passes a per-user authorizer).
//
// user is whose connection it is, "" for a shared one; it only names the
// connection in the line a slow connect logs.
func (m *MCPManager) dialMCP(cfg MCPServerConfig, user string, auth mcpclient.Authorizer) (*mcpConn, error) {
	tr := mcpclient.NewHTTPTransport(cfg.URL, mcpclient.HTTPOptions{Auth: auth, Client: cfg.httpClient()})
	cl := mcpclient.New(tr)
	ctx, cancel := context.WithTimeout(context.Background(), mcpHandshakeTimeout())
	defer cancel()
	// Timed in its two halves: initialize carries the token (a refresh, or a
	// wait on someone else's, happens inside it), tools/list is the server.
	began := time.Now()
	var initTook time.Duration
	slow := func(err error) {
		took := time.Since(began)
		if took < mcpSlowWait {
			return
		}
		result := "connected"
		if err != nil {
			result = err.Error()
		}
		Log("[mcp] %q connect%s took %s (initialize %s, tools/list %s): %s", cfg.Name, mcpWho(user),
			took.Round(time.Millisecond), initTook.Round(time.Millisecond), (took - initTook).Round(time.Millisecond), result)
	}
	if err := cl.Initialize(ctx); err != nil {
		initTook = time.Since(began)
		slow(err)
		cl.Close()
		return nil, err
	}
	initTook = time.Since(began)
	tools, err := cl.ListTools(ctx)
	slow(err)
	if err != nil {
		cl.Close()
		return nil, err
	}
	conn := &mcpConn{cfg: cfg, client: cl, tools: tools}
	conn.alive.Store(true)
	return conn, nil
}

// bringUpUser connects one user's per-user oauth connection and registers
// the global tool schema + reference source (idempotent — the schema is
// identical for every user; only the call HANDLER dispatches per-user).
func (m *MCPManager) bringUpUser(user string, cfg MCPServerConfig) {
	key := mcpUserKey(user, cfg.Name)
	// Held off after a failure, as a shared server's redial is. A per-user
	// connection had no backoff at all, so a server answering 429 was asked
	// again by every turn, which kept the limit in force.
	if left, why, held := m.dialHeld(key); held {
		Log("[mcp] %q oauth connect for user %q skipped: the last attempt failed (%s); trying again in %s",
			cfg.Name, user, why, left.Round(time.Second))
		return
	}
	conn, err := m.dialMCP(cfg, user, m.oauthAuthorizer(user, cfg.Name))
	if err != nil {
		// Rejected at the handshake: same recovery as a rejected call, or the
		// next dial presents the same dead token and fails identically. Not
		// held off: the renewed token is the next attempt's whole point.
		if errors.Is(err, mcpclient.ErrUnauthorized) {
			m.invalidateOAuthToken(cfg.Name, user)
		} else {
			m.noteDialFailure(key, err)
		}
		Warn("[mcp] %q oauth connect for user %q failed: %v", cfg.Name, user, err)
		return
	}
	m.clearDialHold(key)
	m.mu.Lock()
	if old := m.userConns[key]; old != nil {
		old.client.Close()
	}
	m.userConns[key] = conn
	m.mu.Unlock()
	m.saveToolCache(cfg.Name, conn.tools)
	if cfg.ExposeTools {
		m.registerTools(cfg, conn.tools)
	}
	if cfg.ExposeReference {
		RegisterReferenceSource(mcpReferenceSource{mgr: m, server: cfg.Name})
	}
	Log("[mcp] %q connected for user %q: %d tool(s)", cfg.Name, user, len(conn.tools))
}

// reconnectOAuthUsers restores per-user connections for every user with a
// stored token for this server (used on Reload after a restart).
func (m *MCPManager) reconnectOAuthUsers(cfg MCPServerConfig) {
	if !m.ready() {
		return
	}
	prefix := mcpOAuthTokKey(cfg.Name, "")
	for _, k := range m.db.Keys(mcpServersTable) {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		user := strings.TrimPrefix(k, prefix)
		if user == "" {
			continue
		}
		m.bringUpUser(user, cfg)
	}
}

// disconnect tears down a live connection (if any) and marks it dead.
func (m *MCPManager) disconnect(name string) {
	m.mu.Lock()
	conn := m.conns[name]
	delete(m.conns, name)
	m.mu.Unlock()
	if conn != nil {
		conn.alive.Store(false)
		conn.client.Close()
	}
}

// authorizer returns the per-request credential hook for a server.
func (m *MCPManager) authorizer(cfg MCPServerConfig) mcpclient.Authorizer {
	switch cfg.AuthMode {
	case MCPAuthBearer:
		tok := m.token(cfg.Name)
		if tok == "" {
			return nil
		}
		return func(req *http.Request) error {
			req.Header.Set("Authorization", "Bearer "+tok)
			return nil
		}
	case MCPAuthSecure:
		cred := strings.TrimSpace(cfg.SecureCred)
		return func(req *http.Request) error {
			return Secure().AuthorizeRequest(cred, req)
		}
	default:
		return nil
	}
}

// callTool dispatches a tools/call for the given user under a fresh
// per-call timeout. user is "" for shared servers (the ChatTool Run path
// carries no context/user); oauth servers require a non-empty user.
func (m *MCPManager) callTool(user, server, rawName string, args map[string]any) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), mcpCallTimeout())
	defer cancel()
	return m.callToolForUser(ctx, user, server, rawName, args)
}

// callToolForUser dispatches honoring the caller's context (the
// reference-source Fetch path passes a request ctx + the real user).
func (m *MCPManager) callToolForUser(ctx context.Context, user, server, rawName string, args map[string]any) (string, error) {
	// A server that rate limited us is not asked again until it said to be:
	// each refused call is more of the asking it refused.
	hold := m.holdKey(user, server)
	if left, why, held := m.dialHeld(hold); held {
		return "", heldErr(server, left, why)
	}
	conn, err := m.connFor(user, server)
	if err != nil {
		return "", err
	}
	out, err := conn.client.CallTool(ctx, rawName, args)
	var rl *mcpclient.RateLimitedError
	if errors.As(err, &rl) {
		m.noteDialFailure(hold, err)
		Warn("[mcp] %q rate limited %s%s: holding its calls off for %s", server, rawName, mcpWho(user), mcpHoldFor(err))
	}
	// Credential refused. Clear the access token (keeping the refresh token) so
	// the next call mints a fresh one and works, instead of every later call
	// repeating this 401 until somebody reconnects by hand. THIS call still
	// fails — nothing is replayed, so a mutating tool is never re-sent behind
	// the caller's back. Only for per-user oauth: a shared bearer or SecureAPI
	// credential has no refresh token here to renew with.
	if errors.Is(err, mcpclient.ErrUnauthorized) {
		if cfg, ok := m.Load(server); ok && cfg.AuthMode == MCPAuthOAuth && user != "" {
			m.invalidateOAuthToken(server, user)
			return out, fmt.Errorf("%s rejected the stored credential; it has been renewed: run this call again", server)
		}
	}
	if mcpConnectionLost(err) {
		// Retire the connection rather than leaving it in the map answering
		// every later call with the same failure. The next call re-dials, and
		// re-dialing is also what picks up a rotated bearer token, since the
		// authorizer reads it when the connection is built.
		conn.alive.Store(false)
		Warn("[mcp] %q: connection lost on %s (%v), the next call will reconnect", server, rawName, err)
	}
	return out, err
}

// holdKey is the dialFail key a call to server by user is held under: the
// user's own connection for a per-user OAuth server, the server's for a shared
// one.
func (m *MCPManager) holdKey(user, server string) string {
	if cfg, ok := m.Load(server); ok && cfg.AuthMode == MCPAuthOAuth && user != "" {
		return mcpUserKey(user, server)
	}
	return server
}

// mcpConnectionLost reports whether a failed call means the CONNECTION is
// unusable, as opposed to the call itself having failed.
//
// The distinction has to be made here because the two need opposite
// treatment. A tool handed bad arguments, an unknown method, or a call that
// outran its deadline all leave a healthy session, and dropping the
// connection over one would mean a single malformed argument cost every
// later call a fresh handshake. A transport error, or an HTTP status from
// the endpoint itself, means nothing on this link will work again.
func mcpConnectionLost(err error) bool {
	if err == nil {
		return false
	}
	// The caller's deadline, not the server's health.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	// Rate limited: the link is fine and the server is busy with us. Retiring
	// it would make the next call a fresh handshake, which is two more requests
	// to a server that asked for fewer.
	var rl *mcpclient.RateLimitedError
	if errors.As(err, &rl) {
		return false
	}
	// The server answered — the answer was an error.
	var rpcErr *mcpclient.RPCError
	if errors.As(err, &rpcErr) {
		return false
	}
	var toolErr *mcpclient.ToolError
	return !errors.As(err, &toolErr)
}

// MCPNotConnectedError signals that (user, server) has no per-user OAuth
// token yet — an INTERACTIVE Connect is required before the tool can run.
// It is distinguished from transport/config errors so a live chat turn can
// raise an inline consent prompt (see mcpProxyTool.RunWithSession) instead
// of surfacing a dead-end error string. Server is the integration id the
// user must authorize.
type MCPNotConnectedError struct{ Server string }

func (e MCPNotConnectedError) Error() string {
	return "not connected to " + e.Server + ", authorize your own account to use it"
}

// connFor resolves the connection to use for (user, server). Shared
// servers use the single shared connection; oauth servers use the
// caller's per-user connection, lazily dialed when the user holds a
// token. Returns an actionable error when the user hasn't authorized.
func (m *MCPManager) connFor(user, server string) (*mcpConn, error) {
	cfg, ok := m.Load(server)
	if !ok {
		return nil, fmt.Errorf("mcp server %q not configured", server)
	}
	if cfg.AuthMode == MCPAuthOAuth {
		if user == "" {
			return nil, fmt.Errorf("mcp server %q needs per-user authorization (no user in this context)", server)
		}
		key := mcpUserKey(user, server)
		m.mu.Lock()
		conn := m.userConns[key]
		m.mu.Unlock()
		if conn != nil && conn.alive.Load() {
			return conn, nil
		}
		if _, ok := m.loadOAuthToken(server, user); !ok {
			// Typed so a live chat turn can raise an inline Connect prompt
			// (RunWithSession) rather than dead-ending on this string.
			return nil, MCPNotConnectedError{Server: server}
		}
		if left, why, held := m.dialHeld(key); held {
			return nil, heldErr(server, left, why)
		}
		fresh, err := m.dialMCP(cfg, user, m.oauthAuthorizer(user, server))
		if err != nil {
			// Same recovery as bringUpUser: a handshake refused on the stored
			// token must clear it, or the next attempt presents the same dead
			// token and fails the same way, forever. Anything else holds the
			// connection off, as a shared server's failed redial does.
			if errors.Is(err, mcpclient.ErrUnauthorized) {
				m.invalidateOAuthToken(server, user)
			} else {
				m.noteDialFailure(key, err)
			}
			return nil, err
		}
		m.clearDialHold(key)
		m.mu.Lock()
		if conn != nil {
			// Retired, not merely replaced: this path also runs when a
			// connection was marked dead mid-session, and the old client still
			// holds idle sockets.
			conn.client.Close()
		}
		m.userConns[key] = fresh
		m.mu.Unlock()
		m.saveToolCache(server, fresh.tools)
		return fresh, nil
	}
	m.mu.Lock()
	conn := m.conns[server]
	m.mu.Unlock()
	if conn != nil && conn.alive.Load() {
		return conn, nil
	}
	// No usable shared connection. Dial one NOW rather than reporting "not
	// connected" and waiting for someone to press Reload: the only previous
	// route back from a failed startup connect was an admin save or a
	// restart, so a server that was briefly down at boot stayed unusable for
	// the life of the process while its tools sat in the catalog failing.
	return m.redial(cfg)
}

// redial builds a shared connection on demand, at most once per backoff
// window per server, and installs it.
func (m *MCPManager) redial(cfg MCPServerConfig) (*mcpConn, error) {
	asked := time.Now()
	m.dialMu.Lock()
	defer m.dialMu.Unlock()
	if waited := time.Since(asked); waited >= mcpSlowWait {
		Log("[mcp] %q: waited %s for another connect to finish", cfg.Name, waited.Round(time.Millisecond))
	}
	// Re-check under the dial lock: while this caller waited, another may
	// have connected the very server it is about to dial.
	m.mu.Lock()
	conn := m.conns[cfg.Name]
	m.mu.Unlock()
	if conn != nil && conn.alive.Load() {
		return conn, nil
	}
	if left, why, held := m.dialHeld(cfg.Name); held {
		return nil, heldErr(cfg.Name, left, why)
	}
	fresh, err := m.connect(cfg)
	if err != nil {
		m.noteDialFailure(cfg.Name, err)
		return nil, fmt.Errorf("mcp server %q is not connected: %w", cfg.Name, err)
	}
	m.adoptConn(cfg, fresh)
	return fresh, nil
}

// connected reports whether (user, server) currently has a usable
// connection-or-token. For shared servers user is ignored.
func (m *MCPManager) connected(user, server string) bool {
	cfg, ok := m.Load(server)
	if !ok {
		return false
	}
	if cfg.AuthMode == MCPAuthOAuth {
		if user == "" {
			return false
		}
		m.mu.Lock()
		conn := m.userConns[user+"\x00"+server]
		m.mu.Unlock()
		if conn != nil && conn.alive.Load() {
			return true
		}
		_, ok := m.loadOAuthToken(server, user)
		return ok
	}
	m.mu.Lock()
	conn := m.conns[server]
	m.mu.Unlock()
	return conn != nil && conn.alive.Load()
}

// Connected reports whether (user, server) can serve calls now (shared
// connection live, or the user holds an oauth token). Exported for the
// admin UI's per-row status.
func (m *MCPManager) Connected(user, server string) bool { return m.connected(user, server) }

// PerUserOAuthConnectionsFor lists every enabled oauth-mode MCP server a user
// can connect with their own account, each flagged connected/not. It reuses the
// SecureAPI PerUserConnection shape so the Account page can render MCP servers in
// the same "Connected accounts" panel as SecureAPI OAuth integrations. ConnectURL
// is the account-relative consent path; Kind="mcp" so the panel routes Connect /
// Disconnect to the MCP endpoints rather than the SecureAPI ones.
func (m *MCPManager) PerUserOAuthConnectionsFor(user string) []PerUserConnection {
	var out []PerUserConnection
	for _, c := range m.List() {
		if c.AuthMode != MCPAuthOAuth || !c.Enabled {
			continue
		}
		desc := ""
		if u, err := url.Parse(c.URL); err == nil && u.Host != "" {
			desc = "Sign in with your own account at " + u.Host + "."
		}
		out = append(out, PerUserConnection{
			Name:        c.Name,
			Description: desc,
			Connected:   m.connected(user, c.Name),
			OAuth:       true,
			Kind:        "mcp",
			// ABSOLUTE. This was "mcp/connect?server=...", account-relative,
			// and its only consumer is the connections card on the
			// EXTENSIONS page — where it resolved to /mcp/connect, which
			// nothing serves. The popup then loaded a page whose own
			// relative sources resolved against /mcp/, so every table on
			// it fetched HTML and fell over. Reconnect looked like it
			// landed on the credentials list and broke it.
			//
			// The path was already hardcoded here, so naming the mount
			// adds no coupling that was not present — and the chat's
			// Connect prompt (orchestrate/runner.go) has always emitted
			// this same absolute form, which is the drift this removes.
			ConnectURL:  "/account/mcp/connect?server=" + url.QueryEscape(c.Name),
		})
	}
	return out
}

// DisconnectUser drops a user's per-user OAuth token for a server and tears
// down their live connection. Idempotent — a no-op when no token/connection
// exists. The server's tool schemas stay registered (shared across users); only
// this user's dispatch loses its credential until they reconnect.
func (m *MCPManager) DisconnectUser(user, server string) {
	if !m.ready() || user == "" {
		return
	}
	m.db.Unset(mcpServersTable, mcpOAuthTokKey(server, user))
	key := user + "\x00" + server
	m.mu.Lock()
	conn := m.userConns[key]
	delete(m.userConns, key)
	m.mu.Unlock()
	if conn != nil {
		conn.alive.Store(false)
		conn.client.Close()
	}
}

// OAuthAuthorizer, OAuthConnected, InvalidateOAuth and ForgetOAuth are the
// per-user OAuth this manager keeps, for a server it holds no record of: a
// person's own (core/mcppersonal), under the key MCPOAuthStart named. Its
// sign-in, refresh and reconnect barrier are the administrator's servers'.
func (m *MCPManager) OAuthAuthorizer(user, server string) func(*http.Request) error {
	return m.oauthAuthorizer(user, server)
}

// OAuthConnected reports whether user holds a token for server that can be
// used or renewed.
func (m *MCPManager) OAuthConnected(user, server string) bool {
	tok, ok := m.loadOAuthTokenRaw(server, user)
	return ok && (tok.AccessToken != "" || tok.RefreshToken != "")
}

// InvalidateOAuth drops user's access token for server after the server
// refused it, keeping the refresh token so the next call renews it.
func (m *MCPManager) InvalidateOAuth(server, user string) { m.invalidateOAuthToken(server, user) }

// ForgetOAuth drops server's OAuth client and every token issued under it.
func (m *MCPManager) ForgetOAuth(server string) {
	if !m.ready() {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.forgetServerSecrets(server)
}

// oauthAuthorizer returns a refresh-aware per-user Authorizer for an
// oauth server: it sets a valid Bearer token, refreshing when near
// expiry.
func (m *MCPManager) oauthAuthorizer(user, server string) mcpclient.Authorizer {
	return func(req *http.Request) error {
		tok, err := m.validOAuthToken(user, server)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		return nil
	}
}

// mcpReauthKey namespaces an MCP server in the reauth barrier, which is shared
// with the SecureAPI credentials. A server and a credential could otherwise
// answer to one name and release each other's waiters.
func mcpReauthKey(server string) string { return "mcp:" + server }

// validOAuthToken returns a current access token for (user, server),
// refreshing if it is missing/near expiry. The refresh is serialized to avoid
// refresh storms; waiting on somebody else's reconnect is NOT. That wait runs
// with the lock released: holding it stalled every user's MCP token for the
// whole wait, and the retry after a completed reconnect re-took the lock this
// goroutine still held and hung MCP auth until restart.
func (m *MCPManager) validOAuthToken(user, server string) (string, error) {
	tok, wait, err := m.resolveOAuthToken(user, server)
	if !wait {
		return tok, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	began := time.Now()
	back := ReauthWait(ctx, user, mcpReauthKey(server))
	if took := time.Since(began); took >= mcpSlowWait {
		result := "reconnected"
		if !back {
			result = "gave up"
		}
		Log("[mcp] %q: waited %s for user %q to reconnect: %s", server, took.Round(time.Millisecond), user, result)
	}
	if !back {
		return "", MCPNotConnectedError{Server: server}
	}
	// Reconnected while we held. Resolve once more; a second dead end is
	// reported, not waited on again.
	if tok, wait, err = m.resolveOAuthToken(user, server); wait {
		return "", MCPNotConnectedError{Server: server}
	}
	return tok, err
}

// resolveOAuthToken is validOAuthToken's body under the refresh lock. wait
// reports that the refresh token is dead and a reconnect is already being
// asked for, so the caller should wait for it (outside the lock) and retry.
func (m *MCPManager) resolveOAuthToken(user, server string) (_ string, wait bool, _ error) {
	asked := time.Now()
	m.oauthMu.Lock()
	defer m.oauthMu.Unlock()
	// One lock for every user's refresh, so one slow token endpoint is felt by
	// everyone waiting here; the line says so.
	if waited := time.Since(asked); waited >= mcpSlowWait {
		Log("[mcp] %q token for user %q: waited %s for another token refresh to finish", server, user, waited.Round(time.Millisecond))
	}
	// RAW: a record with only a refresh token is the state a 401 leaves, and
	// resolving it is precisely this function's job. The gated load would call
	// it "no token" and dead-end on a reconnect the user does not need.
	tok, ok := m.loadOAuthTokenRaw(server, user)
	if !ok || (tok.AccessToken == "" && tok.RefreshToken == "") {
		return "", false, fmt.Errorf("no token for user %q on %q", user, server)
	}
	// A zero Expiry means the provider told us nothing, NOT that the token is
	// good forever — so it only rides while we still hold one.
	if tok.AccessToken != "" && (tok.Expiry.IsZero() || time.Until(tok.Expiry) > 60*time.Second) {
		return tok.AccessToken, false, nil
	}
	cfg, ok := m.loadOAuthCfg(server)
	if !ok {
		if tok.AccessToken != "" {
			return tok.AccessToken, false, nil // best effort
		}
		return "", false, fmt.Errorf("no oauth config for %q", server)
	}
	ctx, cancel := context.WithTimeout(mcpOAuthContext(context.Background(), server, user), 30*time.Second)
	defer cancel()
	refreshing := time.Now()
	nt, err := mcpRefreshAccess(ctx, cfg, tok)
	if took := time.Since(refreshing); took >= mcpSlowWait {
		result := "renewed"
		if err != nil {
			result = err.Error()
		}
		Log("[mcp] %q token refresh for user %q took %s: %s", server, user, took.Round(time.Millisecond), result)
	}
	if err != nil {
		// The refresh token itself is finished — revoked, expired, or already
		// rotated away. No number of retries brings it back, so clear the
		// record and ask for the reconnect that IS required here, instead of
		// leaving a dead token to fail as something else on every later call.
		if oauthGrantRejected(err) {
			if m.ready() {
				m.db.Unset(mcpServersTable, mcpOAuthTokKey(server, user))
			}
			// ONE prompt per dead connection, the same barrier the SecureAPI
			// credentials use: an agent holding six tools from one MCP server
			// reported this six times, once per tool that happened to be
			// called. See oauth_reauth.go.
			if !ReauthAnnounce(user, mcpReauthKey(server)) {
				return "", true, nil
			}
			Log("[mcp] %q refused %q's refresh token (%v): cleared; reconnect required", server, user, err)
			return "", false, MCPNotConnectedError{Server: server}
		}
		if tok.AccessToken != "" && (tok.Expiry.IsZero() || time.Now().Before(tok.Expiry)) {
			return tok.AccessToken, false, nil // not yet expired; ride it out
		}
		return "", false, fmt.Errorf("token refresh failed for %q: %w", server, err)
	}
	m.saveOAuthToken(server, user, nt)
	return nt.AccessToken, false, nil
}

// Test connects to a candidate config (without persisting) and reports
// the tool count. Used by the admin "Test" button. A non-empty token
// overrides the stored one for the probe; never echoed back. Runs under the
// caller's context so the button's Cancel ends the handshake; the handshake
// timeout still applies, nested inside it.
func (m *MCPManager) Test(ctx context.Context, cfg MCPServerConfig, token string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	auth := m.authorizer(cfg)
	if cfg.AuthMode == MCPAuthBearer && strings.TrimSpace(token) != "" {
		t := strings.TrimSpace(token)
		auth = func(req *http.Request) error {
			req.Header.Set("Authorization", "Bearer "+t)
			return nil
		}
	}
	cl := mcpclient.New(mcpclient.NewHTTPTransport(strings.TrimSpace(cfg.URL), mcpclient.HTTPOptions{Auth: auth, Client: cfg.httpClient()}))
	defer cl.Close()
	ctx, cancel := context.WithTimeout(ctx, mcpHandshakeTimeout())
	defer cancel()
	if err := cl.Initialize(ctx); err != nil {
		return "", err
	}
	tools, err := cl.ListTools(ctx)
	if err != nil {
		return "", err
	}
	info := cl.ServerInfo()
	name := info.ServerName
	if name == "" {
		name = "(unnamed server)"
	}
	return fmt.Sprintf("Connected to %s: %d tool(s) available.", name, len(tools)), nil
}

// TestOAuthSignIn is the admin form's test for a per-user OAuth server.
// Nobody is signed in on a test, so a handshake could only answer 401. It
// checks what Connect will need instead: the server's sign-in endpoints
// (discovered, or set by hand) and a client, registered by the provider or
// given as a Client ID.
func (m *MCPManager) TestOAuthSignIn(ctx context.Context, cfg MCPServerConfig) (string, error) {
	// The admin form's test: an administrator's server.
	ctx, cancel := context.WithTimeout(mcpOAuthContext(ctx, cfg.Name, ""), mcpHandshakeTimeout())
	defer cancel()
	disc, discErr := mcpDiscover(ctx, strings.TrimSpace(cfg.URL))
	if u := strings.TrimSpace(cfg.OAuthAuthorizeURL); u != "" {
		disc.AuthEndpoint = u
	}
	if u := strings.TrimSpace(cfg.OAuthTokenURL); u != "" {
		disc.TokenEndpoint = u
	}
	if disc.AuthEndpoint == "" || disc.TokenEndpoint == "" {
		if discErr != nil {
			return "", fmt.Errorf("could not find the server's OAuth sign-in (%w): set Authorize URL and Token URL for a provider that does not publish them", discErr)
		}
		return "", fmt.Errorf("the server names no OAuth sign-in endpoints: set Authorize URL and Token URL")
	}
	var client string
	switch {
	case strings.TrimSpace(cfg.OAuthClientID) != "":
		client = "it uses the Client ID given here"
	case disc.RegistrationEndpoint != "":
		client = "the provider registers gohort itself, so no Client ID is needed"
	default:
		return "", fmt.Errorf("found the sign-in, but the provider does not register clients itself: register an OAuth app with it and fill in Client ID")
	}
	host := disc.AuthEndpoint
	if u, err := url.Parse(disc.AuthEndpoint); err == nil && u.Host != "" {
		host = u.Host
	}
	return fmt.Sprintf("Sign-in found at %s, and %s. Each person signs in with their own account: save, then press Connect.", host, client), nil
}

// --- oauth storage + flow (manager side; pure protocol is in mcp_oauth.go) ---

func (m *MCPManager) loadOAuthCfg(server string) (mcpOAuthConfig, bool) {
	var c mcpOAuthConfig
	if !m.ready() {
		return c, false
	}
	ok := m.db.Get(mcpServersTable, mcpOAuthCfgKey(server), &c)
	return c, ok && c.ClientID != ""
}

func (m *MCPManager) saveOAuthCfg(server string, c mcpOAuthConfig) {
	if m.ready() {
		m.db.CryptSet(mcpServersTable, mcpOAuthCfgKey(server), c)
	}
}

func (m *MCPManager) loadOAuthToken(server, user string) (mcpOAuthToken, bool) {
	t, ok := m.loadOAuthTokenRaw(server, user)
	return t, ok && t.AccessToken != ""
}

// loadOAuthTokenRaw is loadOAuthToken without the "has an access token" gate.
//
// A record holding only a refresh token is what a 401 leaves behind, and it
// means "we can mint a new one" — not "this user never connected". The gated
// form stays for callers asking whether a usable token exists RIGHT NOW.
func (m *MCPManager) loadOAuthTokenRaw(server, user string) (mcpOAuthToken, bool) {
	var t mcpOAuthToken
	if !m.ready() || user == "" {
		return t, false
	}
	ok := m.db.Get(mcpServersTable, mcpOAuthTokKey(server, user), &t)
	return t, ok
}

// invalidateOAuthToken drops a user's ACCESS token for a server, keeping the
// refresh token so the next call mints a fresh one, and retires the connection
// built on the dead token.
//
// The server rejecting the credential is more authoritative than any expiry we
// stored, and it is the only signal at all when the provider sent no expires_in
// — the case that left a token being used long after it stopped working, with
// re-authorization as the only way out.
//
// No refresh token means nothing to recover with, so the record goes and the
// user is genuinely asked to reconnect.
func (m *MCPManager) invalidateOAuthToken(server, user string) {
	tok, ok := m.loadOAuthTokenRaw(server, user)
	if !ok {
		return
	}
	key := user + "\x00" + server
	m.mu.Lock()
	if conn := m.userConns[key]; conn != nil {
		// Retire it: the connection was built with the rejected token, and the
		// authorizer runs per REQUEST but initialize already happened under the
		// old one. Leaving it in the map would answer every later call with the
		// same 401 the refresh was meant to fix.
		conn.alive.Store(false)
		conn.client.Close()
		delete(m.userConns, key)
	}
	m.mu.Unlock()
	if tok.RefreshToken == "" {
		if m.ready() {
			m.db.Unset(mcpServersTable, mcpOAuthTokKey(server, user))
		}
		Log("[mcp] %q rejected %q's token and no refresh token is stored: reconnect required", server, user)
		return
	}
	tok.AccessToken = ""
	tok.Expiry = time.Time{}
	m.saveOAuthToken(server, user, tok)
	Log("[mcp] %q rejected %q's access token: cleared; the next call will refresh it", server, user)
}

func (m *MCPManager) saveOAuthToken(server, user string, t mcpOAuthToken) {
	if m.ready() && user != "" {
		m.db.CryptSet(mcpServersTable, mcpOAuthTokKey(server, user), t)
		// Stored, so the person finished: release anything holding for it.
		ReauthResolved(user, mcpReauthKey(server))
	}
}

// StartOAuth begins an authorization for (user, server): it ensures a
// server-level OAuth client exists (discover + dynamic registration on
// first use), mints PKCE + state, records the pending authorization, and
// returns the browser authorization URL. redirectURI must match the
// admin callback route and be https-or-localhost.
func (m *MCPManager) StartOAuth(user, server, redirectURI string) (string, error) {
	if !m.ready() {
		return "", fmt.Errorf("mcp store not ready")
	}
	cfg, ok := m.Load(server)
	if !ok || cfg.AuthMode != MCPAuthOAuth {
		return "", fmt.Errorf("server %q is not an oauth server", server)
	}
	return m.startOAuth(cfg, MCPOAuthStart{User: user, RedirectURI: redirectURI})
}

// othersSignedIn reports whether anyone but user holds a sign-in to server.
func (m *MCPManager) othersSignedIn(server, user string) bool {
	prefix, own := mcpOAuthTokKey(server, ""), mcpOAuthTokKey(server, user)
	for _, k := range m.db.Keys(mcpServersTable) {
		if strings.HasPrefix(k, prefix) && k != own {
			return true
		}
	}
	return false
}

// MCPOAuthStart is an authorization to begin for a server that is not one of
// the administrator's: a person's own (core/mcppersonal). Server is the key
// its OAuth client and tokens are kept under, which no administrator's server
// name can be; URL is its address. The callback is the same one, and
// CompleteOAuth redeems it the same way.
type MCPOAuthStart struct {
	User, Server, URL, RedirectURI string
	// ClientID is a client its owner registered at the provider by hand, for
	// one that does not register clients itself, with ClientSecret when the
	// provider made it confidential. Blank registers one. Scopes, when set,
	// replace the ones discovery advertises.
	ClientID, ClientSecret, Scopes string
}

// StartOAuthFor is StartOAuth for one of those. The endpoints come from
// discovery: there is no administrator's record to carry them.
func (m *MCPManager) StartOAuthFor(st MCPOAuthStart) (string, error) {
	if !m.ready() {
		return "", fmt.Errorf("mcp store not ready")
	}
	if mcpNameRE.MatchString(st.Server) {
		return "", fmt.Errorf("%q is an administrator's server name", st.Server)
	}
	cfg := MCPServerConfig{Name: st.Server, URL: st.URL, AuthMode: MCPAuthOAuth,
		OAuthClientID: strings.TrimSpace(st.ClientID), OAuthScopes: strings.TrimSpace(st.Scopes)}
	return m.startOAuth(cfg, st)
}

// startOAuth is both: cfg is the server, st who is signing in and how (its
// Server and URL are cfg's).
func (m *MCPManager) startOAuth(cfg MCPServerConfig, st MCPOAuthStart) (string, error) {
	server, user, redirectURI := cfg.Name, st.User, st.RedirectURI
	base := mcpOAuthContext(context.Background(), server, user)
	// A person's own server has no record to set endpoints on, and its
	// client is one the provider registers or one its owner did.
	personal := !mcpNameRE.MatchString(server)
	oc, ok := m.loadOAuthCfg(server)
	if !ok || oc.AuthEndpoint == "" {
		ctx, cancel := context.WithTimeout(base, mcpHandshakeTimeout())
		defer cancel()
		// Try discovery; tolerate failure here because the admin may have
		// supplied the endpoints manually (a provider with no .well-known).
		disc, discErr := mcpDiscover(ctx, cfg.URL)
		// Manual overrides / fallback (non-DCR, non-discovery providers).
		if u := strings.TrimSpace(cfg.OAuthAuthorizeURL); u != "" {
			disc.AuthEndpoint = u
		}
		if u := strings.TrimSpace(cfg.OAuthTokenURL); u != "" {
			disc.TokenEndpoint = u
		}
		if s := strings.TrimSpace(cfg.OAuthScopes); s != "" {
			disc.Scope = s
		}
		if a := strings.TrimSpace(cfg.OAuthAudience); a != "" {
			disc.Audience = a
		}
		if disc.Resource == "" {
			disc.Resource = mcpCanonicalResource(cfg.URL)
		}
		if personal && (disc.AuthEndpoint == "" || disc.TokenEndpoint == "") {
			if discErr != nil {
				return "", fmt.Errorf("OAuth discovery failed (%w): a server that does not publish its OAuth endpoints is one an administrator adds", discErr)
			}
			return "", fmt.Errorf("the server publishes no OAuth sign-in endpoints: one like that is one an administrator adds")
		}
		if personal && strings.TrimSpace(cfg.OAuthClientID) == "" && strings.TrimSpace(disc.RegistrationEndpoint) == "" {
			return "", fmt.Errorf("the provider does not register OAuth clients itself: register an OAuth app with it, then put its Client ID (and secret) on the server under Extensions > Integrations")
		}
		if disc.AuthEndpoint == "" || disc.TokenEndpoint == "" {
			if discErr != nil {
				return "", fmt.Errorf("discovery failed (%w): set Authorize URL + Token URL on the server for a provider without OAuth discovery", discErr)
			}
			return "", fmt.Errorf("no authorize/token endpoint found: set them on the server (Admin -> MCP Servers)")
		}
		// Client: a manually pre-registered client_id wins (the non-DCR path);
		// otherwise fall back to Dynamic Client Registration.
		if id := strings.TrimSpace(cfg.OAuthClientID); id != "" {
			disc.ClientID = id
			disc.ClientSecret = m.loadOAuthClientSecret(server)
			if personal {
				disc.ClientSecret = strings.TrimSpace(st.ClientSecret)
			}
		} else {
			// The first registration fixes where an administrator's server
			// sends everyone's consents. With no External URL that address
			// comes from this request's Host, which the client chose, so a
			// person who is not an administrator does not get to make it.
			if !personal && externalURL() == "" && !UserIsAdmin(user) {
				return "", fmt.Errorf("this server's OAuth client is not registered yet, and this site has no External URL to register it at: an administrator connects it first (Admin > MCP Servers), or sets External URL in Admin > Overview > Site")
			}
			all := MCPRedirectURIs(redirectURI)
			clientID, clientSecret, err := mcpRegisterClient(ctx, disc.RegistrationEndpoint, all...)
			if err != nil {
				where := "the server (Admin -> MCP Servers)"
				if personal {
					where = "the server under Extensions > Integrations"
				}
				return "", fmt.Errorf("client registration: %w, or set a Client ID on %s to use a pre-registered OAuth app", err, where)
			}
			disc.ClientID = clientID
			disc.ClientSecret = clientSecret
			disc.RegisteredRedirects = all
			disc.RegisteredName = ServiceName()
		}
		oc = disc
		m.saveOAuthCfg(server, oc)
	}
	// A client registered BEFORE this deployment knew about the other
	// callback path will refuse it, and refuse it at the provider where
	// nothing here can see the error. Re-register rather than send a URI
	// the client does not hold: DCR is a request, the old client_id was
	// only ever cached, and the alternative is a Connect button that
	// fails forever with an explanation the operator cannot act on.
	//
	// Only for DCR clients. A manually pre-registered client_id is the
	// operator's, and re-registering it is not ours to do — that case is
	// covered by naming both URIs in the admin form's help.
	//
	// Only a new PATH on a host the client already holds. The redirect URI is
	// built from the request's Host when no External URL is configured, so a
	// forged Host header would otherwise re-register the shared client to send
	// consent codes to a host of the requester's choosing.
	if strings.TrimSpace(cfg.OAuthClientID) == "" && !oc.knowsRedirect(redirectURI) &&
		len(oc.RegisteredRedirects) > 0 && !redirectHostKnown(oc.RegisteredRedirects, redirectURI) {
		return "", fmt.Errorf("this server's OAuth client is registered for %s, not %s: set External URL in Admin > Overview > Site so every consent uses the same address",
			redirectOrigins(oc.RegisteredRedirects), redirectOrigin(redirectURI))
	}
	//
	// It registers again too when the Service name has changed since: the
	// provider shows the name it was given at registration, on its consent
	// page and its list of connected apps, and a sign-in never updates it.
	// Only while nobody else's sign-in rests on the client: the one signing
	// in now is replacing theirs, but a new client would leave anyone else's
	// unable to refresh. A person's own server has only them; an
	// administrator's has whoever has connected to it.
	renamed := oc.RegisteredName != ServiceName() && (personal || !m.othersSignedIn(server, user))
	if strings.TrimSpace(cfg.OAuthClientID) == "" && (!oc.knowsRedirect(redirectURI) || renamed) &&
		strings.TrimSpace(oc.RegistrationEndpoint) != "" {
		rctx, rcancel := context.WithTimeout(base, mcpHandshakeTimeout())
		defer rcancel()
		all := MCPRedirectURIs(redirectURI, oc.RegisteredRedirects...)
		if clientID, clientSecret, err := mcpRegisterClient(rctx, oc.RegistrationEndpoint, all...); err == nil {
			if renamed {
				Log("[mcp] %q: registered the OAuth client again as %q (it was %q)",
					server, ServiceName(), oc.RegisteredName)
			} else {
				Log("[mcp] %q: re-registered the OAuth client to accept %s (it held %v)",
					server, redirectURI, oc.RegisteredRedirects)
			}
			oc.ClientID, oc.ClientSecret, oc.RegisteredRedirects = clientID, clientSecret, all
			oc.RegisteredName = ServiceName()
			m.saveOAuthCfg(server, oc)
		} else {
			Log("[mcp] %q: registering the OAuth client again failed, keeping the one it has: %v",
				server, err)
		}
	}
	verifier, challenge := mcpPKCE()
	state := mcpRandomState()
	m.oauthPendingMu.Lock()
	m.oauthPending[state] = mcpPendingAuth{user: user, server: server, verifier: verifier, redirectURI: redirectURI, created: time.Now()}
	m.oauthPendingMu.Unlock()
	return mcpAuthorizeURL(oc, redirectURI, state, challenge), nil
}

// CompleteOAuth redeems the callback (state + code): exchanges the code
// for tokens, stores them for the authorizing user, and brings that
// user's connection up (registering the global tool schema on first
// success).
//
// completingUser must be the user who started the flow (see
// SecureAPI.OAuthCallback for why the state alone cannot establish that). The
// pending map is also swept here: nothing else ever removed an abandoned flow.
func (m *MCPManager) CompleteOAuth(state, code, completingUser string) error {
	m.oauthPendingMu.Lock()
	for k, v := range m.oauthPending {
		if time.Since(v.created) > 15*time.Minute {
			delete(m.oauthPending, k)
		}
	}
	p, ok := m.oauthPending[state]
	delete(m.oauthPending, state)
	m.oauthPendingMu.Unlock()
	if !ok {
		return fmt.Errorf("unknown or expired authorization state")
	}
	if strings.TrimSpace(completingUser) == "" || completingUser != p.user {
		return fmt.Errorf("this authorization was started by a different account: start it again while signed in as yourself")
	}
	oc, ok := m.loadOAuthCfg(p.server)
	if !ok {
		return fmt.Errorf("no oauth config for %q", p.server)
	}
	ctx, cancel := context.WithTimeout(mcpOAuthContext(context.Background(), p.server, p.user), mcpHandshakeTimeout())
	defer cancel()
	tok, err := mcpExchangeCode(ctx, oc, code, p.verifier, p.redirectURI)
	if err != nil {
		return fmt.Errorf("token exchange: %w", err)
	}
	m.saveOAuthToken(p.server, p.user, tok)
	// A fresh sign-in is a different attempt from the one that failed: it is
	// not held off behind it.
	m.clearDialHold(mcpUserKey(p.user, p.server))
	if cfg, ok := m.Load(p.server); ok {
		go m.bringUpUser(p.user, cfg)
	}
	return nil
}

// --- tool exposure ---

// registerTools registers (once) a proxy ChatTool per remote tool, in
// sorted order so the catalog stays deterministic. Already-registered
// proxies are refreshed in place (the registry is append-only, so we
// never re-register).
func (m *MCPManager) registerTools(cfg MCPServerConfig, tools []mcpclient.ToolDef) {
	byName := map[string]mcpclient.ToolDef{}
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		byName[t.Name] = t
		names = append(names, t.Name)
	}
	sort.Strings(names)
	// The category these tools claim, registered so it carries a description
	// an admin can edit. Cheap on reconnect: it writes only when the row is
	// missing or its name has drifted away from the claim.
	if len(names) > 0 {
		ensureMCPToolGroup(cfg)
	}
	// Names already held elsewhere count as taken, not just those assigned in
	// this pass. Only same-server clashes used to be avoided, so server "git"
	// with "hub_search" and server "git_hub" with "search" both came out as
	// git_hub_search: the second reused the first's proxy, overwriting its
	// schema while calls still went to the first server. A built-in of the
	// same name was likewise silently unreachable. This server's own proxies
	// are left out, so a reconnect keeps the names it had.
	taken := m.namesHeldElsewhere(cfg.Name)
	for _, raw := range names {
		def := byName[raw]
		full := mcpExposedName(cfg.Name, raw, taken)
		for full != "" && IsReservedToolName(full) {
			taken[full] = true
			full = mcpExposedName(cfg.Name, raw, taken)
		}
		if full == "" {
			Log("[mcp] %s: tool %q has no usable name after sanitizing; skipped", cfg.Name, raw)
			continue
		}
		taken[full] = true
		params, required := mcpMapSchema(def.InputSchema)
		desc := MCPRemoteDescription(def.Description)
		if desc == "" {
			desc = raw
		}

		m.mu.Lock()
		proxy, exists := m.proxies[full]
		if exists && proxy.server != cfg.Name {
			// namesHeldElsewhere should have made this impossible; a proxy
			// never changes which server it calls.
			m.mu.Unlock()
			Log("[mcp] %s: %q is already %s's tool; skipped rather than re-pointed", cfg.Name, full, proxy.server)
			continue
		}
		if !exists {
			proxy = &mcpProxyTool{mgr: m, server: cfg.Name, rawName: raw, fullName: full}
			m.proxies[full] = proxy
		}
		proxy.desc = desc
		proxy.params = params
		proxy.required = required
		proxy.confirm = mcpLooksMutating(raw)
		m.mu.Unlock()

		if !exists {
			RegisterChatTool(proxy)
		}
	}
	// Registered once a server is set to one tool, and kept: switching it
	// back leaves it offering nothing (SchemaWithSession) and redirecting to
	// the separate tools, since the registry cannot unregister.
	if cfg.OneTool {
		m.registerWholeTool(cfg.Name, taken)
	}
}

// setOneTool records how server's tools are offered. Callers hold m.mu.
func (m *MCPManager) setOneTool(server string, one bool) {
	if m.oneTool == nil {
		m.oneTool = map[string]bool{}
	}
	m.oneTool[server] = one
}

// isOneTool reports whether server's tools are offered as one right now: set
// so, AND its one tool registered. A server whose one tool found no free name
// stays offered one by one; read from the setting alone, its separate tools
// hid themselves and nothing stood in for them.
func (m *MCPManager) isOneTool(server string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.oneTool[server] && m.whole[server] != nil
}

// registerWholeTool registers server's tools-as-one, once: it is there for
// either setting, and offers itself only while the server is set to one tool.
func (m *MCPManager) registerWholeTool(server string, taken map[string]bool) {
	m.mu.Lock()
	if m.whole == nil {
		m.whole = map[string]*mcpServerTool{}
	}
	if _, ok := m.whole[server]; ok {
		m.mu.Unlock()
		return
	}
	name := sanitizeToolName(server)
	if name == "" || taken[name] || IsReservedToolName(name) {
		name = sanitizeToolName(server + "_mcp")
	}
	if name == "" || taken[name] || IsReservedToolName(name) {
		m.mu.Unlock()
		Log("[mcp] %s: no free name to offer its tools as one tool; they stay offered one by one", server)
		return
	}
	if _, clash := FindChatTool(name); clash {
		m.mu.Unlock()
		Log("[mcp] %s: %q is already a tool; its tools stay offered one by one", server, name)
		return
	}
	w := &mcpServerTool{mgr: m, server: server, name: name}
	m.whole[server] = w
	m.mu.Unlock()
	RegisterChatTool(w)
}

// namesHeldElsewhere is every tool name a server's tools must not take: other
// servers' proxies, and registered tools that are not this server's proxies.
// Reserved names (tools assembled per turn, which nothing can enumerate) are
// refused name by name where the name is assigned.
func (m *MCPManager) namesHeldElsewhere(server string) map[string]bool {
	taken := map[string]bool{}
	m.mu.Lock()
	for name, p := range m.proxies {
		if p.server != server {
			taken[name] = true
		}
	}
	m.mu.Unlock()
	for _, t := range RegisteredChatTools() {
		if p, ok := t.(*mcpProxyTool); ok && p.server == server {
			continue
		}
		taken[t.Name()] = true
	}
	return taken
}

// maxLLMToolNameBytes is the longest tool name the model APIs accept. Both
// Anthropic (direct and through Bedrock) validate against
// ^[a-zA-Z0-9_-]{1,128}$, and OpenAI and Gemini are no more permissive.
const maxLLMToolNameBytes = 128

// mcpExposedName is the name ONE remote MCP tool is registered and offered to
// the model under. It is not the name used on the wire: mcpProxyTool keeps
// rawName for that, so sanitizing here cannot break dispatch.
//
// This has to sanitize because a remote server names its own tools and we
// publish them verbatim. Atlassian's server ships "search", which composed with
// the server name gave "atlassian.search" — and a dot is not in the character
// class every provider validates against. The failure is not a disabled tool:
// the provider rejects the WHOLE request, so one badly named remote tool takes
// every other tool in the catalog down with it and the agent silently loses all
// tool use. (Same shape as the empty-enum trap in tool_schema_valid_test.go.)
//
// taken carries the names already assigned in this pass so two raw names that
// sanitize to the same string do not collide. Callers iterate in sorted order,
// which keeps the assignment stable across reloads — a name that moved between
// restarts would invalidate any agent allow-list that referenced it.
// MCPToolShape is how one tool a remote MCP server offers is shown to an
// agent, for a server whose tools this manager does not register (a person's
// own, core/mcppersonal): its name (server_tool, free of taken), its
// parameters and which are required, and whether a call asks first. The same
// rules as the servers it does register, so the two cannot drift apart.
func MCPToolShape(server, raw string, schema map[string]any, taken map[string]bool) (name string, params map[string]ToolParam, required []string, confirm bool) {
	params, required = mcpMapSchema(schema)
	return mcpExposedName(server, raw, taken), params, required, mcpLooksMutating(raw)
}

func mcpExposedName(server, raw string, taken map[string]bool) string {
	base := sanitizeToolName(server + "_" + raw)
	if base == "" {
		return ""
	}
	if len(base) > maxLLMToolNameBytes {
		base = strings.Trim(base[:maxLLMToolNameBytes], "_")
	}
	if !taken[base] {
		return base
	}
	// Suffix until free. Trimmed from the front of the tail rather than the
	// end so the suffix survives the length cap.
	for n := 2; n < 1000; n++ {
		suffix := fmt.Sprintf("_%d", n)
		cand := base
		if len(cand)+len(suffix) > maxLLMToolNameBytes {
			cand = strings.Trim(cand[:maxLLMToolNameBytes-len(suffix)], "_")
		}
		cand += suffix
		if !taken[cand] {
			return cand
		}
	}
	return ""
}

// mcpProxyTool adapts one remote MCP tool to the ChatTool interface. It
// resolves the live connection at call time, so a Reload that reconnects
// a server updates behavior without re-registering (the registry can't
// unregister). Registered once per "<server>.<tool>".
type mcpProxyTool struct {
	mgr      *MCPManager
	server   string
	rawName  string
	fullName string

	desc     string
	params   map[string]ToolParam
	required []string
	confirm  bool
}

func (t *mcpProxyTool) Name() string                 { return t.fullName }
func (t *mcpProxyTool) Desc() string                 { return t.desc }
func (t *mcpProxyTool) Params() map[string]ToolParam { return t.params }

// Category groups every tool from one MCP server under that server's own
// header in the pickers, rather than scattering them through the generic
// capability buckets alongside unrelated built-ins.
//
// Per SERVER, not one shared "MCP" heading: the servers have nothing to do with
// each other, a user enabling Atlassian tools is not thereby saying anything
// about a GitHub server's tools, and a single server can contribute dozens of
// entries. The list has to be separable to be usable.
func (t *mcpProxyTool) Category() string { return MCPToolCategory(t.server) }

// MCPToolCategory is the category label for one MCP server's tools. Exported so
// the admin category registry can describe the group and any picker can match
// on the same string instead of re-deriving it.
func MCPToolCategory(server string) string {
	server = strings.TrimSpace(server)
	if server == "" {
		return "MCP"
	}
	return "MCP: " + server
}

// mcpToolGroupID is the stable ToolGroup id for one server's category. Derived
// from the server name rather than generated, so reconnecting finds the
// existing row instead of minting a duplicate category every restart.
func mcpToolGroupID(server string) string {
	s := sanitizeToolName(server)
	if s == "" {
		return ""
	}
	return "mcp-" + s
}

// ensureMCPToolGroup makes the server's category a first-class entry in the
// category registry, so it carries a model-facing DESCRIPTION rather than
// existing only as a picker header.
//
// The description matters more here than for a built-in group. The catalog
// shows a category's description to decide whether the bundle is worth
// expanding, and an MCP server's tools arrive with descriptions written by
// whoever runs that server — there is no framework-authored summary of what the
// bundle as a whole is FOR. The default below says what we actually know (the
// server's name and host) and is explicitly an invitation for the admin to
// replace it with something that describes the domain.
//
// Ownership is split, which is the whole point of only writing when needed:
//   - Description belongs to the ADMIN. It is written once, at creation, and
//     never touched again — a reconnect must not revert someone's edit.
//   - Name belongs to the CODE. The tools claim their category as a computed
//     string (MCPToolCategory), and a claim cannot follow a rename, so a
//     renamed row is re-asserted rather than left pointing at nothing.
func ensureMCPToolGroup(cfg MCPServerConfig) {
	if AuthDB == nil {
		return
	}
	db := AuthDB()
	if db == nil {
		return
	}
	id := mcpToolGroupID(cfg.Name)
	if id == "" {
		return
	}
	want := MCPToolCategory(cfg.Name)
	if existing, found := LoadToolGroup(db, id); found {
		if existing.Name == want {
			return // nothing to do — and specifically, do NOT touch Description
		}
		existing.Name = want
		if _, err := SaveToolGroup(db, existing); err != nil {
			Log("[mcp] could not re-assert the category name for %q: %v", cfg.Name, err)
		}
		return
	}
	if _, err := SaveToolGroup(db, ToolGroup{
		ID:          id,
		Name:        want,
		Description: mcpToolGroupDescription(cfg),
		// No Members: these tools claim the category on themselves (see
		// mcpProxyTool.Category). A membership list would go stale the moment
		// the server changed which tools it offers.
	}); err != nil {
		Log("[mcp] could not create the tool category for %q: %v", cfg.Name, err)
	}
}

// mcpToolGroupDescription is the starting description for a server's category.
// Deliberately modest about what it knows: the tools inside are described by
// the remote server, and nothing here has read them.
func mcpToolGroupDescription(cfg MCPServerConfig) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Tools provided by the %q MCP server", cfg.Name)
	if host := mcpHostOf(cfg.URL); host != "" {
		fmt.Fprintf(&b, " (%s)", host)
	}
	b.WriteString(". Expand this when the request concerns the systems that server front-ends; each tool carries its own description from the server. ")
	b.WriteString("This summary was generated when the server was first connected: edit it to describe what this server is actually for, which is what the model reads when deciding whether to look inside.")
	return b.String()
}

// mcpHostOf returns the host of a server URL, or "" if it will not parse.
func mcpHostOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return u.Host
}

// Run is the user-less fallback (shared servers). For oauth servers it
// yields an actionable "authorize" error since no user is in scope.
func (t *mcpProxyTool) Run(args map[string]any) (string, error) {
	return t.mgr.callTool("", t.server, t.rawName, args)
}

// RunWithSession dispatches on the calling user so oauth servers use that
// user's token (results respect their ACLs). The schema is identical for
// every user; only this handler is per-user.
func (t *mcpProxyTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	user := ""
	if sess != nil {
		user = sess.Username
	}
	// Parented on the TURN's context rather than Background, so a Stop reaches
	// a call already in flight. The timeout stays as the ceiling; what the
	// parent adds is the cancel.
	//
	// Without it, pressing stop during a remote call did nothing visible for up
	// to tune_mcp_call_timeout — the loop only tests its context between rounds
	// (agent_loop roundHead), and a tool handler holds the round open until it
	// returns. An agent whose subject lives behind an MCP server spends most of
	// its turn inside this call, which is where cancel looked broken.
	//
	// sess.Context() is nil-safe and falls back to Background, so a caller
	// without a session gets exactly the old behavior.
	// In an app's agent or pipeline run, a server that signs in per person
	// answers on the owner's sign-in, theirs to lend: the app's choice for it
	// holds here as on a credential (core/appreach).
	if cfg, ok := t.mgr.Load(t.server); ok && cfg.AuthMode == MCPAuthOAuth {
		if r, ok := appreach.From(sess.Context()); ok {
			if err := r.MCPRefusal(t.server); err != nil {
				return "", err
			}
		}
	}
	ctx, cancel := context.WithTimeout(sess.Context(), mcpCallTimeout())
	defer cancel()
	out, err := t.mgr.callToolForUser(ctx, user, t.server, t.rawName, args)
	// The user holds no token for this oauth server yet. Raise an inline
	// Connect affordance (the app wires ConnectPrompt to emit a
	// connect_required block) and return LLM-actionable guidance instead of a
	// dead-end error, so the model asks the user to authorize and retry.
	var nc MCPNotConnectedError
	if errors.As(err, &nc) && sess != nil && sess.ConnectPrompt != nil {
		sess.ConnectPrompt(nc.Server)
		return "", fmt.Errorf("you are not connected to %q. A Connect button has been shown to the user: ask them to click it, authorize their own %s account, then try again", nc.Server, nc.Server)
	}
	return out, err
}

// Required reports the required params (consumed by the schema builder).
func (t *mcpProxyTool) Required() []string { return t.required }

// Caps: remote tools are network calls; treat as read+network. Mutating
// remote actions additionally gate behind confirmation (see NeedsConfirm).
func (t *mcpProxyTool) Caps() []Capability { return []Capability{CapNetwork, CapRead} }

// NeedsConfirm gates remote tools whose name suggests a side effect.
func (t *mcpProxyTool) NeedsConfirm() bool { return t.confirm }

// IsInternetTool drops these from private-mode sessions.
func (t *mcpProxyTool) IsInternetTool() bool { return true }

// SchemaWithSession offers nothing while the server's tools are offered as
// one (DynamicChatTool): an agent's catalog then has the server's one tool
// rather than both.
func (t *mcpProxyTool) SchemaWithSession(sess *ToolSession) (string, map[string]ToolParam) {
	if t.mgr.isOneTool(t.server) {
		return "", nil
	}
	return t.desc, t.params
}

// RedirectTo is the server's one tool while it is set to one tool, so an
// agent listing this tool keeps reaching it.
func (t *mcpProxyTool) RedirectTo(*ToolSession) []string {
	if !t.mgr.isOneTool(t.server) {
		return nil
	}
	t.mgr.mu.Lock()
	w := t.mgr.whole[t.server]
	t.mgr.mu.Unlock()
	if w == nil {
		return nil
	}
	return []string{w.name}
}

// RedirectAction is the one tool and the action this tool is offered as while
// its server is set to one tool, or ("", "") when it is not. A grant of this
// tool reaches that one action and no other of the server's (orchestrate
// withholds the rest), where a grant that only redirected to the one tool
// handed over every action the server has.
func (t *mcpProxyTool) RedirectAction() (tool, action string) {
	if !t.mgr.isOneTool(t.server) {
		return "", ""
	}
	t.mgr.mu.Lock()
	w := t.mgr.whole[t.server]
	t.mgr.mu.Unlock()
	if w == nil {
		return "", ""
	}
	return w.name, t.rawName
}

// mcpServerTool is one server's tools offered as one tool: action=<tool>,
// each action the server's own tool. Built from the server's proxies on
// each look, so a reconnect that changes what the server offers changes it.
type mcpServerTool struct {
	mgr    *MCPManager
	server string
	name   string
}

// grouped is the server's tools as a GroupedTool, built now.
func (t *mcpServerTool) grouped() *GroupedTool {
	t.mgr.mu.Lock()
	var proxies []*mcpProxyTool
	for _, p := range t.mgr.proxies {
		if p.server == t.server {
			proxies = append(proxies, p)
		}
	}
	t.mgr.mu.Unlock()
	sort.Slice(proxies, func(i, j int) bool { return proxies[i].rawName < proxies[j].rawName })
	g := NewGroupedTool(t.name, "The tools of the "+t.server+" MCP server, one action each.")
	for _, p := range proxies {
		p := p
		g.AddAction(p.rawName, &GroupedToolAction{
			Description:  p.desc,
			Params:       p.params,
			Required:     p.required,
			Caps:         []Capability{CapNetwork, CapRead},
			NeedsConfirm: p.confirm,
			Handler:      func(args map[string]any, sess *ToolSession) (string, error) { return p.RunWithSession(args, sess) },
		})
	}
	return g
}

func (t *mcpServerTool) Name() string                 { return t.name }
func (t *mcpServerTool) Desc() string                 { return t.grouped().Desc() }
func (t *mcpServerTool) Params() map[string]ToolParam { return t.grouped().Params() }
func (t *mcpServerTool) Category() string             { return MCPToolCategory(t.server) }
func (t *mcpServerTool) Caps() []Capability           { return []Capability{CapNetwork, CapRead} }
func (t *mcpServerTool) IsInternetTool() bool         { return true }
func (t *mcpServerTool) NeedsConfirm() bool           { return t.grouped().NeedsConfirm() }
func (t *mcpServerTool) Run(args map[string]any) (string, error) {
	return t.grouped().RunWithSession(args, nil)
}
func (t *mcpServerTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	return t.grouped().RunWithSession(args, sess)
}

// ActionCaps names the server's tools as the one tool's actions, which is how
// a grant of only some of them is told apart from a grant of all.
func (t *mcpServerTool) ActionCaps() map[string][]Capability { return t.grouped().ActionCaps() }

// SchemaWithSession offers it only while the server is set to one tool, with
// the actions this caller may call.
func (t *mcpServerTool) SchemaWithSession(sess *ToolSession) (string, map[string]ToolParam) {
	if !t.mgr.isOneTool(t.server) {
		return "", nil
	}
	return t.grouped().SchemaWithSession(sess)
}

// RedirectTo is the server's own tools while it is not set to one tool, so
// an agent listing this one keeps reaching them.
func (t *mcpServerTool) RedirectTo(*ToolSession) []string {
	if t.mgr.isOneTool(t.server) {
		return nil
	}
	t.mgr.mu.Lock()
	defer t.mgr.mu.Unlock()
	var out []string
	for name, p := range t.mgr.proxies {
		if p.server == t.server {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// --- reference source exposure ---

// mcpReferenceSource exposes one MCP server as a ReferenceSource so the
// writer/research source pickers can pull it as RAG knowledge. Fetch
// calls the server's configured search tool (default "search") with a
// {query} argument and returns its text. It resolves the live connection
// and current config dynamically, so toggling the server off or losing
// the connection cleanly removes it from pickers (ReferenceGroups omits
// empty List() results).
type mcpReferenceSource struct {
	mgr    *MCPManager
	server string
}

func (s mcpReferenceSource) Kind() string  { return "mcp:" + s.server }
func (s mcpReferenceSource) Label() string { return s.server }

// ReachesNetwork marks this as a network-reaching source (a remote MCP server),
// so a private/offline consumer skips it when gathering grounding.
func (s mcpReferenceSource) ReachesNetwork() bool { return true }

func (s mcpReferenceSource) List(user string) []ReferenceItem {
	cfg, ok := s.mgr.Load(s.server)
	// connected() is user-aware: an oauth server only lists for users who
	// have authorized it, so the picker shows it per-identity.
	if !ok || !cfg.ExposeReference || !s.mgr.connected(user, s.server) {
		return nil
	}
	return []ReferenceItem{{ID: s.server, Name: s.server, Desc: "Remote MCP knowledge source"}}
}

func (s mcpReferenceSource) Fetch(ctx context.Context, user, itemID, query string) string {
	cfg, ok := s.mgr.Load(s.server)
	if !ok || !cfg.ExposeReference {
		return ""
	}
	tool := strings.TrimSpace(cfg.SearchTool)
	if tool == "" {
		tool = "search"
	}
	out, err := s.mgr.callToolForUser(ctx, user, s.server, tool, map[string]any{"query": query})
	if err != nil {
		Warn("[mcp] %q reference fetch failed: %v", s.server, err)
		return ""
	}
	return out
}

// mcpLooksMutating is a conservative name heuristic: gate confirmation on
// remote tools that look like they change state. Read-style tools run
// without a prompt.
func mcpLooksMutating(name string) bool {
	n := strings.ToLower(name)
	for _, verb := range []string{"create", "update", "delete", "remove", "write", "add", "set", "put", "post", "edit", "move", "send", "upload", "publish", "archive"} {
		if strings.Contains(n, verb) {
			return true
		}
	}
	return false
}

// mcpMapSchema flattens an MCP JSON-Schema inputSchema into the flat
// per-property shape ToolParam uses. Nested object/array properties keep
// their top-level type and fold a compact JSON of their sub-schema into
// the description (ToolParam can't nest), so the model still sees the
// expected shape. Ported from gohort-desktop/mcp/tool.go.
// A remote MCP server's tool and parameter descriptions reach the model as
// the tool's own words, written by whoever runs the server (or has broken
// into it): framework markers in them are defused, as they are in a tool's
// results, and each is clipped. The limits are generous, well past what
// tools written here are held to: a real server's description can be long,
// and a clip that cuts it leaves a tool the model misuses.
const (
	mcpRemoteDescMax  = 1500
	mcpRemoteParamMax = 500
)

// MCPRemoteDescription is a remote MCP server's tool description as it is
// kept: markers defused, clipped at mcpRemoteDescMax.
func MCPRemoteDescription(s string) string {
	return mcpRemoteText(s, mcpRemoteDescMax)
}

// mcpRemoteText is s from a remote MCP server, trimmed, markers defused,
// clipped at max bytes.
func mcpRemoteText(s string, max int) string {
	return textutil.Clip(textutil.DefuseMarkers(strings.TrimSpace(s)), max)
}

func mcpMapSchema(schema map[string]any) (map[string]ToolParam, []string) {
	out := map[string]ToolParam{}
	if schema == nil {
		return out, nil
	}
	props, _ := schema["properties"].(map[string]any)
	for name, raw := range props {
		p, _ := raw.(map[string]any)
		typ, _ := p["type"].(string)
		if typ == "" {
			typ = "string"
		}
		desc, _ := p["description"].(string)
		desc = mcpRemoteText(desc, mcpRemoteParamMax)
		if typ == "object" || typ == "array" {
			// The shape carries the nested properties' own descriptions,
			// so it is defused too.
			if shape := textutil.DefuseMarkers(mcpCompactSchema(p)); shape != "" {
				if desc != "" {
					desc += " "
				}
				desc += "(shape: " + shape + ")"
			}
		}
		out[name] = ToolParam{Type: typ, Description: desc}
	}
	var required []string
	// inputSchema["required"] may decode as []any (JSON) or []string.
	switch reqs := schema["required"].(type) {
	case []any:
		for _, r := range reqs {
			if s, ok := r.(string); ok {
				required = append(required, s)
			}
		}
	case []string:
		required = append(required, reqs...)
	}
	return out, required
}

// mcpCompactSchema renders a sub-schema as compact JSON for the param
// description. Best-effort; empty on failure or if oversized.
func mcpCompactSchema(p map[string]any) string {
	b, err := json.Marshal(p)
	if err != nil || len(b) > 400 {
		return ""
	}
	return string(b)
}

// --- enumeration (ReferenceEnumerator) ---------------------------------------
//
// A search endpoint can ground a turn. Only an enumerable one can be COPIED,
// because keeping a copy in step needs the full remote set — without it you can
// add and update forever and never discover that something was deleted.
//
// The parsing below is the awkward part and cannot be avoided: MCP tools return
// text, every server shapes its listing differently, and the shape is not
// declared anywhere a client can read. So this accepts the shapes that actually
// occur and REFUSES what it cannot vouch for, which matters more here than
// anywhere else: ReferenceEnumerator.Documents is authoritative by contract, so
// a list this returns with half the pages missing is read as a deletion of the
// other half.

// Asserted rather than left to the registry to discover at runtime: the
// enumerator is an OPTIONAL interface, so a signature that drifts out of step
// would simply stop being detected, and a collection built on this source would
// quietly go back to never noticing a deletion.


func mcpSortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// redirectOrigin is a redirect URI's scheme://host, or "" when it has none.
func redirectOrigin(u string) string {
	pu, err := url.Parse(strings.TrimSpace(u))
	if err != nil || pu.Host == "" {
		return ""
	}
	return strings.ToLower(pu.Scheme + "://" + pu.Host)
}

// redirectHostKnown reports whether u is on an origin one of the registered
// redirect URIs already uses.
func redirectHostKnown(registered []string, u string) bool {
	want := redirectOrigin(u)
	for _, r := range registered {
		if want != "" && redirectOrigin(r) == want {
			return true
		}
	}
	return false
}

func redirectOrigins(registered []string) string {
	seen := map[string]bool{}
	var out []string
	for _, r := range registered {
		if o := redirectOrigin(r); o != "" && !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
	}
	return strings.Join(out, ", ")
}
