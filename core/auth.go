package core

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cmcoffee/gohort/core/accountname"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/displayname"
	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/core/oidc"
	"github.com/cmcoffee/gohort/core/ui"
	"golang.org/x/crypto/bcrypt"
)

const (
	auth_cookie_name = "gohort_session"
)

// AuthEnabled reports whether authentication is configured (at least
// one user exists in the database).
var AuthEnabled func() bool

// AuthDB provides the database handle used for auth. Set by the
// application at startup.
var AuthDB func() Database

// AuthSignupAllowed reports whether self-service signup is enabled.
// Loaded from the web_config table at startup.
var AuthSignupAllowed func() bool

// AuthSessionDays returns the session duration in days.
// Loaded from web_config; defaults to 7.
var AuthSessionDays func() int

// AuthAPIKey returns the configured API key for machine-to-machine
// access (e.g. external API endpoints). Empty means disabled.
var AuthAPIKey func() string

// AuthAPIKeyAllowQuery reports whether the deployment key is still accepted in
// the URL (?key=) as well as in its header. Nil or false means header only,
// which is the default: a credential in a URL reaches browser history, Referer
// headers on any outbound link, and the log of every proxy in between, and a
// deployment that has to keep the old spelling working should have to say so.
//
// A func var rather than a tunable because this is read on EVERY request, and
// because it belongs with AuthAPIKey above: the same setup menu that sets the
// key decides how it may be presented.
var AuthAPIKeyAllowQuery func() bool

// AuthMaxAttempts returns the failed login attempts at one account from one
// address before that pair is locked (loginLockKeys). Defaults to 5.
var AuthMaxAttempts func() int

// AuthLockoutMinutes returns how long a lockout lasts. Defaults to 15.
var AuthLockoutMinutes func() int

// passwordFloor is the fewest characters any password setting allows, and
// passwordMax the most a password may have.
const (
	passwordFloor = 8
	passwordMax   = 128
)

// PasswordProblem is why pw cannot be set as a password under the
// deployment's rule, or "" when it can. Every place a password is set or
// changed asks it, so the rule is one rule; a password already set is not
// re-judged.
func PasswordProblem(pw string) string {
	minLen, special := passwordPolicy()
	rule := fmt.Sprintf("Use at least %d characters", minLen)
	if special {
		rule += ", including one that is not a letter, digit or space (such as ! or -)"
	}
	n := utf8.RuneCountInString(pw)
	switch {
	case n > passwordMax:
		return fmt.Sprintf("Use %d characters or fewer.", passwordMax)
	case n < minLen:
		return rule + "."
	case special && !strings.ContainsFunc(pw, isPasswordSpecial):
		return rule + "."
	}
	return ""
}

// passwordPolicy is the deployment's password rule, as the System page saves
// it: the fewest characters a new password may have, never under
// passwordFloor, and whether it needs a special character. Unset or
// unreadable is the floor with a special character: anything but an explicit
// "off" requires one.
func passwordPolicy() (minLen int, special bool) {
	if AuthDB == nil {
		return passwordFloor, true
	}
	db := AuthDB()
	if db == nil {
		return passwordFloor, true
	}
	var n int
	var s string
	db.Get(WebTable, "password_min_length", &n)
	db.Get(WebTable, "password_require_special", &s)
	return max(n, passwordFloor), s != "off"
}

// isPasswordSpecial reports whether r counts as a special character: printable
// and not a letter, digit or space.
func isPasswordSpecial(r rune) bool {
	return unicode.IsPrint(r) && !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsSpace(r)
}

// authPublicPaths holds paths that bypass cookie auth entirely.
// Apps register these via RegisterPublicPath for endpoints that
// handle their own authentication (e.g. API key in query param).
var (
	authPublicMu    sync.Mutex
	authPublicPaths = make(map[string]bool)
)

// RegisterPublicPath marks a URL path as publicly accessible,
// bypassing the cookie auth middleware. The endpoint is responsible
// for its own authentication.
func RegisterPublicPath(path string) {
	authPublicMu.Lock()
	authPublicPaths[path] = true
	authPublicMu.Unlock()
}

// isPublicPath checks whether the given path is registered as public.
// Exact registrations match only that path; registrations ending in "/"
// act as prefix matches (e.g. "/relay/api/ack/" matches "/relay/api/ack/xyz").
func isPublicPath(path string) bool {
	authPublicMu.Lock()
	defer authPublicMu.Unlock()
	if authPublicPaths[path] {
		return true
	}
	for p := range authPublicPaths {
		if len(p) > 0 && p[len(p)-1] == '/' && strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// hostCannotBeRebound reports whether a request's Host names something a
// third-party site cannot point at this machine: an IP address, localhost, a
// single-label name or a local-only suffix, or the configured dashboard host.
// A rebinding attack needs a name its author controls, which is a public,
// dotted domain.
func hostCannotBeRebound(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]."))
	if host == "" || net.ParseIP(host) != nil || host == "localhost" || !strings.Contains(host, ".") {
		return true
	}
	for _, sfx := range []string{".localhost", ".local", ".lan", ".home.arpa", ".internal", ".localdomain"} {
		if strings.HasSuffix(host, sfx) {
			return true
		}
	}
	if u, err := url.Parse(DashboardURL()); err == nil && strings.EqualFold(u.Hostname(), host) {
		return true
	}
	return false
}

// isPublicRequest is isPublicPath for a request, read the way the router
// reads it. The gate matched the DECODED path while the router matches the
// escaped one and does not clean %2e%2e or %2f, so a path like
// /<public prefix>%2f..%2f<anything> passed as public here and was routed
// somewhere else entirely. Public means public in both readings, with no dot
// segments: a public endpoint never needs one, and refusing only sends the
// request through the login check.
func isPublicRequest(r *http.Request) bool {
	p := r.URL.Path
	if !isPublicPath(p) {
		return false
	}
	if raw := r.URL.RawPath; raw != "" && !isPublicPath(raw) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// authSession tracks an active login session.
type authSession struct {
	User    string `json:"user"`
	Created int64  `json:"created"`
	Expires int64  `json:"expires"`
}

// session cache to avoid hitting the database on every request.
var (
	sessionMu    sync.RWMutex
	sessionCache = make(map[string]*authSession)
)

// --- Lockout tracking ---

type lockoutEntry struct {
	Attempts int
	LastFail time.Time
	Locked   time.Time // when the lockout started; zero if not locked
}

var (
	lockoutMu sync.Mutex
	lockouts  = make(map[string]*lockoutEntry)
)

func maxAttempts() int {
	if AuthMaxAttempts != nil {
		if n := AuthMaxAttempts(); n > 0 {
			return n
		}
	}
	return 5
}

func lockoutDuration() time.Duration {
	if AuthLockoutMinutes != nil {
		if n := AuthLockoutMinutes(); n > 0 {
			return time.Duration(n) * time.Minute
		}
	}
	return 15 * time.Minute
}

// lockoutSources caps the tracking map; makeLockoutRoom says what gives way
// when it is full.
const lockoutSources = 4096

// loginSource is the address a login is counted by: an IPv6 address taken as
// its /64 (one host holds the whole block, so counting single addresses gave
// it unlimited fresh ones).
func loginSource(ip net.IP) string {
	if ip == nil {
		return ""
	}
	if ip.To4() == nil {
		return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
	}
	return ip.String()
}

// lockoutListing is the activity log's line for a lockout beginning on key.
// The account named on the row is the one the locking attempt typed; for an
// address's lockout that is only the last of the accounts it tried.
func lockoutListing(key string) string {
	mins := int(lockoutDuration().Minutes())
	switch {
	case strings.HasPrefix(key, "src:"):
		return fmt.Sprintf("locked out: this address, after failed attempts across accounts; refused for %d minutes, further attempts not listed", mins)
	case strings.HasPrefix(key, "acct:"):
		return fmt.Sprintf("locked out: this account, after failed attempts from several addresses; refused for %d minutes except from a browser it has signed in from, further attempts not listed", mins)
	}
	return fmt.Sprintf("locked out: this account from this address, after repeated failed attempts; refused for %d minutes, further attempts not listed", mins)
}

// loginLockKeys are the counters a failed login charges:
//   - "pair:" the account from this address, at the attempt limit: one
//     person's mistakes lock only them, from there, not everyone behind the
//     same office address;
//   - "src:" the address over every account, so one address cannot guess
//     account after account;
//   - "acct:" the account over every address, so guesses spread across
//     many addresses still meet a limit.
//
// The two wide ones are looser (accountAttemptsFactor), and a sign-in the
// account has made before (knownSignIn) passes them, so neither hands anyone
// a way to lock the owner, or an office, out.
func loginLockKeys(ip net.IP, username string) []string {
	src := loginSource(ip)
	u := strings.ToLower(strings.TrimSpace(username))
	keys := []string{"pair:" + u + "|" + src, "src:" + src}
	if u != "" {
		keys = append(keys, "acct:"+u)
	}
	return keys
}

const accountAttemptsFactor = 4

func attemptsFor(key string) int {
	if wideLockKey(key) {
		return maxAttempts() * accountAttemptsFactor
	}
	return maxAttempts()
}

// wideLockKey is a counter over many accounts or many addresses, which a
// known sign-in passes.
func wideLockKey(key string) bool { return !strings.HasPrefix(key, "pair:") }

// --- Known sign-ins ---
//
// What an account has signed in from before: the addresses, and a cookie
// left in the browser. Kept in memory like the counters, for knownSignInFor;
// both start over when gohort restarts.

const (
	signInDeviceCookie = "gohort_known_signin"
	knownSignInFor     = 30 * 24 * time.Hour
	knownSignInsKept   = 32 // per account
)

var knownSignIns = struct {
	sync.Mutex
	m map[string]map[string]time.Time // account -> "src:"/"dev:" marker -> when
}{m: map[string]map[string]time.Time{}}

// knownSignIn says whether this login is one the account has made before:
// from a browser holding its sign-in cookie, or from an address it signed in
// from.
func knownSignIn(r *http.Request, username, src string) bool {
	u := strings.ToLower(strings.TrimSpace(username))
	if u == "" {
		return false
	}
	knownSignIns.Lock()
	defer knownSignIns.Unlock()
	marks := knownSignIns.m[u]
	fresh := func(k string) bool {
		at, ok := marks[k]
		return ok && time.Since(at) < knownSignInFor
	}
	if c, err := r.Cookie(signInDeviceCookie); err == nil && c.Value != "" && fresh("dev:"+c.Value) {
		return true
	}
	return src != "" && fresh("src:"+src)
}

// rememberSignIn records a sign-in that worked: its address, and a cookie for
// the browser (kept when it already holds one for this account).
func rememberSignIn(w http.ResponseWriter, r *http.Request, username, src string) {
	u := strings.ToLower(strings.TrimSpace(username))
	if u == "" {
		return
	}
	tok := ""
	knownSignIns.Lock()
	marks := knownSignIns.m[u]
	if marks == nil {
		marks = map[string]time.Time{}
		knownSignIns.m[u] = marks
	}
	if c, err := r.Cookie(signInDeviceCookie); err == nil && c.Value != "" {
		if _, ok := marks["dev:"+c.Value]; ok {
			tok = c.Value
		}
	}
	if tok == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err == nil {
			tok = hex.EncodeToString(b)
		}
	}
	now := time.Now()
	if src != "" {
		marks["src:"+src] = now
	}
	if tok != "" {
		marks["dev:"+tok] = now
	}
	for len(marks) > knownSignInsKept {
		oldest, at := "", now
		for k, t := range marks {
			if t.Before(at) {
				oldest, at = k, t
			}
		}
		if oldest == "" {
			break
		}
		delete(marks, oldest)
	}
	knownSignIns.Unlock()
	if tok != "" {
		http.SetCookie(w, &http.Cookie{
			Name: signInDeviceCookie, Value: tok, Path: "/login", HttpOnly: true,
			SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(r), MaxAge: int(knownSignInFor.Seconds()),
		})
	}
}

// recordFailedLogin increments the failure count for a key and locks it out
// if the threshold is reached. It reports whether the key is now locked, and
// whether this failure is the one that locked it.
func recordFailedLogin(ip string) (locked, newly bool) {
	lockoutMu.Lock()
	defer lockoutMu.Unlock()

	entry, ok := lockouts[ip]
	if !ok {
		if len(lockouts) >= lockoutSources && !makeLockoutRoom(ip) {
			return false, false
		}
		entry = &lockoutEntry{}
		lockouts[ip] = entry
	}

	// If currently locked, check if the lockout has expired.
	if !entry.Locked.IsZero() {
		if time.Since(entry.Locked) < lockoutDuration() {
			return true, false
		}
		// Lockout expired, reset.
		entry.Attempts = 0
		entry.Locked = time.Time{}
	}

	entry.Attempts++
	entry.LastFail = time.Now()

	if entry.Attempts >= attemptsFor(ip) {
		entry.Locked = time.Now()
		return true, true
	}
	return false, false
}

// makeLockoutRoom frees a place for key in the full lockouts map; lockoutMu
// is held. Entries whose window has passed go first. Past that the map holds
// lockoutSources and no more:
//   - a new address ("src:") takes the place of the oldest counter that has
//     not locked. A lockout is never dropped, or a run of new addresses
//     would lift it;
//   - a new account counter ("pair:", "acct:") is not kept. Its attempt still
//     counts against the address, and the names a stranger types no longer
//     grow the map.
func makeLockoutRoom(key string) bool {
	for k, e := range lockouts {
		if e.Locked.IsZero() && time.Since(e.LastFail) >= lockoutDuration() ||
			!e.Locked.IsZero() && time.Since(e.Locked) >= lockoutDuration() {
			delete(lockouts, k)
		}
	}
	if len(lockouts) < lockoutSources {
		return true
	}
	if !strings.HasPrefix(key, "src:") {
		return false
	}
	oldest, at := "", time.Time{}
	for k, e := range lockouts {
		if !e.Locked.IsZero() {
			continue
		}
		if oldest == "" || e.LastFail.Before(at) {
			oldest, at = k, e.LastFail
		}
	}
	if oldest == "" {
		return false
	}
	delete(lockouts, oldest)
	return true
}

// isLockedOut reports whether an IP is currently locked out.
func isLockedOut(ip string) bool {
	lockoutMu.Lock()
	defer lockoutMu.Unlock()

	entry, ok := lockouts[ip]
	if !ok {
		return false
	}
	if entry.Locked.IsZero() {
		return false
	}
	if time.Since(entry.Locked) >= lockoutDuration() {
		// Expired, clear it.
		entry.Attempts = 0
		entry.Locked = time.Time{}
		return false
	}
	return true
}

// clearLockout resets the failure count for an IP on successful login.
func clearLockout(ip string) {
	lockoutMu.Lock()
	defer lockoutMu.Unlock()
	delete(lockouts, ip)
}

// --- Password reset tokens ---

func resetTokenExpiry() time.Duration { return TuneDuration("tune_reset_token_expiry") }

func init() {
	RegisterTunable(TunableSpec{Key: "tune_reset_token_expiry", Category: "Sign-in & security", Label: "Password reset token expiry", Help: "How long a password-reset link stays valid after it is issued.", Kind: KindHours, Default: 1, Min: 1, Max: 72})
}

type resetToken struct {
	Username string `json:"username"`
	Expires  int64  `json:"expires"`
}

// createResetToken generates a password reset token for a user and
// stores it in the database. Returns the token string.
//
// Stored under a hash of the token, as sessions are: the link in the mail is
// the credential, and a database read must not hand out working ones.
func createResetToken(db Database, username string) string {
	token := generateToken()
	db.Set(AuthResetTable, sessionStoreKey(token), resetToken{
		Username: username,
		Expires:  time.Now().Add(resetTokenExpiry()).Unix(),
	})
	return token
}

// loadResetToken reads a token's record, moving one stored under the raw
// token (issued before tokens were hashed) to its hashed key. A presented
// value that is itself a stored key is refused.
func loadResetToken(db Database, token string) (resetToken, bool) {
	var rt resetToken
	if token == "" || strings.HasPrefix(token, "sha256:") {
		return rt, false
	}
	if db.Get(AuthResetTable, sessionStoreKey(token), &rt) {
		return rt, true
	}
	if !db.Get(AuthResetTable, token, &rt) {
		return rt, false
	}
	db.Set(AuthResetTable, sessionStoreKey(token), rt)
	db.Unset(AuthResetTable, token)
	return rt, true
}

// validateResetToken checks a reset token and returns the username if valid.
func validateResetToken(db Database, token string) (string, bool) {
	rt, ok := loadResetToken(db, token)
	if !ok {
		return "", false
	}
	if time.Now().Unix() >= rt.Expires {
		db.Unset(AuthResetTable, sessionStoreKey(token))
		return "", false
	}
	return rt.Username, true
}

// consumeResetToken validates and removes a reset token.
func consumeResetToken(db Database, token string) (string, bool) {
	username, ok := validateResetToken(db, token)
	if ok {
		db.Unset(AuthResetTable, sessionStoreKey(token))
	}
	return username, ok
}

// AuthUser represents a stored user account.
type AuthUser struct {
	Username string `json:"username"`
	// DisplayName is the name the account goes by (core/displayname, and
	// me.go): a label, never a key, and optional.
	DisplayName      string   `json:"display_name,omitempty"`
	PassHash         string   `json:"pass_hash"` // bcrypt hash ($2...); a legacy SHA-256 hex is kept under bcrypt at start (AuthWrapLegacyHashes) and upgrades on next login
	Admin            bool     `json:"admin"`
	Pending          bool     `json:"pending,omitempty"`           // true if awaiting admin approval
	Apps             []string `json:"apps,omitempty"`              // allowed app paths; empty = use defaults
	Groups           []string `json:"groups,omitempty"`            // assigned app-group IDs; each expands to its apps (see AuthResolveUserApps)
	NotifyDefault    bool     `json:"notify_default,omitempty"`    // persistent notify preference
	PrivateMode      bool     `json:"private_mode,omitempty"`      // persistent chat private-mode preference — DEPRECATED global fallback; per-agent override lives in PrivateModePerAgent
	InferredDisabled bool     `json:"inferred_disabled,omitempty"` // persistent per-user toggle: when true, suppresses the Reference Memory layer for this user across agents (memory_save/memory_search/memory_forget stripped, synthesis auto-ingest skipped, derived chunks excluded from recall). Per-agent override lives in InferredDisabledPerAgent. (Renamed from KnowledgeDisabled — the toggle never controlled the Knowledge layer; it controlled what is now called Reference Memory.)

	// PrivateModePerAgent / InferredDisabledPerAgent are per-(user, agent)
	// overrides for the corresponding global toggles. Keyed by agent ID.
	// Lookup precedence: per-agent override → global PrivateMode/
	// InferredDisabled → false. Lets different agents remember their
	// own preferred stance for the same user — flip Fresh ON for Tax bot
	// without it bleeding into Chat.
	PrivateModePerAgent      map[string]bool `json:"private_mode_per_agent,omitempty"`
	InferredDisabledPerAgent map[string]bool `json:"inferred_disabled_per_agent,omitempty"`

	// NotifyForward is where Notifications are FORWARDED, beyond being kept:
	// "off", "email", "phone", or "both". Empty means NEVER CHOSEN, which is a
	// different thing from off and resolves differently — see
	// ResolveNotifyForward.
	//
	// A tri-state string rather than a bool or an empty-means-off convention,
	// because those cannot tell "I said no" from "nobody asked me yet", and
	// this setting needs to: the first is a decision to respect and the second
	// is a default to supply. (kvlite/gob also drops a *bool pointing at false,
	// so a pointer would not survive the round trip either.)
	NotifyForward string `json:"notify_forward,omitempty"`

	// Timezone is the user's personal IANA zone (e.g. "America/New_York").
	// Empty = fall back to the deployment zone. Resolved via UserLocation;
	// used for the user's turn stamp and the day boundaries of schedules they
	// own. Set/read through AuthSetUserTimezone / AuthGetUserTimezone.
	Timezone string `json:"timezone,omitempty"`
	// UITheme and UIStyle are the person's own theme and style, "" following
	// the deployment's. Used only while the administrator lets people choose
	// (core/look).
	UITheme string `json:"ui_theme,omitempty"`
	UIStyle string `json:"ui_style,omitempty"`
	// TimezoneFromBrowser marks a Timezone the person's browser set (me.go),
	// which the next browser report may move. A Timezone without it was
	// chosen on the account page and stays put; an empty one is waiting for
	// the first report.
	TimezoneFromBrowser bool `json:"timezone_from_browser,omitempty"`

	// DefaultAgent is the user's preferred landing agent on the Agents chat
	// surface. "" = unset (the surface's default behavior — last-accessed);
	// anything else = a specific agent ID. Core only stores the string —
	// the chat surface owns the semantics and validates the value against
	// the agents the user can actually see. Set/read through
	// AuthSetDefaultAgent / AuthGetDefaultAgent.
	DefaultAgent string `json:"default_agent,omitempty"`

	// MainAgent is the person's go-to agent: where an ask that names no
	// agent goes (MCP), and where Agents opens unless they chose otherwise.
	// Set when the first-run wizard makes their assistant, and changeable on
	// the account page. Core only stores it; orchestrate resolves it
	// (main_agent.go), including for an account with none recorded.
	MainAgent string `json:"main_agent,omitempty"`

	// FirstRunDismissed records that the user skipped the Agents surface's
	// first-run setup (the guided personal-assistant wizard offered while
	// they own no agents of their own), so it isn't offered again on any
	// device. Stored here rather than a cookie so the dismissal follows
	// the user. Set/read through AuthSet/GetFirstRunDismissed.
	FirstRunDismissed bool `json:"first_run_dismissed,omitempty"`

	// GettingStartedHidden records that the person put the dashboard's
	// getting-started card away (gettingstarted.go). It goes away by itself
	// once every step that applies to them is done; this is for before.
	GettingStartedHidden bool `json:"getting_started_hidden,omitempty"`
}

// AuthSetNotifyDefault updates the user's persistent notify preference.
func AuthSetNotifyDefault(db Database, username string, enabled bool) {
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return
	}
	user.NotifyDefault = enabled
	db.Set(AuthTable, "user:"+username, user)
}

