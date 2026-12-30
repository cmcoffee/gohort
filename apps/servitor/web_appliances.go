package servitor

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/bundle"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// --- Appliance CRUD ---

// handleApplianceList is the caller's own systems and the ones shared with
// them, every secret blanked.
func (T *Servitor) handleApplianceList(c *jsonapi.Call) (any, error) {
	userID, udb := c.User, c.UDB
	if udb != nil {
		cleanDanglingRecords(udb)
	}
	items := []Appliance{}
	seen := map[string]bool{}
	// The user's OWN appliances.
	if udb != nil {
		for _, key := range udb.Keys(applianceTable) {
			var a Appliance
			if udb.Get(applianceTable, key, &a) {
				if a.Owner == "" {
					a.Owner = userID // legacy record: the holder owns it
				}
				a.Password = ""
				a.RepoToken = ""
				a.HasKey, a.PrivateKey = a.PrivateKey != "", ""
				a.blankElevation()
				a.LeadTierAvailable = AllLLMsPrivate()
				a.IsolatedAvailable = isolatedAllowedFor(a.Owner)
				items = append(items, a)
				seen[a.ID] = true
			}
		}
	}
	// Shared appliances owned by OTHERS — discoverable + usable by everyone,
	// but managed only by their owner (see canManageAppliance).
	for id, owner := range T.systemsSharedWith(userID) {
		if seen[id] || owner == userID {
			continue
		}
		if ownerUDB := UserDB(T.DB, owner); ownerUDB != nil {
			var a Appliance
			if ownerUDB.Get(applianceTable, id, &a) {
				a.Owner = owner
				a.Shared = true
				a.Password = ""
				a.RepoToken = ""
				a.HasKey, a.PrivateKey = a.PrivateKey != "", ""
				a.blankElevation()
				// Someone else's record: its EnvVars can hold the
				// secrets the command runs with. Names only, unless an
				// admin (who may manage it) is looking.
				if !servitorIsAdmin(c.R) {
					a.EnvVars = redactEnvVars(a.EnvVars)
				}
				a.LeadTierAvailable = AllLLMsPrivate()
				a.IsolatedAvailable = isolatedAllowedFor(a.Owner)
				items = append(items, a)
				seen[id] = true
			}
		}
	}
	return items, nil
}

