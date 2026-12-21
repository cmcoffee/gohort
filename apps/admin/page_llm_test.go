package admin

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

// The thinking switch on a model reads positively: on lets the model think.
// It stores disable_thinking, so it is inverted, on the worker's and the
// lead's form (the Judge model never thinks, so has none), and the old
// "force think=false" wording is gone.
func TestTheThinkingSwitchReadsPositively(t *testing.T) {
	if f := thinkField(); f.Field != "disable_thinking" || f.Label != "Let the model think" || f.Type != "toggle" || !f.Invert {
		t.Errorf("the thinking switch: %+v", f)
	}
	src, err := os.ReadFile("page_llm.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	if n := strings.Count(s, "thinkField(),"); n != 2 {
		t.Errorf("the thinking switch is on %d of the 2 forms", n)
	}
	if strings.Contains(s, "force think=false") {
		t.Error("the old wording is back")
	}
}

// tierForm is the form on the Models page that reads source.
func tierForm(t *testing.T, source string) ui.FormPanel {
	t.Helper()
	for _, sec := range (&AdminApp{}).llmSections() {
		for _, f := range formPanelsIn(sec.Body) {
			if f.Source == source {
				return f
			}
		}
	}
	t.Fatalf("no form reads %s", source)
	return ui.FormPanel{}
}

// Re-check sits beside Test connection on each model's own form, where
// somebody looking at the model finds it, and runs the maintenance pass for
// that tier's model with its progress and Stop. No card has it as a row of
// its own any more.
func TestTheModelsPageOffersReCheckForEachTier(t *testing.T) {
	if !maintenanceGroupKnown("Models") {
		t.Error("the Models group is not laid out, so its tasks show under Housekeeping")
	}
	for source, key := range map[string]string{"api/worker-llm": "worker", "api/lead-llm": "lead", "api/judge-llm": "offload"} {
		f := tierForm(t, source)
		if f.TestURL == "" || len(f.Actions) != 1 {
			t.Errorf("%s: test %q, actions %+v", source, f.TestURL, f.Actions)
			continue
		}
		a := f.Actions[0]
		k := "key=models.remap." + key
		if a.Label != "Re-check model" || a.PostTo != "api/maintenance?"+k || a.Method != "POST" ||
			a.ProgressSource != "api/maintenance/progress?"+k || a.CancelTo != "api/maintenance/cancel?"+k ||
			a.Confirm == "" || len(a.Invalidate) != 1 || a.Invalidate[0] != "api/llm-adaptations" {
			t.Errorf("%s: Re-check is %+v", source, a)
		}
	}
	for _, sec := range (&AdminApp{}).llmSections() {
		if st, ok := sec.Body.(ui.Stack); ok {
			for _, c := range st.Children {
				if l, ok := c.(ui.ActionList); ok && strings.Contains(l.Source, "group=Models") {
					t.Errorf("%s still has a Re-check row of its own", sec.Title)
				}
			}
		}
	}
	var tiers []string
	for _, f := range ListMaintenanceFuncs() {
		if f.Group == "Models" {
			tiers = append(tiers, f.Label)
		}
	}
	if strings.Join(tiers, ", ") != "Re-check the Worker model, Re-check the Lead model, Re-check the Offload model" {
		t.Errorf("Models tasks: %v", tiers)
	}
}

// advancedOf is what a form folds under its one Advanced header: the fields
// after it. It fails when the form has no such header, or more than one
// closed header.
func advancedOf(t *testing.T, f ui.FormPanel) []ui.FormField {
	t.Helper()
	at := -1
	for i, ff := range f.Fields {
		if ff.Type == "header" && ff.Collapsed {
			if at >= 0 {
				t.Fatalf("%s has more than one closed area: %q and %q", f.Source, f.Fields[at].Label, ff.Label)
			}
			at = i
		}
	}
	if at < 0 || f.Fields[at].Label != "Advanced" {
		t.Fatalf("%s has no Advanced area", f.Source)
	}
	for _, ff := range f.Fields[at+1:] {
		if ff.Type == "header" {
			t.Fatalf("%s: a header after Advanced ends it early: %+v", f.Source, ff)
		}
	}
	return f.Fields[at+1:]
}

