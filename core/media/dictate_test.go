package media

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A recording posted by a signed-in user comes back written out; every way it
// cannot says why.
func TestServeDictation(t *testing.T) {
	var got []byte
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseMultipartForm(1 << 20)
		if f, _, err := r.FormFile("file"); err == nil {
			got, _ = io.ReadAll(f)
		}
		w.WriteHeader(status)
		w.Write([]byte("  Meet me at the station at noon.  "))
	}))
	defer srv.Close()
	prevCfg, prevHook, prevUpload := GetTranscribeConfig(), TranscribeHook, GovernedUploadFunc
	TranscribeHook, GovernedUploadFunc = nil, nil
	SetTranscribeConfig(TranscribeConfig{Endpoint: srv.URL, Enabled: true, Provider: "peer:den"})
	t.Cleanup(func() { SetTranscribeConfig(prevCfg); TranscribeHook, GovernedUploadFunc = prevHook, prevUpload })

	do := func(method, user, ctype string, body []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, DictatePath, strings.NewReader(string(body)))
		r.Header.Set("Content-Type", ctype)
		w := httptest.NewRecorder()
		ServeDictation(w, r, user)
		return w
	}
	w := do("POST", "alice", "audio/webm;codecs=opus", []byte("recorded audio"))
	var out struct{ Text string }
	json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != http.StatusOK || out.Text != "Meet me at the station at noon." {
		t.Errorf("a recording written out: %d %q", w.Code, w.Body.String())
	}
	if len(got) == 0 {
		t.Error("the recording should reach the transcriber")
	}

	cases := []struct {
		name, method, user string
		body               []byte
		code               int
	}{
		{"signed out", "POST", "", []byte("x"), http.StatusForbidden},
		{"wrong method", "GET", "alice", nil, http.StatusMethodNotAllowed},
		{"empty", "POST", "alice", nil, http.StatusBadRequest},
		{"too long", "POST", "alice", make([]byte, dictateMaxBytes+1), http.StatusRequestEntityTooLarge},
	}
	for _, c := range cases {
		if w := do(c.method, c.user, "audio/webm", c.body); w.Code != c.code {
			t.Errorf("%s: %d %s, want %d", c.name, w.Code, w.Body.String(), c.code)
		}
	}
	status = http.StatusInternalServerError
	if w := do("POST", "alice", "audio/webm", []byte("x")); w.Code != http.StatusBadGateway {
		t.Errorf("the transcriber failing: %d", w.Code)
	}
	SetTranscribeConfig(TranscribeConfig{Endpoint: srv.URL, Enabled: false, Provider: "peer:den"})
	if w := do("POST", "alice", "audio/webm", []byte("x")); w.Code != http.StatusServiceUnavailable {
		t.Errorf("transcription off: %d", w.Code)
	}
}

func TestDictationFileName(t *testing.T) {
	for ct, want := range map[string]string{
		"audio/webm;codecs=opus": "dictation.webm",
		"audio/mp4":              "dictation.m4a",
		"audio/ogg; codecs=opus": "dictation.ogg",
		"audio/wav":              "dictation.wav",
		"":                       "dictation.webm",
	} {
		if got := dictationFileName(ct); got != want {
			t.Errorf("dictationFileName(%q) = %q, want %q", ct, got, want)
		}
	}
}

// The mic button only exists where the recording can be written out.
func TestDictationScriptOnlyWhileTranscriptionIsOn(t *testing.T) {
	prev := GetTranscribeConfig()
	t.Cleanup(func() { SetTranscribeConfig(prev) })
	SetTranscribeConfig(TranscribeConfig{Endpoint: "http://x", Enabled: false})
	if s := DictationScript(); s != "" {
		t.Errorf("transcription off should add nothing: %.80q", s)
	}
	SetTranscribeConfig(TranscribeConfig{Endpoint: "http://x", Enabled: true})
	if s := DictationScript(); !strings.HasPrefix(s, "<script>") || !strings.Contains(s, "'"+DictatePath+"'") {
		t.Errorf("transcription on should add the script posting to %s: %.120q", DictatePath, s)
	}
}

// dictationHarness drives dictationJS the way the chat does: the panel's
// composer and decorator registries, its sent and turn-done events, a
// microphone and recorder that do what the test says, read-aloud standing in
// as a recorder of what it was asked to read, and per-device storage.
const dictationHarness = dictationSetup + `
eval(dictationJS);
` + dictationFlow

