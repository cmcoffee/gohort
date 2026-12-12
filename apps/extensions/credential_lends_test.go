package extensions

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// Security lists every lend of a key and takes each back, and offers no way to
// make one by hand: lends are made by sharing an agent, app or tool.
func TestSecurityListsALendsAndTakesThemBack(t *testing.T) {
	app, req := authedExtensions(t)
	call := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		serve(app)(w, req(method, path))
		return w
	}
	cred := SecureCredential{Name: "wiki", Type: SecureCredBearer, BaseURL: "https://wiki.example.test", Owner: "alice"}
	if err := Secure().Save(cred, "k"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, []string{"carol"}); err != nil {
		t.Fatal(err)
	}

	var rows []lendRow
	w := call("GET", "/api/credentials?name=wiki&view=lends")
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || len(rows) != 2 {
		t.Fatalf("lends: %d %s", w.Code, w.Body.String())
	}
	if rows[0].User != "bob" || rows[0].Reach != "Read" || rows[0].MadeFor != "By hand" || rows[0].Credential != "wiki" {
		t.Errorf("bob's row: %+v", rows[0])
	}
	if rows[1].User != "carol" || !strings.Contains(rows[1].Reach, "write") {
		t.Errorf("carol's row: %+v", rows[1])
	}

	if w := call("POST", "/api/credentials?action=unlend&name=wiki&user=bob"); w.Code/100 != 2 {
		t.Fatalf("take back: %d %s", w.Code, w.Body.String())
	}
	got, _ := Secure().LoadUser("alice", "wiki")
	if len(got.SharedReadOnly) != 0 || len(got.SharedReadWrite) != 1 {
		t.Fatalf("after taking bob's back: read %v write %v", got.SharedReadOnly, got.SharedReadWrite)
	}

	// The door that set the lists by hand is gone.
	if w := call("POST", "/api/credentials?action=share&name=wiki"); w.Code/100 == 2 {
		if got, _ := Secure().LoadUser("alice", "wiki"); len(got.SharedReadWrite) != 1 {
			t.Fatal("action=share still rewrites the lend lists")
		}
	}
}

// Handing a key to the deployment is no longer offered, to an administrator
// either. Sharing what uses the key is how others reach it.
func TestAKeyIsNotHandedToTheDeployment(t *testing.T) {
	app, req := authedExtensions(t)
	call := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		serve(app)(w, req(method, path))
		return w
	}
	if err := Secure().Save(SecureCredential{Name: "team_key", Type: SecureCredBearer, BaseURL: "https://api.example.test", Owner: "alice"}, "k"); err != nil {
		t.Fatal(err)
	}
	for _, admin := range []bool{false, true} {
		AuthDB().Set(AuthTable, "user:alice", AuthUser{Username: "alice", Admin: admin})
		r := rowsNamed(t, call("GET", "/api/credentials").Body.Bytes(), "team_key")
		if _, ok := r["can_hand_over"]; ok {
			t.Errorf("admin=%v: the row still offers a hand-over", admin)
		}
		if w := call("POST", "/api/promotions?kind=credential&name=team_key"); w.Code/100 == 2 {
			t.Errorf("admin=%v: a hand-over was filed", admin)
		}
		if _, still := Secure().LoadUser("alice", "team_key"); !still {
			t.Fatalf("admin=%v: the key was handed over", admin)
		}
		if PendingPromotion(AuthDB(), "alice", CredentialPromotionKind, "team_key") {
			t.Errorf("admin=%v: a hand-over waits in the queue", admin)
		}
	}
}
