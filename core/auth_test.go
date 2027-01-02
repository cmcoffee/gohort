package core

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/snugforge/kvlite"
)

// Every sign-in, and every attempt that failed, goes in the activity log with
// where it came from. The server log already said so, which an administrator
// does not read; Admin › Activity does.

func signInPost(user, pass, remote string) *http.Request {
	form := url.Values{"username": {user}, "password": {pass}}
	r := httptest.NewRequest(http.MethodPost, "http://gohort.test/login", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("User-Agent", "TestBrowser/1.0")
	r.RemoteAddr = remote
	return r
}

func TestEverySignInAndFailedAttemptIsLogged(t *testing.T) {
	db := loginFixture(t)
	lockoutMu.Lock()
	saved := lockouts
	lockouts = map[string]*lockoutEntry{}
	lockoutMu.Unlock()
	t.Cleanup(func() { lockoutMu.Lock(); lockouts = saved; lockoutMu.Unlock() })
	login := LoginHandler(db)

	login(httptest.NewRecorder(), signInPost("user-a", "wrong", "198.51.100.30:4000"))
	login(httptest.NewRecorder(), signInPost("nobody", "x", "198.51.100.31:4000"))
	AuthSetUser(db, "waiting", "pw-w-123", false)
	if u, ok := AuthGetUser(db, "waiting"); ok {
		u.Pending = true
		db.Set(AuthTable, "user:waiting", u)
	}
	login(httptest.NewRecorder(), signInPost("waiting", "pw-w-123", "198.51.100.32:4000"))
	w := httptest.NewRecorder()
	login(w, signInPost("user-a", "pw-a-123", "198.51.100.33:4000"))
	cookie := sessionCookie(w)
	if cookie == nil {
		t.Fatal("precondition: the good sign-in should succeed")
	}
	out := httptest.NewRequest(http.MethodPost, "http://gohort.test/logout", nil)
	out.AddCookie(cookie)
	LogoutHandler(db)(httptest.NewRecorder(), out)
	for i := 0; i <= maxAttempts(); i++ {
		login(httptest.NewRecorder(), signInPost("guessed", "x", "198.51.100.40:4000"))
	}

	events := activity.List(db, activity.Filter{})
	has := func(kind, user, detail, ip string) bool {
		for _, e := range events {
			if e.Kind == kind && e.User == user && strings.Contains(e.Detail, detail) && (ip == "" || e.IP == ip) {
				return true
			}
		}
		return false
	}
	for _, c := range []struct{ kind, user, detail, ip string }{
		{activity.SignInFailed, "user-a", "wrong username or password", "198.51.100.30"},
		{activity.SignInFailed, "nobody", "wrong username or password", "198.51.100.31"},
		{activity.SignInFailed, "waiting", "waiting for approval", "198.51.100.32"},
		{activity.SignIn, "user-a", "signed in", "198.51.100.33"},
		{activity.SignOut, "user-a", "signed out", ""},
		{activity.SignInFailed, "guessed", "locked out", "198.51.100.40"},
	} {
		if !has(c.kind, c.user, c.detail, c.ip) {
			t.Errorf("no %s event for %q (%q from %s) in %+v", c.kind, c.user, c.detail, c.ip, events)
		}
	}
	if events[0].Browser == "" {
		t.Error("the browser should be recorded")
	}
	for _, e := range events {
		if strings.Contains(e.Detail, "pw-") || strings.Contains(e.User, "pw-") {
			t.Fatalf("a password reached the log: %+v", e)
		}
	}
}

// How the deployment-wide API key may be presented.
//
// The key is a blanket authentication bypass, so where it travels matters: in
// a URL it reaches browser history, Referer headers on any outbound link, and
// the log of every proxy in between. The header has none of that, so the URL
// spelling is off unless a deployment says otherwise.

// keyAuthFixture wires a deployment key and returns the middleware in front of
// a handler that records whether it was reached.
func keyAuthFixture(t *testing.T, allowQuery bool) (http.Handler, *bool) {
	t.Helper()
	db := &DBase{Store: kvlite.MemStore()}

	prevKey, prevAllow := AuthAPIKey, AuthAPIKeyAllowQuery
	AuthAPIKey = func() string { return "s3cret" }
	AuthAPIKeyAllowQuery = func() bool { return allowQuery }
	t.Cleanup(func() { AuthAPIKey, AuthAPIKeyAllowQuery = prevKey, prevAllow })

	// A configured user, so the middleware does not fall through its
	// "no users yet" pass-through and prove nothing. Written directly: this
	// test is about how a key may be presented, not about account creation.
	db.Set(AuthTable, "user:alice", AuthUser{Username: "alice"})

	reached := new(bool)
	h := AuthMiddleware(db, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*reached = true
		w.WriteHeader(http.StatusOK)
	}))
	return h, reached
}

func TestTheKeyIsAcceptedInItsHeader(t *testing.T) {
	h, reached := keyAuthFixture(t, false)
	r := httptest.NewRequest("GET", "/anything", nil)
	r.Header.Set("X-Gohort-Key", "s3cret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !*reached || w.Code != 200 {
		t.Fatalf("the header form was refused: %d %s", w.Code, w.Body.String())
	}
}

// The default. A caller still using the URL is told the whole answer: what was
// wrong, what to send instead, and the setting that puts it back.
func TestTheKeyInAURLIsRefusedAndSaysWhy(t *testing.T) {
	h, reached := keyAuthFixture(t, false)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/anything?key=s3cret", nil))

	if *reached {
		t.Fatal("the URL form was accepted while it is off")
	}
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{"X-Gohort-Key", "?key=", "setup menu"} {
		if !strings.Contains(body, want) {
			t.Errorf("the refusal does not mention %q:\n%s", want, body)
		}
	}
	// It must never hand the key back in its own complaint.
	if strings.Contains(body, "s3cret") {
		t.Error("the refusal echoed the key")
	}
}

// A deployment that has said so keeps the old spelling working.
func TestTheURLFormWorksWhenTurnedOn(t *testing.T) {
	h, reached := keyAuthFixture(t, true)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/anything?key=s3cret", nil))
	if !*reached || w.Code != 200 {
		t.Fatalf("the URL form was refused while it is on: %d %s", w.Code, w.Body.String())
	}
}

// Unset reads as off. A deployment that has never configured this, or one
// whose setting failed to load, must not have the permissive answer.
func TestAnUnsetSettingReadsAsOff(t *testing.T) {
	h, reached := keyAuthFixture(t, false)
	prev := AuthAPIKeyAllowQuery
	AuthAPIKeyAllowQuery = nil
	t.Cleanup(func() { AuthAPIKeyAllowQuery = prev })

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/anything?key=s3cret", nil))
	if *reached {
		t.Fatal("an unset setting allowed the URL form")
	}
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

// A WRONG key in a URL is answered the way a wrong key anywhere else is, not
// with the refusal above. Telling an attacker which spelling to stop guessing
// at is information the refusal should not give away.
func TestAWrongKeyInAURLIsNotToldAboutTheHeader(t *testing.T) {
	h, reached := keyAuthFixture(t, false)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/anything?key=wrong", nil))
	if *reached {
		t.Fatal("a wrong key was accepted")
	}
	if strings.Contains(w.Body.String(), "X-Gohort-Key") {
		t.Error("a wrong key was told how the right one should be presented")
	}
}

// The refusal takes away the bypass, not the session.
//
// A signed-in operator who follows a link carrying the key in its query still
// has a valid cookie. Answering them with a 401 about a credential they did not
// need is a lockout dressed as a security improvement, so the refusal only
// fires when nothing else would have let the request through.
func TestAValidSessionSurvivesTheKeyRefusal(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prevKey, prevAllow, prevAuth := AuthAPIKey, AuthAPIKeyAllowQuery, AuthDB
	AuthAPIKey = func() string { return "s3cret" }
	AuthAPIKeyAllowQuery = func() bool { return false }
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthAPIKey, AuthAPIKeyAllowQuery, AuthDB = prevKey, prevAllow, prevAuth })

	db.Set(AuthTable, "user:alice", AuthUser{Username: "alice"})
	token := AuthCreateSession(db, "alice")

	reached := false
	h := AuthMiddleware(db, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}))

	// Signed in AND carrying the key in the url. The assertion is that it is
	// not refused OVER THE KEY — whatever the per-app gate decides about a
	// made-up path afterwards is a different question and not this one.
	r := httptest.NewRequest("GET", "/anything?key=s3cret", nil)
	r.AddCookie(&http.Cookie{Name: "gohort_session", Value: token})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code == http.StatusUnauthorized || strings.Contains(w.Body.String(), deploymentKeyHeader) {
		t.Fatalf("a valid session was refused over a credential it did not need: %d %s", w.Code, w.Body.String())
	}

	// No session, same url: still refused, because now the key IS the claim.
	_ = reached
	reached = false
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/anything?key=s3cret", nil))
	if reached || w.Code != http.StatusUnauthorized {
		t.Fatalf("the bypass survived without a session: reached=%v status=%d", reached, w.Code)
	}
}