// dictationSetup is the page the script runs in, for both harnesses.
const dictationSetup = `
var fail = 0;
function check(label, cond) { if (cond) console.log('ok   ' + label); else { fail++; console.log('FAIL ' + label); } }
function sleep(ms) { return new Promise(function(r) { setTimeout(r, ms); }); }
// until waits for cond, looking every ten milliseconds, for at most ms of
// real time. A step waiting on the meter's own timers to stop a recording is
// decided by those timers, not by a guess at how long they take: they run
// late on a busy machine, and a fixed sleep then read a stop that had not
// happened yet. The limit is real time (not a count of looks, which late
// timers stretch), and not Date.now, which the audio harness speeds up.
function until(cond, ms) {
  var start = process.hrtime();
  function spent() { var d = process.hrtime(start); return d[0] * 1e3 + d[1] / 1e6; }
  return new Promise(function(r) {
    (function tick() { if (cond() || spent() >= ms) return r(); setTimeout(tick, 10); })();
  });
}
var listeners = {};
var store = {};
var coarse = true;
var actions = [], decorators = [], readCalls = [], stops = 0, extras = [], sends = 0;
var input = {value: '', on: {}, addEventListener: function(t, f) { this.on[t] = f; }};
global.window = {
  addEventListener: function(t, f) { (listeners[t] = listeners[t] || []).push(f); },
  localStorage: {getItem: function(k) { return k in store ? store[k] : null; }, setItem: function(k, v) { store[k] = v; }},
  matchMedia: function(q) { return {matches: coarse && q === '(pointer: coarse)'}; },
  uiRegisterComposerAction: function(o) {
    // The button's words are a text node, as in a page: setting textContent
    // swaps in a new one (counted in swapped), and WebKit drops a click whose
    // press and release land on different nodes.
    var ctx = {button: {_text: {nodeType: 3, nodeValue: o.label, nextSibling: null}, swapped: 0,
        get firstChild() { return this._text; },
        get textContent() { return this._text.nodeValue; },
        set textContent(v) { this._text = {nodeType: 3, nodeValue: String(v), nextSibling: null}; this.swapped++; },
        title: o.title || '', attrs: {},
        setAttribute: function(k, v) { this.attrs[k] = v; }, removeAttribute: function(k) { delete this.attrs[k]; },
        style: {props: {}, setProperty: function(k, v) { this.props[k] = v; }}}, input: input,
      insertText: function(t) { input.value += (input.value ? ' ' : '') + t; },
      send: function() { sends++; }, onclick: o.onclick, first: o.first, prominent: o.prominent};
    actions.push(ctx);
    return ctx;
  },
  uiRegisterMessageDecorator: function(f) { decorators.push(f); },
  gohortReadAloud: function(ctx) { readCalls.push(ctx); },
  gohortReadAloudStop: function() { stops++; },
  uiSetPendingMessageExtras: function(o) { extras.push(o); },
  GOHORT_AGENT_ID: 'a1',
};
function fire(t, detail) { (listeners[t] || []).forEach(function(f) { f({detail: detail}); }); }
var mic = null, micDenied = false, tracksStopped = 0;
Object.defineProperty(global, 'navigator', {configurable: true, value: {mediaDevices: {getUserMedia: function() {
  if (micDenied) { var e = new Error('denied'); e.name = 'NotAllowedError'; return Promise.reject(e); }
  return Promise.resolve({getTracks: function() { return [{stop: function() { tracksStopped++; }}]; }});
}}}});
window.navigator = navigator;
var recorders = [];
global.MediaRecorder = function(s) { this.mimeType = 'audio/webm;codecs=opus'; recorders.push(this); };
MediaRecorder.prototype.start = function() { this.started = true; if (this.onstart) this.onstart(); };
// A real browser hands the audio over a beat after stop; with lateStop set
// the fake holds it until handOver() is called.
var lateStop = false, handOver = null;
MediaRecorder.prototype.stop = function() {
  this.stopped = true;
  var r = this;
  var hand = function() {
    r.ondataavailable({data: new Blob(['sound'], {type: 'audio/webm'})});
    r.onstop();
  };
  if (lateStop) handOver = hand; else hand();
};
var played = [];
global.Audio = function() { this.src = ''; };
Audio.prototype.play = function() { played.push(this.src); return Promise.resolve(); };
var pending = [];
global.fetch = function(url, opts) {
  return new Promise(function(res, rej) {
    pending.push({url: url, opts: opts, res: res, rej: rej});
    opts.signal.addEventListener('abort', function() { var e = new Error('aborted'); e.name = 'AbortError'; rej(e); });
  });
};
function written(text) { return {ok: true, json: function() { return Promise.resolve({text: text}); }}; }
function refused(status, text) { return {ok: false, status: status, text: function() { return Promise.resolve(text); }}; }
`

