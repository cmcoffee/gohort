package core

import (
	"sort"
	"strings"
	"sync"
)

// Feature access: the ADMIN gate on outward-facing surfaces a user can expose
// through their own keys. The first is the OpenAI-compatible /v1 endpoint. An
// app DECLARES a shareable feature (RegisterShareableFeature); the admin sets,
// per feature, which people and teams may use it; the surface checks
// FeatureAllowedForUser before doing anything else.
//
// A list holds people, teams ("group:<id>", every member) and Everyone ("*").
// Once an administrator has saved a list it means exactly what it says, and an
// empty one means nobody (docs/design/external-access.md). Before that:
//   - a feature introduced onto a LIVE surface reads as everyone, so the gate
//     arriving did not lock out an existing integration; the admin narrows
//     from there;
//   - a feature declared Closed (raw compute, say) reads as nobody but the
//     administrators, who always have a Closed feature.
//
// The per-KEY scope (AccountToken.Scope) is a second, independent layer, and
// deny-by-default: a new key reaches nothing until its owner grants targets.
//
// So the admin says WHETHER a user may use the endpoint at all; the user then
// says which of THEIR keys use it and what each key may reach.

// ShareableFeature is an app-declared surface the admin can gate per user.
type ShareableFeature struct {
	Key   string // stable id, e.g. "openai"; the string checked at the surface
	Label string // admin-facing name
	Desc  string // one line: what granting it lets a user's keys do
	// Closed: nobody but the administrators until an administrator adds
	// people or teams, and the administrators always. For a feature whose
	// harm does not wait for a policy, raw compute among them.
	Closed bool
	// Personal: something a person does for themselves (their own API keys,
	// connected accounts, data, desktop tools) rather than a door a key
	// opens. Never offered as a key's scope, and the
	// administrators always keep it, so narrowing it cannot lock out the
	// people who set it.
	Personal bool
}

var (
	shareableFeaturesMu sync.RWMutex
	shareableFeatures   []ShareableFeature
	shareableFeatureKey = map[string]bool{}
)

// RegisterShareableFeature declares a gateable feature. Idempotent by Key; call
// once at init, the same self-registration shape as RegisterApp / route stages.
func RegisterShareableFeature(f ShareableFeature) {
	f.Key = strings.TrimSpace(f.Key)
	if f.Key == "" {
		return
	}
	shareableFeaturesMu.Lock()
	defer shareableFeaturesMu.Unlock()
	if shareableFeatureKey[f.Key] {
		return
	}
	shareableFeatureKey[f.Key] = true
	shareableFeatures = append(shareableFeatures, f)
}

// ShareableFeatures lists declared features in registration order.
func ShareableFeatures() []ShareableFeature {
	shareableFeaturesMu.RLock()
	defer shareableFeaturesMu.RUnlock()
	out := make([]ShareableFeature, len(shareableFeatures))
	copy(out, shareableFeatures)
	return out
}

// featureClosed reports whether a registered feature is Closed.
func featureClosed(key string) bool { return registeredFeature(key).Closed }

// PersonalFeature is what someone may do for themselves, on the Account page
// and through the desktop app. Each is open to everyone until an administrator
// narrows it to people or teams, and always open to the administrators; being
// Personal, a key's scope never offers them.
var PersonalFeature = struct {
	APIKeys, ConnectedAccounts, YourData, DesktopTools ShareableFeature
}{
	APIKeys: ShareableFeature{Key: "api_keys", Label: "API keys", Personal: true,
		Desc: "Make personal API keys. Someone without it keeps the keys they made, and they stop working until it is given back."},
	ConnectedAccounts: ShareableFeature{Key: "connected_accounts", Label: "Connected accounts", Personal: true,
		Desc: "Connect their own accounts on other services, for their agents to use."},
	YourData: ShareableFeature{Key: "your_data", Label: "Your data", Personal: true,
		Desc: "Export their own data from the Account page, and import it."},
	DesktopTools: ShareableFeature{Key: "desktop_tools", Label: "Desktop tools", Personal: true,
		Desc: "Lend the tools of the computer gohort-desktop runs on to their agents. Connecting the desktop app at all is Desktop bridge."},
}

func init() {
	for _, f := range []ShareableFeature{PersonalFeature.APIKeys, PersonalFeature.ConnectedAccounts, PersonalFeature.YourData, PersonalFeature.DesktopTools} {
		RegisterShareableFeature(f)
	}
}

// AllowedFor reports whether user may use f.
func (f ShareableFeature) AllowedFor(user string) bool {
	return FeatureAllowedForUser(RootDB, f.Key, user)
}

// Refusal is the answer to someone using f without having been given it:
// what to do about it, not just no.
func (f ShareableFeature) Refusal() string {
	return f.Label + " is not turned on for your account. Ask an administrator (Admin > People > Feature Access)."
}

