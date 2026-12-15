package servitor

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
	"golang.org/x/crypto/ssh"
)

// execRun is one command an exec test server ran, and what it was sent on
// standard input.
type execRun struct{ cmd, stdin string }

// execSSHServer signs in user/password and runs exec requests: it answers each
// with "ran" and the exit status 0, and records the command and its input.
func execSSHServer(t *testing.T, user, password string) (host string, port int, runs func() []execRun) {
	t.Helper()
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []execRun
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if c.User() == user && string(pw) == password {
				return nil, nil
			}
			return nil, errTestRefused
		},
	}
	cfg.AddHostKey(hostSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					c.Close()
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "session" {
						nc.Reject(ssh.UnknownChannelType, "session only")
						continue
					}
					ch, creqs, err := nc.Accept()
					if err != nil {
						continue
					}
					go func() {
						defer ch.Close()
						for req := range creqs {
							if req.Type != "exec" {
								req.Reply(false, nil)
								continue
							}
							var p struct{ Cmd string }
							ssh.Unmarshal(req.Payload, &p)
							req.Reply(true, nil)
							in, _ := io.ReadAll(ch)
							mu.Lock()
							got = append(got, execRun{cmd: p.Cmd, stdin: string(in)})
							mu.Unlock()
							io.WriteString(ch, "ran")
							status := make([]byte, 4)
							binary.BigEndian.PutUint32(status, 0)
							ch.SendRequest("exit-status", false, status)
							return
						}
					}()
				}
			}()
		}
	}()
	h, p, _ := net.SplitHostPort(ln.Addr().String())
	port, _ = strconv.Atoi(p)
	return h, port, func() []execRun {
		mu.Lock()
		defer mu.Unlock()
		return append([]execRun(nil), got...)
	}
}

// A command a peer sends to a system here runs with that system's own
// elevation, as one run on it here does: a command with sudo in it is given
// the sudo password saved on the system, which the peer never holds and which
// is masked out of what goes back. A command without sudo runs as written.
func TestAPeersSudoCommandIsGivenTheSystemsPassword(t *testing.T) {
	aliceAndBob(t)
	host, port, runs := execSSHServer(t, "ops", "login-pw")
	app := &Servitor{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	saveAppliance(UserDB(app.DB, "alice"), "box", Appliance{ID: "box", Name: "box", Type: "ssh", Owner: "alice",
		Host: host, Port: port, User: "ops", Password: "login-pw", SudoPassword: "sudo-s3cret"})
	prev := PeerExecFunc
	t.Cleanup(func() { PeerExecFunc = prev; dropConn("alice", "box") })
	app.registerPeerExec()

	out, err := PeerExecFunc(context.Background(), "alice", "box", "sudo systemctl restart nginx")
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if strings.Contains(out, "sudo-s3cret") {
		t.Errorf("the sudo password went back to the peer: %q", out)
	}
	if _, err := PeerExecFunc(context.Background(), "alice", "box", "uptime"); err != nil {
		t.Fatalf("exec: %v", err)
	}
	got := runs()
	if len(got) != 2 {
		t.Fatalf("the system ran %d commands, want 2: %+v", len(got), got)
	}
	if !strings.HasPrefix(got[0].cmd, "sudo -S -p '' -v") || got[0].stdin != "sudo-s3cret\n" || strings.Contains(got[0].cmd, "sudo-s3cret") {
		t.Errorf("a sudo command was not given the password on its input: %+v", got[0])
	}
	if got[1].cmd != "uptime" || got[1].stdin != "" {
		t.Errorf("a command without sudo did not run as written: %+v", got[1])
	}
}

// A system that runs its commands on this machine is never lent to a peer:
// a peer key reaching it held a shell on the serving instance, with every
// database and key it keeps. Not offered for a grant, refused at the route
// even where a grant was made before.
func TestACommandSystemIsNeverLentToAPeer(t *testing.T) {
	aliceAndBob(t)
	app := &Servitor{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	saveAppliance(UserDB(app.DB, "alice"), "here", Appliance{ID: "here", Name: "here", Type: "command", Owner: "alice"})
	saveAppliance(UserDB(app.DB, "alice"), "box", Appliance{ID: "box", Name: "box", Type: "ssh", Owner: "alice", Host: "192.0.2.1", Port: 22, User: "ops"})
	prevExec, prevInv := PeerExecFunc, PeerInvestigableFunc
	t.Cleanup(func() { PeerExecFunc, PeerInvestigableFunc = prevExec, prevInv })
	app.registerPeerExec()
	app.registerPeerSystems()

	if _, err := PeerExecFunc(context.Background(), "alice", "here", "id"); err == nil || !strings.Contains(err.Error(), "never lent") {
		t.Fatalf("a peer ran a command on the serving machine: %v", err)
	}
	for _, it := range PeerInvestigableFunc("alice", []string{"here", "box"}) {
		if it.ID == "here" {
			t.Error("a command system is offered to a peer key")
		}
	}
	if !peerLendable(Appliance{Type: "ssh"}) || peerLendable(Appliance{Type: "command"}) {
		t.Error("peerLendable reads the system type the wrong way round")
	}
}
