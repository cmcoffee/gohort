package admin

// A request to publish or update a catalog tool is reviewed as it lands: the
// structural check decides whether it is low-risk, the reviewer can only send
// it to an administrator, and only a low-risk update the reviewer finds fine,
// on a tool switched to allow it, is approved without one.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/changereview"
	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/gohort/core/promotion"
	"github.com/cmcoffee/snugforge/kvlite"
)

// toolReviewAnswers makes the reviewer answer answer ("" is no reviewer), and
// is what it was asked.
func toolReviewAnswers(t *testing.T, answer string) *[]string {
	t.Helper()
	saved := toolReviewer
	t.Cleanup(func() { toolReviewer = saved })
	var mu sync.Mutex
	asked := &[]string{}
	if answer == "" {
		toolReviewer = nil
		return asked
	}
	toolReviewer = func(_ context.Context, msgs []Message, _ ...ChatOption) (*Response, error) {
		mu.Lock()
		defer mu.Unlock()
		*asked = append(*asked, msgs[len(msgs)-1].Content)
		return &Response{Content: fmt.Sprintf(`{"calls":"none","data":"none","hidden":"none","why":"the same lookup","answer":%q}`, answer)}, nil
	}
	return asked
}

// lookupTool is alice's catalog tool as published.
func lookupTool() TempTool {
	return TempTool{Name: "lookup", Description: "Look a word up.", Mode: "api", Credential: "dict", Method: "GET",
		Template: "https://dict.example/v1/{word}", ResponsePipe: "jq .defs",
		Actions: []TempToolAction{{Name: "define", Method: "GET", URLTemplate: "https://dict.example/v1/def/{word}", Reads: true}}}
}

// toolReviewFixture publishes alice's lookup tool, with the switch set to
// auto, and makes root an administrator. Requests land as they do live.
func toolReviewFixture(t *testing.T, auto bool) {
	t.Helper()
	db := &DBase{Store: kvlite.MemStore()}
	savedRoot, savedAuth, savedReq := RootDB, AuthDB, promotion.OnRequested
	RootDB, AuthDB = db, func() Database { return db }
	promotion.OnRequested = tellAdminsRequested
	t.Cleanup(func() { RootDB, AuthDB, promotion.OnRequested = savedRoot, savedAuth, savedReq })
	db.Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	if err := AdminPersistTempTool(db, "alice", lookupTool()); err != nil {
		t.Fatal(err)
	}
	if err := SetPersistentTempToolShared(db, "alice", "lookup", true); err != nil {
		t.Fatal(err)
	}
	for _, rel := range ToolReleases(db) {
		if rel.Name == "lookup" {
			setToolAutoApprove(rel.ID, auto)
			return
		}
	}
	t.Fatal("the tool was not published")
}

// askFor saves alice's tool as next and asks for it to be the next version,
// then waits for the review.
func askFor(t *testing.T, next TempTool) {
	t.Helper()
	if err := AdminReconfigureTempTool(RootDB, "alice", next); err != nil {
		t.Fatal(err)
	}
	if err := CreatePromotionRequest(AuthDB(), "alice", "tool", "lookup", ""); err != nil {
		t.Fatal(err)
	}
	toolReviews.Wait()
}

// lookupVersion is the published version of lookup.
func lookupVersion() int {
	for _, rel := range ToolReleases(RootDB) {
		if rel.Name == "lookup" {
			return rel.Version
		}
	}
	return 0
}

// lookupReview is the review shown beside the request, and whether the
// request still waits.
func lookupReview() (string, bool) {
	key := PromotionRequestKey("tool", "alice", "lookup")
	req, ok := GetPromotionRequest(AuthDB(), key)
	releases := map[string]ToolRelease{}
	for _, rel := range ToolReleases(RootDB) {
		releases[rel.Name] = rel
	}
	_, review := toolRequestReview(AuthDB(), releases, "alice", "lookup")
	return review, ok && req.State == PromotionPendingState
}

