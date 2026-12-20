// macOS confinement, via Seatbelt (`sandbox-exec`).
//
// The Linux backend hides the filesystem: outside its bind mounts nothing
// EXISTS, because bubblewrap builds a mount namespace. Seatbelt cannot do that.
// It is a policy evaluated against the real filesystem, so the shape here is
// "deny by default, then allow named paths", and a denied path fails with a
// permission error rather than vanishing. The security outcome for the thing
// that matters — an LLM-issued command reading ~/.ssh or writing outside its
// workspace — is the same. What differs is spelled out under KNOWN GAPS below,
// because a backend that quietly confines less than the one it stands in for is
// worse than no backend at all.
//
// PATHS ARE NOT REMAPPED, which is why seatbeltSandbox.remapsPaths() is false.
// The gohort helper library and the managed python deps are allowed at their
// real host locations, and sandboxPythonPath already points PYTHONPATH there
// when the backend does not remap. That is the whole reason remapsPaths()
// exists rather than a bwrap check.
//
// ON THE DEPRECATION. `sandbox-exec` has carried a deprecation notice since
// 10.10 and its profile language has never been publicly documented. It is
// still shipping, still used inside macOS, and it is the only mechanism that
// confines an arbitrary child process without entitlements and a signed bundle.
// So it is used, and it is used defensively: seatbeltUsable() runs a trivial
// command under a real profile at startup, and a failure demotes this host to
// the none backend with a loud log rather than breaking every shell tool on the
// machine. If a future macOS drops it, that is what happens — degraded, not
// broken, and said out loud.
//
// KNOWN GAPS versus bubblewrap, none of which are silent:
//   - No PID/UTS/IPC namespaces. Seatbelt governs file, network and mach
//     access; it does not give the child its own process table.
//   - No tmpfs. /tmp is the real /tmp, writable, shared with the host.
//   - Metadata is readable filesystem-wide (see seatbeltProfile). Contents are
//     not. A command can learn that a path exists without reading it.
package sandbox

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/core/deps"
	"github.com/cmcoffee/snugforge/nfo"
)

// seatbeltProbeTimeout bounds the startup probe. Generous for spawning
// /usr/bin/true, short enough that a wedged sandbox-exec cannot hold up the
// first shell tool of the process.
const seatbeltProbeTimeout = 10 * time.Second

// seatbeltBinary is Apple's profile-driven sandbox launcher.
const seatbeltBinary = "/usr/bin/sandbox-exec"

// seatbeltDeniedReads are the things a sandboxed command must not read, named
// relative to the user's home unless absolute.
//
// A DENY-LIST, and that is a retreat from how this file started. It began as an
// allow-list — read only these system directories — which is the stronger
// design and does not load: macOS aborts a profile that scopes file-read* by
// subpath, because a dynamically-linked binary reaches paths no list here can
// anticipate. Measured on the target machine: "(deny default)" with an
// unrestricted "(allow file-read*)" runs; the same profile with
// "(allow file-read* (subpath \"/usr\") (subpath \"/System\"))" aborts on load,
// with or without file-read-metadata.
//
// So reads are broad and the secrets are named. Weaker in principle — a command
// can read anything not on this list — and it holds the case that actually
// matters, which is an LLM-issued command reading the operator's keys. Writes
// and network stay properly constrained, and those are the axes Seatbelt can
// enforce reliably.
//
// Since 0.9.506 people's own storage is denied as a whole too (/Users,
// /Volumes, this user's home: seatbeltPersonalRoots), with the project, the
// folders a run is handed and the toolchains on PATH given back after it.
// Denying a subtree after the blanket allow loads where allowing one alone
// does not; it is how gohort's data directory has always been kept out.
//
// Anything added here must be a path a legitimate tool never needs.
var seatbeltDeniedReads = []string{
	".ssh",              // private keys
	".aws",              // credentials + config
	".config/gcloud",    //
	".gnupg",            //
	".kube",             // cluster credentials
	".docker",           // registry tokens in config.json
	"Library/Keychains", // macOS keychain
}

// seatbeltDeniedReadFiles are single FILES to deny, rendered as literals.
//
// Separate from the list above for the reason /dev/null needed separating from
// the writable directories: subpath means "this directory and everything under
// it", and a subpath filter naming a regular file is not a narrower rule, it is
// a malformed one. Getting this wrong on a DENY is the worse direction — the
// profile still loads or not, but nobody notices a protection that was never
// expressible.
var seatbeltDeniedReadFiles = []string{
	".netrc",
	".git-credentials",
}

