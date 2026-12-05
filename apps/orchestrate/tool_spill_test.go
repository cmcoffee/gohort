package orchestrate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// A spill file holds the response itself. The banner and the status line in
// front of a JSON body made it unparseable, and an agent could not pull the
// audio out of a response it had in full.
func TestASpillFileHoldsTheRawBody(t *testing.T) {
	jsonBody := `{"id":"v1_x","steps":[{"content":[{"data":"SUQz"}]}]}`
	framed := untrustedContentFence + "HTTP 200 OK\n" + jsonBody
	if raw, cleaned := spillFileBody(framed); raw != jsonBody || !cleaned {
		t.Errorf("the banner and status line should come off a JSON body, got %q", raw)
	}
	if raw, _ := spillFileBody(untrustedContentFence + untrustedContentFence + jsonBody); raw != jsonBody {
		t.Errorf("repeated banners should all come off, got %q", raw)
	}
	text := "HTTP 404 Not Found\nno such route"
	if raw, _ := spillFileBody(untrustedContentFence + text); raw != text {
		t.Errorf("a plain-text body keeps its status line, got %q", raw)
	}

	dir := t.TempDir()
	sess := &ToolSession{WorkspaceDir: dir}
	big := `{"id":"v1_x","data":"` + strings.Repeat("A", spillThresholdBytes()) + `"}`
	stub, ok := maybeSpillToolResult(sess, "generate_music", untrustedContentFence+"HTTP 200 OK\n"+big)
	if !ok {
		t.Fatal("a body over the threshold should spill")
	}
	if !strings.Contains(stub, "ready to parse") || !strings.Contains(stub, "UNTRUSTED EXTERNAL CONTENT") {
		t.Errorf("the stub should keep the banner and say the file is the raw body:\n%s", stub[:300])
	}
	files, _ := filepath.Glob(filepath.Join(dir, spillDirName, "generate_music_*"))
	if len(files) != 1 || !strings.HasSuffix(files[0], ".json") {
		t.Fatalf("expected one .json spill file, got %v", files)
	}
	data, _ := os.ReadFile(files[0])
	var v map[string]any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Errorf("the spill file should parse as JSON: %v", err)
	}
}

// A body cut at a size cap spills as the part that came back, with the cut
// marker and any broken-tool note left off the file, and the stub says it is
// partial. Called "ready to parse", a cut response was decoded and handed to
// the user as a full track.
func TestACutSpillSaysItIsPartial(t *testing.T) {
	part := `{"id":"v1_x","data":"` + strings.Repeat("A", spillThresholdBytes())
	note := "\n\nNote: generate_music" + toolFailureNoteMarker + " (its output was cut off)."
	body := untrustedContentFence + "HTTP 200 OK\n" + part + "\n... [TRUNCATED: the response exceeded the 256KB cap]" + note
	if raw, _ := spillFileBody(body); raw != part {
		t.Errorf("the file should hold only the part that came back, got a tail of %q", raw[len(raw)-60:])
	}
	if raw, _ := spillFileBody(untrustedContentFence + "HTTP 503 Service Unavailable\n{\"e\":1}" + note); raw != `{"e":1}` {
		t.Errorf("the broken-tool note is not part of the body, got %q", raw)
	}

	dir := t.TempDir()
	stub, ok := maybeSpillToolResult(&ToolSession{WorkspaceDir: dir}, "generate_music", body)
	if !ok {
		t.Fatal("a body over the threshold should spill")
	}
	if !strings.Contains(stub, "CUT SHORT") || !strings.Contains(stub, "NOT the whole response") || strings.Contains(stub, "ready to parse") {
		t.Errorf("the stub should say the file is partial:\n%s", stub[:400])
	}
}

// A spilled body is kept for read_output as well, and the stub leads with it:
// an agent searched the file with grep, sed and uniq in a shell, where
// read_output gives the same with exclude, grouping and a time window. The
// file stays for scripts, and the fence goes with every read.
func TestASpillCanBeReadWithReadOutput(t *testing.T) {
	var b strings.Builder
	for b.Len() <= spillThresholdBytes() {
		b.WriteString("2026-12-03T10:00:00Z worker-1 INFO all good\n")
	}
	b.WriteString("2026-12-03T10:00:01Z worker-2 ERROR disk full\n")
	body := untrustedContentFence + b.String()
	stub, ok := maybeSpillToolResult(&ToolSession{WorkspaceDir: t.TempDir()}, "read_logs", body)
	if !ok {
		t.Fatal("a body over the threshold should spill")
	}
	at := strings.Index(stub, `read_output(output_id="`)
	if at < 0 || at > strings.Index(stub, "workspace(action=") {
		t.Fatalf("the stub should name read_output first:\n%s", stub[len(stub)-900:])
	}
	id := stub[at+len(`read_output(output_id="`):]
	id = id[:strings.Index(id, `"`)]
	out, err := OutputPage{ID: id, Tool: "read_output", Grep: "error"}.Read()
	if err != nil || !strings.Contains(out, "disk full") || !strings.HasPrefix(out, untrustedContentFence) {
		t.Errorf("the capture should answer a search, fenced: %v\n%.300s", err, out)
	}
	if strings.Contains(stub, "holds the first") {
		t.Error("a body under the capture size was said to be cut")
	}
	if !strings.Contains(stub, "Don't re-call the original tool") || !strings.Contains(stub, ".tool_spill/") {
		t.Errorf("the stub should still name the file and say not to re-run:\n%s", stub[len(stub)-600:])
	}
}
