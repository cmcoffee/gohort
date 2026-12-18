package temptool

// The approval checklist (docs/design/approval-gate.md): a toolbox action
// set to Ask can name one of the toolbox's reads that shows what a call
// touches (TempToolAction.CheckWith) and its own list parameter that names
// the items (CheckItems). Before the approval card is drawn, the read runs
// for the items the call names, its rows become a checklist on the card, and
// the call runs once on what the person left ticked.
//
// Everything here fails toward the card of today: a read that errors, times
// out, returns no rows or too many, or rows that match none of the call's
// ids gives no checklist and says why, never a call that runs unasked. And
// the list can only narrow the call: a row the read returns for an id the
// call did not name is dropped, and NarrowCall keeps only the call's own
// elements.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/textutil"
)

// checklistMaxRows is the most rows a checklist shows. A read returning more,
// or a call naming more items, falls back to the ordinary card (owner
// decision, 2026-12-17: no paging).
const checklistMaxRows = 100

// checklistReadTimeout is how long the read may take before the card is
// drawn without the list. A var so a test can wait less.
var checklistReadTimeout = 30 * time.Second

// checklistFields is how many of a row's fields a line shows, and
// checklistFieldLen how long each may be.
const (
	checklistFields   = 4
	checklistFieldLen = 80
)

// ChecklistItem is one line of an approval card's checklist: the id the
// answer returns, a few short fields of the read's row that say what it is,
// a note ("not found"), and whether it starts ticked.
type ChecklistItem struct {
	ID     string
	Fields []string
	Note   string
	Ticked bool
}

// Checklist is what ChecklistFor found for one call. Items is the list for
// the card, nil when there is none; Param is the call's parameter it came
// from. Missing says why an action that asks for a list has none ("" when it
// asks for none, or one was drawn).
type Checklist struct {
	Param   string
	Items   []ChecklistItem
	Missing string
}

// ValidateChecklist reports what is wrong with setting the action named
// action of tt to show the read named with, its items in the parameter
// items; nil when both are blank (the setting is off) or both fit. The
// action must write, the read must be another action of the toolbox that
// only reads and is switched on, and items must be one of the action's list
// parameters.
func ValidateChecklist(tt TempTool, action, with, items string) error {
	with, items = strings.TrimSpace(with), strings.TrimSpace(items)
	if with == "" && items == "" {
		return nil
	}
	if with == "" || items == "" {
		return fmt.Errorf("choose both what to show and which parameter holds the items, or neither")
	}
	act, ok := toolboxAction(tt, action)
	if !ok {
		return fmt.Errorf("no action %s on this tool", action)
	}
	if !ActionWrites(act) {
		return fmt.Errorf("%s only reads: a list before asking is for an action that changes something", action)
	}
	if p, ok := act.Params[items]; !ok || p.Type != "array" {
		return fmt.Errorf("%s has no list parameter named %s", action, items)
	}
	read, ok := toolboxAction(tt, with)
	switch {
	case !ok:
		return fmt.Errorf("no action %s on this tool", with)
	case with == action:
		return fmt.Errorf("an action cannot show itself")
	case ActionWrites(read):
		return fmt.Errorf("%s changes something: only an action that reads can run before asking", with)
	case read.Disabled:
		return fmt.Errorf("%s is switched off", with)
	}
	return nil
}

