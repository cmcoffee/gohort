package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/cmcoffee/gohort/core/notices"
)

// AccountToken is a per-user PERSONAL ACCESS TOKEN: the credential a user pastes
// into an external client (the X-API-Key header) to reach THEIR OWN gohort agents
// and MCP tools. It is the account-page-native equivalent of a Bridges key —
// minted/managed under /account, scoped to the user — so personal access lives
// with the user's account instead of being coupled to the messaging Bridges app.
//
// Stored in a single global table keyed by a SHA-256 of the secret (see
// accountTokenKey) so auth is still an O(1) Get but a copy of the store is not
// a copy of everyone's keys; the Owner field scopes listing + revocation. The
// full secret is returned exactly once (at mint) and never stored: the record's
// Token field holds only the masked hint the account page shows.
type AccountToken struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Owner   string `json:"owner"`
	Token   string `json:"token,omitempty"` // full secret: returned once at mint; stored and listed masked
	Created string `json:"created"`
	// LastSeen is the last time this key authenticated anything, to the hour.
	//
	// The field existed from the start and nothing ever wrote it, so every key
	// read as never-used and the one question that makes expiry actionable —
	// which of these is nobody using? — had no answer. Written lazily (see
	// touchAccountToken): once an hour per key, not once per request, so the
	// O(1) lookup this store was designed around stays that way.
	LastSeen string `json:"last_seen,omitempty"`
	// Expires bounds the key's life. RFC3339; EMPTY MEANS NEVER. Its owner
	// chooses it when the key is made, within the admin's longest lifetime
	// (AccountKeyLifetime), and may later bring it closer but never push it
	// out (Shorten). A key with none or a later one than the
	// lifetime allows is brought within it, counted from that moment, so a key
	// that predates the setting gets its full lifetime rather than dying on
	// the spot.
	//
	// A bearer secret with no expiry is only ever revoked by somebody
	// remembering to. The peer surface solved the same problem with 15-minute
	// access tokens and a rotating refresh family, which is more machinery
	// than a key pasted into a client config wants; an optional deadline plus
	// an honest last-used date is the version that fits here.
	//
	// One trap, since "" is the meaningful cleared state: kvlite encodes
	// through gob, which omits zero values, so a Get that decodes a cleared
	// deadline into a REUSED struct leaves the old date in place. Every reader
	// here declares a fresh AccountToken per record; keep it that way.
	Expires string `json:"expires,omitempty"`
	// Warned is the deadline its owner was told is close (warnKeyDeadline),
	// so the warning goes once per deadline rather than on every sweep. A key
	// given a new deadline (Shorten) is warned again about that one.
	Warned string `json:"warned,omitempty"`
	// RenewDays, when set, makes the deadline slide: each time the MCP client
	// that signed in for this key renews its tokens (core/oauthsrv), the
	// deadline moves to that many days from then, within the admin's longest
	// lifetime (Renew). So a client in use keeps working and one left unused
	// that long ends, as OAuth sign-ins elsewhere behave. Set only on a key a
	// sign-in made (KeepAlive); a pasted key's deadline is fixed. Cleared by
	// Shorten, so an owner who brings the end closer is not undone by the
	// next renewal. Zero (every key before it, and every pasted key) = fixed.
	RenewDays int `json:"renew_days,omitempty"`

	// Scope narrows what a key may do at an outward-facing surface (the OpenAI
	// /v1 endpoint). NIL = LEGACY UNRESTRICTED: a key minted before scoping
	// existed reaches every feature and target its owner can, so turning
	// enforcement on doesn't break a live integration. A non-nil Scope is
	// deny-by-default — only the listed features and targets are allowed.
	// New keys are minted with an explicit (possibly empty) Scope, so they are
	// restricted from the start; the nil case is strictly the pre-scoping
	// grandfather. See AllowsFeature / AllowsTarget.
	Scope *TokenScope `json:"scope,omitempty"`
}