// Nothing a URL carries reaches an auth page as markup: a reset link's token,
// an app path in "access denied" or "app unavailable".
func TestAuthPagesDoNotReflectMarkup(t *testing.T) {
	const evil = `"><script>alert(1)</script>`
	db := &DBase{Store: kvlite.MemStore()}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		w := httptest.NewRecorder()
		ResetHandler(db)(w, httptest.NewRequest(method, "/reset?token="+strings.ReplaceAll(evil, " ", "%20"), nil))
		// The payload itself, not any <script>: every page's head carries the
		// framework's own (webui.StaleRestoreScript).
		if strings.Contains(w.Body.String(), "<script>alert(1)") {
			t.Errorf("%s /reset reflected the token: %s", method, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	serveResetPage(w, evil, "")
	if strings.Contains(w.Body.String(), "<script>alert(1)") || strings.Contains(w.Body.String(), `"><`) {
		t.Errorf("the reset form wrote the token raw: %s", w.Body.String())
	}

	r := httptest.NewRequest(http.MethodGet, "/x", nil)
	w = httptest.NewRecorder()
	writeForbidden(w, r, `<svg onload=alert(1)>`)
	if strings.Contains(w.Body.String(), "<svg") {
		t.Errorf("access denied reflected the path: %s", w.Body.String())
	}
	w = httptest.NewRecorder()
	writeAppDisabled(w, r, `<svg onload=alert(1)>`)
	if strings.Contains(w.Body.String(), "<svg") {
		t.Errorf("app unavailable reflected the path: %s", w.Body.String())
	}
}

func TestPasswordHashingBcryptAndMigration(t *testing.T) {
	pw := "correct horse battery staple"

	// New scheme is bcrypt (self-identifying by the "$2" prefix).
	h := hashPassword(pw)
	if !strings.HasPrefix(h, "$2") {
		t.Fatalf("hashPassword should produce a bcrypt hash, got %q", h)
	}
	if ok, legacy := verifyPassword(h, pw); !ok || legacy {
		t.Errorf("bcrypt verify: got ok=%v legacy=%v, want true,false", ok, legacy)
	}
	if ok, _ := verifyPassword(h, "wrong"); ok {
		t.Errorf("bcrypt verify accepted a wrong password")
	}

	// Per-user salt: two hashes of the SAME password must differ.
	if hashPassword(pw) == h {
		t.Errorf("bcrypt hashes of the same password should differ (missing salt)")
	}

	// A bare legacy SHA-256 hash signs nobody in, even with the right
	// password: every start keeps one under bcrypt first, and one found
	// after that is not trusted.
	legacy := legacyPasswordHash(pw)
	if ok, _ := verifyPassword(legacy, pw); ok {
		t.Errorf("a bare legacy hash was accepted")
	}

	// An empty stored hash never verifies (guards against a blank PassHash bypass).
	if ok, _ := verifyPassword("", pw); ok {
		t.Errorf("empty stored hash should never verify")
	}

	// Passwords longer than bcrypt's 72-byte input cap: the SHA-256 pre-digest
	// means two long passwords that differ only past byte 72 must NOT collide.
	long1 := strings.Repeat("a", 100) + "1"
	long2 := strings.Repeat("a", 100) + "2"
	lh := hashPassword(long1)
	if ok, _ := verifyPassword(lh, long1); !ok {
		t.Errorf("a long password should verify against its own hash")
	}
	if ok, _ := verifyPassword(lh, long2); ok {
		t.Errorf("distinct long passwords must not collide (bcrypt 72-byte cap not handled)")
	}
}

// An admin changing a user's role or password keeps that user's own
// preferences: AuthSetUser used to rebuild the record from five fields.

func TestChangingARoleKeepsTheUsersPreferences(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	db.Set(AuthTable, "user:alice", AuthUser{
		Username: "alice", PassHash: "old", Timezone: "America/Los_Angeles", NotifyForward: "phone",
		PrivateMode: true, InferredDisabled: true, Apps: []string{"/x"},
		PrivateModePerAgent: map[string]bool{"a1": true},
	})
	AuthSetUser(db, "alice", "", true)
	u, _ := AuthGetUser(db, "alice")
	if !u.Admin || u.Timezone != "America/Los_Angeles" || u.NotifyForward != "phone" || !u.PrivateMode ||
		!u.InferredDisabled || !u.PrivateModePerAgent["a1"] || u.PassHash != "old" || len(u.Apps) != 1 {
		t.Fatalf("promotion lost something: %+v", u)
	}
	AuthSetUser(db, "alice", "new-password-123", false)
	u, _ = AuthGetUser(db, "alice")
	if u.Admin || u.PassHash == "old" || u.Timezone != "America/Los_Angeles" {
		t.Fatalf("a password reset should change the hash and nothing else: %+v", u)
	}
}

func csrfReq(host, origin, referer string) *http.Request {
	return csrfReqVia(host, origin, referer, false)
}

// csrfReqVia is csrfReq, sent through gohort-desktop's proxy when desktop is
// set: it carries the header that proxy stamps on everything it forwards.
func csrfReqVia(host, origin, referer string, desktop bool) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "http://"+host+"/x", nil)
	if desktop {
		r.Header.Set(desktopProxyHeader, "gohort-desktop")
	}
	r.Host = host
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if referer != "" {
		r.Header.Set("Referer", referer)
	}
	return r
}

func TestSameOriginRequest(t *testing.T) {
	cases := []struct {
		name            string
		host            string
		origin, referer string
		want            bool
	}{
		{"same origin", "app.example.com", "https://app.example.com", "", true},
		{"cross origin", "app.example.com", "https://evil.com", "", false},
		{"port mismatch is cross-origin", "app.example.com:8181", "https://app.example.com:9999", "", false},
		{"same host:port", "app.example.com:8181", "https://app.example.com:8181", "", true},
		{"referer fallback same", "app.example.com", "", "https://app.example.com/page", true},
		{"referer fallback cross", "app.example.com", "", "https://evil.com/page", false},
		{"origin wins over referer", "app.example.com", "https://app.example.com", "https://evil.com/x", true},
		{"neither present fails open", "app.example.com", "", "", true},
		{"malformed origin rejected", "app.example.com", "://bad", "", false},
		{"host compare is case-insensitive", "App.Example.com", "https://app.example.com", "", true},
		// A remote site can never present a loopback origin — normal cross-origin stays blocked.
		{"remote evil not loopback", "gohort.example.com", "https://evil.com", "", false},
		// A loopback origin without the desktop's proxy is a page in a browser,
		// and on a server hosted on loopback, any other local port is the same
		// site: refused.
		{"another local port, no desktop", "127.0.0.1:8181", "http://127.0.0.1:8888", "", false},
		{"localhost page, no desktop", "localhost:8181", "http://localhost:3000", "", false},
		{"loopback page to a remote server, no desktop", "gohort.example.com", "http://127.0.0.1:34567", "", false},
		{"loopback referer, no desktop", "127.0.0.1:8181", "", "http://127.0.0.1:8888/page", false},
		// Hosted on loopback and opened in a browser: the same origin.
		{"local instance in a browser", "127.0.0.1:8181", "http://127.0.0.1:8181", "", true},
		{"local instance by name", "localhost:8181", "http://localhost:8181", "", true},
	}
	for _, c := range cases {
		if got := SameOriginRequest(csrfReq(c.host, c.origin, c.referer)); got != c.want {
			t.Errorf("%s: SameOriginRequest = %v, want %v", c.name, got, c.want)
		}
	}
	// gohort-desktop: its webview's loopback origin, through its proxy, to a
	// remote server or to an instance hosted on this machine. Allowed.
	desktop := []struct {
		name, host, origin string
	}{
		{"desktop loopback 127.0.0.1", "gohort.example.com", "http://127.0.0.1:34567"},
		{"desktop localhost", "gohort.example.com", "http://localhost:8080"},
		{"desktop wails.localhost", "gohort.example.com", "http://wails.localhost"},
		{"desktop ipv6 loopback", "gohort.example.com", "http://[::1]:9000"},
		{"desktop to a local instance", "127.0.0.1:8181", "http://127.0.0.1:34567"},
	}
	for _, c := range desktop {
		if !SameOriginRequest(csrfReqVia(c.host, c.origin, "", true)) {
			t.Errorf("%s: refused through the desktop's proxy", c.name)
		}
	}
	// The desktop's header does not make a non-loopback origin same-origin.
	if SameOriginRequest(csrfReqVia("gohort.example.com", "https://evil.com", "", true)) {
		t.Error("the desktop header let a remote origin through")
	}
}