// seatbeltWritePaths are DIRECTORIES writable regardless of the run shape. The
// real /tmp, because Seatbelt has no tmpfs to substitute — noted in the file
// header as a gap rather than pretended away.
var seatbeltWritePaths = []string{
	"/tmp", "/private/tmp", "/var/tmp", "/private/var/tmp",
}

// seatbeltWriteFiles are individual writable FILES, rendered as literals.
//
// Device nodes belong here and not in the list above: subpath means "this
// directory and everything under it", and /dev/null is a character device with
// nothing under it. It was in the directory list, so the profile asked for a
// subtree of a device node — a filter the compiler has no meaning for, which is
// how a profile that reads correctly aborts on load with nothing to say.
var seatbeltWriteFiles = []string{
	"/dev/null", "/dev/zero", "/dev/random", "/dev/urandom", "/dev/dtracehelper", "/dev/tty",
}

// seatbeltSandbox confines with sandbox-exec.
type seatbeltSandbox struct{ path string }

func (s seatbeltSandbox) name() string   { return "seatbelt" }
func (s seatbeltSandbox) confines() bool { return true }

// remapsPaths is false: Seatbelt constrains the REAL filesystem rather than
// presenting a rearranged one. Answering true here would put PYTHONPATH and the
// shim bin dir at bubblewrap's mount points, which exist nowhere on macOS, and
// every hook-using script would die on its first line with ModuleNotFoundError.
func (s seatbeltSandbox) remapsPaths() bool { return false }

// scopesReads is false, and this is the ONE place that fact is recorded where a
// caller can act on it.
//
// seatbeltProfile emits a blanket "(allow file-read*)" — it has to, because
// macOS aborts a profile that scopes file-read* by subpath (measured; see
// seatbeltDeniedReads). Reads are narrowed only by the named secret denials, so
// there is no way to say "this folder and nothing else" here.
//
// It was answered by confines() before, which is true and was the wrong
// question: a path-scoped run passed the guard on macOS and then executed with
// the scoped folder readable AND the rest of the filesystem with it. Saying so
// here turns that into a refusal that names the reason.
func (s seatbeltSandbox) scopesReads() bool { return false }

// inheritsEnv: sandbox-exec hands its environment to the command it starts.
func (s seatbeltSandbox) inheritsEnv() bool { return true }

func (s seatbeltSandbox) build(ctx context.Context, run sandboxRun) *exec.Cmd {
	spec := seatbeltSpec{
		Workspace:    run.WorkspaceDir,
		Writable:     run.Writable,
		AllowNetwork: run.AllowNetwork,
		HookSocket:   hookSocketPath(run.Env, run.WorkspaceDir),
		RelayPort:    run.Env[RelayPort],
	}
	// The pipe and script shapes are pure data transformation: no workspace, no
	// outbound. Mirrors bwrapPipeArgv / bwrapScriptArgv, which both pass
	// --unshare-net unconditionally.
	if run.Kind != sandboxShellRun {
		spec.Workspace = ""
		spec.Writable = nil
		spec.AllowNetwork = false
		spec.HookSocket = ""
		spec.RelayPort = ""
	}
	// Ensure* writes the helper package and the managed deps to their host
	// locations and reports where they landed. Reads are open filesystem-wide,
	// EXCEPT the data directory the deny rules take back, and these two live
	// inside it (beside the workspaces), so they are given back explicitly,
	// with the folders this run was handed to read.
	for _, p := range append([]string{gohortLibDir(), deps.EnsurePyDepsDir()}, run.ReadOnly...) {
		if strings.TrimSpace(p) != "" {
			spec.Readable = append(spec.Readable, p)
		}
	}
	// And the paths it must open (sandboxRun.Reach). Reads being open does not
	// cover them when they sit in the data directory: a bundle Anvil unpacks
	// waits there, beside the checkouts, and git was refused it ("error
	// opening the bundle: Operation not permitted"). A folder is given back
	// as a subtree, a file as itself (subpath names a directory).
	for _, p := range run.Reach {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			spec.Readable = append(spec.Readable, p)
		} else {
			spec.ReadableFiles = append(spec.ReadableFiles, p)
		}
	}

	if SeatbeltPersonalReadsClosed == nil || SeatbeltPersonalReadsClosed() {
		spec.PersonalClosed = true
		spec.Toolchains = seatbeltToolchainRoots(os.Getenv("PATH"), deps.Python())
	}

	profile := seatbeltProfile(spec)
	var argv []string
	switch run.Kind {
	case sandboxScriptRun:
		argv = []string{"-p", profile, run.Interpreter, "-c", run.Command}
	default:
		command := run.Command
		// With homes out of reach, git's global config (~/.gitconfig) is
		// one it cannot open, and every git command warned so. It reads
		// none instead, unless the run names one.
		if spec.PersonalClosed {
			command = `GIT_CONFIG_GLOBAL="${GIT_CONFIG_GLOBAL:-/dev/null}"; export GIT_CONFIG_GLOBAL; ` + command
		}
		argv = []string{"-p", profile, "/bin/sh", "-c", command}
	}
	c := exec.CommandContext(ctx, s.path, argv...)
	if run.Kind == sandboxShellRun {
		// run.cwd(), not run.WorkspaceDir: a caller may start the command in a
		// directory it only reads. Nothing has to be added to the profile for
		// that — reads are allowed filesystem-wide by construction (see
		// scopesReads), so the directory is already reachable. What it does NOT
		// get is write access: the writable set above is seatbeltWritePaths plus
		// the workspace, and a WorkDir outside both stays read-only.
		c.Dir = run.cwd()
	} else {
		c.Dir = "/tmp"
	}
	return c
}

