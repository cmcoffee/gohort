package ui

import (
	"strings"
	"testing"
)

// On a phone, and in a chat as narrow as one, the status meter beside Send is
// hidden: kept on one line, it pushed Send to a line of its own.
func TestTheComposerMeterIsHiddenWhenNarrow(t *testing.T) {
	phone := ".ui-agent .ui-agent-meter { display: none; }"
	i := strings.Index(runtimeCSS, phone)
	if i < 0 {
		t.Fatal("no rule hides the meter on a phone")
	}
	before := runtimeCSS[:i]
	if open := strings.LastIndex(before, "@media"); open < 0 || !strings.HasPrefix(before[open:], "@media (max-width: 700px)") || strings.Count(before[open:], "{") <= strings.Count(before[open:], "}") {
		t.Error("the rule hiding the meter is not inside the phone block")
	}
	if !strings.Contains(runtimeCSS, "\n.ui-agent.ui-agent-narrow .ui-agent-meter { display: none; }") {
		t.Error("no rule hides the meter in a narrow chat")
	}
}
