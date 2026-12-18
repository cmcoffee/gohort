package orchestrate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/sandbox"
	"github.com/cmcoffee/snugforge/kvlite"
)

// An uploaded picture used to reach the LLM as vision content and nothing else:
// the model could see it but had no id for it. Asked to blend that photo with
// one it had generated, the only handle it held was the generated image#1 — so
// it passed that, got a picture back, and reported success while the user's
// upload was never involved.

func TestUploadedImagesAreNameable(t *testing.T) {
	one := uploadedImageHandles(1)
	if !strings.Contains(one, "media#1") {
		t.Errorf("a single upload must be addressable:\n%s", one)
	}
	two := uploadedImageHandles(2)
	if !strings.Contains(two, "media#1") || !strings.Contains(two, "media#2") {
		t.Errorf("both uploads must be addressable:\n%s", two)
	}
	// Order is the user's, not ours — media#1 is the first one they attached.
	if !strings.Contains(two, "order they were sent") {
		t.Errorf("ordering must be stated, it decides subject vs background:\n%s", two)
	}
	if uploadedImageHandles(0) != "" {
		t.Error("no attachments must add no note")
	}
}

func TestUploadNoteForbidsTheSubstitution(t *testing.T) {
	// The actual failure: it reached for a picture it had made instead.
	note := uploadedImageHandles(1)
	for _, want := range []string{"do NOT invent a filename", "do NOT substitute a picture you made earlier"} {
		if !strings.Contains(note, want) {
			t.Errorf("note missing %q:\n%s", want, note)
		}
	}
}

func TestUploadNoteIsNotTheChannelManifest(t *testing.T) {
	// The channel manifest tells the model NOT to send a photo back, because in
	// a group thread everyone already received it. Here that would suppress the
	// delivery the user is asking for.
	note := uploadedImageHandles(1)
	if strings.Contains(note, "do NOT send one back") || strings.Contains(note, "already received") {
		t.Errorf("channel-thread advice must not leak into the web surface:\n%s", note)
	}
}

// The fallback hands the loop the tool's whole def, so a confirm tool called
// by name is confirmed (TestAToolCalledByNameIsConfirmedAndJudged in core).
// It used to hand back the handler alone.
func TestALazyToolCalledByNameKeepsItsConfirm(t *testing.T) {
	turn := &chatTurn{
		lazyCustomToolDefs: map[string]AgentToolDef{"pay": {Tool: Tool{Name: "pay"}, NeedsConfirm: true,
			Handler: func(context.Context, map[string]any) (string, error) { return "", nil }}},
		loadedCustomTools:       map[string]bool{},
		deferredAuthoringDefs:   map[string]AgentToolDef{},
		deferredAuthoringLoaded: map[string]bool{},
	}
	td, ok := turn.lazyToolDef("pay")
	if !ok || !td.NeedsConfirm || td.Handler == nil {
		t.Errorf("the fallback lost what the loop decides from: ok=%v %+v", ok, td)
	}
	if !turn.loadedCustomTools["pay"] {
		t.Error("the tool was not marked loaded for the next round")
	}
}

// A turn someone is watching shows the Connect card for a write that waits for
// their own account on a lent key, pointing at Connected accounts.
func TestTheTurnShowsTheCardForALentKey(t *testing.T) {
	buf := &syncBuf{}
	turn := &chatTurn{user: "bob", sse: &sseWriter{live: buf}}
	sess := &ToolSession{Username: "bob"}
	turn.wireLiveCallbacks(sess)
	if sess.CredentialConnectPrompt == nil {
		t.Fatal("a watched turn has no card for a lent key")
	}
	sess.CredentialConnectPrompt("alice", "jira")
	out := buf.String()
	for _, want := range []string{`"type":"connect_required"`, "Connect your own jira account", "alice lent you jira for reads", "/extensions#connected-accounts", "Open Connected accounts"} {
		if !strings.Contains(out, want) {
			t.Errorf("the card is missing %q:\n%s", want, out)
		}
	}
}

// Only a turn its person sent from their own signed-in browser is attended,
// and only an attended admin's turn may run unconfined under the admin-only
// bypass: an admin's schedules, wakes, delegated agents and background sends
// run under the admin's name with nobody watching.
func TestOnlyAnAttendedAdminTurnIsStampedForTheSandbox(t *testing.T) {
	adb := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prev })
	AuthSetUser(adb, "boss", "pw-boss-1", true)
	AuthSetUser(adb, "peer", "pw-peer-1", false)
	send := func(cookieFor string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/send", nil)
		if cookieFor != "" {
			r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(adb, cookieFor)})
		}
		return r
	}
	for _, c := range []struct {
		name, cookie, user string
		want               bool
	}{
		{"the admin's own browser", "boss", "boss", true},
		{"the admin's own browser, the name in another case", "boss", "Boss", true},
		{"no cookie (a send gohort made, or the deployment key)", "", "boss", false},
		{"someone else's browser", "peer", "boss", false},
	} {
		if got := (&sendRun{r: send(c.cookie), user: c.user}).attended(); got != c.want {
			t.Errorf("%s: attended %v, want %v", c.name, got, c.want)
		}
	}
	// The send handler gives the turn what attended() said.
	for _, cookie := range []string{"boss", ""} {
		sr := &sendRun{T: &OrchestrateApp{}, r: send(cookie), user: "boss", udb: &DBase{Store: kvlite.MemStore()}, ctx: context.Background()}
		sr.buildTurn()
		if sr.turn == nil || sr.turn.attended != (cookie != "") {
			t.Errorf("cookie for %q: the built turn is attended=%v", cookie, sr.turn != nil && sr.turn.attended)
		}
	}
	for _, c := range []struct {
		attended bool
		want     bool
	}{{true, true}, {false, false}} {
		turn := &chatTurn{app: &OrchestrateApp{}, user: "boss", attended: c.attended, ctx: context.Background()}
		sess := turn.newToolSession()
		if sess.Attended != c.attended {
			t.Errorf("the turn's session: Attended %v, want %v", sess.Attended, c.attended)
		}
		if got := sandbox.CallerIsAdmin(sess.ContextWithSandboxCaller(context.Background())); got != c.want {
			t.Errorf("attended=%v: the session's stamp %v, want %v", c.attended, got, c.want)
		}
		if got := sandbox.CallerIsAdmin(turn.sandboxCallerCtx()); got != c.want {
			t.Errorf("attended=%v: the turn's authoring-check stamp %v, want %v", c.attended, got, c.want)
		}
	}
}
