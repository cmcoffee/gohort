package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The profile is the ENTIRE security boundary on macOS, it is written in a
// language with no public specification, and it executes on a machine this
// suite never runs on. Generation is therefore a pure function, and these tests
// are the only place its rules get checked before they are law on somebody's
// laptop.

// TestAPathCannotEscapeTheProfile — the injection point.
//
// A profile is passed to sandbox-exec as ONE argv string. A workspace path
// holding a quote would terminate the string and let the remainder parse as
// policy, so a directory named `"))(allow default)(deny nothing` would switch
// the sandbox off from inside the thing it is meant to confine. Paths are
// gohort-generated today; this has to keep holding when they stop being.
func TestAPathCannotEscapeTheProfile(t *testing.T) {
	evil := `/ws/"))(allow default)(deny nothing`
	profile := seatbeltProfile(seatbeltSpec{Workspace: evil})

	// Checked against the profile with every quoted STRING removed. The crafted
	// text does appear verbatim — inside a string literal, where it is inert —
	// so searching the raw profile would flag correct escaping as a breakout.
	// What must not exist is a rule outside any string.
	if code := stripSBStrings(profile); strings.Contains(code, "(allow default)") {
		t.Fatalf("a crafted path turned the sandbox off; profile outside string literals:\n%s", code)
	}
	// The quote must arrive escaped, not dropped — dropping it would silently
	// grant a DIFFERENT directory than the one asked for.
	if !strings.Contains(profile, `\"`) {
		t.Errorf("the embedded quote was not escaped:\n%s", profile)
	}
	// Every rule must still be one line: a newline in a path would split a rule
	// and leave a fragment parsing as its own.
	for _, in := range []string{"/ws/a\nb", "/ws/a\rb"} {
		got := sbString(in)
		if strings.ContainsAny(got, "\n\r") {
			t.Errorf("sbString(%q) emitted a raw newline: %q", in, got)
		}
	}
	// Backslashes escape too, or a trailing one would escape the closing quote.
	if got := sbString(`/ws/back\`); got != `"/ws/back\\"` {
		t.Errorf("sbString did not escape a trailing backslash: %s", got)
	}
}

// TestTheProfileDeniesByDefault — an allowlist that forgot to deny is not an
// allowlist. Cheap to check, catastrophic to omit.
func TestTheProfileDeniesByDefault(t *testing.T) {
	p := seatbeltProfile(seatbeltSpec{Workspace: "/ws"})
	if !strings.HasPrefix(p, "(version 1)\n(deny default)\n") {
		t.Fatalf("the profile does not open by denying everything:\n%s", p)
	}
}

// TestOnlyTheWorkspaceIsWritable — the property the whole sandbox exists for.
// A command may write its working directory and scratch space, and nothing
// else; the user's home, their keys and the gohort install stay read-only at
// best.
func TestOnlyTheWorkspaceIsWritable(t *testing.T) {
	p := seatbeltProfile(seatbeltSpec{Workspace: "/ws/agent-1"})
	writeBlock := sectionAfter(t, p, "(allow file-read* file-write*")

	if !strings.Contains(writeBlock, `"/ws/agent-1"`) {
		t.Errorf("the workspace is not writable:\n%s", writeBlock)
	}
	for _, forbidden := range []string{`"/usr"`, `"/System"`, `"/Library"`, `"/etc"`, `"/opt/homebrew"`} {
		if strings.Contains(writeBlock, forbidden) {
			t.Errorf("%s appears in the WRITABLE set:\n%s", forbidden, writeBlock)
		}
	}
	// And a home directory is never granted, by either rule.
	if strings.Contains(p, `"/Users"`) {
		t.Errorf("the profile grants access under /Users:\n%s", p)
	}
}

// TestReadsAreBroadBecauseScopedReadsDoNotLoad — the measured constraint.
//
// This began as an allow-list and had to be inverted: macOS aborts a profile
// that scopes file-read* by subpath, because a dynamically-linked binary
// reaches paths no list here can anticipate. Verified on the target machine —
// "(deny default)" plus an unrestricted "(allow file-read*)" runs, and the same
// profile with "(allow file-read* (subpath \"/usr\") (subpath \"/System\"))"
// aborts on load, with or without file-read-metadata.
//
// Pinned because the allow-list is the more obvious design and someone
// (including me, later) will try to reinstate it.
func TestReadsAreBroadBecauseScopedReadsDoNotLoad(t *testing.T) {
	p := seatbeltProfile(seatbeltSpec{Workspace: "/ws"})
	if !strings.Contains(p, "(allow file-read*)\n") {
		t.Error("reads are not allowed broadly — a subpath-scoped read rule aborts the profile " +
			"on load and takes every shell tool with it")
	}
	if strings.Contains(p, "(allow file-read*\n") {
		t.Error("the read rule carries a filter list again — that shape does not load on macOS")
	}
}

// TestTheSecretsAreDeniedAfterTheBroadAllow — the deny-list is the entire
// protection now, and SBPL applies the LAST matching rule. Inverted, these
// would be silently overruled and the profile would look right while protecting
// nothing.
func TestTheSecretsAreDeniedAfterTheBroadAllow(t *testing.T) {
	p := seatbeltProfile(seatbeltSpec{Workspace: "/ws"})
	allowAt := strings.Index(p, "(allow file-read*)")
	if allowAt < 0 {
		t.Fatal("no broad read allow")
	}
	denyAt := strings.Index(p, "(deny file-read*")
	if denyAt < 0 {
		t.Skip("no home directory resolved in this environment, so no deny rules were rendered")
	}
	if denyAt < allowAt {
		t.Error("the denials come BEFORE the blanket allow, so the allow wins and they protect nothing")
	}
	// The one that matters most must be there when a home resolves.
	if !strings.Contains(p, "/.ssh") {
		t.Errorf("private keys are not denied:\n%s", p)
	}
}

// TestNetworkFollowsTheCaller — the privacy-mode guarantee. A blocked
// connector means outbound must not be granted, or a private turn's data
// leaves the machine from inside the sandbox meant to prevent exactly that.
func TestNetworkFollowsTheCaller(t *testing.T) {
	if on := seatbeltProfile(seatbeltSpec{Workspace: "/ws", AllowNetwork: true}); !strings.Contains(on, "(allow network*)") {
		t.Error("an allowed connector did not grant network")
	}
	off := seatbeltProfile(seatbeltSpec{Workspace: "/ws", AllowNetwork: false})
	if strings.Contains(off, "(allow network*)") {
		t.Errorf("a blocked connector still granted network:\n%s", off)
	}
}

// TestTheHookStaysReachableWithNetworkDenied — the hook is HOW a sandboxed
// script performs the calls it may not make itself, under capability checks on
// the host side. A unix socket connect is network-outbound in SBPL, so denying
// outbound wholesale would sever it and every `from gohort import fetch` would
// fail on a run that is supposed to support it.
func TestTheHookStaysReachableWithNetworkDenied(t *testing.T) {
	sock := "/var/run/gohort/h1.sock"
	p := seatbeltProfile(seatbeltSpec{Workspace: "/ws", AllowNetwork: false, HookSocket: sock})

	// A prefix, not the whole rule: where the path runs through a link (/var/run
	// is one on some hosts) the rule names its resolved form too.
	if !strings.Contains(p, `(allow network-outbound (literal "`+sock+`")`) {
		t.Errorf("the hook socket is not connectable with network denied:\n%s", p)
	}
	if !strings.Contains(p, `(allow file-read* file-write* (literal "`+sock+`")`) {
		t.Errorf("the hook socket file is not accessible:\n%s", p)
	}
	// Named as a literal, never a subpath — a subpath rule on its directory
	// would expose every OTHER agent's socket in the same directory.
	if strings.Contains(p, `(subpath "/var/run/gohort")`) {
		t.Errorf("the hook's DIRECTORY was granted, exposing other agents' sockets:\n%s", p)
	}
}

// A run allowed the network could connect to any socket it can name, and every
// run's hook socket is in one folder: the folder is taken back after the
// blanket allow, and this run's own socket given back after that (the last
// matching rule applies, so the order is the rule). Without a hook of its own a
// networked run gets the deny and nothing back.
func TestANetworkedRunReachesNoOtherRunsHookSocket(t *testing.T) {
	dir := filepath.Join(os.TempDir(), HookSocketDirName)
	sock := filepath.Join(dir, "own.sock")
	p := seatbeltProfile(seatbeltSpec{Workspace: "/ws", AllowNetwork: true, HookSocket: sock})
	allow := strings.Index(p, "(allow network*)")
	deny := strings.Index(p, `(deny network-outbound (subpath "`+dir+`")`)
	own := strings.LastIndex(p, `(allow network-outbound (literal "`+sock+`")`)
	if allow < 0 || deny < 0 || own < 0 {
		t.Fatalf("the network rules are missing (allow %d, deny %d, own %d):\n%s", allow, deny, own, p)
	}
	if !(allow < deny && deny < own) {
		t.Errorf("order: allow %d, folder denied %d, own socket given back %d:\n%s", allow, deny, own, p)
	}
	none := seatbeltProfile(seatbeltSpec{Workspace: "/ws", AllowNetwork: true})
	if !strings.Contains(none, `(deny network-outbound (subpath "`+dir+`")`) || strings.Contains(none, `(allow network-outbound (literal`) {
		t.Errorf("a networked run without a hook:\n%s", none)
	}
}

// TestDataShapesGetNoWorkspaceAndNoNetwork — pipe and script runs are pure
// transformation. bwrapPipeArgv and bwrapScriptArgv both pass --unshare-net
// unconditionally and bind no workspace; the macOS backend has to match, or the
// same tool is meaningfully less confined depending on which machine ran it.
func TestDataShapesGetNoWorkspaceAndNoNetwork(t *testing.T) {
	sb := seatbeltSandbox{path: "/usr/bin/sandbox-exec"}
	ctx := context.Background()

	for _, kind := range []sandboxRunKind{sandboxPipeRun, sandboxScriptRun} {
		c := sb.build(ctx, sandboxRun{
			Kind: kind, Command: "cat", Interpreter: "python3",
			WorkspaceDir: "/ws/secret", AllowNetwork: true,
			Env: map[string]string{"GOHORT_HOOK_PATH": "/var/run/h.sock"},
		})
		profile := profileArg(t, c.Args)
		if strings.Contains(profile, "/ws/secret") {
			t.Errorf("kind %v was given a writable workspace:\n%s", kind, profile)
		}
		if strings.Contains(profile, "(allow network*)") {
			t.Errorf("kind %v was granted network despite being a data transform", kind)
		}
		if strings.Contains(profile, "/var/run/h.sock") {
			t.Errorf("kind %v was given the hook socket", kind)
		}
		if c.Dir != "/tmp" {
			t.Errorf("kind %v runs in %q, want /tmp", kind, c.Dir)
		}
	}
}

// TestTheShellShapeCarriesItsWorkspace — and runs in it.
func TestTheShellShapeCarriesItsWorkspace(t *testing.T) {
	sb := seatbeltSandbox{path: "/usr/bin/sandbox-exec"}
	c := sb.build(context.Background(), sandboxRun{
		Kind: sandboxShellRun, Command: "ls", WorkspaceDir: "/ws/agent-9", AllowNetwork: true,
	})
	if c.Dir != "/ws/agent-9" {
		t.Errorf("cwd = %q, want the workspace", c.Dir)
	}
	profile := profileArg(t, c.Args)
	if !strings.Contains(profile, `"/ws/agent-9"`) {
		t.Error("the workspace is missing from the profile")
	}
	// The command must be the last argv element, after the profile (behind
	// the git setting a closed home adds).
	if !strings.HasSuffix(c.Args[len(c.Args)-1], "ls") || c.Args[len(c.Args)-3] != "/bin/sh" {
		t.Errorf("argv does not end with the command: %v", c.Args)
	}
}

// TestSeatbeltDoesNotClaimToRemapPaths — the property every path helper keys
// on. Claiming true here would point PYTHONPATH and the shim bin dir at
// bubblewrap's mount points, which exist nowhere on macOS, and every hook-using
// script would die on its first line with ModuleNotFoundError.
func TestSeatbeltDoesNotClaimToRemapPaths(t *testing.T) {
	sb := seatbeltSandbox{}
	if sb.remapsPaths() {
		t.Error("seatbelt claims to remap paths")
	}
	if !sb.confines() {
		t.Error("seatbelt does not claim to confine")
	}
	// And the helpers must then hand back HOST paths, not mount points.
	if got := sandboxPythonPath(sb.remapsPaths(), ""); strings.Contains(got, GohortLibMountPath) {
		t.Errorf("PYTHONPATH points at a bubblewrap mount that does not exist on macOS: %q", got)
	}
}

// TestAFailedProbeDemotesRatherThanBreaks — sandbox-exec has been deprecated
// for a decade and its profile language is undocumented, so the binary being
// present is not evidence it accepts what we generate. Assuming it does would
// break every shell tool on the Mac at once, from a sandbox nobody knew had
// been switched on.
func TestAFailedProbeDemotesRatherThanBreaks(t *testing.T) {
	refuses := func(string) error { return errors.New("profile: unknown operation") }
	accepts := func(string) error { return nil }

	if seatbeltProbe("/usr/bin/sandbox-exec", refuses) {
		t.Error("a refused probe still reported the backend usable")
	}
	if !seatbeltProbe("/usr/bin/sandbox-exec", accepts) {
		t.Error("an accepted probe reported the backend unusable")
	}
	if seatbeltProbe("", accepts) {
		t.Error("an absent binary reported usable")
	}

	// And selection honors it: probe fails → unconfined, probe passes →
	// seatbelt. Checked from Linux, where it would otherwise never run.
	found := func(string) (string, error) { return "/usr/bin/sandbox-exec", nil }
	if sb := detectSandboxFor(sandboxSelection{GOOS: "darwin", Look: found, Seatbelt: func(string) bool { return false }, Container: func(containerSandbox) bool { return false }}); sb.confines() {
		t.Error("a failed probe still produced a confining backend")
	}
	sb := detectSandboxFor(sandboxSelection{GOOS: "darwin", Look: found, Seatbelt: func(string) bool { return true }, Container: func(containerSandbox) bool { return false }})
	if sb.name() != "seatbelt" || !sb.confines() {
		t.Errorf("a passing probe produced %q (confines=%v)", sb.name(), sb.confines())
	}
}

// TestTheProbeProfileIsTheRealShape — probing with a permissive throwaway would
// prove nothing about the profiles actually used. It is generated by the same
// function, so a syntax error in the real shape is what the probe catches.
func TestTheProbeProfileIsTheRealShape(t *testing.T) {
	var seen string
	seatbeltProbe("/usr/bin/sandbox-exec", func(p string) error { seen = p; return nil })
	if !strings.HasPrefix(seen, "(version 1)\n(deny default)\n") {
		t.Errorf("the probe used something other than a real generated profile:\n%s", seen)
	}
	if strings.Contains(seen, "(allow default)") {
		t.Error("the probe used a permissive profile, so it proves nothing")
	}
}

// --- helpers ---

// stripSBStrings removes every quoted string from an SBPL profile, honoring
// backslash escapes, leaving only the policy structure. What remains is what
// sandbox-exec will act on; anything a path smuggled in has been erased with
// the string that contained it.
func stripSBStrings(profile string) string {
	var out strings.Builder
	inStr := false
	for i := 0; i < len(profile); i++ {
		c := profile[i]
		if inStr {
			if c == '\\' && i+1 < len(profile) {
				i++ // skip the escaped character, quote included
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			continue
		}
		out.WriteByte(c)
	}
	return out.String()
}

// profileArg returns the argument following -p.
func profileArg(t *testing.T, argv []string) string {
	t.Helper()
	for i, a := range argv {
		if a == "-p" && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	t.Fatalf("no -p profile in argv: %v", argv)
	return ""
}

// sectionAfter returns the text from a rule's opening line to its closing
// paren, so a test can assert about one rule rather than the whole profile.
func sectionAfter(t *testing.T, profile, opener string) string {
	t.Helper()
	i := strings.Index(profile, opener)
	if i < 0 {
		t.Fatalf("profile has no %q rule:\n%s", opener, profile)
	}
	rest := profile[i:]
	if j := strings.Index(rest, "\n)\n"); j >= 0 {
		return rest[:j]
	}
	return rest
}

// TestDeviceNodesAreLiteralsNotSubpaths — the profile read correctly and
// aborted on load with nothing to say.
//
// subpath means "this directory and everything under it". /dev/null is a
// character device with nothing under it, so listing it there asked for a
// subtree of a device node — a filter the compiler has no meaning for. A
// profile language with no public specification and no useful error on refusal
// makes this exactly the kind of mistake that costs an evening, so it is pinned.
func TestDeviceNodesAreLiteralsNotSubpaths(t *testing.T) {
	p := seatbeltProfile(seatbeltSpec{Workspace: "/ws"})
	for _, dev := range seatbeltWriteFiles {
		if strings.Contains(p, `(subpath "`+dev+`")`) {
			t.Errorf("%s is rendered as a subpath — it is a device node, not a directory", dev)
		}
		if !strings.Contains(p, `(literal "`+dev+`")`) {
			t.Errorf("%s is not writable at all: a command that cannot open it fails in ways "+
				"that look nothing like a sandbox problem", dev)
		}
	}
	// And the directory list must contain no device nodes, which is where the
	// mistake was made in the first place.
	for _, d := range seatbeltWritePaths {
		if strings.HasPrefix(d, "/dev/") {
			t.Errorf("device node %q is in the DIRECTORY write list", d)
		}
	}
}

// TestWritableDirectoriesAreDirectories — the general form of the rule above.
func TestWritableDirectoriesAreDirectories(t *testing.T) {
	for _, d := range seatbeltWritePaths {
		if strings.Count(d, "/") > 3 && strings.Contains(d, ".") {
			t.Errorf("%q looks like a file rather than a directory — subpath filters need a directory", d)
		}
	}
}

// TestDeniedFilesAreLiteralsToo — the same mistake as /dev/null, in the
// direction where nobody notices. A subpath filter naming a regular file is
// malformed; on a DENY that means a protection which was never expressible,
// and the profile reads as though it were there.
func TestDeniedFilesAreLiteralsToo(t *testing.T) {
	p := seatbeltProfile(seatbeltSpec{Workspace: "/ws"})
	if !strings.Contains(p, "(deny file-read*") {
		t.Skip("no home resolved in this environment")
	}
	for _, line := range strings.Split(p, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "(deny file-read*") {
			continue
		}
		for _, f := range seatbeltDeniedReadFiles {
			if strings.Contains(line, "/"+f) && strings.Contains(line, "(subpath") {
				t.Errorf("%s is a file but is denied as a subpath: %s", f, strings.TrimSpace(line))
			}
		}
	}
	// Every named file must actually appear, or the denial is a comment.
	for _, f := range seatbeltDeniedReadFiles {
		if !strings.Contains(p, "/"+f) {
			t.Errorf("%s is not denied at all", f)
		}
	}
}

// gohort's helper package lives beside the workspaces, inside the data
// directory the deny rules take back, so on macOS every "from gohort import
// ..." failed with ModuleNotFoundError (Python skips a path it cannot read).
// The helper, and any folder the run was handed to read, are given back AFTER
// the denies, where the last match wins.
func TestTheHelperAndGivenFoldersAreReadableDespiteTheDataDeny(t *testing.T) {
	prevWS, prevLib := WorkspacesDir, GohortLibDir
	t.Cleanup(func() { WorkspacesDir, GohortLibDir = prevWS, prevLib })
	WorkspacesDir = func() string { return "/data/gohort/workspaces" }
	GohortLibDir = func() string { return "/data/gohort/_gohort_lib" }

	cmd := seatbeltSandbox{path: "/usr/bin/sandbox-exec"}.build(context.Background(), sandboxRun{
		Kind: sandboxShellRun, Command: "true", WorkspaceDir: "/data/gohort/workspaces/u1",
		ReadOnly: []string{"/data/gohort/stores/intake"},
	})
	p := cmd.Args[2]
	deny := strings.Index(p, `(deny file-read* (subpath "/data/gohort"))`)
	lib := strings.Index(p, `(subpath "/data/gohort/_gohort_lib")`)
	store := strings.Index(p, `(subpath "/data/gohort/stores/intake")`)
	if deny < 0 {
		t.Fatalf("the data directory is no longer denied:\n%s", p)
	}
	if lib < deny || store < deny {
		t.Errorf("the helper (%d) and the given folder (%d) must be allowed after the deny (%d):\n%s", lib, store, deny, p)
	}
	// Given back for READING only: the store stays unwritable.
	if w := strings.Index(p, "(allow file-read* file-write*"); w >= 0 && strings.Contains(p[w:], "stores/intake") {
		t.Errorf("a read-only folder became writable:\n%s", p)
	}
}

// macOS matches rules against the resolved path, and its temp dir (where the
// hook's socket lives) is under /var, a link to /private/var. A rule naming
// only the path as given never matched, and every hook call from a script was
// refused with "Operation not permitted". Each path is written both ways.
func TestAPathThroughALinkIsNamedAsItResolves(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "tmp")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("cannot make a symlink here:", err)
	}
	realResolved, _ := filepath.EvalSymlinks(real)
	sock := filepath.Join(link, "gohort-hook", "h1.sock")
	p := seatbeltProfile(seatbeltSpec{Workspace: filepath.Join(link, "ws"), HookSocket: sock})
	want := filepath.Join(realResolved, "gohort-hook", "h1.sock")
	if !strings.Contains(p, `(allow network-outbound (literal "`+sock+`") (literal "`+want+`"))`) {
		t.Errorf("the socket is not named as it resolves:\n%s", p)
	}
	if !strings.Contains(p, `(subpath "`+filepath.Join(realResolved, "ws")+`")`) {
		t.Errorf("the workspace is not named as it resolves:\n%s", p)
	}
}

// A closed run on macOS may bind and connect to its relay's one port and no
// other: there is no private loopback there, and localhost wholesale would
// hand the command every service on the machine. An open run needs no rule,
// and a port that is not a number is never written into the profile.
func TestSeatbeltOpensTheRelayPortAlone(t *testing.T) {
	p := seatbeltProfile(seatbeltSpec{Workspace: "/w", HookSocket: "/h.sock", RelayPort: "41234"})
	for _, want := range []string{
		`(allow network-bind (local ip "localhost:41234"))`,
		`(allow network-inbound (local ip "localhost:41234"))`,
		`(allow network-outbound (remote ip "localhost:41234"))`,
	} {
		if !strings.Contains(p, want) {
			t.Errorf("profile is missing %s:\n%s", want, p)
		}
	}
	if strings.Contains(p, "localhost:*") || strings.Contains(p, "(allow network*)") {
		t.Errorf("a closed run must not get localhost or the network wholesale:\n%s", p)
	}
	if p := seatbeltProfile(seatbeltSpec{Workspace: "/w", HookSocket: "/h.sock", RelayPort: `1") (allow network*`}); strings.Contains(p, "allow network*") {
		t.Errorf("a port that is not a number reached the profile:\n%s", p)
	}
	if p := seatbeltProfile(seatbeltSpec{Workspace: "/w", RelayPort: "41234"}); strings.Contains(p, "41234") {
		t.Errorf("no hook, no relay:\n%s", p)
	}
}

// Anvil unpacks an uploaded bundle with git in the sandbox, and the bundle
// waits in the data directory, beside the checkouts. Reads are open on macOS
// except there, so git was refused the file it was handed: "error opening
// 'the bundle': Operation not permitted". A path the run must open is given
// back after the deny, a file as itself and a folder as a subtree.
func TestAPathTheRunMustOpenIsReadableDespiteTheDataDeny(t *testing.T) {
	prevWS := WorkspacesDir
	t.Cleanup(func() { WorkspacesDir = prevWS })
	data := t.TempDir()
	WorkspacesDir = func() string { return filepath.Join(data, "workspaces") }
	uploads := filepath.Join(data, "workspaces", "u1", ".anvil", ".uploads")
	if err := os.MkdirAll(uploads, 0o755); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(uploads, "incoming.bundle")
	if err := os.WriteFile(bundle, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := seatbeltSandbox{path: "/usr/bin/sandbox-exec"}.build(context.Background(), sandboxRun{
		Kind: sandboxShellRun, Command: "true", WorkspaceDir: filepath.Join(data, "workspaces", "u1", ".anvil", "p1"),
		Reach: []string{bundle, uploads},
	})
	p := cmd.Args[2]
	// Open at the end: a path with a second spelling (macOS's /var is
	// /private/var) is denied under both, in one rule.
	deny := strings.Index(p, `(deny file-read* (subpath "`+data+`")`)
	file := strings.Index(p, `(literal "`+bundle+`")`)
	dir := strings.Index(p, `(subpath "`+uploads+`")`)
	if deny < 0 {
		t.Fatalf("the data directory is no longer denied:\n%s", p)
	}
	if file < deny || dir < deny {
		t.Errorf("the file (%d) and the folder (%d) must be allowed after the deny (%d):\n%s", file, dir, deny, p)
	}
	if strings.Contains(p, `(subpath "`+bundle+`")`) {
		t.Errorf("a file was named as a subtree:\n%s", p)
	}
	if w := strings.Index(p, "(allow file-read* file-write*"); w >= 0 && strings.Contains(p[w:], ".uploads") {
		t.Errorf("a path to open became writable:\n%s", p)
	}
}

// On macOS a command read the whole disk but the named secrets, so an
// assistant's find / -name esb.tgz walked a whole home. People's own storage
// is denied as a whole now, and given back after it are the toolchains on
// PATH that live there (by install folder), the project and the folders the
// run is handed. A toolchain is never a whole home and never holds a secret,
// and the secrets are denied again after the toolchains, so ~/bin on PATH
// does not give back ~/.ssh. Off, the profile is as it was.
func TestAMacCommandStaysOutOfHomeFoldersButKeepsItsToolchains(t *testing.T) {
	t.Setenv("HOME", "/Users/u1")
	roots := seatbeltToolchainRoots(strings.Join([]string{
		"/Users/u1/sdk/go/bin", "/Users/u1/.pyenv/shims", "/Users/u1/bin", "/usr/bin",
		"/Users/u1/.cargo/bin", "/Users/u1/.ssh/bin", "/Users/u1", "/Volumes/ext/bin",
	}, ":"), "/Users/u1/.pyenv/versions/3.12.1/bin/python3")
	got := strings.Join(roots, " ")
	want := "/Users/u1/sdk/go /Users/u1/.pyenv /Users/u1/bin /Users/u1/.cargo /Volumes/ext/bin /Users/u1/.pyenv/versions/3.12.1"
	if got != want {
		t.Errorf("toolchain roots:\n got %s\nwant %s", got, want)
	}

	prevWS, prevSwitch := WorkspacesDir, SeatbeltPersonalReadsClosed
	t.Cleanup(func() { WorkspacesDir, SeatbeltPersonalReadsClosed = prevWS, prevSwitch })
	WorkspacesDir = func() string { return "/Users/u1/gohort/data/workspaces" }
	t.Setenv("PATH", "/Users/u1/bin:/usr/bin")
	cmd := seatbeltSandbox{path: "/usr/bin/sandbox-exec"}.build(context.Background(), sandboxRun{
		Kind: sandboxShellRun, Command: "true", WorkspaceDir: "/Users/u1/gohort/data/workspaces/u1",
	})
	p := cmd.Args[2]
	at := func(s string) int { return strings.Index(p, s) }
	users, vols := at(`(deny file-read* (subpath "/Users"))`), at(`(deny file-read* (subpath "/Volumes"))`)
	bin := at(`(subpath "/Users/u1/bin")`)
	ssh := strings.LastIndex(p, `(deny file-read* (subpath "/Users/u1/.ssh"))`)
	ws := strings.LastIndex(p, `(subpath "/Users/u1/gohort/data/workspaces/u1")`)
	if users < 0 || vols < 0 {
		t.Fatalf("people's storage is not denied:\n%s", p)
	}
	if bin < users || ssh < bin || ws < users {
		t.Errorf("order: /Users denied %d, ~/bin given back %d, ~/.ssh denied again %d, the workspace given back %d:\n%s", users, bin, ssh, ws, p)
	}
	if strings.Contains(p, `(subpath "/Users/u1")`) {
		t.Errorf("a whole home was given back:\n%s", p)
	}
	// git reads no global config it cannot open, unless the run names one.
	if sh := cmd.Args[len(cmd.Args)-1]; !strings.HasPrefix(sh, `GIT_CONFIG_GLOBAL="${GIT_CONFIG_GLOBAL:-/dev/null}"; export GIT_CONFIG_GLOBAL; true`) {
		t.Errorf("the command: %q", sh)
	}

	SeatbeltPersonalReadsClosed = func() bool { return false }
	cmd = seatbeltSandbox{path: "/usr/bin/sandbox-exec"}.build(context.Background(), sandboxRun{
		Kind: sandboxShellRun, Command: "true", WorkspaceDir: "/Users/u1/gohort/data/workspaces/u1",
	})
	if strings.Contains(cmd.Args[2], `(subpath "/Users"))`) {
		t.Error("switched off, people's storage is still denied")
	}
}
