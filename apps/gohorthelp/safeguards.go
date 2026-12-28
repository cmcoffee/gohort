package gohorthelp

import (
	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/replyguard"
	"github.com/cmcoffee/gohort/core/sitehelp"
)

// How gohort works, from what the code registers rather than a page someone
// keeps up: each safeguard (core.Safeguard) as one place, then every check a
// model makes (core.JudgeCall) that no safeguard already describes, by its
// own one line, and each check on a reply (core/replyguard) by what it
// catches, so "why was my reply corrected" finds the check that did it.
const (
	howItWorksArea  = "How it works"
	safeguardsGroup = "Safeguards"
	checksGroup     = "Checks a model makes"
	replyGroup      = "Checks on a reply"
)

func safeguardEntries() []sitehelp.Entry {
	var out []sitehelp.Entry
	covered := map[string]bool{}
	for _, s := range Safeguards() {
		if s.Judge != "" {
			covered[s.Judge] = true
		}
		out = append(out, sitehelp.Entry{
			Area: howItWorksArea, Group: safeguardsGroup, Title: s.Label, Purpose: s.Does,
			Steps: "Decided by: " + s.By + ".\nWhat you see: " + s.YouSee + "\nWhat you can do: " + s.Then,
		})
	}
	for _, c := range JudgeCalls() {
		if covered[c.Key] || c.Help == "" {
			continue
		}
		out = append(out, sitehelp.Entry{
			Area: howItWorksArea, Group: checksGroup, Title: c.Label, Purpose: c.Help,
			Steps: "A model makes this check. Which model takes it is an administrator's choice, on the Check Map under Administrator > Models > System One.",
		})
	}
	for _, g := range replyguard.Guards() {
		if g.Desc == "" {
			continue
		}
		out = append(out, sitehelp.Entry{
			Area: howItWorksArea, Group: replyGroup, Title: g.Name, Purpose: g.Desc,
			Steps: "One of the checks on a reply before it reaches you. An administrator sets it On, Shadow (count only) or Off for each model under Administrator > Quality > Correction Checks.",
		})
	}
	return out
}
