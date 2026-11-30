// Desktop bridge — accepts WebSocket connections from gohort-desktop
// clients and exposes their locally-registered tools to the gohort
// server's agent loop as per-user ChatTools.
//
// The motivating use case: an admin runs gohort serve remotely (e.g.
// on a home server) and gohort-desktop on their Mac. The desktop
// registers local tools (filesystem_read_local_file, eventually
// notify / screenshot / shell). Without this bridge those tools are
// only reachable from the in-window JS bridge — agents running on
// the remote server can't call them. The bridge fills that gap:
//
//   1. Desktop opens GET /api/desktop/ws with the gohort_session cookie.
//   2. Server validates the cookie → user.
//   3. Desktop announces its tool catalog with `{type:"announce",...}`.
//   4. Server registers each tool as a DesktopChatTool under that user
//      and the agent loop picks them up via LocalToolsForUser(user).
//   5. When the LLM calls one, Run() sends `{type:"invoke",id,name,args}`
//      over the same WS and blocks waiting for `{type:"result",id,...}`.
//
// Concurrency model: each desktop connection runs a read pump + a
// write pump. Pending invocations live in a map keyed by request ID;
// Run() registers itself + waits on a channel that the read pump
// signals when the matching result arrives.
//
// Failure modes:
//   - WS disconnect → client removed from registry; in-flight Run()
//     calls receive an error.
//   - WS slow → Run() respects a per-call deadline (default 60s);
//     long-running tools should ack quickly and stream progress
//     separately (not in this MVP).
//   - Multiple connections for the same user → both registered;
//     tool lookup uses the most-recent.

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/desktopsignin"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/gohort/core/userprofile"
)

// desktopInvokeDeadline caps how long an LLM tool call can wait
// on the desktop side. Most local tools (read file, take
// screenshot, show notification) return in under a second; 60s
// is generous headroom without making the agent loop stall
// forever on a hung client.
func desktopInvokeDeadline() time.Duration { return TuneDuration("tune_desktop_invoke_deadline") }

// desktopPingInterval keeps idle WS connections alive through
// reverse proxies / load balancers (nginx default 60s,
// CloudFlare 100s).
func desktopPingInterval() time.Duration { return TuneDuration("tune_desktop_ping_interval") }

// desktopReadDeadline — drop a connection that hasn't sent any
// frame (data or pong) in this long. Should be > ping interval
// + reasonable RTT.
func desktopReadDeadline() time.Duration { return TuneDuration("tune_desktop_read_deadline") }

func init() {
	RegisterTunable(TunableSpec{Key: "tune_desktop_invoke_deadline", Category: "Tools & background work", Label: "Desktop tool invoke deadline", Help: "Max wait for a desktop-bridge tool call before the agent loop gives up on the client.", Kind: KindSeconds, Default: 60, Min: 10, Max: 300})
	RegisterTunable(TunableSpec{Key: "tune_desktop_ping_interval", Category: "Tools & background work", Label: "Desktop WS ping interval", Help: "Keepalive ping cadence for idle desktop-bridge WebSocket connections.", Kind: KindSeconds, Default: 25, Min: 5, Max: 120})
	RegisterTunable(TunableSpec{Key: "tune_desktop_read_deadline", Category: "Tools & background work", Label: "Desktop WS read deadline", Help: "Drop a desktop-bridge connection with no frame for this long; keep above the ping interval.", Kind: KindSeconds, Default: 70, Min: 15, Max: 360})
}

// DesktopToolDescriptor is the wire shape for one tool the desktop
// has registered locally. Mirrors gohort-desktop/core/tool.go's
// shape — the server doesn't care what implements it on the desktop
// side, only what to surface to the LLM.
type DesktopToolDescriptor struct {
	Name     string               `json:"name"`
	Desc     string               `json:"desc"`
	Params   map[string]ToolParam `json:"params"`
	Required []string             `json:"required"`
}

// announceMsg is sent by the desktop right after connecting. Carries
// the full local-tool catalog. Repeat announces overwrite (a desktop
// that loaded a new tool plugin can re-announce without reconnecting).
type announceMsg struct {
	Type  string                  `json:"type"`
	Tools []DesktopToolDescriptor `json:"tools"`
}

// invokeMsg is sent by the server to the desktop to invoke one of
// the announced tools. ID is correlation; results carry the same.
type invokeMsg struct {
	Type string         `json:"type"`
	ID   string         `json:"id"`
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

// resultMsg is sent by the desktop in response to an invokeMsg.
// Error is set when the tool raised; Result is empty in that case.
type resultMsg struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Result string `json:"result"`
	Error  string `json:"error,omitempty"`
}

