package admin

import (
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/snugforge/kvlite"
)

// Sign-in shows three of the Tuning tab's knobs by key. A key that stops being
// registered (renamed, removed) is left off the form without a word, so the
// setting would quietly be on one tab only.
func TestSignInTunablesAreRegistered(t *testing.T) {
	for _, k := range signInTunables {
		if _, ok := LookupTunable(k); !ok {
			t.Errorf("Sign-in shows %q, which is not a registered tunable", k)
		}
	}
	if got := len(tunableFieldsFor(signInTunables...)); got != len(signInTunables) {
		t.Errorf("Sign-in builds %d tunable fields, want %d", got, len(signInTunables))
	}
}

// Site Settings was split into Site and Sign-in. Every field it had is on one
// of them or, for the fetch cache quota, beside Reclaim space: a split that
// drops a field leaves a setting with no screen.
func TestSiteSettingsFieldsAllHaveAHome(t *testing.T) {
	a := &AdminApp{}
	shown := map[string]bool{}
	for _, sec := range append(a.systemSections(), buildTunableSections()...) {
		for _, fp := range formPanelsIn(sec.Body) {
			for _, f := range fp.Fields {
				shown[f.Field] = true
			}
		}
	}
	for _, h := range tuningHomes {
		for _, fp := range formPanelsIn(h.attach(nil)) {
			for _, f := range fp.Fields {
				shown[f.Field] = true
			}
		}
	}
	for _, f := range []string{
		"allow_signup", "ui_theme", "ui_style", "service_name", "doc_brand", "site_name",
		"external_url", "timezone", "notify_from", "api_key_allow_query",
		"session_days", "session_absolute_days", "max_login_attempts",
		"lockout_minutes", "fetch_cache_quota_mb",
	} {
		if !shown[f] {
			t.Errorf("%s is on no settings form", f)
		}
	}
}

// Network Timeouts and Agent Loop Tuning were one-form sections on other tabs.
// The history budget is a pane on its Tuning category, and the network
// timeouts sit beside Research Sources; both still save to their own stores.
func TestRelocatedPanesAreOnTheirCategories(t *testing.T) {
	want := map[string]string{"api/network": "Research Sources", "api/agent-loop-tuning": "Turns & context"}
	found := map[string]string{}
	for _, sec := range buildTunableSections() {
		for _, fp := range formPanelsIn(sec.Body) {
			if _, ok := want[fp.Source]; ok {
				found[fp.Source] = sec.Title
			}
		}
	}
	for title, h := range tuningHomes {
		for _, fp := range formPanelsIn(h.attach(nil)) {
			if _, ok := want[fp.Source]; ok {
				found[fp.Source] = title
			}
		}
	}
	for src, cat := range want {
		if found[src] != cat {
			t.Errorf("%s is on %q, want the %q category", src, found[src], cat)
		}
	}
}

// A new team comes from a "New team" dialog, as the other lists' new things
// do, not from a form left open at the top of the section.
func TestANewTeamComesFromADialog(t *testing.T) {
	for _, sec := range (&AdminApp{}).systemSections() {
		if sec.Title != "Teams" {
			continue
		}
		st, _ := sec.Body.(ui.Stack)
		if len(formPanelsIn(sec.Body)) != 0 {
			t.Error("Teams still has a form open at the top")
		}
		for _, c := range st.Children {
			if mb, ok := c.(ui.ModalButton); ok && mb.Label == "＋ New team" {
				fp, ok := mb.Body.(ui.FormPanel)
				if !ok || fp.PostURL != "api/app-groups" || fp.Method != "POST" || len(fp.Fields) == 0 || fp.Fields[0].Field != "name" || !fp.Fields[0].Required {
					t.Errorf("the New team dialog does not create a team: %+v", mb.Body)
				}
				return
			}
		}
		t.Fatal("Teams has no New team button")
	}
	t.Fatal("no Teams section")
}

// System Status names what each figure measures. "Auth enabled" is whether
// any account exists, so whether pages ask anyone to sign in; "Active
// sessions" counted the runs going now, and read as signed-in people, so a
// busy admin saw 0 and took it for a fault.
func TestSystemStatusSaysWhatItCounts(t *testing.T) {
	a := &AdminApp{}
	dp, ok := a.systemSections()[0].Body.(ui.DisplayPanel)
	if !ok {
		t.Fatal("System Status is not the first section's display")
	}
	got := map[string]string{}
	for _, p := range dp.Pairs {
		got[p.Field] = p.Label
	}
	for field, want := range map[string]string{"auth_enabled": "Sign-in required", "active_sessions": "Running now"} {
		if got[field] != want {
			t.Errorf("%s is labelled %q, want %q", field, got[field], want)
		}
	}
}

// Two openings that otherwise show only on their own settings are on the
// status panel: admin pages any address may reach, and features every person
// may use, a feature not set yet included (it reads as Everyone).
func TestSystemStatusNamesWhatIsOpen(t *testing.T) {
	if v, st := adminAddressesRow("  "); st != "warn" || !strings.Contains(v, "Any address") {
		t.Errorf("a blank admin list: %q %q", v, st)
	}
	if v, st := adminAddressesRow("10.0.0.0/24"); st != "ok" || !strings.Contains(v, "10.0.0.0/24") {
		t.Errorf("a set admin list: %q %q", v, st)
	}

	// API keys is core's own feature, registered for every build: one made
	// here would be in every other test's Feature Access list.
	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	if v, st := a.featuresOpenRow(); st != "warn" || !strings.Contains(v, "API keys") {
		t.Errorf("a feature not set yet: %q %q", v, st)
	}
	SetFeatureAllowedUsers(a.db, "api_keys", []string{"alice"})
	if v, _ := a.featuresOpenRow(); strings.Contains(v, "API keys") {
		t.Errorf("a feature limited to a list still named: %q", v)
	}
	dp := a.systemSections()[0].Body.(ui.DisplayPanel)
	fields := map[string]string{}
	for _, p := range dp.Pairs {
		fields[p.Field] = p.StatusField
	}
	for f, st := range map[string]string{"admin_addresses": "admin_addresses_status", "features_open": "features_open_status"} {
		if fields[f] != st {
			t.Errorf("%s is not on the panel with its status (%q)", f, fields[f])
		}
	}
}
