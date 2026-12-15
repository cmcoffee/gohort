package browser

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/media"
)

func init() { RegisterChatTool(&ScreenshotPageTool{}) }

// ScreenshotPageTool captures a PNG of a rendered web page using the same
// headless Chromium that powers BrowsePageTool. The screenshot is appended
// to the calling session's image queue so the chat / phantom delivery
// layer can attach it to the user-visible response. Returns a status string
// describing what was captured.
type ScreenshotPageTool struct{}

func (t *ScreenshotPageTool) Name() string { return "screenshot_page" }

func (t *ScreenshotPageTool) Caps() []Capability {
	return []Capability{CapNetwork, CapRead}
}

func (t *ScreenshotPageTool) Desc() string {
	return "Capture a PNG screenshot of a web page using a real headless browser. " +
		"Use when the user asks to see, view, show, or screenshot a page, or when the answer is in " +
		"what the page SHOWS rather than its text (a chart drawn on the page, a layout, text set as an image), " +
		"which text extraction (browse_page / fetch_url) loses. The capture is shown to you so you can read it. " +
		"For one particular image on a page, fetching that image (the page text lists them) is sharper. " +
		"Set full_page=true to capture the entire scrollable page; otherwise just " +
		"the visible viewport. The screenshot is delivered as an attachment alongside " +
		"any text response. Slower than text fetches (5–25s). Larger pages may produce " +
		"multi-MB images: capped at 4 MB; oversized captures fail with a clear error."
}

func (t *ScreenshotPageTool) Params() map[string]ToolParam {
	return map[string]ToolParam{
		"url":       {Type: "string", Description: "The URL to screenshot. Must be http:// or https://."},
		"full_page": {Type: "boolean", Description: "If true, capture the full scrollable page; if false (default), capture just the viewport at the configured size."},
	}
}

// IsInternetTool ensures private-mode chat hides this tool — it makes
// outbound HTTP requests just like browse_page.
func (t *ScreenshotPageTool) IsInternetTool() bool { return true }

// Run is the no-session fallback. Without a session there's nowhere to
// hand the screenshot to, so the tool refuses rather than silently
// dropping the bytes.
func (t *ScreenshotPageTool) Run(args map[string]any) (string, error) {
	return "", fmt.Errorf("screenshot_page requires a session capable of carrying image attachments")
}

const screenshotMaxBytes = 4 * 1024 * 1024 // 4 MB cap; multi-MB pages are rare but possible