// DesktopMCPServer describes a LOCAL MCP server the daemon should host — a
// stdio subprocess on the user's own machine. Same shape as the daemon's
// mcp.json entry (Claude-Desktop-compatible). Pushed by the server via an
// install frame so a connector can add a desktop capability without the user
// hand-editing mcp.json.
type DesktopMCPServer struct {
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// DesktopCommand describes a DECLARED-COMMAND capability the daemon should host:
// a fixed executable run per tool-call with {placeholder} args filled from the
// call, stdout returned. The lightweight sibling of DesktopMCPServer — for a
// local capability that doesn't warrant a whole MCP server.
type DesktopCommand struct {
	Desc     string               `json:"desc,omitempty"`
	Command  string               `json:"command"`
	Args     []string             `json:"args,omitempty"` // may contain {placeholder} tokens
	Params   map[string]ToolParam `json:"params,omitempty"`
	Required []string             `json:"required,omitempty"`
}

// DesktopBridge describes a BUILT-IN messaging bridge the daemon should turn on
// (e.g. iMessage). Unlike Servers/Commands there is NO command to run — the
// bridge implementation is compiled into the daemon; the server only enables it
// and sets its poll interval. Keyed by service id ("imessage") in the install
// payload — there's one relay per service.
type DesktopBridge struct {
	PollSecs int `json:"poll_secs,omitempty"`
}

// DesktopInstall is the capability-install payload pushed to a user's desktop:
// host the MCP Servers and declared Commands, enable the built-in Bridges, and
// drop the ones named in the Remove* lists. One struct so a connector of any
// desktop kind uses one path.
type DesktopInstall struct {
	Servers        map[string]DesktopMCPServer `json:"servers,omitempty"`
	Commands       map[string]DesktopCommand   `json:"commands,omitempty"`
	Bridges        map[string]DesktopBridge    `json:"bridges,omitempty"`         // keyed by SERVICE id ("imessage")
	Remove         []string                    `json:"remove,omitempty"`          // MCP server names
	RemoveCommands []string                    `json:"remove_commands,omitempty"` // command names
	RemoveBridges  []string                    `json:"remove_bridges,omitempty"`  // SERVICE ids to disable
}

// desktopInstallMsg is sent by the SERVER to a desktop to apply a DesktopInstall.
// The daemon persists the change (mcp.json / commands.json) and brings the
// capability up/down at runtime, then re-announces the fresh catalog. Applying
// is gated by the daemon's own user-consent layer — the server proposes, the
// machine's owner disposes.
type desktopInstallMsg struct {
	Type string `json:"type"` // "install"
	DesktopInstall
}

// desktopClient is one live connection from a gohort-desktop.
type desktopClient struct {
	user string
	// source is the client address it connected from (RequestSource), so a
	// second connection can be told apart from the same machine reconnecting.
	source string
	conn   *websocket.Conn

	mu       sync.Mutex
	tools    []DesktopToolDescriptor
	pending  map[string]chan resultMsg
	nextID   uint64
	closed   bool
	writeMu  sync.Mutex // serialize concurrent writes (WS conns aren't goroutine-safe for writes)
	closedAt time.Time
}

// desktopRegistry holds per-user connected clients. Reads
// (LocalToolsForUser, lookups) are the hot path; writes
// (connect/disconnect) are rare, so a single RWMutex is fine.
type desktopRegistry struct {
	mu     sync.RWMutex
	byUser map[string][]*desktopClient
}

var desktopReg = &desktopRegistry{byUser: map[string][]*desktopClient{}}

var desktopUpgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin:     desktopCheckOrigin,
}

// desktopCheckOrigin gates the WebSocket handshake against cross-site
// hijacking (CSWSH). This endpoint is cookie-authenticated, so a page in the
// person's browser that could open it would become their desktop: its tool
// list offered to their agents, their tool calls and installs sent to it.
//   - no Origin header: a native client (the gohort-bridge daemon, WS
//     libraries). It carries no ambient cookie, so there is nothing to hijack.
//   - otherwise the same rule as every state-changing request
//     (SameOriginRequest): the server's exact host:port, or the desktop
//     app's loopback origin with the header its proxy stamps. A page on
//     another port of the same host, or on any local port, is same-site to
//     the browser and gets the cookie, so the origin check is what stops it.
func desktopCheckOrigin(r *http.Request) bool {
	if r.Header.Get("Origin") == "" {
		return true
	}
	return SameOriginRequest(r)
}

// --- API-key authentication hook ---
//
// The desktop bridge normally authenticates via the gohort_session
// cookie (the viewer logs in through its webview). The headless
// gohort-bridge daemon has no cookie — it authenticates with an
// X-API-Key header instead, the same key it uses for its other
// server endpoints (e.g. phantom's /api/hook).
//
// core/ must not import app packages, so an app that issues API keys
// registers a validator here once its key store is live. The desktop
// WS mount (core/webapp.go) resolves the user by trying the cookie
// first, then walking these validators against the X-API-Key header.
// A validator returns the gohort username the key belongs to (the WS
// bridge is per-user) and ok=false when the key is unknown.
var (
	apiKeyValidatorsMu sync.RWMutex
	apiKeyValidators   []func(key string) (user string, ok bool)
)