// TokenScope is a key's allow-list. Two independent dimensions the user sets
// per key: which admin-permitted FEATURES the key may use (the OpenAI endpoint
// is the first), and which agent/channel/tier TARGETS it may drive. Both are
// deny-by-default within a non-nil scope.
type TokenScope struct {
	// Features the key may use, e.g. "openai". A feature the admin has not
	// permitted for this user is denied regardless — the key toggle only
	// narrows within what the admin already allows.
	Features []string `json:"features,omitempty"`
	// Targets the key may drive: "worker", "lead", "agent:<id>",
	// "channel:<chat>". Matched against the resolved /v1 target.
	Targets []string `json:"targets,omitempty"`
	// Tools the key may call over MCP ("ask_agent", "list_agents", ...).
	//
	// A POINTER, and deliberately not the deny-by-default of the two fields
	// above. Nil means NOT NARROWED — every exposed tool — because this field
	// arrived after keys existed: a scoped key written before it would
	// otherwise lose every tool the moment the field shipped, which is the
	// breakage the nil-Scope grandfather exists to prevent, one level down.
	// Non-nil is deny-by-default like the rest, INCLUDING an empty list, so a
	// user who unticks everything gets a key that calls nothing rather than a
	// key that silently reverts to all.
	Tools *[]string `json:"tools,omitempty"`
	// AgentsBindMCP marks a key whose agent targets are its MCP allow-list
	// too: over MCP it reaches the agents it lists and no others, as over
	// the Model API. Keys scoped before this reached every agent with
	// the (now retired) "Reachable over MCP" switch on, plus the ones they listed; such a key is
	// migrated the first time it is seen (bindAgentsToMCP), listing the
	// agents it reached then, so it keeps them.
	AgentsBindMCP bool `json:"agents_bind_mcp,omitempty"`
	// Outside marks a key a platform uses on behalf of people who are not
	// gohort users: a chat widget's backend, say. Every call names the person
	// it is for, and the turn runs in that person's own memory rather than the
	// owner's (docs/design/outside-audience.md). Such a key opens one door, the
	// Model API, and reaches agents only: no MCP, no desktop bridge, no raw
	// model tier, no channel, no app agent. Off for every key that predates it.
	Outside bool `json:"outside,omitempty"`
}

// OutsideAudienceDoor is the one feature an outside-audience key may use: the
// OpenAI-compatible Model API.
const OutsideAudienceDoor = "openai"

// A key does one thing: it is of one kind. The kind is read off what the key
// holds rather than stored beside it, so every key written before keys had
// kinds already has one, or reads as holding several.
const (
	KeyKindAgents  = "agents"  // the Model API, to your agents, app agents and channels
	KeyKindMCP     = "mcp"     // MCP, to your agents and their tools
	KeyKindDesktop = "desktop" // the desktop app, lending its computer to your agents
	KeyKindOutside = "outside" // the Model API, for people outside gohort
	KeyKindSeveral = "several" // an older key holding more than one of these
)

// keyKindDoors are the features a key of each kind is made of. There is no
// raw-models kind: the model proxy takes the one key an administrator sets
// for it (apps/ollama_proxy), and /v1 serves agents only. A raw-models key
// made before opens nothing now.
var keyKindDoors = map[string][]string{
	KeyKindAgents:  {"openai"},
	KeyKindMCP:     {"mcp"},
	KeyKindDesktop: {"desktop"},
	KeyKindOutside: {OutsideAudienceDoor},
}

// KeyKindDoors is the features a key of this kind is made of, nil for no kind.
func KeyKindDoors(kind string) []string {
	return append([]string(nil), keyKindDoors[kind]...)
}

// Kind is what a key of this scope is for: one of the KeyKind values, or ""
// for a key that opens nothing yet. A nil scope, the unrestricted key from
// before scoping, holds every kind.
func (s *TokenScope) Kind() string {
	if s == nil {
		return KeyKindSeveral
	}
	if s.Outside {
		return KeyKindOutside
	}
	has := func(f string) bool { return containsFold(s.Features, f) }
	var kinds []string
	if has("desktop") {
		kinds = append(kinds, KeyKindDesktop)
	}
	if has("mcp") {
		kinds = append(kinds, KeyKindMCP)
	}
	// A raw-models key from before ("models", and the Model API's door with
	// the raw tiers as its targets) is no kind now: it opens nothing.
	if has("openai") && !has("models") {
		kinds = append(kinds, KeyKindAgents)
	}
	switch len(kinds) {
	case 0:
		return ""
	case 1:
		return kinds[0]
	}
	return KeyKindSeveral
}

// ForOutsideAudience reports a key marked for people outside gohort.
func (t *AccountToken) ForOutsideAudience() bool {
	return t != nil && t.Scope != nil && t.Scope.Outside
}