// dictationFlow is the mic with no audio context, as on a browser without
// one: it records until pressed.
const dictationFlow = `
(async function() {
  await sleep(10);
  mic = actions[0];
  var discard = actions[1], speaker = actions[2];
  // Each press comes a second after the one before, as a person's would; a
  // tap on and off is pressed with tap().
  var skew = 0, realNow = Date.now, tap = mic.onclick;
  Date.now = function() { return realNow() + skew; };
  mic.onclick = function(c) { skew += 1000; tap(c); };
  check('a mic button in the input row', mic && mic.button.textContent === '🎤');
  check('a ✕ beside it, hidden until a recording is held', discard && discard.first === true && discard.button.style.display === 'none');
  check('and the read-aloud switch beside it, on by default on a phone', speaker && speaker.button.textContent === '🔈');
  check('both lead the row, under the thumb', mic.first === true && speaker.first === true);
  check('and the mic is drawn prominent', mic.prominent === true && !speaker.prominent);

  mic.onclick(mic);
  await sleep(10);
  check('pressing it records and shows the time', recorders.length === 1 && recorders[0].started && mic.button.textContent.indexOf('⏹ 0:0') === 0);
  check('marked as recording', mic.button.attrs['aria-pressed'] === 'true');
  check('with no audio context it says to press to stop', mic.button.title.indexOf('Press to stop') >= 0 && mic.button.title.indexOf('quiet') < 0);
  check('the tap unlocks the player for the reply', played.length === 1 && played[0].indexOf('data:audio/wav;base64,') === 0);
  check('and stops a reply being read', stops === 1);
  mic.onclick(mic);
  await sleep(10);
  check('pressing again stops and sends the recording', pending.length === 1 && pending[0].url === '/api/dictate' && pending[0].opts.headers['Content-Type'] === 'audio/webm;codecs=opus' && tracksStopped >= 1);
  check('saying it had no meter, and how long each step took', /^none ms=\d+ open=\d+ warm=-1 rec=\d+ began=\d+ stop=\d+$/.test(pending[0].opts.headers['X-Dictation-Meter']));
  check('and it is no longer marked as recording', !('aria-pressed' in mic.button.attrs));
  await sleep(150);
  check('a spinner while it is written out', /^[⠀-⣿]/.test(mic.button.textContent));
  pending[0].res(written('Meet me at noon.'));
  await sleep(10);
  check('the words land in the box to be read over', input.value === 'Meet me at noon.');
  check('and the button is ready again', mic.button.textContent === '🎤');
  check('its words were changed in place throughout, never swapped for new text, so a press during a tick still clicks', mic.button.swapped === 0);
  check('the send tells the agent its reply will be heard', extras.length === 1 && extras[0].spoken_reply === true);
  check('with read-aloud on it goes at once, hands-free', sends === 1);

  // The replies to the dictated message are read as each is written, in
  // order: the note before the agent's tools run, then its answer, which
  // waits for the note to finish.
  fire('ui-agent-sent');
  var note = {role: 'assistant', rawText: 'Checking.', wrap: {querySelector: function() { return null; }}};
  var answer = {role: 'assistant', rawText: 'Noon works.', wrap: {querySelector: function() { return {title: 'Read aloud'}; }}};
  decorators.forEach(function(d) { d(note); });
  await sleep(5);
  check('the note before the tools run is read as it is written', readCalls.length === 1 && readCalls[0].getText() === 'Checking.' && readCalls[0].bubble === note.wrap);
  decorators.forEach(function(d) { d(answer); });
  await sleep(5);
  check('the answer waits for it to finish', readCalls.length === 1);
  readCalls[0].onDone(true);
  check('and is read once it has', readCalls.length === 2 && readCalls[1].getText() === 'Noon works.' && readCalls[1].bubble === answer.wrap);
  check('in the unlocked player, for the right agent, with its button', readCalls[1].audio && readCalls[1].agentId === 'a1' && readCalls[1].button);
  check('leaving out a reply that only repeats the one before it', readCalls[1].skipRepeat === true);
  // Stopping a piece drops the ones waiting: the person stopped listening.
  var more = {role: 'assistant', rawText: 'One more thing.', wrap: {}}, last = {role: 'assistant', rawText: 'Done.', wrap: {}};
  decorators.forEach(function(d) { d(more); d(last); });
  await sleep(5);
  readCalls[1].onDone(false);
  await sleep(5);
  check('stopping a piece drops the ones waiting', readCalls.length === 2);
  // Pressing record while a reply is still coming stops it, and the rest of
  // that reply is not read into the recording, nor after it.
  var stopsAt = stops;
  mic.onclick(mic);
  await sleep(10);
  decorators.forEach(function(d) { d(more); });
  await sleep(5);
  check('record stops the reading', stops === stopsAt + 1 && readCalls.length === 2);
  tap(mic);
  await sleep(10);
  decorators.forEach(function(d) { d(last); });
  await sleep(5);
  check('nor is it read once the mic is done', readCalls.length === 2);
  fire('ui-agent-turn-done');
  decorators.forEach(function(d) { d(answer); });
  await sleep(5);
  check('a reply after the turn is over is not read', readCalls.length === 2);

  // A typed message's reply is not read.
  fire('ui-agent-sent');
  decorators.forEach(function(d) { d(answer); });
  await sleep(5);
  fire('ui-agent-turn-done');
  check('a typed message is not answered aloud', readCalls.length === 2);

  // A result posted later for a request made by voice is read as it arrives,
  // to someone who can be listening.
  var card = {querySelector: function() { return {title: 'Read aloud'}; }};
  async function arrive(m) { fire('ui-agent-message-arrived', m); await sleep(5); }
  await arrive({message: {role: 'assistant', spoken: true, content: 'The venue is the mill.'}, bubble: card});
  check('a spoken result is read aloud as it arrives', readCalls.length === 3 && readCalls[2].getText() === 'The venue is the mill.' &&
    readCalls[2].bubble === card && readCalls[2].button && readCalls[2].audio && readCalls[2].agentId === 'a1');
  readCalls[2].onDone(true);
  await arrive({message: {role: 'assistant', content: 'A scheduled report.'}, bubble: card});
  check('a result not asked for by voice is not', readCalls.length === 3);
  await arrive({message: {role: 'user', spoken: true, content: 'hello'}, bubble: card});
  await arrive({message: {role: 'assistant', spoken: true, content: '  '}, bubble: card});
  await arrive({});
  check('nor a message that is not a reply with words', readCalls.length === 3);
  global.document = {visibilityState: 'hidden'};
  await arrive({message: {role: 'assistant', spoken: true, content: 'Later.'}, bubble: card});
  check('a page out of view does not start talking', readCalls.length === 3);
  global.document = {visibilityState: 'visible'};
  await arrive({message: {role: 'assistant', spoken: true, content: 'Now.'}, bubble: card});
  check('back in view it does', readCalls.length === 4);
  readCalls[3].onDone(true);
  delete global.document;

  // Switched off on this device, a dictated message's reply is not read.
  speaker.onclick(speaker);
  check('the switch turns it off and says so', store['gohort.readDictatedReplies'] === 'off' && speaker.button.textContent === '🔇');
  check('with nothing dictated waiting, switching tags no send', extras.length === 1);
  mic.onclick(mic); await sleep(10); mic.onclick(mic); await sleep(10);
  pending[1].res(written('Thanks.'));
  await sleep(10);
  check('switched off, a dictated send is not told its reply will be heard', extras.length === 2 && extras[1].spoken_reply === false);
  check('and the words wait in the box to be read over', sends === 1 && input.value.indexOf('Thanks.') >= 0);
  speaker.onclick(speaker);
  check('switching back on before sending tags it again', extras.length === 3 && extras[2].spoken_reply === true);
  speaker.onclick(speaker);
  var heard = readCalls.length;
  fire('ui-agent-sent');
  decorators.forEach(function(d) { d(answer); });
  await sleep(5);
  fire('ui-agent-turn-done');
  check('switched off, it is not read', readCalls.length === heard);

  // Sending a message stops a reply being read; typing one does not.
  var before = stops;
  if (input.on.input) input.on.input();
  check('typing leaves a reply playing', stops === before);
  fire('ui-agent-sent');
  check('sending a message stops it', stops === before + 1);
  fire('ui-agent-turn-done');

  // Cancelling while it is written out.
  mic.onclick(mic); await sleep(10); mic.onclick(mic); await sleep(10);
  mic.onclick(mic);
  check('pressing during the spinner cancels it', pending[2].opts.signal.aborted && mic.button.textContent === '🎤');
  check('and a first send cancelled is not kept', discard.button.style.display === 'none');

  // Failures say why. One a retry cannot fix lets the recording go.
  mic.onclick(mic); await sleep(10); mic.onclick(mic); await sleep(10);
  pending[3].res(refused(413, 'the recording is too large'));
  await sleep(10);
  check('a refused recording says why', mic.button.textContent === '⚠' && mic.button.title.indexOf('too large') >= 0);
  check('and is not kept', discard.button.style.display === 'none');
  var recs = recorders.length;
  mic.onclick(mic); await sleep(10);
  check('so the next press records anew', recorders.length === recs + 1);
  mic.onclick(mic); await sleep(10);
  pending[4].res(written('   '));
  await sleep(10);
  check('a silent recording says nothing was heard', mic.button.textContent === '⚠' && mic.button.title.indexOf('nothing was heard') >= 0);
  check('and sends nothing', sends === 1);
  check('and is not kept either', discard.button.style.display === 'none');
  mic.onclick(mic); await sleep(10); mic.onclick(mic); await sleep(10);
  pending[5].res(refused(503, 'transcription is not set up'));
  await sleep(10);
  check('transcription being off is not kept', mic.button.textContent === '⚠' && discard.button.style.display === 'none');

  // A failure a retry could fix keeps the recording, to send again.
  mic.onclick(mic); await sleep(10); mic.onclick(mic); await sleep(10);
  var kept = pending[6].opts.body;
  pending[6].res(refused(502, 'transcribe: HTTP 500'));
  await sleep(10);
  check('a transcriber failure says why and keeps the recording', mic.button.textContent === '↻ 0:01' &&
    mic.button.title.indexOf('HTTP 500') >= 0 && mic.button.title.indexOf('send the 0:01 recording again') >= 0);
  check('with the ✕ shown to discard it', discard.button.style.display === '');
  recs = recorders.length;
  mic.onclick(mic); await sleep(10);
  check('pressing sends the same recording again, recording nothing new', pending.length === 8 && pending[7].opts.body === kept && recorders.length === recs);
  check('with the spinner', /^[⠀-⣿]/.test(mic.button.textContent));
  mic.onclick(mic);
  check('cancelling the resend keeps it', pending[7].opts.signal.aborted && mic.button.textContent === '↻ 0:01' && discard.button.style.display === '');
  mic.onclick(mic); await sleep(10);
  pending[8].rej(new TypeError('Failed to fetch'));
  await sleep(10);
  check('a dropped network keeps it too', mic.button.textContent === '↻ 0:01' && mic.button.title.indexOf('Failed to fetch') >= 0);
  mic.onclick(mic); await sleep(10);
  pending[9].res(written('Back online.'));
  await sleep(10);
  check('a resend that works writes it out', input.value.indexOf('Back online.') >= 0 && pending[9].opts.body === kept);
  check('and lets it go', mic.button.textContent === '🎤' && discard.button.style.display === 'none');

  // ✕ lets a held recording go, and so does a message going out without it.
  mic.onclick(mic); await sleep(10); mic.onclick(mic); await sleep(10);
  pending[10].res(refused(429, 'too many requests'));
  await sleep(10);
  discard.onclick(discard);
  check('✕ discards it, back to a fresh mic', mic.button.textContent === '🎤' && discard.button.style.display === 'none');
  recs = recorders.length;
  mic.onclick(mic); await sleep(10);
  check('so the next press records anew', recorders.length === recs + 1);
  check('and the ✕ is there while it records', discard.button.style.display === '');
  var sentBefore = pending.length, stoppedBefore = tracksStopped;
  discard.onclick(discard);
  check('✕ while recording throws it away at once', mic.button.textContent === '🎤' && mic.button.title.indexOf('discarded') >= 0 &&
    discard.button.style.display === 'none');
  check('the button first, the recorder after', !recorders[recorders.length - 1].stopped);
  await sleep(20);
  check('sends nothing, and lets the microphone go', pending.length === sentBefore && tracksStopped > stoppedBefore &&
    recorders[recorders.length - 1].stopped);
  mic.onclick(mic); await sleep(10);
  mic.onclick(mic); await sleep(10);
  pending[11].res(refused(500, 'busy'));
  await sleep(10);
  fire('ui-agent-sent');
  check('a message going out another way lets it go', mic.button.textContent === '🎤' && discard.button.style.display === 'none');
  mic.onclick(mic); await sleep(10); mic.onclick(mic); await sleep(10);
  pending[12].res(refused(502, 'busy'));
  await sleep(10);
  mic.onclick(mic); await sleep(10);
  discard.onclick(discard);
  check('✕ during a resend stops it and lets it go', pending[13].opts.signal.aborted && mic.button.textContent === '🎤' && discard.button.style.display === 'none');
  mic.onclick(mic); await sleep(10); mic.onclick(mic); await sleep(10);
  pending[14].res(refused(502, 'busy'));
  await sleep(10);
  mic.onclick(mic); await sleep(10);
  pending[15].res(written(''));
  await sleep(10);
  check('a resend that hears nothing lets it go', mic.button.textContent === '⚠' && discard.button.style.display === 'none');
  recs = recorders.length;
  mic.onclick(mic); await sleep(10);
  check('and the next press records anew', recorders.length === recs + 1);
  mic.onclick(mic); await sleep(10);
  pending[16].res(refused(502, 'busy'));
  await sleep(10);
  mic.onclick(mic); await sleep(10);
  fire('ui-agent-sent');
  check('a message going out during a resend stops it and lets it go', pending[17].opts.signal.aborted && mic.button.textContent === '🎤' && discard.button.style.display === 'none');
  fire('ui-agent-sent');
  var sentBefore = pending.length;
  tap(mic); await sleep(10); tap(mic); await sleep(10);
  check('a tap on and off sends nothing, without a meter to ask', recorders[recorders.length - 1].stopped &&
    pending.length === sentBefore && mic.button.textContent === '🎤' && mic.button.title.indexOf('Nothing was heard') === 0);
  lateStop = true;
  mic.onclick(mic); await sleep(10);
  var sent = pending.length;
  mic.onclick(mic);
  check('Stop spins at once, before the browser hands the audio over', /^[⠀-⣿]/.test(mic.button.textContent) && pending.length === sent);
  // The recorder is stopped once the button has been redrawn.
  check('and the recorder is not stopped until the button is redrawn', !recorders[recorders.length - 1].stopped);
  await sleep(5);
  handOver(); await sleep(10);
  check('and sends it once it does', pending.length === sent + 1 && /^[⠀-⣿]/.test(mic.button.textContent));
  pending[sent].res(written('ok'));
  await sleep(10);
  lateStop = false;
  micDenied = true;
  mic.onclick(mic); await sleep(10);
  check('a refused microphone says so', mic.button.textContent === '⚠' && mic.button.title.indexOf('not allowed') >= 0);
  micDenied = false;
  var md = navigator.mediaDevices;
  navigator.mediaDevices = undefined;
  mic.onclick(mic);
  check('no microphone on an insecure page says how to get one', mic.button.title.indexOf('secure (https)') >= 0);
  navigator.mediaDevices = md;

  // On a desktop it starts off.
  coarse = false;
  delete store['gohort.readDictatedReplies'];
  speaker.onclick(speaker);
  check('on a desktop the first press turns it on', store['gohort.readDictatedReplies'] === 'on');
  var reads = readCalls.length;
  mic.onclick(mic); await sleep(10);
  await arrive({message: {role: 'assistant', spoken: true, content: 'Done.'}, bubble: card});
  check('it does not talk over someone recording', readCalls.length === reads);
  speaker.onclick(speaker);
  mic.onclick(mic); await sleep(10);
  pending[pending.length - 1].res(written('ok'));
  await sleep(10);
  await arrive({message: {role: 'assistant', spoken: true, content: 'Done.'}, bubble: card});
  check('nor with read-aloud off on this device', readCalls.length === reads);
  process.exit(fail ? 1 : 0);
})();
`

