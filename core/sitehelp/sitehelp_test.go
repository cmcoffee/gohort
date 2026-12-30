package sitehelp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/core/ui"
)

// fresh gives a test an empty index with no embedder, and puts the real one
// back after.
func fresh(t *testing.T) {
	t.Helper()
	mu.Lock()
	prevSources, prevGen, prevBuilt, prevVecOf := sources, gen, built, vecOf
	sources, gen, built, index, terms, vectors = nil, gen+1, -1, nil, nil, nil
	// The embedding cache too: kept, a test run a second time (-count) found
	// every text already embedded and waited for an embedder never called.
	vecOf = map[string][]float32{}
	prevDoc, prevQuery := embedDoc, embedQuery
	noEmbedder := func(context.Context, string) ([]float32, error) { return nil, errors.New("no embedder") }
	embedDoc, embedQuery = noEmbedder, noEmbedder
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		sources, gen, built, vecOf = prevSources, prevGen+1, prevBuilt, prevVecOf
		embedDoc, embedQuery = prevDoc, prevQuery
		mu.Unlock()
	})
}

func places(es ...Entry) func() []Entry { return func() []Entry { return es } }

// setEmbedder swaps the embedder under mu, which a build in the background
// reads it under; a nil one is left as it is. fresh puts the old one back.
func setEmbedder(doc, query func(context.Context, string) ([]float32, error)) {
	mu.Lock()
	defer mu.Unlock()
	if doc != nil {
		embedDoc = doc
	}
	if query != nil {
		embedQuery = query
	}
}

// A section is indexed by what the page says about it: its title, its
// purpose, the steps behind its info icon, and each field's help. A field's
// value, placeholder and options are a page's data or a sample, and stay out.
func TestASectionIsIndexedByWhatThePageSaysAboutIt(t *testing.T) {
	got := FromSections([]ui.Section{
		{Title: "", Subtitle: "untitled sections have nothing to name them by"},
		{
			Title:    "Spending by Person",
			Subtitle: "How much each person may spend.",
			Detail:   "Set a monthly cap per person.",
			Body: ui.FormPanel{Fields: []ui.FormField{
				{Field: "cap", Label: "Monthly cap", Help: "In dollars; 0 is no cap.", Placeholder: "SAMPLE-PLACEHOLDER", Default: "SAMPLE-DEFAULT"},
				{Field: "note", Label: "Note"},
				{Field: "mode", Label: "When reached", Help: "Stop, or warn.", Options: []ui.SelectOption{{Value: "SAMPLE-OPTION", Label: "Stop"}}},
			}},
		},
	})
	if len(got) != 1 {
		t.Fatalf("one titled section should make one entry, got %d", len(got))
	}
	e := got[0]
	if e.Title != "Spending by Person" || e.Purpose != "How much each person may spend." || e.Steps != "Set a monthly cap per person." {
		t.Errorf("title, purpose or steps lost: %+v", e)
	}
	fields := strings.Join(e.Fields, "\n")
	for _, want := range []string{"Monthly cap: In dollars; 0 is no cap.", "When reached: Stop, or warn."} {
		if !strings.Contains(fields, want) {
			t.Errorf("field help %q missing from %q", want, fields)
		}
	}
	if strings.Contains(fields, "SAMPLE") || strings.Contains(fields, "Note") {
		t.Errorf("a value, sample or field with no help got in: %q", fields)
	}
}