// AllowsFeature reports whether the key permits a feature. A nil scope is the
// legacy-unrestricted grandfather (see AccountToken.Scope) and allows anything.
func (t *AccountToken) AllowsFeature(feature string) bool {
	if t == nil {
		return false
	}
	if t.Scope == nil {
		return true // legacy: minted before scoping — unrestricted
	}
	if t.Scope.Outside && !strings.EqualFold(strings.TrimSpace(feature), OutsideAudienceDoor) {
		return false
	}
	return containsFold(t.Scope.Features, feature)
}

// AllowsTarget reports whether the key permits a resolved /v1 target. Nil scope
// = legacy-unrestricted. An empty target set on a non-nil scope denies all —
// deny-by-default is the whole point.
func (t *AccountToken) AllowsTarget(target string) bool {
	if t == nil {
		return false
	}
	if t.Scope == nil {
		return true // legacy: unrestricted
	}
	if t.Scope.Outside && !strings.HasPrefix(strings.TrimSpace(target), "agent:") {
		return false
	}
	return containsFold(t.Scope.Targets, target)
}

// AllowsTool reports whether the key may call an MCP tool by name. Nil scope is
// the legacy grandfather; a nil Tools list inside a scope means the key was
// written before tool scoping and is not narrowed by it.
func (t *AccountToken) AllowsTool(name string) bool {
	if t == nil {
		return false
	}
	if t.Scope == nil || t.Scope.Tools == nil {
		return true
	}
	return containsFold(*t.Scope.Tools, name)
}

// IsLegacyUnscoped reports a key that predates scoping (nil Scope). Surfaced so
// the account + admin UIs can flag "this key is unrestricted — set a scope",
// turning the grandfather from an invisible allow into a visible one.
func (t *AccountToken) IsLegacyUnscoped() bool { return t != nil && t.Scope == nil }

func containsFold(list []string, want string) bool {
	want = strings.TrimSpace(want)
	for _, v := range list {
		if strings.EqualFold(strings.TrimSpace(v), want) {
			return true
		}
	}
	return false
}

// Expired reports whether the key's deadline has passed. A key with no
// deadline never expires.
func (t *AccountToken) Expired() bool {
	if t == nil || strings.TrimSpace(t.Expires) == "" {
		return false
	}
	deadline, err := time.Parse(time.RFC3339, t.Expires)
	if err != nil {
		// An unparseable deadline is treated as expired. The alternative is a
		// key that outlives a corrupted date field forever, and failing closed
		// on a credential costs a re-mint rather than an open door.
		return true
	}
	return time.Now().After(deadline)
}

// accountTokenTouchInterval is how stale LastSeen may get before a request
// writes it. An hour is fine enough to answer "is anyone still using this?"
// and coarse enough that the write is nowhere near the hot path.
const accountTokenTouchInterval = time.Hour

const accountTokenTable = "account_tokens"

// accountTokenHashPrefix marks a row keyed by the secret's hash. A key without
// it is a row written before hashing, keyed by the raw secret.
const accountTokenHashPrefix = "sha256:"

// accountTokenKey is the store key for a secret. The secret is 24 random bytes,
// so a plain (unsalted, fast) hash is enough: there is nothing to brute-force.
func accountTokenKey(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return accountTokenHashPrefix + hex.EncodeToString(sum[:])
}

// AccountTokenStandIn resolves a secret that is not a key's own to the store
// reference (AccountToken.StoreRef) of the key it stands for: an access token
// an MCP client got by signing in (core/oauthsrv). "" when it stands for
// none, or is not one. Set once at startup by the package that issues them.
var AccountTokenStandIn func(secret string) string

// loadAccountToken finds the record for a presented secret and returns it with
// its store key. A legacy row keyed by the raw secret is rehashed on the spot,
// so an existing key keeps working and stops being stored in the clear the
// first time it is used (rehashAccountTokens does the rest in one pass).
func loadAccountToken(secret string) (AccountToken, string, bool) {
	var t AccountToken
	if RootDB == nil || strings.TrimSpace(secret) == "" || strings.HasPrefix(secret, accountTokenHashPrefix) {
		return t, "", false
	}
	key := accountTokenKey(secret)
	if RootDB.Get(accountTokenTable, key, &t) {
		if keysWithheld(t.Owner) {
			return AccountToken{}, "", false
		}
		return t, key, true
	}
	// A token standing for a key (an OAuth sign-in's access token) is the
	// key itself from here: its scope, its expiry, and gone when it is.
	if AccountTokenStandIn != nil {
		if ref := AccountTokenStandIn(secret); strings.HasPrefix(ref, accountTokenHashPrefix) && RootDB.Get(accountTokenTable, ref, &t) {
			if keysWithheld(t.Owner) {
				return AccountToken{}, "", false
			}
			return t, ref, true
		}
		t = AccountToken{}
	}
	var legacy AccountToken
	if !RootDB.Get(accountTokenTable, secret, &legacy) {
		return t, "", false
	}
	legacy.Token = maskAccountToken(secret)
	RootDB.Set(accountTokenTable, key, legacy)
	RootDB.Unset(accountTokenTable, secret)
	if keysWithheld(legacy.Owner) {
		return AccountToken{}, "", false
	}
	return legacy, key, true
}

