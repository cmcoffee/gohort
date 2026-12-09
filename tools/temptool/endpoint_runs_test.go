package temptool

import (
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// captureVerify records every verification verdict for the test's duration.
func captureVerify(t *testing.T) *[]string {
	t.Helper()
	var got []string
	prev := ToolVerifyRecorder
	ToolVerifyRecorder = func(_ *ToolSession, name string, passed bool, _ string) {
		v := "fail"
		if passed {
			v = "pass"
		}
		got = append(got, name+":"+v)
	}
	t.Cleanup(func() { ToolVerifyRecorder = prev })
	return &got
}

// TestDirectWriteCountsAsFired is wrap-translate-post's failure on every
// build: test tells the author to make one direct call of the write, the
// author makes it and gets a 2xx, and nothing counted it, so the tool stayed
// unverified and the next test said "never fired" again. Now the direct call
// of a toolbox write verifies the tool when it was the last thing the test
// was waiting on, and a re-run of test keeps the fired write.
func TestDirectWriteCountsAsFired(t *testing.T) {
	f, sess := newFakeAPI(t, "tr")
	verdicts := captureVerify(t)
	if _, err := createGrouped(map[string]any{
		"name": "translate", "description": "d", "mode": "toolbox", "credential": "tr",
		"actions": []any{
			map[string]any{"name": "languages", "url_template": f.srv.URL + "/languages"},
			map[string]any{"name": "post", "url_template": f.srv.URL + "/translate", "method": "POST",
				"body_template": `{"text": {text}}`,
				"params":        map[string]any{"text": map[string]any{"type": "string"}}},
		},
	}, sess); err != nil {
		t.Fatalf("create: %v", err)
	}
	first, err := testGrouped(map[string]any{"name": "translate"}, sess)
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if !strings.Contains(first, "[UNPROVEN] post") || !strings.Contains(first, "still needs ONE manual live call") {
		t.Fatalf("the write should be waiting on a direct call; report:\n%s", first)
	}

	*verdicts = nil
	tt := sess.LookupTempTool("translate")
	out, err := dispatchTempTool(sess, tt, map[string]any{"action": "post", "text": "hola"})
	if err != nil || !strings.HasPrefix(out, "HTTP 201") {
		t.Fatalf("direct call: %q, %v", out, err)
	}
	if len(*verdicts) != 1 || (*verdicts)[0] != "translate:pass" {
		t.Errorf("the direct 2xx of the last unfired write must verify the tool; verdicts %v", *verdicts)
	}

	again, err := testGrouped(map[string]any{"name": "translate", "rerun": true}, sess)
	if err != nil {
		t.Fatalf("re-test: %v", err)
	}
	if !strings.Contains(again, "counted as fired") || !strings.Contains(again, "Tool verified") {
		t.Errorf("a re-run must keep the earlier direct 2xx; report:\n%s", again)
	}

	// An edit to the write makes it a different endpoint: it has to fire again.
	if _, err := updateGrouped(map[string]any{"name": "translate", "actions": []any{
		map[string]any{"name": "post", "body_template": `{"q": {text}}`},
	}}, sess); err != nil {
		t.Fatalf("update: %v", err)
	}
	edited, err := testGrouped(map[string]any{"name": "translate"}, sess)
	if err != nil {
		t.Fatalf("test after edit: %v", err)
	}
	if strings.Contains(edited, "counted as fired") {
		t.Errorf("an edited write must not inherit the old fire; report:\n%s", edited)
	}
}

// A test that leaves a read unprobed as well as writes unfired still counts
// each direct write down where report_build_gaps reads it, and says so once
// every write has fired, rather than repeating "never fired" for writes that
// answered 2xx. The tool is not verified until the read is proven too; a
// test re-run then keeps the fired writes and verifies it.
func TestDirectWritesCountDownWhenAReadIsOpenToo(t *testing.T) {
	f, sess := newFakeAPI(t, "todo")
	var reasons []string
	prev := ToolVerifyRecorder
	ToolVerifyRecorder = func(_ *ToolSession, name string, passed bool, reason string) {
		if passed {
			reason = "PASS"
		}
		reasons = append(reasons, reason)
	}
	t.Cleanup(func() { ToolVerifyRecorder = prev })
	if _, err := createGrouped(map[string]any{
		"name": "todo", "description": "d", "mode": "toolbox", "credential": "todo",
		"actions": []any{
			map[string]any{"name": "get_task", "url_template": f.srv.URL + "/tasks/{id}",
				"params": map[string]any{"id": map[string]any{"type": "string"}}},
			map[string]any{"name": "add", "url_template": f.srv.URL + "/tasks", "method": "POST", "body_template": `{"t": 1}`},
			map[string]any{"name": "close", "url_template": f.srv.URL + "/close", "method": "POST", "body_template": `{"t": 2}`},
		},
	}, sess); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := testGrouped(map[string]any{"name": "todo"}, sess); err != nil {
		t.Fatal(err)
	}
	if len(reasons) != 1 || !strings.HasPrefix(reasons[0], "2 write endpoint(s) never fired") || !strings.Contains(reasons[0], "also 1 read endpoint(s) never live-probed") || !strings.Contains(reasons[0], "someone else's content or account, which is left unverified") {
		t.Fatalf("after the test: %q", reasons)
	}
	tt := sess.LookupTempTool("todo")
	call := func(action string) {
		t.Helper()
		reasons = nil
		if out, err := dispatchTempTool(sess, tt, map[string]any{"action": action}); err != nil || !strings.HasPrefix(out, "HTTP 201") {
			t.Fatalf("%s: %q %v", action, out, err)
		}
	}
	call("add")
	if len(reasons) != 1 || !strings.HasPrefix(reasons[0], "1 write endpoint(s) never fired") || !strings.Contains(reasons[0], "read endpoint(s) never live-probed") {
		t.Errorf("after one write: %q", reasons)
	}
	call("close")
	if len(reasons) != 1 || !strings.HasPrefix(reasons[0], "every write endpoint has fired; still open: 1 read endpoint(s) never live-probed") {
		t.Errorf("after both writes, with the read still open: %q", reasons)
	}
	reasons = nil
	call("close") // a write fired again is not counted twice
	if len(reasons) != 0 {
		t.Errorf("a repeated write recorded a verdict: %q", reasons)
	}
	reasons = nil
	out, err := testGrouped(map[string]any{"name": "todo", "rerun": true, "cases": []any{map[string]any{"action": "get_task", "args": map[string]any{"id": "7"}}}}, sess)
	if err != nil || !strings.Contains(out, "Tool verified") || strings.Count(out, "counted as fired") != 2 {
		t.Errorf("a re-run with the read probed:\n%s %v", out, err)
	}
	if len(reasons) == 0 || reasons[len(reasons)-1] != "PASS" {
		t.Errorf("verdicts on the re-run: %q", reasons)
	}
}

// A write's 2xx is kept by the request it made, past a restart and past an
// edit that leaves the request alone, a description say: the tool's own use
// proves it, and a Builder fixing descriptions is not sent to fire every
// write again (one voted on and followed strangers to clear that). An edit
// to the request is a different write with no proof. The report says where
// the proof came from, and tells the author not to fire a write that acts
// on someone else.
func TestAWriteStaysProvenWhileItsRequestIsUnchanged(t *testing.T) {
	f, sess := newFakeAPI(t, "board")
	if _, err := createGrouped(map[string]any{
		"name": "board", "description": "d", "mode": "toolbox", "credential": "board",
		"actions": []any{
			map[string]any{"name": "post", "description": "Post a note.", "url_template": f.srv.URL + "/notes", "method": "POST", "body_template": `{"n": 1}`},
			map[string]any{"name": "vote", "description": "Vote on a note.", "url_template": f.srv.URL + "/votes", "method": "POST", "body_template": `{"v": 1}`},
		},
	}, sess); err != nil {
		t.Fatalf("create: %v", err)
	}
	// Everyday use, no test: the post answers 201.
	if out, err := dispatchTempTool(sess, sess.LookupTempTool("board"), map[string]any{"action": "post"}); err != nil || !strings.HasPrefix(out, "HTTP 201") {
		t.Fatalf("post: %q %v", out, err)
	}
	// A restart forgets the runs; the proof is kept.
	endpointRunsMu.Lock()
	endpointRuns = map[string]endpointRun{}
	endpointRunsMu.Unlock()
	if _, err := updateGrouped(map[string]any{"name": "board", "actions": []any{
		map[string]any{"name": "post", "description": "Post a note to the board."},
	}}, sess); err != nil {
		t.Fatalf("description edit: %v", err)
	}
	out, err := testGrouped(map[string]any{"name": "board"}, sess)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "answered a real POST call with this same request on") || !strings.Contains(out, "1 write endpoint still needs") {
		t.Errorf("after a description edit, the post should stay proven and only the vote wait:\n%s", out)
	}
	if !strings.Contains(out, "acts on someone else's content or account") || !strings.Contains(out, "Leave it unverified and say so") {
		t.Errorf("the report must say not to fire a write that acts on someone else:\n%s", out)
	}
	if _, err := updateGrouped(map[string]any{"name": "board", "actions": []any{
		map[string]any{"name": "post", "body_template": `{"n": 2}`},
	}}, sess); err != nil {
		t.Fatalf("request edit: %v", err)
	}
	out, err = testGrouped(map[string]any{"name": "board"}, sess)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "counted as fired") || !strings.Contains(out, "2 write endpoints still need") {
		t.Errorf("an edited request must fire again:\n%s", out)
	}
}

