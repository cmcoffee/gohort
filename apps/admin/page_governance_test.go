package admin

import (
	"os"
	"strings"
	"testing"
)

// Sharing says Everyone (sharing, phase 3): an owner adds Everyone to a
// share list and an administrator agrees. The words of the model it replaced
// (publishing to a deployment catalog, handing a key to the deployment, a
// "Deployment-wide" badge) are kept out of the pages that show it, and out of
// what agents and the sharing ledger say about reach.
func TestSharingSaysEveryone(t *testing.T) {
	retired := []string{"Deployment-wide", "Published to everybody", "published deployment-wide",
		"whole deployment", "deployment catalog", "global catalog", "publishes no", "Published by",
		"published to the deployment", "Take this back from the deployment"}
	for _, f := range []string{
		"page_governance.go",
		"../extensions/extensions.go",
		"../orchestrate/agent_reach.go",
		"../orchestrate/share_providers.go",
		"../orchestrate/skill_def_tool.go",
		"../orchestrate/collections.go",
		"../../core/collections.go",
		"../../core/skills.go",
	} {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "//") || strings.HasPrefix(code, "Log(") {
				continue
			}
			for _, w := range retired {
				if strings.Contains(code, w) {
					t.Errorf("%s still says %q: %s", f, w, code)
				}
			}
		}
	}
}
