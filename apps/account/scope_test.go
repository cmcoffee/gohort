package account

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/apphandlers"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A key's scope keeps only what the editor offers its owner: features the
// admin permits them and targets from their own grantable list. Anything else
// posted is dropped, not stored.
func TestAKeyScopeKeepsOnlyWhatTheEditorOffers(t *testing.T) {
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	SetFeatureAllowedUsers(RootDB, "desktop", []string{"someone-else"})

	T := &Account{}
	T.DB = RootDB.(*DBase).Bucket("account")
	// The raw tiers are no door's targets now.
	got := T.grantableScope("alice", &TokenScope{
		Features: []string{"desktop", "made-up"},
		Targets:  []string{"worker", "agent:bobs-agent", "lead"},
	})
	if len(got.Features) != 0 {
		t.Errorf("features the admin withheld or that do not exist were kept: %v", got.Features)
	}
	if len(got.Targets) != 0 {
		t.Errorf("targets: %v", got.Targets)
	}
}

// A key is saved as one kind: its door is set from the kind, and of what was
// posted only what that kind reaches is kept. A scope that reads as several
// kinds, or a kind the user has not been granted, is refused.
func TestAKeyIsSavedAsOneKind(t *testing.T) {
	prevRoot, prevFn := RootDB, ListExternalTargetsFn
	RootDB = &DBase{Store: kvlite.MemStore()}
	ListExternalTargetsFn = func(_ Database, user string) []ExternalTarget {
		return []ExternalTarget{
			{Value: "agent:a1", Group: "Agents"},
			{Value: "channel:c1", Group: "Channels"},
		}
	}
	t.Cleanup(func() { RootDB, ListExternalTargetsFn = prevRoot, prevFn })
	RegisterShareableFeature(ShareableFeature{Key: "openai", Label: "Model API"})
	RegisterShareableFeature(ShareableFeature{Key: "mcp", Label: "MCP"})
	for _, f := range []string{"openai", "mcp", "desktop"} {
		SetFeatureAllowedUsers(RootDB, f, []string{"alice"})
	}
	T := &Account{}
	T.DB = RootDB.(*DBase).Bucket("account")
	tools := []string{"ask_agent"}
	everything := &TokenScope{
		Features: []string{"openai", "mcp", "desktop", "models"},
		Targets:  []string{"agent:a1", "channel:c1", "worker", "lead"},
		Tools:    &tools,
	}
	for _, c := range []struct {
		kind     string
		features string
		targets  string
		tools    bool
		outside  bool
	}{
		{KeyKindAgents, "openai", "agent:a1,channel:c1", false, false},
		{KeyKindMCP, "mcp", "agent:a1", true, false},
		{KeyKindDesktop, "desktop", "", false, false},
		{KeyKindOutside, "openai", "agent:a1", false, true},
	} {
		got, err := T.kindScope("alice", c.kind, everything)
		if err != nil {
			t.Fatalf("%s: %v", c.kind, err)
		}
		if f := strings.Join(got.Features, ","); f != c.features {
			t.Errorf("%s: features %q, want %q", c.kind, f, c.features)
		}
		if tg := strings.Join(got.Targets, ","); tg != c.targets {
			t.Errorf("%s: targets %q, want %q", c.kind, tg, c.targets)
		}
		if (got.Tools != nil) != c.tools || got.Outside != c.outside {
			t.Errorf("%s: tools %v outside %v", c.kind, got.Tools, got.Outside)
		}
		if k := got.Kind(); k != c.kind {
			t.Errorf("%s: the saved key reads as %q", c.kind, k)
		}
	}
	// No kind named: the one the scope reads as.
	if got, err := T.kindScope("alice", "", &TokenScope{Features: []string{"mcp"}, Targets: []string{"agent:a1"}}); err != nil || got.Kind() != KeyKindMCP {
		t.Errorf("an MCP scope with no kind named: %+v %v", got, err)
	}
	if _, err := T.kindScope("alice", "", everything); err == nil {
		t.Error("a scope of several kinds was saved")
	}
	if got, err := T.kindScope("alice", "", &TokenScope{}); err != nil || got.Kind() != "" {
		t.Errorf("an empty scope stays the key that opens nothing: %+v %v", got, err)
	}
	if _, err := T.kindScope("alice", "made-up", nil); err == nil {
		t.Error("a kind that does not exist was saved")
	}
	// Bob has been granted nothing.
	if _, err := T.kindScope("bob", KeyKindMCP, nil); err == nil {
		t.Error("a kind the user was not granted was saved")
	}
	if k := keyKinds("bob"); len(k) != 0 {
		t.Errorf("bob is offered kinds he was not granted: %v", k)
	}
	// The desktop app makes its own key when signed in to, so a new key is
	// never of that kind; one made before still saves as itself.
	if k := strings.Join(keyKinds("alice"), ","); k != "agents,mcp,outside" {
		t.Errorf("alice's kinds: %s", k)
	}
	c := &jsonapi.Call{User: "alice"}
	if _, err := T.handleTokenMint(c, &tokenMintBody{Name: "laptop", Kind: KeyKindDesktop}); err == nil {
		t.Error("a new desktop key was minted")
	}
	if _, err := T.handleTokenMint(c, &tokenMintBody{Name: "laptop", Scope: &TokenScope{Features: []string{"desktop"}}}); err == nil {
		t.Error("a new desktop key was minted from its scope alone")
	}
	if _, err := T.handleTokenMint(c, &tokenMintBody{Name: "claude", Kind: KeyKindMCP}); err != nil {
		t.Errorf("an MCP key: %v", err)
	}
}

