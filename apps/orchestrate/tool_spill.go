// Tool-result spill: when a tool returns a body larger than the
// inline cap, write the full body to the session's workspace and
// hand the LLM back a short stub describing what was spilled and how
// to query it (head / tail / grep / read_lines / stat). Prevents one
// fat result (a giant log read, a verbose sub-agent transcript, an
// unbounded pipeline output) from filling the model's context window
// in a single round.
//
// Why a wrap-layer concern, not per-tool: every author would have to
// remember to cap their output, and the framework can't trust that
// they will. Catching it once at the dispatch boundary covers all
// tools — registered ChatTools, temp tools, sub-agent dispatches,
// future authors, third-party additions — with no per-author work.

package orchestrate

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/media"
	"github.com/cmcoffee/gohort/core/safefile"
)

// spillThresholdBytes is the inline cap. Anything above this gets
// spilled. Sized at 100 KB (~25k tokens, ~12% of a 200K context
// window): big enough that normal tool outputs — news aggregations,
// full-page fetches, structured JSON dumps, multi-paragraph
// summaries — pass through inline as the LLM expects, small enough
// to catch the real failure modes (a megabyte log read, a multi-MB
// pipeline aggregation, a runaway sub-agent transcript) before they
// blow the window.
//
// The original 503k-token incident was 2 MB in a single message;
// any cap south of ~250 KB would have prevented it. 100 KB is the
// "noisy outputs still feel normal; obviously-huge ones get caught"
// sweet spot. Tune up or down per real-world observation.
func spillThresholdBytes() int { return TuneInt("tune_spill_threshold_bytes") }

func init() {
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_spill_threshold_bytes", Category: "Tools & background work", Label: "Tool-result spill threshold (bytes)", Help: "Tool results larger than this spill to a workspace file.", Kind: KindInt, Default: 102400, Min: 8192, Max: 10485760})
	RegisterTunable(TunableSpec{App: "/orchestrate", Key: "tune_attachment_spill_threshold_bytes", Category: "Tools & background work", Label: "Attachment spill threshold (bytes)", Help: "Attachments larger than this spill to a workspace file.", Kind: KindInt, Default: 102400, Min: 8192, Max: 10485760})
}

// spillHeadBytes / spillTailBytes are sampled from the start/end of
// the original body and embedded in the stub. Sized so the LLM gets
// a real look at the shape — a CSV header + first few rows, the
// opening of a structured doc, the first chunk of a log — not just
// a teaser. Stub total is ~6 KB; small relative to the threshold,
// large enough to often answer the question without a follow-up
// query at all.
const (
	spillHeadBytes = 4000
	spillTailBytes = 1000
)

// spillDirName is the per-workspace subdir under which spilled
// bodies land. Keeps them visually separated from user-written
// files so a `workspace ls` doesn't drown in framework artifacts.
const spillDirName = ".tool_spill"

// spillCounter disambiguates spill filenames within a single second.
// Atomic so concurrent tool dispatches in the same turn don't collide.
var spillCounter uint64

