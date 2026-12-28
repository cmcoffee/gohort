package admin

// A page, a prompt or a help file that sends someone to "Administrator >
// Integrations > API Credentials" sends them to a place on this page. When a
// section moved or was renamed the text kept the old name: "Admin > APIs"
// stood in some sixty tool descriptions and prompts for a section called API
// Credentials, so the model passed on directions nobody could follow.

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// adminPathStart is where a written admin path begins; the rest of the line
// is split on the separators and read place by place.
var adminPathStart = regexp.MustCompile(`\b(?:Admin|Administrator)\s*[>›→]\s*`)

var adminPathSep = regexp.MustCompile(`\s*[>›→]\s*`)

// adminPlaces is every tab and the sections on it: the layout's, and those
// the page builds that the layout leaves to their own declared tab.
func adminPlaces(t *testing.T) map[string]map[string]bool {
	t.Helper()
	db := &DBase{Store: kvlite.MemStore()}
	prevRoot, prevAuth := RootDB, AuthDB
	RootDB = db
	AuthDB = func() Database { return db }
	t.Cleanup(func() { RootDB, AuthDB = prevRoot, prevAuth })
	places := map[string]map[string]bool{}
	add := func(tab, section string) {
		if places[tab] == nil {
			places[tab] = map[string]bool{}
		}
		if section != "" {
			places[tab][section] = true
		}
	}
	for _, tab := range adminLayout {
		add(tab.tab, "")
		for _, s := range tab.sections {
			add(tab.tab, s)
		}
	}
	for _, e := range (&AdminApp{db: db}).helpEntries() {
		add(e.Group, e.Title)
	}
	return places
}

// leadingName is the longest of names the text starts with, as a whole word
// and in any case, and whether that name is all the text holds. A section
// titled "Speech (TTS)" is also found as "Speech".
func leadingName(text string, names map[string]bool) (string, bool) {
	best := ""
	for n := range names {
		for _, form := range []string{n, strings.TrimSpace(strings.SplitN(n, " (", 2)[0])} {
			if len(form) <= len(best) || len(text) < len(form) || !strings.EqualFold(text[:len(form)], form) {
				continue
			}
			if len(text) > len(form) {
				c := text[len(form)]
				if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
					continue
				}
			}
			best = form
		}
	}
	return best, best != "" && len(strings.TrimSpace(text)) == len(best)
}

// adminPathProblem is what is wrong with the path written at the start of
// rest, or "" when it leads somewhere.
func adminPathProblem(rest string, places map[string]map[string]bool) string {
	parts := adminPathSep.Split(strings.TrimSpace(rest), 3)
	if c := parts[0]; c == "" || !(c[0] >= 'A' && c[0] <= 'Z') {
		return "" // a URL or the end of the text, not a place's name
	}
	tabs, sections := map[string]bool{}, map[string]bool{}
	for tab, secs := range places {
		tabs[tab] = true
		for s := range secs {
			sections[s] = true
		}
	}
	if tab, whole := leadingName(parts[0], tabs); tab != "" {
		// Apps and Tuning are filled by what is installed and registered,
		// so the place after them is not checked.
		if !whole || len(parts) < 2 || tab == AppsTabGroup || tab == tuningTab {
			return ""
		}
		for name := range places {
			if strings.EqualFold(name, tab) {
				tab = name
			}
		}
		if parts[1] == "" {
			return ""
		}
		if s, _ := leadingName(parts[1], places[tab]); s == "" {
			return "no section " + strings.TrimSpace(parts[1]) + " on " + tab
		}
		return ""
	}
	if s, _ := leadingName(parts[0], sections); s != "" {
		return ""
	}
	return "no tab or section " + strings.TrimSpace(parts[0])
}

func TestEveryAdminPathWrittenLeadsToAPlace(t *testing.T) {
	places := adminPlaces(t)
	root := filepath.Join("..", "..")
	skip := map[string]bool{".git": true, "private": true, "extras": true, "node_modules": true, "vendor": true, "build": true}
	checked := 0
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if info.IsDir() {
			// Design notes are a record of what was planned at the time.
			if skip[info.Name()] || rel == filepath.Join("docs", "design") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, "_test.go") || !(strings.HasSuffix(path, ".go") || strings.HasSuffix(path, ".md")) {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			for _, loc := range adminPathStart.FindAllStringIndex(line, -1) {
				checked++
				// A path wrapped in a comment or a paragraph goes on in the
				// next line, without its comment marker.
				rest := strings.TrimRight(line[loc[1]:], "\r")
				if i+1 < len(lines) {
					rest += " " + strings.TrimLeft(strings.TrimSpace(lines[i+1]), "/*# ")
				}
				if p := adminPathProblem(rest, places); p != "" {
					t.Errorf("%s:%d: %s (in %q)", rel, i+1, p, strings.TrimSpace(line[loc[0]:min(len(line), loc[1]+50)]))
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 50 {
		t.Fatalf("only %d admin paths found; the walk is not reading the tree", checked)
	}
}

// The reader is held to what it says: a path that leads somewhere passes, one
// that does not is caught, on a tab or by a section alone.
func TestAnAdminPathIsReadPlaceByPlace(t *testing.T) {
	places := map[string]map[string]bool{
		"Integrations": {"API Credentials": true, "Peers": true},
		"Services":     {"Speech (TTS)": true},
		tuningTab:      {},
	}
	for rest, ok := range map[string]bool{
		"Integrations > API Credentials and enable it": true,
		"Integrations › Peers":                         true,
		"Services > Speech). A name":                   true,
		"API Credentials, then retry":                  true,
		"Tuning > Anything At All":                     true,
		"Integrations) and the rest":                   true,
		"/api/artifacts/*)":                            true,
		"Integrations > API Credentials":               true,
		"Integrations >":                               true,
		"APIs, then retry":                             false,
		"Integrations > APIs":                          false,
		"Services > Peers":                             false,
		"Agents > Correction Checks":                   false,
	} {
		if got := adminPathProblem(rest, places) == ""; got != ok {
			t.Errorf("%q: leads somewhere=%v, want %v", rest, got, ok)
		}
	}
}
