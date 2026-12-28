// Speech (TTS): the reverse of transcribe.go. Turns text into audio through a
// service connector (core/service, speech.synthesize) or a peer that lends
// speech: this instance has no speaker of its own, so what speaks can be
// read, tested, fixed and replaced like any other connector. A peer is
// reached here, over the OpenAI-shaped /audio/speech (and the /audio/voices
// list) its peer API serves.
//
// Disabled by default: until it is turned on and pointed at a connector or a
// peer, every call returns an error and callers send their text without a
// voice.

package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cmcoffee/snugforge/nfo"

	"github.com/cmcoffee/gohort/core/textutil"
)

// SpeechTable is the kvlite table holding the persisted speech config. Here
// rather than in core's tables.go, with the rest of speech, so core's
// namespace does not grow for a subsystem that lives in this package.
const SpeechTable = "speech_config"

// SpeechConfig is the speech settings: on or off, what speaks, and the voice
// chosen from its list (Kokoro-FastAPI's "af_heart", OpenAI's "alloy"). For
// a peer, Endpoint, Model and APIKey are filled from the peer's record and
// kept current on every read; for a service connector, Model is the one it
// declares (what a peer borrowing speech from here is told), and the rest
// is the connector's own.
type SpeechConfig struct {
	Endpoint string `json:"endpoint"` // a peer's /api/peer/v1
	Model    string `json:"model"`    // the model it speaks with, when known
	Voice    string `json:"voice"`    // blank: the connector's or server's own
	APIKey   string `json:"api_key"`  // a peer's credential
	Enabled  bool   `json:"enabled"`  // false → calls return an error and callers send text only
	// Provider is what speaks: a connection's name or
	// "peer:<name>". "local", or blank, is the endpoint this instance once
	// called itself: it no longer speaks.
	Provider string `json:"provider,omitempty"`
}

// SpeechService, when set, speaks through a service connector, for a config
// whose Provider names a connection (core/service installs it), returning
// the audio and its extension. Nil, and such a config is refused.
var SpeechService func(ctx context.Context, connector, text, voice string) ([]byte, string, error)

// SpeechVoicesService, when set, lists the voices the service connector
// named connector offers (core/service installs it): none when it declares
// no list (speech.voices).
var SpeechVoicesService func(ctx context.Context, connector string) ([]Voice, error)

// Voice is one voice a speech server offers: ID is what a request names it
// by, Name what a person reads (the ID when the server gives no other).
type Voice struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// SpeechResolver, when set, rewrites the stored config on every read, so one
// whose Provider names a peer picks up that peer's current endpoint and
// credential. core installs it; this package knows nothing about peers. Same
// seam as TranscribeResolver, and it must be as cheap.
var SpeechResolver func(SpeechConfig) SpeechConfig

// speechClient is what a speech request goes out on: the peer transport for
// a config borrowed from a peer (a credential current at send time), an
// ordinary client otherwise.
func speechClient(cfg SpeechConfig, timeout time.Duration) *http.Client {
	if HTTPClientForProvider != nil {
		if c := HTTPClientForProvider(cfg.Provider, timeout); c != nil {
			return c
		}
	}
	return &http.Client{Timeout: timeout}
}

var (
	speechCfgMu sync.RWMutex
	speechCfg   SpeechConfig
)

// SetSpeechConfig installs the process-wide speech config.
func SetSpeechConfig(cfg SpeechConfig) {
	speechCfgMu.Lock()
	speechCfg = cfg
	speechCfgMu.Unlock()
}

// GetSpeechConfig returns the current speech config, with any registered
// resolver applied.
func GetSpeechConfig() SpeechConfig {
	speechCfgMu.RLock()
	cfg := speechCfg
	speechCfgMu.RUnlock()
	// Outside the lock, as GetTranscribeConfig does: the resolver reads
	// another package's state.
	if SpeechResolver != nil {
		cfg = SpeechResolver(cfg)
	}
	return cfg
}

// LoadSpeechConfigFromDB reads the persisted speech config and installs it.
// Silent no-op when the DB handle is nil or no record exists.
func LoadSpeechConfigFromDB(db ConfigStore) {
	if db == nil {
		return
	}
	var cfg SpeechConfig
	if !db.Get(SpeechTable, "current", &cfg) {
		return
	}
	SetSpeechConfig(cfg)
}