// RegisterAPIKeyValidator adds a key→user resolver consulted by
// userFromAPIKey. Apps call this once at route-registration time
// (when their key store is live, not at init() — the DB may be nil
// then). Validators are tried in registration order; first match wins.
func RegisterAPIKeyValidator(fn func(key string) (user string, ok bool)) {
	if fn == nil {
		return
	}
	apiKeyValidatorsMu.Lock()
	apiKeyValidators = append(apiKeyValidators, fn)
	apiKeyValidatorsMu.Unlock()
}

// APIKeyUser resolves a request's API credential to a username. Exported for
// apps that serve a header-authenticated (non-cookie) endpoint of their own.
func APIKeyUser(r *http.Request) string { return userFromAPIKey(r) }

// userFromAPIKey resolves the request's API credential to a username via the
// registered validators. Returns "" when no credential is present or no
// validator recognizes it.
//
// Two spellings are accepted: X-API-Key (gohort's own clients — desktop
// bridge, MCP) and "Authorization: Bearer <token>", which is what most
// third-party integrations send and the only thing some of them CAN send
// (an OpenAI-compatible client library, a voice platform's custom-LLM
// config). Same token either way; only the envelope differs.
// rawAPIKey extracts the presented API secret from a request — X-API-Key, else
// an "Authorization: Bearer <key>". The single place the header convention
// lives, shared by userFromAPIKey (key→owner) and AccountTokenFromRequest
// (key→record) so the two never drift on how a key is read off the wire.
func rawAPIKey(r *http.Request) string {
	key := r.Header.Get("X-API-Key")
	if key == "" {
		if a := strings.TrimSpace(r.Header.Get("Authorization")); len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
			key = strings.TrimSpace(a[7:])
		}
	}
	return strings.TrimSpace(key)
}

func userFromAPIKey(r *http.Request) string {
	key := rawAPIKey(r)
	if key == "" {
		return ""
	}
	apiKeyValidatorsMu.RLock()
	defer apiKeyValidatorsMu.RUnlock()
	for _, fn := range apiKeyValidators {
		if u, ok := fn(key); ok && u != "" {
			return u
		}
	}
	return ""
}

