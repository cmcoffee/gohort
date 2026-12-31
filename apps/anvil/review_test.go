package anvil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/checkrun"
	"github.com/cmcoffee/gohort/core/decide"
	"github.com/cmcoffee/gohort/core/netgate"
)

// fakeReviewer stands in for the review's model: it records what it was
// shown and on which model, and answers with reply (or fails with err).
type fakeReviewer struct {
	mu     sync.Mutex
	reply  string
	err    error
	none   string
	asked  []string
	onLead []bool
}

func (f *fakeReviewer) install(t *testing.T) {
	prev := reviewModel
	reviewModel = func(lead bool) (decide.VerdictChat, string) {
		if f.none != "" {
			return nil, f.none
		}
		return func(ctx context.Context, msgs []Message, opts ...ChatOption) (*Response, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			var b strings.Builder
			for _, m := range msgs {
				b.WriteString(m.Content)
			}
			f.asked = append(f.asked, b.String())
			f.onLead = append(f.onLead, lead)
			if f.err != nil {
				return nil, f.err
			}
			return &Response{Content: f.reply}, nil
		}, ""
	}
	t.Cleanup(func() { reviewModel = prev })
}

func reviewStage(when string) checkrun.Stage {
	return checkrun.Stage{Name: "Rules", Kind: checkrun.KindReview, Rules: "No TODO comments.", When: when}
}

// At the end of a turn a review reads what the turn changed, from the edit
// journal, and a failing one sends the reply back naming the file and line.
// A change made before the turn began is not in it.
func TestAReviewReadsWhatTheTurnChangedAndSendsItBack(t *testing.T) {
	c, _ := checkCtx(t, Project{CheckCommand: "true", Checks: []checkrun.Stage{reviewStage(checkrun.AtTurn)}})
	f := &fakeReviewer{reply: `{"findings": "b.go:2: a TODO comment", "why": "the rule forbids them", "answer": "fail"}`}
	f.install(t)
	create, _ := toolNamed(t, c, "create_file")
	if _, err := create.Handler(context.Background(), map[string]any{"path": "a.go", "content": "package a\n// before the turn\n"}); err != nil {
		t.Fatal(err)
	}
	c.turnStart = time.Now().UTC()
	time.Sleep(5 * time.Millisecond)
	if _, err := create.Handler(context.Background(), map[string]any{"path": "b.go", "content": "package b\n// TODO later\n"}); err != nil {
		t.Fatal(err)
	}
	note := c.finishCheck("")
	if !strings.Contains(note, "b.go:2: a TODO comment") || !strings.Contains(note, "Rules") {
		t.Fatalf("the reply was not sent back with the finding: %q", note)
	}
	if len(f.asked) != 1 {
		t.Fatalf("asked %d times", len(f.asked))
	}
	asked := f.asked[0]
	if !strings.Contains(asked, "+// TODO later") || !strings.Contains(asked, "No TODO comments.") || !strings.Contains(asked, "since this turn began") {
		t.Errorf("the reviewer was not shown the turn's change and the rules: %s", asked)
	}
	if strings.Contains(asked, "before the turn") {
		t.Error("the reviewer was shown a change from before the turn")
	}
	if f.onLead[0] {
		t.Error("a review with no model named ran on the lead")
	}

	// A passing review lets the turn end.
	f.reply = `{"findings": "none", "why": "no TODO added", "answer": "pass"}`
	c.markEdited()
	if note := c.finishCheck(""); note != "" {
		t.Fatalf("a passing review sent the reply back: %q", note)
	}
}

