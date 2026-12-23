package browser

// Drawings as pictures. An agent draws a diagram as HTML or SVG, and a page
// that takes pictures (a guide) takes raster images only: SVG can carry
// script. Both calls here draw in the shared browser with every network
// request refused: RenderDiagram hands back a PNG of one diagram, cut to its
// size, and FlattenDrawings hands back a whole page with each of its drawings
// turned into a PNG picture in place.

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

const (
	diagramMaxWidth  = 1600
	diagramMaxHeight = 2400
	diagramWait      = 20 * time.Second
)

// diagramDocument is the markup as a page: a bare <svg> gets a white page
// around it, and a size when it names none; anything else is taken as HTML
// as written.
func diagramDocument(markup string) string {
	m := strings.TrimSpace(markup)
	lower := strings.ToLower(m)
	if strings.HasPrefix(lower, "<svg") || (strings.HasPrefix(lower, "<?xml") && strings.Contains(lower, "<svg")) {
		return `<!DOCTYPE html><html><head><meta charset="utf-8"><style>html,body{margin:0;background:#fff}body{display:inline-block;padding:16px}</style></head><body>` + sizedSVG(m) + `</body></html>`
	}
	return m
}

// svgViewBox reads an <svg> tag's viewBox width and height.
var svgViewBox = regexp.MustCompile(`(?i)\sviewBox\s*=\s*["']\s*[-\d.]+[\s,]+[-\d.]+[\s,]+([\d.]+)[\s,]+([\d.]+)\s*["']`)

// svgWidthAttr finds a width attribute in an <svg> tag.
var svgWidthAttr = regexp.MustCompile(`(?i)\swidth\s*=`)

// sizedSVG gives an <svg> that names no width the size of its viewBox,
// scaled up to at least 600 wide, or 800 by 500 with no viewBox either. An
// SVG sized only by its viewBox (the usual way one is written) took the
// width of a page that shrinks to fit it, which is none, and came out as a
// blank strip.
func sizedSVG(m string) string {
	start := strings.Index(strings.ToLower(m), "<svg")
	if start < 0 {
		return m
	}
	end := strings.Index(m[start:], ">")
	if end < 0 {
		return m
	}
	tag := m[start : start+end]
	if svgWidthAttr.MatchString(tag) {
		return m
	}
	w, h := 800.0, 500.0
	if vb := svgViewBox.FindStringSubmatch(tag); vb != nil {
		vw, errW := strconv.ParseFloat(vb[1], 64)
		vh, errH := strconv.ParseFloat(vb[2], 64)
		if errW == nil && errH == nil && vw > 0 && vh > 0 {
			w, h = vw, vh
			if w < 600 {
				w, h = 600, vh*600/vw
			}
		}
	}
	at := start + len("<svg")
	return m[:at] + fmt.Sprintf(` width="%d" height="%d"`, int(w), int(h)) + m[at:]
}

// RenderDiagram draws HTML or SVG and returns a PNG of it, no larger than
// 1600 by 2400. Nothing it names from outside loads: the markup has to carry
// everything it draws.
func RenderDiagram(ctx context.Context, markup string) ([]byte, error) {
	if strings.TrimSpace(markup) == "" {
		return nil, fmt.Errorf("the diagram is empty")
	}
	b, err := sharedBrowser()
	if err != nil {
		return nil, err
	}
	page, done, err := sealedPage(ctx, b)
	if err != nil {
		return nil, err
	}
	defer done()
	_ = page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{Width: 1200, Height: 800, DeviceScaleFactor: 1})
	if err := page.SetDocumentContent(diagramDocument(markup)); err != nil {
		return nil, fmt.Errorf("drawing the diagram: %w", err)
	}
	_ = page.Timeout(3 * time.Second).WaitIdle(300 * time.Millisecond)
	// Measured by what is drawn, not by the page: a page's body is as wide
	// and tall as the window, so every diagram came out 1200 by 800.
	size, err := page.Eval(`() => { let w = 0, h = 0; const root = document.body || document.documentElement; for (const e of root.querySelectorAll('*')) { const r = e.getBoundingClientRect(); if (r.width > 0 && r.height > 0) { w = Math.max(w, r.right); h = Math.max(h, r.bottom); } } return [Math.ceil(w) + 16, Math.ceil(h) + 16]; }`)
	if err != nil {
		return nil, fmt.Errorf("measuring the diagram: %w", err)
	}
	w, h := clampDiagram(size.Value.Get("0").Int(), size.Value.Get("1").Int())
	_ = page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{Width: w, Height: h, DeviceScaleFactor: 1})
	png, err := page.Screenshot(false, &proto.PageCaptureScreenshot{Format: proto.PageCaptureScreenshotFormatPng,
		Clip: &proto.PageViewport{X: 0, Y: 0, Width: float64(w), Height: float64(h), Scale: 1}})
	if err != nil {
		return nil, fmt.Errorf("taking the picture: %w", err)
	}
	return png, nil
}

// clampDiagram keeps a measured size between a small floor and the cap.
func clampDiagram(w, h int) (int, int) {
	clamp := func(v, lo, hi int) int {
		if v < lo {
			return lo
		}
		if v > hi {
			return hi
		}
		return v
	}
	return clamp(w, 64, diagramMaxWidth), clamp(h, 32, diagramMaxHeight)
}