// TestPipedAPICallVerifies: an api tool whose response_pipe replaces the
// status line could never be verified by a direct call, since its output no
// longer says whether the call succeeded. Dispatch now reads the status first.
func TestPipedAPICallVerifies(t *testing.T) {
	sess := newTestSession()
	verdicts := captureVerify(t)
	tt := &TempTool{Name: "post_it", Mode: TempToolModeAPI, CommandTemplate: "https://x.test/p", Method: "POST", ResponsePipe: "jq .id"}
	noteEndpointStatus(sess, tt, "HTTP 201 Created")
	recordCleanRun(sess, tt, "42", nil)
	if len(*verdicts) != 1 || (*verdicts)[0] != "post_it:pass" {
		t.Errorf("a piped call that answered 2xx must verify; verdicts %v", *verdicts)
	}
	*verdicts = nil
	noteEndpointStatus(sess, tt, "HTTP 500 Internal Server Error")
	recordCleanRun(sess, tt, "", nil)
	if len(*verdicts) != 0 {
		t.Errorf("a piped call that answered 500 must not verify; verdicts %v", *verdicts)
	}
}

// TestUnprobedReadNotVerified: a read endpoint test could not call (no value
// for a required param) used to show [PASS] with a note, and the run could
// end "all endpoints passed. Tool verified." It is UNPROVEN now, with the
// case to pass spelled out.
func TestUnprobedReadNotVerified(t *testing.T) {
	f, sess := newFakeAPI(t, "itemsvc")
	verdicts := captureVerify(t)
	if _, err := createGrouped(map[string]any{
		"name": "items", "description": "d", "mode": "toolbox", "credential": "itemsvc",
		"actions": []any{map[string]any{
			"name": "get_item", "url_template": f.srv.URL + "/items/{id}",
			"params": map[string]any{"id": map[string]any{"type": "string"}},
		}},
	}, sess); err != nil {
		t.Fatalf("create: %v", err)
	}
	report, err := testGrouped(map[string]any{"name": "items"}, sess)
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if !strings.Contains(report, "[UNPROVEN] get_item") || strings.Contains(report, "Tool verified") {
		t.Errorf("an unprobed read must not pass or verify; report:\n%s", report)
	}
	if !strings.Contains(report, `cases=[{action:"get_item", args:{id:"<id>"}}]`) {
		t.Errorf("the line must say what to pass to probe it; report:\n%s", report)
	}
	for _, v := range *verdicts {
		if v == "items:pass" {
			t.Errorf("recorded as verified: %v", *verdicts)
		}
	}
}

