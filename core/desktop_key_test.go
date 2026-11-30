package core

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cmcoffee/snugforge/kvlite"
)

// The desktop key is the user's way into their desktop machine's tools, so a
// GET never mints it or hands it out. A GET is what any same-origin read can
// issue with the viewer's cookies: a live artifact's data bridge did, and a
// prompt injection used it to read the key.
func TestTheDesktopKeyIsNeverServedOnAGet(t *testing.T) {
	db := revokeFixture(t, "alice")
	cookie := &http.Cookie{Name: auth_cookie_name, Value: AuthCreateSession(db, "alice")}

	get := httptest.NewRequest(http.MethodGet, "/api/desktop/key", nil)
	get.AddCookie(cookie)
	rec := httptest.NewRecorder()
	HandleDesktopKey(rec, get)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET answered %d, want 405", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"key"`) {
		t.Errorf("GET returned a key: %s", rec.Body.String())
	}
	if _, ok := desktopKeyForUser("alice"); ok {
		t.Error("GET minted a key")
	}

	post := httptest.NewRequest(http.MethodPost, "/api/desktop/key", nil)
	post.AddCookie(cookie)
	rec = httptest.NewRecorder()
	HandleDesktopKey(rec, post)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"key"`) {
		t.Errorf("POST should mint and return the key, got %d %s", rec.Code, rec.Body.String())
	}
}

// writesStore records how each table was written: encrypted or plain.
type writesStore struct {
	kvlite.Store
	crypt, plain map[string]int
}

func (w writesStore) Set(table, key string, v interface{}) error {
	w.plain[table]++
	return w.Store.Set(table, key, v)
}
func (w writesStore) CryptSet(table, key string, v interface{}) error {
	w.crypt[table]++
	return w.Store.CryptSet(table, key, v)
}

func newWritesStore() writesStore {
	return writesStore{Store: kvlite.MemStore(), crypt: map[string]int{}, plain: map[string]int{}}
}

// A desktop key is written encrypted: it is a bearer secret, handed back to
// the desktop app whole whenever it asks, and a plain record held it in clear
// in any copy of the database file. One written plainly before is rewritten
// encrypted when it is next read for its owner or used.
func TestDesktopKeysAreWrittenEncrypted(t *testing.T) {
	ws := newWritesStore()
	prev := RootDB
	RootDB = &DBase{Store: ws}
	t.Cleanup(func() { RootDB = prev })

	key, ok := MintDesktopKey("alice")
	if !ok {
		t.Fatal("no key minted")
	}
	if owner, ok := LookupDesktopKey(key); !ok || owner != "alice" {
		t.Fatalf("the key did not resolve: %q %v", owner, ok)
	}
	if ws.plain[desktopKeyTable] != 0 || ws.crypt[desktopKeyTable] == 0 {
		t.Errorf("desktop keys written plain %d times, encrypted %d", ws.plain[desktopKeyTable], ws.crypt[desktopKeyTable])
	}

	RootDB.Set(desktopKeyTable, "old", DesktopKey{ID: "old", Key: "old-secret", Owner: "bob"})
	before := ws.crypt[desktopKeyTable]
	if again, ok := MintDesktopKey("bob"); !ok || again != "old-secret" {
		t.Fatalf("bob's existing key was not handed back: %q", again)
	}
	if ws.crypt[desktopKeyTable] == before {
		t.Error("a key stored plainly was not rewritten encrypted when read for its owner")
	}
}
