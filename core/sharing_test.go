package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cmcoffee/gohort/core/netgate"
)

// A record in an app whose records belong to whoever made them reaches its
// owner and nobody else, an administrator included; one with no owner is an
// administrator's, not everybody's.
func TestARecordIsItsOwnersAlone(t *testing.T) {
	for _, c := range []struct {
		owner, user string
		admin, want bool
	}{
		{"alice", "alice", false, true},
		{"alice", "bob", false, false},
		{"alice", "root", true, false},
		{"", "root", true, true},
		{"", "bob", false, false},
		{"", "", false, false},
		{"alice", "", false, false},
	} {
		if got := OwnsRecord(c.owner, c.user, c.admin); got != c.want {
			t.Errorf("OwnsRecord(%q, %q, admin=%v) = %v, want %v", c.owner, c.user, c.admin, got, c.want)
		}
	}
}

// A request carries its proof of an administrator onto the context of work
// done for it (an Anvil install or restore runs a turn on the person's
// behalf): only from the admin's own signed-in request, from an address on
// admin_allowed_ips, and only while they are still an administrator
// (0.9.1346).
func TestARequestProvesAnAdministratorOntoItsWork(t *testing.T) {
	db := withAuthDB(t)
	AuthSetUser(db, "boss", "pw", true)
	AuthSetUser(db, "peon", "pw", false)
	prevList := netgate.LoadAdminAllowedIPsFunc
	netgate.LoadAdminAllowedIPsFunc = func() string { return "10.0.0.0/8" }
	t.Cleanup(func() { netgate.LoadAdminAllowedIPsFunc = prevList })
	req := func(user, from string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/x", nil)
		r.RemoteAddr = from
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(db, user)})
		return r
	}
	ctx := context.Background()
	if !ProvedAdminIn(ContextWithProvedAdmin(ctx, req("boss", "10.1.2.3:4000"), "boss"), "boss") {
		t.Error("an administrator's own request from a listed address proved nothing")
	}
	for name, got := range map[string]context.Context{
		"an administrator from an unlisted address": ContextWithProvedAdmin(ctx, req("boss", "192.168.1.5:4000"), "boss"),
		"someone who is not an administrator":       ContextWithProvedAdmin(ctx, req("peon", "10.1.2.3:4000"), "peon"),
		"no request":                                ContextWithProvedAdmin(ctx, nil, "boss"),
	} {
		if ProvedAdminIn(got, "boss") || ProvedAdminIn(got, "peon") {
			t.Errorf("%s proved an administrator", name)
		}
	}
	proved := ContextWithProvedAdmin(ctx, req("boss", "10.1.2.3:4000"), "boss")
	if ProvedAdminIn(proved, "peon") {
		t.Error("one person's proof was read as another's")
	}
	AuthSetUser(db, "boss", "pw", false)
	if ProvedAdminIn(proved, "boss") {
		t.Error("a proof outlived the person being an administrator")
	}
}

// reachUsers makes boss an administrator and dana not, in db.
func reachUsers(t *testing.T, db Database) {
	t.Helper()
	prev := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prev })
	AuthSetUser(db, "boss", "pw", true)
	AuthSetUser(db, "dana", "pw", false)
}

// A monitor's poll reaches this network only when a save proved its
// administrator owner: the name alone grants nothing, an edit on the same
// host keeps the mark, one that moves the URL needs the proof again, and no
// body or import sets it (0.9.1350).
func TestAMonitorReachesThisNetworkOnlyFromAProvedSave(t *testing.T) {
	db := memDB(t)
	reachUsers(t, db)
	reach := func(owner string) bool {
		m, _ := GetEventMonitor(db, owner, "nas")
		return m.InternalReach
	}
	m := EventMonitor{Name: "nas", Owner: "boss", Kind: EventKindHTTP, URL: "http://10.0.0.5/status", InternalReach: true}
	SaveEventMonitor(db, m)
	SaveEventMonitor(db, m)
	if reach("boss") {
		t.Fatal("an administrator's unproved save, or a caller's own mark, granted this network")
	}
	SaveEventMonitor(db, m.WithProvedSave(true))
	if !reach("boss") {
		t.Fatal("a proved administrator's save did not grant this network")
	}
	got, _ := GetEventMonitor(db, "boss", "nas")
	if !monitorMayReachInternal(got) {
		t.Error("the marked monitor of an administrator may not poll this network")
	}
	got.URL = "http://10.0.0.5/other?x=1"
	SaveEventMonitor(db, got)
	if !reach("boss") {
		t.Error("an unproved edit on the same host lost the mark")
	}
	got.URL = "http://10.0.0.6/status"
	SaveEventMonitor(db, got)
	if reach("boss") {
		t.Error("an unproved edit that moved the URL kept the mark")
	}

	SaveEventMonitor(db, EventMonitor{Name: "nas", Owner: "dana", Kind: EventKindHTTP, URL: "http://10.0.0.5/status"}.WithProvedSave(true))
	if reach("dana") {
		t.Error("a save proved for someone who is not an administrator granted this network")
	}
	if monitorMayReachInternal(EventMonitor{Owner: "dana", InternalReach: true}) {
		t.Error("a mark on a monitor whose owner is no longer an administrator still reaches this network")
	}
	b, _ := json.Marshal(EventMonitor{Name: "x", InternalReach: true})
	var back EventMonitor
	if json.Unmarshal([]byte(`{"name":"x","InternalReach":true,"internal_reach":true}`), &back); back.InternalReach || string(b) == "" {
		t.Error("an imported monitor carried its own mark")
	}
}

func TestSameReachOrigin(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"http://10.0.0.5/a", "HTTP://10.0.0.5/b?c", true},
		{"http://10.0.0.5/a", "https://10.0.0.5/a", false},
		{"http://10.0.0.5:8080/a", "http://10.0.0.5/a", false},
		{"http://10.0.0.5/a", "http://10.0.0.6/a", false},
		{"", "", false},
		{"not a url", "not a url", false},
	} {
		if got := SameReachOrigin(c.a, c.b); got != c.same {
			t.Errorf("%q vs %q: %v", c.a, c.b, got)
		}
	}
}
