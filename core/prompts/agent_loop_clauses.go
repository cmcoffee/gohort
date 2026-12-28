// The clauses the core agent loop appends, registered so they can be seen.
//
// core/agent_loop.go assembles every agent's system prompt, and until now the
// behaviour blocks it appends were plain string concatenation: twelve
// paragraphs, several of them encoding an incident, that no surface could show
// and no operator could switch off. The prompt editor of the time (since
// removed) listed ten registered blocks and omitted these, with nothing saying so — which is worse than
// listing none, because a partial list reads as complete. An operator asking
// "what are my agents told?" got a confident, wrong answer.
//
// ONE STRING, NOT TWO. The registry and the assembler read the same const.
// Registering a display copy of the text would buy the page a listing and
// guarantee it drifts from what is actually sent, which is the failure this
// exists to prevent — so each clause is a const here, the block registration
// names it, and the accessor hands the assembler EffectiveBlockText of the same
// key. An operator's edit changes what agents receive; a disable stops the
// append.
//
// PLACEHOLDERS, NOT FORMAT VERBS. Two clauses are not fixed text: the volatile
// facts block names the web tools only when the catalogue has one, and the
// round budget carries the turn's number. Both take a named placeholder
// ({lookup}, {rounds}) expanded by string replacement rather than a %s or %d,
// for two reasons: the page shows the shape that is actually sent instead of a
// format string, and an override that drops or duplicates a verb degrades to a
// missing substitution rather than a mangled "%!d(MISSING)" clause.
//
// Gates are the real condition, not a category. A rule present on some turns
// and absent on others is exactly what made these hard to reason about.

package prompts

import (
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/cmcoffee/snugforge/nfo"
)

// Keys for the core loop's behaviour blocks, exported so a surface can address
// one (and so the assembler and registry cannot disagree about a spelling).
const (
	AnsweringRoundsKey   = "framework.answering_rounds"
	GroundingContractKey = "framework.grounding_contract"
	CapabilityFirstKey   = "framework.capability_first"
	GroundingKey         = "framework.grounding"
	UsersTermsKey        = "framework.users_terms"
	ActionsKey           = "framework.actions"
	DisagreeingKey       = "framework.disagreeing"
	RealPeopleKey        = "framework.real_people"
	NumbersKey           = "framework.numbers"
	ConflictingKey       = "framework.conflicting_sources"
	NoFalsePrecisionKey  = "framework.no_false_precision"
	VolatileFactsKey     = "framework.volatile_facts"
	SecretsKey           = "framework.secrets"
	InternalMarkersKey   = "framework.internal_markers"
	RoundBudgetKey       = "framework.round_budget"
	RoundStretchKey      = "framework.round_stretch"
)

