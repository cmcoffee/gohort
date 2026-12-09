package temptool

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/buildledger"
)

// What a real call of an endpoint answered, kept so a write that worked can
// count as fired.
//
// test never fires a write. It tells the author to make one direct call and
// confirm a 2xx, and then nothing listened for that call: a toolbox action's
// handler never reported its run at all, an api tool with a response_pipe had
// its status line replaced by the pipe's output before anything read it, and
// the next test set the write back to "never fired". A translate-and-post
// tool failed verification on every build of two different models that way,
// each of which had made the call and seen it succeed.
//
// So the status is read here, in dispatch, from the raw response and before
// any pipe runs. Keyed by owner and the dispatch name ("toolbox.action" for a
// toolbox action, the tool's own name for an api tool), so one action firing
// says nothing about its siblings. Each entry carries a fingerprint of the
// request the endpoint makes, so an edit to the url, method, body, headers or
// credential is a different endpoint and has to fire again.
//
// The runs are in memory. A write's 2xx is ALSO kept (writeProofTable), by
// the request it made: in memory alone, every edit of a toolbox, a
// description included, asked for every write to be fired again, and a
// Builder fixing descriptions on a social-network toolbox voted on and
// followed strangers to satisfy it. Kept by fingerprint, the proof is about
// exactly the request that worked: an edit to the url, method, body,
// headers or credential is a different request with no proof, and the
// tool's everyday use proves its writes as it goes.
//
// test's own live probe of a read is recorded here too (probe set), so a read
// that answered 2xx stays proven on a later test whose cases leave it out.
// Without it, a read that passed became UNPROVEN as soon as the author tested
// a different action, and the tool could not reach verified by testing one
// thing at a time.
type endpointRun struct {
	fingerprint string
	ok          bool
	probe       bool
	at          time.Time
}

var (
	endpointRunsMu sync.Mutex
	endpointRuns   = map[string]endpointRun{}
	// unfiredWrites holds, per owner and tool, the write endpoints the last
	// test left waiting on a direct call. Each direct 2xx counts the recorded
	// verdict down; when the last fires, the tool is verified then, without
	// another test round, unless the test left something else open too.
	unfiredWrites = map[string]unfiredSet{}
)

// unfiredSet is one tool's waiting writes, what else the test that left them
// found unproven ("2 read endpoint(s) never live-probed", "" when nothing),
// and when it ran, so a set nobody came back to is dropped with the runs it
// waits on.
//
// rest is kept because a direct call cannot settle it, and the verdict has
// to keep saying so. Before, a test that left reads open as well kept no
// waiting set at all: the author fired every write, as the report told it
// each would count, and the recorded verdict still said "9 write
// endpoint(s) never fired", so it fired them again.
type unfiredSet struct {
	names map[string]bool
	rest  string
	at    time.Time
}

// pruneEndpointRuns drops runs and waiting sets older than endpointRunTTL.
// Called with endpointRunsMu held.
func pruneEndpointRuns(now time.Time) {
	for k, r := range endpointRuns {
		if now.Sub(r.at) > endpointRunTTL {
			delete(endpointRuns, k)
		}
	}
	for k, u := range unfiredWrites {
		if now.Sub(u.at) > endpointRunTTL {
			delete(unfiredWrites, k)
		}
	}
}

// endpointRunTTL bounds how long a recorded run is believed. A day covers a
// build session; past that, the service may have changed under the tool.
const endpointRunTTL = 24 * time.Hour

func endpointRunKey(sess *ToolSession, name string) string {
	return sessUser(sess) + "\x00" + name
}

// writeProofTable holds, per owner and write endpoint, the request that last
// answered a real call with a 2xx: <owner>\x00<tool or tool.action> ->
// writeProof. In the store the persistent tools live in.
const writeProofTable = "temptool_write_proof"

// writeProof is the request a write endpoint made when it answered 2xx.
type writeProof struct {
	Fingerprint string    `json:"fingerprint"`
	At          time.Time `json:"at"`
}

