// Package extensions is the per-user "capability plane" — the surfaces through
// which a user's agents reach outward: their own API credentials, the tools
// they've had built, the global-tool catalog they opt into, and (rendered here,
// served from /account for OAuth redirect-URI stability) their identity
// connections. It is the user-namespace counterpart to the admin's global
// credential/tool management: everything here is scoped to the calling user.
//
// Reached as its own dashboard tile. Account keeps identity + preferences
// (password, timezone, inbound API keys); Extensions owns outward reach.
package extensions

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/governance"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/promotion"
	"github.com/cmcoffee/gohort/core/textutil"
	"github.com/cmcoffee/gohort/core/toolcat"
	"github.com/cmcoffee/gohort/core/ui"
)

func init() { RegisterApp(new(Extensions)) }

type Extensions struct {
	AppCore
}

func (T Extensions) Name() string         { return "extensions" }
func (T Extensions) SystemPrompt() string { return "" }

// StoreName keeps the app on the data bucket it was born with. Extensions was
// gateways; every credential, tool grant and skill anyone has saved lives under
// that name, and a bucket cannot be renamed in place, so the app follows the
// data rather than the other way round. See core.AppStoreName and the same
// choice in Scribe.
func (T Extensions) StoreName() string { return "gateways" }
func (T Extensions) Desc() string {
	return "Apps: the capabilities your agents draw on, credentials, tools, skills, connections."
}
func (T *Extensions) Init() error { return T.Flags.Parse() }
func (T *Extensions) Main() error {
	Log("gateways is a dashboard-only app. Start with: gohort serve")
	return nil
}

// The app is called what it has always been called on screen. The package,
// the path and the tab now agree with it; only the data bucket still says
// gateways, because a bucket cannot be renamed (see StoreName).
func (T *Extensions) WebPath() string { return "/extensions" }
func (T *Extensions) WebName() string { return "Extensions" }
func (T *Extensions) WebDesc() string {
	return "Credentials, tools, skills, and connections your agents draw on to do their work."
}

// HubTab puts Extensions on the shared top-nav tab row alongside Agents, Bridges,
// and Knowledge — it's the per-user capability surface those agents draw on, so
// it belongs in the same hub. Ordered after the others.
func (T *Extensions) HubTab() (string, int) { return "Extensions", 40 }

// legacyGatewaysPath is where this app lived until it was renamed. Links,
// bookmarks and stored per-user grants still name it, so the old prefix
// redirects here and the grants that named it move over once.
const legacyGatewaysPath = "/gateways"

func (T *Extensions) Routes() {
	RegisterLegacyMount(legacyGatewaysPath, T.WebPath())
	if AuthDB != nil {
		if adb := AuthDB(); adb != nil {
			MigrateAppPathGrants(adb, legacyGatewaysPath, T.WebPath())
		}
	}
	T.HandleFunc("/api/credentials", jsonapi.Methods{
		"GET":    jsonapi.Get(T.DB, T.handleCredentials),
		"POST":   T.credentialPost(),
		"DELETE": jsonapi.Delete(T.DB, T.handleCredentialDelete),
	}.Serve)
	T.HandleFunc("/api/mcp-servers", jsonapi.Methods{
		"GET":    jsonapi.Get(T.DB, T.handleMCPServers),
		"POST":   T.mcpServerPost(),
		"DELETE": jsonapi.Delete(T.DB, T.handleMCPServerDelete),
	}.Serve)
	T.HandleFunc("/api/webhooks", jsonapi.Methods{
		"GET":    jsonapi.Get(T.DB, T.handleWebhooks),
		"POST":   jsonapi.Post(T.DB, T.handleWebhookSave, jsonapi.MaxBody(1<<16)),
		"DELETE": jsonapi.Delete(T.DB, T.handleWebhookDelete),
	}.Serve)
	T.HandleFunc("/api/integrations", T.handleIntegrations)
	T.registerIntegrations()
	T.HandleFunc("/api/tools", jsonapi.Methods{
		"GET":    jsonapi.Get(T.DB, T.listUserTools),
		"POST":   T.userToolPost(),
		"DELETE": jsonapi.Delete(T.DB, T.deleteUserTool),
	}.Serve)
	T.HandleFunc("/api/tool-access", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.handleToolAccess),
		"POST": jsonapi.Post(T.DB, T.handleToolAccessSet),
	}.Serve)
	T.HandleFunc("/api/category-security", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.handleCategorySecurity),
		"POST": jsonapi.Post(T.DB, T.handleCategorySecuritySet),
	}.Serve)
	T.HandleFunc("/api/tool-categories", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.handleUserToolCategories),
		"POST": jsonapi.Post(T.DB, T.handleUserToolCategoriesSet),
	}.Serve)
	T.HandleFunc("/api/promotions", jsonapi.Methods{
		"POST": jsonapi.Post(T.DB, T.handlePromotions),
	}.Serve)
	// The ACL picker's candidate list, served HERE rather than borrowed from
	// another app. It is two lines over a core helper, and pointing the picker
	// at a sibling app's URL would make sharing a skill depend on that app
	// being installed and enabled — and on a relative path resolving against
	// whatever page happened to be open, which is how a picker 404s.
	T.HandleFunc("/api/user-candidates", jsonapi.Get(T.DB, T.handleUserCandidates))
	T.HandleFunc("/api/global-tools", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.handleGlobalTools),
		"POST": jsonapi.Post(T.DB, T.handleGlobalToolAdopt),
	}.Serve)
	T.HandleFunc("/api/global-tools/agents", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.handleAdoptedAgents),
		"POST": jsonapi.Post(T.DB, T.handleAdoptedAgentsSet),
	}.Serve)
	// A skill's Agents: which of the person's agents may use it (skill_agents.go).
	T.HandleFunc("/api/skill-agents", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.handleSkillAgents),
		"POST": jsonapi.Post(T.DB, T.handleSkillAgentsSet),
	}.Serve)
	T.HandleFunc("/api/skills", jsonapi.Methods{
		"GET":    jsonapi.Get(T.DB, T.handleUserSkills),
		"POST":   T.skillPost(),
		"PATCH":  jsonapi.Patch(T.DB, T.handleSkillGrants),
		"DELETE": jsonapi.Delete(T.DB, T.handleSkillDelete),
	}.Serve)
	T.HandleFunc("/api/skills/", T.handleUserSkillOne)
	// Skills other people made the caller a maintainer of (skill_maintainers.go).
	T.HandleFunc("/api/maintained-skills", jsonapi.Methods{
		"GET":   jsonapi.Get(T.DB, T.handleMaintainedSkills),
		"POST":  jsonapi.Post(T.DB, T.handleMaintainedSkillSave),
	}.Serve)
	// A tool's kept versions (tool_revisions.go).
	T.HandleFunc("/api/tools/", T.handleUserToolOne)
	T.HandleFunc("/api/skill-tools", jsonapi.Get(T.DB, T.handleSkillToolOptions))
	T.HandleFunc("/api/skill-read-before", jsonapi.Methods{
		"GET":  jsonapi.Get(T.DB, T.handleReadBefore),
		"POST": jsonapi.Post(T.DB, T.handleReadBeforeSet),
	}.Serve)
	T.HandleFunc("/api/skill-collections", jsonapi.Get(T.DB, T.handleSkillCollectionOptions))
	T.HandleFunc("/", T.servePage)
}

// handleCredentials is the user's OWN API-credential CRUD — the per-user
// counterpart to the admin credential list. Every op is scoped to
// Owner == currentUser: the store keys user-owned creds by (owner, name)
// (Secure().ListUser / LoadUser / DeleteUser / Save with Owner set), so these
// live in the user's namespace and never appear on the admin page. Only the
// simple key-based types are offered here; OAuth2 stays admin-managed. Secrets
// are never returned — GET reports has_secret only.
func (T *Extensions) handleCredentials(c *jsonapi.Call) (any, error) {
	user, q := c.User, c.R.URL.Query()
	type row struct {
		Name            string   `json:"name"`
		Type            string   `json:"type"`
		BaseURL         string   `json:"base_url"`
		AlsoCovers      []string `json:"also_covers"`
		ParamName       string   `json:"param_name,omitempty"`
		Description     string   `json:"description,omitempty"`
		RequiresConfirm bool     `json:"requires_confirm"`
		ConfirmWrites   bool     `json:"confirm_writes"`
		HasSecret       bool     `json:"has_secret"`
		// NeedsKey: an authenticated credential with no key stored (a
		// draft never finished). Every tool on it fails until it is set.
		NeedsKey bool `json:"needs_key"`
		Disabled bool `json:"disabled"`
		Secured  bool `json:"secured"`
		// Lending is the owner's standing answer to "may this be lent at
		// all", as against the two lists below, which are who it is lent
		// to today. A decision about the key, not about an occasion.
		Lending      string `json:"lending"`
		LendingLabel string `json:"lending_label"`
		// The two share lists the pickers edit, plus the one-line summary
		// the table column reads. Who a key reaches is the fact this page
		// exists to let someone control, so it belongs in the list and not
		// only inside an edit form.
		SharedReadOnly  []string `json:"shared_read_only"`
		SharedReadWrite []string `json:"shared_read_write"`
		SharedSummary   string   `json:"shared_summary"`
		// Handover state. A button that stays live after the ask reads as
		// having done nothing, and a second request would just overwrite
		// the first — so the row says it is waiting instead.
		HandoverPending bool `json:"handover_pending"`
		// Added while personal credentials need approval: off until an
		// administrator approves it, which the row says.
		AwaitingApproval bool `json:"awaiting_approval"`
		// Fields are a "fields" credential's fields as its form edits them;
		// a secret one's value is never here.
		Fields []credFieldRow `json:"fields,omitempty"`
	}
	toRow := func(cred SecureCredential) row {
		_, _, stored := Secure().CredentialStatusOwned(user, cred.Name)
		return row{
			Name: cred.Name, Type: cred.Type, BaseURL: cred.BaseURL, AlsoCovers: nonNilList(cred.AlsoCovers), ParamName: cred.ParamName,
			Description: cred.Description, RequiresConfirm: cred.RequiresConfirm, ConfirmWrites: cred.ConfirmWrites,
			HasSecret: cred.Type != SecureCredNone && stored, Disabled: cred.Disabled,
			NeedsKey:        cred.Type != SecureCredNone && !stored,
			Secured:         cred.Secured,
			SharedReadOnly:  nonNilList(cred.SharedReadOnly),
			SharedReadWrite: nonNilList(cred.SharedReadWrite),
			SharedSummary:   shareSummary(cred),
			Lending:         cred.Lending,
			LendingLabel:    lendingListLabel(cred),
			HandoverPending: handoverPending(user, cred.Name),
			AwaitingApproval: cred.AwaitingApproval,
			Fields:           credFieldRows(cred.Fields),
		}
	}
	// ?audit=<name> is the owner's own dispatch ledger for their own key.
	// Sharing a credential and then having no way to see what went out
	// through it would be the worst of both: the owner carries the far
	// end's attribution and cannot read the one record that says who
	// actually made each call.
	if name := strings.TrimSpace(q.Get("audit")); name != "" {
		return credentialLedgerRows(user, name), nil
	}
	// ?lent=1 is the other side of the share: what other people gave THIS
	// user. A share nobody can see is one they cannot use and cannot reason
	// about when a call goes out under somebody else's name.
	if strings.TrimSpace(q.Get("lent")) != "" {
		return lentCredentialRows(user), nil
	}
	// ?name=<name> returns the SINGLE record — the edit form's Source. The
	// secret is never included, so leaving the form's secret field blank keeps
	// the stored value.
	if name := strings.TrimSpace(q.Get("name")); name != "" {
		cred, found := Secure().LoadUser(user, name)
		if !found {
			return nil, jsonapi.NotFound("no such credential")
		}
		// view=security is the Security panel's record (api_security.go).
		if q.Get("view") == "security" {
			return apiSecurityOf(cred), nil
		}
		if q.Get("view") == "read_calls" {
			return readCallsView(cred), nil
		}
		if q.Get("view") == "lends" {
			return credentialLends(user, cred), nil
		}
		return toRow(cred), nil
	}
	rows := []row{}
	for _, cred := range Secure().ListUser(user) {
		rows = append(rows, toRow(cred))
	}
	return rows, nil
}

// credentialPost tells /api/credentials' POST shapes apart by ?action=: a
// lend taken back, the Security panel, the on/off switch, or (no action) the
// whole record.
func (T *Extensions) credentialPost() http.HandlerFunc {
	unlend := jsonapi.Post(T.DB, T.handleCredentialUnlend)
	security := jsonapi.Post(T.DB, T.saveAPISecurity)
	toggle := jsonapi.Post(T.DB, T.handleCredentialToggle)
	readCalls := jsonapi.Post(T.DB, T.handleReadCallsSave)
	save := jsonapi.Post(T.DB, T.handleCredentialSave)
	return func(w http.ResponseWriter, r *http.Request) {
		switch action := strings.TrimSpace(r.URL.Query().Get("action")); action {
		case "unlend":
			unlend(w, r)
		case "security":
			security(w, r)
		case "enable", "disable":
			toggle(w, r)
		case "read_calls":
			readCalls(w, r)
		default:
			save(w, r)
		}
	}
}

// handleCredentialToggle mutes or unmutes a credential without editing it. A
// disabled credential drops out of the agent tool catalog until re-enabled.
// Owner-scoped via SetDisabledOwned, so it only ever touches the user's own
// credential, never a global one of the same name.
func (T *Extensions) handleCredentialToggle(c *jsonapi.Call, _ struct{}) (any, error) {
	q := c.R.URL.Query()
	name := strings.TrimSpace(q.Get("name"))
	if name == "" {
		return nil, jsonapi.BadRequest("missing name")
	}
	if err := Secure().SetDisabledOwned(c.User, name, strings.TrimSpace(q.Get("action")) == "disable"); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// credentialSave is the credential form.
type credentialSave struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	BaseURL string `json:"base_url"`
	// AlsoCovers is a pointer: a form that does not carry it keeps the
	// stored list.
	AlsoCovers  *[]string `json:"also_covers"`
	ParamName   string    `json:"param_name"`
	Description string    `json:"description"`
	Secret      string    `json:"secret"`
	// Fields is a "fields" credential's list, as its form edits it.
	Fields []credFieldRow `json:"fields"`
	// The security fields are the Security panel's (api_security.go).
	// Pointers, so a form that does not carry them (Edit, Add) leaves
	// the stored values alone instead of resetting them to off.
	RequiresConfirm *bool   `json:"requires_confirm"`
	ConfirmWrites   *bool   `json:"confirm_writes"`
	Secured         *bool   `json:"secured"`
	Lending         *string `json:"lending"`
}

