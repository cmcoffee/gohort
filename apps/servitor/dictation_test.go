package servitor

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/snugforge/kvlite"
)

// Servitor's chat has the mic, and reads replies to a dictated message
// aloud, as the main chat does; a deployment without transcription shows no
// mic.
func TestServitorsChatTakesDictation(t *testing.T) {
	stt, tts := media.GetTranscribeConfig(), media.GetSpeechConfig()
	t.Cleanup(func() { media.SetTranscribeConfig(stt); media.SetSpeechConfig(tts) })
	adb := &DBase{Store: kvlite.MemStore()}
	adb.Set(AuthTable, "user:alice", AuthUser{Username: "alice"})
	prev := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prev })
	render := func() string {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(adb, "alice")})
		w := httptest.NewRecorder()
		T := &Servitor{}
		T.DB = &DBase{Store: kvlite.MemStore()}
		T.handleChatPage(w, r)
		return w.Body.String()
	}
	media.SetTranscribeConfig(media.TranscribeConfig{Endpoint: "http://stt.invalid", Enabled: true})
	media.SetSpeechConfig(media.SpeechConfig{Endpoint: "http://tts.invalid", Enabled: true})
	page := render()
	for _, want := range []string{"title: 'Dictate'", "window.gohortReadAloud = press;"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page has no %s", want)
		}
	}
	media.SetTranscribeConfig(media.TranscribeConfig{})
	if strings.Contains(render(), "title: 'Dictate'") {
		t.Error("the mic shows with transcription off")
	}
}

// The transcriber hears Servitor's name and the picked system's, and only a
// system the speaker may use: someone else's unshared system is not named.
// Another page gets nothing.
func TestServitorsNamesHintNamesThePickedSystem(t *testing.T) {
	T := &Servitor{}
	T.DB = &DBase{Store: kvlite.MemStore()}
	UserDB(T.DB, "alice").Set(applianceTable, "a1", Appliance{ID: "a1", Name: "edge-router"})
	UserDB(T.DB, "bob").Set(applianceTable, "b1", Appliance{ID: "b1", Name: "bobs-box"})
	page := func(user, id string) []string {
		return T.dictationNames(media.DictationPage{User: user, Path: "/servitor/", Fields: map[string]string{"appliance_id": id}})
	}
	if got := strings.Join(page("alice", "a1"), ","); got != "Servitor,edge-router" {
		t.Errorf("the picked system: %q", got)
	}
	UserDB(T.DB, "carol").Set(applianceTable, "c1", Appliance{ID: "c1", Name: "lab-nas"})
	T.setApplianceShared("c1", "carol", true)
	if got := strings.Join(page("alice", "c1"), ","); got != "Servitor,lab-nas" {
		t.Errorf("a system shared with the speaker: %q", got)
	}
	if got := strings.Join(page("alice", "b1"), ","); got != "Servitor" {
		t.Errorf("an unshared system of someone else's was named: %q", got)
	}
	if got := strings.Join(page("alice", ""), ","); got != "Servitor" {
		t.Errorf("no system picked: %q", got)
	}
	if got := T.dictationNames(media.DictationPage{User: "alice", Path: "/scribe/", Fields: map[string]string{"appliance_id": "a1"}}); got != nil {
		t.Errorf("another page got Servitor's names: %q", got)
	}
}