// speechMaxBytes bounds what a speech server may send back. A few minutes of
// mp3 is a few megabytes; anything near this is a server answering with
// something other than the clip that was asked for.
const speechMaxBytes = 32 << 20

// Speak turns text into audio with the configured speech endpoint, returning
// the audio and its file extension (".mp3", ".wav", ".ogg").
//
// Returns an error when speech is disabled or unreachable; callers treat that
// as "send the text without a voice", never as a failed reply.
func Speak(ctx context.Context, text string) ([]byte, string, error) {
	return SpeakIn(ctx, text, "")
}

// SpeakIn is Speak in a given voice, for an agent with a voice of its own.
// An empty voice is the configured one.
//
// A voice the server refuses falls back rather than losing the speech: the
// agent's voice, then the configured one, then the connector's own default,
// then the first voice the server lists. A voice is a name one server offers
// and the next does not (Kokoro's af_heart means nothing to Chatterbox or
// Qwen3-TTS), so swapping the server would otherwise turn every agent with a
// voice of its own back into text with nothing said. Each fallback is
// logged, and the names no longer offered are listed for the owner to map
// (service.StaleChoices).
//
// Never a request with no voice at all: a Qwen3-TTS server sent one hung,
// dropped the connection and restarted. The last resort is a voice the
// server itself names, and a server that names none is not guessed at.
//
// The admin's Preview calls SpeakWith, and an agent's voice preview
// speakExactly, neither of which falls back: a voice under test is heard,
// or fails, as itself.
func SpeakIn(ctx context.Context, text, voice string) ([]byte, string, error) {
	cfg := GetSpeechConfig()
	wanted := firstNonBlank(voice, cfg.Voice)
	var firstErr, lastErr error
	tried := map[string]bool{}
	try := func(v string) ([]byte, string, bool) {
		if tried[v] {
			return nil, "", false
		}
		tried[v] = true
		c := cfg
		c.Voice = v
		audio, ext, err := SpeakWith(ctx, c, text)
		lastErr = err
		if err == nil {
			if firstErr != nil {
				nfo.Log("[speech] the voice %q was refused (%v): spoke in %s instead", wanted, firstErr, voiceLabel(v))
			}
			return audio, ext, true
		}
		if firstErr == nil {
			firstErr = err
		}
		return nil, "", false
	}
	// The voices named, the agent's then the configured one, and then blank:
	// the connector's own default, which it names in its request, so still
	// a voice.
	var order []string
	for _, v := range []string{voice, cfg.Voice} {
		if v = strings.TrimSpace(v); v != "" {
			order = append(order, v)
		}
	}
	for _, v := range append(order, "") {
		if audio, ext, ok := try(v); ok {
			return audio, ext, nil
		}
		// Off, unset, the caller gave up, or the server did not answer at all:
		// no other voice changes that, and one would be the wrong voice.
		if !cfg.Enabled || ctx.Err() != nil || speechUnanswered(lastErr) {
			return nil, "", firstErr
		}
	}
	for _, v := range SpeechVoices(ctx, cfg) {
		if id := strings.TrimSpace(v.ID); id != "" && !tried[id] {
			if audio, ext, ok := try(id); ok {
				return audio, ext, nil
			}
			break // one voice it names; a second refusal is not the voice
		}
	}
	return nil, "", firstErr
}

