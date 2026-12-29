package oauthsrv

// The token endpoint: a code for an access token and a refresh token, and a
// refresh token for a new pair.
//
// The client never holds the key's own secret. It holds an access token good
// for an hour, which resolves to the key in core's key lookup
// (AccountTokenStandIn), and a refresh token that is replaced on every use,
// the shape peer keys use (core/peer_token.go). A refresh token used a second
// time means two holders, so the key is revoked and its owner told; within a
// short window after its use, though, it answers with the pair it already
// produced, since a client that lost the answer to its refresh sends the same
// token again and is not a thief. Used refresh tokens are kept until they
// would have expired, so a reuse is recognized rather than read as a typo.
//
// Everything stops with the key: revoked, expired or taken by a user profile,
// it resolves to nothing, and a refresh for it fails.

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notices"
)

const (
	accessTable  = "oauth_access_tokens"
	refreshTable = "oauth_refresh_tokens"

	accessTTL = time.Hour
	// refreshTTL is how long a refresh token lasts unused when its key never
	// ends. Otherwise a refresh token lasts as long as its key: each refresh
	// renews the key (AccountToken.Renew) and the new token with it, so a
	// client in use keeps going and one unused for the key's span stops.
	refreshTTL = 30 * 24 * time.Hour
	// refreshGrace is how long a used refresh token answers with the pair it
	// produced (peerRefreshGrace).
	refreshGrace = 30 * time.Second

	accessPrefix  = "gat_"
	refreshPrefix = "grt_"
)

// grant is what an access or refresh token stands for.
type grant struct {
	KeyRef   string
	KeyID    string
	Owner    string
	ClientID string
	Resource string
	Family   string // one sign-in's chain of tokens
	Expires  time.Time
}

// refreshRecord is one refresh token, kept after its use to recognize reuse.
//
// The grant is a named field, not embedded: gob skips an embedded field of an
// unexported type, and the record would come back with nothing it stands for.
type refreshRecord struct {
	Grant grant
	Used  time.Time
	// Next is the pair its use produced, kept for refreshGrace only, to
	// answer a retry with; wiped by the sweep after that.
	Next *tokenAnswer
}

// tokenAnswer is the token endpoint's success.
type tokenAnswer struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
}

func init() {
	RegisterRootRoute(Prefix+"token", Token)
	AccountTokenStandIn = standIn
}

// standIn is the key an access token stands for, while it is live and the
// feature is on: switching sign-in off ends every token it issued.
func standIn(secret string) string {
	if !strings.HasPrefix(secret, accessPrefix) || RootDB == nil || !Enabled() {
		return ""
	}
	var g grant
	if !RootDB.Get(accessTable, tokenKey(secret), &g) || time.Now().After(g.Expires) {
		return ""
	}
	return g.KeyRef
}

// AccessResource is the resource the request's OAuth access token was issued
// for, and whether it carries one, so an MCP address refuses a token issued
// for another (a key is the key wherever it is shown; a token is not).
func AccessResource(r *http.Request) (string, bool) {
	// Read the way a key is read (core rawAPIKey): X-API-Key first, then the
	// Authorization header. Reading only the header let a token sent as
	// X-API-Key skip the check and still sign in.
	secret := strings.TrimSpace(r.Header.Get("X-API-Key"))
	if secret == "" {
		secret = bearer(r)
	}
	if !strings.HasPrefix(secret, accessPrefix) || RootDB == nil {
		return "", false
	}
	var g grant
	if !RootDB.Get(accessTable, tokenKey(secret), &g) {
		return "", true
	}
	return g.Resource, true
}

