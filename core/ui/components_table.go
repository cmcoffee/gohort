package ui

import (
	"encoding/json"
	"time"
)

// Table renders a list of records fetched from Source. Each row is
// keyed by RowKey; columns project fields out of the record. Rows
// support inline actions (toggle, button, expand) and the table itself
// supports auto-refresh and pull-to-refresh.
type Table struct {
	Source        string      `json:"source"`
	RowKey        string      `json:"row_key"` // primary-key field on each record
	Columns       []Col       `json:"columns"`
	RowActions    []RowAction `json:"row_actions,omitempty"`
	EmptyText     string      `json:"empty_text,omitempty"`
	AutoRefreshMS int         `json:"auto_refresh_ms,omitempty"`
	PullToRefresh bool        `json:"pull_to_refresh,omitempty"`
	SortBy        string      `json:"sort_by,omitempty"` // field to sort by (descending if SortDesc)
	SortDesc      bool        `json:"sort_desc,omitempty"`
	// ScrollRows makes the table as tall as that many rows, with a part of
	// the next showing, and scrolls the rest inside it: for a long list
	// (every post, every run) above other sections that should stay in
	// reach. 0 shows every row.
	ScrollRows int `json:"scroll_rows,omitempty"`
	// Cards lays each row out as a card rather than a line: its name and
	// badges on top, its columns with a Card role below (Col.Card), its
	// buttons apart from them. A card is washed with the colour of its first
	// badge, so its state reads before a word of it does. Leading actions (a
	// row's on/off switch) sit in its top line, and an expanding action opens
	// inside it. Two shapes:
	//   - "grid" — cards side by side, the buttons along each card's bottom.
	//     For a few things you glance across, each with a state and several
	//     facts worth reading.
	//   - "list" — one full-width row each, its facts across the row and its
	//     buttons at the right. For a list you manage and that can grow: a
	//     grid of many reads as a wall.
	//   - "timeline" — each row a step on a line down the left, its dot the
	//     colour of its first badge, its Card columns under its name and cut
	//     at three lines until the step is clicked open. For what happened,
	//     in order: a run's steps, a record's history.
	// Empty is the plain table.
	Cards string `json:"cards,omitempty"`
	// GroupBy renders each distinct value of this field as its own BORDERED
	// BAND — a heading with that group's rows enclosed under it — in the order
	// the records arrive (so the server controls grouping order by ordering its
	// rows — no client-side sort to keep in sync). Rows with an empty value
	// render ungrouped and unenclosed, above the first band. Empty GroupBy = a
	// flat table, the default.
	//
	// Enclosed rather than just headed, because a heading says where a group
	// begins and nothing says where it ends: past two groups the reader is
	// carrying the last heading they scrolled by, and where the groups mean
	// materially different things that is the one thing they must not guess.
	//
	// Use when one list legitimately holds rows of different KINDS and the kind
	// is what the reader navigates by — e.g. tools split across a user's pool,
	// individual agents, and chat sessions. Prefer a sort or a filter when the
	// rows are the same kind and only differ by value.
	GroupBy string `json:"group_by,omitempty"`
	// GroupActions are buttons at the foot of a group's band, under its rows
	// and inside the same border, for an action on the GROUP rather than on
	// one of its rows (put the whole thing back as it was, say). Each is a
	// RowAction rendered against the group's first row, so OnlyIf, HideIf and
	// {field} placeholders read that row: have the server put what the
	// group's actions need on it. Drawn quiet, since they are occasional.
	GroupActions []RowAction `json:"group_actions,omitempty"`
	// GroupFold makes each band's heading a toggle that folds the band to
	// that heading, for a long list in many groups where reading every row
	// of every group is not the job: the heading and its summary say what is
	// inside. A band starts open when any of its rows has GroupOpenField
	// truthy (what needs a hand, or what gets acted on), closed otherwise;
	// searching opens every band. What a reader opens or closes stays so
	// while the page is open.
	GroupFold      bool   `json:"group_fold,omitempty"`
	GroupOpenField string `json:"group_open_field,omitempty"`
	// GroupSummaryField is a field read off a group's first row and shown
	// beside its heading ("8 · 1 not installed"): what the group holds, so a
	// folded band still says it. Have the server put it on every row.
	GroupSummaryField string `json:"group_summary_field,omitempty"`
	// Search renders a filter box above the table. Typing narrows rows to those
	// whose visible column values (and group heading) contain the text, matched
	// case-insensitively. Client-side over the rows already fetched — this is a
	// find-in-list affordance, not a server query, so it stays instant and needs
	// no endpoint support.
	//
	// Worth turning on once a list is long enough that a reader scans rather
	// than reads: a tool catalog, a user list. Noise on a short fixed list.
	Search bool `json:"search,omitempty"`
	// SearchPlaceholder overrides the filter box's placeholder text.
	SearchPlaceholder string `json:"search_placeholder,omitempty"`
	// SearchFocus puts the cursor in the filter box as the page loads (not
	// on a touch screen), for a list that is a picker: type, and Enter opens
	// the first row that matches when rows are links (RowLink).
	SearchFocus bool `json:"search_focus,omitempty"`
	// RecordsField extracts the rows from a specific key of the GET
	// response. Use when one endpoint returns multiple lists in a
	// shaped object (e.g. `{pending: [...], active: [...]}`) and you
	// want a Table for each. Empty = auto-detect (top-level array,
	// then `.conversations`, then first-key list).
	RecordsField string `json:"records_field,omitempty"`
	// RowLink names a FIELD on each record holding a destination URL,
	// which makes the whole row navigate there on click. Same shape as
	// Col.Link (a field name, not a template) so the endpoint stays the
	// one place a destination is decided — which matters when reaching it
	// depends on who is asking, since the server can emit the field for
	// viewers who may follow it and leave it empty for those who may not.
	//
	// Rows whose field is empty, or whose value isn't http(s):// or a
	// root-relative path, simply don't link. A row can therefore be
	// clickable or inert per-record without a second table.
	//
	// Clicks on row actions (buttons, toggles, selects, links) are never
	// swallowed; only the row's own dead space navigates. Ctrl/Cmd/middle
	// click opens in a new tab, as with any link.
	RowLink string `json:"row_link,omitempty"`
	// ReorderURL lets the reader put the rows in their own order. Each row
	// gets a grip: drag it (mouse or touch), or focus it and use the arrow
	// keys. A row moves only within its group. When a move ends, the table
	// POSTs {"order": [row keys]} to this URL: every row, in the order now
	// shown. The endpoint stores it and returns rows in that order from
	// Source from then on (the table never sorts them itself, so leave SortBy
	// empty). A failed save says so and puts back what the server holds.
	//
	// Needs RowKey. Off while the search box narrows the list.
	ReorderURL string `json:"reorder_url,omitempty"`
	// ReorderFixed names a FIELD that, when truthy on a row, keeps that row
	// where the server put it: it gets no grip. Its key is still in the
	// order sent, so the endpoint sees every row.
	ReorderFixed string `json:"reorder_fixed,omitempty"`
}

