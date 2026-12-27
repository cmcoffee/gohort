package websearch

import (
	"fmt"
	"strings"
	"testing"
)

// numbered makes search results in the numbered shape, one per text: its
// first line the title, the rest the snippet, under a link.
func numbered(texts ...string) string {
	var b strings.Builder
	for i, t := range texts {
		if i > 0 {
			b.WriteString("\n\n")
		}
		title, snippet, _ := strings.Cut(t, "\n")
		fmt.Fprintf(&b, "%d. %s\n   https://example.org/%d\n   %s", i+1, title, i+1, snippet)
	}
	return b.String()
}

// A word of the query no result has, beside a word a swap away that every
// result has, is what the results spell: said with the query's word, the
// results' word and how many results had it.
func TestTheResultsSpellAMisspelledWord(t *testing.T) {
	results := numbered(
		"Nemotron Cascade benchmarks\nThe model scores well.",
		"Running Nemotron at home\nCascade on one card.",
		"Nemotron Cascade 3 review\nFast cascade, good benchmarks.")
	got := resultsSpelling("nemotorn cascade benchmarks", results)
	if len(got) != 1 || got[0] != (respelling{query: "nemotorn", results: "nemotron", found: 3, of: 3}) {
		t.Fatalf("got %+v", got)
	}
	note := respellingNote(got)
	for _, want := range []string{`"nemotron" where the query says "nemotorn"`, "tell the user", "do not swap it in"} {
		if !strings.Contains(note, want) {
			t.Errorf("the note lacks %q: %s", want, note)
		}
	}
}

// What the replay of the logged searches flagged before endings and
// prefixes were one word: each is a word in another form, or two real words
// apart only by an ending, and none is a misspelling.
func TestAWordInAnotherFormIsNoMisspelling(t *testing.T) {
	for _, c := range []struct{ query, results string }{
		{"north carolina licensure", "license"},
		{"licensee search", "licensure"},
		{"pruning removed experts", "removes"},
		{"update noted changes", "notes"},
		{"county recorder search", "records"},
		{"workshop founded history", "founder"},
		{"curation efficiency paper", "efficient"},
		{"kitchen reopening date", "opening"},
		{"diet rechallenge symptoms", "challenge"},
		{"haaretz contradicted claim", "contradicts"},
		{"index blocking writers", "writes"},
		{"grass valley relatives", "alley"},
		{"nonprofit independence funding", "independent"},
		{"gift sacrifice philosophy", "philosopher"},
	} {
		r := numbered("A "+c.results+"\nOne.", "B "+c.results+"\nTwo.", "C "+c.results+"\nThree.")
		if got := resultsSpelling(c.query, r); len(got) != 0 {
			t.Errorf("%q with %q: %+v", c.query, c.results, got)
		}
	}
}

