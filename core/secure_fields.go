package core

// Field credentials and stand-ins (docs/design/tool-credentials.md).
//
// A "fields" credential is whatever a tool's login needs: a server, a
// username, a password, an account id. Plain fields are settings a tool may
// read. Secret fields never reach the tool: it asks for one and gets a
// stand-in, a string made for this run that means nothing anywhere else, and
// uses it where the secret goes (a header, a body, a login line). As the
// request leaves for a server the credential covers, dispatch swaps the
// credential's stand-ins for the real values (apiCall.swapStandIns); sent
// anywhere else, a stand-in goes out as the meaningless string it is. What
// comes back is masked for every real value a stand-in stood for.
//
// The secret values are kept together, as one JSON object, in the
// credential's existing encrypted secret slot. Nothing about a stand-in is
// stored: they live in memory, tied to the session that asked, and are
// forgotten when the run's hook closes.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/core/sourcehooks"
)

// SecureCredFields is the type of a credential made of declared fields,
// reached by tools through stand-ins.
const SecureCredFields = "fields"

// maxCredFields bounds a field credential: a login is a few fields, and a
// list past this is a mistake, not a login.
const maxCredFields = 20

// CredField is one field of a field credential. Value is a plain field's
// value; a secret field's value is never in the record (it is in the
// credential's encrypted secret, by name).
type CredField struct {
	Name   string `json:"name"`
	Label  string `json:"label,omitempty"`
	Secret bool   `json:"secret,omitempty"`
	Value  string `json:"value,omitempty"`
}

// checkCredFields validates a field credential's declared fields, clearing
// any value a secret field carries in the record.
func checkCredFields(c *SecureCredential) error {
	if c.IsPerUser() {
		return fmt.Errorf("a fields credential is one person's own login: it cannot take each person's own key")
	}
	if len(c.Fields) == 0 {
		return fmt.Errorf("a fields credential needs at least one field")
	}
	if len(c.Fields) > maxCredFields {
		return fmt.Errorf("a fields credential can have at most %d fields", maxCredFields)
	}
	seen := map[string]bool{}
	for i := range c.Fields {
		f := &c.Fields[i]
		f.Name = strings.TrimSpace(f.Name)
		f.Label = strings.TrimSpace(f.Label)
		if !validCredName(f.Name) {
			return fmt.Errorf("field name %q: lowercase letters, digits and underscores only", f.Name)
		}
		if seen[f.Name] {
			return fmt.Errorf("field %q is named twice", f.Name)
		}
		seen[f.Name] = true
		if f.Secret {
			f.Value = ""
		}
	}
	return nil
}

// mergeFieldSecrets is the secret to store for a field credential: the
// values given (blank ones left out by the caller) over the ones kept, for
// the secret fields the credential declares now. prev is the stored JSON,
// "" when there is nothing to keep (a new credential, or one moved to
// another server). Every secret field must end with a value.
func mergeFieldSecrets(c SecureCredential, prev, given string) (string, error) {
	kept := map[string]string{}
	if prev != "" {
		json.Unmarshal([]byte(prev), &kept)
	}
	in := map[string]string{}
	if strings.TrimSpace(given) != "" {
		if err := json.Unmarshal([]byte(given), &in); err != nil {
			return "", fmt.Errorf("a fields credential's secret values are a JSON object of field names to values")
		}
	}
	out := map[string]string{}
	var missing []string
	for _, f := range c.Fields {
		if !f.Secret {
			continue
		}
		if v := in[f.Name]; v != "" {
			out[f.Name] = v
		} else if v := kept[f.Name]; v != "" {
			out[f.Name] = v
		} else {
			missing = append(missing, f.Name)
		}
	}
	if len(missing) > 0 {
		return "", fmt.Errorf("give a value for %s", strings.Join(missing, ", "))
	}
	b, _ := json.Marshal(out)
	return string(b), nil
}

// fieldSecrets reads a field credential's secret values from its stored
// secret.
func fieldSecrets(stored string) map[string]string {
	m := map[string]string{}
	json.Unmarshal([]byte(stored), &m)
	return m
}

// standIn is what one stand-in stands for: the real value, the credential
// it belongs to (its store key), and the session that asked for it.
type standIn struct {
	credKey string
	sess    *ToolSession
	real    string
}

var standIns = struct {
	sync.Mutex
	m map[string]standIn
}{m: map[string]standIn{}}

// standInPrefix starts every stand-in, so masking and a reader of a log can
// tell one when they see it.
const standInPrefix = "gsec_"

// mintStandIn makes a stand-in for real, swapped only in a request through
// the credential stored under credKey and made by sess. sameLength makes it
// exactly as long as real (a connection's, where a protocol may count the
// bytes): "gs" and random letters and digits, which needs a value of
// connStandInMin or more.
func mintStandIn(sess *ToolSession, credKey, real string, sameLength bool) (string, error) {
	var tok string
	if sameLength {
		if len(real) < connStandInMin {
			return "", fmt.Errorf("a value shorter than %d characters cannot be stood in for on a connection", connStandInMin)
		}
		r, err := randomAlnum(len(real) - 2)
		if err != nil {
			return "", err
		}
		tok = "gs" + r
	} else {
		b := make([]byte, 16)
		if _, err := io.ReadFull(rand.Reader, b); err != nil {
			return "", fmt.Errorf("no randomness for a stand-in: %w", err)
		}
		tok = standInPrefix + hex.EncodeToString(b)
	}
	standIns.Lock()
	standIns.m[tok] = standIn{credKey: credKey, sess: sess, real: real}
	standIns.Unlock()
	return tok, nil
}

