package prompts

import (
	"strings"
	"testing"
)

// coreLoopClauses pairs each registered key with the accessor the assembler
// calls. A clause added to one and not the other is exactly the drift the
// registration exists to prevent, so the table is the thing under test.
var coreLoopClauses = map[string]func() string{
	AnsweringRoundsKey:   AnsweringRoundsClause,
	GroundingContractKey: GroundingContractClause,
	CapabilityFirstKey:   CapabilityFirstClause,
	GroundingKey:         GroundingClause,
	UsersTermsKey:        UsersTermsClause,
	ActionsKey:           ActionsClause,
	DisagreeingKey:       DisagreeingClause,
	RealPeopleKey:        RealPeopleClause,
	NumbersKey:           NumbersClause,
	ConflictingKey:       ConflictingClause,
	NoFalsePrecisionKey:  NoFalsePrecisionClause,
	SecretsKey:           SecretsClause,
	InternalMarkersKey:   InternalMarkersClause,
	VolatileFactsKey:     func() string { return VolatileFactsClause(false) },
	RoundBudgetKey:       func() string { return RoundBudgetClause(25) },
	RoundStretchKey:      func() string { return RoundStretchClause(15) },
}

func registeredBlock(t *testing.T, key string) PromptBlock {
	t.Helper()
	for _, b := range AllPromptBlocks() {
		if b.Key == key {
			return b
		}
	}
	t.Fatalf("block %q is not registered: no override or tuning could reach it", key)
	return PromptBlock{}
}

// The page must be able to say what a clause is and when it applies. A block
// with no Gate is the state that made these hard to reason about in the first
// place: present on some turns, absent on others, with nothing saying which.
func TestCoreLoopClausesAreRegisteredWithTheirGate(t *testing.T) {
	for key := range coreLoopClauses {
		b := registeredBlock(t, key)
		if b.Title == "" || b.Category == "" || b.Gate == "" || b.Text == "" {
			t.Errorf("%s: incomplete registration %+v", key, b)
		}
		if !b.Builtin {
			t.Errorf("%s: registered from code, so it must be builtin", key)
		}
	}
}

// One string, not two. The registered text is what the assembler appends, so a
// person reading the page is reading the prompt rather than a copy of it.
func TestRegisteredTextIsWhatTheAssemblerAppends(t *testing.T) {
	withStore(t)
	for key, clause := range coreLoopClauses {
		b := registeredBlock(t, key)
		got := clause()
		switch key {
		case VolatileFactsKey, RoundBudgetKey, RoundStretchKey:
			// Templated: the registered text carries the placeholder, the
			// accessor hands back the expansion. Compare the fixed halves.
			ph := "{lookup}"
			switch key {
			case RoundBudgetKey:
				ph = "{rounds}"
			case RoundStretchKey:
				ph = "{stretch}"
			}
			if !strings.Contains(b.Text, ph) {
				t.Errorf("%s: registered text should show %s, the shape actually sent", key, ph)
			}
			if strings.Contains(got, ph) {
				t.Errorf("%s: %s survived into the injected clause", key, ph)
			}
			head, tail := strings.Split(b.Text, ph)[0], strings.Split(b.Text, ph)[1]
			if !strings.HasPrefix(got, head) || !strings.HasSuffix(got, tail) {
				t.Errorf("%s: expansion does not match the registered template", key)
			}
		default:
			if got != b.Text {
				t.Errorf("%s: accessor and registry disagree\n accessor: %.80s\n registry: %.80s", key, got, b.Text)
			}
		}
	}
}

// Switching a rule off has to stop the append, not just grey out a row. The
// assembler treats "" as nothing to add, which is the whole contract.
func TestDisabledClauseAppendsNothing(t *testing.T) {
	withStore(t)
	for key, clause := range coreLoopClauses {
		SetPromptBlockEnabled(key, false)
		if got := clause(); got != "" {
			t.Errorf("%s: disabled block still injected %.60s", key, got)
		}
		SetPromptBlockEnabled(key, true)
		if clause() == "" {
			t.Errorf("%s: re-enabling did not restore the clause", key)
		}
	}
}

// An operator edit must reach the agent. A registry that only displayed text
// would pass every other test here and change nothing about the prompt.
func TestOverrideReachesTheAssembler(t *testing.T) {
	withStore(t)
	SetPromptOverride(ActionsKey, "[Actions: say only what you did.]")
	if got := ActionsClause(); got != "[Actions: say only what you did.]" {
		t.Errorf("override ignored, got %.60s", got)
	}
	ClearPromptOverride(ActionsKey)
	if ActionsClause() != registeredBlock(t, ActionsKey).Text {
		t.Error("clearing the override did not restore the shipped text")
	}
}

// Naming web_search to an agent that has no web tool tells it to call something
// another layer stripped, so the branch is chosen by the catalogue, not assumed.
func TestVolatileFactsNamesTheLookupTheAgentHas(t *testing.T) {
	withStore(t)
	if !strings.Contains(VolatileFactsClause(true), "call web_search or fetch_url FIRST") {
		t.Error("web-tool agent should be pointed at its search tools")
	}
	if strings.Contains(VolatileFactsClause(false), "call web_search or fetch_url FIRST") {
		t.Error("offline agent told to call a tool it does not have")
	}
	if !strings.Contains(VolatileFactsClause(false), "whatever search or fetch tool you have") {
		t.Error("offline agent lost the use-what-you-have branch")
	}
}

