package browser

import (
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// screenshot_page refuses before any browser starts: a cloud metadata
// address for anybody, and on a turn for a person outside gohort a host on
// this side of the internet too (fetch_url's list, CGNAT and .localhost
// included). Every case is refused, so nothing is dialled.
func TestScreenshotRefusesMetadataAndOutsidersInward(t *testing.T) {
	shot := func(u string, sess *ToolSession) error {
		_, err := (&ScreenshotPageTool{}).RunWithSession(map[string]any{"url": u}, sess)
		return err
	}
	for _, u := range []string{"http://169.254.169.254/", "http://[fd00:ec2::254]/", "http://100.100.100.200/"} {
		if err := shot(u, &ToolSession{Username: "alice"}); err == nil || !strings.Contains(err.Error(), "metadata") {
			t.Errorf("%s for a person here: %v", u, err)
		}
	}
	outsider := &ToolSession{Username: "outside:key1:pat"}
	for _, u := range []string{"http://127.0.0.1/", "http://10.0.0.5/", "http://100.64.0.1/", "http://app.localhost/", "http://box.internal/", "http://[::1]/"} {
		if err := shot(u, outsider); err == nil || !strings.Contains(err.Error(), "non-public host") {
			t.Errorf("%s for an outsider: %v", u, err)
		}
	}
}
