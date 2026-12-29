package orchestrate

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// store_credential_secret lands a first key, but a working key is only
// replaced when the person approves the card; keeping it discards the held
// key, and a held key expires.
func TestReplacingAWorkingKeyWaitsForApproval(t *testing.T) {
	T, _, user := newTestOrchestrate(t)
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	if err := Secure().SaveAPIDraft(SecureCredential{Name: "forge", Type: SecureCredBearer, BaseURL: "https://forge.example", Owner: user}); err != nil {
		t.Fatal(err)
	}
	turn := &chatTurn{user: user, sse: &sseWriter{live: &bytes.Buffer{}}}
	current := func() string {
		c, _ := Secure().LoadUser(user, "forge")
		_, _, has := Secure().CredentialStatusOwned(user, c.Name)
		if !has {
			return ""
		}
		return "set"
	}

	if out, err := turn.storeAgentKey("forge", "first-key"); err != nil || !strings.Contains(out, "Key stored") || current() != "set" {
		t.Fatalf("a first key lands: %q %v", out, err)
	}
	out, err := turn.storeAgentKey("forge", "new-key")
	if err != nil || !strings.Contains(out, "NOT replaced") || !strings.Contains(out, "approve") {
		t.Fatalf("a working key waits for the person: %q %v", out, err)
	}

	answer := func(approve bool) *httptest.ResponseRecorder {
		body := `{"name":"forge","approve":` + map[bool]string{true: "true", false: "false"}[approve] + `}`
		w := httptest.NewRecorder()
		routed(T)(w, asUser(httptest.NewRequest(http.MethodPost, "/api/console/credential-key/replace", strings.NewReader(body)), user))
		return w
	}
	if w := answer(false); w.Code != http.StatusNoContent {
		t.Fatalf("keeping the key: %d %s", w.Code, w.Body.String())
	}
	if w := answer(true); w.Code != http.StatusGone {
		t.Errorf("once kept, the held key is gone: %d", w.Code)
	}

	turn.storeAgentKey("forge", "new-key")
	if w := answer(true); w.Code != http.StatusNoContent {
		t.Fatalf("approving: %d %s", w.Code, w.Body.String())
	}
	if _, held := takeKeyReplacement(user, "forge"); held {
		t.Error("an answered replacement is not held any longer")
	}

	// With no chat to show the card in, nothing is held: nobody could answer.
	quiet := &chatTurn{user: user}
	if out, _ := quiet.storeAgentKey("forge", "another-key"); !strings.Contains(out, "no chat") {
		t.Errorf("a run with no chat says the user sets it: %q", out)
	}
	if _, held := takeKeyReplacement(user, "forge"); held {
		t.Error("a key was held for a card no one could see")
	}

	holdKeyReplacement(user, "forge", "late-key")
	RootDB.CryptSet(keyReplacementTable, keyReplacementID(user, "forge"), heldKeyReplacement{Secret: "late-key", At: time.Now().Add(-2 * keyReplacementTTL)})
	if w := answer(true); w.Code != http.StatusGone {
		t.Errorf("an expired replacement is not written: %d", w.Code)
	}
}

// A deployment credential's first key is an administrator's to set, and an
// agent's run is one only when the send behind it proved it: by the name
// alone, any run of an admin's agent set the key every user's calls then
// use (0.9.1344).
func TestADeploymentKeyIsSetOnlyOnAProvedAdminsTurn(t *testing.T) {
	_, _, user := newTestOrchestrate(t)
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	AuthDB().Set(AuthTable, "user:"+user, AuthUser{Username: user, Admin: true})
	if err := Secure().SaveAPIDraft(SecureCredential{Name: "shared_forge", Type: SecureCredBearer, BaseURL: "https://forge.example"}); err != nil {
		t.Fatal(err)
	}
	unproved := &chatTurn{user: user, sse: &sseWriter{live: &bytes.Buffer{}}}
	if out, err := unproved.storeAgentKey("shared_forge", "the-key"); err == nil || !strings.Contains(err.Error(), "only an administrator") {
		t.Fatalf("an admin's unproved turn set the deployment's key: %q %v", out, err)
	}
	proved := &chatTurn{user: user, adminProved: true, sse: &sseWriter{live: &bytes.Buffer{}}}
	if out, err := proved.storeAgentKey("shared_forge", "the-key"); err != nil || !strings.Contains(out, "Key stored") {
		t.Fatalf("a proved admin's turn: %q %v", out, err)
	}
}

// Builder run with no turn (a delegated run) carries what its session
// proved into the stand-in turn its credential tools read: proved, it sets a
// deployment key; unproved, it does not (0.9.1344).
func TestBuildersStandInTurnCarriesTheSessionsProof(t *testing.T) {
	_, _, user := newTestOrchestrate(t)
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	AuthDB().Set(AuthTable, "user:"+user, AuthUser{Username: user, Admin: true})
	for _, proved := range []bool{false, true} {
		name := fmt.Sprintf("shared_forge_%v", proved)
		if err := Secure().SaveAPIDraft(SecureCredential{Name: name, Type: SecureCredBearer, BaseURL: "https://forge.example"}); err != nil {
			t.Fatal(err)
		}
		var store AgentToolDef
		for _, td := range builderAuthoringTools(&ToolSession{Username: user, AdminProved: proved}, nil) {
			if td.Tool.Name == "store_credential_secret" {
				store = td
			}
		}
		if store.Handler == nil {
			t.Fatal("Builder has no store_credential_secret")
		}
		_, err := store.Handler(context.Background(), map[string]any{"name": name, "secret": "the-key"})
		if (err == nil) != proved {
			t.Errorf("proved %v: %v", proved, err)
		}
	}
}

// A turn proved for someone who is no longer an administrator is not an
// administrator's (0.9.1344).
func TestAProvedTurnIsAnAdminsOnlyWhileTheyAreOne(t *testing.T) {
	_, _, user := newTestOrchestrate(t)
	AuthDB().Set(AuthTable, "user:"+user, AuthUser{Username: user, Admin: true})
	if !(&chatTurn{user: user, adminProved: true}).provedAdmin() {
		t.Error("a proved admin's turn is not an admin's")
	}
	AuthDB().Set(AuthTable, "user:"+user, AuthUser{Username: user})
	if (&chatTurn{user: user, adminProved: true}).provedAdmin() {
		t.Error("a turn proved for someone no longer an admin is an admin's")
	}
}
