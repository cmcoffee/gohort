package workspace

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// A Word document is a zip archive inside, and was delivered as
// application/zip: an app that names downloads from the type saved it as
// .zip. It goes out as a Word document.
func TestAWordDocumentIsAttachedAsOne(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, _ := zw.Create("word/document.xml")
	f.Write([]byte("<w:document/>"))
	zw.Close()
	if err := os.WriteFile(filepath.Join(dir, "comparison.docx"), buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	sess := &ToolSession{Username: "alice", WorkspaceDir: dir}
	sess.AddStagedFiles([]string{"comparison.docx"})
	if _, err := AttachWorkspaceFile(sess, "comparison.docx", "", false); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if len(sess.Files) != 1 {
		t.Fatalf("the document must go out as a file, got %d", len(sess.Files))
	}
	if got := sess.Files[0].MimeType; got != "application/vnd.openxmlformats-officedocument.wordprocessingml.document" {
		t.Errorf("a .docx must be sent as a Word document, got %q", got)
	}
}

// show_me puts the image itself in front of the model on its next step,
// labelled, with no second model asked to describe it: a screenshot's small
// print, or two pictures compared, need the pixels.
func TestShowMePutsTheImageInFrontOfTheModel(t *testing.T) {
	dir := t.TempDir()
	png := []byte("\x89PNG\r\n\x1a\n a screenshot")
	if err := os.WriteFile(filepath.Join(dir, "screen.png"), png, 0600); err != nil {
		t.Fatal(err)
	}
	sess := &ToolSession{Username: "alice", WorkspaceDir: dir} // no LLM: none is asked
	out, err := handleViewImage(map[string]any{"path": "screen.png", "show_me": true}, sess)
	if err != nil {
		t.Fatalf("show_me: %v", err)
	}
	seen := sess.DrainViewImages()
	if len(seen) != 1 || string(seen[0].Data) != string(png) || !strings.Contains(seen[0].Label, "screen.png") {
		t.Fatalf("the image must be queued for the next step, labelled by its path: %+v", seen)
	}
	if !strings.Contains(out, "next step") {
		t.Errorf("the result must say where the image went: %q", out)
	}
	// Without show_me it is still a description, which needs a model.
	if _, err := handleViewImage(map[string]any{"path": "screen.png"}, sess); err == nil {
		t.Error("a description with no model bound must fail as before")
	}
}

// With no model that reads images, view_image says so in either form rather
// than asking a model to describe a note that stands where the picture was.
func TestViewImageSaysSoWhenNoModelReadsImages(t *testing.T) {
	blind, err := NewLLMFromConfig(LLMProviderConfig{Provider: "openai", Endpoint: "http://127.0.0.1:1/v1", Model: "m", APIKey: "k", NoImages: true})
	if err != nil {
		t.Fatalf("build a model: %v", err)
	}
	prevW, prevL := SharedWorkerLLM(), SharedLeadLLM()
	SetSharedLLMs(blind, blind)
	t.Cleanup(func() { SetSharedLLMs(prevW, prevL) })
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "screen.png"), []byte("\x89PNG\r\n\x1a\n a screenshot"), 0600); err != nil {
		t.Fatal(err)
	}
	sess := &ToolSession{Username: "alice", WorkspaceDir: dir, LLM: blind}
	for _, args := range []map[string]any{{"path": "screen.png"}, {"path": "screen.png", "show_me": true}} {
		_, err := handleViewImage(args, sess)
		if err == nil || !strings.Contains(err.Error(), "no model on this deployment reads images") {
			t.Errorf("%v: want the no-model refusal, got %v", args, err)
		}
	}
	if q := sess.DrainViewImages(); len(q) != 0 {
		t.Error("nothing may be queued for a model that cannot see it")
	}
}

// view_image looks at a picture by the reference a hand-off gives: a media#N
// someone sent, not only a workspace path. A miss lists what can be looked at.
func TestViewImageTakesAPictureSentToTheAgent(t *testing.T) {
	sess := &ToolSession{Username: "alice", WorkspaceDir: t.TempDir()}
	photo := []byte("\x89PNG\r\n\x1a\n the photo someone sent")
	id := sess.RegisterInboundMedia("image", photo, "bob")
	if _, err := handleViewImage(map[string]any{"path": id, "show_me": true}, sess); err != nil {
		t.Fatalf("view_image %s: %v", id, err)
	}
	if q := sess.DrainViewImages(); len(q) != 1 || string(q[0].Data) != string(photo) {
		t.Fatalf("the picture sent as %s must be the one looked at: %+v", id, q)
	}
	_, err := handleViewImage(map[string]any{"path": "nothing-here.png", "show_me": true}, sess)
	if err == nil || !strings.Contains(err.Error(), "Sent to you: media#1") {
		t.Errorf("a miss must list what can be looked at, got %v", err)
	}
}

