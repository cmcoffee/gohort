// Which OS confinement mechanism this host actually has, and saying so.
//
// Sandboxing used to be spelled "bubblewrap": the code looked up `bwrap`, and
// treated its absence as a degraded edge case on an otherwise-Linux host. That
// is wrong on macOS in a way that is invisible from the Mac. bwrap cannot be
// installed there at all, so every LLM-issued shell command — run_local, every
// temp tool, persistent shells, export scripts, event-monitor evaluators — ran
// at the daemon's full privilege, while the one-time warning advised
// `apt install bubblewrap`. The fail-closed switch was worse: it did not harden
// anything on darwin, it just made shell tools permanently unavailable with an
// error telling the operator to install a Linux package.
//
// So the mechanism becomes a BACKEND, chosen per platform, and every message
// about it names something the reader can act on. There are two backends today
// — bubblewrap and none — and the seam exists because there will be a third:
// macOS confinement (Seatbelt) plugs in here without touching a caller.
//
// THE PROPERTY THAT GENERALIZES. Callers used to branch on "is bwrap present",
// but almost none of them cared about bubblewrap; they cared whether host
// directories appear at DIFFERENT paths inside the sandbox. bubblewrap remaps
// (it builds a mount namespace); a policy-based sandbox like Seatbelt does not
// (it constrains access to the real paths). That distinction is what decides
// where PYTHONPATH and the shim bin dir must point, and getting it wrong is a
// ModuleNotFoundError on the first line of every hook-using script. It is now
// asked as remapsPaths(), so the next backend answers it correctly by
// construction rather than by remembering.
package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/cmcoffee/snugforge/nfo"
)

// sandboxRunKind distinguishes the three shapes a sandboxed run takes. They
// differ in what the command is allowed to reach, so they cannot share one
// argv: a workspace run needs a writable directory, while a pipe or an
// evaluator script is pure data transformation that should reach no filesystem
// at all.
type sandboxRunKind int

const (
	// sandboxShellRun is a shell command with workspaceDir writable.
	sandboxShellRun sandboxRunKind = iota
	// sandboxPipeRun is a shell command fed on stdin, no workspace.
	sandboxPipeRun
	// sandboxScriptRun is an interpreter running a script body, no workspace.
	sandboxScriptRun
)

// sandboxRun describes one run. A struct rather than a parameter list because
// the shapes share most fields and differ in a couple, and threading five
// positional arguments through three backends is how they drift apart.
type sandboxRun struct {
	Kind         sandboxRunKind
	Command      string            // shell command, or the script body
	Interpreter  string            // sandboxScriptRun only
	WorkspaceDir string            // sandboxShellRun only; the single writable path
	Env          map[string]string // extras merged into the sandbox env
	AllowNetwork bool
	// ReadOnly are host paths to expose READ-ONLY inside the sandbox, at
	// the same path they have outside.
	//
	// It exists for a tool whose parameter is scoped to a registered root
	// (core/path_scope.go): the scope check proves the path, and then the
	// script cannot open it, because a sandbox binds nothing it was not
	// told about. A check that passes and a tool that fails is worse than
	// either alone — it reads as the check being wrong.
	//
	// Same path inside as out, so a resolved absolute path is correct on
	// both sides with no translation, and read-only because these are
	// somebody's registered corpus rather than the tool's scratch space.
	//
	// Only a backend whose scopesReads() is true honors this. The others
	// cannot narrow a read at all, so a run that sets this field is refused
	// before it starts (scopedRunRefusal) rather than running with the field
	// quietly ignored.
	ReadOnly []string
	// Reach are host paths the command must be able to OPEN, at the same path
	// they have outside. No promise about anything else.
	//
	// The distinction from ReadOnly is the one WorkDir already draws, widened
	// from one directory to a list, and it is a distinction the tree needed
	// rather than a nuance. core/path_scope.go says what a scope is for:
	// "turning a caller-supplied name into a path that is proved to be
	// somewhere it is allowed to be" — VALIDATION, so a model cannot point a
	// tool at ~/.ssh. The sandbox read the same field as "reads are confined
	// to this path and nothing else" and refused every path-scoped run on a
	// backend that could not guarantee that, which is every macOS deployment.
	// Nobody had promised the second thing.
	//
	// Refusing also protected nothing there: the command line is written by
	// the tool's author, the model supplies only the parameter VALUE, and that
	// value is still scope-checked before it arrives. Under bubblewrap the
	// confinement survives anyway, as a side effect of binding only what was
	// named.
	//
	// So: ReadOnly is the promise, and is refused where it cannot be kept.
	// Reach is the need, and is honored everywhere — bound read-only under
	// bubblewrap and the container, and given back under Seatbelt, whose open
	// reads stop at the data directory and people's own storage.
	Reach []string
	// WorkDir is the directory the command STARTS IN, when that is not the
	// workspace. Empty means the workspace, which is what every caller wanted
	// until one did not.
	//
	// Separate from WorkspaceDir because those were one field and they are two
	// questions. WorkspaceDir answers "what may this command WRITE"; the cwd
	// answers "where does it BEGIN". Conflating them meant a tool that must run
	// at the base of a folder it only reads — a capture tool against a bundle
	// is the case that surfaced it — could be pointed there only by making the
	// whole bundle tree writable. Two facts, two fields.
	//
	// It grants NO WRITE ACCESS. A command started here still writes only where
	// WorkspaceDir (and the backend's fixed temp paths) allow, so a tool that
	// needs to write beside its input wants the folder as its workspace, not as
	// its WorkDir. Under bubblewrap the directory is bound READ-ONLY so it
	// exists to chdir into at all; under Seatbelt reads are filesystem-wide
	// already and nothing needs binding; the none backend just sets it.
	WorkDir string
	// Writable are host folders, outside the workspace, the command may WRITE,
	// at the same path they have outside. For a grant that names folders
	// rather than a whole workspace: an app's store, where a download lands
	// and an extraction writes. Bound read-write under bubblewrap and the
	// container, added to the writable set under Seatbelt.
	Writable []string
}

