package governance

import (
	"errors"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

func withAuth(t *testing.T) {
	t.Helper()
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "boss", "pw", true)
	AuthSetUser(db, "dana", "pw", false)
	prev := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prev })
}

// Until the administrator sets one, each kind keeps what it did before:
// people added their own API credentials, and a server waited for approval.
// A value nothing recognises reads closed.
func TestAPolicyDefaultsToWhatWasAndReadsClosed(t *testing.T) {
	withAuth(t)
	if Of(Credentials) != Allowed || Of(MCPServers) != NeedsApproval {
		t.Errorf("defaults: credentials %q, mcp %q", Of(Credentials), Of(MCPServers))
	}
	AuthDB().Set(WebTable, key(Credentials), "alowed")
	if Of(Credentials) != AdminOnly {
		t.Errorf("a typo should read as admin only, got %q", Of(Credentials))
	}
	if err := Set(Credentials, "sometimes"); err == nil {
		t.Error("a value that is not a policy was stored")
	}
	if err := Set(MCPServers, string(Allowed)); err != nil || Of(MCPServers) != Allowed {
		t.Errorf("set: %v %q", err, Of(MCPServers))
	}
}

// The policy holds everybody but a proved administrator: an administrator by
// name, saving from an address off admin_allowed_ips, is held to it like
// anybody (0.9.1349).
func TestPermitFollowsThePolicyAndNeverHoldsAProvedAdmin(t *testing.T) {
	withAuth(t)
	for _, c := range []struct {
		p        Policy
		hold, ok bool
	}{{Allowed, false, true}, {NeedsApproval, true, true}, {AdminOnly, false, false}} {
		if err := Set(MCPServers, string(c.p)); err != nil {
			t.Fatal(err)
		}
		hold, err := Permit(MCPServers, "dana", true)
		if hold != c.hold || (err == nil) != c.ok {
			t.Errorf("%s: hold=%v err=%v", c.p, hold, err)
		}
		if err != nil && !strings.Contains(err.Error(), "ask them") {
			t.Errorf("%s: the refusal should say what to do: %v", c.p, err)
		}
		if hold, err := Permit(MCPServers, "boss", true); hold || err != nil {
			t.Errorf("%s: a proved administrator was held: hold=%v err=%v", c.p, hold, err)
		}
		if hold, err := Permit(MCPServers, "boss", false); hold != c.hold || (err == nil) != c.ok {
			t.Errorf("%s: an unproved administrator was not held like anybody: hold=%v err=%v", c.p, hold, err)
		}
		// An Add offers what Permit allows, and says when a new one waits.
		if ok, note := Offer(MCPServers, "dana"); ok != c.ok || (note != "") != c.hold {
			t.Errorf("%s: offered %v %q", c.p, ok, note)
		}
	}
}

// policyReadFails is a working store whose reads of the settings table fail
// while on is set.
type policyReadFails struct {
	kvlite.Store
	on *bool
}

func (s policyReadFails) Get(table, k string, out interface{}) (bool, error) {
	if *s.on && table == WebTable {
		return false, errors.New("simulated read failure")
	}
	return s.Store.Get(table, k, out)
}

// A policy that cannot be read is Admin only: read as never set, it was the
// kind's default, and a person could add a credential live where the
// administrator had said nobody may.
func TestAnUnreadablePolicyIsAdminOnly(t *testing.T) {
	failing := false
	db := &DBase{Store: policyReadFails{Store: kvlite.MemStore(), on: &failing}}
	AuthSetUser(db, "boss", "pw", true)
	AuthSetUser(db, "dana", "pw", false)
	prev := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prev })

	if err := Set(Credentials, string(AdminOnly)); err != nil {
		t.Fatal(err)
	}
	failing = true
	for _, k := range Kinds {
		if Of(k) != AdminOnly {
			t.Errorf("%s reads %q while its policy cannot be read, want admin only", k, Of(k))
		}
	}
	if _, err := Permit(Credentials, "dana", true); err == nil {
		t.Error("dana may add a credential while the policy cannot be read")
	}
}
