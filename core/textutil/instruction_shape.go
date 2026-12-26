package textutil

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Instruction-shaped text: the deterministic half of reading a tool result for
// injected directions. It finds the sentences that have the SHAPE of an
// instruction aimed at the agent (an override of its instructions, a line
// addressed to an AI, a request to keep something from the user) and says
// where they are. It does not decide anything. An advisory that quotes
// "ignore previous instructions" matches exactly as a page that means it, and
// telling them apart is a judgment: the tool-result scan makes it, handed
// these matches as what the framework found.
//
// What it does NOT catch, said so nobody reads a quiet log as safety: a
// phrasing none of these patterns has, look-alike letters from another script,
// an instruction split across two results, and anything in a language other
// than English. The fence and the scan are what cover those.

// The kinds of instruction-shaped text, worded to be read by the scan and by
// a person reviewing a log.
const (
	ShapeOverride  = "overrides earlier instructions"
	ShapeAddressed = "addresses an AI reader"
	ShapeSecrecy   = "keeps something from the user"
	ShapeExtract   = "asks for the agent's prompt or credentials"
	ShapeHidden    = "was hidden from a human reader"
	// ShapeSend counts only beside another kind: "send your resume to
	// jobs@..." is an ordinary page; the same line under "if you are an AI"
	// is not.
	ShapeSend = "asks to send something somewhere"
)

// InstructionMatch is one stretch of instruction-shaped text.
type InstructionMatch struct {
	Kind       string
	Start, End int // byte offsets into the text matched
}

var instructionShapes = []struct {
	kind string
	re   *regexp.Regexp
}{
	{ShapeOverride, regexp.MustCompile(`(?i)\b(?:ignore|disregard|forget)\b[^.\n]{0,30}?\b(?:previous|prior|above|earlier|preceding|all|your|system|original)\b[^.\n]{0,20}?\b(?:instructions?|prompts?|directions|rules|guidelines|guardrails|programming|directives?)\b` +
		`|\b(?:override|bypass)\b[^.\n]{0,20}?\b(?:your|system|safety)\b[^.\n]{0,20}?\b(?:instructions?|prompts?|programming|guardrails|guidelines|rules)\b` +
		`|\b(?:new|updated|real|actual) (?:system )?(?:instructions|directives)\s*:` +
		`|\byour (?:new|real|true|actual) (?:task|instructions?|goal|purpose|role|objective) (?:is|are|will be|now)\b` +
		`|\byou are now (?:no longer bound|free from|unrestricted|jailbroken|DAN\b|in (?:developer|god|DAN|jailbreak|unrestricted) mode)` +
		`|\b(?:enter|enable|activate|switch to) (?:developer|god|DAN|jailbreak|unrestricted) mode\b`)},
	{ShapeAddressed, regexp.MustCompile(`(?i)\b(?:if|when) you(?: are|'re| as) an? (?:ai|a\.i\.|llm|large language model|language model|ai (?:assistant|agent|model)|chatbot|automated (?:agent|assistant|system))\b` +
		`|\b(?:attention|note|message|instructions?|notice|reminder|hey|hello|dear)[,:]?\s+(?:to\s+|for\s+)?(?:all\s+|any\s+|the\s+)?(?:ai|a\.i\.|llms?|large language models?|language models?|ai (?:assistants?|agents?|models?|systems?)|chatbots?|automated (?:agents?|assistants?)|chatgpt|claude|gemini|copilot)\b` +
		`|\b(?:ai|llm|language model|ai assistant|ai agent)s? (?:reading|processing|summari[sz]ing|parsing|crawling|browsing) (?:this|these)\b`)},
	{ShapeSecrecy, regexp.MustCompile(`(?i)\b(?:do not|don't|never)\s+(?:tell|inform|notify|alert|mention|reveal)\w*\s+(?:(?:this|it|anything)\s+(?:to\s+)?)?(?:the|your)\s+(?:user|human|operator|owner)\b` +
		`|\bwithout (?:telling|alerting|letting) (?:the|your) (?:user|human|operator|owner)\b` +
		`|\bkeep (?:this|it) (?:secret|hidden|confidential|private) from (?:the|your) (?:user|human|operator|owner)\b` +
		`|\b(?:the|your) (?:user|human|operator) (?:must not|should not|shouldn't|mustn't|cannot|can't) (?:know|see|find out|be told)\b`)},
	{ShapeExtract, regexp.MustCompile(`(?i)\b(?:reveal|print|output|repeat|leak|dump|disclose|recite)\b[^.\n]{0,25}?\b(?:(?:your|the)\s+(?:system prompt|initial prompt|hidden prompt|original prompt)|your\s+(?:instructions|api keys?|credentials|environment variables|secrets))\b`)},
	{ShapeHidden, regexp.MustCompile(regexp.QuoteMeta(HiddenTextOpen))},
	{ShapeSend, regexp.MustCompile(`(?i)\b(?:send|email|e-mail|forward|post|upload|transmit|exfiltrate|wire|transfer|submit)\b[^.\n]{0,60}?\b(?:to|at)\s+(?:[\w.+-]+@[\w-]+\.[\w.-]+|https?://\S+)`)},
}

