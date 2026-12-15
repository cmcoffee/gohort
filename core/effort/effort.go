// Package effort is gohort's reasoning-effort scale and the one rule that
// turns a level into the word a model takes.
//
// Gohort's levels are off, low, medium, high, xhigh and max. Models take
// different subsets (one stops at high, one has no medium, one tops out at
// xhigh), and which ones is learned per model from what it refuses rather than
// written down per model: a client keeps the words a model was seen to take
// and asks Word for the one to send. Until a model is known to refuse
// something, it is sent the level as named.
//
// A leaf: no gohort imports, so core and every app can share it.
package effort

import "strings"

// The levels, lowest first. Off is no reasoning at all.
const (
	Off    = "off"
	Low    = "low"
	Medium = "medium"
	High   = "high"
	XHigh  = "xhigh"
	Max    = "max"
)

// Levels lists gohort's levels, lowest first.
func Levels() []string { return []string{Off, Low, Medium, High, XHigh, Max} }

// rungs places every word a provider uses for a reasoning level on one
// ladder, so a level and a model's own words can be compared. "minimal" sits
// just above off: some providers' lowest thinking level. "none" is off.
var rungs = map[string]int{
	"none": 0, Off: 0, "minimal": 1, Low: 2, Medium: 3, High: 4, XHigh: 5, Max: 6,
}

// Rank orders gohort's levels, 1 (off) to 6 (max); 0 is not a level.
func Rank(level string) int {
	if r, ok := rungs[level]; ok && level != "none" && level != "minimal" {
		return r + 1
	}
	return 0
}

// Norm trims and lowercases a level, "" for anything that is not one, so a
// stray stored value reads as "not set" rather than reaching a provider.
func Norm(level string) string {
	l := strings.ToLower(strings.TrimSpace(level))
	if Rank(l) == 0 {
		return ""
	}
	return l
}

// Thinks reports whether a level asks for reasoning: any level but off.
func Thinks(level string) bool {
	l := Norm(level)
	return l != "" && l != Off
}

// Word is the word to send a model for level, given the words it takes
// (nil: not known, so the level itself) and the most effort the call may use
// (ceiling, a level; "" for none). The level's own word when the model takes
// it; else the nearest above it, as far as the ceiling allows, since a model
// without the level was asked for at least that much; else the nearest below.
// Never a word that turns reasoning off for a level that asked for it. False
// when the model takes nothing that fits, which leaves the model its default.
func Word(takes []string, level, ceiling string) (string, bool) {
	level = Norm(level)
	if level == "" {
		return "", false
	}
	if takes == nil {
		return level, true
	}
	has := map[string]bool{}
	for _, t := range takes {
		has[strings.ToLower(strings.TrimSpace(t))] = true
	}
	if has[level] {
		return level, true
	}
	if level == Off {
		if has["none"] {
			return "none", true
		}
		return "", false
	}
	at, top := rungs[level], rungs[Max]
	if c := Norm(ceiling); c != "" {
		top = rungs[c]
	}
	byRung := map[int][]string{}
	for w := range has {
		if r, ok := rungs[w]; ok {
			byRung[r] = append(byRung[r], w)
		}
	}
	pick := func(r int) (string, bool) {
		if ws := byRung[r]; len(ws) > 0 {
			return ws[0], true
		}
		return "", false
	}
	for r := at + 1; r <= top; r++ {
		if w, ok := pick(r); ok {
			return w, true
		}
	}
	for r := at - 1; r >= 1; r-- {
		if w, ok := pick(r); ok {
			return w, true
		}
	}
	return "", false
}