// AuthGetNotifyDefault returns the user's persistent notify preference.
func AuthGetNotifyDefault(db Database, username string) bool {
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return false
	}
	return user.NotifyDefault
}

// AuthGetUserTimezone returns the user's personal IANA zone, or "" when unset
// (meaning: use the deployment zone). Trimmed.
func AuthGetUserTimezone(db Database, username string) string {
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return ""
	}
	return strings.TrimSpace(user.Timezone)
}

// AuthSetUserTimezone stores the user's personal zone (canonical IANA name),
// chosen by them, so no browser moves it (me.go). "" returns them to
// following their browser. No-op on an unknown user.
func AuthSetUserTimezone(db Database, username, iana string) {
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return
	}
	user.Timezone = strings.TrimSpace(iana)
	user.TimezoneFromBrowser = false
	db.Set(AuthTable, "user:"+username, user)
}

// authGetNotifyForward returns where this user's notifications are forwarded:
// "", "email", "phone" or "both".
func authGetNotifyForward(db Database, username string) string {
	var user AuthUser
	if db == nil || !db.Get(AuthTable, "user:"+username, &user) {
		return ""
	}
	return strings.TrimSpace(user.NotifyForward)
}

// AuthSetNotifyForward stores it. Anything unrecognized becomes an explicit
// "off", so a typo in a hand-written call reads as a decision to send nothing
// rather than as never having been asked, which would hand the user back a
// default they had just declined.
func AuthSetNotifyForward(db Database, username, where string) {
	var user AuthUser
	if db == nil || !db.Get(AuthTable, "user:"+username, &user) {
		return
	}
	switch strings.TrimSpace(where) {
	case "email", "phone", "both":
		user.NotifyForward = strings.TrimSpace(where)
	default:
		user.NotifyForward = "off"
	}
	db.Set(AuthTable, "user:"+username, user)
}

// ResolveNotifyForward is where a user's notifications actually go.
//
// Unset resolves to OFF. Notifications are kept for everyone; whether they also
// chase you somewhere is opt-in, and nothing turns that on for you.
//
// An earlier version defaulted unset to PHONE for anyone reachable by text, to
// preserve what notify_me did before notifications existed. That was the wrong
// trade. It meant a setting nobody had touched was already sending, so the
// first thing an owner learned about the feature could be a text they never
// asked for, and the page they would go to stop it would say nothing had been
// configured. A default that acts is not a default; it is a decision made on
// somebody's behalf.
//
// Empty and "off" stay distinct even though they resolve the same way, because
// "has this person ever been asked" is worth being able to answer: it is what
// an onboarding prompt would key on, and collapsing the two now would mean
// inventing the distinction again later against data that has lost it.
func ResolveNotifyForward(db Database, username string) string {
	if where := authGetNotifyForward(db, username); where != "" {
		return where
	}
	return "off"
}

// AuthGetDefaultAgent returns the user's default-agent preference, or "" when
// unset (meaning: the surface's standard default). Trimmed.
func AuthGetDefaultAgent(db Database, username string) string {
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return ""
	}
	return strings.TrimSpace(user.DefaultAgent)
}

// AuthSetDefaultAgent stores the user's default-agent preference ("" to clear,
// "last" for last-accessed, or a specific agent ID). No-op on an unknown user.
func AuthSetDefaultAgent(db Database, username, value string) {
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return
	}
	user.DefaultAgent = strings.TrimSpace(value)
	db.Set(AuthTable, "user:"+username, user)
}

// AuthGetFirstRunDismissed returns whether the user has dismissed the Agents
// surface's first-run setup.
func AuthGetFirstRunDismissed(db Database, username string) bool {
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return false
	}
	return user.FirstRunDismissed
}

// AuthSetFirstRunDismissed records the user's first-run dismissal. No-op on an
// unknown user.
func AuthSetFirstRunDismissed(db Database, username string, dismissed bool) {
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return
	}
	user.FirstRunDismissed = dismissed
	db.Set(AuthTable, "user:"+username, user)
}

// AuthSetPrivateMode updates the user's persistent chat private-mode preference.
// If no user record exists yet (e.g. unauthenticated session, or pre-auth
// startup) the write is a no-op AND a warning is logged so silent
// non-persistence is visible in the operator's log.
func AuthSetPrivateMode(db Database, username string, enabled bool) {
	if username == "" {
		Log("[auth] AuthSetPrivateMode: empty username, preference NOT persisted")
		return
	}
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		Log("[auth] AuthSetPrivateMode: user %q not found, preference NOT persisted (sign in first)", username)
		return
	}
	user.PrivateMode = enabled
	db.Set(AuthTable, "user:"+username, user)
}

// AuthGetPrivateMode returns the user's persistent chat private-mode preference.
// Defaults to false when the user has no stored preference (same as NotifyDefault).
func AuthGetPrivateMode(db Database, username string) bool {
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return false
	}
	return user.PrivateMode
}