// maybeSpillToolResult inspects a tool result. If it's large enough
// to warrant a spill (and there's a usable session workspace), it
// writes the full body to disk under <workspace>/.tool_spill/ and
// returns a stub plus ok=true. Otherwise returns ("", false) and the
// caller keeps the original body.
//
// Failures (no workspace, mkdir error, write error) silently fall
// through to ok=false — a failed spill must NOT lose the original
// result, since "smaller-than-ideal context" is strictly better than
// "tool call appeared to return nothing." The Log line surfaces the
// failure for operator diagnosis.
func maybeSpillToolResult(sess *ToolSession, toolName, body string) (string, bool) {
	if len(body) <= spillThresholdBytes() {
		return "", false
	}
	if sess == nil {
		return "", false
	}
	wsDir := strings.TrimSpace(sess.WorkspaceDir)
	if wsDir == "" {
		// Auto-mint a workspace so spill always has a place to land.
		// Without this, sub-agent dispatches and other paths that
		// don't pre-mint a workspace would lose the guard.
		dir, err := EnsureSessionWorkspace(sess)
		if err != nil {
			Log("[spill] no workspace for %s and auto-mint failed: %v, returning body as-is (%d bytes)", toolName, err, len(body))
			return "", false
		}
		wsDir = dir
	}
	spillDir := filepath.Join(wsDir, spillDirName)
	if err := safefile.MkdirAllIn(wsDir, spillDir, 0700); err != nil {
		Log("[spill] mkdir %s failed: %v, returning body as-is", spillDir, err)
		return "", false
	}
	// The FILE holds what the tool returned, not how it was framed for the
	// model: the untrusted-content banner and an HTTP status line made a JSON
	// body unparseable, and an agent spent a dozen calls failing to pull the
	// audio out of a 262KB response it had in full. The stub below keeps the
	// banner, and reading the file back through workspace is fenced again.
	raw, cleaned := spillFileBody(body)
	cut := strings.Contains(body, spillCutMarker)
	fname := spillFilename(toolName, raw)
	abs := filepath.Join(spillDir, fname)
	// Through the workspace: a run may have left the spill folder a link.
	if err := safefile.WriteFileIn(wsDir, abs, []byte(raw), 0600); err != nil {
		Log("[spill] write %s failed: %v, returning body as-is", abs, err)
		return "", false
	}
	rel := filepath.Join(spillDirName, fname)
	// The same body is kept for read_output as well, as the tool returned it
	// (its fence included, which read_output carries onto every reply), so
	// the agent searches it with grep, exclude, group and a time window
	// rather than through a shell. The file stays for scripts.
	id := KeepOutput(body)
	stub := renderSpillStub(toolName, rel, body, id)
	switch {
	case cut:
		// A cut body is not "ready to parse": decoded, it is a fragment, and
		// an agent handed one to the user as the full track.
		stub = strings.Replace(stub, "Full body saved to workspace as", "It was CUT SHORT at the size limit before it reached you, so the file holds only the part that came back, NOT the whole response. Anything taken from it (decoded audio or an image, a parsed list) is incomplete: do not present it as the whole result. The part that came back is saved to workspace as", 1)
	case cleaned:
		stub = strings.Replace(stub, "Full body saved to workspace as", "The raw response body (no banner or status line, ready to parse) is saved to workspace as", 1)
	}
	Log("[spill] %s → %s (%d bytes, stub=%d bytes)", toolName, rel, len(body), len(stub))
	return stub, true
}

// spillCaptureBytes is how much of one body read_output keeps
// (spilledOutputEntryBytes in core/paged_output.go); a larger body is kept
// from its head, and the stub says the file holds the rest.
const spillCaptureBytes = 2 << 20

// spillCutMarker opens the line a size cap puts after a body it cut.
const spillCutMarker = "\n... [TRUNCATED"

// spillStatusLine is an HTTP status line an api tool puts ahead of the body.
var spillStatusLine = regexp.MustCompile(`^HTTP(?:/[0-9.]+)? [0-9]{3}[^\n{\[<]*`)

// spillFileBody is what a spill file holds: the tool's own output with the
// framing taken off the front. The untrusted-content banner (any number of
// them), and a leading HTTP status line when what follows is a structured
// body (JSON or XML), since that line is what stops the file parsing. Plain
// text keeps its status line: nothing parses it, and it says how the call went.
// Off the back come a cut marker and the broken-tool note, which are about
// the body and not part of it. Reports whether anything was removed.
func spillFileBody(body string) (string, bool) {
	out := body
	if i := strings.Index(out, spillCutMarker); i >= 0 {
		out = out[:i]
	}
	if i := strings.LastIndex(out, "\n\nNote: "); i >= 0 && strings.Contains(out[i:], toolFailureNoteMarker) {
		out = out[:i]
	}
	out = stripResultFence(out)
	out = strings.TrimLeft(out, " \t\r\n")
	if loc := spillStatusLine.FindStringIndex(out); loc != nil {
		rest := strings.TrimLeft(out[loc[1]:], " \t\r\n")
		if strings.HasPrefix(rest, "{") || strings.HasPrefix(rest, "[") || strings.HasPrefix(rest, "<") {
			out = rest
		}
	}
	return out, out != body
}

