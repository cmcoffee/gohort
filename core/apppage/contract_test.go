package apppage

import (
	"regexp"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/core"
)

// Every call the contract names exists: each script helper is a function of
// the gohort Python module, and each page call is one window.app offers. A
// contract naming a call that was renamed or removed would send an author
// after nothing.
func TestTheAppContractNamesOnlyCallsThatExist(t *testing.T) {
	for _, fn := range regexp.MustCompile(`\b(me|records|query|ask|run_agent|run_pipeline|call_tool|fetch_url|fetch_via|notify|knowledge_add|store_path|store_command|store_action|store_pull|store_space)\(`).FindAllStringSubmatch(Contract, -1) {
		if !strings.Contains(core.SandboxHookPythonShim, "def "+fn[1]+"(") {
			t.Errorf("the contract names %s(), which the gohort Python module does not have", fn[1])
		}
	}
	for _, call := range regexp.MustCompile(`app\.[a-z]+(?:\.[a-z]+)?`).FindAllString(Contract, -1) {
		if call == "app.json" || call == "app.state" {
			continue
		}
		if !strings.Contains(API, call) {
			t.Errorf("the contract names %s, which window.app does not offer", call)
		}
	}
	for _, said := range []string{"caller_name", "caller_email", "caller_username", "its own database", "sqlite3", "app.database.user", "app.database.global", "app.database.settings", "database.global_", "secret", "/mcp/app/", "Never ask people who they are", "from me() (caller) alone"} {
		if !strings.Contains(Contract, said) {
			t.Errorf("the contract does not say %q", said)
		}
	}
}
