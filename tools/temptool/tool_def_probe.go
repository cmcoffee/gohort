package temptool

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/buildledger"
	"github.com/cmcoffee/gohort/core/toolnote"
)

// testGrouped verifies an api/toolbox tool end-to-end BEFORE it ships:
// it render- and JSON-validates every endpoint's body, checks that every
// required param is actually SENT somewhere (the #1 authoring bug —
// a POST param that lands in neither url_template nor body_template, so
// the API 400s with "field must be a string"), compile-checks every
// response_pipe, live-probes READ endpoints for a 2xx (running the pipe
// against the REAL body), and render-validates WRITE endpoints without
// firing them. Returns a per-endpoint PASS/FAIL report the author acts on.
func testGrouped(args map[string]any, sess *ToolSession) (string, error) {
	name := strings.TrimSpace(StringArg(args, "name"))
	if name == "" {
		return "", fmt.Errorf("name is required: the api/toolbox tool to verify")
	}
	// A test runs the tool, so whatever may not change it may not run it.
	if msg := toolEditRefused(sess, name, nil); msg != "" {
		return msg, nil
	}
	tt, ok := loadExistingToolRecord(sess, name)
	if !ok {
		return "", fmt.Errorf("no tool named %q: use action=\"list\" to see what exists", name)
	}
	cases, err := testCasesArg(args, effectiveTempToolMode(tt) == TempToolModeToolbox)
	if err != nil {
		return "", err
	}
	if cases != nil {
		// A copy, so the caller's args are not rewritten under it.
		withCases := make(map[string]any, len(args)+1)
		for k, v := range args {
			withCases[k] = v
		}
		withCases["cases"] = cases
		args = withCases
	}
	fp := toolTestFingerprint(tt, args["cases"])
	if !BoolArg(args, "rerun") {
		if prev, seen := recentToolTest(sess, name, fp); seen {
			return prev, nil
		}
	}
	if n := failedTestsThisTurn(sess, name); n >= maxFailedTestsPerTurn {
		// Nothing ran, so nothing here came from outside: the framework's
		// own words, unfenced.
		return MarkFrameworkResult(fmt.Sprintf("NOT RUN: the test of %s has failed %d times this turn, and each try costs a full round of this conversation plus, for a live run, a call to the service. Stop here: tell the user plainly what is failing, what you changed each time, and what you would try next, and ask whether to keep going. Their answer starts a new turn, where the test runs again; go on by fixing the one step that fails on its own, against a saved response in the workspace, before testing the whole tool.", name, n)), nil
	}
	out, err := runToolTest(tt, args, sess)
	if err == nil {
		rememberToolTest(sess, name, fp, out)
	}
	noteTestOutcome(sess, name, err != nil || strings.Contains(out, "RESULT: FAILED") || strings.Contains(out, "endpoint(s) FAILED"))
	return out, err
}

// recordTestOutcome puts a test run in the build ledger, beside the session
// standing RecordToolVerification keeps. The two answer different questions:
// the standing is what this tool is NOW, replaced on every run; the ledger
// keeps every run, so how many it took to get green survives the pass. A
// repeat served from the test cache is not a run and never reaches here.
func recordTestOutcome(sess *ToolSession, name string, v buildledger.Verdict, classes []string, detail string) {
	recordToolOutcome(sess, name, "tool_def test", v, classes, detail)
}

// recordToolOutcome is recordTestOutcome with the source named, for a verdict
// that did not come from a test run: a direct call that fired the last write
// a test left waiting is a pass the graders have to see too.
func recordToolOutcome(sess *ToolSession, name, via string, v buildledger.Verdict, classes []string, detail string) {
	if sess == nil {
		return
	}
	buildledger.Record(buildledger.Outcome{
		Owner:   sessUser(sess),
		Session: sess.ChatSessionID,
		Agent:   sess.AgentID,
		Kind:    buildledger.KindTool,
		Target:  name,
		Via:     via,
		Verdict: v,
		Classes: classes,
		Detail:  detail,
	})
}

// maxFailedTestsPerTurn is how many failed tests of one tool a turn may run
// before the author has to stop and ask. Observed: an author cycled update
// then test on a broken music tool, each test a five-minute timeout and every
// round ~45k tokens, with nothing new learned between tries.
const maxFailedTestsPerTurn = 3

// failedTests counts failed tests per turn (the ToolSession, which each turn
// builds afresh) and tool. A pass clears the count.
var (
	failedTestsMu sync.Mutex
	failedTests   = map[*ToolSession]map[string]int{}
	failedTestsAt = map[*ToolSession]time.Time{}
)

func failedTestsThisTurn(sess *ToolSession, name string) int {
	failedTestsMu.Lock()
	defer failedTestsMu.Unlock()
	return failedTests[sess][name]
}

func noteTestOutcome(sess *ToolSession, name string, failed bool) {
	failedTestsMu.Lock()
	defer failedTestsMu.Unlock()
	for s, at := range failedTestsAt {
		if time.Since(at) > time.Hour {
			delete(failedTests, s)
			delete(failedTestsAt, s)
		}
	}
	if failedTests[sess] == nil {
		failedTests[sess] = map[string]int{}
	}
	failedTestsAt[sess] = time.Now()
	if failed {
		failedTests[sess][name]++
	} else {
		delete(failedTests[sess], name)
	}
}

// runToolTest is the test itself, for a tool already resolved.
func runToolTest(tt TempTool, args map[string]any, sess *ToolSession) (string, error) {
	tc := &toolTest{tt: tt, args: args, sess: sess}
	if !tc.flatten() {
		return tc.ret, tc.retErr
	}
	tc.prepare()
	tc.checkEndpoints()
	tc.verdict()
	return tc.ret, tc.retErr
}

// toolTest is one tool_def test of an api or toolbox tool: its endpoints, the
// cases, what the run may do (the network, a tool that asks first), the
// report and its tallies. Each field is a local of runToolTest, which is now
// the order of the phases.
type toolTest struct {
	tt   TempTool
	args map[string]any
	sess *ToolSession

	name         string
	endpoints    []TempToolAction
	cases        map[string]map[string]any
	netOK        bool
	gated        bool
	b            strings.Builder
	failCount    int
	writeManual  int
	emptyRead    int
	gatedManual  int
	unprobedRead int
	// The failure kinds this run found, for the build ledger. One token per
	// kind of check, never the endpoint's own words.
	failClasses []string
	// Dispatch names of the writes this run could not count as fired, for
	// noteEndpointStatus to settle when a direct call fires them.
	unfired  []string
	badCases int

	// ret and retErr are what the test hands back, parked by exit.
	ret    string
	retErr error
}

// exit records what an early return hands back and tells the driver to take
// it.
func (tc *toolTest) exit(out string, err error) bool {
	tc.ret, tc.retErr = out, err
	return false
}

