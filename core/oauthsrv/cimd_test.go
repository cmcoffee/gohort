package oauthsrv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

const docID = "https://client.example/oauth/client.json"

// documents stands in for the network: the documents served by address,
// counting reads.
func documents(t *testing.T, docs map[string]string) *int {
	t.Helper()
	reads := 0
	prev, prevLimit := fetchMetadata, metadataReads
	fetchMetadata = func(_ context.Context, id string) ([]byte, error) {
		reads++
		if d, ok := docs[id]; ok {
			return []byte(d), nil
		}
		return nil, errors.New("no document there")
	}
	metadataReads = NewRateLimiter(30, time.Hour)
	metadataMu.Lock()
	metadataCache = map[string]metadataEntry{}
	metadataMu.Unlock()
	t.Cleanup(func() { fetchMetadata, metadataReads = prev, prevLimit })
	return &reads
}

func docFor(id, extra string) string {
	return `{"client_id":"` + id + `","client_name":"Doc Client","redirect_uris":["https://client.example/cb"]` + extra + `}`
}

// Only an https address with a path, and nothing that could make it mean
// another, is read as a client's document.
func TestWhichAddressesAreReadAsDocuments(t *testing.T) {
	for id, ok := range map[string]bool{
		docID:                               true,
		"https://client.example:8443/c":     true,
		"http://client.example/client.json": false,
		"https://client.example":            false,
		"https://client.example/":           false,
		"https://client.example/a/../b":     false,
		"https://client.example/./b":        false,
		"https://me@client.example/c":       false,
		"https://client.example/c#x":        false,
		"https://client.example/c?x=1":      false,
	} {
		if got := metadataURLAllowed(id); got != ok {
			t.Errorf("%s: %v, want %v", id, got, ok)
		}
	}
}

// A client named by its document signs in like a registered one, nothing
// stored; the consent learns where the document was published. The document
// is read once and kept a while.
func TestADocumentClientSignsIn(t *testing.T) {
	signinSite(t)
	reads := documents(t, map[string]string{docID: docFor(docID, "")})
	p := goodParams(docID)
	before := len(RootDB.Keys(clientsTable))
	w := authorizeAs("alice", p)
	loc := w.Header().Get("Location")
	if !strings.HasPrefix(loc, ConsentPath+"?req=") {
		t.Fatalf("authorize: %d %q %s", w.Code, loc, w.Body.String())
	}
	q, _ := Pending(strings.TrimPrefix(loc, ConsentPath+"?req="), "alice")
	if q.ClientID != docID || q.ClientName != "Doc Client" || q.DescribedAt != "client.example" {
		t.Errorf("pending: %+v", q)
	}
	if len(RootDB.Keys(clientsTable)) != before {
		t.Error("a document client was stored before anyone approved it")
	}
	authorizeAs("alice", p)
	if *reads != 1 {
		t.Errorf("the document was read %d times for two sign-ins", *reads)
	}
	key := MintAccountTokenScoped("alice", "Doc Client", &TokenScope{Features: KeyKindDoors(KeyKindMCP)})
	to, err := Approve(q.ID, "alice", key)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(to)
	access, _ := pairFor(t, docID, u.Query().Get("code"))
	if k := keyFor(access); k == nil || k.ID != key.ID {
		t.Error("a document client's token is not its key")
	}
}

// A document that does not hold up stops the sign-in on gohort's own page.
func TestADocumentThatDoesNotHoldUpStops(t *testing.T) {
	signinSite(t)
	other := "https://client.example/other.json"
	documents(t, map[string]string{
		"https://client.example/a.json": docFor(other, ""),
		"https://client.example/b.json": docFor("https://client.example/b.json", `,"token_endpoint_auth_method":"private_key_jwt"`),
		"https://client.example/c.json": `{"client_id":"https://client.example/c.json","redirect_uris":["http://client.example/cb"]}`,
		"https://client.example/d.json": `not json`,
		"https://client.example/e.json": docFor("https://client.example/e.json", `,"grant_types":["implicit"]`),
	})
	for name, id := range map[string]string{
		"names another client": "https://client.example/a.json",
		"has a secret":         "https://client.example/b.json",
		"plain http redirect":  "https://client.example/c.json",
		"not json":             "https://client.example/d.json",
		"another grant":        "https://client.example/e.json",
		"nothing there":        "https://client.example/missing.json",
		"not https":            "http://client.example/client.json",
	} {
		p := goodParams(id)
		if w := authorizeAs("alice", p); w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" {
			t.Errorf("%s: %d %q", name, w.Code, w.Header().Get("Location"))
		}
	}
	documents(t, map[string]string{docID: docFor(docID, "")})
	p := goodParams(docID)
	p.Set("redirect_uri", "https://attacker.example/cb")
	if w := authorizeAs("alice", p); w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" {
		t.Errorf("a redirect the document does not list: %d %q", w.Code, w.Header().Get("Location"))
	}
}

// One caller makes gohort read only so many documents an hour.
func TestDocumentReadsAreBounded(t *testing.T) {
	signinSite(t)
	docs := map[string]string{}
	for i := 0; i < 31; i++ {
		id := fmt.Sprintf("https://client.example/c%d.json", i)
		docs[id] = docFor(id, "")
	}
	reads := documents(t, docs)
	for i := 0; i < 31; i++ {
		w := authorizeAs("alice", goodParams(fmt.Sprintf("https://client.example/c%d.json", i)))
		if i < 30 && w.Code != http.StatusFound {
			t.Fatalf("read %d: %d", i, w.Code)
		}
		if i == 30 && w.Code != http.StatusBadRequest {
			t.Errorf("the 31st read in an hour: %d", w.Code)
		}
	}
	if *reads != 30 {
		t.Errorf("documents read: %d", *reads)
	}
}

// The real fetch reaches the public internet only: a document on this
// machine is refused, however it is named.
func TestTheFetchRefusesThisMachine(t *testing.T) {
	// Plain http, so that nothing but the address check can refuse it (a
	// test server's own certificate would fail any client).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, docFor("https://"+r.Host+r.URL.Path, ""))
	}))
	defer srv.Close()
	if resp, err := srv.Client().Get(srv.URL + "/client.json"); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("setup: the test server does not answer: %v", err)
	}
	if _, err := fetchMetadataHTTP(context.Background(), srv.URL+"/client.json"); err == nil {
		t.Error("a document on this machine was read")
	}
}

// A document listing grants gohort does not offer, beside the code flow, is
// taken: Claude's own lists the JWT bearer grant, and the token endpoint
// performs only the code flow and refresh whatever a client listed. One that
// leaves the code flow out still stops.
func TestADocumentListingMoreGrantsSignsIn(t *testing.T) {
	signinSite(t)
	claudeLike := "https://client.example/claude-like.json"
	noCode := "https://client.example/refresh-only.json"
	documents(t, map[string]string{
		claudeLike: docFor(claudeLike, `,"grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:jwt-bearer"],"response_types":["code"],"token_endpoint_auth_method":"none"`),
		noCode:     docFor(noCode, `,"grant_types":["refresh_token"]`),
	})
	if loc := authorizeAs("alice", goodParams(claudeLike)).Header().Get("Location"); !strings.HasPrefix(loc, ConsentPath+"?req=") {
		t.Errorf("a document listing one more grant was refused: %q", loc)
	}
	if w := authorizeAs("alice", goodParams(noCode)); w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" {
		t.Errorf("a document without the code flow: %d %q", w.Code, w.Header().Get("Location"))
	}
}
