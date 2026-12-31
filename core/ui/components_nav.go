package ui

import (
	"encoding/json"
)

// Toolbar is a standalone horizontal row of action buttons — the same
// ToolbarAction shape the panels use, but as a top-level Component so any
// page (or a NavShell.Toolbar slot) can host a reusable control bar. Client
// actions dispatch via window.UIClientActions, the same registry the panel
// toolbars use, so a specialized agent's config controls work identically
// wherever the bar is placed.
type Toolbar struct {
	Actions []ToolbarAction `json:"actions"`
}

func (Toolbar) componentType() string { return "toolbar" }

func (t Toolbar) MarshalJSON() ([]byte, error) {
	type alias Toolbar
	return json.Marshal(struct {
		Type string `json:"type"`
		alias
	}{"toolbar", alias(t)})
}

// ModalButton renders as an inline button that, on click, pops a
// dialog hosting another component (typically a FormPanel, ChipPicker,
// or Stack of both). The runtime owns the dialog chrome — header,
// subtitle, scrollable body region, Close button, backdrop, escape-to-
// close — so apps just declare what's inside.
//
// Useful for the "chart on main page + button to a settings editor"
// pattern (chart + settings-modal) and any "edit this thing"
// surface that doesn't deserve a full Section but needs more than a
// one-shot ToolbarAction button.
//
// Body is auto-save by default if it's a FormPanel — the embedded
// form handles its own persistence (per-field on blur or on submit).
// No separate save button in the dialog footer; the Close button is
// dismissal, not "commit." Add an explicit FormPanel.SubmitLabel if
// you want the click-to-save shape instead.
type ModalButton struct {
	Label    string    `json:"label"`              // button text (e.g., "Adjust prices")
	Title    string    `json:"title,omitempty"`    // dialog header (defaults to Label)
	Subtitle string    `json:"subtitle,omitempty"` // optional description below title
	Body     Component `json:"-"`                  // dialog content
	Variant  string    `json:"variant,omitempty"`  // button variant (primary, danger, ...)
	Width    string    `json:"width,omitempty"`    // dialog max-width CSS (default "520px")
	Align    string    `json:"align,omitempty"`    // "left" | "center" | "right" (default), where the button sits in its row
	// Items makes the button a "<Label> ▾" menu of other dialogs, each item
	// its own ModalButton (Label in the menu; Title, Subtitle, Width and Body
	// for its dialog). For alternatives that share one starting point, such
	// as the several ways to make a new record, where a row of buttons reads
	// as that many unrelated actions. Body is then unused. A menu of one item
	// is that item: the button opens its dialog, under this button's Label.
	Items []ModalButton `json:"-"`
}

func (ModalButton) componentType() string { return "modal_button" }

func (m ModalButton) MarshalJSON() ([]byte, error) {
	var body json.RawMessage
	if m.Body != nil {
		body = marshalComponent(m.Body)
	}
	var items []json.RawMessage
	for _, it := range m.Items {
		raw, err := json.Marshal(it)
		if err != nil {
			return nil, err
		}
		items = append(items, raw)
	}
	return json.Marshal(struct {
		Type     string            `json:"type"`
		Label    string            `json:"label"`
		Title    string            `json:"title,omitempty"`
		Subtitle string            `json:"subtitle,omitempty"`
		Body     json.RawMessage   `json:"body,omitempty"`
		Variant  string            `json:"variant,omitempty"`
		Width    string            `json:"width,omitempty"`
		Align    string            `json:"align,omitempty"`
		Items    []json.RawMessage `json:"items,omitempty"`
	}{"modal_button", m.Label, m.Title, m.Subtitle, body, m.Variant, m.Width, m.Align, items})
}

// SelectView is a dropdown over a set with the chosen member's contents below
// it, for a page that is "pick one, then see and work on what is in it": a
// collection and its documents, a key-value store's lists and their entries.
//
// The chosen option's value fills {Param} in every URL inside Body and
// Actions (as a row's fields fill an Expand's), and both are mounted again
// when the choice changes, so Body is an ordinary Table, Stack or FormPanel
// reading "api/things?set={set}". Actions sit on the dropdown's line: buttons
// that act on the chosen one (clear it) or start another (a ModalButton).
//
// The options reload when OptionsSource is invalidated (uiInvalidate, or a
// Button or FormPanel naming it): an option that was not there before is
// chosen, being the one just made; the chosen one gone gives way to the first.
// With no options at all the dropdown and Actions are hidden and Empty is
// shown instead (EmptyText when it is nil), which is where the control that
// makes the first one goes.
type SelectView struct {
	// Label is shown before the dropdown ("List").
	Label string `json:"label,omitempty"`
	// OptionsSource is a GET answering [{value, label}], or {records: [...]}.
	OptionsSource string `json:"options_source"`
	// Param is the placeholder the chosen value fills, without braces.
	Param     string      `json:"param"`
	Body      Component   `json:"-"`
	Actions   []Component `json:"-"`
	Empty     Component   `json:"-"`
	EmptyText string      `json:"empty_text,omitempty"`
}

func (SelectView) componentType() string { return "select_view" }

func (s SelectView) MarshalJSON() ([]byte, error) {
	var body, empty json.RawMessage
	if s.Body != nil {
		body = marshalComponent(s.Body)
	}
	if s.Empty != nil {
		empty = marshalComponent(s.Empty)
	}
	actions := make([]json.RawMessage, 0, len(s.Actions))
	for _, a := range s.Actions {
		actions = append(actions, marshalComponent(a))
	}
	return json.Marshal(struct {
		Type          string            `json:"type"`
		Label         string            `json:"label,omitempty"`
		OptionsSource string            `json:"options_source"`
		Param         string            `json:"param"`
		Body          json.RawMessage   `json:"body,omitempty"`
		Actions       []json.RawMessage `json:"actions,omitempty"`
		Empty         json.RawMessage   `json:"empty,omitempty"`
		EmptyText     string            `json:"empty_text,omitempty"`
	}{"select_view", s.Label, s.OptionsSource, s.Param, body, actions, empty, s.EmptyText})
}