// handleCredentialSave creates or edits one of the user's own credentials.
func (T *Extensions) handleCredentialSave(c *jsonapi.Call, body credentialSave) (any, error) {
	user := c.User
	// Only the simple key-based types are user-managed; OAuth2 (and its
	// admin-only client config) stays on the admin surface.
	switch body.Type {
	case SecureCredBearer, SecureCredHeader, SecureCredQuery, SecureCredBasicAuth, SecureCredNone, SecureCredFields:
	default:
		return nil, jsonapi.BadRequest("type must be bearer, header, query, basic_auth, fields, or none")
	}
	// Owner = the calling user: Save keys this into the user's namespace, so
	// it can never touch a global (admin) credential of the same name.
	typed := strings.TrimSpace(body.Name)
	if Secure().TypedName(user, typed) == "" {
		return nil, jsonapi.BadRequest(noNameMsg)
	}
	cred := SecureCredential{
		Name:        Secure().TypedName(user, typed),
		Type:        body.Type,
		BaseURL:     strings.TrimSpace(body.BaseURL),
		ParamName:   strings.TrimSpace(body.ParamName),
		Description: strings.TrimSpace(body.Description),
		Owner:       user,
	}
	// A field credential's secret is its secret fields' values, the ones
	// typed this time (a blank one keeps what is saved).
	secret := body.Secret
	if cred.Type == SecureCredFields {
		cred.Fields, secret = credFieldsFrom(body.Fields)
	}
	// A NEW one answers to the administrator's policy for personal
	// credentials (core/governance): refused, held for approval, or live.
	// An edit to one they have is not adding one.
	// Pointing one at another host is adding a key for that host, as far
	// as an approval goes: it waits for an administrator where new ones do,
	// and where only an administrator adds them.
	var hold bool
	if prev, found := Secure().LoadUser(user, cred.Name); !found {
		var perr error
		if hold, perr = governance.Permit(governance.Credentials, user, RequestIsAdmin(c.R)); perr != nil {
			return nil, jsonapi.Forbidden(perr.Error())
		}
	} else if !sameCredentialHost(prev.BaseURL, cred.BaseURL) {
		h, perr := governance.Permit(governance.Credentials, user, RequestIsAdmin(c.R))
		hold = h || perr != nil
	}
	if prev, found := Secure().LoadUser(user, cred.Name); found {
		cred.RequiresConfirm, cred.ConfirmWrites, cred.Lending = prev.RequiresConfirm, prev.ConfirmWrites, prev.Lending
		cred.AlsoCovers = prev.AlsoCovers
	}
	if body.AlsoCovers != nil {
		cred.AlsoCovers = *body.AlsoCovers
	}
	if body.RequiresConfirm != nil {
		cred.RequiresConfirm = *body.RequiresConfirm
	}
	if body.ConfirmWrites != nil {
		cred.ConfirmWrites = *body.ConfirmWrites
	}
	if body.Lending != nil {
		cred.Lending = *body.Lending
	}
	// Auto-enable on finishing a draft. A draft_api_credential lands
	// DISABLED with a placeholder secret, and Save deliberately preserves
	// Disabled — so pasting the secret here would leave the credential
	// silently disabled and unusable, forcing the user to discover a
	// SEPARATE Enable step (a real point of confusion). If this record was a
	// pending draft (disabled, no real secret) and the user is now providing
	// one, flip it live so saving the secret is all it takes.
	_, wasEnabled, hadSecret := Secure().CredentialStatusOwned(user, cred.Name)
	if err := Secure().Save(cred, secret); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	if hold {
		if err := Secure().HoldForApproval(user, cred.Name); err != nil {
			return nil, jsonapi.Status(http.StatusInternalServerError, err.Error())
		}
	}
	// One waiting for approval stays off with its secret kept: approving
	// it is the administrator's switch, not this one.
	if cur, ok := Secure().LoadUser(user, cred.Name); ok && cur.AwaitingApproval {
		hold = true
	}
	if !hold && !wasEnabled && !hadSecret && strings.TrimSpace(secret) != "" {
		if err := Secure().SetDisabledOwned(user, cred.Name, false); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	}
	// Secured rides its own setter because Save deliberately PRESERVES the
	// flag from the stored record — the field is owned by this toggle, not
	// by the form body, so an edit that never mentions it cannot clear it.
	// Same shape as Disabled above.
	if body.Secured != nil {
		if err := Secure().SetSecuredOwned(user, cred.Name, *body.Secured); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	}
	if cred.Name != typed {
		return map[string]string{"message": "Saved as " + cred.Name + "."}, nil
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleCredentialDelete removes one of the user's own credentials.
func (T *Extensions) handleCredentialDelete(c *jsonapi.Call, _ struct{}) (any, error) {
	name := strings.TrimSpace(c.R.URL.Query().Get("name"))
	if name == "" {
		return nil, jsonapi.BadRequest("missing name")
	}
	if err := Secure().DeleteUser(c.User, name); err != nil {
		return nil, jsonapi.Status(http.StatusInternalServerError, err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// userToolPost and the GET and DELETE beside it are the user's OWN
// persistent-tool surface — the counterpart to
// the admin persistent-tools page, scoped to the calling user's pool. GET lists
// the user's active tools (authored via chat/Builder); DELETE removes one (the
// break-glass "this tool misbehaves, drop it" control). Authoring stays in chat —
// a tool is a script or API definition, not a hand-filled form — so this surface
// is view + delete, not create.
func (T *Extensions) userToolPost() http.HandlerFunc {
	share := jsonapi.Post(T.DB, T.shareUserTool)
	change := jsonapi.Post(T.DB, T.changeUserTool)
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(r.URL.Query().Get("action")) == "share" {
			share(w, r)
			return
		}
		change(w, r)
	}
}

// shareUserTool sets the recipient list, and ONLY the recipient list. Handing
// a colleague a tool is the owner's own rung: it puts the tool in their
// catalog to take, and loads for their agents once they take it. Refused for
// a tool that dispatches through a SECURED credential, because that key's
// access follows the tools an administrator bound to it.
func (T *Extensions) shareUserTool(c *jsonapi.Call, body struct {
	SharedWith []string `json:"shared_with"`
}) (any, error) {
	user, name := c.User, strings.TrimSpace(c.R.URL.Query().Get("name"))
	names, everyone := splitEveryone(body.SharedWith)
	if err := SetPersistentTempToolSharedWith(AuthDB(), user, name, names); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	if d, _, ok := toolEveryone(user, name); ok {
		if err := d.settle(everyone, RequestIsAdmin(c.R)); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	}
	Log("[extensions] user=%q shared tool %q with %d user(s), everyone=%v", user, name, len(names), everyone)
	return jsonapi.Empty(http.StatusNoContent), nil
}

// listUserTools is /api/tools' GET: the user's tools as the page lists them.
func (T *Extensions) listUserTools(c *jsonapi.Call) (any, error) {
	lt := &toolList{T: T, r: c.R, user: c.User, name: strings.TrimSpace(c.R.URL.Query().Get("name"))}
	if one, answered, err := lt.answerOne(); answered {
		return one, err
	}
	lt.pt = startPhases()
	lt.ownRows()
	lt.scopedRows()
	lt.orphanRows()
	lt.pt.mark("orphans")
	lt.twinsAndOrder()
	lt.pt.mark("order")
	lt.pt.logIfSlow(fmt.Sprintf("the tool list (%d rows)", len(lt.rows)))
	return lt.rows, nil
}

// slowBuild is how long a page or list may take to build before it says in
// the log where its time went.
const slowBuild = 300 * time.Millisecond

// phaseTimes records how long each step of building a response took, so a
// slow one names its cost in the log an operator already reads, rather than
// leaving it to be guessed at. Nil-safe, so a step can mark it whether or
// not it is being timed.
type phaseTimes struct {
	start, last time.Time
	steps       []string
}

func startPhases() *phaseTimes {
	now := time.Now()
	return &phaseTimes{start: now, last: now}
}

// mark closes the step running since the last mark under name.
func (p *phaseTimes) mark(name string) {
	if p == nil {
		return
	}
	now := time.Now()
	p.steps = append(p.steps, name+" "+now.Sub(p.last).Round(time.Millisecond).String())
	p.last = now
}

// logIfSlow logs the steps when the whole took longer than slowBuild.
func (p *phaseTimes) logIfSlow(what string) {
	if p == nil {
		return
	}
	if total := time.Since(p.start); total > slowBuild {
		Log("[extensions] %s took %s: %s", what, total.Round(time.Millisecond), strings.Join(p.steps, ", "))
	}
}

type toolRow struct {
	// Key is the ROW's identity, unique across every bucket a name can
	// live in. RowKey used to be the bare name, and a name can exist in
	// several buckets at once — the pool row plus an orphan stashed when
	// its agent was deleted, say. Two rows sharing one key made the UI's
	// row identity flicker between the records: enable the pool copy and
	// the re-render showed the orphan's Disabled badge, which read as
	// "every time I enable it, it gets disabled." Renaming the tool
	// "fixed" it by dodging the twin — the tell that found this.
	Key string `json:"key"`
	// Conflict marks every row whose NAME exists in more than one bucket,
	// so the twin is visible instead of mysterious.
	Conflict bool `json:"conflict"`
	// Shadows says whose same-named tool this one hides: one the user
	// was lent or added from the catalog, which their own copy beats.
	Shadows     string `json:"shadows,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Mode        string `json:"mode,omitempty"`
	Credential  string `json:"credential,omitempty"`
	Category    string `json:"category,omitempty"`
	// CategoryAuto: the category is one gohort filed it under, not one
	// the owner set (core/toolcat). Theirs always wins.
	CategoryAuto bool `json:"category_auto,omitempty"`
	Missing      bool `json:"missing"`
	Shared       bool `json:"shared"`
	// Who the OWNER handed it to, as against Shared, which is the
	// deployment catalog an admin publishes into. Two different rungs
	// and two different columns.
	SharedWith string `json:"shared_with,omitempty"`
	LastUsed   string `json:"last_used,omitempty"`
	// User-managed governance flags (Extensions › Tools toggles).
	Disabled    bool `json:"disabled"`     // off for every agent
	BuilderOnly bool `json:"builder_only"` // exposed to Builder only
	BoundOnly   bool `json:"bound_only"`   // hidden from agents; usable only where bound
	// Never runs without somebody watching: refused on schedules and
	// unattended machine runs, normal in a conversation.
	NoUnattended bool `json:"no_unattended"`
	// Promotion (publish-to-catalog) request state for this tool.
	Requested  bool `json:"requested"`   // a promotion request is pending admin review
	CanRequest bool `json:"can_request"` // eligible to request: not already shared, none pending
	// A published tool's release: what everybody else runs. The row is
	// the owner's working copy, which they may have edited since; an
	// edit reaches nobody until an update is approved.
	Release         string `json:"release,omitempty"` // "Published v3", "... - your copy differs"
	Differs         bool   `json:"differs"`           // working copy is not the published version
	Diff            string `json:"diff,omitempty"`    // published -> working copy, field by field
	CanUpdate       bool   `json:"can_update"`        // differs, and no update request pending
	// An administrator's own tool publishes, and takes an update, without
	// a request to themselves: CanPublish and CanPublishUpdate stand in
	// for CanRequest and CanUpdate on their rows.
	CanPublish       bool `json:"can_publish"`
	CanPublishUpdate bool `json:"can_publish_update"`
	UpdateRequested bool   `json:"update_requested"`  // an update request is pending admin review
	// Session drafts — tools the assistant authored mid-conversation with
	// persist=false. They are real and callable for the life of their chat
	// session, but they vanish when it is deleted, and they were only ever
	// visible from inside that session's Tools modal. Listing them here is
	// the difference between "what has been built for me?" and "what have I
	// kept?" — a user could otherwise lose work they never knew existed.
	Pool      bool `json:"pool"`       // lives in the persistent pool
	Session   bool `json:"session"`    // draft, not kept anywhere
	AgentTool bool `json:"agent_tool"` // bundled onto an agent record
	Orphan    bool `json:"orphan"`     // owning agent was deleted
	Trial     bool `json:"trial"`      // authored mid-chat, unconfirmed
	// DisableOK: this row supports the Disable/Enable toggle. True for pool
	// tools (global governance) AND agent-scoped tools (non-destructive
	// per-agent off) — the two the endpoint honors. Lock / Builder-only stay
	// pool-only, so they keep their own OnlyIf:"pool" gate.
	DisableOK bool `json:"disable_ok"`
	// Agents / AgentList name every agent this tool is scoped to. One row
	// per TOOL, not per (tool, agent) pair — Access is where the
	// per-agent state is changed; this is the at-a-glance version.
	Agents    []string `json:"agents,omitempty"`
	AgentList string   `json:"agent_list,omitempty"`
	// Deletable = has a record of its own to delete (pool or orphan). A
	// session draft is excluded: Discard is its verb, and DELETE would
	// 404 on a tool that lives only in a chat session.
	Deletable bool `json:"deletable"`
	// Exportable = kept in the user's store (pool or agent-scoped), so
	// the per-user export can resolve it. A session draft and an orphan
	// are records awaiting a decision, not things to hand somebody.
	Exportable bool   `json:"exportable"`
	SessionID  string `json:"session_id,omitempty"` // for the keep/drop actions
	AgentID    string `json:"agent_id,omitempty"`
	// Group is the heading this row renders under (ui.Table group_by).
	Group string `json:"group"`
}

// toolList is one GET of Extensions › Tools: a single record when one is
// named, else every row the page lists, from the pool, the agents' kits, the
// legacy session drafts and the orphans, headed and ordered. Each field is a
// local of the method it was cut from; listUserTools is now the order of the
// phases.
type toolList struct {
	T        *Extensions
	r        *http.Request
	user     string
	name     string
	rows     []toolRow
	released map[string]ToolRelease
	admin    bool // the user is an administrator: their own tools publish directly
	scoped   []ScopedTool
	byName   map[string]int
	pt       *phaseTimes // the list's step times; nil for a single-record fetch
}

func (lt *toolList) answerOne() (any, bool, error) {
	r := lt.r
	user := lt.user
	name := lt.name
	// Single-record fetch (?name=) — powers the "View" RecordView and the
	// "Set category" form prefill. Returns the raw TempTool, whose json tags
	// already expose every field (category, command_template, script_body,
	// actions, ...). Scoped to this user's own tools, and it must read the SAME
	// three sources the row listing below builds from — pool, agent-scoped,
	// then session drafts — or View 404s on a row the table just rendered.
	// Agent-scoped was the miss: once an authored tool started committing to
	// the agent that asked for it rather than to a session pool, nearly every
	// row was agent-scoped and every View failed.
	// (Sources can't collide — the scoped/draft listers drop anything
	// shadowed by a committed tool of the same name — but the pool is the
	// source of truth, so it answers first regardless.)
	// ?share=<name> is the recipient list and nothing else. Its own door,
	// so the picker cannot rewrite a command template and the edit form
	// cannot rewrite who has the tool.
	if want := strings.TrimSpace(r.URL.Query().Get("share")); want != "" {
		if d, names, ok := toolEveryone(user, want); ok {
			return map[string]any{"shared_with": withEveryone(names, d.has || d.pending())}, true, nil
		}
		return map[string]any{"shared_with": []string{}}, true, nil
	}
	if name != "" {
		for _, p := range LoadPersistentTempTools(AuthDB(), user) {
			if p.Tool.Name == name {
				return p.Tool, true, nil
			}
		}
		for _, st := range ListScopedTools(user) {
			if st.Shadowed || st.Scope != ScopeAgentTool {
				continue
			}
			if st.Tool.Name == name {
				return st.Tool, true, nil
			}
		}
		for _, d := range ListSessionDrafts(user) {
			if d.Shadowed {
				continue
			}
			if d.Tool.Name == name {
				return d.Tool, true, nil
			}
		}
		return nil, true, jsonapi.NotFound("not found")
	}
	return nil, false, nil
}

func (lt *toolList) ownRows() {
	user := lt.user
	// Tools with no category yet are filed in the background, and show
	// under theirs from the next load (core/toolcat).
	toolcat.Kick(user)
	lt.rows = []toolRow{}
	// Publishes at once only where the save would: a request that proved
	// an administrator, not the name alone.
	lt.admin = RequestIsAdmin(lt.r)
	// The user's own published tools, by name: their releases.
	lt.released = map[string]ToolRelease{}
	for _, rel := range ToolReleases(AuthDB()) {
		if rel.Owner == user {
			lt.released[rel.Name] = rel
		}
	}
	lt.pt.mark("releases")
	// Shared rows only: agent-scoped rows live in the same store now, but
	// they render under "Scoped Tools" (via ListScopedTools), not here.
	shared := SharedUserTools(AuthDB(), user)
	lt.pt.mark(fmt.Sprintf("loading %d shared", len(shared)))
	defer lt.pt.mark("shared rows")
	for _, p := range shared {
		// Dependency check resolves in the USER's namespace (a tool may lean
		// on the user's own credential, which the global-only CredentialStatus
		// wouldn't find).
		missing := false
		if cred := strings.TrimSpace(p.Tool.Credential); cred != "" && !strings.EqualFold(cred, "no_auth") {
			if _, found := Secure().Resolve(cred, user); !found {
				missing = true
			}
		}
		last := ""
		if !p.LastUsedAt.IsZero() {
			last = p.LastUsedAt.Format("2006-01-02")
		}
		r := toolRow{
			Key:  "pool:" + p.Tool.Name,
			Name: p.Tool.Name, Description: p.Tool.Description, Mode: p.Tool.Mode,
			Credential: p.Tool.Credential, Category: toolCategoryOf(user, p.Tool), CategoryAuto: toolCategoryIsAuto(user, p.Tool),
			Missing: missing, LastUsed: last,
			SharedWith: sharedWithSummary(p.SharedWith),
			Disabled:   p.Tool.Disabled, BuilderOnly: p.Tool.BuilderOnly, BoundOnly: p.Tool.BoundOnly, NoUnattended: p.Tool.NoUnattended,
			Pool: true, Deletable: true, DisableOK: true,
			AgentList: poolAgentLine(p.Tool),
			Group: "In my pool (all my agents)",
		}
		lt.shareState(&r, p)
		lt.rows = append(lt.rows, r)
	}
}

// poolAgentLine is a pool tool's Agents value on its card, in the words of
// its Who can use it choice: kept to apps, to Builder, or every agent.
func poolAgentLine(t TempTool) string {
	switch {
	case t.BoundOnly:
		return "Apps only"
	case t.BuilderOnly:
		return "Builder only"
	}
	return "All my agents"
}

// shareState fills a row's place in the deployment catalog from the
// owner's record: published or not, a request pending, and whether the
// working copy has moved on from the published version. The same for a
// pool tool and for one scoped to a few agents: sharing hands others the
// definition, never which of the owner's agents carry it.
//
// A pending request on an unpublished tool asks to publish it; on a
// published one it asks for the working copy to become the next version.
// Two different badges.
func (lt *toolList) shareState(r *toolRow, p PersistentTempTool) {
	if lt.admin {
		defer r.direct()
	}
	pending := PendingPromotion(AuthDB(), lt.user, "tool", p.Tool.Name)
	r.Shared = p.Shared
	r.Requested, r.CanRequest = !p.Shared && pending, !p.Shared && !pending
	rel, ok := lt.released[p.Tool.Name]
	if !ok || !p.Shared || rel.ID != p.ID {
		return
	}
	r.Release = "Everyone runs v" + strconv.Itoa(rel.Version)
	if !rel.Tool.SameDefinition(p.Tool) {
		r.Differs, r.Diff = true, rel.Tool.DefinitionDiff(p.Tool)
		r.Release += " - your copy differs"
	}
	r.UpdateRequested = pending
	r.CanUpdate = r.Differs && !pending
}

// direct swaps a row's requests for an administrator's direct publish: an
// administrator's own tool is theirs to put in the catalog.
func (r *toolRow) direct() {
	r.CanPublish, r.CanRequest = r.CanRequest, false
	r.CanPublishUpdate, r.CanUpdate = r.CanUpdate, false
}

// A sub-agent is labelled with its parent so it doesn't read as a
// top-level agent of the same name.
func (lt *toolList) agentLabel(st ScopedTool) string {
	n := strings.TrimSpace(st.AgentName)
	if n == "" {
		n = st.AgentID
	}
	if p := strings.TrimSpace(st.ParentName); p != "" {
		return p + " ▸ " + n
	}
	return n
}

func (lt *toolList) scopedRows() {
	user := lt.user
	// Agent-scoped tools after the global pool. Sections read: All Agents ->
	// Scoped Tools -> legacy session drafts -> Orphaned.
	//
	// A tool on several agents is listed ONCE, with the agents named in its
	// own column — the same shape the admin table uses. Listing it per agent
	// meant the same tool appeared two or three times with identical actions,
	// and "which agents?" is a property of one tool, not a reason to repeat
	// it. The authoritative per-agent state lives in Access, where it can be
	// changed; the column is the at-a-glance version.
	//
	// Shadowed rows are dropped: a draft already committed under the same
	// name would invite an action that does nothing.
	lt.scoped = ListScopedTools(user)
	lt.pt.mark(fmt.Sprintf("loading %d scoped", len(lt.scoped)))
	// The records behind the scoped rows, for their catalog state: a
	// tool kept to a few agents can still be shared with the deployment.
	records := map[string]PersistentTempTool{}
	for _, p := range LoadPersistentTempTools(AuthDB(), user) {
		if len(p.ScopeAgents) > 0 {
			records[p.Tool.Name] = p
		}
	}
	defer lt.pt.mark("scoped rows")
	lt.byName = map[string]int{} // tool name -> index into rows
	for _, st := range lt.scoped {
		if st.Shadowed || st.Scope != ScopeAgentTool {
			continue
		}
		agent := lt.agentLabel(st)
		if i, seen := lt.byName[st.Tool.Name]; seen {
			lt.rows[i].Agents = append(lt.rows[i].Agents, agent)
			lt.rows[i].AgentList = strings.Join(lt.rows[i].Agents, ", ")
			// Unconfirmed only while EVERY copy is unconfirmed: vouching for
			// it on one agent is vouching for the tool.
			lt.rows[i].Trial = lt.rows[i].Trial && st.Trial
			// Disabled only while EVERY copy is off — if it's live on any agent,
			// the row reads enabled (and Enable/Disable acts on all copies).
			lt.rows[i].Disabled = lt.rows[i].Disabled && st.Tool.Disabled
			continue
		}
		missing := false
		if cred := strings.TrimSpace(st.Tool.Credential); cred != "" && !strings.EqualFold(cred, "no_auth") {
			if _, found := Secure().Resolve(cred, user); !found {
				missing = true
			}
		}
		lt.byName[st.Tool.Name] = len(lt.rows)
		r := toolRow{
			Key:  "scoped:" + st.AgentID + ":" + st.Tool.Name,
			Name: st.Tool.Name, Description: st.Tool.Description, Mode: st.Tool.Mode,
			Credential: st.Tool.Credential, Category: toolCategoryOf(user, st.Tool), CategoryAuto: toolCategoryIsAuto(user, st.Tool), Missing: missing,
			AgentTool: true, Trial: st.Trial, Disabled: st.Tool.Disabled, DisableOK: true,
			AgentID: st.AgentID, Agents: []string{agent}, AgentList: agent,
			Group: "Scoped Tools",
		}
		if p, ok := records[st.Tool.Name]; ok {
			lt.shareState(&r, p)
		}
		lt.rows = append(lt.rows, r)
	}
	// Legacy session drafts keep their per-conversation heading: they are
	// keyed to one session by definition, and they only exist until that
	// conversation is reopened and they migrate.
	for _, st := range lt.scoped {
		if st.Shadowed || st.Scope != ScopeSessionTool {
			continue
		}
		agent := lt.agentLabel(st)
		group := "Session drafts (legacy): " + agent
		if t := strings.TrimSpace(st.SessionTitle); t != "" {
			group += " - " + t
		}
		lt.rows = append(lt.rows, toolRow{
			Key:  "session:" + st.SessionID + ":" + st.Tool.Name,
			Name: st.Tool.Name, Description: st.Tool.Description, Mode: st.Tool.Mode,
			Credential: st.Tool.Credential, Category: toolCategoryOf(user, st.Tool), CategoryAuto: toolCategoryIsAuto(user, st.Tool),
			Session: true, SessionID: st.SessionID, AgentID: st.AgentID, Group: group,
		})
	}
}

func (lt *toolList) orphanRows() {
	user := lt.user
	// Reap expired unconfirmed tools before listing, so the page never shows
	// a row it is about to delete. Opening Extensions › Tools is the moment a user is
	// looking at exactly this, which makes it the honest place to sweep.
	if ReapTrialTools != nil {
		if n := ReapTrialTools(AuthDB(), user); n > 0 {
			Log("[gateways] reaped %d unconfirmed tool(s) for %s", n, user)
		}
	}
	// Orphans last: a tool whose agent was deleted is still the user's, and it
	// was captured precisely so it wouldn't vanish with the record — but it is
	// attached to nothing, so it needs re-homing (Access) or deleting. Without
	// this it was visible only on the admin page.
	for _, o := range LoadOrphanedTempTools(AuthDB(), user) {
		former := strings.TrimSpace(o.FormerAgentName)
		if former == "" {
			former = o.FormerAgentID
		}
		missing := false
		if cred := strings.TrimSpace(o.Tool.Credential); cred != "" && !strings.EqualFold(cred, "no_auth") {
			if _, found := Secure().Resolve(cred, user); !found {
				missing = true
			}
		}
		lt.rows = append(lt.rows, toolRow{
			Key:  "orphan:" + o.Tool.Name,
			Name: o.Tool.Name, Description: o.Tool.Description, Mode: o.Tool.Mode,
			Credential: o.Tool.Credential, Category: toolCategoryOf(user, o.Tool), CategoryAuto: toolCategoryIsAuto(user, o.Tool), Missing: missing,
			Orphan: true, Deletable: true,
			Group: "Orphaned Tools: agent " + former + " was deleted",
		})
	}
}

// Re-heading by what a tool IS FOR rather than where its record lives,
// and re-ordering so the grouping (which follows record order — the
// server owns it) renders cleanly.
//
// Scope answered "who can use this?", which the Agents column already
// answers per row; with forty tools the scope headings mostly said
// "these forty are yours" and the list read as one wall. Category is
// the axis that actually splits it, and it is the axis the tool picker
// and each app's tool list already use — so a tool now sits under the
// same heading everywhere.
//
// Two lifecycle buckets keep their own headings instead of being filed
// by subject: an orphan and a legacy session draft are not kinds of
// tool, they are records awaiting a decision (re-home, keep, discard).
// Filing them by subject would scatter them and lose the only thing the
// user needs to see. They sort last, after everything healthy.
func (lt *toolList) rank(r toolRow) int {
	switch {
	case r.Orphan:
		return 3
	case r.Session:
		return 2
	case strings.TrimSpace(r.Category) == "":
		return 1 // uncategorized sits after the named categories
	default:
		return 0
	}
}

func (lt *toolList) twinsAndOrder() {
	user := lt.user
	// Name-conflict pass: the same name living in more than one bucket is
	// exactly the state that made the old shared RowKey lie, and it stays
	// confusing even with unique keys — a toggle on one row does not touch
	// its twin. Badge every copy so the user can see there IS a twin and
	// delete or re-home the stale one, instead of fighting a record they
	// cannot see.
	//
	// A tool somebody else offers under the same name is a twin too, one the
	// user cannot see from this list: a colleague's they were lent, or one
	// they added from the catalog. Their own copy wins (on its agents, for a
	// scoped one), so the taken tool silently stops running; the badge and
	// the note say so.
	{
		names := map[string]int{}
		for i := range lt.rows {
			names[lt.rows[i].Name]++
		}
		taken := map[string]string{} // name -> whose tool the user took or was lent
		for _, p := range PeerSharedToolsFor(AuthDB(), user) {
			taken[p.Tool.Name] = p.Owner
		}
		for _, p := range AdoptedToolsFor(AuthDB(), user) {
			taken[p.Tool.Name] = p.Owner // the one that would load, when both
		}
		for i := range lt.rows {
			if names[lt.rows[i].Name] > 1 {
				lt.rows[i].Conflict = true
			}
			_, builtin := LookupChatTool(lt.rows[i].Name)
			other, took := taken[lt.rows[i].Name]
			switch {
			case builtin || IsReservedToolName(lt.rows[i].Name):
				// A tool named after a built-in never loads: hydration drops
				// it so the built-in keeps its name. Silent unless said here.
				lt.rows[i].Conflict = true
				lt.rows[i].Shadows = "Named after a built-in tool, which runs instead; rename it to use this one"
			case took && (lt.rows[i].Pool || lt.rows[i].AgentTool):
				lt.rows[i].Conflict = true
				lt.rows[i].Shadows = "Runs instead of " + other + "'s tool of this name"
				if lt.rows[i].AgentTool {
					lt.rows[i].Shadows = "Runs instead of " + other + "'s tool of this name, on these agents"
				}
			}
			lt.rows[i].Exportable = (lt.rows[i].Pool || lt.rows[i].AgentTool) && !lt.rows[i].Session && !lt.rows[i].Orphan
		}
	}
	for i := range lt.rows {
		if lt.rows[i].Orphan || lt.rows[i].Session {
			continue // keep the lifecycle heading built at construction
		}
		if c := strings.TrimSpace(lt.rows[i].Category); c != "" {
			lt.rows[i].Group = c
		} else {
			lt.rows[i].Group = "Uncategorized"
		}
	}
	sort.SliceStable(lt.rows, func(i, j int) bool {
		ri, rj := lt.rank(lt.rows[i]), lt.rank(lt.rows[j])
		if ri != rj {
			return ri < rj
		}
		gi, gj := strings.ToLower(lt.rows[i].Group), strings.ToLower(lt.rows[j].Group)
		if gi != gj {
			return gi < gj
		}
		return strings.ToLower(lt.rows[i].Name) < strings.ToLower(lt.rows[j].Name)
	})
}

// toolChange is a change's body: set_category's category. Every other action
// takes none.
type toolChange struct {
	Category string `json:"category"`
}

// changeUserTool is /api/tools' POST: one change to a tool, named by ?action.
func (T *Extensions) changeUserTool(c *jsonapi.Call, body *toolChange) (any, error) {
	user, name := c.User, strings.TrimSpace(c.R.URL.Query().Get("name"))
	category := ""
	if body != nil {
		category = strings.TrimSpace(body.Category)
	}
	// Governance toggles + category, all on the user's OWN tool record (own
	// namespace, nothing shared):
	//   set_category — claim/clear a grouping label (see Tool.Category).
	//   lock / unlock — freeze the definition against AI modify/delete.
	//   disable / enable — hide from / restore to every agent's catalog.
	//   builder_only_on / builder_only_off — expose to Builder agent only.
	//   keep_draft / drop_draft — resolve a session draft (see below).
	action := c.R.URL.Query().Get("action")
	if name == "" {
		return nil, jsonapi.BadRequest("missing name")
	}
	// Session-draft actions run BEFORE the pool lookup: a draft is by
	// definition not in the persistent pool, so that lookup would 404 it.
	// confirm — the user vouching for a trial tool the assistant authored.
	// It doesn't move the tool; it only clears the unconfirmed mark.
	if action == "confirm" {
		agentID := strings.TrimSpace(c.R.URL.Query().Get("agent_id"))
		if ConfirmAgentTool == nil {
			return nil, jsonapi.Status(http.StatusServiceUnavailable, "confirm unavailable")
		}
		// Vouching for a tool is not per-agent: the row is one TOOL, so
		// confirm clears the mark on every agent holding a copy. Confirming
		// one and leaving the others unconfirmed would let the reaper take
		// copies of a tool the user just approved.
		targets := []string{}
		if agentID != "" {
			targets = append(targets, agentID)
		} else {
			for _, st := range ListScopedTools(user) {
				if st.Scope == ScopeAgentTool && st.Tool.Name == name && st.Trial {
					targets = append(targets, st.AgentID)
				}
			}
		}
		if len(targets) == 0 {
			return nil, jsonapi.NotFound("not found")
		}
		for _, id := range targets {
			if err := ConfirmAgentTool(AuthDB(), user, id, name); err != nil {
				return nil, jsonapi.BadRequest(err.Error())
			}
		}
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	if action == "keep_draft" || action == "drop_draft" {
		sid := strings.TrimSpace(c.R.URL.Query().Get("session_id"))
		if sid == "" {
			return nil, jsonapi.BadRequest("missing session_id")
		}
		// Resolve from the session that owns it, not by name alone: two
		// sessions can hold different drafts under the same name.
		found := false
		for _, d := range ListSessionDrafts(user) {
			if !d.Shadowed && d.SessionID == sid && d.Tool.Name == name {
				found = true
				break
			}
		}
		if !found {
			return nil, jsonapi.NotFound("no session draft " + name + " in that session")
		}
		if action == "drop_draft" {
			RemoveSessionTempTool(AuthDB(), sid, name)
			return jsonapi.Empty(http.StatusNoContent), nil
		}
		// Where a kept draft lands — the user-wide pool (every agent) or the
		// agent whose session built it. This is the same session-vs-global
		// choice the in-chat Tools modal offers, routed through the same
		// implementation so both behave identically (including stripping a
		// now-redundant agent copy on a global keep). Default global: it is
		// the answer for most keeps and the one with no agent dependency.
		target := ScopeTargetGlobal
		if strings.EqualFold(strings.TrimSpace(c.R.URL.Query().Get("target")), ScopeTargetAgent) {
			target = ScopeTargetAgent
		}
		agentID := ""
		for _, d := range ListSessionDrafts(user) {
			if d.SessionID == sid && d.Tool.Name == name {
				agentID = d.AgentID
				break
			}
		}
		if _, err := PromoteScopedTool(user, agentID, sid, name, target); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	// withdraw — the owner taking their published tool back out of the
	// deployment catalog. Publishing is an administrator's to grant;
	// withdrawing is the owner's to do. Everyone who added it stops
	// loading it, and the last approved version is kept.
	if action == "withdraw" {
		if err := SetPersistentTempToolShared(AuthDB(), user, name, false); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	var tt *TempTool
	for _, p := range LoadPersistentTempTools(AuthDB(), user) {
		if p.Tool.Name == name {
			t := p.Tool // copy; UpdatePersistentTempTool replaces the whole TempTool
			tt = &t
			break
		}
	}
	if tt == nil {
		// Agent-scoped fallback. The tool has no pool record — it lives on one
		// or more agent records — so the pool lookup above legitimately misses
		// it. Category is a property of the TOOL, not of one attachment, so it
		// writes to every agent holding a copy; the same reasoning confirm uses
		// above, and leaving copies on other agents under the old label would
		// scatter one tool across two headings.
		//
		// set_category, disable, and enable apply to a scoped tool by writing
		// the changed field back onto the agent record(s) that hold it (the
		// same load→patch→Attach the pool path uses via UpdatePersistentTempTool,
		// but owner-scoped to the agent). disable/enable are non-destructive:
		// the tool stays bundled — its definition survives and Builder can still
		// repair it — it just stops loading into the agent's kit (see the
		// tool.Disabled skip in runner.go). Lock / Builder-only remain pool-only.
		switch action {
		case "set_category", "disable", "enable":
		default:
			return nil, jsonapi.BadRequest("this action applies to pool tools only: " + name + " is scoped to an agent")
		}
		if AttachToolToAgent == nil {
			return nil, jsonapi.Status(http.StatusServiceUnavailable, "agent-scoped update unavailable")
		}
		updated := 0
		for _, st := range ListScopedTools(user) {
			if st.Shadowed || st.Scope != ScopeAgentTool || st.Tool.Name != name {
				continue
			}
			t := st.Tool // copy; Attach replaces the whole record on that agent
			switch action {
			case "set_category":
				t.Category = category
			case "disable":
				t.Disabled = true
			case "enable":
				t.Disabled = false
			}
			if err := AttachToolToAgent(AuthDB(), user, st.AgentID, t); err != nil {
				return nil, jsonapi.BadRequest(err.Error())
			}
			updated++
		}
		if updated == 0 {
			return nil, jsonapi.NotFound("not found")
		}
		return jsonapi.Empty(http.StatusNoContent), nil
	}
	switch action {
	case "set_category":
		// Free-form: a tool may coin a new category by name; the admin
		// ToolGroup registry only supplies optional descriptions for
		// categories that have a registered entry. The label lives on the
		// user's own tool record, so this touches nothing outside their
		// namespace — no per-user group store needed.
		tt.Category = category
	case "disable":
		tt.Disabled = true
	case "enable":
		tt.Disabled = false
	case "builder_only_on":
		tt.BuilderOnly = true
	case "builder_only_off":
		tt.BuilderOnly = false
	case "bound_only_on":
		tt.BoundOnly = true
		// Mutually exclusive with Builder-only, which is a different
		// statement: one reserves a tool for authoring, the other says it
		// belongs to whatever binds it. Holding both would leave the
		// selector describing a state no filter produces.
		tt.BuilderOnly = false
	case "bound_only_off":
		tt.BoundOnly = false
	default:
		return nil, jsonapi.BadRequest("unknown action")
	}
	if !UpdatePersistentTempTool(AuthDB(), user, *tt) {
		return nil, jsonapi.BadRequest("update failed")
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// deleteUserTool is /api/tools' DELETE: the tool dropped.
func (T *Extensions) deleteUserTool(c *jsonapi.Call, _ struct{}) (any, error) {
	user, name := c.User, strings.TrimSpace(c.R.URL.Query().Get("name"))
	if name == "" {
		return nil, jsonapi.BadRequest("missing name")
	}
	// An orphan isn't in the pool, so the pool delete would 404 it — discard
	// it from the orphan store instead. Checked first because that is the
	// only place it lives.
	for _, o := range LoadOrphanedTempTools(AuthDB(), user) {
		if o.Tool.Name == name {
			if !RemoveOrphanedTempTool(AuthDB(), user, name) {
				return nil, jsonapi.NotFound("not found")
			}
			return jsonapi.Empty(http.StatusNoContent), nil
		}
	}
	if err := DeletePersistentTempTool(AuthDB(), user, name); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleUserSkills is the user's OWN skills surface — the per-user counterpart to
// the admin Skills section, scoped to the calling user's pool. Skills are behavior
// packets the assistant draws on in its own context (see the admin section for the
// full model). Authoring stays in Builder/chat — a skill is instructions plus
// optional knowledge, not a hand-filled form — so this surface is view + toggle +
// delete, mirroring "Extensions › Tools". GET lists; POST ?action=enable|disable mutes/unmutes
// without a full round-trip (skillPost); DELETE removes one.
func (T *Extensions) handleUserSkills(c *jsonapi.Call) (any, error) {
	user := c.User
	// Single-record fetch (?id=) — prefills the Edit form with the BEHAVIOR
	// fields the user may edit (triggers as the list the tags editor
	// takes). Builder-managed fields (bundled Tools, AllowedTools,
	// AttachedCollections) are intentionally omitted — this surface edits
	// behavior, not capability grants.
	if id := strings.TrimSpace(c.R.URL.Query().Get("id")); id != "" {
		if own, ok := findOwnSkill(user, id); ok {
			s := own.SkillRecord
			out := map[string]any{
				"id":           s.ID,
				"name":         s.Name,
				"description":  s.Description,
				"triggers":     append([]string{}, s.Triggers...),
				"instructions": s.Instructions,
			}
			out["conditions"] = s.ConditionRows()
			// ?view=form is the behaviour form's own load. It leaves
			// the grants out: a form posts back the whole record it
			// loaded, so a grant on the wire here would be written back
			// on Save as it stood when the row opened, undoing any chip
			// flipped since.
			if c.R.URL.Query().Get("view") != "form" {
				out["allowed_tools"] = nonNilStrings(s.AllowedTools)
				out["attached_collections"] = nonNilStrings(s.AttachedCollections)
				// The picker reads what it will post back, so the field
				// has to be on the wire or it opens empty and the first
				// save silently clears the share.
				// Everyone first while the skill is shared with everybody or
				// waiting for an administrator to agree.
				own, _ := findOwnSkill(user, s.ID)
				d := skillEveryone(own)
				out["allowed_users"] = withEveryone(nonNilStrings(s.AllowedUsers), d.has || d.pending())
				// The Maintainer mark on each person, on the same picker.
				out["maintainers"] = nonNilStrings(s.Maintainers)
			}
			return out, nil
		}
		return nil, jsonapi.NotFound("not found")
	}
	// Wire shape omits the embedding (a large float32 array the UI never
	// needs) and the instructions/tools bodies (managed in Builder).
	type row struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		// The trigger count in words, for the list ("2 triggers"); blank for
		// none, so a row does not carry a bare "0".
		Triggers string `json:"triggers,omitempty"`
		Disabled bool   `json:"disabled"`
		Updated  string `json:"updated,omitempty"`
		// The conditions in a few words, for a skill that applies by case;
		// empty for every other skill, so the column says nothing.
		Conditions string `json:"conditions,omitempty"`
		// The agents that have it, named; blank when none (skill_agents.go).
		Agents string `json:"agents,omitempty"`
		// The tool calls it is read before, as words (skill_read_before.go).
		ReadBefore string `json:"read_before,omitempty"`
		// The tools it may call and the collections it may search, named
		// (skill_grants_card.go).
		AllowedTools string `json:"allowed_tools,omitempty"`
		Collections  string `json:"collections,omitempty"`
		// Where this skill sits on the three rungs. A published skill has
		// left the author's pool, so without listing it here they would
		// watch it disappear and have no way back.
		Published      bool `json:"published"`
		PublishPending bool `json:"publish_pending"`
		// An edit to a published skill waits on an administrator; until
		// then everybody keeps the published text.
		EditPending bool `json:"edit_pending"`
		CanPublish     bool `json:"can_publish"`
		// An administrator's own skill publishes at once, as their own
		// tool does: no request to themselves.
		PublishNow bool `json:"publish_now"`
	}
	// As the publish itself decides: a request that proved an administrator.
	admin := RequestIsAdmin(c.R)
	colNames := userCollectionNames(user)
	toSkillRow := func(s SkillRecord, published bool) row {
		updated := ""
		if !s.Updated.IsZero() {
			updated = s.Updated.Format("2006-01-02")
		}
		pending := !published && skillPublishPending(user, s.Name)
		return row{
			ID: s.ID, Name: s.Name, Description: s.Description,
			Triggers: triggerCount(s.Triggers), Disabled: s.Disabled, Updated: updated,
			Conditions: s.ConditionLine(), ReadBefore: readBeforeLine(s.ReadBefore),
			AllowedTools: strings.Join(nonNilStrings(s.AllowedTools), ", "),
			Collections:  collectionNames(colNames, s.AttachedCollections),
			Published: published, PublishPending: pending, EditPending: published && s.AwaitingApproval,
			CanPublish: !published && !pending && !admin,
			PublishNow: !published && !pending && admin,
		}
	}
	// ?deployment=1 is what the deployment publishes, for everybody. These
	// activate on your turns whether or not you went looking for them, so
	// there is a page that says which.
	if strings.TrimSpace(c.R.URL.Query().Get("deployment")) != "" {
		rows := []row{}
		for _, s := range DeploymentSkills(AuthDB()) {
			rows = append(rows, toSkillRow(s, true))
		}
		return rows, nil
	}
	rows := []row{}
	for _, s := range LoadSkills(AuthDB(), user) {
		r := toSkillRow(s, false)
		r.Agents = skillAgentLine(user, s.ID)
		rows = append(rows, r)
	}
	// Plus the ones this user published, which left their pool for the
	// deployment's. Still theirs to edit and to take back, and a muted one
	// is listed too: DeploymentSkills hides it from everybody's turns, and
	// hiding it from its author would leave no row to Enable it from.
	for _, s := range PublishedSkillDrafts(AuthDB(), user) {
		rows = append(rows, toSkillRow(s, true))
	}
	return rows, nil
}

// skillPost tells /api/skills' POST shapes apart by ?action=: taking a
// published skill back, the mute switch, or (no action) the form's save.
func (T *Extensions) skillPost() http.HandlerFunc {
	unpublish := jsonapi.Post(T.DB, T.handleSkillUnpublish)
	toggle := jsonapi.Post(T.DB, T.handleSkillToggle)
	save := jsonapi.Post(T.DB, T.handleSkillSave)
	return func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimSpace(r.URL.Query().Get("action")) {
		case "unpublish":
			unpublish(w, r)
		case "enable", "disable":
			toggle(w, r)
		default:
			save(w, r)
		}
	}
}

// handleSkillUnpublish takes a published skill back, which is the author's
// alone: nobody needs permission to stop publishing something they wrote. It
// returns to their own pool, without the bundled tools, which were dropped when it
// went out and are not the record everybody has been using.
func (T *Extensions) handleSkillUnpublish(c *jsonapi.Call, _ struct{}) (any, error) {
	id := strings.TrimSpace(c.R.URL.Query().Get("id"))
	if id == "" {
		return nil, jsonapi.BadRequest("missing id")
	}
	if err := NarrowSkillToOwner(AuthDB(), c.User, id); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleSkillToggle mutes or unmutes a skill without touching the definition.
func (T *Extensions) handleSkillToggle(c *jsonapi.Call, _ struct{}) (any, error) {
	id := strings.TrimSpace(c.R.URL.Query().Get("id"))
	if id == "" {
		return nil, jsonapi.BadRequest("missing id")
	}
	found, ok := findOwnSkill(c.User, id)
	if !ok {
		return nil, jsonapi.NotFound("skill not found")
	}
	found.Disabled = strings.TrimSpace(c.R.URL.Query().Get("action")) == "disable"
	if _, err := found.save(RequestIsAdmin(c.R)); err != nil {
		return nil, err
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// skillSave is the skill form.
type skillSave struct {
	Name         string        `json:"name"`
	Description  string        `json:"description"`
	Triggers     skillTriggers `json:"triggers"`
	Instructions string        `json:"instructions"`
	// The conditions as the form's rows. A pointer, so a form that did not
	// carry them (a chip picker) leaves them alone; an empty list clears.
	Conditions *[]map[string]any `json:"conditions"`
	// Pointers, so a form that did not carry a grant leaves it alone
	// while one that carried an empty list clears it. The chip
	// pickers post the whole record; the behaviour form posts neither.
	AllowedTools        *[]string `json:"allowed_tools"`
	AttachedCollections *[]string `json:"attached_collections"`
	// Who else may USE this skill. Same absent-means-unchanged rule as
	// the two above, so the behaviour form does not wipe a share it
	// never showed.
	AllowedUsers *[]string `json:"allowed_users"`
	// Who of them may also maintain it (SkillRecord.Maintainers).
	Maintainers *[]string `json:"maintainers"`
}

// conditions reads the form's condition rows, validated here rather than at
// the store: the error has to say what is missing while the person still has
// the form on screen. Nil when the form did not carry them.
func (body skillSave) conditions() ([]SkillCase, error) {
	if body.Conditions == nil {
		return nil, nil
	}
	// With the instructions the save carries: the If applies them.
	parsed := SkillRecord{Instructions: body.Instructions}
	parsed.SetConditionRows(*body.Conditions)
	if probs := parsed.ConditionProblems(); len(probs) > 0 {
		return nil, jsonapi.BadRequest(strings.Join(probs, "; "))
	}
	return parsed.Conditions, nil
}

// handleSkillSave creates (no ?id=) or edits (?id=) a skill's BEHAVIOR fields
// directly (name, description, triggers, instructions). An edit
// load-then-mutates so Builder-managed capability fields (bundled Tools,
// AllowedTools, AttachedCollections) are preserved. This form CANNOT set
// those grants — a form-authored skill is pure behavior; anything that
// ships code or grants tools stays in Builder. Own namespace only.
func (T *Extensions) handleSkillSave(c *jsonapi.Call, body skillSave) (any, error) {
	user, id := c.User, strings.TrimSpace(c.R.URL.Query().Get("id"))
	conditions, err := body.conditions()
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		return nil, jsonapi.BadRequest("name is required")
	}
	// A create (no id) always lands in the caller's own pool.
	rec := ownedSkill{user: user}
	if id != "" {
		found, ok := findOwnSkill(user, id) // preserves Tools / AllowedTools / AttachedCollections
		if !ok {
			return nil, jsonapi.NotFound("skill not found")
		}
		rec = found
	}
	if rec.published && (nonEmpty(body.AllowedUsers) || nonEmpty(body.Maintainers)) {
		return nil, jsonapi.BadRequest(publishedShareRefusal)
	}
	// One name, one skill, per person: a create or a rename onto a name
	// they already have (here or published) is refused. Two of their
	// skills under one name is a name that picks neither, in this list and
	// in every agent that names it. An edit that keeps its name is not
	// checked, so a duplicate older data already holds can still be fixed.
	if id == "" || !strings.EqualFold(strings.TrimSpace(rec.Name), name) {
		if other, taken := ownSkillNamed(user, name, id); taken {
			return nil, jsonapi.Status(http.StatusConflict, "you already have a skill called "+other.Name+"; pick another name, or edit that one")
		}
	}
	rec.Name = name
	rec.Description = strings.TrimSpace(body.Description)
	rec.Instructions = body.Instructions
	rec.Triggers = []string(body.Triggers)
	if body.Conditions != nil {
		rec.Conditions = conditions
	}
	if body.AllowedTools != nil {
		rec.AllowedTools = *body.AllowedTools
	}
	if body.AttachedCollections != nil {
		rec.AttachedCollections = *body.AttachedCollections
	}
	if body.AllowedUsers != nil {
		rec.AllowedUsers = *body.AllowedUsers
	}
	if body.Maintainers != nil {
		rec.Maintainers = *body.Maintainers
	}
	if _, err := rec.save(RequestIsAdmin(c.R)); err != nil {
		return nil, err
	}
	// A new skill does nothing until an agent is given it, and that happens
	// on the agent's page, not here: say so, or "Saved" reads as done.
	if id == "" {
		return map[string]string{"message": "Saved. No agent uses it yet: on an agent's page, Configure, Skills, add " + rec.Name + "."}, nil
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleSkillGrants is the grant pickers' PATCH: each sends only its own
// field, so flipping one chip cannot write back another picker's list, or the
// behaviour form's text, as they stood when the row opened.
func (T *Extensions) handleSkillGrants(c *jsonapi.Call, body struct {
	AllowedTools        *[]string `json:"allowed_tools"`
	AttachedCollections *[]string `json:"attached_collections"`
	AllowedUsers        *[]string `json:"allowed_users"`
	Maintainers         *[]string `json:"maintainers"`
}) (any, error) {
	id := strings.TrimSpace(c.R.URL.Query().Get("id"))
	if id == "" {
		return nil, jsonapi.BadRequest("missing id")
	}
	if body.AllowedTools == nil && body.AttachedCollections == nil && body.AllowedUsers == nil && body.Maintainers == nil {
		return nil, jsonapi.BadRequest("nothing to change")
	}
	rec, found := findOwnSkill(c.User, id)
	if !found {
		return nil, jsonapi.NotFound("skill not found")
	}
	// Everyone rides in the share list. Taking it out of a published skill
	// brings the skill back to its author first, so the names posted with it
	// land on the skill they are for; while Everyone holds, it reaches them
	// already, and names are not kept on a published skill.
	var everyone, settle bool
	if body.AllowedUsers != nil {
		var names []string
		names, everyone = splitEveryone(*body.AllowedUsers)
		body.AllowedUsers, settle = &names, true
		if rec.published && !everyone {
			if err := skillEveryone(rec).settle(false, false); err != nil {
				return nil, jsonapi.BadRequest(err.Error())
			}
			if rec, found = findOwnSkill(c.User, id); !found {
				return nil, jsonapi.NotFound("skill not found")
			}
		}
		if rec.published {
			body.AllowedUsers = nil
		}
	}
	if rec.published && (nonEmpty(body.AllowedUsers) || nonEmpty(body.Maintainers)) {
		return nil, jsonapi.BadRequest(publishedShareRefusal)
	}
	if body.AllowedTools != nil {
		rec.AllowedTools = *body.AllowedTools
	}
	if body.AttachedCollections != nil {
		rec.AttachedCollections = *body.AttachedCollections
	}
	if body.AllowedUsers != nil {
		rec.AllowedUsers = *body.AllowedUsers
	}
	if body.Maintainers != nil {
		rec.Maintainers = *body.Maintainers
	}
	if _, err := rec.save(RequestIsAdmin(c.R)); err != nil {
		return nil, err
	}
	if settle && everyone && !rec.published {
		if err := skillEveryone(rec).settle(true, RequestIsAdmin(c.R)); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	} else if settle && !everyone && !rec.published {
		// A request still waiting is withdrawn with Everyone.
		if err := skillEveryone(rec).settle(false, false); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// nonEmpty is a posted list that names someone.
func nonEmpty(list *[]string) bool { return list != nil && len(*list) > 0 }

// handleSkillDelete removes one of the user's skills.
func (T *Extensions) handleSkillDelete(c *jsonapi.Call, _ struct{}) (any, error) {
	id := strings.TrimSpace(c.R.URL.Query().Get("id"))
	if id == "" {
		return nil, jsonapi.BadRequest("missing id")
	}
	if !DeleteSkill(AuthDB(), c.User, id) {
		return nil, jsonapi.NotFound("not found")
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// ownedSkill is one of the caller's skills and which pool it is in. A
// published skill has left its author's pool for the deployment's, but it is
// still theirs to edit, mute and take back, so every lookup the author's own
// surfaces make has to see both pools. Looking only in the author's pool is
// what made Edit and Disable answer 404 on a row the same table had just
// listed.
type ownedSkill struct {
	SkillRecord
	user      string
	published bool
}

// publishedShareRefusal is the answer to naming recipients on a published
// skill: everybody already has it, and the publication drops the list anyway.
const publishedShareRefusal = "this skill is shared with Everyone; take Everyone out of its share list first to name people"

// findOwnSkill looks up id among user's skills: their own pool first, then the
// ones they published.
func findOwnSkill(user, id string) (ownedSkill, bool) {
	for _, s := range LoadSkills(AuthDB(), user) {
		if s.ID == id {
			return ownedSkill{SkillRecord: s, user: user}, true
		}
	}
	for _, s := range PublishedSkillDrafts(AuthDB(), user) {
		if s.ID == id {
			return ownedSkill{SkillRecord: s, user: user, published: true}, true
		}
	}
	return ownedSkill{}, false
}

// ownSkillNamed returns the user's skill, other than except, that already
// answers to name, in either pool they write to.
func ownSkillNamed(user, name, except string) (SkillRecord, bool) {
	for _, s := range append(LoadSkills(AuthDB(), user), PublishedSkillDrafts(AuthDB(), user)...) {
		if s.ID != except && strings.EqualFold(strings.TrimSpace(s.Name), strings.TrimSpace(name)) {
			return s, true
		}
	}
	return SkillRecord{}, false
}

// save writes the record back. SaveSkill itself sends a published one to the
// deployment pool, so there is one save whichever pool it came from. proved
// is whether the request proved an administrator (RequestIsAdmin): only then
// does an admin's edit to a skill they published skip approval.
func (o ownedSkill) save(proved bool) (SkillRecord, error) {
	return SaveSkillProved(AuthDB(), o.user, o.SkillRecord, proved)
}

// handlePromotions lets a user request that one of their OWN resources be
// published deployment-wide (bottom-up escalation — an admin approves it on the
// Administrator page). For a tool the request asks the admin to publish it to
// the global catalog, or, when it is published already, to make the owner's
// current copy its next version (core freezes that copy as the request is
// filed, and refuses a request with no change in it). POST
// ?kind=tool&name=<tool> with an optional JSON {note}; owner is the session
// user, who must own the tool.
func (T *Extensions) handlePromotions(c *jsonapi.Call, body *struct {
	Note string `json:"note"`
}) (any, error) {
	user := c.User
	kind := strings.TrimSpace(c.R.URL.Query().Get("kind"))
	name := strings.TrimSpace(c.R.URL.Query().Get("name"))
	switch kind {
	case "tool", CredentialPromotionKind, SkillPromotionKind:
	default:
		return nil, jsonapi.BadRequest("only tool, credential and skill promotion are available")
	}
	if name == "" {
		return nil, jsonapi.BadRequest("missing name")
	}
	// Handing a key to the deployment is no longer offered (sharing,
	// phase 3). One already waiting is still the administrator's to
	// settle; a new one is not filed.
	if kind == CredentialPromotionKind {
		return nil, jsonapi.BadRequest("handing a key to the deployment is no longer offered: share the agents, apps or tools that use it, and each share lends it as its API choice says")
	}
	// Ownership: whatever is being handed over has to be the caller's.
	owns := false
	switch kind {
	case CredentialPromotionKind:
		_, owns = Secure().LoadUser(user, name)
	case SkillPromotionKind:
		// By NAME, which is what the request carries and what the admin reads.
		_, owns = FindSkillByName(AuthDB(), user, name)
	default:
		for _, p := range LoadPersistentTempTools(AuthDB(), user) {
			if p.Tool.Name == name {
				owns = true
				break
			}
		}
	}
	if !owns {
		return nil, jsonapi.NotFound("not found")
	}
	note := "" // optional
	if body != nil {
		note = body.Note
	}
	if err := CreatePromotionRequest(AuthDB(), user, kind, name, note); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	// An administrator's own tool publishes, or takes the update, at once,
	// and so does their own skill or key: the request is filed and approved
	// in one step, so it is versioned and recorded the same way anybody
	// else's is. Only from a request that proved them one (an address on
	// admin_allowed_ips): from anywhere else it waits like anybody's.
	if RequestIsAdmin(c.R) {
		if err := promotion.Approve(AuthDB(), promotion.RequestKey(kind, user, name), user); err != nil {
			// Nothing was published, so nothing waits in the queue either.
			promotion.WithdrawPromotionRequest(AuthDB(), user, kind, name)
			return nil, jsonapi.BadRequest(err.Error())
		}
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// handleGlobalTools is the global-tool OPT-IN catalog. Global (Shared) tools are
// published by an admin and no longer auto-load; a user picks the ones they want
// from this catalog and they load for that user's agents. GET lists the catalog
// with an adopted flag; POST {name, adopt} (handleGlobalToolAdopt) adds/removes
// one from the user's adoption list. Enforcement (which shared tools actually load) lives in the
// runner + operator-wake tool-load paths.
//
// Adding a colleague's tool again when it is already added accepts their
// update: the copy the user runs becomes the colleague's current definition.
func (T *Extensions) handleGlobalTools(c *jsonapi.Call) (any, error) {
	user := c.User
	// "Added" means that owner's tool is what the user's agents load, not
	// merely that the name is on their list: an adoption is pinned to the
	// owner it was taken from.
	loadedFrom := map[string]string{}
	taken := map[string]LentTool{} // what the user's agents run, by name
	for _, p := range AdoptedToolsFor(AuthDB(), user) {
		loadedFrom[p.Tool.Name] = p.Owner
		taken[p.Tool.Name] = p
	}
	var labels map[string]string
	agentsOf := func(name string, adopted bool) string {
		if !adopted || len(taken[name].ScopeAgents) == 0 {
			return ""
		}
		if labels == nil {
			labels = adoptedAgentLabels(user)
		}
		return adoptedAgentsSummary(labels, taken[name].ScopeAgents)
	}
	publishedBy := SharedToolOwners(AuthDB())
	versions := map[string]int{}
	for _, rel := range ToolReleases(AuthDB()) {
		versions[rel.Name] = rel.Version
	}
	// A tool already in the user's OWN pool (they authored it, and it may be
	// the one they published) is always active for them, and their own copy
	// wins over anything taken under the same name. Their own published tool
	// is not an offer to them at all, so it stays out of the catalog; a
	// same-named tool somebody ELSE offers is listed, marked as shadowed.
	// Hiding it left the user no way to see that a colleague's tool exists
	// under a name their own copy holds, or to remove an adoption their own
	// tool had quietly overtaken.
	own := map[string]bool{}
	for _, p := range LoadPersistentTempTools(AuthDB(), user) {
		own[p.Tool.Name] = true
	}
	type row struct {
		// Key is the row's identity: owner and name. A name can be offered
		// by more than one person (two colleagues lending tools of one
		// name, or a colleague and the deployment), and adoption is pinned
		// to whose it is, so every offer is its own row.
		Key         string `json:"key"`
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		Mode        string `json:"mode,omitempty"`
		Credential  string `json:"credential,omitempty"`
		Adopted     bool   `json:"adopted"`
		Missing     bool   `json:"missing"`
		// Shadowed: the user has a tool of their own under this name, and
		// their own copy is the one their agents run (for a copy scoped to
		// some agents, on those agents).
		Shadowed bool `json:"shadowed"`
		// From names the colleague who handed it over, empty for one the
		// deployment publishes. Whose code you are about to run in your own
		// session is the first thing to know about it.
		From string `json:"from,omitempty"`
		// Owner is whose tool this row is, either way: what Add pins the
		// adoption to.
		Owner string `json:"owner"`
		// Version is a published tool's approved version ("v3"); a
		// colleague's tool has none.
		Version string `json:"version,omitempty"`
		// UpdateAvailable: the user took a colleague's tool, which runs as
		// the copy they took, and the colleague has changed it since. Diff
		// says how; Accept takes the new definition.
		UpdateAvailable bool   `json:"update_available"`
		Diff            string `json:"diff,omitempty"`
		// Agents names which of the user's agents an added tool is on,
		// blank for all of them.
		Agents string `json:"agents,omitempty"`
	}
	rows := []row{}
	missingCred := func(t TempTool) bool {
		cred := strings.TrimSpace(t.Credential)
		if cred == "" || strings.EqualFold(cred, "no_auth") {
			return false
		}
		_, found := Secure().Resolve(cred, user)
		return !found
	}
	listed := map[string]bool{} // owner + "/" + name
	// A colleague's tools first: the catalog is one list of things you may
	// take, and something handed to you personally is the more specific
	// entry.
	for _, p := range PeerSharedToolsFor(AuthDB(), user) {
		key := p.Owner + "/" + p.Tool.Name
		if listed[key] {
			continue
		}
		listed[key] = true
		r := row{
			Key:  key,
			Name: p.Tool.Name, Description: p.Tool.Description, Mode: p.Tool.Mode,
			Credential: p.Tool.Credential, Adopted: loadedFrom[p.Tool.Name] == p.Owner,
			Missing: missingCred(p.Tool), Shadowed: own[p.Tool.Name],
			From: p.Owner, Owner: p.Owner,
		}
		if t, ok := taken[p.Tool.Name]; ok && r.Adopted && t.Version == 0 && t.Update != nil {
			r.UpdateAvailable, r.Diff = true, t.Tool.DefinitionDiff(*t.Update)
		}
		r.Agents = agentsOf(p.Tool.Name, r.Adopted)
		rows = append(rows, r)
	}
	for _, p := range LoadSharedPersistentTempTools(AuthDB()) {
		owner := publishedBy[p.Tool.Name]
		// The user's own published tool is theirs already: it is listed
		// under "Extensions › Tools", not offered back to them here.
		if owner == user {
			continue
		}
		// Adopt-ACL: a restricted global tool only appears in the catalog for
		// users on its AllowedUsers list (empty = open to everyone). Keeps a
		// user from even seeing — let alone adopting — a tool not meant for them.
		if !CanAdoptGlobalTool(AuthDB(), user, p.Tool.Name) {
			continue
		}
		key := owner + "/" + p.Tool.Name
		if listed[key] {
			continue
		}
		listed[key] = true
		adopted := owner != "" && loadedFrom[p.Tool.Name] == owner
		rows = append(rows, row{
			Key:  key,
			Name: p.Tool.Name, Description: p.Tool.Description, Mode: p.Tool.Mode,
			Credential: p.Tool.Credential, Adopted: adopted,
			Missing: missingCred(p.Tool), Shadowed: own[p.Tool.Name], Owner: owner,
			Version: "v" + strconv.Itoa(versions[p.Tool.Name]),
			Agents:  agentsOf(p.Tool.Name, adopted),
		})
	}
	return rows, nil
}

// handleGlobalToolAdopt adds a tool from the catalog or removes it. The toggle
// comes either as query params (?name=&owner=&adopt=true), which lets a
// declarative table RowAction button drive it with no client script, or as a
// JSON body {name, owner, adopt}.
func (T *Extensions) handleGlobalToolAdopt(c *jsonapi.Call, body *struct {
	Name  string `json:"name"`
	Owner string `json:"owner"`
	Adopt bool   `json:"adopt"`
}) (any, error) {
	q := c.R.URL.Query()
	name := strings.TrimSpace(q.Get("name"))
	owner := strings.TrimSpace(q.Get("owner"))
	adopt := q.Get("adopt") == "true"
	if name == "" {
		if body == nil {
			return nil, jsonapi.BadRequest("bad request")
		}
		name, owner, adopt = strings.TrimSpace(body.Name), strings.TrimSpace(body.Owner), body.Adopt
	}
	if err := SetGlobalToolAdopted(AuthDB(), c.User, name, owner, adopt); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// credentialFormFields is the shared field list for the "API credentials" add
// (modal) and edit (row Expand) forms — the user-namespace counterpart to the
// admin credential form, trimmed to the simple key-based types (no OAuth2, which
// stays admin-managed). Type-specific inputs collapse via ShowWhen; the secret is
// a password that stays blank on edit (leaving it blank keeps the stored value).
// credentialEditFields is the edit form: the configuration only. A credential's
// key is changed or removed under Connected accounts, beside every other key
// and sign-in the user holds, so the edit form names where it went instead of
// offering a second door to it. The add form keeps the key field, so setting an
// API up is still one step.
func credentialEditFields() []ui.FormField {
	var out []ui.FormField
	for _, f := range credentialFormFields() {
		if f.Field == "fields" {
			// Its secret values are set under Connected accounts too, a line
			// per field: here, only what the login is made of.
			var cols []ui.FormField
			for _, col := range f.Columns {
				if col.Field != "secret_value" {
					cols = append(cols, col)
				}
			}
			f.Columns = cols
			f.Help += " Its values are filled in under Connected accounts below, a line per field, where you also change or remove them."
		}
		if f.Field == "secret" {
			out = append(out, ui.FormField{Type: "header", Label: "Key", ShowWhen: f.ShowWhen,
				Help:  "Set this API's key under Connected accounts, beside every other key you hold. That is also where you replace or remove it.",
				Links: []ui.FormFieldLink{{Label: "Set the key in Connected accounts", URL: connectedAccountsURL}}})
			continue
		}
		out = append(out, f)
	}
	return out
}

// connectedAccountsURL opens the Connected accounts section of this page,
// where a credential's key is set. The section is addressed by its title, so
// renaming the section means changing this (extensions_test pins the two).
const connectedAccountsURL = "/extensions#connected-accounts"

func credentialFormFields() []ui.FormField {
	return []ui.FormField{
		{Field: "name", Label: "Name", Placeholder: "github_api", Help: "What to call it, written any way: it is saved in lowercase with _ between words, and your agents reach it as fetch_url_<name>. Re-using a name updates that credential."},
		{Field: "type", Label: "Type", Type: "select", Options: []ui.SelectOption{
			{Value: "bearer", Label: "Bearer (Authorization: Bearer ...)"},
			{Value: "header", Label: "Custom header"},
			{Value: "query", Label: "Query param"},
			{Value: "basic_auth", Label: "HTTP Basic (user:pass)"},
			{Value: "fields", Label: "Fields (a login your tools use)"},
			{Value: "none", Label: "No auth (public API)"},
		}},
		{Field: "fields", Label: "Fields", Type: "rows", ShowWhen: "type:fields", AddLabel: "+ Add field",
			Help:   "What the login is made of: a username, a password, an account id. A tool reads a setting as it is, and never sees a secret.",
			Detail: "A tool asks for a secret with gohort.secret(\"<name>\") and gets a stand-in: a string made for that run, which gohort swaps for the real value only as a request leaves for this credential's server. Sent anywhere else, it means nothing. What comes back is checked for the real value, which is masked. For a login over a connection rather than the web (a mail server, say), give the Base URL as tls://host:port, or starttls://host:port for a server that starts in plain text: a tool then opens it with gohort.connect, gohort makes it secure, and the stand-ins are swapped only once it is.",
			Columns: []ui.FormField{
				{Field: "name", Label: "Name", Placeholder: "password", Width: 2},
				{Field: "label", Label: "Label", Placeholder: "Password", Width: 2},
				{Field: "kind", Label: "Kind", Type: "select", Default: "setting", Options: []ui.SelectOption{
					{Value: "setting", Label: "Setting"},
					{Value: "secret", Label: "Secret"},
				}},
				{Field: "value", Label: "Value", Width: 3, HideWhen: "kind:secret"},
				{Field: "secret_value", Label: "Value", Type: "password", Placeholder: "Leave blank to keep the saved one", Width: 3, HideWhen: "kind:setting"},
			}},
		{Field: "param_name", Label: "Header / Param name", Placeholder: "X-Api-Key or api_key", ShowWhen: "type:header|query"},
		{Field: "base_url", Label: "Base URL", Placeholder: "https://api.example.com", Help: "The server this credential talks to. Requests are allowed only under this host.",
			Detail: "On the internet or on this network, but not the machine gohort itself runs on (localhost, 127.0.0.1): only an administrator's credential may reach it. A service on this machine is reached at its address on this network, or added by an administrator."},
		{Field: "also_covers", Label: "Also covers", Type: "tags", Placeholder: "https://github.com", Help: "Other servers the same key goes to, e.g. https://github.com beside https://api.github.com. Each is a whole server: any path on it.",
			Detail: "Adding a server counts as moving the credential: its stored key is cleared, and you set it again under Connected accounts, so a key you gave for one server never goes to another unasked."},
		{Field: "secret", Label: "Secret / token / password", Type: "password", ShowWhen: "type:bearer|header|query|basic_auth", Help: "Stored encrypted, never shown to the assistant. For HTTP Basic, enter it as user:pass. Leave blank when editing to keep the stored value."},
		{Field: "description", Label: "Description", Type: "textarea", Rows: 2, Help: "Shown to your agents as the tool description."},
	}
}

// lendingListLabel is the policy as the credential list shows it. Blank for a
// key nobody could lend anyway, because a column repeating "not decided" down
// every row of a deployment that shares nothing is noise rather than a nudge.
func lendingListLabel(c SecureCredential) string {
	switch c.Lending {
	case LendNone:
		return "Never lent"
	case LendRead:
		return "Lent for reads"
	case LendAny:
		return "Lent either way"
	}
	return ""
}

// userSkillFormFields is the Add/Edit form for a user's own skill. BEHAVIOR
// fields only — a form-authored skill is a pure instruction packet. Bundled
// tools, tool grants (AllowedTools), and attached collections are NOT here:
// those ship code or grant capability and stay Builder-authored. An edit
// preserves them (the handler load-then-mutates).
// skillConditionsField is the conditions list on the skill form, where an if
// / else if / else is built one row at a time. The first row is the If: when
// it holds, the skill applies as written. A row after it is an Else if, with
// its own condition and instructions, or the Else, which closes the list.
func skillConditionsField() ui.FormField {
	return ui.FormField{
		Field: "conditions", Type: "rows", Label: "Conditions",
		AddLabel:       "+ Add condition",
		Placeholder:    "None: the skill applies whenever it is used.",
		AddBlockedWhen: "kind:else",
		AddBlockedNote: "The Else is last. To add another condition, change it to Else if.",
		Help:           "Add one when this skill is right only in some cases. The first is the If: when it holds, the skill applies as written. Add more for Else if (another case, with its own instructions) or Else (everything the cases above do not cover).",
		Detail:         "gohort settles the conditions before the skill is handed over, and the agent gets only the case that applies. A lookup is answered by a short check with the skill's tools (one check for all of them); a mention is decided from the message. With no Else, the skill does not apply when no condition holds. Give the skill triggers so this happens before the agent answers on matching messages.",
		Columns: []ui.FormField{
			// The top line holds the two choices; the question, or the words,
			// gets a line of its own, so it is never the box squeezed beside
			// a hidden column.
			{Field: "kind", Label: "Case", Type: "select", Width: 1, FirstDefault: "if", Default: "else_if", Options: []ui.SelectOption{
				{Value: "if", Label: "If"}, {Value: "else_if", Label: "Else if"}, {Value: "else", Label: "Else"},
			}},
			{Field: "check", Label: "Decided by", Type: "select", Width: 2, HideWhen: "kind:else", Options: []ui.SelectOption{
				{Value: "lookup", Label: "Looking it up"}, {Value: "mentions", Label: "The message mentioning"},
			}},
			{Field: "question", Label: "Question", OwnLine: true, HideWhen: "kind:else||check:mentions",
				Placeholder: "a yes-or-no question about the request, which this case turns on..."},
			{Field: "mentions", Label: "Words", OwnLine: true, HideWhen: "kind:else||check:!mentions",
				Placeholder: "refund, chargeback, *.pdf"},
			{Field: "how", Label: "How to check", OwnLine: true, HideWhen: "kind:else||check:mentions",
				Placeholder: "how the agent finds the answer: which tool it uses, and what it reads there..."},
			{Field: "instructions", Label: "Instructions for this case", Type: "sections", OwnLine: true, HideWhen: "kind:if",
				Placeholder: "Empty: use Edit to write what the agent does in this case."},
		},
	}
}

func userSkillFormFields() []ui.FormField {
	return []ui.FormField{
		{Field: "name", Label: "Name", Placeholder: "Contract Reviewer", Help: "Shown to your agents; also the H2 header above the instructions when the skill is active."},
		{Field: "description", Label: "Description", Help: "One line: when this skill applies. The assistant reads it to decide relevance."},
		{Field: "triggers", Label: "Triggers", Type: "tags", Placeholder: "contract, or *.pdf", Help: "Words or phrases matched as whole words, or *.ext for attachments, one each. Any match activates the skill.",
			Detail: "Leave it blank to rely on the description instead."},
		// Read as a document and edited on Edit (Outline or Raw), not shown
		// whole: beside a list of conditions the full text buries them.
		{Field: "instructions", Label: "Instructions", Type: "sections", SectionsAllowFree: true, Rows: 6,
			Help:   "Markdown appended to the assistant's prompt while the skill is active.",
			Detail: "The approach, voice, or method it should apply. With conditions, these are the If's instructions; an Else if or Else carries its own."},
		skillConditionsField(),
	}
}

// skillTriggers is a skill's triggers as the form sends them: a list from the
// tags editor, or one pattern per line from a caller still sending text.
// Blanks are dropped either way.
type skillTriggers []string

func (st *skillTriggers) UnmarshalJSON(b []byte) error {
	var list []string
	if err := json.Unmarshal(b, &list); err == nil {
		*st = skillTriggers(splitSkillTriggers(strings.Join(list, "\n")))
		return nil
	}
	var text string
	if err := json.Unmarshal(b, &text); err != nil {
		return err
	}
	*st = skillTriggers(splitSkillTriggers(text))
	return nil
}

// splitSkillTriggers parses one pattern per line into the stored slice,
// trimming blanks. Newline-only split so a pattern may itself contain a comma.
func splitSkillTriggers(s string) []string {
	var out []string
	for _, ln := range strings.Split(s, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			out = append(out, ln)
		}
	}
	return out
}

func (T *Extensions) servePage(w http.ResponseWriter, r *http.Request) {
	// The page is the bare path only. Everything else under it that no
	// route claimed is a wrong address: answering it with the page and a 200
	// hid a mistyped API path behind a page of HTML.
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	user, _, ok := RequireUser(w, r, T.DB)
	if !ok {
		return
	}
	pt := startPhases()
	defer pt.logIfSlow("the page")
	sections := []ui.Section{T.integrationsSection(r, user)}
	pt.mark("integrations")
	// Left off without the Connected accounts feature;
	// /account/api/connections refuses them too.
	if PersonalFeature.ConnectedAccounts.AllowedFor(user) {
		sections = append(sections, T.connectedAccountsSection())
	}
	pt.mark("connected accounts")
	sections = append(sections, T.toolsSection(user))
	pt.mark("tools")
	sections = append(sections, T.skillsSection())
	pt.mark("skills")
	// App-contributed sections (core/sections). Extensions is where a
	// user's own reusable things live, and the things they build are not
	// all this app's to know about — a machine belongs to orchestrate and
	// renders here without this file learning what one is.
	head := ui.NewHead().ClientAction("tool_security", toolSecurityJS()).ClientAction("tool_who", toolWhoJS()).
		ClientAction("category_security", categorySecurityJS).
		// Export and Import go through the shared bundle client (core
		// ArtifactClientJS) against the person's own account endpoints.
		JS(ArtifactClientJS).
		ClientAction("export_tool", `function(ctx){ window.gohortArtifacts.exportAction('tool', 'name', 'name')(ctx); }`).
		ClientAction("tool_history", toolHistoryJS).
		ClientAction("export_skill", `function(ctx){ window.gohortArtifacts.exportAction('skill', 'id', 'name')(ctx); }`).
		ClientAction("extensions_import", `function(){
  window.gohortArtifacts.importFlow({
    previewURL: '/account/api/artifacts/preview',
    importURL: '/account/api/artifacts/import',
    invalidate: ['api/tools', 'api/skills'],
    subtitle: 'Everything lands in your own account for review: tools wait for an administrator to approve them, skills arrive switched off. A name you already have is skipped.'
  });
}`)
	for _, e := range ExtensionSectionEntries() {
		if e.Build == nil {
			continue
		}
		if sec, ok := e.Build(r, user); ok {
			sections = append(sections, sec)
			if strings.TrimSpace(e.Head) != "" {
				head = head.HTML(e.Head)
			}
			pt.mark(sec.Title)
		}
	}
	defer pt.mark("render")

	ui.Page{
		Title:     "Extensions",
		ShowTitle: true,
		BackURL:   "/",
		Nav:       HubNav("/extensions"), // shared hub tabs, Extensions active
		// Full width. Extensions › Tools is the widest table in the product — name,
		// category, mode, agents, last-used and eight status badges — and at
		// 1200px the name column ellipsizes while badges wrap, which is most of
		// why the list is hard to scan. SectionNav shows one section at a time,
		// so nothing else is competing for the space. "100%" rather than a
		// bigger fixed cap: the tables are the content here, and a laptop and a
		// wide monitor should both use what they have.
		MaxWidth:   "100%",
		SectionNav: true, // left-rail sub-nav: one section (credentials/tools/...) at a time
		Sections:   sections,
		Help:       &ui.PageHelp{Area: "Extensions"},
		// App-specific behavior stays in the app: core/ui supplies the generic
		// pill renderer (uiRenderScopePills), this supplies the endpoint it
		// talks to. No copy of the renderer lives here.
		Head: head,
	}.ServeHTTP(w, r)
}

// wideDialog is a row action that opens c in a dialog wide enough for a
// form with the assistant beside it, or a stack of a form and its pickers.
// Extensions edits in dialogs, not under the row: a long form unfolded in
// place pushed the rest of the table off the screen, and the page did both.
func wideDialog(label string, c ui.Component) ui.RowAction {
	return wideDialogIf(label, "", "", c)
}

// wideDialogIf is wideDialog shown only when onlyIf is set on the row and
// hideIf is not (either may be empty), as ui.ModalActionIf gates one.
func wideDialogIf(label, onlyIf, hideIf string, c ui.Component) ui.RowAction {
	a := ui.ModalActionIf(label, onlyIf, hideIf, c)
	a.Width = "720px"
	return a
}

// credentialRowActions are an API's actions on its row under Integrations.
func credentialRowActions() []ui.RowAction {
	return []ui.RowAction{
		wideDialog("Edit", ui.FormPanel{
			Assist:      true,
			Source:      "api/credentials?name={name}",
			PostURL:     "api/credentials",
			SubmitLabel: "Save changes",
			Fields:      credentialEditFields(),
			// The row it was opened from reads api/integrations, and Your
			// Tools badges a tool whose API is missing or off.
			Invalidate: []string{"api/integrations", "api/tools"},
		}),
		// Mute/unmute without editing — a disabled credential drops
		// out of the agent tool catalog until re-enabled.
		{Type: "toggle", Field: "disabled", Invert: true, Method: "POST",
			PostTo: "api/credentials?action=enable&name={name}",
			OffTo:  "api/credentials?action=disable&name={name}"},
		// Two grants, two pickers, because the risk is not the
		// same on both sides. Lending a key for reads hands
		// somebody data they could have asked you for. Lending
		// one that writes means the page, the ticket and the
		// comment all say YOU did it, and nothing downstream can
		// tell otherwise — so it is a separate decision, made
		// deliberately, and not a checkbox on the first one.
		// The other half of lending a key: what went out through
		// it, and who sent it. An owner answerable for calls made
		// under their name needs the one record that tells the
		// two apart.
		// Who may use it and how, in one place (api_security.go):
		// which agents, whether to ask first, whether it may be
		// lent, who has it, and what has gone through it.
		wideDialog("Security", ui.Stack{Children: []ui.Component{
			ui.FormPanel{
				Assist:      true,
				Source:      "api/credentials?name={name}&view=security",
				PostURL:     "api/credentials?action=security&name={name}",
				SubmitLabel: "Save security",
				Fields:      apiSecurityFields(),
				Invalidate:  []string{"api/credentials", "api/integrations"},
			},
			readCallsPanel(),
			ui.Card{HTML: `<div style="font-size:var(--fs-xs, 0.78rem);color:var(--text-mute);text-transform:uppercase;letter-spacing:0.04em;margin-top:0.8rem">Lent to</div><div style="font-size:var(--fs-xs, 0.75rem);color:var(--text-mute)">Sharing an agent, app or tool lends this key to the people it is shared with, as that share's API choice says. Writes through your key arrive as you.</div>`},
			ui.Table{
				Source: "api/credentials?name={name}&view=lends",
				RowKey: "user",
				Columns: []ui.Col{
					{Field: "user", Label: "Who", Flex: 1},
					{Field: "reach", Label: "May", Flex: 1},
					{Field: "made_for", Label: "For", Flex: 2, Mute: true},
				},
				RowActions: []ui.RowAction{
					{Type: "button", Label: "Take back", Method: "POST",
						PostTo:     "api/credentials?action=unlend&name={credential}&user={user}",
						Confirm:    "Take this key back from them? What they run through it stops working until they connect their own account.",
						Invalidate: []string{"api/credentials"}},
				},
				EmptyText: "Lent to nobody.",
			},
			ui.Card{HTML: `<div style="font-size:var(--fs-xs, 0.78rem);color:var(--text-mute);text-transform:uppercase;letter-spacing:0.04em;margin-top:0.8rem">Recent calls</div>`},
			ui.Table{
				Source: "api/credentials?audit={name}",
				RowKey: "when",
				Columns: []ui.Col{
					{Field: "when", Label: "When", Flex: 1},
					{Field: "who", Label: "Who", Flex: 1},
					{Field: "method", Label: "Method", Mute: true},
					{Field: "url", Label: "URL", Flex: 3, Mute: true},
					{Field: "outcome", Label: "Outcome", Flex: 1},
				},
				EmptyText: "Nothing has been sent through this credential yet.",
			},
		}}),
		{Type: "button", Label: "Delete", Method: "DELETE",
			PostTo:     "api/credentials?name={name}",
			Variant:    "danger",
			Confirm:    "Delete this credential? Agents and tools using it stop working, and anyone you shared it with loses it.",
			Optimistic: true,
			// A tool built on it is now missing its API.
			Invalidate: []string{"api/tools"}},
	}
}

