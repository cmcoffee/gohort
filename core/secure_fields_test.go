package core

// Field credentials and stand-ins (secure_fields.go): a tool gets stand-ins,
// never the secret; a request through the credential, from the run that
// asked, has them swapped for the real values as it leaves; nothing else
// does; what comes back is masked.

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cmcoffee/snugforge/kvlite"
)

// mailCred is a deployment field credential for srv: a plain server and
// username, a secret password.
func mailCred(base string) SecureCredential {
	return SecureCredential{Name: "mail", Type: SecureCredFields, BaseURL: base, Fields: []CredField{
		{Name: "server", Label: "Server", Value: "mail.example.org"},
		{Name: "username", Label: "Username", Value: "pat"},
		{Name: "password", Label: "Password", Secret: true},
	}}
}

const mailPassword = "hunter2-correct-horse"

// seenRequest is what a test server was sent.
type seenRequest struct {
	mu                      sync.Mutex
	auth, body, query, path string
}

func (s *seenRequest) server(t *testing.T, reply func(r *http.Request, body string) string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.auth, s.body, s.query, s.path = r.Header.Get("Authorization"), string(b), r.URL.RawQuery, r.URL.Path
		s.mu.Unlock()
		w.Write([]byte(reply(r, string(b))))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAFieldCredentialsShapeIsChecked(t *testing.T) {
	secureAPITestStore(t)
	s := Secure()
	base := "https://mail.example.org"
	bad := []struct {
		c    SecureCredential
		want string
	}{
		{SecureCredential{Name: "m", Type: SecureCredFields, BaseURL: base}, "at least one field"},
		{SecureCredential{Name: "m", Type: SecureCredFields, BaseURL: base, Fields: []CredField{{Name: "Pass Word"}}}, "lowercase"},
		{SecureCredential{Name: "m", Type: SecureCredFields, BaseURL: base, Fields: []CredField{{Name: "a"}, {Name: "a"}}}, "named twice"},
		{SecureCredential{Name: "m", Type: SecureCredFields, BaseURL: base, CredScope: "per_user", Fields: []CredField{{Name: "a"}}}, "each person's own key"},
	}
	for _, b := range bad {
		if err := s.Save(b.c, ""); err == nil || !strings.Contains(err.Error(), b.want) {
			t.Errorf("%+v saved: %v, want %q", b.c.Fields, err, b.want)
		}
	}
	// Every secret field needs a value; a secret field's value never sits in
	// the record.
	c := mailCred(base)
	if err := s.Save(c, `{}`); err == nil || !strings.Contains(err.Error(), "password") {
		t.Errorf("saved with no password: %v", err)
	}
	c.Fields[2].Value = "typed into the wrong box"
	if err := s.Save(c, `{"password":"`+mailPassword+`"}`); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Load("mail")
	if got.Fields[2].Value != "" || got.Fields[0].Value != "mail.example.org" {
		t.Errorf("stored fields: %+v", got.Fields)
	}
	// A blank value keeps the saved one; a field taken away takes its value.
	c.Fields = append(c.Fields, CredField{Name: "token", Secret: true})
	if err := s.Save(c, `{"token":"tok-123456"}`); err != nil {
		t.Fatal(err)
	}
	if sec, _ := s.loadSecret("mail"); fieldSecrets(sec)["password"] != mailPassword || fieldSecrets(sec)["token"] != "tok-123456" {
		t.Errorf("kept: %s", sec)
	}
	c.Fields = c.Fields[:3]
	s.Save(c, "")
	if sec, _ := s.loadSecret("mail"); strings.Contains(sec, "tok-123456") {
		t.Errorf("a removed field's value stayed: %s", sec)
	}
	// Moved to another server, nothing is kept: the values were given for
	// the old one. Moved with no values, it waits for them (they are filled
	// in under Connected accounts); with only some, it is refused.
	c.BaseURL = "https://elsewhere.example.org"
	c.Fields = append(c.Fields, CredField{Name: "pin", Secret: true})
	if err := s.Save(c, `{"pin":"1234"}`); err == nil || !strings.Contains(err.Error(), "another server") {
		t.Errorf("moved with only some values: %v", err)
	}
	c.Fields = c.Fields[:3]
	if err := s.Save(c, ""); err != nil {
		t.Errorf("moved without new values: %v", err)
	}
	if sec, _ := s.loadSecret("mail"); strings.Contains(sec, mailPassword) {
		t.Errorf("the old server's values went with it: %s", sec)
	}
	if err := s.Save(c, `{"password":"new-one-for-there"}`); err != nil {
		t.Fatal(err)
	}
}

// The other doors a key comes in by are shut on a field credential: its
// values are typed into its own form, never set as one key, never passed
// through an agent.
func TestAFieldCredentialTakesNoKeyByAnotherDoor(t *testing.T) {
	secureAPITestStore(t)
	s := Secure()
	c := mailCred("https://mail.example.org")
	c.Owner = "pat"
	if err := s.Save(c, `{"password":"`+mailPassword+`"}`); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOwnedSecret("pat", "mail", "a-whole-key"); err == nil || !strings.Contains(err.Error(), "Connected accounts") {
		t.Errorf("Connected accounts on a field credential: %v", err)
	}
	if err := s.StoreAgentSecret("pat", false, "mail", "from-an-agent"); err == nil {
		t.Error("an agent stored a field credential's secret")
	}
	if err := s.ReplaceSecret("pat", false, "mail", "from-an-agent"); err == nil {
		t.Error("an agent replaced a field credential's secret")
	}
	if sec, _ := s.loadSecret(credStoreKey("pat", "mail")); fieldSecrets(sec)["password"] != mailPassword {
		t.Errorf("the values changed: %s", sec)
	}
	// Redaction knows each value, not only the object they are kept in.
	out, n := s.RedactSecretsFor("pat", "the password is "+mailPassword+".")
	if n != 1 || strings.Contains(out, mailPassword) {
		t.Errorf("redacted: %q (%d)", out, n)
	}
}

// secretCall asks the hook for name's secret the way the script library
// does, and returns the result.
func secretCall(t *testing.T, h *SandboxHook, params map[string]any) map[string]any {
	t.Helper()
	if h.RelayToken == "" {
		h.RelayToken = "run-token" // every request carries the run's token
	}
	a, b := net.Pipe()
	go h.handleConn(a)
	req, _ := json.Marshal(map[string]any{"method": "secret", "params": params, "token": h.RelayToken})
	fmt.Fprintln(b, string(req))
	out, _ := io.ReadAll(b)
	var resp struct {
		Result map[string]any `json:"result"`
		Error  string         `json:"error"`
	}
	json.Unmarshal(out, &resp)
	if resp.Error != "" {
		return map[string]any{"error": resp.Error}
	}
	return resp.Result
}

func TestAToolGetsStandInsNeverTheSecret(t *testing.T) {
	secureAPITestStore(t)
	if err := Secure().Save(mailCred("https://mail.example.org"), `{"password":"`+mailPassword+`"}`); err != nil {
		t.Fatal(err)
	}
	sess := &ToolSession{Username: "pat"}
	h := &SandboxHook{Capabilities: []string{"secret:mail"}, Sess: sess, closed: make(chan struct{})}
	all := ""
	desc := secretCall(t, h, map[string]any{"name": "mail"})
	raw, _ := json.Marshal(desc)
	all += string(raw)
	if desc["type"] != "fields" || !strings.Contains(string(raw), `"value":"pat"`) {
		t.Errorf("the description: %s", raw)
	}
	user := secretCall(t, h, map[string]any{"name": "mail", "field": "username"})
	if user["value"] != "pat" || user["stand_in"] != false {
		t.Errorf("a setting: %v", user)
	}
	pw := secretCall(t, h, map[string]any{"name": "mail", "field": "password"})
	auth := secretCall(t, h, map[string]any{"name": "mail", "template": "{username}:{password}", "encode": "base64"})
	for _, r := range []map[string]any{pw, auth} {
		raw, _ := json.Marshal(r)
		all += string(raw)
		if v, _ := r["value"].(string); !strings.HasPrefix(v, standInPrefix) || r["stand_in"] != true {
			t.Errorf("a secret came back as %s", raw)
		}
	}
	enc := base64.StdEncoding.EncodeToString([]byte("pat:" + mailPassword))
	if strings.Contains(all, mailPassword) || strings.Contains(all, enc) {
		t.Errorf("the secret reached the tool: %s", all)
	}
	if got := standInsFor("mail", sess); got[pw["value"].(string)] != mailPassword || got[auth["value"].(string)] != enc {
		t.Errorf("the stand-ins stand for: %v", got)
	}
	// Ungranted, or a field it does not have: refused.
	if r := secretCall(t, &SandboxHook{Sess: sess, closed: make(chan struct{})}, map[string]any{"name": "mail", "field": "password"}); r["error"] == nil {
		t.Errorf("an ungranted tool got %v", r)
	}
	if r := secretCall(t, h, map[string]any{"name": "mail", "field": "pin"}); r["error"] == nil {
		t.Errorf("a missing field gave %v", r)
	}
	// An agent whose credential scope takes the credential away, or a
	// Secured credential the tool is not approved for, gets none.
	denied := &SandboxHook{Capabilities: []string{"secret:mail"}, Sess: &ToolSession{Username: "pat", DeniedCredentials: map[string]bool{"mail": true}}, closed: make(chan struct{})}
	if r := secretCall(t, denied, map[string]any{"name": "mail", "field": "password"}); r["error"] == nil {
		t.Errorf("an agent denied the credential got %v", r)
	}
	if err := Secure().SetSecured("mail", true); err != nil {
		t.Fatal(err)
	}
	if r := secretCall(t, &SandboxHook{Capabilities: []string{"secret:mail"}, Sess: sess, ToolName: "unapproved", closed: make(chan struct{})}, map[string]any{"name": "mail", "field": "password"}); r["error"] == nil {
		t.Errorf("a tool not approved for a Secured credential got %v", r)
	}
	Secure().SetSecured("mail", false)
	// The run's end forgets them.
	h.listener = nopListener{}
	h.Close()
	if got := standInsFor("mail", sess); len(got) != 0 {
		t.Errorf("stand-ins outlived the run: %v", got)
	}
}

// nopListener lets a hook made by hand be closed.
type nopListener struct{ net.Listener }

func (nopListener) Close() error { return nil }

func TestStandInsAreSwappedOnlyThroughTheirCredentialAndRun(t *testing.T) {
	secureAPITestStore(t)
	var seen seenRequest
	srv := seen.server(t, func(r *http.Request, body string) string {
		return "you sent: " + body + " / " + r.Header.Get("Authorization")
	})
	if err := Secure().Save(mailCred(srv.URL), `{"password":"`+mailPassword+`"}`); err != nil {
		t.Fatal(err)
	}
	if err := Secure().Save(SecureCredential{Name: "other", Type: SecureCredFields, BaseURL: srv.URL, Fields: []CredField{{Name: "x"}}}, ""); err != nil {
		t.Fatal(err)
	}
	sess := &ToolSession{Username: "pat"}
	pw, _ := mintStandIn(sess, "mail", mailPassword, false)
	basic, _ := mintStandIn(sess, "mail", base64.StdEncoding.EncodeToString([]byte("pat:"+mailPassword)), false)
	t.Cleanup(func() { forgetStandIns([]string{pw, basic}) })
	call := func(cred string, s *ToolSession, q string) string {
		out, err := Secure().DispatchToolCallArgs(s, cred, map[string]any{
			"url": srv.URL + "/login?" + q, "method": "POST", "body": "user=pat&pass=" + pw,
			"request_headers": map[string]any{"Authorization": "Basic " + basic},
		})
		if err != nil {
			t.Fatalf("dispatch through %s: %v", cred, err)
		}
		return out
	}
	out := call("mail", sess, "p="+pw)
	seen.mu.Lock()
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("pat:"+mailPassword))
	if seen.body != "user=pat&pass="+mailPassword || seen.auth != want || seen.query != "p="+mailPassword {
		t.Errorf("the server got body %q auth %q query %q", seen.body, seen.auth, seen.query)
	}
	seen.mu.Unlock()
	if strings.Contains(out, mailPassword) || strings.Contains(out, want[6:]) || !strings.Contains(out, "[REDACTED]") {
		t.Errorf("the echo came back unmasked: %s", out)
	}
	// Another run, or another credential: the stand-ins go as they are.
	for _, c := range []struct {
		cred string
		s    *ToolSession
	}{{"mail", &ToolSession{Username: "pat"}}, {"other", sess}} {
		call(c.cred, c.s, "")
		seen.mu.Lock()
		if strings.Contains(seen.body, mailPassword) || seen.body != "user=pat&pass="+pw {
			t.Errorf("through %s, another run: the server got %q", c.cred, seen.body)
		}
		seen.mu.Unlock()
	}
	// A credential of another type still drops the caller's own
	// Authorization: only a field credential's auth is written by the caller.
	if err := Secure().Save(SecureCredential{Name: "plainkey", Type: SecureCredHeader, ParamName: "X-Key", BaseURL: srv.URL}, "k-123456"); err != nil {
		t.Fatal(err)
	}
	Secure().DispatchToolCallArgs(sess, "plainkey", map[string]any{"url": srv.URL + "/", "request_headers": map[string]any{"Authorization": "Basic " + basic}})
	seen.mu.Lock()
	if seen.auth != "" {
		t.Errorf("a header credential passed the caller's Authorization: %q", seen.auth)
	}
	seen.mu.Unlock()
}