func TestIsStateChangingMethod(t *testing.T) {
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		if !IsStateChangingMethod(m) {
			t.Errorf("%s should be state-changing", m)
		}
	}
	for _, m := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
		if IsStateChangingMethod(m) {
			t.Errorf("%s should be treated as safe", m)
		}
	}
}

// The HTTP layer's baseline: every body has a ceiling and every response a
// CSP, login cannot be driven from another site or used to test which names
// exist, the session cookie is Secure behind a TLS-terminating proxy, and a
// new password ends the sessions the old one opened.

// zeroes is an endless body, so a test can send past the 64 MiB default
// without allocating it.
type zeroes struct{}

func (zeroes) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

func TestDashboardChainCapsBodiesAndSetsCSP(t *testing.T) {
	prev := AuthDB
	AuthDB = nil
	t.Cleanup(func() { AuthDB = prev })

	mux := http.NewServeMux()
	mux.HandleFunc("/api/echo", func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, r.Body)
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	h := dashboardChain(mux)

	// Streamed, so the cap is what stops it and not a declared length.
	over := io.LimitReader(zeroes{}, netgate.DefaultBodyLimit+1)
	r := httptest.NewRequest(http.MethodPost, "/api/echo", over)
	r.ContentLength = -1
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a body one byte past the default cap: status %d, want 413", w.Code)
	}

	r = httptest.NewRequest(http.MethodPost, "/api/echo", strings.NewReader(`{"ok":true}`))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("a small body: status %d, want 200", w.Code)
	}
	csp := w.Header().Get("Content-Security-Policy")
	for _, want := range []string{"object-src 'none'", "base-uri 'self'", "frame-ancestors 'self'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %s", csp, want)
		}
	}
	// Anything touching scripts or styles would blank the inline-heavy UI.
	for _, banned := range []string{"script-src", "style-src", "default-src"} {
		if strings.Contains(csp, banned) {
			t.Errorf("CSP %q restricts %s, which the UI's inline scripts and styles cannot survive", csp, banned)
		}
	}
	if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", got)
	}
}

// loginFixture is an auth store with one account, installed as AuthDB.
func loginFixture(t *testing.T) Database {
	t.Helper()
	prevAuth := AuthDB
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "user-a", "pw-a-123", false)
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prevAuth })
	return db
}

// loginPost builds a login form post. remote and origin may be empty.
func loginPost(remote, origin, proto string) *http.Request {
	form := url.Values{"username": {"user-a"}, "password": {"pw-a-123"}}
	r := httptest.NewRequest(http.MethodPost, "http://gohort.test/login", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if remote != "" {
		r.RemoteAddr = remote
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if proto != "" {
		r.Header.Set("X-Forwarded-Proto", proto)
	}
	return r
}

func sessionCookie(w *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == auth_cookie_name && c.Value != "" {
			return c
		}
	}
	return nil
}

func TestLoginRefusesCrossOriginPost(t *testing.T) {
	db := loginFixture(t)
	login := LoginHandler(db)

	w := httptest.NewRecorder()
	login(w, loginPost("198.51.100.20:4000", "https://attacker.example", ""))
	if w.Code != http.StatusForbidden {
		t.Errorf("cross-origin login post: status %d, want 403", w.Code)
	}
	if c := sessionCookie(w); c != nil {
		t.Error("a cross-origin login post was handed a session")
	}

	for _, origin := range []string{"http://gohort.test", ""} {
		w = httptest.NewRecorder()
		login(w, loginPost("198.51.100.21:4000", origin, ""))
		if w.Code != http.StatusFound || sessionCookie(w) == nil {
			t.Errorf("same-origin login (Origin %q): status %d, cookie %v", origin, w.Code, sessionCookie(w) != nil)
		}
	}
}

// An unknown name must cost what a wrong password costs. The margin is wide on
// purpose: without the dummy comparison the two differ by four orders of
// magnitude (a map miss against a bcrypt round), so a factor of four still
// catches the regression without being a flaky timing test.
func TestLoginTimingDoesNotRevealWhichUsersExist(t *testing.T) {
	db := loginFixture(t)
	AuthSetUser(db, "invited", "", false) // an invite: account, no password yet
	AuthCheckPassword(db, "nobody", "x")  // build the dummy hash outside the timing

	fastest := func(user string) time.Duration {
		best := time.Duration(1<<63 - 1)
		for i := 0; i < 3; i++ {
			start := time.Now()
			if AuthCheckPassword(db, user, "wrong-password") {
				t.Fatalf("%s accepted a wrong password", user)
			}
			if d := time.Since(start); d < best {
				best = d
			}
		}
		return best
	}
	wrongPassword := fastest("user-a")
	for _, user := range []string{"nobody", "invited"} {
		if d := fastest(user); d < wrongPassword/4 {
			t.Errorf("a failed login for %q took %s, a wrong password for a real account %s: the difference names which accounts exist", user, d, wrongPassword)
		}
	}
}

func TestSessionCookieSecureBehindTrustedProxy(t *testing.T) {
	db := loginFixture(t)
	login := LoginHandler(db)
	prev := netgate.TrustedProxiesFunc
	netgate.TrustedProxiesFunc = nil // loopback only
	t.Cleanup(func() { netgate.TrustedProxiesFunc = prev })

	cases := []struct {
		name, remote, proto string
		secure              bool
	}{
		{"trusted proxy terminated TLS", "127.0.0.1:5000", "https", true},
		{"trusted proxy over plain http", "127.0.0.1:5000", "http", false},
		{"direct client claims https", "203.0.113.9:4000", "https", false},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		login(w, loginPost(c.remote, "", c.proto))
		ck := sessionCookie(w)
		if ck == nil {
			t.Fatalf("%s: no session cookie (status %d)", c.name, w.Code)
		}
		if ck.Secure != c.secure {
			t.Errorf("%s: login cookie Secure = %v, want %v", c.name, ck.Secure, c.secure)
		}
	}

	// The sliding renewal re-stamps the cookie, and has to decide the same way.
	token := AuthCreateSession(db, "user-a")
	sess, _ := loadAuthSession(db, token)
	sess.Expires = time.Now().Add(time.Minute).Unix() // past halfway: renews
	saveAuthSession(db, token, sess)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	if _, ok := authValidateSessionSliding(db, w, r, token); !ok {
		t.Fatal("the session should validate")
	}
	if ck := sessionCookie(w); ck == nil || !ck.Secure {
		t.Errorf("the renewed cookie behind a TLS-terminating proxy is not Secure: %+v", ck)
	}
}

func TestPasswordChangeEndsOtherSessions(t *testing.T) {
	db := loginFixture(t)
	here := AuthCreateSession(db, "user-a")
	elsewhere := AuthCreateSession(db, "user-a")
	r := httptest.NewRequest(http.MethodPost, "/account/api/password", nil)
	r.AddCookie(&http.Cookie{Name: auth_cookie_name, Value: here})

	if !AuthChangePassword(db, "user-a", "pw-a-123", "pw-a-456", r) {
		t.Fatal("the change should succeed")
	}
	if _, ok := AuthValidateSession(db, here); !ok {
		t.Error("the session that made the change was signed out")
	}
	if _, ok := AuthValidateSession(db, elsewhere); ok {
		t.Error("a session opened with the old password survived the change")
	}

	// An admin reset (and the forgotten-password link) trusts no session.
	if !AuthAdminSetPassword(db, "user-a", "pw-a-789") {
		t.Fatal("the admin reset should succeed")
	}
	if _, ok := AuthValidateSession(db, here); ok {
		t.Error("a session survived an admin password reset")
	}

	// So does the admin user editor, which sets passwords through AuthSetUser.
	again := AuthCreateSession(db, "user-a")
	AuthSetUser(db, "user-a", "pw-a-000", false)
	if _, ok := AuthValidateSession(db, again); ok {
		t.Error("a session survived a password replaced through AuthSetUser")
	}
	// Changing only the admin flag is not a password change.
	kept := AuthCreateSession(db, "user-a")
	AuthSetUser(db, "user-a", "", true)
	if _, ok := AuthValidateSession(db, kept); !ok {
		t.Error("an edit that left the password alone signed the user out")
	}
}

// Public means public in the router's reading too: an escaped slash or a dot
// segment cannot carry a request from a public prefix to somewhere else.
func TestAPublicPrefixCannotBeWalkedOutOf(t *testing.T) {
	RegisterPublicPath("/pubtest/")
	for _, target := range []string{"/pubtest%2f..%2fsecret", "/pubtest/%2e%2e/admin", "/pubtest/./x"} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.URL.Path, r.URL.RawPath = strings.ReplaceAll(strings.ReplaceAll(target, "%2f", "/"), "%2e", "."), target
		if isPublicRequest(r) {
			t.Errorf("%s passed as public", target)
		}
	}
	if !isPublicRequest(httptest.NewRequest(http.MethodGet, "/pubtest/hook", nil)) {
		t.Error("a plain public path was refused")
	}
}