// connectedAccountsSection is where every key and sign-in an
// integration uses is set.
func (T *Extensions) connectedAccountsSection() ui.Section {
	return ui.Section{
		Title:    "Connected Accounts",
		Wide:     true,
		Subtitle: "Every key and sign-in your integrations use: connect, replace a key, or reconnect here.",
		Detail: "Two kinds sit here. Your own APIs, set up under Integrations, show the key each one uses. " +
			"Integrations your admin offers you connect with your own account, reading or writing as you. " +
			"Keys are stored encrypted and never shown to the assistant.",
		Body:     ui.Card{HTML: connectionsHTML},
	}
}

// toolMoreMenu is the menu a tool or skill card keeps its occasional actions
// under. A tool card shows the switch, View and Security, a skill card the
// switch, Edit and Share; the rest, which differ from card to card, go here
// so the cards line up.
const toolMoreMenu = "More"

// inToolMore puts a built row action under the tool card's More menu.
func inToolMore(a ui.RowAction) ui.RowAction {
	a.Group = toolMoreMenu
	return a
}

// toolsSection is the Tools place: the user's own tools, their categories,
// and the deployment's.
func (T *Extensions) toolsSection(user string) ui.Section {
	return ui.Section{
		Title: "Tools",
		Body: ui.Stack{Children: []ui.Component{
			ui.Subsection{
				Title:    "Your Tools",
				Subtitle: "Everything built for you, grouped by category.",
				Detail:   "The category is the same heading a tool appears under in the tool picker and each app's tool list. Every tool is filed into one automatically among the categories already in use. You can set one yourself from the Categories list directly below this table: open one and tick its tools. Yours always wins, and a tool you untick from a category is not filed back into it. A tool sits under \"Uncategorized\" only until it has been filed.\n\nUnder each description, the agents named are the ones that can use that tool, where none named means your global pool and every agent, and Security is where you change that.\n\nShare a tool from its Security: people, a team you are on, or Everyone. Everyone waits for an administrator, and a tool shared with Everyone runs for everybody else as the version they approved. Your edits change your own copy; Request update asks for them to become the next version, and taking Everyone out of the list takes it back.\n\nTools the assistant authored but nobody has vouched for are badged Unconfirmed, and are dropped automatically if left that way. \"Orphaned Tools\" lost their agent when it was deleted. Filter the list with the box above.",
				// Tools first, then the categories that head them. Categories used to
				// be their own rail section, which put the fix one navigation away
				// from the problem: you read "Uncategorized" in this table and had to
				// leave the page to do anything about it. A category exists only to be
				// a heading in the list above it, so it belongs under that list.
				Body: ui.Stack{Children: []ui.Component{importToolbar("Bring in tools or skills somebody exported"), ui.Table{
					Source:            "api/tools",
					RowKey:            "key",
					Search:            true,
					SearchPlaceholder: "Filter tools by name, agent, category...",
					// Rows arrive pre-ordered and grouped by CATEGORY (see the
					// regroup pass in the GET handler), with the lifecycle buckets —
					// legacy session drafts, then orphans — sorted last. "What is
					// this tool for?" is how a forty-row list is actually read;
					// "which agent has it?" is the Agents column. Grouping follows
					// record order, so the server owns it.
					GroupBy: "group",
					// Each tool a full-width card: its name and badges on top,
					// what it does under the name, a line for anything that
					// needs a look, and labelled facts. As one line of columns
					// it carried a dozen badges beside the name and six
					// unlabelled fragments under it.
					Cards: "list",
					Columns: []ui.Col{
						{Field: "name"},
						// Badges with problems first, then what is waiting on
						// someone, then how the tool stands. The card is washed
						// with the worst of them.
						{Field: "orphan", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "Orphaned", Color: "danger"},
						}},
						{Field: "conflict", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "Name conflict", Color: "danger"},
						}},
						{Field: "missing", Label: "Deps", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "⚠ missing", Color: "danger"},
						}},
						{Field: "trial", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "Unconfirmed", Color: "warning"},
						}},
						// Session drafts are the one row type here that is NOT kept —
						// badge it plainly rather than letting it read as pool membership.
						{Field: "session", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "Session draft", Color: "warning"},
						}},
						{Field: "requested", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "Everyone requested", Color: "warning"},
						}},
						{Field: "update_requested", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "Update requested", Color: "warning"},
						}},
						{Field: "builder_only", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "No agents", Color: "warning"},
						}},
						{Field: "shared", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "Everyone", Color: "info"},
						}},
						{Field: "bound_only", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "Apps only", Color: "info"},
						}},
						{Field: "no_unattended", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "Never unattended", Color: "info"},
						}},
						{Field: "agent_tool", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "On agent", Color: "info"},
						}},
						// What it does, whole, under the name.
						{Field: "description", Card: "sub"},
						// What needs a look: it hides another tool, or a built-in
						// runs instead of it. Most tools have none.
						{Field: "shadows", Card: "box"},
						// Sentences already ("Everyone runs v2 - your copy
						// differs", "Shared with Dana"), so a line each, not a
						// label beside them.
						{Field: "release", Card: "line"},
						{Field: "shared_with", Card: "line"},
						// The facts, labelled. Agents is blank for a pool tool
						// (every agent) and an orphan (none), where the group
						// heading says so, and a blank field is left out.
						{Field: "mode", Label: "Kind", Card: "field"},
						// Who can use it, opened from the value (toolWhoJS).
						{Field: "agent_list", Label: "Agents", Card: "field", Opens: "Agents", Empty: "None, choose"},
					},
					RowActions: []ui.RowAction{
						// Every card shows the same few controls: the switch, View
						// and Security. The rest, which a card has some of and not
						// others, wait under More, so the cards line up instead of
						// each wrapping its own wall of two to seven buttons.
						{Type: "button", Label: "Export", Method: "client",
							PostTo: "export_tool", OnlyIf: "exportable", Group: toolMoreMenu},
						// Its kept versions: every save keeps what it replaced.
						{Type: "button", Label: "History", Method: "client", PostTo: "tool_history", Group: toolMoreMenu,
							// Only a tool kept in the person's store has versions:
							// an orphan or a session draft has none to open.
							OnlyIf: "exportable"},
						// View the full tool definition (read parity with the admin's
						// tool RecordView, scoped to the user's own pool). Source fetches
						// the single record so heavy fields (script body, command
						// template, actions) don't bloat the list payload.
						wideDialogIf("View", "", "", ui.RecordView{
							Source: "api/tools?name={name}",
							Pairs: []ui.DisplayPair{
								{Label: "Name", Field: "name", Mono: true, HideEmpty: true},
								{Label: "Category", Field: "category", HideEmpty: true},
								{Label: "Description", Field: "description", HideEmpty: true},
								{Label: "Mode", Field: "mode", HideEmpty: true},
								{Label: "Method", Field: "method", Mono: true, HideEmpty: true},
								{Label: "Command / URL template", Field: "command_template", Mono: true, Block: true, HideEmpty: true, Code: "a tool's command or URL template", CodeUnless: "script_body"},
								{Label: "Body template", Field: "body_template", Mono: true, Block: true, HideEmpty: true, Code: "a tool's request body template"},
								{Label: "Script name", Field: "script_name", Mono: true, HideEmpty: true},
								{Label: "Script body", Field: "script_body", Block: true, HideEmpty: true, Code: "a tool's script"},
								{Label: "Credential", Field: "credential", Mono: true, HideEmpty: true},
								{Label: "Response pipe", Field: "response_pipe", Mono: true, Block: true, HideEmpty: true, Code: "a tool's response pipe (a command its output is run through)"},
								// Toolbox-mode tools bundle several endpoints under one
								// name — list each sub-action. Empty for non-toolbox tools.
								{Label: "Actions", Field: "actions", HideEmpty: true, Items: []ui.DisplayPair{
									{Field: "name", Mono: true},
									{Label: "method", Field: "method", Mono: true},
									{Label: "url", Field: "url_template", Mono: true},
									{Label: "desc", Field: "description"},
								}},
							},
						}),
						// (Set category moved out of the rows: the Categories section's
						// category-first picker is the assignment surface — one list to
						// tick beats opening forty rows, and two surfaces for one label
						// invited the "Calendar" vs "calendars" split. The set_category
						// API action stays for Builder and compatibility.)
						// A published tool's edits reach only its owner's agents;
						// everyone else runs the approved version. These say what
						// changed and ask for it to become the next version, which
						// an admin reviews against the same diff.
						inToolMore(wideDialogIf("What changed", "differs", "", ui.RecordView{
							Pairs: []ui.DisplayPair{
								{Label: "Published version -> your copy", Field: "diff", Block: true, Code: "a diff between two versions of an extension"},
							},
						})),
						inToolMore(ui.ModalActionIf("Request update", "can_update", "", ui.FormPanel{
							SubmitLabel: "Send request",
							PostURL:     "api/promotions?kind=tool&name={name}",
							Fields: []ui.FormField{
								{Field: "note", Type: "textarea", Rows: 3, Label: "Note for the admin (optional)",
									Placeholder: "What changed, and why everyone should get it?"},
							},
							Invalidate: []string{"api/tools"},
						})),
						// An administrator's own tool takes its update with no
						// request to themselves.
						{Type: "button", Label: "Share update", Method: "POST",
							PostTo:  "api/promotions?kind=tool&name={name}",
							OnlyIf:  "can_publish_update",
							Group:   toolMoreMenu,
							Confirm: "Make your copy the next version? Everyone who added this tool runs it from now on."},
						// Session drafts: keep moves the tool into the pool (where every
						// control above starts applying); discard throws it away. Both
						// only appear on draft rows, and every pool-only action below is
						// hidden from them — a draft has no pool record to lock, disable,
						// publish or delete, so those would just fail confusingly.
						// Security: how it runs (never unattended, ask first, lock)
						// and who it is shared with, in one panel (tool_security.go).
						// Which agents use it is the card's Agents value.
						{Type: "button", Label: "Security", Method: "client",
							PostTo: "tool_security"},
						{Type: "button", Label: "Agents", Method: "client", PostTo: "tool_who"},
						// Confirm — vouch for a tool the assistant authored. Only on
						// unconfirmed rows; it clears the mark without moving the tool.
						{Type: "button", Label: "Confirm", Method: "POST",
							PostTo:     "api/tools?action=confirm&name={name}",
							OnlyIf:     "trial",
							Group:      toolMoreMenu,
							Optimistic: true},
						{Type: "button", Label: "Discard", Method: "POST",
							PostTo:     "api/tools?action=drop_draft&name={name}&session_id={session_id}",
							OnlyIf:     "session",
							Group:      toolMoreMenu,
							Confirm:    "Discard this draft? It disappears from the chat session that built it.",
							Variant:    "danger",
							Optimistic: true},
						// Off hides the tool from every agent's catalog (Builder still
						// loads it to test/fix). On restores it.
						{Type: "toggle", Field: "disabled", Invert: true, Method: "POST", OnlyIf: "disable_ok",
							PostTo: "api/tools?action=enable&name={name}",
							OffTo:  "api/tools?action=disable&name={name}"},
						// Builder-only moved into the Access modal (a pill alongside the
						// other access controls) — it is an access statement, and two
						// surfaces for one flag is how toggles fight each other. The
						// row badge stays as the at-a-glance state; the API actions
						// stay for compatibility.
						{Type: "button", Label: "Delete", Method: "DELETE",
							PostTo:     "api/tools?name={name}",
							Variant:    "danger",
							OnlyIf:     "deletable",
							Group:      toolMoreMenu,
							Confirm:    "Delete this tool? Agents using it lose it.",
							Optimistic: true},
					},
					EmptyText: "No tools yet. Ask the assistant in chat to build one for you.",
				},
				}},
			},
			ui.Subsection{
				Title:    "Categories",
				Subtitle: "The headings used above, and the same ones the tool picker and each app's tool list use.",
				Detail: "Tools are filed into these automatically; ticking one here sets it yourself, and yours always wins. Open one to tick the tools that belong in it, or start a new one and fill it in the same step. " +
					"A tool holds one category, so filing it here moves it out of wherever it was, and a tool you untick is not filed back into it.",
				Body: ui.Stack{Children: []ui.Component{
					ui.Table{
						Source: "api/tool-categories",
						RowKey: "name",
						Columns: []ui.Col{
							{Field: "name", Flex: 1},
							// The members ARE the category — show the names as pills
							// rather than a count plus a comma-joined mutter. A count
							// column earns its place when the list is too long to show;
							// these lists are a handful of tools, and the names answer
							// the only question anyone brings here ("what's in it?").
							{Field: "tools", Label: "Members", Flex: 3, Type: "pills"},
						},
						RowActions: []ui.RowAction{
							// Security for every tool in the category at once, with the
							// tools that differ named first (category_security.go).
							{Type: "button", Label: "Security", Method: "client", PostTo: "category_security"},
							// Category-first assignment: the whole point. Picking from
							// one list beats opening each tool and setting a label.
							ui.ModalAction("Choose tools", ui.ACLPicker(ui.ACLPickerConfig{
								OptionsSource: "api/tool-categories?options=1",
								RecordSource:  "api/tool-categories?name={name}",
								Field:         "tools",
								PostTo:        "api/tool-categories?name={name}",
								Noun:          "tool",
								Intro:         "Tick the tools that belong under this heading. Unticking one clears its category: it does not delete anything.",
								EmptyText:     "You have no tools yet.",
								// Filing a tool changes the heading it sits under in the
								// table above, which is now on screen at the same time.
								Invalidate: []string{"api/tools", "api/tool-categories"},
							})),
						},
						EmptyText: "No categories yet. Add one below and tick the tools that belong in it.",
					},
					ui.ModalButton{
						Label:    "Add category",
						Title:    "New Category",
						Subtitle: "Name it, then tick the tools that belong in it. A category exists because tools point at it: an empty one has nothing to show.",
						Width:    "560px",
						Body: ui.FormPanel{
							// The name is a field of this form, so it travels in the body.
							PostURL:     "api/tool-categories",
							SubmitLabel: "Create category",
							Fields: []ui.FormField{
								{Field: "name", Type: "text", Label: "Category name",
									Placeholder: "e.g. Calendar, Moltbook, Research",
									Suggestions: knownToolCategories(AuthDB(), user),
									Help:        "Reuse an existing name to add to that category, or type a new one."},
								// Ticked, not typed: these are tools that already
								// exist, and a name that misses files nothing under
								// the category — which then does not appear at all,
								// because a category exists only where tools point
								// at it. The failure is a category that seems not to
								// have saved.
								{Field: "tools", Type: "checklist", Label: "Tools",
									Options:     userToolCheckOptions(user),
									Placeholder: "(you have no tools to file yet)",
									Help:        "Tick what belongs under this heading. At least one.",
									Detail:      "A category with nothing pointing at it has nothing to show. You can change the set later from Choose tools."},
							},
							Invalidate: []string{"api/tool-categories", "api/tools"},
						},
					},
				}},
			},
			ui.Subsection{
				Title:    "Shared Tools",
				Subtitle: "Tools shared with you or with Everyone. Add one to put it in your pool for your agents.",
				Detail: "Add the ones you want and they become available to your agents; remove any you do not use. Agents on an added tool puts it on only the agents you tick; the Agents column names them, and blank means all of them.\n\n" +
					"A tool shared with Everyone runs as the version an administrator approved, and a new version reaches you when one is approved. " +
					"A tool a colleague shared with you runs as the copy you added: when they change it, the row says an update is available, and nothing changes for you until you accept it.",
				Body: ui.Table{
					Source: "api/global-tools",
					RowKey: "key",
					Columns: []ui.Col{
						{Field: "name", Flex: 1},
						{Field: "mode", Mute: true},
						{Field: "version", Label: "Version", Mute: true},
						{Field: "adopted", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "Added", Color: "success"},
						}},
						{Field: "update_available", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "Update available", Color: "warning"},
						}},
						{Field: "shadowed", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "Shadowed by your own tool", Color: "warning"},
						}},
						{Field: "from", Label: "From", Mute: true},
						{Field: "agents", Label: "Agents", Mute: true},
						{Field: "missing", Label: "Deps", Type: "badge", Badges: []ui.BadgeMapping{
							{Value: true, Label: "⚠ missing", Color: "danger"},
						}},
						{Field: "description", Mute: true, Flex: 2},
					},
					RowActions: []ui.RowAction{
						{Type: "button", Label: "Add", Method: "POST",
							PostTo:     "api/global-tools?name={name}&owner={owner}&adopt=true",
							HideIf:     "adopted",
							Optimistic: true},
						// Which of the user's agents have it: all of them, or
						// only the ones ticked.
						adoptedAgentsDialog(),
						{Type: "button", Label: "Remove", Method: "POST",
							PostTo:     "api/global-tools?name={name}&adopt=false",
							OnlyIf:     "adopted",
							Optimistic: true},
						// A colleague's newer definition: read it, then take it or
						// keep running the copy already added.
						wideDialogIf("What changed", "update_available", "", ui.RecordView{
							Pairs: []ui.DisplayPair{
								{Label: "Your copy -> theirs now", Field: "diff", Block: true, Code: "a diff between two versions of an extension"},
							},
						}),
						{Type: "button", Label: "Accept update", Method: "POST",
							PostTo:  "api/global-tools?name={name}&owner={owner}&adopt=true",
							OnlyIf:  "update_available",
							Confirm: "Switch to their current version of this tool? Your agents run it from now on."},
					},
					EmptyText: "Nothing shared with you yet. When someone shares a tool with you or with Everyone, it appears here to add.",
				},
			},
		}},
	}
}

