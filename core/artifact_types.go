// Artifact-type registrations: the concrete ArtifactType implementations that
// make each store portable through the unified bundle (core/artifact_pack.go).
// Each wraps that type's EXISTING export/import logic — the registry adds
// portability without the underlying stores knowing bundles exist. Adding a new
// portable type (agent, credential, pipeline) is one more implementation and one
// more RegisterArtifactType line here; the envelope, endpoints, and UI don't
// change.
package core

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/cmcoffee/gohort/core/skillimport"
)

func init() {
	RegisterArtifactType(connectorArtifact{})
	RegisterArtifactType(toolArtifact{})
	RegisterArtifactType(credentialArtifact{})
	RegisterArtifactType(skillArtifact{})
	RegisterArtifactType(collectionArtifact{})
	RegisterArtifactType(customAppArtifact{})
	RegisterArtifactType(monitorArtifact{})
	RegisterArtifactType(scheduleArtifact{})
	// Not materializable, registered anyway: declaring it is what lets the
	// bundle machinery answer "is this attachment satisfied here" instead of
	// letting an agent land pointing at a source nobody has.
	RegisterArtifactType(referenceSourceArtifact{})
}

// ---- connector -------------------------------------------------------------

// connectorArtifact makes a Connector portable. Recipe is a PortableConnector
// (already identity-free / secret-free). Import goes through
// saveConnectorDraft, so every kind lands UNAPPROVED, including rest_poll,
// which auto-approves only when created here. Global (admin) scope; Owner
// records who imported it.
type connectorArtifact struct{}

func (connectorArtifact) ArtifactType() string { return "connector" }

func (connectorArtifact) ImportFollowUp() string {
	return "Not in use yet: a service connector is put to use by choosing it on the page that uses it; any other kind waits for an administrator to approve it in Admin > Connectors."
}

func (connectorArtifact) ListArtifacts(db Database) []ArtifactSel {
	var out []ArtifactSel
	for _, c := range ListConnectors(db) {
		out = append(out, ArtifactSel{Type: "connector", Name: c.Name})
	}
	return out
}

func (connectorArtifact) ExportArtifact(db Database, name, _ string) (json.RawMessage, error) {
	c, ok := GetConnector(db, name)
	if !ok {
		return nil, fmt.Errorf("no connector named %q", name)
	}
	return json.Marshal(toPortable(db, c))
}

// Dependencies folds in the SecureAPI credential a connector reaches out
// through, so exporting a rest_poll / remote_mcp / desktop_mcp connector carries
// its credential (as a disabled draft) with it. Parsed generically from the
// Spec — see connectorCredentialRefs — so a new connector kind that names a
// credential the same way is covered without touching this type.
func (connectorArtifact) Dependencies(db Database, name, _ string) []ArtifactSel {
	c, ok := GetConnector(db, name)
	if !ok {
		return nil
	}
	return connectorSpecDeps(c.Spec)
}

// RecipeDependencies extracts the same credential references straight from a
// recipe, for import preview. A PortableConnector's Spec is the stored Spec
// verbatim, so both interfaces share connectorSpecDeps.
func (connectorArtifact) RecipeDependencies(_ Database, recipe json.RawMessage, _ string, _ func(typ, name string) bool) []ArtifactSel {
	var pc PortableConnector
	if json.Unmarshal(recipe, &pc) != nil {
		return nil
	}
	return connectorSpecDeps(pc.Spec)
}

// connectorSpecDeps is the one walk behind both dependency interfaces: the
// exportable credential references a connector Spec names.
func connectorSpecDeps(spec json.RawMessage) []ArtifactSel {
	var out []ArtifactSel
	for _, cred := range connectorCredentialRefs(spec) {
		if exportableCredential(cred) {
			out = append(out, ArtifactSel{Type: "credential", Name: cred})
		}
	}
	return out
}

// connectorCredentialRefs extracts credential-name references from a connector
// Spec without knowing each kind's concrete struct. rest_poll spells it
// "credential"; the MCP kinds (remote_mcp / desktop_mcp) spell it "secure_cred".
// A generic probe over both keys keeps closure decoupled from the spec types.
func connectorCredentialRefs(spec json.RawMessage) []string {
	if len(spec) == 0 {
		return nil
	}
	var probe struct {
		Credential string `json:"credential"`
		SecureCred string `json:"secure_cred"`
	}
	if err := json.Unmarshal(spec, &probe); err != nil {
		return nil
	}
	var out []string
	if c := strings.TrimSpace(probe.Credential); c != "" {
		out = append(out, c)
	}
	if c := strings.TrimSpace(probe.SecureCred); c != "" {
		out = append(out, c)
	}
	return out
}

func (connectorArtifact) ImportArtifact(db Database, recipe json.RawMessage, owner string) (string, string, error) {
	var pc PortableConnector
	if err := json.Unmarshal(recipe, &pc); err != nil {
		return "", "", fmt.Errorf("invalid connector recipe: %w", err)
	}
	name := strings.TrimSpace(pc.Name)
	if name == "" {
		return "", "", Error("missing connector name")
	}
	landed, here := connectorImportName(db, pc)
	if here {
		return landed, "a connector with this name already exists", nil
	}
	pc.Name = landed
	if err := importConnector(db, pc, owner); err != nil {
		return pc.Name, "", err
	}
	return pc.Name, "", nil
}

// ImportName is the name the connector recipe lands under (connectorImportName).
func (connectorArtifact) ImportName(db Database, recipe json.RawMessage) string {
	var pc PortableConnector
	if json.Unmarshal(recipe, &pc) != nil {
		return ""
	}
	name, _ := connectorImportName(db, pc)
	return name
}

// connectorImportName is the name pc lands under, and whether it is here
// already: its own when that is free, or the one of its name or numbered
// after it ("finder", "finder-2", ...) that is the same connector (kind and
// spec), so a bundle imported again skips; else its name numbered past
// every one taken, so an import never stands in for a different connector
// that was here already. Nothing else a bundle carries names a connector (a
// research source is reached by its own tool name), so a numbered one
// breaks no reference.
func connectorImportName(db Database, pc PortableConnector) (string, bool) {
	name := strings.TrimSpace(pc.Name)
	try := name
	for n := 2; ; n++ {
		c, exists := GetConnector(db, try)
		if !exists {
			return try, false
		}
		if SameConnector(c, pc) {
			return try, true
		}
		try = fmt.Sprintf("%s-%d", name, n)
	}
}

// ImportWarnings say what an imported connector left out of the settings
// it brought, and why: asked of the same check its import made. One that
// landed under another name says so.
func (connectorArtifact) ImportWarnings(db Database, recipe json.RawMessage, name string) []string {
	var pc PortableConnector
	if json.Unmarshal(recipe, &pc) != nil {
		return nil
	}
	var out []string
	if was := strings.TrimSpace(pc.Name); name != was {
		out = append(out, renamedOnImport(was, name))
	}
	pc.Name = name
	_, dropped := importedSettings(db, pc)
	return append(out, dropped...)
}

// renamedOnImport is what a connector that landed as name, not as was,
// says about it.
func renamedOnImport(was, name string) string {
	return fmt.Sprintf("added as %s: a different connector here is named %s", name, was)
}

// ---- tool ------------------------------------------------------------------

// toolArtifact makes a persistent (or pending) TempTool portable. Recipe is the
// TempTool definition itself — the per-user governance/state wrapper
// (ApprovedAt / Shared / LastUsedAt) is identity and does NOT travel. The tool's
// Credential is a NAME reference, so no secret leaves the install.
//
// Per-user scope: export needs the owning user; import lands the tool in that
// user's PENDING pool via queuePendingTempTool — never active. A tool recipe
// carries executable code (command_template / script_body / recipe files), so
// human approval before it can fire is the whole point. An already-active or
// already-pending tool of the same name is a skip, as preview predicts, and so
// is a name no authoring path would accept (importRefusal).
type toolArtifact struct{}

func (toolArtifact) ArtifactType() string { return "tool" }

// UserImportable: a tool lands in the importer's PENDING pool; an admin approves it.
func (toolArtifact) UserImportable() bool { return true }
func (toolArtifact) HomeApp() string      { return "/extensions" }

func (toolArtifact) ImportFollowUp() string {
	return "Waiting for an administrator to approve it (Administrator > Tools & Skills > Drafted Tools Waiting for Review). It cannot run until then."
}

func (toolArtifact) MissingFollowUp() string {
	return "No tool by this name here. Import or build it, or anything that calls it will not have it."
}

func (toolArtifact) ListArtifacts(db Database) []ArtifactSel {
	store := tempToolStore(db)
	if store == nil {
		return nil
	}
	var out []ArtifactSel
	for _, u := range store.Keys(persistentTempToolsTable) {
		for _, p := range LoadPersistentTempTools(db, u) {
			out = append(out, ArtifactSel{Type: "tool", Name: p.Tool.Name, Owner: u})
		}
	}
	return out
}

func (toolArtifact) ExportArtifact(db Database, name, owner string) (json.RawMessage, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil, Error("tool export requires an owner")
	}
	for _, p := range LoadPersistentTempTools(db, owner) {
		if p.Tool.Name == name {
			return marshalExportedTool(p.Tool, owner)
		}
	}
	// Fall back to the pending pool so a not-yet-approved draft can still be
	// shared for review.
	for _, p := range LoadPendingTempTools(db, owner) {
		if p.Tool.Name == name {
			return marshalExportedTool(p.Tool, owner)
		}
	}
	return nil, fmt.Errorf("no tool named %q for user %q", name, owner)
}

// ResolveToolScriptForExport, when set, backfills a tool's ScriptBody from its
// on-disk workspace copy at export time. It exists for tools authored via
// local(write) + a {workspace_dir} command_template reference BEFORE the
// authoring path learned to capture the script into the record: their
// ScriptBody is empty, so a bundle export would carry no script. temptool wires
// this in init() (it owns the workspace + script-reference logic and would be a
// package cycle to call from here). No-op / unset leaves the tool untouched.
var ResolveToolScriptForExport func(t *TempTool, owner string)

// marshalExportedTool serializes a tool for a bundle, first backfilling a
// missing ScriptBody from disk (legacy tools) so the Python/bash script always
// travels with the export. Operates on a copy — the stored record is untouched.
func marshalExportedTool(t TempTool, owner string) (json.RawMessage, error) {
	if t.ScriptBody == "" && ResolveToolScriptForExport != nil {
		ResolveToolScriptForExport(&t, owner)
	}
	return json.Marshal(t)
}

