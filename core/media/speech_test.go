package media

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A bare mp3 frame header: what a speech server sends for response_format mp3
// when it writes no ID3 tag.
var fakeMP3 = append([]byte{0xFF, 0xFB, 0x90, 0x64}, make([]byte, 64)...)

// Speak asks an OpenAI-compatible server for mp3 with the configured model,
// voice and key, and hands back the clip.
func TestSpeakSendsTheRequestAndReturnsTheClip(t *testing.T) {
	var got map[string]string
	var auth, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write(fakeMP3)
	}))
	defer srv.Close()

	cfg := SpeechConfig{Provider: "peer:den", Endpoint: srv.URL + "/v1/", Model: "kokoro", Voice: "af_heart", APIKey: "k1", Enabled: true}
	audio, ext, err := SpeakWith(context.Background(), cfg, "  Hello there.  ")
	if err != nil {
		t.Fatalf("speak: %v", err)
	}
	if ext != ".mp3" || len(audio) != len(fakeMP3) {
		t.Errorf("clip: ext=%q len=%d", ext, len(audio))
	}
	if path != "/v1/audio/speech" || auth != "Bearer k1" {
		t.Errorf("request: path=%q auth=%q", path, auth)
	}
	if got["input"] != "Hello there." || got["model"] != "kokoro" || got["voice"] != "af_heart" || got["response_format"] != "mp3" {
		t.Errorf("body: %v", got)
	}
}

// Blank model and voice are left out, so a server's own defaults apply rather
// than an empty name it would refuse.
func TestSpeakLeavesBlankModelAndVoiceToTheServer(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		w.Write(fakeMP3)
	}))
	defer srv.Close()
	if _, _, err := SpeakWith(context.Background(), SpeechConfig{Provider: "peer:den", Endpoint: srv.URL, Enabled: true}, "hi"); err != nil {
		t.Fatalf("speak: %v", err)
	}
	if _, ok := got["model"]; ok {
		t.Errorf("model sent blank: %v", got)
	}
	if _, ok := got["voice"]; ok {
		t.Errorf("voice sent blank: %v", got)
	}
}

// Every way of getting no clip is an error that says which, never a "clip" of
// an error page.
func TestSpeakRefusesWhatIsNotAClip(t *testing.T) {
	status, body := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	defer srv.Close()
	on := SpeechConfig{Provider: "peer:den", Endpoint: srv.URL, Enabled: true}

	cases := []struct {
		name   string
		cfg    SpeechConfig
		text   string
		status int
		body   string
		want   string
	}{
		{"disabled", SpeechConfig{Provider: "peer:den", Endpoint: srv.URL}, "hi", 200, "", "disabled"},
		{"no connector or peer", SpeechConfig{Enabled: true, Endpoint: srv.URL}, "hi", 200, "", "not set to a connector or a peer"},
		{"local", SpeechConfig{Enabled: true, Provider: "local", Endpoint: srv.URL}, "hi", 200, "", "not set to a connector or a peer"},
		{"a peer with no endpoint", SpeechConfig{Enabled: true, Provider: "peer:den"}, "hi", 200, "", "not configured"},
		{"no text", on, "   ", 200, "", "no text"},
		{"server error", on, "hi", 500, `{"error":"voice not found"}`, "HTTP 500: {\"error\":\"voice not found\"}"},
		{"a 200 with no audio", on, "hi", 200, `{"detail":"model loading"}`, "without audio"},
	}
	for _, c := range cases {
		status, body = c.status, c.body
		audio, _, err := SpeakWith(context.Background(), c.cfg, c.text)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err=%v, want it to mention %q", c.name, err, c.want)
		}
		if audio != nil {
			t.Errorf("%s: returned %d bytes of audio with an error", c.name, len(audio))
		}
	}
}