// skillsSection is the Skills place: the user's own skills and those the
// deployment publishes.
func (T *Extensions) skillsSection() ui.Section {
	return ui.Section{
		Title: "Skills",
		Body: ui.Stack{Children: []ui.Component{
			ui.Subsection{
				Title:    "Your Skills",
				Subtitle: "Behavior packs your agents draw on.",
				Detail: "A skill is instructions the assistant applies when its triggers or description match the turn. Author or edit one right here: Edit holds what it says (name, triggers, instructions), and its card what it is connected to (the agents that have it, the tool calls it guides, the tools it may call and the collections it may search; click a value to change it). Ask Builder in Agents for skills that ship their own code.\n\n" +
					"A skill can apply by case: open it and add conditions (if the customer is on version 4, as written; else if on 3, other instructions; else, upgrade first). gohort settles them before handing the skill over, and the agent gets only the case that applies. Disable to mute a skill without losing it; delete to retire it.\n\n" +
					"Share a skill from its Share: people, a team you are on, or Everyone. People and teams are your own call; Everyone waits for an administrator, is badged Everyone here, and everybody else keeps the version they approved until they approve your next one. Taking Everyone out of the list brings it back to you.",
				Body: ui.Stack{Children: []ui.Component{
					importToolbar("Bring in skills or tools somebody exported"),
					ui.Table{
						Source: "api/skills",
						RowKey: "id",
						// Laid out as a tool's card is: the name and its badges,
						// what it is for under the name, and when it applies as
						// labelled facts.
						Cards: "list",
						Columns: []ui.Col{
							{Field: "name"},
							{Field: "edit_pending", Label: "", Type: "badge", Badges: []ui.BadgeMapping{
								{Value: true, Label: "Edit awaiting approval", Color: "warning"},
							}},
							{Field: "publish_pending", Label: "", Type: "badge", Badges: []ui.BadgeMapping{
								{Value: true, Label: "Everyone requested", Color: "warning"},
							}},
							{Field: "published", Label: "", Type: "badge", Badges: []ui.BadgeMapping{
								{Value: true, Label: "Everyone", Color: "info"},
							}},
							{Field: "description", Card: "sub"},
							{Field: "triggers", Label: "Triggers", Card: "field"},
							// Blank unless the skill is conditional, so most cards
							// leave it out.
							{Field: "conditions", Label: "Conditions", Card: "field"},
							// Who has it, and the calls it guides: each value opens
							// its own setting, so the card is where it changes.
							{Field: "agents", Label: "Agents", Card: "field", Opens: "Agents", Empty: "None, choose"},
							{Field: "read_before", Label: linkedCallsLabel, Card: "field", Opens: linkedCallsLabel, Empty: "None, choose"},
							{Field: "allowed_tools", Label: allowedToolsLabel, Card: "field", Opens: allowedToolsLabel, Empty: "The agent's own"},
							{Field: "collections", Label: collectionsLabel, Card: "field", Opens: collectionsLabel, Empty: "None, choose"},
						},
						RowActions: []ui.RowAction{
							// Edit the skill's behavior fields. Source prefills; the id
							// rides in the PostURL so the handler load-then-mutates
							// (preserving any Builder-authored tools/grants).
							wideDialog("Edit", ui.Stack{Children: []ui.Component{
								// The form's own ✨ Get assistance is the one way to ask
								// the worker for a change: it fills the fields here, and
								// nothing is saved until Save skill. A one-shot redraft form
								// above this one was a second ✨ for the same fields.
								ui.FormPanel{
									Assist:      true,
									Source:      "api/skills?id={id}&view=form",
									PostURL:     "api/skills?id={id}",
									SubmitLabel: "Save skill",
									Fields:      userSkillFormFields(),
									Invalidate:  []string{"api/skills"},
									// The last few edits, with a read-only preview
									// of each. {id} is filled in when the dialog
									// opens, the same as the urls above it.
									HistoryURL:   "api/skills/{id}/revisions",
									HistoryLabel: "Version history",
								},
								// The files an imported skill carries, read-only:
								// the agent opens them with read_skill(file=), and
								// they change by importing the skill again.
								ui.DisplayPanel{
									Source: "api/skills/{id}/files",
									Pairs: []ui.DisplayPair{{
										Label: "Files it carries", Field: "files", HideEmpty: true,
										Items: []ui.DisplayPair{
											{Field: "path", Mono: true},
											{Label: "Size", Field: "size"},
											{Field: "body", Block: true, Code: "a file of a skill"},
										},
									}},
								},
							}}),
							// Which of your agents may use it: the agent's Skills tab,
							// from the skill's side.
							skillAgentsDialog(),
							readBeforeDialog(""),
							allowedToolsDialog(),
							collectionsDialog(),
							// Who has it is its own decision, in its own dialog, as a
							// tool's is under Security: under the form it read as part
							// of editing the skill.
							wideDialog("Share", ui.Stack{Children: []ui.Component{
								// One list: people, teams, and Everyone. Who you hand a
								// skill to is yours; Everyone is an administrator's to
								// agree to (everyone_share.go).
								ui.Card{HTML: `<div style="font-size:var(--fs-xs, 0.75rem);color:var(--text-mute)">Other people, a team you are on, or Everyone, who may use this skill. Empty means private to you. Everyone waits for an administrator, and everybody else keeps the version they approved until they approve your next one. They get the behaviour, not the authorship: it activates on their turns, and only a maintainer can change it. Bundled tools do not travel, because that would run your code in their session. Attached collections do travel as references, and each resolves only for someone who can already read it.</div>`},
								ui.ACLPicker(ui.ACLPickerConfig{
									OptionsSource: "api/user-candidates?groups=1&everyone=skill&id={id}",
									RecordSource:  "api/skills?id={id}",
									Field:         "allowed_users",
									PostTo:        "api/skills?id={id}",
									Method:        "PATCH",
									Noun:          "user",
									Intro:         "People, a team you are on, or Everyone, who may use this skill.",
									EmptyText:     "No other users to share with yet.",
									FlagField:     "maintainers",
									FlagLabel:     "Maintainer",
									FlagOffLabel:  "Can use",
									FlagHelp:      "Maintainer: change its description, triggers, instructions and conditions, on your skill, and its history names them. Its name, the tools and collections it carries, who it is shared with, disabling and deleting it stay yours.",
									FlagWhenField: "named",
								}),
							}}),
							// A published skill lives in the deployment's list, not the
							// user's own, so the per-user export cannot reach it.
							// Like a tool card: the switch, Edit and Share on every
							// card, the rest under More, so the cards line up.
							{Type: "button", Label: "Export", Method: "client",
								PostTo: "export_skill", HideIf: "published", Group: toolMoreMenu},
							{Type: "toggle", Field: "disabled", Invert: true, Method: "POST",
								PostTo: "api/skills?action=enable&id={id}",
								OffTo:  "api/skills?action=disable&id={id}"},
							{Type: "button", Label: "Delete", Method: "DELETE",
								PostTo:     "api/skills?id={id}",
								Variant:    "danger",
								HideIf:     "published",
								Group:      toolMoreMenu,
								Confirm:    "Delete this skill? The definition is gone for good.",
								Optimistic: true},
						},
						EmptyText: "No skills yet. Add one below, or ask Builder in Agents to author one for you.",
					},
					ui.ModalButton{
						Label:    "Add skill",
						Title:    "New Skill",
						Subtitle: "A behavior pack: instructions your agents apply when the triggers match. For a skill that ships code or grants tools, use Builder instead.",
						Variant:  "primary",
						Width:    "640px",
						Body: ui.FormPanel{
							Assist:       true,
							AssistOpen:   true,
							AssistBeside: true,
							PostURL:      "api/skills",
							SubmitLabel:  "Create skill",
							Fields:       userSkillFormFields(),
							Invalidate:   []string{"api/skills"},
						},
					},
				}},
			},
			maintainedSkillsSubsection(),
			ui.Subsection{
				Title:    "Shared With Everyone",
				Subtitle: "Behaviour packs that apply to everybody, including you.",
				Detail: "These activate on your turns when their triggers match, the same as your own, whether or not you went looking for them. A skill of your own with the same name is tried first.\n\n" +
					"They carry no code: a shared skill's bundled tools stay with its author. Its attached collections are references, and each one only answers for people who can already read it.\n\n" +
					"An author shares one with Everyone and an administrator agrees; the ones you shared are listed with your own skills above, where you can edit them or take Everyone back out.",
				Body: ui.Table{
					Source: "api/skills?deployment=1",
					RowKey: "id",
					// The same card as your own skills: the name, what it is
					// for under it, and when it applies as labelled facts.
					Cards: "list",
					Columns: []ui.Col{
						{Field: "name"},
						{Field: "description", Card: "sub"},
						{Field: "triggers", Label: "Triggers", Card: "field"},
						{Field: "conditions", Label: "Conditions", Card: "field"},
						{Field: "updated", Label: "Updated", Card: "field"},
					},
					EmptyText: "No skill is shared with Everyone yet.",
				},
			},
		}},
	}
}

