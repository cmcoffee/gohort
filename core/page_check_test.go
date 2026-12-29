package core

import (
	"strings"
	"testing"
)

// An error about WebGL is the checker's only when the checker refused the
// page's WebGL; any other error, or one on a page whose WebGL was given, is
// the page's. The note is said only when something was refused.
func TestAWebGLErrorIsTheCheckersOnlyWhenItRefused(t *testing.T) {
	refused := &PageCheckReport{WebGLDenied: 2}
	given := &PageCheckReport{}
	webgl := "THREE.WebGLRenderer: Error creating WebGL context."
	if !refused.CheckerMadeIt(webgl) || !refused.CheckerMadeIt("Error: error creating webgl context") {
		t.Error("an error about the refused WebGL was blamed on the page")
	}
	if refused.CheckerMadeIt("TypeError: scene is undefined") {
		t.Error("an error that is not about WebGL was put on the checker")
	}
	if given.CheckerMadeIt(webgl) || (*PageCheckReport)(nil).CheckerMadeIt(webgl) {
		t.Error("an error about WebGL the checker gave was put on the checker")
	}
	if note := refused.CheckerNoWebGL(); !strings.Contains(note, "refused the page's WebGL") || !strings.Contains(note, "Do not change the page") {
		t.Errorf("the note: %q", note)
	}
	if given.CheckerNoWebGL() != "" || (*PageCheckReport)(nil).CheckerNoWebGL() != "" {
		t.Error("a note with nothing refused")
	}
}