// cwd is the directory the command starts in: WorkDir when set, else the
// workspace. One place, because four backends each deciding it is four chances
// for three of them to agree and the fourth to quietly ignore the field.
func (r sandboxRun) cwd() string {
	if strings.TrimSpace(r.WorkDir) != "" {
		return r.WorkDir
	}
	return r.WorkspaceDir
}

// sandboxBackend is one OS confinement mechanism.
type sandboxBackend interface {
	// name identifies the backend in logs and in the admin status panel.
	name() string
	// confines reports whether this backend actually isolates anything. False
	// for the none backend, which exists so callers have something uniform to
	// call rather than a nil check.
	confines() bool
	// remapsPaths reports whether host directories appear at different paths
	// inside the sandbox. See the file comment — this is the question callers
	// actually have.
	remapsPaths() bool
	// scopesReads reports whether this backend can restrict READS to a named
	// set of paths — i.e. whether sandboxRun.ReadOnly means anything.
	//
	// A SECOND property, distinct from confines(), because a backend can
	// genuinely confine and still be unable to keep this particular promise.
	// bubblewrap builds a mount namespace, so a path it was not told about
	// does not exist; Seatbelt evaluates a policy against the real filesystem
	// and its profile aborts on load if file-read* is scoped by subpath, so it
	// allows reads filesystem-wide and constrains writes and network instead.
	//
	// Asked separately because scopedRunRefusal used to gate on confines(),
	// which reads as the right question and is not: on macOS the guard passed
	// and the command then ran able to read the scoped folder AND everything
	// else — the exact state the guard exists to refuse. Whether a backend
	// confines and whether it can scope a read are two facts, so the next
	// backend answers both by construction rather than by remembering.
	scopesReads() bool
	// inheritsEnv reports whether the command inside receives its environment
	// by inheriting the launcher's. False when the backend carries it in the
	// argv instead (bwrap --setenv, podman --env): there a caller's variables
	// must stay OFF the launcher's own environment, since the launcher runs on
	// the host before anything is confined (see env_guard.go).
	inheritsEnv() bool
	// build returns the command to execute for one run.
	build(ctx context.Context, run sandboxRun) *exec.Cmd
}

// --- bubblewrap ---------------------------------------------------------------

type bwrapSandbox struct{ path string }

func (b bwrapSandbox) name() string      { return "bubblewrap" }
func (b bwrapSandbox) confines() bool    { return true }
func (b bwrapSandbox) remapsPaths() bool { return true } // it builds a mount namespace
func (b bwrapSandbox) scopesReads() bool { return true } // --ro-bind: unlisted paths do not exist

// inheritsEnv: no, a caller's variables go in as --setenv.
func (b bwrapSandbox) inheritsEnv() bool { return false }