// renderSpillStub builds the LLM-facing replacement: header + head
// sample + tail sample + actionable directive. The directive names
// the workspace query actions explicitly so the LLM doesn't have to
// remember the API surface — the message itself documents the next
// move.
func renderSpillStub(toolName, rel, body, id string) string {
	head := body
	if len(head) > spillHeadBytes {
		head = head[:spillHeadBytes]
	}
	var tail string
	if len(body) > spillHeadBytes+spillTailBytes {
		tail = body[len(body)-spillTailBytes:]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[Tool %q returned %d bytes: too large to inline. Full body saved to workspace as %q.]\n",
		toolName, len(body), rel)
	fmt.Fprintf(&b, "\n--- first %d bytes ---\n%s\n", min2(len(body), spillHeadBytes), head)
	if tail != "" {
		fmt.Fprintf(&b, "\n--- last %d bytes ---\n%s\n", spillTailBytes, tail)
	}
	b.WriteString("\n--- next ---\n")
	b.WriteString("Read the rest with read_output, without re-running anything:\n")
	fmt.Fprintf(&b, "  read_output(output_id=%q, grep=\"...\")      → the matching lines; add exclude=\"...\" for \"but not\", context=N for lines around\n", id)
	fmt.Fprintf(&b, "  read_output(output_id=%q, group=true)       → every line grouped by shape, with counts (add grep to group only those)\n", id)
	fmt.Fprintf(&b, "  read_output(output_id=%q, count=true, grep=\"...\") → how many lines match\n", id)
	fmt.Fprintf(&b, "  read_output(output_id=%q, offset=N)         → a window from character N; since/until narrow any of these by time\n", id)
	if len(body) > spillCaptureBytes {
		fmt.Fprintf(&b, "read_output holds the first %d MB of it; the file holds all of it.\n", spillCaptureBytes>>20)
	}
	fmt.Fprintf(&b, "The whole body is also the workspace file %q: for a script (parsing JSON, arithmetic) use workspace(action=\"run\") on it, or workspace stat/head/tail/read_lines/grep.\n", rel)
	b.WriteString("Don't re-call the original tool: its full output is already kept.")
	return b.String()
}

// spillFilename names the spill file: <tool>_<unix-secs>_<counter>.txt.
// Tool name first so an `ls` shows what produced each file at a
// glance; unix-secs + counter make it unique even under burst
// concurrent dispatches.
func spillFilename(toolName, body string) string {
	clean := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
			return r
		}
		return '_'
	}, toolName)
	if clean == "" {
		clean = "tool"
	}
	n := atomic.AddUint64(&spillCounter, 1)
	ext := sniffExt(body)
	return fmt.Sprintf("%s_%d_%d%s", clean, time.Now().Unix(), n, ext)
}

// sniffExt picks an extension based on the body's first few bytes.
// Keeps the on-disk file human-recognizable in an `ls` so the
// operator (or the LLM glancing at workspace contents) can tell
// "this was JSON" without opening it. Heuristic — falls back to .txt.
func sniffExt(body string) string {
	s := strings.TrimSpace(body)
	if len(s) == 0 {
		return ".txt"
	}
	switch s[0] {
	case '{', '[':
		return ".json"
	case '<':
		lower := strings.ToLower(s)
		if strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html") {
			return ".html"
		}
		return ".xml"
	}
	return ".txt"
}

