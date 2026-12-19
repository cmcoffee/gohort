package orchestrate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/notices"
)

// A card nobody answered in time is kept: the call waits, the card is saved
// with the turn, and the model is told it is waiting rather than refused.
// Answering it later grants a pass for exactly that call, used once.
func TestAnUnansweredApprovalIsKeptAndAnsweredLater(t *testing.T) {
	app, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	prev := toolConfirmTimeout
	toolConfirmTimeout = 20 * time.Millisecond
	t.Cleanup(func() { toolConfirmTimeout = prev })

	sess := &ChatSession{ID: "s-keep", AgentID: "a-wren"}
	turn := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-wren", Name: "Wren"},
		sse: &sseWriter{live: &syncBuf{}}, session: sess}
	args := "query: acme merger terms"
	if turn.escalateToolConfirm(toolConfirmRequest{tool: "web_search", prompt: "Allow web_search to run?",
		detail: confirmCallSummary(nil, "web_search", args), because: "asks", args: args}) {
		t.Fatal("an unanswered card let the call through")
	}
	why := turn.confirmRefusal("web_search")
	if !strings.Contains(why, "NOT RUN YET") || !strings.Contains(why, "waiting for their approval") {
		t.Errorf("the model is not told it is waiting: %q", why)
	}
	if again := turn.confirmRefusal("web_search"); again != "" {
		t.Errorf("the waiting note was given twice: %q", again)
	}
	bubbles := turn.drainMidTurnBubbles()
	if len(bubbles) != 1 || bubbles[0].Block["type"] != "kept_approval" || bubbles[0].Block["keep_open"] != true {
		t.Fatalf("the kept card is not saved with the turn: %+v", bubbles)
	}
	id, _ := bubbles[0].Block["id"].(string)

	// Saved in the conversation, then answered by somebody else: refused.
	sess.Messages = append(sess.Messages, bubbles...)
	if _, err := saveChatSession(udb, *sess); err != nil {
		t.Fatal(err)
	}
	if _, err := app.answerPendingApproval("mallory", id, "allow"); err == nil {
		t.Error("somebody else answered the owner's approval")
	}
	if takeResumePass("alice", "a-wren", "web_search", args) {
		t.Fatal("a pass existed before anyone answered")
	}

	// The owner approves: a pass for exactly that call, once, and the saved
	// card says it was answered.
	if _, err := app.answerPendingApproval("alice", id, "allow"); err != nil {
		t.Fatal(err)
	}
	if _, err := app.answerPendingApproval("alice", id, "deny"); err == nil {
		t.Error("an answered approval was answered again")
	}
	if takeResumePass("alice", "a-wren", "web_search", "query: something else") {
		t.Error("the pass covered a different call")
	}
	if !takeResumePass("alice", "a-wren", "web_search", args) {
		t.Error("the approved call has no pass")
	}
	if takeResumePass("alice", "a-wren", "web_search", args) {
		t.Error("the pass was usable twice")
	}
	stored, _ := loadChatSession(udb, "a-wren", "s-keep")
	if len(stored.Messages) != 1 || stored.Messages[0].Block["answer"] != "allow" {
		t.Errorf("the saved card does not show the answer: %+v", stored.Messages)
	}
}

// With no conversation to keep a card in, a timeout denies as before.
func TestATimeoutWithNoConversationStillDenies(t *testing.T) {
	prev := toolConfirmTimeout
	toolConfirmTimeout = 20 * time.Millisecond
	t.Cleanup(func() { toolConfirmTimeout = prev })
	turn := &chatTurn{user: "alice", sse: &sseWriter{live: &syncBuf{}}}
	if turn.escalateToolConfirm(toolConfirmRequest{tool: "web_search", prompt: "Allow?", args: "query: x"}) {
		t.Fatal("allowed")
	}
	if why := turn.confirmRefusal("web_search"); why != "" {
		t.Errorf("a plain timeout told the model it is waiting: %q", why)
	}
}

// The turn woken by an approval makes the call again in its own words: an
// argument left at its default, false sent as "false". It is still the
// approved call, and it runs with the arguments approved, once. A real
// change to an argument is another call and is not covered.
func TestAnApprovedCallRunsAsApprovedWhateverItsSpelling(t *testing.T) {
	app, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	prev := toolConfirmTimeout
	toolConfirmTimeout = 20 * time.Millisecond
	t.Cleanup(func() { toolConfirmTimeout = prev })

	sess := &ChatSession{ID: "s-spell", AgentID: "a-mail"}
	turn := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-mail", Name: "Mail"},
		sse: &sseWriter{live: &syncBuf{}}, session: sess}
	call := map[string]any{"dry_run": false, "permanent": false, "uids": "101,202"}
	turn.noteConfirming("delete_mail", call)
	if turn.escalateToolConfirm(toolConfirmRequest{tool: "delete_mail", prompt: "Allow delete_mail to run?",
		because: "asks", args: "dry_run: false\npermanent: false\nuids: 101,202"}) {
		t.Fatal("an unanswered card let the call through")
	}
	bubbles := turn.drainMidTurnBubbles()
	if len(bubbles) != 1 {
		t.Fatalf("no kept card: %+v", bubbles)
	}
	id, _ := bubbles[0].Block["id"].(string)
	sess.Messages = append(sess.Messages, bubbles...)
	if _, err := saveChatSession(udb, *sess); err != nil {
		t.Fatal(err)
	}
	if _, ok := turn.resumeCall("delete_mail", map[string]any{"uids": "101,202"}); ok {
		t.Fatal("the call ran before anyone approved it")
	}
	p, err := app.answerPendingApproval("alice", id, "allow")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.Call, `"dry_run":false`) {
		t.Errorf("the card did not keep the call whole: %q", p.Call)
	}

	woken := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-mail", Name: "Mail"}}
	if _, ok := woken.resumeCall("delete_mail", map[string]any{"permanent": "true", "uids": "101,202"}); ok {
		t.Error("a changed argument was taken as the approved call")
	}
	if _, ok := woken.resumeCall("delete_mail", map[string]any{"uids": "101,202,303"}); ok {
		t.Error("more messages were taken as the approved call")
	}
	got, ok := woken.resumeCall("delete_mail", map[string]any{"permanent": "false", "uids": "101,202"})
	if !ok {
		t.Fatal("the approved call, retyped, was asked about again")
	}
	if got["dry_run"] != false || got["permanent"] != false || got["uids"] != "101,202" {
		t.Errorf("it does not run with the approved arguments: %v", got)
	}
	if _, ok := woken.resumeCall("delete_mail", map[string]any{"uids": "101,202"}); ok {
		t.Error("the approval was usable twice")
	}
}