// registeredFeature is the feature registered under key, zero for none.
func registeredFeature(key string) ShareableFeature {
	shareableFeaturesMu.RLock()
	defer shareableFeaturesMu.RUnlock()
	for _, f := range shareableFeatures {
		if f.Key == strings.TrimSpace(key) {
			return f
		}
	}
	return ShareableFeature{}
}

// IsShareableFeature reports whether a key names a registered feature.
func IsShareableFeature(key string) bool {
	shareableFeaturesMu.RLock()
	defer shareableFeaturesMu.RUnlock()
	return shareableFeatureKey[strings.TrimSpace(key)]
}

const featureAccessTable = "feature_access"

// Model access, the feature that once granted people raw use of the models
// (the Model API's tiers, then the model proxy through a key of their own),
// is gone: the model proxy takes one key an administrator sets for it
// (apps/ollama_proxy), and nobody's own key is a door to raw compute.

// FeatureEveryone is the list entry for every signed-in user.
const FeatureEveryone = "*"

// FeatureAccessPolicy is the admin's per-feature grant: people, teams
// ("group:<id>") and Everyone ("*"). Saved marks a list an administrator has
// set, which means exactly what it holds, empty being nobody. A list never
// saved this way, a record from before Saved or none at all, keeps its old
// meaning: empty is everyone, unless the feature is Closed.
type FeatureAccessPolicy struct {
	Feature      string   `json:"feature"`
	AllowedUsers []string `json:"allowed_users,omitempty"`
	Saved        bool     `json:"saved,omitempty"`
}

// Closed reports whether the policy's feature is Closed: administrators always
// have it, and nobody else until granted.
func (p FeatureAccessPolicy) Closed() bool { return featureClosed(p.Feature) }

// Everyone reports whether the policy, as it reads now, admits every user.
func (p FeatureAccessPolicy) Everyone() bool {
	if len(p.AllowedUsers) == 0 {
		return !p.Saved && !featureClosed(p.Feature)
	}
	for _, e := range p.AllowedUsers {
		if strings.TrimSpace(e) == FeatureEveryone {
			return true
		}
	}
	return false
}

// LoadFeaturePolicy returns the stored policy for a feature, or a zero policy
// (Feature set, AllowedUsers nil) when none exists — which reads as "all users".
// For showing the policy; a gate reads it with loadFeaturePolicyChecked.
func LoadFeaturePolicy(db Database, feature string) FeatureAccessPolicy {
	p, _ := loadFeaturePolicyChecked(db, feature)
	return p
}

// loadFeaturePolicyChecked is LoadFeaturePolicy with the read's error. A
// failed read and a policy never saved both come back as the zero policy,
// which admits everyone to a feature that is not Closed, so a gate has to
// tell them apart: an administrator's "nobody" or short list would open to
// every signed-in user for as long as the store failed to read it.
func loadFeaturePolicyChecked(db Database, feature string) (FeatureAccessPolicy, error) {
	p := FeatureAccessPolicy{Feature: strings.TrimSpace(feature)}
	if db == nil || p.Feature == "" {
		return p, nil
	}
	_, err := db.TryGet(featureAccessTable, p.Feature, &p)
	p.Feature = strings.TrimSpace(feature) // Get may have overwritten from an older record shape
	return p, err
}

// SetFeatureAllowedUsers stores the admin grant for a feature: people, teams
// ("group:<id>") and Everyone ("*"). An empty list is nobody. Admin-authorized
// at the caller.
func SetFeatureAllowedUsers(db Database, feature string, users []string) {
	if db == nil {
		return
	}
	feature = strings.TrimSpace(feature)
	if feature == "" {
		return
	}
	clean := make([]string, 0, len(users))
	seen := map[string]bool{}
	for _, u := range users {
		u = strings.TrimSpace(u)
		if u == "" || seen[strings.ToLower(u)] {
			continue
		}
		seen[strings.ToLower(u)] = true
		clean = append(clean, u)
	}
	sort.Strings(clean)
	db.Set(featureAccessTable, feature, FeatureAccessPolicy{Feature: feature, AllowedUsers: clean, Saved: true})
}

// FeatureAllowedForUser reports whether user may use feature: by name, through
// a team they are on, or through Everyone; always for an administrator on a
// Closed feature. An unknown feature (never registered) is allowed, since the
// gate only constrains features that opted in. A list an administrator saved
// empty is nobody; one never saved is everyone, or nobody for a Closed one.
func FeatureAllowedForUser(db Database, feature, user string) bool {
	feature = strings.TrimSpace(feature)
	user = strings.TrimSpace(user)
	if feature == "" || user == "" {
		return false
	}
	// A Closed or Personal feature is always the administrators'.
	if f := registeredFeature(feature); (f.Closed || f.Personal) && UserIsAdmin(user) {
		return true
	}
	p, err := loadFeaturePolicyChecked(db, feature)
	if err != nil {
		// The policy could not be read: administrators only, until it can.
		Log("[feature-access] the %s policy could not be read (%v): admitting administrators only until it can", feature, err)
		return UserIsAdmin(user)
	}
	if p.Everyone() {
		return true
	}
	for _, e := range p.AllowedUsers {
		e = strings.TrimSpace(e)
		if id, team := strings.CutPrefix(e, shareGroupPrefix); team {
			if id != "" && userInTeam(user, id) {
				return true
			}
			continue
		}
		if strings.EqualFold(e, user) {
			return true
		}
	}
	return false
}

