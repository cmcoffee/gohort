package servitor

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A command that runs as root is given the system's password by servitor:
// with a sudo password, sudo -S reads it on standard input first and the
// command reads nothing from it; with only root's password, the command runs
// through su with its sudo words taken off. A command with no sudo, or a
// system with neither password, runs as written. Either password is masked
// in what comes back.
func TestACommandRunsAsRootWithTheSystemsPassword(t *testing.T) {
	sudo := elevation{sudo: "s3cret-sudo"}
	run, stdin, su := sudo.prepare("sudo -n systemctl status nginx | head -5")
	if !strings.HasPrefix(run, "sudo -S -p '' -v") || !strings.Contains(run, "</dev/null") || stdin != "s3cret-sudo\n" || su != "" {
		t.Errorf("with a sudo password: %q %q %q", run, stdin, su)
	}
	if strings.Contains(run, "s3cret") {
		t.Error("the password is on the command line")
	}
	root := elevation{root: "r00t-pw"}
	run, stdin, su = root.prepare("cat /etc/shadow && sudo -n ls /root")
	if su != "r00t-pw" || stdin != "" || strings.Contains(run, "sudo") || !strings.Contains(run, "ls /root") {
		t.Errorf("with only a root password: %q %q %q", run, stdin, su)
	}
	if run, stdin, su := sudo.prepare("uptime"); run != "uptime" || stdin != "" || su != "" {
		t.Errorf("a command with no sudo: %q %q %q", run, stdin, su)
	}
	if run, _, _ := (elevation{}).prepare("sudo -n ls"); run != "sudo -n ls" {
		t.Errorf("a system with neither password: %q", run)
	}
	both := elevation{sudo: "s3cret-sudo", root: "r00t-pw"}
	if got := string(both.mask([]byte("echoed s3cret-sudo and r00t-pw"))); strings.Contains(got, "s3cret") || strings.Contains(got, "r00t") {
		t.Errorf("not masked: %q", got)
	}
}

// The passwords are write-only: a read of the system says only whether each
// is saved, never what it is.
func TestTheSystemsPasswordsAreNeverReadBack(t *testing.T) {
	a := Appliance{SudoPassword: "s3cret-sudo", RootPassword: "r00t-pw", ClearSudoPassword: true}
	a.blankElevation()
	if a.SudoPassword != "" || a.RootPassword != "" || !a.HasSudoPassword || !a.HasRootPassword || a.ClearSudoPassword {
		t.Errorf("read back: %+v", a)
	}
}

// A run_pty run as root starts the command through sudo (or su, with only
// root's password) as the session's own command, never typed into a shell,
// with history off; the password is typed only at the prompt asked for,
// never when it does not come.
func TestARootTerminalTypesThePasswordOnlyAtItsPrompt(t *testing.T) {
	start, prompt, typed := (elevation{sudo: "s3cret-sudo", root: "r00t-pw"}).rootPTYCommand("bash")
	if !strings.HasPrefix(start, "sudo -S -p ") || !strings.Contains(start, "HISTFILE=/dev/null") || prompt != sudoPromptMarker || typed != "s3cret-sudo" {
		t.Errorf("with a sudo password: %q %q %q", start, prompt, typed)
	}
	if strings.Contains(start, "s3cret") {
		t.Error("the password is on the command line")
	}
	start, prompt, typed = (elevation{root: "r00t-pw"}).rootPTYCommand("bash")
	if !strings.HasPrefix(start, "su - -c ") || !strings.Contains(start, "HISTFILE=/dev/null") || prompt != "password" || typed != "r00t-pw" {
		t.Errorf("with only a root password: %q %q %q", start, prompt, typed)
	}
	var out lockedBuffer
	out.Write([]byte("Last login: today\n"))
	if waitForPrompt(&out, "password", 120*time.Millisecond) {
		t.Error("a prompt that never came was taken for one")
	}
	out.Write([]byte("Password: "))
	if !waitForPrompt(&out, "password", 120*time.Millisecond) {
		t.Error("su's prompt was missed")
	}
}

// A command run with the sudo password cannot read it, whatever it does to
// get at standard input, when sudo -v never asked for it (no password
// needed, or one cached): it was left there, and a command that closed the
// { } group the redirect was on read it, reversed past the mask. Run here
// under /bin/sh with a sudo that needs no password; no host is touched.
func TestACommandCannotReadTheSudoPasswordSudoLeftUnread(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "sudo")
	// -v takes no password and reads nothing; otherwise run the command.
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nif [ \"$1\" = -S ]; then exit 0; fi\nexec \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	el := elevation{sudo: "Hunter2-alice-pw"}
	run := func(cmd string) string {
		script, stdin, _ := el.prepare(cmd)
		c := exec.Command("/bin/sh", "-c", script)
		c.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
		c.Stdin = strings.NewReader(stdin)
		out, _ := c.CombinedOutput()
		return string(el.mask(out))
	}
	for _, cmd := range []string{"sudo true; }; rev; { true", "sudo true; rev", "sudo cat", "sudo true; cat </dev/stdin", "sudo true; read x; echo \"$x\" | rev"} {
		if got := run(cmd); strings.Contains(got, "wp-ecila-2retnuH") || strings.Contains(got, "Hunter2") || strings.Contains(got, "••••") {
			t.Errorf("%q read the sudo password: %q", cmd, got)
		}
	}
	if got := run("sudo echo it ran"); strings.TrimSpace(got) != "it ran" {
		t.Errorf("a command under sudo did not run as written: %q", got)
	}
}

// suFake writes a stand-in su that runs "su root -c SCRIPT", asking for the
// password first when asks is set (and refusing a wrong one), or not at all,
// as su does for a user already root.
func suFake(t *testing.T, asks bool, pw string) string {
	t.Helper()
	body := "#!/bin/sh\nshift 2\n"
	if asks {
		body += "printf 'Password: '\nread got\nif [ \"$got\" != " + shellQuote(pw) + " ]; then echo 'su: Authentication failure'; exit 1; fi\n"
	}
	body += "exec /bin/sh -c \"$1\"\n"
	path := filepath.Join(t.TempDir(), "su")
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// runSu runs cmd through the stand-in su as runAsRootViaSu would, on pipes in
// place of an SSH terminal.
func runSu(t *testing.T, su, cmd, pw string) string {
	t.Helper()
	marker := suReadyMarker()
	c := exec.Command(su, "root", "-c", suScript(marker, cmd))
	in, err := c.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var out lockedBuffer
	c.Stdout, c.Stderr = &out, &out
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	got, _ := suConverse(in, &out, c.Wait, pw, marker, 5*time.Second)
	return string(got)
}

// Root's password is typed at su's prompt and nowhere else: a command that
// asks for "password" itself, where su asked nothing, gets nothing typed.
// What comes back is the command's output alone.
func TestRootsPasswordIsTypedOnlyAtSusOwnPrompt(t *testing.T) {
	const pw = "r00t-pw-alice"
	got := runSu(t, suFake(t, true, pw), "echo ran as root", pw)
	if strings.TrimSpace(got) != "ran as root" {
		t.Errorf("su asked and was answered, but the command's output is %q", got)
	}
	got = runSu(t, suFake(t, false, pw), "printf 'Password: '; read x; echo \"typed:$x\"", pw)
	if strings.Contains(got, pw) || !strings.Contains(got, "typed:") {
		t.Errorf("root's password was typed into a command su let through without asking: %q", got)
	}
}