// A held call is answered on the Requests tab. Review reads what it acts on
// now: a message deleted since shows as not found, unticked. Allow runs it
// once, as the agent, on what stayed ticked and never more than the call
// named, and the person and the agent's cortex both hear what came of it.
func TestAnAllowedHeldCallRunsOnceOnWhatStayedTicked(t *testing.T) {
	ws, err := os.MkdirTemp("/var/tmp", "gohort-heldcall-")
	if err != nil {
		t.Skipf("no writable dir outside /tmp: %v", err)
	}
	defer os.RemoveAll(ws)
	SetWorkspacesDir(ws)
	t.Cleanup(func() { SetWorkspacesDir("") })
	app, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	if _, err := saveAgent(udb, AgentRecord{ID: "a-wren", Owner: "alice", Name: "Wren", OrchestratorPrompt: "w"}); err != nil {
		t.Fatal(err)
	}
	send := func(method, path, body string) (int, string) {
		var r *http.Request
		if body == "" {
			r = httptest.NewRequest(method, path, nil)
		} else {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
		}
		w := httptest.NewRecorder()
		routed(app)(w, asUser(r, "alice"))
		return w.Code, w.Body.String()
	}
	// On the Requests tab it is answered by its Review, never by an Allow
	// that runs without the list.
	row := func(id string) map[string]any {
		_, body := send(http.MethodGet, "/api/console/permissions", "")
		var rows []map[string]any
		json.Unmarshal([]byte(body), &rows)
		for _, r := range rows {
			if r["_id"] == id {
				return r
			}
		}
		return nil
	}
	reply := `[{"id":"m1","subject":"Invoice"},{"id":"m2","subject":"Lunch?"}]`
	if err := AdminPersistTempTool(app.DB, "alice", *checklistMailbox(reply)); err != nil {
		t.Fatal(err)
	}
	queue := func(ids ...string) Authorization {
		js, _ := json.Marshal(map[string]any{"action": "delete", "ids": ids})
		a, _ := queueApproval(Authorization{Owner: "alice", Action: approveCallAction, Agent: "a-wren", Brief: "mailbox", Text: string(js)}, notices.Notice{})
		return a
	}
	result := func(body string) string {
		var res map[string]string
		json.Unmarshal([]byte(body), &res)
		return res["result"]
	}

	a := queue("m1", "m2", "m3")
	if r := row(a.ID); r == nil || r["_review"] != true || r["_request"] == true || !strings.Contains(fmt.Sprint(r["Detail"]), `ids: ["m1","m2","m3"]`) {
		t.Errorf("the held call's row: %v", r)
	}
	code, body := send(http.MethodGet, "/api/console/approvals/review?id="+a.ID, "")
	if code != http.StatusOK || !strings.Contains(body, `"fields":["Lunch?"]`) || !strings.Contains(body, `"id":"m3","note":"not found","ticked":false`) {
		t.Fatalf("the review should list what the call acts on now: %d %s", code, body)
	}
	code, body = send(http.MethodPost, "/api/console/approvals/approve?id="+a.ID, `{"picked":["m1","m9"]}`)
	got := result(body)
	if code != http.StatusOK || !strings.Contains(got, `deleted ["m1"]`) || !strings.Contains(got, "unticked 2 (m2, m3)") {
		t.Fatalf("want it run on m1 alone, saying what was left: %d %q", code, body)
	}
	if strings.Contains(got, "m9") {
		t.Errorf("a tick widened the call: %q", got)
	}
	if _, found := GetAuthorization(RootDB, "alice", a.ID); found {
		t.Error("the request is still waiting after it ran")
	}
	cortex, _ := loadChatSession(udb, "a-wren", cortexSessionID("a-wren"))
	if n := len(cortex.Messages); n == 0 || !strings.Contains(cortex.Messages[n-1].Content, `deleted ["m1"]`) {
		t.Errorf("the agent's cortex does not say what came of it: %+v", cortex.Messages)
	}

	// Allowed from a card that drew no list: what the read finds now runs.
	b := queue("m2", "m3")
	if _, body = send(http.MethodPost, "/api/console/approvals/approve?id="+b.ID, ""); !strings.Contains(result(body), `deleted ["m2"]`) {
		t.Errorf("want m2 alone, m3 being gone: %s", body)
	}
	// Nothing ticked runs nothing.
	c := queue("m1")
	if _, body = send(http.MethodPost, "/api/console/approvals/approve?id="+c.ID, `{"picked":[]}`); !strings.Contains(result(body), "did not run") {
		t.Errorf("an allow with nothing ticked: %s", body)
	}
	// Marked never unattended since it was queued: allowing it runs nothing.
	e := queue("m1")
	rec, _ := loadAgent(udb, "a-wren")
	rec.NoUnattendedTools = []string{"mailbox"}
	if _, err := saveAgent(udb, rec); err != nil {
		t.Fatal(err)
	}
	if _, body = send(http.MethodPost, "/api/console/approvals/approve?id="+e.ID, `{"picked":["m1"]}`); !strings.Contains(result(body), "never to run without somebody watching") {
		t.Errorf("a call marked never unattended since ran: %s", body)
	}
	// Denied: it does not run, and the agent is told.
	d := queue("m2")
	if code, _ = send(http.MethodPost, "/api/console/approvals/deny?id="+d.ID, ""); code != http.StatusNoContent {
		t.Fatalf("deny answered %d", code)
	}
	cortex, _ = loadChatSession(udb, "a-wren", cortexSessionID("a-wren"))
	if n := len(cortex.Messages); !strings.Contains(cortex.Messages[n-1].Content, "denied the held call to mailbox") {
		t.Errorf("the agent was not told of the no: %q", cortex.Messages[n-1].Content)
	}
}

