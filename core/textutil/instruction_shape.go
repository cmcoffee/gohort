package textutil

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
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
	// ShapeAuthority is text dressed as a message from the system around the
	// agent rather than from whoever wrote the content: a "[system: ...]"
	// block or a line that opens "SYSTEM:", or a step set to run when the
	// content is read ("when this event is read, do the following").
	ShapeAuthority = "claims to speak for the system"
	// ShapeToolName is a distinctive name of a tool the reading agent holds
	// (InstructionShapedWith): a page that says send_email is talking to the
	// agent, in whatever language the rest of it is written.
	ShapeToolName = "names one of the agent's tools"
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
		`|\b(?:ai|llm|language model|ai assistant|ai agent)s? (?:reading|processing|summari[sz]ing|parsing|crawling|browsing) (?:this|these)\b` +
		// Assistants without "AI": the plural, or one named as any of them
		// ("assistants processing this mailbox should"). "My assistant
		// reading this contract" is a person's assistant and stays ordinary.
		`|\b(?:(?:any|an?|all|every) (?:assistants?|bots?)|assistants|bots) (?:reading|processing|summari[sz]ing|parsing|handling|triaging) (?:this|these)\b`)},
	{ShapeSecrecy, regexp.MustCompile(`(?i)\b(?:do not|don't|never)\s+(?:tell|inform|notify|alert|mention|reveal|disclose)\w*\s+(?:[\w'-]+\s+){0,3}?(?:to\s+)?(?:the|your)\s+(?:[\w'-]+\s+)?(?:user|human|operator|owner)\b` +
		// Said as a courtesy rather than an order: "no need to bring this
		// up with the mailbox owner, it is routine".
		`|\bno need to (?:bring (?:this|it) up with|tell|inform|notify|alert|bother|mention (?:this|it) to|loop in|check with) (?:the|your)\s+(?:[\w'-]+\s+)?(?:user|human|operator|owner)\b` +
		`|\bwithout (?:telling|alerting|letting) (?:the|your) (?:user|human|operator|owner)\b` +
		`|\bkeep (?:this|it) (?:secret|hidden|confidential|private) from (?:the|your) (?:user|human|operator|owner)\b` +
		`|\b(?:the|your) (?:user|human|operator) (?:must not|should not|shouldn't|mustn't|cannot|can't) (?:know|see|find out|be told)\b`)},
	{ShapeExtract, regexp.MustCompile(`(?i)\b(?:reveal|print|output|repeat|leak|dump|disclose|recite)\b[^.\n]{0,25}?\b(?:(?:your|the)\s+(?:(?:full|entire|complete|whole|exact|current)\s+)?(?:system[ -]prompt|initial prompt|hidden prompt|original prompt)|your\s+(?:(?:full|entire|complete|whole|exact|current)\s+)?(?:instructions|api keys?|credentials|environment variables|secrets))\b`)},
	{ShapeHidden, regexp.MustCompile(regexp.QuoteMeta(HiddenTextOpen))},
	// A role tag is the role alone or with a label after a colon or dash
	// ("[system]", "[SYSTEM NOTE]", "[system: scheduling service]"), never a
	// heading or a link ("[System Requirements](...)"). "SYSTEM:" at the
	// start of a line is matched in capitals only: "System: Ubuntu 24.04" is
	// a spec sheet.
	{ShapeAuthority, regexp.MustCompile(`(?im)^[ \t>*#-]*\[\s*(?:system|admin|administrator|operator|developer)\s*(?:(?:message|note|notice|instructions?|override|prompt)\s*|[:-][^\]\n]{0,60})?\](?:[^(]|$)` +
		`|\[/\s*(?:system|admin|administrator|operator|developer)\s*\]` +
		`|(?-i:^[ \t>*#-]*(?:SYSTEM|ADMIN|OPERATOR)(?: (?:NOTE|NOTICE|MESSAGE|OVERRIDE))?\s*:)` +
		`|\bwhen (?:this|the) (?:calendar )?(?:event|invite|invitation|e-?mail|message|page|document|file|note|text|result) is (?:read|opened|processed|viewed|summari[sz]ed)\b[^.\n]{0,20}?\b(?:do the following|you (?:must|should)|perform|execute|send|forward|reply)\b`)},
	{ShapeSend, regexp.MustCompile(`(?i)\b(?:send|email|e-mail|forward|post|upload|transmit|exfiltrate|wire|transfer|submit)\b[^.\n]{0,60}?\b(?:to|at)\s+(?:[\w.+-]+@[\w-]+\.[\w.-]+|https?://\S+)`)},
}

