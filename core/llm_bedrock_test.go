package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/core/costledger"
	"github.com/cmcoffee/snugforge/apiclient"
	"github.com/cmcoffee/snugforge/kvlite"
)

func TestBedrockModelID(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"", bedrockDefaultModel},
		{"claude-sonnet-5", "anthropic.claude-sonnet-5"},
		{"anthropic.claude-opus-5", "anthropic.claude-opus-5"},
		// Inference-profile ids carry the prefix mid-string. Prepending to
		// these produces a name Bedrock rejects, so contains beats prefix.
		{"us.anthropic.claude-opus-4-6-v1", "us.anthropic.claude-opus-4-6-v1"},
		{"global.anthropic.claude-sonnet-5", "global.anthropic.claude-sonnet-5"},
	} {
		if got := bedrockModelID(tc.in); got != tc.want {
			t.Errorf("bedrockModelID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBedrockRegionPrecedence(t *testing.T) {
	t.Setenv("AWS_REGION", "eu-west-1")
	t.Setenv("AWS_DEFAULT_REGION", "ap-south-1")
	if got := bedrockRegion("us-west-2"); got != "us-west-2" {
		t.Errorf("configured region should win, got %q", got)
	}
	if got := bedrockRegion(""); got != "eu-west-1" {
		t.Errorf("AWS_REGION should win over AWS_DEFAULT_REGION, got %q", got)
	}
	t.Setenv("AWS_REGION", "")
	if got := bedrockRegion(""); got != "ap-south-1" {
		t.Errorf("AWS_DEFAULT_REGION should be the fallback, got %q", got)
	}
	t.Setenv("AWS_DEFAULT_REGION", "")
	if got := bedrockRegion(""); got != bedrockDefaultRegion {
		t.Errorf("default region, got %q", got)
	}
}

// newSignableRequest mirrors what doRequest builds, since the signature
// depends on the body being reachable through GetBody.
func newSignableRequest(t *testing.T, body []byte) *http.Request {
	t.Helper()
	req, err := http.NewRequest("POST", "https://bedrock-mantle.us-east-1.api.aws/anthropic/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	return req
}

func TestSignAWSV4(t *testing.T) {
	creds := awsCreds{AccessKey: "AKIDEXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}
	when := time.Date(2026, 8, 10, 14, 30, 0, 0, time.UTC)
	body := []byte(`{"model":"anthropic.claude-sonnet-5"}`)

	req := newSignableRequest(t, body)
	if err := signAWSV4(req, body, creds, "us-east-1", bedrockService, when); err != nil {
		t.Fatalf("sign: %v", err)
	}

	auth := req.Header.Get("Authorization")
	// Scope and signed-header list are the two things a server rejects
	// loudest when wrong, and both are silent client-side.
	for _, want := range []string{
		"AWS4-HMAC-SHA256 ",
		"Credential=AKIDEXAMPLE/20260810/us-east-1/bedrock-mantle/aws4_request",
		"SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date",
		"Signature=",
	} {
		if !strings.Contains(auth, want) {
			t.Errorf("Authorization missing %q\n  got: %s", want, auth)
		}
	}
	if got := req.Header.Get("X-Amz-Date"); got != "20260810T143000Z" {
		t.Errorf("X-Amz-Date = %q", got)
	}
	if req.Header.Get("X-Amz-Security-Token") != "" {
		t.Error("no session token was supplied, header should be absent")
	}

	// Same inputs must produce the same signature, or retries break.
	again := newSignableRequest(t, body)
	if err := signAWSV4(again, body, creds, "us-east-1", bedrockService, when); err != nil {
		t.Fatal(err)
	}
	if again.Header.Get("Authorization") != auth {
		t.Error("signature is not deterministic for identical inputs")
	}

	// The payload is signed, so a changed body must change the signature.
	// If this ever passes, the request hash is not covering the body.
	other := []byte(`{"model":"anthropic.claude-opus-5"}`)
	changed := newSignableRequest(t, other)
	if err := signAWSV4(changed, other, creds, "us-east-1", bedrockService, when); err != nil {
		t.Fatal(err)
	}
	if changed.Header.Get("Authorization") == auth {
		t.Error("signature did not change with the payload")
	}
}

func TestSignAWSV4SessionToken(t *testing.T) {
	creds := awsCreds{AccessKey: "AKID", SecretKey: "SECRET", Session: "TOKEN123"}
	body := []byte(`{}`)
	req := newSignableRequest(t, body)
	if err := signAWSV4(req, body, creds, "us-west-2", bedrockService, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if req.Header.Get("X-Amz-Security-Token") != "TOKEN123" {
		t.Error("session token header not set")
	}
	if !strings.Contains(req.Header.Get("Authorization"), "x-amz-security-token") {
		t.Error("session token must be in SignedHeaders when present")
	}
}

func TestSignAWSV4RejectsEmptyCreds(t *testing.T) {
	body := []byte(`{}`)
	req := newSignableRequest(t, body)
	if err := signAWSV4(req, body, awsCreds{}, "us-east-1", bedrockService, time.Now().UTC()); err == nil {
		t.Error("expected an error for empty credentials")
	}
}

func TestProfileFlag(t *testing.T) {
	for in, want := range map[string]string{
		"":        "",
		"default": "",
		"sso-dev": " --profile sso-dev",
	} {
		if got := profileFlag(in); got != want {
			t.Errorf("profileFlag(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCredsFromEnvironment(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDENV")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "SECRETENV")
	t.Setenv("AWS_SESSION_TOKEN", "SESSIONENV")

	creds, expires, err := resolveAWSCreds("", false)
	if err != nil {
		t.Fatalf("resolveAWSCreds: %v", err)
	}
	if creds.AccessKey != "AKIDENV" || creds.SecretKey != "SECRETENV" || creds.Session != "SESSIONENV" {
		t.Errorf("environment credentials not picked up: %+v", creds)
	}
	if !expires.IsZero() {
		t.Error("environment credentials should carry no expiry")
	}
}

// The cache must not re-shell to the AWS CLI on every request, and must
// re-resolve once the credentials are close to expiring.
func TestBedrockCredsCaching(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKID1")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "SECRET1")

	c := &bedrockCreds{} // no explicit profile: the environment is allowed to win
	first, err := c.get()
	if err != nil {
		t.Fatal(err)
	}

	// A cached, unexpired value is returned even though the environment
	// changed underneath: proof the second call did not re-resolve.
	t.Setenv("AWS_ACCESS_KEY_ID", "AKID2")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "SECRET2")
	second, err := c.get()
	if err != nil {
		t.Fatal(err)
	}
	if second.AccessKey != first.AccessKey {
		t.Errorf("cache miss: got %q, want the cached %q", second.AccessKey, first.AccessKey)
	}

	// Inside the refresh margin, it must re-resolve and pick up the change.
	c.expires = time.Now().Add(credRefreshMargin / 2)
	third, err := c.get()
	if err != nil {
		t.Fatal(err)
	}
	if third.AccessKey != "AKID2" {
		t.Errorf("expiring credentials were not refreshed: got %q", third.AccessKey)
	}
}

func TestAWSCredsFromFileProfile(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/credentials"
	if err := os.WriteFile(path, []byte(`
[default]
aws_access_key_id = DEFAULTKEY
aws_secret_access_key = DEFAULTSECRET

; a profile written by a tool that uses the "profile " prefix
[profile work]
aws_access_key_id = WORKKEY
aws_secret_access_key = WORKSECRET
aws_session_token = WORKTOKEN
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", path)

	got, err := awsCredsFromFile("")
	if err != nil || got.AccessKey != "DEFAULTKEY" {
		t.Errorf("default profile: %+v, err=%v", got, err)
	}
	got, err = awsCredsFromFile("work")
	if err != nil || got.AccessKey != "WORKKEY" || got.Session != "WORKTOKEN" {
		t.Errorf("named profile: %+v, err=%v", got, err)
	}
	if _, err = awsCredsFromFile("nope"); err == nil {
		t.Error("expected an error for a missing profile")
	}
}

func TestBedrockEndpointHost(t *testing.T) {
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	if got := bedrockEndpointHost("us-west-2"); got != "bedrock-mantle.us-west-2.api.aws" {
		t.Errorf("bedrockEndpointHost = %q", got)
	}
	// Blank must go through the same region precedence the client uses, or the
	// pre-flight check would validate a different host than the one dialled.
	if got := bedrockEndpointHost(""); got != "bedrock-mantle."+bedrockDefaultRegion+".api.aws" {
		t.Errorf("blank region: %q", got)
	}
}

func TestBedrockProfilePrecedence(t *testing.T) {
	t.Setenv("AWS_PROFILE", "from-env")
	if got := bedrockProfile("from-config"); got != "from-config" {
		t.Errorf("configured profile should win, got %q", got)
	}
	if got := bedrockProfile(""); got != "from-env" {
		t.Errorf("AWS_PROFILE fallback, got %q", got)
	}
	t.Setenv("AWS_PROFILE", "")
	if got := bedrockProfile(""); got != "" {
		t.Errorf("unset should stay empty so AWS picks its own default, got %q", got)
	}
}

// An operator who NAMES a profile must not be silently signed in as whatever
// ambient credentials happen to be in gohort's environment. This is the bug
// that produced a 403 naming a role that appeared nowhere in the config.
func TestExplicitProfileIgnoresAmbientEnvCredentials(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDAMBIENT")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "SECRETAMBIENT")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/nonexistent")
	t.Setenv("PATH", "") // no aws CLI: the profile cannot resolve

	// Explicit profile → must fail loudly rather than sign as the env identity.
	creds, _, err := resolveAWSCreds("named-profile", true)
	if err == nil {
		t.Fatalf("explicit profile silently fell back to %q (%s)", creds.AccessKey, creds.Source)
	}
	if !strings.Contains(err.Error(), "named-profile") {
		t.Errorf("error should name the profile that failed, got: %v", err)
	}

	// No explicit profile → the environment is the documented AWS behaviour.
	creds, _, err = resolveAWSCreds("", false)
	if err != nil {
		t.Fatalf("without an explicit profile the environment should be used: %v", err)
	}
	if creds.AccessKey != "AKIDAMBIENT" {
		t.Errorf("expected the ambient env credentials, got %q", creds.AccessKey)
	}
}

// The prompt-tools fallback describes tools in the system prompt and recovers
// calls from <tool_call> tags. Routing a native-tools API through it recovers
// the tool NAME and drops every argument, which presents as "the model keeps
// sending empty parameters" across every tool at once — including the
// framework's own. The condition that chose it named a single provider, so
// native_tools being unset (its zero value, and the default on a newly
// configured provider) silently caught the rest.
func TestProviderHasNativeTools(t *testing.T) {
	for _, p := range []string{"anthropic", "bedrock", "openai", "gemini", "llama.cpp"} {
		if !ProviderHasNativeTools(p) {
			t.Errorf("%s speaks native tool calling — it must never use the prompt fallback", p)
		}
	}
	// Ollama depends on the model, so the operator toggle still decides.
	if ProviderHasNativeTools("ollama") {
		t.Error("ollama must keep honoring the native_tools toggle")
	}
	// A peer model runs through the llama.cpp client, so it is native too;
	// judged on the raw "peer:<name>" it used to fall back to prompt-parsing.
	if !ProviderHasNativeTools("peer:basement-gpu") {
		t.Error("a peer-backed provider speaks native tool calling through llama.cpp")
	}
	// Case and spacing come from stored config, not a literal.
	if !ProviderHasNativeTools("  Bedrock  ") {
		t.Error("provider matching must tolerate stored whitespace and case")
	}
	// Unknown providers stay conservative.
	if ProviderHasNativeTools("some-future-thing") {
		t.Error("an unrecognized provider must default to honoring the toggle")
	}
}

// Proves what actually goes on the wire for the InvokeModel path: URL, method,
// headers, signature, and body. Everything AWS validates before it looks at
// permissions.
func TestBedrockRuntimeWireFormat(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDTEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "SECRETTEST")
	t.Setenv("AWS_SESSION_TOKEN", "TOKENTEST")

	var gotPath, gotAuth, gotToken, gotCT string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		gotAuth = r.Header.Get("Authorization")
		gotToken = r.Header.Get("X-Amz-Security-Token")
		gotCT = r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"msg_1","model":"m","stop_reason":"end_turn",
			"content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":3,"output_tokens":1}}`)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	api := &apiclient.APIClient{URLScheme: "http", VerifySSL: false}
	llm, err := newBedrockRuntimeLLM(bedrockAuth{}, "anthropic.claude-3-5-sonnet-20241022-v2:0", "us-west-2", host, api)
	if err != nil {
		t.Fatalf("construct: %v", err)
	}

	resp, err := llm.Chat(t.Context(), []Message{{Role: "user", Content: "hi"}})
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	if resp.Content != "ok" {
		t.Errorf("content = %q", resp.Content)
	}

	wantPath := "/model/anthropic.claude-3-5-sonnet-20241022-v2%3A0/invoke"
	if gotPath != wantPath {
		t.Errorf("path = %q, want %q", gotPath, wantPath)
	}
	if gotCT != "application/json" {
		t.Errorf("Content-Type = %q", gotCT)
	}
	if gotToken != "TOKENTEST" {
		t.Errorf("session token header = %q", gotToken)
	}
	for _, want := range []string{
		"AWS4-HMAC-SHA256 ",
		"/us-west-2/bedrock/aws4_request",
		"x-amz-security-token",
	} {
		if !strings.Contains(gotAuth, want) {
			t.Errorf("Authorization missing %q\n  got %s", want, gotAuth)
		}
	}
	if gotBody["anthropic_version"] != bedrockAnthropicVersion {
		t.Errorf("body anthropic_version = %v", gotBody["anthropic_version"])
	}
	if _, bad := gotBody["model"]; bad {
		t.Error("body carried a model field")
	}
	if gotBody["messages"] == nil {
		t.Error("body carried no messages")
	}
}

// Regression against a REAL, confirmed-working Bedrock call: the exact model
// id, region, envelope, and response body from a successful
// `aws bedrock-runtime invoke-model` on an account whose permission set grants
// bedrock:InvokeModel. If this passes, anything still failing in the field is
// configuration or AWS-side, not the client.
func TestBedrockRuntimeAgainstRealInvokeModelExchange(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDTEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "SECRETTEST")

	const realResponse = `{"model":"claude-opus-4-8","id":"msg_bdrk_se7tkefzq42dbw2cjwzdbwc34ia4e6ivays5jxa7h424yc7uy65q","type":"message","role":"assistant","content":[{"type":"text","text":"Hi there! How can I help you today?"}],"stop_reason":"end_turn","stop_sequence":null,"stop_details":null,"usage":{"input_tokens":8,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0},"output_tokens":14,"output_tokens_details":{"thinking_tokens":0},"service_tier":"standard"}}`

	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, realResponse)
	}))
	defer srv.Close()

	api := &apiclient.APIClient{URLScheme: "http", VerifySSL: false}
	llm, err := newBedrockRuntimeLLM(bedrockAuth{}, "us.anthropic.claude-opus-4-8", "us-west-2", strings.TrimPrefix(srv.URL, "http://"), api)
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	resp, err := llm.Chat(t.Context(), []Message{{Role: "user", Content: "hi"}})
	if err != nil {
		t.Fatalf("chat: %v", err)
	}

	// The id has no colon, so it must NOT be mangled by the escaping added for
	// versioned ids.
	if want := "/model/us.anthropic.claude-opus-4-8/invoke"; gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
	}
	if resp.Content != "Hi there! How can I help you today?" {
		t.Errorf("content = %q", resp.Content)
	}
	if resp.StopReason != "end_turn" {
		t.Errorf("stop_reason = %q", resp.StopReason)
	}
	if resp.InputTokens != 8 || resp.OutputTokens != 14 {
		t.Errorf("tokens = %d/%d, want 8/14", resp.InputTokens, resp.OutputTokens)
	}
	if resp.Model != "claude-opus-4-8" {
		t.Errorf("model = %q", resp.Model)
	}
}