func (tc *toolTest) flatten() bool {
	tt := tc.tt
	args := tc.args
	sess := tc.sess
	tc.name = tt.Name

	// Flatten to a uniform endpoint list. A single api tool becomes one
	// synthetic endpoint; a toolbox contributes each of its actions.
	//
	// Mode is resolved through effectiveTempToolMode, NOT read raw: shell
	// tools are stored with Mode=="" (the legacy spelling — see
	// createGrouped and add_tool), so a raw `case TempToolModeAPI, ""`
	// swept every shell tool into the api path and "verified" it by
	// HTTP-GETting its command_template. That produced the nonsense
	// `unsupported protocol scheme ""` verdict on a working script and
	// sent the authoring model editing command_template in a loop trying
	// to make a python3 invocation look like a URL.
	switch effectiveTempToolMode(tt) {
	case TempToolModeToolbox:
		tc.endpoints = tt.Actions
	case TempToolModeShell:
		return tc.exit(testShellTool(tt, args, sess))
	case TempToolModeAPI:
		if strings.TrimSpace(tt.CommandTemplate) == "" {
			return tc.exit("", fmt.Errorf("tool %q has no url_template: nothing to probe", tc.name))
		}
		tc.endpoints = []TempToolAction{{
			Name: tc.name, Params: tt.Params, Required: tt.Required,
			URLTemplate: tt.CommandTemplate, Method: tt.Method,
			BodyTemplate: tt.BodyTemplate, ContentType: tt.ContentType,
			Headers:      tt.Headers,
			ResponsePipe: tt.ResponsePipe, ResponseExtract: tt.ResponseExtract,
		}}
	default:
		return tc.exit("", fmt.Errorf("tool %q is mode=%q: test verifies shell, api and toolbox tools. For a %s tool, exercise it by calling it directly with real args", tc.name, tt.Mode, tt.Mode))
	}
	if len(tc.endpoints) == 0 {
		return tc.exit("", fmt.Errorf("tool %q has no endpoints to test", tc.name))
	}
	return true
}

func (tc *toolTest) prepare() {
	tt := tc.tt
	args := tc.args
	sess := tc.sess
	tc.cases = parseTestCases(args["cases"])

	// Private mode / a blocked network connector means the offline checks
	// (param wiring, body render, pipe compile) still run, but live read
	// probes can't — degrade gracefully to offline-only rather than
	// reporting a spurious "live probe errored" on every read endpoint.
	tc.netOK = sess.NetworkAllowed()
	// A tool that asks before each call is not fired by test either: the ask
	// lives in the agent loop's gate on the tool's OWN name, and test calls it
	// from inside tool_def, which asks nobody. Firing it here ran a gated tool
	// (and, on an unattended fire, one the owner had blocked) with no consent.
	tc.gated = tempToolNeedsConfirm(&tt, sessUser(sess))

	fmt.Fprintf(&tc.b, "Verification report for %q (%d endpoint(s)):\n\n", tc.name, len(tc.endpoints))
	if !tc.netOK {
		tc.b.WriteString("(network is blocked this turn: running OFFLINE checks only; read endpoints are not live-probed.)\n\n")
	}
	tc.failCount, tc.writeManual, tc.emptyRead, tc.gatedManual, tc.unprobedRead = 0, 0, 0, 0, 0
	// A case naming no endpoint was dropped without a word, so the endpoint
	// it was written for ran with no case at all and the author read that as
	// covered. Say so, and fail the run: what the case was meant to test
	// never ran.
	tc.badCases = 0
	{
		known := make(map[string]bool, len(tc.endpoints))
		var names []string
		for _, ep := range tc.endpoints {
			known[strings.ToLower(ep.Name)] = true
			names = append(names, ep.Name)
		}
		var stray []string
		for key := range tc.cases {
			if key != "" && !known[key] {
				stray = append(stray, key)
			}
		}
		sort.Strings(stray)
		for _, key := range stray {
			fmt.Fprintf(&tc.b, "[FAIL] case action=%q: this tool has no endpoint by that name, so the case never ran. Endpoints: %s.\n\n", key, strings.Join(names, ", "))
			tc.failClasses = append(tc.failClasses, "case-unknown-action")
			tc.badCases++
		}
	}
}

func (tc *toolTest) checkEndpoints() {
	for _, ep := range tc.endpoints {
		tc.checkEndpoint(ep)
	}
}

// checkEndpoint runs the checks on one endpoint and writes its verdict.
func (tc *toolTest) checkEndpoint(ep TempToolAction) {
	ec := &endpointCheck{tc: tc, ep: ep}
	ec.classify()
	ec.caseArgs()
	ec.checkSent()
	ec.checkBody()
	ec.checkPipe()
	ec.probeRead()
	ec.report()
}

// endpointCheck is the test of one endpoint: how it is called, the case it
// runs with, the report lines its checks write, and whether any failed or
// went unproven. Each field is a local of checkEndpoint, which is now the
// order of the checks.
type endpointCheck struct {
	tc *toolTest
	ep TempToolAction

	method     string
	isRead     bool
	sample     map[string]any
	labeled    bool
	lines      []string
	epFail     bool
	epUnproven bool
	badCase    bool
}

func (ec *endpointCheck) classify() {
	tc := ec.tc
	ep := ec.ep
	tt := ec.tc.tt
	ec.method = strings.ToUpper(strings.TrimSpace(ep.Method))
	if ec.method == "" {
		ec.method = "GET"
	}
	// GET/HEAD and the read-only WebDAV query methods (REPORT, PROPFIND,
	// SEARCH — RFC 3253/4918) are safe to live-fire: they QUERY, never
	// mutate. A CalDAV list_events is a REPORT; without this it was
	// misclassified as a write, so verify refused to fire it and the model
	// punted a manual call to the user for a plain read.
	ec.isRead = ec.method == "GET" || ec.method == "HEAD" || ec.method == "REPORT" || ec.method == "PROPFIND" || ec.method == "SEARCH"
	ec.sample, ec.labeled = tc.cases[strings.ToLower(ep.Name)]
	if ec.sample == nil {
		// Unlabeled case: meant for this endpoint when the tool is a
		// single api tool, shared by every action of a toolbox.
		ec.sample = tc.cases[""]
		ec.labeled = ec.sample != nil && len(tc.endpoints) == 1 && effectiveTempToolMode(tt) != TempToolModeToolbox
	}
}

func (ec *endpointCheck) fail(class, f string, a ...any) {
	tc := ec.tc
	ec.lines = append(ec.lines, "FAIL  "+fmt.Sprintf(f, a...))
	ec.epFail = true
	tc.failClasses = append(tc.failClasses, class)
}

func (ec *endpointCheck) pass(f string, a ...any) {
	ec.lines = append(ec.lines, "ok    "+fmt.Sprintf(f, a...))
}

func (ec *endpointCheck) note(f string, a ...any) {
	ec.lines = append(ec.lines, "note  "+fmt.Sprintf(f, a...))
}

func (ec *endpointCheck) caseArgs() {
	ep := ec.ep
	ec.epFail, ec.epUnproven = false, false
	// A case arg this endpoint does not declare never reaches the call:
	// substitution only fills declared params. An optional param spelled
	// wrong in a case was therefore just absent, the probe ran without
	// it, and the endpoint PASSed with the value the author meant to test
	// never sent. Fail the case and name the param it was probably meant
	// to be. A shared unlabeled case on a toolbox is exempt: it is not
	// written for any one action.
	ec.badCase = false
	if ec.labeled {
		nearest := &GroupedToolAction{Params: ep.Params}
		var keys []string
		for k := range ec.sample {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if _, declared := lookupParamCI(ep.Params, k); declared {
				continue
			}
			ec.badCase = true
			hint := "."
			if near := nearest.NearestParamName(k); near != "" {
				hint = fmt.Sprintf(": did you mean %q?", near)
			}
			ec.fail("case-unknown-arg", "case arg %q is not a param of %s%s Declared: %s. Nothing was sent for this case; fix the case and re-run.", k, ep.Name, hint, strings.Join(sortedParamNames(ep.Params), ", "))
		}
	}
	// Declared defaults fill what the case leaves out, as dispatch fills
	// them for a real call, so the probe sends what the tool will send.
	ec.sample = withParamDefaults(ec.sample, ep.Params)
}

