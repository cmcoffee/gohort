package extensions

// A new personal API credential answers to the administrator's policy
// (core/governance): refused, held for approval, or live. One they already
// have is not adding one.

import (
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/governance"
	"github.com/cmcoffee/gohort/core/mcppersonal"
	"github.com/cmcoffee/gohort/core/netgate"
)

func TestANewCredentialFollowsThePolicy(t *testing.T) {
	app, req := authedExtensions(t)
	post := func(body string) int {
		r := req("POST", "/api/credentials")
		r.Body = readCloser(body)
		w := httptest.NewRecorder()
		serve(app)(w, r)
		return w.Code
	}
	if code := post(`{"name":"kept","type":"bearer","base_url":"https://k.test","secret":"k"}`); code >= 300 {
		t.Fatalf("allowed by default: %d", code)
	}

	if err := governance.Set(governance.Credentials, string(governance.AdminOnly)); err != nil {
		t.Fatal(err)
	}
	if code := post(`{"name":"new","type":"bearer","base_url":"https://n.test","secret":"k"}`); code != 403 {
		t.Errorf("admin only should refuse a new one: %d", code)
	}
	if code := post(`{"name":"kept","type":"bearer","base_url":"https://k.test","description":"edited"}`); code >= 300 {
		t.Errorf("an edit to one they have was refused: %d", code)
	}
	if c, _ := Secure().LoadUser("alice", "kept"); c.AwaitingApproval || c.Disabled {
		t.Errorf("an edit on the same host was held: %+v", c)
	}
	// Pointed at another host, its key would go there: that is adding a key
	// for that host, so it waits for an administrator.
	if code := post(`{"name":"kept","type":"bearer","base_url":"https://elsewhere.test"}`); code >= 300 {
		t.Errorf("moving it: %d", code)
	}
	if c, _ := Secure().LoadUser("alice", "kept"); !c.AwaitingApproval || !c.Disabled {
		t.Errorf("a credential moved to another host kept its approval: %+v", c)
	}

	if err := governance.Set(governance.Credentials, string(governance.NeedsApproval)); err != nil {
		t.Fatal(err)
	}
	if code := post(`{"name":"held","type":"bearer","base_url":"https://h.test","secret":"k"}`); code >= 300 {
		t.Fatalf("needs approval should still save it: %d", code)
	}
	c, ok := Secure().LoadUser("alice", "held")
	if !ok || !c.AwaitingApproval || !c.Disabled || !c.AdminDisabled {
		t.Fatalf("it should be held off, awaiting approval: %+v", c)
	}
	if err := Secure().SetDisabledOwned("alice", "held", false); err == nil || !strings.Contains(err.Error(), "waiting for an administrator to approve") {
		t.Errorf("the owner should be told it waits for approval, not that it was switched off: %v", err)
	}
	if err := Secure().AdminSetDisabledOwned("alice", "held", false); err != nil {
		t.Fatal(err)
	}
	if c, _ := Secure().LoadUser("alice", "held"); c.AwaitingApproval || c.Disabled {
		t.Errorf("an administrator's enable should approve it: %+v", c)
	}

	// A draft held for approval (Builder drafts them) stays held when the
	// person pastes its secret: the save works, the switch is the admin's.
	if err := Secure().SaveAPIDraft(SecureCredential{Name: "drafted", Type: SecureCredBearer, BaseURL: "https://d.test", Owner: "alice"}); err != nil {
		t.Fatal(err)
	}
	if err := Secure().HoldForApproval("alice", "drafted"); err != nil {
		t.Fatal(err)
	}
	if code := post(`{"name":"drafted","type":"bearer","base_url":"https://d.test","secret":"real"}`); code >= 300 {
		t.Fatalf("pasting the secret into a held draft failed: %d", code)
	}
	if c, _ := Secure().LoadUser("alice", "drafted"); !c.AwaitingApproval || !c.Disabled {
		t.Errorf("pasting the secret switched on a draft that waits for approval: %+v", c)
	}
}