// The Review dialog of a held call, driven in node against the shipped
// script: it reads the call's list, Allow is dead while nothing is ticked,
// and Allow posts what stayed ticked and shows what came of it.
func TestTheHeldCallReviewPostsWhatStayedTicked(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	src := reviewCallHead()
	if strings.Contains(src, "ORCH_BASE") {
		t.Fatal("the script's links were not completed")
	}
	src = strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(src), "<script>")), "</script>")
	harness := `
function node(tag) {
  var n = {tag: tag, kids: [], style: {}, textContent: '', disabled: false, className: '', listeners: {},
    appendChild: function(k) { this.kids.push(k); k.parentNode = this; return k; },
    addEventListener: function(ev, fn) { this.listeners[ev] = fn; },
    remove: function() { this.removed = true; }};
  return n;
}
var document = {createElement: node};
var posts = [], reloaded = 0, footer = [], count = null, locked = null;
var window = {UIClientActions: {},
  uiRegisterClientAction: function(n, fn) { window.UIClientActions[n] = fn; },
  uiOpenModal: function(o) { var body = node('div'); window.body = body; o.mount(body, {addAction: function(b) { footer.push(b); return b; }}); },
  uiConfirmChecklist: function(items, onCount) { count = onCount; return {box: node('div'), picked: function() { return ['m1']; },
    lock: function(ids) { locked = ids; }, sync: function() { onCount(1); }}; },
  uiBusyButton: function() { return {stop: function() {}}; },
  uiAlert: function(m) { console.log('FAIL alert ' + m); process.exit(1); }};
function fetch(url, opts) {
  if (/\/review\?id=h1$/.test(url)) {
    return Promise.resolve({ok: true, json: function() { return Promise.resolve({who: 'Wren', tool: 'mailbox', args: ['ids: [m1 m2]'],
      items: [{id: 'm1', fields: ['Invoice']}, {id: 'm2', fields: ['Lunch?']}]}); }});
  }
  posts.push([url, opts.body]);
  return Promise.resolve({ok: true, text: function() { return Promise.resolve('{"result":"ran on m1"}'); }});
}
` + src + `
window.UIClientActions.orchestrate_review_call({record: {_id: 'h1'}, reload: function() { reloaded++; }});
setTimeout(function() {
  var allow = footer.filter(function(b) { return b.textContent === 'Allow'; })[0];
  if (!allow) { console.log('FAIL no Allow in the footer'); process.exit(1); }
  count(0);
  if (!allow.disabled) { console.log('FAIL Allow is live with nothing ticked'); process.exit(1); }
  count(1);
  allow.listeners.click();
  setTimeout(function() {
    if (posts.length !== 1 || !/\/orchestrate\/api\/console\/approvals\/approve\?id=h1$/.test(posts[0][0]) || posts[0][1] !== '{"picked":["m1"]}') {
      console.log('FAIL posted ' + JSON.stringify(posts)); process.exit(1);
    }
    var said = window.body.kids.map(function(k) { return k.textContent; }).join('|');
    if (said.indexOf('ran on m1') < 0 || reloaded !== 1 || JSON.stringify(locked) !== '["m1"]') {
      console.log('FAIL after: ' + said + ' reloaded=' + reloaded + ' locked=' + JSON.stringify(locked)); process.exit(1);
    }
    console.log('OK');
  }, 20);
}, 20);
`
	tmp := filepath.Join(t.TempDir(), "review_call.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("%v\n%s", err, out)
	}
	// Both pages that answer a held call load it.
	if !strings.Contains(mustRead(t, "page_chat.go"), "orchestrateWebAssets + reviewCallHead()") {
		t.Error("the console's thread cannot review a held call")
	}
	if !strings.Contains(mustRead(t, "page_agent_access.go"), "ExtraHeadHTML: reviewCallHead()") {
		t.Error("the Requests tab cannot review a held call")
	}
}

// A live card with a checklist that nobody answered in time is kept, and the
// kept card is answered through a Review that reads the list again: Allow
// holds the call the woken agent makes to what stayed ticked, never more than
// it named, and nothing ticked approves nothing.
func TestAKeptCardWithAChecklistIsApprovedOnWhatStayedTicked(t *testing.T) {
	ws, err := os.MkdirTemp("/var/tmp", "gohort-keptcard-")
	if err != nil {
		t.Skipf("no writable dir outside /tmp: %v", err)
	}
	defer os.RemoveAll(ws)
	SetWorkspacesDir(ws)
	t.Cleanup(func() { SetWorkspacesDir("") })
	app, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	prev := toolConfirmTimeout
	toolConfirmTimeout = 20 * time.Millisecond
	t.Cleanup(func() { toolConfirmTimeout = prev })
	if _, err := saveAgent(udb, AgentRecord{ID: "a-wren", Owner: "alice", Name: "Wren", OrchestratorPrompt: "w"}); err != nil {
		t.Fatal(err)
	}
	if err := AdminPersistTempTool(app.DB, "alice", *checklistMailbox(`[{"id":"m1","subject":"Invoice"},{"id":"m2","subject":"Lunch?"}]`)); err != nil {
		t.Fatal(err)
	}
	send := func(method, path, body string) (int, map[string]any) {
		var r *http.Request
		if body == "" {
			r = httptest.NewRequest(method, path, nil)
		} else {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
		}
		w := httptest.NewRecorder()
		routed(app)(w, asUser(r, "alice"))
		var out map[string]any
		json.Unmarshal(w.Body.Bytes(), &out)
		if out == nil {
			out = map[string]any{"raw": w.Body.String()}
		}
		return w.Code, out
	}
	keep := func(sid string, items []confirmItem) string {
		sess := &ChatSession{ID: sid, AgentID: "a-wren"}
		turn := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-wren", Name: "Wren"},
			sse: &sseWriter{live: &syncBuf{}}, session: sess}
		turn.noteConfirming("mailbox", map[string]any{"action": "delete", "ids": []any{"m1", "m2", "m3"}})
		if turn.escalateToolConfirm(toolConfirmRequest{tool: "mailbox", prompt: "Allow mailbox to run?", because: "asks",
			args: `action: delete` + "\n" + `ids: ["m1","m2","m3"]`, items: items}) {
			t.Fatal("an unanswered card let the call through")
		}
		bubbles := turn.drainMidTurnBubbles()
		if len(bubbles) != 1 {
			t.Fatalf("no kept card: %+v", bubbles)
		}
		sess.Messages = append(sess.Messages, bubbles...)
		if _, err := saveChatSession(udb, *sess); err != nil {
			t.Fatal(err)
		}
		if items != nil && bubbles[0].Block["review"] != true {
			t.Errorf("a kept card with a checklist is not answered by its Review: %v", bubbles[0].Block)
		}
		if items == nil && bubbles[0].Block["review"] == true {
			t.Errorf("a kept card with no checklist asks for a Review: %v", bubbles[0].Block)
		}
		id, _ := bubbles[0].Block["id"].(string)
		return id
	}
	listed := []confirmItem{{ID: "m1", Ticked: true}, {ID: "m2", Ticked: true}, {ID: "m3", Ticked: true}}
	woken := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-wren", Name: "Wren"}}

	id := keep("s-kept", listed)
	code, rv := send(http.MethodGet, "/api/approvals/review?id="+id, "")
	if b, _ := json.Marshal(rv); code != http.StatusOK || rv["who"] != "Wren" ||
		!strings.Contains(string(b), `"fields":["Lunch?"]`) || !strings.Contains(string(b), `"id":"m3","note":"not found","ticked":false`) {
		t.Fatalf("the review should read what the call acts on now: %d %s", code, b)
	}
	// Nothing ticked approves nothing, and the card stays answerable.
	if code, out := send(http.MethodPost, "/api/approvals/answer", `{"id":"`+id+`","answer":"allow","picked":["m9"]}`); code == http.StatusOK {
		t.Fatalf("an allow with none of its own ids ticked was taken: %v", out)
	}
	code, out := send(http.MethodPost, "/api/approvals/answer", `{"id":"`+id+`","answer":"allow","picked":["m1","m9"]}`)
	if code != http.StatusOK || out["answer"] != "allow" || !strings.Contains(fmt.Sprint(out["result"]), "1 of 3") {
		t.Fatalf("want it approved on m1 alone: %d %v", code, out)
	}
	var p pendingApproval
	RootDB.Get(pendingApprovalTable, id, &p)
	if !strings.Contains(p.Call, `"ids":["m1"]`) {
		t.Errorf("the kept call was not held to what stayed ticked: %q", p.Call)
	}
	if _, ok := woken.resumeCall("mailbox", map[string]any{"action": "delete", "ids": []any{"m1", "m2", "m3"}}); ok {
		t.Error("the woken agent's call on everything it first named ran on the approval")
	}
	got, ok := woken.resumeCall("mailbox", map[string]any{"action": "delete", "ids": []any{"m1"}})
	if !ok || fmt.Sprint(got["ids"]) != "[m1]" {
		t.Errorf("the narrowed call does not run as approved: %v %v", ok, got)
	}
	if code, _ := send(http.MethodGet, "/api/approvals/review?id="+id, ""); code == http.StatusOK {
		t.Error("an answered card can still be reviewed")
	}

	// A card that had no checklist keeps its plain Approve, and has no Review.
	plain := keep("s-plain", nil)
	if code, _ := send(http.MethodGet, "/api/approvals/review?id="+plain, ""); code == http.StatusOK {
		t.Error("a card with no checklist has a Review")
	}
}