func (ec *endpointCheck) checkSent() {
	ep := ec.ep
	// A. Every required param must be SENT somewhere. This is the
	//    deterministic, offline catch for the "content must be a
	//    string" class: a required param referenced in neither the
	//    url_template nor the body_template never reaches the API.
	var unref []string
	for _, r := range ep.Required {
		if !templateReferences(ep.URLTemplate, r) && !templateReferences(ep.BodyTemplate, r) {
			unref = append(unref, r)
		}
	}
	if len(unref) > 0 {
		if ep.BodyTemplate == "" && !ec.isRead {
			ec.fail("unsent-param", "required param(s) %v are sent NOWHERE: this %s action has no body_template, so the API never receives them (the exact cause of a 400 like \"content must be a string\"). Add a body_template, e.g. {\"content\": {content}}.", unref, ec.method)
		} else {
			ec.fail("unsent-param", "required param(s) %v appear in neither url_template nor body_template: the API will never receive them.", unref)
		}
	} else {
		ec.pass("all required params are wired into the url/body templates")
	}
}

func (ec *endpointCheck) checkBody() {
	ep := ec.ep
	tt := ec.tc.tt
	// B. Body template renders with the sample args. A non-JSON
	// content_type (application/xml for CalDAV/SOAP) switches to RAW
	// substitution + no JSON validation — mirroring the dispatch path,
	// so an XML PROPFIND/REPORT body doesn't fail verify as "invalid
	// JSON". content_type is a tool-level field (toolbox actions are
	// JSON-only today), so it applies to the single-endpoint api case.
	if ep.BodyTemplate != "" {
		// Per-action content_type wins (toolbox actions each carry their own);
		// fall back to the tool-level one for a single api tool.
		epCT := ep.ContentType
		if epCT == "" {
			epCT = tt.ContentType
		}
		rawBody := epCT != "" && !isJSONContentType(epCT)
		if ec.badCase {
			// Reported above; rendering without the misnamed arg proves nothing.
		} else if coversRequired(ec.sample, ep.Required) {
			if rawBody {
				if _, err := substituteRaw(ep.BodyTemplate, ep.Params, ep.Required, ec.sample); err != nil {
					ec.fail("body-render", "body_template render failed: %v", err)
				} else {
					ec.pass("body_template renders (raw, %s: no JSON validation)", epCT)
				}
			} else if body, err := substituteJSON(ep.BodyTemplate, ep.Params, ep.Required, ec.sample); err != nil {
				ec.fail("body-render", "body_template render failed: %v", err)
			} else if jerr := json.Unmarshal([]byte(body), new(any)); jerr != nil {
				ec.fail("body-invalid-json", "body_template produced INVALID JSON: %v, rendered body: %s. (For an XML/non-JSON API set content_type, e.g. \"application/xml\", so the body is sent RAW.)", jerr, oneLine(body, 200))
			} else {
				ec.pass("body_template renders valid JSON")
			}
		} else {
			ec.note("body_template not render-checked: no sample args covering required %v (pass a case)", ep.Required)
		}
	}
}

func (ec *endpointCheck) checkPipe() {
	ep := ec.ep
	sess := ec.tc.sess
	// C. response_pipe compiles (catches a broken jq/awk filter).
	if ep.ResponsePipe != "" {
		if serr := pipeCompileError(ep.ResponsePipe, sess, pipeEnv(ec.sample)); serr != "" {
			ec.fail("pipe-compile", "response_pipe has a syntax/compile error: %s", serr)
		} else {
			ec.pass("response_pipe compiles")
		}
	}
}

func (ec *endpointCheck) probeRead() {
	tc := ec.tc
	ep := ec.ep
	tt := ec.tc.tt
	sess := ec.tc.sess
	// D. READ endpoints: real call + assert 2xx + run pipe on the
	//    real body. WRITE endpoints are never auto-fired.
	if ec.isRead {
		switch {
		case ec.badCase:
			// Reported above. Probing without the misnamed arg is the
			// false PASS this check exists to stop.
		case !tc.netOK:
			ec.note("read endpoint NOT live-probed: network is blocked this turn (private mode); offline checks only")
			tc.unprobedRead++
			ec.epUnproven = true
		case tc.gated:
			ec.note("read endpoint NOT live-probed: this tool asks for confirmation before each call, and test does not fire it past that. Call %s directly once so the confirmation applies: a 2xx from that call counts as verified.", tt.Name)
			tc.gatedManual++
			ec.epUnproven = true
		case coversRequired(ec.sample, ep.Required):
			status, body, derr := liveProbe(sess, tt.Credential, ep, ec.sample)
			switch {
			case derr != nil:
				ec.fail("live-error", "live probe errored: %v. Sent: %s", derr, probeRequestLine(tt.Credential, ep, ec.sample))
				noteProbeStatus(sess, endpointTool(tt, ep), false)
			case !isStatus2xx(status):
				ec.fail("live-status", "live call returned %q (want 2xx), body: %s. Sent: %s", status, oneLine(body, 200), probeRequestLine(tt.Credential, ep, ec.sample))
				noteProbeStatus(sess, endpointTool(tt, ep), false)
			default:
				// The body rides on the PASS line as it does on a FAIL: the
				// author was asked for these results and had only a status
				// to show the user.
				if excerpt := oneLine(body, 300); excerpt != "" {
					ec.pass("live %s returned %q: %s", ec.method, status, excerpt)
				} else {
					ec.pass("live %s returned %q", ec.method, status)
				}
				if ep.ResponsePipe != "" {
					piped, perr := runPipeAgainst(ep.ResponsePipe, body, sess, pipeEnv(ec.sample))
					switch {
					case perr != "":
						ec.fail("pipe-shape", "response_pipe failed on the REAL response body (shape mismatch: e.g. the filter expects .posts[] but the body is a bare array): %s", perr)
					case pipeOutputEmpty(piped) && !emptyResultBody(body, ep):
						// A jq path that names nothing runs clean and prints
						// null, so "runs clean" passed a pipe that hands the
						// caller nothing from a body full of data.
						ec.fail("pipe-empty", "response_pipe produced null (or nothing) from the real response: the path probably does not match its shape. Raw body: %s", oneLine(body, 300))
					default:
						ec.pass("response_pipe runs clean on the real response")
					}
				}
				if !ec.epFail {
					noteProbeStatus(sess, endpointTool(tt, ep), true)
				}
				// A 2xx that carried NO records is the single most
				// misleading result this action can produce. It proves the
				// request was well-formed and says NOTHING about whether the
				// query is right — and it is exactly what a CalDAV REPORT
				// missing its Depth header returns (an empty 207
				// multistatus). Reported live: "all endpoints passed, tool
				// verified" on a list tool that could never return an event,
				// while the user was saying it didn't work.
				//
				// Not a FAIL — an empty collection is a legitimate state for
				// a fresh account — but it must never read as proof the tool
				// returns data.
				if emptyResultBody(body, ep) {
					ec.note("live call returned 2xx but ZERO records: this proves the request is well-formed, NOT that the query is right. If you expected data: check the filter/date-range, and for WebDAV/CalDAV check headers (a REPORT/PROPFIND without \"Depth\": \"1\" matches nothing and returns exactly this). Confirm against data you know exists before calling it done.")
					tc.emptyRead++
				}
			}
		default:
			// A read that answered 2xx for this same definition, on an
			// earlier probe or a direct call, stays proven: a test whose
			// cases cover another action says nothing new about it.
			if at, ok, probe := endpointAnswered(sess, endpointTool(tt, ep)); ok {
				from := "a direct call"
				if probe {
					from = "an earlier probe"
				}
				ec.pass("read endpoint answered %s with a 2xx at %s for this same definition: kept from %s (pass a case to probe it again)", ec.method, at.Format("15:04:05"), from)
				break
			}
			// Not a PASS: nothing proved this endpoint works, and a
			// toolbox whose reads all went unprobed used to come out
			// "all endpoints passed. Tool verified."
			ec.note("read endpoint NOT live-probed: no value for required %v. To probe it, pass cases=[{%sargs:{%s}}] with real values.", ep.Required, caseActionPrefix(tt, ep), sampleArgsHint(ep.Required))
			tc.unprobedRead++
			ec.epUnproven = true
		}
	} else if at, fired, kept := endpointFired(sess, endpointTool(tt, ep)); fired {
		// A real call already answered 2xx, and the endpoint is the
		// same one since. Re-running test used to set it back to
		// "never fired", and so did any edit of the tool.
		if kept {
			ec.pass("write endpoint answered a real %s call with this same request on %s: counted as fired", ec.method, at.Format("2006-01-02 15:04"))
		} else {
			ec.pass("write endpoint answered a direct %s call with a 2xx at %s: counted as fired", ec.method, at.Format("15:04:05"))
		}
	} else {
		ec.note("write endpoint NOT auto-fired: make ONE manual %s call and confirm a 2xx before calling this done", ec.method)
		tc.writeManual++
		ec.epUnproven = true
		tc.unfired = append(tc.unfired, endpointTool(tt, ep).Name)
	}
}

