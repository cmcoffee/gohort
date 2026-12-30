package servitor

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// gohortDataFixture points gohort's data folder at a temp dir and returns it.
func gohortDataFixture(t *testing.T) string {
	t.Helper()
	data := filepath.Join(t.TempDir(), "data")
	prev := WorkspacesDir()
	SetWorkspacesDir(filepath.Join(data, "workspaces"))
	t.Cleanup(func() { SetWorkspacesDir(prev) })
	return data
}

// A command naming gohort's data folder, or its database file, is caught; a
// neighbouring path that only starts the same way is not.
func TestACommandNamingGohortsDataIsCaught(t *testing.T) {
	data := gohortDataFixture(t)
	for _, cmd := range []string{
		"cat " + data + "/workspaces/.agents/u/a/board.md",
		"ls -la " + data,
		"sqlite3 '" + data + "/gohort.db' .tables",
		"cd /srv && strings gohort.db | head",
		"find / -path " + data + "* -name '*.md'",
	} {
		if !namesGohortData(cmd) {
			t.Errorf("not caught: %s", cmd)
		}
	}
	for _, cmd := range []string{
		"ls " + data + "base",
		"cat " + data + "2/notes.txt",
		"uptime",
		"journalctl -u nginx",
	} {
		if namesGohortData(cmd) {
			t.Errorf("caught by mistake: %s", cmd)
		}
	}
}

// Only on a system that is this machine: one that runs commands here, or an
// SSH system whose host is this machine. Another machine, or another
// gohort's system reached through a peer, is not gohort's data.
func TestOnlyThisMachineIsGuarded(t *testing.T) {
	for _, c := range []struct {
		app  Appliance
		want bool
	}{
		{Appliance{Type: "command"}, true},
		{Appliance{Type: "ssh", Host: "localhost"}, true},
		{Appliance{Type: "ssh", Host: "127.0.0.1:22"}, true},
		{Appliance{Host: "[::1]"}, true},
		{Appliance{Type: "ssh", Host: "203.0.113.9"}, false},
		{Appliance{Type: "command", PeerName: "lab"}, false},
		{Appliance{Type: "repo"}, false},
	} {
		if got := isThisMachine(c.app); got != c.want {
			t.Errorf("%+v: isThisMachine = %v, want %v", c.app, got, c.want)
		}
	}
}

// The gate refuses it before anything a grant allows, and says why; the
// same command on another machine goes on to the ordinary gate.
func TestTheGateRefusesGohortsDataOnThisMachine(t *testing.T) {
	data := gohortDataFixture(t)
	cmd := "cat " + data + "/workspaces/.agents/u/a/board.md"
	here := &probeRun{id: "guard-test", appliance: Appliance{ID: "sys1", Name: "Lab box", Type: "command"}}
	err := here.gateCommand(cmd)
	if err == nil || !strings.Contains(err.Error(), "NOT RUN") || !strings.Contains(err.Error(), "Lab box") {
		t.Fatalf("a read of gohort's data on this machine should be refused, got %v", err)
	}
	elsewhere := &probeRun{id: "guard-test-2", appliance: Appliance{ID: "sys2", Type: "ssh", Host: "203.0.113.9"}}
	if err := elsewhere.gateCommand(cmd); err != nil {
		t.Errorf("the same read on another machine is an ordinary read: %v", err)
	}
	if err := here.gateCommand("uptime"); err != nil {
		t.Errorf("an ordinary read on this machine was refused: %v", err)
	}
}

// What decides is the address a connection reached, not what the system's
// host looked up to beforehand: the guard's own lookup and the dial's could
// answer differently. Here the system's host is a name that resolves nowhere,
// so the lookup says "elsewhere", and the connection reached this machine.
// A command naming gohort's data is refused before a session opens, run
// directly or typed into an interactive session; another command goes on to
// the server (which rejects every session, so it fails there instead).
func TestACommandOverAConnectionToThisMachineIsRefused(t *testing.T) {
	data := gohortDataFixture(t)
	key, pub := newTestKey(t, "")
	host, port, _ := testSSHServer(t, pub)
	s := &Servitor{}
	s.input.host, s.input.port, s.input.user = host, port, "tester"
	s.input.key_pem, s.input.no_home_key = key, true
	if err := s.connect(); err != nil {
		t.Fatal(err)
	}
	defer s.conn.Close()

	read := "cat " + data + "/gohort.db"
	if _, err := execOverSSH(context.Background(), s.conn, read); err == nil || !strings.Contains(err.Error(), "NOT RUN") {
		t.Errorf("a command naming gohort's data over a connection to this machine: %v", err)
	}
	if _, err := execOverSSH(context.Background(), s.conn, "uptime"); err == nil || strings.Contains(err.Error(), "NOT RUN") {
		t.Errorf("another command should reach the server, which refuses its session: %v", err)
	}

	pr := &probeRun{appliance: Appliance{ID: "sys", Name: "box", Type: "ssh", Host: "elsewhere.invalid"}, a: s}
	if isThisMachine(pr.appliance) {
		t.Fatal("fixture: the host's own lookup must say elsewhere")
	}
	if err := pr.gateLine(read, nil, true); err == nil || !strings.Contains(err.Error(), "NOT RUN") {
		t.Errorf("a typed line naming gohort's data over a connection to this machine: %v", err)
	}
	if err := pr.gateLine("uptime", nil, true); err != nil {
		t.Errorf("a typed line not naming gohort's data was refused: %v", err)
	}

	// All of 127.0.0.0/8 is this machine, not only the address lo lists.
	if !addrIsThisMachine(&net.TCPAddr{IP: net.ParseIP("127.0.0.53"), Port: 22}) || !addrIsThisMachine(&net.TCPAddr{IP: net.IPv6loopback, Port: 22}) || addrIsThisMachine(&net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 22}) || addrIsThisMachine(nil) {
		t.Error("addrIsThisMachine: loopback is this machine, a documentation address and no address are not")
	}
}
