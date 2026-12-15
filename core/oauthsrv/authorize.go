package oauthsrv

// The sign-in: /oauth/authorize checks what the client asked for, sends a
// person who is not signed in to sign in and back, and hands them to the
// consent page (apps/account), which mints the key with what they chose and
// calls Approve. Approve issues the code the client exchanges at the token
// endpoint.
//
// Until the client and its redirect address are known good, a mistake is
// shown here and never redirected: sending an error to an address nobody
// checked is how an authorization server becomes an open redirect. After
// that, mistakes go back to the client as the protocol says.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"html"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

const (
	// ConsentPath is the consent page (apps/account).
	ConsentPath = "/account/client-signin"

	codesTable = "oauth_codes"
	// pendingTTL is how long a person has to approve or deny.
	pendingTTL = 10 * time.Minute
	// codeTTL is how long a code waits to be exchanged.
	codeTTL = 60 * time.Second
	// maxPending bounds the sign-ins waiting at once, everyone's together.
	maxPending = 1000
	// maxPendingEach bounds one person's: one account starting sign-ins on a
	// client of its own filled the whole table, and everyone's sign-ins were
	// refused until they lapsed.
	maxPendingEach = 50
)

// Request is one sign-in waiting on its person's answer.
type Request struct {
	ID         string
	User       string
	ClientID   string
	ClientName string // the client's own claim
	// DescribedAt is the host that published the client's description, for
	// a client named by a metadata document: unlike its name, a fact.
	DescribedAt string
	RedirectURI string
	Challenge   string // PKCE S256
	State       string
	Resource    string // the resource URL the token will be good for
	// AppSlug is the app when the resource is one app's MCP address; the
	// consent then grants that app alone.
	AppSlug string
	Expires time.Time
}

// RedirectHost is where the code goes, the part of the request the person
// can rely on.
func (q Request) RedirectHost() string {
	if u, err := url.Parse(q.RedirectURI); err == nil {
		return u.Host
	}
	return q.RedirectURI
}

// ToThisComputer reports a redirect to a program on the person's own
// machine.
func (q Request) ToThisComputer() bool {
	u, err := url.Parse(q.RedirectURI)
	return err == nil && loopback(u.Hostname())
}

// code is an issued code, kept by a hash of itself.
type code struct {
	KeyRef      string // the minted key's store reference
	KeyID       string
	Owner       string
	ClientID    string
	RedirectURI string
	Challenge   string
	Resource    string
	Expires     time.Time
}

var (
	pendingMu sync.Mutex
	pending   = map[string]Request{}
)

func init() {
	RegisterRootRoute(Prefix+"authorize", Authorize)
}

