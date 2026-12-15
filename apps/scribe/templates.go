package scribe

import (
	"strings"

	"github.com/cmcoffee/gohort/core/docs"
	"github.com/cmcoffee/gohort/core/ui"
)

// scribeTemplates are the skeletons Scribe offers for a new guide: the shared
// ones (core/docs, also offered by CodeWriter) and Scribe's own. A course is
// Scribe's own because its checks are ```quiz blocks, which only a guide
// renders as checks (quiz.go).
func scribeTemplates() []ui.DocTemplate {
	return append(append([]ui.DocTemplate{}, docs.MarkdownDocTemplates...), trainingCourseTemplate)
}

// templateFor is the named kind (scribeTemplates), or nil for Blank or a
// name it does not know.
func templateFor(name string) *ui.DocTemplate {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	for _, t := range scribeTemplates() {
		if strings.EqualFold(t.Name, name) {
			return &t
		}
	}
	return nil
}

// trainingCourseTemplate is a course for a team: who it is for and what they
// will be able to do, then modules that each teach, give something to try,
// and check it with a question, then a wrap-up. Its checks are real ones, so
// the new guide shows how a check reads and answers before it is rewritten.
var trainingCourseTemplate = ui.DocTemplate{
	Name:        "Training course",
	Description: "A course for your team: outcomes, modules with exercises and check-yourself questions, a wrap-up.",
	Body: "# <course title>\n\n" +
		"## Overview\n" +
		"*Who this course is for, and what they will be able to do when they finish.*\n\n" +
		"- **Prerequisites:** what to know or have set up first\n" +
		"- **Time:** about how long it takes\n\n" +
		"## Module 1: <topic>\n" +
		"### What you'll learn\n" +
		"- the first thing a learner can do after this module\n\n" +
		"### Lesson\n" +
		"*Teach it: explain, show the commands or screens, give an example.*\n\n" +
		"### Try it\n" +
		"*A short exercise to do now, and what they should see when it worked.*\n\n" +
		"### Check yourself\n" +
		"```quiz\n" +
		"A question that checks the main idea of this module?\n" +
		"- [ ] a mistake a learner could really make\n" +
		"- [x] the right answer\n" +
		"- [ ] another likely mistake\n" +
		"> Why the right answer is right.\n" +
		"```\n\n" +
		"## Module 2: <topic>\n" +
		"### What you'll learn\n" +
		"- the next thing a learner can do\n\n" +
		"### Lesson\n" +
		"*Teach it.*\n\n" +
		"### Try it\n" +
		"*An exercise, and how they know it worked.*\n\n" +
		"### Check yourself\n" +
		"```quiz\n" +
		"A question that checks this module?\n" +
		"- [x] the right answer\n" +
		"- [ ] a likely mistake\n" +
		"> Why.\n" +
		"```\n\n" +
		"## Wrap-up\n" +
		"*What they learned, in a few lines.*\n\n" +
		"### Final check\n" +
		"```quiz\n" +
		"A question that ties the modules together?\n" +
		"- [ ] a likely mistake\n" +
		"- [x] the right answer\n" +
		"> Why.\n" +
		"```\n\n" +
		"### Where to go next\n" +
		"- a related guide, runbook or course\n",
}