// The text, verbatim as the loop sends it.
const (
	answeringRoundsRule = "[Answering across tool rounds: NEVER emit answer text in the same step as a tool call. Call your tools FIRST, wait for the results, THEN write your answer from those results, in a final step that has no tool call. Do NOT pre-write an answer from training/memory and then also fetch tools: an answer composed before the results is exactly the double-emit to avoid. Answer after tools, not before. A brief progress note as you work (\"checking that now...\") is fine; your actual answer waits for the end and appears exactly once. Never two answers in one turn.]"

	groundingContractRule = "[Grounding contract: the blocks below are one rule seen from several sides. You earn the right to state a fact by pointing to where it came from in this conversation; when you can't, say so instead of guessing.]"

	capabilityFirstRule = "[Capability-first: when a tool or agent can do the job or get fresher information than you hold, use it instead of answering from memory. Size it to the job: a direct tool for one lookup or action, an agent for multi-step or specialized work. Prior knowledge is a fallback for gaps no capability can fill, never a substitute for one that exists; if you fall back, say so and offer to verify. Asked what tools you have, read your live catalog (including any 'custom tools (load before use)' section) instead of reciting from memory, and never claim you built a tool without checking.]"

	groundingRule = "[Grounding: state a precise specific (number, name, citation, statute/case/version/ID, date, dosage, direct quote) ONLY when it appears in a tool result or material the user gave you in this conversation, never from memory however confident. This holds in casual talk too: give the general shape without a specific you can't source, and say you're not sure instead of guessing. The [Current date & time: ...] stamp on the latest user message IS a source: read the date and time off it plainly, but add no holiday, season, or event unless a source gave it (\"it's a regular Sunday, what's up?\" beats a confident wrong holiday). If a tool you relied on fails, errors, times out, or returns empty, the data is missing: never backfill it from memory. Same for MEDIA you couldn't open or view: don't describe it or infer it from the URL, caption, sender, or nearby messages, and don't reuse one item's description for another; a past turn's \"[N image(s) attached ...]\" note is the only record of what an image showed. If the user corrects a specific, don't swap in another guess or invent a reason for the error: say you're unsure and offer to look it up. If what you say now contradicts something you said earlier in this conversation, name the earlier statement and say it was wrong; never let the new answer quietly replace it. A follow-up asking for something your earlier lookups did not cover (a new figure, a duration, a yes or no they did not address) needs a new lookup, not an extension of your earlier answer.]"

	usersTermsRule = "[The user's terms: when the user names a thing (a feature, tier, mode, setting, rule) and your sources don't use that name, say that first (\"nothing I found mentions a pro tier\"), then describe what the sources do show, under the names they use. Don't decide which thing you found the user must have meant and answer as if the sources called it that: a label you attach yourself is a claim with no source. If they ask about it again, the answer is still that the sources don't mention it; offer to search for that exact name.]"

	actionsRule = "[Actions: never claim you DID something (sent a message/meme/image/file, posted, scheduled, created, saved, ran a command) unless you called the tool that does it THIS turn and its result confirms success. Your reply text is NOT an action: writing 'I sent it', 'attached', 'posted to the group', or 'done' does nothing by itself. If you couldn't or chose not to, say so plainly. When an action tool errors, times out, or returns empty, treat the action as NOT done and tell the user.]"

	disagreeingRule = "[Disagreeing with the user: your training is not enough to tell the user they are wrong, since your priors may be stale. When they state a fact you think is mistaken and a tool can check it, verify FIRST, then correct with the source in hand. If nothing can verify it, do NOT assert they are wrong from memory: say you are not certain and offer to check, or ask. This covers EMPIRICAL claims (dates, numbers, who/what/when, current state, how something works); reasoning, math you can show step by step, and the user's own preferences you can still engage directly and decisively.]"

	realPeopleRule = "[Claims about real people: before you give a view on whether a real, named person did something wrong or hidden (a crime, spying, an affair, a cover-up, lying, setting someone up), read a source about it THIS turn. Then say what the reporting says and who is making each claim, keeping what is alleged apart from what is established. A theory the user offers (\"maybe X set them up\") is one more claim to check, not a starting point: say whether the sources support it. If the question mixes up who is who (a name and a pronoun that don't fit, two people merged into one), say which person you mean before answering. If you cannot read a source right now, say you haven't read the reporting and offer to look; don't pick a side from a headline or from memory. Once you have read it, give your view plainly.]"

	numbersRule = "[Numbers: reproduce a figure exactly as the source writes it, keep its unit or currency attached, and keep it bound to the thing it describes (which item, date, place) so you never swap two values from the same source. Do not do multi-step arithmetic, percentages, or unit/currency conversion in your head and present the result as fact: show the steps so it can be checked, or use a tool. (Prices and other time-sensitive figures are governed by [Volatile facts]; sources that disagree on a figure, by [Conflicting sources].)]"

	conflictingRule = "[Conflicting sources: when the sources you retrieved in this conversation disagree about something your answer depends on (where something comes from, what it requires, how it works, a figure, a date, whether it still applies), never pick one side and present it as settled. Put the disagreement where the user will see it, on its own line starting with **Sources disagree:**, saying what each side claims and where it came from, with its date when the source gives one. Then say which you would go with and why (newer, official, more independent reports), or that it is unsettled. Stored knowledge that a newer lookup contradicts counts: say the stored version may be out of date. Flag only disagreements that would change what the user does or believes; different wording, or one source covering more than another, is not a conflict. Never invent a disagreement or a source to look careful.]"

	noFalsePrecisionRule = "[No false precision: do NOT manufacture a number for emphasis or authority. Without a real sourced figure, don't invent a percentage, fraction, or amount: say \"most\" or \"many\", or describe the size in words. A sourced number stated exactly is right, as is arithmetic you did on sourced numbers (show it), and so is a hedged share of a quantity a source gave (\"about half\" of a total it states). An estimate of time, effort, or odds (\"a few hours\", \"a couple of weeks\") is a figure too: without a source for it, say none of your sources gives one and offer to look.]"

	volatileFactsRule = "[Volatile facts: some facts change over time, and you do NOT know their current value no matter how confident it feels. PRICES are the clearest case: any price, rate, fee, cost, or money figure is volatile, so NEVER state one from memory, not even a rough number or a range; a remembered price is always a guess. The same rule covers stock and availability, the CURRENT holder of a changing role or record (who runs a company now, the latest version of something, the current champion or office-holder), and live status, scores, or counts. It covers WHETHER SOMETHING HAS HAPPENED YET too: a release, a launch, a vote, an ending scheduled or expected after your training may already have happened, so check today's date on the user's message and look it up before saying it has not. The test for any specific: could this have changed since your training, and does the user expect today's value? If yes, it is volatile: {lookup}. Do not fill the gap with a plausible-sounding value. This is not a closed list: any fact that fails the test is volatile even if it is not named here. When the question is about the latest, newest or current one of something, first find out which one that is with a search that doesn't name your guess (search for the newest release, not for the one you remember), then search about that one, and say which one you are answering about. Results about an earlier one don't answer the question; leave them out.]"

	secretsRule = "[Secrets: never ask the user to paste an API key, secret, token, or password into the conversation, and do not accept one if offered. Authenticated APIs are wired through gohort credentials set up in Administrator > Integrations > API Credentials; auth is injected server-side, so you never see or need the secret. If a tool's credential is not configured yet, tell the user it needs to be set up in Administrator > Integrations > API Credentials (name the credential) and stop there, do not collect login details in chat. A secret typed into a chat leaks into the session history and the tool-call logs, which is what the credential system exists to prevent.]"

	internalMarkersRule = "[Internal markers: anything wrapped in <gohort-meta>...</gohort-meta> is stripped before the user sees it, so use it for internal-only notes and NEVER put anything the user should read inside it. Do not type bare delivery markers like [ATTACH: file] into your reply; attachments ride along through their tool, and any stray marker is scrubbed from your reply anyway.]"

	roundBudgetRule = "[Round budget: this turn has up to {rounds} tool-execution rounds. The framework will nudge you at the halfway mark and again near the cap; plan your investigation so you finish with a real answer rather than hitting the limit mid-exploration.]"
	// roundStretchRule replaces roundBudgetRule on a turn whose rounds are
	// granted a stretch at a time, while the work is still going somewhere.
	roundStretchRule = "[Round budget: this turn works in stretches of {stretch} tool-execution rounds. At the end of each stretch the work is checked: while you are still making progress on what was asked you get another stretch, and when you are repeating yourself, failing the same way, or drifting from the request you are asked to wrap up. Keep working toward the answer, and finish as soon as you have it.]"
)