// A tier keeps every set-once setting in ONE closed Advanced area, the last
// thing on its form, each kind under a subheading that folds with it: how
// much it thinks, how its thinking is turned off (hidden with its switches on
// a provider that has none), and, on the worker, every call to it. The
// Offload model's one knob is in its own form's Advanced the same way.
func TestATierKeepsItsSettingsInOneAdvancedArea(t *testing.T) {
	for _, source := range []string{"api/worker-llm", "api/lead-llm"} {
		adv := advancedOf(t, tierForm(t, source))
		var heads []string
		under := map[string]string{}
		head := ""
		for _, f := range adv {
			if f.Type == "subheading" {
				head = f.Label
				heads = append(heads, f.Label)
				if f.Label == "Turning thinking off" && (f.Field == "" || f.ShowWhen == "") {
					t.Errorf("%s: the no-think heading does not hide with its switches: %+v", source, f)
				}
				continue
			}
			under[f.Field] = head
		}
		want := "How much it thinks, Turning thinking off"
		if source == "api/worker-llm" {
			want += ", Every call to it"
		}
		if strings.Join(heads, ", ") != want {
			t.Errorf("%s: Advanced headings %v", source, heads)
		}
		for field, h := range map[string]string{
			"disable_thinking": "How much it thinks", "thinking_budget": "How much it thinks",
			"default_effort": "How much it thinks", "max_effort": "How much it thinks",
			"no_think_use_kwarg": "Turning thinking off", "no_think_send_budget": "Turning thinking off",
			"no_think_budget": "Turning thinking off", "no_think_prepend_system": "Turning thinking off",
			"no_think_prepend_user": "Turning thinking off",
		} {
			if under[field] != h {
				t.Errorf("%s: %s is under %q, not %q", source, field, under[field], h)
			}
		}
		for _, k := range tierTunables[LLMTable] {
			got, ok := under[k]
			if source == "api/worker-llm" && got != "Every call to it" {
				t.Errorf("worker: %s is under %q", k, got)
			}
			if source == "api/lead-llm" && ok {
				t.Errorf("lead: shows the worker's %s", k)
			}
		}
	}
	adv := advancedOf(t, tierForm(t, "api/judge-llm"))
	if len(adv) != 2 || adv[0].Type != "subheading" || adv[1].Field != "tune_judge_prompt_max" {
		t.Errorf("offload Advanced: %+v", adv)
	}
	// Each knob in a tier's form is off the Tuning tab and off the generic
	// section forms, so it is set in one place.
	homed := homedTunables()
	for table, keys := range tierTunables {
		for _, k := range keys {
			if _, ok := LookupTunable(k); !ok {
				t.Errorf("%s: %s is not a registered knob", table, k)
			}
			if !homed[k] {
				t.Errorf("%s shows on the Tuning tab as well", k)
			}
		}
	}
	for _, title := range []string{"Worker LLM", "Decision Offloading"} {
		if _, ok := tuningHomes[title]; ok {
			t.Errorf("%s still has a second settings form under it", title)
		}
	}
}

// A tier's form saves the call settings in its Advanced area with the rest of
// the tier, the way api/settings stores them: a changed value is kept, one
// back at its default is no setting, and the form reads them back. Only the
// tier's own knobs are taken: the Lead form cannot set the worker's.
func TestATierFormSavesItsCallSettings(t *testing.T) {
	a, _ := settingsAdmin(t)
	s, ok := LookupTunable("tune_llm_retries")
	if !ok || s.Default+1 > s.Max {
		t.Skip("tune_llm_retries is not a knob with room above its default")
	}
	post := func(table string, worker bool, body string) {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/x", strings.NewReader(body))
		if _, err := a.handleLLMConfigPost(table, worker)(&jsonapi.Call{W: httptest.NewRecorder(), R: r}, json.RawMessage(body)); err != nil {
			t.Fatalf("save: %v", err)
		}
	}
	read := func() any {
		t.Helper()
		out, err := a.handleLLMConfig(LLMTable, true)(&jsonapi.Call{R: httptest.NewRequest("GET", "/api/x", nil)})
		if err != nil {
			t.Fatal(err)
		}
		return out.(map[string]any)["tune_llm_retries"]
	}
	up := s.Default + 1
	post(LeadLLMTable, false, `{"tune_llm_retries":`+jsonNum(up)+`}`)
	if TunableEffectiveValue("tune_llm_retries") != s.Default {
		t.Error("the Lead form set the worker's retries")
	}
	post(LLMTable, true, `{"tune_llm_retries":`+jsonNum(up)+`}`)
	if TunableEffectiveValue("tune_llm_retries") != up || read() != up {
		t.Errorf("saved %v, effective %v, read back %v", up, TunableEffectiveValue("tune_llm_retries"), read())
	}
	post(LLMTable, true, `{"tune_llm_retries":`+jsonNum(s.Default)+`}`)
	var stored float64
	if a.db.Get(WebTable, "tune_llm_retries", &stored) {
		t.Errorf("the default was stored as a setting (%v), so a later default would not reach it", stored)
	}
}