// A reset token is stored under its hash; an older raw record still works and
// moves; a stored key presented as a token does not; setting the password
// ends every other outstanding link.
func TestResetTokensAreHashedAndEndWithAPasswordChange(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	tok := createResetToken(db, "alice")
	for _, k := range db.Keys(AuthResetTable) {
		if strings.Contains(k, tok) {
			t.Fatal("the token is a key name")
		}
		if _, ok := validateResetToken(db, k); ok {
			t.Error("a stored key worked as a token")
		}
	}
	if u, ok := validateResetToken(db, tok); !ok || u != "alice" {
		t.Fatal("a fresh token does not validate")
	}
	db.Set(AuthResetTable, "legacyraw", resetToken{Username: "alice", Expires: 1 << 40})
	if _, ok := validateResetToken(db, "legacyraw"); !ok {
		t.Fatal("a token issued before hashing stopped working")
	}
	AuthSetUser(db, "alice", "old-password", false)
	other := createResetToken(db, "alice")
	AuthAdminSetPassword(db, "alice", "new-password")
	if _, ok := validateResetToken(db, other); ok {
		t.Error("a reset link outlived the password being set")
	}
}

// With no accounts, only a Host a third-party site cannot point here is served.
func TestHostsThatCannotBeRebound(t *testing.T) {
	for _, h := range []string{"127.0.0.1:8080", "[::1]:8080", "localhost", "gohort:8080", "nas.local", "box.lan:9000", "10.0.0.5"} {
		if !hostCannotBeRebound(h) {
			t.Errorf("%s refused", h)
		}
	}
	for _, h := range []string{"attacker.example", "rebind.attacker.example:8080"} {
		if hostCannotBeRebound(h) {
			t.Errorf("%s accepted", h)
		}
	}
}

// A renewal does not write back a session that was revoked meanwhile.
func TestARenewalDoesNotReviveARevokedSession(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	if saveRenewedAuthSession(db, "gone-token", authSession{User: "alice", Expires: 1 << 40}) {
		t.Error("a renewal wrote a session that no longer exists")
	}
	var cur authSession
	if db.Get(AuthSessionTable, sessionStoreKey("gone-token"), &cur) {
		t.Error("the revoked session is back in the store")
	}
}

// The person doing the sharing is not one of the people they can share to.

// Every setter drops the owner from a recipient list, so offering their own
// name was offering a choice that does nothing: pick it, save, watch the chip
// vanish. The small version of a picker that stores names and changes nothing.
func TestTheSharerIsNotOfferedTheirOwnName(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	db.Set(AuthTable, "user:alice", AuthUser{Username: "alice"})
	db.Set(AuthTable, "user:bob", AuthUser{Username: "bob"})
	db.Set(AuthTable, "user:zed", AuthUser{Username: "zed", Pending: true})

	got := string(UserCandidatesJSON(db, "alice"))
	if strings.Contains(got, "alice") {
		t.Errorf("the sharer is offered their own name: %s", got)
	}
	if !strings.Contains(got, "bob") {
		t.Errorf("a colleague is missing: %s", got)
	}
	// Somebody who has not accepted their invitation is nobody to share with.
	if strings.Contains(got, "zed") {
		t.Errorf("a pending user is offered: %s", got)
	}
	// A caller with nobody to exclude gets everybody — an admin granting on a
	// deployment resource may legitimately be one of the grantees.
	if all := string(UserCandidatesJSON(db, "")); !strings.Contains(all, "alice") {
		t.Errorf("an unfiltered listing dropped somebody: %s", all)
	}
}

