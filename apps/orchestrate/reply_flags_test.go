package orchestrate

import (
	"go/ast"
	"go/parser"
	"go/types"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/replyguard"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A flag is filed against the stored reply it names (newest match first, or
// one that starts the same way), with the message the person sent before it
// and the model that wrote it.
func TestAFlagFindsTheReplyItIsAbout(t *testing.T) {
	sess := ChatSession{Messages: []ChatMessage{
		{Role: "user", Content: "summarise the news"},
		{Role: "assistant", Content: "Here is the summary.", Usage: &ChatMessageUsage{Model: "old-model"}},
		{Role: "user", Content: "and again"},
		{Role: "assistant", Content: "Here is the summary.", Usage: &ChatMessageUsage{Model: "gemini-2.5-flash"}},
		{Role: "user", Content: "one more thing"},
		{Role: "assistant", Content: "A long answer that the bubble shows with a trailing space"},
	}}
	i, asked, ok := findFlaggedReply(sess, "  Here is the summary. ")
	if !ok || i != 3 || asked != "and again" || sess.Messages[i].Usage.Model != "gemini-2.5-flash" {
		t.Errorf("the newest matching reply, with what came before it: %d %q %v", i, asked, ok)
	}
	if _, asked, ok := findFlaggedReply(sess, "A long answer that the bubble shows with a trailing space, then edited"); ok {
		t.Errorf("a longer text is not a match: %q", asked)
	}
	if _, _, ok := findFlaggedReply(sess, "never said"); ok {
		t.Error("a reply that is not in the session is not matched")
	}
}

// The early-answer check is a reply guard too: shadow counts it and holds
// nothing back.
func TestTheEarlyAnswerCheckIsAReplyGuard(t *testing.T) {
	if !replyguard.Known(earlyAnswerGuard) {
		t.Fatal("early-answer is not registered")
	}
	if !earlyAnswerActs("worker", "any-model", "text") {
		t.Error("on by default")
	}
}

// A reply carries one mark: the other thumb replaces it (and drops the old
// flag from the queue), taking it back removes it, and a reloaded thread
// shows the mark only on the reply it was made on.
func TestAReplyCarriesOneMarkThatCanBeTakenBack(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	msgs := func() []ChatMessage {
		return []ChatMessage{
			{Role: "user", Content: "hi"},
			{Role: "assistant", Content: "Hello there."},
			{Role: "user", Content: "more"},
			{Role: "assistant", Content: "Here is more."},
		}
	}
	up := replyFlag{ID: "f1", User: "u", AgentID: "a", SessionID: "s", Verdict: flagUp, Reply: "Hello there."}
	db.Set(replyFlagTable, up.ID, up)
	refFlag(db, up, 1)
	m := msgs()
	markFlaggedReplies(db, "u", "a", "s", m)
	if m[1].Flag != flagUp || m[1].FlagID != "f1" || m[3].Flag != "" {
		t.Fatalf("the thumbs-up shows on its reply only: %+v", m)
	}
	down := replyFlag{ID: "f2", User: "u", AgentID: "a", SessionID: "s", Verdict: flagDown, Reply: "Hello there."}
	db.Set(replyFlagTable, down.ID, down)
	refFlag(db, down, 1)
	m = msgs()
	markFlaggedReplies(db, "u", "a", "s", m)
	var gone replyFlag
	if m[1].Flag != flagDown || m[1].FlagID != "f2" || db.Get(replyFlagTable, "f1", &gone) {
		t.Errorf("the other thumb replaces the first, which leaves the queue: %+v", m[1])
	}
	unflag(db, down)
	m = msgs()
	markFlaggedReplies(db, "u", "a", "s", m)
	if m[1].Flag != "" || db.Get(replyFlagTable, "f2", &gone) {
		t.Errorf("taken back, the mark and the flag are gone: %+v", m[1])
	}
	// A retry that put a different reply at that position does not inherit it.
	refFlag(db, up, 1)
	m = msgs()
	m[1].Content = "A different reply."
	markFlaggedReplies(db, "u", "a", "s", m)
	if m[1].Flag != "" {
		t.Error("a mark is not shown on a reply it was not made on")
	}
	m = msgs()
	markFlaggedReplies(db, "someone-else", "a", "s", m)
	if m[1].Flag != "" {
		t.Error("another person does not see this person's mark")
	}
}

// Configure > Security opens the Security button's view, and never the
// standalone page.
func TestConfigureSecurityIsAShortcutToTheView(t *testing.T) {
	raw, err := os.ReadFile("assets/web_assets.html")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	i := strings.Index(src, "uiRegisterClientAction('orchestrate_secure_agent'")
	if i < 0 {
		t.Fatal("the orchestrate_secure_agent action is gone")
	}
	end := strings.Index(src[i:], "});")
	action := src[i : i+end]
	if !strings.Contains(action, "uiOpenNavItem('Security')") {
		t.Error("it opens the Security view")
	}
	if strings.Contains(action, "location.href") || strings.Contains(action, "/access") {
		t.Error("it must never go to the standalone page")
	}
}

// Agent > Share opens the Security view on its Share tab, never a page.
func TestAgentShareOpensTheShareTab(t *testing.T) {
	raw, err := os.ReadFile("assets/web_assets.html")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	i := strings.Index(src, "uiRegisterClientAction('orchestrate_share_agent'")
	if i < 0 {
		t.Fatal("the orchestrate_share_agent action is missing")
	}
	action := src[i : i+strings.Index(src[i:], "});")]
	if !strings.Contains(action, "uiOpenNavItem('Security', {tab: 'Share'})") || strings.Contains(action, "location.href") {
		t.Errorf("it opens the Share tab in the view, never a page: %s", action)
	}
}

// A guard row warns once most of its recent judged corrections look like
// misfires, and not on a single one.
func TestAGuardRowWarnsWhenItMostlyMisfires(t *testing.T) {
	if guardMisfireWarning(1, 1) != "" {
		t.Error("one misfire is not a pattern")
	}
	if guardMisfireWarning(2, 6) != "" {
		t.Error("two of six is not most")
	}
	if w := guardMisfireWarning(3, 4); !strings.Contains(w, "3 of its last 4") || !strings.Contains(w, "Shadow") {
		t.Errorf("warning = %q", w)
	}
}

// The record suggests an on-trip change and never makes one: Ask when most
// recent corrections look like misfires, Correct when an asked agent never
// backs a dispute, and a second look when its replies keep standing.
func TestTheGuardRowSuggestsAnOnTripChange(t *testing.T) {
	for _, c := range []struct {
		name                                      string
		trip                                      string
		judged, misfired, agreed, stood, unbacked int
		want                                      string
	}{
		{"quiet", replyguard.TripCorrect, 4, 1, 0, 0, 0, ""},
		{"misfiring", replyguard.TripCorrect, 5, 3, 0, 0, 0, "Consider Ask"},
		{"misfiring, unset", "", 6, 3, 0, 0, 0, "Consider Ask"},
		{"too few to say", replyguard.TripCorrect, 2, 2, 0, 0, 0, ""},
		{"misfires, but the fewer part", replyguard.TripCorrect, 8, 3, 0, 0, 0, ""},
		{"always agrees", replyguard.TripAsk, 0, 0, 7, 0, 1, "Consider Correct"},
		{"agrees, early", replyguard.TripAsk, 0, 0, 5, 0, 0, ""},
		{"keeps standing", replyguard.TripAsk, 0, 0, 1, 3, 0, "switch back to Correct"},
		{"one stood", replyguard.TripAsk, 0, 0, 6, 1, 1, ""},
	} {
		got := guardTripSuggestion(c.trip, c.judged, c.misfired, c.agreed, c.stood, c.unbacked)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// The on-trip switch sets one scope, refuses a guard that cannot ask, and a
// tier set back to what All tiers says follows it again.
func TestTheOnTripSwitchSetsOneScope(t *testing.T) {
	replyguard.SetStore(&DBase{Store: kvlite.MemStore()})
	defer replyguard.SetStore(nil)
	app := &OrchestrateApp{}
	post := func(id, trip string) error {
		r := httptest.NewRequest(http.MethodPost, "/x?id="+url.QueryEscape(id), nil)
		_, err := app.handleReplyGuardTrip(&jsonapi.Call{W: httptest.NewRecorder(), R: r}, map[string]string{"_on_trip": trip})
		return err
	}
	if err := post("unkept-claim|worker", replyguard.TripAsk); err != nil {
		t.Fatal(err)
	}
	if replyguard.Resolve("unkept-claim", "worker").OnTrip != replyguard.TripAsk || replyguard.Resolve("unkept-claim", "lead").OnTrip != replyguard.TripCorrect {
		t.Error("Ask on the worker must stay on the worker")
	}
	if err := post("unfinished-reply|*", replyguard.TripAsk); err == nil {
		t.Error("a guard that cannot ask took Ask")
	}
	if err := post("unkept-claim|worker", replyguard.TripCorrect); err != nil {
		t.Fatal(err)
	}
	if _, own := replyguard.SettingFor("unkept-claim", "worker"); own {
		t.Error("a tier set back to what All tiers says should follow it, not keep its own")
	}
}

// A change to what a reply check does goes in the activity log under who
// made it, by the check's name: its mode, what it does once it trips, its
// settings, and a drafted check going into use, out of it, or away.
func TestAReplyCheckChangeIsInTheActivityLog(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prevAuth })
	replyguard.SetStore(&DBase{Store: kvlite.MemStore()})
	defer replyguard.SetStore(nil)
	app := &OrchestrateApp{}
	call := func(target string) *jsonapi.Call {
		return &jsonapi.Call{W: httptest.NewRecorder(), R: httptest.NewRequest(http.MethodPost, target, nil), User: "root"}
	}
	g, ok := replyguard.Lookup("unkept-claim")
	if !ok {
		t.Fatal("the unkept-claim check is not registered")
	}
	id := url.QueryEscape("unkept-claim|worker")
	if _, err := app.handleReplyGuardMode(call("/x?id="+id), map[string]string{"_mode": "shadow"}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.handleReplyGuardTrip(call("/x?id="+id), map[string]string{"_on_trip": replyguard.TripAsk}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.handleReplyGuardSetting(call("/x?id="+id), struct {
		Note    string `json:"note"`
		Retries int    `json:"retries"`
		Checks  string `json:"checks"`
	}{Retries: 2}); err != nil {
		t.Fatal(err)
	}
	a := replyguard.Authored{ID: "authored-log", Name: "Stops on a colon", Status: replyguard.StatusDraft, Correction: "x",
		Checks: []replyguard.Check{{Kind: "last_line_ends_with", Params: map[string]string{"endings": ":"}}}}
	replyguard.SaveAuthored(a)
	for _, action := range []string{"enable", "disable", "delete"} {
		if _, err := app.handleAuthoredGuard(call("/x?id="+a.ID+"&action="+action), nil); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
	}

	var got []string
	for _, e := range activity.List(db, activity.Filter{Kind: activity.Settings}) {
		if e.User != "root" {
			t.Errorf("a reply check change should name who made it: %+v", e)
		}
		got = append(got, e.Detail)
	}
	all := strings.Join(got, "\n")
	for _, want := range []string{
		`reply check "` + g.Name + `" on the worker tier: set to shadow`,
		`reply check "` + g.Name + `" on the worker tier: once it trips, ask first`,
		`reply check "` + g.Name + `" on the worker tier: settings edited: 2 retries`,
		`drafted reply check "Stops on a colon" put to use`,
		`drafted reply check "Stops on a colon" taken out of use`,
		`drafted reply check "Stops on a colon" deleted`,
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
}

// A misfire on a built-in guard is offered as a known reply for its case
// list: valid Go of the case's shape, Trips false, the reply as caught. A
// correction that worked is not offered.
func TestAMisfireIsOfferedAsAKnownReply(t *testing.T) {
	replyguard.SetStore(&DBase{Store: kvlite.MemStore()})
	defer replyguard.SetStore(nil)
	caught := "Tonight's weather work was mostly fetch_url, not \"inference\"."
	sid := replyguard.RecordSample("tool-mention", "worker", "model-a", caught, true)
	replyguard.Outcome("tool-mention", "model-a", sid, "Nothing new ran for that one.", false)
	good := replyguard.RecordSample("tool-mention", "worker", "model-a", "Let me fetch_url the report.", true)
	replyguard.Outcome("tool-mention", "model-a", good, "Here it is.", true)

	out, err := (&OrchestrateApp{}).handleReplyGuards(&jsonapi.Call{W: httptest.NewRecorder(), R: httptest.NewRequest(http.MethodGet, "/x", nil)})
	if err != nil {
		t.Fatal(err)
	}
	var row replyGuardRow
	for _, r := range out.(map[string]any)["records"].([]replyGuardRow) {
		if r.Key == "tool-mention|"+replyguard.AllTiers {
			row = r
		}
	}
	if row.Cases == "" {
		t.Fatal("the misfire was not offered as a case")
	}
	if strings.Contains(row.Cases, "Let me fetch_url") {
		t.Error("a correction that worked was offered as a reply to leave alone")
	}
	var lits []string
	for _, l := range strings.Split(row.Cases, "\n") {
		if !strings.HasPrefix(l, "//") {
			lits = append(lits, l)
		}
	}
	expr, err := parser.ParseExpr("[]struct{Title string; Trips bool; Reply string}{" + strings.Join(lits, "\n") + "}")
	if err != nil {
		t.Fatalf("not Go of the case's shape: %v\n%s", err, row.Cases)
	}
	lit := expr.(*ast.CompositeLit).Elts[0].(*ast.CompositeLit)
	fields := map[string]string{}
	for _, e := range lit.Elts {
		kv := e.(*ast.KeyValueExpr)
		fields[kv.Key.(*ast.Ident).Name] = types.ExprString(kv.Value)
	}
	if reply, _ := strconv.Unquote(fields["Reply"]); reply != caught || fields["Trips"] != "false" {
		t.Errorf("case = %v", fields)
	}
}

// After a tier changes model, a guard's row compares its firings per 100 runs
// on the two, once each has 20 runs; it suggests Shadow when most recent
// corrections on the new model misfired, and for a judge (a call per check)
// that has gone quiet. Never with too few runs, and never Shadow for a guard
// not on.
func TestAGuardRowComparesATiersModels(t *testing.T) {
	tally := func(model string, runs, fired int) replyguard.TurnTally {
		return replyguard.TurnTally{Tier: "worker", Model: model, Turns: runs, Fired: map[string]int{"g": fired}}
	}
	plain := replyguard.Guard{ID: "g"}
	judge := replyguard.Guard{ID: "g", Judge: true}
	for _, c := range []struct {
		name            string
		g               replyguard.Guard
		mode            replyguard.Mode
		old, cur        replyguard.TurnTally
		judged, misfire int
		want            []string
		none            bool
	}{
		{name: "too few on the new model", g: plain, mode: replyguard.On, old: tally("a", 200, 4), cur: tally("b", 19, 6), none: true},
		{name: "too few on the old model", g: plain, mode: replyguard.On, old: tally("a", 10, 4), cur: tally("b", 100, 6), none: true},
		{name: "rates", g: plain, mode: replyguard.On, old: tally("a", 200, 4), cur: tally("b", 100, 14),
			want: []string{"On b it fires 14.0 per 100 runs; 2.0 per 100 on a."}},
		{name: "misfiring on the new model", g: plain, mode: replyguard.On, old: tally("a", 200, 4), cur: tally("b", 100, 14), judged: 7, misfire: 5,
			want: []string{"5 of its last 7 corrections on b misfired: consider Shadow on the worker."}},
		{name: "misfiring, already shadowed", g: plain, mode: replyguard.Shadow, old: tally("a", 200, 4), cur: tally("b", 100, 14), judged: 7, misfire: 5,
			want: []string{"5 of its last 7 corrections on b misfired."}},
		{name: "half is not most", g: plain, mode: replyguard.On, old: tally("a", 200, 4), cur: tally("b", 100, 14), judged: 6, misfire: 3,
			want: []string{"per 100 on a."}},
		{name: "two misfires are not a pattern", g: plain, mode: replyguard.On, old: tally("a", 200, 4), cur: tally("b", 100, 14), judged: 2, misfire: 2,
			want: []string{"per 100 on a."}},
		{name: "a judge gone quiet", g: judge, mode: replyguard.On, old: tally("a", 200, 4), cur: tally("b", 300, 0),
			want: []string{"Has not fired in 300 runs on b (2.0 per 100 on a).", "consider Shadow on the worker"}},
		{name: "a plain guard gone quiet", g: plain, mode: replyguard.On, old: tally("a", 200, 4), cur: tally("b", 300, 0),
			want: []string{"Has not fired in 300 runs on b"}},
		{name: "quiet, not for long", g: judge, mode: replyguard.On, old: tally("a", 200, 4), cur: tally("b", 299, 0), none: true},
		{name: "quiet on both", g: judge, mode: replyguard.On, old: tally("a", 200, 0), cur: tally("b", 400, 0), none: true},
	} {
		got := guardModelChangeNote(c.g, "worker", c.mode, c.old, c.cur, c.judged, c.misfire)
		if c.none {
			if got != "" {
				t.Errorf("%s: %q, want nothing", c.name, got)
			}
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q, want it to say %q", c.name, got, w)
			}
		}
		if strings.Contains(got, "misfired") != (c.judged >= 3 && c.misfire*2 > c.judged) {
			t.Errorf("%s: misfire part wrong: %q", c.name, got)
		}
		if strings.Contains(got, "consider Shadow") && c.mode != replyguard.On {
			t.Errorf("%s: Shadow suggested for a guard not on: %q", c.name, got)
		}
		if !c.g.Judge && strings.Contains(got, "Has not fired") && strings.Contains(got, "Shadow") {
			t.Errorf("%s: a quiet guard that costs nothing was offered Shadow: %q", c.name, got)
		}
	}
}

// The console shows the comparison on the tier's row, from the runs counted.
func TestTheConsoleShowsATiersModelChange(t *testing.T) {
	replyguard.SetStore(&DBase{Store: kvlite.MemStore()})
	defer replyguard.SetStore(nil)
	for i := 0; i < 40; i++ {
		replyguard.CountTurn(replyguard.Worker, "model-a")
	}
	replyguard.RecordSample("tool-mention", replyguard.Worker, "model-a", "x", true)
	for i := 0; i < 20; i++ {
		replyguard.CountTurn(replyguard.Worker, "model-b")
	}
	for i := 0; i < 3; i++ {
		replyguard.RecordSample("tool-mention", replyguard.Worker, "model-b", "x", true)
	}
	// Misfires on the old model are the old model's: the new one's note does
	// not count them.
	for i := 0; i < 3; i++ {
		sid := replyguard.RecordSample("tool-mention", replyguard.Worker, "model-a", "same reply", true)
		replyguard.Outcome("tool-mention", "model-a", sid, "same reply", false)
	}
	out, err := (&OrchestrateApp{}).handleReplyGuards(&jsonapi.Call{W: httptest.NewRecorder(), R: httptest.NewRequest(http.MethodGet, "/x", nil)})
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]replyGuardRow{}
	for _, r := range out.(map[string]any)["records"].([]replyGuardRow) {
		rows[r.Key] = r
	}
	if got := rows["tool-mention|worker"].Change; !strings.Contains(got, "On model-b it fires 15.0 per 100 runs; 10.0 per 100 on model-a.") || strings.Contains(got, "misfired") {
		t.Errorf("worker row: %q", got)
	}
	if rows["tool-mention|lead"].Change != "" || rows["tool-mention|"+replyguard.AllTiers].Change != "" {
		t.Error("only the tier that changed model compares")
	}
}

// A guard an app registers is accounted for as core's are: core's own are
// proved by known replies in core (agent_loop_replyguards_cases_test.go),
// which cannot see a guard registered here, so this says what each of these
// decides from.
func TestAppReplyGuardsSayWhatTheyDecideFrom(t *testing.T) {
	notByWording := map[string]string{
		earlyAnswerGuard: "decided by the length of text written beside a tool call",
	}
	core, err := os.ReadFile("../../core/agent_loop_replyguards.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range replyguard.Guards() {
		if g.Authored || strings.Contains(string(core), `"`+g.ID+`"`) {
			continue
		}
		if _, ok := notByWording[g.ID]; !ok {
			t.Errorf("%s is registered outside core with no known replies and no reason: add it here with what it decides from, or give it cases", g.ID)
		}
	}
}
