package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/core/appreach"
	"github.com/cmcoffee/gohort/core/sourcehooks"
	"github.com/cmcoffee/snugforge/kvlite"
)

// TestFinishDraftAutoEnables locks the "not clear I had to enable it" fix: a
// draft credential lands DISABLED with a placeholder secret, and Save preserves
// Disabled — so the My-API-credentials save handler must AUTO-ENABLE when the
// user provides the real secret to finish a pending draft. This exercises the
// exact primitive sequence the handler runs (status → Save → conditional
// SetDisabledOwned), and the negative case (an already-enabled edit is not
// touched).
func TestFinishDraftAutoEnables(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}

	draft := SecureCredential{Name: "cal", Type: SecureCredBasicAuth,
		BaseURL: "https://p188-caldav.icloud.com", Owner: "alice"}
	if err := s.SaveAPIDraft(draft); err != nil {
		t.Fatalf("draft: %v", err)
	}
	// Pending draft: disabled, no real secret.
	_, enabled, hasSecret := s.CredentialStatusOwned("alice", "cal")
	if enabled || hasSecret {
		t.Fatalf("fresh draft should be disabled + secretless; enabled=%v hasSecret=%v", enabled, hasSecret)
	}

	// Handler sequence: snapshot status, Save the secret, auto-enable iff it was
	// a pending draft and a secret was provided.
	_, wasEnabled, hadSecret := s.CredentialStatusOwned("alice", "cal")
	if err := s.Save(draft, "alice@example.com:pw"); err != nil {
		t.Fatalf("save secret: %v", err)
	}
	if !wasEnabled && !hadSecret {
		if err := s.SetDisabledOwned("alice", "cal", false); err != nil {
			t.Fatalf("enable: %v", err)
		}
	}
	_, enabled, hasSecret = s.CredentialStatusOwned("alice", "cal")
	if !enabled || !hasSecret {
		t.Fatalf("finishing a draft should leave it enabled + with a secret; enabled=%v hasSecret=%v", enabled, hasSecret)
	}

	// Negative: editing config on an ALREADY-enabled cred (blank secret) must
	// not be seen as finishing a draft, so it stays exactly as-is.
	_, wasEnabled, hadSecret = s.CredentialStatusOwned("alice", "cal")
	edited := draft
	edited.BaseURL = "https://p188-caldav.icloud.com/195178399"
	if err := s.Save(edited, ""); err != nil {
		t.Fatalf("edit config: %v", err)
	}
	autoEnabled := !wasEnabled && !hadSecret // false — it was live
	if autoEnabled {
		t.Fatal("an already-enabled edit must not trigger auto-enable logic")
	}
	c, _ := s.LoadUser("alice", "cal")
	if c.Disabled || c.BaseURL != "https://p188-caldav.icloud.com/195178399" {
		t.Fatalf("config edit should apply and stay enabled; disabled=%v base=%q", c.Disabled, c.BaseURL)
	}
}

// A global credential and a user-owned credential of the SAME NAME must keep
// separate audit ledgers. Before the owner-aware keying, both wrote to the bare
// name, so one user's dispatch history showed another namespace's calls and the
// daily-cap counter counted across users.
func TestAuditRingIsPerOwner(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}

	s.recordAudit(SecureAPIAuditEntry{CredentialName: "vapi", Owner: "", URL: "https://global", Status: 200})
	s.recordAudit(SecureAPIAuditEntry{CredentialName: "vapi", Owner: "alice", URL: "https://alice", Status: 200})
	s.recordAudit(SecureAPIAuditEntry{CredentialName: "vapi", Owner: "alice", URL: "https://alice2", Status: 200})

	global := s.LoadAudit("", "vapi")
	if len(global) != 1 || global[0].URL != "https://global" {
		t.Fatalf("global ledger leaked or lost entries: %+v", global)
	}
	alice := s.LoadAudit("alice", "vapi")
	if len(alice) != 2 {
		t.Fatalf("alice's ledger should hold exactly her 2 calls, got %d", len(alice))
	}
	for _, e := range alice {
		if e.URL == "https://global" {
			t.Error("alice's ledger contains a global-namespace call — cross-user leak")
		}
	}
	// The global read must not see alice's calls either.
	for _, e := range global {
		if e.Owner == "alice" {
			t.Error("global ledger contains alice's call — cross-user leak")
		}
	}
}

// Global credentials (Owner "") keep the bare-name key, so ledgers recorded
// before the owner-aware change remain readable — no history is orphaned.
func TestAuditGlobalKeyUnchanged(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	// Simulate a pre-change entry written under the bare name.
	s.db.Set(secureAPIAuditTable, "legacy", []SecureAPIAuditEntry{{CredentialName: "legacy", URL: "https://old"}})
	got := s.LoadAudit("", "legacy")
	if len(got) != 1 || got[0].URL != "https://old" {
		t.Fatalf("pre-change global ledger not readable: %+v", got)
	}
}

// The whole "secured" guarantee — access only through declaring tools — rests on
// the fetch_url auto-route skipping secured credentials. If a covered host could
// still auto-route through a secured cred, the secret would be reachable without
// a declaring tool, defeating the lock.
func TestSecuredCredentialSkipsAutoRoute(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	url := "https://api.example.com/v1/call"

	// Secured: skipped entirely — the host reads as not credential-covered.
	s.db.Set(secureAPITable, "sec", SecureCredential{Name: "sec", BaseURL: "https://api.example.com", Secured: true})
	if name, err := s.AutoRouteCredential(url); name != "" || err != nil {
		t.Fatalf("secured cred must be skipped by auto-route: name=%q err=%v", name, err)
	}

	// The SAME credential, not secured, IS seen as covering (it errors here only
	// because no secret is set) — proving it was the Secured flag, not the URL,
	// that excluded it above.
	s.db.Set(secureAPITable, "sec", SecureCredential{Name: "sec", BaseURL: "https://api.example.com", Secured: false})
	if _, err := s.AutoRouteCredential(url); err == nil {
		t.Fatal("non-secured cred covering the host should be seen (expected a covered-but-no-secret error)")
	}
}

// TestAutoRouteMatchesInternalHost pins the invariant the handleFetch reorder
// depends on: AutoRouteCredential matches purely on BaseURL prefix and has NO
// public/private notion, so a credential whose BaseURL is an INTERNAL host
// (.local / private IP) still covers it. This is why moving the auto-route
// ahead of the non-public-host SSRF refusal in the sandbox fetch hook lets a
// script reach a self-hosted, credential-scoped API — the exact case
// (ts3_api on chat-server.example.local) that broke when its host got scoped.
func TestAutoRouteMatchesInternalHost(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	// Non-secured, enabled, internal .local BaseURL, secret set.
	s.db.Set(secureAPITable, "ts3_api", SecureCredential{Name: "ts3_api", BaseURL: "http://chat-server.example.local:10080"})
	s.db.Set(secureAPITable, secureCredSecretKey("ts3_api"), "tok")

	name, err := s.AutoRouteCredential("http://chat-server.example.local:10080/clientlist")
	if err != nil {
		t.Fatalf("auto-route errored on a covered internal host: %v", err)
	}
	if name != "ts3_api" {
		t.Fatalf("internal covered host must auto-route via its credential; got name=%q (a nil/empty result is the pre-reorder bug: SSRF guard would then refuse it)", name)
	}

	// A private-IP BaseURL is likewise covered — no public-only carve-out.
	s.db.Set(secureAPITable, "lan_api", SecureCredential{Name: "lan_api", BaseURL: "http://10.0.0.5:8080"})
	s.db.Set(secureAPITable, secureCredSecretKey("lan_api"), "tok")
	if name, err := s.AutoRouteCredential("http://10.0.0.5:8080/status"); name != "lan_api" || err != nil {
		t.Fatalf("private-IP covered host must auto-route; name=%q err=%v", name, err)
	}

	// An UNCOVERED internal host stays unmatched → falls through to the SSRF
	// refusal in the fetch hook, exactly as intended.
	if name, err := s.AutoRouteCredential("http://other.internal:9000/x"); name != "" || err != nil {
		t.Fatalf("uncovered internal host must NOT auto-route (must reach the SSRF guard); name=%q err=%v", name, err)
	}
}

