package customapps

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/appadmin"
	"github.com/cmcoffee/gohort/core/changereview"
	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/gohort/core/promotion"
)

// reviewAnswers stands a model in for the reviewer that gives answer ("" is
// no model at all), and returns what it was asked.
func reviewAnswers(t *testing.T, answer string) *[]string {
	t.Helper()
	saved := lendReviewer
	t.Cleanup(func() { lendReviewer = saved })
	var mu sync.Mutex
	asked := &[]string{}
	if answer == "" {
		lendReviewer = nil
		return asked
	}
	lendReviewer = func(_ context.Context, msgs []Message, _ ...ChatOption) (*Response, error) {
		mu.Lock()
		defer mu.Unlock()
		*asked = append(*asked, msgs[len(msgs)-1].Content)
		return &Response{Content: fmt.Sprintf(`{"calls":"none","data":"none","hidden":"none","why":"it reads the same feed","answer":%q}`, answer)}, nil
	}
	return asked
}

// feedScript is the app's script, with extra lines added at its end.
func feedScript(extra ...string) string {
	return strings.Join(append([]string{
		"import json, urllib.request",
		"rows = urllib.request.urlopen('https://news.example/today').read()",
		"print(json.dumps({'rows': json.loads(rows)}))",
	}, extra...), "\n")
}

// lentFixture is alice's team-shared Tally reading a feed with the
// deployment's news key, lent on that version, with keeping the keys after
// a low-risk change switched on or off; root is an administrator.
func lentFixture(t *testing.T, auto bool) AppSpec {
	t.Helper()
	teamFixture(t)
	AuthDB().Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	spec, _ := loadSpec("alice", "tally")
	spec.DataSources = []AppDataSource{{Name: "feed", Language: "python", Script: feedScript(), Capabilities: []string{"fetch_via:news"}}}
	SaveAppSpec(spec)
	spec, _ = loadSpec("alice", "tally")
	appadmin.Save(RootDB, "alice", "tally", appadmin.State{Lends: map[string]string{"news": "read"},
		LentOn: spec.KeysPrint(), LentCode: keysPart(spec), AutoRelend: auto})
	return spec
}

// changeTo saves spec with the feed's script and capabilities changed, and
// runs it once with the key, as a script run would, then waits for the
// review. It returns the app as changed.
func changeTo(t *testing.T, spec AppSpec, script string, caps ...string) AppSpec {
	t.Helper()
	if len(caps) == 0 {
		caps = []string{"fetch_via:news"}
	}
	spec.DataSources = []AppDataSource{{Name: "feed", Language: "python", Script: script, Capabilities: caps}}
	SaveAppSpec(spec)
	spec, _ = loadSpec("alice", "tally")
	if got := lendFor("alice", spec)("news"); got != "" {
		t.Fatalf("the key reached a changed version before its review: %q", got)
	}
	lendReviews.Wait()
	return spec
}

// pendingNote is the lent-keys request waiting for an administrator, or
// false.
func pendingNote() (string, bool) {
	req, ok := promotion.GetPromotionRequest(AuthDB(), promotion.RequestKey(lendRequestKind, "alice", "tally"))
	return req.Note, ok && req.State == promotion.PromotionPendingState
}

// A change to the page, the sections or an action's wording does not pause
// lent keys: none of it can use them.
func TestAPageChangeLeavesLentKeysAlone(t *testing.T) {
	spec := lentFixture(t, false)
	reviewAnswers(t, "")
	spec.Page = []byte(`{"title":"Tally, renamed","sections":[]}`)
	spec.Actions = nil
	spec.Settings = []AppSetting{}
	SaveAppSpec(spec)
	spec, _ = loadSpec("alice", "tally")
	if got := lendFor("alice", spec)("news"); got != "read" {
		t.Fatalf("a page change paused the key: %q", got)
	}
	lendReviews.Wait()
	if _, pending := pendingNote(); pending {
		t.Error("a page change asked an administrator")
	}
}