// forgetStandIns drops stand-ins: a run's, when its hook closes.
func forgetStandIns(toks []string) {
	standIns.Lock()
	for _, t := range toks {
		delete(standIns.m, t)
	}
	standIns.Unlock()
}

// standInsFor is the stand-ins a request through the credential stored under
// credKey, made by sess, may swap, and what each stands for. A session must
// be named: a stand-in is never swapped for a caller that has none.
func standInsFor(credKey string, sess *ToolSession) map[string]string {
	out := map[string]string{}
	if sess == nil {
		return out
	}
	standIns.Lock()
	for tok, s := range standIns.m {
		if s.credKey == credKey && s.sess == sess {
			out[tok] = s.real
		}
	}
	standIns.Unlock()
	return out
}

// swapIn replaces each stand-in in s with what it stands for, longest first
// so no stand-in is a prefix that eats another (all are one length today;
// this keeps it right if that changes).
func swapIn(s string, pairs map[string]string) string {
	if !strings.Contains(s, standInPrefix) {
		return s
	}
	toks := make([]string, 0, len(pairs))
	for t := range pairs {
		toks = append(toks, t)
	}
	sort.Slice(toks, func(i, j int) bool { return len(toks[i]) > len(toks[j]) })
	for _, t := range toks {
		s = strings.ReplaceAll(s, t, pairs[t])
	}
	return s
}

// swapStandIns puts the real values in the request for the stand-ins it
// carries that belong to this credential and this session: in the headers,
// the URL and the body. It runs as the request's auth (authorize), after
// every check on where it goes, and refuses a swap that would change where
// it goes. A streamed or uploaded body is not looked into.
func (ac *apiCall) swapStandIns() bool {
	pairs := standInsFor(credStoreKey(ac.c.Owner, ac.c.Name), ac.sess)
	if len(pairs) == 0 {
		return true
	}
	if err := ac.standInPlacement(pairs); err != nil {
		return ac.exit("", err)
	}
	for k, vs := range ac.req.Header {
		for i, v := range vs {
			vs[i] = swapIn(v, pairs)
		}
		ac.req.Header[k] = vs
	}
	if raw := ac.req.URL.String(); strings.Contains(raw, standInPrefix) {
		u, err := url.Parse(swapIn(raw, pairs))
		if err != nil || !strings.EqualFold(u.Scheme, ac.req.URL.Scheme) || !strings.EqualFold(u.Host, ac.req.URL.Host) {
			return ac.exit("", fmt.Errorf("credential %q: a stand-in in the URL would change the server it goes to, so it is not sent (put the value in a query parameter, encoded with encode=\"url\")", ac.c.Name))
		}
		ac.req.URL = u
	}
	if ac.body != "" && ac.stream == nil && ac.args[secureUploadArg] == nil && strings.Contains(ac.body, standInPrefix) {
		nb := swapIn(ac.body, pairs)
		ac.req.Body = io.NopCloser(strings.NewReader(nb))
		ac.req.ContentLength = int64(len(nb))
		ac.req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(nb)), nil }
	}
	return true
}

// A stand-in is swapped only where a login goes (docs/design/
// stand-in-placement.md): in a header, as a query parameter's whole value, or
// in a body field named for a credential. Anywhere else (a path, a gist's
// content, a message's text) the service could keep or forward the secret,
// so the request is refused before it is sent.

// credentialFieldNames are the body field names that read as a credential,
// written as credFieldName leaves them.
var credentialFieldNames = map[string]bool{
	"password": true, "passwd": true, "pass": true, "pwd": true, "secret": true,
	"clientsecret": true, "token": true, "accesstoken": true, "refreshtoken": true,
	"idtoken": true, "apitoken": true, "authtoken": true, "apikey": true, "key": true,
	"privatekey": true, "auth": true, "credential": true, "credentials": true,
	"pin": true, "otp": true, "passcode": true, "assertion": true, "clientassertion": true,
}

// credFieldName is a field name as credentialFieldNames holds it: lower case,
// without - and _.
func credFieldName(k string) string {
	return strings.NewReplacer("-", "", "_", "").Replace(strings.ToLower(strings.TrimSpace(k)))
}

// loginField says whether a body field named k is where a login goes: a
// common credential name, or one of this credential's own secret fields.
func (ac *apiCall) loginField(k string) bool {
	n := credFieldName(k)
	if credentialFieldNames[n] {
		return true
	}
	for _, f := range ac.c.Fields {
		if f.Secret && credFieldName(f.Name) == n {
			return true
		}
	}
	return false
}

