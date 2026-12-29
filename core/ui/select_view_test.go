package ui

import (
	"encoding/json"
	"strings"
	"testing"
)

// selectViewHarness slices the picker's choice and fill out of the shipped
// runtime, with the substitute they share, so they run without a DOM.
func selectViewHarness(t *testing.T, body string) string {
	t.Helper()
	src := readRuntimeFile(t, "74_select_view.js")
	i := strings.Index(src, "function selectViewPick(")
	end := strings.Index(src, "components.select_view = ")
	if i < 0 || end < i {
		t.Fatal("the picker's choice and fill are gone")
	}
	pre := readRuntimeFile(t, "00_prelude.js")
	si := strings.Index(pre, "function substitute(template, record, keepUnknown) {")
	se := strings.Index(pre, "function lookup(obj, path) {")
	le := strings.Index(pre[se:], "\n  }\n")
	if si < 0 || se < si || le < 0 {
		t.Fatal("substitute or lookup moved")
	}
	return pre[si:se] + pre[se:se+le+4] + src[i:end] + `
function fail(m) { console.log('FAIL ' + m); process.exit(1); }
` + body + `
console.log('OK');
`
}

// After the options load: an option that was not there before is chosen (it
// was just made); otherwise the chosen one while it lasts, else the first,
// and nothing at all when there are no options.
func TestASelectViewChoosesWhatWasJustMade(t *testing.T) {
	runFilterJS(t, selectViewHarness(t, `
if (selectViewPick(null, ['a', 'b'], null) !== 'a') fail('first load: the first');
if (selectViewPick(['a', 'b'], ['a', 'b'], 'b') !== 'b') fail('a reload keeps the chosen one');
if (selectViewPick(['a', 'b'], ['a', 'b', 'c'], 'a') !== 'c') fail('a new option is chosen');
if (selectViewPick(['a', 'b'], ['a'], 'b') !== 'a') fail('the chosen one gone: the first');
if (selectViewPick(['a'], [], 'a') !== null) fail('no options: nothing');
if (selectViewPick(null, ['a', 'b'], 'b') !== 'b') fail('the first load keeps a choice already made');
`))
}

// The chosen value fills its placeholder everywhere in the declared
// component, encoded, and leaves the component's own row placeholders alone.
func TestASelectViewFillsItsPlaceholder(t *testing.T) {
	runFilterJS(t, selectViewHarness(t, `
var c = {type: 'table', source: 'api/e?list={list}', row_actions: [{post_to: 'api/e?list={list}&key={key}'}]};
var got = selectViewFill(c, 'list', 'skip for now');
if (got.source !== 'api/e?list=skip%20for%20now') fail('source: ' + got.source);
if (got.row_actions[0].post_to !== 'api/e?list=skip%20for%20now&key={key}') fail('row action: ' + got.row_actions[0].post_to);
if (c.source !== 'api/e?list={list}') fail('the declared component was changed');
`))
}

// It marshals what the runtime reads, its parts as components.
func TestASelectViewMarshals(t *testing.T) {
	b, err := json.Marshal(SelectView{Label: "List", OptionsSource: "api/l", Param: "list",
		Body: Table{Source: "api/e?list={list}"}, Actions: []Component{Button{Label: "Clear", URL: "api/c?list={list}"}}, EmptyText: "none"})
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{`"type":"select_view"`, `"options_source":"api/l"`, `"param":"list"`, `"body":{"type":"table"`, `"actions":[{"type":"button"`, `"empty_text":"none"`} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %s in %s", want, s)
		}
	}
}

// A table's rows never shrink. Under ScrollRows the list gets a max-height,
// and a flex column fits its children into it by squeezing them: rows of two
// lines, or stacked at phone width, piled into each other instead of the list
// scrolling.
func TestARowNeverShrinksUnderAHeightCap(t *testing.T) {
	if !strings.Contains(runtimeCSS, ".ui-table-list > * { flex-shrink: 0; }") {
		t.Error("runtime.css lets a table's rows shrink")
	}
}