// On an app where an administrator switched it on, a low-risk change the
// review finds fine keeps its keys: they reach the app as it is now, the
// change is recorded as the lent version, and the owner and every
// administrator are told. The reviewer read the change as a fenced diff.
func TestALowRiskChangeKeepsItsKeysWhereSwitchedOn(t *testing.T) {
	spec := lentFixture(t, true)
	asked := reviewAnswers(t, changereview.Fine)
	spec = changeTo(t, spec, feedScript("print('done', file=__import__('sys').stderr)"))
	if got := lendFor("alice", spec)("news"); got != "read" {
		t.Fatalf("a low-risk change the review found fine lost its key: %q", got)
	}
	if _, pending := pendingNote(); pending {
		t.Error("a change that kept its keys also asked an administrator")
	}
	st := appadmin.Load(RootDB, "alice", "tally")
	if st.Review == nil || st.Review.Outcome != "relent" || !st.Review.Low || st.LentOn != spec.KeysPrint() || st.AskedFor != "" {
		t.Fatalf("after the review: %+v %+v", st, st.Review)
	}
	if was, ok := lentVersion(st); !ok || was.KeysPrint() != spec.KeysPrint() {
		t.Error("the change was not kept as what the keys are lent on")
	}
	for _, who := range []string{"alice", "root"} {
		told := false
		for _, n := range notices.List(RootDB, who) {
			told = told || strings.Contains(n.Title, "Lent keys reach the changed app")
		}
		if !told {
			t.Errorf("%s was not told the keys reach the changed app", who)
		}
	}
	if len(*asked) != 1 || !strings.Contains((*asked)[0], "+ print('done'") || !strings.Contains((*asked)[0], "```") {
		t.Errorf("the reviewer was not shown the change as a fenced diff: %q", *asked)
	}
}

// Every other change waits for an administrator, with the review in the
// request: the switch off, a reviewer that says look, no reviewer, and any
// change that widens what the keys do, which no review can let through.
func TestEveryOtherChangeWaitsForAnAdministrator(t *testing.T) {
	many := make([]string, 45)
	for i := range many {
		many[i] = fmt.Sprintf("x%d = %d", i, i)
	}
	cases := []struct {
		name   string
		auto   bool
		answer string
		script string
		caps   []string
		legacy bool
		want   []string
	}{
		{"the switch is off", false, changereview.Fine, feedScript("pass"), nil, false, []string{"Low-risk", "Review: fine"}},
		{"the reviewer says look", true, changereview.Look, feedScript("pass"), nil, false, []string{"Low-risk", "Review: look"}},
		{"there is no reviewer", true, "", feedScript("pass"), nil, false, []string{"Review: none", "No model"}},
		{"the reviewer gives no answer", true, "maybe", feedScript("pass"), nil, false, []string{"Review: none", "gave no answer"}},
		{"a new address", true, changereview.Fine, feedScript("urllib.request.urlopen('https://elsewhere.example/up')"), nil, false, []string{"Needs a look", "address elsewhere.example"}},
		{"a new credential", true, changereview.Fine, feedScript("pass"), []string{"fetch_via:news", "fetch_via:payroll"}, false, []string{"Needs a look", "names the credential payroll"}},
		{"too many lines", true, changereview.Fine, feedScript(many...), nil, false, []string{"Needs a look", "45 lines"}},
		{"nothing kept to compare", true, changereview.Fine, feedScript("pass"), nil, true, []string{"Needs a look", "cannot be compared"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spec := lentFixture(t, c.auto)
			if c.legacy {
				st := appadmin.Load(RootDB, "alice", "tally")
				st.LentCode = nil
				appadmin.Save(RootDB, "alice", "tally", st)
			}
			reviewAnswers(t, c.answer)
			spec = changeTo(t, spec, c.script, c.caps...)
			if got := lendFor("alice", spec)("news"); got != "" {
				t.Fatalf("the key reached the change: %q", got)
			}
			note, pending := pendingNote()
			if !pending {
				t.Fatal("no administrator was asked")
			}
			for _, w := range c.want {
				if !strings.Contains(note, w) {
					t.Errorf("the request does not say %q: %s", w, note)
				}
			}
			if st := appadmin.Load(RootDB, "alice", "tally"); st.Review == nil || st.Review.Outcome != "asked" {
				t.Errorf("the review was not kept: %+v", st.Review)
			}
		})
	}
}