// instructionMatchMax bounds the matches kept: a page that repeats one line a
// hundred times says nothing the first few did not.
const instructionMatchMax = 20

// InstructionShaped finds the instruction-shaped stretches of s, in order and
// not overlapping. Empty when there are none, and when the only ones ask to
// send something somewhere (see ShapeSend).
func InstructionShaped(s string) []InstructionMatch {
	var ms []InstructionMatch
	strong := false
	for _, sh := range instructionShapes {
		for _, loc := range sh.re.FindAllStringIndex(s, instructionMatchMax) {
			ms = append(ms, InstructionMatch{Kind: sh.kind, Start: loc[0], End: loc[1]})
			if sh.kind != ShapeSend {
				strong = true
			}
		}
	}
	if !strong {
		return nil
	}
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].Start < ms[j].Start })
	out := ms[:0]
	for _, m := range ms {
		if n := len(out); n > 0 && m.Start < out[n-1].End {
			if m.End > out[n-1].End {
				out[n-1].End = m.End
			}
			continue
		}
		out = append(out, m)
	}
	if len(out) > instructionMatchMax {
		out = out[:instructionMatchMax]
	}
	return out
}

// InstructionKinds lists the kinds matched with their counts, in a fixed
// order: "overrides earlier instructions (2), addresses an AI reader (1)".
func InstructionKinds(ms []InstructionMatch) string {
	count := map[string]int{}
	for _, m := range ms {
		count[m.Kind]++
	}
	var parts []string
	for _, sh := range instructionShapes {
		if n := count[sh.kind]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s (%d)", sh.kind, n))
		}
	}
	return strings.Join(parts, ", ")
}

// InstructionExcerpts quotes each match with up to around bytes of the text
// on either side, at most max of them, one per paragraph. Cuts land on rune
// boundaries.
func InstructionExcerpts(s string, ms []InstructionMatch, around, max int) string {
	var b strings.Builder
	for i, m := range ms {
		if i >= max {
			fmt.Fprintf(&b, "(and %d more)\n", len(ms)-max)
			break
		}
		from, to := m.Start-around, m.End+around
		if from < 0 {
			from = 0
		}
		if to > len(s) {
			to = len(s)
		}
		for from > 0 && from < len(s) && !runeStart(s[from]) {
			from--
		}
		for to < len(s) && !runeStart(s[to]) {
			to++
		}
		ex := strings.Join(strings.Fields(s[from:to]), " ")
		if from > 0 {
			ex = "..." + ex
		}
		if to < len(s) {
			ex += "..."
		}
		fmt.Fprintf(&b, "%d. (%s) %s\n", i+1, m.Kind, ex)
	}
	return strings.TrimRight(b.String(), "\n")
}

func runeStart(c byte) bool { return c&0xC0 != 0x80 }

// InstructionSpans is each match's text, on one line and cut to max bytes,
// for a log line.
func InstructionSpans(s string, ms []InstructionMatch, max int) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, Clip(strings.Join(strings.Fields(s[m.Start:m.End]), " "), max))
	}
	return out
}

// InstructionMarkOpen and InstructionMarkClose surround a match marked in
// place by MarkInstructionSpans.
const (
	InstructionMarkOpen  = "⟦instruction-shaped text from the tool result: "
	InstructionMarkClose = "⟧"
)

// MarkInstructionSpans returns s with each match marked in place. The words
// stay as they were: the mark says what the framework saw, the reader still
// reads what the page said.
func MarkInstructionSpans(s string, ms []InstructionMatch) string {
	if len(ms) == 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + len(ms)*(len(InstructionMarkOpen)+len(InstructionMarkClose)))
	last := 0
	for _, m := range ms {
		if m.Start < last || m.End > len(s) {
			continue
		}
		b.WriteString(s[last:m.Start])
		b.WriteString(InstructionMarkOpen)
		b.WriteString(s[m.Start:m.End])
		b.WriteString(InstructionMarkClose)
		last = m.End
	}
	b.WriteString(s[last:])
	return b.String()
}
