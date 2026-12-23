package scribe

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// A page saved from the artifact pane becomes a Private document of the
// user's, titled as the pane named it, its sections split at ## headings; a
// page with no text to keep is refused with where to go instead.
func TestAnArtifactSavesAsADocument(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	saved := RootDB
	RootDB = root
	t.Cleanup(func() { RootDB = saved })
	T := &Scribe{AppCore: AppCore{DB: root}}
	html := `<!doctype html><html><head><title>Page title</title></head><body>
<style>p{color:red}</style><h1>Q3 numbers</h1><p>Revenue grew.</p><h2>Costs</h2><p>Costs fell.</p><script>var secret = 1;</script></body></html>`
	url, stored, err := T.saveFromHTML("u", "Quarterly report", html)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if stored != "Quarterly report" || !strings.HasSuffix(url, "/") {
		t.Errorf("stored %q at %q", stored, url)
	}
	udb := UserDB(root, "u")
	var found *Guide
	for _, k := range udb.Keys(guidesTable) {
		var g Guide
		if udb.Get(guidesTable, k, &g) && g.Title == "Quarterly report" {
			found = &g
		}
	}
	if found == nil {
		t.Fatal("no document was saved")
	}
	for _, sec := range found.Sections {
		if strings.Contains(sec.Markdown, "secret") || strings.Contains(sec.Markdown, "color:red") {
			t.Errorf("a script or style came through as document text: %q", sec.Markdown)
		}
	}
	if !found.Private || len(found.Sections) < 2 {
		t.Errorf("want a Private document split at its headings, got private=%v sections=%d", found.Private, len(found.Sections))
	}
	keepFlat := flattenDrawings
	t.Cleanup(func() { flattenDrawings = keepFlat })
	flattenDrawings = func(context.Context, string) (string, error) { return "", errors.New("no browser here") }
	if _, _, err := T.saveFromHTML("u", "Chart", `<html><body><canvas id="c"></canvas><script>draw()</script></body></html>`); err == nil || !strings.Contains(err.Error(), "Print or Download") {
		t.Errorf("a page with no text should be refused with where to go instead: %v", err)
	}
}

// A page's drawings come with it as pictures: the page is flattened first and
// each drawing is stored with the document like any picture in it. A page with
// no drawing is not sent to the browser at all.
func TestASavedArtifactKeepsItsDrawings(t *testing.T) {
	root := &DBase{Store: kvlite.MemStore()}
	saved := RootDB
	RootDB = root
	t.Cleanup(func() { RootDB = saved })
	T := &Scribe{AppCore: AppCore{DB: root}}
	png := "data:image/png;base64," + base64.StdEncoding.EncodeToString(tinyPNG)
	calls := 0
	keep := flattenDrawings
	t.Cleanup(func() { flattenDrawings = keep })
	flattenDrawings = func(_ context.Context, html string) (string, error) {
		calls++
		return strings.Replace(html, `<svg viewBox="0 0 10 10"><rect width="10" height="10"/></svg>`, `<img src="`+png+`" alt="Routing">`, 1), nil
	}
	if _, _, err := T.saveFromHTML("u", "Routing", `<html><body><h2>Router</h2><p>Each token picks two experts.</p><svg viewBox="0 0 10 10"><rect width="10" height="10"/></svg></body></html>`); err != nil {
		t.Fatal(err)
	}
	udb := UserDB(root, "u")
	var md string
	for _, k := range udb.Keys(guidesTable) {
		var g Guide
		if udb.Get(guidesTable, k, &g) && g.Title == "Routing" {
			for _, sec := range g.Sections {
				md += sec.Markdown
			}
		}
	}
	ref := guideImageRefRE.FindStringSubmatch(md)
	var img guideImage
	if calls != 1 || !strings.Contains(md, "![Routing](") || strings.Contains(md, "data:image") || ref == nil || !udb.Get(guideImagesTable, guideImageKey(ref[1], ref[2]), &img) {
		t.Errorf("the drawing did not come as a stored picture (flattened %d time(s)):\n%s", calls, md)
	}
	if _, _, err := T.saveFromHTML("u", "Plain", `<html><body><p>Just words.</p></body></html>`); err != nil || calls != 1 {
		t.Errorf("a page of text went to the browser: %v, %d call(s)", err, calls)
	}
}