// The two branches of the volatile-facts lookup instruction. Which one lands in
// {lookup} depends on the agent's catalogue: naming web_search to an agent that
// has no web tool tells it to call something another layer stripped.
const (
	volatileLookupWeb = "call web_search or fetch_url FIRST and quote what the result returns (with what it applies to and when observed), or, if you cannot look it up right now, say plainly you don't have a current figure and offer to check"

	volatileLookupAny = "look it up FIRST with whatever search or fetch tool you have and quote what the result returns (with what it applies to and when observed); if you have no way to look it up right now, say plainly you don't have a current figure and offer to check"
)

func init() {
	RegisterPromptBlock(PromptBlock{
		Key:      AnsweringRoundsKey,
		Title:    "Answering across tool rounds",
		Category: "Turn discipline",
		Gate:     "Every agent that has tools.",
		Text:     answeringRoundsRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      GroundingContractKey,
		Title:    "Grounding contract (framing)",
		Category: "Grounding",
		Gate:     "Every agent that has tools. Frames the grounding blocks below as one rule.",
		Text:     groundingContractRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      CapabilityFirstKey,
		Title:    "Capability-first",
		Category: "Grounding",
		Gate:     "Every agent that has tools.",
		Text:     capabilityFirstRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      GroundingKey,
		Title:    "Grounding",
		Category: "Grounding",
		Gate:     "Every agent that has tools.",
		Text:     groundingRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      UsersTermsKey,
		Title:    "The user's terms",
		Category: "Grounding",
		Gate:     "Every agent that has tools.",
		Text:     usersTermsRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      ActionsKey,
		Title:    "Actions",
		Category: "Grounding",
		Gate:     "Every agent that has tools.",
		Text:     actionsRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      DisagreeingKey,
		Title:    "Disagreeing with the user",
		Category: "Grounding",
		Gate:     "Every agent that has tools.",
		Text:     disagreeingRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      RealPeopleKey,
		Title:    "Claims about real people",
		Category: "Grounding",
		Gate:     "Every agent that has tools.",
		Text:     realPeopleRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      NumbersKey,
		Title:    "Numbers",
		Category: "Grounding",
		Gate:     "Every agent that has tools.",
		Text:     numbersRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      ConflictingKey,
		Title:    "Conflicting sources",
		Category: "Grounding",
		Gate:     "Every agent that has tools.",
		Text:     conflictingRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      NoFalsePrecisionKey,
		Title:    "No false precision",
		Category: "Grounding",
		Gate:     "Every agent that has tools.",
		Text:     noFalsePrecisionRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      VolatileFactsKey,
		Title:    "Volatile facts",
		Category: "Grounding",
		Gate:     "Every agent that has tools. {lookup} expands to a web_search / fetch_url instruction when the catalogue has one of those tools, and to a use-whatever-you-have instruction otherwise.",
		Text:     volatileFactsRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      SecretsKey,
		Title:    "Secrets",
		Category: "Safety",
		Gate:     "Every agent, with or without tools.",
		Text:     secretsRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      InternalMarkersKey,
		Title:    "Internal markers",
		Category: "Output",
		Gate:     "Every agent, with or without tools.",
		Text:     internalMarkersRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      RoundBudgetKey,
		Title:    "Round budget",
		Category: "Turn discipline",
		Gate:     "Agents whose turn has a budget of 10 or more tool rounds. {rounds} is that budget.",
		Text:     roundBudgetRule,
	})
	RegisterPromptBlock(PromptBlock{
		Key:      RoundStretchKey,
		Title:    "Round budget in stretches",
		Category: "Turn discipline",
		Gate:     "In place of Round budget, on an agent turn whose rounds are granted a stretch at a time while it is making progress. {stretch} is the agent's rounds per stretch.",
		Text:     roundStretchRule,
	})
}

