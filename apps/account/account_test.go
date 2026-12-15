package account

import (
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/look"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The page answers only at the bare path: a mistyped API path under it is a
// 404, not the page with a 200.
func TestThePageAnswersOnlyAtItsOwnPath(t *testing.T) {
	T := &Account{}
	for path, notFound := range map[string]bool{"/api/typo": true, "/nope/deeper": true, "/": false} {
		w := httptest.NewRecorder()
		T.servePage(w, httptest.NewRequest("GET", path, nil))
		if (w.Code == http.StatusNotFound) != notFound {
			t.Errorf("GET %s answered %d", path, w.Code)
		}
	}
}

// A key somebody lent you is listed under Connected accounts, saying whose it
// is, and you put your own key on it there: the save names its owner, so two
// people's "jira" never mix, and somebody it is not lent to cannot.
func TestAKeyLentToYouTakesYourOwnUnderConnectedAccounts(t *testing.T) {
	secStore := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return secStore }
	t.Cleanup(func() { AuthDB = prev })
	if err := Secure().Save(SecureCredential{Name: "jira", Type: SecureCredBearer, Owner: "alice", BaseURL: "https://jira.example"}, "alice-key"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().LendForAgent("alice", "jira", "a1", []string{"bob"}, false); err != nil {
		t.Fatal(err)
	}
	T := &Account{}
	lent := func(user string) []PerUserConnection {
		got, err := T.handleConnections(&jsonapi.Call{User: user})
		if err != nil {
			t.Fatal(err)
		}
		var out []PerUserConnection
		for _, c := range got.([]PerUserConnection) {
			if c.Kind == "lent" {
				out = append(out, c)
			}
		}
		return out
	}
	l := lent("bob")
	if len(l) != 1 || l[0].Name != "jira" || l[0].Owner != "alice" || l[0].Connected || !strings.Contains(l[0].Description, "Lent to you by alice") {
		t.Fatalf("bob's lent connections: %+v", l)
	}
	if _, err := T.handleConnectionSave(&jsonapi.Call{User: "bob"}, connectionSave{Name: "jira", Kind: "lent", Owner: "alice", Secret: "bob-key"}); err != nil {
		t.Fatal(err)
	}
	if l := lent("bob"); len(l) != 1 || !l[0].Connected {
		t.Errorf("after connecting: %+v", l)
	}
	if _, err := T.handleConnectionSave(&jsonapi.Call{User: "carol"}, connectionSave{Name: "jira", Kind: "lent", Owner: "alice", Secret: "carol-key"}); err == nil {
		t.Error("somebody the key is not lent to put a key on it")
	}
	if _, err := T.handleConnectionSave(&jsonapi.Call{User: "bob"}, connectionSave{Name: "jira", Kind: "lent", Owner: "alice", Disconnect: true}); err != nil {
		t.Fatal(err)
	}
	if l := lent("bob"); len(l) != 1 || l[0].Connected {
		t.Errorf("after disconnecting: %+v", l)
	}
	if l := lent("alice"); len(l) != 0 {
		t.Errorf("the owner's own key is listed as lent to them: %+v", l)
	}
}

// A person picks a new key's life on the create form, within the admin's
// longest, and can later bring it closer but not push it out.
func TestAKeysLifeIsChosenAndOnlyEverShortened(t *testing.T) {
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot; SetTunablesDB(nil) })
	RegisterShareableFeature(ShareableFeature{Key: "mcp", Label: "MCP"})
	SetFeatureAllowedUsers(RootDB, "mcp", []string{"alice"})
	longest := func(days float64) {
		tdb := &DBase{Store: kvlite.MemStore()}
		tdb.Set(WebTable, "tune_account_key_lifetime", days)
		SetTunablesDB(tdb)
	}
	T := &Account{}
	T.DB = RootDB.(*DBase).Bucket("account")
	daysLeft := func(tok AccountToken) int {
		if tok.Expires == "" {
			return -1
		}
		at, err := time.Parse(time.RFC3339, tok.Expires)
		if err != nil {
			t.Fatal(err)
		}
		return int(math.Round(time.Until(at).Hours() / 24))
	}
	mint := func(days *int) AccountToken {
		out, err := T.handleTokenMint(&jsonapi.Call{User: "alice"}, &tokenMintBody{Name: "k", Kind: KeyKindMCP, ExpiresDays: days})
		if err != nil {
			t.Fatal(err)
		}
		return out.(AccountToken)
	}
	n := func(d int) *int { return &d }

	longest(90)
	if d := daysLeft(mint(n(30))); d != 30 {
		t.Errorf("a key made for 30 days has %d", d)
	}
	if d := daysLeft(mint(n(0))); d != 90 {
		t.Errorf("never was granted past the admin's 90 days: %d", d)
	}
	if d := daysLeft(mint(nil)); d != 90 {
		t.Errorf("a key made with no choice should get the longest, 90: %d", d)
	}
	longest(0)
	if d := daysLeft(mint(n(0))); d != -1 {
		t.Errorf("with no longest set, never should be granted: %d days", d)
	}
	if _, err := T.handleTokenMint(&jsonapi.Call{User: "alice"}, &tokenMintBody{Name: "k", Kind: KeyKindMCP, ExpiresDays: n(-1)}); err == nil {
		t.Error("a negative lifetime was taken")
	}

	longest(90)
	tok := mint(n(30))
	shorten := func(who string, days int) error {
		_, err := T.handleTokenExpiry(&jsonapi.Call{User: who, R: httptest.NewRequest("POST", "/api/tokens?action=expiry&id="+tok.ID, nil)}, struct {
			Days int `json:"days"`
		}{days})
		return err
	}
	if shorten("alice", 60) == nil {
		t.Error("a 30-day key was extended to 60")
	}
	if shorten("bob", 7) == nil {
		t.Error("someone else shortened alice's key")
	}
	if shorten("alice", 0) == nil {
		t.Error("0 days was taken; ending a key now is a revoke")
	}
	if err := shorten("alice", 7); err != nil {
		t.Fatalf("shortening to 7 days: %v", err)
	}
	for _, k := range ListAccountTokens("alice") {
		if k.ID == tok.ID && daysLeft(k) != 7 {
			t.Errorf("the shortened key has %d days, want 7", daysLeft(k))
		}
	}
}