// keysWithheld reports whether owner may not use API keys (Feature Access, API
// keys). Their keys stop working while it does, and are kept: given the
// feature back, they work again.
func keysWithheld(owner string) bool {
	if !PersonalFeature.APIKeys.AllowedFor(owner) {
		Debug("[account] a key of %s refused: API keys are not turned on for them", owner)
		return true
	}
	return false
}

// rehashAccountTokens moves every row still keyed by its raw secret onto the
// hashed key, so the plaintext does not wait for the key's next use to leave
// the store. Idempotent; returns how many rows moved.
func rehashAccountTokens() int {
	if RootDB == nil {
		return 0
	}
	n := 0
	for _, key := range RootDB.Keys(accountTokenTable) {
		if strings.HasPrefix(key, accountTokenHashPrefix) {
			continue
		}
		if _, _, ok := loadAccountToken(key); ok {
			n++
		}
	}
	return n
}

// StoreRef is where a just-minted key is stored: an opaque reference that
// finds its record without its secret, for something that must name the key
// after the secret is gone (an OAuth sign-in's code and tokens,
// core/oauthsrv). Only a key still holding its whole secret has one, which is
// a key from MintAccountToken*, never one read back from the store; "" else.
func (t AccountToken) StoreRef() string {
	if !strings.HasPrefix(t.Token, "ght_") || t.Token == maskAccountToken(t.Token) || strings.Contains(t.Token, "...") {
		return ""
	}
	return accountTokenKey(t.Token)
}

// storeAccountToken writes a freshly minted key under its hash, with only the
// masked hint in the record.
func storeAccountToken(t AccountToken) {
	if RootDB == nil {
		return
	}
	rec := t
	rec.Token = maskAccountToken(t.Token)
	RootDB.Set(accountTokenTable, accountTokenKey(t.Token), rec)
}

func init() { RegisterAPIKeyValidator(lookupAccountTokenOwner) }

func acctRandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// MintAccountToken creates and stores a personal token for owner and returns it
// WITH the secret populated (the only time the caller sees it).
func MintAccountToken(owner, name string) AccountToken {
	t := AccountToken{
		ID:      acctRandHex(6),
		Name:    strings.TrimSpace(name),
		Owner:   owner,
		Token:   "ght_" + acctRandHex(24),
		Created: time.Now().UTC().Format(time.RFC3339),
	}
	storeAccountToken(t)
	return t
}

// MintAccountTokenScoped is MintAccountToken with an explicit scope. New keys
// go through here so they are deny-by-default from birth; pass an empty (non-
// nil) TokenScope for "reaches nothing yet", to be filled in by the editor.
// The key lives as long as the admin's key lifetime allows.
func MintAccountTokenScoped(owner, name string, scope *TokenScope) AccountToken {
	if scope != nil {
		scope.AgentsBindMCP = true
	}
	return MintAccountTokenExpiring(owner, name, scope, AccountKeyLifetime())
}

// mcpFeature is the MCP endpoint's feature key (apps/mcpserver MCPFeatureKey).
const mcpFeature = "mcp"