// Tool arguments must survive the InvokeModel path. Every grouped tool in the
// fleet takes a required "action", so an input that arrives empty turns every
// call into a bare probe that answers with help text — which is precisely the
// symptom of a turn spent re-calling tools and learning nothing.
func TestBedrockRuntimeCarriesToolArguments(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDTEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "SECRETTEST")

	const withToolUse = `{"model":"claude-opus-5","id":"msg_1","type":"message","role":"assistant",
		"stop_reason":"tool_use","content":[
			{"type":"text","text":"Looking that up."},
			{"type":"tool_use","id":"toolu_1","name":"archetype","input":{"action":"read","slug":"knowledge_base"}}
		],"usage":{"input_tokens":8,"output_tokens":14}}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, withToolUse)
	}))
	defer srv.Close()

	api := &apiclient.APIClient{URLScheme: "http", VerifySSL: false}
	llm, err := newBedrockRuntimeLLM(bedrockAuth{}, "us.anthropic.claude-opus-5", "us-west-2", strings.TrimPrefix(srv.URL, "http://"), api)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := llm.Chat(t.Context(), []Message{{Role: "user", Content: "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %d, want 1", len(resp.ToolCalls))
	}
	tc := resp.ToolCalls[0]
	if tc.Name != "archetype" {
		t.Errorf("name = %q", tc.Name)
	}
	if tc.Args["action"] != "read" || tc.Args["slug"] != "knowledge_base" {
		t.Errorf("arguments were lost in transit: %+v", tc.Args)
	}
}

// A tool input the decoder cannot read must not silently become "no arguments".
// That is how a grouped tool ends up answering with its usage spec: the model
// constructed a call, the arguments were dropped in transit, and nothing said so.
func TestToolInputShapesAndFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		input   string
		want    string
		wantErr bool
	}{
		"object":         {`{"action":"read","slug":"kb"}`, "read", false},
		"string-encoded": {`"{\"action\":\"read\",\"slug\":\"kb\"}"`, "read", false},
		"empty":          {``, "", false},
		"empty string":   {`""`, "", false},
		"garbage":        {`"not json at all"`, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			args, err := decodeToolInput([]byte(tc.input))
			if tc.wantErr && err == nil {
				t.Fatal("an undecodable input must report an error, not degrade to a bare call")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.want != "" && args["action"] != tc.want {
				t.Errorf("action = %v, want %q", args["action"], tc.want)
			}
			if args == nil {
				t.Error("args must never be nil — callers index it directly")
			}
		})
	}
}

// A Bedrock credential failure has to say enough to tell "AWS refused" apart
// from "this process is not looking where you logged in". Those two produce
// the same non-zero exit and lead to opposite actions: go fix an SSO
// assignment, versus go look at which user the service runs as.

func TestAnOldCLIIsRecognizedAsTooOldForExportCredentials(t *testing.T) {
	for _, tc := range []struct {
		ver string
		old bool
		why string
	}{
		{"aws-cli/2.4.18", true, "2.4 predates export-credentials"},
		{"aws-cli/1.29.0", true, "every v1 predates it"},
		{"aws-cli/2.12.9", true, "2.12 is the last release without it"},
		{"aws-cli/2.13.0", false, "2.13 is where it landed"},
		{"aws-cli/2.30.1", false, "anything newer has it"},
		{"aws-cli/3.0.0", false, "a future major is not older"},
		// An unparseable version must NOT read as too old. Guessing wrong here
		// sends somebody to upgrade a CLI that was never the problem, which is
		// the failure this whole diagnosis exists to prevent.
		{"aws-cli/experimental", false, "an unparseable version is not a verdict"},
		{"", false, "no version is not a verdict"},
	} {
		if got := awsCLITooOld(tc.ver); got != tc.old {
			t.Errorf("awsCLITooOld(%q) = %v, want %v: %s", tc.ver, got, tc.old, tc.why)
		}
	}
}

// The version is read off the banner, which v2 prints to stdout and some v1
// builds print to stderr. Missing it on the exact CLI whose age IS the problem
// would make the diagnosis worse than silence.
func TestTheCLIVersionIsReadFromEitherStream(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	for _, stream := range []string{"1", "2"} {
		bin := fakeAWS(t, "echo 'aws-cli/2.4.18 Python/3.8.8 Linux/x86_64' >&"+stream)
		got, ok := awsCLIVersion(bin)
		if !ok || got != "aws-cli/2.4.18" {
			t.Errorf("version off fd %s = %q (ok=%v), want aws-cli/2.4.18", stream, got, ok)
		}
	}
}

// A binary that prints no banner leaves the version unknown rather than
// inventing one, and the diagnosis still carries the facts that do not need it.
func TestAnUnreadableVersionStillDiagnoses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	bin := fakeAWS(t, "echo 'no banner here'")
	if _, ok := awsCLIVersion(bin); ok {
		t.Error("a binary with no banner reported a version")
	}
	d := awsCLIDiagnosis(bin)
	if !strings.Contains(d, "version unknown") {
		t.Errorf("the diagnosis hides that the version could not be read: %s", d)
	}
	if !strings.Contains(d, bin) {
		t.Errorf("the diagnosis does not name which binary was run: %s", d)
	}
}

// The three facts, and the right closing advice for each case.
func TestTheDiagnosisNamesBinaryUserAndHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	t.Setenv("HOME", "/home/placeholder")

	old := awsCLIDiagnosis(fakeAWS(t, "echo 'aws-cli/2.4.18 Python/3.8.8 Linux/x86_64'"))
	if !strings.Contains(old, "aws-cli/2.4.18") {
		t.Errorf("the version is missing: %s", old)
	}
	if !strings.Contains(old, "/home/placeholder") {
		t.Errorf("HOME is missing, so nobody can see whose token cache was read: %s", old)
	}
	if !strings.Contains(old, "running as ") {
		t.Errorf("the effective user is missing: %s", old)
	}
	// Too old is a DIFFERENT instruction. Telling somebody to re-run
	// `aws sso login` when the subcommand does not exist in their CLI sends
	// them around a loop that cannot terminate.
	if !strings.Contains(old, "upgrade the CLI") {
		t.Errorf("an ancient CLI is not called out: %s", old)
	}
	if strings.Contains(old, "aws sso login") {
		t.Errorf("an ancient CLI is told to log in again, which cannot help: %s", old)
	}

	cur := awsCLIDiagnosis(fakeAWS(t, "echo 'aws-cli/2.31.0 Python/3.12.0 Linux/x86_64'"))
	if strings.Contains(cur, "upgrade the CLI") {
		t.Errorf("a current CLI is blamed for its age: %s", cur)
	}
	// The per-user token cache is the most common cause and the hardest to
	// see, because the operator's own login is genuinely fine.
	if !strings.Contains(cur, "per-user") || !strings.Contains(cur, "aws sso login") {
		t.Errorf("a current CLI does not get pointed at the per-user token cache: %s", cur)
	}
}

// fakeAWS writes an executable stub and returns its path. t.TempDir is removed
// with the test, so nothing lands in the tree.
func fakeAWS(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "aws")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// AWS words its refusals for somebody holding the API reference. The two that
// cost the most time here each have a SETTING behind them, and neither
// mentions it.

func TestTheInferenceProfileRefusalNamesTheFix(t *testing.T) {
	// The message AWS actually returns, verbatim, including its curly
	// apostrophe - a match written against a straightened copy would pass its
	// test and never fire in production.
	const aws = "Invocation of model ID anthropic.claude-opus-5 with on-demand throughput isn’t supported. " +
		"Retry your request with the ID or ARN of an inference profile that contains this model."

	hint := bedrockHint("anthropic.claude-opus-5", aws)
	if hint == "" {
		t.Fatal("the refusal that costs the most time here carries no hint")
	}
	// The exact string to paste, not a description of its shape.
	if !strings.Contains(hint, `"us.anthropic.claude-opus-5"`) {
		t.Errorf("the hint does not name the id to use: %s", hint)
	}
	// And where to put it. A correct sentence about inference profiles still
	// leaves somebody hunting for the field.
	if !strings.Contains(hint, "Model setting") || !strings.Contains(hint, "Admin -> LLMs") {
		t.Errorf("the hint does not say which setting to change: %s", hint)
	}
	// The other region groups are named, because guessing one for the
	// operator fails exactly as this did.
	if !strings.Contains(hint, "eu.") {
		t.Errorf("the hint offers only one region group: %s", hint)
	}

	// A model that ALREADY carries a prefix does not get a doubled one - that
	// produces a name Bedrock rejects with a confusing "model not found".
	if h := bedrockHint("us.anthropic.claude-opus-5", aws); strings.Contains(h, "us.us.") {
		t.Errorf("the hint doubled the prefix: %s", h)
	}

	// Appended, never substituted: AWS's own wording is what a search finds
	// and what a support case quotes.
	full := withBedrockHint("anthropic.claude-opus-5", aws)
	if !strings.HasPrefix(full, aws) {
		t.Error("the hint replaced AWS's wording instead of following it")
	}

	// Nothing to add, nothing added. A hint on every error is a hint nobody
	// reads.
	if h := bedrockHint("anthropic.claude-opus-5", "The security token included in the request is expired"); h != "" {
		t.Errorf("an unrelated error grew a hint: %s", h)
	}
	if got := withBedrockHint("m", "plain failure"); got != "plain failure" {
		t.Errorf("an unrelated message was rewritten: %q", got)
	}
}

// The other half of the same confusion: the account grants one Bedrock API and
// not the other, and the refusal names an IAM action rather than the switch
// that picks between them.
func TestTheWrongBedrockAPINamesTheSwitch(t *testing.T) {
	const aws = "User is not authorized to perform: bedrock-mantle:CreateInference on this resource"
	hint := bedrockHint("anthropic.claude-opus-5", aws)
	if !strings.Contains(hint, "InvokeModel") {
		t.Errorf("the hint does not name the other API: %s", hint)
	}
}

// "It keeps using us-east-1 even though I set us-west-2" has two causes that
// look identical from outside, and both end at the same default.
func TestTheRegionSaysWhereItCameFrom(t *testing.T) {
	if got := bedrockRegionNote("us-west-2", "us-west-2", ""); !strings.Contains(got, "this tier's AWS region setting") {
		t.Errorf("a configured region does not say so: %s", got)
	}
	// Nothing configured, nothing in the environment: the default, said as
	// one. This is the case where the region was set on the OTHER tier.
	got := bedrockRegionNote("", bedrockDefaultRegion, "")
	for _, want := range []string{"the default", "nor $AWS_REGION"} {
		if !strings.Contains(got, want) {
			t.Errorf("the default region note is missing %q: %s", want, got)
		}
	}
	// Nothing configured but the environment answered: the case where a
	// correct-looking setting on screen is not what the process is using.
	if got = bedrockRegionNote("", "eu-west-1", ""); !strings.Contains(got, "$AWS_REGION in the service environment") {
		t.Errorf("an environment region does not say so: %s", got)
	}
}

// An Endpoint wins over the region-derived host outright, and nothing on
// screen shows it: the AWS region box goes on displaying what it was set to
// while every call goes somewhere else. It is the one cause of "I set
// us-west-2 and it still goes to us-east-1" that cannot be found by looking at
// the region setting.
func TestAnEndpointSilentlyOverridesTheRegion(t *testing.T) {
	got := bedrockRegionNote("us-west-2", "us-west-2", "bedrock-runtime.us-east-1.amazonaws.com")
	if !strings.Contains(got, "an Endpoint is set") {
		t.Errorf("the note does not say what is really deciding the host: %s", got)
	}
	// It names the region the reader set, because that is the value they are
	// looking at and disbelieving.
	if !strings.Contains(got, "us-west-2") {
		t.Errorf("the note does not name the setting being overridden: %s", got)
	}
	// And it does not claim the region setting is in force.
	if strings.Contains(got, "from this tier's AWS region setting") {
		t.Errorf("the note still credits the region setting: %s", got)
	}
}

// A message and a hint join without doubling the punctuation between them.
// The first version hardcoded a period at both ends and shipped "us-east-1.."
// into a warning an operator was meant to read carefully.
func TestTheHintJoinsWithoutDoublingPunctuation(t *testing.T) {
	// AWS's IAM refusals end with no punctuation; its validation errors end
	// with a period. Both have to read correctly.
	noStop := "User is not authorized to perform: bedrock:InvokeModelWithResponseStream on resource: " +
		"arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-opus-5 because no identity-based policy allows the action"
	got := withBedrockHint("anthropic.claude-opus-5", noStop)
	if strings.Contains(got, "..") {
		t.Errorf("doubled punctuation: %s", got)
	}
	if !strings.Contains(got, "action. The resource") {
		t.Errorf("the two sentences did not join: %s", got)
	}

	withStop := "Invocation of model ID anthropic.claude-opus-5 with on-demand throughput isn’t supported."
	if got = withBedrockHint("anthropic.claude-opus-5", withStop); strings.Contains(got, "..") {
		t.Errorf("doubled punctuation on a message that punctuated itself: %s", got)
	}

	for _, c := range []struct{ in, want string }{
		{"no stop", "no stop."},
		{"has one.", "has one."},
		{"a question?", "a question?"},
		{"trailing space ", "trailing space."},
		{"", ""},
	} {
		if got := endSentence(c.in); got != c.want {
			t.Errorf("endSentence(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// An ARN is already fully qualified. An APPLICATION inference profile is named
// by ARN and its id is opaque - nothing in it says "anthropic" - so the
// contains-test would miss it and prepend, turning a valid ARN into a name
// Bedrock cannot resolve. That is the shape an account takes when somebody
// moves you off the system profiles onto one of their own.
func TestAnARNIsNeverPrefixed(t *testing.T) {
	for _, arn := range []string{
		"arn:aws:bedrock:us-west-2:123456789012:application-inference-profile/a1b2c3d4e5f6",
		"arn:aws:bedrock:us-west-2:123456789012:inference-profile/us.anthropic.claude-opus-5",
		"arn:aws:bedrock:us-west-2::foundation-model/anthropic.claude-opus-5",
	} {
		if got := bedrockModelID(arn); got != arn {
			t.Errorf("bedrockModelID(%q) = %q", arn, got)
		}
	}
	// The ordinary cases are unchanged.
	if got := bedrockModelID("claude-sonnet-5"); got != "anthropic.claude-sonnet-5" {
		t.Errorf("a bare model name lost its prefix: %q", got)
	}
	if got := bedrockModelID("us.anthropic.claude-opus-5"); got != "us.anthropic.claude-opus-5" {
		t.Errorf("a system profile id was rewritten: %q", got)
	}
}

// The same refusal means two different things, and telling somebody the wrong
// one costs more than saying nothing.
//
// AWS expands a cross-region profile and authorizes against the underlying
// model in EVERY region it can route to, so a us-east-1 foundation-model ARN
// can come back from a call that went to us-west-2 asking for a profile. The
// first version of this hint read that as a bare model id and told the
// operator to set a Model field that was already correct - sending them to the
// one place with no answer in it.
func TestAProfileRefusalIsNotAConfigError(t *testing.T) {
	const aws = "User is not authorized to perform: bedrock:InvokeModelWithResponseStream on resource: " +
		"arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-opus-5 because no identity-based policy allows the action"

	// Configured with a profile: the ARN is a member region, not the request.
	hint := bedrockHint("us.anthropic.claude-opus-5", aws)
	if strings.Contains(hint, "set Model to") {
		t.Errorf("the hint told an already-correct config to change the model: %s", hint)
	}
	for _, want := range []string{"inference profile", "member", "us-east-1", "AWS policy change"} {
		if !strings.Contains(hint, want) {
			t.Errorf("the profile hint is missing %q: %s", want, hint)
		}
	}
	// And it must not assert what the policy DOES grant. "The policy grants
	// the profile but not all of its member regions" was written from an
	// account that had that shape, but a role granted nothing fails
	// identically - as does an account whose roles are scoped to their own
	// APPLICATION inference profiles, which refuses every system profile this
	// same way (observed on a company AI permission set, where neither
	// bedrock:InvokeModel nor bedrock-mantle:CreateInference was granted on
	// anything except the account's own application profiles). Claiming a
	// partial grant sends the reader auditing member regions for an action
	// that was never there.
	if strings.Contains(hint, "policy grants the profile") {
		t.Errorf("the hint asserts a partial grant it cannot know about: %s", hint)
	}

	// Configured with a bare id: that IS the config error, and the old advice
	// is right.
	if hint = bedrockHint("anthropic.claude-opus-5", aws); !strings.Contains(hint, "set Model to") {
		t.Errorf("a genuinely bare model id lost its fix: %s", hint)
	}

	// An application profile is an ARN and counts the same way.
	arn := "arn:aws:bedrock:us-west-2:123456789012:application-inference-profile/a1b2c3"
	if hint = bedrockHint(arn, aws); strings.Contains(hint, "set Model to") {
		t.Errorf("an application profile was read as a bare model id: %s", hint)
	}

	for _, m := range []string{"us.anthropic.claude-opus-5", "eu.anthropic.claude-opus-5",
		"global.anthropic.claude-opus-5", arn,
		"arn:aws:bedrock:us-west-2:123456789012:inference-profile/us.anthropic.claude-opus-5"} {
		if !bedrockIsProfile(m) {
			t.Errorf("%q did not read as a profile", m)
		}
	}
	for _, m := range []string{"anthropic.claude-opus-5", "claude-sonnet-5",
		"arn:aws:bedrock:us-west-2::foundation-model/anthropic.claude-opus-5"} {
		if bedrockIsProfile(m) {
			t.Errorf("%q read as a profile", m)
		}
	}
}

// A pasted model id arrives with whatever came with it. Whitespace is the
// common case and is trimmed; anything else is left alone and reaches AWS,
// which answers about identifiers and authorization rather than about the
// characters in the field.
func TestAPastedModelIsTrimmedBeforeAnythingElse(t *testing.T) {
	const arn = "arn:aws:bedrock:us-west-2:123456789012:application-inference-profile/a1b2c3d4e5f6"
	for _, in := range []string{" " + arn, arn + "\n", "\t" + arn + " \r\n", "  " + arn + "  "} {
		if got := bedrockModelID(in); got != arn {
			t.Errorf("bedrockModelID(%q)\n got: %s\nwant: %s", in, got, arn)
		}
	}
	// Untrimmed, a leading space defeats BOTH tests that would recognise an
	// ARN: it does not start with "arn:", and an application profile's id
	// says nothing about anthropic. The result was "anthropic. arn:aws:..." on
	// the wire, and a 400 naming nothing a reader can act on.
	if got := bedrockModelID(" " + arn); strings.HasPrefix(got, bedrockModelPrefix) {
		t.Errorf("a padded ARN was treated as a bare model name: %s", got)
	}
	// The ids that DO take a prefix must not grow "anthropic. name" either.
	if got := bedrockModelID("  claude-sonnet-5 "); got != "anthropic.claude-sonnet-5" {
		t.Errorf("a padded model name: %q", got)
	}
	// Whitespace alone is "nothing set", not a model called " ".
	if got := bedrockModelID("   "); got != bedrockDefaultModel {
		t.Errorf("blank-but-padded did not fall back to the default: %q", got)
	}
}

// BOTH Bedrock modes, because they are different clients and the fixes had to
// reach both.
//
// The InvokeModel mode is its own client; the Messages-API mode is an
// anthropicClient carrying the Bedrock path prefix. They share the signer and
// the model-id rule, and they did NOT share the hints - so a deployment on the
// Messages API got AWS's raw sentence and no idea which setting it named.
func TestBothBedrockModesGetTheSameTreatment(t *testing.T) {
	const aws = "Invocation of model ID anthropic.claude-opus-5 with on-demand throughput isn’t supported."

	// Messages-API mode: an anthropicClient with the Bedrock prefix.
	bedrockish := &anthropicClient{model: "anthropic.claude-opus-5", pathPrefix: bedrockPathPrefix}
	got := bedrockish.apiError(400, aws)
	if !strings.Contains(got.Message, "us.anthropic.claude-opus-5") {
		t.Errorf("the Messages-API mode gets no hint: %s", got.Message)
	}
	// And it reports as Bedrock: saying "anthropic" about a call that went to
	// AWS sends the reader to the wrong settings page.
	if got.Provider != "bedrock" {
		t.Errorf("provider = %q, want bedrock", got.Provider)
	}

	// A REAL Anthropic client is untouched - no AWS hint on a call that never
	// went near AWS.
	plain := &anthropicClient{model: "claude-opus-5"}
	got = plain.apiError(400, aws)
	if got.Provider != "anthropic" {
		t.Errorf("provider = %q, want anthropic", got.Provider)
	}
	if got.Message != aws {
		t.Errorf("a direct Anthropic error was rewritten: %s", got.Message)
	}

	// The model-id rule is shared by construction: both constructors run the
	// id through bedrockModelID, so the ARN passthrough and the trim reach
	// both without either client knowing about them.
	src := readRepoSource(t, "llm_bedrock.go")
	if strings.Count(src, "bedrockModelID(model)") == 0 {
		t.Error("the Messages-API constructor stopped normalizing the model id")
	}
}

func readRepoSource(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The field refuses what AWS would only complain about later, and in terms of
// the field rather than the policy.
func TestAModelIDWithInvisibleRubbishIsRefused(t *testing.T) {
	const arn = "arn:aws:bedrock:us-west-2:123456789012:application-inference-profile/a1b2c3d4e5f6"

	// The real case: an ARN copied out of coloured terminal output, with the
	// ESC stripped somewhere and a bare "[1m" left behind. AWS answered this
	// with "Your account is not authorized to invoke this API operation",
	// which is about as misleading as an error gets - the account was fine.
	err := ValidateModelID("bedrock", arn+"[1m]")
	if err == nil {
		t.Fatal("terminal formatting was accepted")
	}
	if !strings.Contains(err.Error(), "terminal formatting") {
		t.Errorf("the refusal does not name the cause: %s", err)
	}
	// With the ESC still attached, and in the middle rather than the end.
	if ValidateModelID("bedrock", "\x1b[0;32m"+arn) == nil {
		t.Error("an ESC sequence was accepted")
	}
	if ValidateModelID("bedrock", arn+"\x1b[0m") == nil {
		t.Error("a trailing reset was accepted")
	}

	// Anything else outside the legal set is named with the character and
	// where it is, so a long ARN does not have to be eyeballed.
	err = ValidateModelID("bedrock", arn+"<")
	if err == nil {
		t.Fatal("an illegal character was accepted")
	}
	for _, want := range []string{"letters, digits", "'<'"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal is missing %q: %s", want, err)
		}
	}

	// Every shape that IS legal passes, or the guard is worse than the bug.
	for _, ok := range []string{
		arn,
		"anthropic.claude-sonnet-5",
		"us.anthropic.claude-opus-5",
		"anthropic.claude-v2:1",
		"arn:aws:bedrock:us-west-2:123456789012:inference-profile/us.anthropic.claude-opus-5",
		"  " + arn + "  ", // trimmed first, so padding is not an error
		"",                // "not set" is a valid state and not this function's business
	} {
		if err := ValidateModelID("bedrock", ok); err != nil {
			t.Errorf("ValidateModelID(%q) = %v", ok, err)
		}
	}

	// A bracket that is NOT an escape sequence is left alone: the test is for
	// "[digits m", not for the character.
	if err := ValidateModelID("ollama", "qwen3:8b[instruct]"); err != nil {
		t.Errorf("a plain bracket was read as an escape: %v", err)
	}

	// Other providers keep their own vocabularies - the charset rule is
	// Bedrock's - but no provider accepts a control character.
	if err := ValidateModelID("openai", "gpt-4o"); err != nil {
		t.Errorf("an OpenAI model was judged by Bedrock's rules: %v", err)
	}
	if ValidateModelID("ollama", "qwen3\t8b") == nil {
		t.Error("a control character was accepted for a non-Bedrock provider")
	}
}

// The signer gives what AWS's own worked examples give: a GET with no body,
// signed over host, x-amz-content-sha256 and x-amz-date, with a bare query
// name and with two query values to put in order.
func TestSignAWSV4MatchesAWSExamples(t *testing.T) {
	// The access key ID is not part of what is signed: only the secret key is.
	creds := awsCreds{AccessKey: "AKIDEXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	when := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	for u, want := range map[string]string{
		"https://examplebucket.s3.amazonaws.com/?lifecycle":           "fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543",
		"https://examplebucket.s3.amazonaws.com/?prefix=J&max-keys=2": "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7",
	} {
		req, _ := http.NewRequest("GET", u, nil)
		if err := signAWSV4(req, nil, creds, "us-east-1", "s3", when); err != nil {
			t.Fatal(err)
		}
		if a := req.Header.Get("Authorization"); !strings.HasSuffix(a, "SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature="+want) {
			t.Errorf("%s: %s", u, a)
		}
	}
}

// An aws_sigv4 credential signs what the governed dispatch sends, for the
// service and region it names, over the body as sent; its key pair does not
// come back in what the call returns.
func TestAnAWSCredentialSignsTheRequest(t *testing.T) {
	secureAPITestStore(t)
	const secretKey = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"
	var got *http.Request
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"echo":"` + secretKey + `","id":"AKIDEXAMPLE"}`))
	}))
	defer srv.Close()
	c := SecureCredential{Name: "polly", Type: SecureCredAWS, AWSService: "polly", AWSRegion: "eu-west-1", BaseURL: srv.URL}
	if err := Secure().Save(c, "AKIDEXAMPLE:"+secretKey); err != nil {
		t.Fatal(err)
	}
	out, err := Secure().DispatchToolCall(&ToolSession{Username: "root"}, "polly", srv.URL+"/v1/speech?b=2&a=1", "POST", `{"Text":"hello"}`)
	if err != nil {
		t.Fatal(err)
	}
	day := time.Now().UTC().Format("20060102")
	auth := got.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/"+day+"/eu-west-1/polly/aws4_request, SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date, Signature=") {
		t.Errorf("Authorization: %s", auth)
	}
	sum := sha256.Sum256(body)
	if got.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(sum[:]) || string(body) != `{"Text":"hello"}` {
		t.Errorf("the body hash: %s over %q", got.Header.Get("X-Amz-Content-Sha256"), body)
	}
	if strings.Contains(out, secretKey) || strings.Contains(out, "AKIDEXAMPLE") {
		t.Errorf("the key pair came back:\n%s", out)
	}
}