// openBesidesWrites names what the test left unproven other than writes
// waiting on a direct call, "" when nothing: what a direct call cannot settle.
func (tc *toolTest) openBesidesWrites() string {
	var parts []string
	if tc.gatedManual > 0 {
		parts = append(parts, fmt.Sprintf("%d read endpoint(s) needing a confirmed call", tc.gatedManual))
	}
	if tc.emptyRead > 0 {
		parts = append(parts, fmt.Sprintf("%d read endpoint(s) that returned no records", tc.emptyRead))
	}
	if tc.unprobedRead > 0 {
		parts = append(parts, fmt.Sprintf("%d read endpoint(s) never live-probed", tc.unprobedRead))
	}
	return strings.Join(parts, ", ")
}

func (ec *endpointCheck) report() {
	tc := ec.tc
	ep := ec.ep
	verdict := "PASS"
	switch {
	case ec.epFail:
		verdict = "FAIL"
		tc.failCount++
	case ec.epUnproven:
		verdict = "UNPROVEN"
	}
	fmt.Fprintf(&tc.b, "[%s] %s (%s)\n", verdict, ep.Name, ec.method)
	for _, l := range ec.lines {
		fmt.Fprintf(&tc.b, "   %s\n", l)
	}
	tc.b.WriteByte('\n')
}

func (tc *toolTest) verdict() bool {
	sess := tc.sess
	// Record the verdict where it's actually known, rather than leaving
	// downstream to parse this prose. Only a clean sweep counts as verified:
	// a FAIL obviously doesn't, and neither does "all automated checks passed
	// but N write endpoints still need a manual call" — an unfired write
	// endpoint is exactly the untested grenade this action exists to catch.
	var unproven []string
	if tc.gatedManual > 0 {
		unproven = append(unproven, "needs-confirm")
	}
	if tc.writeManual > 0 {
		unproven = append(unproven, "write-unfired")
	}
	if tc.emptyRead > 0 {
		unproven = append(unproven, "read-empty")
	}
	if tc.unprobedRead > 0 {
		unproven = append(unproven, "read-unprobed")
	}
	// Writes waiting on a direct call are kept with whatever else is open
	// (rest): each direct 2xx counts the verdict down, and the last verifies
	// the tool when nothing else is (noteEndpointStatus).
	rest := tc.openBesidesWrites()
	if tc.failCount == 0 && tc.badCases == 0 && tc.writeManual > 0 {
		setUnfiredWrites(sess, tc.name, tc.unfired, rest)
	} else {
		setUnfiredWrites(sess, tc.name, nil, "")
	}
	switch {
	case tc.failCount > 0 || tc.badCases > 0:
		recordTestOutcome(sess, tc.name, buildledger.Fail, tc.failClasses, fmt.Sprintf("%d of %d endpoint(s) failed, %d case(s) named no endpoint", tc.failCount, len(tc.endpoints), tc.badCases))
	case len(unproven) > 0:
		recordTestOutcome(sess, tc.name, buildledger.Unproven, unproven, "checks passed; not every endpoint was proven live")
	default:
		recordTestOutcome(sess, tc.name, buildledger.Pass, nil, "")
	}
	// The verdict is the framework's own, written after the endpoints'
	// replies: it goes out as a note (toolnote), after the fence that holds
	// what the endpoints sent back, so the injection scan does not read "Fix
	// each with tool_def(action=update) and re-run" as outside text telling
	// the agent what to do (0.9.1341).
	verdictAt := tc.b.Len()
	switch {
	case tc.failCount > 0:
		RecordToolVerification(sess, tc.name, false, fmt.Sprintf("%d of %d endpoint(s) FAILED verification", tc.failCount, len(tc.endpoints)))
		fmt.Fprintf(&tc.b, "RESULT: %d of %d endpoint(s) FAILED. Fix each with tool_def(action=\"update\", actions=[{name, ...}]) and re-run test until green. Do NOT call this tool done or hand it to a user while any endpoint is FAIL.", tc.failCount, len(tc.endpoints))
	case tc.badCases > 0:
		RecordToolVerification(sess, tc.name, false, fmt.Sprintf("%d test case(s) named no endpoint of the tool", tc.badCases))
		fmt.Fprintf(&tc.b, "RESULT: FAILED. %d case(s) named no endpoint of this tool, so what they were written to test never ran. Fix each case's action to an endpoint name above and re-run.", tc.badCases)
	case tc.gatedManual > 0:
		RecordToolVerification(sess, tc.name, false, fmt.Sprintf("%d read endpoint(s) not fired: the tool needs confirmation, so it needs one direct call", tc.gatedManual))
		tc.b.WriteString("RESULT: offline checks passed. The tool asks for confirmation before each call, so test did not fire it: make one direct call, confirm it, and check for a 2xx.")
	case tc.writeManual > 0:
		RecordToolVerification(sess, tc.name, false, unfiredWritesReason(tc.writeManual, rest))
		// The verdict leads. "all automated checks passed" came first before,
		// and builders read that much and reported the tool verified.
		if tc.writeManual == 1 {
			tc.b.WriteString("RESULT: not verified yet: 1 write endpoint still needs ONE manual live call: fire it, confirm a 2xx, and it counts.")
		} else {
			fmt.Fprintf(&tc.b, "RESULT: not verified yet: %d write endpoints still need ONE manual live call each: fire each, confirm a 2xx, and it counts.", tc.writeManual)
		}
		// Firing a write to verify it is a real act. On a social or messaging
		// service some are acts on other people, and a Builder voted on and
		// followed strangers' content to clear this line.
		tc.b.WriteString(" Fire only a write whose effect is yours to make: one that acts on someone else's content or account (a vote, a follow, a message or reply to them) is not fired to verify it. Leave it unverified and say so in your reply.")
		if tc.unprobedRead > 0 {
			fmt.Fprintf(&tc.b, " %d read endpoint(s) were never called either: pass a case for each (the UNPROVEN lines above say which args) and re-run.", tc.unprobedRead)
		} else {
			tc.b.WriteString(" Everything else passed.")
		}
	case tc.emptyRead > 0:
		// Checks passed, but every read came back empty — the tool is
		// UNPROVEN, not verified. Signing it off here is what let a list tool
		// that could never return a row ship as "verified".
		RecordToolVerification(sess, tc.name, false, fmt.Sprintf("%d read endpoint(s) returned 2xx with zero records: not proven to return data", tc.emptyRead))
		fmt.Fprintf(&tc.b, "RESULT: the request shape is valid, but %d read endpoint(s) came back EMPTY, nothing here proves the tool returns data. Point a case at a record you KNOW exists and re-run; if it is still empty, the query (filter, date range, headers) is wrong, not the plumbing.", tc.emptyRead)
	case tc.unprobedRead > 0:
		RecordToolVerification(sess, tc.name, false, fmt.Sprintf("%d read endpoint(s) never live-probed", tc.unprobedRead))
		if !tc.netOK {
			fmt.Fprintf(&tc.b, "RESULT: offline checks passed, but the network is blocked this turn, so %d read endpoint(s) were never called: the tool is NOT verified. Re-run test in a turn with the network on.", tc.unprobedRead)
		} else {
			fmt.Fprintf(&tc.b, "RESULT: offline checks passed, but %d read endpoint(s) were never called, so nothing proves they work: the tool is NOT verified. Pass a case for each (the UNPROVEN lines above say which args) and re-run.", tc.unprobedRead)
		}
	default:
		RecordToolVerification(sess, tc.name, true, "")
		tc.b.WriteString("RESULT: all endpoints passed. Tool verified.")
	}
	all := tc.b.String()
	return tc.exit(toolnote.Append(all[:verdictAt], all[verdictAt:]), nil)
}