// handleToolAccess serves a tool's Security panel (tool_security.go):
// ?section=run for How it runs, ?section=who for Who can use it, ?section=steps
// for a toolbox's Replies may ask for, ?section=checks for its Before you
// approve (toolChecksState). Which of the
// user's OWN agents load a tool is theirs to decide; tier 1 (which USERS may
// reach a shared tool) stays with the share picker and the admin page.
//
// scopeAllAgents is the ScopeProvider's target for the user-wide pool.
const scopeAllAgents = "global"

func (T *Extensions) handleToolAccess(c *jsonapi.Call) (any, error) {
	name, err := toolAccessName(c)
	if err != nil {
		return nil, err
	}
	db, user := AuthDB(), c.User
	switch c.R.URL.Query().Get("section") {
	case "run":
		c.W.Header().Set("Cache-Control", "no-store")
		return toolRunState(db, user, name), nil
	case "who":
		c.W.Header().Set("Cache-Control", "no-store")
		return toolWhoGet(db, user, name)
	case "steps":
		c.W.Header().Set("Cache-Control", "no-store")
		return toolStepsState(db, user, name)
	case "checks":
		c.W.Header().Set("Cache-Control", "no-store")
		return toolChecksState(db, user, name)
	}
	return nil, toolAccessUnknown
}