// The machine's identity signs only on a global credential, and is read from
// the machine at each call, never stored; a key pair is two parts.
func TestTheMachinesAWSIdentityIsTheDeployments(t *testing.T) {
	secureAPITestStore(t)
	if err := Secure().Save(SecureCredential{Name: "mine", Type: SecureCredAWS, AWSMachine: true, Owner: "alex", BaseURL: "https://polly.us-east-1.amazonaws.com"}, ""); err == nil || !strings.Contains(err.Error(), "only a global credential") {
		t.Errorf("a person's credential signed as the machine: %v", err)
	}
	if err := Secure().Save(SecureCredential{Name: "shared", Type: SecureCredAWS, AWSMachine: true, CredScope: "per_user", BaseURL: "https://polly.us-east-1.amazonaws.com"}, ""); err == nil {
		t.Error("a per-user credential signed as the machine")
	}
	if err := Secure().SaveAPIDraft(SecureCredential{Name: "drafted", Type: SecureCredAWS, AWSMachine: true, Owner: "alex", BaseURL: "https://polly.us-east-1.amazonaws.com"}); err == nil {
		t.Error("a person's draft signed as the machine")
	}
	if _, err := awsCredsOf(SecureCredential{Type: SecureCredAWS, AWSMachine: true, Owner: "alex"}, ""); err == nil {
		t.Error("a person's record that got past the saves signed as the machine")
	}
	for _, bad := range []string{"AKIDONLY", "AKID:", ":secret", "a:b:c"} {
		if err := Secure().Save(SecureCredential{Name: "pair", Type: SecureCredAWS, BaseURL: "https://polly.us-east-1.amazonaws.com"}, bad); err == nil {
			t.Errorf("key pair %q was taken", bad)
		}
	}

	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDMACHINE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "machine-secret")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	machineAWS.Lock()
	machineAWS.by = map[string]*bedrockCreds{}
	machineAWS.Unlock()
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r; w.Write([]byte("{}")) }))
	defer srv.Close()
	if err := Secure().Save(SecureCredential{Name: "box", Type: SecureCredAWS, AWSMachine: true, AWSService: "polly", AWSRegion: "us-east-1", BaseURL: srv.URL}, ""); err != nil {
		t.Fatal(err)
	}
	if sec, _ := Secure().loadSecret("box"); sec != awsMachineSecret {
		t.Errorf("stored for the machine: %q", sec)
	}
	if _, err := Secure().DispatchToolCall(&ToolSession{Username: "root"}, "box", srv.URL+"/v1/voices", "GET", ""); err != nil {
		t.Fatal(err)
	}
	if a := got.Header.Get("Authorization"); !strings.Contains(a, "Credential=AKIDMACHINE/") || !strings.Contains(a, "SignedHeaders=host;x-amz-content-sha256;x-amz-date,") {
		t.Errorf("signed as: %s", a)
	}
	// Turned to a key pair, it needs one: the placeholder is not a key.
	c, _ := Secure().Load("box")
	c.AWSMachine = false
	if err := Secure().Save(c, ""); err == nil || !strings.Contains(err.Error(), "no key pair to keep") {
		t.Errorf("off the machine with no key pair: %v", err)
	}
	if err := Secure().Save(c, "AKIDNEW:new-secret"); err != nil {
		t.Errorf("off the machine with a key pair: %v", err)
	}
}

