package ui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A nav entry with an icon reaches the page's config with it, so the runtime
// draws it at the bar's end; one without carries no icon.
func TestANavIconReachesThePage(t *testing.T) {
	b := httptest.NewRecorder()
	p := Page{Title: "t", Nav: []NavLink{{Label: "Records", URL: "r"}, {Label: "Settings...", URL: "s", Icon: "settings"}}}
	if err := p.Render(b); err != nil {
		t.Fatal(err)
	}
	out := b.Body.String()
	if !strings.Contains(out, `{"label":"Settings...","url":"s","icon":"settings"}`) {
		t.Errorf("the icon entry is not in the page's config:\n%s", out)
	}
	if !strings.Contains(out, `{"label":"Records","url":"r"}`) {
		t.Errorf("a plain entry gained fields:\n%s", out)
	}
}

// A viewer the host marks for the static cut fade gets a page that says so,
// and the stylesheet moves every fade, inline ones included, off its scroll
// timeline there. Any other viewer, and a page drawn for nobody in particular,
// keeps the scroll-timeline fade.
func TestAMarkedViewerGetsTheStaticCutFade(t *testing.T) {
	defer RegisterStaticCutFade(nil)
	draw := func(p Page) string {
		b := httptest.NewRecorder()
		p.ServeHTTP(b, httptest.NewRequest("GET", "/x", nil))
		return b.Body.String()
	}
	const mark = `data-cut-fade="static"`
	p := Page{Title: "t"}
	RegisterStaticCutFade(nil)
	if strings.Contains(draw(p), mark) {
		t.Error("marked with no check registered")
	}
	RegisterStaticCutFade(func(r *http.Request) bool { return r.Header.Get("X-Test-Viewer") == "yes" })
	var none strings.Builder
	if err := RenderPageJSONFor(&none, nil, []byte("{}"), "", "", "t"); err != nil || strings.Contains(none.String(), mark) {
		t.Errorf("drawn for no request: %v", err)
	}
	if strings.Contains(draw(p), mark) {
		t.Error("an unmarked viewer got the static fade")
	}
	b := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/x", nil)
	r.Header.Set("X-Test-Viewer", "yes")
	p.ServeHTTP(b, r)
	if out := b.Body.String(); !strings.Contains(out, `<html lang="en" data-theme=`) || !strings.Contains(out, `"`+` `+mark+`>`) {
		t.Errorf("the marked viewer's page: %.200q", out)
	}
	var w strings.Builder
	if err := RenderPageJSON(&w, []byte("{}"), "", "", "t"); err != nil || strings.Contains(w.String(), mark) {
		t.Errorf("a page drawn for nobody was marked: %v", err)
	}
	if !strings.Contains(runtimeCSS, `html[data-cut-fade="static"] * { animation-timeline: auto !important; }`) {
		t.Error("the stylesheet has no static cut fade")
	}
	// And it does not fade: with no scroll range nothing tells cut text from
	// text that fits, and a held mask dimmed every badge, name and title that
	// fit. The fades read their mask from these, so none is drawn.
	if !strings.Contains(runtimeCSS, `html[data-cut-fade="static"] { --ui-fade-x: none; --ui-fade-y: none; }`) {
		t.Error("the static cut still fades text, cut or not")
	}
}

// The page shell writes its theme and style names as HTML attribute values,
// escaped: they were written with %q, a Go quoting a quote in the value would
// have ended the attribute through. Only checked names reach it today; the
// escape keeps that from being the only thing in the way.
func TestThePageShellEscapesItsThemeNames(t *testing.T) {
	var b strings.Builder
	if err := renderPage(&b, []byte(`{}`), `ink" onload="x`, "modern", "", "t"); err != nil {
		t.Fatal(err)
	}
	if out := b.String(); strings.Contains(out, `" onload="x`) || !strings.Contains(out, `data-theme="ink&quot; onload=&quot;x"`) {
		t.Errorf("the theme name was not escaped: %s", out[:200])
	}
	b.Reset()
	renderPage(&b, []byte(`{}`), "indigo", "modern", "", "t")
	if !strings.Contains(b.String(), `data-theme="indigo" data-style="modern"`) {
		t.Error("an ordinary theme name is not written as it was")
	}
}
