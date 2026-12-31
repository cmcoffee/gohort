package core

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestToolArgsSurviveGobForAnythingJSONCanProduce. kvlite stores records with
// gob, and gob refuses to encode a concrete type inside an interface field
// unless that type is registered. A monitor's ToolArgs, a trigger's ToolArgs
// and a turn's tool trace are all map[string]any filled from an LLM's tool
// call — that is, from decoded JSON — so every shape encoding/json produces
// has to round-trip.
//
// It matters more than a save that fails: DBase.Set hands the error to
// Critical, which exits. An unregistered shape in a tool argument would not
// lose a record, it would take the deployment down.
func TestToolArgsSurviveGobForAnythingJSONCanProduce(t *testing.T) {
	var decoded map[string]any
	if err := json.Unmarshal([]byte(`{
		"s": "x", "n": 1.5, "b": true, "z": null,
		"nested": {"deep": {"deeper": [1, "two", false, null]}},
		"list": [{"a": 1}, ["b"], "c"]
	}`), &decoded); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(EventMonitor{Name: "m", Owner: "u", ToolArgs: decoded}); err != nil {
		t.Fatalf("a monitor carrying ordinary JSON tool args cannot be saved: %v\n"+
			"register the missing shape in the init() in watcher.go — a save that fails here EXITS the process", err)
	}
	var out EventMonitor
	if err := gob.NewDecoder(&buf).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	nested, _ := out.ToolArgs["nested"].(map[string]any)
	deep, _ := nested["deep"].(map[string]any)
	if got, ok := deep["deeper"].([]any); !ok || len(got) != 4 || got[1] != "two" {
		t.Errorf("a nested argument did not survive the round trip: %#v", out.ToolArgs["nested"])
	}
}

// ProbeMonitorValue reads a value the way the monitor would and says whether
// it would fire now, saving nothing; a value that cannot be compared says so.
func TestProbeMonitorValueReadsWithoutArming(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"result":[{"price":"142.5"}]}`))
	}))
	defer srv.Close()
	ctx := context.Background()
	v, fires, err := ProbeMonitorValue(ctx, "", srv.URL, "result.0.price", "", "<", "150")
	if err != nil || v != "142.5" || !fires {
		t.Errorf("below the line: %q %v %v", v, fires, err)
	}
	if _, fires, _ := ProbeMonitorValue(ctx, "", srv.URL, "result.0.price", "", ">", "150"); fires {
		t.Error("fired on a comparison that does not hold")
	}
	if v, fires, err := ProbeMonitorValue(ctx, "", srv.URL, "result.0.price", "", "", ""); err != nil || fires || v != "142.5" {
		t.Errorf("with no comparison it reads the value only: %q %v %v", v, fires, err)
	}
	if _, _, err := ProbeMonitorValue(ctx, "", srv.URL, "result.0.price", "", "<", "cheap"); err == nil {
		t.Error("a value that cannot be compared was not said")
	}
	if len(ListEventMonitors(RootDB, "u")) != 0 {
		t.Error("a probe saved a monitor")
	}
}

// A standing poll through a key that asks before writes may make a write the
// owner listed as a read (a search sent as a POST), and no other.
func TestAPollMakesAListedReadThroughAKeyThatAsksBeforeWrites(t *testing.T) {
	s := reachFixture(t)
	if err := s.Save(SecureCredential{Name: "tracker", Type: SecureCredBearer, BaseURL: "https://tracker.invalid", ConfirmWrites: true}, "k"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetReadCalls("", "tracker", []string{"POST /search"}); err != nil {
		t.Fatal(err)
	}
	sess := &ToolSession{Username: "root"}
	_, err := invokeCredentialPoll(sess, "call_tracker", map[string]any{"url": "https://tracker.invalid/issue", "method": "POST", "body": "{}"})
	if err == nil || !strings.Contains(err.Error(), "asks before") {
		t.Errorf("a write nobody listed was polled: %v", err)
	}
	// The listed read gets past the ask; nothing answers at .invalid, so it
	// fails there instead.
	_, err = invokeCredentialPoll(sess, "call_tracker", map[string]any{"url": "https://tracker.invalid/search", "method": "POST", "body": "{}"})
	if err != nil && strings.Contains(err.Error(), "asks before") {
		t.Errorf("a listed read was refused as a write: %v", err)
	}
}

// A probe has a monitor's reach: this network included.
func TestAProbeReachesThisNetwork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`ok`)) }))
	defer srv.Close()
	if v, _, err := ProbeMonitorValue(context.Background(), "", srv.URL, "", "", "", ""); err != nil || v != "ok" {
		t.Errorf("a probe on this network: %q %v", v, err)
	}
}
