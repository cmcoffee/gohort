package orchestrate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/promotion"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A collection is shared with Everyone from its share list, like a tool or a
// skill (sharing, phase 3): Everyone in the list files a request for an
// administrator, its approval widens the collection to every user, and taking
// Everyone out brings it back to its owner with the names saved beside it.
// Everyone never rides into the stored names or the levels.
func TestACollectionIsSharedWithEveryoneFromItsList(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	adb := &DBase{Store: kvlite.MemStore()}
	prevAuth, prevRoot, prevVec, prevBase := AuthDB, RootDB, VectorDB, orchestrateBaseDB
	AuthDB, RootDB, VectorDB = func() Database { return adb }, root, &DBase{Store: kvlite.MemStore()}
	app := &OrchestrateApp{AppCore: AppCore{DB: root.Bucket(CollectionsBucket)}}
	orchestrateBaseDB = app.DB
	t.Cleanup(func() { AuthDB, RootDB, VectorDB, orchestrateBaseDB = prevAuth, prevRoot, prevVec, prevBase })
	for _, u := range []string{"alice", "bob", "carol"} {
		adb.Set(AuthTable, "user:"+u, AuthUser{Username: u})
	}
	SaveCollection(UserDB(app.DB, "alice"), Collection{ID: "col-1", Owner: "alice", Name: "Runbooks"})
	as := func(user, method, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/collections/col-1", strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(adb, user)})
		w := httptest.NewRecorder()
		routed(app)(w, r)
		return w
	}
	shared := func() []string {
		w := as("alice", "GET", "")
		var got struct {
			AllowedUsers []string `json:"allowed_users"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("GET: %d %s", w.Code, w.Body)
		}
		return got.AllowedUsers
	}

	if w := as("alice", "PATCH", `{"allowed_users":["*","bob"],"maintainers":["*"]}`); w.Code != 200 {
		t.Fatalf("share with Everyone: %d %s", w.Code, w.Body)
	}
	if !PendingPromotion(adb, "alice", CollectionPromotionKind, "col-1") {
		t.Fatal("Everyone filed no request for an administrator")
	}
	c, _ := LoadCollection(UserDB(app.DB, "alice"), "alice", "col-1")
	if IsDeploymentScope(c) || strings.Join(c.AllowedUsers, ",") != "bob" || len(c.Maintainers) != 0 {
		t.Fatalf("before approval: everyone=%v names=%v maintainers=%v", IsDeploymentScope(c), c.AllowedUsers, c.Maintainers)
	}
	if got := shared(); len(got) != 2 || got[0] != ShareEveryone {
		t.Errorf("a waiting Everyone reads back in the list: %v", got)
	}

	var reqID string
	for _, p := range promotion.ListPromotionRequests(adb, true) {
		if p.Kind == CollectionPromotionKind {
			reqID = p.ID
		}
	}
	if err := promotion.Approve(adb, reqID, "admin"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if c, ok := LoadCollection(UserDB(app.DB, "carol"), "carol", "col-1"); !ok || !IsDeploymentScope(c) {
		t.Fatal("approved, it does not reach every user")
	}

	if w := as("alice", "PATCH", `{"allowed_users":["bob"]}`); w.Code != 200 {
		t.Fatalf("take Everyone out: %d %s", w.Code, w.Body)
	}
	c, ok := LoadCollection(UserDB(app.DB, "alice"), "alice", "col-1")
	if !ok || IsDeploymentScope(c) || strings.Join(c.AllowedUsers, ",") != "bob" {
		t.Fatalf("taken back: ok=%v everyone=%v names=%v", ok, IsDeploymentScope(c), c.AllowedUsers)
	}
	if _, ok := LoadCollection(UserDB(app.DB, "carol"), "carol", "col-1"); ok {
		t.Error("taken back, it still reaches somebody it is not shared with")
	}
	if got := shared(); len(got) != 1 || got[0] != "bob" {
		t.Errorf("the list after: %v", got)
	}
}
