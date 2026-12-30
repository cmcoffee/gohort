// Package sitehelp is gohort's index of its own pages and guides: where a
// setting lives, what it is for and how to use it, in the words the pages
// already carry (a section's title, its one-line purpose, the steps behind its
// info icon, each field's help). An agent asked "how do I" answers from it
// instead of from memory, and the Help page lists it.
//
// Nothing here is a person's data: a source builds its entries without a
// request, from text that is part of the code, so the index changes only with
// a release and is rebuilt in memory on start.
package sitehelp

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
)

// Entry is one place: a section of a page, or a part of a guide.
type Entry struct {
	Area    string // "Administrator", "Guides"
	Group   string // the tab, or the guide's title
	Title   string // the section, or the guide's heading
	Purpose string // what it is for, in one line
	Steps   string // how to use it: the section's detail, or the guide's text
	Fields  []string
	Link    string // root-relative, "" when the place has no page to open
	// AdminOnly marks a place only an administrator can open. Anyone else
	// is told it exists and that their administrator sets it, and nothing
	// of its steps.
	AdminOnly bool
}

// Where is the place as a path a person can follow: Area > Group > Title.
func (e Entry) Where() string {
	parts := []string{}
	for _, p := range []string{e.Area, e.Group, e.Title} {
		if p = strings.TrimSpace(p); p != "" && (len(parts) == 0 || parts[len(parts)-1] != p) {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, " > ")
}

// text is what an entry is searched and embedded by.
func (e Entry) text() string {
	return e.Where() + "\n" + e.Purpose + "\n" + e.Steps + "\n" + strings.Join(e.Fields, "\n")
}

type source struct {
	name    string
	build   func() []Entry
	gen     int // bumped when the source changes
	built   int // gen its entries were built at
	entries []Entry
}

var (
	mu      sync.Mutex
	sources []*source
	gen     int // bumped by every change to any source
	built   = -1
	index   []Entry
	terms   []entryTerms
	vectors [][]float32              // nil until every entry is embedded
	vecOf   = map[string][]float32{} // by an entry's text, kept across builds

	buildMu sync.Mutex // one build at a time
)

// Register adds a source of entries, or replaces the one of the same name.
// It is built on the first search after, not now: a source's builder may
// read stores that are not open yet when it registers.
func Register(name string, build func() []Entry) {
	mu.Lock()
	defer mu.Unlock()
	gen++
	for _, s := range sources {
		if s.name == name {
			s.build, s.gen = build, s.gen+1
			return
		}
	}
	sources = append(sources, &source{name: name, build: build, gen: 1})
}

// changed marks a source to be built again at the next search. Held: mu.
func changed(name string) {
	for _, s := range sources {
		if s.name == name {
			s.gen++
			gen++
		}
	}
}

// Entries is every place in the index, built on first use.
func Entries() []Entry {
	ensure()
	mu.Lock()
	defer mu.Unlock()
	return index
}

// ensure builds the sources that changed since the index was built, and
// only those: a page viewed for the first time does not build every other
// source again.
func ensure() {
	mu.Lock()
	current := built == gen
	mu.Unlock()
	if current {
		return
	}
	buildMu.Lock()
	defer buildMu.Unlock()
	mu.Lock()
	if built == gen {
		mu.Unlock()
		return
	}
	g := gen
	type job struct {
		s   *source
		gen int
		run func() []Entry
	}
	var jobs []job
	for _, s := range sources {
		if s.built != s.gen {
			jobs = append(jobs, job{s, s.gen, s.build})
		}
	}
	mu.Unlock()

	results := make([][]Entry, len(jobs))
	for i, j := range jobs {
		results[i] = buildSource(j.s.name, j.run)
	}

	mu.Lock()
	for i, j := range jobs {
		j.s.entries, j.s.built = results[i], j.gen
	}
	var all []Entry
	for _, s := range sources {
		all = append(all, s.entries...)
	}
	ts := make([]entryTerms, len(all))
	for i, e := range all {
		ts[i] = termsOf(e)
	}
	index, terms, vectors, built = all, ts, nil, g
	doc := embedDoc
	mu.Unlock()
	go embedAll(g, all, doc)
}

// buildSource runs one source's builder. A builder that fails takes only its
// own entries out of the index.
func buildSource(name string, build func() []Entry) (out []Entry) {
	defer func() {
		if r := recover(); r != nil {
			Log("[sitehelp] building %s's entries failed: %v", name, r)
			out = nil
		}
	}()
	return build()
}

// embedDoc and embedQuery are the embedder, swapped in tests. Read and
// written under mu: the embedding runs in the background, and a test swapping
// the embedder raced the one an earlier build was still using.
var (
	embedDoc   = EmbedDocument
	embedQuery = Embed
)

// embedAll embeds the index in the background with doc, the embedder as it
// was when the build started, reusing the vector of any entry whose text was
// embedded before. Until every entry has its vector, and whenever there is no
// embedder, search matches words.
func embedAll(g int, all []Entry, doc func(context.Context, string) ([]float32, error)) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	vs := make([][]float32, len(all))
	for i, e := range all {
		text := e.text()
		mu.Lock()
		v, ok := vecOf[text]
		mu.Unlock()
		if !ok {
			var err error
			v, err = doc(ctx, text)
			if err != nil || len(v) == 0 {
				Debug("[sitehelp] no embedder, so search matches words: %v", err)
				return
			}
			mu.Lock()
			vecOf[text] = v
			mu.Unlock()
		}
		vs[i] = v
	}
	mu.Lock()
	if built == g {
		vectors = vs
		// Only what the index holds now: a text that changed is not kept.
		keep := make(map[string][]float32, len(all))
		for i, e := range all {
			keep[e.text()] = vs[i]
		}
		vecOf = keep
	}
	mu.Unlock()
}