// Token serves POST /oauth/token.
func Token(w http.ResponseWriter, r *http.Request) {
	if corsPreflight(w, r, "POST, OPTIONS") {
		return
	}
	if !Enabled() {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "post to the token endpoint", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil || RootDB == nil {
		tokenError(w, http.StatusBadRequest, "invalid_request", "the request is not a form")
		return
	}
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		exchangeCode(w, r)
	case "refresh_token":
		refresh(w, r)
	default:
		tokenError(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code and refresh_token")
	}
}

// exchangeCode turns a code into the first pair: once, by the client it was
// issued to, at the address it was sent to, with the verifier for its PKCE
// challenge.
func exchangeCode(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	key := codeKey(f.Get("code"))
	var c code
	// Read and spent in one step (spendMu): two exchanges at once each read
	// the code before either took it out, and both got tokens.
	spendMu.Lock()
	found := f.Get("code") != "" && RootDB.Get(codesTable, key, &c)
	if found {
		RootDB.Unset(codesTable, key) // single use, whatever happens next
	}
	spendMu.Unlock()
	if !found {
		tokenError(w, http.StatusBadRequest, "invalid_grant", "the code is unknown or already used")
		return
	}
	switch {
	case time.Now().After(c.Expires):
		tokenError(w, http.StatusBadRequest, "invalid_grant", "the code has expired")
		return
	case f.Get("client_id") != c.ClientID:
		tokenError(w, http.StatusBadRequest, "invalid_grant", "the code was issued to another client")
		return
	case f.Get("redirect_uri") != c.RedirectURI:
		tokenError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri does not match the sign-in")
		return
	case !pkceMatches(f.Get("code_verifier"), c.Challenge):
		Log("[oauth] code for %s refused: the PKCE verifier does not match (client %s)", c.Owner, c.ClientID)
		tokenError(w, http.StatusBadRequest, "invalid_grant", "the code_verifier does not match")
		return
	case !sameResource(f.Get("resource"), c.Resource):
		tokenError(w, http.StatusBadRequest, "invalid_target", "the resource is not the one signed in for")
		return
	}
	ends, alive := AccountToken{Owner: c.Owner, ID: c.KeyID}.Renew()
	if !alive {
		tokenError(w, http.StatusBadRequest, "invalid_grant", "the key for this sign-in is gone")
		return
	}
	g := grant{KeyRef: c.KeyRef, KeyID: c.KeyID, Owner: c.Owner, ClientID: c.ClientID, Resource: c.Resource, Family: randHex(12)}
	ans := issue(g, ends)
	touchClient(c.ClientID, false)
	Log("[oauth] %s's client %s signed in: tokens for key %s", c.Owner, c.ClientID, c.KeyID)
	writeTokens(w, ans)
}

// spendMu makes reading a code or refresh token and spending it one step.
var spendMu sync.Mutex

// refresh replaces a refresh token with a new pair.
func refresh(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	secret := f.Get("refresh_token")
	key := tokenKey(secret)
	// Read, checked and marked used in one step (spendMu): two refreshes at
	// once each read it unused, and both got a fresh pair.
	spendMu.Lock()
	defer spendMu.Unlock()
	var rec refreshRecord
	if !strings.HasPrefix(secret, refreshPrefix) || !RootDB.Get(refreshTable, key, &rec) {
		tokenError(w, http.StatusBadRequest, "invalid_grant", "the refresh token is unknown")
		return
	}
	if f.Get("client_id") != rec.Grant.ClientID {
		tokenError(w, http.StatusBadRequest, "invalid_grant", "the refresh token was issued to another client")
		return
	}
	now := time.Now()
	if !rec.Used.IsZero() {
		if now.Sub(rec.Used) <= refreshGrace && rec.Next != nil {
			writeTokens(w, *rec.Next)
			return
		}
		reused(rec)
		tokenError(w, http.StatusBadRequest, "invalid_grant", "the refresh token was already used")
		return
	}
	if now.After(rec.Grant.Expires) {
		tokenError(w, http.StatusBadRequest, "invalid_grant", "the refresh token has expired: sign in again")
		return
	}
	if !sameResource(f.Get("resource"), rec.Grant.Resource) {
		tokenError(w, http.StatusBadRequest, "invalid_target", "the resource is not the one signed in for")
		return
	}
	// A refresh is the client in use: the key renews (when it is one that
	// does), and the new refresh token lasts as long as the key now does.
	ends, alive := AccountToken{Owner: rec.Grant.Owner, ID: rec.Grant.KeyID}.Renew()
	if !alive {
		dropFamily(rec.Grant.Family)
		tokenError(w, http.StatusBadRequest, "invalid_grant", "the key for this sign-in is gone: sign in again")
		return
	}
	ans := issue(rec.Grant, ends)
	rec.Used, rec.Next = now, &ans
	RootDB.Set(refreshTable, key, rec)
	touchClient(rec.Grant.ClientID, false)
	writeTokens(w, ans)
}

// reused is a refresh token presented again after its grace: two holders, so
// the key goes, its tokens with it, and its owner is told.
func reused(rec refreshRecord) {
	g := rec.Grant
	RevokeAccountToken(g.Owner, g.KeyID)
	dropFamily(g.Family)
	Log("[oauth] a used refresh token for %s's key %s came back: key revoked (client %s)", g.Owner, g.KeyID, g.ClientID)
	title := "An MCP sign-in was revoked"
	body := "A token an MCP client was given when you signed it in was used twice, which means something other than that client had a copy. gohort revoked the key it was for. If the client was yours, sign it in again; if not, nothing further is needed."
	if _, first := notices.Record(RootDB, notices.Notice{Owner: g.Owner, Kind: notices.KindReport, Title: title, Body: body, Link: "/account"}); first {
		NotifyUser(g.Owner, title, body)
	}
}

// issue mints a pair for g, in its family. keyEnds is when its key ends
// (zero for never): the refresh token lasts until then, and refreshTTL
// for a key that never ends.
func issue(g grant, keyEnds time.Time) tokenAnswer {
	now := time.Now()
	access, refresh := accessPrefix+randHex(32), refreshPrefix+randHex(32)
	a := g
	a.Expires = now.Add(accessTTL)
	RootDB.Set(accessTable, tokenKey(access), a)
	rg := g
	rg.Expires = now.Add(refreshTTL)
	if !keyEnds.IsZero() {
		rg.Expires = keyEnds
	}
	RootDB.Set(refreshTable, tokenKey(refresh), refreshRecord{Grant: rg})
	return tokenAnswer{AccessToken: access, TokenType: "Bearer", ExpiresIn: int(accessTTL / time.Second), RefreshToken: refresh}
}

// dropFamily ends every token of one sign-in.
func dropFamily(family string) {
	if family == "" {
		return
	}
	for _, k := range RootDB.Keys(accessTable) {
		var g grant
		if RootDB.Get(accessTable, k, &g) && g.Family == family {
			RootDB.Unset(accessTable, k)
		}
	}
	for _, k := range RootDB.Keys(refreshTable) {
		var rec refreshRecord
		if RootDB.Get(refreshTable, k, &rec) && rec.Grant.Family == family {
			RootDB.Unset(refreshTable, k)
		}
	}
}

// keyAlive reports whether owner still has the key: not revoked, not expired.
func keyAlive(owner, id string) bool {
	return slices.ContainsFunc(ListAccountTokens(owner), func(t AccountToken) bool { return t.ID == id && !t.Expired() })
}

// sweepTokens forgets access tokens past their hour, refresh tokens past
// their life, and the pair a used refresh token holds once its grace is over.
func sweepTokens(now time.Time) int {
	if RootDB == nil {
		return 0
	}
	n := 0
	for _, k := range RootDB.Keys(accessTable) {
		var g grant
		if !RootDB.Get(accessTable, k, &g) || now.After(g.Expires) {
			RootDB.Unset(accessTable, k)
			n++
		}
	}
	for _, k := range RootDB.Keys(refreshTable) {
		var rec refreshRecord
		switch {
		case !RootDB.Get(refreshTable, k, &rec) || now.After(rec.Grant.Expires):
			RootDB.Unset(refreshTable, k)
			n++
		case rec.Next != nil && now.Sub(rec.Used) > refreshGrace:
			rec.Next = nil
			RootDB.Set(refreshTable, k, rec)
		}
	}
	return n
}

// pkceMatches checks a verifier against its S256 challenge.
func pkceMatches(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 || !validChallenge(verifier) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	// In constant time, so how long a wrong verifier takes to refuse says
	// nothing about how much of it was right (a security scan, 2026-12-29).
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

// sameResource is whether a token request names the resource signed in for;
// naming none is allowed.
func sameResource(asked, granted string) bool {
	asked = strings.TrimRight(strings.TrimSpace(asked), "/")
	return asked == "" || asked == granted
}

// tokenKey is the store key for a token: its hash.
func tokenKey(secret string) string { return codeKey(secret) }

// bearer is the request's Authorization: Bearer secret.
func bearer(r *http.Request) string {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func writeTokens(w http.ResponseWriter, ans tokenAnswer) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	_ = json.NewEncoder(w).Encode(ans)
}

func tokenError(w http.ResponseWriter, status int, code, desc string) {
	registerError(w, status, code, desc)
}
