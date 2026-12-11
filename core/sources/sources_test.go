package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The citation lookup reaches public addresses only: doi.org and the like
// redirect wherever a record says, which can be inward.
func TestACitationIsNotFetchedFromInside(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html><head><meta name="citation_title" content="Inside"><meta name="citation_author" content="Someone"></head></html>`))
	}))
	defer srv.Close()
	if _, title, _ := fetchCitationMetadata(context.Background(), srv.URL); title != "" {
		t.Fatalf("read citation metadata from a loopback address: %q", title)
	}
}

// A title made from its own link, because the page gave none, is recognised
// in every shape it was written in (the domain alone, the link's words and the
// domain, cut or not, any casing, from a .pdf with underscores), and a real
// title is not.
func TestATitleMadeFromItsLinkIsRecognised(t *testing.T) {
	cases := []struct {
		title, link string
		made        bool
	}{
		{"Cold War Nuclear Arms Race Lessons Ai - georgetown.edu", "https://www.georgetown.edu/news/cold-war-nuclear-arms-race-lessons-ai/", true},
		{"Exploring The Implications Of Military Artificial Intelligen - perryworldhouse.upenn.edu", "https://perryworldhouse.upenn.edu/news-and-insight/exploring-the-implications-of-military-artificial-intelligence-for-deterrence/", true},
		{"Exploring the implications of military artificial... - perryworldhouse.upenn.edu", "https://perryworldhouse.upenn.edu/news-and-insight/exploring-the-implications-of-military-artificial-intelligence-for-deterrence/", true},
		{"ACA Report EmergingTech Digital - armscontrol.org", "https://www.armscontrol.org/sites/default/files/files/Reports/ACA_Report_EmergingTech_digital.pdf", true},
		{"state.gov", "https://www.state.gov/new-start-treaty", true},
		{"Cold War Nuclear Arms Race: Lessons for AI", "https://www.georgetown.edu/news/cold-war-nuclear-arms-race-lessons-ai/", false},
		{"Cold War Lessons - georgetown.edu", "https://www.georgetown.edu/news/cold-war-nuclear-arms-race-lessons-ai/", false},
		{"Cold War Nuclear Arms Race Lessons Ai - example.org", "https://www.georgetown.edu/news/cold-war-nuclear-arms-race-lessons-ai/", false},
	}
	for _, c := range cases {
		if got := madeFromURL(c.title, c.link); got != c.made {
			t.Errorf("madeFromURL(%q) = %v, want %v", c.title, got, c.made)
		}
		if c.made && !isPlaceholderTitle(c.title, c.link) {
			t.Errorf("%q is made from its link and was not taken as a placeholder", c.title)
		}
	}
}

// Enrichment fetches a paper, and any source whose title is its link or was
// made from it; a source with a real title is left alone.
func TestEnrichmentFetchesWhatHasNoRealTitle(t *testing.T) {
	for _, c := range []struct {
		ref  SourceRef
		want bool
	}{
		{SourceRef{Title: "https://www.state.gov/new-start-treaty", URL: "https://www.state.gov/new-start-treaty"}, true},
		{SourceRef{Title: "New Start Treaty - state.gov", URL: "https://www.state.gov/new-start-treaty"}, true},
		{SourceRef{Title: "New START Treaty", URL: "https://www.state.gov/new-start-treaty"}, false},
	} {
		if got := wantsEnrichment(c.ref); got != c.want {
			t.Errorf("wantsEnrichment(%q) = %v, want %v", c.ref.Title, got, c.want)
		}
	}
}

// A page's own title: og:title first, then <title>, with entities decoded
// and space collapsed; nothing when it has neither.
func TestAPagesOwnTitle(t *testing.T) {
	both := `<head><title>Ignored | Site</title><meta property="og:title" content="Cold War Nuclear Arms Race: Lessons for AI"></head>`
	if got := pageTitle(both); got != "Cold War Nuclear Arms Race: Lessons for AI" {
		t.Errorf("og:title: %q", got)
	}
	plain := "<html><head><TITLE>\n  New START Treaty &amp; Its\n  Limits </TITLE></head>"
	if got := pageTitle(plain); got != "New START Treaty & Its Limits" {
		t.Errorf("<title>: %q", got)
	}
	if got := pageTitle("<html><body>no title</body></html>"); got != "" {
		t.Errorf("no title: %q", got)
	}
}