// keepWriteProof records that tt's request answered 2xx. Written only when
// it is a different request from the one kept, so a write called all day
// costs one read a call, not a write.
func keepWriteProof(sess *ToolSession, tt *TempTool, at time.Time) {
	db := writeProofStore(sess)
	if db == nil || sessUser(sess) == "" {
		return
	}
	key, fp := endpointRunKey(sess, tt.Name), endpointFingerprint(tt)
	var kept writeProof
	if db.Get(writeProofTable, key, &kept) && kept.Fingerprint == fp {
		return
	}
	db.Set(writeProofTable, key, writeProof{Fingerprint: fp, At: at})
}

// writeProven reports when ep's request answered a real call with a 2xx, if
// it ever did and this is the same request.
func writeProven(sess *ToolSession, ep TempTool) (time.Time, bool) {
	db := writeProofStore(sess)
	if db == nil || sessUser(sess) == "" {
		return time.Time{}, false
	}
	var kept writeProof
	if !db.Get(writeProofTable, endpointRunKey(sess, ep.Name), &kept) || kept.Fingerprint != endpointFingerprint(&ep) {
		return time.Time{}, false
	}
	return kept.At, true
}

// writeProofStore is where write proofs are kept: the root store, as the
// persistent tools are, else the session's own.
func writeProofStore(sess *ToolSession) Database {
	if RootDB != nil {
		return RootDB
	}
	if sess == nil {
		return nil
	}
	return sess.DB
}

