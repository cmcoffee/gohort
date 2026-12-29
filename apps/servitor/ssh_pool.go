package servitor

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"golang.org/x/crypto/ssh"
)

// --- SSH connection pool ---
// Connections are keyed by (userID, applianceID) and reused across chat/map/terminal
// calls. A connection is only closed on explicit disconnect or when it is found dead.

type sshPoolEntry struct {
	mu   sync.Mutex
	conn *ssh.Client
}

var sshConnPool sync.Map

// "userID:applianceID" → *sshPoolEntry

// sshDialLocks holds one dial at a time per user+system, so commands that
// arrive together share one sign-in rather than each making its own.
var sshDialLocks sync.Map // "userID:applianceID" → *sync.Mutex

// sshAuthRefused remembers a sign-in the system refused, for authRefusalHold.
//
// A refused sign-in is not worth repeating: the same credentials get the same
// answer. Repeating it is what got a system to lock this machine out. An
// investigation sends its first few commands together, each dialled and was
// refused on its own, and after five refusals in a few seconds the system
// stopped accepting connections from here for ten minutes, then did it again.
// Saving the system clears it (dropConn), so new credentials are tried at once.
var sshAuthRefused sync.Map // "userID:applianceID" → authRefusal

type authRefusal struct {
	err error
	at  time.Time
}

const authRefusalHold = time.Minute

// acquireConn returns a live *ssh.Client for the given user+appliance, reusing
// an existing pooled connection if still alive, or dialling a fresh one.
func acquireConn(userID string, appliance Appliance) (*ssh.Client, error) {
	key := userID + ":" + appliance.ID
	if v, ok := sshConnPool.Load(key); ok {
		e := v.(*sshPoolEntry)
		e.mu.Lock()
		if connIsAlive(e.conn) {
			c := e.conn
			e.mu.Unlock()
			return c, nil
		}
		e.conn.Close()
		e.conn = nil
		e.mu.Unlock()
		sshConnPool.Delete(key)
	}

	lock, _ := sshDialLocks.LoadOrStore(key, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()
	// Another caller may have connected while this one waited.
	if v, ok := sshConnPool.Load(key); ok {
		if c := v.(*sshPoolEntry).conn; connIsAlive(c) {
			return c, nil
		}
	}
	if v, ok := sshAuthRefused.Load(key); ok {
		if r := v.(authRefusal); time.Since(r.at) < authRefusalHold {
			return nil, fmt.Errorf("%w (not retried for a minute, so the system does not lock this machine out; saving the system tries again)", r.err)
		}
		sshAuthRefused.Delete(key)
	}

	a := dialerFor(appliance)
	if err := a.connect(); err != nil {
		if strings.Contains(err.Error(), "unable to authenticate") {
			sshAuthRefused.Store(key, authRefusal{err: err, at: time.Now()})
		}
		return nil, err
	}
	e := &sshPoolEntry{conn: a.conn}
	sshConnPool.Store(key, e)
	return a.conn, nil
}

// dialerFor is the connection a saved system makes: its address, its own
// credentials, and whether it may fall back to the server's key.
func dialerFor(appliance Appliance) *Servitor {
	a := &Servitor{}
	a.input.pin_owner, a.input.pin_system = appliance.Owner, appliance.ID
	a.input.host = appliance.Host
	a.input.port = appliance.Port
	if a.input.port == 0 {
		a.input.port = 22
	}
	a.input.user = appliance.User
	if a.input.user == "" {
		a.input.user = "root"
	}
	a.input.password = appliance.Password
	a.input.key_pem = appliance.PrivateKey
	// The service account's own key is the operator's identity: only an
	// administrator's appliance may borrow it, and only one a proved
	// administrator saved (Appliance.ServerKey). Any user can type a host,
	// user and port, and falling back to it let them sign in as the operator
	// anywhere that key is trusted, localhost included.
	a.input.no_home_key = !mayUseServerKey(appliance)
	return a
}

// dropConn closes and removes the pooled connection for a user+appliance.
func dropConn(userID, applianceID string) {
	key := userID + ":" + applianceID
	sshAuthRefused.Delete(key)
	if v, loaded := sshConnPool.LoadAndDelete(key); loaded {
		v.(*sshPoolEntry).conn.Close()
	}
}

// connIsAlive probes an SSH client by opening and immediately closing a session.
func connIsAlive(c *ssh.Client) bool {
	if c == nil {
		return false
	}
	sess, err := c.NewSession()
	if err != nil {
		return false
	}
	sess.Close()
	return true
}

// hostKeyStore holds the SSH host keys pinned on first use, keyed by the
// system's owner, the system, and "host:port". Set once the app's store is
// known: RegisterRoutes for the web, Main for a command-line run. With none,
// no connection is made (pinnedHostKey).
//
// Per owner and system, not per host: pinned by host alone, any user saving a
// system at the same address cleared everybody's pin, and the next connection
// of anybody's trusted whatever answered, password and all. A pin made by host
// alone before this still counts, until the system's own pin takes its place.
var hostKeyStore Database

const hostKeyTable = "ssh_host_keys"

// hostKeyOfferedTable keeps, per system pin, the key a refused connection
// presented: what its owner is shown, and the only key Trust new key takes.
const hostKeyOfferedTable = "ssh_host_keys_offered"

// pinnedHostKey is trust on first use. The first key a host presents is
// recorded; a later connection presenting a different one is refused rather
// than handed the saved password, which is what accepting any key did for
// anybody able to sit between gohort and the machine. The refused key is
// kept for the owner to see, and they trust it by name (trustHostKey), for a
// machine that was really rebuilt.
//
// With no store to keep pins in, every key is refused: trusting whatever
// answered would hand the saved password to anybody between gohort and the
// machine, which is the attack the pin exists to stop. Flagged by a dynamic
// security scan, 2026-12-29 (it used to accept any key there).
func pinnedHostKey(owner, system, addr string) ssh.HostKeyCallback {
	if hostKeyStore == nil {
		return func(string, net.Addr, ssh.PublicKey) error {
			return fmt.Errorf("the SSH host key for %s cannot be checked: servitor has no store to pin host keys in, so the connection is refused rather than trusting whatever answered", addr)
		}
	}
	k := hostPinKey(owner, system, addr)
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		fp := ssh.FingerprintSHA256(key)
		var pinned string
		if !hostKeyStore.Get(hostKeyTable, k, &pinned) {
			// No pin of this system's own yet: one made by host alone
			// before pins were per system still holds, and becomes its own.
			hostKeyStore.Get(hostKeyTable, strings.ToLower(addr), &pinned)
		}
		if pinned != "" && pinned != fp {
			hostKeyStore.Set(hostKeyOfferedTable, k, fp)
			return fmt.Errorf("the SSH host key for %s has CHANGED (was %s, now %s). If the machine was rebuilt, check the new fingerprint on the machine itself, then open the system in Servitor and choose Trust new key under Host key; otherwise something may be intercepting the connection", addr, pinned, fp)
		}
		hostKeyStore.Set(hostKeyTable, k, fp)
		return nil
	}
}

