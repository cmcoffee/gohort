package admin

import (
	"encoding/json"
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/snugforge/kvlite"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestSplitPeerApplianceScopeRefusesTwoOwners — a key reaching two people's
// machines is a permission nobody can describe in a sentence, and silently
// dropping half the selection is worse than saying no.
func TestSplitPeerApplianceScopeRefusesTwoOwners(t *testing.T) {
	if _, _, err := splitPeerApplianceScope([]string{"dale:a", "dana:b"}); err == nil {
		t.Fatal("a selection spanning two owners was accepted")
	} else if !strings.Contains(err.Error(), "dale") || !strings.Contains(err.Error(), "dana") {
		t.Errorf("error should name both owners: %v", err)
	}
}

// TestSplitPeerApplianceScopeDerivesTheOwner — the owner comes out of the
// selection, so the operator never sets it separately and cannot set it wrong.
func TestSplitPeerApplianceScopeDerivesTheOwner(t *testing.T) {
	owner, ids, err := splitPeerApplianceScope([]string{"dale:a", " dale:b ", "malformed", "", "dale:"})
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	if owner != "dale" {
		t.Errorf("owner = %q", owner)
	}
	if len(ids) != 2 || ids[0] != "a" || ids[1] != "b" {
		t.Errorf("ids = %v, want [a b]", ids)
	}
	owner, ids, err = splitPeerApplianceScope(nil)
	if err != nil || owner != "" || len(ids) != 0 {
		t.Errorf("empty selection = %q %v %v", owner, ids, err)
	}
}

// TestPeerKeyScopeValuesRoundTrips — the modal prefills from these, so a key
// whose stored scope renders back to something the checklist cannot match would
// silently show as ungranted and be cleared on the next save.
func TestPeerKeyScopeValuesRoundTrips(t *testing.T) {
	k := PeerKey{Owner: "dale", Appliances: []string{"a", "b"}}
	vals := peerKeyScopeValues(k)
	owner, ids, err := splitPeerApplianceScope(vals)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if owner != k.Owner || len(ids) != len(k.Appliances) {
		t.Errorf("round trip = %q %v, want %q %v", owner, ids, k.Owner, k.Appliances)
	}
	if len(peerKeyScopeValues(PeerKey{Appliances: []string{"a"}})) != 0 {
		t.Error("a key with no owner should render no selections")
	}
}

// A "checklist" field posts a JSON array, but a form the operator never touched
// can send the empty case as a bare string, a JSON-encoded string, or nothing.
// Mint rejects an empty capability list on purpose, so a decode that quietly
// produced nil would turn "I checked Embeddings" into "grant at least one
// capability" — an error naming the one thing the operator did do.
func TestDecodeCapsFieldAcceptsEveryShape(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"json array", `["embeddings","images"]`, []string{"embeddings", "images"}},
		{"single element", `["embeddings"]`, []string{"embeddings"}},
		{"json-encoded array in a string", `"[\"embeddings\"]"`, []string{"embeddings"}},
		{"comma separated string", `"embeddings, images"`, []string{"embeddings", "images"}},
		{"empty array", `[]`, nil},
		{"empty string", `""`, nil},
		{"absent", ``, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := decodeCapsField(json.RawMessage(c.in))
			if len(got) != len(c.want) {
				t.Fatalf("decoded %q → %q, want %q", c.in, got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Errorf("decoded %q → %q, want %q", c.in, got, c.want)
				}
			}
		})
	}
}

// The capability checklist must offer every capability core knows about. A
// capability added to core but missing here is ungrantable through the only UI
// that issues keys, which reads as the feature not existing.
func TestPeerCapOptionsCoverEveryCapability(t *testing.T) {
	opts := peerCapOptions()
	if len(opts) != len(PeerCapabilities()) {
		t.Fatalf("checklist offers %d capabilities, core defines %d", len(opts), len(PeerCapabilities()))
	}
	seen := map[string]ui.SelectOption{}
	for _, o := range opts {
		seen[o.Value] = o
	}
	for _, c := range PeerCapabilities() {
		o, ok := seen[c]
		if !ok {
			t.Errorf("capability %q has no checklist option", c)
			continue
		}
		if o.Label == "" || o.Help == "" {
			t.Errorf("capability %q needs a label and help text: %+v", c, o)
		}
	}
}

