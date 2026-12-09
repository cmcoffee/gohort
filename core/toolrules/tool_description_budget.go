package toolrules

// Length budgets for LLM-authored tool text.
//
// Every character of a tool's description and param descriptions is
// re-sent on EVERY turn the tool is in the catalog, for the life of the
// tool. An authoring LLM has no feel for that cost — left unguided it
// writes a tutorial where a sentence would do, and the bill lands on
// every future conversation rather than on the turn that wrote it.
//
// The caps are deliberately generous: a tool that genuinely needs more
// than two sentences is rare, so anything that trips these is bloat, not
// a tool with unusually much to say. Rules that don't fit belong in the
// tool's own error messages (read only when they fire) or in the param
// descriptions (read only when that param is in play) — not in the
// catalog line that every turn pays for.
//
// Enforced at the AUTHORING ENTRY POINTS only (tool_def create/update,
// add_tool), never inside the shared create path: update round-trips a
// stored tool back through creation, and a legacy over-long description
// must not block an edit that isn't touching it.

import (
	"fmt"
	"sort"
	"strings"
)

const (
	// MaxToolDescription caps a tool's top-level description.
	MaxToolDescription = 500
	// MaxActionDescription caps one toolbox sub-action's description.
	// Tighter than the tool cap: a toolbox pays it once per action.
	MaxActionDescription = 250
	// MaxParamDescription caps one parameter's description.
	MaxParamDescription = 250
)

// CheckDescriptionBudget rejects an over-long description with an error
// that says what to cut. where names the offender for the LLM
// ("description", "actions[2] (list_issues) description", ...).
func CheckDescriptionBudget(where, text string, max int) error {
	if n := len([]rune(text)); n > max {
		return overBudget{where, n, max}.err()
	}
	return nil
}

// err is the refusal for one description past its cap.
func (o overBudget) err() error {
	where, n, max := o.where, o.n, o.max
	return fmt.Errorf("%s is %d characters: the cap is %d. This text is re-sent on every turn for the life of the tool, so it has to earn its length. "+
		"Rewrite it as one or two sentences saying WHAT the tool does and WHEN to reach for it. Cut: worked examples, restated param docs, "+
		"failure modes (put those in the error the tool returns, where they're read only when they happen), and anything the caller learns by simply calling it",
		where, n, max)
}

// CheckAuthoredToolText walks the description-bearing fields of a
// create/update arg map and enforces the budgets. Only fields actually
// PRESENT are checked.
//
// Every offender is named in one refusal. Naming the first alone sent a
// toolbox edit back once per over-long action: a 27-action update was
// refused six times over, each retry finding the next.
func CheckAuthoredToolText(args map[string]any) error {
	var over []overBudget
	check := func(where, text string, max int) {
		if n := len([]rune(text)); n > max {
			over = append(over, overBudget{where, n, max})
		}
	}
	if s, ok := args["description"].(string); ok {
		check("description", s, MaxToolDescription)
	}
	checkParamDescriptions("params", args["params"], check)
	acts, _ := args["actions"].([]any)
	for i, raw := range acts {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		where := fmt.Sprintf("actions[%d]", i)
		if name, _ := m["name"].(string); name != "" {
			where = fmt.Sprintf("actions[%d] (%s)", i, name)
		}
		if s, ok := m["description"].(string); ok {
			check(where+" description", s, MaxActionDescription)
		}
		checkParamDescriptions(where+" params", m["params"], check)
	}
	switch len(over) {
	case 0:
		return nil
	case 1:
		return over[0].err()
	}
	parts := make([]string, 0, len(over))
	for _, o := range over {
		parts = append(parts, fmt.Sprintf("%s (%d, cap %d)", o.where, o.n, o.max))
	}
	return fmt.Errorf("%d descriptions are over their caps: %s. This text is re-sent on every turn for the life of the tool, so it has to earn its length. "+
		"Rewrite each as one or two sentences saying WHAT it does and WHEN to reach for it, and send them all in one update. Cut: worked examples, restated param docs, "+
		"failure modes (put those in the error the tool returns, where they're read only when they happen), and anything the caller learns by simply calling it",
		len(over), strings.Join(parts, "; "))
}

// overBudget is one description past its cap.
type overBudget struct {
	where  string
	n, max int
}

// checkParamDescriptions runs check over a {param: {type, description}}
// object. Params are walked in sorted order so a retry names the offenders
// in the same order: a map walk would shuffle them and read like the cap is
// moving.
func checkParamDescriptions(where string, raw any, check func(where, text string, max int)) {
	m, ok := raw.(map[string]any)
	if !ok {
		return
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		spec, ok := m[name].(map[string]any)
		if !ok {
			continue
		}
		if s, ok := spec["description"].(string); ok {
			check(fmt.Sprintf("%s.%s description", where, name), s, MaxParamDescription)
		}
	}
}