// Replace swaps a key for a new secret with the same name and access and as
// long a life as the old one was given, and the old one stops at once. A key
// with no single kind is given one under Access first.
func TestReplacingAKeyKeepsItsNameAccessAndLife(t *testing.T) {
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot; SetTunablesDB(nil) })
	tdb := &DBase{Store: kvlite.MemStore()}
	tdb.Set(WebTable, "tune_account_key_lifetime", float64(90))
	SetTunablesDB(tdb)
	RegisterShareableFeature(ShareableFeature{Key: "mcp", Label: "MCP"})
	SetFeatureAllowedUsers(RootDB, "mcp", []string{"alice"})
	T := &Account{}
	T.DB = RootDB.(*DBase).Bucket("account")
	thirty := 30
	out, err := T.handleTokenMint(&jsonapi.Call{User: "alice"}, &tokenMintBody{Name: "Claude Desktop", Kind: KeyKindMCP, ExpiresDays: &thirty})
	if err != nil {
		t.Fatal(err)
	}
	old := out.(AccountToken)
	replace := func(who, id string) (any, error) {
		return T.handleTokenReplace(&jsonapi.Call{User: who, R: httptest.NewRequest("POST", "/api/tokens?action=replace&id="+id, nil)}, struct{}{})
	}
	if _, err := replace("bob", old.ID); err == nil {
		t.Error("someone else replaced alice's key")
	}
	got, err := replace("alice", old.ID)
	if err != nil {
		t.Fatal(err)
	}
	fresh := got.(AccountToken)
	if fresh.Token == "" || fresh.Token == old.Token || fresh.Name != "Claude Desktop" || fresh.Scope.Kind() != KeyKindMCP {
		t.Errorf("the replacement should be a new MCP secret with the same name: %+v", fresh)
	}
	at, _ := time.Parse(time.RFC3339, fresh.Expires)
	if d := int(math.Round(time.Until(at).Hours() / 24)); d != 30 {
		t.Errorf("the replacement has %d days, want the 30 the old key was given", d)
	}
	if owner, ok := lookupOwner(old.Token); ok {
		t.Errorf("the old key still works, for %s", owner)
	}
	if owner, ok := lookupOwner(fresh.Token); !ok || owner != "alice" {
		t.Error("the new key does not work")
	}

	legacy := MintAccountToken("alice", "old")
	if _, err := replace("alice", legacy.ID); err == nil {
		t.Error("a key with no single kind was replaced; it should be given one under Access first")
	}
}

