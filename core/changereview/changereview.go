// Package changereview is the part of a change review every kind of change
// shares: the record kept of a review, the structural check's facts, the
// line diff, and the rule that decides whether a change goes ahead without an
// administrator.
//
// A change to something an administrator approved (an app's scripts that
// run with lent keys, a tool in the deployment's catalog) normally waits for
// them again. Most such changes are a fix or a tidy-up, and asking about
// every one teaches an administrator to approve without reading. So a change
// is reviewed first, in two parts:
//
//   - A structural check, written by the kind that owns the change, compares
//     the approved version with the one asked for. It lists what changed and
//     calls the change low-risk only when nothing in it widens what the
//     approved thing can do (Check).
//   - A reviewer, a model, reads the change and answers Fine or Look. It can
//     only send a low-risk change to an administrator. It can never let a
//     high-risk one through, so text in a change written to sway it can only
//     cause more review (Review.Keeps).
//
// Nothing here imports core: the record is stored by packages that keep core
// out (core/appadmin), and the reviewer is reached through a Judge the caller
// supplies.
package changereview

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// The reviewer's answers.
const (
	Fine = "fine"
	Look = "look"
)

// LowLinesKey is the Site Settings knob for how many lines a low-risk change
// may add or remove: one limit for every kind of change.
const LowLinesKey = "tune_lend_review_low_lines"

// Review is what a change review found: the structural check's facts, which
// decide whether the change is low-risk, and the reviewer's answer.
type Review struct {
	For   string   `json:"for"`             // the version reviewed, by its fingerprint
	Low   bool     `json:"low"`             // the structural check found nothing that widens what it can do
	Facts []string `json:"facts,omitempty"` // what the structural check found
	// Answer is the reviewer's: Fine, Look, or "" when it did not run.
	Answer string `json:"answer,omitempty"`
	// Notes are the reviewer's reasons, or why it did not run.
	Notes string `json:"notes,omitempty"`
	// Outcome is what came of it: the change went ahead ("relent" for an
	// app's lent keys, "approved" for a tool), or "asked" (an administrator
	// was asked).
	Outcome string `json:"outcome,omitempty"`
	At      string `json:"at,omitempty"`
}

// Keeps reports whether the change goes ahead without an administrator:
// only where one switched that on (auto), only for a change the structural
// check found low-risk, and only when the reviewer read it and found it fine.
func (rv Review) Keeps(auto bool) bool {
	return auto && rv.Low && rv.Answer == Fine
}

// Text is the review in words: how risky the check found the change, what it
// found, and what the reviewer said. scope says what a widening change
// widens ("what the keys do").
func (rv Review) Text(scope string) string {
	var b strings.Builder
	if rv.Low {
		b.WriteString("Low-risk: nothing in it widens " + scope + ".")
	} else {
		b.WriteString("Needs a look: something in it widens " + scope + ", or it could not be compared.")
	}
	if len(rv.Facts) > 0 {
		b.WriteString(" It " + strings.Join(rv.Facts, "; it ") + ".")
	}
	switch rv.Answer {
	case Fine:
		b.WriteString(" Review: fine. ")
	case Look:
		b.WriteString(" Review: look. ")
	default:
		b.WriteString(" Review: none. ")
	}
	b.WriteString(rv.Notes)
	return strings.TrimSpace(b.String())
}

// Check is a structural check as it runs: the facts it found, each phrased to
// follow "It " ("now names the credential x"), and whether any of them widens
// what the changed thing can do.
type Check struct {
	Facts []string
	high  bool
}

// Add records a fact; widens says it makes the change not low-risk.
func (c *Check) Add(widens bool, f string, args ...any) {
	c.Facts = append(c.Facts, fmt.Sprintf(f, args...))
	c.high = c.high || widens
}

// Low reports whether no fact widens what the changed thing can do.
func (c Check) Low() bool { return !c.high }

// Lines records how many lines of code or text the change adds or removes
// against the low-risk limit.
func (c *Check) Lines(n, limit int, what string) {
	if n > limit {
		c.Add(true, "changes %d lines of %s, more than the %d a low-risk change may", n, what, limit)
	} else if n > 0 {
		c.Add(false, "changes %d lines of %s", n, what)
	}
}

// addressRE finds an address written out in code or text.
var addressRE = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://([a-z0-9.-]+)`)

