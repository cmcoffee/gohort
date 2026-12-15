package browser

import (
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"

	. "github.com/cmcoffee/gohort/core"
)

// How the agents' browser shows itself to the sites it reads.
//
// It said one thing in one place and another in the next: every page was told
// Chrome 124 on a Mac, while the same request's client hints and the page's
// own scripts reported the real build, on Linux, headless and driven by
// automation. Sites that check read the contradiction as a bot and served
// their robot check instead of the page (Amazon and Micro Center came back
// as two hundred characters of it). So it now says what it is, the same way
// everywhere: this Chromium build, on this platform, as that build reports
// itself in an ordinary window. Nothing here gets past a site that refuses
// automated readers on purpose, and nothing is meant to.

const tuneBrowserWindowed = "browser_windowed"

func init() {
	RegisterTunable(TunableSpec{
		Key: tuneBrowserWindowed, Category: "Tools & background work", Label: "Run the agents' browser in a window",
		Help: "Runs the browser agents read pages with in a window on a virtual screen, instead of headless. Some sites' browser checks never pass a headless browser. Linux with Xvfb only; applies when gohort next starts.",
		Detail: "The window is drawn on an invisible screen (xvfb-run), so nothing appears on this machine. " +
			"It uses somewhat more memory than headless. Without xvfb-run, or on a system other than Linux, " +
			"the browser runs headless and the log says why. Turn this off to run it headless everywhere.",
		Kind: KindBool, Default: 1, Min: 0, Max: 1})
}

// windowedLauncher sets l to run Chromium in a window on a virtual screen
// when the setting asks for it and this machine can, and reports whether it
// did. Otherwise l runs headless.
func windowedLauncher(l *launcher.Launcher) (*launcher.Launcher, bool) {
	if !TuneBool(tuneBrowserWindowed) {
		return l.HeadlessNew(true), false
	}
	if runtime.GOOS != "linux" {
		Log("[browser] running headless: a browser in a window needs Linux with Xvfb.")
		return l.HeadlessNew(true), false
	}
	if _, err := exec.LookPath("xvfb-run"); err != nil {
		Log("[browser] running headless: xvfb-run is not installed. Some sites' browser checks pass only a browser in a window; install Xvfb (the xvfb or xorg-x11-server-Xvfb package) and restart for it.")
		return l.HeadlessNew(true), false
	}
	return l.Headless(false).XVFB("--auto-servernum", "--server-args=-screen 0 1366x900x24"), true
}

// plainLauncher takes off what announces automation to every page: the
// enable-automation switch (rod sets it), which raises the "controlled by
// automated software" state, and the Blink feature that sets
// navigator.webdriver. A window size and language an ordinary desktop has.
func plainLauncher(l *launcher.Launcher) *launcher.Launcher {
	return l.Delete("enable-automation").
		Set("disable-blink-features", "AutomationControlled").
		Set("window-size", "1366,900").
		Set("lang", "en-US")
}

// chromeToken is the browser's own name and version in its user agent.
var chromeToken = regexp.MustCompile(`(?:Headless)?Chrome/[0-9.]+`)

// acceptLanguage is the languages a page is told, as a list: the browser
// weights them itself ("en-US,en;q=0.9"), and a weight given here came out
// twice.
const acceptLanguage = "en-US,en"

// identity is how pages are told this browser is, learned from it once it
// has started (learnIdentity). Nil until then, when fallbackIdentity stands in.
var identity atomic.Pointer[proto.NetworkSetUserAgentOverride]

// fallbackIdentity is what a page is told before the browser's own version
// is known: what it said before, so nothing changes for the worse.
var fallbackIdentity = proto.NetworkSetUserAgentOverride{
	UserAgent:      "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36",
	AcceptLanguage: acceptLanguage,
}

// learnIdentity asks the running browser what it is and keeps how its pages
// should be told. A browser that cannot say keeps the fallback.
func learnIdentity(b *rod.Browser) {
	v, err := proto.BrowserGetVersion{}.Call(b)
	if err != nil || v == nil {
		Log("[browser] could not read the browser's version (%v); pages get the fallback identity", err)
		return
	}
	if id := identityFor(v.Product, v.UserAgent); id != nil {
		identity.Store(id)
		Log("[browser] pages see: %s", id.UserAgent)
	}
}

// presentAs tells page who is reading it.
func presentAs(page *rod.Page) error {
	id := identity.Load()
	if id == nil {
		id = &fallbackIdentity
	}
	return page.SetUserAgent(id)
}

// identityFor is how a browser whose version reports product ("HeadlessChrome/
// 131.0.6778.33") and userAgent (its own user agent string) shows itself, as
// the same build does in a window: "Chrome/<major>.0.0.0" in the user agent,
// as every Chrome now sends it, and client hints that agree with it, naming
// the platform it is on. Nil when the version cannot be read.
func identityFor(product, userAgent string) *proto.NetworkSetUserAgentOverride {
	_, version, ok := strings.Cut(strings.TrimSpace(product), "/")
	major, _, _ := strings.Cut(version, ".")
	if !ok || major == "" || strings.Trim(major, "0123456789") != "" || userAgent == "" {
		return nil
	}
	// Headless reports itself as "HeadlessChrome/128.0.0.0", already cut to
	// its major version, where its product says the full one.
	ua := chromeToken.ReplaceAllString(userAgent, "Chrome/"+major+".0.0.0")
	platform, navPlatform := "Linux", "Linux x86_64"
	switch {
	case strings.Contains(ua, "Windows"):
		platform, navPlatform = "Windows", "Win32"
	case strings.Contains(ua, "Macintosh"):
		platform, navPlatform = "macOS", "MacIntel"
	case strings.Contains(ua, "CrOS"):
		platform, navPlatform = "Chrome OS", "Linux x86_64"
	}
	arch := "x86"
	if strings.Contains(ua, "aarch64") || strings.Contains(ua, "arm64") || strings.Contains(ua, "ARM") {
		arch = "arm"
		if platform == "Linux" {
			navPlatform = "Linux aarch64"
		}
	}
	// The brands are Chromium's own, with the grease entry an ordinary build
	// sends: it is Chromium, and does not claim to be Google Chrome.
	return &proto.NetworkSetUserAgentOverride{
		UserAgent:      ua,
		AcceptLanguage: acceptLanguage,
		Platform:       navPlatform,
		UserAgentMetadata: &proto.EmulationUserAgentMetadata{
			Brands: []*proto.EmulationUserAgentBrandVersion{
				{Brand: "Chromium", Version: major},
				{Brand: "Not_A Brand", Version: "24"},
			},
			FullVersionList: []*proto.EmulationUserAgentBrandVersion{
				{Brand: "Chromium", Version: version},
				{Brand: "Not_A Brand", Version: "24.0.0.0"},
			},
			Platform:     platform,
			Architecture: arch,
			Bitness:      "64",
			Mobile:       false,
		},
	}
}
