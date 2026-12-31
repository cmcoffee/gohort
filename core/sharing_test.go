package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/core/sourcehooks"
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

// A monitor's poll reaches this network, whoever owns it, and never dials a
// cloud metadata address. The machine gohort runs on is an administrator's to
// poll: the test server is on it, so it stands in for this network for boss,
// and dana's poll and probe are refused it.
func TestAMonitorReachesThisNetworkButNeverMetadata(t *testing.T) {
	db := memDB(t)
	reachUsers(t, db)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`up`)) }))
	defer srv.Close()
	if v, err := fetchAndExtract(context.Background(), EventMonitor{Owner: "boss", URL: srv.URL}); err != nil || v != "up" {
		t.Errorf("a monitor on this network: %q %v", v, err)
	}
	if v, err := fetchAndExtract(context.Background(), EventMonitor{Owner: "dana", URL: srv.URL}); err == nil || !strings.Contains(err.Error(), "machine gohort runs on") {
		t.Errorf("dana's monitor reached this machine: %q %v", v, err)
	}
	if v, _, err := ProbeMonitorValue(context.Background(), "dana", srv.URL, "", "", "", ""); err == nil {
		t.Errorf("dana's probe reached this machine: %q", v)
	}
	rule := ScheduledTrigger{Name: "up", Gate: GateRule, RuleMode: RuleHTTP, URL: srv.URL, CompareOp: "==", Threshold: "up"}
	rule.Owner = "boss"
	SaveScheduledTrigger(db, rule)
	if fire, _ := evaluateGate(context.Background(), db, rule); !fire {
		t.Error("an administrator's HTTP rule on this network did not read it")
	}
	rule.Owner = "dana"
	SaveScheduledTrigger(db, rule)
	if fire, _ := evaluateGate(context.Background(), db, rule); fire {
		t.Error("dana's HTTP rule read this machine")
	}
	tr := sourcehooks.BaseTransport(monitorClient("dana").Transport)
	ok := tr != nil
	if !ok || tr.DialContext == nil {
		t.Fatal("a poll dials with no check")
	}
	if _, err := tr.DialContext(context.Background(), "tcp", "169.254.169.254:80"); err == nil || !strings.Contains(err.Error(), "metadata") {
		t.Errorf("a poll dialled a metadata address: %v", err)
	}
}