// The budget in the prompt is the budget of the turn. A stale or missing number
// is worse than no clause: it invites the model to pace against a fiction.
func TestRoundBudgetCarriesTheTurnsNumber(t *testing.T) {
	withStore(t)
	if !strings.Contains(RoundBudgetClause(12), "up to 12 tool-execution rounds") {
		t.Errorf("round budget did not carry its number: %.80s", RoundBudgetClause(12))
	}
}

// An edit that removes the placeholder is refused rather than shipped. Optimize
// rewrites blocks with a model, and a rewrite that tidies {rounds} away leaves the model told it has "up to
// tool-execution rounds" in fluent prose nothing downstream would flag.
func TestEditThatDropsThePlaceholderKeepsTheShippedWording(t *testing.T) {
	withStore(t)
	SetPromptOverride(RoundBudgetKey, "[Round budget: pace yourself.]")
	if got := RoundBudgetClause(9); !strings.Contains(got, "up to 9 tool-execution rounds") {
		t.Errorf("placeholder-less edit shipped: %.80s", got)
	}
	SetPromptOverride(VolatileFactsKey, "[Volatile facts: prices change.]")
	if got := VolatileFactsClause(true); !strings.Contains(got, "call web_search or fetch_url FIRST") {
		t.Errorf("placeholder-less edit shipped: %.80s", got)
	}
}

// An edit that KEEPS the placeholder is an operator's to make, and holds.
func TestEditThatKeepsThePlaceholderIsHonoured(t *testing.T) {
	withStore(t)
	SetPromptOverride(RoundBudgetKey, "[Round budget: {rounds} rounds, no more.]")
	if got := RoundBudgetClause(4); got != "[Round budget: 4 rounds, no more.]" {
		t.Errorf("edit not honoured, got %q", got)
	}
}

// Keys are addresses: two blocks answering to one key means an override or an
// off switch lands on whichever the page happened to list.
func TestClauseKeysAreUnique(t *testing.T) {
	seen := map[string]int{}
	for _, b := range AllPromptBlocks() {
		seen[b.Key]++
	}
	for key, n := range seen {
		if n > 1 {
			t.Errorf("key %q registered %d times", key, n)
		}
	}
}

// A search that names the agent's guess of "the latest" can only confirm the
// guess, so the rule says to find which one is current first, without naming
// it, and to answer about that one. It sits after the open-list sentence, so
// both lookup branches carry it.
func TestVolatileFactsFindsTheLatestOneBeforeAskingAboutIt(t *testing.T) {
	withStore(t)
	for _, web := range []bool{true, false} {
		got := VolatileFactsClause(web)
		for _, want := range []string{"a search that doesn't name your guess", "say which one you are answering about", "Results about an earlier one don't answer the question"} {
			if !strings.Contains(got, want) {
				t.Errorf("web=%v: the rule lost %q", web, want)
			}
		}
		if strings.Index(got, "not a closed list") > strings.Index(got, "latest, newest or current") {
			t.Errorf("web=%v: the latest-one sentence should follow the open-list sentence", web)
		}
	}
}

// Grounding counts a source from earlier in the conversation: earlier turns'
// tool results are in context, and a rule that forbids using them is one the
// model learns not to take literally. A new question still needs a new lookup.
// No false precision offers no invented magnitude as the fallback for a missing
// figure.
func TestGroundingCountsTheConversationsSources(t *testing.T) {
	withStore(t)
	for key, got := range map[string]string{GroundingKey: GroundingClause(), GroundingContractKey: GroundingContractClause()} {
		if strings.Contains(got, "THIS turn") || !strings.Contains(got, "in this conversation") {
			t.Errorf("%s should count sources from the whole conversation: %.120s", key, got)
		}
	}
	if !strings.Contains(GroundingClause(), "needs a new lookup") {
		t.Error("Grounding lost the new-lookup rule for follow-ups")
	}
	if strings.Contains(NoFalsePrecisionClause(), "a few thousand") {
		t.Error("No false precision offers an invented magnitude as its fallback")
	}
}

// A disagreement between sources is one rule, not two: [Numbers] hands it to
// [Conflicting sources], which names the marked line the user is meant to see
// and the two ways the rule backfires (a stale stored copy taken as current,
// and a conflict made up to look careful).
func TestConflictingSourcesOwnsTheDisagreementRule(t *testing.T) {
	withStore(t)
	if strings.Contains(NumbersClause(), "If two sources disagree") {
		t.Error("[Numbers] still carries its own disagreement rule")
	}
	if !strings.Contains(NumbersClause(), "[Conflicting sources]") {
		t.Error("[Numbers] should point at [Conflicting sources]")
	}
	got := ConflictingClause()
	for _, want := range []string{"**Sources disagree:**", "never pick one side and present it as settled", "may be out of date", "Never invent a disagreement"} {
		if !strings.Contains(got, want) {
			t.Errorf("the rule lost %q", want)
		}
	}
	if strings.ContainsAny(got, "\u2014\u2026") {
		t.Error("em-dash or ellipsis character in the prompt")
	}
}

// Whether something has come out or happened yet is volatile: an agent told a
// person a game was not out yet, from training, weeks after its release.
func TestVolatileFactsCoversWhetherSomethingHasHappened(t *testing.T) {
	for _, web := range []bool{true, false} {
		c := VolatileFactsClause(web)
		if !strings.Contains(c, "WHETHER SOMETHING HAS HAPPENED YET") || !strings.Contains(c, "today's date") {
			t.Errorf("web=%v: the clause does not cover whether something has happened yet:\n%s", web, c)
		}
	}
}