// seatbeltSpec is what a profile is generated from.
type seatbeltSpec struct {
	Workspace string   // the single writable working directory, or "" for none
	Writable  []string // further folders the command may write (sandboxRun.Writable)
	// Readable are folders read access is given BACK to after the deny rules:
	// gohort's own helper package and Python deps, which live beside the
	// workspaces inside the data directory those rules deny, and the folders
	// the run was given to read (sandboxRun.ReadOnly, a store granted to an
	// app). Without it every "from gohort import ..." on macOS failed with
	// ModuleNotFoundError: Python skips a path entry it cannot read.
	Readable []string
	// ReadableFiles are single files given back the same way, rendered as
	// literals: a path the run must open (sandboxRun.Reach) that is a file.
	ReadableFiles []string
	HookSocket    string // unix socket the hook listens on, or ""
	// RelayPort is the run's loopback relay port (relay.go), or "". The
	// one localhost port a closed run may bind and connect to: macOS has no
	// private loopback, so opening localhost wholesale would hand the
	// command every service on the machine, gohort's own included.
	RelayPort string
	// PersonalClosed denies reading people's own storage: every home folder
	// (/Users), mounted volumes (/Volumes) and this user's home wherever it
	// is (SeatbeltPersonalReadsClosed). Toolchains are the folders given
	// back inside it, so a compiler installed in a home folder still runs.
	PersonalClosed bool
	Toolchains     []string
	// No read-only path list. Reads are allowed filesystem-wide by
	// construction (a subpath-scoped file-read* aborts the profile), so a
	// field naming readable directories could only ever describe paths that
	// were already readable — see seatbeltSandbox.scopesReads.
	AllowNetwork bool
}