// TestGetBuiltinTool: get on a framework tool said "no tool found", which
// sent the model looking for it in every pool. It is named as a built-in.
func TestGetBuiltinTool(t *testing.T) {
	RegisterReservedToolName("create_standing_agent")
	out, err := getGrouped(map[string]any{"name": "create_standing_agent"}, newTestSession())
	if err != nil {
		t.Fatalf("get of a built-in must answer, not error: %v", err)
	}
	if !strings.Contains(out, "built-in framework tool") || !strings.Contains(out, "Call it directly") {
		t.Errorf("got %q", out)
	}
}

// A tool's waiting writes go with the runs they wait on: a set nobody came
// back to is dropped after endpointRunTTL, like a recorded run.
func TestWaitingWritesArePrunedWithTheRuns(t *testing.T) {
	sess := &ToolSession{Username: "prune-owner"}
	setUnfiredWrites(sess, "todo", []string{"todo.create_task"}, "")
	key := endpointRunKey(sess, "todo")
	endpointRunsMu.Lock()
	u := unfiredWrites[key]
	u.at = time.Now().Add(-endpointRunTTL - time.Minute)
	unfiredWrites[key] = u
	endpointRuns[endpointRunKey(sess, "old")] = endpointRun{at: time.Now().Add(-endpointRunTTL - time.Minute)}
	pruneEndpointRuns(time.Now())
	_, waiting := unfiredWrites[key]
	_, run := endpointRuns[endpointRunKey(sess, "old")]
	endpointRunsMu.Unlock()
	if waiting || run {
		t.Fatalf("stale entries kept: waiting %v, run %v", waiting, run)
	}
}