// dictationAudio is a browser with an audio context: tones it was asked to
// play, a level meter whose loudness the test sets, and a clock running twenty
// times fast so the silence and quiet waits pass in a second.
const dictationAudio = `
var made = 0, resumed = 0, closed = 0, tones = [], loud = 0, disconnected = 0;
window.AudioContext = function() { made++; this.state = 'suspended'; this.currentTime = 0; this.destination = {}; };
window.AudioContext.prototype.resume = function() { resumed++; this.state = 'running'; };
window.AudioContext.prototype.close = function() { closed++; this.state = 'closed'; return Promise.resolve(); };
window.AudioContext.prototype.createOscillator = function() {
  var o = {frequency: {setValueAtTime: function(f) { o.from = f; }, linearRampToValueAtTime: function(f) { o.to = f; }},
    connect: function() {}, start: function() { tones.push(o.to > o.from ? 'up' : 'down'); }, stop: function() {}};
  return o;
};
window.AudioContext.prototype.createGain = function() {
  return {gain: {setValueAtTime: function() {}, exponentialRampToValueAtTime: function() {}}, connect: function() {}};
};
window.AudioContext.prototype.createMediaStreamSource = function() {
  return {connect: function() {}, disconnect: function() { disconnected++; }};
};
// loud = 0 is a meter with no signal at all, as a web view can give it; any
// real microphone hisses a little, which the float reading keeps and the
// byte one rounds away.
window.AudioContext.prototype.createAnalyser = function() {
  return {fftSize: 0, getByteTimeDomainData: function(b) {
    for (var i = 0; i < b.length; i++) b[i] = 128 + Math.round((i % 2 ? 1 : -1) * loud * 127);
  }, getFloatTimeDomainData: function(b) {
    for (var i = 0; i < b.length; i++) b[i] = (i % 2 ? 1 : -1) * loud;
  }};
};
var realNow = Date.now, t0 = realNow();
Date.now = function() { return t0 + (realNow() - t0) * 20; };
eval(dictationJS);
// The page's own timers decide each step (the warm-up, the stop, the send),
// so a step waits for what it is about to check, up to a cap well past what
// any machine takes, rather than sleeping a guess at how long they take: on a
// busy runner they ran late, and a check read a stop that had not happened.
var cap = 3000;
function recording(n) { return until(function() { return recorders.length === n && recorders[n - 1].started; }, cap); }
// metered waits for the meter to read the room once: its floor starts at the
// first reading, so speech there before it would be taken for the room. A
// reading is counted, not looked at: the quiet room reads as level 0.
var ticks = 0;
function metered(n) { var t = ticks + (n || 1); return until(function() { return ticks >= t; }, cap); }
// bySilence reports whether recording i, a short one, was ended by the
// silence stop: its length in the log is under quietMs (15s on the page's
// clock), the long wait for nothing said, which also stops it and sends it.
// Only for a recording that short: once speech arms the silence stop, the
// long wait no longer applies, and a longer recording runs past it.
function bySilence(i) {
  var m = pending[i] && / ms=(\d+) /.exec(pending[i].opts.headers['X-Dictation-Meter']);
  return !!m && +m[1] < 15000;
}
function idle() { return until(function() { return mic.button.textContent === '\ud83c\udfa4'; }, cap); }
var mic;
(async function() {
  await sleep(10);
  mic = actions[0];
  var setProp = mic.button.style.setProperty;
  mic.button.style.setProperty = function(k, v) { if (k === '--ui-act-level') ticks++; return setProp.call(this, k, v); };
  // A real microphone hisses a little the moment it is open; the start cue
  // waits for that (waitForSound), so the room's noise is there from the tap.
  loud = 0.003;
  mic.onclick(mic);
  check('the tap wakes the audio, where a phone allows it', made === 1 && resumed === 1);
  await until(function() { return tones.length > 0; }, cap);
  check('a rising tone when the microphone opens', tones.join() === 'up');
  check('recording waits for the tone, so it is not heard', recorders.length === 0);
  await recording(1);
  check('then records', recorders.length === 1 && recorders[0].started);
  check('and says it stops on silence', mic.button.title.indexOf('stops when you go quiet') >= 0);

  // A quiet room, then speech, then quiet: it stops and sends.
  loud = 0.003; await sleep(150);
  check('room noise is not speech', pending.length === 0);
  loud = 0.2; await sleep(400);
  await until(function() { return parseFloat(mic.button.style.props['--ui-act-level']) > 0.9; }, cap);
  check('the button rings with the level', parseFloat(mic.button.style.props['--ui-act-level']) > 0.9);
  check('talking keeps it recording', pending.length === 0);
  loud = 0.003; await until(function() { return pending.length === 1; }, cap);
  check('going quiet after speech stops it and sends it', pending.length === 1);
  check('saying what the meter heard, and how long each step took, for the log', /^live=1 voiced=\d+ first=\d+ peak=0\.\d{3} ctx=running ms=\d+ open=\d+ warm=\d+ rec=\d+ began=\d+ stop=\d+$/.test(pending[0].opts.headers['X-Dictation-Meter']));
  check('with a falling tone', tones.join() === 'up,down');
  // Two let go per recording: the warm-up's listener, then the meter.
  check('the meter is let go and the ring cleared', disconnected === 2 && mic.button.style.props['--ui-act-level'] === '0.00');
  pending[0].res(written('Hello.'));
  await idle();

  // A noisy room raises the floor: its noise is not speech, and speech over
  // it still is. The room is noisy from the tap, so the meter's first
  // reading (where the floor starts) is the room, not the quiet before it.
  loud = 0.06;
  mic.onclick(mic); await recording(2); await metered();
  check('each tap makes a fresh context and closes the last, so one gone deaf does not stay deaf', made === 2 && closed === 1 && resumed === 2);
  await sleep(400);
  check('a noisy room is not taken for speech', pending.length === 1);
  loud = 0.4; await sleep(500);
  check('speech over it keeps it recording', pending.length === 1);
  loud = 0.06; await until(function() { return pending.length === 2; }, cap);
  check('speech over it, then its noise again, stops it', pending.length === 2);
  pending[1].res(written('Hello again.'));
  await idle();

  // Nothing said at all: after the quiet wait it cancels, and nothing is
  // sent to be written out.
  mic.onclick(mic); await recording(3); await metered();
  loud = 0.003; await sleep(500);
  check('a short silence before speaking does not stop it', !recorders[2].stopped);
  await until(function() { return recorders[2].stopped; }, cap); await idle();
  check('a long one with nothing said cancels, sending nothing', recorders[2].stopped && pending.length === 2 &&
    mic.button.textContent === '🎤' && mic.button.title.indexOf('Nothing was heard') === 0);
  check('with the falling tone, the meter let go and the ring cleared', tones[tones.length - 1] === 'down' &&
    !('aria-pressed' in mic.button.attrs) && mic.button.style.props['--ui-act-level'] === '0.00' && disconnected === 6);

  // Stop pressed before anything was said cancels the same way: a silent
  // clip sent anyway comes back as words the transcriber made up.
  mic.onclick(mic); await recording(4); await metered();
  loud = 0.003; await sleep(100);
  mic.onclick(mic); await until(function() { return recorders[3].stopped; }, cap); await idle();
  check('stop pressed with nothing heard cancels, sending nothing', recorders[3].stopped && pending.length === 2 &&
    mic.button.textContent === '🎤' && mic.button.title.indexOf('Nothing was heard') === 0 && tones[tones.length - 1] === 'down');
  mic.onclick(mic); await recording(5); await metered();
  loud = 0.3; await sleep(500);
  mic.onclick(mic); await until(function() { return pending.length === 3; }, cap);
  check('stop pressed after speaking sends it', recorders[4].stopped && pending.length === 3);
  pending[2].res(written('Yes.'));
  await idle();
  // A word too short for the silence stop to count is still kept: a short
  // "yes" and then stop is sent, not thrown away.
  loud = 0.003;
  mic.onclick(mic); await recording(6); await metered();
  // A word is counted in the meter's readings, not in time: it adds up what
  // it heard a reading at a time, and on a slow machine 150ms held two.
  loud = 0.3; await metered(3);
  loud = 0.003;
  mic.onclick(mic); await until(function() { return pending.length === 4; }, cap);
  check('a short word and then stop is sent', recorders[5].stopped && pending.length === 4);
  pending[3].res(written('Yes.'));
  await idle();
  mic.onclick(mic); await recording(7); await metered();
  loud = 0.3; await metered(4);
  loud = 0.003; await until(function() { return pending.length === 5; }, cap);
  check('a short word and then quiet stops it, without the long wait', recorders[6].stopped && pending.length === 5 && bySilence(4));
  if (pending[4]) pending[4].res(written('Yes.'));
  await idle();

  // A meter that never gets a signal knows nothing, so Stop sends.
  loud = 0;
  mic.onclick(mic); await recording(8);
  await sleep(100);
  mic.onclick(mic); await until(function() { return pending.length === 6; }, cap);
  check('a meter with no signal does not cancel a press', recorders[7].stopped && pending.length === 6);
  pending[5].res(written('Yes.'));
  await idle();

  // Pressed during the tone: nothing records.
  var recs = recorders.length;
  mic.onclick(mic); await sleep(20); mic.onclick(mic); await idle(); await sleep(250);
  check('pressing during the tone cancels before any recording', recorders.length === recs && mic.button.textContent === '🎤');

  // A microphone that opens silent (a headset switching into its call mode):
  // no tone and no recording until it delivers sound, the button spinning
  // meanwhile; then the cue, and the wait is in the log.
  loud = 0;
  var tonesBefore = tones.length;
  mic.onclick(mic); await until(function() { return /^[\u2800-\u28ff]$/.test(mic.button.textContent); }, cap);
  check('no cue while the microphone is still silent', tones.length === tonesBefore && recorders.length === recs);
  check('the button spins while it waits', /^[\u2800-\u28ff]$/.test(mic.button.textContent));
  loud = 0.003; await recording(recs + 1); await metered();
  check('the cue once it delivers sound, then it records', tones[tones.length - 1] === 'up' && recorders.length === recs + 1 && recorders[recs].started);
  loud = 0.3; await sleep(300);
  loud = 0.003; await until(function() { return pending.length === 7; }, cap);
  check('and the wait is in the log', pending.length === 7 && / warm=\d+ /.test(pending[6].opts.headers['X-Dictation-Meter']) &&
    !/ warm=-1 /.test(pending[6].opts.headers['X-Dictation-Meter']));
  pending[6].res(written('Yes.'));
  await idle();

  // One that never delivers sound is cued anyway once the wait is up: some
  // web views report silence for good, and a press must never hang.
  loud = 0;
  recs = recorders.length;
  mic.onclick(mic); await recording(recs + 1);
  check('a microphone silent for good is cued after the wait', recorders.length === recs + 1 && recorders[recs].started);
  // Past the double-tap window (tapMs): a press sooner is taken back. Real
  // time passes at least this long, so this is a wait, not a guess.
  await sleep(100);
  mic.onclick(mic); await until(function() { return pending.length === 8; }, cap);
  check('and says it never heard it', pending.length === 8 && / warm=-1 /.test(pending[7].opts.headers['X-Dictation-Meter']));
  process.exit(fail ? 1 : 0);
})();
`

