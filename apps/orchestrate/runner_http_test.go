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

// A detached turn can be stopped two ways: Stop ends it and everything it
// started; a redirect's soft stop ends the turn itself and is registered for
// redirectTurn to find, while Stop stays as it was.
func TestADetachedTurnCanBeStoppedBetweenItsSteps(t *testing.T) {
	sr := &sendRun{r: httptest.NewRequest("POST", "/api/send", nil), user: "alice", sess: ChatSession{ID: "s9"}}
	sr.detachContext()
	defer sr.cancel()
	if sr.softStop == nil {
		t.Fatal("the turn has no soft stop")
	}
	sr.softStop()
	if sr.ctx.Err() == nil {
		t.Error("the soft stop did not end the turn")
	}

	hard := &sendRun{r: httptest.NewRequest("POST", "/api/send", nil)}
	hard.detachContext()
	hard.cancel()
	if hard.ctx.Err() == nil {
		t.Error("Stop no longer ends the turn")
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