func TestSpeechExt(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		ext  string
		ok   bool
	}{
		{"id3 mp3", []byte("ID3\x04\x00\x00\x00\x00\x00\x00rest"), ".mp3", true},
		{"bare mp3", fakeMP3, ".mp3", true},
		{"wav", append([]byte("RIFF\x24\x00\x00\x00WAVEfmt "), make([]byte, 32)...), ".wav", true},
		{"ogg", append([]byte("OggS\x00"), make([]byte, 32)...), ".ogg", true},
		{"json", []byte(`{"error":"x"}`), "", false},
		{"html", []byte("<html><body>502</body></html>"), "", false},
		{"empty", nil, "", false},
	}
	for _, c := range cases {
		if ext, ok := speechExt(c.in); ext != c.ext || ok != c.ok {
			t.Errorf("%s: speechExt = %q,%v want %q,%v", c.name, ext, ok, c.ext, c.ok)
		}
	}
}

// SpeakIn speaks in the voice it is given, and in the configured one when
// given none.
func TestSpeakInAVoice(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body["voice"])
		w.Write(fakeMP3)
	}))
	defer srv.Close()
	prev := GetSpeechConfig()
	SetSpeechConfig(SpeechConfig{Provider: "peer:den", Endpoint: srv.URL, Voice: "af_heart", Enabled: true})
	t.Cleanup(func() { SetSpeechConfig(prev) })
	SpeakIn(context.Background(), "hi", "bm_george")
	SpeakIn(context.Background(), "hi", "  ")
	if len(got) != 2 || got[0] != "bm_george" || got[1] != "af_heart" {
		t.Errorf("voices asked for: %q", got)
	}
	if GetSpeechConfig().Voice != "af_heart" {
		t.Error("speaking in another voice must not change the configured one")
	}
}

