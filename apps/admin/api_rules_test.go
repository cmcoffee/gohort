package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	rules "github.com/cmcoffee/gohort/core/prompts"
	"github.com/cmcoffee/snugforge/kvlite"
)

// Global rules are edited under Governance now. The endpoint round-trips the
// list (pasted list markers dropped), and only an administrator reaches it.

func TestGovernanceRulesRoundTripAndAreAdminOnly(t *testing.T) {
	store := &DBase{Store: kvlite.MemStore()}
	SetPromptOverrideDB(store)
	t.Cleanup(func() { SetPromptOverrideDB(nil) })

	db := &DBase{Store: kvlite.MemStore()}
	a := &AdminApp{db: db}
	mux := http.NewServeMux()
	a.registerRulesRoutes(mux)
	call := func(method, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/global-rules", strings.NewReader(body))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}

	// No users configured: the admin gate passes, as it does on a fresh install.
	if w := call("POST", `{"rules":"- Do not share customer names.\n2. Refuse illegal actions.\n\n"}`, nil); w.Code/100 != 2 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	got := rules.EnabledGlobalRules()
	if len(got) != 2 || got[0].Text != "Do not share customer names." || got[1].Text != "Refuse illegal actions." {
		t.Fatalf("rules not saved as one clean line each: %+v", got)
	}
	if w := call("GET", "", nil); !strings.Contains(w.Body.String(), "Refuse illegal actions.") {
		t.Errorf("GET does not return the saved rules: %s", w.Body.String())
	}

	// With users, a non-admin is refused.
	AuthSetUser(db, "boss", "pw", true)
	AuthSetUser(db, "bob", "pw", false)
	prevAuth := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prevAuth })
	tok := AuthCreateSession(db, "bob")
	if w := call("POST", `{"rules":"nothing"}`, &http.Cookie{Name: "gohort_session", Value: tok}); w.Code != http.StatusForbidden {
		t.Errorf("a non-admin changed the deployment's rules: %d", w.Code)
	}
}

// Style rules live beside them now. The list is the whole truth: a shipped
// rule whose line is dropped switches off, one that is kept stays on, a
// reworded one becomes an override, and a new line is a custom rule.
func TestGovernanceStyleRulesReplaceTheList(t *testing.T) {
	store := &DBase{Store: kvlite.MemStore()}
	SetPromptOverrideDB(store)
	t.Cleanup(func() { SetPromptOverrideDB(nil) })
	shipped := rules.BuiltinStyleRules()
	if len(shipped) < 2 {
		t.Skip("needs two shipped style rules")
	}
	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	mux := http.NewServeMux()
	a.registerRulesRoutes(mux)
	post := func(lines ...string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"rules": strings.Join(lines, "\n")})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/style-rules", strings.NewReader(string(body))))
		if w.Code/100 != 2 {
			t.Fatalf("save: %d %s", w.Code, w.Body.String())
		}
	}
	enabled := func() []string {
		var out []string
		for _, r := range rules.EnabledStyleRules() {
			out = append(out, r.Text)
		}
		return out
	}

	// Keep the first shipped rule, reword the second, drop the rest, add one.
	post(shipped[0].Text, "- "+shipped[1].Text+" Reworded.", "Answer in plain sentences, not bullet lists.")
	got := strings.Join(enabled(), "\n")
	if !strings.Contains(got, shipped[0].Text) || !strings.Contains(got, shipped[1].Text+" Reworded.") ||
		!strings.Contains(got, "Answer in plain sentences") {
		t.Fatalf("the saved list is not what is live:\n%s", got)
	}
	for _, s := range shipped[2:] {
		if strings.Contains(got, s.Text) {
			t.Errorf("a dropped shipped rule is still live: %q", s.Text)
		}
	}
	if n := len(enabled()); n != 3 {
		t.Errorf("want exactly the three saved lines live, got %d", n)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/style-rules", nil))
	if !strings.Contains(w.Body.String(), "Answer in plain sentences") {
		t.Errorf("GET does not return the saved list: %s", w.Body.String())
	}

	// Both lists sit in the one Rules section, each saved to its own endpoint.
	spec, _ := json.Marshal(rulesSection())
	if !strings.Contains(string(spec), "api/global-rules") || !strings.Contains(string(spec), "api/style-rules") {
		t.Errorf("the Rules section should carry both lists: %s", spec)
	}
}

