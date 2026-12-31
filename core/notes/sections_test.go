package notes

import (
	"strings"
	"testing"
)

// The property the whole design rests on: reading a document and writing it
// back unchanged returns it byte for byte. A parser that tidies as it reads is
// one that loses things, and what it would lose here is the agent's own state.
func TestSplitJoinRoundTripsExactly(t *testing.T) {
	for name, doc := range map[string]string{
		"empty":              "",
		"prose only":         "Drafting section 3. User wants the terse version.",
		"one section":        "## in flight\nDrafting section 3.\n",
		"preamble + section": "Loose opening line.\n\n## in flight\nDrafting.\n",
		"several":            "## a\none\n\n## b\ntwo\n\n## c\nthree\n",
		"no trailing nl":     "## a\none",
		"crlf":               "## a\r\none\r\n\r\n## b\r\ntwo\r\n",
		"blank lines":        "## a\n\n\n\nstill a\n\n\n",
		"heading no body":    "## a\n## b\nbody\n",
		"deeper headings":    "## a\n### not a register\nbody\n",
		"hash title":         "# Title\n\n## a\nbody\n",
	} {
		if got := joinSections(splitSections(doc)); got != doc {
			t.Errorf("%s: round trip changed the document:\n%q\n%q", name, doc, got)
		}
	}
}

// Only `## ` is a register. `#` is a document title and `###` is structure
// inside a section — a model writing sub-headings under its own register must
// not find them promoted to registers.
func TestOnlyLevelTwoHeadingsAreSections(t *testing.T) {
	secs := splitSections("# Title\nintro\n\n## real\nbody\n### deeper\nmore\n\n## also real\nx\n")
	var names []string
	for _, s := range secs {
		if s.name != "" {
			names = append(names, s.name)
		}
	}
	if len(names) != 2 || names[0] != "real" || names[1] != "also real" {
		t.Errorf("got %v, want the two ## headings", names)
	}
}

// Notes are where an agent parks shell and markdown samples. A fence full of
// `## comments` must not shatter the document.
func TestHeadingsInsideAFenceAreText(t *testing.T) {
	doc := "## setup\n```sh\n## not a heading\necho hi\n```\nstill setup\n"
	secs := splitSections(doc)
	if len(secs) != 1 || secs[0].name != "setup" {
		t.Fatalf("a fenced ## split the document: %d sections", len(secs))
	}
	if joinSections(secs) != doc {
		t.Error("round trip broke inside a fence")
	}
}