// handleToolAccessSet applies one change to the section. The body is the
// section's own: {target, on} for run, {mode} or {agent, on} for who,
// {action, follow, on} for steps, and {action, with, items} for checks.
func (T *Extensions) handleToolAccessSet(c *jsonapi.Call, raw json.RawMessage) (any, error) {
	name, err := toolAccessName(c)
	if err != nil {
		return nil, err
	}
	db, user := AuthDB(), c.User
	switch c.R.URL.Query().Get("section") {
	case "run":
		return toolRunSet(db, user, name, raw)
	case "who":
		return toolWhoSet(db, user, name, raw)
	case "steps":
		return toolStepsSet(db, user, name, raw)
	case "checks":
		return toolChecksSet(db, user, name, raw)
	}
	return nil, toolAccessUnknown
}

// toolAccessUnknown answers a section that is none of the three.
var toolAccessUnknown = jsonapi.NotFound("unknown section: use section=run, section=who, section=steps or section=checks")

// toolAccessName is the tool /api/tool-access?name= names.
func toolAccessName(c *jsonapi.Call) (string, error) {
	name := strings.TrimSpace(c.R.URL.Query().Get("name"))
	if name == "" {
		return "", jsonapi.BadRequest("missing name")
	}
	return name, nil
}

// toolSecurityJS drives a tool's Security panel on Extensions › Tools
// (tool_security.go): how it runs, who can use it, and who it is shared with.
// How it runs is core/ui's generic pill renderer (uiRenderScopePills), who can
// use it is three radio choices with the agent list under "Only these agents",
// and the share picker is core/ui's own component, mounted from its Go
// definition; this only knows which endpoints to talk to.
func toolSecurityJS() string {
	return toolDialogJS(`window.uiOpenSimpleModal({
    title: 'Security: ' + name,
    width: '600px',
    mount: function(body){
      heading(body, 'How it runs');
      var checksLoad = null;
      pills(body, '&section=run', function(){ if (checksLoad) checksLoad(); });
      if (r.mode === 'toolbox') {
        heading(body, 'Before you approve');
        checksLoad = checks(body);
        heading(body, 'Replies may ask for');
        steps(body);
      }
      if (r.pool && window.uiMountComponent) {
        heading(body, 'Other people');
        var cfg = JSON.parse(JSON.stringify(` + toolSharePickerJSON() + `).split('__NAME__').join(encodeURIComponent(name)));
        var host = document.createElement('div');
        body.appendChild(host);
        window.uiMountComponent(cfg, host);
      }
    }
  });`)
}