// ChecklistParams is the list parameters of the action named action of tt:
// what "Items are in" offers.
func ChecklistParams(tt TempTool, action string) []string {
	act, ok := toolboxAction(tt, action)
	if !ok {
		return nil
	}
	var out []string
	for name, p := range act.Params {
		if p.Type == "array" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func toolboxAction(tt TempTool, name string) (TempToolAction, bool) {
	for _, a := range tt.Actions {
		if a.Name == name {
			return a, true
		}
	}
	return TempToolAction{}, false
}

// ChecklistFor runs the read the action named action of tt shows before
// asking, for the items args names, and builds the card's checklist from its
// rows. A Checklist with no Items and no Missing means the action asks for
// no list (or the call names no items), so the card is the ordinary one.
func ChecklistFor(sess *ToolSession, tt *TempTool, action string, args map[string]any) Checklist {
	if tt == nil || tt.Mode != TempToolModeToolbox {
		return Checklist{}
	}
	act, ok := toolboxAction(*tt, action)
	if !ok || act.CheckWith == "" || act.CheckItems == "" {
		return Checklist{}
	}
	cl := Checklist{Param: act.CheckItems}
	if err := ValidateChecklist(*tt, action, act.CheckWith, act.CheckItems); err != nil {
		cl.Missing = "its setting no longer fits the tool (" + err.Error() + ")"
		return cl
	}
	ids, ok := callIDs(args[act.CheckItems])
	switch {
	case !ok:
		cl.Missing = "the call's " + act.CheckItems + " is not a list"
		return cl
	case len(ids) == 0:
		return Checklist{}
	case len(ids) > checklistMaxRows:
		cl.Missing = fmt.Sprintf("the call names more than %d items", checklistMaxRows)
		return cl
	}
	read, _ := toolboxAction(*tt, act.CheckWith)
	out, err := runChecklistRead(sess, tt, read, args, act.CheckItems, ids)
	if err != nil {
		cl.Missing = err.Error()
		return cl
	}
	rows, err := replyRows(out)
	if err != nil {
		cl.Missing = act.CheckWith + " " + err.Error()
		return cl
	}
	if len(rows) > checklistMaxRows {
		cl.Missing = fmt.Sprintf("%s returned more than %d rows", act.CheckWith, checklistMaxRows)
		return cl
	}
	items, matched := matchRows(rows, ids)
	if !matched {
		cl.Missing = "none of the rows " + act.CheckWith + " returned matched an item the call names"
		return cl
	}
	cl.Items = items
	return cl
}

// callIDs is the call's list of items as text, in its order, once each.
// False when the value is not a list. A list sent as a JSON string, as a
// model sometimes does, is read as the list it spells.
func callIDs(v any) ([]string, bool) {
	if s, isStr := v.(string); isStr {
		s = strings.TrimSpace(s)
		if !strings.HasPrefix(s, "[") {
			return nil, false
		}
		var list []any
		if json.Unmarshal([]byte(s), &list) != nil {
			return nil, false
		}
		v = list
	}
	var raw []any
	switch l := v.(type) {
	case []any:
		raw = l
	case []string:
		for _, s := range l {
			raw = append(raw, s)
		}
	case nil:
		return nil, true
	default:
		return nil, false
	}
	seen := map[string]bool{}
	var ids []string
	for _, x := range raw {
		id, ok := idText(x)
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, true
}

// idText is a scalar as the text an id is compared by.
func idText(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		s := strings.TrimSpace(x)
		return s, s != ""
	case json.Number:
		return x.String(), true
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), true
	case int:
		return strconv.Itoa(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case bool:
		return strconv.FormatBool(x), true
	}
	return "", false
}

// runChecklistRead calls the read with the call's ids: in its list parameter
// of the same name, or its only list parameter, or with none (a list, whose
// rows are then matched by id). The call's other arguments that the read also
// takes go with them (the folder or account the items are in). It only
// reads, so it is not asked about; it runs through the toolbox's own
// dispatcher, with the same credential, sandbox and audit as any call.
func runChecklistRead(sess *ToolSession, tt *TempTool, read TempToolAction, callArgs map[string]any, param string, ids []string) (string, error) {
	args := map[string]any{"action": read.Name}
	listParam := ""
	if p, ok := read.Params[param]; ok && p.Type == "array" {
		listParam = param
	} else {
		var lists []string
		for name, p := range read.Params {
			if p.Type == "array" {
				lists = append(lists, name)
			}
		}
		if len(lists) == 1 {
			listParam = lists[0]
		}
	}
	for name, p := range read.Params {
		if name == listParam || p.Type == "array" {
			continue
		}
		if v, ok := callArgs[name]; ok {
			args[name] = v
		}
	}
	if listParam != "" {
		list := make([]any, len(ids))
		for i, id := range ids {
			list[i] = id
		}
		args[listParam] = list
	}
	type answer struct {
		out string
		err error
	}
	ch := make(chan answer, 1)
	go func() {
		out, err := dispatchTempTool(sess, tt, args)
		ch <- answer{out, err}
	}()
	select {
	case a := <-ch:
		if a.err != nil {
			return "", fmt.Errorf("%s failed: %s", read.Name, textutil.Clip(a.err.Error(), 200))
		}
		return a.out, nil
	case <-time.After(checklistReadTimeout):
		return "", fmt.Errorf("%s did not answer in %s", read.Name, checklistReadTimeout)
	}
}

// replyRows is the read's rows: the reply itself when it is a JSON list,
// else the one list at its top level, else the one list one level down.
// Each row is kept raw so its fields keep the reply's order.
func replyRows(out string) ([]json.RawMessage, error) {
	raw, ok := firstJSON(out)
	if !ok {
		return nil, fmt.Errorf("did not reply with JSON")
	}
	if rows, ok := asList(raw); ok {
		return rows, nil
	}
	fields, ok := orderedObject(raw)
	if !ok {
		return nil, fmt.Errorf("replied with neither a list nor an object")
	}
	var found [][]json.RawMessage
	for _, f := range fields {
		if rows, ok := asList(f.raw); ok {
			found = append(found, rows)
		}
	}
	if len(found) == 0 {
		for _, f := range fields {
			inner, ok := orderedObject(f.raw)
			if !ok {
				continue
			}
			for _, g := range inner {
				if rows, ok := asList(g.raw); ok {
					found = append(found, rows)
				}
			}
		}
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("did not reply with one list of rows")
	}
	return found[0], nil
}

// firstJSON is the first JSON value in out: the whole of it, or from the
// first line that opens a list or an object (a reply with a status line
// above its body).
func firstJSON(out string) (json.RawMessage, bool) {
	s := strings.TrimSpace(out)
	try := func(s string) (json.RawMessage, bool) {
		var raw json.RawMessage
		if json.NewDecoder(strings.NewReader(s)).Decode(&raw) != nil {
			return nil, false
		}
		return raw, true
	}
	if strings.HasPrefix(s, "[") || strings.HasPrefix(s, "{") {
		return try(s)
	}
	for _, line := range strings.SplitAfter(s, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") || strings.HasPrefix(t, "{") {
			return try(s[strings.Index(s, line):])
		}
	}
	return nil, false
}

func asList(raw json.RawMessage) ([]json.RawMessage, bool) {
	if t := bytes.TrimSpace(raw); len(t) == 0 || t[0] != '[' {
		return nil, false
	}
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil {
		return nil, false
	}
	return rows, true
}

// orderedField is one field of a JSON object, in the object's order.
type orderedField struct {
	key string
	raw json.RawMessage
}

func orderedObject(raw json.RawMessage) ([]orderedField, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	var out []orderedField
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, _ := tok.(string)
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return nil, false
		}
		out = append(out, orderedField{key, v})
	}
	return out, true
}