// One person, one name (core/accountname). A new name is stored lowercased
// and held to plain characters, and refused when an account already has it in
// another case. An existing name in mixed case still signs in, typed in any
// case, and two accounts that differ only by case are not guessed between.
func TestOnePersonHasOneName(t *testing.T) {
	db := loginFixture(t)
	lockoutMu.Lock()
	saved := lockouts
	lockouts = map[string]*lockoutEntry{}
	lockoutMu.Unlock()
	t.Cleanup(func() { lockoutMu.Lock(); lockouts = saved; lockoutMu.Unlock() })
	AuthSetUser(db, "Mixed@Example.test", "pw-m-123", false) // made before the rule
	login := LoginHandler(db)
	signedInAs := func(typed, pass, ip string) string {
		w := httptest.NewRecorder()
		login(w, signInPost(typed, pass, ip))
		c := sessionCookie(w)
		if c == nil {
			return ""
		}
		user, _ := AuthValidateSession(db, c.Value)
		return user
	}
	if got := signedInAs("mixed@example.test", "pw-m-123", "198.51.100.50:4000"); got != "Mixed@Example.test" {
		t.Errorf("an existing name typed in another case signed in as %q", got)
	}
	if got := signedInAs("Mixed@Example.test", "pw-m-123", "198.51.100.51:4000"); got != "Mixed@Example.test" {
		t.Errorf("an existing name typed as stored signed in as %q", got)
	}

	if _, err := AuthCreateInvite(db, "MIXED@example.TEST", false); err == nil {
		t.Error("an invite took an existing name in another case")
	}
	if _, err := AuthCreateInvite(db, "eve@example.test:user-a", false); err == nil {
		t.Error("an invite took a name holding a colon")
	}
	if _, err := AuthCreateInvite(db, " New@Example.test ", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := AuthGetUser(db, "new@example.test"); !ok {
		t.Error("an invited name was not stored lowercased")
	}

	prevSignup := AuthSignupAllowed
	AuthSignupAllowed = func() bool { return true }
	t.Cleanup(func() { AuthSignupAllowed = prevSignup })
	signup := func(email string) {
		form := url.Values{"display_name": {"Fresh"}, "email": {email}, "password": {"pw-s-123"}, "confirm": {"pw-s-123"}}
		r := httptest.NewRequest(http.MethodPost, "http://gohort.test/signup", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.RemoteAddr = "198.51.100.60:4000"
		SignupHandler(db)(httptest.NewRecorder(), r)
	}
	signup("Fresh@Example.test")
	if _, ok := AuthGetUser(db, "fresh@example.test"); !ok {
		t.Error("a signup was not stored lowercased")
	}
	before := len(AuthListUsers(db))
	signup("FRESH@example.TEST")
	signup("mixed@example.test")
	if after := len(AuthListUsers(db)); after != before {
		t.Errorf("a signup in another case made a second account: %d -> %d", before, after)
	}

	// Two accounts made before the rule that differ only by case: neither is
	// guessed at from a third spelling.
	AuthSetUser(db, "Twin@example.test", "pw-t-123", false)
	AuthSetUser(db, "twin@Example.test", "pw-t-123", false)
	if got := signedInAs("TWIN@example.test", "pw-t-123", "198.51.100.52:4000"); got != "" {
		t.Errorf("a name matching two accounts signed in as %q", got)
	}
}

// With no accounts nothing is served: not a post from the instance's own
// page, which is how whoever reached it first made themselves its
// administrator, not a read, and not from loopback, where a same-host proxy
// puts every visitor. With an account the usual sign-in decides.
func TestWithNoAccountsNothingIsServed(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	reached := false
	h := AuthMiddleware(db, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}))
	send := func(method, target, origin, peer string) (int, string) {
		reached = false
		r := httptest.NewRequest(method, target, strings.NewReader("{}"))
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if peer != "" {
			r.RemoteAddr = peer
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	for _, c := range []struct{ method, target, origin, peer string }{
		{"POST", "http://10.0.0.5:8080/admin/api/users", "http://10.0.0.5:8080", ""},
		{"POST", "http://10.0.0.5:8080/admin/api/users", "https://attacker.example", ""},
		{"GET", "http://10.0.0.5:8080/", "", ""},
		{"POST", "http://127.0.0.1:8080/admin/api/users", "http://127.0.0.1:8080", "127.0.0.1:5555"},
	} {
		code, body := send(c.method, c.target, c.origin, c.peer)
		if reached || code != http.StatusServiceUnavailable || !strings.Contains(body, "gohort --setup") {
			t.Errorf("%s %s from %q: %d %q, reached=%v", c.method, c.target, c.peer, code, body, reached)
		}
	}
	db.Set(AuthTable, "user:alice", AuthUser{Username: "alice"})
	if code, _ := send("GET", "http://10.0.0.5:8080/", "", ""); reached || code == http.StatusServiceUnavailable {
		t.Errorf("with an account, a signed-out visitor got %d, reached=%v", code, reached)
	}
}

// A new channel's wake rules are the administrator's, or the built-in ones
// until they set any. Saving the built-in rules, or none, follows the built-in
// rules instead of keeping a copy that would not change with them.
func TestNewChannelWakeRulesFallBackToTheBuiltIn(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	if got := AuthGetChannelDefaultWakeRules(db); got != DefaultDMGatekeeperRule {
		t.Fatalf("unset, new channels start with %q, want the built-in rules", got)
	}
	AuthSetChannelDefaultWakeRules(db, "  WAKE when the owner writes.  ")
	if got := AuthGetChannelDefaultWakeRules(db); got != "WAKE when the owner writes." {
		t.Fatalf("set, new channels start with %q", got)
	}
	for _, back := range []string{"", "   ", DefaultDMGatekeeperRule} {
		AuthSetChannelDefaultWakeRules(db, back)
		var stored string
		db.Get(WebTable, "channel_default_wake_rules", &stored)
		if stored != "" || AuthGetChannelDefaultWakeRules(db) != DefaultDMGatekeeperRule {
			t.Errorf("saving %q stored %q: it should follow the built-in rules", back, stored)
		}
	}
	if got := AuthGetChannelDefaultWakeRules(nil); got != DefaultDMGatekeeperRule {
		t.Errorf("with no store, new channels start with %q", got)
	}
}

// An account still on a legacy SHA-256 hash has it kept under bcrypt at start,
// so the database holds no fast hash a lookup table could reverse. The
// password still signs in, wrong ones do not, the next sign-in leaves an
// ordinary bcrypt hash, and a second pass touches nothing.
func TestALegacyHashIsKeptUnderBcrypt(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	const pw = "correct horse battery staple"
	legacy := legacyPasswordHash(pw)
	db.Set(AuthTable, "user:alice", AuthUser{Username: "alice", PassHash: legacy, Timezone: "America/Los_Angeles"})
	modern := hashPassword("bob's password")
	db.Set(AuthTable, "user:bob", AuthUser{Username: "bob", PassHash: modern})

	if n := AuthWrapLegacyHashes(db); n != 1 {
		t.Fatalf("wrapped %d hash(es), want alice's alone", n)
	}
	var a, b AuthUser
	db.Get(AuthTable, "user:alice", &a)
	db.Get(AuthTable, "user:bob", &b)
	if !strings.HasPrefix(a.PassHash, wrappedLegacyPrefix) || strings.Contains(a.PassHash, legacy) {
		t.Errorf("alice's legacy hash is still in the open: %q", a.PassHash)
	}
	if a.Timezone != "America/Los_Angeles" || b.PassHash != modern {
		t.Errorf("wrapping changed more than the legacy hash: alice=%+v bob=%+v", a, b)
	}
	if ok, needsUpgrade := verifyPassword(a.PassHash, pw); !ok || !needsUpgrade {
		t.Errorf("wrapped verify: got ok=%v legacy=%v, want true,true", ok, needsUpgrade)
	}
	if ok, _ := verifyPassword(a.PassHash, "wrong"); ok {
		t.Error("a wrapped hash accepted a wrong password")
	}
	// The hash itself is not a password: typing it in does not sign in.
	if ok, _ := verifyPassword(a.PassHash, legacy); ok {
		t.Error("a wrapped hash accepted the legacy hash as a password")
	}
	if n := AuthWrapLegacyHashes(db); n != 0 {
		t.Errorf("a second pass wrapped %d again", n)
	}
	if AuthCheckPassword(db, "alice", "wrong") {
		t.Error("sign-in accepted a wrong password")
	}
	if !AuthCheckPassword(db, "alice", pw) {
		t.Fatal("alice could not sign in with her password after the wrap")
	}
	db.Get(AuthTable, "user:alice", &a)
	if !strings.HasPrefix(a.PassHash, "$2") {
		t.Errorf("sign-in did not upgrade the wrapped hash to bcrypt: %q", a.PassHash)
	}
}

// The start-up wiring wraps legacy hashes. The test above calls it by hand.
func TestStartupWrapsLegacyHashes(t *testing.T) {
	src, err := os.ReadFile("../gohort.go")
	if err != nil {
		t.Skip("gohort.go not beside core: ", err)
	}
	if !strings.Contains(string(src), "AuthWrapLegacyHashes(global.db)") {
		t.Error("start-up no longer wraps legacy password hashes")
	}
}

// An administrator is one only from where the admin surface is allowed: the
// allowlist held at /admin and nowhere else, so an administrator's cookie from
// an address off the list still reached the profiler and every route that
// asks RequestIsAdmin. With no list, nothing changes.
func TestTheAdminAllowlistHoldsWhereverAdminIsAsked(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "root", "pw", true)
	prevAuth := AuthDB
	AuthDB = func() Database { return db }
	prevList := netgate.LoadAdminAllowedIPsFunc
	t.Cleanup(func() { AuthDB = prevAuth; netgate.LoadAdminAllowedIPsFunc = prevList })
	session := AuthCreateSession(db, "root")
	req := func(addr string) *http.Request {
		r := httptest.NewRequest("GET", "/debug/pprof/cmdline", nil)
		r.RemoteAddr = addr + ":40000"
		r.AddCookie(&http.Cookie{Name: auth_cookie_name, Value: session})
		return r
	}

	netgate.LoadAdminAllowedIPsFunc = func() string { return "" }
	if !AuthIsAdmin(db, req("203.0.113.7")) || !RequestIsAdmin(req("203.0.113.7")) {
		t.Fatal("with no list, an administrator is one from anywhere")
	}

	netgate.LoadAdminAllowedIPsFunc = func() string { return "10.0.0.0/8" }
	if AuthIsAdmin(db, req("203.0.113.7")) || RequestIsAdmin(req("203.0.113.7")) {
		t.Error("an administrator's session from off the list counted as an administrator")
	}
	w := httptest.NewRecorder()
	handlePprof(w, req("203.0.113.7"))
	if w.Code != http.StatusForbidden {
		t.Errorf("the profiler answered %d off the list", w.Code)
	}
	if !AuthIsAdmin(db, req("10.1.2.3")) || !RequestIsAdmin(req("10.1.2.3")) {
		t.Error("an administrator on the list was refused")
	}
	w = httptest.NewRecorder()
	handlePprof(w, req("10.1.2.3"))
	if w.Code != http.StatusOK {
		t.Errorf("the profiler answered %d on the list", w.Code)
	}
}

// A sign-in that runs out while a page is open in a panel signs in over the
// whole window: the sign-in pages leave a frame of this deployment's for the
// top one, and leave a frame of anyone else's alone. A page someone may not
// open says so in the panel, and the dashboard behind it stays.
func TestTheSignInPageLeavesAPanel(t *testing.T) {
	for name, page := range map[string]func(http.ResponseWriter){
		"sign-up": func(w http.ResponseWriter) { serveSignupPage(w, "") },
		"denied":  func(w http.ResponseWriter) { writeForbidden(w, httptest.NewRequest("GET", "/x/", nil), "/x") },
	} {
		w := httptest.NewRecorder()
		page(w)
		if leaves := strings.Contains(w.Body.String(), authBreakOut); leaves != (name == "sign-up") {
			t.Errorf("%s page leaves a panel: %v", name, leaves)
		}
	}
	w := httptest.NewRecorder()
	serveLoginPage(w, "")
	page := w.Body.String()
	head := page[:strings.Index(page, "</head>")]
	if !strings.Contains(head, authBreakOut) {
		t.Fatal("the sign-in page does not leave a panel")
	}
	for _, want := range []string{"window.top!==window.self", "window.top.location.origin===location.origin", "window.top.location.replace(location.href)"} {
		if !strings.Contains(authBreakOut, want) {
			t.Errorf("the break-out lost %s", want)
		}
	}
}

// A sign-in started elsewhere returns there: /login?next= holds a path on this
// site through the sign-in, once, and nothing that leaves the site.
func TestASignInReturnsToWhereItWasSent(t *testing.T) {
	for raw, want := range map[string]string{
		"/oauth/authorize?client_id=x&state=y": "/oauth/authorize?client_id=x&state=y",
		"/":                                    "/",
		"//evil.example/x":                     "",
		"/\\evil.example":                      "",
		"https://evil.example/":                "",
		"javascript:alert(1)":                  "",
		"relative/path":                        "",
		"/a\r\nSet-Cookie: x=1":                "",
		"":                                     "",
	} {
		if got := loginNextPath(raw); got != want {
			t.Errorf("loginNextPath(%q) = %q, want %q", raw, got, want)
		}
	}
	db := loginFixture(t)
	login := LoginHandler(db)
	next := "/oauth/authorize?client_id=x&state=y"
	w := httptest.NewRecorder()
	login(w, httptest.NewRequest(http.MethodGet, "http://gohort.test/login?next="+url.QueryEscape(next), nil))
	var held *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == loginNextCookie && c.Value != "" {
			held = c
		}
	}
	if held == nil || !held.HttpOnly {
		t.Fatalf("the return was not held: %v", w.Result().Cookies())
	}
	r := loginPost("198.51.100.40:4000", "", "")
	r.AddCookie(held)
	w = httptest.NewRecorder()
	login(w, r)
	if w.Code != http.StatusFound || w.Header().Get("Location") != next {
		t.Errorf("signed in with a held return: %d %q", w.Code, w.Header().Get("Location"))
	}
	cleared := false
	for _, c := range w.Result().Cookies() {
		cleared = cleared || (c.Name == loginNextCookie && c.MaxAge < 0)
	}
	if !cleared {
		t.Error("the return is held for the next sign-in too")
	}
	w = httptest.NewRecorder()
	login(w, loginPost("198.51.100.41:4000", "", ""))
	if w.Header().Get("Location") != "/" {
		t.Errorf("a plain sign-in went to %q", w.Header().Get("Location"))
	}
	w = httptest.NewRecorder()
	login(w, httptest.NewRequest(http.MethodGet, "http://gohort.test/login?next="+url.QueryEscape("//evil.example/"), nil))
	for _, c := range w.Result().Cookies() {
		if c.Name == loginNextCookie {
			t.Error("a return off the site was held")
		}
	}
	// Already signed in: straight there.
	r = httptest.NewRequest(http.MethodGet, "http://gohort.test/login?next="+url.QueryEscape(next), nil)
	r.AddCookie(&http.Cookie{Name: auth_cookie_name, Value: AuthCreateSession(db, "user-a")})
	w = httptest.NewRecorder()
	login(w, r)
	if w.Header().Get("Location") != next {
		t.Errorf("signed in already: went to %q", w.Header().Get("Location"))
	}
}

