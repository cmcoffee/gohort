package media

import (
	"fmt"
	"regexp"
	"strings"
)

// A person's message can carry attached documents ahead of their own words:
// one block per file, opened by a "## Attached document: NAME" (or "##
// Transcribed audio: NAME") line and closed by a "---" line. A file's text is
// also saved in the conversation's workspace, and its block names where, in a
// line AttachmentSavedNote writes. With that copy, a block's text is a
// preview: when the window is tight it is the first thing to go, and the
// message keeps what cannot be read back, the person's words and where each
// file is. A message whose text went into the window only, with no copy
// saved, loses the file when the message leaves the window; observed, the
// agent then said the file was never sent, and later quoted a line from it
// that it never had.

// AttachmentSavedNote is the line an attachment block carries naming the
// workspace file that holds its whole text. ParseAttachments finds it there.
func AttachmentSavedNote(rel string) string {
	return fmt.Sprintf("[Its full text is also saved to workspace as %q: read it from there once this message is out of view.]", rel)
}

// AttachmentRef is one attached file a message carries: what the person called
// it, which kind of block it came in, and where its whole text is saved.
type AttachmentRef struct {
	Kind string // "Attached document" or "Transcribed audio"
	Name string
	Path string
}

var (
	attachmentHeaderRE = regexp.MustCompile(`(?m)^## (Attached document|Transcribed audio): (.+)$`)
	// Matches AttachmentSavedNote and the spilled-file stub's own line.
	attachmentSavedRE = regexp.MustCompile(`saved to workspace as "([^"\n]+)"`)
)

// attachmentBlockEnd closes an attachment block.
const attachmentBlockEnd = "\n\n---\n\n"

// attachmentSavedWithin is how far into a block its saved-file line may sit:
// it follows the header, and a match further in is the file's own text.
const attachmentSavedWithin = 600

// ParseAttachments reads the attachment blocks at the head of a message: the
// text before the first (prefix), each file and where it is saved, and the
// person's own words after the last. ok is false when the message has no
// blocks, or a block names no saved copy, so cutting it would lose the file.
func ParseAttachments(body string) (prefix string, refs []AttachmentRef, words string, ok bool) {
	heads := attachmentHeaderRE.FindAllStringSubmatchIndex(body, -1)
	if len(heads) == 0 {
		return "", nil, "", false
	}
	last := heads[len(heads)-1][0]
	end := strings.Index(body[last:], attachmentBlockEnd)
	if end < 0 {
		return "", nil, "", false
	}
	end += last + len(attachmentBlockEnd)
	for i, h := range heads {
		stop := end
		if i+1 < len(heads) {
			stop = heads[i+1][0]
		}
		block := body[h[0]:stop]
		if len(block) > attachmentSavedWithin {
			block = block[:attachmentSavedWithin]
		}
		m := attachmentSavedRE.FindStringSubmatch(block)
		if m == nil {
			return "", nil, "", false
		}
		refs = append(refs, AttachmentRef{Kind: body[h[2]:h[3]], Name: strings.TrimSpace(body[h[4]:h[5]]), Path: m[1]})
	}
	return body[:heads[0][0]], refs, body[end:], true
}

// ShrinkAttachmentPreviews is body with each attachment block's text cut,
// leaving the file's name, where its whole text is, and everything the
// person wrote. ok is false when nothing could be cut safely or it would not
// be shorter.
func ShrinkAttachmentPreviews(body string) (string, bool) {
	prefix, refs, words, ok := ParseAttachments(body)
	if !ok {
		return body, false
	}
	var b strings.Builder
	b.WriteString(prefix)
	for _, r := range refs {
		fmt.Fprintf(&b, "## %s: %s\n\n[Its text was cut from this message to fit the window. The whole of it is saved to workspace as %q: read it from there.]%s", r.Kind, r.Name, r.Path, attachmentBlockEnd)
	}
	b.WriteString(words)
	if b.Len() >= len(body) {
		return body, false
	}
	return b.String(), true
}