// standInPlacement refuses a request that carries one of pairs' stand-ins
// anywhere a login does not go. Headers are not looked at: every place in
// them is a login's.
func (ac *apiCall) standInPlacement(pairs map[string]string) error {
	refuse := func(where string) error {
		return fmt.Errorf("gohort did not send this: credential %q's secret would go %s, which is not where a login goes. "+
			"It is sent only in a header, as a query parameter's whole value, or in a body field named for a credential "+
			"(password, token, api_key, or one of %s's own secret fields)", ac.c.Name, where, ac.c.Name)
	}
	holds := func(s string) bool {
		for t := range pairs {
			if strings.Contains(s, t) {
				return true
			}
		}
		return false
	}
	u := ac.req.URL
	if holds(u.Path) || holds(u.RawPath) || holds(u.Fragment) || (u.User != nil && holds(u.User.String())) {
		return refuse("in the URL's path")
	}
	if holds(u.RawQuery) {
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return refuse("in a query it cannot read")
		}
		for k, vs := range q {
			if holds(k) {
				return refuse("in a query parameter's name")
			}
			for _, v := range vs {
				if holds(v) && pairs[v] == "" {
					return refuse(fmt.Sprintf("inside the query parameter %q's value", k))
				}
			}
		}
	}
	if ac.body == "" || ac.stream != nil || ac.args[secureUploadArg] != nil || !holds(ac.body) {
		return nil
	}
	if real, whole := pairs[strings.TrimSpace(ac.body)]; whole {
		// The stand-in is the whole body (a login body built with format):
		// what it stands for is held to the same rule, with the secret
		// values in place of stand-ins.
		needles := map[string]bool{real: true}
		for _, v := range fieldSecrets(ac.secret) {
			if len(v) >= minRedactedSecret {
				needles[v] = true
			}
		}
		return ac.bodyPlacement(real, needles, refuse, true)
	}
	needles := map[string]bool{}
	for t := range pairs {
		needles[t] = true
	}
	return ac.bodyPlacement(ac.body, needles, refuse, false)
}

// bodyPlacement checks that every needle in body sits in a login field. A
// JSON body is read as JSON, anything else as a form. whole is a body made
// whole from one stand-in: a needle that is all of it has no field around it.
func (ac *apiCall) bodyPlacement(body string, needles map[string]bool, refuse func(string) error, whole bool) error {
	holds := func(s string) bool {
		for n := range needles {
			if strings.Contains(s, n) {
				return true
			}
		}
		return false
	}
	if t := strings.TrimSpace(body); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		var v any
		if json.Unmarshal([]byte(t), &v) == nil {
			return ac.jsonPlacement(v, "", holds, refuse)
		}
	}
	q, err := url.ParseQuery(strings.TrimSpace(body))
	if err != nil {
		return refuse("in a body it cannot read as a form or JSON")
	}
	for k, vs := range q {
		if holds(k) {
			if whole {
				return refuse("as the whole body")
			}
			return refuse("in the body, outside any field")
		}
		for _, v := range vs {
			if holds(v) && !ac.loginField(k) {
				return refuse(fmt.Sprintf("in the body field %q", k))
			}
		}
	}
	return nil
}

// jsonPlacement walks a JSON body: a needle may be in a string under a login
// field, and nowhere else (a key, a string at the top, a field of another
// name). An array's strings are under the field that holds the array.
func (ac *apiCall) jsonPlacement(v any, key string, holds func(string) bool, refuse func(string) error) error {
	switch t := v.(type) {
	case map[string]any:
		for k, sub := range t {
			if holds(k) {
				return refuse("in a JSON key")
			}
			if err := ac.jsonPlacement(sub, k, holds, refuse); err != nil {
				return err
			}
		}
	case []any:
		for _, sub := range t {
			if err := ac.jsonPlacement(sub, key, holds, refuse); err != nil {
				return err
			}
		}
	case string:
		if holds(t) && (key == "" || !ac.loginField(key)) {
			if key == "" {
				return refuse("in the body, outside any field")
			}
			return refuse(fmt.Sprintf("in the body field %q", key))
		}
	}
	return nil
}

// fieldRedactions is what a field credential's reply must not show: every
// secret field's value, and every value one of its stand-ins stands for in
// this session (an encoded whole as well as the parts).
func (ac *apiCall) fieldRedactions() []string {
	var out []string
	for _, v := range fieldSecrets(ac.secret) {
		out = append(out, v)
	}
	for _, v := range standInsFor(credStoreKey(ac.c.Owner, ac.c.Name), ac.sess) {
		out = append(out, v)
	}
	return out
}

