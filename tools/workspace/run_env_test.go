package workspace

import (
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// A run's env refuses the names refused to every other caller-set env: the
// framework's own and those a shell or interpreter reads for code to run.
// Refused by name, before anything runs.
func TestARunsEnvRefusesTheNamesNoCallerMaySet(t *testing.T) {
	sess := &ToolSession{Username: "alice", WorkspaceDir: t.TempDir()}
	for _, name := range []string{"BASH_ENV", "GOHORT_HOOK_SOCKET", "PYTHONSTARTUP", "LD_PRELOAD", "PATH", "https_proxy"} {
		_, err := handleRun(map[string]any{"command": "true", "env": map[string]any{name: "x"}}, sess)
		if err == nil || !strings.Contains(err.Error(), "env "+name+" cannot be set") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