// Where it does not look: fewer than three results, a near word in only
// one, a word in quotes or an operator, a word with a digit, a word under
// five letters, a common word, and a word two letters off when it has
// fewer than eight. Eight letters or more may be two off.
func TestWhereTheResultsSpellingDoesNotLook(t *testing.T) {
	three := func(word string) string {
		return numbered("A "+word+"\nOne.", "B "+word+"\nTwo.", "C "+word+"\nThree.")
	}
	for _, c := range []struct {
		query, results string
		want           int
	}{
		{"pythn tutorial", three("python tutorial"), 1},
		{"pythn tutorial", numbered("A python\nOne.", "B python\nTwo."), 0},
		{"pythn tutorial", numbered("A python\nOne.", "B other\nTwo.", "C other\nThree."), 0},
		{`"pythn" tutorial`, three("python tutorial"), 0},
		{"site:pythn.org tutorial", three("python tutorial"), 0},
		{"qwenn3 release", three("qwen3 release"), 0},
		{"pythn tutorial", three("pythn python tutorial"), 0},
		{"kafa tutorial", three("kafka tutorial"), 0},
		{"pyth0n tutorial", three("python tutorial"), 0},
		{"pythn tutorial", three("pyth0n tutorial"), 0},
		{"pythn tutorial", numbered("A python python\nOne.", "B other\nTwo.", "C other\nThree."), 0},
		{"latest tutorial", three("lattest tutorial"), 0},
		{"publshed guide", numbered("A\n[Published 2026-09-20] One.", "B\n[Published 2026-09-21] Two.", "C\n[Published 2026-09-22] Three."), 0},
		{"pythn pythn tutorial", three("python tutorial"), 1},
		{"lattest tutorial", three("latest tutorial"), 1},
		{"latesst tutorial", three("latest tutorial"), 1},
		{"reviewz tutorial", three("reviews tutorial"), 1},
		{"revieww tutorial", three("review tutorial"), 0},
		{"pyhtno tutorial", three("python tutorial"), 0},
		{"kubrnets cluster", three("kubernetes cluster"), 1},
		{"djnagoo cluster", three("django cluster"), 0},
	} {
		if got := resultsSpelling(c.query, c.results); len(got) != c.want {
			t.Errorf("%q in %q: %+v, want %d", c.query, c.results, got, c.want)
		}
	}
}

// A result's link, the note standing in for one and its published date are
// not its words: a misspelling in a link does not make the word found.
func TestTheResultsSpellingReadsTitlesAndSnippets(t *testing.T) {
	results := "1. Python guide\n   https://example.org/pythn\n   [Published 2026-09-20] Learn python.\n\n" +
		"2. Python basics\n   (no usable link: Google gave a redirect that cannot be opened after the search)\n   More python.\n\n" +
		"3. Python again\n   https://pythn.example/\n   Python."
	if got := resultsSpelling("pythn guide", results); len(got) != 1 || got[0].results != "python" || got[0].of != 3 {
		t.Errorf("got %+v", got)
	}
	if got := resultTexts("Note. Some preface\n\n1. A\n   https://example.org/\n   One."); len(got) != 1 || got[0] != "A\n   One." {
		t.Errorf("a block that is no result: %q", got)
	}
}

// At most two words are said, each its own pair, and of two near words the
// one more results have wins; as often, the first in order.
func TestTheResultsSpellingSaysTwoWordsAtMost(t *testing.T) {
	results := numbered(
		"python django flask\nOne.",
		"python django flask\nTwo.",
		"python django flask\nThree.")
	got := resultsSpelling("pythn djnago falsk", results)
	if len(got) != 2 || got[0].results != "python" || got[1].results != "django" {
		t.Fatalf("got %+v", got)
	}
	if note := respellingNote(got); !strings.Contains(note, `"python" where the query says "pythn", and "django" where it says "djnago"`) {
		t.Errorf("the note: %s", note)
	}
	tie := numbered("parse\nOne.", "parse parke\nTwo.", "parke\nThree.", "parke\nFour.")
	if got := resultsSpelling("parle words", tie); len(got) != 1 || got[0].results != "parke" || got[0].found != 3 {
		t.Errorf("the most results: %+v", got)
	}
	// Map order differs run to run: asked often enough, a choice that
	// leaned on it would show.
	even := numbered("parse parke parle\nOne.", "parse parke parle\nTwo.", "other\nThree.")
	for i := 0; i < 50; i++ {
		if got := resultsSpelling("parme words", even); len(got) != 1 || got[0].results != "parke" {
			t.Fatalf("as often, the first in order: %+v", got)
		}
	}
}

// Words are letters in any script, so a query in another language is read
// the same way.
func TestTheResultsSpellingReadsAnyScript(t *testing.T) {
	results := numbered("Привет мир\nОдин.", "Привет снова\nДва.", "Привет\nТри.")
	if got := resultsSpelling("приевт", results); len(got) != 1 || got[0].results != "привет" {
		t.Errorf("got %+v", got)
	}
}