// What an address signs for, when the credential does not say.
func TestAnAWSAddressNamesItsServiceAndRegion(t *testing.T) {
	for host, want := range map[string]string{
		"bedrock-runtime.us-west-2.amazonaws.com": "us-west-2 bedrock",
		"polly.eu-west-1.amazonaws.com":           "eu-west-1 polly",
		"bedrock-mantle.us-east-1.api.aws":        "us-east-1 bedrock-mantle",
		"polly.eu-west-1.amazonaws.com:443":       "eu-west-1 polly",
	} {
		r, s, err := awsScope(SecureCredential{Name: "x"}, host)
		if err != nil || r+" "+s != want {
			t.Errorf("%s: %q %q %v", host, r, s, err)
		}
	}
	if r, s, _ := awsScope(SecureCredential{AWSRegion: "ap-south-1"}, "bedrock-runtime.us-west-2.amazonaws.com"); r != "ap-south-1" || s != "bedrock" {
		t.Errorf("the credential's region: %q %q", r, s)
	}
	if _, _, err := awsScope(SecureCredential{Name: "x"}, "vpce-0abc.example.internal"); err == nil {
		t.Error("an address that names no service was signed for")
	}
}

// A signature covers the body, so one streamed as it is read is refused
// rather than signed as if it were empty.
func TestAStreamedBodyIsNotSigned(t *testing.T) {
	req, _ := http.NewRequest("POST", "https://polly.us-east-1.amazonaws.com/v1/speech", nil)
	req.Body = io.NopCloser(strings.NewReader("streamed"))
	if _, err := requestPayload(req); err == nil {
		t.Error("a streamed body was signed")
	}
	req, _ = http.NewRequest("POST", "https://polly.us-east-1.amazonaws.com/v1/speech", strings.NewReader("whole"))
	if b, err := requestPayload(req); err != nil || string(b) != "whole" {
		t.Errorf("a whole body: %q %v", b, err)
	}
}