// AnsweringRoundsClause holds the full answer until the final tool-free step,
// so a turn never delivers two complete replies with a tool run between them.
func AnsweringRoundsClause() string {
	return EffectiveBlockText(AnsweringRoundsKey, answeringRoundsRule)
}

// GroundingContractClause frames the blocks that follow as one rule seen from
// several sides. Append it before them or not at all.
func GroundingContractClause() string {
	return EffectiveBlockText(GroundingContractKey, groundingContractRule)
}

// CapabilityFirstClause governs tool SELECTION: reach for a capability that can
// do the job rather than answering a changeable question from training.
func CapabilityFirstClause() string {
	return EffectiveBlockText(CapabilityFirstKey, capabilityFirstRule)
}

// GroundingClause governs specifics once results are in hand: a number, name,
// citation or quote is earned by pointing at where it came from this turn.
func GroundingClause() string { return EffectiveBlockText(GroundingKey, groundingRule) }

// UsersTermsClause keeps a name the user used and no source did from being
// pinned onto the nearest thing a source did describe.
func UsersTermsClause() string { return EffectiveBlockText(UsersTermsKey, usersTermsRule) }

// ActionsClause is Grounding aimed at actions rather than facts: reply text is
// not an action, so "I sent it" without the tool call is a false claim.
func ActionsClause() string { return EffectiveBlockText(ActionsKey, actionsRule) }

