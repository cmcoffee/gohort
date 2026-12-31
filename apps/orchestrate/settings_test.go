package orchestrate

import (
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// The Private toggle flips a running turn's network live, but only the
// person's own turn, and it never opens one whose agent is forced Private.
// It was keyed by the session ID alone, so anybody signed in who had one
// could open the network of somebody else's Private turn.
func TestALivePrivateFlipReachesOnlyYourOwnUnforcedTurn(t *testing.T) {
	app, _, _ := newTestOrchestrate(t)
	flip := func(sessionID string, private bool) string {
		w := httptest.NewRecorder()
		body := `{"private_mode":` + map[bool]string{true: "true", false: "false"}[private] + `,"agent_id":"a1","session_id":"` + sessionID + `"}`
		app.privateModeSetRoute()(w, asUser(httptest.NewRequest("POST", "/api/settings/private/set", strings.NewReader(body)), "alice"))
		return w.Body.String()
	}
	hold := func(user, sessionID string, forced bool) *NetworkConnector {
		conn := NewNetworkConnector(true)
		key := runSessKey(user, sessionID)
		inflightConnectors.Store(key, inflightConnector{conn: conn, forced: forced})
		t.Cleanup(func() { inflightConnectors.Delete(key) })
		return conn
	}

	bobs := hold("bob", "s-bob", false)
	if out := flip("s-bob", false); bobs.Allowed() || !strings.Contains(out, `"live_flipped":false`) {
		t.Errorf("alice opened bob's Private turn: %s", out)
	}

	forced := hold("alice", "s-forced", true)
	if out := flip("s-forced", false); forced.Allowed() || !strings.Contains(out, `"live_flipped":false`) {
		t.Errorf("a turn forced Private was opened: %s", out)
	}
	if out := flip("s-forced", true); forced.Allowed() || !strings.Contains(out, `"live_flipped":true`) {
		t.Errorf("turning Private on for a forced turn: %s", out)
	}

	own := hold("alice", "s-own", false)
	if out := flip("s-own", false); !own.Allowed() || !strings.Contains(out, `"live_flipped":true`) {
		t.Errorf("alice could not open her own turn: %s", out)
	}
	if out := flip("s-own", true); own.Allowed() || !strings.Contains(out, `"live_flipped":true`) {
		t.Errorf("alice could not cut her own turn off: %s", out)
	}
}

// A turn holds its connector under the person and the session, with its
// agent's forced Private, and lets it go when it ends.
func TestATurnHoldsItsConnectorUnderItsPerson(t *testing.T) {
	newTestOrchestrate(t)
	sr := &sendRun{user: "alice", agent: AgentRecord{ID: "a-forced", ForcePrivate: true}, ctx: t.Context(), sess: ChatSession{ID: "s-held"}}
	t.Cleanup(func() { inflightConnectors.Delete(runSessKey("alice", "s-held")) })
	sr.connectNetwork()
	if _, ok := inflightConnectors.Load("s-held"); ok {
		t.Error("held under the bare session ID")
	}
	v, ok := inflightConnectors.Load(runSessKey("alice", "s-held"))
	ic, _ := v.(inflightConnector)
	if !ok || ic.conn != sr.turnConnector || !ic.forced {
		t.Errorf("not held under alice and the session, forced: %+v", v)
	}
	if !strings.Contains(mustReadFile(t, "runner_http.go"), "defer inflightConnectors.Delete(runSessKey(sr.user, sr.sess.ID))") {
		t.Error("the turn no longer lets its connector go under the key it holds it by")
	}
}
