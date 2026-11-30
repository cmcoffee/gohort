package sources

import (
	"strings"
	"testing"
)

// A page read twice keeps the longer text, and a later part of a page read in
// parts is added to it, so a fact on any part counts as read.
func TestAPageReadInPartsKeepsEveryPart(t *testing.T) {
	rs := NewRunSources()
	n := rs.Add(Fetched{Title: "Story", URL: "https://news.example/a", Text: "snippet"})
	rs.Add(Fetched{Title: "Story", URL: "https://news.example/a", Text: "first part, longer than the snippet"})
	if m := rs.Add(Fetched{Title: "Body", URL: "https://news.example/a", Text: "second part", Part: true}); m != n {
		t.Errorf("a later part got number %d, want the page's %d", m, n)
	}
	rs.Add(Fetched{URL: "https://news.example/a", Text: "second part", Part: true}) // read again
	got := strings.Join(rs.Texts(), "|")
	if !strings.Contains(got, "first part, longer than the snippet") || strings.Count(got, "second part") != 1 || strings.Contains(got, "snippet|") {
		t.Errorf("the page reads as %q", got)
	}
	rs.Add(Fetched{URL: "https://news.example/a", Text: "short"})
	if !strings.Contains(strings.Join(rs.Texts(), "|"), "second part") {
		t.Error("a shorter whole read replaced the parts")
	}
}