// firstNonBlank is the first of vs with something in it.
func firstNonBlank(vs ...string) string {
	for _, v := range vs {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// speakExactly is SpeakIn with no fallback, for a preview: the voice given
// (the configured one when blank), heard or failing as itself.
func speakExactly(ctx context.Context, text, voice string) ([]byte, string, error) {
	cfg := GetSpeechConfig()
	if v := strings.TrimSpace(voice); v != "" {
		cfg.Voice = v
	}
	return SpeakWith(ctx, cfg, text)
}

// voiceLabel names a voice for the log: the server's own default when blank.
func voiceLabel(v string) string {
	if v == "" {
		return "the server's default voice"
	}
	return fmt.Sprintf("the voice %q", v)
}

// SpeakWith is Speak against an explicit config, for the admin Test button,
// which tries the form as typed before it is saved.
func SpeakWith(ctx context.Context, cfg SpeechConfig, text string) ([]byte, string, error) {
	audio, ext, err := speakPatiently(ctx, cfg, text)
	// A server that did not answer has said nothing about the voice: another
	// form of it is no likelier to be answered.
	if err == nil || ctx.Err() != nil || speechUnanswered(err) {
		return audio, ext, err
	}
	// A mix of voices written the way the other kind of Kokoro server reads
	// one: the server on the kokoro library takes af_bella,af_sky and refuses
	// af_bella+af_sky, Kokoro-FastAPI the other way round. Nobody should have
	// to know which server they have, so a refused mix is tried once in the
	// other form, weights carried over.
	alt, ok := otherVoiceMix(cfg.Voice)
	if !ok {
		return nil, "", err
	}
	c := cfg
	c.Voice = alt
	if a, e, err2 := speakPatiently(ctx, c, text); err2 == nil {
		nfo.Log("[speech] the server took the voice mix %q written as %q", cfg.Voice, alt)
		return a, e, nil
	}
	return nil, "", err
}

// speechFullWait is how long a retry waits for a server's first byte: the
// ceiling the request already has, since a server asked again after a stall
// is given its time.
const speechFullWait = 2 * time.Minute

// speakPatiently is speakOnce with a short first wait and one retry in the
// same voice. The first request waits for the server's first byte only a few
// times its recent answers (firstByteWait): Kokoro left a one-second piece
// unanswered for the whole 15 seconds, then answered a fresh request at once,
// and a voice-by-voice fallback on that timeout spoke the reply in the wrong
// voice. A stall (no answer in time, a dropped connection, a 5xx) is asked
// once more in the same voice with the full wait, so a slow server still
// finishes; anything else (a refusal) is the caller's to handle.
func speakPatiently(ctx context.Context, cfg SpeechConfig, text string) ([]byte, string, error) {
	started := time.Now()
	audio, ext, err := speakOnce(WithFirstByteWait(ctx, firstByteWait(cfg.Provider)), cfg, text)
	if err == nil {
		noteSpeechTime(cfg.Provider, time.Since(started))
		return audio, ext, nil
	}
	if ctx.Err() != nil || !speechStalled(err) {
		return nil, "", err
	}
	nfo.Log("[speech] %s did not answer in %s (%v): asking again in the same voice", cfg.Provider, time.Since(started).Round(time.Second), err)
	started = time.Now()
	audio, ext, err = speakOnce(WithFirstByteWait(ctx, speechFullWait), cfg, text)
	if err == nil {
		noteSpeechTime(cfg.Provider, time.Since(started))
	}
	return audio, ext, err
}

// speechStalled reports an error worth asking again in the same voice: the
// server did not answer (speechUnanswered), or failed on its side (a 5xx).
var speech5xxRE = regexp.MustCompile(`\bHTTP 5\d\d\b`)

func speechStalled(err error) bool {
	return speechUnanswered(err) || err != nil && speech5xxRE.MatchString(err.Error())
}

// speechUnanswered reports an error that says the server did not answer at
// all: a timeout, or a dropped or refused connection. That says nothing about
// the voice, so no other voice is tried on it. A 5xx is not one: some servers
// answer an unknown voice with a 500, and another voice is how that recovers.
var speechUnansweredRE = regexp.MustCompile(`(?i)timeout|connection reset|connection refused|\bEOF\b|broken pipe`)

func speechUnanswered(err error) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded) || speechUnansweredRE.MatchString(err.Error())
}

// The first-byte wait is learned per speech server from its recent answers.
const (
	speechWaitFloor   = 4 * time.Second
	speechWaitCeiling = 15 * time.Second
	speechWaitKept    = 20
)

var speechTimes = struct {
	sync.Mutex
	by map[string][]time.Duration
}{by: map[string][]time.Duration{}}

// noteSpeechTime keeps how long provider took to answer, the last few.
func noteSpeechTime(provider string, d time.Duration) {
	speechTimes.Lock()
	defer speechTimes.Unlock()
	t := append(speechTimes.by[provider], d)
	if len(t) > speechWaitKept {
		t = t[len(t)-speechWaitKept:]
	}
	speechTimes.by[provider] = t
}

