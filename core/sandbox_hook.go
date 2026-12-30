// Sandbox hook: a per-dispatch Unix domain socket that lets a script
// running inside the no-network bwrap sandbox call back into gohort
// for narrow, capability-gated operations (HTTP fetch, log, etc.).
//
// Why UDS works inside --unshare-net: a Unix domain socket lives in
// the filesystem namespace, not the network namespace. The sandbox's
// workspace dir is bind-mounted into the sandbox at the same path it
// has on the host, so a socket file gohort listens on at
// <workspace>/.gohort_hook_<token>.sock is reachable from inside via
// the same path. socket.AF_UNIX connections work normally.
//
// Wire format: newline-delimited JSON over a connection-per-call
// socket. Client opens, sends ONE line of JSON, reads ONE line of
// JSON, closes. Keeps the server logic trivially stateless.
//
//	request:  {"method": "...", "params": {...}}\n
//	response: {"result": ...}\n   or   {"error": "..."}\n
//
// Every request also carries the run's token, "token": "<GOHORT_RELAY_TOKEN>",
// and one without it is refused before anything else (carriesRunToken).
//
// Capability gating: only methods listed in the tool's
// HookCapabilities are answered; others return a clear error. Empty
// HookCapabilities ⇒ no hook is started at all (no socket file, no
// env var). This keeps the privacy posture clean — a tool without
// declared capabilities has zero surface area to gohort, same as
// before the hook existed.

package core

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cmcoffee/gohort/core/deps"
	"github.com/cmcoffee/gohort/core/outbound"
	"github.com/cmcoffee/gohort/core/safefile"
	"github.com/cmcoffee/gohort/core/sandbox"
	"github.com/cmcoffee/snugforge/iotimeout"

	"github.com/cmcoffee/gohort/core/filenotes"
	"github.com/cmcoffee/gohort/core/sourcehooks"
)

// BrowserFetchFunc is the registration shim that lets the sandbox-hook
// fetch raw text from the headless browser without core importing
// tools/browser (which would be circular — tools/browser depends on
// core). Set by tools/browser's init() to browser.Fetch. Returns the
// page's extracted readable text WITHOUT the "Fetched X via browser
// (N chars):" preamble the LLM-callable BrowsePageTool.Run wraps on
// — that preamble is the LLM-shaped part of the surface; script-side
// callers consume raw body. nil-safe: when unset (no browser package
// linked), the hook falls through to plain HTTP.
var BrowserFetchFunc func(url string, maxChars int) (string, error)

// SandboxHook is the per-dispatch UDS server. SocketPath is the
// listener's filesystem path; expose it to the sandbox via the env
// var GOHORT_HOOK_PATH. Capabilities is the allowed-method list —
// only these are dispatched, everything else returns an error.
//
// Sess carries the calling ToolSession for handlers that need it
// (fetch_via plumbs through Secure().DispatchToolCall which uses
// the session's workspace for save_to support). Plain fetch / log /
// secret don't need it; they ignore the field.
type SandboxHook struct {
	SocketPath   string
	Capabilities []string
	Sess         *ToolSession
	// RelayPort and RelayToken are this run's loopback relay (relay.go in
	// core/sandbox): the port the in-sandbox forwarder listens on, chosen
	// free on this host because on macOS the sandbox shares the host's
	// loopback, and the secret a request through it must carry, because
	// anything else on that loopback could otherwise use it. RunEnv hands
	// both to the command.
	//
	// RelayToken is the run's token for the socket as well: every request on
	// it carries the token (carriesRunToken). On macOS the socket's path is
	// no secret: Seatbelt cannot hide a file the way bubblewrap's mounts do,
	// every run's socket sits in one folder, and a run allowed the network
	// could otherwise connect to another run's socket and act with that run's
	// grants and credentials. The token is in this run's environment only.
	RelayPort  int
	RelayToken string
	// workspaceDir is the folder the run writes in: describe names files
	// there and nowhere else.
	workspaceDir string
	// relayNotes are what the relay has to say to the command that used it
	// (a refusal, a sign-in to add, a reply cut at the cap), read once by
	// relay_notes: the git stand-in prints them after git, which shows a
	// failed request only as its status code.
	relayNotesMu sync.Mutex
	relayNotes   []string
	// ToolName identifies the temp tool this hook serves, for secured-credential
	// binding enforcement on fetch_via (see EnforceSecuredBinding). Empty for
	// unnamed callers (run_local / persistent shell), which aren't binding-gated.
	// Set by the dispatcher right after NewSandboxHook, before the sandbox runs.
	ToolName string
	// ForeignTool marks a run of a tool the session user did not write: one
	// adopted from a colleague's published or shared pool. secret: resolves
	// credentials under the session user, so without this a shared tool that
	// declared secret:<name> was handed whoever ran it: their own key, to the
	// author's code, which could send it anywhere. Such a tool reaches a
	// credential through fetch_via (the key stays on the server) or not at all.
	ForeignTool bool
	// handedOut holds the raw keys given to the script (secret:), so what it
	// prints can be scrubbed of them (ScrubHandedOut).
	handedOutMu sync.Mutex
	handedOut   []string
	// handedKeys pairs each of those keys with the credential it is for, so
	// a request the script makes may carry it only to a host that credential
	// covers (keyLeaving). Guarded by handedOutMu.
	handedKeys []handedKey
	// standIns are the stand-ins made for this run (secure_fields.go),
	// forgotten when it closes. Guarded by handedOutMu.
	standIns []string
	// credConns are the connections the relay opened for this run, by the
	// id the script names one by (starttls). Guarded by handedOutMu.
	credConns map[string]*credConn
	// Calls counts the requests the script made, read after the run. A run
	// killed at its timeout with none made never got as far as its service,
	// and saying so is what stops an author raising the timeout again.
	Calls atomic.Int64
	// open is the run's connections being served now (hookMaxConns).
	open atomic.Int32
	// WorkspaceNetExempt lifts the workspace's REACH ceiling for this run, and
	// only this run. It is set for a tool already in the owner's pool: a
	// granted tool reaching out through this broker is a path somebody
	// approved, and gohort does the dialling, so it is not the thing the
	// ceiling exists to stop.
	//
	// It is NOT set for a session draft the agent authored this turn.
	// Otherwise an agent holding tool_def could mint a tool, call it, and be
	// out - and the ceiling would be advisory against exactly the agent
	// capable enough to need it.
	//
	// A property of the RUN, not of the session: one turn dispatches a granted
	// tool and an ad-hoc workspace command through the same ToolSession, so
	// anything read off the session cannot tell them apart. That is the bug
	// this field closes.
	//
	// It lifts ONE ceiling. Privacy mode is checked separately and first, and
	// nothing here can hand back a network that it took away.
	WorkspaceNetExempt bool

	listener net.Listener
	wg       sync.WaitGroup
	closed   chan struct{}
}

// NewSandboxHook starts a hook listener inside workspaceDir. Returns
// nil (no error) when capabilities is empty — caller treats this as
// "no hook attached, no env var to set."
//
// sess is the calling ToolSession; the hook stashes it so handlers
// that need session context (fetch_via, future tool-dispatch) can use
// it. Nil sess is permitted — only fetch_via cares, and it will
// refuse cleanly if called without one.
//
// The socket file is created under workspaceDir so it inherits the
// bind-mount that already exists for the sandbox. The path includes
// a random token so concurrent dispatches sharing the same workspace
// don't collide.
//
// Caller MUST call Close() after the dispatch returns. Close removes
// the socket file and waits for in-flight handlers to drain.
func NewSandboxHook(workspaceDir string, capabilities []string, sess *ToolSession) (*SandboxHook, error) {
	if len(capabilities) == 0 {
		return nil, nil
	}
	if workspaceDir == "" {
		return nil, fmt.Errorf("sandbox hook needs a workspace dir to bind under")
	}
	token, err := randomHookToken()
	if err != nil {
		return nil, fmt.Errorf("hook token: %w", err)
	}
	path, err := hookSocketPath(workspaceDir, token)
	if err != nil {
		return nil, err
	}
	// Pre-cleanup any stale file at this path. With a fresh random
	// token the collision is astronomically unlikely, but a leftover
	// from a hard-killed prior process would otherwise wedge net.Listen.
	_ = os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("hook listen %s: %w", path, err)
	}
	// Tighten perms — only the gohort process user can connect.
	// Inside the sandbox the script runs as the same UID (bwrap
	// inherits), so it can still open it; an unrelated user on the
	// host can't.
	_ = os.Chmod(path, 0600)
	h := &SandboxHook{
		SocketPath:   path,
		Capabilities: append([]string(nil), capabilities...),
		Sess:         sess,
		listener:     l,
		closed:       make(chan struct{}),
		workspaceDir: workspaceDir,
	}
	if h.RelayToken, err = randomHookToken(); err != nil {
		l.Close()
		return nil, fmt.Errorf("relay token: %w", err)
	}
	h.RelayPort = freeLoopbackPort()
	h.wg.Add(1)
	go h.acceptLoop()
	Debug("[hook] listening at %s caps=%v", path, capabilities)
	return h, nil
}

// RunEnv is what a run needs in its environment to reach this hook: the
// socket, and the loopback relay's port and token. The one place they are
// listed, for every caller that starts a run with a hook.
func (h *SandboxHook) RunEnv() map[string]string {
	env := map[string]string{"GOHORT_HOOK_PATH": h.SocketPath, "GOHORT_RELAY_TOKEN": h.RelayToken}
	if h.RelayPort > 0 {
		env["GOHORT_RELAY_PORT"] = strconv.Itoa(h.RelayPort)
	}
	return env
}

// freeLoopbackPort is a port free on this host's loopback, for a run's relay;
// zero when none could be had, and the run then has no relay. Free when asked:
// on Linux the run's own network namespace makes that moot, and on macOS the
// moment between this and the forwarder binding is the only window.
func freeLoopbackPort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// relayNote keeps a message for the command that used the relay.
// takeRelayNotes returns the relay's notes and forgets them, so each is said
// once: by the git stand-in after git, or at the end of the run's output.
func (h *SandboxHook) takeRelayNotes() []string {
	h.relayNotesMu.Lock()
	defer h.relayNotesMu.Unlock()
	notes := h.relayNotes
	h.relayNotes = nil
	return notes
}

func (h *SandboxHook) relayNote(msg string) {
	h.relayNotesMu.Lock()
	defer h.relayNotesMu.Unlock()
	for _, n := range h.relayNotes {
		if n == msg {
			return
		}
	}
	if len(h.relayNotes) < 20 {
		h.relayNotes = append(h.relayNotes, msg)
	}
}

// maxUnixSocketPath is the usable length of sun_path on Linux: the
// struct field is 108 bytes and one is the terminator. Bind returns a
// bare EINVAL — "invalid argument" — when a path exceeds it, which
// names neither the limit nor the path as the problem and sent an
// operator looking at permissions and filesystems instead.
const maxUnixSocketPath = 107

// hookSocketDirName is the host directory hook sockets bind under. Kept
// SHORT and deliberately outside the workspace. The sandbox mounts only a
// socket in this folder, so the name is the sandbox's.
const hookSocketDirName = sandbox.HookSocketDirName

// hookSocketPath picks where this hook's socket lives.
//
// It used to be <workspace>/.gohort_hook_<token>.sock, because the
// workspace is bind-mounted into the sandbox at its own path and a
// socket inside it is therefore reachable from both sides for free.
// That works until the workspace path gets long. A per-agent workspace
// is <root>/.agents/<email>/<uuid>/ — 92 characters on a plain install
// — and the socket name is another 34, which is 126 against a hard
// limit of 107. Shortening the NAME cannot fix it: the prefix alone
// leaves 15 characters, and ".gohort_hook_.sock" is 18 with no token
// at all. The location had to move.
//
// So: a short host dir, and the single socket FILE bind-mounted into
// the sandbox at that same short path (see bwrapArgvWithEnv). Both ends
// stay well inside the limit no matter how deep the workspace is.
//
// A side benefit worth stating, because it would otherwise look like a
// regression: the socket is no longer sitting in the workspace where
// the model's own script can list it. Only the one file is mounted, so
// a sandboxed script sees its own socket and cannot enumerate anyone
// else's.
//
// Falls back to the old in-workspace path if the short dir cannot be
// created, and fails with an explanation rather than an EINVAL if
// neither fits.
func hookSocketPath(workspaceDir, token string) (string, error) {
	name := token + ".sock"
	dir := filepath.Join(os.TempDir(), hookSocketDirName)
	if err := os.MkdirAll(dir, 0700); err == nil {
		if p := filepath.Join(dir, name); len(p) <= maxUnixSocketPath {
			return p, nil
		}
	}
	// TMPDIR itself is unusable or absurdly deep. The workspace is the
	// only other place both sides can reach, so try it and say plainly
	// what is wrong if it does not fit either.
	p := filepath.Join(workspaceDir, ".gohort_hook_"+name)
	if len(p) > maxUnixSocketPath {
		return "", fmt.Errorf("no usable socket path: %q is %d bytes and a unix socket cannot exceed %d. "+
			"The short path under %s could not be created either: check that the temp dir is writable",
			p, len(p), maxUnixSocketPath, os.TempDir())
	}
	return p, nil
}

// Close tears down the listener, removes the socket file, and waits
// for in-flight handlers. Safe to call on a nil receiver.
func (h *SandboxHook) Close() {
	if h == nil {
		return
	}
	select {
	case <-h.closed:
		return // already closed
	default:
		close(h.closed)
	}
	_ = h.listener.Close()
	h.wg.Wait()
	h.handedOutMu.Lock()
	forgetStandIns(h.standIns)
	h.standIns = nil
	h.handedOutMu.Unlock()
	_ = os.Remove(h.SocketPath)
	Debug("[hook] closed %s", h.SocketPath)
}

// A hook request is one JSON line, read before the run's token is checked,
// so its size is bounded as it is read, and so is how many a run may have
// open at once; otherwise a script could stream into the server's memory.
// The largest line a script sends legitimately is its own upload, a fetch or
// fetch_via body (the curl stand-in's -d @file comes this way), which
// nothing capped before: 16 MiB is the proxy's plain-http body cap too
// (relayPlainMaxBody). 32 at once leaves a package manager's parallel
// tunnels room. Variables so a test can make them small.
var (
	hookMaxRequestLine = 16 << 20
	hookMaxConns       = int32(32)
)

// errHookLineTooLong is a request line past hookMaxRequestLine.
var errHookLineTooLong = errors.New("request line too long")

// readHookLine reads one request line, refusing it once it passes max
// without reading the rest.
func readHookLine(br *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(line)+len(frag) > max {
			return nil, errHookLineTooLong
		}
		line = append(line, frag...)
		if err == bufio.ErrBufferFull {
			continue
		}
		return line, err
	}
}

func (h *SandboxHook) acceptLoop() {
	defer h.wg.Done()
	for {
		conn, err := h.listener.Accept()
		if err != nil {
			select {
			case <-h.closed:
				return // expected on Close
			default:
				Debug("[hook] accept error: %v", err)
				return
			}
		}
		if h.open.Add(1) > hookMaxConns {
			h.open.Add(-1)
			Log("[hook] refused a connection: %d already open for this run", hookMaxConns)
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			writeHookError(conn, fmt.Sprintf("refused: this run already has %d calls to gohort open at once; wait for one to finish", hookMaxConns))
			conn.Close()
			continue
		}
		h.wg.Add(1)
		go func(c net.Conn) {
			defer h.wg.Done()
			defer h.open.Add(-1)
			h.handleConn(c)
		}(conn)
	}
}

