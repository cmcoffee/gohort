package admin

import (
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
)

// A knob is shown in one place: beside what it tunes, on its app's page, or on
// the Tuning tab. Two forms over one key show two values once either saves,
// and a knob on none has no screen.
func TestEveryKnobIsShownInOnePlace(t *testing.T) {
	where := map[string][]string{}
	note := func(place string, fields []ui.FormField) {
		for _, f := range fields {
			if _, ok := LookupTunable(f.Field); ok {
				where[f.Field] = append(where[f.Field], place)
			}
		}
	}
	for _, sec := range buildTunableSections() {
		for _, fp := range formPanelsIn(sec.Body) {
			note("Tuning > "+sec.Title, fp.Fields)
		}
	}
	for title, h := range tuningHomes {
		for _, fp := range formPanelsIn(h.attach(nil)) {
			note(title, fp.Fields)
		}
	}
	note("Sign-in", tunableFieldsFor(signInTunables...))
	// A model tier's call settings, in that tier's own form.
	for _, sec := range (&AdminApp{}).llmSections() {
		for _, fp := range formPanelsIn(sec.Body) {
			note("Models > "+sec.Title, fp.Fields)
		}
	}
	apps := map[string]bool{}
	for _, s := range AllTunableSpecs() {
		if s.App != "" && isListableApp(s.App) && !apps[s.App] {
			apps[s.App] = true
			if fp := appTuningForm(s.App); fp != nil {
				note("Apps > "+s.App, fp.Fields)
			}
		}
	}
	for _, s := range AllTunableSpecs() {
		if s.App != "" && !isListableApp(s.App) {
			continue // a test app with no page
		}
		if n := len(where[s.Key]); n != 1 {
			t.Errorf("%s is shown %d times: %v", s.Key, n, where[s.Key])
		}
	}
}

// A home names a section the admin page has: one that does not exist would
// take its knobs off the Tuning tab and show them nowhere.
func TestEveryTuningHomeIsASection(t *testing.T) {
	for title, h := range tuningHomes {
		if _, ok := sectionGroup[title]; !ok {
			t.Errorf("%q is not a section on the admin page", title)
		}
		if sectionGroup[title] == tuningTab || sectionGroup[title] == AppsTabGroup {
			t.Errorf("%q is on the %s tab, where a home is not attached", title, sectionGroup[title])
		}
		_ = h // each key is checked against the full registry in the root package
	}
}
