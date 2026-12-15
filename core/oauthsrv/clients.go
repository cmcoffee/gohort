package oauthsrv

// Clients that register themselves (dynamic client registration, RFC 7591).
//
// Anyone who can reach the deployment can register, so registration is the
// abuse surface and is held small: public clients only (no secret is ever
// issued; PKCE stands in for one), redirect addresses that are https or on
// the person's own machine, a few registrations an hour from one address, a
// ceiling on how many are kept, and a sweep that forgets a client nobody
// approved within a day or used within a month. A registration grants
// nothing: a key comes only from a person signing in and approving.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	. "github.com/cmcoffee/gohort/core"
)

const (
	clientsTable = "oauth_clients"

	// maxClients is how many registrations are kept at once.
	maxClients = 1000
	// unconsentedTTL is how long a client nobody has approved is kept.
	unconsentedTTL = 24 * time.Hour
	// idleTTL is how long a client is kept after its last use.
	idleTTL = 30 * 24 * time.Hour

	maxRedirects    = 10
	maxRedirectLen  = 2000
	maxClientName   = 100
	maxRegisterBody = 16 << 10
)

// registrations bounds how often one address may register: one network, for
// IPv6 (sourceGroup).
var registrations = NewRateLimiter(20, time.Hour)

// sourceGroup is what a per-address limit counts: the address, or for IPv6
// its /64, which one machine is commonly handed whole. Counted per full
// address, a /64 was 2^64 separate counts, and fifty of them filled the
// table of registrations for a day.
func sourceGroup(addr string) string {
	ip := net.ParseIP(strings.Trim(strings.TrimSpace(addr), "[]"))
	if ip == nil || ip.To4() != nil {
		return addr
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// client is one registration. Its name is the client's own claim, shown as
// such; what it is held to is its redirect addresses.
type client struct {
	ID           string
	Name         string
	RedirectURIs []string
	From         string // the address it registered from
	Created      time.Time
	Consented    time.Time // last time a person approved it; zero for never
	LastUsed     time.Time
}

func init() {
	RegisterPublicPath(Prefix)
	RegisterRootRoute(Prefix+"register", Register)
	RegisterReconciler("oauth_sweep", func(context.Context) error {
		sweepClients(time.Now())
		sweepCodes(time.Now())
		sweepTokens(time.Now())
		return nil
	})
}

// registerRequest is the part of a registration gohort reads.
type registerRequest struct {
	ClientName    string   `json:"client_name"`
	RedirectURIs  []string `json:"redirect_uris"`
	GrantTypes    []string `json:"grant_types"`
	ResponseTypes []string `json:"response_types"`
}

// Register serves POST /oauth/register: it registers a client. The answer
// says what was registered, which may be less than was asked: a client
// asking for a secret is registered as public, since gohort issues none.
func Register(w http.ResponseWriter, r *http.Request) {
	if corsPreflight(w, r, "POST, OPTIONS") {
		return
	}
	if !Enabled() {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "post a registration", http.StatusMethodNotAllowed)
		return
	}
	if RootDB == nil {
		registerError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "no store")
		return
	}
	from := RequestSource(r)
	if !registrations.Allow(sourceGroup(from)) {
		Log("[oauth] registration from %s refused: too many this hour", from)
		registerError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many registrations from this address; try again later")
		return
	}
	var req registerRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRegisterBody+1))
	if err != nil || len(body) > maxRegisterBody || json.Unmarshal(body, &req) != nil {
		registerError(w, http.StatusBadRequest, "invalid_client_metadata", "the registration is not a JSON object of a sensible size")
		return
	}
	uris, problem := checkRedirects(req.RedirectURIs)
	if problem != "" {
		registerError(w, http.StatusBadRequest, "invalid_redirect_uri", problem)
		return
	}
	if problem := checkGrants(req.GrantTypes, req.ResponseTypes); problem != "" {
		registerError(w, http.StatusBadRequest, "invalid_client_metadata", problem)
		return
	}
	if len(RootDB.Keys(clientsTable)) >= maxClients && sweepClients(time.Now()) == 0 && len(RootDB.Keys(clientsTable)) >= maxClients {
		Log("[oauth] registration from %s refused: %d clients already registered", from, maxClients)
		registerError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "this server is not taking registrations right now")
		return
	}
	now := time.Now().UTC()
	c := client{ID: "gc_" + randHex(16), Name: clientName(req.ClientName), RedirectURIs: uris, From: from, Created: now}
	RootDB.Set(clientsTable, c.ID, c)
	Log("[oauth] client %s registered as %q from %s, redirecting to %s", c.ID, c.Name, from, strings.Join(uris, ", "))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"client_id":                  c.ID,
		"client_id_issued_at":        now.Unix(),
		"client_name":                c.Name,
		"redirect_uris":              uris,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