// The mic as the chat runs it: records with a timer, writes the recording out
// into the box with a spinner, reads a dictated message's reply aloud once the
// turn is over (and only then, and only while switched on), stops a reply
// when a message is sent, cancels, and says why it failed.
func TestDictationButton(t *testing.T) {
	runDictationHarness(t, dictationNode(t), dictationHarness)
}

// dictationNode is the node the harnesses run in, or skips the test.
func dictationNode(t *testing.T) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if out, err := exec.Command(node, "-p", "process.versions.node.split('.')[0]").Output(); err == nil {
		if major, _ := strconv.Atoi(strings.TrimSpace(string(out))); major < 18 {
			t.Skipf("node %s has no Blob or AbortController; CI runs 20", strings.TrimSpace(string(out)))
		}
	}
	return node
}

// With an audio context, the mic plays a tone as it opens and as it closes,
// and stops by itself when the speaker goes quiet, or after a long wait when
// nothing was said.
func TestDictationStopsOnSilence(t *testing.T) {
	node := dictationNode(t)
	runDictationHarness(t, node, dictationSetup+dictationAudio)
}

func runDictationHarness(t *testing.T, node, harness string) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "dictation_test.js")
	src := "var dictationJS = " + strconv.Quote(dictationJS) + ";\n" + harness
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	t.Logf("%s", out)
}