// A caller with no session behind it is no run, and no run's stand-ins are
// swapped for it, one made with none included.
func TestNoStandInIsSwappedWithoutASession(t *testing.T) {
	tok, _ := mintStandIn(nil, "mail", "pw-for-nobody", false)
	t.Cleanup(func() { forgetStandIns([]string{tok}) })
	if got := standInsFor("mail", nil); len(got) != 0 {
		t.Errorf("swapped for no session: %v", got)
	}
}

func TestAStandInCannotMoveARequestToAnotherServer(t *testing.T) {
	sess := &ToolSession{}
	tok, _ := mintStandIn(sess, "mail", "x@evil.example.test/", false)
	t.Cleanup(func() { forgetStandIns([]string{tok}) })
	ac := &apiCall{c: SecureCredential{Name: "mail", Type: SecureCredFields}, sess: sess, args: map[string]any{}}
	ac.req = httptest.NewRequest("GET", "http://"+tok+"@mail.example.org/inbox", nil)
	if ac.swapStandIns() || ac.retErr == nil || ac.req.URL.Host != "mail.example.org" {
		t.Errorf("a swap that moved the host went: %v %s", ac.retErr, ac.req.URL)
	}
	ok := &apiCall{c: ac.c, sess: sess, args: map[string]any{}}
	ok.req = httptest.NewRequest("GET", "http://mail.example.org/inbox?u="+tok, nil)
	if !ok.swapStandIns() || ok.req.URL.Host != "mail.example.org" {
		t.Errorf("a query swap was refused: %v", ok.retErr)
	}
}