// Dependencies folds in the API credential an api- / toolbox-mode tool
// dispatches through (TempTool.Credential is a name reference — the secret
// stays server-side). shell- and pipeline-mode tools carry their code inline
// and reference no credential, so they contribute none. The bootstrap no_auth
// sentinel is filtered by exportableCredential. Owner scopes the per-user tool
// store, same as ExportArtifact.
func (toolArtifact) Dependencies(db Database, name, owner string) []ArtifactSel {
	t, ok := findOwnedTempTool(db, name, owner)
	if !ok {
		return nil
	}
	deps := tempToolCredDeps(t)
	// The credential a tool dispatches through is resolved for its owner:
	// their own key first, then one lent to them, then the deployment's.
	// The dependency names that same record. By name alone it always meant
	// the deployment's, so a tool on its owner's own credential exported
	// either nothing ("no credential named") or, worse, a deployment
	// credential that happened to share the name, with another address.
	for i := range deps {
		if api := Secure(); api != nil && strings.TrimSpace(owner) != "" {
			if c, ok := api.Resolve(deps[i].Name, owner); ok && strings.TrimSpace(c.Owner) != "" {
				deps[i].Owner = c.Owner
			}
		}
	}
	return deps
}

// RecipeDependencies extracts the same credential reference straight from a
// recipe (the recipe IS a TempTool), for import preview.
func (toolArtifact) RecipeDependencies(_ Database, recipe json.RawMessage, _ string, _ func(typ, name string) bool) []ArtifactSel {
	var t TempTool
	if json.Unmarshal(recipe, &t) != nil {
		return nil
	}
	return tempToolCredDeps(t)
}

// tempToolCredDeps is the one walk behind both dependency interfaces: the
// exportable credential a tool dispatches through, if any.
func tempToolCredDeps(t TempTool) []ArtifactSel {
	cred := strings.TrimSpace(t.Credential)
	if !exportableCredential(cred) {
		return nil
	}
	return []ArtifactSel{{Type: "credential", Name: cred}}
}

// findOwnedTempTool resolves the named temp tool owned by owner, checking the
// persistent (admin-approved) pool first and then the pending queue — the same
// order ExportArtifact uses so a tool and its dependency walk agree on which
// record they mean. Shared by the tool artifact's own dependency walk and by
// cross-type references (an agent that allowlists the tool by name).
func findOwnedTempTool(db Database, name, owner string) (TempTool, bool) {
	owner = strings.TrimSpace(owner)
	name = strings.TrimSpace(name)
	if owner == "" || name == "" {
		return TempTool{}, false
	}
	for _, p := range LoadPersistentTempTools(db, owner) {
		if p.Tool.Name == name {
			return p.Tool, true
		}
	}
	for _, p := range LoadPendingTempTools(db, owner) {
		if p.Tool.Name == name {
			return p.Tool, true
		}
	}
	return TempTool{}, false
}

// importRefusal says why a tool recipe may not be imported under name, or "".
// The rules every authoring path applies to a new name (tool_def's
// checkNewToolName): the lower-case snake_case form, not a registered
// built-in, not a reserved framework name. An import skipped all three, so a
// bundle could queue a tool called send_message or tool_def, and approving it
// put a stub in front of the real tool. Asked where both import paths queue
// (QueuePendingTempToolScoped) and by preview (artifactImportRefuser), so the
// preview and the import agree.
func (toolArtifact) importRefusal(name string) string {
	if !validToolNameStr(name) {
		return "the tool name must be lower-case letters, digits and underscores (at most 64)"
	}
	if _, builtin := LookupChatTool(name); builtin || IsReservedToolName(name) {
		return "this is the name of a built-in tool; rename the tool in the bundle to import it"
	}
	return ""
}

// IsExportableTool reports whether name resolves to a temp tool owned by owner
// that the "tool" artifact type can export. It is the predicate another
// artifact type uses to declare a dependency on a tool it references by name
// (an agent's allowlist) without duplicating the store lookup or reaching into
// tool internals — built-in registered tools and unknown names return false.
func IsExportableTool(db Database, name, owner string) bool {
	_, ok := findOwnedTempTool(db, name, owner)
	return ok
}

func (toolArtifact) ImportArtifact(db Database, recipe json.RawMessage, owner string) (string, string, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return "", "", Error("tool import requires an owner")
	}
	var t TempTool
	if err := json.Unmarshal(recipe, &t); err != nil {
		return "", "", fmt.Errorf("invalid tool recipe: %w", err)
	}
	name := strings.TrimSpace(t.Name)
	if name == "" {
		return "", "", Error("missing tool name")
	}
	t.Name = name
	// A same-named tool already waiting for review is skipped, not replaced:
	// preview says "skip" for it (artifactExists finds pending drafts), and
	// replacing it swapped the code an administrator may be halfway through
	// reading, scope and all, while the preview promised nothing would change.
	for _, p := range LoadPendingTempTools(db, owner) {
		if p.Tool.Name == name {
			return name, "a tool with this name is already waiting for approval; approve or reject that one first", nil
		}
	}
	// Lands in the pending pool for review. An already-active same-named tool
	// makes this return an error (delete-first), which we surface as a skip so
	// the rest of the bundle still imports.
	if err := queuePendingTempTool(db, owner, t, "import"); err != nil {
		return name, err.Error(), nil
	}
	return name, "", nil
}

// ---- skill -------------------------------------------------------------

// skillArtifact makes a SkillRecord portable. The recipe is the record with
// identity stripped: ID / Owner / timestamps zeroed (import mints a fresh ID
// under the importing owner) and the legacy Embedding cache dropped. Bundled
// Tools ([]TempTool) travel INLINE — being self-contained is the point of
// SkillRecord.Tools — with the same on-disk ScriptBody backfill legacy tools
// get on export. AttachedCollections travel as ID references: the corpus
// itself is not portable (yet), so import keeps the references and the
// dependency pass warns that the collections aren't present.
//
// Per-user scope like tools. Import lands the skill DISABLED: a skill injects
// prompt instructions, and its bundled tools load straight into the session
// once the skill is consulted (consulting an allowed skill IS the opt-in — no
// pending-pool gate), so the human review point has to be the admin reading
// the skill and enabling it.
type skillArtifact struct{}

// skillRecipe is a skill's portable form: the record, and the text files it
// carries (skillimport), which live apart from it here and travel inline.
type skillRecipe struct {
	SkillRecord
	Files []skillimport.File `json:"files,omitempty"`
}

func (skillArtifact) ArtifactType() string { return "skill" }

// UserImportable: a skill lands disabled in the importer's own namespace.
func (skillArtifact) UserImportable() bool { return true }
func (skillArtifact) HomeApp() string      { return "/extensions" }

func (skillArtifact) ImportFollowUp() string {
	return "Switched off. Read it, then turn it on in Extensions > Skills."
}

func (skillArtifact) ListArtifacts(db Database) []ArtifactSel {
	store := skillStore(db)
	if store == nil {
		return nil
	}
	var out []ArtifactSel
	for _, u := range store.Keys(skillsTable) {
		for _, s := range LoadSkills(db, u) {
			out = append(out, ArtifactSel{Type: "skill", Name: s.Name, Owner: u})
		}
	}
	return out
}

// findSkillForExport resolves a skill by ID first, then by case-insensitive
// name. ID-first matters: cross-artifact references (an agent's AllowedSkills)
// are IDs, so the dependency closure and the existence probe address skills
// the same way humans' export buttons address them by name.
func findSkillForExport(db Database, owner, nameOrID string) (SkillRecord, bool) {
	id := strings.TrimSpace(nameOrID)
	if id == "" {
		return SkillRecord{}, false
	}
	for _, s := range LoadSkills(db, owner) {
		if s.ID == id {
			return s, true
		}
	}
	return FindSkillByName(db, owner, id)
}

func (skillArtifact) ExportArtifact(db Database, name, owner string) (json.RawMessage, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil, Error("skill export requires an owner")
	}
	s, ok := findSkillForExport(db, owner, name)
	if !ok {
		return nil, fmt.Errorf("no skill named %q for user %q", name, owner)
	}
	// Strip owner + timestamps — the importing install reassigns them — and
	// the Embedding cache (dead weight since activation went LLM-driven).
	// Disabled is a local mute, not part of the skill's shape. ID TRAVELS
	// (same rule as collections/pipelines): it's the key an agent's
	// AllowedSkills references, so preserving it is what lets an agent+skill
	// bundle land with its wiring intact.
	s.Owner = ""
	s.Disabled = false
	s.Embedding = nil
	s.Created = time.Time{}
	s.Updated = time.Time{}
	s.AllowedUsers = nil // who it is shared with here names nobody there
	s.SharedFrom = ""
	s.SharedOmitted = nil
	// Bundled tools ship their scripts inline; backfill any legacy tool whose
	// script still lives only in the on-disk workspace (same rule as the tool
	// artifact's marshalExportedTool). LoadSkills decodes a fresh copy, so
	// mutating here never touches the stored record.
	for i := range s.Tools {
		if s.Tools[i].ScriptBody == "" && ResolveToolScriptForExport != nil {
			ResolveToolScriptForExport(&s.Tools[i], owner)
		}
	}
	return json.Marshal(skillRecipe{SkillRecord: s, Files: skillFiles(db, owner, s.ID)})
}

// Dependencies folds in what the skill references by name: registered temp
// tools from its AllowedTools allowlist, the search connectors behind
// source tool names in that same allowlist (built-ins fail every probe and are
// skipped), the SecureAPI credentials its bundled tools dispatch through,
// and its attached collections. The well-known deployment-knowledge
// collection exists on every install, so it is never a dependency (same
// rule as the bootstrap no_auth credential).
func (skillArtifact) Dependencies(db Database, name, owner string) []ArtifactSel {
	s, ok := FindSkillByName(db, strings.TrimSpace(owner), name)
	if !ok {
		return nil
	}
	return skillRecipeDeps(db, s, owner, nil)
}

// RecipeDependencies extracts the same references straight from a recipe (the
// recipe IS a SkillRecord), for import preview. inBundle lets an allowlisted
// tool traveling in the same bundle count as a portable-tool reference even
// though it isn't in the store yet.
func (skillArtifact) RecipeDependencies(db Database, recipe json.RawMessage, owner string, inBundle func(typ, name string) bool) []ArtifactSel {
	var s SkillRecord
	if json.Unmarshal(recipe, &s) != nil {
		return nil
	}
	return skillRecipeDeps(db, s, owner, inBundle)
}

