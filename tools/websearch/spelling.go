package websearch

// The spelling the results use where the query says otherwise. A search
// engine serving Google's results (Serper) corrects a misspelled query
// without saying so: the results come back for the corrected word, and an
// agent reading them never learns the user's word was not the one searched.
// This finds it in code, no model call: a word of the query that no result
// has, beside a word one or two letters from it that several results have.
// The agent is told what the results spell and asked to put it to the user,
// never to swap it in, since a model left to correct spellings itself
// "fixes" names it has not seen.
//
// Replayed over 2,074 logged searches before it was built: one false alarm
// (two real words, funders and founders), and of 6,569 typos planted into
// those searches' own queries, 78% were named back to the right word.

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// respelling is one word the results spell otherwise: the query's word,
// the results' word, and in how many of how many results it was found.
type respelling struct {
	query, results string
	found, of      int
}

// spellingCommonWords are words a query often has and its results need not:
// left out, so a near word in the results is never read as their spelling.
var spellingCommonWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields("about above after again against among their there these those which while where would could should other being under until within without through during before between because every first second third great never often since still today using whose years month latest recent review reviews official update updates guide price prices quote quotes news headlines best compare versus") {
		spellingCommonWords[w] = true
	}
}

// spellingEndings are the endings a word takes without being another word:
// two words that are the same less one of these are one word in two forms.
var spellingEndings = strings.Fields("s es ed er ers ing ings ure ures ence ent ency ion ions ly ee ees e y ies ic ical ist ists ism")

// spellingQuoted is a phrase the query asked for exactly: its spelling is
// the user's choice, not a slip.
var spellingQuoted = regexp.MustCompile(`"[^"]*"`)

// resultsSpelling is what the results spell where the query says otherwise,
// at most two words, nothing when fewer than three results came back. A
// query word counts when it has five letters or more, no digit (a model or
// version name), is no common word and is not in quotes or an operator
// (site:). It is one the results spell otherwise when no result has it and
// a word one letter from it (two for a word of eight or more; a swap of two
// neighbours is one) is in at least two results, not merely another form of
// it (an ending, or a prefix such as re-).
func resultsSpelling(query, results string) []respelling {
	texts := resultTexts(results)
	if len(texts) < 3 {
		return nil
	}
	all := strings.ToLower(strings.Join(texts, "\n"))
	var out []respelling
	seen := map[string]bool{}
	for _, qw := range spellingQueryWords(query) {
		if seen[qw] || strings.Contains(all, qw) {
			continue
		}
		seen[qw] = true
		if w, n := nearestSpelling(qw, texts); n >= 2 {
			out = append(out, respelling{query: qw, results: w, found: n, of: len(texts)})
			if len(out) == 2 {
				break
			}
		}
	}
	return out
}

// nearestSpelling is the word near qw found in the most results, and in how
// many; the first in order when two are found as often.
func nearestSpelling(qw string, texts []string) (string, int) {
	qr := []rune(qw)
	limit := 1
	if len(qr) >= 8 {
		limit = 2
	}
	count := map[string]int{}
	for _, text := range texts {
		in := map[string]bool{}
		for _, w := range spellingWords(text) {
			if in[w] || hasDigit(w) || oneWord(w, qw) {
				continue
			}
			if editDistance(qr, []rune(w)) <= limit {
				in[w] = true
				count[w]++
			}
		}
	}
	best, most := "", 0
	for w, n := range count {
		if n > most || (n == most && w < best) {
			best, most = w, n
		}
	}
	return best, most
}

// resultTexts is each numbered result's title and snippet, without its
// link (or the note standing in for one) and its published date.
func resultTexts(results string) []string {
	var out []string
	for _, block := range strings.Split(results, "\n\n") {
		lines := strings.Split(strings.TrimSpace(block), "\n")
		title := strings.TrimSpace(lines[0])
		i := strings.Index(title, ". ")
		if i < 1 || i > 3 {
			continue
		}
		text := title[i+2:]
		if len(lines) > 2 {
			text += "\n" + strings.Join(lines[2:], "\n")
		}
		out = append(out, publishedMarkerRE.ReplaceAllString(text, ""))
	}
	return out
}

// spellingQueryWords are the query's words that may be misspelled.
func spellingQueryWords(query string) []string {
	var out []string
	for _, f := range strings.Fields(spellingQuoted.ReplaceAllString(query, " ")) {
		if strings.Contains(f, ":") {
			continue
		}
		for _, w := range spellingWords(f) {
			if len([]rune(w)) >= 5 && !hasDigit(w) && !spellingCommonWords[w] {
				out = append(out, w)
			}
		}
	}
	return out
}

// spellingWords is s in lower case, cut into its words: letters and digits
// in any script.
func spellingWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func hasDigit(w string) bool {
	return strings.IndexFunc(w, unicode.IsDigit) >= 0
}

// oneWord is two words that are one in two forms: one begins or ends with
// the other (licence, licensee; opening, reopening), or they are the same
// less an ending (efficiency, efficient; removed, removes).
func oneWord(a, b string) bool {
	if strings.HasPrefix(a, b) || strings.HasPrefix(b, a) || strings.HasSuffix(a, b) || strings.HasSuffix(b, a) {
		return true
	}
	sb := wordStems(b)
	for s := range wordStems(a) {
		if sb[s] {
			return true
		}
	}
	return false
}

// wordStems is w and w less each ending it has, keeping three letters.
func wordStems(w string) map[string]bool {
	out := map[string]bool{w: true}
	for _, e := range spellingEndings {
		if strings.HasSuffix(w, e) && len(w)-len(e) >= 3 {
			out[w[:len(w)-len(e)]] = true
		}
	}
	return out
}

// editDistance is how many letters it takes to make a into b: each one
// added, dropped or changed, and two neighbours swapped, counting one.
func editDistance(a, b []rune) int {
	d := make([][]int, len(a)+1)
	for i := range d {
		d[i] = make([]int, len(b)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			change := 1
			if a[i-1] == b[j-1] {
				change = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+change)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(a)][len(b)]
}

// respellingNote says what the results spell, for the agent to put to the
// user: the results' words, not a guess, and never swapped in.
func respellingNote(rs []respelling) string {
	parts := make([]string, len(rs))
	for i, r := range rs {
		where := "where the query says"
		if i > 0 {
			where = "where it says"
		}
		parts[i] = fmt.Sprintf("%q %s %q", r.results, where, r.query)
	}
	return "The results spell " + strings.Join(parts, ", and ") + ": the search engine may have searched that spelling instead. If the answer depends on the spelling, tell the user and ask which they meant; do not swap it in yourself."
}