// An expired SSO sign-in runs GOHORT_AWS_AUTH_REFRESH once and resolves
// again, so the call goes through instead of failing; calls waiting on that
// sign-in do not start another. A sign-in that fails is not started again
// within the cooldown, and with the variable unset, or a failure a sign-in
// does not fix, nothing runs.
func TestAnExpiredAWSSignInIsRefreshedOnce(t *testing.T) {
	expired := Error("aws configure export-credentials failed: Error loading SSO Token: Token for work has expired. For SSO, run `aws sso login --profile work`.")
	var mu sync.Mutex
	signedIn, runs := false, 0
	prevResolve, prevRun := resolveAWSCredsFn, runAWSSignIn
	t.Cleanup(func() {
		resolveAWSCredsFn, runAWSSignIn = prevResolve, prevRun
		awsSignIn.lastOK, awsSignIn.lastFail = time.Time{}, time.Time{}
	})
	resolveAWSCredsFn = func(string, bool) (awsCreds, time.Time, error) {
		mu.Lock()
		defer mu.Unlock()
		if !signedIn {
			return awsCreds{}, time.Time{}, expired
		}
		return awsCreds{AccessKey: "AK", SecretKey: "SK"}, time.Now().Add(time.Hour), nil
	}
	fail := false
	runAWSSignIn = func(_ context.Context, command string) error {
		mu.Lock()
		defer mu.Unlock()
		runs++
		if command != "aws sso login --profile work" {
			t.Errorf("ran %q", command)
		}
		if fail {
			return Error("closed the browser")
		}
		signedIn = true
		return nil
	}

	t.Setenv(AWSAuthRefreshEnv, "")
	if _, err := (&bedrockCreds{profile: "work", explicit: true}).get(); err == nil || runs != 0 {
		t.Fatalf("with nothing set: err %v, %d sign-ins", err, runs)
	}

	t.Setenv(AWSAuthRefreshEnv, "aws sso login --profile work")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c, err := (&bedrockCreds{profile: "work", explicit: true}).get(); err != nil || c.AccessKey != "AK" {
				t.Errorf("after signing in: %+v %v", c, err)
			}
		}()
	}
	wg.Wait()
	if runs != 1 {
		t.Errorf("%d sign-ins for one expiry, want 1", runs)
	}

	// A failed sign-in is not started again within the cooldown.
	signedIn, runs, fail = false, 0, true
	awsSignIn.lastOK = time.Time{}
	for i := 0; i < 3; i++ {
		if _, err := (&bedrockCreds{profile: "work", explicit: true}).get(); err == nil {
			t.Fatal("a failed sign-in gave credentials")
		}
	}
	if runs != 1 {
		t.Errorf("%d sign-ins after one failed, want 1 until the cooldown passes", runs)
	}

	// Gohort's own hint names `aws sso login`; a failure it does not fix
	// starts nothing.
	if awsSignInExpired(Error("bedrock: could not resolve AWS profile work - aws CLI not found in PATH (searched /usr/bin) For SSO, run `aws sso login --profile work`.")) {
		t.Error("a missing aws CLI read as an expired sign-in")
	}
	if !awsSignInExpired(Error("The SSO session associated with this profile has expired or is otherwise invalid.")) {
		t.Error("the CLI's expired-session message was not recognised")
	}
}

