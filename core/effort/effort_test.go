package effort

import "testing"

func TestTheLevelsAreOrdered(t *testing.T) {
	prev := 0
	for _, l := range Levels() {
		if r := Rank(l); r <= prev {
			t.Errorf("%s ranks %d after %d", l, r, prev)
		} else {
			prev = r
		}
	}
	for _, not := range []string{"", "none", "minimal", "extreme"} {
		if Rank(not) != 0 || Norm(not) != "" {
			t.Errorf("%q is not a gohort level", not)
		}
	}
	if Norm(" XHigh ") != XHigh || Thinks(Off) || !Thinks(Max) || Thinks("loud") {
		t.Error("Norm or Thinks read a level wrong")
	}
}

// The word sent: the level's own, else the nearest above within the ceiling,
// else the nearest below; never off for a level that thinks.
func TestTheWordSentIsTheNearestTheModelTakes(t *testing.T) {
	qwen4 := []string{"xhigh", "high", "low", "off"}
	qwen38 := []string{"low", "medium", "xhigh"}
	stopsAtHigh := []string{"low", "medium", "high"}
	noXHigh := []string{"low", "medium", "high", "max"}
	for _, c := range []struct {
		takes          []string
		level, ceiling string
		want           string
		ok             bool
	}{
		{nil, Max, "", Max, true},
		{nil, "nonsense", "", "", false},
		{qwen4, Medium, "", High, true},
		{qwen4, Medium, Medium, Low, true},
		{qwen4, High, "", High, true},
		{qwen4, Max, "", XHigh, true},
		{qwen4, Off, "", Off, true},
		{qwen38, High, "", XHigh, true},
		{qwen38, High, High, Medium, true},
		{qwen38, Max, "", XHigh, true},
		{qwen38, Off, "", "", false},
		{stopsAtHigh, Max, "", High, true},
		{stopsAtHigh, XHigh, "", High, true},
		{noXHigh, XHigh, "", Max, true},
		{noXHigh, XHigh, XHigh, High, true},
		{[]string{"off", "none"}, Low, "", "", false},
		{[]string{"minimal", "high"}, Low, Medium, "minimal", true},
		{[]string{"none", "low"}, Off, "", "none", true},
	} {
		got, ok := Word(c.takes, c.level, c.ceiling)
		if got != c.want || ok != c.ok {
			t.Errorf("takes %v, %s under %q: got %q %v, want %q %v", c.takes, c.level, c.ceiling, got, ok, c.want, c.ok)
		}
	}
}