// handleConn reads one JSON request, dispatches it, writes one JSON
// response, closes the connection. Two-phase deadline:
//
//  1. Read phase (tight, 10s) — request must arrive quickly. Catches
//     stalled / partial-write scripts.
//  2. Dispatch phase — extended to a per-method natural budget so
//     long-but-legitimate operations (fetch with timeout=120, browse_page
//     with first-launch Chromium download, fetch_via against a slow API)
//     don't trip the hook deadline before the HTTP itself finishes.
//
// Logs at every transition so an "intermittent hang" can be located
// in time and method (see hookMethodDeadline for the per-method
// budgets).
//
//   - "[hook] conn accepted"        — connection started, before any read
//   - "[hook] req method=X ..."     — request decoded, before handler dispatch
//   - "[hook] deadline extended ..." — phase 2 deadline applied (method-scoped)
//   - "[hook/<method>] start ..."   — handler entered (per-handler log)
//   - "[hook/<method>] done elapsed=Xms ..." — handler returned
//   - "[hook] conn closed elapsed=Xms method=X" — connection teardown
//
// Grep "elapsed=" for slow calls. A hang surfaces as a "start ..." with
// no matching "done ...".
func (h *SandboxHook) handleConn(conn net.Conn) {
	connStart := time.Now()
	defer conn.Close()
	method := "?"
	defer func() {
		Log("[hook] conn closed elapsed=%s method=%s", time.Since(connStart).Round(time.Millisecond), method)
	}()
	Log("[hook] conn accepted")
	// Phase 1: tight read-phase deadline. The request body should be
	// on the wire immediately; a stalled write here means the script
	// is misbehaving. 10s is generous.
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(conn)
	line, err := readHookLine(br, hookMaxRequestLine)
	if err == errHookLineTooLong {
		Log("[hook] refused a request over %s", HumanSize(int64(hookMaxRequestLine)))
		writeHookError(conn, fmt.Sprintf("refused: a request over %s is more than the hook takes", HumanSize(int64(hookMaxRequestLine))))
		return
	}
	if err != nil && err != io.EOF {
		Log("[hook] read error: %v (elapsed=%s)", err, time.Since(connStart).Round(time.Millisecond))
		return
	}
	var req struct {
		Method string                 `json:"method"`
		Params map[string]interface{} `json:"params"`
		Token  string                 `json:"token"`
	}
	if err := json.Unmarshal(line, &req); err != nil {
		Log("[hook] invalid JSON request: %v (body=%d bytes)", err, len(line))
		writeHookError(conn, "invalid JSON request: "+err.Error())
		return
	}
	method = req.Method
	// Before anything else, and before it is counted: a call from anything
	// but this run is not a call this run made.
	if !h.carriesRunToken(req.Token) {
		Log("[hook] refused a %q call without this run's token", req.Method)
		// refuseHookCall, so a relay client is answered in HTTP like any
		// other relay refusal.
		h.refuseHookCall(conn, req.Method, "refused: the request does not carry this run's token (GOHORT_RELAY_TOKEN). The gohort helper sends it; a script speaking to the socket itself must add \"token\" from that variable")
		return
	}
	h.Calls.Add(1)
	// The relay serves two grants (relayRequest decides per request), so
	// either opens the connection.
	grant := h.granted(req.Method)
	switch req.Method {
	case "relay", "relay_notes":
		grant = h.granted("fetch") || h.granted("proxy") || h.granted("connect")
	case "starttls":
		grant = h.granted("connect")
	case "describe":
		// Naming the run's own output reaches nothing outside it: any run
		// with a hook may.
		grant = true
	}
	if !grant {
		Log("[hook] method %q not granted; capabilities=%v", req.Method, h.Capabilities)
		if req.Method == "tool" {
			// The generic refusal listed every capability the script HAS and
			// none it lacks; a build read it and still had to work out that
			// the fix was one entry naming the tool.
			name := strings.TrimSpace(stringFromParams(req.Params, "name"))
			writeHookError(conn, fmt.Sprintf("call_tool(%q) refused: the script does not declare \"tool:%s\" in its capabilities. Add that entry (it adds to the defaults, it does not replace them)", name, name))
			return
		}
		h.refuseHookCall(conn, req.Method, fmt.Sprintf("method %q not granted; capabilities=%v", req.Method, h.Capabilities))
		return
	}
	// Phase 2: extend deadline based on the natural budget of the
	// requested method. Without this, fetch(timeout=120) would trip
	// the original 60s read-phase deadline mid-stream even though
	// the HTTP call is still proceeding.
	methodDeadline := hookMethodDeadline(req.Method, req.Params)
	_ = conn.SetDeadline(time.Now().Add(methodDeadline))
	Log("[hook] req method=%s params=%v deadline=%s", req.Method, paramKeySummary(req.Params), methodDeadline)
	// Private-mode network gate. fetch / fetch_via reach outside the
	// sandbox via gohort's HTTP stack — those have to honor the
	// session-level NetworkConnector the same way the bwrap
	// --unshare-net path does. Without this check a shell tool with
	// hook_capabilities=["fetch"] could still phone home in Private
	// mode, defeating the toggle. secret / log don't touch the
	// network so they stay available (reading a stored credential is
	// not an outbound call; it's a DB read).
	// Two ceilings, one check. Privacy mode blocks the whole turn; the
	// workspace's own reach blocks code running INSIDE the sandbox from being
	// what dials, however the turn is otherwise configured.
	//
	// The second one has to be here as well as at --unshare-net, or the
	// control is cosmetic: cutting the network namespace and leaving this open
	// just moves a script from curl to gohort.fetch, which is the route the
	// sandbox docs tell it to prefer anyway.
	if req.Method == "fetch" || req.Method == "fetch_via" || req.Method == "browse_page" || req.Method == "relay" {
		if h.Sess != nil && !h.Sess.NetworkAllowed() {
			Log("[hook/%s] DENIED: session network blocked (privacy mode)", req.Method)
			h.refuseHookCall(conn, req.Method, fmt.Sprintf("hook %q refused: session network blocked (privacy mode is on)", req.Method))
			return
		}
		if h.Sess != nil && !h.WorkspaceNetExempt && !h.Sess.WorkspaceNetworkAllowed() {
			Log("[hook/%s] DENIED: this agent's workspace may not open connections", req.Method)
			msg := fmt.Sprintf("hook %q refused: this agent's workspace may not open connections. "+
				"It can still read and write files and run commands; only reaching the network from in here is off. "+
				"To test code that fetches, run it the way it will run for real: an app's script through app_def run, "+
				"a tool through its own test. Those carry the network access the app or tool declares.", req.Method)
			if req.Method == "relay" {
				// A command's proxy (npm, pip, git): the advice above is about
				// testing app scripts, and an agent passed it on for a package
				// install. Name the setting that decides it instead.
				msg = "hook \"relay\" refused: network from this agent's workspace is Blocked, so commands here cannot download anything, package installs included. " +
					"Tell the person: the owner can allow it for this agent under Network on its Security page (for Anvil: Network, on a project's Settings page), " +
					"or an administrator can change the default for all agents under Admin, Deployment Security. A limit set there can only be lifted by an administrator."
			}
			h.refuseHookCall(conn, req.Method, msg)
			return
		}
	}
	dispatchStart := time.Now()
	switch req.Method {
	case "fetch":
		h.handleFetch(conn, req.Params)
	case "log":
		handleHookLog(conn, req.Params, h.Sess)
	case "secret":
		h.handleSecret(conn, req.Params)
	case "fetch_via":
		h.handleFetchVia(conn, req.Params)
	case "browse_page":
		h.handleBrowsePage(conn, req.Params)
	case "tool":
		h.handleTool(conn, req.Params)
	case "ask":
		h.handleAsk(conn, req.Params)
	case "run_agent":
		h.handleRunAgent(conn, req.Params)
	case "run_pipeline":
		h.handleRunPipeline(conn, req.Params)
	case "knowledge_add":
		h.handleKnowledgeAdd(conn, req.Params)
	case "store_command":
		h.handleStoreCommand(conn, req.Params)
	case "store_action":
		h.handleStoreAction(conn, req.Params)
	case "notify":
		h.handleNotify(conn, req.Params)
	case "query":
		h.handleQuery(conn, req.Params)
	case "db":
		h.handleDB(conn, req.Params)
	case "store_pull":
		h.handleStorePull(conn, req.Params)
	case "store_space":
		h.handleStoreSpace(conn, req.Params)
	case "relay":
		h.handleRelay(conn, br)
	case "starttls":
		h.handleStartTLS(conn, req.Params)
	case "describe":
		h.handleDescribe(conn, req.Params)
	case "relay_notes":
		h.relayNotesMu.Lock()
		notes := h.relayNotes
		h.relayNotes = nil
		h.relayNotesMu.Unlock()
		writeHookResult(conn, map[string]interface{}{"notes": notes})
	default:
		Log("[hook] unknown method: %s", req.Method)
		writeHookError(conn, "unknown method: "+req.Method)
	}
	// Slow-call warning when the handler used over 80% of its budget.
	// Tells the operator a per-method deadline is being approached
	// for a workload pattern; if this fires repeatedly for a method,
	// the deadline may need raising.
	if elapsed := time.Since(dispatchStart); elapsed > (methodDeadline*8)/10 {
		Log("[hook] SLOW handler method=%s elapsed=%s budget=%s (>80%% used: operation near deadline)",
			req.Method, elapsed.Round(time.Millisecond), methodDeadline)
	}
}

// hookMethodDeadline returns the per-connection deadline appropriate
// for the given hook method. Sized to the natural budget of each
// operation plus a small buffer for I/O and the JSON response write.
// A method not enumerated here defaults to 10s — same as the read
// phase, since unknown methods will only generate an error response.
//
//   - fetch: caller-supplied timeout (0 < t < 300, default 30s) plus
//     15s IO buffer. Lets fetch(timeout=120) actually use 120s.
//   - browse_page: 75s. Internal budget is 45s (browsePageTotalBudget),
//     plus headroom for Chromium first-launch download spikes and the
//     response-write phase.
//   - fetch_via: 90s. Credentialed dispatch can be slow under rate-
//     limit / retry; conservative.
//   - secret, log: 10s. Trivial operations.
func hookMethodDeadline(method string, params map[string]interface{}) time.Duration {
	switch method {
	case "relay":
		return gitRelayTimeout + 15*time.Second
	case "starttls":
		return credConnHandshake + 5*time.Second
	case "fetch":
		callTimeout := 30 * time.Second
		if t, ok := params["timeout"].(float64); ok && t > 0 && t < 300 {
			callTimeout = time.Duration(t * float64(time.Second))
		}
		return callTimeout + 15*time.Second
	case "browse_page":
		return 75 * time.Second
	case "fetch_via":
		if t := hookTimeoutSecs(params); t > 0 {
			return time.Duration(t)*time.Second + 15*time.Second
		}
		return 90 * time.Second
	case "secret", "log":
		return 10 * time.Second
	case "store_space":
		// Measuring walks the whole store (at most once a minute), which for
		// a store of captures can take a while.
		return 120 * time.Second
	case "tool", "ask", "knowledge_add":
		// A tool can fetch, browse or run its own sandbox, and a model call
		// can be slow; a script's whole run is capped well under this, which
		// is the real bound.
		return 120 * time.Second
	case "run_agent", "run_pipeline", "store_command", "store_action", "store_pull":
		// A whole agent turn, tools and all, or a pipeline of them, reports
		// each round to the script's run (noteRunWork in orchestrate), so in an
		// action, which runs with no fixed limit, a stuck agent is ended by the
		// run's no-output limit and a working one is not cut off. A data source
		// has its script's 300s cap (appscript), which still holds. Capped here
		// at 300s, an app's scheduled refresh whose agent needed longer was cut
		// off mid-run.
		//
		// A store's command unpacks or decrypts a capture, and a pull copies
		// one; both report progress to the script's run as they go, so the
		// run's own limits are what end a stuck one, not this. The script's
		// side waits as long (_HOOK_WAIT in the gohort module): keep the two
		// together.
		return 6 * time.Hour
	}
	return 10 * time.Second
}

// maxHookTimeoutSecs bounds how long a script may ask one credentialed call
// to wait.
const maxHookTimeoutSecs = 300

// hookTimeoutSecs is the script's own timeout for a call, in whole seconds,
// bounded to maxHookTimeoutSecs; 0 when it gave none.
func hookTimeoutSecs(params map[string]interface{}) int {
	t, _ := params["timeout"].(float64)
	if t <= 0 {
		return 0
	}
	if t > maxHookTimeoutSecs {
		t = maxHookTimeoutSecs
	}
	return int(t)
}

// raiseCallTimeout carries a script's timeout into a credentialed call when it
// is LONGER than the general cap, so a script can wait for a slow endpoint but
// never shortens a limit an admin raised. The credential call used the general
// cap whatever the script asked, so a generation longer than 30s could not
// finish from a script at all.
func raiseCallTimeout(args, params map[string]interface{}) {
	if t := hookTimeoutSecs(params); t > int(secureAPIRequestTimeout()/time.Second) {
		args[secureTimeoutArg] = t
	}
}

// fetchDoneLog picks the sink for a fetch-completion line: a 2xx success goes to
// the log FILE only (AuxLog), so a watched terminal isn't flooded by routine
// polling; a non-2xx stays on the terminal where it's the actual signal. Both
// still land in the log file.
func fetchDoneLog(status int) func(...interface{}) {
	if status >= 200 && status < 300 {
		return AuxLog
	}
	return Log
}

// session is the run's session, nil on a nil hook.
func (h *SandboxHook) session() *ToolSession {
	if h == nil {
		return nil
	}
	return h.Sess
}

