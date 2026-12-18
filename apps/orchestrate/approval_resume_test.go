package orchestrate

import (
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