// scalarText is a field's value as text, when it is a string, number or
// bool; false for an object, a list or null.
func scalarText(raw json.RawMessage) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return "", false
	}
	return idText(v)
}

// matchRows makes the checklist from the read's rows: one line per id the
// call names, in its order, from the row whose id field holds it. The id
// field is the one whose values match the most of the call's ids. Rows for
// ids the call did not name are dropped; an id with no row is "not found"
// and unticked. False when no row matches any id.
func matchRows(rows []json.RawMessage, ids []string) ([]ChecklistItem, bool) {
	named := map[string]bool{}
	for _, id := range ids {
		named[id] = true
	}
	var parsed [][]orderedField
	hits := map[string]int{}
	var keyOrder []string
	for _, r := range rows {
		fields, ok := orderedObject(r)
		if !ok {
			continue
		}
		parsed = append(parsed, fields)
		for _, f := range fields {
			if v, ok := scalarText(f.raw); ok && named[v] {
				if _, seen := hits[f.key]; !seen {
					keyOrder = append(keyOrder, f.key)
				}
				hits[f.key]++
			}
		}
	}
	idKey := ""
	for _, k := range keyOrder {
		if idKey == "" || hits[k] > hits[idKey] {
			idKey = k
		}
	}
	if idKey == "" {
		return nil, false
	}
	byID := map[string][]orderedField{}
	for _, fields := range parsed {
		for _, f := range fields {
			if f.key != idKey {
				continue
			}
			if v, ok := scalarText(f.raw); ok && named[v] {
				if _, dup := byID[v]; !dup {
					byID[v] = fields
				}
			}
		}
	}
	items := make([]ChecklistItem, 0, len(ids))
	for _, id := range ids {
		fields, found := byID[id]
		if !found {
			items = append(items, ChecklistItem{ID: id, Note: "not found"})
			continue
		}
		it := ChecklistItem{ID: id, Ticked: true}
		for _, f := range fields {
			if f.key == idKey || len(it.Fields) == checklistFields {
				continue
			}
			v, ok := scalarText(f.raw)
			v = strings.Join(strings.Fields(v), " ")
			if !ok || v == "" {
				continue
			}
			it.Fields = append(it.Fields, textutil.Clip(v, checklistFieldLen))
		}
		items = append(items, it)
	}
	return items, true
}

// NarrowCall makes the call run on kept: param keeps only its own elements
// whose id is in kept, in their order, as the call sent them. It never adds
// one. The result says what ran and what was kept out, for the call's reply
// to the model; "" when nothing was kept out.
func NarrowCall(args map[string]any, param string, kept []string) string {
	keep := map[string]bool{}
	for _, id := range kept {
		keep[id] = true
	}
	v := args[param]
	if s, isStr := v.(string); isStr {
		var list []any
		if json.Unmarshal([]byte(strings.TrimSpace(s)), &list) == nil {
			v = list
		}
	}
	var raw []any
	switch l := v.(type) {
	case []any:
		raw = l
	case []string:
		for _, s := range l {
			raw = append(raw, s)
		}
	}
	out := []any{}
	var ran, left []string
	seen := map[string]bool{}
	for _, x := range raw {
		id, ok := idText(x)
		if ok && keep[id] {
			out = append(out, x)
			if !seen[id] {
				ran = append(ran, id)
			}
		} else if ok && !seen[id] {
			left = append(left, id)
		}
		seen[id] = true
	}
	args[param] = out
	if len(left) == 0 {
		return ""
	}
	shown := left
	more := ""
	if len(shown) > 10 {
		shown, more = shown[:10], fmt.Sprintf(" and %d more", len(left)-10)
	}
	return fmt.Sprintf("Ran on %d of the %d items in %s: the person approving it unticked %d (%s%s). They were left as they are on purpose; do not try them again unless asked.",
		len(ran), len(ran)+len(left), param, len(left), strings.Join(shown, ", "), more)
}