// A peer's voice list reads a bare name or an object naming it (by id,
// voice_id or name, with a person's name for it under name), and is empty
// for a server without one.
func TestSpeechVoices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/voices" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"voices":["af_heart",{"id":"bm_george"},{"name":"am_adam"},{"voice_id":"21m00","name":"Rachel"},{"id":"am_echo","name":"am_echo"},""]}`))
	}))
	defer srv.Close()
	got := SpeechVoices(context.Background(), SpeechConfig{Provider: "peer:den", Endpoint: srv.URL + "/v1"})
	want := []Voice{{ID: "af_heart"}, {ID: "bm_george"}, {ID: "am_adam"}, {ID: "21m00", Name: "Rachel"}, {ID: "am_echo"}}
	if len(got) != len(want) {
		t.Fatalf("voices: %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("voice %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	if chips := VoiceChips(got); chips[3]["name"] != "Rachel" || chips[3]["value"] != "21m00" || chips[0]["name"] != "af_heart" {
		t.Errorf("chips: %v", chips)
	}
	if got := SpeechVoices(context.Background(), SpeechConfig{Provider: "peer:den", Endpoint: srv.URL + "/none"}); len(got) != 0 {
		t.Errorf("a server without a list: %q", got)
	}
	// Settings naming neither a connector nor a peer list nothing, and ask
	// nothing.
	if got := SpeechVoices(context.Background(), SpeechConfig{Endpoint: srv.URL + "/v1"}); len(got) != 0 {
		t.Errorf("the endpoint this instance once called itself: %+v", got)
	}
}

// Speech set to a connector speaks, and lists voices, through it.
func TestSpeechThroughAConnector(t *testing.T) {
	prevSpeak, prevVoices := SpeechService, SpeechVoicesService
	t.Cleanup(func() { SpeechService, SpeechVoicesService = prevSpeak, prevVoices })
	var asked string
	SpeechService = func(_ context.Context, connector, text, voice string) ([]byte, string, error) {
		asked = connector + "/" + text + "/" + voice
		return fakeMP3, ".mp3", nil
	}
	SpeechVoicesService = func(_ context.Context, connector string) ([]Voice, error) {
		return []Voice{{ID: connector + "-voice"}}, nil
	}
	cfg := SpeechConfig{Enabled: true, Provider: "voice", Voice: "af_heart"}
	if audio, ext, err := SpeakWith(context.Background(), cfg, " hello "); err != nil || ext != ".mp3" || len(audio) == 0 || asked != "voice/hello/af_heart" {
		t.Errorf("spoke: %v %q %q", err, ext, asked)
	}
	if v := SpeechVoices(context.Background(), cfg); len(v) != 1 || v[0].ID != "voice-voice" {
		t.Errorf("voices: %+v", v)
	}
}

// A voice the server refuses falls back rather than losing the speech: an
// agent's voice, then the configured one, then the server's own default,
// each logged. The admin's Preview (SpeakWith) does not: a voice under test
// is heard, or fails, as itself.
func TestARefusedVoiceFallsBackInsteadOfLosingTheSpeech(t *testing.T) {
	prevSvc, prevCfg := SpeechService, GetSpeechConfig()
	t.Cleanup(func() { SpeechService = prevSvc; SetSpeechConfig(prevCfg) })
	var asked []string
	offered := map[string]bool{"": true, "narrator": true}
	SpeechService = func(ctx context.Context, connector, text, voice string) ([]byte, string, error) {
		asked = append(asked, voice)
		if !offered[voice] {
			return nil, "", fmt.Errorf("unknown voice %q", voice)
		}
		return fakeMP3, ".mp3", nil
	}
	SetSpeechConfig(SpeechConfig{Enabled: true, Provider: "local-speech", Voice: "af_heart"})

	if _, _, err := SpeakIn(context.Background(), "Hi.", "bm_george"); err != nil || strings.Join(asked, ",") != "bm_george,af_heart," {
		t.Fatalf("both stale: err %v, asked %q", err, asked)
	}
	asked = nil
	SetSpeechConfig(SpeechConfig{Enabled: true, Provider: "local-speech", Voice: "narrator"})
	if _, _, err := SpeakIn(context.Background(), "Hi.", "bm_george"); err != nil || strings.Join(asked, ",") != "bm_george,narrator" {
		t.Fatalf("the agent's stale, the deployment's good: err %v, asked %q", err, asked)
	}
	asked = nil
	if _, _, err := Speak(context.Background(), "Hi."); err != nil || strings.Join(asked, ",") != "narrator" {
		t.Fatalf("a good voice is asked once: err %v, asked %q", err, asked)
	}
	asked = nil
	if _, _, err := SpeakWith(context.Background(), SpeechConfig{Enabled: true, Provider: "local-speech", Voice: "bm_george"}, "Hi."); err == nil || strings.Join(asked, ",") != "bm_george" {
		t.Fatalf("Preview fell back: err %v, asked %q", err, asked)
	}
	// The connector's own default refused too (a Kokoro default left on a
	// Qwen3-TTS server): the last try is the first voice the server names,
	// never a request with no voice, which can stop such a server.
	prevVoices := SpeechVoicesService
	t.Cleanup(func() { SpeechVoicesService = prevVoices })
	SpeechVoicesService = func(ctx context.Context, connector string) ([]Voice, error) {
		return []Voice{{ID: "narrator"}, {ID: "storyteller"}}, nil
	}
	delete(offered, "")
	asked = nil
	SetSpeechConfig(SpeechConfig{Enabled: true, Provider: "local-speech", Voice: "af_heart"})
	if _, _, err := SpeakIn(context.Background(), "Hi.", "bm_george"); err != nil || strings.Join(asked, ",") != "bm_george,af_heart,,narrator" {
		t.Fatalf("the server's first voice is the last resort: err %v, asked %q", err, asked)
	}
	offered["narrator"] = false
	asked = nil
	if _, _, err := SpeakIn(context.Background(), "Hi.", "bm_george"); err == nil || strings.Join(asked, ",") != "bm_george,af_heart,,narrator" {
		t.Fatalf("one listed voice is tried, not each in turn: err %v, asked %q", err, asked)
	}
	asked = nil
	SetSpeechConfig(SpeechConfig{Enabled: false, Provider: "local-speech"})
	if _, _, err := SpeakIn(context.Background(), "Hi.", "bm_george"); err == nil || len(asked) != 0 {
		t.Fatalf("speech off should not try voice after voice: err %v, asked %q", err, asked)
	}
}

// Kokoro pauses at a full stop inside a line barely longer than at a comma,
// and well at a line break, so each sentence goes to the server on a line of
// its own; an initial, a title or a number's dot is not a sentence's end.
func TestSpeechLinesPutEachSentenceOnItsOwnLine(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"sentences", "The vote is Tuesday. Democrats hold 52 seats! Is that enough? Yes.", "The vote is Tuesday.\nDemocrats hold 52 seats!\nIs that enough?\nYes."},
		{"a number starts one", "It passed. 52 voted for it.", "It passed.\n52 voted for it."},
		{"a quote closes one", "He said \"go.\" Then he left.", "He said \"go.\"\nThen he left."},
		{"lowercase runs on", "Wait... what happened.", "Wait... what happened."},
		{"initials", "The U.S. Senate met. J. Smith spoke.", "The U.S. Senate met.\nJ. Smith spoke."},
		{"a title", "Ask Mr. Lee. He knows.", "Ask Mr. Lee.\nHe knows."},
		{"I ends one", "So did I. Then we left.", "So did I.\nThen we left."},
		{"a number's dots", "Version 0.9.282. It shipped.", "Version 0.9.282.\nIt shipped."},
		{"lines kept", "One.\nTwo.", "One.\nTwo."},
	}
	for _, c := range cases {
		if got := speechLines(c.in); got != c.want {
			t.Errorf("%s:\n  speechLines(%q)\n  = %q\n want %q", c.name, c.in, got, c.want)
		}
	}
	if got := SpeechVoiceParts("af_bella,af_bella, af_sky"); strings.Join(got, "|") != "af_bella|af_bella|af_sky" {
		t.Errorf("a comma mix: %q", got)
	}
	if got := SpeechVoiceParts("af_bella(2)+af_sky(1)"); strings.Join(got, "|") != "af_bella|af_sky" {
		t.Errorf("a weighted plus mix: %q", got)
	}
}