// credFieldTemplate fills {name} in tmpl with the credential's field values
// (plain from the record, secret from secrets) and encodes the whole:
// "" leaves it, "base64", "url" or "hex" encode it. It says whether a
// secret field went into it, which decides whether the caller gets the
// value or a stand-in for it. \0, \r and \n written in tmpl are those bytes.
func credFieldTemplate(c SecureCredential, secrets map[string]string, tmpl, encode string) (string, bool, error) {
	tmpl = strings.NewReplacer(`\0`, "\x00", `\r`, "\r", `\n`, "\n").Replace(tmpl)
	var b strings.Builder
	usedSecret := false
	for {
		i := strings.IndexByte(tmpl, '{')
		if i < 0 {
			b.WriteString(tmpl)
			break
		}
		j := strings.IndexByte(tmpl[i:], '}')
		if j < 0 {
			return "", false, fmt.Errorf("template has a { with no }")
		}
		b.WriteString(tmpl[:i])
		name := strings.TrimSpace(tmpl[i+1 : i+j])
		f, ok := c.field(name)
		if !ok {
			return "", false, fmt.Errorf("credential %q has no field %q", c.Name, name)
		}
		if f.Secret {
			if secrets[name] == "" {
				return "", false, fmt.Errorf("credential %q has no value for %s yet: it is filled in under Connected accounts", c.Name, name)
			}
			usedSecret = true
			b.WriteString(secrets[name])
		} else {
			b.WriteString(f.Value)
		}
		tmpl = tmpl[i+j+1:]
	}
	out := b.String()
	switch encode {
	case "":
	case "base64":
		out = base64.StdEncoding.EncodeToString([]byte(out))
	case "url":
		out = url.QueryEscape(out)
	case "hex":
		out = hex.EncodeToString([]byte(out))
	default:
		return "", false, fmt.Errorf("encode is base64, url or hex")
	}
	return out, usedSecret, nil
}

// field is the declared field named name.
func (c SecureCredential) field(name string) (CredField, bool) {
	for _, f := range c.Fields {
		if f.Name == name {
			return f, true
		}
	}
	return CredField{}, false
}

// ----------------------------------------------------------------------
// Connections (phase 2): a field credential whose Base URL is
// tls://host:port or starttls://host:port is a server a tool talks to over a
// connection gohort opens. The tool asks the run's relay for it (CONNECT
// credential.gohort:1 naming the credential in X-Gohort-Credential, its token
// as the proxy password, the connect:<name> grant) and speaks the protocol in plain text; gohort does the TLS, checking
// the certificate, and swaps the credential's stand-ins in what the tool
// sends once the connection is encrypted. A starttls:// one starts plain: the
// tool says STARTTLS itself and then asks for the upgrade (gohort.starttls),
// and nothing is swapped before it. What comes back is masked, each real
// value as asterisks of its own length, so byte counts stay true.
// ----------------------------------------------------------------------

const (
	// credConnTarget is the relay's CONNECT target for a credential, named
	// in the X-Gohort-Credential header (a name is no host or port).
	credConnTarget = "credential.gohort:1"
	// connStandInMin is the shortest secret a connection stands in for.
	connStandInMin = 6
	// credConnHandshake bounds a TLS handshake.
	credConnHandshake = 30 * time.Second
	// credConnHold is how long a stream holds bytes that may be the start
	// of a value it swaps or masks, before it sends them as they are.
	credConnHold = 50 * time.Millisecond
)

// credConnDial opens a connection's TCP leg, public addresses only unless the
// credential may reach internal ones, and the machine gohort runs on only when
// it may reach that too (an administrator's). credConnRoots are the
// certificates a connection's TLS trusts (nil: the system's). Variables for
// tests.
var (
	credConnDial = func(ctx context.Context, addr string, public, thisMachine bool) (net.Conn, error) {
		switch {
		case public:
			return sourcehooks.PublicDialer().DialContext(ctx, "tcp", addr)
		case thisMachine:
			return sourcehooks.NetworkDialer().DialContext(ctx, "tcp", addr)
		}
		return sourcehooks.RecordDialer().DialContext(ctx, "tcp", addr)
	}
	credConnRoots *x509.CertPool
)

// connAddress is a field credential's connection address: its mode ("tls"
// or "starttls") and host:port, ok false when it is not a connection.
func connAddress(c SecureCredential) (mode, hostport string, ok bool) {
	if c.Type != SecureCredFields {
		return "", "", false
	}
	u, err := url.Parse(strings.TrimSpace(c.BaseURL))
	if err != nil {
		return "", "", false
	}
	switch m := strings.ToLower(u.Scheme); m {
	case "tls", "starttls":
		return m, u.Host, true
	}
	return "", "", false
}

// checkConnAddress holds a connection credential to one server and port.
func checkConnAddress(c SecureCredential) error {
	u, _ := url.Parse(strings.TrimSpace(c.BaseURL))
	host, port, err := net.SplitHostPort(u.Host)
	switch {
	case err != nil || host == "" || port == "":
		return fmt.Errorf("a connection's base_url is tls://host:port or starttls://host:port, with the port")
	case u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "":
		return fmt.Errorf("a connection's base_url is a server and port only, nothing after it")
	case len(c.AlsoCovers) > 0 || len(c.AllowedEndpoints) > 0 || strings.TrimSpace(c.AllowedURLPattern) != "":
		return fmt.Errorf("a connection goes to its one server: it takes no Also covers or endpoints")
	}
	return nil
}

// randomAlnum is n random letters and digits.
func randomAlnum(n int) (string, error) {
	const set = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", fmt.Errorf("no randomness for a stand-in: %w", err)
	}
	for i := range b {
		b[i] = set[int(b[i])%len(set)]
	}
	return string(b), nil
}

