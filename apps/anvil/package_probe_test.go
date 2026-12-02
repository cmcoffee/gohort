package anvil

import (
	"context"
	"strings"
	"testing"
)

// An install that cannot reach its registry is not started: three installs on
// a Mac ran in the background for an hour, never came back, and the agent
// guessed from an empty node_modules. A quick lookup in the same sandbox says
// so first, the reason goes to the agent, and the answer is kept a while.
func TestAnInstallThatCannotReachItsRegistryIsNotStarted(t *testing.T) {
	for cmd, want := range map[string]string{
		"cd bundler && npm i esbuild react@19":       "npm",
		"npm install":                                "npm",
		"pnpm add react":                             "npm",
		"yarn install --frozen-lockfile":             "npm",
		"pip install requests":                       "pip",
		"python3 -m pip install -r requirements.txt": "pip",
		"ls node_modules; npm run build":             "",
		"cat package.json | grep install":            "",
		"echo npm":                                   "",
	} {
		if got := packageManagerIn(cmd); got != want {
			t.Errorf("packageManagerIn(%q) = %q, want %q", cmd, got, want)
		}
	}

	prev := probePackages
	t.Cleanup(func() { probePackages = prev; packageProbeCache = map[string]packageProbeResult{} })
	packageProbeCache = map[string]packageProbeResult{}
	probes := 0
	probePackages = func(context.Context, *toolCtx, string) (bool, string) {
		probes++
		return false, "npm error code ECONNREFUSED\nnpm error syscall connect"
	}
	c := &toolCtx{project: Project{Name: "kiteline"}}
	got := c.packageInstallRefusal(context.Background(), "npm i esbuild")
	if !strings.HasPrefix(got, "NOT STARTED") || !strings.Contains(got, "ECONNREFUSED") || !strings.Contains(got, "Tell the person") {
		t.Errorf("the refusal does not say why: %q", got)
	}
	c.packageInstallRefusal(context.Background(), "npm install react")
	if probes != 1 {
		t.Errorf("the registry was probed %d times in a row, want once", probes)
	}
	if got := c.packageInstallRefusal(context.Background(), "ls"); got != "" {
		t.Errorf("a command that installs nothing was refused: %q", got)
	}
	// The run tool refuses before running anything.
	out, err := c.runTool().Handler(context.Background(), map[string]any{"command": "cd bundler && npm i esbuild"})
	if err != nil || !strings.HasPrefix(out, "NOT STARTED") {
		t.Errorf("the run tool started an install that cannot work: %q %v", out, err)
	}

	packageProbeCache = map[string]packageProbeResult{}
	probePackages = func(context.Context, *toolCtx, string) (bool, string) { return true, "19.2.7" }
	if got := c.packageInstallRefusal(context.Background(), "npm i esbuild"); got != "" {
		t.Errorf("an install whose registry answers was refused: %q", got)
	}
}