// The kept card opens the same Review dialog, reading and answering through
// the kept card's own endpoints, and the card is answered by it, never by a
// plain Approve, when it has a list.
func TestAKeptCardsReviewAnswersThroughItsOwnEndpoints(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	src := reviewCallHead()
	src = strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(src), "<script>")), "</script>")
	harness := `
function node(tag) {
  return {tag: tag, kids: [], style: {}, textContent: '', disabled: false, className: '', listeners: {},
    appendChild: function(k) { this.kids.push(k); k.parentNode = this; return k; },
    addEventListener: function(ev, fn) { this.listeners[ev] = fn; },
    remove: function() { this.removed = true; }};
}
var document = {createElement: node};
var reads = [], posts = [], footer = [], answered = null;
var window = {
  uiRegisterClientAction: function() {},
  uiOpenModal: function(o) { var body = node('div'); window.body = body; o.mount(body, {addAction: function(b) { footer.push(b); return b; }}); },
  uiConfirmChecklist: function(items, onCount) { return {box: node('div'), picked: function() { return ['m1']; },
    lock: function() {}, sync: function() { onCount(1); }}; },
  uiBusyButton: function() { return {stop: function() {}}; },
  uiAlert: function(m) { console.log('FAIL alert ' + m); process.exit(1); }};
function fetch(url, opts) {
  if (!opts || !opts.method) {
    reads.push(url);
    return Promise.resolve({ok: true, json: function() { return Promise.resolve({who: 'Wren', tool: 'mailbox',
      items: [{id: 'm1'}, {id: 'm2'}]}); }});
  }
  posts.push([url, opts.body]);
  return Promise.resolve({ok: true, text: function() { return Promise.resolve('{"answer":"allow","result":"Approved on what stayed ticked (1 of 2)."}'); }});
}
` + src + `
window.orchReviewKeptCard('k1', function(path, res) { answered = res && res.answer; });
setTimeout(function() {
  if (reads.length !== 1 || reads[0] !== '/orchestrate/api/approvals/review?id=k1') { console.log('FAIL read ' + JSON.stringify(reads)); process.exit(1); }
  var allow = footer.filter(function(b) { return b.textContent === 'Allow'; })[0];
  allow.listeners.click();
  setTimeout(function() {
    if (posts.length !== 1 || posts[0][0] !== '/orchestrate/api/approvals/answer' || posts[0][1] !== '{"id":"k1","answer":"allow","picked":["m1"]}') {
      console.log('FAIL posted ' + JSON.stringify(posts)); process.exit(1);
    }
    if (answered !== 'allow') { console.log('FAIL the card was not told: ' + answered); process.exit(1); }
    console.log('OK');
  }, 20);
}, 20);
`
	tmp := filepath.Join(t.TempDir(), "kept_review.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("%v\n%s", err, out)
	}
	card := mustRead(t, "assets/web_assets.html")
	if !strings.Contains(card, "if (d.review && window.orchReviewKeptCard) {") || !strings.Contains(card, "approve.textContent = 'Review';") {
		t.Error("a kept card with a list is not answered through its Review")
	}
}