// Refresh sets AutoRefreshMS from a time.Duration for ergonomic Go.
func (t Table) Refresh(d time.Duration) Table {
	t.AutoRefreshMS = int(d / time.Millisecond)
	return t
}

func (Table) componentType() string { return "table" }

func (t Table) MarshalJSON() ([]byte, error) {
	type alias Table
	return json.Marshal(struct {
		Type string `json:"type"`
		alias
	}{"table", alias(t)})
}

// Col defines one column in a Table.
//
// Type values:
//   - ""        — plain text (default), formatted via Format
//   - "badge"   — render as a colored badge. Uses Badges to map the
//     record's field value to {label, color}. Ideal for
//     boolean state indicators ("Open" / "Secured",
//     "Enabled" / "Disabled"). Color values: "success",
//     "warning", "danger", "mute".
//   - "time"    — how long a piece of work has run. Field holds when it
//     started and End names the field holding when it ended (empty
//     while it runs). Running, a spinner and the elapsed time, ticked
//     in the browser so a list fetched once still counts; finished,
//     "took 3m10s · 12m ago". A cell of its own that never shrinks or
//     fades: put it before the status it is about, and keep times out
//     of status text, where the end of the line is what gets cut.
type Col struct {
	Field  string         `json:"field"`
	Label  string         `json:"label,omitempty"`
	Flex   int            `json:"flex,omitempty"`   // CSS flex weight; 0 = auto
	Format string         `json:"format,omitempty"` // "reltime", "bytes", "thousands", "" (plain)
	Mute   bool           `json:"mute,omitempty"`   // render with --text-mute color
	Type   string         `json:"type,omitempty"`   // "" | "badge" | "dot" | "pills" (array field -> inert chips) | "image" (field holds a URL -> thumbnail)
	Badges []BadgeMapping `json:"badges,omitempty"` // for type="badge" + type="dot" (Label ignored for "dot"; only Color used)
	// End names the field holding when the work ended, for Type "time"
	// (Field holds when it started). Empty or zero: still running.
	End string `json:"end,omitempty"`
	// Link names another field holding a URL; when set the cell renders as a
	// clickable anchor (text = this column's Field value, href = the Link field's
	// value). The framework builds the anchor safely — set this instead of
	// embedding raw <a> HTML in a cell value (which is escaped and shows as
	// literal markup). Only http(s)/relative hrefs render as links.
	//
	// A destination INSIDE this deployment navigates in place; only one that
	// leaves it opens a new tab. Forcing a tab on an in-app link strands the
	// back chevron — a fresh tab has no history, so it falls through to the
	// declared parent and lands somewhere the reader never was — and leaves the
	// list they came from open behind it. Matches RowLink, which has always
	// navigated in place. Cmd/ctrl-click and middle-click still open a tab,
	// because this is a real anchor and the browser handles that better than
	// the framework can.
	Link string `json:"link,omitempty"`
	// Line puts this column on a SECOND line beneath the first, for a row
	// carrying more than fits across: a name, a state, an origin, a
	// description and two controls do not fit across one line, and ellipsizing the
	// description to make them is cutting the part that says what the thing
	// is.
	//
	// 0 or 1 is the first line, 2 the second. A table where nothing asks for
	// it keeps the single-line layout it was written for.
	Line int `json:"line,omitempty"`
	// Card places this column on a card, in a Table with Cards set. A column
	// with no Card role sits on the card's top line with the name and any
	// badges. The roles, top to bottom as declared:
	//   - "sub"   — small and quiet, tucked under the name: what the thing is.
	//   - "box"   — in a box edged with the card's colour: the one line that
	//     says how the thing stands (its last activity, where it goes).
	//   - "line"  — an ordinary line of text.
	//   - "field" — a labelled row, the column's Label beside its value. The
	//     first one is set off by a rule, and an empty one is left out.
	Card string `json:"card,omitempty"`
	// Opens makes the value the way to change it: the Label of a "modal"
	// RowAction on the same table, opened by a click on the value. The action
	// is then not drawn as a button as well, so a setting a card shows is
	// changed where it is read, not from a menu beside Delete. Where the
	// action's OnlyIf/HideIf leave it out for a row, the value is plain text.
	// It may also name a client row action (Method "client"), for a
	// setting the app draws itself.
	Opens string `json:"opens,omitempty"`
	// Empty is what a column that Opens shows when the value is blank, so the
	// way in is there before anything is set. Default "None".
	Empty string `json:"empty,omitempty"`
}