// userInTeam reports whether user is a member of the team (app group) id.
// Any team an administrator made, shareable or not: granting a feature is an
// administrator's act, not a member's share.
func userInTeam(user, id string) bool {
	if AuthDB == nil {
		return false
	}
	adb := AuthDB()
	if adb == nil {
		return false
	}
	if _, ok := LoadAppGroup(adb, id); !ok {
		return false // a removed team grants nothing
	}
	u, ok := AuthGetUser(adb, user)
	if !ok {
		return false
	}
	for _, g := range u.Groups {
		if g == id {
			return true
		}
	}
	return false
}

// ExternalTarget is one grantable /v1 target for the per-key scope picker: a
// tier, or an exposed agent/channel the user may reach. Value is exactly what
// AccountToken.AllowsTarget matches ("worker", "agent:<id>", "channel:<chat>").
type ExternalTarget struct {
	Value string `json:"value"`
	Label string `json:"label"`
	Group string `json:"group,omitempty"` // "Tiers" | "Agents" | "Channels" — picker heading
}

// ListExternalTargetsFn is populated by orchestrate at init so the account page
// (which doesn't import orchestrate) can offer a user's grantable targets. Nil
// on a deployment without orchestrate → no agent/channel targets, only tiers.
var ListExternalTargetsFn func(db Database, user string) []ExternalTarget

// ResolveExternalAgentFn resolves a caller-supplied agent NAME or ID to the
// canonical agent id, only when the calling key reaches it: an agent the key
// grants (granted, from AccountToken.AgentGrant) that is the owner's own or
// shared with them, or an app's agent whose app feature the admin enabled.
// The MCP server uses it so its per-app key gate sees the real id, not
// whatever string the client typed. Nil ⇒ orchestrate not loaded. A nil
// granted grants nothing.
var ResolveExternalAgentFn func(db Database, owner, key string, granted func(canonical string) bool) (string, bool)

// ExternalAgentInfo is one agent an external client may drive, in the form that
// client needs to choose between them: the id it must pass back, the name a
// person recognizes, and what the agent is FOR.
type ExternalAgentInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// ParentID names the agent that owns this one, when it is a sub-agent.
	// Marked rather than hidden: the resolver dispatches to any exposed agent,
	// so omitting sub-agents would make the list narrower than what a call
	// accepts — and would silently override an owner who ticked the toggle.
	ParentID string `json:"parent_id,omitempty"`
}

// ListExternalReachableAgentsFn lists the agents an external key-authenticated
// caller may dispatch to.
//
// The db argument is IGNORED by the registered implementation, which binds the
// store agents actually live in. It stays in the signature because a caller
// legitimately holds its own store and nothing at the call site would tell it
// that store is the wrong one here — passing it and having it ignored is safer
// than an API that looks like it needs one. It exists so a client can DISCOVER what to pass to
// ask_agent — the schema asks for an agent id and, without this, nothing tells
// the caller which ids exist, so it guesses or takes the default.
//
// It must return exactly what ResolveExternalAgentFn would ACCEPT for the same
// caller — no more, and no less. More would enumerate agents the owner kept off
// this surface, turning a convenience into a disclosure; less would show a
// caller a set it cannot act on, which is the unanchored-list problem the other
// way round. The granted callback is the same key-level consent the resolver
// takes. Nil ⇒ orchestrate not loaded; the caller has nothing to list.
var ListExternalReachableAgentsFn func(db Database, owner string, granted func(canonical string) bool) []ExternalAgentInfo

// ListExternalTargets returns the targets a user may grant to one of their keys:
// every exposed agent/channel they own or one is shared to them. The candidate
// set for the scope picker; enforcement matches against the key's chosen
// subset, not this list. (The raw tiers were targets once; no door serves
// them now.)
func ListExternalTargets(db Database, user string) []ExternalTarget {
	var out []ExternalTarget
	if ListExternalTargetsFn != nil {
		out = append(out, ListExternalTargetsFn(db, user)...)
	}
	return out
}

// An app's own agents (core/appagents) are not reachable from outside: a
// client reaches the app, through the handler it registers (core/apphandlers),
// which runs its agent with the app's own tools. The per-app "app:<name>"
// features that once let a key reach an app's agent directly are gone; such
// an agent ran without the tools its app hands it, so it could not do the
// app's work.