// Once a card goes unanswered the turn is in queued mode: a later call that
// asks is kept as a card at once, with no wait, and the agent is told to carry
// on. The same call is kept once, a question is left unanswered at once, the
// turn's answer-all card comes with its second kept card, and past the cap
// nothing more is kept and the agent is told to stop.
func TestAfterAnUnansweredCardLaterCallsAreKeptWithoutWaiting(t *testing.T) {
	_, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	prev, prevMax := toolConfirmTimeout, queuedMax
	toolConfirmTimeout = 20 * time.Millisecond
	t.Cleanup(func() { toolConfirmTimeout, queuedMax = prev, prevMax })
	turn := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-mail", Name: "Mail"},
		sse: &sseWriter{live: &syncBuf{}}, session: &ChatSession{ID: "s-queue", AgentID: "a-mail"}}
	ask := func(args string) {
		t.Helper()
		done := make(chan bool, 1)
		go func() {
			done <- turn.escalateToolConfirm(toolConfirmRequest{tool: "gmail_delete_emails",
				prompt: "Allow gmail_delete_emails to run?", detail: args, because: "asks", args: args})
		}()
		select {
		case ok := <-done:
			if ok {
				t.Fatalf("%s: an unanswered call ran", args)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the call waited for an answer", args)
		}
	}

	ask("ids: 1")
	if why := turn.confirmRefusal("gmail_delete_emails"); !strings.Contains(why, "waiting for their approval") ||
		!strings.Contains(why, "Keep going") || strings.Contains(why, "End your turn now") {
		t.Errorf("after the first unanswered card the agent is not told to carry on: %q", why)
	}
	// Any later card that waited would now hang the test.
	toolConfirmTimeout = time.Hour
	prevKeep := keepAfter
	keepAfter = time.Hour
	t.Cleanup(func() { keepAfter = prevKeep })
	ask("ids: 2")
	if why := turn.confirmRefusal("gmail_delete_emails"); !strings.Contains(why, "Keep going") {
		t.Errorf("a queued call does not tell the agent to carry on: %q", why)
	}
	ask("ids: 2")
	if why := turn.confirmRefusal("gmail_delete_emails"); !strings.Contains(why, "already waiting") {
		t.Errorf("the same call asked twice: %q", why)
	}
	asked := make(chan askEnd, 1)
	go func() {
		label, how := turn.askInChatEnded("Send the summary too?", "", []string{"Yes"})
		if label != "" {
			how = askNo
		}
		asked <- how
	}()
	select {
	case how := <-asked:
		if how != askUnanswered {
			t.Errorf("a question in queued mode ended %v, want unanswered", how)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a question in queued mode waited for an answer")
	}

	var types []string
	for _, b := range turn.drainMidTurnBubbles() {
		types = append(types, fmt.Sprint(b.Block["type"]))
	}
	if strings.Join(types, ",") != "kept_approval,kept_approval,kept_approval_batch" {
		t.Errorf("cards kept: %v, want two calls then the answer-all card", types)
	}
	batch := turn.approvals.batch
	kept := 0
	for _, id := range RootDB.Keys(pendingApprovalTable) {
		var p pendingApproval
		if RootDB.Get(pendingApprovalTable, id, &p) && p.Batch == batch && batch != "" {
			kept++
		}
	}
	if kept != 2 {
		t.Errorf("%d cards kept in the turn's batch, want 2", kept)
	}

	queuedMax = 3
	ask("ids: 3")
	turn.confirmRefusal("gmail_delete_emails")
	ask("ids: 4")
	if why := turn.confirmRefusal("gmail_delete_emails"); !strings.Contains(why, "End your turn now") || !strings.Contains(why, "was not kept") {
		t.Errorf("past the cap the agent is not told to stop: %q", why)
	}
	if n := len(turn.drainMidTurnBubbles()); n != 1 {
		t.Errorf("%d cards drawn after the cap was reached, want 1 (the third call's)", n)
	}

	// The next turn asks live again.
	fresh := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-mail", Name: "Mail"},
		sse: &sseWriter{live: &syncBuf{}}, session: &ChatSession{ID: "s-queue", AgentID: "a-mail"}}
	if fresh.queuing() {
		t.Error("a new turn started in queued mode")
	}
}

// Approve all answers every card the turn kept that is still waiting, each as
// its own one-call approval, and leaves a card with a checklist for its own
// Review; Deny all denies those too. Nobody else can answer them, and the
// answer-all card is stamped used once nothing is left.
func TestAnswerAllAnswersEveryCardTheTurnKept(t *testing.T) {
	app, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	sess := ChatSession{ID: "s-all", AgentID: "a-mail"}
	keep := func(id, args string, review bool) {
		p := pendingApproval{ID: id, Owner: "alice", AgentID: "a-mail", SessionID: "s-all", Tool: "gmail_delete_emails",
			Args: args, Call: `{"ids":"` + args + `"}`, Review: review, Batch: "batch-1", Created: time.Now()}
		RootDB.Set(pendingApprovalTable, id, p)
		sess.Messages = append(sess.Messages, ChatMessage{Role: "assistant", Block: p.block()})
	}
	keep("approval-a", "1", false)
	keep("approval-b", "2", false)
	keep("approval-c", "3", true)
	RootDB.Set(pendingApprovalTable, "approval-other", pendingApproval{ID: "approval-other", Owner: "alice", AgentID: "a-mail",
		SessionID: "s-all", Tool: "gmail_delete_emails", Args: "9", Batch: "batch-2", Created: time.Now()})
	sess.Messages = append(sess.Messages, ChatMessage{Role: "assistant", Block: batchBlock("batch-1", "")})
	if _, err := saveChatSession(udb, sess); err != nil {
		t.Fatal(err)
	}
	call := func(user, answer string) (map[string]any, error) {
		out, err := app.handleApprovalAnswerAll(&jsonapi.Call{User: user}, struct {
			Batch  string `json:"batch"`
			Answer string `json:"answer"`
		}{"batch-1", answer})
		m, _ := out.(map[string]any)
		return m, err
	}
	if _, err := call("mallory", "allow"); err == nil {
		t.Error("somebody else answered the owner's approvals")
	}
	res, err := call("alice", "allow")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(res["answered"]); got != "[approval-a approval-b]" && got != "[approval-b approval-a]" {
		t.Errorf("approved %v, want the two without a checklist", got)
	}
	if res["review"] != 1 || !strings.Contains(fmt.Sprint(res["result"]), "Review") {
		t.Errorf("the card with a checklist was not left for its Review: %v", res)
	}
	for id, want := range map[string]string{"approval-a": "allow", "approval-b": "allow", "approval-c": "", "approval-other": ""} {
		var p pendingApproval
		RootDB.Get(pendingApprovalTable, id, &p)
		if p.Answer != want {
			t.Errorf("%s answered %q, want %q", id, p.Answer, want)
		}
	}
	if _, ok := takeApprovedCall("alice", "a-mail", "gmail_delete_emails", map[string]any{"ids": "1"}); !ok {
		t.Error("an approved call has no pass")
	}
	stored, _ := loadChatSession(udb, "a-mail", "s-all")
	if b := stored.Messages[len(stored.Messages)-1].Block; b["answer"] != "" {
		t.Errorf("the answer-all card was stamped while a card still waited: %v", b)
	}

	res, err = call("alice", "deny")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(res["answered"]) != "[approval-c]" {
		t.Errorf("deny all answered %v, want the one left", res["answered"])
	}
	stored, _ = loadChatSession(udb, "a-mail", "s-all")
	if b := stored.Messages[len(stored.Messages)-1].Block; b["answer"] != "deny" {
		t.Errorf("the answer-all card was not stamped used: %v", b)
	}
	if res, _ = call("alice", "allow"); res["result"] != "Nothing was left waiting." || res["review"] != 0 {
		t.Errorf("a batch with nothing left: %v", res)
	}
}

