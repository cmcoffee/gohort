package ui

import (
	"strings"
)

// SectionSlug names a section for a URL fragment, exactly as the
// section rail does client-side (secnavSlug in 99_epilogue.js): "Try
// it" → "try-it". Server code building a link INTO a sectioned page —
// a diagram node, a shared deep link — must use this, or the two
// transforms drift and the link lands nowhere.
func SectionSlug(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(title) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		default:
			if !dash && b.Len() > 0 {
				b.WriteByte('-')
				dash = true
			}
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// SectionOnTab addresses a section on a TABBED page by its tab as well as its
// title: "#<tab>/<section>", or "#<tab>/" when title is empty. The slash stays
// in the tab-only form: without it the address is a bare slug and is resolved
// the ambiguous way this exists to avoid.
//
// A bare "#<section>" is ambiguous once two tabs hold sections with the same
// title (an app's own row on one tab, the settings panel it contributes on
// another, both carrying the app's name), and the page resolves an ambiguous
// slug to the tab already open. Naming the tab removes the guess; an empty
// title is how a link reaches a tab whose only section has no title to name.
func SectionOnTab(tab, title string) string {
	if title == "" {
		return "#" + SectionSlug(tab) + "/"
	}
	return "#" + SectionSlug(tab) + "/" + SectionSlug(title)
}

// BadgeMapping maps a value (typically a boolean) to a labeled badge
// for the "badge" Col type. The first match (by deep equality on
// Value) wins; if nothing matches, the field value is rendered with
// the "mute" color and no specific label.
type BadgeMapping struct {
	Value any    `json:"value"`           // matched against the record's field value
	Label string `json:"label"`           // shown inside the badge
	Color string `json:"color,omitempty"` // "success", "warning", "danger", "mute"
	// Spin puts a turning spinner in the badge: for a state that means work
	// is going on ("running"), which a static badge cannot tell from stuck.
	Spin bool `json:"spin,omitempty"`
}

// FieldPreset is one entry in a FormField.Presets list. Label is the
// chip text (e.g. "llama.cpp"); Value is what gets written to the
// input on click (e.g. "http://localhost:8080"). Optional Hint shows
// as the chip's title attribute on hover.
type FieldPreset struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Hint  string `json:"hint,omitempty"`
}

// RowMode is one of the choices a Type=="rules" field offers per row (see
// FormField.RowModes). Marker is what the row's line starts with when this
// mode is chosen; the default mode has none.
type RowMode struct {
	Marker string `json:"marker"`
	Label  string `json:"label"`
	Help   string `json:"help,omitempty"`
}

// RowTags gives each row of a Type=="rules" list a set of tags picked from a
// fixed list (see FormField.RowTags). Each is kept in the row's line as
// Prefix+value, at the front with the row's mode marker, so the tags cannot
// drift from their row and a reader of the saved string needs nothing else.
// A tag on a line that is not among Choices is kept and shown as not
// available, never dropped: whoever reads the lines decides what it means.
type RowTags struct {
	// Prefix starts each tag in the line, as "#" in "#name".
	Prefix string `json:"prefix"`
	// Choices are what may be picked. Value is what the line holds (letters,
	// digits, "_" and "-"); Label is what the picker shows.
	Choices []SelectOption `json:"choices"`
	// None is the picker's prompt on a row with no tags ("any action"), Add
	// its prompt on a row with some ("+ tool").
	None string `json:"none,omitempty"`
	Add  string `json:"add,omitempty"`
	// Help is the picker's hover text on a row with no tags.
	Help string `json:"help,omitempty"`
}

// SectionSpec is one declared area of a Type=="sections" FormField.
//
// The value such a field saves is still a single markdown string: the
// editor parses it into "## Heading" blocks on load and re-serializes on
// every edit. Nothing server-side needs to know the field is structured
// — prompt builders, exporters, and tools that write the field as plain
// text keep working, and an author can paste raw markdown in.
//
// Mode is only a STARTING shape for an empty section. Once a section has
// content, its editor is chosen by what that content looks like: all
// lines bulleted reads as "list", all lines numbered as "steps",
// anything else as "prose". Switching a section to "list" in the UI
// rewrites its lines as bullets, which parses back as a list next time —
// which is why a per-section choice survives with no schema to store it.
// Content matching no known shape stays prose and is carried verbatim.
type SectionSpec struct {
	// Title is both the heading written into the markdown and the label
	// shown on the slot. Match it exactly to adopt a heading that already
	// exists in the stored value (case-insensitively).
	Title string `json:"title"`
	// Mode is the editor an EMPTY section opens with: "prose" (default),
	// "list", or "steps".
	Mode string `json:"mode,omitempty"`
	// Help renders under the section, like FormField.Help does for an
	// input. Say what belongs in this area.
	Help string `json:"help,omitempty"`
	// Detail is the long version, behind an ⓘ icon on the section's help
	// line. Help says what belongs in the area in one line; Detail says
	// why, what a good one looks like, and what goes wrong.
	Detail string `json:"detail,omitempty"`
	// Placeholder shows inside the empty editor. Falls back to Help.
	Placeholder string `json:"placeholder,omitempty"`
	// Required marks the slot visually while it's empty. Advisory only —
	// it does not block saving (a sections field saves continuously, the
	// same as every other FormPanel input).
	Required bool `json:"required,omitempty"`

	// AssistPrompt scopes the assist conversation to THIS section, the
	// way FormField.AssistPrompt does for a whole field. Set it where a
	// section wants a different voice from its neighbours — a Rules
	// slot that should produce terse checkable lines reads nothing like
	// a Voice slot. Falls back to the field's AssistPrompt when blank.
	// Same trust note as FormField.AssistPrompt: task instructions only.
	AssistPrompt string `json:"assist_prompt,omitempty"`
}