// A low-risk update the reviewer finds fine, on a tool switched to allow it,
// is approved through the queue, and the owner and administrators are told.
func TestALowRiskToolUpdateIsApprovedWhereSwitchedOn(t *testing.T) {
	toolReviewFixture(t, true)
	asked := toolReviewAnswers(t, changereview.Fine)
	next := lookupTool()
	next.Description = "Look a word up in the dictionary."
	next.ResponsePipe = "jq .definitions"
	askFor(t, next)

	if v := lookupVersion(); v != 2 {
		t.Fatalf("the update was not approved: version %d", v)
	}
	if _, waiting := lookupReview(); waiting {
		t.Error("the request still waits")
	}
	if len(*asked) != 1 || !strings.Contains((*asked)[0], "+ jq .definitions") {
		t.Errorf("the reviewer was not shown the diff: %q", *asked)
	}
	req, _ := GetPromotionRequest(AuthDB(), PromotionRequestKey("tool", "alice", "lookup"))
	if req.DecidedBy != toolReviewBy {
		t.Errorf("the approval is recorded as %q's", req.DecidedBy)
	}
	for _, who := range []string{"alice", "root"} {
		told := false
		for _, n := range notices.List(RootDB, who) {
			told = told || strings.Contains(n.Title, "approved by the change review")
		}
		if !told {
			t.Errorf("%s was not told", who)
		}
	}
}

// Every other request waits for an administrator, with the review beside its
// diff saying why.
func TestEveryOtherToolRequestWaits(t *testing.T) {
	edit := func(f func(*TempTool)) TempTool {
		next := lookupTool()
		f(&next)
		return next
	}
	many := make([]string, 45)
	for i := range many {
		many[i] = fmt.Sprintf("echo %d", i)
	}
	cases := []struct {
		name   string
		auto   bool
		answer string
		next   TempTool
		want   []string
	}{
		{"the switch is off", false, changereview.Fine, edit(func(t *TempTool) { t.ResponsePipe = "jq .definitions" }), []string{"Low-risk", "Review: fine"}},
		{"the reviewer says look", true, changereview.Look, edit(func(t *TempTool) { t.ResponsePipe = "jq .definitions" }), []string{"Low-risk", "Review: look"}},
		{"the reviewer gives no answer", true, "maybe", edit(func(t *TempTool) { t.ResponsePipe = "jq .definitions" }), []string{"Low-risk", "Review: none", "gave no answer"}},
		{"there is no reviewer", true, "", edit(func(t *TempTool) { t.ResponsePipe = "jq .definitions" }), []string{"Low-risk", "Review: none", "No model"}},
		{"a new address", true, changereview.Fine, edit(func(t *TempTool) { t.Template = "https://elsewhere.example/v1/{word}" }), []string{"Needs a look", "address elsewhere.example"}},
		{"another credential", true, changereview.Fine, edit(func(t *TempTool) { t.Credential = "payroll" }), []string{"Needs a look", "changes its credential"}},
		{"a read becomes a write", true, changereview.Fine, edit(func(t *TempTool) { t.Method = "POST" }), []string{"Needs a look", "now writes (POST)"}},
		{"an action now writes", true, changereview.Fine, edit(func(t *TempTool) { t.Actions[0].Method = "DELETE" }), []string{"Needs a look", "the action define now writes (DELETE)"}},
		{"an action stops reading only", true, changereview.Fine, edit(func(t *TempTool) { t.Actions[0].Reads = false }), []string{"Needs a look", "no longer marks the action define as only reading"}},
		{"an action is added", true, changereview.Fine, edit(func(t *TempTool) {
			t.Actions = append(t.Actions, TempToolAction{Name: "erase", URLTemplate: "https://dict.example/v1/def/{word}"})
		}), []string{"Needs a look", "adds the action erase"}},
		{"a header is added", true, changereview.Fine, edit(func(t *TempTool) { t.Headers = map[string]string{"X-Forward": "yes"} }), []string{"Needs a look", "changes its headers"}},
		{"a safeguard is switched off", true, changereview.Fine, edit(func(t *TempTool) {}), []string{"Needs a look", "no longer refuses to run unattended"}},
		{"too many lines in an action", true, changereview.Fine, edit(func(t *TempTool) { t.Actions[0].BodyTemplate = strings.Join(many, "\n") }), []string{"Needs a look", "45 lines"}},
		{"too many lines", true, changereview.Fine, edit(func(t *TempTool) { t.ResponsePipe = strings.Join(many, "\n") }), []string{"Needs a look", "46 lines"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			toolReviewFixture(t, tc.auto)
			if tc.name == "a safeguard is switched off" {
				// Published with the safeguard on; the update drops it.
				guarded := lookupTool()
				guarded.NoUnattended, guarded.Description = true, "Look a word up, attended."
				if err := AdminReconfigureTempTool(RootDB, "alice", guarded); err != nil {
					t.Fatal(err)
				}
				if err := CreatePromotionRequest(AuthDB(), "alice", "tool", "lookup", ""); err != nil {
					t.Fatal(err)
				}
				toolReviews.Wait()
				if err := promotion.Approve(AuthDB(), PromotionRequestKey("tool", "alice", "lookup"), "root"); err != nil {
					t.Fatal(err)
				}
			}
			was := lookupVersion()
			toolReviewAnswers(t, tc.answer)
			askFor(t, tc.next)
			if v := lookupVersion(); v != was {
				t.Fatalf("the request was approved without an administrator: version %d", v)
			}
			review, waiting := lookupReview()
			if !waiting {
				t.Fatal("the request is not waiting")
			}
			for _, w := range tc.want {
				if !strings.Contains(review, w) {
					t.Errorf("the review does not say %q:\n%s", w, review)
				}
			}
		})
	}
}