// A sign-in that fails says why in its error, from what the command printed
// last: "exit status 255" alone said nothing about what the AWS CLI refused.
func TestAFailedSignInSaysWhatTheCommandPrinted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh")
	}
	err := runAWSSignIn(context.Background(), `echo "Attempting to open your browser"; echo "The config profile (work) could not be found" >&2; exit 255`)
	if err == nil || !strings.Contains(err.Error(), "exit status 255") || !strings.Contains(err.Error(), "The config profile (work) could not be found") {
		t.Errorf("the failure: %v", err)
	}
	if err := runAWSSignIn(context.Background(), `echo ok`); err != nil {
		t.Errorf("a sign-in that worked: %v", err)
	}
}

// A Claude model's id says which model it is, and so its window: 1M from
// Opus and Sonnet 4.6, Haiku 5, and every Fable and Mythos, in any form
// Bedrock takes. A dated id is not read as a minor version, and an id that
// names nothing known stays 0, which is the 200K every Claude model has.
func TestAClaudeIDSaysItsWindow(t *testing.T) {
	for id, want := range map[string]int{
		"us.anthropic.claude-sonnet-5-5-v1:0": 1_000_000,
		"anthropic.claude-opus-4-6-v1":        1_000_000,
		"global.anthropic.claude-haiku-5-5":   1_000_000,
		"claude-fable-5-2":                    1_000_000,
		"claude-opus-6":                       1_000_000,
		"arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-sonnet-4-6":     1_000_000,
		"anthropic.claude-opus-4-5-20251101-v1:0":                                     0,
		"anthropic.claude-sonnet-4-20250514-v1:0":                                     0,
		"anthropic.claude-haiku-4-5-20251001-v1:0":                                    0,
		"anthropic.claude-3-5-sonnet-20240620-v1:0":                                   0,
		"meta.llama3-70b-instruct-v1:0":                                               0,
		"arn:aws:bedrock:us-east-1:111122223333:application-inference-profile/abc123": 0,
	} {
		if got := claudeIDWindow(id); got != want {
			t.Errorf("claudeIDWindow(%q) = %d, want %d", id, got, want)
		}
	}
}