// handleDesktopProfile is GET /api/desktop/profile: the profile the asking
// person's desktop app takes, {} for the ordinary app. Their own, by their
// sign-in, so it says nothing about anyone else.
func handleDesktopProfile(w http.ResponseWriter, r *http.Request) {
	user := AuthCurrentUser(r)
	if user == "" {
		user = DesktopClientUser(r)
	}
	if user == "" {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	out := map[string]any{}
	if p, ok := userProfileFor(user); ok {
		out = map[string]any{"name": p.Name, "start_path": p.StartPath}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(out)
}

// --- signing the desktop app in from the browser (core/desktopsignin) ------

// desktopSigninCookie remembers, across a sign-in, the code of the desktop
// sign-in its person was confirming: sign-in ends on the dashboard, which
// sends them back to finish (handleRoot).
const desktopSigninCookie = "gohort_desktop_signin"

// desktopSigninPerSource bounds the sign-ins one address may start. Starting
// one needs no account, and the waiting sign-ins share one table of 500 for
// everyone: from one address, 500 starts every ten minutes kept it full, and
// every person signing their desktop app in through the browser was told too
// many were waiting. A person starts one, or a few after a mistake.
var desktopSigninPerSource = NewRateLimiter(10, 10*time.Minute)

// handleDesktopSigninStart is POST /api/desktop/signin/start {challenge}:
// the app begins a sign-in and gets {code, phrase, url}, url the page to
// open in the person's browser. No account is needed to start one.
func handleDesktopSigninStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !desktopSigninPerSource.Allow(RequestSource(r)) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
		json.NewEncoder(w).Encode(map[string]string{"error": "too many sign-ins started from this address: try again in a few minutes"})
		return
	}
	var in struct {
		Challenge string `json:"challenge"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	code, phrase, err := desktopsignin.Start(in.Challenge)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(map[string]string{"code": code, "phrase": phrase, "url": "/desktop/signin?code=" + code})
}

// handleDesktopSigninPage is GET /desktop/signin?code=: the page in the
// person's browser that signs their desktop app in. Signed out, it keeps
// the code and sends them to sign in however they normally do; the
// dashboard brings them back.
func handleDesktopSigninPage(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	phrase, ok := desktopsignin.Phrase(code)
	if !ok {
		desktopSigninMessage(w, r, "This sign-in has ended", "It was finished, cancelled, or waited too long. Start again from the desktop app.")
		return
	}
	user := AuthCurrentUser(r)
	if user == "" {
		http.SetCookie(w, &http.Cookie{Name: desktopSigninCookie, Value: code, Path: "/", HttpOnly: true,
			SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(r), MaxAge: int(desktopsignin.TTL.Seconds())})
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	ui.Page{
		Title:     "Sign in the desktop app",
		ShowTitle: true,
		MaxWidth:  "560px",
		Sections: []ui.Section{{
			Title:    "Sign in the Gohort desktop app as " + user + "?",
			Subtitle: "Code: " + phrase + ". Confirm only if you just pressed Sign in on the desktop app on your computer and it shows this same code. If it does not, close this page: someone may be trying to sign their app in as you.",
			Body: ui.FormPanel{
				PostURL:     "/desktop/signin/confirm?code=" + url.QueryEscape(code),
				Method:      "POST",
				SubmitLabel: "Sign in the app",
			},
		}},
	}.ServeHTTP(w, r)
}

// handleDesktopSigninConfirm is POST /desktop/signin/confirm?code=: the
// person confirms, in their own signed-in browser, and the app waiting on
// the code is signed in as them when it next asks.
func handleDesktopSigninConfirm(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	refuse := func(status int, msg string) {
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"error": msg})
	}
	if r.Method != http.MethodPost {
		refuse(http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	// From this site's own page only. This path is public, so the auth
	// middleware's origin check never ran: a page on another port of the
	// same host, or a sibling subdomain, is same-site to the browser and its
	// post carries the session cookie, so a "cross-site" check alone let it
	// confirm an attacker's code for whoever is signed in.
	if netgate.CrossSite(r) || !SameOriginRequest(r) {
		refuse(http.StatusForbidden, "confirm from this site's own page")
		return
	}
	user := AuthCurrentUser(r)
	if user == "" {
		refuse(http.StatusUnauthorized, "sign in first")
		return
	}
	if !desktopGranted(user) {
		refuse(http.StatusForbidden, "your account may not use the desktop app: ask an administrator (Feature Access)")
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if !desktopsignin.Confirm(code, user) {
		refuse(http.StatusGone, "this sign-in has ended: start again from the desktop app")
		return
	}
	Log("[auth] %q confirmed signing in the desktop app from %s", user, ClientIP(r))
	RecordActivity(r, activity.SignIn, user, "confirmed a desktop app sign-in in the browser")
	json.NewEncoder(w).Encode(map[string]string{"message": "Done. Go back to the desktop app: it signs in by itself. You can close this page."})
}

// handleDesktopSigninClaim is POST /api/desktop/signin/claim {code,
// verifier}: the app asking for its sign-in. 202 while it waits to be
// confirmed; 200 with the session cookie, once; 410 when it is over (or the
// secret is wrong, which ends it).
func handleDesktopSigninClaim(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var in struct {
		Code     string `json:"code"`
		Verifier string `json:"verifier"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	user, status := desktopsignin.Claim(strings.TrimSpace(in.Code), in.Verifier)
	switch status {
	case desktopsignin.Waiting:
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(map[string]bool{"waiting": true})
		return
	case desktopsignin.Gone:
		w.WriteHeader(http.StatusGone)
		json.NewEncoder(w).Encode(map[string]string{"error": "this sign-in has ended: start again"})
		return
	}
	if AuthDB == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	token := AuthCreateSession(AuthDB(), user)
	Log("[auth] user %q signed in the desktop app through the browser from %s", user, ClientIP(r))
	RecordActivity(r, activity.SignIn, user, "signed in the desktop app through the browser")
	json.NewEncoder(w).Encode(map[string]any{"cookie": map[string]any{
		"name": auth_cookie_name, "value": token, "path": "/", "max_age": sessionMaxAge()}})
}

// desktopSigninMessage is a one-line page for a sign-in that cannot go on.
func desktopSigninMessage(w http.ResponseWriter, r *http.Request, title, msg string) {
	ui.Page{Title: title, ShowTitle: true, MaxWidth: "560px",
		Sections: []ui.Section{{Title: title, Subtitle: msg}}}.ServeHTTP(w, r)
}

// DesktopClientUser resolves the X-Gohort-Desktop-Client-Key header to a
// username, proving the request came from the gohort-desktop VIEWER on the
// same machine as the user's bridge (the viewer's reverse proxy stamps its
// API key into this header). It gates the from_client_* tool surface so the
// local machine's capabilities (filesystem, screenshot, contacts) are
// reachable ONLY from the desktop app — never from a remote browser or phone
// logged into the same account, even with auto-approve on. Returns "" when
// the header is absent or unrecognized.
//
// Deliberately a DISTINCT header from X-API-Key: a normal API request
// shouldn't silently gain local-machine tools; this surface is opt-in by the
// desktop proxy alone.
func DesktopClientUser(r *http.Request) string {
	key := r.Header.Get("X-Gohort-Desktop-Client-Key")
	if key == "" {
		return ""
	}
	if !desktopScopeAllows(key) {
		return ""
	}
	apiKeyValidatorsMu.RLock()
	defer apiKeyValidatorsMu.RUnlock()
	for _, fn := range apiKeyValidators {
		if u, ok := fn(key); ok && u != "" {
			if !desktopGranted(u) {
				return ""
			}
			return u
		}
	}
	return ""
}

// desktopBridgeFeatureKey is the per-key scope a personal access token needs
// before it can stand in for the desktop. Declared shareable so the key editor
// offers it; a legacy unscoped key keeps working (the usual grandfather).
const desktopBridgeFeatureKey = "desktop"

func init() {
	RegisterShareableFeature(ShareableFeature{
		Key:   desktopBridgeFeatureKey,
		Label: "Desktop bridge",
		Desc:  "Let a user connect gohort-desktop, signed in or with a key, and lend the computer it runs on to their agents as tools.",
	})
}

// desktopGranted reports whether the administrator lets this user lend a
// computer through gohort-desktop. Asked of every way the desktop app comes
// in: signed in, with the key it is handed on sign-in, or with a personal
// token. It used to be asked of personal tokens alone, so the grant did not
// govern the signed-in app at all.
func desktopGranted(user string) bool {
	if FeatureAllowedForUser(RootDB, desktopBridgeFeatureKey, user) {
		return true
	}
	Warn("[desktop-bridge] %s is not granted the desktop bridge (Feature Access): refused", user)
	return false
}

// desktopScopeAllows reports whether a presented secret may authenticate the
// desktop surface. Only personal access tokens carry a scope; desktop and
// bridge keys exist for this and pass. A scoped token has to name the desktop
// feature: otherwise a key its owner narrowed to, say, the /v1 endpoint could
// open the tool bridge and announce tools into every agent the owner runs.
func desktopScopeAllows(secret string) bool {
	tok := accountTokenBySecret(secret)
	if tok == nil {
		return true
	}
	if !tok.AllowsFeature(desktopBridgeFeatureKey) || !FeatureAllowedForUser(RootDB, desktopBridgeFeatureKey, tok.Owner) {
		Warn("[desktop-bridge] key %q (%s) of %s is not scoped for the desktop bridge: refused", tok.Name, tok.ID, tok.Owner)
		return false
	}
	return true
}

// DesktopBridgeUserOf is the auth resolver the desktop WS mount uses:
// cookie session first (the viewer's logged-in webview), then the
// X-API-Key header (the headless daemon), which must be scoped for the
// desktop when it is a personal access token. Either way the user must be
// granted the desktop bridge. Returning "" rejects the connection.
func DesktopBridgeUserOf(r *http.Request) string {
	u := AuthCurrentUser(r)
	if u == "" {
		if !desktopScopeAllows(rawAPIKey(r)) {
			return ""
		}
		u = userFromAPIKey(r)
	}
	if u == "" || !desktopGranted(u) {
		return ""
	}
	return u
}

// HandleDesktopBridge is the WS endpoint handler. Mount at
// /api/desktop/ws via the same auth middleware that protects the
// rest of the app — by the time we get here the user is resolved.
//
// userOf returns the authenticated username for the request; pass
// in whatever helper the surrounding webapp uses (gohort's
// AuthSessionFromRequest, etc.). Returning empty rejects the
// connection.
func HandleDesktopBridge(userOf func(r *http.Request) string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user := userOf(r)
		if user == "" {
			http.Error(w, "auth required", http.StatusUnauthorized)
			return
		}
		conn, err := desktopUpgrader.Upgrade(w, r, nil)
		if err != nil {
			Warn("[desktop-bridge] upgrade for user=%s failed: %v", user, err)
			return
		}
		client := &desktopClient{
			user:    user,
			source:  RequestSource(r),
			conn:    conn,
			pending: map[string]chan resultMsg{},
		}
		// Bounded frames. A tool result can carry a screenshot, so the
		// ceiling is generous, but any key holder could otherwise send one
		// frame big enough to exhaust memory.
		conn.SetReadLimit(desktopMaxFrame)
		// The newest connection takes every from_client_* call and receives
		// installs, so a second connection while one is live is either a
		// second machine of the owner's or someone holding their key. Only
		// the owner can tell which, so they are told.
		if prior := desktopReg.clientsFor(user); len(prior) > 0 && !desktopSameSource(prior, client.source) {
			Warn("[desktop-bridge] user=%s: another desktop connected from %s while %d was already connected; it now takes desktop tool calls", user, r.RemoteAddr, len(prior))
			if RootDB != nil {
				notices.Record(RootDB, notices.Notice{
					Owner: user, Kind: notices.KindReport,
					Title: "Another desktop connection took over your desktop tools",
					Body: "A second gohort-desktop connection signed in with your key while one was already connected, and desktop tool calls now go to it. " +
						"If that was you opening the app on another machine, nothing needs doing. If not, rotate your desktop key and any personal access token with the Desktop bridge scope on your Account page.",
				})
			}
		}
		desktopReg.add(client)
		Log("[desktop-bridge] connected user=%s remote=%s", user, r.RemoteAddr)

		// Read deadline + pong handler keep the connection alive.
		// Each pong from the client extends the read deadline; if
		// no pong arrives within the window, ReadMessage errors and
		// the loop exits, cleaning up.
		conn.SetReadDeadline(time.Now().Add(desktopReadDeadline()))
		conn.SetPongHandler(func(string) error {
			conn.SetReadDeadline(time.Now().Add(desktopReadDeadline()))
			return nil
		})

		// Background ping loop — fires until conn closes.
		stop := make(chan struct{})
		go client.pingLoop(stop)

		defer func() {
			close(stop)
			desktopReg.remove(client)
			client.markClosed()
			conn.Close()
			Log("[desktop-bridge] disconnected user=%s", user)
		}()

		client.readPump()
	}
}