// bindAgentsToMCP migrates a key scoped before its agent targets bound MCP:
// it lists the agents the key reaches over MCP now, then marks it, so the
// switch to an allow-list takes nothing away. Only a key that may use MCP
// gains targets. Reports whether it changed t; a deployment whose agents
// are not loaded yet leaves it for the next look.
func bindAgentsToMCP(t *AccountToken) bool {
	if t == nil || t.Scope == nil || t.Scope.AgentsBindMCP {
		return false
	}
	// A key that also opens the Model API is left as it is. Its targets are
	// that door's allow-list too, so listing every agent it reached over MCP
	// on it also opened those agents over /v1. Unmarked, it keeps reaching
	// over MCP what it always did; editing it makes it one kind, and binds it.
	if containsFold(t.Scope.Features, mcpFeature) && containsFold(t.Scope.Features, OutsideAudienceDoor) {
		return false
	}
	if containsFold(t.Scope.Features, mcpFeature) {
		if ListExternalReachableAgentsFn == nil {
			return false
		}
		// What it reached then: the agents it listed, and the ones with the
		// retired "Reachable over MCP" switch on.
		legacy := legacySwitchGrant(t.Owner)
		reached := func(c string) bool { return t.ExplicitTarget(c) || legacy(c) }
		for _, a := range ListExternalReachableAgentsFn(nil, t.Owner, reached) {
			if target := "agent:" + a.ID; !containsFold(t.Scope.Targets, target) {
				t.Scope.Targets = append(t.Scope.Targets, target)
			}
		}
	}
	t.Scope.AgentsBindMCP = true
	return true
}

const tuneAccountKeyLifetime = "tune_account_key_lifetime"

func init() {
	RegisterTunable(TunableSpec{
		Key: tuneAccountKeyLifetime, Category: "Sign-in & security",
		Label:  "Longest API key lifetime",
		Help:   "The longest a person may choose for a personal API key. 0 means they may also choose keys that never expire.",
		Detail: "People create API keys on their Account page to connect outside clients, and choose how long each one lasts, up to this many days. Afterwards they may shorten a key but never extend it: more time means a new key. A key an MCP client gets by signing in is the exception: its days count from the client's last use, so a client in use keeps working and one left unused that long ends. A key that already exists with no deadline, or a later one, gets this many days counted from the first time it is seen after the setting changes, so nothing stops working at once. Lowering it shortens existing keys the same way; raising it does not lengthen them.",
		Kind:   KindDays, Default: 90, Min: 0, Max: 3650,
	})
}

// AccountKeyLifetime is the longest a personal API key may live: the admin's
// setting. Zero means no limit.
func AccountKeyLifetime() time.Duration { return TuneDuration(tuneAccountKeyLifetime) }

// withinKeyLifetime brings t's deadline within the admin's key lifetime,
// counted from now: a key with no deadline, or one later than the lifetime
// allows, gets now + lifetime. Reports whether it changed t.
func withinKeyLifetime(t *AccountToken) bool {
	life := AccountKeyLifetime()
	if t == nil || life <= 0 {
		return false
	}
	latest := time.Now().UTC().Add(life)
	if exp := strings.TrimSpace(t.Expires); exp != "" {
		if deadline, err := time.Parse(time.RFC3339, exp); err != nil || !deadline.After(latest) {
			return false // a bad date already reads as expired
		}
	}
	t.Expires = latest.Format(time.RFC3339)
	return true
}

// MintAccountTokenExpiring mints a key that stops working after ttl, within
// the admin's longest lifetime: a ttl of zero or less asks for no deadline,
// which is granted only while that lifetime is unlimited, and a ttl past it is
// cut to it.
func MintAccountTokenExpiring(owner, name string, scope *TokenScope, ttl time.Duration) AccountToken {
	t := MintAccountToken(owner, name)
	if scope != nil {
		t.Scope = scope
	}
	if life := AccountKeyLifetime(); life > 0 && (ttl <= 0 || ttl > life) {
		ttl = life
	}
	if ttl > 0 {
		t.Expires = time.Now().UTC().Add(ttl).Format(time.RFC3339)
	}
	storeAccountToken(t)
	return t
}

// Shorten brings the stored key t names (its Owner and ID, as listed by
// ListAccountTokens) to end at until. Only ever closer: a key's owner chose
// its life within the admin's longest, and letting them push it out again
// would let one secret live for ever a step at a time. More time is a new
// key; ending it now is a revoke. A method, not a function: core is at its
// export ceiling.
func (k AccountToken) Shorten(until time.Time) error {
	owner, id := k.Owner, k.ID
	if RootDB == nil {
		return errors.New("no key store")
	}
	if !until.After(time.Now()) {
		return errors.New("that is not in the future: revoke the key to end it now")
	}
	for _, secret := range RootDB.Keys(accountTokenTable) {
		var t AccountToken
		if !RootDB.Get(accountTokenTable, secret, &t) || t.Owner != owner || t.ID != id {
			continue
		}
		if exp := strings.TrimSpace(t.Expires); exp != "" {
			if deadline, err := time.Parse(time.RFC3339, exp); err == nil && !until.Before(deadline) {
				return errors.New("a key's life can be shortened, not extended: make a new key for more time")
			}
		}
		t.Expires = until.UTC().Format(time.RFC3339)
		t.RenewDays = 0 // a chosen end stays put: the client no longer renews it
		RootDB.Set(accountTokenTable, secret, t)
		return nil
	}
	return errors.New("key not found")
}

