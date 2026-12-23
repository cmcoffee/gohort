// Per-agent prompt context assembly. Memory under the new model is
// 100% LLM-driven via the store_fact tool (Explicit Memory) and
// memory_save (Reference Memory). The pre-existing "Notes" path —
// freeform paragraphs written by a post-turn consolidator — is
// removed; this file no longer carries that layer.
//
// What lives here now:
//   - prependAgentContext: stitches rules + facts (Explicit Memory)
//     into the top of the system prompt
//   - renderRulesPromptSection: the user-authored rules block

package orchestrate

import (
	"strings"

	. "github.com/cmcoffee/gohort/core"
)

// renderRulesPromptSection produces the system-prompt block for the
// agent's user-authored operating policy. Lands at the very top of
// both system prompts (above facts and above the persona) so it's
// the strongest signal in the prompt order. Empty rules → empty
// string so callers can prepend unconditionally.
func renderRulesPromptSection(rules string) string {
	rules = strings.TrimSpace(rules)
	if rules == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Rules: operating policy you must follow\n\n")
	b.WriteString("These rules are non-negotiable and apply to every turn. If a rule conflicts with anything else in this prompt, the rule wins.\n\n")
	// A rule is a line, or a heading with its list nested under it, so a
	// step keeps saying what it is about (see ruleItems).
	for _, item := range ruleItems(rules) {
		b.WriteString("- ")
		b.WriteString(item[0])
		b.WriteString("\n")
		for _, ln := range item[1:] {
			b.WriteString("  ")
			b.WriteString(ln)
			b.WriteString("\n")
		}
	}
	b.WriteString("\n")
	return b.String()
}

// prependAgentContext applies the agent's user-facing context blocks
// (Rules + Explicit Memory facts) ahead of the supplied base prompt.
// Encapsulates the order — rules first (strongest), then facts, then
// the persona — so the two callers (orchestrator + worker) can't
// drift. Facts are loaded from the core MemoryFact store (the LLM-
// in-band store_fact tool); the block's header + intro copy is
// driven by the agent's MemoryMode (agent / chatbot).
//
// Facts and working notes stay in the system prompt, not on the user turn.
// Moving them there (0.8.287, so a saved fact would not change the system
// prompt) made the hybrid worker model cache worse: vLLM restarts such a
// model only from the last 1600-token block boundary of a previous prompt,
// so a prompt that ends about 1,200 tokens of notes past the shared part
// leaves its one restart point inside text no other conversation has, and the
// next conversation reads the whole prompt cold. Measured: a long previous
// tail made the next new conversation 5.2s instead of 0.5s.
func prependAgentContext(base string, agent AgentRecord, facts []MemoryFact, notes OperatingNotes) string {
	return prependAgentContextKept(base, agent, facts, notes, nil)
}

// prependAgentContextKept is prependAgentContext for a conversation that keeps
// its facts and working notes as they were when it started (standing); nil
// keeps nothing.
func prependAgentContextKept(base string, agent AgentRecord, facts []MemoryFact, notes OperatingNotes, standing *standingContext) string {
	out := base
	// Working notes sit just below the facts block (weaker than durable facts,
	// stronger than nothing) and above the persona — running state the agent
	// maintains for itself. Advisory framing lives in the block copy.
	if n := standing.block(standingNotes, RenderOperatingNotesBlock(notes)); n != "" {
		out = n + out
	}
	c := memoryModeCopy(agent.MemoryMode)
	if f := standing.block(standingFacts, RenderMemoryFactsBlockWith(facts, c.Header, c.Intro)); f != "" {
		out = f + out
	}
	if r := renderRulesPromptSection(agent.Rules); r != "" {
		out = r + out
	}
	// Above Rules: these are the limits an independent check enforces, so they
	// outrank the soft band. Prepended last so it lands at the very top.
	if g := renderGuardrailsPromptSection(agent); g != "" {
		out = g + out
	}
	// Catch-all mode-aware rewrite: when the unified surface is live, swap any
	// hardcoded legacy tool names (in the persona prose OR the injected facts-
	// block intro) for their collapsed-surface equivalents. No-op in legacy
	// mode. This is the universal choke point — every surface (web, dispatch,
	// worker, synthesis) finalizes its persona+context here.
	return rewriteMemoryToolNames(out)
}