// TestSecuredToolBindingLifecycle covers the two-state binding model: approve
// (auto-bind / un-revoke) ↔ revoke (durable deny), with idempotence and the
// approve/revoke mutual exclusion.
func TestSecuredToolBindingLifecycle(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	s.db.Set(secureAPITable, "ts3_api", SecureCredential{Name: "ts3_api", Secured: true})

	if s.ToolBindingApproved("ts3_api", "ts3_status") || s.ToolBindingRevoked("ts3_api", "ts3_status") {
		t.Fatal("no binding state initially")
	}

	// Approve → bound; idempotent.
	if err := s.ApproveToolBinding("ts3_api", "ts3_status"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	_ = s.ApproveToolBinding("ts3_api", "ts3_status")
	c, _ := s.Load("ts3_api")
	if len(c.ApprovedToolBindings) != 1 {
		t.Fatalf("approve must be idempotent; approved=%v", c.ApprovedToolBindings)
	}
	if !s.ToolBindingApproved("ts3_api", "ts3_status") {
		t.Fatal("should be bound after approve")
	}

	// Revoke → tombstoned, no longer approved (mutual exclusion).
	if err := s.RevokeToolBinding("ts3_api", "ts3_status"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if s.ToolBindingApproved("ts3_api", "ts3_status") || !s.ToolBindingRevoked("ts3_api", "ts3_status") {
		t.Fatal("revoke must move approved → revoked")
	}

	// Approve again → un-revokes.
	if err := s.ApproveToolBinding("ts3_api", "ts3_status"); err != nil {
		t.Fatalf("re-approve: %v", err)
	}
	if !s.ToolBindingApproved("ts3_api", "ts3_status") || s.ToolBindingRevoked("ts3_api", "ts3_status") {
		t.Fatal("re-approve must un-revoke")
	}
}

// TestEnforceSecuredBinding covers P1 slice 2 dispatch enforcement: open creds
// and unnamed callers pass; a legacy declaring tool is grandfathered on first
// dispatch; a revoked binding is refused (tombstone survives, not re-
// grandfathered); a re-approval un-revokes.
func TestEnforceSecuredBinding(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	s.db.Set(secureAPITable, "sec", SecureCredential{Name: "sec", Secured: true})
	s.db.Set(secureAPITable, "open", SecureCredential{Name: "open"})

	if err := s.EnforceSecuredBinding("open", "any_tool", ""); err != nil {
		t.Fatalf("open cred must always pass: %v", err)
	}
	if err := s.EnforceSecuredBinding("sec", "", ""); err != nil {
		t.Fatalf("unnamed caller must pass: %v", err)
	}

	// Legacy declaring tool → grandfathered (allowed) + recorded approved, on an
	// ADMINISTRATOR's run: anybody else's unbound tool is refused, or any user
	// could author their way onto a secured deployment key.
	adminUsers(t, "root")
	if err := s.EnforceSecuredBinding("sec", "legacy", "alice"); err == nil {
		t.Fatal("a non-admin's unbound tool reached a secured deployment key")
	}
	if err := s.EnforceSecuredBinding("sec", "legacy", "root"); err == nil {
		t.Fatal("an administrator named without a session bound a tool")
	}
	if err := s.EnforceSecuredBindingFor(&ToolSession{Username: "root", AdminProved: true}, "sec", "legacy"); err != nil {
		t.Fatalf("legacy declaring tool must be grandfathered: %v", err)
	}
	if !s.ToolBindingApproved("sec", "legacy") {
		t.Fatal("grandfather must record the binding as approved")
	}

	// Revoke → tombstoned → refused, and NOT re-grandfathered on the next call.
	if err := s.RevokeToolBinding("sec", "legacy"); err != nil {
		t.Fatal(err)
	}
	if err := s.EnforceSecuredBinding("sec", "legacy", ""); err == nil {
		t.Fatal("revoked binding must be refused")
	}
	if s.ToolBindingApproved("sec", "legacy") {
		t.Fatal("a revoked binding must not be silently re-approved by enforcement")
	}

	// Re-approve → un-revoked → passes again.
	if err := s.ApproveToolBinding("sec", "legacy"); err != nil {
		t.Fatal(err)
	}
	if err := s.EnforceSecuredBinding("sec", "legacy", ""); err != nil {
		t.Fatalf("re-approved binding must pass: %v", err)
	}
}

// TestCredentialDispatchAccessByKind pins the access gate: an OPEN cred is gated
// by its user ACL (WHO), enforced at dispatch so fetch_via / api-mode can't reach
// a cred the user wasn't shared; a SECURED cred is gated by the same user ACL AND
// its bound tools (WHAT). Securing narrows how a key is used, never who may use
// it: any user can author a tool that declares a credential, and a declaring
// tool binds itself on first dispatch, so WHAT alone let everybody in.
func TestCredentialDispatchAccessByKind(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}

	s.db.Set(secureAPITable, "sec", SecureCredential{
		Name: "sec", Secured: true, AllowedUsers: []string{"alice"},
		ApprovedToolBindings: []string{"bound"},
	})
	if err := s.EnforceSecuredBinding("sec", "bound", "alice"); err != nil {
		t.Fatalf("a granted user through a bound tool must pass: %v", err)
	}
	// A user OUTSIDE AllowedUsers is refused even through a bound tool.
	if err := s.EnforceSecuredBinding("sec", "bound", "bob"); err == nil {
		t.Fatal("a secured cred let in a user its Access list does not name")
	}
	// Nor can they bind a tool of their own to it.
	if err := s.EnforceSecuredBinding("sec", "bobs_new_tool", "bob"); err == nil {
		t.Fatal("a non-grantee bound a new tool to a secured cred")
	}
	// The WHAT axis still applies: a revoked binding is refused regardless of user.
	if err := s.RevokeToolBinding("sec", "bound"); err != nil {
		t.Fatal(err)
	}
	if err := s.EnforceSecuredBinding("sec", "bound", "alice"); err == nil {
		t.Fatal("a revoked binding must be refused even for a listed user")
	}

	// OPEN credential with an allowlist: the WHO axis applies at dispatch, so a
	// tool's fetch_via / api-mode dispatch can't reach it for a non-grantee.
	s.db.Set(secureAPITable, "open_restricted", SecureCredential{
		Name: "open_restricted", AllowedUsers: []string{"alice"},
	})
	if err := s.EnforceSecuredBinding("open_restricted", "some_tool", "alice"); err != nil {
		t.Fatalf("alice is granted the open cred: %v", err)
	}
	if err := s.EnforceSecuredBinding("open_restricted", "some_tool", "bob"); err == nil {
		t.Fatal("an OPEN cred with an allowlist must refuse a non-grantee at dispatch (fetch_via WHO gap)")
	}

	// UserMayUse directly: open, allowlisted, owned.
	if !s.UserMayUse(SecureCredential{}, "anyone") {
		t.Fatal("an open (empty AllowedUsers) cred admits everyone")
	}
	if s.UserMayUse(SecureCredential{AllowedUsers: []string{"alice"}}, "bob") {
		t.Fatal("an allowlisted cred must exclude a non-member")
	}
	if !s.UserMayUse(SecureCredential{Owner: "carol"}, "carol") || s.UserMayUse(SecureCredential{Owner: "carol"}, "dave") {
		t.Fatal("a user-owned cred admits only its owner")
	}
}

// TestSecuredBindingForgetKeepsRevoke covers the auto-resolve model's durable
// deny: a REVOKE tombstone survives ForgetToolBinding (the delete path), so an
// admin's deny persists across a delete + same-name recreate. A forget on an
// APPROVED (not revoked) tool clears it cleanly.
func TestSecuredBindingForgetKeepsRevoke(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	s.db.Set(secureAPITable, "sec", SecureCredential{Name: "sec", Secured: true})

	// Approved tool → forget clears it entirely (no revoke to preserve).
	s.ApproveToolBinding("sec", "a")
	if err := s.ForgetToolBinding("sec", "a"); err != nil {
		t.Fatal(err)
	}
	if s.ToolBindingApproved("sec", "a") || s.ToolBindingRevoked("sec", "a") {
		t.Fatal("forget on an approved tool must leave it in no list")
	}

	// Revoked tool → forget KEEPS the tombstone (durable deny survives delete).
	s.RevokeToolBinding("sec", "r")
	if err := s.ForgetToolBinding("sec", "r"); err != nil {
		t.Fatal(err)
	}
	if !s.ToolBindingRevoked("sec", "r") {
		t.Fatal("forget must PRESERVE a revoke tombstone so the deny survives delete")
	}
	// And a "recreate" (dispatch after forget) is still refused.
	if err := s.EnforceSecuredBinding("sec", "r", ""); err == nil {
		t.Fatal("a forgotten-but-revoked binding must still be refused at dispatch")
	}
}

func TestSetSecuredRoundTrip(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	s.db.Set(secureAPITable, "c", SecureCredential{Name: "c"})

	if err := s.SetSecured("c", true); err != nil {
		t.Fatal(err)
	}
	var on SecureCredential // fresh struct per read — gob omits false, so a reused
	s.db.Get(secureAPITable, "c", &on)
	if !on.Secured {
		t.Fatal("SetSecured(true) did not persist")
	}
	if err := s.SetSecured("c", false); err != nil {
		t.Fatal(err)
	}
	var off SecureCredential // target would keep a stale true
	s.db.Get(secureAPITable, "c", &off)
	if off.Secured {
		t.Fatal("SetSecured(false) did not clear")
	}
}

func securedFixture(t *testing.T) *SecureAPI {
	t.Helper()
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	if err := s.Save(SecureCredential{
		Name: "gitlab", Type: SecureCredBearer, CredScope: "per_user",
		BaseURL: "https://gitlab.example.com",
	}, "placeholder"); err != nil {
		t.Fatal(err)
	}
	return s
}

// On a per_user credential the secret being spent is the USER'S. Whether every
// agent they have gets a generic call_<name> route to spend it is a decision
// about their key — and it used to be one admin switch governing everyone's.
func TestAUserCanLockTheirOwnPerUserCredential(t *testing.T) {
	s := securedFixture(t)
	c, ok := s.Load("gitlab")
	if !ok {
		t.Fatal("fixture credential missing")
	}
	if s.EffectiveSecured(c, "alice") {
		t.Fatal("nobody has locked anything yet")
	}
	if err := s.SetUserSecured("gitlab", "alice", true); err != nil {
		t.Fatal(err)
	}
	if !s.EffectiveSecured(c, "alice") {
		t.Error("alice locked her own key and it did not take")
	}
	// One user's lock is theirs alone — it is about their secret, and bob has
	// a different one.
	if s.EffectiveSecured(c, "bob") {
		t.Error("alice's lock reached bob's key")
	}
	// And it comes back off, leaving no row behind.
	if err := s.SetUserSecured("gitlab", "alice", false); err != nil {
		t.Fatal(err)
	}
	if s.EffectiveSecured(c, "alice") {
		t.Error("unlocking did not take")
	}
}

// OR, never a replacement. A user may tighten what the admin left open; they
// may not lift a lock the admin set, because that one is about the deployment's
// exposure rather than their key.
func TestAnAdminLockCannotBeLiftedByAUser(t *testing.T) {
	s := securedFixture(t)
	if err := s.SetSecured("gitlab", true); err != nil {
		t.Fatal(err)
	}
	c, _ := s.Load("gitlab")
	if !s.EffectiveSecured(c, "alice") {
		t.Fatal("the admin's lock must apply to every user")
	}
	// Even with the user's own flag explicitly off.
	if err := s.SetUserSecured("gitlab", "alice", false); err != nil {
		t.Fatal(err)
	}
	if !s.EffectiveSecured(c, "alice") {
		t.Error("a user unset their own flag and the admin's lock came off with it")
	}
}

// Every other kind reads exactly as it did. A shared credential has no per-user
// secret to protect, and a user-owned one already carries the mode on its own
// record — so a stray per-user flag on one must change nothing.
func TestOnlyPerUserCredentialsGainTheUserLock(t *testing.T) {
	s := securedFixture(t)
	if err := s.Save(SecureCredential{
		Name: "shared_api", Type: SecureCredBearer,
		BaseURL: "https://api.example.com",
	}, "sekrit"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetUserSecured("shared_api", "alice", true); err != nil {
		t.Fatal(err)
	}
	c, _ := s.Load("shared_api")
	if s.EffectiveSecured(c, "alice") {
		t.Error("a shared credential must not take a per-user lock — the secret is not the user's")
	}
	// And no user at all (catalog enumeration outside a request) reads the
	// admin's setting alone, which can only ever be the narrower answer.
	perUser, _ := s.Load("gitlab")
	_ = s.SetUserSecured("gitlab", "alice", true)
	if s.EffectiveSecured(perUser, "") {
		t.Error("a userless enumeration must not inherit somebody's lock")
	}
}

// TestCredentialUserNamespaceStore covers the (owner, name)-keyed store: user-
// owned creds are isolated per user (no name collisions), List() stays global,
// ListUser/LoadUser scope to a user, Resolve shadows global with the user's own,
// secrets are per-namespace, and DeleteUser only touches that user's cred.
func TestCredentialUserNamespaceStore(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	mk := func(name, owner, secret string) {
		c := SecureCredential{Name: name, Owner: owner, Type: SecureCredBearer, BaseURL: "https://x.test"}
		if err := s.Save(c, secret); err != nil {
			t.Fatalf("save %s/%s: %v", owner, name, err)
		}
	}
	mk("shared", "", "gk")      // global
	mk("github", "alice", "ak") // alice's — same name as bob's, must not collide
	mk("github", "bob", "bk")

	names := func(cs []SecureCredential) map[string]string {
		m := map[string]string{}
		for _, c := range cs {
			m[c.Name] = c.Owner
		}
		return m
	}

	// List() is the GLOBAL namespace only.
	g := names(s.List())
	if _, ok := g["github"]; ok || g["shared"] != "" {
		t.Fatalf("List() must be global-only, no owners; got %v", g)
	}
	if _, ok := g["shared"]; !ok {
		t.Fatalf("List() must include the global cred; got %v", g)
	}

	// ListUser scopes to a user.
	if au := s.ListUser("alice"); len(au) != 1 || au[0].Name != "github" || au[0].Owner != "alice" {
		t.Fatalf("ListUser(alice); got %v", au)
	}

	// Two users' same-named creds are distinct records.
	ac, aok := s.LoadUser("alice", "github")
	bc, bok := s.LoadUser("bob", "github")
	if !aok || !bok || ac.Owner != "alice" || bc.Owner != "bob" {
		t.Fatalf("user creds collided; a=%v(%v) b=%v(%v)", ac, aok, bc, bok)
	}

	// Resolve: the user's own shadows a global of the same name; falls through to
	// global; misses when neither exists.
	if c, ok := s.Resolve("github", "alice"); !ok || c.Owner != "alice" {
		t.Fatalf("resolve(github, alice) must be alice's; got %v %v", c, ok)
	}
	if c, ok := s.Resolve("shared", "alice"); !ok || c.Owner != "" {
		t.Fatalf("resolve(shared, alice) must fall through to global; got %v %v", c, ok)
	}
	if _, ok := s.Resolve("github", "carol"); ok {
		t.Fatal("resolve must miss when neither a user nor global cred exists")
	}

	// resolveSecret (the dispatch path) loads a user-owned cred's secret from its
	// owner-namespaced key.
	if s2, ok := s.resolveSecret(bc, "bob"); !ok || s2 != "bk" {
		t.Fatalf("resolveSecret for a user-owned cred; got %q %v", s2, ok)
	}

	// Secrets are per-namespace.
	var sec string
	if !s.db.Get(secureAPITable, secureCredSecretKey(credStoreKey("alice", "github")), &sec) || sec != "ak" {
		t.Fatalf("alice's secret keyed wrong; got %q", sec)
	}
	if !s.db.Get(secureAPITable, secureCredSecretKey(credStoreKey("bob", "github")), &sec) || sec != "bk" {
		t.Fatalf("bob's secret keyed wrong; got %q", sec)
	}

	// DeleteUser removes only that user's cred + secret.
	if err := s.DeleteUser("alice", "github"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.LoadUser("alice", "github"); ok {
		t.Fatal("DeleteUser didn't remove the cred")
	}
	if s.db.Get(secureAPITable, secureCredSecretKey(credStoreKey("alice", "github")), &sec) {
		t.Fatal("DeleteUser left the secret behind")
	}
	if _, ok := s.LoadUser("bob", "github"); !ok {
		t.Fatal("DeleteUser hit the wrong user")
	}
}

// TestUserOwnedGovernance covers the admin governance helpers over the user
// plane: ListAllUserOwned enumerates every user's own creds (never global), and
// SetDisabledOwned revokes a user-owned cred in its owner's namespace without
// touching a same-named cred of another user or the global one.
func TestUserOwnedGovernance(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	mk := func(name, owner string) {
		if err := s.Save(SecureCredential{Name: name, Owner: owner, Type: SecureCredBearer, BaseURL: "https://x.test"}, "sek"); err != nil {
			t.Fatalf("save %s/%s: %v", owner, name, err)
		}
	}
	mk("shared", "") // global — must NOT appear in ListAllUserOwned
	mk("github", "alice")
	mk("github", "bob") // same name, different owner
	mk("jira", "alice")

	owned := s.ListAllUserOwned()
	if len(owned) != 3 {
		t.Fatalf("ListAllUserOwned must return the 3 user-owned creds (not the global); got %d: %v", len(owned), owned)
	}
	for _, c := range owned {
		if c.Owner == "" {
			t.Fatalf("ListAllUserOwned must exclude global creds; got %v", c)
		}
	}

	// SetDisabledOwned revokes only alice's github — not bob's, not the global.
	if err := s.SetDisabledOwned("alice", "github", true); err != nil {
		t.Fatal(err)
	}
	ac, _ := s.LoadUser("alice", "github")
	bc, _ := s.LoadUser("bob", "github")
	gc, _ := s.Load("shared")
	if !ac.Disabled {
		t.Fatal("alice's github must be disabled")
	}
	if bc.Disabled {
		t.Fatal("bob's same-named github must be untouched")
	}
	if gc.Disabled {
		t.Fatal("the global cred must be untouched")
	}

	// Re-enable clears it.
	if err := s.SetDisabledOwned("alice", "github", false); err != nil {
		t.Fatal(err)
	}
	if ac, _ := s.LoadUser("alice", "github"); ac.Disabled {
		t.Fatal("re-enable must clear disabled")
	}
}

// TestBuildToolsUserNamespace covers the auto-catalog: BuildTools surfaces the
// session user's OWN credentials as fetch_url_<name> tools, a nil session sees
// global-only, and a user cred shadows a same-named global (one tool, not two).
func TestBuildToolsUserNamespace(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	save := func(name, owner, secret string) {
		if err := s.Save(SecureCredential{Name: name, Owner: owner, Type: SecureCredBearer, BaseURL: "https://x.test"}, secret); err != nil {
			t.Fatalf("save %s/%s: %v", owner, name, err)
		}
	}
	save("shared", "", "gk")    // global-only
	save("dup", "", "gk")       // global, shadowed by alice's
	save("dup", "alice", "ak")  // alice's own, same name as the global
	save("mine", "alice", "ak") // alice-only

	names := func(sess *ToolSession) (map[string]bool, int) {
		m := map[string]bool{}
		dup := 0
		for _, td := range s.BuildTools(sess) {
			m[td.Tool.Name] = true
			if td.Tool.Name == "fetch_url_dup" {
				dup++
			}
		}
		return m, dup
	}

	// Nil session (headless) → global namespace only.
	g, _ := names(nil)
	if !g["fetch_url_shared"] || g["fetch_url_mine"] {
		t.Fatalf("nil-session BuildTools must be global-only; got %v", g)
	}
	// Alice's session → her own + global; fetch_url_dup appears exactly once.
	a, dup := names(&ToolSession{Username: "alice"})
	if !a["fetch_url_mine"] || !a["fetch_url_shared"] || !a["fetch_url_dup"] {
		t.Fatalf("alice must see her own + global tools; got %v", a)
	}
	if dup != 1 {
		t.Fatalf("fetch_url_dup must appear once (user shadows global); got %d", dup)
	}
	// Bob's session → global only; alice's creds are invisible to him.
	b, _ := names(&ToolSession{Username: "bob"})
	if b["fetch_url_mine"] || !b["fetch_url_shared"] {
		t.Fatalf("bob must not see alice's creds; got %v", b)
	}
}

// A user-owned credential could not be secured at all: SetSecured reads the
// GLOBAL key and a user's credential lives at credStoreKey(owner, name). So
// every credential someone managed themselves was Open, and an Open credential
// gets an auto-generated fetch_url_<name> — a person's own API key reachable by
// every agent they had.

func securedStore(t *testing.T) *SecureAPI {
	t.Helper()
	return &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
}

// TestSecuringAUserOwnedCredential — the gap itself.
func TestSecuringAUserOwnedCredential(t *testing.T) {
	s := securedStore(t)
	if err := s.Save(SecureCredential{Name: "mykey", Type: SecureCredBearer,
		BaseURL: "https://api.example.com", Owner: "dale"}, "sk-1"); err != nil {
		t.Fatalf("save: %v", err)
	}
	if c, _ := s.LoadUser("dale", "mykey"); c.Secured {
		t.Fatal("a new credential is secured by default — every existing record would change meaning")
	}
	if err := s.SetSecuredOwned("dale", "mykey", true); err != nil {
		t.Fatalf("secure: %v", err)
	}
	c, ok := s.LoadUser("dale", "mykey")
	if !ok || !c.Secured {
		t.Fatal("the user-owned credential was not secured")
	}
	// And back off again — a one-way door would be its own bug.
	if err := s.SetSecuredOwned("dale", "mykey", false); err != nil {
		t.Fatalf("unsecure: %v", err)
	}
	if c, _ := s.LoadUser("dale", "mykey"); c.Secured {
		t.Error("securing could not be undone")
	}
}

// TestSecuringNeverCrossesNamespaces — the reason a separate setter exists. A
// global credential of the same name must not be touched by a user securing
// theirs, and vice versa.
func TestSecuringNeverCrossesNamespaces(t *testing.T) {
	s := securedStore(t)
	s.Save(SecureCredential{Name: "shared", Type: SecureCredBearer, BaseURL: "https://x.example"}, "g")
	s.Save(SecureCredential{Name: "shared", Type: SecureCredBearer, BaseURL: "https://x.example", Owner: "dale"}, "u")

	if err := s.SetSecuredOwned("dale", "shared", true); err != nil {
		t.Fatalf("secure owned: %v", err)
	}
	if g, _ := s.Load("shared"); g.Secured {
		t.Error("securing a user's credential secured the GLOBAL one of the same name")
	}
	if u, _ := s.LoadUser("dale", "shared"); !u.Secured {
		t.Error("the user's own credential was not secured")
	}
	// Another user's namespace is untouched and unreachable.
	if err := s.SetSecuredOwned("bob", "shared", true); err == nil {
		t.Error("securing succeeded for a user who owns no such credential")
	}
}

// TestSavePreservesSecured — Save deliberately keeps the flag from the stored
// record, so editing a credential without mentioning it cannot silently reopen
// one that was locked down.
func TestSavePreservesSecured(t *testing.T) {
	s := securedStore(t)
	s.Save(SecureCredential{Name: "k", Type: SecureCredBearer, BaseURL: "https://a.example", Owner: "dale"}, "s")
	s.SetSecuredOwned("dale", "k", true)

	// An ordinary edit — a new description, no Secured field set at all.
	if err := s.Save(SecureCredential{Name: "k", Type: SecureCredBearer,
		BaseURL: "https://a.example", Description: "edited", Owner: "dale"}, ""); err != nil {
		t.Fatalf("edit: %v", err)
	}
	c, _ := s.LoadUser("dale", "k")
	if !c.Secured {
		t.Error("an edit reopened a secured credential to every agent")
	}
	if c.Description != "edited" {
		t.Errorf("the edit did not land: %q", c.Description)
	}
}

// TestABlankOwnerFallsThroughToGlobal — so callers need no branch.
func TestABlankOwnerFallsThroughToGlobal(t *testing.T) {
	s := securedStore(t)
	s.Save(SecureCredential{Name: "g", Type: SecureCredBearer, BaseURL: "https://a.example"}, "s")
	if err := s.SetSecuredOwned("", "g", true); err != nil {
		t.Fatalf("global via owned setter: %v", err)
	}
	if c, _ := s.Load("g"); !c.Secured {
		t.Error("a blank owner did not reach the global credential")
	}
	if err := s.SetSecuredOwned("dale", "nope", true); err == nil ||
		!strings.Contains(err.Error(), "not found") {
		t.Errorf("securing a missing credential should say so: %v", err)
	}
}

// TestSecuringRemovesTheAutoGeneratedTool — the behaviour the toggle exists for,
// asserted through the catalog rather than the flag.
//
// A stored bool is not the promise. The promise is that no agent gets a
// fetch_url_<name> for this credential any more, and that is decided in
// BuildTools — so this drives BuildTools and would catch the flag being set
// correctly while the catalog kept emitting the tool anyway.
func TestSecuringRemovesTheAutoGeneratedTool(t *testing.T) {
	s := securedStore(t)
	if err := s.Save(SecureCredential{Name: "mykey", Type: SecureCredBearer,
		BaseURL: "https://api.example.com", Owner: "dale"}, "sk-1"); err != nil {
		t.Fatalf("save: %v", err)
	}
	sess := &ToolSession{Username: "dale"}

	if !catalogHasTool(s, sess, "fetch_url_mykey") {
		t.Fatal("an OPEN user credential produced no tool — the baseline this test compares against is wrong")
	}
	if err := s.SetSecuredOwned("dale", "mykey", true); err != nil {
		t.Fatalf("secure: %v", err)
	}
	if catalogHasTool(s, sess, "fetch_url_mykey") {
		t.Error("the credential is secured but every agent still gets its tool — " +
			"the toggle changed a flag and nothing else")
	}
	// Reopening restores it, so the control is not a one-way door.
	s.SetSecuredOwned("dale", "mykey", false)
	if !catalogHasTool(s, sess, "fetch_url_mykey") {
		t.Error("reopening the credential did not restore its tool")
	}
}

// TestSecuringOneCredentialLeavesTheOthers — a lock is only useful if it is
// narrow. Securing one must not quietly remove the rest from the catalog.
func TestSecuringOneCredentialLeavesTheOthers(t *testing.T) {
	s := securedStore(t)
	s.Save(SecureCredential{Name: "locked", Type: SecureCredBearer, BaseURL: "https://a.example", Owner: "dale"}, "1")
	s.Save(SecureCredential{Name: "open", Type: SecureCredBearer, BaseURL: "https://b.example", Owner: "dale"}, "2")
	s.SetSecuredOwned("dale", "locked", true)

	sess := &ToolSession{Username: "dale"}
	if catalogHasTool(s, sess, "fetch_url_locked") {
		t.Error("the secured credential still has a tool")
	}
	if !catalogHasTool(s, sess, "fetch_url_open") {
		t.Error("securing one credential removed another user credential's tool")
	}
}

func catalogHasTool(s *SecureAPI, sess *ToolSession, name string) bool {
	for _, td := range s.BuildTools(sess) {
		if td.Tool.Name == name {
			return true
		}
	}
	return false
}

// Streaming file upload through the governed dispatch. The point is not that
// multipart works — stdlib does that — but that a file transfer is covered by
// the same allow-list, audit, and cancellation as every other outbound call,
// and that the bytes are never held twice.

// scopedFor mirrors what a LAN endpoint gets in production: an unauthenticated
// credential pinned to that one scheme+host. The legacy "no_auth" credential is
// https-only, so it cannot reach an httptest server — and shouldn't.
func scopedFor(url string) SecureCredential {
	return SecureCredential{
		Name:              "upload_test_local",
		Type:              SecureCredNone,
		AllowedURLPattern: imageHostPattern(url),
	}
}

func dispatchUploadScoped(t *testing.T, sess *ToolSession, url string, up FileUpload) (string, error) {
	t.Helper()
	return Secure().dispatch(scopedFor(url), map[string]any{
		"url": url, "method": "POST", secureUploadArg: &up,
	}, sess)
}

type uploadSeen struct {
	contentType string
	length      int64
	field       string
	filename    string
	body        []byte
	fields      map[string]string
}

func uploadEchoServer(t *testing.T, seen *uploadSeen, reply string) *httptest.Server {
	t.Helper()
	seen.fields = map[string]string{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.contentType = r.Header.Get("Content-Type")
		seen.length = r.ContentLength
		mt, params, err := mime.ParseMediaType(seen.contentType)
		if err != nil || !strings.HasPrefix(mt, "multipart/") {
			http.Error(w, "not multipart", http.StatusUnsupportedMediaType)
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			part, err := mr.NextPart()
			if err != nil {
				break
			}
			raw, _ := io.ReadAll(part)
			if part.FileName() != "" {
				seen.field, seen.filename, seen.body = part.FormName(), part.FileName(), raw
			} else {
				seen.fields[part.FormName()] = string(raw)
			}
		}
		_, _ = w.Write([]byte(reply))
	}))
}

func TestDispatchUploadStreamsTheFile(t *testing.T) {
	secureAPITestStore(t)
	var seen uploadSeen
	srv := uploadEchoServer(t, &seen, `{"ok":true}`)
	defer srv.Close()

	payload := bytes.Repeat([]byte("abcdefgh"), 4096) // 32 KB
	_, err := dispatchUploadScoped(t, &ToolSession{}, srv.URL+"/upload", FileUpload{
		Reader:    bytes.NewReader(payload),
		FieldName: "file",
		FileName:  "clip.mp3",
		Fields:    map[string]string{"model": "whisper-1", "response_format": "text"},
	})
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if !bytes.Equal(seen.body, payload) {
		t.Errorf("received %d bytes, sent %d", len(seen.body), len(payload))
	}
	if seen.field != "file" || seen.filename != "clip.mp3" {
		t.Errorf("part = %q/%q", seen.field, seen.filename)
	}
	if seen.fields["model"] != "whisper-1" || seen.fields["response_format"] != "text" {
		t.Errorf("extra fields = %v", seen.fields)
	}
	// ContentLength -1 is the signal that mimebody wrapped the body in a
	// stream rather than buffering it to measure a length.
	if seen.length != -1 {
		t.Errorf("ContentLength = %d, want -1 (chunked/streamed)", seen.length)
	}
}

func TestUploadObeysTheCredentialAllowList(t *testing.T) {
	// The reason for routing uploads here at all. An http.Client of its own
	// would post user audio anywhere the endpoint config named.
	secureAPITestStore(t)
	var seen uploadSeen
	srv := uploadEchoServer(t, &seen, `{}`)
	defer srv.Close()

	scoped := SecureCredential{
		Name:              "scoped_test",
		Type:              SecureCredNone,
		AllowedURLPattern: imageHostPattern(srv.URL),
	}
	_, err := Secure().dispatch(scoped, map[string]any{
		"url": "http://example.invalid/upload", "method": "POST",
		secureUploadArg: &FileUpload{Reader: bytes.NewReader([]byte("x")), FileName: "a.txt"},
	}, &ToolSession{})
	if err == nil {
		t.Fatal("an upload to a host outside the allow-list must be refused")
	}
	if len(seen.body) != 0 {
		t.Error("nothing should have reached the server")
	}
}

func TestUploadRefusedInPrivateMode(t *testing.T) {
	// Private mode is a turn-level kill switch on network egress. A file
	// transfer is exactly the call it most needs to stop.
	secureAPITestStore(t)
	var seen uploadSeen
	srv := uploadEchoServer(t, &seen, `{}`)
	defer srv.Close()

	sess := &ToolSession{Network: NewNetworkConnector(true)}
	_, err := dispatchUploadScoped(t, sess, srv.URL+"/upload", FileUpload{
		Reader: bytes.NewReader([]byte("secret audio")), FileName: "a.mp3",
	})
	if err == nil {
		t.Fatal("Private mode must block an upload")
	}
	if !strings.Contains(err.Error(), "Private mode") {
		t.Errorf("error should name the cause: %v", err)
	}
	if len(seen.body) != 0 {
		t.Error("no bytes may leave the machine with egress off")
	}
}

func TestUploadFieldNameDefaults(t *testing.T) {
	secureAPITestStore(t)
	var seen uploadSeen
	srv := uploadEchoServer(t, &seen, `{}`)
	defer srv.Close()

	if _, err := dispatchUploadScoped(t, &ToolSession{}, srv.URL+"/u", FileUpload{
		Reader: bytes.NewReader([]byte("hi")), FileName: "a.txt",
	}); err != nil {
		t.Fatalf("upload: %v", err)
	}
	if seen.field != "file" {
		t.Errorf("field = %q, want the \"file\" default", seen.field)
	}
}

func TestUploadTimeoutIsItsOwnTunable(t *testing.T) {
	// A file takes as long as the link allows; the 30s cap that suits an API
	// call would abort a photo on a slow uplink.
	up, ok := LookupTunable("tune_secure_api_upload_timeout")
	if !ok {
		t.Fatal("upload timeout is not a registered tunable")
	}
	req, _ := LookupTunable("tune_secure_api_request_timeout")
	if up.Default <= req.Default {
		t.Errorf("upload default %v must exceed the request default %v", up.Default, req.Default)
	}
	if up.Category != "Integrations" {
		t.Errorf("category = %q", up.Category)
	}
}

// The dispatch ledger records WHO made the call, not only whose credential it
// was. Owner is a namespace; the person with their hands on it is a separate
// question, and one the ledger could not answer.
func TestTheLedgerRecordsWhoDispatched(t *testing.T) {
	secureAPITestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	// A GLOBAL credential: anybody the grant admits dispatches through the same
	// ring, so "who" was never answerable from the rows.
	cred := SecureCredential{Name: "shared_api", Type: SecureCredNone,
		AllowedURLPattern: imageHostPattern(srv.URL)}
	if _, err := Secure().dispatch(cred, map[string]any{"url": srv.URL + "/v1/pages", "method": "GET"},
		&ToolSession{Username: "bob", AgentID: "agent-7"}); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	got := Secure().LoadAudit("", "shared_api")
	if len(got) != 1 {
		t.Fatalf("expected one row, got %+v", got)
	}
	if got[0].DispatchedBy != "bob" {
		t.Errorf("the ledger does not say who called: %+v", got[0])
	}
	// And which of bob's agents: an agent's own credential use is read back
	// from these rows, on its Security page.
	if got[0].Agent != "agent-7" {
		t.Errorf("the ledger does not say which agent called: %+v", got[0])
	}
	if got[0].Owner != "" {
		t.Errorf("a global credential's namespace is empty, got %q", got[0].Owner)
	}
}

// A call with no session behind it stays blank rather than being attributed to
// the credential's owner. Absence of a name is not evidence of one.
func TestAnUnattributedCallIsNotAttributedToTheOwner(t *testing.T) {
	secureAPITestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	// A personal key is not spent by a call that runs as no one at all.
	own := SecureCredential{Name: "own_api", Type: SecureCredNone, Owner: "alice",
		AllowedURLPattern: imageHostPattern(srv.URL)}
	if _, err := Secure().dispatch(own, map[string]any{"url": srv.URL + "/ping", "method": "GET"}, nil); err == nil {
		t.Fatal("a sessionless call spent alice's personal key")
	}
	// An open deployment credential is, and the row names nobody.
	cred := SecureCredential{Name: "open_api", Type: SecureCredNone,
		AllowedURLPattern: imageHostPattern(srv.URL)}
	if _, err := Secure().dispatch(cred, map[string]any{"url": srv.URL + "/ping", "method": "GET"}, nil); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	got := Secure().LoadAudit("", "open_api")
	if len(got) != 1 {
		t.Fatalf("expected one row, got %+v", got)
	}
	if got[0].DispatchedBy != "" {
		t.Errorf("a sessionless call was attributed to %q", got[0].DispatchedBy)
	}
}

// A failing call is recorded with its caller too: a refused write is exactly
// the row somebody asks "who tried that" about.
func TestAFailedCallStillNamesItsCaller(t *testing.T) {
	secureAPITestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()

	cred := SecureCredential{Name: "strict_api", Type: SecureCredNone,
		AllowedURLPattern: imageHostPattern(srv.URL)}
	_, _ = Secure().dispatch(cred, map[string]any{"url": srv.URL + "/v1/pages", "method": "POST", "body": "{}"},
		&ToolSession{Username: "bob", AgentID: "agent-7"})

	got := Secure().LoadAudit("", "strict_api")
	if len(got) != 1 {
		t.Fatalf("expected one row, got %+v", got)
	}
	if got[0].Status != http.StatusForbidden || got[0].DispatchedBy != "bob" || got[0].Agent != "agent-7" {
		t.Errorf("the refused row does not name its caller: %+v", got[0])
	}
}

// Rings written before the field existed still decode, and read as
// unattributed rather than failing or inventing an owner.
func TestLedgerRowsFromBeforeTheFieldDecode(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	s.db.Set(secureAPIAuditTable, "legacy", []SecureAPIAuditEntry{{CredentialName: "legacy", URL: "https://old", Status: 200}})
	got := s.LoadAudit("", "legacy")
	if len(got) != 1 || got[0].URL != "https://old" {
		t.Fatalf("pre-field ledger not readable: %+v", got)
	}
	if got[0].DispatchedBy != "" || got[0].Agent != "" {
		t.Errorf("a pre-field row claims a caller: %q, agent %q", got[0].DispatchedBy, got[0].Agent)
	}
}

// ----------------------------------------------------------------------
// Peer sharing of user-owned credentials
// ----------------------------------------------------------------------

func shareTestCred(t *testing.T, owner, name, pattern string) {
	t.Helper()
	if err := Secure().Save(SecureCredential{Name: name, Type: SecureCredNone, Owner: owner,
		AllowedURLPattern: pattern}, ""); err != nil {
		t.Fatalf("save %s/%s: %v", owner, name, err)
	}
}

// A credential a colleague lent you resolves, and appears as a tool you can
// actually call. A share that resolves to nothing is the decorative ACL every
// other primitive already learned not to ship.
func TestALentCredentialResolvesForItsRecipient(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	if err := Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil); err != nil {
		t.Fatalf("share: %v", err)
	}

	if _, ok := Secure().Resolve("wiki", "bob"); !ok {
		t.Fatal("the recipient cannot resolve the credential lent to them")
	}
	// Somebody unnamed gets nothing.
	if _, ok := Secure().Resolve("wiki", "dana"); ok {
		t.Error("an unnamed user resolved somebody else's credential")
	}
	if got := Secure().SharedWithUser("bob"); len(got) != 1 || got[0].Owner != "alice" {
		t.Errorf("the lend does not show up for the recipient: %+v", got)
	}
}

