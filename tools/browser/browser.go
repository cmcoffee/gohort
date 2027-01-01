// Package browser provides a headless-browser fetch tool backed by go-rod.
// On first use, go-rod auto-downloads a compatible Chromium build; subsequent
// calls reuse the running browser process. Each request gets an isolated page.
package browser

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/core/sourcehooks"
	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
	rodutils "github.com/go-rod/rod/lib/utils"
	readability "github.com/go-shiori/go-readability"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/textutil"
)

func init() {
	// Silence go-rod's stack-dumping panic helper. go-rod uses Try +
	// MustX helpers that panic on error; the default Panic logs a
	// full stack trace before re-panicking. Try catches the re-panic
	// and we surface the actual error normally, but the noisy stack
	// dump still hits gohort.log on every navigation failure (e.g.
	// HTTP/2 protocol errors from picky sites). Override to a clean
	// panic-only — the recovered error message is enough.
	rodutils.Panic = func(v interface{}) { panic(v) }
}

// clearStaleSingleton removes Chromium's SingletonLock / SingletonCookie /
// SingletonSocket files left behind when a previous Chromium instance
// crashed or was killed. Without this, a fresh launch fails with
// "Failed to create .../SingletonLock: File exists (17)". Safe because
// only one gohort process owns this profile dir.
func clearStaleSingleton(profileDir string) {
	for _, name := range []string{"SingletonLock", "SingletonCookie", "SingletonSocket"} {
		path := filepath.Join(profileDir, name)
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			Debug("[browser] clearStaleSingleton: could not remove %s: %v", path, err)
		}
	}
}

func init() {
	RegisterChatTool(&BrowsePageTool{})
	// Wire the sandbox-hook's raw-text shim so gohort.fetch_url's
	// JS-heavy auto-route and gohort.browse_page can call Fetch
	// directly — getting just the page text without the LLM-shaped
	// "Fetched X via browser (N chars):" preamble that
	// BrowsePageTool.Run wraps on for the LLM consumer.
	RegisterBrowserFetchCtx(FetchCtx)
}

// shared is the singleton used by both the LLM tool and the package-level Fetch function.
var shared = &BrowsePageTool{}

// Fetch loads target with the headless browser and returns extracted text up to
// maxChars. Used by other packages as a programmatic fallback (e.g. websearch
// for known JS-heavy domains). Returns an error if Chromium fails to launch or
// navigate; callers should fall back to HTTP on error.
func Fetch(target string, maxChars int) (string, error) {
	return shared.fetch(target, maxChars)
}

// FetchCtx is Fetch for a caller with a request: the render ends with it, and
// a peer's request (PeerRequestOf) is rendered without its address logged.
func FetchCtx(ctx context.Context, target string, maxChars int) (string, error) {
	text, _, err := shared.fetchPageCtx(ctx, target, maxChars)
	return text, err
}

// logTarget is target as a log line names it: a peer's page goes unnamed,
// since this instance keeps nothing of a peer's request.
func logTarget(ctx context.Context, target string) string {
	if peer := PeerRequestOf(ctx); peer != "" {
		return "a page for " + peer
	}
	return target
}

// FetchPageCtx is FetchPage within ctx: a context marked by
// sourcehooks.WithNetworkReach renders a page on this network too.
func FetchPageCtx(ctx context.Context, target string, maxChars int) (string, []textutil.PageImage, error) {
	return shared.fetchPageCtx(ctx, target, maxChars)
}

// FetchPage is Fetch with the content images the rendered page shows
// (textutil.PageImages), for a tool that lists them after the text so the
// agent can fetch the one an answer is in. Local rendering only: the routed
// BrowserFetchFunc seam carries text, and a peer renders text.
func FetchPage(target string, maxChars int) (string, []textutil.PageImage, error) {
	return shared.fetchPage(target, maxChars)
}

// pageImageCap is how many images a page lists.
const pageImageCap = 10

// renderedImages keeps the images of the pages this process rendered most
// recently, by address, for browse_page to list after it reads the page
// through the routed BrowserFetchFunc. The seam carries text, and it stays the
// one way a page is rendered, so a page a peer rendered, or a test's canned
// one, simply has no images rather than being rendered a second time here.
var renderedImages = struct {
	sync.Mutex
	order []string
	by    map[string][]textutil.PageImage
}{by: map[string][]textutil.PageImage{}}

const renderedImagesKept = 32

