package extensions

import "testing"

// A skill's collections show by name on its card. One the person cannot
// open (a shared skill's reference to somebody else's) is counted, never
// shown as its id.
func TestACardNamesASkillsCollections(t *testing.T) {
	names := map[string]string{"c1": "Manuals", "c2": "Notes"}
	if got := collectionNames(names, []string{"c2", "c1"}); got != "Notes, Manuals" {
		t.Errorf("got %q", got)
	}
	if got := collectionNames(names, []string{"c1", "zz9", "zz8"}); got != "Manuals, 2 you cannot open" {
		t.Errorf("got %q", got)
	}
	if got := collectionNames(names, nil); got != "" {
		t.Errorf("none should be blank for the card's Empty text, got %q", got)
	}
}