// A kind no longer made stays editable on a key that already is one, and no
// other key can be rescoped into it: rescoping was the way round minting's
// refusal.
func TestAKeyCannotBeRescopedIntoTheDesktopKind(t *testing.T) {
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	RegisterShareableFeature(ShareableFeature{Key: "mcp", Label: "MCP"})
	for _, f := range []string{"mcp", "desktop"} {
		SetFeatureAllowedUsers(RootDB, f, []string{"alice"})
	}
	T := &Account{}
	T.DB = RootDB.(*DBase).Bucket("account")
	mcp := MintAccountTokenScoped("alice", "claude", &TokenScope{Features: []string{"mcp"}})
	desk := MintAccountTokenScoped("alice", "laptop", &TokenScope{Features: []string{"desktop"}})
	rescope := func(id string) error {
		c := &jsonapi.Call{User: "alice", R: httptest.NewRequest("POST", "/api/tokens?action=scope&id="+id, nil)}
		_, err := T.handleTokenScope(c, struct {
			Kind  string     `json:"kind"`
			Scope TokenScope `json:"scope"`
		}{Kind: KeyKindDesktop})
		return err
	}
	if err := rescope(mcp.ID); err == nil {
		t.Error("an MCP key was rescoped into a desktop key")
	}
	if err := rescope(desk.ID); err != nil {
		t.Errorf("an existing desktop key could not be saved as itself: %v", err)
	}
}

// An MCP key may be limited to the apps its owner may use over MCP, as the
// apps host lists them (customapps.MCPTargets): such an app is offered as a
// target, and a key keeps it. Anything else, and an app on any other kind of
// key, is dropped.
func TestAnMCPKeyMayBeLimitedToTheOwnersApps(t *testing.T) {
	prevRoot, prevFn, prevApps := RootDB, ListExternalTargetsFn, appTargets
	RootDB = &DBase{Store: kvlite.MemStore()}
	ListExternalTargetsFn = nil
	appTargets = func(user string) []ExternalTarget {
		if user != "alice" {
			return nil
		}
		return []ExternalTarget{
			{Value: "apptools:reading", Label: "Reading List", Group: "Apps"},
			{Value: "apptools:bob/board", Label: "Board (shared by bob)", Group: "Apps"},
		}
	}
	t.Cleanup(func() { RootDB, ListExternalTargetsFn, appTargets = prevRoot, prevFn, prevApps })
	RegisterShareableFeature(ShareableFeature{Key: "openai", Label: "Model API"})
	RegisterShareableFeature(ShareableFeature{Key: "mcp", Label: "MCP"})
	for _, f := range []string{"openai", "mcp"} {
		SetFeatureAllowedUsers(RootDB, f, []string{"alice"})
	}
	T := &Account{}
	T.DB = RootDB.(*DBase).Bucket("account")
	c := &jsonapi.Call{User: "alice", R: httptest.NewRequest("GET", "/account/api/token-targets", nil)}
	out, _ := T.handleTokenTargets(c)
	if b, _ := json.Marshal(out); !strings.Contains(string(b), "apptools:bob/board") {
		t.Errorf("the key editor does not offer the apps: %s", b)
	}

	posted := &TokenScope{Targets: []string{"apptools:reading", "apptools:bob/board", "apptools:plain", "apptools:carol/x"}}
	got, err := T.kindScope("alice", KeyKindMCP, posted)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Targets, ",") != "apptools:reading,apptools:bob/board" || got.Kind() != KeyKindMCP {
		t.Errorf("an MCP key for apps: targets %v, kind %q", got.Targets, got.Kind())
	}
	if got, _ := T.kindScope("alice", KeyKindAgents, posted); len(got.Targets) != 0 {
		t.Errorf("a Model API key kept an app's tools: %v", got.Targets)
	}
	SetFeatureAllowedUsers(RootDB, OutsideAudienceDoor, []string{"alice"})
	if got, err := T.kindScope("alice", KeyKindOutside, posted); err != nil || len(got.Targets) != 0 {
		t.Errorf("a key for people outside gohort kept an app's tools: %v %v", got, err)
	}
}