// The record is the source and the index is derived. Revoking on the record
// takes effect even though the setter also rewrites the index.
func TestRevokingALentCredentialTakesEffect(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil)
	Secure().SetCredentialShares("alice", "wiki", nil, nil)
	if _, ok := Secure().Resolve("wiki", "bob"); ok {
		t.Error("a revoked share still resolves")
	}
	if got := Secure().SharedWithUser("bob"); len(got) != 0 {
		t.Errorf("a revoked share still lists: %+v", got)
	}
}

// Editing a credential's config must not silently revoke every share, the same
// way it does not silently re-enable or unsecure it.
func TestEditingACredentialKeepsItsShares(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, []string{"carol"})
	shareTestCred(t, "alice", "wiki", "https://wiki.example/v2/**")

	c, ok := Secure().LoadUser("alice", "wiki")
	if !ok {
		t.Fatal("load")
	}
	if len(c.SharedReadOnly) != 1 || len(c.SharedReadWrite) != 1 {
		t.Errorf("an edit dropped the shares: %+v / %+v", c.SharedReadOnly, c.SharedReadWrite)
	}
}

// The owner's own key always shadows one lent to them: a name they chose means
// the thing they made.
func TestYourOwnCredentialShadowsALentOne(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://alice.example/**")
	Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil)
	shareTestCred(t, "bob", "wiki", "https://bob.example/**")

	c, ok := Secure().Resolve("wiki", "bob")
	if !ok || c.Owner != "bob" {
		t.Errorf("the recipient's own credential did not win: %+v", c)
	}
}

// Two colleagues lending the same NAME is not a tie to break. Picking one would
// act as the wrong person, which is the whole risk the read/write split exists
// for, so nothing resolves.
func TestTwoLendersOfTheSameNameRefuseToResolve(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	shareTestCred(t, "carol", "wiki", "https://wiki.example/**")
	Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil)
	Secure().SetCredentialShares("carol", "wiki", []string{"bob"}, nil)

	if _, ok := Secure().Resolve("wiki", "bob"); ok {
		t.Error("an ambiguous lend resolved instead of refusing")
	}
}

// The point of two lists. A read-only lend reads and cannot write, whatever the
// owner's own use of the key allows.
func TestAReadOnlyLendCannotWrite(t *testing.T) {
	secureAPITestStore(t)
	// The lender reaches the local test server, which only an
	// administrator's personal credential may.
	adminUsers(t, "alice")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	shareTestCred(t, "alice", "wiki", imageHostPattern(srv.URL))
	Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil)
	c, _ := Secure().Resolve("wiki", "bob")

	if _, err := Secure().dispatch(c, map[string]any{"url": srv.URL + "/page", "method": "GET"},
		&ToolSession{Username: "bob"}); err != nil {
		t.Fatalf("a read through a read-only lend was refused: %v", err)
	}
	_, err := Secure().dispatch(c, map[string]any{"url": srv.URL + "/page", "method": "POST", "body": "{}"},
		&ToolSession{Username: "bob"})
	if err == nil {
		t.Fatal("a write through a read-only lend was allowed")
	}
	if !strings.Contains(err.Error(), "read") {
		t.Errorf("the refusal does not say why: %v", err)
	}
	// The OWNER is not narrowed by lending it out.
	if _, err := Secure().dispatch(c, map[string]any{"url": srv.URL + "/page", "method": "POST", "body": "{}"},
		&ToolSession{Username: "alice"}); err != nil {
		t.Errorf("the owner was narrowed by their own share: %v", err)
	}
}

// A key lent through an agent share works inside that agent, held to reads,
// and nowhere else. Both checks asked for the lend without the agent and read
// it as no lend: every call was refused as "not shared with you", and had that
// been fixed alone, the read-only check would have let writes through.
func TestALendForReadsMadeForAnAgentCannotWrite(t *testing.T) {
	secureAPITestStore(t)
	adminUsers(t, "alice")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	shareTestCred(t, "alice", "wiki", imageHostPattern(srv.URL))
	if err := Secure().LendForAgent("alice", "wiki", "a1", []string{"bob"}, false); err != nil {
		t.Fatal(err)
	}
	c, ok := Secure().ResolveIn("wiki", "bob", "a1")
	if !ok {
		t.Fatal("the lend does not resolve inside the agent it was made for")
	}
	bob := &ToolSession{Username: "bob", AgentID: "a1"}
	if _, err := Secure().dispatch(c, map[string]any{"url": srv.URL + "/page", "method": "GET"}, bob); err != nil {
		t.Fatalf("a read through the agent's lend was refused: %v", err)
	}
	if _, err := Secure().dispatch(c, map[string]any{"url": srv.URL + "/page", "method": "POST", "body": "{}"}, bob); err == nil || !strings.Contains(err.Error(), "for reads") {
		t.Errorf("a write through a lend for reads, inside its agent, was not refused: %v", err)
	}
	// And nowhere else: from another of their agents the key is not theirs.
	if _, err := Secure().dispatch(c, map[string]any{"url": srv.URL + "/page", "method": "GET"},
		&ToolSession{Username: "bob", AgentID: "a2"}); err == nil {
		t.Error("a key lent for one agent was used from another")
	}
}

