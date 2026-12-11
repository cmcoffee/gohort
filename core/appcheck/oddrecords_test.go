package appcheck

import "testing"

// The malformed records come from the app's own fields and what its records
// hold: every field blank, every field the other type, only the key. Each
// keeps a key of its own.
func TestOddRecordsAreBuiltFromTheAppsFields(t *testing.T) {
	recs := []map[string]any{{"id": "1", "name": "", "score": 3.5}, {"id": "2", "name": "Ann", "score": 4}}
	odds := OddRecords([]string{"note"}, recs, "id")
	if len(odds) != 3 {
		t.Fatalf("odd records: %d", len(odds))
	}
	blank, wrong, keyOnly := odds[0].Record, odds[1].Record, odds[2].Record
	if blank["id"] != "odd-blank" || blank["name"] != "" || blank["score"] != "" || blank["note"] != "" {
		t.Errorf("blank: %v", blank)
	}
	// name held text (the second record says so; the first was empty), score
	// a number, note nothing at all.
	if wrong["id"] != "odd-wrong-type" || wrong["name"] != 0 || wrong["score"] != "n/a" || wrong["note"] != "n/a" {
		t.Errorf("wrong type: %v", wrong)
	}
	if len(keyOnly) != 1 || keyOnly["id"] != "odd-key-only" {
		t.Errorf("key only: %v", keyOnly)
	}
	if k := OddRecords(nil, nil, "")[2].Record; k["id"] != "odd-key-only" {
		t.Errorf("no key named: %v", k)
	}
}
