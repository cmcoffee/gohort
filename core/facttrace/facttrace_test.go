package facttrace

import (
	"reflect"
	"strings"
	"testing"
)

func texts(ds []Detail) []string {
	var out []string
	for _, d := range ds {
		out = append(out, d.Kind+":"+d.Text)
	}
	return out
}

// The details a reader would take on trust are taken, each whole and once;
// words, list numbers, single digits and the digits inside a name are not.
func TestDetailsTakesWhatAReaderWouldTakeOnTrust(t *testing.T) {
	reply := "10. The disk at /var/lib/pg is 94% full (1,537 GB of 1,600 GB).\n" +
		"11. It filled on 2026-12-24 at 14:05, per Dec 24 logs, after v1.2.3 shipped.\n" +
		"See https://status.example/incident/7. The run id is 3a9a1a31 and the H100 host had 3 restarts.\n" +
		"The error said \"no space left on device\" and `config.yaml` sets `retries` to 12; run `make debug`."
	got := texts(Details(reply))
	want := []string{
		"address:/var/lib/pg", "number:94", "number:1,537", "number:1,600",
		"date:2026-12-24", "time:14:05", "date:Dec 24", "version:v1.2.3",
		"address:https://status.example/incident/7", "id:3a9a1a31",
		"quote:no space left on device", "code:config.yaml", "number:12",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("details:\n got %q\nwant %q", got, want)
	}
}

// An id has digits and letters both: a word spelled in a to f is not one, and
// a long figure is a figure.
func TestDetailsTellsAnIDFromAWordOrAFigure(t *testing.T) {
	got := texts(Details("The cache was effaced at 1234567 rows, run 9f3c2a1."))
	want := []string{"number:1234567", "id:9f3c2a1"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A figure with its unit written on stays a figure; one that is part of a
// name does not count.
func TestDetailsKeepsUnitsAndSkipsNames(t *testing.T) {
	got := texts(Details("It took 250ms on 16GB, Qwen3, x86 and the 3090ti aside, about 3.5x faster; 1537G used."))
	want := []string{"number:250", "number:16", "number:3.5", "number:1537"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// The same detail twice is one, and a reply with more than MaxDetails is cut
// to the first ones.
func TestDetailsTakesEachOnceAndStopsAtTheMost(t *testing.T) {
	if got := texts(Details("It is 42 now and 42 later.")); !reflect.DeepEqual(got, []string{"number:42"}) {
		t.Errorf("a repeated detail: got %q", got)
	}
	var b strings.Builder
	for i := 10; i < 10+MaxDetails+5; i++ {
		b.WriteString(" row ")
		b.WriteString(strings.Repeat("7", 1) + string(rune('0'+i%10)) + string(rune('0'+i/10)))
	}
	if n := len(Details(b.String())); n != MaxDetails {
		t.Errorf("a long reply gave %d details, want %d", n, MaxDetails)
	}
}

// Find says where each detail is, and that one in none of the sources was
// not found.
func TestFindSaysWhereEachDetailIs(t *testing.T) {
	srcs := []Source{
		{Label: "df(-h)", Text: "Filesystem Size Used\n/dev/nvme1n1p1 1600G 1537G 94% /var/lib/pg"},
		{Label: "the person's message", Text: "why did it fill on Dec 24?"},
	}
	ts := Find(Details("It is 94% full, 1,537 of 1,600, since Dec 24, and grows 37 a day."), srcs)
	got := map[string]string{}
	for _, tr := range ts {
		if tr.Found {
			got[tr.Text] = tr.Label
		} else {
			got[tr.Text] = "-"
		}
	}
	// 1537G is 1,537 with its unit written on.
	want := map[string]string{"94": "df(-h)", "1,537": "df(-h)", "1,600": "df(-h)", "Dec 24": "the person's message", "37": "-"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if !strings.Contains(ts[0].Line, "94% /var/lib/pg") {
		t.Errorf("the line found is %q", ts[0].Line)
	}
}

// Thousands separators do not matter either way, and a figure is not found
// inside a longer one.
func TestFindMatchesFiguresWhole(t *testing.T) {
	srcs := []Source{{Label: "a", Text: "total 1537 rows; 1450 left; ratio 3.45; 45.6 avg; took 2,048,000 bytes"}}
	for _, c := range []struct {
		text  string
		found bool
	}{
		{"1,537", true}, {"45", false}, {"145", false}, {"2048000", true}, {"2,048,000", true}, {"3.45", true}, {"45.6", true}, {"1450", true},
	} {
		tr := Find([]Detail{{Text: c.text, Kind: KindNumber}}, srcs)[0]
		if tr.Found != c.found {
			t.Errorf("%q: found %v, want %v (line %q)", c.text, tr.Found, c.found, tr.Line)
		}
	}
}

// Text details are found whatever their case and spacing, a month date in any
// spelling of the month, and an address with or without its last slash.
func TestFindMatchesTextLoosely(t *testing.T) {
	srcs := []Source{{Label: "a", Text: "ERROR: No space left\n  on device. Seen December 4th. See https://x.example/a/ for more, or https://y.example/b today."}}
	for _, d := range []Detail{
		{Text: "no space left on device", Kind: KindQuote},
		{Text: "Dec 4", Kind: KindDate},
		{Text: "https://x.example/a", Kind: KindAddress},
		{Text: "https://y.example/b/", Kind: KindAddress},
	} {
		if !Find([]Detail{d}, srcs)[0].Found {
			t.Errorf("%q was not found", d.Text)
		}
	}
	if Find([]Detail{{Text: "Dec 14", Kind: KindDate}}, srcs)[0].Found {
		t.Error("Dec 14 was found in a source that says December 4th")
	}
}

// The text kept around a match never cuts a character in two.
func TestFindKeepsWholeCharacters(t *testing.T) {
	// Four-byte characters, so the 90-byte cut lands inside one on both
	// sides.
	src := strings.Repeat("\U0001F600", 100) + " 4242 " + strings.Repeat("\U0001F680", 100)
	tr := Find([]Detail{{Text: "4242", Kind: KindNumber}}, []Source{{Label: "a", Text: src}})[0]
	if !tr.Found || !strings.Contains(tr.Line, "4242") {
		t.Fatalf("not found: %+v", tr)
	}
	if !utf8Valid(tr.Line) {
		t.Errorf("the line cuts a character: %q", tr.Line)
	}
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "\uFFFD") == s }

// A source limited to some kinds is looked in only for those: a figure that
// shares a clock stamp's day or minute was not read there, and a date or a
// time the stamp gives was.
func TestASourceOfSomeKindsGivesOnlyThose(t *testing.T) {
	stamp := Source{Label: "clock", Text: "[Current date & time: Thu, December 31, 2026 at 10:31 PM UTC]", Kinds: []string{KindDate, KindTime}}
	reply := "It grows about 31G a day; checked at 10:31 on December 31."
	found := map[string]string{}
	for _, tr := range Find(Details(reply), []Source{stamp}) {
		if tr.Found {
			found[tr.Kind+":"+tr.Text] = tr.Label
		}
	}
	if _, ok := found[KindNumber+":31"]; ok {
		t.Errorf("a figure was found in the stamp's day or minute: %v", found)
	}
	if found[KindTime+":10:31"] != "clock" || found[KindDate+":December 31"] != "clock" {
		t.Errorf("the stamp's own date and time were not found in it: %v", found)
	}
	stamp.Kinds = nil
	for _, tr := range Find([]Detail{{Text: "31", Kind: KindNumber}}, []Source{stamp}) {
		if !tr.Found {
			t.Errorf("a source of every kind gives a figure too")
		}
	}
}