// handleApplianceSave creates a system, or updates one the caller may manage,
// and answers with the saved record, its secrets blanked.
func (T *Servitor) handleApplianceSave(c *jsonapi.Call, req Appliance) (any, error) {
	userID, udb := c.User, c.UDB
	if udb == nil {
		return nil, errors.New("no database")
	}

	if req.Type == "" {
		req.Type = "ssh"
	}
	// Set by the "remote" case, which rewrites Type to the far side's kind.
	isRemote := false
	// A retired type: an existing one keeps working and can be edited, and
	// no new one is made (the type-change check below covers turning
	// another system into one).
	if why, retired := retiredSystemTypes[req.Type]; retired && req.ID == "" {
		return nil, jsonapi.BadRequest(why)
	}
	switch req.Type {
	case "command":
		// Runs `sh -c` on the gohort host as the gohort process: owning
		// one is owning the server. See localCommandAllowed.
		if !servitorIsAdmin(c.R) {
			return nil, jsonapi.Forbidden("a local command system runs commands on the gohort server itself, so only an admin can create or change one")
		}
		if req.Name == "" || req.Command == "" {
			return nil, jsonapi.BadRequest("name and command required")
		}
	case "repo":
		req.RepoURL = strings.TrimSpace(req.RepoURL)
		req.RepoPath = strings.TrimSpace(req.RepoPath)
		if req.RepoURL == "" && req.RepoPath == "" {
			return nil, jsonapi.BadRequest("a git url or a local folder is required")
		}
		// A local folder is read from the gohort server's own disk. The
		// owner being an admin is not enough (repoLocalRoot): someone
		// with edit access to an admin's repo could otherwise point it
		// anywhere on the server. As with the local command system, the
		// person saving it must be an admin too (and to change one that
		// already reads a folder: see the edit branch below).
		if req.RepoPath != "" && !servitorIsAdmin(c.R) {
			return nil, jsonapi.Forbidden(localRepoAdminOnly)
		}
		if req.Name == "" {
			if req.RepoPath != "" {
				req.Name = filepath.Base(filepath.Clean(req.RepoPath))
			} else {
				req.Name = repoNameFromURL(req.RepoURL)
			}
		}
	case "bundle":
		// A bundle owns no host and no remote of its own — it is created
		// empty and filled by an upload, so a name is all that is required.
		if req.Name == "" {
			return nil, jsonapi.BadRequest("name required")
		}
	case "remote":
		// "remote" is a PICKER mode, not a stored type. What gets stored is
		// the type the far side reported, so every prompt, tool set and
		// branch downstream treats this exactly as it would a local
		// appliance of that kind — which is the whole point. PeerName is
		// what says "the exec seam goes over the wire"; nothing else in the
		// session behaves differently.
		req.PeerName = strings.TrimSpace(req.PeerName)
		req.RemoteID = strings.TrimSpace(req.RemoteID)
		isRemote = true
		// The peer's grant is this DEPLOYMENT's: an administrator set it
		// up, and the far side handed it a shell on that system. A record
		// pointing at it gives whoever owns the record that shell, so only
		// an administrator makes one (and may share it, as with any system).
		if !servitorIsAdmin(c.R) {
			return nil, jsonapi.Forbidden("a remote system runs commands through this deployment's peer link, so only an admin can create or change one")
		}
		if req.PeerName == "" || req.RemoteID == "" {
			return nil, jsonapi.BadRequest("a remote system needs a peer and the system id on that peer")
		}
		peer, ok := GetRemotePeer(req.PeerName)
		if !ok {
			return nil, jsonapi.BadRequest(fmt.Sprintf("no peer named %q is registered: add it under Peers first", req.PeerName))
		}
		offered := false
		for _, inv := range peer.Investigable {
			offered = offered || inv.ID == req.RemoteID
		}
		if !offered {
			return nil, jsonapi.BadRequest(fmt.Sprintf("%s does not offer a system with id %q to this instance: pick one from the list it advertises (refresh the peer if it was just granted)", req.PeerName, req.RemoteID))
		}
		if req.Name == "" {
			return nil, jsonapi.BadRequest("name required")
		}
		req.Type = firstNonEmptyStr(strings.TrimSpace(req.RemoteKind), "ssh")
	case "toolset":
		if req.Name == "" {
			return nil, jsonapi.BadRequest("name required")
		}
		// Fingerprints are stamped further down, once the OWNER is known —
		// a shared appliance's tools come from the owner's pool, not the
		// editor's.
		req.Domain = strings.TrimSpace(req.Domain)
	case "workspace":
		// A workspace references other appliances; it owns no creds/store.
		req.Members = dedupeStrings(req.Members)
		if req.Name == "" {
			return nil, jsonapi.BadRequest("name required")
		}
		if len(req.Members) == 0 {
			return nil, jsonapi.BadRequest("select at least one member system")
		}
		req.MemberRoles = pruneMemberRoles(req.MemberRoles, req.Members)
		req.MemberLinks = pruneMemberLinks(req.MemberLinks, req.Members)
	default:
		req.Type = "ssh"
		if req.Name == "" || req.Host == "" {
			return nil, jsonapi.BadRequest("name and host required")
		}
		if req.Port == 0 {
			req.Port = 22
		}
		if req.User == "" {
			req.User = "root"
		}
	}
	// Normalize the tier overrides, and enforce the privacy rule SERVER-side.
	// The form omits "lead" when the deployment forbids it, but a form is not
	// a gate: a saved record, an import, or a second tab open from before the
	// setting changed would all carry a value the runtime then silently
	// ignores. Refusing here means the stored record and the behavior agree.
	req.ToolsRunAs = normalizeToolsRunAs(req.ToolsRunAs)
	// Refused rather than dropped: an entry the gate cannot read would be
	// quietly left out, and the owner would wonder why lookups still ask.
	lookups, err := normalize_lookup_allow(req.LookupAllow)
	if err != nil {
		return nil, jsonapi.BadRequest("lookup destinations: " + err.Error())
	}
	req.LookupAllow = lookups
	req.OrchestratorTier = normalizeApplianceTier(req.OrchestratorTier)
	req.WorkerTier = normalizeApplianceTier(req.WorkerTier)
	// Computed for the form, never stored — it would otherwise persist a
	// snapshot of a deployment setting and go stale the moment that setting
	// changed.
	req.LeadTierAvailable = false
	req.IsolatedAvailable = false
	if !AllLLMsPrivate() && (req.OrchestratorTier == "lead" || req.WorkerTier == "lead") {
		return nil, jsonapi.BadRequest("pinning this system to the lead model needs Admin → Models → Model Privacy turned on: " +
			"Servitor handles credentials and log contents, so it stays on the worker until every configured model is private")
	}
	isNew := req.ID == ""
	// The store the record lives in, and its owner. A new record is owned by
	// its creator and saved to their store; an update lands in the OWNER's
	// store (which may not be the requester's, for a shared record edited by
	// an admin).
	targetUDB := udb
	owner := userID
	wasIsolated := false
	// before is the stored record an edit replaces, for the marks a save
	// keeps (repoReachOnSave).
	var before Appliance
	// Preserve sensitive/derived fields when updating without re-supplying them.
	if !isNew {
		existing, exOwner, exUDB, found := T.resolveAppliance(userID, udb, req.ID)
		if !found {
			return nil, jsonapi.NotFound("system not found")
		}
		// Only the owner or an admin may edit / re-share a record. A non-owner
		// can USE a shared appliance but not change it.
		if !canManageAppliance(userID, existing, servitorIsAdmin(c.R)) {
			return nil, jsonapi.Forbidden("not allowed to edit this system")
		}
		if why, retired := retiredSystemTypes[req.Type]; retired && existing.Type != req.Type && !isRemote {
			return nil, jsonapi.BadRequest(why)
		}
		if existing.RepoPath != "" && !servitorIsAdmin(c.R) {
			return nil, jsonapi.Forbidden(localRepoAdminOnly)
		}
		targetUDB = exUDB
		owner = exOwner
		wasIsolated = existing.Isolated
		before = existing
		// Only the owner marks their system isolated: an admin who may edit
		// it does not decide that the owner's commands stop asking.
		if userID != exOwner {
			req.Isolated, req.IsolatedEgress = existing.Isolated, existing.IsolatedEgress
		}
		// Write-only secrets. Every read path blanks these before the
		// record leaves the server, so the edit form ALWAYS loads with
		// them empty and an empty field on save means "not shown", never
		// "clear it".
		//
		// Preserved unconditionally rather than on req.Type, which is the
		// hole this closes: the guard read the INCOMING type, so any save
		// whose body did not carry type ("repo" / "ssh") — a partial
		// update, another surface, an agent posting the record back —
		// wrote a blank straight over a stored token or password. And it
		// presented as "no token configured" rather than as a token that
		// stopped working, because by then there genuinely was none.
		if req.Password == "" {
			req.Password = existing.Password
		}
		if req.PrivateKey == "" && !req.ClearKey {
			req.PrivateKey = existing.PrivateKey
		}
		if req.SudoPassword == "" && !req.ClearSudoPassword {
			req.SudoPassword = existing.SudoPassword
		}
		if req.RootPassword == "" && !req.ClearRootPassword {
			req.RootPassword = existing.RootPassword
		}
		if req.RepoToken == "" {
			req.RepoToken = existing.RepoToken
		}
		req.EnvVars = restoreRedactedEnvVars(req.EnvVars, existing.EnvVars)
		// The one case where carrying one forward is wrong: a real type
		// change. The secret belongs to a kind this appliance no longer
		// is, it can never be used again, and leaving it is secret
		// material lingering in a record nobody thinks holds one.
		if req.Type != "" && req.Type != existing.Type {
			if req.Type != "ssh" {
				req.Password = ""
				req.PrivateKey = ""
				req.SudoPassword, req.RootPassword = "", ""
			}
			if req.Type != "repo" {
				req.RepoToken = ""
			}
		}
		req.Profile = existing.Profile
		req.LogMap = existing.LogMap
		req.Scanned = existing.Scanned
		req.RepoFiles = existing.RepoFiles
		req.RepoCloned = existing.RepoCloned
		// Bundle ingest state is derived from the uploaded evidence, never
		// from the edit form. Without this an edit that only renamed the
		// appliance would zero the counters and the tools would start
		// reporting the bundle as not ingested.
		req.BundleState = existing.BundleState
		req.BundleError = existing.BundleError
		req.BundleSources = existing.BundleSources
		req.BundleUploaded = existing.BundleUploaded
		req.BundleIngested = existing.BundleIngested
		req.BundleFiles = existing.BundleFiles
		req.BundleLines = existing.BundleLines
		req.BundleBytes = existing.BundleBytes
		req.BundleBinaries = existing.BundleBinaries
		req.BundleUnopened = existing.BundleUnopened
	}
	// Linked repos: keep only ids that resolve (own or shared) to a REPO
	// appliance. Repo and workspace records carry none — a repo linking a
	// repo means nothing, and a workspace already composes members.
	if req.Type != "workspace" {
		req.MemberLinks = nil
	}
	if req.Type == "repo" || req.Type == "workspace" {
		req.LinkedRepos = nil
	} else if len(req.LinkedRepos) > 0 {
		kept := req.LinkedRepos[:0]
		for _, rid := range req.LinkedRepos {
			if la, _, _, ok := T.resolveAppliance(userID, udb, rid); ok && la.Type == "repo" {
				kept = append(kept, la.ID)
			}
		}
		req.LinkedRepos = kept
	}
	req.Owner = owner
	// Isolated means something only where commands run, and sending data out
	// is ticked only on top of it (isolated.go). Turning it on is refused
	// where the deployment does not allow it for this owner; one already on
	// is kept, and the run-time check is what stops it.
	if !runsCommands(req.Type) || !req.Isolated {
		req.Isolated, req.IsolatedEgress = false, false
	}
	if req.Isolated && !wasIsolated && !isolatedMayBeMarked(owner, servitorIsAdmin(c.R)) {
		return nil, jsonapi.BadRequest("marking a system isolated is not allowed here: an administrator decides who may, under Site settings, Servitor")
	}
	// A repo is cloned on THIS server; refuse a source it must not reach
	// before the record exists to be cloned (see validateRepoSource).
	req.RepoAdminReach = repoReachOnSave(req, before, !isNew, owner, servitorIsAdmin(c.R))
	if req.Type == "repo" {
		if req.RepoPath != "" {
			// One source or the other: a folder has no remote, branch or
			// token, and a stored token would linger unused.
			req.RepoURL, req.RepoBranch, req.RepoToken = "", "", ""
			if _, err := repoLocalRoot(req.RepoPath, UserIsAdmin(owner)); err != nil {
				return nil, jsonapi.BadRequest(err.Error())
			}
		} else if err := validateRepoSource(req.RepoURL, req.RepoBranch, req.RepoAdminReach); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	}
	// Toolset bindings are fingerprinted on the way IN, against the owner's
	// pool, so a binding can never reach the store without the pin that
	// makes it verifiable. Any hash the client sent is discarded: a
	// caller-supplied fingerprint would let it bless a body nobody
	// approved, which is the whole thing the pin exists to prevent.
	if req.Type == "toolset" {
		req.Toolset = bindToolsetTools(owner, userID, req.Toolset)
	} else {
		req.Toolset = nil
	}
	// Only a remote stub carries peer coordinates. Cleared otherwise so an
	// edit that changes the type cannot leave a record that short-circuits
	// to a peer while claiming to be a local SSH box.
	if !isRemote {
		req.PeerName, req.RemoteID = "", ""
	}
	if req.ID == "" {
		req.ID = UUIDv4()
	}
	var prev Appliance
	hadPrev := targetUDB.Get(applianceTable, req.ID, &prev)
	// Shared with everyone only ever stays; it is never turned on.
	req.Shared = hadPrev && keptEveryone(prev.Shared, req.AllowedUsers, req.Shared)
	// Absent from the body (nil, where a cleared list arrives as []):
	// a save that did not send it keeps who it is shared with.
	if req.AllowedUsers == nil && hadPrev {
		req.AllowedUsers = prev.AllowedUsers
	}
	req.AllowedUsers = cleanSystemRecipients(req.AllowedUsers, owner)
	// Who among them has Full access: sent by the editor, which sets the
	// levels; a save that did not send it keeps the stored ones.
	if req.FullAccess == nil && hadPrev {
		req.FullAccess, req.LevelsSet = prev.FullAccess, prev.LevelsSet
	} else if req.FullAccess != nil {
		req.LevelsSet = true
	}
	req.FullAccess = keepReached(cleanSystemRecipients(req.FullAccess, owner), req.AllowedUsers)
	// A private key is checked as it is saved, where a bad paste can be
	// told apart, rather than at the first connection, where it reads as
	// the system refusing to let us in.
	if req.Type != "" && req.Type != "ssh" {
		req.PrivateKey = ""
	}
	if req.PrivateKey != "" {
		req.PrivateKey = strings.TrimSpace(req.PrivateKey) + "\n"
		if _, err := parseSystemKey(req.PrivateKey, req.Password); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	}
	req.HasKey, req.ClearKey = false, false
	req.ServerKey = serverKeyOnSave(req, prev, hadPrev, owner, servitorIsAdmin(c.R))
	saveAppliance(targetUDB, req.ID, req)
	// Keep the global shared index in sync with the record's Shared flag,
	// and the named one with who it is shared with by name or team.
	T.setApplianceShared(req.ID, owner, req.Shared)
	T.indexNamedShares(owner, req.ID, req.AllowedUsers)
	dropConn(owner, req.ID) // force reconnect with new credentials
	// A new system, or one moved to another address, trusts the key its
	// host presents first. Any other save keeps the pin: a save is an edit
	// (a description, a password), not the owner vouching for whatever
	// answers next, and a rebuilt host is trusted by name with Trust new key
	// (handleHostKeyTrust).
	if req.Type == "ssh" && (!hadPrev || prev.Type != "ssh" || !strings.EqualFold(sshAddr(prev.Host, prev.Port), sshAddr(req.Host, req.Port))) {
		forgetHostKey(owner, req.ID, req.Host, req.Port)
	}
	// Repo appliances: clone + ingest under the OWNER (one shared clone) on
	// create or when the store is empty.
	if req.Type == "repo" && (isNew || req.RepoFiles == 0) {
		repoIngests.Add(1)
		go func() {
			defer repoIngests.Done()
			T.cloneAndIngestRepo(AppContext(), owner, targetUDB, req.ID)
		}()
	}
	resp := req
	resp.Password = ""
	resp.RepoToken = ""
	resp.HasKey, resp.PrivateKey = resp.PrivateKey != "", ""
	resp.blankElevation()
	return resp, nil
}