func noteRenderedImages(target string, images []textutil.PageImage) {
	renderedImages.Lock()
	defer renderedImages.Unlock()
	if _, ok := renderedImages.by[target]; !ok {
		renderedImages.order = append(renderedImages.order, target)
	}
	renderedImages.by[target] = images
	for len(renderedImages.order) > renderedImagesKept {
		delete(renderedImages.by, renderedImages.order[0])
		renderedImages.order = renderedImages.order[1:]
	}
}

// takeRenderedImages returns and forgets the images recorded for target.
func takeRenderedImages(target string) []textutil.PageImage {
	renderedImages.Lock()
	defer renderedImages.Unlock()
	imgs := renderedImages.by[target]
	delete(renderedImages.by, target)
	return imgs
}

// BrowsePageTool fetches a URL using a real headless browser (JavaScript
// executed, cookies handled). A single Chromium process is shared across
// all calls; each call gets an isolated page that is closed when done.
type BrowsePageTool struct {
	once    sync.Once
	browser *rod.Browser
	initErr error
	mu      sync.Mutex
	// windowed: the browser runs in a window on a virtual screen.
	windowed bool
	// networkGuard is the address of the guard a page that may reach this
	// network and the machine gohort runs on goes through (an
	// administrator's), recordGuard the one for a page that may reach this
	// network but not this machine (anyone else's); the launch's own guard
	// keeps to public addresses. See pageContext.
	networkGuard, recordGuard string
}

func (t *BrowsePageTool) Name() string       { return "browse_page" }
func (t *BrowsePageTool) Caps() []Capability { return []Capability{CapNetwork, CapRead} } // headless browser fetch
func (t *BrowsePageTool) Desc() string {
	return "Load a URL in a real browser (JavaScript executed, cookies handled) and return " +
		"the rendered page's readable text. Reach for it as fetch_url's recovery path when " +
		"the simpler tool comes back BLOCKED or USELESS: 403 / captcha challenge page / " +
		"Cloudflare interstitial / JS-required skeleton / empty body: the headless browser " +
		"clears most soft blocks because it executes JS and ships normal browser headers. " +
		"Also right as the FIRST call for sites known to require JS (Reddit, Twitter/X, " +
		"single-page-app news, aggregators, infinite-scroll feeds). " +
		"Slower than fetch_url (5–20s) and burns more tokens, so try fetch_url first when " +
		"the page might be static. Returns up to 10000 characters of extracted text."
}
func (t *BrowsePageTool) Params() map[string]ToolParam {
	return map[string]ToolParam{
		"url": {Type: "string", Description: "The URL to load. Must be http:// or https://."},
	}
}

// launch starts Chromium the first time and stores the result.
func (t *BrowsePageTool) launch() {
	t.once.Do(func() {
		dir := BrowserDir()
		Log("[browser] launching Chromium (first use may download ~150MB to %s)...", dir)

		// Resolve (and optionally download) Chromium into our managed dir.
		b := launcher.NewBrowser()
		b.RootDir = dir
		binPath, err := b.Get()
		if err != nil {
			t.initErr = fmt.Errorf("Chromium download failed: %w", err)
			Log("[browser] download error: %v", t.initErr)
			return
		}

		profileDir := dir + "/profile"
		// Clean up stale SingletonLock from a previous Chromium that
		// crashed or was killed without clean shutdown. The lock is a
		// symlink whose target encodes the previous PID; if the PID is
		// dead the lock is stale and a fresh launch fails with
		// "File exists (17)" until it's removed. Verifying the symlink
		// target is non-trivial across distros — simplest and safest
		// is to remove it unconditionally at our own startup, since
		// only one gohort process owns this profile.
		clearStaleSingleton(profileDir)

		// The browser's only way out (dial_guard.go). Without it Chromium
		// dials whatever a page names, the LAN included.
		guard, gerr := startDialGuard(&dialGuard{})
		if gerr == nil {
			t.networkGuard, gerr = startDialGuard(&dialGuard{allowed: notMetadata})
		}
		if gerr == nil {
			t.recordGuard, gerr = startDialGuard(&dialGuard{allowed: notMetadataNorThisMachine})
		}
		if gerr != nil {
			t.initErr = fmt.Errorf("starting the browser's network guard: %w", gerr)
			Log("[browser] %v", t.initErr)
			return
		}

		// Chromium's own sandbox is what contains a renderer exploit from a
		// page somebody asked the agent to read; without it that exploit runs
		// as the gohort process. It is used whenever it can be: root cannot
		// run it at all, and some container hosts lack the namespaces it
		// needs, which is the one case the fallback below is for.
		windowed := false
		launch := func(noSandbox bool) (string, error) {
			l, w := windowedLauncher(plainLauncher(launcher.New()))
			windowed = w
			return l.
				Bin(binPath).
				NoSandbox(noSandbox).
				Set("disable-gpu").
				Set("disable-dev-shm-usage").
				Proxy("http://"+guard).
				// Chromium never proxies loopback unless told to; told, so
				// 127.0.0.1 meets the guard like any other address.
				Set("proxy-bypass-list", "<-loopback>").
				// WebRTC's UDP would leave without the proxy.
				Set("force-webrtc-ip-handling-policy", "disable_non_proxied_udp").
				UserDataDir(profileDir).
				Launch()
		}
		noSandbox := os.Geteuid() == 0
		u, err := launch(noSandbox)
		if err != nil && !noSandbox {
			Log("[browser] WARNING: Chromium would not start with its sandbox (%v); starting WITHOUT it. A renderer exploit from a browsed page would then run as this process: run gohort where user namespaces are available to keep it.", err)
			clearStaleSingleton(profileDir)
			u, err = launch(true)
		}
		if err != nil {
			t.initErr = fmt.Errorf("Chromium launch failed: %w", err)
			Log("[browser] launch error: %v", t.initErr)
			return
		}
		t.browser = rod.New().ControlURL(u).MustConnect()
		learnIdentity(t.browser)
		t.windowed = windowed
		if windowed {
			Log("[browser] Chromium ready, in a window on a virtual screen")
		} else {
			Log("[browser] Chromium ready")
		}
	})
}

