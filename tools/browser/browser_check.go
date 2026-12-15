package browser

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/go-rod/rod"
)

// A browser check is the page some sites show first ("Checking your browser
// before accessing ..."): a script on it decides whether the visitor is a
// browser, then moves on to the page. The page was read half a second after
// it loaded, so what came back was the check itself, 160 characters of it,
// even where the check would have passed a few seconds later. Now a page that
// shows one is watched until it clears, and one that never clears is reported
// as a check rather than handed back as the page.

// browserCheckWait is how long a page showing a browser check is watched for
// it to clear. The checks seen pass in about four seconds.
var browserCheckWait = 10 * time.Second

// browserCheckPoll is how often the watched page is read again.
var browserCheckPoll = 500 * time.Millisecond

// browserCheckMax is the most text a browser check shows. A longer page that
// mentions one of the phrases is a page, not the check.
const browserCheckMax = 600

// checkMarkers are phrases of a check that clears itself. Lowercase. Consent
// and sign-in walls are left out: waiting does not get past them.
var checkMarkers = []string{
	"checking your browser",
	"checking if the site connection is secure",
	"verifying you are human",
	"verify you are human",
	"just a moment...",
	"one more step",
	"please wait while we verify",
	"ddos protection by",
}

// errBrowserCheck is a page whose browser check did not clear in time.
var errBrowserCheck = errors.New("the site showed a browser check that did not clear, so the page itself could not be read. " +
	"Look for an API endpoint on this host, or another source, rather than opening the page again")

// isBrowserCheck reports whether text is a browser check, not a page.
func isBrowserCheck(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" || len(t) > browserCheckMax {
		return false
	}
	lower := strings.ToLower(t)
	for _, m := range checkMarkers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

// shownText is the text page shows, and whether it could be read. A page in
// the middle of moving on cannot say.
func shownText(page *rod.Page) (string, bool) {
	obj, err := page.Timeout(browsePageReadWait()).Eval(`() => document.body ? document.body.innerText : ""`)
	if err != nil || obj == nil {
		return "", false
	}
	return obj.Value.Str(), true
}

// waitOutCheck returns at once for a page that is not a browser check. For
// one that is, it waits until the page shows something else and has settled,
// or returns errBrowserCheck once browserCheckWait has passed. A page that
// cannot be read while it moves on is still waited for.
func waitOutCheck(ctx context.Context, page *rod.Page) error {
	text, ok := shownText(page)
	if !ok || !isBrowserCheck(text) {
		return nil
	}
	deadline := time.Now().Add(browserCheckWait)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(browserCheckPoll):
		}
		text, ok = shownText(page)
		if ok && strings.TrimSpace(text) != "" && !isBrowserCheck(text) {
			_ = page.Timeout(browsePageIdleWait()).WaitIdle(500 * time.Millisecond)
			return nil
		}
	}
	return errBrowserCheck
}