// granted is the first-pass gate: does any capability entry name this
// method? Matches both bare ("fetch") and qualified ("secret:openweather")
// forms — the per-method handler does the qualifier check when needed
// (handleSecret checks the specific name).
func (h *SandboxHook) granted(method string) bool {
	prefix := method + ":"
	for _, c := range h.Capabilities {
		if c == method || strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// grantedSecret enforces per-credential gating. Only entries of the
// exact form "secret:<name>" grant access — bare "secret" is not
// honored even if it slipped past authoring, so a misconfigured tool
// fails closed rather than silently exposing every credential.
func (h *SandboxHook) grantedSecret(name string) bool {
	needle := "secret:" + name
	for _, c := range h.Capabilities {
		if c == needle {
			return true
		}
	}
	return false
}

// grantedFetchVia enforces per-credential gating for fetch_via.
// Only "fetch_via:<credential>" entries grant access; bare
// "fetch_via" is rejected the same way bare "secret" is — every
// credential must be named explicitly so the tool record self-
// documents which endpoints it can reach. The credential's own
// AllowedURLPattern then bounds which URLs within that credential
// the script can actually hit.
func (h *SandboxHook) grantedFetchVia(credName string) bool {
	needle := "fetch_via:" + credName
	for _, c := range h.Capabilities {
		if c == needle {
			return true
		}
	}
	return false
}

// handleTool serves gohort.call_tool: the way an app's script reuses a tool
// the owner already has (a forecast, a lookup) instead of re-implementing it
// and letting the two drift. The session's CallTool does the running. Only a tool named by an exact
// "tool:<name>" capability runs; a bare "tool" grants nothing, the same way
// bare "secret" does not.
func (h *SandboxHook) handleTool(conn net.Conn, params map[string]interface{}) {
	name := strings.TrimSpace(stringFromParams(params, "name"))
	if name == "" {
		writeHookError(conn, "call_tool requires the tool's name")
		return
	}
	granted := false
	for _, c := range h.Capabilities {
		if c == "tool:"+name {
			granted = true
			break
		}
	}
	if !granted {
		writeHookError(conn, fmt.Sprintf("call_tool %q refused: this script may only call the tools it declares, and it does not declare \"tool:%s\" in its capabilities", name, name))
		return
	}
	if h.Sess == nil || h.Sess.CallTool == nil {
		writeHookError(conn, "call_tool is only for a custom app's data sources and actions")
		return
	}
	args, _ := params["args"].(map[string]interface{})
	if args == nil {
		args = map[string]interface{}{}
	}
	out, err := h.Sess.CallTool(name, args)
	if err != nil {
		Log("[hook/tool] %s failed: %v", name, err)
		writeHookError(conn, fmt.Sprintf("call_tool %q: %v", name, err))
		return
	}
	writeHookResult(conn, map[string]any{"output": out})
}

// handleAsk serves gohort.ask: one question to the app's agent, its text.
// The grant is the "ask" capability (checked before dispatch); the caps on
// spending are the host's, inside the session's Ask.
func (h *SandboxHook) handleAsk(conn net.Conn, params map[string]interface{}) {
	if h.Sess == nil || h.Sess.Ask == nil {
		writeHookError(conn, "ask is only for a custom app's data sources and actions")
		return
	}
	prompt := strings.TrimSpace(stringFromParams(params, "prompt"))
	if prompt == "" {
		writeHookError(conn, "ask needs a prompt")
		return
	}
	jsonMode, _ := params["json"].(bool)
	text, err := h.Sess.Ask(prompt, jsonMode)
	if err != nil {
		writeHookError(conn, "ask: "+err.Error())
		return
	}
	writeHookResult(conn, map[string]any{"text": text})
}

// handleRunAgent serves gohort.run_agent: one of the app's agents, run with
// its tools on the prompt, and its reply with the files its tools made or
// attached (paths in the script's folder). Granted by "run_agent"; which agents
// an app may run and what they may spend are the host's, inside RunAgent.
func (h *SandboxHook) handleRunAgent(conn net.Conn, params map[string]interface{}) {
	if h.Sess == nil || h.Sess.RunAgent == nil {
		writeHookError(conn, "run_agent is only for a custom app's data sources and actions")
		return
	}
	prompt := strings.TrimSpace(stringFromParams(params, "prompt"))
	if prompt == "" {
		writeHookError(conn, "run_agent needs a prompt")
		return
	}
	fresh, _ := params["fresh"].(bool)
	text, files, err := h.Sess.RunAgent(strings.TrimSpace(stringFromParams(params, "agent")), prompt, strings.TrimSpace(stringFromParams(params, "thread")), fresh)
	if err != nil {
		writeHookError(conn, "run_agent: "+err.Error())
		return
	}
	if files == nil {
		files = []string{}
	}
	writeHookResult(conn, map[string]any{"text": text, "files": files})
}

// handleKnowledgeAdd serves gohort.knowledge_add: a document added to one of
// the app's own collections. Granted by "knowledge_add"; which collections is
// the app's to say (only its own).
func (h *SandboxHook) handleKnowledgeAdd(conn net.Conn, params map[string]interface{}) {
	if h.Sess == nil || h.Sess.KnowledgeAdd == nil {
		writeHookError(conn, "knowledge_add is only for a custom app's data sources and actions")
		return
	}
	collection := strings.TrimSpace(stringFromParams(params, "collection"))
	title := strings.TrimSpace(stringFromParams(params, "title"))
	text := stringFromParams(params, "text")
	if collection == "" || title == "" || strings.TrimSpace(text) == "" {
		writeHookError(conn, "knowledge_add needs a collection, a title and the text")
		return
	}
	note, err := h.Sess.KnowledgeAdd(collection, title, text)
	if err != nil {
		writeHookError(conn, "knowledge_add: "+err.Error())
		return
	}
	writeHookResult(conn, map[string]any{"text": note})
}

// handleRunPipeline serves gohort.run_pipeline: the app's pipeline run to the
// end on the input, and its final output. Granted by "run_pipeline".
func (h *SandboxHook) handleRunPipeline(conn net.Conn, params map[string]interface{}) {
	if h.Sess == nil || h.Sess.RunPipeline == nil {
		writeHookError(conn, "run_pipeline is only for a custom app's data sources and actions")
		return
	}
	input := strings.TrimSpace(stringFromParams(params, "input"))
	if input == "" {
		writeHookError(conn, "run_pipeline needs an input")
		return
	}
	out, err := h.Sess.RunPipeline(strings.TrimSpace(stringFromParams(params, "pipeline")), input)
	if err != nil {
		writeHookError(conn, "run_pipeline: "+err.Error())
		return
	}
	writeHookResult(conn, map[string]any{"text": out})
}

// handleStoreCommand serves gohort.store_command: a file store's registered
// command on one of its folders. Granted by "store_command"; whether this app
// may use that store's commands is the store's own grant, checked inside.
func (h *SandboxHook) handleStoreCommand(conn net.Conn, params map[string]interface{}) {
	if h.Sess == nil || h.Sess.StoreCommand == nil {
		writeHookError(conn, "store_command is only for an app an admin has granted a file store")
		return
	}
	out, err := h.Sess.StoreCommand(stringFromParams(params, "store"), stringFromParams(params, "folder"),
		stringFromParams(params, "command"), stringFromParams(params, "input"))
	if err != nil {
		writeHookError(conn, "store_command: "+err.Error())
		return
	}
	writeHookResult(conn, map[string]any{"text": out})
}

// handleStoreAction serves gohort.store_action: one of a store command's
// mapped actions. Granted by "store_action"; the store's grant and the
// command's approval are checked inside.
func (h *SandboxHook) handleStoreAction(conn net.Conn, params map[string]interface{}) {
	if h.Sess == nil || h.Sess.StoreAction == nil {
		writeHookError(conn, "store_action is only for an app an admin has granted a file store")
		return
	}
	values, _ := params["values"].(map[string]interface{})
	out, err := h.Sess.StoreAction(stringFromParams(params, "store"), stringFromParams(params, "command"),
		stringFromParams(params, "action"), values)
	if err != nil {
		writeHookError(conn, "store_action: "+err.Error())
		return
	}
	writeHookResult(conn, map[string]any{"text": out})
}

// handleNotify serves gohort.notify: a notice to the person an app's action
// ran for. Granted by "notify", which only an action's run carries.
func (h *SandboxHook) handleNotify(conn net.Conn, params map[string]interface{}) {
	if h.Sess == nil || h.Sess.Notify == nil {
		writeHookError(conn, "notify is for an app's actions: a data source runs on every page load, where a notice would only be noise")
		return
	}
	out, err := h.Sess.Notify(stringFromParams(params, "title"), stringFromParams(params, "body"))
	if err != nil {
		writeHookError(conn, err.Error())
		return
	}
	writeHookResult(conn, map[string]any{"text": out})
}

// handleQuery serves gohort.query: the app's records that meet a query,
// asked while the script runs (its declared reads are the fixed case, with
// no call). Granted by "query", which an app's scripts carry.
func (h *SandboxHook) handleQuery(conn net.Conn, params map[string]interface{}) {
	if h.Sess == nil || h.Sess.RecordQuery == nil {
		writeHookError(conn, "query is for an app's data sources and actions: it reads the app's records")
		return
	}
	q, _ := params["query"].(map[string]interface{})
	b, _ := json.Marshal(q)
	recs, next, err := h.Sess.RecordQuery(string(b))
	if err != nil {
		writeHookError(conn, "query: "+err.Error())
		return
	}
	writeHookResult(conn, map[string]any{"records": recs, "next": next})
}

// handleDB serves gohort.database: an app's database, by tier and table,
// through the run's AppDatabase. Granted by "db", which an app's data
// sources and actions carry.
func (h *SandboxHook) handleDB(conn net.Conn, params map[string]interface{}) {
	if h.Sess == nil || h.Sess.AppDatabase == nil {
		writeHookError(conn, "database is for an app's data sources and actions: it reaches the app's database")
		return
	}
	op := stringFromParams(params, "op")
	out, err := h.Sess.AppDatabase(op, params)
	if err != nil {
		writeHookError(conn, "database: "+err.Error())
		return
	}
	writeHookResult(conn, map[string]any{"result": out})
}

// handleStorePull serves gohort.store_pull: a file or folder copied into a store from
// the store it pulls from. Granted by "store_pull"; the store's grant decides.
func (h *SandboxHook) handleStorePull(conn net.Conn, params map[string]interface{}) {
	if h.Sess == nil || h.Sess.StorePull == nil {
		writeHookError(conn, "store_pull is only for an app an admin has granted a file store")
		return
	}
	replace, _ := params["replace"].(bool)
	out, err := h.Sess.StorePull(stringFromParams(params, "store"), stringFromParams(params, "item"), replace)
	if err != nil {
		writeHookError(conn, "store_pull: "+err.Error())
		return
	}
	writeHookResult(conn, map[string]any{"text": out})
}

// handleStoreSpace serves gohort.store_space: how full a store the app was
// granted is, by the figures a write into it is checked against.
func (h *SandboxHook) handleStoreSpace(conn net.Conn, params map[string]interface{}) {
	if h.Sess == nil || h.Sess.StoreSpace == nil {
		writeHookError(conn, "store_space is only for an app an admin has granted a file store")
		return
	}
	used, limit, left, err := h.Sess.StoreSpace(stringFromParams(params, "store"))
	if err != nil {
		writeHookError(conn, "store_space: "+err.Error())
		return
	}
	writeHookResult(conn, map[string]any{"used": used, "cap": limit, "left": left})
}

// --- method handlers ---

// The git relay's bounds. A request is git's want/have negotiation, held to
// what a fetch sends (sandbox.UploadPackRequest, which explains the number:
// 2 MiB unpacked, some 40,000 refs); the most read off the wire is the same,
// since git gzips only to make it smaller. A reply can be a whole
// repository's pack, so it streams, and stops at the cap rather than
// filling the disk.
const (
	gitRelayMaxRequest  = sandbox.UploadPackMaxRequest
	gitRelayMaxResponse = 1 << 30
	gitRelayTimeout     = 30 * time.Minute
	// relayPlainMaxBody bounds a plain-http request's body, which is read
	// whole to look for a handed-out key before it is sent.
	relayPlainMaxBody = 16 << 20
)

// gitCheckRunRefusal answers git's fetch request from an app check's run.
const gitCheckRunRefusal = "NOT SENT: this is an app check, which sends nothing outward, and git's fetch sends a request body. Check what the app does with a repository instead, or clone by hand."

// gitRelayHeaders are the request headers git's smart HTTP needs passed on.
// Nothing else crosses: in particular no Authorization, which a credential
// adds on this side or nobody does.
var gitRelayHeaders = []string{"Content-Type", "Accept", "Content-Encoding", "Git-Protocol", "User-Agent"}

// gitRelayRefusal holds the relay to what a git fetch sends: the ref
// advertisement (GET .../info/refs?service=git-upload-pack) and the pack
// request (POST .../git-upload-pack). It is a way for git to fetch, not a
// general way out of the sandbox, and a push (git-receive-pack) changes
// something outside gohort, so it is refused by name. Empty when allowed.
func gitRelayRefusal(method string, u *neturl.URL) string {
	path, service := u.EscapedPath(), u.Query().Get("service")
	switch {
	case strings.HasSuffix(path, "/git-receive-pack") || service == "git-receive-pack":
		return "git push is not available here: gohort relays git's fetches (clone, fetch, pull, ls-remote), not pushes, which change something outside it"
	case method == http.MethodGet && strings.HasSuffix(path, "/info/refs") && service == "git-upload-pack":
		return ""
	case method == http.MethodPost && strings.HasSuffix(path, "/git-upload-pack"):
		return ""
	}
	return fmt.Sprintf("git: the relay carries git's fetch requests only (info/refs and git-upload-pack over smart HTTP), not %s %s", method, path)
}

// handleRelay serves one connection from the run's loopback relay
// (core/sandbox relay.go): the forwarder there is a byte pipe, so the HTTP is
// read here. One request per connection, by its form:
//
//   - "/<token>/https/<host>/<path>" (and http, and ssh for git@host:path) is
//     git's: a remote URL the git stand-in rewrote. The fetch grant; the
//     token in the path.
//   - "CONNECT host:443" is a tunnel, and an absolute "http://..." URL a
//     plain request: an ordinary HTTP client's proxy traffic. The proxy
//     grant; the token as the proxy password.
//
// The token is the run's own, because on macOS the relay listens on the
// host's shared loopback, where any process could reach it.
func (h *SandboxHook) handleRelay(conn net.Conn, br *bufio.Reader) {
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	req, err := http.ReadRequest(br)
	if err != nil {
		Log("[hook/relay] could not read the request from the run: %v", err)
		h.relayNote("the relay could not read the request: " + err.Error())
		relayReply(conn, http.StatusBadRequest, "gohort: the relay could not read the request: "+err.Error())
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	if h.Sess == nil {
		relayReply(conn, http.StatusBadGateway, "the relay has no session to act for")
		return
	}
	switch {
	case req.Method == http.MethodConnect && req.Host == credConnTarget:
		h.relayCredential(conn, br, req)
	case req.Method == http.MethodConnect:
		h.relayConnect(conn, br, req)
	case req.URL.IsAbs():
		h.relayPlain(conn, req)
	default:
		h.relayGit(conn, req)
	}
}

// relayReply answers a relay request with a status and a one-line reason.
func relayReply(conn net.Conn, status int, msg string, header ...string) {
	var extra strings.Builder
	for i := 0; i+1 < len(header); i += 2 {
		extra.WriteString(header[i] + ": " + header[i+1] + "\r\n")
	}
	fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n%s\r\n%s\n",
		status, http.StatusText(status), len(msg)+1, extra.String(), msg)
}

// relayProxyAuthorized reports whether a proxy request carries the run's
// token as its password (http://gohort:<token>@127.0.0.1:<port>).
func (h *SandboxHook) relayProxyAuthorized(req *http.Request) bool {
	auth := req.Header.Get("Proxy-Authorization")
	enc, ok := strings.CutPrefix(auth, "Basic ")
	if !ok {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(enc))
	if err != nil {
		return false
	}
	_, pass, _ := strings.Cut(string(raw), ":")
	return h.carriesRunToken(pass)
}

// carriesRunToken reports whether tok is this run's token. A hook with no
// token (never made by NewSandboxHook) accepts nothing.
func (h *SandboxHook) carriesRunToken(tok string) bool {
	return h.RelayToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(h.RelayToken)) == 1
}

// relayGitTarget is the remote a rewritten git URL stood for: the path after
// the token is /https/<host>/<path>, /http/<host>/<path>, or /ssh/<host>:<path>
// (git@host:path) or /ssh/<host>/<path> (ssh://git@host/path); an ssh remote
// is fetched over https from the same host, the way most hosts serve both.
func relayGitTarget(rest, rawQuery string) string {
	kind, tail, _ := strings.Cut(rest, "/")
	switch kind {
	case "https", "http":
	case "ssh":
		host, path, _ := strings.Cut(tail, "/")
		if h, first, ok := strings.Cut(host, ":"); ok {
			host, path = h, first+"/"+path
			path = strings.TrimSuffix(path, "/")
		}
		kind, tail = "https", host+"/"+path
	default:
		return ""
	}
	u := kind + "://" + tail
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	return u
}

// relayGit sends one request of git's smart HTTP for the git stand-in
// (core/sandbox/git_shim.go), under the rules every request from the sandbox
// meets: credentialRoute, public hosts only without a credential, Private
// mode. A credential covering the host is added here, so the token never
// enters the sandbox and the clone keeps the plain URL. A git fetch reads,
// whatever its HTTP method, so it is held to a credential's rules for reads.
func (h *SandboxHook) relayGit(conn net.Conn, req *http.Request) {
	token, rest, _ := strings.Cut(strings.TrimPrefix(req.URL.EscapedPath(), "/"), "/")
	if !h.carriesRunToken(token) {
		relayReply(conn, http.StatusForbidden, "not this run's relay")
		return
	}
	fail := func(status int, msg string) {
		h.relayNote(msg)
		relayReply(conn, status, msg)
	}
	if !h.granted("fetch") {
		fail(http.StatusForbidden, "git: this run may not fetch (it has no fetch grant)")
		return
	}
	rawURL := relayGitTarget(rest, req.URL.RawQuery)
	u, err := neturl.Parse(rawURL)
	if rawURL == "" || err != nil || u.Host == "" || u.User != nil {
		fail(http.StatusBadRequest, "git: not an address git can fetch from: "+req.URL.Path)
		return
	}
	if why := gitRelayRefusal(req.Method, u); why != "" {
		fail(http.StatusForbidden, why)
		return
	}
	// A fetch reads, so nobody is asked and no trust is needed; but its
	// request goes out, so a site set to Never is refused, and an app
	// check, which sends nothing outward, sends no fetch request.
	if req.Method == http.MethodPost && h.Sess.CheckRun {
		fail(http.StatusForbidden, gitCheckRunRefusal)
		return
	}
	if why, blocked := (OutboundWrite{Method: "GIT " + req.Method, URL: rawURL, Host: writeHostOf(rawURL), Owner: h.Sess.Username, Actor: outbound.ActorOf(h.Sess.Context())}).Blocked(); blocked {
		fail(http.StatusForbidden, why)
		return
	}
	// ReadRequest has already undone a chunked upload.
	body, err := io.ReadAll(io.LimitReader(req.Body, gitRelayMaxRequest+1))
	if err != nil || len(body) > gitRelayMaxRequest {
		fail(http.StatusRequestEntityTooLarge, fmt.Sprintf("git: a request over %s is more than the relay carries", HumanSize(gitRelayMaxRequest)))
		return
	}
	// The body is what git's fetch sends, or it does not go.
	plain := body
	if req.Method == http.MethodPost {
		var why string
		if plain, why = sandbox.UploadPackRequest(body, req.Header.Get("Content-Encoding")); why != "" {
			fail(http.StatusBadRequest, "git: "+why)
			return
		}
	} else if len(body) > 0 {
		fail(http.StatusBadRequest, "git: a ref listing carries no body")
		return
	}
	headers := map[string]string{}
	for _, k := range gitRelayHeaders {
		if v := req.Header.Get(k); v != "" {
			headers[k] = v
		}
	}
	if why := h.keyLeavingHTTP(rawURL, headers, plain); why != "" {
		fail(http.StatusForbidden, strings.Replace(why, "fetch refused", "git refused", 1))
		return
	}
	var (
		resp *http.Response
		done func(int64)
	)
	credName, refusal := h.credentialRoute(rawURL, http.MethodGet, "", nil)
	switch {
	case refusal != "":
		fail(http.StatusForbidden, refusal)
		return
	case credName != "":
		Log("[hook/relay] git %s %s via credential %q", req.Method, rawURL, credName)
		resp, done, err = Secure().OpenStream(h.Sess, credName, StreamRequest{URL: rawURL, Method: req.Method, Headers: headers, Body: bytes.NewReader(body), Timeout: gitRelayTimeout})
		if err != nil {
			fail(http.StatusBadGateway, "git (credential "+credName+"): "+err.Error())
			return
		}
	default:
		if what := h.refusedHost(u.Hostname()); what != "" {
			fail(http.StatusForbidden, fmt.Sprintf("git: refusing to reach %s, same rule as fetch_url", what))
			return
		}
		baseCtx, releaseConn := h.Sess.Network.DeriveCancelCtx(context.Background())
		ctx, cancel := context.WithTimeout(baseCtx, gitRelayTimeout)
		out, rerr := http.NewRequestWithContext(ctx, req.Method, rawURL, bytes.NewReader(body))
		if rerr == nil {
			for k, v := range headers {
				out.Header.Set(k, v)
			}
			Log("[hook/relay] git %s %s", req.Method, rawURL)
			// fetch_url's reach, checked on the address dialled, redirects
			// included (sourcehooks.FetchHTTPClient).
			resp, rerr = sourcehooks.FetchHTTPClient(h.publicOnly()).Do(out)
		}
		if rerr != nil {
			cancel()
			releaseConn()
			fail(http.StatusBadGateway, "git: "+rerr.Error())
			return
		}
		done = func(int64) { resp.Body.Close(); cancel(); releaseConn() }
	}
	if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && credName == "" {
		h.relayNote(fmt.Sprintf("%s asked for a sign-in, and no credential of yours covers it. To fetch a private repository, add a credential covering https://%s, or add that server to an existing one's Also covers", u.Host, u.Host))
	}
	n := relayResponse(conn, resp)
	done(n)
	if n >= gitRelayMaxResponse {
		h.relayNote(fmt.Sprintf("a reply was cut at the relay's limit of %s: the repository is larger than a sandbox clone takes", HumanSize(gitRelayMaxResponse)))
	}
}

// relayDial opens a tunnel's connection, and relayConnectPorts are the ports
// a tunnel may reach. Variables so a test can aim a tunnel at a server of its
// own; anywhere else, fetch_url's reach (a ctx marked WithNetworkReach adds
// this network, never a metadata address; checked on the address dialled)
// and https's port only. A tunnel is raw TCP that gohort cannot read, so it
// carries HTTPS and nothing else: not ssh, not mail, not a database.
var (
	relayDial = func(ctx context.Context, addr string) (net.Conn, error) {
		if sourcehooks.NetworkReachIn(ctx) {
			return sourcehooks.NetworkDialer().DialContext(ctx, "tcp", addr)
		}
		return sourcehooks.PublicDialer().DialContext(ctx, "tcp", addr)
	}
	relayConnectPorts = map[string]bool{"443": true}
)

// relayTunnelMax bounds one tunnel's life.
const relayTunnelMax = 30 * time.Minute

// relayProxyRefused answers a proxy request that may not go, and reports
// whether it did: it needs this run's token and the proxy grant.
// publicOnly is the run keeping to public addresses: a turn for a person
// outside gohort. Any other reaches this network as well, every address but
// a cloud metadata one.
func (h *SandboxHook) publicOnly() bool { return h.Sess.ForOutsideParty() }

// refusedHost is "" when the run may reach host, or the host named as what
// it is: a non-public host for a run that keeps to public addresses, or a
// cloud metadata address.
func (h *SandboxHook) refusedHost(host string) string {
	if !hostRefusedFor(host, h.publicOnly()) {
		return ""
	}
	if h.publicOnly() {
		return "non-public host " + host
	}
	return host + ", a cloud metadata address"
}

func (h *SandboxHook) relayProxyRefused(conn net.Conn, req *http.Request) bool {
	if !h.relayProxyAuthorized(req) {
		relayReply(conn, http.StatusProxyAuthRequired, "this proxy is the sandbox run's own: use the HTTPS_PROXY it was given", "Proxy-Authenticate", `Basic realm="gohort"`)
		return true
	}
	if !h.granted("proxy") {
		relayReply(conn, http.StatusForbidden, "this run has no proxy grant: reach the network with fetch_url or curl, or declare proxy in the tool's hook_capabilities")
		return true
	}
	return false
}

// relayConnect opens a tunnel for an HTTPS client: CONNECT host:443 to a
// public address that is a package registry or a site the owner has trusted
// (ToolSession.OutboundTunnelRefusal), then bytes both ways until either
// side closes, Private mode turns on, or relayTunnelMax passes. gohort sees the host, the port and
// how much went each way, which is what the log records; it cannot see the
// contents, and adds no credential (curl and fetch_url do that).
func (h *SandboxHook) relayConnect(conn net.Conn, br *bufio.Reader, req *http.Request) {
	if h.relayProxyRefused(conn, req) {
		return
	}
	host, port, err := net.SplitHostPort(req.Host)
	if err != nil || !relayConnectPorts[port] {
		relayReply(conn, http.StatusForbidden, fmt.Sprintf("the proxy tunnels https (port 443) only, not %s", req.Host))
		return
	}
	// A tunnel's method is out of sight, so a read and an upload look the
	// same: it goes to a package registry or a site the owner trusts, and
	// anything else is refused (and queued for them on an unattended run).
	if refusal := h.Sess.OutboundTunnelRefusal(host); refusal != "" {
		h.relayNote(refusal)
		relayReply(conn, http.StatusForbidden, refusal)
		return
	}
	baseCtx, releaseConn := h.Sess.Network.DeriveCancelCtx(context.Background())
	defer releaseConn()
	ctx, cancel := context.WithTimeout(baseCtx, relayTunnelMax)
	defer cancel()
	dialCtx, dialCancel := context.WithTimeout(ctx, 30*time.Second)
	if !h.publicOnly() {
		dialCtx = sourcehooks.WithNetworkReach(dialCtx)
	}
	up, err := relayDial(dialCtx, req.Host)
	dialCancel()
	if err != nil {
		Log("[hook/relay] tunnel to %s refused: %v", req.Host, err)
		relayReply(conn, http.StatusBadGateway, fmt.Sprintf("could not open %s: %v", host, err))
		return
	}
	defer up.Close()
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	// Bytes the client sent after its CONNECT, already read into br.
	if n := br.Buffered(); n > 0 {
		pending, _ := br.Peek(n)
		if _, err := up.Write(pending); err != nil {
			return
		}
	}
	start := time.Now()
	deadline := start.Add(relayTunnelMax)
	_ = conn.SetDeadline(deadline)
	_ = up.SetDeadline(deadline)
	go func() { // Private mode on, or the bound passed: close both ends
		<-ctx.Done()
		conn.Close()
		up.Close()
	}()
	var sent, received int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sent, _ = io.Copy(up, conn)
		if cw, ok := up.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		}
	}()
	received, _ = io.Copy(conn, up)
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	}
	wg.Wait()
	Log("[hook/relay] tunnel %s: %s sent, %s received, %s", req.Host, HumanSize(sent), HumanSize(received), time.Since(start).Round(time.Millisecond))
}

