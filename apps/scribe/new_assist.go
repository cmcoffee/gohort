package scribe

// Auto-fill on the New dialog: the shared ✨ helper (core/assist) beside the
// form, told what a Scribe document's title, subtitle and brief are for, the
// kinds there are, and the person's documents, with one tool that reads one.
// It fills the form; nothing is made until the person presses Create.

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/assist"
)

// newAssistMaxDocs caps the documents listed to the helper, and
// newAssistReadCap what one read of a document returns.
const (
	newAssistMaxDocs = 60
	newAssistReadCap = 12000
	newAssistSnippet = 600
)

// handleNewAssist is POST new/assist (GET says whether help is available).
func (T *Scribe) handleNewAssist(w http.ResponseWriter, r *http.Request) {
	assist.Handler(T.newAssistSpec(AuthCurrentUser(r)))(w, r)
}

// newAssistSpec is the helper for the person asking.
func (T *Scribe) newAssistSpec(user string) assist.Spec {
	var udb Database
	if user != "" {
		udb = UserDB(T.DB, user)
	}
	return assist.Spec{
		Route: "app.scribe.new_assist", Label: "Scribe: new document auto-fill", App: "/scribe",
		Core: &T.AppCore, Think: assist.Off,
		Allow: func(w http.ResponseWriter, r *http.Request) bool {
			if user == "" || udb == nil {
				http.Error(w, "sign in first", http.StatusUnauthorized)
				return false
			}
			return true
		},
		About: func(*http.Request) (string, error) { return newAssistAbout(listGuides(udb)), nil },
		Tools: func(*http.Request) []AgentToolDef { return []AgentToolDef{readDocumentTool(udb)} },
	}
}

// newAssistAbout is what the helper is told the form is for.
func newAssistAbout(mine []Guide) string {
	var b strings.Builder
	b.WriteString("The form makes a new Scribe document: a guide written in sections by the Guide Author. " +
		"\"Start from\" (source) is empty for a new document, or the id of one of the person's documents to write this one from. " +
		"\"Kind\" (template) is the outline it starts with, or empty for Blank.\n\n" +
		"Fill title, subtitle and brief from those two. Read the chosen document with read_document first: what it covers decides what the new one can be. " +
		"The title names the new document, not the one it comes from. The subtitle is one line on what it covers. " +
		"The brief is its writing brief: who reads it, what they should be able to do after, and how it is written (tone, depth, what to leave out). " +
		"Written from another document, the brief decides what is taken from it, so name the parts that matter for this reader. " +
		"Keep what the person already typed unless they ask for a change. Leave source and template as chosen.\n\n")
	b.WriteString("Kinds:\n")
	for _, t := range scribeTemplates() {
		fmt.Fprintf(&b, "- %s: %s\n", t.Name, t.Description)
	}
	b.WriteString("\nThe person's documents (id: title):\n")
	for i, g := range mine {
		if i == newAssistMaxDocs {
			fmt.Fprintf(&b, "- and %d more\n", len(mine)-i)
			break
		}
		fmt.Fprintf(&b, "- %s: %s\n", g.ID, firstNonEmpty(g.Title, "Untitled guide"))
	}
	if len(mine) == 0 {
		b.WriteString("- none yet\n")
	}
	return b.String()
}

// readDocumentTool reads one of the person's own documents: its title,
// subtitle, brief and each section's opening, enough to say what it covers.
func readDocumentTool(udb Database) AgentToolDef {
	return AgentToolDef{
		Tool: Tool{
			Name:        "read_document",
			Description: "Read one of the person's documents by its id (or exact title): its title, subtitle, brief, and the opening of each section.",
			Parameters:  map[string]ToolParam{"document": {Type: "string", Description: "The document's id, as listed, or its exact title."}},
			Required:    []string{"document"},
			Caps:        []Capability{CapRead},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			want, _ := args["document"].(string)
			g, ok := findOwnDocument(udb, strings.TrimSpace(want))
			if !ok {
				return fmt.Sprintf("No document %q among the person's own.", want), nil
			}
			return documentOutline(g), nil
		},
	}
}

// findOwnDocument is the person's document by id, or by its title.
func findOwnDocument(udb Database, want string) (Guide, bool) {
	if want == "" {
		return Guide{}, false
	}
	if g, ok := loadGuide(udb, want); ok {
		return g, true
	}
	for _, g := range listGuides(udb) {
		if strings.EqualFold(strings.TrimSpace(g.Title), want) {
			return g, true
		}
	}
	return Guide{}, false
}

// documentOutline is a document read for the helper, capped.
func documentOutline(g Guide) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Title: %s\n", firstNonEmpty(g.Title, "Untitled guide"))
	if s := strings.TrimSpace(g.Subtitle); s != "" {
		fmt.Fprintf(&b, "Subtitle: %s\n", s)
	}
	if s := strings.TrimSpace(g.Brief); s != "" {
		fmt.Fprintf(&b, "Brief: %s\n", s)
	}
	fmt.Fprintf(&b, "Sections (%d):\n", len(g.Sections))
	for _, s := range g.sorted() {
		text := strings.TrimSpace(s.Markdown)
		if len(text) > newAssistSnippet {
			text = text[:newAssistSnippet] + "..."
		}
		fmt.Fprintf(&b, "\n## %s\n%s\n", strings.TrimSpace(s.Title), text)
		if b.Len() > newAssistReadCap {
			b.WriteString("\n(the rest is left out)\n")
			break
		}
	}
	return b.String()
}
