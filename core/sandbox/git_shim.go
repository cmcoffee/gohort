package sandbox

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// git, as a sandboxed command has it.
//
// A sandboxed shell has no network of its own, so a real git clone fails to
// resolve the host. Running the clone on the server instead would put a
// repository someone else wrote through the server's git, outside the
// sandbox, where a clone-time git bug is the server's problem. So git still
// runs here, in the sandbox, and only its HTTP leaves: for the commands that
// fetch (clone, fetch, pull, ls-remote, submodule, remote), the stand-in
// makes sure the run's loopback relay is up (relay.go) and runs the real git
// with its remote addresses rewritten to it (url.<relay>.insteadOf, given
// with -c for this run only). gohort reads each request on its side
// (relayGit in core/sandbox_hook.go), sends it under the rules every request
// from the sandbox meets, adds a credential covering the host there, and
// streams the reply back.
//
// What follows from that shape:
//   - the token never enters the sandbox, and the clone's .git/config keeps
//     the plain URL it was given;
//   - git@host:path and ssh://git@host/path are fetched over https from the
//     same host, the way most hosts serve both;
//   - a push is refused by name, here and again by gohort;
//   - every other git command runs the real binary untouched;
//   - what the relay had to say (a refusal, a sign-in to add, a cut) is asked
//     for after git, which reports a failed request only by its status, and
//     printed.
//
// When the run has a network of its own (GOHORT_NETWORK=open), or no relay,
// the real git runs as typed. core writes this into the shim bin dir as
// _gohort_git.py (sandboxToolShims in core/sandbox_hook.go). No backticks: it
// is a Go raw string. Python 3.6 or later.

// GitShim is the git stand-in.
const GitShim = `#!/usr/bin/env python3
# git stand-in for a sandbox with no network of its own: git runs here, its
# HTTP goes through gohort's relay. See core/sandbox/git_shim.go.
import json
import os
import socket
import subprocess
import sys

# The commands that reach a remote. Everything else runs the real git as is.
FETCHING = {"clone", "fetch", "pull", "ls-remote", "submodule", "remote", "fetch-pack"}
PUSHING = {"push", "send-pack"}
# Global options that take the next argument as their value.
VALUED = {"-C", "-c", "--git-dir", "--work-tree", "--namespace", "--config-env", "--super-prefix"}

HERE = os.path.dirname(os.path.realpath(__file__))


def _real():
    here = os.path.realpath(HERE)
    for d in os.environ.get("PATH", "").split(os.pathsep):
        if not d or os.path.realpath(d) == here:
            continue
        p = os.path.join(d, "git")
        if os.path.isfile(p) and os.access(p, os.X_OK):
            return p
    return None


def subcommand(argv):
    """The git command argv runs, past the global options; "" for none."""
    i = 0
    while i < len(argv):
        a = argv[i]
        if a in VALUED:
            i += 2
            continue
        if a.startswith("-"):
            i += 1
            continue
        return a
    return ""


def relay_notes():
    """What the relay had to say during this run, read once."""
    try:
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        s.settimeout(10)
        s.connect(os.environ["GOHORT_HOOK_PATH"])
        s.sendall((json.dumps({"method": "relay_notes", "params": {},
                               "token": os.environ.get("GOHORT_RELAY_TOKEN", "")}) + "\n").encode())
        buf = b""
        while b"\n" not in buf:
            chunk = s.recv(65536)
            if not chunk:
                break
            buf += chunk
        s.close()
        resp = json.loads(buf.split(b"\n", 1)[0].decode("utf-8"))
        return (resp.get("result") or {}).get("notes") or []
    except Exception:
        return []


def main(argv):
    real = _real()
    if real is None:
        sys.stderr.write("git: command not found\n")
        return 127
    port = os.environ.get("GOHORT_RELAY_PORT", "")
    token = os.environ.get("GOHORT_RELAY_TOKEN", "")
    if os.environ.get("GOHORT_NETWORK") == "open" or not os.environ.get("GOHORT_HOOK_PATH") or not port or not token:
        os.execv(real, ["git"] + list(argv))
    cmd = subcommand(argv)
    if cmd in PUSHING:
        sys.stderr.write("git %s: not available here. This sandbox has no direct network; gohort relays git's fetches "
                         "(clone, fetch, pull, ls-remote), not pushes, which change something outside it.\n" % cmd)
        return 1
    if cmd not in FETCHING:
        os.execv(real, ["git"] + list(argv))
    if subprocess.call([sys.executable, os.path.join(HERE, "_gohort_relay")]) != 0:
        sys.stderr.write("git (through gohort): the run's relay could not start, so this cannot reach a remote\n")
        return 1
    base = "http://127.0.0.1:%s/%s/" % (port, token)
    cfg = [
        "-c", "url.%shttps/.insteadOf=https://" % base,
        "-c", "url.%shttp/.insteadOf=http://" % base,
        "-c", "url.%sssh/.insteadOf=git@" % base,
        "-c", "url.%sssh/.insteadOf=ssh://git@" % base,
        # Auth is gohort's to add, on its side: nothing here asks for one.
        "-c", "credential.helper=",
    ]
    env = dict(os.environ)
    env["GIT_TERMINAL_PROMPT"] = "0"
    # The relay is on loopback: never through a proxy the run was given.
    env["NO_PROXY"] = env["no_proxy"] = "127.0.0.1,localhost"
    rc = subprocess.call([real] + cfg + list(argv), env=env)
    for note in relay_notes():
        sys.stderr.write("git (through gohort): %s\n" % note)
    return rc
`

