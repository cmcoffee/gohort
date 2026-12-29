package customapps

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// A preview made from a working copy serves the copy's own files: a bundle
// built since the last install was a 404 to the preview, its script tags went
// to sign-in, and the page was blank while the files sat in the folder. The
// page's tags point at the preview's files, which answer while it lives and
// not after; assets/<name> in the preview reads the folder before the
// installed store; and a link in the folder to elsewhere on the machine is
// never served, nor a folder that is itself a link.
func TestAPreviewServesItsWorkingCopysOwnFiles(t *testing.T) {
	prev := AppAssetsDir()
	SetAppAssetsDir(t.TempDir())
	t.Cleanup(func() { SetAppAssetsDir(prev) })
	T := sharingTestApp(t)
	prevHost := hostApp
	hostApp = T
	t.Cleanup(func() { hostApp = prevHost })

	project := t.TempDir()
	assets := filepath.Join(project, "assets")
	os.MkdirAll(assets, 0o755)
	os.WriteFile(filepath.Join(assets, "app.js"), []byte("window.built = 'just now';"), 0o644)
	os.WriteFile(filepath.Join(assets, "app.css"), []byte("body{}"), 0o644)
	secret := filepath.Join(t.TempDir(), "secret.js")
	os.WriteFile(secret, []byte("not the app's"), 0o644)
	if err := os.Symlink(secret, filepath.Join(assets, "linked.js")); err != nil {
		t.Fatal(err)
	}
	// The installed app has an older flows.json and no bundle.
	if _, err := SaveAppAsset("alice", "kite", "flows.json", []byte(`{"installed":true}`)); err != nil {
		t.Fatal(err)
	}

	spec := AppSpec{Slug: "kite", Name: "Kite", Owner: "alice", RecordKey: "id"}
	_, end, err := CheckPreview("alice", spec, false, assets)
	if err != nil {
		t.Fatal(err)
	}
	var pv appPreview
	previewsMu.Lock()
	for _, p := range previews {
		if p.Spec.Slug == "kite" && p.oneLoad && p.Assets == assets {
			pv = *p
		}
	}
	previewsMu.Unlock()
	if pv.Assets != assets || pv.filesID == "" {
		t.Fatalf("the preview does not know its working copy: %+v", pv)
	}

	page := json.RawMessage(`{"sections":[{"body":{"type":"frame","html":"<link rel=\"stylesheet\" href=\"assets/app.css\"><script src=\"assets/app.js\"></script><script src=\"assets/linked.js\"></script>"}}]}`)
	linked := string(T.linkPreviewFiles(page, pv))
	base := T.WebPath() + appFilesPath + previewFilesKey + "/" + pv.filesID + "/"
	if !strings.Contains(linked, base+"app.js") || !strings.Contains(linked, base+"app.css") {
		t.Fatalf("the page does not load the working copy's bundle: %s", linked)
	}
	if strings.Contains(linked, base+"linked.js") {
		t.Error("a link to elsewhere was offered as one of the working copy's files")
	}
	// A script the page loads itself, through app.asset, comes from there too.
	if framed := string(T.linkPreviewFiles(isolateAppHTML(page, "/apps/kite/"), pv)); !strings.Contains(framed, "__appFiles=") || !strings.Contains(framed, `"b\":\"`+base) {
		t.Errorf("the preview's frame is not told where its files are: %.400s", framed)
	}

	get := func(p string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		T.handleAppFiles(w, httptest.NewRequest(http.MethodGet, p, nil))
		return w
	}
	if w := get(base + "app.js"); w.Code != 200 || w.Body.String() != "window.built = 'just now';" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("the working copy's script: %d %q %q", w.Code, w.Body.String(), w.Header().Get("Cache-Control"))
	}
	if w := get(base + "linked.js"); w.Code != 404 {
		t.Errorf("a link out of the folder was served: %d %q", w.Code, w.Body.String())
	}
	if w := get(T.WebPath() + appFilesPath + previewFilesKey + "/0123456789abcdef0123456789abcdef/app.js"); w.Code != 404 {
		t.Errorf("another preview's files id was served: %d", w.Code)
	}

	// assets/<name> in the preview: the folder first, the store for the rest.
	w := httptest.NewRecorder()
	if !servePreviewAsset(w, httptest.NewRequest(http.MethodGet, "/apps/kite/assets/app.js", nil), pv, "app.js") || w.Body.String() != "window.built = 'just now';" {
		t.Errorf("assets/app.js in the preview: %q", w.Body.String())
	}
	if servePreviewAsset(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/apps/kite/assets/flows.json", nil), pv, "flows.json") {
		t.Error("a file the working copy lacks was not left to the installed store")
	}
	if servePreviewAsset(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/apps/kite/assets/app.js", nil), pv, "app.js") {
		t.Error("a write was answered from the working copy")
	}

	end()
	if w := get(base + "app.js"); w.Code != 404 {
		t.Errorf("an ended preview's files were served: %d", w.Code)
	}

	// A folder that is itself a link is not served at all.
	elsewhere := t.TempDir()
	os.WriteFile(filepath.Join(elsewhere, "app.js"), []byte("elsewhere"), 0o644)
	linkedDir := filepath.Join(t.TempDir(), "assets")
	if err := os.Symlink(elsewhere, linkedDir); err != nil {
		t.Fatal(err)
	}
	if _, ok := readPreviewAsset(linkedDir, "app.js"); ok || len(previewFileNames(linkedDir)) != 0 {
		t.Error("an assets folder that is a link was served")
	}
}

// Through the app's own route, in the preview's session: the served page
// loads the working copy's bundle from the preview's files, and assets/<name>
// answers from the folder, where before both reached only the installed app.
func TestAPreviewsPageAndAssetsReachTheWorkingCopy(t *testing.T) {
	prev := AppAssetsDir()
	SetAppAssetsDir(t.TempDir())
	t.Cleanup(func() { SetAppAssetsDir(prev) })
	T := sharingTestApp(t)
	prevHost := hostApp
	hostApp = T
	t.Cleanup(func() { hostApp = prevHost })

	assets := filepath.Join(t.TempDir(), "assets")
	os.MkdirAll(assets, 0o755)
	os.WriteFile(filepath.Join(assets, "app.js"), []byte("window.built = 1;"), 0o644)
	spec := AppSpec{Slug: "kite", Name: "Kite", Owner: "alice", RecordKey: "id",
		Page: json.RawMessage(`{"title":"Kite","sections":[{"body":{"type":"frame","html":"<div id=\"root\"></div><script src=\"assets/app.js\"></script>"}}]}`)}
	SaveAppSpec(spec)
	cookie, end, err := CheckPreview("alice", spec, false, assets)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	req := func(p string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, p, nil)
		r.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
		return appAs(t, T, spec, "alice", r)
	}
	if body := req("/apps/kite/").Body.String(); !strings.Contains(body, appFilesPath+previewFilesKey+"/") {
		t.Errorf("the preview's page does not load the working copy's script from its files")
	}
	if w := req("/apps/kite/assets/app.js"); w.Code != 200 || w.Body.String() != "window.built = 1;" {
		t.Errorf("assets/app.js in the preview: %d %q", w.Code, w.Body.String())
	}
}