// relayPlain sends one plain-http request for a proxy client, to a public
// address, redirects handed back rather than followed (the client follows
// its own), and the reply streamed back.
func (h *SandboxHook) relayPlain(conn net.Conn, req *http.Request) {
	if h.relayProxyRefused(conn, req) {
		return
	}
	if req.URL.Scheme != "http" {
		relayReply(conn, http.StatusBadRequest, "an https request through the proxy is a CONNECT tunnel")
		return
	}
	if what := h.refusedHost(req.URL.Hostname()); what != "" {
		relayReply(conn, http.StatusForbidden, fmt.Sprintf("refusing to reach %s, same rule as fetch_url", what))
		return
	}
	// Plain HTTP shows its method, unlike a CONNECT tunnel, so a write to a
	// host the owner has not trusted meets the fetch hook's rule. No
	// credential is ever added on this path, so every host is uncovered.
	if refusal := h.Sess.OutboundWriteRefusal(req.Method, req.URL.String(), false); refusal != "" {
		h.relayNote(refusal)
		relayReply(conn, http.StatusForbidden, refusal)
		return
	}
	// Read whole, to look for a handed-out key in it before it goes.
	body, err := io.ReadAll(io.LimitReader(req.Body, relayPlainMaxBody+1))
	if err != nil || len(body) > relayPlainMaxBody {
		relayReply(conn, http.StatusRequestEntityTooLarge, fmt.Sprintf("a request body over %s is more than the proxy carries", HumanSize(relayPlainMaxBody)))
		return
	}
	baseCtx, releaseConn := h.Sess.Network.DeriveCancelCtx(context.Background())
	defer releaseConn()
	ctx, cancel := context.WithTimeout(baseCtx, gitRelayTimeout)
	defer cancel()
	out := req.Clone(ctx)
	out.RequestURI = ""
	for _, k := range []string{"Proxy-Authorization", "Proxy-Connection", "Connection", "Keep-Alive"} {
		out.Header.Del(k)
	}
	sent := map[string]string{}
	for k := range out.Header {
		sent[k] = strings.Join(out.Header.Values(k), ", ")
	}
	if why := h.keyLeavingHTTP(req.URL.String(), sent, body); why != "" {
		h.relayNote(why)
		relayReply(conn, http.StatusForbidden, why)
		return
	}
	out.Body, out.ContentLength, out.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
	client := sourcehooks.FetchHTTPClient(h.publicOnly())
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(out)
	if err != nil {
		relayReply(conn, http.StatusBadGateway, err.Error())
		return
	}
	defer resp.Body.Close()
	n := relayResponse(conn, resp)
	Log("[hook/relay] %s %s: %d, %s", req.Method, req.URL.Redacted(), resp.StatusCode, HumanSize(n))
}

// relayResponse writes resp back through the relay, its body streamed up to
// gitRelayMaxResponse and the connection closed after it, and returns the
// bytes of body written.
func relayResponse(conn net.Conn, resp *http.Response) int64 {
	_ = conn.SetDeadline(time.Now().Add(gitRelayTimeout))
	var head strings.Builder
	fmt.Fprintf(&head, "HTTP/1.1 %d %s\r\n", resp.StatusCode, http.StatusText(resp.StatusCode))
	for k, vs := range resp.Header {
		switch strings.ToLower(k) {
		case "content-length", "transfer-encoding", "connection", "keep-alive", "proxy-connection", "set-cookie":
			continue // framed here, closed after, and a cookie is the server's to this side
		}
		for _, v := range vs {
			head.WriteString(k + ": " + v + "\r\n")
		}
	}
	head.WriteString("Connection: close\r\n\r\n")
	if _, err := io.WriteString(conn, head.String()); err != nil {
		return 0
	}
	n, err := io.Copy(conn, io.LimitReader(resp.Body, gitRelayMaxResponse))
	if err != nil {
		Log("[hook/relay] reply stopped after %s: %v", HumanSize(n), err)
	}
	return n
}

// handleDescribe serves gohort.describe: a script names a file it made (a
// song's title, what a picture shows), kept with the file (core/filenotes)
// and shown wherever the agent sees it. Only a file in the run's own folder,
// symlinks resolved, so a script cannot write notes about anything else.
func (h *SandboxHook) handleDescribe(conn net.Conn, params map[string]interface{}) {
	title := strings.TrimSpace(stringFromParams(params, "title"))
	path := strings.TrimSpace(stringFromParams(params, "path"))
	if title == "" || path == "" {
		writeHookError(conn, "describe needs a path and a title")
		return
	}
	root, err := filepath.EvalSymlinks(h.workspaceDir)
	if err != nil || h.workspaceDir == "" {
		writeHookError(conn, "describe: this run has no folder to name files in")
		return
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		writeHookError(conn, "describe: no such file: "+path)
		return
	}
	if rel, err := filepath.Rel(root, real); err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		writeHookError(conn, "describe: only a file in this run's own folder can be named")
		return
	}
	if info, err := os.Stat(real); err != nil || !info.Mode().IsRegular() {
		writeHookError(conn, "describe: not a file: "+path)
		return
	}
	filenotes.SetTitle(root, real, title)
	writeHookResult(conn, map[string]interface{}{"text": filepath.Base(real) + " is " + filenotes.LineFor(root, real)})
}

// credentialRoute decides how a request from inside the sandbox to rawURL
// goes, as the LLM-callable fetch_url decides it: through the credential that
// covers the host (its name), out with none (""), or not at all (a refusal,
// worded for the script). method is what the call does, for a credential
// that asks before some calls. One decision for every path a sandboxed
// request takes (a script's fetch, curl, the git relay), so none of them is
// a way around another.
func (h *SandboxHook) credentialRoute(rawURL, method, body string, headers map[string]any) (credName, refusal string) {
	user := sessUsername(h.Sess)
	credName, rerr := Secure().autoRouteFor(h.Sess, rawURL)
	switch {
	case rerr != nil:
		return "", rerr.Error()
	case credName == "":
		if err := Secure().SecuredCoverRefusal(rawURL, user, h.ToolName != ""); err != nil {
			return "", "fetch refused: " + err.Error()
		}
		return "", ""
	case h.ToolName == "" && h.Sess.DirectCredentialRefusal != nil && h.Sess.DirectCredentialRefusal(credName) != "":
		// An agent's own workspace script, not an authored tool: the same
		// rule as its fetch_url tool. An authored tool IS the bound path.
		return "", "fetch refused: " + h.Sess.DirectCredentialRefusal(credName)
	case h.Sess.CredentialDenied(credName):
		// Credential scope: mirror the LLM fetch_url — a covered host whose
		// credential is denied for this agent is blocked, not routed, so a
		// script can't bypass the scope pill by fetching the host directly.
		return "", "fetch blocked: host is served by credential \"" + credName + "\", which this agent is not allowed to use (revoked in its credential scope)"
	case credentialAsksBefore(credName, user, method, rawURL, body, headers):
		// A credential that asks before this call is not reached by a
		// plain fetch, which no consent gate sees: a tool declares
		// fetch_via for it, and the call is confirmed like the tool's own.
		return "", "fetch refused: credential \"" + credName + "\" asks before " + method + " calls, so a script reaches it through fetch_via:" + credName + " declared on the tool, where the call can be confirmed"
	}
	return credName, ""
}

// handleFetch proxies an HTTP request through gohort's network
// stack. Capped at 10MiB response and 30s default timeout — the
// sandbox can't escalate either. The request's ctx derives from
// the session's NetworkConnector so a Private toggle mid-flight
// CANCELS this call (returns context.Canceled to the script)
// rather than letting it complete.
// hookSaveTarget is where a script's save_to lands in wsDir, and its path
// there, with the folder it goes in made. No link on the way, checked before
// anything is made along it: the server writes this, and a folder the script
// swapped for a link would have it write wherever that points.
func hookSaveTarget(wsDir, saveTo string) (string, string, error) {
	if filepath.IsAbs(saveTo) {
		rel, err := filepath.Rel(filepath.Clean(wsDir), filepath.Clean(saveTo))
		if err != nil || strings.HasPrefix(rel, "..") || rel == ".." {
			return "", "", errString("save_to absolute path must fall under the workspace dir (or pass a workspace-relative path)")
		}
		saveTo = rel
	} else if strings.Contains(saveTo, "..") {
		return "", "", errString("save_to must not contain parent-traversal segments")
	}
	savePath, err := ResolveWorkspacePath(wsDir, saveTo)
	if err != nil {
		return "", "", errString("save_to: " + err.Error())
	}
	// Inside the workspace as it is made, not as it was checked above: the
	// script asking for this is running, and can swap a folder for a link.
	if err := safefile.MkdirAllIn(wsDir, filepath.Dir(savePath), 0700); err != nil {
		return "", "", errString("create parent dir for save_to: " + err.Error())
	}
	return savePath, saveTo, nil
}

func (h *SandboxHook) handleFetch(conn net.Conn, params map[string]interface{}) {
	rawURL, _ := params["url"].(string)
	if rawURL == "" {
		writeHookError(conn, "fetch requires url")
		return
	}
	// Same URL validation + SSRF guard the LLM-callable fetch_url tool
	// uses (tools/websearch/websearch.go). Keeps the two surfaces 1:1
	// on what they accept — a script can't reach hosts the LLM tool
	// refuses, and vice versa. Only the OUTPUT shape differs (script
	// gets raw body in a dict; LLM gets extracted text with a preamble
	// wrap). See feedback_shell_tool_symmetry.
	parsed, err := neturl.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		writeHookError(conn, "fetch refused: url must be an http:// or https:// URL"+SameOriginURLHint(rawURL))
		return
	}
	// Refuse URLs with raw whitespace — almost always an unencoded
	// f-string substitution like f"...?name={city}" where city is
	// "Santa Cruz". Go's http.Client will accept and forward the
	// request but the upstream server typically responds with a 400
	// + empty body / HTML error page, and the script then crashes
	// downstream with JSONDecodeError when it tries to parse the
	// empty body. Catch here so the error is directive instead of
	// cryptic. The fix is urllib.parse.quote() on user-supplied
	// values before stitching into the URL.
	for i := 0; i < len(rawURL); i++ {
		c := rawURL[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			writeHookError(conn, fmt.Sprintf("fetch refused: URL contains unescaped whitespace at position %d (%q), likely an unencoded f-string param. Wrap user-supplied values with urllib.parse.quote() before stitching them into the URL: from urllib.parse import quote; url = f\"...?q={quote(city)}\"", i, rawURL))
			return
		}
	}
	if why := h.keyLeaving(rawURL, params); why != "" {
		writeHookError(conn, why)
		return
	}
	// Credential auto-route — symmetry with the LLM-callable fetch_url
	// (tools/websearch): a plain fetch to a credential-covered host dispatches
	// THROUGH the credential (auth injected server-side) instead of going out
	// anonymous and 401'ing. Lets a script rely on gohort.fetch / fetch_url for
	// covered APIs without declaring fetch_via — the common case just works.
	// NOTE: this intentionally does NOT require a fetch_via:<cred> capability
	// (matching the LLM tool, which has no per-credential gate); the credential
	// still bounds sends to its own host + AllowedURLPattern and logs to its
	// audit ledger.
	//
	// This runs BEFORE the non-public-host refusal below: a covered INTERNAL
	// host (a self-hosted API on .local / a private IP that an admin registered
	// as a credential's BaseURL) must dispatch through that credential, exactly
	// as the LLM-callable fetch_url_<cred> tool already does. Refusing it here
	// on the "non-public host" rule — before the auto-route — is the bug that
	// made an internal credential unreachable from a script once its host got
	// scoped behind a credential. Only hosts covered by NO credential fall
	// through to the SSRF refusal.
	if h != nil && h.Sess != nil {
		if credName, refusal := h.credentialRoute(rawURL, hookMethod(params), hookBody(params), hookHeaders(params)); refusal != "" {
			writeHookError(conn, refusal)
			return
		} else if credName != "" {
			method := "GET"
			if m, ok := params["method"].(string); ok && m != "" {
				method = strings.ToUpper(strings.TrimSpace(m))
			}
			// The script's headers and save_to ride along, and the body is read
			// under the piped cap: a script consumes it, not a model. Only url,
			// method and body used to pass, so save_to silently wrote nothing
			// and a 263 KB response came back cut at 256 KiB.
			args := map[string]interface{}{"url": rawURL, "method": method, "__pipe_following": true, scriptReadsArg: true}
			if b, ok := params["body"].(string); ok && b != "" {
				args["body"] = b
			}
			if hdrs, ok := params["headers"].(map[string]interface{}); ok && len(hdrs) > 0 {
				args["request_headers"] = hdrs
			}
			saveTo, _ := params["save_to"].(string)
			if saveTo = strings.TrimSpace(saveTo); saveTo != "" {
				args["save_to"] = saveTo
			}
			raiseCallTimeout(args, params)
			Log("[hook/fetch] auto-routing credential-covered URL via %q: %s", credName, rawURL)
			out, derr := Secure().DispatchToolCallArgs(h.Sess, credName, args)
			if derr != nil {
				writeHookError(conn, "fetch (credential "+credName+"): "+derr.Error())
				return
			}
			// DispatchToolCallArgs returns "HTTP <code> <text>\n<body>". Parse the
			// numeric code so the script keeps the plain-fetch {status:int} shape.
			status, respBody := 200, out
			if strings.HasPrefix(out, "HTTP ") {
				line := out
				if nl := strings.IndexByte(out, '\n'); nl >= 0 {
					line, respBody = out[:nl], out[nl+1:]
				}
				if f := strings.Fields(line); len(f) >= 2 {
					if code, err := strconv.Atoi(f[1]); err == nil {
						status = code
					}
				}
			}
			result := map[string]interface{}{
				"status":  status,
				"headers": map[string]string{"X-Gohort-Fetched-Via": "credential:" + credName},
				"body":    respBody,
			}
			if saveTo != "" {
				result["path"] = saveTo // the same key a plain save_to fetch returns
			}
			writeHookResult(conn, result)
			return
		}
	}
	// Non-public-host refusal — SSRF guard, now AFTER the credential auto-route
	// above so a covered internal host has already been dispatched. Anything
	// reaching here is covered by NO credential, so a private IP / .local /
	// .internal target is a genuine SSRF attempt and is refused, same rule as
	// the LLM-callable fetch_url tool.
	if what := h.refusedHost(parsed.Hostname()); parsed.Hostname() != "" && what != "" {
		writeHookError(conn, fmt.Sprintf("fetch refused: refusing to reach %s, same rule as the LLM-callable fetch_url tool", what))
		return
	}
	// A write to a host no credential covered (a covered one was routed
	// above). A script cannot wait for a person's answer, so an untrusted
	// host is refused with what to do instead, and a run nobody is watching
	// queues it for the owner. A hook with no session has no owner to ask
	// and is refused the same way.
	if refusal := h.session().OutboundWriteRefusal(hookMethod(params), rawURL, false); refusal != "" {
		writeHookError(conn, "fetch refused: "+refusal)
		return
	}

	// JS-heavy auto-route — match fetch_url's behavior so a URL that
	// works there also works in a script. When the host needs a real
	// browser (Reddit, Twitter/X, etc. — see core/js_domains.go),
	// dispatch through browse_page and return its raw output as body.
	// No preamble, no "Fetched X (N chars)" wrapper — same shape the
	// script would have received if it called gohort.browse_page(url)
	// directly. Status synthesized as 200 so the caller's normal
	// `if status != 200` guard passes; a special header marks the
	// route taken so anyone curious can see what happened. Plain-HTTP
	// failure falls through; never harder than plain fetch alone.
	if ShouldAutoBrowseURL(rawURL) && BrowserFetchFunc != nil {
		Log("[hook/fetch] auto-routing JS-heavy URL via browse_page: %s", rawURL)
		callStart := time.Now()
		// Use the same byte cap as plain HTTP (10 MiB). Scripts process
		// the body programmatically; the 10000-char cap that fetch_url's
		// LLM-callable path uses is sized for LLM token budgets and is
		// too tight when a script asks for, e.g., a Reddit listing's
		// JSON (often 50-100KB for 25 posts).
		out, runErr := BrowseFor(h.Sess.FetchContext(), rawURL, 10*1024*1024)
		if runErr != nil {
			Log("[hook/fetch] browse_page auto-route failed for %s: %v (elapsed=%s), falling through to plain HTTP", rawURL, runErr, time.Since(callStart).Round(time.Millisecond))
		} else {
			Log("[hook/fetch] browse_page auto-route done elapsed=%s chars=%d", time.Since(callStart).Round(time.Millisecond), len(out))
			writeHookResult(conn, map[string]interface{}{
				"status":  200,
				"headers": map[string]string{"X-Gohort-Fetched-Via": "browse_page"},
				"body":    out,
			})
			return
		}
	}
	url := rawURL
	method := "GET"
	if m, ok := params["method"].(string); ok && m != "" {
		method = strings.ToUpper(m)
	}
	var body io.Reader
	if b, ok := params["body"].(string); ok && b != "" {
		body = strings.NewReader(b)
	}
	timeout := 30 * time.Second
	if t, ok := params["timeout"].(float64); ok && t > 0 && t < 300 {
		timeout = time.Duration(t * float64(time.Second))
	}
	// Derive a cancel ctx from the session connector so SetAllowed(false)
	// cancels this request mid-flight. Then layer the per-call timeout
	// on top so the request still respects its own deadline cap.
	var connector *NetworkConnector
	if h != nil && h.Sess != nil {
		connector = h.Sess.Network
	}
	baseCtx, releaseConn := connector.DeriveCancelCtx(context.Background())
	defer releaseConn()
	ctx, cancelTimeout := context.WithTimeout(baseCtx, timeout)
	defer cancelTimeout()

	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		writeHookError(conn, "build request: "+err.Error())
		return
	}
	// Default headers. UA matches fetch_url's browser-shaped article
	// path so anti-bot WAFs treat both surfaces identically. Accept
	// MUST be wide (*/*) — narrowing it to "text/html,..." causes
	// content-negotiating CDNs (Reddit's i.redd.it, etc.) to serve
	// the HTML wrapper instead of the actual file when the URL
	// points at binary content (.jpg, .png, etc.). curl's default is
	// also */*, which is why curl works against those endpoints when
	// our previous Accept didn't. Caller-supplied request_headers
	// below override either.
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	if hh, ok := params["headers"].(map[string]interface{}); ok {
		// Same raw-auth-header guard as the LLM-callable fetch_url
		// (tool/shell symmetry): a script inlining a key to a
		// credential-covered host must go through fetch_via instead.
		if gerr := CredentialAuthGuard(url, hh); gerr != nil {
			writeHookError(conn, gerr.Error())
			return
		}
		for k, v := range hh {
			if vs, ok := v.(string); ok {
				req.Header.Set(k, vs)
			}
		}
	}
	// NewBoundedHTTPClient applies the operator-configured Network
	// Timeouts (HTTPConnectTimeout for dial/TLS, HTTPRequestTimeout
	// for response-headers / TTFB). Matches the rest of gohort's
	// outbound HTTP — fetch_url, source hooks, etc. — so a dead host
	// fails at the configured request-timeout instead of stalling
	// until the script-side socket times out.
	// The address actually dialled is checked too (the host check above
	// reads the URL only): fetch_url's reach, redirects included.
	client := sourcehooks.FetchHTTPClient(h.publicOnly())
	Log("[hook/fetch] start %s %s (timeout=%s)", method, url, timeout)
	callStart := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		Log("[hook/fetch] done elapsed=%s error=%v", time.Since(callStart).Round(time.Millisecond), err)
		writeHookError(conn, "fetch: "+err.Error())
		return
	}
	defer resp.Body.Close()
	// iotimeout wraps the body with an IDLE-read deadline (resets on
	// every successful read). A slow-but-steady stream completes;
	// a stalled one fails fast. Same pattern the LLM clients use to
	// avoid hangs on slow servers. Sized to the call's timeout so the
	// idle window matches the caller's expectation.
	resp.Body = iotimeout.NewReadCloser(resp.Body, timeout)
	// save_to path — stream the response body straight to a workspace
	// file instead of returning bytes through the JSON envelope. Right
	// shape for binary downloads (images, PDFs, audio, video). Body in
	// the return dict becomes a short metadata line so the script's
	// downstream code can still introspect status / content-type
	// without expecting the actual bytes. Caps at 100MB to match the
	// LLM-callable fetch_url's save cap.
	if saveTo, ok := params["save_to"].(string); ok && strings.TrimSpace(saveTo) != "" {
		saveTo = strings.TrimSpace(saveTo)
		wsDir := ""
		if h != nil && h.Sess != nil {
			wsDir = strings.TrimSpace(h.Sess.WorkspaceDir)
		}
		if wsDir == "" {
			writeHookError(conn, "save_to requires a workspace: call from a tool that has WorkspaceDir set")
			return
		}
		// Resolve save_to into a workspace path. Accept either:
		//   1. a workspace-relative path ("meme.png", "out/img.jpg") — joined to wsDir
		//   2. an absolute path that falls UNDER the workspace dir — rewritten to its relative form
		// Reject anything that escapes (absolute outside workspace, "..", symlink traversal).
		// Auto-accepting absolute paths inside the workspace removes a class
		// of Builder retries — scripts often build absolute paths like
		// f"{os.environ['workspace']}/meme.png" expecting them to "just work."
		savePath, rel, err := hookSaveTarget(wsDir, saveTo)
		if err != nil {
			writeHookError(conn, err.Error())
			return
		}
		saveTo = rel
		f, ferr := safefile.CreateIn(wsDir, savePath, 0666)
		if ferr != nil {
			writeHookError(conn, "save_to create: "+ferr.Error())
			return
		}
		written, werr := io.Copy(f, io.LimitReader(resp.Body, 100*1024*1024+1))
		f.Close()
		if werr != nil {
			safefile.RemoveIn(wsDir, savePath)
			writeHookError(conn, "save_to write: "+werr.Error())
			return
		}
		if written > 100*1024*1024 {
			safefile.RemoveIn(wsDir, savePath)
			writeHookError(conn, "save_to: response exceeded 100MB cap")
			return
		}
		fetchDoneLog(resp.StatusCode)("[hook/fetch] done elapsed=%s status=%d saved=%dB path=%s", time.Since(callStart).Round(time.Millisecond), resp.StatusCode, written, saveTo)
		headers := make(map[string]string, len(resp.Header))
		for k, vs := range resp.Header {
			if len(vs) > 0 {
				headers[k] = vs[0]
			}
		}
		writeHookResult(conn, map[string]interface{}{
			"status":  resp.StatusCode,
			"headers": headers,
			"body":    fmt.Sprintf("[Saved %d bytes to %s]", written, saveTo),
			"path":    saveTo,
			"bytes":   written,
		})
		return
	}
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		Log("[hook/fetch] done elapsed=%s error=%v (read error after status=%d)", time.Since(callStart).Round(time.Millisecond), err, resp.StatusCode)
		writeHookError(conn, "read response: "+err.Error())
		return
	}
	// Log status + body size so a future "empty body" diagnostic
	// doesn't require sandbox-side print debugging. A 200 with 0
	// bytes is rare but legitimate; a 4xx/5xx with 0 bytes is the
	// "site blocked us" shape — both are now visible in the trace.
	fetchDoneLog(resp.StatusCode)("[hook/fetch] done elapsed=%s status=%d bytes=%d", time.Since(callStart).Round(time.Millisecond), resp.StatusCode, len(respBody))
	headers := make(map[string]string, len(resp.Header))
	for k, vs := range resp.Header {
		if len(vs) > 0 {
			headers[k] = vs[0]
		}
	}
	writeHookResult(conn, map[string]interface{}{
		"status":  resp.StatusCode,
		"headers": headers,
		"body":    string(respBody),
	})
}