// lookupOwner resolves a key the way a client's request is resolved.
func lookupOwner(secret string) (string, bool) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-API-Key", secret)
	if tok := AccountTokenFromRequest(r); tok != nil {
		return tok.Owner, true
	}
	return "", false
}

// Preferences offer Theme and Style, each starting with the default, while
// the administrator lets people choose, and neither once they do not.
func TestPreferencesOfferTheirOwnLookWhileAllowed(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	fields := lookFields(db)
	if len(fields) != 2 || fields[0].Field != "ui_theme" || fields[1].Field != "ui_style" {
		t.Fatalf("the look fields: %+v", fields)
	}
	for _, f := range fields {
		if len(f.Options) < 2 || f.Options[0].Value != "" || !strings.HasPrefix(f.Options[0].Label, "Default (") || !f.ReloadOnChange {
			t.Errorf("%s: %+v", f.Field, f)
		}
	}
	look.SetPeopleChoose(db, false)
	if got := lookFields(db); len(got) != 0 {
		t.Errorf("offered while people may not choose: %+v", got)
	}
}

// Browser notifications are switched per browser, on the Account page: the
// page carries the region the runtime draws the switch in.
func TestThePageCarriesTheBrowserNotificationSwitch(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prev })
	AuthSetUser(db, "alice", "pw-alice-123", false)
	T := &Account{}
	T.DB = db
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(db, "alice")})
	w := httptest.NewRecorder()
	T.servePage(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("the page: %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "ui_browser_notifications") || !strings.Contains(w.Body.String(), "Notifications in this browser") {
		t.Error("the Account page has no browser notification switch")
	}
	if !strings.Contains(w.Body.String(), "ui_context_meter") || !strings.Contains(w.Body.String(), "Context meter in this browser") {
		t.Error("the Account page has no context meter switch")
	}
}

// A login made of fields is filled in here field by field, and its form
// comes with the list.
func TestALoginMadeOfFieldsIsFilledInUnderConnectedAccounts(t *testing.T) {
	secStore := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return secStore }
	t.Cleanup(func() { AuthDB = prev })
	// Waiting for its values: saved once, then disconnected and off.
	if err := Secure().Save(SecureCredential{Name: "mail", Owner: "pat", Type: SecureCredFields, BaseURL: "https://mail.example.org",
		Fields: []CredField{{Name: "username"}, {Name: "password", Secret: true}}}, `{"password":"seed-value-1"}`); err != nil {
		t.Fatal(err)
	}
	Secure().SetOwnedSecret("pat", "mail", "")
	Secure().SetDisabledOwned("pat", "mail", true)
	T := &Account{}
	got, _ := T.handleConnections(&jsonapi.Call{User: "pat"})
	var mail PerUserConnection
	for _, c := range got.([]PerUserConnection) {
		if c.Name == "mail" {
			mail = c
		}
	}
	if len(mail.Fields) != 2 {
		t.Fatalf("no form with it: %+v", mail)
	}
	if _, err := T.handleConnectionSave(&jsonapi.Call{User: "pat"}, connectionSave{Name: "mail", Kind: ConnKindOwn,
		Fields: map[string]string{"username": "pat", "password": "pw-from-form"}}); err != nil {
		t.Fatal(err)
	}
	if _, on, has := Secure().CredentialStatusOwned("pat", "mail"); !on || !has {
		t.Errorf("not connected after its form: on=%v has=%v", on, has)
	}
	if _, err := T.handleConnectionSave(&jsonapi.Call{User: "pat"}, connectionSave{Name: "mail", Kind: ConnKindOwn, Disconnect: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, has := Secure().CredentialStatusOwned("pat", "mail"); has {
		t.Error("Disconnect kept its values")
	}
}