// Authorize serves /oauth/authorize: it starts a sign-in.
func Authorize(w http.ResponseWriter, r *http.Request) {
	if !Enabled() {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	c, err := clientFor(r, q.Get("client_id"))
	if err != nil {
		stopPage(w, http.StatusBadRequest, "gohort stopped this sign-in: "+err.Error()+".")
		return
	}
	redirect, ok := matchRedirect(c.RedirectURIs, q.Get("redirect_uri"))
	if !ok {
		Log("[oauth] client %s asked to send a code to an address it did not register: %q", c.ID, clip(q.Get("redirect_uri"), 200))
		stopPage(w, http.StatusBadRequest, "This sign-in asks to send you somewhere its client did not register, so gohort stopped it.")
		return
	}
	state := q.Get("state")
	back := func(errCode, desc string) {
		http.Redirect(w, r, withParams(redirect, map[string]string{"error": errCode, "error_description": desc, "state": state, "iss": Issuer()}), http.StatusFound)
	}
	if q.Get("response_type") != "code" {
		back("unsupported_response_type", "only the code response type is offered")
		return
	}
	challenge := q.Get("code_challenge")
	if q.Get("code_challenge_method") != "S256" || !validChallenge(challenge) {
		back("invalid_request", "a PKCE code_challenge with method S256 is required")
		return
	}
	resource, slug, ok := resolveResource(q.Get("resource"))
	if !ok {
		back("invalid_target", "the resource is not an MCP address of this server")
		return
	}
	if db := AuthDB(); db == nil || !AuthHasUsers(db) {
		stopPage(w, http.StatusForbidden, "This gohort has no accounts to sign in with.")
		return
	}
	user := AuthCurrentUser(r)
	if user == "" {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return
	}
	if !FeatureAllowedForUser(RootDB, "mcp", user) {
		Log("[oauth] %s signing in %s refused: MCP is not enabled for them", user, c.ID)
		back("access_denied", "an administrator has not enabled MCP for this account")
		return
	}
	req := Request{ID: randHex(16), User: user, ClientID: c.ID, ClientName: c.Name, DescribedAt: describedAt(c.ID), RedirectURI: redirect,
		Challenge: challenge, State: state, Resource: resource, AppSlug: slug, Expires: time.Now().Add(pendingTTL)}
	if !hold(req) {
		stopPage(w, http.StatusServiceUnavailable, "Too many sign-ins are waiting right now. Try again in a few minutes.")
		return
	}
	http.Redirect(w, r, ConsentPath+"?req="+req.ID, http.StatusFound)
}

// Pending is the sign-in id names, while it waits and only for its person.
func Pending(id, user string) (Request, bool) {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	q, ok := pending[id]
	if !ok || q.User != user || time.Now().After(q.Expires) {
		return Request{}, false
	}
	return q, true
}

// errGone is a sign-in that has ended, expired or is someone else's.
var errGone = errors.New("this sign-in has ended or expired: start it again from your client")

// Approve ends the sign-in with the key its person minted for it: it issues
// the code and returns where to send the browser.
func Approve(id, user string, key AccountToken) (string, error) {
	q, ok := take(id, user)
	if !ok {
		return "", errGone
	}
	ref := key.StoreRef()
	if ref == "" || key.Owner != user || RootDB == nil {
		return "", errors.New("the key for this sign-in could not be made")
	}
	secret := randHex(32)
	RootDB.Set(codesTable, codeKey(secret), code{KeyRef: ref, KeyID: key.ID, Owner: user, ClientID: q.ClientID,
		RedirectURI: q.RedirectURI, Challenge: q.Challenge, Resource: q.Resource, Expires: time.Now().Add(codeTTL)})
	touchClient(q.ClientID, true)
	Log("[oauth] %s approved %q (%s) for %s: key %s", user, q.ClientName, q.ClientID, q.Resource, key.ID)
	return withParams(q.RedirectURI, map[string]string{"code": secret, "state": q.State, "iss": Issuer()}), nil
}

// Deny ends the sign-in refused, and returns where to send the browser.
func Deny(id, user string) (string, error) {
	q, ok := take(id, user)
	if !ok {
		return "", errGone
	}
	Log("[oauth] %s denied %q (%s)", user, q.ClientName, q.ClientID)
	return withParams(q.RedirectURI, map[string]string{"error": "access_denied", "error_description": "the person declined", "state": q.State, "iss": Issuer()}), nil
}

// hold keeps a sign-in for its person's answer, making room by dropping
// expired ones; false when it is full of live ones.
func hold(q Request) bool {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	now := time.Now()
	mine := 0
	for _, p := range pending {
		if p.User == q.User && now.Before(p.Expires) {
			mine++
		}
	}
	if mine >= maxPendingEach {
		return false
	}
	if len(pending) >= maxPending {
		for id, p := range pending {
			if now.After(p.Expires) {
				delete(pending, id)
			}
		}
		if len(pending) >= maxPending {
			return false
		}
	}
	pending[q.ID] = q
	return true
}

// take ends the sign-in id names, for its person only.
func take(id, user string) (Request, bool) {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	q, ok := pending[id]
	if !ok || q.User != user {
		return Request{}, false
	}
	delete(pending, id)
	if time.Now().After(q.Expires) {
		return Request{}, false
	}
	return q, true
}

// matchRedirect is the registered address raw names. An empty one means the
// only one registered. A loopback address matches on any port (RFC 8252
// 7.3): a program on the person's machine takes whatever port is free.
func matchRedirect(registered []string, raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if len(registered) == 1 {
			return registered[0], true
		}
		return "", false
	}
	for _, reg := range registered {
		if raw == reg {
			return raw, true
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || !loopback(u.Hostname()) {
		return "", false
	}
	for _, reg := range registered {
		v, err := url.Parse(reg)
		if err == nil && v.Scheme == "http" && v.Hostname() == u.Hostname() && v.Path == u.Path && v.RawQuery == u.RawQuery {
			return raw, true
		}
	}
	return "", false
}

// validChallenge is a PKCE S256 challenge: 43 base64url characters (a
// SHA-256 hash), within RFC 7636's 43 to 128.
func validChallenge(s string) bool {
	if len(s) < 43 || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' || r == '~') {
			return false
		}
	}
	return true
}

// resolveResource is the resource a sign-in is for, and its app when it is
// one app's address. None given means the whole MCP server.
func resolveResource(raw string) (resource, slug string, ok bool) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return ResourceURL("/mcp"), "", true
	}
	iss := Issuer()
	rest, found := strings.CutPrefix(raw, iss+"/")
	if !found {
		return "", "", false
	}
	if _, ok := resourceName(rest); !ok {
		return "", "", false
	}
	slug, _ = strings.CutPrefix(rest, "mcp/app/")
	if slug == rest {
		slug = ""
	}
	return ResourceURL(rest), slug, true
}

// withParams is u with params added to its query, empty values left out.
func withParams(u string, params map[string]string) string {
	p, err := url.Parse(u)
	if err != nil {
		return u
	}
	q := p.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	p.RawQuery = q.Encode()
	return p.String()
}

// codeKey is the store key for a code: a hash, so the store holds no code
// that could be exchanged.
func codeKey(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// stopPage is a sign-in stopped here, said to the person.
func stopPage(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Sign-in stopped</title></head>` +
		`<body style="font-family:system-ui,sans-serif;max-width:32rem;margin:3rem auto;padding:0 1rem;line-height:1.5"><h1 style="font-size:1.2rem">Sign-in stopped</h1><p>` +
		html.EscapeString(msg) + `</p><p><a href="/">Go to gohort</a></p></body></html>`))
}

// sweepCodes forgets the codes nobody exchanged in time.
func sweepCodes(now time.Time) int {
	if RootDB == nil {
		return 0
	}
	n := 0
	for _, k := range RootDB.Keys(codesTable) {
		var c code
		if !RootDB.Get(codesTable, k, &c) || now.After(c.Expires) {
			RootDB.Unset(codesTable, k)
			n++
		}
	}
	return n
}

// describedAt is the host of a metadata-document client_id, "" for a
// registered client.
func describedAt(id string) string {
	if !isMetadataID(id) {
		return ""
	}
	if u, err := url.Parse(id); err == nil {
		return u.Host
	}
	return ""
}