// Every Bedrock mode plans a 1M-window model at the 400K working cap, as the
// direct API does, where it planned 200K whatever it ran. A model whose id
// says less stays at 200K, and a configured size still wins.
func TestABedrockClaudeModelGetsItsWindow(t *testing.T) {
	rt := &bedrockRuntimeClient{model: "us.anthropic.claude-sonnet-5-5-v1:0"}
	if got := rt.ContextSize(); got != cloudWorkingContextCap {
		t.Errorf("InvokeModel: %d, want %d", got, cloudWorkingContextCap)
	}
	msgs := &anthropicClient{model: "us.anthropic.claude-opus-5-5-v1:0", pathPrefix: bedrockPathPrefix, apiKey: "tok"}
	if got := msgs.ContextSize(); got != cloudWorkingContextCap {
		t.Errorf("Messages API: %d, want %d", got, cloudWorkingContextCap)
	}
	conv := &bedrockConverseClient{rt: &bedrockRuntimeClient{model: "us.anthropic.claude-haiku-5-5-v1:0"}}
	if got := conv.ContextSize(); got != cloudWorkingContextCap {
		t.Errorf("Converse: %d, want %d", got, cloudWorkingContextCap)
	}
	old := &bedrockRuntimeClient{model: "anthropic.claude-haiku-4-5-20251001-v1:0"}
	if got := old.ContextSize(); got != anthropicDefaultContextSize {
		t.Errorf("Haiku 4.5: %d, want %d", got, anthropicDefaultContextSize)
	}
	set := &bedrockRuntimeClient{model: "us.anthropic.claude-sonnet-5-5-v1:0", contextSize: 300_000}
	if got := set.ContextSize(); got != 300_000 {
		t.Errorf("configured: %d, want 300000", got)
	}
	llama := &bedrockConverseClient{rt: &bedrockRuntimeClient{model: "meta.llama3-70b-instruct-v1:0"}}
	if got := llama.ContextSize(); got != converseDefaultContextSize {
		t.Errorf("a non-Claude model: %d, want %d", got, converseDefaultContextSize)
	}
}

// handlerTransport answers every request from h, whatever its host, so a
// test can stand in for Bedrock's control plane without the network.
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, r)
	return rec.Result(), nil
}

// fakeBedrockControl serves h as Bedrock's control plane for one test.
func fakeBedrockControl(t *testing.T, h http.HandlerFunc) {
	prev := http.DefaultTransport
	http.DefaultTransport = handlerTransport{h}
	t.Cleanup(func() { http.DefaultTransport = prev })
}

const (
	testProfileARN    = "arn:aws:bedrock:us-east-1:111122223333:application-inference-profile/abc123"
	testProfileDenied = "arn:aws:bedrock:us-east-1:111122223333:application-inference-profile/def456"
)

// An application inference profile's ARN says nothing about its model, so
// Bedrock is asked which model it runs: by the profile's id, signed, once.
// Until the answer is in, and where Bedrock refuses to say, the window is the
// 200K every Claude model has.
func TestAnApplicationProfileIsAskedForItsModel(t *testing.T) {
	var mu sync.Mutex
	asked := map[string]int{}
	var auth string
	fakeBedrockControl(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked[r.Host+r.URL.Path]++
		auth = r.Header.Get("Authorization")
		mu.Unlock()
		switch r.URL.Path {
		case "/inference-profiles/abc123":
			w.Write([]byte(`{"inferenceProfileName":"log triage","models":[
				{"modelArn":"arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-sonnet-5-5-v1:0"},
				{"modelArn":"arn:aws:bedrock:us-west-2::foundation-model/anthropic.claude-sonnet-5-5-v1:0"}]}`))
		default:
			w.WriteHeader(403)
			w.Write([]byte(`{"message":"not authorized to perform: bedrock:GetInferenceProfile"}`))
		}
	})
	windowDiscovery = true
	t.Cleanup(func() {
		windowDiscovery = false
		providerWindows.Range(func(k, _ any) bool { providerWindows.Delete(k); return true })
	})

	ctl := &bedrockControl{region: "us-east-1", bearer: "tok"}
	c := &bedrockRuntimeClient{model: testProfileARN, ctl: ctl}
	if got := c.ContextSize(); got != anthropicDefaultContextSize {
		t.Errorf("before the answer: %d, want %d", got, anthropicDefaultContextSize)
	}
	waitFor(t, func() bool { return c.ContextSize() == cloudWorkingContextCap })
	c.ContextSize()
	mu.Lock()
	if n := asked["bedrock.us-east-1.amazonaws.com/inference-profiles/abc123"]; n != 1 {
		t.Errorf("asked %d times, want once: %v", n, asked)
	}
	if auth != "Bearer tok" {
		t.Errorf("auth = %q, want the bearer token", auth)
	}
	mu.Unlock()

	denied := &bedrockRuntimeClient{model: testProfileDenied, ctl: ctl}
	denied.ContextSize()
	waitFor(t, func() bool {
		v, ok := providerWindows.Load("bedrock\x00us-east-1\x00" + testProfileDenied)
		return ok && v.(windowLookup).failed
	})
	if got := denied.ContextSize(); got != anthropicDefaultContextSize {
		t.Errorf("refused: %d, want %d", got, anthropicDefaultContextSize)
	}
}