// A mix of voices is said in whichever form the server reads. The server on
// the kokoro library takes af_bella,af_sky and refuses af_bella+af_sky;
// Kokoro-FastAPI the other way round. A refused mix is tried once in the
// other form, weights carried over, in a preview too; a single voice is not
// retried.
func TestAVoiceMixIsSaidTheWayTheServerReadsIt(t *testing.T) {
	prevSvc := SpeechService
	t.Cleanup(func() { SpeechService = prevSvc })
	var asked []string
	takes := ","
	SpeechService = func(ctx context.Context, connector, text, voice string) ([]byte, string, error) {
		asked = append(asked, voice)
		if strings.Contains(voice, "+") && takes == "," || strings.Contains(voice, ",") && takes == "+" || voice == "af_nope" {
			return nil, "", fmt.Errorf("HTTP 400: unknown voice %q", voice)
		}
		return fakeMP3, ".mp3", nil
	}
	cfg := func(v string) SpeechConfig { return SpeechConfig{Enabled: true, Provider: "local-speech", Voice: v} }
	for _, tc := range []struct{ takes, voice, want string }{
		{",", "af_bella+af_sky", "af_bella+af_sky|af_bella,af_sky"},
		{",", "af_bella(2)+af_sky(1)", "af_bella(2)+af_sky(1)|af_bella,af_bella,af_sky"},
		{",", "af_bella,af_sky", "af_bella,af_sky"},
		{"+", "af_bella,af_sky", "af_bella,af_sky|af_bella+af_sky"},
		{"+", "af_bella,af_bella,af_sky", "af_bella,af_bella,af_sky|af_bella(2)+af_sky(1)"},
		{",", "af_nope", "af_nope"},
	} {
		takes, asked = tc.takes, nil
		_, _, err := SpeakWith(context.Background(), cfg(tc.voice), "Hi.")
		if got := strings.Join(asked, "|"); got != tc.want {
			t.Errorf("%q on a server taking %q: asked %q, want %q", tc.voice, tc.takes, got, tc.want)
		}
		if (err != nil) != (tc.voice == "af_nope") {
			t.Errorf("%q: %v", tc.voice, err)
		}
	}
	for _, v := range []string{"af_heart", "af_bella+", "af_bella(0)+af_sky", "af_bella,af_bella"} {
		if alt, ok := otherVoiceMix(v); ok {
			t.Errorf("%q has no other form, got %q", v, alt)
		}
	}
}

// stallErr is a timeout as net/http reports one.
type stallErr struct{}

