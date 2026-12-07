package media

import (
	"strings"
	"testing"
)

// attachedMessage is a person's message as gohort stores it: one block per
// attached file, then their own words. Each file's whole text is in the
// workspace at the path its block names.
func attachedMessage(words string) string {
	inline := "## Attached document: host.log\n\n" + AttachmentSavedNote(".attachments/host_3.txt") + "\n\n" +
		strings.Repeat("host-7 cron: rotate-logs\n", 400) + "\n\n---\n\n"
	spilled := "## Attached document: api.log\n\n[Document text is 1323936 characters: too large to inline. Full extracted text saved to workspace as \".attachments/api_1.txt\".]\n" +
		"\n--- first 4000 characters ---\n" + strings.Repeat("gateway 200\n", 300) + "\n\n--- last 2000 characters ---\n" + strings.Repeat("gateway 504\n", 150) +
		"\n--- query the rest with these workspace actions ---\n  workspace(action=\"grep\", path=\".attachments/api_1.txt\", pattern=\"...\")\n\n---\n\n"
	return spilled + inline + words
}

// A message's attached files are cut to their names and where each is whole,
// and the person's words stay as they were. A file with no saved copy is not
// cut: its text would be gone.
func TestAttachmentPreviewsAreCutAndTheWordsKept(t *testing.T) {
	words := "Checkout has been failing since this afternoon. What broke, and why?"
	body := attachedMessage(words)
	_, refs, got, ok := ParseAttachments(body)
	if !ok || got != words || len(refs) != 2 || refs[0].Name != "api.log" || refs[0].Path != ".attachments/api_1.txt" ||
		refs[1].Name != "host.log" || refs[1].Path != ".attachments/host_3.txt" {
		t.Fatalf("parsed %v, words %q, ok %v", refs, got, ok)
	}
	cut, ok := ShrinkAttachmentPreviews(body)
	if !ok || len(cut) > len(body)/10 {
		t.Fatalf("not cut: %d of %d bytes", len(cut), len(body))
	}
	for _, want := range []string{words, `".attachments/api_1.txt"`, `".attachments/host_3.txt"`, "## Attached document: api.log", "## Attached document: host.log"} {
		if !strings.Contains(cut, want) {
			t.Errorf("the cut message lost %s:\n%s", want, cut)
		}
	}
	if strings.Contains(cut, "rotate-logs") || strings.Contains(cut, "gateway 504") {
		t.Error("a preview survived the cut")
	}
	if _, refs, w, ok := ParseAttachments(cut); !ok || w != words || len(refs) != 2 {
		t.Error("a cut message no longer reads as the same files and words")
	}

	unsaved := "## Attached document: notes.txt\n\n" + strings.Repeat("only here\n", 300) + "\n\n---\n\n" + words
	if s, ok := ShrinkAttachmentPreviews(unsaved); ok || s != unsaved {
		t.Error("a file with no saved copy was cut")
	}
	if _, ok := ShrinkAttachmentPreviews(words); ok {
		t.Error("a message with no files was changed")
	}
}