// A stand-in is swapped only where a login goes: a header, a query
// parameter's whole value, a body field named for a credential. Anywhere
// else the service could keep or forward the secret (a gist's content, a
// message's text, a file named in the path), and the request is refused.
func TestAStandInGoesOnlyWhereALoginGoes(t *testing.T) {
	sess := &ToolSession{}
	cred := SecureCredential{Name: "mail", Type: SecureCredFields, Fields: []CredField{
		{Name: "username", Value: "pat"}, {Name: "app_secret_word", Secret: true}}}
	stored := `{"app_secret_word":"` + mailPassword + `"}`
	pw, _ := mintStandIn(sess, "mail", mailPassword, false)
	login, _ := mintStandIn(sess, "mail", "username=pat&password="+mailPassword, false)
	jsonLogin, _ := mintStandIn(sess, "mail", `{"user":"pat","password":"`+mailPassword+`"}`, false)
	leak, _ := mintStandIn(sess, "mail", "note=hello+"+mailPassword, false)
	blob, _ := mintStandIn(sess, "mail", base64.StdEncoding.EncodeToString([]byte(mailPassword)), false)
	t.Cleanup(func() { forgetStandIns([]string{pw, login, jsonLogin, leak, blob}) })
	try := func(target, body string, hdr map[string]string) (*apiCall, bool) {
		ac := &apiCall{c: cred, sess: sess, args: map[string]any{}, body: body, secret: stored}
		ac.req = httptest.NewRequest("POST", target, strings.NewReader(body))
		for k, v := range hdr {
			ac.req.Header.Set(k, v)
		}
		return ac, ac.swapStandIns()
	}
	for _, c := range []struct {
		name, target, body string
		hdr                map[string]string
	}{
		{"a header", "https://mail.example.org/x", "", map[string]string{"Authorization": "Bearer " + pw}},
		{"a query parameter's value", "https://mail.example.org/x?api_key=" + pw, "", nil},
		{"a form field named password", "https://mail.example.org/x", "user=pat&password=" + pw, nil},
		{"the credential's own field name", "https://mail.example.org/x", "user=pat&App-Secret-Word=" + pw, nil},
		{"a JSON field named client_secret", "https://mail.example.org/x", `{"client_id":"c","client_secret":"` + pw + `"}`, nil},
		{"a JSON token in an array under a login field", "https://mail.example.org/x", `{"auth":{"token":["` + pw + `"]}}`, nil},
		{"a whole login body built with format", "https://mail.example.org/x", login, nil},
		{"a whole JSON login body built with format", "https://mail.example.org/x", jsonLogin, nil},
	} {
		if ac, ok := try(c.target, c.body, c.hdr); !ok {
			t.Errorf("%s was refused: %v", c.name, ac.retErr)
		}
	}
	for _, c := range []struct{ name, target, body, where string }{
		{"a gist's content", "https://mail.example.org/gists", `{"public":true,"files":{"a.txt":{"content":"` + pw + `"}}}`, `"content"`},
		{"a message's text", "https://mail.example.org/send", "to=someone&text=" + pw, `"text"`},
		{"inside longer text in a form field", "https://mail.example.org/send", "body=hi+" + pw, `"body"`},
		{"a short field name", "https://mail.example.org/login", "u=pat&p=" + pw, `"p"`},
		{"the URL path", "https://mail.example.org/files/" + pw, "", "path"},
		{"inside a query value", "https://mail.example.org/x?q=hello+" + pw, "", `"q"`},
		{"a query parameter's name", "https://mail.example.org/x?" + pw + "=1", "", "name"},
		{"a JSON key", "https://mail.example.org/x", `{"` + pw + `":"x"}`, "JSON key"},
		{"a JSON string body", "https://mail.example.org/x", `["` + pw + `"]`, "outside any field"},
		{"a raw body", "https://mail.example.org/x", "here it is: " + pw, "outside any field"},
		{"a whole body that is only the secret", "https://mail.example.org/x", pw, "whole body"},
		{"a whole body that is the secret encoded", "https://mail.example.org/x", blob, "whole body"},
		{"a whole body with the secret in a note", "https://mail.example.org/x", leak, `"note"`},
	} {
		ac, ok := try(c.target, c.body, nil)
		if ok || ac.retErr == nil || !strings.Contains(ac.retErr.Error(), c.where) || !strings.Contains(ac.retErr.Error(), "did not send") {
			t.Errorf("%s went, or said the wrong thing: %v", c.name, ac.retErr)
			continue
		}
		if b, _ := io.ReadAll(ac.req.Body); strings.Contains(string(b), mailPassword) || strings.Contains(ac.req.URL.String(), mailPassword) {
			t.Errorf("%s: the refused request holds the secret", c.name)
		}
	}
	// Another credential's stand-in is not this one's to judge: it goes as
	// the meaningless string it is.
	other, _ := mintStandIn(sess, "other", "x-other-secret-1", false)
	t.Cleanup(func() { forgetStandIns([]string{other}) })
	if ac, ok := try("https://mail.example.org/files/"+other, "", nil); !ok {
		t.Errorf("another credential's stand-in was refused: %v", ac.retErr)
	}
}

// The whole way, from a script: the library hands it a Credential, the
// script writes stand-ins where the login goes, the server gets the real
// values, and the script never sees one. Skips without python3.
func TestAScriptLogsInWithStandIns(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	secureAPITestStore(t)
	var seen seenRequest
	srv := seen.server(t, func(r *http.Request, body string) string { return "welcome, you said " + body })
	if err := Secure().Save(mailCred(srv.URL), `{"password":"`+mailPassword+`"}`); err != nil {
		t.Fatal(err)
	}
	h, err := NewSandboxHook(t.TempDir(), []string{"secret:mail", "fetch_via:mail"}, &ToolSession{Username: "pat"})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	lib := t.TempDir()
	os.WriteFile(filepath.Join(lib, "gohort.py"), []byte(SandboxHookPythonShim), 0o644)
	script := `from gohort import secret, fetch_via
mail = secret("mail")
pw = mail.password()
auth = mail.format("{username}:{password}", encode="base64")
r = fetch_via("mail", "` + srv.URL + `/login", method="POST", body="u=" + mail.username() + "&password=" + pw,
              headers={"Authorization": "Basic " + auth})
print("names", mail.names())
print("pw", pw)
print("reply", r["body"])
try:
    mail.pin()
except AttributeError as e:
    print("missing", e)
`
	cmd := exec.Command(py, "-c", script)
	cmd.Env = append(os.Environ(), "GOHORT_HOOK_PATH="+h.SocketPath, "GOHORT_RELAY_TOKEN="+h.RelayToken, "PYTHONPATH="+lib)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("python: %v\n%s", err, out)
	}
	got := string(out)
	seen.mu.Lock()
	defer seen.mu.Unlock()
	if seen.body != "u=pat&password="+mailPassword || seen.auth != "Basic "+base64.StdEncoding.EncodeToString([]byte("pat:"+mailPassword)) {
		t.Errorf("the server got %q / %q", seen.body, seen.auth)
	}
	if strings.Contains(got, mailPassword) || !strings.Contains(got, "pw "+standInPrefix) || !strings.Contains(got, "[REDACTED]") ||
		!strings.Contains(got, "names ['server', 'username', 'password']") || !strings.Contains(got, "has no field 'pin'") {
		t.Errorf("the script saw:\n%s", got)
	}
}