// AuthSetInferredDisabled updates the user's persistent Reference Memory
// suppression preference. When true, the Reference Memory layer is
// bypassed for every turn the user runs (memory_save / memory_search /
// memory_forget stripped, synthesis auto-ingest skipped, derived chunks
// excluded from auto-inject) regardless of the agent's DisableInferred
// default. Symmetric shape to AuthSetPrivateMode — same warn-on-missing
// policy. Renamed from AuthSetKnowledgeDisabled — the toggle never
// controlled the Knowledge layer; it controlled what is now called
// Reference Memory.
func AuthSetInferredDisabled(db Database, username string, disabled bool) {
	if username == "" {
		Log("[auth] AuthSetInferredDisabled: empty username, preference NOT persisted")
		return
	}
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		Log("[auth] AuthSetInferredDisabled: user %q not found, preference NOT persisted (sign in first)", username)
		return
	}
	user.InferredDisabled = disabled
	db.Set(AuthTable, "user:"+username, user)
}

// AuthGetInferredDisabled returns the user's persistent Reference Memory
// suppression preference. Defaults to false (= Reference Memory enabled).
func AuthGetInferredDisabled(db Database, username string) bool {
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return false
	}
	return user.InferredDisabled
}

// AuthGetPrivateModeForAgent is Private for one agent: the agent's own
// setting when the person set it either way, else their Private mode by
// default (PrivateMode, on the Account page). Setting it on one agent used
// to end the default for every other agent, so Private mode by default
// stopped working after one click.
func AuthGetPrivateModeForAgent(db Database, username, agentID string) bool {
	if agentID == "" {
		return AuthGetPrivateMode(db, username)
	}
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return false
	}
	if v, ok := user.PrivateModePerAgent[agentID]; ok {
		return v
	}
	return user.PrivateMode
}

// AuthSetPrivateModeForAgent writes the per-(user, agent) Private
// toggle override. Empty agentID writes the global instead (caller
// is asking about the deployment-wide default).
func AuthSetPrivateModeForAgent(db Database, username, agentID string, enabled bool) {
	if agentID == "" {
		AuthSetPrivateMode(db, username, enabled)
		return
	}
	if username == "" {
		Log("[auth] AuthSetPrivateModeForAgent: empty username, preference NOT persisted")
		return
	}
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		Log("[auth] AuthSetPrivateModeForAgent: user %q not found, preference NOT persisted", username)
		return
	}
	if user.PrivateModePerAgent == nil {
		user.PrivateModePerAgent = map[string]bool{}
	}
	user.PrivateModePerAgent[agentID] = enabled
	db.Set(AuthTable, "user:"+username, user)
}

// AuthGetInferredDisabledForAgent is Fresh for one agent: the agent's own
// setting when the person set it either way, else their Fresh by default
// (InferredDisabled). Setting it on one agent used to end the default for
// every other agent, so Fresh by default stopped working after one click.
func AuthGetInferredDisabledForAgent(db Database, username, agentID string) bool {
	if agentID == "" {
		return AuthGetInferredDisabled(db, username)
	}
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return false
	}
	if v, ok := user.InferredDisabledPerAgent[agentID]; ok {
		return v
	}
	return user.InferredDisabled
}

// AuthSetInferredDisabledForAgent — symmetric writer.
func AuthSetInferredDisabledForAgent(db Database, username, agentID string, disabled bool) {
	if agentID == "" {
		AuthSetInferredDisabled(db, username, disabled)
		return
	}
	if username == "" {
		Log("[auth] AuthSetInferredDisabledForAgent: empty username, preference NOT persisted")
		return
	}
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		Log("[auth] AuthSetInferredDisabledForAgent: user %q not found, preference NOT persisted", username)
		return
	}
	if user.InferredDisabledPerAgent == nil {
		user.InferredDisabledPerAgent = map[string]bool{}
	}
	user.InferredDisabledPerAgent[agentID] = disabled
	db.Set(AuthTable, "user:"+username, user)
}

// sessionDuration returns the configured session lifetime.
func sessionDuration() time.Duration {
	days := 7
	if AuthSessionDays != nil {
		if d := AuthSessionDays(); d > 0 {
			days = d
		}
	}
	return time.Duration(days) * 24 * time.Hour
}

// sessionMaxAge returns the cookie MaxAge in seconds.
func sessionMaxAge() int {
	return int(sessionDuration().Seconds())
}

// isValidEmail performs a basic email format check.
func isValidEmail(email string) bool {
	at := strings.LastIndex(email, "@")
	if at < 1 {
		return false
	}
	domain := email[at+1:]
	if domain == "" || !strings.Contains(domain, ".") {
		return false
	}
	// No spaces allowed.
	if strings.ContainsAny(email, " \t\n\r") {
		return false
	}
	return true
}

// --- Password Hashing ---

// passwordDigest returns a fixed-length, NUL-free representation of a password
// (hex SHA-256, 64 ASCII bytes) to feed into bcrypt. This sidesteps bcrypt's
// 72-byte input cap and its NUL-byte truncation — gohort allows passwords up to
// 128 chars, which would otherwise be silently truncated or rejected. Pre-
// hashing before bcrypt is a standard, safe pattern (no length-extension concern
// because the output is then bcrypt'd with a per-user salt).
func passwordDigest(password string) []byte {
	h := sha256.Sum256([]byte(password))
	return []byte(hex.EncodeToString(h[:]))
}

// hashPassword returns a bcrypt hash of the password (per-user salt, adaptive
// cost). This replaces the legacy fixed-salt SHA-256 scheme; existing SHA-256
// hashes still verify via verifyPassword and are upgraded to bcrypt on the
// user's next successful login (see AuthCheckPassword). Returns "" only on the
// (practically impossible, since the input is a fixed 64-byte digest) bcrypt
// error; callers treat "" as "do not overwrite / fail".
func hashPassword(password string) string {
	b, err := bcrypt.GenerateFromPassword(passwordDigest(password), bcrypt.DefaultCost)
	if err != nil {
		Log("[auth] bcrypt hashing failed: %v", err)
		return ""
	}
	return string(b)
}

// legacyPasswordHash is the OLD fixed-salt SHA-256 scheme, kept ONLY to verify
// a legacy hash kept under bcrypt (wrappedLegacyPrefix). Never used to create
// new hashes, and a bare one is not accepted (verifyPassword).
func legacyPasswordHash(password string) string {
	h := sha256.Sum256([]byte("gohort:" + password))
	return hex.EncodeToString(h[:])
}

// wrappedLegacyPrefix marks a legacy SHA-256 hash kept under bcrypt: the old
// hash of an account nobody has signed in to since, bcrypt'd as it stood so it
// no longer sits in the database as a fast, fixed-salt hash that a lookup table
// could reverse (AuthWrapLegacyHashes). It still verifies, and upgrades to an
// ordinary bcrypt hash at the next sign-in, like a bare legacy one.
//
// An older build reads it as a bare legacy hash, which it is not, so after a
// downgrade those accounts need a password reset.
const wrappedLegacyPrefix = "bcrypt-sha256-legacy:"

// verifyPassword checks a password against a stored hash: bcrypt (new), or a
// legacy SHA-256 hash kept under bcrypt. bcrypt hashes are self-identifying by
// their "$2" prefix, wrapped ones by wrappedLegacyPrefix. legacy is true when
// the stored hash used the old scheme and should be upgraded to bcrypt on this
// successful login.
//
// A bare legacy SHA-256 hash is refused. Every start keeps each one under
// bcrypt (AuthWrapLegacyHashes) before anyone can sign in, so one is met here
// only when it came into the database since (an old backup put back): a
// fast, fixed-salt hash is not trusted to sign anybody in. Flagged by a
// security scan, 2026-12-29; restarting wraps it, and the account then signs
// in with its password as before.
func verifyPassword(stored, password string) (ok, legacy bool) {
	if stored == "" {
		return false, false
	}
	if strings.HasPrefix(stored, "$2") { // bcrypt ($2a$/$2b$/$2y$)
		return bcrypt.CompareHashAndPassword([]byte(stored), passwordDigest(password)) == nil, false
	}
	if inner, wrapped := strings.CutPrefix(stored, wrappedLegacyPrefix); wrapped {
		return bcrypt.CompareHashAndPassword([]byte(inner), []byte(legacyPasswordHash(password))) == nil, true
	}
	return false, false
}

// isBareLegacyHash reports whether stored is a legacy SHA-256 hash in the
// open: not bcrypt, and not already kept under it.
func isBareLegacyHash(stored string) bool {
	return stored != "" && !strings.HasPrefix(stored, "$2") && !strings.HasPrefix(stored, wrappedLegacyPrefix)
}

// AuthWrapLegacyHashes keeps every bare legacy SHA-256 hash under bcrypt, so
// an account nobody has signed in to since bcrypt came in no longer holds a
// hash a lookup table could reverse. No password is needed: bcrypt is taken
// of the old hash as it stands. Each still signs in with its password and is
// upgraded to an ordinary bcrypt hash then. Safe to run every start: it only
// touches bare ones. Returns how many it wrapped.
func AuthWrapLegacyHashes(db Database) int {
	if db == nil {
		return 0
	}
	n := 0
	for _, key := range db.Keys(AuthTable) {
		if !strings.HasPrefix(key, "user:") {
			continue
		}
		var user AuthUser
		if !db.Get(AuthTable, key, &user) || !isBareLegacyHash(user.PassHash) {
			continue
		}
		b, err := bcrypt.GenerateFromPassword([]byte(user.PassHash), bcrypt.DefaultCost)
		if err != nil {
			Log("[auth] could not wrap %q's legacy password hash: %v", user.Username, err)
			continue
		}
		user.PassHash = wrappedLegacyPrefix + string(b)
		// Saved under the key it was read from, so nothing about the
		// account but its hash changes.
		db.Set(AuthTable, key, user)
		n++
	}
	if n > 0 {
		Log("[auth] kept %d legacy password hash(es) under bcrypt; each becomes an ordinary bcrypt hash at its next sign-in", n)
	}
	return n
}

// --- User Management (called from setup and admin app) ---

// AuthListUsers returns all configured auth users.
func AuthListUsers(db Database) []AuthUser {
	var users []AuthUser
	for _, key := range db.Keys(AuthTable) {
		if !strings.HasPrefix(key, "user:") {
			continue
		}
		var user AuthUser
		if db.Get(AuthTable, key, &user) {
			users = append(users, user)
		}
	}
	return users
}

// authUserNames is every account's name as stored.
func authUserNames(db Database) []string {
	var out []string
	for _, u := range AuthListUsers(db) {
		out = append(out, u.Username)
	}
	return out
}

// authNewName is raw as the name of a NEW account (core/accountname), or why
// not: one held to the rule, and not one an existing account already has in
// any case.
func authNewName(db Database, raw string) (string, error) {
	name, err := accountname.Canonical(raw)
	if err != nil {
		return "", err
	}
	if _, taken := accountname.Clash(authUserNames(db), name); taken {
		return "", fmt.Errorf("user already exists")
	}
	return name, nil
}

// authLoginName is the stored account a name typed at sign-in means: itself
// when an account has it exactly, which keeps every existing name working as
// it always has, else the one account it matches in another case. Two such
// accounts are not guessed between: the typed name is returned unchanged and
// fails as an unknown one would, and the log says why.
func authLoginName(db Database, typed string) string {
	if _, ok := AuthGetUser(db, typed); ok || typed == "" {
		return typed
	}
	m := accountname.Matches(authUserNames(db), typed)
	switch len(m) {
	case 1:
		return m[0]
	case 0:
		return typed
	}
	Log("[auth] %q matches %d accounts in different case (%s): not signing in as either; an administrator should merge or rename them", typed, len(m), strings.Join(m, ", "))
	return typed
}

// AuthGetUser retrieves a user by username.
func AuthGetUser(db Database, username string) (AuthUser, bool) {
	var user AuthUser
	ok := db.Get(AuthTable, "user:"+username, &user)
	return user, ok
}

// UserIsAdmin reports whether the named account exists and is an admin, for
// callers that know WHO is acting but hold no request (tool handlers). An
// unknown name, an empty name, or an unreadable auth store reads as not an
// admin.
func UserIsAdmin(username string) bool {
	if strings.TrimSpace(username) == "" || AuthDB == nil {
		return false
	}
	db := AuthDB()
	if db == nil {
		return false
	}
	u, ok := AuthGetUser(db, username)
	return ok && u.Admin
}

// AuthSetUser creates or updates a user. If password is non-empty it
// is hashed and stored; otherwise the existing hash is preserved.
//
// Everything else on the record is kept. It used to rebuild the record from a
// handful of fields, so an admin promoting, demoting or resetting a user wiped
// that user's own preferences: timezone, notification forwarding, private and
// clean modes, per-agent overrides, default agent.
func AuthSetUser(db Database, username, password string, admin bool) {
	var user AuthUser
	db.Get(AuthTable, "user:"+username, &user)
	user.Username = username
	user.Admin = admin
	// PassHash is kept unless a new password is given (empty = no change).
	replaced := false
	if password != "" {
		if h := hashPassword(password); h != "" {
			replaced = user.PassHash != ""
			user.PassHash = h
		}
	}
	db.Set(AuthTable, "user:"+username, user)
	// A replaced password ends the sessions opened with the old one, as
	// AuthAdminSetPassword does; this is the admin user editor's and the setup
	// menu's way of setting one.
	if replaced {
		if n := AuthRevokeUserSessions(db, username); n > 0 {
			Log("[auth] password replaced for %q: ended %d session(s)", username, n)
		}
	}
}

// AuthSetUserApps updates the allowed app list for a user.
func AuthSetUserApps(db Database, username string, apps []string) {
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return
	}
	user.Apps = apps
	db.Set(AuthTable, "user:"+username, user)
}

// AuthSetUserGroups updates the app-group IDs assigned to a user. Each group
// expands to its member apps at access-check time (see AuthResolveUserApps), so
// editing a group re-provisions every user assigned to it.
func AuthSetUserGroups(db Database, username string, groups []string) {
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return
	}
	user.Groups = groups
	db.Set(AuthTable, "user:"+username, user)
	teamsChanged()
}

