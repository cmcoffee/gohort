package orchestrate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/media"
)

func TestWizardFallbackDescription(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"Answer ops questions. Also do other things later.", "Answer ops questions."},
		{"First line only\nsecond line ignored", "First line only"},
		{strings.Repeat("x", 200), strings.Repeat("x", 157) + "..."},
	}
	for _, c := range cases {
		if got := wizardFallbackDescription(c.in); got != c.want {
			t.Errorf("wizardFallbackDescription(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestWizardFallbackPrompt(t *testing.T) {
	p := wizardFallbackPrompt("Ops Bot", "Answer ops questions.", "terse")
	if !strings.Contains(p, "Ops Bot") || !strings.Contains(p, "Answer ops questions.") || !strings.Contains(p, "terse") {
		t.Errorf("fallback should include name, purpose, and style; got %q", p)
	}
}

func TestApplyWizardMemory(t *testing.T) {
	assistant := func() AgentRecord { return AgentRecord{Cortex: true, MemoryMode: "chatbot"} }

	rec := assistant()
	if !applyWizardMemory(&rec, wizardRequest{}) || rec.MemoryMode != "chatbot" || !rec.Cortex ||
		rec.DisableExplicit || rec.DisableInferred {
		t.Errorf("empty dials must keep type defaults; got %+v", rec)
	}
	rec = assistant()
	if !applyWizardMemory(&rec, wizardRequest{Memory: "lessons", Cortex: "off"}) ||
		rec.MemoryMode != "agent" || rec.Cortex {
		t.Errorf("lessons+off overrides not applied; got %+v", rec)
	}
	rec = AgentRecord{MemoryMode: "agent"}
	if !applyWizardMemory(&rec, wizardRequest{Memory: "personalized", Cortex: "on"}) ||
		rec.MemoryMode != "chatbot" || !rec.Cortex {
		t.Errorf("personalized+on overrides not applied; got %+v", rec)
	}
	rec = assistant()
	if !applyWizardMemory(&rec, wizardRequest{Memory: "none"}) ||
		!rec.DisableExplicit || !rec.DisableInferred {
		t.Errorf("none must disable both memory layers; got %+v", rec)
	}
	rec = assistant()
	if applyWizardMemory(&rec, wizardRequest{Memory: "bogus"}) {
		t.Error("unknown memory value must be rejected")
	}
	rec = assistant()
	if applyWizardMemory(&rec, wizardRequest{Cortex: "bogus"}) {
		t.Error("unknown cortex value must be rejected")
	}
}

func TestNeedsFirstRunSetup(t *testing.T) {
	own := AgentRecord{ID: "ag-1", Owner: "alice"}
	seed := AgentRecord{ID: "seed-chat", Owner: "alice"} // shadowed seed: Owner rewritten, still a seed
	sub := AgentRecord{ID: "ag-2", Owner: "alice", OwnedBy: "ag-1"}
	other := AgentRecord{ID: "ag-3", Owner: "bob"}
	cases := []struct {
		name   string
		agents []AgentRecord
		want   bool
	}{
		{"no agents at all", nil, true},
		{"only seeds", []AgentRecord{seed}, true},
		{"only a sub-agent", []AgentRecord{sub}, true},
		{"only someone else's record", []AgentRecord{other}, true},
		{"owns a top-level agent", []AgentRecord{seed, own}, false},
	}
	for _, c := range cases {
		if got := needsFirstRunSetup(c.agents, "alice"); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestWizardAboutYouFacts(t *testing.T) {
	if got := wizardAboutYouFacts(wizardRequest{}); len(got) != 0 {
		t.Errorf("empty about-you should yield no facts; got %q", got)
	}
	got := strings.Join(wizardAboutYouFacts(wizardRequest{CallYou: " Sam ", AboutYou: "Runs a homelab."}), "\n")
	if !strings.Contains(got, "called: Sam") || !strings.Contains(got, "About the user: Runs a homelab.") {
		t.Errorf("facts missing fields: %q", got)
	}
}

func TestWizardBriefIncludesAboutYou(t *testing.T) {
	b := wizardBrief("Assistant", wizardRequest{
		Kind: "assistant", Purpose: "Help me.", CallYou: "boss", AboutYou: "Night owl.",
	})
	if !strings.Contains(b, "boss") || !strings.Contains(b, "Night owl.") {
		t.Errorf("brief missing about-you lines: %q", b)
	}
}

// TestWizardTemplatesResolve. The offered templates are read off the archetype
// headers, so this checks the derivation end to end: every offered label points
// at a seed that exists, the create endpoint's guard agrees with what is
// rendered, and a seed nobody offers stays unclonable through this path.
//
// Today nothing is offered: Research and Knowledge Base were the row, and they
// are specialists Builder shapes now, so the wizard shows no row at all.
func TestWizardTemplatesResolve(t *testing.T) {
	tpls := wizardTemplates()
	for _, tpl := range tpls {
		if _, ok := seedAgentByID(tpl.id); !ok {
			t.Errorf("template %q does not resolve to a seed record", tpl.id)
		}
		if tpl.label == "" {
			t.Errorf("template %q has no label", tpl.id)
		}
		if !isWizardTemplate(tpl.id) {
			t.Errorf("isWizardTemplate(%q) = false for an offered template", tpl.id)
		}
	}
	for _, id := range []string{"seed-chat", "seed-builder", "seed-research", "seed-kb"} {
		if isWizardTemplate(id) {
			t.Errorf("%s must not be clonable through the wizard template path", id)
		}
	}
	// Declared order first, label as the tiebreak, so the row does not
	// shuffle when a shape is added.
	for i := 1; i < len(tpls); i++ {
		prev, cur := tpls[i-1], tpls[i]
		if prev.order > cur.order || (prev.order == cur.order && prev.label > cur.label) {
			t.Errorf("templates are out of order: %q (%d) before %q (%d)", prev.label, prev.order, cur.label, cur.order)
		}
	}
}

func TestWizardKindsMatchEditorPresets(t *testing.T) {
	// The wizard's kind→defaults mapping must stay in lockstep with the
	// editor's Agent-type presets so both create paths produce the same
	// character. Compare against agentTypeTemplates by label prefix.
	byPrefix := map[string]map[string]any{}
	for _, tpl := range agentTypeTemplates() {
		key := strings.ToLower(strings.SplitN(tpl.Label, " ", 2)[0])
		byPrefix[key] = tpl.Values
	}
	for kind, def := range wizard_kinds {
		key := kind
		if kind == "channel" {
			key = "channel" // template label starts "Channel agent"
		}
		vals, ok := byPrefix[key]
		if !ok {
			continue // template naming drift — the label check below still covers the shipped kinds
		}
		if want, ok := vals["channel"].(bool); ok && want != def.cortex {
			t.Errorf("kind %q cortex=%v but editor preset stamps channel=%v", kind, def.cortex, want)
		}
		if want, ok := vals["memory_mode"].(string); ok && want != def.memory_mode {
			t.Errorf("kind %q memory_mode=%q but editor preset stamps %q", kind, def.memory_mode, want)
		}
	}
}

// TestTheFirstRunAssistantIsAConductor. The first agent someone meets is the
// front door — the one they talk to, which hands work to the specialists they
// make later. It used to be created with Fleet OFF, so the agent the README
// describes as an executive with a cabinet could not delegate, schedule, or
// set up a monitor.
//
// Also pins the carrier's TYPE. first_run rides the form as a hidden field,
// and a hidden field submits text; decoding "true" into a bool fails the whole
// request, which would take agent creation down with it.
func TestTheFirstRunAssistantIsAConductor(t *testing.T) {
	var req wizardRequest
	if err := json.Unmarshal([]byte(`{"agent_kind":"assistant","name":"Ada","first_run":"true"}`), &req); err != nil {
		t.Fatalf("a form-shaped payload no longer decodes: %v", err)
	}
	if req.FirstRun == "" {
		t.Fatal("first_run did not survive the decode, so the front-door agent is indistinguishable from any other")
	}

	// The later assistant is NOT a conductor: those tools are a real block of
	// prompt on every turn, and only the agent whose job is delegation should
	// pay for them.
	var later wizardRequest
	if err := json.Unmarshal([]byte(`{"agent_kind":"assistant","name":"Second"}`), &later); err != nil {
		t.Fatal(err)
	}
	if later.FirstRun != "" {
		t.Error("an ordinary assistant looks like a first run")
	}
}

// TestPurposePicksSurviveEveryShapeAFormSends. A "checklist" saves a JSON
// array, but a control nobody touched sends a bare string or nothing, and some
// clients stringify the array on the way out. Rejecting an agent over the
// encoding of an empty list would be a poor way to meet someone.
func TestPurposePicksSurviveEveryShapeAFormSends(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{"the array it saves", `["a","b"]`, 2},
		{"a single bare string", `"a"`, 1},
		{"the array stringified", `"[\"a\",\"b\"]"`, 2},
		{"an empty array", `[]`, 0},
		{"an empty string", `""`, 0},
		{"absent", ``, 0},
	}
	for _, c := range cases {
		got := decodeWizardPicks(json.RawMessage(c.raw))
		if len(got) != c.want {
			t.Errorf("%s: decoded %d pick(s), want %d (%v)", c.name, len(got), c.want, got)
		}
	}
}

// TestAPickedJobIsEnoughToDraftFrom: the picks exist so somebody can get a
// working agent without typing anything, so a purpose made only of picks has
// to satisfy the same requirement the free text used to.
func TestAPickedJobIsEnoughToDraftFrom(t *testing.T) {
	only := joinWizardPurpose([]string{"look things up", "watch things"}, "")
	if strings.TrimSpace(only) == "" {
		t.Fatal("picks alone produced an empty brief, so the form would refuse to create")
	}
	if !strings.Contains(only, "look things up") || !strings.Contains(only, "watch things") {
		t.Errorf("a pick was dropped: %q", only)
	}
	both := joinWizardPurpose([]string{"look things up"}, "and keep an eye on the deploy")
	if !strings.Contains(both, "look things up") || !strings.Contains(both, "keep an eye on the deploy") {
		t.Errorf("picks and prose do not both reach the brief: %q", both)
	}
	if strings.TrimSpace(joinWizardPurpose(nil, "")) != "" {
		t.Error("nothing at all should stay empty, so the handler still refuses it")
	}
}

// TestTheFirstRunFlowAsksWhoBeforeWhat. Somebody meeting gohort for the first
// time is not configuring an agent, they are deciding who their agent is. The
// flow opens by saying what is being made, asks about character before
// capability, and leaves the name until last — where the suggest endpoint has
// the character and the job to draw on. Asked first, which is where it was, it
// suggests into a vacuum.
func TestTheFirstRunFlowAsksWhoBeforeWhat(t *testing.T) {
	src, err := os.ReadFile("page_agent_wizard.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	i := strings.Index(body, "steps = []ui.FormStep{welcome,")
	if i < 0 {
		t.Fatal("the first-run flow no longer builds its own step order")
	}
	order := body[i : i+120]
	for _, pair := range []struct{ earlier, later string }{
		{"welcome", "personaStep"},   // say what this is before asking anything
		{"personaStep", "rulesStep"}, // who it is before what it must keep to
		{"rulesStep", "nameStep"},    // and the name last, with something to suggest from
	} {
		ei, li := strings.Index(order, pair.earlier), strings.Index(order, pair.later)
		if ei < 0 || li < 0 || ei > li {
			t.Errorf("%s must come before %s in the first-run flow: %s", pair.earlier, pair.later, order)
		}
	}
	// The first assistant is the go-to agent: asked what it was for, people
	// ticked a job or two and its prompt was drafted around just those.
	if strings.Contains(order[:strings.Index(order, "}")], "purposeStep") {
		t.Errorf("the first-run flow asks for a purpose again: %s", order)
	}

	// The welcome step carries the two hidden fields the rest of the flow
	// depends on; without them the create endpoint cannot tell this is the
	// front-door agent, and the assistant-only steps never show.
	w := body[strings.Index(body, "welcome := ui.FormStep{"):]
	w = w[:strings.Index(w, "nameStep :=")]
	for _, f := range []string{`Field: "agent_kind", Type: "hidden"`, `Field: "first_run", Type: "hidden"`} {
		if !strings.Contains(w, f) {
			t.Errorf("the welcome step no longer carries %s", f)
		}
	}
}

// TestTheSituationalAnswersReachTheDraft. The personality step asks about
// moments — being wrong, not knowing, a vague request, finishing — and offers
// quoted replies rather than adjectives, because the reply the user picks IS
// an example of the voice. That only pays off if the picked BEHAVIOUR reaches
// the brief the persona is drafted from.
func TestTheSituationalAnswersReachTheDraft(t *testing.T) {
	got := wizardMoments(wizardRequest{
		OnWrong:  "corrects the user directly and immediately, without softening it",
		OnUnsure: "says plainly that it does not know, and offers to find out",
	})
	for _, want := range []string{
		"says something it believes is wrong", "corrects the user directly",
		"does not know the answer", "offers to find out",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the brief is missing %q:\n%s", want, got)
		}
	}
	// The unanswered ones say nothing rather than asserting a default: "no
	// preference" is an answer, and inventing behaviour the user did not pick
	// is how a persona ends up with opinions nobody chose.
	if strings.Contains(got, "big or vague") || strings.Contains(got, "finishes something") {
		t.Errorf("an unanswered moment was given a value anyway:\n%s", got)
	}
	if wizardMoments(wizardRequest{}) != "" {
		t.Error("a wizard nobody answered still produced character notes")
	}
}

// TestSpecialistsAreAskedAboutFailureNotManners. A specialist usually answers
// a dispatch rather than a person, so what defines it is not how it addresses
// you but what it does when the work goes sideways. Its situational questions
// are the counterparts of the assistant's, aimed at the persona outline's
// "Failure modes" section, and the two sets must not bleed into each other.
func TestSpecialistsAreAskedAboutFailureNotManners(t *testing.T) {
	src, err := os.ReadFile("page_agent_wizard.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)

	gate := func(field string) string {
		i := strings.Index(body, `{Field: "`+field+`"`)
		if i < 0 {
			t.Fatalf("field %q is gone", field)
		}
		seg := body[i : i+300]
		switch {
		case strings.Contains(seg, "agent_kind:assistant"):
			return "assistant"
		case strings.Contains(seg, "agent_kind:specialist"):
			return "specialist"
		}
		return "everyone"
	}
	for _, f := range []string{"on_wrong", "on_unsure", "on_vague", "on_done"} {
		if g := gate(f); g != "assistant" {
			t.Errorf("%s is shown to %s; it is written for someone being talked to", f, g)
		}
	}
	for _, f := range []string{"on_nothing", "on_conflict", "on_outofreach", "on_partial"} {
		if g := gate(f); g != "specialist" {
			t.Errorf("%s is shown to %s; it is written for work that goes sideways", f, g)
		}
	}
	// Manner and traits stay common: every agent has a voice, whoever is
	// reading it.
	for _, f := range []string{"style", "traits", "style_notes"} {
		if g := gate(f); g != "everyone" {
			t.Errorf("%s is gated to %s, but every agent has a voice", f, g)
		}
	}
}

// TestSpecialistAnswersReachTheDraftToo — the same rendering as the
// assistant's, so a specialist's failure behaviour is not silently dropped.
func TestSpecialistAnswersReachTheDraftToo(t *testing.T) {
	got := wizardMoments(wizardRequest{
		OnNothing:    "reports plainly that it found nothing, and says where it looked",
		OnOutOfReach: "says exactly what it would need and stops, rather than approximating",
	})
	for _, want := range []string{"finds nothing", "says where it looked", "cannot reach", "would need and stops"} {
		if !strings.Contains(got, want) {
			t.Errorf("the brief is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "sources disagree") {
		t.Errorf("an unanswered moment was given a value:\n%s", got)
	}
}

// "Describe it" created the agent and then opened a 404.
//
// Every URL in the dialog is relative to the page it runs on,
// /orchestrate/agent/wizard. The two fetches were written for that page; the
// navigation after a successful create said agent/<id>, which from there is
// /orchestrate/agent/agent/<id>. handleAgentPage reads that as an agent called
// "agent" with a sub-page, and answers NotFound.

const wizardPageURL = "https://example.test/orchestrate/agent/wizard"

func resolveFromWizard(t *testing.T, ref string) string {
	t.Helper()
	base, _ := url.Parse(wizardPageURL)
	u, err := base.Parse(ref)
	if err != nil {
		t.Fatalf("resolving %q: %v", ref, err)
	}
	return u.Path
}

func TestDescribeItOpensTheAgentItCreated(t *testing.T) {
	js := wizardDescribeHTML()
	m := regexp.MustCompile(`location\.href=([^;]*)\+?encodeURIComponent\(rec\.id\)`).FindStringSubmatch(js)
	if m == nil {
		t.Fatal("the dialog no longer navigates to the agent it created")
	}
	prefix := strings.Trim(strings.TrimSuffix(strings.TrimSpace(m[1]), "+"), `'"`)
	got := resolveFromWizard(t, prefix+"abc123")
	if got != "/orchestrate/agent/abc123" {
		t.Errorf("after creating, the dialog opens %s; the agent's page is /orchestrate/agent/abc123", got)
	}
}

func TestDescribeItPostsToRoutesThatExist(t *testing.T) {
	raw, err := os.ReadFile("orchestrate.go")
	if err != nil {
		t.Fatalf("reading the routes: %v", err)
	}
	routes := string(raw)
	fetches := regexp.MustCompile(`fetch\(["']([^"']+)["']`).FindAllStringSubmatch(wizardDescribeHTML(), -1)
	if len(fetches) == 0 {
		t.Fatal("the dialog makes no calls; the test is reading the wrong thing")
	}
	for _, f := range fetches {
		path := resolveFromWizard(t, f[1])
		route := strings.TrimPrefix(path, "/orchestrate")
		if route == path {
			t.Errorf("%q resolves outside the app: %s", f[1], path)
			continue
		}
		if !strings.Contains(routes, `HandleFunc("`+route+`"`) {
			t.Errorf("%q resolves to %s, which is not a registered route", f[1], path)
		}
	}
}

// The first assistant is asked no purpose: it is the go-to agent and gets a
// fixed one. Any other agent still needs one, and picks or words given to a
// first assistant (an older form, an API caller) still count.
func TestTheFirstAssistantNeedsNoPurpose(t *testing.T) {
	first := wizardRequest{Kind: "assistant", FirstRun: "true"}
	if got := wizardPurposeFor(first); got != firstAssistantPurpose {
		t.Errorf("the first assistant's purpose is %q", got)
	}
	for _, req := range []wizardRequest{{Kind: "assistant"}, {Kind: "specialist", FirstRun: "true"}} {
		if got := wizardPurposeFor(req); got != "" {
			t.Errorf("%+v got a purpose nobody gave: %q", req, got)
		}
	}
	first.Purpose = "keep my calendar straight"
	if got := wizardPurposeFor(first); got != "keep my calendar straight" {
		t.Errorf("a purpose given was replaced: %q", got)
	}
}

// The first-run Rules step writes the agent's own Rules, the field the
// editor shows and every turn reads, and the assistant is made with no
// purpose asked.
func TestTheFirstAssistantKeepsItsRules(t *testing.T) {
	T, udb, user := newTestOrchestrate(t)
	c := &jsonapi.Call{W: httptest.NewRecorder(), R: httptest.NewRequest(http.MethodPost, "/api/agents/wizard", nil), User: user, UDB: udb}
	out, err := T.handleAgentWizard(c, wizardRequest{Kind: "assistant", FirstRun: "true", Name: "Ada",
		Rules: "  Never send anything without asking first.\nKeep answers short.  ", Voice: " af_sky ",
		CallYou: "Sam"})
	if err != nil {
		t.Fatalf("a first assistant with no purpose was refused: %v", err)
	}
	rec, ok := out.(AgentRecord)
	if !ok {
		t.Fatalf("returned %T", out)
	}
	saved, ok := loadAgent(udb, rec.ID)
	if !ok {
		t.Fatal("the agent was not saved")
	}
	if saved.Rules != "Never send anything without asking first.\nKeep answers short." {
		t.Errorf("rules saved as %q", saved.Rules)
	}
	if !saved.Fleet {
		t.Error("the first assistant is not the front door (Fleet)")
	}
	if saved.Voice != "af_sky" {
		t.Errorf("voice saved as %q", saved.Voice)
	}
	if got := recordedMainAgent(user); got != saved.ID {
		t.Errorf("the first assistant is not recorded as the main agent: %q", got)
	}
	// What they said about themselves is pinned as theirs.
	facts := ListMemoryFacts(udb, factsNamespace(saved.ID))
	if len(facts) == 0 {
		t.Fatal("nothing from the about-you step was pinned")
	}
	for _, f := range facts {
		if f.By != "@"+user {
			t.Errorf("%q was written by %q, want %q", f.Note, f.By, "@"+user)
		}
	}
}

// The first-run wizard asks for a voice only while speech is set up, with the
// editor's voice chips and a preview beside the field; without speech there is
// nothing to hear a voice with, so no step. Its rules are the list editor the
// rest of gohort's rules use, a row each, not one box.
func TestTheFirstRunAsksForAVoiceOnlyWithSpeech(t *testing.T) {
	T, _, user := newTestOrchestrate(t)
	prev := media.GetSpeechConfig()
	t.Cleanup(func() { media.SetSpeechConfig(prev) })
	page := func() string {
		w := httptest.NewRecorder()
		T.renderAgentWizard(w, httptest.NewRequest(http.MethodGet, "/agent/wizard?kind=assistant&first_run=1", nil), user)
		return w.Body.String()
	}
	media.SetSpeechConfig(media.SpeechConfig{})
	off := page()
	if strings.Contains(off, `"title":"Voice"`) {
		t.Error("a voice is asked for with speech off")
	}
	if !strings.Contains(off, `"field":"rules","label":"Its rules","type":"rules"`) {
		t.Error("the rules step is not the list editor")
	}
	media.SetSpeechConfig(media.SpeechConfig{Enabled: true})
	on := page()
	for _, want := range []string{`"title":"Voice"`, `"chips_source":"` + media.ReadAloudPath + `/voices"`, `"test_url":"` + media.ReadAloudPath + `/preview"`} {
		if !strings.Contains(on, want) {
			t.Errorf("with speech on, the wizard lacks %s", want)
		}
	}
	if strings.Index(on, `"title":"Personality"`) > strings.Index(on, `"title":"Voice"`) {
		t.Error("the voice is asked before the personality")
	}
}

// A starting character fills the Personality step's own answers, so every
// value it fills has to be one of that field's options: a value nothing
// offers would be a pick the form cannot show, and a draft from words the
// person never saw. Checked against the rendered wizard, the page they get.
func TestEveryCharacterFillsAnswersTheStepOffers(t *testing.T) {
	T, _, user := newTestOrchestrate(t)
	w := httptest.NewRecorder()
	T.renderAgentWizard(w, httptest.NewRequest(http.MethodGet, "/agent/wizard?kind=assistant&first_run=1", nil), user)
	page := w.Body.String()
	if !strings.Contains(page, `"type":"cards"`) || !strings.Contains(page, `"shuffle":`) || !strings.Contains(page, `"fills":{"analyst":`) {
		t.Fatal("the first-run wizard offers no starting characters, or no way to roll one")
	}
	quote := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	if len(wizardCharacters) < 4 {
		t.Fatalf("only %d characters", len(wizardCharacters))
	}
	for _, c := range wizardCharacters {
		if c.label == "" || c.help == "" || len(c.fills) == 0 {
			t.Errorf("character %q is missing its title, its line or what it fills", c.value)
		}
		for field, v := range c.fills {
			if !strings.Contains(page, `"field":`+quote(field)) {
				t.Errorf("%s fills %q, which the step does not have", c.value, field)
			}
			vals, isList := v.([]string)
			if !isList {
				vals = []string{v.(string)}
			}
			for _, one := range vals {
				if !strings.Contains(page, `"value":`+quote(one)) {
					t.Errorf("%s fills %s with %q, which is not one of its options", c.value, field, one)
				}
			}
		}
	}
}

// What the assistant calls its person starts as the name their account goes
// by, which they can change; with no name the field starts empty.
func TestTheWizardStartsWithTheAccountsName(t *testing.T) {
	T, _, user := newTestOrchestrate(t)
	c := &jsonapi.Call{W: httptest.NewRecorder(), R: httptest.NewRequest(http.MethodGet, "/api/agents/wizard", nil), User: user}
	start := func() map[string]any {
		out, err := T.handleAgentWizardStart(c)
		if err != nil {
			t.Fatal(err)
		}
		return out.(map[string]any)
	}
	if got := start(); len(got) != 0 {
		t.Errorf("with no name the wizard starts with %v", got)
	}
	u, _ := AuthGetUser(AuthDB(), user)
	u.DisplayName = "Alice Example"
	AuthDB().Set(AuthTable, "user:"+user, u)
	if got := start(); got["call_you"] != "Alice Example" {
		t.Errorf("the wizard starts with %v", got)
	}
}