// sshAddr is the "host:port" a system's host key is pinned under.
func sshAddr(host string, port int) string {
	if port == 0 {
		port = 22
	}
	return net.JoinHostPort(host, fmt.Sprint(port))
}

// hostKeyState is one system's pinned host key ("" before its first
// connection), and the different one a connection was refused for
// presenting since, if any.
func hostKeyState(owner, system, addr string) (pinned, offered string) {
	if hostKeyStore == nil {
		return "", ""
	}
	k := hostPinKey(owner, system, addr)
	if !hostKeyStore.Get(hostKeyTable, k, &pinned) {
		hostKeyStore.Get(hostKeyTable, strings.ToLower(addr), &pinned)
	}
	hostKeyStore.Get(hostKeyOfferedTable, k, &offered)
	return pinned, offered
}

// trustHostKey pins fp as one system's host key: its owner trusting the key
// a refused connection presented, after being shown it. Only that key: one
// presented after they looked is not the one they checked.
func trustHostKey(owner, system, addr, fp string) error {
	if hostKeyStore == nil {
		return fmt.Errorf("servitor has no store to pin host keys in")
	}
	_, offered := hostKeyState(owner, system, addr)
	if offered == "" || fp != offered {
		return fmt.Errorf("that is not the key the host last presented: open the system again to see the one it did")
	}
	k := hostPinKey(owner, system, addr)
	hostKeyStore.Set(hostKeyTable, k, fp)
	hostKeyStore.Unset(hostKeyOfferedTable, k)
	return nil
}

// hostPinKey is where one system's pin of its host's key is kept.
func hostPinKey(owner, system, addr string) string {
	return strings.ToLower(owner) + "\x1f" + system + "\x1f" + strings.ToLower(addr)
}

// forgetHostKey lets one system's next connection trust whatever its host
// presents: a new system, or one moved to another address. Only that
// system's pin: an empty pin, so a pin made by host alone is not consulted
// for it either, and nobody else's is touched.
func forgetHostKey(owner, system, host string, port int) {
	if hostKeyStore == nil || strings.TrimSpace(host) == "" {
		return
	}
	k := hostPinKey(owner, system, sshAddr(host, port))
	hostKeyStore.Set(hostKeyTable, k, "")
	hostKeyStore.Unset(hostKeyOfferedTable, k)
}

// mayUseServerKey is whether a system may sign in with the server's own SSH
// key: a proved administrator saved it so (ServerKey), and its owner is
// still an administrator.
func mayUseServerKey(a Appliance) bool {
	return a.ServerKey && UserIsAdmin(a.Owner)
}

// serverKeyOnSave is whether a system being saved may sign in with the
// server's own SSH key. A save that proved an administrator grants it to an
// administrator's SSH system. Any other save keeps what the system had,
// unless it points the system somewhere else: the grant was for that host,
// port and user, and an unproved save moving it to 127.0.0.1 as root is the
// hole the grant closes.
func serverKeyOnSave(req, prev Appliance, hadPrev bool, owner string, proved bool) bool {
	if req.Type != "ssh" || req.PeerName != "" || !UserIsAdmin(owner) {
		return false
	}
	if proved {
		return true
	}
	return hadPrev && prev.ServerKey && prev.Type == "ssh" &&
		prev.Host == req.Host && prev.Port == req.Port && prev.User == req.User
}