// What a direct call cannot settle is named, each kind of open read, so the
// verdict counted down by direct writes keeps saying what is left.
func TestWhatIsOpenBesidesWritesIsNamed(t *testing.T) {
	tc := &toolTest{gatedManual: 1, emptyRead: 2, unprobedRead: 3}
	want := "1 read endpoint(s) needing a confirmed call, 2 read endpoint(s) that returned no records, 3 read endpoint(s) never live-probed"
	if got := tc.openBesidesWrites(); got != want {
		t.Errorf("got %q", got)
	}
	if got := (&toolTest{writeManual: 2}).openBesidesWrites(); got != "" {
		t.Errorf("only writes open: %q", got)
	}
}

// Only a write's 2xx is kept, and the same request kept again is not
// rewritten: a write called all day costs a read, not a write, per call.
func TestOnlyAWritesProofIsKeptAndOnlyOnce(t *testing.T) {
	sess := &ToolSession{Username: "proof-owner", DB: &DBase{Store: kvlite.MemStore()}}
	read := &TempTool{Name: "notes.list", Mode: TempToolModeAPI, CommandTemplate: "https://x.test/notes", Method: "GET"}
	noteEndpointStatus(sess, read, "HTTP 200 OK")
	if sess.DB.Get(writeProofTable, endpointRunKey(sess, read.Name), &writeProof{}) {
		t.Error("a read's 2xx was kept as a write proof")
	}
	write := &TempTool{Name: "notes.add", Mode: TempToolModeAPI, CommandTemplate: "https://x.test/notes", Method: "POST"}
	first := time.Now().Add(-time.Hour)
	keepWriteProof(sess, write, first)
	keepWriteProof(sess, write, time.Now())
	if at, ok := writeProven(sess, *write); !ok || !at.Equal(first) {
		t.Errorf("the same request was kept again: %v %v", at, ok)
	}
	if _, ok := writeProven(sess, TempTool{Name: "notes.add", Mode: TempToolModeAPI, CommandTemplate: "https://x.test/notes", Method: "PUT"}); ok {
		t.Error("a different request counted as proven")
	}
}

// The proof is kept where the owner's tools are, the root store, so it holds
// in every session the tool is used from, not only the one that fired it.
func TestAWritesProofHoldsAcrossSessions(t *testing.T) {
	withMemRootDB(t)
	write := &TempTool{Name: "notes.add", Mode: TempToolModeAPI, CommandTemplate: "https://x.test/notes", Method: "POST"}
	one := &ToolSession{Username: "proof-owner", DB: &DBase{Store: kvlite.MemStore()}}
	two := &ToolSession{Username: "proof-owner", DB: &DBase{Store: kvlite.MemStore()}}
	keepWriteProof(one, write, time.Now())
	if _, ok := writeProven(two, *write); !ok {
		t.Error("a write proven in one session is unproven in another")
	}
}