// Private mode by default holds the same way.
func TestPrivateByDefaultSurvivesSettingOneAgent(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	db.Set(AuthTable, "user:alice", AuthUser{Username: "alice", PassHash: "x", PrivateMode: true})
	AuthSetPrivateModeForAgent(db, "alice", "a1", false)
	if AuthGetPrivateModeForAgent(db, "alice", "a1") {
		t.Error("the agent switched off is Private")
	}
	if !AuthGetPrivateModeForAgent(db, "alice", "a2") {
		t.Error("an agent never set lost Private by default after another was set")
	}
	db.Set(AuthTable, "user:bob", AuthUser{Username: "bob", PassHash: "x"})
	AuthSetPrivateModeForAgent(db, "bob", "a1", true)
	if !AuthGetPrivateModeForAgent(db, "bob", "a1") || AuthGetPrivateModeForAgent(db, "bob", "a2") {
		t.Error("with no default, only the agent set is Private")
	}
}

// Fresh by default holds for every agent the person has not set either way;
// setting one agent no longer ends it for the rest.
func TestFreshByDefaultSurvivesSettingOneAgent(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	db.Set(AuthTable, "user:alice", AuthUser{Username: "alice", PassHash: "x", InferredDisabled: true})
	AuthSetInferredDisabledForAgent(db, "alice", "a1", false)
	if AuthGetInferredDisabledForAgent(db, "alice", "a1") {
		t.Error("the agent switched off is Fresh")
	}
	if !AuthGetInferredDisabledForAgent(db, "alice", "a2") {
		t.Error("an agent never set lost Fresh by default after another was set")
	}
	db.Set(AuthTable, "user:bob", AuthUser{Username: "bob", PassHash: "x"})
	AuthSetInferredDisabledForAgent(db, "bob", "a1", true)
	if !AuthGetInferredDisabledForAgent(db, "bob", "a1") || AuthGetInferredDisabledForAgent(db, "bob", "a2") {
		t.Error("with no default, only the agent set is Fresh")
	}
}

// A new password is held to the deployment's rule: at least the configured
// length, never under 8, and, unless the setting is explicitly off, a
// character that is not a letter, digit or space.
func TestANewPasswordFollowsTheDeploymentRule(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prev })
	check := func(when string, cases map[string]bool) {
		t.Helper()
		for pw, ok := range cases {
			if why := PasswordProblem(pw); (why == "") != ok {
				t.Errorf("%s: %q: problem %q, want ok=%v", when, pw, why, ok)
			}
		}
	}
	check("defaults", map[string]bool{
		"sh0rt!":                       false,
		"longenough":                   false, // no special character
		"long enough":                  false, // a space is not one
		"long-enough":                  true,
		"pässwört!":                    true, // counted in characters, not bytes
		"seven!!":                      false,
		strings.Repeat("a", 128) + "!": false,
		strings.Repeat("a", 127) + "!": true,
	})
	if why := PasswordProblem("longenough"); !strings.Contains(why, "at least 8 characters") || !strings.Contains(why, "not a letter, digit or space") {
		t.Errorf("the message does not state the rule: %q", why)
	}
	db.Set(WebTable, "password_min_length", 12)
	check("minimum 12", map[string]bool{"eleven-char": false, "twelve-chars": true})
	db.Set(WebTable, "password_min_length", 4)
	check("a minimum under the floor", map[string]bool{"abc!": false, "abcdefg!": true})
	db.Set(WebTable, "password_require_special", "off")
	check("special off", map[string]bool{"longenough": true, "short": false})
	if why := PasswordProblem("longenough1"); why != "" {
		t.Errorf("special off still asked for one: %q", why)
	}
	db.Set(WebTable, "password_require_special", "of")
	check("a setting that is not an explicit off", map[string]bool{"longenough": false})
	AuthDB = nil
	check("no database", map[string]bool{"longenough": false, "long-enough": true})
}