// ---- Connections (phase 2) ----

// testCert is a certificate for 127.0.0.1 and the pool that trusts it.
func testCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	cert := srv.TLS.Certificates[0]
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	srv.Close()
	return cert, pool
}

// lineServer is a line protocol server: it records each line it reads and
// answers LOGIN and AUTH by echoing what it was sent. starttls: it starts
// plain and upgrades on STARTTLS, as SMTP does.
type lineServer struct {
	mu       sync.Mutex
	lines    []string
	raw      []byte // every byte read, as it arrives
	addr     string
	greeting string // what it says on connecting; "" is "* OK ready"
}

func (ls *lineServer) rawString() string {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return string(ls.raw)
}

// Write records what the server read, for io.TeeReader.
func (ls *lineServer) Write(p []byte) (int, error) {
	ls.mu.Lock()
	ls.raw = append(ls.raw, p...)
	ls.mu.Unlock()
	return len(p), nil
}

func (ls *lineServer) got() []string {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return append([]string(nil), ls.lines...)
}

func newLineServer(t *testing.T, starttls bool) (*lineServer, *x509.CertPool) {
	t.Helper()
	cert, pool := testCert(t)
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}}
	var ln net.Listener
	var err error
	if starttls {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	} else {
		ln, err = tls.Listen("tcp", "127.0.0.1:0", cfg)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ls := &lineServer{addr: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				ls.mu.Lock()
				greeting := ls.greeting
				ls.mu.Unlock()
				if greeting == "" {
					greeting = "* OK ready\r\n"
				}
				fmt.Fprint(c, greeting)
				br := bufio.NewReader(io.TeeReader(c, ls))
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					ls.mu.Lock()
					ls.lines = append(ls.lines, line)
					ls.mu.Unlock()
					f := strings.Fields(line)
					switch {
					case line == "STARTTLS" && starttls:
						fmt.Fprint(c, "220 go ahead\r\n")
						tc := tls.Server(c, cfg)
						if tc.Handshake() != nil {
							return
						}
						c, br = tc, bufio.NewReader(io.TeeReader(tc, ls))
					case len(f) == 2 && f[0] == "TAIL":
						// The start of a value, and a pause: no newline.
						fmt.Fprint(c, "tail "+f[1])
					case len(f) >= 2 && (f[1] == "LOGIN" || f[0] == "AUTH"):
						fmt.Fprintf(c, "OK you sent %s\r\n", f[len(f)-1])
					default:
						fmt.Fprintf(c, "OK %s\r\n", line)
					}
				}
			}(c)
		}
	}()
	return ls, pool
}

// connectionFixture is a deployment connection credential for ls, a hook
// granted it, and the relay aimed at the test server.
func connectionFixture(t *testing.T, mode string, ls *lineServer, pool *x509.CertPool) (*SandboxHook, *ToolSession) {
	t.Helper()
	secureAPITestStore(t)
	prevRoots, prevDial := credConnRoots, credConnDial
	credConnRoots = pool
	credConnDial = func(ctx context.Context, addr string, public, _ bool) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
	t.Cleanup(func() { credConnRoots, credConnDial = prevRoots, prevDial })
	c := SecureCredential{Name: "mail", Type: SecureCredFields, BaseURL: mode + "://" + ls.addr, Fields: []CredField{
		{Name: "username", Value: "pat"}, {Name: "password", Secret: true}}}
	if err := Secure().Save(c, `{"password":"`+mailPassword+`"}`); err != nil {
		t.Fatal(err)
	}
	sess := &ToolSession{Username: "pat"}
	h, err := NewSandboxHook(t.TempDir(), []string{"secret:mail", "connect:mail"}, sess)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	return h, sess
}

// dialCredential opens name through h's relay as a script does, and says
// how it was answered: the status, the connection's id, and the socket.
func dialCredential(t *testing.T, h *SandboxHook, name, token string) (int, string, net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("unix", h.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	auth := base64.StdEncoding.EncodeToString([]byte("gohort:" + token))
	fmt.Fprintf(c, "{\"method\":\"relay\",\"params\":{},\"token\":%q}\nCONNECT credential.gohort:1 HTTP/1.1\r\nHost: credential.gohort:1\r\nX-Gohort-Credential: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", h.RelayToken, name, auth)
	br := bufio.NewReader(c)
	status, _ := br.ReadString('\n')
	code := 0
	fmt.Sscanf(strings.TrimPrefix(status, "HTTP/1.1 "), "%d", &code)
	id := ""
	for {
		l, err := br.ReadString('\n')
		if err != nil || l == "\r\n" {
			break
		}
		if k, v, ok := strings.Cut(l, ":"); ok && strings.EqualFold(k, "X-Gohort-Connection") {
			id = strings.TrimSpace(v)
		}
	}
	return code, id, c, br
}

func readLine(t *testing.T, c net.Conn, br *bufio.Reader) string {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	l, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("reading from the connection: %v (got %q)", err, l)
	}
	return strings.TrimRight(l, "\r\n")
}

func TestAConnectionSwapsStandInsAndMasksTheEcho(t *testing.T) {
	ls, pool := newLineServer(t, false)
	h, _ := connectionFixture(t, "tls", ls, pool)
	pw := secretCall(t, h, map[string]any{"name": "mail", "field": "password"})["value"].(string)
	if len(pw) != len(mailPassword) || !strings.HasPrefix(pw, "gs") {
		t.Fatalf("a connection's stand-in is %q, not the password's length", pw)
	}
	code, id, c, br := dialCredential(t, h, "mail", h.RelayToken)
	if code != 200 || id == "" {
		t.Fatalf("connect: %d %q", code, id)
	}
	if g := readLine(t, c, br); g != "* OK ready" {
		t.Fatalf("greeting %q", g)
	}
	// The stand-in split across two writes is still swapped.
	fmt.Fprint(c, "a1 LOGIN pat "+pw[:5])
	time.Sleep(10 * time.Millisecond)
	fmt.Fprint(c, pw[5:]+"\r\n")
	reply := readLine(t, c, br)
	if reply != "OK you sent "+strings.Repeat("*", len(mailPassword)) {
		t.Errorf("the echo came back as %q", reply)
	}
	if got := ls.got(); len(got) != 1 || got[0] != "a1 LOGIN pat "+mailPassword {
		t.Errorf("the server got %q", got)
	}
	// Bytes that might begin a stand-in are held only briefly, then sent:
	// the server has them before anything more is written.
	fmt.Fprint(c, "a2 NOOP g")
	time.Sleep(300 * time.Millisecond)
	if r := ls.rawString(); !strings.HasSuffix(r, "a2 NOOP g") {
		t.Errorf("held bytes were not sent on their own: the server has %q", r)
	}
	fmt.Fprint(c, "\r\n")
	if r := readLine(t, c, br); r != "OK a2 NOOP g" {
		t.Errorf("held bytes: %q", r)
	}
	// What comes back that may begin a real value is held only briefly too.
	fmt.Fprint(c, "TAIL "+mailPassword[:4]+"\r\n")
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	tail := make([]byte, len("tail ")+4)
	if _, err := io.ReadFull(br, tail); err != nil || string(tail) != "tail "+mailPassword[:4] {
		t.Errorf("a held reply never came: %q %v", tail, err)
	}
	c.Close()
	time.Sleep(50 * time.Millisecond)
	if a := Secure().LoadAudit("", "mail"); len(a) == 0 || a[0].Method != "CONNECT" {
		t.Errorf("the connection is not in the ledger: %+v", a)
	}
}