// An MCP key offers, under Apps, the apps that take requests beside the
// custom apps, and keeps one when ticked; no other kind of key does. An app's
// agents are not offered at all: a ticked "app:" feature from before is
// dropped on save.
func TestAnMCPKeyMayNameAnAppThatTakesRequests(t *testing.T) {
	apphandlers.Register(apphandlers.Handler{Name: "test-scribe", Title: "Test Scribe",
		Ask: func(context.Context, apphandlers.Ask, func(string)) (string, error) { return "", nil }})
	prevRoot, prevFn, prevApps := RootDB, ListExternalTargetsFn, appTargets
	RootDB = &DBase{Store: kvlite.MemStore()}
	ListExternalTargetsFn, appTargets = nil, func(string) []ExternalTarget { return nil }
	t.Cleanup(func() { RootDB, ListExternalTargetsFn, appTargets = prevRoot, prevFn, prevApps })
	RegisterShareableFeature(ShareableFeature{Key: "openai", Label: "Model API"})
	RegisterShareableFeature(ShareableFeature{Key: "mcp", Label: "MCP"})
	for _, f := range []string{"openai", "mcp"} {
		SetFeatureAllowedUsers(RootDB, f, []string{"alice"})
	}
	T := &Account{}
	T.DB = RootDB.(*DBase).Bucket("account")
	out, _ := T.handleTokenTargets(&jsonapi.Call{User: "alice", R: httptest.NewRequest("GET", "/account/api/token-targets", nil)})
	b, _ := json.Marshal(out)
	if !strings.Contains(string(b), `"value":"appask:test-scribe"`) || !strings.Contains(string(b), `"group":"Apps"`) {
		t.Errorf("the editor does not offer the app: %s", b)
	}
	posted := &TokenScope{Targets: []string{"appask:test-scribe"}, Features: []string{"app:servitor"}}
	if got, err := T.kindScope("alice", KeyKindMCP, posted); err != nil || strings.Join(got.Targets, ",") != "appask:test-scribe" || strings.Join(got.Features, ",") != "mcp" {
		t.Errorf("an MCP key naming the app: %+v %v", got, err)
	}
	if got, _ := T.kindScope("alice", KeyKindAgents, posted); len(got.Targets) != 0 || strings.Join(got.Features, ",") != "openai" {
		t.Errorf("a Model API key kept the app or an app's agents: %+v", got)
	}
}

// The personal features (API keys, Connected accounts, Your data, Desktop
// tools) are what a person may do, not doors a key opens: the key editor never
// offers them, and a scope posted with one does not keep it, though the person
// has every one of them.
func TestAKeyScopeNeverOffersAPersonalFeature(t *testing.T) {
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	T := &Account{}
	T.DB = RootDB.(*DBase).Bucket("account")
	personal := []string{PersonalFeature.APIKeys.Key, PersonalFeature.ConnectedAccounts.Key, PersonalFeature.YourData.Key, PersonalFeature.DesktopTools.Key}
	out, _ := T.handleTokenTargets(&jsonapi.Call{User: "alice", R: httptest.NewRequest("GET", "/account/api/token-targets", nil)})
	b, _ := json.Marshal(out)
	for _, k := range personal {
		if strings.Contains(string(b), `"key":"`+k+`"`) {
			t.Errorf("the key editor offers %s", k)
		}
	}
	if !strings.Contains(string(b), `"key":"desktop"`) {
		t.Errorf("the key editor lost a door a key opens: %s", b)
	}
	if got := T.grantableScope("alice", &TokenScope{Features: personal}); len(got.Features) != 0 {
		t.Errorf("a scope kept personal features: %v", got.Features)
	}
}
