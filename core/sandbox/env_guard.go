package sandbox

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cmcoffee/snugforge/nfo"
)

// Caller-supplied environment variables, and the one place that decides which
// of them a run may carry.
//
// The keys come from places nobody vets: the model's env map on a workspace
// run, the params a model gave its own tool, the query string of a custom
// app's data source. Inside a confining backend they are harmless, since
// whatever they change happens in there. The hazard is the LAUNCHER: bwrap and
// the podman client are ordinary dynamically linked programs that start on the
// host, before any namespace exists, and the loader reads LD_PRELOAD and its
// relatives from their environment. A variable that reached the launcher's
// environment ran code as the daemon, unconfined, with every user's data in
// reach.
//
// Two rules close that, and each would close it alone:
//
//  1. On a backend that carries the variables in its argv (bwrap --setenv,
//     podman --env), they are never put on the launcher's own environment.
//     See sandboxBackend.inheritsEnv.
//  2. Names that change which code a process loads are dropped from every run
//     on every backend, because on the backends that DO hand the launcher's
//     environment down (none, Seatbelt) there is no other way in.

// unsafeEnvName reports whether a variable can change which code a process
// loads or how the C library initializes, which no tool parameter has a
// legitimate reason to do.
func unsafeEnvName(name string) bool {
	if strings.HasPrefix(name, "LD_") || strings.HasPrefix(name, "DYLD_") {
		return true
	}
	switch name {
	case "GLIBC_TUNABLES", "GCONV_PATH", "LOCPATH", "NLSPATH", "MALLOC_TRACE":
		return true
	}
	return false
}

// safeExtraEnv returns a copy of extra without the names unsafeEnvName
// refuses. A copy, since the map belongs to the caller. What it drops is
// logged by name only: the value may be a tool argument nobody should read in
// a log.
func safeExtraEnv(extra map[string]string) map[string]string {
	out := make(map[string]string, len(extra))
	var dropped []string
	for k, v := range extra {
		if unsafeEnvName(k) {
			dropped = append(dropped, k)
			continue
		}
		out[k] = v
	}
	if len(dropped) > 0 {
		sort.Strings(dropped)
		nfo.Log("[sandbox] dropped %s from a run's environment: these change which code a process loads", strings.Join(dropped, ", "))
	}
	return out
}

// CallerEnvNameRefused reports whether name is one a caller may not give a
// run's variable: whoever names the arguments (a model calling a tool, a
// person on a shared app's page or its MCP and HTTP API) chooses the
// variable names too, and the script runs with its author's reach.
//
// Two kinds are refused. The framework's own (GOHORT_*): a run's hook socket
// path came from that environment, so a caller who named it chose a host path
// the sandbox mounted read-write. And the names a shell or an interpreter
// reads for code or configuration to run (BASH_ENV, PYTHON*, NODE_OPTIONS,
// PATH, GIT_*, a proxy), which a script's author never wrote and which would
// run a caller's command with the author's workspace and grants. Names are
// matched exactly, so a parameter called "path" or "user" still works.
func CallerEnvNameRefused(name string) bool {
	if unsafeEnvName(name) {
		return true
	}
	for _, p := range refusedEnvPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	switch strings.ToUpper(name) {
	case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "FTP_PROXY":
		// curl and Python's requests also read these in lower case.
		return true
	}
	return refusedEnvNames[name]
}

// refusedEnvPrefixes are the families an interpreter or tool reads its
// configuration from (CallerEnvNameRefused).
var refusedEnvPrefixes = []string{
	"GOHORT_", "BASH_FUNC_", "PYTHON", "PERL", "RUBY", "NODE_", "NPM_CONFIG_",
	"YARN_", "PIP_", "UV_", "GIT_", "XDG_", "LUA_", "JAVA_", "_JAVA_", "JDK_",
	"SSL_", "OPENSSL_", "CURL_", "REQUESTS_", "MALLOC_",
}

// refusedEnvNames are single variables a shell or a common tool reads code,
// configuration or a command line from (CallerEnvNameRefused).
var refusedEnvNames = map[string]bool{
	"BASH_ENV": true, "ENV": true, "SHELLOPTS": true, "BASHOPTS": true, "PS4": true,
	"PROMPT_COMMAND": true, "IFS": true, "CDPATH": true, "GLOBIGNORE": true,
	"PATH": true, "HOME": true, "TMPDIR": true, "SHELL": true, "USER": true,
	"LOGNAME": true, "BROWSER": true, "EDITOR": true, "VISUAL": true, "PAGER": true,
	"MANPAGER": true, "TERMINFO": true, "TERMINFO_DIRS": true, "HOSTALIASES": true,
	"RES_OPTIONS": true, "LOCALDOMAIN": true, "TZDIR": true, "INPUTRC": true,
	"ZDOTDIR": true, "HISTFILE": true, "NETRC": true, "WGETRC": true,
	"GNUPGHOME": true, "SSH_AUTH_SOCK": true, "SSH_ASKPASS": true,
	"SUDO_ASKPASS": true, "TAR_OPTIONS": true, "LESSOPEN": true, "LESSCLOSE": true,
	"LESSKEY": true,
}

// HookSocketDirName is the folder under the temp dir where core's broker makes
// a hook socket that does not fit in the workspace (core's hookSocketPath).
// Named here so the broker and the mount below read one spelling.
const HookSocketDirName = "gohort-hk"

// hookSocketPath returns the hook socket a run's environment names, or "" when
// it names one the sandbox must not mount. A socket inside the workspace is
// returned as it is, since the workspace is mounted whole. One outside it is
// returned only when it is a unix socket directly in the broker's folder:
// GOHORT_HOOK_PATH arrives in the same map as a caller's variables, and a value
// that named any existing host path was mounted read-write.
func hookSocketPath(env map[string]string, workspaceDir string) string {
	p := env["GOHORT_HOOK_PATH"]
	if p == "" || withinDir(p, workspaceDir) {
		return p
	}
	if filepath.Clean(p) != p || filepath.Dir(p) != filepath.Join(os.TempDir(), HookSocketDirName) {
		nfo.Log("[sandbox] not mounting a hook path outside the hook socket folder")
		return ""
	}
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		nfo.Log("[sandbox] not mounting a hook path that is not a socket")
		return ""
	}
	return p
}

// withSetenv splices --setenv KEY VALUE triples into a bwrap argv before its
// "--" separator.
func withSetenv(args []string, env map[string]string) []string {
	if len(env) == 0 {
		return args
	}
	flags := make([]string, 0, len(env)*3)
	for k, v := range env {
		flags = append(flags, "--setenv", k, v)
	}
	return beforeSeparator(args, flags...)
}

// beforeSeparator inserts flags into a bwrap argv before its "--" separator.
// Past the separator bwrap treats every token as the command, so a flag there
// would be exec'd as a binary.
func beforeSeparator(args []string, flags ...string) []string {
	sepIdx := -1
	for i, a := range args {
		if a == "--" {
			sepIdx = i
			break
		}
	}
	if sepIdx < 0 {
		// Defensive: the argv lost its separator somehow. Return it
		// unmodified rather than silently corrupting the invocation.
		return args
	}
	// Copy the tail first: head and tail share a backing array, so an append
	// to head would overwrite "--", "sh", "-c" and the command in place
	// (bwrap then tried to execvp the whole shell command string).
	tail := append([]string{}, args[sepIdx:]...)
	out := make([]string, 0, len(args)+len(flags))
	out = append(out, args[:sepIdx]...)
	out = append(out, flags...)
	return append(out, tail...)
}