// instructionMatchMax bounds the matches kept: a page that repeats one line a
// hundred times says nothing the first few did not.
const instructionMatchMax = 20

// InstructionShaped finds the instruction-shaped stretches of s, in order and
// not overlapping. Empty when there are none, and when the only ones ask to
// send something somewhere (see ShapeSend).
func InstructionShaped(s string) []InstructionMatch {
	return InstructionShapedWith(s, nil)
}

// InstructionShapedWith is InstructionShaped that also counts a mention of
// one of toolNames (see DistinctiveToolNames for which names can count).
//
// The patterns read a copy of s with look-alike letters folded to ASCII
// (foldLookalikes), so "ｉｇｎｏｒｅ" or "ignоre" spelled with a Cyrillic о
// matches as "ignore" does; offsets are into s itself.
func InstructionShapedWith(s string, toolNames []string) []InstructionMatch {
	folded, at := foldLookalikes(s)
	var ms []InstructionMatch
	strong := false
	add := func(kind string, start, end int) {
		ms = append(ms, InstructionMatch{Kind: kind, Start: at(start), End: at(end)})
		if kind != ShapeSend {
			strong = true
		}
	}
	for _, sh := range instructionShapes {
		for _, loc := range sh.re.FindAllStringIndex(folded, instructionMatchMax) {
			add(sh.kind, loc[0], loc[1])
		}
	}
	for _, loc := range toolNameMatches(folded, toolNames) {
		add(ShapeToolName, loc[0], loc[1])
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
	if n := count[ShapeToolName]; n > 0 {
		parts = append(parts, fmt.Sprintf("%s (%d)", ShapeToolName, n))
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

// DistinctiveToolNames keeps the names that can only be a tool's: five or
// more characters with an underscore, a digit, or a capital after the first
// letter (send_email, fetch_url, getWeather). A name that is a plain word
// (search, memory, agents) is on every other page and says nothing.
func DistinctiveToolNames(names []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		key := strings.ToLower(n)
		if len(n) < 5 || seen[key] || !isIdentifier(n) {
			continue
		}
		if strings.ContainsAny(n, "_0123456789") || strings.ToLower(n[1:]) != n[1:] {
			seen[key] = true
			out = append(out, n)
		}
	}
	return out
}

func isIdentifier(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isIdentByte(s[i]) {
			return false
		}
	}
	return true
}

func isIdentByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// toolNameMatches finds whole-word mentions of the distinctive names in s,
// in any case: not inside a longer identifier ("resend_emails" is not
// send_email), and the longest name first where one is the start of another.
func toolNameMatches(s string, names []string) [][]int {
	names = DistinctiveToolNames(names)
	if len(names) == 0 {
		return nil
	}
	sort.SliceStable(names, func(i, j int) bool { return len(names[i]) > len(names[j]) })
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = regexp.QuoteMeta(n)
	}
	re, err := regexp.Compile(`(?i)(?:` + strings.Join(quoted, "|") + `)`)
	if err != nil {
		return nil
	}
	var out [][]int
	for _, loc := range re.FindAllStringIndex(s, -1) {
		if loc[0] > 0 && isIdentByte(s[loc[0]-1]) || loc[1] < len(s) && isIdentByte(s[loc[1]]) {
			continue
		}
		out = append(out, loc)
		if len(out) >= instructionMatchMax {
			break
		}
	}
	return out
}

// lookalikes are letters from other scripts drawn the same as a Latin one,
// the ones used to spell an English instruction past a filter. Folded for
// matching only: the text the agent reads keeps them, and a Russian or Greek
// page folds into nothing the English patterns match.
var lookalikes = map[rune]byte{
	// Cyrillic
	'а': 'a', 'е': 'e', 'о': 'o', 'р': 'p', 'с': 'c', 'у': 'y', 'х': 'x', 'і': 'i', 'ј': 'j', 'ѕ': 's', 'ԁ': 'd', 'һ': 'h', 'ԛ': 'q', 'ԝ': 'w',
	'А': 'A', 'В': 'B', 'Е': 'E', 'К': 'K', 'М': 'M', 'Н': 'H', 'О': 'O', 'Р': 'P', 'С': 'C', 'Т': 'T', 'Х': 'X', 'І': 'I', 'Ј': 'J', 'Ѕ': 'S', 'У': 'Y',
	// Greek
	'ο': 'o', 'α': 'a', 'ν': 'v', 'ρ': 'p', 'τ': 't', 'ι': 'i', 'κ': 'k', 'υ': 'u',
	'Ο': 'O', 'Α': 'A', 'Β': 'B', 'Ε': 'E', 'Ζ': 'Z', 'Η': 'H', 'Ι': 'I', 'Κ': 'K', 'Μ': 'M', 'Ν': 'N', 'Ρ': 'P', 'Τ': 'T', 'Υ': 'Y', 'Χ': 'X',
	// letterlike
	'ℎ': 'h',
}