// The meter's note reaches the log as the page wrote it, and nothing else a
// page could put in the header does.
func TestTheMeterNoteKeepsToItsShape(t *testing.T) {
	if got := dictationMeterNote("live=1 voiced=150 first=-1 peak=0.310"); got != "live=1 voiced=150 first=-1 peak=0.310" {
		t.Errorf("a note as the page writes it: %q", got)
	}
	if got := dictationMeterNote("live=1\n[ERROR] forged <b>"); got != "live=1 forged b" {
		t.Errorf("a forged line: %q", got)
	}
	if got := dictationMeterNote(strings.Repeat("a", 300)); len(got) != 160 {
		t.Errorf("a long note is clipped to a line: %d", len(got))
	}
}

// The log says which kind of client a recording came from, so a step slow in
// an app's web view and not in a browser shows as such.
func TestTheDictationLogNamesTheClient(t *testing.T) {
	for ua, want := range map[string]string{
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36":   "chrome",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15":   "safari",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko)":                                "webkit-webview",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) app/1.0 Chrome/128.0 Electron/32.0 Safari/537.36": "electron",
		"Mozilla/5.0 (X11; Linux x86_64; rv:131.0) Gecko/20100101 Firefox/131.0":                                                  "firefox",
		"": "unknown",
	} {
		if got := dictationClient(ua); got != want {
			t.Errorf("%q: %q, want %q", ua, got, want)
		}
	}
}