// Timeout scaling for browse_page: every sub-timeout derives from the
// operator-configured HTTPRequestTimeout (the same knob fetch_url and
// other source-hook clients honor, set via --setup → Network Timeouts).
// browse_page does strictly more than fetch_url (launch tab, run JS,
// wait for idle, extract HTML, parse readability), so its budget scales
// up from that base:
//
//	navTimeout       = 2 × HTTPRequestTimeout  (default 30s)
//	idleWait         = HTTPRequestTimeout / 2  (default ~7.5s)
//	totalOuterBudget = 3 × HTTPRequestTimeout  (default 45s)
//
// Operator raising HTTPRequestTimeout (slow networks, complex SPAs)
// stretches browse_page's budgets proportionally without a separate
// knob — and the previous hardcoded 30s/8s/45s line up exactly with the
// 15s default so existing deployments don't shift behavior.
func browsePageNavTimeout() time.Duration {
	return 2 * HTTPRequestTimeout()
}
func browsePageIdleWait() time.Duration {
	return HTTPRequestTimeout() / 2
}
func browsePageTotalBudget() time.Duration {
	return 3 * HTTPRequestTimeout()
}

// browsePageReadWait bounds reading a rendered page (default 5s). Reading
// runs on the page's own thread, so a page whose scripts never let go of it
// answers nothing at all, and without a bound the call waits until the
// outer budget gives up on it.
func browsePageReadWait() time.Duration {
	return HTTPRequestTimeout() / 3
}

// errScriptsHeld is a page that loaded and then could not be read: its
// scripts keep the renderer busy. Rendering it again with scripts off reads
// what the server sent, which for most such pages is the whole article.
var errScriptsHeld = errors.New("the page's scripts kept the browser busy, so it could not be read")

// fetch wraps fetchImpl in an outer-budget guard. The render runs on a
// context the budget ends, so a call stuck in the browser returns and its
// page is closed, rather than leaving a tab spinning a core until the
// process exits; the caller gets a clear error at the budget either way.
//
// It is also the local renderer's own guard. Chromium will render file://,
// loopback and metadata URLs without complaint, and Fetch is exported for
// callers that go around the routed BrowserFetchFunc seam, so the check has
// to live at the one entry every local render passes through.
func (t *BrowsePageTool) fetch(target string, maxChars int) (string, error) {
	text, _, err := t.fetchPage(target, maxChars)
	return text, err
}

// fetchPage is fetch with the rendered page's images.
func (t *BrowsePageTool) fetchPage(target string, maxChars int) (string, []textutil.PageImage, error) {
	return t.fetchPageCtx(context.Background(), target, maxChars)
}

