package ui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A field with Browse carries its picker's settings, and the form runtime
// reads them: a Browse... button beside the box, a picker over browse_url
// that offers only what the endpoint says it can do, New folder only where
// the field asks for it, and the box kept one line, so a picked path is not
// turned into a textarea by a paste.
func TestATextFieldCanBrowseTheServer(t *testing.T) {
	b, _ := json.Marshal(FormField{Field: "path", Type: "text", Browse: "folder", BrowseURL: "/x/api/browse", BrowseMkdir: true})
	for _, want := range []string{`"browse":"folder"`, `"browse_url":"/x/api/browse"`, `"browse_mkdir":true`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("the field does not carry %s: %s", want, b)
		}
	}
	src := mustRuntimePart(t, "10_basics.js")
	for _, want := range []string{
		"if (f.browse && f.browse_url) {",
		"function openPathBrowser(f, start, pick) {",
		"(mode === 'file' && d.can_find)",
		"!src || !src.can_preview",
		"if (f.browse_mkdir) {",
		"fieldWrap.appendChild(xlineRow || browseRow || input);",
		"if (!f.single_line && !browseRow && (t === 'text' || t === 'tel')) {",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("the form runtime lacks %q", want)
		}
	}
	raw, err := os.ReadFile(filepath.Join("assets", "runtime.css"))
	if err != nil {
		t.Fatalf("reading runtime.css: %v", err)
	}
	css := string(raw)
	for _, want := range []string{".ui-form-browse-row", ".ui-browse-list", ".ui-browse-preview-text"} {
		if !strings.Contains(css, want) {
			t.Errorf("runtime.css lacks %s", want)
		}
	}
}