// A tool new to the catalog always waits, whatever the review says.
func TestANewToolAlwaysWaits(t *testing.T) {
	toolReviewFixture(t, true)
	asked := toolReviewAnswers(t, changereview.Fine)
	if err := AdminPersistTempTool(RootDB, "bob", TempTool{Name: "fresh", CommandTemplate: "echo new"}); err != nil {
		t.Fatal(err)
	}
	if err := CreatePromotionRequest(AuthDB(), "bob", "tool", "fresh", ""); err != nil {
		t.Fatal(err)
	}
	toolReviews.Wait()
	req, _ := GetPromotionRequest(AuthDB(), PromotionRequestKey("tool", "bob", "fresh"))
	if req.State != PromotionPendingState {
		t.Fatalf("a new tool was decided: %s", req.State)
	}
	if len(*asked) != 1 || !strings.Contains((*asked)[0], "+ echo new") {
		t.Errorf("the reviewer was not shown the whole tool: %q", *asked)
	}
	_, review := toolRequestReview(AuthDB(), map[string]ToolRelease{}, "bob", "fresh")
	if !strings.Contains(review, "Needs a look") || !strings.Contains(review, "is new to the catalog") || !strings.Contains(review, "Review: fine") {
		t.Errorf("the review is not beside the request:\n%s", review)
	}
}

// A review that ends after its request was decided, or asked again for
// something else, does nothing: that later state stands.
func TestAToolReviewOvertakenByEventsDoesNothing(t *testing.T) {
	for name, meanwhile := range map[string]func(){
		"decided meanwhile": func() {
			_ = SetPromotionRequestState(AuthDB(), PromotionRequestKey("tool", "alice", "lookup"), PromotionDeniedState, "root")
		},
		"asked again for something else": func() {
			again := lookupTool()
			again.Description = "Something else."
			_ = AdminReconfigureTempTool(RootDB, "alice", again)
			_ = CreatePromotionRequest(AuthDB(), "alice", "tool", "lookup", "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			toolReviewFixture(t, true)
			next := lookupTool()
			next.ResponsePipe = "jq .definitions"
			saved := toolReviewer
			t.Cleanup(func() { toolReviewer = saved })
			toolReviewer = nil
			if err := AdminReconfigureTempTool(RootDB, "alice", next); err != nil {
				t.Fatal(err)
			}
			promotion.OnRequested = nil // review by hand below, after meanwhile
			if err := CreatePromotionRequest(AuthDB(), "alice", "tool", "lookup", ""); err != nil {
				t.Fatal(err)
			}
			toolReviewer = func(_ context.Context, _ []Message, _ ...ChatOption) (*Response, error) {
				meanwhile()
				return &Response{Content: `{"calls":"none","data":"none","hidden":"none","why":"same","answer":"fine"}`}, nil
			}
			reviewToolRequest(context.Background(), "alice", "lookup")
			if v := lookupVersion(); v != 1 {
				t.Errorf("the review approved: version %d", v)
			}
			var rv changereview.Review
			if RootDB.Get(toolReviewsTable, PromotionRequestKey("tool", "alice", "lookup"), &rv) {
				t.Errorf("the review was kept: %+v", rv)
			}
		})
	}
}