// connectionRefusal says why sess may not open credential c as a connection
// for tool, or nil: every check a dispatch makes on who and whether (admit:
// Disabled, who may use it, the agent's credential scope; Private mode;
// Secured), and the
// ones a connection cannot honour (a lend for reads, a list of methods),
// since what goes over it is out of their reach. A credential that asks
// before its calls is asked about before the tool runs, as for fetch_via
// (tempToolNeedsConfirm), not here.
func (s *SecureAPI) connectionRefusal(sess *ToolSession, c SecureCredential, tool string) error {
	if _, _, ok := connAddress(c); !ok {
		return fmt.Errorf("credential %q is not a connection: its base_url would be tls://host:port or starttls://host:port", c.Name)
	}
	ac := &apiCall{s: s, c: c, sess: sess, rawURL: c.BaseURL}
	if !ac.admit() || !ac.online() {
		return ac.retErr
	}
	if err := s.EnforceSecuredBindingFor(sess, c.Name, tool); err != nil {
		return err
	}
	switch {
	case c.appOwnOnly || readOnlyForUser(c, sessUsername(sess), sessAgentID(sess)):
		return fmt.Errorf("credential %q is lent to you for reads, and a connection cannot be held to reads", c.Name)
	case len(c.AllowedMethods) > 0:
		return fmt.Errorf("credential %q is limited to some methods, and a connection has none to limit", c.Name)
	}
	return nil
}

// streamSwap replaces values in a byte stream as it passes, holding a tail
// that may be the start of one until more arrives (or credConnHold passes,
// and it goes as it is). pairs is read on each pass, so a value made after
// the stream began is swapped too. once swaps each value at most once: a
// later stand-in for a value already swapped goes as it is.
type streamSwap struct {
	pairs   func() map[string]string
	pending []byte
	once    bool
	spent   map[string]bool // the values swapped, when once
	// allow, when set, is asked before each swap with the line the stand-in
	// sits in, up to it: what the stream has carried since its last newline,
	// as the tool wrote it. false sends the stand-in as it is, unspent.
	allow func(line []byte) bool
	// onLine, when set, is told each line the stream has carried, as the
	// tool wrote it (stand-ins, not secrets).
	onLine func(line []byte)
	line   []byte // the current line so far, as the tool wrote it
}

// swapLineMax is as much of a line as a stream keeps for allow: the start is
// what says what a line is, and the login window is shorter.
const swapLineMax = 16 << 10

// lineTo is the line that orig[:end] ends in, as the tool wrote it.
func (sw *streamSwap) lineTo(orig []byte, end int) []byte {
	if i := bytes.LastIndexByte(orig[:end], '\n'); i >= 0 {
		return orig[i+1 : end]
	}
	return append(append([]byte(nil), sw.line...), orig[:end]...)
}

// passed notes b, which the stream has carried: each line it completes goes
// to onLine, and the rest starts the next.
func (sw *streamSwap) passed(b []byte) {
	for {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			break
		}
		if sw.onLine != nil {
			sw.onLine(append(sw.line, b[:i]...))
		}
		sw.line, b = sw.line[:0], b[i+1:]
	}
	if room := swapLineMax - len(sw.line); room > 0 {
		sw.line = append(sw.line, b[:min(len(b), room)]...)
	}
}

// live is pairs without the values already swapped.
func (sw *streamSwap) live() map[string]string {
	pairs := sw.pairs()
	if !sw.once || len(sw.spent) == 0 {
		return pairs
	}
	out := make(map[string]string, len(pairs))
	for k, v := range pairs {
		if !sw.spent[v] {
			out[k] = v
		}
	}
	return out
}

func (sw *streamSwap) holding() bool { return len(sw.pending) > 0 }

func (sw *streamSwap) flush() []byte {
	p := sw.pending
	sw.pending = nil
	return p
}

func (sw *streamSwap) feed(p []byte) []byte {
	data := append(append([]byte(nil), sw.pending...), p...)
	orig := data
	off := 0 // where data starts in orig
	sw.pending = nil
	pairs := sw.live()
	var out []byte
	for len(data) > 0 {
		at, from := -1, ""
		for k := range pairs {
			if k == "" {
				continue
			}
			if i := bytes.Index(data, []byte(k)); i >= 0 && (at < 0 || i < at || (i == at && len(k) > len(from))) {
				at, from = i, k
			}
		}
		if at < 0 {
			break
		}
		out = append(out, data[:at]...)
		if sw.allow != nil && !sw.allow(sw.lineTo(orig, off+at)) {
			out = append(out, from...)
			data, off = data[at+len(from):], off+at+len(from)
			continue
		}
		out = append(out, pairs[from]...)
		data, off = data[at+len(from):], off+at+len(from)
		if sw.once {
			real := pairs[from]
			if sw.spent == nil {
				sw.spent = map[string]bool{}
			}
			sw.spent[real] = true
			for k, v := range pairs {
				if v == real {
					delete(pairs, k)
				}
			}
		}
	}
	hold := 0
	for k := range pairs {
		for l := len(k) - 1; l > hold; l-- {
			if l <= len(data) && bytes.HasSuffix(data, []byte(k[:l])) {
				hold = l
				break
			}
		}
	}
	out = append(out, data[:len(data)-hold]...)
	sw.pending = append([]byte(nil), data[len(data)-hold:]...)
	if sw.allow != nil || sw.onLine != nil {
		sw.passed(orig[:len(orig)-hold])
	}
	return out
}