// RunWithSession captures the screenshot and appends it to sess.Images
// (base64-encoded) so the calling app's delivery layer can attach it.
func (t *ScreenshotPageTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	if sess == nil {
		return "", fmt.Errorf("screenshot_page requires a session capable of carrying image attachments")
	}
	target := StringArg(args, "url")
	if target == "" {
		return "", fmt.Errorf("url is required")
	}
	fullPage := false
	if v, ok := args["full_page"].(bool); ok {
		fullPage = v
	}
	parsed, err := url.Parse(target)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", fmt.Errorf("url must be http:// or https://")
	}
	// SSRF guard — same rules as fetch_url and browse_page.
	if host := parsed.Hostname(); host != "" {
		if ip := net.ParseIP(host); ip != nil {
			if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
				return "", fmt.Errorf("refusing to fetch non-public host: %s", host)
			}
		}
		lower := strings.ToLower(host)
		if lower == "localhost" || strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".internal") {
			return "", fmt.Errorf("refusing to fetch non-public host: %s", host)
		}
	}

	// Reuse the BrowsePageTool singleton's launched browser — no second
	// Chromium process, no second download.
	shared.launch()
	if shared.initErr != nil {
		return "", shared.initErr
	}
	shared.mu.Lock()
	b := shared.browser
	shared.mu.Unlock()
	if b == nil {
		return "", fmt.Errorf("browser unavailable")
	}

	// A throwaway context per call, as in fetchImpl: no cookies or storage
	// carried between users of the one shared profile.
	inc, err := b.Incognito()
	if err != nil {
		return "", fmt.Errorf("creating browser context: %w", err)
	}
	defer inc.Close()
	page, err := inc.Page(proto.TargetCreateTarget{})
	if err != nil {
		return "", fmt.Errorf("creating browser page: %w", err)
	}
	defer page.MustClose()

	if err := presentAs(page); err != nil {
		return "", fmt.Errorf("setting up the page: %w", err)
	}
	// Default viewport reasonable for vision models — wide enough to look
	// like a desktop page without producing 4K screenshots that swamp
	// token budgets.
	_ = page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
		Width:             1280,
		Height:            800,
		DeviceScaleFactor: 1,
	})

	navErr := rod.Try(func() {
		page.Timeout(30 * time.Second).MustNavigate(target)
		_ = page.Timeout(8 * time.Second).WaitIdle(500 * time.Millisecond)
	})
	if navErr != nil {
		return "", fmt.Errorf("navigation failed: %w", navErr)
	}
	// A check that does not clear is still pictured: the picture shows it.
	_ = waitOutCheck(context.Background(), page)

	var data []byte
	captureErr := rod.Try(func() {
		if fullPage {
			data = page.MustScreenshotFullPage()
		} else {
			data = page.MustScreenshot()
		}
	})
	if captureErr != nil {
		return "", fmt.Errorf("screenshot failed: %w", captureErr)
	}
	if len(data) == 0 {
		return "", fmt.Errorf("screenshot returned 0 bytes")
	}
	if len(data) > screenshotMaxBytes {
		return "", fmt.Errorf("screenshot too large: %d bytes (cap %d). Try full_page=false or a different URL", len(data), screenshotMaxBytes)
	}

	// Reject obviously-blank captures rather than attaching them. A solid
	// black or solid white image typically means: DRM blocked the video
	// element (canvas comes back black), the page hadn't finished
	// rendering when we shot, an extension or cookie banner overlay
	// blanked the viewport, or the navigation never landed. Returning an
	// error gives the LLM clear feedback so it can tell the user instead
	// of confidently sending a broken image.
	if blank, reason := screenshotLooksBlank(data); blank {
		return "", fmt.Errorf("screenshot came back blank (%s): page may be DRM-protected, login-walled, or still loading. Not attaching", reason)
	}

	// Save to the session workspace and return the path. NO auto-
	// attach; the LLM calls workspace(action="attach", path=...,
	// cleanup=true) when ready to deliver — same pattern as
	// find_image / fetch_image / generate_image / download_video.
	wsDir, err := EnsureSessionWorkspace(sess)
	if err != nil {
		return "", fmt.Errorf("session workspace unavailable: %w", err)
	}
	name := "screenshot-" + strconv.FormatInt(time.Now().UnixNano(), 36) + ".png"
	savePath := filepath.Join(wsDir, name)
	if err := os.MkdirAll(filepath.Dir(savePath), 0700); err != nil {
		return "", fmt.Errorf("create parent dir: %w", err)
	}
	if err := os.WriteFile(savePath, data, 0600); err != nil {
		return "", fmt.Errorf("save screenshot: %w", err)
	}

	mode := "viewport"
	if fullPage {
		mode = "full page"
	}
	Debug("[screenshot_page] %s (%s) → %s (%d bytes)", target, mode, name, len(data))
	send := ""
	if sess.HasTool("workspace") {
		send = fmt.Sprintf(" If the user asked you to SEND / SHARE the screenshot, call workspace(action=\"attach\", path=%q, cleanup=true) to deliver it; if they only want what is on the page, do not.", name)
	}
	// Shown to the model, so a question about what the page SHOWS (a chart,
	// a layout, text drawn as an image) is answered from the picture. It
	// used to say "answer from context" with nothing in context: the model
	// never saw what it captured and described the page from imagination.
	// A model that does not read images gets a description in its place,
	// written by one that does (the image gate, core/llm.go).
	if sess.LLM != nil {
		sess.AppendViewImageAs(data, fmt.Sprintf("the %s screenshot of %s", mode, target))
		return fmt.Sprintf("Captured a %s screenshot of %s, stored at %q (%d bytes). LOOK AT IT: the picture is included with this result so you can read the page from it on this round. Answer only from what you can see in it; what is cut off or unreadable, say so.%s",
			mode, target, name, len(data), send), nil
	}
	read := " You cannot read it from here: say what you can verify, and do not describe what the page probably shows."
	if sess.HasTool("workspace") {
		read = fmt.Sprintf(" To read it, call workspace(action=\"view_image\", path=%q) and answer from what that returns, not from what the page probably shows.", name)
	}
	return fmt.Sprintf("Captured a %s screenshot of %s, stored at %q (%d bytes). It is not in front of you.%s%s",
		mode, target, name, len(data), read, send), nil
}