// memoryModeText is the mode-specific wording for the memory section.
// Returned as a struct (not a positional triple) so call sites read
// .StoreToolSuffix instead of counting return positions.
//
//   - Header: rendered atop the always-in-prompt facts block
//   - Intro: explanatory paragraph under the header (tells the LLM
//     how to read and use the facts)
//   - StoreToolSuffix: appended to the store_fact tool description
//     so the LLM understands WHAT to put there in this mode
type memoryModeText struct {
	Header          string
	Intro           string
	StoreToolSuffix string
}

// memoryModeCopy returns the wording for the given MemoryMode. Empty or
// unrecognized → "agent" defaults.
//
// Two modes:
//
//	"agent" (default, narrow): store_fact is reserved for
//	  generalized lessons — the kind of design principle or recurring
//	  gotcha you'd want to recall across every future job. Anything
//	  more specific (an API quirk, a working approach, a configuration
//	  detail) belongs in Reference Memory via memory_save — searchable
//	  by similarity, not always in prompt.
//
//	"chatbot" (broader): store_fact is generalized lessons PLUS user
//	  personalization (name, preferences, recurring details) PLUS
//	  memorable notes that keep conversation coherent across sessions
//	  ("the project we discussed last week", "the user is on the beta
//	  plan"). Reference Memory works the same way as in agent mode.
//
// Both modes use Reference Memory (memory_save) identically; the mode
// only widens or narrows what fits in the Explicit Memory bucket.
func memoryModeCopy(mode string) memoryModeText {
	switch memoryModeOf(mode) {
	case memoryModeChatbot:
		return memoryModeText{
			Header:          "## Saved notes",
			Intro:           "What you've kept in mind across sessions with this user: generalized lessons (design principles, recurring gotchas) PLUS personalization (their name, preferences, recurring details) PLUS conversation-coherence notes (\"the project we discussed last week\", \"the user is on the beta plan\"). Apply silently; don't list them back. Each entry is numbered so you can reference an index when one is no longer accurate.",
			StoreToolSuffix: "This agent is in CHATBOT MODE: Explicit Memory is broad. Right for store_fact: generalized lessons (\"X always fails in dev environments\"), user personalization (\"prefers concise replies\", \"works at Acme on the platform team\"), memorable notes that keep conversations coherent (\"the project we've been discussing is named Atlas\"). When the conversation involves more than one person (a channel or room), store personal facts ATTRIBUTED BY NAME (\"Dana prefers texts before 8pm\", never \"the user prefers texts before 8pm\"), so the right fact follows the right person. API specifics, working approaches for a specific task, paragraph-length findings: those still belong in Reference Memory via memory(save) (searchable by similarity, not always in prompt). The rule is the same: always-in-prompt vs. searchable; chatbot mode just widens what counts as worth always seeing.",
		}
	case "shortcuts":
		return memoryModeText{
			Header:          "## Shortcuts",
			Intro:           "Working commands and quick references to keep in view: how to access and operate this system directly (auth methods, entry points, log locations, service controls), plus gotchas to avoid. Use these directly rather than re-discovering. Each entry is numbered so you can reference an index when one is no longer accurate.",
			StoreToolSuffix: "This agent is in SHORTCUTS MODE: Explicit Memory holds the operational commands and gotchas you want ALWAYS in view (working auth, entry points, log locations, \"do X not Y\" rules). Specific one-off findings you only occasionally need go in Reference Memory (searchable), not here.",
		}
	default: // agent, or unset
		return memoryModeText{
			Header:          "## Lessons learned",
			Intro:           "Generalized lessons from prior sessions: design principles, recurring gotchas, things that bit you and the workaround that worked. Apply when the current task touches similar territory. Each lesson is numbered so you can reference an index when forgetting one that's no longer accurate.",
			StoreToolSuffix: "This agent is in AGENT MODE: Explicit Memory is narrow. Use store_fact ONLY for GENERALIZED lessons that apply across many future jobs: design principles (\"check the sandbox before authoring tools that depend on binaries\"), recurring gotchas (\"endpoint X returns 200 with empty body on missing key, not 404, so check for that pattern\"), \"X fails, route Y instead\" type rules. Specific API details, working approaches for a single task, paragraph-length findings: those go in Reference Memory via memory(save) (searchable by similarity, not always in prompt). NOT for user personalization (\"user prefers concise replies\", \"user's name is Sarah\"): that's chatbot-mode territory and this agent is task-focused. If the lesson reads \"and then it worked\" with no generalized trap underneath: discard, that's a success story, not a lesson.",
		}
	}
}