// fetchPageCtx is fetchPage within parent: ended when it is, and carrying
// its peer mark to the log lines below.
func (t *BrowsePageTool) fetchPageCtx(parent context.Context, target string, maxChars int) (string, []textutil.PageImage, error) {
	if err := RefuseHostFor(target, !sourcehooks.NetworkReachIn(parent)); err != nil {
		return "", nil, err
	}
	if err := sourcehooks.RefuseThisMachineFor(parent, target); err != nil {
		return "", nil, err
	}
	budget := browsePageTotalBudget()
	ctx, cancel := context.WithTimeout(parent, budget)
	type result struct {
		text   string
		images []textutil.PageImage
		err    error
	}
	ch := make(chan result, 1)
	go func() {
		// Ended here, not by the caller, which may have gone at the budget.
		defer cancel()
		text, images, err := t.fetchImpl(ctx, target, maxChars)
		if err == nil {
			noteRenderedImages(target, images)
		}
		ch <- result{text: text, images: images, err: err}
	}()
	// The render sends before it cancels, so a finished one is ready on both:
	// its result wins.
	select {
	case r := <-ch:
		return r.text, r.images, r.err
	case <-ctx.Done():
		select {
		case r := <-ch:
			return r.text, r.images, r.err
		default:
		}
		Log("[browse_page] outer budget %v exceeded for %s: the page is closed (page creation / CDP / navigation did not finish)", budget, logTarget(ctx, target))
		return "", nil, fmt.Errorf("browse_page timed out after %v on %s: the browser did not finish the page. Try fetch_url for static content, or wait and retry if this is transient. If every page times out, the gohort process needs a restart.", budget, target)
	}
}

// fetchImpl is the real fetch, bounded by ctx (the outer budget). A page
// that loads and then cannot be read, because its scripts keep the renderer
// busy, is rendered once more with scripts off.
func (t *BrowsePageTool) fetchImpl(ctx context.Context, target string, maxChars int) (string, []textutil.PageImage, error) {
	parsed, err := url.Parse(target)
	if err != nil {
		return "", nil, fmt.Errorf("parsing url: %w", err)
	}

	t.launch()
	if t.initErr != nil {
		return "", nil, t.initErr
	}

	t.mu.Lock()
	b := t.browser
	t.mu.Unlock()

	start := time.Now()
	got, err := renderPage(ctx, b, target, true)
	if errors.Is(err, errScriptsHeld) && ctx.Err() == nil {
		Log("[browse_page] %s: %v after %s; reading it again with scripts off", logTarget(ctx, target), err, time.Since(start).Round(time.Millisecond))
		got, err = renderPage(ctx, b, target, false)
	}
	if errors.Is(err, errBrowserCheck) {
		if t.windowed {
			Log("[browse_page] %s: a browser check did not clear in %s", logTarget(ctx, target), browserCheckWait)
		} else {
			Log("[browse_page] %s: a browser check did not clear in %s; the browser runs headless, and the setting \"Run the agents' browser in a window\" gets past more of these", logTarget(ctx, target), browserCheckWait)
		}
	}
	if err != nil {
		return "", nil, err
	}
	html, base := got.html, got.base
	if base == nil {
		base = parsed
	}
	images := textutil.PageImages(html, base, pageImageCap)

	var title, body string
	article, rerr := readability.FromReader(strings.NewReader(html), parsed)
	if rerr == nil {
		title, body = strings.TrimSpace(article.Title), strings.TrimSpace(article.TextContent)
	}
	text := pageText(title, body, got.visible)
	if text == "" {
		text = stripTags(html)
	}

	if maxChars > 0 && len(text) > maxChars {
		text = text[:maxChars]
		if idx := strings.LastIndexByte(text, ' '); idx > maxChars/2 {
			text = text[:idx]
		}
		text += "..."
	}
	return strings.TrimSpace(text), images, nil
}

// pageText is what browse_page returns of a page: readability's article
// (body, under its title) when it holds the page, and the text the page
// shows when it does not. Readability looks for an article, and a page that
// is not one (a store's product page, a search result, a listing) has it
// guess: on a product page it kept a 540-character block of the page's JSON
// while the page showed the price, the delivery and the stock in 4,000. So
// a pick that is short, and much less than the page shows, gives way to
// what the page shows. "" when there is neither.
func pageText(title, body, visible string) string {
	visible = strings.TrimSpace(collapseBlankLines(visible))
	if body != "" && !(len(body) < articleFloor && len(visible) > 2*len(body)) {
		if title != "" {
			return title + "\n\n" + body
		}
		return body
	}
	if visible == "" {
		if title != "" && body != "" {
			return title + "\n\n" + body
		}
		return body
	}
	if title != "" && !strings.Contains(visible, title) {
		return title + "\n\n" + visible
	}
	return visible
}