// FromSections makes entries of a page's sections, with each one's title,
// purpose, steps and the help its fields carry. The caller fills in where
// each one is (Area, Group, Link) and who may open it.
func FromSections(secs []ui.Section) []Entry {
	var out []Entry
	for _, s := range secs {
		title := strings.TrimSpace(s.Title)
		if title == "" {
			continue
		}
		e := Entry{Title: title, Purpose: strings.TrimSpace(s.Subtitle), Steps: strings.TrimSpace(s.Detail)}
		if s.Body != nil {
			if b, err := json.Marshal(s.Body); err == nil {
				var v any
				if json.Unmarshal(b, &v) == nil {
					e.Fields = fieldHelp(v, map[string]bool{}, nil)
				}
			}
		}
		out = append(out, e)
	}
	return out
}

// maxFields bounds what one section contributes from its fields.
const maxFields = 40

// fieldHelp collects "Label: help" for every field in a section's body that
// explains itself, and "Title: subtitle" for every titled part of it.
// Values, placeholders and options are left out: they are a page's data or
// a sample, not what the place is for.
func fieldHelp(v any, seen map[string]bool, out []string) []string {
	switch t := v.(type) {
	case map[string]any:
		add := func(name string, keys ...string) {
			name = strings.TrimSpace(name)
			var says []string
			for _, k := range keys {
				if s, _ := t[k].(string); strings.TrimSpace(s) != "" {
					says = append(says, strings.TrimSpace(s))
				}
			}
			if name == "" || len(says) == 0 || len(out) >= maxFields {
				return
			}
			line := name + ": " + strings.Join(says, " ")
			if !seen[line] {
				seen[line] = true
				out = append(out, line)
			}
		}
		label, _ := t["label"].(string)
		add(label, "help", "detail")
		title, _ := t["title"].(string)
		add(title, "subtitle", "detail", "intro")
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out = fieldHelp(t[k], seen, out)
		}
	case []any:
		for _, x := range t {
			out = fieldHelp(x, seen, out)
		}
	}
	return out
}

// Hit is a place that matched, best first.
type Hit struct {
	Entry
	Score float32
}

// similarity is how close a question's meaning must come to an entry's for
// the embedder to call it a match: the tool index's bar.
const similarity = 0.30

