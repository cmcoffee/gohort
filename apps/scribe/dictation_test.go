package scribe

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core/agenthost"
	"github.com/cmcoffee/gohort/core/media"
)

// authorHost answers only the Guide Author lookup, with the person's copy.
type authorHost struct{ agenthost.Host }

func (authorHost) LookupAppAgent(owner, agentID string) (agenthost.Agent, bool) {
	if agentID != guideAgentID || owner == "" {
		return agenthost.Agent{}, false
	}
	return agenthost.Agent{ID: agentID, Name: "Quill"}, true
}

// withVoice turns transcription and speech on for one test.
func withVoice(t *testing.T) {
	t.Helper()
	stt, tts := media.GetTranscribeConfig(), media.GetSpeechConfig()
	media.SetTranscribeConfig(media.TranscribeConfig{Endpoint: "http://stt.invalid", Enabled: true})
	media.SetSpeechConfig(media.SpeechConfig{Endpoint: "http://tts.invalid", Enabled: true})
	t.Cleanup(func() { media.SetTranscribeConfig(stt); media.SetSpeechConfig(tts) })
}

// Scribe's chat has the mic, and reads replies to a dictated message aloud,
// as the main chat does; a deployment without transcription shows no mic.
func TestScribesChatTakesDictation(t *testing.T) {
	withVoice(t)
	w := httptest.NewRecorder()
	(&Scribe{}).servePage(w, httptest.NewRequest("GET", "/", nil))
	page := w.Body.String()
	for _, want := range []string{"title: 'Dictate'", "window.gohortReadAloud = press;", "window.GOHORT_TRANSCRIBE_ENABLED = true;"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page has no %s", want)
		}
	}
	media.SetTranscribeConfig(media.TranscribeConfig{})
	w = httptest.NewRecorder()
	(&Scribe{}).servePage(w, httptest.NewRequest("GET", "/", nil))
	if strings.Contains(w.Body.String(), "title: 'Dictate'") {
		t.Error("the mic shows with transcription off")
	}
}

// The names hint is the person's Guide Author's name, on Scribe's own page
// only.
func TestScribesNamesHintIsForItsOwnPage(t *testing.T) {
	prev := agenthost.Get()
	agenthost.Register(authorHost{})
	t.Cleanup(func() { agenthost.Register(prev) })
	if got := strings.Join((&Scribe{}).dictationNames(media.DictationPage{User: "alice", Path: "/scribe/"}), ","); got != "Quill" {
		t.Errorf("Scribe's page: %q, want the author's name", got)
	}
	if got := (&Scribe{}).dictationNames(media.DictationPage{User: "alice", Path: "/orchestrate/"}); got != nil {
		t.Errorf("another page got Scribe's names: %q", got)
	}
	for path, want := range map[string]bool{"/scribe": true, "/scribe/": true, "/scribe/guide/1": true, "/scribes/": false, "/orchestrate/": false, "": false} {
		if onPage("/scribe", path) != want {
			t.Errorf("onPage(%q) = %v, want %v", path, !want, want)
		}
	}
}