// endpointFingerprint identifies the request an api-mode tool makes: the
// fields that decide what is sent and where, nothing descriptive.
func endpointFingerprint(tt *TempTool) string {
	method := strings.ToUpper(strings.TrimSpace(tt.Method))
	if method == "" {
		method = "GET"
	}
	b, _ := json.Marshal(struct {
		URL, Method, Body, ContentType, Credential string
		Headers                                    map[string]string
	}{tt.CommandTemplate, method, tt.BodyTemplate, tt.ContentType, tt.Credential, tt.Headers})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// endpointTool is the api-mode tool dispatch builds for an endpoint, reduced
// to what endpointFingerprint reads, under the name dispatch records it by.
// test uses it to find what a direct call recorded.
func endpointTool(tt TempTool, ep TempToolAction) TempTool {
	name := tt.Name
	if effectiveTempToolMode(tt) == TempToolModeToolbox {
		name = tt.Name + "." + ep.Name
	}
	return TempTool{
		Name: name, CommandTemplate: ep.URLTemplate, Method: ep.Method,
		BodyTemplate: ep.BodyTemplate, ContentType: ep.ContentType,
		Headers: ep.Headers, Credential: tt.Credential,
	}
}

// noteEndpointStatus records what a real call of tt answered. Called from
// dispatch with the raw status line, before a pipe or an extract can hide it.
// A 2xx from a write also settles it in unfiredWrites, and verifies the tool
// when it was the last write the tool was waiting on.
func noteEndpointStatus(sess *ToolSession, tt *TempTool, statusLine string) {
	if tt == nil || strings.HasPrefix(tt.Name, "test.") {
		return // test's own read probe: test reads its result directly
	}
	ok := isStatus2xx(statusLine)
	endpointRunsMu.Lock()
	now := time.Now()
	pruneEndpointRuns(now)
	endpointRuns[endpointRunKey(sess, tt.Name)] = endpointRun{fingerprint: endpointFingerprint(tt), ok: ok, at: now}
	parent := tt.Name
	if i := strings.IndexByte(parent, '.'); i > 0 {
		parent = parent[:i]
	}
	verified, settled, left, rest := false, false, 0, ""
	if ok && isMutatingMethod(tt.Method) {
		pk := endpointRunKey(sess, parent)
		if waiting := unfiredWrites[pk]; waiting.names[tt.Name] {
			delete(waiting.names, tt.Name)
			settled, left, rest = true, len(waiting.names), waiting.rest
			if left == 0 {
				delete(unfiredWrites, pk)
				verified = rest == ""
			}
		}
	}
	endpointRunsMu.Unlock()
	if ok && isMutatingMethod(tt.Method) {
		keepWriteProof(sess, tt, now)
	}
	if settled && !verified {
		// Counted down where report_build_gaps reads it, so the gap says what
		// is actually still open rather than what the test found.
		reason := unfiredWritesReason(left, rest)
		if left == 0 {
			reason = "every write endpoint has fired; still open: " + rest + ": run tool_def(action=\"test\") again for those"
		}
		RecordToolVerification(sess, parent, false, reason)
	}
	if verified {
		Log("[temptool] %q: last unfired write %q answered a direct call with %s; tool verified", parent, tt.Name, statusLine)
		RecordToolVerification(sess, parent, true, "")
		// The build ledger is what the graders and the verify status read,
		// and the test that left this write waiting recorded it unproven. Without
		// a pass here the log said verified while the ledger stayed red.
		recordToolOutcome(sess, parent, "direct call", buildledger.Pass, nil,
			fmt.Sprintf("direct call of %s answered 2xx (%s)", tt.Name, statusLine))
	}
}

// endpointFired reports when the write endpoint answered a real call with a
// 2xx, if it did and has not been edited since: in this build (memory), or
// any time before with this same request (kept, true).
func endpointFired(sess *ToolSession, ep TempTool) (at time.Time, fired, kept bool) {
	if at, ok, _ := endpointAnswered(sess, ep); ok {
		return at, true, false
	}
	if at, ok := writeProven(sess, ep); ok {
		return at, true, true
	}
	return time.Time{}, false, false
}

// endpointAnswered is endpointFired that also says whether the 2xx came from
// test's own probe rather than a direct call.
func endpointAnswered(sess *ToolSession, ep TempTool) (at time.Time, ok, probe bool) {
	endpointRunsMu.Lock()
	defer endpointRunsMu.Unlock()
	r, found := endpointRuns[endpointRunKey(sess, ep.Name)]
	if !found || !r.ok || r.fingerprint != endpointFingerprint(&ep) || time.Since(r.at) > endpointRunTTL {
		return time.Time{}, false, false
	}
	return r.at, true, r.probe
}

// noteProbeStatus records what test's live probe of a read answered, under
// the name a direct call of the same endpoint records by. A probe that failed
// replaces an earlier pass: the endpoint is not proven any more.
func noteProbeStatus(sess *ToolSession, ep TempTool, ok bool) {
	endpointRunsMu.Lock()
	defer endpointRunsMu.Unlock()
	now := time.Now()
	pruneEndpointRuns(now)
	endpointRuns[endpointRunKey(sess, ep.Name)] = endpointRun{fingerprint: endpointFingerprint(&ep), ok: ok, probe: true, at: now}
}

// lastCallSucceeded reports whether the latest recorded call of tt answered
// 2xx, and whether there is one to go by. For a run whose output cannot say:
// an api tool whose response_pipe replaced the status line.
func lastCallSucceeded(sess *ToolSession, tt *TempTool) (ok, known bool) {
	endpointRunsMu.Lock()
	defer endpointRunsMu.Unlock()
	r, found := endpointRuns[endpointRunKey(sess, tt.Name)]
	if !found || r.fingerprint != endpointFingerprint(tt) {
		return false, false
	}
	return r.ok, true
}

// unfiredWritesReason is the recorded verdict while n writes wait on a
// direct call, with what else is open when something is.
func unfiredWritesReason(n int, rest string) string {
	reason := fmt.Sprintf("%d write endpoint(s) never fired: needs one manual live call each to confirm a 2xx, except one that acts on someone else's content or account, which is left unverified and said so", n)
	if rest != "" {
		reason += "; also " + rest + ", which needs tool_def(action=\"test\") again"
	}
	return reason
}

// setUnfiredWrites records which write endpoints of a tool the last test left
// waiting on a direct call, and what else it left open (rest). Empty clears
// it: a test that failed, or left no write waiting, leaves none to settle.
func setUnfiredWrites(sess *ToolSession, tool string, names []string, rest string) {
	endpointRunsMu.Lock()
	defer endpointRunsMu.Unlock()
	now := time.Now()
	pruneEndpointRuns(now)
	key := endpointRunKey(sess, tool)
	if len(names) == 0 {
		delete(unfiredWrites, key)
		return
	}
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	unfiredWrites[key] = unfiredSet{names: set, rest: rest, at: now}
}