// toolWhoJS is the dialog a tool card's Agents value opens: who can use the
// tool, all of the person's agents, only some, or apps only. It was a section
// of Security; on the card it is read where it is changed, as a skill's
// Agents is.
func toolWhoJS() string {
	return toolDialogJS(`window.uiOpenSimpleModal({
    title: 'Who Can Use ' + name,
    width: '520px',
    mount: function(body){ who(body); }
  });`)
}

// toolDialogJS is a tool's dialog script: the helpers each section draws
// with, then open, which opens the dialog and mounts the sections it wants.
func toolDialogJS(open string) string {
	return `function(ctx){
  var r = (ctx && ctx.record) || {};
  var name = r.name;
  if(!name){ window.uiAlert && window.uiAlert('No tool selected.'); return; }
  var reload = ctx && ctx.reload;
  var qs = 'name=' + encodeURIComponent(name);
  function heading(body, text){
    var h = document.createElement('div');
    h.style.cssText = 'font-size:var(--fs-xs, 0.78rem);color:var(--text-mute);text-transform:uppercase;letter-spacing:0.04em;margin:0.9rem 0 0.35rem';
    h.textContent = text;
    body.appendChild(h);
  }
  function pills(body, extra, after){
    var host = document.createElement('div');
    body.appendChild(host);
    window.uiRenderScopePills(host, {
      load: function(){
        return fetch('api/tool-access?' + qs + extra, {cache:'no-store'}).then(function(res){
          if(!res.ok) return res.text().then(function(t){ throw new Error(t || ('HTTP ' + res.status)); });
          return res.json();
        });
      },
      toggle: function(key, on){
        var target = (key === '__primary__') ? 'global' : key;
        return fetch('api/tool-access?' + qs + extra, {
          method: 'POST',
          headers: {'Content-Type':'application/json'},
          body: JSON.stringify({ target: target, on: on })
        }).then(function(res){
          if(!res.ok) return res.text().then(function(t){ throw new Error(t || ('HTTP ' + res.status)); });
          if(reload) reload();
          if(after) after();
        });
      }
    });
  }
  // Before you approve: for each action that changes something and takes a
  // list, which of the tool's reads shows what a call acts on, and which of
  // its lists names the items (tool_security.go, toolChecksSet). Saved as
  // soon as both are chosen, or when the read is cleared. Returns its load,
  // so turning Ask on or off above redraws it.
  function checks(body){
    var host = document.createElement('div');
    body.appendChild(host);
    function line(css, text){
      var el = document.createElement('div');
      el.style.cssText = css;
      if (text) el.textContent = text;
      return el;
    }
    function select(options, value, blank){
      var sel = document.createElement('select');
      sel.className = 'ui-input';
      [['', blank]].concat(options.map(function(o){ return [o, o]; })).forEach(function(o){
        var opt = document.createElement('option');
        opt.value = o[0]; opt.textContent = o[1];
        sel.appendChild(opt);
      });
      sel.value = value || '';
      return sel;
    }
    function render(d){
      host.innerHTML = '';
      host.appendChild(line('color:var(--text-mute);font-size:var(--fs-sm, 0.85rem);margin:0.1rem 0 0.4rem', (d && d.note) || ''));
      if (!d || !d.show) return;
      (d.actions || []).forEach(function(a){
        var row = line('display:flex;align-items:center;gap:0.5rem;margin:0.25rem 0;flex-wrap:wrap');
        var name = document.createElement('span');
        name.style.cssText = 'min-width:6rem;font-weight:600';
        name.textContent = a.action;
        var lists = a.lists || [];
        var withSel = select(d.reads || [], a.with, 'Show nothing first');
        var itemsSel = select(lists, a.items, 'choose');
        var said = document.createElement('span');
        said.style.cssText = 'color:var(--text-mute);font-size:var(--fs-xs, 0.78rem)';
        function save(){
          var w = withSel.value, it = itemsSel.value;
          if (w && !it && lists.length === 1) { it = lists[0]; itemsSel.value = it; }
          if (w && !it) { said.textContent = 'Choose which list holds the items.'; return; }
          if (!w) { it = ''; itemsSel.value = ''; }
          said.textContent = 'Saving';
          fetch('api/tool-access?' + qs + '&section=checks', {
            method: 'POST', headers: {'Content-Type':'application/json'},
            body: JSON.stringify({action: a.action, with: w, items: it})
          }).then(function(res){
            if(!res.ok) return res.text().then(function(t){ throw new Error(t || ('HTTP ' + res.status)); });
            said.textContent = w ? 'Saved: the card lists them from ' + w + '.' : 'Saved: off.';
          }).catch(function(e){ said.textContent = 'Could not save: ' + (e && e.message || e); });
        }
        withSel.addEventListener('change', save);
        itemsSel.addEventListener('change', save);
        row.appendChild(name);
        row.appendChild(document.createTextNode('show'));
        row.appendChild(withSel);
        row.appendChild(document.createTextNode('items in'));
        row.appendChild(itemsSel);
        row.appendChild(said);
        host.appendChild(row);
      });
    }
    function load(){
      fetch('api/tool-access?' + qs + '&section=checks', {cache:'no-store'}).then(function(res){
        if(!res.ok) return res.text().then(function(t){ throw new Error(t || ('HTTP ' + res.status)); });
        return res.json();
      }).then(render, function(e){ host.textContent = 'Could not load: ' + (e && e.message || e); });
    }
    load();
    return load;
  }
  // Who can use it: one choice of three, and the agents only under "Only
  // these agents" (tool_security.go, toolWhoSet).
  function who(body){
    var host = document.createElement('div');
    body.appendChild(host);
    var group = 'tool-who-' + Math.random().toString(36).slice(2);
    var chosen = '';
    function post(payload){
      return fetch('api/tool-access?' + qs + '&section=who', {
        method: 'POST', headers: {'Content-Type':'application/json'},
        body: JSON.stringify(payload)
      }).then(function(res){
        if(!res.ok) return res.text().then(function(t){ throw new Error(t || ('HTTP ' + res.status)); });
        if(reload) reload();
      });
    }
    function fail(e){ window.uiAlert && window.uiAlert('Could not change it: ' + (e && e.message || e)); load(); }
    function render(d){
      host.innerHTML = '';
      var mode = (d && d.mode) || chosen;
      [['all', 'All my agents'], ['agents', 'Only these agents'], ['bound', 'Apps only']].forEach(function(o){
        var row = document.createElement('label');
        row.style.cssText = 'display:flex;align-items:center;gap:0.5rem;margin:0.25rem 0;cursor:pointer';
        var r = document.createElement('input');
        r.type = 'radio'; r.name = group; r.value = o[0]; r.checked = (mode === o[0]);
        r.addEventListener('change', function(){
          if(!r.checked) return;
          chosen = o[0];
          post({mode: o[0]}).then(load, fail);
        });
        row.appendChild(r);
        row.appendChild(document.createTextNode(o[1]));
        host.appendChild(row);
        if (o[0] === 'agents' && mode === 'agents') agentList();
      });
      function agentList() {
        var list = document.createElement('div');
        list.style.cssText = 'margin:0.2rem 0 0.4rem 1.6rem';
        var agents = (d && d.agents) || [];
        if (!agents.length) {
          var none = document.createElement('div');
          none.style.cssText = 'color:var(--text-mute);font-size:var(--fs-sm, 0.85rem)';
          none.textContent = 'You have no agents yet.';
          list.appendChild(none);
        }
        agents.forEach(function(a){
          var row = document.createElement('label');
          row.style.cssText = 'display:flex;align-items:center;gap:0.5rem;margin:0.15rem 0;cursor:pointer' + (a.under ? ';margin-left:1.4rem' : '');
          var c = document.createElement('input');
          c.type = 'checkbox'; c.checked = !!a.on;
          c.addEventListener('change', function(){ post({agent: a.id, on: c.checked}).then(load, fail); });
          row.appendChild(c);
          row.appendChild(document.createTextNode(a.label || a.id));
          list.appendChild(row);
        });
        if (agents.some(function(a){ return a.under; })) {
          var sub = document.createElement('div');
          sub.style.cssText = 'color:var(--text-mute);font-size:var(--fs-xs, 0.78rem);margin-top:0.3rem';
          sub.textContent = 'A sub-agent also gets a tool ticked for its parent when its own tool list names it, or when it inherits its parent\'s tools.';
          list.appendChild(sub);
        }
        host.appendChild(list);
      }
      if (d && d.note) {
        var note = document.createElement('div');
        note.style.cssText = 'color:var(--text-mute);font-size:var(--fs-sm, 0.85rem);margin-top:0.35rem';
        note.textContent = d.note;
        host.appendChild(note);
      }
    }
    function load(){
      fetch('api/tool-access?' + qs + '&section=who', {cache:'no-store'}).then(function(res){
        if(!res.ok) return res.text().then(function(t){ throw new Error(t || ('HTTP ' + res.status)); });
        return res.json();
      }).then(render, function(e){ host.textContent = 'Could not load: ' + (e && e.message || e); });
    }
    load();
  }
  // Replies may ask for: a toolbox's declared next steps, the service's own
  // protocol (tool_security.go, toolStepsSet). Every exception listed,
  // each editable or removable, and a form under them to add or change one:
  // the step, then which actions' replies may ask for it, Every action first.
  function steps(body){
    var host = document.createElement('div');
    body.appendChild(host);
    var current = '';
    function post(payload){
      return fetch('api/tool-access?' + qs + '&section=steps', {
        method: 'POST', headers: {'Content-Type':'application/json'},
        body: JSON.stringify(payload)
      }).then(function(res){
        if(!res.ok) return res.text().then(function(t){ throw new Error(t || ('HTTP ' + res.status)); });
      });
    }
    // Each change in turn, so two of them never race over the same record.
    function postAll(list){
      return list.reduce(function(p, payload){ return p.then(function(){ return post(payload); }); }, Promise.resolve());
    }
    function fail(e){ window.uiAlert && window.uiAlert('Could not change it: ' + (e && e.message || e)); load(); }
    function line(css){
      var el = document.createElement('div');
      el.style.cssText = css;
      return el;
    }
    function button(text, onClick){
      var b = document.createElement('button');
      b.type = 'button'; b.className = 'ui-row-btn'; b.textContent = text;
      b.addEventListener('click', onClick);
      return b;
    }
    function render(d){
      host.innerHTML = '';
      var actions = (d && d.actions) || [];
      if (actions.length < 2) {
        host.textContent = 'This tool has one action, so there is no other step for a reply to ask for.';
        return;
      }
      var asks = {}, order = [];
      ((d && d.steps) || []).forEach(function(st){
        if (!asks[st.follow]) { asks[st.follow] = {}; order.push(st.follow); }
        asks[st.follow][st.action] = true;
      });
      // The exceptions, one row per step.
      if (!order.length) {
        host.appendChild(line('color:var(--text-mute);font-size:var(--fs-sm, 0.85rem);margin:0.2rem 0')).textContent = 'No exceptions yet.';
      }
      order.forEach(function(step){
        var from = Object.keys(asks[step]);
        var row = line('display:flex;align-items:center;gap:0.5rem;margin:0.2rem 0;flex-wrap:wrap');
        var label = document.createElement('span');
        label.textContent = step + ' may be asked for by ' + (asks[step]['*'] ? 'every action' : from.join(', '));
        row.appendChild(label);
        row.appendChild(button('Edit', function(){ current = step; render(d); }));
        row.appendChild(button('Remove', function(){
          postAll(from.map(function(src){ return {action: src, follow: step, on: false}; })).then(load, fail);
        }));
        host.appendChild(row);
      });
      // Add or change one.
      var form = line('border-top:1px solid var(--border, rgba(127,127,127,0.25));margin-top:0.5rem;padding-top:0.5rem');
      host.appendChild(form);
      if (!current || actions.indexOf(current) < 0) current = actions[0];
      var pick = line('display:flex;align-items:center;gap:0.5rem;margin:0 0 0.35rem;flex-wrap:wrap');
      var sel = document.createElement('select');
      sel.className = 'ui-input';
      actions.forEach(function(n){ var o = document.createElement('option'); o.value = n; o.textContent = n; sel.appendChild(o); });
      sel.value = current;
      sel.addEventListener('change', function(){ current = sel.value; render(d); });
      pick.appendChild(document.createTextNode(asks[current] ? 'Change the exception for' : 'Add an exception: step'));
      pick.appendChild(sel);
      form.appendChild(pick);
      form.appendChild(line('color:var(--text-mute);font-size:var(--fs-sm, 0.85rem);margin:0.1rem 0 0.25rem')).textContent = 'May be asked for by the reply to:';
      var had = asks[current] || {};
      var boxes = [];
      var every = null;
      [['*', 'Every action']].concat(actions.filter(function(n){ return n !== current; }).map(function(n){ return [n, n]; })).forEach(function(o){
        var row = document.createElement('label');
        row.style.cssText = 'display:flex;align-items:center;gap:0.5rem;margin:0.15rem 0;cursor:pointer' + (o[0] === '*' ? '' : ';margin-left:1.2rem');
        var c = document.createElement('input');
        c.type = 'checkbox';
        c.checked = !!had[o[0]];
        row.appendChild(c);
        row.appendChild(document.createTextNode(o[1]));
        form.appendChild(row);
        if (o[0] === '*') every = c; else boxes.push([o[0], c]);
      });
      function lockAll(){ boxes.forEach(function(b){ b[1].disabled = every.checked; }); }
      every.addEventListener('change', lockAll);
      lockAll();
      form.appendChild(line('margin-top:0.4rem')).appendChild(button(asks[current] ? 'Save' : 'Add', function(){
        var want = {'*': every.checked};
        boxes.forEach(function(b){ want[b[0]] = !every.checked && b[1].checked; });
        var changes = Object.keys(want).filter(function(src){ return want[src] !== !!had[src]; })
          .map(function(src){ return {action: src, follow: current, on: want[src]}; });
        if (!changes.length) return;
        postAll(changes).then(load, fail);
      }));
      if (d && d.note) {
        form.appendChild(line('color:var(--text-mute);font-size:var(--fs-sm, 0.85rem);margin-top:0.45rem')).textContent = d.note;
      }
    }
    function load(){
      fetch('api/tool-access?' + qs + '&section=steps', {cache:'no-store'}).then(function(res){
        if(!res.ok) return res.text().then(function(t){ throw new Error(t || ('HTTP ' + res.status)); });
        return res.json();
      }).then(render, function(e){ host.textContent = 'Could not load: ' + (e && e.message || e); });
    }
    load();
  }
  ` + open + `
}`
}

// knownToolCategories lists the category names worth offering when someone
// files a tool: the admin-defined ones (a ToolGroup record carries the
// model-facing description, so these are the "real" categories) plus every
// label this user's own tools already claim — a category with no record is
// still a live heading, since the presentation layer falls back to the claimed
// label. Sorted, de-duplicated case-insensitively.
//
// Offered, never enforced. Claiming a NEW name has to stay one keystroke away
// or the categories people actually want never get created; the suggestion
// list only exists so the same category doesn't get coined three times with
// three spellings.
// toolPick is one tool as a picker offers it: its name, and where it sits now.
type toolPick struct{ Name, Desc string }