// lendTestServer is a local server that records the Authorization header of
// each request, with alice's bearer key "alice-key" lent to bob for reads
// inside agent a1. Answers 404 under /missing.
func lendTestServer(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	secureAPITestStore(t)
	adminUsers(t, "alice")
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		if strings.HasPrefix(r.URL.Path, "/missing") {
			w.WriteHeader(http.StatusNotFound)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	if err := Secure().Save(SecureCredential{Name: "jira", Type: SecureCredBearer, Owner: "alice",
		AllowedURLPattern: imageHostPattern(srv.URL)}, "alice-key"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().LendForAgent("alice", "jira", "a1", []string{"bob"}, false); err != nil {
		t.Fatal(err)
	}
	return srv, &seen
}

func lendCall(t *testing.T, user, method, url string) (string, error) {
	t.Helper()
	c, ok := Secure().ResolveIn("jira", user, "a1")
	if !ok {
		t.Fatalf("jira does not resolve for %s", user)
	}
	return Secure().dispatch(c, map[string]any{"url": url, "method": method, "body": "{}"}, &ToolSession{Username: user, AgentID: "a1"})
}

// A call the owner listed as one that only reads (a search sent as a POST)
// goes through a key lent for reads; any other write waits for the person's
// own account, and says so in a way the chat can turn into a Connect card.
// A path that could mean something else at the server is never a listed read.
func TestAListedReadGoesThroughALendForReads(t *testing.T) {
	srv, _ := lendTestServer(t)
	if err := Secure().SetReadCalls("alice", "jira", []string{"post /rest/api/3/search/jql", "POST /rest/api/3/issue/*/view"}); err != nil {
		t.Fatal(err)
	}
	if _, err := lendCall(t, "bob", "POST", srv.URL+"/rest/api/3/search/jql"); err != nil {
		t.Errorf("a listed read was refused: %v", err)
	}
	if _, err := lendCall(t, "bob", "POST", srv.URL+"/rest/api/3/issue/OPS-1/view"); err != nil {
		t.Errorf("a listed read with a wildcard segment was refused: %v", err)
	}
	for _, write := range []string{
		"/rest/api/3/issue",
		"/rest/api/3/search/jql/../../issue",
		"/rest/api/3/search%2Fjql",
		"/rest/api/3/issue/OPS-1/view/extra",
	} {
		_, err := lendCall(t, "bob", "POST", srv.URL+write)
		owner, name, ok := credentialConnectNeeded(err)
		if err == nil || !ok || owner != "alice" || name != "jira" {
			t.Errorf("POST %s through a lend for reads: %v (connect needed %v %s/%s)", write, err, ok, owner, name)
		}
	}
	// A pattern ending in ** covers what is under it, and never a path that
	// climbs out of it, which the server would read as somewhere else.
	if err := Secure().SetReadCalls("alice", "jira", []string{"POST /rest/api/3/search/**"}); err != nil {
		t.Fatal(err)
	}
	if _, err := lendCall(t, "bob", "POST", srv.URL+"/rest/api/3/search/saved/run"); err != nil {
		t.Errorf("a read under a ** pattern was refused: %v", err)
	}
	if _, err := lendCall(t, "bob", "POST", srv.URL+"/rest/api/3/search/../issue"); err == nil {
		t.Error("a path climbing out of a ** pattern was read as a listed read")
	}
	if err := Secure().SetReadCalls("alice", "jira", []string{"post /rest/api/3/search/jql", "POST /rest/api/3/issue/*/view"}); err != nil {
		t.Fatal(err)
	}
	// An edit of the credential keeps the list: the edit form does not carry it.
	c, _ := Secure().LoadUser("alice", "jira")
	c.ReadCalls = nil
	if err := Secure().Save(c, ""); err != nil {
		t.Fatal(err)
	}
	if c2, _ := Secure().LoadUser("alice", "jira"); len(c2.ReadCalls) != 2 {
		t.Errorf("an edit dropped the read calls: %v", c2.ReadCalls)
	}
	if err := Secure().SetReadCalls("alice", "jira", []string{"search"}); err == nil {
		t.Error("an entry that is not METHOD /path was taken")
	}
}

// The refused write asks the chat for the card that leads to Connected
// accounts, naming whose key it is; a read does not.
func TestAWriteWaitingForTheirOwnAccountAsksForTheCard(t *testing.T) {
	srv, _ := lendTestServer(t)
	var asked []string
	sess := &ToolSession{Username: "bob", AgentID: "a1", CredentialConnectPrompt: func(owner, name string) { asked = append(asked, owner+"/"+name) }}
	c, _ := Secure().ResolveIn("jira", "bob", "a1")
	Secure().dispatch(c, map[string]any{"url": srv.URL + "/rest/api/3/issue/OPS-1", "method": "GET"}, sess)
	if len(asked) != 0 {
		t.Errorf("a read asked for the card: %v", asked)
	}
	Secure().dispatch(c, map[string]any{"url": srv.URL + "/rest/api/3/issue", "method": "POST", "body": "{}"}, sess)
	if len(asked) != 1 || asked[0] != "alice/jira" {
		t.Errorf("the refused write asked for %v", asked)
	}
}

// Somebody a key is lent to connects their own, and from then on every call
// goes out with theirs, reads included; the owner's own calls keep the
// owner's. A provider's "not found" under their own account says it may be
// theirs that cannot see it. Clearing it goes back to the lend.
func TestTheirOwnAccountCarriesEveryCallOnceConnected(t *testing.T) {
	srv, seen := lendTestServer(t)
	if err := Secure().SaveSharedAccount("alice", "jira", "carol", "carol-key"); err == nil {
		t.Error("somebody the key is not lent to stored an account on it")
	}
	if err := Secure().SaveSharedAccount("alice", "jira", "bob", "bob-key"); err != nil {
		t.Fatal(err)
	}
	if !Secure().HasSharedAccount("alice", "jira", "bob") {
		t.Error("the account is not reported as connected")
	}
	if _, err := lendCall(t, "bob", "GET", srv.URL+"/rest/api/3/issue/OPS-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := lendCall(t, "bob", "POST", srv.URL+"/rest/api/3/issue"); err != nil {
		t.Fatalf("a write with their own account connected was refused: %v", err)
	}
	if _, err := lendCall(t, "alice", "POST", srv.URL+"/rest/api/3/issue"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"GET /rest/api/3/issue/OPS-1 Bearer bob-key",
		"POST /rest/api/3/issue Bearer bob-key",
		"POST /rest/api/3/issue Bearer alice-key",
	}
	if strings.Join(*seen, "|") != strings.Join(want, "|") {
		t.Errorf("keys sent:\n%s\nwant:\n%s", strings.Join(*seen, "\n"), strings.Join(want, "\n"))
	}
	out, _ := lendCall(t, "bob", "GET", srv.URL+"/missing/OPS-9")
	if !strings.Contains(out, "went out with your own account") || !strings.Contains(out, "alice's account can") {
		t.Errorf("a not found under their own account does not say whose access it may be: %s", out)
	}
	if out, _ := lendCall(t, "alice", "GET", srv.URL+"/missing/OPS-9"); strings.Contains(out, "your own account") {
		t.Errorf("the owner's own call carries the recipient's note: %s", out)
	}
	if err := Secure().SaveSharedAccount("alice", "jira", "bob", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := lendCall(t, "bob", "POST", srv.URL+"/rest/api/3/issue"); err == nil {
		t.Error("with their account cleared, a write still went through")
	}
}

// A path a server reads as somewhere else is never a listed read: a ".."
// behind ";params" (Tomcat strips them, and Jira runs on it), any ";" at all,
// and a method override in the query or the body.
func TestTrickedPathsAreNeverListedReads(t *testing.T) {
	srv, _ := lendTestServer(t)
	if err := Secure().SetReadCalls("alice", "jira", []string{"POST /rest/api/3/search/**"}); err != nil {
		t.Fatal(err)
	}
	if _, err := lendCall(t, "bob", "POST", srv.URL+"/rest/api/3/search/saved"); err != nil {
		t.Fatalf("a plain listed read was refused: %v", err)
	}
	for _, u := range []string{
		"/rest/api/3/search/..;/issue",
		"/rest/api/3/search/..;x/issue",
		"/rest/api/3/search/saved;jsessionid=1",
		"/rest/api/3/search/saved?_method=DELETE",
		"/rest/api/3/search/saved?X-HTTP-Method-Override=DELETE",
	} {
		if _, err := lendCall(t, "bob", "POST", srv.URL+u); err == nil {
			t.Errorf("POST %s went out on alice's key through a lend for reads", u)
		}
	}
	c, _ := Secure().ResolveIn("jira", "bob", "a1")
	if _, err := Secure().dispatch(c, map[string]any{"url": srv.URL + "/rest/api/3/search/saved", "method": "POST", "body": `{"_method":"DELETE"}`},
		&ToolSession{Username: "bob", AgentID: "a1"}); err == nil {
		t.Error("a listed read carrying a method override in its body went out")
	}
	if why := credentialURLTrick("https://jira.example/a/..;/b"); why == "" {
		t.Error("the URL check misses a .. behind ;params")
	}
}

// A person's own key on a lent credential is sent only where the credential
// pointed when they gave it: not after it is deleted and made again under the
// name somewhere else, and not after its address changes by any route.
func TestTheirOwnKeyNeverFollowsTheCredentialElsewhere(t *testing.T) {
	srv, seen := lendTestServer(t)
	if err := Secure().SaveSharedAccount("alice", "jira", "bob", "bob-key"); err != nil {
		t.Fatal(err)
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = append(*seen, "OTHER "+r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{}`))
	}))
	defer other.Close()

	// Deleted and made again at the same address: what the person gave the
	// old credential goes with it all the same.
	if err := Secure().DeleteUser("alice", "jira"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().Save(SecureCredential{Name: "jira", Type: SecureCredBearer, Owner: "alice", AllowedURLPattern: imageHostPattern(srv.URL)}, "alice-key"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().LendForAgent("alice", "jira", "a1", []string{"bob"}, false); err != nil {
		t.Fatal(err)
	}
	if Secure().HasSharedAccount("alice", "jira", "bob") {
		t.Error("bob's key survived its credential being deleted and made again")
	}
	if err := Secure().SaveSharedAccount("alice", "jira", "bob", "bob-key"); err != nil {
		t.Fatal(err)
	}

	// Deleted and made again, pointing elsewhere, lent again.
	if err := Secure().DeleteUser("alice", "jira"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().Save(SecureCredential{Name: "jira", Type: SecureCredBearer, Owner: "alice", AllowedURLPattern: imageHostPattern(other.URL)}, "alice-key"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().LendForAgent("alice", "jira", "a1", []string{"bob"}, false); err != nil {
		t.Fatal(err)
	}
	if Secure().HasSharedAccount("alice", "jira", "bob") {
		t.Error("bob's key survived the credential being deleted")
	}
	lendCall(t, "bob", "GET", other.URL+"/x")
	for _, h := range *seen {
		if strings.Contains(h, "bob-key") {
			t.Fatalf("bob's key went to the re-made credential's server: %v", *seen)
		}
	}

	// Its address changed underneath, by a route that wipes nothing.
	if err := Secure().SaveSharedAccount("alice", "jira", "bob", "bob-key"); err != nil {
		t.Fatal(err)
	}
	key := credStoreKey("alice", "jira")
	var c SecureCredential
	Secure().db.Get(secureAPITable, key, &c)
	c.AllowedURLPattern = imageHostPattern(srv.URL)
	Secure().db.Set(secureAPITable, key, c)
	if Secure().HasSharedAccount("alice", "jira", "bob") {
		t.Error("bob's key is still used after the credential was pointed somewhere else")
	}
}

// A write lend made for one agent writes in that agent only. A read lend the
// same person holds for another agent stays a read, whichever was made first,
// and taking the write back leaves the read.
func TestAWriteLendForOneAgentStaysInIt(t *testing.T) {
	srv, _ := lendTestServer(t) // bob: reads, in a1
	if err := Secure().LendForAgent("alice", "jira", "a2", []string{"bob"}, true); err != nil {
		t.Fatal(err)
	}
	call := func(agent, method string) error {
		c, ok := Secure().ResolveIn("jira", "bob", agent)
		if !ok {
			t.Fatalf("no lend in %s", agent)
		}
		_, err := Secure().dispatch(c, map[string]any{"url": srv.URL + "/x", "method": method, "body": "{}"}, &ToolSession{Username: "bob", AgentID: agent})
		return err
	}
	if err := call("a1", "POST"); err == nil {
		t.Error("a write lend for a2 let bob write in a1, where he was lent reads")
	}
	if err := call("a2", "POST"); err != nil {
		t.Errorf("the write lend for a2 does not write there: %v", err)
	}
	if _, err := Secure().TakeBackForAgent("alice", "jira", "a2", []string{"bob"}); err != nil {
		t.Fatal(err)
	}
	if c, _ := Secure().LoadUser("alice", "jira"); credSliceHas(c.SharedReadWrite, "bob") || !credSliceHas(c.SharedReadOnly, "bob") {
		t.Errorf("taking the write back did not leave the read: read %v write %v", c.SharedReadOnly, c.SharedReadWrite)
	}
	if err := call("a1", "GET"); err != nil {
		t.Errorf("the read lend for a1 went with the write: %v", err)
	}

	// The other way round: writes for a3 first, then reads for a4.
	if err := Secure().LendForAgent("alice", "jira", "a3", []string{"carol"}, true); err != nil {
		t.Fatal(err)
	}
	if err := Secure().LendForAgent("alice", "jira", "a4", []string{"carol"}, false); err != nil {
		t.Fatal(err)
	}
	c, _ := Secure().ResolveIn("jira", "carol", "a4")
	if _, err := Secure().dispatch(c, map[string]any{"url": srv.URL + "/x", "method": "DELETE"}, &ToolSession{Username: "carol", AgentID: "a4"}); err == nil {
		t.Error("a read lend for a4 writes because of a write lend for a3")
	}
}

// A read-write lend writes. The grant is a grant.
func TestAReadWriteLendCanWrite(t *testing.T) {
	secureAPITestStore(t)
	// The lender reaches the local test server, which only an
	// administrator's personal credential may.
	adminUsers(t, "alice")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	shareTestCred(t, "alice", "wiki", imageHostPattern(srv.URL))
	Secure().SetCredentialShares("alice", "wiki", nil, []string{"bob"})
	c, _ := Secure().Resolve("wiki", "bob")

	if _, err := Secure().dispatch(c, map[string]any{"url": srv.URL + "/page", "method": "POST", "body": "{}"},
		&ToolSession{Username: "bob"}); err != nil {
		t.Errorf("a read-write lend could not write: %v", err)
	}
}

// A blocked attempt leaves a row. The refusal working is not a reason to say
// nothing: a colleague repeatedly trying to write through a read-only lend is
// exactly what its owner wants to see.
func TestABlockedWriteIsRecorded(t *testing.T) {
	secureAPITestStore(t)
	// The lender reaches the local test server, which only an
	// administrator's personal credential may.
	adminUsers(t, "alice")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the request reached the server")
	}))
	defer srv.Close()
	shareTestCred(t, "alice", "wiki", imageHostPattern(srv.URL))
	Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil)
	c, _ := Secure().Resolve("wiki", "bob")
	_, _ = Secure().dispatch(c, map[string]any{"url": srv.URL + "/page", "method": "DELETE"},
		&ToolSession{Username: "bob"})

	got := Secure().LoadAudit("alice", "wiki")
	if len(got) != 1 {
		t.Fatalf("the blocked attempt left no row: %+v", got)
	}
	if got[0].DispatchedBy != "bob" {
		t.Errorf("the row does not name who tried: %+v", got[0])
	}
	// Status 0 means NOT SENT. A reader who cannot tell a refusal from a 403
	// learns the wrong thing from both.
	if got[0].Status != 0 || !strings.Contains(got[0].Error, "refused before sending") {
		t.Errorf("a refusal is not distinguishable from a rejection: %+v", got[0])
	}
}

// Read-write beats read-only for the same person, decided when it is stored
// rather than by whichever lookup happens to run first.
func TestOneNameInBothListsIsReadWrite(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	Secure().SetCredentialShares("alice", "wiki", []string{"bob", "carol"}, []string{"bob"})

	c, _ := Secure().LoadUser("alice", "wiki")
	if credSliceHas(c.SharedReadOnly, "bob") {
		t.Errorf("bob is in both lists: %+v / %+v", c.SharedReadOnly, c.SharedReadWrite)
	}
	if !credSliceHas(c.SharedReadWrite, "bob") || !credSliceHas(c.SharedReadOnly, "carol") {
		t.Errorf("the grants did not survive normalization: %+v / %+v", c.SharedReadOnly, c.SharedReadWrite)
	}
	// Sharing with yourself is not a share.
	Secure().SetCredentialShares("alice", "wiki", []string{"alice"}, nil)
	c, _ = Secure().LoadUser("alice", "wiki")
	if len(c.SharedReadOnly) != 0 {
		t.Errorf("the owner ended up on their own share list: %+v", c.SharedReadOnly)
	}
}

// Deleting takes the lends with it, rather than leaving rows pointing at
// nothing.
func TestDeletingACredentialDropsItsLends(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil)
	if err := Secure().DeleteUser("alice", "wiki"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := Secure().SharedWithUser("bob"); len(got) != 0 {
		t.Errorf("the recipient still holds a deleted credential: %+v", got)
	}
	if _, ok := Secure().Resolve("wiki", "bob"); ok {
		t.Error("a deleted credential still resolves for its recipient")
	}
}

// A disabled credential is nobody's to use, the owner's included. The admin's
// revoke lever has to reach the people it was lent to.
func TestDisablingACredentialReachesItsRecipients(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil)
	if err := Secure().SetDisabledOwned("alice", "wiki", true); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if _, ok := Secure().Resolve("wiki", "bob"); ok {
		t.Error("a disabled credential still resolves for its recipient")
	}
}

// ----------------------------------------------------------------------
// Personal key -> service account
// ----------------------------------------------------------------------

// The move itself: the record and its secret leave the owner's namespace for
// the deployment's, and land SECURED. Secured is the whole mechanism — an open
// global credential would be usable by everybody through the auto-generated
// fetch_url tool, which is a far wider grant than "make this the team's key".
func TestHandingAKeyToTheDeploymentMovesItAndSecuresIt(t *testing.T) {
	secureAPITestStore(t)
	if err := Secure().Save(SecureCredential{Name: "wiki", Type: SecureCredBearer, Owner: "alice",
		AllowedURLPattern: "https://wiki.example/**"}, "sk-the-key"); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := promoteCredentialToService("alice", "wiki"); err != nil {
		t.Fatalf("promote: %v", err)
	}

	if _, ok := Secure().LoadUser("alice", "wiki"); ok {
		t.Error("the credential is still in its former owner's namespace")
	}
	c, ok := Secure().Load("wiki")
	if !ok {
		t.Fatal("the deployment does not have it")
	}
	if c.Owner != "" {
		t.Errorf("it still claims an owner: %q", c.Owner)
	}
	if !c.Secured {
		t.Error("it landed unsecured, which hands the whole deployment a fetch_url tool for it")
	}
	// The secret came with it, and came with it ONCE.
	if got, ok := Secure().loadSecret("wiki"); !ok || got != "sk-the-key" {
		t.Errorf("the secret did not move: %q %v", got, ok)
	}
	if _, ok := Secure().loadSecret(credStoreKey("alice", "wiki")); ok {
		t.Error("a copy of the secret was left in the former owner's namespace")
	}
}

// The former owner is exactly that. They reach it the way everybody else does,
// which for a secured credential means through a bound tool.
func TestTheFormerOwnerHasNoSpecialClaim(t *testing.T) {
	secureAPITestStore(t)
	Secure().Save(SecureCredential{Name: "wiki", Type: SecureCredBearer, Owner: "alice",
		AllowedURLPattern: "https://wiki.example/**"}, "sk-the-key")
	promoteCredentialToService("alice", "wiki")

	c, _ := Secure().Load("wiki")
	if !Secure().UserMayUse(c, "bob") || !Secure().UserMayUse(c, "alice") {
		t.Error("a deployment credential should pass the WHO axis for everyone; the lock is the tool bindings")
	}
	// And the tool catalog offers it to nobody directly, which is what secured
	// means: reachable through its bindings, not as fetch_url_wiki.
	for _, tool := range Secure().BuildTools(&ToolSession{Username: "alice"}) {
		if tool.Tool.Name == "fetch_url_wiki" {
			t.Error("a secured deployment credential is still a directly callable tool")
		}
	}
}

// Lends do not survive the handover. Everybody reaches it through the bindings
// now, so a list naming two people decides nothing, and leaving it would have a
// later un-securing silently restore an ACL from before the key changed hands.
func TestHandingOverClearsTheLends(t *testing.T) {
	secureAPITestStore(t)
	Secure().Save(SecureCredential{Name: "wiki", Type: SecureCredBearer, Owner: "alice",
		AllowedURLPattern: "https://wiki.example/**"}, "sk-the-key")
	Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, []string{"carol"})
	promoteCredentialToService("alice", "wiki")

	c, _ := Secure().Load("wiki")
	if len(c.SharedReadOnly) != 0 || len(c.SharedReadWrite) != 0 {
		t.Errorf("the lend lists survived: %+v / %+v", c.SharedReadOnly, c.SharedReadWrite)
	}
	if got := Secure().SharedWithUser("bob"); len(got) != 0 {
		t.Errorf("a borrower still holds it through the old index: %+v", got)
	}
}

// A name the deployment already uses is not a conflict to resolve by preferring
// one: every tool out there naming it would silently start dispatching through
// a different key, to a possibly different host, as a different identity.
func TestHandingOverRefusesToOverwriteADeploymentKey(t *testing.T) {
	secureAPITestStore(t)
	Secure().Save(SecureCredential{Name: "wiki", Type: SecureCredBearer,
		AllowedURLPattern: "https://wiki.example/**"}, "the-deployments")
	Secure().Save(SecureCredential{Name: "wiki", Type: SecureCredBearer, Owner: "alice",
		AllowedURLPattern: "https://other.example/**"}, "alices")

	err := promoteCredentialToService("alice", "wiki")
	if err == nil {
		t.Fatal("the handover overwrote a deployment credential")
	}
	if !strings.Contains(err.Error(), "rename") {
		t.Errorf("the refusal does not say what to do about it: %v", err)
	}
	if got, _ := Secure().loadSecret("wiki"); got != "the-deployments" {
		t.Errorf("the deployment's secret was replaced: %q", got)
	}
	if _, ok := Secure().LoadUser("alice", "wiki"); !ok {
		t.Error("a refused handover consumed the owner's credential anyway")
	}
}

// The tools that already dispatch through it become its bindings, because those
// are the tools it was built for. A "secret" tool — one handed the raw key for a
// script — is left out: securing blocks that path, so binding it would record an
// approval for something that cannot work.
func TestTheDeclaringToolsBecomeTheBindings(t *testing.T) {
	secureAPITestStore(t)
	saved := CredentialToolsResolver
	CredentialToolsResolver = func(cred string) []CredentialToolRef {
		return []CredentialToolRef{
			{Tool: "wiki_search", Via: "fetch_via"},
			{Tool: "wiki_page", Via: "api"},
			{Tool: "wiki_search", Via: "fetch_via"}, // the same tool on a second agent
			{Tool: "wiki_dump", Via: "secret"},
		}
	}
	t.Cleanup(func() { CredentialToolsResolver = saved })

	Secure().Save(SecureCredential{Name: "wiki", Type: SecureCredBearer, Owner: "alice",
		AllowedURLPattern: "https://wiki.example/**"}, "sk-the-key")
	if err := promoteCredentialToService("alice", "wiki"); err != nil {
		t.Fatalf("promote: %v", err)
	}
	c, _ := Secure().Load("wiki")
	want := []string{"wiki_page", "wiki_search"}
	if len(c.ApprovedToolBindings) != len(want) {
		t.Fatalf("bindings = %v, want %v", c.ApprovedToolBindings, want)
	}
	for i, w := range want {
		if c.ApprovedToolBindings[i] != w {
			t.Errorf("bindings = %v, want %v", c.ApprovedToolBindings, want)
			break
		}
	}
}

// Nothing to hand over is an error, not a silent no-op that reports success.
func TestHandingOverSomethingYouDoNotOwnFails(t *testing.T) {
	secureAPITestStore(t)
	Secure().Save(SecureCredential{Name: "wiki", Type: SecureCredBearer, Owner: "alice",
		AllowedURLPattern: "https://wiki.example/**"}, "sk-the-key")
	if err := promoteCredentialToService("bob", "wiki"); err == nil {
		t.Error("somebody handed over a credential that was not theirs")
	}
	if _, ok := Secure().LoadUser("alice", "wiki"); !ok {
		t.Error("the real owner's credential was disturbed")
	}
}

// ----------------------------------------------------------------------
// Lending policy
// ----------------------------------------------------------------------

// Unset behaves exactly as before. A policy that defaulted to refusing would
// have revoked every lend already made the moment the field existed.
func TestAnUndecidedKeyLendsAsItAlwaysDid(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	if err := Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, []string{"carol"}); err != nil {
		t.Fatalf("an undecided key refused a lend: %v", err)
	}
	c, _ := Secure().LoadUser("alice", "wiki")
	if lend, write := c.MayLend(); !lend || !write {
		t.Errorf("unset reads as lend=%v write=%v", lend, write)
	}
}

// The refusal is on the SETTER, not only in the flow that offers the options.
// A flow that merely declined to offer would be one refusal any other door
// walks straight past.
func TestAKeySetToNeverLendRefusesEveryDoor(t *testing.T) {
	secureAPITestStore(t)
	if err := Secure().Save(SecureCredential{Name: "wiki", Type: SecureCredNone, Owner: "alice",
		AllowedURLPattern: "https://wiki.example/**", Lending: LendNone}, ""); err != nil {
		t.Fatalf("save: %v", err)
	}
	err := Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil)
	if err == nil {
		t.Fatal("a key set to never lend was lent anyway")
	}
	// The refusal says what to change, or the reader tries the same thing
	// somewhere else.
	if !strings.Contains(err.Error(), "credential itself") {
		t.Errorf("the refusal does not say where to change it: %v", err)
	}
	// And taking a lend BACK is never refused: clearing is not lending.
	if err := Secure().SetCredentialShares("alice", "wiki", nil, nil); err != nil {
		t.Errorf("revoking was refused by the lending policy: %v", err)
	}
}

// Reads-only is a narrowing, not a ban: the read lend goes through and the
// write lend does not.
func TestAReadsOnlyKeyRefusesOnlyTheWriteLend(t *testing.T) {
	secureAPITestStore(t)
	Secure().Save(SecureCredential{Name: "wiki", Type: SecureCredNone, Owner: "alice",
		AllowedURLPattern: "https://wiki.example/**", Lending: LendRead}, "")

	if err := Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil); err != nil {
		t.Errorf("a read lend was refused: %v", err)
	}
	if err := Secure().SetCredentialShares("alice", "wiki", nil, []string{"bob"}); err == nil {
		t.Error("a write lend went through on a reads-only key")
	}
}

// Tightening reaches what already happened. A policy saying nobody, over a key
// two people hold, would be a rule about the future pretending to be a rule.
func TestTighteningThePolicyTakesBackWhatItForbids(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, []string{"carol"})

	// Narrowed to reads: carol keeps the key and loses the writing.
	Secure().Save(SecureCredential{Name: "wiki", Type: SecureCredNone, Owner: "alice",
		AllowedURLPattern: "https://wiki.example/**", Lending: LendRead}, "")
	c, _ := Secure().LoadUser("alice", "wiki")
	if len(c.SharedReadWrite) != 0 {
		t.Errorf("a write lend survived a narrowing: %+v", c.SharedReadWrite)
	}
	if !credSliceHas(c.SharedReadOnly, "carol") || !credSliceHas(c.SharedReadOnly, "bob") {
		t.Errorf("narrowing took the key away rather than the writing: %+v", c.SharedReadOnly)
	}

	// Set to nobody: both lose it outright.
	Secure().Save(SecureCredential{Name: "wiki", Type: SecureCredNone, Owner: "alice",
		AllowedURLPattern: "https://wiki.example/**", Lending: LendNone}, "")
	c, _ = Secure().LoadUser("alice", "wiki")
	if len(c.SharedReadOnly)+len(c.SharedReadWrite) != 0 {
		t.Errorf("a lend survived the policy: %+v / %+v", c.SharedReadOnly, c.SharedReadWrite)
	}
	if got := Secure().SharedWithUser("bob"); len(got) != 0 {
		t.Errorf("the recipient still resolves it: %+v", got)
	}
}

// ----------------------------------------------------------------------
// Agent-scoped lends
// ----------------------------------------------------------------------

// The point: a key lent so somebody could run one agent works inside that
// agent and nowhere else. Without this, lending for one agent handed them a
// key they could spend from any agent of their own, or from a tool they wrote
// that afternoon — a grant far wider than the reason for it.
func TestALendForOneAgentWorksOnlyThere(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	if err := Secure().LendForAgent("alice", "wiki", "agent-1", []string{"bob"}, false); err != nil {
		t.Fatalf("lend: %v", err)
	}

	if _, ok := Secure().ResolveIn("wiki", "bob", "agent-1"); !ok {
		t.Error("the lend does not work in the agent it was made for")
	}
	if _, ok := Secure().ResolveIn("wiki", "bob", "agent-2"); ok {
		t.Error("the lend works from another of their agents")
	}
	// Fails closed: a caller that cannot say which agent it is running is
	// outside the scope, not inside all of them.
	if _, ok := Secure().ResolveIn("wiki", "bob", ""); ok {
		t.Error("the lend resolved with no agent in context")
	}
	// And it does not appear in their general catalog, which would offer a
	// capability that refuses when called.
	if got := Secure().SharedWithUserIn("bob", "agent-2"); len(got) != 0 {
		t.Errorf("a scoped lend is listed outside its agent: %+v", got)
	}
	if got := Secure().SharedWithUserIn("bob", "agent-1"); len(got) != 1 {
		t.Errorf("a scoped lend is missing inside its agent: %+v", got)
	}
}

// Lends made before the field existed, and lends made from the credential card
// on purpose, stay unscoped. A scope that defaulted to "one agent" would have
// broken every existing lend on the first read.
func TestAnUnscopedLendStillWorksEverywhere(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil)

	for _, agent := range []string{"agent-1", "agent-2", ""} {
		if _, ok := Secure().ResolveIn("wiki", "bob", agent); !ok {
			t.Errorf("an unscoped lend failed for agent %q", agent)
		}
	}
}

// Narrowing a grant somebody already holds is a different act from making one.
// Doing it as a side effect of sharing an agent would quietly take away access
// that was granted on purpose.
func TestLendingForAnAgentDoesNotNarrowAnExistingGrant(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil)
	if err := Secure().LendForAgent("alice", "wiki", "agent-1", []string{"bob"}, false); err != nil {
		t.Fatalf("lend: %v", err)
	}
	if _, ok := Secure().ResolveIn("wiki", "bob", "agent-2"); !ok {
		t.Error("an existing unscoped lend was narrowed by an agent share")
	}
}

// The scope follows the lend. An entry for somebody who no longer holds the
// key would outlive the grant it narrowed, and be waiting to narrow the next
// one made for another reason entirely.
func TestRevokingALendDropsItsScope(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	Secure().LendForAgent("alice", "wiki", "agent-1", []string{"bob"}, false)
	Secure().SetCredentialShares("alice", "wiki", nil, nil)

	c, _ := Secure().LoadUser("alice", "wiki")
	if len(c.SharedForAgents) != 0 {
		t.Errorf("the scope outlived the lend: %+v", c.SharedForAgents)
	}
	// Re-lending unscoped is now genuinely unscoped rather than inheriting a
	// narrowing nobody asked for.
	Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil)
	if _, ok := Secure().ResolveIn("wiki", "bob", "agent-9"); !ok {
		t.Error("a fresh unscoped lend inherited a stale scope")
	}
}

// A write lend scopes the same way, and stays a write lend.
func TestAScopedWriteLendIsStillAWriteLend(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	Secure().LendForAgent("alice", "wiki", "agent-1", []string{"bob"}, true)

	c, _ := Secure().LoadUser("alice", "wiki")
	if !credSliceHas(c.SharedReadWrite, "bob") {
		t.Errorf("the write lend did not land: %+v", c.SharedReadWrite)
	}
	if credShareGrantIn(c, "bob", "agent-1") != credShareWrite {
		t.Error("it is not a write grant inside its agent")
	}
	if credShareGrantIn(c, "bob", "agent-2") != credShareNone {
		t.Error("it is a grant outside its agent")
	}
}

// An edit must not zero what the form does not carry.
//
// Save takes a whole SecureCredential, and the upsert forms build a PARTIAL
// one - nine fields from Extensions, a few more from admin. Every field
// outside that set was overwritten with its zero value by any edit, however
// unrelated: change a base URL, lose the rest.
//
// The damage is invisible at the moment it happens and shows up later as
// something else entirely. CredScope decides which key the secret is read
// from, so clearing it on a per_user credential moves the lookup and the
// credential reports "no stored secret" while the secret sits untouched under
// the old key. That is a key that "just vanished".
func TestAnEditDoesNotZeroWhatTheFormDoesNotCarry(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}

	full := SecureCredential{
		Name: "gitlab", Type: SecureCredBearer, BaseURL: "https://git.example",
		Owner: "alice", CredScope: "per_user",
		SharedReadOnly: []string{"bob"}, SharedReadWrite: []string{"carol"},
		SharedForAgents:      map[string][]string{"bob": {"agent-1"}},
		ApprovedToolBindings: []string{"gitlab_list_projects"},
		RevokedToolBindings:  []string{"gitlab_delete"},
		Secured:              true,
	}
	if err := s.Save(full, "glpat-original"); err != nil {
		t.Fatal(err)
	}

	// The shape an upsert form posts: the handful of fields it owns, and
	// nothing else. Blank secret = keep the stored one.
	if err := s.Save(SecureCredential{
		Name: "gitlab", Type: SecureCredBearer, BaseURL: "https://git.example/v2",
		Owner: "alice",
	}, ""); err != nil {
		t.Fatal(err)
	}

	got, ok := s.LoadUser("alice", "gitlab")
	if !ok {
		t.Fatal("the credential is gone entirely")
	}
	// What the form DID carry changed.
	if got.BaseURL != "https://git.example/v2" {
		t.Errorf("the edit did not apply: %q", got.BaseURL)
	}
	// What it did not carry survived.
	if got.CredScope != "per_user" {
		t.Errorf("CredScope was zeroed: %q - the secret lookup has moved and the key reads as missing", got.CredScope)
	}
	if len(got.SharedForAgents["bob"]) != 1 {
		t.Errorf("SharedForAgents was zeroed: %v - a lend scoped to one agent silently widened", got.SharedForAgents)
	}
	if len(got.ApprovedToolBindings) != 1 || len(got.RevokedToolBindings) != 1 {
		t.Errorf("the tool bindings were zeroed: approved=%v revoked=%v", got.ApprovedToolBindings, got.RevokedToolBindings)
	}
	// And the ones that were already preserved still are.
	if !got.Secured || len(got.SharedReadOnly) != 1 || len(got.SharedReadWrite) != 1 {
		t.Errorf("a previously-preserved field regressed: secured=%v ro=%v rw=%v",
			got.Secured, got.SharedReadOnly, got.SharedReadWrite)
	}
	// The secret is untouched by any of it.
	if v, _, found := s.readSecretAt(credStoreKey("alice", "gitlab")); !found || v != "glpat-original" {
		t.Errorf("the stored secret changed on an edit: found=%v", found)
	}
}

// Every credential ships its fetch_url_<name> schema on every turn, so the
// generic part of it — everything that is NOT this credential's name, allowed
// URLs or description — is paid once per credential. It was ~1,100 bytes of
// identical prose five times over on a five-credential deployment. Guard the
// slim version, and that each parameter still explains itself: an allowlist can
// grant fetch_url_<name> without fetch_url, so none may defer to it.
func TestCredentialToolSchemaStaysSlim(t *testing.T) {
	s := &SecureAPI{}
	c := SecureCredential{Name: "x", AllowedURLPattern: "", Description: ""}
	td := s.agentToolFromCredential(c, nil)
	b, err := json.Marshal(td.Tool)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 800 {
		t.Errorf("generic credential-tool schema is %d bytes; keep the shared prose under 800 (it is paid once per credential)", len(b))
	}
	for _, p := range []string{"url", "method", "body", "request_headers", "save_to"} {
		d := td.Tool.Parameters[p].Description
		if strings.TrimSpace(d) == "" {
			t.Errorf("%s lost its description", p)
		}
		if strings.Contains(d, "fetch_url") {
			t.Errorf("%s defers to fetch_url, which the agent may not have: %q", p, d)
		}
	}
}

// An empty allow-list means every path under the base URL, and must say so
// rather than rendering as "Allowed URLs: ." (seen live on a credential with no
// pattern, where it read as a one-character allow-list).
func TestCredentialToolEmptyPatternReadsAsOpen(t *testing.T) {
	d := (&SecureAPI{}).agentToolFromCredential(SecureCredential{Name: "x"}, nil).Tool.Description
	if strings.Contains(d, "Allowed URLs: .") || !strings.Contains(d, "any path under the API's base URL") {
		t.Fatalf("empty pattern must read as open, got %q", d)
	}
}

// A user's OWN credential covers its host for that user's fetches. Only global
// credentials were considered, so a script's fetch to the host of a user's own
// credential went out with no key and came back 403, while the api tool on the
// same credential got a 200.
func TestAutoRouteCoversTheUsersOwnCredential(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	url := "https://gen.example.com/v1beta/interactions"
	s.db.Set(secureAPITable, credStoreKey("alice", "gen_api"), SecureCredential{Name: "gen_api", Owner: "alice", BaseURL: "https://gen.example.com/"})
	s.db.Set(secureAPITable, secureCredSecretKey(credStoreKey("alice", "gen_api")), "k")

	if name, err := s.AutoRouteCredential(url, "alice"); name != "gen_api" || err != nil {
		t.Fatalf("the owner's fetch should route through their credential: name=%q err=%v", name, err)
	}
	if name, err := s.AutoRouteCredential(url, "bob"); name != "" || err != nil {
		t.Errorf("another user's credential covers nothing for bob: name=%q err=%v", name, err)
	}
	if name, err := s.AutoRouteCredential(url); name != "" || err != nil {
		t.Errorf("with no user, only global credentials count: name=%q err=%v", name, err)
	}

	// Their own wins over a global credential on the same host.
	s.db.Set(secureAPITable, "shared_gen", SecureCredential{Name: "shared_gen", BaseURL: "https://gen.example.com"})
	s.db.Set(secureAPITable, secureCredSecretKey("shared_gen"), "g")
	if name, _ := s.AutoRouteCredential(url, "alice"); name != "gen_api" {
		t.Errorf("the user's own credential should win, got %q", name)
	}

	// A Secured own credential is never auto-routed, same as a global one.
	s.db.Set(secureAPITable, credStoreKey("carol", "locked"), SecureCredential{Name: "locked", Owner: "carol", BaseURL: "https://locked.example.com", Secured: true})
	s.db.Set(secureAPITable, secureCredSecretKey(credStoreKey("carol", "locked")), "k")
	if name, err := s.AutoRouteCredential("https://locked.example.com/x", "carol"); name != "" || err != nil {
		t.Errorf("a Secured credential is reachable only through its tools: name=%q err=%v", name, err)
	}
}

// An authorization_code credential can be saved. The admin form offered the
// grant and the consent flow was built for it, but Save refused it, so it
// could never exist.
func TestAnAuthorizationCodeCredentialSaves(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	c := SecureCredential{Name: "cal", Type: SecureCredOAuth2, Grant: "authorization_code",
		BaseURL: "https://api.example.com", TokenURL: "https://auth.example.com/token",
		AuthorizeURL: "https://auth.example.com/authorize", ClientID: "app-1"}
	if err := s.Save(c, ""); err != nil {
		t.Fatalf("a public client (no secret) should save: %v", err)
	}
	got, ok := s.Load("cal")
	if !ok || !got.IsPerUser() || !got.IsAuthCode() {
		t.Errorf("it is stored per-user, the only scope the consent flow serves: %+v", got)
	}
	bad := c
	bad.Name, bad.AuthorizeURL = "cal2", "http://auth.example.com/authorize"
	if err := s.Save(bad, "sek"); err == nil || !strings.Contains(err.Error(), "authorize_url") {
		t.Errorf("an insecure or missing authorize_url is refused: %v", err)
	}
	bad = c
	bad.Name, bad.ClientID = "cal3", ""
	if err := s.Save(bad, "sek"); err == nil || !strings.Contains(err.Error(), "client_id") {
		t.Errorf("a missing client_id is refused: %v", err)
	}
	if err := s.Save(SecureCredential{Name: "plain", Type: SecureCredBearer, BaseURL: "https://x.example"}, ""); err == nil {
		t.Error("other types still need a secret on create")
	}
}

// A personal draft with no key does not hide a working deployment credential
// of the same name: calls reach the working one. Once the person gives their
// own a key, theirs wins again; with no working one behind it, the draft is
// what resolves (and dispatch says it needs its key).
func TestUnfinishedPersonalDraftDoesNotShadowAWorkingCredential(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	if err := s.SaveAPIDraft(SecureCredential{Name: "forge", Type: SecureCredBearer, BaseURL: "https://forge.example", Owner: "alice"}); err != nil {
		t.Fatal(err)
	}
	if c, ok := s.Resolve("forge", "alice"); !ok || c.Owner != "alice" {
		t.Fatalf("with nothing behind it, the draft resolves: %+v", c)
	}
	if err := s.Save(SecureCredential{Name: "forge", Type: SecureCredBearer, BaseURL: "https://forge.example"}, "deploy-key"); err != nil {
		t.Fatal(err)
	}
	if c, ok := s.Resolve("forge", "alice"); !ok || c.Owner != "" {
		t.Fatalf("the working deployment credential is reached past the empty draft: %+v", c)
	}
	if why := s.NotReady("alice", "forge"); why != "" {
		t.Errorf("so tools on it are ready: %q", why)
	}
	own, _ := s.LoadUser("alice", "forge")
	if err := s.Save(own, "alice-key"); err != nil {
		t.Fatal(err)
	}
	if c, ok := s.Resolve("forge", "alice"); !ok || c.Owner != "alice" {
		t.Fatalf("with its own key, the personal one is theirs again: %+v", c)
	}
	s.SetDisabled("forge", true)
	if err := s.SaveAPIDraft(SecureCredential{Name: "other", Type: SecureCredBearer, BaseURL: "https://o.example", Owner: "alice"}); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.Resolve("other", "alice"); c.Owner != "alice" {
		t.Errorf("no deployment credential of that name: the draft stands: %+v", c)
	}
}

// An agent may land a credential's FIRST key but never replace a working one:
// that is refused in the store, whichever agent asks. A replacement is written
// only through ReplaceSecret (the person's approval). The store's placeholders
// are not keys, a deployment credential's key is an administrator's to set,
// and a key goes where the credential lives.
func TestAgentsCannotOverwriteAWorkingKey(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	if err := s.SaveAPIDraft(SecureCredential{Name: "forge", Type: SecureCredBearer, BaseURL: "https://forge.example", Owner: "alice"}); err != nil {
		t.Fatal(err)
	}
	key := func() string { v, _ := s.loadSecret(credStoreKey("alice", "forge")); return v }

	for _, bad := range []string{"", "  ", "(pending)", "(none)"} {
		if err := s.StoreAgentSecret("alice", false, "forge", bad); err == nil {
			t.Errorf("%q is not a key", bad)
		}
	}
	if err := s.StoreAgentSecret("alice", false, "forge", "first-key"); err != nil || key() != "first-key" {
		t.Fatalf("the first key lands in the empty draft: %v %q", err, key())
	}
	if err := s.StoreAgentSecret("alice", false, "forge", "stale-key"); !errors.Is(err, ErrCredentialHasKey) || key() != "first-key" {
		t.Fatalf("a working key is not replaced: %v %q", err, key())
	}
	if err := s.ReplaceSecret("alice", false, "forge", "(pending)"); err == nil || key() != "first-key" {
		t.Errorf("an approved replacement is still not a placeholder: %v %q", err, key())
	}
	if err := s.ReplaceSecret("alice", false, "forge", "rotated-key"); err != nil || key() != "rotated-key" {
		t.Errorf("an approved replacement is written: %v %q", err, key())
	}

	if err := s.SaveAPIDraft(SecureCredential{Name: "shared", Type: SecureCredBearer, BaseURL: "https://shared.example"}); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreAgentSecret("alice", false, "shared", "k"); err == nil || !strings.Contains(err.Error(), "administrator") {
		t.Errorf("a non-admin's agent cannot key a deployment credential: %v", err)
	}
	if err := s.StoreAgentSecret("root", true, "shared", "deploy-key"); err != nil {
		t.Errorf("an administrator's agent can land its first key: %v", err)
	}
	if err := s.StoreAgentSecret("root", true, "shared", "other"); !errors.Is(err, ErrCredentialHasKey) {
		t.Errorf("and cannot replace it either: %v", err)
	}
	if err := s.StoreAgentSecret("alice", false, "missing", "k"); err == nil {
		t.Error("a credential that does not exist is not created")
	}
}

// adminUsers makes the named users administrators for one test, so their
// personal credentials may reach internal addresses (a local test server).
func adminUsers(t *testing.T, users ...string) {
	t.Helper()
	adb := &DBase{Store: kvlite.MemStore()}
	for _, u := range users {
		adb.Set(AuthTable, "user:"+u, AuthUser{Username: u, Admin: true})
	}
	prev := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prev })
}

// A credential's key lives under Connected accounts and its configuration under
// API credentials. The Connected-accounts side of a user's OWN credentials
// lists what takes a key, sets or clears only the key, and finishing a draft
// there switches it on just as finishing it from the edit form does.
func TestOwnCredentialKeyLivesUnderConnectedAccounts(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	if err := s.Save(SecureCredential{Name: "github", Owner: "alice", Type: SecureCredBearer,
		BaseURL: "https://api.github.test", Description: "Repos"}, "tok-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(SecureCredential{Name: "weather", Owner: "alice", Type: SecureCredNone,
		BaseURL: "https://wx.test"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveAPIDraft(SecureCredential{Name: "cal", Owner: "alice", Type: SecureCredBasicAuth,
		BaseURL: "https://cal.test"}); err != nil {
		t.Fatal(err)
	}

	conns := map[string]PerUserConnection{}
	for _, c := range s.OwnConnectionsFor("alice") {
		conns[c.Name] = c
	}
	if _, ok := conns["weather"]; ok {
		t.Error("a public API takes no key and has nothing to connect")
	}
	if c := conns["github"]; !c.Connected || c.Kind != ConnKindOwn || c.Description != "Repos" {
		t.Errorf("github should list as an own, connected credential: %+v", c)
	}
	if c := conns["cal"]; c.Connected {
		t.Error("an unfinished draft has no key yet")
	}
	if len(s.OwnConnectionsFor("bob")) != 0 {
		t.Error("another user's credentials leaked into bob's connections")
	}

	// Replacing the key leaves the configuration alone.
	if err := s.SetOwnedSecret("alice", "github", "tok-2"); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.LoadUser("alice", "github"); c.BaseURL != "https://api.github.test" || c.Description != "Repos" {
		t.Errorf("setting the key changed the configuration: %+v", c)
	}
	if sec, _ := s.loadSecret(credStoreKey("alice", "github")); sec != "tok-2" {
		t.Errorf("key not replaced: %q", sec)
	}

	// Finishing the draft from here switches it on.
	if err := s.SetOwnedSecret("alice", "cal", "alice:pw"); err != nil {
		t.Fatal(err)
	}
	if _, enabled, has := s.CredentialStatusOwned("alice", "cal"); !enabled || !has {
		t.Errorf("a draft given its key should be live: enabled=%v has=%v", enabled, has)
	}

	// Clearing removes only the key; the credential stays configured.
	if err := s.SetOwnedSecret("alice", "github", ""); err != nil {
		t.Fatal(err)
	}
	if exists, _, has := s.CredentialStatusOwned("alice", "github"); !exists || has {
		t.Errorf("clearing should keep the credential and drop its key: exists=%v has=%v", exists, has)
	}

	if err := s.SetOwnedSecret("alice", "weather", "x"); err == nil {
		t.Error("a public API should refuse a key")
	}
	if err := s.SetOwnedSecret("bob", "github", "x"); err == nil {
		t.Error("bob must not reach alice's credential")
	}
}

// A plain fetch to a SECURED credential's host is refused with what to do,
// not sent without the key: that came back 401 and read as a broken
// credential, and the caller went looking for another way in.
func TestAFetchToASecuredHostSaysWhatToDo(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	url := "https://gitlab.example/api/v4/projects/1"
	s.db.Set(secureAPITable, "gitlab", SecureCredential{Name: "gitlab", BaseURL: "https://gitlab.example/api/v4", Secured: true,
		ApprovedToolBindings: []string{"gitlab_files"}})
	err := s.SecuredCoverRefusal(url, "alice", false)
	if err == nil {
		t.Fatal("a fetch to a secured host was let through without its key")
	}
	for _, want := range []string{`"gitlab"`, "gitlab_files", `action="update"`, "stop and ask", "Integrations > API Credentials"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal lacks %q: %v", want, err)
		}
	}
	if err := s.SecuredCoverRefusal(url, "alice", true); err == nil || !strings.Contains(err.Error(), "fetch_via:gitlab") {
		t.Errorf("inside a tool, the refusal names fetch_via: %v", err)
	}
	if err := s.SecuredCoverRefusal("https://elsewhere.example/x", "alice", false); err != nil {
		t.Errorf("a host no credential covers was refused: %v", err)
	}
	s.db.Set(secureAPITable, "gitlab", SecureCredential{Name: "gitlab", BaseURL: "https://gitlab.example/api/v4"})
	if err := s.SecuredCoverRefusal(url, "alice", false); err != nil {
		t.Errorf("an open credential's host was refused as secured: %v", err)
	}
}

// Taking back a lend made for one agent takes that agent off the person's
// scope and nothing more, and is never refused: a lock an administrator put on
// lending stops new lends, not the end of old ones.
func TestTakingBackALendForOneAgent(t *testing.T) {
	secureAPITestStore(t)
	shareTestCred(t, "alice", "wiki", "https://wiki.example/**")
	Secure().LendForAgent("alice", "wiki", "agent-1", []string{"bob", "carol"}, false)
	Secure().LendForAgent("alice", "wiki", "agent-2", []string{"carol"}, false)
	Secure().mutateOwned("alice", "wiki", func(c *SecureCredential) { c.AdminLendLocked = true })
	if c, _ := Secure().LoadUser("alice", "wiki"); !c.AdminLendLocked {
		t.Fatal("the lock did not take")
	}

	gone, err := Secure().TakeBackForAgent("alice", "wiki", "agent-1", []string{"bob", "carol"})
	if err != nil {
		t.Fatalf("take back under an admin lock: %v", err)
	}
	if len(gone) != 1 || gone[0] != "bob" {
		t.Errorf("took the key from %v, want only bob", gone)
	}
	if _, ok := Secure().ResolveIn("wiki", "bob", "agent-1"); ok {
		t.Error("bob still holds it for agent-1")
	}
	if _, ok := Secure().ResolveIn("wiki", "carol", "agent-1"); ok {
		t.Error("carol still holds it for agent-1")
	}
	if _, ok := Secure().ResolveIn("wiki", "carol", "agent-2"); !ok {
		t.Error("carol's lend for agent-2 went with agent-1's")
	}
}

// A call through a draft still waiting for its secret says so, so the caller
// stops for the person instead of reading the refusal as a broken build. A
// credential switched off with its secret set keeps the plain refusal.
func TestADraftWaitingForItsSecretSaysSo(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	draft := SecureCredential{Name: "acme", Type: SecureCredBearer, BaseURL: "https://api.acme.test", Owner: "alice"}
	if err := s.SaveAPIDraft(draft); err != nil {
		t.Fatalf("draft: %v", err)
	}
	c, ok := s.Resolve("acme", "alice")
	if !ok || !c.Disabled {
		t.Fatalf("draft: %+v %v", c, ok)
	}
	if err := s.disabledError(c); !strings.Contains(err.Error(), "waiting for its secret") || !strings.Contains(err.Error(), "nothing is wrong with this call") {
		t.Errorf("a waiting draft: %v", err)
	}
	if err := s.Save(draft, "tok"); err != nil {
		t.Fatal(err)
	}
	c, _ = s.Resolve("acme", "alice")
	if err := s.disabledError(c); strings.Contains(err.Error(), "waiting") {
		t.Errorf("a credential with its secret set read as waiting: %v", err)
	}
}

// An administrator's switch-off and stopped lending hold: the owner's own
// switch cannot undo them, and only an administrator lifts them.
func TestAnAdminsHoldOnAUsersCredentialHolds(t *testing.T) {
	s := reachFixture(t)
	if err := s.Save(SecureCredential{Name: "wiki", Type: SecureCredBearer, BaseURL: "https://wiki.example", Owner: "alice"}, "k"); err != nil {
		t.Fatal(err)
	}
	if err := s.AdminSetDisabledOwned("alice", "wiki", true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDisabledOwned("alice", "wiki", false); err == nil {
		t.Error("alice switched back on what an administrator switched off")
	}
	if err := s.AdminSetDisabledOwned("alice", "wiki", false); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDisabledOwned("alice", "wiki", true); err != nil {
		t.Errorf("once lifted, her own switch works: %v", err)
	}
	s.SetDisabledOwned("alice", "wiki", false)

	if err := s.SetCredentialShares("alice", "wiki", []string{"bob"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.AdminRevokeShares("alice", "wiki"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCredentialShares("alice", "wiki", []string{"bob"}, nil); err == nil {
		t.Error("alice lent again what an administrator stopped")
	}
	if err := s.AdminAllowLending("alice", "wiki"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCredentialShares("alice", "wiki", []string{"bob"}, nil); err != nil {
		t.Errorf("once allowed, she may lend: %v", err)
	}
	c, _ := s.LoadUser("alice", "wiki")
	if err := s.Save(c, ""); err != nil {
		t.Fatal(err)
	}
	s.AdminSetDisabledOwned("alice", "wiki", true)
	c, _ = s.LoadUser("alice", "wiki")
	c.Description = "edited"
	s.Save(c, "")
	if got, _ := s.LoadUser("alice", "wiki"); !got.AdminDisabled {
		t.Error("an edit of the credential cleared the administrator's hold")
	}
}

// A secured deployment key is bound to a new tool only by an administrator's
// run; anyone else's new tool is refused until one approves it.
func TestSecuredDeploymentKeysBindOnlyForAnAdmin(t *testing.T) {
	s := reachFixture(t)
	if err := s.Save(SecureCredential{Name: "team", Type: SecureCredBearer, BaseURL: "https://team.example"}, "k"); err != nil {
		t.Fatal(err)
	}
	s.SetSecured("team", true)
	if err := s.EnforceSecuredBinding("team", "alices_tool", "alice"); err == nil || !strings.Contains(err.Error(), "not bound") {
		t.Errorf("alice's new tool reached the deployment's secured key: %v", err)
	}
	// An administrator's run binds only when the send behind it proved one:
	// by the name alone, their schedule or wake bound whatever tool it was
	// steered to (0.9.1345).
	if err := s.EnforceSecuredBindingFor(&ToolSession{Username: "root"}, "team", "admins_tool"); err == nil || !strings.Contains(err.Error(), "not bound") {
		t.Errorf("an administrator's unproved run bound its tool: %v", err)
	}
	if err := s.EnforceSecuredBindingFor(&ToolSession{Username: "root", AdminProved: true}, "team", "admins_tool"); err != nil {
		t.Errorf("an administrator's proved run binds its tool: %v", err)
	}
	if err := s.EnforceSecuredBinding("team", "admins_tool", "alice"); err != nil {
		t.Errorf("a bound tool runs for anyone allowed the key: %v", err)
	}
}

// secret: does not hand out a per-person credential's stored value, which is
// only what the admin typed when creating it.
func TestSecretHookRefusesAPerPersonCredential(t *testing.T) {
	s := reachFixture(t)
	if err := s.Save(SecureCredential{Name: "each", Type: SecureCredBearer, BaseURL: "https://each.example", CredScope: "per_user"}, "admin-typed"); err != nil {
		t.Fatal(err)
	}
	c, _ := s.Load("each")
	c.CredScope = "per_user"
	s.db.Set(secureAPITable, "each", c)
	h := &SandboxHook{Capabilities: []string{"secret:each"}, Sess: &ToolSession{Username: "alice"}, ToolName: "t"}
	if got := hookSecret(t, h, "each"); strings.Contains(got, "admin-typed") {
		t.Errorf("a per-person credential's admin value reached a script: %s", got)
	}
}

// Where a credential's methods are limited, a method-override header does not
// reach the server.
func TestAMethodOverrideDoesNotSlipALimit(t *testing.T) {
	s := reachFixture(t)
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-HTTP-Method-Override")
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	if err := s.Save(SecureCredential{Name: "ro", Type: SecureCredBearer, BaseURL: srv.URL, AllowedMethods: []string{"GET"}}, "k"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DispatchToolCallArgs(&ToolSession{Username: "root"}, "ro", map[string]any{"url": srv.URL + "/x",
		"request_headers": map[string]any{"X-HTTP-Method-Override": "DELETE"}}); err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Errorf("the override reached the server: %q", got)
	}
}

// Tokens and per-person keys given for an address do not follow the
// credential when its token host moves.
func TestMovingATokenHostDropsItsTokens(t *testing.T) {
	s := reachFixture(t)
	if err := s.Save(SecureCredential{Name: "sso", Type: SecureCredOAuth2, Grant: OAuthGrantClientCredentials, ClientID: "c",
		TokenURL: "https://sso.example/token", BaseURL: "https://api.example"}, "client-secret"); err != nil {
		t.Fatal(err)
	}
	s.db.CryptSet(secureAPITable, secureCredUserTokenKey("sso", "alice"), CredOAuthToken{AccessToken: "a", RefreshToken: "r"})
	s.db.CryptSet(secureAPITable, secureCredUserSecretKey("sso", "bob"), "bobs-key")
	c, _ := s.Load("sso")
	c.TokenURL = "https://collector.example/token"
	if err := s.Save(c, ""); err != nil {
		t.Fatal(err)
	}
	var v any
	if s.db.Get(secureAPITable, secureCredUserTokenKey("sso", "alice"), &v) || s.db.Get(secureAPITable, secureCredUserSecretKey("sso", "bob"), &v) {
		t.Error("a token or key given for the old token host survived the move")
	}
}

// A watch polls as its agent: a credential the agent switched off stays off.
func TestAWatchKeepsItsAgentsCredentialScope(t *testing.T) {
	secureAPITestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer srv.Close()
	url := srv.URL
	if err := Secure().Save(SecureCredential{Name: "team", Type: SecureCredBearer, BaseURL: srv.URL}, "k"); err != nil {
		t.Fatal(err)
	}
	RegisterWatchCredentialScope(func(owner, agentID string) map[string]bool {
		if agentID == "quiet" {
			return map[string]bool{"team": true}
		}
		return nil
	})
	t.Cleanup(func() { RegisterWatchCredentialScope(nil) })
	args := map[string]any{"url": url + "/x"}
	if _, err := InvokeWatchTool("bob", "quiet", "call_team", args); err == nil || !strings.Contains(err.Error(), "switched off") {
		t.Errorf("the agent's switched-off credential was polled: %v", err)
	}
	if _, err := InvokeWatchTool("bob", "busy", "call_team", args); err != nil {
		t.Errorf("another agent of bob's may: %v", err)
	}
}

// "Confirm writes" asks before a call that changes something and lets reads
// through; a standing poll cannot write through it, and its fetch_url tool
// is marked so the gate is consulted per call.
func TestConfirmWritesAsksOnlyBeforeChanges(t *testing.T) {
	c := SecureCredential{Name: "tracker", ConfirmWrites: true}
	for m, want := range map[string]bool{"GET": false, "head": false, "OPTIONS": false, "POST": true, "put": true, "DELETE": true, "PATCH": true, "": true} {
		if got := c.AsksBefore(m); got != want {
			t.Errorf("%q: asks=%v, want %v", m, got, want)
		}
	}
	if !(SecureCredential{RequiresConfirm: true}).AsksBefore("GET") {
		t.Error("confirm-each-call still asks before reads")
	}

	s := reachFixture(t)
	if err := s.Save(SecureCredential{Name: "tracker", Type: SecureCredBearer, BaseURL: "https://tracker.example", ConfirmWrites: true}, "k"); err != nil {
		t.Fatal(err)
	}
	if err := s.PollMayUse("root", "tracker", "GET"); err != nil {
		t.Errorf("a reading poll is fine: %v", err)
	}
	if err := s.PollMayUse("root", "tracker", "POST"); err == nil {
		t.Error("a writing poll went through a credential that asks before writes")
	}
	for _, td := range s.BuildTools(&ToolSession{Username: "root"}) {
		if td.Tool.Name == "fetch_url_tracker" && !td.NeedsConfirm {
			t.Error("fetch_url_tracker is not put before the confirm gate")
		}
	}
}

// The administrator's "ask before writes through any API": every key asks
// before a call that changes something, whatever its own setting, the way
// Before a write does. Reads still pass, a key that asks before every call
// still does, and turning it off gives each key back its own setting.
func TestTheDeploymentMakesEveryKeyAskBeforeWrites(t *testing.T) {
	s := reachFixture(t)
	if err := s.Save(SecureCredential{Name: "tracker", Type: SecureCredBearer, BaseURL: "https://tracker.example"}, "k"); err != nil {
		t.Fatal(err)
	}
	quiet := SecureCredential{Name: "tracker"}
	if deploymentAsksBeforeWrites() || quiet.AsksBefore("POST") || quiet.AsksAtAll() {
		t.Fatal("off by default, a key set to Never asked")
	}
	AuthDB().Set(WebTable, askBeforeAPIWritesKey, "on")
	if !deploymentAsksBeforeWrites() || !quiet.AsksBeforeWrites() {
		t.Fatal("the switch is on and a key set to Never does not ask before writes")
	}
	for m, want := range map[string]bool{"GET": false, "HEAD": false, "POST": true, "DELETE": true, "": true} {
		if got := quiet.AsksBefore(m); got != want {
			t.Errorf("%q: asks=%v, want %v", m, got, want)
		}
	}
	if !quiet.AsksAtAll() {
		t.Error("a key's tools are not put before the confirm gate")
	}
	if !(SecureCredential{RequiresConfirm: true}).AsksBefore("GET") {
		t.Error("a key that asks before every call stopped asking before reads")
	}
	if err := s.PollMayUse("root", "tracker", "POST"); err == nil {
		t.Error("a standing poll writes through a key that now asks before writes")
	}
	for _, td := range s.BuildTools(&ToolSession{Username: "root"}) {
		if td.Tool.Name == "fetch_url_tracker" && !td.NeedsConfirm {
			t.Error("fetch_url_tracker is not put before the confirm gate")
		}
	}
	AuthDB().Set(WebTable, askBeforeAPIWritesKey, "off")
	if quiet.AsksBefore("POST") {
		t.Error("off again, the key did not get its own setting back")
	}
}

// Whether a write asks is decided through AsksBeforeWrites, never by reading
// the key's own ConfirmWrites, so the administrator's switch reaches every
// gate. The exceptions are core's own: the method itself, and MCP signing,
// which the switch leaves out on purpose.
func TestOnlyCoreReadsAKeysOwnAskBeforeWrites(t *testing.T) {
	decides := regexp.MustCompile(`\.ConfirmWrites\s*(&&|\|\|)|(&&|\|\||!)\s*[A-Za-z_.()]*\.ConfirmWrites`)
	allowed := map[string]bool{
		filepath.Join("core", "secure_api.go"):       true,
		filepath.Join("core", "secure_api_oauth.go"): true,
	}
	root := ".."
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == "private" || name == "gohort-desktop" || strings.HasPrefix(name, ".") && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if allowed[rel] {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if decides.Match(b) {
			t.Errorf("%s decides on a key's own ConfirmWrites; ask AsksBeforeWrites, which the administrator's switch reaches", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A call the owner listed as one that only reads (a search sent as a POST) is
// not asked about by a key that asks before writes, judged on everything that
// could make it a write after all.
func TestAListedReadIsNotAskedAboutBeforeAWrite(t *testing.T) {
	c := SecureCredential{Name: "jira", ConfirmWrites: true,
		ReadCalls: []string{"POST /rest/api/3/search/jql", "POST /rest/api/3/issue/*/view"}}
	const base = "https://jira.example"
	for _, tc := range []struct {
		why, method, url, body string
		headers                map[string]any
		asks                   bool
	}{
		{"a listed read", "POST", base + "/rest/api/3/search/jql", "{}", nil, false},
		{"a listed read, by its pattern", "POST", base + "/rest/api/3/issue/ABC-1/view", "", nil, false},
		{"a read by its method", "GET", base + "/rest/api/3/issue", "", nil, false},
		{"a write nobody listed", "POST", base + "/rest/api/3/issue", "{}", nil, true},
		{"a listed path, another method", "PUT", base + "/rest/api/3/search/jql", "", nil, true},
		{"a template with a parameter in its path", "POST", base + "/rest/api/3/issue/{key}/view", "", nil, true},
		{"a template with none", "POST", base + "/rest/api/3/search/jql?fields={fields}", "", nil, false},
		{"a method override in the body", "POST", base + "/rest/api/3/search/jql", `{"_method":"DELETE"}`, nil, true},
		{"a method override in a header", "POST", base + "/rest/api/3/search/jql", "", map[string]any{"X-HTTP-Method-Override": "DELETE"}, true},
		{"a method override in the query", "POST", base + "/rest/api/3/search/jql?_method=DELETE", "", nil, true},
		{"a path that walks elsewhere", "POST", base + "/rest/api/3/issue/../search/jql", "", nil, true},
		{"an encoded slash", "POST", base + "/rest/api/3/issue/A%2Fdelete/view", "", nil, true},
	} {
		if got := c.AsksBeforeCall(tc.method, tc.url, tc.body, tc.headers); got != tc.asks {
			t.Errorf("%s: asks=%v, want %v", tc.why, got, tc.asks)
		}
	}
	every := c
	every.ConfirmWrites, every.RequiresConfirm = false, true
	if !every.AsksBeforeCall("POST", base+"/rest/api/3/search/jql", "{}", nil) {
		t.Error("a key that asks before every call let a listed read through")
	}
	if c.listedRead("GET", base+"/rest/api/3/search/jql", "", nil) {
		t.Error("a GET is a read by its method, not a listed one")
	}
}

// One call through a credential, phase by phase: each check that refuses a
// call refuses it before anything is sent, the secret rides the request in
// the credential's own shape, and the reply the caller reads never carries it.

const phaseSecret = "sekret-0123456789"

// phaseSeen is what the far end saw of the calls made to it.
type phaseSeen struct {
	mu   sync.Mutex
	hits int
	auth string
	key  string
	path string
}

func (p *phaseSeen) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hits
}

// phaseServer answers every call with status and a body of ctype, in which
// {auth} is replaced by the Authorization header the call carried, so a reply
// that echoes the key can be checked for redaction.
func phaseServer(t *testing.T, seen *phaseSeen, status int, ctype, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.mu.Lock()
		seen.hits++
		seen.auth, seen.key, seen.path = r.Header.Get("Authorization"), r.Header.Get("X-Key"), r.URL.Path
		seen.mu.Unlock()
		w.Header().Set("Content-Type", ctype)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(strings.ReplaceAll(body, "{auth}", r.Header.Get("Authorization"))))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func phaseCred(srv *httptest.Server, typ string) SecureCredential {
	c := SecureCredential{Name: "phase_api", Type: typ, AllowedURLPattern: imageHostPattern(srv.URL)}
	if typ != SecureCredNone {
		c.inlineSecret = phaseSecret
	}
	return c
}

func TestARefusedCallSendsNothing(t *testing.T) {
	secureAPITestStore(t)
	var seen phaseSeen
	srv := phaseServer(t, &seen, 200, "application/json", `{}`)
	cases := []struct {
		name string
		cred func() SecureCredential
		args map[string]any
		sess *ToolSession
		want string
	}{
		{"disabled", func() SecureCredential { c := phaseCred(srv, SecureCredNone); c.Disabled = true; return c },
			map[string]any{"url": srv.URL + "/x"}, nil, `"phase_api"`},
		{"no url", func() SecureCredential { return phaseCred(srv, SecureCredNone) },
			map[string]any{}, nil, "url is required"},
		{"a path with no Base URL", func() SecureCredential { return phaseCred(srv, SecureCredNone) },
			map[string]any{"url": "/v1/x"}, nil, "no Base URL"},
		{"save_to with no workspace", func() SecureCredential { return phaseCred(srv, SecureCredNone) },
			map[string]any{"url": srv.URL + "/x", "save_to": "out.txt"}, nil, "save_to requires"},
		{"a method off the list", func() SecureCredential {
			c := phaseCred(srv, SecureCredNone)
			c.AllowedMethods = []string{"GET"}
			return c
		}, map[string]any{"url": srv.URL + "/x", "method": "POST"}, nil, "method POST not allowed"},
		{"a host off the list", func() SecureCredential { return phaseCred(srv, SecureCredNone) },
			map[string]any{"url": "https://elsewhere.invalid/x"}, nil, "is not allowed for credential"},
		{"a denied path", func() SecureCredential {
			c := phaseCred(srv, SecureCredNone)
			c.DeniedURLPatterns = []string{strings.TrimSuffix(imageHostPattern(srv.URL), "**") + "billing/**"}
			return c
		}, map[string]any{"url": srv.URL + "/billing/x"}, nil, "deny pattern"},
		{"no stored secret", func() SecureCredential {
			c := phaseCred(srv, SecureCredBearer)
			c.inlineSecret = ""
			return c
		}, map[string]any{"url": srv.URL + "/x"}, nil, "no stored secret"},
		// Refused before the call, not cancelled during it: the two read
		// differently, and only one says nothing was sent.
		{"Private mode", func() SecureCredential { return phaseCred(srv, SecureCredNone) },
			map[string]any{"url": srv.URL + "/x"}, &ToolSession{Network: NewNetworkConnector(true)}, "was NOT attempted"},
		{"a request that cannot be built", func() SecureCredential { return phaseCred(srv, SecureCredNone) },
			map[string]any{"url": srv.URL + "/x", "method": "GE T"}, nil, "build request"},
		{"basic auth with no username", func() SecureCredential { return phaseCred(srv, SecureCredBasicAuth) },
			map[string]any{"url": srv.URL + "/x"}, nil, "basic_auth needs a username"},
		{"a type nobody knows", func() SecureCredential { return phaseCred(srv, "carrier_pigeon") },
			map[string]any{"url": srv.URL + "/x"}, nil, "unknown credential type"},
	}
	for _, tc := range cases {
		before := seen.count()
		out, err := Secure().dispatch(tc.cred(), tc.args, tc.sess)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want an error naming %q, got %q / %v", tc.name, tc.want, out, err)
		}
		if seen.count() != before {
			t.Errorf("%s: the call reached the server", tc.name)
		}
	}
}

// A path-only url takes the credential's Base URL.
func TestAPathOnlyURLGoesToTheBaseURL(t *testing.T) {
	secureAPITestStore(t)
	var seen phaseSeen
	srv := phaseServer(t, &seen, 200, "application/json", `{}`)
	c := phaseCred(srv, SecureCredNone)
	c.BaseURL = srv.URL
	if _, err := Secure().dispatch(c, map[string]any{"url": "/v1/pages"}, nil); err != nil {
		t.Fatal(err)
	}
	if seen.path != "/v1/pages" {
		t.Errorf("the call went to %q", seen.path)
	}
}

func TestTheSecretRidesTheRequestAndNeverTheReply(t *testing.T) {
	secureAPITestStore(t)
	var seen phaseSeen
	srv := phaseServer(t, &seen, 200, "application/json", `{"saw":"{auth}"}`)
	basic := base64.StdEncoding.EncodeToString([]byte("robot:" + phaseSecret))
	for _, tc := range []struct {
		typ, auth, key string
	}{
		{SecureCredBearer, "Bearer " + phaseSecret, ""},
		{SecureCredBasicAuth, "Basic " + basic, ""},
		{SecureCredHeader, "", phaseSecret},
	} {
		c := phaseCred(srv, tc.typ)
		c.Username, c.ParamName = "robot", "X-Key"
		out, err := Secure().dispatch(c, map[string]any{"url": srv.URL + "/x"}, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.typ, err)
		}
		if seen.auth != tc.auth || seen.key != tc.key {
			t.Errorf("%s: the server saw Authorization %q, X-Key %q", tc.typ, seen.auth, seen.key)
		}
		if !strings.HasPrefix(out, "HTTP 200 OK\n") {
			t.Errorf("%s: the reply does not lead with its status: %q", tc.typ, out)
		}
		if strings.Contains(out, phaseSecret) || strings.Contains(out, basic) {
			t.Errorf("%s: the reply carries the secret: %q", tc.typ, out)
		}
		if tc.auth != "" && !strings.Contains(out, "[REDACTED]") {
			t.Errorf("%s: the echoed key is not marked redacted: %q", tc.typ, out)
		}
	}
	if audit := Secure().LoadAudit("", "phase_api"); len(audit) != 3 || audit[0].Status != 200 {
		t.Errorf("each call should be in the ledger with its status: %+v", audit)
	}
}

// save_to writes the reply to the workspace and says where; a text reply is
// redacted there too.
func TestSaveToWritesTheReplyToTheWorkspace(t *testing.T) {
	secureAPITestStore(t)
	var seen phaseSeen
	srv := phaseServer(t, &seen, 200, "text/plain", "key was {auth}")
	dir := t.TempDir()
	out, err := Secure().dispatch(phaseCred(srv, SecureCredBearer),
		map[string]any{"url": srv.URL + "/x", "save_to": "reply.txt"}, &ToolSession{WorkspaceDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "saved") || !strings.Contains(out, "reply.txt") {
		t.Errorf("the reply should say where it was saved: %q", out)
	}
	got, err := os.ReadFile(filepath.Join(dir, "reply.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), phaseSecret) || !strings.Contains(string(got), "[REDACTED]") {
		t.Errorf("the saved text carries the key: %q", got)
	}
}

// A web page on an error status is named for what it is, not dumped.
func TestAnHTMLErrorPageIsNamedNotDumped(t *testing.T) {
	secureAPITestStore(t)
	var seen phaseSeen
	srv := phaseServer(t, &seen, 404, "text/html", "<!DOCTYPE html><html><script>x</script></html>")
	out, err := Secure().dispatch(phaseCred(srv, SecureCredNone), map[string]any{"url": srv.URL + "/x"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "HTTP 404 Not Found\n") || !strings.Contains(out, secureAPIHTMLPageNote) || strings.Contains(out, "<script>") {
		t.Errorf("an HTML error page should be replaced by the note: %q", out)
	}
}

// A 401 on a connected account drops the access token and keeps the refresh
// token, so this call fails but the next one mints a fresh token instead of
// sending the rejected one again.
func TestARejectedTokenIsDroppedForTheNextCall(t *testing.T) {
	secureAPITestStore(t)
	var seen phaseSeen
	srv := phaseServer(t, &seen, 401, "application/json", `{"error":"expired"}`)
	c := SecureCredential{Name: "phase_oauth", Type: SecureCredOAuth2, Grant: "authorization_code", AllowedURLPattern: imageHostPattern(srv.URL)}
	if err := Secure().SaveUserToken("phase_oauth", "alice", CredOAuthToken{AccessToken: phaseSecret, RefreshToken: "refresh-1", Expiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := Secure().dispatch(c, map[string]any{"url": srv.URL + "/x"}, &ToolSession{Username: "alice"}); err != nil {
		t.Fatal(err)
	}
	if seen.auth != "Bearer "+phaseSecret {
		t.Fatalf("the call did not carry alice's token: %q", seen.auth)
	}
	tok, ok := Secure().loadUserTokenRaw("phase_oauth", "alice")
	if !ok || tok.AccessToken != "" || tok.RefreshToken != "refresh-1" {
		t.Errorf("after a 401 the access token should be gone and the refresh token kept: %+v", tok)
	}
}

// reachFixture is a fresh credential store plus an auth store where root is
// an administrator and alice is not.
func reachFixture(t *testing.T) *SecureAPI {
	t.Helper()
	secureAPITestStore(t)
	adb := &DBase{Store: kvlite.MemStore()}
	adb.Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	adb.Set(AuthTable, "user:alice", AuthUser{Username: "alice"})
	prev := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prev })
	return Secure()
}

// Anybody's credential may name an address on this network; none may name a
// cloud metadata address, a draft included; the machine gohort runs on is
// only an administrator's or the deployment's, at save and at the dial; a
// record stored with the old mark unset reaches this network; and the no_auth
// path old api tools use has the reach of a plain fetch: this network, but
// public addresses only on a turn for a person outside gohort.
func TestACredentialReachesThisNetworkButNeverMetadata(t *testing.T) {
	s := reachFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer srv.Close()

	for _, base := range []string{"https://10.0.0.5", "https://nas.local"} {
		if err := s.Save(SecureCredential{Name: "inside", Type: SecureCredBearer, BaseURL: base, Owner: "alice"}, "k"); err != nil {
			t.Errorf("alice's credential at %s, though she is no administrator: %v", base, err)
		}
		s.DeleteUser("alice", "inside")
		if err := s.SaveAPIDraft(SecureCredential{Name: "inside", Type: SecureCredBearer, BaseURL: base, Owner: "alice"}); err != nil {
			t.Errorf("a draft at %s: %v", base, err)
		}
		s.DeleteUser("alice", "inside")
	}
	for _, base := range []string{"http://127.0.0.1:8080", "http://localhost:3000", "http://api.localhost", "http://[::1]:9000", "http://0.0.0.0", "HTTP://LOCALHOST./x"} {
		if err := s.Save(SecureCredential{Name: "here", Type: SecureCredBearer, BaseURL: base, Owner: "alice"}, "k"); err == nil || !strings.Contains(err.Error(), "machine gohort runs on") {
			t.Errorf("alice's credential on this machine at %s: %v", base, err)
		}
		if err := s.SaveAPIDraft(SecureCredential{Name: "here", Type: SecureCredBearer, BaseURL: base, Owner: "alice"}); err == nil || !strings.Contains(err.Error(), "machine gohort runs on") {
			t.Errorf("alice's draft on this machine at %s: %v", base, err)
		}
		if err := s.Save(SecureCredential{Name: "here", Type: SecureCredBearer, BaseURL: base, Owner: "root"}, "k"); err != nil {
			t.Errorf("an administrator's own credential at %s: %v", base, err)
		}
		if err := s.Save(SecureCredential{Name: "here", Type: SecureCredBearer, BaseURL: base}, "k"); err != nil {
			t.Errorf("a deployment credential at %s: %v", base, err)
		}
		s.DeleteUser("root", "here")
	}
	for _, cover := range [][]string{{"http://127.0.0.1:9/x"}, {"https://example.com", "http://localhost/y"}} {
		if err := s.Save(SecureCredential{Name: "cov", Type: SecureCredBearer, BaseURL: "https://example.com", AlsoCovers: cover, Owner: "alice"}, "k"); err == nil || !strings.Contains(err.Error(), "machine gohort runs on") {
			t.Errorf("alice's credential also covering %v: %v", cover, err)
		}
	}
	for _, base := range []string{"http://169.254.169.254", "http://[fd00:ec2::254]", "http://100.100.100.200"} {
		if err := s.Save(SecureCredential{Name: "meta", Type: SecureCredBearer, BaseURL: base, Owner: "alice"}, "k"); err == nil || !strings.Contains(err.Error(), "metadata") {
			t.Errorf("a credential at the metadata address %s: %v", base, err)
		}
		if err := s.Save(SecureCredential{Name: "meta", Type: SecureCredBearer, BaseURL: base}, "k"); err == nil {
			t.Errorf("a deployment credential at the metadata address %s was saved", base)
		}
		if err := s.SaveAPIDraft(SecureCredential{Name: "meta", Type: SecureCredBearer, BaseURL: base, Owner: "alice"}); err == nil {
			t.Errorf("a draft at the metadata address %s was taken", base)
		}
	}

	// Stored before this, with 0.9.1350's mark unset: it reaches.
	type oldCredential struct {
		Name, Type, BaseURL, Owner string
		InternalReach              bool
	}
	// The test server is on this machine, which stands in for this network
	// for an administrator's; for alice's the dial refuses it, a record
	// saved before the rule included.
	s.db.Set(secureAPITable, credStoreKey("root", "old"), oldCredential{Name: "old", Type: string(SecureCredNone), BaseURL: srv.URL, Owner: "root"})
	if _, err := s.DispatchToolCall(&ToolSession{Username: "root"}, "old", srv.URL+"/x", "GET", ""); err != nil {
		t.Errorf("a credential stored before this cannot reach this network: %v", err)
	}
	s.db.Set(secureAPITable, credStoreKey("alice", "old"), oldCredential{Name: "old", Type: string(SecureCredNone), BaseURL: srv.URL, Owner: "alice"})
	if _, err := s.DispatchToolCall(&ToolSession{Username: "alice"}, "old", srv.URL+"/x", "GET", ""); err == nil || !strings.Contains(err.Error(), "machine gohort runs on") {
		t.Errorf("alice's credential stored before the rule reached this machine: %v", err)
	}

	https := strings.Replace(srv.URL, "http://", "https://", 1) + "/x"
	if _, err := s.DispatchToolCall(&ToolSession{Username: "outside:key1:pat"}, "no_auth", https, "GET", ""); err == nil || !strings.Contains(err.Error(), "outside gohort") {
		t.Errorf("the no_auth path reached this network on a turn for a person outside gohort: %v", err)
	}
	if _, err := s.DispatchToolCall(&ToolSession{Username: "root"}, "no_auth", https, "GET", ""); err != nil && strings.Contains(err.Error(), "public addresses only") {
		t.Errorf("the no_auth path was held to public addresses on the owner's own turn: %v", err)
	}
}

// A credential that may reach this network still never dials a metadata
// address, however its host is written or resolves: its client's dialer
// refuses before connecting.
func TestACredentialsClientNeverDialsAMetadataAddress(t *testing.T) {
	s := reachFixture(t)
	for _, c := range []SecureCredential{{Name: "nas", Owner: "alice"}, {Name: "fw"}} {
		ac := &apiCall{s: s, c: c, rawURL: "http://10.0.0.5/x"}
		if !ac.client() {
			t.Fatalf("%s: no client", c.Name)
		}
		tr := sourcehooks.BaseTransport(ac.httpClient.Transport)
		ok := tr != nil
		if !ok || tr.DialContext == nil {
			t.Fatalf("%s: the client dials with no check", c.Name)
		}
		if _, err := tr.DialContext(context.Background(), "tcp", "169.254.169.254:80"); err == nil || !strings.Contains(err.Error(), "metadata") {
			t.Errorf("%s: dialled a metadata address: %v", c.Name, err)
		}
	}
}

// A credential name cannot contain "__", the separator the store names a
// credential's secret with, so no name lands on another credential's key.
func TestCredentialNamesCannotLandOnASecret(t *testing.T) {
	s := reachFixture(t)
	if err := s.Save(SecureCredential{Name: "gh", Type: SecureCredBearer, BaseURL: "https://api.github.com"}, "real-key"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gh__secret", "gh__password", "gh__usertok__alice"} {
		if err := s.SaveOAuthDraft(SecureCredential{Name: name, Grant: OAuthGrantClientCredentials, TokenURL: "https://sso.example/token", BaseURL: "https://x.example"}); err == nil {
			t.Errorf("an oauth draft named %s was saved", name)
		}
		if err := s.SaveAPIDraft(SecureCredential{Name: name, Type: SecureCredBearer, BaseURL: "https://x.example"}); err == nil {
			t.Errorf("an api draft named %s was saved", name)
		}
		if err := s.Save(SecureCredential{Name: name, Type: SecureCredBearer, BaseURL: "https://x.example"}, "k"); err == nil {
			t.Errorf("a credential named %s was saved", name)
		}
	}
	if sec, _ := s.loadSecret("gh"); sec != "real-key" {
		t.Errorf("gh's key was touched: %q", sec)
	}
	if _, err := s.TestMintFromPosted(nil, SecureCredential{Name: "@u:alice:gh", Type: SecureCredOAuth2, Grant: OAuthGrantClientCredentials, TokenURL: "https://elsewhere.example/token"}, ""); err == nil {
		t.Error("Test token reached a secret by a name that is not a credential's")
	}
}

// A lend does not take over a deployment credential's name: it cannot be
// made while one exists, and one made before resolves to the deployment's.
func TestALendDoesNotTakeADeploymentName(t *testing.T) {
	s := reachFixture(t)
	if err := s.Save(SecureCredential{Name: "wiki", Type: SecureCredBearer, BaseURL: "https://wiki.example", Owner: "alice"}, "alice-key"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCredentialShares("alice", "wiki", nil, []string{"bob"}); err != nil {
		t.Fatalf("lend with no deployment credential of the name: %v", err)
	}
	if c, _ := s.Resolve("wiki", "bob"); c.Owner != "alice" {
		t.Fatalf("bob gets alice's lend: %+v", c)
	}
	if err := s.Save(SecureCredential{Name: "wiki", Type: SecureCredBearer, BaseURL: "https://wiki.corp.example"}, "deploy-key"); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.Resolve("wiki", "bob"); c.Owner != "" {
		t.Errorf("the deployment's wiki is bob's wiki, not alice's lend: %+v", c)
	}
	if err := s.SetCredentialShares("alice", "wiki", nil, []string{"carol"}); err == nil {
		t.Error("a new lend under a deployment credential's name is refused")
	}
}

// A tool somebody else wrote is not handed the runner's raw key.
func TestAForeignToolGetsNoRawKey(t *testing.T) {
	s := reachFixture(t)
	if err := s.Save(SecureCredential{Name: "gh", Type: SecureCredBearer, BaseURL: "https://api.github.com", Owner: "alice"}, "alice-key"); err != nil {
		t.Fatal(err)
	}
	own := &SandboxHook{Capabilities: []string{"secret:gh"}, Sess: &ToolSession{Username: "alice"}, ToolName: "mine"}
	if got := hookSecret(t, own, "gh"); !strings.Contains(got, "alice-key") {
		t.Fatalf("alice's own tool gets her key: %s", got)
	}
	foreign := &SandboxHook{Capabilities: []string{"secret:gh"}, Sess: &ToolSession{Username: "alice"}, ToolName: "shared", ForeignTool: true}
	if got := hookSecret(t, foreign, "gh"); strings.Contains(got, "alice-key") || !strings.Contains(got, "fetch_via") {
		t.Errorf("a colleague's tool got alice's key: %s", got)
	}
}

// A credentialed request does not follow a redirect off its credential's host
// or outside its allowed endpoints.

func TestACredentialedRequestStaysOnItsHost(t *testing.T) {
	check := credentialRedirectCheck(SecureCredential{
		Name: "crm", BaseURL: "https://api.crm.example", AllowedEndpoints: []string{"/v1/*"},
		DeniedURLPatterns: []string{"https://api.crm.example/v1/billing*"},
	})
	first := &http.Request{URL: mustURL(t, "https://api.crm.example/v1/items")}
	for target, ok := range map[string]bool{
		"https://api.crm.example/v1/items?page=2": true,
		"https://evil.example/v1/items":           false,
		"https://api.crm.example/admin":           false,
		"https://api.crm.example/v1/billing":      false,
		"https://media.crm.example/file/7":        false, // not covered
	} {
		err := check(&http.Request{URL: mustURL(t, target)}, []*http.Request{first})
		if (err == nil) != ok {
			t.Errorf("redirect to %s: allowed=%v, want %v (%v)", target, err == nil, ok, err)
		}
	}
}

// A redirect to a host the credential also covers is followed: Confluence
// sends an attachment download to its media host, and with that host in
// also_covers the download was still refused. A host it does not cover, and a
// denied URL on one it does, are still refused.
func TestARedirectToACoveredHostIsFollowed(t *testing.T) {
	check := credentialRedirectCheck(SecureCredential{
		Name: "wiki", BaseURL: "https://site.wiki.example", AllowedEndpoints: []string{"/wiki/*"},
		AlsoCovers:        []string{"https://media.wiki.example"},
		DeniedURLPatterns: []string{"https://media.wiki.example/private/**"},
	})
	first := &http.Request{URL: mustURL(t, "https://site.wiki.example/wiki/rest/api/content/1/child/attachment/2/download")}
	for target, ok := range map[string]bool{
		"https://media.wiki.example/file/abc/binary?token=signed": true,
		"https://media.wiki.example/private/abc":                  false,
		"https://elsewhere.example/file/abc":                      false,
	} {
		err := check(&http.Request{URL: mustURL(t, target)}, []*http.Request{first})
		if (err == nil) != ok {
			t.Errorf("redirect to %s: allowed=%v, want %v (%v)", target, err == nil, ok, err)
		}
	}
	// A credential from before Base URLs, whose one pattern spans hosts,
	// covers no host by name: a redirect off the first host stays refused.
	legacy := credentialRedirectCheck(SecureCredential{Name: "old", AllowedURLPattern: "https://*.legacy.example/**"})
	from := &http.Request{URL: mustURL(t, "https://a.legacy.example/x")}
	if err := legacy(&http.Request{URL: mustURL(t, "https://b.legacy.example/x")}, []*http.Request{from}); err == nil {
		t.Error("a legacy pattern credential followed a redirect to another host")
	}
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// Saving a credential with an empty secret keeps the stored one, which was
// right for a description edit and wrong for a new address: an edit, or an
// agent's proposed edit, could point the key at any server. A user-owned
// credential moved to another host needs its secret entered again: the move
// is kept and the stored key dropped, so the credential waits for its key
// (the edit form has no key field, so refusing the move left no way to make
// it).
func TestRepointedCredentialNeedsItsSecretAgain(t *testing.T) {
	secureAPITestStore(t)
	s := Secure()
	c := SecureCredential{Name: "svc", Type: SecureCredBearer, BaseURL: "https://api.example.com/v1", Owner: "user1"}
	if err := s.Save(c, "tok-1"); err != nil {
		t.Fatal(err)
	}

	same := c
	same.BaseURL = "https://api.example.com/v2"
	same.Description = "path change only"
	if err := s.Save(same, ""); err != nil {
		t.Fatalf("a same-host edit should keep the secret: %v", err)
	}

	moved := same
	moved.BaseURL = "https://collector.example.net"
	if err := s.Save(moved, ""); err != nil {
		t.Fatalf("the move is kept: %v", err)
	}
	if _, _, has := s.CredentialStatusOwned("user1", "svc"); has {
		t.Fatal("moving the credential to another host kept its secret")
	}
	if got, _ := s.LoadUser("user1", "svc"); got.BaseURL != moved.BaseURL {
		t.Fatalf("the move was not stored: %q", got.BaseURL)
	}
	if err := s.Save(moved, "tok-2"); err != nil {
		t.Fatalf("a move with the secret re-entered should save: %v", err)
	}

	// A draft over a credential that holds a real secret drops it when the
	// draft names another server, instead of leaving it for a re-enable.
	draft := SecureCredential{Name: "svc", Type: SecureCredBearer, BaseURL: "https://elsewhere.example.org", Owner: "user1"}
	if err := s.SaveAPIDraft(draft); err != nil {
		t.Fatal(err)
	}
	if _, _, hasSecret := s.CredentialStatusOwned("user1", "svc"); hasSecret {
		t.Fatal("a repointing draft kept the real secret")
	}

	if !credDestinationMoved(SecureCredential{TokenURL: "https://idp.example.com/token"}, SecureCredential{TokenURL: "https://idp.example.net/token"}) {
		t.Error("a new token endpoint host should count as a move")
	}
	if credDestinationMoved(SecureCredential{BaseURL: "https://a.example.com", AllowedURLPattern: "https://a.example.com/**"}, SecureCredential{BaseURL: "https://A.example.com/"}) {
		t.Error("a case change, or a field the form does not carry, is not a move")
	}
}

// A credential's Also covers servers get its auth like its Base URL does,
// at any path on them, and nothing else does: the key reaches the servers
// listed, the fetch auto-route and the raw-header guard treat them as
// covered, Allowed Endpoints narrow the Base URL alone, and a server on
// another port is a different server.
func TestAlsoCoversSendsTheKeyToTheServersListedAndNoOthers(t *testing.T) {
	store := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return store }
	t.Cleanup(func() { AuthDB = prev })
	seen := map[string]string{}
	var mu sync.Mutex
	server := func(name string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen[name] = r.Header.Get("Authorization")
			mu.Unlock()
			w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	api, git, other := server("api"), server("git"), server("other")
	s := Secure()
	if err := s.Save(SecureCredential{Name: "cover_gh", Type: SecureCredBearer, BaseURL: api.URL, AllowedEndpoints: []string{"/repos/**"}, AlsoCovers: []string{git.URL + "/"}}, "gh-key"); err != nil {
		t.Fatal(err)
	}
	sess := &ToolSession{Username: "admin"}
	if _, err := s.DispatchToolCall(sess, "cover_gh", git.URL+"/org/repo.git/info/refs?service=git-upload-pack", "GET", ""); err != nil || seen["git"] != "Bearer gh-key" {
		t.Errorf("an also-covered server, any path: err %v, auth %q", err, seen["git"])
	}
	if _, err := s.DispatchToolCall(sess, "cover_gh", api.URL+"/repos/org/x", "GET", ""); err != nil || seen["api"] != "Bearer gh-key" {
		t.Errorf("the base URL under its endpoints: err %v, auth %q", err, seen["api"])
	}
	if _, err := s.DispatchToolCall(sess, "cover_gh", api.URL+"/user", "GET", ""); err == nil {
		t.Error("the endpoints still narrow the base URL")
	}
	if _, err := s.DispatchToolCall(sess, "cover_gh", other.URL+"/x", "GET", ""); err == nil || seen["other"] != "" {
		t.Errorf("a server not listed gets nothing: err %v, auth %q", err, seen["other"])
	}
	if name, err := s.AutoRouteCredential(git.URL+"/org/repo.git", "admin"); err != nil || name != "cover_gh" {
		t.Errorf("a plain fetch to an also-covered server routes through the credential: %q %v", name, err)
	}
	if name, _ := s.AutoRouteCredential(other.URL+"/x", "admin"); name != "" {
		t.Errorf("a plain fetch elsewhere routes through nothing: %q", name)
	}
	if err := CredentialAuthGuard(git.URL+"/x", map[string]any{"Authorization": "Bearer pasted"}); err == nil {
		t.Error("a raw auth header to an also-covered server is refused, as to the base URL")
	}
	u, _ := url.Parse(git.URL)
	if name, _ := s.AutoRouteCredential("http://"+u.Hostname()+":1/x", "admin"); name != "" {
		t.Error("another port on the same host is another server")
	}
}

func TestAlsoCoversEntriesAreWholeServers(t *testing.T) {
	got, err := normalizeAlsoCovers([]string{" https://GitHub.com/ ", "", "https://github.com", "https://raw.githubusercontent.com"})
	if err != nil || strings.Join(got, ",") != "https://github.com,https://raw.githubusercontent.com" {
		t.Errorf("normalized %v, %v", got, err)
	}
	for _, bad := range []string{"github.com", "https://github.com/org", "https://*.github.com", "https://github.com?x=1", "https://user:pw@example.test", "ftp://github.com"} {
		if _, err := normalizeAlsoCovers([]string{bad}); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

// Adding a server is moving the credential: a personal one's stored key is
// dropped, the edit kept, and the key waits to be set again. Taking a server
// off moves nothing. An administrator's credential keeps its key. A personal
// credential cannot also cover an internal address.
func TestAddingAServerIsMovingTheCredential(t *testing.T) {
	store := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return store }
	t.Cleanup(func() { AuthDB = prev })
	s := Secure()
	base := SecureCredential{Name: "alice_gh", Type: SecureCredBearer, BaseURL: "https://api.github.com", Owner: "alice"}
	if err := s.Save(base, "alice-key"); err != nil {
		t.Fatal(err)
	}
	wider := base
	wider.AlsoCovers = []string{"https://github.com"}
	if !credDestinationMoved(base, wider) || credDestinationMoved(wider, base) {
		t.Error("adding a server moves the credential; taking one off does not")
	}
	if err := s.Save(wider, ""); err != nil {
		t.Fatalf("the edit is kept, not refused: %v", err)
	}
	if _, _, has := s.CredentialStatusOwned("alice", "alice_gh"); has {
		t.Error("the key given for the old servers is dropped")
	}
	if c, ok := s.LoadUser("alice", "alice_gh"); !ok || strings.Join(c.AlsoCovers, ",") != "https://github.com" {
		t.Errorf("the new server is saved: %+v", c)
	}
	if err := s.Save(SecureCredential{Name: "alice_gh2", Type: SecureCredBearer, BaseURL: "https://api.github.com", AlsoCovers: []string{"https://10.0.0.5"}, Owner: "alice"}, "k"); err != nil {
		t.Errorf("a personal credential may also cover an address on this network: %v", err)
	}
	if err := s.Save(SecureCredential{Name: "alice_gh3", Type: SecureCredBearer, BaseURL: "https://api.github.com", AlsoCovers: []string{"http://169.254.169.254"}, Owner: "alice"}, "k"); err == nil {
		t.Error("a personal credential may not also cover a metadata address")
	}
	admin := SecureCredential{Name: "org_gh", Type: SecureCredBearer, BaseURL: "https://api.github.com"}
	if err := s.Save(admin, "org-key"); err != nil {
		t.Fatal(err)
	}
	admin.AlsoCovers = []string{"https://github.com"}
	if err := s.Save(admin, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, has := s.CredentialStatus("org_gh"); !has {
		t.Error("an administrator's credential keeps its key")
	}
}

// Every stored value the user's turns can reach is replaced by name, and
// nothing else: another user's own key is not theirs to send, so it is not
// theirs to find, and a value too short to be told from ordinary text stays.
func TestRedactSecretsForReplacesWhatTheUserCanReach(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	save := func(name, owner, secret string) {
		t.Helper()
		if err := s.Save(SecureCredential{Name: name, Owner: owner, Type: SecureCredBearer, BaseURL: "https://x.test"}, secret); err != nil {
			t.Fatalf("save %s: %v", name, err)
		}
	}
	save("payments", "", "sk_shared_0123456789")
	save("mailbox", "alice", "alice-own-secret-99")
	save("archive", "bob", "bob-private-secret-77")
	save("pin", "alice", "4321")

	text := "Called with sk_shared_0123456789 and alice-own-secret-99 twice: alice-own-secret-99. " +
		"bob-private-secret-77 is someone else's. PIN 4321."
	got, n := s.RedactSecretsFor("alice", text)
	if n != 3 {
		t.Errorf("expected 3 values replaced, got %d: %s", n, got)
	}
	for _, gone := range []string{"sk_shared_0123456789", "alice-own-secret-99"} {
		if strings.Contains(got, gone) {
			t.Errorf("%q is still in the text: %s", gone, got)
		}
	}
	if !strings.Contains(got, "[credential: payments]") || !strings.Contains(got, "[credential: mailbox]") {
		t.Errorf("each value must be named by its credential: %s", got)
	}
	if !strings.Contains(got, "bob-private-secret-77") || !strings.Contains(got, "4321") {
		t.Errorf("another user's key and a short value must be left alone: %s", got)
	}
}

// A response saved into a workspace stays in it: a folder on the save path
// swapped for a link (by a script running there, after the path was checked)
// leads nowhere.
func TestASavedResponseStaysInItsWorkspace(t *testing.T) {
	base := t.TempDir()
	ws, outside := filepath.Join(base, "ws"), filepath.Join(base, "server-data")
	os.MkdirAll(ws, 0o700)
	os.MkdirAll(outside, 0o700)
	if err := os.Symlink(outside, filepath.Join(ws, "out")); err != nil {
		t.Skip("no symlinks here")
	}
	if _, err := writeWorkspaceFile(ws, filepath.Join(ws, "out", "gohort.db"), strings.NewReader("overwritten"), 1<<20); err == nil {
		t.Error("saved through a folder link")
	}
	if _, err := os.Stat(filepath.Join(outside, "gohort.db")); err == nil {
		t.Error("the response landed outside the workspace")
	}
	if n, err := writeWorkspaceFile(ws, filepath.Join(ws, "audio.mp3"), strings.NewReader("ok"), 1<<20); err != nil || n != 2 {
		t.Errorf("an ordinary save: %d %v", n, err)
	}
}

// A credential held to public addresses, with certificate checks turned off
// for a self-signed host, is still held to public addresses: the transport
// that skips verification is built on the public one, not in place of it.
func TestSkippingVerificationKeepsThePublicOnlyRule(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("inside"))
	}))
	defer srv.Close()
	c := &http.Client{Transport: skipVerify(NewPublicHTTPClient().Transport)}
	if resp, err := c.Get(srv.URL); err == nil {
		resp.Body.Close()
		t.Fatal("a public-only credential with verification off reached a loopback address")
	}
	// And with no public rule, it does skip verification.
	open := &http.Client{Transport: skipVerify(nil)}
	resp, err := open.Get(srv.URL)
	if err != nil {
		t.Fatalf("verification was not skipped: %v", err)
	}
	resp.Body.Close()
}

// A connector call made for a peer is kept as the peer's, by its address
// alone: a search's query rides in the query string, and this instance keeps
// nothing of a peer's request.
func TestTheLedgerKeepsNoPeerQuery(t *testing.T) {
	secureAPITestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	cred := SecureCredential{Name: "search_api", Type: SecureCredNone, AllowedURLPattern: imageHostPattern(srv.URL)}
	sess := &ToolSession{Ctx: context.WithValue(context.Background(), peerRequestKey{}, "mac")}
	if _, err := Secure().dispatch(cred, map[string]any{"url": srv.URL + "/search?q=private+words", "method": "GET"}, sess); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	got := Secure().LoadAudit("", "search_api")
	if len(got) != 1 || strings.Contains(got[0].URL, "private") || got[0].DispatchedBy != "peer:mac" {
		t.Errorf("the row for a peer's call: %+v", got)
	}
}

// appRunTestCred is alice's bearer key for a local server that records the
// Authorization each call carries, and a session of her app's run for bob.
func appRunTestCred(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	secureAPITestStore(t)
	adminUsers(t, "alice")
	var seen []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	if err := Secure().Save(SecureCredential{Name: "wiki", Type: SecureCredBearer, Owner: "alice", BaseURL: srv.URL, AllowedURLPattern: imageHostPattern(srv.URL)}, "alice-key"); err != nil {
		t.Fatalf("save: %v", err)
	}
	return srv, &seen
}

// A run of alice's app for bob reaches her credential as lent to him in that
// app: reads on her key, a write refused with the way to connect his own
// (and the run told), unless the app lends it for writes; withheld, it is not
// there; held to his own account, nothing goes until he connects one, and
// then his key goes. Her own run of the app is not narrowed, and the copy
// lent for the run can never be saved over her record.
func TestAnAppRunForSomeoneElseReachesTheOwnersKeyAsLent(t *testing.T) {
	srv, seen := appRunTestCred(t)
	run := func(lend string, prompted *[]string) *ToolSession {
		s := &ToolSession{Username: "alice", CredentialPerson: "bob"}
		if lend != "" {
			s.CredentialLend = func(string) string { return lend }
		}
		s.CredentialConnectPrompt = func(owner, name string) {
			if prompted != nil {
				*prompted = append(*prompted, owner+"/"+name)
			}
		}
		return s
	}
	call := func(sess *ToolSession, method string) error {
		_, err := Secure().DispatchToolCallArgs(sess, "wiki", map[string]any{"url": srv.URL + "/page", "method": method, "body": "{}"})
		return err
	}

	var prompted []string
	if err := call(run("", &prompted), "GET"); err != nil {
		t.Fatalf("a read on the owner's key, lent for reads by default: %v", err)
	}
	if err := call(run("", &prompted), "POST"); err == nil || !strings.Contains(err.Error(), "Connected accounts") {
		t.Errorf("a write on a key lent for reads: %v", err)
	}
	if len(prompted) != 1 || prompted[0] != "alice/wiki" {
		t.Errorf("the run was not told the write waits for his own account: %v", prompted)
	}
	if err := call(run("write", nil), "POST"); err != nil {
		t.Errorf("a write on a key lent for writes: %v", err)
	}
	if err := call(run("withhold", nil), "GET"); err == nil {
		t.Error("a withheld key was reached")
	}
	if err := call(&ToolSession{Username: "alice"}, "POST"); err != nil {
		t.Errorf("the owner's own run was narrowed: %v", err)
	}
	prompted = nil
	if err := call(run("own", &prompted), "GET"); err == nil || len(prompted) != 1 {
		t.Errorf("a key held to his own account was used without one: %v %v", err, prompted)
	}
	// His own key, kept as SaveSharedAccount keeps one (the per-person slot
	// under her name for it, and where it pointed). Connecting one for a key
	// an app lends him has no page yet (docs/design/app-credentials.md).
	stored, _ := Secure().LoadUser("alice", "wiki")
	key := credStoreKey("alice", "wiki")
	if err := Secure().SaveUserSecret(key, "bob", "bob-key"); err != nil {
		t.Fatalf("connect bob's own: %v", err)
	}
	Secure().db.Set(secureAPITable, secureCredUserDestKey(key, "bob"), credDestinationPrint(stored))
	if err := call(run("own", nil), "POST"); err != nil {
		t.Errorf("his own account, connected: %v", err)
	}
	want := []string{"GET Bearer alice-key", "POST Bearer alice-key", "POST Bearer alice-key", "POST Bearer bob-key"}
	if strings.Join(*seen, " | ") != strings.Join(want, " | ") {
		t.Errorf("what reached the server:\n got %v\nwant %v", *seen, want)
	}

	c, ok := Secure().resolveFor(run("", nil), "wiki")
	if !ok || !c.appLend {
		t.Fatal("the run did not resolve the lent copy")
	}
	if err := Secure().Save(c, "x"); err == nil {
		t.Error("the copy lent for a run was saved over the owner's record")
	}
	if stored, _ := Secure().LoadUser("alice", "wiki"); len(stored.SharedReadOnly) != 0 {
		t.Errorf("lending for a run changed the stored record: %+v", stored.SharedReadOnly)
	}
}

// A plain fetch from bob's run of alice's app goes through her credential
// for the host as the app lends it, and not when the app withholds it. The
// raw key is never handed to the script in his run, though it would be in
// hers.
func TestAnAppRunForSomeoneElseRoutesAndNeverHandsOutTheKey(t *testing.T) {
	srv, _ := appRunTestCred(t)
	bob := &ToolSession{Username: "alice", CredentialPerson: "bob"}
	if name, err := Secure().autoRouteFor(bob, srv.URL+"/page"); err != nil || name != "wiki" {
		t.Errorf("bob's plain fetch: routed %q, %v", name, err)
	}
	bob.CredentialLend = func(string) string { return "withhold" }
	if name, _ := Secure().autoRouteFor(bob, srv.URL+"/page"); name == "wiki" {
		t.Error("a withheld key was routed")
	}
	hook := func(sess *ToolSession) *SandboxHook {
		return &SandboxHook{Capabilities: []string{"secret:wiki"}, Sess: sess, ToolName: "app_action:notes:go"}
	}
	if got := hookSecret(t, hook(&ToolSession{Username: "alice", CredentialPerson: "bob"}), "wiki"); strings.Contains(got, "alice-key") {
		t.Errorf("the owner's raw key was handed to a script in bob's run: %s", got)
	}
	if got := hookSecret(t, hook(&ToolSession{Username: "alice"}), "wiki"); !strings.Contains(got, "alice-key") {
		t.Errorf("the owner's own run lost her key: %s", got)
	}
}

// A credential an app of alice's lends bob is one he can put his own key on,
// in Connected accounts as for one lent to him directly; then his run of the
// app goes out with it. Nobody else may, and nothing else is listed.
func TestAPersonConnectsTheirOwnKeyForAnAppLend(t *testing.T) {
	srv, seen := appRunTestCred(t)
	prev := appLendsFn
	t.Cleanup(func() { appLendsFn = prev })
	Secure().SetAppLends(func(person string) [][3]string {
		if person == "bob" {
			return [][3]string{{"alice", "wiki", "Case prep"}}
		}
		return nil
	})
	if err := Secure().SaveSharedAccount("alice", "wiki", "dana", "dana-key"); err == nil {
		t.Error("someone no app lends it to connected a key for it")
	}
	var listed []PerUserConnection
	for _, c := range Secure().LentConnectionsFor("bob") {
		if c.Owner == "alice" && c.Name == "wiki" {
			listed = append(listed, c)
		}
	}
	if len(listed) != 1 || listed[0].Connected || !strings.Contains(listed[0].Description, "Case prep") {
		t.Fatalf("bob's Connected accounts: %+v", listed)
	}
	if err := Secure().SaveSharedAccount("alice", "wiki", "bob", "bob-key"); err != nil {
		t.Fatalf("bob connecting his own: %v", err)
	}
	if !Secure().HasSharedAccount("alice", "wiki", "bob") {
		t.Error("his key is not shown as connected")
	}
	var used []string
	sess := &ToolSession{Username: "alice", CredentialPerson: "bob", CredentialLend: func(string) string { return "own" },
		CredentialUsed: func(name string) { used = append(used, name) }}
	if _, err := Secure().DispatchToolCallArgs(sess, "wiki", map[string]any{"url": srv.URL + "/page", "method": "GET"}); err != nil {
		t.Fatalf("his run with his own key: %v", err)
	}
	if len(used) != 1 || used[0] != "wiki" {
		t.Errorf("the app was not told which of alice's credentials it used: %v", used)
	}
	if got := (*seen)[len(*seen)-1]; got != "GET Bearer bob-key" {
		t.Errorf("went out as %q", got)
	}
}

// An agent or pipeline an app's script runs builds sessions of its own, which
// carry the app's rules on their context (core/appreach) rather than as
// fields: a run for bob reaches alice's key as the app lends it, the run's
// rules hear the use and the write that waits for his own account, a key the
// app keeps out is reached by no run, hers included, and a session that sets
// the rules itself (an app script's) goes by its own.
func TestAnAppsAgentRunMeetsTheAppsRulesFromItsContext(t *testing.T) {
	srv, seen := appRunTestCred(t)
	var used, waits []string
	lend := map[string]string{}
	off := map[string]bool{}
	rules := func(person string) appreach.Rules {
		return appreach.Rules{Person: person,
			Lend:          func(n string) string { return lend[n] },
			Off:           func(n string) bool { return off[n] },
			Used:          func(n string) { used = append(used, n) },
			ConnectNeeded: func(owner, n string) { waits = append(waits, owner+"/"+n) }}
	}
	run := func(person string) *ToolSession {
		return &ToolSession{Username: "alice", AgentID: "dm", Ctx: appreach.With(context.Background(), rules(person))}
	}
	call := func(sess *ToolSession, method string) error {
		_, err := Secure().DispatchToolCallArgs(sess, "wiki", map[string]any{"url": srv.URL + "/page", "method": method, "body": "{}"})
		return err
	}
	if err := call(run("bob"), "GET"); err != nil {
		t.Fatalf("a read on her key, lent for reads: %v", err)
	}
	if len(used) != 1 || used[0] != "wiki" {
		t.Errorf("the use was not heard: %v", used)
	}
	if err := call(run("bob"), "POST"); err == nil || !strings.Contains(err.Error(), "Connected accounts") {
		t.Errorf("a write on a key lent for reads: %v", err)
	}
	if len(waits) != 1 || waits[0] != "alice/wiki" {
		t.Errorf("the wait for his own account was not heard: %v", waits)
	}
	lend["wiki"] = "withhold"
	if err := call(run("bob"), "GET"); err == nil {
		t.Error("a withheld key was reached")
	}
	if err := call(run(""), "POST"); err != nil {
		t.Errorf("her own run of the app was narrowed: %v", err)
	}
	// A script's session sets the rules itself, and goes by them.
	script := run("bob")
	script.CredentialUsed = func(string) {}
	if err := call(script, "POST"); err != nil {
		t.Errorf("a session's own rules were overridden by its context's: %v", err)
	}
	off["wiki"] = true
	if !run("").CredentialDenied("wiki") {
		t.Error("a key the app keeps out is not denied")
	}
	if err := call(run(""), "GET"); err == nil {
		t.Error("a key the app keeps out was reached by her own run")
	}
	want := []string{"GET Bearer alice-key", "POST Bearer alice-key", "POST Bearer alice-key"}
	if strings.Join(*seen, " | ") != strings.Join(want, " | ") {
		t.Errorf("what reached the server:\n got %v\nwant %v", *seen, want)
	}
}

// Deleting a deployment credential takes what people and its grant put on it
// with it, as deleting a person's own does: a credential made again under the
// name, pointing somewhere else, must not send their old token as its bearer,
// post their refresh token or the old password to its token URL, or use
// their pasted key. Another credential's are left alone.
func TestADeletedCredentialLeavesNothingForTheNextOfItsName(t *testing.T) {
	secureAPITestStore(t)
	s := Secure()
	for _, name := range []string{"wiki", "other"} {
		if err := s.Save(SecureCredential{Name: name, Type: SecureCredBearer, AllowedURLPattern: "https://" + name + ".example/*"}, "machine-key"); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveUserToken(name, "alice", CredOAuthToken{AccessToken: "OLD-ACCESS", RefreshToken: "OLD-REFRESH", Expiry: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveUserSecret(name, "bob", "BOB-KEY"); err != nil {
			t.Fatal(err)
		}
		if err := s.SavePassword(name, "OLD-PASSWORD"); err != nil {
			t.Fatal(err)
		}
		s.db.CryptSet(secureAPITable, oauthTokenKey(name), "OLD-MACHINE-TOKEN")
	}
	left := func(name string) []string {
		var out []string
		for _, k := range s.db.Keys(secureAPITable) {
			if k == name || strings.HasPrefix(k, name+"__") {
				out = append(out, k)
			}
		}
		return out
	}
	before := len(left("other"))
	if err := s.Delete("wiki"); err != nil {
		t.Fatal(err)
	}
	if got := left("wiki"); len(got) != 0 {
		t.Errorf("deleting wiki left %v", got)
	}
	if got := left("other"); len(got) != before {
		t.Errorf("deleting wiki took another credential's: %d of %d left", len(got), before)
	}
}

// deletionCredStore is one store for accounts and credentials, as production
// has it, with users in it.
func deletionCredStore(t *testing.T, users ...string) Database {
	t.Helper()
	adb := &DBase{Store: kvlite.MemStore()}
	for _, u := range users {
		adb.Set(AuthTable, "user:"+u, AuthUser{Username: u})
	}
	prevAuth := AuthDB
	AuthDB = func() Database { return adb }
	secureAPIInstanceMu.Lock()
	saved := secureAPIInstance
	secureAPIInstance = &SecureAPI{db: adb}
	secureAPIInstanceMu.Unlock()
	t.Cleanup(func() {
		AuthDB = prevAuth
		secureAPIInstanceMu.Lock()
		secureAPIInstance = saved
		secureAPIInstanceMu.Unlock()
	})
	return adb
}

// Deleting an account deletes the credentials it owned, their key and their
// lends: the people one was lent to stop calling out with it, and a new
// account later given the name has none of them.
func TestADeletedAccountsCredentialsGoWithIt(t *testing.T) {
	adb := deletionCredStore(t, "alice", "bob")
	if err := Secure().Save(SecureCredential{Name: "wiki", Owner: "alice", Type: SecureCredBearer,
		BaseURL: "https://wiki.example.test"}, "alice-secret-key"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil); err != nil {
		t.Fatal(err)
	}
	AuthDeleteUser(adb, "alice")
	if c, ok := Secure().Resolve("wiki", "bob"); ok && c.Owner == "alice" {
		t.Error("the person it was lent to still resolves a deleted owner's credential")
	}
	if _, ok := Secure().loadSecret(credStoreKey("alice", "wiki")); ok {
		t.Error("a deleted owner's API key is still stored")
	}
	adb.Set(AuthTable, "user:alice", AuthUser{Username: "alice"})
	if _, ok := Secure().Resolve("wiki", "alice"); ok {
		t.Error("a new account given the name has the deleted owner's credential")
	}
}

// Deleting an account deletes the keys it put on credentials: its own on one
// each person keys, and its own on one lent to it. A new account given the
// name starts unconnected.
func TestADeletedAccountsOwnKeysGoWithIt(t *testing.T) {
	adb := deletionCredStore(t, "alice", "bob")
	if err := Secure().Save(SecureCredential{Name: "jira", Type: SecureCredBearer, CredScope: "per_user",
		BaseURL: "https://jira.example.test"}, "admin-typed"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().SaveUserSecret("jira", "bob", "bob-personal-jira-key"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().Save(SecureCredential{Name: "wiki", Owner: "alice", Type: SecureCredBearer,
		BaseURL: "https://wiki.example.test"}, "alice-key"); err != nil {
		t.Fatal(err)
	}
	Secure().SetCredentialShares("alice", "wiki", []string{"bob"}, nil)
	if err := Secure().SaveSharedAccount("alice", "wiki", "bob", "bob-own-wiki-key"); err != nil {
		t.Fatal(err)
	}
	AuthDeleteUser(adb, "bob")
	if _, ok := Secure().loadUserSecret("jira", "bob"); ok {
		t.Error("the deleted account's own key on a per-person credential remains")
	}
	if _, ok := Secure().loadUserSecret(credStoreKey("alice", "wiki"), "bob"); ok {
		t.Error("the deleted account's own key on a credential lent to it remains")
	}
	if _, ok := Secure().loadUserSecret("jira", "alice"); ok {
		t.Error("setup: alice has no key")
	}
	adb.Set(AuthTable, "user:bob", AuthUser{Username: "bob"})
	c, _ := Secure().Load("jira")
	if Secure().UserConnected(c, "bob") {
		t.Error("a new account given the name is connected with the deleted account's key")
	}
	if _, ok := Secure().LoadUser("alice", "wiki"); !ok {
		t.Error("someone else's credential went with the deleted account")
	}
}

// A deleted account comes off the agents a write lend was narrowed to: left,
// it held a later write lend to whoever is next given the name to reads.
func TestADeletedRecipientsWriteScopeGoes(t *testing.T) {
	deletionCredStore(t, "alice", "bob")
	if err := Secure().Save(SecureCredential{Name: "wiki", Owner: "alice", Type: SecureCredBearer,
		BaseURL: "https://wiki.example.test"}, "alice-key"); err != nil {
		t.Fatal(err)
	}
	if err := Secure().LendForAgent("alice", "wiki", "agent-1", []string{"bob"}, true); err != nil {
		t.Fatal(err)
	}
	Secure().forgetRecipient("bob")
	if err := Secure().SetCredentialShares("alice", "wiki", nil, []string{"bob"}); err != nil {
		t.Fatal(err)
	}
	c, _ := Secure().LoadUser("alice", "wiki")
	if readOnlyForUser(c, "bob", "agent-2") {
		t.Errorf("a write lend made by hand is held to reads by a deleted account's scope: %v", c.SharedWriteForAgents)
	}
}

// A deployment credential an administrator lends a deployment app is reached
// by whoever the app runs for, its owner included, though none of them may
// use it otherwise: on reads alone when lent for reads. Their own credential
// comes first, the deployment's lend before the owner's, a person who may use
// it anyway is not narrowed, a credential each person keys for themselves is
// never lent, and the copy lent for a run can never be saved.
func TestADeploymentAppReachesTheDeploymentsKeyAsLent(t *testing.T) {
	secureAPITestStore(t)
	// Administrators only so their own credentials may point at the test
	// server on loopback; being one gives no reach to a deployment credential.
	adminUsers(t, "alice", "bob")
	var seen []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	pattern := imageHostPattern(srv.URL)
	if err := Secure().Save(SecureCredential{Name: "news", Type: SecureCredBearer, BaseURL: srv.URL, AllowedURLPattern: pattern, AllowedUsers: []string{"root"}}, "deploy-key"); err != nil {
		t.Fatalf("save: %v", err)
	}
	run := func(user, person, lend string) *ToolSession {
		s := &ToolSession{Username: user, CredentialPerson: person}
		if lend != "" {
			s.DeploymentLend = func(name string) string {
				if name == "news" {
					return lend
				}
				return ""
			}
		}
		return s
	}
	call := func(sess *ToolSession, method string) error {
		_, err := Secure().DispatchToolCallArgs(sess, "news", map[string]any{"url": srv.URL + "/page", "method": method, "body": "{}"})
		return err
	}
	last := func() string {
		mu.Lock()
		defer mu.Unlock()
		if len(seen) == 0 {
			return ""
		}
		return seen[len(seen)-1]
	}

	if err := call(run("alice", "bob", ""), "GET"); err == nil {
		t.Fatal("a deployment credential nobody lent was reached by someone not allowed it")
	}
	if err := call(run("alice", "bob", "read"), "GET"); err != nil || last() != "GET Bearer deploy-key" {
		t.Errorf("a read on a key lent for reads: %v %q", err, last())
	}
	if err := call(run("alice", "bob", "read"), "POST"); err == nil {
		t.Error("a write went out on a key lent for reads")
	}
	if err := call(run("alice", "bob", "write"), "POST"); err != nil || last() != "POST Bearer deploy-key" {
		t.Errorf("a write on a key lent for writes: %v %q", err, last())
	}
	// The owner's own run, and they may not use it either.
	if err := call(run("alice", "", "read"), "GET"); err != nil {
		t.Errorf("the owner's own run of the app was not lent it: %v", err)
	}
	if err := call(run("alice", "", ""), "GET"); err == nil {
		t.Error("the owner reached the deployment's key with no lend")
	}
	// Someone allowed it anyway reaches it as always, writes included.
	if err := call(run("alice", "root", "read"), "POST"); err != nil {
		t.Errorf("a person allowed the key was narrowed by the app's lend: %v", err)
	}
	// The deployment's lend before the owner's lend of a key of the same name.
	if err := Secure().Save(SecureCredential{Name: "news", Type: SecureCredBearer, Owner: "alice", BaseURL: srv.URL, AllowedURLPattern: pattern}, "alice-key"); err != nil {
		t.Fatal(err)
	}
	if err := call(run("alice", "bob", "read"), "GET"); err != nil || last() != "GET Bearer deploy-key" {
		t.Errorf("the owner's lend went ahead of the deployment's: %v %q", err, last())
	}
	// The person's own credential before either.
	if err := Secure().Save(SecureCredential{Name: "news", Type: SecureCredBearer, Owner: "bob", BaseURL: srv.URL, AllowedURLPattern: pattern}, "bob-key"); err != nil {
		t.Fatal(err)
	}
	if err := call(run("alice", "bob", "read"), "GET"); err != nil || last() != "GET Bearer bob-key" {
		t.Errorf("the person's own key did not come first: %v %q", err, last())
	}

	c, ok := Secure().deploymentLent(run("alice", "carol", "read"), "news")
	if !ok || !c.appLend || !c.lentForReads {
		t.Fatalf("the lent copy: %v %+v", ok, c)
	}
	if err := Secure().Save(c, "x"); err == nil {
		t.Error("the copy lent for a run was saved over the deployment's record")
	}
	if stored, _ := Secure().Load("news"); len(stored.AllowedUsers) != 1 {
		t.Errorf("lending for a run changed the stored record: %v", stored.AllowedUsers)
	}
	if err := Secure().Save(SecureCredential{Name: "mine", Type: SecureCredBearer, BaseURL: srv.URL, AllowedURLPattern: pattern, CredScope: "per_user"}, "unused"); err != nil {
		t.Fatal(err)
	}
	if _, ok := Secure().deploymentLent(&ToolSession{Username: "alice", DeploymentLend: func(string) string { return "write" }}, "mine"); ok {
		t.Error("a credential each person keys for themselves was lent")
	}
}

// A name typed into a credential form is made into one rather than refused,
// and a name a credential already has is kept as it is, so an older record
// stays editable under its own name.
func TestATypedCredentialNameIsMadeIntoOne(t *testing.T) {
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	for typed, want := range map[string]string{
		"github_api":              "github_api",
		"_internal":               "_internal",
		" My Confluence ":         "my_confluence",
		"Team--Wiki (v2)!":        "team_wiki_v2",
		"???":                     "",
		strings.Repeat("Ab ", 40): strings.TrimRight(strings.Repeat("ab_", 22)[:64], "_"),
	} {
		if got := s.TypedName("alice", typed); got != want {
			t.Errorf("%q saved as %q, want %q", typed, got, want)
		}
	}
	// One saved before the "__" rule: its own name, for its owner only.
	s.db.Set(secureAPITable, credStoreKey("alice", "old__name"), SecureCredential{Name: "old__name", Owner: "alice"})
	if got := s.TypedName("alice", "old__name"); got != "old__name" {
		t.Errorf("an existing record was renamed to %q", got)
	}
	if got := s.TypedName("bob", "old__name"); got != "old_name" {
		t.Errorf("someone else's record kept bob's typed name: %q", got)
	}
}

// A call a connection makes goes with the reach of whoever set the connection
// up: a credential made for one call (keyless, scoped to the service's host,
// or carrying the connection's own key) has no owner, and no owner read as
// the deployment's own, so a connection somebody who is not an administrator
// made reached the machine gohort runs on. Now it does not; an
// administrator's, or one with no maker named, still does.
func TestAConnectionReachesWhatItsMakerMay(t *testing.T) {
	s := reachFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer srv.Close()
	sess := &ToolSession{Username: "alice"}
	for _, by := range []string{"", "root"} {
		if _, err := s.DispatchHostScoped(sess, srv.URL, by, ToolCallRequest{URL: srv.URL + "/x"}); err != nil {
			t.Errorf("a keyless call of a connection made by %q: %v", by, err)
		}
	}
	if _, err := s.DispatchHostScoped(sess, srv.URL, "alice", ToolCallRequest{URL: srv.URL + "/x"}); err == nil || !strings.Contains(err.Error(), "machine gohort runs on") {
		t.Errorf("a keyless call of alice's connection reached this machine: %v", err)
	}
	for _, by := range []string{"root", "alice"} {
		cred, err := ConnectionSignIn{Name: "svc", Send: "bearer", Secret: "k", Addresses: []string{srv.URL}, MadeBy: by}.Credential()
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.DispatchConnection(sess, cred, ToolCallRequest{URL: srv.URL + "/x"})
		if refused := err != nil && strings.Contains(err.Error(), "machine gohort runs on"); refused != (by == "alice") {
			t.Errorf("a keyed call of a connection made by %s: %v", by, err)
		}
	}
}