// AuthResolveUserApps returns the effective set of app paths a user may access:
// their own explicit Apps plus every app expanded from their assigned Groups.
// When the user has NEITHER explicit apps nor groups, the deployment default
// apps apply (preserving the "new user gets defaults" behavior). Any explicit
// grant — apps or groups — opts the user out of defaults, so their access is
// exactly what's assigned. Admins are handled by the caller (they bypass this).
func AuthResolveUserApps(db Database, user AuthUser) []string {
	if len(user.Apps) == 0 && len(user.Groups) == 0 {
		return AuthGetDefaultApps(db)
	}
	seen := map[string]bool{}
	var out []string
	add := func(paths []string) {
		for _, p := range paths {
			if p != "" && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	add(user.Apps)
	add(ExpandAppGroups(db, user.Groups))
	return out
}

// AuthGetDefaultApps returns the default app paths assigned to new users.
func AuthGetDefaultApps(db Database) []string {
	var apps []string
	db.Get(WebTable, "default_apps", &apps)
	return apps
}

// AuthSetDefaultApps stores the default app paths for new users.
func AuthSetDefaultApps(db Database, apps []string) {
	db.Set(WebTable, "default_apps", apps)
}

// AuthGetChannelWakeRules returns the deployment-wide channel wake rules: the
// master gatekeeper ruleset merged on top of every channel's own per-channel
// rule before an inbound is allowed to wake its bound agent. Empty = no global
// rule (per-channel rules still apply). See core/channel.go Gatekeeper.
func AuthGetChannelWakeRules(db Database) string {
	var s string
	db.Get(WebTable, "channel_wake_rules", &s)
	return s
}

// AuthSetChannelWakeRules stores the deployment-wide channel wake rules.
func AuthSetChannelWakeRules(db Database, rules string) {
	db.Set(WebTable, "channel_wake_rules", rules)
}

// AuthGetChannelDefaultWakeRules returns the wake rules a new channel starts
// with: copied onto it once, when it is created, unlike the master rules,
// which are added to every channel's on every message. The built-in
// DefaultDMGatekeeperRule when an administrator has set none.
func AuthGetChannelDefaultWakeRules(db Database) string {
	var s string
	if db != nil {
		db.Get(WebTable, "channel_default_wake_rules", &s)
	}
	if s = strings.TrimSpace(s); s == "" {
		return DefaultDMGatekeeperRule
	}
	return s
}

// AuthSetChannelDefaultWakeRules stores the wake rules new channels start
// with. Blank, or the built-in rules themselves, stores nothing, so the
// deployment follows the built-in rules rather than a copy of them.
func AuthSetChannelDefaultWakeRules(db Database, rules string) {
	if rules = strings.TrimSpace(rules); rules == DefaultDMGatekeeperRule {
		rules = ""
	}
	db.Set(WebTable, "channel_default_wake_rules", rules)
}

// AuthGetUITheme returns the deployment-wide UI theme name (the data-theme
// value, e.g. "indigo"), or "" when unset — callers fall back to the framework
// default. Deployment-wide for now; could become per-user later.
func AuthGetUITheme(db Database) string {
	var s string
	db.Get(WebTable, "ui_theme", &s)
	return s
}

// AuthSetUITheme stores the deployment-wide UI theme name.
func AuthSetUITheme(db Database, theme string) {
	db.Set(WebTable, "ui_theme", theme)
}

// AuthGetUIStyle returns the deployment-wide UI style (ui.StyleModern or
// ui.StyleRetro), or "" when unset, which reads as Modern.
func AuthGetUIStyle(db Database) string {
	var s string
	db.Get(WebTable, "ui_style", &s)
	return s
}

// AuthSetUIStyle stores the deployment-wide UI style.
func AuthSetUIStyle(db Database, style string) {
	db.Set(WebTable, "ui_style", style)
}

// Deployment branding — a document/header brand (e.g. an org or research-group
// name like "SnugLab Research") and a site name. Used on exported documents
// (guide PDF/HTML headers + footers) and the PDF branding line. Both deployment-
// wide; "" when unset (callers fall back to a default).
func AuthGetDocBrand(db Database) string {
	var s string
	db.Get(WebTable, "doc_brand", &s)
	return s
}

func AuthSetDocBrand(db Database, v string) {
	db.Set(WebTable, "doc_brand", v)
	if v = strings.TrimSpace(v); v != "" {
		media.PDFBranding = v // keep PDF exports in sync without a restart
	}
}

func AuthGetSiteName(db Database) string {
	var s string
	db.Get(WebTable, "site_name", &s)
	return s
}

func AuthSetSiteName(db Database, v string) {
	db.Set(WebTable, "site_name", v)
}

// UserHasAppAccess checks whether the current request's user is allowed
// to access the app at the given path. Admins have access to all apps.
// When auth is not configured, everyone has access.
func UserHasAppAccess(r *http.Request, app_path string) bool {
	return userOpensApp(AuthCurrentUser(r), app_path)
}

// userOpensApp is UserHasAppAccess for a person by name, where there is no
// request of theirs to ask about.
func userOpensApp(username, app_path string) bool {
	if AuthDB == nil {
		return true
	}
	db := AuthDB()
	if !AuthHasUsers(db) {
		return true
	}
	if username == "" {
		return false
	}
	user, ok := AuthGetUser(db, username)
	return ok && user.OpensApp(db, app_path)
}

// OpensApp reports whether u may open the app at app_path: an administrator
// any, anyone else by their grants and their teams', falling back to the
// deployment's defaults only when they have neither.
func (u AuthUser) OpensApp(db Database, app_path string) bool {
	// Admins can access everything.
	if u.Admin {
		return true
	}
	allowed := AuthResolveUserApps(db, u)
	// Empty allowed list means no apps (unless admin).
	for _, p := range allowed {
		// Exact grant, OR a grant nested UNDER this path. The nested case
		// matters for multi-app hosts like /agents, where each published/custom
		// app is granted as "/agents/<slug>" but the middleware gate only sees
		// the first path segment ("/agents"). Without this, a user granted a
		// specific "/agents/<slug>" app fails the coarse "/agents" gate and never
		// reaches the per-slug handler that would admit them — the app renders as
		// "access denied". The trailing "/" keeps "/foo" from matching "/foobar".
		// This only widens the COARSE gate: the per-slug handler still enforces
		// exactly which slug, so a grant to one agent doesn't unlock the others.
		if p == app_path || strings.HasPrefix(p, app_path+"/") {
			return true
		}
	}
	return false
}

// AuthApproveUser approves a pending user and sends them a notification.
func AuthApproveUser(db Database, username string) {
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return
	}
	user.Pending = false
	db.Set(AuthTable, "user:"+username, user)

	if isValidEmail(username) {
		go SendNotification(username,
			"["+ServiceName()+"] Your account has been approved",
			fmt.Sprintf("Your account on %s has been approved. You can now log in.\n\n%s/login\n", DashboardURL(), DashboardURL()))
	}
}

// AuthRejectUser removes a pending user and notifies them.
func AuthRejectUser(db Database, username string) {
	if isValidEmail(username) {
		go SendNotification(username,
			"["+ServiceName()+"] Your account request",
			fmt.Sprintf("Your account request on %s was not approved at this time.\n", DashboardURL()))
	}
	// Same sweep as a delete. A pending user cannot have logged in, but the
	// signup/invite flow can have left them a live reset link, which is a way
	// back into an account that was just refused.
	RevokeUserCredentials(db, username)
	db.Unset(AuthTable, "user:"+username)
}

// AuthDeleteUser removes a user account AND everything that authenticates as
// them: sessions, reset links, personal access tokens, desktop keys, connected
// OAuth accounts, and whatever apps have registered a revoker for.
//
// Unsetting the user record alone left every one of those working, which is the
// difference between an account being gone from the list and being gone. The
// revocation runs FIRST so a failure part-way through leaves the account
// present and the operator able to see something is wrong, rather than an
// account that has vanished while its keys still open doors.
func AuthDeleteUser(db Database, username string) {
	username = strings.TrimSpace(username)
	if username == "" {
		return
	}
	if revoked := FormatRevocation(RevokeUserCredentials(db, username)); revoked != "" {
		Log("[auth] deleting %q: revoked %s", username, revoked)
	}
	// Each app clears what it holds for them. After an administrator moved
	// things elsewhere this finds what was left (stopped schedules, their own
	// data); from the command line, which asks nothing, it is everything.
	for _, h := range RegisteredUserDataHandlers() {
		if err := h.Purge(username); err != nil && err != ErrUserDataActionNotSupported {
			Log("[auth] deleting %q: %s could not clear everything: %v", username, h.AppName(), err)
		}
	}
	// What is still filed under the name goes too, or a new account created
	// later with the same name inherits it (dropUserScopes).
	if n := dropUserScopes(username); n > 0 {
		Log("[auth] deleting %q: cleared their data from %d store(s)", username, n)
	}
	// An identity linked to the name would otherwise sign in a new account
	// made later with the same name.
	if n := oidc.UnlinkAll(db, username); n > 0 {
		Log("[auth] deleting %q: disconnected %d Microsoft sign-in(s)", username, n)
	}
	db.Unset(AuthTable, "user:"+username)
}

// AuthCheckPassword verifies a username/password combination. On a successful
// login against a legacy SHA-256 hash, bare or kept under bcrypt, it upgrades
// the stored hash to an ordinary bcrypt one (rehash-on-login).
func AuthCheckPassword(db Database, username, password string) bool {
	user, ok := AuthGetUser(db, username)
	if !ok || user.PassHash == "" {
		// Spend the same bcrypt comparison a wrong password costs. Answering an
		// unknown name (or an invited account with no password yet) in
		// microseconds, while a real one takes a bcrypt round, lets anyone
		// holding a stopwatch list which usernames exist.
		spendDummyPasswordCheck(password)
		return false
	}
	if isBareLegacyHash(user.PassHash) {
		// Said in the log, so an administrator can tell this from a wrong
		// password: a restart keeps it under bcrypt and it signs in again.
		Log("[auth] refused a sign-in for %q: its password is stored in the old unprotected form, which is no longer accepted. Restart gohort (each start protects such hashes) or set a new password for it", username)
		spendDummyPasswordCheck(password)
		return false
	}
	valid, legacy := verifyPassword(user.PassHash, password)
	if !valid {
		return false
	}
	if legacy {
		if nh := hashPassword(password); nh != "" {
			user.PassHash = nh
			db.Set(AuthTable, "user:"+username, user)
			Log("[auth] upgraded password hash to bcrypt for %q", username)
		}
	}
	return true
}

// dummyPasswordHash is a bcrypt hash of nothing anyone knows, built once, for
// spendDummyPasswordCheck to compare against.
var (
	dummyPasswordHashOnce sync.Once
	dummyPasswordHash     []byte
)

// spendDummyPasswordCheck does the work of a failed bcrypt comparison and
// throws the answer away, so a login for a name with no usable hash takes as
// long as a wrong password for a real one.
func spendDummyPasswordCheck(password string) {
	dummyPasswordHashOnce.Do(func() {
		dummyPasswordHash = []byte(hashPassword(generateToken()))
	})
	_ = bcrypt.CompareHashAndPassword(dummyPasswordHash, passwordDigest(password))
}

// AuthChangePassword verifies the user's CURRENT password and, on success,
// updates ONLY the password hash — every other field (admin flag, apps, per-user
// preferences) is preserved, unlike AuthSetUser which rebuilds the record. Used
// by the self-service "change password" flow on the account page. Returns false
// if the user doesn't exist, the current password is wrong, or the new password
// is empty.
//
// On success every OTHER session of the user is ended. A password change is
// what somebody does when they think the old one leaked, and a session opened
// with the leaked password would otherwise outlive the change. keep is the
// request making the change: its own session survives so the person is not
// signed out of the page they are standing on. A nil keep ends them all.
func AuthChangePassword(db Database, username, currentPassword, newPassword string, keep *http.Request) bool {
	if db == nil || strings.TrimSpace(newPassword) == "" {
		return false
	}
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return false
	}
	if valid, _ := verifyPassword(user.PassHash, currentPassword); !valid {
		return false
	}
	nh := hashPassword(newPassword)
	if nh == "" {
		return false
	}
	user.PassHash = nh
	db.Set(AuthTable, "user:"+username, user)
	keepToken := ""
	if keep != nil {
		if c, err := keep.Cookie(auth_cookie_name); err == nil {
			keepToken = c.Value
		}
	}
	if n := revokeUserSessionsExcept(db, username, keepToken); n > 0 {
		Log("[auth] password changed for %q: ended %d other session(s)", username, n)
	}
	// A reset link still outstanding is a way back in with a password the
	// owner no longer uses.
	revokeUserResetTokens(db, username)
	return true
}

// AuthAdminSetPassword sets a user's password directly — no current-password
// check (admin authority) — and preserves every other field (admin flag, apps,
// per-user preferences), unlike AuthSetUser which rebuilds the record. Returns
// false if the user doesn't exist or the new password is empty.
//
// Every session the user has is ended. This is the admin reset and the
// forgotten-password link, both of which mean the old password is no longer
// trusted, so nothing opened with it should stay open.
func AuthAdminSetPassword(db Database, username, newPassword string) bool {
	if db == nil || strings.TrimSpace(newPassword) == "" {
		return false
	}
	var user AuthUser
	if !db.Get(AuthTable, "user:"+username, &user) {
		return false
	}
	nh := hashPassword(newPassword)
	if nh == "" {
		return false
	}
	user.PassHash = nh
	db.Set(AuthTable, "user:"+username, user)
	if n := AuthRevokeUserSessions(db, username); n > 0 {
		Log("[auth] password set for %q: ended %d session(s)", username, n)
	}
	// Every other reset link goes too: one used, or an admin's reset, settles
	// the password, and the rest would each reopen it.
	revokeUserResetTokens(db, username)
	return true
}