// The Always list offers the three breach modes, with the markers the
// guardrail check reads; the Style list offers none.
func TestTheAlwaysListOffersBreachModes(t *testing.T) {
	always, style := alwaysRulesForm().Fields[0], styleRulesForm().Fields[0]
	if len(always.RowModes) != 3 || always.RowModes[0].Marker != "" || always.RowModes[1].Marker != "?" || always.RowModes[2].Marker != "~" {
		t.Fatalf("breach modes = %+v", always.RowModes)
	}
	if len(style.RowModes) != 0 {
		t.Error("style rules are not enforced by the check, so they offer no breach mode")
	}
	raw, _ := json.Marshal(always)
	if !strings.Contains(string(raw), `"row_modes":[{"marker":"","label":"Block"`) {
		t.Errorf("the field should carry its modes to the page: %s", raw)
	}
}

// How carefully the Always rules are checked, and what a failed check does,
// save beside the rules. A post carrying only the rules leaves them alone.
func TestGovernanceRuleCheckingSettings(t *testing.T) {
	store := &DBase{Store: kvlite.MemStore()}
	SetPromptOverrideDB(store)
	t.Cleanup(func() { SetPromptOverrideDB(nil) })
	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	mux := http.NewServeMux()
	a.registerRulesRoutes(mux)
	call := func(method, body string) string {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, "/api/global-rules", strings.NewReader(body)))
		if w.Code/100 != 2 {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if got := call("GET", ""); !strings.Contains(got, `"depth":"quick"`) || !strings.Contains(got, `"if_unchecked":"block"`) {
		t.Fatalf("defaults should be quick and block: %s", got)
	}
	call("POST", `{"rules":"Never discuss the lunar calendar.","depth":"thorough","if_unchecked":"allow"}`)
	if rules.GlobalRulesDepth() != rules.RuleDepthThorough || !rules.GlobalRulesFailOpen() {
		t.Fatalf("settings not saved: %s %v", rules.GlobalRulesDepth(), rules.GlobalRulesFailOpen())
	}
	call("POST", `{"rules":"Never discuss the lunar calendar."}`)
	if rules.GlobalRulesDepth() != rules.RuleDepthThorough || !rules.GlobalRulesFailOpen() {
		t.Error("a post of the rules alone reset how they are checked")
	}
	fields := map[string]bool{}
	for _, f := range alwaysRulesForm().Fields {
		fields[f.Field] = true
	}
	if !fields["depth"] || !fields["if_unchecked"] {
		t.Errorf("the Always form should carry both settings: %v", fields)
	}
}

