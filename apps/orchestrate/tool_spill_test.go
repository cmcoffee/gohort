package orchestrate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/media"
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

// Every attached file's text is saved in the workspace, the small ones too,
// and the message names the copy. Inlined only, a small file lived in one
// message and went with it when the message left the window: the agent then
// said it was never sent, and asked again, quoted a line it never had.
func TestEveryAttachmentIsSavedAndNamed(t *testing.T) {
	ws := t.TempDir()
	sess := &ToolSession{WorkspaceDir: ws}
	small := strings.Repeat("host-7 cron: rotate-logs\n", 200)
	block := buildAttachmentPreamble(sess, "host-syslog.log", "text/plain", small)
	_, refs, words, ok := media.ParseAttachments(block + "What broke?")
	if !ok || len(refs) != 1 || refs[0].Name != "host-syslog.log" || words != "What broke?" {
		t.Fatalf("a small file's block does not name its copy: %v %q %v\n%.300s", refs, words, ok, block)
	}
	if !strings.Contains(block, "rotate-logs") {
		t.Error("a small file is no longer inlined")
	}
	if got, err := os.ReadFile(filepath.Join(ws, refs[0].Path)); err != nil || strings.TrimSpace(string(got)) != strings.TrimSpace(small) {
		t.Errorf("the saved copy is not the file's text: %v", err)
	}

	large := strings.Repeat("gateway status=200 path=/api/cart\n", 6000)
	stub := buildAttachmentPreamble(sess, "api-gateway.log", "text/plain", large)
	_, refs, _, ok = media.ParseAttachments(stub + "What broke?")
	if !ok || len(refs) != 1 || len(stub) > len(large)/10 {
		t.Fatalf("a large file is not a stub naming its copy: %v %v %d", refs, ok, len(stub))
	}
	if got, err := os.ReadFile(filepath.Join(ws, refs[0].Path)); err != nil || string(got) != large {
		t.Errorf("the large file's copy is not its text: %v", err)
	}
}

// A spill folder the run left as a link out of its workspace is not written
// through: the spill and the attachment text are written through the
// workspace, so nothing lands where the link led.
func TestASpillIsNeverWrittenThroughALink(t *testing.T) {
	ws, outside := t.TempDir(), t.TempDir()
	for _, name := range []string{spillDirName, attachmentSpillDirName} {
		if err := os.Symlink(outside, filepath.Join(ws, name)); err != nil {
			t.Fatal(err)
		}
	}
	sess := &ToolSession{WorkspaceDir: ws}
	maybeSpillToolResult(sess, "read_logs", strings.Repeat("log line\n", spillThresholdBytes()/9+10))
	saveAttachmentText(sess, "notes.pdf", "the person's file")
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("%d file(s) written through the link, outside the workspace", len(entries))
	}
}