// Capabilities this instance will not answer must say so on their own option.
// Granting one silently does nothing, and an operator who checked a box is
// entitled to know that before they go looking for why the peer is refused.
//
// Two distinct reasons qualify, and the copy has to name whichever applies:
// NOT IMPLEMENTED (nothing the operator can do but wait) and NOTHING TO LEND
// (implemented, idle because of how this instance is configured, and fixable
// from the LLM settings page). Collapsing them into one message would tell an
// operator to wait for a feature they already have.
func TestUnservedCapabilitiesSaySoInTheUI(t *testing.T) {
	for _, o := range peerCapOptions() {
		lower := strings.ToLower(o.Help)
		unbuilt := strings.Contains(lower, "not implemented")
		idle := strings.Contains(lower, "nothing to lend")
		if PeerCapabilityServed(o.Value) && (unbuilt || idle) {
			t.Errorf("capability %q IS served but its help says otherwise: %q", o.Value, o.Help)
		}
		if !PeerCapabilityServed(o.Value) && !unbuilt && !idle {
			t.Errorf("capability %q will not be answered but its help does not say so: %q", o.Value, o.Help)
		}
	}
}

// walkSharing collects every form and table in the sharing surface, descending
// into Stacks — the sections group related components, so a direct type
// assertion on Section.Body finds nothing.
func walkSharing(t *testing.T) (forms map[string]ui.FormPanel, tables map[string]ui.Table) {
	t.Helper()
	forms, tables = map[string]ui.FormPanel{}, map[string]ui.Table{}
	var visit func(c ui.Component)
	visit = func(c ui.Component) {
		switch b := c.(type) {
		case ui.FormPanel:
			forms[b.Source] = b
		case ui.Table:
			tables[b.Source] = b
		case ui.Stack:
			for _, child := range b.Children {
				visit(child)
			}
		}
	}
	for _, sec := range peerSharingSections() {
		visit(sec.Body)
	}
	return forms, tables
}

// Every form's Source must differ from every table's Source. A FormPanel GETs
// its Source to load current values and POSTs that state back, so a form
// sharing an endpoint with a list loads an array and saves an array — which is
// exactly what happened:
//
//	Save failed: invalid JSON: json: cannot unmarshal array into Go value of
//	type struct { Label string; Caps json.RawMessage; RatePerM int }
//
// naming a struct the operator never saw, from a form they filled in correctly.
func TestNoFormSharesASourceWithAList(t *testing.T) {
	forms, tables := walkSharing(t)
	if len(forms) == 0 || len(tables) == 0 {
		t.Fatal("expected forms and tables in the sharing surface")
	}
	for src := range forms {
		if _, clash := tables[src]; clash {
			t.Errorf("a form and a table share the source %q — the form will load the list and post it back", src)
		}
	}
	// Each form must refresh the list its writes affect, since splitting the
	// endpoints means that no longer happens on its own.
	pairs := map[string]string{
		"api/peer-keys/mint": "api/peer-keys",
		"api/peers/add":      "api/peers",
	}
	for formSrc, listSrc := range pairs {
		f, ok := forms[formSrc]
		if !ok {
			t.Errorf("no form at %q", formSrc)
			continue
		}
		var found bool
		for _, inv := range f.Invalidate {
			if inv == listSrc {
				found = true
			}
		}
		if !found {
			t.Errorf("form %q does not invalidate %q, so a new record will not appear", formSrc, listSrc)
		}
	}
}

// The blank record the mint form loads must decode into the same shape the mint
// handler accepts — that round trip IS the contract, and it is what broke.
func TestMintFormLoadsTheShapeItSaves(t *testing.T) {
	var blank struct {
		Label    string          `json:"label"`
		Caps     json.RawMessage `json:"caps"`
		RatePerM int             `json:"rate_per_min"`
	}
	if err := json.Unmarshal([]byte(`{"label":"","caps":[],"models":[],"rate_per_min":0}`), &blank); err != nil {
		t.Fatalf("the blank record the form loads does not decode as a mint request: %v", err)
	}
	if caps := decodeCapsField(blank.Caps); len(caps) != 0 {
		t.Errorf("blank caps decoded to %q, want empty", caps)
	}
	// And every field the form declares must exist in that blank record, or it
	// loads as undefined and posts back something the handler ignores.
	var record map[string]any
	json.Unmarshal([]byte(`{"label":"","caps":[],"models":[],"rate_per_min":0}`), &record)
	forms, _ := walkSharing(t)
	mint, ok := forms["api/peer-keys/mint"]
	if !ok {
		t.Fatal("no mint form at api/peer-keys/mint")
	}
	for _, f := range mint.Fields {
		if f.Type == "header" {
			continue
		}
		if _, ok := record[f.Field]; !ok {
			t.Errorf("form field %q is absent from the blank record the form loads", f.Field)
		}
	}
}