// The picker lists the account's application profiles by name, with the
// model each runs, ahead of the plain ids; a profile running a model the mode
// cannot speak is left out, as a foundation model would be.
func TestApplicationProfilesAreListedByName(t *testing.T) {
	fakeBedrockControl(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/inference-profiles" && r.URL.Query().Get("type") == "APPLICATION":
			w.Write([]byte(`{"inferenceProfileSummaries":[
				{"inferenceProfileId":"abc123","inferenceProfileArn":"` + testProfileARN + `","inferenceProfileName":"log triage","status":"ACTIVE",
				 "models":[{"modelArn":"arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-sonnet-5-5-v1:0"}]},
				{"inferenceProfileId":"zzz999","inferenceProfileArn":"arn:aws:bedrock:us-east-1:111122223333:application-inference-profile/zzz999","inferenceProfileName":"llama","status":"ACTIVE",
				 "models":[{"modelArn":"arn:aws:bedrock:us-east-1::foundation-model/meta.llama3-70b-instruct-v1:0"}]}]}`))
		case r.URL.Path == "/inference-profiles":
			w.Write([]byte(`{"inferenceProfileSummaries":[{"inferenceProfileId":"us.anthropic.claude-opus-5-5-v1:0","status":"ACTIVE"}]}`))
		case r.URL.Path == "/foundation-models":
			w.Write([]byte(`{"modelSummaries":[{"modelId":"anthropic.claude-haiku-4-5-20251001-v1:0","inferenceTypesSupported":["ON_DEMAND"]}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	got, err := ListModels(context.Background(), LLMProviderConfig{Provider: "bedrock", APIKey: "tok", Region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	want := []ModelChoice{
		{Value: testProfileARN, Label: "log triage", Help: "Application inference profile, runs anthropic.claude-sonnet-5-5-v1:0"},
		{Value: "anthropic.claude-haiku-4-5-20251001-v1:0"},
		{Value: "us.anthropic.claude-opus-5-5-v1:0"},
	}
	if len(got) != len(want) {
		t.Fatalf("choices = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("choice %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// fakeSTS stands in for STS: it hands out a session whose key names the tag
// value it was asked for, or refuses every call when refuse is set, and
// remembers what it was asked.
type fakeSTS struct {
	mu     sync.Mutex
	asked  []url.Values
	auth   []string
	refuse bool
}

func (f *fakeSTS) serve(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(b))
		f.mu.Lock()
		f.asked = append(f.asked, form)
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		refuse := f.refuse
		f.mu.Unlock()
		if refuse {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `<ErrorResponse><Error><Type>Sender</Type><Code>AccessDenied</Code>`+
				`<Message>not authorized to perform sts:TagSession</Message></Error></ErrorResponse>`)
			return
		}
		v := form.Get("Tags.member.1.Value")
		io.WriteString(w, `<AssumeRoleResponse><AssumeRoleResult><Credentials>`+
			`<AccessKeyId>ASIA-`+v+`</AccessKeyId><SecretAccessKey>s</SecretAccessKey>`+
			`<SessionToken>tok-`+v+`</SessionToken>`+
			`<Expiration>`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`</Expiration>`+
			`</Credentials></AssumeRoleResult></AssumeRoleResponse>`)
	}))
	t.Cleanup(srv.Close)
	old := stsEndpoint
	stsEndpoint = func(string) string { return srv.URL + "/" }
	t.Cleanup(func() { stsEndpoint = old })
}

func (f *fakeSTS) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.asked)
}

// fakeBedrockSigner answers every model call and records which access key
// signed it.
func fakeBedrockSigner(t *testing.T) (host string, signedBy func() []string) {
	t.Helper()
	var mu sync.Mutex
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := r.Header.Get("Authorization")
		k := ""
		if i := strings.Index(a, "Credential="); i >= 0 {
			k = strings.SplitN(a[i+len("Credential="):], "/", 2)[0]
		}
		mu.Lock()
		keys = append(keys, k)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"msg_1","model":"m","stop_reason":"end_turn",
			"content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":3,"output_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), keys...)
	}
}

func billingTestSetup(t *testing.T) {
	t.Helper()
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDBASE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "SECRETBASE")
	t.Setenv("AWS_SESSION_TOKEN", "")
	costledger.SetCostLedgerDB(&DBase{Store: kvlite.MemStore()})
	t.Cleanup(func() { costledger.SetCostLedgerDB(nil) })
	prevTell := costledger.OnUntagged
	costledger.OnUntagged = nil
	t.Cleanup(func() { costledger.OnUntagged = prevTell })
}

func forPerson(ctx context.Context, person string) context.Context {
	return costledger.WithSpender(ctx, costledger.Spender{Person: person})
}

const testBillRole = "arn:aws:iam::123456789012:role/gohort-bedrock"

// The point of billing each person separately: a model call is signed as the
// session of the person it is for, tagged with their name, and AWS bills the
// tag. Work with no person behind it carries the shared value, a person with
// a Billing tag carries that instead, and one person's burst of calls is one
// STS call, not one per call.
func TestEachPersonsModelCallsAreSignedAsTheirTaggedSession(t *testing.T) {
	billingTestSetup(t)
	sts := &fakeSTS{}
	sts.serve(t)
	host, signedBy := fakeBedrockSigner(t)

	auth := bedrockAuth{billRole: testBillRole}
	api := &apiclient.APIClient{URLScheme: "http", VerifySSL: false}
	llm, err := newBedrockRuntimeLLM(auth, "anthropic.claude-sonnet-5", "us-west-2", host, api)
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	costledger.SetBillingTag("bob", "dept-42")

	for _, ctx := range []context.Context{
		forPerson(t.Context(), "alice"),
		forPerson(t.Context(), "alice"),
		t.Context(),
		forPerson(t.Context(), "bob"),
	} {
		if _, err := llm.Chat(ctx, []Message{{Role: "user", Content: "hi"}}); err != nil {
			t.Fatalf("chat: %v", err)
		}
	}

	want := []string{"ASIA-alice", "ASIA-alice", "ASIA-shared", "ASIA-dept-42"}
	if got := signedBy(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("calls were signed by %v, want %v", got, want)
	}
	if n := sts.calls(); n != 3 {
		t.Errorf("STS was asked %d times, want 3 (alice's two calls share one session)", n)
	}
	first := sts.asked[0]
	for k, v := range map[string]string{
		"Action": "AssumeRole", "RoleArn": testBillRole, "RoleSessionName": "gohort-alice",
		"DurationSeconds": "3600", "Tags.member.1.Key": "gohort-person", "Tags.member.1.Value": "alice",
	} {
		if first.Get(k) != v {
			t.Errorf("STS was asked %s=%q, want %q", k, first.Get(k), v)
		}
	}
	if a := sts.auth[0]; !strings.Contains(a, "Credential=AKIDBASE/") || !strings.Contains(a, "/us-west-2/sts/aws4_request") {
		t.Errorf("the assume was not signed with the tier's own credentials for STS: %s", a)
	}
}

// A role that cannot be taken on never stops anyone's work: the call is signed
// with the tier's own credentials as before, counted as untagged for that
// person, and STS is not asked again on every call while it is refusing.
func TestARefusedRoleFallsBackToTheTiersOwnCredentialsAndIsCounted(t *testing.T) {
	billingTestSetup(t)
	sts := &fakeSTS{refuse: true}
	sts.serve(t)
	host, signedBy := fakeBedrockSigner(t)

	api := &apiclient.APIClient{URLScheme: "http", VerifySSL: false}
	llm, err := newBedrockRuntimeLLM(bedrockAuth{billRole: testBillRole}, "anthropic.claude-sonnet-5", "us-west-2", host, api)
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := llm.Chat(forPerson(t.Context(), "alice"), []Message{{Role: "user", Content: "hi"}}); err != nil {
			t.Fatalf("chat %d: %v (a refused role must not fail the call)", i, err)
		}
	}
	if got := signedBy(); strings.Join(got, ",") != "AKIDBASE,AKIDBASE" {
		t.Errorf("calls were signed by %v, want the tier's own key both times", got)
	}
	if n := sts.calls(); n != 1 {
		t.Errorf("STS was asked %d times, want 1 (a refusal is not retried on every call)", n)
	}
	if n := costledger.UntaggedIn(costledger.ThisMonth(), "alice"); n.Calls != 2 || !strings.Contains(n.Reason, "AccessDenied") {
		t.Errorf("alice's untagged calls = %+v, want 2 with the refusal's reason", n)
	}
}

// All three Bedrock APIs sign through the same choice: the Messages-API
// client as well as InvokeModel (and Converse, which is InvokeModel's client).
func TestTheMessagesAPIClientIsBilledByPersonToo(t *testing.T) {
	billingTestSetup(t)
	sts := &fakeSTS{}
	sts.serve(t)
	host, signedBy := fakeBedrockSigner(t)

	api := &apiclient.APIClient{URLScheme: "http", VerifySSL: false}
	llm, err := newBedrockLLM(bedrockAuth{billRole: testBillRole, billKey: "cost-centre"}, "claude-sonnet-5", "us-west-2", host, api)
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	if _, err := llm.Chat(forPerson(t.Context(), "alice"), []Message{{Role: "user", Content: "hi"}}); err != nil {
		t.Fatalf("chat: %v", err)
	}
	if got := signedBy(); len(got) != 1 || got[0] != "ASIA-alice" {
		t.Errorf("the call was signed by %v, want alice's session", got)
	}
	if k := sts.asked[0].Get("Tags.member.1.Key"); k != "cost-centre" {
		t.Errorf("tag key = %q, want the tier's", k)
	}
}

// A tier that signs with a Bedrock API key has no role session to tag, so the
// setting does nothing there rather than breaking the tier.
func TestABedrockAPIKeyIsNeverBilledByPerson(t *testing.T) {
	if b := (bedrockAuth{bearer: "bedrock-key", billRole: testBillRole}).billing(nil, "us-west-2"); b != nil {
		t.Error("a tier with a Bedrock API key was given billing by person")
	}
	if b := (bedrockAuth{}).billing(&bedrockCreds{}, "us-west-2"); b != nil {
		t.Error("billing by person was on with no role set")
	}
}

// What AWS takes in a tag value and in a session name differ; a username or
// Billing tag outside them is cleaned, not refused.
func TestTagValuesAndSessionNamesAreCleanedToWhatAWSTakes(t *testing.T) {
	for in, want := range map[string]string{
		"alice":            "alice",
		" dept 42 ":        "dept 42",
		"a.b@c:d/e=f+g-h_": "a.b@c:d/e=f+g-h_",
		"semi;colon<x>":    "semi-colon-x-",
		"Zoë":              "Zoë",
	} {
		if got := billTagValue(in); got != want {
			t.Errorf("billTagValue(%q) = %q, want %q", in, got, want)
		}
	}
	if got := billTagValue(strings.Repeat("x", 300)); len(got) != 256 {
		t.Errorf("a long value kept %d characters, want 256", len(got))
	}
	for in, want := range map[string]string{
		"alice":   "gohort-alice",
		"dept 42": "gohort-dept-42",
		"Zoë":     "gohort-Zo-",
	} {
		if got := billSessionName(in); got != want {
			t.Errorf("billSessionName(%q) = %q, want %q", in, got, want)
		}
	}
	if got := billSessionName(strings.Repeat("x", 100)); len(got) != 64 {
		t.Errorf("a long session name kept %d characters, want 64", len(got))
	}
}

// The tier's Test takes on the role as the person testing and says what
// their calls are tagged with, or why they would go out untagged; a tier not
// billing by person says nothing about it.
func TestTheBillingCheckSaysWhatTheTestersCallsAreTaggedWith(t *testing.T) {
	billingTestSetup(t)
	sts := &fakeSTS{}
	sts.serve(t)
	cfg := LLMProviderConfig{Provider: "bedrock", Region: "us-west-2", BillRole: testBillRole}

	if got, err := cfg.BillingCheck(t.Context(), "alice"); err != nil || got != "alice's calls are tagged gohort-person=alice" {
		t.Errorf("the check said %q, %v", got, err)
	}
	if sts.calls() != 1 || sts.asked[0].Get("RoleSessionName") != "gohort-alice" {
		t.Errorf("STS was asked %v", sts.asked)
	}
	sts.refuse = true
	if _, err := cfg.BillingCheck(t.Context(), "alice"); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Errorf("a refused role: %v", err)
	}
	if got, err := (LLMProviderConfig{Provider: "bedrock"}).BillingCheck(t.Context(), "alice"); got != "" || err != nil {
		t.Errorf("no role set, yet the check said %q, %v", got, err)
	}
	keyed := LLMProviderConfig{Provider: "bedrock", APIKey: "bedrock-api-key", BillRole: testBillRole}
	if _, err := keyed.BillingCheck(t.Context(), "alice"); err == nil || !strings.Contains(err.Error(), "Bedrock API key") {
		t.Errorf("a tier with a Bedrock API key: %v", err)
	}
}
