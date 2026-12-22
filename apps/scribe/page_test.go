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

// A section's controls sit beside its heading rather than over it, so a long
// title wraps beneath them instead of running under the buttons that appear
// on hover. Room used to be kept for Discuss alone.
func TestSectionControlsDoNotCoverALongTitle(t *testing.T) {
	if !strings.Contains(guideSectionCtrlCSS, "float: right; display: flex;") {
		t.Error("the section controls are not floated beside the heading")
	}
	if strings.Contains(guideSectionCtrlCSS, "padding-right: 5.5rem") || strings.Contains(guideSectionCtrlCSS, "position: absolute; top: 0.1rem") {
		t.Error("the section controls are laid over the heading again")
	}
}

// What a person reads in Scribe says document, as its list does: the dialogs
// said guide. The Guide Author and Guide Curator keep their names.
func TestTheDialogsSayDocument(t *testing.T) {
	page := read(t, "page.go")
	for _, old := range []string{"'Guide Sources'", "'Publish Guide'", "'Edit Guide'", "Who can open this guide", "on the left"} {
		if strings.Contains(page, old) {
			t.Errorf("the page still says %s", old)
		}
	}
	for _, f := range []string{"web.go", "images.go", "publish.go", "discuss.go", "curator_web.go"} {
		if src := read(t, f); strings.Contains(src, "this guide's owner") || strings.Contains(src, "that guide's owner") {
			t.Errorf("%s still refuses with \"guide's owner\"", f)
		}
	}
	// The assistant's opening hint shows whole in the narrow chat column.
	w := httptest.NewRecorder()
	(&Scribe{}).servePage(w, httptest.NewRequest("GET", "/", nil))
	if !strings.Contains(w.Body.String(), `Ask me to draft or revise, e.g.`) {
		t.Error("the assistant's hint changed")
	}
}

// The header image dialog offers Remove only while there is a header image,
// and an empty status line leaves no gap.
func TestHeaderImageRemoveOnlyWithAnImage(t *testing.T) {
	page := read(t, "page.go")
	for _, want := range []string{"rm.style.display = d.image_url ? '' : 'none';", "if (rm) rm.style.display = url ? '' : 'none';", ".scribe-img-status:empty { display: none; }"} {
		if !strings.Contains(page, want) {
			t.Errorf("the header image dialog lacks %s", want)
		}
	}
}

// Scribe offers the workbench's button that hides the assistant, for reading
// or reviewing a long document.
func TestScribeOffersTheFullView(t *testing.T) {
	w := httptest.NewRecorder()
	(&Scribe{}).servePage(w, httptest.NewRequest("GET", "/", nil))
	if !strings.Contains(w.Body.String(), `"full_view":true`) {
		t.Error("Scribe's workbench has no button to hide the assistant")
	}
	// A cap of its own on the document would hold it narrower than the
	// workbench's measure, and its code and pictures with it.
	if !strings.Contains(guideDocCSS, ".guide-doc { margin: 0 auto; padding: 0.5rem 0 3rem; }") {
		t.Error("the document lost its centring")
	}
	if strings.Contains(guideDocCSS, "760px") {
		t.Error("the document keeps its own 760px cap")
	}
}