// Addresses is every host written out in texts, lower-cased.
func Addresses(texts ...string) map[string]bool {
	out := map[string]bool{}
	for _, t := range texts {
		for _, m := range addressRE.FindAllStringSubmatch(t, -1) {
			out[strings.ToLower(m[1])] = true
		}
	}
	return out
}

// Added is what after has that before does not, in order.
func Added(before, after map[string]bool) []string {
	var out []string
	for k := range after {
		if k != "" && !before[k] {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// Set is items as a set, each trimmed, blanks left out.
func Set(items []string) map[string]bool {
	out := map[string]bool{}
	for _, s := range items {
		if s = strings.TrimSpace(s); s != "" {
			out[s] = true
		}
	}
	return out
}

// LineDiff is a line diff of two texts, the lines only the first has ("- ")
// and those only the second has ("+ "), by longest common subsequence, and
// how many lines it lists. Past the size an LCS table is worth, it lists both
// sides whole.
func LineDiff(a, b string) (string, int) {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	if a == "" {
		al = nil
	}
	if b == "" {
		bl = nil
	}
	var out []string
	if len(al)*len(bl) > 400000 {
		for _, l := range al {
			out = append(out, "- "+l)
		}
		for _, l := range bl {
			out = append(out, "+ "+l)
		}
		return strings.Join(out, "\n"), len(out)
	}
	lcs := make([][]int, len(al)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(bl)+1)
	}
	for i := len(al) - 1; i >= 0; i-- {
		for j := len(bl) - 1; j >= 0; j-- {
			switch {
			case al[i] == bl[j]:
				lcs[i][j] = lcs[i+1][j+1] + 1
			case lcs[i+1][j] >= lcs[i][j+1]:
				lcs[i][j] = lcs[i+1][j]
			default:
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	i, j := 0, 0
	for i < len(al) || j < len(bl) {
		switch {
		case i < len(al) && j < len(bl) && al[i] == bl[j]:
			i, j = i+1, j+1
		case i < len(al) && (j == len(bl) || lcs[i+1][j] >= lcs[i][j+1]):
			out = append(out, "- "+al[i])
			i++
		default:
			out = append(out, "+ "+bl[j])
			j++
		}
	}
	return strings.Join(out, "\n"), len(out)
}

// WeighKeys are the notes every reviewer writes before its reason, in the
// order they are reported: what the change newly reaches, where data now
// goes, and anything hidden or written to the reviewer.
var WeighKeys = []string{"calls", "data", "hidden"}

// Judgement is a reviewer's reply: its answer ("" when none of the
// reviewer's answers could be read), its notes by WeighKeys, and its reason.
type Judgement struct {
	Answer string
	Notes  map[string]string
	Reason string
}

// Judge asks a reviewer about a change, described by state.
type Judge func(ctx context.Context, state string) (Judgement, error)

// Ask puts the check's facts and the change (diff) to the reviewer, and is
// its answer and notes, or no answer and why it did not run. A change past
// maxDiff bytes is not reviewed: tooLarge says where an administrator reads
// it instead.
func (c Check) Ask(ctx context.Context, judge Judge, diff string, maxDiff int, tooLarge string) (answer, notes string) {
	switch {
	case judge == nil:
		return "", "No model is set up to review it."
	case diff == "":
		return "", "Nothing changed in a way the reviewer can read."
	case len(diff) > maxDiff:
		return "", "The change is too large to review here: " + tooLarge
	}
	var state strings.Builder
	state.WriteString("What the structural check found:\n")
	for _, f := range c.Facts {
		state.WriteString("- " + f + "\n")
	}
	state.WriteString("\nThe change:\n\n" + diff)
	r, err := judge(ctx, state.String())
	if err != nil {
		return "", "The review did not run: " + err.Error()
	}
	var parts []string
	for _, k := range WeighKeys {
		if v := strings.TrimSpace(r.Notes[k]); v != "" {
			parts = append(parts, k+": "+v)
		}
	}
	if why := strings.TrimSpace(r.Reason); why != "" {
		parts = append(parts, why)
	}
	notes = strings.Join(parts, ". ")
	if r.Answer != Fine && r.Answer != Look {
		return "", strings.TrimSpace("The review gave no answer. " + notes)
	}
	return r.Answer, notes
}