func (T *Servitor) handleAppliance(c *jsonapi.Call) (any, error) {
	userID := c.User
	id := strings.TrimPrefix(c.R.URL.Path, "/api/appliance/")
	if id == "" || c.UDB == nil {
		return nil, jsonapi.NotFound("not found")
	}
	// Resolve own OR shared so a non-owner can load a shared appliance's
	// record (read-only; the UI gates edit/delete on can_manage).
	a, owner, _, found := T.resolveAppliance(userID, c.UDB, id)
	if !found {
		return nil, jsonapi.NotFound("not found")
	}
	a.Owner = owner
	a.Password = ""
	a.RepoToken = "" // never send the stored token back to the edit form
	a.HasKey, a.PrivateKey = a.PrivateKey != "", ""
	// Nor the sudo and root passwords, to anyone: only whether each is
	// saved. Sent back here, everyone the system is shared with, at Read,
	// had its root password (a blank in the form keeps the saved one).
	a.blankElevation()
	// EnvVars values are the owner's secrets: a user it is merely shared
	// with sees the names (see redactEnvVars).
	if !canManageAppliance(userID, a, servitorIsAdmin(c.R)) {
		a.EnvVars = redactEnvVars(a.EnvVars)
	}
	a.LeadTierAvailable = AllLLMsPrivate()
	a.IsolatedAvailable = isolatedAllowedFor(a.Owner)
	return a, nil
}