// The git relay (relayGit in core/sandbox_hook.go) carries a POST to
// git-upload-pack to any public host, so its body is held to what git's fetch
// sends there: pkt-lines (four hex digits of length, then the line) in
// protocol v0/v1 (want, shallow, deepen and filter lines, a flush, have
// lines, done) or v2 (command=fetch or ls-refs, capability lines, a
// delimiter, then the command's arguments). Anything else is refused, so the
// relay is not a way to send a file out. What a request git sends can still
// carry is small and shaped: object ids (40 or 64 hex digits each), a few
// short tokens (ref names, a filter, the agent string) and the URL's path,
// which is the limit SECURITY.md states.
const (
	// UploadPackMaxRequest is the most a request may hold, unpacked. A want
	// or have line is about 50 bytes; a fresh clone sends one want per ref
	// it takes, so 2 MiB is some 40,000 refs, more than all but the very
	// largest repositories advertise.
	UploadPackMaxRequest = 2 << 20
	// UploadPackMaxHaves is the most have lines one request may hold. A
	// fresh clone sends none; a fetch into an older clone sends a window
	// that starts at 16 and doubles each round. Past this the fetch is far
	// enough behind that a new clone is the better way, and the refusal
	// says so. Each have can be 20 bytes of anything, so this bounds what a
	// request can carry out.
	UploadPackMaxHaves = 4096
	// uploadPackMaxLine bounds one line: the longest git sends is the first
	// want with its capabilities, well under this.
	uploadPackMaxLine = 1024
)

// UploadPackRequest checks body, a POST to git-upload-pack sent with the
// Content-Encoding encoding, and returns it unpacked, or why it is not a
// request git's fetch makes. Git gzips a large request; the unpacked size is
// held to UploadPackMaxRequest as it is read, so a small body cannot unpack
// into a large one.
func UploadPackRequest(body []byte, encoding string) ([]byte, string) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, "the request says it is gzip and is not"
		}
		plain, err := io.ReadAll(io.LimitReader(zr, UploadPackMaxRequest+1))
		if err != nil {
			return nil, "the request says it is gzip and is not"
		}
		if len(plain) > UploadPackMaxRequest {
			return nil, fmt.Sprintf("the request unpacks to more than %d bytes, more than a fetch sends", UploadPackMaxRequest)
		}
		body = plain
	default:
		return nil, fmt.Sprintf("a request encoded as %q is not one git sends", encoding)
	}
	if len(body) > UploadPackMaxRequest {
		return nil, fmt.Sprintf("the request is over %d bytes, more than a fetch sends", UploadPackMaxRequest)
	}
	if why := checkUploadPackLines(body); why != "" {
		return nil, why
	}
	return body, ""
}