// AuthIssueResetLink mints a one-time password-reset token for an EXISTING user
// and returns the absolute /reset link. It does NOT send email — the caller
// decides whether to email it and/or show it for manual copy. ("", false) when
// the user doesn't exist.
func AuthIssueResetLink(db Database, username string) (string, bool) {
	if _, ok := AuthGetUser(db, username); !ok {
		return "", false
	}
	token := createResetToken(db, username)
	return DashboardURL() + "/reset?token=" + token, true
}

// AuthCreateInvite creates a NEW pre-approved user with no usable password and
// returns a one-time /reset link they use to set their own password. Fails if
// the user already exists. Until they set a password via the link they cannot
// log in (an empty hash never matches). Admin-authorized — the caller gates.
func AuthCreateInvite(db Database, username string, admin bool) (string, error) {
	username, err := authNewName(db, username)
	if err != nil {
		return "", err
	}
	// Pre-approved (not pending) with an empty password hash — unusable until
	// the invitee sets one through the reset link.
	db.Set(AuthTable, "user:"+username, AuthUser{Username: username, Admin: admin})
	token := createResetToken(db, username)
	return DashboardURL() + "/reset?token=" + token, nil
}

// EmailConfigured reports whether outbound mail is set up (an SMTP server or a
// from-address). When false, invite / reset links can't be emailed and must be
// copied to the user by hand.
func EmailConfigured() bool {
	cfg := LoadMailConfig()
	return strings.TrimSpace(cfg.Server) != "" || strings.TrimSpace(cfg.From) != ""
}

// AuthHasUsers reports whether any user accounts exist.
func AuthHasUsers(db Database) bool {
	keys, err := db.TryKeys(AuthTable)
	if err != nil {
		// A listing that FAILED is not a deployment with no accounts, and the
		// difference is the whole door. False here reaches AuthMiddleware's
		// "if no users configured, pass through" and serves every request
		// unauthenticated; it also grants every app to everyone through
		// UserHasAppAccess and opens the admin console.
		//
		// This used to be unreachable: Keys called Critical on an error and
		// the process ended, which served nothing. Once a store failure became
		// survivable, the survivable path had to be told which way to fail,
		// and the answer for an auth gate is always "as though the users are
		// there".
		Err("[auth] could not read the user table (%v): treating the deployment as CONFIGURED so nothing is served unauthenticated", err)
		return true
	}
	for _, key := range keys {
		if strings.HasPrefix(key, "user:") {
			return true
		}
	}
	return false
}

// --- Session Management ---

func generateToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// sessionStoreKey is where a session token's record is stored: its SHA-256,
// never the token. The store is a file on disk and in every backup, and a raw
// token there is a login for anybody who reads either. The in-memory cache
// stays keyed by the token itself, since it never leaves the process.
func sessionStoreKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// loadStoredSession reads a token's record from the store, moving a record
// stored under the raw token (written before tokens were hashed) to its hashed
// key on the way, so a session that was live across the upgrade stays live.
// A presented token that is itself a stored key is refused: reading the store
// must not be a way to sign in.
func loadStoredSession(db Database, token string) (authSession, bool) {
	var sess authSession
	if token == "" || strings.HasPrefix(token, "sha256:") {
		return sess, false
	}
	if db.Get(AuthSessionTable, sessionStoreKey(token), &sess) {
		return sess, true
	}
	if !db.Get(AuthSessionTable, token, &sess) {
		return sess, false
	}
	db.Set(AuthSessionTable, sessionStoreKey(token), sess)
	db.Unset(AuthSessionTable, token)
	return sess, true
}

// AuthCreateSession creates a new session for the given user and
// returns the session token. Sessions expire after 24 hours.
func AuthCreateSession(db Database, username string) string {
	token := generateToken()
	now := time.Now()
	sess := authSession{
		User:    username,
		Created: now.Unix(),
		Expires: now.Add(sessionDuration()).Unix(),
	}
	db.Set(AuthSessionTable, sessionStoreKey(token), sess)

	sessionMu.Lock()
	sessionCache[token] = &sess
	sessionMu.Unlock()

	return token
}

// AuthValidateSession checks a session token and returns the username
// if valid. Expired sessions are cleaned up.
func AuthValidateSession(db Database, token string) (string, bool) {
	if token == "" {
		return "", false
	}

	// Check cache first.
	sessionMu.RLock()
	cached, ok := sessionCache[token]
	sessionMu.RUnlock()
	if ok {
		if time.Now().Unix() < cached.Expires {
			return cached.User, true
		}
		// Expired — remove.
		sessionMu.Lock()
		delete(sessionCache, token)
		sessionMu.Unlock()
		db.Unset(AuthSessionTable, sessionStoreKey(token))
		return "", false
	}

	// Fall back to database.
	sess, found := loadStoredSession(db, token)
	if !found {
		return "", false
	}
	if time.Now().Unix() >= sess.Expires {
		db.Unset(AuthSessionTable, sessionStoreKey(token))
		return "", false
	}

	// The account still has to exist, and still be approved. AuthDeleteUser
	// sweeps sessions directly, so this is the backstop rather than the
	// mechanism — it catches a record removed by some other path, and it means
	// a restart clears out any session whose user is gone, since the cache
	// starts empty and every session comes back through here once.
	//
	// Checked HERE and not on the cache hit above on purpose. The cache exists
	// so an authenticated request costs no database read; putting a user lookup
	// in front of every request would undo that, and on a deployment whose
	// store is on network storage it would be felt. Once per session per
	// process is free.
	if user, ok := AuthGetUser(db, sess.User); !ok || user.Pending {
		db.Unset(AuthSessionTable, sessionStoreKey(token))
		return "", false
	}

	// Cache it, but only while the record is still stored. A logout or a
	// revocation between the read above and here (AuthDestroySession,
	// revokeUserSessionsExcept, both under sessionMu) would otherwise be
	// undone by this write, and the session would work until a restart. The
	// check is under the lock they hold, as saveRenewedAuthSession's is; a
	// cache hit still reads nothing.
	sessionBeforeCache()
	sessionMu.Lock()
	defer sessionMu.Unlock()
	var cur authSession
	if !db.Get(AuthSessionTable, sessionStoreKey(token), &cur) {
		return "", false
	}
	sessionCache[token] = &sess
	return sess.User, true
}

// sessionBeforeCache runs between AuthValidateSession's read of a stored
// session and its cache write; a test puts a revocation there.
var sessionBeforeCache = func() {}

// AuthDestroySession removes a session (logout). The cache and the store
// are cleared under one hold of sessionMu, so a validation cannot read the
// record between the two and cache it again.
func AuthDestroySession(db Database, token string) {
	sessionMu.Lock()
	defer sessionMu.Unlock()
	delete(sessionCache, token)
	db.Unset(AuthSessionTable, sessionStoreKey(token))
	db.Unset(AuthSessionTable, token) // a record from before tokens were hashed
}

// AuthIsAdmin checks whether the currently authenticated user is an admin.
func AuthIsAdmin(db Database, r *http.Request) bool {
	// An administrator is one only from where the admin surface is allowed
	// (admin_allowed_ips). Checked here, where every route that asks whether a
	// request is an administrator's asks, rather than at /admin alone: the
	// profiler and the console's admin routes asked only about the session, so
	// an administrator's cookie from an address off the list was refused at
	// /admin and let in everywhere else. With no list set, this is no check.
	if !IsAdminAllowed(r) {
		return false
	}
	cookie, err := r.Cookie(auth_cookie_name)
	if err != nil {
		return false
	}
	username, ok := AuthValidateSession(db, cookie.Value)
	if !ok {
		return false
	}
	user, ok := AuthGetUser(db, username)
	return ok && user.Admin
}

// AuthCurrentUser returns the username of the currently authenticated user.
func AuthCurrentUser(r *http.Request) string {
	if AuthDB == nil {
		return ""
	}
	cookie, err := r.Cookie(auth_cookie_name)
	if err != nil {
		return ""
	}
	username, ok := AuthValidateSession(AuthDB(), cookie.Value)
	if !ok {
		return ""
	}
	return username
}

// --- Middleware ---