// seatbeltProfile renders an SBPL profile.
//
// Pure text in, text out, with no filesystem or exec of its own, so every rule
// this produces is checkable from a Linux test run. That matters more here than
// anywhere else in the sandbox code: the profile is the entire security
// boundary on macOS, it is written in a language with no public specification,
// and it executes on a machine the test suite never runs on.
func seatbeltProfile(spec seatbeltSpec) string {
	var b strings.Builder
	b.WriteString("(version 1)\n(deny default)\n")

	// Metadata filesystem-wide. A deliberate widening over bubblewrap, which
	// hides unlisted paths entirely: macOS resolves a path by stat-ing every
	// ancestor, and denying that makes even permitted paths unreachable.
	// Contents stay denied, so this leaks existence and not content.
	b.WriteString("(allow file-read-metadata)\n")

	// Process and runtime basics. Without mach-lookup almost nothing on macOS
	// starts — the dynamic linker and libSystem both need it.
	b.WriteString("(allow process-fork)\n")
	b.WriteString("(allow signal (target self))\n")
	b.WriteString("(allow sysctl-read)\n")
	b.WriteString("(allow mach-lookup)\n")

	// Two rules rather than one combined "(allow file-read* process-exec ...)".
	// Both forms are meant to be legal, but the profile language has no public
	// specification and a rejected profile aborts with no useful message, so the
	// plainest construct that expresses the intent is worth preferring on
	// principle — there is nowhere to look up which of two spellings a given
	// macOS accepts.
	// Reads are broad because scoping them by subpath aborts the profile — see
	// seatbeltDeniedReads. process-exec follows: a binary that cannot be read
	// cannot be run, and scoping exec while reads are open buys nothing.
	b.WriteString("(allow file-read*)\n")
	b.WriteString("(allow process-exec)\n")

	// Then take the secrets back. SBPL applies the LAST matching rule, so these
	// override the blanket allow above and must come after it — inverted, they
	// would be silently overruled and the profile would look right while
	// protecting nothing.
	if denies := seatbeltDenyRules(); denies != "" {
		b.WriteString(denies)
	}
	// And people's own storage, as a whole: what a command has no business
	// walking (find / ran over a whole home). Given back below are the
	// project, the folders the run was handed, and the toolchains installed
	// in it.
	if spec.PersonalClosed {
		for _, p := range seatbeltPersonalRoots() {
			b.WriteString("(deny file-read* " + sbSubpath(p) + ")\n")
		}
		if len(spec.Toolchains) > 0 {
			b.WriteString("(allow file-read*\n")
			for _, p := range spec.Toolchains {
				b.WriteString("  " + sbSubpath(p) + "\n")
			}
			b.WriteString(")\n")
			// A toolchain given back must never give back a secret.
			b.WriteString(seatbeltSecretDenyRules())
		}
	}
	// And give back what a run needs from inside the denied directory: the
	// helper package, the Python deps, the folders it was handed to read, the
	// paths it must open.
	// After the denies, for the same last-match reason.
	if len(spec.Readable)+len(spec.ReadableFiles) > 0 {
		b.WriteString("(allow file-read*\n")
		for _, p := range spec.Readable {
			b.WriteString("  " + sbSubpath(p) + "\n")
		}
		for _, f := range spec.ReadableFiles {
			b.WriteString("  " + sbLiteral(f) + "\n")
		}
		b.WriteString(")\n")
	}

	write := append([]string{}, seatbeltWritePaths...)
	if spec.Workspace != "" {
		write = append(write, spec.Workspace)
	}
	for _, p := range spec.Writable {
		if strings.TrimSpace(p) != "" {
			write = append(write, p)
		}
	}
	b.WriteString("(allow file-read* file-write*\n")
	for _, p := range write {
		b.WriteString("  " + sbSubpath(p) + "\n")
	}
	for _, f := range seatbeltWriteFiles {
		b.WriteString("  " + sbLiteral(f) + "\n")
	}
	b.WriteString(")\n")

	if spec.AllowNetwork {
		b.WriteString("(allow network*)\n")
		// Every run's hook socket is in one folder, and a run allowed the
		// network could connect to any of them: another run's socket acts
		// with that run's grants and credentials. So the folder is taken back
		// and this run's own socket given back, in that order (the last
		// matching rule applies). Each request also carries the run's token
		// (core's carriesRunToken): this is the second of two locks. Other
		// unix sockets (the resolver's, say) stay reachable.
		b.WriteString("(deny network-outbound " + sbSubpath(filepath.Join(os.TempDir(), HookSocketDirName)) + ")\n")
		if spec.HookSocket != "" {
			b.WriteString("(allow network-outbound " + sbLiteral(spec.HookSocket) + ")\n")
		}
	} else if spec.HookSocket != "" {
		// Even with outbound denied, the hook has to stay reachable — it is how
		// a sandboxed script performs the network calls it is NOT allowed to
		// make directly, under capability checks on the host side. A unix
		// socket connect is network-outbound in SBPL, so it needs naming even
		// though nothing leaves the machine.
		b.WriteString("(allow network-outbound " + sbLiteral(spec.HookSocket) + ")\n")
		if port := spec.RelayPort; port != "" && strings.Trim(port, "0123456789") == "" {
			// The relay: it binds and serves this port, and git or a proxy
			// client in the run connects to it. That port only. An ip filter
			// takes a bare string, not a (literal ...); the port is digits
			// alone (checked above), so it needs no escaping.
			addr := `"localhost:` + port + `"`
			b.WriteString("(allow network-bind (local ip " + addr + "))\n")
			b.WriteString("(allow network-inbound (local ip " + addr + "))\n")
			b.WriteString("(allow network-outbound (remote ip " + addr + "))\n")
		}
	}
	if spec.HookSocket != "" {
		b.WriteString("(allow file-read* file-write* " + sbLiteral(spec.HookSocket) + ")\n")
	}
	return b.String()
}

