package scribe

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// Both copies of the guide pages' element helper check a link's address: the
// publish dialog's "Open" link is a webhook's word, and javascript: there ran
// as whoever clicked it.
func TestTheGuideElementHelperChecksLinks(t *testing.T) {
	for name, src := range map[string]string{"guideModalElJS": guideModalElJS, "guideSectionCode": guideSectionCode} {
		if !strings.Contains(src, "(k === 'href' || k === 'src') && window.uiSafeURL") {
			t.Errorf("%s sets href and src unchecked", name)
		}
	}
}

// Scribe's ⚙ sits beside its title, as on every app, and opens a menu of
// what a person sets for themselves: the house style and their copy of the
// Guide Author, each where it already lives.
func TestScribesGearOpensItsSettings(t *testing.T) {
	w := httptest.NewRecorder()
	(&Scribe{}).servePage(w, httptest.NewRequest("GET", "/", nil))
	page := w.Body.String()
	for _, want := range []string{`"icon":"settings"`, `"action":"scribe_settings"`, `uiRegisterClientAction("scribe_settings"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page has no %s", want)
		}
	}
	for _, want := range []string{"action: 'scribe_rules'", "url: 'chat/settings'"} {
		if !strings.Contains(scribeSettingsAction, want) {
			t.Errorf("the ⚙ menu does not offer %s", want)
		}
	}
}

// Each section of a document someone may edit has a Picture button, beside
// Edit, that puts a picture into that section; the page's handler sends it
// with the section, placed. The Documents header holds no Rules: it is under
// the ⚙, and a fourth button pushed New onto a line of its own.
func TestASectionTakesAPictureAndTheHeaderStaysOnOneLine(t *testing.T) {
	g := Guide{ID: "g1", Title: "A guide", Sections: []Section{{ID: "s1", Title: "One", Markdown: "Text."}}}
	html := renderGuideHTML(g, true)
	if !strings.Contains(html, `data-guide-act="picture"`) {
		t.Error("a section has no Picture button")
	}
	if strings.Contains(renderGuideHTML(g, false), `data-guide-act="picture"`) {
		t.Error("a read-only document offers Picture")
	}
	for _, want := range []string{"act === 'picture'", "'&place=1' + sp"} {
		if !strings.Contains(guideSectionCode, want) {
			t.Errorf("the section handler lacks %s", want)
		}
	}
	w := httptest.NewRecorder()
	(&Scribe{}).servePage(w, httptest.NewRequest("GET", "/", nil))
	if strings.Contains(w.Body.String(), `"url":"scribe_rules"`) {
		t.Error("the Documents header still has Rules")
	}
}
