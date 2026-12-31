package main

// Every check a model makes is explained as a safeguard, or says why it is not
// one.
//
// gohort_help answers "why was that blocked" from the safeguard registry. A
// new model check that guards something, added without a safeguard, would
// leave agents able to name it only by its one-line Help. So each JudgeCall is
// either some safeguard's Judge, or listed here with the reason it decides
// what happens next rather than protecting anyone. Here every app is linked
// in, so every registration is in the registry.

import (
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// notSafeguards are the model checks that route or tidy work rather than
// guard against anything: why each is not a safeguard.
var notSafeguards = map[string]string{
	"memory.gate":                        "decides whether something said is worth remembering",
	"anvil.review":                       "a check a project sets for itself, reviewing a change against the project's own rules",
	"memory.conflict_check":              "notices a new finding contradicting one already kept, for tidying memory",
	"app.orchestrate.channel_followup":   "decides whether a channel message is a reply the agent should take up",
	"app.orchestrate.channel_gatekeeper": "decides whether a channel message is one the agent should take up",
	"app.orchestrate.objective_judge":    "grades whether a standing goal's run met its objective",
	"app.orchestrate.builder_app_job":    "routes a job sent to Builder to its app instructions",
	"imagefetch/source_check":            "grades an edited picture against its source pictures",
}

func TestEveryModelCheckIsASafeguardOrSaysWhyNot(t *testing.T) {
	judged := map[string]string{}
	for _, s := range Safeguards() {
		if s.Judge != "" {
			judged[s.Judge] = s.Key
		}
	}
	registered := map[string]bool{}
	for _, c := range JudgeCalls() {
		registered[c.Key] = true
		sg, isSafeguard := judged[c.Key]
		why, listed := notSafeguards[c.Key]
		switch {
		case isSafeguard && listed:
			t.Errorf("%s is safeguard %s and also listed as not one (%s): take it off the list", c.Key, sg, why)
		case !isSafeguard && !listed:
			t.Errorf("model check %s (%s) is in no safeguard: register a Safeguard with Judge %q beside it, "+
				"or list it in notSafeguards with why it guards nothing", c.Key, c.Label, c.Key)
		}
	}
	for k := range notSafeguards {
		if !registered[k] {
			t.Errorf("notSafeguards lists %s, which is no longer a registered check", k)
		}
	}
	for _, k := range []string{"loop.channel", "reply.claims", "rules.guardrails"} {
		found := false
		for _, s := range Safeguards() {
			found = found || s.Key == k
		}
		if !found {
			t.Errorf("safeguard %s is not registered", k)
		}
	}
	for _, s := range Safeguards() {
		if strings.ContainsAny(s.Label+s.Does+s.YouSee+s.Then, "\u2014\u2026") {
			t.Errorf("%s: an em-dash or ellipsis", s.Key)
		}
	}
}