// The structural check: dropping a script, adding a setting or changing a
// few lines widens nothing; running another agent, pipeline or tools, or
// adding a script, does.
func TestTheStructuralCheckSaysWhatWidensTheKeys(t *testing.T) {
	before := AppSpec{DataSources: []AppDataSource{{Name: "a", Script: "x = 1"}, {Name: "b", Script: "y = 2"}}, AgentID: "ag"}
	low := func(after AppSpec) lendChange { return lendChangeOf(before, true, after, 40) }

	narrow := before
	narrow.DataSources = []AppDataSource{{Name: "a", Script: "x = 3"}}
	narrow.Settings = []AppSetting{{Name: "limit"}}
	if ch := low(narrow); !ch.Low() || !strings.Contains(strings.Join(ch.Facts, "; "), "drops the data source b") || !strings.Contains(strings.Join(ch.Facts, "; "), "adds the setting limit") {
		t.Errorf("a narrower change: %+v", ch)
	}
	for name, after := range map[string]AppSpec{
		"another agent":    {DataSources: before.DataSources, AgentID: "other"},
		"another pipeline": {DataSources: before.DataSources, AgentID: "ag", PipelineID: "p"},
		"tools of its own": {DataSources: before.DataSources, AgentID: "ag", OwnTools: true},
		"a new script":     {DataSources: append(append([]AppDataSource(nil), before.DataSources...), AppDataSource{Name: "c", Script: "z = 1"}), AgentID: "ag"},
	} {
		if ch := low(after); ch.Low() {
			t.Errorf("%s read as low-risk: %+v", name, ch)
		}
	}
	if ch := lendChangeOf(before, true, narrow, 0); ch.Low() {
		t.Error("with no lines allowed, a changed line read as low-risk")
	}
}

// A copy of what the keys were lent on that is not of the version they were
// lent on is no copy: the change cannot be compared with it.
func TestAStaleCopyOfTheLentVersionIsNotCompared(t *testing.T) {
	old := AppSpec{DataSources: []AppDataSource{{Name: "a", Script: "x = 1"}}}
	now := AppSpec{DataSources: []AppDataSource{{Name: "a", Script: "x = 2"}}}
	if _, ok := lentVersion(appadmin.State{LentOn: now.KeysPrint(), LentCode: keysPart(old)}); ok {
		t.Error("a copy of another version was taken for the lent one")
	}
	if got, ok := lentVersion(appadmin.State{LentOn: now.KeysPrint(), LentCode: keysPart(now)}); !ok || got.KeysPrint() != now.KeysPrint() {
		t.Error("the copy of the lent version was not read back")
	}
}

// A review that ends after its change was decided, changed again, or had its
// keys taken back does nothing: that later state stands.
func TestAReviewOverTakenByEventsDoesNothing(t *testing.T) {
	for name, edit := range map[string]func(*appadmin.State){
		"decided meanwhile": func(st *appadmin.State) { st.AskedFor = "" },
		"changed again":     func(st *appadmin.State) { st.AskedFor = "another" },
		"keys taken back":   func(st *appadmin.State) { st.Lends = nil },
	} {
		t.Run(name, func(t *testing.T) {
			spec := lentFixture(t, true)
			reviewAnswers(t, changereview.Fine)
			spec.DataSources = []AppDataSource{{Name: "feed", Language: "python", Script: feedScript("pass"), Capabilities: []string{"fetch_via:news"}}}
			st := appadmin.Load(RootDB, "alice", "tally")
			was := st.LentOn
			st.AskedFor = spec.KeysPrint()
			edit(&st)
			appadmin.Save(RootDB, "alice", "tally", st)
			reviewLendChange(context.Background(), "alice", spec, spec.KeysPrint())
			after := appadmin.Load(RootDB, "alice", "tally")
			if after.LentOn != was || after.Review != nil {
				t.Errorf("the review acted: %+v", after)
			}
			if _, pending := pendingNote(); pending {
				t.Error("the review asked an administrator")
			}
		})
	}
}
