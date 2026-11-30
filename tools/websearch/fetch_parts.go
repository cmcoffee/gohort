package websearch

import (
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	. "github.com/cmcoffee/gohort/core"
)

// A page's text reaches the agent fetchPartSize characters at a time. The page
// is read once, whole, and kept for fetchURLCacheTTL; offset asks for the part
// starting there, served from what was kept, so reading on costs no second
// request to the site. Before this a page was cut at 8000 characters with
// nothing to say so unless the agent had a workspace and a tool that reads
// files, and the full text came from fetching the page a second time.

// fetchPartSize is how much of a page's text one fetch_url result carries.
const fetchPartSize = 8000

// fetchedPage is a page as fetch_url read it, kept so its later parts can be
// served without fetching it again.
type fetchedPage struct {
	text string
	meta SourceMeta
	via  string
	mime string
	at   time.Time
}

// keptPages holds the pages read lately, by person and URL: what one person's
// agent fetched is not served to another's. Bounded by count; the oldest go
// first.
var (
	keptPagesMu sync.Mutex
	keptPages   = map[string]fetchedPage{}
)

const keptPagesMax = 64

func keptPageKey(user, target string) string { return user + "\x00" + target }

// keepPage remembers a page read whole.
func keepPage(user, target string, p fetchedPage) {
	keptPagesMu.Lock()
	defer keptPagesMu.Unlock()
	if len(keptPages) >= keptPagesMax {
		oldest, at := "", time.Time{}
		for k, v := range keptPages {
			if oldest == "" || v.at.Before(at) {
				oldest, at = k, v.at
			}
		}
		delete(keptPages, oldest)
	}
	p.at = time.Now()
	keptPages[keptPageKey(user, target)] = p
}

// keptPage is a page read whole within fetchURLCacheTTL, if there is one.
func keptPage(user, target string) (fetchedPage, bool) {
	keptPagesMu.Lock()
	defer keptPagesMu.Unlock()
	p, ok := keptPages[keptPageKey(user, target)]
	if !ok || time.Since(p.at) > fetchURLCacheTTL {
		return fetchedPage{}, false
	}
	return p, true
}

// pagePart is the part of text starting at offset: at most fetchPartSize
// characters, ended at a word where one falls in its second half, and never
// inside a character. start and end are its place in text.
func pagePart(text string, offset int) (part string, start, end int) {
	if offset < 0 {
		offset = 0
	}
	if offset > len(text) {
		offset = len(text)
	}
	for offset < len(text) && !utf8.RuneStart(text[offset]) {
		offset++
	}
	start, end = offset, offset+fetchPartSize
	if end >= len(text) {
		return text[start:], start, len(text)
	}
	if i := strings.LastIndexAny(text[start:end], " \n\t"); i > fetchPartSize/2 {
		end = start + i + 1
	}
	for end > start && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[start:end], start, end
}

// partHeader is how the result names what it carries: the length when it is
// the whole page, else which characters of how many (1-based, as people
// count).
func partHeader(start, end, total int) string {
	if start == 0 && end >= total {
		return fmt.Sprintf("%d chars", total)
	}
	return fmt.Sprintf("characters %d-%d of %d", start+1, end, total)
}

// partNote is what follows a part that is not the page's end: how to read on,
// and, when the whole page was also saved to the workspace, where and what
// reads it. Opens with "[Truncated:" so the source extractor knows it as the
// tool's words, not the page's.
func partNote(sess *ToolSession, end, total int, savedAt string) string {
	if end >= total {
		return ""
	}
	note := fmt.Sprintf("\n\n[Truncated: this is up to character %d of %d. For the next part, call fetch_url again with the same url and offset=%d.", end, total, end)
	if savedAt != "" && sess != nil {
		switch {
		case sess.HasTool("workspace"):
			note += fmt.Sprintf(" The whole page is also saved at %s: workspace(action=\"grep\") finds a passage in it and workspace(action=\"read_lines\") reads around it.", savedAt)
		default:
			if reader := sess.FirstAvailableTool("read_file", "shell", "python", "run_local"); reader != "" {
				note += fmt.Sprintf(" The whole page is also saved at %s, readable with %s.", savedAt, reader)
			}
		}
	}
	return note + "]"
}