// The table has to render the fields the row JSON actually carries — a column
// bound to a field that is never emitted shows an empty cell forever, and it is
// the kind of miss nothing else catches.
func TestPeerKeyTableColumnsMatchTheRowShape(t *testing.T) {
	var row map[string]any
	b, _ := json.Marshal(peerKeyRow{ID: "x", Label: "mac", Caps: []string{"embeddings"}})
	json.Unmarshal(b, &row)

	_, tables := walkSharing(t)
	table, found := tables["api/peer-keys"]
	if !found {
		t.Fatal("no keys table in the sharing surface")
	}
	for _, c := range table.Columns {
		if _, ok := row[c.Field]; !ok {
			t.Errorf("column %q is bound to a field the row JSON does not carry", c.Field)
		}
	}
	if _, ok := row[table.RowKey]; !ok {
		t.Errorf("RowKey %q is not present in the row JSON", table.RowKey)
	}
	// The enabled toggle drives revocation; if its field vanished the control
	// would silently stop reflecting state.
	for _, ra := range table.RowActions {
		if ra.Type == "toggle" {
			if _, ok := row[ra.Field]; !ok {
				t.Errorf("toggle bound to %q, which the row JSON does not carry", ra.Field)
			}
		}
	}
}

// Same binding check for the peers table. Status carries the probe's error
// verbatim, which is the column that actually earns its place — a peer whose
// key was revoked should say so here, not look healthy until an embed fails.
func TestPeersTableColumnsMatchTheRowShape(t *testing.T) {
	var row map[string]any
	b, _ := json.Marshal(peerRow{Name: "gpu-box", Caps: []string{"embeddings"}})
	json.Unmarshal(b, &row)

	_, tables := walkSharing(t)
	table, found := tables["api/peers"]
	if !found {
		t.Fatal("no peers table in the sharing surface")
	}
	for _, c := range table.Columns {
		if _, ok := row[c.Field]; !ok {
			t.Errorf("column %q is bound to a field the row JSON does not carry", c.Field)
		}
	}
	if _, ok := row[table.RowKey]; !ok {
		t.Errorf("RowKey %q is not present in the row JSON", table.RowKey)
	}
}

// The peers in the Embeddings choice are the peers that lend embeddings, and
// nothing else: this instance has no embedder of its own to offer beside them.
func TestEmbeddingProviderOptionsAreThePeers(t *testing.T) {
	prev := RootDB
	t.Cleanup(func() { RootDB = prev })
	RootDB = nil // no peer store → no peers
	if opts := EmbeddingProviderOptions(); len(opts) != 0 {
		t.Fatalf("with no peers, offered %+v", opts)
	}
}

// findField returns a form field by name.
func findField(fields []ui.FormField, name string) (ui.FormField, bool) {
	for _, f := range fields {
		if f.Field == name {
			return f, true
		}
	}
	return ui.FormField{}, false
}

// With no connector or peer that embeds, "Embed with" holds the built-in
// embedder and "+ Add another...", which opens the templates for embedding.
// The endpoint, model and key are the connector's, never fields here.
func TestEmbeddingFormOffersTheBuiltinWithNothingElseToPick(t *testing.T) {
	prev := RootDB
	t.Cleanup(func() { RootDB = prev })
	RootDB = nil // no peer or connector store

	fields := embeddingFormFields()
	if f, ok := findField(fields, "provider"); !ok || len(choicesOf(t, f, "embed.text")) != 1 || choicesOf(t, f, "embed.text")[0].Value != EmbeddingProviderBuiltin {
		t.Errorf("with nothing to pick: %+v", f)
	}
	for _, name := range []string{"endpoint", "model", "api_key"} {
		if _, ok := findField(fields, name); ok {
			t.Errorf("field %q is on the embeddings form: it is the connector's", name)
		}
	}
}