// seatbeltDenyRules renders the read denials, resolved against the user's home.
//
// A path that cannot be resolved is skipped rather than guessed at: a deny rule
// naming the wrong directory protects nothing and reads in the profile as
// though it does.
func seatbeltDenyRules() string {
	var b strings.Builder
	b.WriteString(seatbeltSecretDenyRules())
	// The deployment's own store: credentials, peer keys, every user's data. A
	// shell tool has no business reading the database that holds the secrets it
	// is being denied elsewhere.
	for _, d := range []string{workspacesDir(), bulkStagingDir()} {
		if strings.TrimSpace(d) == "" {
			continue
		}
		if parent := filepath.Dir(strings.TrimRight(d, "/")); parent != "" && parent != "/" && parent != "." {
			b.WriteString("(deny file-read* " + sbSubpath(parent) + ")\n")
		}
	}
	return b.String()
}

// seatbeltSecretDenyRules are the denials of the named secrets alone.
func seatbeltSecretDenyRules() string {
	var b strings.Builder
	for _, full := range seatbeltSecretPaths() {
		b.WriteString("(deny file-read* " + sbSubpath(full) + ")\n")
	}
	home, err := os.UserHomeDir()
	for _, p := range seatbeltDeniedReadFiles {
		full := p
		if !strings.HasPrefix(p, "/") {
			if err != nil || strings.TrimSpace(home) == "" {
				continue
			}
			full = filepath.Join(home, p)
		}
		b.WriteString("(deny file-read* " + sbLiteral(full) + ")\n")
	}
	return b.String()
}

// seatbeltSecretPaths are seatbeltDeniedReads as absolute paths.
func seatbeltSecretPaths() []string {
	home, err := os.UserHomeDir()
	var out []string
	for _, p := range seatbeltDeniedReads {
		if strings.HasPrefix(p, "/") {
			out = append(out, p)
		} else if err == nil && strings.TrimSpace(home) != "" {
			out = append(out, filepath.Join(home, p))
		}
	}
	return out
}

// SeatbeltPersonalReadsClosed reports whether a macOS sandboxed command is
// kept out of people's own storage (seatbeltSpec.PersonalClosed). Core sets
// it from an administrator's setting; on until then.
var SeatbeltPersonalReadsClosed = func() bool { return true }

// seatbeltPersonalRoots are people's own storage: every home folder, mounted
// volumes, and this user's home when it is somewhere else.
func seatbeltPersonalRoots() []string {
	out := []string{"/Users", "/Volumes"}
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) && home != "/" &&
		!strings.HasPrefix(home+"/", "/Users/") && !strings.HasPrefix(home+"/", "/Volumes/") {
		out = append(out, filepath.Clean(home))
	}
	return out
}

// seatbeltToolchainRoots are the toolchains installed in people's own storage
// that a command may still run: each PATH folder inside it, as its install
// folder (the parent of a bin or shims folder: a Go SDK's GOROOT, an nvm
// node, ~/.pyenv), and the Python gohort chose for scripts. Never a home
// itself, nor a folder holding a secret: ~/bin gives back ~/bin, not ~.
func seatbeltToolchainRoots(path, python string) []string {
	personal := seatbeltPersonalRoots()
	inPersonal := func(p string) bool {
		for _, r := range personal {
			if p == r || strings.HasPrefix(p, r+"/") {
				return true
			}
		}
		return false
	}
	home, _ := os.UserHomeDir()
	secrets := seatbeltSecretPaths()
	safe := func(p string) bool {
		p = filepath.Clean(p)
		if p == "/" || p == filepath.Clean(home) || strings.HasPrefix(filepath.Clean(home)+"/", p+"/") {
			return false
		}
		for _, r := range personal {
			if p == r || filepath.Dir(p) == r {
				return false // a volume or a whole home
			}
		}
		for _, s := range secrets {
			if s == p || strings.HasPrefix(s, p+"/") || strings.HasPrefix(p, s+"/") {
				return false
			}
		}
		return true
	}
	var dirs []string
	for _, d := range filepath.SplitList(path) {
		if filepath.IsAbs(d) {
			dirs = append(dirs, filepath.Clean(d))
		}
	}
	if filepath.IsAbs(python) {
		dirs = append(dirs, filepath.Dir(python))
	}
	seen := map[string]bool{}
	var out []string
	for _, d := range dirs {
		if !inPersonal(d) {
			continue
		}
		root := d
		if b := filepath.Base(d); b == "bin" || b == "shims" {
			root = filepath.Dir(d)
		}
		if !safe(root) {
			root = d
		}
		if !safe(root) || seen[root] {
			continue
		}
		seen[root] = true
		out = append(out, root)
	}
	return out
}