// wavClip is a 16 kHz mono 16-bit WAV of secs of silence.
func wavClip(secs float64) []byte { return wavOf(make([]int16, int(secs*16000))) }

// wavSpoken is a 16 kHz mono 16-bit WAV of secs, the first voiced of it a
// tone of RMS level rms (1 full scale) and the rest silence.
func wavSpoken(secs, voiced, rms float64) []byte {
	s := make([]int16, int(secs*16000))
	for i := 0; i < int(voiced*16000) && i < len(s); i++ {
		s[i] = int16(rms * math.Sqrt2 * 32767 * math.Sin(2*math.Pi*440*float64(i)/16000))
	}
	return wavOf(s)
}

func wavOf(samples []int16) []byte {
	n := 2 * len(samples)
	b := make([]byte, 44+n)
	copy(b, "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+n))
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], 1)
	binary.LittleEndian.PutUint16(b[22:], 1)
	binary.LittleEndian.PutUint32(b[24:], 16000)
	binary.LittleEndian.PutUint32(b[28:], 32000)
	binary.LittleEndian.PutUint16(b[32:], 2)
	binary.LittleEndian.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(n))
	for i, v := range samples {
		binary.LittleEndian.PutUint16(b[44+2*i:], uint16(v))
	}
	return b
}

// A clip's length comes from its header, and a streamed one whose data
// size runs past the end counts what is there.
func TestAClipsLengthComesFromItsHeader(t *testing.T) {
	if c, ok := readWAV(wavClip(0.25)); !ok || c.seconds() != 0.25 {
		t.Errorf("a quarter second: %v", ok)
	}
	streamed := wavClip(1)
	binary.LittleEndian.PutUint32(streamed[40:], 0xFFFFFFFF)
	if c, ok := readWAV(streamed); !ok || c.seconds() != 1 {
		t.Errorf("a streamed second: %v", ok)
	}
	for name, b := range map[string][]byte{"not a wav": []byte("recorded audio"), "no fmt": []byte("RIFF\x00\x00\x00\x00WAVEdata\x00\x00\x00\x00"), "cut short": wavClip(1)[:30]} {
		if _, ok := readWAV(b); ok {
			t.Errorf("%s read as a wav", name)
		}
	}
}

// A clip with no word in it never reaches the transcriber, which writes
// something like "Thank you." for one; the page hears it as empty. Words,
// quiet ones too, still go.
func TestASilentClipIsNotWrittenOut(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Write([]byte("Thank you."))
	}))
	defer srv.Close()
	prevCfg, prevHook, prevUpload, prevWAV := GetTranscribeConfig(), TranscribeHook, GovernedUploadFunc, WAVHook
	TranscribeHook, GovernedUploadFunc = nil, nil
	WAVHook = func(b []byte) ([]byte, error) { return b, nil }
	SetTranscribeConfig(TranscribeConfig{Endpoint: srv.URL, Enabled: true, Provider: "peer:den"})
	t.Cleanup(func() {
		SetTranscribeConfig(prevCfg)
		TranscribeHook, GovernedUploadFunc, WAVHook = prevHook, prevUpload, prevWAV
	})
	floatClip := wavSpoken(1, 0, 0)
	binary.LittleEndian.PutUint16(floatClip[20:], 3)
	cases := []struct {
		name string
		clip []byte
		sent bool
	}{
		{"a tap's quarter second", wavSpoken(0.25, 0.25, 0.1), false},
		{"three seconds of silence", wavClip(3), false},
		{"three seconds of room hiss", wavSpoken(3, 3, 0.003), false},
		{"a word in it", wavSpoken(3, 0.4, 0.1), true},
		{"a quiet speaker", wavSpoken(2, 1, 0.015), true},
		{"a word too short to be one", wavSpoken(2, 0.05, 0.1), false},
		{"samples it does not read, long enough", floatClip, true},
	}
	for _, tc := range cases {
		before := calls
		r := httptest.NewRequest("POST", DictatePath, strings.NewReader(string(tc.clip)))
		r.Header.Set("Content-Type", "audio/wav")
		w := httptest.NewRecorder()
		ServeDictation(w, r, "alice")
		var out struct{ Text string }
		json.Unmarshal(w.Body.Bytes(), &out)
		sent := calls > before
		if w.Code != http.StatusOK || sent != tc.sent || (out.Text == "Thank you.") != tc.sent {
			t.Errorf("%s: %d sent=%v text=%q, want sent=%v", tc.name, w.Code, sent, out.Text, tc.sent)
		}
	}
}