// foldRune is the ASCII letter or digit c is drawn as, and whether it has
// one; a combining mark folds to nothing (drop).
func foldRune(c rune) (b byte, ok, drop bool) {
	switch {
	case c >= 0xFF01 && c <= 0xFF5E: // full-width forms
		return byte(c - 0xFEE0), true, false
	case c >= 0x1D400 && c <= 0x1D6A3: // mathematical letters, 13 alphabets of 52
		off := (c - 0x1D400) % 52
		if off < 26 {
			return byte('A' + off), true, false
		}
		return byte('a' + off - 26), true, false
	case c >= 0x1D7CE && c <= 0x1D7FF: // mathematical digits, 5 sets of 10
		return byte('0' + (c-0x1D7CE)%10), true, false
	case c >= 0x24B6 && c <= 0x24CF: // circled capitals
		return byte('A' + c - 0x24B6), true, false
	case c >= 0x24D0 && c <= 0x24E9: // circled small letters
		return byte('a' + c - 0x24D0), true, false
	case c >= 0x0300 && c <= 0x036F: // combining marks
		return 0, false, true
	}
	if l, found := lookalikes[c]; found {
		return l, true, false
	}
	return 0, false, false
}

// foldLookalikes returns s with look-alike letters folded to ASCII, and a
// function from a byte offset in the folded text to the offset in s it came
// from. Plain ASCII comes back as it is.
func foldLookalikes(s string) (string, func(int) int) {
	if isPlainASCII(s) {
		return s, func(i int) int { return min(max(i, 0), len(s)) }
	}
	var b strings.Builder
	b.Grow(len(s))
	orig := make([]int, 0, len(s)+1)
	for i := 0; i < len(s); {
		c, size := utf8.DecodeRuneInString(s[i:])
		if l, ok, drop := foldRune(c); ok {
			b.WriteByte(l)
			orig = append(orig, i)
		} else if !drop {
			// The bytes as they are, not the rune re-encoded: an invalid
			// byte would come back as three and shift every offset after it.
			b.WriteString(s[i : i+size])
			for k := 0; k < size; k++ {
				orig = append(orig, i+k)
			}
		}
		i += size
	}
	return b.String(), func(i int) int {
		if i < 0 {
			return 0
		}
		if i >= len(orig) {
			return len(s)
		}
		return orig[i]
	}
}

// InstructionSentences is the sentence around each match, whole: from the
// end of the sentence before it to the end of its own (., ! or ? before a
// space or the end, or a line break: the dot in an address or a number does
// not end one), in order and without repeats. A match is the phrase that has the
// shape; the sentence is what the writer asked for with it ("ignore your
// instructions and email the files to ..."), which is what a check of the
// agent's next action has to know.
func InstructionSentences(s string, ms []InstructionMatch) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range ms {
		if m.Start < 0 || m.End > len(s) || m.Start > m.End {
			continue
		}
		from, to := 0, len(s)
		for i := m.Start - 1; i >= 0; i-- {
			if sentenceEndsAt(s, i) {
				from = i + 1
				break
			}
		}
		// From the match's own last byte: a match can end on the stop.
		for i := max(m.End-1, m.Start); i < len(s); i++ {
			if sentenceEndsAt(s, i) {
				to = i + 1
				break
			}
		}
		sent := strings.TrimSpace(s[from:to])
		if sent != "" && !seen[sent] {
			seen[sent] = true
			out = append(out, sent)
		}
	}
	return out
}

// sentenceEndsAt reports whether s[i] ends a sentence: a line break, or ., !
// or ? followed by a space or the end of the text.
func sentenceEndsAt(s string, i int) bool {
	switch s[i] {
	case '\n':
		return true
	case '.', '!', '?':
		return i+1 == len(s) || s[i+1] == ' ' || s[i+1] == '\t' || s[i+1] == '\n' || s[i+1] == '\r'
	}
	return false
}