// userPickableTools is every tool this user could file under a category, sorted
// by name, with the category it currently belongs to folded into the
// description — so moving one between categories is a visible choice rather
// than a silent steal.
//
// One walk, two renderings: the live options endpoint the row picker fetches,
// and the checklist on the create form. They named the same set through two
// pieces of code before, which is how a tool ends up offered in one place and
// missing from the other.
func userPickableTools(user, exceptCategory string) []toolPick {
	var out []toolPick
	seen := map[string]bool{}
	add := func(n, desc, cat string) {
		if n == "" || seen[n] {
			return
		}
		seen[n] = true
		if c := strings.TrimSpace(cat); c != "" && !strings.EqualFold(strings.TrimSuffix(c, " (filed automatically)"), exceptCategory) {
			desc = strings.TrimSpace("currently in " + c + " - " + desc)
		}
		out = append(out, toolPick{Name: n, Desc: desc})
	}
	// Shared rows here; agent-scoped rows below (same unified store — the seen
	// map would dedup either way, but keep the sourcing symmetric with the
	// category listers).
	for _, p := range SharedUserTools(AuthDB(), user) {
		add(p.Tool.Name, p.Tool.Description, toolCategoryLabel(user, p.Tool))
	}
	for _, st := range ListScopedTools(user) {
		if st.Shadowed || st.Scope != ScopeAgentTool {
			continue
		}
		add(st.Tool.Name, st.Tool.Description, toolCategoryLabel(user, st.Tool))
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

// userToolCheckOptions is that list as a form checklist.
func userToolCheckOptions(user string) []ui.SelectOption {
	var out []ui.SelectOption
	for _, t := range userPickableTools(user, "") {
		out = append(out, ui.SelectOption{Value: t.Name, Label: t.Name, Help: firstLineOf(t.Desc)})
	}
	return out
}

// firstLineOf clips a tool description to its lede: a checklist row is one
// line, and a paragraph in it pushes the next tool off the screen.
func firstLineOf(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			if len(ln) > 120 {
				return textutil.Clip(ln, 120)
			}
			return ln
		}
	}
	return ""
}

func knownToolCategories(db Database, user string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		k := strings.ToLower(name)
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, name)
	}
	for _, g := range LoadToolGroups(db) {
		add(g.Name)
	}
	if user != "" {
		// Shared rows here; agent-scoped rows contribute via ListScopedTools
		// below (same unified store, split to avoid double-adding).
		for _, p := range SharedUserTools(db, user) {
			add(toolCategoryOf(user, p.Tool))
		}
		for _, st := range ListScopedTools(user) {
			if st.Scope == ScopeAgentTool {
				add(toolCategoryOf(user, st.Tool))
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i]) < strings.ToLower(out[j])
	})
	return out
}

// setToolCategoryFor files ONE of the user's tools under a category (empty
// clears the claim). Works in either scope: a pool tool is updated in place, an
// agent-scoped tool is rewritten on EVERY agent holding a copy — category is a
// property of the tool, not of one attachment, and leaving copies behind under
// the old label would scatter one tool across two headings.
//
// Shared by the per-row Set category action and the category member picker, so
// filing one tool and filing twenty take exactly the same path.
func setToolCategoryFor(user, name, category string) error {
	db := AuthDB()
	for _, p := range LoadPersistentTempTools(db, user) {
		if p.Tool.Name != name {
			continue
		}
		t := p.Tool
		t.Category = category
		if !UpdatePersistentTempTool(db, user, t) {
			return fmt.Errorf("could not update %q", name)
		}
		return nil
	}
	if AttachToolToAgent == nil {
		return fmt.Errorf("agent-scoped update unavailable")
	}
	updated := 0
	for _, st := range ListScopedTools(user) {
		if st.Shadowed || st.Scope != ScopeAgentTool || st.Tool.Name != name {
			continue
		}
		t := st.Tool
		t.Category = category
		if err := AttachToolToAgent(db, user, st.AgentID, t); err != nil {
			return err
		}
		updated++
	}
	if updated == 0 {
		return fmt.Errorf("no tool named %q", name)
	}
	return nil
}

// userToolCategories returns the user's categories with their members, derived
// from what each tool claims. A category is not a stored entity — it exists
// because tools point at it — so this IS the category list; there is nothing
// else to read. Sorted by name; the members of each are sorted too.
func userToolCategories(user string) map[string][]string {
	out := map[string][]string{}
	add := func(cat, name string) {
		cat = strings.TrimSpace(cat)
		if cat == "" || name == "" {
			return
		}
		out[cat] = append(out[cat], name)
	}
	// Shared rows here; agent-scoped rows contribute via ListScopedTools below
	// (same unified store, split so a scoped tool isn't counted twice).
	for _, p := range SharedUserTools(AuthDB(), user) {
		add(toolCategoryOf(user, p.Tool), p.Tool.Name)
	}
	seen := map[string]bool{}
	for _, st := range ListScopedTools(user) {
		if st.Shadowed || st.Scope != ScopeAgentTool || seen[st.Tool.Name] {
			continue
		}
		seen[st.Tool.Name] = true
		add(toolCategoryOf(user, st.Tool), st.Tool.Name)
	}
	for k := range out {
		sort.Strings(out[k])
	}
	return out
}

// handleUserToolCategories backs the category member picker: the surface that
// asks "which tools belong under this heading?" rather than making you open
// forty tools and answer it one at a time.
//
//	GET  /api/tool-categories            → [{name, count, tools[]}] for the table
//	GET  /api/tool-categories?name=X     → {name, tools[]} (picker's current selection)
//	GET  /api/tool-categories?options=1  → [{value,label,desc}] candidate tools
//	POST /api/tool-categories?name=X     → body {tools:[...]} — file exactly these
//
// The POST is a SET operation, not an append: tools added to the list claim the
// category, tools dropped from it have their claim cleared. A tool holds one
// category, so moving it here moves it out of wherever it was — which is the
// behavior the picker's checkboxes imply, and the reason this is a set.
func (T *Extensions) handleUserToolCategories(c *jsonapi.Call) (any, error) {
	user, name := c.User, strings.TrimSpace(c.R.URL.Query().Get("name"))
	if c.R.URL.Query().Get("options") != "" {
		type opt struct {
			Value string `json:"value"`
			Label string `json:"label"`
			Desc  string `json:"desc,omitempty"`
		}
		opts := []opt{}
		for _, t := range userPickableTools(user, name) {
			opts = append(opts, opt{Value: t.Name, Label: t.Name, Desc: t.Desc})
		}
		return opts, nil
	}
	pt := startPhases()
	cats := userToolCategories(user)
	pt.mark(fmt.Sprintf("filing tools under %d categories", len(cats)))
	defer pt.logIfSlow("the category list")
	if name != "" {
		// Record mode: the picker reads its current selection from here.
		// An unknown name is a category being created — empty, not 404.
		return map[string]any{"name": name, "tools": cats[name]}, nil
	}
	type catRow struct {
		Name  string   `json:"name"`
		Count int      `json:"count"`
		Tools []string `json:"tools"`
		List  string   `json:"tool_list,omitempty"`
	}
	rows := []catRow{}
	for n, tools := range cats {
		rows = append(rows, catRow{Name: n, Count: len(tools), Tools: tools, List: strings.Join(tools, ", ")})
	}
	sort.Slice(rows, func(i, j int) bool {
		return strings.ToLower(rows[i].Name) < strings.ToLower(rows[j].Name)
	})
	return rows, nil
}

// handleUserToolCategoriesSet files exactly the ticked tools under one
// category, {name, tools}.
func (T *Extensions) handleUserToolCategoriesSet(c *jsonapi.Call, body struct {
	Name  string   `json:"name"`
	Tools []string `json:"tools"`
}) (any, error) {
	user, name := c.User, strings.TrimSpace(c.R.URL.Query().Get("name"))
	// The per-row picker names the category in the query; the "Add
	// category" form types it into a field, so it arrives in the body. An
	// unsubstituted "{name}" placeholder is never a category: it filed
	// tools under a category literally called that.
	if name == "" || strings.HasPrefix(name, "{") {
		name = strings.TrimSpace(body.Name)
	}
	if name == "" || strings.HasPrefix(name, "{") {
		return nil, jsonapi.BadRequest("missing name")
	}
	want := map[string]bool{}
	for _, t := range body.Tools {
		if t = strings.TrimSpace(t); t != "" {
			want[t] = true
		}
	}
	// File everything ticked, and clear the claim on anything that was in
	// this category and is no longer ticked. Only THIS category's former
	// members are cleared — a tool that lives elsewhere is untouched.
	var failed []string
	for t := range want {
		if err := setToolCategoryFor(user, t, name); err != nil {
			failed = append(failed, t+" ("+err.Error()+")")
		}
	}
	for _, t := range userToolCategories(user)[name] {
		if want[t] {
			continue
		}
		// Unticked: out of this category for good. Its own label is
		// cleared, and gohort will not file it back here on its own
		// (core/toolcat Reject); it is filed somewhere else instead.
		if tt, ok := userToolNamed(user, t); ok {
			toolcat.Reject(user, tt, name)
		}
		if err := setToolCategoryFor(user, t, ""); err != nil {
			failed = append(failed, t+" ("+err.Error()+")")
		}
	}
	toolcat.Kick(user)
	if len(failed) > 0 {
		// Partial success is the honest report: the rest DID move.
		return nil, jsonapi.BadRequest("some tools could not be filed: " + strings.Join(failed, "; "))
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// nonNilStrings keeps a chip picker from reading null as "unset": an empty
// list is a real answer (no tools chosen), and JSON null is not.
func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// handleSkillToolOptions lists the tools a skill may be given: the registered
// catalog minus the framework's own plumbing, plus the caller's OWN authored
// tools. Scoped to the caller — this is their skill pool, not everyone's.
func (T *Extensions) handleSkillToolOptions(c *jsonapi.Call) (any, error) {
	user := c.User
	type entry struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Source      string `json:"source"`
	}
	out, seen := []entry{}, map[string]bool{}
	add := func(name, desc, source string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, entry{Name: name, Description: desc, Source: source})
	}
	eachSkillTool(user, func(name, desc, source string, _ map[string]ToolParam) { add(name, desc, source) })
	return out, nil
}

// eachSkillTool walks the tools a skill may name: the built-in ones, less the
// framework's own plumbing (never a capability a skill grants, so offering
// one is offering a choice that does nothing), then the user's saved tools.
func eachSkillTool(user string, fn func(name, desc, source string, params map[string]ToolParam)) {
	for _, t := range RegisteredChatTools() {
		if IsFrameworkTool(t) {
			continue
		}
		fn(t.Name(), t.Desc(), "builtin", t.Params())
	}
	for _, t := range LoadPersistentTempTools(AuthDB(), user) {
		fn(t.Tool.Name, t.Tool.Description, "yours", t.Tool.Params)
	}
}

// handleSkillCollectionOptions lists the document collections the caller can
// attach to a skill: their own, plus any deployment-wide ones.
func (T *Extensions) handleSkillCollectionOptions(c *jsonapi.Call) (any, error) {
	user := c.User
	type entry struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	out := []entry{}
	for _, col := range ListCollections(UserDB(CollectionsDB(), user), user) {
		out = append(out, entry{ID: col.ID, Name: col.Name, Description: col.Description})
	}
	return out, nil
}

// handleUserCandidates serves the ACL-picker candidate list ([{value,label}])
// for the "Shared with" picker on a skill. Any authenticated user may share
// what they own, so every approved user is a candidate; this is the fleet-wide
// list, not the admin-only one.
func (T *Extensions) handleUserCandidates(c *jsonapi.Call) (any, error) {
	q := c.R.URL.Query()
	// ?groups=1 from a picker whose kind can go to a group as well, and
	// ?everyone=tool&name= or ?everyone=skill&id= from one that offers
	// Everyone, worded for where that record stands (everyone_share.go).
	ref := q.Get("name")
	if q.Get("everyone") == "skill" {
		ref = q.Get("id")
	}
	label := everyoneLabel(c.User, q.Get("everyone"), strings.TrimSpace(ref), RequestIsAdmin(c.R))
	return json.RawMessage(ShareCandidatesFor(c.User, q.Get("groups") == "1", label)), nil
}

// nonNilList keeps an empty array an array in JSON: an ACLPicker handed null
// where it expected a list renders as though the record had no field rather
// than no members.
func nonNilList(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// shareSummary is the one line the credential list shows about who else can use
// a key, phrased so that reads and writes never read the same.
func shareSummary(c SecureCredential) string {
	switch r, w := len(c.SharedReadOnly), len(c.SharedReadWrite); {
	case r == 0 && w == 0:
		return "Just you"
	case w == 0:
		return fmt.Sprintf("%d reading", r)
	case r == 0:
		return fmt.Sprintf("%d writing as you", w)
	default:
		return fmt.Sprintf("%d reading, %d writing as you", r, w)
	}
}

// lentCredentialRows describes the credentials other people have lent to this
// user, for the section that only exists once somebody has.
type lentCredentialRow struct {
	Name    string `json:"name"`
	Owner   string `json:"owner"`
	BaseURL string `json:"base_url"`
	Grant   string `json:"grant"`
	Tool    string `json:"tool"`
}

func lentCredentialRows(user string) []lentCredentialRow {
	out := []lentCredentialRow{}
	for _, c := range Secure().SharedWithUser(user) {
		grant := "Reads only"
		if credentialLentForWrites(c, user) {
			grant = "Reads and writes as them"
		}
		out = append(out, lentCredentialRow{
			Name: c.Name, Owner: c.Owner, BaseURL: c.BaseURL,
			Grant: grant, Tool: "fetch_url_" + c.Name,
		})
	}
	return out
}

// credentialLentForWrites reads the grant off the record rather than asking
// core for a second opinion: the lists are the grant.
func credentialLentForWrites(c SecureCredential, user string) bool {
	for _, u := range c.SharedReadWrite {
		if u == user {
			return true
		}
	}
	return false
}

// credentialLedgerRow is one line of a credential's dispatch history, as its
// OWNER reads it.
type credentialLedgerRow struct {
	When    string `json:"when"`
	Who     string `json:"who"`
	Method  string `json:"method"`
	URL     string `json:"url"`
	Outcome string `json:"outcome"`
}

// credentialLedgerRows renders the owner's own ledger. Scoped to their
// namespace by construction: LoadAudit is keyed by owner, so asking for a name
// they do not own reads an empty ring rather than somebody else's history.
func credentialLedgerRows(user, name string) []credentialLedgerRow {
	out := []credentialLedgerRow{}
	for _, e := range Secure().LoadAudit(user, name) {
		who := e.DispatchedBy
		switch {
		case who == "":
			// Blank is not the owner. A row from before the ledger recorded a
			// caller, or a call with no session behind it, and saying "you"
			// would be inventing the one fact this column exists to carry.
			who = "unrecorded"
		case who == user:
			who = "you"
		}
		out = append(out, credentialLedgerRow{
			When:    e.Timestamp.Local().Format("Jan 2 15:04"),
			Who:     who,
			Method:  e.Method,
			URL:     e.URL,
			Outcome: ledgerOutcome(e),
		})
	}
	return out
}

// ledgerOutcome distinguishes the three things that can happen to a call, which
// a status code alone does not: sent and answered, sent and rejected, and never
// sent at all.
func ledgerOutcome(e SecureAPIAuditEntry) string {
	if e.Status == 0 {
		if e.Error != "" {
			return "Not sent: " + e.Error
		}
		return "Not sent"
	}
	if e.Status >= 200 && e.Status < 300 {
		return fmt.Sprintf("%d", e.Status)
	}
	return fmt.Sprintf("%d (refused by the API)", e.Status)
}

// handoverPending reports whether this credential is already waiting on an
// admin. A button that stays live after the ask reads as having done nothing,
// and a second request would overwrite the first with a new note rather than
// queueing behind it.
func handoverPending(user, name string) bool {
	req, ok := promotion.GetPromotionRequest(AuthDB(), promotion.RequestKey(CredentialPromotionKind, user, name))
	return ok && req.State == promotion.PromotionPendingState
}

// skillPublishPending reports whether this skill is already waiting on an
// admin, so the ask does not stay live and read as having done nothing. Keyed
// on the NAME, which is what the request is filed under.
func skillPublishPending(user, name string) bool {
	req, ok := promotion.GetPromotionRequest(AuthDB(), promotion.RequestKey(SkillPromotionKind, user, name))
	return ok && req.State == promotion.PromotionPendingState
}

// sharedWithSummary is the one line the tool list shows about who else has a
// tool, phrased so it never reads like the deployment catalog beside it.
func sharedWithSummary(users []string) string {
	switch len(users) {
	case 0:
		return ""
	case 1, 2:
		return "Shared with " + ShareRecipientsText(users)
	default:
		return fmt.Sprintf("Shared with %d people or teams", len(users))
	}
}

// importToolbar is the Import button over a list of the person's own things:
// preview a bundle, then land it in their account (extensions_import).
func importToolbar(title string) ui.Component {
	return ui.Toolbar{Actions: []ui.ToolbarAction{{
		Label: "Import...", Title: title, Method: "client", URL: "extensions_import",
	}}}
}

// toolCategoryOf is a tool's category as the owner sees it: their own label,
// else the one gohort filed it under (core/toolcat), else "".
func toolCategoryOf(user string, t TempTool) string {
	c, _ := toolcat.Of(user, t)
	return c
}

// toolCategoryIsAuto reports whether that category was filed by gohort.
func toolCategoryIsAuto(user string, t TempTool) bool {
	c, auto := toolcat.Of(user, t)
	return c != "" && auto
}

// toolCategoryLabel is the category for a picker line, marked when gohort
// filed it.
func toolCategoryLabel(user string, t TempTool) string {
	c, auto := toolcat.Of(user, t)
	if c != "" && auto {
		return c + " (filed automatically)"
	}
	return c
}

// userToolNamed is one of the user's own tools by name, pool or agent-scoped.
func userToolNamed(user, name string) (TempTool, bool) {
	for _, p := range SharedUserTools(AuthDB(), user) {
		if p.Tool.Name == name {
			return p.Tool, true
		}
	}
	for _, st := range ListScopedTools(user) {
		if !st.Shadowed && st.Scope == ScopeAgentTool && st.Tool.Name == name {
			return st.Tool, true
		}
	}
	return TempTool{}, false
}

// sameCredentialHost reports two base URLs on the same scheme and host.
func sameCredentialHost(a, b string) bool {
	ua, ea := url.Parse(strings.TrimSpace(a))
	ub, eb := url.Parse(strings.TrimSpace(b))
	if ea != nil || eb != nil {
		return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// triggerCount is a skill's triggers as the list shows them.
func triggerCount(triggers []string) string {
	switch n := len(triggers); n {
	case 0:
		return ""
	case 1:
		return "1 trigger"
	default:
		return fmt.Sprintf("%d triggers", n)
	}
}

// credFieldRow is one field of a "fields" credential as its form edits it:
// Kind is "setting" or "secret", and SecretValue is what was typed for a
// secret one this time, never sent back.
type credFieldRow struct {
	Name        string `json:"name"`
	Label       string `json:"label,omitempty"`
	Kind        string `json:"kind"`
	Value       string `json:"value,omitempty"`
	SecretValue string `json:"secret_value,omitempty"`
}

// credFieldRows is a field credential's fields for its form.
func credFieldRows(fields []CredField) []credFieldRow {
	var out []credFieldRow
	for _, f := range fields {
		r := credFieldRow{Name: f.Name, Label: f.Label, Kind: "setting", Value: f.Value}
		if f.Secret {
			r.Kind = "secret" // its Value is never in the record
		}
		out = append(out, r)
	}
	return out
}

// credFieldsFrom is the form's rows as the credential's fields, and the
// secret values typed this time as the JSON object Save merges over the
// saved ones. A row with no name is a row left empty.
func credFieldsFrom(rows []credFieldRow) ([]CredField, string) {
	var fields []CredField
	given := map[string]string{}
	for _, r := range rows {
		name := strings.TrimSpace(r.Name)
		if name == "" {
			continue
		}
		f := CredField{Name: name, Label: strings.TrimSpace(r.Label), Secret: r.Kind == "secret"}
		if f.Secret {
			if r.SecretValue != "" {
				given[name] = r.SecretValue
			}
		} else {
			f.Value = strings.TrimSpace(r.Value)
		}
		fields = append(fields, f)
	}
	b, _ := json.Marshal(given)
	return fields, string(b)
}