// Sign-up and a reset link hold a new password to the deployment's rule: a
// weak one makes no account and changes no password.
func TestSignupAndResetRefuseAWeakPassword(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prevSignup := AuthSignupAllowed
	AuthSignupAllowed = func() bool { return true }
	t.Cleanup(func() { AuthSignupAllowed = prevSignup })
	post := func(h http.HandlerFunc, target, addr string, form url.Values) string {
		r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.RemoteAddr = addr
		w := httptest.NewRecorder()
		h(w, r)
		return w.Body.String()
	}
	body := post(SignupHandler(db), "http://gohort.test/signup", "198.51.100.71:4000",
		url.Values{"email": {"weak@example.test"}, "password": {"longenough"}, "confirm": {"longenough"}})
	if _, ok := AuthGetUser(db, "weak@example.test"); ok || !strings.Contains(body, "Use at least 8 characters") {
		t.Errorf("a sign-up with a weak password made an account (or did not say why): %v", ok)
	}
	post(SignupHandler(db), "http://gohort.test/signup", "198.51.100.72:4000",
		url.Values{"email": {"strong@example.test"}, "password": {"long-enough"}, "confirm": {"long-enough"}})
	if _, ok := AuthGetUser(db, "strong@example.test"); !ok {
		t.Error("a sign-up with a password that meets the rule made no account")
	}

	AuthSetUser(db, "kept@example.test", "old-pass-1", false)
	token := createResetToken(db, "kept@example.test")
	body = post(ResetHandler(db), "http://gohort.test/reset?token="+token, "198.51.100.73:4000",
		url.Values{"password": {"longenough"}, "confirm": {"longenough"}})
	u, _ := AuthGetUser(db, "kept@example.test")
	if ok, _ := verifyPassword(u.PassHash, "old-pass-1"); !ok || !strings.Contains(body, "Use at least 8 characters") {
		t.Errorf("a reset to a weak password changed it (or did not say why): old still works=%v", ok)
	}
}

// A bare legacy hash that came into the database after the start's wrap (an
// old backup put back) signs nobody in, with its password or anything else;
// once wrapped, the same password signs in and the hash is upgraded.
func TestABareLegacyHashSignsNobodyInUntilItIsWrapped(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	const pw = "correct horse battery staple"
	bare := legacyPasswordHash(pw)
	db.Set(AuthTable, "user:carol", AuthUser{Username: "carol", PassHash: bare})
	logged := captureLog(t)
	for _, try := range []string{pw, bare, "wrong"} {
		if AuthCheckPassword(db, "carol", try) {
			t.Errorf("a bare legacy hash signed in with %q", try)
		}
	}
	// The log says why, so an administrator can tell it from a wrong password.
	if why := strings.Join(*logged, "\n"); !strings.Contains(why, `"carol"`) || !strings.Contains(why, "old unprotected form") {
		t.Errorf("the refusal is not explained in the log: %q", why)
	}
	var u AuthUser
	if db.Get(AuthTable, "user:carol", &u); u.PassHash != bare {
		t.Fatalf("a refused sign-in changed the stored hash: %q", u.PassHash)
	}
	AuthWrapLegacyHashes(db)
	if !AuthCheckPassword(db, "carol", pw) {
		t.Fatal("after the wrap the password does not sign in")
	}
	if db.Get(AuthTable, "user:carol", &u); !strings.HasPrefix(u.PassHash, "$2") {
		t.Errorf("not upgraded to bcrypt after signing in: %q", u.PassHash)
	}
}

// Signup refuses a cross-site form, as login does: posted from another site
// it would make an account the attacker chose, from the victim's browser.
func TestSignupRefusesCrossOriginPost(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prev := AuthSignupAllowed
	AuthSignupAllowed = func() bool { return true }
	t.Cleanup(func() { AuthSignupAllowed = prev })
	post := func(addr, origin, email string) int {
		form := url.Values{"email": {email}, "password": {"long-enough"}, "confirm": {"long-enough"}}
		r := httptest.NewRequest(http.MethodPost, "http://gohort.test/signup", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		r.RemoteAddr = addr
		w := httptest.NewRecorder()
		SignupHandler(db)(w, r)
		return w.Code
	}
	if code := post("198.51.100.81:4000", "https://attacker.example", "planted@example.test"); code != http.StatusForbidden {
		t.Errorf("a cross-origin signup answered %d", code)
	}
	if _, ok := AuthGetUser(db, "planted@example.test"); ok {
		t.Error("a cross-origin signup made an account")
	}
	post("198.51.100.82:4000", "http://gohort.test", "mine@example.test")
	if _, ok := AuthGetUser(db, "mine@example.test"); !ok {
		t.Error("a same-origin signup made no account")
	}
}

// A cross-site form posting to /forgot would mail a reset link to whoever it
// names, from the visitor's browser and address. Refused like signup; a
// request from the page itself (or with no Origin, as a script sends) goes on.
func TestForgotRefusesCrossOriginPost(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	post := func(addr, origin string) int {
		form := url.Values{"email": {"nobody@example.test"}}
		r := httptest.NewRequest(http.MethodPost, "http://gohort.test/forgot", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		r.RemoteAddr = addr
		w := httptest.NewRecorder()
		ForgotHandler(db)(w, r)
		return w.Code
	}
	if code := post("198.51.100.91:4000", "https://attacker.example"); code != http.StatusForbidden {
		t.Errorf("a cross-origin reset request answered %d", code)
	}
	for _, origin := range []string{"http://gohort.test", ""} {
		if code := post("198.51.100.92:4000", origin); code != http.StatusOK {
			t.Errorf("a reset request with Origin %q answered %d", origin, code)
		}
	}
}

// The reset page carries its token in the address its form posts to, so it
// and the forgot page are kept by no cache.
func TestTheResetAndForgotPagesAreNeverCached(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "kept@example.test", "old-pass-1", false)
	token := createResetToken(db, "kept@example.test")
	for name, h := range map[string]struct {
		handler http.HandlerFunc
		target  string
	}{
		"reset":  {ResetHandler(db), "http://gohort.test/reset?token=" + token},
		"forgot": {ForgotHandler(db), "http://gohort.test/forgot"},
	} {
		w := httptest.NewRecorder()
		h.handler(w, httptest.NewRequest(http.MethodGet, h.target, nil))
		if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Pragma") != "no-cache" {
			t.Errorf("%s page: Cache-Control %q, Pragma %q", name, w.Header().Get("Cache-Control"), w.Header().Get("Pragma"))
		}
	}
}

// A cross-site form posting to /logout neither ends the session nor sends
// back the cookie-clearing answer; the page's own Logout button still does
// both.
func TestLogoutRefusesCrossOriginPost(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "lou@example.test", "pass-word-1", false)
	token := AuthCreateSession(db, "lou@example.test")
	post := func(origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://gohort.test/logout", nil)
		r.AddCookie(&http.Cookie{Name: auth_cookie_name, Value: token})
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		LogoutHandler(db)(w, r)
		return w
	}
	w := post("https://attacker.example")
	if w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 {
		t.Errorf("a cross-origin logout answered %d with cookies %v", w.Code, w.Result().Cookies())
	}
	if u, _ := AuthValidateSession(db, token); u == "" {
		t.Fatal("a cross-origin logout ended the session")
	}
	if w := post("http://gohort.test"); w.Code != http.StatusFound {
		t.Errorf("the page's own logout answered %d", w.Code)
	}
	if u, _ := AuthValidateSession(db, token); u != "" {
		t.Error("the page's own logout left the session alive")
	}
}

// A callback is built from the Host the client sent when no External URL is
// set, so only a plain host or host:port is taken. The External URL, when set,
// is the address whatever the request says.
func TestSiteBaseTakesOnlyAPlainHost(t *testing.T) {
	auth := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return auth }
	t.Cleanup(func() { AuthDB = prev })

	at := func(host, proto string) (string, error) {
		r := httptest.NewRequest("GET", "/account/mcp/connect", nil)
		r.Host = host
		if proto != "" {
			r.Header.Set("X-Forwarded-Proto", proto)
		}
		return SiteBase(r)
	}
	for host, want := range map[string]string{
		"gohort.lan:8080": "http://gohort.lan:8080",
		"10.0.0.5":        "http://10.0.0.5",
		"[::1]:8080":      "http://[::1]:8080",
	} {
		if got, err := at(host, ""); err != nil || got != want {
			t.Errorf("Host %q: %q, %v; want %q", host, got, err, want)
		}
	}
	if got, _ := at("gohort.example.com", "https"); got != "https://gohort.example.com" {
		t.Errorf("behind an https proxy: %q", got)
	}
	for _, host := range []string{"", "evil.example/x", "me@evil.example", "evil.example?x=1", "evil.example#f", "a b", `evil.example\x`, "%65vil.example", ":8080"} {
		if got, err := at(host, ""); !errors.Is(err, errSiteHost) {
			t.Errorf("Host %q was taken: %q, %v", host, got, err)
		}
	}

	auth.Set(WebTable, "external_url", " https://gohort.example.com/ ")
	if externalURL() != "https://gohort.example.com" {
		t.Errorf("External URL read as %q", externalURL())
	}
	if got, err := at("me@evil.example", ""); err != nil || got != "https://gohort.example.com" {
		t.Errorf("with an External URL set the request's Host still counted: %q, %v", got, err)
	}
}