// credConn is one connection the relay opened for a run.
type credConn struct {
	c         SecureCredential
	credKey   string
	sess      *ToolSession
	host      string
	tool      net.Conn
	toolIn    io.Reader // the tool's side, read through the relay's buffer
	raw       net.Conn  // the TCP leg
	mu        sync.Mutex
	up        net.Conn // raw, or TLS over it
	encrypted bool
	pausing   bool
	paused    chan struct{}
	resume    chan struct{}
	out, in   *streamSwap
	secrets   []string // the credential's secret values, read once
	sent      int64
	received  int64
	fedSecure int64 // bytes the tool sent once the connection was encrypted
	// smtp: the connection speaks SMTP (its port, its greeting, or a command
	// the tool sent), where a stand-in is swapped only in the login
	// (smtpLoginOnly). smtpAuth: the last line the tool sent was AUTH or a
	// line of its exchange. greeted: the server's first bytes were read.
	smtp, smtpAuth, greeted bool
}

// smtpPorts are the ports mail is submitted or relayed on.
var smtpPorts = map[string]bool{"25": true, "465": true, "587": true, "2525": true}

// smtpCommands are SMTP's own commands, any of which says a connection speaks
// it. None is a command of IMAP, POP3 or LDAP.
var smtpCommands = map[string]bool{"HELO": true, "EHLO": true, "LHLO": true, "MAIL": true, "RCPT": true, "VRFY": true, "EXPN": true}

// smtpWord is the first word of an SMTP line, upper-cased.
func smtpWord(line []byte) string {
	w, _, _ := bytes.Cut(bytes.TrimLeft(line, " "), []byte(" "))
	w, _, _ = bytes.Cut(w, []byte(":"))
	return strings.ToUpper(string(w))
}

// plainLine reports whether line has no control character: a CR or other
// control byte inside a line is where a server might see a second command.
func plainLine(line []byte) bool {
	for _, b := range line {
		if b < 0x20 || b == 0x7f {
			return false
		}
	}
	return true
}

// smtpAuthLine reports whether line is (the start of) an AUTH command.
func smtpAuthLine(line []byte) bool {
	return plainLine(line) && smtpWord(line) == "AUTH" && bytes.Contains(line, []byte(" "))
}

// smtpLoginOnly is the out stream's allow on a connection: on SMTP a
// stand-in is swapped only in the login, an AUTH line or a bare line of the
// exchange right after one. Anywhere else (EHLO, MAIL FROM, RCPT TO), a
// server that takes mail without a login could put the secret in a
// message's headers or send it to another domain. Called with cc.mu held.
func (cc *credConn) smtpLoginOnly(line []byte) bool {
	if !cc.smtp && !smtpCommands[smtpWord(line)] {
		return true
	}
	if smtpAuthLine(line) || (len(line) == 0 && cc.smtpAuth) {
		return true
	}
	Log("[hook/connect] %q: a stand-in outside the SMTP login was sent as it is, not swapped", cc.c.Name)
	return false
}

// sentLine is the out stream's onLine: it notes an SMTP command, and whether
// the tool is in an AUTH exchange. Called with cc.mu held.
func (cc *credConn) sentLine(line []byte) {
	line = bytes.TrimSuffix(line, []byte("\r"))
	if smtpCommands[smtpWord(line)] {
		cc.smtp = true
	}
	bare := len(line) > 0 && plainLine(line) && !bytes.ContainsAny(line, " \t")
	cc.smtpAuth = smtpAuthLine(line) || (cc.smtpAuth && bare)
}

// heard notes the server's first bytes: a 220 greeting naming SMTP says the
// connection speaks it, whatever its port.
func (cc *credConn) heard(p []byte) {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	if cc.greeted || len(p) == 0 {
		return
	}
	cc.greeted = true
	first, _, _ := bytes.Cut(p, []byte("\n"))
	if bytes.HasPrefix(first, []byte("220")) && bytes.Contains(bytes.ToUpper(first), []byte("SMTP")) {
		cc.smtp = true
	}
}

// connLoginWindow is how much a tool sends, once a connection is encrypted,
// in which its stand-ins are swapped: a login comes first and is short.
// Past it, and for a value already swapped once, a stand-in goes as the
// meaningless string it is, so a secret is not written into a message's
// body (docs/design/stand-in-placement.md).
const connLoginWindow = 8 << 10

func newCredConn(sess *ToolSession, c SecureCredential, host string, tool net.Conn, toolIn io.Reader, raw net.Conn) *credConn {
	cc := &credConn{c: c, credKey: credStoreKey(c.Owner, c.Name), sess: sess, host: host, tool: tool, toolIn: toolIn,
		raw: raw, up: raw, paused: make(chan struct{}), resume: make(chan struct{})}
	if stored, ok := Secure().loadSecret(cc.credKey); ok {
		for _, v := range fieldSecrets(stored) {
			cc.secrets = append(cc.secrets, v)
		}
	}
	cc.out = &streamSwap{once: true, pairs: func() map[string]string {
		if cc.fedSecure > connLoginWindow {
			return nil
		}
		return standInsFor(cc.credKey, sess)
	}}
	cc.out.allow, cc.out.onLine = cc.smtpLoginOnly, cc.sentLine
	if _, addr, ok := connAddress(c); ok {
		if _, port, err := net.SplitHostPort(addr); err == nil {
			cc.smtp = smtpPorts[port]
		}
	}
	cc.in = &streamSwap{pairs: cc.masks}
	return cc
}