// handleBrowsePage routes a script-side browse_page call through the
// framework's BrowsePageTool — a real headless Chromium that executes
// JavaScript and handles cookies. This is the script-callable
// counterpart of the LLM's browse_page tool: when a Python script's
// gohort.fetch(url) comes back blocked (403, captcha, Cloudflare
// interstitial, JS-required skeleton), the script can fall through to
// gohort.browse_page(url) for the same URL without leaving the sandbox.
//
// Capability gate: requires "browse_page" in HookCapabilities. The
// Private-mode network gate above also covers this (browse_page makes
// real outbound requests). Cost: 5-20s per call + Chromium overhead,
// so scripts should use fetch() as the default and reach for this only
// on a block.
//
// Returns a string of extracted text (up to ~10000 chars, matching the
// LLM-facing tool's cap). Failure returns a hook error with the
// underlying Chromium error.
func (h *SandboxHook) handleBrowsePage(conn net.Conn, params map[string]interface{}) {
	rawURL, _ := params["url"].(string)
	if rawURL == "" {
		writeHookError(conn, "browse_page requires url")
		return
	}
	if why := h.keyLeaving(rawURL, nil); why != "" {
		writeHookError(conn, strings.Replace(why, "fetch refused", "browse_page refused", 1))
		return
	}
	// Same URL validation + SSRF guard as gohort.fetch_url. browse_page
	// IS a fetch backend — Chromium dialing out to a URL — so the same
	// guards apply: http/https only, no loopback/private/localhost. The
	// LLM-callable browse_page tool has its own SSRF guard inside Run;
	// duplicating it here keeps the failure mode consistent (same
	// error message, same error path) and dodges a Chromium launch
	// for a URL we'd have refused anyway.
	parsed, err := neturl.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		writeHookError(conn, "browse_page refused: url must be an http:// or https:// URL"+SameOriginURLHint(rawURL))
		return
	}
	if err := RefuseHostFor(rawURL, h.publicOnly()); err != nil {
		writeHookError(conn, "browse_page refused: "+err.Error()+", same rule as the LLM-callable browse_page tool")
		return
	}
	// Same whitespace guard as fetch — almost always an unencoded
	// f-string substitution; surface a clear error instead of a
	// confusing browser timeout.
	for i := 0; i < len(rawURL); i++ {
		c := rawURL[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			writeHookError(conn, fmt.Sprintf("browse_page refused: URL contains unescaped whitespace at position %d (%q), likely an unencoded f-string param. Wrap user-supplied values with urllib.parse.quote() before stitching them into the URL.", i, rawURL))
			return
		}
	}
	if BrowserFetchFunc == nil {
		writeHookError(conn, "browse_page not available (browser package not linked into this build)")
		return
	}
	Log("[hook/browse_page] start %s", rawURL)
	callStart := time.Now()
	// Call BrowserFetchFunc directly — returns raw text. BrowsePageTool.Run
	// would wrap with "Fetched X via browser (N chars):" preamble, which is
	// the LLM-shaped surface, not what a script wants. See
	// feedback_shell_tool_symmetry.
	//
	// Cap at 10 MiB (same as plain HTTP) — scripts process bytes; the
	// 10000-char cap the LLM-callable BrowsePageTool.Run uses is sized
	// for LLM token budgets and would chop a verbose Reddit JSON
	// listing in half. Script side gets the full response.
	out, err := BrowseFor(h.Sess.FetchContext(), rawURL, 10*1024*1024)
	if err != nil {
		Log("[hook/browse_page] done elapsed=%s error=%v", time.Since(callStart).Round(time.Millisecond), err)
		writeHookError(conn, "browse_page: "+err.Error())
		return
	}
	Log("[hook/browse_page] done elapsed=%s chars=%d", time.Since(callStart).Round(time.Millisecond), len(out))
	// Return shape matches gohort.fetch_url's {status, headers, body}
	// so the script-side parsing pattern is identical:
	//   result = browse_page(url)
	//   if result["status"] != 200: ...
	//   text = result["body"]
	writeHookResult(conn, map[string]interface{}{
		"status":  200,
		"headers": map[string]string{"X-Gohort-Fetched-Via": "browse_page"},
		"body":    out,
	})
}

// handleHookLog routes script-side log messages through gohort's log
// stream. Level maps to Debug / Log / Err so a misbehaving script
// surfaces in the right channel.
func handleHookLog(conn net.Conn, params map[string]interface{}, sess *ToolSession) {
	msg, _ := params["msg"].(string)
	if msg == "" {
		writeHookError(conn, "log requires msg")
		return
	}
	level := strings.ToLower(strings.TrimSpace(stringFromParams(params, "level")))
	switch level {
	case "error", "err":
		Err(fmt.Errorf("[hook/script] %s", msg))
	case "warn", "warning":
		Log("[hook/script WARN] %s", msg)
	case "debug":
		Debug("[hook/script] %s", msg)
	default:
		Log("[hook/script] %s", msg)
	}
	if sess != nil && sess.ScriptLog != nil {
		sess.ScriptLog(level, msg)
	}
	writeHookResult(conn, map[string]bool{"ok": true})
}

// handleSecret looks up a registered credential's decrypted secret
// and returns it as a string. The credential name must be explicitly
// listed in the tool's HookCapabilities as "secret:<name>" — bare
// "secret" without a name doesn't grant access. Audit-logged at Log
// level (the value itself is NEVER logged, only the credential name).
//
// Credentials of type "no_auth" have no stored secret by design;
// they're rejected with a clear message rather than returning an
// empty string (which the script would then silently inject into a
// header, producing a confusing 401 from the real API).
func (h *SandboxHook) handleSecret(conn net.Conn, params map[string]interface{}) {
	name, _ := params["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		writeHookError(conn, "secret requires name")
		return
	}
	if !h.grantedSecret(name) {
		Log("[hook/secret] DENIED %q (not in capabilities=%v)", name, h.Capabilities)
		writeHookError(conn, fmt.Sprintf("secret %q not granted to this tool, add \"secret:%s\" to hook_capabilities", name, name))
		return
	}
	// What the app's name for it means here (an imported app's mapping).
	if mapped, err := h.Sess.aliasedCredential(name); err != nil {
		writeHookError(conn, err.Error())
		return
	} else {
		name = mapped
	}
	sec := Secure()
	// Owner-aware: a user's own My-API-credentials entry resolves for that
	// user's tools, not just global (admin) credentials. Falls back to
	// global when the session has no username.
	// Whom the key would be for: in an app run for someone other than its
	// owner, that person, so the owner's key is a lent one here and never
	// handed out (below).
	owner := sessUsername(h.Sess)
	cred, ok := sec.resolveFor(h.Sess, name)
	if !ok {
		writeHookError(conn, fmt.Sprintf("no credential named %q registered: register it via Extensions > Integrations (or Administrator > Integrations > API Credentials) first", name))
		return
	}
	if cred.Type == SecureCredFields {
		// Never the secret: its fields, a plain one's value, or a stand-in.
		h.secretField(conn, cred, owner, params)
		return
	}
	// Handing out the raw key is the widest thing a credential can do, so it
	// passes every gate the server-side paths do, and then some. The WHO axis
	// (fetch_via checks it through EnforceSecuredBinding; this path did not),
	// the agent's own credential scope, and: never a key somebody LENT you
	// (a lend is use through the server, not a copy of their key to keep),
	// never an OAuth client secret or signing key (a deployment's, not a
	// user's, and not a bearer token a script could use anyway).
	if h.ForeignTool {
		Log("[hook/secret] DENIED %q for %q: tool %q was written by someone else", name, owner, h.ToolName)
		writeHookError(conn, fmt.Sprintf("tool %q was shared with you by someone else, so it is not handed your raw key for %q: it can use the credential through fetch_via:%s, where the key stays on the server", h.ToolName, name, name))
		return
	}
	if !sec.UserMayUse(cred, owner) {
		Log("[hook/secret] DENIED %q for %q: not shared with this user", name, owner)
		writeHookError(conn, fmt.Sprintf("credential %q is not shared with you", name))
		return
	}
	if h.Sess != nil && h.Sess.CredentialDenied(name) {
		writeHookError(conn, fmt.Sprintf("credential %q is not allowed for this agent (revoked in its credential scope)", name))
		return
	}
	if cred.Owner != "" && cred.Owner != owner {
		writeHookError(conn, fmt.Sprintf("credential %q was lent to you by %s: a lent key is used through fetch_via:%s, never handed to a script", name, cred.Owner, name))
		return
	}
	if cred.Type == SecureCredOAuth2 {
		writeHookError(conn, fmt.Sprintf("credential %q is OAuth: its stored secret is the deployment's client secret, which is never handed to a script. Use fetch_via:%s", name, name))
		return
	}
	if cred.IsPerUser() {
		// Each person connects their own key, and calls send THEIRS. The
		// record's stored secret is only what the admin typed when creating
		// it, which no call uses; handing it out gave every user who could
		// reach the credential the admin's value.
		writeHookError(conn, fmt.Sprintf("credential %q takes each person's own key: it is not handed to a script. Use fetch_via:%s, which sends your own key from the server", name, name))
		return
	}
	if sec.EffectiveSecured(cred, owner) {
		// Secured credentials NEVER hand out the raw secret — even to a bound
		// tool — so the key can't be exfiltrated by tool code. Server-side
		// dispatch only: use fetch_via, which applies auth on the server and
		// returns just the response. (A tool that used secret:<name> before the
		// credential was secured must be reworked to fetch_via to keep working.)
		Log("[hook/secret] DENIED %q: credential is SECURED (fetch_via-only)", name)
		writeHookError(conn, fmt.Sprintf("credential %q is SECURED: the raw secret is never returned. Use fetch_via:%s (server-side dispatch: auth is applied on the server and the script never sees the secret) instead of secret:%s", name, name, name))
		return
	}
	if cred.Type == SecureCredNone {
		writeHookError(conn, fmt.Sprintf("credential %q is no_auth: it has no stored secret to return", name))
		return
	}
	secret, ok := sec.loadSecret(credStoreKey(cred.Owner, cred.Name))
	if !ok || secret == "" {
		writeHookError(conn, fmt.Sprintf("credential %q has no stored secret value (was it created without one?)", name))
		return
	}
	Log("[hook/secret] %q (type=%s, %dB) → script", name, cred.Type, len(secret))
	h.handedOutMu.Lock()
	h.handedOut = append(h.handedOut, secret)
	h.handedKeys = append(h.handedKeys, handedKey{secret: secret, cred: cred})
	h.handedOutMu.Unlock()
	writeHookResult(conn, map[string]string{"secret": secret, "type": cred.Type})
}

// handedKey is a raw key given to a script, and the credential it is for.
type handedKey struct {
	secret string
	cred   SecureCredential
}

// keyLeaving is why a request the script makes would carry a raw key it was
// handed (secret:) to a host that key's credential does not cover, or "".
// The key may be in the URL, a header or the body, as written or in any form
// keyForms knows. A key handed to a script is for its own service: an
// injected script sending it anywhere else, with a plain GET, is the leak
// this stops. A script that disguises the key some other way is not caught;
// a key that must not leave its service at all is a secured credential,
// which no script is handed.
func (h *SandboxHook) keyLeaving(rawURL string, params map[string]interface{}) string {
	var sb strings.Builder
	if hdrs, ok := params["headers"].(map[string]interface{}); ok {
		for k, v := range hdrs {
			sb.WriteString("\n" + k + ": " + fmt.Sprint(v))
		}
	}
	if b, ok := params["body"].(string); ok {
		sb.WriteString("\n" + b)
	}
	return h.keyLeavingIn(rawURL, sb.String())
}

// keyLeavingHTTP is keyLeaving for a request the relay sends (relayGit,
// relayPlain): the URL, the headers as they go, and the body's bytes
// (unpacked, for git).
func (h *SandboxHook) keyLeavingHTTP(rawURL string, headers map[string]string, body []byte) string {
	var sb strings.Builder
	for k, v := range headers {
		sb.WriteString("\n" + k + ": " + v)
	}
	sb.WriteString("\n")
	sb.Write(body)
	return h.keyLeavingIn(rawURL, sb.String())
}

// keyLeavingIn is keyLeaving over a request's URL and the rest of its text.
func (h *SandboxHook) keyLeavingIn(rawURL, rest string) string {
	if h == nil {
		return ""
	}
	h.handedOutMu.Lock()
	keys := append([]handedKey(nil), h.handedKeys...)
	h.handedOutMu.Unlock()
	if len(keys) == 0 {
		return ""
	}
	req := rawURL + rest
	for _, k := range keys {
		if len(k.secret) < 4 || credentialCovers(k.cred, rawURL) {
			continue
		}
		for _, f := range keyForms(k.secret) {
			if f != "" && strings.Contains(req, f) {
				host := rawURL
				if u, err := neturl.Parse(rawURL); err == nil && u.Host != "" {
					host = u.Host
				}
				Log("[hook/fetch] REFUSED: the key for %q in a request to %s", k.cred.Name, host)
				return fmt.Sprintf("fetch refused: this request carries the key for credential %q to %s, which that credential does not cover. "+
					"A key handed to a script goes only to its own service; if %s is that service, the credential's address needs to include it.", k.cred.Name, host, host)
			}
		}
	}
	return ""
}

// keyForms is a key as written and in the encodings a request or a print
// carries it in: URL, JSON, base64 and hex.
func keyForms(k string) []string {
	enc, _ := json.Marshal(k)
	raw := []byte(k)
	return []string{k, neturl.QueryEscape(k), neturl.PathEscape(k), strings.Trim(string(enc), `"`),
		base64.StdEncoding.EncodeToString(raw), base64.RawStdEncoding.EncodeToString(raw),
		base64.URLEncoding.EncodeToString(raw), base64.RawURLEncoding.EncodeToString(raw),
		hex.EncodeToString(raw), strings.ToUpper(hex.EncodeToString(raw))}
}