// desktopSameSource reports whether every live connection came from source:
// the same machine reconnecting before its old connection timed out.
func desktopSameSource(clients []*desktopClient, source string) bool {
	for _, c := range clients {
		if c.source != source {
			return false
		}
	}
	return true
}

// desktopMaxFrame bounds one message from a desktop client.
const desktopMaxFrame = 32 << 20

func (c *desktopClient) pingLoop(stop <-chan struct{}) {
	t := time.NewTicker(desktopPingInterval())
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			c.writeMu.Lock()
			err := c.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
			c.writeMu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

func (c *desktopClient) readPump() {
	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		var head struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(data, &head); err != nil {
			continue
		}
		switch head.Type {
		case "announce":
			var m announceMsg
			if err := json.Unmarshal(data, &m); err != nil {
				continue
			}
			c.mu.Lock()
			c.tools = m.Tools
			c.mu.Unlock()
			// Persist the surface so the agent's catalog stays stable
			// across desktop disconnect/reconnect. LocalToolsForUser
			// merges live + persisted; calls to an offline tool return
			// a clean "open your desktop" error.
			persistDesktopKnownTools(c.user, m.Tools)
			names := make([]string, 0, len(m.Tools))
			for _, t := range m.Tools {
				names = append(names, t.Name)
			}
			Log("[desktop-bridge] user=%s announced %d tool(s): %v", c.user, len(m.Tools), names)
		case "result":
			var m resultMsg
			if err := json.Unmarshal(data, &m); err != nil {
				continue
			}
			c.mu.Lock()
			ch, ok := c.pending[m.ID]
			if ok {
				delete(c.pending, m.ID)
			}
			c.mu.Unlock()
			if ok {
				select {
				case ch <- m:
				default:
				}
			}
		default:
			// Unknown — ignore. Forward-compat for future message types.
		}
	}
}