func (b bwrapSandbox) build(ctx context.Context, run sandboxRun) *exec.Cmd {
	var args []string
	switch run.Kind {
	case sandboxPipeRun:
		args = withSetenv(bwrapPipeArgv(run.Command), run.Env)
	case sandboxScriptRun:
		args = bwrapScriptArgv(run.Interpreter, run.Command)
	default:
		args = bwrapArgvWithEnv(run.WorkspaceDir, run.Command, run.Env, run.AllowNetwork)
		args = withReadOnlyBinds(args, run.ReadOnly, run.WorkspaceDir)
		// Same bind, different promise — see sandboxRun.Reach. The argv is
		// identical because what a mount namespace has to do is identical;
		// only the refusal upstream differs.
		args = withReadOnlyBinds(args, run.Reach, run.WorkspaceDir)
		args = withWritableBinds(args, run.Writable, run.WorkspaceDir)
		args = withWorkDir(args, run.WorkDir, run.WorkspaceDir)
	}
	return exec.CommandContext(ctx, b.path, args...)
}

// --- none ---------------------------------------------------------------------

// noSandbox runs the command directly. Kept as a real backend rather than a nil
// case so the three call sites have no branch of their own to get wrong, and so
// "unconfined" is a state the status surface can report rather than the absence
// of one.
type noSandbox struct{}

func (noSandbox) name() string      { return "none" }
func (noSandbox) confines() bool    { return false }
func (noSandbox) remapsPaths() bool { return false }
func (noSandbox) scopesReads() bool { return false }
func (noSandbox) inheritsEnv() bool { return true }

func (noSandbox) build(ctx context.Context, run sandboxRun) *exec.Cmd {
	switch run.Kind {
	case sandboxScriptRun:
		return exec.CommandContext(ctx, run.Interpreter, "-c", run.Command)
	case sandboxPipeRun:
		c := exec.CommandContext(ctx, "sh", "-c", run.Command)
		// /tmp rather than the process's cwd: a pipe command has no workspace,
		// and leaving it in gohort's own directory points relative paths at the
		// install tree.
		c.Dir = "/tmp"
		return c
	default:
		c := exec.CommandContext(ctx, "sh", "-c", run.Command)
		c.Dir = run.cwd()
		return c
	}
}

// --- selection ------------------------------------------------------------------

var (
	sandboxOnce   sync.Once
	sandboxActive sandboxBackend
)

// activeSandbox returns the strongest backend available on this host, resolved
// once.
//
// Resolved once because the answer cannot change while the process runs — a
// binary does not appear on PATH mid-run in any way worth honoring — and
// because the alternative is a PATH lookup on every shell command.
func activeSandbox() sandboxBackend {
	sandboxOnce.Do(func() {
		sandboxActive = detectSandbox()
	})
	return sandboxActive
}

// detectSandbox picks a backend for this platform.
//
// Written as a per-GOOS switch rather than "try everything and take what
// works", so that an unimplemented platform is a stated fact rather than the
// residue of a failed lookup. That distinction is the whole reason this file
// exists: on macOS the old code's silence was indistinguishable from a Linux
// host that had simply not installed a package.
func detectSandbox() sandboxBackend {
	return detectSandboxFor(sandboxSelection{
		GOOS:      runtime.GOOS,
		Pick:      strings.ToLower(strings.TrimSpace(os.Getenv("GOHORT_SANDBOX_BACKEND"))),
		Image:     containerImage(),
		Look:      exec.LookPath,
		Seatbelt:  seatbeltUsable,
		Container: containerUsable,
	})
}

// sandboxSelection is everything the choice depends on, as data.
//
// A struct rather than five parameters because the platform, the PATH lookup
// and two probes were already four, and the probes exist so that the branch
// which runs on a machine this suite never touches is still exercised. A
// selection that could only be tested on the host it selects for is the bug
// this whole file was written to stop repeating.
type sandboxSelection struct {
	GOOS  string
	Pick  string // GOHORT_SANDBOX_BACKEND, lowercased
	Image string
	Look  func(string) (string, error)
	// Seatbelt and Container report whether a located runtime actually WORKS.
	// Both exist because on this project a binary being on PATH has twice
	// turned out to mean nothing.
	Seatbelt  func(string) bool
	Container func(containerSandbox) bool
}

// containerRuntimes are tried in order when a container backend is asked for
// without naming one.
//
// podman first, and not as a style preference: reaching /var/run/docker.sock is
// root-equivalent, so a docker backend hands the gohort daemon a capability it
// did not have in order to confine the commands it runs. Rootless podman has no
// daemon and no such socket. docker stays available because some deployments
// have only it, and an operator who types it gets it.
var containerRuntimes = []string{"podman", "docker"}