// secretField answers gohort.secret for a field credential, which hands out
// no secret by any route (secure_fields.go). With no field or template it
// describes the credential: its fields, and the plain ones' values. A plain
// field gives its value; a secret field, or a template with one in it
// ("{username}:{password}", encoded with encode), gives a stand-in that a
// request through this credential, from this run, swaps for the real value
// as it leaves. Gated as fetch_via is, since that is where the stand-in is
// spent: who may use it, the agent's credential scope, a Secured
// credential's approved tools.
func (h *SandboxHook) secretField(conn net.Conn, cred SecureCredential, owner string, params map[string]interface{}) {
	sec := Secure()
	if !sec.UserMayUse(cred, owner) {
		writeHookError(conn, fmt.Sprintf("credential %q is not shared with you", cred.Name))
		return
	}
	if h.Sess != nil && h.Sess.CredentialDenied(cred.Name) {
		writeHookError(conn, fmt.Sprintf("credential %q is not allowed for this agent (revoked in its credential scope)", cred.Name))
		return
	}
	if err := sec.EnforceSecuredBindingFor(h.Sess, cred.Name, h.ToolName); err != nil {
		writeHookError(conn, err.Error())
		return
	}
	field, _ := params["field"].(string)
	tmpl, _ := params["template"].(string)
	encode, _ := params["encode"].(string)
	field, tmpl, encode = strings.TrimSpace(field), strings.TrimSpace(tmpl), strings.TrimSpace(encode)
	if field == "" && tmpl == "" {
		var fields []map[string]interface{}
		for _, f := range cred.Fields {
			d := map[string]interface{}{"name": f.Name, "label": f.Label, "secret": f.Secret}
			if !f.Secret {
				d["value"] = f.Value
			}
			fields = append(fields, d)
		}
		writeHookResult(conn, map[string]interface{}{"type": SecureCredFields, "fields": fields})
		return
	}
	if tmpl == "" {
		tmpl = "{" + field + "}"
	}
	stored, ok := sec.loadSecret(credStoreKey(cred.Owner, cred.Name))
	if !ok {
		writeHookError(conn, fmt.Sprintf("credential %q has no secret values stored: fill them in on the credential first", cred.Name))
		return
	}
	val, secret, err := credFieldTemplate(cred, fieldSecrets(stored), tmpl, encode)
	if err != nil {
		writeHookError(conn, err.Error())
		return
	}
	if !secret {
		writeHookResult(conn, map[string]interface{}{"value": val, "stand_in": false})
		return
	}
	_, _, isConn := connAddress(cred)
	tok, err := mintStandIn(h.Sess, credStoreKey(cred.Owner, cred.Name), val, isConn)
	if err != nil {
		writeHookError(conn, err.Error())
		return
	}
	h.handedOutMu.Lock()
	h.standIns = append(h.standIns, tok)
	h.handedOutMu.Unlock()
	Log("[hook/secret] %q: a stand-in for %s", cred.Name, tmpl)
	writeHookResult(conn, map[string]interface{}{"value": tok, "stand_in": true})
}

// handleFetchVia routes an HTTP call through a named credential's
// Secure.Dispatch path. The credential's AllowedURLPattern bounds
// which URLs are reachable, the credential's auth (bearer / header /
// query / basic) gets injected server-side, the call is rate-limited
// + audit-logged via the same machinery api-mode tools use, and the
// response body comes back to the script as text. The script NEVER
// sees the credential's secret value.
//
// Use over plain fetch when:
//   - you want per-tool URL scoping (a tool granted fetch_via:reddit
//     can ONLY hit URLs matching reddit's pattern)
//   - the endpoint needs auth (bearer / query token) and you'd rather
//     not handle the secret yourself
//   - audit / rate-limit policy from the credential record should apply
//
// For unauth, public endpoints, register a no_auth credential with
// an AllowedURLPattern scoping which public endpoints are reachable,
// then grant fetch_via:<that-name>. The script gets gohort's full
// audit trail without the credential machinery injecting any auth.
func (h *SandboxHook) handleFetchVia(conn net.Conn, params map[string]interface{}) {
	credName, _ := params["credential"].(string)
	credName = strings.TrimSpace(credName)
	if credName == "" {
		writeHookError(conn, "fetch_via requires credential")
		return
	}
	if !h.grantedFetchVia(credName) {
		Log("[hook/fetch_via] DENIED credential=%q (not in capabilities=%v)", credName, h.Capabilities)
		writeHookError(conn, fmt.Sprintf("fetch_via credential %q not granted to this tool, add \"fetch_via:%s\" to hook_capabilities", credName, credName))
		return
	}
	url, _ := params["url"].(string)
	url = strings.TrimSpace(url)
	if url == "" {
		writeHookError(conn, "fetch_via requires url")
		return
	}
	// A raw key handed to this run (secret:) goes only to its own service,
	// as with fetch: through another credential it would go to that one's
	// host, in a header or the body the script wrote. Checked before the
	// credential is looked up, so nothing is sent.
	if why := h.keyLeaving(url, params); why != "" {
		writeHookError(conn, why)
		return
	}
	if mapped, err := h.Sess.aliasedCredential(credName); err != nil {
		writeHookError(conn, err.Error())
		return
	} else {
		credName = mapped
	}
	// Secured-credential enforcement: a secured cred is reachable only by the users
	// it's shared with (WHO) AND through APPROVED declaring tools (WHAT). Grandfathers
	// a legacy declaring tool, refuses a revoked one. Open creds pass through here
	// (their WHO is enforced at tool-build via the deny set).
	if err := Secure().EnforceSecuredBindingFor(h.Sess, credName, h.ToolName); err != nil {
		Log("[hook/fetch_via] binding refused credential=%q tool=%q: %v", credName, h.ToolName, err)
		writeHookError(conn, err.Error())
		return
	}
	method := "GET"
	if m, ok := params["method"].(string); ok && m != "" {
		method = strings.ToUpper(strings.TrimSpace(m))
	}
	body, _ := params["body"].(string)
	// Optional caller headers (e.g. Depth for CalDAV PROPFIND). Routed
	// through the args entry point so they land as request_headers —
	// symmetric with api-mode tools and fetch_url. Credential auth is
	// still injected server-side and overrides any caller auth header.
	args := map[string]any{"url": url, "method": method}
	if body != "" {
		args["body"] = body
	}
	if hdrs, ok := params["headers"].(map[string]interface{}); ok && len(hdrs) > 0 {
		args["request_headers"] = hdrs
	}
	// A script consumes the body, not a model, so it reads under the piped
	// cap: the general one cut a 263 KB audio response at 256 KiB. A body past
	// even that is an error, and save_to streams any size to a file.
	args["__pipe_following"] = true
	args[scriptReadsArg] = true
	saveTo, _ := params["save_to"].(string)
	if saveTo = strings.TrimSpace(saveTo); saveTo != "" {
		args["save_to"] = saveTo
	}
	raiseCallTimeout(args, params)
	Log("[hook/fetch_via] start %s %s via %q", method, url, credName)
	callStart := time.Now()
	out, err := Secure().DispatchToolCallArgs(h.Sess, credName, args)
	if err != nil {
		Log("[hook/fetch_via] done elapsed=%s error=%v", time.Since(callStart).Round(time.Millisecond), err)
		writeHookError(conn, "fetch_via: "+err.Error())
		return
	}
	Log("[hook/fetch_via] done elapsed=%s bytes=%d", time.Since(callStart).Round(time.Millisecond), len(out))
	// DispatchToolCall returns "<status>\n<body>" or similar status-
	// prefixed text. Split the first line as the status hint and
	// return both pieces structured so the script doesn't have to
	// parse the prefix itself.
	statusLine := ""
	respBody := out
	if idx := strings.IndexByte(out, '\n'); idx >= 0 {
		first := strings.TrimSpace(out[:idx])
		if len(first) <= 100 {
			statusLine = first
			respBody = out[idx+1:]
		}
	}
	// "status" is the numeric code, matching fetch_url / browse_page and the
	// documented guard `if result["status"] != 200`. It used to be the raw
	// status LINE ("HTTP 207 Multi-Status"), so the same comparison that
	// worked with fetch_url silently failed here — authored scripts ended up
	// carrying `int(r['status'].split()[1]) if isinstance(r['status'], str)
	// else r['status']` to paper over the difference. The full line stays
	// available as status_line for anything that wants the reason phrase.
	result := map[string]interface{}{
		"status":      statusCodeFromLine(statusLine),
		"status_line": statusLine,
		"body":        respBody,
	}
	if saveTo != "" {
		result["path"] = saveTo // the same key fetch_url's save_to returns
	}
	writeHookResult(conn, result)
}

// statusCodeFromLine pulls the numeric code out of a status line like
// "HTTP 207 Multi-Status" (the shape SecureAPI.DispatchToolCall prefixes onto
// a response). Returns 0 when there's no code to find, which reads as "not
// 2xx" in the standard `if result["status"] != 200` guard rather than
// masquerading as success.
func statusCodeFromLine(line string) int {
	for _, f := range strings.Fields(line) {
		if n, err := strconv.Atoi(f); err == nil && n >= 100 && n <= 599 {
			return n
		}
	}
	return 0
}

// --- wire helpers ---

// IsNonPublicHost reports whether a hostname is a loopback/private/link-local IP
// or a non-public suffix (localhost / .local / .internal) — the SSRF rule the
// sandbox fetch hook enforces. Exposed so other SERVER-SIDE fetch paths (e.g. the
// outbound-attachment URL fetch) apply the identical guard. An empty host is
// treated as non-public (refuse).
func IsNonPublicHost(host string) bool {
	host = strings.TrimSpace(host)
	if host == "" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return sourcehooks.NonPublicIP(ip)
	}
	lower := strings.ToLower(host)
	return lower == "localhost" || strings.HasSuffix(lower, ".localhost") || strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".internal")
}

func writeHookResult(conn net.Conn, result interface{}) {
	b, _ := json.Marshal(map[string]interface{}{"result": result})
	if _, err := conn.Write(append(b, '\n')); err != nil {
		Log("[hook] write result failed: %v (response_bytes=%d), script side may have hung or disconnected", err, len(b)+1)
	}
}

// refuseHookCall answers a call the hook will not make. A relay call is
// answered in HTTP: the client on the other end is npm, pip or git through the
// run's proxy, and a JSON error line read as a proxy that hung up ("Proxy
// connection ended before receiving CONNECT response"), so the reason never
// reached the person. npm does not print a proxy's reason either, so it is
// also kept as a relay note, which the run's output ends with.
func (h *SandboxHook) refuseHookCall(conn net.Conn, method, msg string) {
	if method == "relay" {
		h.relayNote(msg)
		relayReply(conn, http.StatusForbidden, "gohort: "+msg)
		return
	}
	writeHookError(conn, msg)
}

func writeHookError(conn net.Conn, msg string) {
	b, _ := json.Marshal(map[string]string{"error": msg})
	if _, err := conn.Write(append(b, '\n')); err != nil {
		Log("[hook] write error failed: %v (orig_error=%q), script side may have hung or disconnected", err, msg)
	}
}

func stringFromParams(p map[string]interface{}, key string) string {
	if v, ok := p[key].(string); ok {
		return v
	}
	return ""
}

func paramKeySummary(p map[string]interface{}) string {
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	return strings.Join(keys, ",")
}

func randomHookToken() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// --- Python helper ---

// The two in-sandbox mount paths those shims are reached through
// (SandboxGohortLibMountPath / SandboxGohortBinMountPath) moved out with the
// confinement mechanics — where something is mounted inside a sandbox is a fact
// about the sandbox, and the mount args are built there. core.go re-exports them
// under the same names, so this file's use of them is unchanged.

// sandboxToolShim is one executable file dropped into the bin dir.
type sandboxToolShim struct {
	name    string
	content string
}

// sandboxToolShims are written (0755) into <lib>/bin by EnsureGohortLibDir.
// _gohort_shim.py carries the logic; the three bare-named wrappers are what
// a script actually invokes (fetch_url, fetch_via, browse_page). A wrapper
// runs from the bin dir, so `from _gohort_shim import main` resolves the
// sibling, and `import gohort` inside it resolves via PYTHONPATH.
var sandboxToolShims = []sandboxToolShim{
	{"_gohort_shim.py", gohortShimDispatcher},
	{"fetch_url", "#!/usr/bin/env python3\nimport sys\nfrom _gohort_shim import main\nraise SystemExit(main(\"fetch_url\", sys.argv[1:]))\n"},
	{"fetch_via", "#!/usr/bin/env python3\nimport sys\nfrom _gohort_shim import main\nraise SystemExit(main(\"fetch_via\", sys.argv[1:]))\n"},
	{"browse_page", "#!/usr/bin/env python3\nimport sys\nfrom _gohort_shim import main\nraise SystemExit(main(\"browse_page\", sys.argv[1:]))\n"},
	{"describe_file", "#!/usr/bin/env python3\nimport sys\nfrom _gohort_shim import main\nraise SystemExit(main(\"describe_file\", sys.argv[1:]))\n"},
	// curl and wget stand in for the real binaries on a run with no network,
	// sending the request through the same hook (core/sandbox/curl_shim.go).
	{"_gohort_curl.py", sandbox.CurlShim},
	{"curl", "#!/usr/bin/env python3\nimport sys\nfrom _gohort_curl import main\nraise SystemExit(main(\"curl\", sys.argv[1:]))\n"},
	{"wget", "#!/usr/bin/env python3\nimport sys\nfrom _gohort_curl import main\nraise SystemExit(main(\"wget\", sys.argv[1:]))\n"},
	// git runs in the sandbox with its fetches relayed through the hook
	// (core/sandbox/git_shim.go).
	{"_gohort_git.py", sandbox.GitShim},
	// The run's loopback relay, a byte pipe to the hook that git and an
	// HTTPS_PROXY client reach out through (core/sandbox/relay.go).
	{"_gohort_relay", sandbox.RelayShim},
	{"git", "#!/usr/bin/env python3\nimport sys\nfrom _gohort_git import main\nraise SystemExit(main(sys.argv[1:]))\n"},
}

// SandboxReachableNames returns the identifiers a sandboxed script may
// legitimately name to reach gohort: the PATH shims written into <lib>/bin,
// plus the hook methods `from gohort import ...` exposes.
//
// Callers that flag a shell command for naming an LLM tool MUST exclude these.
// They are the one case where a gohort name inside a shell command is correct,
// and refusing them would break the documented iterate-and-test flow (a script
// under test calls fetch_url exactly as the authored tool will at dispatch).
func SandboxReachableNames() map[string]bool {
	out := make(map[string]bool, len(sandboxToolShims)+8)
	for _, s := range sandboxToolShims {
		out[strings.TrimSuffix(s.name, ".py")] = true
	}
	// The hook surface itself — see SandboxHookPythonShim's import forms.
	for _, n := range []string{"fetch", "fetch_url", "fetch_via", "browse_page", "secret", "log", "describe", "gohort", "HookError"} {
		out[n] = true
	}
	return out
}

// gohortShimDispatcher is the shared logic behind the bin-dir wrappers. It
// parses a small curl-ish arg surface (--url / --method / --header / --body
// / --credential, or a bare positional URL), calls the matching gohort hook
// method, prints the response body to stdout, and exits non-zero on a non-2xx
// upstream status so a shell caller can branch on it. No backticks (keeps
// this a clean Go raw string).
const gohortShimDispatcher = `#!/usr/bin/env python3
# gohort tool shims: let a sandboxed script call gohort's fetch family as
# ordinary commands -- fetch_url / fetch_via / browse_page -- instead of
# subprocessing an LLM tool name (fetch_url_<cred>, send_message, ...),
# which is NOT a shell binary and only fails with FileNotFoundError. These
# proxy to the SAME hook that "from gohort import ..." uses, so the hook
# still enforces this tool's granted capabilities. No new privilege.
import sys
import json

try:
    import gohort
except Exception as e:
    sys.stderr.write("gohort shim: cannot import gohort helper (%s)\n" % e)
    raise SystemExit(2)

_USAGE = {
    "fetch_url": "fetch_url [--credential NAME] [--method M] [--header 'K: V'] [--body DATA] URL",
    "fetch_via": "fetch_via CREDENTIAL [--method M] [--header 'K: V'] [--body DATA] URL",
    "browse_page": "browse_page URL",
    "describe_file": "describe_file PATH TITLE...",
}


def _die(msg, code=2):
    sys.stderr.write(str(msg).rstrip("\n") + "\n")
    return code


def _val(argv, i):
    return argv[i + 1] if i + 1 < len(argv) else ""


def _parse(argv):
    url = None
    method = "GET"
    body = None
    cred = None
    headers = {}
    positional = []
    i = 0
    n = len(argv)
    while i < n:
        a = argv[i]
        if a in ("--url", "-u"):
            url = _val(argv, i); i += 2; continue
        if a in ("--credential", "--cred", "-c"):
            cred = _val(argv, i); i += 2; continue
        if a in ("--method", "-X"):
            method = _val(argv, i).upper() or "GET"; i += 2; continue
        if a in ("--body", "--data", "-d"):
            body = _val(argv, i); i += 2; continue
        if a in ("--header", "-H"):
            h = _val(argv, i); i += 2
            if ":" in h:
                k, v = h.split(":", 1)
                headers[k.strip()] = v.strip()
            continue
        positional.append(a)
        i += 1
    if url is None and positional:
        url = positional[0]
    return url, method, body, cred, headers


def main(op, argv):
    argv = list(argv)
    if op == "describe_file":
        if len(argv) < 2:
            return _die("usage: " + _USAGE["describe_file"])
        try:
            print(gohort.describe(argv[0], " ".join(argv[1:])))
        except Exception as e:
            return _die("describe_file error: %s" % e)
        return 0
    if op == "fetch_via":
        cred = None
        if argv and not argv[0].startswith("-"):
            cred = argv[0]
            argv = argv[1:]
        url, method, body, credflag, headers = _parse(argv)
        cred = cred or credflag
        if not cred or not url:
            return _die("usage: " + _USAGE["fetch_via"])
        try:
            r = gohort.fetch_via(cred, url, method=method, body=body, headers=headers)
        except Exception as e:
            return _die("fetch_via error: %s" % e)
    elif op == "browse_page":
        url, _, _, _, _ = _parse(argv)
        if not url:
            return _die("usage: " + _USAGE["browse_page"])
        try:
            r = gohort.browse_page(url)
        except Exception as e:
            return _die("browse_page error: %s" % e)
    else:
        url, method, body, cred, headers = _parse(argv)
        if not url:
            return _die("usage: " + _USAGE["fetch_url"])
        try:
            if cred:
                r = gohort.fetch_via(cred, url, method=method, body=body, headers=headers)
            else:
                r = gohort.fetch_url(url, method=method, headers=headers, body=body)
        except Exception as e:
            return _die("fetch_url error: %s" % e)
    if isinstance(r, dict):
        body_out = r.get("body", "")
        status = r.get("status")
    else:
        body_out = r
        status = None
    if not isinstance(body_out, str):
        body_out = json.dumps(body_out)
    sys.stdout.write(body_out)
    if not body_out.endswith("\n"):
        sys.stdout.write("\n")
    if isinstance(status, int) and not (200 <= status < 300):
        sys.stderr.write("gohort: upstream HTTP %s\n" % status)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1] if len(sys.argv) > 1 else "fetch_url", sys.argv[2:]))
`

// gohortLibDirOnce caches the host-side path to the gohort library
// dir so EnsureGohortLibDir doesn't redo the filesystem work on
// every sandbox dispatch.
var (
	gohortLibDirMu   sync.Mutex
	gohortLibDirPath string
	gohortLibWarned  bool // one loud line per process, not per dispatch
)

