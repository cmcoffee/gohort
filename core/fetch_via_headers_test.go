package core

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cmcoffee/snugforge/kvlite"
)

// TestFetchViaHeadersReachWire is the regression guard for the CalDAV bridge
// gap: the in-script fetch_via helper could not send custom request headers
// (Depth, Content-Type), so a CalDAV PROPFIND/REPORT built as a shell tool
// kept failing while the equivalent api-mode tool — which DID accept
// request_headers — worked. handleFetchVia now routes through
// DispatchToolCallArgs, so caller headers land as request_headers on the wire.
// This asserts the through-line the hook depends on: method + arbitrary
// headers reach the server, and a caller Authorization header is stripped
// (credential auth wins).
func TestFetchViaHeadersReachWire(t *testing.T) {
	var gotMethod, gotDepth, gotCT, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotDepth = r.Header.Get("Depth")
		gotCT = r.Header.Get("Content-Type")
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write([]byte("<multistatus/>"))
	}))
	defer srv.Close()

	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	// none-type cred over http:// (test server) — no secret needed, empty
	// endpoints = every path under base_url allowed.
	cred := SecureCredential{
		Name:    "apple_caldav",
		Type:    SecureCredNone,
		BaseURL: srv.URL,
	}
	if err := s.Save(cred, ""); err != nil {
		t.Fatalf("save cred: %v", err)
	}

	args := map[string]any{
		"url":    srv.URL + "/195178399/principal/",
		"method": "PROPFIND",
		"body":   "<propfind/>",
		"request_headers": map[string]any{
			"Depth":         "1",
			"Content-Type":  "application/xml",
			"Authorization": "Basic should-be-stripped",
		},
	}
	if _, err := s.DispatchToolCallArgs(nil, "apple_caldav", args); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	if gotMethod != "PROPFIND" {
		t.Errorf("method: got %q want PROPFIND", gotMethod)
	}
	if gotDepth != "1" {
		t.Errorf("Depth header: got %q want 1", gotDepth)
	}
	if gotCT != "application/xml" {
		t.Errorf("Content-Type: got %q want application/xml", gotCT)
	}
	if gotAuth != "" {
		t.Errorf("Authorization should be stripped (credential auth wins), got %q", gotAuth)
	}
}

// TestShimFetchViaCarriesHeaders locks the shim-side half of the same fix:
// both the singleton method and the module-level fetch_via must expose a
// headers param and forward it in the hook payload. Without this the wire
// plumbing above is unreachable from a script.
func TestShimFetchViaCarriesHeaders(t *testing.T) {
	shim := SandboxHookPythonShim
	for _, want := range []string{
		`def fetch_via(self, credential, url, method="GET", body=None, headers=None, request_headers=None, timeout=None, save_to=None):`,
		`"headers": hdrs,`,
		`def fetch_via(credential, url, method="GET", body=None, headers=None, request_headers=None, timeout=None, save_to=None):`,
	} {
		if !strings.Contains(shim, want) {
			t.Errorf("shim missing fetch_via headers plumbing: %q", want)
		}
	}
}

