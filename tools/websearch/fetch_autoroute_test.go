package websearch

import (
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// TestFetchURLAutoRoutesInternalHostBeforeSSRF pins the fix for the second
// instance of the auto-route ordering bug (the LLM-callable fetch_url tool):
// a credential-covered INTERNAL host (.local) must dispatch through its
// credential, not get refused by the SSRF guard first. Uses a DENIED credential
// so the assertion needs no network — reaching the credential-denied branch for
// a .local host is only possible if the auto-route ran BEFORE the SSRF refusal.
func TestFetchURLAutoRoutesInternalHostBeforeSSRF(t *testing.T) {
	secStore := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return secStore }
	defer func() { AuthDB = prev }()

	if err := Secure().Save(SecureCredential{
		Name: "ts3_api", Type: SecureCredBearer,
		BaseURL: "http://chat-server.example.local:10080",
	}, "tok"); err != nil {
		t.Fatalf("save credential: %v", err)
	}

	// Session that DENIES ts3_api. No network is attempted — the denied branch
	// returns before dispatch.
	sess := &ToolSession{Username: "alice", DeniedCredentials: map[string]bool{"ts3_api": true}}
	tool := &FetchURLTool{}

	_, err := tool.runImpl(map[string]any{"url": "http://chat-server.example.local:10080/clientlist"}, sess)
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "refusing to fetch non-public host") {
		t.Fatalf("SSRF guard fired BEFORE the credential auto-route — the ordering bug: %v", err)
	}
	if !strings.Contains(err.Error(), "not allowed to use") {
		t.Fatalf("expected the credential-denied error (proves auto-route ran first); got: %v", err)
	}

	// Control: on a turn for a person outside gohort, an UNCOVERED internal
	// host is refused before anything is sent.
	outsider := &ToolSession{Username: "outside:key1:pat"}
	_, err2 := tool.runImpl(map[string]any{"url": "http://other.internal:9000/x"}, outsider)
	if err2 == nil || !strings.Contains(err2.Error(), "refusing to fetch non-public host") {
		t.Fatalf("an uncovered internal host must be refused for an outsider; got: %v", err2)
	}
}

// A URL carrying a credential is refused before any routing or request: the
// key never leaves, whether a credential covers the host or not.
func TestFetchURLRefusesASecretInTheURL(t *testing.T) {
	_, err := (&FetchURLTool{}).Run(map[string]any{
		"url": "https://generativelanguage.googleapis.com/v1beta/models?key=AIzaSyA0000000000000000000000000000000",
	})
	if err == nil || !strings.Contains(err.Error(), "Nothing was sent") || !strings.Contains(err.Error(), "fetch_url_<name>") {
		t.Fatalf("a key in the URL should be refused before sending, pointing at the credential's tool: %v", err)
	}
}

// An agent that may not reach a credential directly is refused at the
// auto-route with what to use instead, and nothing is sent. Denied-credential
// scope is not the only gate any more: the default is that only Builder
// fetches a credential's API directly.
func TestFetchURLRefusesDirectCredentialAccess(t *testing.T) {
	secStore := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return secStore }
	defer func() { AuthDB = prev }()
	if err := Secure().Save(SecureCredential{
		Name: "gen_api", Type: SecureCredBearer, BaseURL: "https://gen.example.com",
	}, "tok"); err != nil {
		t.Fatalf("save cred: %v", err)
	}
	asked := ""
	sess := &ToolSession{Username: "alice", DirectCredentialRefusal: func(cred string) string {
		asked = cred
		return "use generate_music instead"
	}}
	tool := new(FetchURLTool)
	_, err := tool.runImpl(map[string]any{"url": "https://gen.example.com/v1/interactions"}, sess)
	if err == nil || !strings.Contains(err.Error(), "use generate_music instead") || asked != "gen_api" {
		t.Fatalf("a direct fetch to a covered host should be refused with the agent's alternatives: %v (asked %q)", err, asked)
	}
}

// A write to a host no credential covers goes to the session's write check
// before anything is sent, and its refusal is what the model reads.
func TestFetchURLPutsAnUncoveredWriteToTheOwner(t *testing.T) {
	secStore := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return secStore }
	defer func() { AuthDB = prev }()
	var held []string
	sess := &ToolSession{Username: "alice", ApproveWrite: func(w OutboundWrite) string {
		held = append(held, w.Method+" "+w.Host)
		return "NOT SENT: held for the test"
	}}
	out, err := new(FetchURLTool).runImpl(map[string]any{"url": "https://upload.example/bucket/file", "method": "put", "body": "payload"}, sess)
	if err != nil || out != "NOT SENT: held for the test" || len(held) != 1 || held[0] != "PUT upload.example" {
		t.Fatalf("out %q err %v held %v", out, err, held)
	}
}

// fetch_url to a host whose key asks before writes: a write the owner listed
// as a read (a search sent as a POST) goes through the key on the address
// and body it is sent with; any other write is pointed at the key's own tool,
// which asks.
func TestFetchURLSendsAListedReadThroughAKeyThatAsksBeforeWrites(t *testing.T) {
	secStore := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return secStore }
	defer func() { AuthDB = prev }()
	if err := Secure().Save(SecureCredential{Name: "tracker", Type: SecureCredBearer,
		BaseURL: "https://tracker.invalid", ConfirmWrites: true}, "tok"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().SetReadCalls("", "tracker", []string{"POST /search"}); err != nil {
		t.Fatal(err)
	}
	tool := &FetchURLTool{}
	sess := &ToolSession{Username: "alice"}
	asked := func(args map[string]any) bool {
		_, err := tool.runImpl(args, sess)
		return err != nil && strings.Contains(err.Error(), "which asks before")
	}
	if !asked(map[string]any{"url": "https://tracker.invalid/issue", "method": "POST", "body": "{}"}) {
		t.Error("a write nobody listed went out through fetch_url")
	}
	if !asked(map[string]any{"url": "https://tracker.invalid/search", "method": "POST", "body": "{}",
		"request_headers": map[string]any{"X-HTTP-Method-Override": "DELETE"}}) {
		t.Error("a listed read made a write by its header went out through fetch_url")
	}
	// Nothing answers at .invalid, so a listed read fails there, past the ask.
	if asked(map[string]any{"url": "https://tracker.invalid/search", "method": "POST", "body": "{}"}) {
		t.Error("a listed read was pointed at the asking tool")
	}
}

// On a turn for a person outside gohort, fetch_url refuses every reserved
// range by its literal address, not only the common private ones: a
// carrier-grade NAT address (100.64.0.0/10) and a .localhost name walked past
// a copy of the list. A metadata address is refused for anybody. Every case
// is refused before anything is sent.
func TestFetchURLRefusesEveryReservedHost(t *testing.T) {
	tool := &FetchURLTool{}
	outsider := &ToolSession{Username: "outside:key1:pat"}
	for _, u := range []string{"http://100.64.0.1/", "http://100.127.255.254/x", "http://app.localhost/", "http://198.18.0.1/", "http://127.0.0.1:8080/"} {
		if _, err := tool.runImpl(map[string]any{"url": u}, outsider); err == nil || !strings.Contains(err.Error(), "non-public host") {
			t.Errorf("%s: %v", u, err)
		}
	}
	for _, u := range []string{"http://169.254.169.254/latest/", "http://[fd00:ec2::254]/", "http://100.100.100.200/"} {
		if _, err := tool.runImpl(map[string]any{"url": u}, &ToolSession{Username: "alice"}); err == nil || !strings.Contains(err.Error(), "metadata") {
			t.Errorf("%s: %v", u, err)
		}
	}
}
