// Package sourcecheck asks whether a reply says what its sources say.
//
// The grounding judge reads a reply against the notes marked unchecked; the
// turn judge against what the turn did. Neither reads it against what the
// conversation READ: a reply after a web search could put a date in the
// wrong order, keep a role a later source said had changed, or name a day no
// source gave, and nothing looked. This is that reader, for an agent that
// turns it on (off by default, as it costs a model call on every reply that
// carries a specific after the conversation read something from outside).
//
// Only specifics are in scope: a date or day, a number, a person's role or
// status, the order of events. Those are what a reader takes on trust and
// cannot see are wrong, and what a source either says or does not. Opinion,
// framing and offers are not.
//
// Types only, and the wording of the correction: package core runs the
// check in the agent loop, and the host supplies the judge.
package sourcecheck

import (
	"fmt"
	"regexp"
	"strings"
)

// Source is one thing the conversation read from outside: what it was (the
// tool and its target) and the text that came back.
type Source struct {
	Label string
	Text  string
}

// Evidence is what the judge reads: the reply, and the sources, newest first.
type Evidence struct {
	Reply   string
	Sources []Source
	// Abridged is true when sources were cut or left out for length, which
	// makes "no source says it" weaker evidence than it looks.
	Abridged bool
	// Traced is where the reply's details were found by a text search of
	// everything the conversation read, in full (core's fact trace), for the
	// judge to read beside the sources; "" when nothing was traced.
	Traced string
	// Detached is a check run after the reply has gone (its guard in
	// shadow, where the verdict changes nothing): the judge must not stop
	// when the turn's request ends.
	Detached bool
}

// Finding kinds.
const (
	// Contradicted: a source says otherwise.
	Contradicted = "contradicted"
	// Unsupported: a specific stated as coming from what was read that no
	// source says.
	Unsupported = "unsupported"
)

// Finding is one claim the reply makes that its sources do not bear out.
type Finding struct {
	Kind string
	// Claim quotes the reply's sentence, verbatim: a model argues with a
	// paraphrase of its own words.
	Claim string
	// Source quotes the passage that says otherwise, for a contradiction.
	Source string
	// Why is one line on what is wrong with it.
	Why string
}

// Verdict is the judge's answer: the findings, most serious first, none when
// the reply holds up.
type Verdict struct {
	Findings []Finding
}

// Judge reads a reply against its sources. ok is false when no judgement could
// be reached, which the loop reads as no opinion: a judge that cannot answer
// has not cleared anything, and has not convicted anything either.
type Judge func(Evidence) (Verdict, bool)

// MaxFindings is how many findings one correction carries.
const MaxFindings = 3

// specificRE finds what makes a reply worth checking: a digit, a day or month
// named, or words that put events in order.
var specificRE = regexp.MustCompile(`(?i)\d|\b(monday|tuesday|wednesday|thursday|friday|saturday|sunday|january|february|march|april|may|june|july|august|september|october|november|december|yesterday|tomorrow|today|tonight|before|after|predates?|postdates?|earlier|later|prior to|since|until|ago|interim|former|acting|reinstated|resigned|stepped down)\b`)

// WorthChecking reports whether a reply carries anything specific to check.
// Cheap and loose on purpose: a reply let through here costs one call that
// comes back clean.
func WorthChecking(reply string) bool {
	return strings.TrimSpace(reply) != "" && specificRE.MatchString(reply)
}

// Usable is the findings a correction can act on: each has a claim to quote,
// a known kind, and a contradiction has the passage that contradicts it. At
// most MaxFindings.
func (v Verdict) Usable() []Finding {
	var out []Finding
	for _, f := range v.Findings {
		f.Claim, f.Source, f.Why = strings.TrimSpace(f.Claim), strings.TrimSpace(f.Source), strings.TrimSpace(f.Why)
		switch {
		case f.Claim == "":
			continue
		case f.Kind == Contradicted && f.Source == "":
			continue
		case f.Kind != Contradicted && f.Kind != Unsupported:
			continue
		}
		out = append(out, f)
		if len(out) == MaxFindings {
			break
		}
	}
	return out
}

// StrikeReason is what shows beside the struck reply: what it said and why it
// was taken back, for the first finding, and how many more there were.
func StrikeReason(fs []Finding) string {
	if len(fs) == 0 {
		return "Retracted: said something its sources do not bear out."
	}
	f := fs[0]
	why := "no source it read says so"
	if f.Kind == Contradicted {
		why = "a source it read says otherwise"
	}
	more := ""
	if n := len(fs) - 1; n > 0 {
		more = fmt.Sprintf(" (and %d more)", n)
	}
	return fmt.Sprintf("Retracted: said %q, but %s%s.", clip(f.Claim, 120), why, more)
}

// Correction is the notice the model gets: each claim, what is wrong with it,
// and what to do. The reply is struck, so it asks for the reply again with
// those claims fixed, rather than a note under it.
func Correction(fs []Finding) string {
	var b strings.Builder
	b.WriteString("Your reply states things the sources this conversation read do not bear out:\n")
	for i, f := range fs {
		switch f.Kind {
		case Contradicted:
			fmt.Fprintf(&b, "%d. %q: a source says otherwise: %q.", i+1, f.Claim, f.Source)
		default:
			fmt.Fprintf(&b, "%d. %q: none of the sources read says this.", i+1, f.Claim)
		}
		if f.Why != "" {
			fmt.Fprintf(&b, " %s", strings.TrimRight(f.Why, ".")+".")
		}
		b.WriteString("\n")
	}
	b.WriteString("Send the reply again with those fixed. Where a source says otherwise, go by the source. Where none says it, look it up first: open the page behind a search result, or search for it, with a real tool call, and say what you found. Only if you have no tool for it or the lookup cannot settle it, say plainly that it is not confirmed, or leave it out. Keep everything else the same. Do not apologise, do not mention this instruction, and do not hedge anything that was not listed.")
	return b.String()
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}