// hostKeySystem is the SSH system id names, for one who may manage it.
func (T *Servitor) hostKeySystem(c *jsonapi.Call, id string) (Appliance, string, error) {
	if id == "" || c.UDB == nil {
		return Appliance{}, "", jsonapi.NotFound("not found")
	}
	a, owner, _, found := T.resolveAppliance(c.User, c.UDB, id)
	if !found || a.Type != "ssh" || a.PeerName != "" {
		return Appliance{}, "", jsonapi.NotFound("not found")
	}
	a.Owner = owner
	if !canManageAppliance(c.User, a, servitorIsAdmin(c.R)) {
		return Appliance{}, "", jsonapi.Forbidden("only the system's owner can review its host key")
	}
	return a, owner, nil
}

// handleHostKey is an SSH system's host key: the pinned one, and one a
// connection was refused for presenting.
func (T *Servitor) handleHostKey(c *jsonapi.Call) (any, error) {
	a, owner, err := T.hostKeySystem(c, c.R.URL.Query().Get("id"))
	if err != nil {
		return nil, err
	}
	pinned, offered := hostKeyState(owner, a.ID, sshAddr(a.Host, a.Port))
	return map[string]string{"pinned": pinned, "offered": offered}, nil
}

// handleHostKeyTrust pins the key a refused connection presented, named by
// its fingerprint: the owner trusting a rebuilt machine.
func (T *Servitor) handleHostKeyTrust(c *jsonapi.Call, req struct {
	ID          string `json:"id"`
	Fingerprint string `json:"fingerprint"`
}) (any, error) {
	a, owner, err := T.hostKeySystem(c, req.ID)
	if err != nil {
		return nil, err
	}
	if err := trustHostKey(owner, a.ID, sshAddr(a.Host, a.Port), strings.TrimSpace(req.Fingerprint)); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	dropConn(owner, a.ID)
	return map[string]any{"ok": true}, nil
}