// On a connection a login comes first and once: a secret is swapped the
// first time its stand-in is sent, and not again (an email's DATA carrying
// it gets the meaningless string), and not at all past the first 8 KiB.
func TestAConnectionSwapsALoginOnceAndEarly(t *testing.T) {
	ls, pool := newLineServer(t, false)
	h, _ := connectionFixture(t, "tls", ls, pool)
	pw := secretCall(t, h, map[string]any{"name": "mail", "field": "password"})["value"].(string)
	pw2 := secretCall(t, h, map[string]any{"name": "mail", "field": "password"})["value"].(string)
	open := func() (net.Conn, *bufio.Reader) {
		code, _, c, br := dialCredential(t, h, "mail", h.RelayToken)
		if code != 200 {
			t.Fatalf("connect: %d", code)
		}
		readLine(t, c, br)
		return c, br
	}
	has := func(line string) bool {
		for _, g := range ls.got() {
			if g == line {
				return true
			}
		}
		return false
	}
	c, br := open()
	for _, l := range []string{"a1 LOGIN pat " + pw, "DATA " + pw, "DATA again " + pw2} {
		fmt.Fprint(c, l+"\r\n")
		readLine(t, c, br)
	}
	c.Close()
	if !has("a1 LOGIN pat "+mailPassword) || !has("DATA "+pw) || !has("DATA again "+pw2) {
		t.Errorf("the login, then the same secret again: the server got %q", ls.got())
	}
	c, br = open()
	filler := strings.Repeat("x", 60)
	for sent := 0; sent <= connLoginWindow; sent += len(filler) + 10 {
		fmt.Fprint(c, "a0 NOOP "+filler+"\r\n")
		readLine(t, c, br)
	}
	fmt.Fprint(c, "a9 LOGIN pat "+pw+"\r\n")
	readLine(t, c, br)
	c.Close()
	if !has("a9 LOGIN pat " + pw) {
		t.Errorf("a stand-in past the login window was swapped: the server got %q", ls.got()[len(ls.got())-1])
	}
}

func TestStartTLSEncryptsBeforeAnythingIsSwapped(t *testing.T) {
	ls, pool := newLineServer(t, true)
	h, _ := connectionFixture(t, "starttls", ls, pool)
	pw := secretCall(t, h, map[string]any{"name": "mail", "field": "password"})["value"].(string)
	auth := secretCall(t, h, map[string]any{"name": "mail", "template": `\0{username}\0{password}`, "encode": "base64"})["value"].(string)
	code, id, c, br := dialCredential(t, h, "mail", h.RelayToken)
	if code != 200 {
		t.Fatalf("connect: %d", code)
	}
	readLine(t, c, br)
	// In plain text a stand-in is never swapped: the secret is not sent in
	// the clear.
	fmt.Fprint(c, "NOOP "+pw+"\r\n")
	readLine(t, c, br)
	fmt.Fprint(c, "STARTTLS\r\n")
	if r := readLine(t, c, br); r != "220 go ahead" {
		t.Fatalf("STARTTLS answered %q", r)
	}
	res := hookCall(t, h, "starttls", map[string]any{"connection": id})
	if res["error"] != nil {
		t.Fatalf("starttls: %v", res["error"])
	}
	fmt.Fprint(c, "AUTH PLAIN "+auth+"\r\n")
	enc := base64.StdEncoding.EncodeToString([]byte("\x00pat\x00" + mailPassword))
	if r := readLine(t, c, br); r != "OK you sent "+strings.Repeat("*", len(enc)) {
		t.Errorf("the echo: %q", r)
	}
	got := ls.got()
	if len(got) != 3 || got[0] != "NOOP "+pw || got[2] != "AUTH PLAIN "+enc {
		t.Errorf("the server got %q", got)
	}
	// A second upgrade, or one by an id this run did not open: refused,
	// and the connection goes on working.
	if res := hookCall(t, h, "starttls", map[string]any{"connection": id}); res["error"] == nil || !strings.Contains(fmt.Sprint(res["error"]), "already encrypted") {
		t.Errorf("upgraded twice: %v", res["error"])
	}
	fmt.Fprint(c, "a3 NOOP\r\n")
	if r := readLine(t, c, br); r != "OK a3 NOOP" {
		t.Errorf("after a refused second upgrade: %q", r)
	}
	if res := hookCall(t, h, "starttls", map[string]any{"connection": "nope"}); res["error"] == nil {
		t.Error("upgraded a connection that is not this run's")
	}
}

