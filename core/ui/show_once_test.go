package ui

// ui_show_once is the OnSuccess for a form whose response carries something
// the server will not show again (a key it just made): response.show_once.
// Its Copy sits in the dialog's footer beside Done, and a response without
// show_once opens nothing, so a form shared by several kinds of record can
// name it for all of them.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShowOnceOpensOnlyForAValueAndCopiesFromTheFooter(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("assets", "runtime", "00_prelude.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	start := strings.Index(src, "window.uiRegisterClientAction('ui_show_once'")
	if start < 0 {
		t.Fatal("ui_show_once is not registered")
	}
	body := src[start:]
	if end := strings.Index(body, "\n  });\n"); end > 0 {
		body = body[:end]
	}
	for _, want := range []string{
		"if (!once || typeof once.value !== 'string' || !once.value) return;",
		"api.addAction(copy);",
		"actions: [{label: 'Done', primary: true}]",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("ui_show_once lost %q", want)
		}
	}
}
