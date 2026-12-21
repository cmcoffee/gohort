package admin

// Resource sharing — the admin surface for lending this instance's
// infrastructure to another gohort instance.
//
// A peer key is minted here, granted a capability allowlist, and pasted into
// the OTHER instance's config. It is not a user account and cannot become one
// (see core/peer_key.go); everything this page can do is issue, scope, revoke
// and delete grants.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

// peerKeyRow is one row of the keys table. Separate from core's PeerKey so the
// table gets display-shaped fields (enabled rather than disabled, so the toggle
// reads the way an operator expects) without those leaking into the stored
// record.
type peerKeyRow struct {
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Caps     []string `json:"caps"`
	Enabled  bool     `json:"enabled"`
	RatePerM int      `json:"rate_per_min"`
	Created  string   `json:"created"`
	LastSeen string   `json:"last_seen"`
	Calls    int64    `json:"calls"`
	// There is deliberately NO Key field. The secret is shown once, when it is
	// minted or re-issued, and never again — so it must not travel in the list
	// payload either. A column an operator cannot read is still a secret sitting
	// in a JSON response, in a browser cache, and in whatever proxy log is
	// between the two.
	//
	// Paired takes its place: the code's STATE is what the table can honestly
	// report. Empty means nobody has connected with it yet; a timestamp means it
	// was spent and this peer is running on rotating tokens.
	// No omitempty: the table binds a column to this field, and a key the row
	// JSON omits reads to the renderer as a column bound to nothing.
	Paired string `json:"paired"`
	// Status renders that same fact as a sentence, because "empty" is not a
	// state anybody reads correctly in a column of timestamps.
	Status string `json:"status"`
}

// peerKeyRows renders the issued keys for the table.
func peerKeyRows() []peerKeyRow {
	keys := ListPeerKeys()
	rows := make([]peerKeyRow, 0, len(keys))
	for _, k := range keys {
		status := "Not connected yet: the code is still unspent"
		if strings.TrimSpace(k.Paired) != "" {
			status = "Paired: running on rotating tokens"
		}
		if since, n, ok := PeerRelayConnected(k.ID); ok {
			status += fmt.Sprintf("; relay connected since %s, %d relayed", since.Format("Jan 2 15:04"), n)
		}
		if k.Disabled {
			status = "Disabled"
		}
		rows = append(rows, peerKeyRow{
			ID: k.ID, Label: k.Label, Caps: peerKeyGrantLabels(k),
			Enabled: !k.Disabled, RatePerM: k.RatePerM,
			Created: k.Created, LastSeen: k.LastSeen, Calls: k.Calls,
			Paired: k.Paired, Status: status,
		})
	}
	return rows
}

// handlePeerKeys serves the collection listing that backs the table.
//
// GET only, and separate from minting on purpose. A FormPanel GETs its Source
// to load current values and POSTs that same state back, so pointing the mint
// form here made it load the LIST — an array — and post the array as the new
// key. The save failed with a decode error naming a struct the operator never
// saw. A read endpoint whose shape is a list cannot also be a form's source.
func (a *AdminApp) handlePeerKeys(c *jsonapi.Call) (any, error) {
	return peerKeyRows(), nil
}

// peerKeyMintForm is the blank record the mint form loads, not the key list.
// The form posts back whatever it loaded, so what it loads has to be the shape
// it saves.
func (a *AdminApp) peerKeyMintForm(c *jsonapi.Call) (any, error) {
	return json.RawMessage(`{"label":"","caps":[],"models":[],"rate_per_min":0}`), nil
}

// handlePeerKeyMint issues a key from the mint form.
func (a *AdminApp) handlePeerKeyMint(c *jsonapi.Call, req struct {
	Label    string          `json:"label"`
	Caps     json.RawMessage `json:"caps"`
	Models   json.RawMessage `json:"models"`
	RatePerM int             `json:"rate_per_min"`
}) (any, error) {
	// A "checklist" field saves as a JSON array, but a form that has never
	// been touched can send a string or nothing at all. Accept every shape
	// rather than rejecting a mint over the encoding of an empty list.
	caps := decodeCapsField(req.Caps)
	pk, err := MintPeerKey(req.Label, caps, req.RatePerM)
	if err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	// Which models an Inference grant lends, when it is limited. Set after
	// the mint, so a list that is refused takes the key with it rather than
	// leaving one that lends more than was asked.
	if tiers := decodeCapsField(req.Models); len(tiers) > 0 {
		limited, terr := SetPeerKeyTiers(pk.ID, tiers)
		if terr != nil {
			DeletePeerKey(pk.ID)
			return nil, jsonapi.BadRequest(terr.Error())
		}
		pk = limited
	}
	// Never the key: the log is read by every administrator.
	RecordActivity(c.R, activity.Peer, c.User, "issued a peer key for "+pk.Label)
	return map[string]any{
		"ok":      true,
		"id":      pk.ID,
		"key":     pk.Key,
		"label":   pk.Label,
		"message": "Key minted for " + pk.Label + ". This is the only time it is shown.",
	}, nil
}