// detectSandboxFor resolves the selection.
//
// The container backends are OPT-IN and never reached by "auto". They replace
// the entire filesystem a command sees, which is a deployment decision rather
// than a strength ranking — a host with bubblewrap should keep using it, since
// bwrap confines at least as well and starts about fifty times faster.
func detectSandboxFor(sel sandboxSelection) sandboxBackend {
	switch sel.Pick {
	case "none":
		nfo.Log("[sandbox] GOHORT_SANDBOX_BACKEND=none: confinement is disabled by configuration")
		return noSandbox{}
	case "podman", "docker", "container":
		if sb := pickContainer(sel); sb != nil {
			return sb
		}
		return noSandbox{}
	case "bubblewrap", "bwrap":
		if p, err := sel.Look("bwrap"); err == nil {
			return bwrapSandbox{path: p}
		}
		nfo.Log("[sandbox] GOHORT_SANDBOX_BACKEND=bubblewrap but bwrap is not on PATH: falling back to unconfined")
		return noSandbox{}
	case "", "auto":
		// The historical behaviour, unchanged.
	default:
		// Not silently ignored: a typo in the variable that decides how
		// commands are confined must not read as "use the default and say
		// nothing". Same rule bypassPolicy applies to its own typos, except
		// that here the safe answer is the platform default rather than a
		// refusal — an unrecognized name is not a request for less
		// confinement, it is a request nobody can act on.
		nfo.Log("[sandbox] WARNING: GOHORT_SANDBOX_BACKEND=%q is not a known backend "+
			"(auto, bubblewrap, podman, docker, container, none): using the platform default",
			sel.Pick)
	}
	switch sel.GOOS {
	case "linux":
		if p, err := sel.Look("bwrap"); err == nil {
			nfo.Debug("[sandbox] bubblewrap at %s: shell tools are OS-sandboxed", p)
			return bwrapSandbox{path: p}
		}
		nfo.Debug("[sandbox] bwrap not found on PATH: shell tools will run unconfined")
	case "darwin":
		// Deliberately NOT falling through to a bwrap lookup: it can never
		// succeed on darwin, and pretending to try is what produced the
		// misleading "not installed" reading this file is about.
		//
		// Probed rather than merely located. sandbox-exec has been deprecated
		// for a decade and its profile language is undocumented, so the binary
		// being present is not evidence it accepts what we generate — and
		// assuming it does would break every shell tool on the Mac at once.
		if p, err := sel.Look(seatbeltBinary); err == nil {
			if sel.Seatbelt(p) {
				nfo.Debug("[sandbox] seatbelt at %s: shell tools are OS-sandboxed", p)
				return seatbeltSandbox{path: p}
			}
		}
		nfo.Debug("[sandbox] no usable sandbox backend on macOS: shell tools will run unconfined")
	default:
		nfo.Debug("[sandbox] no sandbox backend for %s: shell tools will run unconfined", sel.GOOS)
	}
	return noSandbox{}
}

// pickContainer locates and probes a container runtime, or returns nil having
// said why.
//
// nil rather than noSandbox{} so the caller decides what "no container" means;
// today that is unconfined, and with the default fail-closed policy unconfined
// means every shell tool is refused. That is the right outcome for an operator
// who asked for containers and cannot have them — louder than a silent
// downgrade to bwrap, which would look like it worked.
func pickContainer(sel sandboxSelection) sandboxBackend {
	want := containerRuntimes
	if sel.Pick == "podman" || sel.Pick == "docker" {
		want = []string{sel.Pick}
	}
	var tried []string
	for _, kind := range want {
		p, err := sel.Look(kind)
		if err != nil {
			tried = append(tried, kind+" (not on PATH)")
			continue
		}
		c := containerSandbox{path: p, kind: kind, image: sel.Image}
		if !sel.Container(c) {
			// containerUsable has already logged what failed and how it
			// looked; repeating it here would say the same thing twice with
			// less detail.
			tried = append(tried, kind+" (unusable)")
			continue
		}
		return c
	}
	nfo.Log("[sandbox] GOHORT_SANDBOX_BACKEND=%s but no container runtime is usable [%s]: "+
		"falling back to unconfined, which under the default policy means shell tools are REFUSED",
		sel.Pick, strings.Join(tried, ", "))
	return nil
}