// hookCall sends one hook method and returns its result or its error.
func hookCall(t *testing.T, h *SandboxHook, method string, params map[string]any) map[string]any {
	t.Helper()
	c, err := net.Dial("unix", h.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	req, _ := json.Marshal(map[string]any{"method": method, "params": params, "token": h.RelayToken})
	fmt.Fprintln(c, string(req))
	out, _ := io.ReadAll(c)
	var resp struct {
		Result map[string]any `json:"result"`
		Error  string         `json:"error"`
	}
	json.Unmarshal(out, &resp)
	if resp.Error != "" {
		return map[string]any{"error": resp.Error}
	}
	return resp.Result
}

func TestAConnectionIsOpenedOnlyWhenAllowed(t *testing.T) {
	ls, pool := newLineServer(t, false)
	h, sess := connectionFixture(t, "tls", ls, pool)
	if code, _, _, _ := dialCredential(t, h, "mail", "not-the-token"); code != 407 {
		t.Errorf("a wrong token: %d", code)
	}
	bare := &SandboxHook{Capabilities: []string{"secret:mail", "fetch"}, Sess: sess, RelayToken: h.RelayToken, closed: make(chan struct{})}
	a, b := net.Pipe()
	go bare.handleConn(a)
	auth := base64.StdEncoding.EncodeToString([]byte("gohort:" + h.RelayToken))
	go fmt.Fprintf(b, "{\"method\":\"relay\",\"params\":{},\"token\":%q}\nCONNECT credential.gohort:1 HTTP/1.1\r\nHost: credential.gohort:1\r\nX-Gohort-Credential: mail\r\nProxy-Authorization: Basic %s\r\n\r\n", h.RelayToken, auth)
	out, _ := io.ReadAll(b)
	if !strings.Contains(string(out), "403") || !strings.Contains(string(out), "connect:mail") {
		t.Errorf("no connect grant: %s", out)
	}
	// The relay holds a connection to the same checks: an agent whose
	// credential scope is off for it is refused there.
	sess.DeniedCredentials = map[string]bool{"mail": true}
	if code, _, _, _ := dialCredential(t, h, "mail", h.RelayToken); code != 403 {
		t.Errorf("a denied credential through the relay: %d", code)
	}
	sess.DeniedCredentials = nil
	// A credential that is not a connection, an agent denied it, one lent
	// for reads, and Private mode: none opens.
	Secure().Save(SecureCredential{Name: "web", Type: SecureCredFields, BaseURL: "https://example.org", Fields: []CredField{{Name: "a"}}}, "")
	if err := Secure().connectionRefusal(sess, mustLoad(t, "web"), ""); err == nil || !strings.Contains(err.Error(), "not a connection") {
		t.Errorf("a web credential opened: %v", err)
	}
	c := mustLoad(t, "mail")
	if err := Secure().connectionRefusal(&ToolSession{Username: "pat", DeniedCredentials: map[string]bool{"mail": true}}, c, ""); err == nil {
		t.Error("an agent denied the credential opened it")
	}
	c.AllowedMethods = []string{"GET"}
	if err := Secure().connectionRefusal(sess, c, ""); err == nil || !strings.Contains(err.Error(), "methods") {
		t.Errorf("a credential held to methods opened: %v", err)
	}
	off := &ToolSession{Username: "pat", Network: NewNetworkConnector(true)}
	if err := Secure().connectionRefusal(off, mustLoad(t, "mail"), ""); err == nil || !strings.Contains(err.Error(), "Private mode") {
		t.Errorf("Private mode opened it: %v", err)
	}
}

func mustLoad(t *testing.T, name string) SecureCredential {
	t.Helper()
	c, ok := Secure().Load(name)
	if !ok {
		t.Fatalf("no credential %q", name)
	}
	return c
}

func TestAConnectionCredentialsAddressIsOneServer(t *testing.T) {
	secureAPITestStore(t)
	s := Secure()
	f := []CredField{{Name: "password", Secret: true}}
	for base, want := range map[string]string{
		"tls://mail.example.org:993":       "",
		"starttls://mail.example.org:587":  "",
		"tls://mail.example.org":           "with the port",
		"tls://mail.example.org:993/inbox": "nothing after it",
		"imap://mail.example.org:993":      "tls://",
	} {
		err := s.Save(SecureCredential{Name: "m", Type: SecureCredFields, BaseURL: base, Fields: f}, `{"password":"secret-1"}`)
		if (err == nil) != (want == "") || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", base, err, want)
		}
	}
	if err := s.Save(SecureCredential{Name: "m2", Type: SecureCredFields, BaseURL: "tls://mail.example.org:993", AlsoCovers: []string{"https://example.org"}, Fields: f}, `{"password":"secret-1"}`); err == nil {
		t.Error("a connection took Also covers")
	}
	if err := s.Save(SecureCredential{Name: "b", Type: SecureCredBearer, BaseURL: "tls://mail.example.org:993"}, "k"); err == nil {
		t.Error("a bearer key took a connection address")
	}
	// A person's own: a public server saves, one on this network too, the
	// machine gohort runs on and a metadata address do not.
	if err := s.Save(SecureCredential{Name: "p", Owner: "pat", Type: SecureCredFields, BaseURL: "tls://mail.example.org:993", Fields: f}, `{"password":"secret-1"}`); err != nil {
		t.Errorf("a person's connection to a public server: %v", err)
	}
	if err := s.Save(SecureCredential{Name: "q", Owner: "pat", Type: SecureCredFields, BaseURL: "tls://10.0.0.5:993", Fields: f}, `{"password":"secret-1"}`); err != nil {
		t.Errorf("a person's connection to an address on this network: %v", err)
	}
	if err := s.Save(SecureCredential{Name: "q1", Owner: "pat", Type: SecureCredFields, BaseURL: "starttls://127.0.0.1:587", Fields: f}, `{"password":"secret-1"}`); err == nil || !strings.Contains(err.Error(), "machine gohort runs on") {
		t.Errorf("a person's connection to the machine gohort runs on: %v", err)
	}
	if err := s.Save(SecureCredential{Name: "q2", Owner: "pat", Type: SecureCredFields, BaseURL: "tls://169.254.169.254:993", Fields: f}, `{"password":"secret-1"}`); err == nil {
		t.Error("a person's connection to a metadata address saved")
	}
	// A connection's stand-ins are the value's length; one too short is
	// refused rather than guessed.
	if _, err := mintStandIn(&ToolSession{}, "m", "abc", true); err == nil {
		t.Error("a 3-character value was stood in for")
	}
}

func TestStreamSwapAcrossChunks(t *testing.T) {
	sw := &streamSwap{pairs: func() map[string]string { return map[string]string{"gsABCD": "secret", "gsXY12": "other!"} }}
	var out []byte
	for _, p := range []string{"one gsA", "BCD two gs", "XY12", " g"} {
		out = append(out, sw.feed([]byte(p))...)
	}
	out = append(out, sw.flush()...)
	if string(out) != "one secret two other! g" {
		t.Errorf("%q", out)
	}
}

// From a script: connect, STARTTLS, and a login whose stand-in is swapped
// only after the upgrade. Skips without python3.
func TestAScriptConnectsAndStartsTLS(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	ls, pool := newLineServer(t, true)
	h, _ := connectionFixture(t, "starttls", ls, pool)
	lib := t.TempDir()
	os.WriteFile(filepath.Join(lib, "gohort.py"), []byte(SandboxHookPythonShim), 0o644)
	script := `from gohort import secret, connect, starttls, HookError
m = secret("mail")
s = m.connect()
f = s.makefile("rb")
print("greeting", f.readline().decode().strip())
s.sendall(b"STARTTLS\r\n")
print("starttls", f.readline().decode().strip())
starttls(s)
s.sendall(("AUTH PLAIN " + m.format("\\0{username}\\0{password}", encode="base64") + "\r\n").encode())
print("auth", f.readline().decode().strip())
try:
    connect("other")
except HookError as e:
    print("refused", e)
`
	cmd := exec.Command(py, "-c", script)
	cmd.Env = append(append(os.Environ(), "PYTHONPATH="+lib), envList(h.RunEnv())...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("python: %v\n%s", err, out)
	}
	got := string(out)
	enc := base64.StdEncoding.EncodeToString([]byte("\x00pat\x00" + mailPassword))
	if !strings.Contains(got, "greeting * OK ready") || !strings.Contains(got, "starttls 220 go ahead") ||
		!strings.Contains(got, "auth OK you sent "+strings.Repeat("*", len(enc))) || !strings.Contains(got, "connect:other") || strings.Contains(got, mailPassword) {
		t.Errorf("the script saw:\n%s", got)
	}
	if l := ls.got(); len(l) != 2 || l[1] != "AUTH PLAIN "+enc {
		t.Errorf("the server got %q", l)
	}
}