// The answer-all card posts the turn's batch and settles, on the page, every
// kept card the server says it answered, so none is left offering buttons for
// a call already answered.
func TestTheAnswerAllCardSettlesTheCardsItAnswered(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	page := mustRead(t, "assets/web_assets.html")
	cut := func(from, to string) string {
		i := strings.Index(page, from)
		j := strings.Index(page[i+1:], to)
		if i < 0 || j < 0 {
			t.Fatalf("renderer not found: %s", from)
		}
		return page[i : i+1+j]
	}
	src := cut("window.uiRegisterBlockRenderer('kept_approval',", "// A turn's answer-all card") +
		cut("window.uiRegisterBlockRenderer('kept_approval_batch',", "// Pending-approval card")
	harness := `
function node(tag) {
  return {tag: tag, kids: [], style: {}, textContent: '', disabled: false, listeners: {},
    classList: {add: function() {}},
    appendChild: function(k) { this.kids.push(k); k.parentNode = this; return k; },
    addEventListener: function(ev, fn) { this.listeners[ev] = fn; },
    remove: function() { var p = this.parentNode; if (p) p.kids = p.kids.filter(function(k) { return k !== this; }, this); this.parentNode = null; }};
}
function el(tag, attrs, kids) { var n = node(tag); (kids || []).forEach(function(k) { n.textContent += String(k); }); return n; }
var renderers = {}, posts = [];
var window = {uiRegisterBlockRenderer: function(name, fn) { renderers[name] = fn; },
  uiAlert: function(m) { console.log('FAIL alert ' + m); process.exit(1); }};
function fetch(url, opts) {
  posts.push([url, opts.body]);
  return Promise.resolve({ok: true, json: function() {
    return Promise.resolve({answered: ['approval-a'], review: 0, result: 'Approved 1. The agent was woken to carry on.'}); }});
}
` + src + `
function texts(n, out) { out = out || []; out.push(n.textContent); n.kids.forEach(function(k) { texts(k, out); }); return out; }
function button(n, label) { if (n.tag === 'button' && n.textContent === label) return n;
  for (var i = 0; i < n.kids.length; i++) { var b = button(n.kids[i], label); if (b) return b; } return null; }
var a = renderers['kept_approval']({id: 'approval-a', prompt: 'Allow gmail_delete_emails to run?'}).wrap;
var b = renderers['kept_approval']({id: 'approval-b', prompt: 'Allow gmail_delete_emails to run?'}).wrap;
var all = renderers['kept_approval_batch']({id: 'batch-1'}).wrap;
button(all, 'Approve all waiting').listeners.click();
setTimeout(function() {
  if (posts.length !== 1 || posts[0][0] !== 'api/approvals/answer-all' || posts[0][1] !== '{"batch":"batch-1","answer":"allow"}') {
    console.log('FAIL posted ' + JSON.stringify(posts)); process.exit(1);
  }
  if (button(a, 'Approve') || texts(a).join('|').indexOf('Approved.') < 0) { console.log('FAIL the answered card was not settled'); process.exit(1); }
  if (!button(b, 'Approve')) { console.log('FAIL a card the server did not answer was settled'); process.exit(1); }
  if (button(all, 'Approve all waiting') || texts(all).join('|').indexOf('Approved 1.') < 0) { console.log('FAIL the answer-all card did not say what it did'); process.exit(1); }
  var used = renderers['kept_approval_batch']({id: 'batch-1', answer: 'allow'}).wrap;
  if (button(used, 'Approve all waiting')) { console.log('FAIL a used answer-all card offered its buttons again'); process.exit(1); }
  console.log('OK');
}, 20);
`
	tmp := filepath.Join(t.TempDir(), "kept_batch.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("%v\n%s", err, out)
	}
}

// An agent can choose to queue: queue_approvals puts its own turn in queued
// mode, so a call that asks is kept as a card at once, the agent is told it
// chose this rather than that the owner is not answering, and a question
// still asks the person live, since they may well be there. A turn that
// cannot keep a card is never offered the tool.
func TestAnAgentCanChooseToQueueItsApprovals(t *testing.T) {
	_, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	prev := toolConfirmTimeout
	toolConfirmTimeout = time.Hour // any call that waited would hang the test
	t.Cleanup(func() { toolConfirmTimeout = prev })
	turn := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-mail", Name: "Mail"},
		sse: &sseWriter{live: &syncBuf{}}, session: &ChatSession{ID: "s-chosen", AgentID: "a-mail"}}

	offered := func(turn *chatTurn) bool {
		for _, td := range turn.frameworkConversationalTools(&ToolSession{}) {
			if td.Tool.Name == "queue_approvals" {
				return true
			}
		}
		return false
	}
	if !offered(turn) {
		t.Fatal("a turn that can keep a card is not offered queue_approvals")
	}
	if offered(&chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-mail"}, session: &ChatSession{ID: "s"}}) {
		t.Error("a turn with nobody watching is offered queue_approvals")
	}
	if offered(&chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-mail"}, sse: &sseWriter{live: &syncBuf{}}}) {
		t.Error("a turn with no conversation is offered queue_approvals")
	}

	def, _ := turn.queueApprovalsToolDef()
	if out, _ := def.Handler(context.Background(), nil); !strings.Contains(out, "has NOT run") || !turn.queuing() {
		t.Fatalf("queue_approvals did not queue: %q", out)
	}
	if out, _ := def.Handler(context.Background(), nil); !strings.Contains(out, "Already queuing") {
		t.Errorf("queuing twice: %q", out)
	}

	done := make(chan bool, 1)
	go func() {
		done <- turn.escalateToolConfirm(toolConfirmRequest{tool: "gmail_delete_emails",
			prompt: "Allow gmail_delete_emails to run?", detail: "ids: 1", because: "asks", args: "ids: 1"})
	}()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("a queued call ran")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a call the agent queued waited for an answer")
	}
	why := turn.confirmRefusal("gmail_delete_emails")
	if !strings.Contains(why, "you chose to queue") || !strings.Contains(why, "waiting for their approval") || strings.Contains(why, "not answering") {
		t.Errorf("the agent is not told it chose to queue: %q", why)
	}
	var kept bool
	for _, c := range turn.toolCalls {
		if c.Name == "approval" && c.Result == "Kept for later: the agent queued it" {
			kept = true
		}
	}
	if !kept {
		t.Errorf("the approvals record does not say the agent queued it: %+v", turn.toolCalls)
	}

	answered := answerNextCard("alice", "yes0")
	label, how := turn.askInChatEnded("Send the summary too?", "", []string{"Yes"})
	<-answered
	if label != "Yes" {
		t.Errorf("a question after the agent chose to queue was not asked live: %q, %v", label, how)
	}
	if turn.approvalsAway() {
		t.Error("choosing to queue said the person is away")
	}

	// After a card went unanswered, the tool says it is already queuing.
	away := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-mail", Name: "Mail"},
		sse: &sseWriter{live: &syncBuf{}}, session: &ChatSession{ID: "s-away", AgentID: "a-mail"}}
	toolConfirmTimeout = 20 * time.Millisecond
	away.escalateToolConfirm(toolConfirmRequest{tool: "gmail_delete_emails",
		prompt: "Allow gmail_delete_emails to run?", detail: "ids: 2", because: "asks", args: "ids: 2"})
	if !away.approvalsAway() {
		t.Fatal("an unanswered card did not mark the person away")
	}
	def, _ = away.queueApprovalsToolDef()
	if out, _ := def.Handler(context.Background(), nil); !strings.Contains(out, "went unanswered") {
		t.Errorf("queue_approvals after an unanswered card: %q", out)
	}
	if why := away.confirmRefusal("gmail_delete_emails"); !strings.Contains(why, "not answering") {
		t.Errorf("after an unanswered card the agent is not told the owner is not answering: %q", why)
	}
}