// sbSubpath renders a subpath rule.
//
// macOS matches a rule against the RESOLVED path, and /tmp, /var and /etc are
// links into /private. A rule naming /var/folders/.../T/x (where os.TempDir
// and so the hook's socket live) never matched the /private/var/folders/...
// the kernel compared, so every hook call from a script was refused with
// "Operation not permitted". Each path is therefore written as given and, when
// it differs, as it resolves; several filters in one rule match any of them.
func sbSubpath(p string) string { return sbFilters("subpath", p) }

// sbLiteral renders an exact-path rule.
func sbLiteral(p string) string { return sbFilters("literal", p) }

// sbFilters renders p, and p resolved when that differs, as filters of kind.
func sbFilters(kind, p string) string {
	out := `(` + kind + ` ` + sbString(p) + `)`
	if r := sbResolved(p); r != p {
		out += ` (` + kind + ` ` + sbString(r) + `)`
	}
	return out
}

// sbResolved is p with its symlinks resolved, through the deepest part of it
// that exists (a writable folder or a denied one may not exist yet).
func sbResolved(p string) string {
	clean := filepath.Clean(p)
	rest := ""
	for dir := clean; ; {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return clean
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}

// sbString quotes a path for SBPL.
//
// THE injection point. A profile is one argv string, and a workspace path
// containing a quote would end the string and let the rest of the path be
// parsed as policy — a directory named `"))(allow default)(deny nothing` would
// otherwise switch the sandbox off. Workspace paths are gohort-generated today
// and this must keep holding when they stop being.
func sbString(p string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		switch c := p[i]; c {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '\n', '\r':
			// Cannot be escaped into an SBPL string; dropped rather than
			// emitted raw, which would split the rule across lines.
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

var (
	seatbeltProbeOnce sync.Once
	seatbeltProbeOK   bool
)

// seatbeltUsable reports whether sandbox-exec on this host actually accepts a
// profile of the shape used here and runs a command under it.
//
// A real end-to-end probe rather than a stat of the binary. The profile
// language is undocumented and the tool has been deprecated for a decade, so
// "the binary exists" is not evidence it works — and the failure mode of
// assuming it does is that every shell tool on the Mac breaks at once, with an
// error from a sandbox nobody knew had been switched on.
func seatbeltUsable(binary string) bool {
	seatbeltProbeOnce.Do(func() {
		seatbeltProbeOK = seatbeltProbe(binary, seatbeltProbeRunner(binary))
	})
	return seatbeltProbeOK
}

// seatbeltProbe is the probe itself, taking the runner so a test can exercise
// both outcomes. Memoization lives in seatbeltUsable rather than here, or the
// first test to run would decide the answer for every test after it.
func seatbeltProbe(binary string, runner func(profile string) error) bool {
	if strings.TrimSpace(binary) == "" {
		return false
	}
	if err := runner(seatbeltProfile(seatbeltSpec{})); err != nil {
		nfo.Log("[sandbox] WARNING: %s is present but refused a probe profile (%v): "+
			"falling back to unconfined execution. Shell tools run with gohort user permissions.",
			binary, err)
		return false
	}
	nfo.Debug("[sandbox] seatbelt probe passed: shell tools are OS-sandboxed")
	return true
}

// seatbeltProbeRunner runs /usr/bin/true under the given profile.
//
// sandbox-exec's own complaint is captured and returned. Without it a rejected
// profile reports only the process result — "signal: abort trap" — which says
// that the profile was refused and nothing whatever about which rule did it.
// The profile language has no public specification, so that message is the only
// documentation there is.
func seatbeltProbeRunner(binary string) func(string) error {
	return func(profile string) error {
		ctx, cancel := context.WithTimeout(context.Background(), seatbeltProbeTimeout)
		defer cancel()
		c := exec.CommandContext(ctx, binary, "-p", profile, "/usr/bin/true")
		var stderr bytes.Buffer
		c.Stderr = &stderr
		err := c.Run()
		if err == nil {
			return nil
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("%v: %s", err, firstLines(msg, 3))
		}
		return err
	}
}

// firstLines trims a multi-line tool complaint to its opening lines, which is
// where a parser puts the thing it choked on.
func firstLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "; ")
}