// handleApplianceDelete removes a system: the owner or an admin only.
func (T *Servitor) handleApplianceDelete(c *jsonapi.Call, _ struct{}) (any, error) {
	userID := c.User
	id := strings.TrimPrefix(c.R.URL.Path, "/api/appliance/")
	if id == "" || c.UDB == nil {
		return nil, jsonapi.NotFound("not found")
	}
	a, owner, ownerUDB, found := T.resolveAppliance(userID, c.UDB, id)
	if !found {
		return nil, jsonapi.NotFound("not found")
	}
	// Only the owner or an admin may delete.
	if !canManageAppliance(userID, a, servitorIsAdmin(c.R)) {
		return nil, jsonapi.Forbidden("not allowed to delete this system")
	}
	T.setApplianceShared(id, owner, false) // drop from the shared index first
	T.indexNamedShares(owner, id, nil)
	purgeAppliance(owner, ownerUDB, id)
	return jsonapi.Empty(http.StatusOK), nil
}

// cleanDanglingRecords removes facts, knowledge docs, notes, and techniques that
// reference appliance IDs no longer present in the appliances table. It is a
// net for leftovers: deleting a system purges its own (purgeAppliance).
//
// It removes nothing when the person has no systems at all, or their list
// could not be read. A database reset when no padlock opened it clears every
// system (each is saved encrypted whole) and nothing else, so with no
// systems everything gathered read as dangling and the first look at the
// list deleted it all; a failed listing read the same way.
func cleanDanglingRecords(udb Database) {
	if udb == nil {
		return
	}
	ids, err := udb.TryKeys(applianceTable)
	if err != nil || len(ids) == 0 {
		return
	}
	valid := make(map[string]bool)
	for _, k := range ids {
		valid[k] = true
	}
	// Facts, knowledge docs, and discoveries are keyed "applianceID:subkey".
	for _, tbl := range []string{factsTable, knowledgeTable, discoveriesTable} {
		for _, k := range udb.Keys(tbl) {
			if parts := strings.SplitN(k, ":", 2); len(parts) == 2 && !valid[parts[0]] {
				udb.Unset(tbl, k)
			}
		}
	}
	// Notes and techniques are keyed directly by applianceID.
	for _, tbl := range []string{notesTable, techniquesTable} {
		for _, k := range udb.Keys(tbl) {
			if !valid[k] {
				udb.Unset(tbl, k)
			}
		}
	}
}

