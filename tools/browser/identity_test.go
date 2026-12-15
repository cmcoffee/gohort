package browser

import (
	"strings"
	"testing"

	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/launcher/flags"
)

// A page is told what the browser is, the same way in every place it looks:
// the build's major version as an ordinary window of it says it, no
// "Headless", and client hints that name the same build and platform.
func TestPagesAreToldWhatTheBrowserIs(t *testing.T) {
	id := identityFor("Chrome/128.0.6568.0",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/128.0.0.0 Safari/537.36")
	if id == nil {
		t.Fatal("no identity for a readable version")
	}
	if id.UserAgent != "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/128.0.0.0 Safari/537.36" {
		t.Errorf("user agent: %s", id.UserAgent)
	}
	m := id.UserAgentMetadata
	if id.Platform != "Linux x86_64" || m == nil || m.Platform != "Linux" || m.Architecture != "x86" || m.Mobile {
		t.Errorf("platform: %q %+v", id.Platform, m)
	}
	if len(m.Brands) == 0 || m.Brands[0].Brand != "Chromium" || m.Brands[0].Version != "128" || m.FullVersionList[0].Version != "128.0.6568.0" {
		t.Errorf("client hints do not name the build: %+v %+v", m.Brands, m.FullVersionList)
	}
	for _, b := range m.Brands {
		if strings.Contains(b.Brand, "Google Chrome") || strings.Contains(b.Brand, "Headless") {
			t.Errorf("a brand it is not: %s", b.Brand)
		}
	}
	// The browser weights the languages itself; a weight here came out twice.
	if strings.Contains(id.AcceptLanguage, "q=") {
		t.Errorf("languages: %s", id.AcceptLanguage)
	}

	mac := identityFor("HeadlessChrome/131.0.6778.33",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/131.0.6778.33 Safari/537.36")
	if mac == nil || !strings.Contains(mac.UserAgent, " Chrome/131.0.0.0 ") || mac.Platform != "MacIntel" || mac.UserAgentMetadata.Platform != "macOS" {
		t.Errorf("a Mac build: %+v", mac)
	}
	arm := identityFor("Chrome/128.0.1.2", "Mozilla/5.0 (X11; Linux aarch64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/128.0.0.0 Safari/537.36")
	if arm == nil || arm.UserAgentMetadata.Architecture != "arm" || arm.Platform != "Linux aarch64" {
		t.Errorf("an arm build: %+v", arm)
	}
	for _, bad := range [][2]string{{"", "Mozilla/5.0"}, {"Chrome", "Mozilla/5.0"}, {"Chrome/x.1", "Mozilla/5.0"}, {"Chrome/128.0", ""}} {
		if identityFor(bad[0], bad[1]) != nil {
			t.Errorf("an unreadable version gave an identity: %q", bad)
		}
	}
}

// The browser does not announce that a script drives it, and runs headless
// unless asked for a window.
func TestTheBrowserDoesNotAnnounceAutomation(t *testing.T) {
	l := plainLauncher(launcher.New())
	if l.Has("enable-automation") {
		t.Error("the automation switch is still on")
	}
	if v := l.Get("disable-blink-features"); v != "AutomationControlled" {
		t.Errorf("navigator.webdriver is not turned off: %q", v)
	}
	l, windowed := windowedLauncher(l)
	if windowed || l.Get(flags.Headless) != "new" || l.Has(flags.XVFB) {
		t.Errorf("by default it is headless: windowed=%v headless=%q", windowed, l.Get(flags.Headless))
	}
}

// browse_page keeps readability's article when it is the page, and gives the
// page's own text when readability kept a fragment of a page that is not an
// article (a product page's 540 characters of JSON, where the page showed
// the price, delivery and stock).
func TestAPageThatIsNotAnArticleIsReadAsShown(t *testing.T) {
	article := strings.Repeat("A paragraph of the article. ", 80)
	if got := pageText("Title", article, "Menu\n"+article); got != "Title\n\n"+article {
		t.Errorf("a whole article was not kept: %.80q", got)
	}
	shown := "Skip to content\n\n\n\nMemory kit\n$643.00\nIn Stock\n" + strings.Repeat("Ships from and sold by the store. ", 20)
	got := pageText("Memory kit at the store", `{"displayPrice":"$643.00"}`, shown)
	if !strings.HasPrefix(got, "Memory kit at the store\n\nSkip to content\n\nMemory kit\n$643.00\nIn Stock") {
		t.Errorf("a fragment did not give way to what the page shows: %.160q", got)
	}
	if got := pageText("Short", "A short note that is the whole page.", "A short note that is the whole page."); got != "Short\n\nA short note that is the whole page." {
		t.Errorf("a short page that is all article: %q", got)
	}
	if got := pageText("Same", "x", "Same\n"+strings.Repeat("shown ", 10)); strings.HasPrefix(got, "Same\n\nSame") {
		t.Errorf("the title was added twice: %q", got)
	}
	if pageText("", "", "  ") != "" {
		t.Error("an empty page gave text")
	}
}