func (stallErr) Error() string   { return "net/http: timeout awaiting response headers" }
func (stallErr) Timeout() bool   { return true }
func (stallErr) Temporary() bool { return true }

// A server that does not answer has said nothing about the voice: it is
// asked again in the same voice, with the full wait, and never in another
// voice. A 5xx is asked again too, but a 5xx twice still falls back: some
// servers answer an unknown voice with a 500. Kokoro left a one-second piece unanswered for 15 seconds, the
// timeout was taken for a refused voice, and the reply was spoken in the
// deployment's voice in place of the agent's.
func TestASilentServerIsAskedAgainInTheSameVoice(t *testing.T) {
	prevSvc, prevCfg := SpeechService, GetSpeechConfig()
	t.Cleanup(func() { SpeechService = prevSvc; SetSpeechConfig(prevCfg) })
	SetSpeechConfig(SpeechConfig{Enabled: true, Provider: "local-speech", Voice: "af_nova"})
	for name, fail := range map[string]error{
		"a timeout": fmt.Errorf("speak: %w", stallErr{}),
		"a 5xx":     fmt.Errorf("local-speech: the provider answered HTTP 503: busy"),
		"a drop":    fmt.Errorf("speak: Post \"http://speech/v1/audio/speech\": EOF"),
	} {
		var asked []string
		var waits []time.Duration
		calls, always := 0, false
		SpeechService = func(ctx context.Context, connector, text, voice string) ([]byte, string, error) {
			calls++
			asked = append(asked, voice)
			d, _ := FirstByteWait(ctx)
			waits = append(waits, d)
			if calls == 1 || always {
				return nil, "", fail
			}
			return fakeMP3, ".mp3", nil
		}
		if _, _, err := SpeakIn(context.Background(), "Hi.", "am_puck,am_onyx"); err != nil || strings.Join(asked, "|") != "am_puck,am_onyx|am_puck,am_onyx" {
			t.Errorf("%s: err %v, asked %q", name, err, asked)
		}
		if len(waits) == 2 && waits[1] != speechFullWait {
			t.Errorf("%s: the retry waited %v for the first byte, not the full %v", name, waits[1], speechFullWait)
		}
		asked, always = nil, true
		_, _, err := SpeakIn(context.Background(), "Hi.", "am_puck,am_onyx")
		got := strings.Join(asked, "|")
		if name == "a 5xx" {
			// Failing twice falls back, as any refusal does.
			if !strings.HasPrefix(got, "am_puck,am_onyx|am_puck,am_onyx|") || !strings.Contains(got, "af_nova") {
				t.Errorf("a 5xx twice should fall back to another voice: asked %q", got)
			}
			continue
		}
		// Silent twice: the speech fails, in no other voice.
		if err == nil || got != "am_puck,am_onyx|am_puck,am_onyx" {
			t.Errorf("%s twice: err %v, asked %q", name, err, got)
		}
	}
}

// The first wait is learned from the server's recent answers: three times
// the slowest, between 4 and 15 seconds, and 15 until it has answered.
func TestTheFirstWaitIsLearnedFromTheServer(t *testing.T) {
	p := "test-speech-wait"
	if d := firstByteWait(p); d != speechWaitCeiling {
		t.Errorf("before any answer: %v", d)
	}
	noteSpeechTime(p, 300*time.Millisecond)
	if d := firstByteWait(p); d != speechWaitFloor {
		t.Errorf("after a 300ms answer: %v, want the floor", d)
	}
	noteSpeechTime(p, 2*time.Second)
	if d := firstByteWait(p); d != 6*time.Second {
		t.Errorf("after a 2s answer: %v, want 6s", d)
	}
	noteSpeechTime(p, 9*time.Second)
	if d := firstByteWait(p); d != speechWaitCeiling {
		t.Errorf("after a 9s answer: %v, want the ceiling", d)
	}
	for i := 0; i < speechWaitKept; i++ {
		noteSpeechTime(p, time.Second)
	}
	if d := firstByteWait(p); d != speechWaitFloor {
		t.Errorf("once the slow answer has aged out: %v", d)
	}
}