// skillRecipeDeps is the one walk behind both dependency interfaces. An
// allowlisted name is a tool reference when it resolves to an exportable temp
// tool on this install or (recipe path) travels in the bundle under preview;
// a research source's tool name (pubmed_search) is a reference to its search
// connector, so the source the skill was built to search travels too. Built-in names fail
// every probe and are skipped.
func skillRecipeDeps(db Database, s SkillRecord, owner string, inBundle func(typ, name string) bool) []ArtifactSel {
	seen := map[string]bool{}
	var out []ArtifactSel
	add := func(typ, name, owner string) {
		key := typ + "\x00" + name
		if name == "" || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, ArtifactSel{Type: typ, Name: name, Owner: owner})
	}
	for _, tn := range s.AllowedTools {
		tn = strings.TrimSpace(tn)
		if IsExportableTool(db, tn, owner) || (inBundle != nil && inBundle("tool", tn)) {
			add("tool", tn, owner)
		} else if h, ok := FindSourceHookByToolName(tn); ok {
			add("connector", h.Connector, "")
		}
	}
	for _, bt := range s.Tools {
		if cred := strings.TrimSpace(bt.Credential); exportableCredential(cred) {
			add("credential", cred, "")
		}
	}
	// Collection references carry the skill's owner: collections are per-user
	// artifacts, so the closure/probe resolves them through the owner's pool
	// (an owner-less collection selector can't be exported).
	for _, cid := range s.AttachedCollections {
		if cid = strings.TrimSpace(cid); cid != DeploymentKnowledgeCollectionID {
			add("collection", cid, owner)
		}
	}
	return out
}

func (skillArtifact) ImportArtifact(db Database, recipe json.RawMessage, owner string) (string, string, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return "", "", Error("skill import requires an owner")
	}
	var r skillRecipe
	if err := json.Unmarshal(recipe, &r); err != nil {
		return "", "", fmt.Errorf("invalid skill recipe: %w", err)
	}
	s := r.SkillRecord
	name := strings.TrimSpace(s.Name)
	if name == "" {
		return "", "", Error("missing skill name")
	}
	if _, exists := FindSkillByName(db, owner, name); exists {
		return name, "a skill with this name already exists", nil
	}
	// The traveled ID is preserved (it's what agents in the same bundle
	// reference via AllowedSkills), so a same-ID skill skips, same as a name
	// collision. A legacy recipe without an ID gets a fresh one from
	// SaveSkill. Either way the skill lands DISABLED so nothing an import
	// brought in can steer a conversation or surface its bundled tools before
	// the admin reviews and enables it.
	if id := strings.TrimSpace(s.ID); id != "" {
		for _, ex := range LoadSkills(db, owner) {
			if ex.ID == id {
				return name, "a skill with this id already exists", nil
			}
		}
	}
	// The importer's PUBLISHED skills too. SaveSkill sends a save for an id
	// its author published to the deployment copy, so importing a recipe of
	// one's own published skill wrote the import over the copy everybody
	// uses, disabled, and it vanished for all of them while the result said
	// "imported". Same for the name: a published skill of that name is one
	// the importer already has.
	for _, p := range PublishedSkillsBy(db, owner) {
		if p.ID == strings.TrimSpace(s.ID) {
			return name, "this skill is already published by you; take it back first to replace it", nil
		}
		if strings.EqualFold(strings.TrimSpace(p.Name), name) {
			return name, "you already publish a skill with this name", nil
		}
	}
	// An id somebody else's published skill holds is re-minted, so the import
	// lands as its own record rather than addressing theirs. It costs only the
	// in-bundle wiring to this one skill.
	for _, p := range allDeploymentSkills(db) {
		if p.ID == strings.TrimSpace(s.ID) {
			s.ID = ""
			break
		}
	}
	s.Embedding = nil
	s.Disabled = true
	// A collection from the same bundle that landed first under a re-minted id
	// is what this skill's old id means here (see retargetImportedSkillRefs).
	s.AttachedCollections = remapImportedCollectionRefs(owner, s.AttachedCollections)
	// Share state is this install's fact about a record, never part of the
	// recipe: a list of usernames names strangers here, and SharedFrom only
	// ever describes a recipient's view copy.
	s.AllowedUsers = nil
	s.SharedFrom = ""
	s.SharedOmitted = nil
	saved, err := SaveSkill(db, owner, s)
	if err != nil {
		return name, "", err
	}
	setSkillFiles(db, owner, saved.ID, r.Files)
	return name, "", nil
}

// ---- collection --------------------------------------------------------

// PortableCollection is a Document Collection's wire recipe: metadata plus
// every chunk's TEXT — vectors deliberately do not travel. Embeddings are
// tied to the exporting install's embedding model and dominate the payload
// size, so the importing install re-embeds with its own model instead
// (background pass; see ingestImportedCollectionChunks).
//
// ID is the one identity field that DOES travel (a rule collections
// established, now shared with skills and pipelines): a collection's ID is
// its cross-artifact reference key (skills' AttachedCollections, agents'
// knowledge pickers), so preserving it is what lets a skill+collection
// bundle land with its wiring intact.
type PortableCollection struct {
	ID                 string          `json:"id,omitempty"`
	Name               string          `json:"name"`
	Description        string          `json:"description,omitempty"`
	FilterRules        string          `json:"filter_rules,omitempty"`
	SearchTerms        []string        `json:"search_terms,omitempty"`
	DocsPerRun         int             `json:"docs_per_run,omitempty"`
	ClassifyOnAutofill bool            `json:"classify_on_autofill,omitempty"`
	IngestedURLs       []string        `json:"ingested_urls,omitempty"`
	Chunks             []PortableChunk `json:"chunks,omitempty"`
}