// An administrator adds a credential or an MCP server past the policy only
// from a request that proved them one: from an address off
// admin_allowed_ips, Admin only refuses them like anybody (0.9.1349).
func TestAnAdministratorPassesThePolicyOnlyWhenProved(t *testing.T) {
	app, req := authedExtensions(t)
	AuthDB().Set(AuthTable, "user:alice", AuthUser{Username: "alice", Admin: true})
	post := func(path, body string) int {
		r := req("POST", path)
		r.Body = readCloser(body)
		w := httptest.NewRecorder()
		serve(app)(w, r)
		return w.Code
	}
	for _, k := range []governance.Kind{governance.Credentials, governance.MCPServers} {
		if err := governance.Set(k, string(governance.AdminOnly)); err != nil {
			t.Fatal(err)
		}
	}
	prev := netgate.LoadAdminAllowedIPsFunc
	t.Cleanup(func() { netgate.LoadAdminAllowedIPsFunc = prev })
	netgate.LoadAdminAllowedIPsFunc = func() string { return "10.0.0.0/8" }
	if code := post("/api/credentials", `{"name":"far","type":"bearer","base_url":"https://f.test","secret":"k"}`); code != 403 {
		t.Errorf("an unproved administrator added a credential past Admin only: %d", code)
	}
	if code := post("/api/mcp-servers", `{"name":"far","url":"https://mcp.invalid/mcp"}`); code != 403 {
		t.Errorf("an unproved administrator added an MCP server past Admin only: %d", code)
	}
	netgate.LoadAdminAllowedIPsFunc = func() string { return "192.0.2.0/24" }
	if code := post("/api/credentials", `{"name":"near","type":"bearer","base_url":"https://n.test","secret":"k"}`); code >= 300 {
		t.Errorf("a proved administrator was refused a credential: %d", code)
	}
	if code := post("/api/mcp-servers", `{"name":"near","url":"https://mcp.invalid/mcp"}`); code >= 300 {
		t.Errorf("a proved administrator was refused an MCP server: %d", code)
	}
	// Pointed elsewhere from an unlisted address, each is a new one the
	// policy holds: it waits for approval.
	netgate.LoadAdminAllowedIPsFunc = func() string { return "10.0.0.0/8" }
	post("/api/credentials", `{"name":"near","type":"bearer","base_url":"https://elsewhere.test"}`)
	if c, _ := Secure().LoadUser("alice", "near"); !c.AwaitingApproval {
		t.Errorf("an unproved administrator moved a credential to another host and kept its approval: %+v", c)
	}
	post("/api/mcp-servers", `{"name":"near","url":"https://elsewhere.invalid/mcp"}`)
	if s, _ := mcppersonal.Load("alice", "near"); s.Usable() || !s.AwaitingApproval {
		t.Errorf("an unproved administrator moved an MCP server elsewhere and kept its approval: %+v", s)
	}
}

// A credential or MCP server an administrator saves is marked to reach this
// network only when the save proved them one; an edit from an unlisted
// address (the security settings included) grants nothing (0.9.1350).
func TestAnAdministratorsSaveMarksInternalReachOnlyWhenProved(t *testing.T) {
	app, req := authedExtensions(t)
	AuthDB().Set(AuthTable, "user:alice", AuthUser{Username: "alice", Admin: true})
	post := func(path, body string) int {
		r := req("POST", path)
		r.Body = readCloser(body)
		w := httptest.NewRecorder()
		serve(app)(w, r)
		return w.Code
	}
	prev := netgate.LoadAdminAllowedIPsFunc
	t.Cleanup(func() { netgate.LoadAdminAllowedIPsFunc = prev })
	netgate.LoadAdminAllowedIPsFunc = func() string { return "10.0.0.0/8" }
	if code := post("/api/credentials", `{"name":"far","type":"bearer","base_url":"https://far.test","secret":"k"}`); code >= 300 {
		t.Fatalf("save: %d", code)
	}
	if code := post("/api/credentials?action=security&name=far", `{"reach":"tools","ask":"never"}`); code >= 300 {
		t.Fatalf("security: %d", code)
	}
	if c, _ := Secure().LoadUser("alice", "far"); c.InternalReach {
		t.Error("an unproved administrator's credential, or its security settings, was marked for this network")
	}
	if code := post("/api/mcp-servers", `{"name":"far","url":"https://mcp.invalid/mcp"}`); code >= 300 {
		t.Fatalf("mcp: %d", code)
	}
	if s, _ := mcppersonal.Load("alice", "far"); s.InternalReach {
		t.Error("an unproved administrator's MCP server was marked for this network")
	}
	netgate.LoadAdminAllowedIPsFunc = func() string { return "192.0.2.0/24" }
	post("/api/credentials", `{"name":"near","type":"bearer","base_url":"https://near.test","secret":"k"}`)
	if c, _ := Secure().LoadUser("alice", "near"); !c.InternalReach {
		t.Error("a proved administrator's credential was not marked for this network")
	}
	post("/api/mcp-servers", `{"name":"near","url":"https://mcp.invalid/mcp"}`)
	if s, _ := mcppersonal.Load("alice", "near"); !s.InternalReach {
		t.Error("a proved administrator's MCP server was not marked for this network")
	}
	post("/api/credentials?action=security&name=far", `{"reach":"tools","ask":"never"}`)
	if c, _ := Secure().LoadUser("alice", "far"); !c.InternalReach {
		t.Error("a proved administrator's security save did not mark the credential")
	}
}
