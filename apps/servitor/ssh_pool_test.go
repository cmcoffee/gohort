package servitor

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
	"golang.org/x/crypto/ssh"
)

// An SSH host key is trusted the first time and pinned: a different key later
// is refused, until the system is saved again.

func newHostKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// pinHostKeysInMemory gives a test that connects to a test SSH server a store
// to pin its host key in, as the app has once it is running: with none, no
// host key is trusted.
func pinHostKeysInMemory(t *testing.T) {
	t.Helper()
	if hostKeyStore != nil {
		return
	}
	hostKeyStore = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { hostKeyStore = nil })
}

func TestAHostKeyIsPinnedOnFirstUse(t *testing.T) {
	prev := hostKeyStore
	hostKeyStore = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { hostKeyStore = prev })

	first, second := newHostKey(t), newHostKey(t)
	cb := pinnedHostKey("alice", "sys1", "box.example:22")
	if err := cb("box.example:22", nil, first); err != nil {
		t.Fatalf("first contact should be trusted: %v", err)
	}
	if err := cb("box.example:22", nil, first); err != nil {
		t.Fatalf("the same key again should pass: %v", err)
	}
	if err := cb("box.example:22", nil, second); err == nil || !strings.Contains(err.Error(), "CHANGED") {
		t.Fatalf("a different key should be refused: %v", err)
	}
	forgetHostKey("alice", "sys1", "box.example", 22)
	if err := cb("box.example:22", nil, second); err != nil {
		t.Fatalf("after re-saving the system, the new key should be trusted: %v", err)
	}
}

// A pin is a system's own. Another user saving a system at the same address
// does not clear it (that let anybody re-trust whatever answered on
// somebody else's next connection, password and all), and a pin made by
// address alone before pins were per system still holds.
func TestAHostKeyPinIsTheSystemsOwn(t *testing.T) {
	prev := hostKeyStore
	hostKeyStore = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { hostKeyStore = prev })
	real, fake := newHostKey(t), newHostKey(t)

	alice := pinnedHostKey("alice", "sys1", "box.example:22")
	if err := alice("box.example:22", nil, real); err != nil {
		t.Fatal(err)
	}
	forgetHostKey("mallory", "sysX", "box.example", 22) // mallory saves a system at the same host
	if err := alice("box.example:22", nil, fake); err == nil {
		t.Fatal("another user's save cleared this system's pin")
	}
	// mallory's own system trusts afresh, and that does not touch alice's.
	if err := pinnedHostKey("mallory", "sysX", "box.example:22")("box.example:22", nil, fake); err != nil {
		t.Fatalf("mallory's own system: %v", err)
	}
	if err := alice("box.example:22", nil, real); err != nil {
		t.Fatalf("alice's pin moved: %v", err)
	}

	// A pin made by address alone before this.
	hostKeyStore.Set(hostKeyTable, "old.example:22", ssh.FingerprintSHA256(real))
	bob := pinnedHostKey("bob", "sys2", "old.example:22")
	if err := bob("old.example:22", nil, fake); err == nil {
		t.Fatal("an older pin was not honoured")
	}
	if err := bob("old.example:22", nil, real); err != nil {
		t.Fatalf("the pinned key: %v", err)
	}
	// Bob saving his system (a rebuilt machine) trusts its new key.
	forgetHostKey("bob", "sys2", "old.example", 22)
	if err := bob("old.example:22", nil, fake); err != nil {
		t.Fatalf("after bob re-saved his system: %v", err)
	}
}

// With no store to pin host keys in, no key is trusted: accepting whatever
// answered would hand the saved password to anybody in the middle.
func TestNoHostKeyIsTrustedWithoutAStore(t *testing.T) {
	prev := hostKeyStore
	hostKeyStore = nil
	t.Cleanup(func() { hostKeyStore = prev })
	err := pinnedHostKey("alice", "sys1", "box.example:22")("box.example:22", nil, newHostKey(t))
	if err == nil || !strings.Contains(err.Error(), "cannot be checked") {
		t.Fatalf("a host key was trusted with no store to pin it in: %v", err)
	}
}

// A key a connection was refused for is kept for the owner to see, and only
// that key can be trusted in its place; trusted, it is the pin and the old
// one is refused.
func TestARefusedHostKeyIsTrustedOnlyByName(t *testing.T) {
	prev := hostKeyStore
	hostKeyStore = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { hostKeyStore = prev })
	old, rebuilt, other := newHostKey(t), newHostKey(t), newHostKey(t)
	addr := "box.example:22"
	cb := pinnedHostKey("alice", "sys1", addr)
	cb(addr, nil, old)
	if pinned, offered := hostKeyState("alice", "sys1", addr); pinned != ssh.FingerprintSHA256(old) || offered != "" {
		t.Fatalf("after first contact: pinned %q offered %q", pinned, offered)
	}
	if err := cb(addr, nil, rebuilt); err == nil || !strings.Contains(err.Error(), "Trust new key") {
		t.Fatalf("a changed key: %v", err)
	}
	pinned, offered := hostKeyState("alice", "sys1", addr)
	if pinned != ssh.FingerprintSHA256(old) || offered != ssh.FingerprintSHA256(rebuilt) {
		t.Fatalf("the refused key is not kept beside the pin: pinned %q offered %q", pinned, offered)
	}
	if _, o := hostKeyState("bob", "sys1", addr); o != "" {
		t.Error("another person's system sees the refused key")
	}
	if err := trustHostKey("alice", "sys1", addr, ssh.FingerprintSHA256(other)); err == nil {
		t.Error("a key the host never presented was trusted")
	}
	if err := trustHostKey("alice", "sys1", addr, ssh.FingerprintSHA256(rebuilt)); err != nil {
		t.Fatalf("trusting the refused key: %v", err)
	}
	if pinned, offered := hostKeyState("alice", "sys1", addr); pinned != ssh.FingerprintSHA256(rebuilt) || offered != "" {
		t.Errorf("after trusting: pinned %q offered %q", pinned, offered)
	}
	var left string
	if hostKeyStore.Get(hostKeyOfferedTable, hostPinKey("alice", "sys1", addr), &left) {
		t.Errorf("the trusted key is still kept as refused: %q", left)
	}
	if err := cb(addr, nil, rebuilt); err != nil {
		t.Errorf("the trusted key: %v", err)
	}
	if err := cb(addr, nil, old); err == nil {
		t.Error("the old key still passes")
	}
	if _, offered := hostKeyState("alice", "sys1", addr); offered != ssh.FingerprintSHA256(old) {
		t.Errorf("the latest refused key is not the one shown: %q", offered)
	}
}