// effectiveTempToolMode resolves a stored record's mode. Mode=="" is the
// legacy spelling of shell (createGrouped, add_tool and the shell dispatch
// path all treat it that way), so an empty mode resolves to shell — EXCEPT
// for a record whose command_template is plainly an http(s) URL, which is an
// api tool written before Mode was populated. Never returns "".
func effectiveTempToolMode(tt TempTool) string {
	if m := strings.TrimSpace(tt.Mode); m != "" {
		return m
	}
	cmd := strings.TrimSpace(tt.CommandTemplate)
	if strings.HasPrefix(cmd, "http://") || strings.HasPrefix(cmd, "https://") {
		return TempToolModeAPI
	}
	return TempToolModeShell
}

// testShellTool verifies a shell-mode tool. There are no endpoints to probe,
// so the checks are the ones that actually catch shell-tool bugs:
//
//	(1) the script PARSES — an unterminated string or a bad indent means every
//	    dispatch dies before doing any work, and nothing else in the report
//	    matters until it's fixed;
//	(2) each required param has a delivery route the script can read;
//	(3) the tool actually RUNS, for real, with the author's sample args.
//
// (3) is the only thing that verifies a shell tool — there is no offline
// substitute — so a tool tested without `cases` stays UNVERIFIED and the
// report says why. The run is a genuine dispatch: the tool's side effects
// happen. Pass sample args you're willing to have executed.
func testShellTool(tt TempTool, args map[string]any, sess *ToolSession) (string, error) {
	cases := parseTestCases(args["cases"])
	sample := cases[strings.ToLower(tt.Name)]
	if sample == nil {
		sample = cases[""] // single-tool convenience: unlabeled case
	}
	// Defaults fill a case, never stand in for one: with no case at all the
	// tool does not run, whatever its defaults would have made of it.
	if sample != nil {
		sample = withParamDefaults(sample, tt.Params)
	}

	var lines []string
	var failClasses []string
	failed := false
	fail := func(class, f string, a ...any) {
		lines = append(lines, "FAIL  "+fmt.Sprintf(f, a...))
		failed = true
		failClasses = append(failClasses, class)
	}
	pass := func(f string, a ...any) { lines = append(lines, "ok    "+fmt.Sprintf(f, a...)) }
	note := func(f string, a ...any) { lines = append(lines, "note  "+fmt.Sprintf(f, a...)) }

	// A. Does the script parse? Runs the interpreter's own syntax checker —
	//    no args, no network, no side effects. This is the deterministic
	//    catch for the class where a tool was authored with a broken
	//    f-string / quote and every single call returns a SyntaxError.
	if strings.TrimSpace(tt.ScriptBody) != "" {
		lang, problem, checked := scriptSyntaxCheck(tt, sess)
		switch {
		case !checked:
			note("script_body not syntax-checked (no checker available for this language): the live run is the only proof")
		case problem != "":
			fail("syntax", "script_body has a SYNTAX ERROR, every dispatch dies before the tool does any work: %s", problem)
		default:
			pass("script_body parses clean (%s)", lang)
		}
	} else if strings.Contains(tt.CommandTemplate, "{workspace_dir}") {
		note("no script_body on the record, but command_template references a workspace file: the tool breaks the moment that workspace is wiped. Re-author with script_body so the script travels with the tool record.")
	}

	// B. Param delivery. A shell tool receives every arg BOTH as a {param}
	//    substitution in command_template AND as a lowercase env var, so a
	//    param missing from the template is not a bug the way it is for an
	//    api tool — it just means the script must read it from the
	//    environment. Report the route rather than failing on it.
	var envOnly []string
	for _, r := range tt.Required {
		if !templateReferences(tt.CommandTemplate, r) {
			envOnly = append(envOnly, r)
		}
	}
	switch {
	case len(envOnly) > 0:
		note("required param(s) %v are not in command_template: they reach the script ONLY as lowercase env vars (os.environ[%q] / $%s). Confirm the script reads them there, not from argv.", envOnly, envOnly[0], envOnly[0])
	case len(tt.Required) > 0:
		pass("every required param is substituted into command_template")
	}

	// B2. Does the script call a hook the tool never declared?
	//
	// The hook methods are capability-gated at dispatch: an undeclared one
	// comes back "method %q not granted", which surfaces inside the script as
	// whatever that failure does to the code after it. An agent repairing a
	// tool swapped fetch_url for browse_page and left hook_capabilities alone;
	// the run died downstream and it concluded the SITE was blocking it. This
	// is a static, deterministic check — the same class as the syntax check —
	// so it fails rather than notes.
	if body := tt.ScriptBody; strings.TrimSpace(body) != "" {
		for _, hc := range []struct{ call, capability string }{
			{"fetch_url", "fetch"},
			{"browse_page", "browse_page"},
			{"fetch_via", "fetch_via"},
			{"secret", "secret"},
		} {
			if !scriptCallsHook(body, hc.call) || hookCapabilityDeclared(tt.HookCapabilities, hc.capability) {
				continue
			}
			fail("undeclared-hook", "script_body calls %s() but hook_capabilities does not include %q, that call is refused at dispatch (\"method not granted\"), and the script fails on whatever it does with the result. Add %q to hook_capabilities.",
				hc.call, hc.capability, hc.capability)
		}
	}

	// C. The real run. Not for a tool that asks before each call: see the
	//    same rule in testGrouped.
	ran, gated := false, tempToolNeedsConfirm(&tt, sessUser(sess))
	switch {
	case gated:
		note("tool NOT run: it asks for confirmation before each call, and test does not fire it past that. Call %s directly once with real values so the confirmation applies: a clean run of that call counts as verified.", tt.Name)
	case sample == nil:
		note("tool NOT run, pass cases=[{args:{...}}] with real values. Running it is the ONLY thing that verifies a shell tool; the checks above can't.")
	case !coversRequired(sample, tt.Required):
		note("tool NOT run: the supplied case doesn't cover required %v. Pass a value for each.", tt.Required)
	default:
		ran = true
		out, derr := DispatchTempToolDirect(sess, &tt, sample)
		switch {
		case derr != nil:
			fail("run-error", "live run FAILED: %v", derr)
		case shellRunFailed(out):
			fail("run-exit", "live run returned a non-zero exit / timeout: %s", oneLine(out, 300))
		case shellRunHollow(out) != "":
			fail("run-hollow", "live run exited 0, but %s", shellRunHollow(out))
		default:
			pass("live run succeeded, output: %s", oneLine(out, 200))
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Verification report for %q (shell tool):\n\n", tt.Name)
	verdict := "PASS"
	if failed {
		verdict = "FAIL"
	} else if !ran {
		verdict = "UNVERIFIED"
	}
	fmt.Fprintf(&b, "[%s] %s\n", verdict, tt.Name)
	for _, l := range lines {
		fmt.Fprintf(&b, "   %s\n", l)
	}
	b.WriteByte('\n')

	switch {
	case failed:
		recordTestOutcome(sess, tt.Name, buildledger.Fail, failClasses, "shell tool failed verification")
	case gated:
		recordTestOutcome(sess, tt.Name, buildledger.Unproven, []string{"needs-confirm"}, "not run: the tool asks before each call")
	case !ran && sample == nil:
		recordTestOutcome(sess, tt.Name, buildledger.Unproven, []string{"no-cases"}, "not run: tested without cases")
	case !ran:
		recordTestOutcome(sess, tt.Name, buildledger.Unproven, []string{"case-missing-required"}, "not run: the case did not cover every required param")
	default:
		recordTestOutcome(sess, tt.Name, buildledger.Pass, nil, "")
	}
	// The verdict goes out as a note, after the fence around what the
	// script printed, as the api path's does.
	verdictAt := b.Len()
	switch {
	case failed:
		RecordToolVerification(sess, tt.Name, false, "shell tool failed verification")
		b.WriteString("RESULT: FAILED. Fix with tool_def(action=\"update\", script_body=\"...\") and re-run test until it's green. Do NOT call this tool done or hand it to a user while it FAILs.")
	case gated:
		RecordToolVerification(sess, tt.Name, false, "never run: the tool needs confirmation, so it needs one direct call")
		b.WriteString("RESULT: NOT VERIFIED. The static checks passed; the tool asks for confirmation before each call, so make one direct call and confirm it.")
	case !ran:
		RecordToolVerification(sess, tt.Name, false, "never run: test was called without cases")
		b.WriteString("RESULT: NOT VERIFIED. The static checks passed, but the tool was never executed. Re-run: tool_def(action=\"test\", name=\"" + tt.Name + "\", cases=[{args:{...}}]) with real values.")
	default:
		RecordToolVerification(sess, tt.Name, true, "")
		b.WriteString("RESULT: ran clean with the supplied args. Tool verified.")
	}
	all := b.String()
	return toolnote.Append(all[:verdictAt], all[verdictAt:]), nil
}

// shellRunFailed reports whether a shell dispatch result is the framework's
// rendering of a non-zero exit or a killed command. dispatchTempTool returns
// those as OUTPUT with a trailing marker rather than as an error, so a report
// that only checks err would call a script that died on line 1 a success.
func shellRunFailed(out string) bool {
	return strings.Contains(out, "[exit: ") || strings.Contains(out, "[TIMED OUT")
}

// shellRunHollow says what is wrong with a run that exited 0 and still gave
// its caller nothing usable: no output at all, or output cut at the size
// limit. Empty when the output is whole. Both passed as "ran clean": a music
// tool printed nothing, its author reported songs "should now be about four
// minutes", and the version before it printed the audio as base64 and was
// cut to a fragment on every call.
func shellRunHollow(out string) string {
	switch {
	case strings.TrimSpace(out) == "":
		return "it printed NOTHING: the agent calling this tool gets no result, not even whether it worked. Print what the tool made (a saved file's path and size, a count, a summary) and re-test."
	case strings.Contains(out, "\n... [TRUNCATED"):
		return fmt.Sprintf("its output was CUT at the %d-character limit, so the agent calling it gets only the start. A tool that makes a file (audio, an image, a document) saves it to the workspace and prints the path and size, never the file itself; a long listing prints a summary or fewer items.", maxOutput)
	}
	return ""
}

// scriptSyntaxCheck parses tt.ScriptBody with the interpreter's own syntax
// checker inside the sandbox. Returns the language, a one-line problem
// description (empty when it parses), and whether a verdict could be reached
// at all — an unknown extension or a missing interpreter yields checked=false
// rather than a false accusation of a syntax error.
func scriptSyntaxCheck(tt TempTool, sess *ToolSession) (lang, problem string, checked bool) {
	name := tt.CanonicalScriptName
	if name == "" {
		name = tt.ScriptName
	}
	ext := strings.ToLower(filepath.Ext(name))
	if ext == "" {
		// No filename on the record — infer from the interpreter the
		// command_template invokes.
		switch {
		case strings.Contains(tt.CommandTemplate, "python"):
			ext = ".py"
		case strings.Contains(tt.CommandTemplate, "bash"), strings.Contains(tt.CommandTemplate, "sh "):
			ext = ".sh"
		case strings.Contains(tt.CommandTemplate, "node"):
			ext = ".js"
		}
	}
	var checker string
	switch ext {
	case ".py":
		lang, checker = "python3", "python3 -m py_compile %s"
	case ".sh", ".bash":
		lang, checker = "bash", "bash -n %s"
	case ".js":
		lang, checker = "node", "node --check %s"
	case ".rb":
		lang, checker = "ruby", "ruby -c %s"
	default:
		return "", "", false
	}

	dir, err := MintToolDispatchDir("toolsyntax-")
	if err != nil {
		return lang, "", false
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "script"+ext)
	body, _ := NormalizeScriptBody(tt.ScriptBody) // check what dispatch will run
	if werr := os.WriteFile(path, []byte(body), 0700); werr != nil {
		return lang, "", false
	}

	ctx, cancel := context.WithTimeout(sess.Context(), commandTimeout)
	defer cancel()
	// Authoring-time checks are still sandboxed runs, so they carry the same
	// caller stamp as a dispatch — otherwise an admin on a host that cannot
	// confine gets their tool refused by the checker that was supposed to
	// help them write it, with "sandbox refused" as the only verdict.
	ctx = sess.ContextWithSandboxCaller(ctx)
	res := RunSandboxedShell(ctx, fmt.Sprintf(checker, shellQuote(path)), dir)
	if res.Err == nil && !res.TimedOut {
		return lang, "", true
	}
	// A non-zero exit is only evidence of a SYNTAX problem when the output
	// says so. Anything else (interpreter not installed, sandbox refused,
	// timeout) is a checker failure, not the author's bug — say nothing
	// rather than send them rewriting a script that's fine.
	out := strings.TrimSpace(res.Output)
	low := strings.ToLower(out)
	for _, marker := range []string{"syntaxerror", "syntax error", "unexpected", "indentationerror", "parse error", "unterminated"} {
		if strings.Contains(low, marker) {
			return lang, oneLine(out, 300), true
		}
	}
	return lang, "", false
}

// stringMapArg reads a {name: value} object arg into a string map, tolerating
// the shapes an LLM actually emits: a JSON object (the normal path) or a JSON
// STRING containing one (models quote objects surprisingly often). Non-string
// values are stringified rather than dropped, so headers={"Depth": 1} still
// sends "1" instead of silently sending nothing. Returns nil when empty, so an
// absent field stays absent through the create/update round-trip.
func stringMapArg(args map[string]any, key string) map[string]string {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil
	}
	// Already a string map — the shape tempToolToCreateArgs emits when an
	// update round-trips a stored tool. Missing this case is how a field
	// survives create and vanishes on the next unrelated edit.
	if m, ok := raw.(map[string]string); ok {
		if len(m) == 0 {
			return nil
		}
		out := make(map[string]string, len(m))
		for k, v := range m {
			if k = strings.TrimSpace(k); k != "" {
				out[k] = v
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	if str, isStr := raw.(string); isStr {
		str = strings.TrimSpace(str)
		if str == "" {
			return nil
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(str), &m); err != nil {
			return nil
		}
		raw = m
	}
	m, isMap := raw.(map[string]any)
	if !isMap || len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		k = strings.TrimSpace(k)
		if k == "" || v == nil {
			continue
		}
		if str, isStr := v.(string); isStr {
			out[k] = str
			continue
		}
		out[k] = strings.TrimSpace(fmt.Sprint(v))
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// parseTestCases normalizes the `cases` arg into action-name → args.
// Each case is {action?: "<sub>", args: {...}}; a case with no action
// is stored under "" for the single-api-tool convenience path.
// testCasesArg reads the cases a test runs, from cases or, when there are
// none, from test_args. test_args is what create and update take, and test
// read only cases, so a test sent test_args ran with no case at all and said
// nothing about it. On a toolbox, test_args.action names the endpoint and the
// rest are its args. Nil when the call gave neither.
func testCasesArg(args map[string]any, toolbox bool) ([]any, error) {
	if raw, ok := args["cases"]; ok && raw != nil {
		if text, isText := raw.(string); isText {
			var list []any
			if err := json.Unmarshal([]byte(text), &list); err != nil {
				return nil, fmt.Errorf("cases must be an array of {action, args} objects: %q is not a JSON array", oneLine(text, 120))
			}
			raw = list
		}
		list, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("cases must be an array of {action, args} objects (got %T)", raw)
		}
		return normalizeTestCases(list, toolbox), nil
	}
	raw, ok := args["test_args"]
	if !ok || raw == nil {
		return nil, nil
	}
	sample, ok := raw.(map[string]any)
	if text, isText := raw.(string); isText {
		ok = json.Unmarshal([]byte(text), &sample) == nil
	}
	if !ok {
		return nil, fmt.Errorf("test_args must be an object of {param: value} (got %T)", raw)
	}
	return normalizeTestCases([]any{map[string]any{"args": sample}}, toolbox), nil
}

// normalizeTestCases settles the case shapes authors send besides the
// documented {action, args}: "name" for the endpoint, and on a toolbox the
// endpoint given as args.action, the way the tool itself is called. Both
// became unlabeled cases, so the endpoint they were written for ran with
// nothing. An api tool's param may really be called "action", so the lift is
// for toolboxes only.
func normalizeTestCases(list []any, toolbox bool) []any {
	out := make([]any, 0, len(list))
	for _, raw := range list {
		m, ok := raw.(map[string]any)
		if !ok {
			out = append(out, raw)
			continue
		}
		c := make(map[string]any, len(m))
		for k, v := range m {
			c[k] = v
		}
		if strings.TrimSpace(StringArg(c, "action")) == "" {
			if n := strings.TrimSpace(StringArg(c, "name")); n != "" {
				c["action"] = n
			}
		}
		if a, ok := c["args"].(map[string]any); ok && toolbox {
			if act, isStr := a["action"].(string); isStr {
				rest := make(map[string]any, len(a))
				for k, v := range a {
					if k != "action" {
						rest[k] = v
					}
				}
				c["args"] = rest
				if strings.TrimSpace(StringArg(c, "action")) == "" {
					c["action"] = act
				}
			}
		}
		delete(c, "name")
		out = append(out, c)
	}
	return out
}

func parseTestCases(v any) map[string]map[string]any {
	out := map[string]map[string]any{}
	list, ok := v.([]any)
	if !ok {
		return out
	}
	for _, raw := range list {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(StringArg(m, "action")))
		a, _ := m["args"].(map[string]any)
		if a == nil {
			a = map[string]any{}
		}
		out[key] = a
	}
	return out
}

// coversRequired reports whether sample supplies a non-empty value for
// every required param — the precondition for a body render or a live
// probe that would otherwise error on a missing arg (which is not an
// authoring bug, just an absent sample).
func coversRequired(sample map[string]any, required []string) bool {
	for _, r := range required {
		v, ok := lookupArgCI(sample, r)
		if !ok || v == nil {
			return false
		}
		if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
			return false
		}
	}
	return true
}

// lookupParamCI finds a declared param by name, ignoring case, as dispatch
// matches args to params.
func lookupParamCI(params map[string]ToolParam, key string) (ToolParam, bool) {
	if p, ok := params[key]; ok {
		return p, true
	}
	for name, p := range params {
		if strings.EqualFold(name, key) {
			return p, true
		}
	}
	return ToolParam{}, false
}

// sortedParamNames lists an endpoint's params for a report line, or "none".
func sortedParamNames(params map[string]ToolParam) []string {
	names := make([]string, 0, len(params))
	for name := range params {
		names = append(names, name)
	}
	if len(names) == 0 {
		return []string{"none"}
	}
	sort.Strings(names)
	return names
}

// caseActionPrefix is the `action:"x", ` a case needs to reach this endpoint:
// empty for a single api tool, whose cases name no action.
func caseActionPrefix(tt TempTool, ep TempToolAction) string {
	if effectiveTempToolMode(tt) != TempToolModeToolbox {
		return ""
	}
	return fmt.Sprintf("action:%q, ", ep.Name)
}

// sampleArgsHint renders required params as `a:"<a>", b:"<b>"` for a case
// the author can copy.
func sampleArgsHint(required []string) string {
	parts := make([]string, 0, len(required))
	for _, r := range required {
		parts = append(parts, fmt.Sprintf("%s:\"<%s>\"", r, r))
	}
	return strings.Join(parts, ", ")
}

// liveProbe dispatches an endpoint for real with its response_pipe
// CLEARED, so the raw "HTTP <code>\n<body>" comes back for status
// classification and for running the pipe separately against the true
// body. Reuses the production api dispatch path end-to-end.
func liveProbe(sess *ToolSession, cred string, ep TempToolAction, sample map[string]any) (status, body string, err error) {
	syn := TempTool{
		Name: "test." + ep.Name, Params: ep.Params, Required: ep.Required,
		Mode: TempToolModeAPI, CommandTemplate: ep.URLTemplate, Credential: cred,
		Method: ep.Method, BodyTemplate: ep.BodyTemplate,
		// Carry content_type so a raw XML/CalDAV/iCalendar body is sent as-is
		// (not JSON-validated). ResponsePipe + ResponseExtract are suppressed:
		// the probe only confirms a live 2xx; projection/extraction correctness
		// is checked separately, and running them here could turn a healthy 2xx
		// into a spurious FAIL.
		// Headers MUST ride along: probing without the Depth header a CalDAV
		// REPORT requires would test a different request than dispatch sends,
		// and report a 2xx for a call the real tool can't make work.
		ContentType: ep.ContentType, Headers: ep.Headers, ResponsePipe: "",
	}
	inner := canonicalizeArgKeys(cloneArgs(sample), ep.Required, ep.Params)
	raw, derr := dispatchAPIModeTempTool(sess, &syn, inner)
	if derr != nil {
		return "", raw, derr
	}
	status, body = splitStatusLine(raw)
	return status, body, nil
}

// emptyResultBody reports whether a 2xx response carried no records. It is
// deliberately conservative — only shapes that unambiguously mean "nothing
// came back" count, because a false positive would nag about a healthy tool.
//
// Recognized: an empty body; a bare empty JSON array/object; and the WebDAV
// signature that motivated this check — a multistatus element with no
// <response> children, which is what a CalDAV REPORT returns when it matched
// nothing (classically, a missing Depth header). When the endpoint declares a
// response_extract, the extraction is run and its RESULT is what's judged: an
// extractor yielding [] over a body full of XML is still zero records.
func emptyResultBody(body string, ep TempToolAction) bool {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return true
	}
	if ep.ResponseExtract != nil {
		out, err := ExtractXML([]byte(trimmed), *ep.ResponseExtract)
		if err != nil {
			return false // extraction problems are reported elsewhere
		}
		trimmed = strings.TrimSpace(string(out))
	}
	switch trimmed {
	case "[]", "{}", "null":
		return true
	}
	// WebDAV: <multistatus/> or <multistatus ...></multistatus> with no
	// <response> child. Namespace prefixes vary (D:, d:, none), so match on
	// the local name rather than a fixed spelling.
	low := strings.ToLower(trimmed)
	if strings.Contains(low, "multistatus") && !strings.Contains(low, "<response") &&
		!strings.Contains(low, ":response") {
		return true
	}
	return false
}

// pipeCompileError runs a response_pipe against a trivial JSON doc and
// returns a non-empty message ONLY for a syntax/compile error — those
// fire regardless of input shape and are true authoring bugs. A runtime
// error against the dummy input (null iteration, missing field) is not a
// compile bug and yields "" (the real shape is checked live for reads).
func pipeCompileError(pipe string, sess *ToolSession, env map[string]string) string {
	ctx, cancel := context.WithTimeout(sess.Context(), commandTimeout)
	defer cancel()
	// Authoring-time checks are still sandboxed runs, so they carry the same
	// caller stamp as a dispatch — otherwise an admin on a host that cannot
	// confine gets their tool refused by the checker that was supposed to
	// help them write it, with "sandbox refused" as the only verdict.
	ctx = sess.ContextWithSandboxCaller(ctx)
	res := RunSandboxedShellPipeEnv(ctx, pipe, "{}", env)
	if res.Err == nil {
		return ""
	}
	msg := strings.ToLower(fmt.Sprint(res.Err) + " " + res.Output)
	if strings.Contains(msg, "syntax error") || strings.Contains(msg, "compile error") || strings.Contains(msg, "unexpected") {
		return oneLine(res.Output, 200)
	}
	return ""
}

// runPipeAgainst runs a response_pipe against a real response body and
// returns a non-empty message if it failed (bad filter, shape mismatch).
func runPipeAgainst(pipe, body string, sess *ToolSession, env map[string]string) (output, failure string) {
	ctx, cancel := context.WithTimeout(sess.Context(), commandTimeout)
	defer cancel()
	// Authoring-time checks are still sandboxed runs, so they carry the same
	// caller stamp as a dispatch — otherwise an admin on a host that cannot
	// confine gets their tool refused by the checker that was supposed to
	// help them write it, with "sandbox refused" as the only verdict.
	ctx = sess.ContextWithSandboxCaller(ctx)
	res := RunSandboxedShellPipeEnv(ctx, pipe, body, env)
	if res.TimedOut {
		return "", "timed out"
	}
	if res.Err != nil {
		return "", oneLine(res.Output, 200)
	}
	return res.Output, ""
}

// pipeOutputEmpty reports whether a pipe's output carries nothing: blank, or
// only nulls and empty collections, one per line as jq prints them.
func pipeOutputEmpty(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		switch strings.TrimSpace(line) {
		case "", "null", "[]", "{}", `""`:
		default:
			return false
		}
	}
	return true
}