// SandboxStatus describes this host's confinement, for the admin panel.
//
// Exported because a log line at first use is not a surface anyone checks. The
// state that matters — every shell command on this machine runs unconfined —
// was previously discoverable only by reading a warning that may have scrolled
// past days ago, on a platform where the advice it gave was impossible to
// follow.
type SandboxStatus struct {
	Backend  string `json:"backend"`  // "bubblewrap" | "seatbelt" | "podman" | "docker" | "none"
	Confined bool   `json:"confined"` // false means this host has no OS confinement
	Required bool   `json:"required"` // confinement is mandatory for an unprivileged caller
	// Bypass is the deployment's tri-state: "off" (default, nothing runs
	// unconfined), "admin" (an admin's own runs may), "on" (anything may).
	Bypass string `json:"bypass"`
	// Refusing reports the state an operator most needs named: this host
	// cannot confine AND will not run shell tools unconfined, so every shell
	// tool on it is currently refused. Distinct from !Confined, which since
	// the default flipped no longer tells you whether anything still runs.
	Refusing bool `json:"refusing"`
	// ScopesReads reports whether this backend can confine READS to a named
	// set of paths.
	//
	// Reported because "confined: true" reads as a complete answer and is not
	// one. Seatbelt confines writes and network and allows reads
	// filesystem-wide, so a panel showing only Confined said the same thing
	// about a host where a path-scoped promise holds and one where it cannot
	// — and the difference was discoverable only by having a run refused.
	ScopesReads bool   `json:"scopes_reads"`
	Advice      string `json:"advice"` // what to do about it, or "" when confined
	// Exposure is what an unconfined command can reach, named concretely,
	// while this host cannot confine and the bypass lets something run
	// anyway; "" otherwise. "Full permissions" is a phrase a reader nods at;
	// the home folder, the SSH keys and the cloud credentials are not.
	Exposure string `json:"exposure,omitempty"`
	// Limits is what a confined command may CONSUME, which is a separate
	// question from what it may reach and was unanswerable until limits.go.
	// Reported alongside the backend because "confined: true" reads as a
	// complete answer and is not one: a command inside a perfect mount
	// namespace can still fill the disk.
	Limits Limits `json:"limits"`
	// LimitSummary renders Limits for a panel row, e.g.
	// "file 8192MB, fds 512, cpu unlimited, mem unlimited, procs unlimited".
	LimitSummary string `json:"limit_summary"`
}

// GetSandboxStatus reports what is confining shell execution on this host.
//
// Reported for a caller with no admin stamp — the strictest reading, and the
// one that describes what an AGENT faces. An admin panel that answered for the
// admin reading it would say "tools run fine" about the exact configuration in
// which every agent on the box is being refused.
func GetSandboxStatus() SandboxStatus {
	sb := activeSandbox()
	policy := bypassPolicy()
	st := SandboxStatus{
		Backend:  sb.name(),
		Confined: sb.confines(),
		Bypass:   policy.String(),
		Required: sandboxRequired(context.Background()),
	}
	st.Refusing = !st.Confined && st.Required
	st.ScopesReads = sb.scopesReads()
	st.Limits = resourceLimits()
	st.LimitSummary = st.Limits.Summary()
	if !st.Confined {
		st.Advice = unsandboxedAdvice()
		if policy != BypassOff {
			st.Exposure = unsandboxedExposure()
		}
		if policy == BypassOn {
			st.Advice = preferAdminBypass + " " + st.Advice
		}
	}
	return st
}

// preferAdminBypass is the step down from "on" an operator who cannot
// confine can still take.
const preferAdminBypass = "GOHORT_ALLOW_UNSANDBOXED=on lets every agent's commands run unconfined. " +
	"Set it to admin instead: an administrator's own runs still go, and every other run is refused."

// unsandboxedExposure names what a command run unconfined can read and
// change: everything this account can, starting with what an attacker
// would go for first.
func unsandboxedExposure() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "Commands run unconfined with this account's full permissions: every file it can read or change."
	}
	var named []string
	for _, rel := range []string{".ssh", ".aws/credentials", ".config/gcloud", ".kube/config", ".docker/config.json", ".netrc", ".gitconfig"} {
		if _, err := os.Lstat(filepath.Join(home, rel)); err == nil {
			named = append(named, filepath.Join(home, rel))
		}
	}
	msg := "Commands run unconfined as this account: they can read, change and send out every file it can, its home folder " + home
	if len(named) > 0 {
		msg += " included, among them " + strings.Join(named, ", ")
	}
	return msg + ", and gohort's own data folder and keys."
}