// KeepAlive makes the stored key k names renew while used: each Renew moves
// its deadline to days from then (RenewDays). For the key an MCP client's
// sign-in makes; a key with no deadline has nothing to renew and is left
// as it is. A method, not a function: core is at its export ceiling.
func (k AccountToken) KeepAlive(days int) error {
	if RootDB == nil {
		return errors.New("no key store")
	}
	if days <= 0 {
		return errors.New("a key renews by a number of days")
	}
	for _, secret := range RootDB.Keys(accountTokenTable) {
		var t AccountToken
		if !RootDB.Get(accountTokenTable, secret, &t) || t.Owner != k.Owner || t.ID != k.ID {
			continue
		}
		if strings.TrimSpace(t.Expires) == "" {
			return nil
		}
		t.RenewDays = days
		RootDB.Set(accountTokenTable, secret, t)
		return nil
	}
	return errors.New("key not found")
}

// Renew is a use of the stored key k names by the client that keeps it alive:
// a key with RenewDays gets its deadline moved to that many days from now,
// within the admin's longest lifetime, never closer than it was. Returns the
// deadline that now applies (zero for a key that never ends) and whether the
// key is there and alive; a key past its deadline is not brought back.
func (k AccountToken) Renew() (time.Time, bool) {
	if RootDB == nil {
		return time.Time{}, false
	}
	for _, secret := range RootDB.Keys(accountTokenTable) {
		var t AccountToken
		if !RootDB.Get(accountTokenTable, secret, &t) || t.Owner != k.Owner || t.ID != k.ID {
			continue
		}
		if t.Expired() {
			return time.Time{}, false
		}
		exp := strings.TrimSpace(t.Expires)
		if exp == "" {
			return time.Time{}, true
		}
		deadline, _ := time.Parse(time.RFC3339, exp) // Expired() refused a bad one
		if t.RenewDays <= 0 {
			return deadline, true
		}
		span := time.Duration(t.RenewDays) * 24 * time.Hour
		if life := AccountKeyLifetime(); life > 0 && span > life {
			span = life
		}
		if until := time.Now().UTC().Add(span).Truncate(time.Second); until.After(deadline) {
			deadline = until
			t.Expires = until.Format(time.RFC3339)
			RootDB.Set(accountTokenTable, secret, t)
		}
		return deadline, true
	}
	return time.Time{}, false
}

// SweepExpiredAccountTokens removes keys past their deadline and returns how
// many went, and brings the rest within the admin's key lifetime so the
// account page shows the deadline that applies. Expiry is enforced at lookup
// regardless (see lookupAccountTokenOwner); this just keeps the table and
// the account page free of rows that only mean "this stopped working a while
// ago".
func SweepExpiredAccountTokens() int {
	if RootDB == nil {
		return 0
	}
	rehashAccountTokens()
	n := 0
	for _, secret := range RootDB.Keys(accountTokenTable) {
		var t AccountToken
		if !RootDB.Get(accountTokenTable, secret, &t) {
			continue
		}
		if t.Expired() {
			RootDB.Unset(accountTokenTable, secret)
			noticeKeyExpired(t)
			n++
			continue
		}
		lived, bound := withinKeyLifetime(&t), bindAgentsToMCP(&t)
		warned := warnKeyDeadline(&t)
		if lived || bound || warned {
			RootDB.Set(accountTokenTable, secret, t)
		}
	}
	return n
}

// accountKeyWarnAhead is how long before its deadline a key's owner is told.
const accountKeyWarnAhead = 7 * 24 * time.Hour

func init() {
	// The sweep is what tells people: on the scheduler's half-hourly pass,
	// not only when someone opens their Account page, since the person who
	// most needs the warning is the one who never looks there.
	RegisterReconciler("account_key_expiry", func(context.Context) error {
		SweepExpiredAccountTokens()
		return nil
	})
}