func TestGovernanceWhenRepliesAreChecked(t *testing.T) {
	store := &DBase{Store: kvlite.MemStore()}
	SetPromptOverrideDB(store)
	t.Cleanup(func() { SetPromptOverrideDB(nil) })
	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	mux := http.NewServeMux()
	a.registerRulesRoutes(mux)
	get := func() string {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/global-rules", nil))
		return w.Body.String()
	}
	if !strings.Contains(get(), `"when_checked":"before"`) || rules.GlobalRulesStreaming() {
		t.Fatal("replies are checked before they are shown by default")
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/global-rules", strings.NewReader(`{"rules":"x","when_checked":"stream"}`)))
	if !rules.GlobalRulesStreaming() || !strings.Contains(get(), `"when_checked":"stream"`) {
		t.Error("the streaming choice should save and read back")
	}
}

// Both Rules lists save as they change, like the rest of the admin settings,
// rather than behind a Save button.
func TestTheRulesListsSaveOnChange(t *testing.T) {
	if alwaysRulesForm().SubmitLabel != "" || styleRulesForm().SubmitLabel != "" {
		t.Error("the Rules lists should save on change, with no Save button")
	}
}

// An Always rule's exceptions are rows naming the rule by its text: saved
// onto the rule, returned as rows, kept when a save sends none, gone when the
// rule is reworded; an exception naming no rule is dropped. The form offers
// them, one row each.
func TestAlwaysRulesTakeExceptions(t *testing.T) {
	store := &DBase{Store: kvlite.MemStore()}
	SetPromptOverrideDB(store)
	t.Cleanup(func() { SetPromptOverrideDB(nil) })
	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	mux := http.NewServeMux()
	a.registerRulesRoutes(mux)
	call := func(method, body string) string {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, "/api/global-rules", strings.NewReader(body)))
		return w.Body.String()
	}
	law := "Do not get me in trouble."
	call("POST", `{"rules":"`+law+`\nNever share an address.","exceptions":[`+
		`{"rule":"`+law+`","condition":"it involves only the owner's own likeness, at the owner's request"},`+
		`{"rule":"`+law+`","condition":"the owner says it is a joke between friends"},`+
		`{"rule":"A rule that is not there","condition":"anything"},{"rule":"`+law+`","condition":"  "}]}`)
	got := rules.EnabledGlobalRules()
	if len(got) != 2 || len(got[0].Except) != 2 || got[0].Except[1] != "the owner says it is a joke between friends" || len(got[1].Except) != 0 {
		t.Fatalf("exceptions saved: %+v", got)
	}
	var back struct {
		Exceptions []ruleException `json:"exceptions"`
	}
	json.Unmarshal([]byte(call("GET", "")), &back)
	if len(back.Exceptions) != 2 || back.Exceptions[0].Rule != law {
		t.Errorf("returned rows: %+v", back.Exceptions)
	}
	// The owner exception is a row of its own kind, saved as the rule's
	// setting rather than a condition, and returned as that row.
	call("POST", `{"rules":"`+law+`","exceptions":[{"rule":"`+law+`","who":"owner","condition":""}]}`)
	if got := rules.EnabledGlobalRules(); len(got) != 1 || !got[0].ExceptOwner || len(got[0].Except) != 0 {
		t.Fatalf("the owner exception saved: %+v", got)
	}
	json.Unmarshal([]byte(call("GET", "")), &back)
	if len(back.Exceptions) != 1 || back.Exceptions[0].Who != "owner" {
		t.Errorf("the owner row returned: %+v", back.Exceptions)
	}
	call("POST", `{"rules":"`+law+`"}`)
	if got := rules.EnabledGlobalRules(); !got[0].ExceptOwner {
		t.Error("a save without exceptions dropped the owner exception")
	}
	call("POST", `{"rules":"`+law+`\nNever share an address.","exceptions":[`+
		`{"rule":"`+law+`","condition":"it involves only the owner's own likeness, at the owner's request"},`+
		`{"rule":"`+law+`","condition":"the owner says it is a joke between friends"}]}`)
	if got := rules.EnabledGlobalRules(); got[0].ExceptOwner {
		t.Error("exceptions sent without the owner row kept it")
	}
	// A save of the rules alone keeps them.
	call("POST", `{"rules":"`+law+`\nNever share an address."}`)
	if got := rules.EnabledGlobalRules(); len(got[0].Except) != 2 {
		t.Errorf("a save without exceptions dropped them: %+v", got[0])
	}
	// Reworded, the rule starts with none.
	call("POST", `{"rules":"Do not get me into trouble.\nNever share an address."}`)
	if got := rules.EnabledGlobalRules(); len(got[0].Except) != 0 {
		t.Errorf("a reworded rule kept exceptions written for the old wording: %+v", got[0])
	}
	found := false
	for _, f := range alwaysRulesForm().Fields {
		if f.Field == "exceptions" && f.Type == "rows" && len(f.Columns) == 3 && f.Columns[0].Type == "select" && f.Columns[1].Field == "who" {
			found = true
		}
	}
	if !found {
		t.Error("the Always form offers no exception rows")
	}
}