// A read of a large file says, once, that patterns and timeline exist: a
// model reaches for head and grep because it knows them, and in the trial on
// a 99 MB incident it never looked further than the action list.
func TestALargeFileReadNamesTheSkim(t *testing.T) {
	dir := t.TempDir()
	big := strings.Repeat("2026-12-06T02:41:07Z INFO all fine here\n", (skimHintBytes/40)+10)
	os.WriteFile(filepath.Join(dir, "app.log"), []byte(big), 0600)
	os.WriteFile(filepath.Join(dir, "small.log"), []byte("2026-12-06T02:41:07Z ERROR one\n"), 0600)
	ws, ok := LookupChatTool("workspace")
	if !ok {
		t.Fatal("no workspace tool")
	}
	gt := ws.(*GroupedTool)
	sess := &ToolSession{Username: "alice", WorkspaceDir: dir}
	run := func(args map[string]any) string {
		out, err := gt.RunWithSession(args, sess)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := run(map[string]any{"action": "grep", "path": "app.log", "pattern": "fine", "max_matches": 1})
	if !strings.Contains(first, "app.log is 5 MB") || !strings.Contains(first, "workspace patterns") {
		t.Errorf("the first read of a large file did not name the skim:\n%s", first)
	}
	if again := run(map[string]any{"action": "head", "path": "app.log", "lines": 1}); strings.Contains(again, "workspace patterns") {
		t.Errorf("the hint was said twice for one file:\n%s", again)
	}
	if small := run(map[string]any{"action": "head", "path": "small.log"}); strings.Contains(small, "workspace patterns") {
		t.Errorf("a small file got the hint:\n%s", small)
	}
	if !strings.Contains(gt.Desc(), "For a large log, start with patterns") {
		t.Error("the summary does not say where a large log starts")
	}
}

// A shell command that names a large log, by path, by name or by its folder,
// gets the hint once. In a 32k trial the agent worked through run alone, so
// the read actions' hint never reached it and it never skimmed.
func TestAShellCommandOnALargeLogNamesTheSkim(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "logs"), 0700)
	big := strings.Repeat("x", skimHintBytes+1)
	os.WriteFile(filepath.Join(dir, "logs", "app.log"), []byte(big), 0600)
	os.WriteFile(filepath.Join(dir, "logs", "web.log"), []byte(big), 0600)
	os.WriteFile(filepath.Join(dir, "other.log"), []byte(big), 0600)
	os.WriteFile(filepath.Join(dir, "logs", "small.log"), []byte("x\n"), 0600)
	sess := &ToolSession{Username: "alice", WorkspaceDir: dir}

	out, _ := withRunSkimHint(sess, `cd logs && for f in *; do grep -c ERROR "$f"; done`)("3\n", nil)
	if !strings.HasPrefix(out, "[") {
		t.Errorf("the hint is not in front, where a cut result keeps it:\n%s", out)
	}
	if !strings.Contains(out, "logs/app.log is 5 MB") || !strings.Contains(out, "logs/web.log is 5 MB") || !strings.Contains(out, "workspace patterns") {
		t.Errorf("a command on the logs folder did not name the skim:\n%s", out)
	}
	if strings.Contains(out, "other.log") || strings.Contains(out, "small.log") {
		t.Errorf("named a file the command did not touch, or a small one:\n%s", out)
	}
	if again, _ := withRunSkimHint(sess, "grep ERROR logs/app.log")("", nil); strings.Contains(again, "patterns") {
		t.Errorf("said twice for one file:\n%s", again)
	}
	if byName, _ := withRunSkimHint(sess, "wc -l ./other.log")("", nil); !strings.Contains(byName, "other.log is 5 MB") {
		t.Errorf("a file named by its path got no hint:\n%s", byName)
	}
	if failed, err := withRunSkimHint(&ToolSession{WorkspaceDir: dir}, "grep x logs/app.log")("", os.ErrPermission); err == nil || strings.Contains(failed, "patterns") {
		t.Errorf("a command that failed got the hint: %q %v", failed, err)
	}
}