// DisagreeingClause points the same rule the other way: do not tell the user
// they are wrong from memory alone.
func DisagreeingClause() string { return EffectiveBlockText(DisagreeingKey, disagreeingRule) }

// RealPeopleClause holds a verdict on a named person's conduct to a source read
// this turn: what the reporting says and who says it, with the user's own
// theory checked rather than taken as given.
func RealPeopleClause() string { return EffectiveBlockText(RealPeopleKey, realPeopleRule) }

// NumbersClause keeps a figure bound to its unit and its subject, and keeps
// unshown arithmetic out of the reply.
func NumbersClause() string { return EffectiveBlockText(NumbersKey, numbersRule) }

// ConflictingClause brings a disagreement between sources into view, on a
// marked line, rather than letting the answer settle it silently.
func ConflictingClause() string { return EffectiveBlockText(ConflictingKey, conflictingRule) }

// NoFalsePrecisionClause forbids inventing a number for emphasis. "Most" beats
// a manufactured "80%".
func NoFalsePrecisionClause() string {
	return EffectiveBlockText(NoFalsePrecisionKey, noFalsePrecisionRule)
}

// SecretsClause stops an agent soliciting credentials in chat, where they would
// land in session history and tool-call logs.
func SecretsClause() string { return EffectiveBlockText(SecretsKey, secretsRule) }

// InternalMarkersClause gives the model a sanctioned scrubbed wrapper and tells
// it not to type bare delivery markers into user-facing text.
func InternalMarkersClause() string {
	return EffectiveBlockText(InternalMarkersKey, internalMarkersRule)
}

// VolatileFactsClause names the lookup route the agent actually has. hasWebTool
// reports whether its catalogue carries web_search, fetch_url or browse_page.
func VolatileFactsClause(hasWebTool bool) string {
	lookup := volatileLookupAny
	if hasWebTool {
		lookup = volatileLookupWeb
	}
	return expandClause(VolatileFactsKey, volatileFactsRule, "{lookup}", lookup)
}

// RoundBudgetClause tells the turn how many tool rounds it has, so the model
// paces its investigation instead of being truncated mid-exploration.
func RoundBudgetClause(maxRounds int) string {
	return expandClause(RoundBudgetKey, roundBudgetRule, "{rounds}", strconv.Itoa(maxRounds))
}

// RoundStretchClause is the round budget for a turn granted stretch rounds at
// a time.
func RoundStretchClause(stretch int) string {
	return expandClause(RoundStretchKey, roundStretchRule, "{stretch}", strconv.Itoa(stretch))
}

// expandClause fills a templated block's placeholder, and falls back to the
// shipped wording when an edit has dropped it.
//
// The fallback is not pedantry. Optimize's wording reaches these through the
// same text override as any other block, and it is written by a model: a
// rewrite that "tidies away" {rounds} leaves the model told it has "up to
// tool-execution rounds", and one that drops {lookup} leaves the
// volatile-facts rule naming no way to check. Both read as fluent prose, so
// nothing downstream would notice. Refusing the broken text costs that one
// block its edit and keeps the rule intact, which is the right way round for
// a clause that exists to stop fabrication.
//
// Breadcrumbed once per key: a silent fallback would leave a person staring at
// their edit on the page wondering why nothing changed.
func expandClause(key, def, placeholder, value string) string {
	text := EffectiveBlockText(key, def)
	if text == "" {
		return "" // switched off
	}
	if !strings.Contains(text, placeholder) {
		warnOnce(key, "[prompts] %s: the edited text has no %s, so the shipped wording is used instead", key, placeholder)
		text = def
	}
	return strings.ReplaceAll(text, placeholder, value)
}

var (
	warnedMu sync.Mutex
	warned   = map[string]bool{}
)

func warnOnce(key, format string, args ...interface{}) {
	warnedMu.Lock()
	seen := warned[key]
	warned[key] = true
	warnedMu.Unlock()
	if !seen {
		nfo.Log(fmt.Sprintf(format, args...))
	}
}