func min2(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// --- attachment spill ---

// attachmentSpillThresholdBytes is the inline cap for user-uploaded
// attachments. Matches the tool-result threshold (100 KB) — small
// attachments stay inline as the user intended; only the genuinely
// large ones (a 50+ page PDF, a multi-MB transcript) get spilled to
// a queryable workspace file. Attachments are user-intentional so
// the bar is the same as for tool results, not stricter.
func attachmentSpillThresholdBytes() int { return TuneInt("tune_attachment_spill_threshold_bytes") }

// attachmentSpillDirName is where extracted attachment text lands
// inside the session workspace.
const attachmentSpillDirName = ".attachments"

// buildAttachmentPreamble formats the per-attachment block prepended
// to the user message. Small attachments inline verbatim via the
// existing FormatAttachmentPreamble. Large ones spill the extracted
// text to <workspace>/.attachments/<name>.txt and inject a stub: head
// sample + tail sample + path + directive to use workspace stat/head/
// grep/read_lines/tail. Same vocabulary the LLM already uses for the
// tool-result spill — one set of muscle memory covers both.
//
// Falls back to inline whenever the spill plumbing fails (no
// workspace and auto-mint failed, mkdir error, write error). A failed
// spill must NOT discard the attachment; inlining a large body is a
// worse outcome than the spill stub, but it's better than dropping
// the user's content entirely.
func buildAttachmentPreamble(sess *ToolSession, name, mime, text string) string {
	// Every attachment's text is saved, the small ones too: inlined, it lives
	// in this one message, and when the message leaves the window the file
	// goes with it. Observed: a 55 KB log attached beside two large ones was
	// gone by the second turn; the agent said it was never sent, and asked
	// again, quoted a line from it that it never had. Saved, the message names
	// the copy, and a tight window can cut the inlined text and keep the path
	// (media.ShrinkAttachmentPreviews).
	rel, saved := saveAttachmentText(sess, name, text)
	small := len(text) <= attachmentSpillThresholdBytes()
	// Audio transcripts are special: even when long, the agent prompt in
	// FormatAttachmentPreamble specifically tells the LLM "this IS the
	// complete transcript, don't try to re-transcribe." Spilling would lose
	// that directive, so a transcript stays inline at any length.
	if small || isAudioMime(mime, name) || !saved {
		block := FormatAttachmentPreamble(name, mime, text)
		if saved {
			block = withAttachmentSavedNote(block, rel)
		}
		return block
	}
	stub := renderAttachmentStub(name, mime, rel, text)
	Log("[attachment_spill] %q → %s (%d bytes extracted, stub=%d bytes)", name, rel, len(text), len(stub))
	return stub
}

// saveAttachmentText writes an attachment's extracted text to the
// conversation's workspace (.attachments/) and says where, relative to it.
// false when it could not be saved: the caller inlines the text, since a
// failed save must not discard the person's file.
func saveAttachmentText(sess *ToolSession, name, text string) (string, bool) {
	wsDir := strings.TrimSpace(sess.WorkspaceDir)
	if wsDir == "" {
		dir, err := EnsureSessionWorkspace(sess)
		if err != nil {
			Log("[attachment_spill] no workspace for %q and auto-mint failed: %v, inlining %d bytes", name, err, len(text))
			return "", false
		}
		wsDir = dir
	}
	spillDir := filepath.Join(wsDir, attachmentSpillDirName)
	if err := safefile.MkdirAllIn(wsDir, spillDir, 0700); err != nil {
		Log("[attachment_spill] mkdir %s failed: %v, inlining", spillDir, err)
		return "", false
	}
	fname := attachmentSpillFilename(name)
	abs := filepath.Join(spillDir, fname)
	if err := safefile.WriteFileIn(wsDir, abs, []byte(text), 0600); err != nil {
		Log("[attachment_spill] write %s failed: %v, inlining", abs, err)
		return "", false
	}
	return filepath.Join(attachmentSpillDirName, fname), true
}

// withAttachmentSavedNote puts the saved copy's line under an inlined block's
// heading, where media.ParseAttachments looks for it.
func withAttachmentSavedNote(block, rel string) string {
	head, body, ok := strings.Cut(block, "\n\n")
	if !ok {
		return block
	}
	return head + "\n\n" + media.AttachmentSavedNote(rel) + "\n\n" + body
}

// renderAttachmentStub formats the inline block for a spilled
// attachment. Same vocabulary as renderSpillStub (head sample, tail
// sample, workspace query directives) so the LLM doesn't need to
// learn a second pattern.
func renderAttachmentStub(name, mime, rel, text string) string {
	head := text
	if len(head) > spillHeadBytes {
		head = head[:spillHeadBytes]
	}
	var tail string
	if len(text) > spillHeadBytes+spillTailBytes {
		tail = text[len(text)-spillTailBytes:]
	}
	// Rough page estimate for PDFs at ~3000 chars/page average. Hint
	// only — useful for "this is a 50-page document" intuition.
	pageHint := ""
	if strings.Contains(strings.ToLower(mime), "pdf") || strings.HasSuffix(strings.ToLower(name), ".pdf") {
		pages := (len(text) + 2999) / 3000
		pageHint = fmt.Sprintf(" (~%d pages)", pages)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## Attached document: %s%s\n\n", name, pageHint)
	fmt.Fprintf(&b, "[Document text is %d characters: too large to inline. Full extracted text saved to workspace as %q.]\n",
		len(text), rel)
	fmt.Fprintf(&b, "\n--- first %d characters ---\n%s\n", min2(len(text), spillHeadBytes), head)
	if tail != "" {
		fmt.Fprintf(&b, "\n--- last %d characters ---\n%s\n", spillTailBytes, tail)
	}
	b.WriteString("\n--- query the rest with these workspace actions ---\n")
	fmt.Fprintf(&b, "  workspace(action=\"stat\", path=%q)              → size, line count, kind hint\n", rel)
	fmt.Fprintf(&b, "  workspace(action=\"head\", path=%q, lines=N)      → first N lines\n", rel)
	fmt.Fprintf(&b, "  workspace(action=\"tail\", path=%q, lines=N)      → last N lines\n", rel)
	fmt.Fprintf(&b, "  workspace(action=\"read_lines\", path=%q, start=A, end=B) → lines A–B\n", rel)
	fmt.Fprintf(&b, "  workspace(action=\"grep\", path=%q, pattern=\"...\")  → matching lines (RE2)\n", rel)
	b.WriteString("Reach for grep when looking for a specific section; head/tail for orientation; read_lines once you know roughly where the answer is. Don't pull the whole document in: pull the slice that answers the question.\n\n---\n\n")
	return b.String()
}

// attachmentSpillFilename produces a workspace-safe filename from
// the user's attachment name. Preserves the readable stem so an `ls`
// of .attachments shows what the user uploaded. Always ends in .txt
// — the extracted plaintext doesn't preserve the original format.
func attachmentSpillFilename(name string) string {
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	clean := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
			return r
		}
		return '_'
	}, stem)
	if clean == "" {
		clean = "attachment"
	}
	// A counter suffix disambiguates multiple uploads with the same
	// name in one turn (e.g. two "report.pdf" attachments).
	n := atomic.AddUint64(&spillCounter, 1)
	return fmt.Sprintf("%s_%d.txt", clean, n)
}

// isAudioMime reports whether an attachment is audio (so the spill
// helper can keep the special transcript framing inline).
func isAudioMime(mime, name string) bool {
	lower := strings.ToLower(mime)
	if strings.HasPrefix(lower, "audio/") {
		return true
	}
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".mp3", ".wav", ".m4a", ".ogg", ".flac", ".aac", ".wma", ".opus":
		return true
	}
	return false
}