// RowAction adds an interactive control to each table row.
//
// Type values:
//   - "toggle" — iOS switch. Field is the boolean field on the record;
//     change POSTs {Field: newValue} to PostTo. With OffTo set, turning it
//     on POSTs to PostTo and turning it off POSTs to OffTo, with no body:
//     the shape of an endpoint taken as ?action=enable and ?action=disable,
//     which an Enable/Disable button pair used to post to. Invert when the
//     field says off (a "disabled" flag) rather than on.
//
// PostTo placeholders are FIELD NAMES on the record: "?name={name}&owner=
// {owner}". They are resolved by looking the key up on the row, so a
// placeholder naming no field resolves to EMPTY rather than erroring, and the
// control posts to a URL missing the thing it meant to identify. In
// particular {row_key} is not a placeholder: name the field the row key holds.
//   - "select" — inline dropdown. Options must be set; on change POSTs
//     {Field: newValue} (or full record if not PATCH). Use for tables
//     where each row picks from a small enum (e.g. routing tier).
//     Label, when set, captions it on its left, as a toggle's does.
//   - "number" — inline numeric input. Min/Max bound the value; on
//     blur or change POSTs {Field: newValue}.
//     Decimals takes a fraction; PlaceholderField shows a row's fallback
//     greyed and posts null for an emptied box.
//   - "button" — labeled button. On click, POSTs (or GETs if Method
//     set) to PostTo. Optional Confirm shows a dialog first.
//     Method "client" instead dispatches to a browser handler
//     registered via window.uiRegisterClientAction — PostTo names
//     the handler, which receives {record, button, reload}.
//   - "expand" — toggleable expansion below the row. Render contains
//     the component shown when expanded; the {row_key} placeholder is
//     substituted into any Source URLs inside.
//   - "modal"  — opens Render in a dialog. Same nested-component +
//     {row_key} substitution as "expand"; the mounted component
//     also receives the row record as ctx plus a __closeModal
//     hook, so a submit-mode FormPanel (Source: per-record GET,
//     PostURL: list upsert endpoint) becomes a prefilled "edit
//     this row" dialog that closes itself on save. Label is the
//     button text and dialog title; Width overrides the dialog
//     max-width (default 520px). Use the ModalAction helper.
type RowAction struct {
	Type    string          `json:"type"`
	Field   string          `json:"field,omitempty"`   // toggle: field on record
	Label   string          `json:"label,omitempty"`   // button + expand: button text
	PostTo  string          `json:"post_to,omitempty"` // toggle + button
	Method  string          `json:"method,omitempty"`  // toggle: PATCH/POST (default POST). button: GET/POST/DELETE (default POST).
	Confirm string          `json:"confirm,omitempty"` // button: confirm() prompt
	Render  json.RawMessage `json:"render,omitempty"`  // expand: nested Component
	// OffTo (toggle only) is where turning the switch OFF posts, when the
	// endpoint takes the change as two URLs rather than the field in a body;
	// PostTo is then where turning it on posts. Same placeholders as PostTo.
	OffTo string `json:"off_to,omitempty"`
	// Invert (toggle only) shows the switch on when Field is FALSE: for a
	// record that stores the off state ("disabled") rather than the on one.
	Invert bool `json:"invert,omitempty"`
	// ConfirmField names a record field holding THIS row's confirm prompt,
	// used in place of Confirm when the row carries one. For a question whose
	// honest answer differs per row: "delete this?" is the same everywhere,
	// "take this back?" is not when one row's recipient depends on it and
	// the next one's does not.
	ConfirmField string `json:"confirm_field,omitempty"`
	// Line 2 puts the action at the start of the row's SECOND line (as
	// Col.Line does a column), under the name and ahead of that line's
	// text, rather than among the buttons at the row's end: for a row's own
	// setting (its role, what it is used for) that reads with the row. In a
	// plain table; a Cards table and a Leading action ignore it.
	Line int `json:"line,omitempty"`
	// Leading places the action at the FAR LEFT of the row, before the
	// columns. Use for the most-frequently-tapped control (typically a
	// primary toggle) so it's always thumb-reachable on narrow phones,
	// even when long row text would otherwise push it off-screen.
	Leading bool `json:"leading,omitempty"`
	// Compact strips text padding and uses icon-only sizing (≈32px
	// square instead of 44px wide). Use for secondary buttons when the
	// row gets tight on small screens.
	Compact bool `json:"compact,omitempty"`
	// OnlyIf renders the action only when record[field] is truthy.
	// Use for conditional buttons like "Approve" that only apply when
	// a record's `pending` flag is set.
	OnlyIf string `json:"only_if,omitempty"`
	// HideIf is the inverse — render only when record[field] is FALSY.
	// Pair with OnlyIf-on-the-same-field to flip between two actions
	// (e.g. show "Disable" when not disabled, "Enable" when disabled).
	HideIf string `json:"hide_if,omitempty"`
	// Variant styles the action: "danger" colors a button red. Empty
	// uses the default neutral styling.
	Variant string `json:"variant,omitempty"`
	// Options for select-type AND segmented-type row actions. A "segmented"
	// action renders these as a single-select pill track (each option a
	// segment, the one matching record[Field] highlighted) instead of a
	// dropdown — use it for a short, mutually-exclusive ladder the user
	// should see all of at once (e.g. an access-lockdown level). Picking a
	// segment POSTs {Field: value} to PostTo, same as select.
	Options []SelectOption `json:"options,omitempty"`
	// Min, Max for number-type row actions.
	Min int `json:"min,omitempty"`
	Max int `json:"max,omitempty"`
	// Decimals lets a number-type row action take a fraction, to that many
	// places (a price); 0 takes whole numbers.
	Decimals int `json:"decimals,omitempty"`
	// PlaceholderField names a record field shown greyed in a number-type
	// row action's empty box: what an empty box stands for (a default from
	// elsewhere). With it, emptying the box posts null, so the row goes back
	// to that, rather than 0.
	PlaceholderField string `json:"placeholder_field,omitempty"`
	// DisableIf hides/disables the control when record[field] is truthy.
	// Use for "private" rows that can't pick certain options (e.g. a
	// private routing stage that can't route to lead).
	DisableIf string `json:"disable_if,omitempty"`
	// FilterOptions removes specific options from a select when
	// record[field] is truthy. Comma-separated list of option values.
	FilterOptionsIf string `json:"filter_options_if,omitempty"`
	FilterOptions   string `json:"filter_options,omitempty"`
	// Width sets the inline control's width (CSS string like "9rem").
	// Use to right-size select/number inputs in dense tables. For
	// modal-type actions it is the dialog max-width (default 520px).
	Width string `json:"width,omitempty"`
	// Title is a modal's dialog title, with {field} filled from the row
	// ("{name}"), for a dialog that is about one row rather than an action.
	// Default: the Label.
	Title string `json:"title,omitempty"`
	// DefaultField (select-type only) names a field on the record
	// that holds the "default" value for that row. The runtime
	// appends a "*" to the matching option's label so users can
	// see at a glance which choice is the out-of-the-box default,
	// even when they've overridden it. Generic — any per-row select
	// with a per-row default (LLM routing stages, app-specific
	// "default theme" pickers, etc.) can opt in.
	DefaultField string `json:"default_field,omitempty"`
	// RedirectURL (button-type only) — after a successful POST,
	// navigate to this URL instead of reloading the table. Supports
	// {field} placeholders that substitute from the response JSON
	// (e.g. {id} → resp.id), so a "Run" button can route the user
	// to a watch page using the freshly-created session ID.
	// Combine with RedirectTarget to control window placement.
	RedirectURL string `json:"redirect_url,omitempty"`
	// RedirectTarget — "_blank" opens in a new tab (default), "_self"
	// replaces the current page. Only used when RedirectURL is set.
	RedirectTarget string `json:"redirect_target,omitempty"`
	// Optimistic (button-type only) — when true, the row hides
	// immediately on click (before the request fires) and is restored
	// only if the request fails. Default false (table reloads after
	// successful response). Use for delete-style actions where the
	// "thing is gone" feedback is the whole point — the round-trip
	// shouldn't gate the visual.
	Optimistic bool `json:"optimistic,omitempty"`
	// Invalidate — sources to refetch after the action succeeds, for
	// what it changed ELSEWHERE. A row action already reloads its own
	// table and rebroadcasts its source, which covers the common case;
	// this is for the action whose real effect lands somewhere else on
	// the page. Installing from a catalog writes connectors, tools,
	// credentials and skills — every one of them a section of its own,
	// and the point of the install is that you then go and review them.
	//
	// The in-place controls (select, number) honour it too, and they are
	// the exception to the first sentence: they do NOT reload their own
	// table, since the control already shows the new value. Name here the
	// other tables that render the same rows, or they keep the old one.
	Invalidate []string `json:"invalidate,omitempty"`
	// Group puts the action in a menu on its row, under a "<Group> ▾" button,
	// instead of beside the others: for what a row rarely needs (a spec
	// editor, an export), so the button people want is the obvious one.
	// Actions sharing a Group share the menu, in declared order; only_if and
	// hide_if gate each one as usual, and a menu left empty is not shown.
	Group string `json:"group,omitempty"`
}