// checkUploadPackLines reads body as pkt-lines and checks each.
func checkUploadPackLines(b []byte) string {
	if len(b) == 0 {
		return "an empty request is not one git sends"
	}
	v2, first, haves := false, true, 0
	for len(b) > 0 {
		if len(b) < 4 {
			return "the request is not git's pkt-line framing"
		}
		n, err := strconv.ParseUint(string(b[:4]), 16, 16)
		if err != nil {
			return "the request is not git's pkt-line framing"
		}
		switch {
		case n == 0: // flush
			b = b[4:]
			continue
		case n == 1 && v2: // delimiter, protocol v2
			b = b[4:]
			continue
		case n <= 4 || int(n) > len(b):
			return "the request is not git's pkt-line framing"
		}
		line := strings.TrimSuffix(string(b[4:n]), "\n")
		b = b[n:]
		if len(line) > uploadPackMaxLine {
			return "a line of the request is longer than any git sends"
		}
		if first {
			first, v2 = false, strings.HasPrefix(line, "command=")
		}
		if why := checkUploadPackLine(line, v2); why != "" {
			return why
		}
		if strings.HasPrefix(line, "have ") {
			if haves++; haves > UploadPackMaxHaves {
				return fmt.Sprintf("the fetch sent more than %d have lines: the clone is too far behind to fetch through the relay, so clone it again", UploadPackMaxHaves)
			}
		}
	}
	return ""
}

// uploadPackFlags are the argument lines that are a word alone.
var uploadPackFlags = map[string]bool{
	"done": true, "thin-pack": true, "no-progress": true, "include-tag": true, "ofs-delta": true,
	"deepen-relative": true, "sideband-all": true, "wait-for-done": true, "peel": true,
	"symrefs": true, "unborn": true,
}

// checkUploadPackLine checks one line of a request: its first word is one
// git sends, and what follows is the shape that word takes.
func checkUploadPackLine(line string, v2 bool) string {
	bad := fmt.Sprintf("%q is not a line git's fetch sends", trimForReason(line))
	if v2 {
		if k, v, ok := strings.Cut(line, "="); ok && !strings.Contains(k, " ") {
			switch k {
			case "command":
				if v != "fetch" && v != "ls-refs" && v != "bundle-uri" {
					return fmt.Sprintf("the relay carries git's fetch, not the %q command", trimForReason(v))
				}
				return ""
			case "agent", "object-format", "server-option", "session-id":
				if uploadPackToken(v) {
					return ""
				}
			}
			return bad
		}
	}
	word, rest, _ := strings.Cut(line, " ")
	switch word {
	case "want", "have", "shallow":
		oid, caps, _ := strings.Cut(rest, " ")
		if !uploadPackOID(oid) {
			return bad
		}
		if caps == "" {
			return ""
		}
		// The first want of a v0/v1 request carries the capabilities.
		if word != "want" || v2 {
			return bad
		}
		for _, c := range strings.Split(caps, " ") {
			if !uploadPackToken(c) {
				return bad
			}
		}
		return ""
	case "want-ref", "deepen-not", "filter", "ref-prefix", "packfile-uris":
		if uploadPackToken(rest) {
			return ""
		}
	case "deepen", "deepen-since":
		if rest != "" && strings.Trim(rest, "0123456789") == "" && len(rest) <= 20 {
			return ""
		}
	default:
		if uploadPackFlags[word] && rest == "" {
			return ""
		}
	}
	return bad
}

// uploadPackOID is an object id as git writes one: 40 (SHA-1) or 64
// (SHA-256) lowercase hex digits.
func uploadPackOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

// uploadPackToken is a ref name, a filter, a capability or an agent string:
// printable, no spaces.
func uploadPackToken(s string) bool {
	if s == "" || len(s) > 256 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

// trimForReason is a line cut short for a refusal.
func trimForReason(s string) string {
	if len(s) > 60 {
		return s[:60] + "..."
	}
	return s
}