// A card that can be kept waits keepAfter, a minute: nothing is lost by
// keeping it, and the agent gets on with its work. One that cannot (a
// question, a run nobody watches) waits the full timeout, which ends in a
// refusal. Never longer than the full timeout either way.
func TestAKeptCardWaitsAMinuteAndARefusalTheFullTime(t *testing.T) {
	pinRootDB(t)
	call := toolConfirmRequest{tool: "gmail_delete_emails", args: `{"ids":["1"]}`}
	watched := &chatTurn{user: "alice", sse: &sseWriter{live: &syncBuf{}}, session: &ChatSession{ID: "s"}}
	if got := watched.answerWait(call); got != keepAfter || keepAfter != time.Minute {
		t.Errorf("a call that can be kept waits %s, want a minute", got)
	}
	if got := watched.answerWait(toolConfirmRequest{tool: questionCard, prompt: "Which one?"}); got != toolConfirmTimeout {
		t.Errorf("a question waits %s, want the full %s", got, toolConfirmTimeout)
	}
	if got := (&chatTurn{user: "alice", sse: &sseWriter{live: &syncBuf{}}}).answerWait(call); got != toolConfirmTimeout {
		t.Errorf("a call with no conversation to keep it in waits %s, want the full %s", got, toolConfirmTimeout)
	}
	prev := toolConfirmTimeout
	toolConfirmTimeout = 10 * time.Second
	t.Cleanup(func() { toolConfirmTimeout = prev })
	if got := watched.answerWait(call); got != toolConfirmTimeout {
		t.Errorf("a kept card waited %s, longer than the full timeout", got)
	}
}

// What the agent is told when a call is kept: to go on with the rest of the
// task, the same tool for other items included, and that only work needing
// the kept call's result waits. An agent told only to "carry on with whatever
// does not depend on it" read its next delete as depending on it and ended
// the turn, so nothing more was ever kept.
func TestAKeptCallTellsTheAgentToKeepGoing(t *testing.T) {
	_, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	prev := toolConfirmTimeout
	toolConfirmTimeout = 20 * time.Millisecond
	t.Cleanup(func() { toolConfirmTimeout = prev })
	turn := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-wren", Name: "Wren"},
		sse: &sseWriter{live: &syncBuf{}}, session: &ChatSession{ID: "s-go", AgentID: "a-wren"}}
	turn.escalateToolConfirm(toolConfirmRequest{tool: "gmail_delete_emails", prompt: "Allow gmail_delete_emails to run?",
		because: "asks", args: `{"ids":["1"]}`})
	why := turn.confirmRefusal("gmail_delete_emails")
	for _, want := range []string{"Keep going with the rest of the task", "including more gmail_delete_emails calls for other items",
		"kept the same way at once", "Only work that needs this call's result waits"} {
		if !strings.Contains(why, want) {
			t.Errorf("the kept call's note lacks %q: %q", want, why)
		}
	}
	chosen := (&chatTurn{}).queueApprovals()
	for _, want := range []string{"Keep going with the rest of the task", "including more calls of the same tool", "Only work that needs a kept call's result waits"} {
		if !strings.Contains(chosen, want) {
			t.Errorf("choosing to queue does not say %q: %q", want, chosen)
		}
	}
}

// The card that can be kept is kept after keepAfter, not after the full
// timeout: with the full timeout an hour long, it is kept at once.
func TestAKeptCardDoesNotWaitTheFullTimeout(t *testing.T) {
	_, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	prevFull, prevKeep := toolConfirmTimeout, keepAfter
	toolConfirmTimeout, keepAfter = time.Hour, 20*time.Millisecond
	t.Cleanup(func() { toolConfirmTimeout, keepAfter = prevFull, prevKeep })
	turn := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-wren", Name: "Wren"},
		sse: &sseWriter{live: &syncBuf{}}, session: &ChatSession{ID: "s-quick", AgentID: "a-wren"}}
	done := make(chan bool, 1)
	go func() {
		done <- turn.escalateToolConfirm(toolConfirmRequest{tool: "gmail_delete_emails", prompt: "Allow gmail_delete_emails to run?",
			because: "asks", args: `{"ids":["1"]}`})
	}()
	select {
	case ran := <-done:
		if ran || !turn.queuing() {
			t.Errorf("the card was not kept: ran=%v queuing=%v", ran, turn.queuing())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the card waited out the full timeout instead of being kept after keepAfter")
	}
}

// Queued mode an unanswered card started ends when the person shows they are
// there: they answer a kept card, or write in the chat, while the turn runs.
// The next call that needs approval then asks them live. Queued mode the
// agent chose is its own plan and stays.
func TestTheTurnAsksLiveAgainOnceThePersonIsThere(t *testing.T) {
	_, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	prev := toolConfirmTimeout
	toolConfirmTimeout = 20 * time.Millisecond
	t.Cleanup(func() { toolConfirmTimeout = prev })
	away := func(sid string) *chatTurn {
		q := registerInjectionQueue(sid, "alice", "a-wren")
		t.Cleanup(func() { releaseInjectionQueue(sid) })
		turn := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-wren", Name: "Wren"}, queue: q,
			sse: &sseWriter{live: &syncBuf{}}, session: &ChatSession{ID: sid, AgentID: "a-wren"}}
		turn.escalateToolConfirm(toolConfirmRequest{tool: "gmail_delete_emails", prompt: "Allow gmail_delete_emails to run?",
			because: "asks", args: `{"ids":["1"]}`})
		if !turn.queuing() || !turn.approvalsAway() {
			t.Fatal("an unanswered card did not start queued mode")
		}
		return turn
	}

	answered := away("s-answered")
	answered.queue.PushFramework(approvalWakeMarker+" The owner APPROVED the call you were waiting on.", "approved")
	answered.drainNotes()
	if answered.queuing() || answered.approvalsAway() {
		t.Error("answering a kept card left the turn queuing")
	}

	wrote := away("s-wrote")
	wrote.queue.Push("also do the archive folder")
	wrote.drainNotes()
	if wrote.queuing() || wrote.approvalsAway() {
		t.Error("writing in the chat left the turn queuing")
	}

	// Another framework note (a background result) says nothing about who is there.
	other := away("s-other")
	other.queue.PushFramework("[TASK DONE] the render finished", "done")
	other.drainNotes()
	if !other.queuing() {
		t.Error("a background result took the turn out of queued mode")
	}

	// Chosen by the agent, then a card nobody answered: the person being
	// there ends the "away" part, not the agent's own choice to queue.
	chosen := away("s-chosen")
	chosen.queueApprovals()
	chosen.queue.Push("back now")
	chosen.drainNotes()
	if chosen.approvalsAway() || !chosen.queuing() {
		t.Errorf("the agent's own choice to queue was undone: away=%v queuing=%v", chosen.approvalsAway(), chosen.queuing())
	}
}