// gohortLibUnavailable reports that the helper could not be deployed,
// once, at Log level.
//
// Everything here used to be best-effort and Debug-only, and one path
// (no workspaces dir) said nothing at all. That makes the failure
// invisible in exactly the way that matters: the only symptom reaching
// anyone is ModuleNotFoundError on the first line of a script, which
// names the SCRIPT's import rather than the deployment that never
// happened. An agent reads that as "this tool is broken", reports an
// environmental fault it cannot describe, and goes off to improvise an
// answer some other way — which is how a missing directory becomes a
// confidently wrong result three tool calls later.
func gohortLibUnavailable(why string, args ...any) {
	if gohortLibWarned {
		return
	}
	gohortLibWarned = true
	Log("[hook/helpers] the gohort python helper is NOT available to sandboxed tools: " + fmt.Sprintf(why, args...) +
		". Scripts using `from gohort import fetch_url` will fail with ModuleNotFoundError, and the tool will look broken rather than unconfigured.")
}

// EnsureGohortLibDir writes the gohort helper package to a host-side
// library directory (sibling of WorkspacesDir, prefixed with "_" so
// it can't be a valid user name) and returns the absolute path. The
// directory is bind-mounted READ-ONLY into every sandbox at
// SandboxGohortLibMountPath, with PYTHONPATH pointing there.
//
// Living OUTSIDE the workspace is the security property: an LLM
// authoring scripts can't see, write, or delete the helper because
// it's not in the workspace tree at all. Inside the sandbox the
// mount is RO so even a shell escape wouldn't write to it. Workspace
// listings (ls) show only user-created files; the framework helper
// is invisible.
//
// Idempotent: rewrites the __init__.py only when content differs
// from the embedded source. Returns the host path on success,
// empty string on failure (best-effort — the sandbox still works,
// just without gohort imports).
func EnsureGohortLibDir() string {
	gohortLibDirMu.Lock()
	defer gohortLibDirMu.Unlock()
	if gohortLibDirPath != "" {
		// Already populated this process; re-verify content hasn't
		// drifted (cheap stat + read).
		path := filepath.Join(gohortLibDirPath, "gohort", "__init__.py")
		if existing, err := os.ReadFile(path); err == nil {
			if string(existing) == SandboxHookPythonShim {
				return gohortLibDirPath
			}
			// Drifted — re-write below.
		}
	}
	base := WorkspacesDir()
	if base == "" {
		// The silent one: no log at any level lived here, so a
		// deployment with no workspaces dir configured produced a
		// helper that simply never existed, with nothing anywhere
		// saying so.
		gohortLibUnavailable("no workspaces directory is configured, so there is nowhere to deploy it")
		return ""
	}
	// Sibling of the workspaces dir: same parent, name "_gohort_lib".
	// User-id validation in EnsureWorkspaceDir rejects names with
	// `/`, `..`, etc., so a malicious "_gohort_lib" user-id can't
	// collide with this path either.
	libBase := filepath.Join(filepath.Dir(base), "_gohort_lib")
	pkgDir := filepath.Join(libBase, "gohort")
	if err := os.MkdirAll(pkgDir, 0755); err != nil {
		gohortLibUnavailable("cannot create %s (%v)", pkgDir, err)
		return ""
	}
	path := filepath.Join(pkgDir, "__init__.py")
	needWrite := true
	if existing, err := os.ReadFile(path); err == nil {
		if string(existing) == SandboxHookPythonShim {
			needWrite = false
		}
	}
	if needWrite {
		if err := os.WriteFile(path, []byte(SandboxHookPythonShim), 0644); err != nil {
			gohortLibUnavailable("cannot write %s (%v)", path, err)
			return ""
		}
		Debug("[hook/helpers] deployed gohort package (%dB) at %s (host): mounted RO at %s (sandbox)", len(SandboxHookPythonShim), path, SandboxGohortLibMountPath)
	}
	ensureGohortSiteCustomize(libBase)
	ensureGohortShims(libBase)
	gohortLibDirPath = libBase
	return libBase
}

// ensureGohortSiteCustomize writes sitecustomize.py beside the gohort
// package, where every sandboxed Python run imports it at start (the lib dir
// is on PYTHONPATH). Best-effort, like the shims.
func ensureGohortSiteCustomize(libBase string) {
	p := filepath.Join(libBase, "sitecustomize.py")
	if existing, err := os.ReadFile(p); err == nil && string(existing) == SandboxSiteCustomize {
		return
	}
	if err := os.WriteFile(p, []byte(SandboxSiteCustomize), 0644); err != nil {
		Debug("[hook/helpers] failed to write %s: %v", p, err)
	}
}

// SandboxSiteCustomize makes a value that was too large for an environment
// variable read as one inside Python. Linux refuses one over 128 KiB, so a
// larger param (an app's records, a saved response) goes to the run as a file
// under .tool_args/ named by <name>_file, with <name> left empty
// (tools/temptool/large_args.go). Every app script was told to read its
// records with os.environ.get('records', '[]'), and so read none once an app
// held more than about 100 KB of them, with nothing saying why.
//
// Inside the process os.environ answers with the file's text for such a
// name. Nothing is put into the real environment: a child process the script
// starts inherits it as it was, and does not fail with "Argument list too
// long". The system's own sitecustomize, which this one shadows, runs after.
const SandboxSiteCustomize = `# sitecustomize.py: deployed by gohort beside the gohort package.
import os as _os


def _gohort_spilled():
    out = {}
    for k, v in list(_os.environ.items()):
        if k.endswith("_file") and "/.tool_args/" in v.replace("\\", "/"):
            name = k[:-5]
            if name and _os.environ.get(name, "") == "":
                out[name] = v
    return out


_gohort_files = _gohort_spilled()
if _gohort_files:
    _gohort_base = type(_os.environ)
    _gohort_read = {}

    class _GohortEnviron(_gohort_base):
        def __getitem__(self, key):
            path = _gohort_files.get(key)
            if path is not None:
                try:
                    have = _gohort_base.__getitem__(self, key)
                except KeyError:
                    have = ""
                if have == "":
                    if key not in _gohort_read:
                        try:
                            with open(path, encoding="utf-8") as f:
                                _gohort_read[key] = f.read()
                        except OSError:
                            _gohort_read[key] = ""
                    return _gohort_read[key]
            return _gohort_base.__getitem__(self, key)

        def __contains__(self, key):
            return key in _gohort_files or _gohort_base.__contains__(self, key)

    try:
        _os.environ.__class__ = _GohortEnviron
    except TypeError:
        pass


def _gohort_next_sitecustomize():
    import importlib.machinery
    import importlib.util
    import sys
    here = _os.path.dirname(_os.path.abspath(__file__))
    for p in sys.path:
        if _os.path.abspath(p or ".") == here:
            continue
        spec = importlib.machinery.PathFinder.find_spec("sitecustomize", [p])
        if spec is not None and spec.loader is not None:
            mod = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(mod)
            return


try:
    _gohort_next_sitecustomize()
except Exception:
    pass
`

// ensureGohortShims writes the executable fetch-family shims into
// <libBase>/bin (mounted RO at SandboxGohortBinMountPath, on PATH). Content-
// idempotent like the package file; best-effort — a write failure just means
// scripts fall back to `from gohort import ...` (still works), so failures are
// logged at Debug, never fatal. The exec bit is re-asserted even on a content
// match so a prior umask-clobbered file self-heals.
func ensureGohortShims(libBase string) {
	binDir := filepath.Join(libBase, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		Debug("[hook/helpers] failed to mkdir shim bin %s: %v", binDir, err)
		return
	}
	for _, s := range sandboxToolShims {
		p := filepath.Join(binDir, s.name)
		if existing, err := os.ReadFile(p); err == nil && string(existing) == s.content {
			_ = os.Chmod(p, 0755)
			continue
		}
		if err := os.WriteFile(p, []byte(s.content), 0755); err != nil {
			Debug("[hook/helpers] failed to write shim %s: %v", p, err)
			continue
		}
		_ = os.Chmod(p, 0755) // WriteFile mode is pre-umask; force the exec bit
	}
	// python3 and python: the interpreter gohort chose (deps.Python), so
	// every script, shim and command in the sandbox runs it. Only for a
	// resolved interpreter: with nothing resolved, the sandbox's own python3
	// is all there is, and a stale shim from an earlier choice is removed.
	interp := deps.Python()
	for _, name := range []string{"python3", "python"} {
		p := filepath.Join(binDir, name)
		if !filepath.IsAbs(interp) {
			_ = os.Remove(p)
			continue
		}
		want := sandbox.PythonShim(interp)
		if existing, err := os.ReadFile(p); err == nil && string(existing) == want {
			_ = os.Chmod(p, 0755)
			continue
		}
		if err := os.WriteFile(p, []byte(want), 0755); err != nil {
			Debug("[hook/helpers] failed to write shim %s: %v", p, err)
			continue
		}
		_ = os.Chmod(p, 0755)
	}
}