// A review that cannot say is not reviewed at the end of a turn, which ends
// as it is, and red before a commit, which waits.
func TestAReviewThatCannotSayHoldsUpOnlyACommit(t *testing.T) {
	c, cards := checkCtx(t, Project{CheckCommand: "true", Checks: []checkrun.Stage{reviewStage(checkrun.AtTurn)}})
	f := &fakeReviewer{none: "no worker model is configured"}
	f.install(t)
	c.turnStart = time.Now().UTC()
	create, _ := toolNamed(t, c, "create_file")
	if _, err := create.Handler(context.Background(), map[string]any{"path": "b.go", "content": "package b\n"}); err != nil {
		t.Fatal(err)
	}
	if note := c.finishCheck(""); note != "" {
		t.Fatalf("a review that could not say sent the reply back: %q", note)
	}
	last := (*cards)[len(*cards)-1]
	if last.Text != checkrun.Unreviewed || !strings.Contains(last.Data["output"], "no worker model") {
		t.Errorf("the card does not say it was not reviewed, and why: %+v", last)
	}

	initRepo(t, c.base)
	commitAll(t, c.base, "first")
	os.WriteFile(filepath.Join(c.base, "b.go"), []byte("package b\n// changed\n"), 0o644)
	why := c.gate(context.Background(), checkrun.AtCommit, true)
	if !strings.Contains(why, "Could not review: no worker model") || !strings.Contains(why, "nothing was committed") {
		t.Fatalf("a commit went ahead on a review that could not say: %q", why)
	}

	// The reviewer gives no answer: the same.
	f.none, f.reply = "", `{"why": "unsure"}`
	if why := c.gate(context.Background(), checkrun.AtCommit, true); !strings.Contains(why, "gave no answer") {
		t.Fatalf("a review with no answer let the commit through: %q", why)
	}
}

// Before a commit a review reads the change since the last commit, new
// files included and ignored ones not; with nothing changed it passes
// without asking. A change too large to read is never passed.
func TestAReviewBeforeACommitReadsTheChangeSinceTheLastCommit(t *testing.T) {
	c, _ := checkCtx(t, Project{CheckCommand: "true", Checks: []checkrun.Stage{reviewStage("")}})
	f := &fakeReviewer{reply: `{"findings": "none", "why": "fine", "answer": "pass"}`}
	f.install(t)
	initRepo(t, c.base)
	os.WriteFile(filepath.Join(c.base, "a.go"), []byte("package a\n"), 0o644)
	os.WriteFile(filepath.Join(c.base, ".gitignore"), []byte("build/\n"), 0o644)
	commitAll(t, c.base, "first")

	if why := c.gate(context.Background(), checkrun.AtCommit, false); why != "" || len(f.asked) != 0 {
		t.Fatalf("nothing changed, yet: %q, asked %d", why, len(f.asked))
	}

	os.WriteFile(filepath.Join(c.base, "a.go"), []byte("package a\n\nvar x = 1\n"), 0o644)
	os.WriteFile(filepath.Join(c.base, "new.go"), []byte("package a\n// fresh\n"), 0o644)
	os.MkdirAll(filepath.Join(c.base, "build"), 0o755)
	os.WriteFile(filepath.Join(c.base, "build", "out.txt"), []byte("ignored output\n"), 0o644)
	if why := c.gate(context.Background(), checkrun.AtCommit, false); why != "" {
		t.Fatalf("a passing review held up the commit: %q", why)
	}
	asked := f.asked[len(f.asked)-1]
	for _, want := range []string{"+var x = 1", "+// fresh", "new.go", "since the last commit"} {
		if !strings.Contains(asked, want) {
			t.Errorf("the reviewer was not shown %q: %s", want, asked)
		}
	}
	if strings.Contains(asked, "ignored output") {
		t.Error("the reviewer was shown a file git ignores")
	}

	n := len(f.asked)
	os.WriteFile(filepath.Join(c.base, "big.txt"), []byte(strings.Repeat("line of text\n", reviewMaxDiff/10)), 0o644)
	if why := c.gate(context.Background(), checkrun.AtCommit, false); !strings.Contains(why, "too large to review") || len(f.asked) != n {
		t.Fatalf("a change too large to read: %q, asked %d more", why, len(f.asked)-n)
	}
}