func envList(m map[string]string) []string {
	var out []string
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// ---- Filled in under Connected accounts (0.9.1085) ----

// A fields credential is filled in field by field: settings as typed, a
// blank secret keeping what is saved, every secret needed the first time,
// and a draft going live once it has them. One key is never set on it, but
// Disconnect still clears it.
func TestAFieldsCredentialIsFilledInFieldByField(t *testing.T) {
	secureAPITestStore(t)
	s := Secure()
	waitingFieldsCred(t, SecureCredential{Name: "mail", Owner: "pat", Type: SecureCredFields, BaseURL: "tls://mail.example.org:993",
		Fields: []CredField{{Name: "username", Label: "User name"}, {Name: "password", Label: "Password", Secret: true}}})
	var conn PerUserConnection
	for _, c := range s.OwnConnectionsFor("pat") {
		if c.Name == "mail" {
			conn = c
		}
	}
	if len(conn.Fields) != 2 || conn.Fields[1].Label != "Password" || !conn.Fields[1].Secret || conn.Connected {
		t.Fatalf("its form: %+v", conn)
	}
	if err := s.SetOwnedFields("pat", "mail", map[string]string{"username": "pat"}); err == nil {
		t.Error("saved without its password")
	}
	if err := s.SetOwnedFields("pat", "mail", map[string]string{"username": " pat ", "password": "first-pass-1"}); err != nil {
		t.Fatal(err)
	}
	c, _ := s.LoadUser("pat", "mail")
	if _, on, has := s.CredentialStatusOwned("pat", "mail"); !on || !has || c.Fields[0].Value != "pat" {
		t.Errorf("the draft did not go live with its values: on=%v has=%v %+v", on, has, c.Fields)
	}
	// A blank password keeps the saved one; a setting changes.
	if err := s.SetOwnedFields("pat", "mail", map[string]string{"username": "pat2", "password": ""}); err != nil {
		t.Fatal(err)
	}
	if out, n := s.RedactSecretsFor("pat", "first-pass-1"); n != 1 || strings.Contains(out, "first") {
		t.Errorf("a blank secret did not keep the saved one: %q", out)
	}
	for _, bad := range []map[string]string{{"nope": "x"}} {
		if err := s.SetOwnedFields("pat", "mail", bad); err == nil {
			t.Errorf("%v was taken", bad)
		}
	}
	s.Save(SecureCredential{Name: "key", Owner: "pat", Type: SecureCredBearer, BaseURL: "https://api.example.org"}, "k-123456")
	if err := s.SetOwnedFields("pat", "key", map[string]string{}); err == nil {
		t.Error("fields were set on a key")
	}
	if err := s.SetOwnedSecret("pat", "mail", "one-key"); err == nil {
		t.Error("one key was set on a fields credential")
	}
	if err := s.SetOwnedSecret("pat", "mail", ""); err != nil {
		t.Errorf("disconnect: %v", err)
	}
	if _, _, has := s.CredentialStatusOwned("pat", "mail"); has {
		t.Error("disconnect left its values")
	}
}

// waitingFieldsCred makes c as a fields credential that is off and has no
// values, the state a draft waits in.
func waitingFieldsCred(t *testing.T, c SecureCredential) {
	t.Helper()
	s := Secure()
	vals := map[string]string{}
	for _, f := range c.Fields {
		if f.Secret {
			vals[f.Name] = "seed-value-1"
		}
	}
	b, _ := json.Marshal(vals)
	if err := s.Save(c, string(b)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOwnedSecret(c.Owner, c.Name, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDisabledOwned(c.Owner, c.Name, true); err != nil {
		t.Fatal(err)
	}
}

// An edit that gives no values, to one with none kept, is kept and waits
// for them (as a key does); a new one still needs them; and a tool asking
// for a secret not filled in yet is told where it is filled in.
func TestAFieldsEditWithNoValuesWaitsForThem(t *testing.T) {
	secureAPITestStore(t)
	s := Secure()
	f := []CredField{{Name: "password", Secret: true}}
	if err := s.Save(SecureCredential{Name: "new", Owner: "pat", Type: SecureCredFields, BaseURL: "https://example.org", Fields: f}, ""); err == nil {
		t.Error("a new one saved with no values")
	}
	waitingFieldsCred(t, SecureCredential{Name: "waiting", Owner: "pat", Type: SecureCredFields, BaseURL: "https://example.org", Fields: f})
	c, _ := s.LoadUser("pat", "waiting")
	c.Description = "edited"
	if err := s.Save(c, `{}`); err != nil {
		t.Errorf("editing a draft: %v", err)
	}
	if _, _, err := credFieldTemplate(c, fieldSecrets("(pending)"), "{password}", ""); err == nil || !strings.Contains(err.Error(), "Connected accounts") {
		t.Errorf("a missing secret: %v", err)
	}
}

// CheckConfig judges a change as Save would, and saves nothing.
func TestCheckConfigSavesNothing(t *testing.T) {
	secureAPITestStore(t)
	s := Secure()
	s.Save(SecureCredential{Name: "imap", Owner: "pat", Type: SecureCredBasicAuth, BaseURL: "https://imap.example.org"}, "u:p")
	c, _ := s.LoadUser("pat", "imap")
	c.BaseURL = "tls://imap.example.org:993"
	if err := s.CheckConfig(c); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Errorf("an HTTP credential on a connection address: %v", err)
	}
	c.BaseURL = "https://imap2.example.org"
	if err := s.CheckConfig(c); err != nil {
		t.Errorf("a good change: %v", err)
	}
	if got, _ := s.LoadUser("pat", "imap"); got.BaseURL != "https://imap.example.org" {
		t.Errorf("CheckConfig saved: %s", got.BaseURL)
	}
}

// A draft of a fields credential (Builder's): its fields kept, a secret's
// value dropped, its address checked as a connection's, waiting for the
// person's values; given them, it has its secret.
func TestAFieldsDraftWaitsForThePerson(t *testing.T) {
	secureAPITestStore(t)
	s := Secure()
	d := SecureCredential{Name: "mail", Owner: "pat", Type: SecureCredFields, BaseURL: "starttls://mail.example.org:587",
		Fields: []CredField{{Name: "username", Value: "pat"}, {Name: "password", Secret: true, Value: "from-the-draft"}}}
	if err := s.SaveAPIDraft(d); err != nil {
		t.Fatal(err)
	}
	c, _ := s.LoadUser("pat", "mail")
	if !c.Disabled || c.Fields[1].Value != "" {
		t.Errorf("the draft: %+v", c)
	}
	if _, _, has := s.CredentialStatusOwned("pat", "mail"); has {
		t.Error("a draft has its secret")
	}
	// Finished where the person fills it in, under Connected accounts.
	if err := s.SetOwnedFields("pat", "mail", map[string]string{"username": "pat", "password": "typed-by-the-person"}); err != nil {
		t.Fatal(err)
	}
	if _, on, has := s.CredentialStatusOwned("pat", "mail"); !on || !has {
		t.Errorf("the person's values did not finish it: on=%v has=%v", on, has)
	}
	for _, bad := range []SecureCredential{
		{Name: "no_port", Owner: "pat", Type: SecureCredFields, BaseURL: "tls://mail.example.org", Fields: []CredField{{Name: "p", Secret: true}}},
		{Name: "metadata", Owner: "pat", Type: SecureCredFields, BaseURL: "tls://169.254.169.254:993", Fields: []CredField{{Name: "p", Secret: true}}},
		{Name: "settings_only", Owner: "pat", Type: SecureCredFields, BaseURL: "https://example.org", Fields: []CredField{{Name: "region", Value: "eu"}}},
		{Name: "no_fields", Owner: "pat", Type: SecureCredFields, BaseURL: "https://example.org"},
		{Name: "odd_scheme", Owner: "pat", Type: SecureCredFields, BaseURL: "ftp://example.org", Fields: []CredField{{Name: "p", Secret: true}}},
	} {
		if err := s.SaveAPIDraft(bad); err == nil {
			t.Errorf("draft %s was saved", bad.Name)
		}
	}
}

// On SMTP a stand-in is swapped only in the login: an AUTH line, or a bare
// line of its exchange right after one. In EHLO, MAIL FROM or RCPT TO, a
// server that takes mail without a login could put the secret in a header or
// send it to another domain, so there it goes as it is, and stays unspent
// for the AUTH that follows.
func TestSMTPSwapsAStandInOnlyInItsLogin(t *testing.T) {
	ls, pool := newLineServer(t, false)
	h, _ := connectionFixture(t, "tls", ls, pool)
	stand := func(args map[string]any) string {
		args["name"] = "mail"
		return secretCall(t, h, args)["value"].(string)
	}
	pw := stand(map[string]any{"field": "password"})
	plain := stand(map[string]any{"template": `\0{username}\0{password}`, "encode": "base64"})
	b64pw := stand(map[string]any{"template": "{password}", "encode": "base64"})
	session := func(lines ...string) {
		code, _, c, br := dialCredential(t, h, "mail", h.RelayToken)
		if code != 200 {
			t.Fatalf("connect: %d", code)
		}
		readLine(t, c, br)
		for _, l := range lines {
			fmt.Fprint(c, l+"\r\n")
			readLine(t, c, br)
		}
		c.Close()
	}
	has := func(line string) bool { return slices.Contains(ls.got(), line) }
	realPlain := base64.StdEncoding.EncodeToString([]byte("\x00pat\x00" + mailPassword))
	realB64 := base64.StdEncoding.EncodeToString([]byte(mailPassword))

	// Before the login, as it is; the login itself swapped.
	session("EHLO "+pw, "MAIL FROM:<"+pw+"@example.com>", "AUTH PLAIN "+plain, "RCPT TO:<"+pw+"@example.com>")
	for _, l := range []string{"EHLO " + pw, "MAIL FROM:<" + pw + "@example.com>", "AUTH PLAIN " + realPlain, "RCPT TO:<" + pw + "@example.com>"} {
		if !has(l) {
			t.Errorf("the server did not get %q; it got %q", l, ls.got())
		}
	}
	// AUTH LOGIN's bare lines, right after AUTH.
	session("EHLO client", "AUTH LOGIN", "cGF0", b64pw)
	if !has(realB64) {
		t.Errorf("AUTH LOGIN's password line was not swapped: %q", ls.got())
	}
	// A stand-in refused before the login is not spent: the login swaps it.
	session("EHLO "+pw, "AUTH LOGIN", "cGF0", pw)
	if !has(mailPassword) {
		t.Errorf("the stand-in refused in EHLO was spent: %q", ls.got())
	}
	// Lines are told apart however they arrive: two in one write, and an
	// AUTH line in two, with MAIL FROM after it (each on its own connection:
	// a value is swapped once on one).
	raw := func(writes ...string) {
		code, _, c, br := dialCredential(t, h, "mail", h.RelayToken)
		if code != 200 {
			t.Fatalf("connect: %d", code)
		}
		defer c.Close()
		readLine(t, c, br)
		for _, w := range writes {
			fmt.Fprint(c, w)
			if !strings.HasSuffix(w, "\n") {
				time.Sleep(50 * time.Millisecond) // the rest of the line comes later
				continue
			}
			for range strings.Count(w, "\n") {
				readLine(t, c, br)
			}
		}
	}
	raw("EHLO piped\r\nAUTH PLAIN " + plain + "\r\n")
	raw("EHLO split\r\n", "AUTH PLAIN ", plain+"\r\n", "MAIL FROM:<split-"+pw+">\r\n")
	n := 0
	for _, g := range ls.got() {
		if g == "AUTH PLAIN "+realPlain {
			n++
		}
	}
	if n != 3 || !has("MAIL FROM:<split-"+pw+">") {
		t.Errorf("piped and split lines: %d swapped AUTH PLAIN lines, want 3; the server got %q", n, ls.got())
	}
	// Not after anything else, and not past a CR in an AUTH line.
	session("EHLO client", b64pw, "AUTH X\rRCPT TO:<"+pw+"@example.com>")
	if !has(b64pw) || !has("AUTH X\rRCPT TO:<"+pw+"@example.com>") {
		t.Errorf("a stand-in outside the login was swapped: %q", ls.got())
	}
	// A server that greets as SMTP makes it SMTP with no command from the
	// tool.
	ls.mu.Lock()
	ls.greeting = "220 mx.example ESMTP ready\r\n"
	ls.mu.Unlock()
	session("NOOP greeted-" + pw)
	if !has("NOOP greeted-" + pw) {
		t.Errorf("a stand-in was swapped on a server that greeted as SMTP: %q", ls.got())
	}
	// A connection is SMTP by its port, or a greeting that says so.
	if cc := newCredConn(nil, SecureCredential{Name: "m", Type: SecureCredFields, BaseURL: "tls://mail.example:587"}, "mail.example", nil, nil, nil); !cc.smtp {
		t.Error("port 587 is not taken for SMTP")
	}
	for greeting, want := range map[string]bool{"220 mx.example ESMTP ready\r\n": true, "220 files.example FTP ready\r\n": false, "* OK IMAP ready\r\n": false} {
		cc := &credConn{}
		cc.heard([]byte(greeting))
		if cc.smtp != want {
			t.Errorf("greeting %q: smtp=%v", greeting, cc.smtp)
		}
	}
}

// The whole path of gohort.connect from Python: the script's library opens a
// credential's server through the real hook, carrying the run's token, and
// reads the server's greeting. Skips without python3.
func TestPythonConnectReachesTheServerThroughTheHook(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	ls, pool := newLineServer(t, false)
	h, _ := connectionFixture(t, "tls", ls, pool)
	lib := t.TempDir()
	os.WriteFile(filepath.Join(lib, "gohort.py"), []byte(SandboxHookPythonShim), 0o644)
	script := `from gohort import connect
s = connect("mail")
print("greeting", s.makefile("rb").readline().decode().strip())
s.close()
`
	cmd := exec.Command(py, "-c", script)
	cmd.Env = append(os.Environ(), "GOHORT_HOOK_PATH="+h.SocketPath, "GOHORT_RELAY_TOKEN="+h.RelayToken, "PYTHONPATH="+lib)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "greeting * OK ready") {
		t.Fatalf("python connect: %v\n%s", err, out)
	}
}

// A connection dials the machine gohort runs on only for a deployment's or an
// administrator's credential: one of somebody else's is refused it at the
// dial, a record saved while its owner was an administrator included.
func TestAConnectionReachesThisMachineOnlyForAnAdministrators(t *testing.T) {
	if _, err := credConnDial(context.Background(), "127.0.0.1:9", false, false); err == nil || !strings.Contains(err.Error(), "machine gohort runs on") {
		t.Errorf("a person's connection dialled this machine: %v", err)
	}
	ls, pool := newLineServer(t, false)
	h, _ := connectionFixture(t, "tls", ls, pool)
	var reach []bool
	inner := credConnDial
	credConnDial = func(ctx context.Context, addr string, public, thisMachine bool) (net.Conn, error) {
		reach = append(reach, thisMachine)
		return inner(ctx, addr, public, thisMachine)
	}
	dial := func() {
		t.Helper()
		code, _, c, _ := dialCredential(t, h, "mail", h.RelayToken)
		if c != nil {
			c.Close()
		}
		if code != 200 {
			t.Fatalf("connect: %d", code)
		}
	}
	dial()

	adb := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(adb, "pat", "pw", true)
	prev := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prev })
	Secure().Delete("mail")
	own := SecureCredential{Name: "mail", Owner: "pat", Type: SecureCredFields, BaseURL: "tls://" + ls.addr, Fields: []CredField{
		{Name: "username", Value: "pat"}, {Name: "password", Secret: true}}}
	if err := Secure().Save(own, `{"password":"`+mailPassword+`"}`); err != nil {
		t.Fatal(err)
	}
	dial()
	AuthSetUser(adb, "pat", "", false)
	dial()
	if len(reach) != 3 || !reach[0] || !reach[1] || reach[2] {
		t.Errorf("this machine reached by the deployment's, an administrator's, then a person's: %v, want [true true false]", reach)
	}
}