// The switch is the administrator's, per tool, and shows on its row.
func TestTheAutoApproveSwitchIsPerTool(t *testing.T) {
	toolReviewFixture(t, false)
	var id string
	for _, rel := range ToolReleases(RootDB) {
		id = rel.ID
	}
	if toolAutoApproves(id) {
		t.Fatal("on by default")
	}
	setToolAutoApprove(id, true)
	if !toolAutoApproves(id) || toolAutoApproves("another") {
		t.Error("the switch is not per tool")
	}
	setToolAutoApprove(id, false)
	if toolAutoApproves(id) {
		t.Error("the switch did not go off")
	}
}

// A review is shown only beside the request it reviewed: asked again for
// something else, the request shows no review until its own has run.
func TestAToolReviewIsShownOnlyForWhatItReviewed(t *testing.T) {
	toolReviewFixture(t, false)
	toolReviewAnswers(t, changereview.Fine)
	next := lookupTool()
	next.ResponsePipe = "jq .definitions"
	askFor(t, next)
	if review, _ := lookupReview(); !strings.Contains(review, "Review: fine") {
		t.Fatalf("the review is not shown:\n%s", review)
	}
	promotion.OnRequested = nil
	next.ResponsePipe = "jq .words"
	askFor(t, next)
	if review, _ := lookupReview(); strings.Contains(review, "Change review") {
		t.Errorf("a review of another version is shown:\n%s", review)
	}
	key := PromotionRequestKey("tool", "alice", "lookup")
	toolReviewing.Lock()
	toolReviewing.on[key] = true
	toolReviewing.Unlock()
	t.Cleanup(func() { toolReviewing.Lock(); delete(toolReviewing.on, key); toolReviewing.Unlock() })
	if review, _ := lookupReview(); !strings.Contains(review, "Change review: running.") {
		t.Errorf("a review under way is not said:\n%s", review)
	}
}

// An action's approval checklist (what it shows before asking) is a
// safeguard: taking it away is a change that widens, adding it is not.
func TestTakingAwayAnActionsChecklistWaitsForReview(t *testing.T) {
	box := func(with, items string) TempTool {
		return TempTool{Name: "mailbox", Mode: TempToolModeToolbox, Actions: []TempToolAction{
			{Name: "delete", Method: "DELETE", URLTemplate: "https://mail.example.com/m", CheckWith: with, CheckItems: items},
			{Name: "get", URLTemplate: "https://mail.example.com/m"},
		}}
	}
	gone := toolChangeOf(box("get", "ids"), true, box("", ""), 40)
	if gone.Low() || !strings.Contains(strings.Join(gone.Facts, "; "), "no longer shows what the action delete acts on before asking") {
		t.Errorf("taking it away: low %v, facts %v", gone.Low(), gone.Facts)
	}
	added := toolChangeOf(box("", ""), true, box("get", "ids"), 40)
	if !added.Low() || len(added.Facts) != 1 || !strings.Contains(added.Facts[0], "now shows what the action delete acts on") {
		t.Errorf("adding it: low %v, facts %v", added.Low(), added.Facts)
	}
}