// markClosed signals every in-flight Run() that the connection died
// so they don't block forever waiting for a result that won't come.
func (c *desktopClient) markClosed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	c.closedAt = time.Now()
	for id, ch := range c.pending {
		select {
		case ch <- resultMsg{ID: id, Error: "desktop client disconnected"}:
		default:
		}
		delete(c.pending, id)
	}
}

// invoke fires a tool call over the WS and waits for the matching
// result. The per-call deadline guards against a hung desktop or
// lost result frame.
func (c *desktopClient) invoke(name string, args map[string]any) (string, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return "", errors.New("desktop disconnected")
	}
	c.nextID++
	id := fmt.Sprintf("%d", c.nextID)
	ch := make(chan resultMsg, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	frame, _ := json.Marshal(invokeMsg{Type: "invoke", ID: id, Name: name, Args: args})
	c.writeMu.Lock()
	c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	err := c.conn.WriteMessage(websocket.TextMessage, frame)
	c.writeMu.Unlock()
	if err != nil {
		return "", fmt.Errorf("send to desktop: %w", err)
	}

	select {
	case res := <-ch:
		if res.Error != "" {
			return "", errors.New(res.Error)
		}
		return res.Result, nil
	case <-time.After(desktopInvokeDeadline()):
		return "", fmt.Errorf("desktop tool %q timed out after %s", name, desktopInvokeDeadline())
	}
}

// writeFrame sends a pre-marshaled control frame (e.g. an install) to the
// desktop, serialized against concurrent writes. Unlike invoke it doesn't wait
// for a reply — install is applied asynchronously on the daemon.
func (c *desktopClient) writeFrame(frame []byte) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("desktop disconnected")
	}
	c.mu.Unlock()
	c.writeMu.Lock()
	c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	err := c.conn.WriteMessage(websocket.TextMessage, frame)
	c.writeMu.Unlock()
	return err
}

// InstallToDesktop pushes a capability install to a user's connected desktop
// bridge(s). Returns the number of desktop connections the frame reached.
// Errors when the user has no desktop online — the caller (a desktop_* connector)
// surfaces that so an admin retries once the user's app is running. The daemon
// still gates applying the install behind its own consent layer.
func InstallToDesktop(user string, inst DesktopInstall) (int, error) {
	clients := desktopReg.clientsFor(user)
	if len(clients) == 0 {
		return 0, fmt.Errorf("no connected desktop bridge for user %q: the user must have the gohort desktop app running to install a desktop capability", user)
	}
	frame, err := json.Marshal(desktopInstallMsg{Type: "install", DesktopInstall: inst})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range clients {
		if err := c.writeFrame(frame); err != nil {
			Warn("[desktop-bridge] install to user=%s failed on one conn: %v", user, err)
			continue
		}
		n++
	}
	if n == 0 {
		return 0, fmt.Errorf("failed to deliver install to any desktop connection for %q", user)
	}
	return n, nil
}

// add/remove maintain the per-user list. The list shape (not single
// pointer) lets multiple desktops connect for the same user — each
// just adds another callable surface.
func (r *desktopRegistry) add(c *desktopClient) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byUser[c.user] = append(r.byUser[c.user], c)
}

