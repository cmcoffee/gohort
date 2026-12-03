package anvil

// Whether a package install can work in this project's sandbox, found out
// before one is started.
//
// On a host whose sandbox cannot reach the registries (observed on a Mac: npm
// inside the sandbox never fetched a package), an install moved to the
// background, printed nothing while it retried, and never came back: three
// installs over an hour, each reported as "still running", and the agent
// guessing from an empty node_modules. A quick lookup through the same
// sandbox, proxy and session says in seconds whether the registry is
// reachable, and if it is not the install is not started and the reason goes
// back to the agent, to tell the person.

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// packageInstallRe finds a package install in a command: npm, pnpm or yarn
// installing or adding, and pip installing.
var packageInstallRe = regexp.MustCompile(`(?:^|[;&|(\s])(?:(npm|pnpm|yarn)\s+(?:i|install|add|ci)\b|(pip3?|python3?\s+-m\s+pip)\s+install\b)`)

// packageManagerIn names the package manager a command installs with, "npm"
// or "pip", or "" when it installs nothing.
func packageManagerIn(command string) string {
	m := packageInstallRe.FindStringSubmatch(command)
	switch {
	case m == nil:
		return ""
	case m[1] != "":
		return "npm"
	}
	return "pip"
}

// packageProbes are the lookups that say whether a manager reaches its
// registry: quick, nothing installed, retries off, bounded.
var packageProbes = map[string]string{
	// The output is captured before it is cut to its end: piped straight into
	// tail, the shell reports tail's status, and a lookup that failed reads as
	// one that worked.
	"npm": `command -v npm >/dev/null 2>&1 || { echo "npm is not installed here"; exit 3; }; out=$(npm view react version --fetch-retries=0 --fetch-timeout=20000 2>&1); s=$?; printf '%s\n' "$out" | tail -6; exit $s`,
	"pip": `py=$(command -v python3 || command -v python); [ -n "$py" ] || { echo "python is not installed here"; exit 3; }; d=$(mktemp -d); out=$("$py" -m pip download --no-deps --timeout 20 --retries 0 --dest "$d" six 2>&1); s=$?; rm -rf "$d"; printf '%s\n' "$out" | tail -6; exit $s`,
}

const (
	packageProbeTimeout = 45 * time.Second
	packageProbeGoodFor = 30 * time.Minute
	packageProbeBadFor  = 5 * time.Minute
)

type packageProbeResult struct {
	ok     bool
	detail string
	at     time.Time
}

var (
	packageProbeMu    sync.Mutex
	packageProbeCache = map[string]packageProbeResult{}
)

// probePackages runs a manager's probe in the project's sandbox and reports
// whether it reached the registry, with what it said; a variable so tests
// stand in for the sandbox.
var probePackages = func(ctx context.Context, c *toolCtx, manager string) (bool, string) {
	res := c.sandboxedTee(ctx, packageProbes[manager], packageProbeTimeout, nil)
	out := strings.TrimSpace(res.Output)
	if res.TimedOut {
		return false, fmt.Sprintf("the registry lookup got no answer in %s", packageProbeTimeout)
	}
	if res.Err != nil {
		if out == "" {
			out = res.Err.Error()
		}
		return false, out
	}
	return true, out
}

// workspaceNetworkBlocked is how the hook's refusal names the workspace
// network setting (core/sandbox_hook.go), so the refusal can lead with it.
const workspaceNetworkBlocked = "network from this agent's workspace is Blocked"

// packageInstallRefusal is why command's package install should not be
// started, or "" when it installs nothing or its registry is reachable. The
// probe's answer is kept, a working one for half an hour and a failing one
// for five minutes, so an install loop does not probe every time.
func (c *toolCtx) packageInstallRefusal(ctx context.Context, command string) string {
	manager := packageManagerIn(command)
	if manager == "" {
		return ""
	}
	packageProbeMu.Lock()
	r, seen := packageProbeCache[manager]
	packageProbeMu.Unlock()
	if !seen || (r.ok && time.Since(r.at) > packageProbeGoodFor) || (!r.ok && time.Since(r.at) > packageProbeBadFor) {
		ok, detail := probePackages(ctx, c, manager)
		r = packageProbeResult{ok: ok, detail: detail, at: time.Now()}
		// A refusal by gohort (a setting, a site not on the list) comes back
		// at once, and is not kept: kept, a person who changed the setting
		// was refused for five more minutes by the old answer.
		if ok || !strings.Contains(detail, "gohort: ") {
			packageProbeMu.Lock()
			packageProbeCache[manager] = r
			packageProbeMu.Unlock()
		}
		if !ok {
			Warn("[anvil] %s cannot reach its registry in the sandbox: %s", manager, oneLine(detail, 300))
		}
	}
	if r.ok {
		return ""
	}
	if strings.Contains(r.detail, workspaceNetworkBlocked) {
		return fmt.Sprintf("NOT STARTED: Anvil's network is turned off, so %s cannot download anything. "+
			"Tell the person this first, plainly, and how to turn it on: open this project's Settings (/anvil/project?id=%s) and set \"Network, for all your Anvil projects\" to Allowed, then ask again. "+
			"If that setting is not offered, an administrator has limited it, under Admin, Agent security across the deployment. "+
			"Do not suggest an outage or retrying before then: nothing will download until it is on.", manager, url.QueryEscape(c.project.ID))
	}
	return fmt.Sprintf("NOT STARTED. Package installs do not work in this sandbox right now: %s could not reach its registry. What it said:\n%s\n"+
		"Tell the person that, with the reason above, rather than starting the install or waiting on one: it would not finish. "+
		"If the reason names a setting, say which and where it is changed. Otherwise they can install on their own machine and bring the result into the project, or have an administrator look at this machine's sandbox network.",
		manager, clipRunes(r.detail, 1500))
}

// clipRunes is s cut to at most n runes, with "..." where it was cut.
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
