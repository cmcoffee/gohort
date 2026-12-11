// Check-yourself questions in a guide: a fenced ```quiz block in any section,
// so a guide can teach (the Training course template) without becoming a
// second kind of document. One question per block:
//
//	```quiz
//	Which port does the admin console listen on?
//	- [ ] 8080
//	- [x] 8443
//	- [ ] 9000
//	> 8443 is the TLS port; 8080 only redirects to it.
//	```
//
// The first lines are the question, each "- [ ]" an option with exactly one
// "- [x]" the right one, and "> " lines the explanation shown once the reader
// answers. Nothing is recorded: these are for the reader to check themselves.
//
// Where a guide goes decides how a check shows:
//   - the viewer and the exported HTML (and the PDF printed from it): choices
//     to pick, which say right or not and show the explanation. Styles only,
//     no script, so the exported file works on its own.
//   - a wiki it is published to, and the formats System Hooks writes: plain
//     text (the question, lettered options, an Answer line), since the
//     styles do not travel there.
//   - the markdown download keeps the block as written, so it reads back.
package scribe

import (
	"fmt"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/textutil"
)

// quizCheck is one parsed ```quiz block. Problem is why it cannot be used
// as a check, empty when it can.
type quizCheck struct {
	Question string
	Options  []string
	Right    int // index into Options
	Why      string
	Problem  string
}

// quizFormatRule teaches a writer the block. Shared by the Guide Author's
// prompt and the grounded section writer, so both write checks the same way.
const quizFormatRule = "CHECK-YOURSELF QUESTIONS: a guide can teach. When the user wants knowledge checks (a training course, a quiz, check-yourself questions), write each question as its own fenced block with the language quiz: the question on the first line, then one option per line as \"- [ ] option\", with exactly one marked \"- [x] option\" as the right answer, then the explanation on lines starting with \"> \". Test understanding of what the section teaches, not trivia; make the wrong options mistakes a learner could really make; the explanation says why the right answer is right. Example:\n" +
	"```quiz\nWhich port does the admin console listen on?\n- [ ] 8080\n- [x] 8443\n- [ ] 9000\n> 8443 is the TLS port; 8080 only redirects to it.\n```\n"

// parseQuiz reads the inside of a ```quiz block.
func parseQuiz(body string) quizCheck {
	var q quizCheck
	var question, why []string
	rights := 0
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if text, right, ok := quizOption(t); ok {
			if right {
				rights++
				q.Right = len(q.Options)
			}
			q.Options = append(q.Options, text)
			continue
		}
		if rest, ok := strings.CutPrefix(t, ">"); ok {
			why = append(why, strings.TrimSpace(rest))
			continue
		}
		if len(q.Options) == 0 {
			question = append(question, t)
		} else {
			// Text after the options without its "> ": still the reader's
			// explanation, not a reason to refuse the check.
			why = append(why, t)
		}
	}
	q.Question = strings.Join(question, " ")
	q.Why = strings.TrimSpace(strings.Join(why, " "))
	switch {
	case q.Question == "":
		q.Problem = "it has no question: put the question on the first line"
	case len(q.Options) < 2:
		q.Problem = "it needs at least two options, each on its own line as - [ ] option"
	case rights == 0:
		q.Problem = "no option is marked as the right answer: mark exactly one as - [x]"
	case rights > 1:
		q.Problem = fmt.Sprintf("%d options are marked - [x]: mark exactly one as the right answer", rights)
	}
	return q
}

// quizOption reads "- [ ] text" or "- [x] text" (any list marker).
func quizOption(t string) (text string, right, ok bool) {
	if len(t) < 2 || !strings.ContainsRune("-*+", rune(t[0])) || t[1] != ' ' {
		return "", false, false
	}
	rest := strings.TrimSpace(t[2:])
	if len(rest) < 3 || rest[0] != '[' || rest[2] != ']' {
		return "", false, false
	}
	switch rest[1] {
	case ' ':
	case 'x', 'X':
		right = true
	default:
		return "", false, false
	}
	return strings.TrimSpace(rest[3:]), right, true
}