// AuthMiddleware wraps an http.Handler and redirects unauthenticated
// requests to the login page. With no users it serves nothing: every
// request but gohort's own internal calls gets 503 and noAccountsRefusal
// (serve does not start without an account; this is for an instance that
// lost its last one).
// IsStateChangingMethod reports whether an HTTP method mutates server state and
// therefore warrants the CSRF Origin check. GET/HEAD/OPTIONS are safe/idempotent
// and are exempt — which is exactly why a handler that MUTATES must reject GET
// (a cross-site top-level GET carries the cookie under SameSite=Lax and bypasses
// the Origin check). Exported so handlers can enforce "unsafe method required".
func IsStateChangingMethod(m string) bool {
	switch m {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// SameOriginRequest reports whether a request's Origin (or, failing that,
// Referer) is same-origin with the request host. Returns true when NEITHER
// header is present — a verify-if-present posture: browsers always send Origin on
// state-changing methods and on WebSocket handshakes, so a cross-origin attempt
// is caught, while the absent case is left to SameSite=Lax / the session-cookie
// gate rather than hard-blocking odd same-origin clients. Compares host:port
// exactly (an origin is scheme+host+port; a port mismatch is a different origin).
// Exported so browser-facing WebSocket upgraders can reuse the same check.
func SameOriginRequest(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		if ref := r.Header.Get("Referer"); ref != "" {
			if u, err := url.Parse(ref); err == nil && u.Host != "" {
				origin = u.Scheme + "://" + u.Host
			}
		}
	}
	if origin == "" {
		return true // neither header present — SameSite=Lax is the control here
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	// gohort-desktop: the desktop app serves its UI from a LOOPBACK origin
	// (http://127.0.0.1:<port>, or wails.localhost on Windows WebView2) and its
	// proxy forwards the page's requests, Origin and all, to the server, so its
	// Origin never matches the server host. A loopback origin is not enough on
	// its own: browsers count every port on 127.0.0.1 as the same site, so on a
	// server hosted on loopback, any page on another local port (a dev server, a
	// notebook, a downloaded page opened from disk) would pass, cookie and all.
	// The desktop's proxy stamps desktopProxyHeader on every request it forwards,
	// WebSocket upgrades included. A page cannot add it: a custom header makes
	// the browser ask first (a CORS preflight), which this server never approves,
	// and a page's WebSocket cannot set headers at all. A browser on a server
	// hosted on loopback is unaffected: its Origin matches the Host above.
	return isLoopbackHost(u.Hostname()) && r.Header.Get(desktopProxyHeader) != ""
}

// desktopProxyHeader is what gohort-desktop's proxy sets on every request it
// forwards (gohort-desktop/proxy.go). It proves only that the request did not
// come from a page in a browser, which is all SameOriginRequest asks of it; a
// process on the machine can send it, and nothing else trusts it.
const desktopProxyHeader = "X-Forwarded-For-Desktop"

// requestIsHTTPS reports whether the browser's connection is HTTPS, which is
// what decides the session cookie's Secure flag. Three ways to know: this
// process terminates TLS itself, the request arrived over TLS, or a trusted
// reverse proxy terminated it and said so in X-Forwarded-Proto. Without the
// last one, a deployment behind a TLS-terminating proxy issued a session
// cookie the browser would also send over plain HTTP.
func requestIsHTTPS(r *http.Request) bool {
	if TLSEnabled() {
		return true
	}
	return r != nil && (r.TLS != nil || netgate.ForwardedHTTPS(r))
}

// isLoopbackHost reports whether a host is a loopback name/address: localhost,
// any *.localhost name (RFC 6761 — includes Wails' wails.localhost), or a
// loopback IP (127.0.0.0/8, ::1).
func isLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// hasValidSession reports whether this request would authenticate on its cookie
// alone, ignoring the deployment key entirely.
//
// Read-only: it validates without sliding the expiry, because the sliding
// renewal belongs to the one path that sees every browser request and can write
// a cookie, and a refusal check is not that path.
func hasValidSession(db Database, r *http.Request) bool {
	cookie, err := r.Cookie(auth_cookie_name)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return false
	}
	_, ok := AuthValidateSession(db, cookie.Value)
	return ok
}

// deploymentKeyQueryAllowed reports whether the URL spelling is accepted.
//
// Unset reads as NO. A deployment that has never been configured, or one whose
// setting failed to load, is the case where the safe answer matters most, and a
// missing value resolving to "allowed" would make the control's absence the
// permissive state.
func deploymentKeyQueryAllowed() bool {
	return AuthAPIKeyAllowQuery != nil && AuthAPIKeyAllowQuery()
}

// deploymentKeyHeader is the preferred way to present the deployment-wide API
// key. See the bypass in AuthMiddleware for why the ?key= spelling is worse.
const deploymentKeyHeader = "X-Gohort-Key"

var deploymentKeyWarnOnce sync.Once

// warnDeploymentKeyInQuery says once, per process, that the deployment key
// arrived in a URL.
//
// Once rather than per request: a caller doing this is doing it on every call,
// and a warning per request is a flood that gets filtered out, which is the
// same as not warning. The path is named without its query so the line itself
// does not become the leak it is complaining about.
func warnDeploymentKeyInQuery(r *http.Request) {
	deploymentKeyWarnOnce.Do(func() {
		Warn("[auth] the deployment API key arrived in the URL (?key=) on %s and was ACCEPTED because this deployment allows it: "+
			"a credential in a URL reaches browser history, Referer headers, and every proxy log in between. "+
			"Send it as the %s header instead, then turn the URL form off.",
			r.URL.Path, deploymentKeyHeader)
	})
}

// refuseDeploymentKeyInQuery answers a caller still using ?key= when the URL
// form is off.
//
// It says the whole answer: what was wrong, what to send instead, and the one
// setting that puts it back. A blanket-auth bypass that stops working is going
// to be met by somebody at an unfamiliar hour with a 401 and no idea why, and
// the difference between a thirty-second fix and an outage is whether the
// refusal explains itself. It never echoes the key.
//
// Logged EVERY time rather than once: unlike the warning above, this one is a
// caller that is currently broken, and the operator needs to see it is still
// happening rather than that it happened once since boot.
func refuseDeploymentKeyInQuery(w http.ResponseWriter, r *http.Request) {
	Warn("[auth] REFUSED a request presenting the deployment API key in the URL (?key=) on %s: "+
		"this deployment accepts it only as the %s header. Set the deployment key's URL form back on if something still needs it.",
		r.URL.Path, deploymentKeyHeader)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	http.Error(w, "The deployment API key was presented in the URL (?key=), which this deployment does not accept.\n\n"+
		"Send it as the "+deploymentKeyHeader+" header instead:\n"+
		"    curl -H \""+deploymentKeyHeader+": <key>\" ...\n\n"+
		"A credential in a URL reaches browser history, Referer headers on any outbound link, and the log of every proxy in between, "+
		"which is why the URL form is off by default. An operator can turn it back on in the setup menu under the API key.",
		http.StatusUnauthorized)
}

// noAccountsRefusal is what every request is told while gohort has no
// accounts: it serves nothing until an administrator exists.
const noAccountsRefusal = "This gohort has no accounts yet, so it serves nothing. On the server, run `gohort --setup` to create the administrator, then start it again."

func AuthMiddleware(db Database, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Login/logout/signup/forgot/reset endpoints are always accessible.
		if r.URL.Path == "/login" || r.URL.Path == "/logout" || r.URL.Path == "/signup" ||
			r.URL.Path == "/forgot" || r.URL.Path == "/reset" ||
			r.URL.Path == ssoStartPath || r.URL.Path == ssoCallbackPath {
			next.ServeHTTP(w, r)
			return
		}

		// Public paths registered by apps (handle their own auth).
		if isPublicRequest(r) {
			next.ServeHTTP(w, r)
			return
		}

		// Internal inter-app calls loop back over localhost with no user
		// behind them, so they need a way past this gate. They now PROVE they
		// are ours (see NewInternalRequest): a per-process token plus a
		// genuinely loopback TCP peer.
		//
		// This used to infer it instead — loopback peer, no forwarding header,
		// does not look like a browser. Each of those is checking something
		// real, and together they were still the wrong shape, because "no
		// X-Forwarded-For" describes the OPERATOR'S REVERSE PROXY rather than
		// this request. nginx does not add that header on its own, so behind a
		// bare `proxy_pass` every request in the world arrived on loopback
		// with nothing to disqualify it, and anything that did not look like a
		// browser — curl's default behaviour — skipped authentication. The
		// deployment's safety rested on a config file gohort does not own.
		//
		// The browser check is kept as a second line rather than deleted. It
		// is no longer what stops a person at 127.0.0.1, since they cannot
		// produce the token, but it costs one comparison and it means an
		// unexpected way of obtaining the token still does not hand over a
		// logged-in browser session.
		if IsInternalRequest(r) && !IsBrowserRequest(r) {
			next.ServeHTTP(w, r)
			return
		}

		// Deployment-wide API key: a blanket bypass for machine-to-machine
		// access, configured from the CLI setup menu.
		//
		// Accepted from a header FIRST, and from ?key= only as the legacy
		// spelling. A credential in a URL ends up everywhere the URL does —
		// the access log (redacted at the log line now, but that is a patch
		// over the shape), browser history, Referer headers on any outbound
		// link, and the logs of every proxy in between. The header has none of
		// those problems, so a caller that can send one should.
		//
		// Narrower than it looks in one respect worth stating: this skips the
		// session check and the per-app grant, but AuthIsAdmin reads a session
		// cookie and nothing else, so no ?key= request is ever an admin. Most
		// handlers then call RequireUser and answer 401 regardless.
		if AuthAPIKey != nil {
			if configured := strings.TrimSpace(AuthAPIKey()); configured != "" {
				presented := strings.TrimSpace(r.Header.Get(deploymentKeyHeader))
				fromQuery := false
				if presented == "" {
					presented = strings.TrimSpace(r.URL.Query().Get("key"))
					fromQuery = presented != ""
				}
				// Constant-time: a byte-by-byte == on a blanket auth bypass
				// leaks how much of a guess was right.
				if presented != "" &&
					subtle.ConstantTimeCompare([]byte(presented), []byte(configured)) == 1 {
					// Checked AFTER the comparison, on purpose. Refusing the
					// URL form before knowing whether the key was even right
					// would tell an attacker which spelling to stop guessing
					// at, and this way a wrong key in a URL is answered the
					// same way a wrong key anywhere else is.
					if fromQuery && !deploymentKeyQueryAllowed() {
						// Refused only when nothing ELSE would have let this
						// request through. A signed-in operator who follows a
						// link carrying the key in its query still has a valid
						// session, and answering them with a 401 about a
						// credential they did not need is a lockout dressed as
						// a security improvement. Falling through leaves the
						// refusal strictly additive: it takes away the bypass,
						// not the session.
						if !hasValidSession(db, r) {
							refuseDeploymentKeyInQuery(w, r)
							return
						}
						warnDeploymentKeyInQuery(r)
					} else if fromQuery {
						warnDeploymentKeyInQuery(r)
					}
					if !fromQuery || deploymentKeyQueryAllowed() {
						next.ServeHTTP(w, r)
						return
					}
				}
			}
		}

		// With no accounts nothing is served. It used to be: every request
		// was trusted until somebody made an account, so whoever reached the
		// server first, by a plain POST, became its administrator. serve does
		// not start without an account (gohort --setup makes the first), so
		// this is for an instance that lost its last one; gohort's own
		// internal calls were let through above.
		if !AuthHasUsers(db) {
			http.Error(w, noAccountsRefusal, http.StatusServiceUnavailable)
			return
		}

		// Check session cookie.
		cookie, err := r.Cookie(auth_cookie_name)
		if err != nil {
			redirectToLogin(w, r)
			return
		}
		// Sliding renewal lives HERE and only here: the one path that sees
		// every browser request and can write a cookie. Past the halfway mark
		// the session's expiry moves out to a full duration from now, bounded
		// by an absolute ceiling from its creation — so working in gohort keeps
		// you logged in, and walking away still logs you out. See
		// auth_session_slide.go.
		_, ok := authValidateSessionSliding(db, w, r, cookie.Value)
		if !ok {
			redirectToLogin(w, r)
			return
		}

		// CSRF defense for cookie-authenticated, state-changing requests. Reaching
		// here means the request carried a valid SESSION COOKIE (the machine-to-
		// machine paths — loopback, ?key=, public/bridge-key routes — already
		// returned above), so it is browser-driven and CSRF-relevant. SameSite=Lax
		// on the session cookie is the primary control (it withholds the cookie
		// from cross-site POST/PUT/PATCH/DELETE); this Origin/Referer check is
		// defense-in-depth for the residual Lax gaps and any browser without
		// SameSite. Verify-if-present: a mismatched Origin/Referer is rejected (a
		// CSRF attacker's browser always sends its own Origin on these methods);
		// when neither header is present we do NOT block, since Lax already covered
		// that case and some legitimate same-origin clients omit both.
		if IsStateChangingMethod(r.Method) && !SameOriginRequest(r) {
			http.Error(w, "cross-origin state-changing request rejected", http.StatusForbidden)
			return
		}

		// Per-app access check. appPathOf (app_enabled.go) extracts the mount
		// prefix a URL belongs to ("/research" from "/research/api/..."), and
		// returns "" for the paths that are not an app's: the dashboard root,
		// the auth pages, the top-level /api/* endpoints, and the "/_"-prefixed
		// framework assets (/_ui/ui.js, /_ui/ui.css) that EVERY app page loads.
		// That last exclusion is load-bearing — gate the shared runtime as
		// though it were an app and a locked-down (non-admin) user gets a 403
		// on it, so every page they DO have access to renders blank. Those
		// paths still sit behind the session check above; only the per-app
		// grant is skipped. (Admins bypass UserHasAppAccess entirely, which is
		// why this only ever bit restricted users.)
		if app_path := appPathOf(r.URL.Path); app_path != "" {
			if !UserHasAppAccess(r, app_path) && !appForEveryUser(app_path) && !pathOpensFor(app_path, r) {
				writeForbidden(w, r, app_path)
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func writeForbidden(w http.ResponseWriter, r *http.Request, app_path string) {
	if strings.Contains(strings.ToLower(r.URL.Path), "/api/") ||
		strings.Contains(r.Header.Get("Accept"), "application/json") {
		http.Error(w, "forbidden: no access to "+app_path, http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	body := fmt.Sprintf(`    <h1>Access denied</h1>
    <p>Your account does not have access to <code>%s</code>.</p>
    <p>Contact an administrator if you need access.</p>
    <p><a href="/">Return to dashboard</a></p>`, html.EscapeString(app_path))
	fmt.Fprint(w, authPageHTML("Access denied", body))
}

// loginNextCookie carries where a sign-in returns to: a page that sent a
// signed-out person to /login?next=<path>, such as an OAuth client's sign-in
// (core/oauthsrv), which would otherwise be lost to the dashboard.
const loginNextCookie = "gohort_login_next"

// loginNextPath is raw when it is a path on this site, "" otherwise: never
// another host, however spelled ("//host", "/\host", "https:..."), so the
// return cannot be bent into a redirect off the site.
func loginNextPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) > 2048 || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\\\r\n") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return ""
	}
	return raw
}

// holdLoginNext keeps a GET /login's ?next for the sign-in that follows.
func holdLoginNext(w http.ResponseWriter, r *http.Request) {
	next := loginNextPath(r.URL.Query().Get("next"))
	if next == "" {
		return
	}
	http.SetCookie(w, &http.Cookie{Name: loginNextCookie, Value: url.QueryEscape(next), Path: "/",
		MaxAge: 600, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(r)})
}

// takeLoginNext is where a completed sign-in goes: the held ?next, once, or
// the dashboard.
func takeLoginNext(w http.ResponseWriter, r *http.Request) string {
	c, err := r.Cookie(loginNextCookie)
	if err != nil {
		return "/"
	}
	http.SetCookie(w, &http.Cookie{Name: loginNextCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(r)})
	raw, _ := url.QueryUnescape(c.Value)
	if next := loginNextPath(raw); next != "" {
		return next
	}
	return "/"
}

func redirectToLogin(w http.ResponseWriter, r *http.Request) {
	// For API calls return 401 instead of redirect.
	if strings.HasPrefix(r.URL.Path, "/api/") ||
		strings.Contains(r.Header.Get("Accept"), "application/json") {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	http.Redirect(w, r, "/login", http.StatusFound)
}

// --- Login/Logout Handlers ---

// LoginHandler serves the login page (GET) and processes login (POST).
func LoginHandler(db Database) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			// If no users exist, redirect to dashboard.
			if !AuthHasUsers(db) {
				http.Redirect(w, r, "/", http.StatusFound)
				return
			}
			// If already authenticated, go where the sign-in was for, else
			// the dashboard.
			if cookie, err := r.Cookie(auth_cookie_name); err == nil {
				if _, ok := AuthValidateSession(db, cookie.Value); ok {
					to := "/"
					if next := loginNextPath(r.URL.Query().Get("next")); next != "" {
						to = next
					}
					http.Redirect(w, r, to, http.StatusFound)
					return
				}
			}
			holdLoginNext(w, r)
			serveLoginPage(w, "")

		case http.MethodPost:
			// Login CSRF: a cross-site form that posts the ATTACKER'S
			// credentials here signs the victim into the attacker's account,
			// and whatever they then type or upload lands where the attacker
			// can read it. AuthMiddleware's Origin check never sees this
			// route (it lets the auth pages through before checking), and
			// SameSite does not help, since there is no session cookie to
			// withhold yet. Same verify-if-present rule as everywhere else.
			if !SameOriginRequest(r) {
				Log("[auth] refused a cross-origin login post from %s (Origin %q)", ClientIP(r), r.Header.Get("Origin"))
				http.Error(w, "cross-origin login request rejected", http.StatusForbidden)
				return
			}
			r.ParseForm()
			username := authLoginName(db, strings.TrimSpace(r.FormValue("username")))
			password := r.FormValue("password")
			ip := ClientIP(r).String()
			keys := loginLockKeys(ClientIP(r), username)
			known := knownSignIn(r, username, loginSource(ClientIP(r)))

			// Check lockout before attempting auth.
			for _, k := range keys {
				if isLockedOut(k) && !(known && wideLockKey(k)) {
					// Not listed: the lockout was, when it began. A row per refused
					// attempt let anyone locked out write to the activity log
					// as fast as they could post.
					Log("[auth] locked out (%s) attempted login as %q from %s", k, username, ip)
					serveLoginPage(w, fmt.Sprintf("Too many failed attempts. Try again in %d minutes.", int(lockoutDuration().Minutes())))
					return
				}
			}

			if !AuthCheckPassword(db, username, password) {
				Log("[auth] failed login attempt for user %q from %s", username, ip)
				RecordActivity(r, activity.SignInFailed, username, "wrong username or password")
				locked := false
				for _, k := range keys {
					held, newly := recordFailedLogin(k)
					if !held {
						continue
					}
					if newly {
						Log("[auth] %s locked out after %d failed attempts", k, attemptsFor(k))
					}
					if known && wideLockKey(k) {
						continue
					}
					locked = true
					// One row, when the lockout begins: listed at the first
					// refusal instead, a guesser who stopped at the limit
					// left none.
					if newly {
						RecordActivity(r, activity.SignInFailed, username, lockoutListing(k))
					}
				}
				if locked {
					serveLoginPage(w, fmt.Sprintf("Too many failed attempts. Try again in %d minutes.", int(lockoutDuration().Minutes())))
				} else {
					serveLoginPage(w, "Invalid username or password.")
				}
				return
			}

			// Block pending users from logging in.
			if user, ok := AuthGetUser(db, username); ok && user.Pending {
				RecordActivity(r, activity.SignInFailed, username, "refused: the account is waiting for approval")
				serveLoginPage(w, "Your account is pending approval by an administrator.")
				return
			}

			// A sign-in that worked clears its own counter only: the wide
			// ones were run up by others, and stay for them.
			clearLockout(keys[0])
			rememberSignIn(w, r, username, loginSource(ClientIP(r)))
			setSessionCookie(w, r, AuthCreateSession(db, username))
			Log("[auth] user %q logged in from %s", username, ClientIP(r))
			RecordActivity(r, activity.SignIn, username, "signed in")
			http.Redirect(w, r, takeLoginNext(w, r), http.StatusFound)

		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// LogoutHandler destroys the session and redirects to login.
func LogoutHandler(db Database) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// POST-only: destroying the session on GET is CSRF (an attacker
		// force-logs-out the victim via a link/redirect/img — SameSite=Lax still
		// sends the cookie on a cross-site top-level GET). A GET here is treated as
		// a harmless navigation to the login page, NOT a logout; the UI logs out
		// via a POST form. Cross-site POST is a no-op anyway (Lax withholds the
		// cookie), so no session gets destroyed.
		if r.Method != http.MethodPost {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		// A cross-site form posting here: Lax withholds the cookie from
		// another site, but the cookie-clearing answer below still landed,
		// and a sibling on the same site gets the cookie sent too. Refused
		// before either, as login and signup are.
		if !SameOriginRequest(r) {
			Log("[auth] refused a cross-origin logout from %s (Origin %q)", ClientIP(r), r.Header.Get("Origin"))
			http.Error(w, "cross-origin logout request rejected", http.StatusForbidden)
			return
		}
		if cookie, err := r.Cookie(auth_cookie_name); err == nil {
			username, _ := AuthValidateSession(db, cookie.Value)
			AuthDestroySession(db, cookie.Value)
			if username != "" {
				Log("[auth] user %q logged out", username)
				RecordActivity(r, activity.SignOut, username, "signed out")
			}
		}
		// Cleared with the attributes it was set with (setSessionCookie),
		// as every cleared cookie here is.
		http.SetCookie(w, &http.Cookie{
			Name:     auth_cookie_name,
			Value:    "",
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			Secure:   requestIsHTTPS(r),
			MaxAge:   -1,
		})
		http.Redirect(w, r, "/login", http.StatusFound)
	}
}

// SignupHandler serves the signup page (GET) and creates new users (POST).
func SignupHandler(db Database) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Block if signup is disabled.
		if AuthSignupAllowed == nil || !AuthSignupAllowed() {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}

		switch r.Method {
		case http.MethodGet:
			// If already authenticated, redirect to dashboard.
			if cookie, err := r.Cookie(auth_cookie_name); err == nil {
				if _, ok := AuthValidateSession(db, cookie.Value); ok {
					http.Redirect(w, r, "/", http.StatusFound)
					return
				}
			}
			serveSignupPage(w, "")

		case http.MethodPost:
			// Signup CSRF: a cross-site form posting here makes an account
			// the attacker chose, from the victim's browser and address.
			// AuthMiddleware's Origin check never sees this route, as with
			// login. Same verify-if-present rule as everywhere else.
			if !SameOriginRequest(r) {
				Log("[auth] refused a cross-origin signup post from %s (Origin %q)", ClientIP(r), r.Header.Get("Origin"))
				http.Error(w, "cross-origin signup request rejected", http.StatusForbidden)
				return
			}
			// Bounded per address: each signup mails the administrators, and
			// "already exists" answers whether an account does.
			if !signupPerSource.Allow(RequestSource(r)) {
				serveSignupPage(w, "Too many sign-up attempts from this address. Try again later.")
				return
			}
			r.ParseForm()
			email := strings.TrimSpace(r.FormValue("email"))
			password := r.FormValue("password")
			confirm := r.FormValue("confirm")

			if email == "" || password == "" {
				serveSignupPage(w, "Email and password are required.")
				return
			}
			// Optional: a name is theirs to give, here or later.
			displayName := ""
			if strings.TrimSpace(r.FormValue("display_name")) != "" {
				var nameErr error
				if displayName, nameErr = displayname.Clean(r.FormValue("display_name")); nameErr != nil {
					serveSignupPage(w, "Your name: "+nameErr.Error()+".")
					return
				}
			}
			canonical, emailErr := accountname.Canonical(email)
			if len(email) > 254 || !isValidEmail(email) || emailErr != nil {
				serveSignupPage(w, "Please enter a valid email address.")
				return
			}
			email = canonical
			if why := PasswordProblem(password); why != "" {
				serveSignupPage(w, why)
				return
			}
			if password != confirm {
				serveSignupPage(w, "Passwords do not match.")
				return
			}
			if _, err := authNewName(db, email); err != nil {
				serveSignupPage(w, "An account with that email already exists.")
				return
			}

			// Create as pending non-admin user.
			AuthSetUser(db, email, password, false)
			// Mark as pending approval.
			var user AuthUser
			db.Get(AuthTable, "user:"+email, &user)
			user.Pending = true
			user.DisplayName = displayName
			db.Set(AuthTable, "user:"+email, user)

			Log("[auth] new signup (pending): %q from %s", email, ClientIP(r))
			RecordActivity(r, activity.SignUp, email, "signed up; waiting for approval")

			// Notify admins of the new signup.
			NotifyAdmin("["+ServiceName()+"] New signup pending approval",
				fmt.Sprintf("A new user has signed up on %s and is awaiting approval.\n\nEmail: %s\n\nAdmin panel: %s/admin/\n", DashboardURL(), email, DashboardURL()))

			serveSignupPage(w, "Account created. An administrator will review your request.")

		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// authBreakOut takes a sign-in page out of a frame of this deployment's (a
// panel) and into the whole window: a sign-in that ran out while a page was
// open in a panel signs in over the whole window, not inside the panel. A
// frame of somebody else's is left alone (frame-ancestors keeps those out).
// Only the sign-in pages (signInPageHTML): a page someone may not open says
// so where they opened it, and the dashboard behind the panel stays.
const authBreakOut = `<script>try{if(window.top!==window.self&&window.top.location.origin===location.origin)window.top.location.replace(location.href);}catch(e){}</script>`

// authPageHTML wraps a page body in the shared, themed auth-page shell used by
// login / sign-up / forgot / reset / access-denied. Built by concatenation (not
// fmt) so CSS percent literals need no escaping, and themed via the active
// theme's tokens (data-theme + injected ThemeCSS). The body brings its own
// header (ascii-logo or an h1/h2) plus its form/content; the shell supplies the
// chrome + the .auth-box wrapper. Replaces five near-identical hand-rolled
// page templates.
func authPageHTML(title, body string) string { return authShellHTML(title, body, "") }

// signInPageHTML is authPageHTML for the pages that sign someone in (login,
// sign-up, forgot and reset password), which leave a panel (authBreakOut).
func signInPageHTML(title, body string) string {
	return authShellHTML(title, body, authBreakOut)
}

func authShellHTML(title, body, head string) string {
	return `<!DOCTYPE html>
<html lang="en" data-theme="` + ui.ActiveTheme() + `" data-style="` + ui.ActiveStyle() + `">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
` + faviconLinkTag + `
` + ui.AppHead(ui.ActiveTheme()) + `<title>` + title + `</title>
<style>
` + ui.ThemeCSS() + `
  * { margin: 0; padding: 0; box-sizing: border-box; }
  body {
    font-family: var(--font-ui, -apple-system, BlinkMacSystemFont, 'Segoe UI', Helvetica, Arial, sans-serif);
    text-shadow: var(--text-glow, none);
    background: var(--bg-0); color: var(--text); min-height: 100vh;
    display: flex; flex-direction: column; align-items: center; justify-content: center;
    padding: 20px;
  }
  .auth-box {
    background: var(--bg-1); border: 1px solid var(--border); border-radius: calc(var(--btn-radius, 6px) * 4 / 3);
    padding: 2rem; width: 100%; max-width: 380px;
  }
  .ascii-logo {
    font-family: 'Orbitron', -apple-system, BlinkMacSystemFont, 'Segoe UI', Helvetica, sans-serif;
    font-size: 2.4rem; font-weight: 700; line-height: 1; letter-spacing: 0.15em;
    text-transform: uppercase; margin-bottom: 1.5rem; text-align: center;
    background: linear-gradient(180deg, var(--text-hi) 0%, var(--border) 100%);
    -webkit-background-clip: text; -webkit-text-fill-color: transparent; background-clip: text;
  }
  h1 { color: var(--danger); font-size: 1.4rem; margin-bottom: 0.75rem; }
  h2 { font-size: var(--fs-xl, 1.1rem); color: var(--text-hi); margin-bottom: 1rem; }
  p { margin: 8px 0; line-height: 1.5; }
  a { color: var(--accent); }
  code { background: var(--bg-0); padding: 2px 6px; border-radius: 4px; }
  .form-group { margin-bottom: 1rem; }
  label { display: block; font-size: var(--fs-sm, 0.85rem); color: var(--text-mute); margin-bottom: 0.3rem; }
  input[type="text"], input[type="email"], input[type="password"] {
    width: 100%; padding: 0.6rem 0.8rem; background: var(--bg-0);
    border: 1px solid var(--border); border-radius: 6px; color: var(--text);
    font-size: var(--fs-lg, 0.95rem); transition: border-color 0.2s;
  }
  input:focus { outline: none; border-color: var(--accent); }
  button {
    width: 100%; padding: 0.7rem; background: var(--accent); border: 1px solid var(--accent);
    border-radius: 6px; color: var(--text-on-accent, #fff); font-size: var(--fs-lg, 0.95rem); font-weight: 600; cursor: pointer;
    transition: filter 0.2s;
  }
  button:hover { filter: brightness(1.08); }
  .error {
    background: color-mix(in srgb, var(--danger) 18%, transparent);
    border: 1px solid var(--danger); border-radius: 6px;
    padding: 0.5rem 0.8rem; margin-bottom: 1rem; color: var(--danger); font-size: var(--fs-sm, 0.85rem);
  }
  .success {
    background: color-mix(in srgb, var(--success) 18%, transparent);
    border: 1px solid var(--success); border-radius: 6px;
    padding: 0.5rem 0.8rem; margin-bottom: 1rem; color: var(--success); font-size: var(--fs-sm, 0.85rem);
  }
  .alt-link {
    display: block; text-align: center; margin-top: 1rem;
    font-size: var(--fs-sm, 0.85rem); color: var(--accent); text-decoration: none;
  }
  .alt-link:hover { text-decoration: underline; }
  /* These pages do not load the framework's stylesheet, so its touch rule
     never reached them: the fields fell back to 0.95rem, under the 16px
     below which an iPhone zooms into a focused field and stays zoomed. A
     phone also gets the card's width back from its padding. */
  @media (pointer: coarse) {
    input[type="text"], input[type="email"], input[type="password"] { font-size: 16px; }
  }
  @media (max-width: 480px) {
    body { padding: 12px; }
    .auth-box { padding: 1.4rem 1.1rem; }
    .ascii-logo { font-size: 2rem; }
  }
</style>
` + head + `
</head>
<body>
  <div class="auth-box">
` + body + `
  </div>
</body>
</html>`
}

func serveSignupPage(w http.ResponseWriter, errMsg string) {
	error_html := ""
	if errMsg != "" {
		error_html = fmt.Sprintf(`<div class="error">%s</div>`, html.EscapeString(errMsg))
	}

	body := `    <div class="ascii-logo">Gohort</div>
    ` + error_html + `
    <form method="POST" action="/signup">
      <div class="form-group">
        <label for="display_name">Your name (optional)</label>
        <input type="text" id="display_name" name="display_name" autocomplete="name" maxlength="64" autofocus>
      </div>
      <div class="form-group">
        <label for="email">Email</label>
        <input type="email" id="email" name="email" autocomplete="email">
      </div>
      <div class="form-group">
        <label for="password">Password</label>
        <input type="password" id="password" name="password" autocomplete="new-password">
      </div>
      <div class="form-group">
        <label for="confirm">Confirm Password</label>
        <input type="password" id="confirm" name="confirm" autocomplete="new-password">
      </div>
      <button type="submit">Create Account</button>
    </form>
    <a class="alt-link" href="/login">Already have an account? Sign in</a>`
	page := signInPageHTML("Gohort - Sign Up", body)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, page)
}

// ForgotHandler serves the forgot password page (GET) and sends reset emails (POST).
// Ceilings on the logged-out account endpoints. Generous for a person,
// tight against a script.
var (
	forgotPerSource  = NewRateLimiter(5, 10*time.Minute)
	forgotPerAccount = NewRateLimiter(3, time.Hour)
	signupPerSource  = NewRateLimiter(5, time.Hour)
)

func ForgotHandler(db Database) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			serveForgotPage(w, "", false)

		case http.MethodPost:
			// A cross-site form posting here mails a reset link to whoever
			// the attacker names, from the visitor's address, which also
			// spends that address's share of the limit below. Same
			// verify-if-present rule as signup and login.
			if !SameOriginRequest(r) {
				Log("[auth] refused a cross-origin password reset request from %s (Origin %q)", ClientIP(r), r.Header.Get("Origin"))
				http.Error(w, "cross-origin password reset request rejected", http.StatusForbidden)
				return
			}
			r.ParseForm()
			email := strings.TrimSpace(r.FormValue("email"))

			// Bounded per address and per account: each request otherwise
			// mailed the account again, without limit, from anyone.
			src := RequestSource(r)
			if !forgotPerSource.Allow(src) || (email != "" && !forgotPerAccount.Allow(strings.ToLower(email))) {
				Log("[auth] password reset requests for %q from %s over the limit: none sent", email, src)
				serveForgotPage(w, "If an account exists with that email, a reset link has been sent.", true)
				return
			}
			// Always show success to avoid email enumeration. The mail goes
			// out in the background, so an existing account does not answer
			// measurably slower than a missing one.
			if email != "" && isValidEmail(email) {
				email = authLoginName(db, email)
				if user, ok := AuthGetUser(db, email); ok && !user.Pending {
					token := createResetToken(db, email)
					link := DashboardURL() + "/reset?token=" + token
					go SendNotification(email,
						"["+ServiceName()+"] Password Reset",
						fmt.Sprintf("A password reset was requested for your account on %s.\n\nReset your password:\n\n%s\n\nThis link expires in 1 hour. If you did not request this, ignore this email.\n", DashboardURL(), link))
					Log("[auth] password reset requested for %q from %s", email, ClientIP(r))
				}
			}
			serveForgotPage(w, "If an account exists with that email, a reset link has been sent.", true)

		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// ResetHandler serves the password reset page (GET) and processes the reset (POST).
func ResetHandler(db Database) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.URL.Query().Get("token")
		if token == "" {
			http.Redirect(w, r, "/forgot", http.StatusFound)
			return
		}

		switch r.Method {
		case http.MethodGet:
			// An invalid token gets no form, so nothing the URL carried is
			// written back into the page.
			if _, ok := validateResetToken(db, token); !ok {
				serveResetPage(w, "", "This reset link is invalid or has expired.")
				return
			}
			serveResetPage(w, token, "")

		case http.MethodPost:
			r.ParseForm()
			password := r.FormValue("password")
			confirm := r.FormValue("confirm")

			username, ok := consumeResetToken(db, token)
			if !ok {
				serveResetPage(w, "", "This reset link is invalid or has expired.")
				return
			}
			if why := PasswordProblem(password); why != "" {
				// Re-create the token since consumeResetToken deleted it.
				new_token := createResetToken(db, username)
				serveResetPage(w, new_token, why)
				return
			}
			if password != confirm {
				new_token := createResetToken(db, username)
				serveResetPage(w, new_token, "Passwords do not match.")
				return
			}
			if _, exists := AuthGetUser(db, username); !exists {
				serveResetPage(w, "", "Account not found.")
				return
			}
			// Preserve every field (admin, apps, preferences) — set only the hash.
			AuthAdminSetPassword(db, username, password)
			Log("[auth] password reset completed for %q from %s", username, ClientIP(r))
			serveLoginPage(w, "Password has been reset. You can now log in.")

		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

func serveForgotPage(w http.ResponseWriter, msg string, success bool) {
	msg_html := ""
	if msg != "" {
		class := "error"
		if success {
			class = "success"
		}
		msg_html = fmt.Sprintf(`<div class="%s">%s</div>`, class, html.EscapeString(msg))
	}

	body := `    <h2>Forgot Password</h2>
    ` + msg_html + `
    <form method="POST" action="/forgot">
      <div class="form-group">
        <label for="email">Email</label>
        <input type="email" id="email" name="email" autocomplete="email" autofocus>
      </div>
      <button type="submit">Send Reset Link</button>
    </form>
    <a class="alt-link" href="/login">Back to login</a>`
	page := signInPageHTML("Forgot Password", body)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	noStore(w)
	fmt.Fprint(w, page)
}

func serveResetPage(w http.ResponseWriter, token string, errMsg string) {
	error_html := ""
	if errMsg != "" {
		error_html = fmt.Sprintf(`<div class="error">%s</div>`, html.EscapeString(errMsg))
	}
	// If token is empty (expired/invalid), don't show the form.
	form_html := ""
	if token != "" {
		form_html = fmt.Sprintf(`
    <form method="POST" action="/reset?token=%s">
      <div class="form-group">
        <label for="password">New Password</label>
        <input type="password" id="password" name="password" autocomplete="new-password" autofocus>
      </div>
      <div class="form-group">
        <label for="confirm">Confirm Password</label>
        <input type="password" id="confirm" name="confirm" autocomplete="new-password">
      </div>
      <button type="submit">Reset Password</button>
    </form>`, html.EscapeString(url.QueryEscape(token)))
	}

	body := `    <h2>Reset Password</h2>
    ` + error_html + `
    ` + form_html + `
    <a class="alt-link" href="/login">Back to login</a>`
	page := signInPageHTML("Reset Password", body)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	noStore(w)
	fmt.Fprint(w, page)
}

// noStore keeps a page out of every cache, a browser's and a proxy's: the
// reset page carries its token in the address the form posts to, and a kept
// copy would hand the token to whoever reads the cache. Pragma for HTTP/1.0
// caches.
func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}

// signupEnabled reports whether self-service signup is currently allowed.
func signupEnabled() bool {
	return AuthSignupAllowed != nil && AuthSignupAllowed()
}

// --- Login Page ---

func serveLoginPage(w http.ResponseWriter, errMsg string) {
	error_html := ""
	if errMsg != "" {
		error_html = fmt.Sprintf(`<div class="error">%s</div>`, html.EscapeString(errMsg))
	}
	links := `<a class="alt-link" href="/forgot">Forgot password?</a>`
	if signupEnabled() {
		links += `<a class="alt-link" href="/signup">Don't have an account? Sign up</a>`
	}

	sso := ""
	if AuthDB != nil {
		sso = ssoButton(AuthDB())
	}
	body := `    <div class="ascii-logo">Gohort</div>
    ` + error_html + `
` + sso + `    <form method="POST" action="/login">
      <div class="form-group">
        <label for="username">Email</label>
        <input type="text" id="username" name="username" autocomplete="username" autofocus>
      </div>
      <div class="form-group">
        <label for="password">Password</label>
        <input type="password" id="password" name="password" autocomplete="current-password">
      </div>
      <button type="submit">Sign In</button>
    </form>
    ` + links
	page := signInPageHTML("Gohort - Login", body)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, page)
}

// --- Setup Menu Integration ---

// BuildAuthSetup creates the --setup menu section for authentication.
func BuildAuthSetup(db Database) (*Options, *authSetupState) {
	state := &authSetupState{}

	// Load existing users for display.
	state.users = AuthListUsers(db)

	menu := NewOptions(" [Authentication] ", "(selection or 'q' to return to previous)", 'q')

	menu.Func("List Users", func() bool {
		users := AuthListUsers(db)
		if len(users) == 0 {
			Stderr("\n  No users configured. Authentication is disabled.\n\n")
			return true
		}
		Stdout("\n  Configured Users:\n")
		for _, u := range users {
			role := "user"
			if u.Admin {
				role = "admin"
			}
			Stdout("    - %s (%s)\n", u.Username, role)
		}
		Stdout(NONE)
		return true
	})

	menu.Func("Add User", func() bool {
		username := GetInput("Email: ")
		if username == "" {
			return true
		}
		username, err := authNewName(db, username)
		if err != nil {
			Stderr("\n  %s.\n\n", err)
			return true
		}
		password := GetInput("Password: ")
		if why := PasswordProblem(password); why != "" {
			Stderr("\n  %s\n\n", why)
			return true
		}
		admin_input := GetInput("Admin? (y/n): ")
		admin := strings.ToLower(strings.TrimSpace(admin_input)) == "y"
		AuthSetUser(db, username, password, admin)
		Stdout("\n  User %q added.\n\n", username)
		return true
	})

	menu.Func("Change Password", func() bool {
		username := GetInput("Email: ")
		if username == "" {
			return true
		}
		user, ok := AuthGetUser(db, username)
		if !ok {
			Stderr("\n  User %q not found.\n\n", username)
			return true
		}
		password := GetInput("New password: ")
		if why := PasswordProblem(password); why != "" {
			Stderr("\n  %s\n\n", why)
			return true
		}
		AuthSetUser(db, username, password, user.Admin)
		Stdout("\n  Password updated for %q.\n\n", username)
		return true
	})

	menu.Func("Remove User", func() bool {
		username := GetInput("Email: ")
		if username == "" {
			return true
		}
		if _, ok := AuthGetUser(db, username); !ok {
			Stderr("\n  User %q not found.\n\n", username)
			return true
		}
		AuthDeleteUser(db, username)
		Stdout("\n  User %q removed.\n\n", username)
		return true
	})

	return menu, state
}

type authSetupState struct {
	users []AuthUser
}

// UserListJSON returns a JSON array of user summaries (no password hashes).
func UserListJSON(db Database) []byte {
	users := AuthListUsers(db)
	type userSummary struct {
		Username    string   `json:"username"`
		DisplayName string   `json:"display_name"`
		Admin       bool     `json:"admin"`
		Pending     bool     `json:"pending"`
		Apps        []string `json:"apps"`
	}
	summaries := make([]userSummary, len(users))
	for i, u := range users {
		apps := u.Apps
		if apps == nil {
			apps = []string{}
		}
		summaries[i] = userSummary{Username: u.Username, DisplayName: u.DisplayName, Admin: u.Admin, Pending: u.Pending, Apps: apps}
	}
	data, _ := json.Marshal(summaries)
	return data
}

// UserCandidatesJSON returns the deployment's users as ACL-picker candidates:
// [{value, label}], the username as the value and the person as everyone
// else reads them as the label: their name beside the username
// (displayname.Shown), or the username alone while they have no name.
// Pending (unapproved) users are excluded — they can't log in, so granting them
// access is meaningless. This is the shared source for every ui.ACLPicker
// (credential / tool / shared-agent access editors). Sorted by username for a
// stable list.
// except is the person doing the sharing, left out of their own picker. An
// owner handing something to colleagues is choosing who ELSE gets it; offering
// them their own name is offering a choice that does nothing, since every
// setter drops the owner from a recipient list. Picking it and watching the
// chip vanish on save is the small version of a picker that stores names and
// changes nothing.
//
// A caller with nobody to exclude — an admin granting on a deployment resource,
// where they may legitimately be one of the grantees — passes "".
func UserCandidatesJSON(db Database, except string) []byte {
	users := AuthListUsers(db)
	type candidate struct {
		Value string `json:"value"`
		Label string `json:"label"`
	}
	except = strings.TrimSpace(except)
	out := []candidate{}
	for _, u := range users {
		if u.Pending || (except != "" && u.Username == except) {
			continue
		}
		out = append(out, candidate{Value: u.Username, Label: displayname.Shown(u.DisplayName, u.Username)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Value < out[j].Value })
	data, _ := json.Marshal(out)
	return data
}

const tuneActivityRetention = "tune_activity_retention_days"

func init() {
	RegisterTunable(TunableSpec{
		Key: tuneActivityRetention, Category: "Sign-in & security",
		Label:  "Activity log retention",
		Help:   "How many days the activity log (Admin › Overview › Activity Log) keeps an event: sign-ins and failed sign-ins, account and credential changes, peers, approvals.",
		Detail: "Older events are removed as new ones are written, at most once an hour, so lowering this takes effect within the hour. Raising it keeps what is still there; it cannot bring back what was already removed.",
		Kind:   KindDays, Default: 90, Min: 1, Max: 3650,
	})
	activity.RetentionDays = func() int { return TuneInt(tuneActivityRetention) }
}

// RecordActivity adds an event to the activity log (core/activity), with
// where the request came from. user is who acted, or for a failed sign-in the
// name that was tried; detail says what happened, in an administrator's words.
// Never pass a secret: the log is read by every administrator.
func RecordActivity(r *http.Request, kind, user, detail string) {
	if AuthDB == nil {
		return
	}
	db := AuthDB()
	if db == nil {
		return
	}
	e := activity.Event{Kind: kind, User: user, Detail: detail}
	if r != nil {
		if ip := ClientIP(r); ip != nil {
			e.IP = ip.String()
		}
		e.Browser = r.UserAgent()
	}
	activity.Record(db, e)
}

// externalURL is the address the administrator gave this site (Admin >
// Overview > Site), without a trailing slash. Empty when none is set.
func externalURL() string {
	if AuthDB == nil {
		return ""
	}
	db := AuthDB()
	if db == nil {
		return ""
	}
	var ext string
	db.Get(WebTable, "external_url", &ext)
	return strings.TrimRight(strings.TrimSpace(ext), "/")
}

// errSiteHost is SiteBase's refusal of a Host it cannot build an address on.
var errSiteHost = errors.New("this page's address is not one a provider can be sent back to: set this site's External URL (Admin > Overview > Site)")

// SiteBase is this site's own address, as a provider or service is given it:
// the External URL when one is set, else the scheme and Host this request
// came in on. The Host is whatever the client sent, so only a plain host or
// host:port is taken; anything else (a path, a user, a query) is refused
// rather than written into a callback.
func SiteBase(r *http.Request) (string, error) {
	if ext := externalURL(); ext != "" {
		return ext, nil
	}
	if !plainHost(r.Host) {
		return "", errSiteHost
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host, nil
}

// plainHost reports whether h is a host or host:port and nothing more: it
// parses as the authority of a URL and is the whole of it, which a user, a
// path, a query, an escape or a character no host has is not.
func plainHost(h string) bool {
	u, err := url.Parse("//" + h)
	return err == nil && u.Host == h && u.Hostname() != ""
}