// The paired case: register a peer and the dropdown comes back, offering the
// built-in, the connector that embeds here and the peer. Testing only the empty case would
// let a change that drops the dropdown pass while breaking peer selection.
func TestEmbeddingFormShowsTheProviderPickerWithAPeer(t *testing.T) {
	prevDB, prevAuth, prevCfg := RootDB, AuthDB, GetEmbeddingConfig()
	t.Cleanup(func() { RootDB, AuthDB = prevDB, prevAuth; SetEmbeddingConfig(prevCfg) })
	RootDB = &DBase{Store: kvlite.MemStore()}
	auth := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return auth }

	// This instance's embedder, for the manifest's dimension probe.
	embedder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[{"embedding":[0.1,0.2]}]}`))
	}))
	defer embedder.Close()
	embedConnector(t, "embeddings", embedder.URL, "nomic-embed-text")

	pk, err := MintPeerKey("consumer", []string{PeerCapEmbeddings}, 0)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/peer/manifest", HandlePeerManifest)
	// Exchange is mandatory now, so a fake peer that does not serve the token
	// endpoint is not a peer any client can pair with — the same 404 a real
	// instance on an older build would answer with.
	mux.HandleFunc("/api/peer/v1/token", HandlePeerToken)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	if _, err := SaveRemotePeer(t.Context(), "gpu-box", srv.URL, pk.Key); err != nil {
		t.Fatalf("add peer: %v", err)
	}

	fields := embeddingFormFields()
	provider, ok := findField(fields, "provider")
	if !ok {
		t.Fatal("a peer is registered but the provider dropdown is absent")
	}
	var values []string
	for _, o := range choicesOf(t, provider, "embed.text") {
		values = append(values, o.Value)
	}
	if strings.Join(values, ",") != "builtin,embeddings,peer:gpu-box" {
		t.Errorf("provider dropdown should offer the built-in, the connector and the peer, got %v", values)
	}
}

// --- the secret is shown once ------------------------------------------------

// A key the table can display is a key sitting in a JSON response, a browser
// cache and every proxy log between here and there. Since a code is spent at
// pairing there is nothing current to show anyway — so the row payload must not
// carry it, and no column may bind to it.
func TestTheKeyIsNeverInTheKeysList(t *testing.T) {
	prev := RootDB
	t.Cleanup(func() { RootDB = prev })
	RootDB = &DBase{Store: kvlite.MemStore()}

	pk, err := MintPeerKey("app-box", []string{PeerCapEmbeddings}, 0)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	b, _ := json.Marshal(peerKeyRows())
	body := string(b)
	if strings.Contains(body, pk.Key) {
		t.Error("the keys list carries the secret — it is shown once, at issue, and never again")
	}
	if strings.Contains(body, `"key"`) {
		t.Errorf("the row shape still has a key field: %s", body)
	}
	// And the state it shows instead has to distinguish a code nobody has used
	// from one already spent: the difference between "not connected yet" and
	// "somebody else may have this".
	if !strings.Contains(body, "Not connected yet") {
		t.Errorf("an unspent key does not say so: %s", body)
	}

	_, tables := walkSharing(t)
	keys, ok := tables["api/peer-keys"]
	if !ok {
		t.Fatal("the keys table is not in the sharing surface")
	}
	for _, c := range keys.Columns {
		if c.Field == "key" {
			t.Error("a column still binds to the key")
		}
	}
}

// The other half of re-issue. A peer key is spent at pairing and dies when the
// far side re-issues it, so "Re-check failed" is most often answered by a new
// code — and Forget is not an equivalent path: it drops the image backends the
// peer contributed on the way past.
func TestThePeersTableCanTakeANewKey(t *testing.T) {
	_, tables := walkSharing(t)
	peers, ok := tables["api/peers"]
	if !ok {
		t.Fatal("the peers table is not in the sharing surface")
	}
	var found bool
	for _, a := range peers.RowActions {
		if strings.Contains(strings.ToLower(a.Label), "update key") {
			found = true
		}
	}
	if !found {
		t.Error("a peer whose key was re-issued can only be recovered by forgetting and re-adding it")
	}
}

// Every capability reads as the same thing on both ends. The lending end used
// to offer "Run commands (...)" while the borrowing end printed "exec", so an
// operator auditing what they had just connected saw a slug and had to remember
// which friendly sentence it was.
func TestCapabilitiesReadTheSameOnBothEnds(t *testing.T) {
	for _, c := range PeerCapabilities() {
		short := peerCapShortLabel(c)
		if short == c {
			t.Errorf("capability %q has no human label — it renders as a storage slug in the pills", c)
		}
	}
	// An unknown slug survives, because Offers is filled from the far side's
	// manifest and a newer build may name something this one has never heard of.
	if got := peerCapShortLabel("something-new"); got != "something-new" {
		t.Errorf("an unknown capability rendered as %q, want it passed through", got)
	}
}

// Each peer action answers only at its own path. "no such peer" is the
// forget handler answering, so it must come only from a DELETE of the peer
// itself, never from one aimed at its key; an action nobody serves is a
// wrong address, not a wrong method.
func TestAPeerIsForgottenOnlyAtItsOwnPath(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "root", "pw", true)
	prevAuth := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prevAuth })
	token := AuthCreateSession(db, "root")
	a := &AdminApp{db: db}
	mux := http.NewServeMux()
	a.RegisterRoutes(mux, "")
	do := func(method, path string) (int, string) {
		r := httptest.NewRequest(method, path, nil)
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: token})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := do("DELETE", "/api/peers/gpu-box"); code != http.StatusNotFound || !strings.Contains(body, "no such peer") {
		t.Errorf("DELETE of the peer did not reach forget: %d %s", code, body)
	}
	for _, p := range []string{"/api/peers/gpu-box/key", "/api/peers/gpu-box/refresh", "/api/peers/gpu-box/anything"} {
		if code, body := do("DELETE", p); strings.Contains(body, "no such peer") {
			t.Errorf("DELETE %s reached forget: %d %s", p, code, body)
		}
	}
	if code, _ := do("GET", "/api/peers/gpu-box/bogus"); code != http.StatusNotFound {
		t.Errorf("an unknown action answered %d, want 404", code)
	}
	if code, _ := do("GET", "/api/peers/gpu-box/refresh"); code != http.StatusMethodNotAllowed {
		t.Errorf("refresh by GET answered %d, want 405", code)
	}
}

// A peer whose key lends its address has a Relay switch. On, it makes and
// approves the relay through that peer, so a bot or webhook may choose it;
// off, or forgetting the peer, removes it. A peer that does not lend its
// address shows no switch and cannot be switched on.
func TestThePeerRelaySwitch(t *testing.T) {
	prevDB, prevAuth := RootDB, AuthDB
	t.Cleanup(func() { RootDB, AuthDB = prevDB, prevAuth })
	RootDB = &DBase{Store: kvlite.MemStore()}
	auth := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return auth }

	mux := http.NewServeMux()
	mux.HandleFunc("/api/peer/manifest", HandlePeerManifest)
	mux.HandleFunc("/api/peer/v1/token", HandlePeerToken)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	lends, err := MintPeerKey("consumer", []string{PeerCapRelay}, 0)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := MintPeerKey("consumer2", []string{PeerCapEmbeddings}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SaveRemotePeer(t.Context(), "edge", srv.URL, lends.Key); err != nil {
		t.Fatalf("add peer: %v", err)
	}
	if _, err := SaveRemotePeer(t.Context(), "gpu-box", srv.URL, plain.Key); err != nil {
		t.Fatalf("add peer: %v", err)
	}
	row := func(name string) peerRow {
		for _, r := range peerRows() {
			if r.Name == name {
				return r
			}
		}
		t.Fatalf("no row for %s", name)
		return peerRow{}
	}
	if !row("edge").CanRelay || row("edge").Relay || row("gpu-box").CanRelay {
		t.Fatalf("the switch shows on the wrong peers: %+v %+v", row("edge"), row("gpu-box"))
	}

	a := &AdminApp{db: auth}
	call := func(name string, on bool) error {
		r := httptest.NewRequest("POST", "/api/peers/"+name+"/relay", nil)
		_, err := a.handlePeerRelay(&jsonapi.Call{R: r, User: "admin"}, struct {
			Relay bool `json:"relay"`
		}{on})
		return err
	}
	if err := call("gpu-box", true); err == nil {
		t.Error("a peer that does not lend its address was switched on")
	}
	if err := call("edge", true); err != nil {
		t.Fatalf("switching on: %v", err)
	}
	conn, ok := relayThrough("edge")
	if !ok || !conn.Approved || !row("edge").Relay {
		t.Fatalf("on, there is no approved relay: %+v", conn)
	}
	if !strings.Contains(row("edge").Status, "relay") {
		t.Errorf("the status does not say how the relay is doing: %q", row("edge").Status)
	}
	if err := call("edge", true); err != nil {
		t.Errorf("switching on twice: %v", err)
	}
	if err := call("edge", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := relayThrough("edge"); ok {
		t.Error("off, the relay is still there")
	}

	// Forgetting the peer takes its relay with it.
	if err := call("edge", true); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("DELETE", "/api/peers/edge", nil)
	if _, err := a.handlePeerForget(&jsonapi.Call{R: r, User: "admin"}, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := relayThrough("edge"); ok {
		t.Error("a forgotten peer's relay is left behind")
	}
}