// A conversation keeps the parts of its system prompt that change between
// turns as they were when it started (docs/design/stable-prompt-prefix.md,
// step 2). The system prompt sits before the conversation, so any change in
// it re-wrote the rest of it and the whole conversation after it: a working
// note written mid-session, a fact saved, a channel message arriving in the
// standing activity, all cost the conversation. Kept, the system prompt
// stays the same for the conversation's life, and a block that changed goes
// on the person's newest message in full, saying it replaces the earlier
// version. A new conversation gets every block live in its system prompt, as
// before: moving them out of it is what made the hybrid worker's new
// conversations start cold (see prependAgentContext).
//
// Full blocks, not differences: saved facts are numbered and forgotten by
// number, and a partial list would leave the numbers ambiguous.

// The kept blocks, by the key a conversation stores each under.
const (
	standingFacts     = "facts"
	standingNotes     = "notes"
	standingActivity  = "activity"
	standingAgents    = "agents"
	standingTopics    = "topics"
	standingAvailable = "available" // a dispatched turn's agents and topics, built as one block
	standingPlan      = "plan"      // the conversation's tracked plan (conversationPlanBlock)
)

// standingTitles is what a change note calls each block.
var standingTitles = map[string]string{
	standingFacts:     "saved facts",
	standingNotes:     "working notes",
	standingActivity:  "recent standing activity",
	standingAgents:    "available agents",
	standingTopics:    "known topics",
	standingAvailable: "available agents and known topics",
	standingPlan:      "plan steps",
}

// standingContext is one turn's view of a conversation's kept blocks.
type standingContext struct {
	kept    map[string]string // the conversation's ChatSession.Standing
	started bool              // it had none: this turn keeps what it is given
	live    []standingBlock   // each block this turn carries, as it is now
}

type standingBlock struct{ key, kept, now string }

// keepStanding is the kept blocks of the conversation sess, which this turn
// fills in if it is the conversation's first (or the first since this
// existed). Nil, keeping nothing, without a session.
func keepStanding(sess *ChatSession) *standingContext {
	if sess == nil {
		return nil
	}
	st := &standingContext{started: sess.Standing == nil}
	if st.started {
		sess.Standing = map[string]string{}
	}
	st.kept = sess.Standing
	return st
}

// block is the text the system prompt carries for key: live on a new
// conversation (which keeps it), the kept text on a later turn, whose live
// text notes then compares with what the conversation was last given.
func (st *standingContext) block(key, live string) string {
	if st == nil {
		return live
	}
	if st.started {
		st.kept[key] = live
		return live
	}
	kept := st.kept[key] // a block the conversation started without is kept as empty
	st.live = append(st.live, standingBlock{key: key, kept: kept, now: live})
	return kept
}

// standingNoteHead opens every change note for key; how a later turn finds the
// newest one in the conversation.
func standingNoteHead(key string) string {
	return "[Changed since this conversation started: your " + standingTitles[key] + ","
}

// standingNote is the change note for key carrying its live text.
func standingNote(key, now string) string {
	now = strings.TrimSpace(rewriteMemoryToolNames(now))
	if now == "" {
		return standingNoteHead(key) + " now empty. Disregard that section of your instructions and any earlier version of it in this conversation.]"
	}
	return standingNoteHead(key) + " as they stand now. This replaces that section of your instructions and any earlier version of it in this conversation.]\n\n" + now + "\n\n[End of the changed " + standingTitles[key] + ".]"
}

// notes is the change notes this turn's message carries: a block whose live
// text differs from what the conversation was last given of it, the kept
// text or, after it, the newest note for it in history (the conversation as
// sent). A block changed back to its kept text after a note is noted again,
// or the note would stand; one whose note fell out of the history window is
// noted again, or the model would read only the kept text.
func (st *standingContext) notes(history []Message) string {
	if st == nil {
		return ""
	}
	var out []string
	for _, b := range st.live {
		given := givenLast(history, b.key)
		switch {
		case given == "" && b.now == b.kept: // the system prompt's text, never noted over
		case given != "" && strings.HasPrefix(given, standingNote(b.key, b.now)): // noted, and still so
		default:
			out = append(out, standingNote(b.key, b.now))
		}
	}
	return strings.Join(out, "\n\n")
}

// givenLast is the newest change note for key in history, from its head to the
// end of the message it rides (other notes and the turn's hints may follow
// it), or "" when there is none. A note ends with its own end line, so one
// that opens this text is that note whole.
func givenLast(history []Message, key string) string {
	head := standingNoteHead(key)
	for i := len(history) - 1; i >= 0; i-- {
		m := history[i]
		if m.Role != "user" {
			continue
		}
		if at := strings.LastIndex(m.Content, head); at >= 0 {
			return m.Content[at:]
		}
	}
	return ""
}