func (r *desktopRegistry) remove(c *desktopClient) {
	r.mu.Lock()
	defer r.mu.Unlock()
	list := r.byUser[c.user]
	out := list[:0]
	for _, k := range list {
		if k != c {
			out = append(out, k)
		}
	}
	if len(out) == 0 {
		delete(r.byUser, c.user)
	} else {
		r.byUser[c.user] = out
	}
}

func (r *desktopRegistry) clientsFor(user string) []*desktopClient {
	r.mu.RLock()
	defer r.mu.RUnlock()
	list := r.byUser[user]
	out := make([]*desktopClient, len(list))
	copy(out, list)
	return out
}

// desktopKnownToolsTable persists the per-user tool surface across
// disconnects. Written on every announce; read on LocalToolsForUser
// when no live clients are present so the LLM still sees the surface
// (and gets a clean "open your desktop" error if it calls one offline)
// instead of having tools silently appear and disappear from its
// catalog as the user opens / closes the desktop client.
const desktopKnownToolsTable = "desktop_known_tools"

// persistDesktopKnownTools stores the connected desktop's announced
// tool descriptors. Writes to RootDB so the data survives process
// restarts and reaches every chat surface (desktop, browser, phantom)
// uniformly.
//
// The announce is AUTHORITATIVE: it replaces the prior set rather than
// unioning with it. An earlier version merged-to-avoid-shrinking (so a
// partial plugin load wouldn't drop tools), but the desktop announces
// its FULL catalog on connect, and the union meant a tool REMOVED from
// a new build (e.g. a capability ripped out) lingered in the persisted
// surface forever and kept being offered to the LLM. Replace fixes that
// while preserving offline stability: the last announce persists for
// the disconnect window, so the catalog doesn't flicker as the desktop
// comes and goes — it only changes when the desktop says it changed.
func persistDesktopKnownTools(user string, tools []DesktopToolDescriptor) {
	if user == "" || RootDB == nil {
		return
	}
	RootDB.Set(desktopKnownToolsTable, user, tools)
}

// loadDesktopKnownTools returns the persisted tool surface for the
// user. Nil when no record exists.
func loadDesktopKnownTools(user string) []DesktopToolDescriptor {
	if user == "" || RootDB == nil {
		return nil
	}
	var out []DesktopToolDescriptor
	RootDB.Get(desktopKnownToolsTable, user, &out)
	return out
}

// ClientToolPrefix marks a tool in the LLM-visible catalog as one that runs on
// the user's gohort-desktop rather than on the server.
//
// An UNDERSCORE, not the dot this used to be. Every provider validates tool
// names against ^[a-zA-Z0-9_-]{1,128}$ (see validLLMToolName), and a dot is
// outside that class — so every single desktop tool failed the check and the
// name guard in llm.go dropped the whole surface from the catalog on every
// call. The bridge silently had no tools; nothing errored, the model just
// never saw them. Same trap the remote-MCP names hit (mcpExposedName), one
// seam later.
const ClientToolPrefix = "from_client_"

// clientToolPrefixLegacy is the dotted spelling this surface used before.
// Kept for RECOGNITION only — never for minting. Agent allow-lists persisted
// under the old names are still on disk, and IsClientToolName has to keep
// matching them or a saved allow-list entry would stop resolving to a tool.
const clientToolPrefixLegacy = "from_client."

// IsClientToolName reports whether name addresses the desktop-bridge surface,
// in either the current or the legacy spelling. Use this rather than a bare
// HasPrefix: the call sites are authorization and resolution gates, and a gate
// that recognizes only one of the two spellings mis-classifies stored names.
func IsClientToolName(name string) bool {
	return strings.HasPrefix(name, ClientToolPrefix) || strings.HasPrefix(name, clientToolPrefixLegacy)
}

// ClientToolName is the LLM-facing name for one desktop tool: the prefix plus
// the announced name, sanitized into the provider-accepted character class and
// capped to length. Returns "" when nothing usable survives, which the caller
// treats as "don't offer this tool" — a nameless tool can't be called anyway.
//
// The desktop names its own tools, so this has to sanitize rather than trust:
// it's the same reason mcpExposedName exists for remote MCP servers.
func ClientToolName(raw string) string {
	s := sanitizeToolName(raw)
	if s == "" {
		return ""
	}
	full := ClientToolPrefix + s
	if len(full) > maxLLMToolNameBytes {
		full = strings.Trim(full[:maxLLMToolNameBytes], "_")
	}
	return full
}