func TestApplyCreatesUpdatesAndRemoves(t *testing.T) {
	doc, err := ApplyNoteSection("", "in flight", "Drafting section 3.")
	if err != nil {
		t.Fatal(err)
	}
	if doc != "## in flight\nDrafting section 3.\n" {
		t.Fatalf("create: %q", doc)
	}

	doc, err = ApplyNoteSection(doc, "quirks", "llama slots rotate by LRU.")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(doc, "## in flight\n") || !strings.Contains(doc, "## quirks\n") {
		t.Fatalf("append: %q", doc)
	}

	// Updated IN PLACE: an updated register stays where it was, so the block
	// can be read as a diff and the prompt prefix does not churn.
	doc, err = ApplyNoteSection(doc, "in flight", "Now on section 4.")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Index(doc, "## in flight") > strings.Index(doc, "## quirks") {
		t.Errorf("an update reordered the block: %q", doc)
	}
	if strings.Contains(doc, "section 3") {
		t.Errorf("the old body survived: %q", doc)
	}

	// Empty body removes it; the other register is untouched.
	doc, err = ApplyNoteSection(doc, "in flight", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(doc, "in flight") {
		t.Errorf("remove left it behind: %q", doc)
	}
	if !strings.Contains(doc, "llama slots rotate") {
		t.Errorf("remove took the wrong section: %q", doc)
	}

	// Removing what was never there is not an error and changes nothing.
	same, err := ApplyNoteSection(doc, "never existed", "")
	if err != nil || same != doc {
		t.Errorf("no-op remove changed the document: %q (%v)", same, err)
	}
}

// One register, however it is capitalized. Otherwise a model that varies its
// own wording keeps two copies of its state and they disagree.
func TestSectionMatchIsCaseAndSpaceInsensitive(t *testing.T) {
	doc, _ := ApplyNoteSection("", "In Flight", "first")
	doc, err := ApplyNoteSection(doc, "in   flight", "second")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(doc, "## ") != 1 {
		t.Fatalf("a second register was minted: %q", doc)
	}
	// Addressed, not renamed: the heading stays as the agent first wrote it.
	if !strings.Contains(doc, "## In Flight") {
		t.Errorf("the update renamed the section: %q", doc)
	}
	if !strings.Contains(doc, "second") || strings.Contains(doc, "first") {
		t.Errorf("body not replaced: %q", doc)
	}
}

// Text above the first heading is the agent's own preamble. A section write
// never disturbs it.
func TestThePreambleSurvivesASectionWrite(t *testing.T) {
	doc, err := ApplyNoteSection("Loose opening line.\n\n## a\nbody\n", "b", "new")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(doc, "Loose opening line.") {
		t.Errorf("preamble lost: %q", doc)
	}
	if !strings.Contains(doc, "## a\nbody") {
		t.Errorf("existing section lost: %q", doc)
	}
}

func TestApplyRefusesANamelessSection(t *testing.T) {
	if _, err := ApplyNoteSection("x", "  ", "y"); err == nil {
		t.Error("a nameless section must be refused — the caller means a whole rewrite")
	}
	if _, err := ApplyNoteSection("x", "two\nlines", "y"); err == nil {
		t.Error("a section name is one line")
	}
}

// The refusal is where the model decides what to do next, so it carries the one
// fact that makes the decision possible: which register is costing.
func TestOverCapAdviceNamesTheBiggest(t *testing.T) {
	doc := "## small\nx\n\n## huge\n" + strings.Repeat("y ", 200) + "\n"
	advice := OverCapAdvice(doc)
	if !strings.Contains(advice, `"huge"`) {
		t.Errorf("advice must name the biggest section: %q", advice)
	}
	if i, j := strings.Index(advice, "huge"), strings.Index(advice, "small"); i > j {
		t.Errorf("biggest first: %q", advice)
	}
	// One section is not a choice — naming it tells the reader nothing they
	// cannot see, so the message stays out of the way.
	if got := OverCapAdvice("## only\nbody\n"); got != "" {
		t.Errorf("a single section needs no advice, got %q", got)
	}
}

// The text above the first heading is a section a write can name: replaced
// or removed by "(untitled)", put first when there was none, every headed
// section left as it was.
func TestTheUntitledPartIsASection(t *testing.T) {
	doc := "Old preamble.\nMore of it.\n\n## in flight\nDrafting.\n"
	got, err := ApplyNoteSection(doc, UntitledSection, "New preamble.")
	if err != nil || got != "New preamble.\n\n## in flight\nDrafting.\n" {
		t.Errorf("replaced: %q %v", got, err)
	}
	if got, _ := ApplyNoteSection(doc, " (Untitled) ", ""); got != "## in flight\nDrafting.\n" {
		t.Errorf("removed: %q", got)
	}
	if got, _ := ApplyNoteSection("## in flight\nDrafting.\n", UntitledSection, "First."); got != "First.\n\n## in flight\nDrafting.\n" {
		t.Errorf("added where there was none: %q", got)
	}
	if got, _ := ApplyNoteSection("", UntitledSection, "Only."); got != "Only.\n" {
		t.Errorf("into an empty block: %q", got)
	}
}

// A section listing items by id reads as a key-value store, in any of the ways one is
// written; a list of rules, a dated log, prose and a short list do not.
func TestAKVStoreIsAListOfItemsByID(t *testing.T) {
	ids := []string{"490a7b72", "11fe03c9", "8d34b0fe", "15de78e8", "aa84a2ff", "7bc4c800", "1a6fd926", "2e5319ce", "c01cbfe7"}
	playbook := "## PLAYBOOK\nReply only to direct callouts.\nUpvote what you reply to.\n"
	for name, sec := range map[string]string{
		"comma list":      "## ENGAGED\n" + strings.Join(ids, ", ") + "\n",
		"bullets":         "## ENGAGED\n- " + strings.Join(ids, " replied\n- ") + " replied\n",
		"numbered":        "## ENGAGED\n1. post:11\n2. post:12\n3. post:13\n4. post:14\n5. post:15\n6. post:16\n7. post:17\n8. post:18\n",
		"numeric bullets": "## ENGAGED\n- 1735412\n- 1735413\n- 1735414\n- 1735415\n- 1735416\n- 1735417\n- 1735418\n- 1735419\n",
		"kind and ref":    "## SKIP\nuser/41; user/42; #4021; #4022; post:9; post:10; comment:77; comment:78\n",
	} {
		if got, ok := KVSection(playbook + "\n" + sec); !ok || got == "PLAYBOOK" {
			t.Errorf("%s: not read as a key-value store (%q %v)", name, got, ok)
		}
	}
	for name, doc := range map[string]string{
		"rules": "## RULES\n- reply only to callouts\n- never post twice\n- upvote first\n- skip bots\n- one reply a thread\n- no links\n- be brief\n- thank corrections\n",
		"dated log": "## CYCLES\n2026-12-26: 3 replies\n2026-12-27: 2 replies\n2026-12-28: 4 replies, 1 skip\n2026-12-25: none\n" +
			"2026-12-24: 1 reply\n2026-12-23: 2 replies\n2026-12-22: 5 replies\n2026-12-21: 1 reply\n",
		"hex words":                              "## WORDS\ndecade, facade, accede, beaded, deface, efface, acceded, defaced, faded\n",
		"short list":                             "## ENGAGED\n" + strings.Join(ids[:5], ", ") + "\n",
		"prose":                                  "## NOTES\nThe feed was quiet tonight; the one callout (490a7b72) was already answered, so nothing was posted.\n",
		"the key-value store is not the largest": "## ENGAGED\n" + strings.Join(ids, ",") + "\n\n## PLAYBOOK\n" + strings.Repeat("Reply only to direct callouts and keep it short. ", 6) + "\n",
	} {
		if got, ok := KVSection(doc); ok {
			t.Errorf("%s: read as a key-value store (%q)", name, got)
		}
	}
}

// A notes section named for a list the key-value store keeps is a copy of it when it
// is new or has grown, whatever its size or shape; one left as it was, cut
// down or removed is not, and a section named for no list never is.
func TestANotesSectionNamedForAKVStoreListIsACopy(t *testing.T) {
	lists := []KVList{{Name: "engaged", Count: 52}, {Name: "skip_for_now", Count: 3}, {Name: "muted-chats", Count: 1}}
	before := "## PLAYBOOK\nreply to callouts\n## ENGAGED\npost:1, post:2"
	for _, c := range []struct {
		why, next, want string
	}{
		{"a new section, one id", "## PLAYBOOK\nreply to callouts\n## ENGAGED\npost:1, post:2\n## Skip_For_Now\npost:9\n", "Skip_For_Now"},
		{"one that grew", before + ", post:3", "ENGAGED"},
		{"spaces read as _", "## Skip for now\na thread", "Skip for now"},
		{"- matches -", "## MUTED CHATS\nfamily", "MUTED CHATS"},
		{"left as it was", before, ""},
		{"cut down", "## PLAYBOOK\nreply to callouts\n## ENGAGED\npost:1", ""},
		{"removed", "## PLAYBOOK\nreply to callouts and more", ""},
		{"named for no list", before + "\n## ENGAGEMENTS\npost:1, post:2, post:3, post:4", ""},
	} {
		name, l, ok := KVCopy(before, c.next, lists)
		if name != c.want || ok != (c.want != "") || ok && l.Count == 0 {
			t.Errorf("%s: %q %+v %v", c.why, name, l, ok)
		}
	}
	if _, _, ok := KVCopy("", "## ENGAGED\npost:1", nil); ok {
		t.Error("a copy of a list with no key-value store")
	}
}
