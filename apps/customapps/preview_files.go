package customapps

// A preview's own files: what a working copy's page loads from its assets
// folder, before anything is installed.
//
// A preview runs the working copy's page, definition and scripts, but its
// files came from the installed app's store, which only an install fills. A
// bundle built since then (esbuild's assets/app.js and app.css) was a 404 to
// the preview, its script tags went to sign-in, and the page was blank while
// the files sat in the folder. A preview made from a folder (appPreview.Assets)
// now serves the folder's files, and the store only for what it lacks:
//
//   - assets/<name> through the page's helper, in the preview's session;
//   - the page's own script and stylesheet tags at a path that needs no
//     session, as an installed app's are (asset_files.go), but named by the
//     preview rather than the app and answered only while it lives:
//
//	/apps/_files/preview/<files id>/<name>
//
// What this lends: the working copy's scripts and stylesheets, to whoever
// holds the link while the preview lasts, which is the editor's own page. The
// file must be a plain file inside the assets folder, and the folder itself
// not a link elsewhere: a working copy is written by an assistant, and a link
// in it to somewhere else on this machine must not be served.

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	. "github.com/cmcoffee/gohort/core"
)

// previewFilesKey is the first part of a preview's files path, where an
// installed app's id would be.
const previewFilesKey = "preview"

// previewFilesID names a preview's files: derived from its token, so the
// files path does not carry the token that admits a browser to the preview.
func previewFilesID(tok string) string {
	sum := sha256.Sum256([]byte("preview-files\x00" + tok))
	return hex.EncodeToString(sum[:16])
}

// firstOf is the first of an optional argument, or "".
func firstOf(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return strings.TrimSpace(v[0])
}

// readPreviewAsset is the bytes of the file name in the working copy's assets
// folder dir, when it is one the preview may serve: a valid asset name, a
// plain file (not a link) inside the folder, the folder not itself a link,
// and no larger than an installed asset may be.
func readPreviewAsset(dir, name string) ([]byte, bool) {
	if dir == "" || !ValidAppAssetName(name) {
		return nil, false
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return nil, false
	}
	file := filepath.Join(dir, name)
	fi, err := os.Lstat(file)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > MaxAppAssetBytes {
		return nil, false
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, false
	}
	return data, true
}

// previewFileNames are the scripts and stylesheets the working copy's assets
// folder holds that readPreviewAsset would serve.
func previewFileNames(dir string) map[string]bool {
	names := map[string]bool{}
	if dir == "" {
		return names
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return names
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return names
	}
	for _, e := range entries {
		name := e.Name()
		if _, served := appFileTypes[strings.ToLower(path.Ext(name))]; !served || !e.Type().IsRegular() || !ValidAppAssetName(name) {
			continue
		}
		names[name] = true
	}
	return names
}

// linkPreviewFiles points the page's tags for the working copy's own scripts
// and stylesheets at the preview's files. What the folder lacks is left for
// linkAppFiles, which links the installed app's.
func (T *CustomApps) linkPreviewFiles(page json.RawMessage, pv appPreview) json.RawMessage {
	if pv.Assets == "" || pv.filesID == "" {
		return page
	}
	names := previewFileNames(pv.Assets)
	if len(names) == 0 {
		return page
	}
	base := T.WebPath() + appFilesPath + previewFilesKey + "/" + pv.filesID + "/"
	return withAssetFiles(linkAssetsWith(page, base, func(name string) bool { return names[name] }), base, names)
}

// servePreviewAsset answers assets/<name> in a preview from the working
// copy's folder, and reports whether it did; false leaves it to the
// installed app's store.
func servePreviewAsset(w http.ResponseWriter, r *http.Request, pv appPreview, name string) bool {
	if pv.Assets == "" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	data, ok := readPreviewAsset(pv.Assets, strings.TrimSpace(name))
	if !ok {
		return false
	}
	ct, _ := AppAssetContentType(name)
	h := w.Header()
	h.Set("Content-Type", ct)
	// Rebuilt at will: never kept.
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'; img-src data:; style-src 'unsafe-inline'; font-src data:; media-src 'self'")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		w.Write(data)
	}
	return true
}

// handlePreviewFiles serves one of a live preview's scripts or stylesheets,
// without a session: GET /_files/preview/<files id>/<name>. A preview that
// has ended, or a file it does not have, is a 404.
func handlePreviewFiles(w http.ResponseWriter, r *http.Request, id, name string) {
	ctype, served := appFileTypes[strings.ToLower(path.Ext(name))]
	if !served || id == "" {
		http.NotFound(w, r)
		return
	}
	var dir string
	previewsMu.Lock()
	for _, p := range previews {
		if p.filesID != "" && subtle.ConstantTimeCompare([]byte(p.filesID), []byte(id)) == 1 {
			dir = p.Assets
			break
		}
	}
	previewsMu.Unlock()
	data, ok := readPreviewAsset(dir, name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Cache-Control", "no-store")
	// A module script is fetched with CORS from the frame's null origin.
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method == http.MethodHead {
		return
	}
	w.Write(data)
}