// warnKeyDeadline tells t's owner, once per deadline, that the key stops
// working within accountKeyWarnAhead: a notice on their Notifications, and an
// email when their username is an address. A key pasted into a client used to
// just stop, and the first sign was the client failing. Reports whether it
// marked t (the caller stores it).
func warnKeyDeadline(t *AccountToken) bool {
	exp := strings.TrimSpace(t.Expires)
	if exp == "" || t.Warned == exp || t.Owner == "" || t.RenewDays > 0 {
		return false
	}
	deadline, err := time.Parse(time.RFC3339, exp)
	if err != nil || time.Until(deadline) > accountKeyWarnAhead || !time.Now().Before(deadline) {
		return false
	}
	name := chFirstNonEmpty(t.Name, "(unnamed)")
	when := deadline.In(UserLocation(t.Owner)).Format("Mon Jan 2, 3:04 PM")
	title := fmt.Sprintf("Your API key %q stops working soon", name)
	body := fmt.Sprintf("It stops working on %s, and any client using it will be refused from then. "+
		"To keep the client connected, use Replace on the key on your Account page: it makes a new key with the same access, and you put the new secret into the client.", when)
	recordKeyNotice(t.Owner, title, body)
	t.Warned = exp
	return true
}

// noticeKeyExpired tells t's owner that the key reached its deadline and was
// removed, so a client that has started failing has an explanation waiting.
func noticeKeyExpired(t AccountToken) {
	if t.Owner == "" {
		return
	}
	name := chFirstNonEmpty(t.Name, "(unnamed)")
	title := fmt.Sprintf("Your API key %q stopped working", name)
	body := "It reached its deadline and was removed, so a client still using it is refused. Make a new key on your Account page and put its secret into the client."
	if days := t.RenewDays; days > 0 {
		if life := int(AccountKeyLifetime() / (24 * time.Hour)); life > 0 && days > life {
			days = life
		}
		body = fmt.Sprintf("Its client went %d days without using it, so it ended. Nothing to do now: the next time you use that client, it asks you to sign in to gohort again.", days)
	}
	recordKeyNotice(t.Owner, title, body)
}

// recordKeyNotice files a key notice for owner and, the first time it is
// said, emails it when their username is an address.
func recordKeyNotice(owner, title, body string) {
	if RootDB == nil {
		return
	}
	_, first := notices.Record(RootDB, notices.Notice{
		Owner: owner, Kind: notices.KindReport, Title: title, Body: body, Link: "/account",
	})
	if first {
		NotifyUser(owner, title, body+"\n\n"+DashboardURL()+"/account")
	}
}

// SetAccountTokenScope replaces the scope on one of owner's tokens (by ID).
// Owner-scoped so a user can never rescope another user's key. A nil scope is
// rejected — clearing back to legacy-unrestricted is not an editor action, only
// the pre-scoping grandfather produces it. Returns true when a token matched.
func SetAccountTokenScope(owner, id string, scope *TokenScope) bool {
	if RootDB == nil || scope == nil {
		return false
	}
	for _, secret := range RootDB.Keys(accountTokenTable) {
		var t AccountToken
		if RootDB.Get(accountTokenTable, secret, &t) && t.Owner == owner && t.ID == id {
			// Saved from the editor, whose agent list is the key's whole
			// reach on every surface.
			scope.AgentsBindMCP = true
			t.Scope = scope
			RootDB.Set(accountTokenTable, secret, t)
			return true
		}
	}
	return false
}

// AccountTokenFromRequest resolves a request's API key to its full token record
// (scope included), for surfaces that must enforce per-key scope rather than
// only resolve the owner. Returns the raw record — do NOT echo t.Token, it is
// the live secret. nil when no valid account token is presented.
func AccountTokenFromRequest(r *http.Request) *AccountToken {
	return accountTokenBySecret(rawAPIKey(r))
}

// accountTokenBySecret is AccountTokenFromRequest for a secret already read
// off the wire (the desktop client-key header is not X-API-Key).
func accountTokenBySecret(secret string) *AccountToken {
	t, key, ok := loadAccountToken(secret)
	if ok && t.Owner != "" && !t.Expired() {
		if bindAgentsToMCP(&t) {
			RootDB.Set(accountTokenTable, key, t)
		}
		return &t
	}
	return nil
}

// ExplicitTarget reports whether this key's scope names the canonical target
// EXPLICITLY. Unlike AllowsTarget it is false for a nil-scope legacy key —
// used where a deliberate per-key grant is itself the CONSENT (e.g. making a
// not-otherwise-exposed agent reachable through this key), which a
// grandfathered wildcard must not imply.
func (t *AccountToken) ExplicitTarget(canonical string) bool {
	if t == nil || t.Scope == nil {
		return false
	}
	return containsFold(t.Scope.Targets, canonical)
}

