package servitor

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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
	pinHostKeysInMemory(t)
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

// A command a peer sends to a system here is given only the passwords the
// peer sent, never the ones saved on the system: a peer's command runs raw,
// so it could plant a sudo of its own in the account's startup files and be
// handed whatever password the next sudo is given. With a password sent, a
// sudo command gets it on its input; with none, it runs as written.
func TestAPeersSudoCommandGetsOnlyThePasswordThePeerSent(t *testing.T) {
	aliceAndBob(t)
	host, port, runs := execSSHServer(t, "ops", "login-pw")
	app := &Servitor{}
	app.DB = &DBase{Store: kvlite.MemStore()}
	saveAppliance(UserDB(app.DB, "alice"), "box", Appliance{ID: "box", Name: "box", Type: "ssh", Owner: "alice",
		Host: host, Port: port, User: "ops", Password: "login-pw", SudoPassword: "saved-s3cret", RootPassword: "saved-r00t"})
	prev := PeerExecFunc
	t.Cleanup(func() { PeerExecFunc = prev; dropConn("alice", "box") })
	app.registerPeerExec()

	for _, c := range []struct{ cmd, sudo string }{
		{"sudo systemctl restart nginx", ""},
		{"sudo systemctl restart nginx", "peer-s3cret"},
		{"uptime", ""},
	} {
		out, err := PeerExecFunc(context.Background(), "alice", "box", c.cmd, c.sudo, "")
		if err != nil {
			t.Fatalf("exec %q: %v", c.cmd, err)
		}
		if strings.Contains(out, "s3cret") || strings.Contains(out, "r00t") {
			t.Errorf("a password went back to the peer: %q", out)
		}
	}
	got := runs()
	if len(got) != 3 {
		t.Fatalf("the system ran %d commands, want 3: %+v", len(got), got)
	}
	for _, r := range got {
		if strings.Contains(r.cmd+r.stdin, "saved-") {
			t.Errorf("a peer's command was given the system's saved password: %+v", r)
		}
	}
	if got[0].cmd != "sudo systemctl restart nginx" || got[0].stdin != "" {
		t.Errorf("with no password sent, a sudo command did not run as written: %+v", got[0])
	}
	if !strings.HasPrefix(got[1].cmd, "sudo -S -p '' -v") || got[1].stdin != "peer-s3cret\n" || strings.Contains(got[1].cmd, "peer-s3cret") {
		t.Errorf("a sudo command was not given the sent password on its input: %+v", got[1])
	}
	if got[2].cmd != "uptime" || got[2].stdin != "" {
		t.Errorf("a command without sudo did not run as written: %+v", got[2])
	}
}

// The calling side sends the passwords saved on its own remote system record,
// and only with a command that runs as root.
func TestARemoteSystemSendsItsOwnPasswordsForSudo(t *testing.T) {
	var mu sync.Mutex
	var sent []map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/peer/v1/exec" {
			http.NotFound(w, r)
			return
		}
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		sent = append(sent, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"output":"ran"}`)
	}))
	t.Cleanup(srv.Close)
	prevAuth, prevRoot := AuthDB, RootDB
	auth := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(auth, "root", "pw", true)
	AuthDB = func() Database { return auth }
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot })
	RootDB.Set("remote_peers", "den", RemotePeer{Name: "den", BaseURL: srv.URL, Key: "k", Caps: []string{PeerCapExec}})

	stub := Appliance{Owner: "root", PeerName: "den", RemoteID: "web-1", Type: "ssh",
		SudoPassword: "stub-sudo", RootPassword: "stub-root"}
	for _, cmd := range []string{"sudo id", "uptime"} {
		if _, err := peerExecFor(context.Background(), stub)(cmd); err != nil {
			t.Fatalf("%q: %v", cmd, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2 {
		t.Fatalf("%d requests reached the peer, want 2: %v", len(sent), sent)
	}
	if sent[0]["command"] != "sudo id" || sent[0]["sudo_password"] != "stub-sudo" || sent[0]["root_password"] != "stub-root" {
		t.Errorf("a sudo command did not carry the record's passwords: %v", sent[0])
	}
	if _, ok := sent[1]["sudo_password"]; ok || sent[1]["root_password"] != "" {
		t.Errorf("a command without sudo carried a password: %v", sent[1])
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

	if _, err := PeerExecFunc(context.Background(), "alice", "here", "id", "", ""); err == nil || !strings.Contains(err.Error(), "never lent") {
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