// decodeCapsField normalizes the capability list out of a checklist field,
// which may arrive as a JSON array, a JSON-encoded string holding an array, or
// a bare comma-separated string.
func decodeCapsField(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var arr []string
	if err := json.Unmarshal(raw, &arr); err == nil {
		return arr
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil
		}
		if err := json.Unmarshal([]byte(s), &arr); err == nil {
			return arr
		}
		var out []string
		for _, part := range strings.Split(s, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	return nil
}

// peerKeyRoutes serves one key: GET returns it (for the Grants modal to
// prefill), PUT toggles enabled OR re-grants capabilities, DELETE removes it.
//
// A trailing segment names an ACTION on the key rather than a field of it.
// Re-pairing is not an edit to a value the table shows — it replaces the
// secret and revokes what was issued against it — so it gets a verb of its
// own instead of another optional field on the PUT body.
func (a *AdminApp) peerKeyRoutes() http.HandlerFunc {
	one := jsonapi.Methods{
		"GET":    jsonapi.Get(a.db, a.handlePeerKeyOne, a.gate()),
		"PUT":    jsonapi.Put(a.db, a.handlePeerKeyEdit, a.gate()),
		"PATCH":  jsonapi.Patch(a.db, a.handlePeerKeyEdit, a.gate()),
		"POST":   jsonapi.Post(a.db, a.handlePeerKeyEdit, a.gate()),
		"DELETE": jsonapi.Delete(a.db, a.handlePeerKeyDelete, a.gate()),
	}
	repairs := jsonapi.Methods{
		"POST": jsonapi.Post(a.db, a.handlePeerKeyRepair, a.gate()),
		"PUT":  jsonapi.Put(a.db, a.handlePeerKeyRepair, a.gate()),
	}
	return func(w http.ResponseWriter, r *http.Request) {
		switch _, action := peerKeyInPath(r); action {
		case "":
			one.Serve(w, r)
		case "repair":
			repairs.Serve(w, r)
		default:
			http.Error(w, "unknown action "+action, http.StatusNotFound)
		}
	}
}

// peerKeyInPath is the key id /api/peer-keys/{id}[/{action}] names, and the
// action.
func peerKeyInPath(r *http.Request) (id, action string) {
	id = strings.TrimPrefix(r.URL.Path, "/api/peer-keys/")
	if i := strings.IndexByte(id, '/'); i >= 0 {
		id, action = id[:i], strings.Trim(id[i+1:], "/")
	}
	return id, action
}

// peerKeyID is the key id the path names, which it must.
func peerKeyID(c *jsonapi.Call) (string, error) {
	id, _ := peerKeyInPath(c.R)
	if id == "" {
		return "", jsonapi.BadRequest("missing key id")
	}
	return id, nil
}

// handlePeerKeyOne is one key, for the Grants modal to prefill from: the
// same shape the PUT accepts.
func (a *AdminApp) handlePeerKeyOne(c *jsonapi.Call) (any, error) {
	id, err := peerKeyID(c)
	if err != nil {
		return nil, err
	}
	for _, k := range ListPeerKeys() {
		if k.ID == id {
			return map[string]any{
				"id": k.ID, "label": k.Label, "caps": k.Caps,
				"models":     append([]string{}, k.Tiers...),
				"appliances": peerKeyScopeValues(k),
			}, nil
		}
	}
	return nil, jsonapi.NotFound("no such key")
}

// peerKeyEditBody is a peer key edit: only what it names changes.
type peerKeyEditBody struct {
	Enabled    *bool     `json:"enabled"`
	Caps       *[]string `json:"caps"`
	Models     *[]string `json:"models"`
	Owner      *string   `json:"owner"`
	Appliances *[]string `json:"appliances"`
}

// handlePeerKeyEdit changes one key. Two different edits share this verb: the
// row toggle sends {"enabled":bool}, the Grants modal sends {"caps":[...]}.
// Dispatch on which one is present rather than on the method, so neither has
// to know about the other.
func (a *AdminApp) handlePeerKeyEdit(c *jsonapi.Call, req *peerKeyEditBody) (any, error) {
	if req == nil {
		req = &peerKeyEditBody{}
	}
	id, err := peerKeyID(c)
	if err != nil {
		return nil, err
	}
	if req.Enabled == nil && req.Caps == nil && req.Models == nil && req.Owner == nil && req.Appliances == nil {
		return nil, jsonapi.BadRequest("expected {\"enabled\": bool}, {\"caps\": [...]}, or {\"owner\", \"appliances\"}")
	}
	if req.Caps != nil {
		pk, cerr := SetPeerKeyCaps(id, *req.Caps)
		if cerr != nil {
			return nil, jsonapi.BadRequest(cerr.Error())
		}
		adminChange(c.R, activity.Peer, "re-granted peer key %q: %s",
			pk.Label, strings.Join(pk.Caps, ", "))
	}
	if req.Models != nil {
		pk, terr := SetPeerKeyTiers(id, *req.Models)
		if terr != nil {
			return nil, jsonapi.BadRequest(terr.Error())
		}
		adminChange(c.R, activity.Peer, "peer key %q lends: %s", pk.Label, peerKeyModelsLabel(pk))
	}
	// Scope — whose appliances, and which. Sent together by the Grants
	// modal: setting one without the other would leave a key naming
	// machines with nobody to run as, or an owner reaching nothing.
	if req.Owner != nil || req.Appliances != nil {
		owner, apps := "", []string{}
		if req.Owner != nil {
			owner = *req.Owner
		}
		if req.Appliances != nil {
			// The checklist carries "<user>:<id>" values, so the owner
			// comes out of the selection rather than being asked for
			// separately — see peerApplianceScopeOptions.
			derived, ids, derr := splitPeerApplianceScope(*req.Appliances)
			if derr != nil {
				return nil, jsonapi.BadRequest(derr.Error())
			}
			apps = ids
			if derived != "" {
				owner = derived
			}
		}
		pk, serr := SetPeerKeyScope(id, owner, apps)
		if serr != nil {
			return nil, jsonapi.BadRequest(serr.Error())
		}
		adminChange(c.R, activity.Peer, "scoped peer key %q to owner=%q over %d appliance(s)",
			pk.Label, pk.Owner, len(pk.Appliances))
	}
	if req.Enabled != nil {
		if !SetPeerKeyDisabled(id, !*req.Enabled) {
			return nil, jsonapi.NotFound("no such key")
		}
		RecordActivity(c.R, activity.Peer, c.User, map[bool]string{true: "enabled", false: "disabled"}[*req.Enabled]+" the peer key "+id)
	}
	return map[string]bool{"ok": true}, nil
}

// handlePeerKeyDelete removes one key.
func (a *AdminApp) handlePeerKeyDelete(c *jsonapi.Call, _ struct{}) (any, error) {
	id, err := peerKeyID(c)
	if err != nil {
		return nil, err
	}
	if !DeletePeerKey(id) {
		return nil, jsonapi.NotFound("no such key")
	}
	RecordActivity(c.R, activity.Peer, c.User, "removed the peer key "+id)
	return map[string]bool{"ok": true}, nil
}

// handlePeerKeyRepair replaces one key's secret, revoking what was issued
// against the old one, and shows the new secret this once.
func (a *AdminApp) handlePeerKeyRepair(c *jsonapi.Call, _ struct{}) (any, error) {
	id, err := peerKeyID(c)
	if err != nil {
		return nil, err
	}
	pk, rerr := RepairPeerKey(id)
	if rerr != nil {
		return nil, jsonapi.BadRequest(rerr.Error())
	}
	adminChange(c.R, activity.Peer, "re-paired peer key %q", pk.Label)
	return map[string]any{"ok": true, "key": pk.Key}, nil
}

// --- consuming side: peers this instance borrows FROM -----------------------

// peerRow is one row of the peers table.
type peerRow struct {
	Name        string   `json:"name"`
	Instance    string   `json:"instance"`
	BaseURL     string   `json:"base_url"`
	Caps        []string `json:"caps"`
	EmbedModel  string   `json:"embed_model"`
	Backends    int      `json:"backends"`
	Status      string   `json:"status"`
	LastChecked string   `json:"last_checked"`
	// CanRelay shows the Relay switch: its key lends its address, or a relay
	// through it is already set. Relay is whether one is on.
	CanRelay bool `json:"can_relay"`
	Relay    bool `json:"relay"`
}

// relayThrough is the peer relay connector through peer, if one is set:
// made by the Relay switch, or by the assistant before the switch existed.
func relayThrough(peer string) (Connector, bool) {
	for _, c := range ListConnectors(RootDB) {
		if c.Kind != PeerRelayConnectorKind {
			continue
		}
		var s PeerRelaySpec
		if json.Unmarshal(c.Spec, &s) == nil && strings.EqualFold(strings.TrimSpace(s.Peer), peer) {
			return c, true
		}
	}
	return Connector{}, false
}

// relayStatus is how a peer's relay is doing, for its Status.
func relayStatus(c Connector) string {
	if addr, up := PeerRelayAddress(c.Name); up {
		return "relay connected: webhooks reach this site at " + addr
	}
	if c.LastError != "" {
		return "relay not connected: " + c.LastError
	}
	return "relay waiting to connect"
}

// peerRows renders registered peers for the table.
func peerRows() []peerRow {
	peers := ListRemotePeers()
	rows := make([]peerRow, 0, len(peers))
	for _, p := range peers {
		status := "ok"
		if p.LastError != "" {
			// The error itself, not a flag: "unreachable" sends the operator
			// looking, where "did not recognize that key" answers it.
			status = p.LastError
		}
		row := peerRow{
			Name: p.Name, Instance: p.Instance, BaseURL: p.BaseURL, Caps: peerCapShortLabels(p.Caps),
			EmbedModel: p.EmbedModel, Backends: len(p.ImageConnectors),
			Status: status, LastChecked: p.LastChecked, CanRelay: p.Offers(PeerCapRelay),
		}
		if c, ok := relayThrough(p.Name); ok {
			row.CanRelay = true
			row.Relay = c.Approved
			if c.Approved {
				row.Status += "; " + relayStatus(c)
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// handlePeers lists registered peers (GET) — the table's source.
func (a *AdminApp) handlePeers(c *jsonapi.Call) (any, error) {
	return peerRows(), nil
}

// peerAddForm is the blank record the add-peer form loads. Same split as the
// mint form: a form's Source must return the shape it saves, never a list.
func (a *AdminApp) peerAddForm(c *jsonapi.Call) (any, error) {
	return json.RawMessage(`{"name":"","base_url":"","key":""}`), nil
}

// handlePeerAdd connects to a peer from the add-peer form.
func (a *AdminApp) handlePeerAdd(c *jsonapi.Call, req struct {
	Name    string `json:"name"`
	BaseURL string `json:"base_url"`
	Key     string `json:"key"`
}) (any, error) {
	p, err := SaveRemotePeer(c.R.Context(), req.Name, req.BaseURL, req.Key)
	if err != nil {
		// The probe's message is the useful one — it distinguishes an
		// unreachable host from a revoked key from a key that grants
		// nothing. Pass it through verbatim.
		return nil, jsonapi.BadRequest(err.Error())
	}
	RecordActivity(c.R, activity.Peer, c.User, "connected to the peer "+req.Name+" ("+p.Instance+")")
	return map[string]any{
		"ok": true,
		"message": "Connected to " + p.Instance + ". It offers: " + strings.Join(p.Caps, ", ") +
			". Pick it as a provider in the relevant capability's settings.",
	}, nil
}

// peerRoutes serves one peer: POST {name}/refresh re-probes it, {name}/key
// re-pairs it with a new key, and DELETE forgets it.
func (a *AdminApp) peerRoutes() http.HandlerFunc {
	forget := jsonapi.Delete(a.db, a.handlePeerForget, a.gate())
	refresh := jsonapi.Post(a.db, a.handlePeerRefresh, a.gate())
	relay := jsonapi.Post(a.db, a.handlePeerRelay, a.gate())
	key := jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.peerKeyForm, a.gate()),
		"POST": jsonapi.Post(a.db, a.handlePeerKeyUpdate, a.gate()),
	}
	// Each action answers only at its own path: a DELETE forgot the peer at
	// ANY path under it (/api/peers/x/key included), and an action nobody
	// serves read as a wrong method instead of a wrong address.
	return func(w http.ResponseWriter, r *http.Request) {
		_, action := peerInPath(r)
		switch {
		case action == "" && r.Method == http.MethodDelete:
			forget(w, r)
		case action == "refresh" && r.Method == http.MethodPost:
			refresh(w, r)
		case action == "relay" && r.Method == http.MethodPost:
			relay(w, r)
		case action == "key":
			key.Serve(w, r)
		case action == "" || action == "refresh" || action == "relay":
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		default:
			http.NotFound(w, r)
		}
	}
}

// peerInPath is the peer /api/peers/{name}[/{action}] names, and the action.
func peerInPath(r *http.Request) (name, action string) {
	name = strings.TrimPrefix(r.URL.Path, "/api/peers/")
	if i := strings.IndexByte(name, '/'); i >= 0 {
		name, action = name[:i], name[i+1:]
	}
	return name, action
}

// peerName is the peer the path names, which it must.
func peerName(c *jsonapi.Call) (string, error) {
	name, _ := peerInPath(c.R)
	if name == "" {
		return "", jsonapi.BadRequest("missing peer name")
	}
	return name, nil
}

// handlePeerRelay is the Relay switch on a peer's row: on, this site is
// reached through the peer's address (a peer relay connector, approved by
// the admin switching it on); off, it is not. Only a peer whose key lends
// its address can be switched on.
func (a *AdminApp) handlePeerRelay(c *jsonapi.Call, req struct {
	Relay bool `json:"relay"`
}) (any, error) {
	name, err := peerName(c)
	if err != nil {
		return nil, err
	}
	p, ok := GetRemotePeer(name)
	if !ok {
		return nil, jsonapi.NotFound("no such peer")
	}
	conn, has := relayThrough(name)
	if !req.Relay {
		if has {
			if err := DeleteConnector(RootDB, conn.Name); err != nil {
				return nil, jsonapi.BadRequest(err.Error())
			}
			RecordActivity(c.R, activity.Peer, c.User, "stopped relaying through the peer "+name)
		}
		return map[string]bool{"relay": false}, nil
	}
	if !p.Offers(PeerCapRelay) {
		return nil, jsonapi.BadRequest("the key from " + name + " does not lend its address: on that instance, tick Relay on this key under Peer sharing, then Re-check here")
	}
	if !has {
		spec, _ := json.Marshal(PeerRelaySpec{Peer: name})
		conn = Connector{Name: "relay-" + name, Kind: PeerRelayConnectorKind, Spec: spec, Owner: c.User,
			Desc: "Webhooks for this site arrive at the peer " + name + "'s address."}
		if err := SaveConnector(RootDB, conn); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	}
	if err := ApproveConnector(RootDB, conn.Name); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	RecordActivity(c.R, activity.Peer, c.User, "relaying through the peer "+name)
	return map[string]bool{"relay": true}, nil
}

// handlePeerForget forgets one peer, and the relay through it: it reads the
// peer's record to connect, so it could not run without it.
func (a *AdminApp) handlePeerForget(c *jsonapi.Call, _ struct{}) (any, error) {
	name, err := peerName(c)
	if err != nil {
		return nil, err
	}
	if !DeleteRemotePeer(name) {
		return nil, jsonapi.NotFound("no such peer")
	}
	if conn, ok := relayThrough(name); ok {
		_ = DeleteConnector(RootDB, conn.Name)
	}
	RecordActivity(c.R, activity.Peer, c.User, "removed the peer "+name)
	return map[string]bool{"ok": true}, nil
}

// handlePeerRefresh re-probes one peer.
func (a *AdminApp) handlePeerRefresh(c *jsonapi.Call, _ struct{}) (any, error) {
	name, err := peerName(c)
	if err != nil {
		return nil, err
	}
	if _, err := RefreshRemotePeer(c.R.Context(), name); err != nil {
		return nil, jsonapi.Status(http.StatusBadGateway, err.Error())
	}
	return map[string]bool{"ok": true}, nil
}

// peerKeyForm is the blank record the update form loads. A FormPanel posts
// back what it loaded, so what it loads has to be the shape it saves — and it
// must never be the CURRENT key, which is a secret this side holds and has no
// reason to redisplay.
func (a *AdminApp) peerKeyForm(c *jsonapi.Call) (any, error) {
	if _, err := peerName(c); err != nil {
		return nil, err
	}
	return json.RawMessage(`{"key":""}`), nil
}

// handlePeerKeyUpdate re-pairs one peer with a new key.
func (a *AdminApp) handlePeerKeyUpdate(c *jsonapi.Call, body struct {
	Key string `json:"key"`
}) (any, error) {
	name, err := peerName(c)
	if err != nil {
		return nil, err
	}
	p, err := UpdateRemotePeerKey(c.R.Context(), name, body.Key)
	if err != nil {
		return nil, jsonapi.Status(http.StatusBadGateway, err.Error())
	}
	adminChange(c.R, activity.Peer, "re-paired peer %q with a new key", name)
	return map[string]any{
		"ok":      true,
		"message": "Re-paired with " + p.Instance + ". It offers: " + strings.Join(p.Caps, ", ") + ".",
	}, nil
}

// EmbeddingProviderOptions are the peers in the Embeddings settings' "Embed
// with" choice: every peer that actually offers embeddings. The connectors
// that embed are offered beside them.
//
// Exported because the Embeddings section lives in page.go with the rest of the
// capability settings; the peer knowledge stays here.
func EmbeddingProviderOptions() []ui.SelectOption {
	var out []ui.SelectOption
	for _, p := range PeersOffering(PeerCapEmbeddings) {
		label := "Peer: " + p.Name
		if p.Instance != "" {
			label += " (" + p.Instance + ")"
		}
		help := "Embed on " + p.BaseURL
		if p.EmbedModel != "" {
			help += " using " + p.EmbedModel
		}
		if p.LastError != "" {
			help += ", last check failed: " + p.LastError
		}
		out = append(out, ui.SelectOption{Value: PeerProviderValue(p.Name), Label: label, Help: help})
	}
	return out
}

// TranscribeProviderOptions are the peers that lend transcription, for the
// Transcription settings' "Transcribe with" beside the connectors.
//
// Same shape and same reasons as EmbeddingProviderOptions: the peer knowledge
// stays in this file, the section that uses it lives in page_capabilities.go.
func TranscribeProviderOptions() []ui.SelectOption {
	var out []ui.SelectOption
	for _, p := range PeersOffering(PeerCapTranscribe) {
		label := "Peer: " + p.Name
		if p.Instance != "" {
			label += " (" + p.Instance + ")"
		}
		help := "Transcribe on " + p.BaseURL
		if p.TranscribeModel != "" {
			help += " using " + p.TranscribeModel
		}
		if p.LastError != "" {
			help += ", last check failed: " + p.LastError
		}
		out = append(out, ui.SelectOption{Value: PeerProviderValue(p.Name), Label: label, Help: help})
	}
	return out
}

// SpeechProviderOptions are the peers that lend speech, for the Speech
// settings' "Speak with" beside the connectors.
func SpeechProviderOptions() []ui.SelectOption {
	var out []ui.SelectOption
	for _, p := range PeersOffering(PeerCapSpeech) {
		label := "Peer: " + p.Name
		if p.Instance != "" {
			label += " (" + p.Instance + ")"
		}
		help := "Speak with " + p.BaseURL
		if p.SpeechModel != "" {
			help += " using " + p.SpeechModel
		}
		if p.LastError != "" {
			help += ", last check failed: " + p.LastError
		}
		out = append(out, ui.SelectOption{Value: PeerProviderValue(p.Name), Label: label, Help: help})
	}
	return out
}

// SearchProviderOptions builds the "Search on" dropdown: this instance, plus
// every peer that actually offers search.
func SearchProviderOptions() []ui.SelectOption {
	out := []ui.SelectOption{{
		Value: EmbeddingProviderLocal,
		Label: "This instance",
		Help:  "Search with the provider configured below.",
	}}
	for _, p := range PeersOffering(PeerCapSearch) {
		label := "Peer: " + p.Name
		if p.Instance != "" {
			label += " (" + p.Instance + ")"
		}
		help := "Search through " + p.BaseURL
		if p.SearchProvider != "" {
			help += ", which uses " + p.SearchProvider
		}
		if p.LastError != "" {
			help += ", last check failed: " + p.LastError
		}
		out = append(out, ui.SelectOption{Value: PeerProviderValue(p.Name), Label: label, Help: help})
	}
	return out
}

// BrowseProviderOptions builds the "Render pages on" dropdown: this instance,
// plus every peer that actually offers browsing.
func BrowseProviderOptions() []ui.SelectOption {
	out := []ui.SelectOption{{
		Value: EmbeddingProviderLocal,
		Label: "This instance",
		Help:  "Render pages in this machine's own headless browser.",
	}}
	for _, p := range PeersOffering(PeerCapBrowse) {
		label := "Peer: " + p.Name
		if p.Instance != "" {
			label += " (" + p.Instance + ")"
		}
		help := "Render pages on " + p.BaseURL + ", this machine then needs no Chromium of its own"
		if p.LastError != "" {
			help += ", last check failed: " + p.LastError
		}
		out = append(out, ui.SelectOption{Value: PeerProviderValue(p.Name), Label: label, Help: help})
	}
	return out
}

// peerCapOptions builds the capability checklist, marking the ones this build
// cannot serve yet. Offering them is deliberate: a grant made today starts
// working the day the capability ships, and the operator can see the roadmap
// without reading the source.
// peerCapShortLabel is the human name for a capability, in the register a PILL
// needs: two or three words, no qualifiers.
//
// It exists because the two ends of a share were speaking different languages.
// The lending end offered "Run commands (the peer gets a shell on these
// systems...)" in its mint checklist, while the borrowing end's Offers column —
// and this end's own Granted column — printed the raw storage slug, so an
// operator reading the peer they had just connected saw "exec" and had to
// remember which of the friendly sentences that was. A grant nobody can name
// is a grant nobody audits.
//
// An UNKNOWN slug comes back unchanged rather than blank. Offers is filled from
// the far side's manifest, so a peer running a newer build can legitimately
// name a capability this one has never heard of, and printing it raw says
// exactly that — where a lookup miss rendered as an empty pill would read as a
// grant of nothing.
func peerCapShortLabel(cap string) string {
	switch cap {
	case PeerCapEmbeddings:
		return "Embeddings"
	case PeerCapImages:
		return "Image generation"
	case PeerCapTranscribe:
		return "Transcription"
	case PeerCapSpeech:
		return "Speech"
	case PeerCapSearch:
		return "Web search"
	case PeerCapBrowse:
		return "Page rendering"
	case PeerCapModels:
		return "Inference"
	case PeerCapExec:
		return "Run commands"
	case PeerCapRelay:
		return "Inbound relay"
	}
	return cap
}

// peerKeyModelsField is the mint form's and the Grants modal's "Models this
// key lends": which of this instance's models an Inference grant reaches.
func peerKeyModelsField() ui.FormField {
	var opts []ui.SelectOption
	for _, t := range PeerModelTiers {
		opts = append(opts, ui.SelectOption{Value: t.Tier, Label: t.Label})
	}
	return ui.FormField{Field: "models", Label: "Models this key lends", Type: "checklist",
		Options:  opts,
		ShowWhen: "caps:" + PeerCapModels,
		Help:     "For the Inference grant: the models it lends. None ticked lends all of them.",
		Detail: "A peer can use only the models ticked here: its chat turns, System One decisions and prompts all go to them, and the others are refused as if this instance did not have them. " +
			"Ticking only the Offload model lends a model kept for checks and System One without lending the Worker or Lead. " +
			"None ticked is all models, which is what every key lent before this list existed."}
}

// peerKeyModelsLabel says which models a key's Inference grant lends.
func peerKeyModelsLabel(k PeerKey) string {
	if len(k.Tiers) == 0 {
		return "all models"
	}
	labels := map[string]string{}
	for _, t := range PeerModelTiers {
		labels[t.Tier] = t.Label
	}
	names := make([]string, 0, len(k.Tiers))
	for _, t := range k.Tiers {
		if l := labels[t]; l != "" {
			names = append(names, l)
		} else {
			names = append(names, t)
		}
	}
	return strings.Join(names, ", ")
}

// peerKeyGrantLabels is the Granted column: the capabilities, with an
// Inference grant that is limited to some models saying which.
func peerKeyGrantLabels(k PeerKey) []string {
	out := peerCapShortLabels(k.Caps)
	if len(k.Tiers) == 0 {
		return out
	}
	for i, c := range k.Caps {
		if c == PeerCapModels {
			out[i] += " (" + peerKeyModelsLabel(k) + ")"
		}
	}
	return out
}

// peerCapShortLabels maps a whole list, for the pill columns.
func peerCapShortLabels(caps []string) []string {
	if len(caps) == 0 {
		return nil
	}
	out := make([]string, 0, len(caps))
	for _, c := range caps {
		out = append(out, peerCapShortLabel(c))
	}
	return out
}

func peerCapOptions() []ui.SelectOption {
	help := map[string]string{
		PeerCapEmbeddings: "Let the peer embed text using this instance's embedder.",
		PeerCapImages:     "Generate and edit images on this instance's GPU, including multi-image edits.",
		PeerCapTranscribe: "Turn speech into text using this instance's STT model: audio files, voice notes, the audio track of a video.",
		PeerCapSpeech:     "Turn text into speech using this instance's speech server: spoken replies to voice notes and read-aloud, in a voice the peer picks from this server's list. If the speech server here is a hosted one such as OpenAI, the peer's speech spends this instance's key.",
		PeerCapSearch:     "Run web searches through this instance's search provider. Note this SPENDS a metered API key if one is configured here; it is rate-limited separately and more tightly than everything else.",
		PeerCapBrowse:     "Render pages in this instance's headless browser. Public web only: a peer can never reach this machine's private network through it.",
		PeerCapModels: "Let the peer run its LLM turns on THIS instance's model: the machine with the GPU does the thinking for the one without. " +
			"The peer configures an ordinary llama.cpp provider pointed here and everything works as if the model were local: streaming, tool calls, images, thinking budgets. " +
			"Only LOCAL backends are lent (llama.cpp and ollama). A hosted provider is never relayed, because that would spend this operator's API key on someone else's prompts. " +
			"Models this key lends, below, can limit it to some of them: the Offload model alone, say, for a peer whose System One should use it.",
		PeerCapExec: "Let the peer run commands on the systems below through THIS instance's connection to them: the peer as a wire to a machine it cannot route to. " +
			"The peer's own servitor does the investigating, with its own records; nothing this instance has gathered about the system is shared. " +
			"Understand what this is: a key granted it has a shell on the named systems, and the CALLING instance decides what runs, not this one. " +
			"There is no risk gate on this side, by design, that is what makes a peer-reached system behave exactly like a local one. " +
			"Grant it only to instances you own, and only for the systems below.",
		PeerCapRelay: "Lend this instance's public address to a peer that can only dial out, so providers can push to it: a Teams bot, Graph notifications, Slack or generic webhooks. " +
			"The peer holds a connection open to here, and what arrives at its relay address is passed down that connection unread and answered by the peer. " +
			"Nothing of this instance runs for it and nothing is kept. Each relayed request counts against this key's rate limit. " +
			"If this instance sits behind a reverse proxy, the proxy must pass WebSocket upgrades on /api/peer/v1/relay.",
	}
	// The checklist is a permission screen, so it qualifies each name — but it
	// BUILDS on the short label rather than restating it, so a capability reads
	// as the same thing here, in the Granted column, and on the far side's
	// Offers column. Restating them is how "exec" came to have three names.
	qualifier := map[string]string{
		PeerCapTranscribe: " (speech-to-text)",
		PeerCapSpeech:     " (text-to-speech)",
		PeerCapBrowse:     " (browser)",
		PeerCapModels:     " (the peer's turns execute on this machine's model)",
		PeerCapExec:       " (the peer gets a shell on these systems, gated on ITS side)",
		PeerCapRelay:      " (webhooks for the peer arrive at this address)",
	}
	label := map[string]string{}
	for _, c := range PeerCapabilities() {
		label[c] = peerCapShortLabel(c) + qualifier[c]
	}
	out := make([]ui.SelectOption, 0, len(PeerCapabilities()))
	for _, c := range PeerCapabilities() {
		h := help[c]
		// Derived, not hand-written: a capability that ships stops being
		// labelled unbuilt without anyone remembering to edit this copy, and one
		// that has not shipped can never be advertised as working.
		switch {
		case PeerCapabilityServed(c):
			h += " Available now."
		case c == PeerCapModels:
			// Not "unbuilt" — built, and idle because of how THIS instance is
			// configured. Told apart because the operator can fix one of these
			// and not the other.
			h += " Nothing to lend right now: this instance's models are on a hosted provider, " +
				"and only a local llama.cpp or ollama is lent. Granting it is harmless and starts " +
				"working if a local model is configured here."
		default:
			h += " Not implemented yet: granting it now has no effect until it ships."
		}
		out = append(out, ui.SelectOption{Value: c, Label: label[c], Help: h})
	}
	return out
}

// peerSharingSections builds the Resource Sharing surface: mint above, issued
// keys below.
func peerSharingSections() []ui.Section {
	return []ui.Section{
		{
			Title: "Resource Sharing",
			Subtitle: "Let another gohort instance use this one's infrastructure. Mint a key, grant it " +
				"only the capabilities you mean to lend, and paste it into the OTHER instance's " +
				"configuration. A peer key is not an account: it cannot sign in, read conversations, " +
				"or reach anything outside the capabilities checked here.",
			// The mint form and the instructions for using what it mints are one
			// task, so they are one pane. Split across two rail items, the half
			// that answers "now what do I do with this key" sat behind a
			// separate click from the half that produced it.
			Body: ui.Stack{Children: []ui.Component{
				ui.Card{HTML: peerConnectHelpHTML},
				ui.FormPanel{
					// Its OWN endpoint, not the list. A FormPanel loads its
					// Source and posts that state back, so a source returning
					// the key list would make the form save an array.
					Assist:      true,
					Source:      "api/peer-keys/mint",
					Method:      "POST",
					SubmitLabel: "Mint key",
					// Shown once, here, and never again — the table cannot
					// display it and the list payload no longer carries it.
					OnSuccess: "peer_key_issued",
					// Refresh the table below once a key exists — the form and
					// the list no longer share an endpoint, so this no longer
					// happens on its own.
					Invalidate: []string{"api/peer-keys"},
					Fields: []ui.FormField{
						{Field: "label", Label: "Issued to", Type: "text", Required: true,
							// The OTHER end of the pair the Peers form below names.
							// This panel lends, that one borrows, so the two examples
							// have to be opposite roles: a key is issued to the
							// instance doing the borrowing (app-box), and the peer you
							// add is the one that has what you want (gpu-box). Naming
							// both ends gpu-box would teach the direction backwards.
							//
							// It read "dale's MacBook", which pointed at the wrong
							// key entirely: a laptop running the desktop app
							// authenticates with a DESKTOP key (core/desktop_key.go,
							// auto-provisioned, its own endpoint), never with one of
							// these. Somebody could mint a peer key trying to connect
							// a laptop and find nothing that accepts it.
							Placeholder: "app-box",
							Help:        "Which gohort instance you are lending to: how you'll recognize it later. Shown only to you."},
						{Field: "caps", Label: "Capabilities", Type: "checklist",
							Options: peerCapOptions(),
							Help:    "The key can do these and nothing else.",
							Detail:  "Change them later with the Grants button on the key row. There is no need to mint a new one."},
						peerKeyModelsField(),
						{Field: "rate_per_min", Label: "Calls per minute", Type: "number", Min: 0, Max: 100000,
							Help: "Ceiling on how hard this peer may work this instance. Leave 0 for the default (600/min)."},
					},
				},
			}},
		},
		{
			Title: "Peers",
			Subtitle: "Other instances THIS one can borrow from. Add a peer with the key it issued you, " +
				"and its capabilities become selectable in the matching settings: a peer offering " +
				"embeddings appears in the Embeddings provider dropdown, and one offering rendering " +
				"contributes its image backends to the picker, edits included. A peer that lends its " +
				"address has a Relay switch: on, services that cannot reach this site (a Teams bot, a " +
				"webhook) post to it through that peer, chosen under the bot's or webhook's Reached.",
			Body: ui.Stack{Children: []ui.Component{
				ui.FormPanel{
					Assist:      true,
					Source:      "api/peers/add",
					Method:      "POST",
					SubmitLabel: "Connect",
					Invalidate:  []string{"api/peers"},
					Fields: []ui.FormField{
						{Field: "name", Label: "Name", Type: "text", Required: true,
							Placeholder: "gpu-box",
							Help:        "Short local nickname: lowercase letters, digits, - or _. How you'll pick it from a dropdown."},
						{Field: "base_url", Label: "Address", Type: "text", Required: true,
							Placeholder: "https://gpu-box.example",
							Help:        "Where this machine can reach that instance. Pasting a /api/peer/... path is fine: it gets trimmed."},
						{Field: "key", Label: "Peer key", Type: "text", Required: true,
							Help:   "Minted on THAT instance, under Capabilities, then Resource Sharing.",
							Detail: "Connecting checks it immediately and reports what it grants."},
					},
				},
				ui.Table{
					Source: "api/peers",
					RowKey: "name",
					Columns: []ui.Col{
						{Field: "name", Label: "Name", Flex: 1},
						{Field: "instance", Label: "Host", Flex: 1, Mute: true},
						{Field: "caps", Label: "Offers", Type: "pills", Flex: 2},
						// How many local image backends this peer contributed. A
						// grant with no renderers behind it looks identical to a
						// working one until you open the picker and find nothing.
						{Field: "backends", Label: "Renderers", Mute: true},
						{Field: "status", Label: "Status", Flex: 2, Mute: true},
						{Field: "last_checked", Label: "Checked", Format: "reltime", Mute: true},
					},
					RowActions: []ui.RowAction{
						// Shown for a peer whose key lends its address: on,
						// services post to this site through it (Teams bots,
						// webhooks), and their Reached choice offers it.
						{Type: "toggle", Field: "relay", Label: "Relay", PostTo: "api/peers/{name}/relay", OnlyIf: "can_relay",
							Method: "POST"},
						{Type: "button", Label: "Re-check", PostTo: "api/peers/{name}/refresh",
							Method: "POST", Compact: true},
						// The door out of a failed Re-check. A peer key is spent
						// at pairing and dies when the far side re-issues it, so
						// "this peer stopped working" is most often answered by a
						// new code — and until this existed the only way to enter
						// one was to Forget the peer and add it again, which drops
						// the image backends it contributed on the way past.
						ui.ModalAction("Update key", ui.FormPanel{
							Source:      "api/peers/{name}/key",
							PostURL:     "api/peers/{name}/key",
							Method:      "POST",
							SubmitLabel: "Re-pair",
							Invalidate:  []string{"api/peers", mediaBackendsSource},
							Fields: []ui.FormField{{
								Field: "key", Label: "New peer key", Type: "text", Required: true,
								Help: "Issued on the OTHER instance: Capabilities › Resource Sharing › Re-issue key. " +
									"Its address and name here are kept; the key is exchanged for fresh credentials immediately, " +
									"and what it may reach is re-read at the same time.",
							}},
						}),
						{Type: "button", Label: "Forget", PostTo: "api/peers/{name}", Method: "DELETE",
							Variant: "danger", Compact: true,
							Confirm: "Forget this peer? Anything already configured to use it keeps working: " +
								"its address and key were copied into that setting when you selected it, but it " +
								"stops appearing as a choice."},
					},
				},
			}},
		},
		{
			Title: "Shared With",
			Subtitle: "Keys issued to peer instances. The key column is the secret itself: it is shown so you " +
				"can paste it into the peer; treat it like a password. Turn a key off to cut a peer's access " +
				"immediately without losing the record of what was granted.",
			Body: ui.Table{
				Source: "api/peer-keys",
				RowKey: "id",
				Columns: []ui.Col{
					{Field: "label", Label: "Issued to", Flex: 2},
					{Field: "caps", Label: "Granted", Type: "pills", Flex: 2},
					// No Key column. The secret is shown once when it is issued
					// and is not in this payload at all — a column an operator
					// cannot read would still be a secret in a browser cache and
					// in whatever proxy log sits between here and there.
					{Field: "status", Label: "State", Flex: 2, Mute: true},
					{Field: "paired", Label: "Paired", Format: "reltime", Mute: true},
					{Field: "last_seen", Label: "Last used", Format: "reltime", Mute: true},
					{Field: "calls", Label: "Calls", Format: "thousands", Mute: true},
				},
				RowActions: []ui.RowAction{
					{Type: "toggle", Field: "enabled", Label: "Enabled",
						PostTo: "api/peer-keys/{id}", Method: "PUT", Leading: true},
					// Re-granting an existing key, rather than delete-and-mint.
					// The secret survives, so a peer already holding it picks up
					// a newly-shipped capability without anything being
					// re-pasted or re-probed on the other machine.
					ui.ModalAction("Grants", ui.FormPanel{
						Assist:      true,
						Source:      "api/peer-keys/{id}",
						PostURL:     "api/peer-keys/{id}",
						Method:      "PUT",
						SubmitLabel: "Save grants",
						Invalidate:  []string{"api/peer-keys"},
						Fields: []ui.FormField{
							{Field: "caps", Label: "Capabilities", Type: "checklist",
								Options: peerCapOptions(),
								Help:    "The key can do these and nothing else.",
								Detail:  "Removing one takes effect immediately, and the peer keeps the same key either way."},
							peerKeyModelsField(),
							{Field: "appliances", Label: "Systems this key may reach", Type: "checklist",
								Options:  peerApplianceScopeOptions(),
								ShowWhen: "caps:" + PeerCapExec,
								Help: "For the Run commands grant, and only it: there is no \"all systems\". " +
									"The peer sends a command; this instance runs it on the system and returns the output. The system's login stays here. " +
									"A system that runs commands on this machine itself is never lent: a peer would reach this whole instance. " +
									"Pick systems belonging to ONE user: commands run as them, so they reach exactly what that user can. " +
									"Leave empty and the grant reaches nothing."},
						},
					}),
					// The replacement for re-displaying a secret that is no longer
					// displayable. A code is spent the moment its peer pairs, so
					// there is never anything current to show — and what an
					// operator staring at a disconnected peer actually wants is
					// not the old string, it is this peer connected again.
					//
					// A client action rather than a plain POST because the reply
					// carries the new secret, and it has to reach a surface
					// somebody can copy from before it is gone for good.
					{Type: "button", Label: "Re-issue key", PostTo: "peer_key_reissue", Method: "client",
						Compact: true},
					{Type: "button", Label: "Delete", PostTo: "api/peer-keys/{id}", Method: "DELETE",
						Variant: "danger", Compact: true,
						Confirm: "Delete this peer key? The peer using it loses access immediately and the key cannot be recovered."},
				},
			},
		},
	}
}

// peerConnectHelpHTML documents the consumer side. It is static text rather
// than a live-built URL because the address a peer must use is the one it can
// REACH this instance at, which this instance cannot know — behind a proxy or
// a tunnel, the host in an admin request is frequently not it.
const peerConnectHelpHTML = `
<p style="margin:0 0 .75rem"><strong>To let another instance use this one:</strong> mint a key below, then on
that instance open <em>Admin &rsaquo; Capabilities &rsaquo; Resource Sharing &rsaquo; Peers</em>, and enter its
address plus the key. It checks the connection immediately and reports what the key grants.</p>
<p style="margin:0 0 .75rem">The address is whatever <em>that</em> machine can reach <em>this</em> one at
this instance cannot work that out for you, since behind a proxy or a tunnel the host in your browser's URL
is usually not it.</p>
<p style="margin:0 0 .5rem">Once connected, the peer appears as a provider option in the matching setting
an embeddings grant shows up in that instance's <em>Embeddings</em> provider dropdown. To check a key by hand:</p>
<pre style="margin:0 0 .75rem;padding:.6rem .8rem;overflow-x:auto"><code>curl -H "X-Gohort-Peer-Key: &lt;key&gt;" https://THIS-HOST/api/peer/manifest</code></pre>
<p style="margin:0;opacity:.75">The manifest names every capability, whether this build serves it, and whether
that key was granted it, so a refusal tells you which of the two it is.</p>
`

// peerApplianceScopeOptions lists every user's investigable systems as
// "<user>:<appliance-id>".
//
// The owner is folded INTO the value rather than sitting in its own field
// because a FormPanel field cannot fetch options that depend on another field's
// value — and the encoding turns out to be the better design anyway. A key has
// exactly one owner, and with the owner carried on each option the rule is
// enforced by what the operator can pick rather than by a validation message
// after the fact.
func peerApplianceScopeOptions() []ui.SelectOption {
	// AuthDB is a FUNC VAR — calling it unguarded panics rather than returning
	// nil, which is how this reaches the page builder before auth is wired (and
	// in every test binary). Third time today; the guard is cheap.
	if AuthDB == nil {
		return nil
	}
	authDB := AuthDB()
	if authDB == nil {
		return nil
	}
	var out []ui.SelectOption
	for _, u := range AuthListUsers(authDB) {
		user := strings.TrimSpace(u.Username)
		if user == "" {
			continue
		}
		for _, g := range ReferenceGroups(user) {
			if g.Kind != "system" {
				continue
			}
			for _, it := range g.Items {
				label := user + " - " + it.Name
				if strings.TrimSpace(it.Desc) != "" {
					label += " (" + it.Desc + ")"
				}
				out = append(out, ui.SelectOption{Value: user + ":" + it.ID, Label: label})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

// splitPeerApplianceScope turns the picked "<user>:<id>" values back into an
// owner and an id list, refusing a selection that spans two users.
//
// Refusing rather than picking one: a key that reached two people's machines
// would be a permission nobody could describe in a sentence, and silently
// dropping half the selection is worse than saying no.
func splitPeerApplianceScope(picked []string) (owner string, ids []string, err error) {
	for _, p := range picked {
		u, id, ok := strings.Cut(strings.TrimSpace(p), ":")
		u, id = strings.TrimSpace(u), strings.TrimSpace(id)
		if !ok || u == "" || id == "" {
			continue
		}
		if owner == "" {
			owner = u
		} else if owner != u {
			return "", nil, fmt.Errorf(
				"a key can reach one user's systems, not several: %q and %q were both selected", owner, u)
		}
		ids = append(ids, id)
	}
	return owner, ids, nil
}

// peerKeyScopeValues renders a key's stored scope back into the option values
// the checklist uses, so the modal prefills with what is actually granted.
func peerKeyScopeValues(k PeerKey) []string {
	if strings.TrimSpace(k.Owner) == "" {
		return nil
	}
	out := make([]string, 0, len(k.Appliances))
	for _, id := range k.Appliances {
		out = append(out, k.Owner+":"+id)
	}
	return out
}

// LLMProviderOptions builds the provider dropdown for a model tier: the local
// servers, the hosted providers (OpenAI and Anthropic also any API that
// speaks theirs, at an address of its own), and every peer that will actually
// run inference.
//
// Shared by both tiers so a peer appears in each. usePrimary adds the Lead
// tier's "(use primary)" entry, which the Worker tier has no meaning for.
func LLMProviderOptions(usePrimary bool) []ui.SelectOption {
	var out []ui.SelectOption
	if usePrimary {
		out = append(out, ui.SelectOption{Value: "", Label: "(use primary)",
			Help: "Routes lead stages to the worker model."})
	}
	out = append(out,
		ui.SelectOption{Value: "ollama", Label: "Ollama"},
		ui.SelectOption{Value: "llama.cpp", Label: "llama.cpp"},
		ui.SelectOption{Value: "vllm", Label: "vLLM"},
		ui.SelectOption{Value: "mlx", Label: "MLX",
			Help: "A Mac's MLX server (mlx_lm.server): give its address below."},
		ui.SelectOption{Value: "lmstudio", Label: "LM Studio (untested)",
			Help: "LM Studio's server (GGUF or MLX models), usually at http://localhost:1234/v1. Built to LM Studio's docs and not yet tried with gohort: Test connection tells you whether it answers."},
		ui.SelectOption{Value: "anthropic", Label: "Anthropic (or compatible)",
			Help: "Anthropic's API, or any gateway that speaks it: give its address below."},
		ui.SelectOption{Value: "openai", Label: "OpenAI (or compatible)",
			Help: "OpenAI's API, or any provider that speaks it (Groq, OpenRouter, Together, Mistral, DeepSeek, ...): give its address below."},
		ui.SelectOption{Value: "gemini", Label: "Gemini"},
		ui.SelectOption{Value: "bedrock", Label: "AWS Bedrock"},
	)
	for _, p := range PeersOffering(PeerCapModels) {
		label := "Peer: " + p.Name
		if p.Instance != "" {
			label += " (" + p.Instance + ")"
		}
		help := "Run this tier's turns on " + p.BaseURL +
			", this machine sends the prompt and the peer's GPU does the work. " +
			"Leave the endpoint and key below blank: they are read from the peer record every time the model is built, " +
			"so rotating the peer's key takes effect without editing anything here. " +
			"The model is not: name the model the peer serves, because a blank one is sent as \"local\" and the peer refuses it."
		if p.LastError != "" {
			help += " Last check failed: " + p.LastError
		}
		out = append(out, ui.SelectOption{Value: PeerProviderValue(p.Name), Label: label, Help: help})
	}
	return out
}

// --- show-once secret --------------------------------------------------------

// peerKeyShowOnceJS renders the one moment a peer key is visible.
//
// The key is no longer a standing credential: it is a pairing code, spent the
// first time its peer exchanges it, and after that there is nothing current to
// display. So the table does not carry it and this modal is the only surface it
// ever appears on — which makes the modal's job narrow and specific. It has to
// be copyable in one gesture, it has to say plainly that this is the last time,
// and it must not be dismissable by accident before either has happened.
//
// Deliberately NOT a toast. A toast holds one line for three seconds and takes
// it away, which for a secret somebody has to paste into another machine's
// configuration is the difference between a working link and re-issuing.
const peerKeyShowOnceJS = `
window.__peerKeyShowOnce = function(label, key) {
  window.uiOpenModal({
    title: 'Peer Key for ' + (label || 'this peer'),
    subtitle: 'Copy it now, this is the only time it is shown. It goes in the OTHER instance\'s Peers form, ' +
      'where it is exchanged once for rotating credentials. If it is lost, re-issue the key from this table.',
    width: '620px',
    actions: [{label: 'Done', primary: true}],
    mount: function(box) {
      var wrap = document.createElement('div');
      wrap.style.cssText = 'display:flex;flex-direction:column;gap:0.6rem';
      var code = document.createElement('code');
      code.textContent = key;
      code.style.cssText = 'font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:var(--fs-sm, 0.82rem);' +
        'word-break:break-all;padding:0.6rem 0.7rem;border:1px solid var(--accent);border-radius:8px;background:var(--bg-2)';
      var copy = document.createElement('button');
      copy.className = 'ui-row-btn';
      copy.textContent = 'Copy';
      copy.style.alignSelf = 'flex-start';
      copy.addEventListener('click', function() {
        if (navigator.clipboard) navigator.clipboard.writeText(key);
        copy.textContent = 'Copied';
        setTimeout(function(){ copy.textContent = 'Copy'; }, 1400);
      });
      wrap.appendChild(code);
      wrap.appendChild(copy);
      box.appendChild(wrap);
    }
  });
};
`

// peerKeyIssuedAction is the mint form's OnSuccess: the server just made a
// secret the form could not have known, and this is its one showing.
const peerKeyIssuedAction = `function(ctx){
  var r = (ctx && ctx.response) || {};
  if (r.key) window.__peerKeyShowOnce(r.label, r.key);
}`

// peerKeyReissueAction re-issues a key from its row: confirm, POST, show the
// new secret once.
//
// A client action rather than a plain POST row-button because the reply CARRIES
// that secret. A row button would swallow it into a reload, and the operator
// would be left with a peer that can no longer connect and no way to reconnect
// it short of re-issuing again.
const peerKeyReissueAction = `async function(ctx){
  var rec = (ctx && ctx.record) || {};
  var ok = window.uiConfirm && await window.uiConfirm(
    'Re-issue the key for ' + (rec.label || 'this peer') + '? Its current credentials stop working immediately, ' +
    'and it cannot reconnect until the new key is pasted into its Peers form. Capabilities and scope are kept.');
  if (!ok) return;
  if (ctx.button) { ctx.button.disabled = true; }
  try {
    var resp = await fetch('api/peer-keys/' + encodeURIComponent(rec.id) + '/repair',
      {method: 'POST', credentials: 'same-origin'});
    if (!resp.ok) throw new Error(await resp.text() || ('HTTP ' + resp.status));
    var d = await resp.json();
    if (ctx.reload) ctx.reload();
    window.__peerKeyShowOnce(rec.label, d.key);
  } catch (e) {
    (window.uiAlert || window.alert)('Could not re-issue that key: ' + (e && e.message || e));
  } finally {
    if (ctx.button) { ctx.button.disabled = false; }
  }
}`