// quizBlock is one ```quiz block found in a section: where it sits (whole
// lines, its fences included) and what it says.
type quizBlock struct {
	Start, End int    // line range [Start, End)
	Raw        string // the block as written, fences included
	Check      quizCheck
}

// quizBlocks finds the ```quiz blocks in markdown. A quiz written inside
// another fence (an example in a code block) is that block's text, not a
// check, and a quiz block left open to the end of the section still counts.
func quizBlocks(md string) []quizBlock {
	lines := strings.Split(md, "\n")
	var out []quizBlock
	for i := 0; i < len(lines); i++ {
		fence, info, ok := fenceOpen(lines[i])
		if !ok {
			continue
		}
		end := len(lines)
		for j := i + 1; j < len(lines); j++ {
			if fenceCloses(lines[j], fence) {
				end = j + 1
				break
			}
		}
		if strings.EqualFold(info, "quiz") {
			bodyEnd := end
			if end > i+1 && fenceCloses(lines[end-1], fence) {
				bodyEnd = end - 1
			}
			out = append(out, quizBlock{Start: i, End: end,
				Raw:   strings.Join(lines[i:end], "\n"),
				Check: parseQuiz(strings.Join(lines[i+1:bodyEnd], "\n"))})
		}
		i = end - 1
	}
	return out
}

// fenceOpen reads an opening code fence: its marker (``` or ~~~, at least
// three) and the info string after it.
func fenceOpen(line string) (fence, info string, ok bool) {
	t := strings.TrimSpace(line)
	for _, c := range []byte{'`', '~'} {
		n := 0
		for n < len(t) && t[n] == c {
			n++
		}
		if n >= 3 {
			return t[:n], strings.TrimSpace(t[n:]), true
		}
	}
	return "", "", false
}

// fenceCloses says whether line closes a block opened with fence: the same
// character, at least as many, and nothing after it.
func fenceCloses(line, fence string) bool {
	t := strings.TrimSpace(line)
	if len(t) < len(fence) || t[0] != fence[0] {
		return false
	}
	return strings.Trim(t, string(fence[0])) == ""
}

// rewriteQuizzes replaces each ```quiz block in md with what fn makes of it.
func rewriteQuizzes(md string, fn func(i int, b quizBlock) string) string {
	blocks := quizBlocks(md)
	if len(blocks) == 0 {
		return md
	}
	lines := strings.Split(md, "\n")
	var out []string
	at := 0
	for i, b := range blocks {
		out = append(out, lines[at:b.Start]...)
		out = append(out, fn(i, b))
		at = b.End
	}
	out = append(out, lines[at:]...)
	return strings.Join(out, "\n")
}

// quizLetter is an option's letter: A, B, C... (then A2, B2 past Z, which no
// real check reaches).
func quizLetter(i int) string {
	if i < 26 {
		return string(rune('A' + i))
	}
	return fmt.Sprintf("%c%d", 'A'+i%26, i/26+1)
}

// plainQuizMarkdown turns every usable check into plain markdown, for where
// the styles that make it a check do not travel: the question, its options
// lettered, then the answer and why. A check that cannot be used stays as it
// was written.
func plainQuizMarkdown(md string) string {
	return rewriteQuizzes(md, func(_ int, b quizBlock) string {
		q := b.Check
		if q.Problem != "" {
			return b.Raw
		}
		var s strings.Builder
		s.WriteString("**Check yourself:** " + q.Question + "\n\n")
		for i, o := range q.Options {
			s.WriteString("- " + quizLetter(i) + ". " + o + "\n")
		}
		s.WriteString("\n**Answer: " + quizLetter(q.Right) + ".**")
		if q.Why != "" {
			s.WriteString(" " + q.Why)
		}
		s.WriteString("\n")
		return s.String()
	})
}

// quizPlaceholder stands in for a check while the rest of the section goes
// through the markdown renderer: a word of letters and digits it leaves as
// it is, in a paragraph of its own.
func quizPlaceholder(i int) string { return fmt.Sprintf("gohortquizcheck%dend", i) }