// probeRequestLine says what a failed probe sent: the method and the url as
// rendered from the case, and the headers by name. A wrong header value or a
// missing query param is invisible in a bare status, and the author retried
// the same request blind. Values of headers that carry auth are withheld; the
// credential's own auth is injected server-side and never shown.
func probeRequestLine(cred string, ep TempToolAction, sample map[string]any) string {
	method := strings.ToUpper(strings.TrimSpace(ep.Method))
	if method == "" {
		method = "GET"
	}
	inner := canonicalizeArgKeys(cloneArgs(sample), ep.Required, ep.Params)
	target := ep.URLTemplate
	if u, err := substituteURL(ep.URLTemplate, ep.Params, ep.Required, inner); err == nil {
		target = u
	}
	// Path and query only, and a query value that carries auth (?api_key=)
	// is withheld like an auth header.
	if pu, err := url.Parse(target); err == nil && pu.Host != "" {
		target = pu.EscapedPath()
		if pu.RawQuery != "" {
			pairs := strings.Split(pu.RawQuery, "&")
			for i, pair := range pairs {
				if k, _, found := strings.Cut(pair, "="); found && authHeaderName(k) {
					pairs[i] = k + "=[redacted]"
				}
			}
			target += "?" + strings.Join(pairs, "&")
		}
	}
	line := method + " " + oneLine(target, 300)
	if len(ep.Headers) > 0 {
		names := make([]string, 0, len(ep.Headers))
		for k := range ep.Headers {
			names = append(names, k)
		}
		sort.Strings(names)
		var hs []string
		for _, k := range names {
			if authHeaderName(k) {
				hs = append(hs, k+": [redacted]")
			} else {
				hs = append(hs, k+": "+oneLine(ep.Headers[k], 80))
			}
		}
		line += "; headers " + strings.Join(hs, ", ")
	}
	if c := strings.TrimSpace(cred); c != "" && c != "no_auth" {
		line += fmt.Sprintf("; plus the auth credential %q adds", c)
	}
	return line
}