// SelectOption is one entry in a "select" or "checklist" FormField.
//
// Help and Group are honored by the "checklist" renderer (which can
// show a small subtitle per checkbox and group rows under headings);
// "select" renders only Value + Label.
type SelectOption struct {
	Value string `json:"value"`
	Label string `json:"label,omitempty"`
	Help  string `json:"help,omitempty"`
	Group string `json:"group,omitempty"`
	// Indent nests this option under the one before it in a select, drawn
	// indented and marked, for a short hierarchy (a record's children under
	// it) that a heading per parent would make long. The label stays as
	// given, so whatever reads it back reads the plain name.
	Indent int `json:"indent,omitempty"`
	// Detail is this option's long explanation, behind an ⓘ icon beside
	// its label in a checklist. Same split as FormField.Detail: Help is
	// the scannable line, Detail is what the reader wants once they have
	// stopped on this one option.
	Detail string `json:"detail,omitempty"`
	// Confirm, when set, asks the user to confirm before this option is
	// applied (select + segmented row actions). Use for a consequential
	// choice — a lockdown level that drops access, an irreversible tier — so
	// picking it isn't a silent one-tap. Empty options apply immediately.
	Confirm string `json:"confirm,omitempty"`
	// Action, when set, makes this option a command rather than a choice:
	// picking it in a form's single select runs the client action of that
	// name (uiRegisterClientAction) with ctx.value set to Value, and the
	// select goes back to what it held, so it is never saved. For an
	// "+ Add another..." at the end of a list: what it opens adds to the list.
	Action string `json:"action,omitempty"`
}

// ToolbarAction is one entry in a declarative toolbar. Rendered as a
// button in the order declared.
// Method semantics match MenuAction's, plus an optional Variant for
// styling ("primary" = accent, "danger" = red, "" = default).
//
// When Method == "client", URL names a callback the app registered
// via window.uiRegisterClientAction. The callback receives an
// editor handle (read/write body/title/image plus save/toast/busy
// helpers) so all app-specific behavior lives in the app's package.
//
// When Method == "builtin", URL names a flow the renderer manages
// directly. Only "rules" and "merge" still use this path — they
// own slide-in panels that haven't been factored into a generic
// SlidePanel primitive yet.
type ToolbarAction struct {
	Label   string `json:"label"`
	Title   string `json:"title,omitempty"`
	URL     string `json:"url,omitempty"`
	Method  string `json:"method,omitempty"`
	Confirm string `json:"confirm,omitempty"`
	Variant string `json:"variant,omitempty"` // "primary" | "danger" | "" (default)
	// Data is an opaque value handed to a CLIENT action as
	// ctx.action.data. Method "client" spends URL on the handler's NAME,
	// so without this a client action knows which handler it is and
	// nothing about what it acts on — every app hits this the first time
	// it puts one on a per-item control.
	Data string `json:"data,omitempty"`
	// Group, when set, collapses this action into a "<Group> ▾" dropdown in the
	// toolbar instead of rendering as a standalone button. Actions sharing a
	// Group land in the same menu, in declared order; ungrouped actions stay as
	// flat buttons (the always-visible primaries). The menu sits where its
	// first action is declared, so a page puts a menu first by declaring it
	// first. Lets a crowded toolbar shed its rarely-used actions into a few
	// overflow menus without per-app JS.
	Group string `json:"group,omitempty"`
	// Prompt makes this a GUIDED action: clicking it types this text into the
	// composer and sends it as the user's turn. URL and Method are ignored —
	// nothing is called, a message is sent, and the reply is an ordinary turn.
	//
	// For surfaces where the useful things to say are a short known list and
	// the person should not have to guess the wording. A chat box is the right
	// control when the next thing to say is open-ended, and the wrong one when
	// there are three of them: "Map this command" is a button, not a sentence
	// somebody should have to compose. The text lands in the conversation
	// verbatim, so write it as the person would say it.
	//
	// Composed with the ordinary composer, never instead of it: the buttons are
	// the way in, and the box is still there for everything after.
	Prompt string `json:"prompt,omitempty"`
	// RedirectURL is where the page goes after the action succeeds, for one
	// whose success leaves the current page with nothing to show: a Delete on
	// the record's own page left it reading "not found" until the person
	// found their own way out. Relative URLs resolve against the page. Not
	// used by GET (which navigates to URL), client or prompt actions.
	RedirectURL string `json:"redirect_url,omitempty"`
}