// firstByteWait is how long a first request to provider waits for its
// first byte: three times its slowest recent answer, between the floor and
// the ceiling; the ceiling (the general wait it had before) until it has
// answered.
func firstByteWait(provider string) time.Duration {
	speechTimes.Lock()
	defer speechTimes.Unlock()
	t := speechTimes.by[provider]
	if len(t) == 0 {
		return speechWaitCeiling
	}
	var slowest time.Duration
	for _, d := range t {
		slowest = max(slowest, d)
	}
	return min(max(3*slowest, speechWaitFloor), speechWaitCeiling)
}

type firstByteWaitKey struct{}

// WithFirstByteWait carries how long a speech request waits for the server's
// first byte, for the connector call to use in place of the general wait.
func WithFirstByteWait(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, firstByteWaitKey{}, d)
}

// FirstByteWait is the wait WithFirstByteWait carried, if any.
func FirstByteWait(ctx context.Context) (time.Duration, bool) {
	d, ok := ctx.Value(firstByteWaitKey{}).(time.Duration)
	return d, ok && d > 0
}

// speakOnce is one request for text spoken, in cfg's voice exactly.
func speakOnce(ctx context.Context, cfg SpeechConfig, text string) ([]byte, string, error) {
	if !cfg.Enabled {
		return nil, "", fmt.Errorf("speech disabled")
	}
	text = speechLines(text)
	if name, ok := ChosenConnection(cfg.Provider); ok {
		if SpeechService == nil {
			return nil, "", fmt.Errorf("speech is set to the service %q, and services are not available here", name)
		}
		if text = strings.TrimSpace(text); text == "" {
			return nil, "", fmt.Errorf("speech: no text to speak")
		}
		return SpeechService(ctx, name, text, cfg.Voice)
	}
	if !strings.HasPrefix(cfg.Provider, peerProviderPrefix) {
		return nil, "", fmt.Errorf("speech is not set to a connector or a peer: choose one under Admin > Services > Speech (TTS)")
	}
	return speakFromPeer(ctx, cfg, text)
}