// screenshotLooksBlank samples pixels from the captured PNG and reports
// whether the image is essentially a solid color — the common shape for
// failed captures (DRM-blocked canvas → black, JS skeleton → white,
// loading spinner over a uniform background → near-uniform). Sample is a
// 12×12 grid across the image; a blank verdict requires *both* extreme
// mean brightness AND very low variance, so genuine dark/light photos
// (a starfield, a snowfield) don't false-positive.
//
// Returns (true, reason) when the capture should be rejected. Returns
// (false, "") when the image looks plausibly populated.
func screenshotLooksBlank(data []byte) (bool, string) {
	const minBytes = 4096 // anything smaller is almost certainly solid color
	if len(data) < minBytes {
		return true, fmt.Sprintf("only %d bytes", len(data))
	}
	// Bounded: the capture is of a page somebody else wrote, and a page can
	// be made enormous. One too large to decode safely is left alone, the same
	// answer as an undecodable one below: a capture that size is not blank.
	if cfg, err := png.DecodeConfig(bytes.NewReader(data)); err == nil {
		if derr := media.CheckImageDimensions(cfg.Width, cfg.Height); derr != nil {
			return false, ""
		}
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		// Couldn't decode — leave it for the caller; the byte count
		// already passed the floor check.
		return false, ""
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w < 16 || h < 16 {
		return true, fmt.Sprintf("image too small: %dx%d", w, h)
	}

	const grid = 12
	var sum, sumSq float64
	n := 0
	for gy := 0; gy < grid; gy++ {
		for gx := 0; gx < grid; gx++ {
			x := bounds.Min.X + gx*w/grid
			y := bounds.Min.Y + gy*h/grid
			r, g, b, _ := img.At(x, y).RGBA()
			// 16-bit channels → 0–255 grayscale (luma-ish; avg good enough).
			gray := float64(r+g+b) / 3 / 256
			sum += gray
			sumSq += gray * gray
			n++
		}
	}
	mean := sum / float64(n)
	variance := sumSq/float64(n) - mean*mean
	if variance < 0 {
		variance = 0
	}
	stddev := math.Sqrt(variance)

	// Reject only when the image is BOTH near-uniform AND extreme.
	// Threshold tuning: a real photo of a black cat in a coal mine still
	// has stddev > 5; a DRM-blanked canvas has stddev ≈ 0.
	const stddevFloor = 5.0
	if mean < 10 && stddev < stddevFloor {
		return true, fmt.Sprintf("near-uniform black (mean=%.1f stddev=%.1f)", mean, stddev)
	}
	if mean > 245 && stddev < stddevFloor {
		return true, fmt.Sprintf("near-uniform white (mean=%.1f stddev=%.1f)", mean, stddev)
	}
	if stddev < 1.5 {
		return true, fmt.Sprintf("flat color (mean=%.1f stddev=%.1f)", mean, stddev)
	}
	return false, ""
}