// clearApplianceMemory wipes all learned knowledge for an appliance: facts, knowledge docs,
// notes, techniques, and the cached system profile + log map stored on the appliance record.
func clearApplianceMemory(udb Database, applianceID string) {
	// Wipe auxiliary tables keyed by "applianceID:subkey".
	prefix := applianceID + ":"
	for _, tbl := range []string{factsTable, knowledgeTable, discoveriesTable} {
		for _, k := range udb.Keys(tbl) {
			if strings.HasPrefix(k, prefix) {
				udb.Unset(tbl, k)
			}
		}
	}
	// Notes and techniques keyed directly by applianceID.
	udb.Unset(notesTable, applianceID)
	udb.Unset(techniquesTable, applianceID)
	// Clear the profile and log map stored on the appliance record itself.
	var a Appliance
	if udb.Get(applianceTable, applianceID, &a) {
		a.Profile = ""
		a.LogMap = nil
		a.Scanned = ""
		saveAppliance(udb, applianceID, a)
	}
	// Also clear the orchestrate-scoped memory so "Clear Memory" is consistent
	// across the dual-write split (legacy ssh_* AND the scope the modal reads).
	clearApplianceScopedMemory(udb, applianceID)
}

// purgeAppliance removes all data associated with an appliance: the record itself,
// facts, knowledge docs, notes, techniques, and the pooled SSH connection.
func purgeAppliance(userID string, udb Database, applianceID string) {
	udb.Unset(applianceTable, applianceID)

	// Facts, knowledge docs, and discoveries are keyed "applianceID:subkey".
	prefix := applianceID + ":"
	for _, tbl := range []string{factsTable, knowledgeTable, discoveriesTable} {
		for _, k := range udb.Keys(tbl) {
			if strings.HasPrefix(k, prefix) {
				udb.Unset(tbl, k)
			}
		}
	}

	// Notes and techniques are keyed directly by applianceID.
	udb.Unset(notesTable, applianceID)
	udb.Unset(techniquesTable, applianceID)

	// Drop the orchestrate-scoped memory too, so a deleted appliance leaves no
	// orphaned scope behind.
	clearApplianceScopedMemory(udb, applianceID)

	// Bulk content stores live outside the user DB, keyed by appliance id, so
	// deleting the record does not touch them on its own. Both are dropped
	// here: an appliance the user deleted should not leave its ingested
	// contents sitting in an encrypted store nothing points at any more.
	// Bundles additionally clear any staged upload that never finished
	// ingesting, which is the one place uploaded evidence exists as plaintext.
	wipeRepoFiles(userID, applianceID)
	bundle.Open(userID, applianceID).Wipe()
	bundle.PurgeStaging(userID, applianceID)

	dropConn(userID, applianceID)
}