// authHeaderName reports whether a header's value is a secret by its name.
func authHeaderName(name string) bool {
	n := strings.ToLower(name)
	for _, w := range []string{"auth", "key", "token", "secret", "cookie", "password", "signature", "session"} {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

// toolTestMemory is how long an identical test re-run returns the last result
// instead of running again.
const toolTestMemory = 10 * time.Minute

type toolTestRun struct {
	fingerprint string
	out         string
	at          time.Time
}

var (
	toolTestRunsMu sync.Mutex
	toolTestRuns   = map[string]toolTestRun{}
)

func toolTestKey(sess *ToolSession, name string) string {
	id := ""
	if sess != nil {
		id = sess.ChatSessionID
	}
	return id + "\x00" + name
}

// toolTestFingerprint identifies the tool as it stands and the cases it was
// run with.
func toolTestFingerprint(tt TempTool, cases any) string {
	a, _ := json.Marshal(tt)
	b, _ := json.Marshal(cases)
	h := sha256.Sum256(append(append(a, 0), b...))
	return hex.EncodeToString(h[:])
}

// recentToolTest returns the last result for this exact tool and cases when it
// ran within toolTestMemory. Observed: an author re-ran the same failing test
// on the same unchanged tool again and again, four seconds apart, until the
// loop guard blocked tool_def outright. Nothing between those runs could have
// changed the answer.
func recentToolTest(sess *ToolSession, name, fp string) (string, bool) {
	toolTestRunsMu.Lock()
	defer toolTestRunsMu.Unlock()
	run, ok := toolTestRuns[toolTestKey(sess, name)]
	if !ok || run.fingerprint != fp || time.Since(run.at) > toolTestMemory {
		return "", false
	}
	ago := time.Since(run.at).Round(time.Second)
	// The last run's output stays the body (fenced, as it was); what the
	// framework says about it, and the run's own verdict, are the note.
	body, verdict := toolnote.Split(run.out)
	return toolnote.Append(body, fmt.Sprintf("UNCHANGED: %s and these cases are exactly what the test ran %s ago, so running it again gives the same answer and nothing was run; the result above is that run's. Change the tool (action=\"update\") or the cases. If something OUTSIDE the tool changed since (a credential's key was set, the service was fixed), pass rerun=true.", name, ago)+"\n\n"+verdict), true
}

func rememberToolTest(sess *ToolSession, name, fp, out string) {
	toolTestRunsMu.Lock()
	defer toolTestRunsMu.Unlock()
	for k, run := range toolTestRuns {
		if time.Since(run.at) > toolTestMemory {
			delete(toolTestRuns, k)
		}
	}
	toolTestRuns[toolTestKey(sess, name)] = toolTestRun{fingerprint: fp, out: out, at: time.Now()}
}

// forgetToolTest drops the remembered result when the tool is saved or removed.
// The fingerprint would miss an edit anyway; this also keeps an edit that puts
// the tool back exactly as it was from answering with a stale result.
func forgetToolTest(sess *ToolSession, name string) {
	toolTestRunsMu.Lock()
	delete(toolTestRuns, toolTestKey(sess, name))
	toolTestRunsMu.Unlock()
	// Writes the last test left waiting belong to the tool as it was then.
	setUnfiredWrites(sess, name, nil, "")
}