// checkRedirects is the registration's redirect addresses, each https or on
// the person's own machine, with why not when one is neither.
func checkRedirects(in []string) ([]string, string) {
	if len(in) == 0 {
		return nil, "redirect_uris is required"
	}
	if len(in) > maxRedirects {
		return nil, "too many redirect_uris"
	}
	var out []string
	for _, raw := range in {
		raw = strings.TrimSpace(raw)
		if !redirectAllowed(raw) {
			return nil, "a redirect address must be https, or http on this machine (127.0.0.1, localhost): " + clip(raw, 120)
		}
		out = append(out, raw)
	}
	return out, ""
}

// redirectAllowed is whether a code may be sent to raw: an absolute https
// address, or http to a loopback host, with no fragment and no user part.
func redirectAllowed(raw string) bool {
	if raw == "" || len(raw) > maxRedirectLen {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Fragment != "" || u.User != nil || u.Opaque != "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return loopback(u.Hostname())
	}
	return false
}

// checkGrants refuses a client that cannot use the code flow: one that lists
// grants without authorization_code, or response types without code. Grants
// and response types gohort does not offer are passed over, not refused: a
// client may list what it would use elsewhere (Claude's own description
// lists the JWT bearer grant too), and the token endpoint performs only the
// code flow and refresh whatever a client listed. A registration is answered
// with the two it gets (RFC 7591 lets the server narrow what was asked).
func checkGrants(grants, responses []string) string {
	if len(grants) > 0 && !slices.Contains(grants, "authorization_code") {
		return "the authorization_code grant is not among those it uses, and it is the only way in: " + clip(strings.Join(grants, ", "), 120)
	}
	if len(responses) > 0 && !slices.Contains(responses, "code") {
		return "the code response type is not among those it uses, and it is the only one offered: " + clip(strings.Join(responses, ", "), 120)
	}
	return ""
}

// clientName is the name a client gave itself, made safe to show: control
// characters out, length capped, and something there when it gave none.
func clientName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	s = strings.TrimSpace(s)
	if s == "" {
		return "An unnamed client"
	}
	return clip(s, maxClientName)
}

// loadClient is the registered client id names.
func loadClient(id string) (client, bool) {
	var c client
	if RootDB == nil || !strings.HasPrefix(id, "gc_") {
		return c, false
	}
	return c, RootDB.Get(clientsTable, id, &c)
}

// touchClient marks a client used now, and approved now when consented.
func touchClient(id string, consented bool) {
	c, ok := loadClient(id)
	if !ok {
		return
	}
	now := time.Now().UTC()
	c.LastUsed = now
	if consented {
		c.Consented = now
	}
	RootDB.Set(clientsTable, c.ID, c)
}

// sweepClients forgets the clients nobody approved within a day of
// registering and those unused for a month. Returns how many went.
func sweepClients(now time.Time) int {
	if RootDB == nil {
		return 0
	}
	n := 0
	for _, id := range RootDB.Keys(clientsTable) {
		var c client
		if !RootDB.Get(clientsTable, id, &c) {
			continue
		}
		last := c.Created
		if c.LastUsed.After(last) {
			last = c.LastUsed
		}
		if (c.Consented.IsZero() && now.Sub(c.Created) > unconsentedTTL) || now.Sub(last) > idleTTL {
			RootDB.Unset(clientsTable, id)
			n++
		}
	}
	if n > 0 {
		Log("[oauth] forgot %d client registration(s) nobody approved or used", n)
	}
	return n
}

func registerError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": desc})
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