// sectionBodyHTML renders a section's markdown with its checks as checks.
// scope makes the choices' names unique on the page (a section id), and
// controls (the live viewer) shows a check that cannot be used with what is
// wrong with it; elsewhere it shows as the code block it is.
func sectionBodyHTML(md, scope string, controls bool) string {
	blocks := quizBlocks(md)
	if len(blocks) == 0 {
		return MarkdownToHTML(md)
	}
	rendered := make([]string, len(blocks))
	md = rewriteQuizzes(md, func(i int, b quizBlock) string {
		switch {
		case b.Check.Problem == "":
			rendered[i] = quizHTML(b.Check, fmt.Sprintf("quiz-%s-%d", scope, i))
		case controls:
			rendered[i] = `<div class="guide-quiz guide-quiz-bad"><p class="guide-quiz-problem">This check cannot be used yet: ` +
				HTMLEscape(b.Check.Problem) + `.</p>` + MarkdownToHTML(b.Raw) + `</div>`
		default:
			rendered[i] = MarkdownToHTML(b.Raw)
		}
		return "\n" + quizPlaceholder(i) + "\n"
	})
	html := MarkdownToHTML(md)
	for i := range blocks {
		ph := quizPlaceholder(i)
		if strings.Contains(html, "<p>"+ph+"</p>") {
			html = strings.Replace(html, "<p>"+ph+"</p>", rendered[i], 1)
		} else {
			html = strings.Replace(html, ph, rendered[i], 1)
		}
	}
	return html
}

// quizHTML is a check the reader answers by picking an option: radio choices
// and styles (guideDocCSS, standaloneCSS) that, once one is picked, mark it
// right or not, show the right answer, and open the explanation. No script.
func quizHTML(q quizCheck, name string) string {
	var b strings.Builder
	b.WriteString(`<div class="guide-quiz" role="group" aria-label="Check yourself">`)
	b.WriteString(`<p class="guide-quiz-q"><span class="guide-quiz-tag">Check yourself</span> ` + textutil.InlineMarkdownToHTML(q.Question) + `</p>`)
	b.WriteString(`<ol class="guide-quiz-opts">`)
	for i, o := range q.Options {
		cls := "guide-quiz-opt"
		if i == q.Right {
			cls += " right"
		}
		b.WriteString(`<li class="` + cls + `"><label><input type="radio" name="` + HTMLEscape(name) + `"> <span class="guide-quiz-letter">` +
			quizLetter(i) + `.</span> <span class="guide-quiz-text">` + textutil.InlineMarkdownToHTML(o) + `</span><span class="guide-quiz-mark"></span></label></li>`)
	}
	b.WriteString(`</ol>`)
	b.WriteString(`<p class="guide-quiz-why"><strong>Answer: ` + quizLetter(q.Right) + `.</strong>`)
	if q.Why != "" {
		b.WriteString(` ` + textutil.InlineMarkdownToHTML(q.Why))
	}
	b.WriteString(`</p></div>`)
	return b.String()
}

// quizProblems says what is wrong with the checks in a section a writer just
// saved, so it can fix them, and how (fix names the tool it has for that);
// empty when they are all usable.
func quizProblems(md, fix string) string {
	var out []string
	for i, b := range quizBlocks(md) {
		if b.Check.Problem != "" {
			out = append(out, fmt.Sprintf("quiz block %d: %s", i+1, b.Check.Problem))
		}
	}
	if len(out) == 0 {
		return ""
	}
	return " Some check-yourself questions cannot be used and show as broken in the guide (" + strings.Join(out, "; ") + "). Fix them with " + fix + "."
}

// plainQuizGuide is the guide with its checks as plain text, for the places
// the check styles do not reach. The guide passed in is not changed.
func plainQuizGuide(g Guide) Guide {
	secs := make([]Section, len(g.Sections))
	copy(secs, g.Sections)
	for i := range secs {
		secs[i].Markdown = plainQuizMarkdown(secs[i].Markdown)
	}
	g.Sections = secs
	return g
}