// sharedBrowser is the one launched browser, launching it if need be.
func sharedBrowser() (*rod.Browser, error) {
	shared.launch()
	if shared.initErr != nil {
		return nil, shared.initErr
	}
	shared.mu.Lock()
	b := shared.browser
	shared.mu.Unlock()
	if b == nil {
		return nil, fmt.Errorf("browser unavailable")
	}
	return b, nil
}

// sealedPage is a fresh incognito page with every request refused and a time
// limit, and the call that closes it.
func sealedPage(ctx context.Context, b *rod.Browser) (*rod.Page, func(), error) {
	inc, err := b.Incognito()
	if err != nil {
		return nil, nil, fmt.Errorf("creating browser context: %w", err)
	}
	opened, err := inc.Page(proto.TargetCreateTarget{})
	if err != nil {
		inc.Close()
		return nil, nil, fmt.Errorf("creating browser page: %w", err)
	}
	cctx, cancel := context.WithTimeout(ctx, diagramWait)
	page := opened.Context(cctx)
	router := page.HijackRequests()
	router.MustAdd("*", func(h *rod.Hijack) { h.Response.Fail(proto.NetworkErrorReasonBlockedByClient) })
	go router.Run()
	return page, func() {
		_ = router.Stop()
		cancel()
		_ = opened.Close()
		inc.Close()
	}, nil
}

// HasDrawings reports whether a page holds anything FlattenDrawings turns
// into a picture, so a page of text needs no browser.
func HasDrawings(html string) bool {
	lower := strings.ToLower(html)
	return strings.Contains(lower, "<svg") || strings.Contains(lower, "<canvas")
}

// FlattenDrawings loads a page with every request refused, lets its scripts
// draw, and returns its HTML with each canvas and each outermost SVG replaced
// by a PNG picture of what it shows. An SVG is drawn with its styles taken
// from the page, since a class rule does not travel with it. What cannot be
// turned into a picture is left as it was.
func FlattenDrawings(ctx context.Context, html string) (string, error) {
	b, err := sharedBrowser()
	if err != nil {
		return "", err
	}
	page, done, err := sealedPage(ctx, b)
	if err != nil {
		return "", err
	}
	defer done()
	_ = page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{Width: 1200, Height: 800, DeviceScaleFactor: 1})
	if err := page.SetDocumentContent(html); err != nil {
		return "", fmt.Errorf("loading the page: %w", err)
	}
	_ = page.Timeout(3 * time.Second).WaitIdle(300 * time.Millisecond)
	out, err := page.Eval(flattenScript)
	if err != nil {
		return "", fmt.Errorf("turning its drawings into pictures: %w", err)
	}
	return out.Value.Str(), nil
}

// flattenScript does FlattenDrawings's work in the page.
const flattenScript = `async () => {
  const pic = (src, alt) => { const i = document.createElement('img'); i.src = src; i.alt = alt; return i; };
  for (const c of Array.from(document.querySelectorAll('canvas'))) {
    try { if (c.width && c.height) c.replaceWith(pic(c.toDataURL('image/png'), c.getAttribute('aria-label') || c.title || 'Chart')); } catch (e) {}
  }
  const props = ['fill', 'stroke', 'stroke-width', 'stroke-dasharray', 'stroke-linecap', 'opacity', 'fill-opacity', 'stroke-opacity', 'font-size', 'font-family', 'font-weight', 'font-style', 'text-anchor', 'dominant-baseline', 'visibility'];
  const outer = Array.from(document.querySelectorAll('svg')).filter(s => !(s.parentElement && s.parentElement.closest('svg')));
  for (const s of outer) {
    try {
      const r = s.getBoundingClientRect();
      const w = Math.ceil(r.width) || 300, h = Math.ceil(r.height) || 150;
      const c = s.cloneNode(true);
      const from = [s].concat(Array.from(s.querySelectorAll('*'))), to = [c].concat(Array.from(c.querySelectorAll('*')));
      from.forEach((el, i) => { const cs = getComputedStyle(el); to[i].setAttribute('style', props.map(p => p + ':' + cs.getPropertyValue(p)).join(';')); });
      c.setAttribute('xmlns', 'http://www.w3.org/2000/svg');
      c.setAttribute('width', w);
      c.setAttribute('height', h);
      const img = new Image();
      img.src = 'data:image/svg+xml;charset=utf-8,' + encodeURIComponent(new XMLSerializer().serializeToString(c));
      await img.decode();
      const cv = document.createElement('canvas');
      cv.width = w * 2;
      cv.height = h * 2;
      const g = cv.getContext('2d');
      g.fillStyle = '#fff';
      g.fillRect(0, 0, cv.width, cv.height);
      g.drawImage(img, 0, 0, cv.width, cv.height);
      const t = s.querySelector('title');
      s.replaceWith(pic(cv.toDataURL('image/png'), s.getAttribute('aria-label') || (t ? t.textContent.trim() : '') || 'Diagram'));
    } catch (e) {}
  }
  return '<!DOCTYPE html>' + document.documentElement.outerHTML;
}`