// A cookie is cleared with the attributes it was set with, and behind a
// TLS-terminating proxy that says so, set and cleared Secure: the login's
// return cookie went by r.TLS alone, and logout cleared the session cookie
// with neither Secure nor SameSite.
func TestCookiesAreClearedAsTheyWereSet(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "lou@example.test", "pass-word-1", false)
	proxied := func(method, target string) *http.Request {
		r := httptest.NewRequest(method, target, nil)
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set("X-Forwarded-Proto", "https")
		return r
	}
	check := func(what string, w *httptest.ResponseRecorder, name string) {
		t.Helper()
		for _, c := range w.Result().Cookies() {
			if c.Name == name {
				if !c.Secure || c.SameSite != http.SameSiteLaxMode || !c.HttpOnly {
					t.Errorf("%s: %+v", what, c)
				}
				return
			}
		}
		t.Errorf("%s: no %s cookie", what, name)
	}
	r := proxied(http.MethodPost, "http://gohort.test/logout")
	r.AddCookie(&http.Cookie{Name: auth_cookie_name, Value: AuthCreateSession(db, "lou@example.test")})
	w := httptest.NewRecorder()
	LogoutHandler(db)(w, r)
	check("logout", w, auth_cookie_name)

	w = httptest.NewRecorder()
	holdLoginNext(w, proxied(http.MethodGet, "http://gohort.test/login?next=/chat"))
	check("holding where to go after login", w, loginNextCookie)
	r = proxied(http.MethodGet, "http://gohort.test/")
	r.AddCookie(&http.Cookie{Name: loginNextCookie, Value: "%2Fchat"})
	w = httptest.NewRecorder()
	takeLoginNext(w, r)
	check("taking it", w, loginNextCookie)
}

// A lockout is listed once, when it begins: the failure that locks a key
// says so, later ones do not, and a new lockout after the old one passes is
// told again.
func TestALockoutIsToldWhenItBegins(t *testing.T) {
	key := "src:198.51.100.77"
	t.Cleanup(func() { clearLockout(key) })
	clearLockout(key)
	lockNow := func() int {
		n := 0
		for {
			n++
			held, newly := recordFailedLogin(key)
			if held {
				if !newly {
					t.Fatal("the failure that locked the key did not say so")
				}
				return n
			}
		}
	}
	if n := lockNow(); n != attemptsFor(key) {
		t.Errorf("locked after %d failures, want %d", n, attemptsFor(key))
	}
	if held, newly := recordFailedLogin(key); !held || newly {
		t.Errorf("a failure during the lockout: held=%v newly=%v", held, newly)
	}
	lockoutMu.Lock()
	lockouts[key].Locked = time.Now().Add(-lockoutDuration() - time.Second)
	lockoutMu.Unlock()
	lockNow()
}

// Through the login page: a guesser who stops exactly at the limit leaves
// the lockout's row (listed at the first refusal, it left none), and however
// many more times they post, there is still just the one.
func TestALockoutLeavesOneRow(t *testing.T) {
	db := loginFixture(t)
	login := LoginHandler(db)
	ip := net.ParseIP("198.51.100.88")
	t.Cleanup(func() {
		for _, k := range loginLockKeys(ip, "user-a") {
			clearLockout(k)
		}
	})
	post := func() {
		r := loginPost("198.51.100.88:1", "", "")
		r.Body = io.NopCloser(strings.NewReader(url.Values{"username": {"user-a"}, "password": {"wrong"}}.Encode()))
		login(httptest.NewRecorder(), r)
	}
	rows := func() int {
		n := 0
		for _, e := range activity.List(db, activity.Filter{Kind: activity.SignInFailed}) {
			if strings.Contains(e.Detail, "locked out") {
				n++
			}
		}
		return n
	}
	for i := 0; i < maxAttempts(); i++ {
		post()
	}
	if n := rows(); n != 1 {
		t.Fatalf("%d lockout rows after exactly the limit, want 1", n)
	}
	for i := 0; i < 6; i++ {
		post()
	}
	if n := rows(); n != 1 {
		t.Errorf("%d lockout rows after more attempts, want 1", n)
	}
}

// The lockout map holds its cap. Full of counters still in their window, a
// name a stranger types is not kept (its attempt counts against the address),
// a new address takes the place of the oldest counter that has not locked,
// and no lockout is dropped to make room, or a run of new addresses would
// lift it. A counter whose window has passed still gives way to anything.
func TestTheLockoutMapHoldsItsCap(t *testing.T) {
	lockoutMu.Lock()
	saved := lockouts
	lockouts = map[string]*lockoutEntry{}
	now := time.Now()
	for i := 0; i < lockoutSources; i++ {
		e := &lockoutEntry{Attempts: 1, LastFail: now.Add(-time.Minute)}
		if i%2 == 0 {
			e.Locked = now
		}
		lockouts[fmt.Sprintf("src:192.0.2.%d", i)] = e
	}
	lockouts["src:192.0.2.1"].LastFail = now.Add(-2 * time.Minute)
	lockoutMu.Unlock()
	t.Cleanup(func() { lockoutMu.Lock(); lockouts = saved; lockoutMu.Unlock() })
	has := func(k string) bool {
		lockoutMu.Lock()
		defer lockoutMu.Unlock()
		_, ok := lockouts[k]
		return ok
	}
	size := func() int {
		lockoutMu.Lock()
		defer lockoutMu.Unlock()
		return len(lockouts)
	}
	locked := func() int {
		lockoutMu.Lock()
		defer lockoutMu.Unlock()
		n := 0
		for _, e := range lockouts {
			if !e.Locked.IsZero() {
				n++
			}
		}
		return n
	}
	for _, k := range []string{"acct:typed-by-a-stranger", "pair:typed-by-a-stranger|src:203.0.113.9"} {
		if held, _ := recordFailedLogin(k); held || has(k) {
			t.Errorf("a full map kept %s", k)
		}
	}
	if size() != lockoutSources {
		t.Fatalf("the map grew to %d", size())
	}
	fresh := "src:203.0.113.9"
	recordFailedLogin(fresh)
	if !has(fresh) {
		t.Fatal("a new address was not counted in a full map")
	}
	if has("src:192.0.2.1") {
		t.Error("the oldest counter that had not locked was kept")
	}
	if size() != lockoutSources || locked() != lockoutSources/2 {
		t.Errorf("size %d with %d locked, want %d with %d", size(), locked(), lockoutSources, lockoutSources/2)
	}
	for i := 1; i < attemptsFor(fresh); i++ {
		recordFailedLogin(fresh)
	}
	if !isLockedOut(fresh) {
		t.Error("a new address in a full map never locked")
	}

	// Every place a lockout: nothing gives way, and the map stays at its cap.
	lockoutMu.Lock()
	for _, e := range lockouts {
		e.Locked = now
	}
	lockoutMu.Unlock()
	if recordFailedLogin("src:203.0.113.10"); has("src:203.0.113.10") || locked() != lockoutSources {
		t.Errorf("a lockout was dropped for a new address: %d locked", locked())
	}

	// A counter whose window has passed gives way, even to an account's.
	lockoutMu.Lock()
	lockouts["src:192.0.2.2"].Locked = now.Add(-lockoutDuration() - time.Second)
	lockoutMu.Unlock()
	if recordFailedLogin("acct:someone"); !has("acct:someone") || has("src:192.0.2.2") {
		t.Error("a passed lockout did not give way")
	}
}
