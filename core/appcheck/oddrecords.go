package appcheck

import (
	"sort"
)

// OddRecord is a malformed record a check adds to an app's own, to see
// whether one bad entry takes a data source down: What says how it is odd,
// for the report.
type OddRecord struct {
	What   string
	Record map[string]any
}

// OddRecords builds the malformed records a data source must survive, from
// the app's record fields and the records it has (real or sample), which
// say what type each field holds: one with every field blank, one with
// every field the wrong type (text where a number goes, a number where
// text goes), and one with nothing but its key. Each carries its own key,
// so a script that indexes records by key still sees three distinct ones.
//
// A data source that worked for months failed its page when one record
// arrived with a value it did not expect, and nothing had ever run it on one.
func OddRecords(fields []string, recs []map[string]any, key string) []OddRecord {
	if key == "" {
		key = "id"
	}
	seen := map[string]bool{key: true}
	names := []string{}
	add := func(f string) {
		if f != "" && !seen[f] {
			seen[f] = true
			names = append(names, f)
		}
	}
	for _, f := range fields {
		add(f)
	}
	for _, r := range recs {
		for f := range r {
			add(f)
		}
	}
	sort.Strings(names)

	// What each field holds in the records there are: the first value that
	// is not empty says.
	held := map[string]any{}
	for _, f := range names {
		for _, r := range recs {
			if v, ok := r[f]; ok && v != nil && v != "" {
				held[f] = v
				break
			}
		}
	}

	blank := map[string]any{key: "odd-blank"}
	wrong := map[string]any{key: "odd-wrong-type"}
	for _, f := range names {
		blank[f] = ""
		// Text where it held text is a number; anything else (a number, a
		// bool, a list, an object, or nothing to say) is text, the commoner
		// break.
		if _, isText := held[f].(string); isText {
			wrong[f] = 0
		} else {
			wrong[f] = "n/a"
		}
	}
	return []OddRecord{
		{What: "every field blank", Record: blank},
		{What: "every field the wrong type (text where a number goes, a number where text goes)", Record: wrong},
		{What: "only its key, every other field missing", Record: map[string]any{key: "odd-key-only"}},
	}
}