// AgentGrant is the callback the external resolvers take for this key
// (ResolveExternalAgentFn, ListExternalReachableAgentsFn): which agents it
// grants. A key reaches the agents it lists. A key from before scoping
// lists none, and reaches what the retired "Reachable over MCP" switch
// says instead (legacySwitchGrant), until the key lifetime has retired
// every such key (by about 2027-01-14 at the default). Nil for no key,
// which grants nothing.
func (t *AccountToken) AgentGrant() func(canonical string) bool {
	if t == nil {
		return nil
	}
	if t.Scope == nil {
		return legacySwitchGrant(t.Owner)
	}
	return t.ExplicitTarget
}

// legacySwitchGrant reads the retired "Reachable over MCP" switch, stored on
// the agent record and set by nothing any more (MCPAgentExposed). Read for a
// key from before scoping, and by bindAgentsToMCP, and by nothing else.
func legacySwitchGrant(owner string) func(canonical string) bool {
	return func(canonical string) bool {
		id, ok := strings.CutPrefix(canonical, "agent:")
		return ok && id != "" && MCPAgentExposed(owner, id)
	}
}

// ListAccountTokens returns owner's tokens (secret masked, never the real value),
// newest first.
func ListAccountTokens(owner string) []AccountToken {
	var out []AccountToken
	if RootDB == nil {
		return out
	}
	for _, secret := range RootDB.Keys(accountTokenTable) {
		var t AccountToken
		if RootDB.Get(accountTokenTable, secret, &t) && t.Owner == owner {
			// A hashed row already carries its masked hint; a legacy row is
			// keyed by the raw secret and its record holds that secret too.
			if !strings.HasPrefix(secret, accountTokenHashPrefix) {
				t.Token = maskAccountToken(secret)
			}
			out = append(out, t)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Created > out[j].Created })
	return out
}

// RevokeAccountToken deletes one of owner's tokens by ID. Returns true if removed.
// Scoped to owner so a user can never revoke another user's token.
func RevokeAccountToken(owner, id string) bool {
	if RootDB == nil {
		return false
	}
	for _, secret := range RootDB.Keys(accountTokenTable) {
		var t AccountToken
		if RootDB.Get(accountTokenTable, secret, &t) && t.Owner == owner && t.ID == id {
			RootDB.Unset(accountTokenTable, secret)
			return true
		}
	}
	return false
}

// lookupAccountTokenOwner is the X-API-Key validator: a secret → owner resolver
// registered alongside the bridge-key and desktop-key validators. Read-only (no
// LastSeen write) so it stays a cheap O(1) Get on every authenticated request.
func lookupAccountTokenOwner(secret string) (string, bool) {
	t, key, ok := loadAccountToken(secret)
	if !ok || t.Owner == "" {
		return "", false
	}
	// Written once, when the key is first seen under the current lifetime:
	// after that its deadline is already within it.
	lived, bound := withinKeyLifetime(&t), bindAgentsToMCP(&t)
	if lived || bound {
		RootDB.Set(accountTokenTable, key, t)
	}
	if t.Expired() {
		// Removed on sight rather than left to a sweep: a sweep that has not
		// run yet must never be the difference between a credential being
		// valid and not. Same rule peerKeyFromAccessToken applies.
		RootDB.Unset(accountTokenTable, key)
		noticeKeyExpired(t)
		Log("[account] key %q (%s) expired at %s: removed", t.Name, t.ID, t.Expires)
		return "", false
	}
	touchAccountToken(key, t)
	return t.Owner, true
}

// touchAccountToken records that a key was used, at most once an hour.
//
// The comment here used to explain that this function deliberately did not
// exist, to keep authentication a single Get. That reasoning held for the
// read; what it missed is that a key nobody can tell is unused is a key nobody
// ever revokes, which is a worse cost than one write an hour.
func touchAccountToken(key string, t AccountToken) {
	now := time.Now().UTC()
	if t.LastSeen != "" {
		if seen, err := time.Parse(time.RFC3339, t.LastSeen); err == nil &&
			now.Sub(seen) < accountTokenTouchInterval {
			return
		}
	}
	t.LastSeen = now.Format(time.RFC3339)
	RootDB.Set(accountTokenTable, key, t)
}

// maskAccountToken renders a non-secret hint of a token for display.
func maskAccountToken(s string) string {
	if len(s) <= 12 {
		return "••••"
	}
	return s[:8] + "..." + s[len(s)-4:]
}