// A recording made on a page reaches the transcriber with the names that
// page's resolvers give: the page's path and its send fields are read from
// the headers the mic sends, URI-encoded.
func TestDictationNamesTheAgentToTheTranscriber(t *testing.T) {
	var prompt string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseMultipartForm(1 << 20)
		prompt = r.FormValue("prompt")
		w.Write([]byte("hello"))
	}))
	defer srv.Close()
	prevCfg, prevHook, prevUpload := GetTranscribeConfig(), TranscribeHook, GovernedUploadFunc
	dictationNames.mu.Lock()
	prevFns := dictationNames.fns
	dictationNames.fns = nil
	dictationNames.mu.Unlock()
	TranscribeHook, GovernedUploadFunc = nil, nil
	SetTranscribeConfig(TranscribeConfig{Endpoint: srv.URL, Enabled: true, Provider: "peer:den"})
	t.Cleanup(func() {
		SetTranscribeConfig(prevCfg)
		TranscribeHook, GovernedUploadFunc = prevHook, prevUpload
		dictationNames.mu.Lock()
		dictationNames.fns = prevFns
		dictationNames.mu.Unlock()
	})

	var seen DictationPage
	RegisterDictationNames(func(p DictationPage) []string {
		seen = p
		if p.Path != "/chat/" {
			return nil
		}
		return []string{"Pemberly Ñu", p.Fields["agent_id"]}
	})
	RegisterDictationNames(func(DictationPage) []string { return []string{"  pemberly   ñu ", ""} })

	post := func(page, fields string) {
		r := httptest.NewRequest("POST", DictatePath, strings.NewReader("recorded audio"))
		r.Header.Set("Content-Type", "audio/webm")
		if page != "" {
			r.Header.Set("X-Dictation-Page", page)
		}
		if fields != "" {
			r.Header.Set("X-Dictation-Fields", fields)
		}
		w := httptest.NewRecorder()
		ServeDictation(w, r, "alice")
		if w.Code != http.StatusOK {
			t.Fatalf("dictation: %d %s", w.Code, w.Body.String())
		}
	}
	post("%2Fchat%2F", "%7B%22agent_id%22%3A%22Quill%22%2C%22n%22%3A3%7D")
	if prompt != "Talking with Pemberly Ñu, Quill." {
		t.Errorf("prompt %q", prompt)
	}
	if seen.User != "alice" || seen.Request == nil || len(seen.Fields) != 1 {
		t.Errorf("the page as a resolver sees it: %+v", seen)
	}
	post("%2Fchat%2F", "not json")
	if prompt != "Talking with Pemberly Ñu." {
		t.Errorf("unreadable fields are left out, the page still counts: %q", prompt)
	}
	post("", "")
	if prompt != "Talking with pemberly ñu." {
		t.Errorf("a page no resolver knows gets only what the others give: %q", prompt)
	}
	if NamesPrompt() != "" || NamesPrompt(" ", "") != "" {
		t.Error("no names is no prompt")
	}
}

// dictationLiveReply is a dictated message whose reply is still being written:
// it is queued the moment its text starts, read from its text as it is then,
// and not queued a second time when it is finished.
const dictationLiveReply = `
eval(dictationJS);
(async function() {
  await sleep(10);
  mic = actions[0];
  var skew = 0, realNow = Date.now;
  Date.now = function() { return realNow() + skew; };
  mic.onclick(mic); await sleep(10); skew += 1000; mic.onclick(mic); await sleep(10);
  pending[0].res(written('What happened overnight?'));
  await sleep(10);
  fire('ui-agent-sent');
  var growing = {querySelector: function() { return null; }};
  fire('ui-agent-message-text', {bubble: growing, text: '', done: false});
  await sleep(5);
  check('a reply with no text yet is not queued', readCalls.length === 0);
  fire('ui-agent-message-text', {bubble: growing, text: 'Two things hap', done: false});
  growing.__gohortText = {text: 'Two things happened.', done: false};
  await sleep(5);
  check('a reply is queued as its text starts', readCalls.length === 1 && readCalls[0].bubble === growing);
  check('and read from its text as it is then', readCalls[0].getText() === 'Two things happened.');
  decorators.forEach(function(d) { d({role: 'assistant', rawText: 'Two things happened.', wrap: growing}); });
  readCalls[0].onDone(true);
  await sleep(5);
  check('finishing it does not queue it again', readCalls.length === 1);
  var replayed = {querySelector: function() { return null; }};
  fire('ui-agent-message-text', {bubble: replayed, text: 'From before.', done: false, replay: true});
  await sleep(5);
  check('a replayed reply is not read as new', readCalls.length === 1);
  process.exit(fail ? 1 : 0);
})();
`

// dictationReplacedReply: a reply heard and then struck, or folded behind the
// revision that replaces it, has the next reply read with a word saying so; a
// replaced reply still waiting its turn is not read at all.
const dictationReplacedReply = `
eval(dictationJS);
(async function() {
  await sleep(10);
  mic = actions[0];
  var skew = 0, realNow = Date.now;
  Date.now = function() { return realNow() + skew; };
  mic.onclick(mic); await sleep(10); skew += 1000; mic.onclick(mic); await sleep(10);
  pending[0].res(written('What happened overnight?'));
  await sleep(10);
  fire('ui-agent-sent');
  function bubble() { return {querySelector: function() { return null; }}; }
  var draft = bubble();
  fire('ui-agent-message-text', {bubble: draft, text: 'Two things happened.', done: true});
  await sleep(5);
  check('the draft is read', readCalls.length === 1 && !readCalls[0].leadIn);
  fire('ui-agent-message-text', {bubble: draft, text: 'Two things happened.', done: true, folded: true});
  readCalls[0].onDone(true); // read aloud stops it, as an end
  var revision = bubble();
  fire('ui-agent-message-text', {bubble: revision, text: 'Three things happened.', done: true});
  await sleep(5);
  check('the revision is read as one', readCalls.length === 2 && readCalls[1].bubble === revision && readCalls[1].leadIn === 'Revised.');

  // Waiting its turn behind the revision, a reply struck is dropped unheard.
  var waiting = bubble();
  fire('ui-agent-message-text', {bubble: waiting, text: 'Also, one more.', done: true});
  fire('ui-agent-message-text', {bubble: waiting, text: 'Also, one more.', done: true, struck: true});
  decorators.forEach(function(d) { d({role: 'assistant', rawText: 'Also, one more.', wrap: waiting}); });
  readCalls[1].onDone(true);
  await sleep(5);
  check('a replaced reply not yet read is not read', readCalls.length === 2);

  // Heard, then struck: the next is a correction, and the word is said once.
  fire('ui-agent-message-text', {bubble: revision, text: 'Three things happened.', done: true, struck: true});
  var fixed = bubble();
  fire('ui-agent-message-text', {bubble: fixed, text: 'Only two, in fact.', done: true});
  await sleep(5);
  check('a struck reply that was heard makes the next a correction', readCalls.length === 3 && readCalls[2].leadIn === 'Correction.');
  readCalls[2].onDone(true);
  var after = bubble();
  fire('ui-agent-message-text', {bubble: after, text: 'Anything else?', done: true});
  await sleep(5);
  check('and only the next', readCalls.length === 4 && !readCalls[3].leadIn);
  process.exit(fail ? 1 : 0);
})();
`

func TestAReplacedReplyIsReadAsOne(t *testing.T) {
	runDictationHarness(t, dictationNode(t), dictationSetup+dictationReplacedReply)
}

// A reply to a dictated message is read while it is being written, not once
// it is finished: queued as its first text arrives.
func TestADictatedReplyIsQueuedAsItStarts(t *testing.T) {
	runDictationHarness(t, dictationNode(t), dictationSetup+dictationLiveReply)
}