// retiredSystemTypes are the system types no new record is made of, each with
// why and what to use instead. Existing ones keep working and can be edited.
//
// A local command system gives an agent free-form sh on this server; a file
// store's mapped commands give it one tool per approved use instead, run
// without a shell, with the store's caps. A tool-backed service is not a
// system at all: it is an agent working through a set of approved tools,
// which an agent's own tools and MCP servers already are. A workspace is a
// coordinator over several systems, which an agent with those systems as its
// Sources is; an evidence bundle is files with an index, which a file store
// folder with evidence on is (docs/design/servitor-systems-model.md).
var retiredSystemTypes = map[string]string{
	"command": "new local command systems are no longer made: they give an agent a free shell on this server. Register the folder as a file store (Admin, File stores), add the command to it, and map its uses there; each use becomes a tool the agent can be given. Existing local command systems keep working.",
	"toolset": "new tool-backed services are no longer made: a service reached through tools is the agent's own tools. Give the agent those tools directly, or connect the service as an MCP server. Existing tool-backed services keep working.",
	"workspace": "new workspaces are no longer made: an agent does what a workspace did. Make an agent, attach each member system to it under Sources, and put the roles (which system is the scheduler, which the primary database) in its instructions; its lead can ask each one in turn. Existing workspaces keep working.",
	"bundle":    "new evidence bundles are no longer made: evidence lives in file stores now. Upload the files into a folder of a file store with Index folders as evidence on (Admin, File stores), and give the agent that store under Sources; it gets summarize and timeline tools for each folder. Existing evidence bundles keep working.",
}
