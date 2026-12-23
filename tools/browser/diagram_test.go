package browser

import (
	"strings"
	"testing"
)

// A bare SVG gets a white page around it; HTML is drawn as written; a measured
// size is kept between the floor and the cap.
func TestADiagramIsDrawnAsAPage(t *testing.T) {
	if d := diagramDocument("  <svg width='10'></svg>"); !strings.HasPrefix(d, "<!DOCTYPE html>") || !strings.Contains(d, "<svg width='10'></svg>") {
		t.Errorf("svg: %q", d)
	}
	if d := diagramDocument(`<?xml version="1.0"?><svg></svg>`); !strings.Contains(d, "background:#fff") {
		t.Errorf("svg with a header: %q", d)
	}
	if d := diagramDocument("<html><body>hi</body></html>"); d != "<html><body>hi</body></html>" {
		t.Errorf("html: %q", d)
	}
	for _, c := range []struct{ w, h, ww, wh int }{{10, 10, 64, 32}, {800, 600, 800, 600}, {9000, 9000, diagramMaxWidth, diagramMaxHeight}} {
		if w, h := clampDiagram(c.w, c.h); w != c.ww || h != c.wh {
			t.Errorf("%dx%d: %dx%d", c.w, c.h, w, h)
		}
	}
	for markup, want := range map[string]bool{"<p>text</p>": false, "<SVG></SVG>": true, "<div><canvas></canvas></div>": true} {
		if HasDrawings(markup) != want {
			t.Errorf("%q has drawings: %v", markup, !want)
		}
	}
	if _, err := RenderDiagram(t.Context(), "  "); err == nil {
		t.Error("an empty diagram was drawn")
	}
}

// An SVG sized only by its viewBox gets that size, scaled up when small; one
// that names its width is left alone, and one with neither gets a default.
func TestAnUnsizedSVGGetsItsViewBoxSize(t *testing.T) {
	for in, want := range map[string]string{
		`<svg viewBox="0 0 800 400"><rect/></svg>`:                `<svg width="800" height="400" viewBox="0 0 800 400"><rect/></svg>`,
		`<svg viewBox="0 0 200 80"><rect/></svg>`:                 `<svg width="600" height="240" viewBox="0 0 200 80"><rect/></svg>`,
		`<svg xmlns="x" viewBox='0,0,1000,500'></svg>`:            `<svg width="1000" height="500" xmlns="x" viewBox='0,0,1000,500'></svg>`,
		`<svg width="120" height="60" viewBox="0 0 10 10"></svg>`: `<svg width="120" height="60" viewBox="0 0 10 10"></svg>`,
		`<svg><circle r="4"/></svg>`:                              `<svg width="800" height="500"><circle r="4"/></svg>`,
		`<?xml version="1.0"?><svg viewBox="0 0 900 300"></svg>`:  `<?xml version="1.0"?><svg width="900" height="300" viewBox="0 0 900 300"></svg>`,
	} {
		if got := sizedSVG(in); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
	}
	// The rect's own width inside is not the svg's.
	if got := sizedSVG(`<svg viewBox="0 0 700 100"><rect width="5"/></svg>`); !strings.HasPrefix(got, `<svg width="700" height="100"`) {
		t.Errorf("a width inside the drawing was read as the svg's: %s", got)
	}
}