// Expand is a helper to wrap a nested Component for expand-type RowActions.
func Expand(label string, c Component) RowAction {
	return RowAction{
		Type:   "expand",
		Label:  label,
		Render: marshalComponent(c),
	}
}

// ExpandIf is Expand with OnlyIf/HideIf gating on a row field's truthiness —
// e.g. show a Connect expander only while a row is not yet connected. Pass an
// empty string to skip either gate.
func ExpandIf(label, onlyIf, hideIf string, c Component) RowAction {
	a := Expand(label, c)
	a.OnlyIf, a.HideIf = onlyIf, hideIf
	return a
}

// ModalAction wraps a nested Component for modal-type RowActions: a per-row
// button that opens c in a dialog, with the same {row_key} URL substitution
// as Expand. Pair with a submit-mode FormPanel (Source: per-record GET,
// PostURL: list upsert endpoint) for a prefilled "edit this row" dialog —
// the form closes the dialog on a successful save and its Invalidate list
// refreshes the table behind it.
func ModalAction(label string, c Component) RowAction {
	return RowAction{
		Type:   "modal",
		Label:  label,
		Render: marshalComponent(c),
	}
}

// ModalActionIf is ModalAction with OnlyIf/HideIf gating on a row field's
// truthiness (like ExpandIf) — e.g. show a "Request to publish" modal only while a
// row is eligible. Pass an empty string to skip either gate.
func ModalActionIf(label, onlyIf, hideIf string, c Component) RowAction {
	a := ModalAction(label, c)
	a.OnlyIf, a.HideIf = onlyIf, hideIf
	return a
}