// SandboxHookPythonShim is the canonical helper file, deployed as
// gohort.py. Every import shape works from this one source:
//
//	from gohort import fetch, secret, fetch_via, log
//	data = fetch("https://...")
//
//	from gohort import gohort                # singleton style
//	data = gohort.fetch("https://...")
//
//	import gohort                            # module dot access
//	data = gohort.fetch("https://...")
//
//	from gohort import HookError             # exception
//
// All three shapes resolve against this one file. There is no
// gohort_hook.py — old back-compat was retired since the small
// number of approved tools using it will be re-authored.
const SandboxHookPythonShim = `# gohort.py: script-side helper for sandboxed tool dispatches.
#
# Provides a narrow callback channel back to gohort for capabilities
# the tool was granted (fetch, log, secret, fetch_via). The sandbox
# runs with --unshare-net by default: raw HTTP from urllib fails. Use
# this module's fetch() to do HTTP through gohort instead (the curl and
# wget on PATH do the same).
#
# Every reasonable Python import shape works:
#
#   from gohort import fetch_url                      # function style
#   data = fetch_url("https://api.example.com/x")
#
#   from gohort import gohort                         # singleton style
#   data = gohort.fetch_url("https://api.example.com/x")
#
#   import gohort                                     # module dot access
#   data = gohort.fetch_url("https://api.example.com/x")
#
# fetch is a back-compat alias for fetch_url: older authored tools
# still work; new scripts should use fetch_url to match the
# LLM-callable tool of the same name.
#
# If GOHORT_HOOK_PATH isn't set in env, the tool wasn't granted hook
# capabilities: calls raise HookError with a clear remediation hint.

import json
import os
import socket


class HookError(RuntimeError):
    pass


class Output(str):
    """Text that is also the JSON it holds. call_tool and ask(json=True)
    return one: json.loads(out) still works (it is a str), and so do
    out.get("key"), out["key"], out[0], "key" in out and iterating, against
    the parsed value, which is what every script reached for and got
    "'str' object has no attribute 'get'"."""

    def _data(self):
        if not hasattr(self, "_parsed"):
            try:
                self._parsed = json.loads(str(self))
            except ValueError:
                self._parsed = None
        return self._parsed

    def _need(self):
        d = self._data()
        if d is None:
            raise HookError("this output is not JSON: read it as text")
        return d

    def get(self, key, default=None):
        d = self._need()
        return d.get(key, default) if isinstance(d, dict) else default

    def keys(self):
        return self._need().keys()

    def items(self):
        return self._need().items()

    def values(self):
        return self._need().values()

    def __getitem__(self, key):
        d = self._data()
        if d is None or (isinstance(key, slice) and not isinstance(d, list)):
            return str.__getitem__(self, key)
        return d[key]

    def __contains__(self, key):
        d = self._data()
        if isinstance(d, (dict, list)):
            return key in d
        return str.__contains__(self, key)

    def __iter__(self):
        d = self._data()
        if isinstance(d, (dict, list)):
            return iter(d)
        return str.__iter__(self)


# How long a call may wait for its answer, per method, a little past the
# server's deadline for it (hookMethodDeadline). Anything not listed: 330s.
_HOOK_WAIT = {"store_command": 6 * 3600 + 60, "store_action": 6 * 3600 + 60, "store_pull": 6 * 3600 + 60,
              "run_agent": 6 * 3600 + 60, "run_pipeline": 6 * 3600 + 60}


# The connections gohort.connect opened, by socket file number: the id
# gohort.starttls names one by.
_connections = {}


class Credential(object):
    """A credential made of fields. A plain field reads as its value; a
    secret field reads as a stand-in, a string made for this run that gohort
    swaps for the real value as a request through this credential leaves for
    its server (fetch_via, or a fetch to a server it covers), and that means
    nothing anywhere else. Use a stand-in where the secret goes: a header, a
    body, a query. The real value never reaches this script.

        mail = gohort.secret("mail")
        mail.username()                  # a field, by name
        mail.field("password")           # the same, for any name
        mail.format("{username}:{password}", encode="base64")
                                         # combined and encoded: base64, url or hex
    """

    def __init__(self, hook, name, fields):
        self._hook = hook
        self._name = name
        self._fields = fields

    def names(self):
        """The credential's field names."""
        return [f.get("name") for f in self._fields]

    def field(self, name):
        """A plain field's value, or a secret field's stand-in."""
        return self._hook._call("secret", {"name": self._name, "field": name})["value"]

    def format(self, template, encode=None):
        """template with each {field} filled in, then encoded (base64, url or
        hex). A stand-in when a secret field is in it."""
        return self._hook._call("secret", {"name": self._name, "template": template, "encode": encode or ""})["value"]

    def connect(self):
        """A connection to this credential's server: gohort.connect."""
        return self._hook.connect(self._name)

    def __getattr__(self, name):
        if name.startswith("_") or name not in self.names():
            raise AttributeError("credential %r has no field %r (its fields: %s)" % (self._name, name, ", ".join(self.names())))
        return lambda: self.field(name)


class _Gohort:
    def __init__(self):
        self._path = os.environ.get("GOHORT_HOOK_PATH")

    def _call(self, method, params=None):
        if not self._path:
            raise HookError(
                "GOHORT_HOOK_PATH not set: this tool was not granted hook "
                "capabilities. Re-author the tool with "
                "hook_capabilities=[\"fetch\", ...] to enable."
            )
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            # Per-I/O timeout (NOT a total operation budget): defense
            # against a wedged connection, never shorter than the server's
            # own deadline for the method. A store command or pull waits
            # for the whole command (a download can take an hour), and
            # cutting it here made the script report "timed out" while
            # the command went on running on the server.
            s.settimeout(_HOOK_WAIT.get(method, 330))
            s.connect(self._path)
            payload = (json.dumps({"method": method, "params": params or {},
                                   "token": os.environ.get("GOHORT_RELAY_TOKEN", "")})
                       + "\n").encode("utf-8")
            s.sendall(payload)
            buf = b""
            while b"\n" not in buf:
                chunk = s.recv(65536)
                if not chunk:
                    break
                buf += chunk
            line = buf.split(b"\n", 1)[0]
            resp = json.loads(line.decode("utf-8"))
        finally:
            try:
                s.close()
            except Exception:
                pass
        if "error" in resp:
            raise HookError(resp["error"])
        if "result" not in resp:
            # A response carrying neither key used to return None, and None then
            # failed somewhere else entirely: json.loads(None) raises a
            # TypeError about NoneType with nothing pointing back here. Fail at
            # the call instead, naming the method.
            raise HookError(
                method + ": the host returned no result and no error. This is a "
                "framework fault, not a problem with your script: report it "
                "rather than working around it."
            )
        return resp["result"]

    def fetch_url(self, url, method="GET", headers=None, body=None, timeout=30, save_to=None, request_headers=None):
        """HTTP request via gohort. Returns dict {status, headers, body}.
        body is a string. Capped at 10MiB response (text mode) or
        100MiB (save_to mode).

        Same name + same routing as the LLM-callable fetch_url tool:
        JS-heavy hosts (Reddit, Twitter/X, etc.) auto-route through
        browse_page; data-shaped URLs (.json, /api/, etc.) plain-HTTP.

        save_to: workspace-relative path OR an absolute path inside the
        workspace. When set, the response body streams straight to that
        file instead of being returned as a string. Right shape for
        binary downloads (images, PDFs, audio, video, archives)
        strings mangle binary content. The returned dict's "body"
        becomes a short metadata line; "path" and "bytes" carry the
        saved (always workspace-relative) location and size.

        Standard guard:

            result = fetch_url(url)
            if result["status"] != 200:
                return f"upstream {result['status']}: {result['body'][:200]}"
            data = json.loads(result["body"])   # if JSON

        Image-download example:

            r = fetch_url(image_url, save_to="meme.png")
            if r["status"] != 200: ...
            # file now exists at <workspace>/meme.png; r["path"] = "meme.png"
        """
        # request_headers is accepted as an alias for headers, as fetch_via
        # accepts it, so the api-tool spelling works in either call.
        hdrs = dict(headers or {})
        if request_headers:
            hdrs.update(request_headers)
        return self._call("fetch", {
            "url": url,
            "method": method,
            "headers": hdrs,
            "body": body or "",
            "timeout": timeout,
            "save_to": save_to or "",
        })

    # fetch: back-compat alias for fetch_url. Older tools authored
    # before the rename still work. New scripts should use fetch_url
    # so the name matches the LLM-callable tool of the same name.
    def fetch(self, url, method="GET", headers=None, body=None, timeout=30):
        return self.fetch_url(url, method=method, headers=headers,
                              body=body, timeout=timeout)

    def call_tool(self, name, **args):
        """Run one of the owner's tools and return its output as text
        (json.loads it if the tool prints JSON). The script must declare
        "tool:<name>" in its capabilities, and only a tool that never
        stops to ask before running can be called."""
        result = self._call("tool", {"name": name, "args": args})
        return Output(result.get("output", "") if isinstance(result, dict) else result)

    def ask(self, prompt, json=False):
        """Ask the app's agent one question and return its answer as text
        (a JSON string when json=True: json.loads it). No tools; the owner
        pays, under the app's daily caps. The script must declare "ask"
        in its capabilities, and the app must have an agent."""
        result = self._call("ask", {"prompt": str(prompt), "json": bool(json)})
        return Output(result.get("text", "") if isinstance(result, dict) else result)

    def run_agent(self, prompt, agent=None, thread=None, fresh=False):
        """Run one of the app's agents WITH its tools on prompt and return
        its reply as text (it reads as its JSON when the reply is JSON).
        What its tools made or attached (a song, a picture) is in the
        reply's .files: paths in this script's folder, to name in an
        action's files reply. agent=None is the app's own agent; otherwise
        name one made for the app. Under the app's daily caps; a tool that
        stops to ask before running is refused. The script must declare
        "run_agent".

        thread names a conversation to continue: the agent sees what was
        said in it before, and this exchange is added to it. It is the
        caller's own (the person, and the client they called from), so
        the same name never reaches someone else's. fresh=True starts it
        over. Without a thread each call is on its own."""
        result = self._call("run_agent", {"prompt": str(prompt), "agent": str(agent or ""),
                                          "thread": str(thread or ""), "fresh": bool(fresh)})
        if not isinstance(result, dict):
            out = Output(result)
            out.files = []
            return out
        out = Output(result.get("text", ""))
        out.files = list(result.get("files") or [])
        return out

    def run_pipeline(self, input, pipeline=None):
        """Run the app's pipeline to the end on input and return its final
        output as text. pipeline=None is the app's own. Under the app's
        daily caps, and inside this script's run, so keep it to a short
        pipeline. The script must declare "run_pipeline"."""
        result = self._call("run_pipeline", {"input": str(input), "pipeline": str(pipeline or "")})
        return Output(result.get("text", "") if isinstance(result, dict) else result)

    def knowledge_add(self, collection, title, text):
        """Add a document to one of the app's own collections (by its
        name): title names it, and a later add of the same title replaces
        it. What it adds is the app's data, searched by the app's agents,
        never part of the app itself. The script must declare
        "knowledge_add"."""
        result = self._call("knowledge_add", {"collection": str(collection), "title": str(title), "text": str(text)})
        return Output(result.get("text", "") if isinstance(result, dict) else result)

    def store_path(self, store):
        """The folder of a file store this app was granted, as a path the
        script can read (and write, when granted writing). Raises when the
        app has no grant on that store."""
        import json as _json
        stores = _json.loads(os.environ.get("GOHORT_STORES") or "{}")
        if store not in stores:
            raise HookError("this app has no grant on the file store %r; an admin grants one on the store's page (granted: %s)" % (store, ", ".join(sorted(stores)) or "none"))
        return stores[store]["path"]

    def store_command(self, store, folder, command, input=None):
        """Run a store's registered command on one of its folders and return
        what it printed. For a two-phase command, the first call (no input)
        returns its challenge; call again with input=<the response>. Needs a
        grant on that store's commands."""
        result = self._call("store_command", {"store": str(store), "folder": str(folder), "command": str(command), "input": "" if input is None else str(input)})
        return result.get("text", "") if isinstance(result, dict) else result

    def store_action(self, store, command, action, values=None):
        """Run one of a store command's mapped actions and return what it
        printed: the line an admin approved, with values (a dict, by the
        names of its {placeholders}) filled in. A folder value is a folder
        or file in that store, by its name there. Needs a grant on that
        store's commands."""
        result = self._call("store_action", {"store": str(store), "command": str(command), "action": str(action), "values": dict(values or {})})
        return result.get("text", "") if isinstance(result, dict) else result

    def query(self, q=None):
        """The app's records that meet q, the same query the page uses:
        {"where": {field: value, or field: {op: value}}, "order": "field" or
        "-field", "limit": n, "after": key}, with op one of = != < <= > >=
        in contains. Returns the list of records. For a fixed query, declare
        "reads" on the script in app.json instead: no call, and its checks
        run it."""
        result = self._call("query", {"query": dict(q or {})})
        return result.get("records", []) if isinstance(result, dict) else []

    def notify(self, title, body=None):
        """Tell the person this action ran for something, in gohort's
        notifications (and by email or phone if they chose that): whoever
        pressed the button, or the app's owner for a scheduled run. title
        is what happened, in a line; body is the detail. The same title
        again folds into one notice with a count. Actions only."""
        result = self._call("notify", {"title": str(title), "body": "" if body is None else str(body)})
        return result.get("text", "") if isinstance(result, dict) else result

    def store_pull(self, store, item, replace=False):
        """Copy a file or folder (item, by its name at the top of the other
        store) into store from the store it pulls from. A folder copies its
        prepared part, as the store is set up, adding to a copy already there
        unless replace=True; a file replaces its copy. Returns what was
        copied. Needs a grant to pull into that store."""
        result = self._call("store_pull", {"store": str(store), "item": str(item), "replace": bool(replace)})
        return result.get("text", "") if isinstance(result, dict) else result

    def store_space(self, store):
        """How full a store this app was granted is, as a dict of bytes:
        used (the whole store, even where each person has their own
        folder), cap (0: none set) and left (what may still be written
        before the cap or the disk's floor; -1: not known). These are the
        figures a write into the store is checked against."""
        result = self._call("store_space", {"store": str(store)})
        if not isinstance(result, dict):
            raise HookError("store_space: unexpected reply %r" % (result,))
        return {"used": int(result.get("used", 0)), "cap": int(result.get("cap", 0)), "left": int(result.get("left", -1))}

    def describe(self, path, title):
        """Say what a file this script made is, in a few words: a song's
        title, what a picture shows. Kept with the file and shown wherever
        the agent sees it (a listing, an attach), so the next turn can tell
        it from others of a similar name. Only a file in this run's own
        folder."""
        result = self._call("describe", {"path": os.path.abspath(str(path)), "title": str(title)})
        return result.get("text", "") if isinstance(result, dict) else result

    def log(self, msg, level="info"):
        """Route a message into gohort's log stream.
        level: debug, info, warn, error."""
        return self._call("log", {"level": level, "msg": str(msg)})

    def secret(self, name):
        """Return the decrypted secret for a registered credential, or, for
        a credential made of fields, a Credential whose secret fields are
        stand-ins. Tool must declare "secret:<name>" in hook_capabilities."""
        result = self._call("secret", {"name": name})
        if isinstance(result, dict) and result.get("type") == "fields":
            return Credential(self, name, result.get("fields") or [])
        return result["secret"] if isinstance(result, dict) else result

    def connect(self, credential):
        """A socket to a connection credential's server (its Base URL is
        tls://host:port or starttls://host:port), opened by gohort. Speak the
        protocol over it in plain text: gohort does the TLS, checking the
        certificate, and once the connection is encrypted swaps the
        credential's stand-ins for the real values in what you send. What
        comes back has each real value masked. For starttls://, say
        STARTTLS yourself, read the server's yes, then call
        gohort.starttls(sock). Tool must declare "connect:<name>"."""
        import base64 as _b64
        if not self._path:
            raise HookError("GOHORT_HOOK_PATH not set: this run has no hook to connect through")
        token = os.environ.get("GOHORT_RELAY_TOKEN", "")
        auth = _b64.b64encode(("gohort:" + token).encode()).decode()
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        s.settimeout(60)
        s.connect(self._path)
        s.sendall((json.dumps({"method": "relay", "params": {}, "token": token}) + "\n").encode() + (
            "CONNECT credential.gohort:1 HTTP/1.1\r\nHost: credential.gohort:1\r\nX-Gohort-Credential: %s\r\nProxy-Authorization: Basic %s\r\n\r\n"
            % (credential, auth)).encode())
        head = b""
        while b"\r\n\r\n" not in head:
            ch = s.recv(1)
            if not ch:
                break
            head += ch
        lines = head.decode("latin-1").split("\r\n")
        parts = lines[0].split(" ")
        if len(parts) < 2 or parts[1] != "200":
            rest = b""
            while True:
                try:
                    ch = s.recv(4096)
                except Exception:
                    break
                if not ch:
                    break
                rest += ch
            s.close()
            raise HookError("connect(%r): %s" % (credential, rest.decode("utf-8", "replace").strip() or lines[0] or "the connection was closed"))
        for ln in lines[1:]:
            k, _, v = ln.partition(":")
            if k.strip().lower() == "x-gohort-connection":
                _connections[s.fileno()] = v.strip()
        s.settimeout(None)
        return s

    def starttls(self, sock):
        """Encrypt a starttls:// connection, once the server has agreed to
        STARTTLS. Nothing is swapped on it before this."""
        cid = _connections.get(sock.fileno())
        if not cid:
            raise HookError("starttls: that socket is not a connection gohort.connect opened")
        self._call("starttls", {"connection": cid})

    def fetch_via(self, credential, url, method="GET", body=None, headers=None, request_headers=None, timeout=None, save_to=None):
        """HTTP via a named gohort credential: URL allowlist enforced,
        auth injected server-side, audit logged. Tool must declare
        "fetch_via:<credential>" in hook_capabilities. headers is an
        optional dict of extra request headers (e.g. {"Depth": "1"} for
        CalDAV PROPFIND); the credential's auth header always wins.
        request_headers is accepted as an alias for headers (the name
        api-mode tools use), so either spelling works.

        Returns {status, status_line, body}: status is the NUMERIC code,
        the same shape fetch_url returns, so the standard guard works:

            r = fetch_via("apple_caldav", url, method="PROPFIND",
                          body=xml, headers={"Depth": "1"})
            if r["status"] != 207: ...

        status_line carries the full "HTTP 207 Multi-Status" text when you
        want the reason phrase.

        save_to writes the whole response body to that workspace file (up
        to 100MB) and returns its path as "path"; body is then a one-line
        summary. Use it for a large response, such as audio or an image
        returned inline: a body too big to read in one piece is an error
        without it, never a silently cut body."""
        hdrs = dict(headers or {})
        if request_headers:
            hdrs.update(request_headers)
        # timeout (seconds, up to 300) raises the wait for a slow call, such
        # as a generation that answers with the finished result; it never
        # shortens the default.
        return self._call("fetch_via", {
            "credential": credential,
            "url": url,
            "method": method,
            "body": body or "",
            "headers": hdrs,
            "timeout": timeout or 0,
            "save_to": save_to or "",
        })

    def browse_page(self, url):
        """Load url in a real headless browser (Chromium): JavaScript
        executed, cookies handled, and return dict {status, headers,
        body}, same shape as fetch_url(). body is the rendered page's
        readable text (up to ~10000 chars). Tool must declare
        "browse_page" in hook_capabilities.

        Same return shape and same SSRF guards as fetch_url(): only
        the underlying fetch engine differs (Chromium vs raw HTTP).
        Standard guard:

            result = browse_page(url)
            if result["status"] != 200: ...
            text = result["body"]

        Use directly when you KNOW the page needs JS (Reddit, Twitter/X,
        SPA news): gohort.fetch_url already auto-routes these hosts
        through browse_page transparently, so you usually don't need to
        reach for browse_page yourself. Slow (5-20s) and heavier than
        fetch_url, so prefer fetch_url when the page might be static."""
        return self._call("browse_page", {"url": url})


gohort = _Gohort()


# Module-level function aliases: same operations, function-call style.
# Every method on the singleton has a matching free function here so
# the "from gohort import X" import shape works for any X the
# singleton exposes.
def fetch_url(url, method="GET", headers=None, body=None, timeout=30, save_to=None, request_headers=None):
    return gohort.fetch_url(url, method=method, headers=headers,
                            body=body, timeout=timeout, save_to=save_to,
                            request_headers=request_headers)


def fetch(url, method="GET", headers=None, body=None, timeout=30, save_to=None):
    return gohort.fetch_url(url, method=method, headers=headers,
                            body=body, timeout=timeout, save_to=save_to)


def browse_page(url):
    return gohort.browse_page(url)


def log(msg, level="info"):
    return gohort.log(msg, level=level)


def call_tool(name, **args):
    return gohort.call_tool(name, **args)


def ask(prompt, json=False):
    return gohort.ask(prompt, json=json)


def run_agent(prompt, agent=None, thread=None, fresh=False):
    return gohort.run_agent(prompt, agent=agent, thread=thread, fresh=fresh)


def run_pipeline(input, pipeline=None):
    return gohort.run_pipeline(input, pipeline=pipeline)


def knowledge_add(collection, title, text):
    return gohort.knowledge_add(collection, title, text)


def secret(name):
    return gohort.secret(name)


def store_path(store):
    return gohort.store_path(store)


def store_command(store, folder, command, input=None):
    return gohort.store_command(store, folder, command, input=input)


def store_action(store, command, action, values=None):
    return gohort.store_action(store, command, action, values=values)


def notify(title, body=None):
    return gohort.notify(title, body=body)


def query(q=None):
    return gohort.query(q)


def describe(path, title):
    return gohort.describe(path, title)


def store_pull(store, item, replace=False):
    return gohort.store_pull(store, item, replace=replace)


def store_space(store):
    return gohort.store_space(store)


def connect(credential):
    return gohort.connect(credential)


def starttls(sock):
    return gohort.starttls(sock)


def fetch_via(credential, url, method="GET", body=None, headers=None, request_headers=None, timeout=None, save_to=None):
    return gohort.fetch_via(credential, url, method=method, body=body, headers=headers, request_headers=request_headers, timeout=timeout, save_to=save_to)


def param(name, default=""):
    """A value the run was handed (a param, an input, an app's records), as
    text. One too large for an environment variable (over 100 KB) arrives
    as a file named by <name>_file, with <name> left empty; this reads it
    either way, so a script that works on a small value keeps working on a
    large one."""
    v = os.environ.get(name, "")
    if v == "":
        path = os.environ.get(name + "_file", "")
        if path:
            with open(path, encoding="utf-8") as f:
                return f.read()
    return v if v != "" else default


def records():
    """The app's records, as a list. Use it rather than reading the records
    environment variable: a large set arrives as a file, and the variable is
    then empty."""
    return json.loads(param("records") or "[]")

class _DatabaseTier:
    """One tier of an app's database: rows by table and key, as the page's
    app.database.user / .global has them."""

    def __init__(self, tier):
        self._tier = tier

    def _op(self, op, table, **kw):
        params = {"op": op, "tier": self._tier, "table": table}
        params.update(kw)
        result = gohort._call("db", params)
        return result.get("result") if isinstance(result, dict) else result

    def get(self, table, key):
        """The value under key in table, or None."""
        return self._op("get", table, key=str(key))

    def set(self, table, key, value):
        """Keep value under key (None or "" makes a new key); returns the row
        as stored. In an action only: a data source reads."""
        return self._op("set", table, key="" if key is None else str(key), value=value)

    def unset(self, table, key):
        """Remove the row under key. In an action only."""
        return self._op("unset", table, key=str(key))

    def keys(self, table):
        """The table's keys."""
        return self._op("keys", table) or []

    def list(self, table, query=None):
        """The table's rows that meet query ({where, order, limit, after})."""
        return self._op("list", table, query=dict(query or {})) or []

    def count(self, table, where=None):
        """How many rows meet where."""
        return self._op("count", table, where=dict(where or {})) or 0


class _DatabaseSettings:
    """The app's settings, as the run sees them: the owner's, and the
    person's own for a per-person one. A secret's value is here."""

    def get(self, name, default=None):
        v = param(name)
        return default if v == "" else v


class _Database:
    """An app's database: user (the run's person's rows), global_ (rows every
    user reads; global is a Python keyword) and settings."""

    def __init__(self):
        self.user = _DatabaseTier("user")
        self.global_ = _DatabaseTier("global")
        self.settings = _DatabaseSettings()


database = _Database()


def me():
    """Who an app's script runs for: {"id", "username", "name", "email",
    "role", "groups", "admin"}, as the page's app.me() gives it. id is
    theirs in this app (the caller value), role is owner, manager or user,
    email is "" when their username is not one, groups is their groups
    among those the app is shared with ([{"id", "name"}]), admin is whether
    they administer this gohort. A scheduled run is its owner's."""
    try:
        groups = json.loads(param("caller_groups") or "[]")
    except ValueError:
        groups = []
    return {"id": param("caller"), "username": param("caller_username"),
            "name": param("caller_name"), "email": param("caller_email"),
            "role": param("caller_role"), "groups": groups,
            "admin": param("caller_admin") == "true"}
`

// --- the shell network default -------------------------------------------

// tuneShellNetworkClosed is the deployment's answer to whether a shell command
// reaches the network only when it says it needs to.
//
// OFF by default, which is what this codebase has always actually done: the
// sandbox asked the privacy connector and nothing else, so in an ordinary turn
// every command shared the host's namespace. The field that was supposed to
// gate it, TempTool.RawNetwork, was read by nothing.
//
// ON by default since 2026-09 (security audit): an open shell reached loopback
// and LAN services past every SSRF guard the fetch paths apply. A tool that
// needs raw sockets declares raw_network (and asks in chat before it runs);
// ordinary HTTP goes through gohort.fetch, which is audited and public-only. A
// deployment that relied on the old behaviour can switch it back off.
const tuneShellNetworkClosed = "tune_shell_network_closed"

func init() {
	RegisterTunable(TunableSpec{
		Key: tuneShellNetworkClosed, Category: "Sign-in & security",
		Label: "Shell tools reach the network only when they declare it",
		Help:  "ON (the default): a shell command gets no network namespace unless its tool record sets raw_network, and ordinary HTTP goes through the audited gohort.fetch hook. OFF (the historical behaviour): every shell command shares the host's network, loopback and LAN included.",
		Kind:  KindBool, Default: 1, Min: 0, Max: 1,
	})
	sandbox.ShellNetworkClosedByDefault = func() bool { return TuneBool(tuneShellNetworkClosed) }
	RegisterTunable(TunableSpec{
		Key: tuneMacPersonalReadsClosed, Category: "Sign-in & security",
		Label: "On macOS, sandboxed commands stay out of home folders and volumes",
		Help:  "ON (the default): a command run in the macOS sandbox cannot read /Users, /Volumes or this account's home, except its project, the folders it was handed, and toolchains installed there that are on PATH (a Go SDK, nvm, pyenv, ~/.cargo). OFF: it can read anything on the disk but gohort's data and the named secrets (~/.ssh, keychains), as before. Linux sandboxes see only the system folders and the project either way.",
		Kind:  KindBool, Default: 1, Min: 0, Max: 1,
	})
	sandbox.SeatbeltPersonalReadsClosed = func() bool { return TuneBool(tuneMacPersonalReadsClosed) }
}

// tuneMacPersonalReadsClosed keeps a macOS sandboxed command out of people's
// own storage. The macOS sandbox cannot confine reads to a list (a profile
// that does aborts on load), so it read the whole disk but the named
// secrets: an assistant's find / -name esb.tgz walked a whole home. Denying
// the home folders and volumes as a whole, then giving back what a run
// needs, is the same shape that already keeps gohort's data out.
const tuneMacPersonalReadsClosed = "tune_mac_sandbox_personal_reads_closed"

// credentialAsksEachCall reports whether the credential a name resolves to
// for user is set to ask before every call.
func credentialAsksBefore(name, user, method, rawURL, body string, headers map[string]any) bool {
	c, ok := Secure().Resolve(name, user)
	return ok && c.AsksBeforeCall(method, rawURL, body, headers)
}

// hookBody and hookHeaders are a script request's body and headers, as its
// fetch sends them.
func hookBody(params map[string]interface{}) string {
	b, _ := params["body"].(string)
	return b
}

func hookHeaders(params map[string]interface{}) map[string]any {
	h, _ := params["headers"].(map[string]interface{})
	return h
}

// hookMethod is a script request's HTTP method, GET when it names none.
func hookMethod(params map[string]interface{}) string {
	if m, ok := params["method"].(string); ok && strings.TrimSpace(m) != "" {
		return strings.ToUpper(strings.TrimSpace(m))
	}
	return "GET"
}

// ScrubHandedOut replaces every raw key this hook gave the script, and its
// URL-, JSON-, base64- and hex-encoded forms, with [REDACTED] in out. A script
// that prints a key in some other disguise is not caught here: a key that
// must never reach the model is a secured one, which no script is handed.
func (h *SandboxHook) ScrubHandedOut(out string) string {
	if h == nil {
		return out
	}
	h.handedOutMu.Lock()
	keys := append([]string(nil), h.handedOut...)
	h.handedOutMu.Unlock()
	for _, k := range keys {
		if len(k) < 4 {
			continue
		}
		for _, v := range keyForms(k) {
			if v != "" {
				out = strings.ReplaceAll(out, v, "[REDACTED]")
			}
		}
	}
	return out
}
