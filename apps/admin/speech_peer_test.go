package admin

// Speech settings when a PEER does the speaking. The endpoint, model and key
// come from the peer; the voice is chosen here, from the peer's own list.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/snugforge/kvlite"
)

// speechPeer stands up a serving instance offering caps and registers it.
func speechPeer(t *testing.T, caps ...string) RemotePeer {
	t.Helper()
	prevDB, prevCfg := RootDB, media.GetSpeechConfig()
	t.Cleanup(func() { RootDB = prevDB; media.SetSpeechConfig(prevCfg) })
	RootDB = &DBase{Store: kvlite.MemStore()}
	// The serving instance speaks with a connector of its own.
	media.SetSpeechConfig(media.SpeechConfig{Enabled: true, Provider: "voice", Model: "kokoro"})

	pk, err := MintPeerKey("consumer", caps, 0)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/peer/manifest", HandlePeerManifest)
	mux.HandleFunc("/api/peer/v1/token", HandlePeerToken)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p, err := SaveRemotePeer(t.Context(), "gpu-box", srv.URL, pk.Key)
	if err != nil {
		t.Fatalf("add peer: %v", err)
	}
	return p
}

func TestSpeechFormShowsThePeerPicker(t *testing.T) {
	speechPeer(t, PeerCapSpeech)

	fields := speechFormFields()
	provider, ok := findField(fields, "provider")
	if !ok {
		t.Fatal("a peer offers speech but the provider dropdown is absent")
	}
	if got := choicesOf(t, provider, "speech.synthesize"); len(got) != 1 || got[0].Value != PeerProviderValue("gpu-box") {
		t.Errorf("dropdown should offer the peer alone, got %+v", got)
	}
	for _, name := range []string{"endpoint", "model", "api_key"} {
		if _, ok := findField(fields, name); ok {
			t.Errorf("field %q is on the speech form: it is the connector's or the peer's", name)
		}
	}
	if f, _ := findField(fields, "voice"); f.ShowWhen != "provider:!none" {
		t.Errorf("the voice is chosen here for a peer too, got ShowWhen %q", f.ShowWhen)
	}
}

func TestSpeechFormHidesAPeerWithoutTheGrant(t *testing.T) {
	speechPeer(t, PeerCapTranscribe)
	if f, _ := findField(speechFormFields(), "provider"); len(choicesOf(t, f, "speech.synthesize")) != 0 {
		t.Error("a peer that does not offer speech is being offered as a speech provider")
	}
	for _, f := range speechFormFields() {
		if strings.Contains(f.ShowWhen, "provider:") && f.ShowWhen != "provider:!none" {
			t.Errorf("with no picker, field %q must not wait on one: %q", f.Field, f.ShowWhen)
		}
	}
}

// What the form posts with a peer picked: enabled, a provider and a voice.
func TestResolveFillsASpeechConfigWhoseFieldsWereHidden(t *testing.T) {
	p := speechPeer(t, PeerCapSpeech)

	got, err := ResolveSpeechProvider(media.SpeechConfig{Enabled: true, Voice: "am_adam"}, PeerProviderValue("gpu-box"))
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got.Endpoint != p.SpeechURL() || got.APIKey == "" || got.Model != "kokoro" || got.Voice != "am_adam" {
		t.Errorf("resolved = %+v, want the peer's endpoint, a credential, its model and the voice kept", got)
	}
}

// A peer's credential is not kept on disk in the search, embeddings,
// transcription or speech config: every read lays the peer's current one over
// the stored config, so the copy was a plain-text duplicate of a secret the
// peer's own record keeps encrypted. Any other provider's key is kept.
func TestAPeersCredentialIsNotStoredInAProviderConfig(t *testing.T) {
	p := speechPeer(t, PeerCapSpeech)
	if PeerCredential(p) == "" {
		t.Fatal("the test peer has no credential, so this proves nothing")
	}
	if got := storedKeyFor(PeerProviderValue("gpu-box"), PeerCredential(p)); got != "" {
		t.Errorf("a peer's credential would be stored: %q", got)
	}
	if got := storedKeyFor("voice", "connector-key"); got != "connector-key" {
		t.Errorf("a connector's key was dropped: %q", got)
	}
	got, err := ResolveSpeechProvider(media.SpeechConfig{Enabled: true, Voice: "am_adam"}, PeerProviderValue("gpu-box"))
	if err != nil {
		t.Fatal(err)
	}
	media.SetSpeechConfig(media.SpeechConfig{Enabled: true, Provider: got.Provider, Endpoint: got.Endpoint, Voice: got.Voice})
	if media.GetSpeechConfig().APIKey == "" {
		t.Error("read back without its key, the peer's credential was not laid over it")
	}
}