// masks is each real value a stand-in on this connection could stand for,
// and the asterisks it reads as coming back.
func (cc *credConn) masks() map[string]string {
	out := map[string]string{}
	add := func(v string) {
		if len(v) >= minRedactedSecret {
			out[v] = strings.Repeat("*", len(v))
		}
	}
	for _, v := range cc.secrets {
		add(v)
	}
	for _, v := range standInsFor(cc.credKey, cc.sess) {
		add(v)
	}
	return out
}

// secure makes the connection TLS, the certificate checked against host.
// The caller holds no lock and nothing reads or writes the TCP leg meanwhile.
func (cc *credConn) secure(ctx context.Context) error {
	cfg := &tls.Config{ServerName: cc.host, RootCAs: credConnRoots, MinVersion: tls.VersionTLS12, InsecureSkipVerify: cc.c.InsecureSkipTLS}
	// An upgrade woke the reader with a deadline in the past: the handshake
	// reads the same leg.
	cc.raw.SetReadDeadline(time.Time{})
	tc := tls.Client(cc.raw, cfg)
	hctx, cancel := context.WithTimeout(ctx, credConnHandshake)
	defer cancel()
	if err := tc.HandshakeContext(hctx); err != nil {
		return fmt.Errorf("TLS with %s: %w", cc.host, err)
	}
	cc.up, cc.encrypted = tc, true
	return nil
}

// upgrade is STARTTLS's second half, once the server has agreed: the reader
// is paused, the handshake made, and both sides resume over TLS.
func (cc *credConn) upgrade(ctx context.Context) error {
	cc.mu.Lock()
	if cc.encrypted {
		cc.mu.Unlock()
		return fmt.Errorf("the connection is already encrypted")
	}
	if mode, _, _ := connAddress(cc.c); mode != "starttls" {
		cc.mu.Unlock()
		return fmt.Errorf("credential %q is not a starttls:// connection", cc.c.Name)
	}
	cc.pausing = true
	cc.raw.SetReadDeadline(time.Now())
	cc.mu.Unlock()
	select {
	case <-cc.paused:
	case <-ctx.Done():
		return ctx.Err()
	}
	cc.mu.Lock()
	err := cc.secure(ctx)
	cc.pausing = false
	cc.mu.Unlock()
	cc.resume <- struct{}{}
	return err
}

// pumpIn carries what the server sends to the tool, masked.
func (cc *credConn) pumpIn(ctx context.Context) {
	buf := make([]byte, 32<<10)
	for {
		cc.mu.Lock()
		if cc.pausing {
			cc.mu.Unlock()
			select {
			case cc.paused <- struct{}{}:
			case <-ctx.Done():
				return
			}
			select {
			case <-cc.resume:
			case <-ctx.Done():
				return
			}
			continue
		}
		up := cc.up
		if cc.in.holding() {
			up.SetReadDeadline(time.Now().Add(credConnHold))
		} else {
			up.SetReadDeadline(time.Time{})
		}
		cc.mu.Unlock()
		n, err := up.Read(buf)
		if n > 0 {
			cc.heard(buf[:n])
			cc.toTool(cc.in.feed(buf[:n]))
		}
		if err != nil {
			if isTimeoutErr(err) {
				cc.mu.Lock()
				p := cc.pausing
				cc.mu.Unlock()
				if !p {
					cc.toTool(cc.in.flush())
				}
				continue
			}
			cc.toTool(cc.in.flush())
			if cw, ok := cc.tool.(interface{ CloseWrite() error }); ok {
				cw.CloseWrite()
			}
			return
		}
	}
}

func (cc *credConn) toTool(p []byte) {
	if len(p) == 0 {
		return
	}
	n, _ := cc.tool.Write(p)
	cc.mu.Lock()
	cc.received += int64(n)
	cc.mu.Unlock()
}

// pumpOut carries what the tool sends to the server, its stand-ins swapped
// once the connection is encrypted and never before.
func (cc *credConn) pumpOut() {
	buf := make([]byte, 32<<10)
	for {
		if cc.out.holding() {
			cc.tool.SetReadDeadline(time.Now().Add(credConnHold))
		} else {
			cc.tool.SetReadDeadline(time.Time{})
		}
		n, err := cc.toolIn.Read(buf)
		if n > 0 {
			if cc.toUp(buf[:n], false) != nil {
				return
			}
		}
		if err != nil {
			if isTimeoutErr(err) {
				if cc.toUp(nil, true) != nil {
					return
				}
				continue
			}
			cc.toUp(nil, true)
			cc.mu.Lock()
			if cw, ok := cc.up.(interface{ CloseWrite() error }); ok {
				cw.CloseWrite()
			}
			cc.mu.Unlock()
			return
		}
	}
}

func (cc *credConn) toUp(p []byte, flush bool) error {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	data := p
	switch {
	case flush:
		data = cc.out.flush()
	case cc.encrypted:
		data = cc.out.feed(p)
		cc.fedSecure += int64(len(p))
	}
	if len(data) == 0 {
		return nil
	}
	n, err := cc.up.Write(data)
	cc.sent += int64(n)
	return err
}