// WarnIfUnconfined logs, at start-up, that this host cannot confine and the
// bypass lets commands run anyway, naming what they reach. Every start, not
// only the first shell call: a warning issued once, days into a run, has
// scrolled away by the time anyone reads the log.
func WarnIfUnconfined() {
	st := GetSandboxStatus()
	if st.Confined || st.Exposure == "" {
		return
	}
	nfo.Log("[sandbox] WARNING: no OS sandbox on this host (%s), and GOHORT_ALLOW_UNSANDBOXED=%s lets %s run unconfined. %s %s",
		runtime.GOOS, st.Bypass, map[string]string{"admin": "an administrator's own commands", "on": "every agent's commands"}[st.Bypass],
		st.Exposure, st.Advice)
}

// unsandboxedAdvice is the platform-appropriate next step for an operator whose
// host has no sandbox. Never "install bubblewrap" on a platform that cannot
// install bubblewrap.
func unsandboxedAdvice() string { return unsandboxedAdviceFor(runtime.GOOS) }

// unsandboxedAdviceFor takes the platform as an argument so every branch is
// reachable from a test.
//
// The darwin branch is the reason this whole file exists and it runs on a
// machine the Linux test suite never touches. Gating it behind runtime.GOOS
// alone would leave the one message that matters most verified by nothing but a
// cross-compile — which proves it parses, not that it says anything useful.
func unsandboxedAdviceFor(goos string) string {
	const optOut = " Or set GOHORT_ALLOW_UNSANDBOXED=admin to accept that an administrator's own shell tools run at this account's full privilege" +
		" (=on extends that to every agent's, which is rarely what you want)."
	// Named on every platform because it is the one remedy that does not depend
	// on which one you are reading this from.
	const container = " A container runtime also works: install podman (rootless) and set GOHORT_SANDBOX_BACKEND=podman."
	switch goos {
	case "linux":
		return "Install bubblewrap (apt install bubblewrap / dnf install bubblewrap)." + container + optOut
	case "darwin":
		return "macOS confinement uses sandbox-exec (Seatbelt), and this host either lacks it or it refused the probe profile: " +
			"check the log for the refusal. Nothing can be installed to fix that; sandbox-exec ships with macOS or not at all." +
			container + optOut
	default:
		return "gohort has no sandbox backend for " + goos + "." + optOut
	}
}

// sandboxUnavailableErr is the fail-closed refusal, phrased for this platform.
//
// A function rather than the constant it replaced: the old text told every
// operator to install bubblewrap, which on macOS is an instruction to do
// something impossible in order to fix something that was never going to work.
func sandboxUnavailableErr() error {
	return Error("this host has no OS sandbox, and gohort refuses to run shell tools unconfined by default: the tool did not run. " +
		unsandboxedAdvice())
}

var sandboxWarnOnce sync.Once
var sandboxRefuseOnce sync.Once

// warnRefusing logs the fail-closed refusal once per process.
//
// The refusal already reaches the LLM as a tool error, which is exactly the
// wrong and only audience: the model paraphrases it into the conversation and
// the operator — the one person who can fix it — never sees the sentence that
// names the cause. An upgraded host with no bwrap goes from "everything works"
// to "every shell tool fails" on one restart, and this is the log line that
// explains why.
func warnRefusing(what string) {
	sandboxRefuseOnce.Do(func() {
		nfo.Log("[sandbox] REFUSING: no OS sandbox on this host (%s), %s are refused rather than run unconfined. %s",
			runtime.GOOS, what, unsandboxedAdvice())
	})
}

// warnUnsandboxed logs the degraded state once per process, naming what is
// running unconfined.
//
// Reaching this now means somebody ASKED for it — confinement is required by
// default, so the only way here is an explicit opt-out. The line says so,
// because "no sandbox on this host" reads as an accident and this one isn't.
func warnUnsandboxed(what string) {
	sandboxWarnOnce.Do(func() {
		nfo.Log("[sandbox] WARNING: no OS sandbox on this host (%s) and unsandboxed execution was explicitly permitted "+
			"(GOHORT_ALLOW_UNSANDBOXED): %s run with this account's full permissions. %s %s",
			runtime.GOOS, what, unsandboxedExposure(), unsandboxedAdvice())
	})
}
