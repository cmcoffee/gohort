package browser

import (
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// screenshot_page refuses a host on this side of the internet before any
// browser starts: the same list as fetch_url, CGNAT and .localhost included.
func TestScreenshotRefusesANonPublicHost(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1/", "http://10.0.0.5/", "http://100.64.0.1/", "http://app.localhost/", "http://box.internal/", "http://[::1]/"} {
		if _, err := (&ScreenshotPageTool{}).RunWithSession(map[string]any{"url": u}, &ToolSession{}); err == nil || !strings.Contains(err.Error(), "non-public host") {
			t.Errorf("%s: %v", u, err)
		}
	}
}
