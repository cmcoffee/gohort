// peer_appliance.go: reaching an appliance that lives on another instance.
//
// This is a NETWORK problem wearing a data-sharing costume. A box on the lab
// network answers the instance sitting on that network and nothing else; a
// laptop cannot open an SSH session to it however many credentials it is given.
// Copying the appliance across would move credentials onto the laptop and still
// fail to route.
//
// So a stub appliance points at (peer, remote appliance id), and its commands
// travel to that peer, which runs them and sends the output back. Everything
// above the command (the plan, the probes, the risk gate, the approvals, the
// knowledge docs and the graph) is THIS instance's. A peer key lends
// resources, never the instance: the far side never answers with its own
// investigator, and never hands over what it has gathered (both were retired).
//
// Both halves live here: serving other instances (the hooks core calls) and
// consuming them (the stub dispatch).
package servitor

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// registerPeerSystems wires servitor into core's peer surface: the systems a
// key may run commands on, named for the far side's picker. Called once from
// Routes, where T.DB is live.
func (T *Servitor) registerPeerSystems() {
	// Advertise: what the calling key may reach, named so the far side can
	// build something a person recognizes instead of a list of UUIDs.
	PeerInvestigableFunc = func(user string, ids []string) []PeerInvestigable {
		if user == "" || len(ids) == 0 {
			return nil
		}
		udb := UserDB(T.DB, user)
		if udb == nil {
			return nil
		}
		var out []PeerInvestigable
		for _, id := range ids {
			a, _, _, ok := T.resolveAppliance(user, udb, id)
			if !ok || a.ID == "" {
				// Granted an id that no longer resolves. Skipped rather than
				// advertised as unreachable: the caller cannot act on it, and
				// the operator sees the stale grant in the admin key editor.
				continue
			}
			// A stub must never point at a stub — that is a loop across two
			// instances, and neither end can see the cycle.
			if strings.TrimSpace(a.PeerName) != "" {
				continue
			}
			// A system that runs commands on this machine is never lent
			// (peerLendable): a peer reaching it would hold a shell here.
			if !peerLendable(a) {
				continue
			}
			out = append(out, PeerInvestigable{
				ID:   a.ID,
				Name: applianceLabel(a.Name, a.ID),
				Kind: firstNonEmptyStr(a.Type, "ssh"),
				Desc: peerApplianceDesc(a),
			})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		return out
	}
}

// peerApplianceDesc renders a one-line description for the manifest, so the
// consuming side can label a stub with something better than an id.
func peerApplianceDesc(a Appliance) string {
	switch a.Type {
	case "repo":
		return repoDisplayTarget(a)
	case "bundle":
		return bundleDisplayTarget(a)
	case "toolset":
		return toolsetDisplayTarget(a)
	case "workspace":
		return fmt.Sprintf("%d members", len(a.Members))
	case "command":
		// The program only. The full line can carry arguments the operator
		// never meant to publish (a token, an internal path), and the far side
		// needs a label, not the invocation.
		if f := strings.Fields(a.Command); len(f) > 0 {
			return "local command: " + filepath.Base(f[0])
		}
		return "local command"
	}
	return a.Host
}

func firstNonEmptyStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

// --- consuming side ---------------------------------------------------------

// peerExecFor returns the exec function for a stub appliance: the same
// (command) -> (output, error) shape the local SSH and local-command paths
// have, so runSession's sshExec seam swaps transport without anything above it
// knowing.
//
// That substitution IS the feature. The plan, the probes, the risk gate, the
// approval prompts, the scratch directory, the knowledge docs and the graph all
// sit above this line and run identically, so a machine reached through a peer
// behaves like one reached directly.
func peerExecFor(ctx context.Context, a Appliance) func(string) (string, error) {
	return func(cmd string) (string, error) {
		// A record made before only administrators could make one keeps no
		// shell its owner was never meant to have.
		if o := strings.TrimSpace(a.Owner); o != "" && !UserIsAdmin(o) {
			return "", fmt.Errorf("this remote system was set up by %s, who is not an administrator: a remote system runs through the deployment's peer link, so an administrator has to recreate it", o)
		}
		peer, ok := GetRemotePeer(a.PeerName)
		if !ok {
			return "", fmt.Errorf("peer %q is not registered on this instance: add it under Peers, or delete this system", a.PeerName)
		}
		// The peer returns the capture whole (see spillCapture); it is
		// spilled HERE, so the output_id the agent gets back is one this
		// instance can page and grep.
		// The sudo and root passwords saved on THIS record go with a command
		// that runs as root, and with no other: the far side gives a peer's
		// command only what the peer sent, never the system's own.
		var sudo, root string
		if sudoWord.MatchString(cmd) {
			sudo, root = a.SudoPassword, a.RootPassword
		}
		out, err := PeerExec(ctx, peer, a.RemoteID, cmd, sudo, root)
		return spillPeerCapture(out), err
	}
}

// peerReachable asks the far side to run `true` before a session starts.
//
// A command that cannot fail separates "the system is out of reach" from "a
// command ran and failed", which a peer's replies do not: both come back as
// an error beside some output. Run locally, a refused sign-in ends the session
// at "Connection failed". Through a peer it came back as one more failed
// command, so the investigation went on sending commands, every one of them
// another refused sign-in on the far side, until the system there locked the
// peer out. So any error here IS the connection failing, and the session ends
// the way a local one does.
func peerReachable(ctx context.Context, a Appliance) error {
	_, err := peerExecFor(ctx, a)("true")
	return err
}

// peerApplianceOptions lists the appliances a registered peer says this
// instance may run commands on, for the "add a remote system" picker.
func peerApplianceOptions() map[string][]PeerInvestigable {
	out := map[string][]PeerInvestigable{}
	for _, p := range ListRemotePeers() {
		if !p.Offers(PeerCapExec) || len(p.Investigable) == 0 {
			continue
		}
		out[p.Name] = p.Investigable
	}
	return out
}

// handlePeerAppliances GETs what each registered peer says this instance may
// reach, the source for the "add a remote system" picker.
func (T *Servitor) handlePeerAppliances(c *jsonapi.Call) (any, error) {
	type row struct {
		Peer string `json:"peer"`
		ID   string `json:"id"`
		Name string `json:"name"`
		Kind string `json:"kind,omitempty"`
		Desc string `json:"desc,omitempty"`
	}
	out := []row{}
	byPeer := peerApplianceOptions()
	names := make([]string, 0, len(byPeer))
	for name := range byPeer {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, it := range byPeer[name] {
			out = append(out, row{Peer: name, ID: it.ID, Name: it.Name, Kind: it.Kind, Desc: it.Desc})
		}
	}
	return out, nil
}

// --- sharing one appliance TO a peer, from the appliance's own page ----------
//
// The grant is stored on the peer key (one key, one peer, revocable in one
// place). But "who can see this box?" is a question you ask while looking at
// the box, and servitor already taught that sharing is something you set on an
// appliance — the Shared toggle lives right there. Hiding this one grant in a
// different app was a discoverability failure, so the appliance page gets a
// second door onto the same data.
//
// Gated by canManageAppliance, matching the existing Shared toggle: the OWNER
// can share their own system, not just an admin. That is safe because
// SetPeerKeyScope refuses any appliance the key's owner cannot already resolve
// — so granting can never widen what that identity reaches, only expose to a
// peer what it already had.

// handleAppliancePeers lists the peer keys that could reach one appliance
// and which of them currently may, and toggles that membership.
func (T *Servitor) handleAppliancePeers(c *jsonapi.Call) (any, error) {
	userID, udb := c.User, c.UDB
	if udb == nil {
		return nil, jsonapi.Status(http.StatusInternalServerError, "no database")
	}
	id := strings.TrimSpace(c.R.URL.Query().Get("appliance_id"))
	a, owner, _, found := T.resolveAppliance(userID, udb, id)
	if !found {
		return nil, jsonapi.NotFound("system not found")
	}
	type row struct {
		KeyID   string `json:"key_id"`
		Label   string `json:"label"`
		Owner   string `json:"owner,omitempty"`
		Granted bool   `json:"granted"`
		// Why this key cannot be offered, when it cannot. Shown rather than
		// filtered out: a key missing from the list with no explanation
		// reads as "there are no peers", which is a different problem with
		// a different fix.
		Blocked string `json:"blocked,omitempty"`
	}
	out := []row{}
	for _, k := range ListPeerKeys() {
		if !k.Allows(PeerCapExec) {
			continue
		}
		rw := row{KeyID: k.ID, Label: k.Label, Owner: k.Owner}
		for _, granted := range k.Appliances {
			if granted == a.ID {
				rw.Granted = true
				break
			}
		}
		switch {
		case k.Owner != "" && k.Owner != owner && !T.reaches(k.Owner, a.ID):
			rw.Blocked = "this key runs as " + k.Owner + ", who cannot reach this system: share the system with " + k.Owner + " first, or use a key owned by " + owner
		case k.Disabled:
			rw.Blocked = "this key is disabled"
		}
		out = append(out, rw)
	}
	return map[string]any{
		"can_manage": canManageAppliance(userID, a, servitorIsAdmin(c.R)),
		"keys":       out,
	}, nil
}

// handleAppliancePeerGrant grants (or takes back) a peer key's reach to a
// system: the owner or an admin only.
func (T *Servitor) handleAppliancePeerGrant(c *jsonapi.Call, body peerGrantReq) (any, error) {
	userID, udb := c.User, c.UDB
	if udb == nil {
		return nil, jsonapi.Status(http.StatusInternalServerError, "no database")
	}
	a, owner, _, found := T.resolveAppliance(userID, udb, strings.TrimSpace(body.ApplianceID))
	if !found {
		return nil, jsonapi.NotFound("system not found")
	}
	if !canManageAppliance(userID, a, servitorIsAdmin(c.R)) {
		return nil, jsonapi.Forbidden("not allowed to change this system's sharing")
	}
	var key PeerKey
	for _, k := range ListPeerKeys() {
		if k.ID == strings.TrimSpace(body.KeyID) {
			key = k
			break
		}
	}
	if key.ID == "" {
		return nil, jsonapi.NotFound("no such peer key")
	}
	if !key.Allows(PeerCapExec) {
		return nil, jsonapi.BadRequest("that key is not granted the exec capability: an admin sets that under Resource Sharing")
	}
	if body.Granted && !peerLendable(a) {
		return nil, jsonapi.BadRequest("this system runs commands on this machine itself, and is never lent to a peer: a peer reaching it would reach everything this instance holds")
	}
	// A key that has never been scoped adopts this appliance's owner. It
	// reached nothing before, so this widens nothing; it just saves an
	// admin round trip to set a field whose only correct value here is the
	// owner of the system being granted.
	keyOwner := key.Owner
	if keyOwner == "" {
		keyOwner = owner
	}
	next := make([]string, 0, len(key.Appliances)+1)
	for _, id := range key.Appliances {
		if id != a.ID {
			next = append(next, id)
		}
	}
	if body.Granted {
		next = append(next, a.ID)
	}
	// SetPeerKeyScope re-validates every id against the owner, so removing
	// one from a key whose OTHER entries have gone stale surfaces that here
	// rather than silently rewriting a broken grant.
	if _, err := SetPeerKeyScope(key.ID, keyOwner, next); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	Log("[servitor.peer] user=%q set appliance %q on key %q to granted=%v", userID, a.ID, key.Label, body.Granted)
	return jsonapi.Empty(http.StatusOK), nil
}

// peerGrantReq is what handleAppliancePeerGrant is sent.
type peerGrantReq struct {
	ApplianceID string `json:"appliance_id"`
	KeyID       string `json:"key_id"`
	Granted     bool   `json:"granted"`
}

// registerPeerExec serves the command transport: run one command against a
// local appliance for a peer that cannot reach it.
//
// It runs the command RAW — no risk classification, no grant check, no approval
// prompt. That is deliberate and is the operator's stated decision: the calling
// instance already gated it, and applying a second policy here would make a
// peer-reached appliance behave differently from a local one, which is exactly
// what this transport exists to prevent. The protection is the grant: a key
// reaches only the appliances named on it, and nothing else on this machine.
func (T *Servitor) registerPeerExec() {
	PeerExecFunc = func(ctx context.Context, user, applianceID, command, sudoPassword, rootPassword string) (string, error) {
		udb := UserDB(T.DB, user)
		if udb == nil {
			return "", fmt.Errorf("no store for %q", user)
		}
		a, _, _, ok := T.resolveAppliance(user, udb, applianceID)
		if !ok || a.ID == "" {
			return "", fmt.Errorf("system %q not found", applianceID)
		}
		// A stub must not forward onward. Two instances relaying to each other
		// is a loop neither end can see, and the far one would be executing on
		// behalf of a key it never issued.
		if strings.TrimSpace(a.PeerName) != "" {
			return "", fmt.Errorf("%q is itself a remote system here: commands are not relayed onward", a.Name)
		}
		exec := &Servitor{}
		exec.AppCore = T.AppCore
		// Whole capture back to the caller: the agent that will page it is
		// on the calling instance, and a spill kept here would hand it an
		// output_id this instance alone could serve.
		ctx = withRawCapture(ctx)
		// Granted before this was refused, or by an id typed in: still never.
		if !peerLendable(a) {
			return "", fmt.Errorf("%q runs commands on the serving machine itself, and is never lent to a peer", a.Name)
		}
		client, err := acquireConn(user, a)
		if err != nil {
			return "", fmt.Errorf("connecting to %s: %w", applianceLabel(a.Name, a.ID), err)
		}
		// With the passwords the PEER sent, never this system's own: a
		// command with sudo in it is given the sudo password sent, or runs
		// through su with the root password sent, and either is masked out of
		// the output. The saved ones stay here because a peer's command could
		// read them: it runs raw, so it can put a sudo of its own in the
		// account's startup files, and the next sudo run hands that the
		// password. A peer that brings the password learns nothing new.
		return execOverSSHAs(ctx, client, command, elevation{sudo: sudoPassword, root: rootPassword})
	}
}

// peerLendable reports whether a system may be lent to a peer. A "command"
// system runs its commands on this machine, as the gohort process: lent, a
// peer key would be a shell on the serving instance, with its databases and
// its keys, which is the instance a peer key must never reach (CLAUDE.md, a
// peer key lends resources, never the instance). A system reached over a
// wire (ssh and the like) is a resource this machine can reach and lends.
func peerLendable(a Appliance) bool {
	return a.Type != "command"
}
