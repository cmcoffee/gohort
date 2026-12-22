package orchestrate

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/outbound"
)

// A turn outlives its request, but not what the app named as private to it:
// every web search the turn makes is checked against those names.
func TestADetachedTurnKeepsItsPrivateTerms(t *testing.T) {
	r := httptest.NewRequest("POST", "/api/send", nil)
	r = r.WithContext(outbound.WithPrivateTerms(r.Context(), "Kestrel Control"))
	sr := &sendRun{r: r}
	sr.detachContext()
	defer sr.cancel()
	if got := outbound.PrivateTerms(sr.ctx); len(got) != 1 || got[0] != "Kestrel Control" {
		t.Fatalf("the turn's terms = %q, want the request's", got)
	}
}

// A web chat its person sent and picks up twenty minutes on is still warm
// (the Auto prompt cache keeps a person's conversation an hour), so it goes
// whole; the same history sent by nobody signed in is cold and folded.
func TestAPersonsChatPickedUpAfterAPauseGoesWhole(t *testing.T) {
	T, udb, user := newTestOrchestrate(t)
	SetTunablesDB(nil)
	now := time.Now()
	msgs := msgsOf(60000, 60000)
	msgs = append(msgs, ChatMessage{Role: "assistant", Content: "a reply", Created: now.Add(-20 * time.Minute)}, ChatMessage{Role: "user", Content: "back again"})
	sr := func(r *http.Request) *sendRun {
		return &sendRun{T: T, r: r, udb: udb, user: user, sess: ChatSession{Messages: msgs}}
	}
	if sr(asUser(httptest.NewRequest("POST", "/api/send", nil), user)).pickedUpCold(200_000) {
		t.Error("the person's own chat twenty minutes on was taken as cold")
	}
	if !sr(httptest.NewRequest("POST", "/api/send", nil)).pickedUpCold(200_000) {
		t.Error("a send nobody signed in made, twenty minutes on, was taken as warm")
	}
}