// articleFloor is the length under which readability's pick is checked
// against what the page shows: an article that short is likely a fragment.
const articleFloor = 1500

// collapseBlankLines keeps a page's line breaks but no runs of blank lines.
func collapseBlankLines(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r", ""), "\n")
	out := lines[:0]
	blank := false
	for _, l := range lines {
		l = strings.TrimRight(l, " \t")
		if strings.TrimSpace(l) == "" {
			if blank {
				continue
			}
			blank = true
			out = append(out, "")
			continue
		}
		blank = false
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

// rendered is what renderPage read of a page: its HTML, the text it shows
// (what a person sees, scripts and hidden parts left out), and the address
// it ended up at (nil when unknown).
type rendered struct {
	html    string
	visible string
	base    *url.URL
}

// pageContext is a throwaway browser context for one page (no cookies or
// storage carried between users of the one shared profile): through the
// network guard when ctx may reach this network and the machine gohort runs
// on (sourcehooks.WithThisMachineReach), the record guard when it may reach
// this network only (sourcehooks.WithNetworkReach), else the launch's
// public-only guard.
func (t *BrowsePageTool) pageContext(ctx context.Context, b *rod.Browser) (*rod.Browser, error) {
	guard := t.guardFor(ctx)
	if guard == "" {
		return b.Incognito()
	}
	res, err := proto.TargetCreateBrowserContext{ProxyServer: "http://" + guard, ProxyBypassList: "<-loopback>"}.Call(b)
	if err != nil {
		return nil, err
	}
	inc := *b
	inc.BrowserContextID = res.BrowserContextID
	return &inc, nil
}

// guardFor is the guard a page under ctx goes through, "" for the launch's
// public-only one (pageContext).
func (t *BrowsePageTool) guardFor(ctx context.Context) string {
	switch {
	case !sourcehooks.NetworkReachIn(ctx):
		return ""
	case sourcehooks.ThisMachineReachIn(ctx):
		return t.networkGuard
	}
	return t.recordGuard
}

// renderPage loads target in a throwaway browser context and returns what
// it read. scripts
// false renders with JavaScript off, which reads what the server sent.
//
// Its own context each time: one profile is shared by every user of this
// server, and a page visited for one must not see the cookies or storage
// another left behind. And a new one for the scripts-off try, because a
// page of the same site in the same context can share the busy renderer.
// Closing the context ends its renderer, busy or not.
func renderPage(ctx context.Context, b *rod.Browser, target string, scripts bool) (rendered, error) {
	inc, err := shared.pageContext(ctx, b)
	if err != nil {
		return rendered{}, fmt.Errorf("creating browser context: %w", err)
	}
	defer inc.Close()
	opened, err := inc.Page(proto.TargetCreateTarget{})
	if err != nil {
		return rendered{}, fmt.Errorf("creating browser page: %w", err)
	}
	page := opened.Context(ctx)

	if err := presentAs(page); err != nil {
		return rendered{}, fmt.Errorf("setting up the page: %w", err)
	}
	if !scripts {
		if err := (proto.EmulationSetScriptExecutionDisabled{Value: true}).Call(page); err != nil {
			return rendered{}, fmt.Errorf("turning scripts off: %w", err)
		}
	}

	navErr := rod.Try(func() {
		page.Timeout(browsePageNavTimeout()).MustNavigate(target)
		// Wait for network to settle; ignore timeout — get whatever rendered so far.
		_ = page.Timeout(browsePageIdleWait()).WaitIdle(500 * time.Millisecond)
	})
	if navErr != nil {
		// rod.Try returns *TryError, whose .Error() formats with
		// the full debug.Stack baked in — noisy in logs and useless
		// to the LLM. Unwrap to the underlying panic value (a
		// rod.NavigationError or similar) and report that cleanly.
		msg := navErr.Error()
		if te, ok := navErr.(*rod.TryError); ok {
			if inner, isErr := te.Value.(error); isErr {
				msg = inner.Error()
			} else {
				msg = fmt.Sprintf("%v", te.Value)
			}
		}
		return rendered{}, fmt.Errorf("navigation failed: %s", msg)
	}
	// A page with scripts off cannot get past a browser check, so only a
	// render with them on waits for one.
	if scripts {
		if err := waitOutCheck(ctx, page); err != nil {
			return rendered{}, err
		}
	}

	html, err := page.Timeout(browsePageReadWait()).HTML()
	if err != nil {
		if scripts && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return rendered{}, errScriptsHeld
		}
		return rendered{}, fmt.Errorf("getting rendered HTML: %w", err)
	}
	// The address the page ended up at: a redirect moves where a relative
	// image src points.
	var base *url.URL
	if info, ierr := page.Timeout(browsePageReadWait()).Info(); ierr == nil && info != nil {
		if u, perr := url.Parse(info.URL); perr == nil && u.Host != "" {
			base = u
		}
	}
	// The text it shows. A page that cannot say is read from its HTML alone.
	visible, _ := shownText(page)
	return rendered{html: html, visible: visible, base: base}, nil
}

// FetchPageImage renders pageURL in the headless browser and returns the
// bytes of the page's representative image (og:image / twitter:image, else
// the first <img>), fetched THROUGH the browser so referer-based hotlink
// protection — which blocks a plain downloader — is bypassed. find_image
// uses it as an escalation: when a result whose page mentions the subject has
// a cheap/blocked image the vision pass rejected, render the page to pull the
// real image and re-score. Returns an error (the caller falls through) on any
// failure — never fatal.
func FetchPageImage(pageURL string) ([]byte, error) { return shared.fetchImage(pageURL) }

func (t *BrowsePageTool) fetchImage(pageURL string) ([]byte, error) {
	t.launch()
	if t.initErr != nil {
		return nil, t.initErr
	}
	t.mu.Lock()
	b := t.browser
	t.mu.Unlock()

	type result struct {
		data []byte
		err  error
	}
	// Ended at the budget, so a call stuck in the browser returns and the
	// context (and its renderer) is closed instead of left running.
	ctx, cancel := context.WithTimeout(context.Background(), browsePageTotalBudget())
	ch := make(chan result, 1)
	go func() {
		defer cancel()
		var data []byte
		var noImg bool
		err := rod.Try(func() {
			// A throwaway context, as renderPage's: the profile is shared by
			// every user, and a page opened for one must not carry the
			// cookies another left behind. Closing it closes its page.
			inc := b.MustIncognito()
			defer inc.Close()
			page := inc.MustPage().Context(ctx)
			if err := presentAs(page); err != nil {
				panic(err)
			}
			page.Timeout(browsePageNavTimeout()).MustNavigate(pageURL)
			_ = page.Timeout(browsePageIdleWait()).WaitIdle(500 * time.Millisecond)
			_ = waitOutCheck(ctx, page)
			// Prefer the social-share meta image (the page's canonical
			// representative image); otherwise take the LARGEST rendered <img>
			// (skipping icons/sprites), honoring lazy-load attrs + srcset.
			obj, eerr := page.Eval(`() => {
				var m = document.querySelector('meta[property="og:image"], meta[property="og:image:url"], meta[name="twitter:image"], meta[name="twitter:image:src"], link[rel="image_src"]');
				if (m) { var c = m.getAttribute('content') || m.getAttribute('href'); if (c) return c; }
				var best = '', bestArea = 0, imgs = document.querySelectorAll('img');
				for (var i = 0; i < imgs.length; i++) {
					var im = imgs[i];
					var w = im.naturalWidth || im.width || 0, h = im.naturalHeight || im.height || 0;
					if (w < 200 || h < 150) continue;
					var src = im.currentSrc || im.src || im.getAttribute('data-src') || im.getAttribute('data-original') || '';
					if (!src) continue;
					var area = w * h;
					if (area > bestArea) { bestArea = area; best = src; }
				}
				return best;
			}`)
			if eerr != nil {
				panic(eerr)
			}
			imgURL := obj.Value.Str()
			if imgURL == "" {
				noImg = true // normal outcome (no extractable image) — not a panic
				return
			}
			d, gerr := page.GetResource(imgURL)
			if gerr != nil {
				panic(gerr)
			}
			data = d
		})
		if err == nil && noImg {
			err = fmt.Errorf("no extractable image on page")
		}
		ch <- result{data: data, err: err}
	}()
	finish := func(r result) ([]byte, error) {
		if r.err != nil {
			// rod.Try bakes a debug.Stack into *TryError.Error(); unwrap to
			// the underlying value so the log line is a clean one-liner, not
			// a goroutine dump.
			msg := r.err.Error()
			if te, ok := r.err.(*rod.TryError); ok {
				if inner, isErr := te.Value.(error); isErr {
					msg = inner.Error()
				} else {
					msg = fmt.Sprintf("%v", te.Value)
				}
			}
			return nil, fmt.Errorf("browser image fetch: %s", msg)
		}
		if len(r.data) == 0 {
			return nil, fmt.Errorf("browser image fetch returned no data")
		}
		return r.data, nil
	}
	select {
	case r := <-ch:
		return finish(r)
	case <-ctx.Done():
		// The fetch sends before it cancels: a finished one is not a timeout.
		select {
		case r := <-ch:
			return finish(r)
		default:
		}
		return nil, fmt.Errorf("browser image fetch timed out after %v on %s", browsePageTotalBudget(), pageURL)
	}
}

func (t *BrowsePageTool) IsInternetTool() bool { return true }

func (t *BrowsePageTool) Run(args map[string]any) (string, error) {
	return t.runImpl(args, nil)
}

// RunWithSession is the session-aware entry point. The session is what makes
// the tool-claim note possible: it carries the set of tools resolved for THIS
// caller this turn, which is the only honest source for "something here
// already serves that host" — a claim built from anywhere else could name a
// tool this agent may not call.
func (t *BrowsePageTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	return t.runImpl(args, sess)
}

func (t *BrowsePageTool) runImpl(args map[string]any, sess *ToolSession) (string, error) {
	target := StringArg(args, "url")
	if target == "" {
		return "", fmt.Errorf("url is required")
	}
	parsed, err := url.Parse(target)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("url must be http:// or https://%s", SameOriginURLHint(target))
	}
	// A secret never travels in a URL the model wrote: refuse it before
	// anything is sent.
	if why := textutil.URLSecretReason(target); why != "" {
		return "", fmt.Errorf("refused: this URL carries %s. Secrets are never passed in tool arguments: use the credential's own fetch_url_<name> tool (check_credential shows which exist), which attaches the key server-side. Nothing was sent", why)
	}
	// fetch_url's reach: this network as well as the internet, never a
	// metadata address, and public addresses only on a turn for a person
	// outside gohort. The same code as the sandbox hook and the peer endpoint.
	if err := RefuseHostFor(target, sess.ForOutsideParty()); err != nil {
		return "", err
	}

	// Through the routed variable, not t.fetch: that is what lets an operator
	// point page rendering at a peer and have the LLM-callable tool follow
	// along with everything else. Rendered here, the page's images were
	// recorded as it rendered (renderedImages) and are listed after the text,
	// so an answer that is IN an image can be fetched and looked at; a page a
	// peer rendered has none.
	takeRenderedImages(target) // a stale record must not stand in for this render's
	text, err := BrowseFor(sess.FetchContext(), target, 10000)
	if err != nil {
		return "", err
	}
	images := takeRenderedImages(target)
	claim := ToolClaimNote(sess, target)
	imagesNote := textutil.PageImagesNote(images, textutil.ImageLookHint(sess.HasTool))
	if text == "" {
		return "Page loaded but no readable text could be extracted." + imagesNote + claim, nil
	}
	// A rendered page that came back as a consent banner is a failed read that
	// looks like a successful one. Say so in the result, where the model reads
	// it, rather than leaving it to infer a shortfall from a character count.
	lead := ""
	if note := LowYieldNote(text); note != "" {
		lead = "[Heads up: " + note + ".]\n\n"
		Debug("[browse_page] low-yield result for %s: %s", target, note)
	}
	Debug("[browse_page] %s → %d chars", target, len(text))
	return fmt.Sprintf("%sFetched %s via browser (%d chars):\n\n%s%s%s", lead, target, len(text), text, imagesNote, claim), nil
}

// stripTags removes all HTML tags and collapses whitespace — minimal fallback
// when Readability cannot identify an article structure.
func stripTags(html string) string {
	var b strings.Builder
	inTag := false
	for _, r := range html {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
			b.WriteRune(' ')
		case !inTag:
			b.WriteRune(r)
		}
	}
	parts := strings.Fields(b.String())
	return strings.Join(parts, " ")
}
