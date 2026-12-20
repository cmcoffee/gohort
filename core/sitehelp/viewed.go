package sitehelp

import (
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
)

// The pages a person sees are built for them (their integrations, their
// keys, the agent they opened), so no pass at start can build them. A page
// that sets ui.Page.Help is collected as people view it instead: each
// section's title, the steps behind its info icon and its fields' help.
//
// Its one-line purpose is not kept, since a page may write it for the
// viewer ("beside your username, ..."), and any line naming the viewer is
// dropped, so what one person's view of a page says about them never
// reaches anyone else through the index. The rest is the page's own fixed
// words, the same for everyone.
//
// A page that shows one record (PageHelp.Link set: an agent, a collection)
// can also carry that record's data in its words (which apps granted this
// agent what), and no name filter knows it. So there a title, a line of
// steps or a field's help is kept only once it has been seen, word for
// word, on two different records: what varies by record never is.

func init() {
	ui.OnHelpPageViewed(collect)
	Register(viewedSource, viewedEntries)
}

const viewedSource = "viewed"

// maxViewed bounds the places views can add, so a page whose section titles
// turn out to carry a record's name cannot grow the index without end.
const maxViewed = 600

var viewed = map[string]Entry{}

func viewedEntries() []Entry {
	mu.Lock()
	defer mu.Unlock()
	out := make([]Entry, 0, len(viewed))
	for _, e := range viewed {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Where() < out[j].Where() })
	return out
}

// collect files one view of a page. A section seen before is added to:
// someone with more of it turned on sees more of its fields.
func collect(r *http.Request, p ui.Page) {
	h := p.Help
	viewer := AuthCurrentUser(r)
	if h == nil || viewer == "" || strings.TrimSpace(h.Area) == "" {
		return
	}
	names := []string{viewer}
	if db := authStore(); db != nil {
		if u, ok := AuthGetUser(db, viewer); ok && len(strings.TrimSpace(u.DisplayName)) >= 3 {
			names = append(names, strings.TrimSpace(u.DisplayName))
		}
	}
	mentions := namesPattern(names)
	path := pagePath(r)

	var found []Entry
	for _, s := range p.Sections {
		title := strings.TrimSpace(s.Title)
		if title == "" || mentions.MatchString(title) {
			continue
		}
		es := FromSections([]ui.Section{s})
		if len(es) == 0 {
			continue
		}
		e := es[0]
		e.Purpose = ""
		e.Steps = withoutLines(e.Steps, mentions)
		e.Fields = withoutItems(e.Fields, mentions)
		e.Area, e.Group = strings.TrimSpace(h.Area), strings.TrimSpace(h.Group)
		switch {
		case h.Link != "":
			e.Link = h.Link
		case p.Tabbed && s.Group != "":
			e.Link = path + ui.SectionOnTab(s.Group, title)
		default:
			e.Link = path + "#" + ui.SectionSlug(title)
		}
		if e.Group == "" && p.Tabbed {
			e.Group = s.Group
		}
		found = append(found, e)
	}

	mu.Lock()
	defer mu.Unlock()
	grew := false
	for _, e := range found {
		if h.Link != "" {
			var ok bool
			if e, ok = onTwoRecords(e, path); !ok {
				continue
			}
		}
		key := e.Where()
		was, seen := viewed[key]
		switch {
		case !seen && len(viewed) >= maxViewed:
			continue
		case !seen:
			viewed[key] = e
			grew = true
		default:
			if merged, more := mergeFields(was, e); more {
				viewed[key] = merged
				grew = true
			}
		}
	}
	if grew {
		changed(viewedSource)
	}
}

// seenOn is, for a section of a record's page, each piece of it (its
// title, a line of its steps, a field's help) and the records it has been
// seen on. Held: mu.
var seenOn = map[string]map[string]map[string]bool{}

// onTwoRecords is e with only the pieces seen on two different records, and
// whether its title has been: until then it is not a place in the index.
// Held: mu.
func onTwoRecords(e Entry, record string) (Entry, bool) {
	key := e.Area + "\x00" + e.Group + "\x00" + e.Title
	pieces, ok := seenOn[key]
	if !ok {
		if len(seenOn) >= 2*maxViewed {
			return Entry{}, false
		}
		pieces = map[string]map[string]bool{}
		seenOn[key] = pieces
	}
	confirmed := func(piece string) bool {
		on := pieces[piece]
		if on == nil {
			if len(pieces) >= 4*maxFields {
				return false
			}
			on = map[string]bool{}
			pieces[piece] = on
		}
		on[record] = true
		return len(on) >= 2
	}
	// Every piece is recorded on this record before any is judged, so the
	// first record's pieces count once a second record confirms the title.
	titled := confirmed("title")
	var steps []string
	for _, l := range strings.Split(e.Steps, "\n") {
		if strings.TrimSpace(l) == "" || confirmed("step:"+l) {
			steps = append(steps, l)
		}
	}
	e.Steps = strings.TrimSpace(strings.Join(steps, "\n"))
	var fields []string
	for _, f := range e.Fields {
		if confirmed("field:" + f) {
			fields = append(fields, f)
		}
	}
	e.Fields = fields
	return e, titled
}

// authStore is the auth store, nil before one is open.
func authStore() Database {
	if AuthDB == nil {
		return nil
	}
	return AuthDB()
}

// pagePath is the path the page was asked for, before any app stripped its
// own prefix from it.
func pagePath(r *http.Request) string {
	if u, err := url.ParseRequestURI(r.RequestURI); err == nil && u.Path != "" {
		return u.Path
	}
	return r.URL.Path
}

// namesPattern matches any of names as a word, in any case.
func namesPattern(names []string) *regexp.Regexp {
	var alts []string
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" {
			alts = append(alts, regexp.QuoteMeta(n))
		}
	}
	return regexp.MustCompile(`(?i)(^|[^\pL\pN_])(` + strings.Join(alts, "|") + `)($|[^\pL\pN_])`)
}

func withoutLines(s string, mentions *regexp.Regexp) string {
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		if !mentions.MatchString(l) {
			keep = append(keep, l)
		}
	}
	return strings.TrimSpace(strings.Join(keep, "\n"))
}

func withoutItems(items []string, mentions *regexp.Regexp) []string {
	var keep []string
	for _, it := range items {
		if !mentions.MatchString(it) {
			keep = append(keep, it)
		}
	}
	return keep
}

// mergeFields adds to a place the fields a later view showed that the
// earlier ones did not, and takes a later view's steps when they say more.
func mergeFields(was, now Entry) (Entry, bool) {
	more := false
	have := map[string]bool{}
	for _, f := range was.Fields {
		have[f] = true
	}
	for _, f := range now.Fields {
		if !have[f] && len(was.Fields) < maxFields {
			was.Fields = append(was.Fields, f)
			have[f] = true
			more = true
		}
	}
	if len(now.Steps) > len(was.Steps) {
		was.Steps, more = now.Steps, true
	}
	return was, more
}