// speakFromPeer asks a peer's /audio/speech, the OpenAI shape its peer API
// serves, for text spoken, with the peer's current credential.
func speakFromPeer(ctx context.Context, cfg SpeechConfig, text string) ([]byte, string, error) {
	if strings.TrimSpace(cfg.Endpoint) == "" {
		return nil, "", fmt.Errorf("speech endpoint not configured")
	}
	if text = strings.TrimSpace(text); text == "" {
		return nil, "", fmt.Errorf("speech: no text to speak")
	}
	req := map[string]string{"input": text, "response_format": "mp3"}
	if cfg.Model != "" {
		req["model"] = cfg.Model
	}
	if cfg.Voice != "" {
		req["voice"] = cfg.Voice
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, "", err
	}
	url := strings.TrimRight(cfg.Endpoint, "/") + "/audio/speech"
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(payload))
	if err != nil {
		return nil, "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	started := time.Now()
	// 2 minutes is the ceiling for a caller with no deadline of its own; a
	// long reply on a CPU-only server takes a while, and the request is
	// context-aware, so a caller's shorter budget wins.
	resp, err := speechClient(cfg, 2*time.Minute).Do(httpReq)
	if err != nil {
		return nil, "", fmt.Errorf("speech request failed (%s): %w", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, speechMaxBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("speech: reading the audio: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("speech: HTTP %d: %s", resp.StatusCode, clipSpeechError(body))
	}
	if len(body) > speechMaxBytes {
		return nil, "", fmt.Errorf("speech: the server sent more than %d MB", speechMaxBytes>>20)
	}
	ext, ok := speechExt(body)
	if !ok {
		// A 200 whose body is an error page or a JSON complaint. Played back,
		// it would be a voice note of silence; reported, it says what is wrong.
		return nil, "", fmt.Errorf("speech: the server answered without audio: %s", clipSpeechError(body))
	}
	nfo.Debug("[speech] %d chars -> %d bytes %s in %s", len(text), len(body), ext, time.Since(started).Round(time.Millisecond))
	return body, ext, nil
}

// speechExt names the audio a speech server sent back, and says whether it is
// audio at all. mp3 is what was asked for, and a bare mp3 stream (no ID3 tag)
// sniffs as octet-stream, so that is taken as mp3; text and JSON are not.
func speechExt(b []byte) (string, bool) {
	if len(b) == 0 {
		return "", false
	}
	ct := http.DetectContentType(b)
	switch {
	case ct == "audio/wave":
		return ".wav", true
	case ct == "application/ogg":
		return ".ogg", true
	case ct == "audio/mpeg", ct == "application/octet-stream":
		return ".mp3", true
	case strings.HasPrefix(ct, "audio/"):
		return ".mp3", true
	}
	return "", false
}

// clipSpeechError keeps a server's complaint short enough to be an error.
func clipSpeechError(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = textutil.HeadBytes(s, 300) + "..."
	}
	return s
}

// SpeechMIME is the media type a browser plays a clip of this extension as.
func SpeechMIME(ext string) string {
	switch ext {
	case ".wav":
		return "audio/wav"
	case ".ogg":
		return "audio/ogg"
	}
	return "audio/mpeg"
}

// SpeechVoices lists the voices cfg's connector or peer offers: a
// connector's from its speech.voices, a peer's from its GET /audio/voices.
// Empty for one without a list, or one that cannot be reached: the voice is
// then typed.
func SpeechVoices(ctx context.Context, cfg SpeechConfig) []Voice {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if name, ok := ChosenConnection(cfg.Provider); ok {
		if SpeechVoicesService == nil {
			return nil
		}
		voices, err := SpeechVoicesService(ctx, name)
		if err != nil {
			nfo.Debug("[speech] the voices of %s: %v", name, err)
		}
		return voices
	}
	if !strings.HasPrefix(cfg.Provider, peerProviderPrefix) || strings.TrimSpace(cfg.Endpoint) == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(cfg.Endpoint, "/")+"/audio/voices", nil)
	if err != nil {
		return nil
	}
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	resp, err := speechClient(cfg, 0).Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var body struct {
		Voices []json.RawMessage `json:"voices"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&body) != nil {
		return nil
	}
	return ReadVoices(body.Voices)
}

// ReadVoices reads a voice list: each entry a bare name, or an object naming
// it under id, voice_id or name (and a person's name for it under name).
// Entries that name nothing are left out.
func ReadVoices(list []json.RawMessage) []Voice {
	var out []Voice
	for _, v := range list {
		var name string
		if json.Unmarshal(v, &name) == nil {
			if name = strings.TrimSpace(name); name != "" {
				out = append(out, Voice{ID: name})
			}
			continue
		}
		var obj struct {
			ID      string `json:"id"`
			VoiceID string `json:"voice_id"`
			Name    string `json:"name"`
		}
		if json.Unmarshal(v, &obj) != nil {
			continue
		}
		id := strings.TrimSpace(obj.ID)
		if id == "" {
			id = strings.TrimSpace(obj.VoiceID)
		}
		label := strings.TrimSpace(obj.Name)
		if id == "" {
			id, label = label, ""
		}
		if id == "" {
			continue
		}
		if label == id {
			label = ""
		}
		out = append(out, Voice{ID: id, Name: label})
	}
	return out
}

// VoiceChips is a voice list in the shape a form field's ChipsSource reads:
// a voice's name shown, its id the value.
func VoiceChips(voices []Voice) []map[string]string {
	out := make([]map[string]string, 0, len(voices))
	for _, v := range voices {
		name := v.Name
		if name == "" {
			name = v.ID
		}
		out = append(out, map[string]string{"id": v.ID, "name": name, "value": v.ID})
	}
	return out
}

// speechVoiceWeight is the weight a voice in a mix may carry: the (2) of
// af_bella(2).
var speechVoiceWeight = regexp.MustCompile(`\(\s*[0-9.]+\s*\)$`)

// SpeechVoiceParts is the voices a voice name is made of: itself, or for a
// mix each voice in it without its weight. Kokoro servers write a mix two
// ways: the kokoro library's own averages a comma list (af_bella,af_sky;
// a voice named twice counts twice), Kokoro-FastAPI joins with plus signs
// and takes weights (af_bella(2)+af_sky(1)).
func SpeechVoiceParts(voice string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(voice, func(r rune) bool { return r == '+' || r == ',' }) {
		if p = strings.TrimSpace(speechVoiceWeight.ReplaceAllString(strings.TrimSpace(p), "")); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// otherVoiceMix is a mix of voices written the other way: a comma list
// (af_bella,af_bella,af_sky, a voice named twice counting twice) as
// Kokoro-FastAPI's af_bella(2)+af_sky(1), or a plus-sign mix as a comma list,
// each voice named as many times as its weight (rounded, at least once).
// False for a single voice, or a mix that cannot be written the other way.
func otherVoiceMix(voice string) (string, bool) {
	voice = strings.TrimSpace(voice)
	switch {
	case strings.Contains(voice, "+") && !strings.Contains(voice, ","):
		var out []string
		for _, part := range strings.Split(voice, "+") {
			part = strings.TrimSpace(part)
			n := 1
			if m := speechVoiceWeight.FindString(part); m != "" {
				var w float64
				if _, err := fmt.Sscanf(strings.Trim(m, "() "), "%g", &w); err != nil || w <= 0 {
					return "", false
				}
				if n = int(w + 0.5); n < 1 {
					n = 1
				}
				if n > 10 {
					n = 10
				}
				part = strings.TrimSpace(strings.TrimSuffix(part, m))
			}
			if part == "" {
				return "", false
			}
			for i := 0; i < n; i++ {
				out = append(out, part)
			}
		}
		if len(out) < 2 {
			return "", false
		}
		return strings.Join(out, ","), true
	case strings.Contains(voice, ",") && !strings.Contains(voice, "+"):
		var order []string
		count := map[string]int{}
		for _, part := range strings.Split(voice, ",") {
			if part = strings.TrimSpace(part); part == "" || strings.ContainsAny(part, "()") {
				return "", false
			}
			if count[part] == 0 {
				order = append(order, part)
			}
			count[part]++
		}
		if len(order) < 2 {
			return "", false
		}
		weighted := false
		for _, v := range order {
			weighted = weighted || count[v] > 1
		}
		parts := make([]string, len(order))
		for i, v := range order {
			parts[i] = v
			if weighted {
				parts[i] = fmt.Sprintf("%s(%d)", v, count[v])
			}
		}
		return strings.Join(parts, "+"), true
	}
	return "", false
}

// speechLines puts each sentence on a line of its own. Kokoro pauses at a
// full stop inside a line barely longer than at a comma (0.3 to 0.5s,
// measured), and splits what it is sent at line breaks with a real pause
// between the parts (about 0.8s), so sentences sent on one line ran
// together. Only a stop followed by a space and a new sentence (a capital or
// a digit) ends one; an initial or a short title before the stop (the U.S.
// of "U.S. Senate", Mr.) does not.
func speechLines(text string) string {
	runes := []rune(text)
	var out strings.Builder
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		out.WriteRune(r)
		if r != '.' && r != '!' && r != '?' {
			continue
		}
		j := i + 1
		for j < len(runes) && (runes[j] == '"' || runes[j] == '\'' || runes[j] == ')' || runes[j] == '\u201d' || runes[j] == '\u2019') {
			out.WriteRune(runes[j])
			j++
		}
		k := j
		for k < len(runes) && (runes[k] == ' ' || runes[k] == '\t') {
			k++
		}
		if k == j || k == len(runes) || !(unicode.IsUpper(runes[k]) || unicode.IsDigit(runes[k]) || runes[k] == '"' || runes[k] == '\u201c') {
			i = j - 1
			continue
		}
		if r == '.' && speechAbbrevBefore(runes[:i]) {
			i = j - 1
			continue
		}
		out.WriteRune('\n')
		i = k - 1
	}
	return out.String()
}

// speechNoStop are the short titles a full stop follows without ending the
// sentence.
var speechNoStop = map[string]bool{"Mr": true, "Mrs": true, "Ms": true, "Mx": true, "Jr": true, "Sr": true, "St": true, "Dr": true, "vs": true}

// speechAbbrevBefore reports whether the word before a full stop is an
// initial (J., or the S of U.S.) or a short title, so the stop is not a
// sentence's end. "I" is a word, not an initial.
func speechAbbrevBefore(before []rune) bool {
	start := len(before)
	for start > 0 && !unicode.IsSpace(before[start-1]) {
		start--
	}
	word := strings.TrimLeft(string(before[start:]), "(\"'\u201c")
	if word == "" {
		return false
	}
	if speechNoStop[word] {
		return true
	}
	if strings.Contains(word, ".") {
		return strings.IndexFunc(word, func(r rune) bool { return r != '.' && !unicode.IsLetter(r) }) < 0
	}
	return word != "I" && utf8.RuneCountInString(word) == 1 && unicode.IsLetter([]rune(word)[0])
}
