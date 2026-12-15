package oauthsrv

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

func register(body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, Prefix+"register", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	Register(w, r)
	return w
}

// A client registers itself and is told what it got: a public client on the
// code flow, whatever it asked for in the way of a secret or other grants.
func TestAClientRegistersItself(t *testing.T) {
	site(t, true, "https://gohort.example")
	w := register(`{"client_name":"  Desk\u0007 Assistant ","redirect_uris":["https://client.example/cb","http://127.0.0.1:33418/callback"],"token_endpoint_auth_method":"client_secret_basic","grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:jwt-bearer"],"response_types":["code","token"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("registration: %d %s", w.Code, w.Body.String())
	}
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	id, _ := got["client_id"].(string)
	if !strings.HasPrefix(id, "gc_") || got["token_endpoint_auth_method"] != "none" || got["client_secret"] != nil {
		t.Errorf("answer: %v", got)
	}
	if b, _ := json.Marshal(got["grant_types"]); string(b) != `["authorization_code","refresh_token"]` {
		t.Errorf("told it got the grants %s", b)
	}
	c, ok := loadClient(id)
	if !ok || c.Name != "Desk Assistant" || len(c.RedirectURIs) != 2 || c.Created.IsZero() || !c.Consented.IsZero() {
		t.Errorf("stored: %+v %v", c, ok)
	}
	if register(`{"redirect_uris":["https://client.example/cb"]}`).Code != http.StatusCreated {
		t.Error("a client with no name was refused")
	} else if cs := RootDB.Keys(clientsTable); len(cs) != 2 {
		t.Errorf("clients stored: %d", len(cs))
	}
}

// Only https, or http on the person's own machine, receives a code; nothing
// but the code flow is offered; and nothing is registered while off.
func TestARegistrationIsHeldToItsRules(t *testing.T) {
	site(t, true, "https://gohort.example")
	many := make([]string, maxRedirects+1)
	for i := range many {
		many[i] = fmt.Sprintf(`"https://client.example/%d"`, i)
	}
	for name, body := range map[string]string{
		"no redirect":          `{"client_name":"x"}`,
		"plain http elsewhere": `{"redirect_uris":["http://client.example/cb"]}`,
		"a fragment":           `{"redirect_uris":["https://client.example/cb#x"]}`,
		"a user part":          `{"redirect_uris":["https://me@client.example/cb"]}`,
		"a custom scheme":      `{"redirect_uris":["myapp://cb"]}`,
		"relative":             `{"redirect_uris":["/cb"]}`,
		"too many":             `{"redirect_uris":[` + strings.Join(many, ",") + `]}`,
		"implicit grant":       `{"redirect_uris":["https://client.example/cb"],"grant_types":["implicit"]}`,
		"token response":       `{"redirect_uris":["https://client.example/cb"],"response_types":["token"]}`,
		"refresh alone":        `{"redirect_uris":["https://client.example/cb"],"grant_types":["refresh_token"]}`,
		"not json":             `redirect_uris=https://client.example/cb`,
		"too big":              `{"client_name":"` + strings.Repeat("x", maxRegisterBody) + `","redirect_uris":["https://client.example/cb"]}`,
	} {
		if w := register(body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	for _, ok := range []string{"http://localhost/cb", "http://127.0.0.1:9/cb", "http://[::1]:9/cb", "https://client.example:8443/cb?x=1"} {
		if w := register(`{"redirect_uris":["` + ok + `"]}`); w.Code != http.StatusCreated {
			t.Errorf("%s refused: %s", ok, w.Body.String())
		}
	}
	if n := len(RootDB.Keys(clientsTable)); n != 4 {
		t.Errorf("refused registrations were stored: %d clients", n)
	}
	w := httptest.NewRecorder()
	Register(w, httptest.NewRequest(http.MethodGet, Prefix+"register", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", w.Code)
	}
	site(t, false, "https://gohort.example")
	if w := register(`{"redirect_uris":["https://client.example/cb"]}`); w.Code != http.StatusNotFound {
		t.Errorf("switch off: %d", w.Code)
	}
}

// One address registers a few times an hour, and the store holds a bounded
// number, making room by forgetting what the sweep would.
func TestRegistrationIsBounded(t *testing.T) {
	site(t, true, "https://gohort.example")
	for i := 0; i < 20; i++ {
		if w := register(`{"redirect_uris":["https://client.example/cb"]}`); w.Code != http.StatusCreated {
			t.Fatalf("registration %d: %d", i, w.Code)
		}
	}
	if w := register(`{"redirect_uris":["https://client.example/cb"]}`); w.Code != http.StatusTooManyRequests {
		t.Errorf("the 21st in an hour from one address: %d", w.Code)
	}

	site(t, true, "https://gohort.example")
	now := time.Now().UTC()
	for i := 0; i < maxClients; i++ {
		RootDB.Set(clientsTable, fmt.Sprintf("gc_%04d", i), client{ID: fmt.Sprintf("gc_%04d", i), Created: now, Consented: now, LastUsed: now})
	}
	if w := register(`{"redirect_uris":["https://client.example/cb"]}`); w.Code != http.StatusServiceUnavailable {
		t.Errorf("a full store took another: %d", w.Code)
	}
	RootDB.Set(clientsTable, "gc_0000", client{ID: "gc_0000", Created: now.Add(-48 * time.Hour)})
	if w := register(`{"redirect_uris":["https://client.example/cb"]}`); w.Code != http.StatusCreated {
		t.Errorf("a full store with a stale client did not make room: %d", w.Code)
	}
}

// The sweep forgets a client nobody approved within a day, and one unused
// for a month; it keeps the rest.
func TestTheSweepForgetsUnusedClients(t *testing.T) {
	site(t, true, "https://gohort.example")
	now := time.Now().UTC()
	for id, c := range map[string]client{
		"gc_fresh":     {Created: now.Add(-time.Hour)},
		"gc_stale":     {Created: now.Add(-25 * time.Hour)},
		"gc_approved":  {Created: now.Add(-60 * 24 * time.Hour), Consented: now.Add(-50 * 24 * time.Hour), LastUsed: now.Add(-2 * 24 * time.Hour)},
		"gc_abandoned": {Created: now.Add(-60 * 24 * time.Hour), Consented: now.Add(-59 * 24 * time.Hour), LastUsed: now.Add(-31 * 24 * time.Hour)},
	} {
		c.ID = id
		RootDB.Set(clientsTable, id, c)
	}
	if n := sweepClients(now); n != 2 {
		t.Errorf("swept %d, want 2", n)
	}
	for id, kept := range map[string]bool{"gc_fresh": true, "gc_stale": false, "gc_approved": true, "gc_abandoned": false} {
		if _, ok := loadClient(id); ok != kept {
			t.Errorf("%s kept=%v, want %v", id, ok, kept)
		}
	}
	touchClient("gc_fresh", true)
	if c, _ := loadClient("gc_fresh"); c.Consented.IsZero() || c.LastUsed.IsZero() {
		t.Errorf("an approval was not recorded: %+v", c)
	}
}

// A registration limit counts an IPv6 network, not each of its addresses:
// one machine is commonly handed a whole /64, and fifty of its addresses
// filled the table of registrations for a day.
func TestRegistrationsCountAnIPv6Network(t *testing.T) {
	if a, b := sourceGroup("2001:db8:1:2::1"), sourceGroup("2001:db8:1:2:ffff::9"); a != b {
		t.Errorf("two addresses of one /64 counted apart: %q %q", a, b)
	}
	if a, b := sourceGroup("2001:db8:1:2::1"), sourceGroup("2001:db8:1:3::1"); a == b {
		t.Error("two /64 networks counted together")
	}
	if got := sourceGroup("198.51.100.7"); got != "198.51.100.7" {
		t.Errorf("an IPv4 address is counted as itself: %q", got)
	}
	src, err := os.ReadFile("clients.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "registrations.Allow(sourceGroup(from))") {
		t.Error("registration no longer counts by sourceGroup")
	}
}
