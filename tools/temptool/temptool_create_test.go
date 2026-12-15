package temptool

import (
	"strings"
	"testing"
)

// A connection to a credential's server is declared per credential, like
// fetch_via; a bare "connect" grants nothing and is refused at authoring.
func TestAToolDeclaresAConnectionByName(t *testing.T) {
	caps, err := parseHookCapabilities(map[string]any{"hook_capabilities": []any{"connect:mail", "secret:mail"}}, "reader")
	if err != nil || strings.Join(caps, ",") != "connect:mail,secret:mail" {
		t.Errorf("connect:mail: %v %v", caps, err)
	}
	if _, err := parseHookCapabilities(map[string]any{"hook_capabilities": []any{"connect"}}, "reader"); err == nil || !strings.Contains(err.Error(), "too broad") {
		t.Errorf("a bare connect: %v", err)
	}
	if !hooksFetch([]string{"connect:mail"}) {
		t.Error("a connection does not count as bringing outside content back")
	}
}