// Search answers a question with the places that cover it, best first, and
// with nothing when nothing does, so the agent says it could not find it
// rather than describing a page from memory.
func TestSearchFindsThePlaceThatCoversAQuestion(t *testing.T) {
	fresh(t)
	Register("admin", places(
		Entry{Area: "Administrator", Group: "Overview", Title: "Spending by Person", Purpose: "Caps on what each person spends.", AdminOnly: true},
		Entry{Area: "Administrator", Group: "Models", Title: "Worker LLM", Purpose: "The model most work runs on."},
		Entry{Area: "Administrator", Group: "People", Title: "Users", Purpose: "Add people and set who is an administrator."},
	))
	Register("guides", places(Entry{Area: "Guides", Group: "Scheduler", Title: "The three kinds", Steps: "Schedules run an agent at a time you choose."}))

	for q, want := range map[string]string{
		"where do I set a spending cap for someone":  "Spending by Person",
		"change the worker model":                    "Worker LLM",
		"how do I add users":                         "Users",
		"how can I schedule an agent every morning?": "The three kinds",
	} {
		hits := Search(context.Background(), q, 5)
		if len(hits) == 0 || hits[0].Title != want {
			t.Errorf("%q: want %q first, got %v", q, want, hits)
		}
	}
	if hits := Search(context.Background(), "bake a sourdough loaf", 5); len(hits) != 0 {
		t.Errorf("nothing covers baking, got %v", hits)
	}
	// One common word shared with a place is not an answer.
	if hits := Search(context.Background(), "person who bakes sourdough loaves", 5); len(hits) != 0 {
		t.Errorf("one shared word is not a match, got %v", hits)
	}
	if hits := Search(context.Background(), "model", 1); len(hits) != 1 {
		t.Errorf("k bounds the answer, got %d", len(hits))
	}
}

// When the embedder has indexed every place, search goes by meaning, so a
// question that shares no word with the page still finds it; until then, or
// with no embedder, it goes by words.
func TestSearchGoesByMeaningOnceEveryPlaceIsEmbedded(t *testing.T) {
	fresh(t)
	vec := func(s string) []float32 {
		if strings.Contains(strings.ToLower(s), "spend") || strings.Contains(s, "budget") {
			return []float32{1, 0}
		}
		return []float32{0, 1}
	}
	// Held until the first search has run: the embedding runs in the
	// background, and a fast machine finished it before that search, which
	// then found by meaning what this asserts it cannot yet.
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release) // a failed first check still lets the embedder go
		}
	})
	embedded := make(chan struct{}, 8)
	setEmbedder(func(_ context.Context, s string) ([]float32, error) {
		<-release
		embedded <- struct{}{}
		return vec(s), nil
	}, func(_ context.Context, s string) ([]float32, error) { return vec(s), nil })
	Register("admin", places(
		Entry{Area: "Administrator", Title: "Spending by Person", Purpose: "Caps on what each person spends."},
		Entry{Area: "Administrator", Title: "Worker LLM", Purpose: "The model most work runs on."},
	))
	if hits := Search(context.Background(), "where is the budget limit", 5); len(hits) != 0 {
		t.Fatalf("before the embedder is done, no word matches, got %v", hits)
	}
	close(release)
	<-embedded
	<-embedded
	for i := 0; i < 100; i++ {
		mu.Lock()
		done := vectors != nil
		mu.Unlock()
		if done {
			break
		}
		if i == 99 {
			t.Fatal("the index was never embedded")
		}
		ctxSleep()
	}
	hits := Search(context.Background(), "where is the budget limit", 5)
	if len(hits) != 1 || hits[0].Title != "Spending by Person" {
		t.Errorf("by meaning, the budget question is Spending by Person alone, got %v", hits)
	}
}

// A source that fails takes only its own places out, and one registered
// again under its name replaces it.
func TestAFailingSourceTakesOnlyItselfOut(t *testing.T) {
	fresh(t)
	Register("broken", func() []Entry { var m map[string]int; m["x"]++; return nil })
	Register("guides", places(Entry{Area: "Guides", Title: "Memory"}))
	if got := Entries(); len(got) != 1 || got[0].Title != "Memory" {
		t.Fatalf("the working source's places should stand, got %v", got)
	}
	Register("guides", places(Entry{Area: "Guides", Title: "Sharing"}))
	if got := Entries(); len(got) != 1 || got[0].Title != "Sharing" {
		t.Errorf("registering again should replace the source, got %v", got)
	}
}

func TestWhereIsAPathAPersonCanFollow(t *testing.T) {
	if got := (Entry{Area: "Guides", Group: "Sharing", Title: "Sharing"}).Where(); got != "Guides > Sharing" {
		t.Errorf("a guide's opening is the guide, got %q", got)
	}
	if got := (Entry{Area: "Administrator", Group: "People", Title: "Users"}).Where(); got != "Administrator > People > Users" {
		t.Errorf("got %q", got)
	}
}

func ctxSleep() { time.Sleep(10 * time.Millisecond) }