// A deployment rule bound to a tool nothing here can call is checked
// nowhere. One written that way is refused; one whose tool went away after it
// was saved is kept, listed as not being checked, and does not stop other
// edits; the page shows that list only while there is something on it.
func TestARuleBoundToAMissingToolIsRefusedOrListed(t *testing.T) {
	store := &DBase{Store: kvlite.MemStore()}
	SetPromptOverrideDB(store)
	t.Cleanup(func() { SetPromptOverrideDB(nil) })
	known := map[string]bool{"web_search": true, "fetch_url": true}
	rules.SetRuleBindings(func() map[string]bool { return known }, func(rule string) []string {
		var out []string
		for _, f := range strings.Fields(rule) {
			if !strings.HasPrefix(f, "#") {
				break
			}
			out = append(out, f[1:])
		}
		return out
	})
	t.Cleanup(func() { rules.SetRuleBindings(nil, nil) })

	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	mux := http.NewServeMux()
	a.registerRulesRoutes(mux)
	call := func(method, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, "/api/global-rules", strings.NewReader(body)))
		return w
	}
	post := func(lines ...string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]string{"rules": strings.Join(lines, "\n")})
		return call("POST", string(b))
	}

	typo := "#websearch Never search for our customers' names."
	if w := post(typo); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "websearch") || !strings.Contains(w.Body.String(), "checked nowhere") {
		t.Fatalf("a rule bound to a tool nothing can call should be refused: %d %s", w.Code, w.Body.String())
	}
	if n := len(rules.GlobalRules()); n != 0 {
		t.Fatalf("a refused save wrote %d rules", n)
	}

	search := "#web_search #fetch_url Never search for our customers' names."
	if w := post(search); w.Code/100 != 2 {
		t.Fatalf("a rule bound to callable tools should save: %d %s", w.Code, w.Body.String())
	}
	var got struct {
		NotChecked string `json:"not_checked"`
	}
	json.Unmarshal(call("GET", "").Body.Bytes(), &got)
	if got.NotChecked != "" || len(rulesSectionBody()) != 2 {
		t.Fatalf("nothing is unchecked yet, so nothing is listed: %q, %d parts", got.NotChecked, len(rulesSectionBody()))
	}

	// One of its tools goes away: checked for the other. Then both.
	delete(known, "fetch_url")
	json.Unmarshal(call("GET", "").Body.Bytes(), &got)
	if !strings.Contains(got.NotChecked, "bound to fetch_url") || !strings.Contains(got.NotChecked, "for fetch_url it is checked nowhere") {
		t.Errorf("a rule with one tool gone should say so for that tool: %q", got.NotChecked)
	}
	delete(known, "web_search")
	json.Unmarshal(call("GET", "").Body.Bytes(), &got)
	if !strings.Contains(got.NotChecked, "so it is checked nowhere") || len(rulesSectionBody()) != 3 {
		t.Errorf("a rule with every tool gone is checked nowhere, and the page lists it: %q, %d parts", got.NotChecked, len(rulesSectionBody()))
	}

	// Saved before its tools went away: kept, and another edit still saves.
	if w := post(search, "Never share a password."); w.Code/100 != 2 {
		t.Fatalf("an existing rule whose tool went away should not stop another edit: %d %s", w.Code, w.Body.String())
	}
	if n := len(rules.GlobalRules()); n != 2 {
		t.Errorf("both rules should be kept: %d", n)
	}
}

