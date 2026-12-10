package ui

// A panel action with Method GET navigates, like a toolbar action.
//
// It used to fetch whatever method it was given, so a GET pulled the target
// page's HTML down, discarded it, and left the screen unchanged. A control
// that fires and changes nothing reads as broken, and that is how the first
// user of it reported it.

import (
	"strings"
	"testing"
)

func TestAPanelActionWithGETNavigates(t *testing.T) {
	src := readRuntimeFile(t, "10_basics.js")
	i := strings.Index(src, "ui-display-actions")
	if i < 0 {
		t.Fatal("cannot find the panel action row")
	}
	window := src[i:]
	if len(window) > 2500 {
		window = window[:2500]
	}
	if !strings.Contains(window, "window.location.href = window.uiSafeURL(act.url);") {
		t.Error("a GET panel action still fetches and discards the response")
	}
}

// A panel action with Method "open" opens its URL in a new tab. Sent as an
// HTTP method it came back 405, and an app's Show scripts never opened.
func TestAPanelActionWithOpenOpensANewTab(t *testing.T) {
	src := readRuntimeFile(t, "10_basics.js")
	i := strings.Index(src, "ui-display-actions")
	if i < 0 {
		t.Fatal("cannot find the panel action row")
	}
	window := src[i:]
	if j := strings.Index(window, "fetch(act.url"); j > 0 {
		window = window[:j]
	}
	if !strings.Contains(window, "=== 'open'") || !strings.Contains(window, "window.open(window.uiSafeURL(act.url), '_blank', 'noopener');") {
		t.Error("an open panel action is sent as an HTTP method")
	}
}