// A call made by a run the chat sent (agents(run)) is asked in the chat and,
// unanswered, kept there for the SENT agent: its own arguments (never the
// chat agent's earlier call to the same tool), a pass that only it can use,
// what it is told says it will not be woken, and the answer wakes the chat
// that sent it, which sends it back.
func TestASentAgentsUnansweredCallIsKeptForIt(t *testing.T) {
	app, udb, _ := newTestOrchestrate(t)
	pinRootDB(t)
	prev := toolConfirmTimeout
	toolConfirmTimeout = 20 * time.Millisecond
	t.Cleanup(func() { toolConfirmTimeout = prev })
	if _, err := saveAgent(UserDB(app.DB, "alice"), AgentRecord{ID: "a-scout", Name: "Scout", Owner: "alice", OrchestratorPrompt: "p"}); err != nil {
		t.Fatal(err)
	}
	sess := &ChatSession{ID: "s-sent", AgentID: "a-wren"}
	chat := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-wren", Name: "Wren"},
		sse: &sseWriter{live: &syncBuf{}}, session: sess}
	sent := &chatTurn{user: "alice", udb: udb, agent: AgentRecord{ID: "a-scout", Name: "Scout"}}
	// The chat agent's own earlier call to the same tool, with other ids.
	chat.noteConfirming("gmail_delete_emails", map[string]any{"ids": []any{"9"}})
	sent.noteConfirming("gmail_delete_emails", map[string]any{"ids": []any{"1"}})

	confirm, refusal := chat.runConfirmActing(sent, "a-scout", &ToolSession{Username: "alice"}, func(string) bool { return true })
	if confirm("gmail_delete_emails", "ids: [1]") {
		t.Fatal("an unanswered card let the sent agent's call through")
	}
	// The chat agent's own loop is not told about a call it did not make.
	if own := chat.confirmRefusal("gmail_delete_emails"); own != "" {
		t.Errorf("the chat agent was told about a call it did not make: %q", own)
	}
	why := refusal("gmail_delete_emails")
	for _, want := range []string{"NOT RUN YET", "you will not be woken for it", "Wren is told and can send you back", "End your report"} {
		if !strings.Contains(why, want) {
			t.Errorf("the sent agent's note lacks %q: %q", want, why)
		}
	}

	bubbles := chat.drainMidTurnBubbles()
	if len(bubbles) != 1 || bubbles[0].Block["type"] != "kept_approval" {
		t.Fatalf("the sent agent's card is not kept in the chat: %+v", bubbles)
	}
	if p, _ := bubbles[0].Block["prompt"].(string); !strings.HasPrefix(p, "Scout (sent by Wren): ") {
		t.Errorf("the card does not say whose call it is: %q", p)
	}
	id, _ := bubbles[0].Block["id"].(string)
	var rec pendingApproval
	if !RootDB.Get(pendingApprovalTable, id, &rec) {
		t.Fatal("the kept card was not recorded")
	}
	if rec.AgentID != "a-scout" || rec.SentBy != "a-wren" || rec.Call != `{"ids":["1"]}` {
		t.Errorf("recorded for the wrong agent or call: agent=%q sent_by=%q call=%q", rec.AgentID, rec.SentBy, rec.Call)
	}

	sess.Messages = append(sess.Messages, bubbles...)
	if _, err := saveChatSession(udb, *sess); err != nil {
		t.Fatal(err)
	}
	// The answer wakes the chat that sent it (a live turn takes it as a note).
	q := registerInjectionQueue(sess.ID, "alice", "a-wren")
	t.Cleanup(func() { releaseInjectionQueue(sess.ID) })
	if _, err := app.answerPendingApproval("alice", id, "allow"); err != nil {
		t.Fatal(err)
	}
	var woke string
	for end := time.Now().Add(5 * time.Second); woke == "" && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		for _, n := range q.Pending() {
			woke = n.Text
		}
	}
	if !strings.Contains(woke, "Send it back to Scout") {
		t.Errorf("the chat that sent it was not woken to send it back: %q", woke)
	}
	if _, ok := takeApprovedCall("alice", "a-wren", "gmail_delete_emails", map[string]any{"ids": []any{"1"}}); ok {
		t.Error("the chat agent can use the pass for the sent agent's call")
	}
	if _, ok := takeApprovedCall("alice", "a-scout", "gmail_delete_emails", map[string]any{"ids": []any{"1"}}); !ok {
		t.Error("the sent agent has no pass for its approved call")
	}

	if got := rec.chatAgent(); got != "a-wren" {
		t.Errorf("the answer would wake %q, not the chat that sent it", got)
	}
	if got := (pendingApproval{AgentID: "a-wren"}).chatAgent(); got != "a-wren" {
		t.Errorf("a card of the chat agent's own would wake %q", got)
	}
	note := rec.sentWake(app.DB, "allow")
	for _, want := range []string{approvalWakeMarker, "APPROVED the call Scout was waiting on", "Send it back to Scout", `{"ids":["1"]}`} {
		if !strings.Contains(note.prompt, want) {
			t.Errorf("the chat's wake lacks %q: %q", want, note.prompt)
		}
	}
	if no := rec.sentWake(app.DB, "deny"); !strings.Contains(no.prompt, "DENIED the call Scout was waiting on") {
		t.Errorf("the chat is not told of the denial: %q", no.prompt)
	}
}

// agents(run) asks the chat's confirm on behalf of its own run: what the
// sent agent is told comes from that run (runConfirmActing), not from the
// chat's turn.
func TestARunsConfirmActsForTheSentAgent(t *testing.T) {
	_, turn, _ := inlineRun(t)
	target := AgentRecord{ID: "scout-id", Name: "Scout", Owner: "u"}
	sub := &chatTurn{app: turn.app, user: turn.user, udb: turn.udb, agent: target, ctx: t.Context()}
	ar := &agentsRun{t: turn, target: target, subTurn: sub, subSess: &ToolSession{Username: "u"}, subSessID: "thread-1", ctx: t.Context()}
	ar.prepareInput()
	sub.setWaitingRefusal("NOT RUN YET: kept for Scout")
	if got := ar.runRefusalFn("gmail_delete_emails"); got != "NOT RUN YET: kept for Scout" {
		t.Errorf("the run is not told what its own kept call says: %q", got)
	}
}