// A review on the lead runs on the lead, never for a Private conversation,
// and never sends a secret-shaped line.
func TestALeadReviewKeepsToThePrivacyRules(t *testing.T) {
	c, _ := checkCtx(t, Project{CheckCommand: "true", Checks: []checkrun.Stage{{Name: "Rules", Kind: checkrun.KindReview, Rules: "r", Model: checkrun.ModelLead}}})
	f := &fakeReviewer{reply: `{"findings": "none", "why": "fine", "answer": "pass"}`}
	f.install(t)
	initRepo(t, c.base)
	os.WriteFile(filepath.Join(c.base, "conf.txt"), []byte("name = demo\nAuthorization: Bearer abcdefghijklmnopqrstuvwxyz0123456789\n"), 0o644)
	if why := c.gate(context.Background(), checkrun.AtCommit, false); why != "" {
		t.Fatalf("%q", why)
	}
	if len(f.onLead) != 1 || !f.onLead[0] {
		t.Fatalf("a lead review did not run on the lead: %v", f.onLead)
	}
	if strings.Contains(f.asked[0], "abcdefghijklmnopqrstuvwxyz0123456789") || !strings.Contains(f.asked[0], "name = demo") {
		t.Errorf("the lead was shown a secret-shaped line, or lost the rest: %s", f.asked[0])
	}

	private := netgateDenied()
	if why := c.gate(private, checkrun.AtCommit, false); !strings.Contains(why, "Private") || len(f.asked) != 1 {
		t.Fatalf("a Private conversation reached the lead: %q", why)
	}
}

// The editor offers a review, with its rules and reviewer shown only for one.
func TestTheChecksEditorOffersAReview(t *testing.T) {
	f := checksField(nil, false)
	var kinds []string
	shown := map[string]string{}
	for _, c := range f.Columns {
		if c.Field == "kind" {
			for _, o := range c.Options {
				kinds = append(kinds, o.Value)
			}
		}
		shown[c.Field] = c.ShowWhen
	}
	if strings.Join(kinds, ",") != "command,review" {
		t.Errorf("kinds without host commands: %v", kinds)
	}
	if shown["rules"] != "kind:review" || shown["model"] != "kind:review" || shown["command"] != "kind:command" {
		t.Errorf("what shows for which kind: %v", shown)
	}
}

// netgateDenied is a context in Private mode: no network for the turn.
func netgateDenied() context.Context {
	return netgate.WithNetworkConnector(context.Background(), netgate.NewNetworkConnector(true))
}

// A lead review is refused for a project in Private mode and for a person
// whose Anvil is set to Force Private: the rules a turn keeps to.
func TestALeadReviewIsRefusedWherePrivacyHoldsIt(t *testing.T) {
	_, serve := appProjectWorld(t)
	c, _ := checkCtx(t, Project{ID: "pv", CheckCommand: "true", Checks: []checkrun.Stage{{Name: "Rules", Kind: checkrun.KindReview, Rules: "r", Model: checkrun.ModelLead}}})
	c.user = "alice"
	f := &fakeReviewer{reply: `{"findings": "none", "why": "fine", "answer": "pass"}`}
	f.install(t)
	initRepo(t, c.base)
	os.WriteFile(filepath.Join(c.base, "a.txt"), []byte("a\n"), 0o644)

	AuthSetPrivateModeForAgent(AuthDB(), "alice", scopedAgentID(c.project), true)
	if why := c.gate(context.Background(), checkrun.AtCommit, false); !strings.Contains(why, "Private mode is on for this project") {
		t.Fatalf("a project in Private mode reached the lead: %q", why)
	}
	AuthSetPrivateModeForAgent(AuthDB(), "alice", scopedAgentID(c.project), false)

	if w := serve("alice", "POST", "/api/model", `{"force_private":true}`); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if why := c.gate(context.Background(), checkrun.AtCommit, false); !strings.Contains(why, "Force Private") {
		t.Fatalf("Anvil set to Force Private reached the lead: %q", why)
	}
	if len(f.asked) != 0 {
		t.Fatalf("the lead was asked %d times", len(f.asked))
	}

	// The check tool says the same: not reviewed, and why, rather than passed.
	c.project.Checks[0].When = checkrun.AtRequest
	tool, _ := toolNamed(t, c, "check")
	out, _ := tool.Handler(context.Background(), map[string]any{})
	if !strings.Contains(out, "could not review the change") || !strings.Contains(out, "not reviewed: Could not review: Anvil is set to Force Private") {
		t.Fatalf("the check tool: %q", out)
	}
}