// PortableChunk is one EmbeddedChunk minus everything install-specific: no
// chunk ID (fresh UUIDs on import), no Source tag (derived from the
// collection ID), no Vector/Model (re-embedded on import).
type PortableChunk struct {
	ReportID string `json:"report_id,omitempty"`
	Title    string `json:"title,omitempty"`
	Section  string `json:"section,omitempty"`
	Text     string `json:"text"`
	Date     string `json:"date,omitempty"`
	Locator  string `json:"locator,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Ord      int    `json:"ord,omitempty"` // document order (EmbeddedChunk.Ord); 0 on exports of pre-stamp rows
}

// collectionArtifact makes a Document Collection portable — the first
// artifact type that carries DATA (a corpus) rather than a recipe for a
// capability. Export = metadata + chunk text without vectors; import =
// user-scoped collection under the importing owner, with chunks re-embedded
// in the BACKGROUND so a large corpus doesn't stall the import request
// (until the pass finishes — or when no embedding backend is configured —
// the chunks are still keyword-searchable; vector search skips rows without
// a matching vector).
//
// ListArtifacts enumerates user-scoped collections only: deployment-scoped
// ones (notably the auto-populated deployment-knowledge corpus, which can be
// enormous) never ride along in an "export all", though an explicit
// per-collection export still resolves them.
type collectionArtifact struct{}

func (collectionArtifact) ArtifactType() string { return "collection" }

// UserImportable: a collection lands user-scoped under the importer.
func (collectionArtifact) UserImportable() bool { return true }
func (collectionArtifact) HomeApp() string      { return "/knowledge" }

func (collectionArtifact) ImportFollowUp() string {
	return "Its documents are being indexed in the background; search reaches them shortly."
}

// ContentKind: a corpus is documents, exempt from the export secret scan.
func (collectionArtifact) ContentKind() bool { return true }

func (collectionArtifact) ListArtifacts(_ Database) []ArtifactSel {
	base := CollectionsDB()
	authDB := AuthDB()
	if base == nil || authDB == nil {
		return nil
	}
	var out []ArtifactSel
	for _, u := range AuthListUsers(authDB) {
		udb := UserDB(base, u.Username)
		if udb == nil {
			continue
		}
		var mine []Collection
		named := map[string]int{}
		for _, k := range udb.Keys(CollectionsTable) {
			var c Collection
			if !udb.Get(CollectionsTable, k, &c) {
				continue
			}
			if c.Owner != u.Username || IsDeploymentScope(c) {
				continue
			}
			mine = append(mine, c)
			named[strings.ToLower(strings.TrimSpace(c.Name))]++
		}
		// A name two of them share is selected by id: by name, the export
		// refuses it as ambiguous (findCollectionForExport), and before that
		// refusal both selections exported whichever was touched last, so an
		// account backup silently carried one corpus twice and the other not
		// at all.
		for _, c := range mine {
			sel := c.Name
			if named[strings.ToLower(strings.TrimSpace(c.Name))] > 1 {
				sel = c.ID
			}
			out = append(out, ArtifactSel{Type: "collection", Name: sel, Owner: u.Username})
		}
	}
	return out
}

// findCollectionForExport resolves a collection by ID first, then by
// case-insensitive name. ID-first matters: cross-artifact references (a
// skill's AttachedCollections) are IDs, so the dependency closure and the
// existence probe address collections the same way humans' export buttons
// address them by name.
//
// An ID is exact, so it resolves through everything the owner can read. A NAME
// resolves among the owner's OWN collections only: a colleague's shared
// "Legal" is theirs to export, and matching it here shipped their corpus under
// this owner's bundle whenever it was the most recently touched. Two own
// collections with the name is an error naming both ids, never a silent pick.
func findCollectionForExport(owner, nameOrID string) (Collection, error) {
	udb := UserDB(CollectionsDB(), owner)
	key := strings.TrimSpace(nameOrID)
	if c, ok := LoadCollection(udb, owner, key); ok {
		return c, nil
	}
	matches := ownCollectionsNamed(udb, owner, key)
	switch len(matches) {
	case 0:
		return Collection{}, fmt.Errorf("no collection named %q for user %q", key, owner)
	case 1:
		return matches[0], nil
	}
	var ids []string
	for _, c := range matches {
		ids = append(ids, c.ID)
	}
	sort.Strings(ids)
	return Collection{}, fmt.Errorf("%d collections named %q for user %q (ids %s): export by id",
		len(matches), key, owner, strings.Join(ids, ", "))
}

// collectionChunks reads every chunk under the collection's source tag from
// the store searches actually use: the dedicated VectorDB, falling back to
// the legacy split homes (collections bucket root for user-scoped, RootDB
// for deployment) only when VectorDB isn't up. Sorted for byte-stable
// exports (snapshot order is cache order, not deterministic).
func collectionChunks(c Collection) []EmbeddedChunk {
	src := CollectionSource(c.ID)
	var out []EmbeddedChunk
	if VectorDB != nil {
		out = ChunksForSource(VectorDB, src)
	} else {
		if base := CollectionsDB(); base != nil {
			out = append(out, ChunksForSource(base, src)...)
		}
		if RootDB != nil {
			out = append(out, ChunksForSource(RootDB, src)...)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].ReportID != out[j].ReportID {
			return out[i].ReportID < out[j].ReportID
		}
		if out[i].Section != out[j].Section {
			return out[i].Section < out[j].Section
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (collectionArtifact) ExportArtifact(_ Database, name, owner string) (json.RawMessage, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil, Error("collection export requires an owner")
	}
	c, err := findCollectionForExport(owner, name)
	if err != nil {
		return nil, err
	}
	pc := PortableCollection{
		ID:                 c.ID,
		Name:               c.Name,
		Description:        c.Description,
		FilterRules:        c.FilterRules,
		SearchTerms:        c.SearchTerms,
		DocsPerRun:         c.DocsPerRun,
		ClassifyOnAutofill: c.ClassifyOnAutofill,
		IngestedURLs:       c.IngestedURLs,
	}
	for _, ch := range collectionChunks(c) {
		pc.Chunks = append(pc.Chunks, PortableChunk{
			ReportID: ch.ReportID,
			Title:    ch.Title,
			Section:  ch.Section,
			Text:     ch.Text,
			Date:     ch.Date,
			Locator:  ch.Locator,
			Kind:     ch.Kind,
			Ord:      ch.Ord,
		})
	}
	return json.Marshal(pc)
}

func (collectionArtifact) ImportArtifact(db Database, recipe json.RawMessage, owner string) (string, string, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return "", "", Error("collection import requires an owner")
	}
	var pc PortableCollection
	if err := json.Unmarshal(recipe, &pc); err != nil {
		return "", "", fmt.Errorf("invalid collection recipe: %w", err)
	}
	name := strings.TrimSpace(pc.Name)
	if name == "" {
		return "", "", Error("missing collection name")
	}
	base := CollectionsDB()
	if base == nil {
		return name, "", Error("collections store not initialized")
	}
	udb := UserDB(base, owner)
	// The recipe's ID is preserved (it's what skills in the same bundle
	// reference), so an id the importer can already read — including a
	// deployment-scoped one like deployment-knowledge — skips: the skills
	// reach that collection as they are. The detail says whose it is, so a
	// skip onto somebody else's corpus reads as that and not as "you have it".
	id := strings.TrimSpace(pc.ID)
	if id == "" {
		id = UUIDv4()
	}
	if ex, exists := LoadCollection(udb, owner, id); exists {
		return name, collectionPresentDetail(ex, owner), nil
	}
	// A name collides with the importer's OWN collections only. A colleague's
	// shared "Legal" or the deployment's is not the importer's, and letting it
	// block the import left them no way to have a "Legal" of their own.
	if len(ownCollectionsNamed(udb, owner, name)) > 0 {
		return name, "you already have a collection with this name", nil
	}
	// Chunks are stored under the GLOBAL source collection:<id>, so a traveled
	// ID that some OTHER user's (or a deployment) collection already holds
	// would write this import's text into their corpus. The ID is kept only
	// while no collection anywhere uses it; otherwise it is reminted, and the
	// old one is kept as ImportedFrom so the bundle's skills can follow it.
	origin := ""
	if !importKeepsCollectionID(owner, id) {
		origin, id = id, UUIDv4()
	}
	c := Collection{
		ID:                 id,
		Owner:              owner,
		Name:               name,
		Description:        pc.Description,
		FilterRules:        pc.FilterRules,
		SearchTerms:        pc.SearchTerms,
		DocsPerRun:         pc.DocsPerRun,
		ClassifyOnAutofill: pc.ClassifyOnAutofill,
		IngestedURLs:       pc.IngestedURLs,
		ImportedFrom:       origin,
		Created:            time.Now(),
	}
	SaveCollection(udb, c) // always user-scoped on import; admin can re-scope locally
	if origin != "" {
		retargetImportedSkillRefs(db, owner, origin, id)
	}
	if len(pc.Chunks) > 0 {
		go ingestImportedCollectionChunks(id, name, pc.Chunks)
	}
	return name, "", nil
}

// collectionPresentDetail is the skip reason when the traveled id is already
// readable here, naming whose collection that is.
func collectionPresentDetail(c Collection, owner string) string {
	switch {
	case c.Owner == owner:
		return "a collection with this id already exists"
	case IsDeploymentScope(c):
		return fmt.Sprintf("a collection with this id already exists here (the deployment's %q), so this bundle's skills search that one", c.Name)
	default:
		return fmt.Sprintf("a collection with this id already exists here (%q, shared with you by %s), so this bundle's skills search that one", c.Name, c.Owner)
	}
}

// retargetImportedSkillRefs points the importer's imported skills that name a
// re-minted collection id at the new one. The bundle machinery hands nothing
// from one artifact to the next, and the skill normally lands FIRST (the
// export closure puts a skill before the collections it attaches), so this is
// the collection's half; remapImportedCollectionRefs is the skill's half for
// the opposite order.
//
// Only DISABLED skills, which is how every import lands: a skill the owner has
// enabled and is using is never rewired behind their back. And only a
// reference the owner cannot read, which is every reference to from here, by
// construction: an id they can read skipped the import before it re-minted.
func retargetImportedSkillRefs(db Database, owner, from, to string) {
	for _, s := range LoadSkills(db, owner) {
		if !s.Disabled {
			continue
		}
		hit := false
		for i, cid := range s.AttachedCollections {
			if strings.TrimSpace(cid) == from {
				s.AttachedCollections[i] = to
				hit = true
			}
		}
		if !hit {
			continue
		}
		if _, err := SaveSkillAs(db, owner, s, "collection import re-pointed its collection"); err != nil {
			Log("[artifacts] skill %q: could not re-point collection %s to %s: %v", s.Name, from, to, err)
			continue
		}
		Log("[artifacts] skill %q: collection %s was re-minted on import; now attached to %s", s.Name, from, to)
	}
}

// remapImportedCollectionRefs is retargetImportedSkillRefs for a skill that
// lands AFTER its collection: an attached id the owner cannot read, which one
// of their own collections was imported from, becomes that collection's id. A
// readable id is left alone, since it already names a collection they can use.
func remapImportedCollectionRefs(owner string, ids []string) []string {
	if len(ids) == 0 {
		return ids
	}
	udb := UserDB(CollectionsDB(), owner)
	var from map[string]string
	for i, cid := range ids {
		cid = strings.TrimSpace(cid)
		if cid == "" {
			continue
		}
		if _, ok := LoadCollection(udb, owner, cid); ok {
			continue
		}
		if from == nil {
			from = map[string]string{}
			for _, c := range ListCollections(udb, owner) {
				if c.Owner == owner && c.ImportedFrom != "" {
					from[c.ImportedFrom] = c.ID
				}
			}
		}
		if to, ok := from[cid]; ok {
			ids[i] = to
		}
	}
	return ids
}

// importKeepsCollectionID reports whether an imported collection may keep the
// id it traveled with. Not when any collection holds it, nor when documents
// are filed under it with no collection left (a deleted collection whose text
// stayed behind: taking its id would hand the importer that text). And a
// person's own reports collection is theirs alone: its id names them, and is
// kept only when they import it themselves, as on a move from another
// instance. Anybody else taking it first would have that person's reports
// filed into a collection they own.
func importKeepsCollectionID(owner, id string) bool {
	if who, ok := strings.CutPrefix(id, OwnReportsCollectionPrefix); ok && who != strings.TrimSpace(owner) {
		return false
	}
	if collectionIDInUse(id) {
		return false
	}
	if VectorDB != nil {
		src := CollectionSource(id)
		if len(ChunksWhere(VectorDB, func(c EmbeddedChunk) bool { return c.Source == src })) > 0 {
			return false
		}
	}
	return true
}

// collectionIDInUse reports whether any collection record, in any user's store
// or the deployment table, already holds id. A read error on the user list
// reads as in use: the answer only decides whether to mint a fresh ID, and a
// fresh ID is always safe.
func collectionIDInUse(id string) bool {
	if RootDB != nil {
		var c Collection
		if RootDB.Get(GlobalCollectionsTable, id, &c) {
			return true
		}
	}
	base := CollectionsDB()
	if base == nil || AuthDB == nil {
		return false
	}
	adb := AuthDB()
	if adb == nil {
		return true
	}
	if _, err := adb.TryKeys(AuthTable); err != nil {
		return true
	}
	for _, u := range AuthListUsers(adb) {
		var c Collection
		if UserDB(base, u.Username).Get(CollectionsTable, id, &c) {
			return true
		}
	}
	return false
}

// ingestImportedCollectionChunks is the background re-embed pass behind a
// collection import: each traveled chunk keeps its text and shape but gets a
// fresh ID, this install's embedding, and the collection's source tag. Runs
// off the request goroutine — embedding a large corpus can take minutes.
// Chunks that fail to embed (or arrive with no backend configured) are
// stored WITHOUT a vector: keyword search still reaches them, and
// ReembedUnvectoredChunks fills the gap once the embedder is back (admin
// Maintenance → "Re-embed chunks missing a vector"). Dropping the text to
// force a clean failure would be data loss.
func ingestImportedCollectionChunks(id, name string, chunks []PortableChunk) {
	db := VectorDB
	if db == nil {
		db = CollectionsDB() // legacy pre-VectorDB home for user-scoped chunks
	}
	if db == nil {
		Log("[artifacts] collection %q: no chunk store available; %d chunk(s) not ingested", name, len(chunks))
		return
	}
	cfg := GetEmbeddingConfig()
	src := CollectionSource(id)
	now := time.Now().Format(time.RFC3339)
	var embedded, empty int
	var rows []EmbeddedChunk
	for _, pc := range chunks {
		text := strings.TrimSpace(pc.Text)
		if text == "" {
			continue
		}
		var vec []float32
		if cfg.Enabled {
			if v, err := embedDocumentWith(context.Background(), cfg, embedHeader(pc.Title, pc.Section)+"\n\n"+text); err == nil {
				vec = v
			}
		}
		if len(vec) > 0 {
			embedded++
		} else {
			empty++
		}
		date := strings.TrimSpace(pc.Date)
		if date == "" {
			date = now
		}
		row := EmbeddedChunk{
			ID:       UUIDv4(),
			Source:   src,
			ReportID: pc.ReportID,
			Title:    pc.Title,
			Section:  pc.Section,
			Text:     text,
			Vector:   vec,
			Model:    cfg.spaceStamp(),
			Date:     date,
			Locator:  pc.Locator,
			Kind:     pc.Kind,
			Ord:      pc.Ord,
		}
		rows = append(rows, row)
	}
	putChunks(db, rows)
	InvalidateChunkCache()
	Log("[artifacts] collection %q: ingested %d imported chunk(s) (%d embedded, %d without vectors)",
		name, embedded+empty, embedded, empty)
}

// ---- credential (API) ------------------------------------------------------

// credentialArtifact makes a SecureAPI credential portable. The SecureCredential
// struct is ALREADY secret-free by design — the sensitive material (client
// secret, refresh token, RSA key, api key) lives in a SEPARATE encrypted DB key,
// never in the struct — so the recipe is just the config with runtime/identity
// fields zeroed. On import the config lands as a DRAFT: DISABLED with a
// "(pending)" secret placeholder (via SaveAPIDraft / SaveOAuthDraft), so it is
// inert until the admin supplies the secret in Administrator > Integrations > API Credentials and enables it.
// Global (admin) scope — Owner is ignored. Per-user secrets never travel either;
// each install's users supply their own on their Account page.
type credentialArtifact struct{}

func (credentialArtifact) ArtifactType() string { return "credential" }

func (credentialArtifact) ImportFollowUp() string {
	return "Has no secret yet and is switched off. Add its secret and enable it in Administrator > Integrations > API Credentials."
}

func (credentialArtifact) MissingFollowUp() string {
	return "No credential by this name here. Add one in Extensions > Credentials (or ask an administrator), or the parts that call it will fail."
}

func (credentialArtifact) ListArtifacts(_ Database) []ArtifactSel {
	api := Secure()
	if api == nil {
		return nil
	}
	var out []ArtifactSel
	for _, c := range api.List() {
		out = append(out, ArtifactSel{Type: "credential", Name: c.Name})
	}
	return out
}

func (credentialArtifact) ExportArtifact(_ Database, name, owner string) (json.RawMessage, error) {
	api := Secure()
	if api == nil {
		return nil, Error("secure-api store not initialized")
	}
	// An owner names a person's own credential, reached as a tool's
	// dependency (toolArtifact.Dependencies); none is the deployment's.
	var (
		c  SecureCredential
		ok bool
	)
	if owner = strings.TrimSpace(owner); owner != "" {
		c, ok = api.LoadUser(owner, name)
	} else {
		c, ok = api.Load(name)
	}
	if !ok {
		return nil, fmt.Errorf("no credential named %q", name)
	}
	// Zero the fields that describe a particular install rather than the
	// credential's shape. No secret is present to strip — it was never here.
	c.CreatedAt = time.Time{}
	c.LastUsedAt = time.Time{}
	c.Pending = false
	c.Disabled = false
	// Whose it was and who it was lent to describe this deployment's people,
	// not the credential: it lands as a deployment credential, disabled,
	// for whoever imports it to give a key and enable.
	c.Owner = ""
	c.AllowedUsers = nil
	c.SharedReadOnly, c.SharedReadWrite, c.SharedForAgents = nil, nil, nil
	c.AdminDisabled, c.AdminLendLocked = false, false
	return json.Marshal(c)
}

func (credentialArtifact) ImportArtifact(_ Database, recipe json.RawMessage, _ string) (string, string, error) {
	api := Secure()
	if api == nil {
		return "", "", Error("secure-api store not initialized")
	}
	var c SecureCredential
	if err := json.Unmarshal(recipe, &c); err != nil {
		return "", "", fmt.Errorf("invalid credential recipe: %w", err)
	}
	name := strings.TrimSpace(c.Name)
	if name == "" {
		return "", "", Error("missing credential name")
	}
	// Always a GLOBAL credential, whatever Owner the recipe names. Keeping a
	// traveled Owner would save into that user's namespace, past the global
	// collision check below, onto a record whose stored secret survives the
	// overwrite.
	c.Owner = ""
	if _, exists := api.Load(name); exists {
		return name, "a credential with this name already exists", nil
	}
	c.CreatedAt = time.Time{}
	c.LastUsedAt = time.Time{}
	c.Pending = false
	// Grants this install never made: shares and lend policy name people
	// elsewhere, bindings name tools elsewhere, Managed names a subsystem
	// here that did not create it. Skipping TLS verification is a weakening
	// the admin chooses, not one a file asserts. Restrictions (AllowedUsers,
	// Secured, method and URL limits) travel: a stranger's name in an
	// allowlist grants nobody anything.
	c.SharedReadOnly = nil
	c.SharedReadWrite = nil
	c.SharedForAgents = nil
	c.Lending = ""
	c.ApprovedToolBindings = nil
	c.RevokedToolBindings = nil
	c.Managed = ""
	c.InsecureSkipTLS = false
	// Land inert — every imported credential is a draft the admin reviews and
	// enables. oauth2 / key-style go through their draft-save (which forces
	// disabled + a "(pending)" secret placeholder); a no-auth (url-allowlist-
	// only) credential has no secret, so we save it directly but still
	// DISABLED so nothing an import brought in can dispatch unreviewed.
	c.Disabled = true
	var err error
	switch c.Type {
	case SecureCredOAuth2:
		err = api.SaveOAuthDraft(c)
	case SecureCredNone:
		err = api.Save(c, "")
	case SecureCredAWS:
		// Signing as the machine has no secret to wait for: it lands
		// switched off like the rest, and enabling it is the admin's choice
		// to let it sign as this machine. A key pair waits as a draft.
		if c.AWSMachine {
			err = api.Save(c, "")
		} else {
			err = api.SaveAPIDraft(c)
		}
	default:
		err = api.SaveAPIDraft(c)
	}
	if err != nil {
		return name, "", err
	}
	return name, "", nil
}

// ---- custom app --------------------------------------------------------

// ResolveAgentNameForExport, when set, resolves an agent reference (ID or
// name) in owner's store to the agent's canonical NAME. It exists because a
// custom app binds its chat agent by ID (AppSpec.AgentID), but an agent
// recipe is reborn under a fresh ID on import — only the name survives the
// trip, so export normalizes the reference. Agents live in orchestrate's
// per-user store, which core can't reach; orchestrate wires this from
// Routes(). Unset / unresolvable leaves the reference untouched (best-effort,
// same rule as every dependency walk).
var ResolveAgentNameForExport func(owner, key string) (string, bool)

// customAppArtifact makes a custom app (AppSpec) portable: the declarative
// page, record-store shape, and inline data-source/action scripts travel as
// one recipe; the bound chat agent and any fetch_via credentials the scripts
// name ride along via the dependency closure. The spec store is core-side
// (RootDB user:<owner>), so this registers from init() like skills — no app
// capture needed.
//
// Import lands DISABLED: a spec can carry sandboxed scripts, and the Custom
// Apps index's Enable button is the review gate (same posture as skills'
// disabled draft). Records never travel — a recipe is the app's shape, not
// its data.
type customAppArtifact struct{}

func (customAppArtifact) ArtifactType() string { return "custom_app" }

// UserImportable: an app lands disabled and unshared; sharing stays admin-approved.
func (customAppArtifact) UserImportable() bool { return true }
func (customAppArtifact) HomeApp() string      { return "/apps" }

func (customAppArtifact) ImportFollowUp() string {
	return "Switched off. Read its data-source and action scripts, then Enable it in My Apps."
}

func (customAppArtifact) ListArtifacts(_ Database) []ArtifactSel {
	authDB := AuthDB()
	if authDB == nil {
		return nil
	}
	var out []ArtifactSel
	for _, u := range AuthListUsers(authDB) {
		for _, s := range ListAppSpecs(u.Username) {
			out = append(out, ArtifactSel{Type: "custom_app", Name: s.Slug, Owner: u.Username})
		}
	}
	return out
}

// findAppSpecForExport resolves a custom app by slug first (the storage key
// and the identity ListArtifacts emits), then by case-insensitive display
// name (the recipe's "name" field, which the preview's probes use).
func findAppSpecForExport(owner, slugOrName string) (AppSpec, bool) {
	key := strings.TrimSpace(slugOrName)
	if key == "" {
		return AppSpec{}, false
	}
	if s, ok := LoadAppSpec(owner, key); ok {
		return s, true
	}
	lower := strings.ToLower(key)
	for _, s := range ListAppSpecs(owner) {
		if strings.ToLower(strings.TrimSpace(s.Name)) == lower {
			return s, true
		}
	}
	return AppSpec{}, false
}

func (customAppArtifact) ExportArtifact(_ Database, name, owner string) (json.RawMessage, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil, Error("custom-app export requires an owner")
	}
	spec, ok := findAppSpecForExport(owner, name)
	if !ok {
		return nil, fmt.Errorf("no custom app %q for user %q", name, owner)
	}
	// Which copy of the app this is, and when it was exported: an import of a
	// later export of the same copy is an update to it (app_origin.go).
	origin := AppOrigin{Copy: appCopyID(spec), Exported: time.Now().UTC().Format(time.RFC3339Nano)}
	// Normalize the bound agent ref to the agent's NAME (see
	// ResolveAgentNameForExport). Owner/timestamps are reassigned on import;
	// Disabled is a local mute, not part of the app's shape.
	if ref := strings.TrimSpace(spec.AgentID); ref != "" && ResolveAgentNameForExport != nil {
		if n, resolved := ResolveAgentNameForExport(owner, ref); resolved {
			spec.AgentID = n
		}
	}
	spec.Owner = ""
	spec.Created = ""
	spec.Updated = ""
	spec.ChangedBy, spec.ChangedVia = "", ""
	spec.Disabled = false
	// A verdict from a browser load on THIS host says nothing about the one
	// the recipe lands on; the importer verifies afresh.
	spec.Verify = nil
	// Sharing is deployment-local and owner-scoped (a shared-slug registration /
	// a live capability token in THIS deployment). It must never travel in a
	// bundle: the importer re-shares on their own terms.
	spec.Shared = false
	spec.SharedGroups = nil
	spec.SharedWith = nil
	spec.OfferMCPToShared = false
	spec.Maintainers, spec.Managers = nil, nil
	spec.DataOwner = ""
	spec.PublicToken = ""
	// What the app owns (its agents, pipelines, machines, tools and
	// collections' blueprints) as the files of its folder: an older reader
	// finds no "owned" and imports the app as it always did. Its own agent
	// and pipeline are named by their names, which the importer binds to
	// its copies of them.
	var files map[string][]byte
	if AppOwnedExport != nil {
		var agentName, pipelineName string
		files, agentName, pipelineName = AppOwnedExport(owner, spec.Slug)
		if agentName != "" {
			spec.AgentID = agentName
		}
		if pipelineName != "" {
			spec.PipelineID = pipelineName
		}
	}
	recipe, err := marshalAppWithAssets(spec, owner)
	if err != nil {
		return recipe, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(recipe, &m); err != nil {
		return nil, err
	}
	if len(files) > 0 {
		enc, _ := json.Marshal(files)
		m["owned"] = enc
	}
	enc, _ := json.Marshal(origin)
	m["origin"] = enc
	return json.Marshal(m)
}

// AppOwnedExport, set by the app that keeps agents, is what owner's app slug
// owns as the files of its folder (docs/design/app-history.md, piece F), and
// the names of the agent and pipeline it binds when they are among them ("" when
// not), so an export carries them inside the app rather than as
// dependencies beside it.
var AppOwnedExport func(owner, slug string) (files map[string][]byte, agentName, pipelineName string)

// AppOwnedImport, set by the app that keeps agents, makes what an imported
// app's recipe says it owns (files, as AppOwnedExport wrote them) the app's
// own under owner, and binds the app to its own agent and pipeline. proved
// is whether the import is a proved administrator's own action (an
// administrator taking a shared app over): only then does an app arriving
// shared stay shared through it.
var AppOwnedImport func(owner, slug string, files map[string][]byte, proved bool) error

// appRecipeOwned reads what a custom-app recipe says the app owns.
func appRecipeOwned(recipe json.RawMessage) map[string][]byte {
	var r struct {
		Owned map[string][]byte `json:"owned"`
	}
	if json.Unmarshal(recipe, &r) != nil {
		return nil
	}
	return r.Owned
}

// appBundleAssetsMax bounds the assets one app's recipe carries, encoded.
const appBundleAssetsMax = 32 << 20

// marshalAppWithAssets is the recipe: the spec, plus the app's assets
// (images, sounds, models) as {"assets": {name: base64}}. They used to stay
// behind, so an exported game arrived without its sprites and every <img>
// broke on the other side. The spec's own fields are untouched; a reader of
// an older recipe simply finds no assets.
func marshalAppWithAssets(spec AppSpec, owner string) (json.RawMessage, error) {
	base, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	names, _ := ListAppAssets(owner, spec.Slug)
	if len(names) == 0 {
		return base, nil
	}
	assets := map[string]string{}
	total := 0
	for _, n := range names {
		data, _, err := ReadAppAsset(owner, spec.Slug, n)
		if err != nil {
			continue
		}
		enc := base64.StdEncoding.EncodeToString(data)
		total += len(enc)
		if total > appBundleAssetsMax {
			return nil, fmt.Errorf("app %q's assets come to more than %d MB encoded, over what a bundle carries: remove the large ones, or share them some other way", spec.Slug, appBundleAssetsMax>>20)
		}
		assets[n] = enc
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(base, &m); err != nil {
		return nil, err
	}
	enc, _ := json.Marshal(assets)
	m["assets"] = enc
	return json.Marshal(m)
}

// appRecipeAssets reads the assets a custom-app recipe carries, by name.
// Undecodable entries are dropped.
func appRecipeAssets(recipe json.RawMessage) map[string][]byte {
	var r struct {
		Assets map[string]string `json:"assets"`
	}
	if json.Unmarshal(recipe, &r) != nil || len(r.Assets) == 0 {
		return nil
	}
	out := map[string][]byte{}
	for n, enc := range r.Assets {
		if data, err := base64.StdEncoding.DecodeString(enc); err == nil {
			out[n] = data
		}
	}
	return out
}

// Dependencies folds in what the app references: the chat agent it binds
// (normalized to a name, so the emission matches what the recipe carries) and
// the SecureAPI credentials its data-source/action scripts dispatch through
// (the fetch_via:<cred> sandbox capability). Both are emitted unconditionally
// — a missing agent or credential should warn at import, not vanish.
func (customAppArtifact) Dependencies(_ Database, name, owner string) []ArtifactSel {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil
	}
	spec, ok := findAppSpecForExport(owner, name)
	if !ok {
		return nil
	}
	if ref := strings.TrimSpace(spec.AgentID); ref != "" && ResolveAgentNameForExport != nil {
		if n, resolved := ResolveAgentNameForExport(owner, ref); resolved {
			spec.AgentID = n
		}
	}
	ownsAgent := false
	if AppOwnedExport != nil {
		_, agentName, _ := AppOwnedExport(owner, spec.Slug)
		ownsAgent = agentName != ""
	}
	return customAppRecipeDeps(spec, owner, ownsAgent)
}

// RecipeDependencies extracts the same references straight from a recipe (the
// recipe IS an AppSpec), for import preview. The agent ref is already
// normalized by export, so no store resolution is needed.
func (customAppArtifact) RecipeDependencies(_ Database, recipe json.RawMessage, owner string, _ func(typ, name string) bool) []ArtifactSel {
	var spec AppSpec
	if json.Unmarshal(recipe, &spec) != nil {
		return nil
	}
	// An agent the recipe carries as the app's own is no dependency.
	ownsAgent := false
	for f := range appRecipeOwned(recipe) {
		if strings.HasPrefix(f, "agents/") {
			ownsAgent = true
		}
	}
	return customAppRecipeDeps(spec, strings.TrimSpace(owner), ownsAgent)
}

// customAppRecipeDeps is the one walk behind both dependency interfaces: the
// bound chat agent plus every fetch_via credential named by a data source or
// action's sandbox capabilities. Bootstrap credential sentinels are filtered,
// same as everywhere.
func customAppRecipeDeps(spec AppSpec, owner string, ownsAgent bool) []ArtifactSel {
	seen := map[string]bool{}
	var out []ArtifactSel
	add := func(typ, name, o string) {
		key := typ + "\x00" + name
		if name == "" || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, ArtifactSel{Type: typ, Name: name, Owner: o})
	}
	if ref := strings.TrimSpace(spec.AgentID); ref != "" && !ownsAgent {
		add("agent", ref, owner)
	}
	capCreds := func(caps []string) {
		for _, c := range caps {
			c = strings.TrimSpace(c)
			method, cred, _ := strings.Cut(c, ":")
			if method != "fetch_via" && method != "connect" {
				continue
			}
			if cred = strings.TrimSpace(cred); exportableCredential(cred) {
				add("credential", cred, "")
			}
		}
	}
	for _, ds := range spec.DataSources {
		capCreds(ds.Capabilities)
	}
	for _, ac := range spec.Actions {
		capCreds(ac.Capabilities)
	}
	return out
}

// ImportArtifact reconstitutes a custom app under owner, DISABLED — the spec
// can carry sandboxed scripts, so nothing runs until the owner reviews and
// enables it from the My Apps index. A same-slug app already in owner's
// store skips, never clobbered. Records don't travel, so the imported app
// starts empty.
func (customAppArtifact) ImportArtifact(_ Database, recipe json.RawMessage, owner string) (string, string, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return "", "", Error("custom-app import requires an owner")
	}
	var spec AppSpec
	if err := json.Unmarshal(recipe, &spec); err != nil {
		return "", "", fmt.Errorf("invalid custom-app recipe: %w", err)
	}
	slug := strings.TrimSpace(spec.Slug)
	if slug == "" {
		return strings.TrimSpace(spec.Name), "", Error("missing app slug")
	}
	if appSpecStore(owner) == nil {
		return slug, "", Error("app spec store not initialized")
	}
	// Schema first, before the slug check: a recipe this install cannot read
	// is refused whether or not the slug is free. Refusing beats landing a
	// spec whose sections would render empty and read as the author's bug.
	upgraded, ok := upgradeAppSpec(spec)
	if !ok {
		return slug, "", fmt.Errorf("this app was authored for a newer gohort (app schema %d; this install reads schema %d): upgrade gohort before importing it", spec.SchemaVersion(), appSpecSchema)
	}
	spec = importedAppSpec(upgraded, owner)
	origin := appRecipeOrigin(recipe)
	if _, exists := LoadAppSpec(owner, slug); exists {
		// A later export of the copy this app was taken from is an update to
		// it (app_origin.go); anything else with its slug is skipped.
		if appUpdatesOn() && origin.Copy != "" {
			update, why := appUpdates.For(owner, slug, origin)
			if update {
				detail, err := appUpdates.Import(AppUpdate{Owner: owner, Spec: spec, Owned: appRecipeOwned(recipe), Assets: appRecipeAssets(recipe), Origin: origin})
				if err != nil {
					return slug, "", err
				}
				return slug, "", artifactUpdated(detail)
			}
			if why != "" {
				return slug, why, nil
			}
		}
		return slug, "an app with this slug already exists", nil
	}
	// A new app here, so its own database file, as one made here gets.
	spec = spec.OwnFileByDefault()
	SaveAppSpec(spec)
	// Its assets with it; each is checked as any asset save is (name, type,
	// size), and one refused does not stop the app landing.
	for n, data := range appRecipeAssets(recipe) {
		if _, err := SaveAppAsset(owner, slug, n, data); err != nil {
			Log("[artifacts] app %q: asset %q not imported: %v", slug, n, err)
		}
	}
	// What it owns, made its own here (piece F); the app stays switched off.
	if owned := appRecipeOwned(recipe); len(owned) > 0 {
		if AppOwnedImport == nil {
			return slug, "", Error("this app carries what it owns (its agents, tools, collections), and nothing here can take them in")
		}
		if err := AppOwnedImport(owner, slug, owned, false); err != nil {
			return slug, "", fmt.Errorf("the app was imported, switched off, but what it owns was not all taken in: %w", err)
		}
	}
	// Where it came from, so a later export of that copy can update it.
	if appUpdatesOn() && origin.Copy != "" {
		appUpdates.Imported(owner, slug, origin)
	}
	return slug, "", nil
}

// importedAppSpec is spec, from a recipe, as an import makes it owner's: off,
// shared with nobody, and with nothing of where it was exported that is that
// deployment's (its stamps, its verdict, its last change's note).
func importedAppSpec(spec AppSpec, owner string) AppSpec {
	spec.Slug = strings.TrimSpace(spec.Slug)
	spec.Owner = owner
	spec.Created = ""
	spec.Updated = ""
	spec.Disabled = true
	spec.Verify = nil
	// The key every app made here has ("id" when it names none): left blank,
	// the first change here writes it, and that reads as a change of the
	// app's own beside an update's.
	if strings.TrimSpace(spec.RecordKey) == "" {
		spec.RecordKey = "id"
	}
	// The note of its last change where it was exported is that history's,
	// not this one's: left on, the next save here would be recorded under it.
	spec.ChangeNote = ""
	spec.ChangedBy, spec.ChangedVia = "", ""
	// An imported app is never pre-shared, even if a hand-crafted bundle set the
	// flags — the importer shares on their own terms (and the token would be
	// meaningless in this deployment's index anyway).
	spec.Shared = false
	spec.SharedGroups = nil
	spec.SharedWith = nil
	spec.OfferMCPToShared = false
	spec.Maintainers, spec.Managers = nil, nil
	spec.DataOwner = ""
	spec.PublicToken = ""
	return spec
}

// ImportUpdate: an export of the copy owner's app was taken from is an
// update to it, for the preview to say so.
func (customAppArtifact) ImportUpdate(_ Database, recipe json.RawMessage, owner string) (bool, string) {
	var spec AppSpec
	if json.Unmarshal(recipe, &spec) != nil || strings.TrimSpace(spec.Slug) == "" {
		return false, ""
	}
	origin := appRecipeOrigin(recipe)
	if !appUpdatesOn() || origin.Copy == "" {
		return false, ""
	}
	if _, exists := LoadAppSpec(owner, strings.TrimSpace(spec.Slug)); !exists {
		return false, ""
	}
	update, why := appUpdates.For(owner, strings.TrimSpace(spec.Slug), origin)
	if update {
		return true, "an update to your app from the copy you took it from, merged with your changes since: it waits in My Apps for you to try, then make live"
	}
	return false, why
}

// ---- updates for imported apps -------------------------------------------

// Updates for imported apps (docs/design/app-history.md, "Updates for
// imported apps"). Every export of an app says which copy of it the file was
// made from (AppOrigin): an id of that app where it was exported, and when.
// An import keeps where the app came from; a later export of the same copy,
// imported over it, is an update to it, merged with the changes made here
// since, and waiting as a draft for the person to try and make live. A file
// from any other copy of the app is refused, and so is one older than the
// version taken.

// AppOrigin is the copy of an app an export was made from: its id there
// (appCopyID) and when the export was made (RFC3339).
type AppOrigin struct {
	Copy     string `json:"copy"`
	Exported string `json:"exported"`
}

// appCopyID is an id of the app s, the same for as long as it is this app
// (who owns it, its slug, when it was made) and different for every copy of
// it, an imported copy included. Derived, not stored: an app made before it
// existed has one already.
func appCopyID(s AppSpec) string {
	h := sha256.Sum256([]byte("gohort-app\x00" + strings.TrimSpace(s.Owner) + "\x00" + strings.TrimSpace(s.Slug) + "\x00" + strings.TrimSpace(s.Created)))
	return hex.EncodeToString(h[:12])
}

// appRecipeOrigin is the copy a custom-app recipe says it was exported from;
// the zero AppOrigin for a recipe exported before exports said.
func appRecipeOrigin(recipe json.RawMessage) AppOrigin {
	var r struct {
		Origin AppOrigin `json:"origin"`
	}
	json.Unmarshal(recipe, &r)
	r.Origin.Copy = strings.TrimSpace(r.Origin.Copy)
	r.Origin.Exported = strings.TrimSpace(r.Origin.Exported)
	return r.Origin
}

// AppUpdate is an export of a copy an app here was taken from, imported over
// it: the app as the file has it (made ready for owner as an import makes
// it), what it owns as files, its assets, and the copy it came from.
type AppUpdate struct {
	Owner  string
	Spec   AppSpec
	Owned  map[string][]byte
	Assets map[string][]byte
	Origin AppOrigin
}

// AppUpdateHooks are what an app's import calls, set by the host that keeps
// the apps' history (orchestrate) with RegisterAppUpdates; unset where there
// is none, and an import is then what it always was.
type AppUpdateHooks struct {
	// Imported records where a newly imported app came from.
	Imported func(owner, slug string, origin AppOrigin)
	// For says whether a file exported from origin is an update to owner's
	// app slug: true when it is, else why not ("" when slug simply names
	// another app, which an import skips as it always did).
	For func(owner, slug string, origin AppOrigin) (bool, string)
	// Import takes in an update, as a draft of the app, and says what
	// became of it.
	Import func(u AppUpdate) (string, error)
}

var appUpdates AppUpdateHooks

// RegisterAppUpdates sets the hooks an app's import calls for updates.
func RegisterAppUpdates(h AppUpdateHooks) { appUpdates = h }

// appUpdatesOn reports whether every hook an update needs is set.
func appUpdatesOn() bool {
	return appUpdates.Imported != nil && appUpdates.For != nil && appUpdates.Import != nil
}

// artifactUpdated is an import that updated something already here rather
// than adding it: the bundle importer reports it as "updated", with this as
// what became of it.
type artifactUpdated string

func (e artifactUpdated) Error() string { return string(e) }

// artifactUpdateOffer is an OPTIONAL capability: a type whose import can be an
// update to what is already here says, for the preview, what the import
// would do ("" when it would not be one, else why not as skip).
type artifactUpdateOffer interface {
	ImportUpdate(db Database, recipe json.RawMessage, owner string) (update bool, detail string)
}

// ---- monitor (event monitor) --------------------------------------------

// monitorArtifact makes an EventMonitor portable — the standing trigger that
// watches something (a tool's output, an HTTP value, an LLM-checked
// condition, a webhook) and wakes an agent when it fires. This closes the
// integration-bridge gap: a bridge is "credential + watch monitor", and until
// now a bundle could carry the connector/credential/tool half but the monitor
// arrived nowhere. The dependency walk pulls the watch tool (which pulls its
// credential) and the checker/wake agents, so "export this monitor" produces
// the whole bridge.
//
// EventMonitor is today's LIVE trigger record; the unified ScheduledTrigger
// engine (core/trigger.go) has no authoring surface yet. When that migration
// completes, this type's recipe rules (state stripped, token re-minted,
// paused import) transfer to it directly.
//
// The recipe is the WHEN+GATE+ACTION shape only. Owner, the webhook Token
// (re-minted on import — a traveled secret is either a leak or a lie), the
// edge-trigger state (hashes, baselines, breach/match flags), scheduler
// bookkeeping, and the instance-local delivery targets (WakeSession,
// DeliverChatID — session/chat IDs that mean nothing elsewhere) never
// travel. Agent references (CheckAgent / WakeAgent) are normalized ID→name
// on export, same as pipelines and custom apps. One-shot monitors are
// session-bound awaits, not reusable recipes — they neither list nor export.
//
// Import lands PAUSED: the existing console pause/resume surface is the
// review gate, and resume is what schedules it. Webhook monitors get a fresh
// token at import so they work the moment they're enabled.
type monitorArtifact struct{}

func (monitorArtifact) ArtifactType() string { return "monitor" }

// UserImportable: a monitor lands paused under the importer, with a fresh token.
func (monitorArtifact) UserImportable() bool { return true }
func (monitorArtifact) HomeApp() string      { return "/orchestrate" }

func (monitorArtifact) ImportFollowUp() string {
	return "Paused. Resume it from the Scheduler when you are ready for it to run."
}

func (monitorArtifact) ListArtifacts(db Database) []ArtifactSel {
	if db == nil {
		return nil
	}
	var out []ArtifactSel
	for _, k := range db.Keys(eventMonitorsTable) {
		var m EventMonitor
		if !getEventMonitorRecord(db, k, &m) || m.OneShot {
			continue
		}
		out = append(out, ArtifactSel{Type: "monitor", Name: m.Name, Owner: m.Owner})
	}
	return out
}

// findMonitorForExport resolves a monitor by exact name first (the storage
// key), then case-insensitively.
func findMonitorForExport(db Database, owner, name string) (EventMonitor, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return EventMonitor{}, false
	}
	if m, ok := GetEventMonitor(db, owner, name); ok {
		return m, true
	}
	lower := strings.ToLower(name)
	for _, m := range ListEventMonitors(db, owner) {
		if strings.ToLower(strings.TrimSpace(m.Name)) == lower {
			return m, true
		}
	}
	return EventMonitor{}, false
}

// normalizeMonitorAgents rewrites the checker/wake agent references to agent
// NAMES when they hold IDs (see ResolveAgentNameForExport) — the runtime
// resolves either form, but an imported agent is reborn under a fresh ID.
func normalizeMonitorAgents(m EventMonitor, owner string) EventMonitor {
	if ResolveAgentNameForExport == nil {
		return m
	}
	if ref := strings.TrimSpace(m.CheckAgent); ref != "" {
		if n, ok := ResolveAgentNameForExport(owner, ref); ok {
			m.CheckAgent = n
		}
	}
	if ref := strings.TrimSpace(m.WakeAgent); ref != "" {
		if n, ok := ResolveAgentNameForExport(owner, ref); ok {
			m.WakeAgent = n
		}
	}
	return m
}

func (monitorArtifact) ExportArtifact(db Database, name, owner string) (json.RawMessage, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil, Error("monitor export requires an owner")
	}
	m, ok := findMonitorForExport(db, owner, name)
	if !ok {
		return nil, fmt.Errorf("no monitor named %q for user %q", name, owner)
	}
	if m.OneShot {
		return nil, fmt.Errorf("monitor %q is a one-shot await bound to its session: not a reusable recipe", m.Name)
	}
	// Refuse a recipe that would smuggle a literal secret: the polled URL and
	// the format script travel verbatim, and tool args are passed to the
	// watch tool on every fire.
	argsJSON, _ := json.Marshal(m.ToolArgs)
	for field, val := range map[string]string{
		"url": m.URL, "format_script": m.FormatScript, "tool_args": string(argsJSON),
	} {
		if scanForEmbeddedSecret(val) {
			return nil, fmt.Errorf("monitor %q looks like it hardcodes a secret in %s; route it through a credential before exporting", m.Name, field)
		}
	}
	m = normalizeMonitorAgents(m, owner)
	m.Owner = ""
	m.Token = ""
	m.WakeSession = ""
	m.DeliverChatID = ""
	m.LastHash = ""
	m.LastBody = ""
	m.LastResult = ""
	m.LastBreached = false
	m.LastMatched = false
	m.Paused = false
	m.Created = time.Time{}
	m.NextCheck = time.Time{}
	m.LastFired = time.Time{}
	m.LastChecked = time.Time{}
	m.SchedulerID = ""
	return json.Marshal(m)
}

// Dependencies folds in what the monitor references: the watch tool it
// invokes (or the search connector behind a source's tool name) and the
// checker/wake agents — so exporting a monitor carries the whole bridge
// (monitor → tool → credential) it was built from.
func (monitorArtifact) Dependencies(db Database, name, owner string) []ArtifactSel {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil
	}
	m, ok := findMonitorForExport(db, owner, name)
	if !ok {
		return nil
	}
	return monitorRecipeDeps(db, normalizeMonitorAgents(m, owner), owner, nil)
}

// RecipeDependencies extracts the same references straight from a recipe (the
// recipe IS an EventMonitor), for import preview.
func (monitorArtifact) RecipeDependencies(db Database, recipe json.RawMessage, owner string, inBundle func(typ, name string) bool) []ArtifactSel {
	var m EventMonitor
	if json.Unmarshal(recipe, &m) != nil {
		return nil
	}
	return monitorRecipeDeps(db, m, strings.TrimSpace(owner), inBundle)
}

// monitorRecipeDeps is the one walk behind both dependency interfaces: the
// watch tool (an exportable temp tool, or the search connector behind a
// source's tool name — built-ins fail every probe and are skipped) plus the
// checker and wake agents, emitted unconditionally so a missing agent warns
// at import instead of vanishing.
func monitorRecipeDeps(db Database, m EventMonitor, owner string, inBundle func(typ, name string) bool) []ArtifactSel {
	if owner == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []ArtifactSel
	add := func(typ, name, o string) {
		key := typ + "\x00" + name
		if name == "" || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, ArtifactSel{Type: typ, Name: name, Owner: o})
	}
	if tn := strings.TrimSpace(m.ToolName); tn != "" {
		if IsExportableTool(db, tn, owner) || (inBundle != nil && inBundle("tool", tn)) {
			add("tool", tn, owner)
		} else if h, ok := FindSourceHookByToolName(tn); ok {
			add("connector", h.Connector, "")
		}
	}
	if a := strings.TrimSpace(m.CheckAgent); a != "" {
		add("agent", a, owner)
	}
	if a := strings.TrimSpace(m.WakeAgent); a != "" {
		add("agent", a, owner)
	}
	return out
}

// ImportArtifact reconstitutes a monitor under owner, PAUSED and with fresh
// local state: no edge baselines, no scheduler booking, and — for a webhook
// monitor — a freshly minted token, so the recipe's WHEN+GATE+ACTION shape is
// all that survives the trip. A same-named monitor already in owner's store
// skips, never clobbered. Resume (the existing console surface) is both the
// review gate and what schedules it.
func (monitorArtifact) ImportArtifact(db Database, recipe json.RawMessage, owner string) (string, string, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return "", "", Error("monitor import requires an owner")
	}
	var m EventMonitor
	if err := json.Unmarshal(recipe, &m); err != nil {
		return "", "", fmt.Errorf("invalid monitor recipe: %w", err)
	}
	name := strings.TrimSpace(m.Name)
	if name == "" {
		return "", "", Error("missing monitor name")
	}
	if m.OneShot {
		return name, "", fmt.Errorf("monitor %q is a one-shot await: not importable", name)
	}
	if _, exists := GetEventMonitor(db, owner, name); exists {
		return name, "a monitor with this name already exists", nil
	}
	m.Owner = owner
	m.Paused = true
	m.Token = ""
	if m.Kind == EventKindWebhook {
		m.Token = NewEventToken()
	}
	m.WakeSession = ""
	m.DeliverChatID = ""
	m.LastHash = ""
	m.LastBody = ""
	m.LastResult = ""
	m.LastBreached = false
	m.LastMatched = false
	m.NextCheck = time.Time{}
	m.LastFired = time.Time{}
	m.LastChecked = time.Time{}
	m.SchedulerID = ""
	m.Created = time.Now()
	SaveEventMonitor(db, m)
	return name, "", nil
}

// ---- schedule --------------------------------------------------------------

// scheduleArtifact makes a standing schedule portable: WHAT runs (an agent by
// name, or a pipeline or machine by its traveled id), the brief, and WHEN. It
// travels with the agent it runs, so moving an agent no longer loses the work
// it was doing on a timetable.
//
// Everything that describes a run on this install stays behind: the owner, the
// scheduler handle and next fire, pause and park state, report targets, the
// objective's attempt history, who dispatched it. Import lands it PAUSED and
// unscheduled, with the owner's own Resume as the review gate, the same way an
// imported monitor lands.
//
// Standing schedules only for now. A recurring task has no record of its own
// (it lives as a scheduler entry bound to a chat session), so it needs its
// validation split from its arming before it can land paused.
type scheduleArtifact struct{}

// scheduleRecipe is the portable standing schedule. "schedule" names the kind
// and doubles as the sniff key.
type scheduleRecipe struct {
	Schedule        string    `json:"schedule"` // "standing"
	Name            string    `json:"name"`
	Agent           string    `json:"agent,omitempty"`    // by name
	Pipeline        string    `json:"pipeline,omitempty"` // by id (travels)
	Machine         string    `json:"machine,omitempty"`  // by id (travels)
	Mission         string    `json:"mission,omitempty"`
	Cron            string    `json:"cron,omitempty"`
	StartAt         time.Time `json:"start_at,omitempty"`
	IntervalSeconds int       `json:"interval_seconds,omitempty"`
	Surface         string    `json:"surface,omitempty"`
	Until           string    `json:"until,omitempty"`
	MaxAttempts     int       `json:"max_attempts,omitempty"`

	// The longest gap of a random cadence; without it an export flattens
	// random gaps to the shortest.
	MaxIntervalSeconds int `json:"max_interval_seconds,omitempty"`
	// The daily window an interval schedule keeps to.
	HasWindow     bool `json:"has_window,omitempty"`
	WindowFromMin int  `json:"window_from_min,omitempty"`
	WindowToMin   int  `json:"window_to_min,omitempty"`
}

func (scheduleArtifact) ArtifactType() string { return "schedule" }

// UserImportable: a schedule lands paused under the importer.
func (scheduleArtifact) UserImportable() bool { return true }
func (scheduleArtifact) HomeApp() string      { return "/orchestrate" }

// ImportsLate: it runs an agent that may arrive in the same bundle.
func (scheduleArtifact) ImportsLate() bool { return true }

func (scheduleArtifact) ImportFollowUp() string {
	return "Paused. Resume it from the Scheduler when you are ready for it to run."
}

func (scheduleArtifact) SniffsRecipe(fields map[string]json.RawMessage) bool {
	_, ok := fields["schedule"]
	return ok
}

func (scheduleArtifact) ListArtifacts(db Database) []ArtifactSel {
	if RootDB == nil {
		return nil
	}
	var out []ArtifactSel
	for _, k := range RootDB.Keys(standingAgentsTable) {
		var sa StandingAgent
		if RootDB.Get(standingAgentsTable, k, &sa) && sa.Owner != "" {
			out = append(out, ArtifactSel{Type: "schedule", Name: sa.Name, Owner: sa.Owner})
		}
	}
	return out
}

func scheduleRecipeOf(sa StandingAgent, owner string) scheduleRecipe {
	agent := strings.TrimSpace(sa.AgentID)
	if agent != "" && ResolveAgentNameForExport != nil {
		if n, ok := ResolveAgentNameForExport(owner, agent); ok {
			agent = n
		}
	}
	return scheduleRecipe{
		Schedule: "standing", Name: sa.Name, Agent: agent,
		Pipeline: sa.PipelineID, Machine: sa.MachineID,
		Mission: sa.Mission, Cron: sa.Cron, StartAt: sa.StartAt, IntervalSeconds: sa.IntervalSeconds, MaxIntervalSeconds: sa.MaxIntervalSeconds,
		HasWindow: sa.HasWindow, WindowFromMin: sa.WindowFromMin, WindowToMin: sa.WindowToMin,
		Surface: sa.Surface, Until: sa.Until, MaxAttempts: sa.MaxAttempts,
	}
}

func (scheduleArtifact) ExportArtifact(_ Database, name, owner string) (json.RawMessage, error) {
	owner = strings.TrimSpace(owner)
	sa, ok := GetStandingAgent(RootDB, owner, strings.TrimSpace(name))
	if !ok {
		return nil, fmt.Errorf("no schedule named %q for user %q", name, owner)
	}
	// The brief is handed to the agent verbatim on every run.
	if scanForEmbeddedSecret(sa.Mission) {
		return nil, fmt.Errorf("schedule %q looks like it hardcodes a secret in its brief; move it to a credential before exporting", sa.Name)
	}
	return json.Marshal(scheduleRecipeOf(sa, owner))
}

func (scheduleArtifact) ImportArtifact(_ Database, recipe json.RawMessage, owner string) (string, string, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" || RootDB == nil {
		return "", "", Error("schedule import requires an owner")
	}
	var r scheduleRecipe
	if err := json.Unmarshal(recipe, &r); err != nil {
		return "", "", fmt.Errorf("invalid schedule recipe: %w", err)
	}
	name := strings.TrimSpace(r.Name)
	if name == "" {
		return "", "", Error("missing schedule name")
	}
	if r.Schedule != "" && r.Schedule != "standing" {
		return name, "only standing schedules can be imported", nil
	}
	if _, exists := GetStandingAgent(RootDB, owner, name); exists {
		return name, "a schedule with this name already exists", nil
	}
	sa := StandingAgent{
		Name: name, Owner: owner,
		// By name: the runner resolves an agent by name or id when it fires,
		// and the agent is reborn under a fresh id when it is imported.
		AgentID: strings.TrimSpace(r.Agent), PipelineID: strings.TrimSpace(r.Pipeline), MachineID: strings.TrimSpace(r.Machine),
		Mission: r.Mission, Cron: r.Cron, StartAt: r.StartAt, IntervalSeconds: r.IntervalSeconds, MaxIntervalSeconds: r.MaxIntervalSeconds,
		HasWindow: r.HasWindow, WindowFromMin: r.WindowFromMin, WindowToMin: r.WindowToMin,
		Surface: r.Surface, Until: r.Until, MaxAttempts: r.MaxAttempts,
		Paused: true, StopCause: StoppedByOwner,
		StopNote: "Imported. Nothing runs until you resume it.",
		Created:  time.Now(),
	}
	if err := sa.ValidateTarget(); err != nil {
		return name, "", err
	}
	SaveStandingAgent(RootDB, sa)
	return name, "", nil
}

func scheduleDeps(r scheduleRecipe, owner string) []ArtifactSel {
	var out []ArtifactSel
	if a := strings.TrimSpace(r.Agent); a != "" {
		out = append(out, ArtifactSel{Type: "agent", Name: a, Owner: owner})
	}
	if p := strings.TrimSpace(r.Pipeline); p != "" {
		out = append(out, ArtifactSel{Type: "pipeline", Name: p, Owner: owner})
	}
	if m := strings.TrimSpace(r.Machine); m != "" {
		out = append(out, ArtifactSel{Type: "machine", Name: m, Owner: owner})
	}
	return out
}

func (scheduleArtifact) Dependencies(_ Database, name, owner string) []ArtifactSel {
	sa, ok := GetStandingAgent(RootDB, strings.TrimSpace(owner), strings.TrimSpace(name))
	if !ok {
		return nil
	}
	return scheduleDeps(scheduleRecipeOf(sa, owner), owner)
}

func (scheduleArtifact) RecipeDependencies(_ Database, recipe json.RawMessage, owner string, _ func(typ, name string) bool) []ArtifactSel {
	var r scheduleRecipe
	if json.Unmarshal(recipe, &r) != nil {
		return nil
	}
	return scheduleDeps(r, owner)
}
