package anvil

import (
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/media"
)

// Anvil's chat has the mic, for describing a change out loud, but does not
// read replies aloud: an answer about code is mostly code.
func TestAnvilsChatTakesDictationWithoutReadingAloud(t *testing.T) {
	stt, tts := media.GetTranscribeConfig(), media.GetSpeechConfig()
	t.Cleanup(func() { media.SetTranscribeConfig(stt); media.SetSpeechConfig(tts) })
	media.SetTranscribeConfig(media.TranscribeConfig{Endpoint: "http://stt.invalid", Enabled: true})
	media.SetSpeechConfig(media.SpeechConfig{Endpoint: "http://tts.invalid", Enabled: true})
	T := evalApp(t)
	udb := UserDB(T.DB, "root")
	T.saveProject(udb, Project{ID: "p1", Name: "demo", Owner: "root"})
	w := httptest.NewRecorder()
	T.serveWorkspace(w, httptest.NewRequest("GET", "/anvil/?project=p1", nil), udb, "root", true, "p1")
	page := w.Body.String()
	if !strings.Contains(page, "title: 'Dictate'") {
		t.Errorf("the workspace (%d) has no mic", w.Code)
	}
	if strings.Contains(page, "window.gohortReadAloud = press;") {
		t.Error("the workspace reads replies aloud")
	}
}