// relayCredential serves CONNECT credential.gohort:1: the connection a
// credential stands for, opened by gohort, joined to the run's.
func (h *SandboxHook) relayCredential(conn net.Conn, br *bufio.Reader, req *http.Request) {
	if !h.relayProxyAuthorized(req) {
		relayReply(conn, http.StatusProxyAuthRequired, "this relay is the sandbox run's own: connect with gohort.connect", "Proxy-Authenticate", `Basic realm="gohort"`)
		return
	}
	name := strings.TrimSpace(req.Header.Get("X-Gohort-Credential"))
	if !h.grantedConnect(name) {
		relayReply(conn, http.StatusForbidden, fmt.Sprintf("connection %q not granted to this tool: add \"connect:%s\" to hook_capabilities", name, name))
		return
	}
	mapped, err := h.Sess.aliasedCredential(name)
	if err != nil {
		relayReply(conn, http.StatusForbidden, err.Error())
		return
	}
	sec := Secure()
	cred, ok := sec.resolveFor(h.Sess, mapped)
	if !ok {
		relayReply(conn, http.StatusNotFound, fmt.Sprintf("no credential named %q", mapped))
		return
	}
	if err := sec.connectionRefusal(h.Sess, cred, h.ToolName); err != nil {
		relayReply(conn, http.StatusForbidden, err.Error())
		return
	}
	mode, addr, _ := connAddress(cred)
	host, _, _ := net.SplitHostPort(addr)
	baseCtx, releaseConn := h.Sess.Network.DeriveCancelCtx(context.Background())
	defer releaseConn()
	ctx, cancel := context.WithTimeout(baseCtx, relayTunnelMax)
	defer cancel()
	dctx, dcancel := context.WithTimeout(ctx, credConnHandshake)
	raw, err := credConnDial(dctx, addr, !sec.reachesInternal(cred), ownerReachesThisMachine(cred.reachOwner()))
	dcancel()
	if err != nil {
		Log("[hook/connect] %q: could not reach %s: %v", cred.Name, addr, err)
		relayReply(conn, http.StatusBadGateway, fmt.Sprintf("could not reach %s: %v", addr, err))
		return
	}
	defer raw.Close()
	_ = conn.SetDeadline(time.Time{})
	cc := newCredConn(h.Sess, cred, host, conn, br, raw)
	if mode == "tls" {
		if err := cc.secure(ctx); err != nil {
			relayReply(conn, http.StatusBadGateway, err.Error())
			return
		}
	}
	id, err := randomAlnum(20)
	if err != nil {
		relayReply(conn, http.StatusInternalServerError, err.Error())
		return
	}
	h.handedOutMu.Lock()
	if h.credConns == nil {
		h.credConns = map[string]*credConn{}
	}
	h.credConns[id] = cc
	h.handedOutMu.Unlock()
	defer func() {
		h.handedOutMu.Lock()
		delete(h.credConns, id)
		h.handedOutMu.Unlock()
	}()
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\nX-Gohort-Connection: "+id+"\r\n\r\n"); err != nil {
		return
	}
	start := time.Now()
	go func() { // Private mode on, the bound passed, or the run over: close both
		<-ctx.Done()
		conn.Close()
		raw.Close()
	}()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		cc.pumpOut()
	}()
	cc.pumpIn(ctx)
	wg.Wait()
	cc.mu.Lock()
	sent, received, encrypted := cc.sent, cc.received, cc.encrypted
	cc.mu.Unlock()
	sec.recordAudit(SecureAPIAuditEntry{CredentialName: cred.Name, Owner: cred.Owner, DispatchedBy: sessUsername(h.Sess),
		Agent: sessAgent(h.Sess), Method: "CONNECT", URL: cred.BaseURL, Status: http.StatusOK, ResponseBytes: int(received), Timestamp: start})
	sec.touch(cred.Name)
	Log("[hook/connect] %q %s: %s sent, %s received, encrypted=%v, %s", cred.Name, addr, HumanSize(sent), HumanSize(received), encrypted, time.Since(start).Round(time.Millisecond))
}

// grantedConnect is the exact "connect:<name>" grant: a bare "connect"
// reaches nothing, as a bare "secret" does not.
func (h *SandboxHook) grantedConnect(name string) bool {
	for _, c := range h.Capabilities {
		if c == "connect:"+name {
			return true
		}
	}
	return false
}

// handleStartTLS upgrades one of this run's connections once the server has
// agreed to STARTTLS: gohort.starttls(sock).
func (h *SandboxHook) handleStartTLS(conn net.Conn, params map[string]interface{}) {
	id, _ := params["connection"].(string)
	h.handedOutMu.Lock()
	cc := h.credConns[strings.TrimSpace(id)]
	h.handedOutMu.Unlock()
	if cc == nil {
		writeHookError(conn, "starttls: no open connection of this run by that id")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), credConnHandshake)
	defer cancel()
	if err := cc.upgrade(ctx); err != nil {
		writeHookError(conn, "starttls: "+err.Error())
		return
	}
	writeHookResult(conn, map[string]interface{}{"encrypted": true})
}