// quizCSS is how a check looks and answers, given the page's colors; the
// viewer passes theme tokens, the standalone export plain colors.
func quizCSS(border, bg, mute, good, bad string) string {
	return `
.guide-quiz { border: 1px solid ` + border + `; border-radius: 10px; background: ` + bg + `; padding: 0.8rem 1rem; margin: 1.1rem 0; }
.guide-quiz-q { margin: 0 0 0.6rem; font-weight: 600; }
.guide-quiz-tag { display: inline-block; font-size: 0.72rem; font-weight: 600; text-transform: uppercase; letter-spacing: 0.05em; color: ` + mute + `; margin-right: 0.4rem; }
.guide-quiz-opts { list-style: none; margin: 0; padding: 0; }
.guide-quiz-opt { margin: 0.3rem 0; }
.guide-quiz-opt label { display: flex; gap: 0.45rem; align-items: baseline; padding: 0.35rem 0.6rem; border: 1px solid ` + border + `; border-radius: 8px; cursor: pointer; }
.guide-quiz-opt input { margin: 0; }
.guide-quiz-letter { color: ` + mute + `; }
.guide-quiz-text { flex: 1; }
.guide-quiz-mark { font-size: 0.82rem; font-weight: 600; white-space: nowrap; }
.guide-quiz-why { display: none; margin: 0.7rem 0 0; }
.guide-quiz:has(input:checked) .guide-quiz-why { display: block; }
.guide-quiz:has(input:checked) .guide-quiz-opt.right label { border-color: ` + good + `; }
.guide-quiz:has(input:checked) .guide-quiz-opt.right .guide-quiz-mark { color: ` + good + `; }
.guide-quiz:has(input:checked) .guide-quiz-opt.right .guide-quiz-mark::after { content: "The answer"; }
.guide-quiz .guide-quiz-opt.right:has(input:checked) .guide-quiz-mark::after { content: "Right"; }
.guide-quiz-opt:not(.right):has(input:checked) label { border-color: ` + bad + `; }
.guide-quiz-opt:not(.right):has(input:checked) .guide-quiz-mark { color: ` + bad + `; }
.guide-quiz-opt:not(.right):has(input:checked) .guide-quiz-mark::after { content: "Not quite"; }
.guide-quiz-bad { border-style: dashed; border-color: ` + bad + `; }
.guide-quiz-problem { margin: 0 0 0.5rem; color: ` + bad + `; font-weight: 600; }
@media print {
  .guide-quiz-opt input { display: none; }
  .guide-quiz-why { display: block; }
}
`
}

// The check styles for the viewer (theme colors) and the exported document
// (the plain colors standaloneCSS uses).
var (
	viewerQuizCSS     = quizCSS("var(--border)", "var(--bg-2)", "var(--text-mute)", "var(--success)", "var(--danger)")
	standaloneQuizCSS = quizCSS("#d6dae0", "#ffffff", "#59636e", "#1a7f37", "#cf222e")
)

// checksKeepRule is what a background write into a guide that teaches is told
// about its checks: the Curator places findings through the Author, which
// reworks a section around what it learned, and a section rewritten without
// a word about its checks could lose one, or keep one whose answer the new
// text no longer gives. Only a guide that has checks is told, so every other
// guide's instructions stay as they were.
func (T *Scribe) checksKeepRule(udb Database, user, guideID string) string {
	g, _, _, ok := resolveGuide(T.DB, udb, user, guideID)
	if !ok {
		return ""
	}
	for _, s := range g.Sections {
		if len(quizBlocks(s.Markdown)) > 0 {
			return checksKeepText
		}
	}
	return ""
}

const checksKeepText = "This guide teaches: some of its sections hold check-yourself questions (```quiz blocks). When you change a section, keep its checks, in the same format. When what the section teaches changes, change any check whose question or right answer no longer matches the new text, so it tests what the section now says. A new section gets a check only when the sections around it have one.\n\n"