// A script's fetch through a credential reads the whole body. The hook paths
// set the piped flag; without it a response over the general cap is cut, which
// is what turned a 263 KB audio response into JSON with a truncation marker
// inside a base64 string.
func TestAScriptFetchThroughACredentialGetsTheWholeBody(t *testing.T) {
	big := `{"data":"` + strings.Repeat("A", 300*1024) + `"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(big))
	}))
	defer srv.Close()
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	if err := s.Save(SecureCredential{Name: "gen", Type: SecureCredNone, BaseURL: srv.URL}, ""); err != nil {
		t.Fatal(err)
	}
	piped, err := s.DispatchToolCallArgs(nil, "gen", map[string]any{"url": srv.URL + "/x", "__pipe_following": true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(piped, big) || strings.Contains(piped, "truncated") {
		t.Errorf("the piped read should carry the whole %d-byte body unmarked", len(big))
	}
	plain, _ := s.DispatchToolCallArgs(nil, "gen", map[string]any{"url": srv.URL + "/x"})
	if strings.Contains(plain, big) {
		t.Error("a read for a model still stops at the general cap")
	}
	for _, want := range []string{
		`def fetch_url(self, url, method="GET", headers=None, body=None, timeout=30, save_to=None, request_headers=None):`,
		`def fetch_url(url, method="GET", headers=None, body=None, timeout=30, save_to=None, request_headers=None):`,
		`request_headers=request_headers)`,
	} {
		if !strings.Contains(SandboxHookPythonShim, want) {
			t.Errorf("fetch_url should take request_headers as fetch_via does; missing %q", want)
		}
	}
}

// A script's timeout reaches the credentialed call when it is longer than the
// general cap, bounded, and never shortens it. The call used the general cap
// whatever the script asked, so a slow generation could not finish from a
// script.
func TestAScriptTimeoutOnlyRaisesTheCallCap(t *testing.T) {
	base := int(secureAPIRequestTimeout() / time.Second)
	args := map[string]interface{}{}
	raiseCallTimeout(args, map[string]interface{}{"timeout": float64(base + 60)})
	if args[secureTimeoutArg] != base+60 {
		t.Errorf("a longer timeout should reach the call: %v", args[secureTimeoutArg])
	}
	args = map[string]interface{}{}
	raiseCallTimeout(args, map[string]interface{}{"timeout": float64(1)})
	if _, set := args[secureTimeoutArg]; set {
		t.Error("a shorter timeout must not cut the general cap")
	}
	args = map[string]interface{}{}
	raiseCallTimeout(args, map[string]interface{}{"timeout": float64(10000)})
	if args[secureTimeoutArg] != maxHookTimeoutSecs {
		t.Errorf("the timeout is bounded: %v", args[secureTimeoutArg])
	}
	if d := hookMethodDeadline("fetch_via", map[string]interface{}{"timeout": float64(200)}); d < 200*time.Second {
		t.Errorf("the hook's own deadline must outlast the call, got %s", d)
	}
	if !strings.Contains(SandboxHookPythonShim, `request_headers=None, timeout=None, save_to=None):`) {
		t.Error("fetch_via should take timeout=")
	}
}

// A timeout names the fix for a slow endpoint instead of prescribing retries,
// which only hit the same limit: a music generation timed out three times
// running, each retry told it was probably a blip.
func TestATimeoutSaysToRaiseTheWait(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1500 * time.Millisecond)
	}))
	defer srv.Close()
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	if err := s.Save(SecureCredential{Name: "slow", Type: SecureCredNone, BaseURL: srv.URL}, ""); err != nil {
		t.Fatal(err)
	}
	_, err := s.DispatchToolCallArgs(nil, "slow", map[string]any{"url": srv.URL + "/gen", secureTimeoutArg: 1})
	if err == nil {
		t.Fatal("a call past its wait limit should fail")
	}
	for _, want := range []string{"did not respond within 1s", "timeout_sec", "timeout=", "retry once"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the timeout should say %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "once or twice") {
		t.Error("the old advice to keep retrying is gone")
	}
}

// A provider refusing the content gets its own hint: rephrase what is asked,
// not the request's shape. The shape hint told a model to "iterate the
// request", and it rephrased a refused idea a dozen times.
func TestAContentRefusalIsNotAShapeError(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	if err := s.Save(SecureCredential{Name: "gen", Type: SecureCredNone, BaseURL: srv.URL}, ""); err != nil {
		t.Fatal(err)
	}
	body = `{"error":{"code":"prohibited_content","message":"Input blocked: the prompt contains sensitive words"}}`
	out, _ := s.DispatchToolCallArgs(nil, "gen", map[string]any{"url": srv.URL + "/gen", "method": "POST", "body": "{}"})
	if !strings.Contains(out, "REFUSED THE CONTENT") || !strings.Contains(out, "describe the style") || strings.Contains(out, "PATH, QUERY PARAMS") {
		t.Errorf("a content refusal should get the rephrase hint, not the shape hint:\n%s", out)
	}
	body = `{"error":"Bad Request"}`
	out, _ = s.DispatchToolCallArgs(nil, "gen", map[string]any{"url": srv.URL + "/gen", "method": "POST", "body": "{}"})
	if strings.Contains(out, "REFUSED THE CONTENT") || strings.Contains(out, "SERVER SAID WHY") || !strings.Contains(out, "PATH, QUERY PARAMS") {
		t.Errorf("a 400 that gives no reason keeps the shape hint:\n%s", out)
	}
}

// A 4xx that says in words why it was refused is the call's, not the tool's:
// the shape hint told an agent its path was wrong over "You can't vote on your
// own post", and a second such reply had it told the tool "looks broken". A
// field the server names still gets fixed: the note says to.
func TestAServerThatSaysWhyGetsTheReasonNote(t *testing.T) {
	var body string
	status := http.StatusBadRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	if err := s.Save(SecureCredential{Name: "svc", Type: SecureCredNone, BaseURL: srv.URL}, ""); err != nil {
		t.Fatal(err)
	}
	call := func() string {
		out, _ := s.DispatchToolCallArgs(nil, "svc", map[string]any{"url": srv.URL + "/x", "method": "POST", "body": "{}"})
		return out
	}
	for _, c := range []struct {
		status int
		body   string
		reason bool
	}{
		{400, `{"error":"Bad Request","message":"You can't vote on your own post"}`, true},
		{400, `{"message":"Incorrect answer","hint":"Double-check your math"}`, true},
		{400, `{"error":{"message":"Unknown name \"input\": Cannot find field."}}`, true},
		{422, `{"detail":"title must not be empty"}`, true},
		{409, `{"error":"already following this account"}`, true},
		{400, `{"error":"Bad Request","message":"400 Bad Request"}`, false},
		{400, `{"message":"Invalid request."}`, false},
		{400, `not json`, false},
		{404, `{"message":"no such post"}`, false},
	} {
		status, body = c.status, c.body
		out := call()
		if got := strings.Contains(out, "SERVER SAID WHY"); got != c.reason {
			t.Errorf("%d %s: reason note=%v, want %v:\n%s", c.status, c.body, got, c.reason, out)
		}
		if c.reason && strings.Contains(out, "PATH, QUERY PARAMS") {
			t.Errorf("%d %s: a reason in words still got the shape hint", c.status, c.body)
		}
		if strings.Contains(out, secureAPIReasonNote(c.status)) && strings.Contains(secureAPIReasonNote(c.status), c.body) {
			t.Errorf("the note carries the service's words, which would take them out of the injection scan")
		}
	}
}

// A script's read past the cap is an error that names save_to, not a body cut
// short: songs came back cut at 4 MiB every time with no error anywhere. With
// save_to the whole body lands in the workspace.
func TestAScriptReadPastTheCapSaysSaveTo(t *testing.T) {
	big := `{"data":"` + strings.Repeat("A", secureAPIMaxResponseBytesForPipe()+1024) + `"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(big))
	}))
	defer srv.Close()
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	if err := s.Save(SecureCredential{Name: "gen", Type: SecureCredNone, BaseURL: srv.URL}, ""); err != nil {
		t.Fatal(err)
	}
	out, err := s.DispatchToolCallArgs(nil, "gen", map[string]any{"url": srv.URL + "/x", "__pipe_following": true, scriptReadsArg: true})
	if err == nil || out != "" || !strings.Contains(err.Error(), "save_to") {
		t.Fatalf("a script's read past the cap should fail naming save_to, got %d bytes, err=%v", len(out), err)
	}
	if out, err := s.DispatchToolCallArgs(nil, "gen", map[string]any{"url": srv.URL + "/x", "__pipe_following": true}); err != nil || out == "" {
		t.Errorf("a response pipe still reads what fits, as before: err=%v", err)
	}

	ws := t.TempDir()
	out, err = s.DispatchToolCallArgs(&ToolSession{WorkspaceDir: ws}, "gen", map[string]any{"url": srv.URL + "/x", "__pipe_following": true, scriptReadsArg: true, "save_to": "song.json"})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(ws, "song.json"))
	if string(data) != big {
		t.Errorf("save_to should hold the whole %d-byte body, got %d (%s)", len(big), len(data), out)
	}
	if !strings.Contains(SandboxHookPythonShim, `"save_to": save_to or "",`) {
		t.Error("the shim's fetch_via should send save_to")
	}
}

// A check run's write through a credential is refused before anything is
// sent: a covered host never reaches the write gate, so the dispatch asks.
// Its read goes out.
func TestACheckRunWritesNothingThroughACredential(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Write([]byte("ok"))
	}))
	defer srv.Close()
	s := &SecureAPI{db: &DBase{Store: kvlite.MemStore()}}
	if err := s.Save(SecureCredential{Name: "gen", Type: SecureCredNone, BaseURL: srv.URL}, ""); err != nil {
		t.Fatal(err)
	}
	check := &ToolSession{CheckRun: true}
	if _, err := s.DispatchToolCallArgs(check, "gen", map[string]any{"url": srv.URL + "/send", "method": "POST", "body": "{}"}); err == nil || hits != 0 {
		t.Fatalf("a check run's POST through a credential went out: err=%v hits=%d", err, hits)
	}
	if _, err := s.DispatchToolCallArgs(check, "gen", map[string]any{"url": srv.URL + "/read"}); err != nil || hits != 1 {
		t.Errorf("a check run's read through a credential did not go out: err=%v hits=%d", err, hits)
	}
}