// LocalToolsForUser returns ChatTool wrappers for the user's desktop
// tool surface. Always returns the same surface whether the desktop
// is currently connected or not — agents see a stable catalog instead
// of tools appearing / disappearing as the desktop comes and goes.
// At call time, the wrapper resolves a live client; if none is
// connected, the call returns a clean "your gohort-desktop isn't
// connected" error the LLM can relay to the user.
//
// Returns nil only when the user has NEVER registered a desktop
// (no live clients AND nothing persisted).
//
// Tool names are prefixed with ClientToolPrefix so they're easy to
// distinguish in the LLM-visible catalog and don't collide with
// server-side tools.
//
// The map is keyed by the EXPOSED (sanitized) name, not the raw one the
// desktop announced. Two raw names can sanitize to the same string — most
// concretely a desktop that upgraded from the dotted naming, whose old
// "contacts.lookup" sits in the persisted set while the live connection
// announces "contacts_lookup". Keying on raw would emit both, and the LLM
// would see one name twice.
func LocalToolsForUser(user string) []ChatTool {
	clients := desktopReg.clientsFor(user)
	// Walk live tools newest-client-first so the latest connection's
	// schema wins for any name collision.
	seen := map[string]DesktopToolDescriptor{}
	// A user profile may lend only some of the computer's tools
	// (core/userprofile); named as the bridge announces them.
	profile, profiled := userProfileFor(user)
	keep := func(t DesktopToolDescriptor) {
		if profiled && !profile.LendsTool(t.Name) {
			return
		}
		exposed := ClientToolName(t.Name)
		if exposed == "" {
			return // nothing survived sanitizing; unaddressable, so don't offer it
		}
		if _, dup := seen[exposed]; dup {
			return
		}
		seen[exposed] = t
	}
	for i := len(clients) - 1; i >= 0; i-- {
		c := clients[i]
		c.mu.Lock()
		for _, t := range c.tools {
			keep(t)
		}
		c.mu.Unlock()
	}
	// Layer persisted tools on top — covers the "desktop was here,
	// now offline" case so the agent still sees the catalog.
	for _, t := range loadDesktopKnownTools(user) {
		keep(t)
	}
	if len(seen) == 0 {
		return nil
	}
	// Emit in NAME-SORTED order. `seen` is a map, so a raw range would
	// order the from_client_* tools randomly every call — and tool ORDER
	// (not just per-tool schema) is part of the prompt the worker caches,
	// so a shuffling catalog breaks the prompt-cache prefix and forces a
	// full re-prefill every turn (the Chat-only cache thrash: only the
	// desktop client surfaces these tools). Sorting keeps the catalog
	// byte-stable across turns.
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ChatTool, 0, len(seen))
	for _, name := range names {
		out = append(out, &desktopChatTool{user: user, desc: seen[name], exposed: name})
	}
	return out
}

// desktopChatTool implements core.ChatTool by proxying Run() over
// whichever live WS connection the user has at call time. Name is
// rewritten with the ClientToolPrefix so the LLM sees a
// clearly-distinct surface.
//
// exposed is the LLM-facing name, computed once by LocalToolsForUser.
// desc.Name stays the RAW name the desktop announced, and Run sends
// that one over the wire — so sanitizing the exposed name can never
// break dispatch, and an older desktop that still names its tools with
// dots keeps working against a new server.
//
// Resolves the client at CALL time (not registration time) so the
// catalog stays stable even as the desktop disconnects/reconnects.
// An offline tool call returns a clean error the LLM can relay; the
// catalog doesn't churn.
type desktopChatTool struct {
	user    string
	exposed string
	desc    DesktopToolDescriptor
}

func (t *desktopChatTool) Name() string {
	return t.exposed
}

func (t *desktopChatTool) Desc() string {
	return t.desc.Desc + " (runs on the user's gohort-desktop client: works when they are writing from the desktop app and it is connected; returns a clean error otherwise)"
}

func (t *desktopChatTool) Params() map[string]ToolParam {
	return t.desc.Params
}

func (t *desktopChatTool) Run(args map[string]any) (string, error) {
	clients := desktopReg.clientsFor(t.user)
	if len(clients) == 0 {
		return "", fmt.Errorf("your gohort-desktop client isn't connected: open it (it's the gohort app on your Mac / Windows) and try again. The %q tool runs there, not on the server", t.desc.Name)
	}
	// Newest-connected wins (matches LocalToolsForUser's dedup order
	// for live announces).
	return clients[len(clients)-1].invoke(t.desc.Name, args)
}

// --- user profiles (core/userprofile) --------------------------------------

func init() { userprofile.SetResolver(userProfileFor) }

// userProfileFor is the profile that shapes user, ok false for none. An
// administrator is never shaped by one: a profile that could take API keys or
// a feature from the people who manage profiles could lock them out. It is
// userprofile.Of's resolver, the side that knows teams and administrators.
func userProfileFor(user string) (userprofile.Profile, bool) {
	if user == "" || UserIsAdmin(user) {
		return userprofile.Profile{}, false
	}
	return userprofile.For(user, func(team string) bool { return userInTeam(user, team) })
}

// profileOf is the profile that shapes what a request is shown: the desktop
// app's person's always, and a browser's when their profile says so
// (AlsoWeb). ok is false for anyone no profile shapes, and for an
// administrator.
func profileOf(r *http.Request) (userprofile.Profile, bool) {
	if who := DesktopClientUser(r); who != "" {
		return userProfileFor(who)
	}
	if who := AuthCurrentUser(r); who != "" {
		if p, ok := userProfileFor(who); ok && p.AlsoWeb {
			return p, true
		}
	}
	return userprofile.Profile{}, false
}