// Search finds the k places that best answer query: by meaning when the
// embedder has indexed every entry, by words when it has not or when meaning
// finds nothing. Empty when nothing in the index covers it.
func Search(ctx context.Context, query string, k int) []Hit {
	query = strings.TrimSpace(query)
	if query == "" || k <= 0 {
		return nil
	}
	ensure()
	mu.Lock()
	all, ts, vs, embedQuery := index, terms, vectors, embedQuery
	mu.Unlock()
	q := queryTerms(query)
	var hits []Hit
	if vs != nil {
		if qv, err := embedQuery(ctx, query); err == nil && len(qv) > 0 {
			for i, e := range all {
				s := Cosine(qv, vs[i])
				if s < similarity {
					continue
				}
				_, matched := ts[i].score(q)
				hits = append(hits, Hit{e, s + 0.01*float32(matched)})
			}
		}
	}
	if len(hits) == 0 {
		for i, e := range all {
			if s, ok := ts[i].match(q); ok {
				hits = append(hits, Hit{e, s})
			}
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}

// entryTerms are an entry's words, by how much a match on each one counts.
type entryTerms struct {
	title, place, purpose, body map[string]bool
}

func termsOf(e Entry) entryTerms {
	return entryTerms{
		title:   termSet(e.Title),
		place:   termSet(e.Area + " " + e.Group),
		purpose: termSet(e.Purpose),
		body:    termSet(e.Steps + " " + strings.Join(e.Fields, " ")),
	}
}

// score weighs each of the question's words by where in the entry it
// appears, and counts how many of them appear at all.
func (t entryTerms) score(q []string) (float32, int) {
	var s float32
	matched := 0
	for _, w := range q {
		hit := false
		for _, part := range []struct {
			set    map[string]bool
			weight float32
		}{{t.title, 3}, {t.place, 2}, {t.purpose, 2}, {t.body, 1}} {
			if part.set[w] {
				s += part.weight
				hit = true
			}
		}
		if hit {
			matched++
		}
	}
	return s, matched
}

// match is a word match: at least half the question's words appear in the
// entry, or a third when one of them is its title. A question that shares one
// common word with a place is not answered by it.
func (t entryTerms) match(q []string) (float32, bool) {
	if len(q) == 0 {
		return 0, false
	}
	s, matched := t.score(q)
	inTitle := false
	for _, w := range q {
		inTitle = inTitle || t.title[w]
	}
	if matched == 0 || (matched*2 < len(q) && !(inTitle && matched*3 >= len(q))) {
		return 0, false
	}
	return s * float32(matched) / float32(len(q)), true
}

// stopWords say how a question is asked, not what it is about.
var stopWords = map[string]bool{
	"the": true, "and": true, "for": true, "how": true, "what": true, "where": true, "when": true,
	"which": true, "who": true, "why": true, "can": true, "could": true, "would": true, "should": true,
	"does": true, "did": true, "this": true, "that": true, "with": true, "from": true, "into": true,
	"are": true, "was": true, "you": true, "your": true, "our": true, "its": true, "there": true,
	"want": true, "need": true, "get": true, "use": true, "make": true, "find": true, "about": true,
	"gohort": true, "page": true, "able": true, "way": true, "set": true, "have": true, "has": true,
}

func queryTerms(s string) []string {
	var out []string
	seen := map[string]bool{}
	for w := range termSet(s) {
		if !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	sort.Strings(out)
	return out
}

func termSet(s string) map[string]bool {
	set := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if len(w) < 3 || stopWords[w] {
			continue
		}
		set[stem(w)] = true
	}
	return set
}

// stem folds the common English endings, so "credentials" finds
// "Credential" and "scheduling" finds "Schedule".
func stem(w string) string {
	for _, end := range []string{"ing", "ies", "es", "ed", "s"} {
		if len(w) > len(end)+3 && strings.HasSuffix(w, end) {
			w = strings.TrimSuffix(w, end)
			if end == "ies" {
				w += "y"
			}
			break
		}
	}
	return strings.TrimSuffix(w, "e")
}