// Each Always rule has a picker for the tools it is about, offering what the
// save accepts, the search group first, kept in the line as "#name". With
// nothing saying which tools there are, no picker: it would offer names the
// save refuses.
func TestTheAlwaysRulesOfferTheToolsTheyMayBeBoundTo(t *testing.T) {
	rules.SetRuleBindings(nil, nil)
	if tags := alwaysRulesForm().Fields[0].RowTags; tags != nil {
		t.Fatalf("a picker with nothing to offer: %+v", tags)
	}
	rules.SetRuleBindings(func() map[string]bool {
		return map[string]bool{"web_search": true, "outside_search": true, "fetch_url": true}
	}, func(string) []string { return nil })
	t.Cleanup(func() { rules.SetRuleBindings(nil, nil) })
	tags := alwaysRulesForm().Fields[0].RowTags
	if tags == nil || tags.Prefix != "#" {
		t.Fatalf("no tool picker: %+v", tags)
	}
	var got []string
	for _, c := range tags.Choices {
		got = append(got, c.Value)
	}
	if strings.Join(got, ",") != "outside_search,fetch_url,web_search" {
		t.Errorf("choices %v, want the group first then by name", got)
	}
	if !strings.Contains(tags.Choices[0].Label, "every search that leaves the network") {
		t.Errorf("the group is not said in words: %q", tags.Choices[0].Label)
	}
}

// A change to either rules list goes in the activity log under who made it,
// by count rather than the rules' words, and a save that changes nothing
// adds nothing.
func TestARulesChangeIsInTheActivityLog(t *testing.T) {
	store := &DBase{Store: kvlite.MemStore()}
	SetPromptOverrideDB(store)
	t.Cleanup(func() { SetPromptOverrideDB(nil) })
	shipped := rules.BuiltinStyleRules()
	if len(shipped) < 2 {
		t.Skip("needs two shipped style rules")
	}
	db := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prevAuth })
	AuthSetUser(db, "root", "pw", true)
	tok := AuthCreateSession(db, "root")
	a := &AdminApp{db: db}
	mux := http.NewServeMux()
	a.registerRulesRoutes(mux)
	post := func(path string, body any) {
		t.Helper()
		b, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", path, strings.NewReader(string(b)))
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: tok})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code/100 != 2 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	logged := func() []string {
		var out []string
		for _, e := range activity.List(db, activity.Filter{Kind: activity.Settings}) {
			if e.User != "root" {
				t.Errorf("a rules change should name who made it: %+v", e)
			}
			out = append(out, e.Detail)
		}
		return out
	}
	law, other := "Do not share customer names.", "Refuse illegal actions."
	post("/api/global-rules", map[string]any{"rules": law + "\n" + other})
	post("/api/global-rules", map[string]any{"rules": law + "\nNever share an address.", "depth": rules.RuleDepthThorough,
		"exceptions": []map[string]string{{"rule": law, "condition": "the owner asks about their own"}}})
	post("/api/global-rules", map[string]any{"rules": law + "\nNever share an address."})
	// The rules stay; only the shipped Style rule's wording changes.
	style := []string{}
	for _, r := range rules.EnabledStyleRules() {
		style = append(style, r.Text)
	}
	post("/api/style-rules", map[string]string{"rules": strings.Join(style, "\n")})
	style[1] = style[1] + " Reworded."
	post("/api/style-rules", map[string]string{"rules": strings.Join(style, "\n")})

	got := strings.Join(logged(), "\n")
	for _, want := range []string{
		"changed the Always rules: added 2",
		"changed the Always rules: added 1; removed 1; exceptions changed on 1; checked "+rules.RuleDepthThorough+" (was ",
		"changed the Style rules: added 1; removed 1",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if n := len(logged()); n != 3 {
		t.Errorf("a save that changes nothing should add nothing: %d entries\n%s", n, got)
	}
	if strings.Contains(got, "customer names") {
		t.Error("the rules' own words reached the activity log")
	}
}
